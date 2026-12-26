package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/i18n"
	"github.com/Mag1cFall/AIStudio2API/internal/webui"
)

// AdminService 定义管理端依赖的账户、配置、启停、请求与事件服务接口
type AdminService interface {
	Status(context.Context) (AdminStatus, error)
	CatalogModels(context.Context) ([]aistudio.Model, error)
	Accounts(context.Context) ([]AdminAccount, error)
	AccountExits(context.Context) ([]AccountExit, error)
	CheckProxies(context.Context, []int) ([]ProxyCheck, error)
	CreateAccount(context.Context, AccountCreateInput, *camoufoxnative.LiveView) (AdminAccount, error)
	ChromeImportProfiles(context.Context) ([]ChromeImportProfile, error)
	CheckChromeImportTiers(context.Context, ChromeTierCheckInput, func(ChromeProfileTier)) error
	CookieBrowsers(ctx context.Context, proxy string) ([]CookieBrowser, error)
	DiscoverCookieAccounts(context.Context, CookieImportInput) ([]CookieBrowser, error)
	ImportChromeAccountBatch(context.Context, ChromeImportInput, func(int, func(*AccountTaskItem)))
	ImportAccountState(context.Context, AccountStateInput) (AdminAccount, error)
	RenewAccountCookies(ctx context.Context, accountID string, token string, cookies []aistudio.StateCookie) (AdminAccount, error)
	UpdateAccount(context.Context, string, AccountInput) (AdminAccount, error)
	SetAccountState(ctx context.Context, accountID string, state string) (AdminAccount, error)
	DeleteAccount(context.Context, string) error
	LoginAccount(context.Context, string, *camoufoxnative.LiveView) (AdminAccount, error)
	VerifyAccount(context.Context, string, *camoufoxnative.LiveView) (AdminAccount, error)
	RefreshAccount(context.Context, string) (AdminAccountRefresh, error)
	StartService(context.Context) (AdminStatus, error)
	StopService(context.Context) (AdminStatus, error)
	RestartService(context.Context) (AdminStatus, error)
	DownloadCamoufox(context.Context) (AdminStatus, error)
	CamoufoxVersions(context.Context) (camoufoxnative.ReleaseCatalog, error)
	CamoufoxLocal(context.Context) (camoufoxnative.LocalCatalog, error)
	ClearLogs(context.Context) error
	RuntimeConfig(context.Context) (RuntimeConfig, error)
	UpdateRuntimeConfig(context.Context, RuntimeConfig) (RuntimeConfig, error)
	Cooldowns(context.Context) ([]AdminCooldown, error)
	ClearCooldown(ctx context.Context, accountID string, scope string) error
	Requests(context.Context) ([]AdminRequest, error)
	CancelRequest(context.Context, string) error
	Events(context.Context) (<-chan AdminEvent, error)
	FirstEventLatencies() []FirstEventLatency
	RecordAccessStart(AccessLog)
	RecordAccessLog(AccessLog)
}

type AdminStatus struct {
	State          string                     `json:"state"`
	Running        bool                       `json:"running"`
	Ready          bool                       `json:"ready"`
	Version        string                     `json:"version"`
	ActiveRequests int                        `json:"active_requests"`
	Accounts       AdminAccountCounts         `json:"accounts"`
	Camoufox       camoufoxnative.Preparation `json:"camoufox"`
	ChromeImport   bool                       `json:"chrome_import"`
	// Android 表示程序是安卓版，管理页据此检查手机系统有没有暂停 Termux
	Android bool `json:"android"`
	// Transition 是生成服务正在进行的启动或停止步骤，没有时省略
	// 启动：probe_proxies 检测代理池，wait_camoufox 等待 Camoufox 下载
	// 启动续：wait_catalog 等待首个账户读取模型目录，start_prewarm 开始预热 WAA Worker
	// 停止：cancel_requests 停止在途请求，wait_catalog_stop 等待模型目录同步停止，close_workers 关闭 WAA Worker
	Transition string `json:"transition,omitempty"`
	// TransitionSince 是进入当前步骤的时刻，没有步骤时省略
	TransitionSince *time.Time `json:"transition_since,omitempty"`
	// Time 是生成这份状态的服务端时刻，管理页以它换算各阶段的已用时间
	Time time.Time `json:"time"`
}

// InvalidConfigValue 表示加载时取值无效、按默认值生效的一个配置项
type InvalidConfigValue struct {
	Key    string `json:"key"`
	Value  string `json:"value"`
	Reason string `json:"reason"`
}

