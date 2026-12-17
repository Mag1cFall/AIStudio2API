<script setup lang="ts">
import {
  computed,
  onActivated,
  onDeactivated,
  onUnmounted,
  reactive,
  ref,
  useTemplateRef,
  watch,
} from 'vue'
import {
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuPortal,
  DropdownMenuRoot,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  FocusScope,
} from 'reka-ui'
import { api, ApiError } from '@/api'
import { useDownloadProgress, waitsForCamoufox } from '@/camoufox'
import { copyText } from '@/clipboard'
import { useConsole } from '@/console'
import { elapsedText, serverTime, useSecondClock } from '@/elapsed'
import { clearSearchOnEscape } from '@/keyboard'
import { useI18n, type TranslationKey } from '@/i18n'
import { useImportCandidates } from '@/importCandidates'
import { usePaged } from '@/paging'
import { readPreference, writePreference } from '@/preference'
import { maskedProxy } from '@/proxy'
import type {
  Account,
  AccountDraft,
  AccountRefresh,
  AccountState,
  AccountTask,
  AccountTaskItem,
  PreparationStatus,
  ChromeImportProfile,
  Cooldown,
  CookieBrowser,
  Model,
  PairingToken,
} from '@/types'
import type { IconName } from '@/icons'
import AccountEnvironmentFields from './AccountEnvironmentFields.vue'
import AccountModelsDialog from './AccountModelsDialog.vue'
import AccountExits from './AccountExits.vue'
import AutoDismissRow from './AutoDismissRow.vue'
import CamoufoxProgressBar from './CamoufoxProgressBar.vue'
import DetailDialog from './DetailDialog.vue'
import DisclosureChevron from './DisclosureChevron.vue'
import ImportFilterBar, {
  isProTier,
  tierBadgeClass,
  type ImportFilterKind,
} from './ImportFilterBar.vue'
import LinkedText from './LinkedText.vue'
import LoginViewer from './LoginViewer.vue'
import StagedRefreshIcon from './StagedRefreshIcon.vue'
import UiCollapse from './UiCollapse.vue'
import UiIcon from './UiIcon.vue'
import UiPager from './UiPager.vue'
import UiSelect, { keepSelected } from './UiSelect.vue'

// CookieCandidate 是 Cookie 中识别出的账户，source 为所在 Cookie 来源的序号
type CookieCandidate = CookieBrowser & { source: number }

const props = defineProps<{
  accounts: Account[]
  tasks: AccountTask[]
  loading: boolean
  error: string
  // chromeImport 表示服务所在平台能从 Chrome 导入账户
  chromeImport: boolean
  // camoufox 是 Camoufox 的准备状态，浏览器登录等待下载时在任务行显示进度
  camoufox: PreparationStatus | undefined
  models: Model[]
  cooldowns: Cooldown[]
}>()

const emit = defineEmits<{
  refresh: []
  updated: [account: Account]
  notice: [message: string, tone: 'success' | 'error']
  delete: [accounts: Account[]]
}>()

const { t, locale, errorText, logText } = useI18n()
const { commitDelete } = useConsole()
const defaultAccountLocale = navigator.language
const showEditor = ref(false)
const showBrowserLogin = ref(false)
const showChromeImport = ref(false)
const showCookieImport = ref(false)
const cookieText = ref('')
// cookieFiles 是粘贴 Cookie 对话框中选择的 Cookie 文件，选择后代替粘贴的文本，每个文件单独识别与导入
const cookieFiles = ref<{ name: string; text: string }[]>([])
const cookieFileInput = useTemplateRef<HTMLInputElement>('cookieFileInput')
const cookieCandidates = ref<CookieCandidate[]>([])
const selectedCookieUsers = ref<string[]>([])
const discoveringCookies = ref(false)
const cookieLookupStartedAt = ref(0)
// cookieDiscoveryError 是最近一次识别失败的原因，来自文件时以文件名开头
const cookieDiscoveryError = ref('')
// cookieDiscovery 是识别的序号，Cookie 变化后较早开始的识别结果被丢弃
let cookieDiscovery = 0
let cookieDiscoveryTimer: number | undefined
const showBrowserImport = ref(false)
const moreSettingsOpen = ref(false)
watch([showCookieImport, showBrowserImport], () => (moreSettingsOpen.value = false))
const cookieBrowsers = ref<CookieBrowser[]>([])
const scanningBrowsers = ref(false)
const browserLookupStartedAt = ref(0)
const selectedBrowsers = ref<string[]>([])
const editingAccountID = ref('')
const pendingAction = ref('')
const loadingChromeProfiles = ref(false)
const chromeLoadError = ref('')
let chromeLoadSeq = 0
const showPairingDialog = ref(false)
const loadingPairing = ref(false)
const pairingError = ref('')
let pairingLoadSeq = 0
// refreshingOne 是单独立即刷新中的账户
const refreshingOne = reactive(new Set<string>())
const refreshTasks = computed(() =>
  props.tasks.filter((task) => task.kind === 'refresh' && task.state === 'running'),
)
function refreshTaskAccounts(state: AccountTaskItem['state']): string[] {
  return refreshTasks.value.flatMap((task) =>
    task.items.filter((item) => item.state === state).map((item) => item.label),
  )
}
const refreshing = computed(() => new Set([...refreshingOne, ...refreshTaskAccounts('running')]))
// submitted 是已提交刷新、服务端任务还没有经事件流送达的账户
const submitted = reactive(new Set<string>())
const queued = computed(() => new Set([...submitted, ...refreshTaskAccounts('pending')]))
const refreshErrors = reactive(new Map<string, string>())
const refreshTotal = computed(() =>
  refreshTasks.value.reduce((sum, task) => sum + task.items.length, 0),
)
const refreshDone = computed(() =>
  refreshTasks.value.reduce((sum, task) => sum + taskFinished(task), 0),
)
const refreshAllProgress = computed(() =>
  t('accounts.refreshingAll')
    .replace('{done}', String(refreshDone.value))
    .replace('{total}', String(refreshTotal.value)),
)
const toggling = reactive(new Set<string>())
const chromeProfiles = ref<ChromeImportProfile[]>([])
const pairing = ref<PairingToken | null>(null)
// pairingLogin 表示远程添加在新窗口登录，否则导入那台电脑 Chrome 中的账户
const pairingLogin = ref(false)
const copiedPairing = ref(false)
// pairingTimer 在远程添加打开期间于令牌到期时换新
let pairingTimer: number | undefined
function loopbackHost(host: string): boolean {
  const name = host.replace(/^\[|\]$/g, '')
  return name === 'localhost' || name === '::1' || /^127\.\d+\.\d+\.\d+$/.test(name)
}
// pairingSystem 是运行命令的电脑的系统，在手机上打开本页时默认 Windows
const pairingSystem = ref<'windows' | 'unix'>(
  /Windows|Android|iPhone|iPad/.test(navigator.userAgent) ? 'windows' : 'unix',
)
// pairingLoopback 表示本页经本机地址打开，命令中的地址只在这台设备上有效
const pairingLoopback = loopbackHost(window.location.hostname)
const pairingAddress = ref(window.location.origin)
const pairingCommand = computed(
  () =>
    `${pairingSystem.value === 'windows' ? 'cmd /c start /wait aistudio2api.exe' : './aistudio2api'} setup --remote ${pairingAddress.value.trim()} --token ${pairing.value?.token}${pairingLogin.value ? ' --login' : ''}`,
)
// pairingInsecure 表示命令中的地址不是本机地址却未使用 HTTPS，setup 会拒绝这样的地址
const pairingInsecure = computed(() => {
  const host = /^http:\/\/(\[[^\]]+\]|[^/:]+)/i.exec(pairingAddress.value.trim())?.[1]
  return host !== undefined && !loopbackHost(host)
})
const addMenuOpen = ref(false)
const selectedChromeProfiles = ref<string[]>([])
const chromeTiers = reactive(
  new Map<string, { tier?: string; restricted?: string; error?: string }>(),
)
const chromeCheckingIDs = reactive(new Set<string>())
const probingChromeTiers = ref(false)
const chromeTierDone = ref(0)
const chromeTierTotal = ref(0)
let chromeTierController: AbortController | undefined

function chromeTierOf(profile: ChromeImportProfile): string {
  return chromeTiers.get(profile.id)?.tier ?? profile.benefit_tier ?? ''
}

function chromeRestrictedOf(profile: ChromeImportProfile): string {
  return profile.restricted || chromeTiers.get(profile.id)?.restricted || ''
}

function chromeProfileLabel(profile: ChromeImportProfile): string {
  const parts = [profile.display_name.trim(), profile.profile.trim()].filter(Boolean)
  return [...new Set(parts)].join(' · ')
}

const {
  search: chromeSearch,
  filter: chromeFilter,
  counts: chromeFilterCounts,
  filtered: filteredChromeProfiles,
  visibleSelectable: visibleImportableChromeProfiles,
  allSelected: allChromeProfilesSelected,
  toggleAll: toggleAllChromeProfiles,
  reset: resetChromeFilter,
} = useImportCandidates(chromeProfiles, selectedChromeProfiles, {
  key: (profile) => profile.id,
  matches: (profile, needle) =>
    profile.email.toLowerCase().includes(needle) ||
    profile.display_name.toLowerCase().includes(needle) ||
    profile.profile.toLowerCase().includes(needle),
  imported: (profile) => Boolean(profile.imported),
  pro: (profile) => isProTier(chromeTierOf(profile)),
  selectable: (profile) => chromeRestrictedOf(profile) === '',
})

const hasUncheckedChromeTiers = computed(() =>
  chromeProfiles.value.some(
    (profile) =>
      chromeRestrictedOf(profile) === '' &&
      chromeTierOf(profile) === '' &&
      !chromeTiers.get(profile.id)?.error,
  ),
)

// probeChromeTiers 按需并发流式检测 Chrome 候选行的 AI Studio 权益，forceAll 为真时在全部已检时重新检测
async function probeChromeTiers(forceAll = false): Promise<void> {
  if (probingChromeTiers.value) return
  let targets = chromeProfiles.value.filter(
    (profile) =>
      chromeRestrictedOf(profile) === '' &&
      chromeTierOf(profile) === '' &&
      !chromeTiers.get(profile.id)?.error,
  )
  if (targets.length === 0 && forceAll) {
    targets = chromeProfiles.value.filter((profile) => chromeRestrictedOf(profile) === '')
    for (const target of targets) chromeTiers.delete(target.id)
  }
  if (targets.length === 0) return
  chromeTierController?.abort()
  const controller = new AbortController()
  chromeTierController = controller
  probingChromeTiers.value = true
  chromeTierDone.value = 0
  chromeTierTotal.value = targets.length
  chromeCheckingIDs.clear()
  for (const target of targets) chromeCheckingIDs.add(target.id)
  try {
    await api.checkChromeImportTiers(
      targets.map((target) => target.id),
      accountEnvironment.proxy,
      (item) => {
        chromeCheckingIDs.delete(item.id)
        chromeTierDone.value++
        chromeTiers.set(item.id, {
          ...(item.benefit_tier ? { tier: item.benefit_tier } : {}),
          ...(item.restricted ? { restricted: item.restricted } : {}),
          ...(item.error ? { error: item.error } : {}),
        })
        if (item.restricted) {
          selectedChromeProfiles.value = selectedChromeProfiles.value.filter((id) => id !== item.id)
        }
      },
      controller.signal,
    )
  } catch (error) {
    if (!controller.signal.aborted) actionError(error)
  } finally {
    if (chromeTierController === controller) {
      chromeTierController = undefined
      probingChromeTiers.value = false
      chromeCheckingIDs.clear()
    }
  }
}

function setChromeFilter(next: ImportFilterKind): void {
  chromeFilter.value = next
  if (next === 'pro' && hasUncheckedChromeTiers.value && !probingChromeTiers.value) {
    void probeChromeTiers(false)
  }
}

onUnmounted(() => {
  window.removeEventListener('keydown', closeDialogOnEscape)
  chromeTierController?.abort()
})
// accountEnvironment 是添加账户时的代理、语言与时区，语言与时区留空时按出口位置填写
const accountEnvironment = reactive({
  proxy: '',
  locale: '',
  timezone: '',
})
const draft = reactive<AccountDraft>({
  label: '',
  note: '',
  enabled: true,
  proxy: '',
  locale: defaultAccountLocale,
  timezone: '',
})

// DisplayAccountState 是账户列表与筛选使用的展示状态，区分需要验证与一般服务受限
type DisplayAccountState = AccountState | 'verification_required'

function displayState(account: Account): DisplayAccountState {
  return account.state === 'restricted' && account.verification_required
    ? 'verification_required'
    : account.state
}

const stateKeys: Record<DisplayAccountState, TranslationKey> = {
  ready: 'state.ready',
  busy: 'state.busy',
  cooldown: 'state.cooldown',
  auth_required: 'state.auth_required',
  verification_required: 'state.verification_required',
  restricted: 'state.restricted',
  unavailable: 'state.unavailable',
  disabled: 'state.disabled',
}
const stateTone: Record<DisplayAccountState, string> = {
  ready: 'bg-green-400/10 text-green-400',
  busy: 'bg-blue-400/10 text-blue-400',
  cooldown: 'bg-yellow-400/10 text-yellow-400',
  auth_required: 'bg-red-400/10 text-red-400',
  verification_required: 'bg-amber-400/10 text-amber-400',
  restricted: 'bg-red-400/10 text-red-400',
  unavailable: 'bg-red-400/10 text-red-400',
  disabled: 'bg-gray-500/10 text-gray-500',
}
const accountIconClass =
  'flex size-7 items-center justify-center rounded text-gray-400 transition hover:bg-line disabled:opacity-50'
const reasonClass =
  'shrink-0 text-xs text-gray-400 underline underline-offset-2 transition hover:text-gray-200'
const transitionTitles: Record<NonNullable<Account['transition']>, TranslationKey> = {
  draining: 'accounts.stageDisabling',
  syncing: 'accounts.stageSyncing',
  saving: 'accounts.stageSaving',
  refreshing: 'accounts.stageRefreshing',
}
const stepLabels: Record<NonNullable<Account['transition_step']>, TranslationKey> = {
  waiting: 'accounts.waiting',
  catalog: 'accounts.refreshCatalog',
  verifying: 'accounts.refreshVerifying',
}
// transitionSizer 是停用时等待在途请求的文字，宽屏下各行按它留出位置（上限 18rem），操作出现时状态列宽度不变，更长的文字截断
const transitionSizer = computed(
  () =>
    `${t('accounts.stageDisabling')} · ${t('accounts.waitingRequests').replace('{count}', '88')}`,
)
// reasonKeys 是状态旁说明按钮的文字，宽屏下各行按最长的一项留出位置，按钮出现时状态列宽度不变
const reasonKeys: TranslationKey[] = [
  'accounts.reason',
  'accounts.refreshFailed',
  'accounts.syncFailed',
]

const now = useSecondClock(
  () =>
    props.accounts.some((account) => account.transition !== undefined) ||
    props.tasks.some((task) => task.state === 'running') ||
    discoveringCookies.value ||
    scanningBrowsers.value,
)

// elapsedSizer 是 888 秒的已用时间文字，已用时间按它留出位置
const elapsedSizer = computed(() => elapsedText(0, 888000, locale.value))

// elapsedSince 返回从 start 到现在的已用时间文字，start 为毫秒时间戳
function elapsedSince(start: number): string {
  return elapsedText(start, now.value, locale.value)
}

