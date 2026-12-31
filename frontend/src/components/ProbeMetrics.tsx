import type { StatusGroup, StatusNode } from '../api'
import { fmtRate } from '../util'

export const validMetric = (v: unknown): v is number => typeof v === 'number' && Number.isFinite(v) && v >= 0

export function network(n: StatusNode) {
  return n.online && n.status?.available?.network !== false ? n.status : null
}

export function ProbeState({ online }: { online: boolean }) {
  return <span className={'probe-state ' + (online ? 'is-online' : 'is-offline')}>{online ? '在线' : '离线'}</span>
}

export function ProbeRate({ up, value, label }: { up: boolean; value?: number; label?: boolean }) {
  if (!label && !validMetric(value)) return <>—</>
  const direction = up ? '上行' : '下行'
  return <span className={'probe-rate ' + (up ? 'probe-up' : 'probe-down')}>
    <span className="probe-direction" aria-label={direction}>{up ? '↑' : '↓'}{label && direction}</span>
    {validMetric(value) ? <><strong>{fmtRate(value, '')}</strong><small>Mbps</small></> : '—'}
  </span>
}

export function ProbeGroupHeading({ group, showId }: { group: StatusGroup; showId?: boolean }) {
  const online = group.nodes.filter(n => n.online)
  const offline = group.nodes.length - online.length
  const total = (field: 'net_tx' | 'net_rx') => {
    const values = online.map(n => network(n)?.[field]).filter(validMetric)
    return values.length ? values.reduce((sum, v) => sum + v, 0) : undefined
  }
  return <div className="probe-heading">
    <div className="probe-group-title">
      <h3>{group.name}</h3>
      {showId && <span className="probe-group-id">ID {group.id}</span>}
      <span className="probe-online-count">在线 <strong>{online.length}/{group.nodes.length}</strong></span>
      {offline > 0 && <span className="probe-offline-count">离线 {offline}</span>}
    </div>
    <div className="probe-totals">
      <ProbeRate up value={total('net_tx')} label />
      <ProbeRate up={false} value={total('net_rx')} label />
    </div>
  </div>
}

export function ProbeMeter({ label, used, total }: { label: string; used?: number; total?: number }) {
  if (!validMetric(used) || !validMetric(total) || !total || used > total) return <>—</>
  const pct = Math.round(used / total * 1000) / 10
  // 仅用于突出显示，不参与告警和调度。
  const level = pct >= 90 ? 'critical' : pct >= 80 ? 'warning' : 'normal'
  return <span role="meter" aria-label={label} aria-valuenow={pct} aria-valuemin={0} aria-valuemax={100}
    className="probe-meter" data-level={level}>
    <span className="probe-percent">{pct.toFixed(1)}%</span>
    <span className="probe-track"><span style={{ width: pct + '%' }} /></span>
  </span>
}
