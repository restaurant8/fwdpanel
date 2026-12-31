// Node 22.18+   node --test tests/incidents.test.mjs
import test from 'node:test'
import assert from 'node:assert/strict'
import {
  durationText, hasIncidentLine, incidentBadge, incidentParams, incidentPeaks, incidentWindow, pageSize,
} from '../src/pages/admin/incidents.ts'

const fixed = { nodeId: 4, groupId: 20, targetId: 0, transport: 'tcp', from: 100, to: 900 }
const route = { kind: 'route', transport: 'udp', status: 'open', state: 'down', stale: false }

test('事件默认跟随曲线时段，可独立切换最近 90 天并保留当前线路筛选', () => {
  const panelNow = 1798500000
  assert.deepEqual(incidentWindow(fixed), fixed)
  const recent = incidentWindow(fixed, panelNow)
  assert.equal(recent.from, panelNow - 90 * 86400)
  assert.equal(recent.to, panelNow)
  const params = incidentParams(recent, 'line', 'closed', 1)
  assert.equal(params.get('from'), String(panelNow - 90 * 86400))
  assert.equal(params.get('target_id'), '0')
  assert.equal(params.get('status'), 'closed')
  assert.equal(incidentWindow(fixed, 0).to, 900)
})

test('默认不按当前图表缩小事件范围，节点与线路过滤保留时间和页码', () => {
  const all = { from: '100', to: '900', status: 'open', page: '2', page_size: String(pageSize) }
  for (const [scope, extra] of [
    ['all', {}], ['source', { node_id: '4' }], ['nodes', { kind: 'node' }], ['routes', { kind: 'route' }],
    ['line', { node_id: '4', group_id: '20', target_id: '0', transport: 'tcp' }],
  ]) {
    assert.deepEqual(Object.fromEntries(incidentParams(fixed, scope, 'open', 2)), { ...all, ...extra })
  }
  const udp = incidentParams({ ...fixed, targetId: 6, transport: 'udp' }, 'line', 'closed', 1)
  assert.equal(udp.get('target_id'), '6')
  assert.equal(udp.get('transport'), 'udp')
  assert.equal(udp.get('status'), 'closed')
  assert.equal(hasIncidentLine(fixed), true)
  for (const missing of [{ targetId: undefined }, { nodeId: undefined }, { groupId: 0 }, { transport: 'other' }]) {
    assert.equal(hasIncidentLine({ ...fixed, ...missing }), false)
  }
})

test('待确认、恢复中和已恢复分别显示，未知状态不能误报恢复', () => {
  for (const [state, label] of [
    ['offline', '离线'], ['down', '故障'], ['degraded', '质量下降'], ['recovering', '恢复中'], ['unknown', '待确认'],
  ]) {
    assert.equal(incidentBadge({ ...route, state }).label, label)
    assert.equal(incidentBadge({ ...route, state, stale: true }).label, '待确认')
  }
  assert.equal(incidentBadge({ ...route, status: 'closed', state: 'healthy' }).label, '已恢复')
})

test('峰值区分实测零和未探测，不在 TCP 或节点故障中展示 UDP 丢失率', () => {
  const values = { ...route, peak_failures: 5, peak_latency_ms: 12.2, peak_failure_pct: 25, peak_loss_pct: 0 }
  const common = ['连续失败 5 次', '延迟 12.2 ms', '握手失败率 25%']
  assert.deepEqual(incidentPeaks(values), [...common, '回包丢失率 0%'])
  assert.deepEqual(incidentPeaks({ ...values, transport: 'tcp' }), common)
  assert.deepEqual(incidentPeaks({ ...values, kind: 'node' }), [])
  assert.deepEqual(incidentPeaks({ ...route, peak_failure_pct: 0, peak_loss_pct: null }), ['握手失败率 0%'])
  assert.deepEqual(incidentPeaks({ ...route, peak_failure_pct: -10, peak_loss_pct: Infinity }), [])
})

test('短暂故障也保留秒级时长', () => {
  assert.equal(durationText(0), '0 秒')
  assert.equal(durationText(36), '36 秒')
  assert.equal(durationText(75), '1 分 15 秒')
  assert.equal(durationText(90062), '1 天 1 小时 1 分 2 秒')
  assert.equal(durationText(-1), '—')
})
