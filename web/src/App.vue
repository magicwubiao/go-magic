<template>
  <n-config-provider :theme="naiveTheme" :locale="naiveLocale" :date-locale="naiveDateLocale">
  <n-notification-provider>
    <n-message-provider>
      <n-dialog-provider>
      <!-- Login page: no header -->
      <template v-if="isLoginPage">
        <router-view />
      </template>
      <!-- Main layout: no top header -->
      <n-layout v-else style="height: 100vh;" position="absolute">
        <!-- Main Content Area -->
        <n-layout
          has-sider
          position="absolute"
          style="top: 0; bottom: 0; left: 0; right: 0;"
        >
          <!-- Sidebar -->
          <n-layout-sider
            bordered
            collapse-mode="width"
            :collapsed-width="64"
            :width="siderWidth"
            show-trigger
            v-model:collapsed="siderCollapsed"
          >
            <div class="sider-flex">
              <n-menu
                class="sider-menu"
                :collapsed-width="64"
                :collapsed-icon-size="22"
                :options="menuOptions"
                :value="activeKey"
                @update:value="handleMenuClick"
              />
              <!-- 底部"设置"+"手机扫码访问"：一行放下，设置在左、扫码图标在右（参照
                   WorkBuddy 底栏右角的图标形态），不整行占位；侧边栏收起时两图标上下排 -->
              <div class="sider-footer">
                <div class="footer-actions" :class="{ collapsed: siderCollapsed }">
                  <!-- 统一改为点击弹出（hover 误触频繁，点击意图更明确） -->
                  <n-dropdown
                    placement="top-start"
                    :options="headerOptions"
                    trigger="click"
                    @select="handleHeaderSelect"
                  >
                    <div class="settings-trigger" :class="{ collapsed: siderCollapsed }">
                      <n-icon size="20"><settings-outline /></n-icon>
                      <span v-if="!siderCollapsed" class="settings-label">{{ t('nav.settings') }}</span>
                    </div>
                  </n-dropdown>
                  <n-popover trigger="click" placement="top-end" :show-arrow="false">
                    <template #trigger>
                      <div class="footer-icon" :title="t('nav.mobileAccess')">
                        <n-icon size="18"><phone-portrait-outline /></n-icon>
                      </div>
                    </template>
                    <MobileAccessCard />
                  </n-popover>
                </div>
              </div>
            </div>
          </n-layout-sider>

          <!-- Content -->
          <n-layout>
            <n-layout-content :class="{'full-content': isChatPage}" style="padding: 24px; overflow: auto;">
              <!-- 路由出口按元信息分流：
                   - meta.keepAlive 的页面（/chat、/bots、/peers 这三个聊天形态页）走 keep-alive
                     缓存，切到别的页面再回来时保留组件状态（输入框草稿、消息区滚动位置、
                     侧栏展开态），不再重新挂载 → 重新请求 → 重铺骨架；
                   - 其余页面保持原语义（切走即销毁），不占额外内存。
                   用 route.meta 而不是 keep-alive 的 include：include 要靠组件名匹配，
                   而"哪些页面缓存"这件事应当只有一个事实来源 —— 路由表里的 meta；
                   include 还得多维护一份名字清单，改路由时容易漏。

                   ⚠️ 两个分支上的 :key="route.path" 不能省。
                   Vue 编译器会给 v-if 分支自动补一个 `key: 0`，而 RouterView 传给插槽的
                   `Component` 其实是它自己 `h()` 出来的 **vnode**（见 vue-router 的
                   RouterView.render：`const component = h(ViewComponent, ...)`），
                   `<component :is="vnode">` 走的是 createVNode 的"克隆已有 vnode"分支
                   （源码注释 #2078），编译器补的 key 会一起并进去。
                   于是 KeepAlive 的缓存键变成 `vnode.key == null ? comp : vnode.key`
                   = 0 —— **两个被缓存的页面撞同一个缓存键**：切到 /bots 时 KeepAlive 从
                   缓存里取出的是 /chat 的 vnode，把 BotsView 的 vnode 接到 ChatView 的
                   component 实例上（`vnode.component = cachedVNode.component`），
                   随后 activate 时拿错实例去 patch，报
                     `TypeError: ctx.deactivate is not a function`
                   （那是 KeepAlive 实例 ctx 上才有的方法），整棵 router-view 就此错乱：
                   新页面不渲染、旧页面内容残留。实测 /chat→/kanban→/chat 都正常，
                   只有"缓存页 → 另一个缓存页"这一跳会炸，正是这个缘故。 -->
              <!-- 渲染异常兜底：没有这一层时，任一页面脚本/渲染报错会让整块路由内容白屏。
                   用 v-if 直接替换 router-view，错误不再向下冒泡把整页打空。 -->
              <div v-if="renderError" class="app-error-fallback">
                <n-result status="error" :title="t('common.pageError')" :description="renderError">
                  <template #footer>
                    <n-button type="primary" @click="reloadPage">{{ t('common.reloadPage') }}</n-button>
                  </template>
                </n-result>
              </div>
              <router-view v-else v-slot="{ Component, route }">
                <keep-alive>
                  <component :is="Component" :key="route.path" v-if="route.meta.keepAlive" />
                </keep-alive>
                <component :is="Component" :key="route.path" v-if="!route.meta.keepAlive" />
              </router-view>
            </n-layout-content>
          </n-layout>
        </n-layout>
      </n-layout>

      <!-- Logout Confirm Modal -->
      <n-modal
        v-model:show="showLogoutConfirm"
        preset="dialog"
        :title="t('common.logout')"
        :content="t('common.confirmLogout')"
        :positive-text="t('common.confirm')"
        :negative-text="t('common.cancel')"
        @positive-click="handleLogout"
      />
      </n-dialog-provider>
    </n-message-provider>
  </n-notification-provider>
  </n-config-provider>
