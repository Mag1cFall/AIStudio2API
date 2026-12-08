<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import { api } from '@/api'
import { channelLabelKey, useI18n, type TranslationKey } from '@/i18n'
import { clearSearchOnEscape } from '@/keyboard'
import { splitReason } from '@/cooldowns'
import { formatLogNumber } from '@/logs'
import { usePaged } from '@/paging'
import type { Account, Cooldown, RequestState, RequestSummary } from '@/types'
import DetailDialog from './DetailDialog.vue'
import UiIcon from './UiIcon.vue'
import UiPager from './UiPager.vue'
import UiSelect, { keepSelected } from './UiSelect.vue'

const props = defineProps<{
  accounts: Account[]
  cooldowns: Cooldown[]
  requests: RequestSummary[]
  loading: boolean
  refreshing: boolean
  cooldownError: string
  requestError: string
}>()

const emit = defineEmits<{
  refresh: []
  notice: [message: string, tone: 'success' | 'error']
}>()

const { locale, t, errorText, logText } = useI18n()
const cancelling = ref('')
let refreshLocked = false
watch(
  () => props.refreshing,
  (busy) => {
    if (!busy) refreshLocked = false
  },
)
const search = ref('')
const selectedCategory = ref('')
const cooldownModel = ref('')
const requestModel = ref('')

const accountLabels = computed(
  () => new Map(props.accounts.map((account) => [account.id, account.label])),
)

// accountLabel 将稳定账户 ID 映射为用户显示名称
function accountLabel(id: string, label: string): string {
  return label || accountLabels.value.get(id) || '—'
}

// matchesAccount 按邮箱或账户 ID 子串匹配（不区分大小写）
function matchesAccount(accountID: string, label: string): boolean {
  const needle = search.value.trim().toLowerCase()
  if (needle === '') return true
  return (
    accountLabel(accountID, label).toLowerCase().includes(needle) ||
    accountID.toLowerCase().includes(needle)
  )
}

const searchedCooldowns = computed(() =>
  props.cooldowns.filter((item) => matchesAccount(item.account_id, item.account_label)),
)
const searchedRequests = computed(() =>
  props.requests.filter((item) => matchesAccount(item.account_id, item.account_label)),
)
const cooldownModels = computed(() =>
  keepSelected(
    [...new Set(searchedCooldowns.value.map((item) => item.model_id))],
    cooldownModel.value,
    '',
  ),
)
const requestModels = computed(() =>
  keepSelected(
    [...new Set(searchedRequests.value.map((item) => item.model))],
    requestModel.value,
    '',
  ),
)
const modelCooldowns = computed(() =>
  searchedCooldowns.value.filter(
    (item) => cooldownModel.value === '' || item.model_id === cooldownModel.value,
  ),
)
// visibleRequests 是搜索与所选模型的请求，最近开始的在前
const visibleRequests = computed(() =>
  searchedRequests.value
    .filter((item) => requestModel.value === '' || item.model === requestModel.value)
    .sort((left, right) => Date.parse(right.started_at) - Date.parse(left.started_at)),
)
const detail = ref<Cooldown | null>(null)
const clearing = ref(false)

interface BulkClearSnapshot {
  rows: number
  accounts: number
  accountWide: number
  targets: { accountID: string; scope: string; count: number }[]
}
const bulkConfirm = ref<BulkClearSnapshot | null>(null)
const bulkClearing = ref(false)

// categoryLabel 返回冷却类型的当前语言名称，没有类型时为其他
function categoryLabel(category: string): string {
  return category ? logText(category) : t('cooldowns.other')
}

// categories 是全部与各冷却类型的数量，类型按数量从多到少排列
const categories = computed(() => {
  const counts = new Map<string, number>()
  for (const cooldown of modelCooldowns.value) {
    const category = splitReason(cooldown.reason).category
    counts.set(category, (counts.get(category) ?? 0) + 1)
  }
  return [...counts.entries()].sort((left, right) => right[1] - left[1])
})

