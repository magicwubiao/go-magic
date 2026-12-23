<template>
  <div class="auth-container">
    <div class="auth-header">
      <locale-switch light />
    </div>
    <n-card class="auth-card" :title="authStore.configured ? t('auth.login') : t('auth.setPassword')">
      <n-alert v-if="expiredNotice && !alertText" type="warning" style="margin-bottom: 16px;">
        {{ t('auth.sessionExpired') }}
      </n-alert>
      <n-alert v-if="alertText" type="error" style="margin-bottom: 16px;" closable @close="clearError">
        {{ alertText }}
      </n-alert>

      <n-form @submit.prevent="handleSubmit">
        <n-form-item :label="t('auth.password')">
          <n-input
            v-model:value="password"
            :type="showPassword ? 'text' : 'password'"
            :placeholder="t('auth.enterPassword')"
            :minlength="8"
            autofocus
          >
            <template #suffix>
              <n-button
                quaternary
                circle
                size="small"
                :title="showPassword ? t('auth.hidePassword') : t('auth.showPassword')"
                @click="showPassword = !showPassword"
              >
                <template #icon>
                  <n-icon>
                    <svg v-if="showPassword" viewBox="0 0 512 512" width="16" height="16">
                      <path fill="none" stroke="currentColor" stroke-linecap="round" stroke-linejoin="round" stroke-width="32" d="M400 256c-28.9 33.1-64.6 64-144 64s-115.1-30.9-144-64c28.9-33.1 64.6-64 144-64s115.1 30.9 144 64z"/>
                      <line x1="80" y1="112" x2="432" y2="400" stroke="currentColor" stroke-linecap="round" stroke-miterlimit="10" stroke-width="32"/>
                    </svg>
                    <svg v-else viewBox="0 0 512 512" width="16" height="16">
                      <path d="M255.66 112c-77.94 0-157.89 45.11-220.83 135.33a16 16 0 0 0-.27 17.77C82.92 340.8 161.8 400 255.66 400c92.84 0 173.34-59.38 221.79-135.25a16.14 16.14 0 0 0 0-17.47C428.89 172.28 347.8 112 255.66 112z"/>
                      <circle cx="256" cy="256" r="80" fill="none" stroke="currentColor" stroke-miterlimit="10" stroke-width="32"/>
                    </svg>
                  </n-icon>
                </template>
              </n-button>
            </template>
          </n-input>
        </n-form-item>

        <n-form-item v-if="authStore.configured" :show-label="false" class="remember-item">
          <n-checkbox v-model:checked="remember">
            {{ t('auth.rememberMe') }}
          </n-checkbox>
        </n-form-item>

        <n-button type="primary" block :loading="authStore.loading" @click="handleSubmit">
          {{ authStore.configured ? t('auth.loginButton') : t('auth.setPasswordButton') }}
        </n-button>
      </n-form>

      <n-text v-if="!authStore.configured" depth="3" style="display: block; margin-top: 12px; text-align: center;">
        {{ t('auth.firstTimeSetup') }}
      </n-text>
    </n-card>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { useAuthStore } from '@/stores/auth'
import type { AuthErrorCode } from '@/stores/auth'
import { useMessage } from 'naive-ui'
import { NAlert, NButton, NCard, NCheckbox, NForm, NFormItem, NIcon, NInput, NText } from 'naive-ui'
import LocaleSwitch from '@/components/LocaleSwitch.vue'
import { redeemPairToken } from '@/api/access'
import { setAuthToken } from '@/api/client'

const { t } = useI18n()
const route = useRoute()
const router = useRouter()
const message = useMessage()
const authStore = useAuthStore()
const password = ref('')
const showPassword = ref(false)
const remember = ref(true)
// 纯前端的校验（如密码长度）不进 store，避免和接口错误混在一起
const localError = ref('')

// 服务端错误按分类码映射文案：早前直接把异常 message 当文案，会先渲染一帧
// 原始英文 "Unauthorized" 再被覆盖，看上去像"弹了个错误"。
function errorTextFor(code: AuthErrorCode): string {
  switch (code) {
    case 'rate_limited':
      return t('auth.tooManyAttempts')
    case 'conflict':
      return t('auth.alreadyConfigured')
    case 'server':
      return t('auth.serverError')
    case 'network':
      return t('auth.serverUnreachable')
    default:
      return t('auth.loginFailed')
  }
}

const alertText = computed(() =>
  localError.value || (authStore.errorCode ? errorTextFor(authStore.errorCode) : ''))

// 会话过期 / 被 401 踢回时带 ?expired=1，给用户一个明确的原因。
const expiredNotice = computed(() => route.query.expired === '1')

// 登录成功后的落点：redirect 只接受站内 hash 路径，防止开放跳转。
function postLoginTarget(): string {
  const r = route.query.redirect
  if (typeof r === 'string' && r.startsWith('/') && !r.startsWith('//') && !r.startsWith('/login')) {
    return r
  }
  return '/'
}

function clearError(): void {
  localError.value = ''
  authStore.clearError()
}

onMounted(async () => {
  // 手机扫码免密登录：URL 形如 /#/login?pair=<一次性配对码>。
  // 先尝试兑换配对码，成功即直接进主界面；失败（过期/已用/被关开关）提示
  // 走正常密码登录。兑换失败不该把 pair 参数留在地址栏，清一下避免刷新重试。
  const pair = typeof route.query.pair === 'string' ? route.query.pair : ''
  if (pair) {
    try {
      const res = await redeemPairToken(pair)
      authStore.token = res.token
      setAuthToken(res.token)
      message.success(t('auth.loginSuccess'))
      router.replace(postLoginTarget())
      return
    } catch {
      localError.value = t('auth.pairInvalid')
      router.replace({ query: { ...route.query, pair: undefined } })
    }
  }
  await authStore.checkStatus()
  if (authStore.isAuthenticated) {
    router.replace(postLoginTarget())
  }
})

async function handleSubmit(): Promise<void> {
  localError.value = ''
  authStore.clearError()

  if (!password.value || password.value.length < 8) {
    localError.value = t('auth.passwordMinLength')
    return
  }

  const success = authStore.configured
    ? await authStore.login(password.value, remember.value)
    : await authStore.setup(password.value)

  if (success) {
    password.value = ''
    message.success(t('auth.loginSuccess'))
    router.replace(postLoginTarget())
  }
}
</script>

<style scoped>
.auth-container {
  display: flex;
  justify-content: center;
  align-items: center;
  min-height: 100vh;
  background: linear-gradient(135deg, #667eea 0%, #764ba2 100%);
  position: relative;
}

.auth-header {
  position: absolute;
  top: 16px;
  right: 16px;
  z-index: 10;
}

.auth-card {
  width: 400px;
  max-width: 90vw;
}

.remember-item {
  margin-bottom: 12px;
}
</style>