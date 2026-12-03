import { computed, reactive, ref, shallowRef, watch } from 'vue'
import { api, openAdminEvents } from '@/api'
import { apiVisible } from '@/apiModels'
import { syncServerClock } from '@/elapsed'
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
const accounts = ref<Account[]>([])
// accountTasks 是服务端运行中与已结束、尚未关闭的添加或重新登录账户任务
const accountTasks = ref<AccountTask[]>([])
// catalogModels 是管理目录中的全部模型
const catalogModels = ref<Model[]>([])
const cooldowns = ref<Cooldown[]>([])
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
const launchCancellationRequested = ref(false)
const notice = reactive({ message: '', tone: 'success' as 'success' | 'error' })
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
const pendingDelete = shallowRef<{ accounts: Account[]; timer: number } | null>(null)
const deletingAccounts = ref(new Set<string>())
const visibleAccounts = computed(() =>
  accounts.value.filter(
    (account) =>
      !pendingDelete.value?.accounts.some((item) => item.id === account.id) &&
      !deletingAccounts.value.has(account.id),
  ),
)

// stopSteps 是生成服务的停止步骤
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

let eventConnection: EventSource | undefined
let noticeTimer: number | undefined
let pendingLogs: AdminLog[] = []
let logFlushTimer: number | undefined
let logFlushFrame = 0
let pendingRequests: RequestSummary[] = []
let requestFlushTimer: number | undefined

// showNotice 显示一次操作结果，成功提示 3.2 秒后关闭，错误提示保留到手动关闭或下一条提示
function showNotice(message: string, tone: 'success' | 'error'): void {
  notice.message = message
  notice.tone = tone
  window.clearTimeout(noticeTimer)
  if (tone === 'success') noticeTimer = window.setTimeout(closeNotice, 3200)
}

// closeNotice 关闭当前提示
function closeNotice(): void {
  window.clearTimeout(noticeTimer)
  notice.message = ''
}

