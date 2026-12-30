<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n, type TranslationKey } from '@/i18n'
import DisclosureChevron from '../DisclosureChevron.vue'
import UiCollapse from '../UiCollapse.vue'
import UiIcon from '../UiIcon.vue'
import QuotaBar from './QuotaBar.vue'
import QuotaDetails from './QuotaDetails.vue'
import { useUsageFormat } from './format'
import { totalShare, type Row } from './quotaRows'
import { useQuotaText } from './quotaText'

// QuotaList 是号池额度的表，每行一个模型或一个账户，点开看明细；reset 为每日限额恢复的毫秒时间戳
const props = defineProps<{ rows: Row[]; view: 'model' | 'account'; now: number; reset: number }>()
const { t } = useI18n()
const { compact, integer } = useUsageFormat()
const { clauses, fill, recovery, rough, runout } = useQuotaText()

const open = ref(new Set<string>())
function toggle(id: string): void {
  const next = new Set(open.value)
  if (!next.delete(id)) next.add(id)
  open.value = next
}

// lines 中模型按没有可用账户、今天用过、知道剩余次数、剩余比例从少到多排列，账户保持传入的顺序
const lines = computed(() =>
  (props.view === 'account'
    ? props.rows
    : [...props.rows].sort(
        (a, b) =>
          Number(a.available > 0) - Number(b.available > 0) ||
          Number(b.requests > 0) - Number(a.requests > 0) ||
          Number(a.remaining === null) - Number(b.remaining === null) ||
          totalShare(a.details) - totalShare(b.details) ||
          b.requests - a.requests,
      )
  ).map((row) => ({ row, expandable: expandable(row) })),
)

// expandable 判断一行有没有明细：不可用的账户只在今天用过时才有
const expandable = (row: Row) =>
  row.available > 0 ||
  row.search !== undefined ||
  row.details.some((detail) => props.view === 'model' || detail.requests > 0 || detail.until > 0)

const usedTip = (row: Row) =>
  row.requests === 0
    ? ''
    : clauses([
        fill(t('quota.reqCount'), { count: integer(row.requests) }),
        fill(t('quota.inputTokens'), { count: compact(row.inputTokens) }),
      ])

// left 是预估剩余次数，有账户不知道上限时带加号
function left(row: Row): string {
  if (row.remaining === null) return t('quota.unknown')
  const forecast = row.details.some(
    (item) => item.forecast && item.remaining && item.status !== 'exhausted',
  )
  return `${forecast ? '≈' : ''}${rough(row.remaining, row.partial)}${row.partial ? '+' : ''}`
}

function leftTip(row: Row): string {
  const count = row.details.filter(
    (detail) => detail.status !== 'unavailable' && detail.remaining === null,
  ).length
  if (count === 0) return ''
  if (row.details.some((detail) => detail.reqCap || detail.tokenCap || detail.forecast))
    return fill(t('quota.leftPartial'), { count })
  return t(row.exhausted > 0 ? 'quota.capNotGiven' : 'quota.capNone')
}

// state 是状态列，只写最要紧的一件事：账户不可用的原因、几点恢复、几点用完、上限下调
function state(row: Row): string {
  if (row.state) return row.state
  if (row.available === 0)
    return row.recovery ? recovery(row.recovery, props.now) : t('quota.noUsable')
  const drop = row.capChange < 0 ? fill(t('quota.capDropShort'), { pct: `${-row.capChange}%` }) : ''
  return runout(row, props.now, props.reset) || drop
}

const gridClass =
  'grid w-full grid-cols-[minmax(0,1fr)_auto] items-center gap-x-4 gap-y-1 px-4 text-left @4xl:grid-cols-[minmax(0,1fr)_11.5rem_6.5rem_6.5rem_11rem]'
// overhang 让以全角括号结尾的列名与下面的数字右对齐
const overhang = (key: TranslationKey) => (t(key).endsWith('）') ? '-mr-1.5' : '')
</script>

<template>
  <div class="max-h-[min(35rem,66vh)] overflow-y-auto [scrollbar-gutter:stable]">
    <div :class="gridClass" class="sticky top-0 z-10 bg-panel py-2 text-xs text-gray-500">
      <span class="pl-5.5 @max-4xl:pl-0">{{
        t(view === 'model' ? 'quota.model' : 'quota.account')
      }}</span>
      <span class="@max-4xl:hidden">{{
        t(view === 'model' ? 'quota.available' : 'quota.availableModels')
      }}</span>
      <span
        class="text-right whitespace-nowrap @max-4xl:hidden"
        :class="overhang('quota.todayUsed')"
        >{{ t('quota.todayUsed') }}</span
      >
      <span class="text-right whitespace-nowrap" :class="overhang('quota.estRemaining')">{{
        view === 'model' ? t('quota.estRemaining') : ''
      }}</span>
      <span class="text-right @max-4xl:hidden">{{ t('quota.state') }}</span>
    </div>
    <ul class="divide-y divide-line/60 border-t border-line/60">
      <li v-for="{ row, expandable: more } in lines" :key="row.id">
        <button
          type="button"
          :class="[gridClass, open.has(row.id) ? 'bg-raised/30' : '']"
          class="min-h-13 py-2 enabled:hover:bg-raised/40 disabled:cursor-default!"
          :disabled="!more"
          :aria-expanded="open.has(row.id)"
          @click="toggle(row.id)"
        >
          <span class="flex min-w-0 items-center gap-1.5">
            <span class="flex size-4 shrink-0 items-center justify-center text-gray-500">
              <DisclosureChevron v-if="more" :open="open.has(row.id)"
                ><UiIcon name="chevronRight" :size="12"
              /></DisclosureChevron>
            </span>
            <span v-tooltip.overflow="row.name" class="truncate text-sm text-gray-200">{{
              row.name
            }}</span>
          </span>
          <QuotaBar :row="row" class="@max-4xl:order-3 @max-4xl:pl-5.5" />
          <span
            v-tooltip="usedTip(row)"
            class="text-right text-sm text-gray-200 tabular-nums @max-4xl:hidden"
            >{{ integer(row.requests) }}</span
          >
          <span class="text-right text-sm tabular-nums">
            <span
              v-if="view === 'model'"
              v-tooltip="leftTip(row)"
              :class="row.remaining === null ? 'text-gray-500' : 'text-gray-200'"
              >{{ left(row) }}</span
            >
          </span>
          <span
            class="text-right text-xs whitespace-nowrap text-gray-200 tabular-nums @max-4xl:order-4"
            >{{ state(row) }}</span
          >
        </button>
        <UiCollapse :open="open.has(row.id)">
          <QuotaDetails :row="row" :view="view" :now="now" />
        </UiCollapse>
      </li>
    </ul>
    <p v-if="lines.length === 0" class="px-4 py-5 text-center text-xs text-gray-500">
      {{ t('quota.idle') }}
    </p>
  </div>
</template>
