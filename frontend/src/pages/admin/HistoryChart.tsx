import { KeyboardEvent, PointerEvent, useEffect, useMemo, useRef, useState } from 'react'
import { Card } from 'antd'
import { axisStep, formatValue, historyPlots, linePath, Outage, Plot, Timeline, timeLabel, timeTicks } from './historyMetrics'

const height = 134
const ink = (color: string) => 'var(--hm-' + color + ')'
const dash = [undefined, '6 4', '2 4']

function geometry({ lines, percent, unit, count: integer }: Plot, count: number, width: number) {
  let peak = -1
  for (const line of lines) for (const v of line.values) if (v !== null) peak = Math.max(peak, v)
  const major = percent || (peak <= 0 && unit === '%') ? 25 : axisStep(peak, integer)
  const ticks = [4, 3, 2, 1, 0].map((n) => formatValue(major * n))
  const left = 10 + Math.max(2, ...ticks.map((t) => t.length)) * 7
  const inner = Math.max(1, width - left - 8)
  const x = (index: number) => left + (count === 1 ? 0.5 : index / (count - 1)) * inner
  const y = (v: number) => 10 + height * (1 - v / (4 * major))
  const paths = lines.map((l) => linePath(l.values, x, y))
  const nearest = (px: number) => Math.round(Math.min(1, Math.max(0, (px - left) / inner)) * (count - 1))
  return { ticks, paths, left, inner, x, y, nearest, empty: peak < 0 }
}

interface PlotProps {
  plot: Plot; grid: Timeline; cursor?: number; bands: Outage[]
  onCursor: (at?: number) => void
}

function HistoryChart({ plot, grid, cursor, onCursor, bands }: PlotProps) {
  const box = useRef<HTMLDivElement>(null)
  const [width, setWidth] = useState(360)
  useEffect(() => {
    const observer = new ResizeObserver(([entry]) => setWidth(Math.round(entry.contentRect.width)))
    observer.observe(box.current!)
    return () => observer.disconnect()
  }, [])
  const { first, step, count } = grid
  const { ticks, paths, left, inner, x, y, nearest, empty } = useMemo(() => geometry(plot, count, width), [plot, count, width])
  const focus = cursor !== undefined && cursor >= first && cursor <= first + (count - 1) * step
  const index = focus ? Math.round((cursor - first) / step) : plot.latest
  const timeAt = (i: number) => first + i * step
  const labels = useMemo(() => timeTicks(first, step, count, inner), [first, step, count, inner])
  const read = (e: PointerEvent<HTMLDivElement>) => onCursor(timeAt(nearest(e.clientX - e.currentTarget.getBoundingClientRect().left)))
  const inspect = (e: KeyboardEvent<HTMLDivElement>) => {
    if (e.key === 'Escape') { e.currentTarget.blur(); return }
    const next: Record<string, number> = {
      ArrowLeft: index - 1, ArrowDown: index - 1, ArrowRight: index + 1, ArrowUp: index + 1,
      Home: 0, End: count - 1, PageUp: index + 10, PageDown: index - 10,
    }
    if (!(e.key in next)) return
    e.preventDefault()
    onCursor(timeAt(Math.max(0, Math.min(count - 1, next[e.key]))))
  }
  const label = index >= 0 ? timeLabel(timeAt(index), true, true) : ''
  const fault = bands.some(({ start, end }) => index >= start && index <= end)
  const legend = plot.lines.map((l) => ({ ...l, text: formatValue(l.values[index] ?? null) }))
  const description = label + ' ' + legend.map((l) => l.name + ' ' + l.text + (l.values[index] == null ? '' : plot.unit)).join('，')
  return <Card className="hm-chart">
    <div className="hm-chart-title">
      <h3>{plot.title} <span>{plot.unit}</span></h3>
      <span className={fault ? 'hm-fault' : focus ? 'hm-selected' : ''}>{label}</span>
    </div>
    <div className="hm-legend">
      {legend.map((l, i) => <div key={l.name}>
        <svg width="18" height="8" aria-hidden="true">
          <path d="M0 4 H18" stroke={ink(l.color)} strokeDasharray={dash[i]} strokeWidth="2.5" />
        </svg>
        <span>{l.name}</span>
        <b className={l.values[index] == null ? 'hm-muted' : ''}>{l.text}</b>
      </div>)}
    </div>
    <div ref={box} className="hm-plot" role="slider" aria-label={plot.title + '，方向键查看各时刻'}
      aria-valuemin={0} aria-valuemax={count - 1} aria-valuenow={Math.max(0, index)} aria-valuetext={description}
      tabIndex={empty ? -1 : 0} onPointerDown={read} onPointerMove={read}
      onPointerLeave={(e) => { if (e.pointerType !== 'touch') onCursor() }}
      onFocus={() => { if (!focus) onCursor(timeAt(index < 0 ? count - 1 : index)) }}
      onBlur={() => onCursor()} onKeyDown={inspect}>
      <svg width="100%" height={height + 42} aria-hidden="true">
        {bands.map(({ start, end }) => {
          const half = count > 1 ? inner / (count - 1) / 2 : inner / 2
          const a = Math.max(left, x(start) - half), b = Math.min(left + inner, x(end) + half)
          return <rect key={start} x={a} y={10} width={Math.max(2, b - a)} height={height} fill="var(--hm-rose)" opacity=".15" />
        })}
        {ticks.map((label, i) => <g key={i} transform={'translate(0,' + (10 + height * i / 4) + ')'}>
          <text x={left - 9} y={4} textAnchor="end">{label}</text>
          <line x1={left} x2={left + inner} stroke="var(--hm-grid)" strokeDasharray={i === 4 ? undefined : '3 3'} />
        </g>)}
        {labels.map(({ index: i, text }) => <text key={i} x={x(i)} y={height + 32}
          textAnchor={count === 1 ? 'middle' : !i ? 'start' : i === count - 1 ? 'end' : 'middle'}>
          {text}
        </text>)}
        {focus && <line x1={x(index)} x2={x(index)} y1={6} y2={height + 14} stroke="var(--hm-muted)" strokeDasharray="3 3" />}
        {paths.map(({ path, dots }, i) => {
          const { color, values } = plot.lines[i]
          const v = values[index]
          return <g key={i} fill={ink(color)}>
            <path d={path} fill="none" stroke={ink(color)} strokeWidth="2" strokeLinejoin="round" strokeDasharray={dash[i]} />
            {dots.map((j) => <circle key={j} cx={x(j)} cy={y(values[j]!)} r="2.5" />)}
            {v != null && <circle cx={x(index)} cy={y(v)} r={focus ? 4.5 : 3} stroke="var(--hm-surface)" strokeWidth="1.5" />}
          </g>
        })}
      </svg>
      {empty && <div className="hm-no-points"><span>{plot.empty}</span></div>}
    </div>
  </Card>
}

export default function HistoryCharts({ grid, transport }: { grid: Timeline; transport?: string }) {
  const [cursor, setCursor] = useState<number>()
  const { link, host, nodeOutages, routeOutages } = useMemo(() => historyPlots(grid, transport), [grid, transport])
  const chart = (bands: Outage[]) => (plot: Plot) =>
    <HistoryChart key={plot.title} plot={plot} grid={grid} cursor={cursor} onCursor={setCursor} bands={bands} />
  return <>
    {link.length > 0 && <div className="hm-link">{link.map(chart(routeOutages))}</div>}
    <div className="hm-host">{host.map(chart(nodeOutages))}</div>
  </>
}
