import { defineStore } from 'pinia'
import { ref } from 'vue'
import * as botsApi from '@/api/bots'
import type { Bot, BotRoutine, BotMessage, BotUpdate } from '@/api/bots'
import * as sessionsApi from '@/api/sessions'

export const useBotsStore = defineStore('bots', () => {
  const bots = ref<Bot[]>([])
  const loading = ref(false)
  const error = ref<string | null>(null)
  // True when the backend reports bot mode is not running (503), so the UI
  // can show a warning banner and disable creation instead of failing blindly.
  const modeDisabled = ref(false)

  // Per-bot chat state (single active chat panel)
  const activeBotName = ref<string | null>(null)
  const messages = ref<BotMessage[]>([])
  const routines = ref<BotRoutine[]>([])
  const chatLoading = ref(false)
  const sending = ref(false)

  // AbortController for the in-flight streaming request so we can cancel
  // it when the user switches to a different bot or closes the chat.
  let streamAbort: AbortController | null = null
  // Recovery poll timer after the SSE stream died mid-turn (mobile browser
  // backgrounded): poll /running until the server turn finishes, then pull
  // the final history.
  let recoveryTimer: ReturnType<typeof setInterval> | null = null

  function stopRecovery(): void {
    if (recoveryTimer) {
      clearInterval(recoveryTimer)
      recoveryTimer = null
    }
  }

  /**
   * Poll GET /bots/{name}/running every 3s. When the server turn finishes,
   * converge with the server history (the reply was persisted there even
   * though our stream died). Silent on network errors; gives up after 10min.
   */
  function startStreamRecovery(name: string, streamId: string): void {
    stopRecovery()
    const startedAt = Date.now()
    const timeoutMs = 10 * 60 * 1000
    recoveryTimer = setInterval(async () => {
      if (activeBotName.value !== name) {
        stopRecovery()
        return
      }
      let finished = false
      try {
        finished = !(await botsApi.getBotRunning(name))
        if (!finished && Date.now() - startedAt < timeoutMs) return
      } catch {
        // Network not reachable yet (e.g. still backgrounded): keep polling.
        if (Date.now() - startedAt < timeoutMs) return
      }
      stopRecovery()
      sending.value = false
      try {
        const msgs = await botsApi.getBotMessages(name)
        if (activeBotName.value === name) {
          if (msgs.length > 0) {
            messages.value = msgs
          } else {
            finalizeStreamBubble(streamId)
          }
        }
      } catch {
        finalizeStreamBubble(streamId)
      }
    }, 3000)
  }

  /** Stop the streaming spinner on a bubble when history isn't available. */
  function finalizeStreamBubble(streamId: string): void {
    const bubble = messages.value.find(m => m.id === streamId)
    if (bubble) bubble._streaming = false
  }

  function cancelStream() {
    // Note: keep any recovery poll alive — after an explicit cancel the poll
    // sees running=false and converges the UI with the server history.
    if (streamAbort) {
      streamAbort.abort()
      streamAbort = null
    }
    // The turn is decoupled from the SSE connection on the server: dropping
    // the fetch doesn't stop it. Explicitly cancel when one is in flight.
    if (activeBotName.value && sending.value) {
      void botsApi.cancelBotTurn(activeBotName.value).catch(() => {})
      sending.value = false
    }
  }

  async function loadBots(): Promise<void> {
    loading.value = true
    error.value = null
    try {
      bots.value = await botsApi.getBots()
      modeDisabled.value = false
    } catch (e) {
      error.value = e instanceof Error ? e.message : 'Unknown error'
      // 503 = bot mode not running on the server
      modeDisabled.value = /HTTP 503/.test(error.value) || error.value.includes('bot mode')
      bots.value = []
    } finally {
      loading.value = false
    }
  }

  async function createBot(bot: Partial<Bot>): Promise<Bot> {
    const created = await botsApi.createBot(bot)
    await loadBots()
    return created
  }

  async function updateBot(name: string, updates: BotUpdate): Promise<Bot> {
    const updated = await botsApi.updateBot(name, updates)
    const idx = bots.value.findIndex(b => b.name === name)
    if (idx >= 0) bots.value[idx] = { ...bots.value[idx], ...updated }
    return updated
  }

  async function deleteBot(name: string): Promise<void> {
    await botsApi.deleteBot(name)
    bots.value = bots.value.filter(b => b.name !== name)
    if (activeBotName.value === name) {
      closeChat()
    }
  }

  /** Clone an existing bot under a new name (fresh chat history, same config). */
  async function cloneBot(name: string, newName: string): Promise<Bot> {
    const created = await botsApi.cloneBot(name, newName)
    await loadBots()
    return created
  }

  /** Pause a bot (stops processing messages and routines) without deleting it. */
  async function deactivateBot(name: string): Promise<void> {
    const updated = await botsApi.deactivateBot(name)
    const idx = bots.value.findIndex(b => b.name === name)
    if (idx >= 0) bots.value[idx] = { ...bots.value[idx], ...updated }
  }

  /** Resume a paused bot (re-enables messages and routines). */
  async function activateBot(name: string): Promise<void> {
    const updated = await botsApi.activateBot(name)
    const idx = bots.value.findIndex(b => b.name === name)
    if (idx >= 0) bots.value[idx] = { ...bots.value[idx], ...updated }
  }

  function openChat(name: string) {
    // Cancel any in-flight stream from the previous bot.
    cancelStream()
    activeBotName.value = name
    messages.value = []
    routines.value = []
    sending.value = false
    void refreshChat()
  }

  function closeChat() {
    cancelStream()
    activeBotName.value = null
    messages.value = []
    routines.value = []
    sending.value = false
  }

  async function refreshChat() {
    if (!activeBotName.value) return
    const name = activeBotName.value
    chatLoading.value = true
    try {
      const [msgs, rts] = await Promise.all([
        botsApi.getBotMessages(name),
        botsApi.getBotRoutines(name),
      ])
      if (activeBotName.value === name) {
        messages.value = msgs
        routines.value = rts
      }
    } catch {
      messages.value = []
      routines.value = []
    } finally {
      chatLoading.value = false
    }
  }

  /**
   * Upload bucket for a bot's chat attachments: the sanitized form of the
   * bot's canonical session id (bot:<name>:chat), matching the backend's
   * botUploadBucket so the chat turn can resolve the uploaded refs.
   */
  function botUploadBucket(name: string): string {
    return 'bot_' + name.toLowerCase() + '_chat'
  }

  function fileToDataUrl(file: File): Promise<string> {
    return new Promise((resolve, reject) => {
      const reader = new FileReader()
      reader.onload = () => resolve(String(reader.result))
      reader.onerror = () => reject(reader.error)
      reader.readAsDataURL(file)
    })
  }

  /**
   * Upload picked files into the bot's upload bucket and build the chat
   * payload: images go through the vision channel (data URL + paired upload
   * ref + display name), everything else through the files channel — the
   * same split the sessions chat uses.
   */
  async function uploadBotChatFiles(
    name: string,
    files: File[]
  ): Promise<{ payload: botsApi.BotChatPayload; attachments: botsApi.BotMessageAttachment[] }> {
    const bucket = botUploadBucket(name)
    const payload: botsApi.BotChatPayload = {}
    const attachments: botsApi.BotMessageAttachment[] = []
    const images: string[] = []
    const imageUrls: string[] = []
    const imageNames: string[] = []
    const plainFiles: { name: string; filename: string; url: string }[] = []
    for (const f of files) {
      const uploaded = await sessionsApi.uploadFile(f, bucket)
      attachments.push({ name: f.name, url: uploaded.url, mime: f.type })
      const isImage = f.type.startsWith('image/') && f.type !== 'image/svg+xml'
      if (isImage) {
        images.push(await fileToDataUrl(f))
        imageUrls.push(uploaded.url)
        imageNames.push(f.name)
      } else {
        plainFiles.push({ name: f.name, filename: uploaded.filename, url: uploaded.url })
      }
    }
    if (images.length) {
      payload.images = images
      payload.imageUrls = imageUrls
      payload.imageNames = imageNames
    }
    if (plainFiles.length) payload.files = plainFiles
    return { payload, attachments }
  }

  async function sendMessage(text: string, files?: File[]) {
    const name = activeBotName.value
    if (!name) return
    if (!text.trim() && !files?.length) return

    // Upload attachments before touching the UI state; on failure the user
    // keeps their draft and picked files (the view re-raises the error).
    let payload: botsApi.BotChatPayload | undefined
    let attachments: botsApi.BotMessageAttachment[] | undefined
    if (files?.length) {
      const up = await uploadBotChatFiles(name, files)
      payload = up.payload
      attachments = up.attachments
    }

    // Cancel any previous in-flight stream (shouldn't happen, but be safe).
    cancelStream()
    streamAbort = new AbortController()
    const signal = streamAbort.signal

    // Local optimistic user bubble
    const localId = 'local_' + Date.now()
    messages.value.push({
      id: localId,
      role: 'user',
      content: text,
      timestamp: Date.now(),
      attachments,
    })
    sending.value = true
    // Streaming assistant bubble: grows as deltas arrive.
    const streamId = 'stream_' + Date.now()
    messages.value.push({
      id: streamId,
      role: 'assistant',
      content: '',
      timestamp: Date.now(),
      _streaming: true,
    })
    let recovering = false
    try {
      // Prefer SSE streaming; falls back to blocking endpoint internally.
      // payload carries the uploaded attachment refs (vision/files channels).
      const reply = await botsApi.sendBotChatStream(name, text, {
        signal,
        onDelta: (delta) => {
          // If the user switched to a different bot, discard stale deltas.
          if (activeBotName.value !== name) return
          const bubble = messages.value.find(m => m.id === streamId)
          if (bubble) {
            bubble.content += delta
            bubble.timestamp = Date.now()
          }
        },
        onTool: (evt) => {
          if (activeBotName.value !== name) return
          const bubble = messages.value.find(m => m.id === streamId)
          if (!bubble) return
          const tools = bubble._tools || (bubble._tools = [])
          if (evt.type === 'tool_result') {
            // Attach the result to the most recent open start of the same tool.
            for (let i = tools.length - 1; i >= 0; i--) {
              if (tools[i].type === 'tool_start' && tools[i].name === evt.name && tools[i].success === undefined) {
                tools[i] = { ...tools[i], success: evt.success, duration: evt.duration, content: evt.content }
                return
              }
            }
          }
          if (evt.type === 'tool_ui') {
            // Attach the MCP Apps card descriptor to the most recent matching tool.
            for (let i = tools.length - 1; i >= 0; i--) {
              if (tools[i].name === evt.name) {
                tools[i] = { ...tools[i], ui: evt.ui }
                return
              }
            }
          }
          tools.push(evt)
          if (tools.length > 20) tools.splice(0, tools.length - 20)
          bubble.timestamp = Date.now()
        },
      }, payload)
      // Replace the growing bubble with the authoritative reply.
      // Only if we're still on the same bot.
      if (activeBotName.value === name) {
        const idx = messages.value.findIndex(m => m.id === streamId)
        if (idx >= 0) {
          if (reply.content) {
            reply._streaming = false
            messages.value[idx] = reply
          } else {
            messages.value.splice(idx, 1)
          }
        }
      }
    } catch (e) {
      // AbortError means we switched bots — not a real error.
      if (e instanceof DOMException && e.name === 'AbortError') return
      if (e instanceof botsApi.StreamIncompleteError) {
        // The connection died mid-turn (mobile browser backgrounded kills
        // idle streams). The server turn keeps running and persists the
        // final reply — poll /running and converge with history instead of
        // declaring the conversation interrupted.
        recovering = true
        if (e.partial) {
          const bubble = messages.value.find(m => m.id === streamId)
          if (bubble && !bubble.content) bubble.content = e.partial
        }
        startStreamRecovery(name, streamId)
        return
      }
      // Drop the empty streaming bubble on error (only if still on same bot).
      if (activeBotName.value === name) {
        const idx = messages.value.findIndex(m => m.id === streamId)
        if (idx >= 0 && !messages.value[idx].content) {
          messages.value.splice(idx, 1)
        }
      }
      throw e
    } finally {
      if (streamAbort?.signal === signal) {
        streamAbort = null
      }
      // During recovery the polling timer owns sending/history convergence —
      // don't stomp on it here.
      if (!recovering) {
        sending.value = false
        // Refresh history so optimistic + server states converge
        // (only if still on the same bot).
        if (activeBotName.value === name) {
          void refreshMessagesOnly()
        }
      }
    }
  }

  /**
   * guideBot steers the bot's in-flight turn: the message is injected into
   * the running agent (visible before its next LLM call) without queuing or
   * interrupting generation. Mirrors the sessions chat guide flow, minus the
   * broadcast dedupe — bot chat is a single SSE connection, so there is no
   * second delivery channel to reconcile.
   *
   * Fallback: when the server reports injected=false (the turn just ended)
   * or the request fails, the optimistic bubble is withdrawn and the text is
   * sent as a regular message instead.
   */
  async function guideBot(text: string): Promise<void> {
    const name = activeBotName.value
    if (!name || !text.trim()) return

    // Optimistic user bubble — the guide "has been sent" the moment we POST.
    const localId = 'guide_local_' + Date.now()
    messages.value.push({
      id: localId,
      role: 'user',
      content: text,
      timestamp: Date.now(),
    })

    try {
      const resp = await botsApi.submitBotGuide(name, text)
      if (resp.injected) return
    } catch {
      // Endpoint unreachable: degrade to a regular send below.
    }
    // Fallback: withdraw the guide bubble and send normally. sendMessage
    // throws on failure — let it propagate so the view's retry bar captures.
    const idx = messages.value.findIndex(m => m.id === localId)
    if (idx >= 0) messages.value.splice(idx, 1)
    await sendMessage(text)
  }

  async function refreshMessagesOnly() {
    if (!activeBotName.value) return
    try {
      const msgs = await botsApi.getBotMessages(activeBotName.value)
      if (activeBotName.value && msgs.length > 0) {
        messages.value = msgs
      }
    } catch {
      /* keep current view */
    }
  }

  async function addRoutine(routine: { name: string; schedule: string; prompt: string }) {
    if (!activeBotName.value) return
    const rt = await botsApi.createBotRoutine(activeBotName.value, routine)
    routines.value.push(rt)
  }

  async function runRoutineNow(routineId: string) {
    if (!activeBotName.value) return
    await botsApi.runBotRoutineNow(activeBotName.value, routineId)
    // Fire-and-forget on the server; refresh last-run info shortly after.
    setTimeout(async () => {
      try {
        routines.value = await botsApi.getBotRoutines(activeBotName.value as string)
      } catch { /* ignore */ }
    }, 1500)
  }

  /** Clear the active bot's conversation: server-side wipe + empty local view. */
  async function clearMessages() {
    if (!activeBotName.value) return
    await botsApi.clearBotMessages(activeBotName.value)
    messages.value = []
  }

  async function removeRoutine(routineId: string) {
    if (!activeBotName.value) return
    await botsApi.deleteBotRoutine(activeBotName.value, routineId)
    routines.value = routines.value.filter(r => r.id !== routineId)
  }

  async function toggleRoutine(routine: BotRoutine, enabled: boolean) {
    if (!activeBotName.value) return
    // Optimistic update; revert on failure.
    const prev = routine.enabled
    routine.enabled = enabled
    try {
      const updated = await botsApi.updateBotRoutine(activeBotName.value, routine.id, { enabled })
      const idx = routines.value.findIndex(r => r.id === routine.id)
      if (idx >= 0) routines.value[idx] = updated
    } catch (e) {
      routine.enabled = prev
      throw e
    }
  }

  async function updateRoutine(
    routineId: string,
    updates: { name?: string; schedule?: string; prompt?: string }
  ) {
    if (!activeBotName.value) return
    const updated = await botsApi.updateBotRoutine(activeBotName.value, routineId, updates)
    const idx = routines.value.findIndex(r => r.id === routineId)
    if (idx >= 0) routines.value[idx] = updated
  }

  return {
    bots, loading, error, modeDisabled,
    activeBotName, messages, routines, chatLoading, sending,
    loadBots, createBot, updateBot, deleteBot, cloneBot,
    activateBot, deactivateBot,
    openChat, closeChat, refreshChat, sendMessage, guideBot, cancelStream,
    addRoutine, removeRoutine, toggleRoutine, updateRoutine,
    runRoutineNow, clearMessages,
  }
})