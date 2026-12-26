import { reactive } from 'vue'
import { newTurnID } from '../session'
import { openLiveSocket, type LiveServerMessage } from './live-socket'
import { base64Bytes } from '../bytes'
import { createPcmPlayer } from './pcm-player'

interface WeightedPrompt {
  id: string
  text: string
  weight: number
}

// MusicConfig 是 Gemini API LiveMusicGenerationConfig 的字段，空值不发送
export interface MusicConfig {
  temperature: number
  topK: number
  guidance: number
  seed: number | null
  bpm: number | null
  density: number | null
  brightness: number | null
  scale: string
  muteBass: boolean
  muteDrums: boolean
  onlyBassAndDrums: boolean
  musicGenerationMode: string
}

type RealtimeStatus = 'idle' | 'connecting' | 'loading' | 'playing' | 'paused'

// musicScales 是 LiveMusicGenerationConfig.scale 的取值
export const musicScales = [
  'C_MAJOR_A_MINOR',
  'D_FLAT_MAJOR_B_FLAT_MINOR',
  'D_MAJOR_B_MINOR',
  'E_FLAT_MAJOR_C_MINOR',
  'E_MAJOR_D_FLAT_MINOR',
  'F_MAJOR_D_MINOR',
  'G_FLAT_MAJOR_E_FLAT_MINOR',
  'G_MAJOR_E_MINOR',
  'A_FLAT_MAJOR_F_MINOR',
  'A_MAJOR_G_FLAT_MINOR',
  'B_FLAT_MAJOR_G_MINOR',
  'B_MAJOR_A_FLAT_MINOR',
] as const

// musicModes 是 LiveMusicGenerationConfig.musicGenerationMode 的取值
export const musicModes = ['QUALITY', 'DIVERSITY', 'VOCALIZATION'] as const

// promptSuggestions 是 Lyria RealTime 示例应用 PromptDJ 的提示词
export const promptSuggestions = [
  'Bossa Nova',
  'Chillwave',
  'Drum and Bass',
  'Post Punk',
  'Shoegaze',
  'Funk',
  'Chiptune',
  'Lush Strings',
  'Sparkling Arpeggios',
  'Staccato Rhythms',
  'Punchy Kick',
  'Dubstep',
  'K Pop',
  'Neo Soul',
  'Trip Hop',
  'Thrash',
]

function defaultConfig(): MusicConfig {
  return {
    temperature: 1.1,
    topK: 40,
    guidance: 4,
    seed: null,
    bpm: null,
    density: null,
    brightness: null,
    scale: '',
    muteBass: false,
    muteDrums: false,
    onlyBassAndDrums: false,
    musicGenerationMode: 'QUALITY',
  }
}

const state = reactive({
  prompts: [] as WeightedPrompt[],
  config: defaultConfig(),
  status: 'idle' as RealtimeStatus,
  error: '',
})
let socket: WebSocket | undefined
let ready = false
let promptTimer = 0
let configTimer = 0
let sentConfig = ''
const player = createPcmPlayer(48000, 1)

function send(frame: Record<string, unknown>): void {
  if (ready && socket?.readyState === WebSocket.OPEN) socket.send(JSON.stringify(frame))
}

function activePrompts(): { text: string; weight: number }[] {
  return state.prompts
    .filter((prompt) => prompt.text.trim() !== '')
    .map((prompt) => ({ text: prompt.text.trim(), weight: prompt.weight }))
}

function configFrame(): Record<string, unknown> {
  const config: Record<string, unknown> = {}
  for (const [key, value] of Object.entries(state.config))
    if (value !== null && value !== '') config[key] = value
  return config
}

function sendPrompts(): void {
  const prompts = activePrompts()
  if (prompts.length > 0) send({ type: 'music_prompts', weighted_prompts: prompts })
}

// sendConfig 发送生成参数；BPM 或调式变化时按 Lyria RealTime 规则重置上下文后生效
function sendConfig(): void {
  const config = configFrame()
  const previous = sentConfig ? (JSON.parse(sentConfig) as Record<string, unknown>) : {}
  sentConfig = JSON.stringify(config)
  send({ type: 'music_config', music_config: config })
  if (previous.bpm !== config.bpm || previous.scale !== config.scale) {
    if (state.status === 'playing' || state.status === 'loading') {
      player.interrupt()
      send({ type: 'playback', playback_control: 'reset_context' })
    }
  }
}

function promptsChanged(): void {
  window.clearTimeout(promptTimer)
  promptTimer = window.setTimeout(sendPrompts, 300)
}

function configChanged(): void {
  window.clearTimeout(configTimer)
  configTimer = window.setTimeout(sendConfig, 300)
}

function onMessage(message: LiveServerMessage): void {
  if (message.type === 'setup_complete') {
    ready = true
    sendPrompts()
    sentConfig = JSON.stringify(configFrame())
    send({ type: 'music_config', music_config: configFrame() })
    send({ type: 'playback', playback_control: 'play' })
    state.status = 'loading'
  } else if (message.type === 'media' && message.data && message.mime_type) {
    if (state.status === 'paused') return
    player.enqueue(base64Bytes(message.data), message.mime_type)
    state.status = 'playing'
  } else if (message.type === 'error') {
    state.error = message.error ?? message.code ?? 'error'
  }
}

function connect(model: string): void {
  state.error = ''
  state.status = 'connecting'
  ready = false
  const current = openLiveSocket()
  socket = current
  current.onopen = () =>
    current.send(
      JSON.stringify({
        type: 'setup',
        model,
        input_modalities: ['text'],
        output_modalities: ['audio'],
      }),
    )
  current.onmessage = (event) => onMessage(JSON.parse(String(event.data)) as LiveServerMessage)
  current.onclose = () => {
    if (socket !== current) return
    socket = undefined
    ready = false
    state.status = 'idle'
  }
}

async function play(model: string): Promise<void> {
  if (activePrompts().length === 0) return
  await player.resume()
  if (socket && ready) {
    send({ type: 'playback', playback_control: 'play' })
    state.status = 'loading'
    return
  }
  connect(model)
}

// pause 暂停播放，会话保持
async function pause(): Promise<void> {
  send({ type: 'playback', playback_control: 'pause' })
  player.interrupt()
  state.status = 'paused'
  await player.suspend()
}

function stop(): void {
  window.clearTimeout(promptTimer)
  window.clearTimeout(configTimer)
  send({ type: 'playback', playback_control: 'stop' })
  send({ type: 'close' })
  socket?.close()
  socket = undefined
  ready = false
  player.interrupt()
  state.status = 'idle'
}

function resetContext(): void {
  player.interrupt()
  send({ type: 'playback', playback_control: 'reset_context' })
}

function addPrompt(text = ''): void {
  state.prompts.push({ id: newTurnID(), text, weight: 1 })
  promptsChanged()
}

function removePrompt(index: number): void {
  state.prompts.splice(index, 1)
  promptsChanged()
}

function resetConfig(): void {
  state.config = defaultConfig()
  configChanged()
}

export function useRealtimeMusic() {
  return {
    state,
    activePrompts,
    configFrame,
    play,
    pause,
    stop,
    resetContext,
    addPrompt,
    removePrompt,
    promptsChanged,
    configChanged,
    resetConfig,
  }
}
