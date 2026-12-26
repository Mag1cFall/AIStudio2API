import { serviceFetch } from '@/base'
import { useConsole } from '@/console'
import type { Model } from '@/types'
import {
  blobToBase64,
  hasCachedAttachmentBlob,
  loadAttachmentBlob,
  markDeletedMedia,
  MissingMedia,
} from './media-store'
import { Capability, hasCode, isAgent, isOmniModel, toolCodes, type Tool } from './catalog'
import type { Protocol } from './protocols'
import type { AgentEnvironment, Part, RunSettings, Source, Support, Turn } from './types'
import type { ImageUpscale } from './upscale'

export interface GenerateRequest {
  contents: { role: 'user' | 'model'; parts: Part[] }[]
  systemInstruction?: { parts: { text: string }[] }
  generationConfig: Record<string, unknown>
  safetySettings?: { category: string; threshold: string }[]
  tools?: Record<string, unknown>[]
  toolConfig?: { includeServerSideToolInvocations: boolean }
}

export const toolPayloads: Partial<Record<Tool, Record<string, unknown>>> = {
  code_execution: { codeExecution: {} },
  google_search: { googleSearch: {} },
  url_context: { urlContext: {} },
  google_maps: { googleMaps: {} },
}

function parseJSON(text: string): unknown {
  if (text.trim() === '') return undefined
  try {
    return JSON.parse(text) as unknown
  } catch {
    return undefined
  }
}

// requestContents 把对话轮次写为 contents：去掉思考正文、已删除的图片、出错的空轮次与附件的显示字段，Omni 与官网一样不发送视频设置
function requestContents(turns: readonly Turn[], omni: boolean): GenerateRequest['contents'] {
  return turns
    .map((turn) => ({
      role: turn.role,
      parts: turn.parts
        .filter(
          (part) =>
            part.deletedMedia === undefined &&
            !(part.thought && part.text !== undefined && !part.thoughtSignature),
        )
        .map((part) => (omni ? omitVideoSettings(apiPart(part)) : apiPart(part))),
    }))
    .filter((turn) => turn.parts.length > 0)
}

function omitVideoSettings({
  videoMetadata: _metadata,
  mediaProcessing: _mode,
  ...part
}: Part): Part {
  return part
}

// apiPart 返回去掉试用页显示字段与 mediaId 的片段：已上传 Drive 的附件只发送文件引用，内联附件的文件名写为 inlineData.displayName
export function apiPart({
  fileName,
  fileExpires: _fileExpires,
  tokenCount: _tokenCount,
  ...part
}: Part): Part {
  if (part.fileData !== undefined && part.inlineData !== undefined) {
    const { inlineData: _preview, ...uploaded } = part
    return uploaded
  }
  if (part.inlineData === undefined) return part
  const { mediaId: _mediaId, ...inline } = part.inlineData
  return {
    ...part,
    inlineData: fileName === undefined ? inline : { ...inline, displayName: fileName },
  }
}

function needsInlineHydration(part: Part): boolean {
  const inline = part.inlineData
  return (
    part.fileData === undefined &&
    inline !== undefined &&
    inline.data === '' &&
    (inline.mediaId !== undefined || hasCachedAttachmentBlob(inline))
  )
}

export async function hydratePart(part: Part, signal: AbortSignal | null = null): Promise<Part> {
  if (!needsInlineHydration(part)) return part
  const data = await blobToBase64(await loadAttachmentBlob(part, signal), signal)
  return { ...part, inlineData: { ...part.inlineData!, data } }
}

// hydrateRequestTurns 读入各轮次的内联媒体；模型生成的图片已在别处删除时标记为已删除，不中断生成
export function hydrateRequestTurns(
  turns: readonly Turn[],
  signal: AbortSignal | null = null,
): Promise<Turn[]> {
  return Promise.all(
    turns.map(async (turn) => {
      if (!turn.parts.some(needsInlineHydration)) return turn
      return {
        ...turn,
        parts: await Promise.all(
          turn.parts.map((part) =>
            hydratePart(part, signal).catch((error: unknown) => {
              if (turn.role !== 'model' || !(error instanceof MissingMedia)) throw error
              markDeletedMedia(part)
              return part
            }),
          ),
        ),
      }
    }),
  )
}

