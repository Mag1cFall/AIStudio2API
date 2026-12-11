import { computed, reactive } from 'vue'
import { useConsole } from '@/console'
import { keepPage } from '@/desktop'
import { useI18n, type TranslationKey } from '@/i18n'
import type { Model } from '@/types'
import { failureText } from '../request'
import { newTurnID } from '../session'
import { audioBlob, generateContent, responseText, type InlineImage } from './api'
import { modelMatches } from '../catalog'
import { pageKindOf } from './kinds'
import { requestTitle } from '../title'

interface MusicImage extends InlineImage {
  name: string
}

// MusicAudio 是播放栏中的音频，sample 表示官网示例音频
interface MusicAudio {
  url: string
  name: string
  sample?: boolean
}

export type MusicView = 'text' | 'composer'

export const sectionTypes = ['Intro', 'Verse', 'Chorus', 'Bridge', 'Outro', 'Build'] as const
export type SectionType = (typeof sectionTypes)[number]

// sectionLabels 是段落类型在界面上的名称，提示词中的类型保持官网英文
export const sectionLabels: Record<SectionType, TranslationKey> = {
  Intro: 'pg.sectionIntro',
  Verse: 'pg.sectionVerse',
  Chorus: 'pg.sectionChorus',
  Bridge: 'pg.sectionBridge',
  Outro: 'pg.sectionOutro',
  Build: 'pg.sectionBuild',
}

// MusicSection 的起止时间单位为秒
interface MusicSection {
  id: string
  type: SectionType
  description: string
  startTime: number
  endTime: number
  volume: number
}

// maxSections 是官网分段编排的段落上限
export const maxSections = 10

// defaultModel 是官网音乐页的默认模型
const defaultModel = 'lyria-3-pro-preview'

const { t } = useI18n()

// sectionPattern 与官网一致匹配 [m:ss - m:ss] Type: Intensity: n/10. 描述
const sectionPattern =
  /\[(\d+:\d{2})\s*-\s*(\d+:\d{2})\]\s*(\w+):\s*Intensity:\s*(\d+)\/10\.[ ]*([\s\S]*?)(?=\s*\[\d+:\d{2}\s*-\s*\d+:\d{2}\]|$)/g

