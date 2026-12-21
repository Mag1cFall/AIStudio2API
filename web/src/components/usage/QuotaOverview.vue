<script setup lang="ts">
import { computed, inject, ref, shallowRef, watch } from 'vue'
import { api } from '@/api'
import { useConsole } from '@/console'
import { splitReason } from '@/cooldowns'
import { useI18n, type TranslationKey } from '@/i18n'
import {
  poolAccounts,
  poolModels,
  quotaModel,
  recoveryRelative,
  recoveryTime,
  usableAccount,
  type QuotaEntry,
  type QuotaStatus,
} from '@/quota'
import type {
  Account,
  Cooldown,
  Model,
  QuotaAccountUsage,
  QuotaModelSummary,
  QuotaReport,
  UsagePair,
} from '@/types'
import DisclosureChevron from '../DisclosureChevron.vue'
import HelpHint from '../HelpHint.vue'
import UiIcon from '../UiIcon.vue'
import { usageClock, useUsageFormat } from './format'
import { quotaDayStart } from './model'

const props = defineProps<{
  accounts: Account[]
  cooldowns: Cooldown[]
  models: Model[]
  // refreshKey 变化时重新读取今日用量与配额趋势
  refreshKey: number
  // quotaDay 表示下方图表的时间范围已是配额日
  quotaDay: boolean
}>()
const emit = defineEmits<{ quotaDay: [] }>()
const { t, locale, logText, errorText } = useI18n()
const { compact, integer, dateTime } = useUsageFormat()
const clock = inject(usageClock, ref(Date.now()))

// now 是取整到 5 秒的时钟，冷却到期后从统计中移出
const now = computed(() => Math.floor(clock.value / 5000) * 5000)
const dayStart = computed(() => quotaDayStart(new Date(now.value)).getTime())
const pairs = shallowRef<UsagePair[]>([])
const quotas = shallowRef<QuotaReport | null>(null)
const pairsError = ref('')
const quotasError = ref('')
// errorOpen 记录展开了原因详情的提示
const errorOpen = ref(new Set<'pairs' | 'quotas'>())
const view = ref<'model' | 'account'>('model')
const expanded = ref(new Set<string>())
const showRest = ref(false)
// loadSeq 是最近一次发出的读取序号，只采用这一次的结果
let loadSeq = 0

const segments: { status: QuotaStatus; color: string; label: () => string }[] = [
  { status: 'available', color: 'bg-green-500', label: () => t('quota.statusAvailable') },
  { status: 'cooling', color: 'bg-yellow-400', label: () => t('quota.statusCooling') },
  { status: 'exhausted', color: 'bg-red-500', label: () => t('quota.statusExhausted') },
  { status: 'unavailable', color: 'bg-line-strong', label: () => t('quota.statusUnavailable') },
]

const statusTone: Record<QuotaStatus, string> = {
  available: 'bg-green-500/15 text-green-300',
  cooling: 'bg-yellow-500/15 text-yellow-300',
  exhausted: 'bg-red-500/15 text-red-300',
  unavailable: 'bg-gray-500/15 text-gray-300',
}

// loadPairs 并行读取配额日至今的尝试统计与太平洋配额日趋势及单账号用量
async function loadPairs(): Promise<void> {
  const seq = ++loadSeq
  const query = new URLSearchParams({
    from: new Date(dayStart.value).toISOString(),
    to: new Date().toISOString(),
    attempts: '1',
  })
  const [pairResult, quotaResult] = await Promise.allSettled([
    api.usagePairs(query),
    api.usageQuotas(),
  ])
  if (seq !== loadSeq) return
  if (pairResult.status === 'fulfilled') {
    pairs.value = pairResult.value
    pairsError.value = ''
  } else {
    pairsError.value = errorText(pairResult.reason)
  }
  if (quotaResult.status === 'fulfilled') {
    quotas.value = quotaResult.value
    quotasError.value = ''
  } else {
    quotasError.value = errorText(quotaResult.reason)
  }
}

watch(
  dayStart,
  () => {
    pairs.value = []
    quotas.value = null
  },
  { flush: 'sync' },
)
watch([() => props.refreshKey, dayStart], () => void loadPairs(), { immediate: true })

const { config } = useConsole()
const pool = computed(() => poolModels(props.accounts, props.cooldowns, now.value, config.value))

// Usage 是今日成功请求的次数与输入 Token
interface Usage {
  requests: number
  inputTokens: number
}

