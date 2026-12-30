import { computed, reactive } from 'vue'
import { serviceFetch } from '@/base'
import { jsonBody } from '@/api'
import { useConsole } from '@/console'
import { useI18n, type TranslationKey } from '@/i18n'
import { keepPage } from '@/desktop'
import type { Model, VoiceDetail } from '@/types'
import { apiKey, errorMessage, failureText } from '../request'
import { newTurnID } from '../session'
import { base64Bytes, pcmToWav } from '../bytes'
import { eventValues } from '../protocols'
import { createPcmPlayer, pcmFormat } from './pcm-player'
import { modelMatches } from '../catalog'
import { pageKindOf } from './kinds'
import type { SpeechTemplate } from './speech-templates'
import { useCustomVoices } from './voices'

type SpeechProtocol = 'gemini' | 'openai-speech'

export const speechProtocols: { value: SpeechProtocol; label: string }[] = [
  { value: 'gemini', label: 'Gemini API' },
  { value: 'openai-speech', label: 'OpenAI Speech' },
]

interface SpeechBlock {
  id: string
  speaker: number
  style: string
  text: string
}

// Speaker 是一位说话人：persona、style、pace 与 accent 用于非分段风格 TTS 模型
export interface Speaker {
  alias: string
  voice: string
  persona: string
  style: string
  pace: string
  accent: string
}

// SpeechSettings 是语音页运行设置；conversational 对应官网 Filler words
export interface SpeechSettings {
  model: string
  protocol: SpeechProtocol
  temperature: number | null
  conversational: boolean
}

// SpeechStream 是边生成边播放的状态：played 与 buffered 是已播放与已收到的秒数，progress 是进度条的比例，file 是生成结束后的完整文件
export interface SpeechStream {
  playing: boolean
  played: number
  buffered: number
  progress: number
  file: string
}

// SpeechEvent 是语音流的一个事件：Gemini 的候选内容，或 OpenAI Speech 的 speech.audio.delta
interface SpeechEvent extends Record<string, unknown> {
  audio?: string
  candidates?: {
    content?: { parts?: { inlineData?: { data: string; mimeType: string } }[] }
    finishReason?: string
  }[]
  promptFeedback?: { blockReason?: string }
}

// StylePreset 是风格下拉的一项预设：label 与 description 是界面上的名称与说明，value 是写入请求的官网原文
export interface StylePreset {
  label: TranslationKey
  description?: TranslationKey
  value: string
}

const { t, locale } = useI18n()
const { customVoice } = useCustomVoices()

// daikonTags 是支持分段风格的 TTS 模型的表情与音效标签，插入为 <tag>
const daikonTags =
  'argh;breath;cackle;cheer;chuckle;chuckles;cough;cry;exhales;gasp;giggle;groan;growl;grr;grunt;heavy breath;hiss;laugh;laughter;long pause;moan;pant;pff;phew;scream;short pause;shout;shriek;sigh;sighs;sneeze;snicker;snort;sob;throat-clearing;tsk;whimper;whispering;whispers;yawn'.split(
    ';',
  )

// emotionTags 是其他 TTS 模型的情绪标签，插入为 [tag]
const emotionTags =
  'admiration adoration aggression agitation amusement anger annoyance awe confusion curiosity determination enthusiasm excitement frustration hope interest laughs negative nervousness neutral positive tension whispers'.split(
    ' ',
  )

const daikonStyles: StylePreset[] = [
  { label: 'pg.styleWhisper', description: 'pg.styleWhisperDetail', value: 'whisper quietly' },
  {
    label: 'pg.styleFriendly',
    description: 'pg.styleFriendlyDetail',
    value: 'Warm and neutral delivery with micro-pauses',
  },
  {
    label: 'pg.styleNarration',
    description: 'pg.styleNarrationDetail',
    value: 'commanding, rich vocal modulation, dramatic pauses',
  },
  {
    label: 'pg.stylePromote',
    description: 'pg.stylePromoteDetail',
    value: 'High energy, elongated vowels',
  },
  {
    label: 'pg.stylePodcast',
    description: 'pg.stylePodcastDetail',
    value: 'Calm, measured delivery',
  },
]

