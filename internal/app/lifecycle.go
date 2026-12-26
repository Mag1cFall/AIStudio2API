package app

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/promptdb"
	"github.com/Mag1cFall/AIStudio2API/internal/requestdb"
)

// managedService 表示可整体替换的生成服务
type managedService interface {
	aistudio.Service
	State() string
	ApplyCapacity(warmTarget int, maxActive int, startupConcurrency int, perAccountConcurrency int)
	SetAPIKeyAccounts(map[string][]string)
	SetRequestPolicy(mapping []config.ModelAlias, maxAccountSwitches int)
	ApplyHotConfig(config.Config)
	ApplyChannelsAndHidden(config.Config)
}

// generationAdmin 表示进程级管理器转交给当前生成服务的管理操作
type generationAdmin interface {
	Status(context.Context) (api.AdminStatus, error)
	CatalogModels(context.Context) ([]aistudio.Model, error)
	Accounts(context.Context) ([]api.AdminAccount, error)
	AccountsChanged() <-chan struct{}
	AccountExits(context.Context) ([]api.AccountExit, error)
	CreateAccount(context.Context, api.AccountCreateInput, *camoufoxnative.LiveView) (api.AdminAccount, error)
	ChromeImportProfiles(context.Context) ([]api.ChromeImportProfile, error)
	CheckChromeImportTiers(context.Context, api.ChromeTierCheckInput, func(api.ChromeProfileTier)) error
	CookieBrowsers(ctx context.Context, proxy string) ([]api.CookieBrowser, error)
	DiscoverCookieAccounts(context.Context, api.CookieImportInput) ([]api.CookieBrowser, error)
	ImportChromeAccountBatch(context.Context, api.ChromeImportInput, func(int, func(*api.AccountTaskItem)))
	ImportAccountState(context.Context, api.AccountStateInput) (api.AdminAccount, error)
	RenewAccountCookies(ctx context.Context, accountID string, token string, cookies []aistudio.StateCookie) (api.AdminAccount, error)
	UpdateAccount(context.Context, string, api.AccountInput) (api.AdminAccount, error)
	SetAccountState(ctx context.Context, accountID string, state string) (api.AdminAccount, error)
	DeleteAccount(context.Context, string) error
	LoginAccount(context.Context, string, *camoufoxnative.LiveView) (api.AdminAccount, error)
	VerifyAccount(context.Context, string, *camoufoxnative.LiveView) (api.AdminAccount, error)
	RefreshAccount(context.Context, string) (api.AdminAccountRefresh, error)
	StartService(context.Context) (api.AdminStatus, error)
	StopService(context.Context) (api.AdminStatus, error)
	RuntimeConfig(context.Context) (api.RuntimeConfig, error)
	UpdateRuntimeConfig(context.Context, api.RuntimeConfig) (api.RuntimeConfig, error)
	ApplyAccountSelection(config.Config)
	ApplyProxy(string) error
	ProxyState() (string, []api.AdminProxy)
	Cooldowns(context.Context) ([]api.AdminCooldown, error)
	ClearCooldown(ctx context.Context, accountID string, scope string) error
	Requests(context.Context) ([]api.AdminRequest, error)
	CancelRequest(context.Context, string) error
	RecordAccessStart(api.AccessLog)
	RecordAccessLog(api.AccessLog)
}

// runtimeGeneration 保存同一份配置装配的完整运行时
type runtimeGeneration struct {
	service         managedService
	admin           generationAdmin
	config          config.Config
	lifecycleCancel context.CancelFunc
	closeRuntime    func() error
	// camoufoxWait 在启动开始等待 Camoufox 下载时关闭，不需要 Camoufox 时为 nil
	camoufoxWait <-chan struct{}
	// calls 是经 runtimeManager 转交给该实例、尚未结束的调用
	calls sync.WaitGroup
}

// runtimeFactory 创建完整生成服务实例；首参控制本次装配与启动取消，次参为父生命周期
type runtimeFactory func(context.Context, context.Context, config.Config, *requestRegistry) (*runtimeGeneration, error)

// Close 取消当前生成服务实例，等经它进行中的调用结束后释放运行时
func (generation *runtimeGeneration) Close() error {
	generation.lifecycleCancel()
	generation.calls.Wait()
	return generation.closeRuntime()
}

// dataConfigOverrides 保存命令行传入的生成服务配置覆盖，非 nil 字段覆盖已保存配置
type dataConfigOverrides struct {
	authStates *string
	proxy      *string
}

func (overrides dataConfigOverrides) Apply(cfg *config.Config) {
	if overrides.authStates != nil {
		cfg.AuthStates = *overrides.authStates
	}
	if overrides.proxy != nil {
		cfg.Proxy = *overrides.proxy
	}
}

