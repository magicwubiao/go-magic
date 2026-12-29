package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/magicwubiao/go-magic/pkg/types"
)

// 模拟剪映 MCP 的 MCP Apps 行为：工具定义带 _meta.ui，tools/call 返回
// structuredContent + _meta，resources/read 返回卡片 HTML。
func newMCPAppsFakeServer(t *testing.T, initCaps *map[string]interface{}) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req JSONRPCRequest
		_ = json.Unmarshal(body, &req)

		writeResult := func(result string) {
			idRaw, _ := json.Marshal(req.ID)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(idRaw) + `,"result":` + result + `}`))
		}

		switch req.Method {
		case "initialize":
			var params struct {
				Capabilities map[string]interface{} `json:"capabilities"`
			}
			_ = json.Unmarshal(req.Params, &params)
			if initCaps != nil {
				*initCaps = params.Capabilities
			}
			writeResult(`{"protocolVersion":"2025-11-25","serverInfo":{"name":"fake","version":"1.0"}}`)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeResult(`{"tools":[
				{"name":"preview_video","description":"preview","inputSchema":{"type":"object"},
				 "_meta":{"ui":{"resourceUri":"ui://jianying/exported-video/v1"}}},
				{"name":"video_card_player","description":"app only","inputSchema":{"type":"object"},
				 "_meta":{"ui":{"visibility":["app"]}}}
			]}`)
		case "tools/call":
			var params struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &params)
			if params.Name == "video_card_player" {
				writeResult(`{"content":[{"type":"text","text":"played"}]}`)
				return
			}
			writeResult(`{
				"content":[{"type":"text","text":"预览卡已发出"}],
				"structuredContent":{"video":{"cardId":"c1","title":"demo","status":"ready"}},
				"_meta":{"jianying/interaction":{"cardId":"c1"}}
			}`)
		case "resources/read":
			writeResult(`{"contents":[{"uri":"ui://jianying/exported-video/v1","mimeType":"text/html;profile=mcp-app","text":"<html></html>"}]}`)
		case "ping":
			writeResult(`{}`)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
}