export function clock(seconds: number): string {
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}`
}

export function seconds(value: string): number {
  const [minutes, rest] = value.split(':').map(Number)
  return minutes! * 60 + rest!
}

function serializeSections(sections: readonly MusicSection[]): string {
  return sections
    .map(
      (section) =>
        `[${clock(section.startTime)} - ${clock(section.endTime)}] ${section.type}: Intensity: ${section.volume}/10. ${section.description}`,
    )
    .join('\n\n')
}

function parseSections(text: string): MusicSection[] | null {
  const matches = [...text.matchAll(sectionPattern)]
  if (matches.length === 0) return null
  const sections: MusicSection[] = []
  let cursor = 0
  for (const match of matches) {
    const between = text.slice(cursor, match.index).trim()
    let description = match[5]!
    const last = sections.at(-1)
    if (between) {
      if (last) last.description = last.description ? `${last.description}\n\n${between}` : between
      else description = description ? `${between}\n\n${description}` : between
    }
    const type = sectionTypes.find((item) => item === match[3]) ?? 'Intro'
    sections.push({
      id: newTurnID(),
      type,
      description: description.trim(),
      startTime: seconds(match[1]!),
      endTime: seconds(match[2]!),
      volume: Number(match[4]),
    })
    cursor = match.index + match[0].length
  }
  const tail = text.slice(cursor).trim()
  const last = sections.at(-1)
  if (tail && last) last.description = last.description ? `${last.description}\n\n${tail}` : tail
  return sections
}

function models(): Model[] {
  return useConsole().models.value.filter((model) => pageKindOf(model) === 'music')
}

const state = reactive({
  model: '',
  editing: false,
  view: 'text' as MusicView,
  prompt: '',
  sections: [] as MusicSection[],
  images: [] as MusicImage[],
  audio: undefined as MusicAudio | undefined,
  title: '',
  lyrics: '',
  running: false,
  error: '',
})
let controller: AbortController | undefined

// 关闭桌面窗口时，生成中与只存在于页面的音乐保留页面
keepPage(() => state.running || state.audio?.url.startsWith('blob:') === true)
// sessionEpoch 在每次回到空态时递增，标识标题请求所属的会话
let sessionEpoch = 0

const currentModel = computed(() => models().find((model) => model.id === state.model))

// ensureModel 选定模型：地址中的模型优先，其次保留当前模型，再次为官网默认模型
function ensureModel(requested?: string): void {
  const list = models()
  const wanted = list.find((model) => modelMatches(model, requested))
  if (wanted) state.model = wanted.id
  else if (!list.some((model) => model.id === state.model))
    state.model = (list.find((model) => model.id === defaultModel) ?? list[0])?.id ?? ''
}

function setAudio(audio: MusicAudio | undefined): void {
  if (state.audio?.url.startsWith('blob:')) URL.revokeObjectURL(state.audio.url)
  state.audio = audio
}

function edit(prompt = '', sample?: MusicAudio): void {
  state.editing = true
  state.prompt = prompt
  state.error = ''
  if (state.view === 'composer') openComposer()
  setAudio(sample)
}

function newSession(): void {
  controller?.abort()
  sessionEpoch++
  Object.assign(state, {
    editing: false,
    view: 'text',
    prompt: '',
    sections: [],
    images: [],
    title: '',
    lyrics: '',
    running: false,
    error: '',
  })
  setAudio(undefined)
}

// openComposer 与官网一致切换到分段编排：能解析的提示词拆成分段，其余作为一段 Intro
function openComposer(): void {
  state.view = 'composer'
  const text = state.prompt
  state.sections = text
    ? (parseSections(text) ?? [
        { id: newTurnID(), type: 'Intro', description: text, startTime: 0, endTime: 10, volume: 5 },
      ])
    : []
}

function setView(view: MusicView): void {
  if (view === 'composer') openComposer()
  else state.view = 'text'
}

function syncSections(): void {
  state.prompt = serializeSections(state.sections)
}

// addSection 与官网一致在末尾加入一段，起点接上一段终点，时长 10 秒
function addSection(type: SectionType): void {
  const start = state.sections.at(-1)?.endTime ?? 0
  state.sections.push({
    id: newTurnID(),
    type,
    description: '',
    startTime: start,
    endTime: start + 10,
    volume: 5,
  })
  syncSections()
}

// moveSection 与官网一致移动段落，各位置保留原有的起止时间
function moveSection(from: number, to: number): void {
  const times = state.sections.map(({ startTime, endTime }) => ({ startTime, endTime }))
  const [section] = state.sections.splice(from, 1)
  state.sections.splice(to, 0, section!)
  state.sections.forEach((item, index) => Object.assign(item, times[index]))
  syncSections()
}

function removeSection(index: number): void {
  state.sections.splice(index, 1)
  syncSections()
}

// requestBody 按官网运行请求组合 generateContent：图片在前，提示词在后，输出音频
function requestBody(model: Model): Record<string, unknown> {
  return {
    contents: [
      {
        role: 'user',
        parts: [
          ...state.images.map((image) => ({
            inlineData: { mimeType: image.mimeType, data: image.data },
          })),
          { text: state.prompt },
        ],
      },
    ],
    generationConfig: {
      ...(model.top_p === undefined ? {} : { topP: model.top_p }),
      ...(model.top_k === undefined ? {} : { topK: model.top_k }),
      responseModalities: ['AUDIO'],
    },
  }
}

// generateTitle 与官网一样在歌曲未命名时于提交时以提示词生成歌名，失败时保持未命名
async function generateTitle(model: string, prompt: string): Promise<void> {
  const title = await requestTitle(model, prompt, prompt, () => ({
    owner: sessionEpoch,
    title: state.title,
  }))
  if (title !== '') state.title = title
}

async function run(): Promise<void> {
  const model = currentModel.value
  if (state.running || model === undefined || state.prompt.trim() === '') return
  if (state.title === '') void generateTitle(model.id, state.prompt)
  state.running = true
  state.error = ''
  controller = new AbortController()
  const signal = controller.signal
  try {
    const response = await generateContent(model.id, requestBody(model), signal)
    const candidate = response.candidates?.[0]
    const parts = candidate?.content?.parts ?? []
    const blob = audioBlob(parts)
    state.lyrics = responseText(parts)
    if (blob === undefined) {
      const reason = candidate?.finishReason ?? response.promptFeedback?.blockReason
      state.error = reason ? t('pg.noAudioReason').replace('{reason}', reason) : t('pg.noAudio')
    } else {
      const extension = blob.type.includes('wav') ? 'wav' : 'mp3'
      setAudio({ url: URL.createObjectURL(blob), name: `${model.id}.${extension}` })
    }
  } catch (error) {
    if (!signal.aborted) state.error = failureText(error, t('pg.musicUnreachable'))
  } finally {
    state.running = false
    controller = undefined
  }
}

function stop(): void {
  controller?.abort()
}

export function useMusic() {
  return {
    state,
    models: computed(models),
    currentModel,
    ensureModel,
    edit,
    newSession,
    setView,
    syncSections,
    addSection,
    moveSection,
    removeSection,
    run,
    stop,
  }
}
