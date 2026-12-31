import { CSSProperties, useMemo, useRef, useState } from 'react'
import { Link, useSearchParams } from 'react-router-dom'
import { Alert, Button, Card, Select, Skeleton, Switch, Tag, theme } from 'antd'
import { AreaChartOutlined, ArrowRightOutlined, BranchesOutlined, CalendarOutlined, LineChartOutlined, ReloadOutlined, ToolOutlined } from '@ant-design/icons'
import { eventWindow, historyLink, timeLabel } from './historyMetrics'
import { routeLink, routeState, states } from './routeMetrics'
import { operationFilters, operationParams, pathOptions, schedulingLink, sourceName, targetName } from './schedulingMetrics'
import {
  actions, OperationEvent, OperationRoute, OperationsData, OperationSelection, operationView,
  progressLabel, readOperations, reasons, stages,
} from './operationsMetrics'
import { useHistoryRequest } from './useHistory'
import { usePerformanceMode } from './usePerformanceMode'
import OperationPolicy from './OperationPolicy'
import OperationTable, { measurement } from './OperationTable'
import QualityReport from './QualityReport'
import './routeHealth.css'
import './operations.css'

type View = ReturnType<typeof operationView>
type Path = OperationRoute | OperationEvent

function Filters({ data, selection, onChange }: {
  data: OperationsData; selection: OperationSelection; onChange: (s: OperationSelection) => void
}) {
  const options = useMemo(() => pathOptions([...data.routes, ...data.events]), [data])
  const { source_id, group_id, target_id, transport } = selection
  const target = group_id ? String(group_id) + (target_id == null ? '' : '/' + target_id) : undefined
  return <div className="rh-filters">
    <Select aria-label="入口或上游" allowClear showSearch optionFilterProp="label" placeholder="全部入口 / 上游"
      value={source_id} options={options.entries} onChange={(id) => onChange({ ...selection, source_id: id })} />
    <Select aria-label="出口组或节点" allowClear showSearch optionFilterProp="label" placeholder="全部出口组 / 节点"
      value={target} options={options.exits} onChange={(key) => {
        const [group_id, target_id] = key?.split('/').map(Number) ?? []
        onChange({ source_id, group_id, target_id, transport })
      }} />
    <Select aria-label="承载协议" allowClear placeholder="全部承载" value={transport}
      options={['tcp', 'udp'].map((value) => ({ value, label: value.toUpperCase() }))}
      onChange={(transport) => onChange({ ...selection, transport })} />
    <Button type="link" disabled={!source_id && !group_id && !transport} onClick={() => onChange({})}>重置筛选</Button>
  </div>
}

function Identity({ row }: { row: Path }) {
  return <>
    <div className="rh-inline">
      <strong>{sourceName(row)}</strong><ArrowRightOutlined /><strong>{targetName(row)}</strong>
    </div>
    <small>{row.group_name} #{row.group_id} · {row.transport.toUpperCase()} 承载</small>
  </>
}

function Links({ row, now }: { row: Path; now?: number }) {
  const { source_id, group_id, node_id, transport } = row
  const target = { group_id, target_id: node_id, transport }
  const period = 'at' in row && now ? eventWindow(row.at, now) : undefined
  return <div className="op-links">
    <Link to={'/admin/services?node_id=' + source_id}>管理上游</Link>
    <Link to={routeLink(source_id, group_id, node_id)}>线路健康</Link>
    <Link to={schedulingLink({ source_id, ...target })}>全局调度</Link>
    {(!('at' in row) || period) && <Link to={historyLink(source_id, target, period)}>{period ? '回看曲线' : '历史监控'}</Link>}
  </div>
}

function Stage({ row: r }: { row: OperationRoute }) {
  const info = stages[r.stage]
  const label = progressLabel(r.stage)
  return <>
    <div className="rh-inline">
      <Tag color={info.color}>{info.label}</Tag>
      {r.reason !== 'none' && <span>{reasons[r.reason]}</span>}
    </div>
    {label && <>
      <small>{label} {r.progress_pct}%</small>
      <div className={'rh-meter op-' + r.stage} role="progressbar" aria-label={label} aria-valuenow={r.progress_pct}>
        <span style={{ width: r.progress_pct + '%' }} />
      </div>
    </>}
    {!!r.since && label && <small>{timeLabel(r.since, true, true)} 起</small>}
  </>
}

