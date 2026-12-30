import { computed, reactive, watch } from 'vue'
import { serviceFetch } from '@/base'
import { jsonBody } from '@/api'
import { useConsole } from '@/console'
import { keepPage } from '@/desktop'
import { useI18n, type TranslationKey } from '@/i18n'
import { readPreference, writePreference } from '@/preference'
import type { Model, ThinkingLevel } from '@/types'
import { Capability, defaultChatModel, hasCode } from '../catalog'
import { apiKey, errorMessage, failureText } from '../request'
import { parseFunctions } from '../schema'
import { audioInput } from '../shell/preferences'
import { openLiveSocket, type LiveServerMessage } from './live-socket'
import { createPcmPlayer, pcmFormat } from './pcm-player'
import { base64Bytes, bytesToBase64, pcmToWav } from '../bytes'
import { startPcmCapture, type PcmCapture } from './pcm-capture'

type LiveVariant = 'conversation' | 'translation' | 'transcription'

// liveVariantOf 按能力码返回模型的会话形态：46 为实时翻译，77 为实时转录
function liveVariantOf(model: Model | undefined): LiveVariant {
  if (hasCode(model, Capability.SpeechTranslation)) return 'translation'
  if (model?.capabilities?.transcription_output) return 'transcription'
  return 'conversation'
}

export type LiveSource = 'mic' | 'camera' | 'screen' | 'tab'

// Camera 是一个可以切换到的摄像头，facing 为朝向，浏览器没有给出时为空
interface Camera {
  deviceId: string
  facing?: string
}

export interface LiveSettings {
  systemInstruction: string
  voice: string
  mediaResolution: 'low' | 'medium'
  thinkingLevel: ThinkingLevel | ''
  proactiveVideo: boolean
  maxContext: number
  targetContext: number
  functionCalling: boolean
  functionDeclarations: string
  automaticResponse: boolean
  googleSearch: boolean
  targetLanguage: string
  echoTargetLanguage: boolean
  languages: string[]
  customVocabulary: string[]
  smartTranscription: boolean
}

export type LivePart =
  | { type: 'text'; text: string }
  | { type: 'thought'; text: string }
  | { type: 'audio'; transcript: string; url: string; interrupted: boolean }
  | {
      type: 'call'
      id: string
      name: string
      args: Record<string, unknown>
      response: string
      generating: boolean
      sent: boolean
      cancelled: boolean
      error: string
      behavior: string
      willContinue: boolean
      responses: string[]
    }

// LiveTranscript 是翻译与转录面板中的一段转写，language 为大写的基础语言代码
interface LiveTranscript {
  text: string
  language: string
}

function baseLanguage(code: string): string {
  return code.split('-')[0]!.toUpperCase()
}

function groupByLanguage(chunks: readonly LiveTranscript[]): LiveTranscript[] {
  const paragraphs: LiveTranscript[] = []
  let language = ''
  let text = ''
  for (const chunk of chunks) {
    const next = chunk.language ? baseLanguage(chunk.language) : ''
    if (next !== language && language !== '') {
      paragraphs.push({ language, text })
      text = ''
    }
    language = next
    text += chunk.text
  }
  if (text || language) paragraphs.push({ language, text })
  return paragraphs
}

function firstLanguage(chunks: readonly LiveTranscript[]): string {
  const chunk = chunks.find((item) => item.language)
  return chunk ? baseLanguage(chunk.language) : ''
}

function segments<T>(items: readonly T[], starts: readonly number[]): T[][] {
  return starts.map((start, index) => items.slice(start, starts[index + 1] ?? items.length))
}

// inputParagraphs 返回输入转写面板的段落：按模型输出段切分后再按语言分段
export function inputParagraphs(): LiveTranscript[] {
  return segments(state.input, state.inputStarts).flatMap(groupByLanguage)
}

// outputParagraphs 返回输出转写面板的段落：每个输出段一段，对应输入含多种语言时按比例切分
export function outputParagraphs(): LiveTranscript[] {
  const inputs = segments(state.input, state.inputStarts)
  return segments(state.output, state.outputStarts).flatMap((output, index) => {
    const input = inputs[index] ?? []
    if (output.length === 0) return []
    if (input.length === 0 || groupByLanguage(input).length <= 1)
      return [{ language: firstLanguage(output), text: output.map((item) => item.text).join('') }]
    const cuts = [0]
    let language = ''
    input.forEach((chunk, position) => {
      const next = chunk.language ? baseLanguage(chunk.language) : ''
      if (next !== language && language !== '') cuts.push(position)
      language = next
    })
    return cuts.flatMap((cut, position) => {
      const end = position < cuts.length - 1 ? cuts[position + 1]! : input.length
      const part = output.slice(
        Math.round((cut / input.length) * output.length),
        Math.round((end / input.length) * output.length),
      )
      return part.length
        ? [{ language: firstLanguage(part), text: part.map((item) => item.text).join('') }]
        : []
    })
  })
}

