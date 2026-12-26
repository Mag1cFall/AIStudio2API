import type { ThinkingLevel } from '@/types'
import type { Tool } from './catalog'
import type { Protocol } from './protocols'
import type { ImageUpscale } from './upscale'

// Part 是 Gemini API 的内容片段
// fileName 在请求中写为 inlineData.displayName；tokenCount 仅用于界面显示，不随请求发送
export interface Part {
  text?: string
  thought?: boolean
  thoughtSignature?: string
  inlineData?: { mimeType: string; data: string; mediaId?: string; displayName?: string }
  fileData?: { mimeType?: string; fileUri: string }
  // deletedMedia 是已在图片页删除的生成图片的 MIME 类型，片段不再含 inlineData
  deletedMedia?: string
  functionCall?: { name: string; args?: Record<string, unknown>; id?: string }
  functionResponse?: { name: string; response: Record<string, unknown>; id?: string }
  executableCode?: { language: string; code: string }
  codeExecutionResult?: { outcome: string; output?: string }
  toolCall?: { toolType?: string; toolName?: string; args?: Record<string, unknown>; id?: string }
  toolResponse?: { toolType?: string; response?: Record<string, unknown>; id?: string }
  videoMetadata?: { startOffset?: string; endOffset?: string; fps?: number }
  mediaProcessing?: 'STATIC' | 'AGENTIC'
  fileName?: string
  fileExpires?: number
  tokenCount?: number
}

export interface Source {
  uri: string
  title: string
}

// Support 是依据中的一条支撑：end 为正文中该段结束处的 UTF-8 字节位置，chunks 为来源下标
export interface Support {
  end: number
  chunks: number[]
}

// Turn 是对话中的一轮，时长字段（duration、latency、thinking）单位均为毫秒
// 模型轮次另记录输出与思考 token、依据来源、错误、agent 标记及 Interactions 交互 ID
export interface Turn {
  id: string
  role: 'user' | 'model'
  parts: Part[]
  created: number
  duration?: number
  latency?: number
  lastOutput?: number
  firstOutputTokens?: number
  outputChunks?: number
  reasoningChunks?: number
  maxChunkGap?: number
  thinking?: number
  tokens?: number
  thoughtTokens?: number
  cachedTokens?: number
  finishReason?: string
  sources?: Source[]
  supports?: Support[]
  searchQueries?: string[]
  error?: string
  agent?: boolean
  interactionId?: string
  // upscale 是提高图片分辨率的用户轮次的目标档位，该轮只含原图
  upscale?: ImageUpscale
}

export type SafetyCategory =
  | 'HARM_CATEGORY_HARASSMENT'
  | 'HARM_CATEGORY_HATE_SPEECH'
  | 'HARM_CATEGORY_SEXUALLY_EXPLICIT'
  | 'HARM_CATEGORY_DANGEROUS_CONTENT'

export type SafetyThreshold =
  | 'OFF'
  | 'BLOCK_NONE'
  | 'BLOCK_ONLY_HIGH'
  | 'BLOCK_MEDIUM_AND_ABOVE'
  | 'BLOCK_LOW_AND_ABOVE'

// MediaResolution 是媒体分辨率，空字符串为模型默认
export type MediaResolution =
  | ''
  | 'MEDIA_RESOLUTION_LOW'
  | 'MEDIA_RESOLUTION_MEDIUM'
  | 'MEDIA_RESOLUTION_HIGH'

export type ImageOutput = 'IMAGE_TEXT' | 'IMAGE'

// ImageBackground 是生成图片的背景，空字符串由模型决定
export type ImageBackground = '' | 'opaque' | 'transparent'

export type ImageQuality = 'auto' | 'low' | 'medium' | 'high'

// EnvironmentSource 是 agent 环境中挂载的一个源：
// inline 为内联文件，gcs 与 repository 为 Source URL 指向的存储桶或仓库，target 为挂载路径
export interface EnvironmentSource {
  type: 'inline' | 'gcs' | 'repository'
  source: string
  target: string
  content: string
}

// EgressRule 是 agent 环境出站白名单的一条规则，headers 为注入匹配请求的 HTTP 请求头
export interface EgressRule {
  domain: string
  headers: { name: string; value: string }[]
}

// AgentEnvironment 是 agent 的运行环境：
// new 按 sources 与 rules 新建，existing 引用 id 指向的已有环境，produced 记录本对话产出的环境 ID
export interface AgentEnvironment {
  type: 'new' | 'existing'
  id: string
  produced?: string
  sources: EnvironmentSource[]
  rules: EgressRule[]
}

// RunSettings 是 Playground 运行设置，数值项为 null 时使用模型默认值
// thinkingBudget 为 -1 时由模型决定、0 时不思考；protocol 与 stream 决定请求使用的公开协议与是否流式
// agentModel 与 maxTotalTokens 是 Antigravity 所选的模型与 token 上限，空值为 agent 默认
// environment 是带远程环境的 agent 的运行环境
// thinkingSummaries、visualization 与 collaborativePlanning 是 Deep Research 的思考摘要、可视化与协作规划
export interface RunSettings {
  model: string
  protocol: Protocol
  stream: boolean
  systemInstruction: string
  temperature: number | null
  topP: number | null
  topK: number | null
  maxOutputTokens: number | null
  stopSequences: string[]
  thinkingLevel: ThinkingLevel | null
  thinkingBudget: number
  mediaResolution: MediaResolution
  safety: Record<SafetyCategory, SafetyThreshold>
  tools: Tool[]
  responseSchema: string
  functionDeclarations: string
  imageOutput: ImageOutput
  aspectRatio: string
  imageSize: string
  imageBackground: ImageBackground
  videoAspectRatio: string
  videoDuration: number | null
  videoResolution: string
  videoTask: string
  imageCount: number
  openAISize: string
  imageQuality: ImageQuality
  agentModel: string
  maxTotalTokens: number | null
  environment: AgentEnvironment
  thinkingSummaries: boolean
  visualization: boolean
  collaborativePlanning: boolean
}

export interface PaneData {
  settings: RunSettings
  turns: Turn[]
}

// CompareData 是对比模式的右侧窗格，sync 表示两侧系统指令同步
export interface CompareData extends PaneData {
  sync: boolean
}

export interface PromptData extends PaneData {
  compare?: CompareData
}
