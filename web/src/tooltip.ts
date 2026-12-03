import type { Directive } from 'vue'

// TooltipModifier 是提示指令的修饰符：overflow 只在文字被截断时显示，其余为显示位置，默认在上方
type TooltipModifier = 'overflow' | 'below' | 'left' | 'right'

let tip: HTMLDivElement | null = null
let timer = 0
// shown 是当前显示提示的元素
let shown: HTMLElement | null = null
// pending 是等待显示提示的元素
let pending: HTMLElement | null = null
// hovered 是当前指针悬停的带提示元素
let hovered: HTMLElement | null = null
// delegated 表示文档级委托监听器已注册
let delegated = false

// ensureDelegation 在文档上注册一次提示的悬停与聚焦委托监听器
function ensureDelegation(): void {
  if (delegated) return
  delegated = true
  document.addEventListener('pointerover', (event) => {
    const target =
      event.target instanceof Element ? event.target.closest<HTMLElement>('[data-tooltip]') : null
    if (target === hovered) return
    if (hovered !== null) hideTooltip()
    hovered = target
    if (target && target.dataset.tooltip) showTooltip(target)
  })
  document.addEventListener('pointerout', (event) => {
    if (hovered === null) return
    const related = event.relatedTarget
    if (related instanceof Node && hovered.contains(related)) return
    hovered = null
    hideTooltip()
  })
  document.addEventListener('focusin', (event) => {
    const target = event.target
    if (target instanceof HTMLElement && target.dataset.tooltip) showTooltip(target)
  })
  document.addEventListener('focusout', (event) => {
    const target = event.target
    if (target === shown || target === pending) hideTooltip()
  })
  document.addEventListener('pointerdown', hideTooltip, true)
}

// tooltipElement 返回全局共用的提示浮层
function tooltipElement(): HTMLDivElement {
  if (!tip) {
    tip = document.createElement('div')
    tip.setAttribute('role', 'tooltip')
    document.body.appendChild(tip)
  }
  return tip
}

// place 按指定位置与间距放置提示，超出视口时换到相反一侧，两侧都放不下时留在指定一侧并推入视口
function place(element: HTMLDivElement, rect: DOMRect, position: string, gap: number): void {
  element.style.left = '0px'
  const width = element.offsetWidth
  const height = element.offsetHeight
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
  element.style.left = `${left}px`
  element.style.top = `${top}px`
}

// showTooltip 在目标元素旁显示其 data-tooltip 文字，API 试用页用官网样式，管理端用站内样式
export function showTooltip(target: HTMLElement): void {
  if (!target.dataset.tooltip) return
  window.clearTimeout(timer)
  pending = target
  timer = window.setTimeout(() => {
    pending = null
    const text = target.dataset.tooltip
    if (!text) return
    if (
      target.dataset.tooltipOverflow !== undefined &&
      target.scrollWidth <= target.clientWidth &&
      target.scrollHeight <= target.clientHeight + 1
    )
      return
    const studio = document.documentElement.classList.contains('studio')
    const element = tooltipElement()
    element.className = studio ? 'ms-tooltip visible' : 'ui-tooltip visible'
    element.textContent = text
    shown = target
    place(
      element,
      target.getBoundingClientRect(),
      target.dataset.tooltipPosition ?? '',
      studio ? 8 : 6,
    )
  }, 300)
}

// hideTooltip 隐藏提示，提示没有显示时不修改浮层
function hideTooltip(): void {
  window.clearTimeout(timer)
  pending = null
  if (shown === null) return
  tip?.classList.remove('visible')
  shown = null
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
    if (element.dataset.tooltip) tip.textContent = element.dataset.tooltip
    else hideTooltip()
  },
  beforeUnmount(element) {
    if (element === hovered) hovered = null
    if (element === shown || element === pending) hideTooltip()
  },
}
