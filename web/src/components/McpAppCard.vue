<template>
  <!-- MCP Apps（SEP-1865）交互卡片：工具结果带 _meta.ui.resourceUri 时渲染。
       卡片 HTML 来自 MCP server 的 ui:// 资源，放进沙箱 iframe；卡片的
       ui/initialize / tools/call / resources/read 等请求经 postMessage 转给
       宿主再代理回后端（api/mcpApp.ts）。 -->
  <div ref="rootEl" class="mcp-app-card" :data-mcp-app="ui.tool || tool.name">
    <div v-if="state === 'loading'" class="mcp-app-status">
      <span class="mcp-app-spinner" aria-hidden="true"></span>
      <span>{{ t('chat.mcpAppLoading') }}</span>
    </div>
    <div v-else-if="state === 'error'" class="mcp-app-status mcp-app-status--error">
      <span class="mcp-app-error-text" :title="errorText">{{ errorText || t('chat.mcpAppLoadFailed') }}</span>
      <button type="button" class="mcp-app-retry" @click="reload">{{ t('chat.mcpAppRetry') }}</button>
    </div>
    <iframe
      v-show="state === 'ready'"
      ref="frameEl"
      class="mcp-app-frame"
      :title="title"
      :style="{ height: Math.round(frameHeight) + 'px' }"
      sandbox="allow-scripts allow-forms allow-popups allow-popups-to-escape-sandbox allow-downloads"
    ></iframe>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onBeforeUnmount, watch, nextTick } from 'vue'
import { useI18n } from 'vue-i18n'
import type { ToolCallEvent } from '@/stores/chat'
import type { ToolUI } from '@/api/mcpApp'
import {
  readMcpAppResource,
  callMcpAppTool,
  MCP_APP_MESSAGE_EVENT,
} from '@/api/mcpApp'
import { toolDisplayName } from '@/utils/toolCallView'

const props = defineProps<{
  tool: ToolCallEvent
}>()

const { t } = useI18n()

const rootEl = ref<HTMLElement | null>(null)
const frameEl = ref<HTMLIFrameElement | null>(null)
const state = ref<'loading' | 'ready' | 'error'>('loading')
const errorText = ref('')
const frameHeight = ref(480)

// 卡片资源（几百 KB 的 HTML）按 server+uri 缓存，重复渲染/切会话不重复拉取。
const HTML_CACHE_TTL = 10 * 60 * 1000
const htmlCache = new Map<string, { text: string; at: number }>()

const ui = computed<ToolUI>(() => props.tool.ui || { resource_uri: '' })
const title = computed(() => toolDisplayName(props.tool.name) || t('chat.mcpAppTitle'))

let loadSeq = 0

function cacheKey(u: ToolUI): string {
  return `${u.source || 'mcp'}|${u.server || ''}|${u.resource_uri}`
}

function parseToolArgs(): Record<string, unknown> {
  const candidates = [props.tool.args, props.tool.args_text]
  for (const raw of candidates) {
    if (!raw || typeof raw !== 'string') continue
    try {
      const parsed = JSON.parse(raw)
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        return parsed as Record<string, unknown>
      }
    } catch {
      /* 流式阶段的 args 可能被截断，忽略 */
    }
  }
  return {}
}

function currentTheme(): 'light' | 'dark' {
  if (typeof document === 'undefined') return 'light'
  if (document.documentElement.classList.contains('dark') || document.body.classList.contains('dark')) {
    return 'dark'
  }
  return typeof window !== 'undefined' && window.matchMedia?.('(prefers-color-scheme: dark)').matches
    ? 'dark'
    : 'light'
}

function postToFrame(msg: Record<string, unknown>) {
  const frame = frameEl.value
  if (!frame || !frame.contentWindow) return
  // 沙箱 iframe 的 origin 是 opaque（"null"），targetOrigin 只能用 '*'
  frame.contentWindow.postMessage(msg, '*')
}

function reply(id: unknown, result: unknown) {
  postToFrame({ jsonrpc: '2.0', id, result })
}

function replyError(id: unknown, message: string) {
  postToFrame({ jsonrpc: '2.0', id, error: { code: -32000, message } })
}