// transitionStep 格式化后台操作当前步骤
// 停用收尾无 step 时显示在途请求数或“正在收尾”，有步骤序号时附带 index/total
function transitionStep(account: Account): string {
  const step = account.transition_step
  const requests =
    account.active_requests > 0
      ? t('accounts.waitingRequests').replace('{count}', String(account.active_requests))
      : ''
  if (step === undefined) {
    return account.transition === 'draining' ? requests || t('accounts.finishing') : ''
  }
  const text = step === 'waiting' && requests ? requests : t(stepLabels[step])
  return account.transition_index && account.transition_total
    ? `${text} ${account.transition_index}/${account.transition_total}`
    : text
}

function transitionTitle(account: Account): string {
  return t(transitionTitles[account.transition!])
}

// transitionLabel 返回宽屏状态按钮上的后台操作文字：读取目录与核对验证两步只写步骤，其余写操作与步骤
function transitionLabel(account: Account): string {
  const step = account.transition_step
  return step === 'catalog' || step === 'verifying'
    ? transitionStep(account)
    : transitionOperation(account)
}

function transitionElapsed(account: Account): string {
  return account.transition_since === undefined
    ? ''
    : elapsedSince(serverTime(account.transition_since))
}

function transitionOperation(account: Account): string {
  return [transitionTitle(account), transitionStep(account)].filter(Boolean).join(' · ')
}

function transitionText(account: Account): string {
  return [transitionOperation(account), transitionElapsed(account)].filter(Boolean).join(' · ')
}

const modelsAccountID = ref('')
const modelsTrigger = ref<HTMLElement | null>(null)
const modelsAccount = computed(() =>
  props.accounts.find((account) => account.id === modelsAccountID.value),
)

function openModels(account: Account, event: MouseEvent): void {
  modelsTrigger.value = event.currentTarget as HTMLElement
  modelsAccountID.value = account.id
}

const search = ref('')
const selectedState = ref('')
const selectedTier = ref('')
const selectedEgress = ref('*')
const states = computed(() =>
  keepSelected(
    [...new Set(props.accounts.map((account) => displayState(account)))],
    selectedState.value,
    '',
  ),
)
const tiers = computed(() =>
  keepSelected(
    [...new Set(props.accounts.map((account) => account.benefit_tier))],
    selectedTier.value,
    '',
  ),
)
const egresses = computed(() =>
  keepSelected(
    [...new Set(props.accounts.map((account) => account.egress))],
    selectedEgress.value,
    '*',
  ),
)

type SortKey = 'name' | 'added' | 'state' | 'tier'

const sortKeys: SortKey[] = ['name', 'added', 'state', 'tier']

const sortLabels: Record<SortKey, TranslationKey> = {
  name: 'accounts.sortName',
  added: 'accounts.sortAdded',
  state: 'accounts.sortState',
  tier: 'accounts.sortTier',
}

const sortDirections: Record<SortKey, { asc: TranslationKey; desc: TranslationKey }> = {
  name: { asc: 'accounts.sortNameAsc', desc: 'accounts.sortNameDesc' },
  added: { asc: 'accounts.sortAddedAsc', desc: 'accounts.sortAddedDesc' },
  state: { asc: 'accounts.sortStateAsc', desc: 'accounts.sortStateDesc' },
  tier: { asc: 'accounts.sortTierAsc', desc: 'accounts.sortTierDesc' },
}

// tierRank 是按等级排序时各等级的先后，高等级在前（与后端 benefitTierPriority 顺序一致）
const tierRank: Record<string, number> = { Ultra: 0, Pro: 1, Plus: 2, Free: 3 }

// stateRank 是按状态排序时各状态的先后，需要用户处理的在前
const stateRank: Record<DisplayAccountState, number> = {
  auth_required: 0,
  verification_required: 1,
  restricted: 2,
  unavailable: 3,
  cooldown: 4,
  disabled: 5,
  busy: 6,
  ready: 7,
}

const sort = ref<{ key: SortKey; descending: boolean }>(
  readPreference(
    'accounts.sort',
    { key: 'name' as SortKey, descending: false },
    (value) =>
      typeof value === 'object' &&
      value !== null &&
      sortKeys.includes((value as { key?: SortKey }).key as SortKey) &&
      typeof (value as { descending?: unknown }).descending === 'boolean',
  ),
)
watch(sort, (value) => writePreference('accounts.sort', value), { deep: true })

function accountAddedTime(account: Account): number {
  if (!account.added_at) return 0
  const parsed = Date.parse(account.added_at)
  return Number.isNaN(parsed) ? 0 : parsed
}

function toggleSort(key: SortKey): void {
  sort.value =
    sort.value.key === key
      ? { key, descending: !sort.value.descending }
      : { key, descending: key === 'added' }
}

function sortDirectionKey(key: SortKey, descending: boolean): TranslationKey {
  return descending ? sortDirections[key].desc : sortDirections[key].asc
}

function addedDateText(account: Account): string {
  const timestamp = accountAddedTime(account)
  if (timestamp === 0) return ''
  return t('accounts.addedDate').replace(
    '{date}',
    new Date(timestamp).toLocaleDateString(locale.value, {
      year: 'numeric',
      month: 'numeric',
      day: 'numeric',
    }),
  )
}

const visibleAccounts = computed(() => {
  const needle = search.value.trim().toLowerCase()
  return props.accounts.filter(
    (account) =>
      (account.label.toLowerCase().includes(needle) ||
        account.id.toLowerCase().includes(needle) ||
        (account.note ?? '').toLowerCase().includes(needle)) &&
      (selectedState.value === '' || displayState(account) === selectedState.value) &&
      (selectedTier.value === '' || account.benefit_tier === selectedTier.value) &&
      (selectedEgress.value === '*' || account.egress === selectedEgress.value),
  )
})
const sortedAccounts = computed(() => {
  const { key, descending } = sort.value
  const dir = descending ? -1 : 1
  return [...visibleAccounts.value].sort((left, right) => {
    if (key === 'added') {
      const diff = accountAddedTime(left) - accountAddedTime(right)
      return diff !== 0 ? diff * dir : left.label.localeCompare(right.label)
    }
    if (key === 'tier') {
      const leftRank = tierRank[left.benefit_tier]
      const rightRank = tierRank[right.benefit_tier]
      if (leftRank === undefined && rightRank === undefined)
        return left.label.localeCompare(right.label)
      if (leftRank === undefined) return 1
      if (rightRank === undefined) return -1
      const diff = leftRank - rightRank
      return diff !== 0 ? diff * dir : left.label.localeCompare(right.label)
    }
    if (key === 'state') {
      const diff = stateRank[displayState(left)] - stateRank[displayState(right)]
      return diff !== 0 ? diff * dir : left.label.localeCompare(right.label)
    }
    return left.label.localeCompare(right.label) * dir
  })
})
const {
  page: accountPage,
  pages: accountPages,
  paged: pagedAccounts,
} = usePaged(sortedAccounts, 50)
const accountList = ref<HTMLElement>()
watch(
  [search, selectedState, selectedTier, selectedEgress, sort],
  () => {
    accountPage.value = 1
    accountList.value?.scrollTo({ top: 0 })
  },
  { deep: true },
)
watch(accountPage, () => accountList.value?.scrollTo({ top: 0 }))

const selected = reactive(new Set<string>())
const selectedAccounts = computed(() =>
  visibleAccounts.value.filter((account) => selected.has(account.id)),
)
const allSelected = computed(
  () =>
    selectedAccounts.value.length > 0 &&
    selectedAccounts.value.length === visibleAccounts.value.length,
)
const someSelected = computed(() => selectedAccounts.value.length > 0 && !allSelected.value)

function toggleAccountSelected(accountID: string): void {
  if (selected.has(accountID)) selected.delete(accountID)
  else selected.add(accountID)
}

// toggleRowSelected 点击账户行时勾选或取消该账户，点击行内控件与拖选文字时不切换
function toggleRowSelected(account: Account, event: MouseEvent): void {
  const path = event.composedPath()
  if (path.some((node) => node instanceof Element && node.matches('button, a, input'))) return
  if (!getSelection()!.isCollapsed) return
  toggleAccountSelected(account.id)
}

function toggleAllSelected(): void {
  if (allSelected.value) for (const account of visibleAccounts.value) selected.delete(account.id)
  else for (const account of visibleAccounts.value) selected.add(account.id)
}

function bulkDisabled(enabled: boolean): boolean {
  return selectedAccounts.value.every((account) => account.enabled === enabled)
}

async function bulkSetEnabled(enabled: boolean): Promise<void> {
  const targets = selectedAccounts.value.filter((account) => account.enabled !== enabled)
  selected.clear()
  const results = await Promise.allSettled(
    targets.map((account) => updateEnabled(account, enabled)),
  )
  const failed = results.filter((result) => result.status === 'rejected').length
  emit('refresh')
  emit(
    'notice',
    t(enabled ? 'accounts.bulkEnabled' : 'accounts.bulkDisabled')
      .replace('{count}', String(targets.length - failed))
      .replace('{failed}', String(failed)),
    failed === 0 ? 'success' : 'error',
  )
}

function bulkRefresh(): void {
  void refreshAccounts(selectedAccounts.value.filter((account) => account.enabled))
  selected.clear()
}

function bulkDelete(): void {
  emit('delete', [...selectedAccounts.value])
  selected.clear()
}

// reason 是悬窗中显示的账户或任务、原因类别与完整原因，syncError 是同时存在的目录同步失败原因
const reason = ref<{
  title: string
  kind: string
  text: string
  restricted?: boolean
  verificationRequired?: boolean
  syncError?: string | undefined
} | null>(null)

function accountSummary(account: Account): string {
  const joined = sort.value.key === 'added' ? addedDateText(account) : ''
  return [
    ...(joined ? [joined] : []),
    account.benefit_tier === 'Unknown' ? t('accounts.tierUnknown') : account.benefit_tier,
    account.egress ? maskedProxy(account.egress) : t('accounts.direct'),
    account.locale,
    account.timezone,
    ...(account.pairing_renewed_at
      ? [
          t('accounts.pairingRenewed').replace(
            '{time}',
            new Date(account.pairing_renewed_at).toLocaleString(locale.value, {
              month: 'numeric',
              day: 'numeric',
              hour: '2-digit',
              minute: '2-digit',
              hour12: false,
            }),
          ),
        ]
      : []),
  ].join(' · ')
}

function actionError(error: unknown): void {
  emit('notice', errorText(error), 'error')
}

async function runAction(key: string, action: () => Promise<void>): Promise<void> {
  pendingAction.value = key
  try {
    await action()
  } catch (error) {
    actionError(error)
  } finally {
    pendingAction.value = ''
  }
}

// addMenuTrigger 与 modalTrigger 记录打开自写弹窗的触发按钮，关闭弹窗后把焦点放回原按钮
let addMenuTrigger: HTMLElement | null = null
let modalTrigger: HTMLElement | null = null

function rememberAddTrigger(event: Event): void {
  if (event.currentTarget instanceof HTMLElement) addMenuTrigger = event.currentTarget
}

function openEmptyAddMenu(event: MouseEvent): void {
  rememberAddTrigger(event)
  addMenuOpen.value = true
}

function anyModalOpen(): boolean {
  return (
    showEditor.value ||
    showBrowserLogin.value ||
    showChromeImport.value ||
    showCookieImport.value ||
    showBrowserImport.value ||
    showPairingDialog.value
  )
}

// captureAddModalTrigger 在经添加菜单打开弹窗时记下菜单触发按钮（弹窗之间切换时保留原触发按钮）
function captureAddModalTrigger(): void {
  if (modalTrigger === null) {
    modalTrigger =
      addMenuTrigger ??
      (document.activeElement instanceof HTMLElement ? document.activeElement : null)
  }
}

// restoreModalFocus 仅在全部自写弹窗关闭后恢复焦点，弹窗间直接切换时不归还
function restoreModalFocus(event: Event): void {
  if (anyModalOpen()) {
    event.preventDefault()
    return
  }
  const target = modalTrigger
  modalTrigger = null
  if (target?.isConnected) {
    event.preventDefault()
    target.focus()
  }
}

function beginEdit(account: Account, event?: MouseEvent): void {
  modalTrigger =
    event?.currentTarget instanceof HTMLElement
      ? event.currentTarget
      : document.activeElement instanceof HTMLElement
        ? document.activeElement
        : null
  editingAccountID.value = account.id
  draft.label = account.label
  draft.note = account.note ?? ''
  draft.enabled = account.enabled
  draft.proxy = account.proxy
  draft.locale = account.locale
  draft.timezone = account.timezone
  showEditor.value = true
}

let overlayPressed: EventTarget | null = null

function pressOverlay(event: PointerEvent): void {
  overlayPressed = event.target === event.currentTarget ? event.currentTarget : null
}

// dismissOverlay 在按下与松开都直接落在遮罩上时执行 close，对话框内开始的拖选在遮罩上松开不关闭
function dismissOverlay(event: MouseEvent, close: () => void): void {
  if (overlayPressed === event.currentTarget && event.target === event.currentTarget) close()
  overlayPressed = null
}

// closeDialogOnEscape 在按下 Esc 且事件未被页内控件处理时关闭打开的弹窗，进行中的操作由各关闭函数拦下
function closeDialogOnEscape(event: KeyboardEvent): void {
  if (event.key !== 'Escape' || event.defaultPrevented || event.isComposing) return
  if (showEditor.value) closeEditor()
  else if (showBrowserLogin.value) closeBrowserLogin()
  else if (showChromeImport.value) closeChromeImport()
  else if (showCookieImport.value) closeCookieImport()
  else if (showBrowserImport.value) closeBrowserImport()
  else if (showPairingDialog.value) closePairing()
}
// panelActive 表示当前位于账户页，切到其他页时隐藏传送到浮层栈的任务列表
const panelActive = ref(true)
onActivated(() => {
  panelActive.value = true
  window.addEventListener('keydown', closeDialogOnEscape)
})
onDeactivated(() => {
  panelActive.value = false
  window.removeEventListener('keydown', closeDialogOnEscape)
})

function closeEditor(): void {
  saveController?.abort()
  showEditor.value = false
  editingAccountID.value = ''
}

async function openBrowserLogin(): Promise<void> {
  captureAddModalTrigger()
  await commitDelete()
  showBrowserLogin.value = true
}

function closeBrowserLogin(): void {
  if (pendingAction.value === 'browser-login') return
  showBrowserLogin.value = false
}

const { percent: camoufoxPercent, sizeText: camoufoxSize } = useDownloadProgress(
  () => props.camoufox,
)

function taskStatus(task: AccountTask): string {
  if (waitsForCamoufox(task, props.camoufox)) {
    if (!camoufoxSize.value) return t('accounts.downloadingBrowser')
    return camoufoxPercent.value === null
      ? camoufoxSize.value
      : `${camoufoxSize.value} · ${camoufoxPercent.value}%`
  }
  const step = task.items.length === 1 ? taskStep(task.items[0]!) : ''
  return [step, taskElapsed(task)].filter(Boolean).join(' · ')
}

// listedTasks 是任务列表显示的账户任务，刷新任务的进度显示在刷新全部按钮与账户行
const listedTasks = computed(() => props.tasks.filter((task) => task.kind !== 'refresh'))

const taskTitles: Record<AccountTask['kind'], TranslationKey> = {
  login: 'accounts.browserLogin',
  relogin: 'common.relogin',
  verify: 'accounts.verifyAccount',
  chrome: 'accounts.importChrome',
  cookies: 'accounts.pasteCookie',
  browser: 'accounts.readBrowser',
  refresh: 'accounts.refreshAll',
}