type AdminLog struct {
	Time    time.Time   `json:"time"`
	Level   string      `json:"level"`
	Source  string      `json:"source"`
	Message string      `json:"message"`
	Fields  []LogField  `json:"fields,omitempty"`
	Stage   *LogStage   `json:"stage,omitempty"`
	Event   string      `json:"event"`
	Request *RequestLog `json:"request,omitempty"`
}

// LogField 是日志按顺序排列的一个字段，Key 为英文标识
type LogField struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// LogStage 是分阶段运行日志所属的阶段，Step 与 Steps 为当前步骤与总步骤数，State 为结束状态 completed、failed 或 cancelled
type LogStage struct {
	Name  string `json:"name"`
	Step  int    `json:"step,omitempty"`
	Steps int    `json:"steps,omitempty"`
	State string `json:"state,omitempty"`
}

type RequestLog struct {
	ID                     string                 `json:"id"`
	State                  string                 `json:"state"`
	StartedAt              time.Time              `json:"started_at,omitzero"`
	Model                  string                 `json:"model,omitempty"`
	Method                 string                 `json:"method,omitempty"`
	Path                   string                 `json:"path,omitempty"`
	Status                 int                    `json:"status,omitempty"`
	DurationMS             float64                `json:"duration_ms,omitempty"`
	Usage                  *RequestLogUsage       `json:"usage,omitempty"`
	ToolCalls              int                    `json:"tool_calls,omitempty"`
	ReplyTool              bool                   `json:"reply_tool,omitempty"`
	ReplyToolCalls         *int                   `json:"reply_tool_calls,omitempty"`
	ReplyToolContinuations *int                   `json:"reply_tool_continuations,omitempty"`
	FinishReason           string                 `json:"finish_reason,omitempty"`
	Error                  string                 `json:"error,omitempty"`
	InputMessages          int                    `json:"input_messages,omitempty"`
	InputTextChars         int                    `json:"input_text_chars,omitempty"`
	InputMedia             int                    `json:"input_media,omitempty"`
	InputMediaBytes        int64                  `json:"input_media_bytes,omitempty"`
	InputFiles             int                    `json:"input_files,omitempty"`
	Parameters             map[string]string      `json:"parameters,omitempty"`
	FirstEventMS           float64                `json:"first_event_ms,omitempty"`
	QueueMS                float64                `json:"queue_ms,omitempty"`
	ProofMS                float64                `json:"proof_ms,omitempty"`
	ProofPhases            *RequestLogProofPhases `json:"proof_phases,omitempty"`
	UpstreamBytes          int64                  `json:"upstream_bytes,omitempty"`
	Channel                string                 `json:"channel,omitempty"`
}

// RequestLogProofPhases 是请求日志中生成 WAA proof 的分项，SettingsSkipped 是空闲不够而没有做的运行设置步数
type RequestLogProofPhases struct {
	ProofPhasesMS
	SettingsSkipped int `json:"settings_skipped,omitempty"`
}

// RequestLogUsage 区分输入、缓存命中、思考、回复与输出速率；SpeedWarning 非空时标黄提示异常，SpeedNote 非空时仅说明估算口径
type RequestLogUsage struct {
	InputTokens            int64   `json:"input_tokens"`
	CachedTokens           int64   `json:"cached_tokens"`
	ReasoningTokens        int64   `json:"reasoning_tokens"`
	ReplyTokens            int64   `json:"reply_tokens"`
	OutputTokens           int64   `json:"output_tokens"`
	TotalTokens            int64   `json:"total_tokens"`
	AverageTokensPerSecond float64 `json:"average_tokens_per_second,omitempty"`
	SpeedWarning           string  `json:"speed_warning,omitempty"`
	SpeedNote              string  `json:"speed_note,omitempty"`
}

type AccessLog struct {
	Status                 int
	Latency                time.Duration
	FirstEvent             time.Duration
	FirstOutput            int64
	LastOutput             time.Duration
	OutputChunks           int
	ReasoningChunks        int
	MaxChunkGap            time.Duration
	NonStream              bool
	TrailingError          string
	QueueWait              time.Duration
	AttemptStart           time.Duration
	Proof                  ProofTiming
	UpstreamBytes          int64
	Usage                  *aistudio.Usage
	ToolCalls              int
	ReplyTool              bool
	ReplyToolCalls         int
	ReplyToolContinuations int
	InputMessages          int
	InputTextChars         int
	InputMedia             int
	InputMediaBytes        int64
	InputFiles             int
	Temperature            string
	TopP                   string
	Thinking               string
	MaxOutputTokens        string
	RequestID              string
	Method                 string
	Path                   string
	Model                  string
	// ModelGroup 是请求经由的模型组名，直接调用单模型或映射别名时为空
	ModelGroup             string
	Account                string
	Channel                string
	FinishReason           string
	Error                  string
	Canceled               bool
	Generation             bool
	Attempts               []RequestAttempt
	UpstreamCalls          []UpstreamCall
	Authorized             bool
	// APIKey 是请求所用 API key 的标识，没有配置 key 时为空
	APIKey string
	// Searched 表示上游响应带有 Google 搜索依据
	Searched          bool
	OutputImages      int
	OutputSongs       int
	AudioSeconds      int64
	AudioVideoSeconds int64
}

