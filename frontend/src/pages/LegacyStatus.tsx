import { useEffect, useState } from 'react'
import { App, Button, Empty, Progress, Spin, Table, Tag } from 'antd'
import { HomeOutlined, SwapOutlined, BulbOutlined } from '@ant-design/icons'
import { api, StatusGroup, StatusNode } from '../api'
import { useAuth } from '../App'
import { fmtBytes, fmtRate, fmtDuration, errMsg } from '../util'
import { historyLink } from './admin/historyMetrics'

const meter = (used?: number, total = 100) => used === undefined || !total ? '—' :
  <Progress style={{minWidth:100}} percent={Math.min(100,Math.round(used/total*100))} size="small" strokeColor="#3f51b5" />
export default function LegacyStatus() {
  const { user } = useAuth()
  const { message } = App.useApp()
  const [groups, set] = useState<StatusGroup[]>()
  const [admin, switchView] = useState(user.admin)
  const [dark, theme] = useState(false)
  useEffect(() => {
    let active = true
    const load = () => api<StatusGroup[]>('GET','/status').then((gs) => {if (active) set(gs)}).catch((e) => {if (active) {message.error(errMsg(e)); set([])}})
    void load()
    const t = setInterval(load,3000)
    return () => {active=false; clearInterval(t)}
  }, [message])
  return <div className={'legacy-probe'+(dark ? ' night' : '')}>
    <header>
      <Button type="text" href="#/" icon={<HomeOutlined />}>返回主页</Button>
      <span style={{flex:1}} />
      {user.admin && <Button type="text" icon={<SwapOutlined />} onClick={() => switchView(!admin)}>切换视角</Button>}
      <Button type="text" icon={<BulbOutlined />} onClick={() => theme(!dark)}>切换{dark?'浅':'深'}色模式</Button>
    </header>
    <main>
      {!groups ? <Spin/> : !groups.length && <Empty/>}
      {groups?.map((g) => <section key={g.id}>
        <h3>{g.name} ({g.nodes.filter(n=>n.online).length}/{g.nodes.length})</h3>
        <Table<StatusNode> dataSource={g.nodes} rowKey="id" scroll={{x:'max-content'}} pagination={false} size="middle" columns={[
          {title:'地区',render:(_,n) => n.name || '#'+n.id},
          ...(admin ? [{title:'出口IP',dataIndex:'ip'}] : []),
          {title:'状态',render:(_,n) => <Tag color={n.online?'green':'default'}>{n.online?'在线':'离线'}</Tag>},
          {title:'上行',render:(_,n) => n.status && n.status.available?.network !== false ? fmtRate(n.status.net_tx) : '—'},
          {title:'下行',render:(_,n) => n.status && n.status.available?.network !== false ? fmtRate(n.status.net_rx) : '—'},
          {title:'CPU',render:(_,n) => n.status?.available?.cpu === false ? '—' : meter(n.status?.cpu)},
          {title:'RAM',render:(_,n) => n.status?.available?.memory === false || !n.status?.mem_total ? '—' :
            <span title={fmtBytes(n.status.mem_used)}>{meter(n.status.mem_used,n.status.mem_total)}</span>},
          {title:'硬盘',render:(_,n) => meter(n.status?.disk_used,n.status?.disk_total)},
          {title:'在线',render:(_,n) => n.status ? fmtDuration(n.status.uptime) : '—'},
          ...(admin ? [{title:'操作',render:(_:unknown,n:StatusNode) => <>
            <a href="#/tz2">管理</a>　<a href={'#' + historyLink(n.id)}>历史监控</a>
          </>}] : []),
        ]}/>
      </section>)}
    </main>
  </div>
}