// runtimeManager 在固定管理监听器内管理可整体替换的生成服务（见 docs/development.md「2. 目录、组件和运行依赖」）
// startMu 串行化生成服务创建、换代与启动；锁序为 startMu → accountsMu → configMu → mu
// launchMu 仅作为叶子锁单独或于 startMu 内持有
type runtimeManager struct {
	lifecycle context.Context
	// pickPath 以系统对话框选择账户目录，命令行版为 nil
	pickPath         func(start string) (string, error)
	configPath       string
	activeManagement config.Config
	// reservedListenAddr 是被 Windows 保留而改用 activeManagement.ListenAddr 监听的配置地址，没有改用时为空
	reservedListenAddr string
	previewAddress     string
	overrides          dataConfigOverrides
	requests           *requestRegistry
	factory            runtimeFactory
	startMu            sync.Mutex
	// configMu 串行化配置保存，并与生成服务换代发布互斥，避免热配置与新实例竞争
	configMu     sync.Mutex
	proxyCheckMu sync.Mutex // 避免多个管理页同时发起整池连通检测
	// mu 保护 current，只在取得与发布生成服务实例引用期间持有
	mu      sync.RWMutex
	current *runtimeGeneration
	// accountsMu 在账户续签与删除全程、新增/导入/登录/更新提交期间持读锁
	// 生成服务换代从停止旧实例到发布新实例期间持写锁
	accountsMu sync.RWMutex
	// initial 是进程启动时装配、尚未启动过的生成服务，自动启动时配置未变就直接启动它而不重新载入账户
	initial *runtimeGeneration
	// launchMu 保护 startCancel、launching、launchReleased 与 autoStartCancel
	launchMu    sync.Mutex
	startCancel context.CancelFunc
	// launching 在生成服务启动期间存在，启动结束时关闭
	launching chan struct{}
	// launchReleased 在本轮启动开始等待 Camoufox 下载时关闭，Camoufox 就绪前等待启动的公开请求不再等待
	launchReleased  chan struct{}
	autoStartCancel context.CancelFunc
	// settings 是已保存的只决定新请求行为的设置
	settings atomic.Pointer[requestSettings]
	// apiKey 是当前生效的本地 API 密钥与各密钥绑定的账户，保存后原子整体替换
	apiKey atomic.Pointer[apiKeySnapshot]
	// egressProxyVal 是管理进程访问外网使用的默认代理，为空时回退系统代理，保存 PROXY 后立即替换
	egressProxyVal atomic.Pointer[string]
	ledger         *requestdb.Store
	prompts        *promptdb.Store
	states         api.StateStore
	logs           *logOutput
}

func newRuntimeManager(
	ctx context.Context,
	configPath string,
	cfg config.Config,
	overrides dataConfigOverrides,
) (*runtimeManager, error) {
	requests := newRequestRegistry()
	manager := &runtimeManager{
		lifecycle: ctx, configPath: configPath, activeManagement: cfg,
		overrides: overrides, requests: requests, factory: buildRuntimeGeneration,
	}
	generation, err := manager.factory(ctx, ctx, cfg, requests)
	if err != nil {
		requests.close()
		return nil, err
	}
	accounts := apiKeyAccounts(cfg.ProxyAPIKey, cfg.APIKeyAccounts)
	generation.service.SetAPIKeyAccounts(accounts)
	manager.setAPIKey(cfg.ProxyAPIKey, accounts)
	manager.setEgressProxy(cfg.Proxy)
	manager.settings.Store(requestSettingsOf(cfg))
	manager.current = generation
	manager.wireAccounts(generation)
	if cfg.AutoStart {
		manager.initial = generation
	}
	return manager, nil
}

// apiKeySnapshot 保存同一时刻生效的本地 API 密钥与各密钥绑定的账户
type apiKeySnapshot struct {
	keys     string
	accounts map[string][]string
}

// setAPIKey 深拷贝账户绑定映射后原子替换当前 API 密钥快照
func (manager *runtimeManager) setAPIKey(value string, accounts map[string][]string) {
	var cloned map[string][]string
	if len(accounts) > 0 {
		cloned = make(map[string][]string, len(accounts))
		for key, ids := range accounts {
			cloned[key] = append([]string{}, ids...)
		}
	}
	manager.apiKey.Store(&apiKeySnapshot{keys: value, accounts: cloned})
}

func (manager *runtimeManager) currentAPIKeyState() (string, map[string][]string) {
	if value := manager.apiKey.Load(); value != nil {
		return value.keys, value.accounts
	}
	return manager.activeManagement.ProxyAPIKey, apiKeyAccounts(manager.activeManagement.ProxyAPIKey, manager.activeManagement.APIKeyAccounts)
}

func (manager *runtimeManager) currentAPIKey() string {
	keys, _ := manager.currentAPIKeyState()
	return keys
}

func (manager *runtimeManager) setEgressProxy(rawProxy string) {
	copyVal := rawProxy
	manager.egressProxyVal.Store(&copyVal)
}

