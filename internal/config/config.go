package config

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultAuthStates         = "auth"
	defaultListenAddr         = "127.0.0.1:2048"
	defaultPreviewListenAddr  = "127.0.0.1:2050"
	defaultInitTimeout        = 2 * time.Minute
	defaultRequestTimeout     = 30 * time.Minute
	defaultWarmWorkerLimit    = 10
	defaultMaxActiveWorkers   = 20
	camoufoxWarmWorkerLimit   = 5
	camoufoxMaxActiveWorkers  = 10
	defaultWarmConcurrency    = 5
	defaultAccountConcurrency = 2
)

type configField struct {
	key string
	set func(*Config, string) error
	get func(Config) string
}

// configFields 按写入 .env 的固定顺序列出全部配置键
var configFields = []configField{
	textField("AISTUDIO_AUTH_STATES", func(c *Config) *string { return &c.AuthStates }, strings.TrimSpace),
	textField("LISTEN_ADDR", func(c *Config) *string { return &c.ListenAddr }, strings.TrimSpace),
	textField("PREVIEW_LISTEN_ADDR", func(c *Config) *string { return &c.PreviewListenAddr }, strings.TrimSpace),
	textField("PROXY_API_KEY", func(c *Config) *string { return &c.ProxyAPIKey }, strings.TrimSpace),
	textField("API_KEY_ACCOUNTS", func(c *Config) *string { return &c.APIKeyAccounts }, strings.TrimSpace),
	textField("PROXY", func(c *Config) *string { return &c.Proxy }, strings.TrimSpace),
	durationField("INIT_TIMEOUT", func(c *Config) *time.Duration { return &c.InitTimeout }),
	durationField("REQUEST_TIMEOUT", func(c *Config) *time.Duration { return &c.RequestTimeout }),
	nonNegativeIntField("WARM_WORKER_LIMIT", func(c *Config) *int { return &c.WarmWorkerLimit }),
	intField("MAX_ACTIVE_WORKERS", func(c *Config) *int { return &c.MaxActiveWorkers }),
	intField("WARM_STARTUP_CONCURRENCY", func(c *Config) *int { return &c.WarmStartupConcurrency }),
	intField("PER_ACCOUNT_CONCURRENCY", func(c *Config) *int { return &c.PerAccountConcurrency }),
	textField("ROUTING_STRATEGY", func(c *Config) *string { return &c.RoutingStrategy }, strings.TrimSpace),
	textField("ACCOUNT_ORDER", func(c *Config) *string { return &c.AccountOrder }, strings.TrimSpace),
	{
		key: "MAX_ACCOUNT_SWITCHES",
		set: setMaxAccountSwitches,
		get: func(c Config) string { return strconv.Itoa(c.MaxAccountSwitches) },
	},
	textField("ACCOUNT_SWITCH_INTERVAL", func(c *Config) *string { return &c.AccountSwitchInterval }, lowerTrim),
	textField("MAX_QUOTA_SWITCHES", func(c *Config) *string { return &c.MaxQuotaSwitches }, lowerTrim),
	textField("MAX_HIGH_DEMAND_SWITCHES", func(c *Config) *string { return &c.MaxHighDemandSwitches }, lowerTrim),
	{
		key: "UPSTREAM_CHANNELS",
		set: func(c *Config, value string) error { c.UpstreamChannels = parseUpstreamChannels(value); return nil },
		get: func(c Config) string { return strings.Join(c.UpstreamChannels, ",") },
	},
	textField("MODEL_MAPPING", func(c *Config) *string { return &c.ModelMapping }, strings.TrimSpace),
	textField("MODEL_GROUPS", func(c *Config) *string { return &c.ModelGroups }, strings.TrimSpace),
	textField("MODEL_CHANNELS", func(c *Config) *string { return &c.ModelChannels }, strings.TrimSpace),
	textField("MODEL_ACCOUNTS", func(c *Config) *string { return &c.ModelAccounts }, strings.TrimSpace),
	textField("HIDE_MODELS", func(c *Config) *string { return &c.HideModels }, strings.TrimSpace),
	textField("GENERATE_CONTENT_ACCOUNTS", func(c *Config) *string { return &c.GenerateContentAccounts }, strings.TrimSpace),
	textField("BUILD_CHAT_ACCOUNTS", func(c *Config) *string { return &c.BuildChatAccounts }, strings.TrimSpace),
	textField("WAA_BACKEND", func(c *Config) *string { return &c.WAABackend }, lowerTrim),
	boolField("CAMOUFOX_HEADED", func(c *Config) *bool { return &c.CamoufoxHeaded }),
	textField("CAMOUFOX_BROWSER_MODE", func(c *Config) *string { return &c.CamoufoxBrowserMode }, lowerTrim),
	textField("CAMOUFOX_PATH", func(c *Config) *string { return &c.CamoufoxPath }, strings.TrimSpace),
	textField("CAMOUFOX_VERSION", func(c *Config) *string { return &c.CamoufoxVersion }, strings.TrimSpace),
	textField("MEDIA_OUTPUT", func(c *Config) *string { return &c.MediaOutput }, lowerTrim),
	textField("MEDIA_BASE_URL", func(c *Config) *string { return &c.MediaBaseURL }, strings.TrimSpace),
	boolField("AUTO_START", func(c *Config) *bool { return &c.AutoStart }),
	boolField("HIDE_DOCK_ICON", func(c *Config) *bool { return &c.HideDockIcon }),
	boolField("REQUEST_BODY_LOG", func(c *Config) *bool { return &c.RequestBodyLog }),
	boolField("LOG_FILE", func(c *Config) *bool { return &c.LogFile }),
	intField("LOG_MAX_TOTAL_MB", func(c *Config) *int { return &c.LogMaxTotalMB }),
	boolField("ADMIN_AUTH_ENABLED", func(c *Config) *bool { return &c.AdminAuthEnabled }),
	textField("ADMIN_USERNAME", func(c *Config) *string { return &c.AdminUsername }, strings.TrimSpace),
	textField("ADMIN_PASSWORD", func(c *Config) *string { return &c.AdminPassword }, nil),
	boolField("BUILD_NATIVE_NONSTREAM", func(c *Config) *bool { return &c.BuildNativeNonstream }),
	boolField("BUILD_CHAT_MODELS", func(c *Config) *bool { return &c.BuildChatModels }),
	textField("BUILD_CHAT_PROTOCOL", func(c *Config) *string { return &c.BuildChatProtocol }, lowerTrim),
	boolField("NONSTREAM_KEEPALIVE", func(c *Config) *bool { return &c.NonstreamKeepalive }),
	boolField("FAKE_STREAM", func(c *Config) *bool { return &c.FakeStream }),
	boolField("YOUTUBE_LINKS", func(c *Config) *bool { return &c.YouTubeLinks }),
	textField("YOUTUBE_LINKS_PROCESSING", func(c *Config) *string { return &c.YouTubeLinksProcessing }, lowerTrim),
	boolField("FILE_SHARING", func(c *Config) *bool { return &c.FileSharing }),
	boolField("FILE_SHARING_UPLOADS", func(c *Config) *bool { return &c.FileSharingUploads }),
	boolField("FILE_SHARING_VIDEOS", func(c *Config) *bool { return &c.FileSharingVideos }),
	boolField("STRIP_THOUGHT_SIGNATURES", func(c *Config) *bool { return &c.StripThoughtSignatures }),
	boolField("SEARCH_MODEL_ALIASES", func(c *Config) *bool { return &c.SearchModelAliases }),
	boolField("DISCOVER_HIDDEN_MODELS", func(c *Config) *bool { return &c.DiscoverHiddenModels }),
	boolField("GOOGLE_SEARCH", func(c *Config) *bool { return &c.GoogleSearch }),
	textField("FIRST_EVENT_HEDGE", func(c *Config) *string { return &c.FirstEventHedge }, lowerTrim),
	textField("FIRST_EVENT_HEDGE_MODELS", func(c *Config) *string { return &c.FirstEventHedgeModels }, strings.TrimSpace),
	textField("FIRST_EVENT_TIMEOUT", func(c *Config) *string { return &c.FirstEventTimeout }, lowerTrim),
	boolField("CONTINUATION_REWRITE", func(c *Config) *bool { return &c.ContinuationRewrite }),
	textField("CONTINUATION_PROMPT", func(c *Config) *string { return &c.ContinuationPrompt }, strings.TrimSpace),
	intField("OUTPUT_CONTINUATION_STEP", func(c *Config) *int { return &c.OutputContinuationStep }),
	boolField("REPLY_TOOL", func(c *Config) *bool { return &c.ReplyTool }),
	textField("USER_MESSAGE_REWRITE", func(c *Config) *string { return &c.UserMessageRewrite }, lowerTrim),
	boolField("THINKING_GUARD", func(c *Config) *bool { return &c.ThinkingGuard }),
	textField("SILLYTAVERN_API_KEYS", func(c *Config) *string { return &c.SillyTavernAPIKeys }, strings.TrimSpace),
}

