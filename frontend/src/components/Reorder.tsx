import { Button, Space } from 'antd'
import { ArrowDownOutlined, ArrowUpOutlined, HolderOutlined } from '@ant-design/icons'

interface Props<T> {
  name: string
  rows: T[]
  row: T
  onMove: (next: T[]) => void
}

// 拖拽和按钮使用同一套排序逻辑。触屏和键盘可使用上移、下移。
export function Reorder<T>({ name, rows, row, onMove }: Props<T>) {
  const index = rows.indexOf(row)
  const mime = 'application/x-panel-' + name
  const move = (from: number, to: number) => {
    if (!Number.isInteger(from) || from === to || Math.min(from, to) < 0 || Math.max(from, to) >= rows.length) return
    const next = [...rows]
    next.splice(to, 0, next.splice(from, 1)[0])
    onMove(next)
  }
  return (
    <span
      onDragOver={(e) => { if (e.dataTransfer.types.includes(mime)) e.preventDefault() }}
      onDrop={(e) => {
        const source = e.dataTransfer.getData(mime)
        if (source) { e.preventDefault(); move(Number(source), index) }
      }}
    >
      <Space size={2}>
        <span draggable title="拖到其他行的排序栏" style={{ cursor: 'grab', padding: 5 }} onDragStart={(e) => {
          e.dataTransfer.effectAllowed = 'move'
          e.dataTransfer.setData(mime, String(index))
        }}><HolderOutlined /></span>
        <Button type="text" size="small" aria-label="上移" icon={<ArrowUpOutlined />} disabled={index <= 0} onClick={() => move(index, index - 1)} />
        <Button type="text" size="small" aria-label="下移" icon={<ArrowDownOutlined />} disabled={index === rows.length - 1} onClick={() => move(index, index + 1)} />
      </Space>
    </span>
  )
}
