import { useState } from 'react'
import { Alert, App, Button, Form, InputNumber, Modal, Select, Switch, Tag, theme } from 'antd'
import { SettingOutlined } from '@ant-design/icons'
import { api, ApiError } from '../../api'
import { errMsg } from '../../util'
import { defaultPolicy, FieldKey, fields, OperationsData, Policy, policyProblem } from './operationsMetrics'

type Context = Pick<OperationsData, 'policy' | 'groups'> & { reload: () => void }

// 只画阈值和时间配置的示意图。实际回切进度始终取面板数据。
function RecoveryPlan({ policy: p }: { policy: Policy }) {
  const { token } = theme.useToken()
  const bottom = 7 + (100 - p.floor_pct) * 0.52
  const text = '异常持续 ' + p.hold_sec + ' 秒，保留 ' + p.floor_pct + '% 权重。连续健康 ' + p.healthy_sec + ' 秒后，用 ' + p.ramp_sec + ' 秒恢复。'
  return <div className="op-plan" style={{ color: token.colorTextSecondary }}>
    <svg viewBox="0 0 180 68" role="img" aria-label={'回切示意图。' + text}>
      <path d="M5 7H175M5 59H175" fill="none" stroke={token.colorBorder} strokeDasharray="3 3" />
      <path d={'M5 7H45V' + bottom + 'H92'} stroke={token.colorWarning} />
      <path d={'M92 ' + bottom + 'L157 7H175'} stroke={token.colorPrimary} />
      <circle cx="45" cy={bottom} r="3.5" fill={token.colorWarning} />
      <circle cx="157" cy="7" r="3.5" fill={token.colorPrimary} />
    </svg>
    <div>
      <strong style={{ color: token.colorText }}>降权与回切</strong>
      <div>异常持续 {p.hold_sec} 秒，保留 {p.floor_pct}% 权重</div>
      <div>健康 {p.healthy_sec} 秒后，{p.ramp_sec} 秒内恢复至 100%</div>
    </div>
  </div>
}

function Threshold({ name }: { name: FieldKey }) {
  const { label, unit, min, max } = fields[name]
  const hint = min + '–' + max
  return <Form.Item name={name} label={label} rules={[{
    required: true, type: 'integer', min, max, message: '请输入 ' + hint + ' 的整数',
  }]}>
    <InputNumber aria-label={label} inputMode="numeric" placeholder={hint} addonAfter={unit} style={{ width: '100%' }} />
  </Form.Item>
}

