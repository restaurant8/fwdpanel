import { CSSProperties, useEffect, useState } from 'react'
import { Alert, Button, Card, Empty, Pagination, Segmented, Select, Skeleton, Tag, theme } from 'antd'
import { ArrowRightOutlined, LineChartOutlined, ReloadOutlined } from '@ant-design/icons'
import { api } from '../../api'
import { errMsg } from '../../util'
import { month, timeLabel } from './historyMetrics'
import {
  durationText, hasIncidentLine, Incident, incidentBadge, IncidentPage, incidentParams, incidentPeaks,
  IncidentSelection, incidentWindow, pageSize, Scope, Status,
} from './incidents'
import './incidents.css'

interface Props extends IncidentSelection {
  refresh?: number
  onInspect?: (sourceId: number, groupId: number, targetId: number, transport: string, at?: number) => void
}

const statuses = [
  { value: 'all', label: '全部状态' },
  { value: 'open', label: '未恢复' },
  { value: 'closed', label: '已恢复' },
]
const periods = [{ value: 'chart', label: '跟随曲线时段' }, { value: 'recent', label: '最近 90 天' }]

function IncidentRow({ event: e, now, onInspect }: { event: Incident; now: number; onInspect: Props['onInspect'] }) {
  const route = e.kind === 'route'
  const badge = incidentBadge(e)
  const peaks = incidentPeaks(e)
  return <li className="inc-row">
    <div className="inc-name">
      <div>
        <strong>{e.node_name || '节点'} #{e.node_id}</strong>
        {route && <> <ArrowRightOutlined /> <strong>{e.target_id ? (e.target_name || '出口') + ' #' + e.target_id : '固定地址'}</strong></>}
      </div>
      <div className="inc-detail">
        <Tag bordered={false} color={route && e.backup ? 'purple' : 'default'}>
          {route ? (e.backup ? '备用 ' : '主用 ') + e.transport.toUpperCase() : '节点离线'}
        </Tag>
        <span>{e.source_group_name} #{e.source_group_id}{route && <> → {e.group_name} #{e.group_id}</>}</span>
      </div>
    </div>
    <div className="inc-status">
      <Tag color={badge.color}>{badge.label}</Tag>
      <div className="inc-detail">{e.stale ? '截至上次观测 ' : '持续 '}{durationText(e.duration_sec)}</div>
    </div>
    <div className="inc-reason">
      {e.reason}
      {!!peaks.length && <div className="inc-detail">峰值 · {peaks.join(' · ')}</div>}
    </div>
    <div className="inc-times">
      <div>开始 <time>{timeLabel(e.started_at, true, true)}</time></div>
      <div>最近异常 <time>{timeLabel(e.last_seen_at, true, true)}</time></div>
      {e.ended_at > 0 && <div>恢复 <time>{timeLabel(e.ended_at, true, true)}</time></div>}
    </div>
    {onInspect && (e.started_at < now - month
      ? <span className="inc-detail inc-expired" title="故障开始时间已超出 30 天的曲线保留期">曲线已过期</span>
      : <Button size="small" type="link" icon={<LineChartOutlined />}
        onClick={() => onInspect(e.node_id, e.group_id, e.target_id, e.transport, e.started_at)}>回看曲线</Button>)}
  </li>
}

