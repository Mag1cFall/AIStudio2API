export type Locale = 'zh-CN' | 'zh-TW' | 'en' | 'ja' | 'ko' | 'fr' | 'de'

export type TabID =
  | 'logs'
  | 'accounts'
  | 'access'
  | 'models'
  | 'requests'
  | 'usage'
  | 'settings'
  | 'playground'
  | 'version'

export type AccountState =
  | 'ready'
  | 'busy'
  | 'cooldown'
  | 'auth_required'
  | 'restricted'
  | 'unavailable'
  | 'disabled'

export interface Account {
  id: string
  label: string
  note?: string
  enabled: boolean
  state: AccountState
  proxy: string
  egress: string
  locale: string
  timezone: string
  models: string[]
  benefit_tier: string
  message: string
  // added_at 是账户加入列表的时间
  added_at?: string
  // pairing_renewed_at 是远程添加的账户最近一次由原电脑续签的时间
  pairing_renewed_at?: string
  // transition 是账户正在进行的后台操作：draining 停用收尾并关闭 Worker，syncing 同步模型目录，saving 保存配置，refreshing 立即刷新
  transition?: 'draining' | 'syncing' | 'saving' | 'refreshing'
  // transition_step 是后台操作当前的步骤：等该账户的在途请求结束、读取权益与模型目录、核对验证状态
  transition_step?: 'waiting' | 'catalog' | 'verifying'
  // transition_index 与 transition_total 是立即刷新当前步骤的序号与步数
  transition_index?: number
  transition_total?: number
  // transition_since 是进入当前后台阶段的时刻
  transition_since?: string
  active_requests: number
  // catalog_error 是已有模型目录的账户最近一次目录同步失败的原因
  catalog_error?: string
  // verification_required 表示账户因 Google 要求完成账户验证而受限，可在账户页打开验证页扫码
  verification_required?: boolean
  // device_bound_session 表示账户为设备绑定会话且缺少续签材料，约 2 小时内失效
  // 判定依据含 __Secure-1PSIDRTS、DBSC 载荷长度的 1PSIDTS/3PSIDTS 或绑定标记
  device_bound_session?: boolean
  // login_expiring 表示账户仍可使用，但 Google 已拒绝续签材料，当前登录到期后需要重新登录
  login_expiring?: boolean
  // migrated_models 是账户目录中被 Google 迁移到任务接口的模型 ID
  migrated_models?: string[]
  // callable_models 是账户按选号的同一判定可以调用的模型 ID，不看账户的启用、状态与冷却
  callable_models: string[]
}

// AccountExit 是一个账户出口代理的公网 IP 与按 IP 定位的国家，proxy 为空时是直连，查询失败时 error 为原因
export interface AccountExit {
  proxy: string
  ip?: string
  country?: string
  timezone?: string
  locale?: string
  error?: string
}

interface ProxyPoolEntry {
  proxy: string
  available: boolean
  accounts: number
  checked_at?: string
  error?: string
}

export interface AccountRefresh {
  account: Account
  previous_tier: string
  tier: string
  previous_models: number
  models: number
}

export interface AccountDraft {
  label: string
  note: string
  enabled: boolean
  proxy: string
  locale: string
  timezone: string
}

export interface AccountLoginInput {
  proxy: string
  locale: string
  timezone: string
}

export interface ChromeImportProfile {
  id: string
  profile: string
  display_name: string
  email: string
  imported?: boolean
  benefit_tier?: string
  // restricted 是账户服务受限的原因，受限的账户不能导入
  restricted: string
}

// ChromeProfileTier 是按需检测单个本机 Chrome 账号权益的流式结果
export interface ChromeProfileTier {
  id: string
  benefit_tier?: string
  restricted?: string
  error?: string
}

export interface PairingToken {
  token: string
  expires_at: string
}

export interface ChromeImportInput extends AccountLoginInput {
  accounts: { id: string; email: string }[]
}

// CookieAccountItem 是一次 Cookie 导入中的一个账户：识别出的邮箱、Cookie 文本或调试浏览器地址与会话序号
export interface CookieAccountItem {
  email: string
  cookies: string
  cdp: string
  auth_user: number
}

