import type { Directive } from 'vue'

// TooltipModifier 是提示指令的修饰符：overflow 只在文字被截断时显示，其余为显示位置，默认在上方
type TooltipModifier = 'overflow' | 'below' | 'left' | 'right'

let tip: HTMLDivElement | null = null
let timer = 0
let shown: HTMLElement | null = null
let pending: HTMLElement | null = null
let hovered: HTMLElement | null = null
// touched 表示最近一次按下来自触屏，dismissed 是这次按下关闭的提示所属的元素
let touched = false
let dismissed: HTMLElement | null = null
// warmUntil 是上一个提示经指针移开关闭后的热身截止时刻，期间悬停相邻目标免等待
let warmUntil = 0
let delegated = false
// sizeCache 按样式与文字缓存提示尺寸，减少连续悬停时的同步布局读取
const sizeCache = new Map<string, { width: number; height: number }>()

function clearSizeCache(): void {
  sizeCache.clear()
}

// ensureDelegation 在文档上注册一次提示的悬停、聚焦、滚动与 Esc 委托监听器
function ensureDelegation(): void {
  if (delegated) return
  delegated = true
  window.addEventListener('resize', clearSizeCache, { passive: true })
  document.fonts?.addEventListener?.('loadingdone', clearSizeCache)
  document.addEventListener('pointerover', (event) => {
    const target =
      event.target instanceof Element ? event.target.closest<HTMLElement>('[data-tooltip]') : null
    if (target === hovered) return
    if (hovered !== null) hideTooltip(true)
    hovered = target
    if (target && target.dataset.tooltip) showTooltip(target)
  })
  document.addEventListener('pointerout', (event) => {
    if (hovered === null) return
    const related = event.relatedTarget
    if (related instanceof Node && hovered.contains(related)) return
    hovered = null
    hideTooltip(true)
  })
  document.addEventListener('focusin', (event) => {
    const target = event.target
    if (target instanceof HTMLElement && target.dataset.tooltip && target.matches(':focus-visible'))
      showTooltip(target)
  })
  document.addEventListener('focusout', (event) => {
    const target = event.target
    if (target === shown || target === pending) hideTooltip()
  })
  document.addEventListener(
    'pointerdown',
    (event) => {
      touched = event.pointerType === 'touch'
      dismissed = shown
      hideTooltip()
    },
    true,
  )
  document.addEventListener(
    'scroll',
    (event) => {
      const target = shown ?? pending ?? hovered
      if (target === null) return
      const scroller = event.target
      // 只有包含提示目标的元素或文档滚动时才关闭，避免别处滚动（如日志自动滚动）打断工具栏提示
      if (scroller === document || (scroller instanceof Node && scroller.contains(target))) {
        hovered = null
        hideTooltip()
      }
    },
    true,
  )
  document.addEventListener('keydown', (event) => {
    if (event.key === 'Escape') {
      // Esc 关闭提示时保留 hovered，防止指针在同一按钮内微小移动立刻把提示重新弹出
      hideTooltip()
    }
  })
}

function tooltipElement(): HTMLDivElement {
  if (!tip) {
    tip = document.createElement('div')
    tip.setAttribute('role', 'tooltip')
    tip.style.left = '0px'
    tip.style.top = '0px'
    document.body.appendChild(tip)
  }
  return tip
}

function measureSize(element: HTMLDivElement, cacheKey: string): { width: number; height: number } {
  const cached = sizeCache.get(cacheKey)
  if (cached !== undefined) return cached
  const size = { width: element.offsetWidth, height: element.offsetHeight }
  if (sizeCache.size >= 256) sizeCache.clear()
  sizeCache.set(cacheKey, size)
  return size
}