const classicStyles: StylePreset[] = [
  {
    label: 'pg.styleVocalSmile',
    description: 'pg.styleVocalSmileDetail',
    value:
      'The "Vocal Smile": The soft palate is raised to keep the tone bright, sunny, and explicitly inviting.',
  },
  {
    label: 'pg.styleNewscaster',
    description: 'pg.styleNewscasterDetail',
    value: 'Professional, authoritative, clear articulation with standard broadcast cadence.',
  },
  {
    label: 'pg.styleWhisper',
    description: 'pg.styleBreathyWhisperDetail',
    value: 'Intimate, breathy, close-to-mic proximity effect.',
  },
  {
    label: 'pg.styleEmpathetic',
    description: 'pg.styleEmpatheticDetail',
    value: 'Warm, understanding, soft tone with gentle inflections.',
  },
  {
    label: 'pg.stylePromoHype',
    description: 'pg.stylePromoHypeDetail',
    value: 'High energy, punchy consonants, elongated vowels on excitement words.',
  },
  {
    label: 'pg.styleDeadpan',
    description: 'pg.styleDeadpanDetail',
    value: 'Flat affect, minimal pitch variation, dry delivery.',
  },
]

export const paceOptions: StylePreset[] = [
  {
    label: 'pg.paceNatural',
    description: 'pg.paceNaturalDetail',
    value: 'Natural conversational pace.',
  },
  {
    label: 'pg.paceRapidFire',
    description: 'pg.paceRapidFireDetail',
    value: 'Fast, energetic, no dead air. Sentences overlap slightly.',
  },
  {
    label: 'pg.paceDrift',
    description: 'pg.paceDriftDetail',
    value: 'Slow, liquid, zero urgency. Long pauses for breath.',
  },
  {
    label: 'pg.paceStaccato',
    description: 'pg.paceStaccatoDetail',
    value: 'Short, clipped sentences with distinct pauses between words.',
  },
]

export const accentOptions: StylePreset[] = [
  { label: 'pg.accentNeutral', value: 'Neutral' },
  { label: 'pg.accentAmericanGeneral', value: 'American (General)' },
  { label: 'pg.accentAmericanValley', value: 'American (Valley Girl)' },
  { label: 'pg.accentAmericanSouth', value: 'Southern US' },
  { label: 'pg.accentBritishRp', value: 'British (RP)' },
  { label: 'pg.accentBritishBrixton', value: 'British (Brixton)' },
  { label: 'pg.accentTransatlantic', value: 'Transatlantic' },
  { label: 'pg.accentAustralian', value: 'Australian' },
]

// defaultAlias 返回第 index 位说话人在请求中的默认名称，与官网一致
export function defaultAlias(index: number): string {
  return `Speaker ${index + 1}`
}

function newSpeaker(index: number, voice: string): Speaker {
  return { alias: defaultAlias(index), voice, persona: '', style: '', pace: '', accent: '' }
}

// speakerName 返回第 index 位说话人在界面上的名称：默认名称按界面语言显示，自定义名称保持原样
function speakerName(index: number): string {
  const alias = state.speakers[index]!.alias
  return alias === defaultAlias(index)
    ? t('pg.speakerDefault').replace('{n}', String(index + 1))
    : alias
}

function models(): Model[] {
  return useConsole().models.value.filter((model) => pageKindOf(model) === 'speech')
}

const state = reactive({
  settings: {
    model: '',
    protocol: 'gemini',
    temperature: null,
    conversational: false,
  } as SpeechSettings,
  speakers: [newSpeaker(0, ''), newSpeaker(1, '')],
  blocks: [] as SpeechBlock[],
  scene: '',
  context: '',
  running: false,
  audio: '',
  stream: undefined as SpeechStream | undefined,
  error: '',
  previewing: '',
  previewLoading: '',
})
let controller: AbortController | undefined
let previewController: AbortController | undefined
let previewAudio: HTMLAudioElement | undefined
const player = createPcmPlayer()
// chunks 是正在播放的语音已收到的 PCM，chunkBytes 是它们的总字节数，audioType 是 MIME
let chunks: Uint8Array<ArrayBuffer>[] = []
let chunkBytes = 0
let audioType = ''
let streamTimer: number | undefined

// 关闭桌面窗口时，生成中与只存在于页面的音频保留页面
keepPage(() => state.running || state.stream !== undefined || state.audio.startsWith('blob:'))