export interface LiveTurn {
  id: number
  role: 'user' | 'model'
  parts: LivePart[]
}

type LiveStatus = 'idle' | 'connecting' | 'live' | 'ended'

// minContext 与 defaultMaxContext、defaultTargetContext 是官网 Session Context 滑块的下限与默认值
export const minContext = 16000
const defaultMaxContext = 104857
const defaultTargetContext = 52428

function defaultSettings(model: Model | undefined): LiveSettings {
  return {
    systemInstruction: '',
    voice: model?.default_voice ?? '',
    mediaResolution: 'medium',
    thinkingLevel: model?.capabilities?.thinking_level
      ? (model.default_thinking_level ?? 'MINIMAL')
      : '',
    proactiveVideo: false,
    maxContext: defaultMaxContext,
    targetContext: defaultTargetContext,
    functionCalling: false,
    functionDeclarations: '',
    automaticResponse: false,
    googleSearch: false,
    targetLanguage: model?.languages?.[0]?.code ?? 'en',
    echoTargetLanguage: false,
    languages: [],
    customVocabulary: [],
    smartTranscription: false,
  }
}

const state = reactive({
  model: '',
  settings: defaultSettings(undefined),
  turns: [] as LiveTurn[],
  input: [] as LiveTranscript[],
  output: [] as LiveTranscript[],
  inputStarts: [0],
  outputStarts: [0],
  status: 'idle' as LiveStatus,
  sources: [] as LiveSource[],
  preview: undefined as MediaStream | undefined,
  // cameras 在摄像头打开后读取，此前浏览器不给出全部设备
  cameras: [] as Camera[],
  interim: '',
  draft: '',
  error: '',
  // dropped 表示进行中的会话不是由用户结束，error 为断开的原因
  dropped: false,
  // denied 是打不开过的麦克风与摄像头，与官网一致保留到页面重新加载
  denied: [] as LiveSource[],
  disclaimer: false,
})

// 关闭桌面窗口时，连接中与进行中的会话、只存在于页面的对话与转写保留页面
keepPage(
  () =>
    state.status === 'connecting' ||
    state.status === 'live' ||
    state.turns.length > 0 ||
    state.input.length > 0 ||
    state.output.length > 0,
)

const disclaimerKey = 'live.disclaimerAcknowledged'
let disclaimerAcknowledged = readPreference(disclaimerKey, false, (value) => value === true)
let socket: WebSocket | undefined
let ready: Promise<boolean> | undefined
// settleReady 结束正在建立的会话的等待，disconnect 时以 false 结束
let settleReady: ((connected: boolean) => void) | undefined
// sessionEpoch 在每次 disconnect 时递增，取得采集流期间会话已结束时据此释放采集流
let sessionEpoch = 0
let sessionToken = ''
let reconnect = false
// timeLimit 表示上游已到达单次会话的时长上限
let timeLimit = false
let turnID = 0
let outputOpen = false
let modelAudio: Uint8Array<ArrayBuffer>[] = []
let audioRate = 24000
let capture: PcmCapture | undefined
let captureStream: MediaStream | undefined
let videoStream: MediaStream | undefined
let frameTimer = 0
const player = createPcmPlayer()

const currentModel = computed(() =>
  useConsole().models.value.find((model) => model.id === state.model),
)
const variant = computed(() => liveVariantOf(currentModel.value))

function canUpdate(code: number) {
  return computed(
    () =>
      state.status === 'live' &&
      variant.value === 'conversation' &&
      hasCode(currentModel.value, code),
  )
}
const canUpdateInstructions = canUpdate(Capability.UpdateInstructions)
const canUpdateTools = canUpdate(Capability.UpdateTools)

function selectModel(id: string): void {
  disconnect()
  state.model = id
  state.settings = defaultSettings(currentModel.value)
  state.turns = []
  clearTranscripts()
  clearError()
}