// usageBy 按 key 汇总尝试统计中的成功次数与输入 Token，汇总与明细同一口径
function usageBy(key: (pair: UsagePair) => string): Map<string, Usage> {
  const map = new Map<string, Usage>()
  for (const pair of pairs.value) {
    const name = key(pair)
    const cur = map.get(name) ?? { requests: 0, inputTokens: 0 }
    cur.requests += pair.succeeded
    cur.inputTokens += pair.input_tokens
    map.set(name, cur)
  }
  return map
}

const modelOf = (pair: UsagePair) => quotaModel(pair.model, pool.value, config.value)
const todayByModel = computed(() => usageBy(modelOf))
const todayByAccount = computed(() => usageBy((pair) => pair.account))
const todayByPair = computed(() => usageBy((pair) => `${pair.account}\n${modelOf(pair)}`))
const names = computed(() => new Map(props.models.map((model) => [model.id, model.name])))
const catalogOrder = computed(() => new Map(props.models.map((model, index) => [model.id, index])))

const quotaByModel = computed(() => {
  const map = new Map<string, QuotaModelSummary>()
  for (const item of quotas.value?.models ?? []) map.set(item.id, item)
  return map
})

const quotaByPair = computed(() => {
  const map = new Map<string, QuotaAccountUsage>()
  for (const item of quotas.value?.accounts ?? []) {
    const key = `${item.account}\n${quotaModel(item.model, pool.value, config.value)}`
    const cur = map.get(key)
    if (cur === undefined) {
      map.set(key, { ...item })
    } else {
      cur.requests += item.requests
      cur.input_tokens += item.input_tokens
      cur.cached_tokens += item.cached_tokens
      cur.output_tokens += item.output_tokens
      cur.tpd_hits += item.tpd_hits
      cur.rpd_hits += item.rpd_hits
      cur.rpd_limit = Math.max(cur.rpd_limit, item.rpd_limit)
      cur.observed_tpd_in = Math.max(cur.observed_tpd_in ?? 0, item.observed_tpd_in ?? 0)
    }
  }
  return map
})

function tokenCapOf(summary: QuotaModelSummary | undefined): number {
  if (!summary) return 0
  return summary.baseline_tpd_in || summary.latest_tpd_in || 0
}

function avgInPerReqOf(summary: QuotaModelSummary | undefined): number {
  if (!summary) return 0
  if (summary.today.ok > 0 && summary.today.in_tokens > 0)
    return summary.today.in_tokens / summary.today.ok
  if (summary.avg_day_ok > 0 && summary.avg_day_in_tokens > 0)
    return summary.avg_day_in_tokens / summary.avg_day_ok
  if (summary.baseline_tpd_in > 0 && summary.baseline_ok_med > 0)
    return summary.baseline_tpd_in / summary.baseline_ok_med
  return 0
}

// accountCaps 是单个账户的每日上限：优先取该账户自己观测到的值，没有时取模型的基线
function accountCaps(
  summary: QuotaModelSummary | undefined,
  usage: QuotaAccountUsage | undefined,
): { reqCap: number; tokenCap: number } {
  return {
    reqCap: usage?.rpd_limit || summary?.observed_rpd_limit || 0,
    tokenCap: usage?.observed_tpd_in || tokenCapOf(summary),
  }
}

function estimateAccountRemaining(
  summary: QuotaModelSummary | undefined,
  usage: QuotaAccountUsage | undefined,
  exhausted: boolean,
): number | null {
  if (exhausted) return 0
  const { reqCap, tokenCap: tokCap } = accountCaps(summary, usage)
  const avgIn = avgInPerReqOf(summary)
  const usedIn = usage?.input_tokens ?? 0
  const usedReq = usage?.requests ?? 0
  const remTok = tokCap > 0 && avgIn > 0 ? Math.floor(Math.max(0, tokCap - usedIn) / avgIn) : null
  const remReq = reqCap > 0 ? Math.max(0, reqCap - usedReq) : null
  if (remTok !== null && remReq !== null) return Math.min(remTok, remReq)
  return remTok ?? remReq
}

function formatRunway(remaining: number, hourlyRate: number): string {
  if (remaining <= 0 || hourlyRate <= 0) return ''
  const minutes = Math.round((remaining / hourlyRate) * 60)
  if (minutes < 60) {
    return t('quota.runwayApprox').replace(
      '{duration}',
      `${Math.max(1, minutes)}${t('pg.minuteUnit')}`.trim(),
    )
  }
  const h = Math.floor(minutes / 60)
  const m = minutes % 60
  const duration = (
    m > 0 ? `${h}${t('pg.hourUnit')}${m}${t('pg.minuteUnit')}` : `${h}${t('pg.hourUnit')}`
  ).trim()
  return t('quota.runwayApprox').replace('{duration}', duration)
}

