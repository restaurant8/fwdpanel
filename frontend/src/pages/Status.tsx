import { useCallback, useEffect, useState } from 'react'
import { App as AntApp, Button, Checkbox, Input, InputNumber, Modal, Popconfirm, Tooltip, Typography } from 'antd'
import {
  ApiOutlined, ArrowUpOutlined, CheckCircleOutlined, ControlOutlined, DeleteOutlined, EditOutlined, CodeOutlined, DownloadOutlined, HomeOutlined, InfoCircleOutlined, MinusCircleOutlined, StopOutlined, UploadOutlined,
  AreaChartOutlined, BranchesOutlined, ClusterOutlined, LineChartOutlined, ToolOutlined, UserOutlined,
} from '@ant-design/icons'
import { api, NodeStatus, StatusGroup, StatusNode } from '../api'
import { useAuth } from '../App'
import { errMsg, fmtBytes, fmtDuration, fmtRate } from '../util'
import TerminalModal from '../components/TerminalModal'
import { historyLink } from './admin/historyMetrics'

const purple = 'var(--probe-accent)'
const chip = { background: 'var(--probe-chip)', borderRadius: 8, padding: '8px 22px', fontWeight: 500 as const }

function Bar({ pct, color }: { pct: number; color: string }) {
  const p = Math.max(0, Math.min(100, pct))
  return (
    <div className="probe-meter">
      <div style={{ width: `${p}%`, height: '100%', background: color }} />
      <span>{p.toFixed(1)}%</span>
    </div>
  )
}
const pct = (used: number, total: number) => (total ? (used / total) * 100 : 0)

