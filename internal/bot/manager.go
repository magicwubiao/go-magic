package bot

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/magicwubiao/go-magic/internal/agent"
	"github.com/magicwubiao/go-magic/internal/approval"
	"github.com/magicwubiao/go-magic/internal/provider"
	sessionstore "github.com/magicwubiao/go-magic/internal/session"
	"github.com/magicwubiao/go-magic/internal/skills"
	"github.com/magicwubiao/go-magic/internal/tool"
	"github.com/magicwubiao/go-magic/pkg/config"
	"github.com/magicwubiao/go-magic/pkg/log"
	"github.com/magicwubiao/go-magic/pkg/types"
)

// pendingMessage is a queued inbound message waiting to be processed by a bot.
type pendingMessage struct {
	Text      string
	From      string // "user", "bot:<tag>", or "" for routines
	Timestamp time.Time
	// RoutineID is set when From == "": identifies which routine produced
	// this message so the worker can write back last-run status after the
	// turn finishes (success/failed).
	RoutineID string
	// replyCh, when set, receives the turn result synchronously (used by
	// SendToBot so gateway/CLI callers block until this exact turn finishes).
	replyCh chan turnResult
	// onDelta, when set, receives incremental assistant output while the
	// worker streams this turn (SendToBotStream). May be nil.
	onDelta StreamHandler
	// onToolEvent, when set, receives structured tool_start / tool_result
	// events parsed from the agent's inline stream markers, so SSE clients can
	// render live tool activity instead of a silent spinner. May be nil.
	onToolEvent func(map[string]interface{})
	// retried marks that this message already went through one automatic
	// retry (transient failure or context compaction), preventing infinite
	// retry loops within a single enqueued message.
	retried bool
	// RoomID, when set, runs this turn inside the named group chat session
	// (bot:<name>:room:<roomID>) instead of the canonical chat, and routes the
	// reply back to the room coordinator via replyCh. Used by SendToRoom.
	RoomID string
	// delegationChain is the ordered list of bots (canonical names) that this
	// turn is nested inside via synchronous delegate_task calls. It is used to
	// detect delegation cycles (A delegates to B, B delegates back to A) that
	// would otherwise deadlock both workers until the SendToBot timeout. Nil
	// for ordinary turns. Set by SendToBotDelegated.
	delegationChain []string
	// ContentParts carries multimodal input (images/attachments) for this
	// turn, already rehydrated into reference form by the caller. When set,
	// the turn runs through the agent's WithMedia entry points and the user
	// message is stored with these parts instead of plain text. May be nil.
	ContentParts []types.ContentPart
	// persistedParts is the lightweight on-disk form of ContentParts (inline
	// base64 replaced by upload refs). Applied to the turn's user message
	// right before the history is saved so bot.db stores refs, not payloads.
	persistedParts []types.ContentPart
	// cancelCh, when non-nil, is closed to abort this turn from the outside.
	// Room rounds use it so that stopping a round kills the member turn that
	// is currently in flight instead of abandoning it to burn its whole turn
	// budget in the background. Closing it only ever accelerates a turn that
	// would end anyway — the regular timeout still applies.
	cancelCh <-chan struct{}
}

// turnResult carries one completed agent turn to a synchronous caller.
type turnResult struct {
	Reply       string
	Err         error
	FailureCode FailureCode // machine-readable reason when Err != nil
}

// delegationChainCtxKey is the context key that carries the active synchronous
// delegation chain (ordered list of bot names) through an agent turn. It lets
// the delegate_task tool detect cycles before enqueueing a nested turn.
type delegationChainCtxKey struct{}

// delegationChainFromCtx returns the delegation chain carried by ctx, or nil
// when the turn is not nested inside any delegate_task call.
func delegationChainFromCtx(ctx context.Context) []string {
	if v, ok := ctx.Value(delegationChainCtxKey{}).([]string); ok {
		return v
	}
	return nil
}

// withDelegationChain returns a context carrying the given delegation chain.
func withDelegationChain(ctx context.Context, chain []string) context.Context {
	return context.WithValue(ctx, delegationChainCtxKey{}, chain)
}

// Manager runs all configured bots: it owns per-bot agents, persists their
// canonical chat sessions, processes inbound messages sequentially per bot,
// routes bot-to-bot DMs, and coordinates group chat rooms.
type Manager struct {
	mu       sync.Mutex
	store    *Store
	cfg      *config.Config
	sessions *sessionstore.Store
	routines map[string]*RoutineScheduler
	bots     map[string]*botRuntime
	rooms    map[string]*roomRuntime // room ID (lowercase) -> coordinator
	// routineMu serializes every routines-file read-modify-write cycle
	// (add/update/remove, plus the last_run/last_status write-back done by a
	// firing routine and by the worker when its turn finishes). Without it two
	// routines completing at the same moment interleave load -> mutate -> save
	// and silently clobber each other's status.
	//
	// Lock order: routineMu is always acquired BEFORE m.mu and never while m.mu
	// is held, so the two can never deadlock.
	routineMu sync.Mutex
	// cfgMu serializes every read-modify-write cycle over a bot's config file
	// (CreateBot, CloneBot, UpdateBot, SetBotActive, DeleteBot, RememberMemory).
	//
	// Two reasons it exists:
	//  1. Lost updates: two concurrent PUTs on the same bot both Load, both
	//     mutate their own copy, both Save — the second silently drops the
	//     first one's fields (including a pause the user just requested).
	//  2. remember_memory is called from agent turns: a room turn and the
	//     canonical turn (or two room agents) can append facts at the same
	//     moment and one Save would drop the other's fact.
	//
	// Lock order: cfgMu is acquired BEFORE m.mu and never while m.mu is held.
	cfgMu     sync.Mutex
	queueCond *sync.Cond
	// roomCond wakes the per-bot ROOM worker (see roomWorkerLoop). Rooms get
	// their own queue and worker so a coordinated round — minutes of serial
	// member turns — can no longer park a user's direct message behind it.
	roomCond *sync.Cond
	// roomMu serializes read-modify-write cycles over room config files
	// (CreateRoom/UpdateRoom/DeleteRoom). Two concurrent PATCHes both loaded
	// the same snapshot and saved it back, dropping one update.
	//
	// Lock order: roomMu is acquired BEFORE m.mu and never while m.mu is held.
	roomMu sync.Mutex
	// notesMu serializes read-modify-write cycles over room notes files.
	// Every member of a round may append a note, and two rooms can be active
	// at once, so "load -> append -> save" needs its own lock. It is
	// independent of roomMu (notes live in their own file and never touch the
	// room config), and must be acquired WITHOUT holding m.mu.
	notesMu sync.Mutex
	stopCh  chan struct{}
	rootCtx context.Context // lifecycle context passed to Start(); used by late-joined workers
	wg      sync.WaitGroup
	// stopping is set by Stop() before it waits for the worker WaitGroup. Once
	// true no new worker/coordinator goroutine may be spawned: a wg.Add racing
	// wg.Wait is undefined behaviour (and can panic with "WaitGroup is reused
	// before previous Wait has returned"). Guarded by mu.
	stopping bool

	// approvalMgr is the shared approval Manager built from the main config's
	// approval section; every bot agent is wired to it via
	// agent.WithApprovalManager. Nil (init failure) lets agents fall back to
	// the agent package's builtin default hook. Before this field existed, bot
	// agents ran on DefaultConfig (smart strategy) with no approval UI — every
	// write_file was fail-closed denied in the non-interactive server process
	// ("写入被拒绝" clarify loops).
	approvalMgr *approval.Manager

	// skillMgr is the single skills manager every bot agent registers its
	// skill tool against. It must be shared: skills.NewManager() creates
	// directories, scans the whole skill tree and starts three background
	// goroutines (effectiveness autosave/cleanup, trigger optimization, skill
	// evolution) that have no stop path of their own. Building one per agent —
	// which is what every UpdateBot / remember_memory / room-agent creation
	// did — leaked a fresh goroutine set each time and rescanned the disk on
	// the way. Owners: NewManager creates it, Stop closes it.
	skillMgr *skills.Manager
}

// botRuntime holds one bot's live agents plus its message queue. A bot has
// one canonical-chat agent (ag) and, when it participates in group chats, one
// dedicated agent per room (roomAgents) so room context never bleeds into the
// canonical conversation (and vice versa).
type botRuntime struct {
	cfg   *Config
	ag    *agent.Agent
	queue []pendingMessage

	// roomQueue holds group-chat member turns. It is drained by a SEPARATE
	// worker (roomWorkerLoop) so a room round — which can take minutes — never
	// blocks the bot's direct chat. Both workers run the same processMessage;
	// the agents are distinct (ag vs roomAgents[room]), so the two histories
	// stay independent. Guarded by m.mu.
	roomQueue []pendingMessage

	// lastActive is the Unix-seconds timestamp of the bot's most recent
	// completed turn (chat, DM, or routine). Guarded by m.mu. 0 = never.
	lastActive int64

	// roomAgents holds per-room agents keyed by room ID. Guarded by m.mu.
	roomAgents map[string]*agent.Agent

	// turnRunning is true while the worker is executing a message for this
	// bot (queued messages don't count). turnCancel cancels the in-flight
	// turn's context. turnRoomID carries the in-flight turn's room ID (empty
	// for the canonical chat) so GuideBot can tell a steer-able canonical
	// turn from a room turn. All guarded by m.mu; lets HTTP endpoints probe
	// and cancel a turn whose SSE connection is gone (mobile background
	// etc.).
	turnRunning bool
	turnCancel  context.CancelFunc
	turnRoomID  string

	// roomTurnRunning/roomTurnCancel mirror the pair above for the room
	// worker. Kept separate from turnRunning so CancelTurn (the direct-chat
	// stop button) can no longer kill a group-chat member turn, and so
	// GuideBot keeps seeing "no steerable canonical turn". Guarded by m.mu.
	roomTurnRunning bool
	roomTurnCancel  context.CancelFunc

	// workerWaiting is true while the queue worker is parked in queueCond.Wait()
	// — i.e. it has already seen the current queue contents. Guarded by m.mu.
	// Lets tests deterministically wait for "the worker has parked" before
	// enqueueing: without it a test that seeds the queue directly races the
	// worker's first pass (worker may pop the message first, turning the
	// "dropped while queued" scenario into an in-flight turn).
	workerWaiting bool
}

