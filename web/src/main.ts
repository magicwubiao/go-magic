import { createApp } from 'vue'
import { createPinia } from 'pinia'
import { createRouter, createWebHashHistory } from 'vue-router'
import App from './App.vue'
import { i18n } from './locales'
// 连接器页（MCP / CLI 共用）的卡片化样式：两个组件 + teleport 到 body 的抽屉都要用
import './styles/connectors.css'
import { getAuthToken, setAuthToken } from './api/client'
import { getAuthStatus } from './api/auth'

// 全局拖拽守卫。桌面壳（go-magic-desktop）为让 HTML5 拖拽在打包后的 Windows
// WebView2 里工作，禁用了 Tauri 的原生拖放处理器（见其 main.rs 的注释）——
// 否则壳的 IDropTarget 会把 dragover/drop 全部吞掉，看板拖卡片在浏览器正常、
// 打包后失效。禁用后 WebView2 恢复默认拖放行为：文件落到没有 drop 处理器的
// 区域时，默认动作是"整个 webview 导航到该文件"，等于把应用顶掉。这里在
// window 级阻止该默认动作；各页面自己的 .prevent 处理器（看板、技能/插件
// 拖拽安装区）照常触发，不受影响。
window.addEventListener('dragover', (e) => e.preventDefault())
window.addEventListener('drop', (e) => e.preventDefault())

// 页面组件全部按需加载。
//
// 原先这 19 个 view 是静态 import，会被打进同一份首屏 chunk（实测 index chunk
// 约 1.67MB）：用户只想打开 /chat，也要先下载并解析完工具箱、看板、用量这些
// 根本没打开的页面。改成动态 import 后它们各自成 chunk，首屏只拉 ChatView
// 这条链路，其余在路由命中时才取。
const AuthView = () => import('./views/AuthView.vue')
const ChatView = () => import('./views/ChatView.vue')
const ConfigView = () => import('./views/ConfigView.vue')
const ModelsProvidersView = () => import('./views/ModelsProvidersView.vue')
const ToolsView = () => import('./views/ToolsView.vue')
const SkillsView = () => import('./views/SkillsView.vue')
const LogsView = () => import('./views/LogsView.vue')
const SystemView = () => import('./views/SystemView.vue')
const KanbanView = () => import('./views/KanbanView.vue')
const CronView = () => import('./views/CronView.vue')
const GatewayView = () => import('./views/GatewayView.vue')
const BotsView = () => import('./views/BotsView.vue')
const ProfilesView = () => import('./views/ProfilesView.vue')
const GoalsView = () => import('./views/GoalsView.vue')
const ApprovalView = () => import('./views/ApprovalView.vue')
const FilesView = () => import('./views/FilesView.vue')
const UsageView = () => import('./views/UsageView.vue')
const MCPView = () => import('./views/MCPView.vue')
const ACPView = () => import('./views/ACPView.vue')
const AgentPluginsView = () => import('./views/AgentPluginsView.vue')
const PeersView = () => import('./views/PeersView.vue')

const router = createRouter({
  history: createWebHashHistory(),
  routes: [
    { path: '/login', component: AuthView, meta: { public: true } },
    { path: '/', redirect: '/chat' },
    // keepAlive：切到别的页面再回来时保留页面组件状态（输入框草稿、消息区滚动
    // 位置、侧栏展开态），避免重新挂载 → 重新拉数据 → 重铺骨架。出口的分流见 App.vue。
    // /bots 同样是聊天形态（bot 单聊 + 群聊），有草稿、有消息区滚动位置、有
    // 侧栏选中态，语义与 /chat 一致，一并缓存。
    { path: '/chat', component: ChatView, meta: { keepAlive: true } },
    { path: '/kanban', component: KanbanView },
    { path: '/config', component: ConfigView },
    { path: '/models-providers', component: ModelsProvidersView },
    { path: '/tools', component: ToolsView },
    // 媒体能力（生图 / 生视频 / 语音）已并入配置页的「媒体」分区，旧链接重定向
    { path: '/media', redirect: '/config' },
    { path: '/skills', component: SkillsView },
    { path: '/cron', component: CronView },
    { path: '/gateway', component: GatewayView },
    // Bot 群聊已整合进 /bots（左侧 rail 内切换），旧链接重定向
    { path: '/rooms', redirect: '/bots' },
    { path: '/bots', component: BotsView, meta: { keepAlive: true } },
    // Bot Mode 跨机 peer 独立页面（与 /bots 并列，见 App.vue 侧边栏 Bot Mode 分组）。
    // 同样是聊天形态：缓存起来才能保住输入框草稿与选中的 peer（跨机回合常要等几分钟，
    // 切走再回来发现草稿和会话都被重置的体验很差）。
    { path: '/peers', component: PeersView, meta: { keepAlive: true } },
    { path: '/logs', component: LogsView },
    { path: '/system', component: SystemView },
    { path: '/profiles', component: ProfilesView },
    { path: '/goals', component: GoalsView },
    { path: '/approval', component: ApprovalView },
    { path: '/files', component: FilesView },
    { path: '/usage', component: UsageView },
    { path: '/mcp', component: MCPView },
    // ACP 外部智能体（acp.json 的管理面）。入口在左下角"设置"菜单，与连接器并列。
    { path: '/acp', component: ACPView },
    // CLI 连接器已并入连接器页（MCP / CLI 两个页签），旧链接重定向
    { path: '/cli', redirect: '/mcp' },
    { path: '/plugins', component: AgentPluginsView },

  ],
})

