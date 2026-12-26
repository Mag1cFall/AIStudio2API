package camoufoxnative

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrAuthenticationRequired 表示隔离账户需要恢复登录
var ErrAuthenticationRequired = errors.New("隔离登录态失效")

var ErrRegionNotSupported = errors.New("AI Studio 不支持当前出口地区，为该账户或全局代理换用支持地区的出口")

var ErrAgeRequirement = errors.New("账户未满足 AI Studio 的年龄要求（年满 18 岁），在 Google 账户中核对生日或完成年龄验证")

var ErrWorkspaceDisabled = errors.New("账户所属的 Google Workspace 没有开放 AI Studio，联系组织管理员开启")

var ErrServiceRestricted = errors.New("Google 已限制该账户使用 AI Studio")

var ErrAccountVerification = errors.New("Google 要求先验证该账户才能继续使用 Gemini API，在官网完成账户验证")

const (
	AvailableRegionsURL    = "https://aistudio.google.com/docs/available-regions"
	AgeRequirementsURL     = "https://aistudio.google.com/docs/troubleshoot-ai-studio#age-requirements"
	WorkspaceURL           = "https://aistudio.google.com/docs/workspace"
	AccountVerificationURL = "https://aistudio.google.com/verify-account"
)

// AccessDenial 是官网拒绝出口或账户使用 AI Studio 的原因与跳转页
type AccessDenial struct {
	Err error
	URL string
}

func (denial *AccessDenial) Error() string {
	return fmt.Sprintf("%v，官网跳转 %s", denial.Err, denial.URL)
}

func (denial *AccessDenial) Unwrap() error {
	return denial.Err
}

// DenialForMessage 返回官网对 GetLoggingContext 403 消息跳转的原因与页面，以及生成请求 403 消息要求验证账户时的验证页面，其他消息返回 nil
func DenialForMessage(message string) *AccessDenial {
	if strings.HasPrefix(message, "Your account must be verified before it can continue using the Gemini API.") {
		return &AccessDenial{Err: ErrAccountVerification, URL: AccountVerificationURL}
	}
	switch message {
	case "Early Access Apps disabled.", "Core data access for Early Access Apps disabled.", "AI Studio app is disabled.":
		return &AccessDenial{Err: ErrWorkspaceDisabled, URL: WorkspaceURL}
	case "Region not supported.":
		return &AccessDenial{Err: ErrRegionNotSupported, URL: AvailableRegionsURL}
	case "Account not supported.":
		return &AccessDenial{Err: ErrAgeRequirement, URL: AgeRequirementsURL}
	}
	return nil
}

// PageDenial 返回 AI Studio 页面载入跳转到的地址对应的拒绝原因，其他地址返回 nil
func PageDenial(location *url.URL) *AccessDenial {
	var reason error
	switch {
	case location.Hostname() == "accounts.google.com" && location.Path == "/info/servicerestricted":
		reason = ErrServiceRestricted
	case location.Hostname() != "aistudio.google.com":
		return nil
	case strings.HasSuffix(location.Path, "/available-regions"):
		reason = ErrRegionNotSupported
	case strings.HasSuffix(location.Path, "/troubleshoot-ai-studio"):
		reason = ErrAgeRequirement
	case strings.HasSuffix(location.Path, "/docs/workspace"):
		reason = ErrWorkspaceDisabled
	default:
		return nil
	}
	return &AccessDenial{Err: reason, URL: location.String()}
}

// StartupStage 表示 Camoufox runtime 的启动阶段
type StartupStage string

const (
	StartupPreparingBrowser StartupStage = "preparing_browser"
	StartupLaunchingBrowser StartupStage = "launching_browser"
	StartupConnectingBiDi   StartupStage = "connecting_bidi"
	StartupLoadingAIStudio  StartupStage = "loading_ai_studio"
	StartupLocatingWAA      StartupStage = "locating_waa"
	StartupBootstrappingWAA StartupStage = "bootstrapping_waa"
)

