import { ref } from 'vue'
import { serviceFetch } from '@/base'
import { apiKey, errorMessage } from '../request'

// CustomVoice 是本服务 /v1beta/voices 保存的一个自定义声音：描述（prompted）或由录音得出的描述（replicated）、生成时使用的预置音色与可选的试听音频
export interface CustomVoice {
  id: string
  type: string
  display_name?: string
  prompted?: { input: string; base_voice?: string }
  base_voice?: string
  sample_audio?: { data: string; mime_type: string }
}

// customVoices 是已保存的自定义声音，最新的在前
const customVoices = ref<CustomVoice[]>([])
// samples 是声音 ID 到试听音频 data 地址的缓存，创建与首次播放时写入，删除声音时清除
const samples = ref<Record<string, string>>({})

function headers(): Headers {
  const result = new Headers({ 'Content-Type': 'application/json' })
  const key = apiKey()
  if (key !== '') result.set('x-goog-api-key', key)
  return result
}

async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const response = await serviceFetch(`/v1beta/voices${path}`, { ...init, headers: headers() })
  if (!response.ok) throw new Error(await errorMessage(response))
  return (await response.json()) as T
}

function sampleURL(voice: CustomVoice): string {
  return `data:${voice.sample_audio!.mime_type};base64,${voice.sample_audio!.data}`
}

async function loadVoices(): Promise<void> {
  const result = await request<{ voices?: CustomVoice[] }>(
    '?type=prompted&type=replicated&page_size=1000',
  )
  customVoices.value = result.voices ?? []
}

function addVoice(voice: CustomVoice): CustomVoice {
  samples.value[voice.id] = sampleURL(voice)
  customVoices.value = [voice, ...customVoices.value.filter((item) => item.id !== voice.id)]
  return voice
}

// createVoice 以名称与描述创建一个自定义声音，baseVoice 非空时在该预置音色或自定义声音上按描述修改，返回带试听音频的声音
async function createVoice(
  displayName: string,
  input: string,
  model: string,
  signal: AbortSignal,
  baseVoice = '',
): Promise<CustomVoice> {
  return addVoice(
    await request<CustomVoice>('', {
      method: 'POST',
      body: JSON.stringify({
        store: true,
        voice: {
          type: 'prompted',
          display_name: displayName,
          model,
          prompted: { input, base_voice: baseVoice || undefined },
        },
      }),
      signal,
    }),
  )
}

// replicateVoice 以样本录音与确认录音（16 位 PCM WAV 的 Base64）创建一个复刻声音，返回带试听音频的声音
async function replicateVoice(
  displayName: string,
  model: string,
  source: string,
  consent: string,
  signal: AbortSignal,
): Promise<CustomVoice> {
  const audio = (data: string) => ({ data, mime_type: 'audio/wav' })
  return addVoice(
    await request<CustomVoice>('', {
      method: 'POST',
      body: JSON.stringify({
        voice: {
          type: 'replicated',
          display_name: displayName,
          model,
          replicated: { source_audio: audio(source), consent_audio: audio(consent) },
        },
      }),
      signal,
    }),
  )
}

async function improvePrompt(input: string): Promise<string> {
  return (
    await request<{ input: string }>(':improvePrompt', {
      method: 'POST',
      body: JSON.stringify({ input }),
    })
  ).input
}

async function deleteVoice(id: string): Promise<void> {
  await request(`/${encodeURIComponent(id)}`, { method: 'DELETE' })
  delete samples.value[id]
  customVoices.value = customVoices.value.filter((voice) => voice.id !== id)
}

async function voiceSample(id: string): Promise<string> {
  samples.value[id] ??= sampleURL(await request<CustomVoice>(`/${encodeURIComponent(id)}`))
  return samples.value[id]!
}

function customVoice(id: string): CustomVoice | undefined {
  return customVoices.value.find((voice) => voice.id === id)
}

export function useCustomVoices() {
  return {
    customVoices,
    samples,
    loadVoices,
    createVoice,
    replicateVoice,
    improvePrompt,
    deleteVoice,
    voiceSample,
    customVoice,
  }
}