// taskStates 是任务中账户各状态的读屏文字
const taskStates: Record<AccountTaskItem['state'], TranslationKey> = {
  pending: 'accounts.queued',
  running: 'accounts.taskRunning',
  done: 'accounts.taskDone',
  failed: 'accounts.taskFailed',
}

const taskSteps: Record<NonNullable<AccountTaskItem['step']>, TranslationKey> = {
  login: 'accounts.liveWaiting',
  reading: 'accounts.taskReading',
  checking: 'accounts.taskChecking',
  saving: 'accounts.taskSaving',
  verifying: 'accounts.refreshVerifying',
  verify: 'accounts.liveVerifying',
}

function taskStep(item: AccountTaskItem): string {
  return item.step === undefined ? '' : t(taskSteps[item.step])
}

function taskElapsed(task: AccountTask): string {
  return elapsedSince(serverTime(task.started_at))
}

function taskFinished(task: AccountTask): number {
  return task.items.filter((item) => item.state === 'done' || item.state === 'failed').length
}

function taskError(item: AccountTaskItem): string {
  return errorText(new ApiError(item.error ?? '', 0, item.code ?? ''))
}

function showTaskError(task: AccountTask, item: AccountTaskItem): void {
  reason.value = {
    title: item.label || t(taskTitles[task.kind]),
    kind: `${t(taskTitles[task.kind])} · ${t('accounts.taskFailed')}`,
    text: taskError(item),
  }
}

// showTaskNote 显示进行中的账户最近一次核对验证状态没有成功的原因与可以做的操作
function showTaskNote(task: AccountTask, item: AccountTaskItem): void {
  reason.value = {
    title: item.label || t(taskTitles[task.kind]),
    kind: `${t(taskTitles[task.kind])} · ${t('accounts.verifyCheckFailed')}`,
    text: `${errorText(new ApiError(item.note ?? '', 0, ''))}\n\n${t('accounts.verifyCheckNext')}`,
  }
}

// dismissTask 取消进行中的任务或关闭已结束的任务
async function dismissTask(task: AccountTask): Promise<void> {
  try {
    await api.dismissAccountTask(task.id)
  } catch (error) {
    actionError(error)
  }
}

const downloadingRelogins = computed(
  () =>
    new Set(
      props.tasks
        .filter((task) => task.kind === 'relogin' && waitsForCamoufox(task, props.camoufox))
        .map((task) => task.items[0]!.label),
    ),
)

const downloadingVerifications = computed(
  () =>
    new Set(
      props.tasks
        .filter((task) => task.kind === 'verify' && waitsForCamoufox(task, props.camoufox))
        .map((task) => task.items[0]!.label),
    ),
)

const reloggingAccounts = computed(
  () =>
    new Set(
      props.tasks
        .filter((task) => task.kind === 'relogin' && task.state === 'running')
        .map((task) => task.items[0]!.label),
    ),
)

const verifyingAccounts = computed(
  () =>
    new Set(
      props.tasks
        .filter((task) => task.kind === 'verify' && task.state === 'running')
        .map((task) => task.items[0]!.label),
    ),
)

// 任务结束后刷新账户、模型与服务状态
watch(
  () => props.tasks.filter((task) => task.state !== 'running').map((task) => task.id),
  (finished, previous) => {
    if (finished.some((id) => !previous.includes(id))) emit('refresh')
  },
)

const viewerTaskID = ref('')
const viewerTask = computed(() => props.tasks.find((task) => task.id === viewerTaskID.value))

// 登录窗口显示的任务被关闭或登录完成时关闭登录窗口，登录失败时窗口显示原因
watch(viewerTask, (task) => {
  if (task === undefined || task.state === 'done') viewerTaskID.value = ''
})

function newViewID(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) =>
    byte.toString(16).padStart(2, '0'),
  ).join('')
}

function openViewer(task: AccountTask): void {
  if (task.view) viewerTaskID.value = task.id
}

function cancelViewerTask(): void {
  void dismissTask(viewerTask.value!)
  viewerTaskID.value = ''
}

function viewerUnavailable(): void {
  cancelViewerTask()
  emit('notice', t('accounts.liveUnavailable'), 'error')
}

function beginBrowserLogin(): Promise<void> {
  return runAction('browser-login', async () => {
    openViewer(await api.createAccount({ ...accountEnvironment }, newViewID()))
    showBrowserLogin.value = false
  })
}

function showPairing(token: PairingToken): void {
  pairing.value = token
  window.clearTimeout(pairingTimer)
  pairingTimer = window.setTimeout(
    () => void renewPairing(),
    serverTime(token.expires_at) - Date.now(),
  )
}

async function loadPairing(): Promise<void> {
  const sequence = ++pairingLoadSeq
  window.clearTimeout(pairingTimer)
  pairing.value = null
  pairingError.value = ''
  loadingPairing.value = true
  try {
    await commitDelete()
    const token = await api.activePairing().catch((error: unknown) => {
      if (error instanceof ApiError && error.status === 404) return api.createPairing()
      throw error
    })
    if (sequence !== pairingLoadSeq || !showPairingDialog.value) return
    showPairing(token)
  } catch (error) {
    if (sequence === pairingLoadSeq && showPairingDialog.value)
      pairingError.value = errorText(error)
  } finally {
    if (sequence === pairingLoadSeq) loadingPairing.value = false
  }
}

function openPairing(): void {
  captureAddModalTrigger()
  showPairingDialog.value = true
  void loadPairing()
}

// renewPairing 生成新的配对令牌，旧令牌随之失效
function renewPairing(): Promise<void> {
  return runAction('pairing-renew', async () => {
    const token = await api.createPairing()
    if (showPairingDialog.value) showPairing(token)
  })
}

function closePairing(): void {
  pairingLoadSeq++
  window.clearTimeout(pairingTimer)
  showPairingDialog.value = false
  loadingPairing.value = false
  pairingError.value = ''
  pairing.value = null
}

let copyPairingTimer: number | undefined

async function copyPairing(): Promise<void> {
  if (!(await copyText(pairingCommand.value))) return
  copiedPairing.value = true
  window.clearTimeout(copyPairingTimer)
  copyPairingTimer = window.setTimeout(() => (copiedPairing.value = false), 1200)
}

function clearFilters(): void {
  search.value = ''
  selectedState.value = ''
  selectedTier.value = ''
  selectedEgress.value = '*'
}

async function loadChromeProfiles(): Promise<void> {
  const sequence = ++chromeLoadSeq
  chromeProfiles.value = []
  selectedChromeProfiles.value = []
  chromeLoadError.value = ''
  loadingChromeProfiles.value = true
  try {
    await commitDelete()
    const profiles = await api.chromeImportProfiles()
    if (sequence !== chromeLoadSeq || !showChromeImport.value) return
    chromeProfiles.value = profiles
  } catch (error) {
    if (sequence === chromeLoadSeq && showChromeImport.value)
      chromeLoadError.value = errorText(error)
  } finally {
    if (sequence === chromeLoadSeq) loadingChromeProfiles.value = false
  }
}

function openChromeImport(): void {
  captureAddModalTrigger()
  showChromeImport.value = true
  void loadChromeProfiles()
}

function closeChromeImport(): void {
  if (pendingAction.value === 'chrome-import') return
  chromeLoadSeq++
  loadingChromeProfiles.value = false
  chromeLoadError.value = ''
  chromeTierController?.abort()
  chromeTierController = undefined
  probingChromeTiers.value = false
  chromeCheckingIDs.clear()
  chromeTiers.clear()
  resetChromeFilter()
  showChromeImport.value = false
  chromeProfiles.value = []
  selectedChromeProfiles.value = []
}

function importChromeAccounts(): Promise<void> {
  return runAction('chrome-import', async () => {
    const chosen = new Set(selectedChromeProfiles.value)
    await api.importChromeAccounts({
      accounts: chromeProfiles.value
        .filter((profile) => chosen.has(profile.id))
        .map(({ id, email }) => ({ id, email })),
      ...accountEnvironment,
    })
    pendingAction.value = ''
    closeChromeImport()
  })
}

async function openCookieImport(): Promise<void> {
  captureAddModalTrigger()
  await commitDelete()
  showCookieImport.value = true
}

function closeCookieImport(): void {
  if (pendingAction.value === 'cookie-import') return
  resetCookieDiscovery()
  showCookieImport.value = false
  cookieText.value = ''
  cookieFiles.value = []
}

function resetCookieDiscovery(): void {
  cookieDiscovery++
  window.clearTimeout(cookieDiscoveryTimer)
  discoveringCookies.value = false
  cookieDiscoveryError.value = ''
  cookieCandidates.value = []
  selectedCookieUsers.value = []
  resetCookieFilter()
}

function scheduleCookieDiscovery(): void {
  resetCookieDiscovery()
  cookieDiscoveryTimer = window.setTimeout(() => void discoverCookieAccounts(), 400)
}

function cookieSources(): { name: string; text: string }[] {
  return cookieFiles.value.length > 0 ? cookieFiles.value : [{ name: '', text: cookieText.value }]
}

async function readCookieFiles(event: Event): Promise<void> {
  const input = event.target as HTMLInputElement
  cookieFiles.value = await Promise.all(
    [...input.files!].map(async (file) => ({ name: file.name, text: await file.text() })),
  )
  input.value = ''
  void discoverCookieAccounts()
}

function clearCookieFiles(): void {
  cookieFiles.value = []
  scheduleCookieDiscovery()
}

async function discoverCookieAccounts(): Promise<void> {
  resetCookieDiscovery()
  const sequence = cookieDiscovery
  const sources = cookieSources()
  if (sources.every((source) => source.text.trim() === '')) return
  cookieLookupStartedAt.value = Date.now()
  discoveringCookies.value = true
  let failed = ''
  try {
    const found: CookieCandidate[] = []
    for (const [source, item] of sources.entries()) {
      failed = item.name
      const discovered = await api.discoverCookieAccounts({
        cookies: item.text,
        proxy: accountEnvironment.proxy,
      })
      found.push(...discovered.map((candidate) => ({ ...candidate, source })))
    }
    if (sequence !== cookieDiscovery) return
    cookieCandidates.value = found
    selectedCookieUsers.value = defaultCookieUsers.value
  } catch (error) {
    if (sequence === cookieDiscovery)
      cookieDiscoveryError.value =
        failed === '' ? errorText(error) : `${failed}: ${errorText(error)}`
  } finally {
    if (sequence === cookieDiscovery) discoveringCookies.value = false
  }
}

function cookieKey(candidate: CookieCandidate): string {
  return `${candidate.source}:${candidate.auth_user}`
}

const importableCookieCandidates = computed(() =>
  cookieCandidates.value.filter((item) => item.restricted === ''),
)

// defaultCookieUsers 优先默认勾选未导入或需重新登录的账户，全部已导入时全选以便直接更新 Cookie
const defaultCookieUsers = computed(() => {
  const unimported = importableCookieCandidates.value
    .filter((item) => !item.imported || item.sign_in_required)
    .map(cookieKey)
  return unimported.length > 0 ? unimported : importableCookieCandidates.value.map(cookieKey)
})

const {
  search: cookieSearch,
  filter: cookieFilter,
  counts: cookieFilterCounts,
  filtered: filteredCookieCandidates,
  visibleSelectable: visibleImportableCookieCandidates,
  allSelected: allCookieCandidatesSelected,
  toggleAll: toggleAllCookieCandidates,
  reset: resetCookieFilter,
} = useImportCandidates(cookieCandidates, selectedCookieUsers, {
  key: cookieKey,
  matches: (item, needle) =>
    item.email.toLowerCase().includes(needle) ||
    (cookieFiles.value[item.source]?.name ?? '').toLowerCase().includes(needle),
  imported: (item) => item.imported,
  pro: (item) => isProTier(item.benefit_tier),
  selectable: (item) => item.restricted === '',
})

const {
  search: browserSearch,
  filter: browserFilter,
  counts: browserFilterCounts,
  filtered: filteredCookieBrowsers,
  visibleSelectable: visibleImportableBrowsers,
  allSelected: allBrowsersSelected,
  toggleAll: toggleAllBrowsers,
  reset: resetBrowserFilter,
} = useImportCandidates(cookieBrowsers, selectedBrowsers, {
  key: browserKey,
  matches: (item, needle) =>
    item.email.toLowerCase().includes(needle) ||
    item.browser.toLowerCase().includes(needle) ||
    item.address.toLowerCase().includes(needle),
  imported: (item) => item.imported,
  pro: (item) => isProTier(item.benefit_tier),
  selectable: (item) => item.email !== '' && item.error === '' && item.restricted === '',
})

const pasteSteps: TranslationKey[] = ['accounts.pasteStep1', 'accounts.pasteStep2']

async function openBrowserImport(): Promise<void> {
  captureAddModalTrigger()
  await commitDelete()
  showBrowserImport.value = true
  void scanBrowsers()
}

function browserKey(browser: CookieBrowser): string {
  return `${browser.address}#${browser.auth_user}`
}

function browserSummary(browser: CookieBrowser): string {
  if (browser.signed_out) return t('accounts.browserSignedOut')
  return (
    browser.error ||
    [
      browser.browser,
      browser.address,
      browser.email || browser.restricted ? `u/${browser.auth_user}` : '',
    ]
      .filter(Boolean)
      .join(' · ')
  )
}

async function scanBrowsers(): Promise<void> {
  browserLookupStartedAt.value = Date.now()
  scanningBrowsers.value = true
  try {
    cookieBrowsers.value = await api.cookieBrowsers(accountEnvironment.proxy)
    selectedBrowsers.value = cookieBrowsers.value
      .filter(
        (browser) =>
          browser.email !== '' &&
          (!browser.imported || browser.sign_in_required) &&
          browser.error === '' &&
          browser.restricted === '',
      )
      .map((browser) => browserKey(browser))
  } catch (error) {
    actionError(error)
  } finally {
    scanningBrowsers.value = false
  }
}

function closeBrowserImport(): void {
  if (pendingAction.value === 'browser-import') return
  showBrowserImport.value = false
  cookieBrowsers.value = []
  selectedBrowsers.value = []
  resetBrowserFilter()
}

function switchToCookiePaste(): void {
  closeBrowserImport()
  void openCookieImport()
}

// importBrowserAccounts 仅传入代理，语言与时区留空按出口位置填写
function importBrowserAccounts(): Promise<void> {
  return runAction('browser-import', async () => {
    const chosen = new Set(selectedBrowsers.value)
    await api.importCookieAccounts({
      items: cookieBrowsers.value
        .filter((browser) => chosen.has(browserKey(browser)))
        .map((browser) => ({
          email: browser.email,
          cookies: '',
          cdp: browser.address,
          auth_user: browser.auth_user,
        })),
      proxy: accountEnvironment.proxy,
      locale: '',
      timezone: '',
    })
    pendingAction.value = ''
    closeBrowserImport()
  })
}

// addMethods 按常用程度排列添加账户的导入方式
const addMethods = computed<
  {
    label: TranslationKey
    help: TranslationKey
    icon: IconName
    disabled?: boolean
    action: () => void
  }[]