type AdminAccountCounts struct {
	Total        int `json:"total"`
	Ready        int `json:"ready"`
	Busy         int `json:"busy"`
	Cooldown     int `json:"cooldown"`
	AuthRequired int `json:"auth_required"`
}

type AdminAccount struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	Note        string   `json:"note,omitempty"`
	Enabled     bool     `json:"enabled"`
	State       string   `json:"state"`
	Proxy       string   `json:"proxy"`
	Egress      string   `json:"egress"`
	Locale      string   `json:"locale"`
	Timezone    string   `json:"timezone"`
	Models      []string `json:"models"`
	BenefitTier string   `json:"benefit_tier"`
	Message     string   `json:"message"`

	// AddedAt 是账户初次加入的时间，旧账户配置未记录时取目录创建时间或配置文件时间
	AddedAt *time.Time `json:"added_at,omitempty"`
	// PairingRenewedAt 是远程配对账户最近一次由原电脑续签的时间，没有经配对续签时省略
	PairingRenewedAt *time.Time `json:"pairing_renewed_at,omitempty"`

	// Transition 是账户正在进行的后台操作，没有时省略
	// draining 停用排水并关 Worker，syncing 同步模型目录，saving 保存配置或登录态，refreshing 立即刷新
	Transition string `json:"transition,omitempty"`
	// TransitionStep 是后台操作当前的步骤，操作没有分步时省略
	// waiting 为等该账户的在途请求结束，catalog 为读取权益与模型目录，verifying 为发一次生成请求核对验证状态
	TransitionStep string `json:"transition_step,omitempty"`
	// TransitionIndex 与 TransitionTotal 是立即刷新当前步骤的序号与步数，其他操作省略
	TransitionIndex int `json:"transition_index,omitempty"`
	TransitionTotal int `json:"transition_total,omitempty"`
	// TransitionSince 是进入当前操作或步骤的时刻，没有后台操作时省略
	TransitionSince *time.Time `json:"transition_since,omitempty"`
	ActiveRequests  int        `json:"active_requests"`
	// CatalogError 是已有模型目录的账户最近一次目录同步失败的原因，下一次同步成功后省略
	CatalogError string `json:"catalog_error,omitempty"`
	// VerificationRequired 表示账户因上游要求验证而受限，可在验证页完成验证后恢复
	VerificationRequired bool `json:"verification_required,omitempty"`
	// DeviceBoundSession 表示账户处于无本地 Chrome OAuth 与远程配对续签材料的设备绑定会话，约 2 小时内失效
	// 判定依据为已持久化 device_bound 标记，或含 __Secure-1PSIDRTS、DBSC 载荷长度的 __Secure-1PSIDTS / __Secure-3PSIDTS
	DeviceBoundSession bool `json:"device_bound_session,omitempty"`
	// LoginExpiring 表示账户仍可使用，但续签材料已被 Google 拒绝，当前会话到期后需要重新登录
	LoginExpiring bool `json:"login_expiring,omitempty"`
	// MigratedModels 是账户目录中被 Google 迁移到任务接口的模型 ID，没有时省略
	MigratedModels []string `json:"migrated_models,omitempty"`
	// CallableModels 是账户按选号的同一判定可以调用的模型 ID，不看账户的启用、状态与冷却
	CallableModels []string `json:"callable_models"`
}

// AccountExit 表示一个账户出口代理的公网 IP 与按 IP 定位的国家、时区和语言，Proxy 为空时是直连，查询失败时 Error 为原因
type AccountExit struct {
	Proxy    string `json:"proxy"`
	IP       string `json:"ip,omitempty"`
	Country  string `json:"country,omitempty"`
	Timezone string `json:"timezone,omitempty"`
	Locale   string `json:"locale,omitempty"`
	Error    string `json:"error,omitempty"`
}

// ProxyCheck 是一次手动连通检测的结果，按生效代理池中的下标定位，避免回传代理凭据。
type ProxyCheck struct {
	Index      int       `json:"index"`
	Available  bool      `json:"available"`
	DurationMS int64     `json:"duration_ms"`
	CheckedAt  time.Time `json:"checked_at"`
}