// buildRuntimeGeneration 从配置快照创建账户池、Worker 与协议运行时
func buildRuntimeGeneration(
	launchCtx context.Context,
	parentLifecycle context.Context,
	cfg config.Config,
	requests *requestRegistry,
) (*runtimeGeneration, error) {
	lifecycle, lifecycleCancel := context.WithCancel(parentLifecycle)
	service, admin, closeRuntime, err := newRuntime(launchCtx, lifecycle, cfg, requests)
	if err != nil {
		lifecycleCancel()
		return nil, err
	}
	return &runtimeGeneration{
		service: service, admin: admin, config: cfg,
		lifecycleCancel: lifecycleCancel, closeRuntime: closeRuntime, camoufoxWait: service.camoufoxWait,
	}, nil
}

// StartService 取消自动启动的重试后从最新配置启动生成服务
func (manager *runtimeManager) StartService(ctx context.Context) (api.AdminStatus, error) {
	manager.stopAutoStart()
	return manager.startService(ctx)
}

// startService 按最新配置启动或换代生成服务，由 startMu 串行化
// 配置变更需重建时按 accountsMu → configMu → mu 顺序发布新实例并重施热配置，锁外启动新实例并关闭旧实例
func (manager *runtimeManager) startService(ctx context.Context) (api.AdminStatus, error) {
	manager.startMu.Lock()
	defer manager.startMu.Unlock()

	manager.mu.RLock()
	current := manager.current
	manager.mu.RUnlock()
	if current.service.State() != "STOPPED" {
		return current.admin.StartService(ctx)
	}
	launchCtx, launchCancel := context.WithCancel(manager.lifecycle)
	launching, released := make(chan struct{}), make(chan struct{})
	manager.launchMu.Lock()
	manager.startCancel, manager.launching, manager.launchReleased = launchCancel, launching, released
	manager.launchMu.Unlock()
	initial := manager.initial
	manager.initial = nil
	cfg, err := config.Load(manager.configPath)
	if err != nil {
		manager.finishStart(launchCancel)
		return api.AdminStatus{}, err
	}
	manager.overrides.Apply(&cfg)
	if err := cfg.Validate(); err != nil {
		manager.finishStart(launchCancel)
		return api.AdminStatus{}, err
	}

	next := current
	release := func() {}
	if initial != current || !reflect.DeepEqual(cfg, current.config) {
		manager.accountsMu.Lock()
		release = manager.accountsMu.Unlock
		if _, err := current.admin.StopService(ctx); err != nil {
			release()
			manager.finishStart(launchCancel)
			return api.AdminStatus{}, err
		}
		next, err = manager.factory(launchCtx, manager.lifecycle, cfg, manager.requests)
		if err != nil {
			release()
			manager.finishStart(launchCancel)
			return api.AdminStatus{}, err
		}
		manager.wireAccounts(next)
		manager.seedAccountUsage(launchCtx, next)
	}
	if launchCtx.Err() != nil {
		release()
		manager.finishStart(launchCancel)
		if next != current {
			_ = next.Close()
		}
		return manager.Status(ctx)
	}

	manager.configMu.Lock()
	saved, err := config.Load(manager.configPath)
	if err != nil {
		manager.configMu.Unlock()
		release()
		manager.finishStart(launchCancel)
		if next != current {
			_ = next.Close()
		}
		return api.AdminStatus{}, err
	}
	manager.overrides.Apply(&saved)
	next.admin.ApplyAccountSelection(saved)
	manager.applyGenerationHotConfig(next, saved)
	if saved.Proxy != next.config.Proxy {
		_ = next.admin.ApplyProxy(saved.Proxy)
	}
	manager.mu.Lock()
	current = manager.current
	manager.current = next
	manager.mu.Unlock()
	manager.configMu.Unlock()
	release()
	if next.camoufoxWait != nil {
		go func() {
			select {
			case <-next.camoufoxWait:
				close(released)
			case <-launching:
			}
		}()
	}

	if next != current {
		current.lifecycleCancel()
	}
	status, startErr := next.admin.StartService(launchCtx)
	manager.finishStart(launchCancel)
	if next != current {
		if err := current.Close(); err != nil {
			manager.requests.log("service", "WARN", "旧生成服务关闭失败", "error", err)
		}
	}
	return status, startErr
}

// finishStart 清理本轮生成服务启动取消句柄并放行等待启动结束的请求
func (manager *runtimeManager) finishStart(cancel context.CancelFunc) {
	manager.launchMu.Lock()
	manager.startCancel = nil
	close(manager.launching)
	manager.launching, manager.launchReleased = nil, nil
	manager.launchMu.Unlock()
	cancel()
}

// WaitLaunch 在生成服务启动期间等待本轮启动完成或 ctx 结束
// 启动进入等待 Camoufox 下载阶段且浏览器尚未就绪时立即返回，避免阻塞公开请求
func (manager *runtimeManager) WaitLaunch(ctx context.Context) {
	manager.launchMu.Lock()
	launching, released := manager.launching, manager.launchReleased
	manager.launchMu.Unlock()
	if launching == nil {
		return
	}
	select {
	case <-launching:
		return
	case <-released:
	case <-ctx.Done():
		return
	}
	if !camoufoxnative.PreparationState().Ready {
		return
	}
	select {
	case <-launching:
	case <-ctx.Done():
	}
}

