<template>
  <div class="models-providers-page">
    <div class="page-header">
      <h2>{{ t('modelsProviders.title') }}</h2>
      <n-space align="center">
        <!-- 刷新：重新拉 config + 供应商目录（后者决定"新增"下拉里的可选供应商） -->
        <n-button
          secondary
          :loading="refreshing"
          :disabled="refreshing"
          @click="handleRefresh"
        >
          <template #icon>
            <n-icon><RefreshOutline /></n-icon>
          </template>
          {{ t('common.refresh') }}
        </n-button>
        <n-button type="primary" @click="openAddProviderModal">
          {{ t('modelsProviders.addProvider') }}
        </n-button>
      </n-space>
    </div>

    <div class="page-content">
      <!-- 供应商列表（只显示已添加的） -->
      <div class="providers-list">
        <div class="section-title">{{ t('modelsProviders.providers') }}</div>
        <n-list hoverable clickable v-if="configProviders.length > 0">
          <n-list-item
            v-for="prov in configProviders"
            :key="prov.name"
            :class="{ active: selectedProvider === prov.name }"
            @click="selectProvider(prov.name)"
          >
            <div class="provider-item-row">
              <div class="provider-item">
                <div class="provider-info">
                  <span class="provider-name">{{ prov.name }}</span>
                  <n-tag v-if="prov.isCurrent" size="small" type="success">{{ t('modelsProviders.current') }}</n-tag>
                </div>
                <span class="model-count">{{ prov.models.length }} {{ t('modelsProviders.models') }}</span>
              </div>
              <n-button
                size="tiny"
                type="warning"
                ghost
                @click.stop="openEditProviderModal(prov.name)"
              >
                {{ t('common.edit') }}
              </n-button>
              <n-popconfirm @positive-click="deleteProvider(prov.name)">
                <template #trigger>
                  <n-button
                    size="tiny"
                    type="error"
                    ghost
                    @click.stop
                  >
                    {{ t('common.delete') }}
                  </n-button>
                </template>
                {{ t('modelsProviders.confirmDeleteProvider', { name: prov.name }) }}
              </n-popconfirm>
            </div>
          </n-list-item>
        </n-list>
        <n-empty v-else :description="t('modelsProviders.noProviders')" />
      </div>

      <!-- 模型列表 -->
      <div class="models-panel">
        <template v-if="selectedProvider">
          <div class="panel-header">
            <h3>{{ providerModels.length > 0 ? selectedProvider + ' - ' + t('modelsProviders.models') : t('modelsProviders.models') }}</h3>
          </div>

          <n-empty v-if="!providerModels.length" :description="t('modelsProviders.noModels')" />

          <div v-else class="models-grid">
            <div
              v-for="(model, index) in providerModels"
              :key="model"
              class="model-card"
              :class="{ current: isCurrentProvider && index === 0 }"
            >
              <div class="model-info">
                <span class="model-name">{{ model }}</span>
                <n-tag v-if="isCurrentProvider && index === 0" size="small" type="success">
                  {{ t('modelsProviders.currentModel') }}
                </n-tag>
              </div>
              <div class="model-actions">
                <n-button
                  v-if="!isCurrentProvider || index !== 0"
                  size="tiny"
                  type="primary"
                  @click="setCurrentModel(model)"
                >
                  {{ t('modelsProviders.setAsCurrent') }}
                </n-button>
              </div>
            </div>
          </div>


        </template>
        <n-empty v-else :description="t('modelsProviders.selectProvider')" />
      </div>
    </div>

    <!-- 添加/编辑供应商弹窗 -->
    <n-modal v-model:show="showProviderModal" preset="card" class="modal-responsive modal-scroll" :title="isEditing ? t('modelsProviders.editProvider') : t('modelsProviders.addProvider')" style="width: 500px; max-width: 96vw;">
      <n-form :model="editingProvider" label-placement="top">
        <n-form-item :label="t('modelsProviders.providerName')" path="name">
          <!-- tag + filterable：内置目录之外还要能自由命名。目录里只有一个
               `custom` 条目，加过之后就被"已配置的不再出现在下拉里"过滤掉，
               历史上因此只能添加一个自定义供应商。 -->
          <n-select
            v-if="!isEditing"
            v-model:value="editingProvider.name"
            :options="availableProviders"
            filterable
            tag
            :placeholder="t('modelsProviders.providerNamePlaceholder')"
          />
          <n-input v-else :value="editingProvider.name" disabled />
          <template #feedback>
            <span class="field-hint">{{ t('modelsProviders.providerNameHint') }}</span>
          </template>
        </n-form-item>
        <n-form-item :label="t('modelsProviders.models')">
          <div class="models-field">
            <n-dynamic-input
              v-model:value="editingProvider.models"
              :placeholder="t('modelsProviders.modelPlaceholder')"
            />
            <div class="fetch-models-bar">
              <n-button
                size="small"
                :loading="fetchingModels"
                :disabled="!editingProvider.name"
                :title="t('modelsProviders.fetchModels')"
                @click="handleFetchModels"
              >
                {{ fetchingModels ? t('modelsProviders.fetchingModels') : t('modelsProviders.fetchModels') }}
              </n-button>
              <span v-if="fetchedModelsTitle" class="fetch-models-status">{{ fetchedModelsTitle }}</span>
            </div>
            <!-- 在线拉取结果：勾选需要补充的模型，合并进上面的输入列表 -->
            <div v-if="fetchedModels.length" class="fetched-models">
              <div class="fetched-models-actions">
                <n-button size="tiny" text @click="selectAllFetched(true)">{{ t('modelsProviders.selectAll') }}</n-button>
                <n-button size="tiny" text @click="selectAllFetched(false)">{{ t('modelsProviders.selectNone') }}</n-button>
              </div>
              <n-checkbox-group v-model:value="selectedFetchedModels" class="fetched-models-list">
                <n-checkbox v-for="m in fetchedModels" :key="m" :value="m" :label="m" class="fetched-model-item" />
              </n-checkbox-group>
              <n-button
                size="small"
                type="primary"
                :disabled="!selectedFetchedModels.length"
                @click="addSelectedFetchedModels"
              >
                {{ t('modelsProviders.addSelected') }}
              </n-button>
            </div>
          </div>
        </n-form-item>
        <n-form-item :label="t('modelsProviders.apiKey')">
          <n-input-group>
            <n-input
              v-model:value="editingProvider.apiKey"
              type="password"
              show-password-on="click"
              :placeholder="t('modelsProviders.apiKeyPlaceholder')"
            />
            <n-button
              :loading="testing"
              :disabled="!editingProvider.name"
              :title="testTitle"
              @click="handleTestConnection"
            >
              <span
                v-if="testResult && !testing"
                class="test-dot"
                :class="testResult.ok ? 'dot-ok' : 'dot-fail'"
              ></span>
              {{ testing ? t('modelsProviders.testing') : t('modelsProviders.testConnection') }}
            </n-button>
          </n-input-group>
        </n-form-item>
        <n-form-item :label="t('modelsProviders.baseUrl')">
          <n-input
            v-model:value="editingProvider.baseUrl"
            :placeholder="t('modelsProviders.baseUrlPlaceholder')"
          />
        </n-form-item>
        <n-form-item :label="t('modelsProviders.visionLabel')">
          <n-select
            v-model:value="editingProvider.vision"
            :options="visionOptions"
            :placeholder="t('modelsProviders.visionAuto')"
          />
        </n-form-item>
      </n-form>
      <template #footer>
        <n-space justify="end">
          <n-button @click="showProviderModal = false">{{ t('common.cancel') }}</n-button>
          <n-button type="primary" @click="handleSaveProvider">{{ t('common.save') }}</n-button>
        </n-space>
      </template>
    </n-modal>

    <n-space v-if="loading" vertical class="loading">
      <n-spin size="large" />
    </n-space>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useMessage } from 'naive-ui'