// NewManager creates a bot manager. Returns nil (no error) when no bots are defined.
//
// Bot sessions live in their own SQLite database (<magicHome>/bots.db) rather
// than in the server's shared session store: bot chats are a separate
// namespace from user sessions, and Stop() closes this database — sharing the
// server store would tear down the whole dashboard on shutdown.
func NewManager(cfg *config.Config) (*Manager, error) {
	if cfg == nil || !IsEnabled(cfg) {
		return nil, nil
	}

	magicHome := config.GetMagicHome()
	store, err := NewStore(magicHome)
	if err != nil {
		return nil, err
	}

	botDBPath := filepath.Join(magicHome, "bots.db")
	botSessions, err := sessionstore.NewStore(botDBPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open bots.db: %w", err)
	}

	m := &Manager{
		store:    store,
		cfg:      cfg,
		sessions: botSessions,
		routines: make(map[string]*RoutineScheduler),
		bots:     make(map[string]*botRuntime),
		rooms:    make(map[string]*roomRuntime),
		stopCh:   make(chan struct{}),
	}
	m.queueCond = sync.NewCond(&m.mu)
	m.roomCond = sync.NewCond(&m.mu)

	// Follow the same approval policy as web/CLI sessions (config approval
	// section). Nil on init failure → agents keep the builtin default hook.
	m.approvalMgr = approval.NewManagerFromAppConfigOrWarn(cfg.Approval, "BotMode")

	// One skills manager for the whole bot fleet (see the field comment).
	// Failure is non-fatal: bots then run without the skill tool, exactly as a
	// per-agent init failure did before.
	if skillMgr, err := skills.NewManager(); err == nil {
		m.skillMgr = skillMgr
	} else {
		log.Warnf("[BotMode] Failed to initialize skills manager: %v", err)
	}

	return m, nil
}

// IsEnabled reports whether Bot Mode is turned on in config.
// A missing bot_mode section falls back to the default (enabled).
func IsEnabled(cfg *config.Config) bool {
	if cfg.BotMode == nil {
		return config.DefaultBotModeConfig().Enabled
	}
	return cfg.BotMode.Enabled
}

// Start initializes all bots, registers routines, and launches worker goroutines.
func (m *Manager) Start(ctx context.Context) error {
	configs, err := m.store.List()
	if err != nil {
		return fmt.Errorf("failed to list bots: %w", err)
	}

	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return nil
	}
	m.rootCtx = ctx

	for _, bc := range configs {
		rt := &botRuntime{cfg: bc}
		m.bots[strings.ToLower(bc.Name)] = rt

		// Register this bot's enabled routines.
		sched := NewRoutineScheduler(m, bc)
		if err := sched.Start(ctx); err != nil {
			log.Warnf("[BotMode] Failed to start routines for %s: %v", bc.Name, err)
		} else {
			m.routines[strings.ToLower(bc.Name)] = sched
			if !bc.IsActive() {
				sched.Pause()
			}
		}
		log.Infof("[BotMode] Started bot %q (%s)", bc.Name, bc.Title)
	}

	// Launch one worker per bot so messages within a bot are serialized
	// (canonical chat is single-threaded), while different bots run concurrently.
	// wg.Add happens while mu is held so it can never race Stop()'s wg.Wait().
	// Room turns get a second, independent worker per bot: they must not
	// serialize behind (or block) the direct chat.
	for name := range m.bots {
		m.wg.Add(2)
		go m.workerLoop(ctx, name)
		go m.roomWorkerLoop(ctx, name)
	}
	m.mu.Unlock()

	// Bring persisted group chat rooms online.
	if rooms, err := m.store.ListRooms(); err == nil {
		for _, rc := range rooms {
			m.startRoomLocked(rc)
		}
		if len(rooms) > 0 {
			log.Infof("[BotMode] %d group chat room(s) online", len(rooms))
		}
	} else {
		log.Warnf("[BotMode] Failed to list rooms: %v", err)
	}

	count := len(m.bots)
	if count > 0 {
		log.Infof("[BotMode] Running with %d bot(s)", count)
	}
	return nil
}

// Stop gracefully shuts down all workers and routine schedulers.
func (m *Manager) Stop() {
	// Mark the manager as stopping BEFORE waking/waiting on the workers: any
	// concurrent CreateBot/CreateRoom must not add to m.wg after Wait started.
	m.mu.Lock()
	alreadyStopping := m.stopping
	m.stopping = true
	m.mu.Unlock()
	if alreadyStopping {
		return
	}

	close(m.stopCh)
	m.mu.Lock()
	m.queueCond.Broadcast()
	// Room workers park on their own condition variable; waking only the
	// direct-chat ones left them asleep forever and Stop() blocked in wg.Wait.
	m.roomCond.Broadcast()
	// Snapshot under the lock: UpdateBot/SetBotActive/DeleteBot may still be
	// running from an API handler and mutate this map concurrently.
	schedulers := make([]*RoutineScheduler, 0, len(m.routines))
	for _, sched := range m.routines {
		schedulers = append(schedulers, sched)
	}
	m.mu.Unlock()
	m.wg.Wait()

	for _, sched := range schedulers {
		if sched != nil {
			sched.Stop()
		}
	}

	// Close the session store so the SQLite file handle is released
	// (required for TempDir cleanup on Windows, where open files
	// cannot be removed).
	if m.sessions != nil {
		if err := m.sessions.Close(); err != nil {
			log.Infof("[BotMode] Failed to close session store: %v", err)
		}
	}
	// Last: the shared skills manager owns background goroutines (autosave,
	// trigger optimization, skill evolution). Nothing may register against it
	// after the workers are gone.
	if m.skillMgr != nil {
		m.skillMgr.Close()
	}
}

// ReloadConfig swaps in the updated global config so subsequent agent turns
// pick up new bot_mode settings (history window, max_turns, protocol
// injection) without a restart. Toggling bot_mode.enabled itself still
// requires a process restart: the manager is created/destroyed only at
// server start/stop.
func (m *Manager) ReloadConfig(cfg *config.Config) {
	if cfg == nil {
		return
	}
	m.mu.Lock()
	m.cfg = cfg
	m.mu.Unlock()
	log.Infof("[BotMode] Config reloaded (history_window=%d)", m.historyWindow())
}

// workerLoop drains one bot's direct-chat queue sequentially.
func (m *Manager) workerLoop(ctx context.Context, key string) {
	m.queueLoop(ctx, key, false)
}

// roomWorkerLoop drains one bot's group-chat queue. Rooms used to share the
// direct-chat queue, so a multi-minute coordinated round parked every DM and
// web-chat message behind it with no visible reason.
func (m *Manager) roomWorkerLoop(ctx context.Context, key string) {
	m.queueLoop(ctx, key, true)
}

// queueLoop is the shared drain loop for both queues. room selects which one.
// The two loops are deliberately separate: the agents they touch are
// different instances (canonical vs per-room), so their histories cannot
// interleave.
func (m *Manager) queueLoop(ctx context.Context, key string, room bool) {
	defer m.wg.Done()
	cond := m.queueCond
	if room {
		cond = m.roomCond
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		default:
		}

		m.mu.Lock()
		for {
			rt, ok := m.bots[key]
			if !ok {
				m.mu.Unlock()
				return
			}
			q := rt.queue
			if room {
				q = rt.roomQueue
			}
			if len(q) > 0 {
				break
			}
			// Re-check stop before sleeping again: Broadcast wakes us here
			// on shutdown, and without this check the worker would loop
			// straight back into Wait() and never observe stopCh.
			select {
			case <-ctx.Done():
				m.mu.Unlock()
				return
			case <-m.stopCh:
				m.mu.Unlock()
				return
			default:
			}
			if !room {
				m.bots[key].workerWaiting = true
			}
			cond.Wait()
			// Wait may return after DeleteBot removed the runtime; the map
			// lookup is then nil and a bare field write would panic.
			if rt := m.bots[key]; rt != nil && !room {
				rt.workerWaiting = false
			}
		}
		rt := m.bots[key]
		var msg pendingMessage
		if room {
			msg = rt.roomQueue[0]
			rt.roomQueue = rt.roomQueue[1:]
		} else {
			msg = rt.queue[0]
			rt.queue = rt.queue[1:]
		}
		// If the bot was paused (deactivated) while this message sat in the
		// queue, drop it rather than process it: a paused bot must not act on
		// new input. Notify a synchronous caller so it doesn't hang forever.
		if !rt.cfg.IsActive() {
			pausedName := rt.cfg.Name
			m.mu.Unlock()
			// Log it: dropping silently made "pause, resume" look like the bot
			// had swallowed every message it received while paused.
			log.Infof("[BotMode] Dropping queued message for paused bot %q (from=%q)", pausedName, msg.From)
			if msg.replyCh != nil {
				select {
				case msg.replyCh <- turnResult{Err: fmt.Errorf("bot %s is paused", pausedName)}:
				default:
				}
			}
			continue
		}
		m.mu.Unlock()

		m.processMessage(ctx, key, msg)
	}
}

// getOrCreateAgentLocked lazily builds a bot's agent for the given session
// context: roomID=="" selects the canonical chat, otherwise the group-chat
// session for that room. Caller must hold m.mu.
func (m *Manager) getOrCreateAgentLocked(rt *botRuntime, roomID string) (*agent.Agent, error) {
	if roomID != "" {
		if rt.roomAgents == nil {
			rt.roomAgents = make(map[string]*agent.Agent)
		}
		if a, ok := rt.roomAgents[roomID]; ok {
			return a, nil
		}
		ag, err := m.buildAgent(rt.cfg, RoomSessionID(rt.cfg.Name, roomID), roomID)
		if err != nil {
			return nil, err
		}
		rt.roomAgents[roomID] = ag
		return ag, nil
	}

	if rt.ag != nil {
		return rt.ag, nil
	}
	ag, err := m.buildAgent(rt.cfg, CanonicalSessionID(rt.cfg.Name), "")
	if err != nil {
		return nil, err
	}
	rt.ag = ag
	return ag, nil
}

