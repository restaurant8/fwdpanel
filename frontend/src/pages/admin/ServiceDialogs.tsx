import { useEffect, useState } from 'react'
import { Alert, App, Button, Checkbox, Form, InputNumber, Modal, Switch, Typography } from 'antd'
import { api, ApiError } from '../../api'
import { errMsg } from '../../util'
import { checkPolicy, HealingPolicy, limits, ServiceNode, titleOf, unavailable } from './serviceMetrics'

interface DialogProps {
  target: ServiceNode
  current?: ServiceNode
  close: () => void
  stale: boolean
}

export function RestartConfirm({ target, current, close, stale, checking, submitting, run }: DialogProps & {
  checking: boolean; submitting: boolean; run: (confirmedActive: number) => Promise<void>
}) {
  const [confirmed, setConfirmed] = useState(0)
  const [error, setError] = useState('')
  const active = current?.active ?? 0
  useEffect(() => setConfirmed(0), [active, current?.boot])
  const problem = stale ? '管理数据刷新失败，请关闭窗口并刷新。'
    : !current || target.boot !== current.boot || target.group_id !== current.group_id ? '节点进程已变更，请关闭窗口后重新确认。'
    : unavailable(current, 'restart')
  const disabled = checking || !!problem || !!error || (active > 0 && active !== confirmed)
  return <Modal open title="确认重启节点进程" className="service-dialog" maskClosable={false}
    onCancel={() => !submitting && close()} closable={!submitting} cancelButtonProps={{ disabled: submitting }}
    okText={active ? '确认强制重启' : '确认重启'} cancelText="取消" okButtonProps={{ danger: true, disabled }}
    confirmLoading={submitting}
    onOk={async () => {
      if (disabled || submitting) return
      try {
        await run(confirmed)
        close()
      } catch (e) {
        setError(errMsg(e))
      }
    }}>
    <strong>{titleOf(target)} · {target.group_name}</strong>
    <p>节点端将按原启动参数重新运行，转发会短暂中断。主机和其他进程继续运行。请先确认备用线路可用。</p>
    {checking ? <Alert showIcon type="info" message="正在核对节点进程和活动会话…" />
      : problem || error ? <Alert showIcon type="error" message={error || problem} /> : active > 0 ?
      <Alert showIcon type="warning" message={<>当前有 <strong>{active}</strong> 个活动会话</>}
        description={<Checkbox checked={confirmed === active} disabled={submitting}
          onChange={(e) => setConfirmed(e.target.checked ? active : 0)}>
          我确认允许强制重启，执行时所有活动会话都将断开
        </Checkbox>} />
      : <Alert showIcon type="info" message="当前无活动会话。如果执行前出现新会话，节点会拒绝重启。" />}
  </Modal>
}

export function RestartHelp() {
  return <>在节点启动参数中加入 <code>-enable-restart</code>，或在 <code>config.yml</code> 中设置 <code>enable-restart: true</code> 后重启节点端。<code>DISABLE_EXECUTE=1</code> 会禁止远程重启。</>
}

function Threshold({ name }: { name: keyof typeof limits }) {
  const { min, max, label, unit } = limits[name]
  const range = min + '–' + max
  return <Form.Item name={name} label={label} rules={[
    { required: true, type: 'integer', min, max, message: '请输入 ' + range + ' 的整数' },
  ]}>
    <InputNumber aria-label={label} inputMode="numeric" placeholder={range} addonAfter={unit} style={{ width: '100%' }} />
  </Form.Item>
}