// Options 配置单个 AI Studio 账户的原生 Camoufox runtime
type Options struct {
	ExecutablePath   string
	StorageStatePath string
	Model            string
	Locale           string
	Timezone         string
	Proxy            string
	ProxyBypass      string
	Headless         bool
	// SharedBrowser 为 true 时多账户共用一个浏览器进程，每个账户各用一个窗口；默认 false，每个账户独立进程
	SharedBrowser    bool
	AuthUser         int
	CacheDirectory   string
	ReadyTimeout     time.Duration
	Log              io.Writer
	StartupProgress  func(StartupStage)
	// PageReady 在 SpiderMonkey 后端页面就绪（公共协议头与目录可用、WAA 尚未就绪）时调用一次，调用前账户页面已登记到页面注册表
	PageReady func()
	// RefreshCookies 在重建 WAA VM 前刷新即将到期的 DBSC 绑定 Cookie
	RefreshCookies func(context.Context) error
	// CookiesChanged 在浏览器中的登录 Cookie 变化后调用，参数与 StorageCookies 的返回值相同；同一 Worker 的调用依次进行
	CookiesChanged func([]byte)
	// liveView 表示无头画面实时显示在管理页登录窗口，页面保持 Firefox 默认刷新帧率
	liveView bool
}

type prewarmNavigateGateKey struct{}

// WithPrewarmNavigateGate 在 ctx 中附带预热阶段同出口页面导航的串行闸门，只作用于预热载入，不进入请求路径
func WithPrewarmNavigateGate(ctx context.Context, acquire func(context.Context) (func(), error)) context.Context {
	if acquire == nil {
		return ctx
	}
	return context.WithValue(ctx, prewarmNavigateGateKey{}, acquire)
}

// AcquirePrewarmNavigate 若 ctx 附带预热导航闸门则取得名额并返回释放函数，否则返回 nil
func AcquirePrewarmNavigate(ctx context.Context) (func(), error) {
	acquire, _ := ctx.Value(prewarmNavigateGateKey{}).(func(context.Context) (func(), error))
	if acquire == nil {
		return nil, nil
	}
	return acquire(ctx)
}

func (options Options) reportStartup(stage StartupStage) {
	if options.StartupProgress != nil {
		options.StartupProgress(stage)
	}
}

// State 记录原生 runtime 的当前页面与 bootstrap 结果
type State struct {
	PID         int
	PageURL     string
	// PageModel 是页面载入后实际选中的对话模型 ID（不含 models/ 前缀）
	PageModel   string
	UserAgent   string
	SnapshotKey string
	Headers     http.Header
}

type storageState struct {
	Cookies []storageCookie `json:"cookies"`
	Origins []storageOrigin `json:"origins"`
}

type storageCookie struct {
	Name         string  `json:"name"`
	Value        string  `json:"value"`
	Domain       string  `json:"domain"`
	Path         string  `json:"path"`
	Expires      float64 `json:"expires"`
	HTTPOnly     bool    `json:"httpOnly"`
	Secure       bool    `json:"secure"`
	SameSite     string  `json:"sameSite"`
	PartitionKey string  `json:"partitionKey,omitempty"`
}

type cookieKey struct {
	name, domain, path, partition string
}

func (cookie storageCookie) key() cookieKey {
	return cookieKey{cookie.Name, cookie.Domain, cookie.Path, cookie.PartitionKey}
}

type storageOrigin struct {
	Origin       string             `json:"origin"`
	LocalStorage []localStorageItem `json:"localStorage"`
}

type localStorageItem struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// FrontendBundle 表示地址是官网前端主程序，即页面以 base-js 载入的 boq-makersuite 脚本 m=_b 模块
func FrontendBundle(address *url.URL) bool {
	return strings.EqualFold(address.Hostname(), "www.gstatic.com") && strings.Contains(address.Path, "/boq-makersuite/_/js/") && strings.HasSuffix(address.Path, "/m=_b")
}

// PageCatalog 是会话页面载入时 GetLoggingContext、GetAiStudioBenefitTier 与 ListModels 的响应正文与页面启动元数据
type PageCatalog struct {
	Logging []byte
	Tier    []byte
	Models  []byte
	// Bundle 是页面载入的官网前端主程序地址
	Bundle string
	// BuildAgency 是页面启动数据 TSDtV 中标志 45831005 的取值，未出现或非布尔时为 nil
	BuildAgency *bool
	// InteractionModels 是页面启动数据 TSDtV 中标志 45898955 列出的模型名（models/<ID>）
	// InteractionBackground 是标志 45898956 的取值
	InteractionModels     []string
	InteractionBackground bool
	// DefaultModel 是页面启动数据 TSDtV 中标志 45863024 的默认对话模型名（models/<ID>），缺失时为空
	DefaultModel string
}