</template>

<script setup lang="ts">
import { computed, h, ref, onMounted, onUnmounted, onErrorCaptured, watch, watchEffect } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { NButton, NIcon, NConfigProvider, NDialogProvider, NDropdown, NLayout, NLayoutContent, NLayoutSider, NMenu, NMessageProvider, NModal, NNotificationProvider, NPopover, NResult, darkTheme, useOsTheme, zhCN, dateZhCN, enUS, dateEnUS } from 'naive-ui'
import { useI18n } from 'vue-i18n'
import {
  ChatbubbleOutline,
  SettingsOutline,
  CubeOutline,
  HammerOutline,
  StarOutline,
  DocumentTextOutline,
  HardwareChipOutline,
  GridOutline,
  TimeOutline,
  GitNetworkOutline,
  PersonOutline,
  FlagOutline,
  PhonePortraitOutline,
  ShieldCheckmarkOutline,
  FolderOutline,
  PieChartOutline,
  ServerOutline,
  ShareSocialOutline,
  LogOutOutline,
  ExtensionPuzzleOutline,
  FlashOutline,
} from '@vicons/ionicons5'
import { useAuthStore } from '@/stores/auth'
import { useChatStore } from '@/stores/chat'
import MobileAccessCard from '@/components/MobileAccessCard.vue'

const { t, locale } = useI18n()
const route = useRoute()
const router = useRouter()
const authStore = useAuthStore()
const showLogoutConfirm = ref(false)
// 断点三档：mobile(<768) 抽屉式导航 / compact(<1024) 窄窗口 / desktop
// compact 这一档存在的理由：桌面壳的最小窗口宽是 800px（src-tauri 的
// MIN_WINDOW_WIDTH），而聊天页三栏的固定宽度之和为
// 导航 220 + 会话 240 + 对话最小 360 + 右栏收起 48 = 868，
// 超过 800 就会整页横向溢出 —— 右栏被推到视口外、底部状态栏被挤出可视区。
// 因此在 1024 以下把导航收窄到 180，聊天页再把自己的两列一起收窄（见 ChatView
// 的 @media），三栏总和才能落回窗口内。
const MOBILE_BREAKPOINT = 768
const COMPACT_BREAKPOINT = 1024
const isMobile = ref(window.innerWidth <= MOBILE_BREAKPOINT)
const isCompact = ref(!isMobile.value && window.innerWidth <= COMPACT_BREAKPOINT)
const siderCollapsed = ref(isMobile.value)
const siderWidth = computed(() => (isCompact.value ? 180 : 220))

