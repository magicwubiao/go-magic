<template>
  <!-- 执行过程：把「思考 + 工具调用」合并成一个折叠区（WorkBuddy 风格）。
       最外层折叠 = 纯显隐开关（渲染不受状态影响），默认折叠。
       展开后：按发生顺序穿插 思考段（各自独立可折叠） ↔ 工具调用卡片。
       最终回答由父组件单独渲染在折叠区之外，不受这里影响。 -->
  <div v-if="hasProcess" class="process-block">
    <button class="process-toggle" type="button" :aria-expanded="expanded" @click="toggle">
      <span class="process-indicator" :class="{ pulsing: streaming }"></span>
      <span class="process-title">{{ statusText }}</span>
      <span v-if="toolCount > 0" class="process-meta">{{ t('chat.processSteps', { n: toolCount }) }}</span>
      <span v-if="failedCount > 0" class="process-failed">{{ t('chat.processFailedSteps', { n: failedCount }) }}</span>
      <span v-if="durationText" class="process-duration">{{ durationText }}</span>
      <span class="process-chevron" :class="{ open: expanded }">
        <svg viewBox="0 0 16 16" width="12" height="12" aria-hidden="true">
          <path d="M4 6l4 4 4-4" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" />
        </svg>
      </span>
    </button>

    <!-- 折叠态也把本轮生成的图片/视频/音频小样露出来：生成结果不该藏在
         "执行过程" 折叠区里；展开后由各工具卡片各自展示，这里不再重复。 -->
    <MediaPreviewList v-if="!expanded && mediaItems.length" :media="mediaItems" class="process-media" />

    <!-- MCP Apps 交互卡片（如剪映预览卡）：工具结果带 _meta.ui 时始终展示，
         不藏在"执行过程"折叠区里——卡片本身就是交付物。 -->
    <div v-if="appCards.length" class="process-apps">
      <McpAppCard v-for="tc in appCards" :key="tc.id" :tool="tc" />
    </div>

    <n-collapse-transition :show="expanded">
      <div class="process-body">
        <template v-for="item in items" :key="item.key">
          <ThoughtBlock
            v-if="item.kind === 'text'"
            :text="item.text || ''"
            :streaming="!!props.streaming"
          />
          <ToolCallCard
            v-else-if="item.tool"
            :tool="item.tool"
          />
        </template>
      </div>
    </n-collapse-transition>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { NCollapseTransition } from 'naive-ui'
import ToolCallCard from './ToolCallCard.vue'
import ThoughtBlock from './ThoughtBlock.vue'
import MediaPreviewList from './MediaPreviewList.vue'
import McpAppCard from './McpAppCard.vue'
import type { ToolCallEvent } from '@/stores/chat'
import { extractToolMedia, type MediaArtifact } from '@/utils/mediaPreview'

interface ProcessSegment {
  kind: 'text' | 'tool'
  end?: number
  toolCallId?: string
}

const props = defineProps<{
  // 完整文本（含 <think> 标签）。文本段通过 [start, end) 切片取用。
  content: string
  segments?: ReadonlyArray<unknown> | ProcessSegment[]
  tools: ToolCallEvent[]
  streaming?: boolean
  // 无 segments 时（例如 Bot 的实时流）是否也把 content 渲染进过程区。
  // Chat 页无 segments 时 content 由父组件正文渲染，置 false；
  // Bot 页没有正文组件承载思考，需置 true 才能在过程区看到思考。
  includeContentWithoutSegments?: boolean
}>()

const { t } = useI18n()

// 只抽取 <think>...</think> 内的思考文本（无 segments 的 Bot 场景用）。
// 未闭合的 <think> 视为思考（流式窗口）。
function extractThinkOnly(content: string): string {
  const low = content.toLowerCase()
  const OPEN = '<think>'
  const CLOSE = '</think>'
  const parts: string[] = []
  let cursor = 0
  while (true) {
    const oi = low.indexOf(OPEN, cursor)
    if (oi === -1) break
    const ci = low.indexOf(CLOSE, oi + OPEN.length)
    if (ci === -1) {
      parts.push(content.substring(oi + OPEN.length))
      break
    }
    parts.push(content.substring(oi + OPEN.length, ci))
    cursor = ci + CLOSE.length
  }
  return parts.map((p) => p.trim()).filter(Boolean).join('\n\n')
}