const currentModel = computed(() => models().find((model) => model.id === state.settings.model))
const voices = computed(() => currentModel.value?.voice_details ?? [])
// daikon 表示模型支持分段风格，官网对这类模型使用 <tag> 标签、风格下拉与 Filler words
const daikon = computed(() => Boolean(currentModel.value?.capabilities?.speech_metadata))
const tags = computed(() => [...(daikon.value ? daikonTags : emotionTags)].sort())
const styles = computed(() => (daikon.value ? daikonStyles : classicStyles))
// multi 与官网一致：任一台词块属于第二位说话人时为多人模式
const multi = computed(() => state.blocks.some((block) => block.speaker !== 0))
// openAIMulti 表示 OpenAI Speech 协议无法表达的多人对话
const openAIMulti = computed(() => state.settings.protocol === 'openai-speech' && multi.value)
const canRun = computed(
  () =>
    currentModel.value !== undefined &&
    !openAIMulti.value &&
    state.blocks.some((block) => block.text.trim() !== ''),
)
const usedSpeakers = computed(() => (multi.value ? [0, 1] : [0]))
const temperature = computed(
  () => state.settings.temperature ?? currentModel.value?.temperature ?? 1,
)

function voiceDetail(name: string): VoiceDetail | undefined {
  const custom = customVoice(name)
  if (custom) return { name, descriptions: [custom.prompted?.input ?? ''] }
  return voices.value.find((voice) => voice.name === name)
}

function voiceLabel(name: string): string {
  return customVoice(name)?.display_name || name
}

// defaultVoice 返回第 index 位说话人的默认音色：与官网相同优先 Fola、Rami 或 Zephyr、Puck
function defaultVoice(index: number): string {
  const preferred = daikon.value ? ['Fola', 'Rami'] : ['Zephyr', 'Puck']
  const name = preferred[index]!
  if (voiceDetail(name)) return name
  return voices.value[index]?.name ?? voices.value[0]?.name ?? ''
}

function ensureVoices(): void {
  state.speakers.forEach((speaker, index) => {
    if (!voiceDetail(speaker.voice)) speaker.voice = defaultVoice(index)
  })
}

// ensureModel 在目录变化后选定模型：地址中的模型优先，其次保留当前模型，否则用第一个语音模型
function ensureModel(requested?: string): void {
  const list = models()
  const wanted = list.find((model) => modelMatches(model, requested))
  if (wanted) setModel(wanted.id)
  else if (!list.some((model) => model.id === state.settings.model) && list[0]) setModel(list[0].id)
  else ensureVoices()
}

function setModel(id: string): void {
  const wasDaikon = daikon.value
  state.settings.model = id
  ensureVoices()
  if (wasDaikon !== daikon.value)
    state.blocks.forEach((block) => (block.text = convertTags(block.text, daikon.value)))
}

// convertTags 与官网一致在两类标签写法之间转换：<tag> 与 [tag]
function convertTags(text: string, toDaikon: boolean): string {
  return toDaikon
    ? text.replaceAll(/\[([a-zA-Z][a-zA-Z0-9_\s,-]{0,49})\]/g, '<$1>')
    : text.replaceAll(/<([a-zA-Z][a-zA-Z0-9_\s,-]{0,49})>/g, '[$1]')
}

function reset(): void {
  state.settings.temperature = null
  state.settings.conversational = false
}

function stopPreview(): void {
  previewController?.abort()
  previewAudio?.pause()
  state.previewing = ''
  state.previewLoading = ''
}

function clearAudio(): void {
  endStream()
  if (state.audio) URL.revokeObjectURL(state.audio)
  state.audio = ''
}

// startStream 开始边收边播，与官网一致从点击运行起显示播放栏
function startStream(): void {
  chunks = []
  chunkBytes = 0
  audioType = ''
  state.stream = { playing: true, played: 0, buffered: 0, progress: 0, file: '' }
  void player.resume()
  streamTimer = window.setInterval(updateStream, 33)
}

// endStream 停止边收边播，有完整文件时换成它
function endStream(): void {
  window.clearInterval(streamTimer)
  player.interrupt()
  state.audio = state.stream?.file || state.audio
  state.stream = undefined
}

// expected 是进度条的总秒数：生成中按官网估算为已收到的 1.25 倍且至少多 3 秒
function expected(buffered: number): number {
  return state.running ? Math.max(buffered + 3, buffered * 1.25) : buffered
}

// updateStream 更新播放进度，进度条按官网平滑前进；全部播完后换成完整文件
function updateStream(): void {
  const stream = state.stream!
  stream.played = Math.max(0, stream.buffered - player.remaining())
  if (stream.file && stream.playing && player.remaining() === 0) {
    endStream()
    return
  }
  const progress = stream.buffered > 0 ? stream.played / expected(stream.buffered) : 0
  if (progress > stream.progress) stream.progress += (progress - stream.progress) * 0.35
}

