<script setup lang="ts">
import {
  computed,
  nextTick,
  onActivated,
  onBeforeUnmount,
  reactive,
  ref,
  useTemplateRef,
  watch,
} from 'vue'
import { parseAccountBindings } from '@/accountBindings'
import { api } from '@/api'
import { apiVisible, buildChatModel, hiddenModels } from '@/apiModels'
import { channelLabelKey, useI18n, type TranslationKey } from '@/i18n'
import { clearSearchOnEscape } from '@/keyboard'
import { capabilityNames, outputLimit, priceLines, tokenLimit } from '@/playground/catalog'
import type { Account, Model, ServiceConfig, UpstreamChannel } from '@/types'
import { useQueryText } from '@/url'
import AccountFilterMenu from './AccountFilterMenu.vue'
import DetailDialog from './DetailDialog.vue'
import UiIcon from './UiIcon.vue'
import UiSelect, { keepSelected } from './UiSelect.vue'
import UiSwitch from './UiSwitch.vue'

const props = defineProps<{
  models: Model[]
  loading: boolean
  error: string
  config: ServiceConfig | null
  accounts: Account[]
}>()
const emit = defineEmits<{
  saved: [config: ServiceConfig]
  notice: [message: string, type: 'success' | 'error']
}>()

const { locale, t, errorText } = useI18n()
const query = useQueryText('q')
const selectedMethod = useQueryText('method')
// visibility 是按是否在公开 API 中提供筛选：空为全部，shown 为提供，hidden 为不提供
const visibility = useQueryText('api')
const detail = ref<Model | null>(null)
const savingDetail = ref(false)
// savingShown 记录正在保存公开 API 开关的模型 ID，只禁用该行开关，不锁其余行
const savingShown = reactive(new Set<string>())
// pendingShown 保存乐观切换期间各模型在公开 API 中的目标显示状态
const pendingShown = reactive(new Map<string, boolean>())
// latestConfig 跟踪服务端最新配置，串行提交连续操作时基于上一次保存结果叠加变更
let latestConfig: ServiceConfig | null = props.config
watch(
  () => props.config,
  (value) => {
    latestConfig = value
  },
)
let configQueue: Promise<void> = Promise.resolve()

