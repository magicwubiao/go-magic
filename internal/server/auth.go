package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// loginRateLimiter bounds how often a client may attempt authentication, which
// mitigates online brute-force attacks against /api/auth/login and /api/auth/setup.
type loginRateLimiter struct {
	mu      sync.Mutex
	perIP   map[string]*ipCounter
	window  time.Duration
	maxHits int
}

type ipCounter struct {
	windowStart  time.Time
	attempts     int
	blockedUntil time.Time
}

func newLoginRateLimiter(window time.Duration, maxHits int) *loginRateLimiter {
	return &loginRateLimiter{
		perIP:   make(map[string]*ipCounter),
		window:  window,
		maxHits: maxHits,
	}
}

// allow records an attempt and reports whether the caller may proceed.
func (l *loginRateLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	c, ok := l.perIP[ip]
	if !ok {
		c = &ipCounter{windowStart: now}
		l.perIP[ip] = c
	}

	// Reset window if expired.
	if now.Sub(c.windowStart) >= l.window {
		c.windowStart = now
		c.attempts = 0
		c.blockedUntil = time.Time{}
	}

	// Hard block if previously blocked and block hasn't elapsed.
	if now.Before(c.blockedUntil) {
		return false
	}

	// Count the attempt; block when exceeding the threshold.
	c.attempts++
	if c.attempts > l.maxHits {
		c.blockedUntil = now.Add(l.window)
		return false
	}
	return true
}

// reset clears rate-limit state for an IP (e.g. after a successful login).
func (l *loginRateLimiter) reset(ip string) {
	l.mu.Lock()
	delete(l.perIP, ip)
	l.mu.Unlock()
}

// sessionCookieName 承载 web 会话 token 的 Cookie 名。
//
// 为什么需要 Cookie（而不是只靠前端 localStorage）：localStorage 按 origin
// 隔离，而 origin 含端口。桌面外壳每次启动都会重新拉起后端，端口在 5000/5001/
// 5002/随机高位之间浮动；一旦漂移，浏览器/WebView2 就会去一个新 origin 下找
// auth_token，旧的登录态读不到，用户被迫每次重新输密码。Cookie 按 domain 存储、
// **不区分端口**，且随每个请求自动携带，是跨端口保持登录态的可靠载体。
const sessionCookieName = "gomagic_session"

// cookieSessionToken 从 Cookie 里取会话 token。取不到时静默返回空串——Cookie
// 只是 header 之外的补充通道，缺了它不影响旧的 Bearer 客户端。
func cookieSessionToken(r *http.Request) string {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return ""
	}
	return c.Value
}

