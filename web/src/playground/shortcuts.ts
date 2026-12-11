import { onActivated, onDeactivated, onMounted, onUnmounted, ref, watch, type Ref } from 'vue'
import { editable } from '@/keyboard'
import { useMediaQuery } from './media-query'

export { editable }

// useRunSettingsPanel 与官网一致：960 px 以下运行设置为右侧滑出面板，页面显示期间监听全局快捷键
// Ctrl+Shift+S 切换面板，/ 调用 focusInput 聚焦主输入框并返回是否成功，其余按键交由 onKey 处理
export function useRunSettingsPanel(
  focusInput: () => boolean,
  onKey?: (event: KeyboardEvent) => void,
): { narrow: Ref<boolean>; settingsOpen: Ref<boolean> } {
  const narrow = useMediaQuery('(max-width: 960px)')
  const settingsOpen = ref(!narrow.value)
  watch(narrow, (value) => {
    settingsOpen.value = !value
  })

  function onKeydown(event: KeyboardEvent): void {
    if (event.defaultPrevented || event.repeat || document.querySelector('[role="dialog"]')) return
    if ((event.ctrlKey || event.metaKey) && event.shiftKey && event.key.toLowerCase() === 's') {
      event.preventDefault()
      settingsOpen.value = !settingsOpen.value
      return
    }
    if (editable(event.target) || event.ctrlKey || event.metaKey || event.altKey) return
    if (event.key !== '/') onKey?.(event)
    else if (focusInput()) event.preventDefault()
  }

  const listen = () => window.addEventListener('keydown', onKeydown)
  const unlisten = () => window.removeEventListener('keydown', onKeydown)
  onMounted(listen)
  onActivated(listen)
  onDeactivated(unlisten)
  onUnmounted(unlisten)
  return { narrow, settingsOpen }
}
