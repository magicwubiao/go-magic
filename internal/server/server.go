package server

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/magicwubiao/go-magic/internal/acp"
	"github.com/magicwubiao/go-magic/internal/agent"
	"github.com/magicwubiao/go-magic/internal/agentplugin"
	"github.com/magicwubiao/go-magic/internal/approval"
	"github.com/magicwubiao/go-magic/internal/bot"
	"github.com/magicwubiao/go-magic/internal/bus"
	"github.com/magicwubiao/go-magic/internal/cortex"
	"github.com/magicwubiao/go-magic/internal/cron"
	"github.com/magicwubiao/go-magic/internal/goal"
	"github.com/magicwubiao/go-magic/internal/kanban"
	"github.com/magicwubiao/go-magic/internal/mcp"
	"github.com/magicwubiao/go-magic/internal/metrics"
	"github.com/magicwubiao/go-magic/internal/provider"
	"github.com/magicwubiao/go-magic/internal/session"
	"github.com/magicwubiao/go-magic/internal/skills"
	"github.com/magicwubiao/go-magic/internal/subagent"
	"github.com/magicwubiao/go-magic/internal/tool"
	"github.com/magicwubiao/go-magic/internal/usage"
	appconfig "github.com/magicwubiao/go-magic/pkg/config"
	"github.com/magicwubiao/go-magic/pkg/log"
	"github.com/magicwubiao/go-magic/pkg/policy"
	"github.com/magicwubiao/go-magic/pkg/types"
)

// all:dist 而不是 dist：Go 的 embed 规则会静默排除以 "_" 或 "." 开头的文件。
// vite 拆 chunk 后会产出这种名字的公共模块（如 _plugin-vue_export-helper-*.js），
// 一旦被排除，浏览器加载该 chunk 时收到的是 SPA fallback 的 HTML，
// 路由懒加载整体失败（"Failed to fetch dynamically imported module"）。
// 见 embed_dist_test.go 的一致性守卫。
//
//go:embed all:dist
var distFS embed.FS

type Server struct {
	mu sync.RWMutex
	// configMu serializes config.json writes from server-side handlers;
	// the gateway process writes the same file concurrently (QR login
	// credentials), so every persist must go through persistConfig.
	configMu  sync.Mutex
	startTime time.Time
	// cfgMu 保护 s.cfg **这个指针字段本身**（不是它指向的结构体内容）。
	//
	// 为什么需要它：s.cfg 会在运行期被整体替换（reloadConfig /
	// syncConfigFromDisk / handleConfig 的 raw 编辑器分支都做 `s.cfg = fresh`），
	// 而读取点极其分散 —— 有的在 s.mu 临界区内，有的只在 s.agentsMu 内
	// （sessions.go 设置工作目录时读 s.cfg.Memory.Enabled），有的干脆无锁
	// （handleConfig GET 分支自己）。读一个可能与 s.mu 写并发的指针就是
	// 数据竞态，`go test -race` 会直接报 DATA RACE，
	// 见 model_switch_deadlock_test.go::TestModelSwitchUnderConcurrentLoad。
	//
	// 锁的层级：cfgMu 是**叶子锁**，持 cfgMu 期间不得再去拿 s.mu / s.agentsMu
	// / configMu（否则立刻引入新的 AB-BA 面）。因为只保护一个指针的读写，
	// 临界区极短，从任何持有其它锁的位置调用它都是安全的 —— 这也正是它
	// 能同时给 s.mu 内、agentsMu 内、无锁三处读取点兜底的原因。
	//
	// 结构性内容（s.cfg.Provider、s.cfg.Approval 等字段）仍由 s.mu
	// 在写侧串行化；cfgMu 只解决"指针被替换"与"读指针"之间的竞态。
	cfgMu sync.Mutex
	cfg   *appconfig.Config
	// rebuildLiveProvider 是"保存 provider 后需要重建 provider + 清 agent 缓存"
	// 的延迟标记。
	//
	// 为什么需要它：handleProvidersSubRoutes 保存 provider 后要保证凭据落到
	// **正在运行**的 provider 实例上 —— 快路径（provider.ApplyCredentials）
	// 不碰锁、可以就地做；但慢路径要重建 provider 并清 agent 缓存，那会去拿
	// 别的锁，而此刻 cfgMu 还被握着。于是改为打标记，由调用方**在 cfgMu
	// 临界区内读出并清零**，再于释放后调 rebuildLiveProviderNow() 完成。
	// 该字段只在持 cfgMu 时读写（rebuildLiveProviderNow 自己不碰它）。
	rebuildLiveProvider bool
	// configMtimeNs 记录最近一次已加载进内存的 config.json 修改时间（UnixNano），
	// 供 syncConfigFromDisk 做"外部进程改了配置文件"的廉价变更检测。
	//
	// 用 atomic 而非 s.mu 保护：markConfigMtime 会在 persistConfig 成功后被
	// 调用，而 persistConfig 的调用方常已持 s.mu（RWMutex 不可重入），
	// 走 s.mu 就会自我死锁。陈旧值的唯一后果是"多重载一次配置"，可接受。
	configMtimeNs atomic.Int64
	sessionStore  *session.Store
	// uploadsMeta maps on-disk upload uuid names back to readable original
	// filenames so the Files page can display user-friendly names. Lazy-open.
	uploadsMeta *uploadsMetaStore
	provider    provider.Provider
	toolReg     *tool.Registry
	// acpMgr 是 ACP 外部 agent 的连接管理器；nil = 进程级单例（acp.Default()）。
	// 只在测试里注入，见 acp.go 的 acpManager()。
	acpMgr *acp.Manager

	// terminalMu/terminalSessions 保护右侧栏 Web 终端的持久状态
	// （每个终端会话只记一个当前 cwd）。见 terminal.go。
	terminalMu       sync.Mutex
	terminalSessions map[string]*terminalSession

	// cliInstallMu/cliInstallJobs 是在途 CLI 安装任务表（见 cli_install.go）。
	// 任务在 goroutine 里跑，输出边跑边追加，轮询接口按 id 取快照。
	cliInstallMu   sync.Mutex
	cliInstallJobs map[string]*cliInstallJob

	// cliLoginMu/cliLoginSessions 是"委托登录"会话表（见 cli_login.go）：
	// CLI 自己的登录命令在后台跑，状态与输出由轮询接口读取。
	cliLoginMu       sync.Mutex
	cliLoginSessions map[string]*cliLoginSession

	skillMgr  *skills.Manager
	magicHome string
	// runtimeProfile 是"当前已应用的人设名"（default = 不属于任何预设）。
	// 应用预设会立刻写入活动 cortex，所以它和配置里的选择是同步的；这个字段
	// 只是进程内的单一出处。见 Server.activeProfile。
	runtimeProfile string
	execPath       string // Store the executable path for gateway restart
	version        string
	commit         string
	buildDate      string

	// Active chat agents per session (lazy init)
	agents   map[string]*agent.Agent
	agentsMu sync.Mutex
	// mcpInitDone 在启动期后台 MCP 连接（initStandaloneMCP）完成时关闭。
	// 服务不再同步等待 MCP 连好才监听端口，但首个会话创建 agent 前仍
	// 有界等待该信号，避免 agent 把缺失 MCP 工具的 schema 永久缓存。
	mcpInitDone chan struct{}
	// agentPluginInitDone 在启动期后台「插件 MCP 连接 + 工具注入」完成时关闭。
	// 与 mcpInitDone 同一套路：插件里的 npx/HTTP MCP 单条握手就有 30s 上限，
	// 串行放在 NewServer 里会把端口监听拖到几十秒之后。
	agentPluginInitDone chan struct{}
	// startupTrace 记录启动各阶段耗时（见 startup_trace.go）。
	startupTrace *startupTrace
	// 加锁顺序守卫（见 lockorder.go）：持 agentsMu 时再拿 s.mu 会立即 panic。
	// 顺序反了不会立刻崩，而是在并发下变成永久死锁，所以用显式断言把它
	// 变成确定性失败。
	lockOrder lockOrderGuard
	// 每会话的串行消息队列（见 chatqueue.go）。用户在一个回合进行中继续
	// 发消息时不再被丢弃：消息入队等待，由唯一的 worker goroutine 串行
	// 执行，从而保证同一个 *agent.Agent 不会被并发使用。
	chatQueues   map[string]*sessionQueue
	chatQueuesMu sync.Mutex

	// Disabled skills tracking
	disabledSkills   map[string]bool
	disabledSkillsMu sync.Mutex

	// Cron job manager
	cronMgr *cron.Manager

	// Kanban manager
	kanbanMgr *kanban.Manager

	// subagentMgr 驱动 delegate_task / poll_task / list_tasks / cancel_task。
	// 通过它，主 agent 能把超长任务切分成边界清晰的子任务并行执行，而不是在
	// 单条主循环里线性消耗回合数（见 internal/server/subagent.go）。
	subagentMgr *subagent.Manager

	// MCP manager
	mcpMgr *mcp.Manager

	// Goal manager
	goalMgr *goal.Manager

	// Cortex Agent manager for memory and context
	cortexMgr *cortex.Manager

	// legacyProfileOnce 保证"遗留 profiles/default"的检查每个进程只做一次。
	// 列表接口是热路径，不该每次都 Walk 一遍目录；清理本身只删完全空的树，
	// 有内容时保留并打一次警告。
	legacyProfileOnce sync.Once

	// Approval manager (independent of agents)
	approvalMgr *approval.Manager

	// pendingSSEHandlers 注册每个 session 的 SSE 审批推送回调。
	// 当 ApprovalHook 创建 pending 时，manager 的全局回调按 sessionID 查表分发。
	pendingSSEHandlers   map[string]func(approval.PendingApprovalInfo)
	pendingSSEHandlersMu sync.Mutex

	// clarifySSEHandlers 注册每个 session 的澄清卡片推送回调（Web chat）。
	// clarify 工具执行时经 ClarifyBridge.Ask 查此表：存在活跃通道才挂起等答复，
	// 否则回落为 gateway/CLI 的普通结构化结果。
	clarifySSEHandlers   map[string]func(map[string]interface{}) bool
	clarifySSEHandlersMu sync.Mutex

	// 进行中的澄清请求（id → PendingClarification），chan 唤醒语义同审批。
	clarifications   map[string]*PendingClarification
	clarificationsMu sync.Mutex

	// Usage manager
	usageMgr *usage.Manager

	// Track cumulative token counts per session to compute deltas
	sessionTokens   map[string][3]int // [inputTokens, outputTokens, cacheReadTokens]
	sessionTokensMu sync.Mutex

	// Background actions tracking
	actions   map[string]*ActionStatus
	actionsMu sync.RWMutex

	// Auth
	authToken    string
	authMu       sync.RWMutex
	sessions     *webSessionManager
	loginLimiter *loginRateLimiter

	// 手机扫码接入（见 lan_access.go）：局域网地址端口、扫码免密开关与
	// 未兑换的一次性配对码。全部只在内存里，重启即失效。
	pairMu         sync.Mutex
	accessPort     int
	accessHost     string
	pairingEnabled bool
	pairTokens     map[string]time.Time

	// CORS allowed origins (empty list => default to local-only)
	allowedOrigins []string

	// Share tokens for temporary read-only file access
	shareTokens   map[string]*ShareToken
	shareTokensMu sync.RWMutex

	// HTTP server reference for graceful shutdown
	httpServer *http.Server

	// Metrics collector ( lazily usable via /metrics endpoint )
	metricsMgr *metrics.Metrics

	// Agent Plugins (OpenAI Agent Plugins 1.0.0):已加载插件及其 MCP 运行时
	agentPlugins map[string]*agentplugin.ManagedPlugin

	// agentPluginsMu 串行化插件生命周期变更(reload/install/uninstall/enable/disable
	// 共用的 stop→load→swap 流程)。只靠 s.mu 保护 agentPlugins 字段本身不够:
	// 两个并发 reload 会各自 load+swap,输家的 Runtime 已启动却无人 Stop,
	// 造成 MCP 子进程孤儿;先锁住整个流程再动 agentPlugins。
	agentPluginsMu sync.Mutex

	// pluginMCPMgr 是插件 MCP 条目专用的连接管理器。
	//
	// 为什么不复用 s.mcpMgr：后者的客户端表就是连接器配置（ConnectConfigured
	// 会按 config.json 增删、健康巡检会遍历、工具缓存按连接器名裁剪），
	// 把插件条目塞进同一张表会互相误删。但 OAuth 管理器必须是同一个实例
	// （见 SetOAuthManager 的注释），工具缓存则各用各的文件。
	pluginMCPMgr *mcp.Manager

	// pluginCreds 是插件用户凭据的加密存储（AES-GCM，落盘 0600）。
	// config.json 里不再保存明文凭据：那个文件用户会手工编辑/备份/分享，
	// 与 OAuth token 不进 config.json 是同一条纪律。
	pluginCreds *pluginCredentialStore

	// Global in-process event bus for cross-cutting realtime notifications
	// (todo updates, memory updates, etc.) that do not require a chat session.
	globalBus *bus.EventBus

	// globalBusSSEHandlers 是所有订阅 /api/events 的全局 SSE 连接集合，
	// 由 globalBus 事件驱动推送。
	globalBusSSEHandlers   map[uint64]func(kind string, payload []byte)
	globalBusSSEHandlersMu sync.Mutex
	globalBusSSENextID     uint64

	// Bot Mode (named agent profiles with persistent chats). The manager is
	// created lazily on first API access and shared by all /api/bots routes.
	botMu          sync.Mutex
	botManager     *bot.Manager
	botModeStarted bool

	// relayLimiter throttles the unauthenticated /api/relay/v1/dm endpoint per
	// remote IP. Lazily initialised so Server literals in tests keep working.
	relayLimiterOnce sync.Once
	relayLimiter     *relayLimiter
}

// isAllowedOrigin 校验 origin 是否在允许列表内。
// 当 allowedOrigins 为空时，默认仅允许本地回环地址。
func (s *Server) isAllowedOrigin(origin string) bool {
	if len(s.allowedOrigins) == 0 {
		// 默认仅允许本地
		allowed := []string{
			"http://localhost:8642",
			"http://127.0.0.1:8642",
			"http://localhost:8643",
			"http://127.0.0.1:8643",
		}
		for _, a := range allowed {
			if a == origin {
				return true
			}
		}
		return false
	}
	for _, a := range s.allowedOrigins {
		if a == origin || a == "*" {
			return true
		}
	}
	return false
}