// CookieAccountsInput 是一次导入的 Cookie 账户与共用的账户环境，语言与时区为空时按出口位置填写
export interface CookieAccountsInput extends AccountLoginInput {
  items: CookieAccountItem[]
}

// AccountTaskItem 是账户任务中的一个账户，label 为邮箱，浏览器登录完成前为空
export interface AccountTaskItem {
  label: string
  state: 'pending' | 'running' | 'done' | 'failed'
  code?: string
  error?: string
  // step 是处理中的账户当前的步骤：等待登录、读取浏览器里的登录状态、检查 AI Studio 访问、保存账户、核对验证状态、等待扫码验证
  step?: 'login' | 'reading' | 'checking' | 'saving' | 'verifying' | 'verify'
  // note 是进行中的账户最近一次核对验证状态没有成功的原因
  note?: string
}

// AccountTask 是在服务端运行的添加、重新登录、验证或刷新账户任务，view 为显示登录或验证画面的窗口 ID；刷新任务中账户的 label 为账户 ID
export interface AccountTask {
  id: string
  kind: 'login' | 'relogin' | 'verify' | 'chrome' | 'cookies' | 'browser' | 'refresh'
  view?: string
  state: 'running' | 'done' | 'failed'
  items: AccountTaskItem[]
  started_at: string
}

// CookieImportInput 是识别 Cookie 中账户时提交的 Cookie 文本与出口代理
export interface CookieImportInput {
  cookies: string
  proxy: string
}

export interface CookieBrowser {
  address: string
  browser: string
  email: string
  auth_user: number
  imported: boolean
  signed_out: boolean
  // device_bound 表示会话为设备绑定（含 __Secure-1PSIDRTS 或 DBSC 载荷长度的 1PSIDTS/3PSIDTS），导入副本约 2 小时内失效
  device_bound: boolean
  error: string
  // restricted 是账户服务受限的原因，受限的账户不能导入
  restricted: string
  // sign_in_required 为真时该账户已导入且需要重新登录，导入时原地更新它的认证状态
  sign_in_required: boolean
  benefit_tier?: string
}

interface AccountCounters {
  total: number
  ready: number
  busy: number
  cooldown: number
  auth_required: number
}

// PreparationStatus 是 Camoufox 是否就绪、是否正在下载或解压、正在进行的下载与最近一次准备失败的原因
export interface PreparationStatus {
  ready: boolean
  preparing: boolean
  download?: { received: number; total: number }
  error?: string
}

export interface ServiceStatus {
  state: 'STOPPED' | 'LAUNCHING' | 'RUNNING'
  running: boolean
  ready: boolean
  version: string
  active_requests: number
  accounts: AccountCounters
  camoufox: PreparationStatus
  chrome_import: boolean
  android: boolean
  transition?: ServiceTransition
  transition_since?: string
  time: string
}

// ServiceTransition 是生成服务的启停阶段：
// 启动（检测代理池、等待 Camoufox、等待首个目录、开始预热）与停止（停止在途请求、等目录同步停止、关闭 Worker）
export type ServiceTransition =
  | 'probe_proxies'
  | 'wait_camoufox'
  | 'wait_catalog'
  | 'start_prewarm'
  | 'cancel_requests'
  | 'wait_catalog_stop'
  | 'close_workers'

export interface UpdateStatus {
  current: string
  latest?: string
  available: boolean
  mode: 'binary' | 'container' | 'development' | 'managed'
  managed_by?: string
  notes?: string
  url?: string
  published_at?: string
  checked_at?: string
  error?: string
  // error_kind 在 GitHub 限流导致检查失败时为 rate_limited，其余失败时省略
  error_kind?: 'rate_limited'
  // retry_at 是检查失败后服务端预计恢复并重新检查的时刻，只在 error 非空时出现
  retry_at?: string
  updating: boolean
  progress?: UpdateProgress
  log_dir: string
}

