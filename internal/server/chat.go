package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/magicwubiao/go-magic/internal/agent"
	"github.com/magicwubiao/go-magic/internal/provider"
	"github.com/magicwubiao/go-magic/internal/session"
	"github.com/magicwubiao/go-magic/pkg/log"
	"github.com/magicwubiao/go-magic/pkg/types"
)

// truncateRunes 按 rune 边界安全截断（不含省略号后缀）。
// 字节截断（s[:200]）会把多字节 UTF-8 字符切成两半，中文内容直接产生
// 乱码（U+FFFD）。所有进入展示/落库/prompt 链路的内容截断都必须走这里。
// max 按字符数计；字节数超限但字符数未超时不截断。
func truncateRunes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}

	if s.provider == nil {
		http.Error(w, "provider not configured", 400)
		return
	}

	var req struct {
		Message   string `json:"message"`
		SessionID string `json:"session_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request", 400)
		return
	}

	sessionID := req.SessionID
	if sessionID == "" {
		sessionID = uuid.New().String()
	}

	aiAgent := s.getOrCreateAgent(sessionID)
	if aiAgent == nil {
		http.Error(w, "LLM provider not configured. Please set up a provider in Settings.", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// Disable server-wide WriteTimeout for SSE streams (long-running connections)
	rc := http.NewResponseController(w)
	rc.SetWriteDeadline(time.Time{})

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", 500)
		return
	}

	sseW := newSSEWriter(w, flusher)
	writeSSE := sseW.Write

	// Flush headers immediately so the client/proxy knows the stream is alive.
	writeSSE("data: {\"type\":\"connected\"}\n\n")

	// 注册本 session 的审批 SSE 推送回调：当 ApprovalHook 创建 pending 时，
	// 立即向当前 SSE 流推送 approval_required 事件，前端在对话流内渲染审批卡片。
	defer s.registerApprovalSSEHandler(sessionID, writeSSE)()
	defer s.registerClarifySSEHandler(sessionID, writeSSE)()

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	defer sseW.Close()

	// 本轮"变更的文件"快照跟踪器：经 ctx 注入 agent 的工具执行路径
	// （见 fileops.go），写前快照 + 结束时按磁盘净变化产出带 diff 的列表。
	turnOps := NewTurnFileOpTracker()
	ctx = agent.WithToolOps(ctx, turnOps)

	// Start heartbeat to prevent proxy/browser timeout
	heartbeatDone := make(chan struct{})
	safeGo(func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if !writeSSE("data: {\"type\":\"ping\"}\n\n") {
					cancel()
					return
				}
			case <-heartbeatDone:
				return
			case <-ctx.Done():
				return
			}
		}
	})

	// Check if agent supports streaming
	_, supportsStream := s.provider.(provider.StreamingToolCaller)
	if !supportsStream {
		// Fall back to non-streaming via agent (which still executes tools)
		resp, err := aiAgent.RunConversation(ctx, req.Message)
		if err != nil {
			writeSSE("data: {\"error\":\"" + fmt.Sprintf("%v", err) + "\"}\n\n")
			// 失败轮次也要保留已执行的工作：从 agent history 提取本轮已完成的
			// 工具调用/结果（partial），与流式路径行为一致，避免整轮工作丢失。
			partial := extractPartialTurnText(aiAgent.GetHistory(), req.Message)
			if partial != "" {
				partial = fmt.Sprintf("⚠️ 对话在此轮执行中途出错（%s），以下为出错前已完成的操作记录：\n\n%s",
					err.Error(), partial)
			}
			s.persistTurnMessagesWithPartial(aiAgent, sessionID, req.Message, "", partial, nil)
			s.recordUsage(aiAgent, sessionID)
			return
		}

		// Send content word by word for pseudo-streaming
		words := strings.Split(resp, "")
		clientGone := false
		for _, word := range words {
			select {
			case <-ctx.Done():
				// 客户端断开/超时时回复已完整生成，仍要落库，避免整轮丢失
				clientGone = true
			default:
			}
			if clientGone {
				break
			}
			data, _ := json.Marshal(map[string]string{"delta": word})
			writeSSE("data: " + string(data) + "\n\n")
		}

		// Save user & assistant messages to session store（即使发送中途断开也保存完整回复）
		s.persistTurnMessages(aiAgent, sessionID, req.Message, resp)
		s.recordUsage(aiAgent, sessionID)

		if !clientGone {
			writeSSE("data: {\"done\":true}\n\n")
		}
		return
	}

	// Pre-compiled regexes for parsing agent stream markers
	toolStartRe := regexp.MustCompile(`>>>TOOL_START\|([^|]+)\|([\s\S]*?)<<<`)
	toolResultRe := regexp.MustCompile(`>>>TOOL_RESULT_START\|([^|]+)\|([^|]+)\|([^|]+)<<<\n?([\s\S]*?)\n?>>>TOOL_RESULT_END<<<`)
	toolUIRe := regexp.MustCompile(`>>>TOOL_UI\|([^|]+)\|([A-Za-z0-9+/=]+)<<<`)

	// extractFileOps 为包级函数（见 fileops.go），此处直接调用：
	// 从工具参数/结果中提取文件操作信息，事件透传给前端。
	// 变更统计已由注入 ctx 的 turnOps 观察者接管（见上方 WithToolOps），
	// 此处不再做结果驱动的动作记录。
	// Real streaming — use agent's RunConversationStream which handles tool execution loop
	var fullResponse strings.Builder
	// executedSteps 记录本轮已执行的工具调用与结果摘要。流式 handler 会把
	// TOOL_START/TOOL_RESULT 标记转发给前端但不写入 fullResponse，因此一旦
	// 中途出错且无文本输出（例如 exceeded maximum turns），fullResponse 为空，
	// persistTurnMessages 的空内容保护会把整轮已执行的工作丢弃。此摘要在
	// 出错时作为 assistant 部分内容落库，保证"错误后已执行的对话不丢失"。
	var executedSteps strings.Builder
	streamErr := aiAgent.RunConversationStream(ctx, req.Message, func(content string, done bool) {
		if done {
			// Stream finished — closing think tag (if any) already sent by agent
			return
		}
		if content == "" {
			return
		}
		select {
		case <-ctx.Done():
			return
		default:
		}

		// Check for TURN_START marker (multi-turn tool loop) — skip silently
		if strings.TrimSpace(content) == ">>>TURN_START<<<" {
			return
		}

		// Check if this is a tool start event
		if strings.Contains(content, ">>>TOOL_START|") {
			matches := toolStartRe.FindStringSubmatch(content)
			if len(matches) > 2 {
				toolName := matches[1]
				argsStr := matches[2]
				fileOps := extractFileOps(toolName, argsStr, "")
				var argsParsed interface{} = argsStr
				if json.Valid([]byte(argsStr)) {
					_ = json.Unmarshal([]byte(argsStr), &argsParsed)
				}
				argsSummary := strings.TrimSpace(argsStr)
				if len(argsSummary) > 200 {
					argsSummary = truncateRunes(argsSummary, 200) + "..."
				}
				fmt.Fprintf(&executedSteps, "tool_call: %s(%s)\n", toolName, argsSummary)
				data, _ := json.Marshal(map[string]interface{}{
					"type":      "tool_start",
					"name":      toolName,
					"args":      argsParsed,
					"args_text": argsStr,
					"file_ops":  fileOps,
				})
				writeSSE("data: " + string(data) + "\n\n")
				return
			}
		}

		// Check if this is a tool result event
		if strings.Contains(content, ">>>TOOL_RESULT_START|") {
			matches := toolResultRe.FindStringSubmatch(content)
			if len(matches) > 4 {
				toolName := matches[1]
				successStr := matches[2]
				duration := matches[3]
				toolContent := strings.TrimSpace(matches[4])
				success := successStr == "true"
				fileOps := extractFileOps(toolName, "{}", toolContent)
				// 识别 todo_tool 调用，用于触发实时待办刷新
				todoChanged := false
				tnLower := strings.ToLower(toolName)
				if strings.Contains(tnLower, "todo") || strings.Contains(tnLower, "task") {
					todoChanged = true
				}
				resultSummary := toolContent
				if len(resultSummary) > 400 {
					resultSummary = truncateRunes(resultSummary, 400) + "...(truncated)"
				}
				fmt.Fprintf(&executedSteps, "tool_result %s: %s\n", toolName, resultSummary)
				data, _ := json.Marshal(map[string]interface{}{
					"type":         "tool_result",
					"name":         toolName,
					"success":      success,
					"duration":     duration,
					"content":      toolContent,
					"file_ops":     fileOps,
					"todo_changed": todoChanged,
				})
				writeSSE("data: " + string(data) + "\n\n")
				return
			}
		}

		// MCP Apps 交互卡片描述（紧跟在 TOOL_RESULT 之后，不写入 fullResponse）
		if strings.Contains(content, ">>>TOOL_UI|") {
			if matches := toolUIRe.FindStringSubmatch(content); len(matches) > 2 {
				if ui := decodeToolUIPayload(matches[2]); ui != nil && ui.ResourceURI != "" {
					data, _ := json.Marshal(map[string]interface{}{
						"type": "tool_ui",
						"name": matches[1],
						"ui":   ui,
					})
					writeSSE("data: " + string(data) + "\n\n")
				}
			}
			return
		}

		// Regular content (includes <think> tags for reasoning/thinking process)
		fullResponse.WriteString(content)
		data, _ := json.Marshal(map[string]string{"delta": content})
		writeSSE("data: " + string(data) + "\n\n")
	})
	close(heartbeatDone)
	if streamErr != nil {
		data, _ := json.Marshal(map[string]string{"error": streamErr.Error()})
		writeSSE("data: " + string(data) + "\n\n")
	}

	// 本轮"变更的文件"（写前快照 + 净 diff）：先算一次，同时用于 done
	// 事件的 file_ops 与落库 —— 前端收到 done 即可拿到带 diff 的列表。
	finalOps := turnOps.Result()
	doneData, _ := json.Marshal(map[string]interface{}{"done": true, "file_ops": finalOps})
	writeSSE("data: " + string(doneData) + "\n\n")

	// Save user & assistant messages to session store。
	// fix: 流式路径此前完全不落库，导致 Web 对话刷新后丢失；
	// 即使流式出错，也保留已生成的部分内容。
	// fix2: 错误发生在工具循环中且无文本输出时（例如 exceeded maximum turns），
	// fullResponse 为空、空内容保护会丢弃整轮工作。此处将已执行的工具调用/
	// 结果摘要作为 partial 落库，保证"错误后已执行的对话不丢失"。
	partial := ""
	if streamErr != nil && strings.TrimSpace(fullResponse.String()) == "" {
		if executedSteps.Len() > 0 {
			partial = fmt.Sprintf("⚠️ 对话在此轮执行中途出错（%s），以下为出错前已完成的操作记录：\n\n%s",
				streamErr.Error(), strings.TrimRight(executedSteps.String(), "\n"))
		} else {
			partial = extractPartialTurnText(aiAgent.GetHistory(), req.Message)
			if partial != "" {
				partial = fmt.Sprintf("⚠️ 对话在此轮执行中途出错（%s），以下为出错前已完成的操作记录：\n\n%s",
					streamErr.Error(), partial)
			}
		}
	}
	s.persistTurnMessagesWithPartial(aiAgent, sessionID, req.Message, fullResponse.String(), partial, finalOps)

	// Record usage statistics after stream completes
	s.recordUsage(aiAgent, sessionID)
}

// partialTurnInjectionPrefixes are synthetic user messages the agent injects
// itself (turn-cap summary requests). When locating the start of the current
// turn inside agent history we must skip these, otherwise we would attribute
// the injected prompt as the user's input.
var partialTurnInjectionPrefixes = []string{
	"You have reached the maximum number of turns",
	"Please provide a final summary",
}

// extractPartialTurnText reconstructs what actually happened during the current
// turn from the agent's in-memory history (tool calls + tool results + any
// assistant narration). It is used when a turn fails mid-way (e.g. exceeded
// maximum turns, provider error) so already-executed work is not lost from the
// persisted session.
func extractPartialTurnText(history []types.Message, userInput string) string {
	start := -1
	for i := len(history) - 1; i >= 0; i-- {
		m := history[i]
		if m.Role != "user" {
			continue
		}
		// Skip agent-injected summary prompts.
		injected := false
		for _, p := range partialTurnInjectionPrefixes {
			if strings.HasPrefix(m.Content, p) {
				injected = true
				break
			}
		}
		if injected {
			continue
		}
		start = i
		break
	}
	if start < 0 {
		return ""
	}

	var b strings.Builder
	for _, m := range history[start+1:] {
		switch m.Role {
		case "assistant":
			text := strings.TrimSpace(m.Content)
			if len(m.ToolCalls) == 0 {
				if text != "" {
					// NOTE: avoid square brackets — this text is persisted as
					// assistant content and reaches the LLM next turn. GLM
					// mimics "[role] ..." and starts wrapping its own replies.
					fmt.Fprintf(&b, "assistant: %s\n", text)
				}
				continue
			}
			if text != "" {
				fmt.Fprintf(&b, "assistant: %s\n", text)
			}
			for _, tc := range m.ToolCalls {
				argsStr := tc.Function.Arguments
				if argsStr == "" && tc.Arguments != nil {
					if jb, err := json.Marshal(tc.Arguments); err == nil {
						argsStr = string(jb)
					}
				}
				argsStr = strings.TrimSpace(argsStr)
				if len(argsStr) > 200 {
					argsStr = truncateRunes(argsStr, 200) + "..."
				}
				fmt.Fprintf(&b, "tool_call: %s(%s)\n", tc.GetToolName(), argsStr)
			}
		case "tool":
			content := strings.TrimSpace(m.Content)
			if len(content) > 400 {
				content = truncateRunes(content, 400) + "...(truncated)"
			}
			fmt.Fprintf(&b, "tool_result %s: %s\n", m.ToolCallID, content)
		}
	}
	return strings.TrimSpace(b.String())
}

// persistTurnMessages 将一轮对话（user + assistant）持久化到 session store。
// 统一使用 background context：DB 写入不应继承 SSE 请求的超时/取消信号，
// 否则长对话或客户端断开时会导致保存失败、对话丢失（context deadline exceeded）。
//
// 空内容保护：assistant 内容为空时不落库，避免中断/失败后下次打开出现空白回答；
// 此时仅保存用户消息，便于用户重试。会话行不存在时自动创建，避免静默丢弃。
func (s *Server) persistTurnMessages(aiAgent *agent.Agent, sessionID, userMsg, assistantMsg string) {
	s.persistTurnMessagesWithPartial(aiAgent, sessionID, userMsg, assistantMsg, "", nil)
}

// persistTurnMessagesWithPartial 在 persistTurnMessages 基础上支持 partial：
// 当一轮对话中途失败（如 exceeded maximum turns、provider 报错）时，partial
// 携带从 agent history 提取的"已执行过程"（工具调用+结果+中间叙述），作为
// assistant 消息落库，避免已执行的工作从会话中消失。
//
// fileOps 携带本轮工具调用"变更的文件"（write/delete/batch 等写操作），
// 一并写入 assistant 消息的 FileOps 字段供前端展示；为 nil 时不附加。
func (s *Server) persistTurnMessagesWithPartial(aiAgent *agent.Agent, sessionID, userMsg, assistantMsg, partial string, fileOps []types.FileOp) {
	if s.sessionStore == nil || aiAgent == nil {
		return
	}
	bgCtx := context.Background()
	sess, err := s.sessionStore.LoadSession(bgCtx, sessionID)
	if err != nil {
		// 会话不存在（例如 /api/chat/stream 未先走创建接口）时自动补建，
		// 而不是放弃保存导致整轮对话丢失。
		if err.Error() == "sql: no rows in result set" {
			now := time.Now()
			sess = &session.Session{
				ID:        sessionID,
				Profile:   s.cfgProfile(),
				Platform:  "web",
				Model:     s.cfgCurrentModel(),
				CreatedAt: now,
				UpdatedAt: now,
				Messages:  []types.Message{},
			}
		} else {
			log.Warnf("[Chat] failed to load session %s for persistence: %v", sessionID, err)
			return
		}
	}
	now := time.Now()
	if strings.TrimSpace(userMsg) != "" {
		sess.Messages = append(sess.Messages, types.Message{
			Role:      "user",
			Content:   userMsg,
			Timestamp: now,
		})
	}
	// 关键：assistant 为空不追加 —— 中断/异常的空回复不该出现在历史里；
	// 但若携带 partial（本轮已执行的工具调用/结果摘要），则以 partial 落库，
	// 保证出错前已完成的工作可追溯（用户重试时上下文也不丢）。
	if strings.TrimSpace(assistantMsg) != "" {
		sess.Messages = append(sess.Messages, types.Message{
			Role:      "assistant",
			Content:   assistantMsg,
			Timestamp: now,
			FileOps:   fileOps,
		})
	} else if strings.TrimSpace(partial) != "" {
		sess.Messages = append(sess.Messages, types.Message{
			Role:      "assistant",
			Content:   partial,
			Timestamp: now,
			FileOps:   fileOps,
		})
	}
	inputTokens, outputTokens, cacheTokens := aiAgent.GetTokenStats()
	sess.InputTokens += inputTokens
	sess.OutputTokens += outputTokens
	sess.CacheReadTokens += cacheTokens
	sess.UpdatedAt = now
	if err := s.sessionStore.SaveSession(bgCtx, sess); err != nil {
		log.Errorf("[Chat] failed to save session %s: %v", sessionID, err)
	}
}

// turnTokenDelta 返回该会话自上次记账以来新增的 token，并推进基线。
//
// agent 的 GetTokenStats 是"会话级累计值"，而记账要的是"本回合增量"，因此
// 必须用基线差。同一份 delta 只能取一次（第二次必然是 0）——调用方取到后要
// 同时用于 usage 记账与会话 token 落库，不能各取一遍。
func (s *Server) turnTokenDelta(sessionID string) (int, int, int) {
	a := s.lookupAgent(sessionID)
	if a == nil {
		return 0, 0, 0
	}
	in, out, cache := a.GetTokenStats()

	s.sessionTokensMu.Lock()
	prev, ok := s.sessionTokens[sessionID]
	if !ok {
		prev = [3]int{0, 0, 0}
	}
	s.sessionTokens[sessionID] = [3]int{in, out, cache}
	s.sessionTokensMu.Unlock()

	// 累计值变小只可能是 agent 实例被重建 / 统计被重置：此时当前值本身就是
	// 本回合的全新消耗，按全量计，避免负 delta 把已有统计冲减掉。
	dIn, dOut, dCache := in-prev[0], out-prev[1], cache-prev[2]
	if dIn < 0 {
		dIn = in
	}
	if dOut < 0 {
		dOut = out
	}
	if dCache < 0 {
		dCache = cache
	}
	return dIn, dOut, dCache
}

func (s *Server) recordUsage(aiAgent *agent.Agent, sessionID string) {
	if s.usageMgr == nil || aiAgent == nil {
		return
	}
	deltaInput, deltaOutput, _ := s.turnTokenDelta(sessionID)

	// Only record if there are new tokens consumed in this turn
	if deltaInput > 0 || deltaOutput > 0 {
		model := s.cfgCurrentModel()
		if model == "" {
			model = "unknown"
		}
		provider := s.cfgProvider()
		if provider == "" {
			provider = "unknown"
		}
		s.usageMgr.Record(deltaInput, deltaOutput, model, provider, sessionID)
	}
}

// accountTurnUsage 为一个刚结束的回合记账：既写全局用量统计（/usage 页面的
// 数据源），也把增量累加进会话自身的 token 字段（会话详情/上下文估算用）。
//
// 队列路径（Web 会话）必须显式调用它——回合跑在 worker 里，不再经过
// handleChatStream 那套收尾，漏掉这一步 /usage 页面就永远没有新数据。
func (s *Server) accountTurnUsage(sessionID string) {
	dIn, dOut, dCache := s.turnTokenDelta(sessionID)
	if dIn <= 0 && dOut <= 0 && dCache <= 0 {
		return
	}
	if dIn > 0 || dOut > 0 {
		model := s.cfgCurrentModel()
		if model == "" {
			model = "unknown"
		}
		provider := s.cfgProvider()
		if provider == "" {
			provider = "unknown"
		}
		if s.usageMgr != nil {
			s.usageMgr.Record(dIn, dOut, model, provider, sessionID)
		}
	}
	if s.sessionStore == nil {
		return
	}
	// 增量记账：只 UPDATE token 列，不 LoadSession 回读几 MB 的 messages
	// 大字段再全量重写（几百轮长任务里那是每回合一次 O(n) 读 + O(n) 写）。
	//
	// 第三个实参是**会话的客户端平台**，不是 LLM 供应商：这里必须是 "web"。
	// 曾经错传 s.cfgProvider()（供应商名，如 mimo / huoshan）——它会覆盖
	// sessions.platform，而前端按 `source === 'web'` 过滤侧栏/搜索/目录分组，
	// 于是每跑完一个回合，会话就从侧栏和"按工作目录查看会话"里消失，残留
	// 条目的标题也不再更新。只有"会话行不存在"时才会用到它（兜底 INSERT）。
	_ = s.sessionStore.SaveSessionDataFromMap(context.Background(), sessionID, "web", dIn, dOut, dCache)
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}

	var req struct {
		Message   string                   `json:"message"`
		SessionID string                   `json:"session_id"`
		Model     string                   `json:"model"`
		Messages  []map[string]interface{} `json:"messages"`
		Tools     []map[string]interface{} `json:"tools"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request", 400)
		return
	}

	if s.provider == nil {
		http.Error(w, "provider not configured", 400)
		return
	}

	sessionID := req.SessionID
	if sessionID == "" {
		sessionID = uuid.New().String()
	}

	// Get or create agent
	aiAgent := s.getOrCreateAgent(sessionID)
	if aiAgent == nil {
		http.Error(w, "LLM provider not configured. Please set up a provider in Settings.", http.StatusServiceUnavailable)
		return
	}

	// Check if last message has tool_calls (tool result flow)
	var hasToolCalls bool
	var toolCalls []interface{}
	if len(req.Messages) > 0 {
		lastMsg := req.Messages[len(req.Messages)-1]
		if tc, ok := lastMsg["tool_calls"].([]interface{}); ok && len(tc) > 0 {
			hasToolCalls = true
			toolCalls = tc
		}
	}

	if hasToolCalls {
		// Process tool results
		toolMessages := make([]map[string]interface{}, 0)
		for _, tc := range toolCalls {
			if tcMap, ok := tc.(map[string]interface{}); ok {
				funcName := ""
				funcArgs := ""
				if fn, ok := tcMap["function"].(map[string]interface{}); ok {
					funcName, _ = fn["name"].(string)
					funcArgs, _ = fn["arguments"].(string)
				}
				// Execute the tool
				argsMap := map[string]interface{}{}
				if funcArgs != "" {
					json.Unmarshal([]byte(funcArgs), &argsMap)
				}
				result, err := s.toolReg.Execute(context.Background(), funcName, argsMap)
				content := "Tool executed successfully"
				if err != nil {
					content = fmt.Sprintf("Error: %v", err)
				} else if result != nil {
					if b, err := json.Marshal(result); err == nil {
						content = string(b)
					}
				}
				toolMessages = append(toolMessages, map[string]interface{}{
					"role":         "tool",
					"tool_call_id": tcMap["id"],
					"content":      content,
				})
			}
		}
		response := map[string]interface{}{
			"id":            fmt.Sprintf("msg_%d", time.Now().UnixNano()),
			"content":       "",
			"model":         s.cfgCurrentModel(),
			"tool_messages": toolMessages,
		}
		jsonResponse(w, response)
		return
	}

	// Run agent conversation
	respContent, err := aiAgent.RunConversation(context.Background(), req.Message)
	if err != nil {
		// 失败轮次也要保留已执行的工作：从 agent history 提取本轮已完成的
		// 工具调用/结果（partial），避免整轮工作丢失。
		partial := extractPartialTurnText(aiAgent.GetHistory(), req.Message)
		if partial != "" {
			partial = fmt.Sprintf("⚠️ 对话在此轮执行中途出错（%s），以下为出错前已完成的操作记录：\n\n%s",
				err.Error(), partial)
		}
		s.persistTurnMessagesWithPartial(aiAgent, sessionID, req.Message, "", partial, nil)
		s.recordUsage(aiAgent, sessionID)
		http.Error(w, fmt.Sprintf("agent error: %v", err), 500)
		return
	}

	// Save to session store with token usage
	s.persistTurnMessages(aiAgent, sessionID, req.Message, respContent)

	// Record usage statistics
	s.recordUsage(aiAgent, sessionID)

	response := map[string]interface{}{
		"id":      fmt.Sprintf("msg_%d", time.Now().UnixNano()),
		"content": respContent,
		"model":   s.cfgCurrentModel(),
	}

	jsonResponse(w, response)
}
