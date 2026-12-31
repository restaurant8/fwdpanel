import { useCallback, useEffect, useRef, useState } from 'react'
import { api } from '../../api'
import { errMsg } from '../../util'
import type { RouteSnapshot } from './routeMetrics'

export function useRouteSnapshot() {
  const [snapshot, setSnapshot] = useState<RouteSnapshot>()
  const [auto, setAuto] = useState(true)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const [now, setNow] = useState(0)
  const request = useRef<AbortController>()
  const received = useRef(0)
  const refresh = useCallback(async () => {
    if (request.current) return
    const controller = request.current = new AbortController()
    const timeout = setTimeout(() => controller.abort(), 12000)
    setLoading(true)
    try {
      const data = await api<RouteSnapshot>('GET', '/admin/routes', undefined, controller.signal)
      if (controller !== request.current) return
      if (!data?.now || !Array.isArray(data.sources) || !data.sources.every((s) => Array.isArray(s?.routes))) {
        throw new Error('无法识别上报数据，请检查面板版本。')
      }
      received.current = Date.now()
      setNow(data.now)
      setSnapshot(data)
      setError('')
    } catch (e) {
      if (controller === request.current) setError(controller.signal.aborted ? '请求超时' : errMsg(e))
    } finally {
      clearTimeout(timeout)
      if (controller === request.current) {
        request.current = undefined
        setLoading(false)
      }
    }
  }, [])

  useEffect(() => {
    void refresh()
    return () => {
      request.current?.abort()
      request.current = undefined
    }
  }, [refresh])

  useEffect(() => {
    if (!auto) return
    const visibleRefresh = () => { if (!document.hidden) void refresh() }
    const timer = setInterval(visibleRefresh, 5000)
    document.addEventListener('visibilitychange', visibleRefresh)
    return () => {
      clearInterval(timer)
      document.removeEventListener('visibilitychange', visibleRefresh)
    }
  }, [auto, refresh])

  useEffect(() => {
    if (!snapshot) return
    // 使用面板时间为基准，浏览器与服务器时区或时钟不同也能显示重试倒计时。
    const timer = setInterval(() => setNow(snapshot.now + Math.max(0, Math.floor((Date.now() - received.current) / 1000))), 1000)
    return () => clearInterval(timer)
  }, [snapshot])

  return { snapshot, now, error, loading, auto, setAuto, refresh }
}
