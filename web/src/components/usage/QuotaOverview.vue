<script setup lang="ts">
import { computed, inject, ref, shallowRef, watch } from 'vue'
import { api } from '@/api'
import { useConsole } from '@/console'
import { splitReason } from '@/cooldowns'
import { useI18n, type TranslationKey } from '@/i18n'
import {
  pairTotals,
  poolAccounts,
  poolModels,
  quotaModel,
  recoveryRelative,
  recoveryTime,
  usableAccount,
  type QuotaEntry,
  type QuotaStatus,
} from '@/quota'
import type { Account, Cooldown, Model, UsagePair } from '@/types'
import DisclosureChevron from '../DisclosureChevron.vue'
import HelpHint from '../HelpHint.vue'
import UiCollapse from '../UiCollapse.vue'
import UiIcon from '../UiIcon.vue'
import { usageClock, useUsageFormat } from './format'
import { quotaDayStart } from './model'

const props = defineProps<{
  accounts: Account[]
  cooldowns: Cooldown[]
  models: Model[]
  // refreshKey 变化时重新读取今日用量
  refreshKey: number
  // quotaDay 表示下方图表的时间范围已是配额日
  quotaDay: boolean
}>()
const emit = defineEmits<{ quotaDay: [] }>()
const { t, locale, logText, errorText } = useI18n()
const { integer, dateTime } = useUsageFormat()
const clock = inject(usageClock, ref(Date.now()))

// now 是取整到 5 秒的时钟，冷却到期后从统计中移出
const now = computed(() => Math.floor(clock.value / 5000) * 5000)
const dayStart = computed(() => quotaDayStart(new Date(now.value)).getTime())
const pairs = shallowRef<UsagePair[]>([])
const pairsError = ref('')
// view 是按模型还是按账户列出号池
const view = ref<'model' | 'account'>('model')
const expanded = ref(new Set<string>())
const shown = ref(new Set<string>())
const showRest = ref(false)

// segments 是可用条中各状态的颜色与图例文字
const segments: { status: QuotaStatus; color: string; label: () => string }[] = [
  { status: 'available', color: 'bg-green-500', label: () => t('quota.statusAvailable') },
  { status: 'cooling', color: 'bg-yellow-400', label: () => t('quota.statusCooling') },
  { status: 'exhausted', color: 'bg-red-500', label: () => t('quota.statusExhausted') },
  { status: 'unavailable', color: 'bg-line-strong', label: () => t('quota.statusUnavailable') },
]

// loadPairs 读取配额日至今各账户各模型的请求数与 Token
async function loadPairs(): Promise<void> {
  const query = new URLSearchParams({
    from: quotaDayStart(new Date()).toISOString(),
    to: new Date().toISOString(),
  })
  try {
    pairs.value = await api.usagePairs(query)
    pairsError.value = ''
  } catch (reason) {
    pairsError.value = errorText(reason)
  }
}

watch([() => props.refreshKey, dayStart], () => void loadPairs(), { immediate: true })

const { config } = useConsole()
const pool = computed(() =>
  poolModels(props.accounts, props.cooldowns, props.models, now.value, config.value),
)

const todayByModel = computed(() =>
  pairTotals(pairs.value, (pair) => quotaModel(pair.model, pool.value, config.value)),
)
const todayByAccount = computed(() => pairTotals(pairs.value, (pair) => pair.account))
const todayByPair = computed(() =>
  pairTotals(
    pairs.value,
    (pair) => `${pair.account}\n${quotaModel(pair.model, pool.value, config.value)}`,
  ),
)
const names = computed(() => new Map(props.models.map((model) => [model.id, model.name])))
const catalogOrder = computed(() => new Map(props.models.map((model, index) => [model.id, index])))

// Detail 是展开明细中的一行：受限的账户（按模型看）或模型（按账户看）
interface Detail {
  key: string
  label: string
  entry: QuotaEntry
  // requests 是这个账户在这个模型上的今日请求数
  requests: number
}

// Row 是号池表格的一行：一个模型或一个账户的额度分布与今日用量
interface Row {
  id: string
  name: string
  // code 是名称下的灰字，模型名与 ID 不同时为模型 ID
  code: string
  // state 是账户本身不可用时的状态文字，其余为空
  state: string
  total: number
  available: number
  cooling: number
  exhausted: number
  unavailable: number
  recovery: number
  details: Detail[]
  // rest 是展开明细的末行
  rest: string
  // requests 是今日请求数，决定默认显示与排序
  requests: number
}