// activeCategory 是当前生效的冷却类型，所选类型已无冷却时为全部
const activeCategory = computed(() =>
  categories.value.length > 1 &&
  categories.value.some(([category]) => category === selectedCategory.value)
    ? selectedCategory.value
    : '',
)

// visibleCooldowns 是所选类型的冷却，按恢复时间先后排列
const visibleCooldowns = computed(() =>
  modelCooldowns.value
    .filter(
      (cooldown) =>
        activeCategory.value === '' ||
        splitReason(cooldown.reason).category === activeCategory.value,
    )
    .sort((left, right) => Date.parse(left.until) - Date.parse(right.until)),
)

// 冷却与请求列表每页 50 条，筛选变化时回到第一页
const pageSize = 50
const {
  page: cooldownPage,
  pages: cooldownPages,
  paged: pagedCooldowns,
} = usePaged(visibleCooldowns, pageSize)
const {
  page: requestPage,
  pages: requestPages,
  paged: pagedRequests,
} = usePaged(visibleRequests, pageSize)
watch([search, cooldownModel, activeCategory], () => (cooldownPage.value = 1))
watch([search, requestModel], () => (requestPage.value = 1))
const cooldownList = ref<HTMLElement>()
const requestList = ref<HTMLElement>()
// 翻页后列表回到顶部
watch(cooldownPage, () => cooldownList.value?.scrollTo({ top: 0 }))
watch(requestPage, () => requestList.value?.scrollTo({ top: 0 }))

const requestStateKeys: Record<RequestState, TranslationKey> = {
  queued: 'state.queued',
  running: 'state.running',
  completed: 'state.completed',
  cancelled: 'state.cancelled',
  failed: 'state.failed',
}

// active 判断请求是否仍在排队或运行
function active(request: RequestSummary): boolean {
  return request.state === 'queued' || request.state === 'running'
}

const activeCount = computed(() => visibleRequests.value.filter(active).length)

// now 是有活动请求时每秒更新的当前时间
const now = ref(Date.now())
let ticker: number | undefined
watch(
  () => props.requests.some(active),
  (live) => {
    window.clearInterval(ticker)
    ticker = live ? window.setInterval(() => (now.value = Date.now()), 1000) : undefined
    now.value = Date.now()
  },
  { immediate: true },
)
onUnmounted(() => window.clearInterval(ticker))

// phaseText 返回活动请求所处阶段与该阶段的计时
function phaseText(request: RequestSummary): string {
  const [key, since] =
    request.state === 'queued'
      ? (['requests.phaseQueued', request.started_at] as const)
      : request.last_data_at === undefined
        ? (['requests.phaseSent', request.sent_at ?? request.started_at] as const)
        : (['requests.phaseStreaming', request.last_data_at] as const)
  const seconds = Math.max(0, Math.floor((now.value - Date.parse(since)) / 1000))
  return t(key).replace('{duration}', formatLogNumber(seconds, locale.value, 0, 'second'))
}

// timeFormat 是当前语言的请求时间格式
const timeFormat = computed(
  () =>
    new Intl.DateTimeFormat(locale.value, {
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
    }),
)

// formatTime 根据当前语言显示请求时间
function formatTime(value: string): string {
  return timeFormat.value.format(new Date(value))
}

// refresh 请求刷新数据，请求期间锁定防连点，转圈跟随真实请求完成态
function refresh(): void {
  if (props.refreshing || refreshLocked) return
  refreshLocked = true
  emit('refresh')
}

// cancelRequest 停止活动请求并刷新摘要
async function cancelRequest(request: RequestSummary): Promise<void> {
  cancelling.value = request.id
  try {
    await api.cancelRequest(request.id)
    emit('refresh')
  } catch (error) {
    emit('notice', errorText(error), 'error')
  } finally {
    cancelling.value = ''
  }
}

