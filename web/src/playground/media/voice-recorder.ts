import { base64Bytes, bytesToBase64, pcmToWav } from '../bytes'
import { startPcmCapture } from './pcm-capture'

// RecordedAudio 是一段录好的音频：16 kHz 单声道 16 位 WAV 的 Base64、可直接播放的地址与整秒时长（至少 1 秒）
export interface RecordedAudio {
  data: string
  url: string
  seconds: number
}

// Recorder 是一路正在进行的录音，stop 结束录音并返回录音
export interface Recorder {
  stop(): Promise<RecordedAudio>
}

// MicrophoneProblem 是麦克风不可用的原因：没有设备、浏览器未授权、其他原因
export type MicrophoneProblem = 'missing' | 'denied' | 'failed'

// MicrophoneError 是录音无法开始时抛出的错误
export class MicrophoneError extends Error {
  constructor(readonly problem: MicrophoneProblem) {
    super(problem)
  }
}

const rate = 16000

// startRecording 请求麦克风并开始录音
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