var configFieldByKey = func() map[string]configField {
	byKey := make(map[string]configField, len(configFields))
	for _, field := range configFields {
		byKey[field.key] = field
	}
	return byKey
}()

// LogFileMB 是单个日志文件的轮转大小
const LogFileMB = 10

var upstreamChannels = []string{"playground", "build"}

// WAABackendCamoufox 表示由 Camoufox 页面承担 WAA 生命周期
const WAABackendCamoufox = "camoufox"

// WAABackendSpiderMonkey 表示由进程内的 SpiderMonkey 承担 WAA 生命周期
const WAABackendSpiderMonkey = "spidermonkey"

// CamoufoxBrowserModeIsolated 表示每个账户运行独立的 Camoufox 浏览器进程（默认）
const CamoufoxBrowserModeIsolated = "isolated"

// CamoufoxBrowserModeShared 表示多个账户共用同一个 Camoufox 浏览器进程
const CamoufoxBrowserModeShared = "shared"

// WAAInterpreterCacheName 是账户状态目录中 SpiderMonkey 后端缓存 WAA 解释器的子目录名
const WAAInterpreterCacheName = ".waa-interpreters"

// FirstEventHedgeOff 表示首事件超时不发起备用请求
const FirstEventHedgeOff = "off"

// FirstEventHedgeAuto 表示按模型与通道近期原请求首事件等待的 p95 发起备用请求
const FirstEventHedgeAuto = "auto"

// FirstEventTimeoutOff 表示不限制单次尝试等待首个事件的时间
const FirstEventTimeoutOff = "off"

const DefaultMaxAccountSwitches = 3

// AccountSwitchIntervalOff 表示换号前不等待最短间隔
const AccountSwitchIntervalOff = "off"

// MaxQuotaSwitchesOff 表示额度失败换号次数不限制
const MaxQuotaSwitchesOff = "off"

// MaxHighDemandSwitchesShared 表示上游 503 后的换号与其他失败共用 MAX_ACCOUNT_SWITCHES
const MaxHighDemandSwitchesShared = "shared"

// MediaOutputInline 表示 Chat 与 Messages 正文以 data URI 内联生成的媒体
const MediaOutputInline = "inline"

// MediaOutputURL 表示生成的媒体保存到本地，Chat 与 Messages 正文以 URL 引用
const MediaOutputURL = "url"

// YouTubeLinksProcessingDefault 表示 YouTube 链接转换出的视频按官网的默认方式处理
const YouTubeLinksProcessingDefault = "default"

// YouTubeLinksProcessingAgentic 表示 YouTube 链接转换出的视频在支持的模型上使用 AGENTIC 处理
const YouTubeLinksProcessingAgentic = "agentic"

// MaxOutputContinuationStep 是长输出每轮上限可设的最大值，等于自动续写模型的输出总上限
const MaxOutputContinuationStep = 1048576