// Detail 是展开后的一行：受限或当日有用量的账户（按模型看）或模型（按账户看）
interface Detail {
  key: string
  label: string
  status: QuotaStatus
  statusLabel: string
  // until 是冷却结束的毫秒时间戳，0 表示没有冷却
  until: number
  requests: number
  inputTokens: number
  estimatedRemaining: number | null
  reqCap: number
  tokenCap: number
}

// Row 是号池表格的一行：一个模型或一个账户的额度分布、今日用量与预估剩余
interface Row {
  id: string
  name: string
  code: string
  state: string
  total: number
  available: number
  cooling: number
  exhausted: number
  unavailable: number
  recovery: number
  details: Detail[]
  rest: string
  requests: number
  inputTokens: number
  tokenCap: number
  reqCap: number
  verdict: string
  deltaPct?: number
  estimatedRemaining: number | null
  runway: string
}

function byRecoveryOrUsage(left: Detail, right: Detail): number {
  const lUntil = left.until || Infinity
  const rUntil = right.until || Infinity
  if (lUntil !== rUntil) return lUntil - rUntil
  if (left.requests !== right.requests) return right.requests - left.requests
  return left.label.localeCompare(right.label)
}

// statusLabel 是明细状态标签：受限时带上游原因分类，不可用时写账户状态
function statusLabel(status: QuotaStatus, account: Account, cooldown?: Cooldown): string {
  if (status === 'available') return t('quota.statusAvailable')
  if (status === 'unavailable') return t(accountStateKey(account))
  const category = splitReason(cooldown?.reason).category
  const label = status === 'exhausted' ? t('quota.statusExhausted') : t('quota.statusCooling')
  return category ? `${label} · ${logText(category)}` : label
}

const modelRows = computed<Row[]>(() =>
  [...pool.value.values()].map((model) => {
    const usage = todayByModel.value.get(model.id)
    const summary = quotaByModel.value.get(model.id)
    const name = names.value.get(model.id) ?? model.id
    let remainingSum = 0
    let hasRemaining = false
    const details: Detail[] = []
    const hidden: QuotaEntry[] = []
    for (const entry of model.entries) {
      const key = `${entry.account.id}\n${model.id}`
      const used = todayByPair.value.get(key)
      const est =
        entry.status === 'unavailable'
          ? null
          : estimateAccountRemaining(
              summary,
              quotaByPair.value.get(key),
              entry.status === 'exhausted',
            )
      if (est !== null) {
        remainingSum += est
        hasRemaining = true
      }
      const requests = used?.requests ?? 0
      if (entry.status === 'cooling' || entry.status === 'exhausted' || requests > 0) {
        details.push({
          key: entry.account.id,
          label: entry.account.label,
          status: entry.status,
          statusLabel: statusLabel(entry.status, entry.account, entry.cooldown),
          until:
            entry.cooldown && entry.status !== 'unavailable' ? Date.parse(entry.cooldown.until) : 0,
          requests,
          inputTokens: used?.inputTokens ?? 0,
          estimatedRemaining: est,
          ...accountCaps(summary, quotaByPair.value.get(key)),
        })
      } else {
        hidden.push(entry)
      }
    }
    details.sort(byRecoveryOrUsage)
    const estimatedRemaining = hasRemaining ? remainingSum : null
    return {
      ...model,
      name,
      code: name === model.id ? '' : model.id,
      state: '',
      details,
      rest: details.length > 0 ? modelRest(hidden) : '',
      requests: usage?.requests ?? 0,
      inputTokens: usage?.inputTokens ?? 0,
      tokenCap: tokenCapOf(summary),
      reqCap: summary?.observed_rpd_limit ?? 0,
      verdict: summary?.verdict ?? '',
      ...(summary?.delta_pct !== undefined && { deltaPct: summary.delta_pct }),
      estimatedRemaining,
      runway:
        estimatedRemaining !== null && summary
          ? formatRunway(estimatedRemaining, summary.recent_hour_ok)
          : '',
    }
  }),
)

const active = (row: Row) => row.requests > 0 || row.cooling + row.exhausted > 0

