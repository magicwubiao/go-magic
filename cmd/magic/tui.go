package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/lipgloss"
	"github.com/google/uuid"

	"github.com/magicwubiao/go-magic/internal/agent"
	"github.com/magicwubiao/go-magic/internal/approval"
	"github.com/magicwubiao/go-magic/internal/cortex"
	"github.com/magicwubiao/go-magic/internal/kanban"
	"github.com/magicwubiao/go-magic/internal/provider"
	"github.com/magicwubiao/go-magic/internal/session"
	"github.com/magicwubiao/go-magic/internal/skills"
	"github.com/magicwubiao/go-magic/internal/tool"
	"github.com/magicwubiao/go-magic/pkg/config"
	"github.com/magicwubiao/go-magic/pkg/utils"
)

// ---------------------------------------------------------------------------
// ChatMessage represents a single message displayed in the TUI
// ---------------------------------------------------------------------------

// ChatMessage represents a message in the chat
type ChatMessage struct {
	Role         string // "user", "assistant", "system", "tool", "error"
	Content      string
	Reasoning    string // assistant role: <think> reasoning trail (tags stripped)
	Timestamp    time.Time
	Streaming    bool          // true if currently being streamed
	ToolName     string        // tool role: the tool name (e.g. "web_search")
	ToolDuration time.Duration // tool role: execution duration
	ToolSuccess  bool          // tool role: whether the tool succeeded
	ToolArgs     string        // tool role: abbreviated arguments
}

// ---------------------------------------------------------------------------
// Internal BubbleTea messages
// ---------------------------------------------------------------------------

type streamMsg struct {
	content string
	done    bool
}

type errMsg struct{ err error }

type responseMsg struct{ content string }

type statusMsg struct{ text string }

type newSessionMsg struct{}

type clearMsg struct{}

type appendUserMsg struct{ text string }

type appendAssistantMsg struct{ text string }

// ---------------------------------------------------------------------------
// Styles
// ---------------------------------------------------------------------------

var (
	// 主题背景色（统一深色主题）
	themeBg = lipgloss.Color("#1a1a2e")

	systemStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#facc15"))

	errorStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#f87171"))

	toolStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#9ca3af"))

	toolNameStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#67e8f9")).
			Bold(true)

	toolSuccessStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#4ade80"))

	toolErrorStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#f87171"))

	toolDimStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#6b7280"))

	toolContentStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#d1d5db"))

	statusBarStyle = lipgloss.NewStyle().
			Background(themeBg).
			Foreground(lipgloss.Color("#9ca3af"))

	inputPromptStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#4ade80")).
				Bold(true)

	// 审批提示条：黄底黑字，必须在深色终端里足够显眼（用户只有几秒反应时间）。
	approvalPromptStyle = lipgloss.NewStyle().
				Background(lipgloss.Color("#facc15")).
				Foreground(lipgloss.Color("#111827")).
				Bold(true)

	// --- 展示增强样式 ---

	// 消息角色标签
	labelUserStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#4ade80")).
			Bold(true)

	labelAssistantStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#00d2ff")).
				Bold(true)

	// 时间戳（淡灰色，弱化）
	timeStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#52525b"))

	// 消息左边竖线
	lineStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#374151"))

	// 用户消息内容
	userContentStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#d1d5db"))

	// 占位/弱文本（thinking、no text output 等）
	placeholderStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#6b7280")).
				Italic(true)

	// 思考过程：标签（紫色加粗）
	thinkingLabelStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("#8b5cf6"))

	// 思考过程：内容（淡紫斜体，弱化区分于正文）
	thinkingStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#a78bfa")).
			Italic(true)

	// 思考过程：截断省略提示
	thinkingFoldStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#6b7280")).
				Italic(true)

	// 标题栏中的模式标签
	modeTagStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#9ca3af")).
			Background(themeBg)

	codingModeTagStyle = lipgloss.NewStyle().
				Bold(true).
				Foreground(lipgloss.Color("#f97316")).
				Background(themeBg)

	// 状态栏：模式/流式开关高亮
	statusModeStyle = lipgloss.NewStyle().
			Bold(true).
			Foreground(lipgloss.Color("#00d2ff")).
			Background(themeBg)

	statusStreamOnStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#4ade80")).
				Background(themeBg)

	statusStreamOffStyle = lipgloss.NewStyle().
				Foreground(lipgloss.Color("#6b7280")).
				Background(themeBg)

	statusTextStyle = lipgloss.NewStyle().
			Foreground(lipgloss.Color("#9ca3af")).
			Background(themeBg)
)

// ---------------------------------------------------------------------------
// Markdown renderer (glamour)
// ---------------------------------------------------------------------------

var mdRenderer *glamour.TermRenderer

func init() {
	// Initial renderer with default width; will be re-created on resize
	initMarkdownRenderer(120)
}

func initMarkdownRenderer(width int) {
	if width < 40 {
		width = 40
	}
	if width > 200 {
		width = 200
	}
	r, err := glamour.NewTermRenderer(
		glamour.WithAutoStyle(),
		glamour.WithWordWrap(width),
	)
	if err != nil {
		mdRenderer = nil
	} else {
		mdRenderer = r
	}
}

func renderMarkdown(text string) string {
	if mdRenderer == nil {
		return text
	}
	out, err := mdRenderer.Render(text)
	if err != nil {
		return text
	}
	return strings.TrimSpace(out)
}

// ---------------------------------------------------------------------------
// TUIModel
// ---------------------------------------------------------------------------

// TUIModel is the main BubbleTea model
type TUIModel struct {
	// Core dependencies (set before Run)
	agent       *agent.Agent
	registry    *tool.Registry
	store       *session.Store
	cfg         *config.Config
	goalManager *agent.GoalManager

	// UI components
	viewport viewport.Model
	input    textinput.Model
	spinner  spinner.Model

	// State
	messages    []ChatMessage
	sessionID   string
	sessionNum  int
	modelName   string
	streaming   bool
	streamBuf   *strings.Builder
	cancel      context.CancelFunc
	ctx         context.Context
	quitting    bool
	width       int
	height      int
	streamingOn bool

	// History for input
	inputHistory []string
	historyIdx   int

	// Status bar
	statusText string

	// Mode: "chat" (default) or "coding"
	codingMode bool

	// Undo support
	lastUserInput string

	// Channel for goroutine -> BubbleTea communication
	streamCh chan tea.Msg

	// pendingApproval 是当前等待用户回答的审批请求（nil = 没有待审批）。
	// 审批钩子在 agent goroutine 里阻塞等待 reply，TUI 在 Update 里按键回答。
	pendingApproval *approvalRequestMsg

	// Performance optimization: track if content needs re-render
	contentDirty bool
}

// approvalRequestMsg 把一次审批请求从 agent goroutine 送到 BubbleTea 主循环。
//
// 为什么需要它：审批钩子在 agent 的 goroutine 里同步调用（工具执行前），而
// bubbletea 独占 stdin/屏幕。钩子直接读 stdin 会花屏并阻塞到超时；所以 TUI
// 注入一个 promptFunc，把问题 Send 进主循环、在 reply 上阻塞等答案。
type approvalRequestMsg struct {
	command string
	reason  string
	risk    approval.RiskLevel
	reply   chan bool
}

// answer 回答审批请求（幂等：只有第一次生效）。
func (msg *approvalRequestMsg) answer(approved bool) {
	select {
	case msg.reply <- approved:
	default:
	}
}

// ---------------------------------------------------------------------------
// Constructor
// ---------------------------------------------------------------------------

// NewTUIModel creates a new TUI model
func NewTUIModel(aiAgent *agent.Agent, registry *tool.Registry, store *session.Store, cfg *config.Config) TUIModel {
	// Spinner
	s := spinner.New()
	s.Spinner = spinner.Dot
	s.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("#00d2ff"))

	// Text input (single line)
	ti := textinput.New()
	ti.Prompt = inputPromptStyle.Render("❯ ")
	ti.Placeholder = "Type a message... (Enter: send, /help for commands)"
	ti.Focus()
	ti.CharLimit = 0
	ti.Width = 80

	// Viewport
	vp := viewport.New(80, 20)
	vp.MouseWheelEnabled = true
	vp.MouseWheelDelta = 3

	sessionID := uuid.New().String()

	m := TUIModel{
		agent:       aiAgent,
		registry:    registry,
		store:       store,
		cfg:         cfg,
		modelName:   fmt.Sprintf("%s:%s", cfg.Provider, cfg.Model),
		sessionID:   sessionID,
		sessionNum:  1,
		spinner:     s,
		input:       ti,
		viewport:    vp,
		streamingOn: true,
		statusText:  "ready",
		streamCh:    make(chan tea.Msg, 100),
		streamBuf:   &strings.Builder{},
	}

	m.agent.SetSession(sessionID)

	return m
}

// ---------------------------------------------------------------------------
// Message management helpers
// ---------------------------------------------------------------------------

// refreshViewport updates the viewport content and scrolls to bottom
func (m *TUIModel) refreshViewport() {
	m.viewport.SetContent(m.renderMessages())
	m.viewport.GotoBottom()
	m.contentDirty = false
}

// addMessage appends a new message and marks content as dirty
func (m *TUIModel) addMessage(role, content string) {
	msg := ChatMessage{
		Role:      role,
		Content:   content,
		Timestamp: time.Now(),
	}
	// assistant 输出可能携带 <think> 推理轨迹，拆分为独立字段便于弱化展示
	if role == "assistant" {
		msg.Reasoning, msg.Content = splitThinkContent(content)
	}
	m.messages = append(m.messages, msg)
	m.contentDirty = true
}

// addStreamingMessage appends a streaming message placeholder
func (m *TUIModel) addStreamingMessage(role, content string, streaming bool) {
	m.messages = append(m.messages, ChatMessage{
		Role:      role,
		Content:   content,
		Timestamp: time.Now(),
		Streaming: streaming,
	})
	m.contentDirty = true
}