type AdminProxy struct {
	Proxy     string     `json:"proxy"`
	Available bool       `json:"available"`
	Accounts  int        `json:"accounts"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	Error     string     `json:"error,omitempty"`
}

type AdminAccountRefresh struct {
	Account        AdminAccount `json:"account"`
	PreviousTier   string       `json:"previous_tier"`
	Tier           string       `json:"tier"`
	PreviousModels int          `json:"previous_models"`
	Models         int          `json:"models"`
}

type AccountInput struct {
	Label    string `json:"label"`
	Note     string `json:"note"`
	Enabled  bool   `json:"enabled"`
	Proxy    string `json:"proxy"`
	Locale   string `json:"locale"`
	Timezone string `json:"timezone"`
}

type AccountCreateInput struct {
	Proxy    string `json:"proxy"`
	Locale   string `json:"locale"`
	Timezone string `json:"timezone"`
}

type CookieImportInput struct {
	Cookies string `json:"cookies"`
	Proxy   string `json:"proxy"`
}

type ChromeImportProfile struct {
	ID          string `json:"id"`
	Profile     string `json:"profile"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	// Imported 表示该邮箱已存在于账户列表中（需要重新登录或受限）
	Imported bool `json:"imported,omitempty"`
	// BenefitTier 是该账户已知或检测出的 AI Studio 权益等级，未检测时省略
	BenefitTier string `json:"benefit_tier,omitempty"`
	// Restricted 是该账户服务受限的原因，受限的账户不能导入
	Restricted string `json:"restricted"`
}

type ChromeTierCheckInput struct {
	AccountIDs []string `json:"account_ids"`
	Proxy      string   `json:"proxy"`
}

type ChromeProfileTier struct {
	ID          string `json:"id"`
	BenefitTier string `json:"benefit_tier,omitempty"`
	Restricted  string `json:"restricted,omitempty"`
	Error       string `json:"error,omitempty"`
}

// CookieBrowser 表示远程调试浏览器或粘贴 Cookie 中识别出的单个 AI Studio 账户条目
type CookieBrowser struct {
	Address   string `json:"address"`
	Browser   string `json:"browser"`
	Email     string `json:"email"`
	AuthUser  int    `json:"auth_user"`
	Imported  bool   `json:"imported"`
	SignedOut bool   `json:"signed_out"`
	Error     string `json:"error"`
	// Restricted 是该账户服务受限的原因，受限的账户不能导入
	Restricted string `json:"restricted"`

	// DeviceBound 表示会话为缺少本地 Chrome OAuth 续签材料的设备绑定副本，导入后约 2 小时内失效
	// 判定依据为含持久化 device_bound 标记、__Secure-1PSIDRTS 或 DBSC 载荷长度的 __Secure-1PSIDTS / __Secure-3PSIDTS
	DeviceBound bool `json:"device_bound"`
	// SignInRequired 表示该账户已导入且需要重新登录，导入时原地更新它的认证状态
	SignInRequired bool `json:"sign_in_required"`
	// BenefitTier 是识别阶段读取到的 AI Studio 权益等级，未读取到时省略
	BenefitTier string `json:"benefit_tier,omitempty"`
}

type ChromeImportInput struct {
	AccountIDs []string `json:"account_ids"`
	Proxy      string   `json:"proxy"`
	Locale     string   `json:"locale"`
	Timezone   string   `json:"timezone"`
}