// contextTurns 与官网一样去掉提高分辨率的用户轮次与其后的图片，它们不进入之后请求的上下文
export function contextTurns(turns: readonly Turn[]): Turn[] {
  return turns.filter(
    (turn, index) =>
      turn.upscale === undefined &&
      !(turn.role === 'model' && turns[index - 1]?.upscale !== undefined),
  )
}

// upscaleRequest 返回把一张图片提高到指定分辨率的请求
export function upscaleRequest(turns: readonly Turn[], size: ImageUpscale): GenerateRequest {
  return {
    contents: requestContents(turns, false),
    generationConfig: { imageConfig: { task: 'UPSCALE', imageSize: size } },
  }
}

// buildRequest 按模型能力把运行设置写为 Gemini API 请求，模型不支持的设置不发送，采样参数按所设值发送
export function buildRequest(
  settings: RunSettings,
  model: Model | undefined,
  turns: readonly Turn[],
): GenerateRequest {
  const config: Record<string, unknown> = {}
  if (settings.temperature !== null) config.temperature = settings.temperature
  if (settings.topP !== null) config.topP = settings.topP
  if (settings.topK !== null) config.topK = settings.topK
  if (hasCode(model, Capability.MaxOutputTokens) && settings.maxOutputTokens !== null)
    config.maxOutputTokens = settings.maxOutputTokens
  if (hasCode(model, Capability.StopSequences) && settings.stopSequences.length > 0)
    config.stopSequences = settings.stopSequences
  if (hasCode(model, Capability.MediaResolution) && settings.mediaResolution !== '')
    config.mediaResolution = settings.mediaResolution
  if (hasCode(model, Capability.ThinkingLevel)) {
    config.thinkingConfig = {
      includeThoughts: true,
      ...(settings.thinkingLevel === null ? {} : { thinkingLevel: settings.thinkingLevel }),
    }
  } else if (hasCode(model, Capability.ThinkingBudget)) {
    config.thinkingConfig = {
      includeThoughts: true,
      ...(settings.thinkingBudget === -1 ? {} : { thinkingBudget: settings.thinkingBudget }),
    }
  } else if (hasCode(model, Capability.Thinking)) {
    config.thinkingConfig = { includeThoughts: true }
  }
  if (hasCode(model, Capability.ImageRoute)) {
    config.responseModalities = settings.imageOutput === 'IMAGE' ? ['IMAGE'] : ['IMAGE', 'TEXT']
    const imageConfig: Record<string, string> = {}
    if (model?.capabilities?.aspect_ratio && settings.aspectRatio !== '')
      imageConfig.aspectRatio = settings.aspectRatio
    if (model?.capabilities?.output_resolution && settings.imageSize !== '')
      imageConfig.imageSize = settings.imageSize
    if (hasCode(model, Capability.ImageBackground) && settings.imageBackground !== '')
      imageConfig.background = settings.imageBackground
    if (Object.keys(imageConfig).length > 0) config.imageConfig = imageConfig
  }
  if (model?.capability_options?.video_tasks) {
    const video: Record<string, string> = {}
    if (settings.videoAspectRatio !== '') video.aspectRatio = settings.videoAspectRatio
    if (settings.videoDuration !== null) video.duration = `${settings.videoDuration}s`
    if (settings.videoResolution !== '') video.resolution = settings.videoResolution
    config.responseFormat = [{ video }]
    if (settings.videoTask !== '') config.videoConfig = { task: settings.videoTask }
  }
  const enabled = settings.tools.filter((tool) => hasCode(model, toolCodes[tool]))
  if (enabled.includes('structured_output')) {
    config.responseMimeType = 'application/json'
    const schema = parseJSON(settings.responseSchema)
    if (schema !== undefined) config.responseSchema = schema
  }
  const tools: Record<string, unknown>[] = []
  for (const tool of enabled) {
    const payload = toolPayloads[tool]
    if (payload) tools.push({ ...payload })
  }
  if (enabled.includes('image_search')) {
    const searchTypes = {
      ...(enabled.includes('google_search') ? { webSearch: {} } : {}),
      imageSearch: {},
    }
    const search = tools.find((tool) => 'googleSearch' in tool)
    if (search) search.googleSearch = { searchTypes }
    else tools.push({ googleSearch: { searchTypes } })
  }
  if (enabled.includes('function_declarations')) {
    const declarations = parseJSON(settings.functionDeclarations)
    if (Array.isArray(declarations) && declarations.length > 0)
      tools.push({ functionDeclarations: declarations })
  }
  const request: GenerateRequest = {
    contents: requestContents(turns, isOmniModel(model)),
    generationConfig: config,
  }
  if (settings.systemInstruction.trim() !== '' && hasCode(model, Capability.SystemInstruction)) {
    request.systemInstruction = { parts: [{ text: settings.systemInstruction }] }
  }
  if (hasCode(model, Capability.SafetySettings)) {
    request.safetySettings = Object.entries(settings.safety).map(([category, threshold]) => ({
      category,
      threshold,
    }))
  }
  if (tools.length > 0) request.tools = tools
  // Agent 模式要求返回搜索、网址读取等服务端工具步骤，按发生顺序显示
  if (enabled.includes('code_execution'))
    request.toolConfig = { includeServerSideToolInvocations: true }
  return request
}

