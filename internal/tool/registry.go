package tool

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/magicwubiao/go-magic/internal/kanban"
	"github.com/magicwubiao/go-magic/internal/subagent"
)

// Common tool errors
var (
	ErrToolNotFound        = errors.New("tool not found")
	ErrInvalidParameters   = errors.New("invalid parameters")
	ErrToolExecutionFailed = errors.New("tool execution failed")
	ErrToolTimeout         = errors.New("tool execution timeout")
)

// ToolStats holds execution statistics for a single tool
type ToolStats struct {
	TotalCalls   int           `json:"total_calls"`
	SuccessCalls int           `json:"success_calls"`
	FailedCalls  int           `json:"failed_calls"`
	SuccessRate  float64       `json:"success_rate"`
	AvgDuration  time.Duration `json:"avg_duration"`
	LastUsed     time.Time     `json:"last_used"`
	// Hidden 表示该工具当前因"近期持续失败"被排除在模型可见清单之外
	// （见 hiddenForRecentFailures）。只影响 ListWithSchemas/ListAvailable，
	// 不影响管理端展示与 Execute。
	Hidden bool `json:"hidden"`
}

// toolOutcome 单次调用结果样本（带时间戳），用于"持续失败工具"的滑动窗口判定。
type toolOutcome struct {
	success bool
	at      time.Time
}

// 失败工具隐藏的判定参数。
//
// 动机：持续失败的工具留在模型清单里只会诱使模型反复选中、反复失败，
// 最后烧到 loop nudge / 重复失败收口。隐藏后模型自然改走别的工具。
// 恢复不靠定时器：窗口内的失败样本随时间过期（failureHideRecency），
// 或被后续成功挤出环形缓冲（failureHideWindow），两种机制都会让工具
// 重新回到清单 —— 不存在"一旦隐藏永远藏下去"的失败模式。
var (
	// 滑动窗口内至少要有的样本数：太少不可信（一次网络抖动就会误伤）。
	failureHideMinSamples = 6
	// 窗口内成功率低于该值才隐藏（≤0.2 即 6 次里最多 1 次成功）。
	failureHideMaxSuccessRate = 0.2
	// 失败样本的时间有效性：更早的样本不计入窗口。
	failureHideRecency = 10 * time.Minute
	// 环形缓冲容量：成功样本会把它顶掉。
	failureHideWindow = 12
)

// failureHideExempt 永不因"近期失败"从模型清单隐藏的核心工具。
//
// 实测教训（2026-11-17 翻译批量编辑）：agent 按过期清单整批下发 file_edit，
// "old_content 已被前序编辑改掉"属于正常业务现象，失败会成批出现并触发
// 隐藏。此时模型看不到工具 schema，却仍会按对话历史继续调用——只能凭记忆
// 瞎编参数，失败进一步放大，形成连环回声。对编辑链路主干关闭隐藏机制：
// 失败照常记录统计与日志，但 schema 始终可见，让模型能带着工具描述自我纠正。
var failureHideExempt = map[string]bool{
	"file_edit":  true,
	"write_file": true,
}

// Registry 管理工具注册和执行
type Registry struct {
	mu       sync.RWMutex
	tools    map[string]Tool
	timeouts map[string]time.Duration
	executor ToolExecutor

	// 动态工具
	dynamicTools   map[string]*DynamicTool
	dynamicToolsMu sync.RWMutex

	// 日志
	logger Logger

	// 统计
	stats   map[string]*ToolStats
	statsMu sync.RWMutex

	// 近期调用结果环形缓冲（按工具名分桶），失败工具隐藏的数据源。
	outcomes map[string][]toolOutcome

	// strictCommandList 是 execute_command 的严格清单模式开关，由
	// SetStrictCommandList 在 RegisterAll 之前设置（见 pkg/config.ToolsConfig）。
	strictCommandList bool

	// 工具集过滤（config tools.enabled/disabled，见 SetToolsetFilter）。
	// 只影响暴露给模型的清单（ListWithSchemas / ListAvailable）；
	// 管理端 listing（List / ListAllWithSchemas）与 Execute 不受影响，
	// 这样后台任务仍能调被隐藏的工具，前端也仍能看到完整清单。
	filterEnabled  []string
	filterDisabled []string
}

// Logger 工具日志接口
type Logger interface {
	LogToolExecution(name string, params, result map[string]interface{}, duration time.Duration, err error)
}

// defaultLogger 默认日志实现
type defaultLogger struct{}

func (l *defaultLogger) LogToolExecution(name string, params, result map[string]interface{}, duration time.Duration, err error) {
	if err != nil {
		log.Printf("[TOOL] %s failed after %v: %v", name, duration, err)
	} else {
		log.Printf("[TOOL] %s completed in %v", name, duration)
	}
}