type RuntimeConfig struct {
	AutoStart                 bool                 `json:"auto_start"`
	HideDockIcon              bool                 `json:"hide_dock_icon"`
	RequestBodyLog            bool                 `json:"request_body_log"`
	AdminAuthEnabled          bool                 `json:"admin_auth_enabled"`
	AdminUsername             string               `json:"admin_username"`
	AdminPassword             *string              `json:"admin_password,omitempty"`
	AdminPasswordSet          bool                 `json:"admin_password_set"`
	SavedAdminPassword        string               `json:"-"`
	BuildNativeNonstream      bool                 `json:"build_native_nonstream"`
	NonstreamKeepalive        bool                 `json:"nonstream_keepalive"`
	FakeStream                bool                 `json:"fake_stream"`
	YouTubeLinks              bool                 `json:"youtube_links"`
	FileSharing               bool                 `json:"file_sharing"`
	FileSharingUploads        bool                 `json:"file_sharing_uploads"`
	FileSharingVideos         bool                 `json:"file_sharing_videos"`
	StripThoughtSignatures    bool                 `json:"strip_thought_signatures"`
	SearchModelAliases        bool                 `json:"search_model_aliases"`
	DiscoverHiddenModels      bool                 `json:"discover_hidden_models"`
	GoogleSearch              bool                 `json:"google_search"`
	FirstEventHedge           string               `json:"first_event_hedge"`
	FirstEventHedgeModels     string               `json:"first_event_hedge_models"`
	NeonHedgeEnabled          *bool                `json:"neon_hedge_enabled"`
	NeonHedgeSeconds          *int                 `json:"neon_hedge_seconds"`
	FirstEventTimeout         string               `json:"first_event_timeout"`
	ContinuationRewrite       bool                 `json:"continuation_rewrite"`
	ContinuationPrompt        string               `json:"continuation_prompt"`
	OutputContinuationStep    int                  `json:"output_continuation_step"`
	ReplyTool                 bool                 `json:"reply_tool"`
	UserMessageRewrite        string               `json:"user_message_rewrite"`
	ThinkingGuard             bool                 `json:"thinking_guard"`
	LogFile                   bool                 `json:"log_file"`
	LogMaxTotalMB             int                  `json:"log_max_total_mb"`
	AuthStates                string               `json:"auth_states"`
	ListenAddr                string               `json:"listen_addr"`
	APIKey                    string               `json:"proxy_api_key"`
	ActiveListenAddr          string               `json:"active_listen_addr"`
	ReservedListenAddr        string               `json:"reserved_listen_addr"`
	PreviewListenAddr         string               `json:"preview_listen_addr"`
	ActivePreviewListenAddr   string               `json:"active_preview_listen_addr"`
	ManagementRestartRequired bool                 `json:"management_restart_required"`
	ServiceRestartRequired    bool                 `json:"service_restart_required"`
	ActiveRequests            int                  `json:"active_requests"`
	Proxy                     string               `json:"proxy"`
	ActiveProxy               string               `json:"active_proxy"`
	ProxyPool                 []AdminProxy         `json:"proxy_pool"`
	InitTimeout               string               `json:"init_timeout"`
	RequestTimeout            string               `json:"request_timeout"`
	WarmWorkerLimit           int                  `json:"warm_worker_limit"`
	MaxActiveWorkers          int                  `json:"max_active_workers"`
	WarmStartupConcurrency    int                  `json:"warm_startup_concurrency"`
	PerAccountConcurrency     int                  `json:"per_account_concurrency"`
	RoutingStrategy           string               `json:"routing_strategy"`
	AccountOrder              string               `json:"account_order"`
	MaxAccountSwitches        int                  `json:"max_account_switches"`
	AccountSwitchInterval     string               `json:"account_switch_interval"`
	MaxQuotaSwitches          string               `json:"max_quota_switches"`
	MaxHighDemandSwitches     string               `json:"max_high_demand_switches"`
	UpstreamChannels          []string             `json:"upstream_channels"`
	ModelMapping              string               `json:"model_mapping"`
	ModelGroups               string               `json:"model_groups"`
	ModelChannels             string               `json:"model_channels"`
	ModelAccounts             string               `json:"model_accounts"`
	APIKeyAccounts            string               `json:"api_key_accounts"`
	WAABackend                string               `json:"waa_backend"`
	CamoufoxHeaded              bool                 `json:"camoufox_headed"`
	CamoufoxBrowserMode         string               `json:"camoufox_browser_mode"`
	CamoufoxPath                string               `json:"camoufox_path"`
	CamoufoxVersion             string               `json:"camoufox_version"`
	CamoufoxBuiltinVersion      string               `json:"camoufox_builtin_version"`
	CamoufoxFirefoxMajor        int                  `json:"camoufox_firefox_major"`
	CamoufoxActiveVersion       string               `json:"camoufox_active_version"`
	CamoufoxVersionWarning      string               `json:"camoufox_version_warning"`
	CamoufoxUnavailableFeatures []string             `json:"camoufox_unavailable_features,omitempty"`
	CamoufoxDisplayAvailable    bool                 `json:"camoufox_display_available"`
	MediaOutput               string               `json:"media_output"`
	MediaBaseURL              string               `json:"media_base_url"`
	BuildChatModels           bool                 `json:"build_chat_models"`
	BuildChatProtocol         string               `json:"build_chat_protocol"`
	HideModels                string               `json:"hide_models"`
	GenerateContentAccounts   string               `json:"generate_content_accounts"`
	BuildChatAccounts         string               `json:"build_chat_accounts"`
	SillyTavernAPIKeys        string               `json:"sillytavern_api_keys"`
	Environment               []string             `json:"environment"`
	Invalid                   []InvalidConfigValue `json:"invalid"`
}

