import { CSSProperties, useRef, useState } from 'react'
import { Link, useSearchParams } from 'react-router-dom'
import { Alert, Button, Card, Checkbox, Input, Select, Skeleton, Tag, theme } from 'antd'
import { HistoryOutlined, ReloadOutlined, SearchOutlined, ToolOutlined } from '@ant-design/icons'
import { timeLabel } from './historyMetrics'
import OperationTable from './OperationTable'
import RolloutPlans from './RolloutPlans'
import RolloutPreview from './RolloutPreview'
import {
  Action, additions, candidates, handoff, waitsForIdle, Filters, healing, initialSelection, inspect, maxTargets, operations, pending,
  problem, readRollouts, RolloutData, RolloutNode,
} from './rolloutMetrics'
import { readServices, serviceStates, titleOf } from './serviceMetrics'
import { useHistoryRequest } from './useHistory'
import './routeHealth.css'
import './operations.css'
import './rollouts.css'

function readSnapshot(data: RolloutData) {
  readServices({ now: data?.now, nodes: data?.nodes, jobs: [] })
  return readRollouts(data)
}

function Guidance({ action }: { action: Action }) {
  if (healing(action)) return <div className="rh-caption">
    批量{operations[action]}，保留各节点原有的自动重启设置和阈值。离线节点也可配置。
  </div>
  if (action === 'refresh') return <div className="rh-caption">按批重新同步节点规则，无需重启或等待会话结束。</div>
  if (action === 'restart') return <div className="rh-caption">
    等待会话结束后再重启，每批同一设备组最多一台。在节点运行 <code>fwd</code>，选择本机设置（8）→ 远程重启（4）授权。
  </div>
  return <div className="rh-caption">
    首台验证通过后再分批升级，每批同一设备组最多一台。支持 TCP 接管的节点可以保留长连接升级。
    <details>
      <summary>升级条件与回滚范围</summary>
      仅可升级至面板提供的更高版本。升级包来自面板内置程序或管理员指定的 <code>-dist</code> 目录。
      自 v1.0.3 起，安装器为新节点默认开启滚动升级。升级已有服务会保留原授权，未上报回滚能力的旧节点需先手动升级一次。
      在节点运行 <code>fwd</code>，选择配置与高级操作（8）→ 滚动升级（5）可修改授权。
      手动启动可添加 <code>-enable-upgrade</code>。仅支持已验证的 HTTPS 或直连本机面板。
      <code>DISABLE_EXECUTE=1</code> 和 <code>LOCAL_DEMO=1</code> 均禁止升级。
      接管时，旧进程在验证期间继续提供服务。新版接收新连接，旧连接结束后旧进程退出。
      活跃 UDP、纯 UDP 监听、反向隧道、原生 DTLS 出口、有限速或连接数、IP 数限制的入口以及旧节点均走空闲升级。
      从旧版首次升级后，在空闲时正常重启一次节点即可启用新版看护。添加 <code>-hot-upgrade=false</code> 可保留空闲升级。
      新版本启动或验证失败时，节点会尝试恢复原版本。失败或超时将停止后续批次，已成功的节点不回退。任一目标被移除、隐藏或撤权后，计划将停止派发。
    </details>
  </div>
}

interface Props {
  data: RolloutData; stale: boolean; reload: () => void; params: URLSearchParams; showPlan: (id?: number) => void
}

