export interface HistoryNode {
  id: number; name: string; group_id: number; group_name: string; type: string; online: boolean
}
export interface RouteKey { group_id: number; target_id: number; transport: string }
export interface HistoryRoute extends RouteKey {
  source_id: number; group_name: string; target_name: string
}
export interface Catalog { now: number; nodes: HistoryNode[]; routes: HistoryRoute[] }
type Value = number | null
export interface NodePoint {
  at: number; online: boolean; tcp: Value; udp: Value
  rx_bps: Value; tx_bps: Value; cpu: Value; memory: Value; disk: Value
}
export interface RoutePoint {
  at: number; state: string; latency_ms: Value; jitter_ms: Value
  loss_pct: Value; failure_pct: Value; rate_bps: Value; active: Value; score: Value
}
export interface HistoryData {
  now: number; from: number; to: number; step: number; node_id: number
  nodes: NodePoint[]; routes: RoutePoint[]
}

export const ranges = {
  '15m': '15 分钟', '1h': '1 小时', '6h': '6 小时', '24h': '24 小时', '7d': '7 天', '30d': '30 天',
}
export type TimeWindow = { range: keyof typeof ranges } | { from: number; to: number }
export const month = 30 * 86400
export const initialWindow: TimeWindow = { range: '15m' }
export function parseWindow(params: URLSearchParams): TimeWindow {
  const range = params.get('range')
  if (range && Object.hasOwnProperty.call(ranges, range)) return { range: range as keyof typeof ranges }
  const from = Number(params.get('from')), to = Number(params.get('to'))
  if (Number.isSafeInteger(from) && Number.isSafeInteger(to) && from > 0 && to > from && to - from <= month && to <= 8640000000000) {
    return { from, to }
  }
  return initialWindow
}

export function historyParams(nodeId?: number, route?: RouteKey, period: TimeWindow = initialWindow) {
  const params = new URLSearchParams()
  if (nodeId) params.set('node_id', String(nodeId))
  if (route) {
    params.set('group_id', String(route.group_id))
    params.set('target_id', String(route.target_id))
    params.set('transport', route.transport)
  }
  for (const [key, value] of Object.entries(period)) params.set(key, String(value))
  return params
}

export const historyLink = (nodeId: number, route?: RouteKey, period?: TimeWindow) => '/admin/history?' + historyParams(nodeId, route, period)

export function eventWindow(at: number, now: number): TimeWindow | undefined {
  if (at < now - month || !at || !now) return
  const to = Math.min(now, at + 450)
  return { from: Math.max(now - month, to - 900), to }
}
export const routeKey = (r: RouteKey) => [r.group_id, r.target_id, r.transport].join('/')
const preferUDP = (routes: HistoryRoute[]) => routes.find((r) => r.transport === 'udp') ?? routes[0]

export function selectHistory(catalog: Catalog, params: URLSearchParams) {
  const { nodes, routes } = catalog
  const preferSource = preferUDP(routes)?.source_id
  const node = params.has('node_id')
    ? nodes.find((n) => String(n.id) === params.get('node_id'))
    : nodes.find((n) => n.id === preferSource) ?? nodes[0]
  const choices = node ? routes.filter((r) => r.source_id === node.id) : []
  const keys = ['group_id', 'target_id', 'transport'].map((k) => params.get(k))
  // 失效的深链不回退到别的设备或协议，防止误读其他线路的数据。
  const explicit = keys.some((v) => v !== null)
  const route = explicit ? choices.find((r) => routeKey(r) === keys.join('/')) : preferUDP(choices)
  const problem = !node && params.has('node_id') ? '所选节点不存在或已不可见，请重新选择节点。'
    : explicit && !route ? '未找到对应的历史线路，当前仅显示节点指标。' : ''
  return { node, choices, route, problem }
}

// 每列按服务端的时间桶对齐，首桶可能早于 from。空桶不参与折线插值。
export function alignHistory(data: HistoryData) {
  const { from, to, step } = data
  const first = Math.floor(from / step) * step
  const count = Math.floor(to / step) - Math.floor(from / step) + 1
  if (!(Number.isSafeInteger(step) && step > 0 && count > 0 && count <= 2000 && from <= to)) {
    throw new Error('历史时间范围或采样间隔异常')
  }
  function align<T extends { at: number }>(rows: T[]) {
    const grid: (T | undefined)[] = new Array(count).fill(undefined)
    for (const row of rows) {
      const i = (row.at - first) / step
      if (Number.isInteger(i) && i >= 0 && i < count) grid[i] = row
    }
    return grid
  }
  return { first, count, step, nodes: align(data.nodes), routes: align(data.routes) }
}

export function metric(value: Value | undefined, max = Infinity): Value {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 && value <= max ? value : null
}

export function bandwidth(points: (NodePoint | undefined)[]) {
  let peak = 0
  for (const p of points) {
    if (p) peak = Math.max(peak, metric(p.tx_bps) ?? 0, metric(p.rx_bps) ?? 0)
  }
  if (peak > 0 && peak < 125) return { divisor: 1 / 8, unit: 'bps' }
  if (peak > 0 && peak < 125000) return { divisor: 125, unit: 'Kbps' }
  if (peak >= 125000000) return { divisor: 125000000, unit: 'Gbps' }
  return { divisor: 125000, unit: 'Mbps' }
}

export function axisStep(peak: number, integer = false) {
  const target = peak > 0 ? peak / 4 : 1
  const scale = 10 ** Math.floor(Math.log10(target))
  const size = [1, 2, 2.5, 5, 10].find((n) => n * scale >= target)! * scale
  return integer ? Math.ceil(size) : size
}