// UpdateProgress 是进行中的在线更新的阶段与发行包的已下载和总字节数，总字节数未知时为 0
export interface UpdateProgress {
  stage: 'download' | 'install' | 'restart'
  downloaded: number
  total: number
}

export interface AdminLog {
  time: string
  level: 'INFO' | 'WARN' | 'ERROR'
  source: string
  message: string
  fields?: LogField[]
  stage?: AdminLogStage
  event: string
  request?: RequestLog
}

// LogField 是日志按顺序排列的一个字段，key 为英文标识
export interface LogField {
  key: string
  value: string
}

// AdminLogStage 是分阶段运行日志所属的阶段，step 与 steps 为当前步骤与总步骤数，state 为结束状态
interface AdminLogStage {
  name: string
  step?: number
  steps?: number
  state?: 'completed' | 'failed' | 'cancelled'
}

interface RequestLog {
  id: string
  state: 'running' | 'completed' | 'tool_calls' | 'limited' | 'blocked' | 'failed' | 'cancelled'
  started_at?: string
  model?: string
  method?: string
  path?: string
  status?: number
  duration_ms?: number
  tool_calls?: number
  finish_reason?: string
  error?: string
  input_messages?: number
  input_text_chars?: number
  input_media?: number
  input_media_bytes?: number
  input_files?: number
  parameters?: Record<string, string>
  first_event_ms?: number
  proof_ms?: number
  proof_phases?: ProofPhases
  upstream_bytes?: number
  channel?: UpstreamChannel
  usage?: {
    input_tokens: number
    cached_tokens: number
    reasoning_tokens: number
    reply_tokens: number
    output_tokens: number
    total_tokens: number
    average_tokens_per_second?: number
    speed_warning?: 'buffered' | 'stalled'
    speed_note?: 'whole_request'
  }
}

// ModelPrice 是模型价格表中的一行，input 与 output 为每百万 token 美元
// 按次计价时对应 input_per_request 或 output_per_request 为真
export interface ModelPrice {
  text?: string
  label?: string
  up_to?: number
  thinking?: boolean
  input?: number
  input_per_request?: boolean
  output?: number
  output_per_request?: boolean
}

// ModelDetails 是官网模型卡片中的说明、别名、提醒、价格与日期，日期为 Unix 秒
interface ModelDetails {
  summary?: string
  alias?: string
  warning?: string
  docs_url?: string
  model_card_url?: string
  release_date?: number
  knowledge_cutoff?: number
  pricing?: ModelPrice[]
  pricing_url?: string
  pricing_note?: string
}

interface Language {
  code: string
  name: string
}

// VoiceDetail 是音色的试听地址、音高、描述、口音、性别、特质与用途
export interface VoiceDetail {
  name: string
  sample_url?: string
  pitch?: string
  descriptions?: string[]
  locale?: string
  accent?: string
  gender?: string
  trait?: string
  use_case?: string
}

export interface Model {
  id: string
  name: string
  description?: string
  methods: string[]
  input_token_limit?: number
  output_token_limit?: number
  temperature?: number
  max_temperature?: number
  top_p?: number
  top_k?: number
  thinking_levels?: ThinkingLevel[]
  default_thinking_level?: ThinkingLevel
  thinking_budget?: ThinkingBudget
  tool_compatibility?: [string, string][]
  details?: ModelDetails
  capabilities?: Record<string, boolean>
  capability_options?: Record<string, string[]>
  voice_details?: VoiceDetail[]
  // default_voice 是 Live 模型默认选中的音色，实时翻译模型默认不选
  default_voice?: string
  languages?: Language[]
  access_modes?: number[]
  paid?: boolean
  // hidden 表示官网前端已配置、ListModels 尚未列出、经上游确认可用的模型
  hidden?: boolean
  agent_model?: string
  channels?: UpstreamChannel[]
  // unavailable 是本服务调用不了模型的原因：只对付费 API key 开放，或上游没有提供任何方法；调用得了时没有
  unavailable?: 'paid_api_key' | 'no_methods'
}

export type ThinkingLevel = 'MINIMAL' | 'LOW' | 'MEDIUM' | 'HIGH' | 'EXTRA_HIGH'

