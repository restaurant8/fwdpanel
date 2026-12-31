import { CSSProperties, useEffect, useMemo, useState } from 'react'
import { Link, useSearchParams } from 'react-router-dom'
import { Alert, Button, Card, Empty, Modal, Pagination, Select, Skeleton, Switch, Tag, theme } from 'antd'
import {
  ApiOutlined, AreaChartOutlined, CloudServerOutlined, ControlOutlined, LineChartOutlined,
  QuestionCircleOutlined, ReloadOutlined,
} from '@ant-design/icons'
import { scheduleName } from '../../components/schedules'
import { MBPS } from '../../util'
import { historyLink, timeLabel } from './historyMetrics'
import { routeLink } from './routeMetrics'
import { useHistoryRequest } from './useHistory'
import { usePerformanceMode } from './usePerformanceMode'
import {
  exitKey, ExitLoad, expiresIn, operationsLink, pressure, readScheduling, scheduleOptions, scheduleParams, schedulingFilters,
  schedulingView, Selection, Snapshot, sourceName, targetName, trendPlot,
} from './schedulingMetrics'
import Decisions from './SchedulingDecisions'
import './routeHealth.css'
import './scheduling.css'

const number = new Intl.NumberFormat('zh-CN', { maximumFractionDigits: 2 })
const amount = (v: number) => v > 0 && v < 0.01 ? '<0.01' : number.format(v)
const rate = (v: number) => amount(v / MBPS)
const pageSize = 6

function Guide({ onClose }: { onClose: () => void }) {
  return <Modal open title="全局智能调度如何选路" width={580} onCancel={onClose} footer={null}>
    <p><b>启用策略</b>　在设备组管理中打开出口组的高级设置，选择「全局智能调度」。只影响新连接和新会话，已有连接保持原线路。</p>
    <p><b>共享负载</b>　面板合计各入口和链式上游通过 TCP 与 UDP 使用的出口带宽和活跃数。其他策略的流量同样占用带宽。选路时，节点使用本机实时负载，再加上其他入口的合计值。</p>
    <p><b>带宽估算</b>　手动标定优先。近 15 分钟内至少有 6 次吞吐达到 0.25 Mbps 时，面板取这些样本的第 95 百分位数，再加 25% 余量，最低估为 1 Mbps。估算只供调度参考，不限速。</p>
    <p><b>拥塞预测</b>　每 5 秒采样，连续 3 次观测后按较小的增长量预留未来 10 秒的用量，最多预留当前吞吐的一倍。预计用量达到容量的 80% 时预警，当前用量达到 90% 时标为拥塞。预留会提高繁忙出口的成本，引导新连接提前分流。</p>
    <p><b>历史风险</b>　近 15 分钟的线路健康、时延、抖动、握手失败和丢包会影响对应上游的选路成本。加权为零也可能是缺少有效质量样本。</p>
    <p><b>智能运维</b>　启用后，线路异常或持续拥塞时可按承载协议临时降低权重，稳定后逐步恢复。可在决策详情对比实际应用的权重倍率。</p>
    <p><b>回退</b>　同组全局数据不完整或已过期时，节点按本地智能策略选路。没有独立容量的出口可参考组内最小已知容量。全组都未知时按权重、活跃数和实测吞吐分摊负载。</p>
  </Modal>
}

function Trend({ exit, updated }: { exit: ExitLoad; updated: number }) {
  const { peak, points, path, currentY, forecastY } = trendPlot(exit, updated)
  if (!points.length) return <span className="rh-caption">等待吞吐采样</span>
  const label = '近 2 分钟峰值 ' + rate(peak) + ' Mbps，' + points.length + ' 个样本'
  return <div className="sc-trend" title={label}>
    <svg role="img" aria-label={label} viewBox="0 0 156 38" preserveAspectRatio="none">
      <path d="M0 34H156 M140 1V36" fill="none" stroke="var(--rh-line)" />
      <path d={path} stroke="var(--rh-blue)" strokeWidth="1.8" fill="none" strokeLinejoin="round" />
      {points.map(({ x, y }, i) => <circle key={i} cx={x} cy={y} r="1.1" fill="var(--rh-blue)" />)}
      {forecastY != null && <>
        <path d={'M140 ' + currentY + 'L152 ' + forecastY} stroke="var(--sc-warn)" strokeWidth="2" strokeDasharray="3 2" />
        <circle cx="152" cy={forecastY} r="2.3" fill="var(--sc-warn)" />
      </>}
    </svg>
    <small>近 2 分钟峰值 {rate(peak)} Mbps</small>
  </div>
}

