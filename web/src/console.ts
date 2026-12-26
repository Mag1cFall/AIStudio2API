import { computed, reactive, ref, shallowRef, watch } from 'vue'
import { serviceFetch } from '@/base'
import { api, openAdminEvents } from '@/api'
import { apiVisible } from '@/apiModels'
import { syncServerClock } from '@/elapsed'
import { watchHostPause } from '@/hostPause'
import { useI18n } from '@/i18n'
import type {
  Account,
  AccountTask,
  AdminEvent,
  AdminLog,
  Cooldown,
  Model,
  RequestSummary,
  ServiceConfig,
  ServiceStatus,
  UpdateStatus,
} from '@/types'

const { t, errorText } = useI18n()

// status 为生成服务状态，null 表示管理接口不可达
const status = ref<ServiceStatus | null>(null)
const logs = shallowRef<AdminLog[]>([])
const accounts = shallowRef<Account[]>([])
// accountTasks 是服务端运行中与已结束、尚未关闭的添加或重新登录账户任务
const accountTasks = ref<AccountTask[]>([])
const catalogModels = shallowRef<Model[]>([])
const cooldowns = shallowRef<Cooldown[]>([])
// requests 是页面打开以来的请求，最近开始的在前，每次变化替换整个数组
const requests = shallowRef<RequestSummary[]>([])
const config = ref<ServiceConfig | null>(null)
// callableCatalog 是管理目录中本服务调用得了的模型，选模型的页面只列出它们
const callableCatalog = computed(() => catalogModels.value.filter((model) => !model.unavailable))
// models 是公开 API 中提供的模型，API 试用页与接入页只列出它们
const models = computed(() =>
  callableCatalog.value.filter((model) => apiVisible(model, config.value)),
)
const update = ref<UpdateStatus | null>(null)
const startPending = ref(false)
const stopPending = ref(false)
const refreshingRequests = ref(false)
const launchCancellationRequested = ref(false)
const notice = reactive({ id: 0, message: '', tone: 'success' as 'success' | 'info' | 'error' })
let noticeCount = 0
// floatBottomOffset 是底部固定栏占用的高度，单位 px，右下浮层栈从其上方开始排列
const floatBottomOffset = ref(0)
const settingsUnsaved = ref(false)
// pendingLeave 是设置未保存时等待用户确认的离开或退出动作，非空时显示站内确认框
const pendingLeave = shallowRef<(() => void) | null>(null)
// discardSettingsAction 由设置页登记，确认放弃修改时还原表单
let discardSettingsAction: (() => void) | null = null

function registerSettingsDiscard(action: (() => void) | null): void {
  discardSettingsAction = action
}

// requestUnsavedLeave 在设置页存在未保存修改时打开站内确认框，否则立即执行动作
function requestUnsavedLeave(action: () => void): void {
  if (!settingsUnsaved.value) {
    action()
    return
  }
  pendingLeave.value = action
}

function confirmUnsavedLeave(): void {
  const action = pendingLeave.value
  pendingLeave.value = null
  discardSettingsAction?.()
  settingsUnsaved.value = false
  action?.()
}

function cancelUnsavedLeave(): void {
  pendingLeave.value = null
}
// disconnected 表示管理事件流持续断开超过防抖时限，正在等待自动重连
const disconnected = ref(false)
const loading = reactive({
  status: true,
  accounts: true,
  models: true,
  requests: true,
  cooldowns: true,
  config: true,
})
const errors = reactive({ accounts: '', models: '', requests: '', cooldowns: '', config: '' })
// pendingDelete 为撤销时限内尚未提交的账户删除
const pendingDelete = shallowRef<{ id: number; accounts: Account[] } | null>(null)
let deleteSequence = 0
const deletingAccounts = ref(new Set<string>())
const visibleAccounts = computed(() =>
  accounts.value.filter(
    (account) =>
      !pendingDelete.value?.accounts.some((item) => item.id === account.id) &&
      !deletingAccounts.value.has(account.id),
  ),
)

