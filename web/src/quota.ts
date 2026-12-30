import { apiVisible } from '@/apiModels'
import { splitReason } from '@/cooldowns'
import type {
  Account,
  Cooldown,
  QuotaLimit,
  QuotaModelSummary,
  QuotaReport,
  ServiceConfig,
} from '@/types'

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

// recordAge 是上限记录标出日期的期限，单位毫秒
const recordAge = 30 * 86_400_000

// recordSince 返回超过 30 天的记录的毫秒时间戳，30 天以内为 0
function recordSince(time: string, now: number): number {
  const at = Date.parse(time)
  return now - at > recordAge ? at : 0
}

// QuotaCap 是一项每日上限：estimated 表示取自同档的其他账户，since 是超过 30 天的记录的毫秒时间戳，30 天以内为 0
export interface QuotaCap {
  value: number
  estimated: boolean
  since: number
}

// QuotaCaps 是一个账户在一个模型上的每日次数与输入 Token 上限，null 表示没有观测
export interface QuotaCaps {
  reqCap: QuotaCap | null
  tokenCap: QuotaCap | null
}

// QuotaUsage 是一个账户在一个模型上今日成功请求的次数与输入 Token
export interface QuotaUsage {
  requests: number
  inputTokens: number
}

// TierLimit 是归入一个档位的每日限额观测
export type TierLimit = QuotaLimit & { tier: string }

// tierLimits 把观测归入档位：没有写明档位的按该账户现在的档位，账户已移除时不用
export function tierLimits(
  limits: QuotaLimit[],
  accounts: Pick<Account, 'id' | 'benefit_tier'>[],
): TierLimit[] {
  const tiers = new Map(accounts.map((account) => [account.id, account.benefit_tier]))
  return limits.flatMap((item) => {
    const tier = item.tier ?? tiers.get(item.account)
    return tier ? [{ ...item, tier }] : []
  })
}

// accountCaps 返回账户的每日上限，同一档位的账户共用一个数：次数取这个档位最近一次报文，Token 取这个档位在窗口内最近 3 次撞限用量的最大值，窗口内没有时取窗口外的
// limits 是同一模型的观测，按时间先后排列
// 账户仍可用而今日用量已超过上限一成时，该上限已经过时，视为没有观测
export function accountCaps(
  limits: TierLimit[],
  account: Pick<Account, 'id' | 'benefit_tier'>,
  used: QuotaUsage,
  exhausted: boolean,
  now: number,
): QuotaCaps {
  const seen = limits.filter((item) => item.tier === account.benefit_tier)
  const cap = (value: number, use: number, from: QuotaLimit[]): QuotaCap | null =>
    value > 0 && (exhausted || use <= value * 1.1)
      ? {
          value,
          estimated: !from.some((item) => item.account === account.id),
          since: recordSince(from.at(-1)!.time, now),
        }
      : null
  const requests = seen.filter((item) => item.requests !== undefined)
  const byTokens = seen.filter((item) => item.input_tokens !== undefined)
  const recent = byTokens.filter((item) => !item.old)
  const tokens = (recent.length > 0 ? recent : byTokens).slice(-3)
  const latest = requests.at(-1)?.requests ?? 0
  return {
    reqCap: cap(
      latest,
      used.requests,
      requests.filter((item) => item.requests === latest),
    ),
    tokenCap: cap(
      Math.max(0, ...tokens.map((item) => item.input_tokens!)),
      used.inputTokens,
      tokens,
    ),
  }
}

// QuotaRemaining 是账户今日还能成功请求的次数，first 是次数与 Token 都有上限时先到的一项
export interface QuotaRemaining {
  count: number
  first?: 'requests' | 'tokens'
}