// UserMessageRewriteOff 表示不改写用户消息文字
const UserMessageRewriteOff = "off"

// UserMessageRewriteTraditional 表示发送前将用户消息中的简体中文转为繁体
const UserMessageRewriteTraditional = "traditional"

// UserMessageRewriteMartian 表示发送前将用户消息中的中文转为火星文
const UserMessageRewriteMartian = "martian"

// BuildChatProtocolAuto 表示按账户页面启动数据标志 45831005 自适应选择 Build 对话协议
const BuildChatProtocolAuto = "auto"

// BuildChatProtocolAgency 表示固定使用新版 agency 协议（StreamRunAgentTask）
const BuildChatProtocolAgency = "agency"

// BuildChatProtocolLegacy 表示固定使用旧版接口（CodeAssistantOffline）
const BuildChatProtocolLegacy = "legacy"

// DefaultContinuationPrompt 是 CONTINUATION_PROMPT 未设置时改写末尾 assistant 轮所用的续写提示词
const DefaultContinuationPrompt = "Continue the assistant response after the following prefix. Return only the continuation, without repeating the prefix."

// Config 保存服务的全局配置
type Config struct {
	AutoStart              bool
	HideDockIcon           bool
	RequestBodyLog         bool
	LogFile                bool
	LogMaxTotalMB          int
	AdminAuthEnabled       bool
	AdminUsername          string
	AdminPassword          string
	BuildNativeNonstream   bool
	NonstreamKeepalive     bool
	FakeStream             bool
	YouTubeLinks           bool
	YouTubeLinksProcessing string
	StripThoughtSignatures bool
	SearchModelAliases     bool
	DiscoverHiddenModels   bool
	GoogleSearch           bool
	FirstEventHedge        string
	FirstEventHedgeModels  string
	FirstEventTimeout      string
	ContinuationRewrite    bool
	ContinuationPrompt     string
	OutputContinuationStep int
	ReplyTool              bool
	UserMessageRewrite     string
	ThinkingGuard          bool
	AuthStates             string
	ListenAddr             string
	PreviewListenAddr      string
	ProxyAPIKey            string
	APIKeyAccounts         string
	Proxy                  string
	InitTimeout            time.Duration
	RequestTimeout         time.Duration
	WarmWorkerLimit        int
	MaxActiveWorkers       int
	WarmStartupConcurrency int
	PerAccountConcurrency  int
	RoutingStrategy        string
	AccountOrder           string
	MaxAccountSwitches     int
	AccountSwitchInterval  string
	MaxQuotaSwitches       string
	// MaxHighDemandSwitches 是上游返回 503 后的换号次数上限，shared 时与其他失败共用 MAX_ACCOUNT_SWITCHES
	MaxHighDemandSwitches string
	// FileSharing 表示允许把上传的文件与生成的视频设为知道链接的任何人可查看
	FileSharing bool
	// FileSharingUploads 表示允许分享时，没有指定 share 的上传也分享
	FileSharingUploads bool
	// FileSharingVideos 表示允许分享时，没有指定 share 的视频任务也分享结果视频
	FileSharingVideos   bool
	UpstreamChannels    []string
	ModelMapping        string
	ModelGroups         string
	ModelChannels       string
	ModelAccounts       string
	WAABackend          string
	CamoufoxHeaded      bool
	CamoufoxBrowserMode string
	CamoufoxPath        string
	CamoufoxVersion     string
	MediaOutput         string
	MediaBaseURL        string
	// Invalid 是加载时取值无效、改用默认值的配置项
	Invalid []InvalidValue
	// Environment 是取自进程环境变量、覆盖 .env 的配置键
	Environment []string
	// BuildChatModels 让公开 API 提供并接受 Build 对话模型（-build）
	BuildChatModels bool
	// BuildChatProtocol 控制 -build 对话模型使用的上游协议：auto（默认，按账户页面标志 45831005 选择）、agency 或 legacy
	BuildChatProtocol string
	// HideModels 是不在公开 API 中提供的目录模型 ID，逗号分隔
	HideModels string
	// GenerateContentAccounts 是被迁移到任务接口的模型改走 GenerateContent 的账户 ID，逗号分隔
	GenerateContentAccounts string
	// BuildChatAccounts 是专用于 -build 对话模型的账户 ID，逗号分隔；为空时 -build 与其余模型共用全部账户
	BuildChatAccounts string
	// SillyTavernAPIKeys 是 For SillyTavern 各项生效的 API key，逗号分隔，其中没有一个在 PROXY_API_KEY 中时对全部 key 生效
	SillyTavernAPIKeys string
}

var workerDefaultKeys = []string{"WARM_WORKER_LIMIT", "MAX_ACTIVE_WORKERS"}

func defaultsFor(backend string) Config {
	cfg := Default()
	if backend == WAABackendCamoufox {
		cfg.WarmWorkerLimit, cfg.MaxActiveWorkers = camoufoxWarmWorkerLimit, camoufoxMaxActiveWorkers
	}
	return cfg
}

