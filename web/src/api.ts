import { ref } from 'vue'
import { appURL, serviceFetch, socketURL } from '@/base'
import { keepPage } from '@/desktop'
import type {
  GeneratedImage,
  Account,
  AccountDraft,
  AccountExit,
  AccountLoginInput,
  AccountRefresh,
  AccountTask,
  AdminEvent,
  CamoufoxLocalReport,
  CamoufoxVersionReport,
  ChromeImportInput,
  ChromeProfileTier,
  CookieAccountsInput,
  CookieBrowser,
  CookieImportInput,
  FirstEventLatency,
  ChromeImportProfile,
  PairingToken,
  PathListing,
  ProxyCheck,
  Model,
  PromptInput,
  PromptSummary,
  SavedPrompt,
  SystemInstructionPreset,
  Cooldown,
  RequestBody,
  RequestSummary,
  ServiceConfig,
  ServiceStatus,
  UpdateStatus,
  QuotaReport,
  UsagePair,
  UsageRecordPage,
  UsageReport,
} from '@/types'

interface AccountsResponse {
  accounts: Account[]
}

interface AccountTaskResponse {
  task: AccountTask
}

interface ChromeProfilesResponse {
  profiles: ChromeImportProfile[]
}

interface ModelsResponse {
  models: Model[]
}

interface CooldownsResponse {
  cooldowns: Cooldown[]
}

interface RequestsResponse {
  requests: RequestSummary[]
}

export interface AdminSession {
  enabled: boolean
  authenticated: boolean
  username: string
}

export class ApiError extends Error {
  readonly status: number
  readonly code: string

  constructor(message: string, status: number, code = '') {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
  }
}

// responseError 提取管理接口的错误码与错误消息，网关返回 HTML 错误页时显示状态码与状态文字
async function responseError(response: Response): Promise<ApiError> {
  const body = await response.text()
  if (body === '') return new ApiError(response.statusText, response.status)
  const contentType = response.headers.get('content-type')?.toLowerCase() ?? ''
  if (!contentType.includes('application/json')) {
    const trimmed = body.trimStart()
    if (
      contentType.includes('text/html') ||
      /^<(?:!doctype|html|head|body|h1|title)\b/i.test(trimmed)
    ) {
      const label = response.statusText
        ? `HTTP ${response.status} ${response.statusText}`
        : `HTTP ${response.status}`
      return new ApiError(label, response.status)
    }
    return new ApiError(body, response.status)
  }
  const { error } = JSON.parse(body) as { error: { message: string; code: string } }
  return new ApiError(error.message, response.status, error.code)
}

// jsonBody 把请求正文序列化为 JSON Blob
export function jsonBody(value: unknown): Blob {
  return new Blob([JSON.stringify(value)], { type: 'application/json' })
}

// writes 是进行中的管理写请求数，关闭桌面窗口时有写请求则保留页面
const writes = ref(0)
keepPage(() => writes.value > 0)

// send 发出管理端请求并保留服务端错误语义，管理登录失效时通知页面清理管理数据，写请求进行中时计入 writes
async function send(path: string, init?: RequestInit): Promise<Response> {
  const write = init?.method !== undefined && init.method !== 'GET'
  if (write) writes.value++
  try {
    const response = await serviceFetch(path, init)
    if (!response.ok) {
      const error = await responseError(response)
      if (error.code === 'admin_login_required')
        window.dispatchEvent(new Event('admin-session-expired'))
      throw error
    }
    return response
  } finally {
    if (write) writes.value--
  }
}

// requestJSON 执行管理端 JSON 请求
async function requestJSON<T>(path: string, init?: RequestInit): Promise<T> {
  return (await (await send(path, init)).json()) as T
}

// requestCommand 执行无需响应体的管理写操作
async function requestCommand(path: string, init: RequestInit): Promise<void> {
  await send(path, init)
}

