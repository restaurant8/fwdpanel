import { useCallback, useEffect, useState } from 'react'

const TOKEN_KEY = 'panel_token'

export const getToken = () => localStorage.getItem(TOKEN_KEY)
export const setToken = (t: string | null) =>
  t ? localStorage.setItem(TOKEN_KEY, t) : localStorage.removeItem(TOKEN_KEY)

export class ApiError extends Error {
  readonly status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

// CSV 导出和 JSON 请求共用认证与错误处理，令牌不写入下载链接。
export async function apiResponse(method: string, path: string, body?: unknown, signal?: AbortSignal) {
  const headers: Record<string, string> = {}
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
    if (res.status === 401 && token) {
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
  useEffect(() => {
    api<T | null>('GET', `/admin/kv/${key}`)
      .then((v) => v !== null && setValue(Array.isArray(init) ? v : { ...init, ...v }))
      .catch(() => {})
      .finally(() => setLoaded(true))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key])
  const save = useCallback((v: T) => api('PUT', `/admin/kv/${key}`, v).then(() => setValue(v)), [key])
  return { value, setValue, save, loaded }
}

export interface User {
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
  cpus: number
  cpu: number
  load: number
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
  version: string
  conns: number
  conns_tcp: number
  conns_udp: number
  weight: number
  capacity_mbps?: number
  note: string
  online: boolean
  terminal: boolean
  last_seen: string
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