function Targets({ data, stale, reload, params, showPlan }: Props) {
  const [selection, setSelection] = useState(() => initialSelection(data, params))
  const [focus, setFocus] = useState(params.get('node_id'))
  const [filters, setFilters] = useState<Filters>({})
  const [preview, setPreview] = useState<RolloutData>()
  const { action, targets } = selection
  const checked = inspect(data, selection)
  const invalid = checked.filter((r) => r.issue)
  const issues = new Map(checked.map((r) => [r.node.id, r.issue]))
  const groups = new Map(data.nodes.map((n) => [n.group_id, n.group_name]))
  const rows = candidates(data, selection, filters).filter((n) => focus == null || String(n.id) === focus)
  const visible = new Set(rows.map((n) => n.id))
  const hidden = targets.filter((n) => !visible.has(n.id)).length
  const available = additions(selection, rows)
  const capacity = maxTargets - targets.length
  const eligible = rows.filter((n) => !problem(n, action)).length
  const select = (next: RolloutNode[]) => setSelection({
    action, targets: next, version: targets.length && next.length ? selection.version : data.target_version,
  })
  const remove = (n: RolloutNode) => targets.filter((item) => item.id !== n.id)
  const promote = (n: RolloutNode) => {
    const original = targets.find((item) => item.id === n.id)
    if (original) select([original, ...remove(n)])
  }
  const reset = () => {
    setFilters({})
    setFocus(null)
  }

  return <Card className="op-card rollout-targets">
    <div className="op-head">
      <div className="rh-inline rollout-actions" role="group" aria-label="批量操作">
        {(Object.keys(operations) as Action[]).map((key) => <Button key={key}
          type={action === key ? 'primary' : 'default'} aria-pressed={action === key}
          onClick={() => setSelection({ ...selection, action: key })}>{operations[key]}</Button>)}
      </div>
      <Guidance action={action} />
      <div className="rh-filters">
        <Input allowClear prefix={<SearchOutlined />} value={filters.query} aria-label="搜索节点"
          placeholder="搜索节点、版本或架构" onChange={(e) => setFilters({ ...filters, query: e.target.value })} />
        <Select aria-label="设备组" allowClear showSearch optionFilterProp="label" placeholder="全部设备组"
          value={filters.group} options={[...groups].map(([id, name]) => ({ value: id, label: name + ' #' + id }))}
          onChange={(group) => setFilters({ ...filters, group })} />
        <Select aria-label="节点范围" allowClear placeholder="全部节点"
          value={filters.view} onChange={(view) => setFilters({ ...filters, view })}
          options={[{ value: 'eligible', label: '仅合格项' }, { value: 'blocked', label: '未通过预检' }, { value: 'selected', label: '仅已选' }]} />
        <Button type="link" className="rollout-reset" disabled={focus == null && !filters.group && !filters.query && !filters.view}
          onClick={reset}>重置筛选</Button>
      </div>
      {focus != null && <div className="rh-caption">只显示链接指定的节点 #{focus}。<Button type="link" size="small" onClick={reset}>查看全部节点</Button></div>}
    </div>
    <div className="op-head rollout-selection">
      <div className="rh-heading">
        <div className="rh-inline">
          <Button disabled={stale || !available.length || capacity < 1}
            onClick={() => select([...targets, ...available.slice(0, capacity)])}>
            {capacity > 0 && available.length > capacity ? '选前 ' + capacity + ' 台合格项' : '全选合格项'}
          </Button>
          <Button type="link" disabled={!targets.length} onClick={() => select([])}>清空</Button>
          <span>已选 <strong>{targets.length}</strong> / {maxTargets} 台{hidden > 0 && ' · 筛选外 ' + hidden + ' 台'}</span>
        </div>
        <Button type="primary" disabled={stale || !targets.length || !!invalid.length}
          onClick={() => { setPreview(data); reload() }}>预览并确认</Button>
      </div>
      <div className="rh-caption">当前筛选共 {rows.length} 台，跨页合格 {eligible} 台。
        {action === 'upgrade' && targets.length > 0 && <>首台验证 <b>{titleOf(targets[0])}</b></>}
      </div>
      {invalid.length > 0 && <Alert showIcon type="warning"
        message={invalid.length + ' 台已选节点需重新选择 · ' + titleOf(invalid[0].node) + ' · ' + invalid[0].issue}
        action={<Button size="small" onClick={() => select(targets.filter((n) => !issues.get(n.id)))}>移除失效项</Button>} />}
    </div>
    <OperationTable key={JSON.stringify([filters, focus])} name="节点预检" rows={rows} rowKey={(n) => n.id}
      empty={!data.nodes.length ? <>尚未接入节点，前往<Link to="/admin/device_group">设备组管理</Link>配置</>
        : '当前筛选下没有可见节点'} columns={[
        { title: '选择节点 / 设备组', width: '25%', render: (n) => <>
          <Checkbox aria-label={'选择 ' + titleOf(n)} checked={issues.has(n.id)}
            disabled={!issues.has(n.id) && (stale || !!problem(n, action) || !capacity)}
            onChange={(e) => select(e.target.checked ? [...targets, n] : remove(n))}>
            <strong>{titleOf(n)}</strong>
          </Checkbox>
          <small>{n.group_name} #{n.group_id} · <Link to={'/admin/services?node_id=' + n.id}>节点管理</Link></small>
        </> },
        { title: '版本 / 架构', width: '16%', render: (n) => <>
          {n.version || '版本未知'}<small>{n.arch || '未上报架构'}</small>
        </> },
        { title: '节点状态', width: '16%', render: (n) => <>
          <Tag color={serviceStates[n.state].color}>{serviceStates[n.state].label}</Tag>
          <small>活动会话 {n.online && n.connected && n.boot ? n.active : '—'}</small>
          {!!n.draining && <small>旧进程仍在转发 {n.draining} 个连接</small>}
          {action === 'upgrade' && n.hot_upgrade && !n.can_upgrade && <small>已支持 TCP 接管</small>}
          {action === 'upgrade' && !n.hot_upgrade && n.hot_block && n.state !== 'stale' && <small>{n.hot_block}</small>}
        </> },
        { title: '故障自愈', width: '14%', render: (n) => <>
          {n.policy.enabled ? '已启用' : '已暂停'}<small>{n.policy.auto_restart ? '含自动重启' : '仅同步'}</small>
        </> },
        { title: '预检结果', render: (n) => {
          const issue = issues.get(n.id) || problem(n, action)
          if (issue) return <div className={issues.has(n.id) ? 'rh-warning' : 'rh-caption'}>{issue}
            {n.plan_id > 0 && <Button type="link" size="small" onClick={() => showPlan(n.plan_id)}>查看任务</Button>}</div>
          return <div className="rh-inline">
            <Tag color={waitsForIdle(n, action) ? 'gold' : 'success'}>
              {handoff(n, action) ? 'TCP 热接管' : waitsForIdle(n, action) ? '等待会话结束' : action === 'upgrade' ? '空闲升级' : '可' + operations[action]}
            </Tag>
            {action === 'upgrade' && issues.has(n.id) && (targets[0]?.id === n.id
              ? <Tag color="blue">首台验证</Tag>
              : <Button type="link" size="small" onClick={() => promote(n)}>设为首台</Button>)}
          </div>
        } },
      ]} />
    {preview && <RolloutPreview data={data} selection={selection} stale={stale} checking={preview === data} reload={reload}
      close={() => setPreview(undefined)} complete={(id) => {
        setPreview(undefined)
        select([])
        if (id) showPlan(id)
      }} />}
  </Card>
}

export default function Rollouts() {
  const { token } = theme.useToken()
  const [params] = useSearchParams()
  const [active, setActive] = useState<number>()
  const log = useRef<HTMLDivElement>(null)
  const showPlan = (id?: number) => {
    setActive(id)
    log.current?.scrollIntoView()
  }
  const { data, error, loading, refresh, reload } = useHistoryRequest('/admin/rollouts', readSnapshot, true, 5000)
  const running = data?.plans.filter(pending) ?? []
  return <div className="route-health rollouts" style={{
    '--rh-line': token.colorBorderSecondary, '--rh-tint': token.colorFillQuaternary, '--rh-caption': token.colorTextSecondary,
    '--rh-blue': token.colorPrimary, '--rollout-bg': token.colorBgContainer, '--rollout-checked': token.colorPrimaryBg,
  } as CSSProperties}>
    <Card className="rh-summary">
      <div className="rh-heading">
        <div className="rh-inline">
          <h2>批量管理</h2>
          <Button type="link" icon={<HistoryOutlined />} onClick={() => log.current?.scrollIntoView()}>任务记录</Button>
          <Link to="/admin/services"><ToolOutlined /> 节点管理</Link>
        </div>
        <div className="rh-controls">
          {data && <span className="rh-caption">{timeLabel(data.now, false, true)} 更新 · 每 5 秒刷新</span>}
          <Button disabled={loading} icon={<ReloadOutlined spin={loading} />} onClick={refresh}>刷新</Button>
        </div>
      </div>
      {data && <div className="rh-stats">
        <div><span>目标版本</span><strong>{data.target_version || '暂无'}</strong></div>
        <div><span>可升级 / 总数</span><strong>{data.nodes.filter((n) => !problem(n, 'upgrade')).length} <small>/ {data.nodes.length}</small></strong></div>
        <div><span>未结束任务</span><strong>{running.length}</strong></div>
        <div><span>已启用自愈</span><strong>{data.nodes.filter((n) => n.policy.enabled).length}</strong></div>
      </div>}
    </Card>
    {error && <Alert type="error" showIcon message={'刷新失败 · ' + error}
      description={data ? '保留上次查询结果。刷新成功后可继续操作。' : '请检查面板连接和版本。'}
      action={<Button size="small" onClick={refresh} disabled={loading}>重试</Button>} />}
    {!data && loading && <Card><Skeleton active /></Card>}
    {data && <>
      <Targets key={params.toString()} data={data} params={params} reload={reload} showPlan={showPlan} stale={!!error} />
      <div ref={log}>
        <RolloutPlans plans={data.plans} active={active} select={setActive} reload={reload} stale={!!error} />
      </div>
    </>}
  </div>
}
