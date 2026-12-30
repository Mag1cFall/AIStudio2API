import type { AdminLog, LogField } from './types'

// LogRow 保存请求或阶段的最新状态与完整事件时间线
export interface LogRow {
  key: string
  entry: AdminLog
  events: AdminLog[]
  stage?: LogStage
}

export type LogStageState = 'running' | 'completed' | 'failed' | 'cancelled'

// LogStage 是同一来源分阶段运行日志合并后的进度，steps 为 0 表示阶段没有编号的步骤
interface LogStage {
  name: string
  step: number
  steps: number
  state: LogStageState
}

type StageRow = LogRow & { stage: LogStage }

// entryKeys 为非请求日志分配不随数组截断变化的行标识
const entryKeys = new WeakMap<AdminLog, string>()
let nextEntryKey = 0

function entryKey(entry: AdminLog): string {
  let key = entryKeys.get(entry)
  if (key === undefined) {
    key = `log:${nextEntryKey++}`
    entryKeys.set(entry, key)
  }
  return key
}

// numberFormats 按语言与小数位缓存日志数值格式器
const numberFormats = new Map<string, Intl.NumberFormat>()

// formatLogNumber 按语言格式化日志统计数值，给出 unit 时带上该语言的时间单位
export function formatLogNumber(
  value: number,
  locale: string,
  digits = 0,
  unit?: 'millisecond' | 'second' | 'minute',
): string {
  const key = `${locale}:${digits}:${unit}`
  let format = numberFormats.get(key)
  if (format === undefined) {
    format = new Intl.NumberFormat(locale, {
      maximumFractionDigits: digits,
      ...(unit && { style: 'unit', unit }),
    })
    numberFormats.set(key, format)
  }
  return format.format(value)
}

// goDurationUnits 是 Go 时长文字各单位的毫秒数
const goDurationUnits: Record<string, number> = {
  h: 3_600_000,
  m: 60_000,
  s: 1000,
  ms: 1,
  µs: 0.001,
  us: 0.001,
  ns: 0.000_001,
}

// parseGoDuration 把 Go 时长文字（如 23ms、3.644s、1m30s）换算为毫秒，不是时长时返回 undefined
export function parseGoDuration(text: string): number | undefined {
  if (!/^(?:\d+(?:\.\d+)?(?:ms|µs|us|ns|h|m|s))+$/.test(text)) return undefined
  let total = 0
  for (const [, value, unit] of text.matchAll(/(\d+(?:\.\d+)?)(ms|µs|us|ns|h|m|s)/g))
    total += Number(value) * goDurationUnits[unit!]!
  return total
}

// formatLogDuration 按语言格式化日志时长：不足 1 秒用毫秒，不足 1 分钟用秒，其余用分钟
export function formatLogDuration(ms: number, locale: string): string {
  if (ms < 1000) return formatLogNumber(ms, locale, 0, 'millisecond')
  if (ms < 60_000) return formatLogNumber(ms / 1000, locale, 2, 'second')
  return formatLogNumber(ms / 60_000, locale, 1, 'minute')
}

// prettyBody 缩进 JSON 正文，非 JSON 保持原文
export function prettyBody(text: string): string {
  try {
    return JSON.stringify(JSON.parse(text), null, 2)
  } catch {
    return text
  }
}

export function byteLength(text: string): number {
  return new TextEncoder().encode(text).length
}

export function logField(entry: AdminLog, key: string): string | undefined {
  return entry.fields?.find((field) => field.key === key)?.value
}

// logDuration 返回日志时长字段（默认 duration）的毫秒数，没有该字段时返回 undefined
export function logDuration(entry: AdminLog, key = 'duration'): number | undefined {
  const value = logField(entry, key)
  return value === undefined ? undefined : parseGoDuration(value)
}

// attemptMessage 是上游尝试失败后换账户重试的日志消息
const attemptMessage = '账号切换'

// isAttempt 判断日志是否记录一次失败后换账户的上游尝试
export function isAttempt(entry: AdminLog): boolean {
  return entry.message === attemptMessage
}