export const api = {
  session: () => requestJSON<AdminSession>('/api/auth/session'),
  login: (username: string, password: string, remember: boolean) =>
    requestJSON<AdminSession>('/api/auth/login', {
      method: 'POST',
      body: jsonBody({ username, password, remember }),
    }),
  logout: () => requestCommand('/api/auth/logout', { method: 'POST' }),
  status: () => requestJSON<ServiceStatus>('/api/status'),
  updateStatus: (refresh = false) =>
    requestJSON<UpdateStatus>(refresh ? '/api/update?refresh=1' : '/api/update'),
  applyUpdate: () => requestJSON<UpdateStatus>('/api/update', { method: 'POST' }),
  accounts: async () => (await requestJSON<AccountsResponse>('/api/accounts')).accounts,
  accountExits: async () =>
    (await requestJSON<{ exits: AccountExit[] }>('/api/accounts/exits')).exits,
  models: async () => (await requestJSON<ModelsResponse>('/api/models')).models,
  cooldowns: async () => (await requestJSON<CooldownsResponse>('/api/cooldowns')).cooldowns,
  requests: async () => (await requestJSON<RequestsResponse>('/api/requests')).requests,
  config: () => requestJSON<ServiceConfig>('/api/config'),
  checkProxies: async (indices: number[], signal: AbortSignal) =>
    (
      await requestJSON<{ checks: ProxyCheck[] }>('/api/proxies/check', {
        method: 'POST',
        body: jsonBody({ indices }),
        signal,
      })
    ).checks,
  usage: (query: URLSearchParams, signal: AbortSignal) =>
    requestJSON<UsageReport>(`/api/usage?${query.toString()}`, { signal }),
  usagePairs: async (query: URLSearchParams) =>
    (await requestJSON<{ pairs: UsagePair[] }>(`/api/usage/pairs?${query.toString()}`)).pairs,
  usageQuotas: () => requestJSON<QuotaReport>('/api/usage/quotas'),
  usageRecords: (query: URLSearchParams, signal: AbortSignal) =>
    requestJSON<UsageRecordPage>(`/api/usage/records?${query.toString()}`, { signal }),
  usageExportURL: (query: URLSearchParams) => appURL(`/api/usage/records.csv?${query.toString()}`),
  requestBody: (id: string) =>
    requestJSON<RequestBody>(`/api/requests/${encodeURIComponent(id)}/body`),
  createAccount: async (input: AccountLoginInput, view: string) =>
    (
      await requestJSON<AccountTaskResponse>('/api/accounts', {
        method: 'POST',
        body: jsonBody({ ...input, view }),
      })
    ).task,
  chromeImportProfiles: async () =>
    (await requestJSON<ChromeProfilesResponse>('/api/accounts/import/chrome')).profiles,
  checkChromeImportTiers: async (
    accountIDs: string[],
    proxy: string,
    onResult: (item: ChromeProfileTier) => void,
    signal?: AbortSignal,
  ): Promise<void> => {
    const response = await send('/api/accounts/import/chrome/tiers', {
      method: 'POST',
      body: jsonBody({ account_ids: accountIDs, proxy }),
      signal: signal ?? null,
    })
    const reader = response.body?.getReader()
    if (!reader) return
    const decoder = new TextDecoder()
    let buffer = ''
    for (;;) {
      const { value, done } = await reader.read()
      if (done) break
      buffer += decoder.decode(value, { stream: true })
      for (;;) {
        const newline = buffer.indexOf('\n')
        if (newline < 0) break
        const line = buffer.slice(0, newline).trim()
        buffer = buffer.slice(newline + 1)
        if (line !== '') onResult(JSON.parse(line) as ChromeProfileTier)
      }
    }
    const tail = (buffer + decoder.decode()).trim()
    if (tail !== '') onResult(JSON.parse(tail) as ChromeProfileTier)
  },
  importChromeAccounts: async (input: ChromeImportInput) =>
    (
      await requestJSON<AccountTaskResponse>('/api/accounts/import/chrome', {
        method: 'POST',
        body: jsonBody(input),
      })
    ).task,
  cookieBrowsers: async (proxy: string) =>
    (
      await requestJSON<{ browsers: CookieBrowser[] }>(
        `/api/accounts/import/browsers?${new URLSearchParams({ proxy })}`,
      )
    ).browsers,
  discoverCookieAccounts: async (input: CookieImportInput) =>
    (
      await requestJSON<{ accounts: CookieBrowser[] }>('/api/accounts/import/cookies/discover', {
        method: 'POST',
        body: jsonBody(input),
      })
    ).accounts,
  importCookieAccounts: async (input: CookieAccountsInput) =>
    (
      await requestJSON<AccountTaskResponse>('/api/accounts/import/cookies', {
        method: 'POST',
        body: jsonBody(input),
      })
    ).task,
  dismissAccountTask: (id: string) =>
    requestCommand(`/api/accounts/tasks/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  activePairing: () => requestJSON<PairingToken>('/api/pairing'),
  createPairing: () => requestJSON<PairingToken>('/api/pairing', { method: 'POST' }),
  updateAccount: (id: string, draft: AccountDraft, signal?: AbortSignal) =>
    requestCommand(`/api/accounts/${encodeURIComponent(id)}`, {
      method: 'PUT',
      body: jsonBody(draft),
      signal: signal ?? null,
    }),
  setAccountState: (id: string, state: 'ready' | 'disabled') =>
    requestCommand(`/api/accounts/${encodeURIComponent(id)}/state`, {
      method: 'PUT',
      body: jsonBody({ state }),
    }),
  deleteAccount: (id: string, keepalive: boolean) =>
    requestCommand(`/api/accounts/${encodeURIComponent(id)}`, { method: 'DELETE', keepalive }),
  loginAccount: async (id: string, view: string) =>
    (
      await requestJSON<AccountTaskResponse>(`/api/accounts/${encodeURIComponent(id)}/login`, {
        method: 'POST',
        body: jsonBody({ view }),
      })
    ).task,
  verifyAccount: async (id: string, view: string) =>
    (
      await requestJSON<AccountTaskResponse>(`/api/accounts/${encodeURIComponent(id)}/verify`, {
        method: 'POST',
        body: jsonBody({ view }),
      })
    ).task,
  loginViewURL: (view: string) => socketURL(`/api/login-view/${encodeURIComponent(view)}`),
  paths: (path: string, kind = '') =>
    requestJSON<PathListing>(
      `/api/paths?path=${encodeURIComponent(path)}${kind ? `&kind=${encodeURIComponent(kind)}` : ''}`,
    ),
  pickPath: (path: string) =>
    requestJSON<{ path: string }>(`/api/paths/pick?path=${encodeURIComponent(path)}`, {
      method: 'POST',
    }),
  refreshAccount: (id: string) =>
    requestJSON<AccountRefresh>(`/api/accounts/${encodeURIComponent(id)}/refresh`, {
      method: 'POST',
    }),
  refreshAccounts: async (ids: string[]) =>
    (
      await requestJSON<AccountTaskResponse>('/api/accounts/refresh', {
        method: 'POST',
        body: jsonBody({ ids }),
      })
    ).task,
  startService: () => requestJSON<ServiceStatus>('/api/control/start', { method: 'POST' }),
  stopService: () => requestJSON<ServiceStatus>('/api/control/stop', { method: 'POST' }),
  restartService: () => requestJSON<ServiceStatus>('/api/control/restart', { method: 'POST' }),
  downloadCamoufox: () => requestJSON<ServiceStatus>('/api/camoufox/download', { method: 'POST' }),
  camoufoxLocal: () => requestJSON<CamoufoxLocalReport>('/api/camoufox/local'),
  camoufoxVersions: () => requestJSON<CamoufoxVersionReport>('/api/camoufox/versions'),
  clearLogs: () => requestCommand('/api/logs', { method: 'DELETE' }),
  firstEventLatency: async () =>
    (await requestJSON<{ latencies: FirstEventLatency[] }>('/api/first-event-latency')).latencies,
  saveConfig: (config: ServiceConfig) =>
    requestJSON<ServiceConfig>('/api/config', {
      method: 'PUT',
      body: jsonBody(config),
    }),
  clearCooldown: (accountID: string, scope: string) =>
    requestCommand(
      `/api/accounts/${encodeURIComponent(accountID)}/cooldowns/${encodeURIComponent(scope)}`,
      { method: 'DELETE' },
    ),
  cancelRequest: (id: string) =>
    requestCommand(`/api/requests/${encodeURIComponent(id)}/cancel`, {
      method: 'POST',
    }),
  prompts: async () => (await requestJSON<{ prompts: PromptSummary[] }>('/api/prompts')).prompts,
  promptPage: (pageSize: number, pageToken: string) => {
    const query = new URLSearchParams({ page_size: String(pageSize) })
    if (pageToken !== '') query.set('page_token', pageToken)
    return requestJSON<{ prompts: PromptSummary[]; next_page_token?: string }>(
      `/api/prompts?${query.toString()}`,
    )
  },
  prompt: <T>(id: string) => requestJSON<SavedPrompt<T>>(`/api/prompts/${encodeURIComponent(id)}`),
  savePrompt: <T>(id: string, prompt: PromptInput<T>, keepalive = false) =>
    requestJSON<PromptSummary>(`/api/prompts/${encodeURIComponent(id)}`, {
      method: 'PUT',
      body: jsonBody(prompt),
      keepalive,
    }),
  renamePrompt: (id: string, title: string, description: string) =>
    requestJSON<PromptSummary>(`/api/prompts/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: jsonBody({ title, description }),
    }),
  copyPrompt: (id: string, copy: string, title: string) =>
    requestJSON<PromptSummary>(`/api/prompts/${encodeURIComponent(id)}/copy`, {
      method: 'POST',
      body: jsonBody({ id: copy, title }),
    }),
  deletePrompt: (id: string) =>
    requestCommand(`/api/prompts/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  uploadPromptMedia: async (file: Blob, mimeType: string) =>
    (
      await requestJSON<{ id: string }>('/api/prompts/media', {
        method: 'POST',
        headers: { 'Content-Type': mimeType || 'application/octet-stream' },
        body: file,
      })
    ).id,
  generatedImages: async () =>
    (await requestJSON<{ images: GeneratedImage[] }>('/api/prompts/media')).images,
  deleteGeneratedImage: (id: string, keepalive: boolean) =>
    requestCommand(`/api/prompts/media/${encodeURIComponent(id)}`, {
      method: 'DELETE',
      keepalive,
    }),
  generateTitle: async (model: string, prompt: string, answer: string) =>
    (
      await requestJSON<{ title: string }>('/api/prompts/title', {
        method: 'POST',
        body: jsonBody({ model, prompt, answer }),
      })
    ).title,
  systemInstructions: async () =>
    (await requestJSON<{ presets: SystemInstructionPreset[] }>('/api/prompts/system-instructions'))
      .presets,
  saveSystemInstruction: (preset: SystemInstructionPreset) =>
    requestCommand(`/api/prompts/system-instructions/${encodeURIComponent(preset.id)}`, {
      method: 'PUT',
      body: jsonBody(preset),
    }),
  deleteSystemInstruction: (id: string) =>
    requestCommand(`/api/prompts/system-instructions/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),
}

// openAdminEvents 建立唯一的管理状态 SSE 连接
export function openAdminEvents(
  onEvent: (event: AdminEvent) => void,
  onOpen: () => void,
  onError?: () => void,
): EventSource {
  const source = new EventSource(appURL('/api/events'))
  source.onopen = onOpen
  source.onerror = () => {
    onError?.()
    void api
      .session()
      .then((session) => {
        if (!session.authenticated) window.dispatchEvent(new Event('admin-session-expired'))
      })
      .catch(() => {})
  }
  source.onmessage = (message: MessageEvent<string>) =>
    onEvent(JSON.parse(message.data) as AdminEvent)
  return source
}