function Sources({ exit: e, selected }: { exit: ExitLoad; selected?: number }) {
  const [expanded, setExpanded] = useState(false)
  const rows = selected ? [...e.sources.filter((s) => s.source_id === selected), ...e.sources.filter((s) => s.source_id !== selected)] : e.sources
  return <div className="sc-sources">
    {rows.slice(0, expanded ? undefined : 2).map((s) => <div key={s.source_id} className="sc-source">
      <Link title="查看该入口到出口的线路健康" to={routeLink(s.source_id, e.group_id, e.node_id)}>
        <LineChartOutlined /> {sourceName(s)}
      </Link>
      <span>{rate(s.rate_bps)} Mbps · {s.active} 活跃</span>
      <span>历史风险加权 +{amount(s.risk_pct)}%</span>
      <span>{scheduleName(s.schedule)}{!s.global_capable && ' · 不支持全局'}</span>
      <time>{timeLabel(s.updated_at, false, true)} 上报</time>
    </div>)}
    {rows.length > 2 && <Button size="small" type="link" aria-expanded={expanded} onClick={() => setExpanded(!expanded)}>
      {expanded ? '收起入口' : '查看全部 ' + rows.length + ' 个入口'}
    </Button>}
  </div>
}

function ExitRow({ exit: e, updated, selected }: { exit: ExitLoad; updated: number; selected?: number }) {
  const state = pressure[e.state]
  const capacity = e.capacity_mbps || e.estimated_mbps
  const current = e.rate_bps / MBPS
  const expected = (e.rate_bps + e.reserve_bps) / MBPS
  const used = capacity > 0 ? current * 100 / capacity : 0
  const projected = capacity > 0 ? expected * 100 / capacity : 0
  return <li className="sc-exit">
    <div className="sc-load">
      <div className="sc-target">
        <div className="rh-inline"><strong>{targetName(e)}</strong><Tag color={state.color}>{state.label}</Tag></div>
        <small>{e.group_name} #{e.group_id} · {e.sources.length} 个入口</small>
        <small><Link to={routeLink(undefined, e.group_id, e.node_id)}>线路健康</Link>
          {e.node_id > 0 && <>　<Link to={historyLink(e.node_id)}>节点历史</Link></>}
          {'　'}<Link to={operationsLink({ source_id: selected, group_id: e.group_id, target_id: e.node_id })}>智能运维</Link>
        </small>
      </div>
      <div>
        <small>当前吞吐</small>
        <strong>{amount(current)} Mbps</strong>
        <small>{number.format(e.active)} 活跃</small>
      </div>
      <Trend exit={e} updated={updated} />
      <div>
        <small>未来 10 秒预留</small>
        <strong>{e.trend_ready ? '+' + rate(e.reserve_bps) + ' Mbps' : '等待连续采样'}</strong>
        <small>{e.trend_ready ? '预计合计 ' + amount(expected) + ' Mbps' : '需 3 次连续采样'}</small>
      </div>
      <div>
        <small>{e.capacity_mbps ? '标定容量' : '估算容量'}</small>
        <strong>{capacity ? amount(capacity) + ' Mbps' : '样本不足'}</strong>
        <small>{e.estimated_mbps > 0 && e.capacity_mbps > 0
          ? '估算 ' + amount(e.estimated_mbps) + ' Mbps' : '近 15 分钟 ' + e.samples + ' 个样本'}</small>
      </div>
      <div className="sc-available">
        <small>{e.trend_ready ? '预留后可用' : '当前可用'}</small>
        <strong>{e.available_mbps < 0 ? '—' : amount(e.available_mbps) + ' Mbps'}</strong>
        {capacity > 0 ? <>
          <div className="sc-meter" aria-hidden="true">
            <span style={{ width: Math.min(100, used) + '%' }} />
            <span style={{ width: Math.min(100, projected) - Math.min(100, used) + '%' }} />
          </div>
          <small>占用 {amount(used)}%{e.trend_ready && ' → ' + amount(projected) + '%'}</small>
        </> : <small>等待容量标定或估算</small>}
      </div>
    </div>
    <Sources exit={e} selected={selected} />
  </li>
}