const stopSteps = new Set<ServiceStatus['transition']>([
  'cancel_requests',
  'wait_catalog_stop',
  'close_workers',
])

// serviceState 为界面显示的生成服务状态，有停止步骤时为 stopping
const serviceState = computed<'unavailable' | 'running' | 'launching' | 'stopping' | 'stopped'>(
  () => {
    if (status.value === null) return 'unavailable'
    if (stopSteps.has(status.value.transition)) return 'stopping'
    if (status.value.state === 'RUNNING') return 'running'
    if (status.value.state === 'LAUNCHING') return 'launching'
    if (startPending.value && !launchCancellationRequested.value) return 'launching'
    return 'stopped'
  },
)

watch(status, (value) => value && syncServerClock(value.time))

// onAndroid 表示服务在这部安卓手机上：安卓版由服务告知，proot 中的 Linux 版按浏览器标识判断
const onAndroid = computed(
  () => status.value?.android === true || navigator.userAgent.includes('Android'),
)

let eventConnection: EventSource | undefined
let disconnectTimer: number | undefined
let hasOpenedEvents = false
let stopHostWatch: (() => void) | undefined
let replacingLogs = false
let replacingRequests = false
let pendingLogs: AdminLog[] = []
let logFlushTimer: number | undefined
let logFlushFrame = 0
let pendingRequests: RequestSummary[] = []
let requestFlushTimer: number | undefined

// NoticeAction 是可撤销操作的提示动作：按撤销执行 undo，提示以其他方式消失时执行 done，页面关闭时 closing 为真
// keep 为真的提示被其他提示盖住时不算消失，盖住它的提示消失后重新显示
interface NoticeAction {
  keep?: boolean
  undo: () => void
  done: (closing: boolean) => void
}
const noticeAction = shallowRef<NoticeAction>()
// covered 是被盖住的 keep 提示，后盖住的在末尾
const covered: (typeof notice & { action: NoticeAction })[] = []

function finishNotice(closing = false): void {
  const action = noticeAction.value
  noticeAction.value = undefined
  action?.done(closing)
}

// showNotice 显示一次操作结果，成功与提示的倒计时由浮层组件管理，错误提示保留到手动关闭或下一条提示
function showNotice(
  message: string,
  tone: 'success' | 'info' | 'error',
  action?: NoticeAction,
): void {
  if (noticeAction.value?.keep) covered.push({ ...notice, action: noticeAction.value })
  else finishNotice()
  Object.assign(notice, { id: ++noticeCount, message, tone })
  noticeAction.value = action
}

// hideNotice 收起当前提示，有被盖住的提示时重新显示它
function hideNotice(): void {
  const { action, ...shown } = covered.pop() ?? { action: undefined, message: '' }
  Object.assign(notice, shown)
  noticeAction.value = action
}

function undoNotice(): void {
  const action = noticeAction.value
  hideNotice()
  action?.undo()
}

// closeNotice 关闭当前提示；给出 id 时关闭该条提示，已消失时不做任何事
function closeNotice(id = notice.id): void {
  const index = covered.findIndex((item) => item.id === id)
  const action = index === -1 ? noticeAction.value : covered[index]!.action
  if (index !== -1) covered.splice(index, 1)
  else if (notice.id === id) hideNotice()
  else return
  action?.done(false)
}

// pushes 是事件流推送各类快照的次数
const pushes = { status: 0, accounts: 0, models: 0, cooldowns: 0 }

// readSnapshot 读取一份快照交给 apply，读取期间事件流推送过同类快照时以推送的为准
async function readSnapshot<T>(
  kind: keyof typeof pushes,
  read: () => Promise<T>,
  apply: (value: T) => void,
): Promise<void> {
  const seen = pushes[kind]
  const value = await read()
  if (seen === pushes[kind]) apply(value)
}

async function loadStatus(): Promise<void> {
  try {
    await readSnapshot('status', api.status, (value) => (status.value = value))
  } catch {
    status.value = null
  } finally {
    loading.status = false
  }
}