export default function IncidentList(props: Props) {
  const { token } = theme.useToken()
  const { nodeId, onInspect, refresh = 0 } = props
  const [recentUntil, setRecentUntil] = useState(0)
  const window = incidentWindow(props, recentUntil && Math.max(refresh, recentUntil))
  const { from, to } = window
  const [selected, setSelected] = useState<Scope>('all')
  const [status, setStatus] = useState<Status>('all')
  const [cursor, setCursor] = useState({ filter: '', page: 1 })
  const [result, setResult] = useState<{ filter: string; to: number; data: IncidentPage; received: number }>()
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(false)
  const [retry, setRetry] = useState(0)
  const hasLine = hasIncidentLine(props)
  const scopes = [
    { value: 'all', label: '全部节点和线路' },
    { value: 'nodes', label: '仅节点离线' },
    { value: 'routes', label: '仅线路异常' },
    ...(nodeId ? [{ value: 'source', label: '当前节点及其线路' }] : []),
    ...(hasLine ? [{ value: 'line', label: '仅当前线路' }] : []),
  ]
  const scope = scopes.some((o) => o.value === selected) ? selected : 'all'
  // 相对时间窗口每次刷新都会向前移动。只在选择或窗口长度变化时重置分页。
  const filter = incidentParams({ ...props, from: 0, to: to - from }, scope, status, 1).toString()
  const page = cursor.filter === filter ? cursor.page : 1
  const query = incidentParams(window, scope, status, page).toString()
  const data = result?.filter === filter && result.data.page === page && Math.abs(result.to - to) <= 30 ? result.data : undefined
  const panelNow = () => result ? Math.max(refresh, result.data.now + Math.floor((performance.now() - result.received) / 1000)) : refresh
  const reload = () => {
    if (recentUntil) setRecentUntil(panelNow())
    setRetry((n) => n + 1)
  }
  useEffect(() => {
    if (!to || from > to) return
    const controller = new AbortController()
    const timeout = setTimeout(() => controller.abort(), 12000)
    let current = true
    setLoading(true)
    setError('')
    api<IncidentPage>('GET', '/admin/incidents?' + query, undefined, controller.signal).then((data) => {
      if (!current) return
      if (!Array.isArray(data?.incidents) || !data.now || !Number.isInteger(data.total) || data.page !== page || data.page_size !== pageSize) {
        throw new Error('无法识别事件数据，请检查面板版本。')
      }
      const lastPage = Math.max(1, Math.ceil(data.total / pageSize))
      if (page > lastPage) setCursor({ filter, page: lastPage })
      else setResult({ filter, to, data, received: performance.now() })
    }).catch((e) => {
      if (current) setError(controller.signal.aborted ? '请求超时' : errMsg(e))
    }).finally(() => {
      clearTimeout(timeout)
      if (current) setLoading(false)
    })
    return () => {
      current = false
      clearTimeout(timeout)
      controller.abort()
    }
  }, [query, filter, page, from, to, refresh, retry])

  return <Card className="incidents" styles={{ body: { padding: 0 } }} style={{
    '--inc-line': token.colorBorderSecondary, '--inc-caption': token.colorTextSecondary, '--inc-row': token.colorFillQuaternary,
  } as CSSProperties}>
    <div className="inc-heading">
      <div className="inc-title">
        <h3>故障事件</h3>
        {data && <span className="inc-detail">共 {data.total} 条</span>}
        <Segmented aria-label="事件时段" className="inc-period" options={periods} disabled={!refresh && !result}
          value={recentUntil ? 'recent' : 'chart'} onChange={(value) => setRecentUntil(value === 'recent' ? panelNow() : 0)} />
      </div>
      <div className="inc-controls">
        <Select aria-label="事件范围" options={scopes} value={scope} onChange={setSelected} />
        <Select aria-label="事件状态" options={statuses} value={status} onChange={setStatus} />
        <Button aria-label="刷新事件" title="刷新事件" icon={<ReloadOutlined spin={loading} />} disabled={loading || !to} onClick={reload} />
      </div>
    </div>
    {error && <Alert type="error" showIcon message={'故障事件加载失败 · ' + error}
      description={data ? '当前显示上次成功获取的事件。' : undefined} action={<Button size="small" onClick={reload}>重试</Button>} />}
    {!data && !error && <div className="inc-loading"><Skeleton active paragraph={{ rows: 2 }} /></div>}
    {data && (data.incidents.length ? <>
      <ul className="inc-list">
        {data.incidents.map((e) => <IncidentRow key={e.id} event={e} now={data.now} onInspect={onInspect} />)}
      </ul>
      {data.incidents.some((e) => e.stale) && <div className="inc-note">
        待确认的事件缺少最新观测，时长仅计至上次异常。收到恢复上报后才会结束。
      </div>}
      {data.total > pageSize && <div className="inc-page">
        <Pagination responsive showSizeChanger={false} current={page} pageSize={pageSize} total={data.total}
          onChange={(page) => setCursor({ filter, page })} />
      </div>}
    </> : <Empty image={Empty.PRESENTED_IMAGE_SIMPLE}
      description={(recentUntil ? '最近 90 天' : '所选时段') + '内没有符合条件的故障事件'} />)}
  </Card>
}
