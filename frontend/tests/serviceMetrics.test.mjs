// Node 22.18+   node --test tests/serviceMetrics.test.mjs
import test from 'node:test'
import assert from 'node:assert/strict'
import {
  checkPolicy, commandFor, duration, jobView, limits, readServices, readSubmitted,
  serviceStates, serviceView, unavailable, waiting,
} from '../src/pages/admin/serviceMetrics.ts'

const policy = {
  revision: 0, enabled: false, auto_restart: false,
  hold_sec: 60, verify_sec: 30, cooldown_sec: 600, max_per_hour: 2,
}
const node = {
  id: 4, name: '入口 A', group_id: 3, group_name: '入口', type: 'in', version: '0.15.0-dev',
  online: true, connected: true, last_seen: 9876, reported_at: 9878, boot: 'a'.repeat(32),
  uptime_sec: 6001, sync_age_sec: 1, generation: 2, faults: 0, active: 0, restart_enabled: true,
  can_refresh: true, can_restart: true, state: 'healthy', fault_since: 0, cooldown_until: 0, restarts_hour: 0, policy,
}
const job = {
  id: 6, node_id: 4, node_name: '入口 A', group_id: 3, action: 'refresh', source: 'manual',
  operator: 'admin', force: false, state: 'pending', reason: '管理员操作', message: '',
  created_at: 9878, updated_at: 9878, deadline: 9938,
}
const snapshot = {
  now: 9879,
  nodes: [
    node,
    { ...node, id: 5, state: 'observing', faults: 2, policy: { ...policy, enabled: true } },
    { ...node, id: 6, group_id: 9, group_name: '备用', state: 'offline', online: false, boot: '', reported_at: 0 },
  ],
  jobs: [
    job, { ...job, id: 5, node_id: 5, source: 'auto', state: 'accepted' },
    { ...job, id: 4, node_id: 5, source: 'auto', action: 'restart', state: 'failed' },
    { ...job, id: 3, node_id: 6, group_id: 9, action: 'policy', state: 'succeeded' },
  ],
}

test('自愈策略的整数边界、开关与版本号均校验，暂停时保留自动重启选项', () => {
  assert.equal(checkPolicy(policy), true)
  assert.equal(checkPolicy({ ...policy, auto_restart: true }), true)
  for (const [key, { min, max }] of Object.entries(limits)) {
    for (const v of [min, max]) assert.equal(checkPolicy({ ...policy, [key]: v }), true)
    for (const v of [min - 1, max + 1, min + 0.1, null, String(min), Infinity]) {
      assert.equal(checkPolicy({ ...policy, [key]: v }), false)
    }
  }
  for (const patch of [{ enabled: 1 }, { auto_restart: null }, { revision: -1 }, { revision: 0.5 }]) {
    assert.equal(checkPolicy({ ...policy, ...patch }), false)
  }
})

test('严格校验服务快照，旧节点的空进程编号和空任务列表仍可见', () => {
  assert.equal(readServices(snapshot), snapshot)
  assert.deepEqual(readServices({ now: 42, jobs: [], nodes: [] }).nodes, [])
  for (const state of Object.keys(serviceStates)) {
    assert.doesNotThrow(() => readServices({ ...snapshot, nodes: [{ ...node, state }] }))
  }
  for (const patch of [{ id: -1 }, { can_refresh: 1 }, { restart_enabled: null }, { state: 'toString' },
    { policy: {} }, { active: -1 }, { faults: null }, { sync_age_sec: NaN }, { boot: 'z'.repeat(32) }]) {
    assert.throws(() => readServices({ ...snapshot, nodes: [{ ...node, ...patch }] }))
  }
  for (const patch of [{ now: 0 }, { nodes: [node, node] }, { jobs: [job, job] },
    { jobs: [{ ...job, state: 'invalid' }] }, { jobs: [{ ...job, source: '__proto__' }] }]) {
    assert.throws(() => readServices({ ...snapshot, ...patch }))
  }
})