async function loadAccounts(): Promise<void> {
  loading.accounts = accounts.value.length === 0
  errors.accounts = ''
  try {
    await readSnapshot('accounts', api.accounts, (value) => {
      accounts.value = keepUnchanged(accounts.value, value)
    })
  } catch (error) {
    errors.accounts = errorText(error)
  } finally {
    loading.accounts = false
  }
}

async function loadModels(): Promise<void> {
  loading.models = catalogModels.value.length === 0
  errors.models = ''
  try {
    await readSnapshot('models', api.models, (value) => (catalogModels.value = value))
  } catch (error) {
    errors.models = errorText(error)
  } finally {
    loading.models = false
  }
}

async function loadCooldowns(): Promise<void> {
  loading.cooldowns = cooldowns.value.length === 0
  errors.cooldowns = ''
  try {
    await readSnapshot('cooldowns', api.cooldowns, (value) => (cooldowns.value = value))
  } catch (error) {
    errors.cooldowns = errorText(error)
  } finally {
    loading.cooldowns = false
  }
}

async function loadRequests(): Promise<void> {
  loading.requests = requests.value.length === 0
  errors.requests = ''
  try {
    requests.value = await api.requests()
  } catch (error) {
    errors.requests = errorText(error)
  } finally {
    loading.requests = false
  }
}

async function loadConfig(): Promise<void> {
  loading.config = config.value === null
  errors.config = ''
  try {
    config.value = await api.config()
  } catch (error) {
    errors.config = errorText(error)
  } finally {
    loading.config = false
  }
}

async function loadAccountData(): Promise<void> {
  await Promise.all([loadAccounts(), loadModels(), loadStatus()])
}

let requestRefreshCount = 0

async function loadRequestData(): Promise<void> {
  requestRefreshCount++
  refreshingRequests.value = true
  try {
    await Promise.all([loadRequests(), loadCooldowns()])
  } finally {
    if (--requestRefreshCount === 0) refreshingRequests.value = false
  }
}

// deleteAccounts 隐藏账户并在撤销时限结束后删除，新的删除会先提交上一批
function deleteAccounts(accounts: Account[]): void {
  void commitDelete()
  pendingDelete.value = { id: ++deleteSequence, accounts }
}

function undoDelete(): void {
  if (pendingDelete.value === null) return
  pendingDelete.value = null
}

// committingDelete 跟踪已发出、尚未完成的账户删除请求，新的添加或导入入口先等它结束
let committingDelete: Promise<void> | null = null

// commitDelete 立即提交等待中的账户删除并等待进行中的删除结束
// 页面关闭时以 keepalive 发出；给出 id 时只在仍为该批删除时提交
async function commitDelete(keepalive = false, id?: number): Promise<void> {
  const pending = pendingDelete.value
  if (pending !== null && (id === undefined || pending.id === id)) {
    pendingDelete.value = null
    const ids = pending.accounts.map((account) => account.id)
    deletingAccounts.value = new Set([...deletingAccounts.value, ...ids])
    const previous = committingDelete
    const task = (async () => {
      if (previous !== null) await previous
      const results = await Promise.allSettled(ids.map((id) => api.deleteAccount(id, keepalive)))
      const failed = results.find((result) => result.status === 'rejected')
      if (failed !== undefined) showNotice(errorText(failed.reason), 'error')
      try {
        await loadAccountData()
      } finally {
        const deleting = new Set(deletingAccounts.value)
        for (const id of ids) deleting.delete(id)
        deletingAccounts.value = deleting
      }
    })()
    committingDelete = task.finally(() => {
      if (committingDelete === task) committingDelete = null
    })
  }
  if (committingDelete !== null) await committingDelete
}

function flushDelete(): void {
  finishNotice(true)
  void commitDelete(true)
}