// place 按指定位置与间距放置提示，超出视口时换到相反一侧，两侧都放不下时留在指定一侧并推入视口
function place(
  element: HTMLDivElement,
  rect: DOMRect,
  position: string,
  gap: number,
  cacheKey: string,
): void {
  const { width, height } = measureSize(element, cacheKey)
  const clampX = (value: number) => Math.min(Math.max(8, value), window.innerWidth - width - 8)
  const clampY = (value: number) => Math.min(Math.max(8, value), window.innerHeight - height - 8)
  let left: number
  let top: number
  if (position === 'left' || position === 'right') {
    const before = rect.left - width - gap
    const after = rect.right + gap
    const fitsBefore = before >= 8
    const fitsAfter = after + width <= window.innerWidth - 8
    left = clampX(
      position === 'left'
        ? fitsBefore || !fitsAfter
          ? before
          : after
        : fitsAfter || !fitsBefore
          ? after
          : before,
    )
    top = clampY(rect.top + rect.height / 2 - height / 2)
  } else {
    const above = rect.top - height - gap
    const below = rect.bottom + gap
    top =
      position === 'below'
        ? below + height <= window.innerHeight - 8
          ? below
          : above
        : above >= 8
          ? above
          : below
    left = clampX(rect.left + rect.width / 2 - width / 2)
  }
  element.style.transform = `translate3d(${Math.round(left)}px, ${Math.round(top)}px, 0)`
}

// display 立即渲染并定位目标元素的提示浮层
function display(target: HTMLElement): void {
  const text = target.dataset.tooltip
  if (!text) return
  if (
    target.dataset.tooltipOverflow !== undefined &&
    target.scrollWidth <= target.clientWidth &&
    target.scrollHeight <= target.clientHeight + 1
  )
    return
  const rect = target.getBoundingClientRect()
  const studio = document.documentElement.classList.contains('studio')
  const element = tooltipElement()
  const nextClass = studio ? 'ms-tooltip visible' : 'ui-tooltip visible'
  if (element.className !== nextClass) element.className = nextClass
  if (element.textContent !== text) element.textContent = text
  shown = target
  place(
    element,
    rect,
    target.dataset.tooltipPosition ?? '',
    studio ? 8 : 6,
    `${studio ? 1 : 0}:${text}`,
  )
}

// showTooltip 在目标元素旁显示其 data-tooltip 文字，刚离开上一提示时免等待，API 试用页用官网样式，管理端用站内样式
export function showTooltip(target: HTMLElement): void {
  if (!target.dataset.tooltip) return
  window.clearTimeout(timer)
  if (Date.now() < warmUntil) {
    pending = null
    display(target)
    return
  }
  pending = target
  timer = window.setTimeout(() => {
    pending = null
    display(target)
  }, 300)
}

// hideTooltip 隐藏提示，keepWarm 为真且当前正显示提示时开启短暂热身窗口供相邻图标即时显示
function hideTooltip(keepWarm = false): void {
  window.clearTimeout(timer)
  pending = null
  if (shown === null) return
  warmUntil = keepWarm ? Date.now() + 400 : 0
  tip?.classList.remove('visible')
  shown = null
}

// tapTooltip 在触屏点按带说明的标签时显示提示，再点一次关闭，所在的行或选项不响应这次点按；鼠标点击不处理
export function tapTooltip(event: MouseEvent): void {
  if (!touched) return
  event.preventDefault()
  event.stopPropagation()
  const target = event.currentTarget as HTMLElement
  if (target !== dismissed) display(target)
}

// vTooltip 显示悬停与键盘聚焦提示，值为空时不显示
export const vTooltip: Directive<HTMLElement, string | undefined, TooltipModifier> = {
  mounted(element, binding) {
    ensureDelegation()
    element.dataset.tooltip = binding.value ?? ''
    if (binding.modifiers.overflow) element.dataset.tooltipOverflow = ''
    const position = (['below', 'left', 'right'] as const).find((name) => binding.modifiers[name])
    if (position) element.dataset.tooltipPosition = position
  },
  updated(element, binding) {
    if (binding.value === binding.oldValue) return
    element.dataset.tooltip = binding.value ?? ''
    if (shown !== element || !tip) return
    if (element.dataset.tooltip) {
      const rect = element.getBoundingClientRect()
      const studio = document.documentElement.classList.contains('studio')
      tip.textContent = element.dataset.tooltip
      place(
        tip,
        rect,
        element.dataset.tooltipPosition ?? '',
        studio ? 8 : 6,
        `${studio ? 1 : 0}:${element.dataset.tooltip}`,
      )
    } else {
      hideTooltip()
    }
  },
  beforeUnmount(element) {
    if (element === hovered) hovered = null
    if (element === shown || element === pending) hideTooltip()
  },
}
