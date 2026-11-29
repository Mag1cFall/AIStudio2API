import { apiVisible } from '@/apiModels'
import { splitReason } from '@/cooldowns'
import type { Account, Cooldown, Model, ServiceConfig, UsagePair } from '@/types'

// QuotaStatus 是账户在一个模型上的额度状态：available 可以接收请求，cooling 短时冷却，exhausted 额度用尽，unavailable 账户本身不可用
export type QuotaStatus = 'available' | 'cooling' | 'exhausted' | 'unavailable'

// exhaustedKinds 是额度用尽的冷却类型：每日限额到太平洋时间零点恢复，套餐限额到上游写明的时刻恢复，无配额是上游给该账户这个模型的上限为 0
const exhaustedKinds = new Set(['每日限额', '套餐限额', '无配额'])

// usableStates 是可以接收请求的账户状态，cooldown 的账户按各模型的冷却判断
const usableStates = new Set<Account['state']>(['ready', 'busy', 'cooldown'])

// usableAccount 判断账户已启用且处于可以接收请求的状态
export function usableAccount(account: Account): boolean {
  return account.enabled && usableStates.has(account.state)
}

// callableModels 返回账户目录中公开 API 提供、按账户权益能调用的模型：access_modes 为空时任何权益可用，含 3 时 Pro 与 Ultra 可用，含 4 时 Ultra 可用
function callableModels(
  account: Account,
  catalog: Model[],
  config: ServiceConfig | null,
): string[] {
  const modes = new Map(catalog.map((model) => [model.id, model.access_modes ?? []]))
  return account.models.filter((id) => {
    if (!apiVisible({ id }, config)) return false
    const access = modes.get(id) ?? []
    return (
      access.length === 0 ||
      (access.includes(3) &&
        (account.benefit_tier === 'Pro' || account.benefit_tier === 'Ultra')) ||
      (access.includes(4) && account.benefit_tier === 'Ultra')
    )
  })
}

// QuotaEntry 是一个账户在一个模型上的额度状态与决定它的冷却
export interface QuotaEntry {
  account: Account
  status: QuotaStatus
  cooldown?: Cooldown | undefined
}

// PoolModel 是号池中一个模型的账户分布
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

// activeCooldowns 返回各账户各模型当前生效、结束最晚的冷却：Playground 冷却记在模型 ID 上，-build 模型的冷却记在 -build 模型 ID 上（assistant 通道）；Build 代理通道的冷却不计入
export function activeCooldowns(
  cooldowns: Cooldown[],
  now: number,
): Map<string, Map<string, Cooldown>> {
  const result = new Map<string, Map<string, Cooldown>>()
  for (const cooldown of cooldowns) {
    if (cooldown.channel === 'build' || Date.parse(cooldown.until) <= now) continue
    let models = result.get(cooldown.account_id)
    if (models === undefined) result.set(cooldown.account_id, (models = new Map()))
    const current = models.get(cooldown.model_id)
    if (current === undefined || Date.parse(cooldown.until) > Date.parse(current.until))
      models.set(cooldown.model_id, cooldown)
  }
  return result
}

// cooldownStatus 返回冷却对应的额度状态
function cooldownStatus(cooldown: Cooldown): 'cooling' | 'exhausted' {
  return exhaustedKinds.has(splitReason(cooldown.reason).category) ? 'exhausted' : 'cooling'
}

// quotaEntry 返回账户在模型上的额度状态
function quotaEntry(account: Account, cooldown: Cooldown | undefined): QuotaEntry {
  if (!usableAccount(account)) return { account, status: 'unavailable', cooldown }
  if (cooldown === undefined) return { account, status: 'available' }
  return { account, status: cooldownStatus(cooldown), cooldown }
}

// poolModels 按模型汇总全部账户的额度状态，键为模型 ID
export function poolModels(
  accounts: Account[],
  cooldowns: Cooldown[],
  catalog: Model[],
  now: number,
  config: ServiceConfig | null,
): Map<string, PoolModel> {
  const active = activeCooldowns(cooldowns, now)
  const pool = new Map<string, PoolModel>()
  for (const account of accounts) {
    const own = active.get(account.id)
    for (const id of callableModels(account, catalog, config)) {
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
        const until = Date.parse(entry.cooldown.until)
        if (model.recovery === 0 || until < model.recovery) model.recovery = until
      }
    }
  }
  return pool
}

// quotaModel 把请求中的模型名对应到号池中的模型：去掉思考强度后缀，公开 API 提供的模型再去掉 -search 或 -build 后缀；不提供的模型保留原名，不记到其他模型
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

// PoolAccount 是号池中一个账户在各模型上的额度分布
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
  catalog: Model[],
  now: number,
  config: ServiceConfig | null,
): PoolAccount[] {
  const active = activeCooldowns(cooldowns, now)
  return accounts.map((account) => {
    const own = active.get(account.id)
    const models = callableModels(account, catalog, config)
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
      const until = Date.parse(entry.cooldown!.until)
      if (row.recovery === 0 || until < row.recovery) row.recovery = until
    }
    row.entries.sort(
      (left, right) =>
        Date.parse(left.cooldown!.until) - Date.parse(right.cooldown!.until) ||
        left.cooldown!.model_id.localeCompare(right.cooldown!.model_id),
    )
    return row
  })
}

// pairTotals 按 key 汇总用量组合的请求、限流与 Token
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

// recoveryTime 返回恢复时刻的本地时间，与 now 同一天时只显示时分
export function recoveryTime(until: number, now: number, locale: string): string {
  const sameDay = new Date(until).toDateString() === new Date(now).toDateString()
  return new Intl.DateTimeFormat(locale, {
    ...(sameDay ? {} : { month: 'numeric', day: 'numeric' }),
    hour: '2-digit',
    minute: '2-digit',
    hourCycle: 'h23',
  }).format(until)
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
  return new Intl.RelativeTimeFormat(locale, { numeric: 'auto' }).format(value, unit)
}