type AdminCooldown struct {
	AccountID    string    `json:"account_id"`
	AccountLabel string    `json:"account_label"`
	Channel      string    `json:"channel"`
	ModelID      string    `json:"model_id"`
	Scope        string    `json:"scope"`
	Until        time.Time `json:"until"`
	Reason       string    `json:"reason,omitempty"`
}

type AdminRequest struct {
	ID           string    `json:"id"`
	Model        string    `json:"model"`
	AccountID    string    `json:"account_id"`
	AccountLabel string    `json:"account_label"`
	Channel      string    `json:"channel,omitempty"`
	State        string    `json:"state"`
	StartedAt    time.Time `json:"started_at"`
	// SentAt 是请求最近一次取得账户发往上游的时刻，排队中为零值
	SentAt time.Time `json:"sent_at,omitzero"`
	// LastDataAt 是最近一次收到上游输出的时刻，收到首个输出前为零值
	LastDataAt time.Time `json:"last_data_at,omitzero"`
}

// AdminEvent 是管理事件流中的一个事件
// Data 为 json.RawMessage 时是已编码的事件数据，管理事件流原样写出
type AdminEvent struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

func (s *server) registerAdmin(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/accounts", s.handleAccounts)
	mux.HandleFunc("GET /api/accounts/exits", s.handleAccountExits)
	mux.HandleFunc("POST /api/accounts", s.handleCreateAccount)
	mux.HandleFunc("GET /api/accounts/import/chrome", s.handleChromeImportProfiles)
	mux.HandleFunc("POST /api/accounts/import/chrome/tiers", s.handleCheckChromeImportTiers)
	mux.HandleFunc("POST /api/accounts/import/chrome", s.handleImportChromeAccounts)
	mux.HandleFunc("GET /api/accounts/import/browsers", s.handleCookieBrowsers)
	mux.HandleFunc("POST /api/accounts/import/cookies/discover", s.handleDiscoverCookieAccounts)
	mux.HandleFunc("POST /api/accounts/import/cookies", s.handleImportCookieAccounts)
	mux.HandleFunc("GET /api/accounts/tasks", s.handleAccountTasks)
	mux.HandleFunc("DELETE /api/accounts/tasks/{id}", s.handleDeleteAccountTask)
	mux.HandleFunc("GET /api/pairing", s.handleActivePairing)
	mux.HandleFunc("POST /api/pairing", s.handleCreatePairing)
	mux.HandleFunc("GET /api/paths", s.handlePaths)
	mux.HandleFunc("POST /api/paths/pick", s.handlePickPath)
	mux.HandleFunc("PUT /api/accounts/{id}", s.handleUpdateAccount)
	mux.HandleFunc("PUT /api/accounts/{id}/state", s.handleSetAccountState)
	mux.HandleFunc("DELETE /api/accounts/{id}", s.handleDeleteAccount)
	mux.HandleFunc("POST /api/accounts/{id}/login", s.handleLoginAccount)
	mux.HandleFunc("POST /api/accounts/{id}/verify", s.handleVerifyAccount)
	mux.HandleFunc("GET /api/login-view/{view}", s.handleLoginView)
	mux.HandleFunc("POST /api/accounts/{id}/refresh", s.handleRefreshAccount)
	mux.HandleFunc("POST /api/accounts/refresh", s.handleRefreshAccounts)
	mux.HandleFunc("POST /api/control/start", s.handleStartService)
	mux.HandleFunc("POST /api/control/stop", s.handleStopService)
	mux.HandleFunc("POST /api/control/restart", s.handleRestartService)
	mux.HandleFunc("POST /api/camoufox/download", s.handleDownloadCamoufox)
	mux.HandleFunc("GET /api/camoufox/versions", s.handleCamoufoxVersions)
	mux.HandleFunc("GET /api/camoufox/local", s.handleCamoufoxLocal)
	mux.HandleFunc("DELETE /api/logs", s.handleClearLogs)
	mux.HandleFunc("GET /api/config", s.handleRuntimeConfig)
	mux.HandleFunc("PUT /api/config", s.handleUpdateRuntimeConfig)
	mux.HandleFunc("POST /api/proxies/check", s.handleCheckProxies)
	mux.HandleFunc("GET /api/first-event-latency", s.handleFirstEventLatencies)
	mux.HandleFunc("GET /api/cooldowns", s.handleCooldowns)
	mux.HandleFunc("DELETE /api/accounts/{id}/cooldowns/{scope}", s.handleClearCooldown)
	mux.HandleFunc("GET /api/requests", s.handleRequests)
	mux.HandleFunc("POST /api/video-tokens", s.handleVideoTokens)
	mux.HandleFunc("POST /api/requests/{id}/cancel", s.handleCancelRequest)
	mux.HandleFunc("GET /api/events", s.handleAdminEvents)
}