function receive(data: string, mimeType: string): void {
  const chunk = base64Bytes(data)
  chunks.push(chunk)
  chunkBytes += chunk.length
  audioType = mimeType
  const { rate, channels } = pcmFormat(mimeType)
  state.stream!.buffered = chunkBytes / 2 / channels / rate
  player.enqueue(chunk, mimeType)
}

function audioFile(list: readonly Uint8Array<ArrayBuffer>[], mimeType: string): Blob {
  const { rate, channels } = pcmFormat(mimeType)
  return pcmToWav(list, rate, channels)
}

// togglePlay 暂停或继续边收边播
function togglePlay(): void {
  const stream = state.stream!
  stream.playing = !stream.playing
  void (stream.playing ? player.resume() : player.suspend())
}

// seek 跳到进度条的 progress 处，最远到已收到的末尾
function seek(progress: number): void {
  const stream = state.stream!
  const { rate, channels } = pcmFormat(audioType)
  const seconds = Math.min(stream.buffered, progress * expected(stream.buffered))
  stream.progress = seconds / expected(stream.buffered)
  player.interrupt()
  let skip = Math.floor(seconds * rate) * channels * 2
  for (const chunk of chunks) {
    if (skip < chunk.length) player.enqueue(chunk.subarray(skip), audioType)
    skip = Math.max(0, skip - chunk.length)
  }
}

function clear(): void {
  controller?.abort()
  stopPreview()
  clearAudio()
  state.error = ''
}

function newDialog(): void {
  clear()
  state.speakers = [newSpeaker(0, defaultVoice(0)), newSpeaker(1, defaultVoice(1))]
  state.blocks = [{ id: newTurnID(), speaker: 0, style: '', text: '' }]
  state.scene = ''
  state.context = ''
}

function useVoice(id: string): void {
  newDialog()
  state.speakers[0]!.voice = id
}

function close(): void {
  clear()
  state.blocks = []
}

// useTemplate 载入官网示例对话的说话人、风格、台词与 Filler words，英文界面另载入官网示例音频
function useTemplate(template: SpeechTemplate): void {
  clear()
  state.speakers = [0, 1].map((index) => {
    const voice = template.speakers[index]?.voice ?? ''
    return newSpeaker(index, voiceDetail(voice) ? voice : defaultVoice(index))
  })
  state.scene = ''
  state.context = ''
  if (daikon.value) state.settings.conversational = template.conversational
  state.blocks = template.turns.map((turn) => ({
    id: newTurnID(),
    speaker: turn.speaker,
    style: turn.style,
    text: daikon.value ? turn.text : convertTags(turn.text, false),
  }))
  state.audio = locale.value === 'en' ? template.audio : ''
}

// addBlock 与官网一致在末尾加入一段台词，说话人与上一段交替
function addBlock(): void {
  const last = state.blocks.at(-1)
  state.blocks.push({ id: newTurnID(), speaker: last?.speaker === 0 ? 1 : 0, style: '', text: '' })
}

function removeBlock(index: number): void {
  state.blocks.splice(index, 1)
}

function part(block: SpeechBlock, withSpeaker: boolean): Record<string, unknown> {
  const metadata: Record<string, string> = {}
  if (withSpeaker) metadata.speaker = state.speakers[block.speaker]!.alias
  if (block.style.trim() !== '') metadata.style = block.style.trim()
  return Object.keys(metadata).length > 0
    ? { text: block.text, speechMetadata: metadata }
    : { text: block.text }
}

function direction(speaker: Speaker): string {
  const items = [
    speaker.style && `Style: ${speaker.style.replace(/\.+$/, '')}`,
    speaker.pace && `Pace: ${speaker.pace.replace(/\.+$/, '')}`,
    speaker.accent && `Accent: ${speaker.accent.replace(/\.+$/, '')}`,
  ].filter(Boolean)
  if (items.length === 0) return ''
  const value = Array.from(`${items.join('. ')}.`)
  return value.length > 250 ? `${value.slice(0, 247).join('').trimEnd()}...` : value.join('')
}

