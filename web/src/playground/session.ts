import {
  computed,
  effectScope,
  hasInjectionContext,
  inject,
  markRaw,
  provide,
  reactive,
  ref,
  shallowReactive,
  shallowRef,
  toRaw,
  watch,
  type InjectionKey,
} from 'vue'
import { api, ApiError } from '@/api'
import { useConsole } from '@/console'
import { keepPage } from '@/desktop'
import { useI18n } from '@/i18n'
import { truncateCodePoints } from '@/text'
import type { Model, PromptInput, SavedPrompt, SystemInstructionPreset } from '@/types'
import {
  copyAttachmentBlob,
  hasCachedAttachmentBlob,
  hasSameAttachmentBlob,
  loadAttachmentBlob,
  localAttachment,
  markDeletedMedia,
  revokeAttachmentURL,
  revokeTurnURLs,
  uploadAttachment,
} from './attachment'
import {
  agentTools,
  Capability,
  defaultChatModel,
  defaultOn,
  hasCode,
  isAgent,
  isChatModel,
  toolCodes,
  toolCompatible,
  type Tool,
} from './catalog'
import { countVideoFrames, driveFileExists, uploadDriveFile } from './drive'
import { generate, protocolsFor } from './protocols'
import {
  agentFields,
  apiKey,
  apiPart,
  appendParts,
  buildRequest,
  contextTurns,
  continuation,
  countTokens,
  countTokensDetailed,
  failureText,
  hydratePart,
  hydrateRequestTurns,
  upscaleRequest,
  type TokenCountResult,
} from './request'
import type {
  CompareData,
  PaneData,
  Part,
  PromptData,
  RunSettings,
  SafetyCategory,
  SafetyThreshold,
  Turn,
} from './types'
import { groundingTools, lastChatModel } from './shell/preferences'
import { requestTitle } from './title'
import type { ImageUpscale } from './upscale'
import type { ZeroStarter } from './zero-configs'

// safetyCategories 是官网安全设置对话框的类别顺序
export const safetyCategories: SafetyCategory[] = [
  'HARM_CATEGORY_HARASSMENT',
  'HARM_CATEGORY_HATE_SPEECH',
  'HARM_CATEGORY_SEXUALLY_EXPLICIT',
  'HARM_CATEGORY_DANGEROUS_CONTENT',
]

// safetyThresholds 是安全设置滑块从关闭到最严格的五档
export const safetyThresholds: SafetyThreshold[] = [
  'OFF',
  'BLOCK_NONE',
  'BLOCK_ONLY_HIGH',
  'BLOCK_MEDIUM_AND_ABOVE',
  'BLOCK_LOW_AND_ABOVE',
]

// researchDefaults 是 Deep Research 的思考摘要、可视化与协作规划默认值，与官网一样取模型目录 field 82 默认开启的能力码
function researchDefaults(model: Model | undefined) {
  return {
    thinkingSummaries: defaultOn(model, Capability.ThinkingSummaries),
    visualization: defaultOn(model, Capability.Visualization),
    collaborativePlanning: defaultOn(model, Capability.CollaborativePlanning),
  }
}

// modelDefaults 返回随模型变化的运行设置默认值，官网面板隐藏的采样参数默认不发送，agent 打开官网默认的工具
function modelDefaults(model: Model | undefined): Partial<RunSettings> {
  return {
    ...(isAgent(model) && { tools: agentTools(model!) }),
    model: model?.id ?? '',
    temperature: hasCode(model, Capability.Temperature) ? (model?.temperature ?? null) : null,
    topP: hasCode(model, Capability.TopP) ? (model?.top_p ?? null) : null,
    topK: hasCode(model, Capability.TopK) ? (model?.top_k ?? null) : null,
    maxOutputTokens: model?.output_token_limit ?? null,
    thinkingLevel: model?.default_thinking_level ?? null,
    thinkingBudget: -1,
    aspectRatio: '',
    imageSize: defaultImageSize(model),
    imageBackground: '',
    videoAspectRatio: '',
    videoDuration: null,
    videoResolution: model?.capability_options?.video_output_resolutions?.[0] ?? '',
    videoTask: '',
    ...researchDefaults(model),
  }
}

// defaultImageSize 与官网一致：模型可选分辨率中有 1K 时默认 1K，否则为第一项
function defaultImageSize(model: Model | undefined): string {
  const sizes = model?.capability_options?.image_output_resolutions ?? []
  return sizes.includes('1K') ? '1K' : (sizes[0] ?? '')
}

// defaultSettings 返回新对话的运行设置：模型默认参数、安全设置全部关闭，agent 之外的模型工具全部关闭
export function defaultSettings(model: Model | undefined): RunSettings {
  return {
    model: '',
    protocol: 'gemini',
    stream: true,
    systemInstruction: '',
    temperature: null,
    topP: null,
    topK: null,
    maxOutputTokens: null,
    stopSequences: [],
    thinkingLevel: null,
    thinkingBudget: -1,
    mediaResolution: '',
    safety: Object.fromEntries(
      safetyCategories.map((category) => [category, 'OFF']),
    ) as RunSettings['safety'],
    tools: [],
    responseSchema: '',
    functionDeclarations: '',
    imageOutput: 'IMAGE_TEXT',
    aspectRatio: '',
    imageSize: '',
    imageBackground: '',
    videoAspectRatio: '',
    videoDuration: null,
    videoResolution: '',
    videoTask: '',
    imageCount: 1,
    openAISize: 'auto',
    imageQuality: 'auto',
    agentModel: '',
    maxTotalTokens: null,
    environment: { type: 'new', id: '', sources: [], rules: [] },
    ...researchDefaults(undefined),
    ...modelDefaults(model),
  }
}

// startModel 返回新对话的模型：上次选用的模型还在目录中时沿用它，否则为目录默认模型
export function startModel(): Model | undefined {
  const list = models()
  return (
    list.find((model) => model.id === lastChatModel.value && isChatModel(model)) ??
    defaultChatModel(list)
  )
}

// compatibleTools 从 tools 中依次取模型支持且能与已取的工具同时开启的
function compatibleTools(model: Model | undefined, tools: readonly Tool[]): Tool[] {
  const enabled: Tool[] = []
  for (const tool of tools)
    if (
      !enabled.includes(tool) &&
      hasCode(model, toolCodes[tool]) &&
      toolCompatible(model, tool, enabled)
    )
      enabled.push(tool)
  return enabled
}

// startSettings 返回新对话的运行设置，与官网一样沿用上次开启的搜索与地图工具，agent 使用它自己的默认工具
function startSettings(systemInstruction: string): RunSettings {
  const model = startModel()
  const settings = { ...defaultSettings(model), systemInstruction }
  if (!isAgent(model)) settings.tools = compatibleTools(model, groundingTools.value)
  return settings
}

export function newTurnID(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) =>
    byte.toString(16).padStart(2, '0'),
  )
    .join('')
    .toUpperCase()
}

type SaveState = 'idle' | 'saving' | 'saved' | 'error'

// uploadedVideo 表示片段是附件加入时已上传 Drive 的视频，与官网一样以抽帧统计 token 数
function uploadedVideo(part: Part): boolean {
  return part.fileData !== undefined && part.inlineData?.mimeType.startsWith('video/') === true
}