// buildAgent constructs a fresh agent for one bot session, restoring its
// persisted history. roomID is empty for the canonical chat and the room ID
// for a group-chat agent. Caller must hold m.mu (buildBotSystemPrompt reads cfg).
func (m *Manager) buildAgent(bc *Config, sessionID, roomID string) (*agent.Agent, error) {
	prov, registry, err := buildBotDeps(m.cfg, bc, m.skillMgr)
	if err != nil {
		return nil, err
	}

	// Fleet messaging is a DIRECT-CHAT capability. Inside a room it is
	// actively harmful: the room log is the broadcast surface every member and
	// the human read, while message_agent/delegate_task move the conversation
	// into someone's private queue where nobody else can follow it (and
	// delegate_task blocks the target's queue, which may be running its own
	// room round). Rooms speak in the room.
	if roomID == "" {
		// Register the bot-to-bot messaging tool (message_agent), Hermes-style.
		registry.Register(newMessageAgentTool(m, bc.MentionTag()))
		// Register the bot-to-bot delegation tool for synchronous subtask hand-off.
		registry.Register(newDelegateTaskTool(m, bc.MentionTag()))
	}
	// Register the per-bot long-term memory tool so the bot can persist what
	// it learns into its own Memory block (Hermes' runtime MEMORY.md writes).
	registry.Register(newBotMemoryTool(m, bc.Name))

	systemPrompt := m.buildBotSystemPrompt(bc)

	// Restore history from the session store.
	history := m.loadHistory(sessionID)
	ag := agent.NewEnhancedAgent(prov, registry, getToolsSchema(registry), systemPrompt)
	// Wire the shared approval manager built from the main config so bot
	// sessions follow the user's approval strategy (e.g. auto). Without this
	// the agent keeps the builtin default hook (DefaultConfig → smart), and
	// since bot turns are non-interactive with no web approval UI, content
	// tools (write_file/file_edit/execute_code) were fail-closed denied every
	// time — the model then told the user "写入被拒绝" and looped on clarify.
	if m.approvalMgr != nil {
		ag.ApplyOption(agent.WithApprovalManager(m.approvalMgr))
		// Bot 是无人值守通道（没有审批 UI）：策略按 channel_overrides["bot"]
		// 解析，未配置时兜底 auto_narrow。
		ag.ApplyOption(agent.WithApprovalChannel(approval.ChannelBot))
		// 同理：bot 从守护进程里跑，stdin 可能恰好是终端但没人看得到提示。
		if ah := ag.GetApprovalHook(); ah != nil {
			ah.SetNonInteractive(true)
		}
	}
	// Bot mode uses a moderate tool-loop cap.  Bots are conversational
	// agents — a single user message typically needs 3–10 rounds of tool
	// calls.  A reasonable cap prevents runaway loops while allowing
	// complex multi-step tasks.
	const botMaxTurns = 15
	if m.cfg.Agent.MaxTurns > 0 {
		ag.ApplyOption(agent.WithMaxTurns(m.cfg.Agent.MaxTurns))
	} else {
		ag.ApplyOption(agent.WithMaxTurns(botMaxTurns))
	}
	if m.cfg.Agent.MaxIterations > 0 || m.cfg.Agent.MaxTokenBudget > 0 {
		ag.ApplyOption(agent.WithSteering(agent.SteeringConfig{
			MaxIterations:  m.cfg.Agent.MaxIterations,
			MaxTokenBudget: m.cfg.Agent.MaxTokenBudget,
		}))
	}
	// 上下文压缩阈值（0 = 内置默认）：与会话型 agent 一致，避免长任务因
	// 频繁压缩把刚读到的内容摘要掉而反复重读同一批文件。
	ag.ApplyOption(agent.WithCompression(m.cfg.Agent.CompressThresholdTokens, 0))
	ag.SetSession(sessionID)
	if len(history) > 0 {
		ag.SetHistory(history)
	}
	return ag, nil
}

// buildBotSystemPrompt assembles the persona prompt plus the optional
// fleet messaging protocol section. Caller must hold m.mu (it reads
// m.cfg.BotMode and the roster via rosterLocked).
//
// Injection is idempotent: if the persona already contains the protocol
// section (e.g. hand-written SOUL text or a bot created from a template
// that embeds it), we skip appending to avoid duplicated instructions.
func (m *Manager) buildBotSystemPrompt(cfg *Config) string {
	base := cfg.EffectiveSystemPrompt()
	inject := true // Default on, matching Hermes' agent.bot_mode_protocol default
	if m.cfg.BotMode != nil && m.cfg.BotMode.InjectBotProtocol != nil {
		inject = *m.cfg.BotMode.InjectBotProtocol
	}
	if !inject {
		return base
	}

	if strings.Contains(base, "BOT FLEET PROTOCOL") {
		return base // Already embedded; do not inject twice.
	}

	if roster := m.rosterLocked(); roster != "" {
		return base + fleetProtocol(roster)
	}
	return base
}

// fleetProtocol builds the bot-to-bot messaging protocol prompt section.
func fleetProtocol(teammates string) string {
	return fmt.Sprintf(`

BOT FLEET PROTOCOL:
- Teammate bots: %s
- To contact a teammate directly, call the message_agent tool with target=<tag> and your composed message. Replies arrive later as "reply from @<tag>: ..." user messages; treat them as that teammate speaking.
- Mention teammates by their tag when referring to them in your replies.
- Escalate judgment calls to the human with plain text addressed to @user - do not use message_agent for that.`, teammates)
}

// processMessage runs one agent turn and delivers the reply.
func (m *Manager) processMessage(ctx context.Context, key string, msg pendingMessage) {
	m.mu.Lock()
	rt, ok := m.bots[key]
	if !ok {
		m.mu.Unlock()
		return
	}
	ag, err := m.getOrCreateAgentLocked(rt, msg.RoomID)
	// Snapshot the config while the lock is held. UpdateBot/SetBotActive replace
	// rt.cfg on a live runtime, and everything below (name, mention tag, workdir,
	// session IDs) is read outside m.mu — reading rt.cfg there raced with those
	// writes for no benefit.
	bc := rt.cfg
	m.mu.Unlock()

	if err != nil {
		log.Errorf("[BotMode] Agent init failed for %s: %v", bc.Name, err)
		if msg.replyCh != nil {
			msg.replyCh <- turnResult{Err: err}
		}
		return
	}

	turnTimeout := m.turnTimeout()
	runCtx, cancel := context.WithTimeout(ctx, turnTimeout)
	defer cancel()
	if msg.cancelCh != nil {
		// External stop (a room round being aborted). Without this the turn
		// kept running to completion — minutes of LLM calls — even though its
		// coordinator had already moved on. No goroutine leak: the watcher
		// exits as soon as either side closes, and cancel is deferred above.
		watcherDone := make(chan struct{})
		defer close(watcherDone)
		go func() {
			select {
			case <-msg.cancelCh:
				cancel()
			case <-watcherDone:
			}
		}()
	}
	// Propagate the synchronous delegation chain (if any) into the turn
	// context so nested delegate_task calls can detect cycles.
	if msg.delegationChain != nil {
		runCtx = withDelegationChain(runCtx, msg.delegationChain)
	}
	// Inject the bot's isolated workdir into the turn context. Two reasons:
	// ① the approval hook's C2 scope check (isPathWithinWorkdir) needs it to
	//   recognize in-workdir writes and auto-approve them — without it the
	//   check always fails and every write_file demanded confirmation that a
	//   non-interactive bot session can never answer;
	// ② file/terminal tools resolve relative paths against the bot sandbox
	//   (<working_dir>/bots/<name>), matching the RegisterBotTools isolation
	//   design in buildBotDeps instead of falling back to the server cwd.
	runCtx = tool.WithWorkDir(runCtx, m.botWorkDir(bc))

	// Mark the bot as having a turn in flight so /running probes and
	// /cancel requests can observe and stop it even after the SSE client
	// disconnects (mobile browsers kill idle streams when backgrounded).
	//
	// Re-check that the bot is still registered: the message was popped
	// earlier and DeleteBot may have removed the runtime in the meantime.
	// Without this check the turn would run to completion for a bot that no
	// longer exists and would clobber the cancel DeleteBot just installed.
	m.mu.Lock()
	if cur, ok := m.bots[key]; !ok || cur != rt {
		m.mu.Unlock()
		log.Infof("[BotMode] Dropping turn for deleted bot %s", bc.Name)
		if msg.replyCh != nil {
			msg.replyCh <- turnResult{Err: fmt.Errorf("bot %s was deleted", bc.Name)}
		}
		return
	}
	// Room turns and direct-chat turns now run on separate workers, so their
	// in-flight state must not share one slot: a room member turn overwriting
	// rt.turnCancel is what let a DM's "stop" button cancel a group chat (and
	// what made CancelTurn see the wrong turn).
	if msg.RoomID != "" {
		rt.roomTurnRunning = true
		rt.roomTurnCancel = cancel
	} else {
		rt.turnRunning = true
		rt.turnCancel = cancel
		rt.turnRoomID = ""
	}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		if msg.RoomID != "" {
			rt.roomTurnRunning = false
			rt.roomTurnCancel = nil
		} else {
			rt.turnRunning = false
			rt.turnCancel = nil
			rt.turnRoomID = ""
		}
		m.mu.Unlock()
	}()

	// Room turns are stateless by design: a member's context for one turn is
	// the room log inside buildRoomPrompt plus its persona — exactly what the
	// coordinator hands it. Accumulating the log in the member's own session
	// made context grow as O(rounds²) (round 3's history carried three
	// increasingly long snapshots of the same log) and duplicated what the
	// next prompt already contains. The room log IS the group memory; the
	// member session keeps just this turn for debuggability.
	if msg.RoomID != "" {
		ag.SetHistory(nil)
	}

	// runTurn executes one agent turn (streaming or blocking) and returns the
	// full assistant text. Deltas are forwarded to msg.onDelta when set, and
	// tool activity is parsed out of the inline markers and forwarded to
	// msg.onToolEvent so streaming clients can show live tool calls.
	//
	// Multimodal turns (msg.ContentParts set — web bot chat with images) run
	// through the WithMedia entry points: the user message then carries
	// content parts instead of plain text, so msg.Text must ride along as a
	// text part (the caller guarantees it; RunConversation*WithMedia ignores
	// the plain-text input when parts are present). Only this turn's refs are
	// rehydrated into real bytes — historical images stay as lightweight refs
	// so the provider context doesn't replay every past image each turn.
	turnParts := msg.ContentParts
	if len(turnParts) > 0 {
		if rehydrated, changed := rehydrateBotMediaParts(turnParts); changed {
			turnParts = rehydrated
		}
	}
	runTurn := func(stream bool, forwardDeltas bool) (string, error) {
		if len(turnParts) > 0 {
			if !stream {
				return ag.RunConversationWithMedia(runCtx, msg.Text, turnParts)
			}
			var sb strings.Builder
			err := ag.RunConversationStreamWithMedia(runCtx, msg.Text, turnParts, func(content string, done bool) {
				if done || content == "" {
					return
				}
				// Internal protocol markers are never shown to users; tool markers
				// are parsed into structured events first (SSE tool activity).
				if forwardToolMarkers(content, msg.onToolEvent) {
					return
				}
				if isInternalMarker(content) {
					return
				}
				sb.WriteString(content)
				if forwardDeltas && msg.onDelta != nil {
					msg.onDelta(content, false)
				}
			})
			return sb.String(), err
		}
		if !stream {
			return ag.RunConversation(runCtx, msg.Text)
		}
		var sb strings.Builder
		err := ag.RunConversationStream(runCtx, msg.Text, func(content string, done bool) {
			if done || content == "" {
				return
			}
			// Internal protocol markers are never shown to users; tool markers
			// are parsed into structured events first (SSE tool activity).
			if forwardToolMarkers(content, msg.onToolEvent) {
				return
			}
			if isInternalMarker(content) {
				return
			}
			sb.WriteString(content)
			if forwardDeltas && msg.onDelta != nil {
				msg.onDelta(content, false)
			}
		})
		return sb.String(), err
	}

	streaming := msg.onDelta != nil
	reply, err := runTurn(streaming, true)
	if err != nil {
		cls := classifyFailure(err)
		log.Errorf("[BotMode] Bot %s turn failed: %v (code=%s)", bc.Name, err, cls.Code)

		// Automatic retry policy:
		//   - transient failures (rate limit, 5xx, offline, timeout) retry once;
		//   - context overflow compacts the history then retries once.
		//
		// Never retry once the turn's own context is finished: runCtx's
		// deadline IS the turn budget, so a retry cannot succeed — it only
		// re-appends this turn's user message (for multimodal turns: the full
		// prompt plus the base64 image) to the history and fails instantly.
		// A timed-out room member used to leave exactly that behind: a
		// duplicated user message that then rode along in every later turn of
		// that room.
		if !msg.retried && cls.Transient && runCtx.Err() == nil {
			msg.retried = true
			if cls.Code == FailureContextOverflow {
				compact := compactHistory(ag.GetHistory())
				ag.SetHistory(compact)
				log.Warnf("[BotMode] Bot %s context overflow: compacted history to %d messages, retrying", bc.Name, len(compact))
			} else {
				log.Warnf("[BotMode] Bot %s transient failure (%s): retrying once", bc.Name, cls.Code)
			}
			// On retry, don't re-forward deltas to the caller — the client
			// already saw the first attempt's partial stream and will get the
			// authoritative final text via replyCh.
			reply, err = runTurn(streaming, false)
			if err != nil {
				log.Errorf("[BotMode] Bot %s retry failed: %v", bc.Name, err)
			}
		}

		if err != nil {
			var failCode FailureCode
			reply, failCode = turnFailureReplyCoded(err, turnTimeout)
			err = &TurnError{Err: err, Code: failCode}
		}
	}

	// Persist the turn's session (canonical chat or room session).
	sessionID := CanonicalSessionID(bc.Name)
	if msg.RoomID != "" {
		sessionID = RoomSessionID(bc.Name, msg.RoomID)
	}
	// Multimodal turns: swap the live data-URL image parts of this turn's
	// user message back to their lightweight upload refs before the history
	// hits disk (bots.db would otherwise grow by megabytes of base64 per
	// image).
	//
	// The ref form must also stay in the in-memory agent history — that is
	// what makes "only the current turn's image is live, historical images
	// degrade to a one-line File: mention" true. Writing the trimmed slice
	// back only when the window truncated it left the base64 payload in
	// memory, so every later turn of the same agent re-sent the image (a room
	// agent serves every member turn of every round, which is what made
	// image-heavy rooms crawl).
	history := ag.GetHistory()
	// Stamp the sender identity onto this turn's user message. RunWithCortex
	// appends the message internally without From, so the persisted session
	// used to carry From="" — the dashboard then labelled EVERY user bubble
	// (relay DMs included) as a routine run ("定时任务"). msg.From is "user"
	// for human turns, "bot:<tag>" for bot-to-bot DMs and "" for routines.
	if msg.From != "" {
		for i := len(history) - 1; i >= 0; i-- {
			if history[i].Role == "user" {
				if history[i].From == "" {
					history[i].From = msg.From
				}
				break
			}
		}
	}
	if len(msg.persistedParts) > 0 {
		history = replaceLastUserParts(history, msg.persistedParts)
	}
	// Safety net: replaceLastUserParts only sees the LAST user message, so any
	// earlier inline image (a duplicate user append left by an aborted turn,
	// or a row written by an older build) would stay in bots.db and be
	// re-sent — base64 and all — on every single later turn of that session.
	// Degrade every remaining data-URL image to a text mention; the live copy
	// of this turn's image was already swapped to its ref form above.
	history, strippedInline := stripInlineImageData(history)
	trimmed, didTrim := m.saveHistory(sessionID, history)
	if didTrim || len(msg.persistedParts) > 0 || strippedInline {
		// Keep the live agent's in-memory history aligned with what was saved,
		// otherwise context grows unbounded even though disk stays trimmed.
		ag.SetHistory(trimmed)
	}

	// Reclaim guide messages this turn never consumed: the user steered while
	// the model was already generating its final answer, so no further LLM
	// call happened to drain the inbox (see internal/agent/guide.go). Requeue
	// them as ordinary user messages — they run as their own turn through the
	// normal queue, mirroring the web chat queue's reclaimLeftoverGuides.
	// Draining here is within the guide package's concurrency contract: this
	// is the turn's own worker goroutine, past the point where the turn could
	// ever consume them. Only the canonical chat accepts guides; room turns
	// drop any residue defensively so a stale guide can't leak into the next
	// room round.
	if msg.RoomID == "" {
		for _, it := range ag.DrainGuideItems() {
			text := strings.TrimSpace(it.Text)
			if text == "" {
				continue
			}
			log.Infof("[BotMode] Bot %s: reclaiming unconsumed guide as a new queued turn", bc.Name)
			_ = m.Enqueue(bc.Name, text, "user")
		}
	}

	// Mark the bot active (used for the "Active now" indicator). Counts every
	// completed turn regardless of success — a failed attempt is still work.
	m.mu.Lock()
	rt.lastActive = time.Now().Unix()
	m.mu.Unlock()

	// Write back routine last-run status when this turn came from a routine.
	if msg.RoutineID != "" {
		status := "success"
		if err != nil {
			status = "failed: " + err.Error()
		}
		m.recordRoutineResult(bc.Name, msg.RoutineID, status, reply)
	}

	// Deliver the result to a synchronous caller if one is waiting.
	if msg.replyCh != nil {
		code := FailureUnknown
		var te *TurnError
		if errors.As(err, &te) {
			code = te.Code
		}
		select {
		case msg.replyCh <- turnResult{Reply: reply, Err: err, FailureCode: code}:
		default:
		}
	}

	// Route the reply for async sources (bot DMs, routines). Room turns are
	// excluded: their result already went through replyCh above and the room
	// coordinator owns delivery.
	switch {
	case msg.RoomID != "":
		log.Debugf("[BotMode] Room %s turn finished for %s", msg.RoomID, bc.Name)
	case strings.HasPrefix(msg.From, "bot:"):
		// Bot-to-bot DM reply goes back to the sender's canonical chat queue.
		// From carries the sender's mention tag; resolve it back to the bot name
		// (the queue is keyed by name, which may differ from the tag).
		senderTag := strings.TrimPrefix(msg.From, "bot:")
		if senderCfg := m.FindByTag(senderTag); senderCfg != nil {
			log.Debugf("[BotMode] Bot %s -> %s", bc.Name, senderCfg.Name)
			// NOTE: avoid square brackets — this text reaches the LLM as a user
			// message and GLM mimics the bracket format. Use "reply from @tag:".
			_ = m.Enqueue(senderCfg.Name, fmt.Sprintf("reply from @%s: %s", bc.MentionTag(), reply), "bot:"+bc.MentionTag())
		} else {
			log.Warnf("[BotMode] Reply target bot %q no longer exists", senderTag)
		}
	case msg.From == "":
		// Routine output: log only (routines run headless).
		log.Debugf("[BotMode] Routine result for %s", bc.Name)
	default:
		// Human user turns are delivered via replyCh above.
		log.Debugf("[BotMode] Result for %s -> user", bc.Name)
	}
}