// SetTimeout 设置工具的默认超时时间
func (r *Registry) SetTimeout(name string, timeout time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.timeouts[name] = timeout
}

// browserTabLocks 按 tab 串行化浏览器工具的底层 CDP 操作。
//
// 所有 browser_* 工具共用同一个 tab（同一个 CDP target）。并行下发时
// browser_vision 的 FullScreenshot 会临时改写 device metrics，而
// browser_back 正在导航——两者互相踩，常见结果是双双 context deadline
// exceeded，可动作其实已经执行完了（见 base.go 的超时宽限）。
// 在注册表这个唯一入口上锁，可以同时覆盖 agent、MCP 与 HTTP 调用方。
var browserTabLocks sync.Map // tabID -> *sync.Mutex

// lockBrowserTab 获取（并创建）指定 tab 的操作锁，返回解锁函数。
func lockBrowserTab(params map[string]interface{}) func() {
	tabID := "default"
	if id, ok := params["tab_id"].(string); ok && strings.TrimSpace(id) != "" {
		tabID = id
	}
	v, _ := browserTabLocks.LoadOrStore(tabID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// serializeBrowserTool 对 browser_* 工具做按-tab 串行化，返回解锁函数。
// 非浏览器工具返回 nil，调用方可直接 defer 一个空函数。
func serializeBrowserTool(name string, params map[string]interface{}) func() {
	if !strings.HasPrefix(name, "browser_") {
		return func() {}
	}
	return lockBrowserTab(params)
}

// GetTimeout 获取工具的默认超时时间
func (r *Registry) GetTimeout(name string) time.Duration {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.timeouts[name]
}

// SetLogger 设置日志处理器
func (r *Registry) SetLogger(logger Logger) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logger = logger
}

// NewRegistry 创建一个新的工具注册表
func NewRegistry() *Registry {
	return &Registry{
		tools:        make(map[string]Tool),
		timeouts:     make(map[string]time.Duration),
		executor:     NewDefaultToolExecutor(),
		dynamicTools: make(map[string]*DynamicTool),
		logger:       &defaultLogger{},
		stats:        make(map[string]*ToolStats),
		outcomes:     make(map[string][]toolOutcome),
	}
}

// SetStrictCommandList 把 execute_command 切到严格清单模式（必须在 RegisterAll
// 之前调用；RegisterAll 内部据此配置它创建的 execute_command 实例）。
//
// 默认 false：标准工具链清单只作为「常见命令」信号，未列出的命令交给审批层
// 判断（见 ExecuteCommandTool.checkWhitelist）。true：未列出的命令直接拒绝。
// 对应配置项 tools.strict_command_list。
func (r *Registry) SetStrictCommandList(strict bool) {
	r.strictCommandList = strict
}

// SetCronJobManager 把 cron.Manager 注入已注册的 cronjob 工具。注册表先于
// cron manager 创建，所以采用事后注入而不是构造参数。找不到工具时静默跳过
// （TUI 等场景可能未注册该工具）。
func (r *Registry) SetCronJobManager(mgr CronJobManager) {
	r.mu.RLock()
	t, err := r.Get("cronjob")
	r.mu.RUnlock()
	if err != nil {
		return
	}
	if cj, ok := t.(*CronJobTool); ok {
		cj.SetManager(mgr)
	}
}

// RegisterAll 注册所有内置工具
func (r *Registry) RegisterAll(workDir string) {
	// File tools
	r.Register(&ReadFileTool{})
	r.Register(&WriteFileTool{})
	r.Register(&FileEditTool{})
	r.Register(&ListFilesTool{})
	r.Register(NewDirectoryTreeTool())
	r.Register(&SearchInFilesTool{})

	// Web tools
	r.Register(&WebSearchTool{})
	// Note: WebExtractTool removed, use browser_navigate instead

	// Command execution with multiple backends (local, docker, ssh)
	execTool := NewSecureExecuteCommandTool(workDir)
	if r.strictCommandList {
		execTool.SetStrictWhitelist(true)
	}
	r.Register(execTool)

	// Code execution moved to plugins (python-runner, node-runner)
	// Use: magic plugin install python-runner / magic plugin install node-runner

	// Memory tools
	r.Register(&MemoryStoreTool{})
	r.Register(&MemoryRecallTool{})
	r.Register(&SearchHistoryTool{})

	// Todo tool
	r.Register(GetTodoTool())

	// Session search tool
	r.Register(GetSessionSearchTool())

	// Clarify tool (with native button support for Telegram/Discord)
	r.Register(NewClarifyTool())

	// LSP diagnostic tool - semantic analysis after file writes
	r.Register(NewLSPDiagnosticTool(workDir))

	// Media tools (image / voice / audio / X search). 这些工具需要外部 API Key，
	// 但都实现了 AvailabilityChecker：没配 key 时不会出现在工具清单里，等于没注册。
	// 注册在此处而不是某个"可选"方法里，是为了让 web / CLI / bot / gateway / cron
	// 五个入口一致地拿到同一套工具（此前 RegisterOptionalTools 无人调用，整批失效）。
	r.RegisterMediaTools()

	// ACP 外部 agent（Agent Client Protocol）。没配 acp.json 时 Available() 为 false，
	// 工具不会出现在清单里；注册动作本身很轻（不拉起任何子进程，连接是懒建立的）。
	r.RegisterACPTools()

	// Cron job tool
	r.Register(NewCronJobTool())

	// Interrupt tool - allows agent to interrupt its own execution
	r.Register(NewInterruptTool())

	// Delegation tools (sub-agent tasks) - will be registered when subagent manager is available
	// Call RegisterDelegationTools(manager) to enable them

	// Built-in code execution with tool access
	r.Register(NewExecuteCodeTool())

	// Gitignore tool for generating .gitignore files
	r.Register(NewGitignoreTool())

	// Coding-enhanced tools (useful in coding mode)
	r.Register(NewBatchFileOpsTool())
	r.Register(NewProjectAnalyzeTool())
	r.Register(NewDiffPatchTool())
	r.Register(NewLintTool())
	// format_code 与 lint 成对：只检查不修复会让模型在 lint 报出格式问题时无
	// 手可用（内置 code-quality / coding 两个技能正文都直接建议跑 gofmt）。
	// 此前它只有实现、从未注册——技能声明与实况不符的根源之一。
	r.Register(NewFormatTool())
	r.Register(NewAnalyzeErrorTool())

	// Skill invocation tool (will be registered when manager is set)
	// r.Register(&SkillInvokeTool{})

	// Browser tools - chromedp-based real browser automation
	bt := NewBrowserTools()
	r.Register(NewBrowserNavigateTool(bt))
	r.Register(NewBrowserClickTool(bt))
	r.Register(NewBrowserTypeTool(bt))
	r.Register(NewBrowserScrollTool(bt))
	r.Register(NewBrowserBackTool())
	r.Register(NewBrowserConsoleTool())
	r.Register(NewBrowserSnapshotTool(bt))
	r.Register(NewBrowserGetImagesTool(bt))
	// Additional browser tools (hermes-agent parity)
	r.Register(NewBrowserForwardTool())
	r.Register(NewBrowserRefreshTool())
	r.Register(NewBrowserWaitTool())
	r.Register(NewBrowserGetInfoTool())
	r.Register(NewBrowserClearCacheTool())
	r.Register(NewBrowserGetCookiesTool())
	r.Register(NewBrowserSetCookiesTool())
	r.Register(NewBrowserPressTool(bt))
	r.Register(NewBrowserVisionTool(bt))
	r.Register(NewBrowserDialogTool(bt))

	// Terminal & background process management (hermes-agent terminal toolset)
	r.Register(NewTerminalTool())
	r.Register(NewProcessTool())

	// Vision analysis (hermes-agent vision toolset)
	r.Register(NewVisionAnalyzeTool())

	// Desktop GUI control (computer use). 平台依赖是否齐备由
	// ComputerUseTool.Available() 在暴露工具清单时过滤。
	r.Register(NewComputerUseTool(""))

	// Legacy web tools - lightweight goquery-based
	r.Register(NewWebFetchTool())
	r.Register(NewWebSelectTool())

	// Utility tools
	r.Register(NewJSONTool())
	r.Register(NewYAMLTool())
	r.Register(NewStringTool())
	r.Register(NewHashTool())
	r.Register(NewUUIDTool())
	r.Register(NewRandomTool())
	r.Register(NewTimeTool())
	r.Register(NewMathTool())
	r.Register(NewCSVTool())
	r.Register(NewEnvTool())
	r.Register(NewSystemInfoTool())

	// Set default timeouts
	r.SetTimeout("execute_command", 120*time.Second)
	r.SetTimeout("web_search", 30*time.Second)
	r.SetTimeout("web_fetch", 30*time.Second)
	r.SetTimeout("web_select", 30*time.Second)
	// Browser automation tools - longer timeout for page loading. browser_navigate
	// manages its own 120s internal navigation deadline; the registry budget stays
	// above it so slow pages surface the tool's own error instead of a generic
	// executor timeout.
	r.SetTimeout("browser_navigate", 150*time.Second)
	r.SetTimeout("browser_snapshot", 60*time.Second)
	r.SetTimeout("browser_click", 30*time.Second)
	r.SetTimeout("browser_type", 30*time.Second)
	r.SetTimeout("browser_scroll", 30*time.Second)
	r.SetTimeout("browser_back", 60*time.Second)
	r.SetTimeout("browser_console", 30*time.Second)
	r.SetTimeout("browser_get_images", 60*time.Second)
	r.SetTimeout("browser_forward", 60*time.Second)
	r.SetTimeout("browser_refresh", 60*time.Second)
	r.SetTimeout("browser_wait", 60*time.Second)
	r.SetTimeout("browser_get_info", 30*time.Second)
	r.SetTimeout("browser_clear_cache", 30*time.Second)
	r.SetTimeout("browser_get_cookies", 30*time.Second)
	r.SetTimeout("browser_press", 30*time.Second)
	r.SetTimeout("browser_vision", 60*time.Second)
	r.SetTimeout("browser_dialog", 30*time.Second)
	r.SetTimeout("vision_analyze", 120*time.Second)
	r.SetTimeout("terminal", 120*time.Second)
	r.SetTimeout("process", 30*time.Second)
	// computer_use 单次动作 = 注入输入 + 抓一张全屏截图；4K 多屏在慢机器上可能
	// 超过默认 60s，macOS 首次抓屏还要等屏幕录制授权，所以给足 120s。
	r.SetTimeout("computer_use", 120*time.Second)
	// clarify 在 Web chat 会挂起等待用户答复（卡片交互），给足等待窗口；
	// 内部 bridge 另有同长的答复时限，工具超时只是最后兜底。
	r.SetTimeout("clarify", 300*time.Second)
}

// RegisterBotTools registers the full commonly-used tool set for Bot Mode.
// Bots are conversational agents with persistent sessions; they benefit from
// file I/O, web access, memory, coding tools, and utilities — everything
// except browser automation, Home Assistant, and heavy media tools.
func (r *Registry) RegisterBotTools(workDir string) {
	// File tools
	r.Register(&ReadFileTool{})
	r.Register(&WriteFileTool{})
	r.Register(&FileEditTool{})
	r.Register(&ListFilesTool{})
	r.Register(NewDirectoryTreeTool())
	r.Register(&SearchInFilesTool{})

	// Web tools
	r.Register(&WebSearchTool{})
	r.Register(NewWebFetchTool())
	r.Register(NewWebSelectTool())

	// Command execution
	r.Register(NewSecureExecuteCommandTool(workDir))
	r.Register(NewTerminalTool())
	r.Register(NewProcessTool())

	// Memory
	r.Register(&MemoryStoreTool{})
	r.Register(&MemoryRecallTool{})
	r.Register(&SearchHistoryTool{})

	// Todo
	r.Register(GetTodoTool())

	// Session search
	r.Register(GetSessionSearchTool())

	// Clarify
	r.Register(NewClarifyTool())

	// LSP diagnostic
	r.Register(NewLSPDiagnosticTool(workDir))

	// Cron
	r.Register(NewCronJobTool())

	// Interrupt
	r.Register(NewInterruptTool())

	// Code execution
	r.Register(NewExecuteCodeTool())

	// Gitignore
	r.Register(NewGitignoreTool())

	// Coding-enhanced tools
	r.Register(NewBatchFileOpsTool())
	r.Register(NewProjectAnalyzeTool())
	r.Register(NewDiffPatchTool())

	// Utility tools
	r.Register(NewJSONTool())
	r.Register(NewYAMLTool())
	r.Register(NewStringTool())
	r.Register(NewHashTool())
	r.Register(NewUUIDTool())
	r.Register(NewRandomTool())
	r.Register(NewTimeTool())
	r.Register(NewMathTool())
	r.Register(NewCSVTool())
	r.Register(NewEnvTool())
	r.Register(NewSystemInfoTool())
	r.Register(NewVisionAnalyzeTool())

	// Timeouts
	r.SetTimeout("execute_command", 120*time.Second)
	r.SetTimeout("web_search", 30*time.Second)
	r.SetTimeout("web_fetch", 30*time.Second)
	r.SetTimeout("web_select", 30*time.Second)
	r.SetTimeout("terminal", 120*time.Second)
	r.SetTimeout("process", 30*time.Second)
	r.SetTimeout("vision_analyze", 120*time.Second)
}

// GetAllTools 返回当前全部内置工具实例（基于 RegisterAll 构建，始终与注册表保持一致）。
// 主要用于 status/version 等展示场景。
func GetAllTools() []Tool {
	r := NewRegistry()
	r.RegisterAll("")
	tools := make([]Tool, 0, len(r.tools))
	for _, t := range r.tools {
		tools = append(tools, t)
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name() < tools[j].Name() })
	return tools
}

