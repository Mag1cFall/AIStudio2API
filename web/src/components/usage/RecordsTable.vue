<script setup lang="ts">
import {
  computed,
  onMounted,
  onUnmounted,
  ref,
  shallowRef,
  useId,
  useTemplateRef,
  watch,
} from 'vue'
import { PopoverContent, PopoverPortal, PopoverRoot, PopoverTrigger } from 'reka-ui'
import { api } from '@/api'
import { useI18n } from '@/i18n'
import { clearSearchOnEscape } from '@/keyboard'
import type { UsageRecord } from '@/types'
import FilterMenu from '../FilterMenu.vue'
import UiIcon from '../UiIcon.vue'
import UiSelect from '../UiSelect.vue'
import RecordDrawer from './RecordDrawer.vue'
import { useUsageFormat } from './format'
import { preference } from '@/preference'
import { latencyTone } from './model'

type Column =
  | 'model'
  | 'account'
  | 'api_key'
  | 'channel'
  | 'protocol'
  | 'tokens'
  | 'latency'
  | 'queue'
  | 'attempts'

const props = defineProps<{
  scope: string
  baseQuery: () => URLSearchParams | null
  status: string
  search: string
  total: number
  statusOptions: string[]
  accountOptions: string[]
  modelOptions: string[]
  refreshKey: number
  // apiKeys 表示提供 API key 列
  apiKeys: boolean
}>()
const emit = defineEmits<{ 'update:status': [value: string]; 'update:search': [value: string] }>()

const { t, errorText } = useI18n()
const { compact, integer, duration, dateTime, dimensionLabel } = useUsageFormat()
const id = useId()
const pageSizes = [20, 50, 100]
const allColumns: Column[] = [
  'model',
  'account',
  'api_key',
  'channel',
  'protocol',
  'tokens',
  'latency',
  'queue',
  'attempts',
]
const columnLabels: Record<Column, () => string> = {
  model: () => t('usage.dimension.model'),
  account: () => t('usage.dimension.account'),
  api_key: () => t('usage.dimension.api_key'),
  channel: () => t('usage.dimension.channel'),
  protocol: () => t('usage.dimension.protocol'),
  tokens: () => t('usage.tokens'),
  latency: () => `${t('usage.duration')} · ${t('usage.firstEvent')}`,
  queue: () => t('usage.queue'),
  attempts: () => t('usage.attempts'),
}
// secondary 是内容区较窄时收起的列，详情悬窗中仍完整显示
const secondary: Column[] = ['protocol', 'queue']
const secondaryClass = 'hidden @min-[72rem]:table-cell'
const pageSize = preference('usage.pageSize', 20, (value) => pageSizes.includes(value as number))
const visible = preference<Column[]>(
  'usage.columns',
  ['model', 'account', 'api_key', 'channel', 'tokens', 'latency', 'attempts'],
  (value) => Array.isArray(value) && value.every((item) => allColumns.includes(item as Column)),
)
const columns = computed(() => allColumns.filter((item) => item !== 'api_key' || props.apiKeys))
const shownColumns = computed(() => columns.value.filter((item) => visible.value.includes(item)))
// dense 表示显示 API key 列，此时完成时间以外的列收窄内边距、耗时列收窄，宽度让给模型与账户列
const dense = computed(() => shownColumns.value.includes('api_key'))
const cellX = computed(() => (dense.value ? 'px-2.5' : 'px-4'))
// latencyBox 是耗时列文字行与条形的宽度，收窄时文字行至少 6rem、随耗时文字加宽，条形与文字行同宽
const latencyBox = computed(() =>
  dense.value ? { text: 'min-w-24', bar: 'w-full' } : { text: 'w-36', bar: 'w-36' },
)
// nameWidths 是模型与账户两列分到的剩余宽度，内容区不足 66rem 时模型列多分；其他列放不下时各保留 6rem
const nameWidths = computed(() =>
  dense.value
    ? {
        model: 'w-3/5 min-w-24 @min-[66rem]:w-1/2',
        account: 'w-2/5 min-w-24 @min-[66rem]:w-1/2',
      }
    : { model: 'w-1/2 min-w-24', account: 'w-1/2 min-w-24' },
)

