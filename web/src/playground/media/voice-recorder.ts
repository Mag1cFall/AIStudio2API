import { base64Bytes, bytesToBase64, pcmToWav } from '../bytes'
import { startPcmCapture } from './pcm-capture'

// RecordedAudio 是一段录好的音频：16 kHz 单声道 16 位 WAV 的 Base64、可直接播放的地址与整秒时长（至少 1 秒）
export interface RecordedAudio {
  data: string
  url: string
  seconds: number
}

export interface Recorder {
  stop(): Promise<RecordedAudio>
}

export type MicrophoneProblem = 'missing' | 'denied' | 'failed'

export class MicrophoneError extends Error {
  constructor(readonly problem: MicrophoneProblem) {
    super(problem)
  }
}

const rate = 16000

export async function startRecording(): Promise<Recorder> {
  if (!navigator.mediaDevices?.getUserMedia) throw new MicrophoneError('missing')
  let stream: MediaStream
  try {
    stream = await navigator.mediaDevices.getUserMedia({ audio: true })
  } catch (error) {
    const name = error instanceof Error ? error.name : ''
    if (name === 'NotFoundError' || name === 'DevicesNotFoundError')
      throw new MicrophoneError('missing')
    if (['NotAllowedError', 'PermissionDeniedError', 'SecurityError'].includes(name))
      throw new MicrophoneError('denied')
    throw new MicrophoneError('failed')
  }
  const chunks: Uint8Array<ArrayBuffer>[] = []
  const release = () => stream.getTracks().forEach((track) => track.stop())
  let capture
  try {
    capture = await startPcmCapture(stream, (chunk) => chunks.push(base64Bytes(chunk)))
  } catch {
    release()
    throw new MicrophoneError('failed')
  }
  return {
    async stop() {
      capture.stop()
      release()
      const wav = pcmToWav(chunks, rate)
      const bytes = new Uint8Array(await wav.arrayBuffer())
      if (bytes.length <= 44) throw new MicrophoneError('failed')
      return {
        data: bytesToBase64(bytes),
        url: URL.createObjectURL(wav),
        seconds: Math.max(1, Math.round((bytes.length - 44) / (rate * 2))),
      }
    },
  }
}