import {
  NButton, NList, NListItem, NTag, NSelect, NModal, NForm, NFormItem,
  NInput, NInputGroup, NDynamicInput, NSpace, NEmpty, NSpin, NIcon,
  NCheckbox, NCheckboxGroup
} from 'naive-ui'
import { NPopconfirm } from 'naive-ui'
import { RefreshOutline } from '@vicons/ionicons5'
import { useModelsStore } from '@/stores/models'
import { useConfigStore } from '@/stores/config'
import * as providersApi from '@/api/providers'
import { getModelOptions } from '@/api/models'
import {
  normalizeModels,
  normalizeProviderName,
  planProviderSave,
  type ProviderSaveProblem
} from '@/utils/providerName'

const { t } = useI18n()
const message = useMessage()
const modelsStore = useModelsStore()
const configStore = useConfigStore()

const loading = computed(() => modelsStore.loading)
const showProviderModal = ref(false)
const isEditing = ref(false)

const editingProvider = ref({
  name: '',
  models: [] as string[],
  apiKey: '',
  baseUrl: '',
  vision: 'auto' as 'auto' | 'on' | 'off'
})

// 视觉支持三态：auto=按模型名自动检测，on/off=显式声明。
// 用字符串哨兵承载三态（naive Select 的值类型不支持 boolean/null 字面量）
const visionOptions: Array<{ label: string; value: 'auto' | 'on' | 'off' }> = [
  { label: t('modelsProviders.visionAuto'), value: 'auto' },
  { label: t('modelsProviders.visionOn'), value: 'on' },
  { label: t('modelsProviders.visionOff'), value: 'off' }
]