// formatError converts an error to a user-friendly message
func formatError(err error) string {
	if err == nil {
		return ""
	}

	errStr := err.Error()

	// Common error patterns with user-friendly messages
	switch {
	case strings.Contains(errStr, "context canceled"):
		return "Request was cancelled"
	case strings.Contains(errStr, "deadline exceeded"):
		return "Request timed out. Please try again."
	case strings.Contains(errStr, "connection refused"):
		return "Cannot connect to server. Please check your network."
	case strings.Contains(errStr, "rate limit"):
		return "Rate limit exceeded. Please wait a moment and try again."
	case strings.Contains(errStr, "authentication") || strings.Contains(errStr, "unauthorized"):
		return "Authentication failed. Please check your API key."
	case strings.Contains(errStr, "quota"):
		return "API quota exceeded. Please check your usage limits."
	default:
		return fmt.Sprintf("Error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// BubbleTea Init
// ---------------------------------------------------------------------------

// Init initializes the BubbleTea program
func (m TUIModel) Init() tea.Cmd {
	// Add welcome message
	m.messages = append(m.messages, ChatMessage{
		Role: "system",
		Content: `Welcome to go-magic v` + Version + ` ✦ your AI agent

Quick start:
  Type a message to chat
  /help          Show commands
  /mode coding   Enable coding mode
  /tools         List tools

Tips: Shift+Enter = newline | Up/Down = history | Mouse wheel = scroll`,
		Timestamp: time.Now(),
	})
	m.contentDirty = true

	return tea.Batch(
		m.spinner.Tick,
		m.waitForActivity(),
	)
}

// waitForActivity returns a command that reads from the stream channel
func (m TUIModel) waitForActivity() tea.Cmd {
	return func() tea.Msg {
		msg, ok := <-m.streamCh
		if !ok {
			return nil
		}
		return msg
	}
}

// ---------------------------------------------------------------------------
// BubbleTea Update
// ---------------------------------------------------------------------------

// Update handles all messages and key presses
func (m TUIModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.KeyMsg:
		return m.handleKey(msg)

	case tea.MouseMsg:
		// Forward mouse events to viewport for scroll support
		var cmd tea.Cmd
		m.viewport, cmd = m.viewport.Update(msg)
		return m, cmd

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.viewport.Width = msg.Width
		m.input.Width = msg.Width - 4
		// viewport height = total - title(1) - input(1) - status(1)
		m.viewport.Height = msg.Height - 3
		m.viewport.SetContent(m.renderMessages())
		// Reinitialize markdown renderer with new terminal width
		initMarkdownRenderer(msg.Width - 4)
		return m, nil

	case spinner.TickMsg:
		if m.streaming {
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			cmds = append(cmds, cmd)
		}
		return m, tea.Batch(cmds...)

	case streamMsg:
		return m.handleStreamMsg(msg)

	case *approvalRequestMsg:
		// 审批请求到达：阻塞在 promptFunc 里的 agent goroutine 正等这个答案。
		m.pendingApproval = msg
		m.statusText = "approval required"
		m.contentDirty = true
		m.refreshViewport()
		// 必须重新挂上读取协程，否则后续消息（含审批结果之后的流式输出）没人接。
		return m, m.waitForActivity()

	case errMsg:
		m.streaming = false
		m.streamBuf.Reset()
		m.addMessage("error", formatError(msg.err))
		m.statusText = "error"
		m.refreshViewport()
		m.input.Focus()
		return m, nil

	case responseMsg:
		m.streaming = false
		m.streamBuf.Reset()
		m.addMessage("assistant", msg.content)
		m.statusText = "ready"
		m.saveSession()
		m.refreshViewport()
		m.input.Focus()
		return m, nil

	case statusMsg:
		m.statusText = msg.text
		return m, nil

	case newSessionMsg:
		m.doNewSession()
		return m, nil

	case clearMsg:
		m.doClear()
		return m, nil

	case appendUserMsg:
		m.addMessage("user", msg.text)
		m.refreshViewport()
		return m, nil

	case appendAssistantMsg:
		m.addMessage("assistant", msg.text)
		m.refreshViewport()
		return m, nil
	}

	return m, tea.Batch(cmds...)
}

// ---------------------------------------------------------------------------
// Key handling
// ---------------------------------------------------------------------------

func (m TUIModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// 有待审批请求时，按键只用于回答审批：y/Enter = 同意，n/Esc = 拒绝。
	// 必须在这里拦截，否则按键会落到输入框，而 agent goroutine 一直阻塞。
	if m.pendingApproval != nil {
		switch msg.Type {
		case tea.KeyEnter:
			return m.resolveApproval(true), nil
		case tea.KeyEscape, tea.KeyCtrlC:
			return m.resolveApproval(false), nil
		}
		switch strings.ToLower(msg.String()) {
		case "y", "a":
			return m.resolveApproval(true), nil
		case "n", "d":
			return m.resolveApproval(false), nil
		}
		return m, nil
	}

	// Handle Escape: if streaming, cancel generation
	if msg.Type == tea.KeyEscape {
		if m.streaming {
			if m.cancel != nil {
				m.cancel()
			}
			m.streaming = false
			m.streamBuf.Reset()
			for i := len(m.messages) - 1; i >= 0; i-- {
				if m.messages[i].Streaming {
					m.messages[i].Streaming = false
					break
				}
			}
			m.statusText = "cancelled"
			m.addMessage("system", "[Generation cancelled]")
			m.refreshViewport()
			m.input.Focus()
			return m, nil
		}
	}

	// Handle Ctrl+C: if streaming, cancel; otherwise quit
	if msg.Type == tea.KeyCtrlC {
		if m.streaming {
			if m.cancel != nil {
				m.cancel()
			}
			m.streaming = false
			m.streamBuf.Reset()
			// Mark the last streaming message as done
			for i := len(m.messages) - 1; i >= 0; i-- {
				if m.messages[i].Streaming {
					m.messages[i].Streaming = false
					break
				}
			}
			m.statusText = "cancelled"
			m.addMessage("system", "[Generation cancelled]")
			m.refreshViewport()
			m.input.Focus()
			return m, nil
		}
		m.quitting = true
		m.doExit()
		return m, tea.Quit
	}

	// Handle Ctrl+D: quit
	if msg.Type == tea.KeyCtrlD {
		m.quitting = true
		m.doExit()
		return m, tea.Quit
	}

	// While streaming, ignore most keys (except Ctrl+C/D)
	if m.streaming {
		return m, nil
	}

	// Handle Enter key: Enter sends, Shift+Enter inserts newline
	if msg.Type == tea.KeyEnter {
		// Shift+Enter inserts newline (detected via msg.String)
		if msg.String() == "shift+enter" {
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			return m, cmd
		}

		// Regular Enter sends message
		input := strings.TrimSpace(m.input.Value())
		if input == "" {
			return m, nil
		}

		// Add to input history
		if len(m.inputHistory) == 0 || m.inputHistory[len(m.inputHistory)-1] != input {
			m.inputHistory = append(m.inputHistory, input)
		}
		m.historyIdx = -1

		// Clear input
		m.input.SetValue("")

		// Process slash commands
		if strings.HasPrefix(input, "/") {
			return m.processCommand(input)
		}

		// Normal chat message
		return m.sendMessage(input)
	}

	switch msg.Type {
	case tea.KeyUp:
		// Navigate input history
		if len(m.inputHistory) > 0 {
			if m.historyIdx == -1 {
				m.historyIdx = len(m.inputHistory) - 1
			} else if m.historyIdx > 0 {
				m.historyIdx--
			}
			m.input.SetValue(m.inputHistory[m.historyIdx])
		}
		return m, nil

	case tea.KeyDown:
		if m.historyIdx >= 0 {
			m.historyIdx++
			if m.historyIdx >= len(m.inputHistory) {
				m.historyIdx = -1
				m.input.SetValue("")
			} else {
				m.input.SetValue(m.inputHistory[m.historyIdx])
			}
		}
		return m, nil

	case tea.KeyPgUp:
		m.viewport.LineUp(10)
		return m, nil

	case tea.KeyPgDown:
		m.viewport.LineDown(10)
		return m, nil

	case tea.KeyTab:
		// Tab completion for slash commands
		input := m.input.Value()
		if strings.HasPrefix(input, "/") {
			completions := []string{}
			commands := []string{
				"/help", "/new", "/exit", "/mode", "/model", "/stream", "/compress",
				"/tools", "/skills", "/usage", "/undo", "/retry", "/stop", "/clear",
				"/save", "/load", "/export", "/history", "/insights",
				"/req", "/reqs", "/req-done", "/req-del", "/req-priority", "/context",
				"/goal", "/kanban", "/kb", "/handoff", "/clarify", "/interrupt",
			}
			for _, cmd := range commands {
				if strings.HasPrefix(cmd, input) {
					completions = append(completions, cmd)
				}
			}
			if len(completions) == 1 {
				m.input.SetValue(completions[0] + " ")
				m.input.CursorEnd()
			} else if len(completions) > 1 {
				m.addMessage("system", "Did you mean: "+strings.Join(completions, "  "))
			}
		}
		return m, nil
	}

	// Delegate to textarea for typing
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

// ---------------------------------------------------------------------------
// Slash command processing
// ---------------------------------------------------------------------------

func (m TUIModel) processCommand(input string) (tea.Model, tea.Cmd) {
	cmdName, cmdArgs := parseSlashCommand(input)

	switch cmdName {
	case "help", "h", "?":
		m.doHelp(cmdArgs)
		return m, nil

	case "exit", "quit", "q":
		m.quitting = true
		m.doExit()
		return m, tea.Quit

	case "new", "reset":
		return m, func() tea.Msg { return newSessionMsg{} }

	case "model":
		m.doModel(cmdArgs)
		return m, nil

	case "stream":
		m.streamingOn = !m.streamingOn
		status := "enabled"
		if !m.streamingOn {
			status = "disabled"
		}
		m.addMessage("system", fmt.Sprintf("Streaming %s.", status))
		m.refreshViewport()
		return m, nil

	case "compress":
		// 摘要是无条件跑一次（绕过 token 阈值）—— 阈值只约束自动触发。
		// 旧实现只翻了一个与压缩机制无关的布尔量，却把 "Compression enabled"
		// 当成功消息打出来：既有误导（压缩本来就一直是开着的），又让
		// truncateHistory 走进另一套按"前 2 + 后 4 条 user 消息"重写历史的
		// 规则式压缩（该实现已删除）。
		if m.agent.CompressNow() {
			m.addMessage("system", fmt.Sprintf("Context compressed. History is now %d message(s).",
				m.agent.GetHistoryLength()))
		} else {
			m.addMessage("system", "Nothing to compress (history is already minimal).")
		}
		m.refreshViewport()
		return m, nil

	case "usage":
		m.doUsage()
		return m, nil

	case "tools":
		m.doTools()
		return m, nil

	case "skills":
		m.doSkills()
		return m, nil

	case "undo":
		m.doUndo()
		return m, nil

	case "retry":
		return m.doRetry()

	case "stop":
		if m.cancel != nil {
			m.cancel()
		}
		m.streaming = false
		m.addMessage("system", "Generation stopped.")
		m.refreshViewport()
		return m, nil

	case "save":
		m.doSave(cmdArgs)
		return m, nil

	case "load":
		m.doLoad(cmdArgs)
		return m, nil

	case "clear", "cls":
		return m, func() tea.Msg { return clearMsg{} }

	case "history":
		m.doHistory()
		return m, nil

	case "insights":
		m.doInsights(cmdArgs)
		return m, nil

	case "export":
		m.doExport(cmdArgs)
		return m, nil

	case "req":
		m.doAddRequirement(cmdArgs)
		return m, nil

	case "reqs", "requirements":
		m.doListRequirements()
		return m, nil

	case "req-done":
		m.doCompleteRequirement(cmdArgs)
		return m, nil

	case "req-del":
		m.doDeleteRequirement(cmdArgs)
		return m, nil

	case "req-priority":
		m.doSetRequirementPriority(cmdArgs)
		return m, nil

	case "context", "ctx":
		m.doShowContext()
		return m, nil

	case "goal":
		m.doGoal(cmdArgs)
		return m, nil

	case "kanban", "kb":
		m.doKanban(cmdArgs)
		return m, nil

	case "mode":
		m.doMode(cmdArgs)
		return m, nil

	default:
		m.addMessage("error", fmt.Sprintf("Unknown command: /%s (type /help for commands)", cmdName))
		m.refreshViewport()
		return m, nil
	}
}

// ---------------------------------------------------------------------------
// Send message (chat)
// ---------------------------------------------------------------------------

// newConversationContext 创建一次对话用的 ctx，并把工作目录注入进去。
//
// 审批钩子的 C2 范围放行（isPathWithinWorkdir）依赖 ctx 里的工作目录：没有它
// 时 write_file/file_edit 永远判为"超出范围"，每一次写文件都要用户确认。
// TUI 此前从不注入，等于把交互式会话降级成"每条写入都弹提示"。
func (m TUIModel) newConversationContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	if m.cfg != nil {
		if wd := m.cfg.WorkingDir; wd != "" {
			ctx = tool.WithWorkDir(ctx, wd)
		}
	}
	return ctx, cancel
}

func (m TUIModel) sendMessage(input string) (tea.Model, tea.Cmd) {
	m.lastUserInput = input

	// Add user message to display
	m.addMessage("user", input)

	// Add a placeholder assistant message for streaming
	m.addStreamingMessage("assistant", "", true)

	m.refreshViewport()
	m.viewport.GotoBottom()

	// Create context
	ctx, cancel := m.newConversationContext()
	m.ctx = ctx
	m.cancel = cancel
	m.streaming = true
	m.streamBuf.Reset()
	m.statusText = "generating..."

	if m.streamingOn {
		return m, m.startStreaming(input)
	}
	return m, m.startNonStreaming(input)
}

// ---------------------------------------------------------------------------
// Streaming conversation
// ---------------------------------------------------------------------------

func (m TUIModel) startStreaming(input string) tea.Cmd {
	agentRef := m.agent
	ctx := m.ctx
	ch := m.streamCh

	return func() tea.Msg {
		err := agentRef.RunConversationStream(ctx, input, func(content string, done bool) {
			if done {
				ch <- streamMsg{content: "", done: true}
			} else {
				ch <- streamMsg{content: content, done: false}
			}
		})
		if err != nil {
			return errMsg{err: err}
		}
		return nil
	}
}

// toolResultRegex matches tool result markers
// Format: >>>TOOL_RESULT_START|toolName|success|duration<<<content>>>TOOL_RESULT_END<<<
var toolResultStartRegex = regexp.MustCompile(`>>>TOOL_RESULT_START\|([^|]+)\|([^|]+)\|([^<]+)<<<`)
var toolResultEndRegex = regexp.MustCompile(`>>>TOOL_RESULT_END<<<`)

// toolStartRegex matches tool start markers
// Format: >>>TOOL_START|toolName|args<<<
var toolStartRegex = regexp.MustCompile(`>>>TOOL_START\|([^|]+)\|(.*)<<<`)

func (m TUIModel) handleStreamMsg(msg streamMsg) (tea.Model, tea.Cmd) {
	if msg.done {
		// Finalize the streaming message
		reasoning, body := splitThinkContent(m.streamBuf.String())
		for i := len(m.messages) - 1; i >= 0; i-- {
			if m.messages[i].Streaming {
				m.messages[i].Content = body
				m.messages[i].Reasoning = reasoning
				m.messages[i].Streaming = false
				break
			}
		}
		m.streaming = false
		m.statusText = "ready"
		m.saveSession()
		m.input.Focus()
	} else {
		// Check if this is a turn start marker (for multi-turn conversations with tool calls)
		if strings.Contains(msg.content, ">>>TURN_START<<<") {
			// Finalize current streaming message if any
			reasoning, body := splitThinkContent(m.streamBuf.String())
			for i := len(m.messages) - 1; i >= 0; i-- {
				if m.messages[i].Streaming {
					m.messages[i].Content = body
					m.messages[i].Reasoning = reasoning
					m.messages[i].Streaming = false
					break
				}
			}
			// Reset stream buffer and create new streaming message for the next turn
			m.streamBuf.Reset()
			m.messages = append(m.messages, ChatMessage{
				Role:      "assistant",
				Content:   "",
				Timestamp: time.Now(),
				Streaming: true,
			})
			// Remove the marker from content
			content := strings.ReplaceAll(msg.content, ">>>TURN_START<<<", "")
			if content != "" {
				m.streamBuf.WriteString(content)
			}
		} else if strings.Contains(msg.content, ">>>TOOL_START|") {
			// Tool call starting - show a "calling tool" indicator
			content := msg.content
			for {
				match := toolStartRegex.FindStringSubmatchIndex(content)
				if match == nil {
					break
				}
				toolName := content[match[2]:match[3]]
				toolArgs := content[match[4]:match[5]]
				// Truncate args for display
				if len(toolArgs) > 100 {
					toolArgs = toolArgs[:100] + "..."
				}

				m.messages = append(m.messages, ChatMessage{
					Role:        "tool",
					Content:     "",
					Timestamp:   time.Now(),
					Streaming:   false,
					ToolName:    toolName,
					ToolArgs:    toolArgs,
					ToolSuccess: false, // pending
				})

				content = content[match[1]:]
			}
			if content != "" {
				m.streamBuf.WriteString(content)
			}
		} else if strings.Contains(msg.content, ">>>TOOL_RESULT_START|") {
			// Extract tool results and create separate tool messages
			content := msg.content
			for {
				startMatch := toolResultStartRegex.FindStringIndex(content)
				if startMatch == nil {
					break
				}
				endMatch := toolResultEndRegex.FindStringIndex(content)
				if endMatch == nil {
					break
				}

				// Extract tool name, success, duration
				submatch := toolResultStartRegex.FindStringSubmatch(content[startMatch[0]:startMatch[1]])
				if len(submatch) < 4 {
					break
				}
				toolName := submatch[1]
				toolSuccess := submatch[2] == "true"
				toolDuration := submatch[3]
				// Extract tool content
				toolContent := content[startMatch[1]:endMatch[0]]

				// Parse duration
				var dur time.Duration
				if d, err := time.ParseDuration(toolDuration); err == nil {
					dur = d
				}

				// Update the last pending tool message if it matches, otherwise add new
				updated := false
				for i := len(m.messages) - 1; i >= 0; i-- {
					if m.messages[i].Role == "tool" && m.messages[i].ToolName == toolName && m.messages[i].Content == "" {
						m.messages[i].Content = strings.TrimSpace(toolContent)
						m.messages[i].ToolSuccess = toolSuccess
						m.messages[i].ToolDuration = dur
						updated = true
						break
					}
				}
				if !updated {
					m.messages = append(m.messages, ChatMessage{
						Role:         "tool",
						Content:      strings.TrimSpace(toolContent),
						Timestamp:    time.Now(),
						Streaming:    false,
						ToolName:     toolName,
						ToolSuccess:  toolSuccess,
						ToolDuration: dur,
					})
				}

				// Remove processed part from content
				content = content[:startMatch[0]] + content[endMatch[1]:]
			}

			// Append remaining content to stream buffer
			if content != "" {
				m.streamBuf.WriteString(content)
			}
		} else if strings.Contains(msg.content, ">>>TOOL_UI|") {
			// MCP Apps 卡片描述标记：TUI 不渲染交互卡片，静默丢弃即可
		} else {
			m.streamBuf.WriteString(msg.content)
		}

		// Update the streaming message
		reasoning, body := splitThinkContent(m.streamBuf.String())
		for i := len(m.messages) - 1; i >= 0; i-- {
			if m.messages[i].Streaming {
				m.messages[i].Content = body
				m.messages[i].Reasoning = reasoning
				break
			}
		}
	}
	m.contentDirty = true
	// Re-render content
	m.viewport.SetContent(m.renderMessages())
	// Only auto-scroll if user is near the bottom (within 5 lines)
	if m.viewport.AtBottom() || m.viewport.TotalLineCount()-m.viewport.YOffset <= 5 {
		m.viewport.GotoBottom()
	}
	return m, m.waitForActivity()
}

// ---------------------------------------------------------------------------
// Non-streaming conversation
// ---------------------------------------------------------------------------

func (m TUIModel) startNonStreaming(input string) tea.Cmd {
	agentRef := m.agent
	ctx := m.ctx

	return func() tea.Msg {
		response, err := agentRef.RunConversation(ctx, input)
		if err != nil {
			return errMsg{err: err}
		}
		return responseMsg{content: response}
	}
}

// ---------------------------------------------------------------------------
// View rendering
// ---------------------------------------------------------------------------

// View renders the entire TUI
func (m TUIModel) View() string {
	if m.quitting {
		return ""
	}

	// Title bar (1 line)
	title := m.renderTitle()

	// Messages (viewport) - only re-render if content changed
	if m.contentDirty {
		m.viewport.SetContent(m.renderMessages())
	}
	messagesView := m.viewport.View()

	// Force viewport to exactly its configured height to prevent overflow
	vpHeight := m.height - 3 // title(1) + input(1) + status(1)
	if vpHeight > 0 {
		messagesView = lipgloss.NewStyle().Height(vpHeight).MaxHeight(vpHeight).Render(messagesView)
	}

	// Input area (1 line)
	inputView := m.renderInput()

	// Status bar (1 line)
	statusView := m.renderStatus()

	// 审批提示条（仅在有请求时出现）：放在输入框上方，紧邻用户视线。
	if prompt := m.renderApprovalPrompt(); prompt != "" {
		return lipgloss.JoinVertical(lipgloss.Left,
			title,
			messagesView,
			prompt,
			inputView,
			statusView,
		)
	}

	// Combine
	return lipgloss.JoinVertical(lipgloss.Left,
		title,
		messagesView,
		inputView,
		statusView,
	)
}

// resolveApproval 回答当前待审批请求，并把结果记进消息区。
func (m TUIModel) resolveApproval(approved bool) TUIModel {
	req := m.pendingApproval
	if req == nil {
		return m
	}
	m.pendingApproval = nil
	req.answer(approved)
	if approved {
		m.addMessage("system", "✔ Approved: "+req.command)
		m.statusText = "approved"
	} else {
		m.addMessage("system", "✖ Denied: "+req.command)
		m.statusText = "denied"
	}
	m.contentDirty = true
	m.refreshViewport()
	m.input.Focus()
	return m
}

// renderApprovalPrompt 渲染待审批提示（附加在 View 底部，不占固定高度）。
func (m TUIModel) renderApprovalPrompt() string {
	req := m.pendingApproval
	if req == nil {
		return ""
	}
	risk := strings.ToUpper(req.risk.String())
	line := fmt.Sprintf(" ⚠ Approval required [%s] %s", risk, req.command)
	if req.reason != "" {
		line += "  (" + req.reason + ")"
	}
	return approvalPromptStyle.Render(line + "   [y/Enter] approve   [n/Esc] deny")
}

func (m TUIModel) renderTitle() string {
	left := fmt.Sprintf(" ✦ go-magic v%s ", Version)

	modeTag := modeTagStyle.Render(" [CHAT] ")
	if m.codingMode {
		modeTag = codingModeTagStyle.Render(" [CODING] ")
	}

	center := fmt.Sprintf(" %s ", m.modelName)
	right := fmt.Sprintf(" #%d ", m.sessionNum)

	leftStyled := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#00d2ff")).Background(themeBg).Render(left)
	centerStyled := lipgloss.NewStyle().Foreground(lipgloss.Color("#9ca3af")).Background(themeBg).Render(center)
	rightStyled := lipgloss.NewStyle().Foreground(lipgloss.Color("#facc15")).Background(themeBg).Render(right)

	// 分隔符（带背景色，避免拼接处出现杂色）
	sep := lipgloss.NewStyle().Background(themeBg).Render(" ")

	content := leftStyled + sep + modeTag + sep + centerStyled + sep + rightStyled
	// 用 Width 保证整行占满终端宽度（同时修复旧版 gap 计算溢出的 bug）
	return lipgloss.NewStyle().Background(themeBg).Width(m.width).Render(content)
}

func (m TUIModel) renderInput() string {
	return m.input.View()
}

func (m TUIModel) renderStatus() string {
	// 左：模式 + 模型
	modeTag := statusModeStyle.Render(" CHAT ")
	if m.codingMode {
		modeTag = statusModeStyle.Render(" CODING ")
	}

	// 流式开关（绿色/灰色高亮）
	var streamTag string
	if m.streamingOn {
		streamTag = statusStreamOnStyle.Render(" ●stream ")
	} else {
		streamTag = statusStreamOffStyle.Render(" ○stream ")
	}

	// 消息计数
	msgCount := 0
	for _, msg := range m.messages {
		if msg.Role == "user" || msg.Role == "assistant" {
			msgCount++
		}
	}

	left := fmt.Sprintf(" %s %s %s", modeTag, streamTag, statusTextStyle.Render(m.modelName))

	// 中：状态文本（生成中显示 spinner）
	var center string
	if m.streaming {
		center = fmt.Sprintf("%s %s", m.spinner.View(), statusTextStyle.Render(m.statusText))
	} else {
		center = statusTextStyle.Render(m.statusText)
	}

	// 右：消息数 + 时间
	right := statusTextStyle.Render(fmt.Sprintf("msgs:%d", msgCount)) +
		statusTextStyle.Render("  ") +
		statusTextStyle.Render(time.Now().Format("15:04:05"))

	// 用两个等分 gap 做左右布局（gap 均分到左右两段，避免溢出）
	totalW := lipgloss.Width(left) + lipgloss.Width(center) + lipgloss.Width(right)
	gap := m.width - totalW
	if gap < 0 {
		gap = 0
	}
	leftGap := gap / 2
	rightGap := gap - leftGap
	gapBarLeft := statusBarStyle.Render(strings.Repeat(" ", leftGap))
	gapBarRight := statusBarStyle.Render(strings.Repeat(" ", rightGap))

	return statusBarStyle.Width(m.width).Render(left + gapBarLeft + center + gapBarRight + right)
}

// toolEmoji returns an emoji for the given tool name
func toolEmoji(name string) string {
	emojis := map[string]string{
		"web_search":       "🌐",
		"web_fetch":        "🌐",
		"web_select":       "🖱️",
		"read_file":        "📄",
		"write_file":       "✏️",
		"file_edit":        "📝",
		"list_files":       "📁",
		"directory_tree":   "📂",
		"search_in_files":  "🔎",
		"execute_command":  "⚡",
		"execute_code":     "💻",
		"browser_navigate": "🌍",
		"delegate_task":    "🎭",
		"memory_store":     "💾",
		"memory_recall":    "🧠",
		"session_search":   "🔎",
		"cronjob":          "⏰",
		"skill":            "📚",
		"clarify":          "❓",
		"image_gen":        "🎨",
		"image_edit":       "🖼️",
		"tts":              "🔊",
		"asr":              "🎤",
		"send_message":     "💬",
		"todo":             "✅",
		"lsp_diagnostic":   "🔍",
		"interrupt":        "⏹️",
		"gitignore":        "📋",
		"batch_file_ops":   "📦",
		"project_analyze":  "📊",
		"diff_patch":       "🔀",
		"ha":               "🏠",
		"json":             "{}",
		"yaml":             "📝",
		"string":           "🔤",
		"hash":             "#️⃣",
		"uuid":             "🆔",
		"random":           "🎲",
		"time":             "🕐",
		"math":             "🔢",
		"csv":              "📊",
		"env":              "🖥️",
		"system_info":      "ℹ️",
	}
	if emoji, ok := emojis[name]; ok {
		return emoji
	}
	return "🔧"
}

// formatToolDuration formats a duration for display
func formatToolDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	ms := d.Milliseconds()
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	s := d.Seconds()
	if s < 60 {
		return fmt.Sprintf("%.1fs", s)
	}
	return fmt.Sprintf("%.0fs", s)
}

// formatMsgTime formats a message timestamp for display (HH:MM:SS)
func formatMsgTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("15:04:05")
}

