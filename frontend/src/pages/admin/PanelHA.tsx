import { useEffect, useState } from 'react'
import { Alert, Badge, Card, Space, Tag, Typography } from 'antd'
import { DatabaseOutlined } from '@ant-design/icons'
import { api } from '../../api'

interface Member {
  id: string
  version: string
  last_seen: string
  alive: boolean
}

type HAState = { enabled: false } | {
  enabled: true
  leader: string
  term: number
  lease_seconds: number
  elected_at: string
  members: Member[]
  replication: { visible: boolean; streaming: number; sync: number }
}

function localTime(value: string) {
  return new Date(value).toLocaleString('zh-CN', { hour12: false })
}

export default function PanelHA() {
  const [data, setData] = useState<HAState>()
  const [stale, setStale] = useState(false)
  useEffect(() => {
    let timer: number | undefined
    let request: AbortController | undefined
    let disposed = false
    async function read() {
      request = new AbortController()
      const timeout = window.setTimeout(() => request?.abort(), 6000)
      try {
        const next = await api<HAState>('GET', '/admin/ha', undefined, request.signal)
        if (disposed) return
        setData(next)
        setStale(false)
        if (!next.enabled) return
      } catch {
        if (disposed) return
        setStale(true)
      } finally {
        window.clearTimeout(timeout)
      }
      timer = window.setTimeout(read, 5000)
    }
    read()
    return () => { disposed = true; request?.abort(); window.clearTimeout(timer) }
  }, [])

  if (!data?.enabled) return null
  const standbys = data.members.filter(m => m.alive && m.id !== data.leader).length
  const db = data.replication
  const status = stale ? '状态待确认' : standbys ? '主备在线' : '缺少备机'
  const ordered = [...data.members].sort((a, b) => Number(b.id === data.leader) - Number(a.id === data.leader))
  return (
    <Card className="panel-ha" title={<Space>面板高可用<Tag color={stale || !standbys ? 'warning' : 'success'}>{status}</Tag></Space>}>
      {stale ? <Alert type="warning" showIcon message="暂时无法连接主面板，下方保留上次读取的状态。" />
        : !standbys && <Alert type="warning" showIcon message="未检测到在线备机。请检查其他面板服务和数据库连接。" />}
      <div className="ha-summary">
        <span>当前主面板 <strong>{data.leader}</strong></span>
        <span>接管时间 <strong>{localTime(data.elected_at)}</strong></span>
        <span>任期 <strong>{data.term}</strong></span>
      </div>
      <div className="ha-fleet">
        {ordered.map(m => (
          <div className="ha-member" key={m.id}>
            <span><Badge status={stale ? 'default' : m.alive ? 'success' : 'error'} /> <strong>{m.id}</strong></span>
            <span><Tag color={m.id === data.leader ? 'blue' : undefined}>{m.id === data.leader ? '主面板' : '备面板'}</Tag>
              {stale ? '待确认' : m.alive ? '在线' : '心跳超时'}
            </span>
            <Typography.Text type="secondary">{m.version}</Typography.Text>
            <Typography.Text type="secondary">心跳 {localTime(m.last_seen)}</Typography.Text>
          </div>
        ))}
      </div>
      <div className="ha-database">
        <span><DatabaseOutlined /> PostgreSQL</span>
        <span>{!db.visible ? '当前账号无法查看数据库复制状态'
          : !db.streaming ? '未看到流复制副本，请在数据库侧确认容灾配置'
            : '流复制副本 ' + db.streaming + ' 台，同步副本 ' + db.sync + ' 台'}</span>
      </div>
      <Typography.Text type="secondary">
        每 5 秒刷新。显示最近 24 小时上报过心跳的实例，主控租约为 {data.lease_seconds} 秒。节点重连进度见「节点通信」。
      </Typography.Text>
    </Card>
  )
}
