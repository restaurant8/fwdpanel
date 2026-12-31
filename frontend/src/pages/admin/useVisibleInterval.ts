import { useEffect } from 'react'

// 首次加载由调用方负责。改频率只重排计时器，返回可见页时立即刷新一次。
export function useVisibleInterval(refresh: () => void, interval: number) {
  useEffect(() => {
    if (!interval) return
    let timer: number | undefined
    const schedule = () => {
      window.clearInterval(timer)
      if (!document.hidden) timer = window.setInterval(refresh, interval)
    }
    const visibility = () => {
      schedule()
      if (!document.hidden) refresh()
    }
    schedule()
    document.addEventListener('visibilitychange', visibility)
    return () => {
      window.clearInterval(timer)
      document.removeEventListener('visibilitychange', visibility)
    }
  }, [interval, refresh])
}
