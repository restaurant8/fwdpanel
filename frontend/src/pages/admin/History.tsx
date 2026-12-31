import { CSSProperties, useEffect, useRef, useState } from 'react'
import { Link, useSearchParams } from 'react-router-dom'
import { Alert, App, Badge, Button, Card, Empty, Input, Modal, Segmented, Select, Skeleton, Switch, theme } from 'antd'
import { ApiOutlined, BranchesOutlined, CalendarOutlined, ControlOutlined, LineChartOutlined, QuestionCircleOutlined, ReloadOutlined } from '@ant-design/icons'
import dayjs from 'dayjs'
import IncidentList from './IncidentList'
import HistoryCharts from './HistoryChart'
import {
  Catalog, eventWindow, historyParams, initialWindow, month, parseWindow, ranges, routeKey, selectHistory,
  timeLabel, TimeWindow,
} from './historyMetrics'
import { readCatalog, readHistory, useHistoryRequest } from './useHistory'
import { usePerformanceMode } from './usePerformanceMode'
import { operationsLink, schedulingLink } from './schedulingMetrics'
import './history.css'

const empty: Catalog = { now: 0, nodes: [], routes: [] }
const presets = Object.entries(ranges).map(([value, label]) => ({ value, label }))
const intervalText = (s: number) => s < 60 ? s + ' 秒' : s < 3600 ? s / 60 + ' 分钟' : s / 3600 + ' 小时'

function TimeDialog({ from, to, now, onApply, onCancel }: {
  from: number; to: number; now: number; onApply: (period: TimeWindow) => void; onCancel: () => void
}) {
  const local = (t: number) => dayjs.unix(t).format('YYYY-MM-DDTHH:mm:ss')
  const [start, setStart] = useState(local(from))
  const [end, setEnd] = useState(local(to))
  const a = dayjs(start).unix(), b = dayjs(end).unix()
  const valid = a < b && a >= now - month && b <= now
  return <Modal open title="选择固定时段" width={400} onCancel={onCancel} okText="查看曲线"
    okButtonProps={{ disabled: !valid }} onOk={() => onApply({ from: a, to: b })}>
    <div className="hm-dates">
      <label>开始时间<Input type="datetime-local" step={1} min={local(now - month)} max={local(now)}
        value={start} onChange={(e) => setStart(e.target.value)} /></label>
      <label>结束时间<Input type="datetime-local" step={1} min={local(now - month)} max={local(now)}
        value={end} onChange={(e) => setEnd(e.target.value)} /></label>
      <span role="status">{valid ? '按本地时间显示。固定时段会暂停自动刷新。' : '请选择近 30 天内的时段，结束时间须晚于开始时间。'}</span>
    </div>
  </Modal>
}

function HistoryGuide({ onClose }: { onClose: () => void }) {
  return <Modal open title="如何阅读历史监控" footer={null} onCancel={onClose}>
    <p><b>查看同一时刻</b>　移动鼠标、触摸图表，或聚焦图表后按左右方向键。各图会同步显示该时刻的读数。未选中时，图例显示各自最近一次上报的时间和数值。</p>
    <p><b>采样与缺测</b>　曲线保留 30 天。面板约每 5 秒记录一次，节点系统指标约每 20 秒更新。图上时间表示每段的起点，数值取该段有效读数的平均值。空白表示未上报或没有有效样本。实测为零时，曲线落在零刻度上。</p>
    <p><b>故障标记</b>　线路图的红色背景表示该时段曾发生线路故障，节点图的红色背景表示节点曾离线。时段内在线时采集的有效读数仍计入均值。</p>
    <p><b>线路质量</b>　延迟和抖动来自主动探测的平滑耗时。握手失败率统计最近最多 20 次握手。UDP 回包丢失率单独统计最近最多 20 个探测包中未及时收到有效回包的比例。TCP 线路没有这项指标。</p>
    <p><b>节点指标</b>　带宽按每秒传输的比特数换算，单位随峰值变化。CPU、内存和磁盘展示使用率。部分平台未提供的指标会显示为“未上报”。</p>
  </Modal>
}