// waitMessage 与 resumeMessage 是流式输出中模型停顿与恢复输出的日志消息
const waitMessage = '等待模型继续输出'
const resumeMessage = '模型继续输出'

// TimelineStep 是请求时间线中的一步：event 为来源、级别与消息相同的连续进度事件，pause 为同一来源模型停顿期间的等待事件与随后的恢复事件
export interface TimelineStep {
  kind: 'event' | 'pause'
  events: AdminLog[]
}

// TimelineItem 是请求时间线的一行：一步，或一次失败后换账户的尝试及该次尝试的全部步骤
export type TimelineItem =
  | TimelineStep
  | { kind: 'attempt'; attempt: AdminLog; steps: TimelineStep[] }

// requestTimeline 把请求事件整理为时间线：每次换账户前的事件并入该次尝试，其余事件按 appendStep 合并
export function requestTimeline(events: AdminLog[]): TimelineItem[] {
  const items: TimelineItem[] = []
  let pending: AdminLog[] = []
  const flush = () => {
    for (const event of pending) appendStep(items, event)
    pending = []
  }
  for (const event of events) {
    if (event.event !== 'request.progress') {
      flush()
      appendStep(items, event)
    } else if (isAttempt(event)) {
      const steps: TimelineStep[] = []
      for (const item of [...pending, event]) appendStep(steps, item)
      items.push({ kind: 'attempt', attempt: event, steps })
      pending = []
    } else {
      pending.push(event)
    }
  }
  flush()
  return items
}

// pauseResumed 判断停顿是否已以恢复输出结束
export function pauseResumed(step: TimelineStep): boolean {
  return step.events.at(-1)!.message === resumeMessage
}

// pauseDuration 返回停顿的毫秒数：恢复时为恢复事件记录的等待时长，仍在等待时为最近一次等待事件记录的时长
export function pauseDuration(step: TimelineStep): number {
  return logDuration(step.events.at(-1)!, 'waited') ?? 0
}

// pauseStart 返回停顿开始的时刻，即最后一次收到输出的时刻
export function pauseStart(step: TimelineStep): Date {
  return new Date(Date.parse(step.events.at(-1)!.time) - pauseDuration(step))
}

// appendStep 把事件追加到时间线：等待模型继续输出的事件与随后同一来源的恢复事件合为一步停顿，其余与上一步同为来源、级别与消息相同的进度事件并入该步
function appendStep(items: TimelineItem[], event: AdminLog): void {
  const last = items.at(-1)
  const openPause =
    last?.kind === 'pause' && !pauseResumed(last) && last.events[0]!.source === event.source
      ? last
      : undefined
  if (event.event === 'request.progress' && event.message === waitMessage) {
    if (openPause) openPause.events.push(event)
    else items.push({ kind: 'pause', events: [event] })
    return
  }
  if (event.event === 'request.progress' && event.message === resumeMessage && openPause) {
    openPause.events.push(event)
    return
  }
  const previous = last?.kind === 'event' ? last.events.at(-1)! : undefined
  if (
    last?.kind === 'event' &&
    previous?.event === 'request.progress' &&
    event.event === 'request.progress' &&
    previous.source === event.source &&
    previous.level === event.level &&
    previous.message === event.message
  ) {
    last.events.push(event)
    return
  }
  items.push({ kind: 'event', events: [event] })
}

// blockFieldKeys 是另起一行显示的长字段
const blockFieldKeys = new Set(['error', 'reason'])

// isBlockField 判断日志字段是否另起一行显示
export function isBlockField(field: LogField): boolean {
  return blockFieldKeys.has(field.key)
}

const levelRanks: Record<AdminLog['level'], number> = { INFO: 1, WARN: 2, ERROR: 3 }

function severerLevel(current: AdminLog['level'], next: AdminLog['level']): AdminLog['level'] {
  return levelRanks[next] > levelRanks[current] ? next : current
}

// mergeStage 把一条运行日志并入阶段卡片，卡片保持首条消息的时间并取最严重的级别
function mergeStage(row: StageRow, entry: AdminLog): void {
  row.events.push(entry)
  row.entry = { ...row.events[0]!, level: severerLevel(row.entry.level, entry.level) }
}