// setSessionCookie 在登录/设置密码成功后下发会话 Cookie。
//
//   - HttpOnly：JS 读不到，降低 XSS 窃取会话的风险（前端仍用自己的 localStorage
//     token 走 header，Cookie 只是并行的可靠通道）。
//   - SameSite=Lax：阻断跨站 POST 携带 Cookie 的 CSRF；本站 127.0.0.1 的同源请求
//     不受影响。
//   - 不能设 Secure：本地 http://127.0.0.1 下 Secure Cookie 不会被发送。
//   - MaxAge 跟随会话 TTL：remember=true 30 天，否则 12 小时——与服务端
//     sessions.create 的判定一致，避免 Cookie 比会话本身更长寿。
func setSessionCookie(w http.ResponseWriter, token string, remember bool) {
	ttl := sessionTTLShort
	if remember {
		ttl = sessionTTLLong
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// clearSessionCookie 在登出时失效 Cookie（与服务端 revoke 配套）。
func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// bearerToken extracts the session token from the standard auth headers.
//
// 只认请求头。查询参数里的 token 曾是历史遗留通道，现已移除：登录凭据出现在
// URL 里会被浏览器历史、Referer 头、反向代理日志记录，而且同一串凭据能打开
// 全部受保护接口。需要「浏览器发不出请求头」的场景（<img src>、<a href>、
// EventSource）改用作用域受限的签名票据，见 fs_ticket.go。
//
// 注意：Cookie 通道不在这里读，而是在 authorized() 里与 header 分别校验。
// 原因是 header 里的 token 可能来自旧 origin 残留的 localStorage（已失效），
// 若 bearerToken 优先返回它、这里又不再回退 Cookie，就会把「Cookie 有效但
// header 陈旧」的合法请求误判为未认证。
func bearerToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	if h := strings.TrimSpace(r.Header.Get("X-Magic-Session-Token")); h != "" {
		return h
	}
	return ""
}

// authorized reports whether the request carries a credential that requireAuth
// would accept: a live web session, or one of the legacy static-token headers
// (Bearer / X-Magic-Session-Token).
//
// Both the auth middleware and /api/auth/status go through here so the two can
// never disagree: the web router guard treats "authenticated" as "the protected
// middleware would let me in".
func (s *Server) authorized(r *http.Request) bool {
	s.authMu.RLock()
	token := s.authToken
	s.authMu.RUnlock()

	if token == "" {
		return false
	}

	// 1) Live session token (modern, supports logout/expiry).
	// header 与 Cookie 都试一遍：桌面外壳端口漂移后，header 里的 token 可能
	// 来自旧 origin 残留的 localStorage（已失效），此时 Cookie 里那份随端口
	// 无关、自动携带的会话才是有效的登录态。任一命中即放行。
	if st := bearerToken(r); s.sessions.validate(st) {
		return true
	}
	if st := cookieSessionToken(r); s.sessions.validate(st) {
		return true
	}

	// 2) Legacy static token (the bcrypt hash itself) for backward
	//    compatibility with clients that logged in before sessions.
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) == 1 {
		return true
	}

	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Magic-Session-Token")), []byte(token)) == 1 {
		return true
	}

	// 这里曾有一条 ?token=<登录凭据> 的判定分支，已删除。
	// 它让同一串凭据能打开全部受保护接口，并把凭据留在浏览器历史、Referer
	// 与反代日志里。需要 URL 携带凭据的场景一律改用作用域受限的签名票据
	// （见 fs_ticket.go），且票据只解锁被声明的单个动作。
	return false
}