async function startService(): Promise<void> {
  startPending.value = true
  launchCancellationRequested.value = false
  try {
    status.value = await api.startService()
    if (launchCancellationRequested.value || status.value.state !== 'RUNNING') return
    showNotice(t('app.started'), 'success')
    await Promise.all([loadAccounts(), loadModels(), loadCooldowns()])
  } catch (error) {
    if (!launchCancellationRequested.value) showNotice(errorText(error), 'error')
    await loadStatus()
  } finally {
    startPending.value = false
  }
}

// retryCamoufox 在后台重新下载 Camoufox，从已下载的部分继续
async function retryCamoufox(): Promise<void> {
  try {
    status.value = await api.downloadCamoufox()
  } catch (error) {
    showNotice(errorText(error), 'error')
  }
}

// statusTimer 在 Camoufox 下载期间或账户任务进行中每秒刷新服务状态，服务端不在下载期间推送进度
let statusTimer: number | undefined
watch(
  () =>
    status.value?.camoufox.preparing === true ||
    accountTasks.value.some((task) => task.state === 'running'),
  (polling) => {
    window.clearInterval(statusTimer)
    statusTimer = polling ? window.setInterval(() => void loadStatus(), 1000) : undefined
  },
)

async function stopService(): Promise<void> {
  launchCancellationRequested.value = serviceState.value === 'launching'
  stopPending.value = true
  try {
    status.value = await api.stopService()
    showNotice(t('app.stopped'), 'success')
    await Promise.all([loadAccounts(), loadModels(), loadCooldowns(), loadRequests()])
  } catch (error) {
    showNotice(errorText(error), 'error')
    await loadStatus()
  } finally {
    stopPending.value = false
  }
}

function flushLogs(): void {
  logFlushTimer = undefined
  logFlushFrame = 0
  if (pendingLogs.length === 0) return
  if (replacingLogs) {
    logs.value = pendingLogs.slice(-10000)
    replacingLogs = false
  } else {
    logs.value = logs.value.concat(pendingLogs).slice(-10000)
  }
  pendingLogs = []
}

function resetLogs(): void {
  pendingLogs = []
  replacingLogs = false
  window.clearTimeout(logFlushTimer)
  cancelAnimationFrame(logFlushFrame)
  logFlushTimer = undefined
  logFlushFrame = 0
  logs.value = []
}

// flushRequests 把连续到达的请求事件合批写入，一批只更新一次请求列表；重连快照不含在途请求时清空旧列表
function flushRequests(): void {
  requestFlushTimer = undefined
  if (pendingRequests.length === 0 && !replacingRequests) return
  const base = replacingRequests ? [] : requests.value
  replacingRequests = false
  const batch = pendingRequests
  pendingRequests = []
  requests.value = mergeRequests(base, batch)
}

function resetRequests(): void {
  pendingRequests = []
  replacingRequests = false
  window.clearTimeout(requestFlushTimer)
  requestFlushTimer = undefined
  requests.value = []
}

async function clearLogs(): Promise<void> {
  try {
    await api.clearLogs()
    resetLogs()
  } catch (error) {
    showNotice(errorText(error), 'error')
  }
}

// requestHistoryLimit 是请求列表保留的请求数，超出时去掉最早结束的请求
const requestHistoryLimit = 512

// mergeRequests 单次合批更新已有请求或在开头插入新请求，并裁剪超出上限的最早结束请求
function mergeRequests(items: RequestSummary[], batch: RequestSummary[]): RequestSummary[] {
  if (batch.length === 0) return items
  const next = items.slice()
  const existingIndex = new Map<string, number>()
  for (let i = 0; i < next.length; i++) existingIndex.set(next[i]!.id, i)
  const inserted: RequestSummary[] = []
  const insertedIndex = new Map<string, number>()
  for (const incoming of batch) {
    const idx = existingIndex.get(incoming.id)
    if (idx !== undefined) {
      next[idx] = incoming
      continue
    }
    const insIdx = insertedIndex.get(incoming.id)
    if (insIdx !== undefined) {
      inserted[insIdx] = incoming
      continue
    }
    insertedIndex.set(incoming.id, inserted.length)
    inserted.push(incoming)
  }
  const merged = inserted.length > 0 ? [...inserted.reverse(), ...next] : next
  if (merged.length <= requestHistoryLimit) return merged
  let excess = merged.length - requestHistoryLimit
  const drop = new Set<number>()
  for (let oldest = merged.length - 1; excess > 0 && oldest >= 0; oldest--) {
    const state = merged[oldest]!.state
    if (state !== 'queued' && state !== 'running') {
      drop.add(oldest)
      excess--
    }
  }
  return drop.size > 0 ? merged.filter((_, i) => !drop.has(i)) : merged
}