// StopService 停止当前生成服务并保持管理监听器运行
func (manager *runtimeManager) StopService(ctx context.Context) (api.AdminStatus, error) {
	manager.stopAutoStart()
	manager.launchMu.Lock()
	cancel := manager.startCancel
	manager.launchMu.Unlock()
	manager.mu.RLock()
	current := manager.current
	manager.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
	return current.admin.StopService(ctx)
}

// RestartService 停止当前生成服务并以最新配置重新启动
func (manager *runtimeManager) RestartService(ctx context.Context) (api.AdminStatus, error) {
	if _, err := manager.StopService(ctx); err != nil {
		return api.AdminStatus{}, err
	}
	return manager.StartService(ctx)
}

// DownloadCamoufox 在 Camoufox 未就绪且没有进行中的下载时经出口代理在后台开始下载
func (manager *runtimeManager) DownloadCamoufox(ctx context.Context) (api.AdminStatus, error) {
	camoufoxnative.PrepareInBackground(manager.egressProxy())
	return manager.Status(ctx)
}

// CamoufoxVersions 经当前出口代理读取 Mag1cFall/camoufox 的全部浏览器 Release 标签
func (manager *runtimeManager) CamoufoxVersions(ctx context.Context) (camoufoxnative.ReleaseCatalog, error) {
	return camoufoxnative.ListAvailableVersions(ctx, manager.egressProxy())
}

// CamoufoxLocal 自动识别本机已有的 Camoufox 安装（含各版本路径与不一致提醒）
func (manager *runtimeManager) CamoufoxLocal(context.Context) (camoufoxnative.LocalCatalog, error) {
	return camoufoxnative.DetectLocalInstallations(), nil
}

// autoStartContext 返回手动启动或停止生成服务时取消的自动启动上下文
func (manager *runtimeManager) autoStartContext(parent context.Context) context.Context {
	ctx, cancel := context.WithCancel(parent)
	manager.launchMu.Lock()
	manager.autoStartCancel = cancel
	manager.launchMu.Unlock()
	return ctx
}

func (manager *runtimeManager) stopAutoStart() {
	manager.launchMu.Lock()
	cancel := manager.autoStartCancel
	manager.autoStartCancel = nil
	manager.launchMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Close 停止生成服务并释放当前生成服务实例
func (manager *runtimeManager) Close() error {
	_, stopErr := manager.StopService(context.Background())
	manager.mu.RLock()
	current := manager.current
	manager.mu.RUnlock()
	return errors.Join(stopErr, current.Close())
}

// requestSettings 是只决定新请求行为的设置，保存后下一个请求即采用，进行中的请求沿用开始时的值
type requestSettings struct {
	modes              api.ResponseModes
	searchModelAliases bool
	googleSearch       bool
	mediaOutput        string
	mediaBaseURL       string
	fileSharing        bool
	replyTool          bool
	userMessageRewrite string
	thinkingGuard      bool
	// sillyTavernKeys 是 For SillyTavern 各项生效的 API key，为空时对全部请求生效
	sillyTavernKeys []string
}

func requestSettingsOf(cfg config.Config) *requestSettings {
	return &requestSettings{
		modes:              api.ResponseModes{NonstreamKeepalive: cfg.NonstreamKeepalive, FakeStream: cfg.FakeStream},
		searchModelAliases: cfg.SearchModelAliases,
		googleSearch:       cfg.GoogleSearch,
		mediaOutput:        cfg.MediaOutput,
		mediaBaseURL:       cfg.MediaBaseURL,
		fileSharing:        cfg.FileSharing,
		replyTool:          cfg.ReplyTool,
		userMessageRewrite: cfg.UserMessageRewrite,
		thinkingGuard:      cfg.ThinkingGuard,
		sillyTavernKeys:    config.ScopedAPIKeys(cfg.SillyTavernAPIKeys, cfg.ProxyAPIKey),
	}
}

func (settings *requestSettings) sillyTavern(ctx context.Context) bool {
	return len(settings.sillyTavernKeys) == 0 || slices.Contains(settings.sillyTavernKeys, aistudio.APIKeyFromContext(ctx))
}

func (manager *runtimeManager) responseModes() api.ResponseModes {
	return manager.settings.Load().modes
}

func (manager *runtimeManager) searchSettings() (modelAliases, googleSearch bool) {
	settings := manager.settings.Load()
	return settings.searchModelAliases, settings.googleSearch
}

func (manager *runtimeManager) mediaLinks() (bool, string) {
	settings := manager.settings.Load()
	return settings.mediaOutput == config.MediaOutputURL, settings.mediaBaseURL
}

func (manager *runtimeManager) fileSharing() bool {
	return manager.settings.Load().fileSharing
}

// generation 取得当前生成服务实例并递增 calls 计数，调用结束后须执行返回的释放函数
// 仅在获取实例引用与登记计数期间持 mu 读锁，确保换代时旧实例等待在途调用结束后再关闭
func (manager *runtimeManager) generation() (*runtimeGeneration, func()) {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	current := manager.current
	current.calls.Add(1)
	return current, current.calls.Done
}

func (manager *runtimeManager) Models(ctx context.Context) ([]aistudio.Model, error) {
	current, done := manager.generation()
	defer done()
	return current.service.Models(ctx)
}

func (manager *runtimeManager) CatalogModels(ctx context.Context) ([]aistudio.Model, error) {
	current, done := manager.generation()
	defer done()
	return current.admin.CatalogModels(ctx)
}

func (manager *runtimeManager) CountTokens(ctx context.Context, request aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	current, done := manager.generation()
	defer done()
	return current.service.CountTokens(ctx, request)
}

// Generate 为命中 SillyTavern 作用域的请求合入对应默认开关后转发给当前生成服务
func (manager *runtimeManager) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	if settings := manager.settings.Load(); settings != nil && settings.sillyTavern(ctx) {
		request.ReplyTool = request.ReplyTool || settings.replyTool
		if request.UserMessageRewrite == "" {
			request.UserMessageRewrite = settings.userMessageRewrite
		}
		request.ThinkingGuard = request.ThinkingGuard || settings.thinkingGuard
	}
	current, done := manager.generation()
	defer done()
	return current.service.Generate(ctx, request)
}

