<script setup lang="ts">
import {
  computed,
  nextTick,
  onActivated,
  onDeactivated,
  onMounted,
  onUnmounted,
  reactive,
  ref,
  useTemplateRef,
  watch,
} from 'vue'
import { useRouter } from 'vue-router'
import { parseAccountBindings } from '@/accountBindings'
import { api } from '@/api'
import { maskKey, splitKeys } from '@/apikey'
import { useConsole } from '@/console'
import { desktopPlatform, keepPage, sendDesktop } from '@/desktop'
import { channelLabelKey, useI18n, type TranslationKey } from '@/i18n'
import type { IconName } from '@/icons'
import { useHorizontalNavFade, useRevealCurrent } from '@/navScroll'
import type { Account, FirstEventLatency, Model, ServiceConfig, UpstreamChannel } from '@/types'
import { useQueryParam } from '@/url'
import { SliderRange, SliderRoot, SliderThumb, SliderTrack } from 'reka-ui'
import AccountFilterMenu from './AccountFilterMenu.vue'
import AccountOrderList from './AccountOrderList.vue'
import ApiKeyInput from './ApiKeyInput.vue'
import CamoufoxSource from './CamoufoxSource.vue'
import DetailDialog from './DetailDialog.vue'
import DurationInput from './DurationInput.vue'
import ModelAccountRows from './ModelAccountRows.vue'
import ModelGroupRows from './ModelGroupRows.vue'
import PairRows from './PairRows.vue'
import PathList from './PathList.vue'
import ProxyPoolPanel from './ProxyPoolPanel.vue'
import SettingRow from './SettingRow.vue'
import UiIcon from './UiIcon.vue'
import UiSelect from './UiSelect.vue'
import UiSwitch from './UiSwitch.vue'
import FilterMenu from './FilterMenu.vue'

const props = defineProps<{
  config: ServiceConfig | null
  accounts: Account[]
  models: Model[]
  loading: boolean
  error: string
}>()

const emit = defineEmits<{
  saved: [config: ServiceConfig]
  notice: [message: string, tone: 'success' | 'error']
}>()

const { t, locale, errorText } = useI18n()
const saving = ref(false)
const revealKey = ref(false)
const adminPassword = ref('')
const adminPasswordError = ref('')
const adminPasswordInput = useTemplateRef<HTMLInputElement>('adminPasswordInput')
// form 是编辑中的配置，读到 props.config 后由 resetForm 填入，表单只在读到配置后显示
const form = reactive({} as ServiceConfig)

type SectionID =
  | 'service'
  | 'capacity'
  | 'runtime'
  | 'models'
  | 'sillytavern'
  | 'network'
  | 'security'
  | 'advanced'

const sections: {
  id: SectionID
  label: TranslationKey
  icon: IconName
  fields: (keyof ServiceConfig)[]
}[] = [
  {
    id: 'service',
    label: 'settings.section.service',
    icon: 'service',
    fields: [
      'auto_start',
      'hide_dock_icon',
      'listen_addr',
      'preview_listen_addr',
      'proxy_api_key',
      'api_key_accounts',
      'auth_states',
      'media_output',
      'media_base_url',
      'file_sharing',
      'file_sharing_uploads',
      'file_sharing_videos',
    ],
  },
  {
    id: 'capacity',
    label: 'settings.section.capacity',
    icon: 'capacity',
    fields: [
      'warm_worker_limit',
      'max_active_workers',
      'warm_startup_concurrency',
      'per_account_concurrency',
      'routing_strategy',
      'account_order',
      'max_account_switches',
      'max_quota_switches',
      'max_high_demand_switches',
      'account_switch_interval',
    ],
  },
  {
    id: 'runtime',
    label: 'settings.section.runtime',
    icon: 'channel',
    fields: [
      'waa_backend',
      'upstream_channels',
      'build_native_nonstream',
      'build_chat_models',
      'build_chat_protocol',
      'build_chat_accounts',
      'generate_content_accounts',
      'init_timeout',
      'request_timeout',
      'first_event_timeout',
      'first_event_hedge',
      'first_event_hedge_models',
      'neon_hedge_enabled',
      'neon_hedge_seconds',
    ],
  },
  {
    id: 'models',
    label: 'settings.section.models',
    icon: 'boxes',
    fields: [
      'model_mapping',
      'model_groups',
      'model_channels',
      'model_accounts',
      'nonstream_keepalive',
      'fake_stream',
      'output_continuation_step',
      'youtube_links',
      'search_model_aliases',
      'discover_hidden_models',
      'google_search',
      'continuation_rewrite',
      'continuation_prompt',
      'strip_thought_signatures',
    ],
  },
  {
    id: 'sillytavern',
    label: 'settings.section.sillytavern',
    icon: 'playground',
    fields: ['sillytavern_api_keys', 'reply_tool', 'thinking_guard', 'user_message_rewrite'],
  },
  {
    id: 'network',
    label: 'settings.section.network',
    icon: 'network',
    fields: ['proxy'],
  },
  {
    id: 'security',
    label: 'settings.section.security',
    icon: 'security',
    fields: [
      'admin_auth_enabled',
      'admin_username',
      'request_body_log',
      'log_file',
      'log_max_total_mb',
    ],
  },
  {
    id: 'advanced',
    label: 'settings.section.advanced',
    icon: 'settings',
    fields: ['camoufox_headed', 'camoufox_browser_mode', 'camoufox_path', 'camoufox_version'],
  },
]
const section = useQueryParam<SectionID>(
  'section',
  sections.map((item) => item.id),
  'service',
)
const current = computed(() => sections.find((item) => item.id === section.value)!)

const upstreamChannelOptions: UpstreamChannel[] = ['playground', 'build']
const waaBackendOptions: { value: ServiceConfig['waa_backend']; label: TranslationKey }[] = [
  { value: 'camoufox', label: 'settings.waaBackendCamoufox' },
  { value: 'spidermonkey', label: 'settings.waaBackendSpiderMonkey' },
]
const camoufoxBrowserModeOptions: {
  value: ServiceConfig['camoufox_browser_mode']
  label: TranslationKey
}[] = [
  { value: 'isolated', label: 'settings.camoufoxBrowserModeIsolated' },
  { value: 'shared', label: 'settings.camoufoxBrowserModeShared' },
]
// fileSharingKinds 是文件分享链接打开后出现的各类文件：上传的文件与生成的视频，各自决定没有指定 share 的请求是否分享，example 是结果里多出的字段
const fileSharingKinds: {
  field: 'file_sharing_uploads' | 'file_sharing_videos'
  label: TranslationKey
  example: string
}[] = [
  {
    field: 'file_sharing_uploads',
    label: 'settings.fileSharingUploads',
    example: '"drive_link": "https://drive.google.com/file/d/1AbC…/preview"',
  },
  {
    field: 'file_sharing_videos',
    label: 'settings.fileSharingVideos',
    example:
      '"status": "completed",\n"drive_link": "https://drive.google.com/file/d/1XyZ…/preview"',
  },
]
const userMessageRewriteOptions: {
  value: ServiceConfig['user_message_rewrite']
  label: TranslationKey
  preview: TranslationKey
}[] = [
  {
    value: 'off',
    label: 'settings.userMessageRewriteOff',
    preview: 'settings.userMessageRewritePreviewOff',
  },
  {
    value: 'traditional',
    label: 'settings.userMessageRewriteTraditional',
    preview: 'settings.userMessageRewritePreviewTraditional',
  },
  {
    value: 'martian',
    label: 'settings.userMessageRewriteMartian',
    preview: 'settings.userMessageRewritePreviewMartian',
  },
]
const userMessageRewritePreview = computed(() => {
  const matched = userMessageRewriteOptions.find(
    (option) => option.value === form.user_message_rewrite,
  )
  return t((matched ?? userMessageRewriteOptions[0]!).preview)
})
const inputClass =
  'w-full rounded-md border border-line bg-canvas px-3 py-2 text-sm text-white transition focus:border-blue-500 focus:outline-none'

const capacityItems: {
  field:
    | 'warm_worker_limit'
    | 'max_active_workers'
    | 'warm_startup_concurrency'
    | 'per_account_concurrency'
  label: TranslationKey
}[] = [
  { field: 'warm_worker_limit', label: 'settings.warmWorkerLimit' },
  { field: 'max_active_workers', label: 'settings.maxActiveWorkers' },
  { field: 'warm_startup_concurrency', label: 'settings.warmStartupConcurrency' },
  { field: 'per_account_concurrency', label: 'settings.perAccountConcurrency' },
]

const capacityLocked = computed(() => {
  const keys = capacityItems
    .map((item) => environmentKey(item.field))
    .filter((key) => key !== undefined)
  return keys.length > 0 ? keys.join(', ') : undefined
})

// previewFallback 表示保存的预览地址已在本次启动生效，但端口不可用、预览服务改用了空闲端口
const previewFallback = computed(
  () =>
    props.config !== null &&
    !props.config.management_restart_required &&
    form.preview_listen_addr === props.config.preview_listen_addr &&
    props.config.preview_listen_addr !== props.config.active_preview_listen_addr,
)

// finiteNumber 返回有效数字，输入框清空变成空串或 NaN 时沿用 fallback
function finiteNumber(value: unknown, fallback: number): number {
  return typeof value === 'number' && Number.isFinite(value) ? value : fallback
}

const effectiveWarmWorkerLimit = computed(() =>
  finiteNumber(form.warm_worker_limit, props.config?.warm_worker_limit ?? 0),
)
const effectiveMaxActiveWorkers = computed(() =>
  finiteNumber(form.max_active_workers, props.config?.max_active_workers ?? 1),
)
const effectiveWarmStartupConcurrency = computed(() =>
  finiteNumber(form.warm_startup_concurrency, props.config?.warm_startup_concurrency ?? 1),
)
const effectivePerAccountConcurrency = computed(() =>
  finiteNumber(form.per_account_concurrency, props.config?.per_account_concurrency ?? 1),
)

// capacityLimit 为 Worker 滑块上限，至少取 20（Camoufox）或 40（SpiderMonkey），即各后端默认峰值的两倍
// 账户数或已填峰值更高时随其放大
const capacityLimit = computed(() =>
  Math.max(
    form.waa_backend === 'camoufox' ? 20 : 40,
    props.accounts.length,
    effectiveMaxActiveWorkers.value,
  ),
)

function setWorkerRange(range: number[] | undefined): void {
  if (range === undefined) return
  const [warm, peak] = range as [number, number]
  form.max_active_workers = Math.max(1, peak)
  form.warm_worker_limit = Math.max(0, Math.min(warm, form.max_active_workers))
}