// accountRemaining 以每日上限减去今日用量估算剩余次数，两项上限都没有观测时为 null；avgInput 是平均每次请求的输入 Token
// maxRequests 是这个模型各档位次数上限中最大的一个，只知道 Token 上限的账户不超过它，0 表示没有
export function accountRemaining(
  caps: QuotaCaps,
  used: QuotaUsage,
  avgInput: number,
  maxRequests: number,
  exhausted: boolean,
): QuotaRemaining | null {
  if (exhausted) return { count: 0 }
  const byRequests = caps.reqCap && Math.max(0, caps.reqCap.value - used.requests)
  const byTokens =
    caps.tokenCap && avgInput > 0
      ? Math.floor(Math.max(0, caps.tokenCap.value - used.inputTokens) / avgInput)
      : null
  if (byTokens === null) return byRequests === null ? null : { count: byRequests }
  if (byRequests === null) {
    const left = maxRequests > 0 ? Math.max(0, maxRequests - used.requests) : Infinity
    return { count: Math.min(byTokens, left) }
  }
  return byTokens < byRequests
    ? { count: byTokens, first: 'tokens' }
    : { count: byRequests, first: 'requests' }
}

// averageInput 返回一个模型平均每次成功请求的输入 Token，由今日用量与近日一天的平均用量合并算出，没有请求时为 0
export function averageInput(summary: QuotaModelSummary | undefined): number {
  if (summary === undefined) return 0
  const requests = summary.today_ok + summary.avg_day_ok
  return requests > 0 ? (summary.today_in_tokens + summary.avg_day_in_tokens) / requests : 0
}

// limitChange 返回一个模型在估算窗口内最近撞限的档位上，每日上限比调整前变化的百分比，没有明显调整时为 0
// 次数与上一个不同的报文值比较；Token 按最近 3 次与再往前 3 次的最大用量比较，相差不到 12% 视为没有调整
export function limitChange(limits: TierLimit[]): number {
  const recent = limits.filter((item) => !item.old)
  const seen = recent.filter((item) => item.tier === recent.at(-1)?.tier)
  const percent = (now: number, before: number) => Math.round((now / before - 1) * 100)
  const requests = seen.flatMap((item) => item.requests ?? [])
  const before = requests.filter((value) => value !== requests.at(-1)).at(-1)
  if (before !== undefined) return percent(requests.at(-1)!, before)
  const tokens = seen.flatMap((item) => item.input_tokens ?? [])
  if (tokens.length < 6) return 0
  const change = percent(Math.max(...tokens.slice(-3)), Math.max(...tokens.slice(-6, -3)))
  return Math.abs(change) >= 12 ? change : 0
}

export interface QuotaForecast {
  value: number
  samples: number
}

// 同模型、同档位按账号和配额日去重。当天的实时冷却与账本有重叠，使用最新成功计数。
export function planForecasts(
  pool: Map<string, PoolModel>,
  config: ServiceConfig | null,
  report: QuotaReport,
  usage: (account: string, model: string) => QuotaUsage,
  now: number,
): Map<string, Map<string, QuotaForecast>> {
  const observations = new Map<string, Map<string, Map<string, number>>>()
  const add = (model: string, id: string, tier: string, day: string, requests: number) => {
    if (!tier || tier === 'Unknown' || !Number.isSafeInteger(requests) || requests <= 0) return
    const tiers = observations.get(model) ?? new Map<string, Map<string, number>>()
    const samples = tiers.get(tier) ?? new Map<string, number>()
    const key = day + '|' + id
    samples.set(key, Math.max(samples.get(key) ?? 0, requests))
    tiers.set(tier, samples)
    observations.set(model, tiers)
  }
  const accounts = new Map<string, string>()
  const reset = Date.parse(report.next_reset)
  for (const [model, { entries }] of pool) {
    for (const { account, status, cooldown } of entries) {
      accounts.set(account.id, account.benefit_tier)
      if (
        status !== 'exhausted' ||
        !cooldown ||
        splitReason(cooldown.reason).category !== '套餐限额'
      )
        continue
      const until = cooldownUntil(cooldown)
      if (reset > now && Math.abs(until - reset) <= 10 * 60_000) {
        add(
          model,
          account.id,
          account.benefit_tier,
          report.today_qday,
          usage(account.id, model).requests,
        )
      }
    }
  }
  for (const item of report.plan_samples ?? []) {
    const model = quotaModel(item.model, pool, config)
    const tier = item.tier || accounts.get(item.account)
    if (!tier) continue
    const today = item.qday === report.today_qday
    add(
      model,
      item.account,
      tier,
      item.qday,
      today ? Math.max(item.requests, usage(item.account, model).requests) : item.requests,
    )
  }
  const result = new Map<string, Map<string, QuotaForecast>>()
  for (const [model, tiers] of observations) {
    const byTier = new Map<string, QuotaForecast>()
    for (const [tier, samples] of tiers) {
      const sum = Array.from(samples.values()).reduce((a, b) => a + b, 0)
      byTier.set(tier, { value: Math.round(sum / samples.size), samples: samples.size })
    }
    result.set(model, byTier)
  }
  return result
}