// modelChannels 与服务端一致解析 MODEL_CHANNELS 为模型到限定通道的映射：模型 ID 去掉 models/ 前缀，通道转为小写
function modelChannels(value: string): Map<string, string> {
  const channels = new Map<string, string>()
  for (const item of value.split(',')) {
    const index = item.lastIndexOf(':')
    if (index > 0)
      channels.set(
        item
          .slice(0, index)
          .trim()
          .replace(/^models\//, ''),
        item
          .slice(index + 1)
          .trim()
          .toLowerCase(),
      )
  }
  return channels
}

// channelChoices 是详情中可选的通道：全部通道与每个已启用通道
const channelChoices = computed<('' | UpstreamChannel)[]>(() => [
  '',
  ...(props.config?.upstream_channels ?? []),
])

// modelChannel 返回模型限定的通道，未限定时为空
function modelChannel(model: Model): string {
  return modelChannels(props.config?.model_channels ?? '').get(model.id) ?? ''
}

// setModelChannel 保存模型限定的通道，空值表示使用全部已启用通道
async function setModelChannel(model: Model, channel: string): Promise<void> {
  if ((latestConfig ?? props.config) === null || modelChannel(model) === channel) return
  savingDetail.value = true
  try {
    await enqueueConfigSave((base) => {
      const channels = modelChannels(base.model_channels)
      if (channel === '') channels.delete(model.id)
      else channels.set(model.id, channel)
      return { model_channels: [...channels].map(([id, value]) => `${id}:${value}`).join(',') }
    }, t('models.channelSaved'))
  } finally {
    savingDetail.value = false
  }
}

// modelAccountBindings 解析 MODEL_ACCOUNTS 为模型到可用账户 ID 的映射
function modelAccountBindings(value: string): Map<string, string[]> {
  return new Map(
    [...parseAccountBindings(value)].map(([model, ids]) => [model.replace(/^models\//, ''), ids]),
  )
}

// modelAccounts 返回模型可用的账户 ID，未绑定时为空
function modelAccounts(model: Model): string[] {
  return modelAccountBindings(props.config?.model_accounts ?? '').get(model.id) ?? []
}

// setModelAccounts 保存模型可用的账户，空列表表示可用全部账户
async function setModelAccounts(model: Model, ids: string[]): Promise<void> {
  if ((latestConfig ?? props.config) === null) return
  savingDetail.value = true
  try {
    await enqueueConfigSave((base) => {
      const bindings = modelAccountBindings(base.model_accounts)
      if (ids.length > 0) bindings.set(model.id, ids)
      else bindings.delete(model.id)
      return {
        model_accounts: [...bindings].map(([id, value]) => `${id}:${value.join('|')}`).join(','),
      }
    }, t('models.accountsSaved'))
  } finally {
    savingDetail.value = false
  }
}

// buildOff 判断模型是 -build 模型且 Build 对话模型已在设置中关闭
function buildOff(model: Model): boolean {
  return buildChatModel(model) && props.config?.build_chat_models !== true
}

// shownInApi 返回模型在公开 API 中的当前显示状态，保存期间优先显示乐观切换后的值
function shownInApi(model: Model): boolean {
  return pendingShown.get(model.id) ?? apiVisible(model, props.config)
}

// apiState 是模型在公开 API 中的状态：shown 为提供，hidden 为被隐藏；本服务调用不了的模型没有这个状态
function apiState(model: Model): 'shown' | 'hidden' | '' {
  if (model.unavailable) return ''
  return shownInApi(model) ? 'shown' : 'hidden'
}

// hiddenCount 是在公开 API 中被隐藏的模型数
const hiddenCount = computed(
  () => props.models.filter((model) => apiState(model) === 'hidden').length,
)

// setShown 乐观切换模型是否在公开 API 中提供，写入按顺序串行执行，失败时翻回并提示
async function setShown(model: Model, shown: boolean): Promise<void> {
  if ((latestConfig ?? props.config) === null || savingShown.has(model.id)) return
  pendingShown.set(model.id, shown)
  savingShown.add(model.id)
  try {
    await enqueueConfigSave(
      (base) => {
        const hidden = hiddenModels(base.hide_models)
        if (shown) hidden.delete(model.id)
        else hidden.add(model.id)
        return { hide_models: [...hidden].join(',') }
      },
      t(shown ? 'models.apiShown' : 'models.apiHidden').replace('{model}', model.id),
    )
  } finally {
    pendingShown.delete(model.id)
    savingShown.delete(model.id)
  }
}

// enqueueConfigSave 按顺序串行保存配置项并提示结果，后一次写入基于前一次返回的配置
function enqueueConfigSave(
  buildChanges: (base: ServiceConfig) => Partial<ServiceConfig>,
  savedNotice: string,
): Promise<void> {
  const task = configQueue.then(async () => {
    const base = latestConfig ?? props.config
    if (base === null) return
    try {
      const saved = await api.saveConfig({ ...base, ...buildChanges(base) })
      latestConfig = saved
      emit('saved', saved)
      emit('notice', savedNotice, 'success')
    } catch (error) {
      emit('notice', errorText(error), 'error')
    }
  })
  configQueue = task.then(
    () => undefined,
    () => undefined,
  )
  return task
}

// clearFilters 清空搜索关键词与模型筛选条件
function clearFilters(): void {
  query.value = ''
  selectedMethod.value = ''
  visibility.value = ''
}

const methods = computed(() =>
  keepSelected(
    [...new Set(props.models.flatMap((model) => model.methods))].sort((left, right) =>
      left.localeCompare(right),
    ),
    selectedMethod.value,
    '',
  ),
)

const filteredModels = computed(() => {
  const term = query.value.trim().toLowerCase()
  return props.models.filter((model) => {
    const capabilities = capabilityNames(model, t)
    const matchesQuery =
      term === '' ||
      [model.id, model.name, model.description ?? '', ...model.methods, ...capabilities].some(
        (value) => value.toLowerCase().includes(term),
      )
    const matchesMethod =
      selectedMethod.value === '' || model.methods.includes(selectedMethod.value)
    const matchesVisibility = visibility.value === '' || apiState(model) === visibility.value
    return matchesQuery && matchesMethod && matchesVisibility
  })
})

// hasFilter 表示搜索或筛选条件非空，此时直接全量展示匹配结果
const hasFilter = computed(
  () => query.value.trim() !== '' || selectedMethod.value !== '' || visibility.value !== '',
)
// rowBatch 是未筛选时首屏与滚动追加挂载的模型行数
const rowBatch = 15
const shownRows = ref(rowBatch)
const listContainer = useTemplateRef<HTMLElement>('listContainer')
let listResize: ResizeObserver | undefined
const shownModels = computed(() =>
  hasFilter.value ? filteredModels.value : filteredModels.value.slice(0, shownRows.value),
)

let fillScheduled = false
// fillList 在高视口或缩放导致首屏不足一屏时继续按批追加，直到可滚动或全部挂完
function fillList(): void {
  if (fillScheduled || hasFilter.value || shownRows.value >= filteredModels.value.length) return
  fillScheduled = true
  void nextTick(() => {
    fillScheduled = false
    const el = listContainer.value
    if (!el || hasFilter.value || shownRows.value >= filteredModels.value.length) return
    if (el.clientHeight > 0 && el.scrollHeight <= el.clientHeight + 40) {
      shownRows.value = Math.min(filteredModels.value.length, shownRows.value + rowBatch)
      fillList()
    }
  })
}

// onListScroll 在滚近列表底部时按需追加下一批模型行
function onListScroll(event: Event): void {
  if (hasFilter.value || shownRows.value >= filteredModels.value.length) return
  const el = event.currentTarget as HTMLElement
  if (el.scrollHeight - el.scrollTop - el.clientHeight < 420) {
    shownRows.value = Math.min(filteredModels.value.length, shownRows.value + rowBatch)
  }
}

watch(listContainer, (el) => {
  listResize?.disconnect()
  listResize = undefined
  if (!el) return
  listResize = new ResizeObserver(fillList)
  listResize.observe(el)
  fillList()
})
watch([query, selectedMethod, visibility], () => {
  shownRows.value = rowBatch
  fillList()
})
watch(filteredModels, fillList)
onActivated(fillList)
onBeforeUnmount(() => listResize?.disconnect())

// hiddenHelp 返回在 AI Studio 官网中隐藏的模型的说明，其他模型为 null
function hiddenHelp(model: Model): TranslationKey | null {
  if (model.methods.includes('createDecision')) return 'models.decisionHiddenHelp'
  return model.hidden ? 'models.hiddenHelp' : null
}

// unavailableLabel 与 unavailableHelp 是本服务调用不了的模型的标注与悬停说明
const unavailableLabel = {
  paid_api_key: 'models.paidKeyOnly',
  no_methods: 'models.noMethods',
} as const
const unavailableHelp = {
  paid_api_key: 'models.paidKeyOnlyHelp',
  no_methods: 'models.noMethodsHelp',
} as const

// accountRisk 判断模型是否经 Build 写代码助手回答，使用时有账户被限制的风险
function accountRisk(model: Model): boolean {
  return model.channels?.includes('assistant') ?? false
}

// optionKeys 是模型目录能力选项在界面上的名称，顺序即详情中的显示顺序
const optionKeys: [string, TranslationKey][] = [
  ['aliases', 'models.aliases'],
  ['voices', 'pg.voice'],
  ['languages', 'pg.voiceLanguage'],
  ['image_aspect_ratios', 'models.imageAspectRatios'],
  ['image_output_resolutions', 'models.imageResolutions'],
  ['video_tasks', 'pg.videoTask'],
  ['video_aspect_ratios', 'models.videoAspectRatios'],
  ['video_output_resolutions', 'models.videoResolutions'],
  ['video_duration_range', 'pg.videoDuration'],
  ['video_frame_rates', 'pg.frameRate'],
]

// videoTaskKeys 是视频任务取值的界面名称
const videoTaskKeys: Partial<Record<string, TranslationKey>> = {
  text_to_video: 'pg.videoTaskText',
  image_to_video: 'pg.videoTaskImage',
  reference_to_video: 'pg.videoTaskReference',
  edit: 'pg.videoTaskEdit',
  extend: 'pg.videoTaskExtend',
}

// optionValues 返回能力选项按界面语言显示的取值：语言代码显示为语言名，视频时长显示为秒数范围
function optionValues(name: string, values: string[]): string {
  if (name === 'languages') {
    const names = new Intl.DisplayNames([locale.value], { type: 'language' })
    return values.map((code) => names.of(code) ?? code).join(' / ')
  }
  if (name === 'video_tasks') {
    return values
      .map((value) => (videoTaskKeys[value] ? t(videoTaskKeys[value]) : value))
      .join(' / ')
  }
  if (name === 'video_duration_range') {
    const range = Object.fromEntries(values.map((value) => value.split('=')))
    const seconds = new Intl.NumberFormat(locale.value, { style: 'unit', unit: 'second' })
    return `${new Intl.NumberFormat(locale.value).format(Number(range.min))}–${seconds.format(Number(range.max))}`
  }
  return values.join(' / ')
}

// capabilityOptions 返回模型目录中有界面名称的能力选项
function capabilityOptions(model: Model): { label: string; values: string }[] {
  return optionKeys.flatMap(([name, key]) => {
    const values = model.capability_options?.[name]
    return values?.length ? [{ label: t(key), values: optionValues(name, values) }] : []
  })
}

// dateFormat 与 monthFormat 是详情中发布日期与知识截止月份的格式
const dateFormat = computed(
  () => new Intl.DateTimeFormat(locale.value, { year: 'numeric', month: 'short', day: 'numeric' }),
)
const monthFormat = computed(
  () => new Intl.DateTimeFormat(locale.value, { year: 'numeric', month: 'short' }),
)

// modelSummary 返回官网模型卡片的简介，没有简介时为与名称不同的目录描述
function modelSummary(model: Model): string {
  if (model.details?.summary) return model.details.summary
  return model.description !== model.name ? (model.description ?? '') : ''
}
</script>

<template>
  <section
    class="flex min-h-0 flex-1 flex-col overflow-auto max-md:[scrollbar-gutter:stable] md:overflow-hidden"
  >
    <header
      class="page-x flex flex-wrap items-center gap-3 border-b border-line py-4 md:overflow-hidden md:[scrollbar-gutter:stable]"
    >
      <div class="min-w-0 flex-1">
        <h2 class="text-xl font-semibold text-white">{{ t('section.models.title') }}</h2>
        <p class="mt-1 text-sm text-gray-500">{{ t('section.models.description') }}</p>
      </div>
    </header>
    <div
      class="page-x flex min-h-0 flex-1 flex-col py-4 md:overflow-hidden md:py-8 md:[scrollbar-gutter:stable]"
    >
      <div class="mb-3 flex flex-wrap items-center gap-2">
        <input
          v-model="query"
          class="min-w-0 flex-1 basis-full rounded-md border border-line bg-canvas px-3 py-1 text-sm text-white transition focus:border-blue-500 focus:outline-none sm:min-w-64 sm:basis-0"
          :placeholder="t('models.search')"
          type="search"
          @keydown.esc="
            clearSearchOnEscape($event, () => {
              query = ''
            })
          "
        />
        <UiSelect
          v-model="selectedMethod"
          :disabled="loading"
          class="rounded-md border border-line bg-canvas px-2 py-1.5 text-xs text-gray-200 focus:border-blue-500 focus:outline-none"
          :aria-label="t('models.methods')"
        >
          <option value="">{{ t('models.allMethods') }}</option>
          <option v-for="method in methods" :key="method" :value="method">{{ method }}</option>
        </UiSelect>
        <UiSelect
          v-model="visibility"
          :disabled="loading || !config"
          class="rounded-md border border-line bg-canvas px-2 py-1.5 text-xs text-gray-200 focus:border-blue-500 focus:outline-none"
          :aria-label="t('models.apiVisibility')"
        >
          <option value="">{{ t('models.apiAll') }}</option>
          <option value="shown">{{ t('models.apiShownFilter') }}</option>
          <option value="hidden">{{ t('models.apiHiddenFilter') }}</option>
        </UiSelect>
        <span class="grid shrink-0 text-xs text-gray-500 tabular-nums">
          <span class="invisible [grid-area:1/1]" aria-hidden="true"
            >{{ t('models.count').replace('{count}', '999') }} ·
            {{ t('models.hiddenCount').replace('{count}', '99') }}</span
          >
          <span class="[grid-area:1/1] text-right" :class="{ invisible: loading }"
            >{{
              t(filteredModels.length === 1 ? 'models.countOne' : 'models.count').replace(
                '{count}',
                String(filteredModels.length),
              )
            }}<template v-if="hiddenCount > 0">
              · {{ t('models.hiddenCount').replace('{count}', String(hiddenCount)) }}</template
            ></span
          >
        </span>
      </div>

      <div v-if="error" class="rounded border border-red-500/40 bg-red-500/10 p-4 text-red-300">
        {{ error }}
      </div>
      <div v-else-if="loading" class="py-12 text-center text-gray-500">
        {{ t('common.loading') }}
      </div>
      <div
        v-else-if="filteredModels.length === 0"
        class="rounded border border-line bg-panel py-10 text-center text-gray-500"
      >
        <p>{{ props.models.length === 0 ? t('models.empty') : t('models.noMatches') }}</p>
        <button
          v-if="props.models.length > 0"
          type="button"
          class="mt-4 rounded-md border border-line px-3 py-1.5 text-xs text-gray-300 hover:bg-raised"
          @click="clearFilters"
        >
          {{ t('usage.filtersClear') }}
        </button>
      </div>
      <div
        v-else
        ref="listContainer"
        class="min-h-0 flex-1 overflow-y-auto [scrollbar-gutter:stable] rounded-lg border border-line bg-panel max-md:max-h-[70vh] max-md:shrink-0 max-md:basis-auto"
        @scroll.passive="onListScroll"
      >
        <div
          class="sticky top-0 z-10 hidden items-center gap-3 border-b border-line bg-panel px-4 py-2 text-xs text-gray-500 sm:flex"
        >
          <span class="min-w-0 flex-1">{{ t('models.model') }}</span>
          <span class="w-40 shrink-0">{{ t('models.channels') }}</span>
          <span class="w-28 shrink-0 text-right">{{ t('models.context') }}</span>
          <span class="w-28 shrink-0 text-right">{{ t('models.output') }}</span>
          <span class="w-3.5 shrink-0" aria-hidden="true"></span>
          <span
            v-if="config"
            v-tooltip="t('models.apiColumnHelp')"
            class="w-8 shrink-0 text-center"
            >{{ t('models.apiColumn') }}</span
          >
        </div>
        <div
          v-for="model in shownModels"
          :key="model.id"
          class="flex w-full items-center gap-3 border-b border-line/60 pr-4 transition [contain:layout_style] hover:bg-raised"
        >
          <button
            type="button"
            class="flex min-w-0 flex-1 items-center gap-3 py-2 pl-4 text-left"
            @click="detail = model"
          >
            <div class="min-w-0 flex-1">
              <div class="flex min-w-0 items-center gap-2">
                <span v-tooltip.overflow="model.name" class="truncate text-sm text-gray-200">{{
                  model.name
                }}</span>
                <span
                  v-if="model.paid && !model.unavailable"
                  class="shrink-0 rounded border border-amber-700/60 bg-amber-900/20 px-1.5 py-0.5 text-xs font-medium text-amber-300"
                >
                  {{ t('models.paid') }}
                </span>
                <span
                  v-if="model.unavailable"
                  v-tooltip="t(unavailableHelp[model.unavailable])"
                  class="shrink-0 rounded border border-line bg-canvas px-1.5 py-0.5 text-xs font-medium text-gray-400"
                >
                  {{ t(unavailableLabel[model.unavailable]) }}
                </span>
                <span
                  v-if="hiddenHelp(model)"
                  v-tooltip="t(hiddenHelp(model)!)"
                  class="shrink-0 rounded border border-amber-700/60 bg-amber-900/20 px-1.5 py-0.5 text-xs font-medium text-amber-300"
                >
                  {{ t('models.hidden') }}
                </span>
                <span
                  v-if="accountRisk(model)"
                  v-tooltip="t('models.accountRiskHelp')"
                  class="shrink-0 rounded border border-amber-700/60 bg-amber-900/20 px-1.5 py-0.5 text-xs font-medium text-amber-300"
                >
                  {{ t('models.accountRisk') }}
                </span>
              </div>
              <code v-tooltip.overflow="model.id" class="block truncate text-xs text-blue-400">{{
                model.id
              }}</code>
            </div>
            <div class="hidden w-40 shrink-0 gap-1 sm:flex">
              <span
                v-for="channel in model.channels ?? []"
                :key="channel"
                class="rounded border border-green-900/50 bg-green-900/20 px-1.5 py-0.5 text-xs text-green-300"
              >
                {{ t(channelLabelKey(channel)) }}
              </span>
            </div>
            <span
              class="hidden w-28 shrink-0 text-right text-xs text-gray-300 tabular-nums sm:block"
            >
              {{ tokenLimit(model.input_token_limit, locale) }}
            </span>
            <span
              class="hidden w-28 shrink-0 text-right text-xs text-gray-300 tabular-nums sm:block"
            >
              {{ tokenLimit(outputLimit(model), locale) }}
            </span>
            <UiIcon name="chevronRight" :size="14" class="shrink-0 text-gray-600" />
          </button>
          <span
            v-if="config"
            v-tooltip="buildOff(model) ? t('models.buildChatModelsOff') : undefined"
            class="flex w-8 shrink-0 justify-center"
          >
            <UiSwitch
              v-if="!model.unavailable"
              :id="`model-api-${model.id}`"
              :model-value="shownInApi(model)"
              :disabled="savingShown.has(model.id) || buildOff(model)"
              :aria-label="t('models.apiSwitch').replace('{model}', model.id)"
              @update:model-value="setShown(model, $event)"
            />
          </span>
        </div>
      </div>
    </div>

    <DetailDialog
      :open="detail !== null"
      :title="detail?.name ?? ''"
      :description="detail?.id"
      :copy-text="detail?.id"
      @close="detail = null"
    >
      <div v-if="detail" class="space-y-4">
        <div
          v-if="detail.details?.alias || modelSummary(detail) || detail.details?.docs_url"
          class="space-y-1 text-xs leading-5 [overflow-wrap:anywhere]"
        >
          <p v-if="detail.details?.alias" class="text-gray-300">{{ detail.details.alias }}</p>
          <p v-if="modelSummary(detail) || detail.details?.docs_url" class="text-gray-400">
            {{ modelSummary(detail) }}
            <a
              v-if="detail.details?.docs_url"
              :href="detail.details.docs_url"
              target="_blank"
              rel="noopener noreferrer"
              class="inline-flex items-center gap-0.5 whitespace-nowrap text-blue-400 hover:text-blue-300"
              >{{ t('pg.developerDocs') }}<UiIcon name="up" :size="12"
            /></a>
          </p>
        </div>
        <p
          v-if="detail.details?.warning"
          class="flex items-start gap-2 text-xs leading-5 text-amber-200"
        >
          <UiIcon name="warning" :size="14" class="mt-0.5 shrink-0" />{{ detail.details.warning }}
        </p>
        <p
          v-if="hiddenHelp(detail)"
          class="flex items-start gap-2 text-xs leading-5 text-amber-200"
        >
          <UiIcon name="warning" :size="14" class="mt-0.5 shrink-0" />{{ t(hiddenHelp(detail)!) }}
        </p>
        <p
          v-if="accountRisk(detail)"
          class="flex items-start gap-2 text-xs leading-5 text-amber-200"
        >
          <UiIcon name="warning" :size="14" class="mt-0.5 shrink-0" />{{
            t('models.accountRiskHelp')
          }}
        </p>
        <div>
          <dl class="grid grid-cols-2 gap-3 font-mono text-xs sm:grid-cols-4">
            <div>
              <dt class="text-gray-500">{{ t('models.context') }}</dt>
              <dd class="text-gray-200">{{ tokenLimit(detail.input_token_limit, locale) }}</dd>
            </div>
            <div>
              <dt class="text-gray-500">{{ t('models.output') }}</dt>
              <dd class="text-gray-200">{{ tokenLimit(outputLimit(detail), locale) }}</dd>
            </div>
            <div v-if="detail.details?.release_date">
              <dt class="text-gray-500">{{ t('models.releaseDate') }}</dt>
              <dd class="text-gray-200">
                {{ dateFormat.format(detail.details.release_date * 1000) }}
              </dd>
            </div>
            <div v-if="detail.details?.model_card_url || detail.details?.knowledge_cutoff">
              <dt class="text-gray-500">{{ t('models.knowledgeCutoff') }}</dt>
              <dd class="text-gray-200">
                <a
                  v-if="detail.details.model_card_url"
                  :href="detail.details.model_card_url"
                  target="_blank"
                  rel="noopener noreferrer"
                  class="inline-flex items-center gap-0.5 font-sans text-blue-400 hover:text-blue-300"
                  >{{ t('pg.seeModelCard') }}<UiIcon name="up" :size="12"
                /></a>
                <template v-else-if="detail.details.knowledge_cutoff">{{
                  monthFormat.format(detail.details.knowledge_cutoff * 1000)
                }}</template>
              </dd>
            </div>
          </dl>
          <p v-if="detail.capabilities?.output_continuation" class="mt-2 text-xs text-gray-500">
            {{ t('pg.outputContinuation') }}
          </p>
        </div>
        <div v-if="detail.details?.pricing?.length">
          <span class="mb-2 block text-xs text-gray-500">{{ t('models.pricing') }}</span>
          <ul class="space-y-1 text-xs leading-5 [overflow-wrap:anywhere] text-gray-300">
            <li
              v-for="(line, index) in priceLines(detail, t)"
              :key="index"
              v-tooltip="line.tooltip"
            >
              {{ line.text }}
              <a
                v-if="line.link"
                :href="line.link"
                target="_blank"
                rel="noopener noreferrer"
                class="inline-flex items-center gap-0.5 whitespace-nowrap text-blue-400 hover:text-blue-300"
                >{{ t('pg.learnMore') }}<UiIcon name="up" :size="12"
              /></a>
            </li>
          </ul>
        </div>
        <div v-if="detail.channels?.length">
          <span id="model-channel-label" class="mb-2 block text-xs text-gray-500">{{
            t('models.channels')
          }}</span>
          <div
            v-if="config && channelChoices.length > 2 && detail.methods.includes('generateContent')"
            role="group"
            aria-labelledby="model-channel-label"
            class="flex flex-wrap gap-2"
          >
            <button
              v-for="channel in channelChoices"
              :key="channel"
              type="button"
              class="rounded px-2.5 py-1 text-xs transition disabled:opacity-50"
              :class="
                modelChannel(detail) === channel
                  ? 'bg-blue-600 text-white'
                  : 'bg-raised text-gray-400 hover:text-gray-200'
              "
              :aria-pressed="modelChannel(detail) === channel"
              :disabled="savingDetail"
              @click="setModelChannel(detail, channel)"
            >
              {{ channel === '' ? t('models.channelAll') : t(channelLabelKey(channel)) }}
            </button>
          </div>
          <div v-else class="flex flex-wrap gap-2">
            <span
              v-for="channel in detail.channels"
              :key="channel"
              class="rounded border border-green-900/50 bg-green-900/20 px-2 py-1 text-xs text-green-300"
            >
              {{ t(channelLabelKey(channel)) }}
            </span>
          </div>
        </div>
        <div
          v-if="
            config &&
            !detail.unavailable &&
            (accounts.length > 1 || modelAccounts(detail).length > 0)
          "
        >
          <span class="mb-2 block text-xs text-gray-500">{{ t('models.accounts') }}</span>
          <AccountFilterMenu
            :accounts="accounts"
            :selected="modelAccounts(detail)"
            :disabled="savingDetail"
            @change="setModelAccounts(detail!, $event)"
          />
          <p class="mt-1.5 text-xs text-gray-500">{{ t('models.accountsHelp') }}</p>
        </div>
        <div>
          <span class="mb-2 block text-xs text-gray-500">{{ t('models.methods') }}</span>
          <div class="flex flex-wrap gap-2">
            <span
              v-for="method in detail.methods"
              :key="method"
              class="rounded border border-blue-900/50 bg-blue-900/20 px-2 py-1 font-mono text-xs text-blue-300"
            >
              {{ method }}
            </span>
            <span v-if="detail.methods.length === 0" class="text-xs text-gray-500">{{
              t('models.noMethodsHelp')
            }}</span>
          </div>
        </div>
        <div>
          <span class="mb-2 block text-xs text-gray-500">{{ t('models.capabilities') }}</span>
          <div class="flex flex-wrap gap-2">
            <span
              v-for="capability in capabilityNames(detail, t)"
              :key="capability"
              class="rounded border border-line bg-canvas px-2 py-1 text-xs text-gray-300"
            >
              {{ capability }}
            </span>
            <span v-if="capabilityNames(detail, t).length === 0" class="text-gray-600">—</span>
          </div>
          <dl v-if="capabilityOptions(detail).length" class="mt-3 space-y-1 text-xs">
            <div
              v-for="option in capabilityOptions(detail)"
              :key="option.label"
              class="[overflow-wrap:anywhere]"
            >
              <dt class="inline text-gray-500">{{ option.label }}:</dt>
              <dd class="ml-1 inline text-gray-400">{{ option.values }}</dd>
            </div>
          </dl>
        </div>
      </div>
    </DetailDialog>
  </section>
</template>