// groupStage 按来源与阶段名把运行日志并入阶段卡片：结束日志结束进行中的卡片，没有进行中的卡片时自成一张已结束的卡片，步骤号不大于当前步骤的日志开始新卡片，不属于阶段卡片时返回 false
function groupStage(rows: LogRow[], stages: Map<string, StageRow>, entry: AdminLog): boolean {
  const stage = entry.stage
  if (stage === undefined) return false
  const key = `${entry.source}\n${stage.name}`
  const open = stages.get(key)
  if (stage.state !== undefined) {
    if (open === undefined) {
      rows.push({
        key: entryKey(entry),
        entry,
        events: [entry],
        stage: { name: stage.name, step: 0, steps: 0, state: stage.state },
      })
      return true
    }
    mergeStage(open, entry)
    open.stage.state = stage.state
    stages.delete(key)
    return true
  }
  if (open !== undefined && (stage.step === undefined || stage.step > open.stage.step)) {
    mergeStage(open, entry)
    if (stage.step !== undefined) {
      open.stage.step = stage.step
      open.stage.steps = stage.steps ?? 0
    }
    return true
  }
  const row: StageRow = {
    key: entryKey(entry),
    entry,
    events: [entry],
    stage: { name: stage.name, step: stage.step ?? 0, steps: stage.steps ?? 0, state: 'running' },
  }
  rows.push(row)
  stages.set(key, row)
  return true
}

// countsTokens 判断请求是否只计算 token 数，路径与用量统计排除的相同
export function countsTokens(path: string | undefined): boolean {
  return /(:countTokens|\/count_tokens|\/input_tokens)$/.test(path ?? '')
}

// cachedSources 缓存每条 LogRow 已计算过的账户来源列表，同一行对象直接复用
const cachedSources = new WeakMap<LogRow, string[]>()

// requestSources 返回请求依次用到的账户，还没有账户事件时返回请求自身的来源
export function requestSources(row: LogRow): string[] {
  const hit = cachedSources.get(row)
  if (hit !== undefined) return hit
  const sources = new Set<string>()
  for (const event of row.events) {
    if (event.source !== 'request') sources.add(event.source)
  }
  const result = sources.size > 0 ? [...sources] : [row.entry.source]
  cachedSources.set(row, result)
  return result
}

// groupLogs 按请求标识合并生命周期、按来源与阶段名合并分阶段运行日志，并保持服务事件的原始顺序；previous 中事件相同的行沿用原对象
export function groupLogs(logs: AdminLog[], previous: ReadonlyMap<string, LogRow>): LogRow[] {
  const rows: LogRow[] = []
  const requests = new Map<string, LogRow>()
  const stages = new Map<string, StageRow>()
  for (const entry of logs) {
    const id = entry.request?.id
    const row = id ? requests.get(id) : undefined
    if (row) {
      row.events.push(entry)
      row.entry = { ...entry, request: { ...row.entry.request!, ...entry.request! } }
    } else if (id || !groupStage(rows, stages, entry)) {
      const next = { key: id || entryKey(entry), entry, events: [entry] }
      rows.push(next)
      if (id) requests.set(id, next)
    }
  }
  return rows.map((row) => {
    const old = previous.get(row.key)
    return old !== undefined &&
      old.events.length === row.events.length &&
      old.events[0] === row.events[0] &&
      old.events.at(-1) === row.events.at(-1)
      ? old
      : row
  })
}

export interface LogGroupSnapshot {
  rows: LogRow[]
  sources: string[]
}

export interface LogGrouper {
  update(logs: AdminLog[]): LogGroupSnapshot
}

