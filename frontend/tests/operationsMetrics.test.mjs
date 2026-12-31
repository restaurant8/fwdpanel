// Node 22.18+   node --test tests/operationsMetrics.test.mjs
import test from 'node:test'
import assert from 'node:assert/strict'
import { api, ApiError, apiResponse } from '../src/api.ts'
import {
  defaultPolicy, fields, operationView, policyProblem, progressLabel, readOperations, readReport, reportPath,
  reportWindow, validDate,
} from '../src/pages/admin/operationsMetrics.ts'
import { decisionComparison, operationFilters, operationParams, operationsLink, pathOptions } from '../src/pages/admin/schedulingMetrics.ts'
import { historyLink } from '../src/pages/admin/historyMetrics.ts'

const path = {
  source_id: 2, source_name: '上游', group_id: 9, group_name: '出口组',
  node_id: 4, node_name: '出口', transport: 'udp', reason: 'congestion', pct: 20,
}
const route = {
  ...path, stage: 'reduced', applied_pct: 100, weight: 3, since: 950, updated_at: 995, progress_pct: 0,
  latency_ms: 200, loss_pct: 0, failure_pct: null, utilization_pct: 121, state: 'healthy',
}
const fixed = { ...route, node_id: 0, transport: 'tcp', loss_pct: null, stage: 'inactive', reason: 'missing', pct: 0, applied_pct: 0 }
const event = { ...path, id: 8, at: 950, stage: 'reduced', previous_pct: 100 }
const old = { ...event, id: 7, source_id: 3, node_id: 0, stage: 'reset', reason: 'reset', previous_pct: 30, pct: 100 }
const data = {
  now: 1000, updated_at: 999, policy: { ...defaultPolicy(3), enabled: true }, groups: [{ id: 9, name: '出口组' }],
  routes: [route, { ...route, transport: 'tcp', stage: 'recovering', pct: 60, progress_pct: 50 }, fixed],
  events: [event, old],
}

test('恢复默认值保留原修订号，重置范围和全部阈值，默认关闭总开关', () => {
  const policy = defaultPolicy(7)
  assert.deepEqual(policy, {
    revision: 7, enabled: false, quality_enabled: true, congestion_enabled: true, group_ids: [],
    latency_ms: 300, loss_pct: 10, failure_pct: 20, congestion_pct: 90, hold_sec: 15, healthy_sec: 15, floor_pct: 20, ramp_sec: 60,
  })
  assert.equal(policyProblem(policy), '')
  policy.group_ids.push(4)
  assert.deepEqual(defaultPolicy(7).group_ids, [])
})

test('检查所有阈值、版本、范围和异常检测开关，允许关闭总开关后停用两项检测', () => {
  const p = defaultPolicy(0)
  for (const [k, { min, max, label }] of Object.entries(fields)) {
    for (const v of [min, max]) assert.equal(policyProblem({ ...p, [k]: v }), '')
    for (const v of [min - 1, max + 1, min + 0.5, undefined, NaN]) assert.ok(policyProblem({ ...p, [k]: v }).includes(label))
  }
  for (const bad of [{ revision: -1 }, { enabled: null }, { group_ids: null }, { group_ids: [1, 1] },
    { group_ids: [0] }, { group_ids: Array.from({ length: 1001 }, (_, i) => i + 1) }]) {
    assert.ok(policyProblem({ ...p, ...bad }))
  }
  const off = { ...p, quality_enabled: false, congestion_enabled: false }
  assert.equal(policyProblem(off), '')
  assert.match(policyProblem({ ...off, enabled: true }), /至少/)
})

test('分协议筛选状态和动作，区分目标与已生效倍率，保留超容量读数和固定地址', () => {
  assert.equal(readOperations(data), data)
  const chosen = { source_id: 2, group_id: 9, target_id: 4, transport: 'udp' }
  assert.deepEqual(operationFilters(operationParams(chosen)), chosen)
  const view = operationView(data, chosen)
  assert.deepEqual(view.routes, [route])
  assert.deepEqual(view.events, [event])
  assert.equal(view.routes[0].applied_pct, 100)
  assert.equal(view.routes[0].pct, 20)
  assert.deepEqual(operationView(data, {}).counts, { normal: 0, reduced: 1, recovering: 1, inactive: 1, watch: 0 })
  const target = { group_id: 9, target_id: 0 }
  assert.equal(operationsLink(target), '/admin/operations?group_id=9&target_id=0')
  assert.deepEqual(operationView(data, target).routes, [fixed])
  assert.deepEqual(operationView(data, target).events, [old])
  assert.equal(operationFilters(new URLSearchParams('transport=bad')).transport, undefined)
  assert.deepEqual(pathOptions([...data.routes, ...data.events]).entries.map((e) => e.value), [2, 3])
  assert.deepEqual(['normal', 'watch', 'reduced', 'recovering', 'inactive'].map(progressLabel),
    [undefined, '异常观察', '连续健康', '渐进回切', undefined])
})

