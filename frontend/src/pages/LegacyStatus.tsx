import { ComponentPropsWithoutRef, ReactNode, useEffect, useState } from 'react'
import { App, Button, Empty, Progress, Spin, Table, Tag, Tooltip } from 'antd'
import type { TableColumnType } from 'antd'
import { HomeOutlined, SwapOutlined, BulbOutlined } from '@ant-design/icons'
import { api, StatusGroup, StatusNode } from '../api'
import { useAuth } from '../App'
import { fmtBytes, fmtRate, fmtDuration, fmtTime, errMsg } from '../util'
import { historyLink } from './admin/historyMetrics'

const valid = (v: unknown): v is number => typeof v === 'number' && Number.isFinite(v) && v >= 0
const bytes = (v?: number) => valid(v) ? fmtBytes(v) : '未上报'
const rate = (v?: number) => valid(v) ? fmtRate(v) : '—'
const timestamp = (t?: string) => t && Date.parse(t) > 0 ? fmtTime(t) : '—'

function meter(used?: number, total?: number) {
  if (!valid(used) || !valid(total) || !total || used > total) return '—'
  return <Progress style={{ minWidth: 100 }} percent={Math.round(used / total * 100)}
    format={v => v + '%'} status="normal" size="small" strokeColor="#3f51b5" />
}

function capacity(used?: number, total?: number) {
  if (!valid(used) || !valid(total) || !total || used > total) return '未上报'
  return `${fmtBytes(used)} / ${fmtBytes(total)}（${(used / total * 100).toFixed(1)}%）`
}

function bootTime(n: StatusNode) {
  const s = n.status
  if (!s) return '—'
  const boot = s.boot_time
  if (valid(boot) && boot > 0) {
    const date = new Date(boot * 1000)
    if (Number.isFinite(date.getTime())) return fmtTime(date.toISOString())
  }
  // 旧节点只上报运行时长。使用该次采样时间，避免用当前时间或后续心跳推算。
  const at = Date.parse(n.last_sync || '')
  const estimated = valid(s.uptime) && s.uptime > 0 ? at - s.uptime * 1000 : 0
  return estimated > 0 ? fmtTime(new Date(estimated).toISOString()) + '（估算）' : '—'
}

function details(...rows: [string, ReactNode][]) {
  return <dl className="legacy-probe-details">
    {rows.map(([key, value]) => <div key={key}><dt>{key}</dt><dd>{value ?? '未上报'}</dd></div>)}
  </dl>
}

// 悬停目标是整格，包含留白、进度条和百分比。详情直接使用当前轮询结果。
function ProbeCell({ detail, ...props }: ComponentPropsWithoutRef<'td'> & { detail?: () => ReactNode }) {
  const cell = <td {...props} />
  return detail ? <Tooltip title={detail} color="#1e293b" trigger={['hover', 'focus']} destroyOnHidden
    styles={{ root: { maxWidth: 'min(360px, calc(100vw - 24px))' } }}>{cell}</Tooltip> : cell
}

const tableComponents = { body: { cell: ProbeCell } }
type Column = TableColumnType<StatusNode>
type Content = (node: StatusNode) => ReactNode
function metric(title: string, content: Content, detail: Content): Column {
  return {
    key: title, title, render: (_, n) => content(n),
    onCell: n => ({ tabIndex: 0, className: 'legacy-probe-metric', detail: () => detail(n) }),
  }
}

function network(n: StatusNode) {
  return n.status?.available?.network === false ? null : n.status
}

function traffic(upload: boolean): Column {
  return metric(upload ? '上行' : '下行',
    n => rate(upload ? network(n)?.net_tx : network(n)?.net_rx),
    n => details(
      [upload ? '总上传' : '总下载', bytes(upload ? network(n)?.net_tx_total : network(n)?.net_rx_total)],
      ['TCP 连接', n.online ? n.conns_tcp : '—'],
      ['UDP 会话', n.online ? n.conns_udp : '—'],
    ))
}

