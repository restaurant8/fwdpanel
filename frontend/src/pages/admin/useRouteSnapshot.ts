import { useCallback, useEffect, useRef, useState } from 'react'
import { api } from '../../api'
import { errMsg } from '../../util'
import type { RouteSnapshot } from './routeMetrics'
import { usePerformanceMode } from './usePerformanceMode'
import { useVisibleInterval } from './useVisibleInterval'

export function useRouteSnapshot() {
  const { intervals } = usePerformanceMode()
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
    if (!document.hidden) void refresh()
    return () => {
      request.current?.abort()
      request.current = undefined
    }
  }, [refresh])

  useVisibleInterval(refresh, auto ? intervals.routes : 0)
  // 按面板时间计算重试倒计时，重新显示时补上隐藏期间经过的时间。
  const tick = useCallback(() => {
    if (snapshot) setNow(snapshot.now + Math.max(0, Math.floor((Date.now() - received.current) / 1000)))
  }, [snapshot])
  useVisibleInterval(tick, snapshot ? 1000 : 0)

  return { snapshot, now, error, loading, auto, setAuto, refresh, interval: intervals.routes }
}