// renewUploads 在发送前并行检查各视频的 Files API 上传文件，已到期或已不存在的按顺序以原视频重新上传；signal 中止时检查与上传随之中止
async function renewUploads(
  turns: readonly Turn[],
  signal: AbortSignal | null = null,
): Promise<void> {
  const videos = turns.flatMap((turn) => turn.parts).filter(uploadedVideo)
  const missing = (
    await Promise.all(
      videos.map(async (part) =>
        Date.now() < part.fileExpires! && (await driveFileExists(part.fileData!.fileUri, signal))
          ? null
          : part,
      ),
    )
  ).filter((part): part is Part => part !== null)
  for (const part of missing) {
    const uploaded = await uploadDriveFile(
      await loadAttachmentBlob(part, signal),
      part.fileName!,
      signal,
    )
    part.fileData = { mimeType: uploaded.mimeType, fileUri: uploaded.uri }
    part.fileExpires = Date.parse(uploaded.expirationTime)
  }
}

// persistLocalMedia 把尚未落盘的本地 Blob 与内联 Base64 媒体上传到对话媒体库并写入 mediaId
async function persistLocalMedia(turns: readonly Turn[], live?: readonly Turn[]): Promise<void> {
  for (let ti = 0; ti < turns.length; ti++) {
    const turn = turns[ti]!
    const liveTurn = live?.[ti]?.id === turn.id ? live[ti] : undefined
    for (let pi = 0; pi < turn.parts.length; pi++) {
      const part = turn.parts[pi]!
      const inline = part.inlineData
      if (!inline || inline.mediaId || (inline.data === '' && !hasCachedAttachmentBlob(inline)))
        continue
      const blob = await loadAttachmentBlob(part)
      const mediaId = await api.uploadPromptMedia(blob, inline.mimeType)
      revokeAttachmentURL(part)
      const persisted = markRaw({
        mimeType: inline.mimeType,
        data: '',
        mediaId,
        ...(inline.displayName !== undefined && { displayName: inline.displayName }),
      })
      part.inlineData = persisted
      const livePart = liveTurn?.parts[pi]
      if (
        livePart?.inlineData &&
        !livePart.inlineData.mediaId &&
        (hasSameAttachmentBlob(livePart.inlineData, blob) ||
          (inline.data !== '' && livePart.inlineData.data === inline.data))
      ) {
        revokeAttachmentURL(livePart)
        livePart.inlineData = persisted
      }
    }
  }
}

// rawInlineMarks 把对话轮次中的内联媒体标记为非响应式对象
function rawInlineMarks(turns: Turn[]): Turn[] {
  for (const turn of turns) {
    for (const part of turn.parts) {
      if (part.inlineData) part.inlineData = markRaw(toRaw(part.inlineData))
    }
  }
  return turns
}

// answered 去掉末尾还没有任何输出的模型轮次，生成中保存的对话再次打开时停在用户的最后一条消息
function answered(turns: Turn[]): Turn[] {
  const last = turns.at(-1)
  const empty =
    last?.role === 'model' &&
    last.parts.length === 0 &&
    last.error === undefined &&
    last.finishReason === undefined
  return empty ? turns.slice(0, -1) : turns
}

// framedVideo 表示片段是已按抽帧统计过 token 数的视频
function framedVideo(part: Part): boolean {
  return uploadedVideo(part) && part.tokenCount !== undefined
}

// attachmentCounts 记录每个附件最近一次 token 计数请求，只接收最近一次请求的结果
const attachmentCounts = new WeakMap<Part, object>()

// cloneData 复制对话数据为普通对象，内联附件复用原 Base64 字符串与缓存的 Blob
function cloneData<T>(value: T): T {
  const raw = toRaw(value)
  if (raw === null || typeof raw !== 'object') return raw
  if (Array.isArray(raw)) return raw.map((item) => cloneData(item)) as T
  const copy: Record<string, unknown> = {}
  for (const [key, item] of Object.entries(raw as Record<string, unknown>)) {
    if (key === 'inlineData' && item !== null && typeof item === 'object') {
      const source = toRaw(item) as NonNullable<Part['inlineData']>
      const target = markRaw({ ...source })
      copyAttachmentBlob(source, target)
      copy[key] = target
    } else {
      copy[key] = cloneData(item)
    }
  }
  return copy as T
}

function models(): Model[] {
  return useConsole().models.value
}

// SessionLinks 描述对话实例与页面其他窗格的关联：
// compare 提供随主对话保存的右侧窗格，save 委托保存页面对话，draft 共享对比模式输入框
interface SessionLinks {
  compare?: () => CompareData | undefined
  save?: () => Promise<void>
  canSave?: () => boolean
  draft?: () => { text: string; attachments: Part[] }
}

// draftCountDelay 与官网一致：输入框停止输入 500 ms 后才统计输入框文本的 token
const draftCountDelay = 500

// originals 以页面上的轮次数组为键，存放重新运行之前的整份对话与 token 数：新回答生成完之前保存的是它，继续发送或关闭提示后以页面上的轮次为准
// notice 是撤销提示的编号，提示不在时为 0，finished 表示新回答已生成完
const originals = new WeakMap<
  Turn[],
  { turns: Turn[]; tokens: number | null; notice: number; finished: boolean }
>()

