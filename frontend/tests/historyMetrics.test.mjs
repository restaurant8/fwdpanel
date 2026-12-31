// Node 22.18+   node --test tests/historyMetrics.test.mjs
import test from 'node:test'
import assert from 'node:assert/strict'
import {
  alignHistory, axisStep, bandwidth, formatValue, historyLink, historyParams, historyPlots,
  linePath, metric, month, outages, parseWindow, ranges, selectHistory, timeLabel, timeTicks,
} from '../src/pages/admin/historyMetrics.ts'

const tcp = { source_id: 2, group_id: 7, target_id: 3, transport: 'tcp' }
const udp = { ...tcp, source_id: 4, transport: 'udp' }
const fixed = { ...udp, target_id: 0 }
const catalog = { nodes: [1, 2, 3, 4].map((id) => ({ id })), routes: [tcp, udp, fixed, { ...fixed, group_id: 8 }] }

test('优先有 UDP 线路的上游，明确选择节点后只看该节点的线路', () => {
  assert.equal(selectHistory(catalog, new URLSearchParams()).route, udp)
  assert.equal(selectHistory(catalog, historyParams(2)).route, tcp)
  const exit = selectHistory(catalog, historyParams(3))
  assert.equal(exit.node.id, 3)
  assert.equal(exit.route, undefined)
  assert.equal(exit.problem, '')
  assert.equal(selectHistory({ nodes: [], routes: [] }, new URLSearchParams()).node, undefined)
})

test('固定地址的 0 保留在深链中，不同出口组与承载协议不串线', () => {
  assert.equal(historyLink(4, fixed), '/admin/history?node_id=4&group_id=7&target_id=0&transport=udp&range=15m')
  assert.equal(selectHistory(catalog, historyParams(4, fixed)).route, fixed)
  assert.equal(selectHistory(catalog, historyParams(4, { ...fixed, group_id: 8 })).route.group_id, 8)
  for (const invalid of [historyParams(4, tcp), historyParams(1, udp), historyParams(19), new URLSearchParams('node_id=4&group_id=7&transport=udp')]) {
    const { route, problem } = selectHistory(catalog, invalid)
    assert.equal(route, undefined)
    assert.ok(problem)
  }
})

test('时间范围支持 6 档及固定时段，默认 15 分钟', () => {
  assert.equal(Object.keys(ranges).length, 6)
  for (const range of Object.keys(ranges)) assert.deepEqual(parseWindow(historyParams(1, null, { range })), { range })
  const period = { from: 123, to: 123 + month }
  assert.deepEqual(parseWindow(historyParams(4, fixed, period)), period)
  for (const input of ['', 'range=constructor', 'range=42h', 'from=20&to=20', 'from=1&to=' + (month + 2)]) {
    assert.deepEqual(parseWindow(new URLSearchParams(input)), { range: '15m' })
  }
})

const raw = {
  from: 102, to: 122, step: 5,
  nodes: [
    { at: 120, online: false, tcp: null, cpu: null, memory: null, disk: null },
    { at: 100, online: true, tcp: 0, cpu: 0, memory: null, disk: 30, tx_bps: 125000, rx_bps: 0 },
    { at: 105, online: false, tcp: 1, disk: 32 },
    { at: 101, online: true, cpu: 3 }, { at: 125, online: true, cpu: 4 },
  ],
  routes: [
    { at: 100, failure_pct: 0, loss_pct: null, latency_ms: 0.5, jitter_ms: 0 },
    { at: 110, failure_pct: 20, loss_pct: 0, latency_ms: null, jitter_ms: null },
  ],
}