const items = shallowRef<UsageRecord[]>([])
const cursors = ref<(string | undefined)[]>([undefined])
const page = ref(0)
const nextCursor = ref<string | undefined>()
const state = ref<'loading' | 'ready' | 'error'>('loading')
const loading = ref(false)
const error = ref('')
const selected = ref<UsageRecord | null>(null)
const searchText = ref(props.search)
let controller: AbortController | undefined
let searchTimer: number | undefined
// lastTarget 记录最近一次发起的翻页或筛选目标，失败重试时按同一目标重新请求
let lastTarget: { page: number; cursors: (string | undefined)[] } = {
  page: 0,
  cursors: [undefined],
}

// 明细筛选在用量页已有范围内进一步缩小记录与导出结果。
const dimensions = ['account', 'model'] as const
const selectedValues = ref<Record<(typeof dimensions)[number], string[]>>({
  account: [],
  model: [],
})
const activeFilters = computed(() =>
  dimensions.flatMap((key) => selectedValues.value[key].map((value) => ({ key, value }))),
)
const filtered = computed(
  () => props.status !== '' || props.search !== '' || activeFilters.value.length > 0,
)
function resetRecords() {
  selectedValues.value = { account: [], model: [] }
  searchText.value = ''
  emit('update:search', '')
  emit('update:status', '')
}
watch(
  () => props.scope,
  () => {
    selectedValues.value = { account: [], model: [] }
  },
)

function parameters(cursor?: string): URLSearchParams | null {
  const query = props.baseQuery()
  if (query === null) return null
  for (const key of dimensions) {
    if (selectedValues.value[key].length) query.set(key, selectedValues.value[key].join(','))
  }
  if (props.status !== '') query.set('status', props.status)
  if (props.search !== '') query.set('q', props.search)
  if (cursor !== undefined) query.set('cursor', cursor)
  return query
}

// load 读取指定页，请求返回后再更新页码与游标历史；较早发出的请求被取消
async function load(targetPage = page.value, targetCursors = cursors.value): Promise<void> {
  controller?.abort()
  const current = new AbortController()
  controller = current
  lastTarget = { page: targetPage, cursors: targetCursors }
  loading.value = true
  if (items.value.length === 0) state.value = 'loading'
  error.value = ''
  const query = parameters(targetCursors[targetPage])
  if (query === null) {
    loading.value = false
    return
  }
  query.set('limit', String(pageSize.value))
  try {
    const result = await api.usageRecords(query, current.signal)
    if (current.signal.aborted) return
    cursors.value = targetCursors
    page.value = targetPage
    items.value = result.items
    nextCursor.value = result.next_cursor
    state.value = 'ready'
  } catch (reason) {
    if (current.signal.aborted) return
    error.value = errorText(reason)
    state.value = 'error'
  } finally {
    if (controller === current) loading.value = false
  }
}

function restart(): void {
  void load(0, [undefined])
}

// move 前后翻页，请求期间忽略重复点击，返回后再更新页码与游标
function move(step: 1 | -1): void {
  if (loading.value) return
  const targetPage = page.value + step
  if (targetPage < 0) return
  if (step === 1 && nextCursor.value === undefined) return
  const targetCursors =
    step === 1 ? [...cursors.value.slice(0, page.value + 1), nextCursor.value] : cursors.value
  void load(targetPage, targetCursors)
}

watch(
  [() => props.scope, () => props.status, () => props.search, pageSize, activeFilters],
  restart,
  { immediate: true },
)
watch(
  () => props.refreshKey,
  () => void load(),
)
watch(
  () => props.search,
  (value) => {
    searchText.value = value
  },
)
watch(searchText, (value) => {
  window.clearTimeout(searchTimer)
  searchTimer = window.setTimeout(() => emit('update:search', value.trim()), 300)
})