func (s *server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) handleStatus(w http.ResponseWriter, r *http.Request) {
	status, err := s.config.Admin.Status(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleAdminModels(w http.ResponseWriter, r *http.Request) {
	models, err := s.config.Admin.CatalogModels(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]aistudio.Model{"models": models})
}

func (s *server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.config.Admin.Accounts(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]AdminAccount{"accounts": accounts})
}

func (s *server) handleCheckProxies(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Indices []int `json:"indices"`
	}
	if err := decodeJSON(r, &input); err != nil || len(input.Indices) == 0 {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "Missing proxy indices")
		return
	}
	checks, err := s.config.Admin.CheckProxies(r.Context(), input.Indices)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]ProxyCheck{"checks": checks})
}

func (s *server) handleAccountExits(w http.ResponseWriter, r *http.Request) {
	exits, err := s.config.Admin.AccountExits(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]AccountExit{"exits": exits})
}

func (s *server) handleChromeImportProfiles(w http.ResponseWriter, r *http.Request) {
	profiles, err := s.config.Admin.ChromeImportProfiles(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]ChromeImportProfile{"profiles": profiles})
}

// handleCheckChromeImportTiers 以 NDJSON 逐条输出所选 Chrome 账号的权益检测结果；首条结果前出错仍返回常规错误 JSON
func (s *server) handleCheckChromeImportTiers(w http.ResponseWriter, r *http.Request) {
	var input ChromeTierCheckInput
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if len(input.AccountIDs) == 0 {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "未选择 Chrome 账号")
		return
	}
	flusher, _ := w.(http.Flusher)
	started := false
	err := s.config.Admin.CheckChromeImportTiers(r.Context(), input, func(item ChromeProfileTier) {
		if !started {
			started = true
			w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
		}
		if line, marshalErr := json.Marshal(item); marshalErr == nil {
			_, _ = w.Write(append(line, '\n'))
			if flusher != nil {
				flusher.Flush()
			}
		}
	})
	if err != nil && !started {
		writeAdminUpstreamError(w, err)
		return
	}
	if !started {
		w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
		w.WriteHeader(http.StatusOK)
	}
}

func (s *server) handleCookieBrowsers(w http.ResponseWriter, r *http.Request) {
	browsers, err := s.config.Admin.CookieBrowsers(r.Context(), r.URL.Query().Get("proxy"))
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]CookieBrowser{"browsers": browsers})
}

func (s *server) handleDiscoverCookieAccounts(w http.ResponseWriter, r *http.Request) {
	var input CookieImportInput
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	accounts, err := s.config.Admin.DiscoverCookieAccounts(r.Context(), input)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]CookieBrowser{"accounts": accounts})
}

func (s *server) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	var input AccountInput
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	account, err := s.config.Admin.UpdateAccount(r.Context(), r.PathValue("id"), input)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]AdminAccount{"account": account})
}