function resetSettings(): void {
  state.settings = defaultSettings(currentModel.value)
}

function lastTurn(role: LiveTurn['role']): LiveTurn {
  const last = state.turns.at(-1)
  if (last?.role === role) return last
  const turn: LiveTurn = { id: ++turnID, role, parts: [] }
  state.turns.push(turn)
  return state.turns.at(-1)!
}

function lastPart<T extends LivePart['type']>(
  role: LiveTurn['role'],
  type: T,
  create: () => Extract<LivePart, { type: T }>,
): Extract<LivePart, { type: T }> {
  const turn = lastTurn(role)
  const last = turn.parts.at(-1)
  if (last?.type === type) return last as Extract<LivePart, { type: T }>
  turn.parts.push(create())
  return turn.parts.at(-1) as Extract<LivePart, { type: T }>
}

function modelAudioPart(): Extract<LivePart, { type: 'audio' }> {
  return lastPart('model', 'audio', () => ({
    type: 'audio',
    transcript: '',
    url: '',
    interrupted: false,
  }))
}

function finishModelAudio(interrupted = false): void {
  if (modelAudio.length === 0) return
  const part = modelAudioPart()
  part.url = URL.createObjectURL(pcmToWav(modelAudio, audioRate))
  part.interrupted = interrupted
  modelAudio = []
}

function transcriptOf(message: LiveServerMessage): LiveTranscript {
  return {
    text: message.text ?? '',
    language: message.transcription?.language_code ?? '',
  }
}

// closeOutput 结束当前模型输出段，之后的输入转写归入下一段
function closeOutput(): void {
  if (!outputOpen) return
  outputOpen = false
  state.inputStarts.push(state.input.length)
}

function clearTranscripts(): void {
  state.input = []
  state.output = []
  state.inputStarts = [0]
  state.outputStarts = [0]
  outputOpen = false
}

function send(frame: Record<string, unknown>): boolean {
  if (socket?.readyState !== WebSocket.OPEN) return false
  socket.send(JSON.stringify(frame))
  return true
}

function notifyUpdate(ok: boolean, done: TranslationKey, failed: TranslationKey): void {
  useConsole().showNotice(useI18n().t(ok ? done : failed), ok ? 'success' : 'error')
}

function updateInstructions(): boolean {
  const ok = send({ type: 'context_update', system_instruction: state.settings.systemInstruction })
  notifyUpdate(ok, 'pg.liveInstructionsUpdated', 'pg.liveInstructionsUpdateFailed')
  return ok
}

function toolsUpdate(): { tools: unknown; google_search: boolean } {
  const settings = state.settings
  return {
    tools: settings.functionCalling ? JSON.parse(settings.functionDeclarations || '[]') : [],
    google_search: settings.googleSearch,
  }
}

let sentTools = ''

// 进行中的会话修改函数声明与 Google 搜索后，把工具整体更新给模型
watch(
  () => (canUpdateTools.value ? JSON.stringify(toolsUpdate()) : sentTools),
  (key) => {
    if (key === sentTools) return
    sentTools = key
    const ok = send({ type: 'context_update', ...(JSON.parse(key) as object) })
    notifyUpdate(ok, 'pg.liveToolsUpdated', 'pg.liveToolsUpdateFailed')
  },
)

function setupFrame(): Record<string, unknown> {
  const settings = state.settings
  const frame: Record<string, unknown> = { type: 'setup', model: state.model }
  if (sessionToken) frame.session_token = sessionToken
  if (variant.value === 'translation') {
    frame.input_modalities = ['audio']
    frame.output_modalities = ['audio']
    frame.translation = {
      target_language_code: settings.targetLanguage,
      echo_target_language: settings.echoTargetLanguage,
    }
    if (settings.voice) frame.voice = settings.voice
  } else if (variant.value === 'transcription') {
    frame.input_modalities = ['audio']
    frame.output_modalities = ['text']
    frame.transcription = {
      language_codes: settings.languages,
      custom_vocabulary: settings.customVocabulary,
      smart: settings.smartTranscription,
    }
    return frame
  } else {
    frame.input_modalities = ['text', 'audio', 'image']
    frame.output_modalities = ['audio']
    if (settings.voice) frame.voice = settings.voice
    frame.media_resolution = settings.mediaResolution
    if (settings.thinkingLevel) frame.thinking_level = settings.thinkingLevel.toLowerCase()
    if (settings.proactiveVideo) frame.proactive_video = true
    frame.context_window_compression = {
      trigger_tokens: settings.maxContext,
      target_tokens: settings.targetContext,
    }
    if (settings.googleSearch) frame.google_search = true
    if (settings.functionCalling) frame.tools = JSON.parse(settings.functionDeclarations || '[]')
  }
  if (settings.systemInstruction.trim()) frame.system_instruction = settings.systemInstruction
  return frame
}

