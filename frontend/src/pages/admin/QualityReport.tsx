import { useState } from 'react'
import { Link } from 'react-router-dom'
import { Alert, App, Button, Card, DatePicker, Skeleton, Tag } from 'antd'
import { AreaChartOutlined, DownloadOutlined, ReloadOutlined } from '@ant-design/icons'
import dayjs from 'dayjs'
import { apiResponse } from '../../api'
import { errMsg } from '../../util'
import { historyLink, timeLabel } from './historyMetrics'
import { DailyReport, readReport, reportPath, reportWindow } from './operationsMetrics'
import OperationTable, { measurement } from './OperationTable'
import { useHistoryRequest } from './useHistory'

function Download({ date }: { date?: string }) {
  const { message } = App.useApp()
  const [busy, setBusy] = useState(false)
  const download = async () => {
    if (!date || busy) return
    setBusy(true)
    const controller = new AbortController()
    const timer = setTimeout(() => controller.abort(), 30000)
    try {
      const res = await apiResponse('GET', reportPath(date, true), undefined, controller.signal)
      if (!/^text\/csv(?:;|$)/i.test(res.headers.get('Content-Type') ?? '')) throw new Error('未收到 CSV 文件，请检查面板版本。')
      const file = await res.blob()
      if (!file.size) throw new Error('收到的日报文件为空，请重试。')
      const link = document.createElement('a')
      link.href = URL.createObjectURL(file)
      link.download = 'quality-' + date + '.csv'
      document.body.append(link)
      link.click()
      link.remove()
      setTimeout(() => URL.revokeObjectURL(link.href), 1000)
    } catch (e) {
      message.error(controller.signal.aborted ? '导出超时，请稍后重试。' : errMsg(e))
    } finally {
      clearTimeout(timer)
      setBusy(false)
    }
  }
  return <Button disabled={!date} loading={busy} icon={<DownloadOutlined />} onClick={download}>导出 CSV</Button>
}

function ReportRows({ data }: { data: DailyReport }) {
  const period = reportWindow(data)
  return <OperationTable name="质量日报" rows={data.nodes} rowKey={(n) => n.node_id} size={10}
    empty="当日没有可见节点" columns={[
      { title: '节点 / 设备组', width: '21%', render: (n) => <>
        <strong>{n.node_name || '节点'} #{n.node_id}</strong>
        <small>{n.group_name} #{n.group_id}</small>
        <div className="op-links">
          {period && <Link to={historyLink(n.node_id, undefined, period)}><AreaChartOutlined /> 当日曲线</Link>}
          <Link to={'/admin/services?node_id=' + n.node_id}>节点管理</Link>
        </div>
      </> },
      { title: '采样在线率', render: (n) => <>
        <strong>{measurement(n.online_pct, '%')}</strong>
        <small>覆盖 {measurement(n.coverage_pct, '%')}</small>
        <small>离线 {measurement(n.offline_sec, ' 秒')}</small>
      </> },
      { title: '线路健康分', render: (n) => <>
        <strong>{measurement(n.score)}</strong>
        <small>延迟 {measurement(n.latency_ms, ' ms')}</small>
        <small>抖动 {measurement(n.jitter_ms, ' ms')}</small>
      </> },
      { title: '握手失败率', render: (n) => <>
        <strong>{measurement(n.failure_pct, '%')}</strong>
        <small>UDP 丢包 {measurement(n.loss_pct, '%')}</small>
      </> },
      { title: '故障次数', render: (n) => <>
        <strong>{n.incidents}</strong>
        <small>节点 {n.node_incidents} · 线路 {n.route_incidents}</small>
      </> },
      { title: '降权 / 恢复完成', render: (n) => <strong>{n.actions} / {n.recoveries}</strong> },
    ]} />
}

export default function QualityReport() {
  const [date, setDate] = useState<string>()
  // 默认日期由面板决定。日报按需刷新，页面的五秒轮询只读取线路状态和动作。
  const { data, loading, error, refresh } = useHistoryRequest(reportPath(date), readReport, false, 0)
  const selected = date || data?.date
  return <Card className="op-card">
    <div className="op-head">
      <div className="rh-heading">
        <div className="rh-inline">
          <h3>质量日报</h3>
          {data && <Tag color={data.in_progress ? 'processing' : 'default'}>{data.in_progress ? '进行中' : '已结束'}</Tag>}
        </div>
        <div className="rh-controls">
          <DatePicker aria-label="日报日期" placeholder="选择日期" format="YYYY-MM-DD" allowClear={false} showToday={false}
            minDate={data && dayjs(data.min_date)} maxDate={data && dayjs(data.today)}
            value={selected ? dayjs(selected) : null} onChange={(v) => setDate(v?.format('YYYY-MM-DD'))} />
          <Button type="link" disabled={!date} onClick={() => setDate(undefined)}>今天</Button>
          <Button aria-label="刷新日报" icon={<ReloadOutlined spin={loading} />} disabled={loading} onClick={refresh} />
          <Download date={data?.date} />
        </div>
      </div>
      {data && <div className="rh-caption">
        {data.date} · 面板时区 {data.timezone} · 本地时间 {timeLabel(data.generated_at, true, true)} 生成 · 全部可见节点 {data.nodes.length} 个
      </div>}
    </div>
    {error && <Alert showIcon type="error" message={'读取日报失败 · ' + error}
      description={data && '当前显示上次获取的日报。'} action={<Button size="small" onClick={refresh} disabled={loading}>重试</Button>} />}
    {loading && !data && <Skeleton className="op-head" active />}
    {data && <>
      <ReportRows key={data.date} data={data} />
      <div className="rh-note">
        日报按节点统计，不受上方筛选影响。在线率只统计有效状态采样，线路指标取有效样本均值。「—」表示缺少数据。当天数据可手动刷新。
      </div>
    </>}
  </Card>
}