// splitThinkContent splits raw assistant output into (reasoning, body).
// The agent layer wraps provider reasoning_content in <think>...</think>
// tags (see agent.go wrapLLMReasoning). It handles:
//   - fully closed blocks: <think>...</think>body
//   - unterminated tail:  <think>partial (mid-stream)
//   - multiple blocks:    merges reasoning, keeps body in order
//
// Body keeps its own leading whitespace trimmed only at the edges; the
// returned reasoning has all tags stripped.
func splitThinkContent(content string) (reasoning, body string) {
	rest := content
	for {
		openIdx := strings.Index(rest, "<think>")
		if openIdx < 0 {
			body += rest
			break
		}
		body += rest[:openIdx]
		afterOpen := rest[openIdx+len("<think>"):]
		closeIdx := strings.Index(afterOpen, "</think>")
		if closeIdx < 0 {
			// Unterminated: everything after <think> is still reasoning
			// (streaming in progress).
			reasoning += afterOpen
			break
		}
		reasoning += afterOpen[:closeIdx]
		rest = afterOpen[closeIdx+len("</think>"):]
	}
	return strings.TrimSpace(reasoning), strings.TrimSpace(body)
}

// renderThinkingBlock renders the reasoning/thinking trail in a dimmed,
// italic style with a vertical guide, truncated to keep the viewport usable.
func renderThinkingBlock(reasoning string, streaming bool) string {
	reasoning = strings.TrimSpace(reasoning)
	if reasoning == "" {
		return ""
	}
	var b strings.Builder
	if streaming {
		b.WriteString(thinkingLabelStyle.Render("🧠 Thinking"))
	} else {
		b.WriteString(thinkingLabelStyle.Render("💭 Thought"))
	}
	b.WriteString("\n")

	const maxLines = 12
	const maxChars = 1500
	lines := strings.Split(reasoning, "\n")
	shown := lines
	if len(shown) > maxLines {
		shown = shown[:maxLines]
	}
	joined := strings.Join(shown, "\n")
	truncated := len(lines) > maxLines
	if len(joined) > maxChars {
		joined = joined[:maxChars]
		truncated = true
	}
	for _, line := range strings.Split(joined, "\n") {
		b.WriteString(thinkingStyle.Render("  │ " + line))
		b.WriteString("\n")
	}
	if truncated {
		b.WriteString(thinkingFoldStyle.Render("  ⋯ (thinking truncated)"))
		b.WriteString("\n")
	}
	b.WriteString("\n")
	return b.String()
}

