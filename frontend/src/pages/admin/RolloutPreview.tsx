import { useRef, useState } from 'react'
import { Alert, App, Button, Form, InputNumber, Modal, Typography } from 'antd'
import { api, ApiError } from '../../api'
import { errMsg } from '../../util'
import {
  batches, bounds, defaults, draining, handoff, waitsForIdle, healing, inspect, operations, Plan, receipt, RolloutData, Selection, Settings, submission,
} from './rolloutMetrics'
import { titleOf } from './serviceMetrics'

// 超时或回执异常时不自动重试，避免重复下发。管理员核对记录后可再次预览。
export function useRolloutWrite(reload: () => void) {
  const lock = useRef(false)
  const [saving, setSaving] = useState(false)
  const [error, setError] = useState('')
  const write = async (request: (signal: AbortSignal) => Promise<void>) => {
    if (lock.current || error) return
    lock.current = true
    setSaving(true)
    const controller = new AbortController()
    const timer = setTimeout(() => controller.abort(), 20000)
    try {
      await request(controller.signal)
    } catch (e) {
      setError(controller.signal.aborted ? '请求超时，结果未知。请先刷新并核对，避免重复提交。'
        : errMsg(e) + (e instanceof ApiError && e.status === 409 ? ' 请关闭窗口，重新核对最新状态。' : ''))
    } finally {
      clearTimeout(timer)
      lock.current = false
      setSaving(false)
      reload()
    }
  }
  return { write, saving, error }
}

function Parameter({ name }: { name: keyof Settings }) {
  const { label, min, max, unit } = bounds[name]
  const range = min + '–' + max
  return <Form.Item name={name} label={label} rules={[
    { type: 'integer', min, max, required: true, message: '请输入 ' + range + ' 的整数' },
  ]}>
    <InputNumber aria-label={label} inputMode="numeric" placeholder={range} addonAfter={unit} style={{ width: '100%' }} />
  </Form.Item>
}

interface Props {
  selection: Selection; data: RolloutData; stale: boolean; checking: boolean
  reload: () => void; close: () => void; complete: (planId?: number) => void
}

export default function RolloutPreview({ selection, data, stale, checking, reload, close, complete }: Props) {
  const { message } = App.useApp()
  const { saving, error, write } = useRolloutWrite(reload)
  const [form] = Form.useForm<Settings>()
  const { action, targets, version } = selection
  const size = Form.useWatch('batch_size', form) ?? defaults.batch_size
  const review = inspect(data, selection)
  const invalid = review.find((r) => r.issue)
  const issue = stale ? '节点列表刷新失败，请关闭窗口并刷新。'
    : invalid && titleOf(invalid.node) + ' · ' + invalid.issue + '，请返回重新选择。'
  const disabled = !!issue || checking || !!error
  const nodes = review.map((r) => r.node)
  const groups = healing(action) ? [nodes] : batches(nodes, action, size)
  const waiting = nodes.filter((n) => waitsForIdle(n, action)).length
  const hot = nodes.filter((n) => handoff(n, action)).length

  const submit = (settings: Partial<Settings>) => {
    if (disabled) return
    void write(async (signal) => {
      const body = submission(data, selection, { ...defaults, ...settings })
      if ('enabled' in body) {
        const result = await api<{ updated: number }>('PUT', '/admin/rollouts/healing', body, signal)
        if (result?.updated !== targets.length) throw new Error('保存数量与预览不符，请刷新并核对自愈策略。')
        message.success(result.updated + ' 台节点已' + operations[action])
        complete()
      } else {
        const result = await api<{ plan: Plan }>('POST', '/admin/rollouts', body, signal)
        const plan = receipt(result?.plan, selection)
        message.success('已创建任务 #' + plan.id + '，请查看执行进度。')
        complete(plan.id)
      }
    })
  }

  return <Modal open className="op-editor rollout-dialog" width={760} title={operations[action] + '预览 · ' + nodes.length + ' 台'}
    maskClosable={false} onCancel={() => !saving && close()} closable={!saving}
    footer={<>
      {error || issue ? <Alert showIcon type="error" message={error || issue} />
        : checking && <Alert showIcon type="info" message="正在重新核对节点与授权…" />}
      <div className="op-editor-actions">
        <Button onClick={close} disabled={saving}>返回选择</Button>
        <Button type="primary" danger={draining(action)} disabled={disabled} loading={saving} onClick={form.submit}>
          确认{operations[action]}
        </Button>
      </div>
    </>}>
    <Form form={form} initialValues={defaults} requiredMark={false} layout="vertical" disabled={saving}
      onFinish={submit} scrollToFirstError>
      {healing(action) ? <Alert showIcon type={action === 'enable' ? 'warning' : 'info'}
        message={action === 'enable' ? '沿用各节点原有的自愈策略' : '暂停所选节点的故障自愈'}
        description={action === 'enable'
          ? '其中 ' + nodes.filter((n) => n.policy.auto_restart).length + ' 台已配置自动重启。持续故障时会先同步，复查仍失败且满足授权和空闲条件后才会重启。'
          : '保留各节点的复查间隔、重启限制等设置。已下发的命令仍会执行。'} />
        : <>
          {draining(action) ? <Alert showIcon type="warning"
            message={action === 'upgrade' ? '目标版本 ' + version + ' · 首台单独验证' : '节点进程将分批重启'}
            description={<>
              同组分批，{waiting} 台需等待会话结束。
              {action === 'upgrade'
                ? <>预计 {hot} 台使用 TCP 接管，旧连接可继续转发。其余节点空闲后升级，期间可能短暂中断。以派发前的节点状态为准，验证失败自动回退。</>
                : '重启会短暂中断转发，请确认备用线路可用。'}
              失败或超时将停止后续批次，保留此前成功的结果。
            </>} />
            : <Alert showIcon type="info" message="按批重新同步规则" description="无需等待会话结束。失败或超时会停止后续批次。" />}
          <div className="op-inputs op-timing">
            <Parameter name="batch_size" />
            <Parameter name="interval_sec" />
            <Parameter name="wait_sec" />
            {action === 'upgrade' && <Parameter name="verify_sec" />}
          </div>
          <Typography.Text type="secondary">
            整批成功后开始计算间隔。等待上限适用于{draining(action) ? '会话结束和' : ''}临时离线节点恢复。
          </Typography.Text>
        </>}
      <div className="rollout-review">
        <strong>{healing(action) ? '策略变更明细' : '预计 ' + groups.length + ' 批'} · 共 {nodes.length} 台</strong>
        {groups.map((group, index) => <div className="rollout-batch" key={index}>
          {!healing(action) && <b>第 {index + 1} 批</b>}
          <div>{group.map((n) => <div key={n.id}>
            <span>{titleOf(n)} · {n.group_name} #{n.group_id}</span>
            <Typography.Text type="secondary">{healing(action)
              ? (n.policy.auto_restart ? '已配置自动重启' : '仅同步') + (n.online ? '' : ' · 离线')
              : (n.version || '版本未知') + (action === 'upgrade' ? ' · ' + n.arch + (handoff(n, action) ? ' · TCP 接管' : ' · 空闲升级') : '')
                + (draining(action) ? ' · ' + n.active + ' 个会话' : '')}</Typography.Text>
          </div>)}</div>
        </div>)}
      </div>
    </Form>
  </Modal>
}