// capacitySummary 是当前容量下最多同时处理的请求数：运行的 Worker 数不超过账户数
const capacitySummary = computed(() =>
  t(props.accounts.length === 1 ? 'settings.capacitySummaryOne' : 'settings.capacitySummary')
    .replace(
      '{requests}',
      String(
        Math.min(
          effectiveMaxActiveWorkers.value,
          props.accounts.length || effectiveMaxActiveWorkers.value,
        ) * effectivePerAccountConcurrency.value,
      ),
    )
    .replace('{accounts}', String(props.accounts.length)),
)

const changedFields = computed(() => {
  const saved = props.config
  if (saved === null) return new Set<keyof ServiceConfig>()
  const fields = sections.flatMap((item) => item.fields)
  return new Set(
    fields.filter((field) => JSON.stringify(form[field]) !== JSON.stringify(saved[field])),
  )
})
const changedCount = computed(() => changedFields.value.size + (adminPassword.value ? 1 : 0))
const formEl = ref<HTMLFormElement>()
const contentEl = ref<HTMLElement>()
const sectionNav = useTemplateRef<HTMLElement>('sectionNav')
const navFadeRight = useHorizontalNavFade(sectionNav)
useRevealCurrent(sectionNav, section)
// contentFits 表示内容列不加底部留白时放得下滚动区域，放得下时不留底部留白
const contentFits = ref(true)

function measureFit(): void {
  const padding = parseFloat(getComputedStyle(contentEl.value!).paddingBottom)
  contentFits.value = formEl.value!.scrollHeight - padding <= formEl.value!.clientHeight
}

watch(contentEl, (content, _, onCleanup) => {
  if (!content) return
  const observer = new ResizeObserver(measureFit)
  observer.observe(formEl.value!)
  observer.observe(content)
  onCleanup(() => observer.disconnect())
})

function sectionChanged(item: (typeof sections)[number]): boolean {
  if (item.id === 'security' && adminPassword.value) return true
  return item.fields.some((field) => changedFields.value.has(field))
}

// toggleUpstreamChannel 切换通道并保持配置顺序
function toggleUpstreamChannel(channel: UpstreamChannel, enabled: boolean): void {
  const selected = new Set(form.upstream_channels)
  if (enabled) selected.add(channel)
  else selected.delete(channel)
  form.upstream_channels = upstreamChannelOptions.filter((option) => selected.has(option))
}

// latencies 是各模型与通道近期原请求首事件等待的 p95
const latencies = ref<FirstEventLatency[]>([])
const busiest = computed(() =>
  latencies.value.reduce<FirstEventLatency | undefined>(
    (best, item) => (best === undefined || item.samples > best.samples ? item : best),
    undefined,
  ),
)
const suggestedSeconds = computed(() =>
  busiest.value === undefined ? 60 : Math.max(1, Math.ceil(busiest.value.p95_ms / 1000)),
)
const hedgeMode = computed({
  get: () =>
    form.first_event_hedge === 'off' || form.first_event_hedge === 'auto'
      ? form.first_event_hedge
      : 'custom',
  set: (mode: string) => {
    form.first_event_hedge = mode === 'custom' ? String(suggestedSeconds.value) : mode
  },
})

const firstEventTimeoutMode = computed({
  get: () => (form.first_event_timeout === 'off' ? 'off' : 'custom'),
  set: (mode: string) => {
    form.first_event_timeout = mode === 'custom' ? '120' : 'off'
  },
})

const quotaSwitchesMode = computed({
  get: () => (form.max_quota_switches === 'off' ? 'off' : 'custom'),
  set: (mode: string) => {
    form.max_quota_switches = mode === 'custom' ? '1' : 'off'
  },
})

// continuationStepPresets 是长输出每轮上限的预设值，32768 与官网相同
const continuationStepPresets = [32768, 65536, 128000, 1048576]
// continuationStepEditing 为真时这一行显示数字输入框，否则显示预设下拉
const continuationStepEditing = ref(false)
const continuationStepInput = useTemplateRef<HTMLInputElement>('continuationStepInput')
// continuationStepOptions 是下拉中的取值：预设，当前值不是预设时另列当前值
const continuationStepOptions = computed(() =>
  continuationStepPresets.includes(form.output_continuation_step)
    ? continuationStepPresets
    : [...continuationStepPresets, form.output_continuation_step],
)
const continuationStepMode = computed({
  get: () => String(form.output_continuation_step),
  set: (mode: string) => {
    if (mode !== 'custom') {
      form.output_continuation_step = Number(mode)
      return
    }
    continuationStepEditing.value = true
    void nextTick(() => continuationStepInput.value?.select())
  },
})

const highDemandSwitchesMode = computed({
  get: () => (form.max_high_demand_switches === 'shared' ? 'shared' : 'custom'),
  set: (mode: string) => {
    form.max_high_demand_switches = mode === 'custom' ? '0' : 'shared'
  },
})

const switchIntervalMode = computed({
  get: () => (form.account_switch_interval === 'off' ? 'off' : 'custom'),
  set: (mode: string) => {
    form.account_switch_interval = mode === 'custom' ? '5' : 'off'
  },
})

const firstEventTimeoutHedgeWarning = computed(() => {
  if (firstEventTimeoutMode.value !== 'custom' || hedgeMode.value !== 'custom') return false
  const timeout = Number(form.first_event_timeout)
  const hedge = Number(form.first_event_hedge)
  return (
    Number.isFinite(timeout) &&
    timeout > 0 &&
    Number.isFinite(hedge) &&
    hedge > 0 &&
    timeout <= hedge
  )
})

const adaptiveRouting = computed(() => form.routing_strategy === 'neon-adaptive')
const hedgeDescription = computed(() => {
  const description = t('settings.firstEventHedgeHelp')
  if (hedgeMode.value !== 'auto') return description
  const hint = t(
    adaptiveRouting.value && form.neon_hedge_enabled
      ? 'settings.neonHedgeHint'
      : 'settings.firstEventHedgeAutoHint',
  )
  return [description, hint].join(' ')
})

const hedgeHint = computed(() => {
  const item = busiest.value
  if (hedgeMode.value !== 'custom' || item === undefined) return ''
  return t('settings.firstEventHedgeCustomHint')
    .replace('{model}', item.model)
    .replace(
      '{seconds}',
      new Intl.NumberFormat(locale.value, { maximumFractionDigits: 1 }).format(item.p95_ms / 1000),
    )
})

// environmentKey 返回决定该字段的进程环境变量名，字段不由环境变量决定时为 undefined
function environmentKey(field: keyof ServiceConfig): string | undefined {
  const key = field === 'auth_states' ? 'AISTUDIO_AUTH_STATES' : field.toUpperCase()
  return props.config?.environment.includes(key) ? key : undefined
}

const apiKeyList = computed(() => splitKeys(form.proxy_api_key ?? ''))

// writeKeyAccounts 按 API key 的顺序写回 api_key_accounts，去掉已不在 key 列表中的绑定
function writeKeyAccounts(bindings: Map<string, string[]>): void {
  form.api_key_accounts = apiKeyList.value
    .filter((key) => bindings.has(key))
    .map((key) => `${key}:${bindings.get(key)!.join('|')}`)
    .join(',')
}

const keyBindings = computed(() => parseAccountBindings(form.api_key_accounts ?? ''))

function keyAccountsText(key: string): string {
  return (keyBindings.value.get(key) ?? [])
    .map((id) => props.accounts.find((account) => account.id === id)?.label ?? id)
    .join(', ')
}

function setKeyAccounts(key: string, ids: string[]): void {
  const bindings = new Map(keyBindings.value)
  if (ids.length > 0) bindings.set(key, ids)
  else bindings.delete(key)
  writeKeyAccounts(bindings)
}

async function focusKeyInput(): Promise<void> {
  section.value = 'service'
  await nextTick()
  const input = document.getElementById('setting-api-key')
  input?.scrollIntoView({ block: 'center' })
  input?.focus({ preventScroll: true })
}

// sillyTavernKeys 是 For SillyTavern 各项生效的 API key，只保留仍在密钥列表中的 key，为空时对全部 key 生效
const sillyTavernKeys = computed(() =>
  splitKeys(form.sillytavern_api_keys ?? '').filter((key) => apiKeyList.value.includes(key)),
)

const sillyTavernKeysLabel = computed(() => {
  const first = sillyTavernKeys.value[0]
  if (first === undefined) return t('settings.sillyTavernKeysAll')
  return revealKey.value ? first : maskKey(first)
})

// migratedAccounts 是模型目录中有模型被 Google 迁移到任务接口的账户
const migratedAccounts = computed(() =>
  props.accounts.filter((account) => (account.migrated_models?.length ?? 0) > 0),
)

const buildChatAccounts = computed(() =>
  (form.build_chat_accounts ?? '')
    .split(',')
    .map((id) => id.trim())
    .filter((id) => props.accounts.some((account) => account.id === id)),
)

const generateContentAccounts = computed(() =>
  (form.generate_content_accounts ?? '')
    .split(',')
    .map((id) => id.trim())
    .filter(Boolean),
)

const accountsMigratedFirst = computed(() => [
  ...migratedAccounts.value,
  ...props.accounts.filter((account) => !migratedAccounts.value.includes(account)),
])

function migratedMark(id: string): { text: string; tip: string } | undefined {
  const models = props.accounts.find((account) => account.id === id)?.migrated_models ?? []
  if (models.length === 0) return undefined
  return {
    text: t('settings.migratedTag'),
    tip: t('settings.migratedTagHelp').replace('{models}', models.join(', ')),
  }
}

const unselectedMigrated = computed(() =>
  migratedAccounts.value.filter((account) => !generateContentAccounts.value.includes(account.id)),
)

function selectMigrated(): void {
  form.generate_content_accounts = [
    ...generateContentAccounts.value,
    ...unselectedMigrated.value.map((account) => account.id),
  ].join(',')
}

const modelIDs = computed(() => props.models.map((model) => model.id))

const modelOptions = computed(() => modelIDs.value.map((id) => ({ value: id, label: id })))

const channelOptions = computed(() =>
  upstreamChannelOptions.map((channel) => ({ value: channel, label: t(channelLabelKey(channel)) })),
)

const hedgeModels = computed(() =>
  (form.first_event_hedge_models ?? '')
    .split(',')
    .map((id) => id.trim())
    .filter(Boolean),
)