// Register 注册一个工具
func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// 同名工具是静默覆盖（map 赋值），调用方完全看不到自己的工具被顶掉。
	// 插件/连接器都可能拼出撞名（同一个 server 装两次、两个插件用同名工具），
	// 至少留一行日志，让"工具行为突然变了"有据可查。
	if prev, exists := r.tools[t.Name()]; exists {
		log.Printf("[Tool] duplicate tool name %q: %T replaced by %T", t.Name(), prev, t)
	}
	// 描述质量是"模型选对工具"的第一道闸门：空/过短描述会让模型只能靠
	// 工具名猜用途。这里只告警不拦截（测试桩与内部占位工具允许空描述），
	// 让低质量描述至少有据可查，不再静默上线。
	if d := t.Description(); len(strings.TrimSpace(d)) < 10 {
		log.Printf("[Tool] tool %q has an empty or too-short description (%d chars): "+
			"the model will struggle to pick it correctly", t.Name(), len(d))
	}
	r.tools[t.Name()] = t

	// 工具自带超时预算（见 TimeoutProvider）：注册时落到 timeouts 表，
	// 这样 GetTimeout 不必知道工具类型。显式 SetTimeout 仍可覆盖它——
	// 调用点通常注册完再调 SetTimeout，因此顺序天然正确。
	if tp, ok := t.(TimeoutProvider); ok {
		if d := tp.Timeout(); d > 0 {
			r.timeouts[t.Name()] = d
		}
	}
}

