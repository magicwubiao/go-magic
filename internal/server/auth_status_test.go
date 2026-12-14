package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// statusBody 是 /api/auth/status 的响应体（只取测试关心的两个字段）。
type statusBody struct {
	Configured    bool `json:"configured"`
	Authenticated bool `json:"authenticated"`
}

func decodeStatus(t *testing.T, rec *httptest.ResponseRecorder) statusBody {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var body statusBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad json %q: %v", rec.Body.String(), err)
	}
	return body
}

// /api/auth/status 的 authenticated 必须与认证中间件的放行判定完全一致：
// 前端路由守卫把它当作"能不能进主界面"的唯一依据，两者一旦漂移，残留的失效
// token 就会带着十几个 401 冲进主界面，把错误提示弹到认证页上。
func TestAuthStatusAuthenticated(t *testing.T) {
	const legacyHash = "legacy-bcrypt-or-sha256-hash"
	s := &Server{authToken: legacyHash, sessions: newWebSessionManager()}

	live := s.sessions.create(false)
	if live == "" {
		t.Fatal("sessions.create 返回空 token")
	}

	cases := []struct {
		name   string
		header string
		xToken string
		query  string
		want   bool
	}{
		{name: "无凭据", want: false},
		{name: "陈旧/伪造的会话 token", header: "Bearer deadbeefdeadbeef", want: false},
		{name: "有效会话 token", header: "Bearer " + live, want: true},
		{name: "旧式静态 token（Authorization）", header: "Bearer " + legacyHash, want: true},
		{name: "旧式静态 token（X-Magic-Session-Token）", xToken: legacyHash, want: true},
		// ?token= 这条旁路已被移除：它曾让同一串登录凭据出现在浏览器历史、
		// Referer 与反代日志里，并能打开全部受保护接口。需要 URL 携带凭据的
		// 场景改用作用域受限的签名票据（见 fs_ticket.go）。
		// 这里刻意保留该用例并断言 false，把它变成一条"后门必须失效"的回归测试。
		{name: "旧式静态 token（query）旁路必须失效", query: legacyHash, want: false},
		{name: "错误凭据", header: "Bearer nope", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := "/api/auth/status"
			if tc.query != "" {
				target += "?token=" + tc.query
			}
			req := httptest.NewRequest(http.MethodGet, target, nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			if tc.xToken != "" {
				req.Header.Set("X-Magic-Session-Token", tc.xToken)
			}

			if got := s.authorized(req); got != tc.want {
				t.Errorf("authorized() = %v, want %v", got, tc.want)
			}

			rec := httptest.NewRecorder()
			s.handleAuthStatus(rec, req)
			body := decodeStatus(t, rec)
			if !body.Configured {
				t.Error("configured = false, want true（已设置 authToken）")
			}
			if body.Authenticated != tc.want {
				t.Errorf("authenticated = %v, want %v", body.Authenticated, tc.want)
			}
		})
	}
}

// 桌面外壳端口漂移后，新 origin 下 localStorage 为空、header 里没有 token，
// 但后端下发的 Cookie 仍随同源请求自动携带。此时必须凭 Cookie 认定会话有效，
// 否则用户每次开 desktop 都被踢回登录页（端口漂移是 desktop 的常态）。
func TestAuthStatusViaCookie(t *testing.T) {
	const legacyHash = "legacy-bcrypt-or-sha256-hash"
	s := &Server{authToken: legacyHash, sessions: newWebSessionManager()}
	live := s.sessions.create(true)

	cases := []struct {
		name   string
		cookie string
		header string
		want   bool
	}{
		{name: "无凭据", want: false},
		{name: "有效会话 Cookie，无 header", cookie: live, want: true},
		{name: "Cookie 有效但 header 是失效的旧 token", cookie: live, header: "Bearer stale-from-old-origin", want: true},
		{name: "陈旧/伪造 Cookie", cookie: "deadbeefdeadbeef", want: false},
		{name: "header 有效、Cookie 无效", cookie: "garbage", header: "Bearer " + live, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tc.cookie})
			}
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}

			if got := s.authorized(req); got != tc.want {
				t.Errorf("authorized() = %v, want %v", got, tc.want)
			}
			rec := httptest.NewRecorder()
			s.handleAuthStatus(rec, req)
			if body := decodeStatus(t, rec); body.Authenticated != tc.want {
				t.Errorf("authenticated = %v, want %v", body.Authenticated, tc.want)
			}
		})
	}
}

// setSessionCookie / clearSessionCookie 的属性必须正确：HttpOnly、SameSite=Lax、
// Path=/，且不能带 Secure（本地 http://127.0.0.1 下 Secure Cookie 不会发送）。
func TestSessionCookieAttributes(t *testing.T) {
	rec := httptest.NewRecorder()
	setSessionCookie(rec, "tok", true)
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies = %d, want 1", len(cookies))
	}
	c := cookies[0]
	if c.Name != sessionCookieName || c.Value != "tok" {
		t.Errorf("cookie = %s=%s", c.Name, c.Value)
	}
	if !c.HttpOnly {
		t.Error("cookie 必须 HttpOnly")
	}
	if c.SameSite != http.SameSiteLaxMode {
		t.Errorf("SameSite = %v, want Lax", c.SameSite)
	}
	if c.Path != "/" {
		t.Errorf("Path = %q, want /", c.Path)
	}
	if c.Secure {
		t.Error("本地 http 下不能设 Secure，否则 Cookie 不会发送")
	}
	if c.MaxAge != int(sessionTTLLong.Seconds()) {
		t.Errorf("remember=true MaxAge = %d, want %d", c.MaxAge, int(sessionTTLLong.Seconds()))
	}

	rec2 := httptest.NewRecorder()
	clearSessionCookie(rec2)
	c2 := rec2.Result().Cookies()
	if len(c2) != 1 || c2[0].MaxAge >= 0 {
		t.Errorf("clearSessionCookie 应下发 MaxAge<0 的删除 Cookie, got %+v", c2)
	}
}

// 会话被吊销（改密码 / 重置认证）之后，上一批 token 必须立刻变成
// authenticated=false —— 这正是用户"有时候出现弹窗错误"的触发条件。
func TestAuthStatusAfterRevokeAll(t *testing.T) {
	s := &Server{authToken: "hash", sessions: newWebSessionManager()}
	live := s.sessions.create(true)

	req := httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
	req.Header.Set("Authorization", "Bearer "+live)

	before := httptest.NewRecorder()
	s.handleAuthStatus(before, req)
	if body := decodeStatus(t, before); !body.Authenticated {
		t.Fatal("有效会话应为 authenticated=true")
	}

	s.sessions.revokeAll()

	rec := httptest.NewRecorder()
	s.handleAuthStatus(rec, req)
	if body := decodeStatus(t, rec); body.Authenticated {
		t.Error("会话被吊销后仍报 authenticated=true，守卫会放行到主界面")
	}
}

// 未设置密码：configured=false，且不能报 authenticated=true（否则守卫会放行）。
func TestAuthStatusUnconfigured(t *testing.T) {
	s := &Server{sessions: newWebSessionManager()}
	req := httptest.NewRequest(http.MethodGet, "/api/auth/status", nil)
	req.Header.Set("Authorization", "Bearer anything")

	rec := httptest.NewRecorder()
	s.handleAuthStatus(rec, req)
	body := decodeStatus(t, rec)
	if body.Configured || body.Authenticated {
		t.Errorf("configured=%v authenticated=%v, want both false", body.Configured, body.Authenticated)
	}
}
