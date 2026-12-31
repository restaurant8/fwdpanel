import { useEffect, useRef, useState } from 'react'
import { Alert, App as AntApp, Button, Card, Popconfirm, Space, Tag } from 'antd'
import { api } from '../../api'
import { errMsg } from '../../util'

interface UpdateInfo { current: string; latest: string; has_update: boolean; unsupported: string; error?: string; url?: string }

// 面板升级和节点滚动升级单独确认。
export default function VersionCard() {
  const { message } = AntApp.useApp()
  const [info, setInfo] = useState<UpdateInfo | null>(null)
  const [busy, setBusy] = useState('')
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const pending = useRef<AbortController | null>(null)
  const applying = useRef(false)
  const load = (refresh = false) => {
    pending.current?.abort()
    const ctrl = new AbortController()
    pending.current = ctrl
    setLoading(true)
    setError('')
    api<UpdateInfo>('GET', '/admin/update' + (refresh ? '?refresh=1' : ''), undefined, ctrl.signal)
      .then(data => { if (!ctrl.signal.aborted) setInfo(data) }, e => { if (!ctrl.signal.aborted) setError(errMsg(e)) })
      .finally(() => { if (!ctrl.signal.aborted) setLoading(false) })
  }
  useEffect(() => {
    load()
    return () => { pending.current?.abort() }
  }, [])
  const upgrade = async () => {
    if (applying.current) return
    applying.current = true
    setBusy('正在下载并校验新版本...')
    try {
      const r = await api<{ version: string }>('POST', '/admin/update')
      setBusy(`已下载 ${r.version}，面板正在重启...`)
      // 面板重启只要一两秒；等它带着新版本号回来
      for (let i = 0; i < 60; i++) {
        await new Promise((ok) => setTimeout(ok, 1000))
        if (pending.current?.signal.aborted) return
        const s = await api<{ version: string }>('GET', '/site', undefined, AbortSignal.timeout(3000)).catch(() => null)
        if (s?.version === r.version) {
          message.success(`面板已升级到 ${r.version}，页面即将刷新`)
          setTimeout(() => location.reload(), 1500)
          return
        }
      }
      message.error('面板没有在 1 分钟内恢复，请在服务器输入 fwd，选择面板的「故障摘要」。')
    } catch (e: any) {
      message.error(String(e.message || e))
    }
    applying.current = false
    setBusy('')
  }
  return (
    <Card title="版本" style={{ marginBottom: 16 }}>
      <Space wrap size="middle">
        <span>当前版本 <Tag color="blue">{info?.current ?? '-'}</Tag></span>
        {info?.latest && <span>最新版本 <Tag color={info.has_update ? 'red' : 'green'}>{info.latest}</Tag></span>}
        {info?.has_update && !info.unsupported && !error && !loading && (
          <Popconfirm title={`升级到 ${info.latest}？面板将重启，管理和同步会短暂中断。请确认已备份数据库并核对版本兼容性。`} onConfirm={upgrade} disabled={!!busy}>
            <Button type="primary" loading={!!busy}>{busy || '一键升级'}</Button>
          </Popconfirm>
        )}
        {info && !error && !loading && !info.has_update && !info.error && info.latest && <span style={{ color: '#888' }}>已是最新版本</span>}
        <Button onClick={() => load(true)} loading={loading} disabled={!!busy || (!!info?.unsupported && !info.latest && !info.error)}>检查更新</Button>
        <Button href="#/admin/rollouts?action=upgrade">节点滚动升级</Button>
        {info?.url && info.has_update && <a href={info.url} target="_blank" rel="noreferrer">更新说明</a>}
      </Space>
      {error && <Alert style={{ marginTop: 12 }} type="error" showIcon message={error} />}
      {info?.error && <Alert style={{ marginTop: 12 }} type="warning" showIcon message={`检查更新失败：${info.error}`} />}
      {info?.unsupported && <Alert style={{ marginTop: 12 }} type="info" showIcon message={info.unsupported} />}
    </Card>
  )
}
