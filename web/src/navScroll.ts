import { ref, watch, type Ref } from 'vue'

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
