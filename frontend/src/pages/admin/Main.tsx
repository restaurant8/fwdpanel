import { Alert, Button, Card, Col, Row, Skeleton, Space, Statistic, Typography } from 'antd'
import { GIB } from '../../util'
import VersionCard from './VersionCard'
import { useHistoryRequest } from './useHistory'
import { usePerformanceMode } from './usePerformanceMode'

interface Rank { name: string; bytes: number }
interface Stats {
  traffic_queue: { enabled: boolean; pending: number; active: number; failed: number }
  users: number; today_bytes: number; yesterday_bytes: number
  recharge_today: number; recharge_yesterday: number; recharge_month: number; recharge_last_month: number
  user_rank_today: Rank[]; user_rank_yesterday: Rank[]; node_rank_today: Rank[]; node_rank_yesterday: Rank[]
}

const colors = ['#5b8ff9', '#5ad8a6', '#5d7092', '#f6bd16', '#e8684a', '#6dc8ec', '#9270ca', '#ff9d4d', '#269a99', '#ff99c3']

// 横向条形图：每行一个名字，带 0 到最大值的刻度
function RankChart({ rows }: { rows: Rank[] }) {
  if (!rows.length) return null
  const gb = rows.map((r) => r.bytes / GIB)
  const rawMax = Math.max(...gb, 0.001)
  const step = Math.pow(10, Math.floor(Math.log10(rawMax))) * (rawMax / Math.pow(10, Math.floor(Math.log10(rawMax))) > 5 ? 1 : 0.5)
  const max = Math.ceil(rawMax / step) * step
  const ticks = Array.from({ length: Math.round(max / step) + 1 }, (_, i) => +(i * step).toFixed(6))
  return (
    <div style={{ display: 'grid', gridTemplateColumns: 'max-content 1fr', columnGap: 8, fontSize: 12, color: '#888' }}>
      {rows.map((r, i) => (
        <div key={r.name} style={{ display: 'contents' }}>
          <div style={{ alignSelf: 'center', textAlign: 'right' }}>{r.name}</div>
          <div style={{ borderLeft: '1px solid #ccc', padding: '3px 0' }}>
            <div title={`${gb[i].toFixed(2)} GB`} style={{ height: rows.length > 1 ? 38 : 48, width: `${(gb[i] / max) * 100}%`, background: colors[i % colors.length] }} />
          </div>
        </div>
      ))}
      <div />
      <div style={{ position: 'relative', height: 22, borderTop: '1px solid #ccc' }}>
        {ticks.map((t) => (
          <span key={t} style={{ position: 'absolute', left: `${(t / max) * 100}%`, transform: 'translateX(-50%)', top: 4 }}>{t}</span>
        ))}
      </div>
      <div />
      <div style={{ textAlign: 'center', color: '#555', marginTop: 4 }}>流量 (GB)</div>
    </div>
  )
}

function readStats(stats: Stats) {
  const queue = stats?.traffic_queue
  if (!queue || typeof queue.enabled !== 'boolean'
    || (queue.enabled && ![queue.active, queue.pending, queue.failed].every(Number.isFinite))
    || ![stats.users, stats.today_bytes, stats.yesterday_bytes,
      stats.recharge_today, stats.recharge_yesterday, stats.recharge_month, stats.recharge_last_month].every(Number.isFinite)
    || ![stats.user_rank_today, stats.user_rank_yesterday, stats.node_rank_today, stats.node_rank_yesterday].every((rows) =>
      Array.isArray(rows) && rows.every((r) => typeof r?.name === 'string' && Number.isFinite(r?.bytes)))) {
    throw new Error('统计数据不完整，请刷新重试')
  }
  return stats
}

export default function AdminMain() {
  const { mode, intervals } = usePerformanceMode()
  const { data: s, error, loading, refresh } = useHistoryRequest('/admin/stats', readStats, true, intervals.dashboard)
  const stat = (title: string, value: string | number, suffix?: string) => (
    <Col xs={24} md={12}>
      <Card styles={{body:{paddingBlock:23}}}><Statistic title={title} value={value} suffix={suffix} /></Card>
    </Col>
  )
  const gib = (n: number) => (n / GIB).toFixed(2)
  const chart = (title: string, rows: Rank[]) => (
    <Col xs={24} md={12}>
      <Card title={title} styles={{body: rows.length ? undefined : {paddingBlock:14}}}><RankChart rows={rows} /></Card>
    </Col>
  )
  return (
    <>
      <Card title="数据一览" extra={<Space wrap size={4}>
        <Typography.Text type="secondary">每 {intervals.dashboard / 1000} 秒刷新</Typography.Text>
        <Button size="small" type="link" href="#/admin/settings">{!mode ? '运行模式' : mode === 'light' ? '轻量模式' : '高性能模式'}</Button>
      </Space>}>
        {error && <Alert showIcon type="error" style={{ marginBottom: 12 }} message={'统计刷新失败 · ' + error}
          description={s ? '下方保留上一次成功加载的统计。' : '暂时无法显示统计数据。'}
          action={<Button size="small" onClick={refresh} disabled={loading}>重试</Button>} />}
        {!s && loading && <Skeleton active />}
        {s && <Row gutter={[16, 16]}>
          {stat('今日充值', s.recharge_today.toFixed(2), 'CNY')}
          {stat('昨日充值', s.recharge_yesterday.toFixed(2), 'CNY')}
          {stat('本月充值', s.recharge_month.toFixed(2), 'CNY')}
          {stat('上月充值', s.recharge_last_month.toFixed(2), 'CNY')}
          {stat('今日单向流量', gib(s.today_bytes), 'GiB')}
          {stat('昨日单向流量', gib(s.yesterday_bytes), 'GiB')}
          {stat('总用户', s.users)}
          {stat('队列情况', s.traffic_queue.enabled ? `待写入 ${s.traffic_queue.pending} · 处理中 ${s.traffic_queue.active} · 失败 ${s.traffic_queue.failed}` : '同步写入')}
        </Row>}
      </Card>
      {s && <Row gutter={[16, 16]}>
        {chart('今日用户流量排行', s.user_rank_today)}
        {chart('昨日用户流量排行', s.user_rank_yesterday)}
        {chart('今日节点流量排行', s.node_rank_today)}
        {chart('昨日节点流量排行', s.node_rank_yesterday)}
      </Row>}
      <VersionCard />
    </>
  )
}
