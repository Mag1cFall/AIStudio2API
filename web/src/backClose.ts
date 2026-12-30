import { nextTick } from 'vue'

// CloseWatcher 是浏览器的关闭请求，安卓 Chrome 上返回手势与返回键先交给它
interface CloseWatcher {
  onclose: (() => void) | null
  destroy(): void
}
declare const CloseWatcher: new () => CloseWatcher

// layers 是打开的弹窗、侧滑面板、菜单与全屏图表，按 Esc 关闭；covers 是窄屏的运行设置与导航抽屉旁的遮罩，点一下关闭
const layers =
  '[data-dismissable-layer]:not([data-state="closed"]), .modal-overlay, .mermaid-fullscreen-backdrop'
const covers = '.settings-overlay, .sidebar-overlay'

function openLayers(): number {
  return document.querySelectorAll(`${layers}, ${covers}`).length
}

// closeLayer 关闭最上面一层
async function closeLayer(): Promise<void> {
  if (document.querySelector(layers) !== null) {
    const escape = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true })
    ;(document.activeElement ?? document.body).dispatchEvent(escape)
  } else document.querySelector<HTMLElement>(covers)?.click()
  await nextTick()
}

// closeLayersOnBack 让安卓的返回手势先关闭最上面一层，没有打开的层时照常后退；浏览器后退离开页面时关闭全部层
export function closeLayersOnBack(): void {
  window.addEventListener('popstate', async () => {
    for (let open = openLayers(); open > 0;) {
      await closeLayer()
      const left = openLayers()
      // 正在进行操作的弹窗关不掉，保持打开
      if (left >= open) return
      open = left
    }
  })
  if (!('CloseWatcher' in window) || !navigator.userAgent.includes('Android')) return
  let watcher: CloseWatcher | undefined
  const sync = (): void => {
    if (openLayers() === 0) {
      watcher?.destroy()
      watcher = undefined
    } else if (watcher === undefined) {
      watcher = new CloseWatcher()
      watcher.onclose = () => {
        watcher = undefined
        void closeLayer().then(sync)
      }
    }
  }
  // 弹窗与菜单挂在 body 下，抽屉由点击打开
  new MutationObserver(sync).observe(document.body, { childList: true })
  document.addEventListener('click', () => setTimeout(sync))
}