// byRecovery 按恢复时间先后排列明细，同时恢复的按名称
function byRecovery(left: Detail, right: Detail): number {
  return (
    Date.parse(left.entry.cooldown!.until) - Date.parse(right.entry.cooldown!.until) ||
    left.label.localeCompare(right.label)
  )
}

const modelRows = computed<Row[]>(() =>
  [...pool.value.values()].map((model) => {
    const usage = todayByModel.value.get(model.id)
    const name = names.value.get(model.id) ?? model.id
    const details = model.entries
      .filter((entry) => entry.status === 'cooling' || entry.status === 'exhausted')
      .map((entry) => ({
        key: entry.account.id,
        label: entry.account.label,
        entry,
        requests: todayByPair.value.get(`${entry.account.id}\n${model.id}`)?.requests ?? 0,
      }))
      .sort(byRecovery)
    return {
      ...model,
      name,
      code: name === model.id ? '' : model.id,
      state: '',
      details,
      rest: modelRest(model.available, model.unavailable, model.entries),
      requests: usage?.requests ?? 0,
    }
  }),
)

// active 判断模型今天有请求，或有冷却、用尽的账户
const active = (row: Row) => row.requests > 0 || row.cooling + row.exhausted > 0

// activeRows 是默认显示的模型：受限比例高的在前，其次按今日请求数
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

// restRows 是今天没有请求且账户全部可用的模型，按模型目录顺序
const restRows = computed(() =>
  modelRows.value
    .filter((row) => !active(row))
    .sort(
      (left, right) =>
        (catalogOrder.value.get(left.id) ?? Infinity) -
        (catalogOrder.value.get(right.id) ?? Infinity),
    ),
)