// 默认跟随执行状态：执行中自动展开看进展，结束自动折叠；
// 用户手动 toggle 后固定，不再被状态改回。
const userToggled = ref(false)
const expanded = ref(!!props.streaming)

watch(
  () => !!props.streaming,
  (v, old) => {
    if (userToggled.value) return
    if (v) expanded.value = true
    else if (old) expanded.value = false
  },
  { immediate: true },
)

function toggle() {
  userToggled.value = true
  expanded.value = !expanded.value
}

// ---- segments 规范化 ----
const normalizedSegments = computed<ProcessSegment[]>(() => {
  const raw = props.segments
  if (!raw || raw.length === 0) return []
  const out: ProcessSegment[] = []
  for (const s of raw) {
    if (!s || typeof s !== 'object') continue
    const obj = s as Record<string, unknown>
    if (obj.kind === 'text' && typeof obj.end === 'number') {
      out.push({ kind: 'text', end: obj.end })
    } else if (obj.kind === 'tool' && typeof obj.toolCallId === 'string') {
      out.push({ kind: 'tool', toolCallId: obj.toolCallId })
    }
  }
  return out
})

// ---- 文本切片：text 段 [start, end)，tool 段不消耗文本 ----
function textStartOf(idx: number): number {
  const segs = normalizedSegments.value
  for (let i = idx - 1; i >= 0; i--) {
    if (segs[i].kind === 'text') return segs[i].end as number
  }
  return 0
}

const toolsById = computed<Record<string, ToolCallEvent>>(() => {
  const m: Record<string, ToolCallEvent> = {}
  for (const tc of props.tools) {
    if (tc && tc.id) m[tc.id] = tc
  }
  return m
})

// ---- 解析出展示项：有 segments 时按序切片，否则单段兜底 ----
// 注意：最后一个 text 段若其后没有 tool 段，它是「最终回答」，由父组件的
// ReasoningContent 单独渲染，不放进过程区（否则和下方正文重复）。
const items = computed<Array<{ key: string; kind: 'text' | 'tool'; text?: string; tool?: ToolCallEvent }>>(() => {
  const segs = normalizedSegments.value
  const out: Array<{ key: string; kind: 'text' | 'tool'; text?: string; tool?: ToolCallEvent }> = []

  // 找最后一个 text 段下标，并判断其后是否还有 tool 段
  let lastTextIdx = -1
  for (let i = segs.length - 1; i >= 0; i--) {
    if (segs[i].kind === 'text') {
      lastTextIdx = i
      break
    }
  }
  const lastTextIsFinal =
    lastTextIdx !== -1 && !segs.slice(lastTextIdx + 1).some((s) => s.kind === 'tool')

  if (segs.length === 0) {
    // 无 segments：默认整段文本交给父组件正文渲染，过程区只放工具卡片。
    // Bot 场景（includeContentWithoutSegments）没有独立正文组件承载思考，
    // 这里只取 <think> 段放进过程区（思考外的叙述属于正文，交给
    // ReasoningContent 渲染，避免与正文重复）。
    if (props.includeContentWithoutSegments && props.content) {
      const thinkText = extractThinkOnly(props.content)
      if (thinkText) out.push({ key: 'text_think', kind: 'text', text: thinkText })
    }
    return out
  }
  segs.forEach((seg, idx) => {
    if (seg.kind === 'text') {
      if (lastTextIsFinal && idx === lastTextIdx) return // 最终回答不进过程区
      const start = Math.max(0, Math.min(textStartOf(idx), seg.end as number))
      const text = props.content.substring(start, seg.end as number)
      out.push({ key: `seg_${idx}`, kind: 'text', text })
    } else {
      const tool = seg.toolCallId ? toolsById.value[seg.toolCallId] : undefined
      if (tool) out.push({ key: `seg_${idx}`, kind: 'tool', tool })
    }
  })
  return out
})

// MCP Apps 交互卡片：带 ui.resource_uri 的工具调用（成功完成后才渲染）
const appCards = computed<ToolCallEvent[]>(() =>
  props.tools.filter(
    (tc) => !!tc && tc.status !== 'running' && tc.success !== false && !!tc.ui?.resource_uri,
  ),
)

