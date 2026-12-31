import type { GroupType } from '../../api'

export const serviceStates = {
  healthy: { label: '运行正常', color: 'success' },
  fault: { label: '监听故障', color: 'error' },
  observing: { label: '故障观察中', color: 'warning' },
  verifying: { label: '故障复查中', color: 'processing' },
  blocked: { label: '重启受限', color: 'warning' },
  cooldown: { label: '自愈冷却中', color: 'gold' },
  limited: { label: '重启已达上限', color: 'warning' },
  busy: { label: '任务进行中', color: 'processing' },
  stale: { label: '同步已过期', color: 'warning' },
  unsupported: { label: '未上报能力', color: 'default' },
  disconnected: { label: '控制连接断开', color: 'warning' },
  offline: { label: '节点离线', color: 'default' },
}
export const jobStates = {
  pending: { label: '等待响应', color: 'processing' },
  accepted: { label: '已接收', color: 'processing' },
  succeeded: { label: '已完成', color: 'success' },
  failed: { label: '失败', color: 'error' },
  timeout: { label: '超时', color: 'warning' },
}
export const jobActions = { refresh: '重新同步', restart: '重启进程', policy: '修改策略' }
export const jobSources = { manual: '管理员', auto: '自动自愈' }

export const limits = {
  hold_sec: { label: '故障持续时间', unit: '秒', min: 10, max: 1800 },
  verify_sec: { label: '同步后复查时间', unit: '秒', min: 5, max: 600 },
  cooldown_sec: { label: '自愈冷却时间', unit: '秒', min: 60, max: 86400 },
  max_per_hour: { label: '每小时重启上限', unit: '次', min: 1, max: 6 },
}
export type HealingPolicy = Record<keyof typeof limits, number> & {
  revision: number; enabled: boolean; auto_restart: boolean
}
export interface ServiceNode {
  hot_block?: string; hot_upgrade?: boolean; draining?: number; terminal_enabled?: boolean; uninstall_enabled?: boolean; upgrade_enabled?: boolean
  id: number; name: string; group_id: number; group_name: string; type: GroupType; version: string
  online: boolean; connected: boolean; last_seen: number; reported_at: number; boot: string
  uptime_sec: number; sync_age_sec: number; generation: number; faults: number; active: number
  restart_enabled: boolean; can_refresh: boolean; can_restart: boolean; state: keyof typeof serviceStates
  fault_since: number; cooldown_until: number; restarts_hour: number; policy: HealingPolicy
}
export interface ServiceJob {
  id: number; node_id: number; node_name: string; group_id: number; action: keyof typeof jobActions
  source: keyof typeof jobSources; operator: string; force: boolean; state: keyof typeof jobStates
  reason: string; message: string; created_at: number; updated_at: number; deadline: number
}
export interface ServiceData { now: number; nodes: ServiceNode[]; jobs: ServiceJob[] }
export type Command = Exclude<ServiceJob['action'], 'policy'>
export type JobFilter = Partial<Pick<ServiceJob, 'source' | 'action' | 'state'>>

const count = (n: number) => Number.isSafeInteger(n) && n >= 0
const id = (n: number) => count(n) && n > 0
const has = (o: object, k: string) => typeof k === 'string' && Object.prototype.hasOwnProperty.call(o, k)
const bootID = /^[a-f0-9]{32}$/

export function checkPolicy(p: HealingPolicy) {
  return !!p && count(p.revision) && typeof p.enabled === 'boolean' && typeof p.auto_restart === 'boolean'
    && (Object.keys(limits) as (keyof typeof limits)[]).every((key) =>
      count(p[key]) && p[key] >= limits[key].min && p[key] <= limits[key].max)
}

function checkNode(n: ServiceNode) {
  return n && id(n.id) && id(n.group_id) && ['monitor', 'in', 'out', 'chain'].includes(n.type)
    && [n.name, n.group_name, n.version, n.boot].every((s) => typeof s === 'string')
    && (n.hot_block === undefined || (typeof n.hot_block === 'string' && n.hot_block.length <= 240))
    && [n.hot_upgrade, n.upgrade_enabled, n.terminal_enabled, n.uninstall_enabled].every((v) => v === undefined || typeof v === 'boolean')
    && (n.draining === undefined || (count(n.draining) && n.draining <= n.active))
    && (!n.boot || bootID.test(n.boot)) && has(serviceStates, n.state) && checkPolicy(n.policy)
    && [n.online, n.connected, n.can_refresh, n.can_restart, n.restart_enabled].every((v) => typeof v === 'boolean')
    && [n.last_seen, n.reported_at, n.uptime_sec, n.sync_age_sec, n.generation, n.faults, n.active,
      n.fault_since, n.cooldown_until, n.restarts_hour].every(count)
}
function checkJob(j: ServiceJob) {
  return j && id(j.id) && id(j.node_id) && id(j.group_id)
    && [j.node_name, j.operator, j.reason, j.message].every((s) => typeof s === 'string')
    && has(jobActions, j.action) && has(jobSources, j.source) && has(jobStates, j.state)
    && typeof j.force === 'boolean' && [j.created_at, j.updated_at, j.deadline].every(count)
}

