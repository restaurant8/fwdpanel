import { useCallback, useEffect, useRef, useState } from 'react'

export const TOKEN_KEY = 'panel_token'

// 兼容旧版已保存的会话。新登录默认只在当前标签页保留。
function storage(type: 'sessionStorage' | 'localStorage') {
  try { return globalThis[type] } catch { return undefined }
}
function storedToken(type: 'sessionStorage' | 'localStorage') {
  try { return storage(type)?.getItem(TOKEN_KEY) ?? null } catch { return null }
}
let memoryToken: string | null | undefined
export const getToken = () => memoryToken === undefined
  ? storedToken('sessionStorage') ?? storedToken('localStorage')
  : memoryToken

// 带 noopener 的新标签页只能读取持久会话。临时登录在原页面打开探针。
export function sharedLogin() {
  const token = getToken()
  return !!token && token === storedToken('localStorage')
}

export function setToken(t: string | null, remember = false) {
  memoryToken = t
  try {
    const current = storedToken('sessionStorage')
    storage('sessionStorage')?.removeItem(TOKEN_KEY)
    if (!current || t) storage('localStorage')?.removeItem(TOKEN_KEY)
    if (t) {
      const target = storage(remember ? 'localStorage' : 'sessionStorage')
      if (!target) return
      target.setItem(TOKEN_KEY, t)
    }
    memoryToken = undefined
  } catch {
    // 禁用浏览器存储时，只在当前页面内存中保留。
  }
}

export class ApiError extends Error {
  readonly status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

// CSV 导出和 JSON 请求共用认证与错误处理，令牌不写入下载链接。
export async function apiResponse(method: string, path: string, body?: unknown, signal?: AbortSignal, revision?: string) {
  const headers: Record<string, string> = {}
  if (method === 'POST' && /^(?:\/shop\/(?:buy|renew|redeem|recharge)|\/admin\/(?:orders\/manual|users\/\d+\/plan))$/.test(path)) {
    headers['Idempotency-Key'] = Array.from(crypto.getRandomValues(new Uint8Array(16)), n => n.toString(16).padStart(2, '0')).join('')
  }
  if (revision) headers['If-Match'] = revision
  const token = getToken()
  if (token) headers.Authorization = `Bearer ${token}`
  if (body !== undefined) headers['Content-Type'] = 'application/json'
  const res = await fetch('/api/v1' + path, {
    method,
    headers,
    signal,
    body: body === undefined ? undefined : JSON.stringify(body),
  })
  if (!res.ok) {
    const data = await res.json().catch(() => ({}))
    if (res.status === 401 && token && token === getToken()) {
      setToken(null)
      window.location.hash = '#/login'
      window.location.reload()
    }
    throw new ApiError(res.status, (data && data.error) || `请求失败 (${res.status})`)
  }
  return res
}

export async function api<T = any>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const res = await apiResponse(method, path, body, signal)
  return res.json().catch(() => ({})) as Promise<T>
}

// useKV 读写后端的一项 JSON 设置（站点设置、支付通道、套餐、兑换码等）。
export function useKV<T>(key: string, init: T) {
  const [value, setValue] = useState<T>(init)
  const [loaded, setLoaded] = useState(false)
  const [error, setError] = useState('')
  const [saving, setSaving] = useState(false)
  const revision = useRef('')
  const writing = useRef(false)
  useEffect(() => {
    const ctrl = new AbortController()
    revision.current = ''
    setLoaded(false)
    setError('')
    apiResponse('GET', `/admin/kv/${key}`, undefined, ctrl.signal)
      .then(async res => {
        const v = await res.json()
        if (ctrl.signal.aborted) return
        if (v !== null && (typeof v !== 'object' || Array.isArray(init) !== Array.isArray(v))) throw new Error()
        const tag = res.headers.get('ETag')
        if (!tag) throw new Error()
        revision.current = tag
        setValue(v === null ? init : Array.isArray(init) ? v : { ...init, ...v })
        setLoaded(true)
      }).catch(() => { if (!ctrl.signal.aborted) setError('配置加载失败，已禁用保存，请刷新后重试') })
    return () => ctrl.abort()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key])
  const save = useCallback(async (v: T) => {
    if (!revision.current) throw new Error('请先成功加载配置再保存')
    if (writing.current) throw new Error('正在保存，请稍候')
    writing.current = true
    setSaving(true)
    try {
      const res = await apiResponse('PUT', key === 'push' ? '/admin/push' : `/admin/kv/${key}`, v, undefined, revision.current)
      revision.current = res.headers.get('ETag') || ''
      setValue(v)
    } finally {
      writing.current = false
      setSaving(false)
    }
  }, [key])
  return { value, setValue, save, loaded, error, saving }
}

export interface User {
  profile_version?: string
  id: number
  username: string
  admin: boolean
  allow_device?: boolean
  has_egress?: boolean
  enabled: boolean
  traffic_limit: number
  traffic_used: number
  max_rules: number
  group_id: number
  speed_limit: number
  ip_limit: number
  conn_limit: number
  balance: number
  note: string
  auto_renew: boolean
  plan_id: number
  tg_bound?: boolean
  tg_chat_id: number
  push_off: boolean
  inviter_id: number
  expire_at: string | null
  created_at: string
}

