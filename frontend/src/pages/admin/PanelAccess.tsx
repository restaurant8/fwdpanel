import { useEffect, useState } from 'react'
import { Alert, App, Button, Card, Descriptions, Input, Space, Tag, Typography } from 'antd'
import { ReloadOutlined } from '@ant-design/icons'
import { api } from '../../api'
import { useAuth } from '../../App'
import { errMsg } from '../../util'

interface PanelInfo {
  access: 'http' | 'manual' | 'auto'
  ha: boolean
  started_at: string
  database: string
  editable: boolean
  base: string[] | null
  extra: string[]
  revision: number
  limit: number
}

const accessModes = { http: 'HTTP', manual: '自备 HTTPS 证书', auto: '自动 HTTPS' }

export default function PanelAccess() {
  const { site } = useAuth()
  const { message, modal } = App.useApp()
  const [info, setInfo] = useState<PanelInfo>()
  const [error, setError] = useState('')
  const [name, setName] = useState('')
  const [busy, setBusy] = useState(false)
  const [refresh, setRefresh] = useState(0)
  useEffect(() => {
    const ctrl = new AbortController()
    setBusy(true)
    api<PanelInfo>('GET', '/admin/panel', undefined, ctrl.signal).then(data => {
      if (!ctrl.signal.aborted) { setInfo(data); setError('') }
    }, e => { if (!ctrl.signal.aborted) setError(errMsg(e)) })
      .finally(() => { if (!ctrl.signal.aborted) setBusy(false) })
    return () => ctrl.abort()
  }, [refresh])

  const change = (action: 'add' | 'remove', domain: string) => {
    if (!domain || busy || !info?.editable) return
    const add = action === 'add'
    modal.confirm({
      title: <span style={{ overflowWrap: 'anywhere' }}>{add ? '添加' : '移除'}入口 {domain}？</span>,
      content: add
        ? '请确认你拥有此域名并已将它解析到本机。首次通过新域名访问时将自动申请证书，原入口继续可用。'
        : '该域名将停止接受新请求。请确认所有用户、离线节点、支付回调和外部服务都已改用其他地址。',
      okText: add ? '添加入口' : '移除入口', cancelText: '取消', okButtonProps: { danger: !add },
      onOk: async () => {
        setBusy(true)
        try {
          setInfo(await api<PanelInfo>('PUT', '/admin/panel/domains', { action, name: domain, revision: info.revision }))
          if (add) setName('')
          message.success(add ? '已添加，请打开新入口确认可以登录。' : '已移除附加入口。')
        } catch (e) { message.error(errMsg(e)) }
        finally { setBusy(false) }
      },
    })
  }
  const base = info?.base ?? []
  const records = [...base, ...(info?.extra ?? [])]
  return <Card title="面板入口与状态" extra={<Button icon={<ReloadOutlined />} loading={busy}
    onClick={() => setRefresh(n => n + 1)}>刷新</Button>}>
    <Space direction="vertical" style={{ width: '100%', overflowWrap: 'anywhere' }} size={14}>
      {error && <Alert type="error" showIcon message={error} />}
      <Descriptions column={{ xs: 1, sm: 2, lg: 3 }} size="small">
        <Descriptions.Item label="管理入口"><Typography.Text copyable>{window.location.origin}</Typography.Text></Descriptions.Item>
        <Descriptions.Item label="当前版本">{site.version}</Descriptions.Item>
        <Descriptions.Item label="启动时间">{info ? new Date(info.started_at).toLocaleString() : '—'}</Descriptions.Item>
        <Descriptions.Item label="面板监听">{info ? accessModes[info.access] : '—'}</Descriptions.Item>
        <Descriptions.Item label="部署">{info ? (info.ha ? '高可用' : '单机') : '—'}</Descriptions.Item>
        <Descriptions.Item label="数据库">{info?.database || '—'}</Descriptions.Item>
      </Descriptions>
      {records.map((domain, index) => (
        <Space key={domain} wrap>
          <Tag>{index >= base.length ? '附加入口' : index === 1 ? '节点默认域名' : '安装域名'}</Tag>
          {info?.access === 'auto'
            ? <a href={'https://' + domain} target="_blank" rel="noopener noreferrer">{domain}</a>
            : <span>{domain}</span>}
          {index >= base.length && <Button size="small" danger disabled={busy || !!error || domain === window.location.hostname}
            onClick={() => change('remove', domain)}>移除</Button>}
        </Space>
      ))}
      {info && (info.editable ? <>
        <Typography.Text type="secondary">
          所有入口访问同一面板。先设置 DNS 解析，再添加域名，最后打开新入口验证。安装域名会保留，修改安装域名列表后需重新核对附加入口。
        </Typography.Text>
        <Space wrap>
          <Input aria-label="附加域名" placeholder="例如 panel.example.com" maxLength={253} value={name}
            disabled={busy || !!error || records.length >= info.limit} onChange={e => setName(e.target.value)} />
          <Button disabled={busy || !!error || !name.trim() || records.length >= info.limit}
            onClick={() => change('add', name.trim())}>添加 HTTPS 入口</Button>
          <Typography.Text type="secondary">已用 {records.length} / {info.limit}</Typography.Text>
        </Space>
      </> : <Typography.Text type="secondary">
        {info.ha ? '高可用部署请在负载均衡或各副本统一配置域名和证书。'
          : info.access === 'manual' ? '使用自备证书时，请先确认证书覆盖所有新域名，再调整服务器配置。'
          : '反向代理部署请在代理上配置域名。直连部署要开启自动 HTTPS，可在服务器输入 fwd，选择面板的「应急维护」。'}
      </Typography.Text>)}
      <Typography.Text type="secondary">要更改节点主备地址，请到「节点通信」。更改面板入口不会主动迁移节点。</Typography.Text>
    </Space>
  </Card>
}
