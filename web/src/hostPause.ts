import { ref } from 'vue'
import { appURL } from '@/base'

// checkInterval 是两次检查的间隔，replyTimeout 是等待服务回应的时限，单位毫秒
const checkInterval = 3000
const replyTimeout = 4000

// hostPaused 表示手机系统暂停了 Termux：服务能连上但没有回应
export const hostPaused = ref(false)

// watchHostPause 在页面经本机地址打开时定时检查手机上的服务有没有回应，返回停止检查的函数
// 约束：页面不可见时不检查；浏览器对每个主机名最多开 6 条连接，检查经本机的另一个名称发出，不与页面自己的请求排队
export function watchHostPause(): () => void {
  if (!['127.0.0.1', 'localhost', '[::1]'].includes(window.location.hostname)) return () => {}
  const health = new URL(appURL('/health'), window.location.href)
  health.hostname = health.hostname === 'localhost' ? '127.0.0.1' : 'localhost'
  let round = 0
  let timer = 0
  const check = async (current: number): Promise<void> => {
    const paused = await fetch(health, {
      mode: 'no-cors',
      cache: 'no-store',
      signal: AbortSignal.timeout(replyTimeout),
    }).then(
      () => false,
      (error: Error) => error.name === 'TimeoutError',
    )
    if (current !== round) return
    hostPaused.value = paused
    timer = window.setTimeout(check, checkInterval, current)
  }
  const restart = (): void => {
    window.clearTimeout(timer)
    round++
    if (document.visibilityState === 'visible') void check(round)
  }
  document.addEventListener('visibilitychange', restart)
  restart()
  return () => {
    document.removeEventListener('visibilitychange', restart)
    window.clearTimeout(timer)
    round++
    hostPaused.value = false
  }
}