function Routes({ view, filtered }: { view: View; filtered: boolean }) {
  const [stage, setStage] = useState<OperationRoute['stage']>()
  const rows = stage ? view.routes.filter((r) => r.stage === stage) : view.routes
  const options = (Object.keys(stages) as OperationRoute['stage'][]).map((value) => ({
    value, label: stages[value].label + ' · ' + view.counts[value],
  }))
  return <Card className="op-card">
    <div className="op-head">
      <div className="rh-heading">
        <h3>线路运维状态</h3>
        <Select aria-label="运维状态" allowClear placeholder="全部状态" style={{ width: 145 }}
          value={stage} onChange={setStage} options={options} />
      </div>
      <div className="rh-caption">按 TCP、UDP 承载分别判断。目标倍率由面板计算，已生效倍率取自上游最近一次上报。仅新连接和新会话参与分流。</div>
    </div>
    <OperationTable key={stage || 'all'} name="线路运维状态" rows={rows}
      rowKey={(r) => [r.source_id, r.group_id, r.node_id, r.transport].join('/')}
      empty={filtered || stage ? '当前没有符合条件的线路' : <>暂无有效上报。请在<Link to="/admin/device_group">设备组管理</Link>中启用全局智能调度并接入上游。</>}
      columns={[
        { title: '上游 / 出口', width: '25%', render: (r) => <>
          <Identity row={r} /><small>上报于 {timeLabel(r.updated_at, false, true)}</small>
        </> },
        { title: '运维状态与进度', width: '21%', render: (r) => <Stage row={r} /> },
        { title: '线路质量', width: '18%', render: (r) => <>
          <span>{states[routeState(r.state)].label} · {measurement(r.latency_ms, ' ms')}</span>
          <small>握手失败 {measurement(r.failure_pct, '%')}</small>
          {r.transport === 'udp' && <small>UDP 丢包 {measurement(r.loss_pct, '%')}</small>}
        </> },
        { title: '出口占用率', width: '13%', render: (r) => <>
          <strong>{measurement(r.utilization_pct, '%')}</strong>
          {r.reason === 'congestion' && <small className="rh-warning">{r.stage === 'watch' ? '拥塞观察' : '持续拥塞分流'}</small>}
        </> },
        { title: '运维权重倍率', width: '15%', render: (r) => <>
          <strong>目标 {r.pct ? r.pct + '%' : '未启用'}</strong>
          <small>已生效 {r.applied_pct ? r.applied_pct + '%' : '未启用'}</small>
          <small>节点权重 {r.weight}</small>
        </> },
        { title: '查看', render: (r) => <Links row={r} /> },
      ]} />
  </Card>
}

function Events({ rows, now, filtered }: { rows: OperationEvent[]; now: number; filtered: boolean }) {
  return <Card className="op-card">
    <div className="op-head">
      <h3>动作记录</h3>
      <div className="rh-caption">最近 100 条记录中的可见动作，按时间倒序排列。回切和恢复记录保留触发降权的原因。</div>
    </div>
    <OperationTable name="动作记录" rows={rows} rowKey={(e) => e.id} size={6}
      empty={filtered ? '近期没有符合条件的动作' : '暂无降权或恢复记录'}
      columns={[
        { title: '上游 / 出口', width: '25%', render: (e) => <Identity row={e} /> },
        { title: '动作时间', width: '18%', render: (e) => <time>{timeLabel(e.at, true, true)}</time> },
        { title: '自动操作', render: (e) => <Tag color={actions[e.stage].color}>{actions[e.stage].label}</Tag> },
        { title: '原因', render: (e) => reasons[e.reason] },
        { title: '目标倍率变化', width: '17%', render: (e) => <strong>{e.previous_pct}% → {e.pct}%</strong> },
        { title: '查看', width: '9%', render: (e) => <Links row={e} now={now} /> },
      ]} />
  </Card>
}

