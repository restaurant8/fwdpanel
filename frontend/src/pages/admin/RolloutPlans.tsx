import { useState } from 'react'
import { Alert, App, Button, Card, Empty, Modal, Progress, Select, Tag } from 'antd'
import { PauseCircleOutlined, PlayCircleOutlined, StopOutlined } from '@ant-design/icons'
import { api } from '../../api'
import { timeLabel } from './historyMetrics'
import OperationTable from './OperationTable'
import { Control, controls, itemStates, operations, pending, Plan, planStates, progress } from './rolloutMetrics'
import { useRolloutWrite } from './RolloutPreview'

const stamp = (at: number) => at ? timeLabel(at, true, true) : '—'
const summary = (p: Plan) => '#' + p.id + ' · ' + operations[p.action] + ' · ' + p.items.length + ' 台 · ' + planStates[p.state].label
const actionText = {
  pause: '暂停后停止下发新命令，已下发的命令仍会执行。可以稍后继续。',
  resume: '面板将继续处理尚未下发的节点。已有失败时不能继续。',
  cancel: '取消所有未下发的命令，已下发的命令会继续执行。此前成功的节点保持现状。取消后无法继续。',
}

interface PlanProps { plan: Plan; stale: boolean; reload: () => void }

function ControlDialog({ plan, stale, reload, action, close }: PlanProps & { action: Control; close: () => void }) {
  const { message } = App.useApp()
  const { saving, error, write } = useRolloutWrite(reload)
  const changed = action === 'cancel' ? !['running', 'paused'].includes(plan.state)
    : plan.state !== (action === 'pause' ? 'running' : 'paused')
  const issue = stale ? '刷新失败，请先关闭窗口并刷新。' : changed ? '任务状态已变更，请重新确认。' : error
  const submit = () => {
    if (issue) return
    void write(async (signal) => {
      const result = await api<{ plan: Plan }>('POST', '/admin/rollouts/' + plan.id + '/control', { action }, signal)
      if (result?.plan?.id !== plan.id || result.plan.action !== plan.action) throw new Error('请刷新并核对任务状态。')
      message.success('任务 #' + plan.id + ' 已受理' + controls[action] + '请求')
      close()
    })
  }
  return <Modal open title={controls[action] + ' #' + plan.id + '？'} maskClosable={false}
    onCancel={() => !saving && close()} closable={!saving} cancelButtonProps={{ disabled: saving }} cancelText="返回"
    okText={'确认' + controls[action]} okButtonProps={{ disabled: !!issue, danger: action === 'cancel' }}
    confirmLoading={saving} onOk={submit}>
    <strong>{summary(plan)}</strong>
    <p>{actionText[action]}</p>
    {issue && <Alert showIcon type="error" message={issue} />}
  </Modal>
}

