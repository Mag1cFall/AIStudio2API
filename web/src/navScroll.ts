import { ref, watch, type Ref, type WatchSource } from 'vue'

// useHorizontalNavFade 跟踪横向导航栏右缘是否仍有溢出项，并在纯横向溢出时支持鼠标滚轮横向滚动
export function useHorizontalNavFade(
  target: Readonly<Ref<HTMLElement | null>>,
): Readonly<Ref<boolean>> {
  const fadeRight = ref(false)

  watch(
    target,
    (element, _previous, onCleanup) => {
      if (element === null) {
        fadeRight.value = false
        return
      }
      const update = () => {
        fadeRight.value = element.scrollWidth - element.clientWidth - element.scrollLeft > 1
      }
      const onWheel = (event: WheelEvent) => {
        if (
          element.scrollWidth <= element.clientWidth + 1 ||
          element.scrollHeight > element.clientHeight + 1
        )
          return
        if (event.deltaX !== 0 || event.deltaY === 0) return
        event.preventDefault()
        element.scrollLeft += event.deltaY
      }
      const observer = new ResizeObserver(update)
      observer.observe(element)
      for (const child of element.children) observer.observe(child)
      element.addEventListener('scroll', update, { passive: true })
      element.addEventListener('wheel', onWheel, { passive: false })
      update()
      onCleanup(() => {
        observer.disconnect()
        element.removeEventListener('scroll', update)
        element.removeEventListener('wheel', onWheel)
      })
    },
    { immediate: true },
  )

  return fadeRight
}

// navFadeWidth 是横向导航右缘渐隐的宽度，单位像素，与 nav-fade-right 一致
const navFadeWidth = 40

// useRevealCurrent 在横向导航栏出现与 current 变化时把当前项滚入视野，右侧让出渐隐的宽度
export function useRevealCurrent(
  target: Readonly<Ref<HTMLElement | null>>,
  current: WatchSource<unknown>,
): void {
  watch(
    [target, current],
    ([bar]) => {
      const item = bar?.querySelector('[aria-current="page"], [aria-selected="true"]')
      if (!bar || !item || bar.scrollWidth <= bar.clientWidth + 1) return
      const barRect = bar.getBoundingClientRect()
      const itemRect = item.getBoundingClientRect()
      if (itemRect.left < barRect.left) bar.scrollLeft -= barRect.left - itemRect.left
      else if (itemRect.right > barRect.right - navFadeWidth)
        bar.scrollLeft += itemRect.right - barRect.right + navFadeWidth
    },
    { flush: 'post' },
  )
}

// guardScrollSwipes 使从可横向滚动的内容上开始的触摸滑到头后停住，不触发浏览器的前进与后退
// Chrome 只采用根元素的 overscroll-behavior，不采用滚动容器的
export function guardScrollSwipes(): void {
  window.addEventListener(
    'touchstart',
    (event) => {
      let element = event.target as Element | null
      while (element && !scrollsSideways(element)) element = element.parentElement
      document.documentElement.style.overscrollBehaviorX = element ? 'none' : ''
    },
    { passive: true },
  )
}

function scrollsSideways(element: Element): boolean {
  return (
    element.scrollWidth > element.clientWidth &&
    /auto|scroll/.test(getComputedStyle(element).overflowX)
  )
}