// runtimeByRefLocked resolves a bot by name OR @mention tag to its runtime and
// map key (the lowercased bot name). Caller must hold m.mu.
//
// Bots are keyed by lowercased Name, but the fleet-facing surface (delegate_task,
// message_agent, relay, CLI) addresses them by mention tag — and MentionTag
// rewrites "_" to "-". Looking a tag straight up in the map therefore missed
// every bot whose name contains an underscore ("research-bot" != "research_bot"),
// so delegating to such a bot failed with "bot not found" even though the tool
// description advertised the tag. Every message-delivery entry point resolves
// through here instead.
func (m *Manager) runtimeByRefLocked(ref string) (*botRuntime, string) {
	ref = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ref), "@")))
	if ref == "" {
		return nil, ""
	}
	if rt, ok := m.bots[ref]; ok {
		return rt, ref
	}
	if cfg := m.findByTagLocked(ref); cfg != nil {
		key := strings.ToLower(cfg.Name)
		if rt, ok := m.bots[key]; ok {
			return rt, key
		}
	}
	return nil, ""
}

// EnqueueMsg appends a pre-built message to a bot's queue. botName may be a bot
// name or its @mention tag.
//
// Room turns (msg.RoomID != "") go to the room queue, which a dedicated worker
// drains; everything else stays on the direct-chat queue. Same per-queue
// serialization, but a room round no longer blocks the human's DM.
func (m *Manager) EnqueueMsg(botName string, msg pendingMessage) error {
	m.mu.Lock()
	rt, _ := m.runtimeByRefLocked(botName)
	if rt == nil {
		m.mu.Unlock()
		return fmt.Errorf("bot not found: %s", botName)
	}
	room := msg.RoomID != ""
	if room {
		rt.roomQueue = append(rt.roomQueue, msg)
	} else {
		rt.queue = append(rt.queue, msg)
	}
	m.mu.Unlock()

	if room {
		m.roomCond.Broadcast()
	} else {
		m.queueCond.Broadcast()
	}
	return nil
}

// Enqueue adds an inbound message to a bot's processing queue.
// from identifies the source: "user", "bot:<tag>", or "" for routines.
func (m *Manager) Enqueue(botName, text, from string) error {
	return m.EnqueueMsg(botName, pendingMessage{Text: text, From: from, Timestamp: time.Now()})
}

// SendToBot delivers a user message to a bot's canonical chat and blocks
// until that turn completes. All turns (user, routine, bot-DM) are serialized
// through the same per-bot queue, so concurrent callers can't corrupt the
// shared conversation history.
func (m *Manager) SendToBot(botName, text string) (string, error) {
	return m.sendToBot(botName, text, nil)
}

// SendToBotDelegated is SendToBot for nested delegate_task turns. It records
// the active delegation chain so the target turn can refuse to delegate back
// into the chain and deadlock both workers.
func (m *Manager) SendToBotDelegated(botName, text string, chain []string) (string, error) {
	return m.sendToBot(botName, text, chain)
}

func (m *Manager) sendToBot(botName, text string, chain []string) (string, error) {
	m.mu.Lock()
	_, key := m.runtimeByRefLocked(botName)
	m.mu.Unlock()
	if key == "" {
		return "", fmt.Errorf("bot not found: %s", botName)
	}

	msg := pendingMessage{
		Text:            text,
		From:            "user",
		replyCh:         make(chan turnResult, 1),
		delegationChain: chain,
	}

	if err := m.EnqueueMsg(key, msg); err != nil {
		return "", err
	}
	return m.awaitReply(botName, msg)
}

// awaitReply blocks until the queued message's turn finishes, the manager shuts
// down, or the wait exceeds the per-turn budget plus slack.
//
// The bound matters for every caller that is not the worker: a message can sit
// behind earlier turns in the same bot's queue, so "the turn is capped at
// turnTimeout" alone does not bound the wait. Without a timeout the media
// entry points (enqueueAndAwait) left an HTTP handler blocked indefinitely when
// the bot was paused, deleted, or simply busy — the SSE client eventually gave
// up, the goroutine did not.
func (m *Manager) awaitReply(botName string, msg pendingMessage) (string, error) {
	timer := time.NewTimer(m.turnTimeout() + sendToBotTimeoutSlack)
	defer timer.Stop()
	select {
	case res := <-msg.replyCh:
		return res.Reply, res.Err
	case <-m.stopCh:
		return "", fmt.Errorf("bot manager shutting down")
	case <-timer.C:
		return "", fmt.Errorf("timed out waiting for bot %s to reply", botName)
	}
}

