import { apiVisible } from '@/apiModels'
import { splitReason } from '@/cooldowns'
import type { Account, Cooldown, ServiceConfig, UsagePair } from '@/types'

// QuotaStatus 是账户在一个模型上的额度状态：available 可以接收请求，cooling 短时冷却，exhausted 额度用尽，unavailable 账户本身不可用
export type QuotaStatus = 'available' | 'cooling' | 'exhausted' | 'unavailable'

// exhaustedKinds 是额度用尽的冷却类型：每日限额到太平洋时间零点恢复，套餐限额到上游写明的时刻恢复，无配额是上游给该账户这个模型的上限为 0
const exhaustedKinds = new Set(['每日限额', '套餐限额', '无配额'])

// usableStates 是可以接收请求的账户状态，cooldown 的账户按各模型的冷却判断
const usableStates = new Set<Account['state']>(['ready', 'busy', 'cooldown'])

export function usableAccount(account: Account): boolean {
  return account.enabled && usableStates.has(account.state)
}

// callableModels 返回账户可以调用且公开 API 提供的模型：能否调用由后端按选号的同一判定给出，公开 API 是否提供由设置决定
function callableModels(account: Account, config: ServiceConfig | null): string[] {
  return account.callable_models.filter((id) => apiVisible({ id }, config))
}

// QuotaEntry 是一个账户在一个模型上的额度状态与决定它的冷却
export interface QuotaEntry {
  account: Account
  status: QuotaStatus
  cooldown?: Cooldown | undefined
}

export interface PoolModel {
  id: string
  total: number
  available: number
  cooling: number
  exhausted: number
  unavailable: number
  // recovery 是冷却与用尽的账户中最早恢复的时刻（毫秒），没有时为 0
  recovery: number
  entries: QuotaEntry[]
}

// parsedUntil 缓存冷却对象到期时间戳（毫秒），避免列表聚合与排序重复调用 Date.parse
const parsedUntil = new WeakMap<Cooldown, number>()

function cooldownUntil(cooldown: Cooldown): number {
  let ts = parsedUntil.get(cooldown)
  if (ts === undefined) {
    ts = Date.parse(cooldown.until)
    parsedUntil.set(cooldown, ts)
  }
  return ts
}

// activeCooldowns 返回各账户各模型当前生效且结束最晚的冷却
// Playground 记在模型 ID 上，-build 记在 -build 模型 ID 上（assistant 通道），Build 代理通道冷却不计入
export function activeCooldowns(
  cooldowns: Cooldown[],
  now: number,
): Map<string, Map<string, Cooldown>> {
  const result = new Map<string, Map<string, Cooldown>>()
  for (const cooldown of cooldowns) {
    if (cooldown.channel === 'build' || cooldown.channel === 'search') continue
    const until = cooldownUntil(cooldown)
    if (until <= now) continue
    let models = result.get(cooldown.account_id)
    if (models === undefined) result.set(cooldown.account_id, (models = new Map()))
    const current = models.get(cooldown.model_id)
    if (current === undefined || until > cooldownUntil(current))
      models.set(cooldown.model_id, cooldown)
  }
  return result
}

function cooldownStatus(cooldown: Cooldown): 'cooling' | 'exhausted' {
  return exhaustedKinds.has(splitReason(cooldown.reason).category) ? 'exhausted' : 'cooling'
}

function quotaEntry(account: Account, cooldown: Cooldown | undefined): QuotaEntry {
  if (!usableAccount(account)) return { account, status: 'unavailable', cooldown }
  if (cooldown === undefined) return { account, status: 'available' }
  return { account, status: cooldownStatus(cooldown), cooldown }
}

// poolModels 按模型汇总全部账户的额度状态，键为模型 ID
export function poolModels(
  accounts: Account[],
  cooldowns: Cooldown[],
  now: number,
  config: ServiceConfig | null,
): Map<string, PoolModel> {
  const active = activeCooldowns(cooldowns, now)
  const pool = new Map<string, PoolModel>()
  for (const account of accounts) {
    const own = active.get(account.id)
    for (const id of callableModels(account, config)) {
      let model = pool.get(id)
      if (model === undefined) {
        model = {
          id,
          total: 0,
          available: 0,
          cooling: 0,
          exhausted: 0,
          unavailable: 0,
          recovery: 0,
          entries: [],
        }
        pool.set(id, model)
      }
      const entry = quotaEntry(account, own?.get(id))
      model.total++
      model[entry.status]++
      model.entries.push(entry)
      if (entry.cooldown && entry.status !== 'unavailable') {
        const until = cooldownUntil(entry.cooldown)
        if (model.recovery === 0 || until < model.recovery) model.recovery = until
      }
    }
  }
  return pool
}