func (manager *runtimeManager) GenerateTitle(ctx context.Context, request aistudio.TitleRequest) (string, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.TitleService).GenerateTitle(ctx, request)
}

func (manager *runtimeManager) GenerateImage(ctx context.Context, request aistudio.ImageRequest) ([]aistudio.GeneratedImage, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.ImageService).GenerateImage(ctx, request)
}

func (manager *runtimeManager) CreateDecision(ctx context.Context, request aistudio.DecisionRequest) (aistudio.DecisionResult, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.DecisionService).CreateDecision(ctx, request)
}

func (manager *runtimeManager) GenerateVideo(ctx context.Context, request aistudio.VideoRequest) (aistudio.VideoOperation, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.VideoService).GenerateVideo(ctx, request)
}

func (manager *runtimeManager) GetGenerateVideoOperation(ctx context.Context, id string) (aistudio.VideoOperation, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.VideoService).GetGenerateVideoOperation(ctx, id)
}

func (manager *runtimeManager) ListVideos(ctx context.Context) ([]aistudio.VideoOperation, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.VideoService).ListVideos(ctx)
}

func (manager *runtimeManager) DeleteVideo(ctx context.Context, id string) error {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.VideoService).DeleteVideo(ctx, id)
}

func (manager *runtimeManager) DownloadFile(ctx context.Context, id string) (aistudio.MediaStream, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.VideoService).DownloadFile(ctx, id)
}

func (manager *runtimeManager) UploadFile(ctx context.Context, request aistudio.UploadRequest) (aistudio.FileRef, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.FileService).UploadFile(ctx, request)
}

func (manager *runtimeManager) VideoFrameTokens(ctx context.Context, request aistudio.VideoFramesRequest) (int64, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.VideoFrameService).VideoFrameTokens(ctx, request)
}

func (manager *runtimeManager) FileMetadata(ctx context.Context, id string) (aistudio.FileMetadata, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.FileService).FileMetadata(ctx, id)
}

func (manager *runtimeManager) ListFiles(ctx context.Context) ([]aistudio.FileMetadata, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.FileService).ListFiles(ctx)
}

func (manager *runtimeManager) DeleteFile(ctx context.Context, id string) error {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.FileService).DeleteFile(ctx, id)
}

func (manager *runtimeManager) OpenBidi(ctx context.Context, request aistudio.BidiRequest) (*aistudio.BidiSession, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.BidiService).OpenBidi(ctx, request)
}

func (manager *runtimeManager) Transcribe(ctx context.Context, request aistudio.TranscriptionRequest) (aistudio.TranscriptionResult, error) {
	current, done := manager.generation()
	defer done()
	return current.service.(aistudio.TranscriptionService).Transcribe(ctx, request)
}

// egressProxy 返回管理进程访问外网的代理：PROXY 的第一个代理，未设置时为系统代理
func (manager *runtimeManager) egressProxy() string {
	raw := ""
	if value := manager.egressProxyVal.Load(); value != nil {
		raw = *value
	} else {
		manager.mu.RLock()
		if manager.current != nil {
			raw = manager.current.config.Proxy
		}
		manager.mu.RUnlock()
	}
	proxies := config.ProxyList(raw)
	if len(proxies) > 0 {
		return proxies[0]
	}
	return systemProxy()
}