// clearCooldown 手动清除详情中的冷却，成功后关闭详情并刷新列表
async function clearCooldown(cooldown: Cooldown): Promise<void> {
  clearing.value = true
  try {
    await api.clearCooldown(cooldown.account_id, cooldown.scope)
    detail.value = null
    emit('notice', t('cooldowns.cleared'), 'success')
    emit('refresh')
  } catch (error) {
    emit('notice', errorText(error), 'error')
  } finally {
    clearing.value = false
  }
}

// openBulkClear 按账户与作用范围去重当前筛选出的冷却并打开确认对话框
function openBulkClear(): void {
  const list = visibleCooldowns.value
  if (list.length === 0) return
  const accounts = new Set<string>()
  const accountWide = new Set<string>()
  const targets = new Map<string, { accountID: string; scope: string; count: number }>()
  for (const item of list) {
    accounts.add(item.account_id)
    if (item.scope === '*') accountWide.add(item.account_id)
    const key = `${item.account_id}\0${item.scope}`
    const entry = targets.get(key)
    if (entry) entry.count++
    else targets.set(key, { accountID: item.account_id, scope: item.scope, count: 1 })
  }
  bulkConfirm.value = {
    rows: list.length,
    accounts: accounts.size,
    accountWide: accountWide.size,
    targets: [...targets.values()],
  }
}

// confirmBulkClear 限并发调用逐条清除接口，结束后提示成功与失败条数
async function confirmBulkClear(): Promise<void> {
  const snapshot = bulkConfirm.value
  if (snapshot === null || bulkClearing.value) return
  bulkClearing.value = true
  let succeeded = 0
  let failed = 0
  let next = 0
  const worker = async (): Promise<void> => {
    while (next < snapshot.targets.length) {
      const target = snapshot.targets[next++]!
      try {
        await api.clearCooldown(target.accountID, target.scope)
        succeeded += target.count
      } catch {
        failed += target.count
      }
    }
  }
  try {
    const concurrency = Math.min(6, snapshot.targets.length)
    await Promise.all(Array.from({ length: concurrency }, worker))
    bulkConfirm.value = null
    emit(
      'notice',
      t('cooldowns.bulkCleared')
        .replace('{count}', String(succeeded))
        .replace('{failed}', String(failed)),
      failed === 0 ? 'success' : 'error',
    )
    emit('refresh')
  } finally {
    bulkClearing.value = false
  }
}
</script>

