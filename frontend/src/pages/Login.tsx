import { useState, useEffect, useCallback } from 'react'
import { useNavigate, useLocation, useParams, useSearchParams } from 'react-router-dom'
import { App as AntApp, Button, Card, Checkbox, Form, Input, Space, Typography } from 'antd'
import { LockOutlined, UserOutlined } from '@ant-design/icons'
import { api, setToken, Site } from '../api'
import { errMsg } from '../util'

export default function Login({ site, onLogin }: { site: Site; onLogin: () => Promise<void> }) {
  const { message } = AntApp.useApp()
  const nav = useNavigate()
  const [params] = useSearchParams()
  const { inviter } = useParams()
  const { pathname } = useLocation()
  const invite = inviter || params.get('invite') || ''
  const registration = !!(site.allow_register && (invite || site.register_policy !== 2) && (pathname.startsWith('/register') || invite))
  const mode = registration ? 'register' : 'login'
  const [busy, setBusy] = useState(false)

  const required = mode === 'register' && site.allow_register && site.register_captcha_policy === 1
  const [code, setCode] = useState<{ id: string; image: string }>()
  const [form] = Form.useForm()
  const refresh = useCallback(async () => {
    form.resetFields(['captcha'])
    setCode(undefined)
    try {
      setCode(await api('GET', '/auth/captcha'))
    } catch (e) { message.error(errMsg(e)) }
  }, [form, message])
  useEffect(() => { if (required) void refresh() }, [required, refresh])

  const submit = async (v: { username: string; password: string; remember?: boolean; captcha?: string; invite?: string }) => {
    setBusy(true)
    try {
      const r = await api<{ token: string }>('POST', `/auth/${mode}`, mode === 'register' ? { username: v.username, password: v.password, invite: v.invite?.trim() ?? invite, captcha_id: code?.id, captcha: v.captcha } : { username: v.username, password: v.password })
      setToken(r.token, v.remember)
      await onLogin()
      nav('/')
    } catch (e) {
      message.error(errMsg(e))
      if (required) void refresh()
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="login-wrap">
      <Card bordered={false} title={registration ? '注册' : '登录'}>
        <Form form={form} onFinish={submit} initialValues={{ invite }}>
          <Form.Item name="username" rules={[{ required: true, message: '请输入用户名' }]}>
            <Input prefix={<UserOutlined />} placeholder="用户名" autoComplete="username" />
          </Form.Item>
          <Form.Item name="password" rules={[{ required: true, message: '请输入密码' }]}>
            <Input.Password
              prefix={<LockOutlined />}
              placeholder="密码"
              autoComplete={mode === 'login' ? 'current-password' : 'new-password'}
            />
          </Form.Item>
          {registration && <>
            <Form.Item name="confirm" preserve={false} dependencies={['password']} hasFeedback rules={[
              { required: true, message: '请确认密码' },
              ({ getFieldValue }) => ({ validator: (_, v) => !v || v === getFieldValue('password') ? Promise.resolve() : Promise.reject(new Error('两次密码输入不一致')) })
            ]}>
              <Input.Password prefix={<LockOutlined />} placeholder="确认密码" autoComplete="new-password" />
            </Form.Item>
            {site.register_policy === 0 && <Form.Item name="invite" preserve={false}>
              <Input addonBefore="邀请代码" placeholder="选填" />
            </Form.Item>}
          </>}
          {required && (
            <div style={{ display: 'flex', gap: 10 }}>
              <Form.Item name="captcha" preserve={false} rules={[{ required: true, message: '请输入验证码' }]} style={{ flex: 1 }}>
                <Input inputMode="numeric" maxLength={5} placeholder="验证码" autoComplete="off" />
              </Form.Item>
              <button type="button" onClick={refresh} aria-label="更换验证码" style={{ border: 0, padding: 0, cursor: 'pointer', background: 'none', height: 40 }}>
                {code ? <img height={40} alt="点击更换验证码" src={code.image} /> : '重新加载'}
              </button>
            </div>
          )}
          <Form.Item name="remember" valuePropName="checked">
            <Checkbox>在此设备记住登录（仅限私人设备）</Checkbox>
          </Form.Item>
          <Space size={14}>
            <Button disabled={required && !code} type="primary" htmlType="submit" loading={busy}>
              {registration ? '注册' : '登录'}
            </Button>
            {(registration || (site.allow_register && site.register_policy !== 2)) &&
              <Typography.Link onClick={() => { form.resetFields(); nav(registration ? '/login' : '/register') }}>
                {registration ? '前往登录' : '前往注册'}
              </Typography.Link>}
          </Space>
        </Form>
      </Card>
    </div>
  )
}