// createSession 创建一个对话实例，temporary 为真时不单独写入对话库
function createSession(temporary = false, links: SessionLinks = {}, initial?: PaneData) {
  const session = reactive({
    id: null as string | null,
    title: '',
    description: '',
    settings: initial ? cloneData(initial.settings) : defaultSettings(undefined),
    turns: initial ? cloneData(initial.turns) : ([] as Turn[]),
    draft: '',
    attachments: [] as Part[],
    running: false,
    started: 0,
    temporary,
    rawMode: false,
    promptTokens: null as number | null,
    draftTokens: 0,
    systemTokens: null as number | null,
    saveState: 'idle' as SaveState,
    loadError: '',
    loading: false,
  })

  let controller: AbortController | undefined
  const saveTimer = ref(0)
  // opened 是 open 装入的运行设置，换入它引起的设置变化不触发保存
  let opened: RunSettings | undefined
  let tokenController: AbortController | undefined
  // writing 是正在执行的写入请求，pendingSaves 按对话 ID 合并排队中的最新快照，persistedIds 记录已落盘到服务端的对话 ID
  let writing: Promise<unknown> = Promise.resolve()
  let draining = false
  let savingId: string | null = null
  const pendingSaves = new Map<string, PromptInput<PromptData>>()
  const persistedIds = new Set<string>()
  // staleTokens 表示最近一次保存写入时对话的 token 统计尚未返回，统计返回后再保存一次
  let staleTokens = false
  let draftController: AbortController | undefined
  let draftTimer = 0
  let tokenTimer = 0
  // opening 是对话读取的序号，每次丢弃读取时递增，读取返回时序号已变则丢弃结果
  let opening = 0
  // drafts 按对话 ID 保存离开对话时输入框中未发送的内容，新对话为空字符串；draftOwner 是输入框当前内容所属的对话
  const drafts = new Map<string, { draft: string; attachments: Part[] }>()
  let draftOwner = ''
  // undoNotice 是撤销删除消息的提示，离开对话时关闭
  let undoNotice = -1
  // lastRun 是对话末尾模型轮次那次运行的输入与输出 token 数，取自生成用量或整段统计的逐轮明细
  const lastRun = ref<{ id: string; input: number; output: number } | null>(null)
  const scope = effectScope(true)

  const currentModel = scope.run(() =>
    computed(() => models().find((model) => model.id === session.settings.model)),
  )!
  // countModel 是统计 token 用的模型，读到服务配置中的本地 API 密钥之前为空
  const countModel = scope.run(() =>
    computed(() => (useConsole().loading.config ? undefined : currentModel.value)),
  )!

  const draftSource = () =>
    links.draft ? links.draft() : { text: session.draft, attachments: session.attachments }

  // usage 是标题栏显示的 token 用量：总数为对话、输入框文本与输入框附件之和；输入框为空且末尾是模型轮次时，输入与输出取那次运行，否则全部记为下一次运行的输入
  const usage = scope.run(() =>
    computed(() => {
      const pending =
        session.draftTokens +
        draftSource().attachments.reduce((sum, part) => sum + (part.tokenCount ?? 0), 0)
      const total = (session.promptTokens ?? 0) + pending
      const last = session.turns.at(-1)
      const run =
        pending === 0 && last !== undefined && lastRun.value?.id === last.id ? lastRun.value : null
      return {
        total,
        input: run ? run.input : total,
        output: run ? run.output : 0,
        cached: run ? (last?.cachedTokens ?? 0) : 0,
      }
    }),
  )!

  // switchDraft 把输入框未发送的内容留给原对话，换入 id 对话上次留下的内容
  function switchDraft(id: string): void {
    if (draftOwner === id) return
    const { draft, attachments } = session
    if (draft.trim() !== '' || attachments.length > 0)
      drafts.set(draftOwner, { draft, attachments })
    Object.assign(session, drafts.get(id) ?? { draft: '', attachments: [] })
    drafts.delete(id)
    draftOwner = id
  }

  function newChat(systemInstruction = ''): void {
    cancelOpen()
    discard()
    revokeTurnURLs(session.turns)
    if (draftOwner === '') {
      for (const part of session.attachments) revokeAttachmentURL(part)
      Object.assign(session, { draft: '', attachments: [] })
    } else switchDraft('')
    Object.assign(session, {
      id: null,
      title: '',
      description: '',
      settings: startSettings(systemInstruction),
      turns: [],
      running: false,
      promptTokens: null,
      draftTokens: 0,
      systemTokens: null,
      saveState: 'idle',
      loadError: '',
      rawMode: false,
    })
    lastRun.value = null
    if (systemInstruction.trim() !== '') scheduleTokens()
  }

  function ensureModel(): void {
    if (session.settings.model === '' && models().length > 0)
      session.settings = startSettings(session.settings.systemInstruction)
  }

  function selectModel(id: string): void {
    const model = models().find((item) => item.id === id)
    Object.assign(session.settings, modelDefaults(model))
    // 空白对话重新取上次开启的搜索与地图工具，原模型不能开启的随新模型打开
    const blank = session.turns.length === 0 && !isAgent(model)
    session.settings.tools = compatibleTools(model, [
      ...session.settings.tools,
      ...(blank ? groundingTools.value : []),
    ])
    const protocols = protocolsFor(model)
    if (!protocols.some((item) => item.value === session.settings.protocol))
      session.settings.protocol = protocols[0]!.value
  }

  // open 从对话库读取指定对话，返回读取结果（已显示、读取期间切换或失败时返回 undefined）：
  // - loaded 可传入预读内容；replacing 在确认仍为最新选择且替换当前对话前调用，在此之前当前对话照常生成与保存
  // - 读取失败时重置为空白对话并记录 loadError
  async function open(
    id: string,
    loaded?: SavedPrompt<PromptData>,
    replacing?: () => void,
  ): Promise<SavedPrompt<PromptData> | undefined> {
    if (session.id === id) {
      cancelOpen()
      switchDraft(id)
      return undefined
    }
    cancelOpen()
    switchDraft(id)
    const current = opening
    session.loading = true
    session.loadError = ''
    try {
      const prompt = loaded ?? (await api.prompt<PromptData>(id))
      if (current !== opening) return undefined
      replacing?.()
      if (!Array.isArray(prompt.data?.turns)) {
        newChat()
        session.loadError = 'not_chat'
        return undefined
      }
      discard()
      revokeTurnURLs(session.turns)
      Object.assign(session, {
        id,
        title: prompt.title,
        description: prompt.description,
        settings: { ...defaultSettings(undefined), ...prompt.data.settings },
        turns: rawInlineMarks(prompt.data.turns),
        running: false,
        temporary: false,
        promptTokens: null,
        draftTokens: 0,
        systemTokens: null,
        saveState: 'saved',
      })
      lastRun.value = null
      opened = session.settings
      persistedIds.add(id)
      // 打开对话后在下一个任务统计 token，构造整段对话的请求不并入渲染对话的任务
      scheduleTokens()
      return prompt
    } catch (error) {
      if (current !== opening) return undefined
      replacing?.()
      newChat()
      session.loadError =
        error instanceof ApiError && error.status === 404 ? 'not_found' : useI18n().errorText(error)
      return undefined
    } finally {
      if (current === opening) session.loading = false
    }
  }

  // cancelOpen 丢弃进行中的对话读取，读取结果返回后不再写入对话
  function cancelOpen(): void {
    opening++
    session.loading = false
  }

  function promptTitle(): string {
    const first = session.turns.find((turn) => turn.role === 'user')
    const text =
      first?.parts
        .find((part) => part.text)
        ?.text?.trim()
        .split('\n')[0] ?? ''
    return truncateCodePoints(text, 60, '…')
  }

  function clearSave(): void {
    window.clearTimeout(saveTimer.value)
    saveTimer.value = 0
  }

  // kept 返回要保存的轮次与 token 数：重新运行的回答没有生成完时为原来的对话
  function kept(): { turns: Turn[]; tokens: number | null } {
    const { turns, promptTokens: tokens } = session
    const original = originals.get(turns)
    return original?.finished === false ? original : { turns, tokens }
  }

  // save 将对话连同对比模式右侧窗格写入对话库（右侧窗格委托主对话保存，临时对话跳过）
  // 写入按序排队，仅由最后一次写入向仍在显示的同一对话回写 saveState
  async function save(): Promise<void> {
    clearSave()
    if (links.save) return links.save()
    if (
      session.temporary ||
      (session.id === null &&
        session.turns.length === 0 &&
        session.settings.systemInstruction.trim() === '')
    )
      return
    session.id ??= newTurnID()
    const id = session.id
    if (draftOwner === '') draftOwner = id
    const compare = links.compare?.()
    const { tokens, ...whole } = kept()
    const turns = answered(whole.turns)
    const prompt: PromptInput<PromptData> = {
      title: session.title,
      model: session.settings.model,
      description: session.description,
      turns: turns.length,
      ...(tokens !== null && { tokens }),
      data: cloneData({
        settings: session.settings,
        turns,
        ...(compare && { compare: { ...compare, turns: answered(compare.turns) } }),
      }),
    }
    staleTokens = tokenTimer !== 0 || tokenController !== undefined
    pendingSaves.set(id, prompt)
    session.saveState = 'saving'
    if (draining) {
      await writing
      return
    }
    draining = true
    writing = (async () => {
      try {
        while (pendingSaves.size > 0) {
          const entry = pendingSaves.entries().next().value
          if (!entry) break
          const [nextId, nextPrompt] = entry
          pendingSaves.delete(nextId)
          savingId = nextId
          try {
            const live = session.id === nextId
            await persistLocalMedia(nextPrompt.data.turns, live ? kept().turns : undefined)
            if (nextPrompt.data.compare)
              await persistLocalMedia(
                nextPrompt.data.compare.turns,
                live ? links.compare?.()?.turns : undefined,
              )
            await api.savePrompt<PromptData>(nextId, nextPrompt)
            persistedIds.add(nextId)
            if (!pendingSaves.has(nextId) && session.id === nextId) session.saveState = 'saved'
          } catch {
            if (!pendingSaves.has(nextId) && session.id === nextId) session.saveState = 'error'
          } finally {
            savingId = null
          }
        }
      } finally {
        draining = false
      }
    })()
    await writing
  }

  // cancelSave 丢弃指定对话尚未发出的保存并等待该对话在途写入结束，返回该对话是否已在服务端存在
  async function cancelSave(id: string): Promise<boolean> {
    drafts.delete(id)
    pendingSaves.delete(id)
    if (savingId === id) await writing
    const existed = persistedIds.has(id)
    persistedIds.delete(id)
    return existed
  }

  // scheduleSave 在对话变化后合并保存，生成中到时的保存由生成结束时的保存代替
  function scheduleSave(): void {
    if (session.saveState === 'saved') session.saveState = 'idle'
    clearSave()
    saveTimer.value = window.setTimeout(() => {
      saveTimer.value = 0
      if (!session.running) void save()
    }, 600)
  }

  function pending(): boolean {
    return saveTimer.value !== 0 || session.running
  }

  // unsent 表示有对话的输入框留有未发送的内容
  function unsent(): boolean {
    return session.draft.trim() !== '' || session.attachments.length > 0 || drafts.size > 0
  }

  // discard 在离开对话前停止生成与统计，重新运行没有生成完时换回原来的对话
  function discard(): void {
    settle(originals.get(session.turns)?.finished === false)
    useConsole().closeNotice(undoNotice)
    clearSave()
    staleTokens = false
    window.clearTimeout(tokenTimer)
    window.clearTimeout(draftTimer)
    tokenTimer = draftTimer = 0
    tokenController?.abort()
    draftController?.abort()
    tokenController = draftController = undefined
    controller?.abort()
  }

  function hasSystemInput(): boolean {
    return (
      session.settings.systemInstruction.trim() !== '' &&
      hasCode(currentModel.value, Capability.SystemInstruction)
    )
  }

  // countPrompt 与官网一致统计若干轮次与系统指令的输入 token：已按抽帧计数的视频取其 token 数，其余内容用 countTokens 统计，turns 为实际统计的轮次
  async function countPrompt(
    model: Model,
    source: Turn[],
    hasSystem: boolean,
    signal: AbortSignal,
  ) {
    source = contextTurns(source)
    const framed = source.flatMap((turn) => turn.parts.filter(framedVideo))
    const turns = source
      .map((turn) => ({ ...turn, parts: turn.parts.filter((part) => !framedVideo(part)) }))
      .filter((turn) => turn.parts.length > 0)
    const counted: TokenCountResult =
      turns.length === 0 && !hasSystem
        ? { totalTokens: 0 }
        : await countTokensDetailed(
            model.id,
            apiKey(),
            buildRequest(session.settings, model, await hydrateRequestTurns(turns, signal)),
            signal,
          )
    const count = framed.reduce((sum, part) => sum + part.tokenCount!, counted.totalTokens)
    return { count, counted, turns }
  }

  // refreshTokens 统计当前对话与系统指令的输入 token，系统指令与末尾模型轮次的 token 取统计的逐轮明细；统计返回前有保存写入时，返回后再保存一次
  async function refreshTokens(prehydrated?: Turn[]): Promise<void> {
    window.clearTimeout(tokenTimer)
    tokenTimer = 0
    tokenController?.abort()
    tokenController = undefined
    const model = countModel.value
    const hasSystem = hasSystemInput()
    if (!hasSystem) session.systemTokens = null
    if (model === undefined || (session.turns.length === 0 && !hasSystem)) {
      session.promptTokens = null
      return
    }
    const counter = new AbortController()
    tokenController = counter
    try {
      const { count, counted, turns } = await countPrompt(
        model,
        prehydrated ?? session.turns,
        hasSystem,
        counter.signal,
      )
      if (tokenController !== counter) return
      tokenController = undefined
      session.promptTokens = count
      session.systemTokens = hasSystem ? (counted.systemTokens ?? null) : null
      const last = session.turns.at(-1)
      // tail 是末尾模型轮次正文的 token 数，CountTokens 不给逐轮明细时取该轮生成用量中思考以外的部分
      const tail =
        counted.contentTokens?.at(-1) ??
        (last?.tokens === undefined ? undefined : last.tokens - (last.thoughtTokens ?? 0))
      if (last?.role === 'model' && turns.at(-1)?.id === last.id && tail !== undefined)
        lastRun.value = { id: last.id, input: count - tail, output: last.tokens ?? tail }
      else if (last?.role !== 'model') lastRun.value = null
      if (staleTokens) scheduleSave()
    } catch {
      // 统计失败时保留上一次的数字
      if (tokenController === counter) tokenController = undefined
    }
  }

  // scheduleTokens 在 delay 毫秒后重新统计对话与系统指令，到时前的多次调用合并为一次
  function scheduleTokens(delay = 0): void {
    window.clearTimeout(tokenTimer)
    tokenTimer = window.setTimeout(() => {
      tokenTimer = 0
      if (!session.running) void refreshTokens()
    }, delay)
  }

  // scheduleDraftTokens 与官网一致：输入框文本停止变化 500 ms 后只统计输入框文本，文本清空时立即归零
  function scheduleDraftTokens(): void {
    window.clearTimeout(draftTimer)
    draftTimer = 0
    draftController?.abort()
    draftController = undefined
    const text = draftSource().text
    const model = countModel.value
    if (text.trim() === '' || model === undefined) {
      session.draftTokens = 0
      return
    }
    draftTimer = window.setTimeout(async () => {
      draftTimer = 0
      const counter = new AbortController()
      draftController = counter
      try {
        const count = await countTokens(
          model.id,
          apiKey(),
          { contents: [{ role: 'user', parts: [{ text }] }], generationConfig: {} },
          counter.signal,
        )
        if (draftController === counter) session.draftTokens = count
      } catch {
        // 统计失败时保留上一次的数字
      }
    }, draftCountDelay)
  }

  // countAttachment 与官网一致：附件加入时单独统计它的 token 数，写入片段的 tokenCount；已上传 Drive 的视频按视频设置抽帧计数
  async function countAttachment(part: Part): Promise<void> {
    const model = countModel.value
    if (model === undefined) return
    const request = {}
    attachmentCounts.set(toRaw(part), request)
    try {
      if (uploadedVideo(part)) {
        await renewUploads([{ id: '', role: 'user', parts: [part], created: 0 }])
      }
      const count = uploadedVideo(part)
        ? await countVideoFrames(model.id, part.fileData!.fileUri, part.videoMetadata)
        : await countTokens(
            model.id,
            apiKey(),
            {
              contents: [{ role: 'user', parts: [apiPart(await hydratePart(part))] }],
              generationConfig: {},
            },
            new AbortController().signal,
          )
      if (attachmentCounts.get(toRaw(part)) === request) part.tokenCount = count
    } catch {
      // 统计失败时附件不显示 token 数
    }
  }

  function append(): boolean {
    const text = session.draft.trim()
    if (text === '' && session.attachments.length === 0) return false
    const parts: Part[] = [...session.attachments]
    if (text !== '') parts.push({ text: session.draft })
    session.turns.push({ id: newTurnID(), role: 'user', parts, created: Date.now() })
    session.draft = ''
    session.attachments = []
    settle(false)
    scheduleSave()
    return true
  }

  function submit(): void {
    whenReady([{ session, currentModel }], () => {
      if (append() || session.turns.at(-1)?.role === 'user') void run()
    })
  }

  async function run(): Promise<void> {
    const model = currentModel.value
    if (model === undefined || session.running) return
    const target = session.turns.at(-1)
    const upscale = target?.upscale
    // protocol 是本次请求的协议，提高分辨率以 Gemini 接口的图片任务发出
    const protocol = upscale ? 'gemini' : session.settings.protocol
    const input = upscale
      ? { previous: undefined, turns: [target!] }
      : continuation(protocol, contextTurns(session.turns))
    // sent 是本次发送的轮次，不含随后加入的模型轮次
    const sent = [...input.turns]
    const turn = reactive<Turn>({
      id: newTurnID(),
      role: 'model',
      parts: [],
      created: Date.now(),
      ...(session.settings.tools.includes('code_execution') && { agent: true }),
    })
    // owner 是本次生成所属对话的轮次，打开其他对话或开始新对话时被整体替换
    const owner = session.turns
    owner.push(turn)
    session.running = true
    session.started = performance.now()
    const active = new AbortController()
    controller = active
    const signal = active.signal
    let failed = false
    if (originals.has(owner)) offerUndo('pg.laterTurnsRemoved', 'success')
    if (session.id === null && !session.temporary) void save()
    try {
      const lastUser =
        protocol === 'openai-images'
          ? [...sent].reverse().find((item) => item.role === 'user')
          : undefined
      const toSend = lastUser ? [lastUser] : sent
      await renewUploads(toSend, signal)
      const hydrated = await hydrateRequestTurns(toSend, signal)
      if (controller !== active || signal.aborted || session.turns !== owner) return
      void refreshTokens(
        input.previous === undefined && !lastUser && !upscale ? hydrated : undefined,
      )
      await generate({
        protocol,
        stream: session.settings.stream,
        model,
        modelID: model.id,
        apiKey: apiKey(),
        request: upscale
          ? upscaleRequest(hydrated, upscale)
          : buildRequest(session.settings, model, hydrated),
        images: {
          count: session.settings.imageCount,
          size: session.settings.openAISize,
          quality: session.settings.imageQuality,
        },
        agent: agentFields(session.settings, model),
        previous: input.previous,
        signal,
        onUpdate: (update) => {
          const elapsed = Math.round(performance.now() - session.started)
          if (update.parts.length > 0) {
            if (turn.latency === undefined) {
              turn.latency = elapsed
              turn.outputChunks = 1
              if (update.parts.some((part) => part.thought)) turn.reasoningChunks = 1
              if (update.tokens !== undefined) {
                turn.firstOutputTokens = update.tokens
              }
            } else {
              const gap = elapsed - (turn.lastOutput ?? turn.latency)
              if (gap >= 1) {
                turn.outputChunks = (turn.outputChunks ?? 1) + 1
                if (gap > (turn.maxChunkGap ?? 0)) turn.maxChunkGap = gap
              }
              if (
                update.parts.some((part) => part.thought) &&
                (gap >= 1 || !turn.reasoningChunks)
              ) {
                turn.reasoningChunks = (turn.reasoningChunks ?? 0) + 1
              }
            }
            turn.lastOutput = elapsed
          }
          if (
            turn.thinking === undefined &&
            turn.parts.some((part) => part.thought) &&
            update.parts.some(
              (part) => !part.thought && !(part.text === '' && part.thoughtSignature),
            )
          )
            turn.thinking = elapsed
          appendParts(turn.parts, update.parts)
          if (update.interactionId) turn.interactionId = update.interactionId
          if (update.environmentId)
            Object.assign(session.settings.environment, {
              type: 'existing',
              id: update.environmentId,
              produced: update.environmentId,
            })
          if (update.finishReason) turn.finishReason = update.finishReason
          if (update.tokens !== undefined) turn.tokens = update.tokens
          if (update.thoughtTokens !== undefined) turn.thoughtTokens = update.thoughtTokens
          if (update.cachedTokens !== undefined) turn.cachedTokens = update.cachedTokens
          if (update.promptTokens !== undefined) {
            tokenController?.abort()
            tokenController = undefined
            session.promptTokens = update.promptTokens + (turn.tokens ?? 0)
            lastRun.value = { id: turn.id, input: update.promptTokens, output: turn.tokens ?? 0 }
          }
          if (update.sources) turn.sources = update.sources
          if (update.supports) turn.supports = update.supports
          if (update.searchQueries) turn.searchQueries = update.searchQueries
        },
      })
    } catch (error) {
      if (!signal.aborted) {
        failed = true
        turn.error = failureText(error, useI18n().t('pg.chatUnreachable'))
        if (!originals.has(owner))
          useConsole().showNotice(useI18n().t('pg.generateFailed'), 'error')
      }
    } finally {
      turn.duration = Math.round(performance.now() - session.started)
      if (turn.thinking === undefined && turn.parts.some((part) => part.thought))
        turn.thinking = turn.duration
      const index = session.turns.indexOf(turn)
      if (
        index !== -1 &&
        turn.parts.length === 0 &&
        turn.error === undefined &&
        turn.finishReason === undefined
      )
        session.turns.splice(index, 1)
      const original = originals.get(owner)
      if (original && (failed || signal.aborted || !owner.includes(turn)))
        offerUndo('pg.rerunUnfinished', failed ? 'error' : 'info')
      else if (original?.notice) original.finished = true
      else if (original) settle(false)
      if (controller === active) {
        session.running = false
        controller = undefined
      }
      if (!links.save && session.title === '' && session.turns.includes(turn))
        void generateTitle(model.id)
      if (session.turns === owner) void save()
    }
  }

  // generateTitle 与官网一样在对话未命名时以最后一轮用户文本与模型回答生成标题，失败时保持未命名
  async function generateTitle(model: string): Promise<void> {
    const turns = session.turns
    const text = (role: Turn['role']) =>
      turns
        .filter((turn) => turn.role === role)
        .at(-1)
        ?.parts.filter((part) => part.text && !part.thought)
        .map((part) => part.text)
        .join('') ?? ''
    const title = await requestTitle(model, text('user'), text('model'), () => ({
      owner: session.turns,
      title: session.title,
    }))
    if (title === '') return
    session.title = title
    scheduleSave()
  }

  function stop(): void {
    controller?.abort()
    tokenController?.abort()
    tokenController = undefined
  }

  // offerUndo 提示可以撤销重新运行，没有生成完时提示保留到用户处理；生成中提示消失后仍可撤销，没有生成完时再次提示
  function offerUndo(
    key: 'pg.laterTurnsRemoved' | 'pg.rerunUnfinished',
    tone: 'success' | 'info' | 'error',
  ): void {
    const { turns } = session
    const { notice, showNotice, closeNotice } = useConsole()
    const original = originals.get(turns)!
    closeNotice(original.notice)
    const removed = original.turns.filter((turn) => !turns.includes(turn))
    // 只移除一轮的回答时，生成中不提示
    if (key === 'pg.laterTurnsRemoved' && !removed.some((turn) => turn.role === 'user')) return
    showNotice(useI18n().t(key).replace('{count}', String(removed.length)), tone, {
      keep: key === 'pg.rerunUnfinished',
      undo: () => {
        stop()
        settle(true)
        scheduleSave()
        scheduleTokens()
      },
      done: (closing) => {
        original.notice = 0
        if (closing || session.running || originals.get(turns) !== original) return
        settle(false)
        if (!original.finished) scheduleSave()
      },
    })
    original.notice = notice.id
  }

  // settle 结束重新运行的撤销：restore 为真时换回原来的整份对话，否则以页面上的轮次为准
  function settle(restore: boolean): void {
    const { turns } = session
    const original = originals.get(turns)
    if (original === undefined) return
    originals.delete(turns)
    useConsole().closeNotice(original.notice)
    const left = restore ? turns.splice(0, turns.length, ...original.turns) : original.turns
    revokeTurnURLs(left.filter((turn) => !turns.includes(turn)))
    if (restore) session.promptTokens = original.tokens
  }

  // amend 把一次改动同时作用到页面上的轮次与重新运行之前的轮次，change 返回这份轮次有没有变化
  function amend(change: (turns: Turn[]) => boolean): void {
    change(session.turns)
    const original = originals.get(session.turns)
    if (original !== undefined && change(original.turns)) original.tokens = null
    scheduleSave()
    scheduleTokens()
  }

  // rerun 重新生成一轮的回答，随之移除的轮次可以撤销
  function rerun(index: number): void {
    const turn = session.turns[index]!
    whenReady([{ session, currentModel }], () => {
      const { turns } = session
      if (session.running || !turns.includes(turn)) return
      const at = turns.indexOf(turn) + (turn.role === 'model' ? 0 : 1)
      const source = turns[at - 1]
      if (source?.upscale && source.parts.some((part) => part.deletedMedia !== undefined)) {
        const { t } = useI18n()
        useConsole().showNotice(t('pg.upscaleSourceDeleted'), 'error')
        return
      }
      if (originals.get(turns)?.finished) settle(false)
      const whole = { turns: [...turns], tokens: session.promptTokens, notice: 0, finished: false }
      const removed = turns.splice(at)
      const worth = removed.some((item) => item.role === 'user' || item.parts.length > 0)
      // 上一次没有生成完时，原来的对话仍是最初的那份
      if (worth && !originals.has(turns)) originals.set(turns, whole)
      else revokeTurnURLs(removed.filter((item) => !originals.get(turns)?.turns.includes(item)))
      void run()
    })
  }

  // upscale 以只含原图的一轮请求提高图片分辨率，输入框内容不变
  function upscale(part: Part, size: ImageUpscale): void {
    whenReady([{ session, currentModel }], () => {
      if (session.running) return
      settle(false)
      const { thoughtSignature: _signature, ...image } = cloneData(part)
      session.turns.push({
        id: newTurnID(),
        role: 'user',
        parts: [image],
        created: Date.now(),
        upscale: size,
      })
      void run()
    })
  }

  // respond 以用户填写的函数响应继续生成：响应为 JSON 对象时原样发送，否则作为 result 字段发送
  function respond(call: NonNullable<Part['functionCall']>, text: string): void {
    let response: Record<string, unknown>
    try {
      const value: unknown = JSON.parse(text)
      response =
        typeof value === 'object' && value !== null && !Array.isArray(value)
          ? (value as Record<string, unknown>)
          : { result: value }
    } catch {
      response = { result: text }
    }
    settle(false)
    session.turns.push({
      id: newTurnID(),
      role: 'user',
      parts: [
        { functionResponse: { name: call.name, response, ...(call.id ? { id: call.id } : {}) } },
      ],
      created: Date.now(),
    })
    whenReady([{ session, currentModel }], () => void run())
  }

  // forgetInteractions 去掉 turn 与其后各模型轮的交互 ID 与缓存命中数：这些交互的上游上下文含有被修改的轮次，之后不从它们续接；turns 中没有 turn 时返回假
  function forgetInteractions(turns: Turn[], turn: Turn): boolean {
    if (!turns.includes(turn)) return false
    for (const item of turns.slice(turns.indexOf(turn))) {
      delete item.interactionId
      delete item.cachedTokens
    }
    return true
  }

  // editTurn 用新文本替换某一轮的正文：新文本放在首个正文片段的位置，其他片段保持原有顺序；文本有变化时其后的交互不再用于续接，模型轮次的生成用量失效，重新统计 token
  function editTurn(index: number, text: string): void {
    const turn = session.turns[index]!
    const body = (part: Part) => part.text !== undefined && !part.thought
    const current = turn.parts
      .filter(body)
      .map((part) => part.text)
      .join('')
    const first = turn.parts.findIndex(body)
    turn.parts = turn.parts.flatMap((part, at) =>
      !body(part) ? [part] : at === first && text !== '' ? [{ text }] : [],
    )
    if (first === -1 && text !== '') turn.parts.push({ text })
    if (text === current) return scheduleSave()
    delete turn.tokens
    delete turn.thoughtTokens
    amend((turns) => forgetInteractions(turns, turn))
  }

  function deleteTurn(index: number): void {
    const turn = session.turns[index]!
    const before = session.turns.slice(0, index)
    const added = !kept().turns.includes(turn)
    amend((turns) => forgetInteractions(turns, turn) && turns.splice(index, 1).length > 0)
    // 没有生成完的新回答不在原来的对话中，删除后仍以撤销重新运行还原
    if (added) return revokeTurnURLs([turn])
    const { notice, showNotice } = useConsole()
    showNotice(useI18n().t('pg.turnDeleted'), 'success', {
      // 放回到它前面的轮次都还在的那份对话
      undo: () =>
        amend((turns) => {
          const fits = before.every((item) => turns.includes(item))
          if (fits) turns.splice(index, 0, turn)
          return fits
        }),
      done: () => revokeTurnURLs([turn]),
    })
    undoNotice = notice.id
  }

  // branch 以当前对话前 index+1 轮与运行设置创建新对话并返回 ID
  // 包含全部轮次时复用当前 promptTokens，否则重算这些轮次与系统指令的输入 token（失败则省略）
  async function branch(
    index: number,
    titleKey: 'pg.branchOf' | 'pg.copyOf' = 'pg.branchOf',
  ): Promise<string> {
    const id = newTurnID()
    const turns = session.turns.slice(0, index + 1)
    const model = currentModel.value
    const prompt = {
      title: useI18n()
        .t(titleKey)
        .replace('{title}', session.title || promptTitle()),
      model: session.settings.model,
      description: session.description,
      turns: index + 1,
      data: cloneData({ settings: session.settings, turns }),
    }
    const tokens =
      index === session.turns.length - 1
        ? session.promptTokens
        : model === undefined
          ? null
          : await countPrompt(model, turns, hasSystemInput(), new AbortController().signal).then(
              (result) => result.count,
              () => null,
            )
    await persistLocalMedia(prompt.data.turns)
    await api.savePrompt<PromptData>(id, { ...prompt, ...(tokens !== null && { tokens }) })
    return id
  }

  async function copyPrompt(): Promise<string> {
    return branch(session.turns.length - 1, 'pg.copyOf')
  }

  // applyStarter 按官网空态示例填写输入框：提示词、参考图片与搜索、代码执行开关，模型支持时思考档位设为 HIGH
  async function applyStarter(item: ZeroStarter): Promise<void> {
    const model = currentModel.value
    if (model?.thinking_levels?.includes('HIGH')) session.settings.thinkingLevel = 'HIGH'
    const enable = (tool: Tool) => {
      if (hasCode(model, toolCodes[tool]) && toolCompatible(model, tool, session.settings.tools))
        session.settings.tools = [...new Set([...session.settings.tools, tool])]
    }
    if (item.search) enable('google_search')
    if (item.codeExecution) enable('code_execution')
    session.draft = item.prompt
    for (const part of session.attachments) revokeAttachmentURL(part)
    session.attachments = []
    try {
      for (const url of item.images ?? []) {
        const response = await fetch(url)
        if (!response.ok) throw new Error(`${response.status} ${url}`)
        const blob = await response.blob()
        const mimeType = blob.type || 'image/png'
        session.attachments.push(
          session.temporary
            ? localAttachment(blob, mimeType)
            : await uploadAttachment(blob, mimeType),
        )
        void countAttachment(session.attachments.at(-1)!)
      }
    } catch (error) {
      const failed = useI18n().t('pg.sampleImageFailed')
      useConsole().showNotice(failureText(error, failed, failed), 'error')
    }
  }

  function rename(title: string, description: string): void {
    session.title = title.trim()
    session.description = description.trim()
    scheduleSave()
  }

  function dispose(): void {
    discard()
    revokeTurnURLs(session.turns)
    session.turns = []
    for (const part of session.attachments) revokeAttachmentURL(part)
    scope.stop()
  }

  scope.run(() => {
    watch(
      () => [session.settings, session.temporary] as const,
      ([settings], [previous]) => {
        if (settings !== previous && settings === opened) return
        if (
          (session.id !== null || session.turns.length > 0 || links.canSave?.()) &&
          !session.running
        )
          scheduleSave()
      },
      { deep: true },
    )
    watch(
      () => countModel.value?.id,
      () => {
        scheduleTokens()
        scheduleDraftTokens()
        // 读到服务配置之前加入的附件还没有计数
        for (const part of draftSource().attachments) {
          if (part.tokenCount === undefined && !attachmentCounts.has(toRaw(part)))
            void countAttachment(part)
        }
      },
      { immediate: true },
    )
    watch(() => draftSource().text, scheduleDraftTokens)
    watch(
      () => [session.settings, session.settings.systemInstruction] as const,
      ([settings], [previous]) => {
        if (settings === previous) scheduleTokens(draftCountDelay)
      },
    )
  })

  return {
    session,
    currentModel,
    usage,
    newChat,
    ensureModel,
    selectModel,
    open,
    append,
    submit,
    run,
    stop,
    rerun,
    upscale,
    respond,
    editTurn,
    deleteTurn,
    branch,
    copyPrompt,
    applyStarter,
    rename,
    save,
    cancelSave,
    scheduleSave,
    clearSave,
    pending,
    kept,
    discard,
    unsent,
    refreshTokens,
    countAttachment,
    dispose,
  }
}

