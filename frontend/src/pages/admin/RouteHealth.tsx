import { CSSProperties, useMemo, useState } from 'react'
import { Link, useSearchParams } from 'react-router-dom'
import { Alert, Badge, Button, Card, Empty, Modal, Pagination, Select, Skeleton, Switch, Tag, theme } from 'antd'
import { ApiOutlined, AreaChartOutlined, BranchesOutlined, CloudServerOutlined, ControlOutlined, QuestionCircleOutlined, ReloadOutlined } from '@ant-design/icons'
import { scheduleName } from '../../components/schedules'
import { MBPS } from '../../util'
import {
  ageText, exitName, filterOptions, Filters, pageGroups, reportStatus, RouteMetric,
  routeFilters, routeParams, RouteSource, routeState, routeView, staleAfter, states, udpLoss,
} from './routeMetrics'
import { useRouteSnapshot } from './useRouteSnapshot'
import { historyLink } from './historyMetrics'
import { operationsLink, schedulingLink } from './schedulingMetrics'
import './routeHealth.css'

const statuses = [
  { value: 'all', label: '全部状态' },
  { value: 'abnormal', label: '仅看异常' },
  { value: 'missing', label: '上报异常' },
  ...Object.entries(states).map(([value, { label }]) => ({ value, label })),
]
const headers = ['出口线路', '状态 / 健康分', '延迟 / 抖动', '握手失败率', 'UDP 回包丢失率', '活跃负载', '业务吞吐']
const formatTime = (t: number) => new Date(t * 1000).toLocaleTimeString('zh-CN', { hour12: false })
const number = new Intl.NumberFormat('zh-CN', { maximumFractionDigits: 2 })
const rate = (bps: number) => bps > 0 && bps / MBPS < 0.01 ? '<0.01' : number.format(bps / MBPS)

function RouteLine({ r, sourceId, now, stale }: { r: RouteMetric; sourceId: number; now: number; stale: boolean }) {
  const state = routeState(r.state)
  const info = states[state]
  const retry = r.retry_at - now
  const loss = udpLoss(r, now)
  const usage = r.capacity_mbps ? r.rate_bps / MBPS / r.capacity_mbps * 100 : 0
  return (
    <div className={'rh-grid rh-line ' + (r.transport === 'udp' ? 'rh-udp' : 'rh-tcp')}>
      <div className="rh-identity">
        <div className="rh-inline">
          <strong>{exitName(r)}{r.node_id > 0 && ` #${r.node_id}`}</strong>
          <Tag bordered={false} color={r.backup ? 'purple' : 'default'}>{r.backup ? '备用' : '主用'} · {r.transport.toUpperCase()}</Tag>
        </div>
        <small>{r.group_name} #{r.group_id} · {scheduleName(r.schedule)} · 权重 {r.weight}</small>
        {r.schedule === 'global' && !!r.ops_pct && <small>{stale && '上次'}运维权重倍率 {r.ops_pct}%</small>}
        <div className="rh-inline rh-history">
          <Link to={historyLink(sourceId, { group_id: r.group_id, target_id: r.node_id, transport: r.transport })}>
            <AreaChartOutlined /> 历史曲线
          </Link>
          <Link to={schedulingLink({ source_id: sourceId, group_id: r.group_id, target_id: r.node_id })}>
            <BranchesOutlined /> 调度详情
          </Link>
          {r.schedule === 'global' && <Link to={operationsLink({ source_id: sourceId, group_id: r.group_id, target_id: r.node_id, transport: r.transport })}>
            <ControlOutlined /> 智能运维
          </Link>}
        </div>
      </div>
      <div>
        <div className="rh-inline">
          <Tag color={stale ? 'default' : info.color}>{stale && '上次'}{info.label}</Tag>
          {state !== 'unknown' && <strong>{r.score} 分</strong>}
        </div>
        {!stale && r.retry_at > 0 && <small className="rh-warning">{retry > 0 ? `${retry} 秒后重试` : '等待恢复确认'}</small>}
        {r.consecutive_failures > 0 && <small>连续失败 {r.consecutive_failures} 次</small>}
      </div>
      <div>
        <small className="rh-mobile">{headers[2]}</small>
        <strong>{r.latency_ms > 0 ? `${r.latency_ms} / ${r.jitter_ms} ms` : '—'}</strong>
        <small>{r.last_check ? '探测于 ' + ageText(now, r.last_check) : '暂无探测'}</small>
      </div>
      <div>
        <small className="rh-mobile">{headers[3]}</small>
        <strong>{r.samples > 0 ? `${r.failure_pct}%` : '—'}</strong>
        <small>{r.samples > 0 ? `近 ${r.samples} 次探测` : '暂无样本'}</small>
      </div>
      <div className="rh-loss">
        <small className="rh-mobile">{headers[4]}</small>
        {loss ? <>
          <strong>{loss.pct}%</strong>
          <small>近 {loss.samples} 个探测包</small>
        </> : <><strong>—</strong>{r.transport === 'udp' && <small>暂无有效样本</small>}</>}
      </div>
      <div>
        <small className="rh-mobile">{headers[5]}</small>
        <strong>{number.format(r.active)} {r.transport === 'udp' ? '会话' : '连接'}</strong>
        <small>命中 {number.format(r.selected)} 次</small>
      </div>
      <div>
        <small className="rh-mobile">{headers[6]}</small>
        <strong>{rate(r.rate_bps)} Mbps</strong>
        <small>{r.capacity_mbps ? `容量 ${number.format(r.capacity_mbps)} Mbps` : '容量未标定'}</small>
        {r.capacity_mbps > 0 && <div className="rh-meter" title={`本线路占标定容量 ${number.format(usage)}%`}>
          <span style={{ width: Math.min(usage, 100) + '%' }} />
        </div>}
      </div>
    </div>
  )
}

