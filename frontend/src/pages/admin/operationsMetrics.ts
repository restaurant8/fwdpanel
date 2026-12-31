import type { Selection } from './schedulingMetrics'

export const fields = {
  latency_ms: { label: '线路延迟', unit: 'ms', min: 10, max: 30000, initial: 300 },
  loss_pct: { label: 'UDP 回包丢失率', unit: '%', min: 1, max: 100, initial: 10 },
  failure_pct: { label: '握手失败率', unit: '%', min: 1, max: 100, initial: 20 },
  congestion_pct: { label: '出口占用率', unit: '%', min: 50, max: 100, initial: 90 },
  hold_sec: { label: '异常持续', unit: '秒', min: 5, max: 600, initial: 15 },
  floor_pct: { label: '保留权重', unit: '%', min: 1, max: 90, initial: 20 },
  healthy_sec: { label: '连续健康', unit: '秒', min: 5, max: 600, initial: 15 },
  ramp_sec: { label: '渐进回切', unit: '秒', min: 10, max: 1800, initial: 60 },
}
export type FieldKey = keyof typeof fields
const keys = Object.keys(fields) as FieldKey[]
export type Policy = Record<FieldKey, number> & {
  revision: number; enabled: boolean; quality_enabled: boolean; congestion_enabled: boolean; group_ids: number[]
}

export function defaultPolicy(revision: number): Policy {
  const thresholds = Object.fromEntries(keys.map((k) => [k, fields[k].initial])) as Record<FieldKey, number>
  return { ...thresholds, revision, enabled: false, quality_enabled: true, congestion_enabled: true, group_ids: [] }
}

const count = (n: number, min = 0, max = Number.MAX_SAFE_INTEGER) => Number.isSafeInteger(n) && n >= min && n <= max
const ratio = (n: number) => count(n, 0, 100)
const observed = (v: number | null, max = Infinity) => v === null || Number.isFinite(v) && v >= 0 && v <= max
const named = (v: unknown) => typeof v === 'string'

export function policyProblem(p: Policy) {
  if (!p || !count(p.revision) || ![p.enabled, p.quality_enabled, p.congestion_enabled].every((v) => typeof v === 'boolean')
    || !Array.isArray(p.group_ids) || p.group_ids.length > 1000 || !p.group_ids.every((id) => count(id, 1))
    || p.group_ids.length !== new Set(p.group_ids).size) return '策略版本或出口组无效，请刷新后重试。'
  if (p.enabled && !p.quality_enabled && !p.congestion_enabled) return '启用策略时至少选择一项异常检测。'
  for (const k of keys) {
    const { min, max, label } = fields[k]
    if (!count(p[k], min, max)) return label + '应为 ' + min + ' 至 ' + max + ' 的整数。'
  }
  return ''
}

export const stages = {
  normal: { label: '正常', color: 'success' },
  watch: { label: '观察中', color: 'gold' },
  reduced: { label: '已降权', color: 'error' },
  recovering: { label: '回切中', color: 'processing' },
  inactive: { label: '未参与', color: 'default' },
}
export const actions = {
  reduced: { label: '自动降权', color: 'error' },
  recovering: { label: '开始回切', color: 'processing' },
  normal: { label: '恢复原权重', color: 'success' },
  reset: { label: '重置策略', color: 'default' },
}
export const reasons = {
  none: '无异常', latency: '延迟过高', loss: 'UDP 回包丢失', failure: '握手失败率过高',
  congestion: '出口拥塞', down: '线路故障', disabled: '策略已关闭', excluded: '不在策略范围',
  unsupported: '上游不支持', missing: '观测不足', reset: '策略重置',
}
interface Path {
  source_id: number; source_name: string; group_id: number; group_name: string
  node_id: number; node_name: string; transport: 'tcp' | 'udp'; reason: keyof typeof reasons; pct: number
}
export interface OperationRoute extends Path {
  stage: keyof typeof stages; applied_pct: number; weight: number; since: number; updated_at: number
  progress_pct: number; latency_ms: number | null; loss_pct: number | null; failure_pct: number | null
  utilization_pct: number | null; state: string
}
export interface OperationEvent extends Path {
  stage: keyof typeof actions; id: number; at: number; previous_pct: number
}
export interface OperationsData {
  now: number; updated_at: number; policy: Policy; groups: { id: number; name: string }[]
  routes: OperationRoute[]; events: OperationEvent[]
}