test('按桶对齐首末时间，缺桶、离线与真零可区分，保留部分离线时段的有效均值', () => {
  const grid = alignHistory(raw)
  assert.equal(grid.first, 100)
  assert.equal(grid.count, 5)
  assert.equal(grid.nodes[2], undefined)
  const { host } = historyPlots(grid)
  assert.equal(host[0].unit, 'Mbps')
  assert.deepEqual(host[0].lines[0].values, [1, null, null, null, null])
  assert.deepEqual(host[1].lines[0].values, [0, null, null, null, null])
  assert.deepEqual(host[1].lines[2].values, [30, 32, null, null, null])
  assert.deepEqual(host[2].lines[0].values, [0, 1, null, null, null])
  assert.equal(host[1].latest, 4)
  assert.equal(formatValue(null), '未上报')
  assert.equal(formatValue(0), '0')
  assert.notEqual(formatValue(0.00001), '0')
  for (const step of [0, -1, 0.5, NaN]) assert.throws(() => alignHistory({ ...raw, step }))
  assert.throws(() => alignHistory({ ...raw, to: 1e15 }))
})

test('UDP 丢失率与握手失败率分开，TCP 不展示 UDP 观测', () => {
  const grid = alignHistory(raw)
  const { link } = historyPlots(grid, 'udp')
  assert.deepEqual(link[0].lines[1].values, [0, null, null, null, null])
  assert.deepEqual(link[1].lines[0].values, [0, null, 20, null, null])
  assert.deepEqual(link[1].lines[1].values, [null, null, 0, null, null])
  assert.equal(historyPlots(grid, 'tcp').link[1].lines.length, 1)
  assert.equal(historyPlots(grid).link.length, 0)
  assert.ok(historyPlots(alignHistory({ ...raw, nodes: [] })).host.every((h) => h.latest === -1))
})

test('折线在缺测处重新起笔，孤立点和真实零也可见', () => {
  const x = (n) => n * 10, y = (n) => 100 - n
  assert.deepEqual(linePath([null, 0, 1, null, 0, null, 1, 2], x, y), {
    path: 'M10.00,100.00L20.00,99.00M40.00,100.00M60.00,99.00L70.00,98.00', dots: [4],
  })
  assert.deepEqual(linePath([null, null], x, y), { path: '', dots: [] })
})

test('仅标记已知故障，空白处不延长异常时段，线路与节点互相独立', () => {
  const series = historyPlots(alignHistory(raw), 'udp')
  assert.deepEqual(series.nodeOutages, [{ start: 1, end: 1 }, { start: 4, end: 4 }])
  assert.deepEqual(series.routeOutages, [])
  assert.deepEqual(outages([false, true, true, false, true]), [{ start: 1, end: 2 }, { start: 4, end: 4 }])
})

test('短窗口的秒级刻度与跨天日期均留足间距，计算位置按实际时间桶对齐', () => {
  for (const [count, step] of [[1, 5], [17, 5], [18, 5], [61, 5], [181, 5], [289, 300], [361, 7200]]) {
    for (const width of [120, 236, 342, 348, 561, 900]) {
      const ticks = timeTicks(1730000000, step, count, width)
      assert.equal(new Set(ticks.map((t) => t.text)).size, ticks.length)
      assert.equal(ticks.at(-1).index, count - 1)
      if (width >= 236) assert.equal(ticks[0].index, 0)
      let edge = -Infinity
      for (const { index, text } of ticks) {
        const x = index * width / Math.max(1, count - 1)
        const left = x - text.length * 7 * (index === 0 ? 0 : index === count - 1 ? 1 : 0.5)
        assert.ok(left >= edge + 9)
        edge = left + text.length * 7
      }
    }
  }
})

test('纵轴随带宽单位缩放，百分比拒绝非法值，短时标签保留秒', () => {
  for (const [v, unit] of [[1, 'bps'], [125, 'Kbps'], [125000, 'Mbps'], [125000000, 'Gbps']]) {
    assert.equal(bandwidth([{ rx_bps: v }]).unit, unit)
  }
  for (const n of [0, 0.01, 0.04, 1, 19, 55, 88, 250000]) {
    assert.ok(axisStep(n) * 4 >= n)
    assert.ok(Number.isInteger(axisStep(n, true)))
  }
  assert.equal(metric(100, 100), 100)
  for (const n of [null, undefined, NaN, Infinity, -1, 101]) assert.equal(metric(n, 100), null)
  assert.match(timeLabel(172801, true, true), /^\d\d\/\d\d \d\d:\d\d:01$/)
})
