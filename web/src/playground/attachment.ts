import { reactive, watch } from 'vue'
import { driveNames } from './drive'
import { attachmentURL, loadAttachmentBlob } from './media-store'
import type { Part } from './types'

export {
  attachmentURL,
  copyAttachmentBlob,
  hasCachedAttachmentBlob,
  hasSameAttachmentBlob,
  loadAttachmentBlob,
  localAttachment,
  revokeAttachmentURL,
  revokeTurnURLs,
  uploadAttachment,
} from './media-store'

export type MediaKind = 'image' | 'video' | 'audio' | 'text' | 'pdf'

// attachmentKind 返回内联附件在预览对话框中的类型，Drive 与 YouTube 引用和无法预览的文件为空
export function attachmentKind(part: Part): MediaKind | '' {
  const mime = part.inlineData?.mimeType ?? ''
  if (/^(image|video|audio)\//.test(mime)) return mime.split('/')[0] as MediaKind
  if (mime.startsWith('text/')) return 'text'
  if (mime === 'application/pdf') return 'pdf'
  return ''
}

// attachmentName 返回附件显示的文件名：记录的文件名、Drive 文件名、链接或 MIME 类型
export function attachmentName(part: Part): string {
  const uri = part.fileData?.fileUri
  return (
    part.fileName ??
    (uri === undefined ? undefined : (driveNames.get(uri) ?? uri)) ??
    part.inlineData?.mimeType ??
    ''
  )
}

export async function attachmentText(part: Part): Promise<string> {
  return (await loadAttachmentBlob(part)).text()
}

export function downloadAttachment(part: Part): void {
  const link = document.createElement('a')
  link.href = attachmentURL(part)
  link.download = attachmentName(part)
  link.click()
}

export interface AttachmentPreview {
  open: boolean
  part?: Part
  kind: MediaKind
  src: string
  text: string
}

export function useAttachmentPreview() {
  const preview = reactive<AttachmentPreview>({ open: false, kind: 'image', src: '', text: '' })
  async function show(part: Part): Promise<void> {
    const kind = attachmentKind(part)
    if (kind === '') return
    release()
    preview.text = kind === 'text' ? await attachmentText(part) : ''
    preview.src = kind === 'text' ? '' : attachmentURL(part)
    Object.assign(preview, { part, kind, open: true })
  }
  function release(): void {
    preview.src = ''
  }
  watch(
    () => preview.open,
    (open) => {
      if (open) return
      release()
      delete preview.part
      preview.text = ''
    },
  )
  return { preview, show, release }
}