function buildToolResult(): Record<string, unknown> {
  const content: Array<Record<string, unknown>> = []
  const text = props.tool.content || ''
  if (text) content.push({ type: 'text', text })
  const result: Record<string, unknown> = { content }
  if (ui.value.structured_content !== undefined && ui.value.structured_content !== null) {
    result.structuredContent = ui.value.structured_content
  }
  if (ui.value.meta !== undefined && ui.value.meta !== null) {
    result._meta = ui.value.meta
  }
  if (props.tool.success === false) result.isError = true
  return result
}

// 应用完成 initialize 握手后，把工具入参与结果推给卡片（ui/notifications/*）
function sendToolContext() {
  postToFrame({
    jsonrpc: '2.0',
    method: 'ui/notifications/tool-input',
    params: { arguments: parseToolArgs() },
  })
  postToFrame({
    jsonrpc: '2.0',
    method: 'ui/notifications/tool-result',
    params: buildToolResult(),
  })
}

async function handleFrameMessage(e: MessageEvent) {
  const frame = frameEl.value
  if (!frame || e.source !== frame.contentWindow) return
  const msg = e.data
  if (!msg || typeof msg !== 'object' || msg.jsonrpc !== '2.0') return
  const method = typeof msg.method === 'string' ? msg.method : ''
  if (!method) return
  const hasId = msg.id !== undefined && msg.id !== null

  // ---- 通知（无 id）----
  if (!hasId) {
    if (method === 'ui/notifications/initialized') {
      sendToolContext()
    } else if (method === 'ui/notifications/size-changed') {
      const h = Number(msg.params?.height)
      if (Number.isFinite(h) && h > 0) {
        frameHeight.value = Math.min(Math.max(Math.round(h), 120), 1200)
      }
    }
    return
  }

  // ---- 请求（有 id）----
  try {
    switch (method) {
      case 'ui/initialize': {
        const params = msg.params || {}
        reply(msg.id, {
          protocolVersion:
            typeof params.protocolVersion === 'string' ? params.protocolVersion : '2026-01-26',
          hostInfo: { name: 'go-magic', version: '1.0.0' },
          hostCapabilities: {
            openLinks: {},
            serverTools: {},
            serverResources: {},
            message: {},
            logging: {},
          },
          hostContext: {
            theme: currentTheme(),
            displayMode: 'inline',
            availableDisplayModes: ['inline'],
            containerDimensions: {
              maxWidth: Math.max(rootEl.value?.clientWidth || 640, 280),
              maxHeight: 1200,
            },
            locale: typeof navigator !== 'undefined' ? navigator.language : 'zh-CN',
            platform: 'web',
            userAgent: 'go-magic',
          },
        })
        break
      }
      case 'tools/call': {
        const params = msg.params || {}
        const name = String(params.name || '').trim()
        if (!name) {
          replyError(msg.id, 'tool name is required')
          break
        }
        const args =
          params.arguments && typeof params.arguments === 'object' && !Array.isArray(params.arguments)
            ? (params.arguments as Record<string, unknown>)
            : {}
        const result = await callMcpAppTool({
          source: ui.value.source,
          server: ui.value.server || '',
          name,
          arguments: args,
        })
        reply(msg.id, result || {})
        break
      }
      case 'resources/read': {
        const uri = String(msg.params?.uri || '').trim()
        if (!uri) {
          replyError(msg.id, 'resource uri is required')
          break
        }
        const result = await readMcpAppResource({
          source: ui.value.source,
          server: ui.value.server || '',
          uri,
        })
        reply(msg.id, result || { contents: [] })
        break
      }
      case 'ui/open-link': {
        const url = String(msg.params?.url || '').trim()
        if (!/^(https?:|mailto:)/i.test(url)) {
          reply(msg.id, { isError: true })
          break
        }
        window.open(url, '_blank', 'noopener,noreferrer')
        reply(msg.id, {})
        break
      }
      case 'ui/message': {
        const rawBlocks: unknown = msg.params?.content
        const blocks: unknown[] = Array.isArray(rawBlocks) ? rawBlocks : []
        const text = blocks
          .filter((b): b is { type?: unknown; text?: unknown } => !!b && typeof b === 'object')
          .filter((b) => b.type === 'text' && typeof b.text === 'string')
          .map((b) => String(b.text))
          .join('\n')
          .trim()
        if (!text) {
          reply(msg.id, { isError: true })
          break
        }
        window.dispatchEvent(new CustomEvent(MCP_APP_MESSAGE_EVENT, { detail: { text } }))
        reply(msg.id, {})
        break
      }
      case 'ui/request-display-mode': {
        reply(msg.id, { mode: 'inline' })
        break
      }
      case 'ping': {
        reply(msg.id, {})
        break
      }
      default:
        replyError(msg.id, `unsupported method: ${method}`)
    }
  } catch (err) {
    replyError(msg.id, err instanceof Error ? err.message : String(err))
  }
}