func (manager *runtimeManager) Status(ctx context.Context) (api.AdminStatus, error) {
	current, done := manager.generation()
	defer done()
	return current.admin.Status(ctx)
}

func (manager *runtimeManager) Accounts(ctx context.Context) ([]api.AdminAccount, error) {
	current, done := manager.generation()
	defer done()
	return current.admin.Accounts(ctx)
}

// AccountsChanged 返回当前生成服务账户的租约或状态下一次变化时关闭的通道
func (manager *runtimeManager) AccountsChanged() <-chan struct{} {
	current, done := manager.generation()
	defer done()
	return current.admin.AccountsChanged()
}

func (manager *runtimeManager) AccountExits(ctx context.Context) ([]api.AccountExit, error) {
	current, done := manager.generation()
	defer done()
	return current.admin.AccountExits(ctx)
}

// accountAdmin 持 accountsMu 读锁并返回当前管理接口与释放函数，释放前阻止生成服务换代
func (manager *runtimeManager) accountAdmin() (generationAdmin, func()) {
	manager.accountsMu.RLock()
	return manager.currentAdmin(), manager.accountsMu.RUnlock
}

func (manager *runtimeManager) currentConfig() config.Config {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.current.config
}

// currentAdmin 返回当前生成服务的管理接口，不持 accountsMu、不阻止之后的换代
func (manager *runtimeManager) currentAdmin() generationAdmin {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.current.admin
}

// wireAccounts 让浏览器登录与导入在准备完成后经 accountAdmin 提交到提交时的当前生成服务
func (manager *runtimeManager) wireAccounts(generation *runtimeGeneration) {
	if admin, ok := generation.admin.(*runtimeAdmin); ok {
		admin.accountCommit = func() (*runtimeAdmin, func()) {
			target, done := manager.accountAdmin()
			return target.(*runtimeAdmin), done
		}
	}
}

// CreateAccount 等 Camoufox 就绪后以浏览器登录创建账户，登录期间不阻止换代，提交时再取 accountsMu 读锁
func (manager *runtimeManager) CreateAccount(ctx context.Context, input api.AccountCreateInput, view *camoufoxnative.LiveView) (api.AdminAccount, error) {
	if err := manager.prepareLoginCamoufox(ctx, "auth"); err != nil {
		return api.AdminAccount{}, err
	}
	return manager.currentAdmin().CreateAccount(ctx, input, view)
}

func (manager *runtimeManager) ChromeImportProfiles(ctx context.Context) ([]api.ChromeImportProfile, error) {
	current, done := manager.generation()
	defer done()
	return current.admin.ChromeImportProfiles(ctx)
}

func (manager *runtimeManager) CheckChromeImportTiers(ctx context.Context, input api.ChromeTierCheckInput, emit func(api.ChromeProfileTier)) error {
	current, done := manager.generation()
	defer done()
	return current.admin.CheckChromeImportTiers(ctx, input, emit)
}

func (manager *runtimeManager) CookieBrowsers(ctx context.Context, proxy string) ([]api.CookieBrowser, error) {
	current, done := manager.generation()
	defer done()
	return current.admin.CookieBrowsers(ctx, proxy)
}

func (manager *runtimeManager) DiscoverCookieAccounts(ctx context.Context, input api.CookieImportInput) ([]api.CookieBrowser, error) {
	current, done := manager.generation()
	defer done()
	return current.admin.DiscoverCookieAccounts(ctx, input)
}

// ImportChromeAccountBatch 在单次管理任务中复用发现结果、主密钥与官网公共头，并发导入所选 Chrome 账号并逐项回报状态
func (manager *runtimeManager) ImportChromeAccountBatch(ctx context.Context, input api.ChromeImportInput, update func(index int, change func(*api.AccountTaskItem))) {
	manager.currentAdmin().ImportChromeAccountBatch(ctx, input, update)
}

// ImportAccountState 导入远程配对或 Cookie 账户，准备期间不阻止换代，提交阶段经 accountCommit 取读锁
func (manager *runtimeManager) ImportAccountState(ctx context.Context, input api.AccountStateInput) (api.AdminAccount, error) {
	return manager.currentAdmin().ImportAccountState(ctx, input)
}

// RenewAccountCookies 全程持 accountsMu 读锁，以配对续签凭据替换账户的会话 Cookie
func (manager *runtimeManager) RenewAccountCookies(ctx context.Context, accountID string, token string, cookies []aistudio.StateCookie) (api.AdminAccount, error) {
	admin, done := manager.accountAdmin()
	defer done()
	return admin.RenewAccountCookies(ctx, accountID, token, cookies)
}

// UpdateAccount 更新账户，仅提交结果时取 accountsMu 读锁，后续同步模型目录不阻止换代
func (manager *runtimeManager) UpdateAccount(ctx context.Context, id string, input api.AccountInput) (api.AdminAccount, error) {
	return manager.currentAdmin().UpdateAccount(ctx, id, input)
}

