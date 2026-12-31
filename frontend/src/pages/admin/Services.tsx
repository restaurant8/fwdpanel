import { CSSProperties, useEffect, useMemo, useRef, useState } from 'react'
import { Link, useSearchParams } from 'react-router-dom'
import { Alert, App, Button, Card, Select, Skeleton, Switch, Tag, theme, Tooltip } from 'antd'
import { AreaChartOutlined, ClusterOutlined, ControlOutlined, HistoryOutlined, ReloadOutlined, SettingOutlined } from '@ant-design/icons'
import { api, ApiError, groupTypeText } from '../../api'
import { errMsg } from '../../util'
import { eventWindow, historyLink, timeLabel } from './historyMetrics'
import OperationTable from './OperationTable'
import { RestartConfirm, RestartHelp, ServicePolicy } from './ServiceDialogs'
import {
  Command, commandFor, duration, hasReport, jobActions, JobFilter, jobSources, jobStates, jobView, readServices,
  readSubmitted, ServiceData, ServiceJob, ServiceNode, serviceStates, serviceView, titleOf, unavailable, waiting,
} from './serviceMetrics'
import { useHistoryRequest } from './useHistory'
import './routeHealth.css'
import './operations.css'
import './services.css'

type View = ReturnType<typeof serviceView>
type ModalTarget = { node: ServiceNode; kind: 'policy' } | { node: ServiceNode; kind: 'restart'; snapshot?: ServiceData }
const options = (names: Record<string, string | { label: string }>) =>
  Object.entries(names).map(([value, info]) => ({ value, label: typeof info === 'string' ? info : info.label }))
const stamp = (at: number) => at ? timeLabel(at, true, true) : '—'

function Filters({ view }: { view: View }) {
  const [params, setParams] = useSearchParams()
  const update = (key: string, value?: string) => {
    const next = new URLSearchParams(params)
    if (key === 'group_id') next.delete('node_id')
    if (value) next.set(key, value)
    else next.delete(key)
    setParams(next, { replace: true })
  }
  return <div className="rh-filters">
    <Select aria-label="设备组" allowClear showSearch optionFilterProp="label" placeholder="全部设备组"
      value={params.get('group_id') ?? undefined} options={view.groups} onChange={(v) => update('group_id', v)} />
    <Select aria-label="节点" allowClear showSearch optionFilterProp="label" placeholder="全部节点"
      value={params.get('node_id') ?? undefined} options={view.choices} onChange={(v) => update('node_id', v)} />
    <Select aria-label="节点状态" allowClear placeholder="全部状态" value={params.get('state') ?? undefined}
      options={options(serviceStates)} onChange={(v) => update('state', v)} />
    <Button type="link" disabled={!params.size} onClick={() => setParams({}, { replace: true })}>重置筛选</Button>
  </div>
}

function Status({ n, now }: { n: ServiceNode; now: number }) {
  const state = serviceStates[n.state]
  return <>
    <Tag color={state.color}>{state.label}</Tag>
    <small>{n.connected ? '控制已连接' : '控制未连接'}</small>
    {hasReport(n) ? <>
      <small>上报 {timeLabel(n.reported_at, false, true)}</small>
      {n.state !== 'stale' && <>
        <small>{n.hot_upgrade ? '可热升级并接管 TCP' : n.hot_block || (n.upgrade_enabled ? '等待空闲升级' : '未授权升级')}</small>
        {!!n.draining && <small>旧进程正在排空 {n.draining} 个连接</small>}
        <details>
          <summary>本机远程授权</summary>
          <small>重启{n.restart_enabled ? '已授权' : '未授权'} · 升级{n.upgrade_enabled ? '已授权' : '未授权'}</small>
          <small>终端{n.terminal_enabled ? '已授权' : '未授权'} · 卸载{n.uninstall_enabled ? '已授权' : '未授权或服务不支持'}</small>
          <small>在节点运行 <code>fwd</code>，选本机设置（8），可分别设置重启（4）、升级（5）、终端（6）和卸载（7）。修改后需重启服务。</small>
        </details>
      </>}
      {n.faults > 0 && <small className="rh-warning">
        监听失败 {n.faults} 项{n.fault_since > 0 && ' · 已持续 ' + duration(Math.max(0, now - n.fault_since))}
      </small>}
    </> : <small>最后在线 {stamp(n.last_seen)}</small>}
  </>
}