// ThinkingBudget 是可设思考预算的模型的预算默认值、上下限与能否关闭思考
export interface ThinkingBudget {
  default?: number
  max?: number
  min?: number
  can_disable?: boolean
}

export type UpstreamChannel = 'playground' | 'build' | 'assistant'

export interface Cooldown {
  account_id: string
  account_label: string
  channel: UpstreamChannel | 'search'
  model_id: string
  scope: string
  until: string
  reason?: string
}

export type RequestState = 'queued' | 'running' | 'completed' | 'cancelled' | 'failed'

export interface RequestSummary {
  id: string
  model: string
  account_id: string
  account_label: string
  channel?: UpstreamChannel
  state: RequestState
  started_at: string
  // sent_at 是最近一次取得账户发往上游的时刻
  sent_at?: string
  // last_data_at 是最近一次收到上游输出的时刻
  last_data_at?: string
}

// FirstEventLatency 是一个模型与通道近期原请求首事件等待的 p95 与样本数
export interface FirstEventLatency {
  model: string
  channel: UpstreamChannel
  samples: number
  p95_ms: number
}

// PathListing 是路径选择器当前位置的内容，path 为空表示文件系统根列表
// CamoufoxInstallation 是本机识别到的一个 Camoufox
export interface CamoufoxInstallation {
  path: string
  dir: string
  version: string
  source: string
  builtin: boolean
  same_major: boolean
  firefox_major: number
  warning?: string
  unavailable_features?: string[]
}

// CamoufoxLocalReport 对应 GET /api/camoufox/local
export interface CamoufoxLocalReport {
  builtin_version: string
  firefox_major: number
  installations: CamoufoxInstallation[]
}

// CamoufoxRelease 是可下载的一个 Camoufox 版本标签
export interface CamoufoxRelease {
  tag: string
  version: string
  builtin: boolean
  same_major: boolean
  firefox_major: number
  has_asset: boolean
  installed: boolean
}

// CamoufoxVersionReport 对应 GET /api/camoufox/versions
export interface CamoufoxVersionReport {
  builtin_version: string
  firefox_major: number
  versions: CamoufoxRelease[]
}

export interface PathListing {
  path: string
  parent: string
  entries: { name: string; path: string; dir: boolean }[]
}