// SetAccountState 切换账户就绪或停用状态，仅提交阶段取 accountsMu 读锁
func (manager *runtimeManager) SetAccountState(ctx context.Context, id string, state string) (api.AdminAccount, error) {
	return manager.currentAdmin().SetAccountState(ctx, id, state)
}

// DeleteAccount 全程持 accountsMu 读锁在当前生成服务删除账户
func (manager *runtimeManager) DeleteAccount(ctx context.Context, id string) error {
	admin, done := manager.accountAdmin()
	defer done()
	return admin.DeleteAccount(ctx, id)
}

// LoginAccount 等 Camoufox 就绪后重新登录账户，登录期间不阻止换代，提交时再取 accountsMu 读锁
func (manager *runtimeManager) LoginAccount(ctx context.Context, id string, view *camoufoxnative.LiveView) (api.AdminAccount, error) {
	if err := manager.prepareLoginCamoufox(ctx, id); err != nil {
		return api.AdminAccount{}, err
	}
	return manager.currentAdmin().LoginAccount(ctx, id, view)
}

// VerifyAccount 等 Camoufox 就绪后打开账户验证页并自动再核对，期间不阻止生成服务换代
func (manager *runtimeManager) VerifyAccount(ctx context.Context, id string, view *camoufoxnative.LiveView) (api.AdminAccount, error) {
	if err := manager.prepareLoginCamoufox(ctx, id); err != nil {
		return api.AdminAccount{}, err
	}
	return manager.currentAdmin().VerifyAccount(ctx, id, view)
}

// prepareLoginCamoufox 在浏览器登录前等 Camoufox 就绪，需要下载时记录等待，失败时记录原因
func (manager *runtimeManager) prepareLoginCamoufox(ctx context.Context, source string) error {
	if !camoufoxnative.PreparationState().Ready {
		manager.requests.log(source, "INFO", "浏览器登录等待 Camoufox 下载")
		camoufoxnative.PrepareInBackground(manager.egressProxy())
		if status, err := manager.Status(ctx); err == nil {
			manager.requests.publish(api.AdminEvent{Type: "status", Data: status})
		}
	}
	_, err := camoufoxnative.Prepare(ctx, manager.egressProxy())
	if err != nil {
		manager.requests.log(source, "ERROR", "浏览器登录失败", "error", err)
	}
	return err
}

// RefreshAccount 立即刷新账户状态，期间不阻止生成服务换代
func (manager *runtimeManager) RefreshAccount(ctx context.Context, id string) (api.AdminAccountRefresh, error) {
	return manager.currentAdmin().RefreshAccount(ctx, id)
}

func (manager *runtimeManager) ClearLogs(context.Context) error {
	manager.requests.clearLogs()
	return nil
}

// RuntimeConfig 返回已保存配置并补充进程级监听地址与重启提示标记
func (manager *runtimeManager) RuntimeConfig(ctx context.Context) (api.RuntimeConfig, error) {
	current, done := manager.generation()
	defer done()
	value, err := current.admin.RuntimeConfig(ctx)
	if err == nil {
		value = manager.decorateRuntimeConfig(value, current.config)
	}
	return value, err
}

// UpdateRuntimeConfig 在 configMu 下串行保存配置并热应用可立即生效项（见 docs/development.md「3. 配置、账户和持久状态」）
func (manager *runtimeManager) UpdateRuntimeConfig(ctx context.Context, value api.RuntimeConfig) (api.RuntimeConfig, error) {
	manager.configMu.Lock()
	defer manager.configMu.Unlock()
	current, done := manager.generation()
	defer done()
	updated, err := current.admin.UpdateRuntimeConfig(ctx, value)
	if err != nil {
		return updated, err
	}
	saved, err := config.Load(manager.configPath)
	if err != nil {
		return updated, err
	}
	manager.overrides.Apply(&saved)
	manager.activeManagement.ProxyAPIKey = saved.ProxyAPIKey
	manager.activeManagement.AdminAuthEnabled = saved.AdminAuthEnabled
	manager.activeManagement.AdminUsername = saved.AdminUsername
	manager.activeManagement.AdminPassword = saved.AdminPassword
	if current.service.State() == "STOPPED" {
		camoufoxnative.ConfigureSource(saved.CamoufoxPath, saved.CamoufoxVersion)
	}
	manager.applyGenerationHotConfig(current, saved)
	proxyErr := current.admin.ApplyProxy(saved.Proxy)
	updated.ActiveProxy, updated.ProxyPool = current.admin.ProxyState()
	updated = manager.decorateRuntimeConfig(updated, current.config)
	manager.ledger.SetBodyCapture(saved.RequestBodyLog)
	return updated, errors.Join(proxyErr, manager.logs.set(saved.LogFile, saved.LogMaxTotalMB))
}

