import { markRaw, toRaw } from 'vue'
import { appURL } from '@/base'
import { api } from '@/api'
import { useI18n } from '@/i18n'
import { base64Bytes } from './bytes'
import type { Part, Turn } from './types'

// mediaBlobs 与 mediaURLs 按原始 inlineData 对象缓存未落盘 Blob 与临时 Object URL
const mediaBlobs = new WeakMap<object, Blob>()
const mediaURLs = new WeakMap<object, string>()
const mediaRegistry = new FinalizationRegistry<string>((url) => URL.revokeObjectURL(url))

export function promptMediaURL(id: string): string {
  return appURL(`/api/prompts/media/${encodeURIComponent(id)}`)
}

export function cacheAttachmentBlob(inline: NonNullable<Part['inlineData']>, blob: Blob): void {
  mediaBlobs.set(toRaw(inline), blob)
}

export function copyAttachmentBlob(
  source: NonNullable<Part['inlineData']>,
  target: NonNullable<Part['inlineData']>,
): void {
  const blob = mediaBlobs.get(toRaw(source))
  if (blob !== undefined) cacheAttachmentBlob(target, blob)
}

export async function uploadAttachment(
  file: Blob,
  mimeType = file.type || 'application/octet-stream',
): Promise<Part> {
  const mediaId = await api.uploadPromptMedia(file, mimeType)
  const inlineData = markRaw({ mimeType, data: '', mediaId })
  return { inlineData }
}

export function localAttachment(
  file: Blob,
  mimeType = file.type || 'application/octet-stream',
): Part {
  const inlineData = markRaw({ mimeType, data: '' })
  cacheAttachmentBlob(inlineData, file)
  return { inlineData }
}

export function hasCachedAttachmentBlob(inline: NonNullable<Part['inlineData']>): boolean {
  return mediaBlobs.has(toRaw(inline))
}

export function hasSameAttachmentBlob(
  inline: NonNullable<Part['inlineData']>,
  blob: Blob,
): boolean {
  return mediaBlobs.get(toRaw(inline)) === blob
}

// MissingMedia 表示服务端已没有该媒体，本地也没有缓存
export class MissingMedia extends Error {}

// markDeletedMedia 把片段换成已删除标记，之后显示占位并不再发给上游
export function markDeletedMedia(part: Part): void {
  revokeAttachmentURL(part)
  part.deletedMedia = part.inlineData!.mimeType
  delete part.inlineData
  delete part.thoughtSignature
}

// loadAttachmentBlob 返回附件的 Blob：已落盘附件以服务端副本为准，服务端返回 404 时改用本地缓存或提示重新上传；未落盘附件复用本地缓存或解码 Base64
export async function loadAttachmentBlob(
  part: Part,
  signal: AbortSignal | null = null,
): Promise<Blob> {
  const raw = toRaw(part.inlineData!)
  if (raw.mediaId) {
    const response = await fetch(promptMediaURL(raw.mediaId), { signal })
    if (!response.ok) {
      if (response.status === 404) {
        const cached = mediaBlobs.get(raw)
        if (cached !== undefined) return cached
        throw new MissingMedia(useI18n().t('pg.attachmentMissing'))
      }
      throw new Error(`${response.status} ${response.statusText}`)
    }
    const blob = await response.blob()
    return raw.mimeType && blob.type !== raw.mimeType
      ? blob.slice(0, blob.size, raw.mimeType)
      : blob
  }
  const cached = mediaBlobs.get(raw)
  if (cached !== undefined) return cached
  const blob = new Blob([base64Bytes(raw.data)], { type: raw.mimeType })
  cacheAttachmentBlob(raw, blob)
  return blob
}

export function blobToBase64(blob: Blob, signal: AbortSignal | null = null): Promise<string> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(signal.reason ?? new DOMException('Aborted', 'AbortError'))
      return
    }
    const reader = new FileReader()
    const onAbort = () => {
      reader.abort()
      reject(signal?.reason ?? new DOMException('Aborted', 'AbortError'))
    }
    const cleanup = () => signal?.removeEventListener('abort', onAbort)
    signal?.addEventListener('abort', onAbort, { once: true })
    reader.onload = () => {
      cleanup()
      const result = reader.result as string
      resolve(result.slice(result.indexOf(',') + 1))
    }
    reader.onerror = () => {
      cleanup()
      reject(reader.error)
    }
    reader.readAsDataURL(blob)
  })
}

// attachmentURL 返回内联附件的播放或下载地址：服务端媒体直接返回 HTTP URL，其余按需创建 Object URL
export function attachmentURL(part: Part): string {
  if (!part.inlineData) return ''
  const raw = toRaw(part.inlineData)
  if (raw.mediaId) return promptMediaURL(raw.mediaId)
  let url = mediaURLs.get(raw)
  if (url === undefined) {
    const blob = mediaBlobs.get(raw) ?? new Blob([base64Bytes(raw.data)], { type: raw.mimeType })
    cacheAttachmentBlob(raw, blob)
    url = URL.createObjectURL(blob)
    mediaURLs.set(raw, url)
    mediaRegistry.register(raw, url, raw)
  }
  return url
}

export function revokeAttachmentURL(part: Part): void {
  if (!part.inlineData) return
  const raw = toRaw(part.inlineData)
  const url = mediaURLs.get(raw)
  if (url !== undefined) {
    mediaRegistry.unregister(raw)
    URL.revokeObjectURL(url)
    mediaURLs.delete(raw)
  }
  mediaBlobs.delete(raw)
}

export function revokeTurnURLs(turns: readonly Turn[]): void {
  for (const turn of turns) {
    for (const part of turn.parts) revokeAttachmentURL(part)
  }
}