func (m TUIModel) renderMessages() string {
	var b strings.Builder

	// Limit total message count to prevent memory issues
	maxMessages := 100
	startIdx := 0
	if len(m.messages) > maxMessages {
		startIdx = len(m.messages) - maxMessages
	}

	for _, msg := range m.messages[startIdx:] {
		switch msg.Role {
		case "user":
			// 标签行：角色 + 时间戳
			b.WriteString(labelUserStyle.Render("❯ You "))
			b.WriteString(timeStyle.Render(formatMsgTime(msg.Timestamp)))
			b.WriteString("\n")
			// 内容按行加左侧竖线，保持视觉对齐
			content := utils.Truncate(msg.Content, 2000)
			lines := strings.Split(content, "\n")
			for i, line := range lines {
				if i > 0 {
					b.WriteString("\n")
				}
				b.WriteString(lineStyle.Render("│ "))
				b.WriteString(userContentStyle.Render(line))
			}
			b.WriteString("\n\n")

		case "assistant":
			if msg.Content != "" || msg.Reasoning != "" {
				// 标签行 + 思考块 + markdown 内容
				b.WriteString(labelAssistantStyle.Render("✦ Assistant "))
				b.WriteString(timeStyle.Render(formatMsgTime(msg.Timestamp)))
				b.WriteString("\n")
				// 思考块：<think> 推理轨迹弱化展示
				if msg.Reasoning != "" {
					b.WriteString(renderThinkingBlock(msg.Reasoning, msg.Streaming))
				}
				// 正文
				if msg.Content != "" {
					content := utils.Truncate(msg.Content, 50000)
					rendered := renderMarkdown(content)
					b.WriteString(rendered)
					b.WriteString("\n\n")
				}
			} else if msg.Streaming {
				// 等待首段内容：spinner + thinking
				b.WriteString(labelAssistantStyle.Render("✦ Assistant "))
				b.WriteString(m.spinner.View())
				b.WriteString(placeholderStyle.Render(" thinking..."))
				b.WriteString("\n\n")
			} else {
				// 纯工具调用回合，无文本输出
				b.WriteString(labelAssistantStyle.Render("✦ Assistant "))
				b.WriteString(placeholderStyle.Render("(no text output)"))
				b.WriteString("\n\n")
			}

		case "system":
			b.WriteString(systemStyle.Render("ℹ "))
			b.WriteString(msg.Content)
			b.WriteString("\n\n")

		case "tool":
			emoji := toolEmoji(msg.ToolName)
			name := msg.ToolName
			if name == "" {
				// Fallback for legacy messages without ToolName
				b.WriteString(toolStyle.Render("[Tool] "))
				b.WriteString(utils.Truncate(msg.Content, 2000))
				b.WriteString("\n\n")
				break
			}

			if msg.Content == "" {
				// Tool is still running - show spinner indicator
				b.WriteString(toolDimStyle.Render(fmt.Sprintf("  %s %s", emoji, name)))
				if msg.ToolArgs != "" {
					b.WriteString(toolDimStyle.Render(fmt.Sprintf(" %s", msg.ToolArgs)))
				}
				b.WriteString(toolDimStyle.Render(" ..."))
				b.WriteString("\n")
			} else {
				// Tool completed - show result with status
				// Header line: emoji + name + status + duration
				statusIcon := "✓"
				statusStyle := toolSuccessStyle
				if !msg.ToolSuccess {
					statusIcon = "✗"
					statusStyle = toolErrorStyle
				}
				durStr := formatToolDuration(msg.ToolDuration)

				b.WriteString(fmt.Sprintf("  %s %s ", emoji, toolNameStyle.Render(name)))
				b.WriteString(statusStyle.Render(statusIcon))
				if durStr != "" {
					b.WriteString(toolDimStyle.Render(fmt.Sprintf(" %s", durStr)))
				}
				b.WriteString("\n")

				// Content: indented, dimmed, truncated
				content := msg.Content
				// For very long content, show a preview
				maxContentLen := 500
				if len(content) > maxContentLen {
					content = content[:maxContentLen] + "..."
					b.WriteString(toolDimStyle.Render("  │ "))
					b.WriteString(toolContentStyle.Render(content))
					b.WriteString("\n")
				} else {
					// Shorter content: show each line indented
					lines := strings.Split(content, "\n")
					for _, line := range lines {
						if strings.TrimSpace(line) == "" {
							continue
						}
						b.WriteString(toolDimStyle.Render("  │ "))
						b.WriteString(toolContentStyle.Render(line))
						b.WriteString("\n")
					}
				}
			}
			b.WriteString("\n")

		case "error":
			b.WriteString(errorStyle.Render("⚠ "))
			b.WriteString(msg.Content)
			b.WriteString("\n\n")
		}
	}

	return b.String()
}