function columns(groupId: number, admin: boolean): Column[] {
  const result = [
    metric('地区', n => n.name || '#' + n.id, n => details(
      ['IPv6', (n.has_ipv6 || n.ip6 ? '支持' : '未检测到') + '（仅供参考）'],
    )),
  ]
  if (admin) result.push(metric('出口IP', n => n.ip || '—', n => details(
    ['出口地址', n.ip || '—'], ['IPv6', n.ip6 || '未上报'],
  )))
  result.push(
    metric('状态', n => <Tag color={n.online ? 'green' : 'default'}>{n.online ? '在线' : '离线'}</Tag>, n => {
      const [os, arch] = n.status?.os?.split('/') || []
      return details(
        ['状态', n.online ? '在线' : '离线'], ['设备组 ID', groupId], ['组内编号', n.name || '#' + n.id],
        ['系统', n.status?.platform || os || '—'], ['架构', arch || '—'], ['节点端版本', n.version || '—'],
      )
    }),
    traffic(true), traffic(false),
    metric('CPU', n => meter(n.status?.available?.cpu === false ? undefined : n.status?.cpu, 100), n => {
      const s = n.status
      const load = [s?.load, s?.load5, s?.load15].map(v => valid(v) ? v.toFixed(2) : '—').join(' / ')
      return details(
        ['CPU 型号', s?.cpu_model || '未上报'], ['逻辑核心', s?.cpus || '—'],
        ['使用率', s?.available?.cpu !== false && valid(s?.cpu) ? s.cpu.toFixed(2) + '%' : '—'],
        ['负载（1 / 5 / 15 分钟）', load], ['进程数', s?.process_count],
      )
    }),
    metric('RAM', n => n.status?.available?.memory === false ? '—' : meter(n.status?.mem_used, n.status?.mem_total), n => {
      const s = n.status
      const ram: [string, string] = ['内存', s?.available?.memory === false ? '—' : capacity(s?.mem_used, s?.mem_total)]
      return s?.swap_total ? details(ram, ['Swap', capacity(s.swap_used, s.swap_total)]) : details(ram)
    }),
    metric('硬盘', n => meter(n.status?.disk_used, n.status?.disk_total), n => details(
      ['硬盘', capacity(n.status?.disk_used, n.status?.disk_total)],
    )),
    metric('在线', n => valid(n.status?.uptime) ? fmtDuration(n.status.uptime) : '—', n => details(
      ['启动时间', bootTime(n)], ['最近在线', timestamp(n.last_seen)], ['最近同步', timestamp(n.last_sync)],
    )),
  )
  if (admin) result.push({
    key: '操作', title: '操作', render: (_, n) => <>
      <a href="#/tz2">管理</a>　<a href={'#' + historyLink(n.id)}>历史监控</a>
    </>,
  })
  return result
}

function ProbeGroup({ group, admin }: { group: StatusGroup; admin: boolean }) {
  const online = group.nodes.filter(n => n.online)
  const speeds = online.map(network)
  const total = (key: 'net_tx' | 'net_rx') => {
    const values = speeds.map(s => s?.[key]).filter(valid)
    return values.length ? rate(values.reduce((sum, value) => sum + value, 0)) : '—'
  }
  return <section>
    <h3>
      <span>{group.name} ({online.length}/{group.nodes.length})</span>
      <span className="legacy-probe-rates">↑ {total('net_tx')}　↓ {total('net_rx')}</span>
    </h3>
    <Table<StatusNode> dataSource={group.nodes} rowKey="id" scroll={{ x: 'max-content' }}
      pagination={false} size="middle" components={tableComponents} columns={columns(group.id, admin)} />
  </section>
}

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
      {groups?.map(g => <ProbeGroup key={g.id} group={g} admin={user.admin && admin} />)}
    </main>
  </div>
}
