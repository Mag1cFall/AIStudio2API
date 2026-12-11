import type { Model } from '@/types'
import { Capability, hasCategory, hasCode } from '../catalog'

export type PageKind = 'chat' | 'live' | 'image' | 'video' | 'speech' | 'music'

export const pageRoutes: Record<PageKind, string> = {
  chat: '/prompts/new_chat',
  live: '/live',
  image: '/prompts/new_image',
  video: '/prompts/new_video',
  speech: '/generate-speech',
  music: '/new_music',
}

// unsavedKinds 是内容不保存到历史记录的页面类型，切换模型时提示内容会丢失
export const unsavedKinds: readonly PageKind[] = ['live', 'speech', 'music']

// pageKindOf 按官网路由规则归类模型：分类 16 为音乐，优先级由高到低依次为实时、图片、视频、语音、音乐、对话
export function pageKindOf(model: Model | undefined): PageKind {
  if (model === undefined) return 'chat'
  if (hasCode(model, Capability.LiveRoute)) return 'live'
  if (hasCode(model, Capability.ImageGeneration)) return 'image'
  if (hasCode(model, Capability.VideoRoute)) return 'video'
  if (hasCode(model, Capability.SpeechRoute)) return 'speech'
  if (hasCode(model, Capability.MusicRoute) && hasCategory(model, 16)) return 'music'
  if (model.methods.includes('bidiGenerateMusic')) return 'music'
  return 'chat'
}