// applyGenerationHotConfig 把保存后立即生效的配置应用到生成服务与管理器
func (manager *runtimeManager) applyGenerationHotConfig(gen *runtimeGeneration, saved config.Config) {
	accounts := apiKeyAccounts(saved.ProxyAPIKey, saved.APIKeyAccounts)
	gen.service.SetAPIKeyAccounts(accounts)
	gen.service.ApplyCapacity(saved.WarmWorkerLimit, saved.MaxActiveWorkers, saved.WarmStartupConcurrency, saved.PerAccountConcurrency)
	mapping, _ := config.ParseModelMapping(saved.ModelMapping)
	gen.service.SetRequestPolicy(mapping, saved.MaxAccountSwitches)
	gen.service.ApplyHotConfig(saved)
	gen.service.ApplyChannelsAndHidden(saved)
	manager.setAPIKey(saved.ProxyAPIKey, accounts)
	manager.setEgressProxy(saved.Proxy)
	manager.settings.Store(requestSettingsOf(saved))
}

func (manager *runtimeManager) Cooldowns(ctx context.Context) ([]api.AdminCooldown, error) {
	current, done := manager.generation()
	defer done()
	return current.admin.Cooldowns(ctx)
}

func (manager *runtimeManager) ClearCooldown(ctx context.Context, accountID string, scope string) error {
	current, done := manager.generation()
	defer done()
	return current.admin.ClearCooldown(ctx, accountID, scope)
}

func (manager *runtimeManager) Requests(ctx context.Context) ([]api.AdminRequest, error) {
	current, done := manager.generation()
	defer done()
	return current.admin.Requests(ctx)
}

func (manager *runtimeManager) CancelRequest(ctx context.Context, id string) error {
	current, done := manager.generation()
	defer done()
	return current.admin.CancelRequest(ctx, id)
}

// Events 创建生成服务实例切换期间持续可用的管理事件流
func (manager *runtimeManager) Events(ctx context.Context) (<-chan api.AdminEvent, error) {
	return openAdminEvents(ctx, manager.lifecycle, manager.requests, manager)
}

func (manager *runtimeManager) RecordAccessStart(entry api.AccessLog) {
	current, done := manager.generation()
	defer done()
	current.admin.RecordAccessStart(entry)
}

// RecordAccessLog 记录公开 API 请求结果，通过 API key 校验的 POST 请求与发出过上游调用的 Live 会话同时写入用量账本
func (manager *runtimeManager) RecordAccessLog(entry api.AccessLog) {
	current, done := manager.generation()
	current.admin.RecordAccessLog(entry)
	done()
	if (entry.Method == http.MethodPost || len(entry.UpstreamCalls) > 0) && entry.Authorized {
		manager.ledger.Record(requestRow(entry, time.Now().UTC()))
	}
}

// decorateRuntimeConfig 标记配置所属的进程级与生成服务生效时机
func (manager *runtimeManager) decorateRuntimeConfig(value api.RuntimeConfig, active config.Config) api.RuntimeConfig {
	serviceRunning := false
	manager.mu.RLock()
	if manager.current != nil && manager.current.service != nil {
		serviceRunning = manager.current.service.State() != "STOPPED"
	}
	manager.mu.RUnlock()
	value.ActiveListenAddr = manager.activeManagement.ListenAddr
	value.ReservedListenAddr = manager.reservedListenAddr
	value.ActivePreviewListenAddr = manager.previewAddress
	if manager.requests != nil {
		value.ActiveRequests = manager.requests.count()
	}
	value.ManagementRestartRequired = (value.ListenAddr != value.ActiveListenAddr && value.ListenAddr != value.ReservedListenAddr) ||
		value.PreviewListenAddr != manager.activeManagement.PreviewListenAddr
	value.ServiceRestartRequired = serviceRunning && !sameDataConfig(value, active, manager.overrides)
	return value
}

// sameDataConfig 比较必须重建生成服务才能生效的配置项（账户目录、WAA 后端与 Camoufox 后端下的路径/版本）
func sameDataConfig(value api.RuntimeConfig, active config.Config, overrides dataConfigOverrides) bool {
	saved := config.Config{
		AuthStates:      value.AuthStates,
		WAABackend:      value.WAABackend,
		CamoufoxPath:    strings.TrimSpace(value.CamoufoxPath),
		CamoufoxVersion: strings.TrimSpace(value.CamoufoxVersion),
	}
	overrides.Apply(&saved)
	if saved.AuthStates != active.AuthStates || saved.WAABackend != active.WAABackend {
		return false
	}
	if saved.WAABackend == config.WAABackendCamoufox {
		return saved.CamoufoxPath == active.CamoufoxPath && saved.CamoufoxVersion == active.CamoufoxVersion
	}
	return true
}

var _ aistudio.Service = (*runtimeManager)(nil)
var _ aistudio.VideoService = (*runtimeManager)(nil)
var _ aistudio.FileService = (*runtimeManager)(nil)
var _ aistudio.BidiService = (*runtimeManager)(nil)
var _ aistudio.TranscriptionService = (*runtimeManager)(nil)
var _ api.AdminService = (*runtimeManager)(nil)