// Auth route guard
// 登录回跳目标只接受站内 hash 路径（/ 开头、非 //、非 /login），
// 防止 ?redirect=//evil.com 这类开放跳转。
function safeRedirect(raw: unknown): string {
  if (typeof raw !== 'string') return '/'
  if (!raw.startsWith('/') || raw.startsWith('//') || raw.startsWith('/login')) return '/'
  return raw
}

// 跳登录页时带上当前位置，登录成功后回到原页面而不是一律回首页。
// /login 自身和根路径不记（根路径 redirect 无意义）。
function loginLocation(to: { path: string; fullPath: string }, expired = false) {
  const query: Record<string, string> = {}
  if (to.path !== '/' && to.path !== '/login' && to.fullPath) {
    query.redirect = to.fullPath
  }
  if (expired) query.expired = '1'
  return { path: '/login', query }
}

router.beforeEach(async (to) => {
  try {
    const status = await getAuthStatus()

    // Auth not configured → always go to /login (setup page)
    if (!status.configured) {
      if (to.path !== '/login') {
        return loginLocation(to)
      }
      return true
    }

    // 服务端确认会话有效 → 直接放行，这是最权威的判定。
    //
    // 关键：不能先要求"本地必须有 token"再看服务端。桌面外壳每次启动会重新
    // 拉起后端、端口可能漂移（5000→5001…），而 localStorage 按 origin(含端口)
    // 隔离——漂移后新 origin 下 localStorage 为空，旧的 auth_token 读不到。
    // 登录态此时由后端下发的 Cookie 承载（按 domain 存储、不区分端口、随同源
    // 请求自动携带）；服务端校验 Cookie 后 authenticated=true。若这里仍以
    // "本地无 token"为由踢去登录页，Cookie 就白发了，用户还是每次都要重登。
    if (status.authenticated === true) {
      if (to.path === '/login') {
        // 已登录访问登录页（如从过期回跳链接刷新）→ 回到 redirect 指向的页面
        return safeRedirect(to.query.redirect)
      }
      return true
    }

    // 明确 false：会话过期 / 被吊销 / 换了 magic home。清掉本地残留 token。
    if (status.authenticated === false) {
      const hadToken = !!getAuthToken()
      setAuthToken(null)
      if (to.path !== '/login') {
        return loginLocation(to, hadToken)
      }
      return true
    }

    // 老后端没有 authenticated 字段（新旧混装）：退回"本地有没有 token"的旧行为，
    // 不能把已登录用户永远挡在登录页。
    const token = getAuthToken()
    if (!token) {
      if (to.path !== '/login') {
        return loginLocation(to)
      }
      return true
    }

    if (to.path === '/login') {
      return safeRedirect(to.query.redirect)
    }
    return true
  } catch {
    // Server unreachable, allow through
    return true
  }
})

const app = createApp(App)
app.use(createPinia())
app.use(router)
// naive-ui **不做**全局注册（原来是 `app.use(naive)`）。
//
// 整包注册会把库里每一个组件都拉进依赖图：实测产物里那份 naive-ui chunk 1.34MB，
// 而且被 index.html 的 modulepreload 预加载，属于首屏关键路径 —— 用户打开 /chat
// 也要先下载解析这 1.34MB。
//
// 现在改为各 SFC 自己 import 自己模板用到的组件（就像本项目原本就在做的那样）。
// 只集中注册一份清单是不够的：那份清单本身挂在入口，等于把"用到的组件"全塞回首屏。
// 只有让每个页面各带各的，Rollup 才能把"只有一个页面用"的重组件（date-picker、
// data-table、upload……）放进那个页面的 chunk，首屏只留外壳（n-layout / n-menu /
// n-modal / n-config-provider 这些，App.vue 里局部引入）。
//
// ⚠️ 新增页面用到新的 n-* 组件时，必须在**该文件**里 import，否则运行时是
// "Failed to resolve component"：组件静默不渲染，构建和类型检查全都通过，极难排查。
// 守卫脚本 `npm run check:naive` 会逐文件比对模板标签与局部 import。
app.use(i18n)
app.mount('#app')