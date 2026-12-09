// warmupPausedUntil 记录用户输入或导航后暂停后台预热的截止时间戳（ms）
let warmupPausedUntil = 0

// pauseWarmup 在用户输入或路由切换后短暂暂停后台预热，避免与当前交互竞争主线程或 GPU 队列
export function pauseWarmup(durationMs = 450): void {
  const until = performance.now() + durationMs
  if (until > warmupPausedUntil) warmupPausedUntil = until
}

// 捕获阶段监听任意指针按下与按键，在点击处理函数运行前立即让出后台预热
if (typeof window !== 'undefined') {
  const yieldOnInput = () => pauseWarmup(450)
  window.addEventListener('pointerdown', yieldOnInput, { capture: true, passive: true })
  window.addEventListener('keydown', yieldOnInput, { capture: true, passive: true })
}

// hasPendingInput 检测浏览器是否有待处理的用户输入
function hasPendingInput(): boolean {
  const sched = (navigator as Navigator & { scheduling?: { isInputPending?: () => boolean } })
    .scheduling
  return typeof sched?.isInputPending === 'function' && sched.isInputPending()
}

// whenVisible 在页面可见时执行任务；标签页位于后台时推迟到切回前台后再执行
export function whenVisible(task: () => void): () => void {
  if (!document.hidden) {
    task()
    return () => undefined
  }
  const onChange = () => {
    if (document.hidden) return
    document.removeEventListener('visibilitychange', onChange)
    task()
  }
  document.addEventListener('visibilitychange', onChange)
  return () => document.removeEventListener('visibilitychange', onChange)
}

// scheduleIdle 在页面可见、无待处理输入且有空闲预算时执行单片预热任务，超时兜底时不抢占用户输入
export function scheduleIdle(task: () => void, timeout = 1200): () => void {
  let cancelled = false
  let cancelVisible: (() => void) | undefined
  let cancelHandle: (() => void) | undefined
  const deadlineAt = performance.now() + timeout

  const arm = (delay = 0) => {
    if (cancelled) return
    const run = () => {
      cancelVisible = whenVisible(() => {
        if (cancelled) return
        if (typeof window.requestIdleCallback === 'function') {
          const remaining = Math.max(50, Math.ceil(deadlineAt - performance.now()))
          const id = window.requestIdleCallback(
            (deadline) => {
              if (cancelled) return
              if (document.hidden) {
                arm()
                return
              }
              const wait = warmupPausedUntil - performance.now()
              if (wait > 0) {
                arm(Math.ceil(wait))
                return
              }
              // 高刷屏单帧不足 8.4 ms，保留 >= 2 ms 预算即可在当前空闲片安全启动轻量预热，避免无限饿死
              if (hasPendingInput() || (!deadline.didTimeout && deadline.timeRemaining() < 2)) {
                arm(16)
                return
              }
              task()
            },
            { timeout: remaining },
          )
          cancelHandle = () => window.cancelIdleCallback(id)
        } else {
          const id = window.setTimeout(() => {
            if (cancelled) return
            if (document.hidden) arm()
            else task()
          }, 80)
          cancelHandle = () => window.clearTimeout(id)
        }
      })
    }
    if (delay > 0) {
      const id = window.setTimeout(run, delay)
      cancelHandle = () => window.clearTimeout(id)
    } else {
      run()
    }
  }

  arm()
  return () => {
    cancelled = true
    cancelVisible?.()
    cancelHandle?.()
  }
}

// schedulePrefetchQueue 在页面可见的空闲时段逐个预取分块，用户输入时自动让出
export function schedulePrefetchQueue(
  tasks: (() => Promise<unknown>)[],
  options: { initialDelay?: number; stepDelay?: number; idleTimeout?: number } = {},
): () => void {
  const { initialDelay = 200, stepDelay = 80, idleTimeout = 160 } = options
  let cancelled = false
  let timer = 0
  let cancelIdle: (() => void) | undefined
  let index = 0

  const scheduleNext = (delay: number) => {
    if (cancelled || index >= tasks.length) return
    window.clearTimeout(timer)
    cancelIdle?.()
    timer = window.setTimeout(() => {
      if (cancelled || index >= tasks.length) return
      cancelIdle = scheduleIdle(step, idleTimeout)
    }, delay)
  }

  const step = () => {
    if (cancelled || index >= tasks.length) return
    const wait = warmupPausedUntil - performance.now()
    if (wait > 0) {
      scheduleNext(Math.ceil(wait))
      return
    }
    const current = tasks[index++]!
    void current()
      .catch(() => undefined)
      .finally(() => {
        if (!cancelled && index < tasks.length) scheduleNext(stepDelay)
      })
  }

  scheduleNext(initialDelay)
  return () => {
    cancelled = true
    window.clearTimeout(timer)
    cancelIdle?.()
  }
}

let studioFontsWarmed = false

// warmStudioFonts 在试用页字体规则就绪后的可见时段预载标题与等宽字体并预栅格常用字形
export function warmStudioFonts(): void {
  if (studioFontsWarmed) return
  studioFontsWarmed = true

  whenVisible(() => {
    void Promise.all([
      document.fonts.load('400 1em "Inter Tight Variable"'),
      document.fonts.load('700 1em "Inter Tight Variable"'),
      document.fonts.load('400 1em "Google Sans Code Variable"'),
    ])
      .then(() => {
        if (!document.body || document.hidden) return
        const probe = document.createElement('div')
        probe.setAttribute('aria-hidden', 'true')
        probe.style.cssText =
          'position:fixed;top:0;left:0;opacity:0.002;pointer-events:none;contain:strict;font-size:14px;z-index:1'
        probe.innerHTML =
          '<span style="font-family:\'Inter Tight Variable\',sans-serif;font-weight:700">Gemini 4 H C Ne Ar</span>' +
          '<span style="font-family:\'Google Sans Code Variable\',monospace;font-weight:400">gemini-4-hydrogen</span>'
        document.body.appendChild(probe)
        requestAnimationFrame(() => {
          requestAnimationFrame(() => probe.remove())
        })
      })
      .catch(() => {
        studioFontsWarmed = false
      })
  })
}
