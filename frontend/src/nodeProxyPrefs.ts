import type { AdminGroup, User } from './api'
import type { InstallOptions } from './nodeInstall'

type ProxyOptions = Pick<InstallOptions, 'installProxy' | 'installProxyURL' | 'communication' | 'communicationURL'>
type Validate = (raw: string, kind: 'install' | 'communication') => string
type Store = Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>
export type ProxyState = { saved?: ProxyOptions; error?: string }

// Offline installs have no download step. Preserve the intended communication
// proxy even when the saved choice was to share the download link.
export function withoutInstallProxy(options: ProxyOptions): ProxyOptions {
  const { communication, communicationURL, installProxyURL } = options
  if (communication === 'reuse') {
    return installProxyURL?.trim()
      ? { installProxy: false, communication: 'preset', communicationURL: installProxyURL }
      : { installProxy: false, communication: 'prompt' }
  }
  return { installProxy: false, communication, communicationURL }
}

// Only persist active proxy fields. Never serialize the rest of InstallOptions
// or make "clear NYA_PROXY" a default for future installations/upgrades.
function snapshot(value: ProxyOptions, validate: Validate): ProxyOptions {
  if (!value || typeof value.installProxy !== 'boolean') throw new Error('无效的安装代理设置')
  const { installProxy, communication } = value
  const result: ProxyOptions = { installProxy, communication }
  if (installProxy && value.installProxyURL?.trim()) result.installProxyURL = validate(value.installProxyURL, 'install')
  switch (communication) {
    case 'preset':
      result.communicationURL = validate(value.communicationURL ?? '', 'communication')
      break
    case 'preserve':
    case 'reuse':
      if (!installProxy) throw new Error('请先选择要记住的代理')
      break
    case 'prompt':
      break
    default:
      throw new Error('此通信代理操作仅限本次命令')
  }
  return result
}

export function nodeProxyStore(
  origin: string, user: Pick<User, 'id' | 'created_at'>, group: Pick<AdminGroup, 'type' | 'id'>,
  validate: Validate, storage?: Store,
) {
  const key = ['fwdpanel.node-proxy.v1', origin, user.id, user.created_at, group.type, group.id].join('|')
  // Accessing localStorage itself can throw when the browser blocks storage.
  const store = () => storage ?? window.localStorage
  const read = (): ProxyState => {
    try {
      const raw = store().getItem(key)
      return raw === null ? {} : { saved: snapshot(JSON.parse(raw), validate) }
    } catch {
      return { error: '无法读取或校验此设备组保存的代理，请核对设置后再复制。' }
    }
  }
  const save = (options: ProxyOptions, offline: boolean): ProxyOptions => {
    if (offline) {
      const { saved, error } = read()
      if (error) throw new Error(error)
      // The offline form only edits communication. Keep the hidden download
      // preference and avoid turning an unchanged "reuse" into two credentials.
      const prev = saved && withoutInstallProxy(saved)
      if (saved && prev?.communication === options.communication && prev.communicationURL === options.communicationURL) {
        return saved
      }
      options = { ...options, installProxy: saved?.installProxy ?? false, installProxyURL: saved?.installProxyURL }
    }
    const saved = snapshot(options, validate)
    try { store().setItem(key, JSON.stringify(saved)) }
    catch { throw new Error('无法记住代理，请检查浏览器存储权限和剩余空间。') }
    return saved
  }
  const remove = () => {
    try { store().removeItem(key) }
    catch { throw new Error('无法删除代理，请检查浏览器存储权限。') }
  }
  return { key, read, save, remove }
}
