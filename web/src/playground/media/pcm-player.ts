// PcmPlayer 是按到达顺序连续播放 L16 PCM 音频块的播放器
interface PcmPlayer {
  enqueue(audio: Uint8Array, mimeType: string): void
  // remaining 返回已排队但还没有播放的秒数
  remaining(): number
  interrupt(): void
  suspend(): Promise<void>
  // resume 开始或继续播放，第一次在用户点击的处理函数中同步调用，浏览器据此允许发声
  resume(): Promise<void>
}

// pcmFormat 从 audio/l16;rate=48000;channels=2 这类 MIME 读取采样率与声道数
export function pcmFormat(mimeType: string): { rate: number; channels: number } {
  const parameters = new Map(
    mimeType
      .split(';')
      .slice(1)
      .map((item) => item.trim().split('=') as [string, string]),
  )
  return {
    rate: Number(parameters.get('rate') ?? 24000),
    channels: Number(parameters.get('channels') ?? 1),
  }
}

// createPcmPlayer 创建 PCM 播放器；sampleRate 是播放的采样率，lead 是开始或打断后首块之前预留的缓冲秒数
export function createPcmPlayer(sampleRate = 24000, lead = 0.1): PcmPlayer {
  let context: AudioContext | undefined
  let next = 0
  const sources = new Set<AudioBufferSourceNode>()

  // enqueue 解码一块 16 位小端 PCM 并接在已排队音频之后播放
  function enqueue(audio: Uint8Array, mimeType: string): void {
    const { rate, channels } = pcmFormat(mimeType)
    context ??= new AudioContext({ sampleRate })
    const samples = new DataView(audio.buffer, audio.byteOffset, audio.byteLength)
    const frames = Math.floor(audio.length / 2 / channels)
    if (frames === 0) return
    const buffer = context.createBuffer(channels, frames, rate)
    for (let channel = 0; channel < channels; channel++) {
      const data = buffer.getChannelData(channel)
      for (let frame = 0; frame < frames; frame++)
        data[frame] = samples.getInt16((frame * channels + channel) * 2, true) / 32768
    }
    const source = context.createBufferSource()
    source.buffer = buffer
    source.connect(context.destination)
    const start = next > context.currentTime ? next : context.currentTime + lead
    source.start(start)
    next = start + buffer.duration
    sources.add(source)
    source.onended = () => sources.delete(source)
  }

  function interrupt(): void {
    for (const source of sources) source.stop()
    sources.clear()
    next = 0
  }

  return {
    enqueue,
    remaining: () => (context === undefined ? 0 : Math.max(0, next - context.currentTime)),
    interrupt,
    suspend: async () => {
      await context?.suspend()
    },
    resume: async () => {
      context ??= new AudioContext({ sampleRate })
      await context.resume()
    },
  }
}
