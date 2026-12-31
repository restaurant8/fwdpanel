import type { ServiceNode } from './serviceMetrics'

export const operations = {
  upgrade: '滚动升级', restart: '滚动重启', refresh: '重新同步', enable: '启用自愈', disable: '暂停自愈',
}
export const planStates = {
  running: { label: '进行中', color: 'processing' }, paused: { label: '已暂停', color: 'gold' },
  cancelling: { label: '正在取消', color: 'warning' }, cancelled: { label: '已取消', color: 'default' },
  failed: { label: '失败', color: 'error' }, succeeded: { label: '成功', color: 'success' },
}
export const itemStates = {
  queued: { label: '排队中', color: 'default' }, waiting: { label: '等待就绪', color: 'gold' },
  sent: { label: '已下发', color: 'processing' }, verifying: { label: '健康验证中', color: 'cyan' },
  succeeded: planStates.succeeded, failed: planStates.failed, cancelled: planStates.cancelled,
  rolled_back: { label: '已回滚', color: 'orange' }, timeout: { label: '超时', color: 'error' },
}
export const controls = { pause: '暂停', resume: '继续', cancel: '取消任务' }
export const maxTargets = 100
export const bounds = {
  batch_size: { label: '每批上限', min: 1, max: 10, unit: '台' },
  interval_sec: { label: '批次间隔', min: 0, max: 600, unit: '秒' },
  wait_sec: { label: '每批等待上限', min: 10, max: 1800, unit: '秒' },
  verify_sec: { label: '持续健康验证', min: 5, max: 120, unit: '秒' },
}
export const defaults = { batch_size: 1, interval_sec: 10, verify_sec: 15, wait_sec: 120 }
export type Action = keyof typeof operations
export type Control = keyof typeof controls
export type Settings = typeof defaults
export interface RolloutNode extends ServiceNode {
  hot_upgrade?: boolean; draining?: number
  arch: string; can_upgrade: boolean; upgrade_enabled: boolean; upgrade_problem: string; plan_id: number
}
export interface Item {
  node_id: number; node_name: string; group_id: number; group_name: string; batch: number
  from_version: string; arch: string; state: keyof typeof itemStates; message: string
  started_at: number; finished_at: number
}
export interface Plan extends Settings {
  id: number; action: Exclude<Action, 'enable' | 'disable'>; state: keyof typeof planStates; operator: string
  target_version: string; created_at: number; updated_at: number; next_at: number; message: string; items: Item[]
}
export interface RolloutData { now: number; target_version: string; nodes: RolloutNode[]; plans: Plan[] }
export interface Selection { action: Action; targets: RolloutNode[]; version: string }
export interface Filters { group?: number; query?: string; view?: 'eligible' | 'blocked' | 'selected' }

const count = (n: number) => Number.isSafeInteger(n) && n >= 0
const id = (n: number) => count(n) && n > 0
const has = (o: object, k: string) => typeof k === 'string' && Object.prototype.hasOwnProperty.call(o, k)
const unique = (ids: number[]) => new Set(ids).size === ids.length
export const healing = (action: Action): action is 'enable' | 'disable' => action === 'enable' || action === 'disable'
export const draining = (action: Action) => action === 'restart' || action === 'upgrade'
export const handoff = (n: RolloutNode, action: Action) => action === 'upgrade' && n.hot_upgrade === true && !n.draining
export const waitsForIdle = (n: RolloutNode, action: Action) => draining(action) && n.active > 0 && !handoff(n, action)
export const pending = (p: Plan) => p.state === 'running' || p.state === 'paused' || p.state === 'cancelling'

export function validSettings(settings: Settings) {
  return (Object.keys(bounds) as (keyof Settings)[]).every((key) => {
    const v = settings[key]
    return count(v) && v >= bounds[key].min && v <= bounds[key].max
  })
}
function checkPlan(p: Plan) {
  return p && id(p.id) && ['upgrade', 'restart', 'refresh'].includes(p.action) && has(planStates, p.state)
    && [p.operator, p.target_version, p.message].every((s) => typeof s === 'string')
    && [p.created_at, p.updated_at, p.next_at].every(count) && validSettings(p)
    && Array.isArray(p.items) && p.items.length > 0 && p.items.length <= maxTargets
    && p.items.every((i) => i && id(i.node_id) && id(i.group_id) && id(i.batch) && has(itemStates, i.state)
      && [i.node_name, i.group_name, i.from_version, i.arch, i.message].every((s) => typeof s === 'string')
      && count(i.started_at) && count(i.finished_at))
    && unique(p.items.map((i) => i.node_id))
}

// 节点基本字段沿用 readServices 校验，此处检查新增的升级能力和计划记录。
export function readRollouts(data: RolloutData) {
  if (!data || !id(data.now) || typeof data.target_version !== 'string' || !Array.isArray(data.nodes)
    || !data.nodes.every((n) => n && id(n.id) && count(n.plan_id) && typeof n.arch === 'string'
      && (n.hot_upgrade === undefined || typeof n.hot_upgrade === 'boolean')
      && (n.draining === undefined || (count(n.draining) && n.draining <= n.active))
      && typeof n.can_upgrade === 'boolean' && typeof n.upgrade_enabled === 'boolean' && typeof n.upgrade_problem === 'string')
    || !unique(data.nodes.map((n) => n.id)) || !Array.isArray(data.plans) || !data.plans.every(checkPlan)
    || !unique(data.plans.map((p) => p.id))) {
    throw new Error('无法识别批量管理数据，请检查面板版本。')
  }
  return data
}

