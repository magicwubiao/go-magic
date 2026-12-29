import { defineStore } from 'pinia'
import { ref, computed, reactive, nextTick, watch } from 'vue'
import type { Session, Message, FileOp } from '@/api/sessions'
import * as sessionsApi from '@/api/sessions'
import * as commandsApi from '@/api/commands'
import * as capabilitiesApi from '@/api/capabilities'
import * as approvalApi from '@/api/approval'
import * as clarifyApi from '@/api/clarify'
import type { ToolUI } from '@/api/mcpApp'
import { i18n } from '@/locales'
import {
  GUIDE_LOCAL_PREFIX,
  indexOfMessage,
  planGuideBroadcast,
  planGuideSettle,
  type GuideEventPlan,
} from '@/utils/guideMessages'

export interface ChatError {
  message: string
  code?: string
}

export interface ToolCallEvent {
  id: string
  name: string
  args: string
  args_text?: string
  success?: boolean
  duration?: string
  content?: string
  status: 'running' | 'completed' | 'error'
  file_ops?: FileOp[]
  todo_changed?: boolean
  /** MCP Apps 交互卡片描述（工具带 _meta.ui.resourceUri 时由 tool_ui 事件/快照带入） */
  ui?: ToolUI
}

export type { ToolCallEvent as ToolCallSnapshot }
export type { FileOp }
export type { StreamSegment as TimelineSegment }
export {}

export interface TaskProgress {
  phase: string
  detail: string
  percent: number
  iteration: number
  maxIterations: number
  tokensUsed: number
  tokensRemaining: number
}

// 排队中的用户消息（本地镜像）。服务端队列才是权威，这里只负责渲染：
// status='queued' 表示等待执行，'running' 表示已被服务端认领正在执行。
// turnId 是服务端分配的队列项 ID，用于把 queued / stream_started / done
// 三类事件关联到同一条消息。
export interface QueuedMessage {
  turnId: string
  content: string
  status: 'queued' | 'running'
  createdAt: number
  /** 服务端给出的排队位置，1 起；0 表示尚未确认 */
  position: number
}

// 对话流内嵌审批卡片状态。pending=等待用户决策，
// approving/denying=已点击按钮正在请求后端，approved/denied/expired=终态。
export type ApprovalCardStatus =
  | 'pending'
  | 'approving'
  | 'denying'
  | 'approved'
  | 'denied'
  | 'expired'

export interface PendingApprovalCard {
  id: string
  command: string
  riskLevel: string
  reason: string
  context: string
  workDir: string
  createdAt: number // unix seconds
  expiresAt: number // unix seconds
  status: ApprovalCardStatus
  resolveReason?: string
}

// 澄清卡片状态。pending=等待用户选择/补充；answering=已提交正在请求后端；
// answered=已答复（短暂终态后移除）；expired=等待超时（AI 已继续或收尾）。
export type ClarificationCardStatus = 'pending' | 'answering' | 'answered' | 'expired'

export interface PendingClarificationCard {
  id: string
  question: string
  options: string[]
  context: string
  multiSelect: boolean
  header: string
  createdAt: number // unix seconds
  expiresAt: number // unix seconds
  status: ClarificationCardStatus
  answerSummary?: string // 本端已提交的答复描述（终态展示）
}

// 流式渲染 timeline：按"发生顺序"记录 text 段切点和 tool 段，
// 使思考文本与工具执行在对话中能够互相穿插，而不是工具一律堆在文本最后。
// - text 段：end = 该段结束时 streamContent 的累计字符长度
//   （相邻 text 段可以合并显示，end 只用于切片）
// - tool 段：toolCallId = 对应 ToolCallEvent.id
export interface StreamSegText { id: string; kind: 'text'; end: number }
export interface StreamSegTool { id: string; kind: 'tool'; toolCallId: string }
export type StreamSegment = StreamSegText | StreamSegTool

interface SessionState {
  messages: Message[]
  // 消息是否已经从服务端拉过（含"确实为空"）。不能用 messages.length === 0 代替：
  // 空会话每次切回都会重拉一遍，切过去先空一下再渲染。
  messagesLoaded: boolean
  // 首次拉取消息进行中。用于输入区/消息区的骨架，避免"空会话"和"还没到"混为一谈。
  messagesLoading: boolean
  streaming: boolean
  streamContent: string
  streamBuffer: string
  toolCalls: ToolCallEvent[]
  taskProgress: TaskProgress | null
  pendingApprovals: PendingApprovalCard[]
  pendingClarifications: PendingClarificationCard[]
  streamingSegments: StreamSegment[]
  // 上次追加 text 段时 streamContent 的末尾字符长度
  // （下次 push text 段时 end 必须大于它，否则不产生新段）
  lastStreamSegEnd: number
  // 服务端队列状态。用户在一个回合进行中继续发消息不再被丢弃：消息进入
  // 服务端 per-session 串行队列，依次执行。queued 是本地镜像（用于渲染
  // 排队气泡），queueDepth 用于状态提示，activeTurnId 标识"当前正在执行
  // 的是哪一条"（空串表示这条是本地发起但尚未被服务端认领）。
  queued: QueuedMessage[]
  activeTurnId: string
  // 当前回合被服务端认领的时刻（unix 秒；0 表示空闲或未知）。来自
  // /running 与 queue_changed 的对账，用于显示"当前回合已执行 X 分钟"——
  // 用户由此判断服务端是"真的还在跑"还是"已经结束/卡住了"。
  activeTurnStartedAt: number
}

function $t(key: string, params?: Record<string, unknown>): string {
  return params === undefined ? i18n.global.t(key) : i18n.global.t(key, params)
}