// keepUnchanged 让内容没有变化的账户沿用原对象，全部没有变化时沿用原列表，界面只更新变化的账户
function keepUnchanged(previous: Account[], next: Account[]): Account[] {
  const known = new Map(previous.map((account) => [account.id, account]))
  const kept = next.map((account) => {
    const old = known.get(account.id)
    return JSON.stringify(old) === JSON.stringify(account) ? old! : account
  })
  return kept.length === previous.length &&
    kept.every((account, index) => account === previous[index])
    ? previous
    : kept
}

function updateAccount(account: Account): void {
  const index = accounts.value.findIndex((item) => item.id === account.id)
  if (index === -1) return
  const next = accounts.value.slice()
  next[index] = account
  accounts.value = next
}

// restartTimeout 是在线更新后等新版本接管的毫秒数，超过后提示新版本没有启动
const restartTimeout = 60_000
// restartStalled 表示在线更新后超过 restartTimeout 仍没有新版本接管
const restartStalled = ref(false)

// waitForRestart 在线更新后每秒探测新进程是否接管，状态返回其他版本或要求重新登录即刷新页面
// 超过 restartTimeout 后置 restartStalled 并继续等待
function waitForRestart(previous = status.value?.version, startedAt = Date.now()): void {
  eventConnection?.close()
  window.setTimeout(async () => {
    const response = await serviceFetch('/api/status', { cache: 'no-store' }).catch(() => undefined)
    const current: ServiceStatus | undefined = response?.ok
      ? await response.json().catch(() => undefined)
      : undefined
    if (response?.status === 401 || (current !== undefined && current.version !== previous)) {
      window.location.reload()
      return
    }
    restartStalled.value = Date.now() - startedAt >= restartTimeout
    waitForRestart(previous, startedAt)
  }, 1000)
}

function markConnected(): void {
  if (disconnectTimer !== undefined) {
    window.clearTimeout(disconnectTimer)
    disconnectTimer = undefined
  }
  disconnected.value = false
}

// handleAdminEvent 应用一条管理事件，各区域在收到第一份快照时结束加载
function handleAdminEvent(event: AdminEvent): void {
  markConnected()
  if (event.type in pushes) pushes[event.type as keyof typeof pushes]++
  if (event.type === 'status') {
    status.value = event.data
    loading.status = false
    return
  }
  if (event.type === 'log') {
    pendingLogs.push(event.data)
    if (!replacingLogs && logs.value.length === 0 && document.visibilityState === 'visible') {
      // 首屏尚无日志且页面可见时在下一帧立即刷出，避免白等 250ms 批处理窗口
      if (logFlushFrame === 0 && logFlushTimer === undefined)
        logFlushFrame = requestAnimationFrame(flushLogs)
    } else if (logFlushTimer === undefined && logFlushFrame === 0) {
      logFlushTimer = window.setTimeout(flushLogs, 250)
    }
    return
  }
  if (event.type === 'accounts') {
    accounts.value = keepUnchanged(accounts.value, event.data.accounts)
    loading.accounts = false
    return
  }
  if (event.type === 'models') {
    catalogModels.value = event.data.models
    loading.models = false
    return
  }
  if (event.type === 'cooldowns') {
    cooldowns.value = event.data
    loading.cooldowns = false
    // 服务端初始快照紧随 cooldowns 发出当前在途请求，短窗口内无请求到达即表示快照为空
    if (replacingRequests && requestFlushTimer === undefined)
      requestFlushTimer = window.setTimeout(flushRequests, 150)
    return
  }
  if (event.type === 'account_tasks') {
    accountTasks.value = event.data.tasks
    return
  }
  pendingRequests.push(event.data)
  if (pendingRequests.length === 1 && requestFlushTimer !== undefined) {
    window.clearTimeout(requestFlushTimer)
    requestFlushTimer = undefined
  }
  if (requestFlushTimer === undefined) requestFlushTimer = window.setTimeout(flushRequests, 32)
}

