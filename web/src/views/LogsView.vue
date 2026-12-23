<template>
  <div>
    <n-space justify="space-between" style="margin-bottom: 16px;" :wrap="true" align="center">
      <h2>{{ t('logs.title') }}</h2>
      <n-space :size="8" :wrap="true">
        <n-input
          v-model:value="logQuery"
          size="small"
          clearable
          :placeholder="t('logs.search')"
          style="width: 190px;"
        >
          <template #prefix>
            <n-icon :component="SearchOutline" />
          </template>
        </n-input>
        <n-select v-model:value="logLevel" :options="levelOptions" style="width: 120px;" clearable :placeholder="t('common.all')" />
        <n-button @click="loadLogs" :loading="loading">{{ t('common.refresh') }}</n-button>
        <n-button :disabled="filteredLines.length === 0" @click="exportLogs">{{ t('logs.export') }}</n-button>
        <n-button :type="logsStore.streaming ? 'error' : 'primary'" @click="toggleStreaming">
          {{ logsStore.streaming ? t('logs.stopStream') : t('logs.startStream') }}
        </n-button>
      </n-space>
    </n-space>

    <n-alert v-if="error" type="error" style="margin-bottom: 16px;" closable @close="error = null">
      {{ error }}
    </n-alert>

    <n-spin :show="loading">
      <!-- 用类而非内联样式：背景/级别色需要跟随深色模式，高度随视口收缩 -->
      <div ref="logContainer" class="log-viewer">
        <div
          v-for="(line, index) in filteredLines"
          :key="index"
          class="log-line"
          :class="lineClass(line)"
        >
          {{ line }}
        </div>
        <n-empty
          v-if="filteredLines.length === 0 && !loading"
          :description="displayLines.length === 0 ? t('logs.noLogs') : t('logs.noMatch')"
        />
      </div>
    </n-spin>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted } from 'vue'
import { useI18n } from 'vue-i18n'
import { useLogsStore } from '@/stores/logs'
import { SearchOutline } from '@vicons/ionicons5'
import { NAlert, NButton, NEmpty, NIcon, NInput, NSelect, NSpace, NSpin } from 'naive-ui'

const { t } = useI18n()
const logsStore = useLogsStore()

const loading = ref(false)
const error = ref<string | null>(null)
const logLevel = ref<string | null>(null)
const logQuery = ref('')
const logContainer = ref<HTMLDivElement>()
let abortController: AbortController | null = null

const levelOptions = [
  { label: 'DEBUG', value: 'debug' },
  { label: 'INFO', value: 'info' },
  { label: 'WARN', value: 'warn' },
  { label: 'ERROR', value: 'error' },
]

function formatLogLine(line: { timestamp: string; level: string; message: string; source: string }): string {
  const level = (line.level || 'info').toUpperCase()
  const source = line.source ? ` ${line.source}` : ''
  return `[${line.timestamp}] [${level}]${source} ${line.message}`
}

const displayLines = computed(() => logsStore.logs.map(formatLogLine))

const filteredLines = computed(() => {
  let lines = displayLines.value
  if (logLevel.value) {
    const levelUpper = logLevel.value.toUpperCase()
    lines = lines.filter(line => line.includes(`[${levelUpper}]`))
  }
  const q = logQuery.value.trim().toLowerCase()
  if (q) {
    lines = lines.filter(line => line.toLowerCase().includes(q))
  }
  return lines
})

function lineClass(line: string): string {
  if (line.includes('[ERROR]')) return 'log-error'
  if (line.includes('[WARN]')) return 'log-warn'
  if (line.includes('[INFO]')) return 'log-info'
  if (line.includes('[DEBUG]')) return 'log-debug'
  return ''
}

// 导出当前筛选结果（级别 + 关键字）为 .log 文件
function exportLogs(): void {
  if (filteredLines.value.length === 0) return
  const blob = new Blob([filteredLines.value.join('\n')], { type: 'text/plain;charset=utf-8' })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = `magic-logs-${new Date().toISOString().slice(0, 19).replace(/[:T]/g, '-')}.log`
  a.click()
  URL.revokeObjectURL(url)
}

async function loadLogs(): Promise<void> {
  loading.value = true
  error.value = null
  try {
    await logsStore.loadLogs(200)
    scrollToBottom()
  } catch {
    error.value = t('logs.failedToLoad')
  } finally {
    loading.value = false
  }
}

async function toggleStreaming(): Promise<void> {
  if (logsStore.streaming) {
    stopStreaming()
  } else {
    await startStreaming()
  }
}

async function startStreaming(): Promise<void> {
  if (abortController) return
  error.value = null
  try {
    abortController = await logsStore.startStreaming()
  } catch (e) {
    const errMsg = e instanceof Error ? e.message : String(e)
    error.value = errMsg
  }
}

function stopStreaming(): void {
  if (abortController) {
    logsStore.stopStreaming(abortController)
    abortController = null
  }
}

function scrollToBottom(): void {
  setTimeout(() => {
    if (logContainer.value) {
      logContainer.value.scrollTop = logContainer.value.scrollHeight
    }
  }, 10)
}

onMounted(() => {
  loadLogs()
})

onUnmounted(() => {
  stopStreaming()
})
</script>

<style scoped>
.log-viewer {
  /* 随视口收缩：小屏不再固定 600px 撑出滚动条，大屏也不浪费空间 */
  height: min(600px, calc(100vh - 220px));
  min-height: 240px;
  overflow-y: auto;
  font-family: 'Consolas', 'Monaco', monospace;
  font-size: 13px;
  line-height: 1.55;
  background: #f8f8f8;
  color: #333;
  padding: 12px;
  border-radius: 6px;
}

.log-line {
  white-space: pre-wrap;
  word-break: break-all;
  padding: 1px 0;
}

.log-line.log-error { color: #dc2626; }
.log-line.log-warn { color: #d97706; }
.log-line.log-info { color: #2563eb; }
.log-line.log-debug { color: #6b7280; }

@media (max-width: 768px) {
  .log-viewer {
    height: calc(100vh - 260px);
    min-height: 200px;
    font-size: 12px;
    padding: 8px;
  }
}

@media (prefers-color-scheme: dark) {
  .log-viewer {
    background: #16161a;
    color: #d4d4da;
  }
  .log-line.log-error { color: #f87171; }
  .log-line.log-warn { color: #fbbf24; }
  .log-line.log-info { color: #7aa7ff; }
  .log-line.log-debug { color: #9ca3af; }
}
</style>