// StreamHandler receives incremental assistant output for one streaming turn.
type StreamHandler func(content string, done bool)

// SendToBotStream is the streaming variant of SendToBot: the turn still runs
// serialized on the bot's worker queue (same canonical session guarantees),
// but assistant deltas are forwarded to onDelta as they are generated.
// onDelta may be nil; the full reply is also returned when the turn ends.
func (m *Manager) SendToBotStream(botName, text string, onDelta StreamHandler) (string, error) {
	return m.SendToBotStreamEvents(botName, text, onDelta, nil)
}

// SendToBotStreamEvents is SendToBotStream with an additional onToolEvent
// callback that receives structured tool_start / tool_result events parsed
// from the agent stream, letting web clients render live tool activity.
func (m *Manager) SendToBotStreamEvents(botName, text string, onDelta StreamHandler, onToolEvent func(map[string]interface{})) (string, error) {
	m.mu.Lock()
	_, key := m.runtimeByRefLocked(botName)
	m.mu.Unlock()
	if key == "" {
		return "", fmt.Errorf("bot not found: %s", botName)
	}
	if onDelta == nil {
		// No callback: behave exactly like SendToBot.
		return m.SendToBot(botName, text)
	}

	msg := pendingMessage{
		Text:        text,
		From:        "user",
		replyCh:     make(chan turnResult, 1),
		onDelta:     onDelta,
		onToolEvent: onToolEvent,
	}

	if err := m.EnqueueMsg(key, msg); err != nil {
		return "", err
	}
	return m.awaitReply(botName, msg)
}

// SendToBotWithMedia is SendToBot for multimodal input: parts carries the
// user's message as content parts (a leading text part plus image/attachment
// parts, already stripped to upload refs by the caller), and persistedParts
// is the lightweight on-disk form applied when the history is saved.
func (m *Manager) SendToBotWithMedia(botName, text string, parts, persistedParts []types.ContentPart) (string, error) {
	m.mu.Lock()
	_, key := m.runtimeByRefLocked(botName)
	m.mu.Unlock()
	if key == "" {
		return "", fmt.Errorf("bot not found: %s", botName)
	}

	msg := pendingMessage{
		Text:           text,
		From:           "user",
		ContentParts:   parts,
		persistedParts: persistedParts,
		replyCh:        make(chan turnResult, 1),
	}
	return m.enqueueAndAwait(key, msg)
}

// SendToBotStreamWithMedia is SendToBotStream for multimodal input: same
// part semantics as SendToBotWithMedia, with assistant deltas streamed back
// through onDelta and structured tool activity through onToolEvent (either
// callback may be nil) as the turn runs.
func (m *Manager) SendToBotStreamWithMedia(botName, text string, parts, persistedParts []types.ContentPart, onDelta StreamHandler, onToolEvent func(map[string]interface{})) (string, error) {
	m.mu.Lock()
	_, key := m.runtimeByRefLocked(botName)
	m.mu.Unlock()
	if key == "" {
		return "", fmt.Errorf("bot not found: %s", botName)
	}
	if onDelta == nil {
		return m.SendToBotWithMedia(botName, text, parts, persistedParts)
	}

	msg := pendingMessage{
		Text:           text,
		From:           "user",
		ContentParts:   parts,
		persistedParts: persistedParts,
		replyCh:        make(chan turnResult, 1),
		onDelta:        onDelta,
		onToolEvent:    onToolEvent,
	}
	return m.enqueueAndAwait(key, msg)
}

// enqueueAndAwait queues msg on the bot's worker and blocks until the turn
// finishes (or the manager shuts down / the bounded wait expires). Shared tail
// of the SendToBot* family.
func (m *Manager) enqueueAndAwait(key string, msg pendingMessage) (string, error) {
	if err := m.EnqueueMsg(key, msg); err != nil {
		return "", err
	}
	return m.awaitReply(key, msg)
}

// IsBusy reports whether the bot has a turn in flight or queued. Used by the
// server's GET /api/bots/{name}/running probe so a client whose SSE stream
// died (mobile background) can poll until the turn completes.
func (m *Manager) IsBusy(botName string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt, _ := m.runtimeByRefLocked(botName)
	if rt == nil {
		return false
	}
	return rt.turnRunning || len(rt.queue) > 0 || rt.roomTurnRunning || len(rt.roomQueue) > 0
}

// GuideBot injects a steering message into the bot's in-flight canonical-chat
// turn (agent guide mechanism, internal/agent/guide.go). The turn goroutine
// drains the guide before its next LLM call and merges it into the history,
// so the model adjusts direction mid-turn without the generation being
// interrupted or the message being queued behind the running one.
//
// Returns true when the guide was injected. Returns false (nil error) when no
// canonical turn is currently running — the caller should fall back to a
// regular send. Room turns are deliberately not steer-able (the guide would
// otherwise land in the idle canonical agent's inbox and leak into whatever
// the bot chats next): GuideBot checks the in-flight turn's room ID and
// declines when the bot is busy with a room round.
func (m *Manager) GuideBot(botName, text string) (bool, error) {
	m.mu.Lock()
	rt, _ := m.runtimeByRefLocked(botName)
	if rt == nil {
		m.mu.Unlock()
		return false, fmt.Errorf("bot not found: %s", botName)
	}
	// turnRunning implies rt.ag is already built: processMessage creates the
	// agent (getOrCreateAgentLocked) before flipping turnRunning, both under
	// m.mu. Reading the pointer here under the same lock is race-free.
	ag := rt.ag
	steerable := rt.turnRunning && rt.turnRoomID == ""
	m.mu.Unlock()
	if !steerable || ag == nil {
		return false, nil
	}
	// InjectGuide is thread-safe and non-blocking; blank text is a no-op.
	ag.InjectGuide("", text)
	return true, nil
}

// CancelTurn cancels the bot's in-flight DIRECT-CHAT turn, if any. Returns
// true when a running turn was actually canceled. Queued (not yet started)
// messages are not affected — they have no cancellable context yet.
//
// Room turns are deliberately out of reach: their lifetime is owned by the
// room's StopRoomRound (rt.roomTurnCancel), and a DM stop button killing a
// group-chat member turn used to leave the room waiting on a reply that was
// cancelled elsewhere.
func (m *Manager) CancelTurn(botName string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt, _ := m.runtimeByRefLocked(botName)
	if rt == nil || rt.turnCancel == nil {
		return false
	}
	cancel := rt.turnCancel
	rt.turnCancel = nil
	rt.turnRunning = false
	cancel()
	return true
}

// SendMessageAgent implements fire-and-forget bot-to-bot messaging
// (the message_agent tool backend).
func (m *Manager) SendMessageAgent(senderTag, targetTag, message string) error {
	target := m.FindByTag(targetTag)
	if target == nil {
		return fmt.Errorf("unknown agent %q; available tags: %s", targetTag, m.TagList())
	}
	return m.Enqueue(target.Name, message, "bot:"+senderTag)
}

// HasBot reports whether a bot with the given name/tag exists.
// Used as the resolver callback for mention parsing.
func (m *Manager) HasBot(tag string) bool {
	return m.FindByTag(tag) != nil
}

// FindByTag resolves a bot by its mention tag or exact name.
func (m *Manager) FindByTag(tag string) *Config {
	tag = strings.ToLower(strings.TrimPrefix(tag, "@"))
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.findByTagLocked(tag)
}

// findByTagLocked is the unlocked variant; caller must hold m.mu.
func (m *Manager) findByTagLocked(tag string) *Config {
	if rt, ok := m.bots[tag]; ok {
		return rt.cfg
	}
	for _, rt := range m.bots {
		if rt.cfg.MentionTag() == tag {
			return rt.cfg
		}
	}
	return nil
}

// TagList returns all mention tags, comma-separated (for tool errors/prompts).
func (m *Manager) TagList() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tagListLocked()
}

// tagListLocked is the unlocked variant; caller must hold m.mu.
func (m *Manager) tagListLocked() string {
	var tags []string
	for _, rt := range m.bots {
		tags = append(tags, "@"+rt.cfg.MentionTag())
	}
	sort.Strings(tags) // map iteration is randomized; keep the tag list stable
	return strings.Join(tags, ", ")
}

// rosterLocked returns the human-readable teammate roster with roles, e.g.
// "@researcher (Research Assistant), @coder (Coding Bot)". Caller must hold
// m.mu. Bots without a Title fall back to their tag only.
func (m *Manager) rosterLocked() string {
	var entries []string
	for _, rt := range m.bots {
		entry := "@" + rt.cfg.MentionTag()
		if rt.cfg.Title != "" && !strings.EqualFold(rt.cfg.Title, rt.cfg.Name) {
			entry += " (" + rt.cfg.Title + ")"
		}
		entries = append(entries, entry)
	}
	sort.Strings(entries)
	return strings.Join(entries, ", ")
}

// Roster returns the public roster string (role-aware teammate list) for
// tool descriptions and CLI output.
func (m *Manager) Roster() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rosterLocked()
}