// ---------------------------------------------------------------------------
// Slash command implementations
// ---------------------------------------------------------------------------

func (m *TUIModel) doHelp(args string) {
	var helpText string

	switch strings.ToLower(strings.TrimSpace(args)) {
	case "req", "reqs", "requirement":
		helpText = `
 Requirements
   /req <text>              Add a new requirement
   /reqs                    List all pending requirements
   /req-done <id>           Mark requirement completed
   /req-del <id>            Delete a requirement
   /req-priority <id> <L>   Set priority (high/med/low)
   /context                 Show context + pending requirements`

	case "goal":
		helpText = `
 Goals
   /goal <text>    Set persistent goal (auto-continues)
   /goal status    Show current goal status
   /goal pause     Pause active goal
   /goal resume    Resume paused goal
   /goal clear     Clear current goal
   /subgoal <text> Add sub-goal to active goal`

	case "kanban":
		helpText = `
 Kanban
   /kanban                    Show kanban board
   /kanban create <title>     Create task
   /kanban list [search]      List tasks
   /kanban show <id>          Show task details
   /kanban start <id>         Start task
   /kanban complete <id>      Complete task
   /kanban delete <id>        Delete task`

	case "session":
		helpText = `
 Session
   /save [name]       Save current session
   /load [name]       Load a saved session
   /export [format]   Export conversation (text/json)`

	default:
		helpText = `
 Magic Agent Commands

 Navigation
   /new, /reset        New conversation
   /exit, /quit        Exit

 Conversation
   /undo               Undo last response
   /retry              Retry last message
   /stop               Stop generation
   /clear              Clear history
   /handoff [model]    Transfer session to another model

 Mode
   /mode [coding|chat] Switch mode

 Model & Info
   /model [name]       Show/set model
   /stream             Toggle streaming
   /tools              List tools
   /skills             List skills
   /usage              Token usage

 Tools
   /clarify [question] Ask user for clarification
   /interrupt [reason] Interrupt agent execution

 More: /help req  /help goal  /help kanban  /help session

Tips: Enter send | Shift+Enter newline | Up/Down history | PgUp/PgDn scroll`
	}

	m.addMessage("system", helpText)
	m.refreshViewport()
}

func (m *TUIModel) doNewSession() {
	m.saveSession()
	m.agent.Reset()
	m.sessionID = uuid.New().String()
	m.agent.SetSession(m.sessionID)
	m.sessionNum++

	// Reload skills
	if mgr, err := skills.NewManager(); err == nil {
		if skillsCtx := mgr.GetSkillsList(); skillsCtx != "" {
			m.agent.AddSkillsContext(skillsCtx)
		}
	}

	m.addMessage("system", fmt.Sprintf("New conversation started (#%d)", m.sessionNum))
	m.refreshViewport()
}

func (m *TUIModel) doModel(args string) {
	if args == "" {
		m.addMessage("system", fmt.Sprintf("Current model: %s", m.modelName))
	} else {
		m.addMessage("system", fmt.Sprintf("Model change to '%s' requires restart.", args))
	}
	m.refreshViewport()
}

func (m *TUIModel) doUsage() {
	history := m.agent.GetHistory()
	msgCount := len(history)

	inputTokens := 0
	for _, msg := range history {
		inputTokens += estimateTokens(msg.Content)
	}

	usageText := fmt.Sprintf(`
 Usage Statistics
   Messages:      %d
   Est. Tokens:  %d
   Session:      #%d
`, msgCount, inputTokens, m.sessionNum)

	m.addMessage("system", usageText)
	m.refreshViewport()
}

func (m *TUIModel) doTools() {
	tools := m.registry.List()
	var b strings.Builder
	b.WriteString(fmt.Sprintf("\n Available Tools (%d)\n\n", len(tools)))

	for _, tName := range tools {
		t, err := m.registry.Get(tName)
		if err != nil {
			continue
		}
		desc := t.Description()
		b.WriteString(fmt.Sprintf("  %-25s %s\n", tName, desc))
	}

	m.addMessage("system", b.String())
	m.refreshViewport()
}

func (m *TUIModel) doSkills() {
	var b strings.Builder
	b.WriteString("\n Available Skills\n\n")

	if mgr, err := skills.NewManager(); err == nil {
		skillList := mgr.ListSkills()
		if len(skillList) == 0 {
			b.WriteString("  No skills installed.\n")
		} else {
			for _, skill := range skillList {
				b.WriteString(fmt.Sprintf("  - %s\n", skill))
			}
		}
	} else {
		b.WriteString("  Skills manager not available.\n")
	}

	m.addMessage("system", b.String())
	m.refreshViewport()
}

func (m *TUIModel) doUndo() {
	history := m.agent.GetHistory()
	if len(history) < 2 {
		m.addMessage("system", "Nothing to undo.")
		m.refreshViewport()
		return
	}

	// Find last user message index
	userIdx := -1
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "user" {
			userIdx = i
			break
		}
	}

	if userIdx < 0 {
		m.addMessage("system", "Nothing to undo.")
	} else {
		m.agent.SetHistory(history[:userIdx])
		m.addMessage("system", "Undo successful. Last response removed.")
	}
	m.refreshViewport()
}

func (m *TUIModel) doRetry() (tea.Model, tea.Cmd) {
	history := m.agent.GetHistory()
	if len(history) < 2 {
		m.addMessage("system", "No message to retry.")
		m.refreshViewport()
		return m, nil
	}

	// Find last user message
	userIdx := -1
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "user" {
			userIdx = i
			break
		}
	}

	if userIdx < 0 {
		m.addMessage("system", "No message to retry.")
		m.refreshViewport()
		return m, nil
	}

	lastUserMsg := history[userIdx].Content

	// Remove assistant response
	m.agent.SetHistory(history[:userIdx+1])

	m.addMessage("system", fmt.Sprintf("Retrying: \"%s\"", utils.Truncate(lastUserMsg, 50)))
	m.refreshViewport()

	// Send the retry message
	return m.sendMessage(lastUserMsg)
}

