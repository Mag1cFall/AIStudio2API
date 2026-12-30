import { socketURL } from '@/base'
import { apiKey } from '../request'

// LiveServerMessage 是本服务 /v1/live 的服务端帧
export interface LiveServerMessage {
  type: string
  text?: string
  mime_type?: string
  data?: string
  transcription?: { language_code?: string }
  tool_call?: { id: string; name: string; arguments: Record<string, unknown> }
  tool_call_ids?: string[]
  session_token?: string
  raw?: { kind?: string; text?: string }
  error?: string
  code?: string
  time_left?: string
}

export function openLiveSocket(): WebSocket {
  const url = socketURL('/v1/live')
  const key = apiKey()
  if (key !== '') url.searchParams.set('key', key)
  return new WebSocket(url)
}