// 测试连接：用表单当前值（未保存也行）向该 provider 发一条轻量请求
const testing = ref(false)
const testResult = ref<providersApi.ProviderTestResult | null>(null)

// 详细结果放在按钮 title 里，hover 即可看到延迟或失败原因
const testTitle = computed(() => {
  if (!testResult.value) return ''
  return testResult.value.ok
    ? t('modelsProviders.testOk', { ms: testResult.value.latencyMs ?? 0 })
    : t('modelsProviders.testFailed') + (testResult.value.error ? `: ${testResult.value.error}` : '')
})

// ===== 从厂商 API 在线获取模型列表 =====
// 走后端 POST /api/providers/{name}/fetch-models：用表单当前值（未保存也行，
// 与测试连接同语义）实时调厂商 /models 端点，返回的列表勾选后合并进输入框。
const fetchingModels = ref(false)
const fetchedModels = ref<string[]>([])
const selectedFetchedModels = ref<string[]>([])
const fetchModelsError = ref('')

const fetchedModelsTitle = computed(() => {
  if (fetchModelsError.value) {
    return t('modelsProviders.fetchModelsFailed') + ': ' + fetchModelsError.value
  }
  if (fetchedModels.value.length) {
    return t('modelsProviders.fetchedCount', { n: fetchedModels.value.length })
  }
  return ''
})

function resetFetchedModels() {
  fetchedModels.value = []
  selectedFetchedModels.value = []
  fetchModelsError.value = ''
}

async function handleFetchModels() {
  const name = editingProvider.value.name
  if (!name || fetchingModels.value) return
  fetchingModels.value = true
  resetFetchedModels()
  try {
    const res = await providersApi.fetchProviderModels(name, {
      api_key: editingProvider.value.apiKey || undefined,
      base_url: editingProvider.value.baseUrl || undefined,
    })
    if (!res.ok || !res.models) {
      fetchModelsError.value = res.error || 'unknown error'
      return
    }
    fetchedModels.value = res.models
    // 默认勾选"列表里还没有的"——合并操作以补新为主，已有模型不用再勾
    const existing = new Set(editingProvider.value.models)
    selectedFetchedModels.value = res.models.filter(m => !existing.has(m))
  } catch (e: any) {
    fetchModelsError.value = e?.message || String(e)
  } finally {
    fetchingModels.value = false
  }
}

function selectAllFetched(all: boolean) {
  selectedFetchedModels.value = all ? [...fetchedModels.value] : []
}

function addSelectedFetchedModels() {
  const existing = new Set(editingProvider.value.models)
  const toAdd = selectedFetchedModels.value.filter(m => !existing.has(m))
  if (toAdd.length) {
    editingProvider.value.models = [...editingProvider.value.models, ...toAdd]
  }
  resetFetchedModels()
  message.success(t('modelsProviders.addedCount', { n: toAdd.length }))
}

function openAddProviderModal() {
  isEditing.value = false
  editingProvider.value = { name: '', models: [], apiKey: '', baseUrl: '', vision: 'auto' }
  testResult.value = null
  resetFetchedModels()
  showProviderModal.value = true
}

