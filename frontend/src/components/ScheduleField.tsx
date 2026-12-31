import { Select, Typography } from 'antd'
import { Field } from './ui'
import { Schedule, scheduleError, schedules, validSchedule } from './schedules'

export default function ScheduleField({ value, onChange, fixed, disabled }: {
  value?: unknown
  onChange: (value: Schedule) => void
  fixed?: boolean
  disabled?: boolean
}) {
  const selected = validSchedule(value) ? value || 'least_load' : undefined
  return (
    <Field label="出口调度策略" tip="上游节点为新连接和新会话选择出口。既有连接不迁移，备用组仍按故障转移设置启用。">
      <Select<Schedule> aria-label="出口调度策略" style={{ width: '100%' }} disabled={disabled}
        value={disabled ? undefined : selected} placeholder={disabled ? '请先修正 JSON' : '请选择有效策略'}
        onChange={onChange} status={!selected ? 'error' : undefined}
        options={Object.entries(schedules).map(([value, item]) => ({
          value: value as Schedule, label: item.label + (value === 'least_load' ? '（默认）' : ''),
        }))} />
      <Typography.Paragraph type={!selected || disabled ? 'danger' : 'secondary'} style={{ fontSize: 12, margin: '6px 0 0' }}>
        {disabled ? '配置应为 JSON 对象。修正后即可选择调度策略。' : !selected ? scheduleError
          : fixed ? '固定地址只有一个目标，组内调度不会切换节点。'
          : <>{schedules[selected].help}仅影响新连接和新会话。
            {(selected === 'bandwidth' || selected === 'smart') &&
              '未标定容量的出口按组内最小标定值估算。全组未标定时，按权重分摊活跃连接与实测吞吐。'}
          </>}
      </Typography.Paragraph>
    </Field>
  )
}