// startConsole 订阅管理事件并读取设置，状态、账户、模型、冷却、日志与请求取自事件流的初始快照
function startConsole(): void {
  window.addEventListener('pagehide', flushDelete)
  hasOpenedEvents = false
  eventConnection = openAdminEvents(
    handleAdminEvent,
    () => {
      markConnected()
      if (!hasOpenedEvents) {
        hasOpenedEvents = true
        resetLogs()
        resetRequests()
      } else {
        // 重连时保留已有日志与请求，等新快照到达后再整批替换
        pendingLogs = []
        window.clearTimeout(logFlushTimer)
        cancelAnimationFrame(logFlushFrame)
        logFlushTimer = undefined
        logFlushFrame = 0
        replacingLogs = true
        pendingRequests = []
        window.clearTimeout(requestFlushTimer)
        requestFlushTimer = undefined
        replacingRequests = true
      }
      loading.requests = false
    },
    () => {
      if (disconnected.value || disconnectTimer !== undefined) return
      disconnectTimer = window.setTimeout(() => {
        disconnectTimer = undefined
        disconnected.value = true
      }, 3000)
    },
  )
  stopHostWatch = watch(
    onAndroid,
    (value, _, onCleanup) => {
      if (value) onCleanup(watchHostPause())
    },
    { immediate: true },
  )
  void loadConfig()
  api.updateStatus().then(
    (value) => (update.value = value),
    () => undefined,
  )
}

// stopConsole 关闭事件订阅、清空服务状态与账户任务以停止状态轮询，并提交等待中的删除
function stopConsole(): void {
  stopHostWatch?.()
  eventConnection?.close()
  eventConnection = undefined
  markConnected()
  hasOpenedEvents = false
  replacingLogs = false
  replacingRequests = false
  status.value = null
  loading.status = true
  accountTasks.value = []
  window.clearTimeout(logFlushTimer)
  cancelAnimationFrame(logFlushFrame)
  logFlushTimer = undefined
  logFlushFrame = 0
  window.clearTimeout(requestFlushTimer)
  requestFlushTimer = undefined
  notice.message = ''
  floatBottomOffset.value = 0
  settingsUnsaved.value = false
  pendingLeave.value = null
  window.removeEventListener('pagehide', flushDelete)
  flushDelete()
}

export function useConsole() {
  return {
    status,
    logs,
    accounts,
    accountTasks,
    visibleAccounts,
    catalogModels,
    callableCatalog,
    models,
    cooldowns,
    requests,
    config,
    update,
    loading,
    errors,
    notice,
    floatBottomOffset,
    settingsUnsaved,
    pendingLeave,
    registerSettingsDiscard,
    requestUnsavedLeave,
    confirmUnsavedLeave,
    cancelUnsavedLeave,
    disconnected,
    pendingDelete,
    serviceState,
    startPending,
    stopPending,
    noticeAction,
    showNotice,
    undoNotice,
    closeNotice,
    loadAccountData,
    loadRequestData,
    refreshingRequests,
    updateAccount,
    deleteAccounts,
    undoDelete,
    commitDelete,
    startService,
    stopService,
    retryCamoufox,
    clearLogs,
    waitForRestart,
    restartStalled,
    startConsole,
    stopConsole,
  }
}