function SourceSection({ source, routes, now }: { source: RouteSource; routes: RouteMetric[]; now: number }) {
  const problem = reportStatus(source, now)
  const hasUDP = routes.some((r) => r.transport === 'udp')
  return (
    <Card className={hasUDP ? 'rh-source rh-has-udp' : 'rh-source'} styles={{ body: { padding: 0 } }}>
      <div className="rh-source-heading">
        <div>
          <div className="rh-inline">
            <CloudServerOutlined />
            <h3>{source.name} #{source.id}</h3>
            <Badge status={problem ? 'warning' : 'success'} text={problem || '上报正常'} />
            {source.truncated && <Tag color="warning">仅部分线路</Tag>}
          </div>
          <small>上游组 · {source.group_name} #{source.group_id}{source.version && ' · ' + source.version}</small>
        </div>
        <div className="rh-inline rh-caption">
          {source.reporting && <span>{source.active_checks ? '主动探测已开启' : '主动探测已关闭'}</span>}
          {source.updated_at > 0 && <span>上报于 {ageText(now, source.updated_at)}</span>}
          <Link to={historyLink(source.id)}>节点历史</Link>
        </div>
      </div>
      {routes.length > 0 ? <>
        {problem && <div className="rh-note rh-warning">下方为历史数据，未计入当前线路统计。</div>}
        <div className="rh-grid rh-header">{headers.map((h, i) => <span className={i === 4 ? 'rh-loss' : undefined} key={h}>{h}</span>)}</div>
        {routes.map((r) => <RouteLine key={[r.group_id, r.node_id, r.transport, r.backup].join('-')} sourceId={source.id} r={r} now={now} stale={!!problem} />)}
      </> : <div className="rh-note">
        {!source.online ? '上游已离线，请检查节点服务和面板连接。'
          : !source.reporting ? '尚未收到线路上报，请在节点状态页检查版本和连接。'
          : problem ? '暂未收到新的线路数据，请检查节点连接。'
          : '暂无可观测的出口线路。请检查转发规则和在线出口，直出与反向隧道不在此处展示。'}
      </div>}
    </Card>
  )
}

function MetricGuide({ onClose }: { onClose: () => void }) {
  return (
    <Modal open title="如何判断线路健康" footer={null} onCancel={onClose}>
      <p><b>上报时效</b>　上游包括入口节点和链式转发中的上一跳。上游离线、未上报或超过 {staleAfter} 秒未更新时，历史数据不计入健康统计。仅看异常可同时查找这些上游和异常线路。</p>
      <p><b>线路状态</b>　质量下降、故障、恢复中均计为异常。健康分越高越好，缺少近期观测时不展示分数。倒计时指向下一次重试，恢复仍需节点确认。</p>
      <p><b>主动探测</b>　延迟和抖动来自平滑后的探测耗时。握手失败率取最近最多 20 次主动探测中隧道握手失败的占比。连续失败还可能包含业务连接失败。</p>
      <p><b>UDP 回包丢失率</b>　握手成功后，节点通过 DTLS 发送小包。单独统计最近最多 20 个探测包中，未按时收到有效回包的比例。超过 45 秒没有有效回包或对端不支持时显示“—”。</p>
      <p><b>活跃与命中</b>　按上游、出口和承载协议分别展示当前活跃数与累计有效分派次数。备用表示故障转移候选。</p>
      <p><b>吞吐与容量</b>　吞吐为本线路双向业务流量的平滑速率。进度条按出口标定容量计算。容量只用于调度参考，可在节点状态页修改。</p>
    </Modal>
  )
}

const all: Filters = { status: 'all' }
const pageSize = 15

