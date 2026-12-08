import { ref } from 'vue'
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

// headers 返回带本服务 API key 的请求头
function headers(): Headers {
  const result = new Headers({ 'Content-Type': 'application/json' })
  const key = apiKey()
  if (key !== '') result.set('x-goog-api-key', key)
  return result
}

// request 调用 /v1beta/voices，非 2xx 时抛出服务说明
async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const response = await fetch(`/v1beta/voices${path}`, { ...init, headers: headers() })
  if (!response.ok) throw new Error(await errorMessage(response))
  return (await response.json()) as T
}

// sampleURL 返回声音试听音频的 data 地址
function sampleURL(voice: CustomVoice): string {
  return `data:${voice.sample_audio!.mime_type};base64,${voice.sample_audio!.data}`
}

// loadVoices 读取已保存的自定义声音
async function loadVoices(): Promise<void> {
  const result = await request<{ voices?: CustomVoice[] }>(
    '?type=prompted&type=replicated&page_size=1000',
  )
  customVoices.value = result.voices ?? []
}

// addVoice 把新创建的声音写入列表与试听缓存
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

// improvePrompt 把声音描述改写得更具体
async function improvePrompt(input: string): Promise<string> {
  return (
    await request<{ input: string }>(':improvePrompt', {
      method: 'POST',
      body: JSON.stringify({ input }),
    })
  ).input
}

// deleteVoice 删除一个自定义声音
async function deleteVoice(id: string): Promise<void> {
  await request(`/${encodeURIComponent(id)}`, { method: 'DELETE' })
  delete samples.value[id]
  customVoices.value = customVoices.value.filter((voice) => voice.id !== id)
}

// voiceSample 返回自定义声音试听音频的 data 地址，缓存中没有时读取
async function voiceSample(id: string): Promise<string> {
  samples.value[id] ??= sampleURL(await request<CustomVoice>(`/${encodeURIComponent(id)}`))
  return samples.value[id]!
}

// customVoice 返回 ID 对应的自定义声音
function customVoice(id: string): CustomVoice | undefined {
  return customVoices.value.find((voice) => voice.id === id)
}

// useCustomVoices 返回自定义声音列表、试听地址缓存与操作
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
