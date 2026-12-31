import { useEffect, useState } from 'react'
import { Alert, App, Button, Card, Grid, Input, Space, Table, Tag, Tooltip, Typography } from 'antd'
import { ReloadOutlined } from '@ant-design/icons'
import { api } from '../../api'
import { useAuth } from '../../App'
import { errMsg } from '../../util'

interface Device {
  id: number
  group_id: number
  name: string
  url: string
  online: boolean
  connected: boolean
  status: '' | 'manual' | 'failed' | 'pending' | 'moved'
  backup?: { primary: string; revision: number; ready?: string[]; failed?: string[]; save_error?: boolean }
}
interface Data {
  default_url: string
  policy: { url: string; nodes: number[] | null; revision: number; backups?: string[] | null }
  devices: Device[]
}

function addressStatus(device: Device, target: string, selected: boolean) {
  if (!device.online) return <Tag>离线，待确认</Tag>
  if (!device.url) return <Tag>未上报地址</Tag>
  if (device.status === 'manual') return <Tag>本机指定</Tag>
  if (device.status === 'failed' && selected && device.url !== target) return <Tag color="warning">迁移未完成</Tag>
  if (device.backup && device.url !== device.backup.primary) {
    return <Tooltip title={'主地址 ' + device.backup.primary}>
      <Tag color={device.connected ? 'blue' : 'warning'}>{device.connected ? '使用备用地址' : '备用地址重连中'}</Tag>
    </Tooltip>
  }
  if (device.url === target) return device.connected ? <Tag color="success">已连接目标</Tag> : <Tag color="processing">等待控制连接</Tag>
  return selected ? <Tag color="processing">等待迁移</Tag> : <Tag>沿用原地址</Tag>
}

function backupStatus(d: Device, policy: Data['policy']) {
  if (!d.online) return <Tag>待上线</Tag>
  if (d.status === 'manual') return <Tag>本机管理</Tag>
  const report = d.backup
  if (!report) return <Tooltip title="需使用 0.19.1 及以上版本的 HTTPS 节点"><Tag>未上报</Tag></Tooltip>
  if (report.save_error) return <Tag color="error">本机保存失败</Tag>
  if (report.revision !== policy.revision) return <Tag color="processing">等待同步</Tag>
  const urls = (policy.backups || []).filter(u => u !== report.primary)
  if (!urls.length) return <Tag>无其他地址</Tag>
  const ready = report.ready?.length || 0
  const failed = report.failed?.length || 0
  const details = urls.map(u => <div key={u} style={{ overflowWrap: 'anywhere' }}>
    {report.ready?.includes(u) ? '通过' : report.failed?.includes(u) ? '失败' : '待验证'}　{u}
  </div>)
  return <Tooltip title={details} trigger={['hover', 'click']}>
    <Tag style={{ cursor: 'help' }} color={failed ? 'warning' : ready === urls.length ? 'success' : 'processing'}>
      {ready} / {urls.length} 可用
    </Tag>
  </Tooltip>
}

