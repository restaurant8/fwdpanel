// Node 22.18+   node --test tests/routeMetrics.test.mjs
import test from 'node:test'
import assert from 'node:assert/strict'
import { filterOptions, pageGroups, reportStatus, routeView, udpLoss } from '../src/pages/admin/routeMetrics.ts'

const now = 1000
const tcp = { group_id: 4, group_name: '出口', node_id: 31, node_name: 'A', state: 'healthy', transport: 'tcp' }
const udp = { ...tcp, transport: 'udp', state: 'down', last_check: now, loss_samples: 20, loss_pct: 0 }
const fixed = { ...tcp, group_id: 9, node_id: 0, state: 'unknown' }
const source = {
  id: 3, group_id: 2, group_name: '入口', name: 'B', online: true,
  reporting: true, updated_at: now - 20, routes: [tcp, udp, fixed],
}
const old = { ...source, id: 4, updated_at: now - 21 }
const offline = { ...source, id: 5, online: false, routes: [] }
const all = [source, old, offline]

test('上报超过 20 秒才过期，历史数据不计入当前状态', () => {
  assert.equal(reportStatus(source, now), '')
  assert.equal(reportStatus(old, now), '上报过期')
  assert.equal(reportStatus(offline, now), '已离线')
  assert.ok(reportStatus({ ...source, reporting: false }, now))
  assert.ok(reportStatus({ ...source, updated_at: 0 }, now))
  const view = routeView(all, now, { status: 'healthy' })
  assert.deepEqual(view.counts, { sources: 3, fresh: 1, healthy: 1, abnormal: 1, unknown: 1 })
  assert.deepEqual(view.rows, [{ source, route: tcp }])
})

test('异常包含故障、降级、恢复中和上报异常，未探测不冒充故障', () => {
  const current = { ...source, routes: [...source.routes, { ...tcp, state: 'degraded' }, { ...tcp, state: 'recovering' }] }
  const view = routeView([current, old, offline], now, { status: 'abnormal' })
  assert.equal(view.counts.abnormal, 3)
  assert.equal(view.rows.length, 7)
  assert.equal(routeView(all, now, { status: 'missing' }).rows.length, 4)
  assert.equal(routeView(all, now, { status: 'unknown' }).rows[0].route, fixed)
})

test('入口、出口及状态筛选可组合，固定地址按出口组区分', () => {
  const other = { ...fixed, group_id: 10 }
  const options = filterOptions([{ ...source, routes: [...source.routes, other] }])
  assert.deepEqual(options.exits.map((o) => o.value), ['g4', 'n31', 'g9', 'f9', 'g10', 'f10'])
  const view = routeView(all, now, { entry: 'n3', exit: 'g4', status: 'down' })
  assert.deepEqual(view.counts, { sources: 1, fresh: 1, healthy: 1, abnormal: 1, unknown: 0 })
  assert.deepEqual(view.rows, [{ source, route: udp }])
  assert.equal(routeView(all, now, { entry: 'g2', exit: 'f9', status: 'all' }).rows.length, 2)
  assert.equal(routeView(all, now, { entry: 'n4', exit: 'n31', status: 'healthy' }).rows.length, 0)
})

test('分页复用上游标题，空上游仍可见', () => {
  const { rows } = routeView(all, now, { status: 'all' })
  assert.deepEqual(pageGroups(rows, 1, 4), [{ source, routes: [tcp, udp, fixed] }, { source: old, routes: [tcp] }])
  assert.deepEqual(pageGroups(rows, 2, 4), [{ source: old, routes: [udp, fixed] }, { source: offline, routes: [] }])
})

test('UDP 回包只有有效样本才可显示 0%，45 秒后隐藏', () => {
  assert.deepEqual(udpLoss(udp, now + 45), { pct: 0, samples: 20 })
  assert.equal(udpLoss(udp, now + 46), undefined)
  for (const invalid of [{ transport: 'tcp' }, { loss_pct: undefined }, { loss_samples: 0 }, { loss_samples: undefined }]) {
    assert.equal(udpLoss({ ...udp, ...invalid }, now), undefined)
  }
})
