<script setup lang="ts">
import { computed, inject, ref, shallowRef, watch } from 'vue'
import { api } from '@/api'
import { useConsole } from '@/console'
import { useI18n, type TranslationKey } from '@/i18n'
import {
  accountQuota,
  accountRemaining,
  modelQuota,
  planForecasts,
  poolAccounts,
  poolModels,
  quotaModel,
  recoveryRelative,
  tierLimits,
  usableAccount,
  type QuotaEntry,
  type QuotaUsage,
  type TierLimit,
} from '@/quota'
import type { Account, Cooldown, Model, QuotaModelSummary, QuotaReport, UsagePair } from '@/types'
import HelpHint from '../HelpHint.vue'
import UiCollapse from '../UiCollapse.vue'
import UiIcon from '../UiIcon.vue'
import { usageClock } from './format'
import { quotaDayStart } from './model'
import QuotaList from './QuotaList.vue'
import QuotaOthers from './QuotaOthers.vue'
import { segments, type Detail, type Row } from './quotaRows'
import { useQuotaText } from './quotaText'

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
const { t, locale, errorText } = useI18n()
const { fill, when } = useQuotaText()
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
// loadSeq 是最近一次发出的读取序号，只采用这一次的结果
let loadSeq = 0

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

// sameQuota 判断两份账户在额度上没有差别：就绪与忙碌都算可用，忙闲变化不影响额度
function sameQuota(left: Account, right: Account | undefined): boolean {
  return (
    left === right ||
    (left.id === right?.id &&
      left.label === right.label &&
      left.benefit_tier === right.benefit_tier &&
      (left.state === right.state || (usableAccount(left) && usableAccount(right))) &&
      left.enabled === right.enabled &&
      left.verification_required === right.verification_required &&
      left.callable_models.join() === right.callable_models.join())
  )
}

// quotaAccounts 是账户列表，额度没有差别时沿用原列表，状态推送不引起整个号池重算
const quotaAccounts = computed<Account[]>((previous) =>
  previous?.length === props.accounts.length &&
  props.accounts.every((account, index) => sameQuota(account, previous[index]))
    ? previous
    : props.accounts,
)

const { config } = useConsole()
const pool = computed(() =>
  poolModels(quotaAccounts.value, props.cooldowns, now.value, config.value),
)

// addUsage 把一条尝试统计的成功次数与输入 Token 计入 key，汇总与明细同一口径
function addUsage(map: Map<string, QuotaUsage>, key: string, pair: UsagePair): void {
  const used = map.get(key) ?? { requests: 0, inputTokens: 0 }
  used.requests += pair.succeeded
  used.inputTokens += pair.input_tokens
  map.set(key, used)
}

// today 是今日的用量：models 按模型汇总，accounts 以账户 ID 为键，值为该账户各模型的用量
const today = computed(() => {
  const models = new Map<string, QuotaUsage>()
  const accounts = new Map<string, Map<string, QuotaUsage>>()
  for (const pair of pairs.value) {
    const model = quotaModel(pair.model, pool.value, config.value)
    const own = accounts.get(pair.account) ?? new Map<string, QuotaUsage>()
    accounts.set(pair.account, own)
    addUsage(models, model, pair)
    addUsage(own, model, pair)
  }
  return { models, accounts }
})
const names = computed(() => new Map(props.models.map((model) => [model.id, model.name])))
const catalogOrder = computed(() => new Map(props.models.map((model, index) => [model.id, index])))

const quotaByModel = computed(() => {
  const map = new Map<string, QuotaModelSummary>()
  for (const item of quotas.value?.models ?? []) map.set(item.id, item)
  return map
})

// limitsByModel 按号池模型归并各档位的每日限额观测，各组按时间先后排列
const limitsByModel = computed(() => {
  const map = new Map<string, TierLimit[]>()
  for (const item of tierLimits(quotas.value?.limits ?? [], quotaAccounts.value)) {
    const model = quotaModel(item.model, pool.value, config.value)
    map.set(model, [...(map.get(model) ?? []), item])
  }
  for (const items of map.values()) items.sort((left, right) => left.time.localeCompare(right.time))
  return map
})

const noUsage: QuotaUsage = { requests: 0, inputTokens: 0 }

const usageOf = (account: string, model: string) =>
  today.value.accounts.get(account)?.get(model) ?? noUsage

const forecasts = computed(() => {
  if (!quotas.value || pairsError.value || quotasError.value) return undefined
  return planForecasts(pool.value, config.value, quotas.value, usageOf, now.value)
})