export type GroupType = 'monitor' | 'in' | 'out' | 'chain'
export const groupTypeText: Record<GroupType, string> = {
  monitor: '仅监控',
  in: '入口',
  out: '出口',
  chain: '链式出口',
}
export const directPolicyText = ['禁止直接转发', '可选直接转发', '强制直接转发']
export const isOutType = (t: GroupType) => t === 'out' || t === 'chain'

// 普通用户能看到的设备组信息
export interface Group {
  blocked_protocol?: string[]
  blocked_host?: string[]
  allowed_host?: string[]
  blocked_path?: string[]
  tls_inbound_policy?: number
  id: number
  name: string
  type: GroupType
  ratio: number
  online: number
  direct_policy: number
  personal: boolean
  split_out_policy: boolean
  no_personal: boolean
  allowed_out: number[]
  allowed_in: number[]
  block_udp: boolean
  connect_addr: string
  port_range: string
  hops: number
}

// 管理员看到的完整设备组
export interface AdminGroup {
  group_version?: string
  id: number
  name: string
  type: GroupType
  token: string
  ratio: number
  online: number
  traffic_used: number
  note: string
  allow_groups: number[]
  split_out_policy: boolean
  out_limit: string
  connect_addr: string
  port_range: string
  direct_policy: number
  udp_smart_bind: boolean
  block_udp: boolean
  hide_in_status: number
  in_limit: string
  tunnel_proto: string
  tunnel_port: number
  offline_drain: number
  failover_group_id: number
  hops: number[]
  config: string
  owner_id: number
  cat_id: number
}

export interface NamedGroup {
  id: number
  name: string
  users?: number
}

export interface Rule {
  updated_at?: string
  id: number
  user_id: number
  group_name?: string
  username: string
  name: string
  in_group_id: number
  out_group_id: number
  listen_port: number
  targets: string
  lb: string
  accept_pp: boolean
  send_pp: number
  ip_limit: number
  conn_limit: number
  speed_limit: number
  group_id: number
  paused: boolean
  traffic_used: number
  tls: RuleTLS | null
  tls_unsupported?: boolean
  status: 'unsynced' | 'ok' | 'failed' | 'paused'
  status_msg: string
}

// TLS 入站：0 未开启，1 独立规则
export interface RuleTLS {
  mode: number
  sni?: string
  empty_sni?: boolean
  force_empty_sni?: boolean
  alpn?: string[]
  cert?: string
  key?: string
  origin_tls?: boolean
  origin_name?: string
  shape?: number[]
}

export interface NodeStatus {
  panel_sync_ms?: number
  available?: { cpu: boolean; network: boolean; memory: boolean }
  os: string
  platform?: string
  cpus: number
  cpu_model?: string
  cpu: number
  load?: number
  load5?: number
  load15?: number
  process_count?: number
  swap_used?: number
  swap_total?: number
  boot_time?: number
  mem_used: number
  mem_total: number
  disk_used: number
  disk_total: number
  net_rx: number
  net_tx: number
  net_rx_total?: number
  net_tx_total?: number
  uptime: number
}

export interface StatusNode {
  ports?: Record<string, number>
  id: number
  name: string
  ip: string
  ip6: string
  has_ipv6?: boolean
  version: string
  conns: number
  conns_tcp: number
  conns_udp: number
  weight: number
  capacity_mbps?: number
  note: string
  online: boolean
  uninstall_enabled?: boolean
  restart_enabled?: boolean
  upgrade_enabled?: boolean
  hot_block?: string
  terminal: boolean
  control_connected?: boolean
  last_seen: string
  last_sync?: string
  service_name?: string
  server_ip?: string
  uninstalling?: boolean
  uninstall_error?: string
  status: NodeStatus | null
}

export interface StatusGroup {
  id: number
  name: string
  type: GroupType
  nodes: StatusNode[]
}

export interface Site {
  node_base_url?: string
  node_mirrors?: string
  node_overseas?: string
  theme_policy?: number
  bg_landscape?: string
  bg_portrait?: string
  register_captcha_policy?: number
  title: string
  allow_register: boolean
  notice: string
  version: string
  node_version: string
  allow_looking_glass?: boolean
  allow_user_egress: boolean
  tg_enabled: boolean
  register_policy: number
}

export interface Plan {
  id: number
  name: string
  hidden: boolean
  price: number
  type: string
  duration: number
  group_id: number
  traffic_gb: number
  max_rules: number
  speed: number
  ip_limit: number
  conn_limit: number
  desc: string
}
export const planTypes = ['不限时流量包', '不限时流量包（可叠加）', '月付', '日付']
export const planTypeLabel = (p: Plan) =>
  p.type === '月付' || p.type === '日付' ? `${p.duration || 1} ${p.type}` : p.type
