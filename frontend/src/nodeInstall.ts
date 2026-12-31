import type { Site } from './api'
import { downloadBootstrap } from './downloadBootstrap.mjs'

export const nodeArchs = ['linux_amd64', 'linux_amd64v3', 'linux_arm64'] as const
export type NodeArch = typeof nodeArchs[number]
export interface InstallOptions {
  route: 'auto' | 'overseas' | 'panel'
  mirrors: string
  overseas: string
  checkPanel: boolean
  allowRestart: boolean
  allowUpgrade: boolean
  allowTerminal: boolean
  allowUninstall: boolean
  installProxy: boolean
  installProxyURL?: string
  communication: 'preserve' | 'prompt' | 'reuse' | 'clear' | 'preset'
  communicationURL?: string
  ttl: string
  update: boolean
  service: string
  arch?: NodeArch
}

export function installDefaults(site: Pick<Site, 'node_mirrors' | 'node_overseas'>): InstallOptions {
  return { route: 'auto', mirrors: site.node_mirrors || '', overseas: site.node_overseas || '',
    checkPanel: false, allowRestart: true, allowUpgrade: true, allowTerminal: true, allowUninstall: true,
    installProxy: false, communication: 'preserve', ttl: '24h', update: false, service: 'nodeclient' }
}

export const nodePermissions = [
  ['allowRestart', '远程重启', 'restart'],
  ['allowUpgrade', '滚动升级', 'upgrade'],
  ['allowTerminal', '在线终端', 'terminal'],
  ['allowUninstall', '远程卸载', 'uninstall'],
] as const

// 安装器只对新服务应用默认值，命令仅补充明确关闭的授权。
function permissionArgs(opt: InstallOptions) {
  return nodePermissions.map(([key, , flag]) => opt[key] === false ? ' -enable-' + flag + '=false' : '').join('')
}

export type Manifest = Record<string, string>
export function parseManifest(text: string): Manifest {
  const sums: Manifest = Object.create(null)
  if (text.length > 65536) throw new Error('下载校验清单过大')
  for (const line of text.split(/\r?\n/)) {
    if (!line.trim()) continue
    const match = /^([a-fA-F0-9]{64}) [ *]([a-zA-Z0-9._-]+)$/.exec(line)
    if (!match || sums[match[2]]) throw new Error('下载校验清单格式错误或文件名重复')
    sums[match[2]] = match[1].toLowerCase()
  }
  return sums
}

export async function fetchManifest(signal?: AbortSignal) {
  const response = await fetch('/download/SHA256SUMS', { cache: 'no-store', redirect: 'error', signal })
  if (!response.ok) throw new Error('未找到节点校验清单，请确认面板已内嵌节点安装包')
  return parseManifest(await response.text())
}

