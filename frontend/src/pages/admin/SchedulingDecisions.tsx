import { useState } from 'react'
import { Link } from 'react-router-dom'
import { Button, Card, Empty, Modal, Pagination, Segmented, Tag, Typography } from 'antd'
import { AreaChartOutlined, ArrowRightOutlined, ControlOutlined, LineChartOutlined } from '@ant-design/icons'
import { MBPS } from '../../util'
import { eventWindow, formatValue, historyLink, timeLabel } from './historyMetrics'
import { routeLink } from './routeMetrics'
import { costText, Decision, decisionComparison, decisionReason, operationsLink, sourceName, targetName } from './schedulingMetrics'

const modes = [
  { value: 'all', label: '全部决策' },
  { value: 'global', label: '全局选路' },
  { value: 'local', label: '本地回退' },
]
const pageSize = 8
const value = (v?: number, unit = '') => v == null ? '—' : formatValue(v) + unit
const rate = (v?: number) => v == null ? '—' : value(v / MBPS, ' Mbps')

function Comparison({ d, now, onClose }: { d: Decision; now: number; onClose: () => void }) {
  const routes = decisionComparison(d)
  const global = d.mode === 'global'
  const window = eventWindow(d.at, now)
  const history = (target_id: number) => historyLink(d.source_id, { target_id, group_id: d.group_id, transport: d.transport }, window)
  const rows: [string, (c: typeof routes[number]) => string][] = [
    ['综合成本', (c) => costText(c.cost, c === routes[0] ? d.alternate_cost : d.cost)],
    ['节点权重', (c) => value(c.weight)],
    ['线路延迟', (c) => c.latency ? value(c.latency, ' ms') : '—'],
    [global ? '合计吞吐' : '本地吞吐', (c) => rate(c.rate)],
    [global ? '合计活跃' : '本地活跃', (c) => value(c.active)],
    ['计算容量', (c) => c.capacity === 0 ? '未采用' : value(c.capacity, ' Mbps')],
  ]
  if (global) {
    rows.splice(2, 0, ['运维权重倍率', (c) => c.ops ? value(c.ops, '%') : '未启用'])
    rows.push(['增长预留', (c) => rate(c.reserve)], ['历史风险加权', (c) => value(c.risk, '%')])
  }
  return <Modal open title="调度决策详情" onCancel={onClose} footer={null} width={620}>
    <div className="sc-comparison">
      <div className="rh-inline">
        <b>{sourceName(d)}</b><ArrowRightOutlined /><b>{targetName(d)}</b>
        <Tag color={global ? 'blue' : 'warning'}>{global ? '全局选路' : '本地回退'}</Tag>
      </div>
      <Typography.Text type="secondary">
        {timeLabel(d.at, true, true)} · 规则 #{d.rule_id} · {d.backup ? '备用组' : '主用组'} {d.group_name} #{d.group_id} · {d.transport.toUpperCase()} 承载
      </Typography.Text>
      <p>本次有 {d.candidates} 个候选出口。{decisionReason(d)}。{d.reason === 'cost' && '成本综合了权重、线路质量、活跃数和带宽压力。'}
        {!global && '本次仅按本机观测选路，未计入其他入口负载与历史风险。'}
      </p>
      <table>
        <thead><tr><th scope="col">选路时</th>{routes.map((c, i) =>
          <th key={i} scope="col">{i ? '备选' : '选中'}<br />{c.name}</th>)}</tr></thead>
        <tbody>
          {rows.map(([name, display]) => <tr key={name}>
            <th scope="row">{name}</th>{routes.map((c, i) =>
              <td key={i} title={name === '综合成本' ? String(c.cost) : undefined}>{display(c)}</td>)}
          </tr>)}
          {window && <tr>
            <th scope="row">决策时段</th>
            {routes.map((_, i) => <td key={i}><Link to={history(i ? d.alternate_id : d.node_id)}>
              <AreaChartOutlined /> 回看曲线
            </Link></td>)}
          </tr>}
        </tbody>
      </table>
      <Typography.Text type="secondary">
        成本越低越优先，仅在同一次选路中比较。横线表示缺少该项观测。
      </Typography.Text>
      {global && <div className="sc-split">
        <b>选中出口的负载来源 · 共 {d.sources} 个上游</b>
        <div>本机　{rate(d.local_bps)} · {d.local_active} 活跃</div>
        <div>其他　{rate(d.other_bps)} · {d.other_active} 活跃</div>
      </div>}
      <div className="rh-controls">
        <Link to={routeLink(d.source_id, d.group_id, d.node_id)}><LineChartOutlined /> 查看当前线路健康</Link>
        <Link to={operationsLink({ ...d, target_id: d.node_id })}><ControlOutlined /> 查看运维记录</Link>
      </div>
    </div>
  </Modal>
}

export default function Decisions({ decisions, now, filtered }: { decisions: Decision[]; now: number; filtered: boolean }) {
  const [mode, setMode] = useState('all')
  const [page, setPage] = useState(1)
  const [selected, setSelected] = useState<Decision>()
  const rows = mode === 'all' ? decisions : decisions.filter((d) => d.mode === mode)
  const current = Math.min(page, Math.max(1, Math.ceil(rows.length / pageSize)))
  return <Card className="sc-card">
    <div className="sc-heading">
      <div>
        <h3>最近调度决策</h3>
        <div className="rh-caption">展示全局策略下实际成功的分派，近 24 小时最多 100 条。</div>
      </div>
      <Segmented aria-label="决策模式" options={modes} value={mode} onChange={(mode) => { setMode(mode); setPage(1) }} />
    </div>
    {rows.length ? <>
      <ul className="sc-list">
        {rows.slice((current - 1) * pageSize, current * pageSize).map((d) => <li key={d.source_id + ':' + d.id} className="sc-decision">
          <div>
            <time>{timeLabel(d.at, true, true)}</time>
            <small>规则 #{d.rule_id} · {d.transport.toUpperCase()} 承载</small>
          </div>
          <div>
            <div className="rh-inline"><strong>{sourceName(d)}</strong><ArrowRightOutlined /><strong>{targetName(d)}</strong></div>
            <small>{d.backup ? '备用组' : '主用组'} · {d.group_name} #{d.group_id}</small>
          </div>
          <div>
            <div className="rh-inline">
              <Tag color={d.mode === 'global' ? 'blue' : 'warning'}>{d.mode === 'global' ? '全局' : '回退'}</Tag>
              {decisionReason(d)}
            </div>
            <small>{d.candidates} 个候选 · 成本 {costText(d.cost, d.alternate_cost)}
              {d.alternate_id > 0 && <> · 备选 {d.alternate_name || '出口'} #{d.alternate_id} 为 {costText(d.alternate_cost, d.cost)}</>}
              {d.mode === 'global' && !!d.ops_pct && d.ops_pct < 100 && <> · 运维权重倍率 {d.ops_pct}%</>}
            </small>
          </div>
          <Button size="small" type="link" onClick={() => setSelected(d)}>决策详情</Button>
        </li>)}
      </ul>
      {rows.length > pageSize && <Pagination className="sc-pages" responsive showSizeChanger={false}
        total={rows.length} pageSize={pageSize} current={current} onChange={setPage} />}
    </> : <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={filtered || mode !== 'all'
      ? '最近的分派中没有符合条件的决策' : '等待新的连接或会话通过全局策略成功分派，主动探测不会生成决策。'} />}
    {selected && <Comparison d={selected} now={now} onClose={() => setSelected(undefined)} />}
  </Card>
}