function PolicySummary({ n, now }: { n: ServiceNode; now: number }) {
  const p = n.policy
  return <>
    <strong>{!p.enabled ? '已关闭' : p.auto_restart ? '同步与重启' : '仅同步'}</strong>
    {p.enabled && <small>观察 {p.hold_sec} 秒 · 复查 {p.verify_sec} 秒</small>}
    {p.enabled && p.auto_restart && <small>1 小时内重启请求 {n.restarts_hour} / {p.max_per_hour} 次</small>}
    {p.enabled && n.cooldown_until > now && <small>冷却剩余 {duration(n.cooldown_until - now)}</small>}
    {n.state === 'blocked' && n.active > 0 && <small className="rh-warning">有会话，暂缓重启</small>}
    {hasReport(n) && !n.restart_enabled && <small className={p.enabled && p.auto_restart ? 'rh-warning' : ''}>节点未授权重启</small>}
  </>
}

function JobTable({ rows, now }: { rows: ServiceJob[]; now: number }) {
  const [filter, set] = useState<JobFilter>({})
  const selection = jobView(rows, filter)
  return <Card className="op-card">
    <div className="op-head">
      <div className="rh-heading">
        <h3>任务记录</h3>
        <div className="rh-controls service-job-filters">
          <Select aria-label="任务来源" allowClear placeholder="全部来源" options={options(jobSources)}
            value={filter.source} onChange={(source) => set({ ...filter, source })} />
          <Select aria-label="任务操作" allowClear placeholder="全部操作" options={options(jobActions)}
            value={filter.action} onChange={(action) => set({ ...filter, action })} />
          <Select aria-label="任务状态" allowClear placeholder="全部结果" options={options(jobStates)}
            value={filter.state} onChange={(state) => set({ ...filter, state })} />
        </div>
      </div>
      <div className="rh-caption">按设备组和节点筛选最近 100 条记录。节点状态变化不会隐藏原有任务。</div>
    </div>
    <OperationTable key={JSON.stringify(filter)} name="任务记录" rows={selection} rowKey={(j) => j.id}
      empty="暂无符合条件的任务" columns={[
        { title: '节点 / 任务', width: '20%', render: (j) => <>
          <strong>{j.node_name || '节点'} #{j.node_id}</strong>
          <small>任务 #{j.id}</small>
        </> },
        { title: '操作 / 来源', width: '15%', render: (j) => <>
          <strong>{j.force ? '强制重启' : jobActions[j.action]}</strong>
          <small>{jobSources[j.source]}{j.source === 'manual' && ' · ' + j.operator}</small>
        </> },
        { title: '发起 / 更新', width: '18%', render: (j) => <>
          <time>{stamp(j.created_at)}</time>
          <small>{stamp(j.updated_at)}</small>
        </> },
        { title: '任务状态', width: '15%', render: (j) => <>
          <Tag color={jobStates[j.state].color}>{jobStates[j.state].label}</Tag>
          {waiting(j) && j.deadline > 0 && <small>截止 {timeLabel(j.deadline, false, true)}</small>}
        </> },
        { title: '触发原因 / 执行结果', render: (j) => <>
          <div>{j.reason || '—'}</div>
          <small className={j.state === 'failed' || j.state === 'timeout' ? 'rh-warning' : ''}>{j.message || '—'}</small>
        </> },
        { title: '监控', width: '10%', render: (j) => {
          const period = eventWindow(j.created_at, now)
          return period && <Link to={historyLink(j.node_id, undefined, period)}>回看曲线</Link>
        } },
      ]} />
  </Card>
}