// List returns all bot configs, sorted by name (case-insensitive).
//
// The bots live in a map, whose iteration order is randomized by the Go
// runtime on every range. List() feeds GET /api/bots (dashboard) and
// GET /api/relay/v1/bots (cross-machine peer listing), so without an explicit
// sort every refresh shuffled the visible bot order. Sorting here keeps every
// consumer stable with one guarantee instead of pushing the burden onto each
// caller.
func (m *Manager) List() []*Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Config, 0, len(m.bots))
	for _, rt := range m.bots {
		out = append(out, rt.cfg)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

// CanonicalSessionID returns the persistent session ID for a bot's canonical chat.
func CanonicalSessionID(name string) string {
	return fmt.Sprintf("bot:%s:chat", strings.ToLower(name))
}

// RoomSessionID returns the persistent session ID for one bot inside a group
// chat room (Hermes' "Group: <name>" persistence, namespaced per bot so each
// member keeps its own room memory).
func RoomSessionID(name, roomID string) string {
	return fmt.Sprintf("bot:%s:room:%s", strings.ToLower(name), strings.ToLower(roomID))
}

// loadHistory restores persisted session messages as provider messages.
func (m *Manager) loadHistory(sessionID string) []provider.Message {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sess, err := m.sessions.LoadSession(ctx, sessionID)
	if err != nil || sess == nil {
		return nil
	}
	out := make([]provider.Message, 0, len(sess.Messages))
	for _, msg := range sess.Messages {
		out = append(out, provider.Message{
			Role:       msg.Role,
			Content:    msg.Content,
			ToolCalls:  msg.ToolCalls,
			ToolCallID: msg.ToolCallID,
			// Multimodal user messages persist as lightweight upload refs
			// (file parts, no inline base64) — map them through so the
			// provider can mention past attachments and the current-turn
			// rehydrate can restore bytes for the message being answered.
			ContentParts: msg.ContentParts,
		})
	}
	// Sanitize: drop orphaned tool messages that have no preceding assistant
	// message with matching tool_calls. This can happen if older sessions were
	// saved with a loadHistory that dropped ToolCalls/ToolCallID fields.
	out = sanitizeBotHistory(out)
	return out
}

// sanitizeBotHistory removes orphaned tool messages from bot chat history.
func sanitizeBotHistory(history []provider.Message) []provider.Message {
	cleaned := make([]provider.Message, 0, len(history))
	for _, msg := range history {
		if msg.Role == "tool" {
			hasCaller := false
			// Walk backwards over the messages KEPT SO FAR. cleaned is shorter
			// than history whenever an earlier orphan was dropped, so indexing
			// it with the history index (i-1) reads past the end and panics —
			// that is a real production crash (index out of range [9] with
			// length 9) as soon as one droppable tool message precedes another.
			for j := len(cleaned) - 1; j >= 0; j-- {
				if cleaned[j].Role == "assistant" && len(cleaned[j].ToolCalls) > 0 {
					for _, tc := range cleaned[j].ToolCalls {
						if tc.ID == msg.ToolCallID {
							hasCaller = true
							break
						}
					}
				}
				if hasCaller {
					break
				}
				// Don't look past another tool or user message boundary
				if cleaned[j].Role == "user" {
					break
				}
			}
			if !hasCaller {
				log.Warnf("[BotMode] Dropping orphaned tool message from history (tool_call_id=%s)", msg.ToolCallID)
				continue
			}
		}
		cleaned = append(cleaned, msg)
	}
	return cleaned
}

// defaultHistoryWindow is the fallback cap for canonical chat length when
// bot_mode.history_window is unset.
const defaultHistoryWindow = 200

// defaultTurnTimeout bounds a single bot turn when bot_mode.turn_timeout_minutes
// is unset.
//
// 它必须与 agent（web 聊天）的回合时限是**同一个数**：同一个 agent 在
// Telegram 与网页里跑，凭什么因为入口不同就被提前 6 倍时间截断？此前这里是
// 硬编码的 5 分钟，而 pkg/config / server 兜底都是 30 分钟，于是 bot 侧的长任务
// 总在 5 分钟处收到 "deadline approaching"，与网页端表现不一致且没有任何解释。
// 群聊整轮另有 roomRoundBudget（30 分钟）兜住成员之和，不会被这次放宽拖长。
const defaultTurnTimeout = time.Duration(config.DefaultTurnTimeoutMinutes) * time.Minute

// historyWindow returns the configured canonical-chat message cap (min 20).
//
// It takes m.mu because ReloadConfig swaps m.cfg on a live manager; reading it
// unlocked raced with the hot reload (-race). Must NOT be called while holding
// m.mu.
func (m *Manager) historyWindow() int {
	m.mu.Lock()
	var w int
	if m.cfg != nil && m.cfg.BotMode != nil {
		w = m.cfg.BotMode.HistoryWindow
	}
	m.mu.Unlock()

	if w <= 0 {
		w = defaultHistoryWindow
	}
	if w < 20 {
		w = 20
	}
	return w
}

// turnTimeout returns the configured per-turn deadline (bot_mode.turn_timeout_minutes).
// Must NOT be called while holding m.mu.
func (m *Manager) turnTimeout() time.Duration {
	m.mu.Lock()
	var minutes int
	if m.cfg != nil && m.cfg.BotMode != nil {
		minutes = m.cfg.BotMode.TurnTimeoutMinutes
	}
	m.mu.Unlock()

	if minutes > 0 {
		return time.Duration(minutes) * time.Minute
	}
	return defaultTurnTimeout
}

// botWorkDir resolves a bot's isolated sandbox directory from the live config
// snapshot. Must NOT be called while holding m.mu.
func (m *Manager) botWorkDir(bc *Config) string {
	m.mu.Lock()
	cfg := m.cfg
	m.mu.Unlock()
	return botWorkDirFor(cfg, bc)
}

// BotWorkDir resolves a bot's isolated working directory by name, for callers
// outside the package (the web server materializes uploaded attachments there
// so the bot's sandboxed file tools can read them). Returns "" when the bot
// does not exist.
func (m *Manager) BotWorkDir(name string) string {
	cfg, err := m.store.Load(name)
	if err != nil || cfg == nil {
		return ""
	}
	return m.botWorkDir(cfg)
}

// truncateHistoryAtTurnBoundary trims a provider-message history to at most
// window messages, cutting back whole turns (a turn starts at a "user"
// message and includes everything before the next "user" message) so tool
// calls/results are never separated from their prompt. The system prompt
// entry (leading "system" roles) is always preserved. Returns the possibly-
// unmodified slice and whether any trim happened.
func truncateHistoryAtTurnBoundary(history []provider.Message, window int) ([]provider.Message, bool) {
	if window <= 0 || len(history) <= window {
		return history, false
	}
	// Keep the leading system prompt(s).
	start := 0
	for start < len(history) && history[start].Role == "system" {
		start++
	}
	// Drop whole turns from the front until we fit in the window.
	for len(history)-start > window && start < len(history) {
		if history[start].Role != "user" {
			// Orphaned tool/result entry without a leading user message.
			start++
			continue
		}
		end := start + 1
		for end < len(history) && history[end].Role != "user" {
			end++
		}
		if len(history)-end == 0 {
			break // Would erase the entire conversation; keep as-is.
		}
		start = end
	}
	if start >= len(history) || len(history)-start > window {
		return history, false
	}
	return history[start:], true
}

// saveHistory persists a session (canonical chat or room session), skipping
// the system prompt entry (rebuilt fresh each launch). The stored history is
// capped by the configured history window so long-running bots don't grow
// without bound; trimming happens on user-turn boundaries only.
// Returns the (possibly trimmed) history and whether a trim happened, so the
// caller can keep its live agent's in-memory history aligned with disk.
func (m *Manager) saveHistory(sessionID string, history []provider.Message) ([]provider.Message, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	trimmed, didTrim := truncateHistoryAtTurnBoundary(history, m.historyWindow())

	sess := &sessionstore.Session{
		ID:       sessionID,
		Name:     "Bot Chat: " + sessionID,
		Profile:  sessionID,
		Platform: "bot",
		Messages: make([]types.Message, 0, len(trimmed)),
	}
	for _, msg := range trimmed {
		sess.Messages = append(sess.Messages, msg)
	}
	if err := m.sessions.SaveSession(ctx, sess); err != nil {
		log.Warnf("[BotMode] Failed to persist chat %s: %v", sessionID, err)
	}
	return trimmed, didTrim
}

// --- Dynamic lifecycle management (used by the Web dashboard API) ---

// ClearHistory wipes a bot's canonical conversation: the persisted session
// is deleted and any live in-memory agent history is reset so subsequent
// turns start fresh. Persona/system prompt are kept — only chat turns go.
func (m *Manager) ClearHistory(name string) error {
	if _, err := m.GetBot(name); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sessID := CanonicalSessionID(name)
	if err := m.sessions.DeleteSession(ctx, sessID); err != nil {
		// Missing session is fine (nothing to clear); anything else we log
		// but still reset the live agent below.
		log.Warnf("[BotMode] Failed to delete session %s for %s: %v", sessID, name, err)
	}

	key := strings.ToLower(name)
	m.mu.Lock()
	if rt, ok := m.bots[key]; ok && rt != nil && rt.ag != nil {
		rt.ag.SetHistory(nil)
	}
	m.mu.Unlock()

	log.Infof("[BotMode] Cleared canonical chat for bot %q", name)
	return nil
}

// RunRoutineNow triggers an immediate one-off execution of a routine,
// bypassing its cron schedule. Returns an error when the bot or routine
// does not exist. The run itself happens asynchronously (same path as a
// scheduled firing), updating last_run/last_status on completion.
func (m *Manager) RunRoutineNow(botName, routineIDOrName string) error {
	routines, err := m.ListRoutines(botName)
	if err != nil {
		return err
	}
	var target *RoutineConfig
	for _, rt := range routines {
		if rt.ID == routineIDOrName || strings.EqualFold(rt.Name, routineIDOrName) {
			target = rt
			break
		}
	}
	if target == nil {
		return fmt.Errorf("routine not found: %s", routineIDOrName)
	}
	if !target.Enabled {
		return fmt.Errorf("routine %q is disabled; enable it first", target.Name)
	}

	m.mu.Lock()
	sched := m.routines[strings.ToLower(botName)]
	m.mu.Unlock()
	if sched == nil {
		return fmt.Errorf("bot %q is not running", botName)
	}

	go sched.runRoutine(target.ID)
	return nil
}

// CreateBot persists a new bot config and, when the manager is running,
// brings it online immediately (worker + routine scheduler).
func (m *Manager) CreateBot(cfg *Config) error {
	if cfg == nil {
		return fmt.Errorf("bot config is required")
	}
	if err := ValidateName(cfg.Name); err != nil {
		return err
	}
	// Serialize the exists-check + save so two concurrent creates cannot both
	// pass the check and write over each other.
	m.cfgMu.Lock()
	defer m.cfgMu.Unlock()
	if existing, err := m.store.Load(cfg.Name); err == nil && existing != nil {
		return fmt.Errorf("bot %q already exists", cfg.Name)
	}
	now := time.Now().Unix()
	cfg.CreatedAt = now
	cfg.UpdatedAt = now
	if err := m.store.Save(cfg); err != nil {
		return fmt.Errorf("failed to save bot: %w", err)
	}
	m.startBotLocked(cfg)
	return nil
}

// CloneBot duplicates an existing bot's full profile (persona, model pin,
// tools/skills allowlists, memory, avatar, env) under a new name with a fresh
// identity and empty chat history. Routines are NOT copied: a clone starts
// clean. The clone comes online immediately when the manager is running.
func (m *Manager) CloneBot(name, newName string) (*Config, error) {
	// Same exists-check + save serialization as CreateBot.
	m.cfgMu.Lock()
	defer m.cfgMu.Unlock()
	src, err := m.store.Load(name)
	if err != nil {
		return nil, fmt.Errorf("bot not found: %s", name)
	}
	if err := ValidateName(newName); err != nil {
		return nil, err
	}
	if existing, err := m.store.Load(newName); err == nil && existing != nil {
		return nil, fmt.Errorf("bot %q already exists", newName)
	}
	if strings.EqualFold(src.Name, newName) {
		return nil, fmt.Errorf("new name must differ from the source bot")
	}

	clone := *src // shallow copy; deep-copy the slice/map fields below
	clone.Name = newName
	clone.Tools = append([]string(nil), src.Tools...)
	clone.Skills = append([]string(nil), src.Skills...)
	if src.Env != nil {
		clone.Env = make(map[string]string, len(src.Env))
		for k, v := range src.Env {
			clone.Env[k] = v
		}
	}
	now := time.Now().Unix()
	clone.CreatedAt = now
	clone.UpdatedAt = now

	if err := m.store.Save(&clone); err != nil {
		return nil, fmt.Errorf("failed to save cloned bot: %w", err)
	}
	m.startBotLocked(&clone)
	log.Infof("[BotMode] Cloned bot %q -> %q", name, newName)
	return &clone, nil
}

// UpdateBot applies partial updates to an existing bot and hot-reloads its
// runtime (agent + routine scheduler) without dropping queued messages.
func (m *Manager) UpdateBot(name string, mutate func(*Config)) (*Config, error) {
	// Serialize load-modify-save: two concurrent updates (e.g. a settings PUT
	// racing a pause) would otherwise each save their own copy and silently
	// drop the other's change.
	m.cfgMu.Lock()
	defer m.cfgMu.Unlock()
	cfg, err := m.store.Load(name)
	if err != nil {
		return nil, fmt.Errorf("bot not found: %s", name)
	}
	mutate(cfg)
	if cfg.Name != name {
		// Renames are not supported: mention tags and session IDs key off Name.
		return nil, fmt.Errorf("renaming bots is not supported")
	}
	if err := m.store.Save(cfg); err != nil {
		return nil, fmt.Errorf("failed to save bot: %w", err)
	}

	key := strings.ToLower(name)
	m.mu.Lock()
	defer m.mu.Unlock()

	rt, ok := m.bots[key]
	if ok {
		// Reset cached agents so the next turn picks up new persona/model.
		// This includes per-room agents: group chat turns must reflect the
		// updated config too, not just the canonical chat.
		rt.cfg = cfg
		rt.ag = nil
		rt.roomAgents = nil
	}
	if sched, ok2 := m.routines[key]; ok2 && sched != nil {
		sched.Stop()
		delete(m.routines, key)
	}
	if ok {
		sched := NewRoutineScheduler(m, cfg)
		if err := sched.Start(m.rootCtxOrBackground()); err != nil {
			log.Warnf("[BotMode] Failed to restart routines for %s: %v", name, err)
		} else {
			m.routines[key] = sched
		}
	}
	return cfg, nil
}

// SetBotActive pauses (active=false) or resumes (active=true) a bot without
// deleting it. When paused, the bot stops processing new messages and its
// routine schedule is suspended; the worker stays alive so it can be resumed
// instantly. Persists the change and hot-reloads the runtime.
func (m *Manager) SetBotActive(name string, active bool) (*Config, error) {
	// Same load-modify-save serialization as UpdateBot: a pause must not be
	// overwritten by a settings save that read the config a moment earlier.
	m.cfgMu.Lock()
	defer m.cfgMu.Unlock()
	cfg, err := m.store.Load(name)
	if err != nil {
		return nil, fmt.Errorf("bot not found: %s", name)
	}
	if cfg.IsActive() == active {
		return cfg, nil // no-op
	}

	t := active
	cfg.Active = &t
	if active {
		cfg.Status = StatusActive
	} else {
		cfg.Status = StatusPaused
	}
	if err := m.store.Save(cfg); err != nil {
		return nil, fmt.Errorf("failed to save bot: %w", err)
	}

	key := strings.ToLower(name)
	m.mu.Lock()
	if rt, ok := m.bots[key]; ok {
		rt.cfg = cfg
	}
	if sched, ok2 := m.routines[key]; ok2 && sched != nil {
		if active {
			sched.Resume()
		} else {
			sched.Pause()
		}
	}
	m.mu.Unlock()

	m.queueCond.Broadcast() // wake worker so it re-checks active state
	m.roomCond.Broadcast()
	log.Infof("[BotMode] Bot %q %s", name, map[bool]string{true: "activated", false: "paused"}[active])
	return cfg, nil
}

// DeleteBot removes a bot's config and stops its runtime. Its canonical chat
// session is kept on disk for audit/history purposes.
func (m *Manager) DeleteBot(name string) error {
	// Serialize with the other config writers so a concurrent UpdateBot cannot
	// re-create the file between the load and the delete.
	m.cfgMu.Lock()
	defer m.cfgMu.Unlock()
	cfg, err := m.store.Load(name)
	if err != nil {
		return fmt.Errorf("bot not found: %s", name)
	}

	key := strings.ToLower(cfg.Name)
	m.mu.Lock()
	if sched, ok := m.routines[key]; ok && sched != nil {
		sched.Stop()
		delete(m.routines, key)
	}
	var dropped []pendingMessage
	if rt, ok := m.bots[key]; ok {
		// Drop any pending messages so the worker exits promptly, and abort the
		// turn that is currently in flight. Without the cancel the deleted bot
		// kept running to completion — burning tokens and writing history for a
		// bot that no longer exists. Both queues and both turn slots are
		// drained: room turns run on their own worker now.
		dropped = rt.queue
		dropped = append(dropped, rt.roomQueue...)
		rt.queue = nil
		rt.roomQueue = nil
		if rt.turnCancel != nil {
			rt.turnCancel()
			rt.turnCancel = nil
		}
		if rt.roomTurnCancel != nil {
			rt.roomTurnCancel()
			rt.roomTurnCancel = nil
		}
		rt.turnRunning = false
		rt.roomTurnRunning = false
		delete(m.bots, key)
	}
	m.mu.Unlock()

	// Every queued message may have a synchronous caller blocked on its
	// replyCh (web chat, relay DM, delegate_task, a room round). Dropping the
	// slice without answering left those callers waiting forever: the media
	// paths (enqueueAndAwait) have no wait timeout of their own, so a DeleteBot
	// during a busy queue hung the HTTP request until the client gave up.
	for _, msg := range dropped {
		if msg.replyCh == nil {
			continue
		}
		select {
		case msg.replyCh <- turnResult{Err: fmt.Errorf("bot %s was deleted", cfg.Name)}:
		default:
		}
	}

	m.queueCond.Broadcast()
	m.roomCond.Broadcast()

	if err := m.store.Delete(cfg.Name); err != nil {
		return fmt.Errorf("failed to delete bot: %w", err)
	}

	// 从所有群聊的成员表里移除这个 bot：运行时虽然会跳过不存在的成员，
	// 但房间头部、成员 chips 和协调员提示词都会照着 Members 显示/播报，
	// 用户会一直看到一个"幽灵成员"。房间人数掉到下限以下时保留房间
	// （剩余成员仍可对话），补人或删除交给用户在编辑器里做。
	m.purgeBotFromRooms(key, cfg.Name)
	return nil
}

// purgeBotFromRooms removes botKey from every room's member list and hot-reloads
// the affected coordinators. Called with cfgMu held (DeleteBot); takes m.mu
// only briefly, preserving the cfgMu → m.mu ordering used everywhere else.
func (m *Manager) purgeBotFromRooms(botKey, botName string) {
	rooms, err := m.store.ListRooms()
	if err != nil {
		log.Warnf("[BotMode] Failed to list rooms while purging bot %s: %v", botName, err)
		return
	}
	for _, room := range rooms {
		filtered := make([]string, 0, len(room.Members))
		changed := false
		for _, mem := range room.Members {
			if strings.ToLower(mem) == botKey {
				changed = true
				continue
			}
			filtered = append(filtered, mem)
		}
		if !changed {
			continue
		}
		room.Members = filtered
		room.UpdatedAt = time.Now().Unix()
		if err := m.store.SaveRoom(room); err != nil {
			// 运行时会跳过不存在的成员，写失败只影响显示，不致命。
			log.Warnf("[BotMode] Failed to purge deleted bot %s from room %s: %v", botName, room.Name, err)
			continue
		}
		// Hot-reload: stop the old coordinator so the new member list takes
		// effect immediately (same pattern as UpdateRoom).
		m.mu.Lock()
		if rt, ok := m.rooms[strings.ToLower(room.ID)]; ok {
			cancelRoomRoundLocked(rt)
			close(rt.stopCh)
			delete(m.rooms, strings.ToLower(room.ID))
		}
		m.mu.Unlock()
		m.startRoomLocked(room)
		log.Infof("[BotMode] Removed deleted bot %s from room %q", botName, room.Name)
	}
}

// GetBot loads one bot's config from disk.
func (m *Manager) GetBot(name string) (*Config, error) {
	return m.store.Load(name)
}

// RuntimeStatus reports live state for one bot (zero-value if not running).
func (m *Manager) RuntimeStatus(botName string) RuntimeState {
	state := RuntimeState{Name: botName, SessionID: CanonicalSessionID(botName)}

	m.mu.Lock()
	rt, _ := m.runtimeByRefLocked(botName)
	var liveAgent *agent.Agent
	if rt != nil {
		state.QueueDepth = len(rt.queue)
		state.LastActiveUnix = rt.lastActive
		state.Active = rt.cfg.IsActive()
		if state.Active {
			state.Status = StatusActive
		} else {
			state.Status = StatusPaused
		}
		// Routines are stored under the bot's ORIGINAL name, not the lowercase
		// map key: routinesPath() derives the filename from Config.Name. Looking
		// them up with the lowercased key made ActiveRoutines read 0 for every
		// bot whose name contains an uppercase letter.
		botName = rt.cfg.Name
		state.Name = rt.cfg.Name
		state.SessionID = CanonicalSessionID(rt.cfg.Name)
		liveAgent = rt.ag
	}
	m.mu.Unlock()

	// Disk read outside the lock: this used to run while holding m.mu, blocking
	// every worker/API call behind a file read.
	if routines, err := m.store.LoadRoutines(botName); err == nil {
		for _, r := range routines {
			if r.Enabled {
				state.ActiveRoutines++
			}
		}
	}

	// Live history first. A running bot's agent already holds every message, so
	// the dashboard no longer re-reads and re-decodes the whole session row
	// (messages JSON included, up to the 200-message window) on every list
	// refresh just to render one preview line. The disk path stays as the
	// fallback for bots that have not run a turn since the process started.
	if liveAgent != nil {
		history := liveAgent.GetHistory()
		state.HistoryLength = len(history)
		if text, ts, ok := lastChatPreview(history); ok {
			state.LastMessage = truncateString(text, 120)
			state.LastMessageUnix = ts
		}
	} else if sess, err := m.loadSessionForPreview(CanonicalSessionID(strings.ToLower(botName))); err == nil && sess != nil {
		for i := len(sess.Messages) - 1; i >= 0; i-- {
			msg := sess.Messages[i]
			if (msg.Role != "user" && msg.Role != "assistant") || strings.TrimSpace(msg.Content) == "" {
				continue
			}
			state.LastMessage = truncateString(strings.TrimSpace(msg.Content), 120)
			if !msg.Timestamp.IsZero() {
				state.LastMessageUnix = msg.Timestamp.Unix()
			} else {
				state.LastMessageUnix = sess.UpdatedAt.Unix()
			}
			break
		}
	}
	if state.LastMessage != "" && state.LastMessageUnix == 0 {
		// In-memory agent messages carry no timestamp; the bot's last completed
		// turn is the closest honest answer.
		state.LastMessageUnix = state.LastActiveUnix
	}
	return state
}

// lastChatPreview returns the most recent user/assistant text in a
// provider-message history plus its Unix timestamp (0 when the message carries
// none). Mirrors the disk-scan below so both paths agree.
func lastChatPreview(history []provider.Message) (string, int64, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		if (msg.Role != "user" && msg.Role != "assistant") || strings.TrimSpace(msg.Content) == "" {
			continue
		}
		var ts int64
		if !msg.Timestamp.IsZero() {
			ts = msg.Timestamp.Unix()
		}
		return strings.TrimSpace(msg.Content), ts, true
	}
	return "", 0, false
}