func (m *TUIModel) doSave(name string) {
	saveName := name
	if saveName == "" {
		saveName = fmt.Sprintf("session_%d", time.Now().Unix())
	}

	sess := &session.Session{
		ID:       m.sessionID,
		Profile:  m.cfg.Profile,
		Platform: "tui",
		Messages: m.agent.GetHistory(),
	}

	if err := m.store.SaveSession(context.Background(), sess); err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to save session: %v", err))
	} else {
		shortID := m.sessionID
		if len(shortID) > 8 {
			shortID = shortID[:8]
		}
		m.addMessage("system", fmt.Sprintf("Session saved (%s) - %d messages", shortID, len(sess.Messages)))
	}
	m.refreshViewport()
}

func (m *TUIModel) doLoad(id string) {
	sessions, err := m.store.ListSessions(context.Background(), "")
	if err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to load sessions: %v", err))
		m.refreshViewport()
		return
	}

	var sess *session.Session
	if id != "" {
		for _, s := range sessions {
			if s.ID == id {
				sess = s
				break
			}
		}
		if sess == nil {
			m.addMessage("error", fmt.Sprintf("Session '%s' not found", id))
			m.refreshViewport()
			return
		}
	} else {
		// Load most recent
		if len(sessions) > 0 {
			sess = sessions[0]
		}
	}

	if sess == nil {
		m.addMessage("system", "No sessions found")
		m.refreshViewport()
		return
	}

	m.agent.SetHistory(sess.Messages)
	m.sessionID = sess.ID
	m.sessionNum++

	shortID := sess.ID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	m.addMessage("system", fmt.Sprintf("Loaded session %s (%d messages)", shortID, len(sess.Messages)))
	m.refreshViewport()
}

func (m *TUIModel) doClear() {
	m.agent.Reset()

	// Reload skills
	if mgr, err := skills.NewManager(); err == nil {
		if skillsCtx := mgr.GetSkillsList(); skillsCtx != "" {
			m.agent.AddSkillsContext(skillsCtx)
		}
	}

	m.addMessage("system", "Conversation cleared.")
	m.refreshViewport()
}

func (m *TUIModel) doHistory() {
	history := m.agent.GetHistory()
	var b strings.Builder
	b.WriteString(fmt.Sprintf("\n History (%d messages)\n\n", len(history)))

	for i, msg := range history {
		role := msg.Role
		content := msg.Content
		if len(content) > 60 {
			content = content[:57] + "..."
		}
		content = strings.ReplaceAll(content, "\n", " ")
		if content == "" {
			continue
		}
		b.WriteString(fmt.Sprintf("  [%2d] %-10s: %s\n", i, role, content))
	}

	m.addMessage("system", b.String())
	m.refreshViewport()
}

func (m *TUIModel) doInsights(args string) {
	days := 7
	if strings.Contains(args, "--days") {
		re := regexp.MustCompile(`--days\s+(\d+)`)
		matches := re.FindStringSubmatch(args)
		if len(matches) > 1 {
			if d, err := strconv.Atoi(matches[1]); err == nil {
				days = d
			}
		}
	}

	history := m.agent.GetHistory()
	msgCount := len(history)

	sessionCount := 1
	sessions, _ := m.store.ListSessions(context.Background(), "")
	if sessions != nil {
		sessionCount = len(sessions) + 1
	}

	avgMessages := msgCount
	if sessionCount > 0 {
		avgMessages = msgCount / sessionCount
	}

	insightsText := fmt.Sprintf(`
 Insights (last %d days)
   Total Sessions:      %d
   Current Session Msgs: %d
   Avg Messages/Session: %d
`, days, sessionCount, msgCount, avgMessages)

	m.addMessage("system", insightsText)
	m.refreshViewport()
}

func (m *TUIModel) doExport(args string) {
	format := strings.TrimSpace(args)
	if format == "" {
		format = "text"
	}

	history := m.agent.GetHistory()
	var output strings.Builder

	switch format {
	case "text":
		for _, msg := range history {
			output.WriteString(fmt.Sprintf("[%s]\n%s\n\n", msg.Role, msg.Content))
		}
	case "json":
		output.WriteString("[")
		for i, msg := range history {
			if i > 0 {
				output.WriteString(",")
			}
			output.WriteString(fmt.Sprintf(`{"role":"%s","content":"%s"}`, msg.Role, escapeJSONTUI(msg.Content)))
		}
		output.WriteString("]")
	default:
		m.addMessage("error", fmt.Sprintf("Unknown export format: %s (use: text, json)", format))
		m.refreshViewport()
		return
	}

	// Write to file
	filename := fmt.Sprintf("export_%s_%d.%s", format, time.Now().Unix(), format)
	path := filepath.Join(config.GetMagicHome(), "exports", filename)

	os.MkdirAll(filepath.Dir(path), 0755)
	if err := os.WriteFile(path, []byte(output.String()), 0644); err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to export: %v", err))
	} else {
		m.addMessage("system", fmt.Sprintf("Exported to %s", path))
	}
	m.refreshViewport()
}

// ---------------------------------------------------------------------------
// Requirement management commands
// ---------------------------------------------------------------------------

func (m *TUIModel) doAddRequirement(args string) {
	if args == "" {
		m.addMessage("system", "Usage: /req <requirement description>\n  /req --priority high Fix login bug")
		m.refreshViewport()
		return
	}

	// Stop current generation if running
	if m.cancel != nil {
		m.cancel()
		ctx, cancel := m.newConversationContext()
		m.ctx = ctx
		m.cancel = cancel
	}

	text, priority := parseReqArgsTUI(args)
	if text == "" {
		m.addMessage("error", "Requirement text cannot be empty")
		m.refreshViewport()
		return
	}

	todoTool := tool.GetTodoTool()
	res, err := todoTool.Execute(m.ctx, map[string]interface{}{
		"action":      "create",
		"title":       text,
		"priority":    priority,
		"description": fmt.Sprintf("Added via TUI (session: %s)", m.sessionID[:8]),
	})
	if err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to add requirement: %v", err))
		m.refreshViewport()
		return
	}

	todoID := ""
	if resMap, ok := res.(map[string]interface{}); ok {
		if id, exists := resMap["id"]; exists {
			todoID = fmt.Sprintf("%v", id)
		}
	}

	resultText := fmt.Sprintf("New Requirement Added [%s] %s", strings.ToUpper(priority), text)
	if todoID != "" {
		short := todoID
		if len(short) > 20 {
			short = short[:20]
		}
		resultText += fmt.Sprintf("\n  ID: %s", short)
	}

	m.addMessage("system", resultText)
	m.saveSession()
	m.refreshViewport()
}

func (m *TUIModel) doListRequirements() {
	todoTool := tool.GetTodoTool()
	raw, err := todoTool.Execute(context.Background(), map[string]interface{}{
		"action": "list",
	})
	if err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to list requirements: %v", err))
		m.refreshViewport()
		return
	}

	resMap, ok := raw.(map[string]interface{})
	if !ok {
		m.addMessage("system", "No requirements found.")
		m.refreshViewport()
		return
	}

	total, _ := resMap["total"].(float64)
	todos, _ := resMap["todos"].([]interface{})

	var b strings.Builder
	b.WriteString(fmt.Sprintf("\n Pending Requirements (%d)\n\n", int(total)))

	if int(total) == 0 {
		b.WriteString("  No pending requirements.\n")
	} else {
		for _, item := range todos {
			todo, _ := item.(map[string]interface{})
			id, _ := todo["id"].(string)
			title, _ := todo["title"].(string)
			status, _ := todo["status"].(string)
			priority, _ := todo["priority"].(string)

			if status != "pending" && status != "in_progress" {
				continue
			}

			priorityIcon := map[string]string{"high": "[H]", "medium": "[M]", "low": "[L]"}
			icon := priorityIcon[priority]
			if icon == "" {
				icon = "[M]"
			}

			displayTitle := title
			if len(displayTitle) > 50 {
				displayTitle = displayTitle[:47] + "..."
			}

			shortID := id
			if len(shortID) > 12 {
				shortID = shortID[:12]
			}

			b.WriteString(fmt.Sprintf("  %s %-50s (%s)\n", icon, displayTitle, shortID))
		}
	}

	m.addMessage("system", b.String())
	m.refreshViewport()
}

func (m *TUIModel) doCompleteRequirement(id string) {
	if id == "" {
		m.addMessage("system", "Usage: /req-done <requirement-id>")
		m.refreshViewport()
		return
	}

	todoTool := tool.GetTodoTool()
	raw, err := todoTool.Execute(context.Background(), map[string]interface{}{
		"action": "complete",
		"id":     id,
	})
	if err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to complete requirement: %v", err))
	} else {
		title := ""
		if resMap, ok := raw.(map[string]interface{}); ok {
			if t, exists := resMap["title"]; exists {
				title = fmt.Sprintf("%v", t)
			}
		}
		m.addMessage("system", fmt.Sprintf("Requirement completed: %s", title))
	}
	m.refreshViewport()
}

func (m *TUIModel) doDeleteRequirement(id string) {
	if id == "" {
		m.addMessage("system", "Usage: /req-del <requirement-id>")
		m.refreshViewport()
		return
	}

	todoTool := tool.GetTodoTool()
	_, err := todoTool.Execute(context.Background(), map[string]interface{}{
		"action": "delete",
		"id":     id,
	})
	if err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to delete requirement: %v", err))
	} else {
		m.addMessage("system", fmt.Sprintf("Requirement deleted: %s", id))
	}
	m.refreshViewport()
}

func (m *TUIModel) doSetRequirementPriority(args string) {
	parts := strings.Fields(args)
	if len(parts) < 2 {
		m.addMessage("system", "Usage: /req-priority <id> <high|medium|low>")
		m.refreshViewport()
		return
	}

	id := parts[0]
	priority := strings.ToLower(parts[1])

	validPriorities := map[string]bool{"high": true, "medium": true, "low": true}
	if !validPriorities[priority] {
		m.addMessage("error", fmt.Sprintf("Invalid priority: %s (use: high, medium, low)", priority))
		m.refreshViewport()
		return
	}

	todoTool := tool.GetTodoTool()
	raw, err := todoTool.Execute(context.Background(), map[string]interface{}{
		"action":   "update",
		"id":       id,
		"priority": priority,
	})
	if err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to update priority: %v", err))
	} else {
		title := ""
		if resMap, ok := raw.(map[string]interface{}); ok {
			if t, exists := resMap["title"]; exists {
				title = fmt.Sprintf("%v", t)
			}
		}
		m.addMessage("system", fmt.Sprintf("Priority set: %s -> %s", title, strings.ToUpper(priority)))
	}
	m.refreshViewport()
}

