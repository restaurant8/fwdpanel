// Node 22.18+   node --test tests/rolloutMetrics.test.mjs
import test from 'node:test'
import assert from 'node:assert/strict'
import {
  additions, batches, bounds, candidates, defaults, initialSelection, inspect, itemStates, maxTargets, pending, handoff, waitsForIdle,
  planStates, problem, progress, readRollouts, receipt, submission, validSettings,
} from '../src/pages/admin/rolloutMetrics.ts'

const policy = {
  revision: 3, enabled: false, auto_restart: true,
  hold_sec: 60, verify_sec: 30, cooldown_sec: 600, max_per_hour: 2,
}
const node = {
  id: 1, name: '香港 A', group_id: 1, group_name: '入口', type: 'in', version: '0.15.9-dev', arch: 'linux_arm64',
  online: true, connected: true, last_seen: 9876, reported_at: 9878, boot: 'a'.repeat(32), state: 'healthy',
  uptime_sec: 6001, sync_age_sec: 1, generation: 2, faults: 0, active: 6, restart_enabled: true,
  can_refresh: true, can_restart: true, can_upgrade: true, upgrade_enabled: true, upgrade_problem: '', plan_id: 0,
  fault_since: 0, cooldown_until: 0, restarts_hour: 0, policy,
}
const nodes = [node, ...[1, 1, 2, 2, 3].map((group_id, i) => ({
  ...node, id: i + 2, name: '节点 B' + i, group_id, boot: String(i).repeat(32),
}))]
const target = '0.16.0-dev'
const item = {
  node_id: 1, node_name: node.name, group_id: 1, group_name: '入口', from_version: node.version,
  arch: node.arch, batch: 1, state: 'verifying', message: '验证中', started_at: 9878, finished_at: 0,
}
const plan = {
  id: 14, action: 'upgrade', state: 'running', operator: 'admin', target_version: target, ...defaults,
  created_at: 9878, updated_at: 9878, next_at: 0, message: '', items: [item],
}
const data = { now: 9879, target_version: target, nodes, plans: [plan] }
const single = { action: 'upgrade', targets: [node], version: target }
const changed = (patch) => ({ ...data, nodes: [{ ...node, ...patch }] })

test('计划、节点、批次状态严格校验，拒绝重复 ID、空明细和未知字段类型', () => {
  assert.equal(readRollouts(data), data)
  assert.doesNotThrow(() => readRollouts({ ...data, plans: [], nodes: [] }))
  for (const state of Object.keys(itemStates)) {
    const p = { ...plan, items: [{ ...item, state }] }
    assert.doesNotThrow(() => readRollouts({ ...data, plans: [p] }))
  }
  for (const state of Object.keys(planStates)) {
    assert.doesNotThrow(() => readRollouts({ ...data, plans: [{ ...plan, state }] }))
    assert.equal(pending({ state }), ['running', 'paused', 'cancelling'].includes(state))
  }
  for (const patch of [{ target_version: null }, { plans: null }, { plans: [plan, plan] }, { nodes: [node, node] }]) {
    assert.throws(() => readRollouts({ ...data, ...patch }))
  }
  for (const patch of [{ plan_id: -1 }, { can_upgrade: 1 }, { upgrade_enabled: null }, { arch: {} }, { upgrade_problem: 9 }]) {
    assert.throws(() => readRollouts(changed(patch)))
  }
  for (const patch of [{ action: 'enable' }, { state: 'constructor' }, { items: [] }, { items: [item, item] },
    { items: [{ ...item, batch: 0 }] }, { items: [{ ...item, state: '__proto__' }] }]) {
    assert.throws(() => readRollouts({ ...data, plans: [{ ...plan, ...patch }] }))
  }
})

test('深链精确预选指定节点，分组、模糊搜索和跨页追加保留原选择顺序', () => {
  const link = (params) => initialSelection(data, new URLSearchParams(params))
  assert.deepEqual(link('action=upgrade&node_id=1'), single)
  for (const query of ['node_id=1e0', 'node_id=99', 'node_id=', 'node_id=01']) assert.deepEqual(link(query).targets, [])
  assert.equal(link('action=__proto__').action, 'upgrade')
  assert.deepEqual(candidates(data, single, { group: 2, query: 'b' }).map((n) => n.id), [4, 5])
  assert.deepEqual(candidates(data, single, { query: '#2' }), [nodes[1]])
  assert.deepEqual(candidates(data, single, { view: 'selected' }), [node])
  const otherPage = [{ ...node, boot: 'e'.repeat(32) }, ...nodes.slice(2), { ...nodes[1], can_upgrade: false }]
  const rows = candidates({ ...data, nodes: otherPage }, single, { view: 'eligible' })
  assert.deepEqual(additions(single, rows), nodes.slice(2))
  assert.equal(candidates({ ...data, nodes: otherPage }, single, { view: 'blocked' })[0].id, 2)
})

test('升级首台独立验证，重启和升级都跳过同组填空，重新同步允许同组同批', () => {
  const ids = (action, size) => batches(nodes, action, size).map((group) => group.map((n) => n.id))
  assert.deepEqual(ids('upgrade', 2), [[1], [2, 4], [3, 5], [6]])
  assert.deepEqual(ids('upgrade', 10), [[1], [2, 4, 6], [3, 5]])
  assert.deepEqual(ids('restart', 2), [[1, 4], [2, 5], [3, 6]])
  assert.deepEqual(ids('refresh', 2), [[1, 2], [3, 4], [5, 6]])
  for (const action of ['restart', 'refresh', 'upgrade']) {
    assert.deepEqual(ids(action, 1), nodes.map((n) => [n.id]))
  }
})