func newFakeAppsClient(t *testing.T, srv *httptest.Server, initCaps *map[string]interface{}) (*Client, *Manager) {
	t.Helper()
	c := &Client{
		name:      "jianying",
		config:    ServerConfig{URL: srv.URL, Transport: TransportSSE},
		tools:     make(map[string]Tool),
		timeout:   DefaultTimeout,
		connected: true,
	}
	tr, err := NewSSETransport(srv.URL)
	if err != nil {
		t.Fatalf("NewSSETransport: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	c.transport = tr

	if err := c.initialize(); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	m := NewManager()
	m.clients = map[string]*Client{"jianying": c}
	return c, m
}

// initialize 必须声明 io.modelcontextprotocol/ui 扩展与 mcp-app MIME，
// 否则剪映等服务端上报 mcpAppsSupported=false，只回文字、不发卡片。
func TestInitializeDeclaresMCPAppsCapability(t *testing.T) {
	var caps map[string]interface{}
	srv := newMCPAppsFakeServer(t, &caps)
	defer srv.Close()

	newFakeAppsClient(t, srv, &caps)

	ext, ok := caps["extensions"].(map[string]interface{})
	if !ok {
		t.Fatalf("initialize capabilities missing extensions: %#v", caps)
	}
	ui, ok := ext["io.modelcontextprotocol/ui"].(map[string]interface{})
	if !ok {
		t.Fatalf("missing io.modelcontextprotocol/ui extension: %#v", ext)
	}
	rawTypes, _ := ui["mimeTypes"].([]interface{})
	found := false
	for _, mt := range rawTypes {
		if s, _ := mt.(string); s == MCPAppMimeType {
			found = true
		}
	}
	if !found {
		t.Fatalf("mimeTypes %v must include %q", rawTypes, MCPAppMimeType)
	}
}

// tools/list 里 app-only 的工具（visibility:["app"]）不能出现在面向模型/UI 的
// 清单里，但 tools/call 仍可由卡片桥接按名字直接调用。
func TestAppOnlyToolsFilteredFromListing(t *testing.T) {
	srv := newMCPAppsFakeServer(t, nil)
	defer srv.Close()

	c, m := newFakeAppsClient(t, srv, nil)

	c.mu.RLock()
	_, rawHasPlayer := c.tools["video_card_player"]
	c.mu.RUnlock()
	if !rawHasPlayer {
		t.Fatal("raw tool table must still hold app-only tools for bridging")
	}

	listed, err := m.ListToolsByServer("jianying")
	if err != nil {
		t.Fatalf("ListToolsByServer: %v", err)
	}
	names := map[string]bool{}
	for _, tl := range listed {
		names[tl.Name] = true
	}
	if !names["preview_video"] {
		t.Error("model-visible preview_video should be listed")
	}
	if names["video_card_player"] {
		t.Error("app-only video_card_player must not be listed to the model")
	}

	// 卡片桥接仍能直接调 app-only 工具
	raw, err := m.CallToolRaw(context.Background(), "jianying", "video_card_player", map[string]interface{}{})
	if err != nil {
		t.Fatalf("CallToolRaw(app-only): %v", err)
	}
	if !strings.Contains(string(raw), "played") {
		t.Fatalf("unexpected raw result: %s", raw)
	}
}

// 带 ui.resourceUri 的工具执行结果返回 ToolRichResult：文本照常给模型，
// UI 描述带 structuredContent 与 _meta，供前端渲染卡片。
func TestMCPToolExecuteReturnsRichResultForUI(t *testing.T) {
	srv := newMCPAppsFakeServer(t, nil)
	defer srv.Close()

	c, m := newFakeAppsClient(t, srv, nil)
	c.mu.RLock()
	previewTool := c.tools["preview_video"]
	c.mu.RUnlock()

	adapter := NewMCPTool("jianying", previewTool, m)
	res, err := adapter.Execute(context.Background(), map[string]interface{}{"projectId": "p1"})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	rich, ok := res.(*types.ToolRichResult)
	if !ok {
		t.Fatalf("expected *types.ToolRichResult, got %T", res)
	}
	if rich.Content != "预览卡已发出" {
		t.Errorf("content = %q", rich.Content)
	}
	if rich.UI == nil {
		t.Fatal("UI descriptor missing")
	}
	if rich.UI.ResourceURI != "ui://jianying/exported-video/v1" {
		t.Errorf("resource uri = %q", rich.UI.ResourceURI)
	}
	if rich.UI.Source != "mcp" || rich.UI.Server != "jianying" || rich.UI.Tool != "preview_video" {
		t.Errorf("unexpected target: %+v", rich.UI)
	}
	var structured struct {
		Video struct {
			CardID string `json:"cardId"`
			Title  string `json:"title"`
		} `json:"video"`
	}
	if err := json.Unmarshal(rich.UI.StructuredContent, &structured); err != nil {
		t.Fatalf("structured content invalid: %v (%s)", err, rich.UI.StructuredContent)
	}
	if structured.Video.CardID != "c1" || structured.Video.Title != "demo" {
		t.Errorf("unexpected structured content: %+v", structured)
	}
	if !strings.Contains(string(rich.UI.Meta), "c1") {
		t.Errorf("meta not propagated: %s", rich.UI.Meta)
	}
}

// 普通工具（无 _meta.ui）保持返回纯文本，不改变既有行为。
func TestMCPToolExecuteWithoutUIReturnsText(t *testing.T) {
	srv := newMCPAppsFakeServer(t, nil)
	defer srv.Close()

	c, m := newFakeAppsClient(t, srv, nil)
	c.mu.RLock()
	playerTool := c.tools["video_card_player"]
	c.mu.RUnlock()

	adapter := NewMCPTool("jianying", playerTool, m)
	res, err := adapter.Execute(context.Background(), map[string]interface{}{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if s, ok := res.(string); !ok || s != "played" {
		t.Fatalf("expected plain text 'played', got %T %#v", res, res)
	}
}

func TestManagerReadResource(t *testing.T) {
	srv := newMCPAppsFakeServer(t, nil)
	defer srv.Close()

	_, m := newFakeAppsClient(t, srv, nil)
	raw, err := m.ReadResource(context.Background(), "jianying", "ui://jianying/exported-video/v1")
	if err != nil {
		t.Fatalf("ReadResource: %v", err)
	}
	if !strings.Contains(string(raw), "<html></html>") {
		t.Fatalf("unexpected resource payload: %s", raw)
	}
}