const endpoint = '/admin/node_address'
export default function NodeAddress({ active: enabled }: { active: boolean }) {
  const { message, modal } = App.useApp()
  const { reload } = useAuth()
  const compact = !Grid.useBreakpoint().md
  const [state, setState] = useState<Data>()
  const [value, setValue] = useState('')
  const [standby, setStandby] = useState('')
  const [chosen, setChosen] = useState<number[]>([])
  const [error, setError] = useState('')
  const [saving, setSaving] = useState(false)
  const [refresh, setRefresh] = useState(0)
  const [dirty, setDirty] = useState(false)

  const accept = (data: Data) => {
    setState(data)
    setValue(data.policy.url)
    setStandby((data.policy.backups || []).join('\n'))
    const ids = new Set(data.devices.map(d => d.id))
    setChosen((data.policy.nodes ?? []).filter(id => ids.has(id)))
    setDirty(false)
    setError('')
  }
  useEffect(() => {
    let stopped = false
    let timer: ReturnType<typeof setTimeout>
    const load = async () => {
      try {
        const data = await api<Data>('GET', endpoint)
        if (stopped) return
        if (!dirty) accept(data)
        else {
          setState(prev => prev ? { ...prev, devices: data.devices } : data)
          setError(state && data.policy.revision !== state.policy.revision ? '设置已被修改，请重新载入后再操作。' : '')
        }
      } catch (e) { if (!stopped) setError(errMsg(e)) }
      finally { if (!stopped) timer = setTimeout(load, 6000) }
    }
    if (enabled && !saving) void load()
    return () => { stopped = true; clearTimeout(timer) }
  }, [refresh, dirty, saving, enabled])

  const fallback = state?.default_url || window.location.origin
  const active = state?.policy.url || fallback
  const assigned = new Set(state?.policy.nodes ?? [])
  const current = state?.devices.filter(d => d.online && d.connected && d.url === active).length ?? 0
  const backups = standby.split(/\r?\n/).map(s => s.trim()).filter(Boolean)
  const changedBackups = backups.join('\n') !== (state?.policy.backups || []).join('\n')
  const hasBackups = !!state?.policy.backups?.length
  const usingBackup = state?.devices.filter(d => d.online && d.connected && d.backup && d.url !== d.backup.primary).length ?? 0
  const onlyBackups = changedBackups && value === state?.policy.url && chosen.join(',') === (state.policy.nodes ?? []).join(',')
  const confirm = () => {
    if (!state) return
    const url = value.trim()
    if (backups.length > 5) return message.warning('最多可设置 5 个备用通信地址')
    if (backups.some(u => !/^https:\/\//i.test(u))) return message.warning('每行请填写一个完整的 HTTPS 备用地址')
    if (chosen.length && !url) return message.warning('先填写要迁入的 HTTPS 地址')
    const submit = async () => {
      setSaving(true)
      try {
        const result = await api<Data>('PUT', endpoint, { url, backups, nodes: chosen, revision: state.policy.revision })
        accept(result)
        await reload()
        message.success(onlyBackups ? '已保存，节点将在同步时更新备用列表' : chosen.length ? '已保存，选中的节点将在同步时验证新地址' : '已保存，现有节点的主地址保持不变')
      } catch (e) { message.error(errMsg(e)) }
      finally { setSaving(false) }
    }
    if (!chosen.length || onlyBackups) { void submit(); return }
    modal.confirm({
      title: '将 ' + chosen.length + ' 台节点迁至新地址？',
      content: <div style={{ overflowWrap: 'anywhere' }}>
        <p>{url}</p>
        新安装命令也将使用此地址。请先配置解析和证书，并保留原地址，直到所有节点都已在新地址同步且控制连接在线。
      </div>,
      okText: '确认迁移', cancelText: '取消', onOk: submit,
    })
  }
  return <Card title="节点通信地址" className="node-address" extra={
    <Button icon={<ReloadOutlined />} disabled={saving} onClick={() => { setDirty(false); setRefresh(v => v + 1) }}>
      {dirty ? '放弃修改并重载' : '刷新'}
    </Button>
  }>
    <Space direction="vertical" size={12} style={{ width: '100%' }}>
      <Space wrap size={[24, 6]} style={{ overflowWrap: 'anywhere' }}>
        <span>当前管理地址　<Typography.Text code>{window.location.origin}</Typography.Text></span>
        <span>新节点默认地址　<Typography.Text code>{active}</Typography.Text></span>
      </Space>
      <Typography.Text type="secondary">单独更换管理域名时，保留节点通信域名即可。切换通信地址前，先让新旧地址同时指向本面板。</Typography.Text>
      <Input aria-label="节点通信地址" placeholder="https://node.example.com" allowClear value={value} disabled={!state || saving}
        onChange={e => { setValue(e.target.value); setChosen([]); setDirty(true) }} />
      <Typography.Text type="secondary">
        只填 HTTPS 站点地址，可带端口。留空时{state?.default_url ? '使用启动参数中的第二个域名' : '跟随当前访问地址'}。未勾选的节点保留原主地址。
      </Typography.Text>
      <Space wrap size={[12, 4]}>
        <label htmlFor="node-backups"><b>备用通信地址</b></label>
        <Typography.Text type="secondary">按行设置优先级，最多 5 个</Typography.Text>
      </Space>
      <Input.TextArea id="node-backups" aria-label="备用通信地址" autoSize={{ minRows: 2, maxRows: 5 }}
        value={standby} placeholder={'https://backup1.example.com\nhttps://backup2.example.net'}
        status={backups.length > 5 ? 'error' : undefined} disabled={!state || saving}
        onChange={e => { setStandby(e.target.value); setDirty(true) }} />
      <Typography.Text type="secondary">
        保存后自动下发给所有支持的 HTTPS 节点，无需勾选。请先将每个域名接到同一面板并配置证书和 WebSocket。主地址失联时按顺序切换，恢复稳定后自动切回。清空列表并保存可停用。
      </Typography.Text>
      {error && <Alert showIcon type="error" message={error} />}
      {state && state.devices.length > 0 && <>
        <Space wrap>
          <b>节点通信状态</b>
          <span>已连接当前目标 {current} / {state.devices.length}</span>
          {hasBackups && <span>使用备用地址 {usingBackup} 台</span>}
          <Typography.Text type="secondary">每 6 秒刷新</Typography.Text>
        </Space>
        <Table<Device> rowKey="id" size="small" dataSource={state.devices} scroll={compact ? undefined : { x: hasBackups ? 800 : 660 }}
          tableLayout={compact ? 'fixed' : 'auto'}
          pagination={{ pageSize: 6, hideOnSinglePage: true, showSizeChanger: false }}
          rowSelection={{
            selectedRowKeys: chosen,
            onChange: keys => { setChosen(keys.map(Number)); setDirty(true) },
            getCheckboxProps: d => ({ disabled: saving || !value.trim() || (d.status === 'manual' && !chosen.includes(d.id)) }),
          }}
          columns={compact ? [
            { title: '节点与最近通信地址', render: (_, d) => <div style={{ overflowWrap: 'anywhere' }}>
              <div>{d.name || '未命名'} #{d.id}　<Typography.Text type="secondary">组 #{d.group_id}</Typography.Text></div>
              <div style={{ marginBottom: 4 }}>{d.url || '—'}</div>
              {addressStatus(d, active, assigned.has(d.id))}
              {hasBackups && backupStatus(d, state.policy)}
            </div> },
          ] : [
            { title: '节点', render: (_, d) => <span>{d.name || '未命名'} <Typography.Text type="secondary">#{d.id}</Typography.Text></span> },
            { title: '设备组', width: 76, render: (_, d) => '#' + d.group_id },
            { title: '最近通信地址', render: (_, d) => <span style={{ overflowWrap: 'anywhere' }}>{d.url || '—'}</span> },
            { title: '当前状态', width: 152, render: (_, d) => addressStatus(d, active, assigned.has(d.id)) },
            ...(hasBackups ? [{ title: '备用地址预检', width: 142, render: (_: unknown, d: Device) => backupStatus(d, state.policy) }] : []),
          ]} />
        <Typography.Text type="secondary">勾选仅用于分批迁移主地址。首次下发备用列表时，离线节点需先恢复连接。点击预检标签可查看各备用地址的结果。</Typography.Text>
      </>}
      <Space wrap>
        <Button type="primary" onClick={confirm} loading={saving} disabled={!state || !!error || !dirty}>
          {onlyBackups ? '保存备用地址' : chosen.length ? '保存并迁移 ' + chosen.length + ' 台' : '仅保存通信地址'}
        </Button>
        {chosen.length > 0 && <Button disabled={saving} onClick={() => { setChosen([]); setDirty(true) }}>清空选择</Button>}
      </Space>
    </Space>
  </Card>
}