function validPath(r: Path) {
  return r && count(r.source_id, 1) && count(r.group_id, 1) && count(r.node_id)
    && [r.source_name, r.group_name, r.node_name].every(named) && ['tcp', 'udp'].includes(r.transport)
    && Object.hasOwnProperty.call(reasons, r.reason) && ratio(r.pct)
}

export function readOperations(d: OperationsData) {
  if (!d || !count(d.now, 1) || !count(d.updated_at) || policyProblem(d.policy)
    || !Array.isArray(d.groups) || !d.groups.every((g) => count(g?.id, 1) && named(g.name))
    || !Array.isArray(d.routes) || !d.routes.every((r) => validPath(r) && Object.hasOwnProperty.call(stages, r.stage)
      && (r.stage === 'inactive' ? r.pct === 0 : r.pct > 0) && ratio(r.applied_pct) && ratio(r.progress_pct)
      && count(r.since) && count(r.updated_at) && count(r.weight, 1) && named(r.state)
      && observed(r.latency_ms) && observed(r.loss_pct, 100) && observed(r.failure_pct, 100) && observed(r.utilization_pct))
    || !Array.isArray(d.events) || !d.events.every((e) => validPath(e) && Object.hasOwnProperty.call(actions, e.stage)
      && count(e.at, 1) && count(e.id, 1) && ratio(e.previous_pct))) {
    throw new Error('无法识别运维数据，请检查面板版本。')
  }
  return d
}

export interface OperationSelection extends Selection { transport?: string }
export function operationView(data: OperationsData, s: OperationSelection) {
  const matches = (r: Path) => (!s.source_id || s.source_id === r.source_id) && (!s.group_id || s.group_id === r.group_id)
    && (s.target_id == null || s.target_id === r.node_id) && (!s.transport || s.transport === r.transport)
  const routes = data.routes.filter(matches)
  const events = data.events.filter(matches)
  const counts = { normal: 0, watch: 0, reduced: 0, recovering: 0, inactive: 0 }
  for (const r of routes) counts[r.stage]++
  return { routes, events, counts }
}

export function progressLabel(s: keyof typeof stages) {
  if (s === 'watch') return '异常观察'
  if (s === 'reduced') return '连续健康'
  if (s === 'recovering') return '渐进回切'
}

export interface ReportNode {
  node_id: number; node_name: string; group_id: number; group_name: string
  coverage_pct: number | null; online_pct: number | null; offline_sec: number | null
  latency_ms: number | null; jitter_ms: number | null; loss_pct: number | null
  failure_pct: number | null; score: number | null
  incidents: number; node_incidents: number; route_incidents: number; actions: number; recoveries: number
}
export interface DailyReport {
  date: string; today: string; min_date: string; timezone: string; from: number; to: number
  generated_at: number; in_progress: boolean; nodes: ReportNode[]
}

export function validDate(s: string) {
  if (!/^\d{4}-\d{2}-\d{2}$/.test(s)) return false
  const date = new Date(s + 'T00:00:00Z')
  return Number.isFinite(date.getTime()) && date.toISOString().slice(0, 10) === s
}

export function reportPath(date?: string, csv = false) {
  const params = new URLSearchParams()
  if (date) params.set('date', date)
  params.set('format', csv ? 'csv' : 'json')
  return '/admin/operations/reports?' + params
}

export function readReport(d: DailyReport, path: string) {
  const date = new URLSearchParams(path.split('?')[1]).get('date')
  if (!d || ![d.date, d.today, d.min_date].every(validDate) || d.date !== (date || d.today)
    || d.date < d.min_date || d.date > d.today || !named(d.timezone) || !count(d.from, 1)
    || !count(d.to, d.from + 1) || !count(d.generated_at, 1) || d.in_progress !== (d.date === d.today)
    || !Array.isArray(d.nodes) || !d.nodes.every((n) => count(n?.node_id, 1) && count(n.group_id, 1)
      && named(n.node_name) && named(n.group_name) && [n.offline_sec, n.latency_ms, n.jitter_ms].every((v) => observed(v))
      && [n.coverage_pct, n.online_pct, n.loss_pct, n.failure_pct, n.score].every((v) => observed(v, 100))
      && [n.incidents, n.node_incidents, n.route_incidents, n.actions, n.recoveries].every((v) => count(v)))) {
    throw new Error('日报数据或日期不匹配，请重新选择日期。')
  }
  return d
}

// 日报的结束时间不包含终点，历史查询则包含。只把该日报覆盖的时间传给曲线。
export function reportWindow(d: DailyReport) {
  if (d.to - d.from > 1) return { from: d.from, to: d.to - 1 }
}