function openEditProviderModal(name: string) {
  isEditing.value = true
  const providers = configStore.config?.providers || {}
  const prov = providers[name] || {}
  editingProvider.value = {
    name,
    models: prov.models || [],
    apiKey: prov.api_key || '',
    baseUrl: prov.base_url || '',
    vision: prov.vision === true ? 'on' : prov.vision === false ? 'off' : 'auto'
  }
  testResult.value = null
  resetFetchedModels()
  showProviderModal.value = true
}

async function handleTestConnection() {
  const name = editingProvider.value.name
  if (!name || testing.value) return
  testing.value = true
  testResult.value = null
  try {
    testResult.value = await providersApi.testProvider(name, {
      api_key: editingProvider.value.apiKey || undefined,
      base_url: editingProvider.value.baseUrl || undefined,
      model: editingProvider.value.models?.[0] || undefined
    })
  } catch (e: any) {
    testResult.value = { ok: false, error: e?.message || String(e) }
  } finally {
    testing.value = false
  }
}

// 从配置中获取已添加的供应商列表
const configProviders = computed(() => {
  const providers = configStore.config?.providers || {}
  const currentProvider = configStore.config?.provider || ''
  return Object.entries(providers).map(([name, prov]: [string, any]) => ({
    name,
    models: prov.models || [],
    isCurrent: name === currentProvider
  }))
})

// 当前使用的供应商
const currentConfigProvider = computed(() => configStore.config?.provider || '')

// 新增供应商弹窗的候选与预设目录：从后端 /api/model/options 动态拉取，
// pkg/config.ListProviders 是唯一真源（display_name/base_url/推荐模型列表）。
// 前端不再维护自己的副本——历史上那份硬编码早已漂移（旧模型 ID、错误地址），
// 且切换供应商时因字段非空导致预设不再套用（模型不联动 bug 的根因）。
const availableProviders = ref<{ label: string; value: string }[]>([])
const providerPresets = ref<Record<string, { baseUrl: string; models: string[] }>>({})

async function loadProviderCatalog() {
  try {
    const opts = await getModelOptions()
    const configured = new Set(Object.keys(configStore.config?.providers || {}))
    const options: { label: string; value: string }[] = []
    const presets: Record<string, { baseUrl: string; models: string[] }> = {}
    for (const p of opts.providers || []) {
      presets[p.name] = { baseUrl: p.base_url || '', models: p.models || [] }
      // 已配置的供应商不在“新增”下拉里重复出现（修改走列表页的编辑按钮）
      if (!configured.has(p.name)) {
        options.push({ label: p.display_name || p.name, value: p.name })
      }
    }
    // SiliconFlow 走 OpenAI 兼容协议，后端目录未单列，保留为前端附加项
    if (!presets['siliconflow']) {
      presets['siliconflow'] = { baseUrl: 'https://api.siliconflow.cn/v1', models: [] }
      if (!configured.has('siliconflow')) {
        options.push({ label: t('modelsProviders.siliconflowLabel'), value: 'siliconflow' })
      }
    }
    providerPresets.value = presets
    availableProviders.value = options
  } catch {
    // 目录拉取失败时保底仍可添加自定义供应商
    availableProviders.value = [{ label: 'Custom (OpenAI Compatible)', value: 'custom' }]
  }
}

// 当前选中的供应商
const selectedProvider = ref('')

// 新增模式下选择/切换供应商：总是套用该供应商的预设（官方地址 + 完整推荐
// 模型列表），保证切换后模型跟着变化；无预设项（用户自己输入的名称）则清空
// 待用户填写。API Key 不清除——中转站场景常是同一个 key。
watch(() => editingProvider.value.name, (name) => {
  if (isEditing.value || !name) return
  const preset = providerPresets.value[name]
  if (preset) {
    if (preset.baseUrl) editingProvider.value.baseUrl = preset.baseUrl
    // 目录里的 custom 条目是"模板"（唯一没有官方地址的条目）：它的模型列表
    // 只是占位（"default"），预填进去等于塞一个必然 404 的假模型 ID，清空
    // 让用户按自己的中转站填真实模型名
    editingProvider.value.models = preset.baseUrl ? [...preset.models] : []
  } else {
    editingProvider.value.baseUrl = ''
    editingProvider.value.models = []
  }
})