func (m *TUIModel) doShowContext() {
	history := m.agent.GetHistory()
	msgCount := len(history)
	ctxSize := 0
	for _, msg := range history {
		ctxSize += len(msg.Role) + len(msg.Content)
	}

	var b strings.Builder
	b.WriteString(fmt.Sprintf("\n Conversation Context\n"))
	b.WriteString(fmt.Sprintf("   Session:     %s...\n", m.sessionID[:8]))
	b.WriteString(fmt.Sprintf("   Messages:    %d\n", msgCount))
	b.WriteString(fmt.Sprintf("   Context:     %d chars\n", ctxSize))
	b.WriteString(fmt.Sprintf("   Model:       %s\n", m.modelName))

	// Show pending requirements
	b.WriteString("\n   Pending Requirements:\n")
	todoTool := tool.GetTodoTool()
	raw, err := todoTool.Execute(context.Background(), map[string]interface{}{
		"action": "list",
	})
	pendingCount := 0
	if err == nil {
		if resMap, ok := raw.(map[string]interface{}); ok {
			todos, _ := resMap["todos"].([]interface{})
			for _, item := range todos {
				todo, _ := item.(map[string]interface{})
				status, _ := todo["status"].(string)
				if status == "pending" || status == "in_progress" {
					pendingCount++
					title, _ := todo["title"].(string)
					shortTitle := title
					if len(shortTitle) > 45 {
						shortTitle = shortTitle[:42] + "..."
					}
					b.WriteString(fmt.Sprintf("     - %s\n", shortTitle))
				}
			}
		}
	}
	if pendingCount == 0 {
		b.WriteString("     (no pending requirements)\n")
	}

	m.addMessage("system", b.String())
	m.refreshViewport()
}

// ---------------------------------------------------------------------------
// Goal management commands
// ---------------------------------------------------------------------------

func (m *TUIModel) doGoal(args string) {
	goalsDir := filepath.Join(config.GetMagicHome(), "goals")

	// Initialize goal manager if needed
	if m.goalManager == nil {
		prov := m.agent.GetProvider()
		if prov == nil {
			m.addMessage("error", "Goal manager requires AI provider (not available)")
			m.refreshViewport()
			return
		}
		m.goalManager = agent.NewGoalManager(prov, goalsDir)

		// Try to load saved goal
		_ = m.goalManager.Load(m.sessionID)
	}

	parts := strings.SplitN(strings.TrimSpace(args), " ", 2)
	subcmd := parts[0]

	switch subcmd {
	case "", "status":
		goal := m.goalManager.GetStatus()
		if goal == nil {
			m.addMessage("system", "No active goal")
		} else {
			m.addMessage("system", fmt.Sprintf("Goal: %s\nState: %s | Turns: %d/%d", goal.Text, goal.State, goal.TurnCount, goal.MaxTurns))
		}
	case "pause":
		goal := m.goalManager.Pause()
		if goal != nil {
			m.addMessage("system", fmt.Sprintf("Goal paused: %s", goal.Text))
			m.goalManager.SaveWithSessionID(m.sessionID)
		} else {
			m.addMessage("system", "No active goal to pause")
		}
	case "resume":
		goal := m.goalManager.Resume()
		if goal != nil {
			m.addMessage("system", fmt.Sprintf("Goal resumed: %s (turn counter reset)", goal.Text))
			m.goalManager.SaveWithSessionID(m.sessionID)
		} else {
			m.addMessage("system", "No paused goal to resume")
		}
	case "clear":
		m.goalManager.Clear()
		m.addMessage("system", "Goal cleared")
	default:
		goalText := strings.TrimSpace(args)
		if goalText == "" {
			m.addMessage("system", "Usage: /goal <text> | /goal status | /goal pause | /goal resume | /goal clear")
		} else {
			goal := m.goalManager.SetGoal(goalText)
			m.addMessage("system", fmt.Sprintf("Goal set: %s (max %d turns)", goal.Text, goal.MaxTurns))
			m.goalManager.SaveWithSessionID(m.sessionID)
		}
	}
	m.refreshViewport()
}

// ---------------------------------------------------------------------------
// Kanban commands
// ---------------------------------------------------------------------------

func (m *TUIModel) doKanban(args string) {
	mgr, err := kanban.NewManager(config.GetMagicHome())
	if err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to initialize kanban: %v", err))
		m.refreshViewport()
		return
	}
	if err := mgr.Init(); err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to init kanban: %v", err))
		m.refreshViewport()
		return
	}
	defer mgr.Close()

	parts := strings.SplitN(strings.TrimSpace(args), " ", 2)
	subcmd := parts[0]
	subargs := ""
	if len(parts) > 1 {
		subargs = parts[1]
	}

	switch subcmd {
	case "", "board":
		m.doKanbanBoard(mgr)
	case "create":
		m.doKanbanCreate(mgr, subargs)
	case "list", "ls":
		m.doKanbanList(mgr, subargs)
	case "show":
		m.doKanbanShow(mgr, subargs)
	case "start":
		m.doKanbanStart(mgr, subargs)
	case "complete", "done":
		m.doKanbanComplete(mgr, subargs)
	case "delete", "del":
		m.doKanbanDelete(mgr, subargs)
	case "stats":
		m.doKanbanStats(mgr)
	default:
		m.addMessage("system", `Kanban commands:
  /kanban              - Show board
  /kanban create <t>   - Create task
  /kanban list [q]     - List tasks
  /kanban show <id>    - Show task
  /kanban start <id>   - Start task
  /kanban complete <id> - Complete task
  /kanban delete <id>  - Delete task
  /kanban stats        - Show statistics`)
	}
	m.refreshViewport()
}

func (m *TUIModel) doKanbanBoard(mgr *kanban.Manager) {
	board, err := mgr.GetBoard("")
	if err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to get board: %v", err))
		return
	}

	statuses := []kanban.TaskStatus{
		kanban.StatusTriage, kanban.StatusTodo, kanban.StatusReady,
		kanban.StatusRunning, kanban.StatusBlocked, kanban.StatusDone,
	}
	statusLabels := map[kanban.TaskStatus]string{
		kanban.StatusTriage:  "Triage",
		kanban.StatusTodo:    "Todo",
		kanban.StatusReady:   "Ready",
		kanban.StatusRunning: "Running",
		kanban.StatusBlocked: "Blocked",
		kanban.StatusDone:    "Done",
	}

	var b strings.Builder
	b.WriteString("\n Kanban Board\n\n")

	for _, status := range statuses {
		tasks := board[status]
		label := statusLabels[status]
		b.WriteString(fmt.Sprintf(" %s (%d tasks)\n", label, len(tasks)))

		if len(tasks) == 0 {
			b.WriteString("   (empty)\n")
		} else {
			for _, task := range tasks {
				title := task.Title
				if len(title) > 55 {
					title = title[:52] + "..."
				}
				b.WriteString(fmt.Sprintf("   - [%s] %s\n", task.ID, title))
			}
		}
		b.WriteString("\n")
	}

	m.messages = append(m.messages, ChatMessage{
		Role:      "system",
		Content:   b.String(),
		Timestamp: time.Now(),
	})
}

func (m *TUIModel) doKanbanCreate(mgr *kanban.Manager, args string) {
	if args == "" {
		m.addMessage("system", "Usage: /kanban create <title>")
		return
	}

	assignee := os.Getenv("USER")
	if assignee == "" {
		assignee = "agent"
	}

	task, err := mgr.CreateTask(args, "", assignee)
	if err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to create task: %v", err))
	} else {
		m.addMessage("system", fmt.Sprintf("Task created: %s\n  Title: %s\n  Status: %s", task.ID, task.Title, task.Status))
	}
}

func (m *TUIModel) doKanbanList(mgr *kanban.Manager, args string) {
	filter := kanban.TaskFilter{}
	if args != "" {
		filter.Search = args
	}

	tasks, err := mgr.ListTasks(filter)
	if err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to list tasks: %v", err))
		return
	}

	if len(tasks) == 0 {
		m.addMessage("system", "No tasks found")
		return
	}

	var b strings.Builder
	b.WriteString(fmt.Sprintf("\n Tasks (%d)\n\n", len(tasks)))
	for _, task := range tasks {
		title := task.Title
		if len(title) > 50 {
			title = title[:47] + "..."
		}
		assignee := ""
		if task.Assignee != "" {
			assignee = fmt.Sprintf(" @%s", task.Assignee)
		}
		b.WriteString(fmt.Sprintf("  [%s] %s - %s%s\n", task.Status, task.ID, title, assignee))
	}

	m.addMessage("system", b.String())
}

func (m *TUIModel) doKanbanShow(mgr *kanban.Manager, args string) {
	if args == "" {
		m.addMessage("system", "Usage: /kanban show <task-id>")
		return
	}

	task, err := mgr.GetTask(args)
	if err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to get task: %v", err))
		return
	}

	body := task.Body
	if body == "" {
		body = "(no description)"
	}

	m.addMessage("system", fmt.Sprintf("Task: %s\nTitle: %s\nStatus: %s\nPriority: %d\nAssignee: %s\n\n%s",
		task.ID, task.Title, task.Status, task.Priority, task.Assignee, body))
}

func (m *TUIModel) doKanbanStart(mgr *kanban.Manager, args string) {
	if args == "" {
		m.addMessage("system", "Usage: /kanban start <task-id>")
		return
	}
	if _, err := mgr.StartTask(args); err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to start task: %v", err))
	} else {
		m.addMessage("system", fmt.Sprintf("Task %s started", args))
	}
}

func (m *TUIModel) doKanbanComplete(mgr *kanban.Manager, args string) {
	if args == "" {
		m.addMessage("system", "Usage: /kanban complete <task-id>")
		return
	}
	if _, err := mgr.CompleteTask(args, ""); err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to complete task: %v", err))
	} else {
		m.addMessage("system", fmt.Sprintf("Task %s completed", args))
	}
}