function handleAppResize() {
  const nowMobile = window.innerWidth <= MOBILE_BREAKPOINT
  const nowCompact = !nowMobile && window.innerWidth <= COMPACT_BREAKPOINT
  // 只在跨档位时调整折叠态，避免打断用户在同一档内的手动展开/折叠。
  // 从桌面端缩到移动端时把导航收进抽屉；回到桌面端则展开。
  if (nowMobile && !isMobile.value) {
    siderCollapsed.value = true
  } else if (!nowMobile && isMobile.value) {
    siderCollapsed.value = false
  }
  isMobile.value = nowMobile
  isCompact.value = nowCompact
}

onMounted(() => {
  window.addEventListener('resize', handleAppResize)
})

onUnmounted(() => {
  window.removeEventListener('resize', handleAppResize)
})

// naive-ui 组件库语言跟随 i18n，确保 popconfirm/date-picker 等内置按钮翻译正确
const naiveLocale = computed(() => locale.value === 'zh' ? zhCN : enUS)
const naiveDateLocale = computed(() => locale.value === 'zh' ? dateZhCN : dateEnUS)

// 深色模式跟随系统。各组件自定义样式里已按 prefers-color-scheme: dark 写了深色覆盖，
// 但此前 n-config-provider 没绑 darkTheme，导致 naive 组件永远是浅色 —— 深色系统下
// 一半深一半浅。这里把组件库主题接上，两边才是一套配色。
const osTheme = useOsTheme()
const naiveTheme = computed(() => (osTheme.value === 'dark' ? darkTheme : null))

// 页面级渲染异常兜底：子组件渲染/生命周期抛错时，在这里接住并展示可恢复的错误页，
// 避免整块路由区域白屏（Vue 默认只打 console，界面完全空白且无恢复入口）。
const renderError = ref<string | null>(null)
onErrorCaptured((err) => {
  console.error('Unhandled error in view:', err)
  renderError.value = err instanceof Error ? err.message : String(err)
  return false
})

// 切换路由时清掉错误态：一个页面的异常不该把整站永久卡在兜底页
watch(() => route.fullPath, () => {
  if (renderError.value) renderError.value = null
})

function reloadPage(): void {
  window.location.reload()
}


const isLoginPage = computed(() => route.path === '/login')
// 聊天形态页要整屏铺满（内容区 padding 归零，computed 见 .full-content）。
// /peers 与 /bots 同为「左栏 + 会话」两栏布局，漏登记会让页面被 24px 内边距挤出一圈留白，
// 且自身 100vh 高度在多出的内边距之外再溢出 48px —— 既不满屏又带滚动条。
const isChatPage = computed(
  () => route.path === '/chat' || route.path === '/rooms' || route.path === '/bots' || route.path === '/peers',
)
const activeKey = computed(() => route.path)

onUnmounted(() => {
  useChatStore().cleanup()
})

function handleMenuClick(key: string) {
  router.push(key)
  // 移动端切换导航后自动收起侧边栏，避免遮挡内容
  if (isMobile.value) {
    siderCollapsed.value = true
  }
}

async function handleLogout() {
  useChatStore().cleanup()
  await authStore.logout()
  router.push('/login')
}

function handleHeaderSelect(key: string) {
  // 以 "/" 开头的是路由跳转(管理下拉的审批/日志/用量)。
  if (key.startsWith('/')) {
    router.push(key)
    // 移动端切换导航后自动收起侧边栏
    if (isMobile.value) {
      siderCollapsed.value = true
    }
    return
  }
  switch (key) {
    case 'system':
      router.push('/system')
      if (isMobile.value) siderCollapsed.value = true
      break
    case 'config':
      router.push('/config')
      if (isMobile.value) siderCollapsed.value = true
      break
    case 'logout':
      showLogoutConfirm.value = true
      break
  }
}