export function readServices(data: ServiceData) {
  if (!data || !id(data.now) || !Array.isArray(data.nodes) || !data.nodes.every(checkNode)
    || !Array.isArray(data.jobs) || !data.jobs.every(checkJob)
    || new Set(data.nodes.map((n) => n.id)).size !== data.nodes.length
    || new Set(data.jobs.map((j) => j.id)).size !== data.jobs.length) {
    throw new Error('无法识别节点管理数据，请检查面板版本。')
  }
  return data
}

export const waiting = (j: ServiceJob) => j.state === 'pending' || j.state === 'accepted'
export const titleOf = (n: ServiceNode) => (n.name || '节点') + ' #' + n.id
export const hasReport = (n: ServiceNode) => n.online && n.connected && !!n.reported_at && bootID.test(n.boot)

export function unavailable(n: ServiceNode, action: Command) {
  if (!n.online) return '节点离线'
  if (!n.connected) return '控制连接已断开'
  if (!hasReport(n) || n.state === 'unsupported') return '等待能力上报，请确认已升级节点端'
  if (n.state === 'stale') return '同步已过期，请等待节点上报'
  if (n.state === 'busy') return '已有任务运行中'
  if (action === 'refresh') return n.can_refresh ? '' : '当前无法同步，请刷新状态'
  if (!n.restart_enabled) return '节点未授权重启，请检查节点启动配置'
  return n.can_restart ? '' : '请检查距上次重启是否已满 30 秒，或同组是否正在重启'
}

// 弹窗打开时的进程和当前目标必须匹配。活动会话增加后需要重新确认，减少到零则撤销强制标记。
export function commandFor(target: ServiceNode, current: ServiceNode | undefined, action: Command, confirmedActive = 0) {
  if (action !== 'restart' && action !== 'refresh') throw new Error('不支持此操作。')
  if (!current || current.id !== target.id || current.group_id !== target.group_id || current.boot !== target.boot) {
    throw new Error('节点或进程已变更，请关闭窗口后重新确认。')
  }
  const problem = unavailable(current, action)
  if (problem) throw new Error(problem)
  const force = action === 'restart' && current.active > 0
  if (force && confirmedActive !== current.active) throw new Error('请确认中断当前活动会话。')
  return { action, boot: current.boot, force }
}

export function readSubmitted(job: ServiceJob, node: ServiceNode, action: Command, force: boolean) {
  if (!checkJob(job) || job.node_id !== node.id || job.group_id !== node.group_id || job.action !== action
    || job.source !== 'manual' || job.force !== force) {
    throw new Error('任务回执与请求不匹配，请先查看任务记录。')
  }
  return job
}

export function serviceView(data: ServiceData, params: URLSearchParams) {
  const node = params.get('node_id'), group = params.get('group_id'), state = params.get('state')
  const inGroup = (id: number) => group === null || String(id) === group
  const match = (id: number, gid: number) => inGroup(gid) && (node === null || node === String(id))
  // 无效或已删除的节点链接不可自动选中另一个节点。状态变化也不能让任务从日志中消失。
  const nodes = data.nodes.filter((n) => match(n.id, n.group_id) && (state === null || state === n.state))
  const jobs = data.jobs.filter((j) => match(j.node_id, j.group_id))
  const groups = new Map(data.nodes.map((n) => [n.group_id, n.group_name]))
  return {
    nodes, jobs,
    groups: [...groups.entries()].map(([id, name]) => ({ value: String(id), label: name + ' #' + id })),
    choices: data.nodes.filter((n) => inGroup(n.group_id)).map((n) => ({ value: String(n.id), label: titleOf(n) })),
    connected: nodes.filter(hasReport).length,
    faults: nodes.filter((n) => hasReport(n) && n.faults > 0).length,
    enabled: nodes.filter((n) => n.policy.enabled).length,
    pending: jobs.filter(waiting).length,
  }
}

export function jobView(jobs: ServiceJob[], f: JobFilter) {
  return jobs.filter((j) => (!f.source || j.source === f.source)
    && (!f.action || j.action === f.action) && (!f.state || j.state === f.state))
}

export function duration(seconds: number) {
  if (seconds < 60) return seconds + ' 秒'
  const minutes = Math.floor(seconds / 60)
  if (minutes < 60) return minutes + ' 分 ' + seconds % 60 + ' 秒'
  const hours = Math.floor(minutes / 60)
  if (hours < 24) return hours + ' 小时 ' + minutes % 60 + ' 分'
  return Math.floor(hours / 24) + ' 天 ' + hours % 24 + ' 小时'
}
