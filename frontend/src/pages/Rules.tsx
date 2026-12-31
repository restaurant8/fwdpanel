import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  App as AntApp, Alert, Button, Card, Collapse, Drawer, Empty, FloatButton, Input, InputNumber, List, Modal, Popconfirm,
  Select, Space, Switch, Table, Tag, Tooltip, Typography,
} from 'antd'
import type { ColumnsType } from 'antd/es/table'
import {
  EditOutlined, CodeOutlined, BugOutlined, SwapOutlined, BarChartOutlined, CheckSquareOutlined, CopyOutlined, DeleteOutlined, FileAddOutlined, FireOutlined, FolderAddOutlined,
  PauseCircleOutlined, PlayCircleOutlined, SearchOutlined, SettingOutlined, SyncOutlined,
} from '@ant-design/icons'
import { api, Group, isOutType, NamedGroup, Rule, RuleTLS } from '../api'
import { useAuth } from '../App'
import { copyText, errMsg, fmtGiB, fmtSpeed, fmtTime, fmtTraffic, MBPS } from '../util'
import { Field } from '../components/ui'
import { useVisibleInterval } from './admin/useVisibleInterval'

const statusTag: Record<Rule['status'], { color: string; text: string }> = {
  ok: { color: 'success', text: '正常' },
  unsynced: { color: 'default', text: '未同步' },
  failed: { color: 'error', text: '同步失败' },
  paused: { color: 'warning', text: '已暂停' },
}
const lbOpts = [
  { value: 'random', label: '随机' },
  { value: 'roundrobin', label: '轮询' },
  { value: 'ip_hash', label: 'IP 哈希' },
  { value: 'least_load', label: '最小连接数' },
  { value: 'failover', label: '故障转移' },
]
// 保持已有 send_pp=2 规则只发送 TCP 头。外部 JSON 使用相反的 2 和 3。
const translatePP = (v?: number) => v === 2 ? 3 : v === 3 ? 2 : v
const sendOptions = [{ value: 0, label: '关闭' }, { value: 1, label: 'v1 (TCP)' }, { value: 3, label: 'v2 (TCP+UDP)' }, { value: 2, label: 'v2 (TCP)' }]
const tlsModes = ['未开启', '独立规则']

type BatchResult = { done?: number; created?: number; updated?: number; errors: string[] }
interface DiagNode { node: string; err?: string; results?: { target: string; ok: boolean; ms: number; err?: string }[] }
type Draft = Partial<Rule> & { speed_mbps?: number; enabled?: boolean }

// 设备组在下拉框里的显示：名称 + 标签
function GroupLabel({ g }: { g: Group }) {
  return (
    <Space size={4}>
      {g.name}
      {g.online === 0 && <Tag color="error" style={{ margin: 0 }}>无设备</Tag>}
      {g.type === 'chain' && <Tag style={{ margin: 0 }}>链式 {g.hops} 跳</Tag>}
      <Tag color="success" style={{ margin: 0 }}>倍率 {g.ratio}</Tag>
    </Space>
  )
}

// 规则列表每页条数记在本浏览器里，下次打开沿用
const PAGE_SIZE_KEY = 'rules_page_size'
const loadPageSize = () => {
  try {
    const n = Number(localStorage.getItem(PAGE_SIZE_KEY))
    return n > 0 ? n : 20
  } catch {
    return 20
  }
}

// 批量切换：留空的项不更新
interface SwitchForm {
  in_group_id?: number
  out_group_id?: number
  lb?: string
  accept_pp?: boolean
  send_pp?: number
  speed_mbps?: number | null
  ip_limit?: number | null
  conn_limit?: number | null
  group_id?: number
}