function onMessage(message: LiveServerMessage): void {
  switch (message.type) {
    case 'session_resumption':
      if (message.session_token) sessionToken = message.session_token
      return
    case 'interim_input_transcription':
      state.interim = message.text ?? ''
      return
    case 'go_away':
      reconnect = sessionToken !== ''
      timeLimit = message.time_left === '0s'
      return
    case 'error':
      state.error =
        message.code === 'session_lost'
          ? useI18n().t('pg.streamLost')
          : (message.error ?? message.code ?? 'error')
      return
  }
  if (variant.value === 'conversation') onConversationMessage(message)
  else onTranscriptMessage(message)
}

function onConversationMessage(message: LiveServerMessage): void {
  switch (message.type) {
    case 'media':
      if (!message.data || !message.mime_type?.startsWith('audio/')) break
      modelAudio.push(base64Bytes(message.data))
      player.enqueue(modelAudio.at(-1)!, message.mime_type)
      audioRate = pcmFormat(message.mime_type).rate
      modelAudioPart()
      break
    case 'output_transcription':
      modelAudioPart().transcript += message.text ?? ''
      break
    case 'input_transcription':
      state.interim = ''
      lastPart('user', 'text', () => ({ type: 'text', text: '' })).text += message.text ?? ''
      break
    case 'text':
      lastPart('model', 'text', () => ({ type: 'text', text: '' })).text += message.text ?? ''
      break
    case 'thought':
      if (message.text)
        lastPart('model', 'thought', () => ({ type: 'thought', text: '' })).text += message.text
      break
    case 'provider':
      if (message.raw?.kind === 'reasoning' && message.raw.text)
        lastPart('model', 'thought', () => ({ type: 'thought', text: '' })).text += message.raw.text
      break
    case 'tool_call':
      if (message.tool_call) addCall(message.tool_call)
      break
    case 'tool_call_cancellation':
      for (const turn of state.turns)
        for (const part of turn.parts)
          if (part.type === 'call' && message.tool_call_ids?.includes(part.id))
            part.cancelled = true
      break
    case 'interrupted':
      player.interrupt()
      finishModelAudio(true)
      break
    case 'generation_complete':
    case 'turn_complete':
      finishModelAudio()
      break
  }
}

function onTranscriptMessage(message: LiveServerMessage): void {
  switch (message.type) {
    case 'media':
      if (message.data && message.mime_type?.startsWith('audio/'))
        player.enqueue(base64Bytes(message.data), message.mime_type)
      break
    case 'input_transcription':
      state.interim = ''
      state.input.push(transcriptOf(message))
      break
    case 'output_transcription':
    case 'text':
      if (!outputOpen) {
        if (state.output.length > 0) state.outputStarts.push(state.output.length)
        outputOpen = true
      }
      state.output.push(transcriptOf(message))
      break
    case 'interrupted':
      player.interrupt()
      closeOutput()
      break
    case 'generation_complete':
    case 'turn_complete':
      closeOutput()
      break
  }
}

// addCall 显示模型的函数调用，开启自动函数响应时生成响应填入输入框；behavior 取自同名函数声明
function addCall(call: NonNullable<LiveServerMessage['tool_call']>): void {
  const declaration = parseFunctions(state.settings.functionDeclarations).find(
    (item) => item.name === call.name,
  )
  const behavior = declaration?.extra?.behavior
  lastTurn('model').parts.push({
    type: 'call',
    id: call.id,
    name: call.name,
    args: call.arguments,
    response: '',
    generating: state.settings.automaticResponse,
    sent: false,
    cancelled: false,
    error: '',
    behavior: typeof behavior === 'string' ? behavior.toUpperCase() : '',
    willContinue: false,
    responses: [],
  })
  const part = state.turns.at(-1)!.parts.at(-1) as Extract<LivePart, { type: 'call' }>
  if (state.settings.automaticResponse) void answerCall(part)
}

