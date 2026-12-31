import { Reorder } from '../../components/Reorder'
import { useCallback, useEffect, useState } from 'react'
import { App as AntApp, Button, Card, Input, InputNumber, Modal, Popconfirm, Space, Table } from 'antd'
import { DeleteOutlined, EditOutlined, FileAddOutlined, QuestionCircleOutlined } from '@ant-design/icons'
import { api, NamedGroup } from '../../api'
import { errMsg } from '../../util'
import { Field } from '../../components/ui'

export default function AdminUserGroups() {
  const { message, modal } = AntApp.useApp()
  const [groups, setGroups] = useState<NamedGroup[]>([])
  const [loading, setLoading] = useState(true)
  const [d, setD] = useState<{ id?: number; newId: number | null; name: string } | null>(null)

  const load = useCallback(async () => {
    try {
      setGroups(await api<NamedGroup[]>('GET', '/admin/usergroups'))
    } catch (e) {
      message.error(errMsg(e))
    } finally {
      setLoading(false)
    }
  }, [message])
  useEffect(() => { load() }, [load])

  const saveOrder = async (rows: NamedGroup[]) => {
    try {
      await api('PUT', '/admin/kv/usergroup_order', rows.map((g) => g.id))
      setGroups(rows)
    } catch (e) { message.error(errMsg(e)) }
  }
  const save = async () => {
    if (!d) return
    try {
      if (d.id) await api('PUT', `/admin/usergroups/${d.id}`, { name: d.name })
      else await api('POST', '/admin/usergroups', { id: d.newId ?? 0, name: d.name })
      setD(null)
      load()
    } catch (e) {
      message.error(errMsg(e))
    }
  }
  const help = () =>
    modal.info({
      title: '用户组说明', okText: '知道了', width: 480,
      content: (
        <>
          <p>1. 本页可以设置用户组的 ID - 名称 对应关系。也可以不命名，直接使用数字分组。</p>
          <p>2. 用户组 #0 表示未分组，可使用未限制用户组的设备。</p>
          <p>3. 删除后组员回到未分组，已有会话和探针密钥失效。设备组和套餐中的 ID 引用仍保留，重新分配前请核对权限。</p>
          <p>4. 普通用户在个人资料中可查看自己的用户组 ID。</p>
        </>
      ),
    })

  return (
    <Card title="用户组管理">
      <Space size={14} style={{ marginBottom: 14 }}>
        <Button icon={<FileAddOutlined />} onClick={() => setD({ newId: null, name: '' })}>添加用户组</Button>
        <Button icon={<QuestionCircleOutlined />} onClick={help}>查看说明</Button>
      </Space>
      <Table
        rowKey="id" pagination={false} dataSource={groups} loading={loading}
        columns={[
          { title: '排序', render: (_, row) => <Reorder name="usergroups" rows={groups} row={row} onMove={saveOrder} /> },
          { title: '用户组 ID', dataIndex: 'id' },
          { title: '名称', dataIndex: 'name' },
          { title: '用户数量', dataIndex: 'users' },
          {
            title: '操作',
            render: (_, g) => (
              <Space>
                <Button icon={<EditOutlined />} onClick={() => setD({ id: g.id, newId: g.id, name: g.name })} />
                <Popconfirm title={`删除用户组「${g.name || g.id}」？组员将变为未分组并下线，部分转发可能停止。`} onConfirm={() => api('DELETE', `/admin/usergroups/${g.id}`).then(load, (e) => message.error(errMsg(e)))}>
                  <Button icon={<DeleteOutlined />} />
                </Popconfirm>
              </Space>
            ),
          },
        ]}
      />
      <Modal title={d?.id ? '编辑用户组' : '添加用户组'} open={!!d} onOk={save} onCancel={() => setD(null)} width={416} className="tight-form" destroyOnClose>
        {d && (
          <>
            <Field label="用户组 ID（留空自动生成）"><InputNumber style={{ width: '100%' }} min={1} precision={0} disabled={!!d.id} value={d.newId} onChange={(v) => setD({ ...d, newId: v })} /></Field>
            <Field label="名称"><Input value={d.name} onChange={(e) => setD({ ...d, name: e.target.value })} maxLength={64} /></Field>
          </>
        )}
      </Modal>
    </Card>
  )
}