// Default 返回可直接启动的默认配置
func Default() Config {
	return Config{
		AdminUsername:          "admin",
		LogFile:                true,
		LogMaxTotalMB:          500,
		BuildNativeNonstream:   true,
		BuildChatModels:        true,
		BuildChatProtocol:      BuildChatProtocolAuto,
		NonstreamKeepalive:     true,
		SearchModelAliases:     true,
		FirstEventHedge:        FirstEventHedgeOff,
		FirstEventTimeout:      FirstEventTimeoutOff,
		ContinuationRewrite:    true,
		ContinuationPrompt:     DefaultContinuationPrompt,
		OutputContinuationStep: 32768,
		YouTubeLinksProcessing: YouTubeLinksProcessingDefault,
		UserMessageRewrite:     UserMessageRewriteOff,
		AuthStates:             defaultAuthStates,
		ListenAddr:             defaultListenAddr,
		PreviewListenAddr:      defaultPreviewListenAddr,
		InitTimeout:            defaultInitTimeout,
		RequestTimeout:         defaultRequestTimeout,
		WarmWorkerLimit:        defaultWarmWorkerLimit,
		MaxActiveWorkers:       defaultMaxActiveWorkers,
		WarmStartupConcurrency: defaultWarmConcurrency,
		PerAccountConcurrency:  defaultAccountConcurrency,
		RoutingStrategy:        "round-robin",
		MaxAccountSwitches:     DefaultMaxAccountSwitches,
		AccountSwitchInterval:  AccountSwitchIntervalOff,
		MaxQuotaSwitches:       MaxQuotaSwitchesOff,
		MaxHighDemandSwitches:  MaxHighDemandSwitchesShared,
		FileSharingUploads:     true,
		FileSharingVideos:      true,
		UpstreamChannels:       []string{"playground"},
		WAABackend:             WAABackendSpiderMonkey,
		CamoufoxBrowserMode:    CamoufoxBrowserModeIsolated,
		MediaOutput:            MediaOutputInline,
	}
}

// InvalidValue 是加载时取值无效、改用默认值的配置项
type InvalidValue struct {
	Key    string
	Value  string
	Reason string
}

// secretKeys 是取值可能含凭据的配置键，无效时不记录原值
var secretKeys = []string{"PROXY", "PROXY_API_KEY", "API_KEY_ACCOUNTS", "ADMIN_PASSWORD"}

func invalidValue(key, value string, err error) InvalidValue {
	if slices.Contains(secretKeys, key) {
		value = ""
	}
	return InvalidValue{Key: key, Value: value, Reason: err.Error()}
}

func boolField(key string, field func(*Config) *bool) configField {
	return configField{
		key: key,
		set: func(c *Config, value string) error {
			parsed, err := strconv.ParseBool(strings.TrimSpace(value))
			if err != nil {
				return fmt.Errorf("%s 必须是 true 或 false", key)
			}
			*field(c) = parsed
			return nil
		},
		get: func(c Config) string { return strconv.FormatBool(*field(&c)) },
	}
}

func intField(key string, field func(*Config) *int) configField {
	return configField{
		key: key,
		set: func(c *Config, value string) error {
			parsed, err := parsePositiveInt(key, value)
			if err != nil {
				return err
			}
			*field(c) = parsed
			return nil
		},
		get: func(c Config) string { return strconv.Itoa(*field(&c)) },
	}
}

func nonNegativeIntField(key string, field func(*Config) *int) configField {
	return configField{
		key: key,
		set: func(c *Config, value string) error {
			parsed, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil || parsed < 0 {
				return fmt.Errorf("%s 必须是非负整数", key)
			}
			*field(c) = parsed
			return nil
		},
		get: func(c Config) string { return strconv.Itoa(*field(&c)) },
	}
}

func durationField(key string, field func(*Config) *time.Duration) configField {
	return configField{
		key: key,
		set: func(c *Config, value string) error {
			parsed, err := parsePositiveDuration(key, value)
			if err != nil {
				return err
			}
			*field(c) = parsed
			return nil
		},
		get: func(c Config) string { return (*field(&c)).String() },
	}
}

func textField(key string, field func(*Config) *string, normalize func(string) string) configField {
	return configField{
		key: key,
		set: func(c *Config, value string) error {
			if normalize != nil {
				value = normalize(value)
			}
			*field(c) = value
			return nil
		},
		get: func(c Config) string { return *field(&c) },
	}
}

func lowerTrim(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

var errMaxAccountSwitches = fmt.Errorf("MAX_ACCOUNT_SWITCHES 必须是 0 或正整数")

// setMaxAccountSwitches 设置非额度失败的换号次数，0 表示不换号
func setMaxAccountSwitches(c *Config, value string) error {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return errMaxAccountSwitches
	}
	c.MaxAccountSwitches = parsed
	return nil
}

type configCheck struct {
	keys  []string
	check func(Config) error
}