func (m *TUIModel) doKanbanDelete(mgr *kanban.Manager, args string) {
	if args == "" {
		m.addMessage("system", "Usage: /kanban delete <task-id>")
		return
	}
	if err := mgr.DeleteTask(args); err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to delete task: %v", err))
	} else {
		m.addMessage("system", fmt.Sprintf("Task %s deleted", args))
	}
}

func (m *TUIModel) doKanbanStats(mgr *kanban.Manager) {
	board, err := mgr.GetBoard("")
	if err != nil {
		m.addMessage("error", fmt.Sprintf("Failed to get board: %v", err))
		return
	}

	total := 0
	var b strings.Builder
	b.WriteString("\n Kanban Statistics\n\n")

	statuses := []kanban.TaskStatus{
		kanban.StatusTriage, kanban.StatusTodo, kanban.StatusReady,
		kanban.StatusRunning, kanban.StatusBlocked, kanban.StatusDone,
	}
	statusLabels := map[kanban.TaskStatus]string{
		kanban.StatusTriage:  "Triage",
		kanban.StatusTodo:    "Todo",
		kanban.StatusReady:   "Ready",
		kanban.StatusRunning: "Running",
		kanban.StatusBlocked: "Blocked",
		kanban.StatusDone:    "Done",
	}

	for _, status := range statuses {
		count := len(board[status])
		total += count
		b.WriteString(fmt.Sprintf("  %-12s %d\n", statusLabels[status], count))
	}
	b.WriteString(fmt.Sprintf("  %-12s %d\n", "Total", total))

	m.addMessage("system", b.String())
}

// ---------------------------------------------------------------------------
// Mode management
// ---------------------------------------------------------------------------

func (m *TUIModel) doMode(args string) {
	args = strings.TrimSpace(strings.ToLower(args))

	switch args {
	case "coding":
		if m.codingMode {
			m.addMessage("system", "Already in CODING mode.")
		} else {
			m.codingMode = true
			m.applyCodingMode()
			m.addMessage("system", "Switched to CODING mode.\n- Elevated permissions: arbitrary commands, pipes, chains, command substitution\n- Extended timeouts: up to 10 min (commands), 10 min (code execution)\n- Memory limit: 4GB for code execution\n- New tools available: batch_file_ops, project_analyze, diff_patch\n- Dangerous commands (rm -rf /, shutdown, etc.) are still blocked")
		}
	case "chat":
		if !m.codingMode {
			m.addMessage("system", "Already in CHAT mode.")
		} else {
			m.codingMode = false
			m.applyCodingMode()
			m.addMessage("system", "Switched to CHAT mode. Standard safety restrictions applied.")
		}
	default:
		currentMode := "chat"
		if m.codingMode {
			currentMode = "coding"
		}
		m.addMessage("system", fmt.Sprintf("Current mode: %s\nUsage: /mode coding | /mode chat", currentMode))
	}
	m.refreshViewport()
}

// applyCodingMode updates the agent system prompt and tool restrictions based on current mode
func (m *TUIModel) applyCodingMode() {
	// Rebuild system prompt
	newPrompt := buildSystemPrompt(m.cfg, m.codingMode)

	// Update agent system prompt by replacing the first message in history
	history := m.agent.GetHistory()
	if len(history) > 0 && history[0].Role == "system" {
		history[0].Content = newPrompt
		m.agent.SetHistory(history)
	}

	// Update tool coding mode
	if m.registry != nil {
		if execTool, err := m.registry.Get("execute_command"); err == nil {
			if ect, ok := execTool.(*tool.ExecuteCommandTool); ok {
				ect.SetCodingMode(m.codingMode)
			}
		}
		if codeTool, err := m.registry.Get("execute_code"); err == nil {
			if ect, ok := codeTool.(*tool.ExecuteCodeTool); ok {
				ect.SetCodingMode(m.codingMode)
			}
		}
	}
}

func (m *TUIModel) saveSession() {
	if m.store == nil {
		return
	}

	// Get token stats from agent
	inputTokens, outputTokens, cacheReadTokens := m.agent.GetTokenStats()

	sess := &session.Session{
		ID:              m.sessionID,
		Profile:         m.cfg.Profile,
		Platform:        "tui",
		Messages:        m.agent.GetHistory(),
		InputTokens:     inputTokens,
		OutputTokens:    outputTokens,
		CacheReadTokens: cacheReadTokens,
	}

	// Use background context to avoid blocking
	_ = m.store.SaveSession(context.Background(), sess)
}

func (m *TUIModel) doExit() {
	m.saveSession()
}

// ---------------------------------------------------------------------------
// RunTUI - entry point
// ---------------------------------------------------------------------------

// RunTUI starts the TUI chat interface
func RunTUI(ctx context.Context, cfg *config.Config, prov provider.Provider, registry *tool.Registry, store *session.Store, opts ...func(*TUIModel)) error {
	// TUI 占用整个终端（alt-screen）：内部日志继续写 stderr 会直接打花
	// 界面（WARN/INFO 行覆盖输入框与消息区）。重定向到日志文件。
	silenceTerminalLogs()

	// Generate tools schema for provider
	toolsSchema := getToolsSchema(registry)

	// Chat/coding mode is a TUI runtime toggle (/mode), always start in chat mode.
	codingMode := false

	// Build system prompt
	systemPrompt := buildSystemPrompt(cfg, codingMode)

	// Prepare agent options
	var agentOpts []agent.AgentOption

	// Initialize Cortex if enabled
	if cfg.Cortex.Enabled {
		cortexDir := filepath.Join(config.GetMagicHome(), "cortex")
		cortexMgr := cortex.NewManagerWithProfile(cortexDir, prov, cfg.ActiveProfile())
		if err := cortexMgr.Start(); err == nil {
			agentOpts = append(agentOpts, agent.WithCortex(cortexMgr))
		}
	}

	// 应用 PII 脱敏配置（来自 config.Privacy）
	if cfg.Privacy != nil {
		agentOpts = append(agentOpts, agent.WithPrivacy(cfg.Privacy))
	}

	// 审批策略：TUI 是交互通道（stdin 提示可用），但此前完全没接主配置，
	// agent 跑在内置默认钩子（DefaultConfig → smart）上——用户在设置页把
	// approval.strategy 改成 auto / manual 对 TUI 一律无效。现在接上主配置
	// 并声明 cli 通道；同时把工作目录注入 ctx（见下方 RunConversation 调用），
	// 否则 write_file/file_edit 的 C2 范围放行永远判否，每次写文件都要确认。
	if mgr := approval.NewManagerFromAppConfigOrWarn(cfg.Approval, "TUI"); mgr != nil {
		agentOpts = append(agentOpts,
			agent.WithApprovalManager(mgr),
			agent.WithApprovalChannel(approval.ChannelCLI),
		)
	}

	// Initialize skill manager
	var skillMgr *skills.Manager
	if sm, err := skills.NewManager(); err == nil {
		skillMgr = sm
	}

	// Initialize agent (with cortex option if enabled)
	aiAgent := agent.NewEnhancedAgent(prov, registry, toolsSchema, systemPrompt, agentOpts...)

	// Generate session ID
	sessionID := uuid.New().String()
	aiAgent.SetSession(sessionID)

	// Load skills context (compact list only)
	if skillMgr != nil {
		if skillsList := skillMgr.GetSkillsList(); skillsList != "" {
			aiAgent.AddSkillsContext(skillsList)
		}
	}

	// Create TUI model
	m := NewTUIModel(aiAgent, registry, store, cfg)

	// 注入审批提示：把请求送进 bubbletea 主循环，等用户按 y/n。
	//
	// 没有这一步时，审批钩子会走默认的 CLI 分支直接读 stdin——而 bubbletea
	// 独占终端，结果是界面花屏 + 30 秒超时 deny。有 promptFunc 后，钩子阻塞在
	// reply channel 上，界面保持可用，超时仍由钩子的 cliTimeout 兜底。
	if ah := aiAgent.GetApprovalHook(); ah != nil {
		ah.SetPromptFunc(func(command, reason string, risk approval.RiskLevel) bool {
			req := &approvalRequestMsg{
				command: command,
				reason:  reason,
				risk:    risk,
				reply:   make(chan bool, 1),
			}
			// Send 可能阻塞（主循环还没起来/已退出）：用 select 兜底，避免
			// agent goroutine 永久卡住。
			select {
			case m.streamCh <- req:
			case <-time.After(200 * time.Millisecond):
				// 主循环不可用：交给钩子的超时策略处理（拒绝）。
				return false
			}
			select {
			case approved := <-req.reply:
				return approved
			case <-time.After(5 * time.Minute):
				return false
			}
		})
	}

	// Apply initial coding mode if configured
	if codingMode {
		m.codingMode = true
		m.applyCodingMode()
	}

	// Apply options
	for _, opt := range opts {
		opt(&m)
	}

	// Run BubbleTea program
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	_, err := p.Run()
	return err
}

// WithStreaming enables streaming mode for RunTUI
func WithStreaming(enabled bool) func(*TUIModel) {
	return func(m *TUIModel) {
		m.streamingOn = enabled
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func escapeJSONTUI(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return s
	}
	return string(b)
}

func parseReqArgsTUI(args string) (string, string) {
	priority := "medium"
	text := args
	parts := strings.Fields(args)
	for i, p := range parts {
		if p == "--priority" || p == "-p" {
			if i+1 < len(parts) {
				pval := strings.ToLower(parts[i+1])
				switch pval {
				case "high", "h":
					priority = "high"
				case "low", "l":
					priority = "low"
				default:
					priority = "medium"
				}
				cleaned := make([]string, 0, len(parts)-2)
				for j, pp := range parts {
					if j == i || j == i+1 {
						continue
					}
					cleaned = append(cleaned, pp)
				}
				text = strings.Join(cleaned, " ")
			}
			break
		}
	}
	return strings.TrimSpace(text), priority
}

// estimateTokens provides a rough token count estimate.
// English: ~4 chars/token, CJK: ~2 chars/token, mixed: weighted average.
func estimateTokens(text string) int {
	if len(text) == 0 {
		return 0
	}
	cjk := 0
	other := 0
	for _, r := range text {
		if r >= 0x4E00 && r <= 0x9FFF || r >= 0x3400 && r <= 0x4DBF || r >= 0xF900 && r <= 0xFAFF {
			cjk++
		} else {
			other++
		}
	}
	// CJK: ~1.5 tokens per char, English: ~4 chars per token
	return cjk + other/4
}
