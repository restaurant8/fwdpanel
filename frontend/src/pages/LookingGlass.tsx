import { useCallback, useEffect, useState } from 'react'
import { App, Button, Card, Input, Modal, Table } from 'antd'
import { api, groupTypeText, StatusGroup, StatusNode } from '../api'
import { errMsg } from '../util'

export default function LookingGlass() {
  const [groups, set] = useState<StatusGroup[]>([])
  const [node, open] = useState<StatusNode>()
  const [host, input] = useState('')
  const [busy, waiting] = useState(false)
  const [result, show] = useState('')
  const { message } = App.useApp()
  const load = useCallback(() => api<StatusGroup[]>('GET','/status').then(set).catch((e) => message.error(errMsg(e))), [message])
  useEffect(() => { void load(); const t = setInterval(load, 15000); return () => clearInterval(t) }, [load])
  async function ping() {
    if (!node || !host.trim() || busy) return
    waiting(true)
    show('')
    try {
      const data = await api<{result: string}>('POST', '/user/looking_glass', {node_id: node.id, host})
      show(data.result)
    } catch (e) { show(errMsg(e)) }
    finally { waiting(false) }
  }
  const online = (g: StatusGroup) => g.nodes.filter((n) => n.online)
  return <Card title="LookingGlass">
    <Table<StatusGroup> rowKey="id" dataSource={groups} pagination={false}
      expandable={{rowExpandable: (g) => online(g).length > 0, expandedRowRender: (g) =>
        online(g).map((n) => <div key={n.id} style={{padding:6}}>{n.name || '#'+n.id}
          <Button style={{marginLeft:16}} size="small" onClick={() => {open(n); show(''); input('')}}>ping</Button>
        </div>)}}
      columns={[
        {title:'名称',render:(_,g) => `${g.name} (#${g.id})`},
        {title:'类型',render:(_,g) => groupTypeText[g.type]},
        {title:'在线设备',render:(_,g) => online(g).length},
      ]}/>
    <Modal centered closable={false} width={416} title={'服务器 · ' + (node?.name || '')} open={!!node} okText="确定" onOk={ping} confirmLoading={busy}
      okButtonProps={{disabled: !host.trim()}} onCancel={() => !busy && open(undefined)}>
      <h4>请输入要 Ping 的目标主机 IP 或域名</h4>
      <Input value={host} onChange={(e) => input(e.target.value)} placeholder={location.hostname === '127.0.0.1' ? '本机演示可测试 127.0.0.1' : '节点允许的 IP 或域名'} disabled={busy} onPressEnter={ping}/>
      {result && <pre style={{whiteSpace:'pre-wrap'}}>{result}</pre>}
    </Modal>
  </Card>
}