export function linePath(values: Value[], x: (i: number) => number, y: (v: number) => number) {
  let path = ''
  const dots: number[] = []
  for (let i = 0; i < values.length; i++) {
    const v = values[i]
    if (v == null) continue
    const start = values[i - 1] == null
    if (start && values[i + 1] == null) dots.push(i)
    path += (start ? 'M' : 'L') + x(i).toFixed(2) + ',' + y(v).toFixed(2)
  }
  return { path, dots }
}

const decimal = new Intl.NumberFormat('zh-CN', { maximumFractionDigits: 3 })
export function formatValue(v: Value) {
  if (v === null) return '未上报'
  if (v === 0) return '0'
  if (v < 0.001) return Number(v.toPrecision(3)).toString()
  return decimal.format(v)
}

const pad = (n: number) => String(n).padStart(2, '0')
export function timeLabel(seconds: number, date = false, precise = false) {
  const t = new Date(seconds * 1000)
  return (date ? pad(t.getMonth() + 1) + '/' + pad(t.getDate()) + ' ' : '')
    + pad(t.getHours()) + ':' + pad(t.getMinutes()) + (precise ? ':' + pad(t.getSeconds()) : '')
}

// 首末标签向内对齐，其他标签居中。在实际采样位置检查间距，避免取整后挤在一起。
export function timeTicks(first: number, step: number, count: number, width: number) {
  const span = step * (count - 1)
  const label = (i: number) => timeLabel(first + i * step, span >= 86400, span < 420)
  const size = label(0).length * 7
  for (let n = Math.min(count - 1, 7); n > 0; n--) {
    const indices = Array.from({ length: n + 1 }, (_, j) => Math.round(j * (count - 1) / n))
    const fits = indices.every((i, j) => {
      if (!j) return true
      const gap = (i - indices[j - 1]) * width / (count - 1)
      return gap >= size * (n === 1 ? 2 : j === 1 || j === n ? 1.5 : 1) + 10
    })
    if (fits) return indices.map((index) => ({ index, text: label(index) }))
  }
  return [{ index: count - 1, text: label(count - 1) }]
}

export type Timeline = ReturnType<typeof alignHistory>
export interface Series { name: string; color: string; values: Value[] }
export interface Outage { start: number; end: number }

// 合并相邻的异常时段，缺测不能延长已知故障。
export function outages(flags: boolean[]) {
  const bands: Outage[] = []
  flags.forEach((flag, i) => {
    if (!flag) return
    if (flags[i - 1]) bands[bands.length - 1].end = i
    else bands.push({ start: i, end: i })
  })
  return bands
}

export interface Plot {
  title: string; unit: string; lines: Series[]; percent?: boolean; count?: boolean
  latest: number; empty: string
}

function lastBucket(points: unknown[]) {
  for (let i = points.length - 1; i >= 0; i--) if (points[i]) return i
  return -1
}

export function historyPlots({ nodes, routes }: Timeline, transport?: string) {
  const nodeTime = lastBucket(nodes), routeTime = lastBucket(routes)
  const { divisor, unit } = bandwidth(nodes)
  const nodeLine = (key: keyof Omit<NodePoint, 'at' | 'online'>, name: string, color: string, scale = 1): Series => ({
    name, color, values: nodes.map((n) => {
      // 聚合时段内既可能离线，也可能有有效的在线样本。以各指标的 null 判断缺测。
      if (!n) return null
      const v = metric(n[key], ['cpu', 'memory', 'disk'].includes(key) ? 100 : Infinity)
      return v === null ? null : v / scale
    }),
  })
  const routeLine = (key: keyof Omit<RoutePoint, 'at' | 'state'>, name: string, color: string): Series => ({
    name, color, values: routes.map((r) => metric(r?.[key], key.endsWith('_pct') ? 100 : Infinity)),
  })
  const host: Plot[] = [
    { title: '节点带宽', unit, latest: nodeTime, empty: '节点未上报带宽数据',
      lines: [nodeLine('tx_bps', '上行', 'blue', divisor), nodeLine('rx_bps', '下行', 'green', divisor)] },
    { title: '资源使用率', unit: '%', latest: nodeTime, percent: true, empty: '节点未上报资源数据',
      lines: [nodeLine('cpu', 'CPU', 'blue'), nodeLine('memory', '内存', 'violet'), nodeLine('disk', '磁盘', 'amber')] },
    { title: '活跃连接', unit: '个', latest: nodeTime, count: true, empty: '节点未上报连接数据',
      lines: [nodeLine('tcp', 'TCP 连接', 'blue'), nodeLine('udp', 'UDP 会话', 'green')] },
  ]
  const link: Plot[] = []
  if (transport) {
    const udp = transport === 'udp'
    const rates = [routeLine('failure_pct', '握手失败率', 'amber')]
    if (udp) rates.push(routeLine('loss_pct', 'UDP 回包丢失率', 'rose'))
    link.push(
      { title: '线路延迟与抖动', unit: 'ms', latest: routeTime, empty: '此时段没有有效的延迟样本',
        lines: [routeLine('latency_ms', '延迟', 'blue'), routeLine('jitter_ms', '抖动', 'green')] },
      { title: udp ? '回包丢失与握手失败' : '线路握手失败率', unit: '%', latest: routeTime,
        empty: '此时段没有有效的探测样本', lines: rates },
    )
  }
  return {
    host, link,
    nodeOutages: outages(nodes.map((n) => n?.online === false)),
    routeOutages: outages(routes.map((r) => r?.state === 'down')),
  }
}