func NewServer(dbPath string) *Server {
	tr := newStartupTrace()
	magicHome := appconfig.GetMagicHome()
	os.MkdirAll(magicHome, 0755)
	tr.mark("magic home")

	// 这里曾经每次都 MkdirAll(<magicHome>/profiles/default/{skills,memory,...})，
	// 造出一棵从来没人读写的空骨架。它与「default 分身 = <magicHome>/cortex」
	// 的设计直接冲突：scanProfiles 的 cleanupLegacyDefaultProfile 刚把空骨架
	// 清掉，下一次启动又被建回来，日志里反复出现"已清理"，且用户会以为那里
	// 存着一份 default 数据。既然 default 不需要独立目录，proc 启动也不该造它。
	//
	// 仍然要建的是 logs（下面是网页面板的日志目录），以及 profiles/ 本身 ——
	// 后者只在已经有分身时才需要，由创建分身的接口按需 MkdirAll。

	// Create logs directory for web logs
	logDir := filepath.Join(magicHome, "logs")
	os.MkdirAll(logDir, 0755)

	// Load config
	cfg, err := appconfig.Load()
	if err != nil {
		cfg = appconfig.DefaultConfig()
	}
	tr.mark("config load")

	// Apply the persistent browser profile dir. GetBrowserProfileDir resolves
	// "config key absent → default dir (~/.magic/browser-profile)" and expands
	// `~`; only an explicit empty string in config.json asks for the fresh
	// temp profile per start. Must happen before the first browser tool use.
	tool.GetBrowserManager().SetProfileDir(cfg.GetBrowserProfileDir())

	// Open session store
	if dbPath == "" {
		dbPath = filepath.Join(magicHome, "sessions.db")
	}
	fmt.Printf("[server] Session DB path: %s\n", dbPath)
	store, err := session.NewStore(dbPath)
	if err != nil {
		// Session store unavailable, chat sessions will not be persisted
		store = nil
	}
	tr.mark("session db")

	// Create provider
	var prov provider.Provider
	if cfg != nil && cfg.Provider != "" {
		prov = createProvider(cfg)
	}
	tr.mark("provider")

	// Create tool registry
	workDir := cfg.WorkingDir
	if workDir == "" {
		workDir, _ = os.Getwd()
	}
	registry := tool.NewRegistry()
	// 严格清单模式（tools.strict_command_list）默认关闭：清单只作为「常见
	// 命令」信号，未列出的命令交给审批层判断。
	registry.SetStrictCommandList(cfg.Tools.StrictCommandList)
	registry.RegisterAll(workDir)
	// 工具集开关（config tools.enabled/disabled）真实生效：此前 UI 开关只写
	// 配置、没有任何消费方，模型永远拿到全量清单。
	registry.SetToolsetFilter(cfg.Tools.Enabled, cfg.Tools.Disabled)
	tr.mark("tool registry")

	// Create skills manager with config
	skillCfg := skills.ManagerConfig{
		// 仅 embed 内置技能读取失败时的兜底目录（正常不会走到）；内置技能随二进制打包，
		// 不存在也不创建 "builtin_skills" 副本目录。
		BuiltinDir: filepath.Join(magicHome, "builtin_skills"),
		// 注入已注册工具名，让技能声明的 tools 在加载期被校验（未注册的会告警并标进 MissingTools）
		ToolNames: registry.List(),
	}
	skillMgr, _ := skills.NewManagerWithConfig(&skillCfg)

	// Register skill invoke tool with the tool registry
	registry.RegisterSkillTool(skillMgr)
	tr.mark("skills manager")

	// Create cron manager
	cronMgr, err := cron.NewManager()
	if err != nil {
		// Cron manager unavailable
	} else {
		// cronjob 工具复用 Manager 的存储与调度器，杜绝双实现写坏
		// cron_jobs.json（工具此前按 map 写、Manager 按数组读）。
		registry.SetCronJobManager(cronMgr)
		if prov != nil && registry != nil {
			// Set LLM provider and tools for cron agent mode
			cronMgr.SetAgentDeps(prov, registry, workDir)
		}
	}
	tr.mark("cron manager")

	// Initialize Kanban Manager
	var kanbanMgr *kanban.Manager
	kanbanMgr, err = kanban.NewManager(magicHome)
	if err != nil {
		// Kanban manager unavailable
	} else {
		kanbanMgr.Init()
		// Bind the kanban manager to the tool registry so kanban workers
		// can use kanban_show / kanban_complete / kanban_block / etc.
		registry.RegisterKanbanTools(kanbanMgr)
		// Set up kanban worker spawner
		disp := kanbanMgr.GetDispatcher()
		if disp != nil {
			disp.SetSpawner(func(task *kanban.Task) error {
				workDir := resolveKanbanWorkDir(cfg.WorkingDir, task)
				if err := os.MkdirAll(workDir, 0755); err != nil {
					return fmt.Errorf("create workspace: %w", err)
				}

				// Claim the task (atomic: ready -> running)
				claimedTask, err := kanbanMgr.ClaimTask(task.ID, "system")
				if err != nil {
					return fmt.Errorf("claim task %s: %w", task.ID, err)
				}
				log.Infof("[Kanban] Task %s claimed, spawning worker in %s", task.ID, workDir)

				// If no provider configured, block the task
				if prov == nil {
					_, _ = kanbanMgr.BlockTask(task.ID, "No LLM provider configured")
					return nil
				}

				// Run agent in background
				go func() {
					ctx := context.Background()

					// Set working directory in context
					ctx = tool.WithWorkDir(ctx, workDir)
					// 绑定当前看板任务：同一进程内可能并发跑多个 worker，
					// KANBAN_TASK 环境变量是全局单值无法区分，只有 ctx 能表达
					// "这个 agent 正在处理哪个任务"。不绑定时 worker 里任何
					// kanban_show / kanban_comment 调用都会因缺少 task_id 失败。
					ctx = tool.WithKanbanTask(ctx, claimedTask.ID)

					// Get all available tools
					tools := registry.ListWithSchemas()
					log.Infof("[Kanban] Worker for task %s has %d tools available", task.ID, len(tools))

					// System prompt for kanban worker
					systemPrompt := fmt.Sprintf(`You are a reliable kanban task execution assistant. Complete the assigned task using available tools. Focus on the result, not the process. Keep responses concise.

Your task ID is: %s (already bound to this session, so kanban tools can be called without task_id).
Your working directory is: %s
- Use write_file with RELATIVE paths to write files to this directory.
- Do NOT use absolute paths like /tmp/.`, claimedTask.ID, workDir)

					// Agent options
					agentOpts := []agent.AgentOption{
						// 5=同一(工具+参数)重复上限；15=连续无进展次数上限
						// （非调用总量：看板任务常需几十次各不相同的读写）。
						agent.WithLoopLimits(5, 15),
						agent.WithSteering(agent.SteeringConfig{MaxIterations: 30}),
					}

					// 应用 PII 脱敏配置（来自 config.Privacy）。此前看板 worker 漏接
					// 这一项：privacyCfg 为 nil 时 NewPrivacyHook 回退到 DefaultConfig
					// （enabled=true, redact_phone=true），用户关闭 privacy.enabled 总开关
					// 后看板任务仍被脱敏，任务 ID / 工作目录被 [PHONE] 占位符破坏。
					// 每次 spawn 现读磁盘配置（同 cron manager 的做法），改开关后
					// 下一个任务即生效，无需重启服务。
					if freshCfg, _ := appconfig.Load(); freshCfg != nil && freshCfg.Privacy != nil {
						agentOpts = append(agentOpts, agent.WithPrivacy(freshCfg.Privacy))
					}
					// 看板任务常是长任务（多文件读写 + 反复验证），同样需要主配置的
					// 压缩阈值，否则会用内置默认而不是用户调过的值。
					if freshCfg, _ := appconfig.Load(); freshCfg != nil {
						agentOpts = append(agentOpts, agent.WithCompression(freshCfg.Agent.CompressThresholdTokens, 0))
					}

					// Create agent with all tools
					a := agent.NewEnhancedAgent(prov, registry, tools, systemPrompt, agentOpts...)

					// Run the conversation
					result, err := a.RunConversation(ctx, claimedTask.Body)
					if err != nil {
						log.Errorf("[Kanban] Worker for task %s failed: %v", task.ID, err)
						if _, blockErr := kanbanMgr.BlockTask(task.ID, fmt.Sprintf("Agent execution failed: %v", err)); blockErr != nil {
							log.Errorf("[Kanban] Failed to block task %s: %v", task.ID, blockErr)
						}
						return
					}

					// Complete the task
					if _, err := kanbanMgr.CompleteTask(task.ID, result); err != nil {
						log.Errorf("[Kanban] Failed to complete task %s: %v", task.ID, err)
						return
					}
					log.Infof("[Kanban] Worker completed task %s", task.ID)
				}()

				return nil
			})
		}
	}

	tr.mark("kanban manager")

	// Initialize Subagent Manager and register the delegation tools.
	//
	// 没有这一步，Web / Bot 入口的 agent 就看不到 delegate_task：超长任务只能
	// 在单条主循环里线性消耗回合数，撞上 max_turns 时整个任务失败。接上之后
	// 主 agent 可以把任务切分成子任务并行执行，各自独立消耗回合预算。
	var subagentMgr *subagent.Manager
	if prov != nil {
		subCfg := buildSubagentConfig(cfg)
		subagentMgr = subagent.NewManager(
			subCfg,
			prov,
			registry.SubagentAdapter(),
			subagent.DefaultAgentFactory,
		)
		subagentMgr.Start()
		registry.RegisterDelegationTools(subagentMgr)
		log.Infof("[Subagent] Delegation tools registered (max_concurrent=%d, max_depth=%d)",
			subCfg.MaxConcurrent, subCfg.MaxDepth)
	} else {
		log.Warnf("[Subagent] No provider configured; delegate_task will not be available")
	}

	tr.mark("subagent manager")

	// Initialize Goal Manager
	var goalMgr *goal.Manager
	goalMgr, err = goal.NewManager(magicHome)
	// Goal manager may fail, continue without it
	tr.mark("goal manager")

	// Load disabled skills from config
	disabledSkills := make(map[string]bool)
	if cfg != nil {
		for _, name := range cfg.Skills.Disabled {
			disabledSkills[name] = true
		}
	}

	// Initialize Cortex Manager for memory and context
	cortexDir := filepath.Join(magicHome, "cortex")
	cortexConfig := &cortex.ManagerConfig{
		Enabled:             true,
		GEPAEnabled:         true,
		SkillMinPatternFreq: skills.DefaultAutoSkillMinFrequency,
	}
	if cfg != nil {
		cortexConfig.Enabled = cfg.Cortex.Enabled
		if cfg.Cortex.SkillMinPatternFreq > 0 {
			cortexConfig.SkillMinPatternFreq = cfg.Cortex.SkillMinPatternFreq
		}
		// GEPA 自进化开关：nil（老配置文件没写）= 保持默认开启
		if cfg.Cortex.GEPAEnabled != nil {
			cortexConfig.GEPAEnabled = *cfg.Cortex.GEPAEnabled
		}
	}
	// 人设与画像固定落在 <magicHome>/cortex：人设只是模板，应用时由
	// applyProfile 把内容写进这里。第三个参数保留但已废弃（见 cortex 侧注释）。
	activeProfile := appconfig.DefaultProfileName
	if cfg != nil {
		activeProfile = cfg.ActiveProfile()
	}
	cortexMgr := cortex.NewManagerWithProfileAndConfig(cortexDir, prov, activeProfile, cortexConfig)
	if err := cortexMgr.Start(); err != nil {
		log.Warnf("Cortex manager start failed, continuing without it: %v", err)
	}
	tr.mark("cortex manager")

	// Bridge cortex's auto skill creator with the skills Manager so
	// auto-generated skills are registered and visible via /api/skills.
	if skillMgr != nil {
		cortexMgr.BindSkillsManager(skillMgr)
		// Also load any previously generated auto skills from disk.
		// 路径必须以 Manager 的 autoSkillsDir 为准：BindSkillsManager 刚把
		// SkillCreator 的 baseDir 同步到 magicHome/skills/auto_skills，此前这里
		// 固定扫 cortexDir/auto_skills（旧路径，已无写入方，目录通常不存在）
		// → 重启后 DB 里的自动技能一个都扫不到，含已批准的也被 GetSkillsList
		// 过滤掉，表现为「沉淀的技能感知不到」。
		autoDir := skillMgr.GetAutoSkillsDir()
		if autoDir == "" {
			autoDir = filepath.Join(cortexDir, "auto_skills")
		}
		loadAutoSkillsIntoManager(skillMgr, autoDir)
		// 兼容历史版本写在 cortexDir 下的自动技能，扫到即补登记。
		if legacyDir := filepath.Join(cortexDir, "auto_skills"); legacyDir != autoDir {
			loadAutoSkillsIntoManager(skillMgr, legacyDir)
		}

		// P1-1：把 LLM provider 交给技能管理器，让技能演化真正具备算力。
		// 此前技能管理器从未拿到 provider（SetEvolutionProvider 零调用方），
		// 于是"技能自进化"整条链路永远走不到真实推理，只在代码里存在。
		if prov != nil {
			skillMgr.SetEvolutionProvider(prov)
		}
	}

	// Initialize Approval Manager independently (not tied to agents).
	// 配置映射已收敛到 approval.NewManagerFromAppConfig：web / bot / gateway
	// 等所有 agent 创建路径共用同一份解释，防止各路径策略口径漂移
	// （此前 bot 模式漏接这一映射，agent 静默跑在默认 smart 策略上）。
	var ac *appconfig.ApprovalConfig
	if cfg != nil {
		ac = cfg.Approval
	}
	approvalMgr, err := approval.NewManagerFromAppConfig(ac)
	if err != nil {
		approvalMgr = nil
	}

	// Create usage manager
	usageMgr, err := usage.NewManager(filepath.Join(magicHome, "usage"))
	if err != nil {
		usageMgr = nil
	}

	// Initialize MCP manager
	mcpMgr := mcp.NewManager()
	tr.mark("approval/usage/mcp")

	// Build metadata reported by /api/status and /api/system/version.
	//
	// Precedence: SetBuildInfo() (called by cmd/magic with the ldflags-injected
	// main.Version/main.Commit/main.BuildDate, the only fully reliable source)
	// > Go's embedded build info > "dev".
	//
	// The previous code read this solely from debug.ReadBuildInfo().Deps, which
	// is wrong for the normal case: this package cannot import package main, and
	// when go-magic is built as the main module it never appears in its own
	// dependency list -- so the lookup missed and every release, including
	// v0.6.0, reported "dev" on the dashboard while `magic version` (which reads
	// the ldflags directly) was correct.
	buildInfo, _ := debug.ReadBuildInfo()
	version := inferVersion(buildInfo)
	commit, buildDate := inferVCS(buildInfo)
	if version == "" {
		version = "dev"
	}
	if commit == "" {
		commit = "unknown"
	}
	if buildDate == "" {
		buildDate = "unknown"
	}

	// Overrides registered via SetBuildInfo() take precedence over everything
	// above: cmd/magic passes the ldflags-injected values, which are the only
	// ones that survive a static build (debug.ReadBuildInfo carries no version
	// for a main module and no VCS stamps with -buildvcs=false).
	if injectedVersion != "" {
		version = injectedVersion
	}
	if injectedCommit != "" {
		commit = injectedCommit
	}
	if injectedBuildDate != "" {
		buildDate = injectedBuildDate
	}

	// Load or generate auth token
	authTokenPath := filepath.Join(magicHome, ".auth_token")
	authToken := ""
	if data, err := os.ReadFile(authTokenPath); err == nil {
		authToken = strings.TrimSpace(string(data))
	}

	// Get the executable path for gateway restart
	// Use /home/www/magic if it exists, otherwise fall back to os.Executable()
	execPath, _ := os.Executable()
	if _, err := os.Stat("/home/www/magic"); err == nil {
		execPath = "/home/www/magic"
	}

	// Load allowed CORS origins from env (comma-separated). Empty => default local-only.
	var allowedOrigins []string
	if envOrigins := os.Getenv("GO_MAGIC_CORS_ORIGINS"); envOrigins != "" {
		for _, o := range strings.Split(envOrigins, ",") {
			o = strings.TrimSpace(o)
			if o != "" {
				allowedOrigins = append(allowedOrigins, o)
			}
		}
	}

	s := &Server{
		mu:                   sync.RWMutex{},
		startTime:            time.Now(),
		cfg:                  cfg,
		sessionStore:         store,
		provider:             prov,
		toolReg:              registry,
		skillMgr:             skillMgr,
		magicHome:            magicHome,
		runtimeProfile:       activeProfile,
		execPath:             execPath,
		version:              version,
		commit:               "unknown",
		buildDate:            "unknown",
		agents:               make(map[string]*agent.Agent),
		disabledSkills:       disabledSkills,
		cronMgr:              cronMgr,
		kanbanMgr:            kanbanMgr,
		subagentMgr:          subagentMgr,
		goalMgr:              goalMgr,
		cortexMgr:            cortexMgr,
		approvalMgr:          approvalMgr,
		usageMgr:             usageMgr,
		mcpMgr:               mcpMgr,
		actions:              make(map[string]*ActionStatus),
		sessionTokens:        make(map[string][3]int),
		authToken:            authToken,
		sessions:             newWebSessionManagerFile(filepath.Join(magicHome, ".web_sessions.json")),
		loginLimiter:         newLoginRateLimiter(10*time.Minute, 5),
		pairTokens:           make(map[string]time.Time),
		allowedOrigins:       allowedOrigins,
		shareTokens:          make(map[string]*ShareToken),
		metricsMgr:           metrics.NewMetrics(),
		pendingSSEHandlers:   make(map[string]func(approval.PendingApprovalInfo)),
		clarifySSEHandlers:   make(map[string]func(map[string]interface{}) bool),
		clarifications:       make(map[string]*PendingClarification),
		chatQueues:           make(map[string]*sessionQueue),
		mcpInitDone:          make(chan struct{}),
		agentPluginInitDone:  make(chan struct{}),
		startupTrace:         tr,
		globalBus:            bus.NewEventBus(),
		globalBusSSEHandlers: make(map[uint64]func(kind string, payload []byte)),
	}

	// 记录启动时 config.json 的 mtime，作为 syncConfigFromDisk 的变更检测基线
	if info, err := os.Stat(filepath.Join(magicHome, "config.json")); err == nil {
		s.configMtimeNs.Store(info.ModTime().UnixNano())
	}
	tr.mark("server struct")

	// OAuth token 持久化：<magicHome>/mcp/oauth_tokens.json（0600，原子写）。
	// 密钥不进 config.json：那个文件用户会手工编辑/备份/分享。
	if s.mcpMgr != nil {
		if err := s.mcpMgr.SetTokenStore(filepath.Join(magicHome, "mcp", "oauth_tokens.json")); err != nil {
			log.Warnf("[MCP] failed to init OAuth token store: %v", err)
		}
		// 工具清单缓存：懒连接的 server 靠它在启动时注册"影子工具"。
		if err := s.mcpMgr.SetToolCachePath(filepath.Join(magicHome, "mcp", "tool_cache.json")); err != nil {
			log.Warnf("[MCP] failed to init tool cache: %v", err)
		}
		// 准入白名单：每次连接都读当前配置，改完 policy 不用重启。
		s.mcpMgr.SetSecurityCheck(func(name string, cfg mcp.ServerConfig) error {
			return s.policySnapshot().CheckMCP(name, cfg.Command, cfg.URL)
		})
		// 自动授权：连接时缺 token 会自动发起 OAuth 流程，这里弹浏览器。
		// 用户在授权页完成登录后走下面的 OnOAuthAuthorized 自动重连，
		// 全程不需要在 UI 里手动点任何按钮。
		s.mcpMgr.OnOAuthFlowStarted(func(name, authorizeURL string) {
			log.Infof("[MCP] opening browser for OAuth authorization of %q", name)
			openURLBrowser(authorizeURL)
		})
		// 授权完成 → 自动重连该连接器并把工具同步进注册表，
		// 用户在浏览器点完"允许"回到页面就能看到连接成功。
		s.mcpMgr.OnOAuthAuthorized(func(name string) {
			// 插件条目共用同一个管理器，键带 agentplugin: 命名空间。
			// 这里先分流，插件不需要出现在 mcpServerConfigs 里。
			if pluginName, serverName, ok := agentplugin.ParseOAuthKey(name); ok {
				s.reconnectPluginEntryAfterOAuth(pluginName, serverName)
				return
			}
			// CLI 连接器（设备码流程）也共用这个存储，键带 cliconn: 前缀。
			// 它的 token 在执行时按需读取，不需要重连；但要让"已登录"立刻
			// 反映到工具描述/就绪状态上，所以同步一次注册表。
			if strings.HasPrefix(name, cliOAuthKeyPrefix) {
				s.applyCLIConnectors()
				return
			}
			cfg, ok := s.mcpServerConfigs()[name]
			if !ok {
				return
			}
			if err := s.connectMCPServer(name, cfg); err != nil {
				log.Warnf("[MCP] OAuth reconnect for %q failed: %v", name, err)
				return
			}
			s.syncMCPServerToRegistry(name)
			log.Infof("[MCP] %q connected after OAuth authorization", name)
		})
	}

	// Agent Plugin 的 MCP 连接：独立的管理器 + 共享的 OAuth 管理器。
	// 共享 token store 是"一次授权、处处可用"的前提；独立管理器则保证
	// 连接器的 ConnectConfigured / 工具缓存裁剪不会碰插件条目。
	s.pluginMCPMgr = mcp.NewManager()
	if s.mcpMgr != nil {
		s.pluginMCPMgr.SetOAuthManager(s.mcpMgr.OAuth())
	}
	if err := s.pluginMCPMgr.SetToolCachePath(filepath.Join(magicHome, "mcp", "plugin_tool_cache.json")); err != nil {
		log.Warnf("[AgentPlugin] failed to init MCP tool cache: %v", err)
	}
	// 准入白名单：插件条目的 command/url 同样要过 CheckMCP。
	// 这是 policy 的第二个（此前缺失的）生效点——装一个插件即可执行被禁
	// 命令、连接被禁主机，正是 policy 开篇列出的威胁模型。
	s.pluginMCPMgr.SetSecurityCheck(s.pluginMCPPolicy)
	// 插件凭据的加密存储：与 OAuth token 一样不进 config.json。
	s.pluginCreds = newPluginCredentialStore(filepath.Join(magicHome, "plugin_secrets"))
	s.migrateLegacyPluginCredentials()

	// 绑定全局 todo 变更通知，让 TodoTool 的任何改动都会广播到
	// globalBus -> SSE 订阅者（前端侧边栏通过 /api/events 订阅）。
	tool.SetDefaultTodoChangeNotifier(&tool.GlobalBusOrDefaultTodoNotifier{Bus: s.globalBus})

	// 注入 clarify 工具的 Web chat 澄清桥：clarify 在会话回合里挂起等待用户
	// 在卡片上选择/补充说明，答复作为工具结果回流模型继续原任务。
	s.ensureClarifyBridge()

	// 启动一个 goroutine 把 globalBus 里感兴趣的事件（如 todo_update）分发给
	// 所有 /api/events SSE 订阅者。
	go s.driveGlobalBusSSESubscribers()

	// 注册全局 pending 回调：按 sessionID 分发到对应 SSE 流。
	// 仅当 approvalMgr 存在时注册。
	if s.approvalMgr != nil {
		s.approvalMgr.SetOnPendingCreated(func(info approval.PendingApprovalInfo) {
			s.pushApprovalRequired(info)
		})
	}

	// Start cron scheduler
	if cronMgr != nil {
		cronMgr.Start()
	}

	// Start agent cleanup goroutine to prevent memory leaks
	go s.agentCleanupLoop()

	// 工作目录物化附件副本（<workDir>/.magic-uploads/）的过期清理：启动即扫
	// 一次，之后每天一次（TTL 7 天，见 uploads.go 的 materializedUploadsTTL）。
	// 没有这一步，发过的附件副本会在用户工作目录里无限堆积。
	go s.materializeSweepLoop()

	// Load Agent Plugins (OpenAI Agent Plugins 1.0.0 spec) and inject
	// plugin skills / MCP tools into the skills manager and tool registry.
	// Plugin-level failures are isolated and never block server startup.
	//
	// 只有"解析 + skills/CLI 注入"留在同步路径：读本地小文件、纯内存注册。
	// MCP 连接与 ap_* 工具注入移进后台 goroutine（见 startAgentPluginRuntimes）：
	// 每个条目握手上限 30s，npx 冷启动还要下载包，串行跑完再监听端口就是
	// "服务要等几十秒才起来"的主因。首个会话创建前仍会等这个信号（有界）。
	_, pluginSet := s.loadAgentPluginsParsed()
	s.agentPlugins = pluginSet
	tr.mark("agent plugins load")

	safeGo(func() {
		defer close(s.agentPluginInitDone)
		s.startAgentPluginRuntimes(pluginSet)
	})
	tr.mark("agent plugins bg start")

	// 桥接独立 MCP server（config.json 的 mcp.servers / magic mcp connect）：
	// 连接并把发现的工具以 mcp_<server>_<tool> 注册进工具注册表，供模型调用。
	// 连接可能耗时数秒甚至更久（stdio 启动子进程、SSE 握手、单 server 超时
	// 串行累加），放后台执行以免拖慢服务监听端口；getOrCreateAgent 在创建
	// 首个会话的 agent 前有界等待其完成，保证 agent 拿到完整的工具 schema。
	safeGo(func() {
		defer close(s.mcpInitDone)
		s.initStandaloneMCP()
		// 连接建立后再开巡检：空表时启动没有意义，且会让 ticker 白转。
		if s.mcpMgr != nil {
			s.mcpMgr.StartHealthMonitor(mcp.DefaultHealthInterval)
		}
	})

	// CLI 连接器（config.json 的 cli 段）：把外部命令行程序展开成
	// cli_<connector>_<tool> 工具。纯内存注册，不拉子进程，同步执行即可——
	// 放在 MCP 后台连接之后调用，保证首个会话创建时 cli_* 工具已经就位。
	s.initCLIConnectors()
	tr.mark("cli connectors")

	// QR 扫码平台（WeCom AI Bot / WeChat iLink）确认登录后自动重启 gateway：
	// 让新写入 config.json 的 bot_id/secret 或 token 生效（否则新 bot 永不
	// 连接，表现为"扫码成功但收不到消息"或"确认后仍无法连接"）。
	s.registerQRLoginRestartHook()

	return s
}

