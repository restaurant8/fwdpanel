export interface SourceLoad {
  source_id: number; source_name: string; schedule: string; global_capable: boolean
  rate_bps: number; active: number; risk_pct: number; updated_at: number
}
interface Target {
  group_id: number; group_name: string; node_id: number; node_name: string
}
export interface RateSample { at: number; rate_bps: number }
export interface ExitLoad extends Target {
  rate_bps: number; active: number; reserve_bps: number; capacity_mbps: number
  estimated_mbps: number; available_mbps: number; state: keyof typeof pressure
  trend_ready: boolean; samples: number; trend?: RateSample[] | null; sources: SourceLoad[]
}
export interface Decision extends Target {
  id: string; at: number; source_id: number; source_name: string; rule_id: number
  transport: 'tcp' | 'udp'; backup: boolean; mode: 'global' | 'local'; reason: keyof typeof reasons
  candidates: number; cost: number; alternate_id: number; alternate_name: string; alternate_cost: number
  latency_ms: number; local_bps: number; local_active: number; other_bps: number; other_active: number
  reserve_bps: number; capacity_mbps: number; risk_pct: number; sources: number
  ops_pct?: number; alternate_ops_pct?: number
  weight?: number; alternate_weight?: number; alternate_bps?: number; alternate_active?: number
  alternate_reserve_bps?: number; alternate_capacity_mbps?: number; alternate_latency_ms?: number; alternate_risk_pct?: number
}
export interface Snapshot {
  now: number; updated_at: number; ttl: number; exits: ExitLoad[]; decisions: Decision[]
}

export const pressure = {
  unknown: { color: 'default', label: '容量未知' },
  healthy: { color: 'success', label: '负载正常' },
  warning: { color: 'warning', label: '拥塞预警' },
  congested: { color: 'error', label: '拥塞' },
}

export const reasons = {
  cost: '综合成本最低',
  tie: '成本相同，按权重随机选择',
  only: '仅此出口可用',
  trial: '故障冷却结束，优先试探恢复',
  missing: '全局数据不完整，回退本地智能',
  expired: '全局数据过期，回退本地智能',
}

const nonnegative = (v: number) => Number.isFinite(v) && v >= 0
const validOps = (v?: number) => v === undefined || Number.isInteger(v) && v >= 0 && v <= 100
const validTarget = (e: Target) => e?.group_id > 0 && nonnegative(e.node_id)

function validExit(e: ExitLoad) {
  return validTarget(e) && Object.hasOwnProperty.call(pressure, e.state)
    && [e.rate_bps, e.active, e.reserve_bps, e.capacity_mbps, e.estimated_mbps, e.samples].every(nonnegative)
    && (e.available_mbps === -1 || nonnegative(e.available_mbps)) && typeof e.trend_ready === 'boolean'
    && (e.trend == null || Array.isArray(e.trend) && e.trend.every((p) => p?.at > 0 && nonnegative(p.rate_bps)))
    && Array.isArray(e.sources) && e.sources.every((s) => s?.source_id > 0 && s.updated_at > 0
      && typeof s.schedule === 'string' && typeof s.global_capable === 'boolean'
      && [s.rate_bps, s.active, s.risk_pct].every(nonnegative) && s.risk_pct <= 100)
}

function validDecision(d: Decision) {
  return validTarget(d) && d.id && d.at > 0 && d.source_id > 0 && d.candidates > 0
    && ['tcp', 'udp'].includes(d.transport) && ['global', 'local'].includes(d.mode)
    && Object.hasOwnProperty.call(reasons, d.reason)
    && validOps(d.ops_pct) && validOps(d.alternate_ops_pct)
    && [d.cost, d.alternate_cost, d.local_bps, d.other_bps, d.local_active, d.other_active,
      d.reserve_bps, d.latency_ms, d.capacity_mbps, d.risk_pct, d.sources].every(nonnegative)
}