var configChecks = []configCheck{
	{[]string{"AISTUDIO_AUTH_STATES"}, func(c Config) error {
		if strings.TrimSpace(c.AuthStates) == "" {
			return fmt.Errorf("AISTUDIO_AUTH_STATES 不能为空")
		}
		return nil
	}},
	{[]string{"LISTEN_ADDR"}, func(c Config) error { return validateListenAddr("LISTEN_ADDR", c.ListenAddr) }},
	{[]string{"PREVIEW_LISTEN_ADDR"}, func(c Config) error { return validateListenAddr("PREVIEW_LISTEN_ADDR", c.PreviewListenAddr) }},
	{[]string{"LISTEN_ADDR", "PREVIEW_LISTEN_ADDR"}, func(c Config) error {
		if listenPort(c.ListenAddr) == listenPort(c.PreviewListenAddr) {
			return fmt.Errorf("PREVIEW_LISTEN_ADDR 的端口不能与 LISTEN_ADDR 相同")
		}
		return nil
	}},
	{[]string{"PROXY"}, func(c Config) error {
		for _, proxy := range ProxyList(c.Proxy) {
			if err := ValidateProxy(proxy); err != nil {
				return err
			}
		}
		return nil
	}},
	{[]string{"INIT_TIMEOUT"}, func(c Config) error {
		if c.InitTimeout <= 0 {
			return fmt.Errorf("INIT_TIMEOUT 必须是正数时长")
		}
		return nil
	}},
	{[]string{"REQUEST_TIMEOUT"}, func(c Config) error {
		if c.RequestTimeout <= 0 {
			return fmt.Errorf("REQUEST_TIMEOUT 必须是正数时长")
		}
		return nil
	}},
	{[]string{"WARM_WORKER_LIMIT", "MAX_ACTIVE_WORKERS"}, func(c Config) error {
		if c.MaxActiveWorkers < c.WarmWorkerLimit {
			return fmt.Errorf("MAX_ACTIVE_WORKERS 必须大于或等于 WARM_WORKER_LIMIT")
		}
		return nil
	}},
	{[]string{"WARM_STARTUP_CONCURRENCY", "MAX_ACTIVE_WORKERS"}, func(c Config) error {
		if c.WarmStartupConcurrency <= 0 || c.WarmStartupConcurrency > c.MaxActiveWorkers {
			return fmt.Errorf("WARM_STARTUP_CONCURRENCY 必须是 1 到 MAX_ACTIVE_WORKERS")
		}
		return nil
	}},
	{[]string{"PER_ACCOUNT_CONCURRENCY"}, func(c Config) error {
		if c.PerAccountConcurrency <= 0 {
			return fmt.Errorf("PER_ACCOUNT_CONCURRENCY 必须是正整数")
		}
		return nil
	}},
	{[]string{"ROUTING_STRATEGY"}, func(c Config) error {
		if c.RoutingStrategy != "round-robin" && c.RoutingStrategy != "fill-first" {
			return fmt.Errorf("ROUTING_STRATEGY 必须是 round-robin 或 fill-first")
		}
		return nil
	}},
	{[]string{"MAX_ACCOUNT_SWITCHES"}, func(c Config) error {
		if c.MaxAccountSwitches < 0 {
			return errMaxAccountSwitches
		}
		return nil
	}},
	{[]string{"ACCOUNT_SWITCH_INTERVAL"}, func(c Config) error {
		_, err := ParseAccountSwitchInterval(c.AccountSwitchInterval)
		return err
	}},
	{[]string{"MAX_QUOTA_SWITCHES"}, func(c Config) error {
		_, _, err := ParseMaxQuotaSwitches(c.MaxQuotaSwitches)
		return err
	}},
	{[]string{"MAX_HIGH_DEMAND_SWITCHES"}, func(c Config) error {
		_, _, err := ParseMaxHighDemandSwitches(c.MaxHighDemandSwitches)
		return err
	}},
	{[]string{"UPSTREAM_CHANNELS"}, func(c Config) error { return validateUpstreamChannels(c.UpstreamChannels) }},
	{[]string{"MODEL_MAPPING"}, func(c Config) error {
		_, err := ParseModelMapping(c.ModelMapping)
		return err
	}},
	{[]string{"MODEL_GROUPS"}, func(c Config) error {
		_, err := ParseModelGroups(c.ModelGroups)
		return err
	}},
	{[]string{"MODEL_CHANNELS"}, func(c Config) error {
		_, err := ParseModelChannels(c.ModelChannels)
		return err
	}},
	{[]string{"MODEL_ACCOUNTS"}, func(c Config) error {
		_, err := ParseModelAccounts(c.ModelAccounts)
		return err
	}},
	{[]string{"API_KEY_ACCOUNTS"}, func(c Config) error {
		_, err := ParseAPIKeyAccounts(c.APIKeyAccounts, c.ProxyAPIKey)
		return err
	}},
	{[]string{"WAA_BACKEND"}, func(c Config) error {
		if c.WAABackend != WAABackendCamoufox && c.WAABackend != WAABackendSpiderMonkey {
			return fmt.Errorf("WAA_BACKEND 必须是 camoufox 或 spidermonkey")
		}
		return nil
	}},
	{[]string{"CAMOUFOX_BROWSER_MODE"}, func(c Config) error {
		if c.CamoufoxBrowserMode != CamoufoxBrowserModeIsolated && c.CamoufoxBrowserMode != CamoufoxBrowserModeShared {
			return fmt.Errorf("CAMOUFOX_BROWSER_MODE 必须是 isolated 或 shared")
		}
		return nil
	}},
	{[]string{"FIRST_EVENT_HEDGE"}, func(c Config) error {
		_, _, err := ParseFirstEventHedge(c.FirstEventHedge)
		return err
	}},
	{[]string{"FIRST_EVENT_TIMEOUT"}, func(c Config) error {
		_, err := ParseFirstEventTimeout(c.FirstEventTimeout)
		return err
	}},
	{[]string{"MEDIA_OUTPUT"}, func(c Config) error {
		if c.MediaOutput != MediaOutputInline && c.MediaOutput != MediaOutputURL {
			return fmt.Errorf("MEDIA_OUTPUT 必须是 inline 或 url")
		}
		return nil
	}},
	{[]string{"YOUTUBE_LINKS_PROCESSING"}, func(c Config) error {
		if c.YouTubeLinksProcessing != YouTubeLinksProcessingDefault && c.YouTubeLinksProcessing != YouTubeLinksProcessingAgentic {
			return fmt.Errorf("YOUTUBE_LINKS_PROCESSING 必须是 default 或 agentic")
		}
		return nil
	}},
	{[]string{"OUTPUT_CONTINUATION_STEP"}, func(c Config) error {
		if c.OutputContinuationStep < 1 || c.OutputContinuationStep > MaxOutputContinuationStep {
			return fmt.Errorf("OUTPUT_CONTINUATION_STEP 必须是 1 到 %d 的整数", MaxOutputContinuationStep)
		}
		return nil
	}},
	{[]string{"USER_MESSAGE_REWRITE"}, func(c Config) error {
		switch c.UserMessageRewrite {
		case UserMessageRewriteOff, UserMessageRewriteTraditional, UserMessageRewriteMartian:
			return nil
		default:
			return fmt.Errorf("USER_MESSAGE_REWRITE 必须是 off、traditional 或 martian")
		}
	}},
	{[]string{"BUILD_CHAT_PROTOCOL"}, func(c Config) error {
		switch c.BuildChatProtocol {
		case BuildChatProtocolAuto, BuildChatProtocolAgency, BuildChatProtocolLegacy:
			return nil
		default:
			return fmt.Errorf("BUILD_CHAT_PROTOCOL 必须是 auto、agency 或 legacy")
		}
	}},
	{[]string{"MEDIA_BASE_URL"}, func(c Config) error {
		if c.MediaBaseURL == "" {
			return nil
		}
		base, err := url.Parse(c.MediaBaseURL)
		if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
			return fmt.Errorf("MEDIA_BASE_URL 必须是 http 或 https 地址")
		}
		return nil
	}},
	{[]string{"LOG_MAX_TOTAL_MB"}, func(c Config) error {
		if c.LogMaxTotalMB < 2*LogFileMB {
			return fmt.Errorf("LOG_MAX_TOTAL_MB 不能小于 %d", 2*LogFileMB)
		}
		return nil
	}},
}

