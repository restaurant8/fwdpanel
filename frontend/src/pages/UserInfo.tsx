import { useEffect, useState } from 'react'
import { useNavigate } from 'react-router-dom'
import { App as AntApp, Button, Card, Input, Switch, Typography } from 'antd'
import { DisconnectOutlined, LinkOutlined, LockOutlined, PlusCircleOutlined, SettingOutlined, SyncOutlined } from '@ant-design/icons'
import { api, NamedGroup, Plan, setToken } from '../api'
import { useAuth } from '../App'
import { errMsg, fmtTime, fmtTraffic } from '../util'

export default function UserInfo() {
  const { user, site, reload } = useAuth()
  const { message, modal } = AntApp.useApp()
  const nav = useNavigate()
  const [groupName, setGroupName] = useState('')
  const [pw, setPw] = useState({ old: '', next: '', again: '' })
  const [plan, setPlan] = useState<Plan | null>(null)
  const [inv, setInv] = useState<{ enabled: boolean; code: string; invited: number; rate: number } | null>(null)
  const inviteLink = inv ? `${window.location.origin}/#/register/${inv.code}` : ''
  useEffect(() => {
    reload().then(() => message.success('刷新用户信息成功'))
    api<{ my_plan: Plan | null }>('GET', '/shop').then((r) => setPlan(r.my_plan)).catch(() => {})
    api('GET', '/user/invite').then(setInv).catch(() => {})
    // 用户组名称只有管理员接口能查；普通用户显示组 ID
    if (user.admin)
      api<NamedGroup[]>('GET', '/admin/usergroups')
        .then((gs) => setGroupName(gs.find((g) => g.id === user.group_id)?.name ?? ''))
        .catch(() => {})
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const act = (fn: () => Promise<unknown>, ok: string) => fn().then(() => { message.success(ok); reload() }, (e) => message.error(errMsg(e)))
  const periodic = plan && (plan.type === '月付' || plan.type === '日付')
  const renew = () =>
    modal.confirm({
      title: `续费套餐「${plan?.name}」？`,
      content: `将从钱包余额扣除 ${plan?.price} 元（当前余额 ${user.balance} 元），到期时间顺延一个周期，已用流量清零。`,
      onOk: () => act(() => api('POST', '/shop/renew', { plan_id: plan?.id, expected_price: plan?.price }), '续费成功'),
    })
  const bindTG = async () => {
    try {
      const r = await api<{ code: string; bot: string }>('POST', '/user/telegram/bind')
      modal.info({
        title: '关联 Telegram', width: 520, okText: '我已发送',
        onOk: () => reload(),
        content: (
          <>
            <p>
              打开机器人 <a href={`https://t.me/${r.bot}?start=${r.code}`} target="_blank" rel="noreferrer">@{r.bot}</a> 并点击"开始"，
              或者手动给它发送下面这条消息：
            </p>
            <Typography.Paragraph copyable code>{`/bind ${r.code}`}</Typography.Paragraph>
            <p>机器人回复"已关联"后，回到这里点"我已发送"。</p>
          </>
        ),
      })
    } catch (e) {
      message.error(errMsg(e))
    }
  }

  const resetPw = async () => {
    if (pw.next !== pw.again) return message.error('两次输入的新密码不一致')
    // 新密码留空则随机生成
    const next = pw.next || Array.from(crypto.getRandomValues(new Uint8Array(9)), (b) => b.toString(36)).join('').slice(0, 14)
    try {
      const updated = await api<{ token: string }>('POST', '/user/password', { old: pw.old, new: next })
      setToken(updated.token)
      setPw({ old: '', next: '', again: '' })
      if (pw.next) message.success('密码已重置')
      else modal.success({
        title: '请保存新密码', okText: '我已保存',
        content: <><Typography.Paragraph code copyable>{next}</Typography.Paragraph>只显示一次。复制后请及时清理剪贴板。</>,
      })
    } catch (e) {
      message.error(errMsg(e))
    }
  }

  const setAutoRenew = async (on: boolean) => {
    try {
      await api('POST', '/user/auto_renew', { on })
      reload()
    } catch (e) {
      message.error(errMsg(e))
    }
  }

  const row = (label: string, value: React.ReactNode, extra?: React.ReactNode) => (
    <div className="info-row">
      <b>{label}</b>
      <span>{value}</span>
      {extra}
    </div>
  )

  return (
    <>
      <Card title="用户信息">
        {row('用户名', user.username)}
        {row('用户类型', user.admin ? '管理员' : '普通用户')}
        {row('用户组', groupName || `#${user.group_id}`)}
        {row('套餐', plan ? `${plan.name} (#${plan.id})` : `#${user.plan_id}`)}
        {row('套餐失效', fmtTime(user.expire_at))}
        {row('续费价格', `${periodic ? plan!.price : 0} 元`, <Button icon={<SyncOutlined />} disabled={!periodic} onClick={renew}>立即续费</Button>)}
        {row('流量', fmtTraffic(user.traffic_used, user.traffic_limit))}
        {row('最大规则数', user.max_rules || '不限')}
        {row('钱包余额', `${user.balance} 元`, <Button icon={<PlusCircleOutlined />} onClick={() => nav('/shop')}>充值</Button>)}
        {row(
          'Telegram 关联',
          user.tg_bound ? '已关联' : '未关联',
          <>
            <Button icon={<LinkOutlined />} disabled={!site.tg_enabled} onClick={bindTG}>关联</Button>
            <Button danger icon={<DisconnectOutlined />} disabled={!user.tg_bound} onClick={() => act(() => api('POST', '/user/telegram/unbind'), '已取消关联')}>取消关联</Button>
          </>,
        )}
        <div className="info-row" style={{ marginBottom: inv?.enabled ? 14 : 0 }}>
          <b>推送信息</b>
          <Button
            icon={<SettingOutlined />}
            onClick={() =>
              modal.confirm({
                title: '推送信息设置',
                content: `关联 Telegram 后，套餐即将到期、流量用尽、邀请返利到账时会收到提醒。当前状态：${user.push_off ? '已关闭' : '已开启'}。`,
                okText: user.push_off ? '开启推送' : '关闭推送', cancelText: '保持不变',
                onOk: () => act(() => api('POST', '/user/push', { off: !user.push_off }), '已保存'),
              })
            }
          >
            设置
          </Button>
        </div>
        {inv?.enabled && (
          <div className="info-row" style={{ marginBottom: 0 }}>
            <b>邀请链接</b>
            <Typography.Text copyable={{ text: inviteLink }} style={{ wordBreak: 'break-all' }}>{inviteLink}</Typography.Text>
            <span>已邀请 {inv.invited} 人，返利 {inv.rate}%</span>
          </div>
        )}
      </Card>
      <Card title="账户设置">
        <div style={{ display: 'flex', alignItems: 'center', gap: 16 }}>
          <div>
            <Typography.Title level={4} style={{ marginTop: 16 }}>自动续费</Typography.Title>
            <div className="quote">如果您的套餐临近到期，或者流量用完，系统将自动续费。请保证余额充足，否则会续费失败。</div>
          </div>
          <Switch checked={user.auto_renew} onChange={setAutoRenew} />
        </div>
        <Typography.Title level={4}>重置密码</Typography.Title>
        <div className="quote">如果您的密码已泄漏，可以在这里重置。重置后会撤销原登录凭据、探针 API 密钥和在线终端，仅当前页面获得新凭据。</div>
        <div style={{ maxWidth: 530, display: 'flex', flexDirection: 'column', gap: 24, marginTop: 32 }}>
          <Input.Password prefix={<LockOutlined />} placeholder="当前密码" autoComplete="current-password" value={pw.old} onChange={(e) => setPw({ ...pw, old: e.target.value })} visibilityToggle={false} />
          <Input.Password prefix={<LockOutlined />} placeholder="新密码，留空随机生成。" autoComplete="new-password" value={pw.next} onChange={(e) => setPw({ ...pw, next: e.target.value })} visibilityToggle={false} />
          <Input.Password prefix={<LockOutlined />} placeholder="确认新密码" autoComplete="new-password" value={pw.again} onChange={(e) => setPw({ ...pw, again: e.target.value })} visibilityToggle={false} />
          <div>
            <Button type="primary" danger onClick={resetPw}>重置密码</Button>
          </div>
        </div>
      </Card>
    </>
  )
}