// wide 表示宽度放得下表格，由表格外框的容器查询决定；放不下时显示卡片列表，两者只渲染一种
const wide = ref(true)
const root = useTemplateRef<HTMLElement>('root')
const tableBox = useTemplateRef<HTMLElement>('tableBox')
const resize = new ResizeObserver(() => {
  if (root.value!.clientWidth > 0 && tableBox.value)
    wide.value = getComputedStyle(tableBox.value).display !== 'none'
})
onMounted(() => resize.observe(root.value!))
onUnmounted(() => {
  resize.disconnect()
  controller?.abort()
  window.clearTimeout(searchTimer)
})

function download(): void {
  const query = parameters()
  if (query === null) return
  // 输入防抖尚未结束时，导出也使用输入框当前的搜索词。
  const term = searchText.value.trim()
  if (term) query.set('q', term)
  else query.delete('q')
  const link = document.createElement('a')
  link.href = api.usageExportURL(query)
  link.download = ''
  link.click()
}

// toggleColumn 切换列显示并保持 allColumns 的列顺序
function toggleColumn(column: Column, checked: boolean): void {
  visible.value = checked
    ? allColumns.filter((item) => item === column || visible.value.includes(item))
    : visible.value.filter((item) => item !== column)
}

function stateClass(record: UsageRecord): string {
  if (record.state === 'failed') return 'bg-red-500/15 text-red-300'
  if (record.state === 'cancelled') return 'bg-gray-500/15 text-gray-300'
  if (record.state === 'completed' || record.state === 'tool_calls')
    return 'bg-green-500/15 text-green-300'
  return 'bg-yellow-500/15 text-yellow-300'
}

// latencyWidth 把耗时映射到 [4, 100] 的条形百分比宽度，3 分钟满格，下限 4% 保证极短请求仍可见
function latencyWidth(milliseconds: number): number {
  return Math.min(100, Math.max(4, (milliseconds / 180_000) * 100))
}
</script>