// Load 从指定 env 文件和进程环境加载配置，取值无效的项改用默认值并记入 Invalid
// 未显式设置的常驻预热账户数与启动并发取所选后端默认值，并截断到不超过活动 Worker 上限
func Load(path string) (Config, error) {
	values, err := readEnvFile(path)
	if err != nil {
		return Config{}, err
	}
	cfg := Default()
	for _, field := range configFields {
		if value, ok := os.LookupEnv(field.key); ok {
			values[field.key] = value
			cfg.Environment = append(cfg.Environment, field.key)
		}
	}
	for _, field := range configFields {
		if value, ok := values[field.key]; ok {
			if err := field.set(&cfg, value); err != nil {
				cfg.Invalid = append(cfg.Invalid, invalidValue(field.key, value, err))
			}
		}
	}
	defaults := defaultsFor(cfg.WAABackend).envValues()
	for _, key := range workerDefaultKeys {
		if _, ok := values[key]; !ok {
			configFieldByKey[key].set(&cfg, defaults[key])
		}
	}
	if _, ok := values["WARM_WORKER_LIMIT"]; !ok {
		cfg.WarmWorkerLimit = min(cfg.WarmWorkerLimit, cfg.MaxActiveWorkers)
	}
	if _, ok := values["WARM_STARTUP_CONCURRENCY"]; !ok {
		cfg.WarmStartupConcurrency = min(cfg.WarmStartupConcurrency, cfg.MaxActiveWorkers)
	}
	for failed := true; failed; {
		failed = false
		for _, check := range configChecks {
			err := check.check(cfg)
			if err == nil {
				continue
			}
			failed = true
			for _, key := range check.keys {
				configFieldByKey[key].set(&cfg, defaults[key])
				value, ok := values[key]
				if ok && !slices.ContainsFunc(cfg.Invalid, func(item InvalidValue) bool { return item.Key == key }) {
					cfg.Invalid = append(cfg.Invalid, invalidValue(key, value, err))
				}
			}
		}
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// KeepEnvironment 返回把进程环境变量决定的项及其无效记录取 saved 中的值后的配置
func (c Config) KeepEnvironment(saved Config) Config {
	values := saved.envValues()
	for _, key := range saved.Environment {
		configFieldByKey[key].set(&c, values[key])
	}
	c.Environment = saved.Environment
	c.Invalid = slices.DeleteFunc(slices.Clone(saved.Invalid), func(item InvalidValue) bool { return !slices.Contains(saved.Environment, item.Key) })
	return c
}

func (c Config) envValues() map[string]string {
	values := make(map[string]string, len(configFields))
	for _, field := range configFields {
		values[field.key] = field.get(c)
	}
	return values
}

// Save 将与默认值不同的配置原子写入指定 env 文件，进程环境变量覆盖的项保留文件中原值
// 原文件未设置的常驻预热账户数与活动 Worker 上限若仍等于原后端默认值，同样不写入以继续跟随所选后端默认值
func (c Config) Save(path string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	saved, err := readEnvFile(path)
	if err != nil {
		return err
	}
	values, defaults := c.envValues(), defaultsFor(c.WAABackend).envValues()
	previous := Default()
	if value, ok := saved["WAA_BACKEND"]; ok {
		_ = configFieldByKey["WAA_BACKEND"].set(&previous, value)
	}
	previousDefaults := defaultsFor(previous.WAABackend).envValues()
	file := make(map[string]string)
	for _, field := range configFields {
		key := field.key
		_, inFile := saved[key]
		switch {
		case slices.Contains(c.Environment, key):
			if inFile {
				file[key] = saved[key]
			}
		case slices.Contains(workerDefaultKeys, key) && !inFile && values[key] == previousDefaults[key]:
		case values[key] != defaults[key]:
			file[key] = values[key]
		}
	}
	return writeEnv(path, file)
}

func writeEnv(path string, values map[string]string) error {
	var output strings.Builder
	for _, field := range configFields {
		if value, ok := values[field.key]; ok {
			output.WriteString(field.key)
			output.WriteByte('=')
			output.WriteString(formatEnvValue(value))
			output.WriteByte('\n')
		}
	}
	return atomicWrite(path, []byte(output.String()), 0o600)
}

// Validate 校验配置值是否能用于服务启动
func (c Config) Validate() error {
	if c.AdminAuthEnabled && (strings.TrimSpace(c.AdminUsername) == "" || strings.TrimSpace(c.AdminPassword) == "") {
		return fmt.Errorf("开启管理登录需要 ADMIN_USERNAME 与 ADMIN_PASSWORD")
	}
	for _, check := range configChecks {
		if err := check.check(c); err != nil {
			return err
		}
	}
	return nil
}

// ParseFirstEventHedge 解析 FIRST_EVENT_HEDGE，返回是否按近期 p95 自适应与自定义的等待时长，off 时都为零值
func ParseFirstEventHedge(value string) (bool, time.Duration, error) {
	switch value {
	case FirstEventHedgeOff:
		return false, 0, nil
	case FirstEventHedgeAuto:
		return true, 0, nil
	}
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds <= 0 {
		return false, 0, fmt.Errorf("FIRST_EVENT_HEDGE 必须是 off、auto 或正整数秒")
	}
	return false, time.Duration(seconds) * time.Second, nil
}

// ParseFirstEventTimeout 解析 FIRST_EVENT_TIMEOUT，返回单次尝试等待首个事件的最长时间，off 时为零值
func ParseFirstEventTimeout(value string) (time.Duration, error) {
	if value == FirstEventTimeoutOff {
		return 0, nil
	}
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds <= 0 {
		return 0, fmt.Errorf("FIRST_EVENT_TIMEOUT 必须是 off 或正整数秒")
	}
	return time.Duration(seconds) * time.Second, nil
}

// ParseAccountSwitchInterval 解析 ACCOUNT_SWITCH_INTERVAL，返回同一请求内换号前的最短等待间隔，off 时为零值
func ParseAccountSwitchInterval(value string) (time.Duration, error) {
	if value == AccountSwitchIntervalOff {
		return 0, nil
	}
	seconds, err := strconv.Atoi(value)
	if err != nil || seconds <= 0 {
		return 0, fmt.Errorf("ACCOUNT_SWITCH_INTERVAL 必须是 off 或正整数秒")
	}
	return time.Duration(seconds) * time.Second, nil
}

// ParseMaxQuotaSwitches 解析 MAX_QUOTA_SWITCHES，返回额度失败时的换号次数上限与是否启用上限，off 时不限制
func ParseMaxQuotaSwitches(value string) (int, bool, error) {
	if value == MaxQuotaSwitchesOff {
		return 0, false, nil
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 0 {
		return 0, false, fmt.Errorf("MAX_QUOTA_SWITCHES 必须是 off、0 或正整数")
	}
	return limit, true, nil
}

// ParseMaxHighDemandSwitches 解析 MAX_HIGH_DEMAND_SWITCHES，返回上游 503 后的换号次数上限与是否单独计数，shared 时与其他失败共用
func ParseMaxHighDemandSwitches(value string) (int, bool, error) {
	if value == MaxHighDemandSwitchesShared {
		return 0, false, nil
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 0 {
		return 0, false, fmt.Errorf("MAX_HIGH_DEMAND_SWITCHES 必须是 shared、0 或正整数")
	}
	return limit, true, nil
}

// ModelList 解析逗号分隔的模型 ID 列表
func ModelList(value string) []string {
	var models []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimPrefix(strings.TrimSpace(item), "models/"); item != "" && !slices.Contains(models, item) {
			models = append(models, item)
		}
	}
	return models
}

// ModelAlias 表示客户端模型名到目录模型 ID 的一项映射
type ModelAlias struct {
	Alias string
	Model string
}

// ParseAPIKeyAccounts 解析逗号分隔的 API key:账户|账户，以最后一个冒号分隔，跳过不在 apiKeys 中的 key
func ParseAPIKeyAccounts(value string, apiKeys string) (map[string][]string, error) {
	keys := APIKeys(apiKeys)
	accounts := make(map[string][]string)
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		index := strings.LastIndexByte(item, ':')
		key := strings.TrimSpace(item[:max(index, 0)])
		ids := accountIDs(item[index+1:])
		if index < 0 || key == "" || len(ids) == 0 {
			return nil, fmt.Errorf("API_KEY_ACCOUNTS 的每一项写成 API key:账户|账户")
		}
		if !slices.Contains(keys, key) {
			continue
		}
		if _, exists := accounts[key]; exists {
			return nil, fmt.Errorf("API_KEY_ACCOUNTS 中同一 key 重复")
		}
		accounts[key] = ids
	}
	return accounts, nil
}

// ParseModelAccounts 解析逗号分隔的 模型 ID:账户|账户，以最后一个冒号分隔，返回每个模型可用的账户 ID
func ParseModelAccounts(value string) (map[string][]string, error) {
	accounts := make(map[string][]string)
	for item := range strings.SplitSeq(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		index := strings.LastIndexByte(item, ':')
		model := strings.TrimPrefix(strings.TrimSpace(item[:max(index, 0)]), "models/")
		ids := accountIDs(item[index+1:])
		if index < 0 || model == "" || len(ids) == 0 {
			return nil, fmt.Errorf("MODEL_ACCOUNTS 的每一项写成 模型 ID:账户|账户，%q 不符合", item)
		}
		if _, exists := accounts[model]; exists {
			return nil, fmt.Errorf("MODEL_ACCOUNTS 中模型 %s 重复", model)
		}
		accounts[model] = ids
	}
	return accounts, nil
}

func accountIDs(value string) []string {
	var ids []string
	for id := range strings.SplitSeq(value, "|") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// APIKeys 返回 PROXY_API_KEY 中逗号分隔、去掉空白的各个 key
func APIKeys(value string) []string {
	var keys []string
	for key := range strings.SplitSeq(value, ",") {
		if key = strings.TrimSpace(key); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

// ScopedAPIKeys 返回 value 中逗号分隔、出现在 apiKeys 里的 key
func ScopedAPIKeys(value string, apiKeys string) []string {
	keys := APIKeys(apiKeys)
	return slices.DeleteFunc(APIKeys(value), func(key string) bool { return !slices.Contains(keys, key) })
}

func commaUniqueList(value string) []string {
	var items []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" && !slices.Contains(items, item) {
			items = append(items, item)
		}
	}
	return items
}

// AccountList 返回逗号分隔、去掉空白与重复的账户 ID
func AccountList(value string) []string {
	return commaUniqueList(value)
}

// ParseModelMapping 解析逗号分隔的 别名:模型 ID，别名可含冒号，以最后一个冒号分隔
func ParseModelMapping(value string) ([]ModelAlias, error) {
	var mapping []ModelAlias
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		index := strings.LastIndexByte(item, ':')
		alias, model := strings.TrimSpace(item[:max(index, 0)]), strings.TrimSpace(item[index+1:])
		if index < 0 || alias == "" || model == "" {
			return nil, fmt.Errorf("MODEL_MAPPING 的每一项写成 别名:模型 ID，%q 不符合", item)
		}
		mapping = append(mapping, ModelAlias{Alias: alias, Model: strings.TrimPrefix(model, "models/")})
	}
	return mapping, nil
}

// ModelGroup 表示按顺序回退的一组模型
type ModelGroup struct {
	Name   string
	Models []string
}

// ParseModelGroups 解析逗号分隔的 组名:模型1|模型2，以最后一个冒号分隔，组内模型去掉 models/ 前缀并按首次出现顺序去重
func ParseModelGroups(value string) ([]ModelGroup, error) {
	var groups []ModelGroup
	seen := make(map[string]struct{})
	for item := range strings.SplitSeq(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		index := strings.LastIndexByte(item, ':')
		name := strings.TrimSpace(item[:max(index, 0)])
		rawModels := item[index+1:]
		var models []string
		for model := range strings.SplitSeq(rawModels, "|") {
			model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
			if model != "" && !slices.Contains(models, model) {
				models = append(models, model)
			}
		}
		if index < 0 || name == "" || len(models) == 0 {
			return nil, fmt.Errorf("MODEL_GROUPS 的每一项写成 组名:模型1|模型2，%q 不符合", item)
		}
		if _, exists := seen[name]; exists {
			return nil, fmt.Errorf("MODEL_GROUPS 中组名 %s 重复", name)
		}
		seen[name] = struct{}{}
		groups = append(groups, ModelGroup{Name: name, Models: models})
	}
	return groups, nil
}

// ParseModelChannels 解析逗号分隔的 模型 ID:通道，返回每个模型限定使用的通道
func ParseModelChannels(value string) (map[string]string, error) {
	channels := make(map[string]string)
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		index := strings.LastIndexByte(item, ':')
		model := strings.TrimPrefix(strings.TrimSpace(item[:max(index, 0)]), "models/")
		channel := strings.ToLower(strings.TrimSpace(item[index+1:]))
		if index < 0 || model == "" || !slices.Contains(upstreamChannels, channel) {
			return nil, fmt.Errorf("MODEL_CHANNELS 的每一项写成 模型 ID:playground 或 模型 ID:build，%q 不符合", item)
		}
		if _, exists := channels[model]; exists {
			return nil, fmt.Errorf("MODEL_CHANNELS 中模型 %s 重复", model)
		}
		channels[model] = channel
	}
	return channels, nil
}

func parseUpstreamChannels(value string) []string {
	var channels []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.ToLower(strings.TrimSpace(item)); item != "" {
			channels = append(channels, item)
		}
	}
	return channels
}