// answerCall 用文本模型按函数声明为调用生成一份 JSON 响应
async function answerCall(part: Extract<LivePart, { type: 'call' }>): Promise<void> {
  const declaration = parseFunctions(state.settings.functionDeclarations).find(
    (item) => item.name === part.name,
  )
  const generator = defaultChatModel(useConsole().models.value)
  try {
    const response = await serviceFetch(
      `/v1beta/models/${generator?.id ?? 'gemini-flash-latest'}:generateContent`,
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'x-goog-api-key': apiKey() },
        body: jsonBody({
          contents: [
            {
              role: 'user',
              parts: [
                {
                  text: `Generate a realistic response for this function call as a JSON object.\nFunction declaration: ${JSON.stringify(declaration ?? { name: part.name })}\nCall arguments: ${JSON.stringify(part.args)}`,
                },
              ],
            },
          ],
          generationConfig: { responseMimeType: 'application/json' },
        }),
      },
    )
    if (!response.ok) throw new Error(await errorMessage(response))
    const result = (await response.json()) as {
      candidates?: { content?: { parts?: { text?: string; thought?: boolean }[] } }[]
    }
    part.response =
      result.candidates?.[0]?.content?.parts
        ?.filter((item) => !item.thought)
        .map((item) => item.text ?? '')
        .join('') ?? '{}'
  } catch (error) {
    part.error = failureText(error, useI18n().t('pg.functionResponseUnreachable'))
  } finally {
    part.generating = false
  }
}

// respond 把函数调用的响应发送给模型；Will continue 打开时保留输入框，之后可再次响应同一调用
function respond(part: Extract<LivePart, { type: 'call' }>): void {
  let content: unknown
  try {
    const value: unknown = JSON.parse(part.response)
    content =
      typeof value === 'object' && value !== null && !Array.isArray(value)
        ? value
        : { response: value }
  } catch {
    content = { response: part.response }
  }
  const willContinue = part.behavior === 'NON_BLOCKING' && part.willContinue
  send({
    type: 'tool_response',
    tool_responses: [
      { id: part.id, name: part.name, content, ...(willContinue ? { will_continue: true } : {}) },
    ],
  })
  if (willContinue) part.responses.push(part.response)
  else part.sent = true
}

function clearError(): void {
  state.error = ''
  state.dropped = false
}

// closeReason 返回连接在没有错误消息时关闭的原因
function closeReason(code: number): TranslationKey {
  if (timeLimit) return 'pg.streamTimeLimit'
  return code === 1000 ? 'pg.streamClosed' : 'pg.streamOffline'
}

// connect 打开会话并在 setup_complete 后返回 true，resuming 表示接续断开的会话
function connect(resuming = false): Promise<boolean> {
  if (ready) return ready
  clearError()
  state.status = 'connecting'
  timeLimit = false
  const frame = setupFrame()
  sentTools = JSON.stringify(toolsUpdate())
  ready = new Promise<boolean>((resolve) => {
    settleReady = resolve
    const current = openLiveSocket()
    socket = current
    current.onopen = () => current.send(JSON.stringify(frame))
    current.onmessage = (event) => {
      const message = JSON.parse(String(event.data)) as LiveServerMessage
      if (message.type === 'setup_complete') {
        state.status = 'live'
        resolve(true)
      }
      onMessage(message)
    }
    current.onclose = (event) => {
      if (socket !== current) return
      socket = undefined
      ready = undefined
      finishModelAudio()
      resolve(false)
      if (reconnect && state.status === 'live') {
        reconnect = false
        void connect(true)
        return
      }
      stopSources()
      state.dropped = resuming || state.status === 'live'
      if (state.dropped) state.error ||= useI18n().t(closeReason(event.code))
      state.status = state.status === 'connecting' && !state.error ? 'idle' : 'ended'
    }
  })
  return ready
}

function disconnect(): void {
  const current = socket
  socket = undefined
  ready = undefined
  sessionEpoch++
  settleReady?.(false)
  settleReady = undefined
  reconnect = false
  sessionToken = ''
  if (current) {
    if (current.readyState === WebSocket.OPEN) current.send(JSON.stringify({ type: 'close' }))
    current.close()
  }
  stopSources()
  player.interrupt()
  finishModelAudio()
  if (state.status !== 'idle') state.status = 'ended'
}

function newSession(): void {
  disconnect()
  state.turns = []
  clearTranscripts()
  state.interim = ''
  clearError()
  state.status = 'idle'
}