>(() => [
  {
    label: 'accounts.browserLogin',
    help: 'accounts.browserLoginHelp',
    icon: 'login',
    action: () => void openBrowserLogin(),
  },
  {
    label: 'accounts.importChrome',
    help: props.chromeImport ? 'accounts.importChromeHelp' : 'accounts.importChromeUnavailable',
    icon: 'importAccounts',
    disabled: !props.chromeImport,
    action: () => void openChromeImport(),
  },
  {
    label: 'accounts.pasteCookie',
    help: 'accounts.pasteCookieHelp',
    icon: 'cookie',
    action: () => void openCookieImport(),
  },
  {
    label: 'accounts.readBrowser',
    help: 'accounts.readBrowserHelp',
    icon: 'fingerprint',
    action: () => void openBrowserImport(),
  },
  {
    label: 'accounts.remoteAdd',
    help: 'accounts.remoteAddHelp',
    icon: 'remote',
    action: () => void openPairing(),
  },
])

// importCookieAccounts 在账户任务中按来源与会话序号导入勾选的账户并关闭对话框，尚未识别时先识别
async function importCookieAccounts(): Promise<void> {
  if (cookieCandidates.value.length === 0) {
    await discoverCookieAccounts()
    return
  }
  await runAction('cookie-import', async () => {
    const sources = cookieSources()
    const chosen = new Set(selectedCookieUsers.value)
    await api.importCookieAccounts({
      items: cookieCandidates.value
        .filter((item) => chosen.has(cookieKey(item)))
        .map((item) => ({
          email: item.email,
          cookies: sources[item.source]!.text,
          cdp: '',
          auth_user: item.auth_user,
        })),
      ...accountEnvironment,
    })
    pendingAction.value = ''
    closeCookieImport()
  })
}

const reasonCopy = computed(() =>
  [reason.value?.text, reason.value?.syncError].filter(Boolean).join('\n\n'),
)

// savingText 是编辑保存进行中时该账户后台操作的当前步骤与已用时间，保存在等账户的在途请求结束时显示在对话框中
const savingText = computed(() => {
  const account = props.accounts.find((item) => item.id === editingAccountID.value)
  return account?.transition === 'saving' && pendingAction.value.startsWith('edit:')
    ? [transitionStep(account), transitionElapsed(account)].filter(Boolean).join(' · ')
    : ''
})

let saveController: AbortController | undefined

async function saveAccount(): Promise<void> {
  pendingAction.value = `edit:${editingAccountID.value}`
  const controller = new AbortController()
  saveController = controller
  try {
    await api.updateAccount(editingAccountID.value, { ...draft }, controller.signal)
    saveController = undefined
    closeEditor()
    emit('refresh')
    emit('notice', t('accounts.saved'), 'success')
  } catch (error) {
    if (!controller.signal.aborted) actionError(error)
  } finally {
    if (saveController === controller) saveController = undefined
    pendingAction.value = ''
  }
}

async function updateEnabled(account: Account, enabled: boolean): Promise<void> {
  toggling.add(account.id)
  try {
    await api.updateAccount(account.id, {
      label: account.label,
      note: account.note ?? '',
      enabled,
      proxy: account.proxy,
      locale: account.locale,
      timezone: account.timezone,
    })
  } finally {
    toggling.delete(account.id)
  }
}

// changeState 把账户改为就绪或停用：就绪会启用停用的账户并清除服务受限、冷却与需要登录的标记，收尾在后台进行并显示在账户状态上
async function changeState(account: Account, state: 'ready' | 'disabled'): Promise<void> {
  toggling.add(account.id)
  try {
    await api.setAccountState(account.id, state)
    emit('refresh')
  } catch (error) {
    actionError(error)
  } finally {
    toggling.delete(account.id)
  }
}

function loginAccount(account: Account): Promise<void> {
  return runAction(`login:${account.id}`, async () => {
    openViewer(await api.loginAccount(account.id, newViewID()))
  })
}

// verifyAccount 在账户任务中打开浏览器停在验证页完成账户验证
function verifyAccount(account: Account): Promise<void> {
  return runAction(`verify:${account.id}`, async () => {
    openViewer(await api.verifyAccount(account.id, newViewID()))
  })
}

function refreshNotice(result: AccountRefresh, previous: Account['state']): string {
  const state = result.account.state
  if (state === 'restricted') {
    return t('accounts.refreshedRestricted').replace('{name}', result.account.label)
  }
  const change = (before: string, after: string) =>
    before === after ? after : `${before} → ${after}`
  const tier = (value: string) => (value === 'Unknown' ? t('accounts.tierUnknown') : value)
  const unrestricted = previous === 'restricted' && (state === 'ready' || state === 'busy')
  return t(unrestricted ? 'accounts.refreshedUnrestricted' : 'accounts.refreshed')
    .replace('{name}', result.account.label)
    .replace('{tier}', change(tier(result.previous_tier), tier(result.tier)))
    .replace('{models}', change(String(result.previous_models), String(result.models)))
}

async function refreshOne(id: string): Promise<AccountRefresh> {
  refreshingOne.add(id)
  refreshErrors.delete(id)
  try {
    const result = await api.refreshAccount(id)
    emit('updated', result.account)
    return result
  } catch (error) {
    refreshErrors.set(id, errorText(error))
    throw error
  } finally {
    refreshingOne.delete(id)
  }
}

// refreshAccount 立即刷新一个账户，执行期间只禁用该账户的按钮
async function refreshAccount(account: Account): Promise<void> {
  try {
    const result = await refreshOne(account.id)
    emit('refresh')
    emit(
      'notice',
      refreshNotice(result, account.state),
      result.account.state === 'restricted' ? 'error' : 'success',
    )
  } catch (error) {
    actionError(error)
  }
}

async function refreshAccounts(accounts: Account[]): Promise<void> {
  const ids = accounts
    .map((account) => account.id)
    .filter((id) => !refreshing.value.has(id) && !queued.value.has(id))
  if (ids.length === 0) return
  for (const id of ids) submitted.add(id)
  try {
    await api.refreshAccounts(ids)
  } catch (error) {
    for (const id of ids) submitted.delete(id)
    actionError(error)
  }
}

// finishedRefreshes 去重已提示结果的刷新任务，避免关闭前重复弹通知
const finishedRefreshes = new Set<string>()

// 服务端刷新任务经事件流送达后清除本地 submitted 占位，同步各行错误并在任务结束时通知并关闭
watch(
  () => props.tasks.filter((task) => task.kind === 'refresh'),
  (tasks) => {
    for (const task of tasks) {
      for (const item of task.items) {
        submitted.delete(item.label)
        if (item.state === 'running' || item.state === 'done') refreshErrors.delete(item.label)
        if (item.state === 'failed') refreshErrors.set(item.label, taskError(item))
      }
      if (task.state === 'running' || finishedRefreshes.has(task.id)) continue
      finishedRefreshes.add(task.id)
      const failed = task.items.filter((item) => item.state === 'failed').length
      const count = task.items.length - failed
      emit(
        'notice',
        t(count === 1 ? 'accounts.refreshedAllOne' : 'accounts.refreshedAll')
          .replace('{count}', String(count))
          .replace('{failed}', String(failed)),
        failed === 0 ? 'success' : 'error',
      )
      api.dismissAccountTask(task.id).catch(() => undefined)
    }
  },
  { immediate: true },
)
</script>