export default function Services() {
  const { token } = theme.useToken()
  const { message } = App.useApp()
  const [params] = useSearchParams()
  const [auto, setAuto] = useState(true)
  const [dialog, setDialog] = useState<ModalTarget>()
  const [posting, setPosting] = useState<number>()
  const [tracked, setTracked] = useState<ServiceJob[]>([])
  const sending = useRef(false)
  const log = useRef<HTMLDivElement>(null)
  const { data, loading, error, refresh, reload } = useHistoryRequest('/admin/services', readServices,
    auto || tracked.length > 0 || dialog?.kind === 'restart', tracked.length ? 2000 : 5000)
  const view = useMemo(() => data && serviceView(data, params), [data, params])
  const nodeByID = (id: number) => data?.nodes.find((n) => n.id === id)
  const busy = new Set([...tracked, ...(data?.jobs ?? [])].filter(waiting).map((j) => j.node_id))

  // 202 只说明已创建任务。即使用户暂停列表刷新，仍跟踪本人刚提交的任务，直到收到最终结果。
  useEffect(() => {
    if (!data || !tracked.length) return
    const remaining = tracked.filter((pending) => {
      const current = data.jobs.find((j) => j.id === pending.id && j.node_id === pending.node_id && j.action === pending.action)
      if (current && !waiting(current)) {
        message.open({
          key: 'service-' + current.id, duration: 6, type: current.state === 'succeeded' ? 'success' : 'error',
          content: current.node_name + ' · 任务 #' + current.id + ' ' + jobStates[current.state].label + ' · ' + current.message,
        })
        return false
      }
      if (!current && pending.deadline && data.now > pending.deadline) {
        message.warning('未查到任务 #' + pending.id + ' 的最终结果，请核对节点状态。')
        return false
      }
      return true
    })
    if (tracked.length !== remaining.length) setTracked(remaining)
  }, [data, tracked, message])

  const run = async (target: ServiceNode, action: Command, confirmed = 0) => {
    if (sending.current || busy.has(target.id)) throw new Error('已有任务正在处理，请稍后再试。')
    if (error) throw new Error('列表已过期，请先刷新。')
    const body = commandFor(target, nodeByID(target.id), action, confirmed)
    sending.current = true
    setPosting(target.id)
    const controller = new AbortController()
    const timeout = setTimeout(() => controller.abort(), 15000)
    try {
      const result = await api<{ job: ServiceJob }>('POST', '/admin/services/' + target.id + '/actions', body, controller.signal)
      const job = readSubmitted(result?.job, target, action, body.force)
      message.info({ key: 'service-' + job.id, content: titleOf(target) + ' · 已提交任务 #' + job.id + '，等待节点回报' })
      setTracked((list) => [...list, job])
    } catch (e) {
      if (e instanceof ApiError) throw e
      throw new Error((controller.signal.aborted ? '提交超时' : errMsg(e)) + '。请核对任务记录后再操作。')
    } finally {
      clearTimeout(timeout)
      setPosting(undefined)
      sending.current = false
      reload()
    }
  }

  const controls = (n: ServiceNode) => {
    const blocked = !!error || posting != null || busy.has(n.id)
    const sync = unavailable(n, 'refresh'), restart = unavailable(n, 'restart')
    return <div className="service-actions">
      <Tooltip title={sync || '立即重新拉取并应用规则'}>
        <Button size="small" disabled={blocked || !!sync}
          loading={posting === n.id && !dialog}
          onClick={() => run(n, 'refresh').catch((e) => { message.error(errMsg(e)) })}>重新同步</Button>
      </Tooltip>
      <Tooltip title={restart || '重启当前节点进程'}>
        <Button size="small" danger disabled={blocked || !!restart}
          onClick={() => {
            // 弹窗必须等到打开后的一次有效上报，避免用暂停刷新的旧会话数确认重启。
            setDialog({ kind: 'restart', node: n, snapshot: data })
            reload()
          }}>重启</Button>
      </Tooltip>
      <Button size="small" type="link" disabled={!!error} icon={<SettingOutlined />}
        onClick={() => setDialog({ kind: 'policy', node: n })}>自愈策略</Button>
    </div>
  }

  return <div className="route-health services" style={{
    '--rh-line': token.colorBorderSecondary, '--rh-tint': token.colorFillQuaternary,
    '--rh-caption': token.colorTextSecondary, '--rh-blue': token.colorPrimary,
  } as CSSProperties}>
    <Card className="rh-summary">
      <div className="rh-heading">
        <div className="rh-inline">
          <h2>节点管理</h2>
          <Link to="/admin/rollouts"><ClusterOutlined /> 批量管理</Link>
          <Button type="link" icon={<HistoryOutlined />} onClick={() => log.current?.scrollIntoView()}>任务记录</Button>
        </div>
        <div className="rh-controls">
          {data && <span className="rh-caption">更新于 {timeLabel(data.now, false, true)}</span>}
          <label className="rh-inline"><Switch aria-label="自动刷新" size="small" checked={auto} onChange={(on) => {
            setAuto(on)
            if (on) void refresh()
          }} />{tracked.length ? '正在跟踪任务' : '每 5 秒刷新'}</label>
          <Button icon={<ReloadOutlined spin={loading} />} disabled={loading} onClick={refresh}>刷新</Button>
        </div>
      </div>
      {view && <>
        <div className="rh-stats">
          <div><span>控制已连接并上报 / 总数</span><strong>{view.connected} <small>/ {view.nodes.length}</small></strong></div>
          <div><span>监听故障节点</span><strong style={{ color: view.faults ? token.colorErrorText : undefined }}>{view.faults}</strong></div>
          <div><span>启用自愈</span><strong>{view.enabled}</strong></div>
          <div><span>进行中任务</span><strong style={{ color: view.pending ? token.colorPrimaryText : undefined }}>{view.pending}</strong></div>
        </div>
        <Filters view={view} />
      </>}
    </Card>
    {error && <Alert showIcon type="error" message={'节点管理刷新失败 · ' + error}
      description={data ? '当前为上次获取的数据，刷新成功后可继续操作。' : '请检查面板连接和版本。'}
      action={<Button size="small" onClick={refresh} disabled={loading}>重试</Button>} />}
    {!data && loading && <Card><Skeleton active /></Card>}
    {view && data && <>
      <Card className="op-card service-nodes">
        <div className="op-head">
          <h3>节点进程</h3>
          <div className="rh-caption">持续监听失败时先同步规则并复查。自动重启会避开活动会话，手动重启间隔至少 30 秒。</div>
        </div>
        <OperationTable key={params.toString()} name="节点进程" rows={view.nodes} rowKey={(n) => n.id}
          empty={params.size ? '当前筛选下没有可见节点' : <>暂未接入节点，前往<Link to="/admin/device_group">设备组管理</Link>配置</>}
          columns={[
            { title: '节点 / 设备组', width: '21%', render: (n) => <>
              <strong>{titleOf(n)}</strong>
              <small>{n.group_name} #{n.group_id} · {groupTypeText[n.type]}</small>
              <small>{n.version || '版本未知'} · <Link to={historyLink(n.id)}>历史监控</Link></small>
            </> },
            { title: '运行状态', width: '19%', render: (n) => <Status n={n} now={data.now} /> },
            { title: '进程 / 同步', width: '18%', render: (n) => hasReport(n) ? <>
              <strong>已运行 {duration(n.uptime_sec)}</strong>
              <small>活动会话 {n.active}</small>
              <small>{n.generation ? duration(n.sync_age_sec) + '前同步 · 第 ' + n.generation + ' 次' : '等待首次同步'}</small>
            </> : '—' },
            { title: '故障自愈', width: '22%', render: (n) => <PolicySummary n={n} now={data.now} /> },
            { title: '节点操作', render: controls },
          ]} />
        <div className="rh-note"><RestartHelp /></div>
      </Card>
      <div ref={log}>
        <JobTable key={params.get('group_id') + '/' + params.get('node_id')} rows={view.jobs} now={data.now} />
      </div>
      <div className="rh-footer">
        <div className="rh-controls">
          <Link to="/admin/operations"><ControlOutlined /> 智能运维</Link>
          <Link to="/admin/history"><AreaChartOutlined /> 历史监控</Link>
        </div>
      </div>
      {dialog?.kind === 'policy' && <ServicePolicy target={dialog.node} current={nodeByID(dialog.node.id)}
        stale={!!error} reload={reload} close={() => setDialog(undefined)} />}
      {dialog?.kind === 'restart' && <RestartConfirm target={dialog.node} current={nodeByID(dialog.node.id)}
        stale={!!error} checking={data === dialog.snapshot && !error} submitting={posting != null} close={() => setDialog(undefined)}
        run={(confirmed) => run(dialog.node, 'restart', confirmed)} />}
    </>}
  </div>
}