<template>
  <section
    class="flex min-h-0 flex-1 flex-col overflow-auto max-md:[scrollbar-gutter:stable] md:overflow-hidden"
  >
    <header
      class="page-x flex flex-wrap items-center gap-3 border-b border-line py-4 md:overflow-hidden md:[scrollbar-gutter:stable]"
    >
      <div class="min-w-0 flex-1 basis-56">
        <h2 class="text-xl font-semibold text-white">{{ t('section.requests.title') }}</h2>
        <p class="mt-1 text-sm text-gray-500">{{ t('section.requests.description') }}</p>
      </div>
      <input
        v-model="search"
        type="search"
        :aria-label="t('accounts.search')"
        :placeholder="t('accounts.search')"
        class="min-w-0 flex-[1_1_12rem] rounded-md border border-line bg-canvas px-3 py-1.5 text-sm text-white focus:border-blue-500 focus:outline-none sm:w-56 sm:flex-none"
        @keydown.esc="
          clearSearchOnEscape($event, () => {
            search = ''
          })
        "
      />
      <button
        class="flex items-center gap-2 rounded border border-line bg-raised px-4 py-2 text-sm font-medium text-gray-200 transition hover:bg-line disabled:opacity-50"
        type="button"
        :disabled="props.refreshing"
        :aria-busy="props.refreshing"
        @click="refresh"
      >
        <UiIcon name="refresh" :size="15" :class="{ 'animate-spin': props.refreshing }" />
        {{ t('app.refresh') }}
      </button>
    </header>
    <div
      class="page-x grid min-h-0 flex-1 gap-4 py-4 max-md:shrink-0 max-md:basis-auto md:grid-rows-[minmax(0,3fr)_minmax(0,2fr)] md:overflow-hidden md:py-8 md:[scrollbar-gutter:stable] lg:grid-cols-[minmax(0,3fr)_minmax(0,2fr)] lg:grid-rows-1"
    >
      <article
        class="flex min-h-0 flex-col overflow-hidden rounded-lg border border-line bg-panel max-md:max-h-[70vh]"
      >
        <div class="flex items-start gap-2 border-b border-line px-4 py-3">
          <div class="flex min-w-0 flex-1 flex-wrap items-center gap-2">
            <h3 class="text-sm font-semibold text-gray-200">{{ t('cooldowns.title') }}</h3>
            <span class="min-w-[2ch] font-mono text-xs text-gray-500">{{
              visibleCooldowns.length
            }}</span>
            <UiSelect
              v-model="cooldownModel"
              :aria-label="t('requests.filterModel')"
              class="min-w-0 max-w-64 rounded-md border border-line bg-canvas px-2 py-1 text-xs text-gray-200"
            >
              <option value="">{{ t('requests.allModels') }}</option>
              <option v-for="model in cooldownModels" :key="model" :value="model">
                {{ model }}
              </option>
            </UiSelect>
            <div
              v-if="categories.length > 1"
              class="flex max-h-16 flex-wrap items-center gap-1 overflow-y-auto [scrollbar-width:thin]"
            >
              <button
                v-for="[category, count] in [['', modelCooldowns.length] as const, ...categories]"
                :key="category || 'all'"
                type="button"
                class="rounded px-2 py-0.5 text-xs transition"
                :class="
                  activeCategory === category
                    ? 'bg-blue-600 text-white'
                    : 'bg-raised text-gray-400 hover:text-gray-200'
                "
                :aria-pressed="activeCategory === category"
                @click="selectedCategory = category"
              >
                {{ category === '' ? t('cooldowns.all') : categoryLabel(category) }} {{ count }}
              </button>
            </div>
          </div>
          <button
            v-if="visibleCooldowns.length > 0"
            type="button"
            class="shrink-0 rounded border border-red-900/50 bg-red-900/30 px-2.5 py-1 text-xs whitespace-nowrap text-red-400 tabular-nums transition hover:bg-red-900/50 disabled:opacity-50 in-data-[theme=light]:border-red-500/40 in-data-[theme=light]:bg-red-500/10 in-data-[theme=light]:text-red-200 in-data-[theme=light]:hover:bg-red-500/20"
            :disabled="bulkClearing"
            :aria-busy="bulkClearing"
            @click="openBulkClear"
          >
            {{ t('cooldowns.clearFiltered').replace('{count}', String(visibleCooldowns.length)) }}
          </button>
        </div>
        <div
          v-if="cooldownError"
          class="m-4 rounded border border-red-500/40 bg-red-500/10 p-3 text-red-300"
        >
          {{ cooldownError }}
        </div>
        <div v-else-if="loading" class="py-8 text-center text-gray-500">
          {{ t('common.loading') }}
        </div>
        <div
          v-else-if="visibleCooldowns.length === 0"
          class="py-8 text-center text-xs text-gray-600"
        >
          {{ t('cooldowns.empty') }}
        </div>
        <div
          v-else
          ref="cooldownList"
          class="min-h-0 flex-1 overflow-y-auto [scrollbar-gutter:stable]"
        >
          <button
            v-for="cooldown in pagedCooldowns"
            :key="`${cooldown.account_id}:${cooldown.channel}:${cooldown.model_id}`"
            type="button"
            class="flex w-full items-center gap-3 border-b border-line/60 px-4 py-2 text-left transition hover:bg-raised"
            @click="detail = cooldown"
          >
            <div class="min-w-0 flex-1">
              <span
                v-tooltip.overflow="cooldown.model_id"
                class="block truncate text-sm text-gray-200"
                >{{ cooldown.model_id }}</span
              >
              <span
                v-tooltip.overflow="
                  `${accountLabel(cooldown.account_id, cooldown.account_label)} · ${t(channelLabelKey(cooldown.channel))}`
                "
                class="block truncate text-xs text-gray-500"
                >{{ accountLabel(cooldown.account_id, cooldown.account_label) }} ·
                {{ t(channelLabelKey(cooldown.channel)) }}</span
              >
            </div>
            <div class="flex shrink-0 flex-col items-end gap-1">
              <span class="rounded bg-yellow-500/10 px-2 py-0.5 text-xs text-yellow-300">{{
                categoryLabel(splitReason(cooldown.reason).category)
              }}</span>
              <time class="font-mono text-xs whitespace-nowrap text-gray-400">{{
                formatTime(cooldown.until)
              }}</time>
            </div>
            <UiIcon name="chevronRight" :size="14" class="shrink-0 text-gray-600" />
          </button>
        </div>
        <UiPager v-if="!cooldownError && !loading" v-model="cooldownPage" :pages="cooldownPages" />
      </article>

      <article
        class="flex min-h-0 flex-col overflow-hidden rounded-lg border border-line bg-panel max-md:max-h-[70vh]"
      >
        <div
          class="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-3"
        >
          <h3 class="text-sm font-semibold text-gray-200">{{ t('requests.history') }}</h3>
          <span class="text-xs text-green-400"> {{ t('requests.live') }}: {{ activeCount }} </span>
          <UiSelect
            v-model="requestModel"
            :aria-label="t('requests.filterModel')"
            class="min-w-0 max-w-64 rounded-md border border-line bg-canvas px-2 py-1 text-xs text-gray-200"
          >
            <option value="">{{ t('requests.allModels') }}</option>
            <option v-for="model in requestModels" :key="model" :value="model">{{ model }}</option>
          </UiSelect>
        </div>
        <div
          v-if="requestError"
          class="m-4 rounded border border-red-500/40 bg-red-500/10 p-3 text-red-300"
        >
          {{ requestError }}
        </div>
        <div v-else-if="loading" class="py-8 text-center text-gray-500">
          {{ t('common.loading') }}
        </div>
        <div
          v-else-if="visibleRequests.length === 0"
          class="py-8 text-center text-xs text-gray-600"
        >
          {{ t('requests.empty') }}
        </div>
        <div
          v-else
          ref="requestList"
          class="min-h-0 flex-1 overflow-y-auto [scrollbar-gutter:stable]"
        >
          <div
            v-for="request in pagedRequests"
            :key="request.id"
            class="flex items-center gap-3 border-b border-line/60 px-4 py-2 transition hover:bg-raised"
          >
            <div class="min-w-0 flex-1">
              <div class="flex min-w-0 items-center gap-2">
                <span v-tooltip.overflow="request.model" class="truncate text-sm text-gray-200">{{
                  request.model
                }}</span>
                <span v-if="!active(request)" class="shrink-0 text-xs text-gray-500">{{
                  t(requestStateKeys[request.state])
                }}</span>
              </div>
              <span
                v-tooltip.overflow="
                  request.channel
                    ? `${accountLabel(request.account_id, request.account_label)} · ${t(channelLabelKey(request.channel))}`
                    : accountLabel(request.account_id, request.account_label)
                "
                class="block truncate text-xs text-gray-500"
                >{{ accountLabel(request.account_id, request.account_label)
                }}<template v-if="request.channel">
                  · {{ t(channelLabelKey(request.channel)) }}</template
                ></span
              >
              <span v-if="active(request)" class="block text-xs break-words text-gray-400">{{
                phaseText(request)
              }}</span>
            </div>
            <time class="shrink-0 font-mono text-xs whitespace-nowrap text-gray-500">{{
              formatTime(request.started_at)
            }}</time>
            <button
              v-if="active(request)"
              class="shrink-0 rounded border border-red-900/50 bg-red-900/30 px-3 py-1 text-xs text-red-400 transition hover:bg-red-900/50 disabled:opacity-50 in-data-[theme=light]:border-red-500/40 in-data-[theme=light]:bg-red-500/10 in-data-[theme=light]:text-red-200 in-data-[theme=light]:hover:bg-red-500/20"
              type="button"
              :disabled="cancelling !== ''"
              :aria-busy="cancelling === request.id"
              @click="cancelRequest(request)"
            >
              {{ t('requests.stop') }}
            </button>
          </div>
        </div>
        <UiPager v-if="!requestError && !loading" v-model="requestPage" :pages="requestPages" />
      </article>
    </div>

    <DetailDialog
      :open="detail !== null"
      :title="detail?.model_id ?? ''"
      :description="
        detail
          ? `${accountLabel(detail.account_id, detail.account_label)} · ${t(channelLabelKey(detail.channel))}`
          : ''
      "
      :copy-text="detail?.reason"
      @close="detail = null"
    >
      <template v-if="detail">
        <dl class="mb-4 grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1 text-xs">
          <dt class="text-gray-500">{{ t('cooldowns.category') }}</dt>
          <dd class="text-yellow-300">{{ categoryLabel(splitReason(detail.reason).category) }}</dd>
          <dt class="text-gray-500">{{ t('cooldowns.until') }}</dt>
          <dd class="font-mono text-gray-200">{{ formatTime(detail.until) }}</dd>
        </dl>
        <pre
          class="rounded-md border border-line bg-canvas p-3 font-mono text-xs leading-5 whitespace-pre-wrap [overflow-wrap:anywhere] text-gray-300"
          >{{ logText(splitReason(detail.reason).text) || '—' }}</pre>
        <div class="mt-4 flex items-center justify-end gap-3">
          <span v-if="detail.scope === '*'" class="text-xs text-gray-500">{{
            t('cooldowns.clearAccountHint')
          }}</span>
          <button
            type="button"
            class="shrink-0 rounded border border-line bg-raised px-3 py-1.5 text-sm text-gray-200 transition hover:bg-line disabled:opacity-50"
            :disabled="clearing"
            :aria-busy="clearing"
            @click="clearCooldown(detail)"
          >
            {{ t('cooldowns.clear') }}
          </button>
        </div>
      </template>
    </DetailDialog>

    <DetailDialog
      :open="bulkConfirm !== null"
      :title="
        bulkConfirm
          ? t(
              bulkConfirm.rows === 1
                ? 'cooldowns.clearConfirmTitleOne'
                : 'cooldowns.clearConfirmTitle',
            ).replace('{count}', String(bulkConfirm.rows))
          : ''
      "
      narrow
      @close="!bulkClearing && (bulkConfirm = null)"
    >
      <template v-if="bulkConfirm">
        <p class="leading-6 text-gray-300">
          {{
            t(
              bulkConfirm.accountWide > 0
                ? 'cooldowns.clearConfirmBodyAccountWide'
                : 'cooldowns.clearConfirmBody',
            )
              .replace('{accounts}', String(bulkConfirm.accounts))
              .replace('{accountWide}', String(bulkConfirm.accountWide))
          }}
        </p>
        <div class="mt-5 flex items-center justify-end gap-2">
          <button
            type="button"
            class="rounded border border-line bg-raised px-3 py-1.5 text-sm text-gray-300 transition hover:bg-line disabled:opacity-50"
            :disabled="bulkClearing"
            @click="bulkConfirm = null"
          >
            {{ t('common.cancel') }}
          </button>
          <button
            type="button"
            class="rounded bg-blue-600 px-3 py-1.5 text-sm font-medium text-white transition hover:bg-blue-500 disabled:opacity-50"
            :disabled="bulkClearing"
            :aria-busy="bulkClearing"
            @click="confirmBulkClear"
          >
            {{ t('cooldowns.clearConfirmAction') }}
          </button>
        </div>
      </template>
    </DetailDialog>
  </section>
</template>