const activeRows = computed(() =>
  modelRows.value
    .filter(active)
    .sort(
      (left, right) =>
        (right.cooling + right.exhausted) / right.total -
          (left.cooling + left.exhausted) / left.total ||
        right.requests - left.requests ||
        (catalogOrder.value.get(left.id) ?? Infinity) -
          (catalogOrder.value.get(right.id) ?? Infinity),
    ),
)

const restRows = computed(() =>
  modelRows.value
    .filter((row) => !active(row))
    .sort(
      (left, right) =>
        (catalogOrder.value.get(left.id) ?? Infinity) -
        (catalogOrder.value.get(right.id) ?? Infinity),
    ),
)

const accountRows = computed<Row[]>(() =>
  poolAccounts(props.accounts, props.cooldowns, now.value, config.value)
    .map((row) => {
      const { account } = row
      const usage = todayByAccount.value.get(account.id)
      const usable = usableAccount(account)
      const entryByModel = new Map<string, QuotaEntry>()
      for (const entry of row.entries) entryByModel.set(entry.cooldown!.model_id, entry)
      const modelKeys = new Set<string>(entryByModel.keys())
      for (const key of todayByPair.value.keys()) {
        const [id, model] = key.split('\n')
        if (id === account.id && model) modelKeys.add(model)
      }
      const details: Detail[] = [...modelKeys]
        .map((mid) => {
          const entry = entryByModel.get(mid)
          const key = `${account.id}\n${mid}`
          const used = todayByPair.value.get(key)
          const status: QuotaStatus = entry?.status ?? (usable ? 'available' : 'unavailable')
          return {
            key: mid,
            label: names.value.get(mid) ?? mid,
            status,
            statusLabel: statusLabel(status, account, entry?.cooldown),
            until: entry?.cooldown ? Date.parse(entry.cooldown.until) : 0,
            requests: used?.requests ?? 0,
            inputTokens: used?.inputTokens ?? 0,
            ...accountCaps(quotaByModel.value.get(mid), quotaByPair.value.get(key)),
            estimatedRemaining:
              status === 'unavailable'
                ? null
                : estimateAccountRemaining(
                    quotaByModel.value.get(mid),
                    quotaByPair.value.get(key),
                    status === 'exhausted',
                  ),
          }
        })
        .sort(byRecoveryOrUsage)
      const unshownAvailable = Math.max(
        0,
        row.available - details.filter((detail) => detail.status === 'available').length,
      )
      return {
        ...row,
        id: account.id,
        name: account.label,
        code: '',
        state: usable ? '' : t(accountStateKey(account)),
        details,
        rest:
          unshownAvailable > 0 && details.length > 0
            ? t('quota.othersModels').replace('{count}', String(unshownAvailable))
            : '',
        requests: usage?.requests ?? 0,
        inputTokens: usage?.inputTokens ?? 0,
        tokenCap: 0,
        reqCap: 0,
        verdict: '',
        estimatedRemaining: null,
        runway: '',
      }
    })
    .sort(
      (left, right) =>
        Number(left.state !== '') - Number(right.state !== '') ||
        right.cooling + right.exhausted - (left.cooling + left.exhausted) ||
        right.requests - left.requests ||
        left.name.localeCompare(right.name),
    ),
)

const visibleRows = computed(() =>
  view.value === 'account'
    ? accountRows.value
    : showRest.value
      ? [...activeRows.value, ...restRows.value]
      : activeRows.value,
)

const usable = computed(() => props.accounts.filter(usableAccount).length)
const columns = 6

const quotaDayText = computed(() => {
  const reset = dayStart.value + 86_400_000
  // 顺延 25 小时再取配额日起点，覆盖太平洋夏令时回拨形成的 25 小时日
  const next = quotaDayStart(new Date(reset + 3_600_000)).getTime()
  return t('quota.quotaDay')
    .replace('{start}', dateTime(new Date(dayStart.value)))
    .replace('{reset}', dateTime(new Date(next)))
    .replace('{relative}', recoveryRelative(next, now.value, locale.value))
})

function barTitle(row: Row): string {
  return t('quota.barHelp')
    .replace('{available}', String(row.available))
    .replace('{cooling}', String(row.cooling))
    .replace('{exhausted}', String(row.exhausted))
    .replace('{unavailable}', String(row.unavailable))
}

