// marked 的 gfm linkify 有个对中文场景致命的问题：内置 URL 正则用 [^\s<]*
// 匹配、且只在 ASCII 标点处截断尾部，全角标点（（）【】「」，。；：？！等）
// 会被整体吞进 <a> —— 比如模型回复"已打开百度首页（www.baidu.com），页面
// 加载正常"，渲染出来的 href 里塞进了后半句话的 URL 编码，正文里 ）
// 和后面的文字也跟着变成链接色。
//
// 这里提供一个覆盖内置 url tokenizer 的对象，所有 marked 实例统一挂上：
//   marked.use({ tokenizer: cjkSafeUrlTokenizer, ... })
// 自定义正则显式排除全角标点；没匹配上时返回 undefined，marked 会回退到
// 内置实现（mailto: 邮箱链接等仍由原逻辑处理）。

import type { Tokens } from 'marked'
import { localPathFromMarkdownHref, looksLikeFilePath } from './mediaPreview'

// URL 字符集：排除空白、ASCII 引号/反引号/尖括号，以及常见中文标点区间。
// \u3000-\u303F  CJK 符号和标点（、。〈〉《》【】〖〗等）
// \u2010-\u2027  一般标点补充（– — ‘ ’ “ ” … † 等）
// \uFF01-\uFF0F ％＆＇ 等全角标点；\uFF08\uFF09 全角括号；\uFF0C 全角逗号
// \uFF1A-\uFF1F ：；〈＝〉？等；\uFF3B-\uFF40 ［＼］等；\uFF5B-\uFF65 ｛｜｝～等
const URL_STOP = String.raw`\u3000-\u303F\u2010-\u2027\uFF01-\uFF0F\uFF08\uFF09\uFF0C\uFF1A-\uFF1F\uFF3B-\uFF40\uFF5B-\uFF65`
const URL_RE = new RegExp(`^(?:(?:ftp|https?)://|www\\.)[^\`"\\s<>${URL_STOP}]+`, 'i')