export function problem(n: RolloutNode, action: Action) {
  if (healing(action)) return n.policy.enabled === (action === 'enable') ? (n.policy.enabled ? '已启用自愈' : '已暂停自愈') : ''
  if (n.plan_id) return '已加入任务 #' + n.plan_id
  if (action === 'upgrade' && n.upgrade_problem) return n.upgrade_problem
  if (!n.online) return '节点离线'
  if (!n.connected) return '控制连接已断开'
  if (!n.boot || !n.reported_at || n.state === 'unsupported') return '等待节点上报能力'
  if (n.state === 'stale') return '节点上报已过期'
  if (n.state === 'busy') return '已有任务运行中'
  if (action === 'upgrade') return n.can_upgrade && n.upgrade_enabled && !n.faults ? '' : '无法升级，请检查版本和授权'
  if (action === 'refresh') return n.can_refresh ? '' : '当前无法同步'
  if (!n.restart_enabled) return '节点未授权重启'
  return n.can_restart ? '' : '请检查距上次重启是否已满 30 秒，或同组是否正在重启'
}

export function initialSelection(data: RolloutData, params: URLSearchParams): Selection {
  const action = params.get('action') as Action
  const node = data.nodes.find((n) => String(n.id) === params.get('node_id'))
  return {
    action: has(operations, action) ? action : 'upgrade',
    targets: node ? [node] : [], version: data.target_version,
  }
}

export function candidates(data: RolloutData, selection: Selection, filters: Filters) {
  const ids = new Set(selection.targets.map((n) => n.id))
  const q = filters.query?.trim().toLowerCase()
  return data.nodes.filter((n) => {
    if (filters.group && filters.group !== n.group_id) return false
    if (q && ![n.name, n.group_name, n.version, n.arch, '#' + n.id].some((s) => s.toLowerCase().includes(q))) return false
    if (filters.view === 'selected') return ids.has(n.id)
    if (filters.view === 'eligible') return !problem(n, selection.action)
    if (filters.view === 'blocked') return !!problem(n, selection.action)
    return true
  })
}

// 多次跨页全选只追加新目标，保留原选择时的进程和策略版本。不能用自动刷新悄悄替换快照。
export function additions(selection: Selection, rows: RolloutNode[]) {
  const ids = new Set(selection.targets.map((n) => n.id))
  return rows.filter((n) => !ids.has(n.id) && !problem(n, selection.action))
}

export function inspect(data: RolloutData, selection: Selection) {
  const current = new Map(data.nodes.map((n) => [n.id, n]))
  const { action, targets, version } = selection
  return targets.map((original) => {
    const n = current.get(original.id)
    let issue = ''
    if (!n || n.group_id !== original.group_id) issue = '节点已移除或设备组已变更'
    else if (healing(action)) {
      if (n.policy.revision !== original.policy.revision) issue = '自愈策略已变更'
    } else if (n.boot !== original.boot) issue = '节点进程已变更'
    else if (action === 'upgrade' && (data.target_version !== version || !version)) issue = '升级目标已变更或不可用'
    else if (action === 'upgrade' && (original.version !== n.version || original.arch !== n.arch)) issue = '节点版本或架构已变更'
    return { node: n ?? original, issue: issue || problem(n ?? original, action) }
  })
}

// 首台升级单独成批。每个后续节点加入最早能容纳它的批次，尽量填满空位。
export function batches(nodes: RolloutNode[], action: Action, size: number) {
  const result: RolloutNode[][] = []
  nodes.forEach((node) => {
    const open = result.find((batch, i) => !(action === 'upgrade' && i === 0)
      && batch.length < size && (!draining(action) || batch.every((n) => n.group_id !== node.group_id)))
    if (open) open.push(node)
    else result.push([node])
  })
  return result
}

export function submission(data: RolloutData, selection: Selection, settings: Settings) {
  const { action, targets, version } = selection
  if (!has(operations, action) || !targets.length || targets.length > maxTargets || !unique(targets.map((n) => n.id))) {
    throw new Error('请选择 1 至 100 台不同的节点。')
  }
  const invalid = inspect(data, selection).find((entry) => entry.issue)
  if (invalid) throw new Error('节点 #' + invalid.node.id + ' · ' + invalid.issue + '，请重新选择。')
  if (healing(action)) return {
    enabled: action === 'enable',
    targets: targets.map((n) => ({ node_id: n.id, revision: n.policy.revision })),
  }
  if (!validSettings(settings)) throw new Error('请检查批次参数。')
  const { batch_size, interval_sec, wait_sec, verify_sec } = settings
  return {
    action, targets: targets.map((n) => ({ node_id: n.id, boot: n.boot })), batch_size, interval_sec,
    wait_sec, verify_sec, target_version: action === 'upgrade' ? version : '',
  }
}

export function receipt(plan: Plan, selection: Selection) {
  const groups = new Map(selection.targets.map((n) => [n.id, n.group_id]))
  if (!checkPlan(plan) || plan.action !== selection.action || plan.items.length !== groups.size
    || plan.items.some((i) => groups.get(i.node_id) !== i.group_id)
    || (plan.action === 'upgrade' && (plan.target_version !== selection.version
      || plan.items.find((i) => i.batch === 1)?.node_id !== selection.targets[0].id))) {
    throw new Error('任务回执与预览不符，请刷新并核对任务记录。')
  }
  return plan
}

export function progress(p: Plan) {
  const total = p.items.length
  const done = p.items.filter((i) => ['succeeded', 'failed', 'rolled_back', 'timeout', 'cancelled'].includes(i.state)).length
  const success = p.items.filter((i) => i.state === 'succeeded').length
  const rolledBack = p.items.filter((i) => i.state === 'rolled_back').length
  const cancelled = p.items.filter((i) => i.state === 'cancelled').length
  return { total, done, success, rolledBack, cancelled, failed: done - success - rolledBack - cancelled }
}