export type Playground = ReturnType<typeof createSession> & {
  deletePrompt: () => Promise<void>
}

const main = createSession(false, { compare: comparePane })

function comparePane(): CompareData | undefined {
  const right = panes[1]
  return (
    right && {
      settings: right.session.settings,
      turns: right.kept().turns,
      sync: syncInstructions.value,
    }
  )
}

// flush 在切换对话前立即保存页面对话与对比模式右侧窗格尚未写入的内容，生成中保存已收到的内容
function flush(): void {
  if (!panes.some((pane) => pane.pending())) return
  for (const pane of panes) pane.clearSave()
  void main.save()
}

function newChat(systemInstruction = ''): void {
  queued.value = undefined
  flush()
  leaveCompare()
  main.newChat(systemInstruction)
}

// open 读取对话库中的对话，读取完成且仍是最新选择时退出对比模式再换入该对话，对话带右侧窗格时恢复对比模式
async function open(
  id: string,
  loaded?: SavedPrompt<PromptData>,
): Promise<SavedPrompt<PromptData> | undefined> {
  queued.value = undefined
  if (main.session.id !== id) flush()
  const prompt = await main.open(id, loaded, () => {
    flush()
    leaveCompare()
  })
  const compare = prompt?.data.compare
  if (compare) {
    const pane = addPane({
      settings: { ...defaultSettings(undefined), ...compare.settings },
      turns: compare.turns,
    })
    pane.session.rawMode = main.session.rawMode
    syncInstructions.value = compare.sync
    void pane.refreshTokens()
  }
  return prompt
}