export interface ServiceConfig {
  auto_start: boolean
  hide_dock_icon: boolean
  request_body_log: boolean
  log_file: boolean
  log_max_total_mb: number
  admin_auth_enabled: boolean
  admin_username: string
  admin_password?: string
  admin_password_set: boolean
  build_native_nonstream: boolean
  nonstream_keepalive: boolean
  fake_stream: boolean
  output_continuation_step: number
  youtube_links: boolean
  // youtube_links_processing 是 YouTube 链接转换出的视频的处理方式：default 与官网相同，agentic 在支持的模型上使用 AGENTIC
  youtube_links_processing: 'default' | 'agentic'
  // file_sharing 允许把上传的文件与生成的视频设为知道链接的任何人可查看，file_sharing_uploads 与 file_sharing_videos 让没有指定 share 的上传与视频任务也分享
  file_sharing: boolean
  file_sharing_uploads: boolean
  file_sharing_videos: boolean
  search_model_aliases: boolean
  discover_hidden_models: boolean
  google_search: boolean
  continuation_rewrite: boolean
  continuation_prompt: string
  reply_tool: boolean
  user_message_rewrite: 'off' | 'traditional' | 'martian'
  thinking_guard: boolean
  strip_thought_signatures: boolean
  first_event_hedge: string
  first_event_hedge_models: string
  first_event_timeout: string
  auth_states: string
  listen_addr: string
  preview_listen_addr: string
  proxy_api_key: string
  active_listen_addr: string
  reserved_listen_addr: string
  active_preview_listen_addr: string
  management_restart_required: boolean
  service_restart_required: boolean
  active_requests: number
  proxy: string
  active_proxy: string
  proxy_pool: ProxyPoolEntry[]
  init_timeout: string
  request_timeout: string
  warm_worker_limit: number
  max_active_workers: number
  warm_startup_concurrency: number
  per_account_concurrency: number
  max_account_switches: number
  // account_switch_interval 是同一请求换号前从上一次失败起等待的秒数，off 为不等待
  account_switch_interval: string
  // max_quota_switches 是同一请求因额度用尽换号的次数上限，off 为不限
  max_quota_switches: string
  // max_high_demand_switches 是上游返回 503 后的换号次数上限，shared 为与 max_account_switches 共用
  max_high_demand_switches: string
  routing_strategy: 'round-robin' | 'fill-first'
  account_order: string
  upstream_channels: UpstreamChannel[]
  model_mapping: string
  model_groups: string
  model_channels: string
  model_accounts: string
  api_key_accounts: string
  waa_backend: 'camoufox' | 'spidermonkey'
  camoufox_headed: boolean
  camoufox_browser_mode: 'isolated' | 'shared'
  // camoufox_path 与 camoufox_version 都为空时使用内置版本，填了路径以路径为准
  camoufox_path: string
  camoufox_version: string
  camoufox_builtin_version: string
  camoufox_firefox_major: number
  camoufox_active_version: string
  camoufox_version_warning: string
  camoufox_unavailable_features?: string[]
  camoufox_display_available: boolean
  media_output: 'inline' | 'url'
  media_base_url: string
  build_chat_models: boolean
  build_chat_protocol: 'auto' | 'agency' | 'legacy'
  // hide_models 是逗号分隔、不在公开 API 中提供的目录模型 ID
  hide_models: string
  // generate_content_accounts 是逗号分隔、被迁移到任务接口的模型改走 GenerateContent 的账户 ID
  generate_content_accounts: string
  // build_chat_accounts 是逗号分隔、专用于 -build 对话模型的账户 ID
  build_chat_accounts: string
  // sillytavern_api_keys 是逗号分隔、For SillyTavern 各项生效的 API key，为空时对全部 key 生效
  sillytavern_api_keys: string
  environment: string[]
  invalid: InvalidConfigValue[]
}

// InvalidConfigValue 是加载时取值无效、按默认值生效的配置项
export interface InvalidConfigValue {
  key: string
  value: string
  reason: string
}

export type UsageDimension = 'model' | 'account' | 'channel' | 'protocol' | 'state' | 'api_key'

export type UsageFilters = Partial<Record<UsageDimension, string[]>>

interface UsageLatency {
  avg_ms: number
  p50_ms: number
  p95_ms: number
  p99_ms: number
}

export interface UsageStats {
  requests: number
  succeeded: number
  failed: number
  canceled: number
  rate_limited: number
  input_tokens: number
  cached_tokens: number
  reasoning_tokens: number
  reply_tokens: number
  total_tokens: number
  duration: UsageLatency
  first_event: UsageLatency
  queue_avg_ms: number
  last_at?: string
  // searches 是上游响应带有 Google 搜索依据的请求数
  searches: number
}

// UsageUpstream 汇总实际发往上游的生成调用，含换号前失败与对冲落败的每一次
export interface UsageUpstream {
  calls: number
  succeeded: number
  failed: number
  canceled: number
}

interface UsageBucket extends UsageStats {
  at: string
  cost: number
}

interface UsageGroup extends UsageStats {
  key: string
  // upstream 只在账户与模型维度给出
  upstream?: UsageUpstream
}

export interface UsagePair extends UsageStats {
  account: string
  model: string
}

export interface QuotaModelSummary {
  id: string
  avg_day_ok: number
  avg_day_in_tokens: number
  recent_hour_ok: number
  today_ok: number
  today_in_tokens: number
}

// QuotaLimit 是一个账户撞到一个模型每日限额的观测，同一账户每个配额日一条
export interface QuotaLimit {
  account: string
  model: string
  time: string
  // tier 是撞限时账户的权益档位，没有记录档位的请求没有此项
  tier?: string
  // requests 是报文写明的每日次数上限
  requests?: number
  // input_tokens 是撞到每日 Token 上限当日的输入 Token 用量
  input_tokens?: number
  // old 表示这是估算窗口之外、该账户自己最近一次的记录
  old?: boolean
}