function requireDisclaimer(): boolean {
  if (disclaimerAcknowledged) return false
  state.disclaimer = true
  return true
}

// acknowledgeDisclaimer 记住确认并关闭对话框，与官网一样由用户再次运行
function acknowledgeDisclaimer(): void {
  disclaimerAcknowledged = true
  writePreference(disclaimerKey, true)
  state.disclaimer = false
}

// sendText 连接会话并发送文字，返回是否已发出
async function sendText(text: string): Promise<boolean> {
  const value = text.trim()
  if (value === '' || requireDisclaimer() || !(await connect())) return false
  await player.resume()
  lastTurn('user').parts.push({ type: 'text', text: value })
  send({ type: 'text', text: value })
  return true
}

function stopSources(): void {
  capture?.stop()
  capture = undefined
  for (const stream of [captureStream, videoStream])
    stream?.getTracks().forEach((track) => track.stop())
  captureStream = undefined
  videoStream = undefined
  window.clearInterval(frameTimer)
  state.sources = []
  state.preview = undefined
}

function stopSource(source: LiveSource): void {
  if (source === 'mic' || source === 'tab') {
    capture?.stop()
    capture = undefined
    captureStream?.getTracks().forEach((track) => track.stop())
    captureStream = undefined
    send({ type: 'media_end' })
  } else {
    window.clearInterval(frameTimer)
    videoStream?.getTracks().forEach((track) => track.stop())
    videoStream = undefined
    state.preview = undefined
  }
  state.sources = state.sources.filter((item) =>
    source === 'mic' || source === 'tab'
      ? item !== 'mic' && item !== 'tab'
      : item !== 'camera' && item !== 'screen',
  )
}

// startAudio 采集麦克风或标签页音频并按 16 kHz PCM 发送，替换正在采集的音频；采集启动期间被新的音频替换时释放本路
async function startAudio(stream: MediaStream, source: 'mic' | 'tab'): Promise<void> {
  if (stream.getAudioTracks().length === 0) {
    stream.getTracks().forEach((track) => track.stop())
    throw new Error(useI18n().t('pg.tabNoAudio'))
  }
  capture?.stop()
  capture = undefined
  captureStream?.getTracks().forEach((track) => track.stop())
  captureStream = stream
  const started = await startPcmCapture(new MediaStream(stream.getAudioTracks()), (data) =>
    send({ type: 'audio', mime_type: 'audio/pcm', data }),
  )
  if (captureStream !== stream) {
    started.stop()
    return
  }
  capture = started
  stream.getAudioTracks()[0]!.addEventListener('ended', () => stopSource(source))
  state.sources = [...state.sources.filter((item) => item !== 'mic' && item !== 'tab'), source]
}

// maxFrameBytes 是一帧 JPEG 的最大字节数，编码为 base64 后留在服务单条消息 8 MiB 的上限以内
const maxFrameBytes = 6_000_000

// sendFrame 把视频当前画面按给定尺寸编码为 JPEG 发出，超过 maxFrameBytes 时缩小后重新编码
function sendFrame(
  video: HTMLVideoElement,
  canvas: HTMLCanvasElement,
  width: number,
  height: number,
): void {
  canvas.width = width
  canvas.height = height
  canvas.getContext('2d')!.drawImage(video, 0, 0, width, height)
  canvas.toBlob(
    (blob) => {
      if (!blob) return
      if (blob.size > maxFrameBytes) {
        const scale = 0.95 * Math.sqrt(maxFrameBytes / blob.size)
        sendFrame(video, canvas, Math.floor(width * scale), Math.floor(height * scale))
        return
      }
      void blob.arrayBuffer().then((buffer) =>
        send({
          type: 'image',
          mime_type: 'image/jpeg',
          data: bytesToBase64(new Uint8Array(buffer)),
        }),
      )
    },
    'image/jpeg',
    0.8,
  )
}

// startVideo 预览摄像头或屏幕并替换正在采集的画面，每秒以原始尺寸发送一帧 JPEG
function startVideo(stream: MediaStream, source: 'camera' | 'screen'): void {
  window.clearInterval(frameTimer)
  videoStream?.getTracks().forEach((track) => track.stop())
  videoStream = stream
  state.preview = stream
  const video = document.createElement('video')
  video.muted = true
  video.srcObject = stream
  void video.play()
  const canvas = document.createElement('canvas')
  frameTimer = window.setInterval(() => {
    if (video.videoWidth === 0) return
    sendFrame(video, canvas, video.videoWidth, video.videoHeight)
  }, 1000)
  stream.getVideoTracks()[0]!.addEventListener('ended', () => stopSource(source))
  state.sources = [
    ...state.sources.filter((item) => item !== 'camera' && item !== 'screen'),
    source,
  ]
  if (source === 'camera') void readCameras()
}