// Unregister 注销一个工具
func (r *Registry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.tools, name)
	delete(r.timeouts, name)
}

// Get 获取工具实例
func (r *Registry) Get(name string) (Tool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	t, ok := r.tools[name]
	if !ok {
		names := make([]string, 0, len(r.tools))
		for n := range r.tools {
			names = append(names, n)
		}
		return nil, toolNotFoundError(name, names)
	}
	return t, nil
}

// ResolveToolName 把模型可能叫错的工具名解析为实际要执行的已注册工具名。
// 名字本身已注册时原样返回；命中确定性别名（如 run_shell_command → execute_command）
// 时返回目标名；无法解析时返回空串。仅用于调用前纠正名字，不改变 Get 的严格语义。
func (r *Registry) ResolveToolName(name string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return resolveToolName(name, func(n string) bool {
		_, ok := r.tools[n]
		return ok
	})
}

// List 返回所有已注册的工具名称
func (r *Registry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		names = append(names, name)
	}
	return names
}

// SetToolsetFilter 设置暴露清单的工具集过滤，来源是 config 的
// tools.enabled / tools.disabled（元素为分类 id，见 ToolCategories；
// 也接受单个工具名和 "all"）。传空切片 = 不过滤，全部暴露。
//
// 语义：disabled 命中（"all"、分类 id 或工具名）→ 隐藏；enabled 命中可
// 覆盖 disabled 单条。enabled 不是白名单 —— 只在某项被 disabled 命中时
// 才参与判定，否则填了 enabled 会把没填的项全部隐藏（旧 UI 逻辑的坑）。
//
// 过滤只作用于 ListWithSchemas / ListAvailable（模型可见清单）。
// 注意调用时机：注册完成后、构建 agent 之前设置；配置热更新后需重新调用。
func (r *Registry) SetToolsetFilter(enabled, disabled []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.filterEnabled = append([]string(nil), enabled...)
	r.filterDisabled = append([]string(nil), disabled...)
}

