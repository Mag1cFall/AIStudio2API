import { useConsole } from '@/console'
import { useI18n } from '@/i18n'

// fallbackCopy 在剪贴板接口不可用或受限时，用隐藏文本框与 execCommand 复制
function fallbackCopy(text: string): boolean {
  const area = document.createElement('textarea')
  area.value = text
  area.readOnly = true
  area.style.position = 'fixed'
  area.style.top = '-9999px'
  area.style.left = '-9999px'
  area.style.opacity = '0'
  const host = document.activeElement?.closest('[role="dialog"]') ?? document.body
  const previous = document.activeElement instanceof HTMLElement ? document.activeElement : null
  host.append(area)
  try {
    area.focus({ preventScroll: true })
    area.select()
    return document.execCommand('copy')
  } catch {
    return false
  } finally {
    area.remove()
    previous?.focus({ preventScroll: true })
  }
}

// copyText 复制文字，剪贴板接口不可用时退回隐藏文本框复制，全部失败时显示错误提示并返回假
export async function copyText(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text)
      return true
    }
  } catch {
    // 剪贴板权限或非安全上下文受限时转入隐藏文本框复制
  }
  if (fallbackCopy(text)) return true
  const { t } = useI18n()
  const { showNotice } = useConsole()
  showNotice(t('pg.copyFailed'), 'error')
  return false
}