export function agentFields(
  settings: RunSettings,
  model: Model | undefined,
): Record<string, unknown> | undefined {
  const config = agentConfig(settings, model)
  const environment = hasCode(model, Capability.RemoteEnvironment)
    ? agentEnvironment(settings.environment)
    : undefined
  if (config === undefined && environment === undefined) return undefined
  return {
    ...(config !== undefined && { agent_config: config }),
    ...(environment !== undefined && { environment }),
  }
}

// agentConfig 按官方 Interactions REST 生成 agent_config：
// - Antigravity 写出所选模型与 token 上限，两者均未设置时不发送
// - Deep Research 按思考摘要、可视化与协作规划能力码写出对应字段，其余模型不发送
function agentConfig(
  settings: RunSettings,
  model: Model | undefined,
): Record<string, unknown> | undefined {
  if (model === undefined || !isAgent(model)) return undefined
  if (model.agent_model !== undefined) {
    if (settings.agentModel === '' && settings.maxTotalTokens === null) return undefined
    return {
      type: 'antigravity',
      ...(settings.agentModel !== '' && { model: settings.agentModel }),
      ...(settings.maxTotalTokens !== null && {
        max_total_tokens: String(settings.maxTotalTokens),
      }),
    }
  }
  const config: Record<string, unknown> = {}
  if (hasCode(model, Capability.ThinkingSummaries))
    config.thinking_summaries = settings.thinkingSummaries ? 'auto' : 'none'
  if (hasCode(model, Capability.Visualization))
    config.visualization = settings.visualization ? 'auto' : 'off'
  if (hasCode(model, Capability.CollaborativePlanning) && settings.collaborativePlanning)
    config.collaborative_planning = true
  return Object.keys(config).length > 0 ? { type: 'deep-research', ...config } : undefined
}

