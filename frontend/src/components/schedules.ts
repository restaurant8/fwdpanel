export const schedules = {
  least_load: { label: '加权最少连接', help: '优先分配给相对权重而言活跃连接较少的出口。' },
  latency: { label: '低延迟优先', help: '优先选择近期延迟低、抖动小且失败较少的线路。缺少测量时参考加权负载。' },
  bandwidth: { label: '带宽均衡', help: '优先选择剩余带宽多、活跃连接少的出口。' },
  smart: { label: '本地智能调度', help: '上游节点根据本地测得的延迟、抖动、线路健康、剩余带宽和连接负载选路。' },
  global: { label: '全局智能调度', help: '结合其他入口的负载、历史线路质量和带宽增长趋势，在出口拥塞前分流。全局数据缺失或过期时回退到本地智能调度。' },
}
export type Schedule = keyof typeof schedules
export const scheduleError = 'schedule 仅支持 ' + Object.keys(schedules).join('、') + ' 或空字符串。'

export function validSchedule(value: unknown): value is Schedule | '' | undefined {
  return value === undefined || value === '' || (typeof value === 'string' && Object.prototype.hasOwnProperty.call(schedules, value))
}

export function scheduleName(value?: string) {
  return validSchedule(value) ? schedules[value || 'least_load'].label : value
}

export function groupSchedule(raw: string) {
  try {
    const config = JSON.parse(raw || '{}')
    if (config && typeof config === 'object' && !Array.isArray(config) && validSchedule(config.schedule)) {
      return scheduleName(config.schedule)
    }
  } catch { /* 配置不完整时不能显示成默认策略 */ }
  return '配置异常'
}