// AccountQuota 是一个账户在一个模型上的今日用量、每日上限与预估剩余，remaining 为 null 表示上限未知或账户不可用
export interface AccountQuota extends QuotaUsage, QuotaCaps {
  forecast?: QuotaForecast | undefined
  remaining: QuotaRemaining | null
}

// accountQuota 汇总一个账户在一个模型上的额度，limits 是这个模型在各档位的全部观测
export function accountQuota(
  account: Pick<Account, 'id' | 'benefit_tier'>,
  status: QuotaStatus,
  used: QuotaUsage,
  limits: TierLimit[],
  summary: QuotaModelSummary | undefined,
  now: number,
  forecasts?: ReadonlyMap<string, QuotaForecast>,
): AccountQuota {
  const exhausted = status === 'exhausted'
  const caps = accountCaps(limits, account, used, exhausted, now)
  // 预测只用于补全缺失的模型额度，避免与明确的次数上限或 Token 上限重复计算。
  const forecast = !caps.reqCap && !caps.tokenCap ? forecasts?.get(account.benefit_tier) : undefined
  if (forecast) {
    const count = exhausted ? 0 : Math.max(0, forecast.value - used.requests)
    return { ...used, ...caps, forecast, remaining: status === 'unavailable' ? null : { count } }
  }
  const byTier = new Map(
    limits.flatMap((item) => (item.requests ? [[item.tier, item.requests]] : [])),
  )
  return {
    ...used,
    ...caps,
    remaining:
      status === 'unavailable'
        ? null
        : accountRemaining(
            caps,
            used,
            averageInput(summary),
            Math.max(0, ...byTier.values()),
            exhausted,
          ),
  }
}

// ModelQuota 是一个模型在全部账户上的额度：accounts 与传入的 entries 同序
export interface ModelQuota {
  accounts: AccountQuota[]
  // capChange 是上限最近一次调整的百分比，没有调整时为 0
  capChange: number
  // remaining 是上限已知的可用账户的剩余合计，没有可以合计的账户时为 null；partial 表示还有可用账户的上限未知
  remaining: number | null
  partial: boolean
  // runwayMinutes 是按最近一小时的速度用完剩余次数的分钟数，无法估算时为 null
  runwayMinutes: number | null
}

// modelQuota 汇总一个模型的额度，usage 返回账户今日在这个模型上的用量
export function modelQuota(
  entries: Pick<QuotaEntry, 'account' | 'status'>[],
  usage: (account: string) => QuotaUsage,
  limits: TierLimit[],
  summary: QuotaModelSummary | undefined,
  now: number,
  forecasts?: ReadonlyMap<string, QuotaForecast>,
): ModelQuota {
  const accounts = entries.map(({ account, status }) =>
    accountQuota(account, status, usage(account.id), limits, summary, now, forecasts),
  )
  const usable = accounts.filter((_, index) => entries[index]!.status !== 'unavailable')
  const known = usable.flatMap((item) => item.remaining?.count ?? [])
  const partial = known.length < usable.length
  const total = known.reduce((sum, count) => sum + count, 0)
  // 上限已知的账户都已用尽而其余账户未知时，合计没有意义
  const remaining = known.length === 0 || (partial && total === 0) ? null : total
  const rate = summary?.recent_hour_ok ?? 0
  return {
    accounts,
    capChange: limitChange(limits),
    remaining,
    partial,
    runwayMinutes: remaining && !partial && rate > 0 ? Math.round((remaining / rate) * 60) : null,
  }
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
