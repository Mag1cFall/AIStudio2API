import type { AccountQuota, QuotaStatus } from '@/quota'
import type { TranslationKey } from '@/i18n'

// Detail 是一个账户在一个模型上的额度：档位、状态、恢复时刻、今日用量、预估剩余与单号上限
export interface Detail extends AccountQuota {
  key: string
  label: string
  tier: string
  status: QuotaStatus
  // reason 是账户不可用的原因，可用的账户为空
  reason: string
  // until 是冷却结束的毫秒时间戳，0 表示没有冷却
  until: number
}

// Row 是号池额度的一行：一个模型在各账户上，或一个账户在各模型上，details 与各状态的数量一一对应
export interface Row {
  id: string
  name: string
  // tier 是账户的档位，模型为空
  tier: string
  // state 是账户不可用的原因，模型与可用的账户为空
  state: string
  total: number
  available: number
  cooling: number
  exhausted: number
  unavailable: number
  recovery: number
  requests: number
  inputTokens: number
  // capChange、remaining、partial 与 runwayMinutes 只有模型才有
  capChange: number
  remaining: number | null
  partial: boolean
  runwayMinutes: number | null
  details: Detail[]
  // search 是账户今日的 Google 搜索次数，只有账户才有
  search?: Detail | undefined
}

// segments 是彩条的四段，图例按同样的顺序
export const segments: { status: QuotaStatus; color: string; label: TranslationKey }[] = [
  { status: 'available', color: 'bg-green-500', label: 'quota.statusAvailable' },
  { status: 'cooling', color: 'bg-yellow-400', label: 'quota.statusCooling' },
  { status: 'exhausted', color: 'bg-red-500', label: 'quota.statusExhausted' },
  { status: 'unavailable', color: 'bg-line-strong', label: 'quota.statusUnavailable' },
]

// byTokens 判断一个账户在一个模型上先用到的是不是 Token 上限
export function byTokens(detail: Detail): boolean {
  return (
    detail.tokenCap !== null && (detail.reqCap === null || detail.remaining?.first === 'tokens')
  )
}

// share 是一个账户剩余占上限的比例，上限未知时为 null
export function share(detail: Detail): number | null {
  if (!detail.remaining) return null
  if (byTokens(detail)) return Math.max(0, 1 - detail.inputTokens / detail.tokenCap!.value)
  return totalShare([detail])
}

// totalShare 是上限已知的账户剩余次数的合计占其上限合计的比例
export function totalShare(details: Detail[]): number {
  let left = 0
  let used = 0
  for (const detail of details) {
    if (!detail.remaining) continue
    left += detail.remaining.count
    used += detail.requests
  }
  return left + used > 0 ? left / (left + used) : 0
}

// Group 是展开后的一栏：状态相同的账户或模型
export interface Group {
  status: QuotaStatus
  color: string
  label: TranslationKey
  items: Detail[]
}

// groupsOf 按彩条的四类分栏：可用的剩得多的在前，冷却与用尽的先恢复的在前，不可用的按原因排在一起，相同时按名称
export function groupsOf(details: Detail[]): Group[] {
  return segments
    .map((segment) => ({
      ...segment,
      items: details
        .filter((detail) => detail.status === segment.status)
        .sort(
          (left, right) =>
            left.until - right.until ||
            left.reason.localeCompare(right.reason) ||
            (segment.status === 'available'
              ? (right.remaining?.count ?? -1) - (left.remaining?.count ?? -1) ||
                right.requests - left.requests
              : 0) ||
            left.label.localeCompare(right.label),
        ),
    }))
    .filter((group) => group.items.length > 0)
}