// 当前选中的供应商是否是当前供应商
const isCurrentProvider = computed(() => {
  return selectedProvider.value === currentConfigProvider.value
})

// 当前选中供应商的模型列表
const providerModels = computed(() => {
  const providers = configStore.config?.providers || {}
  return providers[selectedProvider.value]?.models || []
})

function selectProvider(name: string) {
  selectedProvider.value = name
}

// 保存校验问题的提示文案（顺序即 providerName.ts 里 push 的优先级）
const saveProblemKeys: Record<ProviderSaveProblem, string> = {
  name: 'modelsProviders.problemInvalidName',
  nameExists: 'modelsProviders.problemNameExists',
  baseUrl: 'modelsProviders.problemBaseUrlRequired',
  models: 'modelsProviders.problemModelsRequired'
}

async function handleSaveProvider() {
  const name = normalizeProviderName(editingProvider.value.name)
  // 过滤动态输入里未填写的空行，避免空模型 ID 进配置
  const models = normalizeModels(editingProvider.value.models)
  const plan = planProviderSave(
    { name, baseUrl: editingProvider.value.baseUrl, models, isEditing: isEditing.value },
    providerPresets.value,
    configProviders.value.map(p => p.name)
  )
  if (!plan.ok) {
    const problem = plan.problems[0]
    if (problem) message.error(t(saveProblemKeys[problem]))
    return
  }

  await configStore.saveProvider({
    name,
    apiKey: editingProvider.value.apiKey,
    baseUrl: editingProvider.value.baseUrl,
    models,
    vision: editingProvider.value.vision === 'on'
      ? true
      : editingProvider.value.vision === 'off'
        ? false
        : null
  })
  showProviderModal.value = false
  await configStore.loadConfig()
  // 重建“新增”下拉：刚保存的供应商要从候选里移除（避免重复出现在下拉中）
  await loadProviderCatalog()

  if (isEditing.value) {
    // 编辑后刷新当前选择
    await refreshModelsList()
  } else {
    // 添加后选中新供应商
    selectedProvider.value = name
  }
}

async function deleteProvider(name: string) {
  await providersApi.deleteProvider(name)
  await configStore.loadConfig()
  // 重建“新增”下拉：被删除的供应商要重新出现在候选里
  await loadProviderCatalog()
  // Update selected provider
  const providers = configStore.config?.providers || {}
  if (selectedProvider.value === name) {
    selectedProvider.value = Object.keys(providers)[0] || ''
  }
}

async function setCurrentModel(model: string) {
  // 如果不在当前供应商，先切换到该供应商
  if (selectedProvider.value !== currentConfigProvider.value) {
    const providers = configStore.config?.providers || {}
    const currentModels = providers[selectedProvider.value]?.models || []
    const newModels = [model, ...currentModels.filter(m => m !== model)]
    // 切换供应商并设置当前模型
    await configStore.updateConfig({
      provider: selectedProvider.value,
      model: model,
      providers: {
        ...providers,
        [selectedProvider.value]: {
          ...providers[selectedProvider.value],
          models: newModels
        }
      }
    })
  } else {
    // 在当前供应商，只需更新模型顺序
    const providers = { ...configStore.config?.providers }
    const currentModels = providers[selectedProvider.value]?.models || []
    const newModels = [model, ...currentModels.filter(m => m !== model)]
    await configStore.updateConfig({
      model: model,
      providers: {
        ...providers,
        [selectedProvider.value]: {
          ...providers[selectedProvider.value],
          models: newModels
        }
      }
    })
  }
  await configStore.loadConfig()
}

async function refreshModelsList() {
  // 重新获取配置
  await configStore.loadConfig()
}

// 刷新按钮：config 与供应商目录都重拉一遍。目录必须在 config 之后拉——
// loadProviderCatalog 靠 configStore.config.providers 判断哪些供应商"已配置"，
// 先拉目录会把已配置项也塞进"新增"下拉里。
const refreshing = ref(false)
async function handleRefresh() {
  if (refreshing.value) return
  refreshing.value = true
  try {
    await configStore.loadConfig()
    await loadProviderCatalog()
    // 选中项保持有效：供应商可能已被删除/改名，落到无效值就回退到当前或首个
    const names = configProviders.value.map(p => p.name)
    if (!names.includes(selectedProvider.value)) {
      selectedProvider.value = names.includes(currentConfigProvider.value)
        ? currentConfigProvider.value
        : names[0] || ''
    }
    message.success(t('common.refreshed'))
  } catch (e: any) {
    message.error(e?.message || t('common.refreshFailed'))
  } finally {
    refreshing.value = false
  }
}