// handleAuthLogin verifies the password and, on success, issues a fresh
// random session token instead of returning the stored hash.
func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if !s.loginLimiter.allow(ip) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		jsonResponse(w, map[string]interface{}{
			"ok":    false,
			"error": "too many login attempts, please try again later",
		})
		return
	}

	s.authMu.RLock()
	token := s.authToken
	s.authMu.RUnlock()

	if token == "" {
		http.Error(w, `{"error":"auth not configured"}`, http.StatusNotFound)
		return
	}

	var req struct {
		Password string `json:"password"`
		Remember bool   `json:"remember"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	valid := false
	// First try bcrypt verification (new format)
	if err := bcrypt.CompareHashAndPassword([]byte(token), []byte(req.Password)); err == nil {
		valid = true
	} else {
		// Fallback to old SHA-256 format for backward compatibility
		hash := sha256.Sum256([]byte(req.Password))
		inputToken := hex.EncodeToString(hash[:])
		if subtle.ConstantTimeCompare([]byte(inputToken), []byte(token)) == 1 {
			valid = true
		}
	}

	if !valid {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		jsonResponse(w, map[string]interface{}{
			"ok":    false,
			"error": "invalid password",
		})
		return
	}

	// Success — clear rate limit and issue a session token.
	s.loginLimiter.reset(ip)
	sessionToken := s.sessions.create(req.Remember)
	if sessionToken == "" {
		http.Error(w, `{"error":"failed to create session"}`, http.StatusInternalServerError)
		return
	}
	// 同时下发 Cookie：前端仍拿 token 存 localStorage 走 header，但 Cookie 是
	// port-agnostic 的并行通道，桌面外壳端口漂移后仍能自动带上、保持登录。
	setSessionCookie(w, sessionToken, req.Remember)

	jsonResponse(w, map[string]interface{}{
		"ok":    true,
		"token": sessionToken,
	})
}

// isLoopbackRequest 判断请求是否来自本机回环地址（只看 TCP 对端 RemoteAddr，
// 不信任可伪造的 X-Forwarded-For / X-Real-IP）。
func isLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// handleAuthSetup creates the initial password and immediately logs the caller in.
func (s *Server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	// 桌面外壳托管时（GO_MAGIC_DESKTOP_SHELL=1）后端默认监听所有网卡以支持手机扫码，
	// 首次初始化必须只允许本机回环发起，避免同网段主机抢先设置管理员密码。
	// 桌面窗口始终从 127.0.0.1 加载，因此不影响正常初始化流程；服务器部署不设该变量。
	if os.Getenv("GO_MAGIC_DESKTOP_SHELL") == "1" && !isLoopbackRequest(r) {
		jsonError(w, http.StatusForbidden, "initial setup is only allowed from localhost")
		return
	}

	ip := clientIP(r)
	if !s.loginLimiter.allow(ip) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		jsonResponse(w, map[string]interface{}{
			"ok":    false,
			"error": "too many attempts, please try again later",
		})
		return
	}

	s.authMu.RLock()
	token := s.authToken
	s.authMu.RUnlock()

	if token != "" {
		http.Error(w, `{"error":"auth already configured"}`, http.StatusConflict)
		return
	}

	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if len(req.Password) < 8 {
		http.Error(w, `{"error":"password must be at least 8 characters"}`, http.StatusBadRequest)
		return
	}

	// Generate secure bcrypt hash with default cost
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		http.Error(w, `{"error":"failed to hash password"}`, http.StatusInternalServerError)
		return
	}

	authTokenPath := filepath.Join(s.magicHome, ".auth_token")
	if err := os.WriteFile(authTokenPath, hash, 0600); err != nil {
		http.Error(w, `{"error":"failed to save token"}`, http.StatusInternalServerError)
		return
	}

	s.authMu.Lock()
	s.authToken = string(hash)
	s.authMu.Unlock()

	// Issue a session so the first-time setup flows straight into the app.
	sessionToken := s.sessions.create(true)
	if sessionToken == "" {
		// 密码已落盘但会话没建起来：明确报错，别回一个 token:"" 让前端存空串
		// （空串在 localStorage 里是 falsy，会被当成"没登录"，用户刚设完密码
		// 又被弹回登录页，还不明白为什么）。
		http.Error(w, `{"error":"failed to create session"}`, http.StatusInternalServerError)
		return
	}
	setSessionCookie(w, sessionToken, true)
	jsonResponse(w, map[string]interface{}{
		"ok":    true,
		"token": sessionToken,
	})
}

// handleAuthReset removes the configured password and invalidates all sessions.
func (s *Server) handleAuthReset(w http.ResponseWriter, r *http.Request) {
	authTokenPath := filepath.Join(s.magicHome, ".auth_token")
	os.Remove(authTokenPath)

	s.authMu.Lock()
	s.authToken = ""
	s.authMu.Unlock()

	// Invalidate every live session.
	s.sessions.revokeAll()
	clearSessionCookie(w)

	jsonResponse(w, map[string]bool{"ok": true})
}

// handleAuthLogout invalidates the caller's session server-side.
func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	// The session token is carried the same way as auth: prefer the Bearer header.
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if tok == "" {
		tok = strings.TrimSpace(r.Header.Get("X-Magic-Session-Token"))
	}
	s.sessions.revoke(tok)
	clearSessionCookie(w)
	jsonResponse(w, map[string]bool{"ok": true})
}

// handleAuthStatus reports whether a password is configured, plus whether the
// credential the caller presented is still valid.
//
// `authenticated` exists so the web router guard can tell a real login from a
// token left over in localStorage (expired session, revoked sessions after a
// password reset, or a server that switched magic home). 只凭"本地有 token"
// 放行，会让主界面带着死 token 并发发出十几个请求全部 401，把错误提示弹在
// 认证页上——那正是用户看到的"有时候出现弹窗错误"。
func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	s.authMu.RLock()
	token := s.authToken
	s.authMu.RUnlock()

	jsonResponse(w, map[string]interface{}{
		"configured":    token != "",
		"authenticated": s.authorized(r),
	})
}