test('手动重启需要完整的进程标识和会话确认，普通同步不携带强制标记', () => {
  const busy = { ...node, active: 3 }
  assert.deepEqual(commandFor(node, node, 'restart'), { action: 'restart', boot: node.boot, force: false })
  assert.throws(() => commandFor(node, busy, 'restart'), /会话/)
  assert.throws(() => commandFor(node, busy, 'restart', 2), /会话/)
  assert.equal(commandFor(busy, busy, 'restart', 3).force, true)
  assert.equal(commandFor(busy, node, 'restart', 3).force, false)
  assert.deepEqual(commandFor(node, busy, 'refresh', 3), { action: 'refresh', boot: node.boot, force: false })
  assert.throws(() => commandFor(node, node, 'unknown'))
  assert.throws(() => commandFor(node, undefined, 'restart'))
  for (const patch of [{ boot: 'f'.repeat(32) }, { id: 42 }, { group_id: 5 }, { online: false },
    { connected: false }, { boot: '' }, { reported_at: 0 }, { state: 'stale' }, { state: 'busy' },
    { state: 'unsupported' }]) {
    for (const action of ['refresh', 'restart']) assert.throws(() => commandFor(node, { ...node, ...patch }, action))
  }
  assert.match(unavailable({ ...node, restart_enabled: false }, 'restart'), /授权/)
  assert.throws(() => commandFor(node, { ...node, can_restart: false }, 'restart'))
  assert.throws(() => commandFor(node, { ...node, can_refresh: false }, 'refresh'))
  assert.equal(unavailable({ ...node, restart_enabled: false }, 'refresh'), '')
  assert.equal(unavailable({ ...node, state: 'cooldown', cooldown_until: 9900 }, 'restart'), '')
})

test('任务回执必须匹配动作、来源、节点与强制标记，已接收仍需等待最终结果', () => {
  assert.equal(readSubmitted(job, node, 'refresh', false), job)
  for (const patch of [{ source: 'auto' }, { node_id: 5 }, { group_id: 6 }, { action: 'restart' },
    { id: 0 }, { force: true }, { state: 'invalid' }]) {
    assert.throws(() => readSubmitted({ ...job, ...patch }, node, 'refresh', false))
  }
  assert.throws(() => readSubmitted(undefined, node, 'refresh', false))
  assert.deepEqual(['pending', 'accepted', 'succeeded', 'failed', 'timeout'].map((state) => waiting({ state })),
    [true, true, false, false, false])
})

test('节点深链和分组筛选精确匹配，无效节点不回退，状态变化不丢失任务', () => {
  const view = (params) => serviceView(snapshot, new URLSearchParams(params))
  const all = view('')
  assert.deepEqual([all.connected, all.faults, all.enabled, all.pending], [2, 1, 1, 2])
  assert.deepEqual(view('group_id=3').choices.map((c) => c.value), ['4', '5'])
  assert.deepEqual(view('node_id=4').nodes, [node])
  assert.deepEqual(view('node_id=4').jobs, [job])
  assert.deepEqual(view('group_id=3&state=healthy').jobs.map((j) => j.id), [6, 5, 4])
  assert.deepEqual(view('group_id=3&state=healthy').nodes, [node])
  for (const params of ['node_id=6&group_id=3', 'node_id=', 'node_id=404', 'node_id=4e0', 'group_id=0']) {
    assert.deepEqual(view(params).nodes, [])
    assert.deepEqual(view(params).jobs, [])
  }
  assert.deepEqual(jobView(all.jobs, { source: 'auto', state: 'failed', action: 'restart' }).map((j) => j.id), [4])
  assert.deepEqual(jobView(all.jobs, { source: 'auto', action: 'policy' }), [])
})

test('运行时间与冷却时间保留短时间段的秒数', () => {
  assert.deepEqual([0, 59, 90, 3661, 90000].map(duration), ['0 秒', '59 秒', '1 分 30 秒', '1 小时 1 分', '1 天 1 小时'])
})
