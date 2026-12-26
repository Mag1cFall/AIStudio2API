import { onActivated, onBeforeUnmount, onDeactivated, onMounted, shallowRef, type Ref } from 'vue'

// noticeDock 是当前页面放置常驻提示的容器，没有时提示浮在页面上方
export const noticeDock = shallowRef<HTMLElement | null>(null)

// useNoticeDock 在页面显示期间以 element 放置常驻提示
export function useNoticeDock(element: Readonly<Ref<HTMLElement | null>>): void {
  const show = () => (noticeDock.value = element.value)
  const hide = () => {
    if (noticeDock.value === element.value) noticeDock.value = null
  }
  onMounted(show)
  onActivated(show)
  onDeactivated(hide)
  onBeforeUnmount(hide)
}