// accountRows 是按账户看的全部账户：可接收请求的在前，受限模型多的在前，其次按今日请求数
const accountRows = computed<Row[]>(() =>
  poolAccounts(props.accounts, props.cooldowns, props.models, now.value, config.value)
    .map((row) => {
      const { account } = row
      const usage = todayByAccount.value.get(account.id)
      const usable = usableAccount(account)
      return {
        ...row,
        id: account.id,
        name: account.label,
        code: '',
        state: usable ? '' : t(accountStateKey(account)),
        details: row.entries.map((entry) => ({
          key: entry.cooldown!.model_id,
          label: names.value.get(entry.cooldown!.model_id) ?? entry.cooldown!.model_id,
          entry,
          requests:
            todayByPair.value.get(`${account.id}\n${entry.cooldown!.model_id}`)?.requests ?? 0,
        })),
        rest:
          row.available > 0 && row.entries.length > 0
            ? t('quota.othersModels').replace('{count}', String(row.available))
            : '',
        requests: usage?.requests ?? 0,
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

// summary 是标题旁的一行：配额日起点、每日限额的重置时刻与账户数
const summary = computed(() => {
  const reset = dayStart.value + 86_400_000
  const next = quotaDayStart(new Date(reset + 3_600_000)).getTime()
  return [
    t('quota.quotaDay')
      .replace('{start}', dateTime(new Date(dayStart.value)))
      .replace('{reset}', dateTime(new Date(next)))
      .replace('{relative}', recoveryRelative(next, now.value, locale.value)),
    t('quota.accounts')
      .replace('{total}', String(props.accounts.length))
      .replace('{usable}', String(usable.value)),
  ].join(' · ')
})

// barTitle 是可用条的悬停说明
function barTitle(row: Row): string {
  return t('quota.barHelp')
    .replace('{available}', String(row.available))
    .replace('{cooling}', String(row.cooling))
    .replace('{exhausted}', String(row.exhausted))
    .replace('{unavailable}', String(row.unavailable))
}

// modelRest 是按模型看时明细末尾的一行：其余可用的账户数与不可用账户按状态的计数
function modelRest(available: number, unavailable: number, entries: QuotaEntry[]): string {
  const parts =
    available > 0 ? [t('quota.othersAvailable').replace('{count}', String(available))] : []
  if (unavailable > 0) {
    const states = new Map<string, number>()
    for (const entry of entries) {
      if (entry.status !== 'unavailable') continue
      const label = t(accountStateKey(entry.account))
      states.set(label, (states.get(label) ?? 0) + 1)
    }
    parts.push(
      t('quota.othersUnavailable')
        .replace('{count}', String(unavailable))
        .replace('{states}', [...states].map(([label, count]) => `${label} ${count}`).join('、')),
    )
  }
  return parts.join('；')
}

// expandable 判断这一行有冷却或用尽的模型或账户，可以展开明细
const expandable = (row: Row) => row.cooling + row.exhausted > 0

// accountStateKey 返回不可用账户的状态文案键
function accountStateKey(account: Account): TranslationKey {
  if (!account.enabled) return 'state.disabled'
  if (account.state === 'restricted' && account.verification_required)
    return 'state.verification_required'
  return `state.${account.state}`
}

// entryLabel 返回明细中的额度状态文字，带冷却类型
function entryLabel(entry: QuotaEntry): string {
  const category = splitReason(entry.cooldown?.reason).category
  const status =
    entry.status === 'exhausted' ? t('quota.statusExhausted') : t('quota.statusCooling')
  return category ? `${status} · ${logText(category)}` : status
}

// entryTone 返回明细中额度状态徽标的色调，与用量记录的结果徽标一致
function entryTone(entry: QuotaEntry): string {
  return entry.status === 'exhausted'
    ? 'bg-red-500/15 text-red-300'
    : 'bg-yellow-500/15 text-yellow-300'
}

// toggleRow 展开或收起一行的明细
function toggleRow(id: string): void {
  const next = new Set(expanded.value)
  if (next.has(id)) next.delete(id)
  else {
    next.add(id)
    shown.value = new Set(shown.value).add(id)
  }
  expanded.value = next
}

// hideRow 在收起过渡结束后移除明细
function hideRow(id: string): void {
  if (expanded.value.has(id)) return
  const next = new Set(shown.value)
  next.delete(id)
  shown.value = next
}
</script>

<template>
  <section class="min-w-0 rounded-lg border border-line bg-panel" :aria-label="t('quota.title')">
    <header class="flex flex-wrap items-center gap-x-3 gap-y-1.5 border-b border-line px-4 py-3">
      <h3 class="flex items-center gap-1.5 text-sm font-semibold text-gray-200">
        {{ t('quota.title') }}
        <HelpHint :label="t('quota.title')">{{ t('quota.help') }}</HelpHint>
      </h3>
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
        <span class="min-w-0 text-gray-500 tabular-nums">{{ summary }}</span>
        <button
          v-if="!quotaDay"
          type="button"
          class="text-blue-400 hover:text-blue-300"
          @click="emit('quotaDay')"
        >
          {{ t('quota.showQuotaDay') }}
        </button>
        <ul
          class="ml-auto flex flex-wrap items-center gap-x-3 gap-y-1 text-gray-400"
          :aria-label="t('quota.legend')"
        >
          <li v-for="segment in segments" :key="segment.status" class="flex items-center gap-1.5">
            <span class="size-2 rounded-full" :class="segment.color" aria-hidden="true"></span>
            {{ segment.label() }}
          </li>
        </ul>
      </div>
    </header>
    <p
      v-if="pairsError"
      role="alert"
      class="flex items-center gap-2 border-b border-line px-4 py-2 text-xs text-red-300"
    >
      <UiIcon name="warning" :size="13" />
      <span class="min-w-0 flex-1 truncate">{{
        t('quota.pairsFailed').replace('{detail}', pairsError)
      }}</span>
      <button
        type="button"
        class="rounded border border-red-500/40 px-2 py-0.5 hover:bg-red-500/10"
        @click="loadPairs"
      >
        {{ t('usage.retry') }}
      </button>
    </p>
    <p v-if="accounts.length === 0" class="px-4 py-6 text-center text-xs text-gray-500">
      {{ t('quota.noAccounts') }}
    </p>
    <template v-else>
      <div class="max-h-[min(26rem,48vh)] overflow-auto [scrollbar-gutter:stable]">
        <table class="w-full text-left text-xs whitespace-nowrap sm:min-w-[31rem]">
          <thead class="sticky top-0 z-10 bg-panel align-bottom text-gray-500">
            <tr>
              <th scope="col" class="px-4 py-2 font-normal">
                {{ t(view === 'model' ? 'quota.model' : 'quota.account') }}
              </th>
              <th scope="col" class="px-2 py-2 font-normal break-keep whitespace-normal sm:w-32">
                {{ t(view === 'model' ? 'quota.available' : 'quota.availableModels') }}
              </th>
              <th
                scope="col"
                class="px-2 py-2 text-right font-normal break-keep whitespace-normal max-sm:hidden sm:w-14"
              >
                {{ t('quota.statusCooling') }}
              </th>
              <th
                scope="col"
                class="px-2 py-2 text-right font-normal break-keep whitespace-normal max-sm:hidden sm:w-14"
              >
                {{ t('quota.statusExhausted') }}
              </th>
              <th
                scope="col"
                class="py-2 pr-4 pl-2 font-normal break-keep whitespace-normal sm:w-36"
              >
                {{ t('quota.recovery') }}
              </th>
            </tr>
          </thead>
          <tbody>
            <tr v-if="visibleRows.length === 0" class="border-t border-line/60">
              <td colspan="5" class="px-4 py-5 text-center text-gray-500">{{ t('quota.idle') }}</td>
            </tr>
            <template v-for="row in visibleRows" :key="row.id">
              <tr
                class="border-t border-line/60 text-gray-300"
                :class="expandable(row) ? 'cursor-pointer hover:bg-raised/40' : ''"
                @click="expandable(row) && toggleRow(row.id)"
              >
                <th scope="row" class="w-full max-w-0 min-w-24 px-4 py-2 font-normal">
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
                <td
                  class="px-2 py-2 text-right tabular-nums max-sm:hidden"
                  :class="row.cooling ? 'text-yellow-300' : 'text-gray-600'"
                >
                  {{ row.cooling || '—' }}
                </td>
                <td
                  class="px-2 py-2 text-right tabular-nums max-sm:hidden"
                  :class="row.exhausted ? 'text-red-400' : 'text-gray-600'"
                >
                  {{ row.exhausted || '—' }}
                </td>
                <td class="py-2 pr-4 pl-2 tabular-nums">
                  <template v-if="row.recovery">
                    <span class="text-gray-200">{{ recoveryTime(row.recovery, now, locale) }}</span>
                    <span class="ml-1.5 text-gray-500 max-sm:hidden">{{
                      recoveryRelative(row.recovery, now, locale)
                    }}</span>
                  </template>
                  <span v-else class="text-gray-600">—</span>
                </td>
              </tr>
              <tr v-if="shown.has(row.id)" class="bg-canvas/60">
                <td colspan="5" class="p-0">
                  <UiCollapse :open="expanded.has(row.id)" @closed="hideRow(row.id)">
                    <ul
                      class="max-h-56 overflow-y-auto py-1 pr-4 pl-4 [scrollbar-gutter:stable] sm:pl-11"
                    >
                      <li
                        v-for="detail in row.details"
                        :key="detail.key"
                        class="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-x-4 gap-y-0.5 py-1.5 text-gray-400 sm:grid-cols-[minmax(0,16rem)_auto_minmax(0,1fr)]"
                      >
                        <span v-tooltip.overflow="detail.label" class="truncate text-gray-200">{{
                          detail.label
                        }}</span>
                        <span
                          class="justify-self-start rounded px-1.5 py-0.5"
                          :class="entryTone(detail.entry)"
                          >{{ entryLabel(detail.entry) }}</span
                        >
                        <span class="truncate tabular-nums max-sm:col-span-2">
                          {{
                            t('quota.recoversAt').replace(
                              '{time}',
                              recoveryTime(Date.parse(detail.entry.cooldown!.until), now, locale),
                            )
                          }}
                          <span class="ml-1 text-gray-500">{{
                            recoveryRelative(Date.parse(detail.entry.cooldown!.until), now, locale)
                          }}</span>
                          <span v-if="detail.requests" class="ml-3 text-gray-500">{{
                            t('quota.accountToday').replace('{count}', integer(detail.requests))
                          }}</span>
                        </span>
                      </li>
                      <li v-if="row.rest" class="py-1.5 text-gray-500">{{ row.rest }}</li>
                    </ul>
                  </UiCollapse>
                </td>
              </tr>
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