// toolsetAllowed 判断单个工具是否应出现在暴露清单。调用方必须已持 r.mu 读锁。
func (r *Registry) toolsetAllowed(name string) bool {
	if len(r.filterEnabled) == 0 && len(r.filterDisabled) == 0 {
		return true
	}
	cat := CategoryOfTool(name)
	if cat == "" {
		cat = OtherCategoryID
	}
	return ToolsetFilterAllows(cat, name, r.filterEnabled, r.filterDisabled)
}

// ToolsetFilterAllows 按统一的语义判断某个工具/分类是否暴露。
// catID 为 OtherCategoryID 或 ToolCategories 里的 id；toolName 用于
// 单工具粒度的开关。server 端展示开关状态时也用它，保证"看到的状态"
// 与"实际过滤"一致。
func ToolsetFilterAllows(catID, toolName string, enabled, disabled []string) bool {
	allowed := true
	for _, d := range disabled {
		if d == "all" || d == catID || (toolName != "" && d == toolName) {
			allowed = false
			break
		}
	}
	if !allowed {
		for _, e := range enabled {
			if e == "all" || e == catID || (toolName != "" && e == toolName) {
				return true
			}
		}
	}
	return allowed
}

// ListWithSchemas 返回所有可用工具及其 Schema。
// 两层过滤：
//  1. 不可用的工具（实现了 AvailabilityChecker 且 Available() 为 false），
//     避免向 LLM 暴露必然失败的工具（hermes check_fn 对齐）；
//  2. SetToolsetFilter 设置的 tools.enabled/disabled 开关。
func (r *Registry) ListWithSchemas() []map[string]interface{} {
	r.mu.RLock()
	defer r.mu.RUnlock()

	schemas := make([]map[string]interface{}, 0, len(r.tools))
	toolSchema := &ToolSchema{}
	for _, t := range r.tools {
		if !IsToolAvailable(t) {
			continue
		}
		if !r.toolsetAllowed(t.Name()) {
			continue
		}
		// 近期持续失败的工具不进模型清单（见 ToolStats.Hidden 注释）：
		// 留着只会诱使模型反复选中、反复失败。后台任务与管理端不受影响。
		if r.hiddenForRecentFailures(t.Name()) {
			continue
		}
		schemas = append(schemas, toolSchema.ToOpenAISchema(t))
	}
	return schemas
}