const neonHedgeNote = computed(() => {
  if (hedgeMode.value === 'off') return t('settings.neonGlobalOff')
  if (hedgeModels.value.length && !hedgeModels.value.includes('gemini-4-neon'))
    return t('settings.neonExcluded')
  if (!form.neon_hedge_enabled) return t('settings.neonDisabled')
  if (hedgeMode.value === 'custom')
    return t('settings.neonManual').replace('{seconds}', form.first_event_hedge)
  if (!adaptiveRouting.value) return t('settings.neonStandard')
  return ''
})
const neonDelayInvalid = computed(
  () =>
    !Number.isInteger(form.neon_hedge_seconds) ||
    form.neon_hedge_seconds < 1 ||
    form.neon_hedge_seconds > 86400,
)

const hedgeModelsLabel = computed(() => {
  if (hedgeModels.value.length === 0) return t('settings.hedgeModelsNone')
  return hedgeModels.value.length === 1 ? hedgeModels.value[0]! : t('settings.hedgeModelsSome')
})

watch(apiKeyList, () => {
  if (form.api_key_accounts !== undefined)
    writeKeyAccounts(parseAccountBindings(form.api_key_accounts))
  if (form.sillytavern_api_keys !== undefined)
    form.sillytavern_api_keys = sillyTavernKeys.value.join(',')
})

const {
  status,
  serviceState,
  floatBottomOffset,
  settingsUnsaved,
  registerSettingsDiscard,
  requestUnsavedLeave,
} = useConsole()
// unsavedBar 是底部的未保存修改栏，显示期间把右下浮层栈抬到它上方
const unsavedBar = useTemplateRef<HTMLElement>('unsavedBar')
const panelActive = ref(true)
// syncFloatOffset 按未保存栏的实际高度计算浮层栈底距（底边 16 px 加间距 12 px）
function syncFloatOffset(): void {
  const el = unsavedBar.value
  if (!panelActive.value || el === null) {
    floatBottomOffset.value = 0
    return
  }
  const height = Math.ceil(el.getBoundingClientRect().height)
  floatBottomOffset.value = height > 0 ? height + 28 : 0
}
const unsavedBarResize = new ResizeObserver(syncFloatOffset)
watch(
  [unsavedBar, panelActive],
  ([el, active]) => {
    unsavedBarResize.disconnect()
    if (active && el !== null) unsavedBarResize.observe(el)
    syncFloatOffset()
  },
  { flush: 'post', immediate: true },
)
onActivated(() => (panelActive.value = true))
onDeactivated(() => (panelActive.value = false))
// restartPending 表示已保存的 WAA 后端或账户状态目录要在生成服务重启后生效，生成服务停止后清除
const restartPending = ref(false)
watch(
  () => props.config,
  (config) => (restartPending.value = config?.service_restart_required === true),
  { immediate: true },
)
watch(serviceState, (state) => {
  if (state === 'stopping' || state === 'stopped') restartPending.value = false
})
const restartDialog = ref(false)
const restarting = ref(false)
const activeRequests = computed(() => status.value?.active_requests ?? 0)
const restartImpact = computed(() => {
  if (activeRequests.value === 0) return t('settings.restartNoRequests')
  return t(
    activeRequests.value === 1 ? 'settings.restartInterruptsOne' : 'settings.restartInterrupts',
  ).replace('{count}', String(activeRequests.value))
})

// restartService 以已保存的配置重启生成服务，进行中的请求随之中断
async function restartService(): Promise<void> {
  restartDialog.value = false
  restarting.value = true
  try {
    status.value = await api.restartService()
    if (status.value.state === 'RUNNING') emit('notice', t('settings.serviceRestarted'), 'success')
    else
      emit(
        'notice',
        t('settings.serviceRestartState').replace(
          '{state}',
          t(status.value.state === 'LAUNCHING' ? 'state.launching' : 'state.stopped'),
        ),
        'error',
      )
  } catch (error) {
    emit('notice', errorText(error), 'error')
  } finally {
    restarting.value = false
  }
}

const editableFields = new Set<keyof ServiceConfig>(sections.flatMap((item) => item.fields))

// camoufoxSaved 表示 Camoufox 来源与已保存的配置相同，此时后端给的提醒对应页面上显示的选择
const camoufoxSaved = computed(
  () =>
    form.camoufox_path === props.config?.camoufox_path &&
    form.camoufox_version === props.config?.camoufox_version,
)

// camoufoxWarning 与 camoufoxFeatures 是所选 Camoufox 与内置版本不一致的提醒与不可用的功能，与内置相同时为空
const camoufoxWarning = computed(() =>
  camoufoxSaved.value ? (props.config?.camoufox_version_warning ?? '') : '',
)
const camoufoxFeatures = computed(() =>
  camoufoxSaved.value ? (props.config?.camoufox_unavailable_features ?? []) : [],
)

// sharedUnavailable 表示所选 Camoufox 不支持共用浏览器方式而该行选了共用
const sharedUnavailable = computed(
  () =>
    form.camoufox_browser_mode === 'shared' &&
    camoufoxFeatures.value.some((item) => item.startsWith('共用浏览器方式')),
)

function resetForm(config: ServiceConfig): void {
  Object.assign(form, JSON.parse(JSON.stringify(config)) as ServiceConfig)
  adminPassword.value = ''
  adminPasswordError.value = ''
}

// syncConfig 在外部保存配置（如模型目录切换开关）时只同步用户未改动的字段，保留未保存修改
function syncConfig(next: ServiceConfig, previous: ServiceConfig | null | undefined): void {
  if (previous === null || previous === undefined) {
    resetForm(next)
    return
  }
  const cloned = JSON.parse(JSON.stringify(next)) as ServiceConfig
  for (const key of Object.keys(cloned) as (keyof ServiceConfig)[]) {
    if (editableFields.has(key) && JSON.stringify(form[key]) !== JSON.stringify(previous[key])) {
      continue
    }
    ;(form as Record<string, unknown>)[key] = cloned[key]
  }
}

watch(
  () => props.config,
  (next, previous) => {
    if (next !== null) syncConfig(next, previous)
  },
  { immediate: true },
)

watch(changedCount, (count) => (settingsUnsaved.value = count > 0), { immediate: true })
watch([() => form.admin_auth_enabled, adminPassword], () => {
  if (!form.admin_auth_enabled || adminPassword.value.trim() !== '') adminPasswordError.value = ''
})

function warnUnsaved(event: BeforeUnloadEvent): void {
  if (changedCount.value > 0) event.preventDefault()
}

// releasePage 撤销关闭桌面窗口时为未保存修改保留页面的登记
const releasePage = keepPage(() => changedCount.value > 0)

const router = useRouter()
let allowLeave = false

registerSettingsDiscard(() => {
  if (props.config !== null) resetForm(props.config)
})

// removeLeaveGuard 撤销离开管理端时对未保存修改的确认，拦截后由站内对话框询问
const removeLeaveGuard = router.beforeEach((to) => {
  if (allowLeave || to.name === 'console' || to.path === '/login' || changedCount.value === 0)
    return true
  const target = to.fullPath
  requestUnsavedLeave(() => {
    allowLeave = true
    void router.push(target).finally(() => {
      allowLeave = false
    })
  })
  return false
})

onMounted(() => {
  window.addEventListener('beforeunload', warnUnsaved)
  void api
    .firstEventLatency()
    .then((items) => {
      latencies.value = items
    })
    .catch(() => undefined)
})
onUnmounted(() => {
  window.removeEventListener('beforeunload', warnUnsaved)
  unsavedBarResize.disconnect()
  floatBottomOffset.value = 0
  settingsUnsaved.value = false
  registerSettingsDiscard(null)
  releasePage()
  removeLeaveGuard()
})

