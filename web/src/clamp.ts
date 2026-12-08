import { nextTick, ref, watch, type Ref } from 'vue'
import { reducedMotion, standardDuration, standardEasing, type CollapseResize } from '@/motion'

// exceedsLines 按行高乘以 lines 判断元素内容是否超过指定行数，不依赖当前是否已截断
export function exceedsLines(element: HTMLElement | null, lines: number): boolean {
  if (element === null) return false
  const lineHeight = parseFloat(getComputedStyle(element).lineHeight)
  if (!Number.isFinite(lineHeight) || lineHeight <= 0) return false
  return element.scrollHeight > Math.ceil(lineHeight * lines) + 1
}

// useNoticeClamp 统一管理提示正文的截断、展开收起与超行判定，正文字串变化时重置为收起并按行高乘以 lines 重算
export function useNoticeClamp(
  body: Readonly<Ref<HTMLElement | null>>,
  text: Readonly<Ref<string>>,
  lines = 3,
): {
  open: Ref<boolean>
  clamped: Ref<boolean>
  clipped: Ref<boolean>
  sync: () => void
} {
  const open = ref(false)
  const clamped = useClampToggle(body, open, lines)
  const clipped = ref(false)
  const sync = (): void => {
    clipped.value = exceedsLines(body.value, lines)
  }
  watch(
    text,
    () => {
      open.value = false
      sync()
    },
    { flush: 'post', immediate: true },
  )
  return { open, clamped, clipped, sync }
}

// useClampToggle 管理截断为 lines 行的正文的展开收起：open 变化时以展开收起的时长与缓动过渡正文高度并向上派发 collapse-resize 事件，收起时在过渡结束后才截断；返回正文当前是否截断
export function useClampToggle(
  body: Readonly<Ref<HTMLElement | null>>,
  open: Ref<boolean>,
  lines: number,
): Ref<boolean> {
  const clamped = ref(!open.value)
  // running 是进行中的展开或收起过渡
  let running: Animation | undefined
  watch(open, async (next) => {
    running?.cancel()
    const element = body.value
    // 正文已随所在提示关闭而卸载时只更新截断状态
    if (element === null) {
      clamped.value = !next
      return
    }
    const from = element.offsetHeight
    clamped.value = false
    await nextTick()
    const to = next
      ? element.offsetHeight
      : Math.min(element.offsetHeight, lines * parseFloat(getComputedStyle(element).lineHeight))
    const duration = reducedMotion() ? 0 : standardDuration
    element.dispatchEvent(
      new CustomEvent<CollapseResize>('collapse-resize', {
        bubbles: true,
        detail: { delta: to - from, duration },
      }),
    )
    if (duration === 0) {
      clamped.value = !next
      return
    }
    element.style.overflow = 'hidden'
    running = element.animate([{ height: `${from}px` }, { height: `${to}px` }], {
      duration,
      easing: standardEasing,
    })
    running.onfinish = () => {
      element.style.overflow = ''
      running = undefined
      clamped.value = !next
    }
  })
  return clamped
}
