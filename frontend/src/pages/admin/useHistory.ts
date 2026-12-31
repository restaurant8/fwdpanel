import { useCallback, useEffect, useRef, useState } from 'react'
import { api } from '../../api'
import { errMsg } from '../../util'
import { alignHistory, Catalog, HistoryData } from './historyMetrics'

export function readCatalog(value: Catalog) {
  if (!value?.now || !Array.isArray(value.nodes) || !Array.isArray(value.routes)
    || !value.nodes.every((n) => n?.id > 0) || !value.routes.every((r) => r?.source_id > 0
      && r.group_id > 0 && r.target_id >= 0 && ['udp', 'tcp'].includes(r.transport))) {
    throw new Error('无法读取监控目录，请检查面板版本。')
  }
  return value
}

export function readHistory(value: HistoryData, path: string) {
  const id = Number(new URLSearchParams(path.split('?')[1]).get('node_id'))
  if (!value?.now || value.node_id !== id || !Array.isArray(value.nodes) || !Array.isArray(value.routes)) {
    throw new Error('历史数据与当前节点不匹配。')
  }
  return { ...value, grid: alignHistory(value) }
}

interface Result<T> { path: string; data?: T; loading: boolean; error?: string }

// 同一查询刷新失败时保留上一次结果。切换时立即隐藏旧查询，防止图表和对象错位。
export function useHistoryRequest<T, R>(path: string, read: (value: T, path: string) => R, auto: boolean, interval: number) {
  const [result, setResult] = useState<Result<R>>({ path: '', loading: false })
  const request = useRef<AbortController>()
  const refresh = useCallback(async () => {
    if (!path || request.current) return
    const controller = request.current = new AbortController()
    const timeout = setTimeout(() => controller.abort(), 12000)
    setResult((old) => ({ ...(old.path === path ? old : {}), path, loading: true }))
    try {
      const response = await api<T>('GET', path, undefined, controller.signal)
      if (controller !== request.current) return
      setResult({ path, loading: false, data: read(response, path) })
    } catch (e) {
      if (controller === request.current) {
        const error = controller.signal.aborted ? '请求超时' : errMsg(e)
        setResult((old) => ({ ...old, loading: false, error }))
      }
    } finally {
      clearTimeout(timeout)
      if (controller === request.current) request.current = undefined
    }
  }, [path, read])
  useEffect(() => {
    void refresh()
    return () => {
      request.current?.abort()
      request.current = undefined
    }
  }, [refresh])
  useEffect(() => {
    if (!auto || !path) return
    const visible = () => { if (!document.hidden) void refresh() }
    const timer = setInterval(visible, interval)
    document.addEventListener('visibilitychange', visible)
    return () => {
      clearInterval(timer)
      document.removeEventListener('visibilitychange', visible)
    }
  }, [auto, path, interval, refresh])
  const current: Result<R> = path && result.path === path ? result : { path, loading: !!path }
  // 保存配置后不能复用尚未返回的旧快照。
  const reload = () => {
    request.current?.abort()
    request.current = undefined
    void refresh()
  }
  return { ...current, refresh, reload }
}