test('空快照有效，未知操作、非法比例、缺失指标字段不作正常状态展示', () => {
  assert.doesNotThrow(() => readOperations({ ...data, updated_at: 0, routes: [], events: [] }))
  for (const bad of [
    { stage: 'constructor' }, { reason: 'toString' }, { transport: 'quic' }, { pct: 0 }, { applied_pct: 101 },
    { progress_pct: -1 }, { latency_ms: -1 }, { failure_pct: undefined }, { loss_pct: 101 }, { utilization_pct: Infinity },
  ]) assert.throws(() => readOperations({ ...data, routes: [{ ...route, ...bad }] }), /运维数据/)
  assert.throws(() => readOperations({ ...data, events: [{ ...event, stage: 'watch' }] }), /运维数据/)
})

test('选中与备选运维倍率来自原决策，缺失值和本地回退不补填', () => {
  const decision = { ...path, mode: 'global', ops_pct: 40, alternate_id: 5, alternate_ops_pct: 70 }
  const compare = (change) => decisionComparison({ ...decision, ...change }).map((row) => row.ops)
  assert.deepEqual(compare({}), [40, 70])
  assert.deepEqual(compare({ mode: 'local' }), [undefined, undefined])
  assert.deepEqual(compare({ ops_pct: 0, alternate_ops_pct: undefined }), [0, undefined])
})

const node = {
  node_id: 2, node_name: '测试', group_id: 1, group_name: '节点组',
  online_pct: null, coverage_pct: null, offline_sec: null,
  latency_ms: 0, jitter_ms: 1, loss_pct: 0, failure_pct: null, score: 100,
  incidents: 3, node_incidents: 1, route_incidents: 2, actions: 2, recoveries: 1,
}
const day = {
  date: '2024-02-29', today: '2024-03-01', min_date: '2024-02-01', timezone: 'UTC +00:00',
  from: 1709164800, to: 1709251200, generated_at: 1709251210, in_progress: false, nodes: [node],
}

test('日报按面板日期查询，拒绝错日和无效日期，采样缺失与 0 不混淆', () => {
  const query = reportPath(day.date)
  assert.equal(reportPath(), '/admin/operations/reports?format=json')
  assert.equal(query, '/admin/operations/reports?date=2024-02-29&format=json')
  assert.equal(validDate('2023-02-29'), false)
  assert.equal(validDate('2024-02-29'), true)
  assert.equal(validDate('2024-2-1'), false)
  assert.equal(readReport(day, query), day)
  assert.throws(() => readReport(day, reportPath()), /日期/)
  assert.doesNotThrow(() => readReport({ ...day, today: day.date, in_progress: true }, reportPath()))
  for (const bad of [{ online_pct: 101 }, { offline_sec: -1 }, { coverage_pct: undefined }, { actions: 0.1 }]) {
    assert.throws(() => readReport({ ...day, nodes: [{ ...node, ...bad }] }, query), /日报/)
  }
  assert.equal(historyLink(2, undefined, reportWindow(day)), '/admin/history?node_id=2&from=1709164800&to=1709251199')
  assert.equal(reportWindow({ ...day, to: day.from + 1 }), undefined)
})

test('CSV 用请求头认证，完整策略 PUT 的 409 保留版本冲突状态码', async (t) => {
  const previous = Object.getOwnPropertyDescriptor(globalThis, 'localStorage')
  Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: { getItem: () => 'test-token' } })
  t.after(() => {
    if (previous) Object.defineProperty(globalThis, 'localStorage', previous)
    else delete globalThis.localStorage
  })
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    assert.equal(init.headers.Authorization, 'Bearer test-token')
    if (init.method === 'GET') {
      assert.equal(url, '/api/v1/admin/operations/reports?date=2024-02-29&format=csv')
      return new Response('日期,节点编号', { headers: { 'Content-Type': 'text/csv' } })
    }
    assert.equal(init.method, 'PUT')
    assert.equal(url, '/api/v1/admin/operations/policy')
    assert.deepEqual(JSON.parse(init.body), data.policy)
    return Response.json({ error: '版本冲突' }, { status: 409 })
  })
  const res = await apiResponse('GET', reportPath(day.date, true))
  assert.equal(await res.text(), '日期,节点编号')
  await assert.rejects(api('PUT', '/admin/operations/policy', data.policy),
    (err) => err instanceof ApiError && err.status === 409 && err.message === '版本冲突')
})