function Editor({ policy, groups, reload, close }: Context & { close: () => void }) {
  const { message } = App.useApp()
  const [form] = Form.useForm<Policy>()
  const [version, setVersion] = useState(policy.revision)
  const [saving, setSaving] = useState(false)
  const [conflict, setConflict] = useState(false)
  const [error, setError] = useState('')
  const changed = version !== policy.revision
  const quality = Form.useWatch('quality_enabled', form) ?? policy.quality_enabled
  const congestion = Form.useWatch('congestion_enabled', form) ?? policy.congestion_enabled
  const save = async (values: Policy) => {
    if (saving || changed || conflict) return
    const body = { ...values, revision: version }
    const problem = policyProblem(body)
    if (problem) return setError(problem)
    setSaving(true)
    setError('')
    const controller = new AbortController()
    const timeout = setTimeout(() => controller.abort(), 15000)
    try {
      const result = await api<{ policy: Policy }>('PUT', '/admin/operations/policy', body, controller.signal)
      if (policyProblem(result?.policy) || result.policy.revision !== version + 1) throw new Error('未确认策略版本，请刷新。')
      message.success(result.policy.enabled ? '智能运维策略已启用' : '已保存，智能运维策略处于关闭状态')
      close()
      reload()
    } catch (e) {
      if (e instanceof ApiError && e.status === 409) {
        setConflict(true)
        reload()
      } else setError(controller.signal.aborted ? '保存超时，请刷新确认当前策略。' : errMsg(e))
    } finally {
      clearTimeout(timeout)
      setSaving(false)
    }
  }
  const reset = (values: Policy) => {
    setVersion(values.revision)
    setConflict(false)
    setError('')
    form.setFieldsValue(values)
  }
  return <Modal open title="配置智能运维策略" width={700} className="op-editor"
    onCancel={() => !saving && close()} maskClosable={false} closable={!saving}
    footer={<>
      {(changed || conflict) && <Alert showIcon type="warning" message="策略已被其他管理员修改。加载最新版本将丢弃当前编辑。"
        action={<Button size="small" disabled={saving} onClick={() => changed ? reset(policy) : reload()}>{changed ? '加载最新策略' : '刷新'}</Button>} />}
      {error && <Alert showIcon type="error" message={error} />}
      <div className="op-editor-actions">
        <Button type="link" disabled={saving || changed || conflict} onClick={() => reset(defaultPolicy(version))}>恢复默认值</Button>
        <Button disabled={saving} onClick={close}>取消</Button>
        <Button type="primary" disabled={changed || conflict} loading={saving} onClick={form.submit}>保存策略</Button>
      </div>
    </>}>
    <Form form={form} layout="vertical" initialValues={policy} requiredMark={false} disabled={saving}
      onFinish={save} onValuesChange={() => setError('')} scrollToFirstError>
      <div className="op-toggle"><b>启用智能运维</b>
        <Form.Item name="enabled" valuePropName="checked" noStyle><Switch aria-label="启用智能运维" /></Form.Item>
      </div>
      <Form.Item label="适用出口组" name="group_ids">
        <Select mode="multiple" maxCount={1000} allowClear optionFilterProp="label" placeholder="留空表示所有全局智能调度出口组"
          options={groups.map((g) => ({ value: g.id, label: g.name + ' #' + g.id }))} />
      </Form.Item>
      <div className="op-toggle"><b>线路异常降权</b>
        <Form.Item name="quality_enabled" valuePropName="checked" noStyle><Switch aria-label="线路异常降权" /></Form.Item>
      </div>
      <div className="op-inputs">
        <Threshold name="latency_ms" /><Threshold name="loss_pct" /><Threshold name="failure_pct" />
      </div>
      <div className="op-toggle"><b>持续拥塞分流</b>
        <Form.Item name="congestion_enabled" valuePropName="checked" noStyle><Switch aria-label="持续拥塞分流" /></Form.Item>
      </div>
      <div className="op-inputs">
        <Threshold name="congestion_pct" />
        <span>按出口的实测吞吐与容量计算占用率。容量未知时无法按此项判断。</span>
      </div>
      <div className="op-toggle"><b>降权与渐进回切</b></div>
      <div className="op-inputs op-timing">
        <Threshold name="hold_sec" /><Threshold name="floor_pct" /><Threshold name="healthy_sec" /><Threshold name="ramp_sec" />
      </div>
      <Form.Item noStyle shouldUpdate>
        {() => {
          const p = { ...form.getFieldsValue(true), revision: version }
          return !policyProblem(p) && <RecoveryPlan policy={p} />
        }}
      </Form.Item>
      <div className="op-help">
        线路故障立即降权。{quality && '任一质量指标达到阈值时开始观察。恢复时各项需低于对应阈值的 80%。'}
        {congestion && '恢复时占用率需低于拥塞阈值减 10 个百分点。'}
        {' '}仅影响支持该功能的全局智能调度上游的新连接和新会话。所有调整保存后生效。
      </div>
    </Form>
  </Modal>
}

export default function OperationPolicy(props: Context) {
  const { policy: p, groups } = props
  const [editing, setEditing] = useState(false)
  const names = new Map(groups.map((g) => [g.id, g.name]))
  const scope = p.group_ids.length ? p.group_ids.map((id) => (names.get(id) || '出口组') + ' #' + id).join('、') : '所有全局智能调度出口组'
  return <>
    <div className="rh-heading op-title">
      <div className="rh-inline">
        <h3>自动故障恢复</h3>
        <Tag color={p.enabled ? 'success' : 'default'}>{p.enabled ? '已启用' : '已关闭'}</Tag>
        <span className="rh-caption">{scope}</span>
      </div>
      <Button icon={<SettingOutlined />} type="primary" onClick={() => setEditing(true)}>配置策略</Button>
    </div>
    <div className="op-policy">
      <div>
        <strong>线路异常降权</strong>
        {p.quality_enabled ? <><div>延迟 ≥ {p.latency_ms} ms · 握手失败率 ≥ {p.failure_pct}%</div>
          <div>UDP 回包丢失率 ≥ {p.loss_pct}% · 故障立即降权</div></> : <div>仅故障时立即降权</div>}
      </div>
      <div>
        <strong>持续拥塞分流</strong>
        {p.congestion_enabled ? <><div>出口占用率 ≥ {p.congestion_pct}%</div>
          <div>低于 {p.congestion_pct - 10}% 后观察恢复</div></> : <div>未开启检测</div>}
      </div>
      <RecoveryPlan policy={p} />
    </div>
    {editing && <Editor {...props} close={() => setEditing(false)} />}
  </>
}
