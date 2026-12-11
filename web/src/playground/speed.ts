export type SpeedWarning = 'buffered' | 'stalled'
export type SpeedNote = 'whole_request'

export interface RequestSpeedInput {
  durationMs: number
  firstEventMs?: number | undefined
  lastOutputMs?: number | undefined
  queueMs?: number | undefined
  proofMs?: number | undefined
  attemptCount?: number | undefined
  reasoningTokens?: number | undefined
  replyTokens: number
  firstOutputTokens?: number | undefined
  outputChunks?: number | undefined
  reasoningChunks?: number | undefined
  maxChunkGapMs?: number | undefined
  toolCalls?: number | undefined
  nonStream?: boolean | undefined
}

export interface RequestSpeedResult {
  tokensPerSecond?: number
  warning?: SpeedWarning
  note?: SpeedNote
}

const SHORT_WINDOW_MS = 500
const MIN_STREAM_CHUNKS = 3
const BUFFERED_SPAN_RATIO = 0.35
const BUFFERED_MULTIPLIER = 2.5
const BUFFERED_MAX_WINDOW_MS = 5000
const BUFFERED_HIGH_TPS = 400
const BUFFERED_CHUNK_TOKENS = 120
const STALL_HARD_MS = 10000
const STALL_MIN_MS = 5000
const STALL_SPAN_RATIO = 0.35

// computeRequestSpeed 与后端 api.ComputeRequestSpeed 使用同一公式与判据，算出平均输出速度及异常警示码或口径说明码
// 约束：前端运行统计拿不到排队与 proof 耗时，这两个字段按 0 处理，同一请求在请求日志与运行统计中可能显示不同数值
export function computeRequestSpeed(input: RequestSpeedInput): RequestSpeedResult {
  const reasoning = input.reasoningTokens ?? 0
  const reply = input.replyTokens
  const output = reasoning + reply
  if (output <= 0 || input.durationMs <= 0) return {}

  const firstEventMs = input.firstEventMs ?? 0
  let endMs = input.durationMs
  if (
    input.lastOutputMs !== undefined &&
    input.lastOutputMs > 0 &&
    input.lastOutputMs <= input.durationMs &&
    (firstEventMs <= 0 || input.lastOutputMs >= firstEventMs)
  ) {
    endMs = input.lastOutputMs
  }
  let upstreamMs = endMs
  const queueMs = input.queueMs ?? 0
  if (queueMs > 0 && queueMs < endMs) upstreamMs = endMs - queueMs
  const proofMs = input.proofMs ?? 0
  if ((input.attemptCount ?? 0) === 0 && proofMs > 0 && proofMs < upstreamMs) {
    upstreamMs -= proofMs
  }
  if (upstreamMs < 1) upstreamMs = Math.max(1, endMs)
  const effectiveTps = output / (upstreamMs / 1000)

  const streamMs = firstEventMs > 0 && endMs > firstEventMs ? endMs - firstEventMs : 0
  const chunks = input.outputChunks ?? 0
  const reasoningChunks = input.reasoningChunks ?? 0
  const firstOutput = input.firstOutputTokens ?? 0
  const delta = output - firstOutput
  const nonStreamThinking = reasoning > 0 && chunks > 0 && reasoningChunks < MIN_STREAM_CHUNKS

  if (
    input.nonStream ||
    (input.toolCalls ?? 0) > 0 ||
    nonStreamThinking ||
    firstEventMs <= 0 ||
    streamMs <= 0 ||
    delta <= 0 ||
    (chunks > 0 && chunks < MIN_STREAM_CHUNKS)
  ) {
    return { tokensPerSecond: effectiveTps, note: 'whole_request' }
  }

  const streamTps = delta / (streamMs / 1000)
  if (streamMs < SHORT_WINDOW_MS) {
    if (streamTps > BUFFERED_HIGH_TPS) {
      return { tokensPerSecond: effectiveTps, warning: 'buffered' }
    }
    return { tokensPerSecond: effectiveTps, note: 'whole_request' }
  }

  const bufferedWindow = streamMs < BUFFERED_MAX_WINDOW_MS || streamTps > BUFFERED_HIGH_TPS
  if (
    bufferedWindow &&
    streamMs < BUFFERED_SPAN_RATIO * upstreamMs &&
    streamTps > BUFFERED_MULTIPLIER * effectiveTps
  ) {
    const chunkBurst =
      chunks === 0 || delta / Math.max(chunks - 1, 1) > BUFFERED_CHUNK_TOKENS || reasoning > 0
    if (chunkBurst) return { tokensPerSecond: effectiveTps, warning: 'buffered' }
  }

  const maxGap = input.maxChunkGapMs ?? 0
  if (
    maxGap >= STALL_HARD_MS ||
    (maxGap >= STALL_MIN_MS && maxGap >= STALL_SPAN_RATIO * streamMs)
  ) {
    return { tokensPerSecond: streamTps, warning: 'stalled' }
  }
  return { tokensPerSecond: streamTps }
}
