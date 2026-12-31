export interface Incident {
  id: number; kind: 'node' | 'route'; status: 'open' | 'closed'; stale: boolean
  node_id: number; node_name: string; source_group_id: number; source_group_name: string
  group_id: number; group_name: string; target_id: number; target_name: string
  transport: string; backup: boolean; state: string; severity: string; reason: string
  started_at: number; last_seen_at: number; ended_at: number; duration_sec: number
  peak_failures: number | null; peak_latency_ms: number | null
  peak_failure_pct: number | null; peak_loss_pct: number | null
}

export interface IncidentPage {
  now: number; page: number; page_size: number; total: number; incidents: Incident[]
}

export interface IncidentSelection {
  from: number; to: number; nodeId?: number; groupId?: number; targetId?: number; transport?: string
}
export type Scope = 'all' | 'nodes' | 'routes' | 'source' | 'line'
export type Status = 'all' | 'open' | 'closed'
export const pageSize = 10

// 查看全部保留记录时，以面板当前时间为终点，不受图表固定时段或浏览器时钟偏差影响。
export function incidentWindow(s: IncidentSelection, recentUntil?: number): IncidentSelection {
  if (!recentUntil) return s
  return { ...s, from: Math.max(0, recentUntil - 90 * 86400), to: recentUntil }
}

export function hasIncidentLine(s: IncidentSelection) {
  return !!s.nodeId && !!s.groupId && s.targetId != null && (s.transport === 'tcp' || s.transport === 'udp')
}

export function incidentParams(s: IncidentSelection, scope: Scope, status: Status, page: number) {
  const p = new URLSearchParams({
    from: String(s.from), to: String(s.to), status, page: String(page), page_size: String(pageSize),
  })
  if (scope === 'nodes' || scope === 'routes') p.set('kind', scope === 'nodes' ? 'node' : 'route')
  if ((scope === 'source' || scope === 'line') && s.nodeId) p.set('node_id', String(s.nodeId))
  if (scope === 'line' && hasIncidentLine(s)) {
    p.set('group_id', String(s.groupId))
    p.set('target_id', String(s.targetId))
    p.set('transport', String(s.transport))
  }
  return p
}

export function durationText(seconds: number) {
  if (!Number.isFinite(seconds) || seconds < 0) return '—'
  const parts = []
  if (seconds >= 86400) parts.push(Math.floor(seconds / 86400) + ' 天')
  if (seconds >= 3600) parts.push(Math.floor(seconds / 3600) % 24 + ' 小时')
  if (seconds >= 60) parts.push(Math.floor(seconds / 60) % 60 + ' 分')
  parts.push(Math.floor(seconds) % 60 + ' 秒')
  return parts.join(' ')
}

export function incidentBadge(e: Incident) {
  if (e.status === 'closed') return { label: '已恢复', color: 'success' }
  if (e.stale) return { label: '待确认', color: 'default' }
  switch (e.state) {
    case 'offline': return { label: '离线', color: 'error' }
    case 'down': return { label: '故障', color: 'error' }
    case 'degraded': return { label: '质量下降', color: 'warning' }
    case 'recovering': return { label: '恢复中', color: 'processing' }
    default: return { label: '待确认', color: 'default' }
  }
}

export function incidentPeaks(e: Incident) {
  if (e.kind !== 'route') return []
  const parts: string[] = []
  const add = (name: string, value: number | null, unit: string, max = Infinity) => {
    if (value != null && Number.isFinite(value) && value >= 0 && value <= max) parts.push(name + ' ' + value + unit)
  }
  if (e.peak_failures) add('连续失败', e.peak_failures, ' 次')
  if (e.peak_latency_ms) add('延迟', e.peak_latency_ms, ' ms')
  add('握手失败率', e.peak_failure_pct, '%', 100)
  if (e.transport === 'udp') add('回包丢失率', e.peak_loss_pct, '%', 100)
  return parts
}