function Filters({ data, selection, onChange }: { data: Snapshot; selection: Selection; onChange: (s: Selection) => void }) {
  const options = useMemo(() => scheduleOptions(data), [data])
  const { source_id, group_id, target_id } = selection
  const target = group_id ? String(group_id) + (target_id == null ? '' : '/' + target_id) : undefined
  return <>
    <div className="rh-filters sc-filters">
      <Select aria-label="入口或上游" allowClear showSearch optionFilterProp="label" placeholder="全部入口 / 上游"
        value={source_id} options={options.entries} onChange={(source_id) => onChange({ ...selection, source_id })} />
      <Select aria-label="出口组或节点" allowClear showSearch optionFilterProp="label" placeholder="全部出口组 / 节点"
        value={target} options={options.exits} onChange={(key) => {
          const [group_id, target_id] = key?.split('/').map(Number) ?? []
          onChange({ source_id, group_id, target_id })
        }} />
      <Button type="link" disabled={!source_id && !group_id} onClick={() => onChange({})}>重置筛选</Button>
    </div>
    {source_id && <div className="rh-caption">只显示与所选入口关联的出口和决策。出口总负载包含所有入口。</div>}
  </>
}

function Summary({ data, view, selection, onChange }: {
  data: Snapshot; view: ReturnType<typeof schedulingView>; selection: Selection; onChange: (s: Selection) => void
}) {
  const { exits, sources, enabled, rate: total, warning, congested } = view
  const filtered = !!(selection.source_id || selection.group_id)
  const empty = !data.exits.length && !data.decisions.length
  return <>
    {exits.length > 0 && <div className="rh-stats">
      <div><span>启用全局的上游</span><strong>{enabled} <small>/ {sources}</small></strong></div>
      <div><span>出口数量</span><strong>{exits.length}</strong></div>
      <div><span>合计吞吐</span><strong>{rate(total)} <small>Mbps</small></strong></div>
      <div><span>预警 / 拥塞</span><strong>
        <b style={{ color: warning ? 'var(--sc-warn)' : undefined }}>{warning}</b> / <b style={{ color: congested ? 'var(--rh-bad)' : undefined }}>{congested}</b>
      </strong></div>
    </div>}
    {(!empty || filtered) && <Filters data={data} selection={selection} onChange={onChange} />}
    {empty && !filtered && <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="还没有出口负载或调度决策">
      在<Link to="/admin/device_group">设备组管理</Link>中为出口组选择「全局智能调度」，接入节点并建立新的转发连接。
    </Empty>}
    {!!exits.length && !enabled && <div className="sc-notice">
      当前尚无上游启用全局策略。请在<Link to="/admin/device_group">出口组高级设置</Link>中启用全局智能调度，并确认上游节点已更新。
    </div>}
  </>
}

function Loads({ exits, updated, selection }: { exits: ExitLoad[]; updated: number; selection: Selection }) {
  const [page, setPage] = useState(1)
  const current = Math.min(page, Math.max(1, Math.ceil(exits.length / pageSize)))
  const filtered = !!(selection.source_id || selection.group_id)
  return <Card className="sc-card">
    <div className="sc-heading">
      <div>
        <h3>跨入口负载与拥塞预测</h3>
        <div className="rh-caption">全局策略将预计增长计入负载，提前分流新连接。预计占用达 80% 时预警，当前占用达 90% 时标为拥塞。</div>
      </div>
      <div className="sc-key"><span>实际吞吐</span><span>增长预留</span></div>
    </div>
    {exits.length ? <>
      <ul className="sc-list">{exits.slice((current - 1) * pageSize, current * pageSize).map((e) =>
        <ExitRow key={exitKey(e)} exit={e} updated={updated} selected={selection.source_id} />)}</ul>
      {exits.length > pageSize && <Pagination className="sc-pages" responsive showSizeChanger={false} total={exits.length}
        current={current} pageSize={pageSize} onChange={setPage} />}
    </> : <Empty image={Empty.PRESENTED_IMAGE_SIMPLE}
      description={filtered ? '当前没有符合筛选条件的出口上报' : '尚无有效负载上报，请检查节点连接'} />}
  </Card>
}