// loadSessionForPreview loads one session with a short timeout; preview reads
// must never make an API call hang on a slow disk.
func (m *Manager) loadSessionForPreview(sessionID string) (*sessionstore.Session, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sess, err := m.sessions.LoadSession(ctx, sessionID)
	if err != nil || sess == nil {
		return nil, err
	}
	return sess, nil
}

// AgentFor exposes a bot's live agent (nil when offline). Used by the web
// layer to read history without racing the message queue.
func (m *Manager) AgentFor(botName string) *agent.Agent {
	m.mu.Lock()
	defer m.mu.Unlock()
	rt, _ := m.runtimeByRefLocked(botName)
	if rt == nil {
		return nil
	}
	return rt.ag
}

// Sessions exposes the session store backing bots' canonical chats.
func (m *Manager) Sessions() *sessionstore.Store {
	return m.sessions
}

// startBotLocked brings one bot online (idempotent). Safe to call while
// running or before Start(). No-op once the manager is stopping: spawning a
// worker then would race Stop()'s wg.Wait().
func (m *Manager) startBotLocked(cfg *Config) {
	key := strings.ToLower(cfg.Name)

	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		log.Debugf("[BotMode] Ignoring start of bot %q: manager is stopping", cfg.Name)
		return
	}
	if _, exists := m.bots[key]; exists {
		m.mu.Unlock()
		return
	}
	rt := &botRuntime{cfg: cfg}
	m.bots[key] = rt

	var ctx context.Context
	if m.rootCtx != nil {
		ctx = m.rootCtx
	} else {
		ctx = context.Background()
	}

	sched := NewRoutineScheduler(m, cfg)
	if err := sched.Start(ctx); err != nil {
		log.Warnf("[BotMode] Failed to start routines for %s: %v", cfg.Name, err)
	} else {
		m.routines[key] = sched
		// A paused bot's routines must not fire even though the scheduler is
		// registered — suspend it immediately.
		if !cfg.IsActive() {
			sched.Pause()
		}
	}
	// Registered while mu is held: a concurrent Stop() either sees the bot
	// before starting its Wait (and the worker exits on stopCh/ctx), or sets
	// stopping first and this whole call bails out above.
	// Two workers: direct chat and group-chat turns (see queueLoop). A bot
	// created at runtime must get both, otherwise its room turns queue forever.
	m.wg.Add(2)
	go m.workerLoop(ctx, key)
	go m.roomWorkerLoop(ctx, key)
	m.mu.Unlock()

	log.Infof("[BotMode] Bot %q is now online (%s)", cfg.Name, cfg.Title)
}

