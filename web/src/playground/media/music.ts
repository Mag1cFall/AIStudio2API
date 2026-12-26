import { computed, reactive, watch } from 'vue'
import { useConsole } from '@/console'
import { keepPage } from '@/desktop'
import { useI18n, type TranslationKey } from '@/i18n'
import type { Model } from '@/types'
import { failureText } from '../request'
import { newTurnID } from '../session'
import { audioBlob, generateContent, responseText, type InlineImage } from './api'
import { Capability, hasCode, modelMatches } from '../catalog'
import type { Part } from '../types'
import { pageKindOf } from './kinds'
import { requestTitle } from '../title'

interface MusicAttachment extends InlineImage {
  name: string
}

// SourceSong 是正在修改的歌：parts 是模型返回的整轮内容，带签名放回请求时模型保留原曲；prompt 是最初生成它的提示词
interface SourceSong {
  parts: Part[]
  prompt: string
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
  attachments: [] as MusicAttachment[],
  source: undefined as SourceSong | undefined,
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
// autoTitle 是最近一次自动写入的歌名，用户改过歌名后与 state.title 不同
let autoTitle = ''

const currentModel = computed(() => models().find((model) => model.id === state.model))
// accepts 是当前模型接受的附件类型
const accepts = computed(() => ({
  image: hasCode(currentModel.value, Capability.ImageInput),
  audio: hasCode(currentModel.value, Capability.AudioInput),
}))
// source 是下一次生成要修改的歌，与官网一致以模型接受音频为能修改；分段编排生成新歌
const source = computed(() =>
  accepts.value.audio && state.view === 'text' ? state.source : undefined,
)

// acceptsFile 判断当前模型是否接受一种类型的附件
function acceptsFile(mimeType: string): boolean {
  return (
    (accepts.value.image && mimeType.startsWith('image/')) ||
    (accepts.value.audio && mimeType.startsWith('audio/'))
  )
}

// 与官网一致，换模型后去掉它不接受的附件
watch(
  () => state.model,
  () => {
    if (currentModel.value)
      state.attachments = state.attachments.filter((item) => acceptsFile(item.mimeType))
  },
)

// ensureModel 选定模型：地址中的模型优先，其次保留当前模型，再次与官网一致取目录中第一个音乐模型
function ensureModel(requested?: string): void {
  const list = models()
  const wanted = list.find((model) => modelMatches(model, requested))
  if (wanted) state.model = wanted.id
  else if (!list.some((model) => model.id === state.model)) state.model = list[0]?.id ?? ''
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
    attachments: [],
    source: undefined,
    title: '',
    lyrics: '',
    running: false,
    error: '',
  })
  setAudio(undefined)
}

// detachSource 不再修改当前歌曲，输入框为空时放回最初的提示词
function detachSource(): void {
  if (state.prompt.trim() === '') state.prompt = state.source!.prompt
  state.source = undefined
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

// requestBody 按官网运行请求组合 generateContent：要修改的歌作为模型轮在前，用户轮中附件在前、提示词在后，输出音频
function requestBody(model: Model): Record<string, unknown> {
  return {
    contents: [
      ...(source.value ? [{ role: 'model', parts: source.value.parts }] : []),
      {
        role: 'user',
        parts: [
          ...state.attachments.map((item) => ({
            inlineData: { mimeType: item.mimeType, data: item.data },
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
  if (title !== '') state.title = autoTitle = title
}

// songTitle 与官网一致取回复中首个一级标题作歌名，没有起名时为空
function songTitle(text: string): string {
  const title = /^#[ \t]+(.+)$/m.exec(text)?.[1]?.trim() ?? ''
  return title.toLowerCase() === 'untitled' ? '' : title
}

async function run(): Promise<void> {
  const model = currentModel.value
  if (state.running || model === undefined || state.prompt.trim() === '') return
  const prompt = state.prompt
  const first = source.value?.prompt ?? prompt
  const editable = accepts.value.audio
  if (state.title === '' && !editable) void generateTitle(model.id, prompt)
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
      state.source = undefined
      if (editable) {
        const title = songTitle(state.lyrics)
        if (title !== '' && (state.title === '' || state.title === autoTitle))
          state.title = autoTitle = title
        else if (state.title === '') void generateTitle(model.id, prompt)
        // 与官网一致，文字视图中生成后接着修改这首歌，输入框与附件清空
        if (state.view === 'text')
          Object.assign(state, { source: { parts, prompt: first }, prompt: '', attachments: [] })
      }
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
    accepts,
    acceptsFile,
    source,
    ensureModel,
    detachSource,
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