// ListAllWithSchemas 返回全部工具（含不可用的）及其 Schema，供管理界面使用。
func (r *Registry) ListAllWithSchemas() []map[string]interface{} {
	r.mu.RLock()
	defer r.mu.RUnlock()

	schemas := make([]map[string]interface{}, 0, len(r.tools))
	toolSchema := &ToolSchema{}
	for _, t := range r.tools {
		schemas = append(schemas, toolSchema.ToOpenAISchema(t))
	}
	return schemas
}

// ListAvailable 返回当前可用的工具实例（按名称排序），供构建 LLM 工具清单使用。
// 过滤规则与 ListWithSchemas 一致（可用性 + tools.enabled/disabled 开关）。
func (r *Registry) ListAvailable() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	tools := make([]Tool, 0, len(r.tools))
	for _, t := range r.tools {
		if !IsToolAvailable(t) {
			continue
		}
		if !r.toolsetAllowed(t.Name()) {
			continue
		}
		// 与 ListWithSchemas 一致：近期持续失败的工具不进模型清单。
		if r.hiddenForRecentFailures(t.Name()) {
			continue
		}
		tools = append(tools, t)
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name() < tools[j].Name() })
	return tools
}

// Execute 执行工具
func (r *Registry) Execute(ctx context.Context, name string, args map[string]interface{}) (interface{}, error) {
	// 调用方（agent）已在审批前纠正过别名；这里再兜一层，覆盖直接调用 Registry 的场景。
	if resolved := r.ResolveToolName(name); resolved != "" && resolved != name {
		name = resolved
	}
	t, err := r.Get(name)
	if err != nil {
		return nil, err
	}

	// 检查动态工具是否过期
	r.dynamicToolsMu.RLock()
	if dt, ok := r.dynamicTools[name]; ok {
		if dt.IsExpired() {
			r.dynamicToolsMu.RUnlock()
			r.dynamicToolsMu.Lock()
			delete(r.dynamicTools, name)
			r.dynamicToolsMu.Unlock()
			return nil, fmt.Errorf("dynamic tool %s has expired", name)
		}
	}
	r.dynamicToolsMu.RUnlock()

	// 获取超时时间
	timeout := r.GetTimeout(name)
	if timeout == 0 {
		timeout = DefaultTimeout
	}

	// 使用执行器执行
	// 浏览器工具共享同一个 tab，按 tab 串行（见 serializeBrowserTool）。
	unlock := serializeBrowserTool(name, args)
	result := r.executor.ExecuteWithProtection(ctx, t, args, timeout)
	unlock()

	// 记录统计
	r.recordStat(name, result)

	// 记录日志
	r.mu.RLock()
	logger := r.logger
	r.mu.RUnlock()
	if logger != nil {
		resultMap := make(map[string]interface{})
		if result.Result != nil {
			resultMap["result"] = result.Result
		}
		logger.LogToolExecution(name, args, resultMap, result.Duration, result.Error)
	}

	return result.Result, result.Error
}