// rootCtxOrBackground returns the lifecycle context captured by Start(),
// falling back to Background for managers created but never started.
//
// Caller MUST hold m.mu: rootCtx is written under it by Start(), and every
// caller (UpdateBot, startBotLocked) already holds the lock — taking it here
// again would deadlock.
func (m *Manager) rootCtxOrBackground() context.Context {
	if m.rootCtx != nil {
		return m.rootCtx
	}
	return context.Background()
}

// withRoutines runs one atomic read-modify-write cycle over a bot's routine
// list: fn receives the freshly loaded slice, may mutate it in place or return
// a new one, and the result is persisted only when fn returns a nil error.
//
// Everything runs under routineMu so a firing routine, its worker's status
// write-back, and a dashboard add/edit/remove can never interleave and lose
// one another's changes.
func (m *Manager) withRoutines(botName string, fn func([]*RoutineConfig) ([]*RoutineConfig, error)) error {
	m.routineMu.Lock()
	defer m.routineMu.Unlock()

	routines, err := m.store.LoadRoutines(botName)
	if err != nil {
		return err
	}
	next, err := fn(routines)
	if err != nil {
		return err
	}
	if next == nil {
		return nil
	}
	return m.store.SaveRoutines(botName, next)
}

// recordRoutineResult writes back a routine's last-run timestamp and status
// after its turn finishes in the worker ("success" or "failed: <err>").
// Called from processMessage; safe to call for unknown routine IDs.
func (m *Manager) recordRoutineResult(botName, routineID, status, result string) {
	err := m.withRoutines(botName, func(routines []*RoutineConfig) ([]*RoutineConfig, error) {
		now := time.Now().Unix()
		for _, r := range routines {
			if r.ID == routineID {
				r.LastRun = &now
				r.LastStatus = status
				r.LastResult = truncateRoutineResult(result)
				return routines, nil
			}
		}
		// Routine was deleted while its message sat in the queue: nothing to do.
		return nil, nil
	})
	if err != nil {
		log.Warnf("[BotMode] Failed to save routine status for %s: %v", botName, err)
	}
}

// maxRoutineResultLen caps how much routine output is persisted so routine
// configs stay small even for chatty runs.
const maxRoutineResultLen = 2000

// sendToBotTimeoutSlack is added on top of the configured per-turn deadline to
// bound how long a synchronous SendToBot (the delegate_task tool, the relay
// endpoint, CLI) waits for a teammate's reply. The old fixed 5-minute cap
// equalled the default turn deadline, so a teammate that legitimately used its
// full timeout lost the race and the caller saw "timed out" even though the
// turn was about to finish. Slack also covers the queue wait in front of it:
// a bot can sit behind several earlier turns before its own turn starts, and
// each of those can take up to turnTimeout. 2 minutes of slack keeps a
// legitimate call from false-timeouting under a busy queue. A delegation cycle
// (A -> B -> A) is rejected up-front by delegate_task's cycle detection, so
// this timeout is no longer the last line of defense against a deadlock and a
// generous slack is safe.
const sendToBotTimeoutSlack = 2 * time.Minute

// truncateRoutineResult keeps the head of a routine's output and adds an
// ellipsis marker when it was cut, so users can see the gist without the
// full transcript.
//
// Cuts on a rune boundary: slicing the byte string at maxRoutineResultLen
// chopped multi-byte characters in half (routine output is usually Chinese),
// leaving invalid UTF-8 that reached both the JSON store and the dashboard as
// replacement glyphs.
func truncateRoutineResult(result string) string {
	runes := []rune(result)
	if maxRoutineResultLen <= 0 || len(runes) <= maxRoutineResultLen {
		return result
	}
	return string(runes[:maxRoutineResultLen]) + "\n… [truncated]"
}

// isInternalMarker returns true if the content is an internal protocol marker
// (TURN_START, TOOL_START, TOOL_RESULT_START/END) that should never be
// forwarded to end users in bot chat streams.
func isInternalMarker(content string) bool {
	t := strings.TrimSpace(content)
	if t == ">>>TURN_START<<<" {
		return true
	}
	if strings.Contains(t, ">>>TOOL_START|") {
		return true
	}
	if strings.Contains(t, ">>>TOOL_RESULT_START|") {
		return true
	}
	if strings.Contains(t, ">>>TOOL_RESULT_END<<<") {
		return true
	}
	if strings.Contains(t, ">>>TOOL_UI|") {
		return true
	}
	return false
}

// The agent stream embeds tool activity as inline markers (same format the
// main chat SSE handler parses). These regexes destructure them.
var (
	botToolStartRe  = regexp.MustCompile(`>>>TOOL_START\|([^|]+)\|([\s\S]*?)<<<`)
	botToolResultRe = regexp.MustCompile(`>>>TOOL_RESULT_START\|([^|]+)\|([^|]+)\|([^|]+)<<<\n?([\s\S]*?)\n?>>>TOOL_RESULT_END<<<`)
	botToolUIRe     = regexp.MustCompile(`>>>TOOL_UI\|([^|]+)\|([A-Za-z0-9+/=]+)<<<`)
)

// forwardToolMarkers parses one stream chunk carrying a tool marker and emits
// a structured event to onToolEvent (nil callback = skip). Returns true when
// the chunk was a marker and must not reach the visible text stream.
func forwardToolMarkers(content string, onToolEvent func(map[string]interface{})) bool {
	t := strings.TrimSpace(content)
	if strings.Contains(t, ">>>TOOL_START|") {
		if matches := botToolStartRe.FindStringSubmatch(t); len(matches) > 2 {
			if onToolEvent != nil {
				argsStr := matches[2]
				var args interface{} = argsStr
				if json.Valid([]byte(argsStr)) {
					_ = json.Unmarshal([]byte(argsStr), &args)
				}
				onToolEvent(map[string]interface{}{
					"type":      "tool_start",
					"name":      matches[1],
					"args":      args,
					"args_text": argsStr,
				})
			}
			return true
		}
	}
	if strings.Contains(t, ">>>TOOL_RESULT_START|") {
		if matches := botToolResultRe.FindStringSubmatch(t); len(matches) > 4 {
			if onToolEvent != nil {
				// content 上限与主聊天快照对齐：媒体工具返回的 JSON 含产物
				// 绝对路径（images / video_path / output_path），400 rune 会把
				// 路径截断，Bot 页的工具卡片就解析不出内嵌预览。
				onToolEvent(map[string]interface{}{
					"type":     "tool_result",
					"name":     matches[1],
					"success":  matches[2] == "true",
					"duration": matches[3],
					"content":  truncateString(strings.TrimSpace(matches[4]), 4000),
				})
			}
			return true
		}
	}
	if strings.Contains(t, ">>>TOOL_UI|") {
		if matches := botToolUIRe.FindStringSubmatch(t); len(matches) > 2 {
			if onToolEvent != nil {
				if raw, derr := base64.StdEncoding.DecodeString(matches[2]); derr == nil {
					var ui types.ToolUI
					if json.Unmarshal(raw, &ui) == nil && ui.ResourceURI != "" {
						onToolEvent(map[string]interface{}{
							"type": "tool_ui",
							"name": matches[1],
							"ui":   ui,
						})
					}
				}
			}
			return true
		}
	}
	return strings.Contains(t, ">>>TOOL_RESULT_END<<<")
}

// truncateString cuts s to at most max runes, appending an ellipsis when cut.
func truncateString(s string, max int) string {
	runes := []rune(s)
	if max <= 0 || len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}