async function saveConfig(): Promise<void> {
  if (neonDelayInvalid.value) {
    section.value = 'runtime'
    await nextTick()
    formEl.value?.querySelector<HTMLInputElement>('#setting-neon-hedge-seconds')?.focus()
    return
  }
  if (form.admin_auth_enabled && !form.admin_password_set && adminPassword.value.trim() === '') {
    adminPasswordError.value = t('settings.adminPasswordRequired')
    section.value = 'security'
    await nextTick()
    adminPasswordInput.value?.focus()
    return
  }
  adminPasswordError.value = ''
  saving.value = true
  const restartFields =
    changedFields.value.has('waa_backend') || changedFields.value.has('auth_states')
  const sessionFields =
    changedFields.value.has('admin_auth_enabled') ||
    changedFields.value.has('admin_username') ||
    adminPassword.value !== ''
  try {
    const saved = await api.saveConfig({
      ...form,
      max_active_workers: effectiveMaxActiveWorkers.value,
      warm_worker_limit: Math.min(effectiveWarmWorkerLimit.value, effectiveMaxActiveWorkers.value),
      warm_startup_concurrency: Math.min(
        effectiveWarmStartupConcurrency.value,
        effectiveMaxActiveWorkers.value,
      ),
      per_account_concurrency: effectivePerAccountConcurrency.value,
      ...(adminPassword.value ? { admin_password: adminPassword.value } : {}),
    })
    resetForm(saved)
    emit('saved', saved)
    if (desktopPlatform === 'darwin') sendDesktop(`dock:${saved.hide_dock_icon ? 'hide' : 'show'}`)
    if (sessionFields) window.dispatchEvent(new Event('admin-session-changed'))
    emit(
      'notice',
      t(saved.management_restart_required ? 'settings.savedManagement' : 'settings.saved'),
      'success',
    )
    if (restartFields && saved.service_restart_required) restartDialog.value = true
  } catch (error) {
    emit('notice', errorText(error), 'error')
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <section class="flex min-h-0 flex-1 flex-col">
    <header class="page-x overflow-hidden border-b border-line py-4 [scrollbar-gutter:stable]">
      <h2 class="text-xl font-semibold text-white">{{ t('section.settings.title') }}</h2>
      <p class="mt-1 text-sm text-gray-500">{{ t('section.settings.description') }}</p>
    </header>

    <div v-if="error" class="page-x overflow-hidden py-4 [scrollbar-gutter:stable] md:py-8">
      <div class="rounded-md border border-red-500/40 bg-red-500/10 p-4 text-red-300">
        {{ error }}
      </div>
    </div>
    <div v-else-if="loading || config === null" class="py-16 text-center text-gray-500">
      <UiIcon name="spinner" :size="18" class="mx-auto mb-2" />
      {{ t('common.loading') }}
    </div>
    <form
      v-else
      ref="formEl"
      class="min-h-0 flex-1 overflow-auto [scrollbar-gutter:stable]"
      novalidate
      @submit.prevent="saveConfig"
    >
      <div class="page-x flex flex-col @max-3xl:px-0 @3xl:flex-row">
        <div
          class="sticky top-0 z-10 shrink-0 border-b border-line bg-canvas @3xl:w-56 @3xl:self-start @3xl:border-b-0"
        >
          <nav
            ref="sectionNav"
            class="nav-scroll-x flex gap-1 overflow-x-auto px-4 py-2 @3xl:flex-col @3xl:px-0 @3xl:py-8"
            :class="{ 'nav-fade-right': navFadeRight }"
            :aria-label="t('section.settings.title')"
          >
            <button
              v-for="item in sections"
              :key="item.id"
              type="button"
              class="relative flex shrink-0 items-center gap-2 rounded-md px-3 py-2 text-left text-sm whitespace-nowrap transition-colors @3xl:whitespace-normal"
              :class="
                section === item.id
                  ? 'bg-raised text-white'
                  : 'text-gray-400 hover:bg-raised/60 hover:text-gray-200'
              "
              :aria-current="section === item.id ? 'page' : undefined"
              @click="section = item.id"
            >
              <UiIcon :name="item.icon" :size="15" />
              <span class="flex-1">{{ t(item.label) }}</span>
              <span
                v-if="sectionChanged(item)"
                v-tooltip="t('settings.unsavedSection')"
                class="h-1.5 w-1.5 rounded-full bg-gray-400"
                ><span class="sr-only">{{ t('settings.unsavedSection') }}</span></span
              >
            </button>
          </nav>
        </div>

        <div
          ref="contentEl"
          class="min-w-0 flex-1 px-4 pt-4 @3xl:pt-8 @3xl:pr-0 @3xl:pl-8"
          :class="changedCount > 0 ? 'pb-28' : contentFits ? '' : 'pb-8'"
        >
          <div
            v-if="restartPending"
            role="status"
            class="mb-3 flex flex-wrap items-center gap-x-4 gap-y-2 rounded-md border border-blue-500/30 bg-blue-500/10 px-4 py-2.5 text-sm text-blue-200"
          >
            <p class="min-w-0 flex-1">
              {{ t('settings.pendingService') }}
              <span class="text-blue-300/80">{{ restartImpact }}</span>
            </p>
            <button
              type="button"
              class="flex shrink-0 items-center gap-1.5 rounded border border-blue-500/40 px-3 py-1 text-xs font-medium text-blue-100 transition hover:bg-blue-500/20 disabled:opacity-50"
              :disabled="restarting"
              @click="restartService"
            >
              <UiIcon v-if="restarting" name="spinner" :size="13" />
              {{ t('settings.restartService') }}
            </button>
          </div>
          <div
            v-if="config.management_restart_required"
            class="mb-3 rounded-md border border-amber-500/30 bg-amber-500/10 px-4 py-2.5 text-sm text-amber-200"
          >
            {{ t('settings.pendingManagement') }}
          </div>

          <h3 v-if="section !== 'network'" class="mb-2 text-base font-semibold text-white">
            {{ t(current.label) }}
          </h3>

          <template v-if="section === 'service'">
            <SettingRow
              :label="t('settings.autoStart')"
              control-id="setting-auto-start"
              :description="t('settings.autoStartHelp')"
              effect="launch"
              :changed="changedFields.has('auto_start')"
              :env="environmentKey('auto_start')"
            >
              <UiSwitch id="setting-auto-start" v-model="form.auto_start" />
            </SettingRow>
            <SettingRow
              v-if="desktopPlatform === 'darwin'"
              :label="t('settings.hideDockIcon')"
              control-id="setting-hide-dock-icon"
              :description="t('settings.hideDockIconHelp')"
              effect="immediate"
              :changed="changedFields.has('hide_dock_icon')"
              :env="environmentKey('hide_dock_icon')"
            >
              <UiSwitch id="setting-hide-dock-icon" v-model="form.hide_dock_icon" />
            </SettingRow>
            <SettingRow
              :label="t('settings.listen')"
              control-id="setting-listen"
              :description="t('settings.listenHelp')"
              effect="management"
              :changed="changedFields.has('listen_addr')"
              :env="environmentKey('listen_addr')"
            >
              <input
                id="setting-listen"
                v-model.trim="form.listen_addr"
                :class="inputClass"
                autocomplete="off"
                spellcheck="false"
              />
              <p
                v-if="form.listen_addr !== config.active_listen_addr"
                class="mt-1 text-xs break-all text-gray-500"
              >
                {{ t('settings.activeValue') }}: {{ config.active_listen_addr }}
              </p>
            </SettingRow>
            <SettingRow
              :label="t('settings.previewListen')"
              control-id="setting-preview-listen"
              :description="t('settings.previewListenHelp')"
              effect="management"
              :changed="changedFields.has('preview_listen_addr')"
              :env="environmentKey('preview_listen_addr')"
            >
              <input
                id="setting-preview-listen"
                v-model.trim="form.preview_listen_addr"
                :class="inputClass"
                autocomplete="off"
                spellcheck="false"
              />
              <p
                v-if="previewFallback"
                class="mt-1 flex items-start gap-1.5 text-xs [overflow-wrap:anywhere] text-yellow-300"
              >
                <UiIcon name="warning" :size="14" class="mt-px shrink-0" />{{
                  t('settings.previewFallback')
                    .replace('{configured}', config.preview_listen_addr)
                    .replace('{active}', config.active_preview_listen_addr)
                }}
              </p>
              <p
                v-else-if="form.preview_listen_addr !== config.active_preview_listen_addr"
                class="mt-1 text-xs break-all text-gray-500"
              >
                {{ t('settings.activeValue') }}: {{ config.active_preview_listen_addr }}
              </p>
            </SettingRow>
            <SettingRow
              :label="t('settings.apiKey')"
              control-id="setting-api-key"
              :description="t('settings.apiKeyHelp')"
              effect="immediate"
              :changed="changedFields.has('proxy_api_key')"
              :env="environmentKey('proxy_api_key')"
            >
              <ApiKeyInput
                v-model="form.proxy_api_key"
                v-model:revealed="revealKey"
                input-id="setting-api-key"
              />
            </SettingRow>
            <SettingRow
              v-if="accounts.length > 0"
              :label="t('settings.apiKeyAccounts')"
              group-id="setting-api-key-accounts"
              :description="t('settings.apiKeyAccountsHelp')"
              effect="immediate"
              :changed="changedFields.has('api_key_accounts')"
              :env="environmentKey('api_key_accounts')"
            >
              <div
                v-if="apiKeyList.length > 0"
                role="group"
                aria-labelledby="setting-api-key-accounts-label"
                class="grid max-h-60 grid-cols-[auto_minmax(0,1fr)] items-center gap-x-3 gap-y-2 overflow-y-auto pr-1 [scrollbar-width:thin]"
              >
                <template v-for="key in apiKeyList" :key="key">
                  <span
                    v-tooltip.overflow="revealKey ? key : maskKey(key)"
                    data-api-key
                    class="max-w-40 truncate rounded border border-line bg-raised px-2 py-0.5 font-mono text-xs text-gray-200"
                    >{{ revealKey ? key : maskKey(key) }}</span
                  >
                  <div v-tooltip="keyAccountsText(key)" class="min-w-0">
                    <AccountFilterMenu
                      field
                      class="w-full min-w-0 rounded-md border border-line bg-canvas px-2.5 py-1.5 text-xs text-gray-200"
                      :accounts="accounts"
                      :selected="keyBindings.get(key) ?? []"
                      :aria-label="`${maskKey(key)} · ${t('settings.apiKeyAccounts')}`"
                      @change="setKeyAccounts(key, $event)"
                    />
                  </div>
                </template>
              </div>
              <div
                v-else
                class="flex flex-wrap items-center gap-x-3 gap-y-1.5 rounded-md border border-dashed border-line px-3 py-2 text-xs leading-5 text-gray-400"
              >
                <span class="min-w-0 flex-1">{{ t('settings.apiKeyAccountsEmpty') }}</span>
                <button
                  type="button"
                  class="shrink-0 font-medium text-blue-400 hover:text-blue-300"
                  @click="focusKeyInput"
                >
                  {{ t('settings.apiKeyAdd') }}
                </button>
              </div>
            </SettingRow>
            <SettingRow
              :label="t('settings.authPath')"
              control-id="setting-auth-path"
              :description="t('settings.authPathHelp')"
              effect="service"
              :changed="changedFields.has('auth_states')"
              :env="environmentKey('auth_states')"
            >
              <PathList
                input-id="setting-auth-path"
                :input-class="inputClass"
                :value="form.auth_states"
                @change="form.auth_states = $event"
              />
            </SettingRow>
            <SettingRow
              :label="t('settings.mediaOutput')"
              control-id="setting-media-output"
              :description="t('settings.mediaOutputHelp')"
              effect="immediate"
              :changed="changedFields.has('media_output')"
              :env="environmentKey('media_output')"
            >
              <UiSelect id="setting-media-output" v-model="form.media_output" :class="inputClass">
                <option value="inline">{{ t('settings.mediaOutputInline') }}</option>
                <option value="url">{{ t('settings.mediaOutputURL') }}</option>
              </UiSelect>
            </SettingRow>
            <SettingRow
              v-if="form.media_output === 'url'"
              :label="t('settings.mediaBaseURL')"
              control-id="setting-media-base-url"
              :description="t('settings.mediaBaseURLHelp')"
              effect="immediate"
              :changed="changedFields.has('media_base_url')"
              :env="environmentKey('media_base_url')"
            >
              <input
                id="setting-media-base-url"
                v-model.trim="form.media_base_url"
                :class="inputClass"
                placeholder="https://example.com"
                autocomplete="off"
                spellcheck="false"
              />
            </SettingRow>
            <SettingRow
              :label="t('settings.fileSharing')"
              control-id="setting-file-sharing"
              :description="t('settings.fileSharingHelp')"
              effect="immediate"
              :changed="changedFields.has('file_sharing')"
              :env="environmentKey('file_sharing')"
            >
              <UiSwitch id="setting-file-sharing" v-model="form.file_sharing" />
            </SettingRow>
            <div v-if="form.file_sharing" class="ml-1 border-l border-line pl-4">
              <SettingRow
                v-for="kind in fileSharingKinds"
                :key="kind.field"
                :label="t(kind.label)"
                :control-id="`setting-${kind.field.replaceAll('_', '-')}`"
                effect="immediate"
                :changed="changedFields.has(kind.field)"
                :env="environmentKey(kind.field)"
              >
                <template #note>
                  <pre
                    class="mt-2 overflow-x-auto rounded-md bg-black/30 px-3 py-2 font-mono text-xs text-gray-300"
                    >{{ kind.example }}</pre>
                </template>
                <UiSwitch
                  :id="`setting-${kind.field.replaceAll('_', '-')}`"
                  v-model="form[kind.field]"
                />
              </SettingRow>
            </div>
          </template>

          <template v-else-if="section === 'capacity'">
            <SettingRow
              :label="t('settings.workerCapacity')"
              group-id="setting-capacity"
              :description="t('settings.workerCapacityHelp')"
              effect="immediate"
              :changed="capacityItems.some((item) => changedFields.has(item.field))"
              :env-note="capacityLocked"
            >
              <div role="group" aria-labelledby="setting-capacity-label" class="space-y-3">
                <SliderRoot
                  :model-value="[effectiveWarmWorkerLimit, effectiveMaxActiveWorkers]"
                  :min="0"
                  :max="capacityLimit"
                  :step="1"
                  thumb-alignment="overflow"
                  :disabled="
                    environmentKey('warm_worker_limit') !== undefined ||
                    environmentKey('max_active_workers') !== undefined
                  "
                  class="relative flex h-5 w-full touch-none items-center select-none data-[disabled]:opacity-50"
                  @update:model-value="setWorkerRange"
                >
                  <SliderTrack class="relative h-1 grow rounded-full bg-line">
                    <SliderRange class="absolute h-full rounded-full bg-blue-500" />
                  </SliderTrack>
                  <SliderThumb
                    class="block h-3.5 w-3.5 rounded-full bg-gray-100 transition-transform hover:scale-110 focus-visible:ring-2 focus-visible:ring-gray-400 focus-visible:outline-none"
                    :aria-label="t('settings.warmWorkerLimit')"
                  />
                  <SliderThumb
                    class="block h-3.5 w-3.5 rounded-full bg-gray-100 transition-transform hover:scale-110 focus-visible:ring-2 focus-visible:ring-gray-400 focus-visible:outline-none"
                    :aria-label="t('settings.maxActiveWorkers')"
                  />
                </SliderRoot>
                <div class="grid grid-cols-2 gap-x-2 gap-y-2">
                  <label
                    v-for="item in capacityItems"
                    :key="item.field"
                    :for="`setting-${item.field}`"
                    class="flex flex-col justify-between text-xs text-gray-400"
                  >
                    {{ t(item.label) }}
                    <input
                      :id="`setting-${item.field}`"
                      v-model.number="form[item.field]"
                      :class="[inputClass, 'mt-1.5 disabled:opacity-50']"
                      type="number"
                      :min="item.field === 'warm_worker_limit' ? 0 : 1"
                      :disabled="environmentKey(item.field) !== undefined"
                    />
                  </label>
                </div>
                <p class="text-xs text-gray-500">{{ capacitySummary }}</p>
              </div>
            </SettingRow>
            <SettingRow
              :label="t('settings.routingStrategy')"
              control-id="setting-routing"
              :description="t('settings.routingHelp')"
              effect="immediate"
              :changed="changedFields.has('routing_strategy')"
              :env="environmentKey('routing_strategy')"
            >
              <UiSelect id="setting-routing" v-model="form.routing_strategy" :class="inputClass">
                <option value="round-robin">{{ t('settings.routingRoundRobin') }}</option>
                <option value="neon-adaptive">{{ t('settings.routingNeonAdaptive') }}</option>
                <option value="fill-first">{{ t('settings.routingFillFirst') }}</option>
              </UiSelect>
              <p v-if="adaptiveRouting" class="mt-2 text-xs leading-5 text-gray-400">
                {{ t('settings.routingNeonHint') }}
              </p>
            </SettingRow>
            <SettingRow
              v-if="form.routing_strategy === 'fill-first' && accounts.length > 1"
              :label="t('settings.accountOrder')"
              group-id="setting-account-order"
              :description="t('settings.accountOrderHelp')"
              effect="immediate"
              :changed="changedFields.has('account_order')"
              :env="environmentKey('account_order')"
            >
              <AccountOrderList
                :accounts="accounts"
                :value="form.account_order ?? ''"
                @change="form.account_order = $event"
              />
            </SettingRow>
            <SettingRow
              :label="t('settings.maxAccountSwitches')"
              control-id="setting-max-account-switches"
              :description="t('settings.maxAccountSwitchesHelp')"
              effect="immediate"
              :changed="changedFields.has('max_account_switches')"
              :env="environmentKey('max_account_switches')"
            >
              <input
                id="setting-max-account-switches"
                v-model.number="form.max_account_switches"
                :class="inputClass"
                type="number"
                min="0"
              />
            </SettingRow>
            <SettingRow
              :label="t('settings.maxQuotaSwitches')"
              control-id="setting-max-quota-switches"
              :description="t('settings.maxQuotaSwitchesHelp')"
              effect="immediate"
              :changed="changedFields.has('max_quota_switches')"
              :env="environmentKey('max_quota_switches')"
            >
              <UiSelect
                id="setting-max-quota-switches"
                v-model="quotaSwitchesMode"
                :class="inputClass"
              >
                <option value="off">{{ t('settings.maxQuotaSwitchesOff') }}</option>
                <option value="custom">{{ t('settings.firstEventHedgeCustom') }}</option>
              </UiSelect>
              <div v-if="quotaSwitchesMode === 'custom'" class="mt-2 flex items-center gap-2">
                <input
                  id="setting-max-quota-switches-count"
                  v-model.trim="form.max_quota_switches"
                  :class="inputClass"
                  :aria-label="t('settings.maxQuotaSwitchesCount')"
                  inputmode="numeric"
                  autocomplete="off"
                />
                <span class="shrink-0 text-sm text-gray-400">{{
                  t('settings.maxQuotaSwitchesUnit')
                }}</span>
              </div>
            </SettingRow>
            <SettingRow
              :label="t('settings.maxHighDemandSwitches')"
              control-id="setting-max-high-demand-switches"
              :description="t('settings.maxHighDemandSwitchesHelp')"
              effect="immediate"
              :changed="changedFields.has('max_high_demand_switches')"
              :env="environmentKey('max_high_demand_switches')"
            >
              <UiSelect
                id="setting-max-high-demand-switches"
                v-model="highDemandSwitchesMode"
                :class="inputClass"
              >
                <option value="shared">{{ t('settings.maxHighDemandSwitchesShared') }}</option>
                <option value="custom">{{ t('settings.firstEventHedgeCustom') }}</option>
              </UiSelect>
              <div v-if="highDemandSwitchesMode === 'custom'" class="mt-2 flex items-center gap-2">
                <input
                  id="setting-max-high-demand-switches-count"
                  v-model.trim="form.max_high_demand_switches"
                  :class="inputClass"
                  :aria-label="t('settings.maxQuotaSwitchesCount')"
                  inputmode="numeric"
                  autocomplete="off"
                />
                <span class="shrink-0 text-sm text-gray-400">{{
                  t('settings.maxQuotaSwitchesUnit')
                }}</span>
              </div>
            </SettingRow>
            <SettingRow
              :label="t('settings.accountSwitchInterval')"
              control-id="setting-account-switch-interval"
              :description="t('settings.accountSwitchIntervalHelp')"
              effect="immediate"
              :changed="changedFields.has('account_switch_interval')"
              :env="environmentKey('account_switch_interval')"
            >
              <UiSelect
                id="setting-account-switch-interval"
                v-model="switchIntervalMode"
                :class="inputClass"
              >
                <option value="off">{{ t('settings.firstEventHedgeOff') }}</option>
                <option value="custom">{{ t('settings.firstEventHedgeCustom') }}</option>
              </UiSelect>
              <div v-if="switchIntervalMode === 'custom'" class="mt-2 flex items-center gap-2">
                <input
                  id="setting-account-switch-interval-seconds"
                  v-model.trim="form.account_switch_interval"
                  :class="inputClass"
                  :aria-label="t('settings.firstEventHedgeSeconds')"
                  inputmode="numeric"
                  autocomplete="off"
                />
                <span class="shrink-0 text-sm text-gray-400">{{
                  t('settings.firstEventHedgeUnit')
                }}</span>
              </div>
            </SettingRow>
          </template>

          <template v-else-if="section === 'runtime'">
            <SettingRow
              :label="t('settings.waaBackend')"
              control-id="setting-waa-backend"
              :description="t('settings.waaBackendHelp')"
              effect="service"
              :changed="changedFields.has('waa_backend')"
              :env="environmentKey('waa_backend')"
            >
              <UiSelect id="setting-waa-backend" v-model="form.waa_backend" :class="inputClass">
                <option
                  v-for="option in waaBackendOptions"
                  :key="option.value"
                  :value="option.value"
                >
                  {{ t(option.label) }}
                </option>
              </UiSelect>
            </SettingRow>
            <SettingRow
              v-for="channel in upstreamChannelOptions"
              :key="channel"
              :label="t('settings.channelRow').replace('{channel}', t(channelLabelKey(channel)))"
              :control-id="`setting-channel-${channel}`"
              :description="t('settings.upstreamChannelsHelp')"
              effect="immediate"
              :changed="
                changedFields.has('upstream_channels') &&
                form.upstream_channels.includes(channel) !==
                  config?.upstream_channels.includes(channel)
              "
              :env="environmentKey('upstream_channels')"
            >
              <template v-if="channel === 'build'" #tag>
                <span class="text-xs text-gray-500">{{ t('settings.legacy') }}</span>
              </template>
              <template
                v-if="channel === 'build' && form.upstream_channels.includes('build')"
                #note
              >
                <p class="mt-1 flex items-start gap-1.5 text-xs leading-5 text-gray-400">
                  <UiIcon name="warning" :size="13" class="mt-1 text-amber-400" />
                  {{ t('settings.buildLegacyNotice') }}
                </p>
              </template>
              <UiSwitch
                :id="`setting-channel-${channel}`"
                :model-value="form.upstream_channels.includes(channel)"
                :disabled="
                  form.upstream_channels.length === 1 && form.upstream_channels.includes(channel)
                "
                @update:model-value="toggleUpstreamChannel(channel, $event)"
              />
            </SettingRow>
            <SettingRow
              v-if="form.upstream_channels.includes('build')"
              :label="t('settings.buildNative')"
              control-id="setting-build-native"
              :description="t('settings.buildNativeHelp')"
              effect="immediate"
              :changed="changedFields.has('build_native_nonstream')"
              :env="environmentKey('build_native_nonstream')"
            >
              <UiSwitch id="setting-build-native" v-model="form.build_native_nonstream" />
            </SettingRow>
            <SettingRow
              :label="t('settings.buildChatModels')"
              control-id="setting-build-chat-models"
              :description="t('settings.buildChatModelsHelp')"
              effect="immediate"
              :changed="changedFields.has('build_chat_models')"
              :env="environmentKey('build_chat_models')"
            >
              <template #tag>
                <code class="text-xs text-gray-500">-build</code>
              </template>
              <template v-if="form.build_chat_models" #note>
                <p class="mt-1 flex items-start gap-1.5 text-xs leading-5 text-gray-400">
                  <UiIcon name="warning" :size="13" class="mt-1 shrink-0 text-amber-400" />
                  {{ t('models.accountRisk') }}
                </p>
              </template>
              <UiSwitch id="setting-build-chat-models" v-model="form.build_chat_models" />
            </SettingRow>
            <SettingRow
              v-if="form.build_chat_models"
              :label="t('settings.buildChatProtocol')"
              control-id="setting-build-chat-protocol"
              :description="t('settings.buildChatProtocolHelp')"
              effect="immediate"
              :changed="changedFields.has('build_chat_protocol')"
              :env="environmentKey('build_chat_protocol')"
            >
              <UiSelect
                id="setting-build-chat-protocol"
                v-model="form.build_chat_protocol"
                :class="inputClass"
              >
                <option value="auto">{{ t('settings.buildChatProtocolAuto') }}</option>
                <option value="agency">{{ t('settings.buildChatProtocolAgency') }}</option>
                <option value="legacy">{{ t('settings.buildChatProtocolLegacy') }}</option>
              </UiSelect>
            </SettingRow>
            <SettingRow
              v-if="form.build_chat_models && accounts.length > 0"
              :label="t('settings.buildChatAccounts')"
              group-id="setting-build-chat-accounts"
              :description="t('settings.buildChatAccountsHelp')"
              effect="immediate"
              :changed="changedFields.has('build_chat_accounts')"
              :env="environmentKey('build_chat_accounts')"
            >
              <div role="group" aria-labelledby="setting-build-chat-accounts-label">
                <AccountFilterMenu
                  field
                  :class="inputClass"
                  :accounts="accounts"
                  :selected="buildChatAccounts"
                  :none-label="t('settings.buildChatAccountsNone')"
                  :clear-label="t('settings.selectionClear')"
                  :aria-label="t('settings.buildChatAccounts')"
                  @change="form.build_chat_accounts = $event.join(',')"
                />
              </div>
            </SettingRow>
            <SettingRow
              v-if="accounts.length > 0 || form.generate_content_accounts"
              :label="t('settings.generateContentAccounts')"
              group-id="setting-generate-content-accounts"
              :description="t('settings.generateContentAccountsHelp')"
              effect="immediate"
              :changed="changedFields.has('generate_content_accounts')"
              :env="environmentKey('generate_content_accounts')"
            >
              <template v-if="generateContentAccounts.length > 0" #note>
                <p class="mt-1 flex items-start gap-1.5 text-xs leading-5 text-gray-400">
                  <UiIcon name="warning" :size="13" class="mt-1 shrink-0 text-amber-400" />
                  {{ t('models.accountRisk') }}
                </p>
              </template>
              <div role="group" aria-labelledby="setting-generate-content-accounts-label">
                <AccountFilterMenu
                  field
                  :class="inputClass"
                  :accounts="accountsMigratedFirst"
                  :selected="generateContentAccounts"
                  :none-label="t('settings.generateContentAccountsNone')"
                  :clear-label="t('settings.selectionClear')"
                  :mark="migratedMark"
                  :aria-label="t('settings.generateContentAccounts')"
                  @change="form.generate_content_accounts = $event.join(',')"
                />
                <p
                  class="mt-1.5 flex flex-wrap items-center gap-x-2 text-xs leading-5 text-gray-500"
                  data-migrated-summary
                >
                  <span>{{
                    migratedAccounts.length === 0
                      ? t('settings.migratedNone')
                      : t(
                          migratedAccounts.length === 1
                            ? 'settings.migratedCountOne'
                            : 'settings.migratedCount',
                        ).replace('{count}', String(migratedAccounts.length))
                  }}</span>
                  <button
                    v-if="unselectedMigrated.length > 0"
                    type="button"
                    class="font-medium text-blue-400 hover:text-blue-300"
                    @click="selectMigrated"
                  >
                    {{ t('settings.migratedSelect') }}
                  </button>
                </p>
              </div>
            </SettingRow>
            <SettingRow
              :label="t('settings.initTimeout')"
              control-id="setting-init-timeout"
              :description="t('settings.initTimeoutHelp')"
              effect="immediate"
              :changed="changedFields.has('init_timeout')"
              :env="environmentKey('init_timeout')"
            >
              <DurationInput
                id="setting-init-timeout"
                v-model="form.init_timeout"
                :input-class="inputClass"
              />
            </SettingRow>
            <SettingRow
              :label="t('settings.requestTimeout')"
              control-id="setting-request-timeout"
              :description="t('settings.requestTimeoutHelp')"
              effect="immediate"
              :changed="changedFields.has('request_timeout')"
              :env="environmentKey('request_timeout')"
            >
              <DurationInput
                id="setting-request-timeout"
                v-model="form.request_timeout"
                :input-class="inputClass"
              />
            </SettingRow>
            <SettingRow
              :label="t('settings.firstEventTimeout')"
              control-id="setting-first-event-timeout"
              :description="t('settings.firstEventTimeoutHelp')"
              effect="immediate"
              :changed="changedFields.has('first_event_timeout')"
              :env="environmentKey('first_event_timeout')"
            >
              <UiSelect
                id="setting-first-event-timeout"
                v-model="firstEventTimeoutMode"
                :class="inputClass"
              >
                <option value="off">{{ t('settings.firstEventHedgeOff') }}</option>
                <option value="custom">{{ t('settings.firstEventHedgeCustom') }}</option>
              </UiSelect>
              <div v-if="firstEventTimeoutMode === 'custom'" class="mt-2 flex items-center gap-2">
                <input
                  id="setting-first-event-timeout-seconds"
                  v-model.trim="form.first_event_timeout"
                  :class="inputClass"
                  :aria-label="t('settings.firstEventHedgeSeconds')"
                  inputmode="numeric"
                  autocomplete="off"
                />
                <span class="shrink-0 text-sm text-gray-400">{{
                  t('settings.firstEventHedgeUnit')
                }}</span>
              </div>
              <p
                v-if="firstEventTimeoutHedgeWarning"
                class="mt-2 flex items-start gap-1.5 text-xs leading-5 text-gray-400"
              >
                <UiIcon name="warning" :size="13" class="mt-1 shrink-0 text-amber-400" />
                {{ t('settings.firstEventTimeoutHedgeHint') }}
              </p>
            </SettingRow>
            <SettingRow
              :label="t('settings.firstEventHedge')"
              control-id="setting-first-event-hedge"
              :description="hedgeDescription"
              effect="immediate"
              :changed="changedFields.has('first_event_hedge')"
              :env="environmentKey('first_event_hedge')"
            >
              <UiSelect id="setting-first-event-hedge" v-model="hedgeMode" :class="inputClass">
                <option value="off">{{ t('settings.firstEventHedgeOff') }}</option>
                <option value="auto">{{ t('settings.firstEventHedgeAuto') }}</option>
                <option value="custom">{{ t('settings.firstEventHedgeCustom') }}</option>
              </UiSelect>
              <div v-if="hedgeMode === 'custom'" class="mt-2 flex items-center gap-2">
                <input
                  id="setting-first-event-hedge-seconds"
                  v-model.trim="form.first_event_hedge"
                  :class="inputClass"
                  :aria-label="t('settings.firstEventHedgeSeconds')"
                  inputmode="numeric"
                  autocomplete="off"
                />
                <span class="shrink-0 text-sm text-gray-400">{{
                  t('settings.firstEventHedgeUnit')
                }}</span>
              </div>
              <p v-if="hedgeHint" class="mt-2 text-xs leading-5 text-gray-500">{{ hedgeHint }}</p>
            </SettingRow>
            <SettingRow
              :label="t('settings.firstEventHedgeModels')"
              group-id="setting-first-event-hedge-models"
              :description="t('settings.firstEventHedgeModelsHelp')"
              effect="immediate"
              :changed="changedFields.has('first_event_hedge_models')"
              :env="environmentKey('first_event_hedge_models')"
            >
              <FilterMenu
                field
                :class="inputClass"
                :label="hedgeModelsLabel"
                :options="modelIDs"
                :selected="hedgeModels"
                :format="(id: string) => id"
                :search-label="t('settings.modelSearch')"
                :empty-label="t('settings.modelNone')"
                :clear-label="t('settings.selectionClear')"
                @change="form.first_event_hedge_models = $event.join(',')"
              />
            </SettingRow>
            <SettingRow
              :label="t('settings.neonHedge')"
              control-id="setting-neon-hedge"
              :description="t('settings.neonHedgeHelp')"
              effect="immediate"
              :changed="changedFields.has('neon_hedge_enabled')"
              :env="environmentKey('neon_hedge_enabled')"
            >
              <template #note>
                <p
                  v-if="neonHedgeNote"
                  class="mt-1.5 text-xs leading-5 text-gray-400"
                  role="status"
                >
                  {{ neonHedgeNote }}
                </p>
                <p v-else class="mt-1.5 text-xs leading-5 text-gray-400">
                  {{ t('settings.neonHedgeHelp') }}
                </p>
              </template>
              <UiSwitch id="setting-neon-hedge" v-model="form.neon_hedge_enabled" />
            </SettingRow>
            <SettingRow
              v-if="!neonHedgeNote || neonDelayInvalid || changedFields.has('neon_hedge_seconds')"
              :label="t('settings.neonWait')"
              control-id="setting-neon-hedge-seconds"
              :description="t('settings.neonHedgeHint')"
              effect="immediate"
              :changed="changedFields.has('neon_hedge_seconds')"
              :env="environmentKey('neon_hedge_seconds')"
              :disabled="!!neonHedgeNote && !neonDelayInvalid"
            >
              <div class="flex items-center gap-2">
                <input
                  id="setting-neon-hedge-seconds"
                  v-model.number="form.neon_hedge_seconds"
                  type="number"
                  min="1"
                  max="86400"
                  step="1"
                  inputmode="numeric"
                  :class="inputClass"
                  :aria-invalid="neonDelayInvalid || undefined"
                />
                <span class="shrink-0 text-sm text-gray-400">{{
                  t('settings.firstEventHedgeUnit')
                }}</span>
              </div>
              <p v-if="neonDelayInvalid" class="mt-1.5 text-xs text-red-400" role="alert">
                {{ t('settings.neonWaitInvalid') }}
              </p>
              <p
                v-else-if="
                  !neonHedgeNote &&
                  firstEventTimeoutMode === 'custom' &&
                  Number(form.first_event_timeout) <= form.neon_hedge_seconds
                "
                class="mt-1.5 text-xs leading-5 text-amber-400"
              >
                {{ t('settings.firstEventTimeoutHedgeHint') }}
              </p>
            </SettingRow>
          </template>

          <template v-else-if="section === 'models'">
            <SettingRow
              :label="t('settings.modelMapping')"
              group-id="setting-model-mapping"
              wide
              :description="t('settings.modelMappingHelp')"
              effect="immediate"
              :changed="changedFields.has('model_mapping')"
              :env="environmentKey('model_mapping')"
            >
              <PairRows
                role="group"
                aria-labelledby="setting-model-mapping-label"
                :value="form.model_mapping"
                :left-placeholder="t('settings.aliasPlaceholder')"
                :right-options="modelOptions"
                :right-placeholder="t('settings.selectModel')"
                :add-label="t('settings.addMapping')"
                @change="form.model_mapping = $event"
              />
            </SettingRow>
            <SettingRow
              :label="t('settings.modelGroups')"
              group-id="setting-model-groups"
              wide
              :description="t('settings.modelGroupsHelp')"
              effect="immediate"
              :changed="changedFields.has('model_groups')"
              :env="environmentKey('model_groups')"
            >
              <ModelGroupRows
                role="group"
                aria-labelledby="setting-model-groups-label"
                :value="form.model_groups"
                :models="modelIDs"
                :name-placeholder="t('settings.groupNamePlaceholder')"
                :model-placeholder="t('settings.addGroupModel')"
                :add-label="t('settings.addModelGroup')"
                @change="form.model_groups = $event"
              />
            </SettingRow>
            <SettingRow
              :label="t('settings.modelChannels')"
              group-id="setting-model-channels"
              wide
              :description="t('settings.modelChannelsHelp')"
              effect="immediate"
              :changed="changedFields.has('model_channels')"
              :env="environmentKey('model_channels')"
            >
              <PairRows
                role="group"
                aria-labelledby="setting-model-channels-label"
                :value="form.model_channels"
                :left-options="modelOptions"
                :left-placeholder="t('settings.selectModel')"
                :right-options="channelOptions"
                :right-placeholder="t('settings.selectChannel')"
                :add-label="t('settings.addModelChannel')"
                @change="form.model_channels = $event"
              />
            </SettingRow>
            <SettingRow
              v-if="accounts.length > 0 || form.model_accounts"
              :label="t('settings.modelAccounts')"
              group-id="setting-model-accounts"
              wide
              :description="t('settings.modelAccountsHelp')"
              effect="immediate"
              :changed="changedFields.has('model_accounts')"
              :env="environmentKey('model_accounts')"
            >
              <ModelAccountRows
                role="group"
                aria-labelledby="setting-model-accounts-label"
                :value="form.model_accounts"
                :models="models"
                :accounts="accounts"
                :model-placeholder="t('settings.selectModel')"
                :add-label="t('settings.addModelChannel')"
                @change="form.model_accounts = $event"
              />
            </SettingRow>
            <SettingRow
              :label="t('settings.nonstreamKeepalive')"
              control-id="setting-nonstream-keepalive"
              :description="t('settings.nonstreamKeepaliveHelp')"
              effect="immediate"
              :changed="changedFields.has('nonstream_keepalive')"
              :env="environmentKey('nonstream_keepalive')"
            >
              <UiSwitch id="setting-nonstream-keepalive" v-model="form.nonstream_keepalive" />
            </SettingRow>
            <SettingRow
              :label="t('settings.fakeStream')"
              control-id="setting-fake-stream"
              :description="t('settings.fakeStreamHelp')"
              effect="immediate"
              :changed="changedFields.has('fake_stream')"
              :env="environmentKey('fake_stream')"
            >
              <UiSwitch id="setting-fake-stream" v-model="form.fake_stream" />
            </SettingRow>
            <SettingRow
              :label="t('settings.outputContinuationStep')"
              control-id="setting-output-continuation-step"
              :description="t('settings.outputContinuationStepHelp')"
              effect="immediate"
              :changed="changedFields.has('output_continuation_step')"
              :env="environmentKey('output_continuation_step')"
            >
              <div v-if="continuationStepEditing" class="flex items-center gap-2">
                <input
                  id="setting-output-continuation-step"
                  ref="continuationStepInput"
                  v-model.number="form.output_continuation_step"
                  :class="inputClass"
                  type="number"
                  min="1"
                  max="1048576"
                  inputmode="numeric"
                  autocomplete="off"
                />
                <button
                  v-tooltip="t('settings.outputContinuationStepPresets')"
                  type="button"
                  :aria-label="t('settings.outputContinuationStepPresets')"
                  class="shrink-0 rounded p-1 text-gray-500 hover:bg-raised hover:text-white"
                  @click="continuationStepEditing = false"
                >
                  <UiIcon name="chevronDown" :size="14" />
                </button>
              </div>
              <UiSelect
                v-else
                id="setting-output-continuation-step"
                v-model="continuationStepMode"
                :class="inputClass"
              >
                <option
                  v-for="value in continuationStepOptions"
                  :key="value"
                  :value="String(value)"
                >
                  {{ value === 32768 ? t('settings.outputContinuationStepOfficial') : value }}
                </option>
                <option value="custom">{{ t('settings.firstEventHedgeCustom') }}</option>
              </UiSelect>
            </SettingRow>
            <SettingRow
              :label="t('settings.youtubeLinks')"
              control-id="setting-youtube-links"
              :description="t('settings.youtubeLinksHelp')"
              effect="immediate"
              :changed="changedFields.has('youtube_links')"
              :env="environmentKey('youtube_links')"
            >
              <UiSwitch id="setting-youtube-links" v-model="form.youtube_links" />
            </SettingRow>
            <SettingRow
              :label="t('settings.searchModelAliases')"
              control-id="setting-search-model-aliases"
              :description="t('settings.searchModelAliasesHelp')"
              effect="immediate"
              :changed="changedFields.has('search_model_aliases')"
              :env="environmentKey('search_model_aliases')"
            >
              <UiSwitch id="setting-search-model-aliases" v-model="form.search_model_aliases" />
            </SettingRow>
            <SettingRow
              :label="t('settings.discoverHiddenModels')"
              control-id="setting-discover-hidden-models"
              :description="t('settings.discoverHiddenModelsHelp')"
              effect="immediate"
              :changed="changedFields.has('discover_hidden_models')"
              :env="environmentKey('discover_hidden_models')"
            >
              <UiSwitch id="setting-discover-hidden-models" v-model="form.discover_hidden_models" />
            </SettingRow>
            <SettingRow
              :label="t('settings.googleSearch')"
              control-id="setting-google-search"
              :description="t('settings.googleSearchHelp')"
              effect="immediate"
              :changed="changedFields.has('google_search')"
              :env="environmentKey('google_search')"
            >
              <UiSwitch id="setting-google-search" v-model="form.google_search" />
            </SettingRow>
            <SettingRow
              :label="t('settings.continuationRewrite')"
              control-id="setting-continuation-rewrite"
              :description="t('settings.continuationRewriteHelp')"
              effect="immediate"
              :changed="changedFields.has('continuation_rewrite')"
              :env="environmentKey('continuation_rewrite')"
            >
              <UiSwitch id="setting-continuation-rewrite" v-model="form.continuation_rewrite" />
            </SettingRow>
            <SettingRow
              :label="t('settings.continuationPrompt')"
              control-id="setting-continuation-prompt"
              :description="t('settings.continuationPromptHelp')"
              effect="immediate"
              :changed="changedFields.has('continuation_prompt')"
              :env="environmentKey('continuation_prompt')"
            >
              <textarea
                id="setting-continuation-prompt"
                v-model.trim="form.continuation_prompt"
                :class="[inputClass, 'resize-y disabled:cursor-not-allowed disabled:opacity-50']"
                :disabled="!form.continuation_rewrite"
                rows="4"
                spellcheck="false"
              />
            </SettingRow>
            <SettingRow
              :label="t('settings.stripThoughtSignatures')"
              control-id="setting-strip-thought-signatures"
              :description="t('settings.stripThoughtSignaturesHelp')"
              effect="immediate"
              :changed="changedFields.has('strip_thought_signatures')"
              :env="environmentKey('strip_thought_signatures')"
            >
              <UiSwitch
                id="setting-strip-thought-signatures"
                v-model="form.strip_thought_signatures"
              />
            </SettingRow>
          </template>

          <template v-else-if="section === 'sillytavern'">
            <SettingRow
              :label="t('settings.sillyTavernKeys')"
              group-id="setting-sillytavern-keys"
              :description="t('settings.sillyTavernKeysHelp')"
              effect="immediate"
              :changed="changedFields.has('sillytavern_api_keys')"
              :env="environmentKey('sillytavern_api_keys')"
            >
              <div
                v-if="apiKeyList.length > 0"
                role="group"
                aria-labelledby="setting-sillytavern-keys-label"
              >
                <FilterMenu
                  field
                  :class="inputClass"
                  :label="sillyTavernKeysLabel"
                  :badge="sillyTavernKeys.length > 1 ? `+${sillyTavernKeys.length - 1}` : ''"
                  :options="apiKeyList"
                  :selected="sillyTavernKeys"
                  :format="(key: string) => (revealKey ? key : maskKey(key))"
                  :search-label="t('settings.keySearch')"
                  :empty-label="t('settings.keyNone')"
                  :clear-label="t('settings.sillyTavernKeysClear')"
                  @change="form.sillytavern_api_keys = $event.join(',')"
                />
              </div>
              <div
                v-else
                class="flex flex-wrap items-center gap-x-3 gap-y-1.5 rounded-md border border-dashed border-line px-3 py-2 text-xs leading-5 text-gray-400"
              >
                <span class="min-w-0 flex-1">{{ t('settings.sillyTavernKeysEmpty') }}</span>
                <button
                  type="button"
                  class="shrink-0 font-medium text-blue-400 hover:text-blue-300"
                  @click="focusKeyInput"
                >
                  {{ t('settings.apiKeyAdd') }}
                </button>
              </div>
            </SettingRow>
            <SettingRow
              :label="t('settings.replyTool')"
              control-id="setting-reply-tool"
              :description="t('settings.replyToolHelp')"
              effect="immediate"
              :changed="changedFields.has('reply_tool')"
              :env="environmentKey('reply_tool')"
            >
              <UiSwitch id="setting-reply-tool" v-model="form.reply_tool" />
            </SettingRow>
            <SettingRow
              :label="t('settings.thinkingGuard')"
              control-id="setting-thinking-guard"
              :description="t('settings.thinkingGuardHelp')"
              effect="immediate"
              :changed="changedFields.has('thinking_guard')"
              :env="environmentKey('thinking_guard')"
            >
              <UiSwitch id="setting-thinking-guard" v-model="form.thinking_guard" />
            </SettingRow>
            <SettingRow
              :label="t('settings.userMessageRewrite')"
              group-id="setting-user-message-rewrite"
              wide
              :description="t('settings.userMessageRewriteHelp')"
              effect="immediate"
              :changed="changedFields.has('user_message_rewrite')"
              :env="environmentKey('user_message_rewrite')"
            >
              <div class="space-y-2">
                <div
                  class="grid grid-cols-3 rounded-md border border-line bg-panel p-0.5"
                  role="radiogroup"
                  aria-labelledby="setting-user-message-rewrite-label"
                >
                  <button
                    v-for="option in userMessageRewriteOptions"
                    :key="option.value"
                    type="button"
                    role="radio"
                    :aria-checked="form.user_message_rewrite === option.value"
                    class="rounded px-2.5 py-1.5 text-center text-xs leading-4 transition-colors"
                    :class="
                      form.user_message_rewrite === option.value
                        ? 'bg-raised font-medium text-white ring-1 ring-line-strong/70'
                        : 'text-gray-400 hover:text-gray-200'
                    "
                    @click="form.user_message_rewrite = option.value"
                  >
                    {{ t(option.label) }}
                  </button>
                </div>
                <p
                  data-user-message-rewrite-preview
                  class="flex flex-wrap items-baseline gap-x-2 gap-y-0.5 rounded-md border border-line bg-panel px-3 py-2 text-xs leading-5"
                >
                  <span class="shrink-0 font-medium text-gray-400">{{
                    t('settings.userMessageRewritePreview')
                  }}</span>
                  <span class="min-w-0 break-words text-gray-200">{{
                    userMessageRewritePreview
                  }}</span>
                </p>
              </div>
            </SettingRow>
          </template>

          <ProxyPoolPanel
            v-else-if="section === 'network'"
            v-model="form.proxy"
            :saved="config"
            :accounts="accounts"
            :env="environmentKey('proxy')"
            :saving="saving"
          />

          <template v-else-if="section === 'security'">
            <SettingRow
              :label="t('settings.adminAuth')"
              control-id="setting-admin-auth"
              :description="t('settings.adminAuthHelp')"
              effect="immediate"
              :changed="changedFields.has('admin_auth_enabled')"
              :env="environmentKey('admin_auth_enabled')"
            >
              <UiSwitch id="setting-admin-auth" v-model="form.admin_auth_enabled" />
            </SettingRow>
            <template v-if="form.admin_auth_enabled">
              <SettingRow
                :label="t('auth.username')"
                control-id="setting-admin-username"
                effect="immediate"
                :changed="changedFields.has('admin_username')"
                :env="environmentKey('admin_username')"
              >
                <input
                  id="setting-admin-username"
                  v-model.trim="form.admin_username"
                  name="admin_username"
                  autocomplete="username"
                  :class="inputClass"
                />
              </SettingRow>
              <SettingRow
                :label="t('settings.adminPassword')"
                control-id="setting-admin-password"
                effect="immediate"
                :changed="adminPassword !== ''"
                :env="environmentKey('admin_password')"
              >
                <input
                  id="setting-admin-password"
                  ref="adminPasswordInput"
                  v-model="adminPassword"
                  name="admin_password"
                  type="password"
                  autocomplete="new-password"
                  :required="form.admin_auth_enabled && !form.admin_password_set"
                  :aria-invalid="adminPasswordError !== '' || undefined"
                  :placeholder="
                    form.admin_password_set
                      ? t('settings.keepPassword')
                      : t('settings.adminPasswordRequired')
                  "
                  :class="inputClass"
                />
                <p v-if="adminPasswordError" role="alert" class="mt-1 text-xs text-red-300">
                  {{ adminPasswordError }}
                </p>
              </SettingRow>
            </template>
            <SettingRow
              :label="t('settings.requestBodyLog')"
              control-id="setting-body-log"
              :description="t('settings.requestBodyLogHelp')"
              effect="immediate"
              :changed="changedFields.has('request_body_log')"
              :env="environmentKey('request_body_log')"
            >
              <UiSwitch id="setting-body-log" v-model="form.request_body_log" />
            </SettingRow>
            <SettingRow
              :label="t('settings.logFile')"
              control-id="setting-log-file"
              :description="t('settings.logFileHelp')"
              effect="immediate"
              :changed="changedFields.has('log_file')"
              :env="environmentKey('log_file')"
            >
              <UiSwitch id="setting-log-file" v-model="form.log_file" />
            </SettingRow>
            <SettingRow
              :label="t('settings.logMaxTotal')"
              control-id="setting-log-max-total"
              :description="t('settings.logMaxTotalHelp')"
              effect="immediate"
              :changed="changedFields.has('log_max_total_mb')"
              :env="environmentKey('log_max_total_mb')"
            >
              <input
                id="setting-log-max-total"
                v-model.number="form.log_max_total_mb"
                :class="inputClass"
                type="number"
                min="20"
              />
            </SettingRow>
          </template>

          <template v-else>
            <p v-if="form.waa_backend !== 'camoufox'" class="mb-2 text-xs leading-5 text-gray-400">
              {{ t('settings.camoufoxOnlyHint') }}
            </p>
            <SettingRow
              :label="t('settings.camoufoxHeaded')"
              control-id="setting-camoufox-headed"
              :description="t('settings.camoufoxHeadedHelp')"
              effect="immediate"
              :changed="changedFields.has('camoufox_headed')"
              :env="environmentKey('camoufox_headed')"
              :disabled="form.waa_backend !== 'camoufox'"
            >
              <template
                v-if="
                  form.waa_backend === 'camoufox' &&
                  form.camoufox_headed &&
                  !config.camoufox_display_available
                "
                #note
              >
                <p class="mt-1 flex items-start gap-1.5 text-xs leading-5 text-gray-400">
                  <UiIcon name="warning" :size="13" class="mt-1 shrink-0 text-amber-400" />
                  {{ t('settings.camoufoxHeadedNoDisplay') }}
                </p>
              </template>
              <UiSwitch id="setting-camoufox-headed" v-model="form.camoufox_headed" />
            </SettingRow>
            <SettingRow
              :label="t('settings.camoufoxBrowserMode')"
              control-id="setting-camoufox-browser-mode"
              :description="t('settings.camoufoxBrowserModeHelp')"
              effect="immediate"
              :changed="changedFields.has('camoufox_browser_mode')"
              :env="environmentKey('camoufox_browser_mode')"
              :disabled="form.waa_backend !== 'camoufox'"
            >
              <UiSelect
                id="setting-camoufox-browser-mode"
                v-model="form.camoufox_browser_mode"
                :disabled="form.waa_backend !== 'camoufox'"
                :class="inputClass"
              >
                <option
                  v-for="option in camoufoxBrowserModeOptions"
                  :key="option.value"
                  :value="option.value"
                >
                  {{ t(option.label) }}
                </option>
              </UiSelect>
              <template v-if="sharedUnavailable" #note>
                <p class="mt-1 flex items-start gap-1.5 text-xs leading-5 text-gray-400">
                  <UiIcon name="warning" :size="13" class="mt-1 shrink-0 text-amber-400" />
                  {{ t('settings.camoufoxSharedUnavailable') }}
                </p>
              </template>
            </SettingRow>
            <SettingRow
              :label="t('settings.camoufoxSource')"
              group-id="setting-camoufox-source"
              :description="t('settings.camoufoxSourceHelp')"
              effect="service"
              :changed="changedFields.has('camoufox_path') || changedFields.has('camoufox_version')"
              :env="environmentKey(form.camoufox_path ? 'camoufox_path' : 'camoufox_version')"
              :disabled="form.waa_backend !== 'camoufox'"
            >
              <CamoufoxSource
                role="group"
                aria-labelledby="setting-camoufox-source-label"
                :path="form.camoufox_path"
                :version="form.camoufox_version"
                :builtin-version="config.camoufox_builtin_version"
                :warning="camoufoxWarning"
                :features="camoufoxFeatures"
                :builtin-major="config.camoufox_firefox_major"
                :disabled="form.waa_backend !== 'camoufox'"
                @change="
                  (path, version) => {
                    form.camoufox_path = path
                    form.camoufox_version = version
                  }
                "
              />
            </SettingRow>
          </template>
        </div>
      </div>

      <Transition name="notice">
        <div
          v-if="changedCount > 0"
          ref="unsavedBar"
          class="fixed right-4 bottom-4 left-4 z-40 flex items-center gap-3 rounded-lg border border-line bg-overlay px-4 py-3 shadow-2xl shadow-black/50 md:left-auto md:min-w-[26rem]"
          role="region"
          :aria-label="t('settings.unsavedBar')"
        >
          <span class="flex-1 text-sm text-gray-300">
            {{
              t(changedCount === 1 ? 'settings.unsavedCountOne' : 'settings.unsavedCount').replace(
                '{count}',
                String(changedCount),
              )
            }}
          </span>
          <button
            type="button"
            class="rounded-md px-3 py-1.5 text-sm text-gray-400 transition hover:bg-raised hover:text-white"
            :disabled="saving"
            @click="resetForm(config)"
          >
            {{ t('settings.discard') }}
          </button>
          <button
            class="flex items-center gap-2 rounded-md bg-blue-600 px-4 py-1.5 text-sm font-medium text-white transition hover:bg-blue-500 disabled:opacity-50"
            type="submit"
            :disabled="saving"
          >
            <UiIcon v-if="saving" name="spinner" :size="14" />
            {{ t('common.save') }}
          </button>
        </div>
      </Transition>
    </form>
    <DetailDialog
      :open="restartDialog"
      :title="t('settings.restartTitle')"
      narrow
      @close="restartDialog = false"
    >
      <p class="leading-6 text-gray-300">{{ t('settings.pendingService') }}</p>
      <p
        class="mt-2 leading-6"
        :class="activeRequests > 0 ? 'text-amber-300' : 'text-gray-400'"
        data-restart-impact
      >
        {{ restartImpact }}
      </p>
      <div class="mt-5 flex items-center justify-end gap-2">
        <button
          type="button"
          class="rounded border border-line bg-raised px-3 py-1.5 text-sm text-gray-300 transition hover:bg-line"
          @click="restartDialog = false"
        >
          {{ t('settings.restartLater') }}
        </button>
        <button
          type="button"
          class="rounded bg-blue-600 px-3 py-1.5 text-sm font-medium text-white transition hover:bg-blue-500"
          @click="restartService"
        >
          {{ t('settings.restartService') }}
        </button>
      </div>
    </DetailDialog>
  </section>
</template>