export function ServicePolicy({ target, current, close, stale, reload }: DialogProps & { reload: () => void }) {
  const { message } = App.useApp()
  const [form] = Form.useForm<HealingPolicy>()
  const [version, setVersion] = useState(target.policy.revision)
  const [conflict, setConflict] = useState(false)
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')
  const enabled = Form.useWatch('enabled', form) ?? target.policy.enabled
  const restart = Form.useWatch('auto_restart', form) ?? target.policy.auto_restart
  const changed = current && current.policy.revision !== version
  const missing = !current || current.group_id !== target.group_id
  const disabled = !!changed || conflict || stale || missing
  const save = async (values: HealingPolicy) => {
    if (saving || disabled) return
    const body = { ...values, revision: version }
    if (!checkPolicy(body)) return setError('请检查各项阈值。')
    setSaving(true)
    setError('')
    const controller = new AbortController()
    const timer = setTimeout(() => controller.abort(), 15000)
    try {
      const { policy } = await api<{ policy: HealingPolicy }>('PUT', '/admin/services/' + target.id + '/policy', body, controller.signal)
      if (!checkPolicy(policy) || policy.revision !== version + 1) throw new Error('未能确认保存结果，请刷新后核对。')
      message.success(titleOf(target) + (policy.enabled ? ' 的自愈策略已保存' : ' 已暂停故障自愈'))
      close()
      reload()
    } catch (e) {
      if (e instanceof ApiError && e.status === 409) setConflict(true)
      else setError(controller.signal.aborted ? '保存超时，请刷新后核对策略。' : errMsg(e))
      reload()
    } finally {
      clearTimeout(timer)
      setSaving(false)
    }
  }
  return <Modal open title={'自愈策略 · ' + titleOf(target)} width={560} className="op-editor service-dialog"
    maskClosable={false} onCancel={() => !saving && close()} closable={!saving}
    footer={<>
      {missing || stale ? <Alert showIcon type="error" message="节点不可见或数据已失效，请关闭窗口并刷新。" />
        : (changed || conflict) && <Alert showIcon type="warning" message="策略版本已更新，载入最新版会丢弃当前编辑。"
          action={<Button size="small" disabled={saving} onClick={() => {
            if (!changed) return reload()
            setConflict(false)
            setVersion(current.policy.revision)
            form.setFieldsValue(current.policy)
            setError('')
          }}>{changed ? '载入最新策略' : '刷新'}</Button>} />}
      {error && <Alert showIcon type="error" message={error} />}
      <div className="op-editor-actions">
        <Button disabled={saving} onClick={close}>取消</Button>
        <Button type="primary" disabled={disabled} loading={saving} onClick={form.submit}>保存策略</Button>
      </div>
    </>}>
    <Form form={form} initialValues={target.policy} layout="vertical" disabled={saving} requiredMark={false}
      onFinish={save} onValuesChange={() => setError('')} scrollToFirstError>
      <div className="op-toggle"><b>启用故障自愈</b>
        <Form.Item name="enabled" valuePropName="checked" noStyle><Switch aria-label="启用故障自愈" /></Form.Item>
      </div>
      <Typography.Text type="secondary">本地监听持续失败时，先重新同步规则，再复查监听。关闭后保留参数，可继续手动管理节点。</Typography.Text>
      <div className="op-toggle"><b>复查仍失败时自动重启进程</b>
        <Form.Item name="auto_restart" valuePropName="checked" noStyle><Switch aria-label="自动重启" /></Form.Item>
      </div>
      <Typography.Text type="secondary">自动重启需要节点授权。有活动会话时会暂缓操作，不会强制断开。</Typography.Text>
      <div className="op-inputs service-inputs">
        {(Object.keys(limits) as (keyof typeof limits)[]).map((name) => <Threshold key={name} name={name} />)}
      </div>
      <Form.Item noStyle shouldUpdate>
        {() => {
          const p = { ...form.getFieldsValue(true), revision: version }
          if (!checkPolicy(p)) return null
          return <div className="service-plan">
            <strong>{!enabled ? '保存后暂停自愈' : restart ? '重新同步 → 复查 → 按条件重启' : '仅重新同步并复查'}</strong>
            <div>故障持续 {p.hold_sec} 秒后同步，{p.verify_sec} 秒后复查。冷却 {p.cooldown_sec} 秒{restart ? '，自动重启上限为每小时 ' + p.max_per_hour + ' 次。' : '。'}</div>
          </div>
        }}
      </Form.Item>
      <div className="op-help">
        近 1 小时内的全部重启请求都计入上限，包括手动操作、取消、超时和失败。达到上限后暂停自动重启。手动重启仍需间隔至少 30 秒。
      </div>
      {enabled && restart && !current?.restart_enabled &&
        <Alert showIcon type="warning" message="可先保存策略，节点授权后才能自动重启。" description={<RestartHelp />} />}
      {enabled && (!current?.online || !current.connected) &&
        <Alert showIcon type="info" message="节点离线或控制连接已断开，恢复有效上报后再进行判断。" />}
    </Form>
  </Modal>
}