func validateUpstreamChannels(channels []string) error {
	if len(channels) == 0 {
		return fmt.Errorf("UPSTREAM_CHANNELS 至少包含 playground 或 build")
	}
	for index, channel := range channels {
		if !slices.Contains(upstreamChannels, channel) {
			return fmt.Errorf("UPSTREAM_CHANNELS 只能包含 playground 与 build")
		}
		if slices.Contains(channels[:index], channel) {
			return fmt.Errorf("UPSTREAM_CHANNELS 通道 %s 重复", channel)
		}
	}
	return nil
}

// ProxyList 返回 PROXY 中以逗号分隔的代理 URL
func ProxyList(value string) []string {
	return commaUniqueList(value)
}

// ValidateProxy 校验账户或全局代理 URL
func ValidateProxy(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" {
		return fmt.Errorf("PROXY 必须是 http、https 或 socks5 URL")
	}
	switch parsed.Scheme {
	case "http", "https", "socks5":
	default:
		return fmt.Errorf("PROXY 必须是 http、https 或 socks5 URL")
	}
	if parsed.User != nil && parsed.User.Username() == "" {
		return fmt.Errorf("PROXY 认证信息缺少用户名")
	}
	if parsed.Path != "" && parsed.Path != "/" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("PROXY 不能包含路径、查询参数或片段")
	}
	return nil
}