export default function Scheduling() {
  const { token } = theme.useToken()
  const [guide, setGuide] = useState(false)
  const { intervals } = usePerformanceMode()
  const [auto, setAuto] = useState(true)
  const [params, setParams] = useSearchParams()
  const { data, error, loading, refresh } = useHistoryRequest('/admin/scheduling', readScheduling, auto, intervals.routes)
  const selection = useMemo(() => schedulingFilters(params), [params])
  const view = useMemo(() => data && schedulingView(data, selection), [data, selection])
  const filtered = !!(selection.source_id || selection.group_id)
  const [expired, setExpired] = useState<Snapshot>()
  // 与面板时钟对齐。暂停刷新或网络中断时，按最早上报的失效时间提示。
  useEffect(() => {
    if (!data?.exits.length) return
    const timer = setTimeout(() => setExpired(data), expiresIn(data) * 1000)
    return () => clearTimeout(timer)
  }, [data])
  return <div className="route-health scheduling" style={{
    '--rh-line': token.colorBorderSecondary, '--rh-tint': token.colorFillQuaternary,
    '--rh-caption': token.colorTextSecondary, '--rh-blue': token.colorPrimary,
    '--sc-warn': token.colorWarningText, '--rh-bad': token.colorErrorText,
  } as CSSProperties}>
    <Card className="rh-summary sc-head">
      <div className="rh-heading">
        <div className="rh-inline">
          <h2>全局智能调度</h2>
          <Button type="text" size="small" icon={<QuestionCircleOutlined />} onClick={() => setGuide(true)}>调度说明</Button>
        </div>
        <div className="rh-controls">
          {data && <span className="rh-caption">更新于 {timeLabel(data.updated_at || data.now, false, true)}</span>}
          <label className="rh-inline"><Switch aria-label="自动刷新" checked={auto} size="small"
            onChange={(on) => { setAuto(on); if (on) void refresh() }} />每 {intervals.routes / 1000} 秒刷新</label>
          <Button icon={<ReloadOutlined spin={loading} />} disabled={loading} onClick={() => void refresh()}>刷新</Button>
        </div>
      </div>
      {data && view && <Summary data={data} view={view} selection={selection}
        onChange={(s) => setParams(scheduleParams(s), { replace: true })} />}
    </Card>
    {error && <Alert showIcon type="error" message={'调度数据刷新失败 · ' + error}
      description={data ? '当前显示上次成功获取的数据。' : '请检查面板连接后重试。'}
      action={<Button size="small" disabled={loading} onClick={refresh}>重试</Button>} />}
    {data && expired === data && <Alert showIcon type="warning" message="部分上报已过期，以下负载与预测仅供回看。请刷新获取当前数据。" />}
    {!data && loading && <Card><Skeleton active /></Card>}
    {data && view && (filtered || data.exits.length > 0 || data.decisions.length > 0) && <>
      <Loads key={'loads' + params} exits={view.exits} updated={data.updated_at} selection={selection} />
      <Decisions key={'decisions' + params} decisions={view.decisions} now={data.now} filtered={filtered} />
    </>}
    <div className="rh-footer">
      <div className="rh-controls">
        <Link to="/admin/routes"><LineChartOutlined /> 线路健康</Link>
        <Link to={operationsLink(selection)}><ControlOutlined /> 智能运维</Link>
        <Link to="/admin/history"><AreaChartOutlined /> 历史监控</Link>
        <Link to="/tz2"><ApiOutlined /> 节点状态</Link>
        <Link to="/admin/device_group"><CloudServerOutlined /> 设备组管理</Link>
      </div>
    </div>
    {guide && <Guide onClose={() => setGuide(false)} />}
  </div>
}