function PlanDetails({ plan, stale, reload }: PlanProps) {
  const [control, setControl] = useState<Control>()
  const [batch, setBatch] = useState<number>()
  const [state, setState] = useState<string>()
  const canPause = plan.state === 'running', canResume = plan.state === 'paused'
  const status = planStates[plan.state]
  const { success, rolledBack, failed, cancelled, total, done } = progress(plan)
  const batches = [...new Set(plan.items.map((i) => i.batch))].sort((a, b) => a - b)
  const next = plan.items.filter((i) => ['waiting', 'queued', 'sent', 'verifying'].includes(i.state))
    .sort((a, b) => a.batch - b.batch)[0]
  const filtered = plan.items.filter((i) => (!batch || batch === i.batch) && (!state || state === i.state))
    .sort((a, b) => a.batch - b.batch)
  return <>
    <div className="op-head rollout-progress">
      <div className="rh-heading">
        <div className="rh-inline">
          <h3>#{plan.id} · {operations[plan.action]} {plan.target_version}</h3>
          <Tag color={status.color}>{status.label}</Tag>
        </div>
        {(canPause || canResume) && <div className="rh-controls">
          {canPause && <Button disabled={stale} icon={<PauseCircleOutlined />} onClick={() => setControl('pause')}>暂停</Button>}
          {canResume && <Button disabled={stale} icon={<PlayCircleOutlined />} onClick={() => setControl('resume')}>继续</Button>}
          <Button disabled={stale} danger icon={<StopOutlined />} onClick={() => setControl('cancel')}>取消任务</Button>
        </div>}
      </div>
      <div className="rh-caption">{plan.operator} · {stamp(plan.created_at)} 创建 · {stamp(plan.updated_at)} 更新
        <br />共 {batches.length} 批 · 每批最多 {plan.batch_size} 台 · 间隔 {plan.interval_sec} 秒 · 等待上限 {plan.wait_sec} 秒
        {plan.action === 'upgrade' && ' · 持续健康验证 ' + plan.verify_sec + ' 秒'}
      </div>
      <div className="rollout-counts">
        {pending(plan) && next && <b>第 {next.batch} / {batches.length} 批</b>}
        <b>已结束 {done} / {total} 台</b>
        <span>成功 {success}</span>
        <span className={failed ? 'rh-warning' : ''}>失败或超时 {failed}</span>
        {plan.action === 'upgrade' && <span className={rolledBack ? 'rh-warning' : ''}>已回滚 {rolledBack}</span>}
        <span>已取消 {cancelled}</span>
      </div>
      <Progress size="small" percent={done * 100 / total} showInfo={false}
        status={failed || rolledBack ? 'exception' : success === total ? 'success' : 'normal'}
        success={{ percent: success * 100 / total }} />
      <div className={plan.state === 'failed' ? 'rh-warning' : ''}>{plan.message}
        {plan.next_at > 0 && canPause && <span> · 下批最早 {stamp(plan.next_at)}</span>}
      </div>
      {rolledBack > 0 && <div className="rh-warning">已回滚的节点恢复原版本，此前升级成功的节点保留新版本。</div>}
      <div className="rh-heading rollout-items">
        <h3>批次明细</h3>
        <div className="rh-controls">
          <Select aria-label="批次" allowClear placeholder="全部批次" value={batch} onChange={setBatch}
            options={batches.map((b) => ({ value: b, label: '第 ' + b + ' 批' }))} />
          <Select aria-label="执行结果" allowClear placeholder="全部结果" value={state} onChange={setState}
            options={Object.entries(itemStates).map(([value, info]) => ({ value, label: info.label }))} />
        </div>
      </div>
    </div>
    <OperationTable key={String(batch) + '/' + state} name="批次明细" rows={filtered} rowKey={(i) => i.node_id}
      empty="当前筛选下没有节点" columns={[
        { title: '批次 / 节点', width: '23%', render: (i) => <>
          <strong>第 {i.batch} 批 · {i.node_name || '节点'} #{i.node_id}</strong><small>{i.group_name} #{i.group_id}</small>
        </> },
        { title: '原版本 / 架构', width: '16%', render: (i) => <>{i.from_version || '—'}<small>{i.arch || '—'}</small></> },
        { title: '执行状态', width: '14%', render: (i) => <Tag color={itemStates[i.state].color}>{itemStates[i.state].label}</Tag> },
        { title: '开始 / 结束', width: '18%', render: (i) => <>{stamp(i.started_at)}<small>{stamp(i.finished_at)}</small></> },
        { title: '执行结果', render: (i) => i.message || '—' },
      ]} />
    {control && <ControlDialog plan={plan} stale={stale} reload={reload} action={control} close={() => setControl(undefined)} />}
  </>
}

interface Props {
  plans: Plan[]; active?: number; select: (id?: number) => void; stale: boolean; reload: () => void
}

export default function RolloutPlans({ plans, active, select, stale, reload }: Props) {
  const plan = active ? plans.find((p) => p.id === active) : plans[0]
  return <Card className="op-card rollout-plans">
    <div className="op-head rh-heading">
      <div>
        <h3>任务记录</h3>
        <div className="rh-caption">显示全部进行中任务和最近 20 个已结束任务。自愈开关变更见节点管理。</div>
      </div>
      {plans.length > 0 && <Select aria-label="查看任务" showSearch optionFilterProp="label" value={plan?.id}
        placeholder="选择任务" onChange={select} options={plans.map((p) => ({ value: p.id, label: summary(p) }))} />}
    </div>
    {plan ? <PlanDetails key={plan.id} plan={plan} stale={stale} reload={reload} />
      : active ? <div className="rh-note">未查到任务 #{active}，请刷新或<Button type="link" onClick={() => select()}>查看最近任务</Button></div>
      : <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="暂无批量任务" />}
  </Card>
}