async function deletePrompt(): Promise<void> {
  const id = main.session.id
  leaveCompare()
  main.newChat()
  if (id !== null && (await main.cancelSave(id))) await api.deletePrompt(id)
}

function page(instance: ReturnType<typeof createSession>): Playground {
  return { ...instance, newChat, open, deletePrompt }
}

const primary = page(main)

const panes = shallowReactive<Playground[]>([primary])

const comparing = computed(() => panes.length > 1)

// 关闭桌面窗口时，生成、待写入、写入中或写入失败的对话与未发送的输入保留页面
keepPage(() =>
  panes.some(
    ({ session, pending, unsent }) =>
      pending() || session.saveState === 'saving' || session.saveState === 'error' || unsent(),
  ),
)

// syncInstructions 与官网一致表示对比模式两侧的系统指令同步，进入对比模式时开启
const syncInstructions = ref(false)

watch(
  () => panes.map((pane) => pane.session.settings.systemInstruction),
  (values, previous) => {
    if (!comparing.value || !syncInstructions.value) return
    const changed = values.findIndex((value, index) => value !== previous[index])
    const text = values[changed]
    if (text === undefined) return
    for (const pane of panes) pane.session.settings.systemInstruction = text
  },
)

// setSync 与官网一致切换系统指令同步并保存页面对话，开启时把 index 窗格的系统指令写入右侧窗格
function setSync(index: number, value: boolean): void {
  syncInstructions.value = value
  if (!main.session.temporary && (main.session.id !== null || main.session.turns.length > 0))
    main.scheduleSave()
  if (!value) return
  const text = panes[index]!.session.settings.systemInstruction
  for (const pane of panes.slice(1)) pane.session.settings.systemInstruction = text
}

