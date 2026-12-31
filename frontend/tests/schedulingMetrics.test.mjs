// Node 22.18+   node --test tests/schedulingMetrics.test.mjs
import test from 'node:test'
import assert from 'node:assert/strict'
import { groupSchedule, scheduleName, validSchedule } from '../src/components/schedules.ts'
import { eventWindow, historyLink, month } from '../src/pages/admin/historyMetrics.ts'
import { routeLink, routeFilters, routeParams } from '../src/pages/admin/routeMetrics.ts'
import {
  costText, decisionComparison, decisionReason, expiresIn, readScheduling, scheduleOptions, scheduleParams, schedulingFilters,
  schedulingLink, schedulingView, trendPlot,
} from '../src/pages/admin/schedulingMetrics.ts'

const a = { source_id: 1, source_name: '甲', schedule: 'global', global_capable: true, active: 2, rate_bps: 750000, risk_pct: 15, updated_at: 995 }
const b = { ...a, source_id: 2, source_name: '乙', schedule: 'smart', global_capable: false, active: 8, rate_bps: 500000 }
const target = { group_id: 7, group_name: '出口', node_id: 3, node_name: 'A' }
const shared = {
  ...target, sources: [a, b], rate_bps: 1250000, active: 10, state: 'warning', reserve_bps: 250000,
  capacity_mbps: 15, estimated_mbps: 20, available_mbps: 3, trend_ready: true, samples: 5,
  trend: [0, 1, null, 8, 9, 10].flatMap((v, i) => v == null ? [] : [{ at: 975 + i * 5, rate_bps: v * 125000 }]),
}
const other = { ...shared, node_id: 4, node_name: 'B', sources: [b], rate_bps: b.rate_bps, active: b.active, state: 'congested' }
const fixed = {
  ...other, group_id: 8, node_id: 0, state: 'unknown', trend_ready: false, trend: null, reserve_bps: 0, samples: 0,
  capacity_mbps: 0, estimated_mbps: 0, available_mbps: -1,
}
const decision = {
  ...target, id: 'request-1', source_id: 1, source_name: '甲', at: 997, rule_id: 10, transport: 'udp', mode: 'global', reason: 'cost',
  candidates: 2, weight: 1, local_bps: 750000, other_bps: 500000, local_active: 2, other_active: 8, sources: 2,
  capacity_mbps: 15, risk_pct: 15, latency_ms: 12, reserve_bps: 250000, cost: 7.3e-7,
  alternate_id: 4, alternate_name: 'B', alternate_cost: 2.5e-6, alternate_bps: 500000, alternate_active: 8, alternate_reserve_bps: 0,
  alternate_latency_ms: 3, alternate_capacity_mbps: 4, alternate_weight: 2, alternate_risk_pct: 0,
}
const offline = { ...decision, source_id: 9, source_name: '丙', node_id: 5, node_name: 'C' }
const data = { now: 1002, updated_at: 1001, ttl: 15, exits: [shared, other, fixed], decisions: [decision, offline] }

test('全局智能单独启用，空配置和旧策略保留原语义', () => {
  for (const s of [undefined, '', 'least_load', 'latency', 'bandwidth', 'smart', 'global']) assert.equal(validSchedule(s), true)
  for (const s of [false, 1, null, 'Global', 'toString', 'constructor', '__proto__', ['global']]) assert.equal(validSchedule(s), false)
  assert.equal(groupSchedule('{}'), scheduleName('least_load'))
  assert.equal(groupSchedule('{"schedule":"smart"}'), '本地智能调度')
  assert.equal(groupSchedule('{"schedule":"global"}'), '全局智能调度')
  for (const raw of ['null', '[1]', '{', '{"schedule":"new"}']) assert.equal(groupSchedule(raw), '配置异常')
})

test('筛选入口时保留共享出口的真实合计，来源按节点去重，旧节点不计为已启用', () => {
  const view = schedulingView(data, { source_id: 1 })
  assert.deepEqual(view.exits, [shared])
  assert.equal(view.rate, a.rate_bps + b.rate_bps)
  assert.equal(view.sources, 2)
  assert.equal(view.enabled, 1)
  assert.equal(view.warning, 1)
  assert.equal(view.congested, 0)
  assert.deepEqual(view.decisions, [decision])
  const all = schedulingView(data, {})
  assert.equal(all.sources, 2)
  assert.equal(all.congested, 1)
  assert.equal(all.warning, 1)
  assert.equal(schedulingView(data, { group_id: 7, target_id: 0 }).exits.length, 0)
  assert.deepEqual(schedulingView(data, { group_id: 8, target_id: 0 }).exits, [fixed])
})

test('快照没有活跃出口时仍能定位最近成功决策和已离线入口', () => {
  const v = schedulingView(data, { source_id: 9, group_id: 7, target_id: 5 })
  assert.deepEqual(v.exits, [])
  assert.deepEqual(v.decisions, [offline])
  const options = scheduleOptions(data)
  assert.deepEqual(options.entries.map((o) => o.value), [1, 2, 9])
  assert.deepEqual(options.exits.map((o) => o.value), ['7', '7/3', '7/4', '8', '8/0', '7/5'])
})