// legacyPrompt 按官网非分段风格 TTS 模型的提示格式拼合场景、音频画像、导演备注与台词
function legacyPrompt(blocks: readonly SpeechBlock[], isMulti: boolean): string {
  const header = [
    state.scene.trim() && `## Scene:\n${state.scene.trim()}`,
    state.context.trim() && `## Sample Context:\n${state.context.trim()}`,
  ]
    .filter(Boolean)
    .join('\n\n')
  const lines = blocks.filter((block) => block.text.trim() !== '')
  const transcript = isMulti
    ? lines.map((block) => `${state.speakers[block.speaker]!.alias}: ${block.text}`).join('\n')
    : lines.map((block) => block.text).join('\n')
  const body = `${header ? `${header}\n\n` : ''}## Transcript:\n${transcript}`
  const used = isMulti
    ? state.speakers.filter((_, index) => lines.some((block) => block.speaker === index))
    : [state.speakers[0]!]
  const label = (speaker: Speaker, value: string) =>
    isMulti ? (value ? `For ${speaker.alias}: ${value}` : '') : value
  const profile = used
    .map((speaker) => label(speaker, speaker.persona.trim()))
    .filter(Boolean)
    .join('\n')
  const note = used
    .map((speaker) => label(speaker, direction(speaker)))
    .filter(Boolean)
    .join('\n')
  const lead =
    profile && note
      ? "Read the following transcript based on the audio profile and director's note."
      : profile
        ? 'Read the following transcript based on the audio profile.'
        : note
          ? "Read the following transcript based on the director's note."
          : ''
  return [
    lead,
    profile && `# Audio Profile\n${profile}`,
    note && `# Director's note\n${note}`,
    body,
  ]
    .filter(Boolean)
    .join('\n\n')
}

// requestBody 按官网格式组合 generateContent 请求：分段风格模型按段带说话人与风格，非分段风格模型合并为单段文本；单段试听沿用整段对话的说话人设置
function requestBody(model: Model, blocks: readonly SpeechBlock[]): Record<string, unknown> {
  const isMulti = multi.value
  const speakers = isMulti ? state.speakers : [state.speakers[0]!]
  const voice = (name: string) =>
    name.startsWith('voice_') ? { voice: name } : { prebuiltVoiceConfig: { voiceName: name } }
  const speechConfig = isMulti
    ? {
        multiSpeakerVoiceConfig: {
          ...(daikon.value
            ? { mode: state.settings.conversational ? 'CONVERSATIONAL' : 'VERBATIM' }
            : {}),
          speakerVoiceConfigs: speakers.map((speaker) => ({
            speaker: speaker.alias,
            voiceConfig: voice(speaker.voice),
          })),
        },
      }
    : { voiceConfig: voice(speakers[0]!.voice) }
  return {
    contents: [
      {
        role: 'user',
        parts: daikon.value
          ? blocks.filter((block) => block.text.trim() !== '').map((block) => part(block, isMulti))
          : [{ text: legacyPrompt(blocks, isMulti) }],
      },
    ],
    generationConfig: {
      temperature: temperature.value,
      ...(model.top_p === undefined ? {} : { topP: model.top_p }),
      ...(model.top_k === undefined ? {} : { topK: model.top_k }),
      responseModalities: ['AUDIO'],
      speechConfig,
    },
  }
}

// openAISpeechBody 把单人对话写为 OpenAI Speech 请求：台词合为 input，首个风格为 instructions
function openAISpeechBody(
  modelID: string,
  blocks: readonly SpeechBlock[] = state.blocks,
): { model: string; input: string; voice: string; response_format: string; instructions?: string } {
  const input = blocks
    .map((block) => block.text)
    .filter((value) => value.trim() !== '')
    .join('\n')
  const style = blocks.find((block) => block.style.trim() !== '')?.style.trim()
  return {
    model: modelID,
    input,
    voice: state.speakers[blocks[0]?.speaker ?? 0]!.voice,
    response_format: 'wav',
    ...(style ? { instructions: style } : {}),
  }
}

// speechRequest 返回所选协议的流式语音请求
function speechRequest(
  model: Model,
  blocks: readonly SpeechBlock[],
): [path: string, body: unknown] {
  return state.settings.protocol === 'openai-speech'
    ? [
        '/v1/audio/speech',
        {
          ...openAISpeechBody(model.id, blocks),
          temperature: temperature.value,
          response_format: 'pcm',
          stream_format: 'sse',
        },
      ]
    : [
        `/v1beta/models/${encodeURIComponent(model.id)}:streamGenerateContent?alt=sse`,
        requestBody(model, blocks),
      ]
}

