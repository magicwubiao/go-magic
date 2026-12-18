package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIsLoopbackRequest(t *testing.T) {
	cases := []struct {
		remote string
		want   bool
	}{
		{"127.0.0.1:5000", true},
		{"[::1]:5000", true},
		{"192.168.1.20:5000", false},
		{"", false},
		{"not-an-ip", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/setup", nil)
		req.RemoteAddr = tc.remote
		if got := isLoopbackRequest(req); got != tc.want {
			t.Errorf("isLoopbackRequest(%q) = %v, want %v", tc.remote, got, tc.want)
		}
	}
}

// 桌面外壳托管时后端监听 0.0.0.0（手机扫码需要），首次初始化必须拒绝非回环来源，
// 否则同网段主机可以在用户设密码前抢先设置管理员密码。
func TestAuthSetupDesktopRejectsRemote(t *testing.T) {
	t.Setenv("GO_MAGIC_DESKTOP_SHELL", "1")
	s := &Server{
		magicHome:    t.TempDir(),
		loginLimiter: newLoginRateLimiter(1, 10),
		sessions:     newWebSessionManager(),
	}

	req := httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(`{"password":"secret123"}`))
	req.RemoteAddr = "192.168.1.20:55555"
	// 伪造代理头也不应放行。
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	rec := httptest.NewRecorder()
	s.handleAuthSetup(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403 (body=%q)", rec.Code, rec.Body.String())
	}
	if s.authToken != "" {
		t.Error("authToken should not be configured by a remote request")
	}
}

// 桌面窗口从 127.0.0.1 加载，回环来源的首次初始化必须仍然成功。
func TestAuthSetupDesktopAllowsLoopback(t *testing.T) {
	t.Setenv("GO_MAGIC_DESKTOP_SHELL", "1")
	s := &Server{
		magicHome:    t.TempDir(),
		loginLimiter: newLoginRateLimiter(1, 10),
		sessions:     newWebSessionManager(),
	}

	req := httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(`{"password":"secret123"}`))
	req.RemoteAddr = "127.0.0.1:55555"
	rec := httptest.NewRecorder()
	s.handleAuthSetup(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var body struct {
		OK    bool   `json:"ok"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad json %q: %v", rec.Body.String(), err)
	}
	if !body.OK || body.Token == "" {
		t.Errorf("setup response = %+v, want ok with token", body)
	}
}