export default function History() {
  const { token } = theme.useToken()
  const { message } = App.useApp()
  const [params, setParams] = useSearchParams()
  const [auto, setAuto] = useState(true)
  const [dialog, setDialog] = useState<'guide' | 'time'>()
  const head = useRef<HTMLHeadingElement>(null)
  const period = parseWindow(params)
  const range = 'range' in period ? period.range : undefined
  const polling = auto && !!range
  const { intervals } = usePerformanceMode()
  const catalog = useHistoryRequest('/admin/history/catalog', readCatalog, polling, 60000)
  const { nodes } = catalog.data ?? empty
  const { node, choices, route, problem } = selectHistory(catalog.data ?? empty, params)
  const query = historyParams(node?.id, route, period)
  const history = useHistoryRequest(node ? '/admin/history?' + query : '', readHistory, polling, intervals.history)
  const data = history.data
  const selection = route ?? (node?.type === 'out'
    ? { group_id: node.group_id, target_id: node.id } : { source_id: node?.id })
  const busy = history.loading || catalog.loading
  const now = Math.max(data?.now ?? 0, catalog.data?.now ?? 0)
  const refresh = () => { void catalog.refresh(); void history.refresh() }
  const changeTime = (next: TimeWindow) => {
    setDialog(undefined)
    setParams(historyParams(node?.id, route, next), { replace: true })
  }
  // 将初始默认选择固定在地址栏中，目录刷新或分享链接时仍指向同一条线路。
  const selected = query.toString()
  useEffect(() => {
    if (node && !problem && params.toString() !== selected) setParams(selected, { replace: true })
  }, [node, params, selected, setParams, problem])

  const inspect = (source: number, group: number, target: number, transport: string, at?: number) => {
    let view = period
    if (at && now) {
      const selectedWindow = eventWindow(at, now)
      if (!selectedWindow) {
        message.warning('故障开始时间已超出 30 天的曲线保留期。')
        return
      }
      view = selectedWindow
    }
    setParams(historyParams(source, group ? { group_id: group, target_id: target, transport } : undefined, view))
    head.current?.scrollIntoView({ block: 'start' })
  }

  return <div className="history-monitor" style={{
    '--hm-muted': token.colorTextSecondary, '--hm-grid': token.colorBorderSecondary,
    '--hm-surface': token.colorBgContainer, '--hm-accent': token.colorPrimaryText,
  } as CSSProperties}>
    <Card className="hm-top">
      <div className="hm-heading">
        <div className="hm-row">
          <h2 ref={head}>历史监控</h2>
          <Button type="text" size="small" icon={<QuestionCircleOutlined />} onClick={() => setDialog('guide')}>指标说明</Button>
        </div>
        <div className="hm-controls">
          {data && <span className="hm-muted">更新于 {timeLabel(data.now, false, true)}</span>}
          {range ? <label className="hm-row"><Switch size="small" aria-label="自动刷新" checked={auto}
            onChange={(on) => { setAuto(on); if (on) refresh() }} />每 {intervals.history / 1000} 秒刷新</label>
            : <Button size="small" type="link" onClick={() => changeTime(initialWindow)}>回到最近 15 分钟</Button>}
          <Button disabled={busy} icon={<ReloadOutlined spin={busy} />} onClick={refresh}>刷新</Button>
        </div>
      </div>
      <div className="hm-filters">
        <div>
          <div className="hm-label">监控节点 {node && <Badge status={node.online ? 'success' : 'default'} text={node.online ? '当前在线' : '当前离线'} />}</div>
          <Select aria-label="监控节点" showSearch optionFilterProp="label" value={node?.id} placeholder="选择节点"
            loading={catalog.loading} onChange={(id) => setParams(historyParams(id, undefined, period))}
            options={nodes.map((n) => ({ value: n.id, label: n.group_name + ' / ' + (n.name || '节点') + ' #' + n.id }))} />
        </div>
        <div>
          <div className="hm-label">出口线路</div>
          <Select aria-label="出口线路" showSearch optionFilterProp="label" disabled={!choices.length}
            placeholder={choices.length ? '选择线路' : '该节点暂无出口线路'} value={route && routeKey(route)}
            onChange={(key) => setParams(historyParams(node?.id, choices.find((r) => routeKey(r) === key), period))}
            options={choices.map((r) => ({
              value: routeKey(r), label: r.transport.toUpperCase() + ' · ' + r.group_name + ' #' + r.group_id + ' / '
                + (r.target_id ? (r.target_name || '出口节点') + ' #' + r.target_id : '固定地址'),
            }))} />
        </div>
        <div className="hm-window">
          <div className="hm-label">时间范围</div>
          <div className="hm-row">
            <Segmented aria-label="时间范围" options={presets} value={range ?? 'custom'}
              onChange={(r) => changeTime({ range: r as keyof typeof ranges })} />
            <Select aria-label="时间范围" options={presets} value={range} placeholder="固定时段"
              onChange={(r) => changeTime({ range: r })} />
            <Button type={!range ? 'primary' : 'default'} disabled={!now} icon={<CalendarOutlined />}
              onClick={() => setDialog('time')}>自选</Button>
          </div>
        </div>
      </div>
      {data && <div className="hm-meta">
        <span>{timeLabel(data.from, true, true)} — {timeLabel(data.to, true, true)}　·　每 {intervalText(data.step)} 一点</span>
        {(data.nodes.some((p) => !p.online) || data.routes.some((p) => p.state === 'down')) &&
          <span className="hm-alert-key">红色底纹标记含节点离线或线路故障的时段</span>}
        <span>悬停或触摸可对照各图，空白处没有有效样本</span>
      </div>}
    </Card>
    {catalog.data && problem && <Alert showIcon type="warning" message={problem} />}
    {[catalog, history].map((req, i) => req.error && <Alert key={i} showIcon type="error"
      message={(i ? '历史数据' : '监控目录') + '刷新失败 · ' + req.error}
      description={req.data ? '当前显示上次获取的数据。' : '请检查面板连接和查询条件。'}
      action={<Button size="small" disabled={req.loading} onClick={req.refresh}>重试</Button>} />)}
    {!data && busy && <Card><Skeleton active /></Card>}
    {catalog.data && !nodes.length && <Card><Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="暂无可见的监控节点">
      <Link to="/admin/device_group">前往设备组管理</Link>
    </Empty></Card>}
    {data && <HistoryCharts key={selected} grid={data.grid} transport={route?.transport} />}
    {data && <IncidentList nodeId={node?.id} groupId={route?.group_id} targetId={route?.target_id}
      transport={route?.transport} from={data.from} to={data.to} refresh={data.now} onInspect={inspect} />}
    <div className="hm-links">
      <Link to="/admin/routes"><LineChartOutlined /> 线路健康</Link>
      <Link to={schedulingLink(selection)}>
        <BranchesOutlined /> 全局智能调度
      </Link>
      <Link to={operationsLink(selection)}><ControlOutlined /> 智能运维</Link>
      <Link to="/tz2"><ApiOutlined /> 节点状态</Link>
    </div>
    {dialog === 'guide' && <HistoryGuide onClose={() => setDialog(undefined)} />}
    {dialog === 'time' && <TimeDialog from={data?.from ?? now - 900} to={data?.to ?? now} now={now}
      onApply={changeTime} onCancel={() => setDialog(undefined)} />}
  </div>
}
