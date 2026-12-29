package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/magicwubiao/go-magic/pkg/types"
)

func TestDecodeToolUIPayload(t *testing.T) {
	ui := types.ToolUI{
		ResourceURI:       "ui://jianying/exported-video/v1",
		Source:            "plugin",
		Server:            "plugin:local-jianying/jianying",
		Tool:              "preview_video",
		StructuredContent: json.RawMessage(`{"video":{"cardId":"c1"}}`),
	}
	raw, _ := json.Marshal(ui)
	got := decodeToolUIPayload(base64.StdEncoding.EncodeToString(raw))
	if got == nil {
		t.Fatal("decode returned nil")
	}
	if got.ResourceURI != ui.ResourceURI || got.Source != ui.Source ||
		got.Server != ui.Server || got.Tool != ui.Tool {
		t.Fatalf("decoded mismatch: %+v", got)
	}
	if !strings.Contains(string(got.StructuredContent), `"cardId":"c1"`) {
		t.Fatalf("structured content lost: %s", got.StructuredContent)
	}

	// 损坏 / 缺 resource_uri 的一律丢弃，不影响正文
	if decodeToolUIPayload("not-base64!!") != nil {
		t.Error("invalid base64 must decode to nil")
	}
	noURI, _ := json.Marshal(map[string]string{"server": "x"})
	if decodeToolUIPayload(base64.StdEncoding.EncodeToString(noURI)) != nil {
		t.Error("payload without resource_uri must decode to nil")
	}
}

func TestValidateMCPResourceURI(t *testing.T) {
	ok := []string{
		"ui://jianying/exported-video/v1",
		"jianying-video://abc/poster",
	}
	for _, uri := range ok {
		if err := validateMCPResourceURI(uri); err != nil {
			t.Errorf("validateMCPResourceURI(%q) = %v, want nil", uri, err)
		}
	}
	bad := []string{
		"", "no-scheme", "file:///C:/Windows/win.ini", "http://127.0.0.1:8080/x",
		"https://example.com/x", "data:text/html,<b>x</b>", "javascript:alert(1)",
	}
	for _, uri := range bad {
		if err := validateMCPResourceURI(uri); err == nil {
			t.Errorf("validateMCPResourceURI(%q) = nil, want error", uri)
		}
	}
}

func TestHandleMCPAppReadGuards(t *testing.T) {
	s := &Server{}

	// 非 POST
	rr := httptest.NewRecorder()
	s.handleMCPAppRead(rr, httptest.NewRequest(http.MethodGet, "/api/mcp/apps/read", nil))
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", rr.Code)
	}

	// file:// 资源直接拒绝（在 manager 检查之前）
	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/mcp/apps/read",
		strings.NewReader(`{"source":"mcp","server":"jianying","uri":"file:///etc/passwd"}`))
	s.handleMCPAppRead(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("file:// status = %d, want 400 (body=%s)", rr.Code, rr.Body.String())
	}

	// manager 未初始化时返回 503，而不是 panic
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/mcp/apps/read",
		strings.NewReader(`{"source":"mcp","server":"jianying","uri":"ui://jianying/exported-video/v1"}`))
	s.handleMCPAppRead(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil manager status = %d, want 503 (body=%s)", rr.Code, rr.Body.String())
	}

	// tools/call 缺工具名 → 400
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/mcp/apps/call",
		strings.NewReader(`{"source":"mcp","server":"jianying"}`))
	s.handleMCPAppCall(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("missing tool name status = %d, want 400", rr.Code)
	}
}
