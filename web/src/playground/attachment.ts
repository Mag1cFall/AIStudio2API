import { shallowReactive } from 'vue'
import { driveNames } from './drive'
import { attachmentURL, loadAttachmentBlob } from './media-store'
import type { Part, Turn } from './types'

export {
  attachmentURL,
  copyAttachmentBlob,
  hasCachedAttachmentBlob,
  hasSameAttachmentBlob,
  loadAttachmentBlob,
  localAttachment,
  markDeletedMedia,
  MissingMedia,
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

// isImage 表示片段是图片，包括已删除的生成图片
export function isImage(part: Part | undefined): boolean {
  return (part?.inlineData?.mimeType ?? part?.deletedMedia)?.startsWith('image/') === true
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

// mediaExtensions 是扩展名与 MIME 子类型不同的媒体
const mediaExtensions: Record<string, string> = {
  'audio/mpeg': 'mp3',
  'audio/x-wav': 'wav',
  'image/jpeg': 'jpg',
  'image/svg+xml': 'svg',
}

// generatedName 返回模型生成的媒体的文件名，与官网一样为 Generated Image 加生成时间
export function generatedName(mimeType: string, created: number): string {
  const [kind, subtype] = mimeType.split(';')[0]!.split('/') as [string, string]
  const extension = mediaExtensions[`${kind}/${subtype}`] ?? subtype
  const date = new Date(created)
  const day = date.toLocaleDateString('en-US', { month: 'long', day: '2-digit', year: 'numeric' })
  const time = date.toLocaleTimeString('en-US', { hour: 'numeric', minute: '2-digit' })
  return `Generated ${kind[0]!.toUpperCase()}${kind.slice(1)} ${day} - ${time.replace(/\s/, '')}.${extension}`
}

export interface ViewerItem {
  part: Part
  name: string
}

// conversationMedia 列出对话中与 part 同类的媒体及其文件名，用于大图查看时左右翻看
export function conversationMedia(turns: readonly Turn[], part: Part): ViewerItem[] {
  const kind = attachmentKind(part)
  const items: ViewerItem[] = []
  for (const turn of turns) {
    for (const item of turn.parts) {
      if (item.thought || attachmentKind(item) !== kind) continue
      const name =
        turn.role === 'user'
          ? attachmentName(item)
          : generatedName(item.inlineData!.mimeType, turn.created)
      items.push({ part: item, name })
    }
  }
  return items
}

export function downloadAttachment({ part, name }: ViewerItem): void {
  const link = document.createElement('a')
  link.href = attachmentURL(part)
  link.download = name
  link.click()
}

// viewer 是大图查看对话框的状态，items 为可左右翻看的附件，text 为文本附件的内容
export const viewer = shallowReactive({
  open: false,
  items: [] as ViewerItem[],
  index: 0,
  text: '',
})

// viewAttachment 打开大图查看并显示 items 中的 part
export async function viewAttachment(items: ViewerItem[], part: Part): Promise<void> {
  const kind = attachmentKind(part)
  if (kind === '') return
  if (kind === 'text') {
    viewer.text = await attachmentText(part)
    items = items.filter((item) => item.part === part)
  }
  const index = items.findIndex((item) => item.part === part)
  Object.assign(viewer, { items, index, open: true })
}