// searchDetail 是账户的 Google 搜索额度一行，今日没有声明过搜索且没有搜索冷却时为 undefined
function searchDetail(account: Account): Detail | undefined {
  const used = quotas.value?.searches.find((item) => item.account === account.id)
  const cooldown = props.cooldowns.find(
    (item) =>
      item.channel === 'search' &&
      item.account_id === account.id &&
      Date.parse(item.until) > now.value,
  )
  if (!used && !cooldown) return undefined
  const requests = used?.requests ?? 0
  const caps = {
    reqCap: used?.limit ? { value: used.limit, estimated: false, since: 0 } : null,
    tokenCap: null,
  }
  const status = !usableAccount(account) ? 'unavailable' : cooldown ? 'exhausted' : 'available'
  return {
    key: 'search',
    label: t('quota.googleSearch'),
    tier: account.benefit_tier,
    status,
    reason: reasonOf(account),
    until: cooldown ? Date.parse(cooldown.until) : 0,
    requests,
    inputTokens: 0,
    ...caps,
    remaining: accountRemaining(caps, { requests, inputTokens: 0 }, 0, 0, status === 'exhausted'),
  }
}

function byRecoveryOrUsage(left: Detail, right: Detail): number {
  const lUntil = left.until || Infinity
  const rUntil = right.until || Infinity
  if (lUntil !== rUntil) return lUntil - rUntil
  if (left.requests !== right.requests) return right.requests - left.requests
  return left.label.localeCompare(right.label)
}

// reasonKeys 是账户不可用的原因在展开后窄栏里的短写法，没有列出的与账户状态同名
const reasonKeys: Partial<Record<TranslationKey, TranslationKey>> = {
  'state.auth_required': 'quota.reasonLogin',
  'state.verification_required': 'quota.reasonVerify',
  'state.restricted': 'quota.reasonRestricted',
}

function reasonOf(account: Account): string {
  if (usableAccount(account)) return ''
  const state = accountStateKey(account)
  return t(reasonKeys[state] ?? state)
}

const modelRows = computed<Row[]>(() =>
  [...pool.value.values()].map((model) => {
    const { accounts, ...quota } = modelQuota(
      model.entries,
      (account) => usageOf(account, model.id),
      limitsByModel.value.get(model.id) ?? [],
      quotaByModel.value.get(model.id),
      now.value,
      forecasts.value?.get(model.id),
    )
    return {
      ...model,
      ...quota,
      name: names.value.get(model.id) ?? model.id,
      tier: '',
      state: '',
      requests: today.value.models.get(model.id)?.requests ?? 0,
      inputTokens: today.value.models.get(model.id)?.inputTokens ?? 0,
      details: model.entries.map(({ account, status, cooldown }, index) => ({
        key: account.id,
        label: account.label,
        tier: account.benefit_tier,
        status,
        reason: reasonOf(account),
        until: cooldown && status !== 'unavailable' ? Date.parse(cooldown.until) : 0,
        ...accounts[index]!,
      })),
    }
  }),
)

const catalogOf = (row: Row) => catalogOrder.value.get(row.id) ?? Infinity

// listed 判断一个模型是否逐行列出：今天有请求、有账户受限，或知道剩余次数
const listed = (row: Row) =>
  row.requests > 0 || row.cooling + row.exhausted > 0 || row.remaining !== null
const activeRows = computed(() => modelRows.value.filter(listed))
const restRows = computed(() =>
  modelRows.value
    .filter((row) => !listed(row))
    .sort((left, right) => catalogOf(left) - catalogOf(right)),
)

// entriesByAccount 是每个账户能调用的模型及其额度状态，键依次为账户 ID 与模型 ID
const entriesByAccount = computed(() => {
  const map = new Map<string, Map<string, QuotaEntry>>()
  for (const model of pool.value.values())
    for (const entry of model.entries) {
      const own = map.get(entry.account.id) ?? new Map<string, QuotaEntry>()
      map.set(entry.account.id, own.set(model.id, entry))
    }
  return map
})

// limited 是一个账户上受限的模型数
const limited = (row: Row) => row.cooling + row.exhausted

