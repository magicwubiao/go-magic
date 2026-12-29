package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/magicwubiao/go-magic/internal/mcp"
	"github.com/magicwubiao/go-magic/pkg/types"
)

// ============================================================================
// MCP Apps（SEP-1865）桥接接口
//
// 工具定义带 `_meta.ui.resourceUri`（如剪映的 ui://jianying/exported-video/v1）
// 时，工具执行结果里会附带 types.ToolUI。前端把资源 HTML 渲染在沙箱 iframe 里，
// 卡片自身的 tools/call、resources/read 等请求经 postMessage 转到这里，再由
// 本进程代理回对应的 mcp.Manager（独立连接器 / 插件 MCP 两个池子）。
//
// 安全边界：
//   - 两个接口都需要会话鉴权（requireAuth）；
//   - read 只允许读取 MCP 资源 scheme（ui:// 或服务端自定义 scheme），拒绝
//     file:// 与 http(s):// 这类可能被用来探测本机/外网的地址；
//   - 只读取工具白名单里存在的 server（Manager 找不到直接报错）。
// ============================================================================

const mcpAppRequestBodyLimit = 1 << 20 // 1 MiB：桥接请求都是小 JSON

// decodeToolUIPayload 解码 agent 流里 TOOL_UI 标记携带的 base64(JSON)。
// 任何一步失败都返回 nil（标记损坏/被截断时静默跳过，不影响正文）。
func decodeToolUIPayload(b64 string) *types.ToolUI {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil || len(raw) == 0 {
		return nil
	}
	var ui types.ToolUI
	if err := json.Unmarshal(raw, &ui); err != nil {
		return nil
	}
	if strings.TrimSpace(ui.ResourceURI) == "" {
		return nil
	}
	return &ui
}

type mcpAppRequest struct {
	Source    string                 `json:"source"`
	Server    string                 `json:"server"`
	URI       string                 `json:"uri"`
	Name      string                 `json:"name"`
	Arguments map[string]interface{} `json:"arguments"`
}

// mcpAppManager 按 source 取对应的 Manager：
//   - mcp / 空：独立连接器（config.json 的 mcp.servers、/api/mcp 添加的）
//   - plugin：插件 MCP（Server 是 agentplugin.OAuthKey，形如 plugin:<插件>/<条目>）
func (s *Server) mcpAppManager(source string) (*mcp.Manager, error) {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "", "mcp", "standalone":
		if s.mcpMgr == nil {
			return nil, fmt.Errorf("MCP manager not initialized")
		}
		return s.mcpMgr, nil
	case "plugin":
		if s.pluginMCPMgr == nil {
			return nil, fmt.Errorf("plugin MCP manager not initialized")
		}
		return s.pluginMCPMgr, nil
	default:
		return nil, fmt.Errorf("unknown MCP source %q", source)
	}
}

// validateMCPResourceURI：交互卡片只能读 MCP 资源，拒绝 file/http(s) 等
// 可能被拿来做本地文件探测或外网请求的地址。
func validateMCPResourceURI(uri string) error {
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return fmt.Errorf("resource uri is required")
	}
	scheme := uri
	if i := strings.Index(uri, "://"); i >= 0 {
		scheme = uri[:i]
	} else {
		return fmt.Errorf("resource uri must include a scheme")
	}
	switch strings.ToLower(scheme) {
	case "file", "http", "https", "data", "javascript", "blob":
		return fmt.Errorf("resource scheme %q is not allowed", scheme)
	}
	return nil
}

func decodeMCPAppRequest(w http.ResponseWriter, r *http.Request) (*mcpAppRequest, bool) {
	if r.Method != http.MethodPost {
		jsonError(w, http.StatusMethodNotAllowed, "method not allowed")
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, mcpAppRequestBodyLimit+1))
	if err != nil {
		jsonError(w, http.StatusBadRequest, "failed to read request body")
		return nil, false
	}
	if len(body) > mcpAppRequestBodyLimit {
		jsonError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return nil, false
	}
	var req mcpAppRequest
	if err := json.Unmarshal(body, &req); err != nil {
		jsonError(w, http.StatusBadRequest, "invalid JSON body")
		return nil, false
	}
	if strings.TrimSpace(req.Server) == "" {
		jsonError(w, http.StatusBadRequest, "server is required")
		return nil, false
	}
	return &req, true
}

// handleMCPAppRead：POST /api/mcp/apps/read
// 读取 MCP 资源并原样返回 resources/read 的 result（{contents:[...]}）。
func (s *Server) handleMCPAppRead(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeMCPAppRequest(w, r)
	if !ok {
		return
	}
	if err := validateMCPResourceURI(req.URI); err != nil {
		jsonError(w, http.StatusBadRequest, err.Error())
		return
	}
	mgr, err := s.mcpAppManager(req.Source)
	if err != nil {
		jsonError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	raw, err := mgr.ReadResource(ctx, req.Server, req.URI)
	if err != nil {
		jsonError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeRawJSON(w, raw)
}

// handleMCPAppCall：POST /api/mcp/apps/call
// 把卡片 iframe 发起的 tools/call 代理到 MCP server，并原样返回 result。
// 不自动重试（卡片里的操作可能有副作用，失败由卡片自己处理）。
func (s *Server) handleMCPAppCall(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeMCPAppRequest(w, r)
	if !ok {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		jsonError(w, http.StatusBadRequest, "tool name is required")
		return
	}
	args := req.Arguments
	if args == nil {
		args = map[string]interface{}{}
	}
	mgr, err := s.mcpAppManager(req.Source)
	if err != nil {
		jsonError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	// 卡片里的播放/连接类调用可能等待 WebRTC 建连，给足 3 分钟预算。
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	raw, err := mgr.CallToolRaw(ctx, req.Server, name, args)
	if err != nil {
		jsonError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeRawJSON(w, raw)
}

func writeRawJSON(w http.ResponseWriter, raw json.RawMessage) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if len(raw) == 0 || !json.Valid(raw) {
		raw = json.RawMessage(`{}`)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}