export default function RouteHealth() {
  const { token } = theme.useToken()
  const { snapshot, now, error, loading, auto, setAuto, refresh, interval } = useRouteSnapshot()
  const [params, setParams] = useSearchParams()
  const filters = routeFilters(params)
  const [page, setPage] = useState(1)
  const [guide, setGuide] = useState(false)
  const { entries, exits } = useMemo(() => filterOptions(snapshot?.sources ?? []), [snapshot])
  const sources = snapshot?.sources ?? []
  const { rows, counts } = routeView(sources, now, filters)
  const current = Math.min(page, Math.max(1, Math.ceil(rows.length / pageSize)))
  const filtered = !!filters.entry || !!filters.exit || filters.status !== 'all'
  const filter = (next: Filters) => { setParams(routeParams(next), { replace: true }); setPage(1) }
  const reset = <Button type="link" disabled={!filtered} onClick={() => filter(all)}>重置筛选</Button>
  return (
    <div className="route-health" style={{
      '--rh-line': token.colorBorderSecondary, '--rh-tint': token.colorFillQuaternary,
      '--rh-caption': token.colorTextSecondary, '--rh-blue': token.colorPrimary,
      '--rh-good': token.colorSuccessText, '--rh-bad': token.colorErrorText,
    } as CSSProperties}>
      <Card className="rh-summary">
        <div className="rh-heading">
          <div className="rh-inline">
            <h2>线路健康</h2>
            <Button type="text" size="small" icon={<QuestionCircleOutlined />} onClick={() => setGuide(true)}>指标说明</Button>
          </div>
          <div className="rh-controls">
            {snapshot && <span className="rh-caption">更新于 {formatTime(snapshot.now)}</span>}
            <label className="rh-inline">
              <Switch aria-label="自动刷新" checked={auto} size="small" onChange={(on) => { setAuto(on); if (on) void refresh() }} />
              每 {interval / 1000} 秒刷新
            </label>
            <Button icon={<ReloadOutlined spin={loading} />} disabled={loading} onClick={() => void refresh()}>刷新</Button>
          </div>
        </div>
        {snapshot && sources.length > 0 && <>
          <div className="rh-stats">
            <div><span>正常上报的上游</span><strong>{counts.fresh} <small>/ {counts.sources}</small></strong></div>
            <div><span>健康线路</span><strong style={{ color: 'var(--rh-good)' }}>{counts.healthy}</strong></div>
            <div><span>异常线路</span><strong style={{ color: counts.abnormal ? 'var(--rh-bad)' : undefined }}>{counts.abnormal}</strong></div>
            <div><span>待探测线路</span><strong>{counts.unknown}</strong></div>
          </div>
          {counts.fresh < counts.sources && <div className="rh-warning rh-caption">
            {counts.sources - counts.fresh} 个上游离线、未上报或超过 {staleAfter} 秒未更新，已从线路统计中排除。
            <Button type="link" size="small" onClick={() => filter({ ...filters, status: 'missing' })}>查看上游</Button>
          </div>}
          <div className="rh-filters">
            <Select aria-label="入口或上游" allowClear showSearch optionFilterProp="label" placeholder="全部入口 / 上游"
              options={entries} value={filters.entry} onChange={(entry) => filter({ ...filters, entry })} />
            <Select aria-label="出口" allowClear showSearch optionFilterProp="label" placeholder="全部出口"
              options={exits} value={filters.exit} onChange={(exit) => filter({ ...filters, exit })} />
            <Select aria-label="线路状态" options={statuses} value={filters.status}
              onChange={(status) => filter({ ...filters, status })} />
            {reset}
          </div>
        </>}
      </Card>
      {error && <Alert showIcon type="error" message={`线路数据刷新失败 · ${error}`}
        description={snapshot ? '当前显示上次成功获取的数据。' : '请检查面板连接后重试。'}
        action={<Button size="small" disabled={loading} onClick={() => void refresh()}>重试</Button>} />}
      {!snapshot && !error && <Card><Skeleton active /></Card>}
      {snapshot && rows.length === 0 && <Card><Empty image={Empty.PRESENTED_IMAGE_SIMPLE}
        description={sources.length ? '没有符合筛选条件的线路或上游' : '暂无可见的上游节点，请先接入入口节点。'}>
        {filtered ? reset : <Link to="/admin/device_group">前往设备组管理</Link>}
      </Empty></Card>}
      {pageGroups(rows, current, pageSize).map(({ source, routes }) =>
        <SourceSection key={source.id} source={source} routes={routes} now={now} />)}
      <div className="rh-footer">
        <div className="rh-controls">
          <Link to="/tz2"><ApiOutlined /> 节点状态</Link>
          <Link to="/admin/scheduling"><BranchesOutlined /> 全局智能调度</Link>
          <Link to="/admin/operations"><ControlOutlined /> 智能运维</Link>
          <Link to="/admin/history"><AreaChartOutlined /> 历史监控</Link>
          <Link to="/admin/device_group"><CloudServerOutlined /> 设备组管理</Link>
        </div>
        <Pagination responsive hideOnSinglePage showSizeChanger={false} current={current} onChange={setPage}
          pageSize={pageSize} total={rows.length} />
      </div>
      {guide && <MetricGuide onClose={() => setGuide(false)} />}
    </div>
  )
}