// queued 是按下运行时模型目录或对话还没载入而等待执行的发送，停止或改动输入框时取消
const queued = shallowRef<() => void>()
// queuedNotice 是等待发送的提示，发送或取消后随之关闭
let queuedNotice = -1
watch(queued, (send) => {
  if (send === undefined) useConsole().closeNotice(queuedNotice)
})

// running 表示有窗格正在生成，或有发送在等模型目录
const running = computed(
  () => queued.value !== undefined || panes.some((pane) => pane.session.running),
)

const loaded = () => {
  const { loading, models } = useConsole()
  return models.value.length > 0 && !loading.config && !main.session.loading
}

// whenReady 在各窗格的模型可用时执行 send：模型目录、服务配置或对话还没载入时等载入后执行，服务没有运行、没有账户或模型不在目录中时说明原因
// 没有账户时服务无法启动，状态同为 stopped，先说明没有账户
function whenReady(
  targets: readonly Pick<ReturnType<typeof createSession>, 'session' | 'currentModel'>[],
  send: () => void,
): void {
  const { accounts, loading, notice, serviceState, showNotice } = useConsole()
  const { t } = useI18n()
  if (!loaded()) {
    const missing =
      !loading.accounts && accounts.value.length === 0
        ? 'pg.sendNoAccounts'
        : serviceState.value === 'stopped'
          ? 'pg.sendServiceStopped'
          : undefined
    if (missing === undefined) queued.value = () => whenReady(targets, send)
    showNotice(t(missing ?? 'pg.sendQueued'), missing === undefined ? 'info' : 'error')
    if (missing === undefined) queuedNotice = notice.id
    return
  }
  const missing = targets.find((pane) => pane.currentModel.value === undefined)
  if (missing === undefined) send()
  else
    showNotice(t('pg.sendModelMissing').replace('{model}', missing.session.settings.model), 'error')
}