// modelRest 概括没有列出的账户：可用的数量与不可用账户的状态分布
function modelRest(hidden: QuotaEntry[]): string {
  const available = hidden.filter((entry) => entry.status === 'available').length
  const parts =
    available > 0 ? [t('quota.othersAvailable').replace('{count}', String(available))] : []
  const states = new Map<string, number>()
  for (const entry of hidden) {
    if (entry.status !== 'unavailable') continue
    const label = t(accountStateKey(entry.account))
    states.set(label, (states.get(label) ?? 0) + 1)
  }
  const unavailable = hidden.length - available
  if (unavailable > 0) {
    parts.push(
      t('quota.othersUnavailable')
        .replace('{count}', String(unavailable))
        .replace('{states}', [...states].map(([label, count]) => `${label} ${count}`).join('、')),
    )
  }
  return parts.join('；')
}

const expandable = (row: Row) => row.details.length > 0

function accountStateKey(account: Account): TranslationKey {
  if (!account.enabled) return 'state.disabled'
  if (account.state === 'restricted' && account.verification_required)
    return 'state.verification_required'
  return `state.${account.state}`
}

function reqCount(value: number): string {
  return t('quota.reqCount').replace('{count}', integer(value))
}

// capChange 是额度变化标签的文字与说明，没有明显变化时为空
function capChange(row: Row): { text: string; help: string } | null {
  if (row.deltaPct === undefined || (row.verdict !== 'drop' && row.verdict !== 'up')) return null
  const pct = `${Math.abs(row.deltaPct)}%`
  const sign = row.deltaPct > 0 ? '+' : '−'
  return {
    text: `${sign}${pct}`,
    help: t(row.verdict === 'drop' ? 'quota.capDrop' : 'quota.capUp').replace('{pct}', pct),
  }
}

// narrowDetail 是窄屏下展开行第二行的今日用量、预估剩余与单号上限，宽屏由各自的列显示
function narrowDetail(detail: Detail): string[] {
  const used =
    detail.requests > 0 || detail.inputTokens > 0
      ? `${reqCount(detail.requests)} · ${compact(detail.inputTokens)} tok`
      : '—'
  const left = detail.estimatedRemaining === null ? '—' : reqCount(detail.estimatedRemaining)
  const cap = [
    detail.reqCap > 0 ? reqCount(detail.reqCap) : '',
    detail.tokenCap > 0 ? `${compact(detail.tokenCap)} tok` : '',
  ]
    .filter(Boolean)
    .join(' · ')
  return [
    `${t('quota.todayUsed')} ${used}`,
    `${t('quota.estRemaining')} ${left}`,
    `${t('quota.dailyCap')} ${cap || '—'}`,
  ]
}

function toggleRow(id: string): void {
  const next = new Set(expanded.value)
  if (next.has(id)) next.delete(id)
  else next.add(id)
  expanded.value = next
}

function toggleError(kind: 'pairs' | 'quotas'): void {
  const next = new Set(errorOpen.value)
  if (next.has(kind)) next.delete(kind)
  else next.add(kind)
  errorOpen.value = next
}

const errors = computed(() =>
  [
    { kind: 'pairs' as const, text: t('quota.pairsFailed'), detail: pairsError.value },
    { kind: 'quotas' as const, text: t('quota.quotasFailed'), detail: quotasError.value },
  ].filter((item) => item.detail !== ''),
)

const numClass = 'px-2 py-2 text-right tabular-nums'
const headClass = 'px-2 py-2 text-right font-normal'
</script>