// 触发套餐限额的配额日内成功调用总数。不能作为上游明确给出的次数上限。
export interface QuotaPlanSample {
  account: string
  model: string
  tier?: string
  qday: string
  requests: number
}

export interface QuotaReport {
  today_qday: string
  quota_start: string
  next_reset: string
  models: QuotaModelSummary[]
  limits: QuotaLimit[]
  plan_samples?: QuotaPlanSample[]
  searches: QuotaSearchUsage[]
}

// QuotaSearchUsage 是一个账户今日声明了 Google 搜索的成功次数，limit 是上游报出的每日上限，没有撞过时为 0
interface QuotaSearchUsage {
  account: string
  requests: number
  limit: number
}

interface UsageSeries {
  key: string
  other?: boolean
  requests: number[]
  tokens: number[]
}

export interface UsageReport {
  from: string
  to: string
  bucket_seconds: number
  generated_at: string
  latest_at?: string
  totals: UsageStats
  previous: UsageStats
  cost: number
  previous_cost: number
  api_key_cost: Record<string, number>
  unpriced_models: string[]
  recent: { minutes: number; requests: number; tokens: number }
  buckets: UsageBucket[]
  stack_by: UsageDimension
  series: UsageSeries[]
  groups: Record<UsageDimension | 'status', UsageGroup[]>
  options: Record<UsageDimension, string[]>
}

interface RequestAttempt {
  account: string
  model?: string
  channel: string
  error: string
  duration_ms: number
}

// ProofPhases 是 WAA 耗时的分项毫秒数
export interface ProofPhases {
  lock_ms: number
  interaction_ms: number
  refresh_ms: number
  compute_ms: number
}

export interface UsageRecord {
  id: string
  time: string
  protocol: string
  path: string
  model: string
  // model_group 是请求所用的模型组名，model 为实际回答的成员
  model_group?: string
  account: string
  channel: string
  api_key: string
  status: number
  state: string
  duration_ms: number
  first_event_ms: number
  last_output_ms: number
  first_output_tokens: number
  output_chunks: number
  reasoning_chunks: number
  max_chunk_gap_ms: number
  queue_ms: number
  proof_ms: number
  proof_phases: ProofPhases
  input_tokens: number
  cached_tokens: number
  reasoning_tokens: number
  reply_tokens: number
  total_tokens: number
  tool_calls: number
  error: string
  attempts: RequestAttempt[]
  has_body: boolean
}

export interface UsageRecordPage {
  items: UsageRecord[]
  next_cursor?: string
}

export interface RequestBody {
  id: string
  time: string
  request: string
  request_size: number
  response: string
  response_size: number
}

export type AdminEvent =
  | { type: 'status'; data: ServiceStatus }
  | { type: 'log'; data: AdminLog }
  | { type: 'accounts'; data: { accounts: Account[] } }
  | { type: 'models'; data: { models: Model[] } }
  | { type: 'cooldowns'; data: Cooldown[] }
  | { type: 'account_tasks'; data: { tasks: AccountTask[] } }
  | { type: 'request'; data: RequestSummary }

export interface PromptSummary {
  id: string
  title: string
  model: string
  description: string
  created_at: string
  updated_at: string
  // turns 是保存时对话的消息条数，没有记录时缺省
  turns?: number
  // tokens 是保存时整段对话的 token 数，没有记录时缺省
  tokens?: number
}

// GeneratedImage 是保存的对话中由模型生成的一张图片，size 为删除后释放的字节数
export interface GeneratedImage {
  id: string
  mime_type: string
  size: number
  created_at: string
  prompt_id: string
  prompt_title: string
}

export interface PromptInput<T> {
  title: string
  model: string
  description: string
  turns?: number
  tokens?: number
  data: T
}

export interface SavedPrompt<T> extends PromptSummary {
  data: T
}

export interface SystemInstructionPreset {
  id: string
  title: string
  text: string
}