export function readScheduling(data: Snapshot) {
  if (!data?.now || !nonnegative(data.updated_at) || !(data.ttl > 0)
    || !Array.isArray(data.exits) || !data.exits.every(validExit)
    || !Array.isArray(data.decisions) || !data.decisions.every(validDecision)) {
    throw new Error('无法识别调度数据，请检查面板版本。')
  }
  return data
}

export function expiresIn(data: Snapshot) {
  let oldest = data.updated_at
  for (const e of data.exits) for (const s of e.sources) oldest = Math.min(oldest, s.updated_at)
  return Math.max(0, oldest + data.ttl - data.now)
}

export const targetName = (e: Target) => e.node_id ? (e.node_name || '出口') + ' #' + e.node_id : '固定地址'
export const sourceName = (s: Pick<SourceLoad, 'source_id' | 'source_name'>) => (s.source_name || '上游') + ' #' + s.source_id
export const exitKey = (e: Target) => e.group_id + '/' + e.node_id
export interface Selection { source_id?: number; group_id?: number; target_id?: number }

export function scheduleParams({ source_id, group_id, target_id }: Selection) {
  const params = new URLSearchParams()
  if (source_id) params.set('source_id', String(source_id))
  if (group_id) {
    params.set('group_id', String(group_id))
    if (target_id != null) params.set('target_id', String(target_id))
  }
  return params
}

export function schedulingLink(selection: Selection) {
  const query = scheduleParams(selection).toString()
  return '/admin/scheduling' + (query ? '?' + query : '')
}

export function operationParams(selection: Selection & { transport?: string }) {
  const params = scheduleParams(selection)
  if (selection.transport === 'tcp' || selection.transport === 'udp') params.set('transport', selection.transport)
  return params
}

export function operationsLink(selection: Selection & { transport?: string }) {
  const query = operationParams(selection).toString()
  return '/admin/operations' + (query ? '?' + query : '')
}

export function operationFilters(params: URLSearchParams) {
  const transport = params.get('transport')
  return { ...schedulingFilters(params), transport: transport === 'tcp' || transport === 'udp' ? transport : undefined }
}

export function schedulingFilters(params: URLSearchParams): Selection {
  const id = (key: string, min = 1) => {
    const v = params.get(key)
    if (v && /^\d+$/.test(v) && Number.isSafeInteger(Number(v)) && Number(v) >= min) return Number(v)
  }
  const group_id = id('group_id')
  return { source_id: id('source_id'), group_id, target_id: group_id ? id('target_id', 0) : undefined }
}

export function scheduleOptions(data: Snapshot) {
  return pathOptions(data.decisions, data.exits)
}

export function pathOptions(paths: (Target & Pick<SourceLoad, 'source_name' | 'source_id'>)[], loads: ExitLoad[] = []) {
  const entries = new Map<number, string>()
  const exits = new Map<string, string>()
  const addTarget = (e: Target) => {
    exits.set(String(e.group_id), '整组 · ' + e.group_name + ' #' + e.group_id)
    exits.set(exitKey(e), e.group_name + ' #' + e.group_id + ' / ' + targetName(e))
  }
  // 已离线节点仍可能有最近决策。优先使用当前快照中的名称。
  for (const e of loads) {
    addTarget(e)
    for (const s of e.sources) entries.set(s.source_id, sourceName(s))
  }
  for (const d of paths) {
    if (!entries.has(d.source_id)) entries.set(d.source_id, sourceName(d))
    if (!exits.has(exitKey(d))) addTarget(d)
  }
  const options = <T>(m: Map<T, string>) => Array.from(m, ([value, label]) => ({ value, label }))
  return { entries: options(entries), exits: options(exits) }
}

