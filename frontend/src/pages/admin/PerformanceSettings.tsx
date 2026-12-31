import { useEffect, useState } from 'react'
import { Alert, App, Button, Card, Radio, Space, Tag, theme, Typography } from 'antd'
import { CloudOutlined, ThunderboltOutlined } from '@ant-design/icons'
import { errMsg } from '../../util'
import { PerformanceMode, refreshIntervals, usePerformanceMode } from './usePerformanceMode'

const choices = [
  { value: 'performance', label: '高性能模式', icon: <ThunderboltOutlined aria-hidden />, detail: '优先保证管理页面的刷新速度。' },
  { value: 'light', label: '轻量模式', icon: <CloudOutlined aria-hidden />, detail: '优先节省面板内存，适合小内存服务器。' },
] as const

export default function PerformanceSettings() {
  const { token } = theme.useToken()
  const { message } = App.useApp()
  const [draft, setDraft] = useState<PerformanceMode>()
  const { mode, loading, saving, error, reload, save } = usePerformanceMode()
  // 另一个管理员已切换模式时，避免旧选项继续覆盖实际状态。
  useEffect(() => { setDraft(undefined) }, [mode])
  const selected = draft ?? mode
  const disabled = !mode || saving || !!error
  const submit = async () => {
    if (disabled || loading || !draft || draft === mode) return
    try {
      await save(draft)
      message.success(draft === 'light' ? '已切换到轻量模式' : '已切换到高性能模式')
    } catch (e) {
      message.error('运行模式保存失败 · ' + errMsg(e))
    } finally {
      setDraft(undefined)
    }
  }
  return <Card title="运行模式" className="performance-settings" loading={!mode && !error}>
    {error && <Alert type="error" showIcon message={'运行模式读取失败 · ' + error}
      action={<Button size="small" loading={loading} onClick={reload}>重新读取</Button>} />}
    <Radio.Group aria-label="运行模式" value={selected} disabled={disabled} onChange={e => setDraft(e.target.value)}>
      {choices.map(({ value, label, icon, detail }) => {
        const { dashboard, routes } = refreshIntervals[value]
        return <Radio key={value} value={value} style={selected === value && !error
          ? { borderColor: token.colorPrimary, backgroundColor: token.colorPrimaryBg } : { borderColor: token.colorBorderSecondary }}>
          <Space wrap size={[8, 4]}>
            <strong>{icon} {label}</strong>
            {value === 'performance' && <Typography.Text type="secondary">默认</Typography.Text>}
            {value === mode && !error && <Tag color="blue">当前</Tag>}
          </Space>
          <span>{detail}</span>
          <Typography.Text type="secondary">仪表盘和历史曲线每 {dashboard / 1000} 秒刷新，线路健康每 {routes / 1000} 秒刷新。</Typography.Text>
        </Radio>
      })}
    </Radio.Group>
    <div className="performance-actions">
      <Typography.Text type="secondary">切换无需重启，转发内核、现有连接和延迟探测保持不变。</Typography.Text>
      <Button type="primary" loading={saving} disabled={disabled || loading || selected === mode} onClick={submit}>保存运行模式</Button>
    </div>
  </Card>
}