// quotaModel 把请求模型名映射到号池模型：先去思考强度后缀，公开 API 提供的模型再去 -search 或 -build 后缀
// 非公开模型保留原名，不归并到其他模型
export function quotaModel(
  id: string,
  pool: Map<string, PoolModel>,
  config: ServiceConfig | null,
): string {
  const plain = id.replace(/\([^()]*\)$/, '')
  if (pool.has(plain) || !apiVisible({ id: plain }, config)) return plain
  const stripped = plain.replace(/-(search|build)$/, '')
  return pool.has(stripped) ? stripped : plain
}

export interface PoolAccount {
  account: Account
  total: number
  available: number
  cooling: number
  exhausted: number
  unavailable: number
  // recovery 是冷却与用尽的模型中最早恢复的时刻（毫秒），没有时为 0
  recovery: number
  // entries 是冷却或用尽的模型，按恢复时间先后排列
  entries: QuotaEntry[]
}

// poolAccounts 按账户汇总各模型的额度状态，账户本身不可用时全部模型记为不可用
export function poolAccounts(
  accounts: Account[],
  cooldowns: Cooldown[],
  now: number,
  config: ServiceConfig | null,
): PoolAccount[] {
  const active = activeCooldowns(cooldowns, now)
  return accounts.map((account) => {
    const own = active.get(account.id)
    const models = callableModels(account, config)
    const row: PoolAccount = {
      account,
      total: models.length,
      available: 0,
      cooling: 0,
      exhausted: 0,
      unavailable: 0,
      recovery: 0,
      entries: [],
    }
    for (const id of models) {
      const entry = quotaEntry(account, own?.get(id))
      row[entry.status]++
      if (entry.status !== 'cooling' && entry.status !== 'exhausted') continue
      row.entries.push(entry)
      const until = cooldownUntil(entry.cooldown!)
      if (row.recovery === 0 || until < row.recovery) row.recovery = until
    }
    row.entries.sort(
      (left, right) =>
        cooldownUntil(left.cooldown!) - cooldownUntil(right.cooldown!) ||
        left.cooldown!.model_id.localeCompare(right.cooldown!.model_id),
    )
    return row
  })
}

export function pairTotals(
  pairs: UsagePair[],
  key: (pair: UsagePair) => string,
): Map<string, { requests: number; rate_limited: number; total_tokens: number }> {
  const totals = new Map<string, { requests: number; rate_limited: number; total_tokens: number }>()
  for (const pair of pairs) {
    const name = key(pair)
    const total = totals.get(name) ?? { requests: 0, rate_limited: 0, total_tokens: 0 }
    total.requests += pair.requests
    total.rate_limited += pair.rate_limited
    total.total_tokens += pair.total_tokens
    totals.set(name, total)
  }
  return totals
}

// timeFormats 与 relativeFormats 按语言缓存 Intl 格式化器，避免长列表逐行重复构造
const timeFormats = new Map<string, Intl.DateTimeFormat>()
const relativeFormats = new Map<string, Intl.RelativeTimeFormat>()

// recoveryTime 返回恢复时刻的本地时间，与 now 同一天时只显示时分
export function recoveryTime(until: number, now: number, locale: string): string {
  const untilDate = new Date(until)
  const nowDate = new Date(now)
  const sameDay =
    untilDate.getFullYear() === nowDate.getFullYear() &&
    untilDate.getMonth() === nowDate.getMonth() &&
    untilDate.getDate() === nowDate.getDate()
  const key = `${locale}:${sameDay ? '1' : '0'}`
  let format = timeFormats.get(key)
  if (format === undefined) {
    format = new Intl.DateTimeFormat(locale, {
      ...(sameDay ? {} : { month: 'numeric', day: 'numeric' }),
      hour: '2-digit',
      minute: '2-digit',
      hourCycle: 'h23',
    })
    timeFormats.set(key, format)
  }
  return format.format(until)
}

// recoveryRelative 返回距恢复时刻的相对时间，一小时内按分钟，一天内按小时，其余按天
export function recoveryRelative(until: number, now: number, locale: string): string {
  const seconds = Math.max(1, Math.round((until - now) / 1000))
  const [value, unit] =
    seconds < 3600
      ? [Math.ceil(seconds / 60), 'minute' as const]
      : seconds < 86_400
        ? [Math.round(seconds / 3600), 'hour' as const]
        : [Math.round(seconds / 86_400), 'day' as const]
  let format = relativeFormats.get(locale)
  if (format === undefined) {
    format = new Intl.RelativeTimeFormat(locale, { numeric: 'auto' })
    relativeFormats.set(locale, format)
  }
  return format.format(value, unit)
}