export default function Operations() {
  const { token } = theme.useToken()
  const { intervals } = usePerformanceMode()
  const [auto, setAuto] = useState(true)
  const [params, setParams] = useSearchParams()
  const report = useRef<HTMLDivElement>(null)
  const { data, error, loading, refresh, reload } = useHistoryRequest('/admin/operations', readOperations, auto, intervals.routes)
  const selection = useMemo(() => operationFilters(params), [params])
  const filtered = !!(selection.source_id || selection.group_id || selection.transport)
  const view = useMemo(() => data && operationView(data, selection), [data, selection])
  return <div className="route-health operations" style={{
    '--rh-line': token.colorBorderSecondary, '--rh-tint': token.colorFillQuaternary,
    '--rh-caption': token.colorTextSecondary, '--rh-blue': token.colorPrimary,
    '--op-text': token.colorText, '--op-warning': token.colorWarning, '--op-error': token.colorErrorText,
  } as CSSProperties}>
    <Card className="rh-summary">
      <div className="rh-heading">
        <div className="rh-inline">
          <h2>智能运维</h2>
          <Button type="link" icon={<CalendarOutlined />} onClick={() => report.current?.scrollIntoView()}>质量日报</Button>
        </div>
        <div className="rh-controls">
          {data && <span className="rh-caption">{data.updated_at ? '更新于 ' + timeLabel(data.updated_at, false, true) : '等待首次采样'}</span>}
          <label className="rh-inline"><Switch aria-label="自动刷新" checked={auto} size="small"
            onChange={(on) => { setAuto(on); if (on) void refresh() }} />每 {intervals.routes / 1000} 秒刷新</label>
          <Button icon={<ReloadOutlined spin={loading} />} disabled={loading} onClick={refresh}>刷新</Button>
        </div>
      </div>
      {data && view && <>
        <div className="rh-stats">
          <div><span>参与运维 / 全部承载</span><strong>{view.routes.length - view.counts.inactive} <small>/ {view.routes.length}</small></strong></div>
          <div><span>异常观察中</span><strong>{view.counts.watch}</strong></div>
          <div><span>已降权</span><strong style={{ color: view.counts.reduced ? token.colorErrorText : undefined }}>{view.counts.reduced}</strong></div>
          <div><span>渐进回切中</span><strong style={{ color: view.counts.recovering ? token.colorPrimaryText : undefined }}>{view.counts.recovering}</strong></div>
        </div>
        <Filters data={data} selection={selection} onChange={(s) => setParams(operationParams(s), { replace: true })} />
        {filtered && <div className="rh-caption">筛选仅影响承载统计、线路状态和动作记录，策略范围与日报不变。</div>}
      </>}
    </Card>
    {error && <Alert showIcon type="error" message={'运维数据刷新失败 · ' + error}
      description={data ? '以下为上次获取的数据，请刷新确认最新状态。' : '请检查面板连接和版本。'}
      action={<Button size="small" onClick={refresh} disabled={loading}>重试</Button>} />}
    {!data && loading && <Card><Skeleton active /></Card>}
    {data && view && <>
      <Card className="rh-summary"><OperationPolicy policy={data.policy} groups={data.groups} reload={reload} /></Card>
      <Routes key={'routes' + params} view={view} filtered={filtered} />
      <Events key={'events' + params} rows={view.events} now={data.now} filtered={filtered} />
    </>}
    <div ref={report}><QualityReport /></div>
    <div className="rh-footer">
      <div className="rh-controls">
        <Link to="/admin/services"><ToolOutlined /> 节点管理</Link>
        <Link to={schedulingLink(selection)}><BranchesOutlined /> 全局智能调度</Link>
        <Link to="/admin/routes"><LineChartOutlined /> 线路健康</Link>
        <Link to="/admin/history"><AreaChartOutlined /> 历史监控</Link>
      </div>
    </div>
  </div>
}