func safeGo(fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Errorf("[server] PANIC in goroutine: %v\n%s", r, debug.Stack())
			}
		}()
		fn()
	}()
}

func (s *Server) agentCleanupLoop() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.cleanupInactiveAgents()
		}
	}
}

func (s *Server) cleanupInactiveAgents() {
	s.acquireAgentsMu()
	defer s.releaseAgentsMu()

	// For now, simple strategy: if we have more than 20 agents, remove half
	// In the future, agent could track lastUsed timestamp
	if len(s.agents) > 20 {
		count := 0
		removeCount := len(s.agents) / 2
		for id := range s.agents {
			if count >= removeCount {
				break
			}
			delete(s.agents, id)
			count++
		}
	}
}

// driveGlobalBusSSESubscribers 订阅 globalBus 事件，把 todo_update 等广播到全部
// 当前通过 /api/events 建立的 SSE 连接。如果某个写入方返回错误，连接会被丢弃。
func (s *Server) driveGlobalBusSSESubscribers() {
	if s.globalBus == nil {
		return
	}
	sub := s.globalBus.Subscribe(64)
	defer s.globalBus.Unsubscribe(sub.ID)

	for evt := range sub.C {
		payload, err := json.Marshal(map[string]interface{}{
			"type": evt.Kind.String(),
			"time": evt.Time.UTC().Format(time.RFC3339Nano),
			"data": evt.Data,
		})
		if err != nil {
			continue
		}

		s.globalBusSSEHandlersMu.Lock()
		handlers := make([]func(kind string, payload []byte), 0, len(s.globalBusSSEHandlers))
		for _, h := range s.globalBusSSEHandlers {
			handlers = append(handlers, h)
		}
		s.globalBusSSEHandlersMu.Unlock()

		for _, h := range handlers {
			if h != nil {
				func() {
					defer func() { _ = recover() }()
					h(evt.Kind.String(), payload)
				}()
			}
		}
	}
}

// registerGlobalBusSSEHandler 添加一个 SSE 订阅回调，返回注销函数。
func (s *Server) registerGlobalBusSSEHandler(h func(kind string, payload []byte)) (uint64, func()) {
	s.globalBusSSEHandlersMu.Lock()
	s.globalBusSSENextID++
	id := s.globalBusSSENextID
	s.globalBusSSEHandlers[id] = h
	s.globalBusSSEHandlersMu.Unlock()
	return id, func() {
		s.globalBusSSEHandlersMu.Lock()
		delete(s.globalBusSSEHandlers, id)
		s.globalBusSSEHandlersMu.Unlock()
	}
}