async function loadStatus(): Promise<void> {
  try {
    status.value = await api.status()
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
    accounts.value = await api.accounts()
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
    catalogModels.value = await api.models()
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
    cooldowns.value = await api.cooldowns()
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

// loadAccountData 刷新账户、模型目录与服务状态
async function loadAccountData(): Promise<void> {
  await Promise.all([loadAccounts(), loadModels(), loadStatus()])
}

// loadRequestData 刷新请求列表与冷却
async function loadRequestData(): Promise<void> {
  await Promise.all([loadRequests(), loadCooldowns()])
}

// deleteAccounts 隐藏账户并在撤销时限结束后删除，新的删除会先提交上一批
function deleteAccounts(accounts: Account[]): void {
  void commitDelete()
  pendingDelete.value = { accounts, timer: window.setTimeout(() => void commitDelete(), 6000) }
}

// undoDelete 撤销尚未提交的账户删除
function undoDelete(): void {
  if (pendingDelete.value === null) return
  window.clearTimeout(pendingDelete.value.timer)
  pendingDelete.value = null
}

// committingDelete 跟踪已发出、尚未完成的账户删除请求，新的添加或导入入口先等它结束
let committingDelete: Promise<void> | null = null

// commitDelete 立即提交等待中的账户删除并等待进行中的删除结束，页面关闭时使用 keepalive 请求
async function commitDelete(keepalive = false): Promise<void> {
  const pending = pendingDelete.value
  if (pending !== null) {
    window.clearTimeout(pending.timer)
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

// flushDelete 在页面隐藏时提交等待中的删除
function flushDelete(): void {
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
  logs.value = logs.value.concat(pendingLogs).slice(-10000)
  pendingLogs = []
}

function resetLogs(): void {
  pendingLogs = []
  window.clearTimeout(logFlushTimer)
  cancelAnimationFrame(logFlushFrame)
  logFlushTimer = undefined
  logFlushFrame = 0
  logs.value = []
}

// flushRequests 把连续到达的请求事件合批写入，一批只更新一次请求列表
function flushRequests(): void {
  requestFlushTimer = undefined
  if (pendingRequests.length === 0) return
  let next = requests.value
  for (const incoming of pendingRequests) next = upsertRequest(next, incoming)
  pendingRequests = []
  requests.value = next
}

function resetRequests(): void {
  pendingRequests = []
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

// upsertRequest 返回替换同一请求或在开头加入新请求后的列表
function upsertRequest(items: RequestSummary[], incoming: RequestSummary): RequestSummary[] {
  const index = items.findIndex((item) => item.id === incoming.id)
  if (index !== -1) {
    const next = items.slice()
    next[index] = incoming
    return next
  }
  const next = [incoming, ...items]
  for (let oldest = next.length - 1; next.length > requestHistoryLimit && oldest >= 0; oldest--) {
    if (next[oldest]!.state !== 'queued' && next[oldest]!.state !== 'running')
      next.splice(oldest, 1)
  }
  return next
}

// updateAccount 用接口返回的账户替换列表中的同一账户
function updateAccount(account: Account): void {
  const index = accounts.value.findIndex((item) => item.id === account.id)
  if (index !== -1) accounts.value[index] = account
}

// restartTimeout 是在线更新后等新版本接管的毫秒数，超过后提示新版本没有启动
const restartTimeout = 60_000
// restartStalled 表示在线更新后超过 restartTimeout 仍没有新版本接管
const restartStalled = ref(false)

// waitForRestart 在线更新后每秒查一次新进程是否接管，接管后刷新页面：状态接口返回其他版本或要求重新登录都表示旧进程已退出；超过 restartTimeout 时置 restartStalled 并继续等待
function waitForRestart(previous = status.value?.version, startedAt = Date.now()): void {
  eventConnection?.close()
  window.setTimeout(async () => {
    const response = await fetch('/api/status', { cache: 'no-store' }).catch(() => undefined)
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

// handleAdminEvent 应用一条管理事件，各区域在收到第一份快照时结束加载
function handleAdminEvent(event: AdminEvent): void {
  if (event.type === 'status') {
    status.value = event.data
    loading.status = false
    return
  }
  if (event.type === 'log') {
    pendingLogs.push(event.data)
    if (logs.value.length === 0 && document.visibilityState === 'visible') {
      // 首屏尚无日志且页面可见时在下一帧立即刷出，避免白等 250ms 批处理窗口
      if (logFlushFrame === 0 && logFlushTimer === undefined)
        logFlushFrame = requestAnimationFrame(flushLogs)
    } else if (logFlushTimer === undefined && logFlushFrame === 0) {
      logFlushTimer = window.setTimeout(flushLogs, 250)
    }
    return
  }
  if (event.type === 'accounts') {
    accounts.value = event.data.accounts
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
    return
  }
  if (event.type === 'account_tasks') {
    accountTasks.value = event.data.tasks
    return
  }
  pendingRequests.push(event.data)
  if (requestFlushTimer === undefined) requestFlushTimer = window.setTimeout(flushRequests, 32)
}

// startConsole 订阅管理事件并读取设置，状态、账户、模型、冷却、日志与请求取自事件流的初始快照
function startConsole(): void {
  window.addEventListener('pagehide', flushDelete)
  eventConnection = openAdminEvents(handleAdminEvent, () => {
    resetLogs()
    resetRequests()
    loading.requests = false
  })
  void loadConfig()
  api.updateStatus().then(
    (value) => (update.value = value),
    () => undefined,
  )
}

// stopConsole 关闭事件订阅、清空服务状态与账户任务以停止状态轮询，并提交等待中的删除
function stopConsole(): void {
  eventConnection?.close()
  eventConnection = undefined
  status.value = null
  loading.status = true
  accountTasks.value = []
  window.clearTimeout(logFlushTimer)
  cancelAnimationFrame(logFlushFrame)
  logFlushTimer = undefined
  logFlushFrame = 0
  window.clearTimeout(requestFlushTimer)
  requestFlushTimer = undefined
  window.clearTimeout(noticeTimer)
  notice.message = ''
  window.removeEventListener('pagehide', flushDelete)
  flushDelete()
}

// useConsole 返回管理端共享的服务数据与操作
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
    pendingDelete,
    serviceState,
    startPending,
    stopPending,
    showNotice,
    closeNotice,
    loadAccountData,
    loadRequestData,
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