// synthesize 生成语音，每收到一段 PCM 调用一次 onAudio，没有收到语音时抛出原因
async function synthesize(
  model: Model,
  blocks: readonly SpeechBlock[],
  signal: AbortSignal,
  onAudio: (data: string, mimeType: string) => void,
): Promise<void> {
  const [path, body] = speechRequest(model, blocks)
  const headers = new Headers({ 'Content-Type': 'application/json' })
  const key = apiKey()
  if (key !== '') headers.set('Authorization', `Bearer ${key}`)
  const response = await serviceFetch(path, {
    method: 'POST',
    headers,
    body: jsonBody(body),
    signal,
  })
  if (!response.ok) throw new Error(await errorMessage(response))
  let received = false
  let reason: string | undefined
  for await (const event of eventValues(response) as AsyncGenerator<SpeechEvent>) {
    const candidate = event.candidates?.[0]
    const audio = event.audio
      ? [{ data: event.audio, mimeType: 'audio/l16;rate=24000' }]
      : (candidate?.content?.parts ?? []).flatMap((part) => part.inlineData ?? [])
    for (const { data, mimeType } of audio) onAudio(data, mimeType)
    received ||= audio.length > 0
    reason = candidate?.finishReason ?? event.promptFeedback?.blockReason ?? reason
  }
  if (!received)
    throw new Error(reason ? t('pg.noAudioReason').replace('{reason}', reason) : t('pg.noAudio'))
}

async function run(): Promise<void> {
  const model = currentModel.value
  if (state.running || model === undefined || !canRun.value) return
  stopPreview()
  clearAudio()
  state.error = ''
  state.running = true
  controller = new AbortController()
  const signal = controller.signal
  startStream()
  const stream = state.stream
  try {
    await synthesize(model, state.blocks, signal, receive)
  } catch (error) {
    if (!signal.aborted) {
      if (chunks.length === 0) clearAudio()
      state.error = failureText(error, t('pg.speechUnreachable'))
    }
  } finally {
    state.running = false
    controller = undefined
  }
  // 中途停止或出错时保留已生成的部分，已经离开或重新开始时不处理
  if (stream === undefined || state.stream !== stream) return
  if (chunks.length > 0) stream.file = URL.createObjectURL(audioFile(chunks, audioType))
  if (signal.aborted) endStream()
}

function stop(): void {
  controller?.abort()
}

// leave 在离开语音页时停止试听并暂停边收边播，生成继续进行
function leave(): void {
  stopPreview()
  if (state.stream?.playing) togglePlay()
}

async function preview(block: SpeechBlock): Promise<void> {
  const model = currentModel.value
  if (state.previewing === block.id) {
    stopPreview()
    return
  }
  stopPreview()
  if (model === undefined || block.text.trim() === '') return
  state.previewing = block.id
  state.previewLoading = block.id
  previewController = new AbortController()
  const signal = previewController.signal
  try {
    const audio: Uint8Array<ArrayBuffer>[] = []
    let type = ''
    await synthesize(model, [block], signal, (data, mimeType) => {
      audio.push(base64Bytes(data))
      type = mimeType
    })
    if (state.previewing !== block.id) return
    previewAudio ??= new Audio()
    previewAudio.onended = () => (state.previewing = '')
    previewAudio.onerror = () => (state.previewing = '')
    if (previewAudio.src) URL.revokeObjectURL(previewAudio.src)
    previewAudio.src = URL.createObjectURL(audioFile(audio, type))
    state.previewLoading = ''
    await previewAudio.play()
  } catch (error) {
    if (!signal.aborted) state.error = failureText(error, t('pg.speechUnreachable'))
    if (state.previewing === block.id) stopPreview()
  }
}

// codePrompt 返回示例代码使用的台词文本：分段风格模型采用官网 Transcript 格式，非分段风格模型与运行请求相同
function codePrompt(): string {
  if (!daikon.value) return legacyPrompt(state.blocks, multi.value)
  const lines = state.blocks.filter((block) => block.text.trim() !== '')
  const transcript = multi.value
    ? lines.map((block) => `${state.speakers[block.speaker]!.alias}: ${block.text}`).join('\n')
    : lines.map((block) => block.text).join('\n')
  return `## Transcript:\n${transcript}`
}

export function useSpeech() {
  return {
    state,
    models: computed(models),
    currentModel,
    voices,
    daikon,
    tags,
    styles,
    multi,
    openAIMulti,
    canRun,
    usedSpeakers,
    temperature,
    voiceDetail,
    voiceLabel,
    speakerName,
    ensureVoices,
    ensureModel,
    setModel,
    reset,
    newDialog,
    useVoice,
    close,
    useTemplate,
    addBlock,
    removeBlock,
    openAISpeechBody,
    codePrompt,
    run,
    stop,
    togglePlay,
    seek,
    preview,
    leave,
  }
}