// recordStat records execution statistics for a tool
func (r *Registry) recordStat(name string, result ToolExecutionResult) {
	r.statsMu.Lock()
	defer r.statsMu.Unlock()

	stat, ok := r.stats[name]
	if !ok {
		stat = &ToolStats{}
		r.stats[name] = stat
	}

	stat.TotalCalls++
	if result.Error != nil {
		stat.FailedCalls++
	} else {
		stat.SuccessCalls++
	}
	stat.SuccessRate = float64(stat.SuccessCalls) / float64(stat.TotalCalls)
	// Simple moving average for duration
	if stat.AvgDuration == 0 {
		stat.AvgDuration = result.Duration
	} else {
		stat.AvgDuration = (stat.AvgDuration + result.Duration) / 2
	}
	stat.LastUsed = time.Now()

	// 近期结果环形缓冲：失败工具隐藏的数据源（见 hiddenForRecentFailures）。
	r.outcomes[name] = append(r.outcomes[name], toolOutcome{
		success: result.Error == nil,
		at:      time.Now(),
	})
	if len(r.outcomes[name]) > failureHideWindow {
		r.outcomes[name] = r.outcomes[name][len(r.outcomes[name])-failureHideWindow:]
	}

	// 状态翻转只在这一处判定和记录，清单查询侧只读结论，避免每次
	// List 都打日志刷屏。
	wasHidden := stat.Hidden
	nowHidden := r.hiddenForRecentFailuresLocked(name)
	stat.Hidden = nowHidden
	if nowHidden && !wasHidden {
		failedInWindow := 0
		cutoff := time.Now().Add(-failureHideRecency)
		for _, o := range r.outcomes[name] {
			if !o.at.Before(cutoff) && !o.success {
				failedInWindow++
			}
		}
		log.Printf("[Tool] hiding %q from model-facing lists: %d of the last %d recent calls failed "+
			"(it will reappear automatically once recent failures age out or a call succeeds)", name, failedInWindow, failureHideMinSamples)
	} else if !nowHidden && wasHidden {
		log.Printf("[Tool] %q back in the model-facing lists: recent failure window cleared", name)
	}
}

// hiddenForRecentFailures 判断工具是否应因"近期持续失败"从模型清单隐藏。
// 判定完全基于滑动窗口，因此隐藏是自愈的：样本过期或出现成功即恢复。
// 调用方必须已持有 r.statsMu。
func (r *Registry) hiddenForRecentFailuresLocked(name string) bool {
	// 核心编辑工具永不隐藏（见 failureHideExempt 注释）。
	if failureHideExempt[name] {
		return false
	}
	outcomes := r.outcomes[name]
	cutoff := time.Now().Add(-failureHideRecency)
	success, total := 0, 0
	for _, o := range outcomes {
		if o.at.Before(cutoff) {
			continue
		}
		total++
		if o.success {
			success++
		}
	}
	if total < failureHideMinSamples {
		return false
	}
	return float64(success)/float64(total) <= failureHideMaxSuccessRate
}

// hiddenForRecentFailures 是 locked 版本的加锁包装，供清单查询侧使用。
func (r *Registry) hiddenForRecentFailures(name string) bool {
	r.statsMu.RLock()
	defer r.statsMu.RUnlock()
	return r.hiddenForRecentFailuresLocked(name)
}

// GetStats returns all tool statistics
func (r *Registry) GetStats() map[string]*ToolStats {
	r.statsMu.RLock()
	defer r.statsMu.RUnlock()

	result := make(map[string]*ToolStats, len(r.stats))
	for k, v := range r.stats {
		cp := *v
		result[k] = &cp
	}
	return result
}

// ExecuteWithTimeout 执行工具并指定超时时间
func (r *Registry) ExecuteWithTimeout(ctx context.Context, name string, args map[string]interface{}, timeout time.Duration) (interface{}, error) {
	t, err := r.Get(name)
	if err != nil {
		return nil, err
	}

	unlock := serializeBrowserTool(name, args)
	result := r.executor.ExecuteWithProtection(ctx, t, args, timeout)
	unlock()
	return result.Result, result.Error
}

// ExecuteSafe 安全执行工具，捕获所有错误
func (r *Registry) ExecuteSafe(ctx context.Context, name string, args map[string]interface{}) ToolExecutionResult {
	t, err := r.Get(name)
	if err != nil {
		return ToolExecutionResult{
			ToolName: name,
			Params:   args,
			Error:    err,
		}
	}

	timeout := r.GetTimeout(name)
	if timeout == 0 {
		timeout = DefaultTimeout
	}

	return r.executor.ExecuteWithProtection(ctx, t, args, timeout)
}

// HasTool 检查工具是否已注册
func (r *Registry) HasTool(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.tools[name]
	return ok
}