// agentEnvironment 按官方 Interactions REST 生成运行环境：
// 已有环境仅发环境 ID；新环境在存在源或白名单规则时生成 remote 对象，无规则时省略 network
function agentEnvironment(
  environment: AgentEnvironment,
): string | Record<string, unknown> | undefined {
  if (environment.type === 'existing') return environment.id.trim() || undefined
  const sources = environment.sources
  const allowlist = environment.rules
    .filter((rule) => rule.domain.trim() !== '')
    .map((rule) => {
      const headers = rule.headers.filter((header) => header.name.trim() !== '')
      return {
        domain: rule.domain.trim(),
        ...(headers.length > 0 && {
          transform: Object.fromEntries(
            headers.map((header) => [header.name.trim(), header.value]),
          ),
        }),
      }
    })
  if (sources.length === 0 && allowlist.length === 0) return undefined
  return {
    type: 'remote',
    ...(sources.length > 0 && {
      sources: sources.map((source) =>
        source.type === 'inline'
          ? { type: 'inline', target: source.target, content: source.content }
          : { type: source.type, source: source.source, target: source.target },
      ),
    }),
    ...(allowlist.length > 0 && { network: { allowlist } }),
  }
}

// continuation 按官网规则选取 Interactions 续接起点：
// 使用 Interactions 且末个模型轮含交互 ID 时以该 ID 续接并仅发送其后轮次，否则发送全部轮次
export function continuation(
  protocol: Protocol,
  turns: readonly Turn[],
): { previous: string | undefined; turns: readonly Turn[] } {
  const index = turns.map((turn) => turn.role).lastIndexOf('model')
  const previous = protocol === 'interactions' ? turns[index]?.interactionId : undefined
  return { previous, turns: previous === undefined ? turns : turns.slice(index + 1) }
}

// StreamUpdate 是一次流式事件带来的变化，interactionId 与 environmentId 是 Interactions 完成时的交互 ID 与远程环境 ID
export interface StreamUpdate {
  parts: Part[]
  interactionId?: string
  environmentId?: string
  finishReason?: string
  tokens?: number
  thoughtTokens?: number
  promptTokens?: number
  cachedTokens?: number
  sources?: Source[]
  supports?: Support[]
  searchQueries?: string[]
}

// failureText 返回请求失败的说明：未能连接服务时为 unreachable，其余为 failed，其中的 {detail} 换成错误原文
export function failureText(error: unknown, unreachable: string, failed = '{detail}'): string {
  const detail = error instanceof Error ? error.message : String(error)
  return (error instanceof TypeError ? unreachable : failed).replace('{detail}', detail)
}

export function apiKey(): string {
  return (useConsole().config.value?.proxy_api_key ?? '').split(',')[0]!.trim()
}

// errorMessage 读取 Gemini API 错误正文中的说明，Interactions 的错误正文是数组包装的
export async function errorMessage(response: Response): Promise<string> {
  const text = await response.text()
  try {
    const parsed = JSON.parse(text) as
      | { error?: { message?: string } }
      | { error?: { message?: string } }[]
    const value = Array.isArray(parsed) ? parsed[0] : parsed
    return value?.error?.message ?? text
  } catch {
    return text || response.statusText
  }
}

interface GeminiChunk {
  error?: { code?: number; message?: string }
  candidates?: {
    content?: { parts?: Part[] }
    finishReason?: string
    groundingMetadata?: {
      groundingChunks?: {
        web?: { uri?: string; title?: string }
        maps?: { uri?: string; title?: string }
      }[]
      groundingSupports?: { segment?: { endIndex?: number }; groundingChunkIndices?: number[] }[]
      webSearchQueries?: string[]
    }
  }[]
  promptFeedback?: { blockReason?: string }
  usageMetadata?: {
    promptTokenCount?: number
    cachedContentTokenCount?: number
    candidatesTokenCount?: number
    thoughtsTokenCount?: number
  }
}