// 本轮工具产生的媒体产物（图片/视频/音频）：折叠态在过程区外露一条预览。
// 基于 props.tools 而不是 items —— Bot 场景没有 segments，items 里不含工具卡片。
// 只取成功完成的工具：失败结果里的路径是报错信息（如找不到的输入图），不是产物。
const mediaItems = computed<MediaArtifact[]>(() => {
  const out: MediaArtifact[] = []
  const seen = new Set<string>()
  for (const tc of props.tools) {
    if (!tc || tc.status === 'running' || tc.status === 'error' || tc.success === false) continue
    for (const m of extractToolMedia(tc)) {
      if (seen.has(m.path)) continue
      seen.add(m.path)
      out.push(m)
    }
  }
  return out
})

// 即使没有可折叠的过程文本/工具卡片（如 Bot 仅产出媒体），只要有媒体产物也要渲染，
// 否则折叠态预览会跟着整块过程区一起消失。
const hasProcess = computed(
  () =>
    mediaItems.value.length > 0 ||
    appCards.value.length > 0 ||
    items.value.some((it) => (it.kind === 'text' ? !!it.text?.trim() : !!it.tool)),
)
const toolCount = computed(() => items.value.filter((it) => it.kind === 'tool').length)
// 失败只做低干扰提示（标题行右侧一个淡色计数），不把整条执行过程染红：
// 多数失败是重试/探测过程中的正常噪声，标题变红会让整轮对话看起来像出了事故。
const failedCount = computed(() => props.tools.filter((tc) => tc.status === 'error' || tc.success === false).length)

const statusText = computed(() => {
  if (props.streaming) return t('chat.processRunning')
  return t('chat.processDone')
})

// ---- 耗时：取所有工具耗时之和（字符串形如 "2.2s"） ----
const durationText = computed(() => {
  let total = 0
  let found = false
  for (const tc of props.tools) {
    const m = /([\d.]+)\s*s/.exec(tc.duration || '')
    if (m) {
      total += parseFloat(m[1])
      found = true
    }
  }
  return found ? `${total.toFixed(1)}s` : ''
})
</script>

<style scoped>
.process-block {
  margin-bottom: 2px;
}

.process-toggle {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  padding: 2px 0;
  background: none;
  border: none;
  cursor: pointer;
  user-select: none;
  color: #6b7280;
  font-size: 13px;
  font-weight: 500;
  text-align: left;
}
.process-toggle:hover {
  color: #374151;
}

.process-indicator {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: #9ca3af;
  flex-shrink: 0;
  transition: background 0.2s;
}
.process-indicator.pulsing {
  background: #3b82f6;
  animation: process-pulse 1.4s ease-out infinite;
}
@keyframes process-pulse {
  0% { box-shadow: 0 0 0 0 rgba(59, 130, 246, 0.4); }
  100% { box-shadow: 0 0 0 6px rgba(59, 130, 246, 0); }
}

.process-title {
  flex-shrink: 0;
}

.process-meta,
.process-failed,
.process-duration {
  font-size: 11.5px;
  color: #9ca3af;
  font-family: 'SF Mono', 'Consolas', monospace;
  font-variant-numeric: tabular-nums;
  flex-shrink: 0;
}

.process-failed {
  color: #b07a7a;
}

.process-chevron {
  margin-left: auto;
  color: #9ca3af;
  display: inline-flex;
  transition: transform 0.2s;
}
.process-chevron.open {
  transform: rotate(180deg);
}
.process-toggle:hover .process-chevron {
  color: #6b7280;
}

.process-body {
  display: flex;
  flex-direction: column;
  gap: 6px;
  padding: 10px 0 6px 0;
}

/* 折叠态媒体预览：与过程标题的图标对齐留白 */
.process-media {
  padding: 8px 0 0 16px;
}

.process-apps {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 8px 0 2px 16px;
}

@media (prefers-color-scheme: dark) {
  .process-toggle {
    color: #9ca3af;
  }
  .process-toggle:hover {
    color: #d1d5db;
  }
  .process-indicator {
    background: #6b7280;
  }
  .process-indicator.pulsing {
    background: #60a5fa;
  }
  @keyframes process-pulse {
    0% { box-shadow: 0 0 0 0 rgba(96, 165, 250, 0.4); }
    100% { box-shadow: 0 0 0 6px rgba(96, 165, 250, 0); }
  }
  .process-meta,
  .process-failed,
  .process-duration {
    color: #6b7280;
  }
  .process-failed {
    color: #b08a8a;
  }
  .process-chevron {
    color: #6b7280;
  }
}
</style>