export const useChatStore = defineStore('chat', () => {
  const sessions = ref<Session[]>([])
  const activeSessionId = ref<string | null>(null)
  // 计划模式（plan mode）已于 2026-09-29 冻结并全量删除：前端不再持有/切换任何
  // 会话级规划开关，服务端路由与 agent 侧实现也已移除，会话表的 plan_mode 列
  // 保留在 DB 中但已无读写代码。详见
  // .workbuddy/reviews/2026-09-29-plan-mode-review.md。
  const error = ref<ChatError | null>(null)
  const sessionsLoading = ref(false)
  // 与 sessionsLoading 分开：那个标志由 loadSessions 驱动，而 loadSessions 在
  // 每轮对话结束（落库收尾）时都会跑一次，若用它驱动底部转圈，侧栏底部会在
  // 每次回复结束时闪一下。转圈只该表达"正在分页取更早的会话"这一件事。
  const sessionsLoadingMore = ref(false)
  const sessionsHasMore = ref(true)
  const sessionsOffset = ref(0)
  const SESSIONS_LIMIT = 20

  // 事件总线：用于跨 store 通知（例如 tool_result 中 todo_changed=true 时触发待办刷新）
  type TodoChangeListener = () => void
  const todoChangeListeners: TodoChangeListener[] = []
  function onTodoChange(listener: TodoChangeListener) {
    todoChangeListeners.push(listener)
    return () => {
      const i = todoChangeListeners.indexOf(listener)
      if (i >= 0) todoChangeListeners.splice(i, 1)
    }
  }
  function emitTodoChanged() {
    todoChangeListeners.forEach(l => {
      try { l() } catch (e) { console.error(e) }
    })
  }

  const builtinCommands: Array<Omit<commandsApi.Command, 'description'>> = [
    { name: 'help', usage: '/help', aliases: [], category: 'general' },
    { name: 'new', usage: '/new', aliases: [], category: 'session' },
    { name: 'clear', usage: '/clear', aliases: [], category: 'session' },
    { name: 'undo', usage: '/undo', aliases: [], category: 'session' },
    // /skill、/mcp 出现在补全列表里，但**不走** executeCommand 的本地分支：
    // 它们由服务端 expandChatDirectives 展开成注入模型的内容（技能正文 /
    // MCP 调用结果），本地只负责把它们原样发出去。见 isDirectiveCommand。
    { name: 'skill', usage: '/skill [name]', aliases: [], category: 'tools' },
    { name: 'mcp', usage: '/mcp [server] [tool] [json]', aliases: [], category: 'tools' },
  ]

  // 必须原样发给后端展开的指令（服务端 chat_directives.go 只认这两类）。
  const DIRECTIVE_COMMANDS = new Set(['/skill', '/skills', '/mcp'])

  // isDirectiveCommand 判断一段输入是不是"服务端展开型"指令。
  // 这类指令绝不能被 executeCommand 本地吞掉——那正是"命令好像执行了、
  // 模型却什么都没看到"的根因。
  function isDirectiveCommand(input: string): boolean {
    const cmd = input.trim().split(/\s+/)[0].toLowerCase()
    return DIRECTIVE_COMMANDS.has(cmd)
  }

  const commands = computed<commandsApi.Command[]>(() => {
    return builtinCommands.map(cmd => ({
      ...cmd,
      description: $t(`chat.commands.${cmd.name}`),
    }))
  })
  
  const sessionStates = ref<Record<string, SessionState>>({})
  // 会话能力清单（/skill、/mcp 的候选来源）。按会话缓存：切换会话时按需拉取。
  // 与 commands 不同，它不是常量——技能可增删、MCP 服务器可连可断，因此
  // refreshCapabilities 允许主动失效重取。
  const capabilities = ref<capabilitiesApi.SessionCapabilities>({ skills: [], mcp_servers: [] })
  const capabilitiesSessionId = ref<string | null>(null)
  const capabilitiesLoading = ref(false)
  const sessionEventSources = ref<Record<string, sessionsApi.ChatStream | null>>({})
  const sessionFlushTimers = ref<Record<string, ReturnType<typeof setTimeout> | null>>({})
  // 排队消息的本地附件清单（key = 排队项 id）。用于排队区上的缩略图展示与
  // 「重新发送」时还原附件——服务端落库时也会带上附件引用，刷新后由队列
  // 快照（/running 的 attachments）重建。
  //
  // 值的类型刻意放宽到 Partial：从服务端快照恢复出来的附件只有
  // name/mime/url（uploads 元数据不在队列里），凑不齐 id/size。渲染与重发
  // 两条路径都只读 name/url/mime，用 Partial 才是诚实表达。
  const queuedAttachments = new Map<string, Partial<sessionsApi.UploadedFile>[]>()
  // 流断线恢复轮询定时器（移动端切后台杀连接后使用）
  const sessionRecoveryTimers = ref<Record<string, ReturnType<typeof setTimeout> | null>>({})
  // 每个会话最近一次收到的事件位点（服务端 SSE 的 id）。断线重连时用它作为
  // since 参数，服务端只补发该位点之后的事件——移动端切后台回来能"从断点
  // 接上"正文，而不是等回合结束才一次性看到结果。
  //
  // 为什么要在连接对象之外再存一份：连接可能被浏览器直接丢弃（切后台、
  // 锁屏），此时 sessionEventSources 里那个对象已经没了，而切回前台时
  // onerror 甚至还没触发。位点必须独立于连接的生命周期存活。
  //
  // 刻意不用 ref：位点只服务于内部逻辑（重连时读一次），每来一个 delta 就
  // 触发一次响应式更新是纯浪费——流式过程中事件每秒可达数十条。
  const sessionStreamOffsets = new Map<string, number>()
  // 每个会话"已渲染"的最大事件序号。与 sessionStreamOffsets 的区别：位点
  // 只代表"收到过"，而这里代表"处理过并上了屏"。重连补发（since 位点落后
  // 于实际渲染位置——连接被浏览器丢弃时回调不触发，位点停在旧值）会把
  // 已经渲染过的事件整段重放，tool_start/delta 没有任何按内容去重的手段，
  // 用户看到的就是同一个回合里工具卡与正文成倍重复（2026-11-13 "两个
  // 会话同时提交，渲染串了"）。渲染前按 seq 过滤一条即可让重放幂等，
  // 覆盖所有事件类型。与位点同刻意不用 ref（理由同上）。
  const sessionRenderedSeq = new Map<string, number>()
  // 每个会话内"回合的已知执行先后"：turnId → 自增序号。
  //
  // 为什么需要它：同一个会话的 SSE 事件在**一条连接上**是有序的，但重连/
  // 多连接并存时并不保证——旧连接补发的 done（上一个回合的收尾）完全可能
  // 晚于新连接推来的 stream_started（下一个回合已被认领）。若回答一律
  // push 到末尾，晚到的 done 就会把上一个回合的回答排到下一回合的用户消息
  // **之后**，界面上看就是"两条用户消息浮到最上面、回复都挤在下面"，
  // 刷新后按服务端落库顺序重建又恢复正常（2026-11-24 实测截图）。
  // 有了序号，回答落位时可以"插到第一个更晚回合的消息之前"，与到达顺序解耦。
  const sessionTurnSeq = new Map<string, Map<string, number>>()
  let turnSeqCounter = 0
  // 每个会话上次尝试实时续传的时刻，用于退避。服务端不可达时若在 onerror
  // 里无条件立刻重连，会形成"建流→立刻失败→再建流"的忙循环，反而拖慢恢复。
  const sessionLastResumeAt = new Map<string, number>()
  // 每个会话上次因"事件缺口"（服务端丢帧 / seq 跳号）触发恢复的时刻。
  // gap 帧与 seq 跳号检测可能对同一次丢帧同时报警，节流避免拆线重连叠加。
  const sessionGapRecoverAt = new Map<string, number>()
  const GAP_RECOVER_MIN_INTERVAL = 3000
  // 每个会话最近一次收到 SSE 事件（含 ping）的时刻。服务端在回合执行期间每
  // 5s 发一次 ping（turnKeepAliveInterval），因此"streaming 中却超过 15s 无任何
  // 事件"只有一种解释：连接已静默失联（浏览器半死连接不会触发 onerror）。
  // 流停滞看门狗据此主动拆线并走续传/轮询恢复，否则界面会永远停在"生成中"。
  const sessionLastEventAt = new Map<string, number>()
  // ===== 提交确认（"点了发送却什么都没发生"的兜底） =====
  //
  // 一条消息从"点了发送"到服务端广播 stream_started 之间存在一段无人负责的
  // 状态：state.streaming 要到 stream_started 才置 true，因此 startStreamRecovery
  // 与 tryAttachedResume（都要求 st.streaming）在这一段完全不生效；排队态看门狗
  // 又只在连接静默超过阈值后才动手，且 /running 的空快照会先把 local_* 占位
  // 删掉。结果就是提交流半死（服务端已入队甚至已跑完，事件却没有承接者）时，
  // 界面停在"什么都没有"，用户只能重发一次重新建流才看到回答。
  //
  // 这里给每次提交挂一个一次性确认：到点若这条消息仍以排队占位存在，就主动
  // 向服务端对账，并把缺失的事件连接补上。
  const SUBMIT_CONFIRM_TIMEOUT_MS = 12000
  const sessionPendingSubmits = new Map<string, { localId: string; content: string; at: number }>()
  const sessionSubmitConfirmTimers = new Map<string, ReturnType<typeof setTimeout>>()

  function clearSubmitPending(sessionId: string, localId?: string): void {
    const p = sessionPendingSubmits.get(sessionId)
    if (!p || (localId && p.localId !== localId)) return
    sessionPendingSubmits.delete(sessionId)
    const t = sessionSubmitConfirmTimers.get(sessionId)
    if (t) {
      clearTimeout(t)
      sessionSubmitConfirmTimers.delete(sessionId)
    }
  }

  // ensureStreamListener 在"本端没有可用事件连接"时补挂一条附着流。
  // 服务端 worker 广播的 stream_started/delta 会落到队列的 sink 上；没有 sink
  // 时它们只走"无人监听兜底"落库，页面一个字都收不到。
  function ensureStreamListener(sessionId: string): void {
    if (sessionEventSources.value[sessionId]) return
    const es = sessionsApi.attachStream(sessionId, currentStreamOffset(sessionId))
    sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: es }
    attachStreamHandlers(sessionId, es)
  }

  async function confirmPendingSubmit(sessionId: string, localId: string): Promise<void> {
    const p = sessionPendingSubmits.get(sessionId)
    if (!p || p.localId !== localId) return
    const st = sessionStates.value[sessionId]
    if (!st) {
      clearSubmitPending(sessionId, localId)
      return
    }
    const stillQueued = st.queued.some(q =>
      q.turnId === localId || (p.content !== '' && q.content === p.content))
    if (!stillQueued || st.streaming) {
      clearSubmitPending(sessionId, localId)
      return
    }
    try {
      const running = await sessionsApi.getSessionRunning(sessionId)
      if (!running.running && running.queue_depth === 0) {
        // 服务端已把回合跑完（或压根没收到）：把落库的最终消息就地并入。
        // 这一步是"服务端有结果、前端一个事件都没收到"最直接的补救。
        const res = await sessionsApi.getSession(sessionId)
        const cur = sessionStates.value[sessionId]
        if (cur && !cur.streaming && res.messages) mergeServerMessages(cur, res.messages)
        clearSubmitPending(sessionId, localId)
        syncQueuedFromServer(sessionId, running.queued, running.active_id, running.active_started_at)
        refreshSessionEntry(sessionId)
        return
      }
      // 服务端还有活：补挂监听，让后续事件有承接者；占位继续保留到
      // stream_started 到达（syncQueuedFromServer 会把它对齐成执行中）。
      syncQueuedFromServer(sessionId, running.queued, running.active_id, running.active_started_at)
      // 连接对象还在却在整个确认窗口里没有任何事件（含 5s 一次的心跳）：
      // 它已经半死，服务端那侧的 sink 多半已摘。先拆掉再补挂，否则
      // ensureStreamListener 会因为"已有连接"直接返回，事件依旧无人承接。
      const live = sessionEventSources.value[sessionId]
      const last = sessionLastEventAt.get(sessionId) || 0
      if (live && Date.now() - last > SUBMIT_CONFIRM_TIMEOUT_MS) {
        live.close()
        sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
      }
      ensureStreamListener(sessionId)
      clearSubmitPending(sessionId, localId)
    } catch {
      // 网络暂不可达：交给既有排队态看门狗继续兜底，本轮不重复挂定时器。
      clearSubmitPending(sessionId, localId)
    }
  }

  function scheduleSubmitConfirm(sessionId: string, localId: string, content: string): void {
    const prev = sessionSubmitConfirmTimers.get(sessionId)
    if (prev) clearTimeout(prev)
    sessionPendingSubmits.set(sessionId, { localId, content, at: Date.now() })
    const t = setTimeout(() => {
      sessionSubmitConfirmTimers.delete(sessionId)
      void confirmPendingSubmit(sessionId, localId)
    }, SUBMIT_CONFIRM_TIMEOUT_MS)
    sessionSubmitConfirmTimers.set(sessionId, t)
  }
  // 队列看门狗定时器：done 之后服务端仍有排队消息时，轮询 /running 直到
  // 下一条被真正认领（或确认排空），见 scheduleQueueWatchdog。
  const sessionQueueWatchdogs = ref<Record<string, ReturnType<typeof setTimeout> | null>>({})
  // 用户点过停止的时刻（会话级）。停止之后不再自动续传/轮询恢复：
  // 那是用户明确的终止意图，自动重连只会把界面再搅动一次。
  // 下一次发送（sendMessage）会清掉它，恢复正常自动恢复能力。
  const STOP_SUPPRESS_WINDOW = 10 * 1000
  const sessionStoppedAt = new Map<string, number>()
  function stopSuppressed(sessionId: string): boolean {
    const at = sessionStoppedAt.get(sessionId) || 0
    return at > 0 && Date.now() - at < STOP_SUPPRESS_WINDOW
  }
  
  let toolCallIdCounter = 0

  // 待插入输入框的「工作区文件引用」（Files Tab / 预览面板的「引用到对话」
  // 入口写入，ChatView 输入框消费后清空）。与聊天上传附件（/api/upload 落
  // uploads 目录）不同：path 指向会话工作区里已有的文件，发送时只传路径清单，
  // 由后端把路径注入提示词、模型用文件工具直接读取，不重复上传内容。
  // 带 sessionId：跨会话切换时只消费属于当前会话的引用，避免引用到别的会话
  // 工作区里的文件。
  interface PendingFileRef {
    sessionId: string
    name: string
    path: string
  }
  const pendingFileRefs = ref<PendingFileRef[]>([])
  // 去重：同一会话同一文件只收一份。胶囊 id 就是 fsref:<path>，重复 push 的话
  // 编辑器对账不出新 DOM，界面毫无变化——用户视角就是"点了没反应"。
  // 返回是否真的新增，调用方据此决定给 success 还是 info 提示。
  function addFileRef(item: PendingFileRef): boolean {
    const dup = pendingFileRefs.value.some(
      r => r.sessionId === item.sessionId && r.path === item.path,
    )
    if (dup) return false
    pendingFileRefs.value.push(item)
    return true
  }
  function removeFileRef(sessionId: string, path: string) {
    pendingFileRefs.value = pendingFileRefs.value.filter(
      r => !(r.sessionId === sessionId && r.path === path),
    )
  }
  function clearFileRefs(sessionId?: string) {
    pendingFileRefs.value = sessionId
      ? pendingFileRefs.value.filter(r => r.sessionId !== sessionId)
      : []
  }

  const STREAM_FLUSH_INTERVAL = 80

  const activeSession = computed(() =>
    sessions.value.find(s => s.id === activeSessionId.value)
  )

  const currentWorkDir = computed(() => activeSession.value?.work_dir || '')

  const currentWorkDirUserSet = computed(() => activeSession.value?.work_dir_user_set || false)

  // 目录来源：用户选定（新建时选过 / 旧版手动设过）还是系统按会话分配的默认目录。
  // 界面只关心"这是不是用户挑的地方"——user_set 同时承载工具沙箱语义，不能当展示用。
  const currentWorkDirChosen = computed(() =>
    activeSession.value?.work_dir_chosen ?? activeSession.value?.work_dir_user_set ?? false
  )

  const activeSessionState = computed(() => {
    if (!activeSessionId.value) return null
    return sessionStates.value[activeSessionId.value] || null
  })

  const messages = computed(() => {
    const state = activeSessionState.value
    return state?.messages || []
  })

  const streaming = computed(() => {
    const state = activeSessionState.value
    return state?.streaming || false
  })

  // 当前会话排队等待执行的消息（不含正在执行的）。
  //
  // status==='running' 的条目是"服务端已认领、本端还没收到 stream_started"的
  // 镜像（见 syncQueuedFromServer）：它已经在跑，只用来在 stream_started 到来
  // 时带附件清单把用户气泡固化下来，绝不能出现在待发 dock 里——否则用户会看到
  // 一条永远不动的"排队中"，而那条消息其实正在执行。
  const queuedMessages = computed((): QueuedMessage[] => {
    const state = activeSessionState.value
    return (state?.queued || []).filter(q => q.status === 'queued')
  })

  // 排队数量，供状态栏提示与"停止并清空"确认文案使用。
  const queueDepth = computed(() => queuedMessages.value.length)

  // 是否有回合在跑或有消息排队：决定输入框能否发送。
  // 与改造前不同，现在"回合进行中"不再禁止发送（消息会排队），
  // 因此这里只用于提示，不再作为发送按钮的禁用依据。
  // 计的是整张队列表而不是 queuedMessages：认领后的 running 镜像虽不显示，
  // 但它代表服务端正忙，此时发送同样是"排队发送"。
  const busy = computed(() => streaming.value || (activeSessionState.value?.queued.length || 0) > 0)

  // 当前回合认领时刻（unix 秒，0 = 空闲）。来自服务端 /running 与
  // queue_changed 的 active_started_at，用于让用户判断"当前回合是
  // 真的还在跑，还是已经停了/卡住了"——这是线上故障的直接回应。
  const activeTurnStartedAt = computed(() => {
    const state = activeSessionState.value
    return state?.activeTurnStartedAt || 0
  })

  // 低频时钟：仅在回合进行时每秒跳动一次，驱动"已执行时长"实时刷新；
  // 空闲时清除定时器，不给常驻路径增加任何开销。
  const elapsedTick = ref(0)
  let elapsedTimer: ReturnType<typeof setInterval> | null = null
  watch(
    activeTurnStartedAt,
    (started) => {
      if (started > 0 && elapsedTimer === null) {
        elapsedTimer = setInterval(() => {
          elapsedTick.value++
        }, 1000)
      } else if (started <= 0 && elapsedTimer !== null) {
        clearInterval(elapsedTimer)
        elapsedTimer = null
      }
    },
    { immediate: true },
  )

  // 当前回合已执行秒数。0 表示空闲。基于服务端认领时刻（active_started_at）
  // 计算，刷新页面不归零——本地从零起算的计时器做不到这一点。
  const activeTurnElapsedSeconds = computed(() => {
    void elapsedTick.value
    const started = activeTurnStartedAt.value
    if (!started) return 0
    return Math.max(0, Math.floor(Date.now() / 1000 - started))
  })

  const streamContent = computed(() => {
    const state = activeSessionState.value
    return state?.streamContent || ''
  })

  const toolCalls = computed(() => {
    const state = activeSessionState.value
    return state?.toolCalls || []
  })

  const streamingSegments = computed((): StreamSegment[] => {
    const state = activeSessionState.value
    return state?.streamingSegments || []
  })

  // 如果当前 streamContent 有新内容还没进入 timeline，
  // 就追加一个 text 段（只记录 end 偏移，切片在渲染时做）。
  function pushTextSegmentIfNeeded(sessionId: string): void {
    const state = sessionStates.value[sessionId]
    if (!state) return
    const end = state.streamContent.length
    // 只有真的有新增字符，且跟上次位置不一样时才加段。
    // 同时如果 timeline 末尾已经是 text 段，直接覆盖其 end 即可（避免产生无意义的多段）。
    if (end <= state.lastStreamSegEnd) return
    const segs = state.streamingSegments
    const last = segs[segs.length - 1]
    if (last && last.kind === 'text') {
      last.end = end
    } else {
      segs.push({ id: `seg_t_${Date.now()}_${end}`, kind: 'text', end })
    }
    state.lastStreamSegEnd = end
  }

  function pushToolSegment(sessionId: string, toolCallId: string): void {
    const state = sessionStates.value[sessionId]
    if (!state) return
    // 在插入 tool 段之前，先把当下已经 flush 完的文本切到 timeline 里，
    // 保证"先出文字，再出该文字之后触发的工具"这个顺序正确。
    pushTextSegmentIfNeeded(sessionId)
    state.streamingSegments.push({
      id: `seg_tc_${toolCallId}_${Date.now()}`,
      kind: 'tool',
      toolCallId,
    })
  }

  const activeToolCalls = computed(() => {
    return toolCalls.value.filter(tc => tc.status === 'running')
  })

  const taskProgress = computed(() => {
    const state = activeSessionState.value
    return state?.taskProgress || null
  })

  const isLongTask = computed(() => {
    if (!taskProgress.value) return false
    const tp = taskProgress.value
    return tp.maxIterations > 20 || tp.percent > 0
  })

  const pendingApprovals = computed(() => {
    const state = activeSessionState.value
    return state?.pendingApprovals || []
  })

  // 当前会话中仍在等待用户决策的审批（用于阻塞提示与卡片渲染）
  const activePendingApprovals = computed(() => {
    return pendingApprovals.value.filter(p => p.status === 'pending')
  })

  const pendingClarifications = computed(() => {
    const state = activeSessionState.value
    return state?.pendingClarifications || []
  })

  const activePendingClarifications = computed(() => {
    return pendingClarifications.value.filter(c => c.status === 'pending')
  })

  function getOrCreateSessionState(sessionId: string): SessionState {
    let state = sessionStates.value[sessionId]
    if (!state) {
      state = reactive({
        messages: [],
        messagesLoaded: false,
        messagesLoading: false,
        streaming: false,
        streamContent: '',
        streamBuffer: '',
        toolCalls: [],
        taskProgress: null,
        pendingApprovals: [],
        pendingClarifications: [],
        streamingSegments: [],
        lastStreamSegEnd: 0,
        queued: [],
        activeTurnId: '',
        activeTurnStartedAt: 0,
      })
      sessionStates.value = { ...sessionStates.value, [sessionId]: state }
    }
    return state
  }

  async function loadSessions(): Promise<void> {
    sessionsOffset.value = 0
    sessionsHasMore.value = true
    // 首屏这一次加载也要有 loading 态：否则侧栏在"还没有任何数据"和
    // "确实没有会话"之间无法区分，会先闪出"暂无会话"再被真实列表顶掉。
    sessionsLoading.value = true
    try {
      const result = await sessionsApi.getSessions(SESSIONS_LIMIT, 0)
      const filtered = result.sessions.filter(s => !s.source || s.source === 'web')
      sessions.value = filtered
      // hasMore 必须按原始页长判断：一页里混有非 web 会话（bot/tui/平台网关
      // 等）时 filtered 数会小于页大小，若据此判定会提前截断、老会话永远
      // 加载不进侧栏（搜索全量补齐却能搜到，表现为"搜到的比侧栏多"）。
      if (result.sessions.length < SESSIONS_LIMIT) {
        sessionsHasMore.value = false
      }
      // Do NOT auto-select the first session on refresh — land on a
      // blank new-chat state. A session is created automatically when
      // the user sends their first message.
    } catch (e) {
      console.error('Failed to load sessions:', e)
      sessions.value = []
    } finally {
      // 必须无条件复位。这个标志位身兼三职：侧栏底部加载指示器的显示条件、
      // loadMoreSessions 的重入锁、handleSessionScroll 的守卫。漏掉 finally
      // 会让"加载中"这一状态永久滞留——转圈不停，且分页加载彻底失效。
      sessionsLoading.value = false
    }
  }

  async function loadMoreSessions(): Promise<boolean> {
    if (sessionsLoading.value) return false
    if (sessionsLoadingMore.value) return false
    if (!sessionsHasMore.value) return false

    sessionsLoadingMore.value = true
    sessionsOffset.value += SESSIONS_LIMIT
    try {
      const result = await sessionsApi.getSessions(SESSIONS_LIMIT, sessionsOffset.value)
      // 新建会话等操作会让后端按时间排序的位置漂移，数字 offset 可能取到
      // 已加载的会话；按 id 去重兜底，避免列表出现重复条目
      const known = new Set(sessions.value.map(s => s.id))
      const newSessions = result.sessions.filter(s => (!s.source || s.source === 'web') && !known.has(s.id))
      if (newSessions.length > 0) {
        sessions.value = [...sessions.value, ...newSessions]
      }
      // 同 loadSessions：按原始页长判断 hasMore，避免非 web 会话混页导致提前截断
      if (result.sessions.length < SESSIONS_LIMIT) {
        sessionsHasMore.value = false
      }
      return newSessions.length > 0
    } catch (e) {
      console.error('Failed to load more sessions:', e)
      sessionsHasMore.value = false
      return false
    } finally {
      sessionsLoadingMore.value = false
    }
  }

  // mergeServerMessages 用服务端消息就地更新内存态，尽量保持对象引用稳定。
  //
  // 为什么不直接 `state.messages = serverMsgs`：整表替换会让 Vue 把整段对话
  // 重新挂载，滚动位置与组件内部状态一起丢失，观感就是"页面刷新了一下"。
  // 这里按 id 就地覆盖，匹配不到的本地乐观气泡（id 与服务端不同）再按
  // role + content 认领，最后才把服务端独有的一批追加到末尾。
  function mergeServerMessages(state: SessionState, serverMsgs: Message[]): void {
    const remaining = new Map(serverMsgs.map(m => [m.id, m]))

    // 正文取更长的一份，而不是无条件信任服务端：
    //   · 界面卡在"生成中"、回合其实早已完成 → 服务端是完整版，取它；
    //   · 真的被取消 → 服务端 checkpoint 有 3 秒节流，可能比本地短一截，
    //     无条件覆盖会让已经显示出来的正文凭空少一段。
    const pickContent = (local: Message, remote: Message): string =>
      (remote.content?.length || 0) > (local.content?.length || 0) ? remote.content : local.content
    const combine = (local: Message, remote: Message): Message => ({
      ...local,
      ...remote,
      content: pickContent(local, remote),
      file_ops: remote.file_ops?.length ? remote.file_ops : local.file_ops,
    })

    for (let i = 0; i < state.messages.length; i++) {
      const local = state.messages[i]
      const direct = remaining.get(local.id)
      if (direct) {
        state.messages[i] = combine(local, direct)
        remaining.delete(local.id)
        continue
      }
      // 乐观气泡（user_local_* / assistant_<时间戳> 等）：按角色+内容认领
      const twin = serverMsgs.find((s) => {
        if (!remaining.has(s.id) || s.role !== local.role) return false
        if (s.content === local.content) return true
        // 用户消息额外容忍"预览版"：本地气泡可能是按 stream_started 的
        // content 补出来的，而服务端预览经过 TrimSpace、超长还会截断加 "…"。
        // 严格比字符串会让同一条消息认领失败，服务端那份被当成"本地没有的"
        // 追加到末尾——表现就是同一条消息两个气泡（一个只有正文，一个带
        // 引用文件/附件），刷新后又只剩一个。见 promoteQueuedToMessage 的
        // 就地修正。
        if (local.role !== 'user') return false
        const remote = (s.content || '').trim().replace(/…$/, '')
        const mine = (local.content || '').trim().replace(/…$/, '')
        if (!remote || !mine) return false
        if (remote === mine) return true
        // 截断预览：短的一侧 >= 20 字且是长的一侧的前缀。取 20 字是为了避免
        // "好"、"继续" 这类极短消息把两个不同回合误判成同一条。
        const shorter = remote.length <= mine.length ? remote : mine
        const longer = remote.length <= mine.length ? mine : remote
        return shorter.length >= 20 && longer.startsWith(shorter)
      })
      if (twin) {
        state.messages[i] = combine(local, twin)
        remaining.delete(twin.id)
      }
    }

    // 服务端有、本地没有的（典型：被停止那回合已落库的最终回答）补到末尾，
    // 保持服务端给出的相对顺序。
    for (const m of serverMsgs) {
      if (remaining.has(m.id)) {
        state.messages.push(m)
        remaining.delete(m.id)
      }
    }
  }

  // refreshSessionEntry 回合结束后就地刷新侧栏里的**这一条**会话元信息。
  //
  // 刻意不复用 loadSessions()：那是整表刷新（拉第 1 页、重置分页 offset、
  // 条目按时间重排），每次对话完成都跑一次会让侧栏闪动、滚动位置和已加载的
  // 历史被冲掉。这里只 GET 单个会话并原地覆盖字段，不动顺序与分页状态。
  async function refreshSessionEntry(sessionId: string): Promise<void> {
    try {
      const updated = await sessionsApi.getSessionMeta(sessionId)
      const list = sessions.value
      const idx = list.findIndex(s => s.id === sessionId)
      if (idx < 0) {
        // 新建会话后列表里可能还没有它：并入顶部，保证侧栏不缺项。
        sessions.value = [updated, ...list]
        return
      }
      sessions.value = list.map((s, i) => (i === idx ? { ...s, ...updated } : s))
    } catch {
      // 单条刷新失败不打扰用户：列表会在下次手动刷新或分页加载时补齐。
    }
  }

  // 把不在当前列表中的会话并入顶部（去重）。会话侧栏搜索命中"尚未加载的
  // 历史会话"时，先并入列表再 select，保证 activeSession 等派生状态正常。
  function mergeSessions(list: Session[]): void {
    const known = new Set(sessions.value.map(s => s.id))
    const fresh = list.filter(s => !known.has(s.id))
    if (fresh.length > 0) sessions.value = [...fresh, ...sessions.value]
  }

  // Server commands integration not yet implemented, using builtin commands only

  function isCommand(input: string): boolean {
    return input.trim().startsWith('/')
  }

  async function executeCommand(input: string): Promise<void> {
    const trimmed = input.trim()
    if (!trimmed) return

    const parts = trimmed.split(/\s+/)
    const cmd = parts[0].toLowerCase()

    if (!activeSessionId.value && cmd !== '/new') {
      await createSession()
      if (!activeSessionId.value) return
    }

    let result: string | null = null

    switch (cmd) {
      case '/help': {
        const lines = commands.value.map(c => `  ${c.usage.padEnd(20)} ${c.description}`)
        result = `**${$t('chat.commands.available')}**：\n\n${lines.join('\n')}\n\n${$t('chat.commands.hint')}`
        break
      }
      case '/new': {
        await createSession()
        result = $t('chat.commands.created')
        break
      }
      case '/clear': {
        if (activeSessionId.value) {
          const state = sessionStates.value[activeSessionId.value]
          if (state) state.messages = []
        }
        result = $t('chat.commands.cleared')
        break
      }
      case '/undo': {
        if (activeSessionId.value) {
          const state = sessionStates.value[activeSessionId.value]
          if (state && state.messages.length > 0) {
            state.messages = state.messages.slice(0, -1)
            result = $t('chat.commands.undone')
          } else {
            result = $t('chat.commands.noUndo')
          }
        } else {
          result = $t('chat.commands.noSession')
        }
        break
      }
      default: {
        result = $t('chat.commands.unknown', { cmd })
      }
    }

    if (result && activeSessionId.value) {
      addSystemMessage(result)
    }
  }

  function addSystemMessage(content: string): void {
    if (!activeSessionId.value) return
    
    const sessionId = activeSessionId.value
    const state = getOrCreateSessionState(sessionId)
    state.messages.push({
      id: Date.now().toString(),
      role: 'system',
      content,
      timestamp: new Date().toISOString(),
      session_id: sessionId,
    })
  }

  // loadCapabilities 拉取当前会话的能力清单（技能 + 已连接的 MCP 服务器）。
  // 失败时不抛出：候选面板缺数据只是少了个便利功能，不该打断聊天本身。
  async function loadCapabilities(sessionId?: string | null, force = false): Promise<void> {
    const sid = sessionId || activeSessionId.value
    if (!sid) return
    if (!force && capabilitiesSessionId.value === sid) return
    capabilitiesLoading.value = true
    try {
      capabilities.value = await capabilitiesApi.getSessionCapabilities(sid)
      capabilitiesSessionId.value = sid
    } catch (e) {
      console.error('loadCapabilities failed', e)
    } finally {
      capabilitiesLoading.value = false
    }
  }

  function refreshCapabilities(): Promise<void> {
    return loadCapabilities(activeSessionId.value, true)
  }

  // skillSuggestions 返回 /skill <partial> 的技能候选。
  function skillSuggestions(partial: string): Array<{ value: string; label: string }> {
    const p = partial.toLowerCase()
    return capabilities.value.skills
      .filter(s => !p || s.name.toLowerCase().includes(p))
      .slice(0, 12)
      .map(s => ({ value: `/skill ${s.name} `, label: `${s.name} — ${s.description}` }))
  }

  // mcpSuggestions 返回 /mcp ... 的候选：
  //   "/mcp "            → 服务器列表
  //   "/mcp <server> "   → 该服务器的工具列表
  function mcpSuggestions(args: string[]): Array<{ value: string; label: string }> {
    const servers = capabilities.value.mcp_servers
    if (args.length <= 1) {
      const p = (args[0] || '').toLowerCase()
      return servers
        .filter(s => !p || s.name.toLowerCase().includes(p))
        .slice(0, 12)
        .map(s => ({
          value: `/mcp ${s.name} `,
          label: `${s.name} (${s.transport || 'stdio'}) · ${s.tools.length} tool(s)`,
        }))
    }
    const server = servers.find(s => s.name === args[0])
    if (!server) return []
    const p = (args[1] || '').toLowerCase()
    return server.tools
      .filter(t => !p || t.name.toLowerCase().includes(p))
      .slice(0, 12)
      .map(t => ({ value: `/mcp ${server.name} ${t.name} `, label: `${t.name} — ${t.description || ''}` }))
  }

  function autocompleteCommand(input: string): string[] {
    if (!input.startsWith('/')) return []

    const partial = input.toLowerCase().slice(1)
    const suggestions: string[] = []
    const cmdList = commands.value

    for (const cmd of cmdList) {
      if (cmd.name.toLowerCase().startsWith(partial)) {
        suggestions.push('/' + cmd.name)
      }
      for (const alias of cmd.aliases || []) {
        if (alias.toLowerCase().startsWith(partial)) {
          suggestions.push(alias)
        }
      }
    }

    return [...new Set(suggestions)].slice(0, 10)
  }

  async function createSession(workDir?: string): Promise<Session | null> {
    try {
      error.value = null
      const session = await sessionsApi.createSession(workDir)
      sessions.value = [session, ...sessions.value]
      activeSessionId.value = session.id
      getOrCreateSessionState(session.id)
      ensureSessionMeta(session.id)
      return session
    } catch (e) {
      const errMsg = e instanceof Error ? e.message : 'Unknown error'
      error.value = { message: 'Failed to create session: ' + errMsg }
      console.error('Failed to create session:', e)
      return null
    }
  }

  // 去掉缓存里身份信息不全的条目（见 baseSessionMeta 的说明）。
  //
  // 触发点有两个：新建会话后、以及切到某个会话时。都是"列表里这一条从哪来"的时刻。
  // 只补元信息，不碰 messages —— 消息由 selectSession 自己按需拉取。
  async function ensureSessionMeta(id: string): Promise<void> {
    const idx = sessions.value.findIndex(s => s.id === id)
    if (idx < 0) return
    const local = sessions.value[idx]
    if (local.work_dir !== undefined && local.work_dir_chosen !== undefined) return
    try {
      const meta = await sessionsApi.getSessionMeta(id)
      // 请求期间列表可能被整体换过（loadSessions），按 id 重新定位而不是用旧下标
      sessions.value = sessions.value.map(s => (s.id === id ? { ...s, ...meta } : s))
    } catch (e) {
      // 补不上就算了：底栏会按"未设置"渲染，用户点目录按钮时后端仍是权威来源。
      console.warn('Failed to load session meta:', e)
    }
  }

  async function selectSession(id: string): Promise<void> {
    activeSessionId.value = id
    const state = getOrCreateSessionState(id)

    // 同一会话再次切换不必重复拉取：第一次已拉完（含"确实为空"的情况）。
    // 这条判断以前用 messages.length === 0，导致每次切回空会话都多一次全量请求，
    // 在大会话/弱网下就是肉眼可见的"切过去先空一下"。
    if (!state.messagesLoaded) {
      state.messagesLoading = true
      ensureSessionMeta(id)
      try {
        const res = await sessionsApi.getSession(id)
        state.messages = res.messages || []
        // 整表按服务端顺序重建：本地记的回合序号已经失去参照（那些 turnId
        // 不再是"屏幕上的相邻关系"），清掉避免后续插位被旧序号带偏。
        sessionTurnSeq.delete(id)
        state.messagesLoaded = true
      } catch (e) {
        console.error('Failed to load session messages:', e)
        state.messages = []
        // 失败不置 loaded：下次切回来还能重试
      } finally {
        state.messagesLoading = false
      }
    }

    // 恢复待审批：页面刷新或 SSE 断连后，从后端拉取当前会话的 pending 审批，
    // 确保用户不会因为连接中断而错过阻塞中的审批。
    restorePendingApprovals(id)
    // 恢复待答复的澄清卡片（AI 需求不明确时的提问）。
    restorePendingClarifies(id)
  }

  // 返回是否成功：调用方需要据此给用户反馈（曾经无条件 catch + console.error，
  // 界面上既不报错也不提示，用户无法判断"到底删没删"）。
  async function deleteSession(id: string, deleteFiles: boolean = false): Promise<boolean> {
    let ok = true
    try {
      await sessionsApi.deleteSession(id, deleteFiles)
    } catch (e) {
      ok = false
      console.error('Failed to delete session:', e)
    }
    // 请求失败也照常做本地清理：会话可能早已不存在（重复删除/别的标签页删过），
    // 让条目继续挂在侧栏比"看起来删不掉"更糟。
    sessions.value = sessions.value.filter(s => s.id !== id)

    if (sessionFlushTimers.value[id]) {
      clearTimeout(sessionFlushTimers.value[id]!)
    }
    sessionStoppedAt.delete(id)
    stopStreamRecovery(id)
    sessionLastEventAt.delete(id)
    sessionStallStrikes.delete(id)
    if (sessionEventSources.value[id]) {
      sessionEventSources.value[id]!.close()
    }

    const newStates = { ...sessionStates.value }
    delete newStates[id]
    sessionStates.value = newStates

    const newEventSources = { ...sessionEventSources.value }
    delete newEventSources[id]
    sessionEventSources.value = newEventSources

    if (activeSessionId.value === id) {
      activeSessionId.value = null
    }
    return ok
  }

  async function renameSession(id: string, name: string): Promise<void> {
    try {
      await sessionsApi.renameSession(id, name)
      const session = sessions.value.find(s => s.id === id)
      if (session) {
        session.title = name
      }
    } catch (e) {
      console.error('Failed to rename session:', e)
    }
  }

  // setSessionArchived 归档 / 取消归档一个会话。
  //
  // store 里的 sessions 列表只装未归档会话（getSessions 默认过滤），因此归档
  // 成功后要把条目从列表里摘掉；取消归档的会话由调用方负责刷新列表/缓存补回。
  // 与 deleteSession 不同：不清会话状态与 SSE 连接——归档不是删除，正在看的
  // 会话被归档后聊天区照常保留，只是侧栏不再显示它。
  async function setSessionArchived(id: string, archived: boolean): Promise<boolean> {
    let ok = true
    try {
      await sessionsApi.setSessionArchived(id, archived)
    } catch (e) {
      ok = false
      console.error('Failed to archive session:', e)
    }
    if (ok && archived) {
      sessions.value = sessions.value.filter(s => s.id !== id)
    }
    return ok
  }

// 直接透传后端错误，调用方负责提示。目录一旦有了消息就固定，后端会拒改（409）。
  async function updateSessionWorkDir(id: string, workDir: string): Promise<void> {
    // 先用请求体里的值就地改一份，界面立刻有反应（目录是用户刚点的，不需要等网络）；
    // 再用后端回写的摘要覆盖成权威值——后端会把 work_dir 规范化（斜杠、去尾部分隔符），
    // 并以它自己的规则决定 user_set/chosen。曾经这里是自己猜 `workDir !== ''`，
    // 一旦两边口径不同（比如后端把空串理解为"退回默认目录"并回填了会话目录），
    // 界面就会长期停在错误的状态上。
    const patch = (data: Partial<Session>) => {
      const session = sessions.value.find(s => s.id === id)
      if (session) Object.assign(session, data)
    }
    patch({ work_dir: workDir, work_dir_user_set: workDir !== '', work_dir_chosen: workDir !== '' })
    const saved = await sessionsApi.updateSessionWorkDir(id, workDir)
    if (saved && typeof saved.work_dir === 'string') {
      // 只挑目录相关字段，避免老服务端返回 {ok:true} 时把 undefined 写进去
      patch({
        work_dir: saved.work_dir,
        work_dir_user_set: saved.work_dir_user_set ?? workDir !== '',
        work_dir_chosen: saved.work_dir_chosen ?? workDir !== '',
      })
    }
  }

  // 判断某个会话当前是否正在执行（流式进行中 / 断线恢复轮询中）。
  function isSessionRunning(id: string): boolean {
    const state = sessionStates.value[id]
    return !!(state && state.streaming)
  }

  function flushStreamBuffer(sessionId: string): void {
    const state = sessionStates.value[sessionId]
    if (!state) return

    if (state.streamBuffer) {
      state.streamContent += state.streamBuffer
      state.streamBuffer = ''
    }
    sessionFlushTimers.value = { ...sessionFlushTimers.value, [sessionId]: null }
    pushTextSegmentIfNeeded(sessionId)
  }

  // ========== 流断线恢复（移动端切后台/锁屏场景） ==========
  // 手机浏览器切后台会杀掉 SSE 连接，但服务端回合与连接已解耦、
  // 会继续执行并落库。onerror 不再直接判死，而是轮询 /running：
  // running=false 且服务端出现 assistant 消息 → 用服务端最终消息收尾。

  const RECOVERY_POLL_INTERVAL = 3000
  const RECOVERY_TIMEOUT = 10 * 60 * 1000
  const RECOVERY_EMPTY_CONFIRMATIONS = 3

  function stopStreamRecovery(sessionId: string): void {
    if (sessionRecoveryTimers.value[sessionId]) {
      clearTimeout(sessionRecoveryTimers.value[sessionId]!)
      sessionRecoveryTimers.value = { ...sessionRecoveryTimers.value, [sessionId]: null }
    }
  }

  function clearStreamingState(sessionId: string): void {
    const state = sessionStates.value[sessionId]
    if (!state) return
    state.streaming = false
    state.taskProgress = null
    state.streamContent = ''
    state.streamBuffer = ''
    state.toolCalls = []
    state.streamingSegments = []
    state.lastStreamSegEnd = 0
    state.activeTurnId = ''
    state.activeTurnStartedAt = 0
  }

  // 回合确实中断且服务端无完整结果时的兜底：固化已收到的部分内容。
  function finalizeInterruptedStream(sessionId: string): void {
    const state = sessionStates.value[sessionId]
    if (!state) return
    stopStreamRecovery(sessionId)
    const partialContent = state.streamContent
    pushTextSegmentIfNeeded(sessionId)
    const partialToolCalls = [...state.toolCalls]
    const partialTimeline = [...state.streamingSegments]
    clearStreamingState(sessionId)
    state.messages.push({
      id: `assistant_interrupted_${Date.now()}`,
      role: 'assistant' as const,
      content: partialContent + '\n\n⚠️ Connection interrupted; the result of this turn could not be confirmed. Received content was kept; review the execution record before deciding whether to retry.',
      timestamp: new Date().toISOString(),
      session_id: sessionId,
      tool_calls_snapshot: partialToolCalls as unknown[],
      streaming_timeline_snapshot: partialTimeline as unknown[],
    })
    error.value = { message: 'Connection interrupted; turn result unconfirmed' }
    refreshSessionEntry(sessionId)
  }

  function startStreamRecovery(sessionId: string): void {
    const state = sessionStates.value[sessionId]
    if (!state || !state.streaming) return
    // 用户刚点过停止：不要自动轮询恢复，交由显式对账收尾。
    if (stopSuppressed(sessionId)) return
    if (sessionRecoveryTimers.value[sessionId]) return

    const startedAt = Date.now()
    const previousAssistantId = [...state.messages].reverse().find(m => m.role === 'assistant')?.id
    let emptyFinishes = 0

    const tick = async (): Promise<void> => {
      sessionRecoveryTimers.value = { ...sessionRecoveryTimers.value, [sessionId]: null }
      const st = sessionStates.value[sessionId]
      if (!st || !st.streaming) return // 用户已点停止 / 新回合已开始
      if (sessionEventSources.value[sessionId]) return // 流已重连

      // 轮询期间网络一旦恢复就优先回到实时流：轮询最远只能拿到"回合结束时"
      // 的结果，续传能立刻补齐断线期间的事件并继续实时推送正文。退避窗口
      // 保证了它不会退化成"建流→失败→再建流"的忙循环。
      if (tryAttachedResume(sessionId)) return

      try {
        const running = await sessionsApi.getSessionRunning(sessionId)
        // 服务端队列是权威：把本地排队镜像对齐过去。这样刷新页面、或在
        // 另一台设备上操作后，本端也能看到"还有几条在等"。
        syncQueuedFromServer(sessionId, running.queued, running.active_id, running.active_started_at)

        if (!running.running && running.queue_depth === 0) {
          const res = await sessionsApi.getSession(sessionId)
          const serverMsgs = res.messages || []
          const last = serverMsgs[serverMsgs.length - 1]
          if (last && last.role === 'assistant' && last.id !== previousAssistantId) {
            // 回合已在服务端完成并落库：把服务端最终消息就地并入内存态。
            //
            // 刻意不做整表替换（曾经的 `st.messages = serverMsgs`）：那会让
            // Vue 把整段对话重新挂载，滚动位置、展开态、正在播放的内容全丢，
            // 用户看到的就是"长任务跑完时整个页面刷新了一下"。
            mergeServerMessages(st, serverMsgs)
            clearStreamingState(sessionId)
            refreshSessionEntry(sessionId)
            return
          }
          // running=false 但没有 assistant 落库（回合被取消/无输出）：
          // 连续确认几次后按中断兜底，避免无限等待
          emptyFinishes++
          if (emptyFinishes >= RECOVERY_EMPTY_CONFIRMATIONS) {
            finalizeInterruptedStream(sessionId)
            return
          }
        } else {
          emptyFinishes = 0
        }
      } catch {
        // 网络暂不可达（弱网/离线），继续重试
      }

      if (Date.now() - startedAt > RECOVERY_TIMEOUT) {
        finalizeInterruptedStream(sessionId)
        return
      }
      sessionRecoveryTimers.value = {
        ...sessionRecoveryTimers.value,
        [sessionId]: setTimeout(tick, RECOVERY_POLL_INTERVAL),
      }
    }

    sessionRecoveryTimers.value = {
      ...sessionRecoveryTimers.value,
      [sessionId]: setTimeout(tick, RECOVERY_POLL_INTERVAL),
    }
  }

  // ========== 断线续传 ==========
  //
  // 与轮询恢复的分工：续传成功时用户看到正文继续实时增长（事件按序补齐）；
  // 续传连不上时回落到轮询，最坏也能在回合结束时拿到服务端落库的完整结果。
  // 两条路可以并行——续传成功后轮询 tick 会因为"已有连接"自行退出。

  // RESUME_MIN_INTERVAL 是两次实时续传尝试之间的最小间隔（退避窗口）。
  //
  // 服务端不可达时若在 onerror 里无条件立刻重连，会形成"建流 → 立刻失败
  // → 再建流"的忙循环：弱网下每次建连都要等一次超时，反而拖慢整体恢复。
  // 退避到轮询节奏上；网络恢复瞬间由 online 事件主动提前触发。
  const RESUME_MIN_INTERVAL = 5000

  // currentStreamOffset 返回该会话已收到的事件位点。
  //
  // 以"实际渲染过"的位点（sessionRenderedSeq）为准：连接自带的 lastEventId
  // 带着构造时传入的 since 初值（max 语义只进不退），队列被回收重建、seq
  // 从 0 重新计数后，它会比服务端真实位点大得多——拿着它去重连，服务端
  // 只能按 resync 处理、整段补发全部跳过，正文出现无法回填的缺口。
  // 优先读活动连接持有的值（最新），连接已不存在时回落到独立记录——被浏览器
  // 直接丢弃的连接不会触发 onerror，只有那份记录还留着位点。
  function currentStreamOffset(sessionId: string): number {
    const rendered = sessionRenderedSeq.get(sessionId) || 0
    if (rendered > 0) return rendered
    const es = sessionEventSources.value[sessionId]
    if (es) {
      const n = es.getLastEventId()
      if (n > 0) return n
    }
    return sessionStreamOffsets.get(sessionId) || 0
  }

  // tryAttachedResume 用已知位点重新挂一条附着流，把断线期间的事件补齐。
  //
  // 返回 true 表示确实发起了续传——注意这不代表已经连上，连接结果由
  // attachStreamHandlers 的事件回调体现。返回 false 表示条件不满足：
  // 不在流式态 / 已有连接 / 仍在退避窗口内。
  function tryAttachedResume(sessionId: string, opts?: { force?: boolean }): boolean {
    const st = sessionStates.value[sessionId]
    if (!st || !st.streaming) return false
    if (sessionEventSources.value[sessionId]) return false
    // 用户刚点过停止：不再自动重连（结果由 REST 对账补齐）。
    if (stopSuppressed(sessionId)) return false

    const now = Date.now()
    const last = sessionLastResumeAt.get(sessionId) || 0
    if (!opts?.force && now - last < RESUME_MIN_INTERVAL) return false

    sessionLastResumeAt.set(sessionId, now)
    const es = sessionsApi.attachStream(sessionId, currentStreamOffset(sessionId))
    sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: es }
    attachStreamHandlers(sessionId, es)
    return true
  }

  // resyncTurnFromServer 在服务端明确回答"你要的位点已不可用"时重新对账。
  //
  // 这是断线续传的诚实性出口：位点过期（断线太久 / 事件被裁剪 / 队列被回收
  // 重建）时缺口补不回来，客户端手里的正文中间是空的。此时唯一正确的动作是
  // 回到服务端状态——用最近一次 checkpoint 作为流式基线，让后续 delta 在其上
  // 继续累积。绝不能把"服务端从日志起点补的一段"与本地已有内容首尾相接：
  // 那会拼出一段顺序错乱、中间缺失的正文，比明确报错更难排查。
  async function resyncTurnFromServer(sessionId: string): Promise<void> {
    const st = sessionStates.value[sessionId]
    if (!st) return
    try {
      const running = await sessionsApi.getSessionRunning(sessionId)
      syncQueuedFromServer(sessionId, running.queued, running.active_id, running.active_started_at)

      const res = await sessionsApi.getSession(sessionId)
      const serverMsgs = res.messages || []
      const turnId = String(running.active_id || st.activeTurnId || '')

      // 服务端对进行中的回合每 3 秒 checkpoint 一次，消息 id 为
      // assistant_<turnId>。它是此刻服务端侧最完整的版本，据此建立基线。
      const checkpointId = turnId ? `assistant_${turnId}` : ''
      const checkpoint = checkpointId ? serverMsgs.find(m => m.id === checkpointId) : undefined
      const base = checkpoint?.content || ''
      // 只在服务端版本更长时覆盖：短于本地说明本地含尚未落库的更新内容
      // （checkpoint 有 3 秒节流），覆盖反而让正文倒退。
      if (base.length > st.streamContent.length) {
        st.streamContent = base
        st.streamBuffer = ''
      }

      // 已沉降的历史以服务端为准；进行中的那条留在流式渲染里接管，不放进
      // messages——否则 done 时会与流式结果重复出现两条回答。
      //
      // 就地并入而非整表替换：resync 常发生在长任务执行中途（补发日志被
      // 撑爆），此时整表替换会让用户正看着的对话整段闪一下、滚动位置跳走。
      mergeServerMessages(st, checkpointId
        ? serverMsgs.filter(m => !(m.role === 'assistant' && m.id === checkpointId))
        : serverMsgs)
    } catch {
      // 网络不可达：保持现状。服务端并未断开这条流，后续事件仍会到达，
      // 只是在回合结束前本地内容可能仍有缺口。
    }
  }

  // recoverFromGap 处理"服务端主动丢帧"造成的事件缺口。
  //
  // 触发源有两条，都指向同一个事实——这条连接上有一段事件没送达：
  //   · 后端 gap 控制帧：appendEvent 因 sink 缓冲满被动丢弃事件时推送；
  //   · 前端 seq 跳号：收到的 id > 已渲染位点 + 1，中间必有事件丢失。
  //
  // 关键在于缺口是**可精确补回**的：后端 appendEvent 先写补发日志、再投递，
  // 丢弃只发生在投递环节。因此从"已渲染位点"重新挂一条附着流，服务端会把
  // 缺口之后的所有事件按序重放，正文得以完整续上——这与 resync（位点已
  // 失效、只能对账 checkpoint）是两条不同的路。
  //
  // 同步启动轮询兜底：即便续传建流失败（弱网 / 连接被服务端回收），回合
  // 结束时轮询也能从落库的最终消息对账，最坏结果仍是"晚一点变完整"，而
  // 不是"永远停在半截、必须手动刷新"。
  function recoverFromGap(sessionId: string): void {
    const st = sessionStates.value[sessionId]
    if (!st) return
    // 用户刚点过停止：结果由显式对账收尾，不再自动拆线重连。
    if (stopSuppressed(sessionId)) return

    const now = Date.now()
    if (now - (sessionGapRecoverAt.get(sessionId) || 0) < GAP_RECOVER_MIN_INTERVAL) return
    sessionGapRecoverAt.set(sessionId, now)

    // 闭环 stale 连接：它已经漏了事件，留着只会与续传的重放交错、把
    // 重复/跳号的事件又处理一遍。
    const es = sessionEventSources.value[sessionId]
    if (es) {
      es.close()
      sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
    }

    // 若仍在流式态，优先实时续传补齐缺口（force 绕过普通 resume 的退避，
    // gap 是明确的数据丢失信号，值得立刻重建连接）。
    if (st.streaming) {
      tryAttachedResume(sessionId, { force: true })
    }
    // 轮询兜底：续传连不上 / 回合其实已结束（done 也丢了）时，靠 /running +
    // /messages 在回合落库后对账出完整结果。
    startStreamRecovery(sessionId)
  }

  // ========== 前后台切换 / 网络恢复的主动探测 ==========
  //
  // 为什么必须主动探测：浏览器切后台会静默掐断连接，而 iOS Safari 切回前台
  // 往往**不会立刻**触发 onerror——用户盯着一个不再增长的正文，等它报错可能
  // 要几十秒。visibilitychange / online 是系统给出的最早"可以重连了"信号，
  // 在这里主动续一次，把恢复时间从"等报错"压缩到"立刻"。
  //
  // force 绕过退避窗口：切回前台是明确的用户动作，值得立刻试一次。不满足
  // 续传条件（不在流式态 / 已有连接）时 tryAttachedResume 自行返回 false，
  // 不会建出多余的空闲连接。
  function resumeInterruptedStreams(): void {
    for (const sessionId of Object.keys(sessionStates.value)) {
      tryAttachedResume(sessionId, { force: true })
    }
  }

  if (typeof document !== 'undefined') {
    document.addEventListener('visibilitychange', () => {
      if (document.visibilityState === 'visible') resumeInterruptedStreams()
    })
  }
  if (typeof window !== 'undefined') {
    window.addEventListener('online', resumeInterruptedStreams)
  }

  // ========== 流停滞看门狗（"回合已完成却一直显示生成中"的兜底） ==========
  //
  // 现象：回合在服务端早已结束，界面却永远停在"生成中"。根因是连接静默
  // 失联——半死的 SSE 连接（ NAT 超时、代理掐断、webview 冻结后未恢复）
  // 不触发 onerror，done 事件永远到不了，streaming 也就永远不会被置回。
  //
  // 判据：服务端在回合执行期间每 5s 发一次 ping，所以"streaming 且挂着
  // 连接、却超过 15s 没有任何事件"必然是连接死了。此时拆线并走与 onerror
  // 相同的恢复路径（位点续传 → 轮询 /running 收尾），回合结果不会丢。
  const STREAM_STALL_INTERVAL = 15 * 1000
  const STREAM_STALL_CHECK_EVERY = 5 * 1000

  // ---- 停滞探测：静默 ≠ 死亡 ----
  //
  // 早期版本是"静默超过 15s 就直接拆线"，这在长任务里是灾难性的误杀：
  //
  //   回合执行期间出现几十秒静默是常态（长工具执行、模型思考、等待审批），
  //   而服务端在回合跑起来之后并不发心跳（只有"空闲附着"那条路走 keepAlive）。
  //   于是每遇一次静默，健康连接就被拆一次 → 重连补发 → 下一轮静默又拆，
  //   最后回合在轮询里结束，收尾走整表替换 —— 用户看到的就是"长任务执行
  //   完成时整个页面刷新了一下"，而短任务因为几乎没有静默窗口，完全正常。
  //
  // 判定的权威只有服务端：先问一次 /running，据此分流（见 probeStreamStall）。
  const sessionStallProbing = new Set<string>()
  const sessionStallStrikes = new Map<string, number>()
  // 连续 N 个停滞窗口都没等到任何事件，才认为"连接真的死了"。
  // 3 × 15s = 45s，足以覆盖一次长工具调用或一次模型思考。
  const STREAM_STALL_DEAD_STRIKES = 3

  async function probeStreamStall(sessionId: string, stallEs: sessionsApi.ChatStream, strikes: number): Promise<void> {
    if (sessionStallProbing.has(sessionId)) return
    sessionStallProbing.add(sessionId)
    try {
      const running = await sessionsApi.getSessionRunning(sessionId)
      // 往返期间状态可能已经变了：重新取一次再做判断，避免落到过期状态上
      const cur = sessionStates.value[sessionId]
      if (!cur || !cur.streaming) return
      if (sessionEventSources.value[sessionId] !== stallEs) return // 已被别的路径接走

      syncQueuedFromServer(sessionId, running.queued, running.active_id, running.active_started_at)

      const stillBusy = running.running || running.queue_depth > 0 || cur.queued.length > 0
      if (stillBusy && strikes < STREAM_STALL_DEAD_STRIKES) {
        // 回合还在跑：先保留这条连接，等下一个停滞窗口再判。
        //
        // 这里**绝不能**刷新 sessionLastEventAt。它表达的是"最近一次真正收到
        // 服务端事件的时刻"，只有 onmessage 有资格推进它。早期版本在这个分支里
        // 把计时推后，于是 5s 一次的检查永远落在 15s 窗口内 → 下一轮检查把
        // strikes 清零 → 计数永远涨不到阈值，半死连接永远拆不掉：正文停在一半、
        // 界面一直转圈，直到用户手动刷新（而服务端其实早已跑完并落库）。
        //
        // 也不在这里 tryAttachedResume：本连接还挂在 sessionEventSources 上，
        // 它必然因"已有连接"返回 false，纯属无效调用。真正的出口是下面计数
        // 到阈值后拆线续传。
        return
      }

      if (stillBusy) {
        // 连续多个窗口既没有任何事件、服务端又说回合还在跑 —— 判定连接已死，
        // 按断线处理（续传 + 轮询兜底）。这是长任务里真正的半死连接出口。
        const resumeFrom = stallEs.getLastEventId()
        if (resumeFrom > 0) sessionStreamOffsets.set(sessionId, resumeFrom)
        stallEs.close()
        sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
        tryAttachedResume(sessionId)
        startStreamRecovery(sessionId)
        return
      }

      // 服务端说回合已经结束了：本连接的 done 丢了。就地取最终消息收尾，
      // 不做整表替换（整表替换 = 整段对话重挂载 = 用户眼里的"页面刷新"）。
      const res = await sessionsApi.getSession(sessionId)
      const latest = sessionStates.value[sessionId]
      if (!latest || sessionEventSources.value[sessionId] !== stallEs) return
      mergeServerMessages(latest, res.messages || [])
      clearStreamingState(sessionId)
      refreshSessionEntry(sessionId)
      stallEs.close()
      sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
    } catch {
      // 探测本身没打通（弱网/离线）：同样是"没有任何事件"的证据，不能拿它
      // 推后停滞计时——那样一次网络抖动就能把死连接续命一整轮。
      // 计数继续累积，到阈值后拆线重连；网络恢复时 onerror/轮询会接上。
    } finally {
      sessionStallProbing.delete(sessionId)
    }
  }

  // probeQueuedStall 排队态兜底探测：!streaming 但排队气泡长时间没有动静。
  //
  // 这是此前所有自愈路径共同够不到的盲区：
  //   - 全局停滞看门狗只盯 st.streaming 的会话（排队态直接 continue）；
  //   - 队列看门狗只在 done 事件之后才挂上（done 到不了就永远不挂）；
  //   - onerror 恢复依赖浏览器报错，而桌面 WebView 的半死连接恰恰不报错。
  // 于是"消息已提交、连接却静默失联"时没人兜底：服务端把回合完整跑完并
  // 落库，界面却永远停在"排队中"也不渲染，直到用户手动打断/关闭才通过对账
  // 看到结果。
  //
  // 探测逻辑与 probeStreamStall 同源：问一次 /running，据答案分流——
  //   a) 服务端正在跑（往往就是本地挂着的这条"排队中"）：把这条排队项就地
  //      切入流式渲染，再挂一条附着流按位点补发 stream_started/delta；
  //   b) 服务端还有活但没在跑：挂附着流等 worker 认领后的广播；
  //   c) 服务端已排空：排队项其实已被执行完——拉一次会话消息就地并入，
  //      效果等同于"自动对账收尾"，不用再等用户手动打断。
  async function probeQueuedStall(sessionId: string, es: sessionsApi.ChatStream | null): Promise<void> {
    if (sessionStallProbing.has(sessionId)) return
    // 队列看门狗正在兜底时让位：它做的是同一件事，两套并行动作会互相拆台。
    if (sessionQueueWatchdogs.value[sessionId]) return
    sessionStallProbing.add(sessionId)
    try {
      const st = sessionStates.value[sessionId]
      if (!st || st.streaming) return

      // 连接存在且仍静默：先拆掉（半死连接不会再推 stream_started，留着
      // 只会让下面的附着判断误以为"已有连接"）。检查与探测之间若恰好恢复
      // 了事件流动，静默检查会拦住我们，交给下一轮再看。
      if (es && sessionEventSources.value[sessionId] === es) {
        const last = sessionLastEventAt.get(sessionId) || 0
        if (Date.now() - last < STREAM_STALL_INTERVAL) return
        const resumeFrom = es.getLastEventId()
        if (resumeFrom > 0) sessionStreamOffsets.set(sessionId, resumeFrom)
        es.close()
        sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
      }

      const running = await sessionsApi.getSessionRunning(sessionId)
      const cur = sessionStates.value[sessionId]
      if (!cur || cur.streaming) return // 往返期间已被流事件/其他路径接管

      const activeId = String(running.active_id || '')
      const mine = activeId ? cur.queued.find(q => q.turnId === activeId) : undefined
      if (mine) {
        // 服务端正在执行的就是本地这条"排队中"：直接切流式渲染——用户气泡
        // 从排队项固化（用本地完整内容，而不是 stream_started 的 120 字预览）。
        // 随后附着流补发的 stream_started 走"无匹配项"分支，幂等不重复。
        startStreamingFromQueued(sessionId, mine)
        if (!cur.activeTurnStartedAt && running.active_started_at > 0) {
          cur.activeTurnStartedAt = running.active_started_at
        }
      }
      syncQueuedFromServer(sessionId, running.queued, activeId, running.active_started_at)

      if (running.running || running.queue_depth > 0 || cur.queued.length > 0) {
        // 服务端还有活：挂一条附着流把事件接回来。位点之前的缺口由服务端
        // 按序补发；此后的 stream_started/delta 正常推送，界面继续实时渲染。
        if (!sessionEventSources.value[sessionId]) {
          const att = sessionsApi.attachStream(sessionId, currentStreamOffset(sessionId))
          sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: att }
          attachStreamHandlers(sessionId, att)
        }
        return
      }

      // 服务端已排空：排队项已被执行完（或被清掉）。拉一次会话消息就地并入，
      // 不整表替换——与停止后的对账收尾同一套语义，只是没人按停止键。
      const res = await sessionsApi.getSession(sessionId)
      const latest = sessionStates.value[sessionId]
      if (!latest || latest.streaming) return
      if (res.messages) mergeServerMessages(latest, res.messages)
      refreshSessionEntry(sessionId)
    } catch {
      // 网络暂不可达：下一轮停滞窗口再试
    } finally {
      sessionStallProbing.delete(sessionId)
    }
  }

  if (typeof window !== 'undefined') {
    setInterval(() => {
      const now = Date.now()
      for (const sessionId of Object.keys(sessionStates.value)) {
        const st = sessionStates.value[sessionId]
        if (!st) continue
        // 用户刚点过停止：不要插手拆连接。
        if (stopSuppressed(sessionId)) continue
        const es = sessionEventSources.value[sessionId]

        if (st.streaming) {
          if (!es) continue // 无连接的会话已由轮询恢复（startStreamRecovery）接管
          const last = sessionLastEventAt.get(sessionId) || 0
          if (now - last < STREAM_STALL_INTERVAL) {
            sessionStallStrikes.delete(sessionId) // 事件流动正常，清空停滞计数
            continue
          }

          // 停滞窗口累计：只有连续多个窗口都毫无动静才按"连接已死"处理。
          //
          // 计数由**静默时长**直接推导（而不是每轮 +1）：服务端在回合期间每 5s
          // 发一次心跳，静默时长本身就是最可靠的判据。写成"每轮 +1"时，任何
          // 一处推后了 sessionLastEventAt 的代码都会让计数在半途归零——那正是
          // "正文输出到一半就再也不动、刷新后才看到已经完成"的根因。
          const strikes = Math.floor((now - last) / STREAM_STALL_INTERVAL)
          sessionStallStrikes.set(sessionId, strikes)
          void probeStreamStall(sessionId, es, strikes)
          continue
        }

        // 排队态兜底：!streaming 但还有排队气泡。正常情况下服务端 worker 认领
        // 后立刻广播 stream_started，排队等待期在亚秒级；连接静默超过阈值
        // 只有两种解释——半死连接（不再推事件也不触发 onerror），或事件早已
        // 在服务端走完而本端没人接。两者都需要探测对账，见 probeQueuedStall。
        if (st.queued.length === 0) continue
        const last = sessionLastEventAt.get(sessionId) || 0
        if (es && now - last < STREAM_STALL_INTERVAL) continue
        void probeQueuedStall(sessionId, es)
      }
    }, STREAM_STALL_CHECK_EVERY)
  }

  // ========== 队列看门狗（"排队消息没被执行"的兜底） ==========
  //
  // 场景：上一条消息的 done 到达时，本地 state.queued 恰好为空（正在执行的
  // 那条在 stream_started 时已被移出），但服务端队列里其实还有待执行消息。
  // 此时若把 SSE 连接拆掉，服务端紧接着推的下一条 stream_started 就没人接，
  // 界面会永远停在"排队中"，用户看到的就是"消息执行完了，排队的那条没发送"。
  //
  // done 事件现在带回 queue_depth，服务端有货时我们就不拆连接。但仍有极小
  // 窗口：worker 已判定退出、消息在 done 之后才入队。看门狗负责这一段的
  // 自愈 —— 轮询 /running，一旦发现服务端确实还有活（running 或队列非空）
  // 就重新拉一条流接上；若服务端已经彻底排空则安静收尾。
  function stopQueueWatchdog(sessionId: string): void {
    if (sessionQueueWatchdogs.value[sessionId]) {
      clearTimeout(sessionQueueWatchdogs.value[sessionId]!)
      sessionQueueWatchdogs.value = { ...sessionQueueWatchdogs.value, [sessionId]: null }
    }
  }

  function scheduleQueueWatchdog(sessionId: string): void {
    if (sessionQueueWatchdogs.value[sessionId]) return
    const state = sessionStates.value[sessionId]
    if (!state) return

    let attempts = 0
    const MAX_ATTEMPTS = 40 // × 1.5s ≈ 60s，与服务端队列空闲回收时长对齐

    const scheduleNext = (): void => {
      if (attempts >= MAX_ATTEMPTS) return
      sessionQueueWatchdogs.value = {
        ...sessionQueueWatchdogs.value,
        [sessionId]: setTimeout(tick, 1500),
      }
    }

    const tick = async (): Promise<void> => {
      sessionQueueWatchdogs.value = { ...sessionQueueWatchdogs.value, [sessionId]: null }
      const st = sessionStates.value[sessionId]
      if (!st) return
      // 回合确实在跑：后续事件由流负责（这条流若也死了，停滞看门狗会拆掉它）。
      if (st.streaming) return

      // 挂着连接，不代表这条连接还活着。
      //
      // 早期这里直接 `if (sessionEventSources) return`——一条半死的 SSE 连接
      // 会让看门狗彻底放弃：done 之后的下一条 stream_started 永远等不到，
      // 排队项就永久停在"排队中"（用户看到的现象是"消息其实已经发了，
      // 界面上还在排队"）。所以这里改为看**静默时长**：连接还在流动就稍后
      // 再看，静默超过停滞阈值就主动拆掉，下面按 /running 重新对账 + 续传。
      const live = sessionEventSources.value[sessionId]
      if (live) {
        const last = sessionLastEventAt.get(sessionId) || 0
        if (Date.now() - last < STREAM_STALL_INTERVAL) {
          scheduleNext()
          return
        }
        live.close()
        sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
      }

      attempts++
      try {
        const running = await sessionsApi.getSessionRunning(sessionId)
        syncQueuedFromServer(sessionId, running.queued, running.active_id, running.active_started_at)

        if (running.running || running.queue_depth > 0 || st.queued.length > 0) {
          // 服务端确实还有活：重新挂一条附着流把后续事件接回来。
          // 带上已记录的位点，服务端会把断线期间漏掉的事件一并补发，
          // 而不是从"此刻"开始——否则这段正文会永久缺失。
          const es = sessionsApi.attachStream(sessionId, currentStreamOffset(sessionId))
          attachStreamHandlers(sessionId, es)
          sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: es }
          return
        }

        // 服务端已排空：把库里最新消息拉回来收尾，避免界面停留在旧状态。
        // 就地并入，不重建 state/messages 引用：否则整段对话重新挂载，
        // 滚动位置与组件内部状态一起丢失，观感就是"页面刷新了一下"。
        const res = await sessionsApi.getSession(sessionId)
        if (res.messages) {
          const cur = sessionStates.value[sessionId]
          if (cur) mergeServerMessages(cur, res.messages)
        }
        refreshSessionEntry(sessionId)
      } catch {
        // 网络暂不可达：继续重试
      }

      if (attempts < MAX_ATTEMPTS) scheduleNext()
    }

    sessionQueueWatchdogs.value = {
      ...sessionQueueWatchdogs.value,
      [sessionId]: setTimeout(tick, 300),
    }
  }

  // 本地待确认的排队占位：服务端 queued 事件到达前的临时状态，
  // 用 localId 关联，收到 queued 事件后替换成带 turnId 的正式项。
  let localQueuedCounter = 0

  // applyGuidePlan 执行 utils/guideMessages.ts 给出的处置计划。
  //
  // 计划是纯函数算出来的，这里只负责落到 messages 上——判定与副作用分离，
  // 去重规则才能在 Node 里被直接断言（见 .workbuddy/probe/guide-dedupe-test.mjs）。
  // drop 用**原地删除**而不是重新过滤：messages 是响应式数组，重新赋值会让
  // 已经读过它的 computed（如 messages）整体换引用，滚动/贴底跟随要重新量一遍。
  function applyGuidePlan(state: SessionState, plan: GuideEventPlan): void {
    switch (plan.kind) {
      case 'rename':
      case 'adopt':
        // rename：响应固化乐观气泡；adopt：广播先到时原地认领乐观气泡。
        // 两者都是"改 id、不新增"。
        state.messages[plan.index].id = plan.id
        return
      case 'drop':
        state.messages.splice(plan.index, 1)
        return
      default:
        // push 由调用方处理（需要构造完整 Message）；noop 无需动作。
        return
    }
  }

  // sendMessage 提交一条用户消息。
  //
  // 与改造前最重要的差别：不再因为"当前回合正在跑"而拒绝发送。消息交给
  // 服务端 per-session 队列，同一个会话永远只有一个回合在跑，后续消息排队
  // 依次执行——因此这里既不再有 `if (streaming) return` 的静默丢弃，也不需要
  // 在回合进行中强行拆掉现有 SSE 连接。
  //
  // 三种情形：
  //   1. 空闲（无流、无排队）→ 开新流提交，进入流式渲染；
  //   2. 有回合在跑 → 复用现有连接提交（服务端回 queued 事件），
  //      前端只追加一条"排队中"气泡；
  //   3. 客户端处于断线恢复轮询 → 停止轮询并重新建立连接后提交。
  // syncQueuedFromServer 用服务端队列快照对齐本地排队镜像。
  //
  // 两个方向都要处理：
  //   - 服务端有、本地没有（刷新页面 / 另一台设备提交 / 本地占位丢失）→ 补上；
  //   - 本地有、服务端没有（已被执行 / 被取消丢弃）→ 移除。
  // 正在执行的那一条由 active_id 标识，会在服务端 snapshot 的 items 之外，
  // 因此不能出现在排队列表里（它已被转入流式渲染）。
  // activeStartedAt（unix 秒，0=空闲）随对账刷新：轮询/对账是用户判断
  // "服务端是否真的还在跑"的唯一窗口，时刻必须同步更新。
  function syncQueuedFromServer(sessionId: string, serverQueued: sessionsApi.QueuedTurnInfo[], activeId: string, activeStartedAt = 0): void {
    const state = sessionStates.value[sessionId]
    if (!state) return

    // 认领时刻的对账：服务端给了值就用它（取更早者，避免本地兜底值比服务端
    // 晚而出现时长回跳）；服务端确认空闲（无活跃回合且没给时刻）才清零。
    //
    // 不能写成 `state.activeTurnStartedAt = activeStartedAt || 0`：本端正常发起
    // 回合时 active_started_at 可能为 0（未对账过），那样每次对账都会把起点抹掉，
    // 显示退回本地计数器并"从头开始计"。
    if (activeStartedAt > 0) {
      state.activeTurnStartedAt = state.activeTurnStartedAt > 0
        ? Math.min(state.activeTurnStartedAt, activeStartedAt)
        : activeStartedAt
    } else if (!activeId) {
      state.activeTurnStartedAt = 0
    }

    const serverIds = new Set(serverQueued.map(q => q.id))

    // 1) 移除服务端已不存在的本地项（本地占位 local_* 除外：它还没被认领，
    //    服务端可能尚未处理到；但若队列已空且没有回合在跑，也要清掉）。
    //
    //    提交响应还在飞行中时，/running 的空快照并不代表"提交失败"：消息可能
    //    下一刻才入队，或刚被 worker 认领执行完。此时删掉占位，随后的
    //    stream_started 找不到本地镜像、用户气泡也来不及固化，界面上就是
    //    "点了发送、像没发送过一样"。保护窗口内一律留着，由提交确认定时器
    //    或服务端回执来收敛。
    const pendingSubmit = sessionPendingSubmits.get(sessionId)
    const pendingFresh = !!pendingSubmit && Date.now() - pendingSubmit!.at < 30000
    state.queued = state.queued.filter(q => {
      // 提交确认窗口内，无论占位还是已被服务端回执改名成正式 turnId，都先
      // 留着：/running 的空快照不代表提交失败，删了就再也没机会固化用户气泡。
      if (pendingFresh && (q.turnId === pendingSubmit!.localId
        || (pendingSubmit!.content !== '' && q.content === pendingSubmit!.content))) {
        return true
      }
      if (q.turnId.startsWith('local_')) {
        // 本地占位：服务端队列为空且无活跃回合 → 说明提交失败或已执行完
        return !(serverQueued.length === 0 && !activeId)
      }
      // 正在执行的项（status==='running'）是当前回合的镜像，它在服务端
      // snapshot 的 items 之外（由 activeId 标识），不应被当作"已不存在"删除。
      // 但它同样不能永久驻留：只有当它就是当前 activeId 时才保留，否则说明
      // 那个回合早已结束/被回收，留在列表里就是一条永远不动的"排队中"。
      if (q.status === 'running') {
        if (q.turnId === activeId) return true
        queuedAttachments.delete(q.turnId)
        return false
      }
      if (serverIds.has(q.turnId)) return true
      // 已被服务端认领（activeId）但 stream_started 还没到：立刻把本地这条
      // 镜像标成"执行中"保留下来，**绝不能连附件清单一起删**。
      //
      // 此前这里直接删掉镜像 + queuedAttachments：随后到达的 stream_started
      // 找不到本地占位，只能按"预览正文"补一条用户气泡，而预览是 TrimSpace
      // 过的、附件清单也已丢失——于是用户看到的就是"消息先以纯文本出现，
      // 引用文件/图片的 chip 要等刷新（从服务端历史回放）才补上"，长消息还会
      // 因为预览被截断而在对账时再补一条气泡（看起来"渲染了两次"）。
      // 这种窗口在长回合里很常见：停滞看门狗每 15s 都会拿 /running 对账一次，
      // 恰好落在"服务端已认领、stream_started 还在路上"之间就会触发。
      if (activeId && q.turnId === activeId) {
        q.status = 'running'
        return true
      }
      queuedAttachments.delete(q.turnId)
      return false
    })

    // 2) 补齐服务端有而本地没有的项
    for (const sq of serverQueued) {
      if (sq.id === activeId) continue
      const existing = state.queued.find(q => q.turnId === sq.id)
      if (existing) {
        existing.position = sq.position
        // 本地没有这条的附件记录时（典型场景：刷新页面后只剩下服务端快照），
        // 用快照里的附件补上。否则一条"图 + 一句话"的排队消息刷新后只剩
        // 文字，点重发就会把图弄丢。
        if (!queuedAttachments.has(sq.id) && sq.attachments?.length) {
          queuedAttachments.set(sq.id, sessionsApi.queuedAttachmentsFromParts(sq.attachments))
        }
        continue
      }
      state.queued.push({
        turnId: sq.id,
        content: sq.content,
        status: 'queued',
        createdAt: sq.created_at * 1000 || Date.now(),
        position: sq.position,
      })
      if (sq.attachments?.length) {
        queuedAttachments.set(sq.id, sessionsApi.queuedAttachmentsFromParts(sq.attachments))
      }
    }

    // 3) 按服务端顺序重排，保证"下一条执行的"排在最前
    const order = new Map(serverQueued.map(q => [q.id, q.position]))
    state.queued.sort((a, b) => {
      const pa = order.get(a.turnId) ?? Number.MAX_SAFE_INTEGER
      const pb = order.get(b.turnId) ?? Number.MAX_SAFE_INTEGER
      return pa - pb
    })

    dedupeQueued(state)

    if (activeId) {
      state.activeTurnId = activeId
      // 正在执行的回合一定是"目前最后开始的"一个：登记序号，让随后晚到的
      // 上一个回合的 done 知道该插在它（及其用户消息）之前。
      noteTurnSeq(sessionId, activeId)
    }
  }

  // dedupeQueued 清掉同一 turnId 的重复排队项。
  //
  // 重复从两条通道产生：`queued` 事件（服务端回执）与提交响应（POST
  // /messages 的 id）。两者到达顺序不确定，只要中间有任何一步按不同 id
  // 各插了一条，队列里就会出现两条指向同一个回合的气泡——而 stream_started
  // 只摘得掉一条，剩下那条永远显示"排队中"。这里做一次幂等收敛。
  function dedupeQueued(state: SessionState): void {
    const seen = new Set<string>()
    state.queued = state.queued.filter(q => {
      if (seen.has(q.turnId)) return false
      seen.add(q.turnId)
      return true
    })
  }

  // rekeyQueuedAttachments 把附件清单从临时 id 挪到正式 turnId 上。
  function rekeyQueuedAttachments(from: string, to: string): void {
    if (!from || !to || from === to) return
    const att = queuedAttachments.get(from)
    if (!att) return
    queuedAttachments.delete(from)
    if (!queuedAttachments.has(to)) queuedAttachments.set(to, att)
  }

  // adoptClaimedTurn 为一条刚被服务端认领的回合找本地排队镜像。
  //
  // turnId 精确匹配是常态。匹配不到时只剩一种合理解释：这条消息的提交响应
  // （POST /messages 的 JSON）还没回来，本地气泡仍挂着 local_* 前缀——SSE 与
  // HTTP 是两条独立通道，服务端完全可能先广播 stream_started、后返回响应。
  // 此时按 turnId 必然比不中，气泡就永久停在"排队中"（而消息其实已经在跑）。
  //
  // 退化为"按内容匹配，再退化到最早的一条本地占位"：服务端严格 FIFO 认领，
  // 最早的本地占位必然对应最早被认领的回合。stream_started 带的是 120 字预览，
  // 所以只比前缀。
  function adoptClaimedTurn(state: SessionState, turnId: string, serverContent: string): QueuedMessage | undefined {
    if (turnId) {
      const exact = state.queued.find(q => q.turnId === turnId)
      if (exact) return exact
    }
    const locals = state.queued.filter(q => q.turnId.startsWith('local_'))
    if (!locals.length) {
      // 没有本地占位（服务于旧版/无 id 事件）：退回第一条待执行的。
      return turnId ? undefined : state.queued.find(q => q.status === 'queued')
    }
    const preview = String(serverContent || '').trim().replace(/…$/, '')
    if (preview) {
      const byContent = locals.find(q => q.content.trim().startsWith(preview))
      if (byContent) return byContent
    }
    return locals[0]
  }

  // settleSubmittedTurn 把本地占位对齐到服务端 turnId。
  //
  // 关键点：提交响应可能**晚于** SSE 的 stream_started 到达。那种情况下这条
  // 消息已经被认领（用户气泡已固化、流式渲染已接管），本地占位必须直接丢弃，
  // 绝不能再改名成"排队中"——否则界面上就是"消息已发送、却还挂在排队列表"。
  function settleSubmittedTurn(state: SessionState, localId: string, serverId: string): void {
    if (!serverId) return
    const item = state.queued.find(q => q.turnId === localId)
    if (!item) return
    const claimed = state.activeTurnId === serverId
      || state.messages.some(m => m.id === `user_${serverId}` || m.id === `assistant_${serverId}`)
    if (claimed) {
      state.queued = state.queued.filter(q => q !== item)
      // 回合已被认领：附件清单**不能跟着占位一起删**。气泡要么已经固化
      // （promote 时已释放），要么马上由 stream_started 固化——那一秒里它
      // 仍需从这张表里取引用文件/附件，否则气泡只剩正文，chip 要等刷新才出现。
      // 换到正式 turnId 上留一手，由 promote 用完释放（回合结束也会兜底清理）。
      rekeyQueuedAttachments(localId, serverId)
      queuedAttachments.delete(localId)
      return
    }
    item.turnId = serverId
    rekeyQueuedAttachments(localId, serverId)
  }

  // retryOf 可空：非空表示这是一次「重新发送」，值是原排队项 id，服务端会
  // 在入队前先摘掉它（见 handleSessionStream 里的 retry_of 处理）。
  async function sendMessage(content: string, images?: string[], files?: sessionsApi.UploadedFile[], imageUrls?: string[], imageNames?: string[], attachments?: sessionsApi.UploadedFile[], retryOf?: string, references?: sessionsApi.ChatFileRef[]): Promise<void> {
    if (!activeSessionId.value) {
      const session = await createSession()
      if (!session) return
    }

    const sessionId = activeSessionId.value!
    const state = getOrCreateSessionState(sessionId)

    // 本地乐观插入排队项，立刻可见（避免"点了发送但界面没反应"）。
    // turnId 先占位（local_ 前缀），服务端 queued 事件回来后替换成真实 ID。
    const localId = `local_${++localQueuedCounter}`
    state.queued.push({
      turnId: localId,
      content,
      status: 'queued',
      createdAt: Date.now(),
      position: 0,
    })
    // 附件跟随排队项展示，保证本地不丢缩略图（服务端落库时同样带上引用）。
    const pendingFiles = attachments && attachments.length ? attachments : files
    if (pendingFiles?.length) queuedAttachments.set(localId, pendingFiles)
    // 提交确认：stream_started 之前所有恢复机制都不覆盖这段状态，必须在
    // 这里登记，否则提交流半死时界面会永久停在"什么都没有"。
    scheduleSubmitConfirm(sessionId, localId, content)

    if (!state.streaming) {
      // 空闲提交：清空上一轮流式残留，让本回合从干净状态开始。
      state.streamContent = ''
      state.streamBuffer = ''
      state.toolCalls = []
      state.streamingSegments = []
      state.lastStreamSegEnd = 0
      state.taskProgress = null
      state.pendingApprovals = []
      state.pendingClarifications = []
    }
    error.value = null

    // 新请求马上会建立/复用连接，断线恢复轮询必须停掉，否则两者互相干扰。
    // 同时解除"停止抑制"：用户重新开始对话，自动恢复能力要回来。
    sessionStoppedAt.delete(sessionId)
    stopStreamRecovery(sessionId)
    sessionLastEventAt.delete(sessionId)
    sessionStallStrikes.delete(sessionId)
    if (sessionFlushTimers.value[sessionId]) {
      clearTimeout(sessionFlushTimers.value[sessionId]!)
      sessionFlushTimers.value = { ...sessionFlushTimers.value, [sessionId]: null }
    }

    // 已经不 streaming 却还挂着旧连接（上一轮结束后未关闭 / 附着遗留）：
    // 关掉它并重新建流，避免在陈旧连接上等待。
    if (!state.streaming && sessionEventSources.value[sessionId]) {
      sessionEventSources.value[sessionId]!.close()
      sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
    }

    try {
      if (sessionEventSources.value[sessionId]) {
        // 回合进行中：复用现有连接入队。当前回合的渲染因此不会被打断。
        // 注意 /messages 是"入队即返回"的 JSON 接口，不会像 /stream 那样在
        // 这条流上回 queued 事件——因此必须用返回的 id 手动替换本地占位，
        // 否则 local_* 占位永远变不回真实 turnId，留下"幽灵排队气泡"。
        const resp = await sessionsApi.submitMessage(sessionId, content, images, files, imageUrls, imageNames, retryOf, references)
        // 服务端回报"本回合没有 SSE 监听者"：当前这条连接对象即使还挂着，
        // 也收不到 worker 广播的任何事件（它们只会走无人监听兜底落库）。
        // 拆掉半死连接并立刻补挂附着流，位点之后的事件由服务端补发。
        if (resp.stream_required) {
          const stale = sessionEventSources.value[sessionId]
          if (stale) {
            stale.close()
            sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
          }
          ensureStreamListener(sessionId)
        }
        if (resp.duplicate) {
          // 服务端判定与队列中某条重复：本次提交并入已有项，未新插入。
          // 已有项若是本地排队气泡（弱网重试场景），撤掉刚 push 的占位即可；
          // 若本地没有对应气泡（另一台设备排的），用返回 id 对齐占位。
          //
          // 注意不能只把 turnId 改名就完事：这条可能已经在执行了（服务端先
          // 认领、响应后到），改名会留下一条"排队中"的幽灵气泡。
          const clash = resp.id ? state.queued.some((q) => q.turnId === resp.id) : false
          if (clash) {
            state.queued = state.queued.filter((q) => q.turnId !== localId)
            queuedAttachments.delete(localId)
          } else if (resp.id) {
            settleSubmittedTurn(state, localId, resp.id)
          }
          return
        }
        if (resp.id) settleSubmittedTurn(state, localId, resp.id)
      } else {
        // 带上已有位点：若上一条连接刚断、用户立刻重发，断线窗口内服务端
        // 产生的事件会按位点补发回来，正文不会凭空缺一段。
        const eventSource = sessionsApi.streamChat(
          sessionId, content, images, files, imageUrls, imageNames, retryOf, false,
          currentStreamOffset(sessionId), references,
        )
        sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: eventSource }
        attachStreamHandlers(sessionId, eventSource, localId)
      }
    } catch (e) {
      clearSubmitPending(sessionId, localId)
      // 提交失败：撤掉本地占位，避免留下"永远排队中"的幽灵气泡
      state.queued = state.queued.filter(q => q.turnId !== localId)
      queuedAttachments.delete(localId)
      const errMsg = e instanceof Error ? e.message : 'Unknown error'
      if (errMsg.includes('aborted') || errMsg.includes('abort')) {
        return
      }
      error.value = { message: 'Failed to send message: ' + errMsg }
    }
  }

  // guideMessage 引导（steer）：回合进行中把这条消息注入运行中的回合——
  // 模型在下一次 LLM 调用前看到它并调整方向，生成不被打断。
  //
  // 与 sendMessage 的本质差异：引导不进排队气泡，而是直接作为一条用户消息
  // 出现在对话流里（它"已被发出"——服务端即刻注入 agent 并落库）。
  //
  // 去重：这条引导会从**两条异步通道**回到本标签页——提交响应（带服务端 id）
  // 与 guide_added 广播（同一个 id，推给所有监听连接），到达顺序不确定。
  // 三条写入路径（乐观气泡 / 响应固化 / 广播补气泡）的判定统一收敛在
  // utils/guideMessages.ts 的纯函数里，两个方向都必须幂等；否则会出现同一句话
  // 两个气泡（"引导发了两次"），且两条 id 相同。
  async function guideMessage(content: string): Promise<void> {
    if (!activeSessionId.value) return
    const sessionId = activeSessionId.value
    const state = getOrCreateSessionState(sessionId)

    // 乐观插入用户消息气泡（引导"已发出"，不占排队位）。
    const localId = `${GUIDE_LOCAL_PREFIX}${++localQueuedCounter}`
    state.messages.push({
      id: localId,
      role: 'user',
      content,
      timestamp: new Date().toISOString(),
      session_id: sessionId,
    } as sessionsApi.Message)
    error.value = null

    try {
      const resp = await sessionsApi.submitGuide(sessionId, content)
      if (resp.guided) {
        applyGuidePlan(state, planGuideSettle(state.messages, localId, resp.id || ''))
        return
      }
      // 回落：服务端无法注入（回合恰好结束），已把消息当普通消息入队。
      // 撤掉消息气泡，转回排队项，语义与普通发送完全对齐。
      state.messages = state.messages.filter(m => m.id !== localId)
      if (resp.duplicate) {
        // 与队列中已有项重复：并入已有项，本地不再重复插气泡。
        return
      }
      const fallbackTurnId = resp.id || `local_${++localQueuedCounter}`
      state.queued.push({
        turnId: fallbackTurnId,
        content,
        status: 'queued',
        createdAt: Date.now(),
        position: 0,
      })
    } catch (e) {
      // 提交失败：撤掉乐观气泡
      state.messages = state.messages.filter(m => m.id !== localId)
      const errMsg = e instanceof Error ? e.message : 'Unknown error'
      if (errMsg.includes('aborted') || errMsg.includes('abort')) {
        return
      }
      error.value = { message: 'Failed to send guide: ' + errMsg }
    }
  }

  // attachStreamHandlers 把 SSE 事件处理逻辑挂到一条流上。抽成独立函数是因为
  // 现在有多条入口需要挂同一套处理（新提交、续接已有回合、断线重连）。
  function attachStreamHandlers(sessionId: string, eventSource: sessionsApi.ChatStream, localId?: string): void {
    const state = getOrCreateSessionState(sessionId)
    let myLocalId = localId || ''
    // 提交流（localId 非空）在收到服务端第一帧之前，任何断开都只意味着
    // "这条消息没被接受"，而不是"回合中断需要恢复"。附着/续传流没有本地
    // 提交，一律按已确认处理，保持原有恢复逻辑不变。
    let submitConfirmed = !myLocalId

    eventSource.onmessage = (event) => {
        // 只用于区分"消息没发出去"与"回合中断"：服务端给出任何业务帧就
        // 说明本次提交已被接受，此后断开走断线恢复而不是提交失败。
        // 心跳（ping）不算——半死连接可能只收得到 ping，本回合的
        // stream_started/delta 却永远推不过来。
        // 刻意**不清除**提交确认定时器：connected / queued 只证明消息入了队，
        // 不证明事件有承接者，12s 的对账窗口必须照常跑完。
        if (!submitConfirmed) {
          let isPing = false
          try {
            isPing = JSON.parse(event.data)?.type === 'ping'
          } catch { /* [DONE] 等非 JSON 帧按业务帧处理 */ }
          if (!isPing) submitConfirmed = true
        }
        // 位点随每条带 id 的事件推进（心跳/控制帧不带 id，不会推进它）。这里在
        // 连接之外另存一份：连接被浏览器直接丢弃时（切后台、锁屏）不会触发
        // 任何回调，只有这份记录还留着断点，切回前台才能接着续。
        //
        // 去重**只对带 id 的帧生效**（event.seq > 0）。曾经这里用
        // getLastEventId() 取位点——它在无 id 帧上返回的是连接初值（提交时
        // 带的旧 since），而队列被回收重建后服务端 seq 从 0 重新计数，于是
        // resync（告知"位点失效请对账"的救命控制帧，不带 id）和 seq=1,2,3…
        // 的新事件全部被 "n <= rendered" 判成已渲染而逐帧丢弃：服务端把回合
        // 跑完，界面永远停在"排队中"，直到用户手动打断才通过对账看到结果。
        // 无 id 帧不可能是重放重复（它们根本不在可续传的事件流里），必须放行。
        {
          sessionLastEventAt.set(sessionId, Date.now())
          const n = event.seq
          if (n > 0) {
            // 重放去重：id <= 已渲染位点的事件必定已经上过屏。重连补发时位点
            // 若落后于实际渲染位置，服务端重放的旧事件会整段再来一遍——工具
            // 卡、正文、done 全部翻倍。按 seq 丢弃是唯一可靠的幂等手段
            // （事件本身不带可判重的业务键）。
            const rendered = sessionRenderedSeq.get(sessionId) || 0
            if (n <= rendered) return

            // 缺口检测：seq 跳跃超过 1 说明中间有事件被服务端丢弃（缓冲满
            // 时 appendEvent 会放弃投递，见 internal/server/chatqueue.go）。
            // 心跳帧不带 id、不会推进位点，所以看门狗对此无感——若不主动
            // 拆穿，正文会停在半截、界面一直转圈，刷新才发现服务端早已完成。
            // 注意 rendered === 0 时不能判断跳号：重连补发的第一条事件 seq
            // 本就可能大于 1（此前事件已渲染但 rendered 记录因故清零），
            // 误判会导致无谓的反复拆线。
            if (rendered > 0 && n > rendered + 1) {
              void recoverFromGap(sessionId)
              // 位点停在 rendered，本条事件也不处理：续传会从 rendered 之后
              // 按序重放（含本条），既补上缺口又不会让本条 delta 被追加两次。
              // 万一续传建流失败，轮询兜底会在回合落库后用最终消息对账。
              return
            }

            sessionRenderedSeq.set(sessionId, n)
            if (n > (sessionStreamOffsets.get(sessionId) || 0)) {
              sessionStreamOffsets.set(sessionId, n)
            }
          }
        }

        // Handle legacy [DONE] signal (now backend sends {"done":true}, but keep for safety)
        if (event.data === '[DONE]') {
          if (sessionFlushTimers.value[sessionId]) {
            clearTimeout(sessionFlushTimers.value[sessionId]!)
            sessionFlushTimers.value = { ...sessionFlushTimers.value, [sessionId]: null }
          }
          flushStreamBuffer(sessionId)
          if (sessionEventSources.value[sessionId]) {
            sessionEventSources.value[sessionId]!.close()
            sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
          }
          state.streaming = false
          state.taskProgress = null
          if (state.streamContent) {
            pushTextSegmentIfNeeded(sessionId)
            const finalToolCalls = [...state.toolCalls]
            const finalTimeline = [...state.streamingSegments]
            state.messages.push({
              id: Date.now().toString(),
              role: 'assistant' as const,
              content: state.streamContent,
              timestamp: new Date().toISOString(),
              session_id: sessionId,
              tool_calls_snapshot: finalToolCalls as unknown[],
              streaming_timeline_snapshot: finalTimeline as unknown[],
            })
            state.streamContent = ''
            refreshSessionEntry(sessionId)
          }
          return
        }

        try {
          const data = JSON.parse(event.data)

          // queued：服务端已把消息放进队列，回传队列项 ID 与位置。
          // 用服务端 ID 替换本地占位，后续 stream_started/done 才能对齐。
          if (data.type === 'queued') {
            const turnId = String(data.id || '')
            const item = myLocalId
              ? state.queued.find(q => q.turnId === myLocalId)
              : undefined
            if (item && turnId) {
              const from = myLocalId
              item.turnId = turnId
              item.position = data.position || 0
              // 附件跟着换键：否则排队区的缩略图与「重新发送」还原的附件都会丢。
              rekeyQueuedAttachments(from, turnId)
              myLocalId = turnId
              // 附着模式下服务端可能重发已存在的排队项：同 ID 只保留一条。
              // 两条同 turnId 的气泡只有一条会被 stream_started 摘掉，另一条
              // 会永远停在"排队中"。
              dedupeQueued(state)
            } else if (turnId && !state.queued.some(q => q.turnId === turnId)) {
              // 恢复场景：本地没有对应占位（例如刷新页面后重新附着），
              // 按服务端快照补一条排队气泡，保证用户看得见"还有几条在等"。
              state.queued.push({
                turnId,
                content: data.content || '',
                status: 'queued',
                createdAt: (data.created_at || 0) * 1000 || Date.now(),
                position: data.position || 0,
              })
            }
            return
          }

          // stream_started：某个回合开始执行。started=false 是附着连接的
          // "此刻没有回合在跑"应答（不是错误，也不结束连接）。
          if (data.type === 'stream_started') {
            if (data.started === false) {
              return
            }
            // 本回合的起点（unix 秒）：优先服务端随事件下发的认领时刻
            // （active_started_at），它才是"已执行时长"的权威口径。缺它时
            // （旧版服务端 / 竞态窗口）用本端收到事件的时刻兜底。
            //
            // 这里必须把起点写进会话状态、而不是只让组件自己起一个本地
            // 计数器：本地计数器以"streaming 变 true"为重置条件，切换会话时
            // streaming 会 false→true，切回来就归零——用户看到的就是
            // "切换 session 后执行时间从头开始计"。写进会话状态后，切走再
            // 回来读到的仍是同一个起点。
            {
              const serverStartedAt = Number(data.active_started_at || 0)
              if (serverStartedAt > 0) {
                // 服务端口径优先，但取更早者：重连/重放时本地可能已有更早的
                // 兜底值，取 min 可避免时长突然回跳。
                state.activeTurnStartedAt = state.activeTurnStartedAt > 0
                  ? Math.min(state.activeTurnStartedAt, serverStartedAt)
                  : serverStartedAt
              } else if (state.activeTurnStartedAt === 0) {
                state.activeTurnStartedAt = Math.floor(Date.now() / 1000)
              }
            }
            // 下一条排队消息已经开始执行，看门狗的职责完成。
            stopQueueWatchdog(sessionId)
            const turnId = String(data.id || '')
            // 本条流对应的排队项转入"执行中"；其余项的排队位置前移。
            //
            // 不能用 `find(q => q.turnId === turnId)` 硬匹配：提交响应与 SSE 是
            // 两条通道，服务端可能先广播 stream_started、后返回 /messages 的
            // JSON。那一刻本地气泡还是 local_* 前缀，硬匹配必然落空，气泡就
            // 永久停在"排队中"——而消息其实已经在执行了。见 adoptClaimedTurn。
            const mine = adoptClaimedTurn(state, turnId, String(data.content || ''))
            if (mine) {
              const claimedId = mine.turnId
              mine.status = 'running'
              // 本地占位被认领：先把 turnId 归位（后面 activeTurnId / done
              // 的配对、附件换键都依赖它）。
              if (turnId && turnId !== claimedId) {
                rekeyQueuedAttachments(claimedId, turnId)
                mine.turnId = turnId
              }
              state.activeTurnId = mine.turnId
              state.queued = state.queued.filter(q => q !== mine)
              // 排队项转入流式渲染：把它从"排队气泡"移出，内容由 delta 重建。
              startStreamingFromQueued(sessionId, mine)
            } else {
              state.activeTurnId = turnId
              // 登记本回合的执行先后：即使拿不到 content（没有可固化的用户
              // 气泡），done 落位时也要知道它前面还压着更晚的回合。
              noteTurnSeq(sessionId, turnId)
              state.streaming = true
              // 附着/重连到已在执行的回合：本地没有排队项可迁移（刷新后队列
              // 已清空），但服务端在 stream_started 里带了内容，据它补一条
              // 用户消息，否则重连后同样只剩回答、看不到问题。
              if (turnId && data.content) {
                promoteQueuedToMessage(state, sessionId, {
                  turnId,
                  content: String(data.content),
                  status: 'running',
                  createdAt: Date.now(),
                  position: 0,
                })
              }
            }
            return
          }

          // queue_changed：别的连接（另一台设备 / 另一个标签页）增删改了
          // 队列。用服务端快照对齐本地排队镜像，保证多端一致。
          if (data.type === 'queue_changed') {
            syncQueuedFromServer(sessionId, data.queued || [], String(data.active_id || ''), Number(data.active_started_at || 0))
            return
          }

          // guide_added：一条引导注入成功，广播给本会话所有监听连接（可能是
          // 本标签页自己刚发的，也可能是别的设备/标签页发的）。
          //
          // 去重规则见 utils/guideMessages.ts：本标签页自己发的那条有乐观气泡，
          // 广播先到时要**认领**它（adopt）而不是再补一条——原先只比对
          // `user_<id>`，乐观气泡的键是 `guide_local_<n>`，必然比不中，于是
          // 广播补一条、响应再把乐观气泡改名成同一个 id，同一句话两个气泡。
          if (data.type === 'guide_added') {
            const guideId = String(data.id || '')
            const guideContent = String(data.content || '')
            const plan = planGuideBroadcast(state.messages, guideId, guideContent)
            if (plan.kind === 'push') {
              state.messages.push({
                id: `user_${guideId}`,
                role: 'user',
                content: guideContent,
                timestamp: new Date().toISOString(),
                session_id: sessionId,
              } as sessionsApi.Message)
            } else {
              applyGuidePlan(state, plan)
            }
            return
          }

          if (data.type === 'progress') {
            state.taskProgress = {
              phase: data.phase || 'executing',
              detail: data.detail || '',
              percent: data.percent || 0,
              iteration: data.iteration || 0,
              maxIterations: data.maxIterations || 0,
              tokensUsed: data.tokensUsed || 0,
              tokensRemaining: data.tokensRemaining || 0,
            }
            return
          }

          // resync：服务端明确告知"你报的位点已不可用，这一段补不回来了"
          // （断线太久 / 事件被裁剪 / 队列被回收重建）。必须回到服务端状态
          // 重新对齐，否则本地正文会带着一段永久缺口，而且用户与后续上下文
          // 都不知道究竟少了什么。
          if (data.type === 'resync') {
            // 服务端宣告旧位点失效：队列可能已被回收重建、seq 从头计数。
            // 已渲染位点必须一并清零，否则重建后的小序号事件会被上面的
            // 重放去重全部误丢——那比重复渲染严重得多（正文永远不再增长）。
            // resync 本身不带 id（服务端 writeSSE 直发），不会被去重吞掉。
            sessionRenderedSeq.delete(sessionId)
            void resyncTurnFromServer(sessionId)
            return
          }

          // gap：服务端 appendEvent 因监听缓冲满被动丢弃了事件。与 resync
          // 不同，缺口事件仍在补发日志里，可以从已渲染位点精确续传补齐。
          // gap 帧不带 id，不会被重放去重吞掉；按序重放由 recoverFromGap
          // 触发的续传完成，这里只负责启动恢复。
          if (data.type === 'gap') {
            void recoverFromGap(sessionId)
            return
          }

          if (data.type === 'ping') {
            return
          }

          if (data.type === 'tool_start') {
            if (sessionFlushTimers.value[sessionId]) {
              clearTimeout(sessionFlushTimers.value[sessionId]!)
              sessionFlushTimers.value = { ...sessionFlushTimers.value, [sessionId]: null }
            }
            flushStreamBuffer(sessionId)
            
            const id = `tc_${++toolCallIdCounter}`
            const argsVal = data.args ?? ''
            const argsText = typeof argsVal === 'string' ? argsVal : JSON.stringify(argsVal)
            state.toolCalls.push({
              id,
              name: data.name,
              args: argsText,
              args_text: data.args_text || argsText,
              status: 'running',
              file_ops: data.file_ops || [],
            })
            pushToolSegment(sessionId, id)
            return
          }

          if (data.type === 'tool_result') {
            const tc = state.toolCalls.find(t => t.name === data.name && t.status === 'running')
            const fileOpsFromResult = data.file_ops || []
            if (tc) {
              tc.success = data.success
              tc.duration = data.duration
              tc.content = data.content
              tc.status = data.success ? 'completed' : 'error'
              // 合并 tool_start 的 file_ops 和 tool_result 的 file_ops
              const mergedOps = [...(tc.file_ops || []), ...fileOpsFromResult]
              const seen = new Set<string>()
              tc.file_ops = mergedOps.filter(op => {
                const k = `${op.action}|${op.path}`
                if (seen.has(k)) return false
                seen.add(k)
                return true
              })
              tc.todo_changed = !!data.todo_changed
            } else {
              state.toolCalls.push({
                id: `tc_${++toolCallIdCounter}`,
                name: data.name,
                args: '',
                success: data.success,
                duration: data.duration,
                content: data.content,
                status: data.success ? 'completed' : 'error',
                file_ops: fileOpsFromResult,
                todo_changed: !!data.todo_changed,
              })
            }
            if (data.todo_changed) {
              emitTodoChanged()
            }
            return
          }

          // MCP Apps 交互卡片：紧跟在 tool_result 之后到达，挂到最近一条同名
          // 工具调用上；ProcessBlock 据此渲染沙箱 iframe 卡片。
          if (data.type === 'tool_ui') {
            const ui = data.ui as ToolUI | undefined
            if (ui && ui.resource_uri) {
              for (let i = state.toolCalls.length - 1; i >= 0; i--) {
                if (state.toolCalls[i].name === data.name) {
                  state.toolCalls[i].ui = ui
                  break
                }
              }
            }
            return
          }

          // 审批请求：后端在 ApprovalHook 创建 pending 时通过 SSE 推送，
          // 前端在对话流内渲染审批卡片，用户点击批准/拒绝后调用 resolve API。
          if (data.type === 'approval_required') {
            const card: PendingApprovalCard = {
              id: data.id || '',
              command: data.command || '',
              riskLevel: data.risk_level || data.riskLevel || 'low',
              reason: data.reason || '',
              context: data.context || '',
              workDir: data.work_dir || data.workDir || '',
              createdAt: data.created_at || Math.floor(Date.now() / 1000),
              expiresAt: data.expires_at || 0,
              status: 'pending',
            }
            // 同一 id 不重复插入（避免重复推送造成多张卡片）
            const exists = state.pendingApprovals.some(p => p.id === card.id)
            if (!exists) {
              state.pendingApprovals.push(card)
            }
            return
          }

          // 澄清请求：AI 需求不明确时调用 clarify 工具，后端推送本事件，
          // 前端渲染澄清卡片（选项按钮 + 追加说明），用户答复后回合恢复。
          if (data.type === 'clarify_required') {
            const card: PendingClarificationCard = {
              id: data.id || '',
              question: data.question || '',
              options: Array.isArray(data.options) ? data.options : [],
              context: data.context || '',
              multiSelect: !!data.multi_select,
              header: data.header || '',
              createdAt: data.created_at || Math.floor(Date.now() / 1000),
              expiresAt: data.expires_at || 0,
              status: 'pending',
            }
            if (!card.id) return
            const exists = state.pendingClarifications.some(c => c.id === card.id)
            if (!exists) {
              state.pendingClarifications.push(card)
            }
            return
          }

          // 澄清已终结（回合被取消/等待超时/用户在其他端关闭）：后端已删除
          // pending，前端若不移除卡片，答复/关闭均会 404，变成永久死卡片。
          if (data.type === 'clarify_closed') {
            if (data.id) {
              markClarifyExpired(sessionId, data.id)
            }
            return
          }

          if (data.error) {
            state.streaming = false
            state.taskProgress = null

            if (sessionFlushTimers.value[sessionId]) {
              clearTimeout(sessionFlushTimers.value[sessionId]!)
              sessionFlushTimers.value = { ...sessionFlushTimers.value, [sessionId]: null }
            }
            flushStreamBuffer(sessionId)
            // error only ends this turn. Wait for done before deciding whether
            // to close the connection; queued turns still reuse this stream.
            pushTextSegmentIfNeeded(sessionId)
            const errToolCalls = [...state.toolCalls]
            const errTimeline = [...state.streamingSegments]
            const errContent = state.streamContent
            // Even a failure before the first token needs a visible reply.
            {
              let msgContent = errContent || ''
              if (!msgContent && errToolCalls.length > 0) {
                const steps = errToolCalls.map(tc => {
                  const mark = tc.status === 'error' ? '✗' : '✓'
                  return `- ${mark} ${tc.name}`
                }).join('\n')
                msgContent = `⚠️ The conversation failed mid-turn (${data.error}); operations completed before the failure:\n\n${steps}`
              } else if (!msgContent.includes('⚠️ This turn was interrupted:')) {
                msgContent += `\n\n⚠️ The conversation failed mid-turn (${data.error})`
              }
              const errId = state.activeTurnId ? `assistant_${state.activeTurnId}` : `assistant_err_${Date.now()}`
              if (!state.messages.some(m => m.id === errId)) {
                pushAssistantInTurnOrder(state, sessionId, state.activeTurnId, {
                  id: errId,
                  role: 'assistant' as const,
                  content: msgContent,
                  timestamp: new Date().toISOString(),
                  session_id: sessionId,
                  tool_calls_snapshot: errToolCalls as unknown[],
                  streaming_timeline_snapshot: errTimeline as unknown[],
                })
              }
            }
            state.streamContent = ''
            state.streamBuffer = ''
            state.toolCalls = []
            state.streamingSegments = []
            state.lastStreamSegEnd = 0
            nextTick(() => refreshSessionEntry(sessionId))

            error.value = { message: data.error }
            console.error('Stream error:', data.error)
            return
          }

          if (data.delta) {
            state.streamBuffer += data.delta
            
            if (!sessionFlushTimers.value[sessionId]) {
              const timer = setTimeout(() => {
                flushStreamBuffer(sessionId)
              }, STREAM_FLUSH_INTERVAL)
              sessionFlushTimers.value = { ...sessionFlushTimers.value, [sessionId]: timer }
            }
          }
          
          if (data.done) {
            if (sessionFlushTimers.value[sessionId]) {
              clearTimeout(sessionFlushTimers.value[sessionId]!)
              sessionFlushTimers.value = { ...sessionFlushTimers.value, [sessionId]: null }
            }

            flushStreamBuffer(sessionId)

            // 本回合的 turnId 先取出来：下面既要用它做回答消息的稳定 id，
            // 也要用它清掉可能残留的排队镜像。
            const doneTurnId = String(data.turn_id || '')
            const assistantId = doneTurnId ? `assistant_${doneTurnId}` : `assistant_${Date.now()}`

            // 防御：本回合的排队镜像若还挂在列表里（stream_started 丢失、
            // 或提交响应晚到后改名成正式 id），直接摘掉。done 已经证明它
            // 跑完了，留着就是"消息已发送、却还显示在排队列表"。
            if (doneTurnId) {
              const staleIdx = state.queued.findIndex(q => q.turnId === doneTurnId)
              if (staleIdx >= 0) {
                queuedAttachments.delete(state.queued[staleIdx].turnId)
                state.queued.splice(staleIdx, 1)
              }
              // 回合已收尾：这条回合的附件清单无论如何都不会再用到（用户气泡
              // 在 stream_started 时就已固化）。此前只在"镜像还挂在队列里"时
              // 才删，认领后被摘掉镜像的那些回合会把它一直留在内存里。
              queuedAttachments.delete(doneTurnId)
            }

            // 先恢复按钮状态，让用户可以立即操作。注意：排队队列非空时
            // 连接必须保留——服务端 worker 会立刻开始执行下一条排队消息并
            // 在同一条流上继续推 stream_started/delta，拆掉连接就看不到它。
            //
            // 判断依据以服务端的 queue_idle 为准（它由 worker 在本回合收尾时
            // 计算，是唯一权威）：只有它说"队列真的空了"才关连接。
            //
            // 为什么不能只看本地 state.queued：正在执行的这一条在
            // stream_started 时就已经被移出 queued 了，所以"回合跑完 + 后排
            // 消息还没在当前连接上被认领"的时刻，本地看起来是空的，连接就会
            // 被误关 —— 结果就是服务端紧接着执行的下一条推不出来，用户看到
            // "消息执行完了，队列消息没有自动发送"。
            const serverPending = Number(data.queue_depth ?? data.queued_count ?? 0) || 0
            const queueIdle = data.queue_idle === undefined ? serverPending === 0 : !!data.queue_idle
            const hasMoreQueued = !queueIdle || state.queued.length > 0
            state.streaming = false
            state.taskProgress = null
            state.activeTurnId = ''
            state.activeTurnStartedAt = 0

            if (!hasMoreQueued && sessionEventSources.value[sessionId]) {
              sessionEventSources.value[sessionId]!.close()
              sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
            } else if (hasMoreQueued) {
              // 还有待执行消息：连接会由服务端继续复用推下一条。但为防
              // 服务端 worker 已回收 / 消息被取消导致永远没动静，挂一个
              // 看门狗兜底对齐队列快照。
              scheduleQueueWatchdog(sessionId)
            }

            // 立即把本回合的回答推进 messages，**不能放进 nextTick**。
            //
            // 这里曾经用 nextTick(...) 包着 push，理由是"让按钮切换先渲染"。
            // 但 nextTick 是延后回调，而下一条排队消息的 stream_started 到达时
            // promoteQueuedToMessage 是**同步** push 用户消息的。两者一快一慢，
            // 只要下一条的 stream_started 先于本回合的 nextTick 刷新落地，用户
            // 消息就会插到本条回答**前面**——表现就是对话顺序错乱：
            // 问题2 出现在 回答1 之前。
            //
            // 顺序正确性优先于渲染时机：push 是纯数据操作，同步执行不会造成
            // 视觉问题（按钮状态已在上方同步改完）。
            //
            // 正常 done 到达即代表回合已收尾：解除"停止抑制"，恢复该会话后续
            // 的自动恢复能力。
            sessionStoppedAt.delete(sessionId)
            // done 到达说明这条连接是活的：清空停滞计数，避免看门狗在下一轮
            // 把刚正常收尾的连接当成"半死连接"又拆一次。
            sessionStallStrikes.delete(sessionId)
            const finalContent = state.streamContent
            pushTextSegmentIfNeeded(sessionId)
            // done 意味着回合已正常收尾：此时仍处于 running 的工具调用说明
            // 它的 tool_result 事件丢了（或尚未到达就被收尾）。不处理的话，
            // 这条快照进历史后会永远显示转圈。done 是正常终态，标记为完成。
            for (const tc of state.toolCalls) {
              if (tc.status === 'running') {
                tc.status = 'completed'
                tc.success = true
              }
            }
            const finalToolCalls = [...state.toolCalls]
            const finalTimeline = [...state.streamingSegments]
            // 后端 done 事件携带本轮"变更的文件"（快照 + diff），直接写入消息：
            // 无需等刷新，内存态消息的 file_ops 即为最终列表。
            const finalFileOps = (data.file_ops as unknown as sessionsApi.FileOp[] | undefined) || undefined
            // 回合总时长随 done 下发：立即写入内存态消息，"本回合耗时 X"不用等
            // 刷新/重新拉历史（持久化在服务端，历史接口回放时同样带回）。
            const turnElapsedMS = Number(data.turn_elapsed_ms || 0)
            // 用 turn_id 作稳定 id：既便于去重（同一 done 可能重放），也让
            // 顺序调试有据可查（能直接把消息对回服务端的队列项）。
            // doneTurnId / assistantId 已在本分支开头取出，此处直接复用。
            const existingAssistant = state.messages.find(m => m.id === assistantId)
            if (existingAssistant) {
              // error already materialized this reply; done still carries file changes.
              existingAssistant.file_ops = finalFileOps
              if (turnElapsedMS > 0) existingAssistant.turn_elapsed_ms = turnElapsedMS
            } else if (finalContent || finalToolCalls.length > 0) {
              pushAssistantInTurnOrder(state, sessionId, doneTurnId, {
                id: assistantId,
                role: 'assistant' as const,
                content: finalContent,
                timestamp: new Date().toISOString(),
                session_id: sessionId,
                file_ops: finalFileOps,
                tool_calls_snapshot: finalToolCalls as unknown[],
                streaming_timeline_snapshot: finalTimeline as unknown[],
                turn_elapsed_ms: turnElapsedMS > 0 ? turnElapsedMS : undefined,
              })
            }
            // 清空流式残留，为下一条排队消息腾出干净的渲染状态
            state.streamContent = ''
            state.streamBuffer = ''
            state.toolCalls = []
            state.streamingSegments = []
            state.lastStreamSegEnd = 0
            // 就地刷新侧栏这一条（标题/摘要/时间），不做整表刷新——
            // 每轮对话都整表刷一次会让侧栏闪一下并丢掉滚动位置与已加载历史。
            nextTick(() => refreshSessionEntry(sessionId))
          }
        } catch (e) {
          console.error('Failed to parse stream event:', e)
        }
      }

    eventSource.onerror = (err: unknown) => {
      if (myLocalId && !submitConfirmed) {
        // 提交流在服务端给出任何应答前就断了（401 / 网络不可达 / 入队前
        // 返回错误）：消息根本没发出去。此前这里会静默进入"断线恢复"，
        // 而 st.streaming 还是 false，恢复逻辑第一行就 return；本地占位
        // 稍后被 /running 的空快照删掉 —— 用户看到的就是"发送了，然后
        // 什么都没有，好像没发送过一样"。现在明确报错并撤掉占位。
        const st = sessionStates.value[sessionId]
        if (st) {
          st.queued = st.queued.filter(q => q.turnId !== myLocalId)
          queuedAttachments.delete(myLocalId)
        }
        clearSubmitPending(sessionId, myLocalId)
        // 这条提交流已经死了，必须从表里摘掉：否则用户"再发一遍"时
        // sendMessage 仍会认为已有连接而复用它走 /messages，撞在同一条
        // 死连接上，看起来就是"重发也没用"。摘掉后重发会重新建流并登记
        // 新的 sink，通常一次就能成功。
        const dead = sessionEventSources.value[sessionId]
        if (dead) {
          dead.close()
          sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
        }
        const detail = err instanceof Error ? err.message : String(err || 'unknown error')
        error.value = { message: 'Failed to send message: ' + detail }
        return
      }
      if (sessionFlushTimers.value[sessionId]) {
        clearTimeout(sessionFlushTimers.value[sessionId]!)
        sessionFlushTimers.value = { ...sessionFlushTimers.value, [sessionId]: null }
      }
      flushStreamBuffer(sessionId)

      // 先把位点落盘再丢弃连接对象：连接一 close，它携带的位点就随之消失，
      // 而重连要靠它才能只补缺失的那一段（而不是从头重来或干脆不补）。
      const resumeFrom = eventSource.getLastEventId()
      if (resumeFrom > 0) sessionStreamOffsets.set(sessionId, resumeFrom)

      if (sessionEventSources.value[sessionId]) {
        sessionEventSources.value[sessionId]!.close()
        sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
      }

      // 移动端切后台/锁屏会杀掉连接，但服务端回合与连接已解耦、
      // 会继续执行并落库。两条路并行：
      //   1. 立刻用位点续传——成功则正文继续实时增长（"从断点接上"）；
      //   2. 轮询兜底——续传连不上时，最坏也能在回合结束时拿到完整结果。
      // 续传会写入 sessionEventSources，轮询下一次 tick 便自行退出。
      tryAttachedResume(sessionId)
      startStreamRecovery(sessionId)
    }
  }

  // startStreamingFromQueued 把一条排队消息切换为流式渲染状态：
  // 清空上一轮的流式残留，让 delta 从零开始累积。
  //
  // 同时把这条用户消息**固化为正式消息**：排队气泡此前只是"待执行"的临时
  // 展示，一旦开始执行就必须变成对话历史的一部分，否则问答会只剩回答——
  // 用户看不到自己刚发的问题（消息落库在服务端，但内存态没有补上）。
  function startStreamingFromQueued(sessionId: string, item: QueuedMessage): void {
    const state = sessionStates.value[sessionId]
    if (!state) return
    state.streaming = true
    state.streamContent = ''
    state.streamBuffer = ''
    state.toolCalls = []
    state.streamingSegments = []
    state.lastStreamSegEnd = 0
    state.taskProgress = null
    state.pendingApprovals = []
    state.pendingClarifications = []
    // 排队气泡转为流式渲染：把它从队列里移除（内容会由 delta 重建），
    // 但保留 activeTurnId 关联，done 时才能对应上。
    state.activeTurnId = item.turnId
    promoteQueuedToMessage(state, sessionId, item)
  }

  // noteTurnSeq 给回合登记"已知执行先后"。只在本地第一次见到该回合时分配，
  // 重复调用（重连重放 / 多连接同时推同一条）保持原序号不变。
  function noteTurnSeq(sessionId: string, turnId: string): void {
    if (!turnId) return
    let seqs = sessionTurnSeq.get(sessionId)
    if (!seqs) {
      seqs = new Map()
      sessionTurnSeq.set(sessionId, seqs)
    }
    if (!seqs.has(turnId)) seqs.set(turnId, ++turnSeqCounter)
  }

  function turnSeqOf(sessionId: string, turnId: string): number {
    if (!turnId) return 0
    return sessionTurnSeq.get(sessionId)?.get(turnId) || 0
  }

  // messageTurnId 从消息 id 反解出回合 id。
  //
  // 三种形态并存：本地固化的用户气泡是 `user_<turnId>`，服务端落库的用户消息
  // 直接用裸 `<turnId>` 作 id（assistant 则统一是 `assistant_<turnId>`），
  // 因此裸 id 要原样返回。引导消息（`user_<guideId>`）、中断提示等不在回合
  // 表里，查到序号就是 0——它们由所属回合消费，不参与"更晚回合"的比较。
  function messageTurnId(id: string): string {
    if (id.startsWith('user_')) return id.slice('user_'.length)
    if (id.startsWith('assistant_')) return id.slice('assistant_'.length)
    return id
  }

  // pushAssistantInTurnOrder 把回答按**回合先后**放入 messages，而不是无脑 push。
  //
  // 典型场景（2026-11-24）：回合 A 还在跑时用户又发了 B（B 入队）。若 B 的
  // stream_started 先被本端处理、A 的 done 后到（跨连接 / 重连补发），
  // 直接 push 会得到 [userA, userB, replyA]，看上去就是"两条用户消息浮到最
  // 上面、回答对不上号"。按序号判断后 replyA 会被插到 userB 之前，
  // 任何到达顺序都能得到 [userA, replyA, userB]。
  function pushAssistantInTurnOrder(
    state: SessionState,
    sessionId: string,
    turnId: string,
    msg: sessionsApi.Message,
  ): void {
    const seq = turnSeqOf(sessionId, turnId)
    if (seq > 0) {
      for (let i = 0; i < state.messages.length; i++) {
        const other = turnSeqOf(sessionId, messageTurnId(state.messages[i].id))
        if (other > seq) {
          state.messages.splice(i, 0, msg)
          return
        }
      }
      state.messages.push(msg)
      return
    }
    // 序号未知（没看到过本回合的 stream_started，例如 done 由一条早已作废的
    // 连接补发）：退化为"紧跟在本回合用户消息之后、但在更晚回合的消息之前"。
    // 找不到自己的用户消息时保持原行为追加到末尾。
    const ownIdx = state.messages.findIndex(m => messageTurnId(m.id) === turnId)
    if (ownIdx >= 0) {
      let insertAt = -1
      for (let i = ownIdx + 1; i < state.messages.length; i++) {
        if (turnSeqOf(sessionId, messageTurnId(state.messages[i].id)) > 0) {
          insertAt = i
          break
        }
      }
      if (insertAt > ownIdx) {
        state.messages.splice(insertAt, 0, msg)
        return
      }
    }
    state.messages.push(msg)
  }

  // promoteQueuedToMessage 把一条排队项转成 messages 里的正式用户消息。
  //
  // 去重依据是 turnId 生成的稳定消息 id：同一条排队项只会被固化一次
  // （stream_started 可能因多连接/重放重复到达）。
  //
  // indexOfMessage 同时认 `user_<id>` 与原始 `<id>` 两种形态，后者对应
  // 「引导未被模型消费 → 服务端收尾把残留转成排队回合」：那条引导在注入时
  // 就已按原始 id 落库，页面刷新后 messages 由服务端历史重建（键是原始 id），
  // 若只比对 `user_<id>` 就会把同一句话再补一个气泡——用户看到"引导发了两次"。
  function promoteQueuedToMessage(state: SessionState, sessionId: string, item: QueuedMessage): void {
    // 回合在这里首次"上屏"，登记序号供后续回答落位使用（重复到达幂等）。
    noteTurnSeq(sessionId, item.turnId)
    const msgId = `user_${item.turnId}`
    const files = queuedAttachments.get(item.turnId)
    const existingIdx = indexOfMessage(state.messages, item.turnId)
    if (existingIdx >= 0) {
      // 这条气泡已经在屏幕上了。典型来源：本地排队占位曾丢过，stream_started
      // 只能按 `content`（TrimSpace 过、可能带 "…" 的预览）补一条纯文本气泡。
      // 这里用本地的完整正文与附件清单就地修正，否则：
      //   · 引用文件 / 图片的 chip 永远不出现，要等刷新从服务端历史回放才补上；
      //   · 正文停在预览版，与落库版本不一致，后续对账按内容匹配不上，会再补
      //     一条气泡（用户看到"同一条消息渲染了两次"）。
      const existing = state.messages[existingIdx]
      const sameText = (existing.content || '').trim() === (item.content || '').trim()
      if (item.content && item.content !== existing.content
        && (sameText || !existing.content || existing.content.endsWith('…'))) {
        existing.content = item.content
      }
      if (files?.length && !(existing.files && existing.files.length)) {
        existing.files = files
        queuedAttachments.delete(item.turnId)
      }
      return
    }
    const msg: sessionsApi.Message = {
      id: msgId,
      role: 'user',
      content: item.content,
      timestamp: new Date(item.createdAt || Date.now()).toISOString(),
      session_id: sessionId,
      // UploadedFile 结构上是 Partial<UploadedFile> 的超集，可直接赋给 files；
      // 渲染层只看 name/url/mime，与刷新后回放的服务端消息走同一条路径。
      files: files && files.length ? files : undefined,
    }
    state.messages.push(msg)
    // 附件已随消息固化，释放队列里的引用（否则长会话里会一直攒着）。
    queuedAttachments.delete(item.turnId)
  }

  // removeQueuedMessage 删除一条尚未执行的排队消息（本地 + 服务端）。
  //
  // 删除是"用户点名这一条"，与停止（清空全部 + 杀当前回合）不同：这里
  // 只动这一条，正在执行的回合继续跑。服务端返回 removed=false 表示该条
  // 已经被 worker 认领（来不及删），此时同样从本地队列移除——它已经转入
  // 流式渲染，留着排队气泡就是重复显示。
  async function removeQueuedMessage(sessionId: string, turnId: string): Promise<boolean> {
    const state = sessionStates.value[sessionId]
    if (!state) return false

    // 本地占位（服务端还没认领）不需要请求：直接从本地删除即可，
    // 但为避免"幽灵提交"，仍调用服务端接口做 best-effort 清理。
    const isLocal = turnId.startsWith('local_')
    try {
      if (!isLocal) await sessionsApi.removeQueuedTurn(sessionId, turnId)
    } catch {
      // 网络失败不阻塞本地删除：服务端队列会在下次 /running 对账时收敛
    }

    state.queued = state.queued.filter(q => q.turnId !== turnId)
    queuedAttachments.delete(turnId)
    return true
  }

  // clearQueuedMessages 清空待发队列，但**保留正在执行的回合**。
  //
  // 与 stopGeneration（取消当前回合 + 清空队列）刻意区分：用户可能只是想把
  // 后面排着的一串撤掉，还想看完当前这条回答。服务端对应端点 /queue/clear
  // 只切 items、不碰运行中回合的 ctx，因此这里也绝不能关闭 SSE 连接——
  // 关了就等于把当前回合的实时输出丢掉。
  //
  // 注意：该能力的 UI 入口**目前刻意不暴露**（用户 2026-09-17 要求先从界面上
  // 撤下）。此处与后端 /queue/clear 都保留完好，需要恢复时在 ChatView 的排队
  // dock 底部加回一个按钮、调用本函数即可，不必重写服务端语义。
  async function clearQueuedMessages(sessionId: string): Promise<number> {
    const state = sessionStates.value[sessionId]
    if (!state) return 0

    for (const q of state.queued) {
      queuedAttachments.delete(q.turnId)
    }
    state.queued = []

    try {
      const res = await sessionsApi.clearQueuedTurns(sessionId)
      return res.dropped
    } catch {
      // 网络失败：本地已清空，服务端队列会在下次 /running 对账时收敛。
      // 不把本地恢复成清空前——那会让用户以为"点了没反应"，反而更困惑。
      return 0
    }
  }

  // editQueuedMessage 把一条排队消息的内容从队列撤下并返回，供输入框回填。
  //
  // 语义是"改完再发"：撤下这一条（服务端 + 本地），把内容交给调用方填进
  // 输入框，用户改完点发送就是一条全新的排队消息。若服务端已开始执行
  // （removed=false），撤回失败并返回 null，调用方应提示用户改用停止。
  //
  // 内容来源分两种，必须区分：
  //   - 本地还在（本次会话内发的）→ 直接用 state.queued 里的 content，
  //     但**它本身也只是预览**，长消息同样被截断过；
  //   - 刷新页面后恢复的 → 本地只有服务端快照，content 同样是 120 字预览。
  //
  // 所以只要不是 local_ 占位，就一律再向服务端要一次全文（/content）。
  // 这个额外往返换来的是"编辑不会被悄悄截断"，值得；失败则退回预览，
  // 至少不比原来更差。
  async function editQueuedMessage(sessionId: string, turnId: string): Promise<{ content: string; attachments: Partial<sessionsApi.UploadedFile>[] } | null> {
    const state = sessionStates.value[sessionId]
    if (!state) return null
    const item = state.queued.find(q => q.turnId === turnId)
    if (!item) return null

    let content = item.content
    let attachments = queuedAttachments.get(turnId) || []

    // local_ 占位还没拿到服务端 id，服务端那边没有这条，无需（也无法）查全文。
    if (!turnId.startsWith('local_')) {
      try {
        const full = await sessionsApi.getQueuedTurnContent(sessionId, turnId)
        if (full) {
          if (full.content) content = full.content
          if (full.attachments.length) attachments = full.attachments
        }
      } catch {
        // 取全文失败：退回预览，不阻塞编辑。
      }

      try {
        const res = await sessionsApi.removeQueuedTurn(sessionId, turnId)
        if (!res.removed) {
          // 已经被认领开始执行：不能编辑。本地也把它移出排队（已转流式渲染）。
          state.queued = state.queued.filter(q => q.turnId !== turnId)
          queuedAttachments.delete(turnId)
          return null
        }
      } catch {
        // 网络失败：本地照常撤下，服务端会在下次 /running 对账时收敛
      }
    }

    state.queued = state.queued.filter(q => q.turnId !== turnId)
    queuedAttachments.delete(turnId)
    return { content, attachments }
  }

  // retryQueuedMessage 重发一条排队消息：把它从队列里原样再提交一次。
  //
  // 与"编辑后重发"的区别是内容与附件都不动，用户只是想让这一条**重新排到
  // 队尾**（比如发现前面那条还没跑完、想先做别的），或者不想要它被别的消息
  // 插在前面。语义上等价于「删掉这条 + 把一模一样的内容再发一次」。
  //
  // 实现上刻意不写成"先删再 sendMessage"：那样会留下一个失败窗口——删除
  // 成功了但重新提交失败，消息就凭空消失了。这里改为把原 id 作为 retry_of
  // 带上去，由服务端在入队前原子地摘掉旧条目（见 handleSessionStream），
  // 失败了也只是"没重发"，原消息仍在队列里等待。
  //
  // 返回 false 表示这一条已经不在队列里了（已被 worker 认领开始执行）。
  async function retryQueuedMessage(sessionId: string, turnId: string): Promise<boolean> {
    const state = sessionStates.value[sessionId]
    if (!state) return false
    const item = state.queued.find(q => q.turnId === turnId)
    if (!item) return false

    const content = item.content
    const attachments = queuedAttachments.get(turnId) || []

    // 本地占位还没拿到服务端 id：服务端那边没有"旧条目"可摘，直接撤掉本地
    // 占位再重新提交一次即可（此时也还没有真实的排队项，不存在查重问题）。
    const isLocal = turnId.startsWith('local_')
    if (isLocal) {
      state.queued = state.queued.filter(q => q.turnId !== turnId)
      queuedAttachments.delete(turnId)
      await sendMessage(content, undefined, undefined, undefined, undefined, undefined)
      return true
    }

    // 先把这条从本地排队区摘掉：重发成功后它会以新 id 重新出现在队尾，
    // 留着旧 id 会短暂出现两条一模一样的气泡。
    state.queued = state.queued.filter(q => q.turnId !== turnId)
    queuedAttachments.delete(turnId)

    await sendMessage(
      content,
      undefined,
      attachments.length ? (attachments as sessionsApi.UploadedFile[]) : undefined,
      undefined,
      undefined,
      attachments.length ? (attachments as sessionsApi.UploadedFile[]) : undefined,
      turnId,
    )
    return true
  }

  // moveQueuedMessage 拖动排序：把一条排队消息挪到队列中的新下标（0 起）。
  //
  // 采用"先本地落位、失败再对账"的策略而不是等服务端回包：拖动是高频交互，
  // 等一次往返再动会明显迟滞（手感上像拽不动）。服务端成功后也会广播
  // queue_changed，本地顺序会被它校正，因此乐观更新不会留下长期偏差。
  async function moveQueuedMessage(sessionId: string, turnId: string, to: number): Promise<void> {
    const state = sessionStates.value[sessionId]
    if (!state) return

    const from = state.queued.findIndex(q => q.turnId === turnId)
    if (from < 0 || from === to) return

    const next = [...state.queued]
    const [moved] = next.splice(from, 1)
    const clamped = Math.max(0, Math.min(to, next.length))
    next.splice(clamped, 0, moved)
    state.queued = next

    if (turnId.startsWith('local_')) return

    try {
      const res = await sessionsApi.moveQueuedTurn(sessionId, turnId, to)
      if (!res.moved && res.started) {
        // 拖动期间这一条已经被 worker 认领：它已经转入执行，不再属于"待发"。
        // 但别把本地镜像与附件清单一起扔掉——随后的 stream_started 还要靠它们
        // 把用户气泡固化完整（正文 + 引用文件/图片 chip）。标成 running 后
        // dock 不再显示它（见 queuedMessages），真正上屏交给 promote。
        const claimed = state.queued.find(q => q.turnId === turnId)
        if (claimed) claimed.status = 'running'
        else queuedAttachments.delete(turnId)
      }
    } catch {
      // 网络失败：保留本地顺序，等下一次 queue_changed / /running 对账校正。
    }
  }

  // stopGeneration 是用户点停止的收尾，原则是**当场见效**：
  //   1. 立刻把已收到的正文/工具记录固化成一条消息（不留空白）；
  //   2. 立刻通知服务端取消（best-effort）并拆掉本地连接；
  //   3. 之后再静默与服务端对账，用服务端已落库的最终版补齐本地内容。
  //
  // 曾经在这里等服务端广播 done（1.5s 宽限期）—— 结果反而更糟：界面要
  // 转 1.5 秒圈才停，而连接本来就死的时候根本等不到，净是多等了一轮。
  // 服务端那份结果用 REST 拉就行，不需要靠流。
  function stopGeneration(): void {
    if (!activeSessionId.value) return

    const sessionId = activeSessionId.value
    const state = getOrCreateSessionState(sessionId)

    // 回合已与连接解耦：abort 本地流不再能取消服务端执行，
    // 必须显式调用取消端点。服务端语义是"停止这一切"：正在执行的回合被
    // 取消，排队消息一并丢弃。
    sessionsApi.cancelGeneration(sessionId).catch(() => {})
    stopStreamRecovery(sessionId)
    // 停止是用户明确的意图：此后不要再自动续传/轮询，避免与对账抢着改界面。
    sessionStoppedAt.set(sessionId, Date.now())

    if (sessionFlushTimers.value[sessionId]) {
      clearTimeout(sessionFlushTimers.value[sessionId]!)
      sessionFlushTimers.value = { ...sessionFlushTimers.value, [sessionId]: null }
    }
    flushStreamBuffer(sessionId)

    if (sessionEventSources.value[sessionId]) {
      sessionEventSources.value[sessionId]!.close()
      sessionEventSources.value = { ...sessionEventSources.value, [sessionId]: null }
    }

    // 排队消息随停止一起作废：撤回本地排队气泡，否则用户以为还在等。
    for (const q of state.queued) {
      queuedAttachments.delete(q.turnId)
    }
    state.queued = []

    // 回合被用户终止：挂起的澄清/提问随回合一起取消（后端 pending 已删），
    // 标记过期移除，否则残留死卡片，答复/关闭均 404。
    for (const c of state.pendingClarifications) {
      if (c.status === 'pending') {
        markClarifyExpired(sessionId, c.id)
      }
    }

    // 本回合若已由 error 分支落过一条（id = assistant_<turnId>），这里不再
    // 重复追加，否则停止一次会看到两条回答。
    const stoppedTurnId = state.activeTurnId
    const alreadyMaterialized =
      !!stoppedTurnId && indexOfMessage(state.messages, stoppedTurnId) >= 0

    state.streaming = false
    state.taskProgress = null
    state.activeTurnId = ''
    state.activeTurnStartedAt = 0

    for (const tc of state.toolCalls) {
      if (tc.status === 'running') {
        tc.status = 'error'
        tc.success = false
      }
    }

    // 固化本地已收到的部分内容。只要有任何产出（正文或工具记录）就落地，
    // 并带上完整快照——否则停止一次，整片回答区域连同工具执行记录一起消失。
    let stubId = ''
    if (!alreadyMaterialized && (state.streamContent || state.toolCalls.length > 0)) {
      stubId = stoppedTurnId ? `assistant_${stoppedTurnId}` : `assistant_${Date.now()}`
      const stoppedToolCalls = [...state.toolCalls]
      const stoppedTimeline = [...state.streamingSegments]
      pushAssistantInTurnOrder(state, sessionId, stoppedTurnId, {
        id: stubId,
        role: 'assistant',
        content: state.streamContent || '',
        timestamp: new Date().toISOString(),
        session_id: sessionId,
        tool_calls_snapshot: stoppedToolCalls as unknown[],
        streaming_timeline_snapshot: stoppedTimeline as unknown[],
      })
    }

    // 清空流式残留，为下一条消息腾出干净的渲染状态
    state.streamContent = ''
    state.streamBuffer = ''
    state.toolCalls = []
    state.streamingSegments = []
    state.lastStreamSegEnd = 0

    // 静默对账：若服务端已落库（回合其实已完成），就地补齐；始终不得整表刷新。
    scheduleStopReconcile(sessionId, stubId)
  }

  // scheduleStopReconcile 停止后向服务端静默对账：回合若已落库（界面卡住时
  // 最常见的情形——服务端其实早已完成），就地用服务端那份补齐正文，
  // 不整表替换、不动侧栏列表。确实没有落库结果（真被取消）才补"已停止"标记。
  //
  // 取消端点与落库收尾是异步的，所以重试几次而不是只试一次。
  function scheduleStopReconcile(sessionId: string, stubId?: string): void {
    const MAX_ATTEMPTS = 4
    let attempts = 0
    const tick = async (): Promise<void> => {
      const st = sessionStates.value[sessionId]
      if (!st || st.streaming) return // 用户已再次发起回合：不要覆盖正在进行的渲染
      attempts++
      let settled = false
      try {
        const running = await sessionsApi.getSessionRunning(sessionId)
        if (running.running || running.queue_depth > 0) {
          // 服务端还在收尾（或又起了新回合）：等一下再看，别急着盖掉本地内容。
          if (attempts < MAX_ATTEMPTS) setTimeout(tick, 1200)
          return
        }
        const res = await sessionsApi.getSession(sessionId)
        const serverMsgs = res.messages || []
        const last = serverMsgs[serverMsgs.length - 1]
        if (last && last.role === 'assistant' && !st.messages.some(m => m.id === last.id)) {
          mergeServerMessages(st, serverMsgs)
          settled = true
        }
      } catch {
        // 网络暂不可达：继续重试
      }

      clearStreamingState(sessionId)
      refreshSessionEntry(sessionId)

      // 服务端拿不到任何结果：说明这一回合确实被掐断且没有落库内容，
      // 这时才在气泡上补一句"已停止"，避免用户以为它跑完了。
      if (!settled && stubId) {
        const target = st.messages.find(m => m.id === stubId)
        if (target) {
          const stoppedMark = '*[Stopped by user]*'
          if (!target.content.includes(stoppedMark)) {
            target.content = target.content
              ? `${target.content}\n\n${stoppedMark}`
              : stoppedMark
          }
        }
      }

      if (!settled && attempts < MAX_ATTEMPTS) {
        setTimeout(tick, attempts === 1 ? 500 : 1200)
      }
    }
    // 取消端点与落库收尾是异步的，先给服务端一点时间，再逐步退避重试。
    setTimeout(tick, 400)
  }

  // 标记某个 pending 卡片为已过期（由组件倒计时触发）。
  // 与 resolveChatApproval 一致：短暂展示终态后自动移除卡片，避免残留。
  function markApprovalExpired(sessionId: string, approvalId: string): void {
    const state = sessionStates.value[sessionId]
    if (!state) return
    const card = state.pendingApprovals.find(p => p.id === approvalId)
    if (card && card.status === 'pending') {
      card.status = 'expired'
      card.resolveReason = 'expired'
      setTimeout(() => {
        const st = sessionStates.value[sessionId]
        if (!st) return
        const idx = st.pendingApprovals.findIndex(p => p.id === approvalId)
        if (idx >= 0) {
          st.pendingApprovals.splice(idx, 1)
        }
      }, 1500)
    }
  }

  // 从后端恢复待审批列表（页面刷新或 SSE 断连后的 fallback）。
  // 只填充当前会话已有的 pending 卡片，按 id 去重，避免与 SSE 事件重复。
  // getPendingApprovals 返回的字段不如 SSE 事件完整（缺 reason/context/workDir），
  // 但足以让用户看到命令、风险等级并完成审批操作。
  async function restorePendingApprovals(sessionId: string): Promise<void> {
    const state = sessionStates.value[sessionId]
    if (!state) return
    // 仅在没有本地 pending 时恢复，避免覆盖 SSE 实时推送的完整数据
    if (state.pendingApprovals.some(p => p.status === 'pending')) return
    try {
      const items = await approvalApi.getPendingApprovals(sessionId)
      const now = Math.floor(Date.now() / 1000)
      for (const p of items) {
        const exists = state.pendingApprovals.some(c => c.id === p.id)
        if (exists) continue
        const expiresAt = p.expiresAt
          ? Math.floor(new Date(p.expiresAt).getTime() / 1000)
          : 0
        state.pendingApprovals.push({
          id: p.id,
          command: p.command,
          riskLevel: p.riskLevel || 'low',
          reason: '',
          context: '',
          workDir: '',
          createdAt: p.createdAt ? Math.floor(new Date(p.createdAt).getTime() / 1000) : now,
          expiresAt,
          status: 'pending',
        })
      }
    } catch {
      // 静默失败，不影响会话加载
    }
  }

  // 对话流内审批：调用后端 resolve API 并更新卡片状态。
  // approved=true 走批准，false 走拒绝（可附理由）。
  async function resolveChatApproval(
    sessionId: string,
    approvalId: string,
    approved: boolean,
    reason: string = '',
  ): Promise<void> {
    const state = sessionStates.value[sessionId]
    if (!state) return
    const card = state.pendingApprovals.find(p => p.id === approvalId)
    if (!card) return
    // 防止重复点击：只处理 pending 状态的卡片
    if (card.status !== 'pending') return

    card.status = approved ? 'approving' : 'denying'
    try {
      await approvalApi.resolvePendingApproval(approvalId, approved, reason)
      card.status = approved ? 'approved' : 'denied'
      card.resolveReason = reason || (approved ? 'approved' : 'denied')
      // 短暂展示终态后自动移除卡片，避免审批完成后卡片残留
      setTimeout(() => {
        const st = sessionStates.value[sessionId]
        if (!st) return
        const idx = st.pendingApprovals.findIndex(p => p.id === approvalId)
        if (idx >= 0) {
          st.pendingApprovals.splice(idx, 1)
        }
      }, 1500)
    } catch (e) {
      // 还原为 pending，允许用户重试
      card.status = 'pending'
      const errMsg = e instanceof Error ? e.message : String(e)
      error.value = { message: `${$t('approval.pending.resolveFailed')}: ${errMsg}` }
      throw e
    }
  }

  // 澄清卡片倒计时结束（等待超时）：AI 已自行继续/收尾，标记终态并移除。
  function markClarifyExpired(sessionId: string, clarifyId: string): void {
    const state = sessionStates.value[sessionId]
    if (!state) return
    const card = state.pendingClarifications.find(c => c.id === clarifyId)
    if (!card || card.status !== 'pending') return
    card.status = 'expired'
    setTimeout(() => {
      const st = sessionStates.value[sessionId]
      if (!st) return
      const idx = st.pendingClarifications.findIndex(c => c.id === clarifyId)
      if (idx >= 0) {
        st.pendingClarifications.splice(idx, 1)
      }
    }, 2000)
  }

  // 从后端恢复待答复澄清（页面刷新 / SSE 断连后 fallback），按 id 去重。
  async function restorePendingClarifies(sessionId: string): Promise<void> {
    const state = sessionStates.value[sessionId]
    if (!state) return
    if (state.pendingClarifications.some(c => c.status === 'pending')) return
    try {
      const items = await clarifyApi.getPendingClarifies(sessionId)
      const now = Math.floor(Date.now() / 1000)
      for (const p of items) {
        const exists = state.pendingClarifications.some(c => c.id === p.id)
        if (exists) continue
        state.pendingClarifications.push({
          id: p.id,
          question: p.question,
          options: Array.isArray(p.options) ? p.options : [],
          context: p.context || '',
          multiSelect: !!p.multi_select,
          header: p.header || '',
          createdAt: p.created_at ? Math.floor(new Date(p.created_at).getTime() / 1000) : now,
          expiresAt: p.expires_at ? Math.floor(new Date(p.expires_at).getTime() / 1000) : 0,
          status: 'pending',
        })
      }
    } catch {
      // 静默失败，不影响会话加载
    }
  }

  // 提交澄清答复：choices 为所选选项（单选 1 项/多选多项），note 为追加说明。
  // 答复成功后后端唤醒挂起的 clarify 工具，AI 在本回合内继续原任务。
  async function answerChatClarify(
    sessionId: string,
    clarifyId: string,
    choices: string[],
    note: string = '',
  ): Promise<void> {
    const state = sessionStates.value[sessionId]
    if (!state) return
    const card = state.pendingClarifications.find(c => c.id === clarifyId)
    if (!card) return
    if (card.status !== 'pending') return

    card.status = 'answering'
    try {
      await clarifyApi.answerClarify(clarifyId, { choices, note })
      card.status = 'answered'
      card.answerSummary = [choices.join(', '), note].filter(Boolean).join(' · ')
      // 短暂展示终态后自动移除
      setTimeout(() => {
        const st = sessionStates.value[sessionId]
        if (!st) return
        const idx = st.pendingClarifications.findIndex(c => c.id === clarifyId)
        if (idx >= 0) {
          st.pendingClarifications.splice(idx, 1)
        }
      }, 1500)
    } catch (e) {
      const errMsg = e instanceof Error ? e.message : String(e)
      if (/HTTP 404|not found/i.test(errMsg)) {
        // 后端已不存在该澄清（回合被取消/等待超时）：按过期处理，静默移除
        // 卡片而不是报错卡死。
        card.status = 'pending'
        markClarifyExpired(sessionId, clarifyId)
        return
      }
      card.status = 'pending'
      error.value = { message: `${$t('chat.clarifyAnswerFailed')}: ${errMsg}` }
      throw e
    }
  }

  // 关闭澄清卡片（用户点 ✕）：通知服务端取消等待，成功后本地移除卡片。
  // 挂起的 clarify 工具会收到"用户已关闭"错误，模型自行决定继续或收尾。
  async function dismissChatClarify(sessionId: string, clarifyId: string): Promise<void> {
    const state = sessionStates.value[sessionId]
    if (!state) return
    const card = state.pendingClarifications.find(c => c.id === clarifyId)
    if (!card || card.status !== 'pending') return
    try {
      await clarifyApi.dismissClarify(clarifyId)
    } catch (e) {
      const errMsg = e instanceof Error ? e.message : String(e)
      if (/HTTP 404|not found/i.test(errMsg)) {
        // 后端已不存在该澄清（回合被取消/等待超时）：按过期处理，静默移除
        // 卡片而不是报错卡死。
        markClarifyExpired(sessionId, clarifyId)
        return
      }
      error.value = { message: `${$t('chat.clarifyDismissFailed')}: ${errMsg}` }
      throw e
    }
    const st = sessionStates.value[sessionId]
    if (!st) return
    const idx = st.pendingClarifications.findIndex(c => c.id === clarifyId)
    if (idx >= 0) {
      st.pendingClarifications.splice(idx, 1)
    }
  }

  function cleanup(): void {
    for (const sessionId of Object.keys(sessionStates.value)) {
      if (sessionFlushTimers.value[sessionId]) {
        clearTimeout(sessionFlushTimers.value[sessionId]!)
      }
      sessionStoppedAt.delete(sessionId)
      stopStreamRecovery(sessionId)
      stopQueueWatchdog(sessionId)
      if (sessionEventSources.value[sessionId]) {
        sessionEventSources.value[sessionId]!.close()
      }
    }
    sessionStates.value = {}
    sessionEventSources.value = {}
    sessionFlushTimers.value = {}
    sessionQueueWatchdogs.value = {}
    sessionRecoveryTimers.value = {}
    // 位点与退避记录也要清：它们是会话级的，留着会在会话 id 复用时
    // 拿一个陈旧的位点去续传，触发无谓的 resync 对账。
    sessionStreamOffsets.clear()
    sessionRenderedSeq.clear()
    sessionLastResumeAt.clear()
    sessionLastEventAt.clear()
    sessionStallStrikes.clear()
  }

  return {
    sessions,
    activeSessionId,
    messages,
    streaming,
    busy,
    queuedMessages,
    queueDepth,
    queuedAttachments,
    activeTurnStartedAt,
    activeTurnElapsedSeconds,
    streamContent,
    error,
    activeSession,
    pendingFileRefs,
    addFileRef,
    removeFileRef,
    clearFileRefs,
    currentWorkDir,
    currentWorkDirUserSet,
    currentWorkDirChosen,
    toolCalls,
    streamingSegments,
    activeToolCalls,
    taskProgress,
    isLongTask,
    pendingApprovals,
    activePendingApprovals,
    pendingClarifications,
    activePendingClarifications,
    sessionsLoading,
    sessionsLoadingMore,
    sessionsHasMore,
    loadSessions,
    loadMoreSessions,
    mergeSessions,
    createSession,
    selectSession,
    deleteSession,
    renameSession,
    setSessionArchived,
    updateSessionWorkDir,
    isSessionRunning,
    sendMessage,
    guideMessage,
    removeQueuedMessage,
    clearQueuedMessages,
    editQueuedMessage,
    retryQueuedMessage,
    moveQueuedMessage,
    stopGeneration,
    cleanup,
    isCommand,
    isDirectiveCommand,
    executeCommand,
    autocompleteCommand,
    capabilities,
    capabilitiesLoading,
    loadCapabilities,
    refreshCapabilities,
    skillSuggestions,
    mcpSuggestions,
    addSystemMessage,
    getOrCreateSessionState,
    resolveChatApproval,
    markApprovalExpired,
    restorePendingApprovals,
    answerChatClarify,
    dismissChatClarify,
    markClarifyExpired,
    restorePendingClarifies,
    onTodoChange,
    emitTodoChanged,
  }
})