<template>
  <!-- 不在屏幕内时跳过排版，占位高度按行高估算 -->
  <section
    ref="root"
    data-usage-records
    class="@container min-w-0 rounded-lg border border-line bg-panel [content-visibility:auto]"
    :style="{ containIntrinsicHeight: `auto ${items.length * (wide ? 53 : 91) + 146}px` }"
  >
    <header class="flex flex-wrap items-center gap-2 border-b border-line px-4 py-3">
      <div class="mr-auto min-w-0">
        <h3 :id="`${id}-title`" class="text-sm font-semibold text-gray-200">
          {{ t('usage.records') }}
        </h3>
        <p v-if="!filtered" class="text-xs text-gray-500">
          {{
            t(total === 1 ? 'usage.recordsCountOne' : 'usage.recordsCount').replace(
              '{count}',
              integer(total),
            )
          }}
        </p>
      </div>
      <label class="relative w-full @md:w-auto @md:min-w-52 @md:flex-1 @md:max-w-80">
        <span class="sr-only">{{ t('usage.recordsSearch') }}</span>
        <UiIcon
          name="search"
          :size="13"
          class="pointer-events-none absolute top-1/2 left-2 -translate-y-1/2 text-gray-500"
        />
        <input
          v-model="searchText"
          type="search"
          :placeholder="t('usage.recordsSearch')"
          class="w-full rounded-md border border-line bg-canvas py-1.5 pr-2 pl-7 text-xs text-white focus:border-blue-500 focus:outline-none"
          @keydown.esc="
            clearSearchOnEscape($event, () => {
              searchText = ''
            })
          "
        />
      </label>
      <FilterMenu
        v-for="key in dimensions"
        :key="key"
        :label="t(`usage.dimension.${key}`)"
        :options="key === 'account' ? accountOptions : modelOptions"
        :selected="selectedValues[key]"
        :format="(value: string) => dimensionLabel(key, value)"
        :search-label="t(key === 'account' ? 'accounts.search' : 'settings.modelSearch')"
        :empty-label="t('usage.filterNone')"
        :clear-label="t('usage.filtersClear')"
        @change="selectedValues[key] = $event"
      />
      <UiSelect
        :model-value="status"
        :aria-label="t('usage.dimension.status')"
        class="min-w-28 flex-1 rounded-md border border-line bg-canvas px-2 py-1.5 text-xs text-gray-200 @md:flex-none"
        @update:model-value="emit('update:status', String($event))"
      >
        <option value="">{{ t('usage.recordsAllStatus') }}</option>
        <option v-for="code in statusOptions" :key="code" :value="code">
          {{ code }}
        </option>
      </UiSelect>
      <PopoverRoot>
        <PopoverTrigger
          class="flex items-center gap-1.5 rounded-md border border-line bg-canvas px-2.5 py-1.5 text-xs text-gray-300 hover:border-gray-600 data-[state=open]:border-blue-500"
        >
          <UiIcon name="columns" :size="13" />
          {{ t('usage.columns') }}
        </PopoverTrigger>
        <PopoverPortal>
          <PopoverContent
            align="end"
            :side-offset="6"
            class="ui-popover z-[60] w-48 rounded-lg border border-line bg-panel p-2 shadow-xl shadow-black/40"
          >
            <fieldset>
              <legend class="sr-only">{{ t('usage.columns') }}</legend>
              <label
                v-for="column in columns"
                :key="column"
                :for="`${id}-column-${column}`"
                class="flex cursor-pointer items-center gap-2 rounded px-2 py-1.5 text-xs text-gray-300 hover:bg-raised"
              >
                <input
                  :id="`${id}-column-${column}`"
                  type="checkbox"
                  :checked="visible.includes(column)"
                  @change="toggleColumn(column, ($event.target as HTMLInputElement).checked)"
                />
                {{ columnLabels[column]() }}
              </label>
            </fieldset>
          </PopoverContent>
        </PopoverPortal>
      </PopoverRoot>
      <button
        type="button"
        class="flex items-center gap-1.5 rounded-md border border-line bg-canvas px-2.5 py-1.5 text-xs text-gray-300 hover:border-gray-600 hover:text-white"
        @click="download"
      >
        <UiIcon name="download" :size="13" />
        {{ t('usage.export') }}
      </button>
      <div v-if="filtered" class="flex w-full flex-wrap items-center gap-2 text-xs">
        <button
          v-for="chip in activeFilters"
          :key="chip.key + ':' + chip.value"
          type="button"
          class="inline-flex max-w-full min-w-0 items-center gap-1.5 rounded-md border border-blue-500/30 bg-blue-500/10 px-2 py-1.5 text-blue-300"
          :aria-label="t('common.close') + ' ' + dimensionLabel(chip.key, chip.value)"
          @click="
            selectedValues[chip.key] = selectedValues[chip.key].filter((v) => v !== chip.value)
          "
        >
          <span class="truncate">{{ dimensionLabel(chip.key, chip.value) }}</span
          ><UiIcon name="close" :size="12" />
        </button>
        <button
          type="button"
          class="ml-auto rounded px-2 py-1.5 text-gray-400 hover:bg-raised hover:text-white"
          @click="resetRecords"
        >
          {{ t('usage.filtersClear') }}
        </button>
      </div>
    </header>

    <div
      v-if="state === 'error'"
      class="flex items-center gap-3 px-4 py-6 text-sm text-red-300"
      role="alert"
    >
      <UiIcon name="warning" :size="16" />
      <span class="flex-1">{{ error }}</span>
      <button
        type="button"
        class="rounded-md border border-red-500/40 px-3 py-1 text-xs hover:bg-red-500/10"
        @click="load(lastTarget.page, lastTarget.cursors)"
      >
        {{ t('usage.retry') }}
      </button>
    </div>
    <div v-else-if="state === 'loading'" class="space-y-2 p-4" aria-hidden="true">
      <div v-for="index in 6" :key="index" class="h-8 animate-pulse rounded bg-raised/60"></div>
    </div>
    <div
      v-else-if="items.length === 0"
      class="flex flex-col items-center gap-2 px-4 py-12 text-center text-sm text-gray-500"
    >
      <UiIcon name="empty" :size="28" class="text-gray-600" />
      {{ t('usage.recordsEmpty') }}
    </div>
    <template v-else>
      <div ref="tableBox" class="hidden overflow-x-auto @min-[56rem]:block">
        <table v-if="wide" class="w-full text-left text-xs" :aria-labelledby="`${id}-title`">
          <thead class="align-bottom text-gray-500">
            <tr>
              <th scope="col" class="px-4 py-2 font-normal whitespace-nowrap">
                {{ t('usage.time') }}
              </th>
              <th scope="col" class="py-2 font-normal whitespace-nowrap" :class="cellX">
                {{ t('usage.result') }}
              </th>
              <th
                v-for="column in shownColumns"
                :key="column"
                scope="col"
                class="py-2 font-normal break-keep"
                :class="[
                  cellX,
                  ['tokens', 'queue', 'attempts'].includes(column) ? 'text-right' : '',
                  secondary.includes(column) ? secondaryClass : '',
                ]"
              >
                {{ columnLabels[column]() }}
              </th>
            </tr>
          </thead>
          <tbody
            class="transition-opacity duration-150"
            :class="{ 'opacity-50': loading }"
            :aria-busy="loading"
          >
            <tr
              v-for="(record, index) in items"
              :key="index"
              class="cursor-pointer border-t border-line/60 text-gray-300 hover:bg-raised/50"
              :class="record.state === 'failed' ? 'bg-red-500/[0.06]' : ''"
              @click="selected = record"
            >
              <td class="px-4 py-2 whitespace-nowrap">
                <button
                  type="button"
                  class="text-left text-gray-200 tabular-nums hover:text-blue-300"
                  :aria-label="`${t('usage.openDetail')} ${record.id}`"
                  @click.stop="selected = record"
                >
                  {{ dateTime(record.time, true) }}
                </button>
              </td>
              <td class="py-2 whitespace-nowrap" :class="cellX">
                <span class="inline-block rounded px-1.5 py-0.5" :class="stateClass(record)">{{
                  dimensionLabel('state', record.state)
                }}</span>
                <span class="ml-1.5 text-gray-500 tabular-nums">{{ record.status }}</span>
              </td>
              <template v-for="column in shownColumns" :key="column">
                <td
                  v-if="column === 'model'"
                  class="max-w-0 py-2"
                  :class="[cellX, nameWidths.model]"
                >
                  <span v-tooltip="record.model" class="block truncate">{{
                    record.model || '—'
                  }}</span>
                </td>
                <td
                  v-else-if="column === 'account'"
                  class="max-w-0 py-2"
                  :class="[cellX, nameWidths.account]"
                >
                  <span v-tooltip="record.account" class="block truncate">{{
                    record.account || '—'
                  }}</span>
                </td>
                <td v-else-if="column === 'api_key'" class="py-2 whitespace-nowrap" :class="cellX">
                  {{ dimensionLabel('api_key', record.api_key) }}
                </td>
                <td v-else-if="column === 'channel'" class="py-2 whitespace-nowrap" :class="cellX">
                  {{ record.channel ? dimensionLabel('channel', record.channel) : '—' }}
                </td>
                <td
                  v-else-if="column === 'protocol'"
                  class="py-2 whitespace-nowrap"
                  :class="[cellX, secondaryClass]"
                >
                  {{ dimensionLabel('protocol', record.protocol) }}
                </td>
                <td
                  v-else-if="column === 'tokens'"
                  class="py-2 text-right whitespace-nowrap tabular-nums"
                  :class="cellX"
                >
                  <div class="text-gray-200">{{ compact(record.total_tokens) }}</div>
                  <div class="text-xs text-gray-500">
                    {{ t('usage.input') }} {{ compact(record.input_tokens) }} ·
                    {{ t('usage.output') }}
                    {{ compact(record.reasoning_tokens + record.reply_tokens) }}
                  </div>
                </td>
                <td v-else-if="column === 'latency'" class="py-2" :class="cellX">
                  <div
                    class="flex items-center justify-between gap-2 whitespace-nowrap tabular-nums"
                    :class="latencyBox.text"
                  >
                    <span class="text-gray-200">{{ duration(record.duration_ms) }}</span>
                    <span v-tooltip="t('usage.firstEventHelp')" class="text-xs text-gray-500">{{
                      duration(record.first_event_ms)
                    }}</span>
                  </div>
                  <div class="mt-1 h-1 rounded-full bg-raised" :class="latencyBox.bar">
                    <div
                      class="h-1 rounded-full"
                      :class="latencyTone(record.duration_ms, 'duration')"
                      :style="{ width: `${latencyWidth(record.duration_ms)}%` }"
                    ></div>
                  </div>
                </td>
                <td
                  v-else-if="column === 'queue'"
                  class="py-2 text-right tabular-nums"
                  :class="[cellX, secondaryClass]"
                >
                  {{ duration(record.queue_ms) }}
                </td>
                <td
                  v-else-if="column === 'attempts'"
                  class="py-2 text-right tabular-nums"
                  :class="cellX"
                >
                  <span :class="record.attempts.length > 0 ? 'text-yellow-400' : 'text-gray-600'">{{
                    record.attempts.length
                  }}</span>
                </td>
              </template>
            </tr>
          </tbody>
        </table>
      </div>
      <ul
        v-if="!wide"
        class="divide-y divide-line/60 transition-opacity duration-150"
        :class="{ 'opacity-50': loading }"
        :aria-busy="loading"
      >
        <li v-for="(record, index) in items" :key="index">
          <button
            type="button"
            class="w-full px-4 py-3 text-left text-xs"
            :class="record.state === 'failed' ? 'bg-red-500/[0.06]' : ''"
            :aria-label="`${t('usage.openDetail')} ${record.id}`"
            @click="selected = record"
          >
            <div class="flex items-center gap-2">
              <span class="rounded px-1.5 py-0.5" :class="stateClass(record)">{{
                dimensionLabel('state', record.state)
              }}</span>
              <span class="text-gray-500 tabular-nums">{{ record.status }}</span>
              <span class="ml-auto text-gray-400 tabular-nums">{{
                dateTime(record.time, true)
              }}</span>
            </div>
            <div v-tooltip.overflow="record.model" class="mt-1.5 truncate text-gray-200">
              {{ record.model || '—' }}
            </div>
            <div class="mt-0.5 flex gap-3 text-gray-500 tabular-nums">
              <span v-tooltip.overflow="record.account" class="truncate">{{
                record.account || '—'
              }}</span>
              <span class="ml-auto shrink-0"
                >{{ t('usage.duration') }} {{ duration(record.duration_ms) }}</span
              >
              <span class="shrink-0"
                >{{ t('usage.tokens') }} {{ compact(record.total_tokens) }}</span
              >
            </div>
          </button>
        </li>
      </ul>
    </template>

    <footer
      class="flex flex-wrap items-center gap-2 border-t border-line px-4 py-2 text-xs text-gray-400"
    >
      <UiSelect
        :model-value="pageSize"
        :aria-label="t('usage.pageSize').replace('{count}', String(pageSize))"
        class="w-32 rounded-md border border-line bg-canvas px-2 py-1 text-xs text-gray-200"
        @update:model-value="pageSize = Number($event)"
      >
        <option v-for="size in pageSizes" :key="size" :value="size">
          {{ t('usage.pageSize').replace('{count}', String(size)) }}
        </option>
      </UiSelect>
      <div class="ml-auto flex items-center gap-2">
        <span class="tabular-nums">{{ t('usage.page').replace('{page}', String(page + 1)) }}</span>
        <button
          type="button"
          class="flex items-center gap-1 rounded-md border border-line px-2 py-1 hover:bg-raised disabled:opacity-40"
          :disabled="loading || page === 0"
          @click="move(-1)"
        >
          <UiIcon name="chevronLeft" :size="12" />{{ t('usage.previousPage') }}
        </button>
        <button
          type="button"
          class="flex items-center gap-1 rounded-md border border-line px-2 py-1 hover:bg-raised disabled:opacity-40"
          :disabled="loading || nextCursor === undefined"
          @click="move(1)"
        >
          {{ t('usage.nextPage') }}<UiIcon name="chevronRight" :size="12" />
        </button>
      </div>
    </footer>
    <RecordDrawer :record="selected" @close="selected = null" />
  </section>
</template>
