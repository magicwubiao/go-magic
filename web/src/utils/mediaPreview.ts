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
 * 判断 Markdown 图片地址是否指向本地文件系统绝对路径；是则返回规范化路径，
 * 否则返回 null（外链 / data: / blob: / 相对路径都交回 marked 默认渲染）。
 */
export function localPathFromMarkdownHref(href?: string | null): string | null {
  if (!href) return null
  const raw = href.trim()
  if (!raw) return null
  if (/^(data:|blob:|https?:|mailto:|javascript:|ftp:)/i.test(raw)) return null
  // 站内接口路径不是本地文件（如 /api/uploads/...）
  if (raw.startsWith('/api/')) return null
  const isFileUrl = /^file:\/\//i.test(raw)
  const isWinAbs = /^[A-Za-z]:[\\/]/.test(raw)
  const isPosixAbs = raw.startsWith('/') && !raw.startsWith('//')
  if (!isFileUrl && !isWinAbs && !isPosixAbs) return null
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

// ---- Markdown 本地图片：渲染后补 src ----

/**
 * 给容器里所有 `img[data-fs-path]`（由 localImageRenderer 生成的本地图片占位）
 * 异步换签并补上 src。已拿到 src 或正在加载的节点跳过，重复调用安全。
 */
export async function hydrateLocalMediaImages(root: HTMLElement | null): Promise<void> {
  if (!root) return
  const imgs = Array.from(root.querySelectorAll<HTMLImageElement>('img[data-fs-path]'))
  await Promise.all(
    imgs.map(async (img) => {
      if (img.getAttribute('src') || img.dataset.fsLoading === '1') return
      const path = img.dataset.fsPath || ''
      if (!path) return
      img.dataset.fsLoading = '1'
      try {
        const url = await resolveMediaUrl(path)
        if (!img.isConnected) return
        img.src = url
        img.dataset.fsHydrated = '1'
        delete img.dataset.fsLoading
      } catch {
        img.classList.add('md-local-image--failed')
        delete img.dataset.fsLoading
      }
    }),
  )
}
