import { copyText } from '@/clipboard'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'

// copyToClipboard 复制文字并在成功后以提示条告知，失败提示由 copyText 统一发出
export async function copyToClipboard(text: string): Promise<void> {
  if (await copyText(text)) {
    const { t } = useI18n()
    const { showNotice } = useConsole()
    showNotice(t('pg.copied'), 'success')
  }
}