function mirror(value: string) {
  let url: URL
  try { url = new URL(value) } catch { throw new Error('下载线路地址格式错误') }
  if (url.protocol !== 'https:' || url.username || url.password || url.pathname !== '/' ||
    /[@?#,，%\\\s]/.test(value) || !/^https:\/\/[^/]+\/?$/i.test(value) || url.port === '0') {
    throw new Error('镜像须为不含凭据、路径和参数的 HTTPS 站点地址')
  }
  return url.origin
}

const quote = (s: string) => "'" + s.replace(/'/g, "'\\''") + "'"

function decodeSS(value: string) {
  return atob(value.replace(/-/g, '+').replace(/_/g, '/').replace(/=+$/, ''))
}

// Match the formats accepted by nodeclient/panel_proxy.go and advanced_proxy.go.
// Never propagate a URL parser exception, as it can include the supplied secret.
export function validateProxyLink(raw: string, kind: 'install' | 'communication'): string {
  const value = raw.trim()
  const invalid = new Error(kind === 'install'
    ? '请填写有效的安装代理链接（HTTP、HTTPS、SOCKS5 或 SOCKS5H）'
    : '通信代理链接无效，请检查协议、凭据、地址、端口或附加参数')
  try {
    if (!value || value.length > 8192 || /[\s\\\u0000-\u001f\u007f]/.test(value) || /%(?![\da-fA-F]{2})/.test(value)) throw invalid
    const match = /^([a-z0-9]+):\/\/([^?#]+)(?:\?([^#]*))?(?:#.*)?$/.exec(value)
    if (!match) throw invalid
    const [, scheme, body, query] = match
    const simple = ['http', 'https', 'socks5', 'socks5h'].includes(scheme)
    if (!simple && (kind !== 'communication' || !['ss', 'trojan', 'tuic'].includes(scheme))) throw invalid
    if (query && (simple || scheme === 'ss' || query.includes(';'))) throw invalid
    // Legacy SS encodes the entire authority, possibly with '/' in base64.
    const legacySS = scheme === 'ss' && !body.includes('@')
    const authority = legacySS ? decodeSS(body) : body.replace(/\/$/, '')
    const pos = authority.lastIndexOf('@')
    const host = authority.slice(pos + 1)
    if (!host || /[\/\\?#@\s%]/.test(host) || host.endsWith(':')) throw invalid
    const endpoint = new URL('http://' + host)
    if (!endpoint.hostname || endpoint.port === '0') throw invalid
    const user = authority.slice(0, Math.max(pos, 0))
    if (!legacySS && (user.includes('/') || user.includes('@'))) throw invalid
    if (simple) return value
    if (!user) throw invalid
    if (scheme === 'ss') {
      if (!/:\d+$/.test(host)) throw invalid
      const pair = user.includes(':') ? user : decodeSS(decodeURIComponent(user))
      if (!/^(?:aes-(?:128|192|256)-gcm|chacha20-ietf-poly1305|aead_aes_(?:128|192|256)_gcm|aead_chacha20_poly1305):.+$/i.test(pair)) throw invalid
      return value
    }
    if (scheme === 'trojan' ? user.includes(':') : !/^(?:[\da-f]{32}|[\da-f]{8}(?:-[\da-f]{4}){3}-[\da-f]{12}):.+$/i.test(user)) throw invalid
    const seen = new Set<string>()
    new URLSearchParams(query).forEach((v, key) => {
      const k = key.toLowerCase() === 'servername' ? 'sni' : key.toLowerCase()
      if (seen.has(k)) throw invalid
      seen.add(k)
      switch (k) {
        case 'sni': if (!v || /[\s/@]/.test(v)) throw invalid; break
        case 'alpn': if (v.split(',').some(p => !p || p.length > 255)) throw invalid; break
        case 'security': if (v !== 'tls') throw invalid; break
        case 'type': if (v !== (scheme === 'tuic' ? 'quic' : 'tcp')) throw invalid; break
        case 'udp_relay_mode': case 'udp_over_stream': if (scheme !== 'tuic') throw invalid; break
        case 'insecure': case 'allowinsecure': case 'skip_cert_verify': case 'disable_sni': case 'zero_rtt_handshake':
          if (v !== '0' && v !== 'false') throw invalid
          break
        default: throw invalid
      }
    })
    return value
  } catch { throw invalid }
}

// Bash printf is a builtin. Hex escapes preserve URL bytes and avoid shell
// interpolation, but are reversible. Treat the entire command as a credential.
function proxyAssignment(key: 'INSTALL_PROXY' | 'NYA_PROXY', link: string) {
  const bytes = Array.from(new TextEncoder().encode(link), b => '\\x' + b.toString(16).padStart(2, '0'))
  return 'printf -v ' + key + " '%b' " + quote(bytes.join(''))
}

// 直连面板的新装场景用一行命令。有代理或镜像时保留完整的下载与重试流程。
// 先收齐并校验脚本，再将同一份内容交给 Bash。命令替换会移除末尾换行，<<< 补回一个换行。
export function nodeQuickCommand(group: { type: string; token: string }, origin: string, legacy: boolean,
  sums: Manifest, opt: InstallOptions) {
  if (opt.arch || opt.update || opt.installProxy || opt.communication !== 'preserve' ||
    opt.checkPanel || opt.ttl !== '24h' || opt.route === 'overseas' ||
    (opt.route === 'auto' && (opt.mirrors.trim() || opt.overseas.trim()))) return ''
  const digest = sums['join.sh']
  if (!digest) return '' // 兼容旧版面板的安装包
  if (!/^[a-f0-9]{64}$/.test(digest) || !group.token || /[\r\n\0]/.test(group.token + origin)) {
    throw new Error('对接信息无效，请刷新面板后重试')
  }
  const args = (legacy ? '-panel' : '-u') + ' "$p"' + (group.type === 'out' ? ' -o' : '') +
    permissionArgs(opt)
  return `(set +x;[[ -z \${NO_DOWNLOAD:-} ]]||{ echo 请用离线部署;exit 1;};p=${quote(origin)};s=$(curl -q -fgSsL -m20 --proto-redir =https --max-filesize 1048576 "$p/download/join.sh")&&` +
    `[[ $(sha256sum <<<"$s") == ${digest}* ]]||{ echo 下载或校验失败，请重新复制;exit 1;};` +
    `bash <(printf '%s\\n' "$s") ${args} 3<<<${quote(group.token)})`
}

export function nodeInstallCommand(
  group: { type: string; token: string }, origin: string, legacy: boolean, personal: boolean,
  sums: Manifest, opt: InstallOptions,
) {
  const hash = (name: string) => {
    const sum = sums[name]
    if (!sum || !/^[a-f0-9]{64}$/.test(sum)) throw new Error('缺少 ' + name + ' 的校验值，请重新构建面板')
    return sum
  }
  const lines = ['(', 'set +x', 'set -e', 'umask 077', 'unset INSTALL_PROXY NYA_PROXY NODE_SHA256']
  if (opt.update) {
    if (!/^[A-Za-z0-9_][A-Za-z0-9_-]{0,241}$/.test(opt.service)) throw new Error('请填写有效的服务名')
    lines.push('export S=' + quote(opt.service))
  }
  const input = (key: string, prompt: string) => {
    lines.push('IFS= read -rsp ' + quote(prompt) + ' ' + key + ' </dev/tty', 'echo',
      '[ -n "$' + key + '" ] || exit 1')
  }
  const installProxy = !opt.arch && opt.installProxy
  if (!opt.arch) lines.push('[[ -z "${NO_DOWNLOAD:-}" ]] || { echo "已设置 NO_DOWNLOAD，请复制离线部署命令"; exit 1; }')
  if (installProxy) {
    if (opt.installProxyURL?.trim()) lines.push(proxyAssignment('INSTALL_PROXY', validateProxyLink(opt.installProxyURL, 'install')))
    else input('INSTALL_PROXY', '请输入安装代理链接（隐藏输入） ')
    lines.push('[[ "$INSTALL_PROXY" =~ ^(https?|socks5h?)://[^[:space:][:cntrl:]]+$ ]] || { echo "安装代理格式错误"; exit 1; }',
      'bootstrap_curl() { http_proxy="$INSTALL_PROXY" https_proxy="$INSTALL_PROXY" NO_PROXY= no_proxy= curl "$@"; }')
  }
  let file = '"$d/install.sh"'
  lines.push(downloadBootstrap(Boolean(opt.arch)), 'd=$(mktemp -d)', "trap 'rm -rf -- \"$d\"' EXIT")
  if (opt.arch) {
    if (!nodeArchs.includes(opt.arch)) throw new Error('请选择支持的节点架构')
    const archive = 'nodeclient_' + opt.arch + '.tar.gz'
    lines.push('echo ' + quote(hash(archive) + '  ' + archive) + ' | sha256sum -c -',
      'tar --no-same-owner -xzf ' + archive + ' -C "$d"', 'export NO_DOWNLOAD=1 NODE_SHA256=' + hash('nodeclient_' + opt.arch))
    file = '"$d/nodeclient_pkg/install.sh"'
  } else {
    const mirrors = opt.route === 'panel' ? [] : opt.mirrors.split(/[,，\n]/).map(v => v.trim()).filter(Boolean).map(mirror)
    if (mirrors.length > 6) throw new Error('最多可配置 6 个备用镜像')
    const overseas = opt.route !== 'panel' && opt.overseas.trim() ? mirror(opt.overseas.trim()) : ''
    if (opt.route === 'overseas' && !overseas) throw new Error('请先填写海外主线路地址')
    const sources = opt.route === 'overseas' ? [overseas, ...mirrors, origin] : [origin, ...mirrors, overseas]
    lines.push('export CHECK_PANEL=' + (opt.checkPanel && !opt.update ? '1' : '0'), 'unset NO_DOWNLOAD PFX', 'export DOWNLOAD_ROUTE=' + quote(opt.route) + ' DOWNLOAD_HOST=' + quote(origin),
      'export DOWNLOAD_MIRRORS=' + quote(mirrors.join(',')) + ' OVERSEAS_HOST=' + quote(overseas))
    for (const arch of nodeArchs) lines.push('export NODE_SHA256_' + arch.toUpperCase() + '=' + hash('nodeclient_' + arch))
    lines.push('ok=0', 'for host in ' + [...new Set(sources.filter(Boolean))].map(quote).join(' ') + '; do',
      '  if ' + (installProxy ? 'bootstrap_curl' : 'curl') + ' -q -fgLs --proto "=http,https" --proto-redir "=https" --connect-timeout 4 --max-time 12 --retry 1 --max-filesize 1048576 -o "$d/install.sh" "$host/download/install.sh" &&',
      '    echo "' + hash('install.sh') + '  $d/install.sh" | sha256sum -c - >/dev/null; then ok=1; break; fi',
      'done', '[ "$ok" = 1 ] || { echo "未取得校验通过的安装脚本，请检查代理或使用离线部署"; exit 1; }')
  }
  if (installProxy) lines.push('export INSTALL_PROXY')
  if (opt.communication === 'prompt') {
    input('NYA_PROXY', '请输入节点通信代理链接（隐藏输入） ')
    lines.push('export NYA_PROXY')
  }
  if (opt.communication === 'preset') {
    lines.push(proxyAssignment('NYA_PROXY', validateProxyLink(opt.communicationURL || '', 'communication')), 'export NYA_PROXY')
  }
  if (opt.communication === 'reuse') {
    if (!installProxy) throw new Error('复用安装代理前请先开启安装代理')
    lines.push('export NYA_PROXY="$INSTALL_PROXY"')
  }
  if (opt.communication === 'clear') lines.push('export NYA_PROXY=')
  if (!['0', '1h', '6h', '24h', '72h', '168h'].includes(opt.ttl)) throw new Error('请选择有效的恢复时长')
  const args = (group.type === 'out' ? '-o ' : '') + '-t ' + group.token + (legacy ? ' -panel ' : ' -u ') + origin +
    (opt.ttl === '24h' ? '' : ' -recovery-ttl ' + opt.ttl) + permissionArgs(opt)
  lines.push('bash ' + file + ' rel_nodeclient ' + (opt.update ? 'update' : quote(args)), ')')
  return lines.join('\n')
}