// readCameras 读取可用的摄像头，与官网一样同一朝向只保留一个
async function readCameras(): Promise<void> {
  const cameras: Camera[] = []
  for (const device of await navigator.mediaDevices.enumerateDevices()) {
    if (device.kind !== 'videoinput') continue
    const facings = (device as InputDeviceInfo).getCapabilities?.().facingMode ?? []
    if (facings.length === 0) cameras.push({ deviceId: device.deviceId })
    for (const facing of facings)
      if (!cameras.some((camera) => camera.facing === facing))
        cameras.push({ deviceId: device.deviceId, facing })
  }
  state.cameras = cameras
}

// flipCamera 与官网一样换到朝向相反的摄像头，浏览器没有给出朝向时换到下一个；会话保持连接
async function flipCamera(): Promise<void> {
  const current = videoStream
  const track = current?.getVideoTracks()[0]
  if (!track || track.readyState === 'ended') return
  const { deviceId, facingMode } = track.getSettings()
  const facing = facingMode === 'user' ? 'environment' : 'user'
  const position = state.cameras.findIndex((camera) => camera.deviceId === deviceId)
  const next =
    state.cameras.find((camera) => camera.facing === facing) ??
    state.cameras[(position + 1) % state.cameras.length]
  // 手机同一时间只能打开一个摄像头
  track.stop()
  const stream = await openSource('camera', next)
  if (videoStream !== current) stream?.getTracks().forEach((item) => item.stop())
  else if (stream) startVideo(stream, 'camera')
  else stopSource('camera')
}

// openSource 打开一路实时输入的采集流，浏览器拒绝或没有设备时返回 undefined，麦克风与摄像头记入 denied；camera 为空时摄像头优先取后置
async function openSource(source: LiveSource, camera?: Camera): Promise<MediaStream | undefined> {
  try {
    if (source === 'mic') return await navigator.mediaDevices.getUserMedia({ audio: audioInput() })
    if (source === 'camera') {
      const { deviceId, facing = 'environment' } = camera ?? {}
      return await navigator.mediaDevices.getUserMedia({
        video: deviceId && !camera?.facing ? { deviceId } : { facingMode: { ideal: facing } },
      })
    }
    return await navigator.mediaDevices.getDisplayMedia({ video: true, audio: source === 'tab' })
  } catch {
    if ((source === 'mic' || source === 'camera') && !state.denied.includes(source))
      state.denied.push(source)
    return undefined
  }
}

async function toggleSource(source: LiveSource): Promise<void> {
  if (state.sources.includes(source)) {
    stopSource(source)
    return
  }
  if (requireDisclaimer()) return
  clearError()
  const epoch = sessionEpoch
  try {
    const stream = await openSource(source)
    if (!stream) return
    const connected = epoch === sessionEpoch && (await connect())
    if (connected) await player.resume()
    if (!connected || epoch !== sessionEpoch) {
      stream.getTracks().forEach((track) => track.stop())
      return
    }
    if (source === 'mic' || source === 'tab') {
      if (state.sources.includes('mic')) stopSource('mic')
      if (state.sources.includes('tab')) stopSource('tab')
      await startAudio(stream, source)
    } else {
      startVideo(stream, source)
      // 与官网一样，打开摄像头或屏幕共享时一并打开麦克风
      if (
        !state.sources.includes('mic') &&
        hasCode(currentModel.value, Capability.LiveMicrophone)
      ) {
        const mic = await openSource('mic')
        if (mic && epoch !== sessionEpoch) mic.getTracks().forEach((track) => track.stop())
        else if (mic) await startAudio(mic, 'mic')
      }
    }
  } catch (error) {
    state.error = error instanceof Error ? error.message : String(error)
  }
}

export function useLive() {
  return {
    state,
    currentModel,
    variant,
    canUpdateInstructions,
    canUpdateTools,
    updateInstructions,
    selectModel,
    resetSettings,
    sendText,
    requireDisclaimer,
    acknowledgeDisclaimer,
    toggleSource,
    flipCamera,
    disconnect,
    newSession,
    respond,
    setupFrame,
  }
}