test('批次参数为有界整数，目标上限 100 台，不能提交空集合或重复目标', () => {
  assert(validSettings(defaults))
  for (const [key, { min, max }] of Object.entries(bounds)) {
    for (const v of [min, max]) assert(validSettings({ ...defaults, [key]: v }))
    for (const v of [min - 1, max + 1, min + 0.1, null, String(min), NaN]) {
      assert.throws(() => submission(data, single, { ...defaults, [key]: v }))
    }
  }
  const many = Array.from({ length: maxTargets + 1 }, (_, i) => ({ ...node, id: i + 1 }))
  for (const targets of [[], [node, node], many]) {
    assert.throws(() => submission({ ...data, nodes: many }, { ...single, targets }, defaults))
  }
  assert.equal(submission({ ...data, nodes: many }, { ...single, targets: many.slice(1) }, defaults).targets.length, 100)
  assert.throws(() => submission(data, { ...single, action: 'force' }, defaults))
})

test('活动会话可等待，提交精确发送进程标识和目标版本，禁止夹带强制参数', () => {
  for (const action of ['upgrade', 'refresh', 'restart']) {
    const body = submission(changed({ active: 18 }), { ...single, action }, { ...defaults, force: true })
    assert.deepEqual(body, { action, ...defaults, targets: [{ node_id: 1, boot: node.boot }],
      target_version: action === 'upgrade' ? target : '' })
    for (const patch of [{ id: 12 }, { boot: 'b'.repeat(32) }, { group_id: 4 }, { connected: false },
      { online: false }, { state: 'stale' }, { plan_id: 5 }, { state: 'busy' }]) {
      assert.throws(() => submission(changed(patch), { ...single, action }, defaults))
    }
  }
  for (const patch of [{ version: target }, { arch: 'linux_amd64' }, { faults: 1 }, { can_upgrade: false },
    { upgrade_problem: '面板缺少适用架构程序' }, { upgrade_enabled: false }]) {
    assert.throws(() => submission(changed(patch), single, defaults))
  }
  assert.throws(() => submission({ ...data, target_version: '0.17.0' }, single, defaults))
  assert.throws(() => submission(changed({ can_restart: false }), { ...single, action: 'restart' }, defaults))
  assert.throws(() => submission(changed({ can_refresh: false }), { ...single, action: 'refresh' }, defaults))
  const multi = { ...single, targets: nodes }
  const partial = { ...data, nodes: nodes.slice(0, 4) }
  assert.equal(inspect(partial, multi).filter((e) => e.issue).length, 2)
  assert.throws(() => submission(partial, multi, defaults))
})

test('批量自愈允许离线，只发送修订号和开关，旧策略、未变化节点或换组均阻止提交', () => {
  for (const enabled of [true, false]) {
    const action = enabled ? 'enable' : 'disable'
    const original = { ...node, policy: { ...policy, enabled: !enabled } }
    const selection = { ...single, action, targets: [original] }
    const offline = { ...original, boot: '', online: false, connected: false, can_upgrade: false, plan_id: 4 }
    assert.deepEqual(submission(changed(offline), selection, defaults), {
      enabled, targets: [{ node_id: 1, revision: 3 }],
    })
    assert(problem({ ...node, policy: { ...policy, enabled } }, action))
    assert.throws(() => submission(changed({ policy: { ...original.policy, revision: 4 } }), selection, defaults))
    assert.throws(() => submission(changed({ ...offline, group_id: 2 }), selection, defaults))
  }
})

test('校验回执中的目标和首台节点，进度明确区分回滚、超时、取消和成功', () => {
  assert.equal(receipt(plan, single), plan)
  for (const patch of [{ action: 'refresh' }, { target_version: 'older' }, { items: [{ ...item, group_id: 2 }] },
    { items: [{ ...item, node_id: 7 }] }, { items: [{ ...item, batch: 2 }] }]) {
    assert.throws(() => receipt({ ...plan, ...patch }, single))
  }
  const items = Object.keys(itemStates).map((state, i) => ({ ...item, node_id: i + 1, state }))
  assert.deepEqual(progress({ ...plan, items }), { total: 9, done: 5, success: 1, failed: 2, rolledBack: 1, cancelled: 1 })
})

test('TCP 交接仅适用于支持该能力且没有上一代连接的升级，旧节点和重启仍等待空闲', () => {
  const capable = { ...node, hot_upgrade: true }
  assert.equal(handoff(capable, 'upgrade'), true)
  assert.equal(waitsForIdle(capable, 'upgrade'), false)
  assert.equal(waitsForIdle(capable, 'restart'), true)
  assert.equal(waitsForIdle(node, 'upgrade'), true)
  assert.equal(waitsForIdle({ ...node, active: 0 }, 'upgrade'), false)
  assert.equal(handoff({ ...capable, draining: 1 }, 'upgrade'), false)
  assert.equal(waitsForIdle({ ...capable, draining: 1 }, 'upgrade'), true)
  assert.doesNotThrow(() => readRollouts(changed({ draining: 1, hot_upgrade: false })))
  for (const patch of [{ hot_upgrade: 'true' }, { draining: -1 }, { draining: node.active + 1 }]) {
    assert.throws(() => readRollouts(changed(patch)))
  }
})
