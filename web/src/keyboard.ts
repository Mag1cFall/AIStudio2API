export function editable(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false
  return target.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(target.tagName)
}

export function clearSearchOnEscape(event: KeyboardEvent, clear: () => void): void {
  if (event.isComposing) return
  event.preventDefault()
  clear()
  ;(event.target as HTMLInputElement).blur()
}
