import { useEffect, useState } from 'react'
import { api } from '../../api'
import { useHistoryRequest } from './useHistory'

export const refreshIntervals = {
  performance: { dashboard: 10000, routes: 5000, history: 10000 },
  light: { dashboard: 30000, routes: 15000, history: 30000 },
}
export type PerformanceMode = keyof typeof refreshIntervals
const endpoint = '/admin/performance'
const changedKey = 'panel_performance_changed'

function readMode(value: { mode?: unknown }): PerformanceMode {
  if (value?.mode !== 'light' && value?.mode !== 'performance') throw new Error('无法识别运行模式，请检查面板版本。')
  return value.mode
}

// 仅在使用运行模式的管理页挂载。跨标签页只发送变更通知，实际模式始终取自面板。
export function usePerformanceMode() {
  const [saving, setSaving] = useState(false)
  const { data: mode, loading, error, reload, accept } = useHistoryRequest(endpoint, readMode, !saving, 60000)
  useEffect(() => {
    if (saving) return
    const changed = (event: StorageEvent) => {
      if (event.key === changedKey && !document.hidden) reload()
    }
    window.addEventListener('storage', changed)
    return () => window.removeEventListener('storage', changed)
  }, [reload, saving])

  const save = async (mode: PerformanceMode) => {
    setSaving(true)
    const controller = new AbortController()
    const timeout = window.setTimeout(() => controller.abort(), 12000)
    try {
      const saved = readMode(await api('PUT', endpoint, { mode }, controller.signal))
      if (saved !== mode) throw new Error('返回的运行模式与所选模式不一致。')
      accept(saved)
      try { localStorage.setItem(changedKey, String(Date.now())) }
      catch { /* 禁用本地存储时，其他管理页仍会定期核对模式。 */ }
    } catch (e) {
      // 写入超时也可能已经生效，重新读取确认，不自动重试写入。
      reload()
      throw controller.signal.aborted ? new Error('保存超时，请核对当前运行模式。') : e
    } finally {
      window.clearTimeout(timeout)
      setSaving(false)
    }
  }
  return { mode, intervals: refreshIntervals[mode ?? 'performance'], loading, saving, error, reload, save }
}