const accountRows = computed<Row[]>(() =>
  poolAccounts(quotaAccounts.value, props.cooldowns, now.value, config.value)
    .map(({ account, entries: _, ...counts }) => {
      const own = today.value.accounts.get(account.id)
      const used = [...(own?.values() ?? [])]
      return {
        ...counts,
        id: account.id,
        name: account.label,
        tier: account.benefit_tier === 'Unknown' ? '' : account.benefit_tier,
        state: usableAccount(account) ? '' : t(accountStateKey(account)),
        requests: used.reduce((sum, item) => sum + item.requests, 0),
        inputTokens: used.reduce((sum, item) => sum + item.inputTokens, 0),
        capChange: 0,
        remaining: null,
        partial: false,
        runwayMinutes: null,
        details: [...(entriesByAccount.value.get(account.id) ?? [])]
          .map(([id, { status, cooldown }]) => ({
            key: id,
            label: names.value.get(id) ?? id,
            tier: account.benefit_tier,
            status,
            reason: reasonOf(account),
            until: cooldown && status !== 'unavailable' ? Date.parse(cooldown.until) : 0,
            ...accountQuota(
              account,
              status,
              usageOf(account.id, id),
              limitsByModel.value.get(id) ?? [],
              quotaByModel.value.get(id),
              now.value,
              forecasts.value?.get(id),
            ),
          }))
          .sort(byRecoveryOrUsage),
        search: searchDetail(account),
      }
    })
    .sort(
      (left, right) =>
        Number(left.state !== '') - Number(right.state !== '') ||
        limited(right) - limited(left) ||
        left.name.localeCompare(right.name),
    ),
)

const usable = computed(() => quotaAccounts.value.filter(usableAccount).length)
// resetAt 是每日限额恢复的毫秒时间戳，顺延 25 小时再取配额日起点，覆盖太平洋夏令时回拨形成的 25 小时日
const resetAt = computed(() => quotaDayStart(new Date(dayStart.value + 90_000_000)).getTime())
const resetText = computed(() =>
  fill(t('quota.resets'), {
    time: when(resetAt.value, now.value),
    relative: recoveryRelative(resetAt.value, now.value, locale.value),
  }),
)

function accountStateKey(account: Account): TranslationKey {
  if (!account.enabled) return 'state.disabled'
  if (account.state === 'restricted' && account.verification_required)
    return 'state.verification_required'
  return `state.${account.state}`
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
</script>

<template>
  <section
    class="@container min-w-0 rounded-lg border border-line bg-panel"
    :aria-label="t('quota.title')"
  >
    <header class="flex flex-wrap items-center gap-x-3 gap-y-1 border-b border-line px-4 py-3">
      <h3
        class="group/row flex items-center gap-1.5 text-sm font-semibold whitespace-nowrap text-gray-200"
      >
        {{ t('quota.title') }}
        <HelpHint :label="t('quota.title')">{{ t('quota.help') }}</HelpHint>
      </h3>
      <span class="text-xs text-gray-500 tabular-nums @max-xl:order-1 @max-xl:basis-full">{{
        fill(t('quota.usableAccounts'), { usable, total: accounts.length })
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
          class="rounded px-2.5 py-0.5 text-xs whitespace-nowrap transition-colors"
          :class="view === item ? 'bg-raised text-white' : 'text-gray-400 hover:text-gray-200'"
          @click="view = item"
        >
          {{ t(item === 'model' ? 'quota.byModel' : 'quota.byAccount') }}
        </button>
      </div>
      <div class="flex basis-full flex-wrap items-center gap-x-3 gap-y-1 text-xs @max-xl:order-1">
        <span class="text-gray-500 tabular-nums">{{ resetText }}</span>
        <button
          v-if="!quotaDay"
          type="button"
          class="text-left text-blue-400 hover:text-blue-300"
          @click="emit('quotaDay')"
        >
          {{ t('quota.showQuotaDay') }}
        </button>
        <ul
          class="ml-auto flex flex-wrap items-center gap-x-3 text-gray-500 @max-xl:ml-0"
          :aria-label="t('quota.legend')"
        >
          <li v-for="segment in segments" :key="segment.status" class="flex items-center gap-1.5">
            <span class="size-2 rounded-full" :class="segment.color" aria-hidden="true"></span>
            {{ t(segment.label) }}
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
      <UiCollapse :open="errorOpen.has(item.kind)">
        <p
          class="mt-1.5 max-h-20 overflow-y-auto pl-5 break-all whitespace-pre-wrap text-red-300/80"
        >
          {{ item.detail }}
        </p>
      </UiCollapse>
    </div>
    <p v-if="accounts.length === 0" class="px-4 py-6 text-center text-xs text-gray-500">
      {{ t('quota.noAccounts') }}
    </p>
    <QuotaList
      v-else-if="view === 'account'"
      view="account"
      :rows="accountRows"
      :now="now"
      :reset="resetAt"
    />
    <template v-else>
      <QuotaList view="model" :rows="activeRows" :now="now" :reset="resetAt" />
      <QuotaOthers v-if="restRows.length > 0" :rows="restRows" />
    </template>
  </section>
</template>