const menuOptions = computed(() => [
  // 日常使用段：对话 → 看板 → 目标 → 定时任务。
  // 定时任务紧跟在目标下面：目标是"要去哪"，定时任务是"按什么节拍跑"，两者连着看。
  { label: t('nav.chat'), key: '/chat', icon: renderIcon(ChatbubbleOutline) },
  { label: t('nav.kanban'), key: '/kanban', icon: renderIcon(GridOutline) },
  { label: t('goals.title'), key: '/goals', icon: renderIcon(FlagOutline) },
  { label: t('nav.cronJobs'), key: '/cron', icon: renderIcon(TimeOutline) },
  { type: 'divider' as const },
  // 能力扩展段：工具 / 技能 / 插件收进同一段；插件页承载官方技能包
  // （"技能+连接器、一键安装即用"），是 CLI 能力的首选入口。
  // 自定义连接器（/mcp）已移到左下角"设置"下拉：它是低频的接入配置，
  // 与插件页的连接器目录功能重叠，不该在主导航里重复出现。
  { label: t('nav.tools'), key: '/tools', icon: renderIcon(HammerOutline) },
  { label: t('nav.skills'), key: '/skills', icon: renderIcon(StarOutline) },
  { label: t('nav.plugins'), key: '/plugins', icon: renderIcon(ExtensionPuzzleOutline) },
  { type: 'divider' as const },
  // Bot Mode 组：本机机器人 + 跨机 peer，独立成组与其余导航区分
  { label: t('bots.title'), key: '/bots', icon: renderIcon(HardwareChipOutline) },
  { label: t('peers.title'), key: '/peers', icon: renderIcon(ShareSocialOutline) },
  { type: 'divider' as const },
  // 资源与环境段放在最下面：供应商（模型）、网关、文件、人设 —— 都是"跑一次
  // 任务需要配齐的东西"（用哪个模型 / 从哪进来 / 数据放哪 / 以谁的身份），配置
  // 频次低，沉到菜单底部不占视线。
  //
  // 媒体能力（生图/生视频/语音的厂商与密钥）已移到左下角"设置"下拉：与自定义
  // 连接器同类，属于低频的接入口配置，不需要常驻主导航。
  { label: t('models.title'), key: '/models-providers', icon: renderIcon(CubeOutline) },
  { label: t('nav.gateway'), key: '/gateway', icon: renderIcon(GitNetworkOutline) },
  { label: t('nav.files'), key: '/files', icon: renderIcon(FolderOutline) },
  { label: t('nav.profiles'), key: '/profiles', icon: renderIcon(PersonOutline) },
])

// 左下角"设置"上拉菜单，按性质分两组：
//   ① 运行观测（日志 / 用量 / 系统）：回答"程序现在在干什么、占了多少资源"，
//      排查问题时连着看，所以放在一起且靠上；
//   ② 配置类（审批 / 自定义连接器 / 配置）：都是"改行为、填凭据"的
//      一次性动作，配完长期不动，沉到第二组。
const headerOptions = computed(() => [
  { label: t('nav.logs'), key: '/logs', icon: renderIcon(DocumentTextOutline) },
  { label: t('nav.usage'), key: '/usage', icon: renderIcon(PieChartOutline) },
  { label: t('nav.system'), key: 'system', icon: renderIcon(HardwareChipOutline) },
  { type: 'divider' as const },
  { label: t('nav.approval'), key: '/approval', icon: renderIcon(ShieldCheckmarkOutline) },
  // 自定义连接器（MCP / CLI）从主导航移到这里：属于"接外部软件"的配置动作，
  // 低频且与配置/审批同类，不再占主菜单位置。
  { label: t('nav.mcp'), key: '/mcp', icon: renderIcon(ServerOutline) },
  // ACP 外部智能体：和连接器一样是"接外部能力"的配置，放在相邻位置。
  { label: t('nav.acp'), key: '/acp', icon: renderIcon(FlashOutline) },
  // 媒体能力（生图/生视频/语音）已并入配置页的「媒体」分区，不再单独设入口。
  { label: t('nav.config'), key: 'config', icon: renderIcon(SettingsOutline) },
  { type: 'divider' as const },
  { label: t('common.logout'), key: 'logout', icon: renderIcon(LogOutOutline) },
])

function renderIcon(icon: any) {
  return () => h(NIcon, null, { default: () => h(icon) })
}

