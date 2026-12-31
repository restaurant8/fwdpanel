export interface RouteMetric {
  group_id: number; group_name: string; node_id: number; node_name: string
  transport: string; state: string; schedule: string; weight: number; backup: boolean
  latency_ms: number; jitter_ms: number; failure_pct: number; score: number; samples: number
  loss_pct?: number; loss_samples?: number
  consecutive_failures: number; active: number; rate_bps: number; capacity_mbps: number
  selected: number; last_check: number; retry_at: number; ops_pct?: number
}

export interface RouteSource {
  id: number; name: string; group_id: number; group_name: string; online: boolean; version: string
  updated_at: number; reporting: boolean; active_checks: boolean; truncated: boolean
  routes: RouteMetric[]
}

export interface RouteSnapshot {
  now: number
  sources: RouteSource[]
}

export const staleAfter = 20
export const states = {
  healthy: { label: '健康', color: 'success' },
  degraded: { label: '质量下降', color: 'warning' },
  down: { label: '故障', color: 'error' },
  recovering: { label: '恢复中', color: 'processing' },
  unknown: { label: '待探测', color: 'default' },
}
export type State = keyof typeof states
export type Filter = 'all' | 'abnormal' | 'missing' | State
export interface Filters { entry?: string; exit?: string; status: Filter }

export function routeFilters(params: URLSearchParams): Filters {
  const entry = params.get('entry') ?? ''
  const exit = params.get('exit') ?? ''
  const status = params.get('status') ?? ''
  return {
    entry: /^[gn][1-9]\d*$/.test(entry) ? entry : undefined,
    exit: /^[gnf][1-9]\d*$/.test(exit) ? exit : undefined,
    status: status === 'abnormal' || status === 'missing' || Object.hasOwnProperty.call(states, status)
      ? status as Filter : 'all',
  }
}

export function routeParams({ entry, exit, status }: Filters) {
  const params = new URLSearchParams()
  if (entry) params.set('entry', entry)
  if (exit) params.set('exit', exit)
  if (status !== 'all') params.set('status', status)
  return params
}

export function routeLink(sourceId: number | undefined, groupId: number, nodeId: number) {
  return '/admin/routes?' + routeParams({
    entry: sourceId ? 'n' + sourceId : undefined, exit: nodeId ? 'n' + nodeId : 'f' + groupId, status: 'all',
  })
}

export function reportStatus(source: RouteSource, now: number) {
  if (!source.online) return '已离线'
  if (!source.reporting) return '暂无上报'
  if (!source.updated_at) return '等待上报'
  if (now - source.updated_at > staleAfter) return '上报过期'
  return ''
}

export const routeState = (state: string): State => Object.prototype.hasOwnProperty.call(states, state) ? state as State : 'unknown'
export const exitName = (r: RouteMetric) => r.node_id ? r.node_name || '出口节点' : '固定地址'
export function udpLoss(r: RouteMetric, now: number) {
  if (r.transport !== 'udp' || !r.loss_samples || r.loss_samples < 1 || !Number.isFinite(r.loss_pct)) return
  if (!r.last_check || now - r.last_check > 45) return
  return { pct: r.loss_pct, samples: r.loss_samples }
}
const exitKey = (r: RouteMetric) => r.node_id ? 'n' + r.node_id : 'f' + r.group_id

export function filterOptions(sources: RouteSource[]) {
  const entries = new Map<string, string>()
  const exits = new Map<string, string>()
  for (const s of sources) {
    entries.set('g' + s.group_id, `整组 · ${s.group_name} (#${s.group_id})`)
    entries.set('n' + s.id, `${s.group_name} / ${s.name} (#${s.id})`)
    for (const r of s.routes) {
      exits.set('g' + r.group_id, `整组 · ${r.group_name} (#${r.group_id})`)
      exits.set(exitKey(r), `${r.group_name} / ${exitName(r)} (#${r.node_id || r.group_id})`)
    }
  }
  const options = (items: Map<string, string>) => Array.from(items, ([value, label]) => ({ value, label }))
  return { entries: options(entries), exits: options(exits) }
}

interface RouteRow { source: RouteSource; route?: RouteMetric }

// 概览跟随入口和出口选择。状态筛选只影响明细，过期记录不进入健康统计。
export function routeView(sources: RouteSource[], now: number, filters: Filters) {
  const rows: RouteRow[] = []
  const counts = { sources: 0, fresh: 0, healthy: 0, abnormal: 0, unknown: 0 }
  const { entry, exit, status } = filters
  for (const source of sources) {
    if (entry && entry !== 'g' + source.group_id && entry !== 'n' + source.id) continue
    const routes = exit ? source.routes.filter((r) => exit === 'g' + r.group_id || exit === exitKey(r)) : source.routes
    if (exit && !routes.length) continue
    counts.sources++
    const fresh = !reportStatus(source, now)
    if (fresh) counts.fresh++
    const showSource = status === 'all' || (!fresh && (status === 'missing' || status === 'abnormal'))
    if (!routes.length && showSource) rows.push({ source })
    for (const route of routes) {
      const state = routeState(route.state)
      const category = state === 'healthy' || state === 'unknown' ? state : 'abnormal'
      if (fresh) counts[category]++
      if (showSource || (fresh && (status === state || status === category))) rows.push({ source, route })
    }
  }
  return { rows, counts }
}

// 保证同一页的同一上游只显示一个标题。大量线路时只渲染当前页。
export function pageGroups(rows: RouteRow[], page: number, size: number) {
  const groups = new Map<RouteSource, RouteMetric[]>()
  for (const { source, route } of rows.slice((page - 1) * size, page * size)) {
    if (!groups.has(source)) groups.set(source, [])
    if (route) groups.get(source)!.push(route)
  }
  return Array.from(groups, ([source, routes]) => ({ source, routes }))
}

export function ageText(now: number, at: number) {
  if (!at) return '暂无记录'
  const seconds = Math.max(0, now - at)
  if (seconds < 60) return `${seconds} 秒前`
  if (seconds < 3600) return `${Math.floor(seconds / 60)} 分钟前`
  if (seconds < 86400) return `${Math.floor(seconds / 3600)} 小时前`
  return `${Math.floor(seconds / 86400)} 天前`
}
