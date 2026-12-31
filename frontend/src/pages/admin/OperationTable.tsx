import { Key, ReactNode, useState } from 'react'
import { Empty, Pagination } from 'antd'
import { formatValue } from './historyMetrics'

export const measurement = (value: number | null, unit = '') => value === null ? '—' : formatValue(value) + unit

interface Column<T> {
  title: string
  width?: string
  render: (item: T) => ReactNode
}

interface Props<T> {
  name: string
  rows: T[]
  rowKey: (item: T) => Key
  columns: Column<T>[]
  empty: ReactNode
  size?: number
}

// 窄屏按同样的列名逐条展示。定时刷新时保留页码，数据减少后回到可用的最后一页。
export default function OperationTable<T>({ name, rows, rowKey, columns, empty, size = 8 }: Props<T>) {
  const [page, setPage] = useState(1)
  if (!rows.length) return <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description={empty} />
  const current = Math.min(page, Math.ceil(rows.length / size))
  return <>
    <table className="op-table" aria-label={name}>
      <thead><tr>{columns.map((c) => <th key={c.title} scope="col" style={{ width: c.width }}>{c.title}</th>)}</tr></thead>
      <tbody>{rows.slice((current - 1) * size, current * size).map((item) => <tr key={rowKey(item)}>
        {columns.map((c) => <td key={c.title}>
          <small className="op-mobile-label" aria-hidden="true">{c.title}</small>
          {c.render(item)}
        </td>)}
      </tr>)}</tbody>
    </table>
    {rows.length > size && <Pagination className="op-pages" responsive showSizeChanger={false} current={current}
      total={rows.length} pageSize={size} onChange={setPage} />}
  </>
}