// createLogGrouper 返回增量日志分组器：尾部追加与满窗滑窗时只处理变更条目，并同步维护去重有序的来源列表
export function createLogGrouper(): LogGrouper {
  let lastLogs: AdminLog[] = []
  let rows: LogRow[] = []
  let baseOffset = 0
  const requests = new Map<string, number>()
  const stages = new Map<string, number>()
  const sourceCounts = new Map<string, number>()
  let sortedSources: string[] = []
  let sourcesDirty = false
  let lastSnapshot: LogGroupSnapshot = { rows: [], sources: [] }

  const addSource = (source: string) => {
    if (!source) return
    const next = (sourceCounts.get(source) ?? 0) + 1
    sourceCounts.set(source, next)
    if (next === 1) sourcesDirty = true
  }

  const removeSource = (source: string) => {
    if (!source) return
    const next = (sourceCounts.get(source) ?? 0) - 1
    if (next <= 0) {
      sourceCounts.delete(source)
      sourcesDirty = true
    } else {
      sourceCounts.set(source, next)
    }
  }

  const appendEntry = (entry: AdminLog) => {
    addSource(entry.source)
    const id = entry.request?.id
    if (id) {
      const slot = requests.get(id)
      if (slot !== undefined) {
        const idx = slot - baseOffset
        const old = rows[idx]!
        rows[idx] = {
          key: old.key,
          entry: { ...entry, request: { ...old.entry.request!, ...entry.request! } },
          events: [...old.events, entry],
        }
        return
      }
      const next: LogRow = { key: id, entry, events: [entry] }
      requests.set(id, baseOffset + rows.length)
      rows.push(next)
      return
    }
    const stage = entry.stage
    if (stage !== undefined) {
      const key = `${entry.source}\n${stage.name}`
      const openSlot = stages.get(key)
      if (stage.state !== undefined) {
        if (openSlot === undefined) {
          rows.push({
            key: entryKey(entry),
            entry,
            events: [entry],
            stage: { name: stage.name, step: 0, steps: 0, state: stage.state },
          })
          return
        }
        const idx = openSlot - baseOffset
        const open = rows[idx]! as StageRow
        const events = [...open.events, entry]
        rows[idx] = {
          key: open.key,
          entry: { ...events[0]!, level: severerLevel(open.entry.level, entry.level) },
          events,
          stage: { ...open.stage, state: stage.state },
        }
        stages.delete(key)
        return
      }
      if (openSlot !== undefined) {
        const idx = openSlot - baseOffset
        const open = rows[idx]! as StageRow
        if (stage.step === undefined || stage.step > open.stage.step) {
          const events = [...open.events, entry]
          rows[idx] = {
            key: open.key,
            entry: { ...events[0]!, level: severerLevel(open.entry.level, entry.level) },
            events,
            stage:
              stage.step !== undefined
                ? { ...open.stage, step: stage.step, steps: stage.steps ?? 0 }
                : open.stage,
          }
          return
        }
      }
      const next: StageRow = {
        key: entryKey(entry),
        entry,
        events: [entry],
        stage: {
          name: stage.name,
          step: stage.step ?? 0,
          steps: stage.steps ?? 0,
          state: 'running',
        },
      }
      stages.set(key, baseOffset + rows.length)
      rows.push(next)
      return
    }
    rows.push({ key: entryKey(entry), entry, events: [entry] })
  }

  const rebuild = (logs: AdminLog[]) => {
    const previous = new Map<string, LogRow>(rows.map((row) => [row.key, row]))
    rows = []
    baseOffset = 0
    requests.clear()
    stages.clear()
    sourceCounts.clear()
    for (const entry of logs) appendEntry(entry)
    for (let i = 0; i < rows.length; i++) {
      const row = rows[i]!
      const old = previous.get(row.key)
      if (
        old !== undefined &&
        old.events.length === row.events.length &&
        old.events[0] === row.events[0] &&
        old.events.at(-1) === row.events.at(-1)
      ) {
        rows[i] = old
      }
    }
    sourcesDirty = true
  }

  const tryIncremental = (logs: AdminLog[]): boolean => {
    if (lastLogs.length === 0 || logs.length === 0) return false
    // 1. 纯尾部追加
    if (
      logs.length >= lastLogs.length &&
      logs[0] === lastLogs[0] &&
      logs[lastLogs.length - 1] === lastLogs[lastLogs.length - 1]
    ) {
      for (let i = lastLogs.length; i < logs.length; i++) appendEntry(logs[i]!)
      return true
    }
    // 2. 满窗滑窗截断头部 dropped 条并追加尾部新条目；若窗口边界有跨界请求/阶段，仅局部重算头部前缀
    const first = logs[0]!
    const scanLimit = Math.min(lastLogs.length, 2048)
    let dropped = -1
    for (let i = 1; i < scanLimit; i++) {
      if (lastLogs[i] === first) {
        dropped = i
        break
      }
    }
    if (dropped <= 0) return false
    const overlap = lastLogs.length - dropped
    if (overlap <= 0 || overlap > logs.length) return false
    if (logs[overlap - 1] !== lastLogs[lastLogs.length - 1]) return false

    const prefixCap = Math.min(overlap, 256)
    const entryIndex = new Map<AdminLog, number>()
    for (let i = 0; i < dropped; i++) entryIndex.set(lastLogs[i]!, i)
    for (let i = 0; i < prefixCap; i++) entryIndex.set(logs[i]!, dropped + i)

    let targetEnd = dropped
    let trim = 0
    let covered = 0
    while (trim < rows.length && covered < targetEnd) {
      const row = rows[trim]!
      for (const ev of row.events) {
        const pos = entryIndex.get(ev)
        if (pos === undefined) return false
        if (pos + 1 > targetEnd) targetEnd = pos + 1
      }
      covered += row.events.length
      trim++
    }
    if (covered !== targetEnd) return false

    const keepPrefixLen = targetEnd - dropped
    if (keepPrefixLen > 0) {
      for (let i = 0; i < trim; i++) {
        if (rows[i]!.stage !== undefined) return false
      }
    }
    const prevRowsByKey = new Map<string, LogRow>()
    for (let i = 0; i < trim; i++) {
      const row = rows[i]!
      prevRowsByKey.set(row.key, row)
      const slot = baseOffset + i
      for (const ev of row.events) removeSource(ev.source)
      const reqId = row.entry.request?.id
      if (reqId && requests.get(reqId) === slot) requests.delete(reqId)
      if (row.stage) {
        const stageKey = `${row.entry.source}\n${row.stage.name}`
        if (stages.get(stageKey) === slot) stages.delete(stageKey)
      }
    }

    const prefixRows: LogRow[] = []
    if (keepPrefixLen > 0) {
      const prefixReqs = new Map<string, LogRow>()
      for (let i = 0; i < keepPrefixLen; i++) {
        const entry = logs[i]!
        addSource(entry.source)
        const id = entry.request?.id
        const row = id ? prefixReqs.get(id) : undefined
        if (row) {
          row.events.push(entry)
          row.entry = { ...entry, request: { ...row.entry.request!, ...entry.request! } }
        } else {
          const next: LogRow = { key: id || entryKey(entry), entry, events: [entry] }
          prefixRows.push(next)
          if (id) prefixReqs.set(id, next)
        }
      }
      for (let i = 0; i < prefixRows.length; i++) {
        const row = prefixRows[i]!
        const old = prevRowsByKey.get(row.key)
        if (
          old !== undefined &&
          old.events.length === row.events.length &&
          old.events[0] === row.events[0] &&
          old.events.at(-1) === row.events.at(-1)
        ) {
          prefixRows[i] = old
        }
      }
    }

    const newBaseOffset = baseOffset + trim - prefixRows.length
    for (let i = 0; i < prefixRows.length; i++) {
      const reqId = prefixRows[i]!.entry.request?.id
      if (reqId && !requests.has(reqId)) requests.set(reqId, newBaseOffset + i)
    }

    const tail = rows.slice(trim)
    rows = prefixRows.length > 0 ? prefixRows.concat(tail) : tail
    baseOffset = newBaseOffset
    for (let i = overlap; i < logs.length; i++) appendEntry(logs[i]!)
    return true
  }

  return {
    update(logs: AdminLog[]): LogGroupSnapshot {
      if (logs === lastLogs) return lastSnapshot
      if (!tryIncremental(logs)) rebuild(logs)
      lastLogs = logs
      if (sourcesDirty) {
        sortedSources = Array.from(sourceCounts.keys()).sort()
        sourcesDirty = false
      }
      lastSnapshot = { rows: rows.slice(), sources: sortedSources }
      return lastSnapshot
    },
  }
}