watch(
  loaded,
  (value) => {
    const send = queued.value
    if (!value || send === undefined) return
    queued.value = undefined
    send()
  },
  // 页面在目录到达后才选定默认模型与地址中的模型，发送排在它们之后
  { flush: 'post' },
)
watch(
  () => [main.session.draft, main.session.attachments.length],
  () => (queued.value = undefined),
)

function addPane(data: PaneData): Playground {
  const pane = page(
    createSession(
      true,
      {
        save: main.save,
        canSave: () =>
          !main.session.temporary && (main.session.id !== null || main.session.turns.length > 0),
        draft: () => ({ text: main.session.draft, attachments: main.session.attachments }),
      },
      data,
    ),
  )
  panes.push(pane)
  return pane
}

function enterCompare(): void {
  if (comparing.value) return
  const pane = addPane({
    settings: main.session.settings,
    turns: main.session.turns.map((turn) => ({ ...turn, id: newTurnID() })),
  })
  pane.session.promptTokens = main.session.promptTokens
  pane.session.systemTokens = main.session.systemTokens
  pane.session.rawMode = main.session.rawMode
  syncInstructions.value = true
  if (!main.session.temporary && (main.session.id !== null || main.session.turns.length > 0))
    void main.save()
}

function leaveCompare(): void {
  for (const pane of panes.splice(1)) pane.dispose()
}