async function load(force = false) {
  const target = props.tool.ui
  if (!target || !target.resource_uri) return
  const seq = ++loadSeq
  state.value = 'loading'
  errorText.value = ''
  frameHeight.value = 480

  const key = cacheKey(target)
  try {
    let text = ''
    const cached = htmlCache.get(key)
    if (!force && cached && Date.now() - cached.at < HTML_CACHE_TTL) {
      text = cached.text
    }
    if (!text) {
      const res = await readMcpAppResource({
        source: target.source,
        server: target.server || '',
        uri: target.resource_uri,
      })
      const contents = res.contents || []
      const hit = contents.find((c) => typeof c.text === 'string' && c.text) || contents[0]
      text = hit?.text || ''
      if (!text) throw new Error(t('chat.mcpAppEmpty'))
      htmlCache.set(key, { text, at: Date.now() })
    }
    if (seq !== loadSeq) return
    state.value = 'ready'
    await nextTick()
    if (seq !== loadSeq) return
    const frame = frameEl.value
    if (!frame) return
    // 先清空再赋值：同一份 srcdoc 重新设置不会触发重载，重试时卡片状态不刷新
    frame.srcdoc = ''
    await nextTick()
    if (seq !== loadSeq) return
    frame.srcdoc = text
  } catch (err) {
    if (seq !== loadSeq) return
    errorText.value = err instanceof Error ? err.message : String(err)
    state.value = 'error'
  }
}

function reload() {
  htmlCache.delete(cacheKey(ui.value))
  void load(true)
}

onMounted(() => {
  window.addEventListener('message', handleFrameMessage)
  void load()
})

onBeforeUnmount(() => {
  loadSeq++
  window.removeEventListener('message', handleFrameMessage)
})

// 卡片描述在流式阶段晚于工具结果到达（tool_ui 事件）：ui 变化时按新资源重载
watch(
  () => cacheKey(ui.value),
  (next, prev) => {
    if (next && next !== prev) void load()
  },
)
</script>

<style scoped>
.mcp-app-card {
  margin: 2px 0 6px;
  width: 100%;
  max-width: 720px;
  border: 1px solid #e6e6e6;
  border-radius: 10px;
  background: transparent;
  overflow: hidden;
}
.mcp-app-status {
  display: flex;
  align-items: center;
  gap: 8px;
  min-height: 44px;
  padding: 10px 12px;
  font-size: 12px;
  color: #8a8d96;
}
.mcp-app-status--error {
  color: #b45309;
  justify-content: space-between;
}
.mcp-app-error-text {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.mcp-app-retry {
  flex: none;
  border: 1px solid #e0e0e0;
  background: #fff;
  color: #333;
  border-radius: 5px;
  padding: 2px 8px;
  font-size: 12px;
  cursor: pointer;
}
.mcp-app-retry:hover {
  background: #f5f5f5;
}
.mcp-app-spinner {
  width: 12px;
  height: 12px;
  border-radius: 50%;
  border: 2px solid #d8d8d8;
  border-top-color: #8a8d96;
  animation: mcp-app-spin 0.8s linear infinite;
}
@keyframes mcp-app-spin {
  to {
    transform: rotate(360deg);
  }
}
.mcp-app-frame {
  display: block;
  width: 100%;
  border: 0;
  background: transparent;
}
@media (prefers-color-scheme: dark) {
  .mcp-app-card {
    border-color: #2c2d31;
  }
  .mcp-app-status {
    color: #8a8d96;
  }
  .mcp-app-status--error {
    color: #f0b46a;
  }
  .mcp-app-retry {
    background: #26272b;
    border-color: #3a3b3f;
    color: #d6d9df;
  }
  .mcp-app-retry:hover {
    background: #2f3035;
  }
  .mcp-app-spinner {
    border-color: #3a3b3f;
    border-top-color: #a0a3ab;
  }
}
</style>
