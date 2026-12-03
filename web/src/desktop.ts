import { shallowReactive, watch, type Ref } from 'vue'
import type { Router } from 'vue-router'
import { useTheme } from './theme'

declare global {
  interface Window {
    _wails?: {
      invoke?: (message: string) => void
      setResizable?: (resizable: boolean) => void
      environment?: { OS?: string; Debug?: boolean }
    }
    chrome?: { webview?: { postMessage: (message: string) => void } }
  }
}

// readPlatform 返回桌面窗口传入的平台：首次加载取地址栏参数并保存到会话，切换页面清除参数后从会话读取
function readPlatform(): string {
  const query = new URLSearchParams(window.location.search)
  if (query.get('shell') === 'desktop') {
    const platform = query.get('platform') ?? ''
    window.sessionStorage.setItem('desktop_platform', platform)
    return platform
  }
  return window.sessionStorage.getItem('desktop_platform') ?? ''
}

// desktopPlatform 为桌面窗口的操作系统，在浏览器中为空
export const desktopPlatform = readPlatform()

// filterContextMenu 沿用 Wails 运行时在生产环境的右键菜单策略：可编辑元素、选中文字与可输入的输入框显示系统菜单，其余屏蔽
function filterContextMenu(event: MouseEvent): void {
  if (window._wails?.environment?.Debug) return
  const target = event.target
  if (!(target instanceof Element)) {
    event.preventDefault()
    return
  }
  if (target instanceof HTMLElement && target.isContentEditable) return
  const selection = window.getSelection()
  const hasSelection = selection !== null && selection.toString().length > 0
  if (selection !== null && hasSelection) {
    for (let index = 0; index < selection.rangeCount; index++) {
      for (const rect of selection.getRangeAt(index).getClientRects()) {
        if (document.elementFromPoint(rect.left, rect.top) === target) return
      }
    }
  }
  if (target instanceof HTMLInputElement || target instanceof HTMLTextAreaElement) {
    if (hasSelection || (!target.readOnly && !target.disabled)) return
  }
  event.preventDefault()
}

// trackNonClientRegions 向桌面壳上报带 data-wails-region 的标题栏与窗口按钮在窗口中的物理像素矩形，窗口、缩放比例或这些元素的尺寸变化时重新上报
function trackNonClientRegions(invoke: (message: string) => void): void {
  let pending = false
  let reported = ''
  const update = (): void => {
    pending = false
    const scale = window.devicePixelRatio
    const regions = [...document.querySelectorAll<HTMLElement>('[data-wails-region]')].flatMap(
      (element) => {
        const rect = element.getBoundingClientRect()
        if (rect.width === 0 || rect.height === 0) return []
        return [
          {
            kind: element.dataset.wailsRegion,
            left: Math.floor(rect.left * scale),
            top: Math.floor(rect.top * scale),
            right: Math.ceil(rect.right * scale),
            bottom: Math.ceil(rect.bottom * scale),
          },
        ]
      },
    )
    const payload = JSON.stringify({ version: 1, regions })
    if (payload === reported) return
    reported = payload
    invoke(`wails:non-client-region:${payload}`)
  }
  const schedule = (): void => {
    if (pending) return
    pending = true
    requestAnimationFrame(update)
  }
  const watchPixelRatio = (): void => {
    window.matchMedia(`(resolution: ${window.devicePixelRatio}dppx)`).addEventListener(
      'change',
      () => {
        watchPixelRatio()
        schedule()
      },
      { once: true },
    )
  }
  const resizeObserver = new ResizeObserver(schedule)
  for (const element of document.querySelectorAll('[data-wails-region]'))
    resizeObserver.observe(element)
  window.addEventListener('resize', schedule)
  watchPixelRatio()
  schedule()
}

// startWindowsDesktop 承担 Wails 运行时在 Windows 合成托管窗口中的工作：拖动与缩放由系统命中测试处理，页面上报标题栏与窗口按钮的区域、屏蔽默认右键菜单，并通知桌面壳页面就绪
function startWindowsDesktop(): void {
  const boot = (): void => {
    const webview = window.chrome!.webview!
    const wails = window._wails!
    wails.invoke = webview.postMessage.bind(webview)
    wails.setResizable = () => {}
    window.addEventListener('contextmenu', filterContextMenu)
    trackNonClientRegions(wails.invoke)
    wails.invoke('wails:runtime:ready')
  }
  if (window._wails?.environment?.OS === undefined) {
    window.addEventListener('wails:runtime-config-ready', boot, { once: true })
  } else {
    boot()
  }
}

// sendDesktop 经 Wails 注入的 postMessage 向桌面壳发送窗口操作，注入完成前的消息在注入后发送
export function sendDesktop(command: string): void {
  const send = (): boolean => {
    const invoke = window._wails?.invoke
    if (invoke === undefined) return false
    invoke(`aistudio2api:${command}`)
    return true
  }
  if (!send()) window.addEventListener('wails:runtime-config-ready', send, { once: true })
}

// openExternal 把新窗口打开的链接交给系统浏览器，桌面窗口本身只显示管理页面
function openExternal(event: MouseEvent): void {
  const link = (event.target as Element).closest('a[target="_blank"]')
  if (!(link instanceof HTMLAnchorElement)) return
  event.preventDefault()
  sendDesktop(`open:${link.href}`)
}

// blockDrop 取消页面没有处理的拖放，拖入的链接与文件不会让桌面窗口离开管理页面
function blockDrop(event: DragEvent): void {
  if (event.defaultPrevented) return
  event.preventDefault()
  if (event.type === 'dragover' && event.dataTransfer) event.dataTransfer.dropEffect = 'none'
}

// keepers 是关闭窗口时需要保留页面的条件：进行中的生成、保存与未保存的内容
const keepers = shallowReactive(new Set<() => boolean>())

// keepPage 登记关闭窗口时需要保留页面的条件，返回撤销登记的函数
export function keepPage(condition: () => boolean): () => void {
  keepers.add(condition)
  return () => keepers.delete(condition)
}

// startDesktop 在 macOS 与 Linux 窗口中加载 Wails 运行时的拖动与缩放处理，Windows 窗口由 startWindowsDesktop 承担，外部链接用系统浏览器打开，页面没有处理的拖放被取消，界面语言与配色同步到托盘菜单，当前路由与是否需要保留页面同步到桌面壳
export function startDesktop(locale: Readonly<Ref<string>>, router: Router): void {
  if (desktopPlatform === '') return
  if (desktopPlatform === 'windows') startWindowsDesktop()
  else void import('@wailsio/runtime')
  document.addEventListener('click', openExternal, true)
  window.addEventListener('dragover', blockDrop)
  window.addEventListener('drop', blockDrop)
  watch(locale, (value) => sendDesktop(`locale:${value}`), { immediate: true })
  watch(useTheme().theme, (value) => sendDesktop(`theme:${value}`), { immediate: true })
  watch(
    () => [...keepers].some((keep) => keep()),
    (busy) => sendDesktop(`busy:${busy ? 1 : 0}`),
    { immediate: true },
  )
  watch(
    () => router.currentRoute.value.fullPath,
    (path) => sendDesktop(`route:${path}`),
    { immediate: true },
  )
}
