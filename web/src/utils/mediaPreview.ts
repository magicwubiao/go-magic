/**
 * 媒体产物预览的公共逻辑：把工具结果 / Markdown 里的本地媒体文件
 * （image_gen 的图片、video_generate 的视频、tts 的音频等）变成能在
 * 聊天界面里直接内嵌展示的地址。
 *
 * 两个必须解决的问题：
 *  1. 工具返回的是本地绝对路径（如 C:\Users\...\a.png），浏览器不能直接
 *     当 URL 用，也没有权限读本地磁盘；
 *  2. <img>/<video>/<audio> 发不出 Authorization 头，只能走 /api/fs/sign
 *     换 scope=read 的签名票据（getFSReadUrl）。
 *
 * 票据异步换取，这里做一层按路径的缓存 + 并发去重，避免流式重渲染时反复请求。
 */
import { getFSReadUrl } from '@/api/sessions'
import type { ToolCallEvent } from '@/stores/chat'

export type MediaKind = 'image' | 'video' | 'audio'

export interface MediaArtifact {
  /** 规范化后的本地路径（正斜杠） */
  path: string
  kind: MediaKind
  /** 文件名（展示用） */
  name: string
}

// 与 FilePreviewPanel 的扩展名清单保持一致（含 SVG/HEIC 等图片格式；
// 视频不含 mkv，Chrome 无法播放 Matroska 容器）。
const IMAGE_EXTS = new Set(['png', 'jpg', 'jpeg', 'webp', 'gif', 'bmp', 'svg', 'avif', 'heic', 'heif'])
const VIDEO_EXTS = new Set(['mp4', 'webm', 'mov', 'm4v', 'mpg', 'mpeg', 'ogv'])
const AUDIO_EXTS = new Set(['mp3', 'wav', 'm4a', 'flac', 'aac', 'oga', 'ogg', 'opus'])

function extOf(p: string): string {
  const m = /\.([A-Za-z0-9]+)$/.exec(p)
  return m ? m[1].toLowerCase() : ''
}

export function mediaKindOfPath(p: string): MediaKind | null {
  const ext = extOf(p)
  if (IMAGE_EXTS.has(ext)) return 'image'
  if (VIDEO_EXTS.has(ext)) return 'video'
  if (AUDIO_EXTS.has(ext)) return 'audio'
  return null
}

export function baseNameOfPath(p: string): string {
  const clean = (p || '').replace(/[\\/]+$/, '')
  const seg = clean.split(/[\\/]/).pop() || ''
  return seg || clean
}

/**
 * 规范化本地路径：
 *  - 非 file:// 的协议地址（http/https/data/...）原样返回，调用方用 isLocalAbsolutePath 过滤；
 *  - file:// 转成普通路径；
 *  - 反斜杠转正斜杠；marked 会把 `C:\a\b.png` 里的反斜杠转义成连续斜杠
 *    （`C:////a////b.png`），统一折叠成单斜杠。
 */
export function normalizeLocalPath(raw: string): string {
  let s = (raw || '').trim()
  if (!s) return ''
  // 先认盘符：C:////Users 也长得像 scheme://，不能被当成协议地址放过
  const isWinDrive = /^[A-Za-z]:[\\/]/.test(s)
  if (!isWinDrive) {
    if (/^file:\/\//i.test(s)) {
      try {
        s = decodeURIComponent(new URL(s).pathname)
      } catch {
        /* 保留原样 */
      }
      if (/^\/[A-Za-z]:/.test(s)) s = s.slice(1)
    } else if (/^[a-z][a-z0-9+.-]*:\/\//i.test(s)) {
      return s
    }
  }
  return s.replace(/\\/g, '/').replace(/\/{2,}/g, '/')
}

/** 是否是本地绝对路径（Windows 盘符或 POSIX 绝对路径）。 */
export function isLocalAbsolutePath(p: string): boolean {
  return /^[A-Za-z]:\//.test(p) || (p.startsWith('/') && !p.startsWith('//'))
}

/**
 * 把相对路径按 baseDir 拼成绝对路径（正斜杠，处理 `.` 与 `..`）。
 * baseDir 与 rel 都先经 normalizeLocalPath 规范化；Windows 盘符保留在前。
 */