// Count 返回已注册工具数量
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.tools)
}

// RegisterDynamic 注册一个动态工具（带 TTL）
func (r *Registry) RegisterDynamic(tool Tool, ttl time.Duration) {
	r.dynamicToolsMu.Lock()
	defer r.dynamicToolsMu.Unlock()
	r.dynamicTools[tool.Name()] = NewDynamicTool(tool, ttl)
}

// CleanupDynamic 清理过期的动态工具
func (r *Registry) CleanupDynamic() {
	r.dynamicToolsMu.Lock()
	defer r.dynamicToolsMu.Unlock()

	for name, dt := range r.dynamicTools {
		if dt.IsExpired() {
			delete(r.dynamicTools, name)
		}
	}
}

// GetToolInfo 获取工具信息
func (r *Registry) GetToolInfo(name string) (*ToolInfo, error) {
	t, err := r.Get(name)
	if err != nil {
		return nil, err
	}

	return &ToolInfo{
		Name:        t.Name(),
		Description: t.Description(),
		Schema:      t.Schema(),
	}, nil
}

// FilterToolsByPrefix 按前缀过滤工具
func (r *Registry) FilterToolsByPrefix(prefix string) []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	tools := make([]Tool, 0)
	for _, t := range r.tools {
		if len(t.Name()) >= len(prefix) && t.Name()[:len(prefix)] == prefix {
			tools = append(tools, t)
		}
	}
	return tools
}

// FilterToolsByKeyword 按关键词过滤工具
func (r *Registry) FilterToolsByKeyword(keyword string) []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	keyword = toLower(keyword)
	tools := make([]Tool, 0)
	for _, t := range r.tools {
		name := toLower(t.Name())
		desc := toLower(t.Description())
		if contains(name, keyword) || contains(desc, keyword) {
			tools = append(tools, t)
		}
	}
	return tools
}

// 辅助函数 - 使用标准库实现
func toLower(s string) string {
	return strings.ToLower(s)
}

func contains(s, substr string) bool {
	return strings.Contains(s, substr)
}

// RegisterSkillTool 注册技能工具（带 SkillInfoProvider）
func (r *Registry) RegisterSkillTool(provider SkillInfoProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools["skill"] = NewSkillInvokeTool(provider)
}

// RegisterWithSkillManager 注册所有工具，包括技能工具
func (r *Registry) RegisterWithSkillManager(skillManager SkillInfoProvider, workDir string) {
	r.RegisterAll(workDir)
	r.RegisterSkillTool(skillManager)
}

// RegisterDelegationTools 注册子代理委托工具（delegate_task / poll_task / list_tasks / cancel_task）。
// 需要在 subagent.Manager 创建并启动后调用。
func (r *Registry) RegisterDelegationTools(manager *subagent.Manager) {
	if manager == nil {
		return
	}
	r.Register(NewDelegateTaskTool(manager))
	r.Register(NewPollTaskTool(manager))
	r.Register(NewListTasksTool(manager))
	r.Register(NewCancelTaskTool(manager))
	r.SetTimeout("delegate_task", 60*time.Second)
	r.SetTimeout("poll_task", 90*time.Second)
	r.SetTimeout("list_tasks", 30*time.Second)
	r.SetTimeout("cancel_task", 30*time.Second)
}

// RegisterKanbanTools 注册看板工具并绑定全局 kanban manager。
// 需要在 kanban.Manager 初始化后调用；未初始化时调用会被安全跳过。
func (r *Registry) RegisterKanbanTools(manager *kanban.Manager) {
	if manager == nil {
		return
	}
	KanbanManager = manager
	r.Register(NewKanbanShowTool())
	r.Register(NewKanbanCompleteTool())
	r.Register(NewKanbanBlockTool())
	r.Register(NewKanbanUnblockTool())
	r.Register(NewKanbanListTool())
	r.Register(NewKanbanCommentTool())
	r.Register(NewKanbanCreateTool())
	r.Register(NewKanbanHeartbeatTool())
	r.Register(NewKanbanLinkTool())
	r.SetTimeout("kanban_show", 30*time.Second)
	r.SetTimeout("kanban_complete", 30*time.Second)
	r.SetTimeout("kanban_block", 30*time.Second)
	r.SetTimeout("kanban_unblock", 30*time.Second)
	r.SetTimeout("kanban_list", 30*time.Second)
	r.SetTimeout("kanban_comment", 30*time.Second)
	r.SetTimeout("kanban_create", 30*time.Second)
	r.SetTimeout("kanban_heartbeat", 30*time.Second)
	r.SetTimeout("kanban_link", 30*time.Second)
}