export default function Status() {
  const { user, site } = useAuth()
  const { message, modal } = AntApp.useApp()
  const [groups, setGroups] = useState<StatusGroup[]>([])
  const [asUser, setAsUser] = useState(false) // 切换视角：以普通用户的视角看（隐藏 IP 和操作）
  const [term, setTerm] = useState<StatusNode | null>(null)
  const [detailId, setDetail] = useState<number | null>(null)
  const [weightOf, setWeightOf] = useState<StatusNode | null>(null) // 正在设置出口权重的节点
  const [weight, setWeight] = useState<number | null>(1)
  const [capacityOf, setCapacityOf] = useState<StatusNode | null>(null)
  const [capacity, setCapacity] = useState('0')
  const [savingCapacity, setSavingCapacity] = useState(false)
  const validCapacity = /^\d+$/.test(capacity) && Number(capacity) <= 1000000
  const [noteOf, setNoteOf] = useState<StatusNode | null>(null) // 正在编辑备注的节点
  const [note, setNote] = useState('')
  const [apiKey, setApiKey] = useState<string | null>(null) // null: 没有打开 API 弹窗；'': 没有启用
  const openApi = () => api<{ key: string }>('GET', '/user/probe_api').then((r) => setApiKey(r.key), (e) => message.error(String(e.message || e)))
  const keyAction = (method: string, path: string, ok: string) =>
    api<{ key: string }>(method, path).then(
      (r) => {
        setApiKey(r.key)
        message.success(ok)
      },
      (e) => message.error(String(e.message || e)),
    )

  const load = useCallback(() => api<StatusGroup[]>('GET', '/status').then(setGroups).catch(() => {}), [])
  useEffect(() => {
    load()
    const t = setInterval(load, 3000)
    return () => clearInterval(t)
  }, [load])

  const saveCapacity = async () => {
    if (!capacityOf || !validCapacity || savingCapacity) return
    setSavingCapacity(true)
    try {
      await api('PUT', `/admin/nodes/${capacityOf.id}/capacity`, { capacity_mbps: Number(capacity) })
      message.success('出口容量已保存')
      setCapacityOf(null)
      await load()
    } catch (e) {
      message.error(errMsg(e))
    } finally {
      setSavingCapacity(false)
    }
  }

  const confirmDelete = (node: StatusNode) => {
    let all = false
    modal.confirm({
      title: `删除离线节点「${node.name}」？`,
      content: <Checkbox onChange={(e) => { all = e.target.checked }}>同时删除所有离线节点</Checkbox>,
      okText: '删除',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          const { deleted } = await api<{ deleted: number }>('POST', '/admin/nodes/delete_offline', all ? { all: true } : { id: node.id })
          message.success(deleted ? `已删除 ${deleted} 个离线节点` : '当前没有离线节点')
        } catch (e) {
          message.error(errMsg(e))
        }
        await load()
      },
    })
  }

  const confirmUninstall = (node: StatusNode) => {
    modal.confirm({
      title: '卸载节点端？',
      content: (
        <div style={{ overflowWrap: 'anywhere' }}>
          <div>服务器 IP　{node.server_ip}</div>
          <div>节点名称　{node.name}</div>
          <div>服务名　{node.service_name}</div>
          <p style={{ margin: '12px 0 0' }}>确认后会停止此服务并删除它的程序和配置。节点确认清理成功后，面板会移除探针记录。</p>
        </div>
      ),
      okText: '确认卸载',
      okButtonProps: { danger: true },
      cancelText: '取消',
      onOk: async () => {
        try {
          await api('POST', `/admin/nodes/${node.id}/uninstall`, { service_name: node.service_name, ip: node.server_ip })
          message.info('卸载任务已提交，等待节点回报')
        } catch (e) {
          message.error(errMsg(e))
        }
        await load()
      },
    })
  }

  const admin = user.admin && !asUser
  const iconBtn = (title: string, icon: React.ReactNode, onClick: () => void) => (
    <Tooltip title={title}>
      <Button className="probe-icon-button" size="small" aria-label={title} icon={icon} onClick={onClick} />
    </Tooltip>
  )
  const th = { padding: '6px 10px', fontWeight: 700 as const, textAlign: 'center' as const, whiteSpace: 'nowrap' as const }
  const td = { padding: '10px', textAlign: 'center' as const, whiteSpace: 'nowrap' as const, borderTop: '1px solid var(--probe-line)' }

  return (
    <div className="probe-page">
      <div style={{ display: 'flex', alignItems: 'center', flexWrap: 'wrap', gap: '10px 20px', padding: '12px 20px', fontWeight: 500 }}>
        <a href="#/" style={{ color: 'inherit', flex: 1 }}><HomeOutlined style={{ fontSize: 18, marginRight: 10 }} />主页</a>
        {admin && <a href="#/admin/services" style={{ color: 'inherit' }}><ToolOutlined style={{ fontSize: 18, marginRight: 10 }} />节点管理</a>}
        {admin && <a href="#/admin/rollouts" style={{ color: 'inherit' }}><ClusterOutlined style={{ fontSize: 18, marginRight: 10 }} />批量管理</a>}
        {admin && <a href="#/admin/routes" style={{ color: 'inherit' }}><LineChartOutlined style={{ fontSize: 18, marginRight: 10 }} />线路健康</a>}
        {admin && <a href="#/admin/scheduling" style={{ color: 'inherit' }}><BranchesOutlined style={{ fontSize: 18, marginRight: 10 }} />全局智能调度</a>}
        {admin && <a href="#/admin/operations" style={{ color: 'inherit' }}><ControlOutlined style={{ fontSize: 18, marginRight: 10 }} />智能运维</a>}
        {admin && <a href="#/admin/history" style={{ color: 'inherit' }}><AreaChartOutlined style={{ fontSize: 18, marginRight: 10 }} />历史监控</a>}
        <span style={{ cursor: 'pointer' }} onClick={openApi}>
          <ApiOutlined style={{ fontSize: 18, marginRight: 10 }} />API
        </span>
        {user.admin && (
          <span style={{ cursor: 'pointer' }} onClick={() => { setDetail(null); setAsUser(!asUser) }}>
            <UserOutlined style={{ fontSize: 18, marginRight: 10 }} />切换视角（当前: {asUser ? '用户' : '管理员'}）
          </span>
        )}
      </div>
      <div style={{ maxWidth: 1180, margin: '0 auto', padding: '0 16px 40px' }}>
        {!groups.length && <p style={{ textAlign: 'center', marginTop: 80, color: '#79747e' }}>暂无在线或可见的节点</p>}
        {groups.map((g) => {
          const detail = admin ? g.nodes.find((n) => n.id === detailId) : undefined
          const on = g.nodes.filter((n) => n.status && n.status.available?.network !== false)
          const tx = on.reduce((s, n) => s + n.status!.net_tx, 0)
          const rx = on.reduce((s, n) => s + n.status!.net_rx, 0)
          return (
            <div key={g.id} style={{ marginBottom: 28 }}>
              <div style={{ display: 'flex', flexWrap: 'wrap', gap: '8px 16px', alignItems: 'center', margin: '12px 0' }}>
                <span style={{ border: `1px solid ${purple}`, color: purple, borderRadius: 20, padding: '8px 24px', fontWeight: 500 }}>{g.name} | ID: {g.id}</span>
                <span style={chip}>
                  <UploadOutlined /> {on.length ? fmtRate(tx) : '—'} <DownloadOutlined style={{ marginLeft: 36 }} /> {on.length ? fmtRate(rx) : '—'}
                </span>
              </div>
              <div style={{ overflowX: 'auto' }}>
                <table className="probe-table">
                  <thead>
                    <tr>
                      {['状态', '名称', admin ? '出口 IP' : '', admin ? '面板同步' : '', '速率', '开机时长', '流量', 'CPU', 'RAM', '存储'].filter(Boolean).map((h) => (
                        <th key={h} style={th}>{h}</th>
                      ))}
                      {admin && <th className="probe-action-cell" style={th}>操作</th>}
                    </tr>
                  </thead>
                  <tbody>
                    {g.nodes.map((n) => {
                      const s: NodeStatus | null = n.status
                      return (
                        <tr key={n.id}>
                          <td style={td}>
                            <Tooltip title={`${n.online ? '在线' : '离线'}，节点端版本 ${n.version}`}>
                              <span style={{ display: 'inline-grid', placeItems: 'center', width: 36, height: 30, borderRadius: 4, background: n.online ? '#4caf50' : '#9e9e9e', color: '#1b3a1d', fontSize: 16 }}>
                                {n.online ? <CheckCircleOutlined /> : <MinusCircleOutlined />}
                              </span>
                            </Tooltip>
                          </td>
                          <td style={td}>
                            <span className="probe-node-name" tabIndex={0} title={n.name}>{n.name}</span>
                            {n.note && <div className="probe-node-note">{n.note}</div>}
                          </td>
                          {admin && <td style={td}>{n.ip}{n.ip6 && <><br />{n.ip6}</>}</td>}
                          {admin && <td style={td}>
                            <Tooltip title="上一次完整同步的耗时，包含代理和面板处理。转发延迟可在「线路健康」中查看。">
                              <span>{n.online && typeof s?.panel_sync_ms === 'number' && s.panel_sync_ms > 0
                                ? (s.panel_sync_ms < 0.1 ? '<0.1' : s.panel_sync_ms.toFixed(1)) + ' ms' : '—'}</span>
                            </Tooltip>
                          </td>}
                          <td style={td}>
                            <Tooltip title={<>TCP 连接: {n.conns_tcp}<br />UDP 会话: {n.conns_udp}</>}>
                              <span style={{ display: 'inline-block', cursor: 'default' }}>{s && s.available?.network !== false ? <>{fmtRate(s.net_tx)}↑<br />{fmtRate(s.net_rx)}↓</> : '—'}</span>
                            </Tooltip>
                            {admin && g.type === 'out' && <div className="probe-node-note">容量 {n.capacity_mbps ? n.capacity_mbps + ' Mbps' : '未标定'}</div>}
                          </td>
                          <td style={td}>{s ? fmtDuration(s.uptime) : '-'}</td>
                          <td style={td}>{s && s.available?.network !== false && s.net_tx_total != null && s.net_rx_total != null
                            ? <>{fmtBytes(s.net_tx_total)}↑<br />{fmtBytes(s.net_rx_total)}↓</> : '—'}</td>
                          <td style={td}>{s && s.available?.cpu !== false ? <Bar pct={s.cpu} color="#e91e63" /> : '—'}</td>
                          <td style={td}>{s && s.available?.memory !== false && s.mem_total > 0 ? <Bar pct={pct(s.mem_used, s.mem_total)} color={purple} /> : '—'}</td>
                          <td style={td}>{s && s.disk_total > 0 ? <Bar pct={pct(s.disk_used, s.disk_total)} color={purple} /> : '—'}</td>
                          {admin && (
                            <td className="probe-action-cell" style={{ ...td, padding: '6px 8px' }}>
                              <div className="probe-actions">
                                <Tooltip title="节点管理">
                                  <Button className="probe-icon-button" size="small" aria-label={'节点管理 · ' + n.name}
                                    href={'#/admin/services?node_id=' + n.id} icon={<ToolOutlined />} />
                                </Tooltip>
                                <Tooltip title="历史监控">
                                  <Button className="probe-icon-button" size="small" aria-label={`历史监控 · ${n.name}`}
                                    href={'#' + historyLink(n.id)} icon={<AreaChartOutlined />} />
                                </Tooltip>
                                {n.online && !n.uninstalling && site.node_version && n.version !== site.node_version &&
                                  <Tooltip title={'检查滚动升级 · 当前 ' + (n.version || '版本未知')}>
                                    <Button className="probe-icon-button" size="small" aria-label={'滚动升级 · ' + n.name}
                                      href={'#/admin/rollouts?action=upgrade&node_id=' + n.id}
                                      icon={<ArrowUpOutlined style={{ color: '#e91e63' }} />} />
                                  </Tooltip>}
                                {g.type === 'out' && iconBtn(`出口权重（当前 ${n.weight}）`, <ControlOutlined />, () => {
                                  setWeight(n.weight)
                                  setWeightOf(n)
                                })}
                                {g.type === 'out' && (
                                  <Button size="small" className="probe-capacity-button" aria-label={`设置出口容量 · ${n.name}`}
                                    onClick={() => {
                                      setCapacity(String(n.capacity_mbps ?? 0))
                                      setCapacityOf(n)
                                    }}>容量</Button>
                                )}
                                {iconBtn('备注', <EditOutlined />, () => {
                                  setNote(n.note)
                                  setNoteOf(n)
                                })}
                                {n.terminal && iconBtn('在线终端', <CodeOutlined />, () => setTerm(n))}
                                {iconBtn('详情', <InfoCircleOutlined />, () => setDetail(detailId === n.id ? null : n.id))}
                                {(n.uninstalling || (n.online && n.service_name && n.server_ip)) && (
                                  <Tooltip title={n.uninstalling ? '卸载中，等待节点回报' : '卸载节点端'}>
                                    <Button className="probe-delete-button" size="small" danger icon={<StopOutlined />} loading={n.uninstalling} aria-label="卸载节点端" onClick={() => confirmUninstall(n)}>卸载</Button>
                                  </Tooltip>
                                )}
                                {!n.online && !n.uninstalling && (
                                  <Button className="probe-delete-button" size="small" danger icon={<DeleteOutlined />} onClick={() => confirmDelete(n)}>删除</Button>
                                )}
                              </div>
                              {n.uninstall_error && (
                                <Tooltip title={n.uninstall_error}>
                                  <div className="probe-uninstall-error" tabIndex={0}>卸载未确认</div>
                                </Tooltip>
                              )}
                            </td>
                          )}
                        </tr>
                      )
                    })}
                  </tbody>
                </table>
              </div>
              {detail && (
                <div style={{ background: 'var(--probe-chip)', borderRadius: 8, padding: 12, marginTop: 8 }}>
                  {detail.ports && (
                    <div style={{ display: 'flex', gap: '6px 18px', flexWrap: 'wrap', alignItems: 'center', marginBottom: 10 }}>
                      <b>对外端口</b>
                      {Object.entries(detail.ports).map(([type, port]) => (
                        <span key={type}>{type === 'reverse' ? '反向' : type === 'direct' ? 'Direct' : type.toUpperCase()} <b style={{ color: purple }}>{port}</b></span>
                      ))}
                    </div>
                  )}
                  <pre style={{ margin: 0, fontSize: 12, overflowX: 'auto' }}>
                    {JSON.stringify({ name: detail.name, version: detail.version, conns: detail.conns, last_seen: detail.last_seen, ...(detail.status ?? {}) }, null, 2)}
                  </pre>
                </div>
              )}
            </div>
          )
        })}
      </div>
      <TerminalModal node={term} onClose={() => setTerm(null)} />
      <Modal title={`出口容量 · ${capacityOf?.name ?? ''}`} open={admin && !!capacityOf} okText="保存" cancelText="取消"
        onCancel={() => setCapacityOf(null)} onOk={saveCapacity} confirmLoading={savingCapacity}
        okButtonProps={{ disabled: !validCapacity }}>
        <Input aria-label="出口容量（Mbps）" inputMode="numeric" addonAfter="Mbps" value={capacity}
          status={validCapacity ? undefined : 'error'} disabled={savingCapacity}
          onChange={(e) => setCapacity(e.target.value.trim())} onPressEnter={saveCapacity} />
        <Typography.Paragraph type={validCapacity ? 'secondary' : 'danger'} style={{ margin: '10px 0 0' }}>
          请填写 1 到 1,000,000 之间的整数。填 0 取消标定。标定值优先于全局调度的带宽估算，仅供调度参考，不会限制节点速率。
        </Typography.Paragraph>
      </Modal>
      <Modal
        title={`备注 - ${noteOf?.name ?? ''}`}
        open={!!noteOf}
        okText="保存"
        cancelText="取消"
        onCancel={() => setNoteOf(null)}
        onOk={() =>
          api('PUT', `/admin/nodes/${noteOf!.id}/note`, { note }).then(
            () => {
              message.success('已保存')
              setNoteOf(null)
              load()
            },
            (e) => message.error(String(e.message || e)),
          )
        }
      >
        <Input maxLength={80} showCount value={note} onChange={(e) => setNote(e.target.value)} placeholder="例如：洛杉矶 CN2 / 备用机" />
        <p style={{ color: '#79747e', margin: '10px 0 0' }}>
          同一个设备组里有多台机器时用来区分。备注显示在探针页的节点名称下面，能看到这个节点的用户都能看到，探针 API 也会返回。留空即清除。
        </p>
      </Modal>
      <Modal title="探针 API" open={apiKey !== null} footer={null} width={680} onCancel={() => setApiKey(null)}>
        <p style={{ color: '#79747e' }}>
          给监控脚本、机器人等外部程序用的接口。这是你个人的密钥：用它能读到的内容和你在本页看到的一样{user.admin ? '，管理员的密钥还可以设置出口权重、升级节点' : ''}。
          密钥只能访问这几个接口，不能用来登录。
        </p>
        {apiKey ? (
          <>
            <Input.Password readOnly value={apiKey} addonBefore="密钥" />
            <div style={{ margin: '12px 0', display: 'flex', gap: 10 }}>
              <Button onClick={() => navigator.clipboard.writeText(apiKey).then(() => message.success('已复制'))}>复制密钥</Button>
              <Popconfirm title="重置后旧密钥立即失效，确定吗？" onConfirm={() => keyAction('POST', '/user/probe_api/reset', '已生成新密钥')}>
                <Button>重置密钥</Button>
              </Popconfirm>
              <Popconfirm title="停用后外部程序将无法访问，确定吗？" onConfirm={() => keyAction('DELETE', '/user/probe_api', '已停用')}>
                <Button danger>停用</Button>
              </Popconfirm>
            </div>
            <pre style={{ background: '#f3edf7', borderRadius: 8, padding: 12, fontSize: 12, whiteSpace: 'pre-wrap', wordBreak: 'break-all' }}>
{`# 你能看到的设备组和节点（速率、连接数、权重、CPU、内存等）
curl -H "X-API-Key: 密钥" ${location.origin}/api/v1/open/status

# 单个节点
curl -H "X-API-Key: 密钥" ${location.origin}/api/v1/open/nodes/节点ID` + (user.admin ? `

# （管理员）设置出口权重（0 恢复默认）
curl -X PUT -H "X-API-Key: 密钥" -H "Content-Type: application/json" -d '{"weight": 5}' ${location.origin}/api/v1/open/nodes/节点ID/weight

# （管理员）设置节点备注（空字符串清除）
curl -X PUT -H "X-API-Key: 密钥" -H "Content-Type: application/json" -d '{"note": "洛杉矶 CN2"}' ${location.origin}/api/v1/open/nodes/节点ID/note

# （管理员）创建单节点滚动升级任务，需节点授权，202 仅表示已受理
curl -X POST -H "X-API-Key: 密钥" ${location.origin}/api/v1/open/nodes/节点ID/upgrade` : '')}
            </pre>
            <p style={{ color: '#79747e', margin: 0 }}>也可以用请求头 Authorization: Bearer 密钥。节点 ID 在 status 返回的数据里。</p>
          </>
        ) : (
          <Button type="primary" onClick={() => keyAction('POST', '/user/probe_api/reset', '已生成密钥')}>生成密钥并启用</Button>
        )}
      </Modal>
      <Modal
        title={`出口权重 - ${weightOf?.name ?? ''}`}
        open={!!weightOf}
        okText="保存"
        cancelText="取消"
        onCancel={() => setWeightOf(null)}
        onOk={() =>
          api('PUT', `/admin/nodes/${weightOf!.id}/weight`, { weight: weight ?? 0 }).then(
            () => {
              message.success('权重已保存，节点同步后用于新连接的调度')
              setWeightOf(null)
              load()
            },
            (e) => message.error(String(e.message || e)),
          )
        }
      >
        <InputNumber min={0} max={10000} precision={0} value={weight} onChange={setWeight} style={{ width: '100%' }} />
        <Typography.Paragraph type="secondary" style={{ margin: '10px 0 0' }}>
          权重越大，节点可分担的连接越多。实际分配还取决于出口组的调度策略和线路状态。填 0 恢复默认（节点启动参数 -weight，没有则为 1）。
        </Typography.Paragraph>
      </Modal>
    </div>
  )
}
