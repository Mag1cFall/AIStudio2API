import { ref } from 'vue'
import { apiKey, errorMessage } from '../request'

// CustomVoice 是本服务 /v1beta/voices 保存的一个自定义声音：描述、生成时使用的预置音色与可选的试听音频
export interface CustomVoice {
  id: string
  type: string
  display_name?: string
  prompted?: { input: string }
  base_voice?: string
  sample_audio?: { data: string; mime_type: string }
}

// customVoices 是已保存的自定义声音，最新的在前
const customVoices = ref<CustomVoice[]>([])
// samples 按声音 ID 缓存试听音频的 data 地址
const samples = new Map<string, string>()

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
  const result = await request<{ voices?: CustomVoice[] }>('?type=prompted&page_size=1000')
  customVoices.value = result.voices ?? []
}

// createVoice 以名称与描述创建一个自定义声音，返回带试听音频的声音
async function createVoice(
  displayName: string,
  input: string,
  model: string,
  signal: AbortSignal,
): Promise<CustomVoice> {
  const voice = await request<CustomVoice>('', {
    method: 'POST',
    body: JSON.stringify({
      store: true,
      voice: { type: 'prompted', display_name: displayName, model, prompted: { input } },
    }),
    signal,
  })
  samples.set(voice.id, sampleURL(voice))
  customVoices.value = [voice, ...customVoices.value.filter((item) => item.id !== voice.id)]
  return voice
}

// deleteVoice 删除一个自定义声音
async function deleteVoice(id: string): Promise<void> {
  await request(`/${encodeURIComponent(id)}`, { method: 'DELETE' })
  samples.delete(id)
  customVoices.value = customVoices.value.filter((voice) => voice.id !== id)
}

// voiceSample 返回自定义声音试听音频的 data 地址，首次播放时读取
async function voiceSample(id: string): Promise<string> {
  const cached = samples.get(id)
  if (cached) return cached
  const url = sampleURL(await request<CustomVoice>(`/${encodeURIComponent(id)}`))
  samples.set(id, url)
  return url
}

// customVoice 返回 ID 对应的自定义声音
function customVoice(id: string): CustomVoice | undefined {
  return customVoices.value.find((voice) => voice.id === id)
}

// useCustomVoices 返回自定义声音列表与操作
export function useCustomVoices() {
  return { customVoices, loadVoices, createVoice, deleteVoice, voiceSample, customVoice }
}
