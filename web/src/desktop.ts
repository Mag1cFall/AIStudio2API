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
    __aistudioDropBegin?: (batch: number, x: number, y: number) => void
    __aistudioDropFile?: (batch: number, name: string, type: string) => void
    __aistudioDropChunk?: (batch: number, base64: string) => void
    __aistudioDropAbort?: (batch: number) => void
    __aistudioDropEnd?: (batch: number) => void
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

interface PendingDropFile {
  name: string
  type: string
  chunks: Uint8Array<ArrayBuffer>[]
}

interface PendingDropBatch {
  x: number
  y: number
  files: PendingDropFile[]
}

// installNativeDropBridge 接收 macOS 与 Linux 桌面壳经 ExecJS 分块送入的拖放文件并合成 drop 事件交给页面已有处理
function installNativeDropBridge(): void {
  const batches = new Map<number, PendingDropBatch>()
  window.__aistudioDropBegin = (batch, x, y) => {
    batches.set(batch, { x, y, files: [] })
  }
  window.__aistudioDropFile = (batch, name, type) => {
    batches.get(batch)?.files.push({ name, type, chunks: [] })
  }
  window.__aistudioDropChunk = (batch, encoded) => {
    const current = batches.get(batch)?.files.at(-1)
    if (!current) return
    const binary = atob(encoded)
    const bytes = new Uint8Array(new ArrayBuffer(binary.length))
    for (let i = 0; i < binary.length; i++) bytes[i] = binary.charCodeAt(i)
    current.chunks.push(bytes)
  }
  window.__aistudioDropAbort = (batch) => {
    batches.delete(batch)
  }
  window.__aistudioDropEnd = (batch) => {
    const pending = batches.get(batch)
    batches.delete(batch)
    if (!pending || pending.files.length === 0) return
    const target = document.elementFromPoint(pending.x, pending.y)
    const host = target?.closest<HTMLElement>('[data-file-drop-target]')
    if (!host) return
    const dt = new DataTransfer()
    for (const file of pending.files) {
      dt.items.add(new File(file.chunks, file.name, { type: file.type }))
    }
    host.dispatchEvent(
      new DragEvent('drop', {
        bubbles: true,
        cancelable: true,
        dataTransfer: dt,
        clientX: pending.x,
        clientY: pending.y,
      }),
    )
  }
}

// keepers 是关闭窗口时需要保留页面的条件：进行中的生成、保存与未保存的内容
const keepers = shallowReactive(new Set<() => boolean>())

// keepPage 登记关闭窗口时需要保留页面的条件，返回撤销登记的函数
export function keepPage(condition: () => boolean): () => void {
  keepers.add(condition)
  return () => keepers.delete(condition)
}

// startDesktop 初始化桌面壳集成：macOS/Linux 按需加载 Wails 运行时，Windows 走 startWindowsDesktop
// 同时拦截新窗外链与未处理拖放，并将语言、配色、忙碌状态与当前路由同步给桌面壳
export function startDesktop(locale: Readonly<Ref<string>>, router: Router): void {
  if (desktopPlatform === '') return
  if (desktopPlatform === 'windows') startWindowsDesktop()
  else {
    installNativeDropBridge()
    void import('@wailsio/runtime').then((wails) => {
      // Wails Window.FilesDropped 的方法编号固定为 50（messageprocessor_window.go）；管理页由本机 HTTP 服务托管，改经原生 postMessage 送回桌面壳
      const filesDroppedMethod = 50
      wails.setTransport({
        async call(objectID, method, _windowName, args) {
          if (
            objectID === wails.objectNames.Window &&
            method === filesDroppedMethod &&
            args &&
            Array.isArray(args.filenames)
          ) {
            sendDesktop(`drop:${JSON.stringify({ x: args.x, y: args.y, files: args.filenames })}`)
          }
          return null
        },
      })
    })
  }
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