<template>
  <section
    class="flex min-h-0 flex-1 flex-col overflow-auto max-md:[scrollbar-gutter:stable] md:overflow-hidden"
  >
    <header
      class="page-x flex flex-wrap items-center gap-3 border-b border-line py-4 md:overflow-hidden md:[scrollbar-gutter:stable]"
    >
      <div class="min-w-0 flex-[1_1_16rem]">
        <h2 class="text-xl font-semibold text-white">{{ t('section.accounts.title') }}</h2>
        <p class="mt-1 text-sm text-gray-500">{{ t('section.accounts.description') }}</p>
      </div>
      <div class="ml-auto flex flex-wrap justify-end gap-2">
        <button
          v-tooltip="refreshTotal > 0 ? refreshAllProgress : undefined"
          class="relative isolate flex items-center gap-2 overflow-hidden rounded border border-line bg-raised px-4 py-2 text-sm font-medium text-gray-200 transition hover:bg-line disabled:opacity-50"
          type="button"
          :disabled="refreshTotal > 0 || accounts.length === 0"
          :aria-busy="refreshTotal > 0"
          :aria-describedby="refreshTotal > 0 ? 'refresh-all-progress' : undefined"
          @click="refreshAccounts(accounts.filter((account) => account.enabled))"
        >
          <span
            v-if="refreshTotal > 0"
            class="absolute inset-0 -z-10 origin-left bg-line transition-transform duration-300 motion-reduce:transition-none"
            :style="{ transform: `scaleX(${refreshDone / refreshTotal})` }"
            aria-hidden="true"
          ></span>
          <StagedRefreshIcon v-if="refreshTotal > 0" />
          <UiIcon v-else name="refresh" :size="15" />
          {{ t('accounts.refreshAll') }}
        </button>
        <span v-if="refreshTotal > 0" id="refresh-all-progress" class="sr-only">{{
          refreshAllProgress
        }}</span>
        <DropdownMenuRoot v-model:open="addMenuOpen" :modal="false">
          <DropdownMenuTrigger
            class="flex items-center gap-2 rounded bg-blue-600 px-4 py-2 text-sm font-medium text-white transition hover:bg-blue-500 disabled:opacity-50"
            :disabled="pendingAction !== ''"
            @pointerdown="rememberAddTrigger"
            @keydown="rememberAddTrigger"
          >
            <UiIcon name="add" :size="15" />
            {{ t('accounts.add') }}
            <UiIcon name="chevronDown" :size="14" />
          </DropdownMenuTrigger>
          <DropdownMenuPortal>
            <DropdownMenuContent
              align="end"
              :side-offset="6"
              class="z-[60] max-h-[var(--reka-dropdown-menu-content-available-height)] w-72 max-w-[calc(100vw-2rem)] overflow-y-auto rounded-lg border border-line bg-panel p-1 shadow-xl"
            >
              <DropdownMenuItem
                v-for="item in addMethods"
                :key="item.label"
                :disabled="item.disabled ?? false"
                class="group flex cursor-pointer items-start gap-3 rounded-md px-3 py-2.5 text-left outline-none data-[disabled]:cursor-default data-[highlighted]:bg-raised"
                @select="item.action"
              >
                <UiIcon
                  :name="item.icon"
                  :size="15"
                  class="mt-0.5 shrink-0 text-gray-400 group-data-[disabled]:opacity-50"
                />
                <span class="min-w-0">
                  <span class="block text-sm text-gray-200 group-data-[disabled]:opacity-50">{{
                    t(item.label)
                  }}</span>
                  <span class="block text-xs text-gray-500">{{ t(item.help) }}</span>
                </span>
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenuPortal>
        </DropdownMenuRoot>
      </div>
    </header>
    <div
      class="page-x flex min-h-0 flex-1 flex-col py-4 md:overflow-hidden md:py-8 md:[scrollbar-gutter:stable]"
    >
      <Teleport defer to="#app-float-stack">
        <Transition name="notice">
          <ul
            v-if="listedTasks.length > 0"
            v-show="panelActive"
            class="pointer-events-auto max-h-60 w-full divide-y divide-line/60 overflow-y-auto rounded border border-line-strong bg-panel shadow-xl sm:w-[28rem]"
            :aria-label="t('accounts.tasks')"
          >
            <AutoDismissRow
              v-for="task in listedTasks"
              :key="task.id"
              class="px-4 py-2.5"
              :active="task.state === 'done' && task.items.every((item) => item.state === 'done')"
              @dismiss="dismissTask(task)"
            >
              <div class="flex h-7 items-center gap-2">
                <UiIcon
                  :name="
                    task.state === 'running'
                      ? 'spinner'
                      : task.state === 'done'
                        ? 'success'
                        : 'warning'
                  "
                  :size="15"
                  class="shrink-0"
                  :class="task.state === 'failed' ? 'text-red-400' : 'text-gray-400'"
                />
                <span class="shrink-0 text-sm font-medium whitespace-nowrap text-white">{{
                  t(taskTitles[task.kind])
                }}</span>
                <span
                  v-if="task.items.length > 1"
                  class="grid shrink-0 text-xs text-gray-500 tabular-nums"
                >
                  <span class="invisible [grid-area:1/1]" aria-hidden="true"
                    >{{ task.items.length }}/{{ task.items.length }}</span
                  >
                  <span class="[grid-area:1/1]"
                    >{{ taskFinished(task) }}/{{ task.items.length }}</span
                  >
                </span>
                <span
                  v-if="task.items.length > 1 && task.state === 'running'"
                  v-tooltip.overflow="taskStatus(task)"
                  class="min-w-0 truncate text-xs whitespace-nowrap text-gray-500 tabular-nums"
                  >{{ taskStatus(task) }}</span
                >
                <div class="ml-auto grid shrink-0 place-items-center">
                  <span
                    class="invisible inline-flex h-7 items-center border border-transparent px-2.5 text-xs whitespace-nowrap [grid-area:1/1]"
                    aria-hidden="true"
                    >{{ t('common.cancel') }}</span
                  >
                  <button
                    v-if="task.state === 'running'"
                    type="button"
                    class="inline-flex h-7 w-full items-center justify-center rounded border border-line bg-raised px-2.5 text-xs whitespace-nowrap text-gray-300 transition hover:bg-line [grid-area:1/1]"
                    @click="dismissTask(task)"
                  >
                    {{ t('common.cancel') }}
                  </button>
                  <button
                    v-else
                    v-tooltip="t('common.close')"
                    type="button"
                    class="flex size-7 items-center justify-center justify-self-end rounded text-gray-400 transition hover:bg-line hover:text-gray-200 [grid-area:1/1]"
                    :aria-label="t('common.close')"
                    @click="dismissTask(task)"
                  >
                    <UiIcon name="close" :size="14" />
                  </button>
                </div>
              </div>
              <div
                v-if="task.items.length === 1"
                class="mt-1 flex h-5 items-center gap-x-2 pl-[23px] text-xs"
              >
                <span
                  v-tooltip.overflow="task.items[0]!.label"
                  class="min-w-24 flex-1 basis-0 truncate text-gray-400"
                  >{{ task.items[0]!.label }}</span
                >
                <span
                  v-if="task.state === 'running'"
                  v-tooltip.overflow="taskStatus(task)"
                  class="min-w-0 truncate whitespace-nowrap text-gray-500 tabular-nums"
                  >{{ taskStatus(task) }}</span
                >
                <button
                  v-if="task.items[0]!.state === 'failed'"
                  type="button"
                  :class="reasonClass"
                  @click="showTaskError(task, task.items[0]!)"
                >
                  {{ t('accounts.reason') }}
                </button>
                <button
                  v-else-if="task.items[0]!.state === 'running' && task.items[0]!.note"
                  type="button"
                  :class="reasonClass"
                  @click="showTaskNote(task, task.items[0]!)"
                >
                  {{ t('accounts.verifyCheckFailed') }}
                </button>
                <button
                  v-if="task.state === 'running' && task.view"
                  type="button"
                  class="ml-auto inline-flex h-5 shrink-0 items-center rounded border border-line bg-raised px-2 text-xs whitespace-nowrap text-gray-300 transition hover:bg-line"
                  @click="viewerTaskID = task.id"
                >
                  {{
                    t(
                      task.kind === 'verify' || task.items[0]?.step === 'verify'
                        ? 'accounts.liveShowVerify'
                        : 'accounts.liveShow',
                    )
                  }}
                </button>
              </div>
              <CamoufoxProgressBar
                v-if="waitsForCamoufox(task, camoufox)"
                class="absolute inset-x-4 bottom-1"
                :label="t('accounts.downloadingBrowser')"
                :percent="camoufoxPercent"
                :size-text="camoufoxSize"
              />
              <ul
                v-if="task.items.length > 1"
                class="mt-2 max-h-40 space-y-1 overflow-y-auto border-t border-line/60 pt-2"
              >
                <li
                  v-for="(item, index) in task.items"
                  :key="index"
                  class="flex min-h-[1.125rem] items-center gap-2.5 text-xs"
                >
                  <UiIcon
                    v-if="item.state !== 'pending'"
                    :name="
                      item.state === 'running'
                        ? 'spinner'
                        : item.state === 'done'
                          ? 'check'
                          : 'warning'
                    "
                    :size="13"
                    class="shrink-0"
                    :class="item.state === 'failed' ? 'text-red-400' : 'text-gray-400'"
                  />
                  <span v-else class="w-[13px] shrink-0"></span>
                  <span class="sr-only">{{ t(taskStates[item.state]) }}</span>
                  <span class="flex min-w-0 flex-1 items-center gap-x-2 overflow-hidden">
                    <span
                      v-tooltip.overflow="item.label"
                      class="min-w-0 truncate"
                      :class="item.state === 'pending' ? 'text-gray-500' : 'text-gray-300'"
                      >{{ item.label }}</span
                    >
                    <span
                      v-if="item.state === 'running'"
                      class="flex min-w-0 items-center gap-x-1 text-gray-500"
                    >
                      <span
                        v-if="item.step"
                        v-tooltip.overflow="taskStep(item)"
                        class="min-w-0 truncate"
                        >{{ taskStep(item) }}</span
                      >
                      <span class="shrink-0 tabular-nums"
                        ><template v-if="item.step">· </template>{{ taskElapsed(task) }}</span
                      >
                    </span>
                  </span>
                  <button
                    v-if="item.state === 'failed'"
                    type="button"
                    :class="reasonClass"
                    @click="showTaskError(task, item)"
                  >
                    {{ t('accounts.reason') }}
                  </button>
                </li>
              </ul>
            </AutoDismissRow>
          </ul>
        </Transition>
      </Teleport>
      <div class="mb-3 flex flex-wrap items-center gap-2">
        <input
          v-model="search"
          type="search"
          :aria-label="t('accounts.searchPlaceholder')"
          :placeholder="t('accounts.searchPlaceholder')"
          class="min-w-0 flex-[1_1_12rem] rounded-md border border-line bg-canvas px-3 py-1 text-sm text-white focus:border-blue-500 focus:outline-none"
          @keydown.esc="
            clearSearchOnEscape($event, () => {
              search = ''
            })
          "
        />
        <UiSelect
          v-model="selectedState"
          :aria-label="t('accounts.filterState')"
          class="rounded-md border border-line bg-canvas px-2 py-1.5 text-xs text-gray-200"
        >
          <option value="">{{ t('accounts.allStates') }}</option>
          <option v-for="state in states" :key="state" :value="state">
            {{ t(stateKeys[state]) }}
          </option>
        </UiSelect>
        <UiSelect
          v-model="selectedTier"
          :aria-label="t('accounts.filterTier')"
          class="rounded-md border border-line bg-canvas px-2 py-1.5 text-xs text-gray-200"
        >
          <option value="">{{ t('accounts.allTiers') }}</option>
          <option v-for="tier in tiers" :key="tier" :value="tier">
            {{ tier === 'Unknown' ? t('accounts.tierUnknown') : tier }}
          </option>
        </UiSelect>
        <UiSelect
          v-model="selectedEgress"
          :aria-label="t('accounts.filterEgress')"
          class="max-w-60 rounded-md border border-line bg-canvas px-2 py-1.5 text-xs text-gray-200"
        >
          <option value="*">{{ t('accounts.allEgresses') }}</option>
          <option v-for="egress in egresses" :key="egress" :value="egress">
            {{ egress ? maskedProxy(egress) : t('accounts.direct') }}
          </option>
        </UiSelect>
      </div>
      <AccountExits v-if="accounts.length > 0" :accounts="accounts" />
      <p v-if="error" class="flex items-center gap-2 text-sm text-red-300">
        <UiIcon name="warning" :size="15" class="shrink-0" />{{ error }}
      </p>
      <div v-else-if="loading" class="py-12 text-center text-gray-500">
        {{ t('common.loading') }}
      </div>
      <div
        v-else-if="accounts.length === 0"
        class="rounded border border-line bg-panel py-10 text-center text-gray-500"
      >
        <p class="mb-2">{{ t('accounts.empty') }}</p>
        <p class="text-xs">{{ t('accounts.emptyHint') }}</p>
        <button
          type="button"
          class="mt-4 inline-flex items-center gap-2 rounded bg-blue-600 px-4 py-2 text-sm font-medium text-white transition hover:bg-blue-500 disabled:opacity-50"
          :disabled="pendingAction !== ''"
          @click.stop="openEmptyAddMenu"
        >
          <UiIcon name="add" :size="15" />
          {{ t('accounts.add') }}
        </button>
      </div>
      <div
        v-else-if="visibleAccounts.length === 0"
        class="rounded border border-line bg-panel py-10 text-center text-sm text-gray-500"
      >
        <p>{{ t('accounts.noMatches') }}</p>
        <button
          type="button"
          class="mt-4 rounded-md border border-line px-3 py-1.5 text-xs text-gray-300 hover:bg-raised"
          @click="clearFilters"
        >
          {{ t('usage.filtersClear') }}
        </button>
      </div>
      <div
        v-else
        class="flex min-h-0 flex-1 flex-col overflow-hidden rounded-lg border border-line bg-panel max-md:max-h-[70vh] max-md:shrink-0 max-md:basis-auto"
      >
        <div
          class="flex min-h-10 flex-wrap items-center gap-x-3 gap-y-1.5 border-b border-line px-4 py-1.5 text-xs"
        >
          <label class="flex shrink-0 cursor-pointer items-center gap-3">
            <input
              class="h-4 w-4 shrink-0 accent-blue-600"
              type="checkbox"
              :checked="allSelected"
              :indeterminate.prop="someSelected"
              :aria-label="t('accounts.selectAllRows')"
              @change="toggleAllSelected"
            />
            <span class="whitespace-nowrap text-gray-400 tabular-nums">{{
              selectedAccounts.length > 0
                ? t('accounts.selectedCount').replace('{count}', String(selectedAccounts.length))
                : t(
                    visibleAccounts.length === 1 ? 'accounts.totalCountOne' : 'accounts.totalCount',
                  ).replace('{count}', String(visibleAccounts.length))
            }}</span>
          </label>
          <DropdownMenuRoot v-if="selectedAccounts.length > 0" :modal="false">
            <DropdownMenuTrigger
              class="flex items-center gap-1 rounded bg-raised px-2 py-0.5 text-xs text-gray-200 transition hover:bg-line"
            >
              {{ t('accounts.bulk') }}
              <UiIcon name="chevronDown" :size="13" />
            </DropdownMenuTrigger>
            <DropdownMenuPortal>
              <DropdownMenuContent
                align="start"
                :side-offset="4"
                class="z-[60] min-w-36 rounded-lg border border-line bg-panel p-1 shadow-xl"
              >
                <DropdownMenuItem
                  class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
                  :disabled="bulkDisabled(true)"
                  @select="bulkSetEnabled(true)"
                >
                  <UiIcon name="success" :size="15" />
                  {{ t('common.enable') }}
                </DropdownMenuItem>
                <DropdownMenuItem
                  class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
                  :disabled="bulkDisabled(false)"
                  @select="bulkSetEnabled(false)"
                >
                  <UiIcon name="disable" :size="15" />
                  {{ t('common.disable') }}
                </DropdownMenuItem>
                <DropdownMenuItem
                  class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
                  :disabled="bulkDisabled(false) || refreshTotal > 0"
                  @select="bulkRefresh"
                >
                  <UiIcon name="refresh" :size="15" />
                  {{ t('accounts.refresh') }}
                </DropdownMenuItem>
                <DropdownMenuSeparator class="my-1 h-px bg-line" />
                <DropdownMenuItem
                  class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-red-400 outline-none data-[highlighted]:bg-raised"
                  @select="bulkDelete"
                >
                  <UiIcon name="trash" :size="15" />
                  {{ t('common.delete') }}
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenuPortal>
          </DropdownMenuRoot>
          <div class="ml-auto flex flex-wrap items-center gap-x-3 gap-y-1">
            <span id="account-sort-label" class="whitespace-nowrap text-gray-500">{{
              t('accounts.sort')
            }}</span>
            <span class="h-3 w-px bg-line" aria-hidden="true" />
            <div
              role="group"
              aria-labelledby="account-sort-label"
              class="flex flex-wrap items-center gap-x-3 gap-y-1"
            >
              <button
                v-for="key in sortKeys"
                :key="key"
                v-tooltip="
                  sort.key === key
                    ? t('accounts.sortClickAgain').replace(
                        '{direction}',
                        t(sortDirectionKey(key, !sort.descending)),
                      )
                    : t(sortDirectionKey(key, key === 'added'))
                "
                type="button"
                class="inline-flex items-center gap-1 whitespace-nowrap transition-colors hover:text-gray-200"
                :class="sort.key === key ? 'text-gray-200' : 'text-gray-500'"
                :aria-pressed="sort.key === key"
                :aria-label="
                  sort.key === key
                    ? `${t(sortLabels[key])} · ${t(sortDirectionKey(key, sort.descending))}`
                    : t(sortLabels[key])
                "
                @click="toggleSort(key)"
              >
                {{ t(sortLabels[key]) }}
                <UiIcon
                  v-if="sort.key === key"
                  name="chevronDown"
                  :size="11"
                  :class="sort.descending ? '' : 'rotate-180'"
                />
              </button>
            </div>
          </div>
        </div>
        <div
          ref="accountList"
          class="min-h-0 flex-1 overflow-y-auto [scrollbar-gutter:stable] lg:grid lg:grid-cols-[minmax(0,1fr)_auto_auto_auto] lg:content-start"
        >
          <div
            v-for="account in pagedAccounts"
            :key="account.id"
            class="flex cursor-pointer flex-wrap items-center gap-x-4 gap-y-2 border-b border-line/60 px-4 py-2.5 transition-colors lg:col-span-4 lg:grid lg:grid-cols-subgrid"
            :class="selected.has(account.id) ? 'bg-blue-500/[0.06]' : 'hover:bg-raised/50'"
            @click="toggleRowSelected(account, $event)"
          >
            <div class="flex min-w-0 flex-1 basis-72 items-center gap-3">
              <input
                class="h-4 w-4 shrink-0 accent-blue-600"
                type="checkbox"
                :checked="selected.has(account.id)"
                :aria-label="t('accounts.selectRow').replace('{name}', account.label)"
                @change="toggleAccountSelected(account.id)"
              />
              <div class="min-w-0 flex-1">
                <div class="flex min-w-0 items-center gap-2">
                  <span
                    v-tooltip.overflow="account.label"
                    class="min-w-0 truncate text-sm font-medium text-white"
                    >{{ account.label }}</span
                  >
                  <span
                    v-if="account.note"
                    v-tooltip.overflow="account.note"
                    class="max-w-[min(45%,13rem)] shrink-0 truncate rounded border border-line bg-raised px-1.5 text-xs text-gray-300"
                    >{{ account.note }}</span
                  >
                </div>
                <div
                  class="flex min-w-0 items-center gap-1.5"
                  :class="{ 'max-lg:hidden': account.transition }"
                >
                  <span
                    v-tooltip.overflow="accountSummary(account)"
                    class="min-w-0 truncate text-xs text-gray-500"
                    >{{ accountSummary(account) }}</span
                  >
                  <span
                    v-if="account.device_bound_session && account.state !== 'auth_required'"
                    v-tooltip="t('accounts.deviceBoundHint')"
                    class="shrink-0 rounded border border-amber-500/35 bg-amber-500/10 px-1.5 text-xs text-amber-300"
                    >{{ t('accounts.deviceBoundShort') }}</span
                  >
                </div>
                <span
                  v-if="account.transition"
                  class="block truncate text-xs text-gray-400 lg:hidden"
                  >{{ transitionOperation(account) }}</span
                >
                <template
                  v-if="
                    downloadingRelogins.has(account.id) || downloadingVerifications.has(account.id)
                  "
                >
                  <span class="mt-1 flex flex-wrap gap-x-2 text-xs text-gray-400"
                    >{{ t('accounts.downloadingBrowser') }}
                    <span v-if="camoufoxSize" class="font-mono text-gray-500 tabular-nums"
                      >{{ camoufoxSize
                      }}<template v-if="camoufoxPercent !== null">
                        · {{ camoufoxPercent }}%</template
                      ></span
                    ></span
                  >
                  <CamoufoxProgressBar
                    class="mt-1.5"
                    :label="t('accounts.downloadingBrowser')"
                    :percent="camoufoxPercent"
                    :size-text="camoufoxSize"
                  />
                </template>
              </div>
            </div>
            <button
              v-if="account.models.length > 0"
              type="button"
              class="shrink-0 rounded text-left text-xs text-gray-500 underline decoration-gray-600 decoration-dotted underline-offset-4 transition hover:text-gray-200 md:w-20"
              @click="openModels(account, $event)"
            >
              {{ t('accounts.models') }} {{ account.models.length }}
            </button>
            <span v-else class="shrink-0 text-xs text-gray-500 md:w-20"
              >{{ t('accounts.models') }} —</span
            >
            <div
              class="flex shrink-0 flex-wrap items-center gap-x-2 gap-y-1 max-md:min-w-0 max-md:flex-1 max-md:basis-0 md:w-36 lg:w-auto lg:min-w-36 lg:flex-nowrap lg:whitespace-nowrap"
            >
              <span class="grid min-w-0 grid-cols-[minmax(0,1fr)] text-xs">
                <span
                  v-for="(key, state) in stateKeys"
                  :key="state"
                  class="invisible border pr-5 pl-1.5 [grid-area:1/1] max-md:hidden"
                  aria-hidden="true"
                  >{{ t(key) }}</span
                >
                <span
                  class="invisible max-w-72 overflow-hidden pr-4 pl-[18px] whitespace-nowrap [grid-area:1/1] max-lg:hidden"
                  aria-hidden="true"
                  >{{ transitionSizer }} · {{ elapsedSizer }}</span
                >
                <DropdownMenuRoot :modal="false">
                  <DropdownMenuTrigger
                    v-tooltip="account.transition ? transitionText(account) : undefined"
                    class="flex min-w-0 items-center gap-1 justify-self-start rounded [grid-area:1/1] disabled:opacity-50"
                    :class="
                      account.transition
                        ? 'w-0 min-w-full py-px text-gray-400 hover:text-gray-200'
                        : [
                            'border border-current pr-1 pl-1.5 hover:brightness-125',
                            stateTone[displayState(account)],
                          ]
                    "
                    :disabled="
                      pendingAction !== '' || refreshing.has(account.id) || toggling.has(account.id)
                    "
                    :aria-label="
                      t('accounts.stateMenu').replace(
                        '{state}',
                        account.transition
                          ? transitionText(account)
                          : t(stateKeys[displayState(account)]),
                      )
                    "
                    :aria-busy="toggling.has(account.id)"
                  >
                    <template v-if="account.transition">
                      <UiIcon name="spinner" :size="13" />
                      <span class="truncate max-lg:hidden">{{ transitionLabel(account) }}</span>
                      <span v-if="account.transition_since" class="grid shrink-0 tabular-nums">
                        <span class="invisible [grid-area:1/1]" aria-hidden="true"
                          ><span class="max-lg:hidden">· </span>{{ elapsedSizer }}</span
                        >
                        <span class="[grid-area:1/1]"
                          ><span class="max-lg:hidden">· </span
                          >{{ transitionElapsed(account) }}</span
                        >
                      </span>
                    </template>
                    <template v-else>{{ t(stateKeys[displayState(account)]) }}</template>
                    <UiIcon
                      :name="
                        toggling.has(account.id) && !account.transition ? 'spinner' : 'chevronDown'
                      "
                      :size="12"
                    />
                  </DropdownMenuTrigger>
                  <DropdownMenuPortal>
                    <DropdownMenuContent
                      align="start"
                      :side-offset="4"
                      class="z-[60] min-w-32 rounded-lg border border-line bg-panel p-1 shadow-xl"
                    >
                      <DropdownMenuItem
                        class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
                        :disabled="account.state === 'ready' || account.state === 'busy'"
                        @select="changeState(account, 'ready')"
                      >
                        <UiIcon name="success" :size="15" />
                        {{ t('state.ready') }}
                      </DropdownMenuItem>
                      <DropdownMenuItem
                        class="flex cursor-pointer items-center gap-2.5 rounded-md px-3 py-1.5 text-sm text-gray-200 outline-none data-[disabled]:cursor-default data-[disabled]:opacity-40 data-[highlighted]:bg-raised"
                        :disabled="!account.enabled"
                        @select="changeState(account, 'disabled')"
                      >
                        <UiIcon name="disable" :size="15" />
                        {{ t('state.disabled') }}
                      </DropdownMenuItem>
                    </DropdownMenuContent>
                  </DropdownMenuPortal>
                </DropdownMenuRoot>
              </span>
              <span class="grid text-xs">
                <span
                  v-for="key in reasonKeys"
                  :key="key"
                  aria-hidden="true"
                  class="invisible [grid-area:1/1] max-lg:hidden"
                  >{{ t(key) }}</span
                >
                <button
                  v-if="account.message"
                  type="button"
                  class="[grid-area:1/1]"
                  :class="reasonClass"
                  @click="
                    reason = {
                      title: account.label,
                      kind: t(stateKeys[displayState(account)]),
                      text: account.message,
                      restricted: account.state === 'restricted' && !account.verification_required,
                      verificationRequired:
                        account.state === 'restricted' && Boolean(account.verification_required),
                      syncError: account.catalog_error,
                    }
                  "
                >
                  {{ t('accounts.reason') }}
                </button>
                <button
                  v-else-if="refreshErrors.has(account.id)"
                  type="button"
                  class="[grid-area:1/1]"
                  :class="reasonClass"
                  @click="
                    reason = {
                      title: account.label,
                      kind: t('accounts.refreshFailed'),
                      text: refreshErrors.get(account.id) ?? '',
                    }
                  "
                >
                  {{ t('accounts.refreshFailed') }}
                </button>
                <button
                  v-else-if="account.catalog_error"
                  type="button"
                  class="[grid-area:1/1]"
                  :class="reasonClass"
                  @click="
                    reason = {
                      title: account.label,
                      kind: t('accounts.syncFailed'),
                      text: account.catalog_error,
                    }
                  "
                >
                  {{ t('accounts.syncFailed') }}
                </button>
              </span>
            </div>
            <div
              class="ml-auto flex max-w-full flex-wrap items-center justify-end gap-1 lg:flex-nowrap"
            >
              <button
                v-if="account.state === 'auth_required'"
                class="rounded bg-blue-600 px-3 py-1 text-xs text-white transition hover:bg-blue-500 disabled:opacity-50"
                type="button"
                :disabled="
                  pendingAction !== '' ||
                  reloggingAccounts.has(account.id) ||
                  refreshing.has(account.id) ||
                  !account.enabled
                "
                :aria-busy="
                  pendingAction === `login:${account.id}` || reloggingAccounts.has(account.id)
                "
                @click="loginAccount(account)"
              >
                {{ t('common.relogin') }}
              </button>
              <button
                v-else-if="account.state === 'restricted' && account.verification_required"
                class="rounded bg-blue-600 px-3 py-1 text-xs text-white transition hover:bg-blue-500 disabled:opacity-50"
                type="button"
                :disabled="
                  pendingAction !== '' ||
                  verifyingAccounts.has(account.id) ||
                  refreshing.has(account.id) ||
                  !account.enabled
                "
                :aria-busy="
                  pendingAction === `verify:${account.id}` || verifyingAccounts.has(account.id)
                "
                @click="verifyAccount(account)"
              >
                {{ t('accounts.verify') }}
              </button>
              <button
                v-tooltip="t(queued.has(account.id) ? 'accounts.queued' : 'accounts.refresh')"
                type="button"
                :class="[accountIconClass, 'hover:text-gray-200']"
                :disabled="
                  refreshing.has(account.id) ||
                  queued.has(account.id) ||
                  pendingAction === `login:${account.id}` ||
                  pendingAction === `verify:${account.id}` ||
                  reloggingAccounts.has(account.id) ||
                  verifyingAccounts.has(account.id) ||
                  !account.enabled ||
                  account.transition !== undefined
                "
                :aria-label="t(queued.has(account.id) ? 'accounts.queued' : 'accounts.refresh')"
                :aria-busy="refreshing.has(account.id)"
                @click="refreshAccount(account)"
              >
                <UiIcon :name="refreshing.has(account.id) ? 'spinner' : 'refresh'" :size="15" />
              </button>
              <button
                v-tooltip="t('common.edit')"
                type="button"
                :class="[accountIconClass, 'hover:text-gray-200']"
                :disabled="
                  pendingAction !== '' || refreshing.has(account.id) || toggling.has(account.id)
                "
                :aria-label="t('common.edit')"
                @click="beginEdit(account, $event)"
              >
                <UiIcon name="edit" :size="15" />
              </button>
              <button
                v-tooltip="t('common.delete')"
                type="button"
                :class="[accountIconClass, 'hover:text-red-400']"
                :disabled="
                  pendingAction !== '' || refreshing.has(account.id) || toggling.has(account.id)
                "
                :aria-label="t('common.delete')"
                @click="emit('delete', [account])"
              >
                <UiIcon name="trash" :size="15" />
              </button>
            </div>
          </div>
        </div>
        <UiPager v-model="accountPage" :pages="accountPages" />
      </div>

      <AccountModelsDialog
        :account="panelActive ? modelsAccount : undefined"
        :catalog="models"
        :cooldowns="cooldowns"
        :trigger="modelsTrigger"
        @close="modelsAccountID = ''"
      />

      <DetailDialog
        :open="panelActive && reason !== null"
        :title="reason?.title ?? ''"
        :description="reason?.kind ?? ''"
        :copy-text="reasonCopy"
        @close="reason = null"
      >
        <pre
          v-if="reason"
          class="rounded-md border border-line bg-canvas p-3 font-mono text-xs leading-5 whitespace-pre-wrap [overflow-wrap:anywhere] text-red-300"
        ><LinkedText :text="logText(reason.text)" /></pre>
        <p v-if="reason?.verificationRequired" class="mt-3 text-xs text-gray-400">
          {{ t('accounts.verificationHint') }}
        </p>
        <p v-else-if="reason?.restricted" class="mt-3 text-xs text-gray-400">
          {{ t('accounts.restrictedHint') }}
        </p>
        <template v-if="reason?.syncError">
          <p class="mt-4 mb-1.5 text-xs text-gray-400">{{ t('accounts.syncFailed') }}</p>
          <pre
            class="rounded-md border border-line bg-canvas p-3 font-mono text-xs leading-5 whitespace-pre-wrap [overflow-wrap:anywhere] text-red-300"
          ><LinkedText :text="logText(reason.syncError)" /></pre>
        </template>
      </DetailDialog>

      <LoginViewer
        v-if="viewerTask?.view"
        :key="viewerTask.view"
        :view="viewerTask.view"
        :mode="viewerTask.kind === 'verify' ? 'verify' : 'login'"
        :error="viewerTask.state === 'failed' ? taskError(viewerTask.items[0]!) : ''"
        :camoufox="camoufox"
        @unavailable="viewerUnavailable"
        @cancel="cancelViewerTask"
        @hide="viewerTaskID = ''"
        @close="viewerTaskID = ''"
      />

      <Teleport v-if="panelActive" to="body">
        <div
          v-if="showEditor"
          class="modal-overlay"
          @pointerdown="pressOverlay"
          @click="dismissOverlay($event, closeEditor)"
        >
          <FocusScope trapped loop as-child @unmount-auto-focus="restoreModalFocus">
            <form
              class="mx-4 w-full max-w-md rounded-lg border border-line bg-panel p-6 shadow-xl focus:outline-none"
              role="dialog"
              aria-modal="true"
              aria-labelledby="account-editor-title"
              tabindex="-1"
              @submit.prevent="saveAccount"
            >
              <div class="mb-4 flex items-center justify-between">
                <h3 id="account-editor-title" class="text-lg font-bold text-white">
                  {{ t('accounts.editTitle') }}
                </h3>
                <button
                  v-tooltip="t('common.close')"
                  class="rounded p-1 text-gray-500 hover:bg-line hover:text-white"
                  type="button"
                  :aria-label="t('common.close')"
                  @click="closeEditor"
                >
                  <UiIcon name="close" :size="15" />
                </button>
              </div>
              <p v-tooltip.overflow="draft.label" class="mb-4 truncate text-sm text-gray-300">
                {{ draft.label }}
              </p>
              <div class="space-y-4">
                <label class="flex items-center justify-between">
                  <span class="text-sm font-medium text-gray-400">{{ t('common.enable') }}</span>
                  <input v-model="draft.enabled" class="h-4 w-4 accent-blue-600" type="checkbox" />
                </label>
                <label class="block">
                  <span
                    class="mb-1 flex items-center justify-between gap-2 text-sm font-medium text-gray-400"
                  >
                    <span>{{ t('accounts.note') }}</span>
                    <span class="text-xs font-normal text-gray-500 tabular-nums"
                      >{{ [...draft.note].length }}/120</span
                    >
                  </span>
                  <input
                    v-model="draft.note"
                    maxlength="120"
                    class="w-full rounded border border-line bg-canvas px-3 py-2 text-sm text-white transition focus:border-blue-500 focus:outline-none"
                    :placeholder="t('accounts.notePlaceholder')"
                  />
                  <span class="mt-1 block text-xs text-gray-500">{{ t('accounts.noteHelp') }}</span>
                </label>
                <AccountEnvironmentFields :model-value="draft" />
              </div>
              <p v-if="savingText" class="mt-4 text-xs text-gray-400" aria-live="polite">
                {{ savingText }}
              </p>
              <div class="mt-6 flex gap-2">
                <button
                  class="flex-1 rounded bg-raised py-2 text-sm text-gray-300 transition hover:bg-line"
                  type="button"
                  @click="closeEditor"
                >
                  {{ t('common.cancel') }}
                </button>
                <button
                  class="flex flex-1 items-center justify-center gap-2 rounded bg-blue-600 py-2 text-sm text-white transition hover:bg-blue-500 disabled:opacity-50"
                  type="submit"
                  :disabled="pendingAction !== ''"
                  :aria-busy="pendingAction.startsWith('edit:')"
                >
                  <UiIcon v-if="pendingAction.startsWith('edit:')" name="spinner" :size="14" />
                  {{ t('common.save') }}
                </button>
              </div>
            </form>
          </FocusScope>
        </div>

        <div
          v-if="showBrowserLogin"
          class="modal-overlay"
          @pointerdown="pressOverlay"
          @click="dismissOverlay($event, closeBrowserLogin)"
        >
          <FocusScope trapped loop as-child @unmount-auto-focus="restoreModalFocus">
            <form
              class="mx-4 w-full max-w-md rounded-lg border border-line bg-panel p-6 shadow-xl focus:outline-none"
              role="dialog"
              aria-modal="true"
              aria-labelledby="browser-login-title"
              tabindex="-1"
              @submit.prevent="beginBrowserLogin"
            >
              <div class="mb-4 flex items-center justify-between">
                <h3 id="browser-login-title" class="text-lg font-bold text-white">
                  {{ t('accounts.browserLogin') }}
                </h3>
                <button
                  v-tooltip="t('common.close')"
                  class="rounded p-1 text-gray-500 hover:bg-line hover:text-white disabled:opacity-50"
                  type="button"
                  :disabled="pendingAction === 'browser-login'"
                  :aria-label="t('common.close')"
                  @click="closeBrowserLogin"
                >
                  <UiIcon name="close" :size="15" />
                </button>
              </div>
              <div class="space-y-4">
                <AccountEnvironmentFields :model-value="accountEnvironment" />
              </div>
              <div class="mt-6 flex gap-2">
                <button
                  class="flex-1 rounded bg-raised py-2 text-sm text-gray-300 transition hover:bg-line disabled:opacity-50"
                  type="button"
                  :disabled="pendingAction === 'browser-login'"
                  @click="closeBrowserLogin"
                >
                  {{ t('common.cancel') }}
                </button>
                <button
                  class="flex-1 rounded bg-blue-600 py-2 text-sm text-white transition hover:bg-blue-500 disabled:opacity-50"
                  type="submit"
                  :disabled="pendingAction !== ''"
                  :aria-busy="pendingAction === 'browser-login'"
                >
                  {{ t('accounts.browserLogin') }}
                </button>
              </div>
            </form>
          </FocusScope>
        </div>

        <div
          v-if="showChromeImport"
          class="modal-overlay"
          @pointerdown="pressOverlay"
          @click="dismissOverlay($event, closeChromeImport)"
        >
          <FocusScope trapped loop as-child @unmount-auto-focus="restoreModalFocus">
            <form
              class="mx-4 flex max-h-[calc(100dvh-2rem)] w-full max-w-lg flex-col rounded-lg border border-line bg-panel p-6 shadow-xl focus:outline-none"
              role="dialog"
              aria-modal="true"
              aria-labelledby="chrome-import-title"
              tabindex="-1"
              @submit.prevent="importChromeAccounts"
            >
              <div class="mb-4 flex items-center justify-between">
                <h3 id="chrome-import-title" class="text-lg font-bold text-white">
                  {{ t('accounts.chromeTitle') }}
                </h3>
                <button
                  v-tooltip="t('common.close')"
                  class="rounded p-1 text-gray-500 hover:bg-line hover:text-white disabled:opacity-50"
                  type="button"
                  :disabled="pendingAction === 'chrome-import'"
                  :aria-label="t('common.close')"
                  @click="closeChromeImport"
                >
                  <UiIcon name="close" :size="15" />
                </button>
              </div>
              <div class="mb-4 space-y-4">
                <AccountEnvironmentFields :model-value="accountEnvironment" />
              </div>
              <div
                v-if="loadingChromeProfiles"
                role="status"
                class="flex items-center justify-center gap-2 py-8 text-sm text-gray-400"
              >
                <UiIcon name="spinner" :size="15" />
                <span>{{ t('common.loading') }}</span>
              </div>
              <div
                v-else-if="chromeLoadError"
                role="alert"
                class="flex items-center gap-3 rounded border border-red-500/40 bg-red-500/10 px-4 py-3 text-sm text-red-300"
              >
                <UiIcon name="warning" :size="15" class="shrink-0" />
                <span class="min-w-0 flex-1 break-words">{{ chromeLoadError }}</span>
                <button
                  type="button"
                  class="shrink-0 rounded border border-red-500/40 px-2.5 py-1 text-xs hover:bg-red-500/10"
                  @click="loadChromeProfiles"
                >
                  {{ t('usage.retry') }}
                </button>
              </div>
              <div
                v-else-if="chromeProfiles.length === 0"
                class="py-8 text-center text-sm text-gray-500"
              >
                {{ t('accounts.chromeEmpty') }}
              </div>
              <template v-else>
                <div class="mb-2 flex flex-wrap items-center justify-between gap-2">
                  <span class="text-xs font-medium text-gray-400 tabular-nums">
                    {{ t('accounts.chromeAccounts') }} ({{ chromeProfiles.length }})
                  </span>
                  <div class="flex items-center gap-2.5">
                    <button
                      class="inline-flex items-center gap-1.5 rounded border border-line bg-raised px-2 py-0.5 text-xs text-gray-200 tabular-nums transition hover:bg-line disabled:opacity-50"
                      type="button"
                      :disabled="probingChromeTiers || pendingAction === 'chrome-import'"
                      :aria-busy="probingChromeTiers"
                      @click="probeChromeTiers(true)"
                    >
                      <UiIcon
                        :name="probingChromeTiers ? 'spinner' : 'refresh'"
                        :size="12"
                        class="shrink-0"
                      />
                      {{
                        probingChromeTiers
                          ? t('accounts.checkingTiers')
                              .replace('{done}', String(chromeTierDone))
                              .replace('{total}', String(chromeTierTotal))
                          : t('accounts.checkTiers')
                      }}
                    </button>
                    <button
                      class="text-xs text-blue-400 transition hover:text-blue-300 disabled:opacity-50"
                      type="button"
                      :disabled="visibleImportableChromeProfiles.length === 0"
                      @click="toggleAllChromeProfiles"
                    >
                      {{
                        allChromeProfilesSelected
                          ? t('accounts.deselectAll')
                          : t('accounts.selectAll')
                      }}
                    </button>
                  </div>
                </div>
                <ImportFilterBar
                  v-model:search="chromeSearch"
                  :filter="chromeFilter"
                  :placeholder="t('accounts.importSearchChrome')"
                  :counts="chromeFilterCounts"
                  class="mb-2"
                  @update:filter="setChromeFilter"
                />
                <div
                  v-if="filteredChromeProfiles.length === 0"
                  class="rounded border border-line bg-canvas py-6 text-center text-xs text-gray-500"
                >
                  {{
                    chromeFilter === 'pro' && probingChromeTiers
                      ? t('accounts.tierChecking')
                      : t('accounts.importNoMatches')
                  }}
                </div>
                <div v-else class="min-h-0 flex-1 space-y-2 overflow-auto">
                  <label
                    v-for="profile in filteredChromeProfiles"
                    :key="profile.id"
                    class="flex items-center gap-3 rounded border border-line bg-canvas p-3 transition"
                    :class="
                      chromeRestrictedOf(profile)
                        ? 'opacity-70'
                        : 'cursor-pointer hover:border-gray-600'
                    "
                  >
                    <input
                      v-model="selectedChromeProfiles"
                      class="h-4 w-4 shrink-0 accent-blue-600"
                      type="checkbox"
                      :value="profile.id"
                      :disabled="chromeRestrictedOf(profile) !== ''"
                    />
                    <span class="min-w-0 flex-1">
                      <strong
                        v-tooltip.overflow="profile.email"
                        class="block truncate text-sm text-white"
                        >{{ profile.email }}</strong
                      >
                      <span
                        v-if="chromeProfileLabel(profile)"
                        v-tooltip.overflow="chromeProfileLabel(profile)"
                        class="block truncate text-xs text-gray-400"
                        >{{ chromeProfileLabel(profile) }}</span
                      >
                      <span
                        v-if="chromeRestrictedOf(profile)"
                        class="mt-1 block text-xs leading-5 [overflow-wrap:anywhere] text-red-300"
                        >{{ t('state.restricted') }} ·
                        <LinkedText :text="logText(chromeRestrictedOf(profile))" compact
                      /></span>
                    </span>
                    <span class="flex shrink-0 items-center gap-1.5">
                      <span v-if="profile.imported" class="text-xs text-gray-400">{{
                        t('accounts.alreadyImported')
                      }}</span>
                      <span
                        v-if="chromeTierOf(profile)"
                        class="rounded border px-1.5 text-xs font-medium"
                        :class="tierBadgeClass(chromeTierOf(profile))"
                        >{{ chromeTierOf(profile) }}</span
                      >
                      <span
                        v-else-if="chromeCheckingIDs.has(profile.id)"
                        class="text-xs text-gray-400"
                        >{{ t('accounts.tierChecking') }}</span
                      >
                    </span>
                  </label>
                </div>
              </template>
              <div class="mt-6 flex gap-2">
                <button
                  class="flex-1 rounded bg-raised py-2 text-sm text-gray-300 transition hover:bg-line disabled:opacity-50"
                  type="button"
                  :disabled="pendingAction === 'chrome-import'"
                  @click="closeChromeImport"
                >
                  {{ t('common.cancel') }}
                </button>
                <button
                  class="flex-1 rounded bg-blue-600 py-2 text-sm text-white tabular-nums transition hover:bg-blue-500 disabled:opacity-50"
                  type="submit"
                  :disabled="pendingAction !== '' || selectedChromeProfiles.length === 0"
                  :aria-busy="pendingAction === 'chrome-import'"
                >
                  {{
                    selectedChromeProfiles.length > 0
                      ? t('accounts.importSelectedCount').replace(
                          '{count}',
                          String(selectedChromeProfiles.length),
                        )
                      : t('accounts.importSelected')
                  }}
                </button>
              </div>
            </form>
          </FocusScope>
        </div>

        <div
          v-if="showCookieImport"
          class="modal-overlay"
          @pointerdown="pressOverlay"
          @click="dismissOverlay($event, closeCookieImport)"
        >
          <FocusScope trapped loop as-child @unmount-auto-focus="restoreModalFocus">
            <form
              class="mx-4 max-h-[calc(100dvh-2rem)] w-full max-w-lg overflow-y-auto rounded-lg border border-line bg-panel p-6 shadow-xl focus:outline-none"
              role="dialog"
              aria-modal="true"
              aria-labelledby="cookie-import-title"
              tabindex="-1"
              @submit.prevent="importCookieAccounts"
            >
              <div class="mb-4 flex items-center justify-between">
                <h3 id="cookie-import-title" class="text-lg font-bold text-white">
                  {{ t('accounts.pasteCookie') }}
                </h3>
                <button
                  v-tooltip="t('common.close')"
                  class="rounded p-1 text-gray-500 hover:bg-line hover:text-white disabled:opacity-50"
                  type="button"
                  :disabled="pendingAction === 'cookie-import'"
                  :aria-label="t('common.close')"
                  @click="closeCookieImport"
                >
                  <UiIcon name="close" :size="15" />
                </button>
              </div>
              <ol class="mb-5 list-decimal space-y-1 pl-5 text-sm leading-6 text-gray-300">
                <li v-for="step in pasteSteps" :key="step">{{ t(step) }}</li>
              </ol>
              <div class="space-y-4">
                <div>
                  <div class="mb-1 flex items-center justify-between gap-3">
                    <label for="cookie-text" class="text-sm font-medium text-gray-300">{{
                      t('accounts.cookies')
                    }}</label>
                    <button
                      class="inline-flex shrink-0 items-center gap-1.5 rounded px-2 py-1 text-sm text-blue-400 transition hover:bg-line hover:text-blue-300 disabled:opacity-50"
                      type="button"
                      :disabled="pendingAction !== ''"
                      @click="
                        cookieFiles.length > 0 ? clearCookieFiles() : cookieFileInput!.click()
                      "
                    >
                      <UiIcon :name="cookieFiles.length > 0 ? 'edit' : 'chooseFiles'" :size="14" />
                      {{
                        cookieFiles.length > 0
                          ? t('accounts.pasteCookieText')
                          : t('accounts.chooseCookieFiles')
                      }}
                    </button>
                    <input
                      ref="cookieFileInput"
                      class="hidden"
                      type="file"
                      multiple
                      accept=".json,.txt,application/json,text/plain"
                      @change="readCookieFiles"
                    />
                  </div>
                  <ul
                    v-if="cookieFiles.length > 0"
                    class="max-h-36 space-y-1 overflow-auto rounded border border-line bg-canvas px-3 py-2"
                  >
                    <li
                      v-for="(file, index) in cookieFiles"
                      :key="index"
                      v-tooltip.overflow="file.name"
                      class="truncate font-mono text-xs text-white"
                    >
                      {{ file.name }}
                    </li>
                  </ul>
                  <textarea
                    v-else
                    id="cookie-text"
                    v-model="cookieText"
                    class="h-36 w-full resize-y rounded border border-line bg-canvas px-3 py-2 font-mono text-xs text-white transition focus:border-blue-500 focus:outline-none"
                    spellcheck="false"
                    autocomplete="off"
                    :placeholder="t('accounts.cookiePlaceholder')"
                    :readonly="pendingAction === 'cookie-import'"
                    required
                    @input="scheduleCookieDiscovery"
                  />
                  <p
                    v-if="discoveringCookies"
                    class="mt-2 flex items-center gap-2 text-xs text-gray-400"
                    aria-live="polite"
                  >
                    <UiIcon name="spinner" :size="13" />
                    {{ t('accounts.cookieDiscovering') }} ·
                    {{ elapsedSince(cookieLookupStartedAt) }}
                  </p>
                  <p
                    v-else-if="cookieDiscoveryError"
                    class="mt-2 max-h-24 overflow-y-auto text-xs leading-5 whitespace-pre-wrap [overflow-wrap:anywhere] text-red-300"
                    role="alert"
                  >
                    {{ cookieDiscoveryError }}
                  </p>
                </div>

                <div v-if="cookieCandidates.length > 0" class="space-y-2">
                  <div class="flex items-center justify-between">
                    <span class="text-xs font-medium text-gray-400 tabular-nums">
                      {{ t('accounts.cookieAccounts') }} ({{ cookieCandidates.length }})
                    </span>
                    <button
                      class="text-xs text-blue-400 transition hover:text-blue-300 disabled:opacity-50"
                      type="button"
                      :disabled="visibleImportableCookieCandidates.length === 0"
                      @click="toggleAllCookieCandidates"
                    >
                      {{
                        allCookieCandidatesSelected
                          ? t('accounts.deselectAll')
                          : t('accounts.selectAll')
                      }}
                    </button>
                  </div>
                  <ImportFilterBar
                    v-model:search="cookieSearch"
                    v-model:filter="cookieFilter"
                    :placeholder="t('accounts.search')"
                    :counts="cookieFilterCounts"
                  />
                  <div
                    v-if="filteredCookieCandidates.length === 0"
                    class="rounded border border-line bg-canvas py-6 text-center text-xs text-gray-500"
                  >
                    {{ t('accounts.importNoMatches') }}
                  </div>
                  <div v-else class="max-h-[35vh] space-y-2 overflow-auto">
                    <label
                      v-for="candidate in filteredCookieCandidates"
                      :key="cookieKey(candidate)"
                      class="flex items-center gap-3 rounded border border-line bg-canvas p-3 transition"
                      :class="
                        candidate.restricted ? 'opacity-70' : 'cursor-pointer hover:border-gray-600'
                      "
                    >
                      <input
                        v-model="selectedCookieUsers"
                        class="h-4 w-4 shrink-0 accent-blue-600"
                        type="checkbox"
                        :value="cookieKey(candidate)"
                        :disabled="candidate.restricted !== ''"
                      />
                      <span class="min-w-0 flex-1">
                        <strong
                          v-tooltip.overflow="candidate.email"
                          class="block truncate text-sm text-white"
                        >
                          {{ candidate.email || t('state.restricted') }}
                        </strong>
                        <span class="flex min-w-0 items-center gap-1.5">
                          <span class="truncate font-mono text-xs text-gray-400">
                            {{
                              cookieFiles.length > 0
                                ? `${cookieFiles[candidate.source]!.name} · `
                                : ''
                            }}u/{{ candidate.auth_user }}
                          </span>
                          <span
                            v-if="candidate.device_bound"
                            v-tooltip="t('accounts.deviceBound')"
                            class="shrink-0 rounded border border-amber-500/35 bg-amber-500/10 px-1.5 text-xs text-amber-300"
                            >{{ t('accounts.deviceBoundShort') }}</span
                          >
                        </span>
                        <span
                          v-if="candidate.sign_in_required"
                          class="mt-1 block text-xs leading-5 text-gray-400"
                          >{{ t('accounts.signInUpdates') }}</span
                        >
                        <span
                          v-if="candidate.restricted"
                          class="mt-1 block text-xs leading-5 [overflow-wrap:anywhere] text-red-300"
                          ><template v-if="candidate.email">{{ t('state.restricted') }} · </template
                          ><LinkedText :text="logText(candidate.restricted)" compact
                        /></span>
                      </span>
                      <span class="flex shrink-0 items-center gap-1.5">
                        <span v-if="candidate.imported" class="text-xs text-gray-400">{{
                          t('accounts.alreadyImported')
                        }}</span>
                        <span
                          v-if="candidate.benefit_tier"
                          class="rounded border px-1.5 text-xs font-medium"
                          :class="tierBadgeClass(candidate.benefit_tier)"
                          >{{ candidate.benefit_tier }}</span
                        >
                      </span>
                    </label>
                  </div>
                </div>

                <div class="rounded border border-line">
                  <button
                    type="button"
                    class="flex w-full items-center gap-2 px-3 py-2 text-sm text-gray-400 hover:text-gray-200"
                    :aria-expanded="moreSettingsOpen"
                    @click="moreSettingsOpen = !moreSettingsOpen"
                  >
                    <DisclosureChevron :open="moreSettingsOpen"
                      ><UiIcon name="chevronRight" :size="14"
                    /></DisclosureChevron>
                    {{ t('accounts.moreSettings') }}
                  </button>
                  <UiCollapse :open="moreSettingsOpen">
                    <div class="space-y-4 border-t border-line p-3">
                      <AccountEnvironmentFields :model-value="accountEnvironment" />
                    </div>
                  </UiCollapse>
                </div>
              </div>
              <div class="mt-6 flex gap-2">
                <button
                  class="flex-1 rounded bg-raised py-2 text-sm text-gray-300 transition hover:bg-line disabled:opacity-50"
                  type="button"
                  :disabled="pendingAction === 'cookie-import'"
                  @click="closeCookieImport"
                >
                  {{ t('common.cancel') }}
                </button>
                <button
                  class="flex-1 rounded bg-blue-600 py-2 text-sm text-white tabular-nums transition hover:bg-blue-500 disabled:opacity-50"
                  type="submit"
                  :disabled="
                    pendingAction !== '' ||
                    discoveringCookies ||
                    (cookieCandidates.length > 0 && selectedCookieUsers.length === 0)
                  "
                  :aria-busy="pendingAction === 'cookie-import' || discoveringCookies"
                >
                  {{
                    cookieCandidates.length > 0
                      ? selectedCookieUsers.length > 0
                        ? t('accounts.importSelectedCount').replace(
                            '{count}',
                            String(selectedCookieUsers.length),
                          )
                        : t('accounts.importSelected')
                      : t('accounts.import')
                  }}
                </button>
              </div>
            </form>
          </FocusScope>
        </div>
        <div
          v-if="showBrowserImport"
          class="modal-overlay"
          @pointerdown="pressOverlay"
          @click="dismissOverlay($event, closeBrowserImport)"
        >
          <FocusScope trapped loop as-child @unmount-auto-focus="restoreModalFocus">
            <form
              class="mx-4 max-h-[calc(100dvh-2rem)] w-full max-w-lg overflow-y-auto rounded-lg border border-line bg-panel p-6 shadow-xl focus:outline-none"
              role="dialog"
              aria-modal="true"
              aria-labelledby="browser-import-title"
              tabindex="-1"
              @submit.prevent="importBrowserAccounts"
            >
              <div class="mb-2 flex items-center justify-between">
                <h3 id="browser-import-title" class="text-lg font-bold text-white">
                  {{ t('accounts.readBrowser') }}
                </h3>
                <button
                  v-tooltip="t('common.close')"
                  class="rounded p-1 text-gray-500 hover:bg-line hover:text-white disabled:opacity-50"
                  type="button"
                  :disabled="pendingAction === 'browser-import'"
                  :aria-label="t('common.close')"
                  @click="closeBrowserImport"
                >
                  <UiIcon name="close" :size="15" />
                </button>
              </div>
              <div class="mb-4 flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
                <p class="flex-1 basis-64 text-sm leading-6 text-gray-300">
                  {{ t('accounts.browserHint') }}
                </p>
                <button
                  class="inline-flex shrink-0 items-center gap-1.5 rounded px-2 py-1 text-sm text-blue-400 transition hover:bg-line hover:text-blue-300 disabled:opacity-50"
                  type="button"
                  :disabled="scanningBrowsers || pendingAction === 'browser-import'"
                  @click="scanBrowsers"
                >
                  <UiIcon name="refresh" :size="14" :class="{ 'animate-spin': scanningBrowsers }" />
                  <span class="tabular-nums">{{
                    scanningBrowsers
                      ? `${t('accounts.browserScanning')} ${elapsedSince(browserLookupStartedAt)}`
                      : t('accounts.rescan')
                  }}</span>
                </button>
              </div>
              <p class="-mt-2 mb-4 text-xs leading-5 text-gray-400">
                <template
                  v-for="(part, position) in t('accounts.browserEverydayHint').split('{paste}')"
                  :key="position"
                >
                  <button
                    v-if="position > 0"
                    type="button"
                    class="text-blue-400 hover:underline disabled:opacity-50"
                    :disabled="pendingAction === 'browser-import'"
                    @click="switchToCookiePaste"
                  >
                    {{ t('accounts.pasteCookie') }}</button
                  >{{ part }}
                </template>
              </p>
              <div
                v-if="scanningBrowsers && cookieBrowsers.length === 0"
                class="py-8 text-center text-sm text-gray-400"
              >
                {{ t('accounts.browserScanning') }}
              </div>
              <div
                v-else-if="cookieBrowsers.length === 0"
                class="py-8 text-center text-sm text-gray-400"
              >
                {{ t('accounts.browserEmpty') }}
              </div>
              <div v-else class="space-y-2">
                <div class="flex items-center justify-between">
                  <span class="text-xs font-medium text-gray-400 tabular-nums">
                    {{ t('accounts.browserAccounts') }} ({{ cookieBrowsers.length }})
                  </span>
                  <button
                    class="text-xs text-blue-400 transition hover:text-blue-300 disabled:opacity-50"
                    type="button"
                    :disabled="visibleImportableBrowsers.length === 0"
                    @click="toggleAllBrowsers"
                  >
                    {{ allBrowsersSelected ? t('accounts.deselectAll') : t('accounts.selectAll') }}
                  </button>
                </div>
                <ImportFilterBar
                  v-model:search="browserSearch"
                  v-model:filter="browserFilter"
                  :placeholder="t('accounts.importSearchBrowser')"
                  :counts="browserFilterCounts"
                />
                <div
                  v-if="filteredCookieBrowsers.length === 0"
                  class="rounded border border-line bg-canvas py-6 text-center text-xs text-gray-500"
                >
                  {{ t('accounts.importNoMatches') }}
                </div>
                <div v-else class="max-h-[45vh] space-y-2 overflow-auto">
                  <label
                    v-for="browser in filteredCookieBrowsers"
                    :key="browserKey(browser)"
                    class="flex items-center gap-3 rounded border border-line bg-canvas p-3 transition"
                    :class="
                      browser.email && !browser.error && !browser.restricted
                        ? 'cursor-pointer hover:border-gray-600'
                        : 'opacity-70'
                    "
                  >
                    <input
                      v-model="selectedBrowsers"
                      class="h-4 w-4 shrink-0 accent-blue-600"
                      type="checkbox"
                      :value="browserKey(browser)"
                      :disabled="
                        !browser.email || browser.error !== '' || browser.restricted !== ''
                      "
                    />
                    <span class="min-w-0 flex-1">
                      <span
                        v-tooltip.overflow="browser.email || browser.browser || browser.address"
                        class="block truncate text-sm font-medium text-white"
                        >{{ browser.email || browser.browser || browser.address }}</span
                      >
                      <span class="flex min-w-0 items-center gap-1.5">
                        <span
                          v-tooltip.overflow="browserSummary(browser)"
                          class="truncate text-xs text-gray-400"
                          >{{ browserSummary(browser) }}</span
                        >
                        <span
                          v-if="browser.device_bound"
                          v-tooltip="t('accounts.deviceBound')"
                          class="shrink-0 rounded border border-amber-500/35 bg-amber-500/10 px-1.5 text-xs text-amber-300"
                          >{{ t('accounts.deviceBoundShort') }}</span
                        >
                      </span>
                      <span
                        v-if="browser.sign_in_required"
                        class="mt-1 block text-xs leading-5 text-gray-400"
                        >{{ t('accounts.signInUpdates') }}</span
                      >
                      <span
                        v-if="browser.restricted"
                        class="mt-1 block text-xs leading-5 [overflow-wrap:anywhere] text-red-300"
                        >{{ t('state.restricted') }} ·
                        <LinkedText :text="logText(browser.restricted)" compact
                      /></span>
                    </span>
                    <span class="flex shrink-0 items-center gap-1.5">
                      <span v-if="browser.imported" class="text-xs text-gray-400">{{
                        t('accounts.alreadyImported')
                      }}</span>
                      <span
                        v-if="browser.benefit_tier"
                        class="rounded border px-1.5 text-xs font-medium"
                        :class="tierBadgeClass(browser.benefit_tier)"
                        >{{ browser.benefit_tier }}</span
                      >
                    </span>
                  </label>
                </div>
              </div>
              <div class="mt-4 rounded border border-line">
                <button
                  type="button"
                  class="flex w-full items-center gap-2 px-3 py-2 text-sm text-gray-300 hover:text-white"
                  :aria-expanded="moreSettingsOpen"
                  @click="moreSettingsOpen = !moreSettingsOpen"
                >
                  <DisclosureChevron :open="moreSettingsOpen"
                    ><UiIcon name="chevronRight" :size="14"
                  /></DisclosureChevron>
                  {{ t('accounts.moreSettings') }}
                </button>
                <UiCollapse :open="moreSettingsOpen">
                  <div class="space-y-4 border-t border-line p-3">
                    <label class="block">
                      <span class="mb-1 block text-sm font-medium text-gray-300">{{
                        t('accounts.proxy')
                      }}</span>
                      <input
                        v-model.trim="accountEnvironment.proxy"
                        class="w-full rounded border border-line bg-canvas px-3 py-2 text-white transition focus:border-blue-500 focus:outline-none"
                        placeholder="socks5://127.0.0.1:1080"
                      />
                    </label>
                  </div>
                </UiCollapse>
              </div>
              <div class="mt-6 flex gap-2">
                <button
                  class="flex-1 rounded bg-raised py-2 text-sm text-gray-300 transition hover:bg-line disabled:opacity-50"
                  type="button"
                  :disabled="pendingAction === 'browser-import'"
                  @click="closeBrowserImport"
                >
                  {{ t('common.cancel') }}
                </button>
                <button
                  class="flex-1 rounded bg-blue-600 py-2 text-sm text-white tabular-nums transition hover:bg-blue-500 disabled:opacity-50"
                  type="submit"
                  :disabled="selectedBrowsers.length === 0 || pendingAction !== ''"
                  :aria-busy="pendingAction === 'browser-import'"
                >
                  {{
                    selectedBrowsers.length > 0
                      ? t('accounts.importSelectedCount').replace(
                          '{count}',
                          String(selectedBrowsers.length),
                        )
                      : t('accounts.importSelected')
                  }}
                </button>
              </div>
            </form>
          </FocusScope>
        </div>
        <div
          v-if="showPairingDialog"
          class="modal-overlay"
          @pointerdown="pressOverlay"
          @click="dismissOverlay($event, closePairing)"
        >
          <FocusScope trapped loop as-child @unmount-auto-focus="restoreModalFocus">
            <div
              class="mx-4 w-full max-w-lg rounded-lg border border-line bg-panel p-6 shadow-xl focus:outline-none"
              role="dialog"
              aria-modal="true"
              aria-labelledby="pairing-title"
              tabindex="-1"
            >
              <div class="mb-3 flex items-center justify-between">
                <h3 id="pairing-title" class="text-lg font-bold text-white">
                  {{ t('accounts.remoteAdd') }}
                </h3>
                <button
                  v-tooltip="t('common.close')"
                  class="rounded p-1 text-gray-500 hover:bg-line hover:text-white"
                  type="button"
                  :aria-label="t('common.close')"
                  @click="closePairing"
                >
                  <UiIcon name="close" :size="15" />
                </button>
              </div>
              <ol class="mb-4 list-decimal space-y-1 pl-5 text-sm leading-6 text-gray-400">
                <li>
                  <template
                    v-for="(part, position) in t('accounts.remoteStep1').split('{download}')"
                    :key="position"
                  >
                    <a
                      v-if="position > 0"
                      class="text-blue-400 hover:underline"
                      href="https://github.com/Mag1cFall/AIStudio2API/releases/latest"
                      target="_blank"
                      rel="noreferrer"
                      >{{ t('accounts.remoteDownload') }}</a
                    >{{ part }}
                  </template>
                </li>
                <li>{{ t('accounts.remoteStep2') }}</li>
              </ol>
              <label v-if="pairingLoopback" class="mb-4 block">
                <span class="mb-1 block text-xs font-medium text-gray-400">{{
                  t('accounts.remoteAddress')
                }}</span>
                <input
                  v-model="pairingAddress"
                  type="url"
                  spellcheck="false"
                  autocomplete="off"
                  class="w-full rounded border border-line bg-canvas px-3 py-1.5 font-mono text-sm text-gray-200 focus:border-blue-500 focus:outline-none"
                />
                <span class="mt-1 block text-xs leading-5 text-gray-500">{{
                  t('accounts.remoteAddressHelp')
                }}</span>
              </label>
              <p v-if="pairingInsecure" class="mb-4 flex gap-2 text-xs leading-5 text-amber-200">
                <UiIcon name="warning" :size="14" class="mt-0.5 shrink-0" />
                {{ t(pairingLoopback ? 'accounts.remoteHttpsAddress' : 'accounts.remoteHttps') }}
              </p>
              <div
                class="mb-2 grid grid-cols-2 rounded-md border border-line bg-canvas p-0.5"
                role="radiogroup"
                :aria-label="t('accounts.remoteSource')"
              >
                <button
                  v-for="login in [false, true]"
                  :key="String(login)"
                  type="button"
                  role="radio"
                  :aria-checked="pairingLogin === login"
                  class="rounded px-2.5 py-1 text-xs leading-4 transition-colors"
                  :class="
                    pairingLogin === login
                      ? 'bg-raised text-white'
                      : 'text-gray-400 hover:text-gray-200'
                  "
                  @click="pairingLogin = login"
                >
                  {{ t(login ? 'accounts.remoteLogin' : 'accounts.remoteChrome') }}
                </button>
              </div>
              <div
                class="mb-2 grid grid-cols-2 rounded-md border border-line bg-canvas p-0.5"
                role="radiogroup"
                :aria-label="t('accounts.remoteSystem')"
              >
                <button
                  v-for="system in ['windows', 'unix'] as const"
                  :key="system"
                  type="button"
                  role="radio"
                  :aria-checked="pairingSystem === system"
                  class="rounded px-2.5 py-1 text-xs leading-4 transition-colors"
                  :class="
                    pairingSystem === system
                      ? 'bg-raised text-white'
                      : 'text-gray-400 hover:text-gray-200'
                  "
                  @click="pairingSystem = system"
                >
                  {{ t(system === 'windows' ? 'accounts.remoteWindows' : 'accounts.remoteUnix') }}
                </button>
              </div>
              <div
                v-if="loadingPairing"
                role="status"
                class="flex items-center justify-center gap-2 rounded border border-line bg-canvas py-6 text-sm text-gray-400"
              >
                <UiIcon name="spinner" :size="15" />
                <span>{{ t('common.loading') }}</span>
              </div>
              <div
                v-else-if="pairingError"
                role="alert"
                class="flex items-center gap-3 rounded border border-red-500/40 bg-red-500/10 px-4 py-3 text-sm text-red-300"
              >
                <UiIcon name="warning" :size="15" class="shrink-0" />
                <span class="min-w-0 flex-1 break-words">{{ pairingError }}</span>
                <button
                  type="button"
                  class="shrink-0 rounded border border-red-500/40 px-2.5 py-1 text-xs hover:bg-red-500/10"
                  @click="loadPairing"
                >
                  {{ t('usage.retry') }}
                </button>
              </div>
              <template v-else-if="pairing">
                <div
                  class="mb-3 flex items-start gap-2 rounded border border-line bg-canvas py-1.5 pr-1.5 pl-3"
                >
                  <code class="min-w-0 flex-1 py-0.5 font-mono text-sm text-gray-200 select-all"
                    ><template v-for="(part, index) in pairingCommand.split(' ')" :key="index"
                      >{{ index === 0 ? '' : ' '
                      }}<span class="inline-block max-w-full [overflow-wrap:anywhere]">{{
                        part
                      }}</span></template
                    ></code
                  >
                  <button
                    class="flex shrink-0 items-center gap-1 rounded px-2 py-1 text-xs text-gray-400 transition hover:bg-raised hover:text-white"
                    type="button"
                    @click="copyPairing"
                  >
                    <UiIcon :name="copiedPairing ? 'check' : 'copy'" :size="13" />
                    <span class="grid text-left whitespace-nowrap">
                      <span
                        class="[grid-area:1/1]"
                        :class="{ invisible: copiedPairing }"
                        :aria-hidden="copiedPairing"
                        >{{ t('common.copy') }}</span
                      >
                      <span
                        class="[grid-area:1/1]"
                        :class="{ invisible: !copiedPairing }"
                        :aria-hidden="!copiedPairing"
                        >{{ t('common.copied') }}</span
                      >
                    </span>
                  </button>
                </div>
                <div class="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
                  <p class="text-xs text-gray-500">
                    {{
                      t('accounts.remoteExpires').replace(
                        '{time}',
                        new Date(pairing.expires_at).toLocaleTimeString(locale, {
                          hour12: false,
                        }),
                      )
                    }}
                  </p>
                  <button
                    class="flex items-center gap-1 rounded px-2 py-1 text-xs text-gray-400 transition hover:bg-raised hover:text-white disabled:opacity-50"
                    type="button"
                    :disabled="pendingAction === 'pairing-renew'"
                    :aria-busy="pendingAction === 'pairing-renew'"
                    @click="renewPairing"
                  >
                    <UiIcon
                      name="refresh"
                      :size="13"
                      :class="{ 'animate-spin': pendingAction === 'pairing-renew' }"
                    />
                    {{ t('accounts.remoteRenew') }}
                  </button>
                </div>
              </template>
            </div>
          </FocusScope>
        </div>
      </Teleport>
    </div>
  </section>
</template>