export const cjkSafeUrlTokenizer = {
  url(src: string): Tokens.Link | undefined {
    const cap = URL_RE.exec(src)
    if (!cap) return undefined
    let raw = cap[0]
    // 尾部 ASCII 标点截断（对齐内置 linkify 行为）：句号、逗号、引号等
    // 直接剥掉；右括号/方括号只在未配平时才剥（Wikipedia 式带括号路径要保留）
    raw = raw.replace(/[.,;:!?'"*_~]+$/, '')
    for (;;) {
      const open = raw.match(/\(/g)?.length ?? 0
      const close = raw.match(/\)/g)?.length ?? 0
      if (!(raw.endsWith(')') && close > open)) break
      raw = raw.slice(0, -1)
    }
    for (;;) {
      const open = raw.match(/\[/g)?.length ?? 0
      const close = raw.match(/\]/g)?.length ?? 0
      if (!(raw.endsWith(']') && close > open)) break
      raw = raw.slice(0, -1)
    }
    if (!raw) return undefined
    // 裸域名（www. 开头）按 gfm 惯例补 http:// 前缀
    const href = /^https?:\/\//i.test(raw) ? raw : `http://${raw}`
    // 与内置实现一致：链接文本不再走 inlineTokens —— raw 本身是 URL，
    // 再分词会重新命中 url tokenizer 造成无限递归
    return {
      type: 'link',
      raw,
      href,
      text: raw,
      tokens: [{ type: 'text', raw, text: raw }],
    }
  },
}

function escapeAttr(s: string): string {
  return s.replace(/&/g, '&amp;').replace(/"/g, '&quot;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
}

/**
 * marked 的图片渲染器工厂（覆盖默认实现）：
 * 本地绝对路径（模型常写 `![...](C:/Users/.../a.png)`）或相对基准目录
 * （`![...](images/a.png)`，聊天场景基准 = 会话工作目录）的图片直接当 src
 * 浏览器加载不了（无权限、也没走票据），改成输出带 `data-fs-path` 的占位
 * <img>，由组件挂载后调 hydrateLocalMediaImages 异步换 read 票据补 src。
 * 其余地址返回 false，交回 marked 默认实现（保留 cleanUrl 等处理）。
 *
 * 注意：marked 传给渲染器的 text/title 已经做过 HTML 转义，可直接放进属性；
 * 只有 href 是原始值，写进 data-fs-path 前必须做属性转义。
 */
export function createLocalImageRenderer(getBaseDir: () => string) {
  return (href: string, title: string | null, text: string): string | false => {
    const localPath = localPathFromMarkdownHref(href, getBaseDir())
    if (!localPath) return false
    const titleAttr = title ? ` title="${title}"` : ''
    return `<img class="md-local-image" data-fs-path="${escapeAttr(localPath)}" alt="${text || ''}"${titleAttr}>`
  }
}

/** 固定基准目录为空：只处理绝对路径的调用方（思考体 / 定时任务输出等）。 */
export const localImageRenderer = createLocalImageRenderer(() => '')

/**
 * marked 的原始 HTML 渲染器工厂：把原始 HTML 里指向本地文件的媒体地址
 * （`<video src>` / `<audio src>` / `<source src>` / `<img src>` / `poster`）
 * 与文件链接（`<a href>`）在插入 DOM 之前改成延迟属性（`data-fs-src` /
 * `data-fs-poster` / `data-fs-path`），由 hydrateLocalMediaImages 挂载后
 * 换 read 票据再写回。
 *
 * 为什么必须提前改：v-html 插入瞬间浏览器就会按原始 src 发起加载，
 * 本地路径被规范成 file:/// 后被 Chromium 拦截，控制台直接报
 * "Not allowed to load local resource: file:///..."，且节点停在加载失败状态。
 * 渲染器产出的占位 <img>/<a> 走不到这里（它们已经是 data-fs-path），
 * 这里只处理模型直接写在正文里的原始 HTML 标签。
 */
export function createLocalHtmlRenderer(getBaseDir: () => string) {
  return (html: string): string => {
    if (!html) return html
    return html.replace(
      /<(video|audio|source|img|a)\b((?:[^>"']|"[^"]*"|'[^']*')*)>/gi,
      (_tag, name: string, attrs: string) => {
        const tagName = name.toLowerCase()
        const baseDir = getBaseDir()
        const rewritten = attrs.replace(
          /(\s)(src|poster|href)(\s*=\s*)(?:"([^"]*)"|'([^']*)'|([^\s>]+))/gi,
          (whole, lead: string, attr: string, _eq: string, dq?: string, sq?: string, bare?: string) => {
            const value = dq ?? sq ?? bare ?? ''
            const localPath = localPathFromMarkdownHref(value, baseDir)
            if (!localPath) return whole
            if (tagName === 'a') {
              if (attr.toLowerCase() !== 'href') return whole
              // 链接不触发加载，但 file:// href 点击会跳失败；改成占位 + 数据属性
              return `${lead}href="#" data-fs-path="${escapeAttr(localPath)}"`
            }
            const lower = attr.toLowerCase()
            if (lower === 'src') return `${lead}data-fs-src="${escapeAttr(localPath)}"`
            if (lower === 'poster') return `${lead}data-fs-poster="${escapeAttr(localPath)}"`
            return whole
          },
        )
        return `<${name}${rewritten}>`
      },
    )
  }
}

/**
 * marked 的链接渲染器工厂：本地文件的 Markdown 链接（`[clip3.mp4](D:\...)`、
 * `[doc](docs/a.md)`）默认会渲染成浏览器打不开的 href；改成带 data-fs-path
 * 的占位 <a>，点击由组件事件委托打开预览面板。普通外链 / 锚点 / 未给基准
 * 目录的相对链接返回 false，交回 marked 默认实现。
 */
export function createLocalLinkRenderer(getBaseDir: () => string) {
  return (href: string, title: string | null | undefined, text: string): string | false => {
    const raw = (href || '').trim()
    if (!raw) return false
    const baseDir = getBaseDir()
    // 绝对本地路径一定处理；相对路径仅在给了基准目录、且看起来是文件时处理
    const localPath = localPathFromMarkdownHref(raw, baseDir)
    if (!localPath) return false
    if (!looksLikeFilePath(raw)) return false
    const titleAttr = title ? ` title="${title}"` : ''
    return `<a class="md-local-link" data-fs-path="${escapeAttr(localPath)}" href="#"${titleAttr}>${text}</a>`
  }
}