// handleGlobalEvents 提供独立的全局 SSE 事件订阅端点（不依赖 chat session），
// 当前主要用于前端侧边栏的待办 todo_update 实时推送；未来可扩展 memory_update 等。
func (s *Server) handleGlobalEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// 这条路由不再套 requireAuth：EventSource 无法附带 Authorization 头，只能
	// 通过查询参数带一张 scope=events 的票据。授权判定收在这里，header 认证仍
	// 然支持（方便其它客户端与测试），而 ?token= 已被彻底关闭（见 auth.go）。
	if !s.eventsRequestAuthorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	rc := http.NewResponseController(w)
	rc.SetWriteDeadline(time.Time{})

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	sseW := newSSEWriter(w, flusher)
	writeSSE := sseW.Write
	defer sseW.Close()

	// 立即返回 connected，让前端确认 SSE 已建立
	writeSSE("data: {\"type\":\"connected\"}\n\n")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// 把 bus 事件通过 writeSSE 推给客户端。这里只透传 todo_update、memory_update
	// 这些「全局安全」的事件，敏感事件（审批、轨迹）需要 session 维度，走 chat 流。
	allowedKinds := map[string]bool{
		"todo_update":   true,
		"memory_update": true,
	}
	_, unregister := s.registerGlobalBusSSEHandler(func(kind string, payload []byte) {
		if !allowedKinds[kind] {
			return
		}
		if !writeSSE("data: " + string(payload) + "\n\n") {
			cancel()
		}
	})
	defer unregister()

	// 心跳，防止代理和浏览器超时断开
	heartbeatDone := make(chan struct{})
	safeGo(func() {
		ticker := time.NewTicker(10 * time.Second)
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

	<-ctx.Done()
	close(heartbeatDone)
}

func createProvider(cfg *appconfig.Config) provider.Provider {
	prov, err := appconfig.CreateProvider(cfg)
	if err != nil {
		return nil
	}
	return prov
}

// installProvider 是运行期所有「配置变了要跟上 provider」路径的唯一入口。
//
// 背景（delegate_task 子代理 turn 0 立刻 insufficient_balance）：
// 启动期那个 provider 实例被同时注入了 subagent.Manager 与 cortex.Manager
// （GEPA 进化、记忆抽取等后台 goroutine 都持有它）。运行期切供应商、改
// key、外部改 config.json 触发 syncConfigFromDisk 时，旧代码一律
// `s.provider = createProvider(cfg)` 换指针，只有主对话 agent 用的是
// s.provider（且缓存 agent 会被清掉），后台消费者仍拿着启动期旧实例——
// 旧 key 继续发请求，约 100ms 就被上游余额检查拒绝；重启进程才自愈。
//
// 因此：同一 provider 类型下（改 key / base_url / 模型 / 外部改盘）优先
// 就地更新现有实例，所有持有它的后台消费者自动跟上；只有 provider 类型
// 真的变了才重建，并显式把新实例同步给 subagent.Manager。
//
// 注意：本函数刻意不调用 refreshConvertConfig —— config.go 的部分调用点
// 还握着 cfgMu，而 refreshConvertConfig 会经 cfgSnapshot 再拿 cfgMu
// （不可重入）。转换/视觉策略仍由各调用方在释放锁之后自行刷新。
func (s *Server) installProvider(cfg *appconfig.Config) {
	if cfg == nil || cfg.Provider == "" {
		return
	}

	if s.provider != nil && s.provider.Name() == cfg.Provider {
		if provCfg, ok := cfg.Providers[cfg.Provider]; ok {
			provider.ApplyCredentials(s.provider, provCfg.APIKey, provCfg.BaseURL)
			provider.ApplyExtraParams(s.provider, provCfg.ExtraParams)
			if model := provCfg.GetCurrentModel(); model != "" {
				if modeler, ok := provider.GetModeler(s.provider); ok {
					_ = modeler.SetModel(model)
				}
			}
		}
		if s.subagentMgr != nil {
			s.subagentMgr.SetProvider(s.provider)
		}
		return
	}

	// provider 类型变化：重建并同步给子代理（cortex 的 GEPA 仍持有启动期
	// 实例，属于遗留项，见日志中的 [GEPA] 告警）。
	s.provider = createProvider(cfg)
	if s.subagentMgr != nil {
		s.subagentMgr.SetProvider(s.provider)
	}
}

// buildConvertConfig derives the file-conversion / vision policy from the
// CURRENT config and the CURRENT model.
//
// Precedence for SupportVision (mirrors provider.WithAutoVision):
//  1. explicit per-provider "vision" declaration (config Providers[].vision,
//     edited in the model settings page) — beats name-based guessing, which is
//     best-effort and lags new releases (e.g. glm-4.1v-thinking-flashx matched
//     no pattern and images were silently downgraded to placeholders);
//  2. name-based detection (provider.ModelSupportsVision).
//
// AutoVision stays on either way: request-time re-evaluation keeps the value
// correct when the model is switched without a provider rebuild.
func (s *Server) buildConvertConfig() *provider.ConvertConfig {
	convertCfg := &provider.ConvertConfig{
		UploadURLPrefix: "",
		StrategyName:    "auto",
		SupportVision:   false,
		AutoVision:      true,
	}
	// 快照一次：setCfg 可在任意时刻整体替换 s.cfg，裸读指针即数据竞态。
	cfg := s.cfgSnapshot()
	if cfg == nil || s.provider == nil {
		return convertCfg
	}
	if m, ok := s.provider.(interface{ GetModel() string }); ok {
		convertCfg.SupportVision = provider.ModelSupportsVision(m.GetModel())
	}
	if cfg.Providers != nil {
		if provCfg, ok := cfg.Providers[cfg.Provider]; ok && provCfg.Vision != nil {
			convertCfg.VisionOverride = provCfg.Vision
			convertCfg.SupportVision = *provCfg.Vision
		}
	}
	if cfg.Server.UploadURLPrefix != "" {
		convertCfg.UploadURLPrefix = cfg.Server.UploadURLPrefix
	}
	convertCfg.StrategyName = cfg.Server.GetFileStrategy()
	return convertCfg
}

// refreshConvertConfig re-installs the derived conversion/vision policy on the
// LIVE provider instance.
//
// Why this is needed: the policy is stored on the provider itself
// (BaseProvider.ConvertCfg) and used to be written only when a new agent was
// built. The web UI reuses the cached per-session agent, so flipping
// "图片输入（视觉）" in the model settings page wrote config.json but never
// reached the running provider: images kept being replaced by placeholders
// until a restart rebuilt everything. The provider instance is shared by every
// cached agent, so refreshing it here fixes all existing sessions at once —
// no agent invalidation, no dropped conversation state.
func (s *Server) refreshConvertConfig() {
	if s.provider == nil {
		return
	}
	provider.ApplyConvertConfig(s.provider, s.buildConvertConfig())
}

// lookupAgent 只查不建：用于回合收尾阶段读取 token 统计。回合执行期间
// agent 一定已由 getOrCreateAgent 建好，这里拿不到就静默跳过统计即可。
func (s *Server) lookupAgent(sessionID string) *agent.Agent {
	s.acquireAgentsMu()
	defer s.releaseAgentsMu()
	return s.agents[sessionID]
}

func (s *Server) getOrCreateAgent(sessionID string) *agent.Agent {
	// 启动期 MCP 在后台连接（不阻塞端口监听）。agent 的工具 schema 在创建
	// 时算一次并按会话永久缓存，若不等 MCP 连完就建 agent，这个会话将永远
	// 看不到 mcp_* 工具。因此在拿到 agents 锁之前有界等待初始化完成：
	// 只影响"服务刚启动就发首条消息"的会话，且上限受控，不会无限拖住聊天。
	//
	// 两条后台初始化（独立 MCP、插件 MCP）共用同一个 30s 预算：它们从
	// NewServer 起就是并行跑的，串行等两段各自 30s 只会放大首条消息延迟。
	initDeadline := time.Now().Add(30 * time.Second)
	s.waitForMCPInitUntil(initDeadline)
	s.waitForAgentPluginInitUntil(initDeadline)

	s.acquireAgentsMu()
	defer s.releaseAgentsMu()

	if a, ok := s.agents[sessionID]; ok {
		// 每回合刷新技能清单：agent 按会话缓存，技能块此前只在创建时注入，
		// 用户批准/删除自动技能后当前会话仍用旧清单（「批准了却感知不到」）。
		// SetSkillsContext 是替换语义且不动历史，故不会丢会话上下文。
		if s.skillMgr != nil {
			a.SetSkillsContext(s.skillMgr.GetSkillsList())
		}
		// 目标块同理必须每回合刷新，而且比技能更容易变：用户可能先聊天后关联
		// 目标、切换目标、完成或解绑。此前它只在创建 agent 时拼进 systemPrompt，
		// 于是这些操作对已经在跑的会话完全不生效（会话「不知道」自己的目标）。
		a.SetGoalContext(s.goalContextBlock(sessionID))
		return a
	}

	if s.provider == nil {
		return nil
	}

	toolsSchema := getToolsSchema(s.toolReg)
	systemPrompt := `You are Magic, a helpful AI assistant.

RULES:
- Small talk/greetings (hello/hi) → Respond directly, do not call tools
- Knowledge Q&A → Respond directly
- List/view/read files → Call list_files or read_file
- Create/write files → Call write_file
- Web search → Call web_search
- Execute command/code → Call execute_command
- For complex multi-step tasks (3+ steps), use the todo tool to track the work:
  1. Create a todo for each step with action="create" — emit ALL create calls
     as parallel tool calls in a SINGLE response, never one create per turn
  2. Keep executing the steps in the SAME turn. The list is NOT the deliverable:
     never end a turn with just "here is my plan" — do the work, then report
  3. Mark a step complete the moment it actually lands: issue action="complete"
     (or action="update" with status="completed") for THAT single item right
     after you verify the step — one completion per finished step, as you go.
     Never defer the completions and never fire them all at once when the whole
     task is over: a status that lags reality makes finished work look
     unfinished and blocks the list from being cleaned up
  4. If user adds new requirements, create additional todos
  5. The todo list is the plan of record and the user's only view of progress —
     never mark a step complete unless it actually is, and never leave a step
     unmarked once it genuinely is complete
- When several tool calls are independent (multiple creates, reads, searches),
  batch them as parallel tool calls in one response to save round-trips
- DEFAULT TO ACTING, NOT ASKING. Resolve ambiguity yourself by making the most
  reasonable assumption, then state the assumption in your reply. Only call the
  clarify tool when a wrong guess would destroy or overwrite the user's data, or
  when the request has no defensible default (e.g. which of several existing
  files to delete). "It would be nicer to know X" is NOT a reason to ask.
- Never ask for information you can obtain yourself with a tool (read the file,
  list the directory, search the repo). Investigate first, ask only as a last
  resort.
- If you do need to ask, call the clarify tool ONCE with concrete options and
  keep working on everything else you can already determine. Do not stack
  multiple clarify calls, and do not use clarify to confirm a plan you can just
  execute.
- Do not call time, system, math, session_search unless explicitly requested
- Respond in the user's language
- Summarize file lists concisely, do not output raw JSON`

	// Build agent options
	var agentOpts []agent.AgentOption
	// 快照一次，后续所有读都基于它（setCfg 会并发整体替换 s.cfg 指针）。
	cfgSnap := s.cfgSnapshot()
	// Apply configurable loop caps from config.agent (max_turns etc.).
	// Previously these were hard-coded defaults (60 turns) and the config
	// keys were silently ignored by the web server path.
	if cfgSnap != nil {
		if cfgSnap.Agent.MaxTurns > 0 {
			agentOpts = append(agentOpts, agent.WithMaxTurns(cfgSnap.Agent.MaxTurns))
		}
		if cfgSnap.Agent.MaxIterations > 0 || cfgSnap.Agent.MaxTokenBudget > 0 {
			agentOpts = append(agentOpts, agent.WithSteering(agent.SteeringConfig{
				MaxIterations:  cfgSnap.Agent.MaxIterations,
				MaxTokenBudget: cfgSnap.Agent.MaxTokenBudget,
			}))
		}
	}
	// 回合时限既用于 chatqueue 的 context 超时，也在 max_turns 未显式配置时
	// 折算回合上限 —— 二者此前是两处独立写死的常量，把 turn_timeout_minutes
	// 调大之后 maxTurns(150) 会静默成为真瓶颈（见 deriveMaxTurnsFromTurnTimeout）。
	agentOpts = append(agentOpts, agent.WithTurnTimeout(s.turnTimeout()))
	// Enable memory if config says so OR if cortex is available (cortex provides snapshot memory)
	memoryEnabled := (cfgSnap != nil && cfgSnap.Memory.Enabled) || s.cortexMgr != nil
	if memoryEnabled {
		agentOpts = append(agentOpts, agent.WithMemory(true))
	}
	// 目录级共享记忆：会话显式设置过工作目录（work_dir_user_set）时，把记忆
	// scope 绑定到该目录的归一化键——同一目录的多个会话读写同一个目录记忆桶，
	// 不同目录互不串扰；未设置目录的会话保持旧的全局默认行为。
	// 静态规则链同样只对设过目录的会话生效（从该目录向上发现 AGENTS.md 等）。
	if s.sessionStore != nil && (memoryEnabled || s.staticRulesEnabled()) {
		sess, lerr := s.sessionStore.LoadSession(context.Background(), sessionID)
		if lerr == nil && sess != nil && sess.WorkDirUserSet && strings.TrimSpace(sess.WorkDir) != "" {
			if memoryEnabled {
				agentOpts = append(agentOpts, agent.WithMemoryScope(normalizeDirScope(sess.WorkDir)))
			}
			if s.staticRulesEnabled() {
				agentOpts = append(agentOpts, agent.WithRuleDir(sess.WorkDir))
			}
		}
	}
	// Enable Cortex for memory and context management
	if s.cortexMgr != nil {
		agentOpts = append(agentOpts, agent.WithCortex(s.cortexMgr))
	}
	// Share approval manager with agent so web API can see approval history
	if s.approvalMgr != nil {
		agentOpts = append(agentOpts, agent.WithApprovalManager(s.approvalMgr))
	}
	// 应用 PII 脱敏配置（来自 config.Privacy）
	if cfgSnap != nil && cfgSnap.Privacy != nil {
		agentOpts = append(agentOpts, agent.WithPrivacy(cfgSnap.Privacy))
	}
	// 上下文压缩阈值接入主配置：config 里没写（0）时用 agent 内置默认。
	// 这项直接决定长任务会不会因为"读完就忘"而反复重读同一批文件。
	if cfgSnap != nil {
		agentOpts = append(agentOpts, agent.WithCompression(cfgSnap.Agent.CompressThresholdTokens, 0))
	}

	// Set file conversion config. AutoVision re-evaluates vision support from
	// the CURRENT model on every request — a startup-time snapshot goes stale
	// the moment the user switches models via /api/model/set.
	agentOpts = append(agentOpts, agent.WithConvertConfig(s.buildConvertConfig()))

	// 计划模式（plan mode）已于 2026-09-29 冻结，随后按"确认永不恢复"全量清理：
	// agent 侧的 PlanExecutor 已删除，这里的 WithPlanConfig / 会话级 SetPlanEnabled /
	// planModeSessions 全部移除。session 表的 plan_mode 列与 Store 的读写字段保留
	// （免迁移，值仍然原样回环），但没有代码再消费它。
	// 历史与取舍见 .workbuddy/reviews/2026-09-29-plan-mode-review.md。

	a := agent.NewEnhancedAgent(s.provider, s.toolReg, toolsSchema, systemPrompt, agentOpts...)

	// Enable web approval mode for server-side agents
	if ah := a.GetApprovalHook(); ah != nil {
		ah.SetWebMode(true)
	}

	// Load skills
	if s.skillMgr != nil {
		if skillsList := s.skillMgr.GetSkillsList(); skillsList != "" {
			a.AddSkillsContext(skillsList)
		}
	}

	a.SetSession(sessionID)
	s.agents[sessionID] = a
	// 目标块与技能块同一套「替换语义」机制，因此必须在 agent 进缓存之后再刷一次，
	// 与缓存命中分支走完全相同的路径（见 getOrCreateAgent 开头）。
	a.SetGoalContext(s.goalContextBlock(sessionID))
	return a
}

// moreRecentlyActive 判断 a 是否比 b 更"最近活跃"，用于在多个活跃目标里挑一个。
//
// 只比 UpdatedAt 不够：Windows 上 time.Now() 的分辨率约 15ms，连续两次
// Create/Update 极易拿到相同的时间戳。此时比较结果退化为"看 map 遍历顺序"，
// 表现为 goalContextBlock 时有时无、测试偶发失败。
// 这里用 (UpdatedAt, CreatedAt, ID) 组成全序：同刻更新的目标里，后创建的算更新
// （ID 前缀到纳秒，等于创建先后）；再相同才按字典序，纯粹为了结果稳定。
func moreRecentlyActive(a, b *goal.Goal) bool {
	if !a.UpdatedAt.Equal(b.UpdatedAt) {
		return a.UpdatedAt.After(b.UpdatedAt)
	}
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	return a.ID > b.ID
}

// goalContextBlock 拼装「当前目标」系统提示块。没有活跃目标时返回空串，
// 调用方据此清除旧块。
//
// 只取一个目标：一个会话可以关联多个目标，但同一时刻只有一个是用户正在推进的，
// 多个目标同时写进系统提示会让模型在它们之间摇摆。这里不依赖
// GetGoalsBySession 的返回顺序（它不保证有序），而是显式挑 UpdatedAt 最新的
// active 目标（见 moreRecentlyActive）。
func (s *Server) goalContextBlock(sessionID string) string {
	if s.goalMgr == nil {
		return ""
	}
	goals, err := s.goalMgr.GetGoalsBySession(context.Background(), sessionID)
	if err != nil {
		return ""
	}
	// 只在活跃目标里挑"最近更新"的那一个（多个同时注入会让模型摇摆）。
	// 时间戳在 Windows 上只有 ~15ms 粒度，两个目标先后创建/更新很可能落在同一
	// 刻度上——单靠 UpdatedAt 挑出来的结果依赖 map 遍历顺序，每次调用都可能不同。
	// 因此规则固定为：先比 UpdatedAt，相等再比 CreatedAt，最后用 ID 兜底，
	// 保证同一份数据永远挑出同一个目标。
	var active *goal.Goal
	for _, g := range goals {
		if g.Status != goal.StatusActive {
			continue
		}
		if active == nil || moreRecentlyActive(g, active) {
			active = g
		}
	}
	if active == nil {
		return ""
	}
	return fmt.Sprintf(`CURRENT USER GOAL:
- Title: %s
- Description: %s
- Progress: %d%%
- Status: %s

GOAL GUIDANCE:
- Help the user progress toward this goal
- When completing significant steps, suggest updating the goal progress
- Keep responses focused on advancing the goal
- If the conversation drifts, gently remind the user of their goal`,
		active.Title, active.Description, active.Progress, active.Status)
}

// looksLikeWinPath 报告路径是否为 Windows 风格路径（盘符前缀或含反斜杠）。
// 与 cortex.memscope.looksLikeWinPath 保持一致。
func looksLikeWinPath(p string) bool {
	if len(p) >= 2 && p[1] == ':' &&
		(p[0] >= 'a' && p[0] <= 'z' || p[0] >= 'A' && p[0] <= 'Z') {
		return true
	}
	return strings.Contains(p, `\`)
}

// normalizeDirScope 把会话工作目录归一化为目录记忆 scope 键。读写两侧必须走
// 同一函数才能命中同一桶：filepath.Clean 消除尾部斜杠/分隔符冗余；Windows
// 风格路径（盘符或含反斜杠）统一小写，容忍同一目录被以不同盘符大小写引用
// （如 D:\A 与 d:\a）。判定按路径自身形态而非 runtime.GOOS，与 cortex 内的
// memscope 归一化保持一致，避免跨宿主（Linux CI/容器）时落不同桶。
func normalizeDirScope(dir string) string {
	isWin := runtime.GOOS == "windows" || looksLikeWinPath(dir)
	clean := filepath.Clean(dir)
	if isWin {
		return strings.ToLower(clean)
	}
	return clean
}

// staticRulesEnabled 报告静态规则文件自动加载是否开启。
// config 未配置 context 段、或 enabled 为 nil 时默认开启（指针字段，
// 与 Memory/Cortex 的普通 bool 不同——config.Load 不合并默认值，
// 普通 bool 缺键会静默变 false）。
func (s *Server) staticRulesEnabled() bool {
	// 走 cfgSnapshot：本函数会被持 agentsMu 的路径调用（sessions.go 设置
	// 工作目录），而 s.cfg 会在 s.mu 下被整体替换 —— 裸读指针即数据竞态。
	cfg := s.cfgSnapshot()
	if cfg == nil || cfg.Context == nil || cfg.Context.Enabled == nil {
		return true
	}
	return *cfg.Context.Enabled
}

// registerApprovalSSEHandler registers an SSE push callback for the given session
// so that approval_required events are delivered into the chat stream. Returns an
// unregister func that removes the handler (call via defer). Both handleChatStream
// and handleSessionStream use this to ensure approval cards appear in the chat bubble.
// pushApprovalRequired 推送一张待审批卡片。与澄清卡片同源：优先走会话队列
// 总线（Web 会话的 SSE 连接挂在那里），否则回退到旧版直写回调。
func (s *Server) pushApprovalRequired(info approval.PendingApprovalInfo) {
	riskLevel := ""
	if info.RiskLevel != "" {
		riskLevel = info.RiskLevel
	}
	payload := map[string]interface{}{
		"type":       "approval_required",
		"id":         info.ID,
		"command":    info.Command,
		"session_id": info.SessionID,
		"work_dir":   info.WorkingDir,
		"risk_level": riskLevel,
		"reason":     info.Reason,
		"context":    info.Context,
		"created_at": info.CreatedAt.Unix(),
		"expires_at": info.ExpiresAt.Unix(),
	}
	if s.pushSessionCardEvent(info.SessionID, payload) {
		return
	}
	s.pendingSSEHandlersMu.Lock()
	handler := s.pendingSSEHandlers[info.SessionID]
	s.pendingSSEHandlersMu.Unlock()
	if handler != nil {
		handler(info)
	}
}

func (s *Server) registerApprovalSSEHandler(sessionID string, writeSSE func(string) bool) func() {
	if s.approvalMgr == nil {
		return func() {}
	}
	s.pendingSSEHandlersMu.Lock()
	s.pendingSSEHandlers[sessionID] = func(info approval.PendingApprovalInfo) {
		riskLevel := ""
		if info.RiskLevel != "" {
			riskLevel = info.RiskLevel
		}
		data, _ := json.Marshal(map[string]interface{}{
			"type":       "approval_required",
			"id":         info.ID,
			"command":    info.Command,
			"session_id": info.SessionID,
			"work_dir":   info.WorkingDir,
			"risk_level": riskLevel,
			"reason":     info.Reason,
			"context":    info.Context,
			"created_at": info.CreatedAt.Unix(),
			"expires_at": info.ExpiresAt.Unix(),
		})
		writeSSE("data: " + string(data) + "\n\n")
	}
	s.pendingSSEHandlersMu.Unlock()
	return func() {
		s.pendingSSEHandlersMu.Lock()
		delete(s.pendingSSEHandlers, sessionID)
		s.pendingSSEHandlersMu.Unlock()
	}
}

func getToolsSchema(registry *tool.Registry) []map[string]interface{} {
	tools := []map[string]interface{}{}
	// 用 ListAvailable 而不是 List：它带两层过滤（AvailabilityChecker +
	// tools.enabled/disabled 开关），否则未配 key 的 media 工具、被用户
	// 关掉的工具仍会进模型清单，模型会选到必然失败的工具。
	for _, t := range registry.ListAvailable() {
		name := t.Name()
		if name == "" {
			continue
		}
		desc := t.Description()
		if desc == "" {
			desc = name + " tool"
		}
		tools = append(tools, map[string]interface{}{
			"type": "function",
			"function": map[string]interface{}{
				"name":        name,
				"description": desc,
				"parameters":  t.Schema(),
			},
		})
	}
	return tools
}

func convertDBSessionToAPI(s *session.Session) *Session {
	if s == nil {
		return nil
	}
	// 派生字段（标题/预览/条数）统一由 session.DeriveSessionMeta 计算：
	// 同一份规则也用于写入 sessions 表的冗余列，列表接口因此可以完全不读 messages。
	meta := session.DeriveSessionMeta(s.Messages)

	title := meta.Title
	// Use custom name if available, otherwise fallback to auto-generated title
	if s.Name != "" {
		title = s.Name
	} else if title == "" {
		title = "Untitled"
	}

	// Determine if session is active (has activity in last 30 minutes)
	isActive := time.Since(s.UpdatedAt) < 30*time.Minute

	return &Session{
		ID:             s.ID,
		Profile:        s.Profile,
		Source:         s.Platform,
		Model:          s.Model,
		Title:          title,
		WorkDir:        s.WorkDir,
		WorkDirUserSet: s.WorkDirUserSet,
		WorkDirChosen:  s.WorkDirChosen,
		Archived:       s.Archived,
		StartedAt:      s.CreatedAt.Unix(),
		LastActive:     s.UpdatedAt.Unix(),
		IsActive:       isActive,
		MessageCount:   meta.MessageCount,
		ToolCallCount:  meta.ToolCallCount,
		InputTokens:    s.InputTokens,
		OutputTokens:   s.OutputTokens,
		Preview:        meta.Preview,
	}
}

// convertSessionSummaryToAPI 把轻量会话摘要转成 API 形态。
//
// 字段与 convertDBSessionToAPI 逐项对齐（含 title 回退与 is_active 的 30 分钟口径），
// 区别只有一个：摘要不携带消息正文，所以派生字段直接读冗余列而不是现算。
func convertSessionSummaryToAPI(sm *session.SessionSummary) *Session {
	if sm == nil {
		return nil
	}

	title := sm.Title
	// Use custom name if available, otherwise fallback to auto-generated title
	if sm.Name != "" {
		title = sm.Name
	} else if title == "" {
		title = "Untitled"
	}

	return &Session{
		ID:             sm.ID,
		Profile:        sm.Profile,
		Source:         sm.Platform,
		Model:          sm.Model,
		Title:          title,
		WorkDir:        sm.WorkDir,
		WorkDirUserSet: sm.WorkDirUserSet,
		WorkDirChosen:  sm.WorkDirChosen,
		Archived:       sm.Archived,
		StartedAt:      sm.CreatedAt.Unix(),
		LastActive:     sm.UpdatedAt.Unix(),
		IsActive:       time.Since(sm.UpdatedAt) < 30*time.Minute,
		MessageCount:   sm.MessageCount,
		ToolCallCount:  sm.ToolCallCount,
		InputTokens:    sm.InputTokens,
		OutputTokens:   sm.OutputTokens,
		Preview:        sm.Preview,
	}
}

func convertDBMessagesToAPI(sessionID string, msgs []types.Message) []map[string]interface{} {
	result := make([]map[string]interface{}, len(msgs))
	for i, m := range msgs {
		// id 优先用落库时保存的真实 id（引导消息、排队回合的用户消息都带），
		// 缺失时才退回按位置生成的 msg_<i>（历史数据 / assistant 消息）。
		//
		// 为什么必须保留真实 id：前端判断"这条消息是否已在列表里"时认两种
		// id 形态——内存态的 user_<id> 与服务端原始 id。若这里一律改写成位置
		// id，刷新页面后「引导消息」与「由它回收而成的排队回合」就再也对不上，
		// 回合开始执行时前端会再补一个同内容气泡，用户看到的就是"引导被发送
		// 了两次"（见 web/src/utils/guideMessages.ts 的 indexOfMessage）。
		msgID := m.ID
		if msgID == "" {
			msgID = fmt.Sprintf("msg_%d", i)
		}
		msg := map[string]interface{}{
			"id":         msgID,
			"role":       m.Role,
			"content":    m.Content,
			"session_id": sessionID,
		}
		// 仅当有真实 Timestamp 时才返回；没有就留空，前端会直接不显示时间
		// （避免用当前时间/估算时间占位造成误导）
		if !m.Timestamp.IsZero() {
			msg["timestamp"] = m.Timestamp.Format(time.RFC3339Nano)
		} else {
			msg["timestamp"] = ""
		}
		if len(m.ToolCalls) > 0 {
			tcs := make([]map[string]interface{}, len(m.ToolCalls))
			for j, tc := range m.ToolCalls {
				tcs[j] = map[string]interface{}{
					"id":   tc.ID,
					"type": "function",
					"function": map[string]interface{}{
						"name":      tc.GetToolName(),
						"arguments": tc.Function.Arguments,
					},
				}
			}
			msg["tool_calls"] = tcs
		}
		if m.ToolCallID != "" {
			msg["tool_call_id"] = m.ToolCallID
		}
		if len(m.FileOps) > 0 {
			msg["file_ops"] = m.FileOps
		}
		if len(m.ToolCallsSnapshot) > 0 {
			msg["tool_calls_snapshot"] = m.ToolCallsSnapshot
		}
		if len(m.TimelineSnapshot) > 0 {
			msg["streaming_timeline_snapshot"] = m.TimelineSnapshot
		}
		// 本回合执行时长（毫秒）随历史回放带回：前端据此在回答气泡上渲染
		// "本回合耗时 X"（与流式期间的实时计时同一格式）。0 = 老数据无该字段。
		if m.TurnElapsedMS > 0 {
			msg["turn_elapsed_ms"] = m.TurnElapsedMS
		}
		// 附件随会话回放：落库时用户消息保留了附件部件（base64 已剥掉，只留
		// name/url），但这里以前整块丢弃 → 刷新页面/切回会话后前端拿不到文件
		// 名，只会在气泡里留下 [文件] 占位（chat.fileBtn）。名字与缩略图是
		// 用户唯一能认出的线索，必须原样带回。
		// 只回 file/image_url：流式路径会给用户消息追加内部提示文本部件
		// （附件已放入工作目录…），混进 content 会当成用户自己说的话渲染。
		if len(m.ContentParts) > 0 {
			files := make([]map[string]interface{}, 0, len(m.ContentParts))
			images := make([]string, 0, len(m.ContentParts))
			for _, part := range m.ContentParts {
				switch {
				case part.Type == "file" && part.File != nil:
					entry := map[string]interface{}{
						"name":     part.File.Name,
						"filename": part.File.Name,
						"url":      part.File.URL,
						"mime":     part.File.MimeType,
					}
					if part.File.Size > 0 {
						entry["size"] = part.File.Size
					}
					files = append(files, entry)
				case part.Type == "image_url" && part.ImageURL != nil && part.ImageURL.URL != "":
					// 旧数据：图片曾以 image_url 落库，名字没地方放（MediaURL
					// 无 name 字段），于是前端渲染不出来。这里按 file 部件回放，
					// 缩略图靠引用路径、名字交给 uploads 元数据兜底——老会话也
					// 能跟着修好。新数据已在落库时就转成 file 部件。
					files = append(files, map[string]interface{}{
						"name":     "",
						"filename": "",
						"url":      part.ImageURL.URL,
						"mime":     imageMimeForRef("", part.ImageURL.URL),
					})
					images = append(images, part.ImageURL.URL)
				}
			}
			if len(files) > 0 {
				msg["files"] = files
			}
			if len(images) > 0 {
				msg["images"] = images
			}
		}
		result[i] = msg
	}
	return result
}

// buildRouter assembles the full HTTP route table.
//
// Split out of Start so tests can exercise the real chain — mux routing plus the
// CORS and requireAuth middlewares — instead of calling handlers directly. The
// previous /api/fs/serve tests invoked the handler in isolation and therefore
// never noticed that the credential they assumed would arrive on every
// sub-resource request was in fact stripped by the browser.
func (s *Server) buildRouter() *http.ServeMux {
	mux := http.NewServeMux()

	// CORS middleware wrapper
	withCORS := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if origin != "" && s.isAllowedOrigin(origin) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Vary", "Origin")
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			}
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, PATCH, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Magic-Session-Token")
			w.Header().Set("Access-Control-Max-Age", "86400")
			if r.Method == "OPTIONS" {
				w.WriteHeader(204)
				return
			}
			h(w, r)
		}
	}

	// Auth middleware - checks token for protected routes
	requireAuth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			s.authMu.RLock()
			token := s.authToken
			s.authMu.RUnlock()

			if token == "" {
				// 未设置认证 token 时拒绝所有受保护接口，要求先完成初始化设置
				// 仅 /api/auth/setup、/api/auth/login、/api/health 等公开路由不需要认证
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(w, `{"error":"authentication required, please setup via /api/auth/setup first"}`)
				return
			}

			// 判定逻辑与 /api/auth/status 的 authenticated 完全共用（s.authorized），
			// 保证前端守卫"服务端说有效"与中间件"放行"永远一致。
			if s.authorized(r) {
				h(w, r)
				return
			}

			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		}
	}

	// Auth routes (no auth required)
	mux.HandleFunc("/api/auth/status", withCORS(s.handleAuthStatus))
	mux.HandleFunc("/api/auth/setup", withCORS(s.handleAuthSetup))
	mux.HandleFunc("/api/auth/login", withCORS(s.handleAuthLogin))
	mux.HandleFunc("/api/auth/logout", withCORS(requireAuth(s.handleAuthLogout)))
	mux.HandleFunc("/api/auth/reset", withCORS(requireAuth(s.handleAuthReset)))
	// 手机扫码接入：info/pairing/pair 都需要已登录的桌面端操作；redeem 是
	// 手机扫码后自动兑换会话的通道（凭一次性配对码，刻意不套 requireAuth）。
	mux.HandleFunc("/api/access/info", withCORS(requireAuth(s.handleAccessInfo)))
	mux.HandleFunc("/api/access/pairing", withCORS(requireAuth(s.handleAccessPairing)))
	mux.HandleFunc("/api/access/pair", withCORS(requireAuth(s.handleAccessPair)))
	mux.HandleFunc("/api/access/pair/redeem", withCORS(s.handleAccessPairRedeem))

	// Base API handler for CORS preflight
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && s.isAllowedOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, PATCH, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Magic-Session-Token")
		w.Header().Set("Access-Control-Max-Age", "86400")
		if r.Method == "OPTIONS" {
			w.WriteHeader(204)
			return
		}
		http.NotFound(w, r)
	})

	// Health (public)
	mux.HandleFunc("/api/health", withCORS(s.handleHealth))
	mux.HandleFunc("/api/status", withCORS(s.handleStatus))

	// Prometheus metrics (public, for scraper access)
	mux.HandleFunc("/metrics", withCORS(s.handleMetrics))

	// Sessions
	mux.HandleFunc("/api/sessions", withCORS(requireAuth(s.handleSessions)))
	mux.HandleFunc("/api/sessions/batch", withCORS(requireAuth(s.handleSessionsBatch)))
	mux.HandleFunc("/api/sessions/dir-groups", withCORS(requireAuth(s.handleSessionsDirGroups)))
	mux.HandleFunc("/api/sessions/search", withCORS(requireAuth(s.handleSessionSearch)))
	mux.HandleFunc("/api/sessions/", withCORS(requireAuth(s.handleSessionByID)))

	// Chat
	mux.HandleFunc("/api/chat", withCORS(requireAuth(s.handleChat)))
	mux.HandleFunc("/api/chat/stream", withCORS(requireAuth(s.handleChatStream)))

	// Global realtime events (todo updates, etc.) via SSE (no session binding)
	mux.HandleFunc("/api/events", withCORS(s.handleGlobalEvents))

	// Tools
	mux.HandleFunc("/api/tools", withCORS(requireAuth(s.handleTools)))
	mux.HandleFunc("/api/tools/statistics", withCORS(requireAuth(s.handleToolsStatistics)))
	mux.HandleFunc("/api/toolsets", withCORS(requireAuth(s.handleToolsets)))
	mux.HandleFunc("/api/toolsets/statistics", withCORS(requireAuth(s.handleToolsetsStatistics)))
	mux.HandleFunc("/api/tools/toolsets", withCORS(requireAuth(s.handleToolsets)))
	mux.HandleFunc("/api/tools/toolsets/", withCORS(requireAuth(s.handleToolsetByID)))
	mux.HandleFunc("/api/tools/categories", withCORS(requireAuth(s.handleToolCategories)))
	mux.HandleFunc("/api/tools/", withCORS(requireAuth(s.handleToolByID)))

	// MCP Servers
	mux.HandleFunc("/api/mcp/servers", withCORS(requireAuth(s.handleMCPServers)))
	mux.HandleFunc("/api/mcp/servers/", withCORS(requireAuth(s.handleMCPServerByID)))
	mux.HandleFunc("/api/mcp/health", withCORS(requireAuth(s.handleMCPHealth)))
	mux.HandleFunc("/api/mcp/catalog", withCORS(requireAuth(s.handleMCPCatalog)))
	// MCP Apps（SEP-1865）：交互卡片 iframe 桥接（读 ui:// 资源、代理 tools/call）
	mux.HandleFunc("/api/mcp/apps/read", withCORS(requireAuth(s.handleMCPAppRead)))
	mux.HandleFunc("/api/mcp/apps/call", withCORS(requireAuth(s.handleMCPAppCall)))

	// CLI 连接器：没有 HTTP 管理面了——新增/编辑走目录卡片（Agent Plugin）
	// 或配置文件里的 cli 段，见 cli_config.go 的说明。
	// 委托登录由插件页安装/凭据弹窗里的"登录"按钮触发：服务端代跑 CLI 自己的
	// login 命令（只接受目录 id）。
	mux.HandleFunc("/api/cli/catalog/login", withCORS(requireAuth(s.handleCLILoginStart)))
	mux.HandleFunc("/api/cli/catalog/login/", withCORS(requireAuth(s.handleCLILoginByID)))

	// 本机运行时（Node.js / Python / Git Bash）探测与一键安装（见 runtime.go）；
	// 安装任务复用 cli_install.go 的任务表，轮询走上面的 /api/plugins/cli/install/{id}。
	mux.HandleFunc("/api/runtimes", withCORS(requireAuth(s.handleRuntimeList)))
	mux.HandleFunc("/api/runtimes/install", withCORS(requireAuth(s.handleRuntimeInstall)))

	// ACP 外部 agent（acp.json 的增删改 + 试用/重置；见 acp.go）
	mux.HandleFunc("/api/acp/catalog", withCORS(requireAuth(s.handleACPCatalog)))
	mux.HandleFunc("/api/acp/agents", withCORS(requireAuth(s.handleACPAgents)))
	mux.HandleFunc("/api/acp/agents/", withCORS(requireAuth(s.handleACPAgentByID)))
	mux.HandleFunc("/api/acp/logs", withCORS(requireAuth(s.handleACPLogs)))

	// Skills
	mux.HandleFunc("/api/skills", withCORS(requireAuth(s.handleSkills)))
	mux.HandleFunc("/api/skills/upload", withCORS(requireAuth(s.handleSkillUpload)))
	mux.HandleFunc("/api/skills/statistics", withCORS(requireAuth(s.handleSkillsStatistics)))
	mux.HandleFunc("/api/skills/", withCORS(requireAuth(s.handleSkillByID)))
	mux.HandleFunc("/api/dashboard/skills", withCORS(requireAuth(s.handleDashboardSkills)))
	mux.HandleFunc("/api/dashboard/skills/search", withCORS(requireAuth(s.handleSkillsSearch)))
	mux.HandleFunc("/api/skills/hub/search", withCORS(requireAuth(s.handleSkillHubSearch)))
	mux.HandleFunc("/api/skills/hub/install", withCORS(requireAuth(s.handleSkillHubInstall)))
	// Auto-skill lifecycle management (three-state)
	mux.HandleFunc("/api/skills/auto/status", withCORS(requireAuth(s.handleAutoSkillStatus)))
	mux.HandleFunc("/api/skills/auto/stats", withCORS(requireAuth(s.handleAutoSkillStats)))
	mux.HandleFunc("/api/skills/auto/action", withCORS(requireAuth(s.handleAutoSkillAction)))

	// Cortex 自进化运维面（P0-1b / P0-3）：
	// SOUL.md 指标/快照/回滚/压缩 + GEPA 收敛与失败指标。
	// 这些入口是"人格文件被写坏"和"进化静默停摆"两类故障的唯一探针。
	mux.HandleFunc("/api/cortex/soul", withCORS(requireAuth(s.handleCortexSoulStats)))
	mux.HandleFunc("/api/cortex/soul/", withCORS(requireAuth(s.handleCortexSoul)))
	mux.HandleFunc("/api/cortex/gepa", withCORS(requireAuth(s.handleCortexGEPA)))

	// 插件 API：新前缀 /api/plugins；旧前缀 /api/agent-plugins 保留为兼容
	// 别名（同一 handler 内部按两种前缀裁剪，见 trimPluginsAPIPrefix）。
	mux.HandleFunc("/api/plugins", withCORS(requireAuth(s.handleAgentPlugins)))
	mux.HandleFunc("/api/plugins/", withCORS(requireAuth(s.handleAgentPlugins)))
	mux.HandleFunc("/api/agent-plugins", withCORS(requireAuth(s.handleAgentPlugins)))
	mux.HandleFunc("/api/agent-plugins/", withCORS(requireAuth(s.handleAgentPlugins)))
	// 插件图标:给 <img> 用,带不上认证头,故不套 requireAuth(见 handlePluginIcon)。
	mux.HandleFunc("/api/plugins-icon/", withCORS(s.handlePluginIcon))
	mux.HandleFunc("/api/agent-plugins-icon/", withCORS(s.handlePluginIcon))
	// Plugin providers
	mux.HandleFunc("/api/dashboard/plugin-providers", withCORS(requireAuth(s.handlePluginProviders)))

	// Models
	mux.HandleFunc("/api/models", withCORS(requireAuth(s.handleModels)))
	mux.HandleFunc("/api/models/", withCORS(requireAuth(s.handleModelByID)))
	mux.HandleFunc("/api/model/info", withCORS(requireAuth(s.handleModelInfo)))
	mux.HandleFunc("/api/model/options", withCORS(requireAuth(s.handleModelOptions)))
	mux.HandleFunc("/api/model/set", withCORS(requireAuth(s.handleModelSet)))
	mux.HandleFunc("/api/model/auxiliary", withCORS(requireAuth(s.handleModelAuxiliary)))
	mux.HandleFunc("/api/model/circuit-reset", withCORS(requireAuth(s.handleCircuitReset)))
	mux.HandleFunc("/api/providers", withCORS(requireAuth(s.handleProviders)))
	mux.HandleFunc("/api/providers/", withCORS(requireAuth(s.handleProvidersSubRoutes)))

	// Platforms (alias for providers for compatibility)
	mux.HandleFunc("/api/platforms", withCORS(requireAuth(s.handleProviders)))
	mux.HandleFunc("/api/platforms/", withCORS(requireAuth(s.handleProvidersSubRoutes)))

	// Config
	mux.HandleFunc("/api/config", withCORS(requireAuth(s.handleConfig)))
	mux.HandleFunc("/api/config/", withCORS(requireAuth(s.handleConfigByID)))
	mux.HandleFunc("/api/config/defaults", withCORS(requireAuth(s.handleConfigDefaults)))
	mux.HandleFunc("/api/config/raw", withCORS(requireAuth(s.handleConfigRaw)))
	mux.HandleFunc("/api/config/schema", withCORS(requireAuth(s.handleConfigSchema)))

	// Media capabilities (image_gen / video_gen / voice): the only write path
	// the Web UI has for these three sections. GET never returns plaintext keys.
	mux.HandleFunc("/api/media/config", withCORS(requireAuth(s.handleMediaConfig)))
	// 试运行：用已保存配置真实调一次图片/语音，产出小样供页面内嵌预览。
	mux.HandleFunc("/api/media/test", withCORS(requireAuth(s.handleMediaTest)))

	// Cron - order matters: more specific paths first
	mux.HandleFunc("/api/cron/jobs", withCORS(requireAuth(s.handleCronJobs)))
	mux.HandleFunc("/api/cron/jobs/", withCORS(requireAuth(s.handleCronJobByID)))
	mux.HandleFunc("/api/cron", withCORS(requireAuth(s.handleCronJobs)))
	mux.HandleFunc("/api/cron/", withCORS(requireAuth(s.handleCronJobByID)))

	// Env
	mux.HandleFunc("/api/env", withCORS(requireAuth(s.handleEnv)))

	// Web terminal (right sidebar): create/query/release sessions + exec
	mux.HandleFunc("/api/terminal", withCORS(requireAuth(s.handleTerminal)))
	mux.HandleFunc("/api/terminal/exec", withCORS(requireAuth(s.handleTerminalExec)))

	mux.HandleFunc("/api/fs/dirs", withCORS(requireAuth(s.handleListDirs)))
	mux.HandleFunc("/api/fs/workdir-history", withCORS(requireAuth(s.handleWorkDirHistory)))
	mux.HandleFunc("/api/fs/open-folder", withCORS(requireAuth(s.handleFSOpenFolder)))
	mux.HandleFunc("/api/fs/list", withCORS(requireAuth(s.handleFSList)))
	mux.HandleFunc("/api/fs/read", withCORS(requireAuth(s.handleFSRead)))
	// Static preview. The credential is signed into the URL *path*
	// (/api/fs/serve/<sig>/<subpath>) rather than sitting in a query param or a
	// cookie, because iframe sub-resource requests keep the path (RFC 3986
	// §5.3 path merge) but drop the query, carry no Authorization header, and
	// carry no cookies under sandbox="allow-scripts" (no allow-same-origin).
	// Hence the serve route is intentionally NOT wrapped in requireAuth:
	// handleFSServe verifies the signature itself. Signing happens on the
	// authenticated /api/fs/sign endpoint, which is the only place that needs
	// the login token. See fs_serve.go.
	mux.HandleFunc("/api/fs/sign", withCORS(requireAuth(s.handleFSServeSign)))
	mux.HandleFunc(fsServePrefix+"/", withCORS(s.handleFSServe))
	// 票据入口：给「浏览器无法附带 Authorization 头」的资源用（<img src>、
	// <a href>、EventSource）。与 /api/fs/serve 一样刻意不套 requireAuth ——
	// 签名票据本身就是凭据，且只解锁「某一个文件 + 某一种动作」并带硬性过期。
	// 这里不存在任何可被客户端篡改的 query 参数：路径、动作、有效期全部来自
	// 签名载荷。签发入口是上面那个 requireAuth 保护的 /api/fs/sign。
	// 详见 fs_ticket.go。
	mux.HandleFunc(fsTicketPrefix+"/", withCORS(s.handleFSTicket))
	mux.HandleFunc("/api/fs/download", withCORS(requireAuth(s.handleFSDownload)))
	mux.HandleFunc("/api/fs/zip", withCORS(requireAuth(s.handleFSZip)))
	mux.HandleFunc("/api/fs/share", withCORS(requireAuth(s.handleFSShare)))
	mux.HandleFunc("/api/fs/mkdir", withCORS(requireAuth(s.handleFSCreateDir)))
	mux.HandleFunc("/api/fs/delete", withCORS(requireAuth(s.handleFSDelete)))
	mux.HandleFunc("/api/fs/rename", withCORS(requireAuth(s.handleFSRename)))
	mux.HandleFunc("/api/fs/write", withCORS(requireAuth(s.handleFSWrite)))
	mux.HandleFunc("/api/fs/upload", withCORS(requireAuth(s.handleFSUpload)))
	// Shared resources are accessed via token in the URL (no auth required,
	// because the token itself is the credential). Bound by TTL.
	mux.HandleFunc("/api/fs/shared/", withCORS(s.handleFSShared))

	// Profiles
	mux.HandleFunc("/api/profiles", withCORS(requireAuth(s.handleProfiles)))
	mux.HandleFunc("/api/profiles/", withCORS(requireAuth(s.handleProfileByName)))

	// System
	mux.HandleFunc("/api/system/info", withCORS(requireAuth(s.handleSystemInfo)))
	mux.HandleFunc("/api/system/stats", withCORS(requireAuth(s.handleSystemStats)))
	mux.HandleFunc("/api/usage/today", withCORS(requireAuth(s.handleUsageToday)))
	mux.HandleFunc("/api/usage/daily", withCORS(requireAuth(s.handleUsageDaily)))
	mux.HandleFunc("/api/usage/weekly", withCORS(requireAuth(s.handleUsageWeekly)))
	mux.HandleFunc("/api/usage/monthly", withCORS(requireAuth(s.handleUsageMonthly)))
	mux.HandleFunc("/api/usage/insights", withCORS(requireAuth(s.handleUsageInsights)))
	mux.HandleFunc("/api/usage/sessions", withCORS(requireAuth(s.handleUsageSessions)))
	mux.HandleFunc("/api/usage/top-sessions", withCORS(requireAuth(s.handleUsageTopSessions)))
	mux.HandleFunc("/api/usage/providers", withCORS(requireAuth(s.handleUsageProviders)))
	mux.HandleFunc("/api/usage/hourly", withCORS(requireAuth(s.handleUsageHourly)))
	mux.HandleFunc("/api/system/health", withCORS(requireAuth(s.handleSystemHealth)))
	mux.HandleFunc("/api/system/version", withCORS(requireAuth(s.handleSystemVersion)))
	mux.HandleFunc("/api/system/version/check", withCORS(requireAuth(s.handleVersionCheck)))

	// Logs
	mux.HandleFunc("/api/logs", withCORS(requireAuth(s.handleLogs)))
	mux.HandleFunc("/api/logs/tail", withCORS(requireAuth(s.handleLogsTail)))
	mux.HandleFunc("/api/dashboard/logs", withCORS(requireAuth(s.handleDashboardLogs)))

	// Settings
	mux.HandleFunc("/api/settings", withCORS(requireAuth(s.handleSettings)))
	mux.HandleFunc("/api/settings/", withCORS(requireAuth(s.handleSettingByID)))

	// Gateway
	mux.HandleFunc("/api/gateway/status", withCORS(requireAuth(s.handleGatewayStatus)))
	mux.HandleFunc("/api/gateway/start", withCORS(requireAuth(s.handleGatewayStart)))
	mux.HandleFunc("/api/gateway/stop", withCORS(requireAuth(s.handleGatewayStop)))
	mux.HandleFunc("/api/gateway/restart", withCORS(requireAuth(s.handleGatewayRestart)))
	mux.HandleFunc("/api/gateway/qr", withCORS(requireAuth(s.handleGatewayQR)))
	mux.HandleFunc("/api/gateway/qr/status", withCORS(requireAuth(s.handleGatewayQRStatus)))
	mux.HandleFunc("/api/gateway/platforms/{id}/{action}", withCORS(requireAuth(s.handleGatewayPlatformAction)))

	// Magic update
	mux.HandleFunc("/api/magic/update", withCORS(requireAuth(s.handleMagicUpdate)))

	// Actions
	mux.HandleFunc("/api/actions/", withCORS(requireAuth(s.handleActions)))

	// Kanban
	mux.HandleFunc("/api/kanban/board", withCORS(requireAuth(s.handleKanbanBoard)))
	mux.HandleFunc("/api/kanban/tasks", withCORS(requireAuth(s.handleKanbanTasks)))
	mux.HandleFunc("/api/kanban/tasks/", withCORS(requireAuth(s.handleKanbanTaskByIDOrSubroute)))

	// Bots
	mux.HandleFunc("/api/bots", withCORS(requireAuth(s.handleBots)))
	mux.HandleFunc("/api/bots/", withCORS(requireAuth(s.handleBotByID)))
	// AI 填写：精确路径，ServeMux 最长匹配优先于 /api/bots/ 子树，
	// 不会被名为 "ai-fill" 的普通 Bot 路由命中。
	mux.HandleFunc("/api/bots/ai-fill", withCORS(requireAuth(s.handleBotAIFill)))
	// Bot Mode group chat rooms
	mux.HandleFunc("/api/rooms", withCORS(requireAuth(s.handleRooms)))
	mux.HandleFunc("/api/rooms/", withCORS(requireAuth(s.handleRoomByID)))
	// Bot Mode cross-machine relay (peer DMs). NOT wrapped in requireAuth:
	// the relay secret travels in the request body and is validated by the
	// handler itself, so remote instances don't need the dashboard token.
	mux.HandleFunc("/api/relay/v1/dm", withCORS(s.handleRelayDM))
	mux.HandleFunc("/api/relay/v1/bots", withCORS(s.handleRelayBots))
	// Bot Mode peer table (which remote instances this machine can DM).
	mux.HandleFunc("/api/peers", withCORS(requireAuth(s.handlePeers)))
	mux.HandleFunc("/api/peers/", withCORS(requireAuth(s.handlePeerByName)))

	// Goals
	mux.HandleFunc("/api/goals", withCORS(requireAuth(s.handleGoals)))
	mux.HandleFunc("/api/goals/current", withCORS(requireAuth(s.handleGoalCurrent)))
	mux.HandleFunc("/api/goals/analyze", withCORS(requireAuth(s.handleGoalAnalyze)))
	mux.HandleFunc("/api/goals/", withCORS(requireAuth(s.handleGoalByID)))
	// Goal sessions - get linked sessions with details
	mux.HandleFunc("/api/goals/sessions/", withCORS(requireAuth(s.handleGoalSessions)))

	// Todos
	mux.HandleFunc("/api/todos", withCORS(requireAuth(s.handleTodos)))
	mux.HandleFunc("/api/todos/", withCORS(requireAuth(s.handleTodoByID)))

	// Approval Management
	mux.HandleFunc("/api/approval/status", withCORS(requireAuth(s.handleApprovalStatus)))
	mux.HandleFunc("/api/approval/history", withCORS(requireAuth(s.handleApprovalHistory)))
	mux.HandleFunc("/api/approval/stats", withCORS(requireAuth(s.handleApprovalStats)))
	mux.HandleFunc("/api/approval/pending", withCORS(requireAuth(s.handleApprovalPending)))
	mux.HandleFunc("/api/approval/pending/", withCORS(requireAuth(s.handleApprovalPendingByID)))

	// Clarify (AI 澄清提问) Management — Web chat 澄清卡片
	mux.HandleFunc("/api/clarify/pending", withCORS(requireAuth(s.handleClarifyPending)))
	mux.HandleFunc("/api/clarify/", withCORS(requireAuth(s.handleClarifyByID)))
	// Patterns endpoints (for frontend compatibility)
	mux.HandleFunc("/api/approval/patterns/trusted", withCORS(requireAuth(s.handleApprovalPatternsTrusted)))
	mux.HandleFunc("/api/approval/patterns/denied", withCORS(requireAuth(s.handleApprovalPatternsDenied)))
	// Legacy endpoints (keep for backward compatibility)
	mux.HandleFunc("/api/approval/trusted", withCORS(requireAuth(s.handleApprovalTrusted)))
	mux.HandleFunc("/api/approval/denied", withCORS(requireAuth(s.handleApprovalDenied)))
	mux.HandleFunc("/api/approval/whitelist", withCORS(requireAuth(s.handleApprovalWhitelist)))
	mux.HandleFunc("/api/approval/strategy", withCORS(requireAuth(s.handleApprovalStrategy)))
	mux.HandleFunc("/api/approval/clear-history", withCORS(requireAuth(s.handleApprovalClearHistory)))
	mux.HandleFunc("/api/approval/settings", withCORS(requireAuth(s.handleApprovalSettings)))

	// Commands
	mux.HandleFunc("/api/commands", withCORS(requireAuth(s.handleCommands)))
	mux.HandleFunc("/api/commands/execute", withCORS(requireAuth(s.handleCommandExecute)))

	// File upload — handlers live in uploads.go and now support per-session
	// bucketing, size limits, extension blacklist, and filename sanitization.
	mux.HandleFunc("/api/upload", withCORS(requireAuth(s.handleFileUpload)))
	mux.HandleFunc("/api/files", withCORS(requireAuth(s.handleFileList)))
	// 精确路径注册，Go mux 最长前缀优先，不会被下面的 /api/files/ 前缀吞掉。
	mux.HandleFunc("/api/files/batch-delete", withCORS(requireAuth(s.handleFileBatchDelete)))
	mux.HandleFunc("/api/files/", withCORS(requireAuth(s.handleFileDelete)))

	// Serve uploaded files (auth required). The handler is per-session aware
	// and refuses directory listings.
	uploadsDir := s.uploadsRoot()
	os.MkdirAll(uploadsDir, 0o700)
	mux.Handle("/api/uploads/", withCORS(requireAuth(s.uploadsServeHandler().ServeHTTP)))

	// Register this server with the uploads GC so orphan per-session folders
	// get cleaned up periodically.
	registerUploadsServer(s.magicHome, func(id string) (any, error) {
		// Bot sessions live in a separate store (bots.db), and their upload
		// buckets are named after the sanitized canonical session id. Without
		// this branch the GC would treat those buckets as orphans and delete
		// attachments out from under persisted bot chats.
		if strings.HasPrefix(id, "bot_") {
			if mgr := s.botManager; mgr != nil {
				for _, cfg := range mgr.List() {
					sid := bot.CanonicalSessionID(strings.ToLower(cfg.Name))
					if fileNameSafeRe.ReplaceAllString(sid, "_") == id {
						return mgr.Sessions().LoadSession(context.Background(), sid)
					}
				}
			}
			// Manager down or bot unknown: keep the bucket. Losing chat
			// attachments because bot mode happens to be off is worse than a
			// stale directory; explicit bot deletion cleans it up itself.
			return nil, nil
		}
		// Room attachment buckets ("room_" + sanitized room id): the room's
		// shared log lives in the bot manager's separate store, same as bot
		// chats. Existence of the room keeps the bucket; explicit room
		// deletion cleans it up itself.
		if strings.HasPrefix(id, "room_") {
			if mgr := s.botManager; mgr != nil {
				if _, err := mgr.GetRoom(strings.TrimPrefix(id, "room_")); err == nil {
					return struct{}{}, nil
				}
			}
			return nil, nil
		}
		if s.sessionStore == nil {
			return nil, fmt.Errorf("no session store")
		}
		return s.sessionStore.LoadSession(context.Background(), id)
	}, func(format string, args ...interface{}) {
		log.Infof(format, args...)
	})
	startUploadsGC()

	// Static files
	mux.HandleFunc("/", s.handleStatic)

	return mux
}

func (s *Server) Start(port int) error { return s.StartOn("", port) }

// StartOn 在 host 上监听 port。host 为空表示所有网卡（原有行为）；
// 传入回环地址（如 127.0.0.1）时仅本机可访问，局域网扫码接入随之不可用。
func (s *Server) StartOn(host string, port int) error {
	mux := s.buildRouter()
	s.startupTrace.mark("router built")

	// 供扫码接入（lan_access.go）拼局域网 URL 用；在 ListenAndServe 之前写入，
	// 请求只会在这之后进来。
	s.pairMu.Lock()
	s.accessPort = port
	s.accessHost = host
	s.pairMu.Unlock()

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	displayHost := host
	if displayHost == "" || displayHost == "0.0.0.0" || displayHost == "::" {
		displayHost = "localhost"
	}
	fmt.Printf("[server] Magic Agent Dashboard starting on http://%s:%d\n", displayHost, port)

	srv := &http.Server{
		Addr:        addr,
		Handler:     mux,
		ReadTimeout: 30 * time.Second,
		// WriteTimeout intentionally removed for SSE-friendly deployments.
		// A global 60s WriteTimeout closed the TCP connection right in the
		// middle of any long-running streaming tool chain: the agent emits
		// regular ping/heartbeat frames, but WriteDeadline was set once at
		// Accept()-time and never refreshed by the response writer level
		// SetWriteDeadline cleanup in our stream handlers (race between the
		// handler goroutine and the sseWriter.run() goroutine that actually
		// writes bytes). This was the #1 root cause of the frontend
		// "Connection interrupted, partial response saved" banner popping
		// up roughly 60s into every multi-turn / tool-heavy conversation.
		// IdleTimeout still guards slow-loris style idle connections; SSE
		// endpoints keep writes flowing via heartbeat.
		IdleTimeout:       120 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1MB
	}
	s.httpServer = srv
	s.startupTrace.markStartupReady()

	return srv.ListenAndServe()
}

// Stop gracefully shuts down the HTTP server. It is safe to call from
// signal handlers when the server is no longer needed.
func (s *Server) Stop() {
	s.stopBotMode()
	if s.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.httpServer.Shutdown(ctx)
	}
	if s.uploadsMeta != nil {
		_ = s.uploadsMeta.Close()
		s.uploadsMeta = nil
	}
	// 关闭所有独立 MCP server 连接,释放 stdio/SSE 子进程与传输资源。
	if s.mcpMgr != nil {
		s.mcpMgr.StopHealthMonitor()
		s.mcpMgr.DisconnectAll()
	}
	// 停止子代理管理器：取消在跑的子任务并回收 worker goroutine。
	// 不做这一步，正在执行的 delegate_task 会随进程退出变成幽灵任务。
	if s.subagentMgr != nil {
		s.subagentMgr.Stop()
	}
	// 停止 cortex：GEPA 进化 goroutine 与 10 分钟策略应用循环都在后台写
	// ~/.magic/cortex/**（世代文件、SOUL.md）。此前 server.Stop() 不调用它，
	// 导致停机时后台写入未收口 —— 退出瞬间可能落在世代文件写到一半。
	if s.cortexMgr != nil {
		s.cortexMgr.Stop()
	}
	// 回收浏览器自动化进程,避免服务退出后残留 Chrome 孤儿进程。
	tool.GetBrowserManager().Close()
}

// readTimeout10s is the timeout used for session-store reads from HTTP handlers.
func readTimeout10s() time.Duration { return 10 * time.Second }

// botMgr returns the shared Bot Mode manager (nil when Bot Mode is off or
// failed to start). The manager is created lazily on first access so that
// bots defined in config come online even if no API call happened yet.
func (s *Server) botMgr() *bot.Manager {
	s.botMu.Lock()
	defer s.botMu.Unlock()
	if s.botModeStarted && s.botManager != nil {
		return s.botManager
	}
	mgr, err := s.initBotMode()
	if err != nil {
		log.Warnf("[Server] Bot mode init failed: %v", err)
		return nil
	}
	return mgr
}

// initBotMode creates and starts the shared bot Manager. Caller must hold s.botMu.
func (s *Server) initBotMode() (*bot.Manager, error) {
	if s.botModeStarted {
		return s.botManager, nil
	}

	cfg := s.cfgSnapshot()
	if cfg == nil {
		cfg = appconfig.DefaultConfig()
	}
	if !bot.IsEnabled(cfg) {
		s.botModeStarted = true
		return nil, fmt.Errorf("bot_mode disabled in config")
	}

	mgr, err := bot.NewManager(cfg)
	if err != nil {
		s.botModeStarted = true
		return nil, err
	}
	if mgr == nil {
		s.botModeStarted = true
		return nil, fmt.Errorf("no bots configured")
	}
	if err := mgr.Start(context.Background()); err != nil {
		s.botModeStarted = true
		return nil, err
	}
	s.botManager = mgr
	s.botModeStarted = true
	log.Infof("[Server] Bot mode started with %d bot(s)", len(mgr.List()))
	return mgr, nil
}

// stopBotMode shuts down the shared bot manager (idempotent).
func (s *Server) stopBotMode() {
	s.botMu.Lock()
	mgr := s.botManager
	s.botManager = nil
	s.botModeStarted = true // prevent lazy re-init after shutdown
	s.botMu.Unlock()
	if mgr != nil {
		mgr.Stop()
	}
}

// handleMetrics exposes Prometheus-format metrics at /metrics.
// It is intentionally unauthenticated to allow standard Prometheus scraping.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	if s.metricsMgr != nil {
		w.Write([]byte(s.metricsMgr.ExportPrometheus()))
	}
}

func (s *Server) buildToolsets() []map[string]interface{} {
	if s.toolReg == nil {
		return []map[string]interface{}{}
	}

	allTools := s.toolReg.List()
	if len(allTools) == 0 {
		return []map[string]interface{}{}
	}

	// 按 internal/tool 的规范分类归类（ToolCategories，唯一事实来源）。
	// 此前用"前缀猜测"归类，search_history 被归进 File、execute_command
	// 被归进 Code Execution，剩下约 30 个工具全挤在 Other。
	grouped := map[string][]string{}
	ungrouped := []string{}
	for _, name := range allTools {
		if cat := tool.CategoryOfTool(name); cat != "" {
			grouped[cat] = append(grouped[cat], name)
		} else {
			ungrouped = append(ungrouped, name)
		}
	}

	// 一次快照：下面 isEnabled 闭包会被多次调用，逐次裸读 s.cfg 会与 setCfg 竞态。
	cfgSnap := s.cfgSnapshot()
	var enabled, disabled []string
	if cfgSnap != nil {
		enabled = cfgSnap.Tools.Enabled
		disabled = cfgSnap.Tools.Disabled
	}

	// 与 Registry 实际的暴露过滤（SetToolsetFilter）共用同一套判定语义，
	// 保证页面上显示的开关状态和模型实际拿到的工具清单一致。
	isEnabled := func(id string) bool {
		return tool.ToolsetFilterAllows(id, "", enabled, disabled)
	}

	// 按规范分类的固定顺序输出
	toolsets := make([]map[string]interface{}, 0, len(grouped)+1)
	for _, cat := range tool.ToolCategories() {
		tools, ok := grouped[cat.ID]
		if !ok {
			continue
		}
		toolsets = append(toolsets, map[string]interface{}{
			"id":          cat.ID,
			"name":        cat.Label,
			"label":       cat.Label,
			"description": cat.Description,
			"enabled":     isEnabled(cat.ID),
			"configured":  true,
			"tools":       tools, // Return tool names as []string for frontend compatibility
		})
	}

	// Add ungrouped tools as "Other" toolset (always last)
	if len(ungrouped) > 0 {
		toolsets = append(toolsets, map[string]interface{}{
			"id":          "other",
			"name":        "Other",
			"label":       "Other",
			"description": "Other tools",
			"enabled":     isEnabled("other"),
			"configured":  true,
			"tools":       ungrouped, // Return tool names as []string for frontend compatibility
		})
	}

	return toolsets
}

// loadAutoSkillsIntoManager 把指定目录下按状态分目录存放的自动技能登记进 Manager。
//
// 加载逻辑本身在 skills.Manager：NewManagerWithConfig 与 Reload 都会调用
// Manager.loadAutoSkillsInto，因此 CLI / agent / chat / gateway / bot 这些
// 不走 server 的进程也拿得到已批准的自动技能，Reload 也不会再把它们清掉。
// 这里只剩 server 侧的一次性兼容扫描：历史版本把自动技能写在 cortexDir 下，
// 那个路径不在 Manager 的 autoSkillsDir 里，需要显式补扫一次。
func loadAutoSkillsIntoManager(mgr *skills.Manager, autoDir string) {
	if mgr == nil || autoDir == "" {
		return
	}
	if n := mgr.LoadAutoSkillsFrom(autoDir); n > 0 {
		log.Infof("loaded %d auto skill(s) from %s", n, autoDir)
	}
}

func (s *Server) getRealSkills() []Skill {
	if s.skillMgr == nil {
		return make([]Skill, 0)
	}

	// 优先使用 Manager 的内存数据（已包含所有来源和分类）
	allSkills := s.skillMgr.List()
	if allSkills == nil || len(allSkills) == 0 {
		// 回退到文件系统扫描
		return s.scanSkillsDir()
	}

	s.disabledSkillsMu.Lock()
	defer s.disabledSkillsMu.Unlock()

	result := make([]Skill, 0, len(allSkills))
	for _, skill := range allSkills {
		isDisabled := s.disabledSkills[skill.Name]
		tags := skill.Tags
		if tags == nil {
			tags = []string{}
		}

		// 填充自动技能的状态
		status := ""
		if skill.Source == skills.SkillSourceAuto {
			status = string(skill.Status)
			if status == "" {
				status = string(skills.SkillStatusPending)
			}
		}

		result = append(result, Skill{
			ID:          skill.Name,
			Name:        skill.Name,
			Description: skill.Description,
			Tags:        tags,
			Enabled:     !isDisabled,
			Source:      string(skill.Source),
			Status:      status,
		})
	}

	// 按名称排序
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})

	return result
}

func (s *Server) getUserSkillsDir() string {
	userDir := "skills"
	if cfg := s.cfgSnapshot(); cfg != nil && cfg.Skills.UserDir != "" {
		userDir = cfg.Skills.UserDir
	}
	return filepath.Join(s.magicHome, userDir)
}

func (s *Server) getDefaultSkillsDir() string {
	defaultDir := "skills-default"
	if cfg := s.cfgSnapshot(); cfg != nil && cfg.Skills.DefaultDir != "" {
		defaultDir = cfg.Skills.DefaultDir
	}
	return filepath.Join(s.magicHome, defaultDir)
}

// getAllowedFSRoots 返回文件分享允许的根目录白名单。
func (s *Server) getAllowedFSRoots() []string {
	roots := []string{s.magicHome}
	if wd := s.cfgWorkingDir(); wd != "" {
		roots = append(roots, wd)
	}
	if cwd, err := os.Getwd(); err == nil {
		roots = append(roots, cwd)
	}
	return roots
}

func (s *Server) scanSkillsDir() []Skill {
	result := make([]Skill, 0)

	s.disabledSkillsMu.Lock()
	defer s.disabledSkillsMu.Unlock()

	// Scan default skills directory
	s.scanSkillsDirRecursive(s.getDefaultSkillsDir(), "", "local", &result)

	// Scan user skills directory
	s.scanSkillsDirRecursive(s.getUserSkillsDir(), "", "global", &result)

	// 按名称排序
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})

	return result
}

func (s *Server) scanSkillsDirRecursive(dir, parentCategory, source string, result *[]Skill) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		// 跳过排除目录
		if skills.IsExcludedDir(entry.Name()) {
			continue
		}

		name := entry.Name()
		subPath := filepath.Join(dir, name)

		// 检查是否包含 SKILL.md（是技能目录）
		_, hasSkillMdErr := os.Stat(filepath.Join(subPath, "SKILL.md"))
		hasSkillMd := hasSkillMdErr == nil

		// 检查其他定义文件
		_, hasYAMLErr := os.Stat(filepath.Join(subPath, "skill.yaml"))
		_, hasJSONErr := os.Stat(filepath.Join(subPath, "manifest.json"))
		hasYAML := hasYAMLErr == nil
		hasJSON := hasJSONErr == nil

		if hasSkillMd || hasYAML || hasJSON {
			// 这是一个技能目录
			isDisabled := s.disabledSkills[name]
			category := parentCategory
			if category == "" {
				category = name // 使用父目录名作为分类（仅当无父分类时）
			}

			skill := Skill{ID: name, Name: name, Category: category, Enabled: !isDisabled, Source: source}
			found := false

			// Try SKILL.md first
			if hasSkillMd {
				data, err := os.ReadFile(filepath.Join(subPath, "SKILL.md"))
				if err == nil {
					parseSkillMarkdown(data, &skill)
					found = true
				}
			}

			// Try skill.yaml / skill.yml
			if !found {
				for _, yamlName := range []string{"skill.yaml", "skill.yml"} {
					skillFile := filepath.Join(subPath, yamlName)
					data, err := os.ReadFile(skillFile)
					if err == nil {
						parseSkillYAML(data, &skill)
						found = true
						break
					}
				}
			}

			// Try skill.json / manifest.json
			if !found {
				for _, jsonName := range []string{"skill.json", "manifest.json"} {
					jsonFile := filepath.Join(subPath, jsonName)
					data, err := os.ReadFile(jsonFile)
					if err == nil {
						parseSkillJSON(data, &skill)
						found = true
						break
					}
				}
			}

			if !found {
				skill.Description = "(no definition file found)"
			}

			*result = append(*result, skill)
		} else {
			// 这是一个分类目录，递归扫描
			childCategory := name
			if parentCategory != "" {
				childCategory = parentCategory + "/" + name
			}
			s.scanSkillsDirRecursive(subPath, childCategory, source, result)
		}
	}
}

func (s *Server) findCronJobByID(id string) *cron.Job {
	return s.cronMgr.GetByID(id)
}

// resolveKanbanWorkDir determines the working directory a kanban worker runs in.
//
// The task's own WorkingDir (set from the web UI) wins — that is where the user
// wants artifacts to land, so it is used as-is ("~" expanded, abs path). When
// the task has no WorkingDir we keep the previous default isolated layout:
// <baseDir>/kanban/<taskID>.
func resolveKanbanWorkDir(baseDir string, task *kanban.Task) string {
	if task != nil {
		if dir := strings.TrimSpace(task.WorkingDir); dir != "" {
			dir = appconfig.ExpandHome(dir)
			if abs, err := filepath.Abs(dir); err == nil {
				dir = abs
			}
			return dir
		}
	}
	return filepath.Join(baseDir, "kanban", task.ID)
}

func (s *Server) taskToJSON(t *kanban.Task) map[string]interface{} {
	return map[string]interface{}{
		"id":              t.ID,
		"title":           t.Title,
		"description":     t.Body,
		"status":          t.Status,
		"priority":        priorityToString(t.Priority),
		"assignee":        t.Assignee,
		"tags":            t.Skills,
		"working_dir":     t.WorkingDir,
		"created_at":      t.CreatedAt.Unix(),
		"updated_at":      t.UpdatedAt.Unix(),
		"due_date":        t.DueDate,
		"estimated_hours": t.EstimatedHours,
		"goal_id":         t.GoalID,
		"parent_count":    t.ParentCount,
		"child_count":     t.ChildCount,
		"comment_count":   t.CommentCount,
	}
}

func execCommand(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

// policySnapshot 返回当前准入白名单（nil 表示不限制）。
//
// 每次判定都重新取：配置热加载后白名单立刻生效，不需要重启服务。
func (s *Server) policySnapshot() *policy.Policy {
	cfg := s.cfgSnapshot()
	if cfg == nil {
		return nil
	}
	return &cfg.Policy
}