export function joinLocalPath(baseDir: string, rel: string): string {
  const nb = normalizeLocalPath(baseDir)
  const relClean = normalizeLocalPath(rel)
  if (!nb) return relClean
  let root = ''
  let baseRest = ''
  const driveMatch = /^([A-Za-z]:)(\/.*)?$/.exec(nb)
  if (driveMatch) {
    root = driveMatch[1]
    baseRest = driveMatch[2] || '/'
  } else if (nb.startsWith('/')) {
    baseRest = nb
  } else {
    return relClean.startsWith('/') ? relClean : `${nb.replace(/\/+$/, '')}/${relClean}`.replace(/\/{2,}/g, '/')
  }
  const parts = baseRest.split('/').filter(Boolean)
  for (const seg of relClean.split('/')) {
    if (!seg || seg === '.') continue
    if (seg === '..') {
      if (parts.length) parts.pop()
      continue
    }
    parts.push(seg)
  }
  return `${root}/${parts.join('/')}`
}

/**
 * 判断相对链接是否像文件（而不是锚点 / 域名 / 接口地址）：
 * 仅用于 Markdown 链接渲染器，避免把 [文档](docs/a.md) 之外的
 * [官网](example.com) 之类误当成工作区文件。
 */
export function looksLikeFilePath(href?: string | null): boolean {
  if (!href) return false
  const raw = href.trim()
  if (!raw || raw.startsWith('#') || raw.startsWith('//') || raw.startsWith('/api/')) return false
  let p = raw.split(/[?#]/)[0]
  try {
    p = decodeURIComponent(p)
  } catch {
    /* 保留原样 */
  }
  p = p.replace(/\\/g, '/')
  const seg = p.split('/').filter(Boolean).pop() || ''
  const m = /\.([A-Za-z0-9]{1,8})$/.exec(seg)
  if (!m) return false
  const ext = m[1].toLowerCase()
  if (
    !p.includes('/') &&
    ['com', 'org', 'net', 'cn', 'io', 'dev', 'app', 'me', 'cc', 'co', 'edu', 'gov', 'tv', 'xyz', 'top', 'site', 'online', 'info', 'ai'].includes(ext)
  ) {
    return false
  }
  return true
}

/**
 * 把 Markdown / HTML 里的地址解析成本地文件绝对路径；解析失败返回 null。
 *
 *  - 绝对路径（`C:\...`、`C:/...`、`/home/...`）与 `file://` → 规范化；
 *  - 相对路径（`images/a.png`、`./a.png`、`../a.png`）→ 相对 baseDir 拼接，
 *    没有 baseDir 时交回调用方按普通链接处理；
 *  - 外链 / data: / blob: / 锚点 / 站内接口地址 → null。
 */
export function localPathFromMarkdownHref(href?: string | null, baseDir = ''): string | null {
  if (!href) return null
  const raw = href.trim()
  if (!raw) return null
  if (/^(data:|blob:|https?:|mailto:|javascript:|ftp:|tel:)/i.test(raw)) return null
  if (raw.startsWith('#') || raw.startsWith('//')) return null
  // 站内接口路径不是本地文件（如 /api/uploads/...）
  if (raw.startsWith('/api/')) return null
  const isFileUrl = /^file:\/\//i.test(raw)
  const isWinAbs = /^[A-Za-z]:[\\/]/.test(raw)
  const isPosixAbs = raw.startsWith('/') && !raw.startsWith('//')
  if (isFileUrl || isWinAbs || isPosixAbs) {
    let p = normalizeLocalPath(raw)
    // URL 编码（空格 %20、中文）还原成真实路径
    if (/%[0-9A-Fa-f]{2}/.test(p)) {
      try {
        p = decodeURIComponent(p)
      } catch {
        /* 非法转义保留原样 */
      }
    }
    p = normalizeLocalPath(p)
    return p && isLocalAbsolutePath(p) ? p : null
  }
  // 其他协议（git:、chrome: 等）不是本地文件
  if (/^[a-z][a-z0-9+.-]*:/i.test(raw)) return null
  // 相对路径：必须知道基准目录（会话工作目录 / Markdown 文件所在目录）
  const base = normalizeLocalPath(baseDir)
  if (!base || !isLocalAbsolutePath(base)) return null
  let rel = raw.split(/[?#]/)[0].replace(/\\/g, '/')
  if (/%[0-9A-Fa-f]{2}/.test(rel)) {
    try {
      rel = decodeURIComponent(rel)
    } catch {
      /* 非法转义保留原样 */
    }
  }
  if (!rel) return null
  const joined = joinLocalPath(base, rel)
  return joined && isLocalAbsolutePath(joined) ? joined : null
}

// ---- 票据缓存 ----

// read 票据有效期 1 小时，缓存 45 分钟，过期后自动重签。
const TICKET_TTL_MS = 45 * 60 * 1000
const ticketCache = new Map<string, { url: string; expiresAt: number }>()
const ticketInflight = new Map<string, Promise<string>>()

/** 把本地媒体路径换成可直接放进 <img>/<video>/<audio> src 的签名地址。 */
export async function resolveMediaUrl(path: string): Promise<string> {
  const key = normalizeLocalPath(path)
  if (!key) throw new Error('empty media path')
  if (/^(https?:|data:|blob:)/i.test(key)) return key
  const hit = ticketCache.get(key)
  if (hit && hit.expiresAt > Date.now()) return hit.url
  const pending = ticketInflight.get(key)
  if (pending) return pending
  const req = getFSReadUrl(key)
    .then((url) => {
      ticketCache.set(key, { url, expiresAt: Date.now() + TICKET_TTL_MS })
      return url
    })
    .finally(() => ticketInflight.delete(key))
  ticketInflight.set(key, req)
  return req
}

// ---- 从工具结果中提取媒体产物 ----

function parseJsonObject(raw: string): Record<string, unknown> | null {
  try {
    const v = JSON.parse(raw)
    return v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, unknown>) : null
  } catch {
    return null
  }
}

const AUDIO_SOURCE_TOOLS = new Set(['asr', 'audio_play'])

/**
 * 从一次工具调用的返回内容里解析可预览的媒体文件。
 *
 * 工具结果（tool.content）是工具返回 map 的 JSON 字符串：
 *  - image_gen / image_edit → `images: string[]`
 *  - video_generate → `video_path`
 *  - tts / audio_download → `output_path`
 *  - asr / audio_play → `audio_source`（可能是 URL，只收本地路径）
 *
 * 部分推送通道会截断 content，JSON 解析失败时退化为扫描字符串字面量里的
 * 本地媒体路径（带媒体扩展名才收，避免误伤 prompt 等普通文本）。
 */
export function extractToolMedia(tool: Pick<ToolCallEvent, 'name' | 'content'>): MediaArtifact[] {
  const raw = (tool.content || '').trim()
  if (!raw) return []
  const toolName = (tool.name || '').toLowerCase()
  const out: MediaArtifact[] = []
  const seen = new Set<string>()

  const add = (value: unknown, hint?: MediaKind) => {
    if (typeof value !== 'string') return
    const p = normalizeLocalPath(value)
    if (!p || !isLocalAbsolutePath(p)) return
    const kind = hint || mediaKindOfPath(p)
    if (!kind) return
    if (seen.has(p)) return
    seen.add(p)
    out.push({ path: p, kind, name: baseNameOfPath(p) })
  }

  const parsed = parseJsonObject(raw)
  if (parsed) {
    if (Array.isArray(parsed.images)) {
      for (const img of parsed.images) add(img, 'image')
    }
    add(parsed.video_path, 'video')
    // 通用字段：仅当扩展名是媒体时才收（各工具的 output_path 语义不同）
    add(parsed.output_path)
    if (AUDIO_SOURCE_TOOLS.has(toolName)) add(parsed.audio_source, 'audio')
    return out
  }

  const strRe = /"(?:[^"\\]|\\.)*"/g
  let m: RegExpExecArray | null
  while ((m = strRe.exec(raw)) !== null) {
    let s = m[0].slice(1, -1)
    try {
      s = JSON.parse(`"${s}"`) as string
    } catch {
      /* 保留原串 */
    }
    const p = normalizeLocalPath(s)
    if (!isLocalAbsolutePath(p) || !mediaKindOfPath(p)) continue
    add(p)
  }
  return out
}

// ---- Markdown 本地媒体：渲染后补 src ----

/**
 * 给容器里渲染出来的本地媒体节点异步换签并补上地址（重复调用安全）：
 *
 *  1. 渲染器产出的占位节点 `img[data-fs-path]` / `a[data-fs-path]`：
 *     img 换 read 票据补 src，a 统一成 `#`（点击由调用方事件委托打开预览）；
 *  2. 原始 HTML 里的媒体标签 `<video src>` / `<audio src>` / `<source src>` /
 *     `<img src>` / `<video poster>`：本地绝对路径或相对 baseDir 的路径，
 *     统一换票据写回原属性（`<video>` 原本是死地址 0:00，换签后即可播放）；
 *  3. 原始 HTML 里的 `<a href>` 本地文件链接：改成 `data-fs-path` 占位，
 *     点击走事件委托预览，而不是跳到失效的本地地址。
 *
 * 已拿到 src 或正在加载的节点跳过；baseDir 是相对路径的基准目录
 * （聊天场景传会话工作目录，Markdown 文件预览传文件所在目录）。
 */
export async function hydrateLocalMediaImages(root: HTMLElement | null, baseDir = ''): Promise<void> {
  if (!root) return
  const jobs: Array<Promise<void>> = []

  const schedule = (
    el: HTMLElement,
    attr: 'src' | 'poster',
    path: string,
    opts: { isImage?: boolean; media?: boolean } = {},
  ) => {
    if (el.dataset.fsLoading === '1') return
    el.dataset.fsLoading = '1'
    const job = resolveMediaUrl(path)
      .then((url) => {
        if (!el.isConnected) return
        if (el.tagName === 'A') {
          el.setAttribute('data-fs-path', path)
          el.setAttribute('href', '#')
          el.classList.add('md-local-link')
          return
        }
        el.setAttribute('data-fs-path', path)
        el.setAttribute(attr, url)
        if (opts.isImage) el.classList.add('md-local-image')
        el.dataset.fsHydrated = '1'
        // 原始 HTML 的 <video>/<audio>/<source> 在占位期间已经加载失败过，
        // 换上新 src 后主动重载一次，避免停在 0:00 / error 状态
        if (opts.media) {
          const media = el.tagName === 'SOURCE' ? (el.parentElement as HTMLMediaElement | null) : (el as HTMLMediaElement)
          try {
            media?.load?.()
          } catch {
            /* 非媒体父节点时忽略 */
          }
        }
      })
      .catch(() => {
        if (!el.isConnected) return
        if (opts.isImage) el.classList.add('md-local-image--failed')
      })
      .finally(() => {
        delete el.dataset.fsLoading
      })
    jobs.push(job)
  }

  // 1) 渲染器产出的占位节点：data-fs-path 已经是绝对路径
  root.querySelectorAll<HTMLElement>('img[data-fs-path], a[data-fs-path]').forEach((el) => {
    const path = normalizeLocalPath(el.dataset.fsPath || '')
    if (!path || !isLocalAbsolutePath(path)) return
    if (el.tagName === 'A') {
      el.setAttribute('href', '#')
      el.classList.add('md-local-link')
      return
    }
    if (el.getAttribute('src')) return
    schedule(el, 'src', path, { isImage: true })
  })

  // 2) 原始 HTML 里的媒体标签（<video>/<audio>/<source>/<img>/poster）
  //    createLocalHtmlRenderer 会把本地地址提前改成 data-fs-src / data-fs-poster
  //    延迟属性（避免插入 DOM 瞬间加载 file:// 报错）；这里一并处理两种形态。
  root.querySelectorAll<HTMLElement>(
    'img[src], video[src], audio[src], source[src], video[poster], [data-fs-src], [data-fs-poster]',
  ).forEach((el) => {
    if (el.hasAttribute('data-fs-path')) return
    const tag = el.tagName.toLowerCase()
    const deferred: 'src' | 'poster' | null = el.hasAttribute('data-fs-src')
      ? 'src'
      : el.hasAttribute('data-fs-poster')
        ? 'poster'
        : null
    const attr: 'src' | 'poster' = deferred || (el.hasAttribute('src') ? 'src' : 'poster')
    const raw = (deferred ? el.getAttribute(`data-fs-${deferred}`) : el.getAttribute(attr)) || ''
    if (!raw) return
    if (!deferred && (/^(data:|blob:|https?:)/i.test(raw) || raw.startsWith('/api/'))) return
    const path = deferred ? normalizeLocalPath(raw) : localPathFromMarkdownHref(raw, baseDir)
    if (!path || !isLocalAbsolutePath(path)) return
    schedule(el, attr, path, { isImage: tag === 'img', media: tag === 'video' || tag === 'audio' || tag === 'source' })
  })

  // 3) 原始 HTML 里的本地文件链接
  root.querySelectorAll<HTMLAnchorElement>('a[href]').forEach((a) => {
    if (a.hasAttribute('data-fs-path')) return
    const raw = a.getAttribute('href') || ''
    if (!raw) return
    const isAbs = /^[A-Za-z]:[\\/]/.test(raw) || /^file:\/\//i.test(raw) || (raw.startsWith('/') && !raw.startsWith('//'))
    if (!isAbs && !looksLikeFilePath(raw)) return
    const path = localPathFromMarkdownHref(raw, baseDir)
    if (!path) return
    a.setAttribute('data-fs-path', path)
    a.setAttribute('href', '#')
    a.classList.add('md-local-link')
  })

  await Promise.all(jobs)
}
