import { defineStore } from 'pinia'
import { ref } from 'vue'
import * as systemApi from '@/api/system'
import type { SystemInfo, SystemStats } from '@/api/system'

export const useSystemStore = defineStore('system', () => {
  const info = ref<SystemInfo | null>(null)
  const stats = ref<SystemStats | null>(null)
  const health = ref<{ status: string } | null>(null)
  const loading = ref(false)
  // 'all' = 三项全失败；'partial' = 部分失败。模板据此给错误条 + 重试，
  // 不再只 console.error（用户看到空白字段会以为"本来就没有"）。
  const error = ref<'all' | 'partial' | null>(null)

  async function loadInfo() {
    info.value = await systemApi.getSystemInfo()
  }

  async function loadStats() {
    stats.value = await systemApi.getSystemStats()
  }

  async function checkHealth() {
    health.value = await systemApi.getHealth()
  }

  async function loadAll() {
    loading.value = true
    error.value = null
    try {
      const results = await Promise.allSettled([
        loadInfo(),
        loadStats(),
        checkHealth(),
      ])
      let failed = 0
      results.forEach((r, i) => {
        if (r.status === 'rejected') {
          failed++
          console.error(`loadAll [${i}] failed:`, r.reason)
        }
      })
      if (failed === results.length) error.value = 'all'
      else if (failed > 0) error.value = 'partial'
    } finally {
      loading.value = false
    }
  }

  return {
    info,
    stats,
    health,
    loading,
    error,
    loadInfo,
    loadStats,
    checkHealth,
    loadAll,
  }
})