// ofUser: 管理员查看某个用户的规则；all: 管理员跨用户搜索全部规则
export default function Rules({ ofUser, all, onBack }: { ofUser?: { id: number; username: string }; all?: boolean; onBack?: () => void }) {
  const { user, reload: reloadUser } = useAuth()
  const { message, modal } = AntApp.useApp()
  const [rules, setRules] = useState<Rule[]>([])
  const [groups, setGroups] = useState<Group[]>([])
  const [ruleGroups, setRuleGroups] = useState<NamedGroup[]>([])
  const [loading, setLoading] = useState(true)
  const [search, setSearch] = useState('')
  const [searchOpen, setSearchOpen] = useState(!!all) // 跨用户搜索时一进来就弹出搜索框
  const [filter, setFilter] = useState<number | 'all'>('all') // 规则分组筛选，0 = 未分组
  const [selected, setSelected] = useState<number[]>([])
  const [pageSize, setPageSize] = useState(loadPageSize)
  const [page, setPage] = useState(1)

  const [draft, setDraft] = useState<Draft | null>(null)
  const [tls, setTls] = useState<RuleTLS | null>(null) // 正在编辑的 TLS 入站设置
  const [importOpen, setImportOpen] = useState(false)
  const [imp, setImp] = useState<{ in_group_id?: number; out_group_id: number; lines: string; defaults?: string; update?: boolean }>({ out_group_id: 0, lines: '' })
  const [importErrors, setImportErrors] = useState<string[]>([])
  const [exportRows, setExportRows] = useState<Rule[] | null>(null)
  const [withSecrets, setWithSecrets] = useState(false)
  const [rawRule, setRawRule] = useState<string | null>(null)
  const [sw, setSw] = useState<SwitchForm | null>(null)
  const [groupsOpen, setGroupsOpen] = useState(false)
  const [newGroup, setNewGroup] = useState('')
  const [statsOpen, setStatsOpen] = useState(false)
  const [diag, setDiag] = useState<{ rule: Rule; nodes: DiagNode[] | null } | null>(null)

  // 管理员从「用户管理」进来时看的是某个用户的规则
  const scopeAll = !!ofUser || !!all
  const adminView = scopeAll
  const loadingId = useRef(0)
  const diagnosticId = useRef(0)
  const mutating = useRef(false)
  const [saving, setSaving] = useState(false)
  const submit = async (action: () => Promise<unknown>) => {
    if (mutating.current) return
    mutating.current = true
    setSaving(true)
    try { await action() }
    finally { mutating.current = false; setSaving(false) }
  }
  const load = useCallback(async () => {
    const requestId = ++loadingId.current
    try {
      const [r, g, rg] = await Promise.all([
        api<Rule[]>('GET', `/rules${scopeAll ? '?all=1' : ''}`),
        api<Group[]>('GET', '/groups'),
        api<NamedGroup[]>('GET', '/rulegroups'),
      ])
      if (requestId !== loadingId.current) return
      setRules(ofUser ? r.filter((x) => x.user_id === ofUser.id) : r)
      setGroups(g)
      setRuleGroups(rg)
    } catch (e) {
      if (requestId === loadingId.current) message.error(errMsg(e))
    } finally {
      if (requestId === loadingId.current) setLoading(false)
    }
  }, [scopeAll, ofUser, message])

  // 规则状态由节点上报，这里定时刷新
  useEffect(() => {
    void load()
    return () => { loadingId.current++; diagnosticId.current++ }
  }, [load])
  useVisibleInterval(load, 10000)

  const refresh = async () => {
    setLoading(true)
    await Promise.all([load(), reloadUser()])
  }

  // ---------- 派生数据 ----------

  const groupById = useMemo(() => Object.fromEntries(groups.map((g) => [g.id, g])), [groups])
  const gname = (id: number) => groupById[id]?.name ?? `#${id}`
  const countIn = (gid: number) => rules.filter((r) => r.group_id === gid).length

  const shown = useMemo(() => {
    const kw = search.trim().toLowerCase()
    return rules.filter((r) => {
      if (filter !== 'all' && r.group_id !== filter) return false
      if (!kw) return true
      return [r.name, r.targets, String(r.listen_port), groupById[r.in_group_id]?.name, groupById[r.out_group_id]?.name, r.username]
        .some((x) => x && x.toLowerCase().includes(kw))
    })
  }, [rules, filter, search, groupById])

  useEffect(() => setPage(1), [filter, search])

  const inOpts = groups.filter((g) => g.type === 'in').map((g) => ({ value: g.id, label: <GroupLabel g={g} /> }))

  // 出口选项要遵守入口的直接转发策略、限制出口，以及出口的限制入口
  const outOptsFor = (inId?: number) => {
    const inG = inId ? groupById[inId] : undefined
    const outs = groups
      .filter((g) => isOutType(g.type))
      .filter((g) => !inG || (g.personal && inG.split_out_policy ? !inG.no_personal : !inG.allowed_out.length || inG.allowed_out.includes(g.id)))
      .filter((g) => !inG || !g.allowed_in.length || g.allowed_in.includes(inG.id))
      .map((g) => ({ value: g.id, label: <Space size={4}>#{g.id} <GroupLabel g={g} /></Space> }))
    const direct = { value: 0, label: '#0 不使用隧道，直接转发' }
    if (!inG) return [direct, ...outs]
    if (inG.direct_policy === 2) return [direct]
    return inG.direct_policy === 1 ? [direct, ...outs] : outs
  }
  const ruleGroupOpts = [{ value: 0, label: '未分组' }, ...ruleGroups.map((g) => ({ value: g.id, label: g.name }))]

  // ---------- 单条规则 ----------

  const draftOf = (r: Partial<Rule>): Draft => ({
      out_group_id: 0, lb: 'random', accept_pp: false, send_pp: 0, ip_limit: 0, conn_limit: 0,
      group_id: typeof filter === 'number' ? filter : 0,
      ...r,
      tls: r.tls_unsupported ? { mode: 1 } : r.tls,
      speed_mbps: r.speed_limit ? +(r.speed_limit / MBPS).toFixed(2) : 0,
      enabled: !r.paused,
    })
  const openEdit = (r: Partial<Rule>) => setDraft(draftOf(r))
  const rawSettings = (d: Draft) => JSON.stringify({
    name: d.name, in_group_id: d.in_group_id, out_group_id: d.out_group_id,
    listen_port: d.listen_port ?? 0, dest: d.targets?.split('\n'), dest_policy: d.lb === 'roundrobin' ? 'round' : d.lb,
    speed_limit: Math.round((d.speed_mbps || 0) * MBPS), accept_proxy_protocol: d.accept_pp ? 1 : 0,
    proxy_protocol: translatePP(d.send_pp), ip_limit: d.ip_limit, connection_limit: d.conn_limit,
    group_id: d.group_id, paused: !d.enabled, tls: d.tls,
  }, null, 2)
  const set = (patch: Draft) => setDraft((d) => ({ ...d, ...patch }))
  const draftIn = draft?.in_group_id ? groupById[draft.in_group_id] : undefined

  const pickIn = (id: number) => {
    // 换入口后，原来选的出口可能不再允许
    const allowed = outOptsFor(id).map((o) => o.value)
    set({ in_group_id: id, out_group_id: allowed.includes(draft?.out_group_id ?? 0) ? draft?.out_group_id : allowed[0] })
  }

  const save = async () => {
    if (!draft) return
    if (draft.tls_unsupported && draft.tls?.mode !== 1) return message.error('请配置独立 TLS 入站后保存')
    if (!draft.name?.trim()) return message.error('请填写名称')
    if (!draft.in_group_id) return message.error('请选择入口')
    if (!draft.targets?.trim()) return message.error('请填写目标地址')
    const { speed_mbps, enabled, ...rest } = draft
    const body = {
      ...rest,
      expected_updated_at: draft.id ? draft.updated_at : undefined,
      listen_port: draft.listen_port || 0,
      speed_limit: Math.round((speed_mbps || 0) * MBPS),
      ip_limit: draft.ip_limit || 0,
      conn_limit: draft.conn_limit || 0,
      paused: !enabled,
    }
    try {
      if (draft.id) await api('PUT', `/rules/${draft.id}`, body)
      else await api('POST', '/rules', body)
      message.success('保存成功')
      setDraft(null)
      load()
    } catch (e) {
      message.error(errMsg(e))
    }
  }

  // 诊断：让入口节点实际连一次目标，走和真实转发相同的路径
  const runDiag = async (r: Rule) => {
    const id = ++diagnosticId.current
    setDiag({ rule: r, nodes: null })
    try {
      const res = await api<{ nodes: DiagNode[] }>('POST', `/rules/${r.id}/diagnose`)
      if (id === diagnosticId.current) setDiag({ rule: r, nodes: res.nodes })
    } catch (e) {
      if (id !== diagnosticId.current) return
      message.error(errMsg(e))
      setDiag(null)
    }
  }

  // ---------- 批量操作 ----------

  const showErrors = (title: string, errors: string[]) =>
    modal.warning({ title, content: errors.map((e) => <div key={e}>{e}</div>), width: 520 })

  const batch = async (action: string, value = 0, ids = selected) => {
    try {
      const res = await api<BatchResult>('POST', '/rules/batch_action', { ids, action, value })
      if (res.errors.length) showErrors(`${res.done} 条成功，${res.errors.length} 条失败`, res.errors)
      else message.success(`已处理 ${res.done} 条规则`)
      if (action === 'delete') setSelected([])
      load()
      return true
    } catch (e) {
      message.error(errMsg(e))
      return false
    }
  }

  // need 在没有勾选规则时提示并返回 true
  const need = () => {
    if (selected.length) return false
    message.info('请先勾选规则')
    return true
  }
  const confirmBatch = (title: string, action: string, content?: string) => {
    if (need()) return
    modal.confirm({ title, content, onOk: () => batch(action) })
  }

  const openExport = () => {
    const src = selected.length ? rules.filter((r) => selected.includes(r.id)) : shown
    if (!src.length) return message.info('没有可导出的规则')
    if (src.some(r => r.tls_unsupported)) return message.warning('所选规则含已停用的 TLS 配置，请先改为独立 TLS 或仅勾选可导出的规则')
    setWithSecrets(false)
    setExportRows(src)
  }
  const hasSecrets = exportRows?.some((r) => !!r.tls?.key)
  const exportText = exportRows?.map((r) => {
    const redacted = !!r.tls?.key && !withSecrets
    return JSON.stringify({
      name: r.name, in_group_id: r.in_group_id, out_group_id: r.out_group_id,
      listen_port: r.listen_port, dest: r.targets.split('\n'), dest_policy: r.lb === 'roundrobin' ? 'round' : r.lb, speed_limit: r.speed_limit,
      accept_proxy_protocol: r.accept_pp ? 1 : 0, proxy_protocol: translatePP(r.send_pp), ip_limit: r.ip_limit, connection_limit: r.conn_limit,
      paused: r.paused, group_id: r.group_id, group_name: r.group_name,
      tls: redacted ? { ...r.tls, key: undefined, cert: undefined } : r.tls,
      requires_tls_key: redacted || undefined,
    })
  }).join('\n') ?? ''

  const openImport = () => {
    setImportErrors([])
    setImp({ out_group_id: 0, lines: '' })
    setImportOpen(true)
  }
  const runImport = async () => {
    const text = imp.lines.trim()
    if (!text) return message.error('请填写批量规则')
    let body: Record<string, unknown> = { in_group_id: imp.in_group_id, out_group_id: imp.out_group_id }
    if (imp.update) {
      if (!imp.in_group_id) return message.error('请选择入口')
      body.mode = 'update'
    } else if (imp.defaults?.trim()) {
      try { body.defaults = JSON.parse(imp.defaults) }
      catch { return message.error('JSON 设置格式错误') }
    }
    if (text.startsWith('[')) {
      try {
        body = { ...body, rules: JSON.parse(text) }
      } catch {
        return message.error('JSON 格式错误')
      }
    } else body = { ...body, lines: imp.lines }
    try {
      const res = await api<BatchResult>('POST', '/rules/batch', body)
      message.success(imp.update ? `已修改 ${res.updated} 条规则` : `已导入 ${res.created} 条规则`)
      setImportErrors(res.errors)
      if (!res.errors.length) setImportOpen(false)
      load()
    } catch (e) {
      message.error(errMsg(e))
    }
  }

  // 只把填了的项发给后端，留空的项保持每条规则原来的设置
  const runSwitch = async () => {
    if (!sw) return
    const fields: Record<string, unknown> = {}
    if (sw.in_group_id !== undefined) fields.in_group_id = sw.in_group_id
    if (sw.out_group_id !== undefined) fields.out_group_id = sw.out_group_id
    if (sw.lb !== undefined) fields.lb = sw.lb
    if (sw.accept_pp !== undefined) fields.accept_pp = sw.accept_pp
    if (sw.send_pp !== undefined) fields.send_pp = sw.send_pp
    if (sw.speed_mbps != null) fields.speed_limit = Math.round(sw.speed_mbps * MBPS)
    if (sw.ip_limit != null) fields.ip_limit = sw.ip_limit
    if (sw.conn_limit != null) fields.conn_limit = sw.conn_limit
    if (sw.group_id !== undefined) fields.group_id = sw.group_id
    if (!Object.keys(fields).length) return message.info('没有填写要更改的项')
    try {
      const res = await api<BatchResult>('POST', '/rules/batch_action', { ids: selected, action: 'update', fields })
      if (res.errors.length) showErrors(`${res.done} 条成功，${res.errors.length} 条失败`, res.errors)
      else message.success(`已更新 ${res.done} 条规则`)
      setSw(null)
      load()
    } catch (e) {
      message.error(errMsg(e))
    }
  }
  const pauseSelected = async (action: 'pause' | 'resume') => {
    if (await batch(action)) setSw(null)
  }

  const groupAct = async (fn: () => Promise<unknown>) => {
    try {
      await fn()
      load()
    } catch (e) {
      message.error(errMsg(e))
    }
  }

  // ---------- 表格 ----------

  const cmp = (a?: string, b?: string) => (a ?? '').localeCompare(b ?? '', 'zh-CN')
  const columns: ColumnsType<Rule> = [
    {
      title: '规则名',
      dataIndex: 'name',
      sorter: (a, b) => cmp(a.name, b.name),
      render: (n: string, r) => (
        <Space size={4}>
          {n}
          {r.tls_unsupported && <Tag color="warning">TLS 配置已停用</Tag>}
          {r.tls?.mode === 1 && <Tag color="blue">独立 TLS</Tag>}
          {(r.accept_pp || r.send_pp > 0) && <Tag>PP</Tag>}
          {r.speed_limit > 0 && <Tag color="orange">{fmtSpeed(r.speed_limit)}</Tag>}
        </Space>
      ),
    },
    ...(all ? [{ title: '用户', dataIndex: 'username', sorter: (a: Rule, b: Rule) => cmp(a.username, b.username) }] : []),
    {
      title: '入口',
      sorter: (a, b) => cmp(gname(a.in_group_id), gname(b.in_group_id)) || a.listen_port - b.listen_port,
      render: (_, r) => {
        const addr = groupById[r.in_group_id]?.connect_addr?.split('\n')[0]
        return (
          <>
            {gname(r.in_group_id)}
            <div>
              <Typography.Text
                type="secondary"
                copyable={addr ? { text: `${addr}:${r.listen_port}` } : false}
                style={{ fontSize: 12 }}
              >
                {addr ? `${addr}:${r.listen_port}` : `端口 ${r.listen_port}`}
              </Typography.Text>
            </div>
          </>
        )
      },
    },
    {
      title: '出口',
      sorter: (a, b) => cmp(gname(a.out_group_id), gname(b.out_group_id)),
      render: (_, r) => (
        <>
          {r.out_group_id ? gname(r.out_group_id) : '直接转发'}
          <div style={{ fontSize: 12, opacity: 0.65 }}>{r.targets.split('\n').join(', ')}</div>
        </>
      ),
    },
    { title: '已用流量', dataIndex: 'traffic_used', sorter: (a, b) => a.traffic_used - b.traffic_used, render: fmtGiB },
    {
      title: '状态',
      dataIndex: 'status',
      filters: Object.entries(statusTag).map(([value, t]) => ({ value, text: t.text })),
      onFilter: (v, r) => r.status === v,
      render: (s: Rule['status'], r) => (
        <Tooltip title={r.status_msg || (s === 'unsynced' ? '入口节点尚未同步，或用户已过期/流量不足/无权使用该线路' : '')}>
          <Tag color={statusTag[s].color}>{statusTag[s].text}</Tag>
        </Tooltip>
      ),
    },
    {
      title: '操作',
      render: (_, r) => (
        <Space size={4}>
          <Tooltip title="诊断"><Button disabled={r.tls_unsupported} aria-label="诊断" icon={<BugOutlined />} onClick={() => runDiag(r)}/></Tooltip>
          {!adminView && <Tooltip title="复制"><Button disabled={r.tls_unsupported} aria-label="复制" icon={<CopyOutlined />} onClick={() => openEdit({...r,id:undefined,listen_port:0})}/></Tooltip>}
          <Tooltip title="编辑"><Button aria-label="编辑" icon={<EditOutlined />} onClick={() => openEdit(r)}/></Tooltip>
          <Tooltip title="高级编辑"><Button aria-label="高级编辑" icon={<CodeOutlined />} onClick={() => {openEdit(r);setRawRule(rawSettings(draftOf(r)))}}/></Tooltip>
          <Tooltip title={r.paused?'启动':'暂停'}><Button disabled={r.tls_unsupported} aria-label={r.paused?'启动':'暂停'} icon={r.paused?<PlayCircleOutlined/>:<PauseCircleOutlined/>} onClick={() => batch(r.paused ? 'resume' : 'pause', 0, [r.id])}/></Tooltip>
          <Popconfirm title={`删除规则「${r.name}」？`} onConfirm={() => batch('delete', 0, [r.id])}>
            <Button aria-label="删除" danger icon={<DeleteOutlined />}/>
          </Popconfirm>
        </Space>
      ),
    },
  ]

  const filterTag = (key: number | 'all', label: string) => (
    <Tag.CheckableTag key={key} checked={filter === key} onChange={() => setFilter(key)}>
      {label}
    </Tag.CheckableTag>
  )
  const float = (icon: React.ReactNode, description: string, onClick: () => void) => (
    <FloatButton icon={icon} description={description} onClick={onClick} />
  )
  const openSwitch = () => !need() && setSw({})

  return (
    <Card className="rules-card"
      title={
        <Space size={16} wrap style={{ padding: '16px 0' }}>
          <span>{adminView ? `找到 ${shown.length} 条规则` : '我的转发规则'}</span>
          {adminView && <Button onClick={onBack}>返回所有用户</Button>}
          <Button icon={<SearchOutlined />} type={search ? 'primary' : 'default'} onClick={() => setSearchOpen(true)}>
            搜索规则
          </Button>
          <Button icon={<SyncOutlined />} onClick={refresh}>刷新</Button>
          <Button icon={<BarChartOutlined />} onClick={() => setStatsOpen(true)}>统计数据</Button>
        </Space>
      }
    >
      <Space className="rule-info" wrap size={[14, 8]} style={{ marginBottom: 14 }}>
        {!adminView && (
          <>
            <Tag style={{ margin: 0 }}>流量: {user.traffic_limit ? fmtTraffic(user.traffic_used, user.traffic_limit) : fmtGiB(user.traffic_used)}</Tag>
            <Tag style={{ margin: 0 }}>到期: {fmtTime(user.expire_at)}</Tag>
            <Tag style={{ margin: 0 }}>规则数: {rules.length}<span className={user.max_rules ? '' : 'unlimited'}> / {user.max_rules || '不限'}</span></Tag>
          </>
        )}
        {ofUser && <Tag style={{ margin: 0 }}>用户: {ofUser.username} (#{ofUser.id})</Tag>}
        <Button size="small" type="dashed" icon={<SettingOutlined />} onClick={() => setGroupsOpen(true)}>
          管理分组
        </Button>
        <span>
          {filterTag('all', '全部')}
          {filterTag(0, `未分组 (${countIn(0)})`)}
          {ruleGroups.map((g) => filterTag(g.id, `${g.name} (${countIn(g.id)})`))}
        </span>
      </Space>
      <div>
        <Space className={adminView ? undefined : "rule-actions"} wrap size={[14, 8]} style={{ marginBottom: 14 }}>
          {!adminView && <Button icon={<FileAddOutlined />} onClick={() => openEdit({})}>添加规则</Button>}
          {!adminView && <Button icon={<FileAddOutlined />} onClick={openImport}>批量导入</Button>}
          <Button icon={<CopyOutlined />} onClick={openExport}>批量导出</Button>
          <Button icon={<CheckSquareOutlined />} onClick={openSwitch}>批量切换</Button>
          <Button icon={<FireOutlined />} onClick={() => confirmBatch(`清空选中的 ${selected.length} 条规则的已用流量？`, 'reset_traffic', '只清零规则自身的统计，不会退还账户已扣的流量。')}>
            清空流量
          </Button>
          <Button icon={<DeleteOutlined />} onClick={() => confirmBatch(`删除选中的 ${selected.length} 条规则？`, 'delete')}>
            删除选中
          </Button>
        </Space>
      </div>
      <Table
        rowKey="id"
        columns={columns}
        dataSource={shown}
        loading={loading}
        scroll={{ x: 'max-content' }}
        rowSelection={{ selectedRowKeys: selected, onChange: (keys) => setSelected(keys as number[]) }}
        pagination={{
          showSizeChanger: true,
          pageSizeOptions: [10, 20, 50, 100, 200, 500, 1000],
          current: page,
          pageSize,
          // 条数在 10 条以内也显示分页条，否则选了 10 条/页之后就没法再改回来
          hideOnSinglePage: false,
          showTotal: (t) => `共 ${t} 条`,
          onChange: (p, size) => {
            if (size !== pageSize) {
              setPageSize(size)
              setPage(1)
              try {
                localStorage.setItem(PAGE_SIZE_KEY, String(size))
              } catch {}
            } else setPage(p)
          },
        }}
      />

      {!adminView && (
        <FloatButton.Group shape="square" style={{ insetInlineEnd: 24, insetBlockEnd: 48, maxHeight: 'calc(100dvh - 120px)', overflowY: 'auto', overscrollBehavior: 'contain' }}>
          {float(<FolderAddOutlined />, '分组', () => setGroupsOpen(true))}
          {float(<FileAddOutlined />, '单条', () => openEdit({}))}
          {float(<FileAddOutlined />, '批量', openImport)}
          {float(<CopyOutlined />, '导出', openExport)}
          {float(<CheckSquareOutlined />, '切换', openSwitch)}
          {float(<FireOutlined />, '流量', () => confirmBatch(`清空选中的 ${selected.length} 条规则的已用流量？`, 'reset_traffic'))}
          {float(<PauseCircleOutlined />, '暂停', () => !need() && batch('pause'))}
          {float(<PlayCircleOutlined />, '启动', () => !need() && batch('resume'))}
          {float(<DeleteOutlined />, '删除', () => confirmBatch(`删除选中的 ${selected.length} 条规则？`, 'delete'))}
        </FloatButton.Group>
      )}

      {/* 添加 / 编辑规则 */}
      <Modal
        title={draft?.id ? '编辑规则' : '添加规则'}
        open={!!draft} centered closable={false}
        confirmLoading={saving}
        onOk={() => submit(save)}
        onCancel={() => !saving && setDraft(null)}
        width={416}
        className="tight-form rule-editor"
        destroyOnClose
      >
        {draft && (
          <>
            {draft.tls_unsupported && <Alert type="warning" showIcon message="旧版或无效 TLS 配置已停用" description="请为此规则配置独立端口、SNI 和证书，并检查回源设置。保存将替换原有 TLS 配置。" />}
            <Field
              label="名称"
              extra={
                <a style={{ fontWeight: 400, marginLeft: 52 }} onClick={() => setTls(draft.tls ?? { mode: 0 })}>
                  TLS 入站: {tlsModes[draft.tls?.mode ?? 0]}
                </a>
              }
            >
              <Input value={draft.name} onChange={(e) => set({ name: e.target.value })} maxLength={64} />
            </Field>
            <Field label="入口">
              <Select style={{ width: '100%' }} options={inOpts} value={draft.in_group_id} onChange={pickIn} />
            </Field>
            {draftIn && (
              <Field label="入口信息">
                <div style={{ border: '1px solid rgba(150,150,150,0.25)', borderRadius: 8, padding: '6px 10px' }}>
                  <Space size={[4, 4]} wrap>
                    {draftIn.block_udp && <Tag color="error" style={{ margin: 0 }}>屏蔽 UDP</Tag>}
                    {draftIn.direct_policy === 2 && <Tag color="warning" style={{ margin: 0 }}>强制直接转发</Tag>}
                    {draftIn.direct_policy === 0 && <Tag style={{ margin: 0 }}>禁止直接转发</Tag>}
                    <Tag style={{ margin: 0 }}>端口范围 {draftIn.port_range || '2000-65535'}</Tag>
                    {draftIn.blocked_protocol?.length ? <Tag color="orange">屏蔽协议 {draftIn.blocked_protocol.join('、')}</Tag> : null}
                    {draftIn.blocked_host?.length ? <Tag color="orange">屏蔽域名 {draftIn.blocked_host.join('、')}</Tag> : null}
                    {draftIn.allowed_host?.length ? <Tag color="blue">仅允许域名 {draftIn.allowed_host.join('、')}</Tag> : null}
                    {draftIn.blocked_path?.length ? <Tag color="orange">屏蔽路径 {draftIn.blocked_path.join('、')}</Tag> : null}
                    {draftIn.tls_inbound_policy ? <Tag color="blue">{draftIn.tls_inbound_policy === 2 ? '强制 TLS，仅管理员可用' : '强制 TLS 入站'}</Tag> : null}
                  </Space>
                </div>
              </Field>
            )}
            <Field label="监听端口">
              <div style={{display:'flex',gap:8, marginBottom: 28}}>
                <InputNumber
                  min={1} max={65535} placeholder="留空则随机" style={{ width: "100%", minWidth: 0 }}
                  value={draft.listen_port || null} onChange={(v) => set({ listen_port: v ?? 0 })}
                />
                {draftIn && (
                  <Tag
                    color={draft.enabled ? 'success' : 'default'}
                    style={{ cursor: 'pointer', margin: 0, userSelect: 'none' }}
                    onClick={() => set({ enabled: !draft.enabled })}
                  >
                    {draft.enabled ? '保存后启用规则' : '保存后暂停规则'}
                  </Tag>
                )}
              </div>
            </Field>
            {draftIn?.connect_addr && (
              <Field label="连接信息">
                <Typography.Text type="secondary" style={{ whiteSpace: 'pre-wrap' }}>{draftIn.connect_addr}</Typography.Text>
              </Field>
            )}
            {draftIn && (
              <Field label="出口">
                <Select style={{ width: '100%' }} options={outOptsFor(draft.in_group_id)} value={draft.out_group_id} onChange={(v) => set({ out_group_id: v })} />
              </Field>
            )}
            <Field label="目标地址">
              <Input.TextArea
                rows={5} value={draft.targets} onChange={(e) => set({ targets: e.target.value })}
                placeholder={'一行一个，空行会被忽略，格式如下:\n\n1.2.3.4:5678\n[2001::]:80\nexample.com:443'}
              />
            </Field>
            <Collapse
              items={[
                {
                  key: 'adv',
                  label: '高级选项',
                  children: (
                    <>
                      <Field label="负载均衡策略">
                        <Select style={{ width: '100%' }} options={lbOpts} value={draft.lb} onChange={(v) => set({ lb: v })} />
                      </Field>
                      <Field label="接受 Proxy Protocol" tip="入口前面还有一层会发送 Proxy Protocol 头的代理时开启（v1/v2 自动识别）。开启后，不带这个头的连接会被拒绝。仅对 TCP 生效。">
                        <Select
                          style={{ width: '100%' }} value={draft.accept_pp ? 1 : 0} onChange={(v) => set({ accept_pp: v === 1 })}
                          options={[{ value: 0, label: '关闭' }, { value: 1, label: '开启' }]}
                        />
                      </Field>
                      <Field label="发送 Proxy Protocol" tip="连接目标时先发送 Proxy Protocol 头，把客户端真实 IP 告诉目标。目标必须支持对应协议。选择 TCP+UDP 时会为每个 UDP 报文加上 v2 头。">
                        <Select
                          style={{ width: '100%' }} value={draft.send_pp} onChange={(v) => set({ send_pp: v })}
                          options={sendOptions}
                        />
                      </Field>
                      <Field label="规则限速" tip="0 表示不限。与用户限速叠加，每个入口单独计算。">
                        <InputNumber min={0} addonAfter="Mbps" style={{ width: '100%' }} value={draft.speed_mbps} onChange={(v) => set({ speed_mbps: v ?? 0 })} />
                      </Field>
                      <Field label="IP 限制" tip="本规则同时在线的来源 IP 数，0 表示不限。">
                        <InputNumber min={0} precision={0} style={{ width: '100%' }} value={draft.ip_limit} onChange={(v) => set({ ip_limit: v ?? 0 })} />
                      </Field>
                      <Field label="连接数限制" tip="本规则的并发连接数，0 表示不限。">
                        <InputNumber min={0} precision={0} style={{ width: '100%' }} value={draft.conn_limit} onChange={(v) => set({ conn_limit: v ?? 0 })} />
                      </Field>
                      <Button type="link" style={{ padding: 0, marginBottom: 8 }} onClick={() => setRawRule(rawSettings(draft))}>高级编辑 JSON</Button>
                      <Field label="分组">
                        <Select style={{ width: '100%' }} options={ruleGroupOpts} value={draft.group_id} onChange={(v) => set({ group_id: v })} />
                      </Field>
                    </>
                  ),
                },
              ]}
            />
          </>
        )}
      </Modal>

      <Modal title="规则高级编辑" open={rawRule !== null} onCancel={() => setRawRule(null)} okText="应用到表单" onOk={() => {
        try {
          const r = JSON.parse(rawRule || '')
          if (!r || typeof r !== 'object' || Array.isArray(r)) throw Error('请输入规则对象')
          if (r.requires_tls_key) throw Error('请补齐已省略的证书和私钥，再移除 requires_tls_key')
          if (r.dest !== undefined) r.targets = r.dest.join('\n')
          if (r.proxy_protocol !== undefined) r.send_pp = translatePP(r.proxy_protocol)
          if (r.accept_proxy_protocol !== undefined) {
            if (![0,1].includes(r.accept_proxy_protocol)) throw Error('接受 Proxy Protocol 应为 0 或 1')
            r.accept_pp = !!r.accept_proxy_protocol
          }
          if (r.connection_limit !== undefined) r.conn_limit = r.connection_limit
          if (r.dest_policy !== undefined) r.lb = r.dest_policy === 'round' ? 'roundrobin' : r.dest_policy
          for (const k of ['dest','dest_policy','accept_proxy_protocol','proxy_protocol','connection_limit']) delete r[k]
          if (r.tls) {
            if (typeof r.tls !== 'object' || Array.isArray(r.tls)) throw Error('TLS 配置应为对象')
            if (![0,1].includes(r.tls.mode ?? 1) || (r.tls.shared_type ?? 0) !== 0 ||
                ['uid','share_port','parent_port','shared_uid'].some(k => k in r.tls)) throw Error('只支持独立 TLS 入站')
            if ('origin_fetch' in r.tls || 'shaping' in r.tls) throw Error('请通过批量导入转换回源和整流设置，或使用 origin_tls、origin_name 和 shape')
            for (const k of ['cert','key']) if (Array.isArray(r.tls[k])) r.tls[k] = r.tls[k].join('\n')
            if (r.tls.mode == null) r.tls.mode = 1
            if (r.tls.alpn != null && !Array.isArray(r.tls.alpn)) throw Error('ALPN 应为数组')
            if (r.tls.shape != null && !Array.isArray(r.tls.shape)) throw Error('整流选项应为数组')
          }
          if (r.name != null && typeof r.name !== 'string' || r.targets != null && typeof r.targets !== 'string') throw Error('名称和目标应为文本')
          set({ ...r, id: draft?.id, user_id: draft?.user_id, enabled: r.paused === undefined ? draft?.enabled : !r.paused,
            speed_mbps: r.speed_limit === undefined ? draft?.speed_mbps : r.speed_limit / MBPS })
          setRawRule(null)
        } catch (err) { message.error(errMsg(err)) }
      }}>
        <Input.TextArea rows={16} value={rawRule || ''} onChange={(e) => setRawRule(e.target.value)} style={{ fontFamily: 'monospace' }} />
      </Modal>

      <Modal
        title="编辑 TLS 配置" open={!!tls} onCancel={() => setTls(null)} okText="保 存" className="tight-form" destroyOnClose
        onOk={() => {
          set({ tls: tls && tls.mode ? tls : null })
          setTls(null)
        }}
      >
        {tls && (
          <>
            <Field label="TLS 入站" inline>
              <Select
                style={{ width: 200, textAlign: 'left' }} value={tls.mode} onChange={(mode) => setTls({ mode })}
                options={tlsModes.map((label, value) => ({ value, label }))}
              />
            </Field>
            {tls.mode === 0 && (
              <Typography.Paragraph type="secondary">
                未开启时，入口原样转发 TCP 数据。客户端和目标之间的 TLS（如 HTTPS）不受影响，照常透传。
              </Typography.Paragraph>
            )}
            {tls.mode === 1 && (
              <>
                <Typography.Paragraph type="secondary">
                  入口完成 TLS 握手，可选择是否使用 TLS 连接源站。仅支持 TCP。
                </Typography.Paragraph>
                <Field label="SNI" tip="只接受带有这些 SNI 的连接，多个用逗号分隔。">
                  <Input placeholder="example.com" disabled={tls.empty_sni} value={tls.sni} onChange={(e) => setTls({ ...tls, sni: e.target.value })} />
                </Field>
                <Field label="不校验 SNI" inline><Switch checked={!!tls.empty_sni} onChange={(v) => setTls({ ...tls, empty_sni: v, force_empty_sni: v && tls.force_empty_sni })} /></Field>
                <Field label="拒绝带 SNI 的连接" inline><Switch disabled={!tls.empty_sni} checked={!!tls.force_empty_sni} onChange={(v) => setTls({ ...tls, force_empty_sni: v })} /></Field>
                <Field label="TLS 回源" inline><Switch checked={!!tls.origin_tls} onChange={(v) => setTls({ ...tls, origin_tls: v, origin_name: v ? tls.origin_name : undefined })} /></Field>
                {tls.origin_tls && <Field label="回源证书域名"><Input value={tls.origin_name} placeholder="默认使用目标主机名，校验源站证书" onChange={(e) => setTls({ ...tls, origin_name: e.target.value.trim() })} /></Field>}
                <Field label="响应整流">
                  <Select mode="multiple" style={{width:'100%'}} placeholder="默认关闭" value={tls.shape ?? []} onChange={(shape) => setTls({ ...tls, shape })}
                    options={[{value:1,label:'阻断 TLS 1.2 及以下'},{value:2,label:'阻断 TLS'},{value:3,label:'阻断非 101 的 HTTP/1 响应'},{value:4,label:'阻断 HTTP 101'},{value:2000,label:'IPv6 入站跳过整流'}]} />
                </Field>
                <Collapse
                  items={[
                    {
                      key: 'cert',
                      label: '证书与 ALPN（可选）',
                      children: (
                        <>
                          <Field label="ALPN" tip="不为空时，只接受支持其中之一的客户端。多个用逗号分隔，例如 h2,http/1.1">
                            <Input value={(tls.alpn ?? []).join(',')} onChange={(e) => setTls({ ...tls, alpn: e.target.value.split(',').map((x) => x.trim()).filter(Boolean) })} />
                          </Field>
                          <Field label="证书 (PEM)" tip="留空时节点使用临时自签证书。正式环境请配置客户端信任的证书。">
                            <Input.TextArea rows={3} placeholder="-----BEGIN CERTIFICATE-----" value={tls.cert} onChange={(e) => setTls({ ...tls, cert: e.target.value })} />
                          </Field>
                          <Field label="私钥 (PEM)">
                            <Input.TextArea rows={3} placeholder="-----BEGIN PRIVATE KEY-----" value={tls.key} onChange={(e) => setTls({ ...tls, key: e.target.value })} />
                          </Field>
                        </>
                      ),
                    },
                  ]}
                />
              </>
            )}
          </>
        )}
      </Modal>

      <Modal title={<Space>{imp.update?'批量导入（修改）':'批量导入'}
        <Tooltip title={imp.update?'切换为批量导入':'切换为批量导入（修改）'}>
          <Button type="link" size="small" aria-label="切换导入模式" icon={<SwapOutlined />} onClick={() => {setImp({...imp,update:!imp.update});setImportErrors([])}}/>
        </Tooltip></Space>} okText={imp.update?'确认修改':'确定'} open={importOpen} centered closable={false} confirmLoading={saving} onOk={() => submit(runImport)} onCancel={() => !saving && setImportOpen(false)} width={416} className="tight-form rule-import" destroyOnClose>
        <Field label="入口">
          <Select style={{ width: '100%' }} options={inOpts} value={imp.in_group_id} onChange={(v) => setImp({ ...imp, in_group_id: v, out_group_id: outOptsFor(v)[0]?.value ?? 0 })} />
        </Field>
        {!imp.update && imp.in_group_id && (
          <Field label="出口">
            <Select style={{ width: '100%' }} options={outOptsFor(imp.in_group_id)} value={imp.out_group_id} onChange={(v) => setImp({ ...imp, out_group_id: v })} />
          </Field>
        )}
        {imp.update && <Alert style={{marginBottom:12}} type="warning" message="按所选入口和监听端口修改我的现有规则。未匹配的行不会新增，未填写的字段保留。"/>}
        <Field label="批量规则">
          <Input.TextArea rows={6} placeholder="支持逐行 JSON、JSON 数组和旧版规则。缺少设备组时请先选择入口。" value={imp.lines} onChange={(e) => setImp({ ...imp, lines: e.target.value })} />
        </Field>
        <Collapse
          items={[
            {
              key: 'json',
              label: imp.update ? '批量导入（修改）使用说明' : 'JSON 设置',
              children: imp.update ? '每行填写一条 JSON 规则或名称#监听端口#目标地址#目标端口，必须有监听端口。' : <>
                <Input.TextArea rows={6} placeholder={'例如 {"dest_policy":"round","connection_limit":20}'} value={imp.defaults} onChange={(e) => setImp({...imp,defaults:e.target.value})}/>
                <Typography.Text type="secondary">统一覆盖负载均衡、连接限制、代理协议、TLS 或暂停设置。迁移时可填写 <code>{'{"paused":true}'}</code>，核对后再启用。</Typography.Text>
              </>,
            },
          ]}
        />
        {importErrors.length > 0 && (
          <Alert style={{ marginTop: 12 }} type="warning" message="以下条目未导入" description={importErrors.map((e) => <div key={e}>{e}</div>)} />
        )}
      </Modal>

      <Modal
        title={`批量导出（${selected.length ? '选中的规则' : '当前列表全部规则'}）`}
        open={exportRows !== null}
        onCancel={() => { setExportRows(null); setWithSecrets(false) }}
        footer={
          <Button type="primary" onClick={() => copyText(exportText ?? '').then(() => message.success('已复制'), () => message.error('复制失败，请手动复制'))}>
            复制
          </Button>
        }
      >
        <p>逐行 JSON，包含暂停状态、规则分组和 TLS 设置。</p>
        {hasSecrets && <Alert type="warning" showIcon style={{ marginBottom: 12 }} message="含自有证书的规则默认省略密钥，导入前需补齐。" description={<Space><Switch checked={withSecrets} onChange={setWithSecrets} />导出证书和私钥，仅限安全保存</Space>} />}
        <Input.TextArea rows={14} readOnly value={exportText ?? ''} style={{ fontFamily: 'monospace' }} />
      </Modal>

      <Modal
        title={`批量切换（${selected.length} 条规则）`}
        open={!!sw}
        onCancel={() => setSw(null)}
        width={416}
        className="tight-form"
        destroyOnClose
        footer={
          <>
            <div style={{ display: 'flex', gap: 12, flexWrap: 'wrap', marginBottom: 12 }}>
              <Button icon={<PauseCircleOutlined />} onClick={() => pauseSelected('pause')}>批量暂停选中规则</Button>
              <Button icon={<PlayCircleOutlined />} onClick={() => pauseSelected('resume')}>批量恢复选中规则</Button>
            </div>
            <Space>
              <Button onClick={() => setSw(null)}>取 消</Button>
              <Button type="primary" loading={saving} onClick={() => submit(runSwitch)}>确 定</Button>
            </Space>
          </>
        }
      >
        {sw && (
          <>
            <Typography.Paragraph style={{ fontWeight: 600 }}>批量更改可能需要等待一段时间才能生效。</Typography.Paragraph>
            <Field label="入口 (留空不更新)">
              <Select
                allowClear style={{ width: '100%' }} options={inOpts} value={sw.in_group_id}
                onChange={(v) => setSw({ ...sw, in_group_id: v, out_group_id: v !== undefined && sw.out_group_id !== undefined && !outOptsFor(v).some((o) => o.value === sw.out_group_id) ? undefined : sw.out_group_id })}
              />
            </Field>
            <Field label="出口 (留空不更新)">
              <Select allowClear style={{ width: '100%' }} options={outOptsFor(sw.in_group_id)} value={sw.out_group_id} onChange={(v) => setSw({ ...sw, out_group_id: v })} />
            </Field>
            <Collapse
              items={[
                {
                  key: 'adv',
                  label: '高级选项 (留空不更新)',
                  children: (
                    <>
                      <Field label="负载均衡策略">
                        <Select allowClear style={{ width: '100%' }} options={lbOpts} value={sw.lb} onChange={(v) => setSw({ ...sw, lb: v })} />
                      </Field>
                      <Field label="接受 Proxy Protocol" tip="入口前面还有一层会发送 Proxy Protocol 头的代理时开启（v1/v2 自动识别）。开启后，不带这个头的连接会被拒绝。仅对 TCP 生效。">
                        <Select
                          allowClear style={{ width: '100%' }} value={sw.accept_pp === undefined ? undefined : sw.accept_pp ? 1 : 0}
                          onChange={(v) => setSw({ ...sw, accept_pp: v === undefined ? undefined : v === 1 })}
                          options={[{ value: 0, label: '关闭' }, { value: 1, label: '开启' }]}
                        />
                      </Field>
                      <Field label="发送 Proxy Protocol" tip="连接目标时先发送 Proxy Protocol 头，把客户端真实 IP 告诉目标。目标必须支持对应协议。选择 TCP+UDP 时会为每个 UDP 报文加上 v2 头。">
                        <Select
                          allowClear style={{ width: '100%' }} value={sw.send_pp} onChange={(v) => setSw({ ...sw, send_pp: v })}
                          options={sendOptions}
                        />
                      </Field>
                      <Field label="规则限速" tip="0 表示不限。与用户限速叠加，每个入口单独计算。">
                        <InputNumber min={0} addonAfter="Mbps" style={{ width: '100%' }} value={sw.speed_mbps} onChange={(v) => setSw({ ...sw, speed_mbps: v })} />
                      </Field>
                      <Field label="IP 限制" tip="本规则同时在线的来源 IP 数，0 表示不限。">
                        <InputNumber min={0} precision={0} style={{ width: '100%' }} value={sw.ip_limit} onChange={(v) => setSw({ ...sw, ip_limit: v })} />
                      </Field>
                      <Field label="连接数限制" tip="本规则的并发连接数，0 表示不限。">
                        <InputNumber min={0} precision={0} style={{ width: '100%' }} value={sw.conn_limit} onChange={(v) => setSw({ ...sw, conn_limit: v })} />
                      </Field>
                      <Field label="分组">
                        <Select allowClear style={{ width: '100%' }} options={ruleGroupOpts} value={sw.group_id} onChange={(v) => setSw({ ...sw, group_id: v })} />
                      </Field>
                    </>
                  ),
                },
              ]}
            />
          </>
        )}
      </Modal>

      <Modal title="搜索规则" open={searchOpen} onCancel={() => setSearchOpen(false)} footer={null} width={416}>
        <Input.Search
          allowClear autoFocus placeholder="规则名、端口、目标地址、入口或出口名称" defaultValue={search}
          onSearch={(v) => { setSearch(v); setSearchOpen(false) }}
        />
      </Modal>

      <Modal title="统计数据" open={statsOpen} onCancel={() => setStatsOpen(false)} footer={null} width={560}>
        <Typography.Paragraph>
          规则数: {rules.length}，已用流量合计: {fmtGiB(rules.reduce((s, r) => s + r.traffic_used, 0))}
        </Typography.Paragraph>
        <List
          size="small"
          header="流量最多的规则"
          dataSource={[...rules].sort((a, b) => b.traffic_used - a.traffic_used).slice(0, 10)}
          locale={{ emptyText: <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} /> }}
          renderItem={(r) => <List.Item extra={fmtGiB(r.traffic_used)}>{r.name}</List.Item>}
        />
      </Modal>

      <Modal title={diag ? `诊断 - ${diag.rule.name}` : ''} open={!!diag} onCancel={() => { diagnosticId.current++; setDiag(null) }} footer={null} width={560}>
        {diag && !diag.nodes && <Typography.Paragraph>正在让入口节点连接目标，最长需要几十秒…</Typography.Paragraph>}
        {diag?.nodes && !diag.nodes.length && (
          <Alert type="warning" message="这条规则的入口组里没有在线节点，无法诊断。" />
        )}
        {diag?.nodes?.map((n) => (
          <Card key={n.node} size="small" title={`入口节点: ${n.node}`} style={{ marginBottom: 12 }}>
            {n.err && <Typography.Text type="danger">{n.err}</Typography.Text>}
            {n.results?.map((x, i) => (
              <div key={i} style={{ display: 'flex', gap: 12, padding: '4px 0' }}>
                <Tag color={x.ok ? 'success' : 'error'} style={{ margin: 0 }}>{x.ok ? '正常' : '失败'}</Tag>
                <span style={{ flex: 1 }}>{x.target || '-'}</span>
                <span>{x.ok ? `${x.ms} ms` : x.err}</span>
              </div>
            ))}
          </Card>
        ))}
        {diag?.nodes && diag.nodes.length > 0 && (
          <Typography.Paragraph type="secondary" style={{ marginBottom: 0 }}>
            耗时是从入口发起、经出口（如果有）连到目标的总时间。开启连接复用时，不含入口到出口的握手。
          </Typography.Paragraph>
        )}
      </Modal>

      <Drawer title="分组管理" open={groupsOpen} onClose={() => setGroupsOpen(false)} width={300}>
        <Card title="现有分组列表" size="small" style={{ marginBottom: 16 }}>
          <List
            size="small"
            dataSource={ruleGroups}
            locale={{ emptyText: <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} /> }}
            renderItem={(g) => (
              <List.Item
                actions={[
                  <Popconfirm key="d" title="删除分组？组内规则会回到未分组。" onConfirm={() => groupAct(() => api('DELETE', `/rulegroups/${g.id}`))}>
                    <a style={{ color: '#ff4d4f' }}>删除</a>
                  </Popconfirm>,
                ]}
              >
                {g.name} ({countIn(g.id)})
              </List.Item>
            )}
          />
        </Card>
        <div style={{ fontSize: 12, marginBottom: 6 }}>新增分组</div>
        <Input placeholder="请输入分组名称" value={newGroup} onChange={(e) => setNewGroup(e.target.value)} maxLength={64} />
        <Button
          type="primary" style={{ margin: '10px 0 24px' }} disabled={!newGroup.trim()}
          onClick={() => groupAct(() => api('POST', '/rulegroups', { name: newGroup })).then(() => setNewGroup(''))}
        >
          添 加
        </Button>
        <div className="quote">若您对项目进行了添加/删除操作，分组的项目数量可能不会及时更新。可以点击"刷新"按钮更新。</div>
      </Drawer>
    </Card>
  )
}