test('固定地址保留 0 且按组区分，线路、调度和决策时间段链接可往返', () => {
  const fixed = { source_id: 2, group_id: 8, target_id: 0 }
  assert.deepEqual(schedulingFilters(scheduleParams(fixed)), fixed)
  assert.equal(schedulingLink(fixed), '/admin/scheduling?source_id=2&group_id=8&target_id=0')
  assert.equal(routeLink(2, 8, 0), '/admin/routes?entry=n2&exit=f8')
  const route = { entry: 'n2', exit: 'f8', status: 'down' }
  assert.deepEqual(routeFilters(routeParams(route)), route)
  assert.deepEqual(routeFilters(new URLSearchParams('entry=f8&exit=g0&status=constructor')), { entry: undefined, exit: undefined, status: 'all' })
  assert.equal(historyLink(2, { ...fixed, transport: 'udp' }, eventWindow(1000, 3000)),
    '/admin/history?node_id=2&group_id=8&target_id=0&transport=udp&from=550&to=1450')
  assert.deepEqual(eventWindow(1100, 1200), { from: 300, to: 1200 })
  assert.equal(eventWindow(10, month + 11), undefined)
})

test('保留真零，趋势曲线遇缺口断开，样本不足不生成预测', () => {
  const plot = trendPlot(shared, data.updated_at)
  assert.equal(plot.points.length, 5)
  assert.equal(plot.points[0].y, 34)
  assert.equal(plot.path.match(/M/g).length, 2)
  assert.equal(plot.peak, shared.rate_bps)
  assert.ok(plot.forecastY < plot.currentY)
  assert.equal(trendPlot(fixed, data.updated_at).forecastY, null)
  assert.equal(trendPlot(fixed, data.updated_at).points.length, 0)
  assert.equal(trendPlot(shared, 1120).points.length, 0)
})

test('选中与备选比较使用同次决策的值，预留与吞吐分列，极小成本不会归零', () => {
  const [chosen, next] = decisionComparison(decision)
  assert.equal(chosen.rate, 1250000)
  assert.equal(chosen.active, 10)
  assert.equal(chosen.reserve, 250000)
  assert.equal(next.rate, 500000)
  assert.equal(next.reserve, 0)
  assert.equal(next.weight, 2)
  assert.equal(next.risk, 0)
  assert.equal(costText(decision.cost), '7.3e-7')
  assert.equal(costText(0), '0')
  assert.equal(costText(NaN), '—')
})

test('本地回退只计自身，旧版备选无详细快照时保留成本并避免显示虚构的零值', () => {
  const [chosen, next] = decisionComparison({ ...decision, mode: 'local', reason: 'expired', alternate_weight: 0 })
  assert.equal(chosen.rate, decision.local_bps)
  assert.equal(chosen.active, decision.local_active)
  assert.equal(chosen.risk, undefined)
  assert.equal(chosen.reserve, undefined)
  assert.deepEqual(next, { name: 'B #4', cost: decision.alternate_cost })
  assert.equal(decisionComparison({ ...decision, alternate_id: 0 }).length, 1)
})

test('接近的成本以足够精度展示，真实平局、半开试探与回退不推断成本优势', () => {
  const next = decision.cost + 1e-14
  assert.notEqual(costText(decision.cost, next), costText(next, decision.cost))
  assert.match(decisionReason(decision), /70\.8%/)
  assert.match(decisionReason({ ...decision, alternate_cost: next }), /不到 0\.01%/)
  for (const reason of ['trial', 'tie', 'missing', 'expired', 'only']) {
    assert.doesNotMatch(decisionReason({ ...decision, reason }), /最低|比备选低/)
  }
})

test('刷新停顿时以最早上报的剩余时间提示过期，不能被新的面板查询续期', () => {
  assert.equal(expiresIn(data), 8)
  assert.equal(expiresIn({ ...data, updated_at: 1009, now: 1009 }), 1)
  assert.equal(expiresIn({ ...data, now: 1010 }), 0)
  assert.equal(expiresIn({ ...data, now: 1050 }), 0)
})

test('空态、未知容量与空趋势有效，异常返回和无效成本触发刷新错误', () => {
  assert.equal(readScheduling(data), data)
  assert.doesNotThrow(() => readScheduling({ ...data, updated_at: 0, decisions: [], exits: [] }))
  for (const change of [
    { ttl: 0 }, { decisions: null }, { exits: [{ ...shared, state: 'toString' }] }, { exits: [{ ...shared, sources: null }] },
    { exits: [{ ...shared, trend: [null] }] }, { decisions: [{ ...decision, reason: 'constructor' }] },
    { exits: [{ ...shared, sources: [{ ...a, risk_pct: 101 }] }] },
    { decisions: [{ ...decision, cost: -1 }] },
  ]) assert.throws(() => readScheduling({ ...data, ...change }), /调度数据/)
})