onMounted(async () => {
  await configStore.loadConfig()
  // 拉取内置供应商目录（需先有 config 才能区分“已配置”项）
  await loadProviderCatalog()
  // 默认选中当前供应商
  if (currentConfigProvider.value) {
    selectedProvider.value = currentConfigProvider.value
  } else if (configProviders.value.length > 0) {
    selectedProvider.value = configProviders.value[0].name
  }
})
</script>

<style scoped>
.models-providers-page {
  height: 100%;
  display: flex;
  flex-direction: column;
}

.page-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 20px;
}

.page-header h2 {
  margin: 0;
}

.page-content {
  display: flex;
  gap: 20px;
  flex: 1;
  overflow: hidden;
}

.providers-list {
  width: 350px;
  flex-shrink: 0;
}

.providers-list .section-title {
  font-size: 14px;
  color: #666;
  margin-bottom: 10px;
  padding-left: 10px;
}

.provider-item-row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.provider-item {
  flex: 1;
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.provider-info {
  display: flex;
  align-items: center;
  gap: 8px;
}

.provider-name {
  font-weight: 500;
}

.model-count {
  font-size: 12px;
  color: #999;
}

.models-panel {
  flex: 1;
  overflow: auto;
}

.panel-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 20px;
}

.panel-header h3 {
  margin: 0;
}

.models-grid {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.model-card {
  display: flex;
  justify-content: space-between;
  align-items: center;
  padding: 16px;
  background: #f5f5f5;
  border-radius: 8px;
  border: 2px solid transparent;
}

.model-card.current {
  border-color: #18a058;
  background: #f0fff0;
}

.model-info {
  display: flex;
  align-items: center;
  gap: 12px;
}

.model-name {
  font-weight: 500;
}

.model-actions {
  display: flex;
  gap: 8px;
}

.switch-provider {
  margin-top: 20px;
}

.loading {
  position: absolute;
  top: 50%;
  left: 50%;
  transform: translate(-50%, -50%);
}

.test-dot {
  display: inline-block;
  width: 8px;
  height: 8px;
  border-radius: 50%;
  margin-right: 6px;
  flex-shrink: 0;
}
/* n-form-item 的 feedback 槽：单行提示文本，行高按 ≥1.4em 给（line-height:1
   配弹性居中会削掉 Windows 字体回退的上伸部） */
.field-hint {
  font-size: 12px;
  line-height: 1.5;
  color: var(--n-text-color-3, #909399);
}
.dot-ok {
  background: #18a058;
}
.dot-fail {
  background: #d03050;
}

/* 移动端:左右分栏改为上下堆叠 */
@media (max-width: 768px) {
  .page-header {
    flex-wrap: wrap;
    gap: 8px;
    margin-bottom: 12px;
  }
  .page-content {
    flex-direction: column;
    overflow: visible;
    gap: 14px;
  }
  .providers-list {
    width: 100%;
  }
}

/* 在线获取模型列表 */
.models-field {
  width: 100%;
}

.fetch-models-bar {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-top: 6px;
}

.fetch-models-status {
  font-size: 12px;
  opacity: 0.75;
  word-break: break-all;
}

.fetched-models {
  margin-top: 8px;
  padding: 8px 10px;
  border: 1px solid var(--n-border-color, rgba(128, 128, 128, 0.25));
  border-radius: 6px;
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.fetched-models-actions {
  display: flex;
  gap: 12px;
}

.fetched-models-list {
  max-height: 200px;
  overflow-y: auto;
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.fetched-model-item {
  font-family: monospace;
  font-size: 12px;
}

/* 深色模式：模型卡底色/标题/当前模型高亮为自绘浅色值 */
@media (prefers-color-scheme: dark) {
  .providers-list .section-title {
    color: #a9a9b4;
  }

  .model-count {
    color: #8b8b95;
  }

  .model-card {
    background: #22222a;
  }

  .model-card.current {
    background: #14261a;
    border-color: #2e7d4f;
  }
}
</style>