func readEnvFile(path string) (map[string]string, error) {
	values := make(map[string]string)
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return values, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取配置文件: %w", err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for lineNumber := 1; scanner.Scan(); lineNumber++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, raw, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d 缺少等号", path, lineNumber)
		}
		key = strings.TrimSpace(key)
		if _, ok := configFieldByKey[key]; !ok {
			continue
		}
		value, err := parseEnvValue(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, lineNumber, err)
		}
		values[key] = value
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("读取配置文件: %w", err)
	}
	return values, nil
}

func parseEnvValue(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	if value[0] == '\'' {
		if len(value) < 2 || value[len(value)-1] != '\'' {
			return "", fmt.Errorf("单引号未闭合")
		}
		return value[1 : len(value)-1], nil
	}
	if value[0] == '"' {
		parsed, err := strconv.Unquote(value)
		if err != nil {
			return "", fmt.Errorf("双引号值无效")
		}
		return parsed, nil
	}
	if index := strings.Index(value, " #"); index >= 0 {
		value = strings.TrimSpace(value[:index])
	}
	return value, nil
}

func formatEnvValue(value string) string {
	if strings.ContainsAny(value, " \t\r\n#\"'") {
		return strconv.Quote(value)
	}
	return value
}

func parsePositiveDuration(key string, value string) (time.Duration, error) {
	duration, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("%s 必须是正数时长，例如 30s 或 5m", key)
	}
	return duration, nil
}

func parsePositiveInt(key string, value string) (int, error) {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s 必须是正整数", key)
	}
	return parsed, nil
}

func validateListenAddr(key, value string) error {
	_, port, err := net.SplitHostPort(strings.TrimSpace(value))
	if err != nil || port == "" {
		return fmt.Errorf("%s 必须是 host:port", key)
	}
	if parsed, err := strconv.ParseUint(port, 10, 16); err != nil || parsed == 0 {
		return fmt.Errorf("%s 端口必须是 1 到 65535", key)
	}
	return nil
}

func listenPort(value string) string {
	_, port, _ := net.SplitHostPort(strings.TrimSpace(value))
	return port
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".env-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时配置: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)

	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return fmt.Errorf("设置配置权限: %w", err)
	}
	if _, err := bytes.NewReader(data).WriteTo(temporary); err != nil {
		temporary.Close()
		return fmt.Errorf("写入配置: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("同步配置: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("关闭配置: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("替换配置: %w", err)
	}
	return nil
}