func (s *server) handleSetAccountState(w http.ResponseWriter, r *http.Request) {
	var input struct {
		State string `json:"state"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	account, err := s.config.Admin.SetAccountState(r.Context(), r.PathValue("id"), input.State)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]AdminAccount{"account": account})
}

func (s *server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	if err := s.config.Admin.DeleteAccount(r.Context(), r.PathValue("id")); err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleRefreshAccount(w http.ResponseWriter, r *http.Request) {
	refresh, err := s.config.Admin.RefreshAccount(r.Context(), r.PathValue("id"))
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, refresh)
}

func (s *server) handleStartService(w http.ResponseWriter, r *http.Request) {
	status, err := s.config.Admin.StartService(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleDownloadCamoufox(w http.ResponseWriter, r *http.Request) {
	status, err := s.config.Admin.DownloadCamoufox(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleCamoufoxVersions(w http.ResponseWriter, r *http.Request) {
	catalog, err := s.config.Admin.CamoufoxVersions(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, "upstream_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, catalog)
}

func (s *server) handleCamoufoxLocal(w http.ResponseWriter, r *http.Request) {
	catalog, err := s.config.Admin.CamoufoxLocal(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, catalog)
}

func (s *server) handleStopService(w http.ResponseWriter, r *http.Request) {
	status, err := s.config.Admin.StopService(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleRestartService(w http.ResponseWriter, r *http.Request) {
	status, err := s.config.Admin.RestartService(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleClearLogs(w http.ResponseWriter, r *http.Request) {
	if err := s.config.Admin.ClearLogs(r.Context()); err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	config, err := s.config.Admin.RuntimeConfig(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, config)
}

func (s *server) handleFirstEventLatencies(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string][]FirstEventLatency{"latencies": s.config.Admin.FirstEventLatencies()})
}

func (s *server) handleUpdateRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	var config RuntimeConfig
	if err := decodeJSON(r, &config); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err := s.adminAuth.ValidateConfigUpdate(r, config.AdminAuthEnabled); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}
	updated, err := s.config.Admin.UpdateRuntimeConfig(r.Context(), config)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	s.adminAuth.ApplyConfig(updated.AdminAuthEnabled, updated.AdminUsername, updated.SavedAdminPassword, w, r)
	writeJSON(w, http.StatusOK, updated)
}

func (s *server) handleCooldowns(w http.ResponseWriter, r *http.Request) {
	cooldowns, err := s.config.Admin.Cooldowns(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]AdminCooldown{"cooldowns": cooldowns})
}

func (s *server) handleClearCooldown(w http.ResponseWriter, r *http.Request) {
	if err := s.config.Admin.ClearCooldown(r.Context(), r.PathValue("id"), r.PathValue("scope")); err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleRequests(w http.ResponseWriter, r *http.Request) {
	requests, err := s.config.Admin.Requests(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]AdminRequest{"requests": requests})
}

func (s *server) handleCancelRequest(w http.ResponseWriter, r *http.Request) {
	if err := s.config.Admin.CancelRequest(r.Context(), r.PathValue("id")); err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// adminEventBatchLimit 是单次管理事件流写入合并的最大事件数
const adminEventBatchLimit = 64

func appendAdminEventSSE(buf *bytes.Buffer, event AdminEvent) error {
	buf.WriteString("data: ")
	if encoded, ok := event.Data.(json.RawMessage); ok {
		buf.WriteString(`{"type":`)
		buf.Write(appendJSONString(nil, event.Type))
		buf.WriteString(`,"data":`)
		buf.Write(encoded)
		buf.WriteString("}\n\n")
		return nil
	}
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	buf.Write(data)
	buf.WriteString("\n\n")
	return nil
}

func (s *server) handleAdminEvents(w http.ResponseWriter, r *http.Request) {
	events, err := s.config.Admin.Events(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	if err := streamHeaders(w); err != nil {
		return
	}
	tasks := s.accountTasks.subscribe(r.Context())
	var buf bytes.Buffer
	buf.Grow(4096)
	flushBuf := func() error {
		if buf.Len() == 0 {
			return nil
		}
		_, writeErr := w.Write(buf.Bytes())
		buf.Reset()
		if writeErr != nil {
			return writeErr
		}
		return flushResponse(w)
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			if err := appendAdminEventSSE(&buf, event); err != nil {
				return
			}
			closed := false
			for count := 1; count < adminEventBatchLimit; count++ {
				select {
				case next, nextOK := <-events:
					if !nextOK {
						closed = true
						count = adminEventBatchLimit
						break
					}
					if err := appendAdminEventSSE(&buf, next); err != nil {
						return
					}
				default:
					count = adminEventBatchLimit
				}
			}
			if err := flushBuf(); err != nil {
				return
			}
			if closed {
				return
			}
		case list := <-tasks:
			if err := appendAdminEventSSE(&buf, AdminEvent{Type: "account_tasks", Data: map[string][]AccountTask{"tasks": list}}); err != nil {
				return
			}
			if err := flushBuf(); err != nil {
				return
			}
		}
	}
}

func writeAdminUpstreamError(w http.ResponseWriter, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	writeAdminError(w, statusFromError(err), codeFromError(err, "upstream_error"), err.Error())
}

// handleI18nMessages 只读返回指定语言的服务文案翻译表，按内容 ETag 支持 304 条件缓存
func (s *server) handleI18nMessages(w http.ResponseWriter, r *http.Request) {
	locale := r.PathValue("locale")
	header := w.Header()
	header.Set("Cache-Control", "no-cache")
	header.Set("Content-Type", "application/json; charset=utf-8")
	if locale == i18n.Source {
		const sourceETag = `"i18n-source"`
		header.Set("ETag", sourceETag)
		if webui.ETagMatches(r.Header.Get("If-None-Match"), sourceETag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		header.Set("Content-Length", "2")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
		return
	}
	raw, ok := i18n.Messages(locale)
	if !ok {
		http.NotFound(w, r)
		return
	}
	etag := webui.WeakETag(raw)
	header.Add("Vary", "Accept-Encoding")
	header.Set("ETag", etag)
	if webui.ETagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if webui.AcceptsEncoding(r.Header.Get("Accept-Encoding"), "gzip") {
		raw, _ = i18n.MessagesGzip(locale)
		header.Set("Content-Encoding", "gzip")
	}
	header.Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}