// 文档标题与 html lang 跟随语言和当前路由（此前写死 en / Go Magic，
// 多标签页无法区分、读屏软件也会按英语规则念中文）。
// 必须放在 menuOptions / headerOptions 声明之后：watchEffect 会立即执行一次，
// 前置会触发 TDZ 引用错误。
watchEffect(() => {
  document.documentElement.lang = locale.value === 'zh' ? 'zh-CN' : 'en'
  const options = [...menuOptions.value, ...headerOptions.value] as Array<Record<string, unknown>>
  const hit = options.find((o) => o && o.key === route.path)
  const label = typeof hit?.label === 'string' ? hit.label : ''
  document.title = label ? `${label} · Go Magic` : 'Go Magic'
})
</script>

<style>
* {
  margin: 0;
  padding: 0;
  box-sizing: border-box;
}

body {
  font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, Oxygen, Ubuntu, sans-serif;
}

::-webkit-scrollbar {
  width: 6px;
  height: 6px;
}

/* 滚动条默认隐藏,悬停/滚动所在容器时才显示 */
::-webkit-scrollbar-thumb {
  background: transparent;
  border-radius: 3px;
  transition: background 0.3s ease;
}

/* Chrome/Edge/Safari: 悬停在可滚动容器上时 thumb 淡入 */
*:hover::-webkit-scrollbar-thumb {
  background: #c0c4cc;
}
*::-webkit-scrollbar-thumb:hover,
*:hover::-webkit-scrollbar-thumb:hover {
  background: #9ea3ab;
}

/* Firefox: 默认隐藏,hover 时显示 */
* {
  scrollbar-width: thin;
  scrollbar-color: transparent transparent;
}
*:hover {
  scrollbar-color: #c0c4cc transparent;
}

.full-content {
  padding: 0 !important;
}

/* 键盘焦点可见（自定义组件里多处 outline:none，键盘 Tab 时需有替代焦点环） */
:focus-visible {
  outline: 2px solid #2080f0;
  outline-offset: 2px;
}

.app-error-fallback {
  display: flex;
  align-items: center;
  justify-content: center;
  min-height: 60vh;
  padding: 24px 12px;
}

/* 侧边栏 flex 布局:菜单占满,设置下拉固定在底部 */
.sider-flex {
  display: flex;
  flex-direction: column;
  height: 100%;
}
.sider-menu {
  flex: 1;
  overflow-y: auto;
  overflow-x: hidden;
}
.sider-footer {
  border-top: 1px solid #e0e0e0;
  flex-shrink: 0;
}
/* 底部一行：左侧"设置"占满，右侧扫码入口只占一个图标（参照 WorkBuddy 底栏） */
.footer-actions {
  display: flex;
  align-items: center;
}
/* 侧边栏收起（64px）时放不下两个横排图标，改为上下排列、各自居中 */
.footer-actions.collapsed {
  flex-direction: column;
}
.footer-actions .settings-trigger {
  flex: 1;
  min-width: 0;
}
.footer-actions.collapsed .settings-trigger {
  flex: none;
  width: 100%;
}
.footer-icon {
  width: 48px;
  height: 48px;
  display: flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
  color: #333;
  flex-shrink: 0;
  transition: background 0.2s;
}
.footer-icon:hover {
  background: #f5f5f5;
}
.footer-actions.collapsed .footer-icon {
  width: 100%;
}
.settings-trigger {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 0 20px;
  height: 48px;
  cursor: pointer;
  color: #333;
  font-size: 14px;
  transition: background 0.2s;
}
.settings-trigger:hover {
  background: #f5f5f5;
}
.settings-trigger.collapsed {
  justify-content: center;
  padding: 0;
}
.settings-label {
  white-space: nowrap;
}

/* 弹窗全局响应式规范:宽度自适应 + 内容滚动 */
.modal-responsive {
  max-width: 96vw;
}

.modal-scroll {
  max-height: 85vh;
  overflow-y: auto;
  overscroll-behavior: contain;
}

