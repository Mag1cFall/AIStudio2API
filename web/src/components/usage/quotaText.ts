import { useI18n } from '@/i18n'
import { recoveryRelative, recoveryTime, type QuotaForecast } from '@/quota'
import { useUsageFormat } from './format'
import { byTokens, type Detail, type Row } from './quotaRows'

// runoutWindow 是写出用完时刻的期限，单位毫秒
const runoutWindow = 3 * 3_600_000

// useQuotaText 把额度写成界面上的短句，列表、悬停与展开共用
export function useQuotaText() {
  const { t, locale } = useI18n()
  const { compact, integer, monthDay } = useUsageFormat()

  // fill 把文案中的占位符换成数值，数值以汉字开头或结尾时去掉它与相邻汉字、假名之间的空格
  const fill = (text: string, values: Record<string, string | number>) =>
    text
      .replace(/\{(\w+)\}/g, (_, name: string) => String(values[name]))
      .replace(/(?<=[\p{sc=Han}\p{sc=Hiragana}]) (?=\p{sc=Han})/gu, '')
  const clauses = (parts: string[]) => parts.filter(Boolean).join(t('quota.comma'))
  const usedToday = (requests: number) => fill(t('quota.usedToday'), { count: integer(requests) })

  // rough 是估算的次数：100 以上取整到十位，1000 以上取整到百位，floor 为向下取整
  function rough(count: number, floor = false): string {
    const step = count < 100 ? 1 : count < 1000 ? 10 : 100
    return integer((floor ? Math.floor(count / step) : Math.round(count / step)) * step)
  }

  // when 是一个时刻：今天只写时分，明天写明天与时分，更远的写日期与时分
  function when(at: number, now: number): string {
    const tomorrow = new Date(now)
    tomorrow.setDate(tomorrow.getDate() + 1)
    if (tomorrow.toDateString() !== new Date(at).toDateString())
      return recoveryTime(at, now, locale.value)
    return fill(t('quota.tomorrow'), { time: recoveryTime(at, at, locale.value) })
  }

  // soon 判断恢复时刻在一小时内，此时写还要多久
  const soon = (until: number, now: number) => until - now < 3_600_000
  const at = (until: number, now: number) =>
    soon(until, now) ? recoveryRelative(until, now, locale.value) : when(until, now)
  // recovery 是状态列的恢复时刻，back 是展开后栏头的恢复时刻
  const recovery = (until: number, now: number) =>
    soon(until, now)
      ? fill(t('quota.recoversIn'), { relative: at(until, now) })
      : fill(t('quota.recoversAt'), { time: at(until, now) })
  const back = (until: number, now: number) =>
    soon(until, now)
      ? fill(t('quota.columnIn'), { relative: at(until, now) })
      : fill(t('quota.columnAt'), { time: at(until, now) })

  // runout 是照最近一小时的速度会在 3 小时内、恢复之前用完时的那一刻，否则为空
  function runout(row: Row, now: number, reset: number): string {
    if (row.runwayMinutes === null || row.available === 0) return ''
    const at = now + row.runwayMinutes * 60_000
    return at < Math.min(reset, now + runoutWindow)
      ? fill(t('quota.runsOut'), { time: when(at, now) })
      : ''
  }

  // hint 是展开后一个账户的次数的依据：今日用量，上限来自旧记录或同档账户时写明
  function hint(detail: Detail): string {
    if (detail.forecast)
      return [usedToday(detail.requests), forecastHint(detail.forecast)].join('\n')
    const cap = byTokens(detail) ? detail.tokenCap : detail.reqCap
    return [
      clauses([usedToday(detail.requests), byTokens(detail) ? t('quota.tokenBased') : '']),
      cap?.since
        ? fill(t('quota.capRecordedHelp'), { date: monthDay(cap.since) })
        : cap?.estimated
          ? t('quota.capEstimatedHelp')
          : '',
    ]
      .filter(Boolean)
      .join('\n')
  }

  // shortNames 返回账户的简称：去掉半数以上账户共用的邮箱域名，其余写全名
  function shortNames(details: Detail[]): (detail: Detail) => string {
    const count = new Map<string, number>()
    for (const { label } of details) {
      const domain = label.split('@')[1]
      if (domain) count.set(domain, (count.get(domain) ?? 0) + 1)
    }
    const common = [...count].find(([, times]) => times * 2 > details.length)?.[0]
    return ({ label }) =>
      common && label.endsWith(`@${common}`) ? label.slice(0, -common.length - 1) : label
  }

  // nameTip 是展开后一行的全名、账户的档位与今日用量
  const nameTip = (detail: Detail) =>
    [
      detail.key.includes('@') && detail.tier !== 'Unknown'
        ? `${detail.label} · ${detail.tier}`
        : detail.label,
      detail.requests > 0 ? usedToday(detail.requests) : '',
    ]
      .filter(Boolean)
      .join('\n')

  // tokenCap 是取两位有效数字的 Token 上限
  const tokenCap = (tokens: number) => compact(Number(tokens.toPrecision(2)))
  const forecastHint = (forecast: QuotaForecast) =>
    fill(t('quota.forecastHint'), {
      count: integer(forecast.samples),
      value: integer(forecast.value),
    })

  // capParts 是各档位每天的上限，只写数字：付费各档相同时合写，全部相同时不写档位；次数与 Token 都有时写次数，档位未知的账户不列；known 为假的是上限未知的档位
  function capParts(
    row: Row,
  ): { who: string; cap: string; known: boolean; forecast?: QuotaForecast | undefined }[] {
    const known = [...new Set(row.details.map((detail) => detail.tier))].filter(
      (tier) => tier !== 'Unknown',
    )
    const tiers = known.map((tier) => {
      const own = row.details.filter((detail) => detail.tier === tier)
      const requests = own.find((detail) => detail.reqCap)?.reqCap?.value
      const tokens = own.find((detail) => detail.tokenCap)?.tokenCap?.value
      const forecast =
        requests || tokens ? undefined : own.find((detail) => detail.forecast)?.forecast
      return {
        tier,
        forecast,
        known: Boolean(requests || tokens || forecast),
        cap: requests
          ? integer(requests)
          : tokens
            ? fill(t('quota.inputTokens'), { count: tokenCap(tokens) })
            : forecast
              ? '≈' + fill(t('quota.reqCount'), { count: integer(forecast.value) })
              : t('quota.unknown'),
      }
    })
    if (tiers.some((tier) => tier.forecast))
      return tiers.map((tier) => ({ ...tier, who: tiers.length > 1 ? tier.tier : '' }))
    const same = (list: typeof tiers) => new Set(list.map(({ cap }) => cap)).size === 1
    if (same(tiers) || tiers.length === 0)
      return [{ who: '', cap: tiers[0]?.cap ?? t('quota.unknown'), known: true }]
    const paid = tiers.filter(({ tier }) => tier !== 'Free')
    return [
      ...(same(paid)
        ? [{ ...paid[0]!, who: t('quota.paid') }]
        : paid.map((tier) => ({ ...tier, who: tier.tier }))),
      ...tiers.flatMap((tier) => (tier.tier === 'Free' ? [{ ...tier, who: t('quota.free') }] : [])),
    ]
  }

  // capText 是一个账户每天的上限，Token 是估算值，取两位有效数字
  function capText(requests?: number, tokens?: number): string {
    const byRequests = requests ? fill(t('quota.reqCount'), { count: integer(requests) }) : ''
    const byInput = tokens ? fill(t('quota.capTokens'), { count: tokenCap(tokens) }) : ''
    return byRequests && byInput
      ? fill(t('quota.capBoth'), { requests: byRequests, tokens: byInput })
      : byRequests || byInput
  }

  // capLines 是单个账户每天的上限：上限与记录日期相同的档位合写，付费各档相同时写付费账户；取自旧记录时带日期
  function capLines(row: Row): string[] {
    const tiers = [...new Set(row.details.map((detail) => detail.tier))].map((tier) => {
      const own = row.details.filter((detail) => detail.tier === tier)
      const requests = own.find((detail) => detail.reqCap)?.reqCap
      const tokens = own.find((detail) => detail.tokenCap)?.tokenCap
      const since = Math.max(requests?.since ?? 0, tokens?.since ?? 0)
      return {
        free: tier === 'Free',
        who: fill(t('quota.tierAccount'), { tier }),
        cap: capText(requests?.value, tokens?.value),
        forecast: requests || tokens ? undefined : own.find((detail) => detail.forecast)?.forecast,
        date: since ? monthDay(since) : '',
      }
    })
    if (tiers.every(({ cap, forecast }) => !cap && !forecast))
      return [t(row.exhausted > 0 ? 'quota.capNotGiven' : 'quota.capNone')]
    const merge = (list: typeof tiers, who: string) => {
      if (list.some((item) => item.forecast)) return list
      const same = new Set(list.map(({ cap, date }) => `${cap}\n${date}`)).size === 1
      return same ? [{ ...list[0]!, who }] : list
    }
    const all = merge(tiers, t('quota.anyAccount'))
    const paid = tiers.filter(({ free }) => !free)
    const free = tiers.filter((tier) => tier.free)
    const groups =
      all.length === 1
        ? all
        : [...merge(paid, t('quota.paidAccount')), ...merge(free, t('quota.freeAccount'))]
    return groups.map(({ who, cap, date, forecast }) => {
      if (forecast) return [who, forecastHint(forecast)].join(' · ')
      if (cap === '') return fill(t('quota.capUnknown'), { who })
      const dated = date ? fill(t('quota.capDated'), { cap, date }) : cap
      return fill(t('quota.capPerDay'), { who, cap: dated })
    })
  }

  // caps 是上限与最近一次调整写成的一句话
  function caps(row: Row): string {
    const pct = `${Math.abs(row.capChange)}%`
    const change =
      row.capChange < 0 ? t('quota.capDrop') : row.capChange > 0 ? t('quota.capUp') : ''
    return clauses([...capLines(row), fill(change, { pct })])
  }

  return {
    integer,
    fill,
    clauses,
    rough,
    when,
    at,
    recovery,
    back,
    runout,
    hint,
    shortNames,
    nameTip,
    capParts,
    caps,
  }
}