<template>
  <section class="min-w-0 rounded-lg border border-line bg-panel" :aria-label="t('quota.title')">
    <header class="flex flex-wrap items-center gap-x-3 gap-y-1 border-b border-line px-4 py-3">
      <h3 class="group/row flex items-center gap-1.5 text-sm font-semibold text-gray-200">
        {{ t('quota.title') }}
        <HelpHint :label="t('quota.title')">{{ t('quota.help') }}</HelpHint>
      </h3>
      <span class="text-xs text-gray-500 tabular-nums">{{
        t('quota.usableAccounts')
          .replace('{usable}', String(usable))
          .replace('{total}', String(accounts.length))
      }}</span>
      <div
        class="ml-auto inline-flex rounded-md border border-line bg-canvas p-0.5"
        role="radiogroup"
        :aria-label="t('quota.view')"
      >
        <button
          v-for="item in ['model', 'account'] as const"
          :key="item"
          type="button"
          role="radio"
          :aria-checked="view === item"
          class="rounded px-2.5 py-0.5 text-xs transition-colors"
          :class="view === item ? 'bg-raised text-white' : 'text-gray-400 hover:text-gray-200'"
          @click="view = item"
        >
          {{ t(item === 'model' ? 'quota.byModel' : 'quota.byAccount') }}
        </button>
      </div>
      <div class="flex basis-full flex-wrap items-center gap-x-3 gap-y-1 text-xs">
        <span class="text-gray-500 tabular-nums">{{ quotaDayText }}</span>
        <button
          v-if="!quotaDay"
          type="button"
          class="text-blue-400 hover:text-blue-300"
          @click="emit('quotaDay')"
        >
          {{ t('quota.showQuotaDay') }}
        </button>
        <ul
          class="ml-auto flex flex-wrap items-center gap-x-3 text-gray-500"
          :aria-label="t('quota.legend')"
        >
          <li v-for="segment in segments" :key="segment.status" class="flex items-center gap-1.5">
            <span class="size-2 rounded-full" :class="segment.color" aria-hidden="true"></span>
            {{ segment.label() }}
          </li>
        </ul>
      </div>
    </header>
    <div
      v-for="item in errors"
      :key="item.kind"
      role="alert"
      class="border-b border-line px-4 py-2 text-xs text-red-300"
    >
      <div class="flex items-center gap-2">
        <UiIcon name="warning" :size="13" />
        <span class="min-w-0 flex-1 truncate">{{ item.text }}</span>
        <button
          type="button"
          class="text-red-300/80 hover:text-red-200"
          :aria-expanded="errorOpen.has(item.kind)"
          @click="toggleError(item.kind)"
        >
          {{ t('logs.details') }}
        </button>
        <button
          type="button"
          class="rounded border border-red-500/40 px-2 py-0.5 hover:bg-red-500/10"
          @click="loadPairs"
        >
          {{ t('usage.retry') }}
        </button>
      </div>
      <p
        v-if="errorOpen.has(item.kind)"
        class="mt-1.5 max-h-20 overflow-y-auto pl-5 break-all whitespace-pre-wrap text-red-300/80"
      >
        {{ item.detail }}
      </p>
    </div>
    <p v-if="accounts.length === 0" class="px-4 py-6 text-center text-xs text-gray-500">
      {{ t('quota.noAccounts') }}
    </p>
    <template v-else>
      <div class="max-h-[min(26rem,48vh)] overflow-auto [scrollbar-gutter:stable]">
        <table class="w-full text-left text-xs whitespace-nowrap sm:min-w-[46rem] sm:table-fixed">
          <thead class="sticky top-0 z-10 bg-panel align-bottom text-gray-500">
            <tr class="group/row">
              <th scope="col" class="px-4 py-2 font-normal">
                {{ t(view === 'model' ? 'quota.model' : 'quota.account') }}
              </th>
              <th
                scope="col"
                class="px-2 py-2 font-normal"
                :class="view === 'model' ? 'sm:w-44' : 'sm:w-36'"
              >
                {{ t(view === 'model' ? 'quota.available' : 'quota.availableModels') }}
              </th>
              <th scope="col" :class="headClass" class="max-sm:hidden sm:w-28">
                <span class="inline-flex items-center gap-1">
                  {{ t('quota.todayUsed') }}
                  <HelpHint :label="t('quota.todayUsed')">{{ t('quota.todayUsedHelp') }}</HelpHint>
                </span>
              </th>
              <th
                scope="col"
                :class="[headClass, view === 'model' ? 'sm:w-36' : 'sm:w-24']"
                class="max-sm:hidden"
              >
                <span class="inline-flex items-center gap-1">
                  {{ t('quota.estRemaining') }}
                  <HelpHint :label="t('quota.estRemaining')">{{
                    t('quota.estRemainingHelp')
                  }}</HelpHint>
                </span>
              </th>
              <th
                scope="col"
                :class="[headClass, view === 'model' ? 'sm:w-40' : 'sm:w-28']"
                class="max-sm:hidden"
              >
                <span class="inline-flex items-center gap-1">
                  {{ t('quota.dailyCap') }}
                  <HelpHint :label="t('quota.dailyCap')">{{ t('quota.dailyCapHelp') }}</HelpHint>
                </span>
              </th>
              <th scope="col" class="py-2 pr-4 pl-2 text-right font-normal sm:w-32">
                {{ t('quota.recovery') }}
              </th>
            </tr>
          </thead>
          <tbody>
            <tr v-if="visibleRows.length === 0" class="border-t border-line/60">
              <td :colspan="columns" class="px-4 py-5 text-center text-gray-500">
                {{ t('quota.idle') }}
              </td>
            </tr>
            <template v-for="row in visibleRows" :key="row.id">
              <tr
                class="border-t border-line/60 text-gray-300"
                :class="[
                  expandable(row) ? 'cursor-pointer hover:bg-raised/40' : '',
                  expanded.has(row.id) ? 'bg-raised/30' : '',
                ]"
                @click="expandable(row) && toggleRow(row.id)"
              >
                <th scope="row" class="max-w-0 min-w-24 px-4 py-2 font-normal max-sm:w-full">
                  <div class="flex items-center gap-1.5">
                    <button
                      v-if="expandable(row)"
                      type="button"
                      class="flex size-4 shrink-0 items-center justify-center rounded text-gray-500 hover:bg-raised hover:text-white"
                      :aria-expanded="expanded.has(row.id)"
                      :aria-label="`${expanded.has(row.id) ? t('usage.hideBreakdown') : t('usage.showBreakdown')}: ${row.name}`"
                      @click.stop="toggleRow(row.id)"
                    >
                      <DisclosureChevron :open="expanded.has(row.id)"
                        ><UiIcon name="chevronRight" :size="12"
                      /></DisclosureChevron>
                    </button>
                    <span v-else class="w-4 shrink-0"></span>
                    <div class="min-w-0 flex-1">
                      <span v-tooltip.overflow="row.name" class="block truncate text-gray-200">{{
                        row.name
                      }}</span>
                      <code
                        v-if="row.code"
                        v-tooltip.overflow="row.code"
                        class="block truncate text-gray-500"
                        >{{ row.code }}</code
                      >
                    </div>
                  </div>
                </th>
                <td class="px-2 py-2">
                  <div class="flex items-center gap-2.5">
                    <div
                      v-tooltip="barTitle(row)"
                      class="flex h-2 w-14 shrink-0 gap-px overflow-hidden rounded-full bg-raised max-sm:hidden"
                      role="img"
                      :aria-label="barTitle(row)"
                    >
                      <span
                        v-for="segment in segments"
                        v-show="row[segment.status] > 0"
                        :key="segment.status"
                        :class="segment.color"
                        :style="{ flexGrow: row[segment.status] }"
                      ></span>
                    </div>
                    <span v-if="row.state" class="rounded bg-gray-500/15 px-1.5 text-gray-300">{{
                      row.state
                    }}</span>
                    <span v-else class="tabular-nums"
                      ><span
                        class="font-semibold"
                        :class="row.available === 0 ? 'text-red-400' : 'text-gray-200'"
                        >{{ row.available }}</span
                      ><span class="text-gray-500"> / {{ row.total }}</span></span
                    >
                  </div>
                </td>
                <td :class="numClass" class="max-sm:hidden">
                  <template v-if="row.requests > 0 || row.inputTokens > 0">
                    <span class="block text-gray-200">{{ reqCount(row.requests) }}</span>
                    <span class="block text-gray-500">{{ compact(row.inputTokens) }} tok</span>
                  </template>
                  <span v-else class="text-gray-600">—</span>
                </td>
                <td :class="numClass" class="max-sm:hidden">
                  <template v-if="row.estimatedRemaining !== null">
                    <span
                      class="block"
                      :class="row.estimatedRemaining === 0 ? 'text-red-400' : 'text-gray-200'"
                      >{{ reqCount(row.estimatedRemaining) }}</span
                    >
                    <span v-if="row.runway" class="block text-gray-500">{{ row.runway }}</span>
                  </template>
                  <span v-else-if="view === 'model'" class="text-gray-600">—</span>
                </td>
                <td :class="numClass" class="max-sm:hidden">
                  <template v-if="row.reqCap > 0 || row.tokenCap > 0">
                    <span class="block text-gray-200">{{
                      row.reqCap > 0 ? reqCount(row.reqCap) : '—'
                    }}</span>
                    <span class="flex items-center justify-end gap-1.5 text-gray-500">
                      <span
                        v-if="capChange(row)"
                        v-tooltip="capChange(row)!.help"
                        class="rounded px-1 text-[11px] leading-4"
                        :class="
                          row.verdict === 'drop'
                            ? 'bg-red-500/15 text-red-300'
                            : 'bg-blue-500/15 text-blue-300'
                        "
                        >{{ capChange(row)!.text }}</span
                      >
                      {{ row.tokenCap > 0 ? `${compact(row.tokenCap)} tok` : '—' }}
                    </span>
                  </template>
                  <span v-else-if="view === 'model'" class="text-gray-600">—</span>
                </td>
                <td class="py-2 pr-4 pl-2 text-right tabular-nums">
                  <template v-if="row.recovery">
                    <span class="block text-gray-200">{{
                      recoveryTime(row.recovery, now, locale)
                    }}</span>
                    <span class="block text-gray-500 max-sm:hidden">{{
                      recoveryRelative(row.recovery, now, locale)
                    }}</span>
                  </template>
                  <span v-else class="text-gray-600">—</span>
                </td>
              </tr>
              <template v-if="expanded.has(row.id)">
                <template v-for="detail in row.details" :key="`${row.id}:${detail.key}`">
                  <tr class="bg-canvas/60 text-gray-400">
                    <th
                      scope="row"
                      class="max-w-0 min-w-24 py-1.5 pr-2 pl-10 font-normal max-sm:w-full"
                    >
                      <span
                        v-tooltip.overflow="detail.label"
                        class="block truncate text-gray-300"
                        >{{ detail.label }}</span
                      >
                    </th>
                    <td class="px-2 py-1.5">
                      <span
                        v-tooltip.overflow="detail.statusLabel"
                        class="inline-block max-w-40 truncate rounded px-1.5 align-middle max-sm:hidden"
                        :class="statusTone[detail.status]"
                        >{{ detail.statusLabel }}</span
                      >
                    </td>
                    <td class="px-2 py-1.5 text-right tabular-nums max-sm:hidden">
                      <template v-if="detail.requests > 0 || detail.inputTokens > 0">
                        <span class="block text-gray-300">{{ reqCount(detail.requests) }}</span>
                        <span class="block text-gray-500"
                          >{{ compact(detail.inputTokens) }} tok</span
                        >
                      </template>
                      <span v-else class="text-gray-600">—</span>
                    </td>
                    <td class="px-2 py-1.5 text-right tabular-nums max-sm:hidden">
                      <span
                        v-if="detail.estimatedRemaining !== null"
                        :class="detail.estimatedRemaining === 0 ? 'text-red-400' : 'text-gray-300'"
                        >{{ reqCount(detail.estimatedRemaining) }}</span
                      >
                      <span v-else class="text-gray-600">—</span>
                    </td>
                    <td class="px-2 py-1.5 text-right tabular-nums max-sm:hidden">
                      <template v-if="detail.reqCap > 0 || detail.tokenCap > 0">
                        <span class="block text-gray-300">{{
                          detail.reqCap > 0 ? reqCount(detail.reqCap) : '—'
                        }}</span>
                        <span class="block text-gray-500">{{
                          detail.tokenCap > 0 ? `${compact(detail.tokenCap)} tok` : '—'
                        }}</span>
                      </template>
                      <span v-else class="text-gray-600">—</span>
                    </td>
                    <td class="py-1.5 pr-4 pl-2 text-right tabular-nums">
                      <template v-if="detail.until">
                        <span class="block text-gray-300">{{
                          recoveryTime(detail.until, now, locale)
                        }}</span>
                        <span class="block text-gray-500 max-sm:hidden">{{
                          recoveryRelative(detail.until, now, locale)
                        }}</span>
                      </template>
                      <span v-else class="text-gray-600">—</span>
                    </td>
                  </tr>
                  <tr class="bg-canvas/60 sm:hidden">
                    <td :colspan="columns" class="pt-0 pr-4 pb-1.5 pl-10">
                      <span
                        class="flex flex-wrap items-center gap-x-3 gap-y-0.5 whitespace-normal text-gray-500 tabular-nums"
                      >
                        <span class="rounded px-1.5" :class="statusTone[detail.status]">{{
                          detail.statusLabel
                        }}</span>
                        <span v-for="part in narrowDetail(detail)" :key="part">{{ part }}</span>
                      </span>
                    </td>
                  </tr>
                </template>
                <tr v-if="row.rest" class="bg-canvas/60">
                  <td :colspan="columns" class="py-1.5 pr-4 pl-10 text-gray-500">
                    {{ row.rest }}
                  </td>
                </tr>
              </template>
            </template>
          </tbody>
        </table>
      </div>
      <button
        v-if="view === 'model' && restRows.length > 0"
        type="button"
        class="flex w-full items-center justify-center gap-1 border-t border-line px-4 py-2 text-xs text-gray-400 hover:bg-raised/40 hover:text-gray-200"
        :aria-expanded="showRest"
        @click="showRest = !showRest"
      >
        {{
          showRest
            ? t('quota.hideRest')
            : t('quota.showRest').replace('{count}', String(restRows.length))
        }}
        <UiIcon name="chevronDown" :size="12" :class="showRest ? 'rotate-180' : ''" />
      </button>
    </template>
  </section>
</template>