/* Responsive: Mobile devices */
@media (max-width: 768px) {
  /* 页面网格在小屏统一堆叠为单列(统计卡/技能卡等) */
  .n-grid {
    grid-template-columns: repeat(1, minmax(0, 1fr)) !important;
  }

  /* 页面标题区换行、缩小留白 */
  h2 {
    font-size: 18px;
  }

  /* 卡片内边距收敛,腾出内容空间 */
  .n-card > .n-card-header {
    padding-top: 12px;
    padding-bottom: 8px;
  }
  .n-card > .n-card__content {
    padding: 10px 14px;
  }

  /* 表格在小屏用更小字号,容器允许横向滚动 */
  .n-data-table {
    font-size: 13px;
  }
  .n-data-table-wrapper {
    overflow-x: auto;
  }

  /* 触控目标不低于 36px 高 */
  .n-button--small-type {
    height: 34px;
    padding: 0 10px;
  }

  /* 标签页可横向滚动 */
  .n-tabs .n-tabs-nav {
    overflow-x: auto;
  }

  /* 底部安全区(刘海屏/手势条) */
  .n-layout-scroll-container {
    padding-bottom: env(safe-area-inset-bottom);
  }

  .n-layout-sider {
    position: fixed !important;
    z-index: 200;
    height: 100vh;
    left: -220px;
    transition: left 0.3s ease;
  }
  
  .n-layout-sider.n-layout-sider--collapsed {
    left: -220px;
  }
  
  .n-layout-sider:not(.n-layout-sider--collapsed) {
    left: 0;
    box-shadow: 2px 0 8px rgba(0,0,0,0.15);
  }
  
  .n-layout-content {
    margin-left: 0 !important;
    /* 24px 的桌面留白在 390px 屏上两侧要吃掉 48px，收敛到 12px；
       full-content（聊天页）的 padding-top:0 由更具体的选择器保持不变 */
    padding: 16px 12px !important;
    /* 悬浮工具条不占布局空间，内容占满全屏，不再让出顶部高度 */
  }

  /* 聊天页 full-content 同样不需要再让出工具条高度 */
  .n-layout-content.full-content {
    padding-top: 0 !important;
  }
  
  /* 移动端：侧边栏自带的展开/关闭触发器（替代原汉堡按钮）。
     实际 DOM 元素类名是 .n-layout-toggle-button（naive-ui 实现），
     而不是 .n-layout-sider__trigger。
     保持 naive-ui 原生的「一半嵌在抽屉边缘」样式。注意不能用 right:0 锚定：
     收起时 naive-ui 会把 sider 宽度动画到 collapsed-width=64，right 边缘跟着
     缩进屏幕外（left:-220px + width 64px），按钮会整颗消失。
     因此用 left:220px（抽屉固定宽）锚定可见右缘，随抽屉一起滑动。
     尺寸对齐 ChatView 右侧 right-sidebar-fab：40px 圆形 + 20px 图标。 */
  .n-layout-sider > .n-layout-toggle-button {
    display: flex !important;
    align-items: center;
    justify-content: center;
    position: absolute !important;
    top: 50% !important;
    left: 220px !important;
    right: auto !important;
    transform: translate(-50%, -50%) !important;
    width: 40px !important;
    height: 40px !important;
    min-width: 40px !important;
    border-radius: 50% !important;
    background: #fff !important;
    border: 1px solid #e0e0e0 !important;
    box-shadow: 0 2px 8px rgba(0, 0, 0, 0.12);
    z-index: 250;
  }
  .n-layout-sider > .n-layout-toggle-button:hover {
    background: #f5f5f5 !important;
  }
  /* 触发器内图标与右侧 FAB 一致（GridOutline :size=20） */
  .n-layout-sider > .n-layout-toggle-button .n-base-icon {
    font-size: 20px !important;
  }
}

/* 深色模式下侧边栏触发器配色跟随系统 */
@media (prefers-color-scheme: dark) {
  .n-layout-sider > .n-layout-toggle-button {
    background: #1f1f1f !important;
    border-color: #333 !important;
    box-shadow: 0 2px 10px rgba(0, 0, 0, 0.5);
  }
  .n-layout-sider > .n-layout-toggle-button:hover {
    background: #2a2a2a !important;
  }
  /* 底部"设置 / 扫码"一行的配色：写死的浅色底/深字在深色 naive 布局上会刺眼 */
  .sider-footer {
    border-top-color: #2e2e38;
  }
  .settings-trigger,
  .footer-icon {
    color: #d6d6de;
  }
  .settings-trigger:hover,
  .footer-icon:hover {
    background: #2a2a33;
  }
}
</style>