export function streamUpdate(raw: unknown): StreamUpdate {
  const value = raw as GeminiChunk
  const candidate = value.candidates?.[0]
  const update: StreamUpdate = { parts: candidate?.content?.parts ?? [] }
  const reason = candidate?.finishReason ?? value.promptFeedback?.blockReason
  if (reason) update.finishReason = reason
  const usage = value.usageMetadata
  if (usage?.candidatesTokenCount !== undefined || usage?.thoughtsTokenCount !== undefined) {
    update.tokens = (usage.candidatesTokenCount ?? 0) + (usage.thoughtsTokenCount ?? 0)
  }
  if (usage?.thoughtsTokenCount !== undefined) update.thoughtTokens = usage.thoughtsTokenCount
  if (usage?.promptTokenCount !== undefined) update.promptTokens = usage.promptTokenCount
  if (usage?.cachedContentTokenCount !== undefined)
    update.cachedTokens = usage.cachedContentTokenCount
  const grounding = candidate?.groundingMetadata
  if (grounding?.groundingChunks) {
    update.sources = grounding.groundingChunks
      .map((chunk) => chunk.web ?? chunk.maps)
      .map((item) => ({ uri: item?.uri ?? '', title: item?.title ?? item?.uri ?? '' }))
  }
  if (grounding?.groundingSupports) {
    update.supports = grounding.groundingSupports
      .filter((support) => support.segment?.endIndex !== undefined)
      .map((support) => ({
        end: support.segment!.endIndex!,
        chunks: support.groundingChunkIndices ?? [],
      }))
  }
  if (grounding?.webSearchQueries) update.searchQueries = grounding.webSearchQueries
  return update
}

// appendParts 把新片段并入轮次：相邻同类文本合并，思考签名附到前一片段
export function appendParts(parts: Part[], incoming: readonly Part[]): void {
  for (const part of incoming) {
    const last = parts.at(-1)
    if (
      part.text !== undefined &&
      last?.text !== undefined &&
      Boolean(last.thought) === Boolean(part.thought)
    ) {
      last.text += part.text
      if (part.thoughtSignature) last.thoughtSignature = part.thoughtSignature
      continue
    }
    if (part.text === '' && part.thoughtSignature && last) {
      last.thoughtSignature = part.thoughtSignature
      continue
    }
    parts.push({ ...part })
  }
}

export interface TokenCountResult {
  totalTokens: number
  systemTokens?: number
  contentTokens?: number[]
}

interface RawTokenPart {
  partTokens?: number[]
  roleTokens?: number
}

function sumTokenPart(item: RawTokenPart | undefined): number | undefined {
  if (!item || (item.partTokens === undefined && item.roleTokens === undefined)) return undefined
  return (item.partTokens ?? []).reduce((sum, count) => sum + count, 0) + (item.roleTokens ?? 0)
}

export async function countTokensDetailed(
  modelID: string,
  apiKey: string,
  request: GenerateRequest,
  signal: AbortSignal,
): Promise<TokenCountResult> {
  const headers = new Headers({ 'Content-Type': 'application/json' })
  if (apiKey !== '') headers.set('x-goog-api-key', apiKey)
  const response = await serviceFetch(`/v1beta/models/${encodeURIComponent(modelID)}:countTokens`, {
    method: 'POST',
    headers,
    signal,
    body: JSON.stringify({
      generateContentRequest: { model: `models/${modelID}`, ...request },
    }),
  })
  if (!response.ok) throw new Error(await errorMessage(response))
  const value = (await response.json()) as {
    totalTokens?: number
    systemInstructionsTokens?: RawTokenPart
    contentTokens?: RawTokenPart[]
  }
  const systemTokens = sumTokenPart(value.systemInstructionsTokens)
  const contentTokens = value.contentTokens?.map((item) => sumTokenPart(item) ?? 0)
  return {
    totalTokens: value.totalTokens ?? 0,
    ...(systemTokens !== undefined && { systemTokens }),
    ...(contentTokens !== undefined && { contentTokens }),
  }
}

export async function countTokens(
  modelID: string,
  apiKey: string,
  request: GenerateRequest,
  signal: AbortSignal,
): Promise<number> {
  const result = await countTokensDetailed(modelID, apiKey, request, signal)
  return result.totalTokens
}