// 筛选入口只限定关联的出口，保留其他入口的负载，否则会高估剩余带宽。
export function schedulingView(data: Snapshot, { source_id, group_id, target_id }: Selection) {
  const matches = (e: Target) => (!group_id || group_id === e.group_id) && (target_id == null || target_id === e.node_id)
  const exits = data.exits.filter((e) => matches(e) && (!source_id || e.sources.some((s) => source_id === s.source_id)))
  const decisions = data.decisions.filter((d) => matches(d) && (!source_id || source_id === d.source_id))
  const sources = new Set<number>()
  const enabled = new Set<number>()
  let rate = 0, warning = 0, congested = 0
  for (const e of exits) {
    rate += e.rate_bps
    if (e.state === 'warning') warning++
    if (e.state === 'congested') congested++
    for (const s of e.sources) {
      sources.add(s.source_id)
      if (s.schedule === 'global' && s.global_capable) enabled.add(s.source_id)
    }
  }
  return { exits, decisions, sources: sources.size, enabled: enabled.size, rate, warning, congested }
}

// 保留有效数字，避免常见的极小成本被显示为 0。
function roundedCost(cost: number) {
  if (!nonnegative(cost)) return '—'
  if (cost > 0 && cost < 0.001) return cost.toExponential(3).replace(/\.?0+e/, 'e')
  return String(Number(cost.toPrecision(5)))
}

export function costText(cost: number, comparing?: number) {
  const formatted = roundedCost(cost)
  // 成本很接近时避免四舍五入后误读成平局。
  return comparing != null && comparing !== cost && formatted === roundedCost(comparing) ? String(cost) : formatted
}

export function decisionReason(d: Decision) {
  const reason = reasons[d.reason]
  if (d.reason !== 'cost' || !d.alternate_id || !(d.alternate_cost > d.cost)) return reason
  const pct = (1 - d.cost / d.alternate_cost) * 100
  const delta = pct < 0.01 ? '不到 0.01' : pct > 99.99 && d.cost > 0 ? '超过 99.99' : String(Number(pct.toFixed(2)))
  return reason + '，比备选低 ' + delta + '%'
}

// 只比较选路当时的值。旧记录可能只有成本，不能从最新负载倒推历史决策。
export function decisionComparison(d: Decision) {
  const global = d.mode === 'global'
  const selected = {
    name: targetName(d), cost: d.cost, weight: d.weight || undefined, rate: d.local_bps + (global ? d.other_bps : 0),
    active: d.local_active + (global ? d.other_active : 0), capacity: d.capacity_mbps, latency: d.latency_ms,
    reserve: global ? d.reserve_bps : undefined, risk: global ? d.risk_pct : undefined,
    ops: global ? d.ops_pct : undefined,
  }
  if (!d.alternate_id) return [selected]
  return [selected, {
    name: (d.alternate_name || '出口') + ' #' + d.alternate_id, cost: d.alternate_cost,
    ...(global ? { ops: d.alternate_ops_pct } : {}),
    ...(d.alternate_weight ? {
      weight: d.alternate_weight, rate: d.alternate_bps, active: d.alternate_active, capacity: d.alternate_capacity_mbps,
      latency: d.alternate_latency_ms, reserve: global ? d.alternate_reserve_bps : undefined,
      risk: global ? d.alternate_risk_pct : undefined,
    } : {}),
  }]
}

// 横轴以面板采样时刻为基准。缺失的五秒桶断线，零吞吐仍是一次有效读数。
export function trendPlot(e: ExitLoad, updated: number) {
  const end = Math.floor(updated / 5) * 5
  const samples = (e.trend ?? []).filter((s) => s.at > end - 120 && s.at <= end)
  const forecast = e.trend_ready ? e.rate_bps + e.reserve_bps : null
  const peak = Math.max(0, ...samples.map((s) => s.rate_bps))
  const scale = Math.max(1, peak, e.rate_bps, forecast ?? 0)
  const y = (v: number) => Math.round(34 - v * 30 / scale)
  const points = samples.map((s) => ({ x: 140 - (end - s.at) * 1.2, y: y(s.rate_bps) }))
  const path = points.map(({ x, y }, i) => (samples[i - 1]?.at === samples[i].at - 5 ? 'L' : 'M') + x + ',' + y).join('')
  return { peak, points, path, currentY: y(e.rate_bps), forecastY: forecast === null ? null : y(forecast) }
}
