// editable 判断键盘事件目标是否为可输入元素
export function editable(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false
  return target.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(target.tagName)
}

// clearSearchOnEscape 在搜索框按 Esc 时清空关键词并失焦
export function clearSearchOnEscape(event: KeyboardEvent, clear: () => void): void {
  if (event.isComposing) return
  event.preventDefault()
  clear()
  ;(event.target as HTMLInputElement).blur()
}
