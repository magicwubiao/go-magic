package types

import (
	"encoding/json"
	"time"
)

type Message struct {
	ID        string    `json:"id,omitempty"`
	Role      string    `json:"role"`
	Content   string    `json:"content"`
	Timestamp time.Time `json:"timestamp,omitempty"`
	// 多模态内容，非空时优先于 Content
	ContentParts []ContentPart `json:"content_parts,omitempty"`
	ChannelID    string        `json:"channel_id,omitempty"`
	From         string        `json:"from,omitempty"`
	ToolCalls    []ToolCall    `json:"tool_calls,omitempty"`
	ToolCallID   string        `json:"tool_call_id,omitempty"` // Required for tool role messages
	// 本轮回复改动的文件（write/delete/batch 等写操作），UI 用于展示"变更的文件"。
	// 注意：仅供会话持久化/展示使用；agent history 里的消息该字段恒为 nil，
	// 序列化给 provider 时因 omitempty 不会泄漏到请求载荷。
	FileOps []FileOp `json:"file_ops,omitempty"`
	// UI-only execution records; never interpreted as provider tool calls.
	ToolCallsSnapshot []ToolExecutionSnapshot `json:"tool_calls_snapshot,omitempty"`
	// UI-only 执行时间线：记录一次回合内"文本段 ↔ 工具调用"的发生顺序，
	// 供前端把思考/工具按时间穿插渲染。持久化后刷新页面仍能还原执行过程。
	TimelineSnapshot []TimelineSegment `json:"streaming_timeline_snapshot,omitempty"`
	// UI-only：本回合的实际执行时长（毫秒）。队列在回合收尾时随 assistant 消息
	// 一起落库，历史回放据此渲染"本回合耗时 X"——此前时长只在流式期间可见，
	// 回合结束即消失。仅供会话持久化/展示使用；omitempty 保证不泄漏给 provider。
	TurnElapsedMS int64 `json:"turn_elapsed_ms,omitempty"`
}

// TimelineSegment 描述回合时间线上的一个片段：文本段记录其结束偏移（end），
// 工具段记录对应的工具调用 ID。前端据此对原始文本做 [start, end) 切片。
type TimelineSegment struct {
	Kind       string `json:"kind"` // "text" | "tool"
	End        int    `json:"end,omitempty"`
	ToolCallID string `json:"toolCallId,omitempty"`
}

// ToolUI 描述一次 MCP 工具调用附带的交互式 UI 资源（MCP Apps / SEP-1865）。
// 工具定义的 _meta.ui.resourceUri 指向 ui:// 资源；前端拿 source+server 回到
// 后端读取资源 HTML，在沙箱 iframe 里渲染，并通过桥接回调 tools/call /
// resources/read 等请求。
//
// StructuredContent / Meta 是 tools/call 原始结果里的结构化内容与元信息，
// 放进快照一起持久化，刷新会话后卡片仍能重建；Server 是所属 mcp.Manager
// 的 server key（独立连接器就是 server 名，插件 MCP 是 OAuthKey）。
type ToolUI struct {
	ResourceURI       string          `json:"resource_uri"`
	Source            string          `json:"source,omitempty"` // mcp（独立连接器）| plugin（插件 MCP）
	Server            string          `json:"server,omitempty"`
	Tool              string          `json:"tool,omitempty"`
	StructuredContent json.RawMessage `json:"structured_content,omitempty"`
	Meta              json.RawMessage `json:"meta,omitempty"`
}

// ToolRichResult 是工具返回给 agent 的富结果：Content 仍然是给模型看的文本，
// UI 非空时 agent 会在 TOOL_RESULT 后追加一条 TOOL_UI 标记，让前端渲染卡片。
// 只有 MCP 工具会返回它；普通工具有字符串或 map 即可。
type ToolRichResult struct {
	Content string
	UI      *ToolUI
}

// ToolExecutionSnapshot retains the observed state, including unfinished calls.
type ToolExecutionSnapshot struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Args     string   `json:"args"`
	Status   string   `json:"status"`
	Success  bool     `json:"success"`
	Duration string   `json:"duration,omitempty"`
	Content  string   `json:"content,omitempty"`
	FileOps  []FileOp `json:"file_ops,omitempty"`
	UI       *ToolUI  `json:"ui,omitempty"`
}

// FileOp 描述一次工具调用对单个文件的操作。Action 取值与后端 extractFileOps
// 保持一致：read / write / delete / list / search / batch / access。
type FileOp struct {
	Action string `json:"action"`
	Path   string `json:"path"`
	Param  string `json:"param,omitempty"`
	// Diff 携带该文件"本轮变更"的 unified diff 文本（仅 write/delete 且
	// 内容可读时生成）。展示用字段，不参与 agent history 序列化；
	// 为空表示无 diff（内容相同 / 二进制 / 超限 / 未配置 workdir）。
	Diff string `json:"diff,omitempty"`
}

// ContentPart represents a part of a multimodal message content
type ContentPart struct {
	Type     string    `json:"type"` // "text", "image_url", "video_url", "audio_url", "file"
	Text     string    `json:"text,omitempty"`
	ImageURL *MediaURL `json:"image_url,omitempty"`
	VideoURL *MediaURL `json:"video_url,omitempty"`
	AudioURL *MediaURL `json:"audio_url,omitempty"`
	File     *FileInfo `json:"file,omitempty"`
}

// MediaURL represents a URL with optional detail level (for images)
type MediaURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"` // "auto", "low", "high" (for images)
}

// FileInfo represents file metadata
type FileInfo struct {
	Name     string `json:"name,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	URL      string `json:"url,omitempty"`
	Size     int64  `json:"size,omitempty"`
	Contents string `json:"contents,omitempty"` // Base64 encoded file contents
}

type ToolCall struct {
	ID        string                 `json:"id"`
	Name      string                 `json:"name"`
	Arguments map[string]interface{} `json:"arguments"`
	// 兼容旧代码
	Type     string   `json:"type,omitempty"`
	Function Function `json:"function,omitempty"`
}

type Function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// GetToolName returns the tool name, trying Function.Name first, then falling back to Name.
// This handles inconsistencies across different providers where some set Function.Name
// and others set only the top-level Name field.
func (tc *ToolCall) GetToolName() string {
	if tc.Function.Name != "" {
		return tc.Function.Name
	}
	return tc.Name
}

// Normalize ensures both Function.Name and Name are populated for consistency.
// After normalization, GetToolName() will return the correct value regardless of
// which field the provider originally set.
func (tc *ToolCall) Normalize() {
	name := tc.GetToolName()
	if name == "" {
		return
	}
	tc.Name = name
	if tc.Function.Name == "" {
		tc.Function.Name = name
	}
	if tc.Function.Arguments == "" && tc.Arguments != nil {
		if argsBytes, err := json.Marshal(tc.Arguments); err == nil {
			tc.Function.Arguments = string(argsBytes)
		}
	}
}

type ChatResponse struct {
	Content   string     `json:"content"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
}
