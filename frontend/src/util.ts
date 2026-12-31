export const GIB = 1024 ** 3
export const MBPS = 125000 // 限速在界面上用 Mbps，接口里是字节/秒

export function fmtBytes(n: number): string {
  if (!n) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']
  const i = Math.min(Math.floor(Math.log(n) / Math.log(1024)), units.length - 1)
  const v = n / 1024 ** i
  return `${v >= 100 || i === 0 ? v.toFixed(0) : v.toFixed(2)} ${units[i]}`
}

// 原版界面统一用 GiB、两位小数
export const fmtGiB = (n: number) => `${(n / GIB).toFixed(2)} GiB`
export const fmtTraffic = (used: number, limit: number) => `${fmtGiB(used)} / ${limit ? fmtGiB(limit) : '不限'}`
export const fmtSpeed = (bytesPerSec: number) => `${+(bytesPerSec / MBPS).toFixed(2)} Mbps`
export const fmtRate = (bytesPerSec: number, unit = 'Mbps') => (bytesPerSec / MBPS).toFixed(2) + unit

export function fmtTime(t: string | null | undefined): string {
  if (!t) return '长期有效'
  const d = new Date(t)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}/${d.getMonth() + 1}/${d.getDate()} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}

export function fmtDuration(sec: number): string {
  if (!sec) return '-'
  const d = Math.floor(sec / 86400)
  if (d) return `${d} 天`
  const h = Math.floor(sec / 3600)
  return h ? `${h} 小时` : `${Math.floor(sec / 60)} 分钟`
}

export const errMsg = (e: unknown) => (e instanceof Error ? e.message : String(e))

// "1, 2,3" -> [1,2,3]
export const parseIds = (s: string | undefined) =>
  (s || '')
    .split(/[,，\s]+/)
    .map((x) => parseInt(x, 10))
    .filter((n) => n > 0)

// copyText 复制文本到剪贴板。浏览器只在 HTTPS 或 localhost 页面上提供 navigator.clipboard，
// 用 http://IP 访问面板时它不存在，所以要退回到老办法（选中一个临时文本框再执行复制命令）。
export async function copyText(text: string): Promise<void> {
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text)
      return
    } catch {
      /* 继续尝试老办法 */
    }
  }
  const ta = document.createElement('textarea')
  ta.value = text
  ta.style.position = 'fixed'
  ta.style.opacity = '0'
  document.body.appendChild(ta)
  ta.focus()
  ta.select()
  let ok = false
  try {
    ok = document.execCommand('copy')
  } finally {
    document.body.removeChild(ta)
  }
  if (!ok) throw new Error('浏览器不允许复制')
}

export function remoteHTTPPanel(origin = window.location.origin) {
  const { protocol, hostname } = new URL(origin)
  return protocol === 'http:' && !/^(localhost|127\.[\d.]+|\[::1\])$/i.test(hostname)
}

// YAML 接受 JSON 双引号字符串，避免把全数字密钥或含特殊字符的值当成其他类型。
export function nodeYAML(group: { type: string; token: string }, origin = window.location.origin) {
  return [
    `base-url: ${JSON.stringify(origin)}`,
    `token: ${JSON.stringify(group.token)}`,
    `is-outbound: ${group.type === 'out'}`,
    'enable-restart: true',
    'enable-upgrade: true',
    'enable-terminal: true',
    'enable-uninstall: true',
  ].join('\n') + '\n'
}

export function groupJSON(raw: string) {
  try { return JSON.stringify(JSON.parse(raw || '{}'), null, 2) }
  catch { return raw }
}