// closePane 关闭一个窗格：关闭左侧时右侧的对话与运行设置成为页面对话
function closePane(index: number): void {
  const right = panes[1]!
  if (index === 0) {
    main.discard()
    right.discard()
    revokeTurnURLs(main.session.turns)
    Object.assign(main.session, {
      settings: right.session.settings,
      turns: answered(right.session.turns),
      promptTokens: right.session.promptTokens,
    })
    right.session.turns = []
  }
  leaveCompare()
  if (main.session.id !== null) void main.save()
}

function shareDraft(): void {
  for (const pane of panes.slice(1)) {
    pane.session.draft = main.session.draft
    pane.session.attachments = cloneData(main.session.attachments)
  }
}

function submitAll(): void {
  whenReady(panes, () => {
    shareDraft()
    for (const pane of panes) pane.submit()
  })
}

function appendAll(): void {
  shareDraft()
  for (const pane of panes) pane.append()
}

function stopAll(): void {
  queued.value = undefined
  for (const pane of panes) pane.stop()
}

// forgetImage 把打开的对话中模型生成的这张图片换成已删除标记
export function forgetImage(mediaId: string): void {
  for (const { session } of panes)
    for (const turn of [...session.turns, ...(originals.get(session.turns)?.turns ?? [])])
      if (turn.role === 'model' || turn.upscale !== undefined)
        for (const part of turn.parts)
          if (part.inlineData?.mediaId === mediaId) markDeletedMedia(part)
}

function toggleRaw(): void {
  const raw = !main.session.rawMode
  for (const pane of panes) pane.session.rawMode = raw
}

const playgroundKey: InjectionKey<Playground> = Symbol('playground')

export function providePlayground(instance: Playground): void {
  provide(playgroundKey, instance)
}

// usePlayground 返回所在窗格的对话与操作，窗格外为页面对话
export function usePlayground(): Playground {
  return hasInjectionContext() ? inject(playgroundKey, primary) : primary
}

export function useCompare() {
  return {
    panes,
    comparing,
    running,
    enterCompare,
    closePane,
    syncInstructions,
    setSync,
    submitAll,
    appendAll,
    stopAll,
    flush,
    toggleRaw,
  }
}

// useInstructionPresets 管理保存在对话库中的系统指令预设
export function useInstructionPresets(
  open: () => boolean,
  getText: () => string,
  setText: (value: string) => void,
) {
  const presets = ref<SystemInstructionPreset[]>([])
  const selected = ref('')
  const title = ref('')
  const saved = ref(true)
  const saveError = ref(false)
  const { errorText } = useI18n()
  const { showNotice } = useConsole()
  let saveTimer = 0

  const currentPreset = computed(() => presets.value.find((preset) => preset.id === selected.value))

  function syncSelection(): void {
    const match = presets.value.find((preset) => preset.text === getText())
    selected.value = match?.id ?? ''
    title.value = match?.title ?? ''
  }

  async function persist(write: Promise<void>): Promise<void> {
    saved.value = false
    saveError.value = false
    try {
      await write
      saved.value = saveTimer === 0
    } catch (cause) {
      saveError.value = true
      showNotice(errorText(cause), 'error')
    }
  }

  function commit(): void {
    const text = getText()
    if (text.trim() === '' && title.value.trim() === '') {
      saved.value = true
      return
    }
    let preset = currentPreset.value
    if (preset === undefined) {
      preset = { id: newTurnID(), title: '', text: '' }
      presets.value.push(preset)
      selected.value = preset.id
    }
    preset.title = title.value
    preset.text = text
    void persist(api.saveSystemInstruction(preset))
  }

  function flush(): void {
    if (saveTimer === 0) return
    window.clearTimeout(saveTimer)
    saveTimer = 0
    commit()
  }

  function remember(): void {
    saved.value = false
    saveError.value = false
    window.clearTimeout(saveTimer)
    saveTimer = window.setTimeout(() => {
      saveTimer = 0
      commit()
    }, 500)
  }

  function choose(id: string | number | undefined): void {
    flush()
    selected.value = String(id ?? '')
    const preset = currentPreset.value
    title.value = preset?.title ?? ''
    setText(preset?.text ?? '')
  }

  function remove(): void {
    window.clearTimeout(saveTimer)
    saveTimer = 0
    const id = selected.value
    presets.value = presets.value.filter((preset) => preset.id !== id)
    void persist(api.deleteSystemInstruction(id))
    choose('')
  }

  async function refresh(): Promise<void> {
    try {
      presets.value = await api.systemInstructions()
      syncSelection()
    } catch (cause) {
      showNotice(errorText(cause), 'error')
    }
  }

  watch(open, (value) => {
    if (value) void refresh()
    else flush()
  })

  return { presets, selected, title, saved, saveError, currentPreset, remember, choose, remove }
}
