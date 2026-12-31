import { useCallback, useEffect, useState } from 'react'
import { App, Button, Card, Input, InputNumber, Modal, Popconfirm, Select, Space, Table, Typography } from 'antd'
import { PlusOutlined, SyncOutlined } from '@ant-design/icons'
import { AdminGroup, api } from '../api'
import { useAuth } from '../App'
import { NodeSetup } from '../components/NodeSetup'
import { Reorder } from '../components/Reorder'
import { Field } from '../components/ui'
import ScheduleField from '../components/ScheduleField'
import { groupSchedule, scheduleError, validSchedule } from '../components/schedules'
import { errMsg, fmtGiB, groupJSON } from '../util'

const path = '/user/egress'
const blank = { id: 0, group_version: '', name: '', note: '', tunnel_proto: 'tls_simple', offline_drain: 60, failover_group_id: 0 }

function personalConfig(text: string) {
  const config: unknown = JSON.parse(text)
  if (!config || typeof config !== 'object' || Array.isArray(config)) return undefined
  return config as Record<string, unknown>
}

export default function MyEgress() {
  const { message } = App.useApp()
  const { user, site } = useAuth()
  const canAdd = user.admin || user.allow_device || site.allow_user_egress
  const [groups, setGroups] = useState<AdminGroup[]>([])
  const [selected, select] = useState<React.Key[]>([])
  const [draft, edit] = useState<typeof blank>()
  const [advanced, setAdvanced] = useState<{ group: AdminGroup; text: string }>()
  const [busy, setBusy] = useState(false)
  const load = useCallback(() => api<AdminGroup[]>('GET', path).then((gs) => {
    setGroups(gs)
    select((ids) => ids.filter((id) => gs.some((g) => g.id === id)))
  }).catch((e) => message.error(errMsg(e))), [message])
  useEffect(() => { void load() }, [load])
  async function change(method: string, url: string, body?: unknown) {
    setBusy(true)
    try {
      await api(method, path + url, body)
      message.success('操作成功')
      edit(undefined)
      setAdvanced(undefined)
      select([])
      await load()
    } catch (e) { message.error(errMsg(e)) }
    finally { setBusy(false) }
  }
  let config: Record<string, unknown> | undefined
  let parseError = ''
  if (advanced) {
    try { config = personalConfig(advanced.text) }
    catch { parseError = 'JSON 格式错误，请检查括号、逗号和引号。' }
  }
  function saveAdvanced() {
    if (!advanced) return
    if (!config) return message.error(parseError || '配置应为 JSON 对象。要清除高级选项，请填入 {}。')
    if (!validSchedule(config.schedule)) return message.error(scheduleError)
    const unknown = Object.keys(config).filter((key) => !['mux', 'udp_over_tcp', 'tls', 'ws', 'schedule'].includes(key))
    if (unknown.length) return message.error('个人出口不支持以下配置项 ' + unknown.join('、'))
    return change('PUT', `/${advanced.group.id}?v=${advanced.group.group_version || ''}`, { config })
  }
  return <Card title="设备组管理 (我的单端隧道)">
    <Space wrap style={{ marginBottom: 14 }}>
      {canAdd ? <Button type="primary" disabled={groups.length >= 5} icon={<PlusOutlined />} onClick={() => edit(blank)}>添加设备组</Button>
        : <Typography.Text type="secondary">暂未开放新增。已有个人出口仍可管理，转发按账号和入口授权执行。</Typography.Text>}
      <Popconfirm title="清空所选设备组的流量统计？" onConfirm={() => change('POST', '/actions/reset_traffic', { ids: selected })}>
        <Button disabled={!selected.length}>清空流量</Button>
      </Popconfirm>
      <Button icon={<SyncOutlined />} onClick={() => void load()}>刷新</Button>
    </Space>
    <Table<AdminGroup> rowKey="id" loading={busy} dataSource={groups} rowSelection={{ selectedRowKeys: selected, onChange: select }}
      pagination={false} scroll={{ x: 'max-content' }} columns={[
        { title: '排序', render: (_, g) => <Reorder name="personal" rows={groups} row={g} onMove={(next) => void change('POST','/actions/reorder',{ ids: next.map((r) => r.id) })} /> },
        { title: '名称', render: (_, g) => `${g.name} (#${g.id})` },
        { title: '类型', render: () => '出口' },
        { title: '调度策略', render: (_, g) => groupSchedule(g.config) },
        { title: '已用流量', render: (_, g) => fmtGiB(g.traffic_used) },
        { title: '在线设备', dataIndex: 'online' },
        { title: '备注', dataIndex: 'note' },
        { title: '操作', render: (_, g) => <Space wrap>
          <NodeSetup group={g} personal />
          <Button size="small" onClick={() => edit({
            id: g.id, group_version: g.group_version || '', name: g.name, note: g.note, tunnel_proto: g.tunnel_proto || 'tls_simple',
            offline_drain: g.offline_drain || 60, failover_group_id: g.failover_group_id || 0,
          })}>编辑</Button>
          <Button size="small" onClick={() => setAdvanced({ group: g, text: groupJSON(g.config) })}>高级编辑</Button>
          <Popconfirm title="重置密钥会断开现有节点，需要重新对接。继续？" onConfirm={() => change('POST', '/'+g.id+'/token')}><Button size="small">重置密钥</Button></Popconfirm>
          <Popconfirm title="确认删除此设备组？" onConfirm={() => change('DELETE', '/'+g.id)}><Button size="small" danger>删除</Button></Popconfirm>
        </Space> },
      ]}/>
    <Modal title={draft?.id ? '编辑设备组' : '添加设备组'} open={!!draft} confirmLoading={busy} onCancel={() => edit(undefined)}
      onOk={() => {
        if (!draft) return
        const { group_version, ...body } = draft
        return change(draft.id ? 'PUT' : 'POST', draft.id ? `/${draft.id}?v=${group_version}` : '', body)
      }}>
      {draft && <>
        <Field label="名称"><Input value={draft.name} onChange={(e) => edit({...draft,name:e.target.value})} /></Field>
        <Field label="隧道协议" tip="tls_simple 使用 TLS 1.3 双向认证，需升级两端节点。Direct、WS 和 HTTP CONNECT 不加密载荷。"><Select style={{ width:'100%' }} value={draft.tunnel_proto} options={['tls_simple','ws','http','direct'].map((value) => ({value,label:value}))} onChange={(tunnel_proto) => edit({...draft,tunnel_proto})} /></Field>
        <Field label="负载下线" tip="出口未联系面板超过此时长后会从负载中移除。"><InputNumber min={20} max={2147483647} precision={0} addonAfter="秒" value={draft.offline_drain} onChange={(v) => edit({...draft,offline_drain:v ?? 60})}/></Field>
        <Field label="故障转移组" tip="主组故障时转到此组。使用双向 TLS 的流量仅切换到同样支持双向 TLS 的备用组。">
          <Select showSearch optionFilterProp="label" style={{ width: '100%' }}
            value={draft.failover_group_id} onChange={(failover_group_id) => edit({ ...draft, failover_group_id })}
            options={[
              { value: 0, label: '无' },
              ...groups.filter((g) => g.type === 'out' && g.id !== draft.id)
                .map((g) => ({ value: g.id, label: `${g.name} (#${g.id})` })),
            ]} />
        </Field>
        <Field label="备注"><Input value={draft.note} onChange={(e) => edit({...draft,note:e.target.value})} /></Field>
      </>}
    </Modal>
    {advanced && (
      <Modal title={`高级编辑 · ${advanced.group.name} (#${advanced.group.id})`} open maskClosable={false} className="tight-form"
        confirmLoading={busy} onOk={saveAdvanced} onCancel={() => setAdvanced(undefined)}>
        <ScheduleField value={config?.schedule} disabled={!config}
          onChange={(schedule) => setAdvanced({ ...advanced, text: JSON.stringify({ ...config, schedule }, null, 2) })} />
        <Field label="高级配置（JSON）">
          <Input.TextArea rows={12} spellCheck={false} style={{ fontFamily: 'monospace' }}
            value={advanced.text} onChange={(e) => setAdvanced({ ...advanced, text: e.target.value })} />
        </Field>
        <Typography.Paragraph type="secondary" style={{ fontSize: 12, marginBottom: 0 }}>
          仅支持 schedule、mux、udp_over_tcp、tls（sni、alpn）和 ws（host、path）。填入 {'{}'} 可清除高级选项。
        </Typography.Paragraph>
      </Modal>
    )}
  </Card>
}
