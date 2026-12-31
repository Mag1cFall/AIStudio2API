package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// resolveProxyConfig 解析全局代理配置，空时回退系统代理，返回代理池列表、默认出口、展示串与是否来自系统代理
func resolveProxyConfig(raw string) (proxyList []string, globalProxy string, activeProxy string, fromSystem bool) {
	proxyList = config.ProxyList(raw)
	if len(proxyList) == 0 {
		if system := systemProxy(); system != "" {
			proxyList = []string{system}
			fromSystem = true
		}
	}
	if len(proxyList) > 0 {
		globalProxy = proxyList[0]
	}
	activeProxy = strings.Join(proxyList, ",")
	return proxyList, globalProxy, activeProxy, fromSystem
}

// newRuntime 装配单代生成服务的账户池、Worker 管理器与协议客户端，返回服务、管理接口与清理闭包
func newRuntime(
	launchCtx context.Context,
	lifecycle context.Context,
	cfg config.Config,
	requests *requestRegistry,
) (*trackedService, *runtimeAdmin, func() error, error) {
	if err := launchCtx.Err(); err != nil {
		return nil, nil, nil, err
	}
	startedAt := time.Now()
	requests.logStage("service", "INFO", api.LogStage{Name: "运行时装配", Step: 1, Steps: 3}, "载入账户")
	store := aistudio.NewAccountStore(strings.Split(cfg.AuthStates, ",")...)
	accounts, err := store.Load()
	if err != nil {
		return nil, nil, nil, err
	}
	for _, failure := range store.Failures() {
		requests.log("auth", "WARN", "账户目录无法载入，已跳过", "account", failure.ID, "error", failure.Err)
	}
	if err := launchCtx.Err(); err != nil {
		return nil, nil, nil, err
	}
	egress := []any{"egress", "直连"}
	proxyList, globalProxy, activeProxy, fromSystem := resolveProxyConfig(cfg.Proxy)
	followSystem := fromSystem || len(proxyList) == 0
	if len(proxyList) > 0 {
		if fromSystem {
			egress = []any{"egress", redactedProxy(globalProxy), "proxy_source", "系统代理"}
		} else {
			redacted := make([]string, 0, len(proxyList))
			for _, proxy := range proxyList {
				redacted = append(redacted, redactedProxy(proxy))
			}
			egress = []any{"egress", strings.Join(redacted, ",")}
		}
	}
	cfg.Proxy = activeProxy
	var sharedGlobalProxy atomic.Pointer[string]
	sharedGlobalProxy.Store(&globalProxy)
	currentProxy := func() string {
		if proxy := sharedGlobalProxy.Load(); proxy != nil {
			return *proxy
		}
		return ""
	}
	camoufoxPath, login := prepareWAABackend(cfg, requests, accounts, currentProxy)
	requests.logStage("service", "INFO", api.LogStage{Name: "运行时装配", Step: 3, Steps: 3}, "创建协议客户端", egress...)
	pool := aistudio.NewAccountPool(accounts, cfg.PerAccountConcurrency)
	pool.SetRoutingStrategy(cfg.RoutingStrategy)
	pool.SetAccountOrder(accountOrder(cfg.AccountOrder))
	pool.SetUpstreamChannels(upstreamChannels(cfg.UpstreamChannels))
	pool.SetModelChannels(modelChannels(cfg.ModelChannels))
	pool.SetModelAccounts(modelAccounts(cfg.ModelAccounts))
	proxies := aistudio.NewProxyPool(pool, proxyList)
	if _, err := proxies.Assign(); err != nil {
		return nil, nil, nil, err
	}
	camoufoxHeaded, camoufoxSharedBrowser, _ := effectiveCamoufoxOptions(cfg, camoufoxHasDisplay())
	workers := newAccountWorkerManager(
		pool, accounts, requests, camoufoxPath, globalProxy, cfg.InitTimeout,
		cfg.WarmWorkerLimit, cfg.MaxActiveWorkers, cfg.WarmStartupConcurrency,
	)
	workers.SetCamoufoxOptions(camoufoxHeaded, camoufoxSharedBrowser)
	transport, err := aistudio.NewMakerSuiteHTTPTransport(aistudio.HTTPTransportOptions{
		Pool: pool, Signer: aistudio.NewSigner(), Headers: workers, GlobalProxy: globalProxy,
	})
	if err != nil {
		return nil, nil, nil, errors.Join(err, workers.Close())
	}
	pool.SetSessionCheck(func(ctx context.Context, account *aistudio.Account) error {
		return aistudio.CheckSession(ctx, workers.workerConfig(account))
	})
	protected := aistudio.NewWorkerProtectedTransport(aistudio.WorkerProtectedTransportOptions{
		Transport: transport, Workers: workers, SetupTimeout: cfg.InitTimeout,
	})
	refresher := newAuthRuntimeRefresher(workers, requests, globalProxy)
	refresher.store = store
	refresher.SetCamoufoxHeaded(camoufoxHeaded)
	workers.refresher = refresher
	client := aistudio.NewClient(aistudio.ClientOptions{
		Transport:       &authRetryTransport{transport: transport, refresher: refresher},
		Protected:       &authRetryProtectedTransport{transport: protected, refresher: refresher},
		ContextProvider: aistudio.NewPoolRequestContextProvider(pool),
		Pages:           workers,
		Static:          transport,
	})
	pooled := aistudio.NewPooledService(pool, client)
	service := newTrackedService(lifecycle, pooled, pool, requests, workers, cfg.RequestTimeout)
	service.pooled = pooled
	service.store = store
	service.transport = transport
	service.protected = protected
	service.refresher = refresher
	service.sharedGlobalProxy = &sharedGlobalProxy
	service.ApplyHotConfig(cfg)
	service.discoverHiddenModels.Store(cfg.DiscoverHiddenModels)
	if camoufoxPath != "" {
		service.camoufoxWait = make(chan struct{})
	}
	admin := newRuntimeAdmin(lifecycle, pool, store, service, requests, login, workers, cfg)
	service.publishStatus = func() { admin.publishStatus(lifecycle) }
	admin.proxies = proxies
	admin.setProxyState(globalProxy, activeProxy, followSystem)
	service.proxies, service.rebindAccounts, service.refreshSystemProxy = proxies, admin.rebindAccounts, admin.refreshSystemProxy
	workers.proxyFailed = service.reportProxyFailure
	admin.syncProxyProbe(len(proxyList), false)
	requests.logStage("service", "INFO", api.LogStage{Name: "运行时装配", State: "completed"}, "协议运行时就绪", "accounts", len(accounts), "duration", time.Since(startedAt))
	unwatchNetwork := aistudio.WatchNetwork()
	closeRuntime := func() error {
		unwatchNetwork()
		admin.stopProxyProbe()
		err := workers.Close()
		camoufoxnative.WaitRetired()
		transport.CloseIdleConnections()
		return err
	}
	return service, admin, closeRuntime, nil
}

// firstEventPolicy 是单次请求开始时快照的首字超时与备用请求策略
type firstEventPolicy struct {
	hedgeAuto         bool
	hedgeAfter        time.Duration
	hedgeModels       []string
	firstEventTimeout time.Duration
}

// trackedService 封装单代生成服务的生命周期、模型目录同步、请求调度与跨账户重试
// 锁归属与加锁顺序（严格满足 modelSyncMu -> modelChangeMu -> lifecycleMu）：
//   - modelSyncMu：串行化模型目录快照刷新与启动收敛
//   - modelChangeMu：保护 modelRevision 与 modelApplied 单调版本对
//   - lifecycleMu：保护 state 跃迁、dataContext/dataCancel、transition*、modelRefreshDone 及启动期 step 写入
//   - 叶子锁：modelsMu（models）、modelRetriesMu（modelRetries）
//   - 叶子锁：catalogRoundMu（目录轮次与缺失探测）、shortQuotaRefreshMu（短 429 节流）
type trackedService struct {
	// continuationStep 是自动续写每轮的输出 token 数，保存设置后立即替换
	continuationStep atomic.Int64
	// buildNativeNonstream 表示非流式请求优先使用 Build 原生单次调用，保存设置后立即替换
	buildNativeNonstream atomic.Bool
	pooled               *aistudio.PooledService
	transport            *aistudio.MakerSuiteHTTPTransport
	protected            *aistudio.WorkerProtectedTransport
	refresher            *authRuntimeRefresher
	sharedGlobalProxy    *atomic.Pointer[string]
	proxies              *aistudio.ProxyPool
	rebindAccounts       func([]string)
	refreshSystemProxy   func() bool
	lifecycle            context.Context
	service              aistudio.Service
	catalog              modelCatalogService
	pool                 *aistudio.AccountPool
	store                *aistudio.AccountStore
	requests             *requestRegistry
	workers              *accountWorkerManager
	state                atomic.Int32
	lifecycleMu          sync.Mutex
	transitionDone       chan struct{}
	transitionErr        error
	transitionTimedOut   bool
	dataContext          context.Context
	dataCancel           context.CancelFunc
	modelsMu             sync.RWMutex
	models               []aistudio.Model
	modelSyncMu          sync.Mutex
	modelRetriesMu       sync.Mutex
	modelRetries         map[string]modelRetry
	modelRefreshDone     <-chan struct{}
	modelChangeMu        sync.Mutex
	modelRevision        uint64
	modelApplied         uint64
	// catalogRoundMu 保护 catalogRoundAt、catalogRoundDone、missingModelProbes 与 lastMissingModelProbe
	catalogRoundMu sync.Mutex
	// catalogRoundAt 是上一轮启用账户目录读取的开始时间，巡检循环未运行时为零
	catalogRoundAt time.Time
	// catalogRoundDone 在进行中的一轮目录读取（启动时的目录同步或巡检）结束时关闭，没有这样的一轮时为 nil
	catalogRoundDone chan struct{}
	// catalogRoundWake 让巡检循环立即开始请求缺少模型时排定的一轮，值为刚读过目录、这一轮不再读的账户
	catalogRoundWake chan string
	// missingModelProbes 是各模型名因目录缺少它而重新读取一个账户目录的记录，由 catalogRoundMu 保护
	missingModelProbes map[string]missingModelProbe
	// lastMissingModelProbe 是最近一次读取，missingModelProbeReuse 内供其他模型名共用，由 catalogRoundMu 保护
	lastMissingModelProbe missingModelProbe
	// firstEventPolicy 是保存设置后立即替换的首字超时与备用请求策略快照
	firstEventPolicy atomic.Pointer[firstEventPolicy]
	// hedges 是正在进行的备用请求数
	hedges atomic.Int32
	// maxAccountSwitches 是一个请求因非额度失败换号的次数上限，保存设置后立即替换
	maxAccountSwitches atomic.Int64
	// accountSwitchInterval 是同一请求内换号前的最短等待间隔（纳秒），0 表示关闭
	accountSwitchInterval atomic.Int64
	// quotaSwitchLimit 编码额度失败换号上限：0 表示不限制，k > 0 表示最多换 k-1 次号（零值即默认不限）
	quotaSwitchLimit atomic.Int64
	// highDemandSwitchLimit 编码上游 503 后的换号上限：0 表示与其他失败共用 maxAccountSwitches，k > 0 表示单独计数、最多换 k-1 次号
	highDemandSwitchLimit atomic.Int64
	// modelGroups 是 MODEL_GROUPS 解析出的模型组，保存设置后立即替换
	modelGroups atomic.Pointer[[]config.ModelGroup]
	// modelMapping 是 MODEL_MAPPING 解析出的模型别名，保存设置后立即替换
	modelMapping atomic.Pointer[[]config.ModelAlias]
	// disconnects 记录各模型与通道最近的请求终态，判断成片断连
	disconnects disconnectTracker
	// discoverHiddenModels 表示同步账户目录时探测官网隐藏模型，保存设置后立即替换
	discoverHiddenModels atomic.Bool
	// visibility 是 BUILD_CHAT_MODELS 与 HIDE_MODELS 决定的公开模型范围，保存设置后立即替换
	visibility atomic.Pointer[modelVisibility]
	// camoufoxWait 在 Camoufox 后端的启动开始等待 Camoufox 下载时关闭，SpiderMonkey 后端为 nil
	camoufoxWait chan struct{}
	// step 是生成服务正在进行的启动或停止步骤，没有时为 nil，取值见 api.AdminStatus.Transition
	// 约束：启动步骤在持有 lifecycleMu 且服务仍在启动时写入，停止步骤由停止流程写入
	step atomic.Pointer[serviceStep]
	// publishStatus 向管理页推送生成服务状态快照
	publishStatus func()
	// timeout 是上游连续没有数据时结束请求的时长，保存设置后立即替换
	// 单位：纳秒
	timeout atomic.Int64
	// shortQuotaRefreshMu 保护 shortQuotaRefreshAt
	shortQuotaRefreshMu sync.Mutex
	// shortQuotaRefreshAt 记录各账户最近一次因不带详情 429 触发订阅状态刷新的时刻
	shortQuotaRefreshAt map[string]time.Time
	// shortQuotaRefreshInterval 是同一账户因不带详情 429 触发订阅状态刷新的最短间隔
	shortQuotaRefreshInterval time.Duration
	// shortQuotaRefreshes 跟踪由不带详情 429 触发的在途后台订阅状态刷新，停机时随 dataContext 取消并等待退出
	shortQuotaRefreshes sync.WaitGroup
	// mediaWaits 累计各内联附件文件在没有响应头时被取消的等待
	mediaWaits mediaWaits
}

// defaultShortQuotaRefreshInterval 是同一账户因不带详情 429 触发订阅状态刷新的最短间隔
const defaultShortQuotaRefreshInterval = time.Minute

// serviceStep 是生成服务的一个启动或停止步骤与进入该步骤的时刻
type serviceStep struct {
	name  string
	since time.Time
}

type modelCatalogService interface {
	RefreshAccountModels(context.Context, string, bool) ([]aistudio.Model, error)
	RefreshAccountState(context.Context, string, bool) (aistudio.AccountRefresh, error)
	ReclaimExpiredResources(context.Context) error
	CachedModels() []aistudio.Model
}

// newTrackedService 装配带生命周期与超时控制的协议服务，并注册短 429 订阅刷新观察器；service 须实现 modelCatalogService
func newTrackedService(
	lifecycle context.Context,
	service aistudio.Service,
	pool *aistudio.AccountPool,
	requests *requestRegistry,
	workers *accountWorkerManager,
	timeout time.Duration,
) *trackedService {
	catalog := service.(modelCatalogService)
	tracked := &trackedService{
		lifecycle: lifecycle, service: service, catalog: catalog, pool: pool, requests: requests, workers: workers,
		modelRetries: make(map[string]modelRetry), catalogRoundWake: make(chan string, 1), missingModelProbes: make(map[string]missingModelProbe),
		publishStatus: func() {}, refreshSystemProxy: func() bool { return false }, shortQuotaRefreshAt: make(map[string]time.Time),
		shortQuotaRefreshInterval: defaultShortQuotaRefreshInterval,
	}
	tracked.timeout.Store(int64(timeout))
	tracked.SetRequestPolicy(nil, config.DefaultMaxAccountSwitches)
	if pool != nil {
		pool.SetShortQuotaObserver(tracked.refreshAccountStateAfterShortQuota)
	}
	return tracked
}

// Step 返回生成服务正在进行的启动或停止步骤与进入该步骤的时刻，没有步骤时 name 为空
func (service *trackedService) Step() (name string, since time.Time) {
	if step := service.step.Load(); step != nil {
		return step.name, step.since
	}
	return "", time.Time{}
}

func (service *trackedService) storeStep(name string) {
	if name == "" {
		service.step.Store(nil)
		return
	}
	service.step.Store(&serviceStep{name: name, since: time.Now()})
}

// enterStopStep 进入停止步骤 name、推送状态并写一行日志 message，staged 为 true 时日志属于停止阶段
func (service *trackedService) enterStopStep(staged bool, name, message string, attrs ...any) {
	service.storeStep(name)
	service.publishStatus()
	if staged {
		service.requests.logStage("service", "INFO", api.LogStage{Name: stopStage}, message, attrs...)
		return
	}
	service.requests.log("service", "INFO", message, attrs...)
}

func unfinished(done <-chan struct{}) bool {
	if done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

// enterLaunchStep 在生成服务仍在启动时进入启动步骤 name 并推送状态，停止开始后不再改动步骤
func (service *trackedService) enterLaunchStep(name string) {
	service.lifecycleMu.Lock()
	launching := service.state.Load() == serviceLaunching
	if launching {
		service.storeStep(name)
	}
	service.lifecycleMu.Unlock()
	if launching {
		service.publishStatus()
	}
}

// SetRequestPolicy 替换之后的请求使用的模型别名与换号次数上限
func (service *trackedService) SetRequestPolicy(mapping []config.ModelAlias, maxAccountSwitches int) {
	service.modelMapping.Store(&mapping)
	service.maxAccountSwitches.Store(int64(maxAccountSwitches))
}

// SetModelGroups 替换之后的请求使用的模型组
func (service *trackedService) SetModelGroups(groups []config.ModelGroup) {
	service.modelGroups.Store(&groups)
}

func (service *trackedService) groups() []config.ModelGroup {
	if groups := service.modelGroups.Load(); groups != nil {
		return *groups
	}
	return nil
}

// resolveModelAlias 解析 MODEL_MAPPING（去除 models/、末尾 [1m] 与思考后缀），命中时返回映射目标与 true
// 别名带思考后缀时该后缀替换目标自带的后缀
func (service *trackedService) resolveModelAlias(name string) (string, bool) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(name), "models/")
	for _, alias := range service.aliases() {
		if alias.Alias == trimmed {
			return alias.Model, true
		}
	}
	if base, marked := aistudio.CutOneMillionContext(trimmed); marked {
		return service.resolveModelAlias(base)
	}
	open := strings.LastIndex(trimmed, "(")
	if open > 0 && strings.HasSuffix(trimmed, ")") {
		base := strings.TrimSpace(trimmed[:open])
		for _, alias := range service.aliases() {
			if alias.Alias == base {
				target, _, _ := aistudio.ApplyModelSuffix(alias.Model, aistudio.GenerationConfig{})
				return target + trimmed[open:], true
			}
		}
	}
	return "", false
}

// modelGroupModels 返回模型组对应的组名、有序模型列表与思考后缀；非模型组或与 MODEL_MAPPING 重名时返回 ok=false
// 优先级与目录一致：MODEL_MAPPING 优先于 MODEL_GROUPS
func (service *trackedService) modelGroupModels(name string) (groupName string, models []string, suffix string, ok bool) {
	if _, aliased := service.resolveModelAlias(name); aliased {
		return "", nil, "", false
	}
	name = strings.TrimSpace(name)
	trimmed := strings.TrimPrefix(name, "models/")
	for _, group := range service.groups() {
		if group.Name == trimmed {
			return group.Name, slices.Clone(group.Models), "", true
		}
	}
	if base, marked := aistudio.CutOneMillionContext(trimmed); marked {
		return service.modelGroupModels(base)
	}
	open := strings.LastIndex(trimmed, "(")
	if open > 0 && strings.HasSuffix(trimmed, ")") {
		base := strings.TrimSpace(trimmed[:open])
		for _, group := range service.groups() {
			if group.Name == base {
				return group.Name, slices.Clone(group.Models), trimmed[open:], true
			}
		}
	}
	return "", nil, "", false
}

// SetSwitchPolicy 替换之后的请求使用的最短换号间隔与额度失败换号上限
func (service *trackedService) SetSwitchPolicy(interval time.Duration, maxQuotaSwitches int, quotaLimited bool) {
	service.accountSwitchInterval.Store(int64(max(interval, 0)))
	if !quotaLimited {
		service.quotaSwitchLimit.Store(0)
		return
	}
	service.quotaSwitchLimit.Store(int64(max(maxQuotaSwitches, 0)) + 1)
}

// SetHighDemandSwitchLimit 替换之后的请求在上游返回 503 后的换号上限，separate 为 false 时与其他失败共用 MAX_ACCOUNT_SWITCHES
func (service *trackedService) SetHighDemandSwitchLimit(limit int, separate bool) {
	if !separate {
		service.highDemandSwitchLimit.Store(0)
		return
	}
	service.highDemandSwitchLimit.Store(int64(max(limit, 0)) + 1)
}

// ApplyHotConfig 热应用生成服务设置使其作用于后续请求，不影响进行中的请求
func (service *trackedService) ApplyHotConfig(cfg config.Config) {
	if service.pooled != nil {
		service.pooled.SetRequestOptions(aistudio.RequestOptions{
			BuildNativeNonstream:   cfg.BuildNativeNonstream,
			BuildChatProtocol:      cfg.BuildChatProtocol,
			YouTubeLinks:           cfg.YouTubeLinks,
			YouTubeLinksAgentic:    cfg.YouTubeLinksProcessing == config.YouTubeLinksProcessingAgentic,
			DiscoverHiddenModels:   cfg.DiscoverHiddenModels,
			StripThoughtSignatures: cfg.StripThoughtSignatures,
			ContinuationRewrite:    cfg.ContinuationRewrite,
			ContinuationPrompt:     cfg.ContinuationPrompt,
			ContinuationStep:       int64(cfg.OutputContinuationStep),
			FileSharing:            cfg.FileSharing,
			FileSharingUploads:     cfg.FileSharingUploads,
			FileSharingVideos:      cfg.FileSharingVideos,
		})
	}
	service.buildNativeNonstream.Store(cfg.BuildNativeNonstream)
	service.continuationStep.Store(int64(cfg.OutputContinuationStep))
	if groups, err := config.ParseModelGroups(cfg.ModelGroups); err == nil {
		service.SetModelGroups(groups)
	}
	if cfg.RequestTimeout > 0 {
		service.timeout.Store(int64(cfg.RequestTimeout))
	}
	service.visibility.Store(modelVisibilityOf(cfg))
	service.pool.SetGenerateContentAccounts(config.AccountList(cfg.GenerateContentAccounts))
	if cfg.BuildChatModels {
		service.pool.SetBuildChatAccounts(config.AccountList(cfg.BuildChatAccounts))
	} else {
		service.pool.SetBuildChatAccounts(nil)
	}
	if cfg.InitTimeout > 0 {
		if service.workers != nil {
			service.workers.SetInitTimeout(cfg.InitTimeout)
		}
		if service.protected != nil {
			service.protected.SetSetupTimeout(cfg.InitTimeout)
		}
	}
	if service.workers != nil && service.workers.camoufox != "" {
		hotCfg := cfg
		hotCfg.WAABackend = config.WAABackendCamoufox
		headed, sharedBrowser, noDisplayFallback := effectiveCamoufoxOptions(hotCfg, camoufoxHasDisplay())
		changed := service.workers.SetCamoufoxOptions(headed, sharedBrowser)
		if service.refresher != nil {
			service.refresher.SetCamoufoxHeaded(headed)
		}
		if changed && noDisplayFallback {
			service.requests.log("service", "WARN", "当前环境没有图形界面，Camoufox 有头模式不可用，改按无头模式运行")
		}
	}
	hedgeAuto, hedgeAfter, _ := config.ParseFirstEventHedge(cfg.FirstEventHedge)
	firstEventTimeout, _ := config.ParseFirstEventTimeout(cfg.FirstEventTimeout)
	service.firstEventPolicy.Store(&firstEventPolicy{
		hedgeAuto:         hedgeAuto,
		hedgeAfter:        hedgeAfter,
		hedgeModels:       config.ModelList(cfg.FirstEventHedgeModels),
		firstEventTimeout: firstEventTimeout,
	})
	mapping, _ := config.ParseModelMapping(cfg.ModelMapping)
	service.SetRequestPolicy(mapping, cfg.MaxAccountSwitches)
	switchInterval, _ := config.ParseAccountSwitchInterval(cfg.AccountSwitchInterval)
	quotaLimit, quotaLimited, _ := config.ParseMaxQuotaSwitches(cfg.MaxQuotaSwitches)
	service.SetSwitchPolicy(switchInterval, quotaLimit, quotaLimited)
	highDemandLimit, highDemandSeparate, _ := config.ParseMaxHighDemandSwitches(cfg.MaxHighDemandSwitches)
	service.SetHighDemandSwitchLimit(highDemandLimit, highDemandSeparate)
}

func (service *trackedService) currentFirstEventPolicy() firstEventPolicy {
	if policy := service.firstEventPolicy.Load(); policy != nil {
		return *policy
	}
	return firstEventPolicy{}
}

func (service *trackedService) requestTimeout() time.Duration {
	return time.Duration(service.timeout.Load())
}

func (service *trackedService) switchInterval() time.Duration {
	return time.Duration(service.accountSwitchInterval.Load())
}

func (service *trackedService) currentCamoufoxProxy() string {
	if service.sharedGlobalProxy != nil {
		if proxy := service.sharedGlobalProxy.Load(); proxy != nil {
			return *proxy
		}
	}
	return ""
}

// setSharedGlobalProxy 同步更新生成服务内部各传输、续签器与 Worker 管理器持有的默认出口代理
func (service *trackedService) setSharedGlobalProxy(proxy string) error {
	if service.transport != nil {
		if err := service.transport.SetGlobalProxy(proxy); err != nil {
			return err
		}
	}
	if service.sharedGlobalProxy != nil {
		copyProxy := proxy
		service.sharedGlobalProxy.Store(&copyProxy)
	}
	if service.workers != nil {
		service.workers.SetGlobalProxy(proxy)
	}
	if service.refresher != nil {
		service.refresher.SetGlobalProxy(proxy)
	}
	return nil
}

// applyUpstreamChannels 热替换上游通道，必要时在后台为缺失 Build 目录的账户补拉 Build 目录
func (service *trackedService) applyUpstreamChannels(channels []string) {
	if service.pool == nil {
		return
	}
	wasBuild := service.pool.BuildEnabled()
	service.pool.SetUpstreamChannels(upstreamChannels(channels))
	if service.catalog != nil {
		service.modelSyncMu.Lock()
		service.applyCachedModelCatalog()
		service.modelSyncMu.Unlock()
	}
	if wasBuild || !service.pool.BuildEnabled() || service.pooled == nil {
		return
	}
	missing := service.pool.AccountsMissingBuildCatalog()
	if len(missing) == 0 {
		return
	}
	service.lifecycleMu.Lock()
	dataCtx := service.dataContext
	running := service.state.Load() == serviceRunning && dataCtx != nil && dataCtx.Err() == nil
	service.lifecycleMu.Unlock()
	if !running {
		return
	}
	go func() {
		updated := false
		for _, accountID := range missing {
			if dataCtx.Err() != nil {
				return
			}
			reqCtx, cancel := service.lifecycleRequestContext(dataCtx)
			ok, err := service.pooled.RefreshBuildCatalog(reqCtx, accountID)
			cancel()
			if err != nil {
				if dataCtx.Err() == nil {
					service.requests.log(accountID, "WARN", "Build 模型目录同步失败", "error", err)
				}
				continue
			}
			if ok {
				updated = true
			}
		}
		if updated && dataCtx.Err() == nil {
			service.modelSyncMu.Lock()
			service.applyCachedModelCatalog()
			service.modelSyncMu.Unlock()
			service.publishModelAccess()
		}
	}()
}

func (service *trackedService) isDiscoverHiddenModels() bool {
	return service.discoverHiddenModels.Load()
}

// applyDiscoverHiddenModels 热切换官网隐藏模型探测：关闭时立即从目录剥离并持久化，开启时在运行中后台增量探测
func (service *trackedService) applyDiscoverHiddenModels(enabled bool) {
	if service.discoverHiddenModels.Swap(enabled) == enabled {
		return
	}
	if !enabled {
		if service.pooled != nil && service.pooled.ClearHiddenModels() > 0 {
			service.modelSyncMu.Lock()
			service.applyCachedModelCatalog()
			service.modelSyncMu.Unlock()
		}
		service.publishModelAccess()
		return
	}
	service.lifecycleMu.Lock()
	dataCtx := service.dataContext
	running := service.state.Load() == serviceRunning && dataCtx != nil && dataCtx.Err() == nil
	service.lifecycleMu.Unlock()
	if !running || service.catalog == nil {
		return
	}
	accounts := service.modelCatalogAccountIDs()
	if len(accounts) == 0 {
		return
	}
	go func() {
		for result := range service.refreshAccountModelCatalogs(dataCtx, accounts, false) {
			if dataCtx.Err() != nil {
				return
			}
			if !result.skipped && result.err == nil && len(result.models) > 0 {
				service.modelSyncMu.Lock()
				service.applyCachedModelCatalog()
				service.modelSyncMu.Unlock()
				service.publishModelAccess()
			}
		}
	}()
}

func (service *trackedService) ApplyChannelsAndHidden(cfg config.Config) {
	service.applyUpstreamChannels(cfg.UpstreamChannels)
	service.applyDiscoverHiddenModels(cfg.DiscoverHiddenModels)
}

// waitSwitchInterval 等满从 lastFailureAt 算起的最短换号间隔，等待期间 ctx 取消则立即返回
func (service *trackedService) waitSwitchInterval(ctx context.Context, requestID string, lastFailureAt time.Time) error {
	interval := service.switchInterval()
	if interval <= 0 || lastFailureAt.IsZero() {
		return nil
	}
	remaining := interval - time.Since(lastFailureAt)
	if remaining <= 0 {
		return nil
	}
	if requestID != "" && service.requests != nil {
		service.requests.logRequestProgress(requestID, "request", "INFO", "等待换号间隔", "wait", remaining.Round(time.Millisecond))
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (service *trackedService) aliases() []config.ModelAlias {
	if mapping := service.modelMapping.Load(); mapping != nil {
		return *mapping
	}
	return nil
}

// serviceStoppedError 表示生成服务未运行，launching 表示正在启动，camoufox 是 Camoufox 后端正在准备 Camoufox 的进度或准备失败的原因
type serviceStoppedError struct {
	launching bool
	camoufox  error
}

var errServiceTransitioning = errors.New("生成服务正在切换状态")

// 生成服务生命周期状态：STOPPED <-> LAUNCHING -> RUNNING -> STOPPED，状态跃迁受 lifecycleMu 保护
const (
	serviceStopped int32 = iota
	serviceLaunching
	serviceRunning
	modelCatalogRetryInterval        = 30 * time.Second
	modelCatalogRetryMaxRounds       = 10
	accountStateRefreshInterval      = 24 * time.Hour
	missingModelCatalogInterval      = 10 * time.Minute
	missingModelProbeReuse           = time.Minute
	idleResourceReclaimInterval      = 10 * time.Minute
	modelCatalogShutdownTimeout      = 2 * time.Second
	serviceTransitionShutdownTimeout = modelCatalogShutdownTimeout + aistudio.CookieSaveWait + camoufoxnative.CloseTimeout
)

func (e *serviceStoppedError) Error() string {
	switch {
	case e.launching && e.camoufox != nil:
		return "AIStudio2API 生成服务正在启动：" + e.camoufox.Error()
	case e.launching:
		return "AIStudio2API 生成服务正在启动"
	case e.camoufox != nil:
		return "AIStudio2API 生成服务已停止：" + e.camoufox.Error()
	}
	return "AIStudio2API 生成服务已停止：在管理页面点击“启动服务”，或在服务配置中开启“自动启动生成服务”"
}

func (*serviceStoppedError) HTTPStatus() int {
	return http.StatusServiceUnavailable
}

func (e *serviceStoppedError) ErrorCode() string {
	if e.launching {
		return "service_starting"
	}
	return "service_stopped"
}

// RetryAt 在 Camoufox 正在下载且能估计剩余时间时返回预计下载完成的时刻，其余情况返回 now
func (e *serviceStoppedError) RetryAt(now time.Time) time.Time {
	var preparing *camoufoxnative.PreparingError
	if errors.As(e.camoufox, &preparing) {
		return now.Add(preparing.Remaining)
	}
	return now
}

// stoppedError 返回生成服务未运行的错误：Camoufox 后端启动期间带上 Camoufox 的准备进度，停止时带上 Camoufox 准备失败的原因
func (service *trackedService) stoppedError() error {
	err := &serviceStoppedError{launching: service.state.Load() == serviceLaunching}
	if service.camoufoxWait == nil {
		return err
	}
	_, camoufox := camoufoxnative.ReadyPath()
	var preparing *camoufoxnative.PreparingError
	if err.launching || camoufox != nil && !errors.As(camoufox, &preparing) {
		err.camoufox = camoufox
	}
	return err
}

// prepareCamoufox 在 Camoufox 后端有启用的账户时等 Camoufox 就绪，需要下载时先关闭 camoufoxWait 放行等待启动的公开请求
func (service *trackedService) prepareCamoufox(ctx context.Context) error {
	if service.camoufoxWait == nil {
		return nil
	}
	if len(service.pool.EnabledAccounts()) == 0 {
		return nil
	}
	if camoufoxnative.PreparationState().Ready {
		_, err := camoufoxnative.Prepare(ctx, service.currentCamoufoxProxy())
		return err
	}
	select {
	case <-service.camoufoxWait:
	default:
		close(service.camoufoxWait)
	}
	startedAt := time.Now()
	service.enterLaunchStep("wait_camoufox")
	service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动"}, "等待 Camoufox 下载")
	if _, err := camoufoxnative.Prepare(ctx, service.currentCamoufoxProxy()); err != nil {
		return err
	}
	service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动"}, "Camoufox 已就绪", "duration", time.Since(startedAt))
	return nil
}

// Running 返回公开生成服务是否接受请求
func (service *trackedService) Running() bool {
	return service.state.Load() == serviceRunning
}

// State 返回生成服务生命周期状态
func (service *trackedService) State() string {
	switch service.state.Load() {
	case serviceLaunching:
		return "LAUNCHING"
	case serviceRunning:
		return "RUNNING"
	default:
		return "STOPPED"
	}
}

// Start 启动公开生成服务并返回初始目录与本次是否新启动
// 已运行时直接返回当前目录；正在启动或清理未结束时返回 errServiceTransitioning
func (service *trackedService) Start(ctx context.Context, launching func()) ([]aistudio.Model, bool, error) {
	service.lifecycleMu.Lock()
	if service.state.Load() == serviceRunning {
		service.lifecycleMu.Unlock()
		return service.modelSnapshot(), false, nil
	}
	if service.state.Load() == serviceLaunching || service.transitionDone != nil {
		service.lifecycleMu.Unlock()
		return service.modelSnapshot(), false, errServiceTransitioning
	}
	dataContext, dataCancel := context.WithCancel(service.lifecycle)
	transitionDone := make(chan struct{})
	service.dataContext = dataContext
	service.dataCancel = dataCancel
	service.transitionDone = transitionDone
	service.transitionErr = nil
	service.transitionTimedOut = false
	service.state.Store(serviceLaunching)
	service.lifecycleMu.Unlock()
	service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动"}, "开始启动生成服务", "accounts", len(service.pool.EnabledAccounts()))
	stopCaller := context.AfterFunc(ctx, dataCancel)
	service.replaceModelSnapshot(service.catalog.CachedModels())
	launching()
	service.probeProxyPool(dataContext)
	if err := service.prepareCamoufox(dataContext); err != nil {
		stopCaller()
		return nil, false, service.finishLaunch(transitionDone, dataCancel, nil, err)
	}
	models := service.modelSnapshot()
	cached := len(models) > 0
	var catalogSynced, catalogDone <-chan struct{}
	if cached {
		service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动", Step: 1, Steps: 2}, "准备模型目录", "cached_models", len(models))
	} else {
		service.enterLaunchStep("wait_catalog")
		service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动", Step: 1, Steps: 2}, "等待首个账户读取模型目录")
		var catalogReady <-chan error
		catalogReady, catalogSynced, catalogDone = service.startLaunchCatalogRefresh(dataContext)
		select {
		case <-dataContext.Done():
			stopCaller()
			return nil, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, dataContext.Err())
		case err := <-catalogReady:
			if err != nil {
				stopCaller()
				return nil, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, err)
			}
		}
		models = service.modelSnapshot()
		if len(models) == 0 {
			stopCaller()
			return nil, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, aistudio.ErrNoEligibleAccount)
		}
	}
	service.enterLaunchStep("start_prewarm")
	service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动", Step: 2, Steps: 2}, "预热 WAA Worker",
		"models", len(models), "target_workers", service.workers.PrewarmTarget())
	if !stopCaller() {
		return nil, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, ctx.Err())
	}
	var round chan struct{}
	if cached {
		round = service.beginCatalogRound()
	}
	firstWarm := service.startPrewarm(dataContext)
	models, err := service.finishModelLaunch(dataContext, transitionDone)
	if err != nil {
		if round != nil {
			service.endCatalogRound(round)
		}
		return models, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, err)
	}
	service.publishStatus()
	go service.warmAfterLaunch(dataContext, firstWarm, round, catalogSynced)
	return models, true, nil
}

// warmAfterLaunch 在服务进入运行态后跟进首个预热 Worker 的结果
// - 以缓存目录启动时，round 为提前登记的一轮目录读取，待首个 Worker 有结果后启动实际同步
// - 若预热在首轮目录同步完成前失败，待目录同步完成或换用新的系统代理后补预热一次，仍失败则记入告警日志
func (service *trackedService) warmAfterLaunch(dataContext context.Context, firstWarm <-chan error, round chan struct{}, catalogSynced <-chan struct{}) {
	synced, warmErr := waitFirstWarm(dataContext, firstWarm, catalogSynced)
	if round != nil {
		if dataContext.Err() != nil {
			service.endCatalogRound(round)
			return
		}
		_, catalogSynced, _ = service.startLaunchCatalogRefresh(dataContext)
	}
	if warmErr != nil && !synced && dataContext.Err() == nil {
		watched, stopped := service.watchSystemProxy(dataContext)
		select {
		case <-watched.Done():
		case <-catalogSynced:
		}
		stopped()
		if dataContext.Err() == nil {
			_, warmErr = waitFirstWarm(dataContext, service.startPrewarm(dataContext), catalogSynced)
		}
	}
	if warmErr != nil && dataContext.Err() == nil {
		service.requests.log("service", "WARN", "WAA Worker 预热失败", "error", warmErr)
		service.retryPrewarm(dataContext, warmErr)
	}
	// 只有一个账户时没有其他账户的页面可用，SpiderMonkey 就绪后即备好第二页
	if accounts := service.pool.EnabledAccounts(); len(accounts) == 1 && service.workers.camoufox == "" {
		service.pool.PreparePage(accounts[0], "", 2)
	}
}

// prewarmRetryLimit 是启动时网络不通后重试预热与自动启动的最长间隔
const prewarmRetryLimit = 30 * time.Second

// networkCheckInterval 是启动时网络不通后检查网络的间隔
const networkCheckInterval = 5 * time.Second

// systemProxyInterval 是启动预热期间读取系统代理的间隔
const systemProxyInterval = time.Second

// watchSystemProxy 返回在系统代理出现或更换、换用新出口后取消的 context，换用时一并取消还在旧出口上启动的 Worker；stopped 结束观察并返回是否换过出口，每次观察都须调用
func (service *trackedService) watchSystemProxy(ctx context.Context) (watched context.Context, stopped func() bool) {
	watched, cancel := context.WithCancel(ctx)
	stop, switched := make(chan struct{}), make(chan bool, 1)
	go func() {
		ticker := time.NewTicker(systemProxyInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				switched <- false
				return
			case <-ticker.C:
			}
			if service.refreshSystemProxy() {
				service.workers.cancelBackgroundStartups()
				cancel()
				switched <- true
				return
			}
		}
	}()
	return watched, func() bool {
		close(stop)
		return <-switched
	}
}

// startPrewarm 开始一轮预热并返回接收首个结果的通道；首个结果之前系统代理出现或更换时放弃这一轮，以新出口重来
func (service *trackedService) startPrewarm(ctx context.Context) <-chan error {
	watched, stopped := service.watchSystemProxy(ctx)
	round := service.workers.StartPrewarm(watched)
	first := make(chan error, 1)
	go func() {
		defer close(first)
		for {
			err := <-round
			if !stopped() || ctx.Err() != nil {
				first <- err
				return
			}
			service.workers.waitPrewarm()
			watched, stopped = service.watchSystemProxy(ctx)
			round = service.workers.StartPrewarm(watched)
		}
	}()
	return first
}

// retryPrewarm 在预热因网络不通失败后定时检查网络，连通或换用新的系统代理后重新预热，直到有 Worker 就绪或失败与网络无关
// 网络连通而预热仍因网络失败时间隔倍增，最长 prewarmRetryLimit
func (service *trackedService) retryPrewarm(ctx context.Context, err error) {
	for delay := networkCheckInterval; err != nil && (proxyNetworkError(ctx, err) || errors.Is(err, errPrewarmRunning)); delay = min(2*delay, prewarmRetryLimit) {
		for wait := delay; ; wait = networkCheckInterval {
			watched, stopped := service.watchSystemProxy(ctx)
			reachable := waitScheduling(watched, nil, wait) == nil && service.networkReachable(watched)
			if stopped() || reachable {
				break
			}
			if ctx.Err() != nil {
				return
			}
		}
		err = <-service.startPrewarm(ctx)
	}
}

// startLaunchCatalogRefresh 开始本次启动的模型目录同步，并记录其结束信号供停止服务时等待
func (service *trackedService) startLaunchCatalogRefresh(dataContext context.Context) (<-chan error, <-chan struct{}, <-chan struct{}) {
	ready, synced, done := service.startModelCatalogRefresh(dataContext)
	service.lifecycleMu.Lock()
	if service.dataContext == dataContext {
		service.modelRefreshDone = done
	}
	service.lifecycleMu.Unlock()
	return ready, synced, done
}

// waitFirstWarm 等待一轮预热 firstWarm 给出首个 Worker 的结果，同时返回结束时首轮目录同步是否已完成
func waitFirstWarm(ctx context.Context, firstWarm <-chan error, catalogSynced <-chan struct{}) (bool, error) {
	var warmErr error
	select {
	case <-ctx.Done():
		return true, ctx.Err()
	case warmErr = <-firstWarm:
	}
	select {
	case <-catalogSynced:
		return true, warmErr
	default:
		return false, warmErr
	}
}

// finishModelLaunch 持 modelSyncMu -> modelChangeMu -> lifecycleMu 核对启动期目录无新变更后原子切入 RUNNING
func (service *trackedService) finishModelLaunch(
	dataContext context.Context,
	transitionDone chan struct{},
) ([]aistudio.Model, error) {
	service.modelSyncMu.Lock()
	defer service.modelSyncMu.Unlock()
	for {
		modelRevision := service.currentModelRevision()
		models := service.catalog.CachedModels()
		service.replaceModelSnapshot(models)
		if len(models) == 0 {
			return models, aistudio.ErrNoEligibleAccount
		}
		service.modelChangeMu.Lock()
		if service.modelRevision != modelRevision {
			service.modelChangeMu.Unlock()
			continue
		}
		service.lifecycleMu.Lock()
		if service.transitionDone != transitionDone || service.state.Load() != serviceLaunching || dataContext.Err() != nil {
			launchErr := dataContext.Err()
			if launchErr == nil {
				launchErr = context.Canceled
			}
			service.lifecycleMu.Unlock()
			service.modelChangeMu.Unlock()
			return service.modelSnapshot(), launchErr
		}
		service.modelApplied = modelRevision
		service.state.Store(serviceRunning)
		service.storeStep("")
		service.transitionDone = nil
		close(transitionDone)
		service.lifecycleMu.Unlock()
		service.modelChangeMu.Unlock()
		return service.modelSnapshot(), nil
	}
}

func (service *trackedService) finishLaunch(
	transitionDone chan struct{},
	dataCancel context.CancelFunc,
	modelRefreshDone <-chan struct{},
	launchErr error,
) error {
	dataCancel()
	return errors.Join(launchErr, service.cleanup(transitionDone, modelRefreshDone))
}

// cleanup 等待目录同步与短冷却刷新结束并关闭全部 Worker，随后切回 STOPPED 并关闭 transitionDone
// 由 Stop 触发且未超时返回时，各阶段日志归入 stopStage
func (service *trackedService) cleanup(transitionDone chan struct{}, modelRefreshDone <-chan struct{}) error {
	service.lifecycleMu.Lock()
	stopping := service.state.Load() == serviceStopped && !service.transitionTimedOut
	service.lifecycleMu.Unlock()
	if unfinished(modelRefreshDone) {
		service.enterStopStep(stopping, "wait_catalog_stop", "等待模型目录同步停止")
	}
	refreshErr := waitServiceTransition(modelRefreshDone, modelCatalogShutdownTimeout, "模型目录刷新停止")
	service.shortQuotaRefreshes.Wait()
	service.lifecycleMu.Lock()
	if service.transitionDone == transitionDone {
		service.transitionErr = refreshErr
	}
	service.lifecycleMu.Unlock()
	service.enterStopStep(stopping, "close_workers", "关闭 WAA Worker", "workers", len(service.workers.WarmAccountIDs()))
	service.workers.waitPrewarm()
	resetErr := service.workers.ResetAll()
	service.lifecycleMu.Lock()
	if service.transitionDone == transitionDone {
		service.state.Store(serviceStopped)
		service.storeStep("")
		service.dataContext = nil
		service.dataCancel = nil
		service.modelRefreshDone = nil
		service.transitionErr = errors.Join(refreshErr, resetErr)
		service.transitionDone = nil
		close(transitionDone)
	}
	service.lifecycleMu.Unlock()
	service.publishStatus()
	return errors.Join(refreshErr, resetErr)
}

func waitServiceTransition(done <-chan struct{}, timeout time.Duration, operation string) error {
	if done == nil {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return fmt.Errorf("%s超时", operation)
	}
}

func (service *trackedService) markModelAccessVerifiedAsync(
	accountID string,
	accountLabel string,
	modelID string,
	accessGeneration uint64,
	checkedAt time.Time,
) {
	go func() {
		changed, err := service.pool.MarkModelAccessVerifiedIfGeneration(
			accountID, modelID, accessGeneration, checkedAt,
		)
		if err != nil {
			service.requests.log(accountLabel, "ERROR", "模型资格保存失败", "model", modelID, "error", err)
			return
		}
		if changed {
			service.publishModelAccess()
		}
	}()
}

// Stop 停止公开生成服务、取消在途请求并等待后台清理（超时上限 serviceTransitionShutdownTimeout）
// 返回调用前服务是否非 STOPPED；若上次停止曾超时，下次 Stop 会取回残留清理错误
func (service *trackedService) Stop() (bool, error) {
	service.lifecycleMu.Lock()
	state := service.state.Load()
	if state == serviceStopped {
		done := service.transitionDone
		if done == nil && service.transitionTimedOut {
			cleanupErr := service.transitionErr
			service.transitionErr = nil
			service.transitionTimedOut = false
			service.lifecycleMu.Unlock()
			return false, cleanupErr
		}
		service.lifecycleMu.Unlock()
		transitionErr := waitServiceTransition(done, serviceTransitionShutdownTimeout, "生成服务切换停止")
		if done != nil {
			return false, service.finishTransitionWait(transitionErr)
		}
		resetErr := service.workers.ResetAll()
		service.lifecycleMu.Lock()
		service.transitionErr = resetErr
		service.transitionTimedOut = false
		service.lifecycleMu.Unlock()
		return false, resetErr
	}
	dataCancel := service.dataCancel
	if state == serviceLaunching {
		done := service.transitionDone
		service.state.Store(serviceStopped)
		service.storeStep("cancel_requests")
		service.lifecycleMu.Unlock()
		service.publishStatus()
		service.requests.logStage("service", "INFO", api.LogStage{Name: stopStage}, "停止在途请求", "requests", service.requests.count())
		dataCancel()
		transitionErr := waitServiceTransition(done, serviceTransitionShutdownTimeout, "生成服务启动停止")
		service.requests.cancelAll()
		return true, service.finishTransitionWait(transitionErr)
	}
	transitionDone := make(chan struct{})
	service.transitionDone = transitionDone
	service.state.Store(serviceStopped)
	service.storeStep("cancel_requests")
	modelRefreshDone := service.modelRefreshDone
	service.lifecycleMu.Unlock()
	service.publishStatus()
	service.requests.logStage("service", "INFO", api.LogStage{Name: stopStage}, "停止在途请求", "requests", service.requests.count())
	dataCancel()
	go service.finishStop(transitionDone, modelRefreshDone)
	transitionErr := waitServiceTransition(transitionDone, serviceTransitionShutdownTimeout, "生成服务停止")
	return true, service.finishTransitionWait(transitionErr)
}

// finishTransitionWait 在服务切换等待结束后记下是否超时并清除已完成切换的残留错误，返回等待错误与切换清理错误的合并
func (service *trackedService) finishTransitionWait(transitionErr error) error {
	service.lifecycleMu.Lock()
	cleanupErr := service.transitionErr
	if transitionErr == nil {
		service.transitionErr = nil
		service.transitionTimedOut = false
	} else {
		service.transitionTimedOut = true
	}
	service.lifecycleMu.Unlock()
	return errors.Join(transitionErr, cleanupErr)
}

func (service *trackedService) finishStop(transitionDone chan struct{}, modelRefreshDone <-chan struct{}) {
	service.requests.cancelAll()
	_ = service.cleanup(transitionDone, modelRefreshDone)
}

// Models 返回已启用通道可以提供的公开目录，生成服务未运行且目录为空时返回服务停止错误
func (service *trackedService) Models(context.Context) ([]aistudio.Model, error) {
	models := service.modelSnapshot()
	if len(models) == 0 && service.state.Load() != serviceRunning {
		return nil, service.stoppedError()
	}
	return service.withAliases(service.visibleModels(service.pool.PublicModels(models))), nil
}

// withAliases 把 MODEL_MAPPING 中目标在目录内的别名加入公开目录，字段取自目标模型，与目录 ID 同名的别名替换该条目，同名别名以先写的为准
func (service *trackedService) withAliases(models []aistudio.Model) []aistudio.Model {
	index := make(map[string]int, len(models))
	for i, model := range models {
		index[model.ID] = i
	}
	targets := slices.Clone(models)
	done := make(map[string]bool)
	for _, alias := range service.aliases() {
		if done[alias.Alias] {
			continue
		}
		done[alias.Alias] = true
		target, _, _ := aistudio.ApplyModelSuffix(alias.Model, aistudio.GenerationConfig{})
		model, ok := api.LookupPublicModel(targets, target)
		if !ok {
			continue
		}
		model.ID = alias.Alias
		if i, ok := index[alias.Alias]; ok {
			models[i] = model
			continue
		}
		index[alias.Alias] = len(models)
		models = append(models, model)
	}
	for _, group := range service.groups() {
		if done[group.Name] {
			continue
		}
		var template aistudio.Model
		found := false
		hasGenerate, hasCount := false, false
		for _, member := range group.Models {
			if service.modelUnavailable(member) != nil {
				continue
			}
			model, ok := api.LookupPublicModel(targets, member)
			if !ok {
				continue
			}
			if !found {
				template = model
				found = true
			}
			if slices.Contains(model.Methods, "generateContent") {
				hasGenerate = true
			}
			if slices.Contains(model.Methods, "countTokens") {
				hasCount = true
			}
		}
		if !found || (!hasGenerate && !hasCount) {
			continue
		}
		var methods []string
		if hasGenerate {
			methods = append(methods, "generateContent")
		}
		if hasCount {
			methods = append(methods, "countTokens")
		}
		template.Methods = methods
		done[group.Name] = true
		template.ID = group.Name
		if i, ok := index[group.Name]; ok {
			models[i] = template
			continue
		}
		index[group.Name] = len(models)
		models = append(models, template)
	}
	return models
}

// mappedModel 返回 MODEL_MAPPING 中别名映射到的模型名，别名带思考后缀时该后缀替换目标自带的后缀，不是别名时原样返回；完整名称不是别名时去掉末尾的 [1m] 再映射
func (service *trackedService) mappedModel(name string) string {
	if target, ok := service.resolveModelAlias(name); ok {
		return target
	}
	base, _ := aistudio.CutOneMillionContext(strings.TrimSpace(name))
	return base
}

// catalogModels 返回管理页使用的完整目录与各模型可用通道
func (service *trackedService) catalogModels() []aistudio.Model {
	return service.pool.CatalogModels(service.modelSnapshot())
}

func (service *trackedService) modelSnapshot() []aistudio.Model {
	service.modelsMu.RLock()
	models := append([]aistudio.Model{}, service.models...)
	service.modelsMu.RUnlock()
	return models
}

func (service *trackedService) publishModelAccess() {
	if service.lifecycle.Err() != nil {
		return
	}
	service.requests.publishAccounts(service.pool, service.store)
	service.requests.publish(api.AdminEvent{Type: "models", Data: map[string]any{"models": service.catalogModels()}})
}

type accountModelRefreshResult struct {
	accountID string
	models    []aistudio.Model
	err       error
	skipped   bool
}

// startModelCatalogRefresh 刷新目录缓存缺失或已满 accountStateRefreshInterval 的账户目录并持续处理失败目录
func (service *trackedService) startModelCatalogRefresh(ctx context.Context) (<-chan error, <-chan struct{}, <-chan struct{}) {
	ready := make(chan error, 1)
	synced := make(chan struct{})
	done := make(chan struct{})
	accountIDs := service.modelCatalogAccountIDs()
	cached := len(accountIDs)
	accountIDs = service.staleCatalogAccountIDs(accountIDs)
	cached -= len(accountIDs)
	round := service.beginCatalogRound()
	go func() {
		defer close(done)
		startedAt := time.Now()
		firstReady := false
		synchronized := 0
		refreshed := 0
		var failures aistudio.GroupedErrors
		authRequiredBefore := service.authRequiredAccountIDs()
		for result := range service.refreshAccountModelCatalogs(ctx, accountIDs, false) {
			if result.err != nil {
				failures.Add(result.accountID, result.err)
				continue
			}
			synchronized++
			if len(result.models) == 0 {
				continue
			}
			refreshed++
			if ctx.Err() == nil {
				service.applyCachedModelCatalog()
				service.publishModelAccess()
			}
			if !firstReady && ctx.Err() == nil {
				ready <- nil
				firstReady = true
			}
		}
		if !firstReady {
			launchErr := ctx.Err()
			if launchErr == nil && len(failures) > 0 {
				launchErr = failures.Join(aistudio.AccountError)
			}
			if launchErr == nil {
				launchErr = aistudio.ErrNoEligibleAccount
			}
			ready <- launchErr
		}
		close(ready)
		close(synced)
		service.endCatalogRound(round)
		if ctx.Err() != nil {
			return
		}
		if !maps.Equal(service.authRequiredAccountIDs(), authRequiredBefore) {
			service.publishModelAccess()
		}
		service.requests.log("service", "INFO", "模型目录后台同步完成",
			"cached_accounts", cached, "synced_accounts", synchronized, "nonempty_accounts", refreshed,
			"models", len(service.modelSnapshot()), "retry_accounts", service.pendingModelRetryCount(), "duration", time.Since(startedAt))
		service.retryModelCatalogs(ctx, startedAt)
	}()
	return ready, synced, done
}

// modelCatalogAccountIDs 返回读取目录的就绪、正忙与冷却中的启用账户，权益高的在前，同权益按 ID 排列
func (service *trackedService) modelCatalogAccountIDs() []string {
	statuses := service.pool.Status()
	accountIDs := make([]string, 0, len(statuses))
	for _, status := range statuses {
		if status.Enabled && (status.State == aistudio.AccountReady || status.State == aistudio.AccountBusy || status.State == aistudio.AccountCooldown) {
			accountIDs = append(accountIDs, status.ID)
		}
	}
	sort.Strings(accountIDs)
	return service.pool.ByBenefitTier(accountIDs)
}

// staleCatalogAccountIDs 筛出 accountIDs 中需要重新读取目录的账户
// 包括无目录缓存、上次同步已满 accountStateRefreshInterval，或与隐藏模型探测开关不一致者
func (service *trackedService) staleCatalogAccountIDs(accountIDs []string) []string {
	now := time.Now()
	fresh := make(map[string]bool)
	discoverHidden := service.isDiscoverHiddenModels()
	for _, status := range service.pool.Status() {
		fresh[status.ID] = len(status.Models) > 0 && now.Sub(status.CatalogSyncedAt) < accountStateRefreshInterval &&
			status.HiddenDiscovered == discoverHidden && (discoverHidden || status.HiddenModels == 0)
	}
	return slices.DeleteFunc(accountIDs, func(accountID string) bool { return fresh[accountID] })
}

// refreshAccountModelCatalogs 同步账户目录并按完成顺序发出结果：还没有目录的账户并发载入页面，已有目录的账户逐个载入
func (service *trackedService) refreshAccountModelCatalogs(
	ctx context.Context,
	accountIDs []string,
	pendingOnly bool,
) <-chan accountModelRefreshResult {
	results := make(chan accountModelRefreshResult, len(accountIDs))
	refresh := func(accountID string) {
		if pendingOnly && !service.modelRetryPending(accountID) {
			results <- accountModelRefreshResult{accountID: accountID, skipped: true}
			return
		}
		models, err := service.refreshAccountModelCatalog(ctx, accountID, pendingOnly)
		results <- accountModelRefreshResult{accountID: accountID, models: models, err: err}
	}
	catalogued := make(map[string]bool)
	for _, status := range service.pool.Status() {
		catalogued[status.ID] = len(status.Models) > 0
	}
	var refreshes sync.WaitGroup
	var known []string
	for _, accountID := range accountIDs {
		if catalogued[accountID] {
			known = append(known, accountID)
			continue
		}
		refreshes.Go(func() { refresh(accountID) })
	}
	refreshes.Go(func() {
		for _, accountID := range known {
			refresh(accountID)
		}
	})
	go func() {
		refreshes.Wait()
		close(results)
	}()
	return results
}

// refreshAccountModelCatalog 以账户页面响应同步权益与模型目录，reload 为 true 时强制重载页面
// 失败或目录为空时登记稍后重试（出口地区不受支持除外），读到目录后其余待重试账户在下一轮重试
func (service *trackedService) refreshAccountModelCatalog(ctx context.Context, accountID string, reload bool) ([]aistudio.Model, error) {
	requestCtx, cancel := service.lifecycleRequestContext(ctx)
	defer cancel()
	models, err := service.catalog.RefreshAccountModels(requestCtx, accountID, reload)
	if err != nil {
		service.modelRetriesMu.Lock()
		if errors.Is(err, camoufoxnative.ErrRegionNotSupported) {
			delete(service.modelRetries, accountID)
		} else if ctx.Err() == nil {
			service.deferModelRetryLocked(accountID)
		}
		service.modelRetriesMu.Unlock()
		if ctx.Err() == nil {
			service.requests.log(accountID, "WARN", "模型目录同步失败", "error", err)
		}
		return nil, err
	}
	if len(models) > 0 {
		service.settleModelRetry(accountID)
		return models, nil
	}
	service.modelRetriesMu.Lock()
	service.deferModelRetryLocked(accountID)
	service.modelRetriesMu.Unlock()
	if ctx.Err() == nil {
		service.requests.log(accountID, "WARN", "模型目录为空，等待重新同步")
	}
	return models, nil
}

// settleModelRetry 在账户读到非空目录后调用：该账户不再重试，其余待重试账户在下一轮重试
func (service *trackedService) settleModelRetry(accountID string) {
	service.modelRetriesMu.Lock()
	defer service.modelRetriesMu.Unlock()
	delete(service.modelRetries, accountID)
	for pending, retry := range service.modelRetries {
		retry.skip = 0
		service.modelRetries[pending] = retry
	}
}

func (service *trackedService) applyCachedModelCatalog() {
	service.replaceModelSnapshot(service.catalog.CachedModels())
	service.lifecycleMu.Lock()
	state := service.state.Load()
	dataContext := service.dataContext
	running := state == serviceRunning && dataContext != nil && dataContext.Err() == nil
	service.lifecycleMu.Unlock()
	if running {
		service.workers.StartPrewarm(dataContext)
	}
}

func (service *trackedService) SetAPIKeyAccounts(accounts map[string][]string) {
	service.pool.SetAPIKeyAccounts(accounts)
}

// ApplyCapacity 让容量设置作用于后续调度，常驻 Worker 数调高时补足预热
func (service *trackedService) ApplyCapacity(warmTarget int, maxActive int, startupConcurrency int, perAccountConcurrency int) {
	service.pool.SetPerAccountConcurrency(perAccountConcurrency)
	service.workers.SetCapacity(warmTarget, maxActive, startupConcurrency)
	service.lifecycleMu.Lock()
	dataContext := service.dataContext
	running := service.state.Load() == serviceRunning && dataContext != nil && dataContext.Err() == nil
	service.lifecycleMu.Unlock()
	if running && len(service.workers.WarmAccountIDs()) < warmTarget {
		service.workers.StartPrewarm(dataContext)
	}
}

func (service *trackedService) syncAccountModels(ctx context.Context, accountID string) ([]aistudio.Model, error) {
	models, err := service.refreshAccountModelCatalog(ctx, accountID, false)
	service.modelSyncMu.Lock()
	service.applyCachedModelCatalog()
	service.modelSyncMu.Unlock()
	return models, err
}

// verifyAccount 在服务生命周期中同步账户目录并发一次生成请求核对验证状态，刷新目录快照并发布状态
func (service *trackedService) verifyAccount(ctx context.Context, accountID string) error {
	requestCtx, cancel := service.lifecycleRequestContext(ctx)
	defer cancel()
	var err error
	if verifier, ok := service.catalog.(interface {
		VerifyAccount(context.Context, string) error
	}); ok {
		err = verifier.VerifyAccount(requestCtx, accountID)
	} else {
		_, err = service.refreshAccountModelCatalog(requestCtx, accountID, true)
	}
	service.modelSyncMu.Lock()
	service.applyCachedModelCatalog()
	service.modelSyncMu.Unlock()
	service.publishModelAccess()
	return err
}

// retryModelCatalogs 启动 24 小时账户状态巡检、每 30 秒一轮的目录失败重试与 10 分钟到期资源回收
// 到期资源在循环启动时先立即清理一次
func (service *trackedService) retryModelCatalogs(ctx context.Context, startedAt time.Time) {
	var patrol sync.WaitGroup
	defer patrol.Wait()
	patrol.Go(func() { service.patrolAccountStates(ctx, startedAt) })
	service.reclaimExpiredResources(ctx)
	ticker := time.NewTicker(modelCatalogRetryInterval)
	defer ticker.Stop()
	reclaimTicker := time.NewTicker(idleResourceReclaimInterval)
	defer reclaimTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-reclaimTicker.C:
			service.reclaimExpiredResources(ctx)
		case <-ticker.C:
			if !service.retryAccountModelCatalogs(ctx) {
				return
			}
		}
	}
}

// reclaimExpiredResources 删除到期的内联附件、上传文件、生成视频与 Live 续接绑定，失败的留待下一轮
func (service *trackedService) reclaimExpiredResources(ctx context.Context) {
	if err := service.catalog.ReclaimExpiredResources(ctx); err != nil && ctx.Err() == nil {
		service.requests.log("service", "WARN", "到期资源删除失败", "error", err)
	}
}

// patrolAccountStates 自 startedAt 起每 24 小时开始一轮账户状态巡检，请求缺少模型时排定的一轮立即开始，下一轮从最近一轮开始时计时
func (service *trackedService) patrolAccountStates(ctx context.Context, startedAt time.Time) {
	service.catalogRoundMu.Lock()
	service.catalogRoundAt = startedAt
	service.catalogRoundMu.Unlock()
	defer func() {
		service.catalogRoundMu.Lock()
		service.catalogRoundAt = time.Time{}
		select {
		case <-service.catalogRoundWake:
		default:
		}
		service.catalogRoundMu.Unlock()
	}()
	timer := time.NewTimer(time.Until(startedAt.Add(accountStateRefreshInterval)))
	defer timer.Stop()
	for {
		read := ""
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case read = <-service.catalogRoundWake:
		}
		round := time.Now()
		done := service.beginCatalogRound()
		service.catalogRoundMu.Lock()
		service.catalogRoundAt = round
		service.catalogRoundMu.Unlock()
		service.refreshAccountStates(ctx, read)
		service.endCatalogRound(done)
		timer.Reset(time.Until(round.Add(accountStateRefreshInterval)))
	}
}

// catalogModelID 返回请求模型在实时目录中的正式 ID；目录中没有该模型时先等 awaitCatalogModel 再查找
func (service *trackedService) catalogModelID(ctx context.Context, model string) string {
	if service.pool.MissingModel(model) {
		service.awaitCatalogModel(ctx, model)
	}
	return service.pool.CanonicalModelID(model)
}

// missingModelProbe 是为目录中缺少的一个模型名重新读取账户目录的开始时间，done 在读完时关闭
type missingModelProbe struct {
	at   time.Time
	done chan struct{}
}

// awaitCatalogModel 等目录出现 model、账户目录读取结束或等满 REQUEST_TIMEOUT，同一模型名 missingModelCatalogInterval 内只读取一次，missingModelProbeReuse 内已为其他模型名开始的读取直接共用，也算这个模型名的一次
// 约束：读取不随发起请求取消，由 refreshAccountState 的 REQUEST_TIMEOUT 与服务生命周期结束
func (service *trackedService) awaitCatalogModel(ctx context.Context, model string) {
	now := time.Now()
	service.catalogRoundMu.Lock()
	probe, probed := service.missingModelProbes[model]
	switch {
	case probed && now.Sub(probe.at) < missingModelCatalogInterval:
	case now.Sub(service.lastMissingModelProbe.at) < missingModelProbeReuse:
		probe = service.lastMissingModelProbe
		service.missingModelProbes[model] = probe
	default:
		maps.DeleteFunc(service.missingModelProbes, func(_ string, probe missingModelProbe) bool {
			return now.Sub(probe.at) >= missingModelCatalogInterval
		})
		probe = missingModelProbe{at: now, done: make(chan struct{})}
		service.missingModelProbes[model], service.lastMissingModelProbe = probe, probe
		go service.probeMissingModel(context.WithoutCancel(ctx), model, probe.done)
	}
	service.catalogRoundMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, service.requestTimeout())
	defer cancel()
	for {
		changed := service.pool.Changed()
		if !service.pool.MissingModel(model) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-probe.done:
			return
		case <-changed:
		}
	}
}

// probeMissingModel 重新读取一个权益最高的账户的目录后关闭 done，同权益账户中先读有空闲槽位的，都没有时等第一个空闲
// 读到 model 或距上一轮目录读取满 missingModelCatalogInterval 时，让巡检循环在后台为其余账户读一轮
func (service *trackedService) probeMissingModel(ctx context.Context, model string, done chan struct{}) {
	read, busy := "", ""
	for _, accountID := range service.highestTierAccountIDs() {
		refresh, err := service.refreshAccountState(ctx, accountID, false)
		if refresh.Skipped {
			busy = cmp.Or(busy, accountID)
		} else if err == nil {
			read = accountID
			break
		}
	}
	if read == "" && busy != "" {
		if _, err := service.refreshAccountState(ctx, busy, true); err == nil {
			read = busy
		}
	}
	close(done)
	service.catalogRoundMu.Lock()
	stale := !service.catalogRoundAt.IsZero() && time.Since(service.catalogRoundAt) >= missingModelCatalogInterval
	service.catalogRoundMu.Unlock()
	if stale || !service.pool.MissingModel(model) {
		select {
		case service.catalogRoundWake <- read:
		default:
		}
	}
}

// highestTierAccountIDs 返回可读取目录的账户中权益最高的一档
func (service *trackedService) highestTierAccountIDs() []string {
	tiers := make(map[string]string)
	for _, status := range service.pool.Status() {
		tiers[status.ID] = status.BenefitTier
	}
	accountIDs := service.modelCatalogAccountIDs()
	return slices.DeleteFunc(accountIDs, func(accountID string) bool { return tiers[accountID] != tiers[accountIDs[0]] })
}

// awaitCatalogSync 在进行中的一轮目录读取还有启用账户没有目录时，等到账户池变化或这一轮结束并返回 true；没有这样的一轮或 ctx 结束时返回 false
func (service *trackedService) awaitCatalogSync(ctx context.Context) bool {
	changed := service.pool.Changed()
	service.catalogRoundMu.Lock()
	done := service.catalogRoundDone
	service.catalogRoundMu.Unlock()
	if done == nil || !slices.ContainsFunc(service.pool.Status(), func(status aistudio.AccountStatus) bool {
		return status.Enabled && len(status.Models) == 0
	}) {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-done:
	case <-changed:
	}
	return true
}

// beginCatalogRound 登记一轮进行中的目录读取，返回这一轮结束时由 endCatalogRound 关闭的通道
func (service *trackedService) beginCatalogRound() chan struct{} {
	service.catalogRoundMu.Lock()
	defer service.catalogRoundMu.Unlock()
	service.catalogRoundDone = make(chan struct{})
	return service.catalogRoundDone
}

// endCatalogRound 结束 done 对应的一轮目录读取并关闭通道以放行等待请求
func (service *trackedService) endCatalogRound(done chan struct{}) {
	service.catalogRoundMu.Lock()
	if service.catalogRoundDone == done {
		service.catalogRoundDone = nil
		close(done)
	}
	service.catalogRoundMu.Unlock()
}

// refreshAccountStates 逐个重新载入 read 以外的启用账户的页面读取权益与模型目录，没有空闲槽位或正在冷却的账户在本轮最后等到槽位空闲再读
func (service *trackedService) refreshAccountStates(ctx context.Context, read string) {
	var busy []string
	for _, accountID := range service.modelCatalogAccountIDs() {
		if ctx.Err() != nil {
			return
		}
		if accountID == read {
			continue
		}
		if refresh, _ := service.refreshAccountState(ctx, accountID, false); refresh.Skipped {
			busy = append(busy, accountID)
		}
	}
	for _, accountID := range busy {
		if ctx.Err() != nil {
			return
		}
		_, _ = service.refreshAccountState(ctx, accountID, true)
	}
}

// refreshAccountState 重新载入账户页面读取权益与模型目录，失败或变化时发布账户与模型事件并记录日志，失败的账户登记稍后重试目录（出口地区不受支持除外）
func (service *trackedService) refreshAccountState(ctx context.Context, accountID string, wait bool) (aistudio.AccountRefresh, error) {
	requestCtx, cancel := service.lifecycleRequestContext(ctx)
	defer cancel()
	refresh, err := service.catalog.RefreshAccountState(requestCtx, accountID, wait)
	if ctx.Err() != nil || refresh.Skipped {
		return refresh, err
	}
	if err != nil {
		service.modelRetriesMu.Lock()
		if errors.Is(err, camoufoxnative.ErrRegionNotSupported) {
			delete(service.modelRetries, accountID)
		} else {
			service.deferModelRetryLocked(accountID)
		}
		service.modelRetriesMu.Unlock()
		service.publishModelAccess()
		service.requests.log(accountID, "WARN", "账户状态刷新失败", "error", err)
		return refresh, err
	}
	if refresh.Models > 0 {
		service.settleModelRetry(accountID)
	}
	if refresh.PreviousTier == refresh.Tier && !refresh.ModelsChanged {
		return refresh, nil
	}
	service.modelSyncMu.Lock()
	service.applyCachedModelCatalog()
	service.modelSyncMu.Unlock()
	service.publishModelAccess()
	var changes []any
	if refresh.PreviousTier != refresh.Tier {
		changes = append(changes, "tier", fmt.Sprintf("%s → %s", refresh.PreviousTier, refresh.Tier))
	}
	if refresh.ModelsChanged {
		changes = append(changes, "models", fmt.Sprintf("%d → %d", refresh.PreviousModels, refresh.Models))
	}
	service.requests.log(accountID, "INFO", "账户状态已更新", changes...)
	return refresh, nil
}

// refreshContext 返回后台状态刷新使用的上下文：服务运行中优先使用 dataContext，未启动时回退 lifecycle
func (service *trackedService) refreshContext() context.Context {
	service.lifecycleMu.Lock()
	ctx := service.dataContext
	service.lifecycleMu.Unlock()
	if ctx != nil {
		return ctx
	}
	return service.lifecycle
}

// refreshAccountStateAfterShortQuota 在账户收到不带详情的 429 后于后台刷新一次权益与目录，同一账户在节流间隔内只触发一次
func (service *trackedService) refreshAccountStateAfterShortQuota(accountID string) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" || service.catalog == nil {
		return
	}
	ctx := service.refreshContext()
	if ctx == nil || ctx.Err() != nil {
		return
	}
	interval := service.shortQuotaRefreshInterval
	if interval <= 0 {
		interval = defaultShortQuotaRefreshInterval
	}
	now := time.Now()
	service.shortQuotaRefreshMu.Lock()
	if service.shortQuotaRefreshAt == nil {
		service.shortQuotaRefreshAt = make(map[string]time.Time)
	}
	if last, ok := service.shortQuotaRefreshAt[accountID]; ok && now.Sub(last) < interval {
		service.shortQuotaRefreshMu.Unlock()
		return
	}
	service.shortQuotaRefreshAt[accountID] = now
	service.shortQuotaRefreshMu.Unlock()
	service.shortQuotaRefreshes.Add(1)
	go func() {
		defer service.shortQuotaRefreshes.Done()
		_, _ = service.refreshAccountState(ctx, accountID, true)
	}()
}

func (service *trackedService) retryAccountModelCatalogs(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	accountIDs := service.dueModelRetries(service.pendingModelRetryIDs())
	authRequiredBefore := service.authRequiredAccountIDs()
	for result := range service.refreshAccountModelCatalogs(ctx, accountIDs, true) {
		if ctx.Err() != nil {
			return false
		}
		if !result.skipped && result.err == nil && len(result.models) > 0 {
			service.applyCachedModelCatalog()
			service.publishModelAccess()
			service.requests.log(result.accountID, "INFO", "模型目录已更新", "models", len(result.models))
		}
	}
	authChanged := !maps.Equal(service.authRequiredAccountIDs(), authRequiredBefore)
	if authChanged {
		service.publishModelAccess()
	}
	return true
}

// modelRetry 是待重试目录的账户的连续失败次数与还要跳过的重试轮数
type modelRetry struct {
	failures int
	skip     int
}

// deferModelRetryLocked 登记账户稍后重新读取目录，连续失败时间隔从一轮起倍增，最长 modelCatalogRetryMaxRounds 轮；调用方须持有 modelRetriesMu
func (service *trackedService) deferModelRetryLocked(accountID string) {
	failures := service.modelRetries[accountID].failures
	service.modelRetries[accountID] = modelRetry{failures: min(failures+1, modelCatalogRetryMaxRounds), skip: min(1<<failures, modelCatalogRetryMaxRounds) - 1}
}

// dueModelRetries 返回 accountIDs 中这一轮该重试的账户，其余账户少等一轮
func (service *trackedService) dueModelRetries(accountIDs []string) []string {
	service.modelRetriesMu.Lock()
	defer service.modelRetriesMu.Unlock()
	return slices.DeleteFunc(accountIDs, func(accountID string) bool {
		retry := service.modelRetries[accountID]
		if retry.skip == 0 {
			return false
		}
		retry.skip--
		service.modelRetries[accountID] = retry
		return true
	})
}

func (service *trackedService) removeAccountModelRetry(accountID string) {
	service.modelRetriesMu.Lock()
	delete(service.modelRetries, accountID)
	service.modelRetriesMu.Unlock()
}

// pendingModelRetryIDs 清理失效账户并返回当前可同步的重试任务
func (service *trackedService) pendingModelRetryIDs() []string {
	states := make(map[string]aistudio.AccountState)
	for _, status := range service.pool.Status() {
		if status.Enabled {
			states[status.ID] = status.State
		}
	}
	service.modelRetriesMu.Lock()
	accountIDs := make([]string, 0, len(service.modelRetries))
	for accountID := range service.modelRetries {
		switch states[accountID] {
		case aistudio.AccountReady, aistudio.AccountBusy:
			accountIDs = append(accountIDs, accountID)
		case aistudio.AccountCooldown:
		default:
			delete(service.modelRetries, accountID)
		}
	}
	service.modelRetriesMu.Unlock()
	sort.Strings(accountIDs)
	return accountIDs
}

func (service *trackedService) pendingModelRetryCount() int {
	service.pendingModelRetryIDs()
	service.modelRetriesMu.Lock()
	pending := len(service.modelRetries)
	service.modelRetriesMu.Unlock()
	return pending
}

func (service *trackedService) modelRetryPending(accountID string) bool {
	service.modelRetriesMu.Lock()
	_, pending := service.modelRetries[accountID]
	service.modelRetriesMu.Unlock()
	return pending
}

func (service *trackedService) authRequiredAccountIDs() map[string]struct{} {
	accountIDs := make(map[string]struct{})
	for _, status := range service.pool.Status() {
		if status.State == aistudio.AccountAuthRequired {
			accountIDs[status.ID] = struct{}{}
		}
	}
	return accountIDs
}

func (service *trackedService) replaceModelSnapshot(models []aistudio.Model) {
	service.modelsMu.Lock()
	service.models = append([]aistudio.Model(nil), models...)
	service.modelsMu.Unlock()
}

// changeModels 原子登记影响模型目录的账户变化
func (service *trackedService) changeModels(update func() error) error {
	service.modelChangeMu.Lock()
	defer service.modelChangeMu.Unlock()
	err := update()
	service.modelRevision++
	return err
}

// SyncModels 合并刷新已登记的模型目录变化
func (service *trackedService) SyncModels(ctx context.Context) error {
	service.modelSyncMu.Lock()
	defer service.modelSyncMu.Unlock()
	return service.syncPendingModels(ctx)
}

// syncPendingModels 刷新当前生命周期内尚未提交的模型变化；调用方必须持有 modelSyncMu
func (service *trackedService) syncPendingModels(ctx context.Context) error {
	service.lifecycleMu.Lock()
	state := service.state.Load()
	if state == serviceLaunching {
		service.lifecycleMu.Unlock()
		return nil
	}
	if state != serviceRunning {
		service.lifecycleMu.Unlock()
		service.replaceModelSnapshot(service.catalog.CachedModels())
		service.applyModelRevision(service.currentModelRevision())
		return nil
	}
	dataContext := service.dataContext
	service.lifecycleMu.Unlock()
	for {
		modelRevision, modelApplied := service.modelRevisions()
		if modelApplied >= modelRevision {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := dataContext.Err(); err != nil {
			return err
		}
		service.replaceModelSnapshot(service.catalog.CachedModels())
		service.applyModelRevision(modelRevision)
	}
	service.lifecycleMu.Lock()
	running := service.state.Load() == serviceRunning && service.dataContext == dataContext
	service.lifecycleMu.Unlock()
	if running {
		service.workers.StartPrewarm(dataContext)
	}
	return nil
}

func (service *trackedService) currentModelRevision() uint64 {
	service.modelChangeMu.Lock()
	defer service.modelChangeMu.Unlock()
	return service.modelRevision
}

func (service *trackedService) modelRevisions() (uint64, uint64) {
	service.modelChangeMu.Lock()
	defer service.modelChangeMu.Unlock()
	return service.modelRevision, service.modelApplied
}

// applyModelRevision 单调推进已提交的模型目录版本号
func (service *trackedService) applyModelRevision(revision uint64) {
	service.modelChangeMu.Lock()
	if service.modelApplied < revision {
		service.modelApplied = revision
	}
	service.modelChangeMu.Unlock()
}

func (service *trackedService) observedDataRequestContext(
	ctx context.Context,
	model string,
) (context.Context, context.CancelFunc, error) {
	api.SetAccessLogTarget(ctx, model, "")
	requestCtx, cancel, err := service.dataRequestContext(ctx)
	if err != nil {
		api.SetAccessLogError(ctx, err)
		return nil, nil, err
	}
	observed := aistudio.ContextWithAccountSelectionObserver(requestCtx, func(lease *aistudio.AccountLease) {
		api.SetAccessLogChannel(requestCtx, string(lease.Channel()))
		api.SetAccessLogTarget(requestCtx, cmp.Or(lease.ModelID(), model), lease.Account().Config.Label)
	})
	return observed, cancel, nil
}

// CountTokens 返回上游权威输入 token 数；模型组按成员顺序结合当前账户范围与支持情况选号，不在请求路径上逐个等待缺失成员探测
func (service *trackedService) CountTokens(ctx context.Context, request aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	if groupName, members, suffix, ok := service.modelGroupModels(request.Model); ok {
		api.SetAccessLogModelGroup(ctx, groupName)
		targets := service.visibleModels(service.modelSnapshot())
		var counted, visible []string
		for _, raw := range members {
			canonical := service.pool.CanonicalModelID(raw)
			if service.modelUnavailable(canonical) != nil {
				continue
			}
			model, exists := api.LookupPublicModel(targets, canonical)
			if !exists {
				continue
			}
			visible = append(visible, model.ID)
			if slices.Contains(model.Methods, "countTokens") {
				counted = append(counted, model.ID)
			}
		}
		if request.Members = counted; len(counted) == 0 {
			request.Members = visible
		}
		if len(request.Members) == 0 {
			return aistudio.TokenCount{}, fmt.Errorf("%w: %s", aistudio.ErrModelNotFound, groupName)
		}
		if _, _, err := aistudio.ApplyModelSuffix(request.Members[0]+suffix, aistudio.GenerationConfig{}); err != nil {
			return aistudio.TokenCount{}, err
		}
		request.Model = request.Members[0]
		for _, member := range request.Members {
			if service.pool.PeekCandidates(service.pool.ScopedSelection(ctx, aistudio.AccountSelection{ModelID: member, Method: "countTokens"})).Eligible {
				request.Model = member
				break
			}
		}
		return observedRequest(service, ctx, request.Model, func(reqCtx context.Context) (aistudio.TokenCount, error) {
			return service.service.CountTokens(reqCtx, request)
		})
	}
	model, _, err := aistudio.ApplyModelSuffix(service.mappedModel(request.Model), aistudio.GenerationConfig{})
	if err != nil {
		return aistudio.TokenCount{}, err
	}
	request.Model = service.catalogModelID(ctx, model)
	if err := service.modelUnavailable(request.Model); err != nil {
		return aistudio.TokenCount{}, err
	}
	return observedRequest(service, ctx, request.Model, func(reqCtx context.Context) (aistudio.TokenCount, error) {
		return service.service.CountTokens(reqCtx, request)
	})
}

// GenerateTitle 生成试用页页头标题
func (service *trackedService) GenerateTitle(ctx context.Context, request aistudio.TitleRequest) (string, error) {
	request.Model = service.catalogModelID(ctx, service.mappedModel(request.Model))
	requestCtx, cancel, err := service.dataRequestContext(ctx)
	if err != nil {
		return "", err
	}
	defer cancel()
	title, err := service.service.(aistudio.TitleService).GenerateTitle(requestCtx, request)
	return title, endedRequestError(requestCtx, err)
}

// GenerateImage 生成 Imagen 图片并登记请求目标与账户
func (service *trackedService) GenerateImage(ctx context.Context, request aistudio.ImageRequest) ([]aistudio.GeneratedImage, error) {
	request.Model = service.catalogModelID(ctx, service.mappedModel(request.Model))
	if err := service.modelUnavailable(request.Model); err != nil {
		return nil, err
	}
	return observedRequest(service, ctx, request.Model, func(reqCtx context.Context) ([]aistudio.GeneratedImage, error) {
		return service.service.(aistudio.ImageService).GenerateImage(reqCtx, request)
	})
}

// CreateDecision 回答决策问题并登记请求目标与账户，每次请求在运行日志中提醒该模型在 AI Studio 官网中隐藏
func (service *trackedService) CreateDecision(ctx context.Context, request aistudio.DecisionRequest) (aistudio.DecisionResult, error) {
	request.Model = service.catalogModelID(ctx, service.mappedModel(request.Model))
	if err := service.modelUnavailable(request.Model); err != nil {
		return aistudio.DecisionResult{}, err
	}
	requestCtx, cancel, err := service.observedDataRequestContext(ctx, request.Model)
	if err != nil {
		return aistudio.DecisionResult{}, err
	}
	defer cancel()
	result, requestErr := service.service.(aistudio.DecisionService).CreateDecision(requestCtx, request)
	requestErr = endedRequestError(requestCtx, requestErr)
	api.SetAccessLogError(requestCtx, requestErr)
	service.requests.log("service", "WARN", "Decision 请求使用 AI Studio 官网中隐藏的模型", "model", request.Model)
	return result, requestErr
}

// GenerateVideo 创建一个视频长任务
func (service *trackedService) GenerateVideo(ctx context.Context, request aistudio.VideoRequest) (aistudio.VideoOperation, error) {
	request.Model = service.mappedModel(request.Model)
	api.SetAccessLogTarget(ctx, request.Model, "")
	request.Model = service.catalogModelID(ctx, request.Model)
	if err := service.modelUnavailable(request.Model); err != nil {
		api.SetAccessLogError(ctx, err)
		return aistudio.VideoOperation{}, err
	}
	requestCtx, cancel, err := service.dataRequestContext(ctx)
	if err != nil {
		api.SetAccessLogError(ctx, err)
		return aistudio.VideoOperation{}, err
	}
	defer cancel()
	if err := service.videoCooling(requestCtx, request); err != nil {
		err = endedRequestError(requestCtx, err)
		api.SetAccessLogError(requestCtx, err)
		return aistudio.VideoOperation{}, err
	}
	requestCtx = aistudio.ContextWithAccountSelectionObserver(requestCtx, func(lease *aistudio.AccountLease) {
		api.SetAccessLogChannel(requestCtx, string(lease.Channel()))
		api.SetAccessLogTarget(requestCtx, request.Model, lease.Account().Config.Label)
	})
	request.TaskContext = func() (context.Context, context.CancelFunc, error) {
		return service.dataRequestContext(context.Background())
	}
	operation, requestErr := service.service.(aistudio.VideoService).GenerateVideo(requestCtx, request)
	requestErr = endedRequestError(requestCtx, requestErr)
	api.SetAccessLogError(requestCtx, requestErr)
	return operation, requestErr
}

// videoCooling 在视频任务的全部候选账户都冷却且最早恢复晚于排队上限时返回 AllCoolingError
func (service *trackedService) videoCooling(ctx context.Context, request aistudio.VideoRequest) error {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	groups, err := service.pool.ClassifyCandidates(ctx, aistudio.AccountSelection{
		ModelID: modelID, Method: "generateContent", AccountID: strings.TrimSpace(request.AccountID),
	}, nil)
	if err != nil {
		return err
	}
	available := len(groups.WarmReady) + len(groups.WarmAvailable) + len(groups.WarmBusy) +
		len(groups.StandbyReady) + len(groups.StandbyBusy)
	if available > 0 || groups.EarliestCooldown.Until.IsZero() || time.Until(groups.EarliestCooldown.Until) <= cooldownQueueLimit {
		return nil
	}
	return &aistudio.AllCoolingError{ModelID: modelID, Until: groups.EarliestCooldown.Until, Reason: groups.EarliestCooldown.Reason}
}

func needsWAARuntimeRecovery(cause error, workerFailed bool, workerReplaced bool) bool {
	return workerFailed || workerReplaced || aistudio.DefinitiveWAARuntimeFailure(cause)
}

// recoverWorkerOnce 对指定账户的失败 Worker 版本执行至多一次恢复
func (service *trackedService) recoverWorkerOnce(
	ctx context.Context,
	accountID string,
	expectedGeneration uint64,
	recoveredWorkers map[string]struct{},
	currentGenerationEligible bool,
	resetCurrentGeneration bool,
) (recovered bool, currentGeneration bool, err error) {
	if _, recovered := recoveredWorkers[accountID]; recovered {
		return false, false, nil
	}
	if service.workers.WorkerGeneration(accountID) != expectedGeneration {
		recoveredWorkers[accountID] = struct{}{}
		return true, false, nil
	}
	if !currentGenerationEligible {
		return false, false, nil
	}
	if resetCurrentGeneration {
		if err := service.workers.ResetIfGeneration(ctx, accountID, expectedGeneration); err != nil {
			return false, false, err
		}
	}
	recoveredWorkers[accountID] = struct{}{}
	return true, true, nil
}

// GetGenerateVideoOperation 读取视频长任务状态
func (service *trackedService) GetGenerateVideoOperation(ctx context.Context, operationID string) (aistudio.VideoOperation, error) {
	return observedRequest(service, ctx, "", func(reqCtx context.Context) (aistudio.VideoOperation, error) {
		return service.service.(aistudio.VideoService).GetGenerateVideoOperation(reqCtx, operationID)
	})
}

// ListVideos 列出视频任务
func (service *trackedService) ListVideos(ctx context.Context) ([]aistudio.VideoOperation, error) {
	return observedRequest(service, ctx, "", func(reqCtx context.Context) ([]aistudio.VideoOperation, error) {
		return service.service.(aistudio.VideoService).ListVideos(reqCtx)
	})
}

// DeleteVideo 删除视频任务及其结果文件
func (service *trackedService) DeleteVideo(ctx context.Context, operationID string) error {
	_, err := observedRequest(service, ctx, "", func(reqCtx context.Context) (struct{}, error) {
		return struct{}{}, service.service.(aistudio.VideoService).DeleteVideo(reqCtx, operationID)
	})
	return err
}

// DownloadFile 下载生成任务绑定的 Drive 文件
func (service *trackedService) DownloadFile(ctx context.Context, fileID string) (aistudio.MediaStream, error) {
	requestCtx, cancel, err := service.observedDataRequestContext(ctx, "")
	if err != nil {
		return aistudio.MediaStream{}, err
	}
	media, requestErr := service.service.(aistudio.VideoService).DownloadFile(requestCtx, fileID)
	requestErr = endedRequestError(requestCtx, requestErr)
	api.SetAccessLogError(requestCtx, requestErr)
	if requestErr != nil {
		cancel()
		return aistudio.MediaStream{}, requestErr
	}
	media.Body = &trackedMediaReadCloser{body: media.Body, ctx: requestCtx, cancel: cancel}
	return media, requestErr
}

type trackedMediaReadCloser struct {
	body   io.ReadCloser
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
	err    error
}

func (closer *trackedMediaReadCloser) Read(target []byte) (int, error) {
	read, err := closer.body.Read(target)
	if err != io.EOF {
		err = endedRequestError(closer.ctx, err)
	}
	return read, err
}

func (closer *trackedMediaReadCloser) Close() error {
	closer.once.Do(func() {
		closer.err = closer.body.Close()
		closer.cancel()
	})
	return closer.err
}

// pageReadyLeaseKey 标记请求带有要上传的附件，acquireWarmLease 对冷启动的 Worker 在页面载入完成时就交出租约，附件上传与 WAA 启动同时进行
type pageReadyLeaseKey struct{}

// idleLeaseKey 标记请求只取能立即使用的账户，acquireWarmLease 需要等待时返回 ErrNoEligibleAccount
type idleLeaseKey struct{}

// acquireWarmLease 取得 Worker 已就绪的账户租约，可用账户重叠的同条件请求按到达先后取用共同的账户
// ctx 带 pageReadyLeaseKey 时冷启动的租约在 Worker 页面载入完成、WAA 尚未就绪时返回，runAttempt 在取 proof 前等 Worker 启动结束
// 全部账户冷却时排队等待恢复，一个请求累计等待不超过 cooldownQueueLimit，cooled 是它已等的时长
// 最早恢复的是权限拒绝冷却或晚于请求期限时不排队
// quotaFallback 为 true 时停止排队后改用套餐限额、每日限额或权限拒绝冷却中的账户
// 冷 Worker 启动失败后换到其他账户计入 failures，超过换号上限时返回启动失败
func (service *trackedService) acquireWarmLease(ctx context.Context, selection aistudio.AccountSelection, quotaFallback bool, failures *int, cooled *time.Duration) (*aistudio.AccountLease, error) {
	fixedAccount := strings.TrimSpace(selection.AccountID) != "" || strings.TrimSpace(selection.ResourceID) != ""
	failedWorkers := make(map[string]struct{})
	var promoteFailure error
	dispatch := service.workers.dispatch
	// scoped 是并入请求指定账户、API key 与模型绑定账户后的选择，没有账户可用时按它写明原因
	scoped := service.pool.ScopedSelection(ctx, selection)
	waiter := dispatch.join(ctx, scoped, *cooled)
	defer dispatch.leave(waiter)
	idleOnly := ctx.Value(idleLeaseKey{}) != nil
	wait := func(delay time.Duration) error {
		if idleOnly {
			return aistudio.ErrNoEligibleAccount
		}
		return waitScheduling(ctx, waiter.wake, delay)
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reserved, ok := dispatch.turn(waiter, service.usableAccounts)
		if !ok {
			if err := wait(schedulingRecheck); err != nil {
				return nil, err
			}
			continue
		}
		warm := service.workers.ReadyWarmAccountIDs()
		active := service.workers.WarmAccountIDs()
		groups, err := service.pool.ClassifyCandidates(ctx, selection, warm)
		if err != nil {
			return nil, err
		}
		// 预热给出第一个结果之前，未指定账户的请求等它的第一个 Worker，不另起冷启动
		if len(warm) == 0 && !fixedAccount && service.workers.FirstWarmPending() {
			if err := wait(schedulingRecheck); err != nil {
				return nil, err
			}
			continue
		}
		groups.WarmReady = excludeAccountIDs(groups.WarmReady, failedWorkers)
		groups.WarmAvailable = excludeAccountIDs(groups.WarmAvailable, failedWorkers)
		groups.WarmBusy = excludeAccountIDs(groups.WarmBusy, failedWorkers)
		groups.StandbyReady = excludeAccountIDs(groups.StandbyReady, failedWorkers)
		groups.StandbyBusy = excludeAccountIDs(groups.StandbyBusy, failedWorkers)
		var readyBusyErr, standbyBusyErr error
		groups.StandbyReady, readyBusyErr = service.workers.runtimeAvailable(groups.StandbyReady)
		groups.StandbyBusy, standbyBusyErr = service.workers.runtimeAvailable(groups.StandbyBusy)
		runtimeBusyErr := errors.Join(readyBusyErr, standbyBusyErr)
		candidates := len(groups.WarmReady) + len(groups.WarmAvailable) + len(groups.WarmBusy) +
			len(groups.StandbyReady) + len(groups.StandbyBusy)
		groups.WarmReady = excludeAccountIDs(groups.WarmReady, reserved)
		groups.WarmAvailable = excludeAccountIDs(groups.WarmAvailable, reserved)
		groups.StandbyReady = excludeAccountIDs(groups.StandbyReady, reserved)
		standbyReady, opening := service.workers.withoutOpening(groups.StandbyReady)
		groups.StandbyReady = standbyReady
		// preferred 是 -build 对话 trajectory 所在、尚未载入 Worker 的空闲账户，先于已载入 Worker 的账户使用以续接对话
		preferred := ""
		if selection.PreferredAccountID != "" && slices.Contains(groups.StandbyReady, selection.PreferredAccountID) && service.pool.AssistantModel(selection.ModelID) &&
			(len(active) < service.workers.activeLimit() || service.workers.idleWarmVictim("") != "") {
			preferred = selection.PreferredAccountID
		}
		warmAvailable := append(append([]string(nil), groups.WarmReady...), groups.WarmAvailable...)
		if len(warmAvailable) > 0 && preferred == "" {
			if !fixedAccount && len(groups.StandbyReady) > 0 {
				if bgStandby := service.workers.withoutExpandBackoff(groups.StandbyReady); len(bgStandby) > 0 &&
					service.pool.RoundRobinStandbyNext(selection, warmAvailable, bgStandby[0]) {
					coolingVictim := len(active) >= service.workers.activeLimit() &&
						service.workers.idleWarmVictimMinCooldown("", selection.ModelID, true, cooldownQueueLimit) != ""
					if len(active)+service.workers.openingCount() < service.workers.activeLimit() || coolingVictim {
						standby := bgStandby
						if cold := service.workers.coldAccounts(standby); len(cold) > 0 {
							standby = cold
						}
						service.workers.expandInBackground(standby[0], selection.ModelID)
					}
				}
			}
			candidate := selection
			candidate.AllowedAccountIDs = warmAvailable
			// 会话粘性没有指定账户时先选有空闲页面、没有请求在等待或生成 proof 的账户，不等开页与同账户的 proof
			// fill-first 只在首选账户正在新开页面的几秒内先用下一个账户
			var lease *aistudio.AccountLease
			var acquireErr error
			hasPreferred := false
			if selection.PreferIdlePage {
				hasPreferred = service.pool.HasPreferredIdlePage(selection, warmAvailable)
			} else if selection.PreferredAccountID != "" {
				hasPreferred = slices.Contains(warmAvailable, selection.PreferredAccountID)
			}
			if !hasPreferred {
				idle := service.pool.WithIdlePage(warmAvailable, service.pool.RoutingStrategy() != "round-robin")
				if len(idle) == 0 {
					idle = warmAvailable
				}
				if proofless := service.pool.WithoutPendingProofs(idle); len(proofless) > 0 {
					idle = proofless
				}
				if len(idle) < len(warmAvailable) {
					candidate.AllowedAccountIDs = idle
					lease, _, acquireErr = service.pool.TryAcquireFor(ctx, candidate)
					candidate.AllowedAccountIDs = warmAvailable
				}
			}
			if lease == nil && acquireErr == nil {
				lease, _, acquireErr = service.pool.TryAcquireFor(ctx, candidate)
			}
			if errors.Is(acquireErr, aistudio.ErrAccountNotFound) && !fixedAccount {
				continue
			}
			if lease != nil && acquireErr == nil {
				service.sparePage(lease, warmAvailable)
			}
			if lease != nil || acquireErr != nil {
				return lease, acquireErr
			}
		}
		if len(groups.StandbyReady) == 0 && opening {
			if err := wait(schedulingRecheck); err != nil {
				return nil, err
			}
			continue
		}
		warmCandidates := len(warmAvailable) + len(groups.WarmBusy)
		coolingVictim := len(active) >= service.workers.activeLimit() &&
			service.workers.idleWarmVictimFor("", selection.ModelID, true) != ""
		standbyCandidates := groups.StandbyReady
		if warmCandidates > 0 && !fixedAccount && preferred == "" {
			standbyCandidates = service.workers.withoutExpandBackoff(standbyCandidates)
		}
		if len(standbyCandidates) > 0 && (len(active) < service.workers.activeLimit() || coolingVictim) && warmCandidates > 0 && !fixedAccount && preferred == "" {
			standby := standbyCandidates
			if cold := service.workers.coldAccounts(standby); len(cold) > 0 {
				standby = cold
			}
			service.workers.expandInBackground(standby[0], selection.ModelID)
			if err := wait(schedulingRecheck); err != nil {
				return nil, err
			}
			continue
		}
		if len(standbyCandidates) > 0 && (len(active) < service.workers.activeLimit() ||
			(warmCandidates == 0 || preferred != "") && service.workers.idleWarmVictim("") != "") {
			standby := standbyCandidates
			if len(active) < service.workers.activeLimit() {
				if cold := service.workers.coldAccounts(standby); len(cold) > 0 {
					standby = cold
				}
			}
			accountID := cmp.Or(preferred, standby[0])
			candidate := selection
			candidate.AccountID = accountID
			lease, _, acquireErr := service.pool.TryAcquireFor(ctx, candidate)
			if acquireErr != nil {
				if errors.Is(acquireErr, aistudio.ErrAccountNotFound) && !fixedAccount {
					continue
				}
				return nil, acquireErr
			}
			if lease == nil {
				if err := wait(schedulingRecheck); err != nil {
					return nil, err
				}
				continue
			}
			workersChanged := service.workers.schedulingChanged()
			dispatch.setStarting(waiter, true)
			starting := startWorker(aistudio.ContextWithAccountLease(ctx, lease), ctx.Value(pageReadyLeaseKey{}) != nil, func(startCtx context.Context) error {
				_, err := service.workers.ensureWorker(startCtx, accountID, selection.ModelID, false, false)
				return err
			})
			dispatch.setStarting(waiter, false)
			if !starting.finished() {
				service.workers.holdStartup(lease, starting)
				return lease, nil
			}
			promoteErr := starting.err
			if promoteErr == nil {
				return lease, nil
			}
			if releaseErr := lease.Release(); releaseErr != nil {
				return nil, errors.Join(promoteErr, releaseErr)
			}
			if errors.Is(promoteErr, errAccountWorkerOpening) || errors.Is(promoteErr, errAccountWorkerReplaced) && service.workers.lifecycle.Err() == nil {
				continue
			}
			if errors.Is(promoteErr, errAccountWorkerCapacity) && !idleOnly {
				if err := waitScheduling(ctx, workersChanged, schedulingRecheck); err != nil {
					return nil, err
				}
				continue
			}
			var startup *accountWorkerInitError
			if errors.As(promoteErr, &startup) && proxyNetworkError(ctx, promoteErr) {
				service.reportProxyFailure(startup.proxy, lease.Account().Config.Label, promoteErr)
			}
			if fixedAccount {
				return nil, promoteErr
			}
			failedWorkers[accountID] = struct{}{}
			dispatch.update(waiter, func(demand *dispatchDemand) { demand.failed = maps.Clone(failedWorkers) })
			promoteFailure = promoteErr
			if !service.countSwitchFailure(failures, nil, nil, promoteErr) {
				return nil, promotionFailure(service.pool, scoped, promoteErr)
			}
			if waitErr := service.waitSwitchInterval(ctx, "", time.Now()); waitErr != nil {
				return nil, waitErr
			}
			continue
		}
		// 还有未冷却的候选账户时等它空闲或让出 Worker，不改用冷却中的账户
		if len(groups.WarmBusy) > 0 || len(groups.StandbyBusy) > 0 || opening || candidates > 0 {
			if err := wait(schedulingRecheck); err != nil {
				return nil, err
			}
			continue
		}
		if !groups.EarliestCooldown.Until.IsZero() {
			// 改用额度冷却中的账户后仍接不了的，是近期拒绝过同样大小请求或另有冷却的账户，拒绝记录到期不等于额度恢复，不排队等它
			if selection.IgnoreQuotaCooldown {
				return nil, &aistudio.AllCoolingError{ModelID: selection.ModelID, Until: groups.EarliestCooldown.Until, Reason: groups.EarliestCooldown.Reason}
			}
			if err := aistudio.QueuedCoolingError(ctx, selection.ModelID, groups.EarliestCooldown, *cooled); err != nil {
				if quotaFallback {
					selection.IgnoreQuotaCooldown = true
					dispatch.update(waiter, func(demand *dispatchDemand) { demand.selection.IgnoreQuotaCooldown = true })
					continue
				}
				return nil, err
			}
			waitStarted := time.Now()
			if err := wait(min(time.Until(groups.EarliestCooldown.Until), schedulingRecheck)); err != nil {
				return nil, err
			}
			*cooled += time.Since(waitStarted)
			dispatch.update(waiter, func(demand *dispatchDemand) { demand.cooled = *cooled })
			continue
		}
		if promoteFailure != nil {
			return nil, promotionFailure(service.pool, scoped, promoteFailure)
		}
		if runtimeBusyErr != nil {
			return nil, runtimeBusyErr
		}
		return nil, service.pool.NoEligibleError(scoped)
	}
}

// usableAccounts 返回一个取号请求此刻能用的账户：未冷却且可调度的账户，含正被占用与正在启动 Worker 的
// 一个都没有而请求可以等冷却恢复时，返回它等得到的冷却中账户
func (service *trackedService) usableAccounts(demand *dispatchDemand) []string {
	groups := service.pool.PeekCandidates(demand.selection)
	open, _ := service.workers.runtimeAvailable(excludeAccountIDs(append(groups.StandbyReady, groups.StandbyBusy...), demand.failed))
	if len(open) > 0 || len(groups.Cooling) == 0 || !demand.waitsFor(groups.EarliestCooldown) {
		return open
	}
	for _, cooling := range groups.Cooling {
		if demand.waitsFor(cooling.Cooldown) {
			open = append(open, cooling.AccountID)
		}
	}
	return open
}

// waitsFor 判断请求是否会排队等 cooldown 恢复，已改用额度冷却中的账户的请求不等
func (demand *dispatchDemand) waitsFor(cooldown aistudio.CooldownState) bool {
	return !demand.selection.IgnoreQuotaCooldown && aistudio.QueuedCoolingError(demand.ctx, demand.selection.ModelID, cooldown, demand.cooled) == nil
}

// sparePage 在 lease 的请求发完后检查 accountIDs，其中没有账户还有空闲页面时在后台为 lease 的账户备一页，fill-first 只看 lease 的账户
func (service *trackedService) sparePage(lease *aistudio.AccountLease, accountIDs []string) {
	accountID, modelID := lease.Account().ID, lease.ModelID()
	if lease.Channel() == aistudio.ChannelAssistant {
		modelID = ""
	}
	if service.pool.RoutingStrategy() != "round-robin" {
		accountIDs = []string{accountID}
	}
	lease.AfterSend(func() {
		if len(service.pool.WithIdlePage(accountIDs, false)) == 0 {
			service.pool.PreparePage(accountID, modelID, 1)
		}
	})
}

// promotionFailure 返回冷 Worker 启动失败时请求的错误，登录失效时附上没有可用账户的原因
func promotionFailure(pool *aistudio.AccountPool, selection aistudio.AccountSelection, err error) error {
	if aistudio.DefinitiveAuthenticationFailure(err) {
		return errors.Join(pool.NoEligibleError(selection), err)
	}
	return err
}

// schedulingRecheck 为等待调度信号时的定时复查间隔
const schedulingRecheck = time.Second

// cooldownQueueLimit 为全部候选账户冷却时一个请求排队等待恢复的累计上限，覆盖分钟限额窗口
const cooldownQueueLimit = aistudio.CooldownQueueLimit

// waitScheduling 等待账户或 Worker 可调度状态变化、定时复查或请求取消
func waitScheduling(ctx context.Context, changed <-chan struct{}, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-changed:
		return nil
	case <-timer.C:
		return nil
	}
}

// waitAllCooling 在候选账户全部冷却时等到最早恢复或下一次复查，等待时长计入 cooled
// 无冷却候选时返回 ErrNoEligibleAccount，超过排队上限或不可排队时返回 AllCoolingError
func waitAllCooling(ctx context.Context, modelID string, cooldown aistudio.CooldownState, cooled *time.Duration) error {
	if cooldown.Until.IsZero() {
		return aistudio.ErrNoEligibleAccount
	}
	if err := aistudio.QueuedCoolingError(ctx, modelID, cooldown, *cooled); err != nil {
		return err
	}
	started := time.Now()
	err := waitScheduling(ctx, nil, min(time.Until(cooldown.Until), schedulingRecheck))
	*cooled += time.Since(started)
	return err
}

// streamStallThreshold 是排队、准备或流式等待首次输出告警日志的时长阈值
const streamStallThreshold = 15 * time.Second

// waitReportInterval 是等待超过 streamStallThreshold 后重复记录仍在等待的间隔
const waitReportInterval = 30 * time.Second

// waitReporter 在等待达到 streamStallThreshold 时与之后每隔 waitReportInterval 记录一次已等待时长
type waitReporter struct {
	stop     chan struct{}
	done     chan struct{}
	reported bool
}

// startWaitReporter 开始计时，report 收到自开始起已等待的时长
func startWaitReporter(report func(waited time.Duration)) *waitReporter {
	reporter := &waitReporter{stop: make(chan struct{}), done: make(chan struct{})}
	started := time.Now()
	go func() {
		defer close(reporter.done)
		timer := time.NewTimer(streamStallThreshold)
		defer timer.Stop()
		for {
			select {
			case <-reporter.stop:
				return
			case <-timer.C:
				reporter.reported = true
				report(time.Since(started).Round(time.Second))
				timer.Reset(waitReportInterval)
			}
		}
	}()
	return reporter
}

// finish 停止计时，返回等待期间是否记录过
func (reporter *waitReporter) finish() bool {
	close(reporter.stop)
	<-reporter.done
	return reporter.reported
}

type upstreamActivity struct {
	bytes    atomic.Int64
	lastNano atomic.Int64
}

// requestPreparationTiming 累计单次请求在 WAA 准备与等待上游响应头两阶段的耗时，全部字段由 mu 保护
type requestPreparationTiming struct {
	mu             sync.Mutex
	phase          aistudio.RequestPhase
	phaseStarted   time.Time
	waa            time.Duration
	responseHeader time.Duration
}

func newRequestPreparationTiming(startedAt time.Time) *requestPreparationTiming {
	return &requestPreparationTiming{phase: aistudio.RequestPhasePreparingWAA, phaseStarted: startedAt}
}

func (timing *requestPreparationTiming) observe(phase aistudio.RequestPhase) {
	timing.mu.Lock()
	defer timing.mu.Unlock()
	if phase == timing.phase {
		return
	}
	now := time.Now()
	timing.finishPhaseLocked(now)
	timing.phase = phase
	timing.phaseStarted = now
}

func (timing *requestPreparationTiming) snapshot(now time.Time) (string, time.Duration, time.Duration) {
	timing.mu.Lock()
	defer timing.mu.Unlock()
	waa, responseHeader := timing.phaseElapsed(now)
	waa += timing.waa
	responseHeader += timing.responseHeader
	current := string(timing.phase)
	switch timing.phase {
	case aistudio.RequestPhasePreparingWAA:
		current = "WAA proof"
	case aistudio.RequestPhaseSendingUpstream:
		current = "等待上游响应头"
	case aistudio.RequestPhaseStreaming:
		current = "流已建立"
	}
	return current, waa, responseHeader
}

// awaitingHeader 返回本次发送已等响应头的时长，第二个返回值表示当前是否在等响应头
func (timing *requestPreparationTiming) awaitingHeader(now time.Time) (time.Duration, bool) {
	timing.mu.Lock()
	defer timing.mu.Unlock()
	return now.Sub(timing.phaseStarted), timing.phase == aistudio.RequestPhaseSendingUpstream
}

// finishPhaseLocked 把当前阶段到 now 的耗时计入请求准备或等待响应头；调用方持有 mu
func (timing *requestPreparationTiming) finishPhaseLocked(now time.Time) {
	waa, responseHeader := timing.phaseElapsed(now)
	timing.waa += waa
	timing.responseHeader += responseHeader
}

// phaseElapsed 将当前阶段至 now 的耗时归入 WAA 准备或等待上游响应头；调用方必须持有 mu
// 发送上游阶段计入响应头耗时，流已建立后两者归零，其余阶段（含 Camoufox 界面步骤）计入 WAA 准备
func (timing *requestPreparationTiming) phaseElapsed(now time.Time) (waa time.Duration, responseHeader time.Duration) {
	elapsed := now.Sub(timing.phaseStarted)
	switch timing.phase {
	case aistudio.RequestPhaseSendingUpstream:
		return 0, elapsed
	case aistudio.RequestPhaseStreaming:
		return 0, 0
	}
	return elapsed, 0
}

func (activity *upstreamActivity) observe(count int) {
	if count <= 0 {
		return
	}
	now := time.Now().UnixNano()
	activity.lastNano.Store(now)
	activity.bytes.Add(int64(count))
}

// logFields 返回已收到的网络字节数与距最近一次收到数据的时长，用作日志字段
func (activity *upstreamActivity) logFields(now time.Time) []any {
	lastNano := activity.lastNano.Load()
	if lastNano == 0 {
		return []any{"network_bytes", 0}
	}
	return []any{"network_bytes", activity.bytes.Load(), "network_idle", now.Sub(time.Unix(0, lastNano))}
}

// inlineMediaInput 统计规范消息中的内联附件数量和原始大小
func inlineMediaInput(contents []aistudio.Content) (int, int64) {
	count := 0
	var bytes int64
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.InlineData == nil {
				continue
			}
			count++
			bytes += int64(part.InlineData.Size())
		}
	}
	return count, bytes
}

// requestInputBytes 返回请求系统指令、各轮文本、函数调用参数、函数结果与内联附件的字节数，作为同一账户额度拒绝比较请求大小的依据
func requestInputBytes(request aistudio.GenerateRequest) int64 {
	var size int64
	for _, text := range request.System {
		size += int64(len(text))
	}
	for _, content := range request.Contents {
		for _, part := range content.Parts {
			size += int64(len(part.Text))
			if part.InlineData != nil {
				size += int64(part.InlineData.Size())
			}
			if part.FunctionCall != nil {
				size += int64(len(part.FunctionCall.Arguments))
			}
			if part.FunctionResult != nil {
				size += int64(len(part.FunctionResult.Content))
			}
		}
	}
	return size
}

// preparedMember 保存单个模型（或模型组成员）按直接调用同样规则适配与校验后的请求与调度属性
type preparedMember struct {
	request            aistudio.GenerateRequest
	modelID            string
	googleSearch       bool
	continuationRounds int
	assistant          bool
	keepImages         bool
	buildOnly          bool
	hedgeable          bool
}

func (service *trackedService) prepareMember(ctx context.Context, base aistudio.GenerateRequest, rawTarget string, isGroup bool) (preparedMember, error) {
	model, config, suffixErr := aistudio.ApplyModelSuffix(rawTarget, base.Config)
	if suffixErr != nil {
		return preparedMember{}, suffixErr
	}
	req := base
	req.Model, req.Config = model, config
	if isGroup {
		req.Model = service.pool.CanonicalModelID(req.Model)
	} else {
		req.Model = service.catalogModelID(ctx, req.Model)
	}
	if err := service.modelUnavailable(req.Model); err != nil {
		return preparedMember{}, err
	}
	buildOnly := aistudio.RequestBuildOnly(req)
	if buildOnly && !service.pool.BuildEnabled() {
		return preparedMember{}, fmt.Errorf("%w: File Search 只能经 Build 通道发送，UPSTREAM_CHANNELS 没有启用 build", aistudio.ErrInvalidArgument)
	}
	if validator, ok := service.service.(interface {
		ValidateGenerateRequest(aistudio.GenerateRequest) error
	}); ok {
		if err := validator.ValidateGenerateRequest(req); err != nil {
			return preparedMember{}, err
		}
	}
	modelID := strings.TrimPrefix(strings.TrimSpace(req.Model), "models/")
	assistant := service.pool.AssistantModel(modelID)
	return preparedMember{
		request:            req,
		modelID:            modelID,
		googleSearch:       requestUsesGoogleSearch(req),
		continuationRounds: service.pool.OutputContinuationRounds(modelID, req.Config.MaxOutputTokens, service.continuationStep.Load()),
		assistant:          assistant,
		keepImages:         service.pool.InteractionModel(modelID),
		buildOnly:          buildOnly,
		hedgeable:          service.canHedge(req, assistant, modelID),
	}, nil
}

// findMember 返回租约模型对应的成员与下标
// 约束：生成租约的模型取自 members 构造的账户选择，必定在 members 中
func findMember(members []preparedMember, modelID string) (preparedMember, int) {
	index := slices.IndexFunc(members, func(member preparedMember) bool { return member.modelID == modelID })
	return members[index], index
}

// Generate 获取唯一账户并转发规范事件流
func (service *trackedService) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	generationStartedAt := time.Now()
	groupName, groupModels, groupSuffix, isGroup := service.modelGroupModels(request.Model)
	request.Contents = aistudio.DropUnsupportedAssistantMedia(request.Contents)
	requestCtx, cancel, err := service.dataRequestContext(ctx)
	var members []preparedMember
	if err == nil {
		if isGroup {
			api.SetAccessLogModelGroup(ctx, groupName)
			var firstErr error
			for _, raw := range groupModels {
				member, prepErr := service.prepareMember(ctx, request, raw+groupSuffix, true)
				if prepErr != nil {
					if firstErr == nil {
						firstErr = prepErr
					}
					continue
				}
				members = append(members, member)
			}
			if len(members) == 0 {
				if firstErr == nil {
					firstErr = fmt.Errorf("%w: %s", aistudio.ErrModelNotFound, groupName)
				}
				err = firstErr
				cancel()
			}
		} else {
			member, prepErr := service.prepareMember(ctx, request, service.mappedModel(request.Model), false)
			if prepErr != nil {
				err = prepErr
				cancel()
			} else {
				members = []preparedMember{member}
			}
		}
	}
	logReq := request
	if len(members) > 0 {
		logReq = members[0].request
	}
	api.SetAccessLogTarget(ctx, logReq.Model, "")
	api.SetAccessLogGenerationConfig(ctx, logReq.Config)
	api.SetAccessLogGenerationInput(ctx, logReq)
	api.StartAccessLog(ctx)
	if err != nil {
		api.SetAccessLogError(ctx, err)
		service.requests.start(logReq, func() {})
		service.requests.finish(logReq.ID, "failed")
		return nil, err
	}
	service.requests.start(logReq, cancel)
	resourceID, err := service.pool.ResourceIDForContents(requestCtx, logReq.Contents)
	if err != nil {
		err = endedRequestError(requestCtx, err)
		api.SetAccessLogError(requestCtx, err)
		cancel()
		service.requests.finish(logReq.ID, finalRequestState(err))
		return nil, err
	}
	events := make(chan aistudio.Event, 8)
	go service.generatePrepared(ctx, requestCtx, cancel, generationStartedAt, members, isGroup, resourceID, events)
	return events, nil
}

// generateAttempt 是一次上游尝试的账户租约、准备与发送、等待首事件的结果，done 关闭后结果字段可读
type generateAttempt struct {
	lease            *aistudio.AccountLease
	selection        aistudio.AccountSelection
	hedge            bool
	unbound          bool
	accountLabel     string
	proxy            string
	workerGeneration uint64
	startedAt        time.Time
	copies           *aistudio.TemporaryFileCopies
	activity         *upstreamActivity
	source           <-chan aistudio.Event
	first            aistudio.Event
	firstAt          time.Time
	speed            *streamSpeedTracker
	err              error
	cancel           context.CancelFunc
	stopFirstEvent   func()
	done             chan struct{}
	// answering 表示上游已返回语义事件，含不输出给客户端的思考
	answering atomic.Bool
	// serving 是正在生成回答的账户租约，生成途中换账户后为新账户的租约
	serving atomic.Pointer[aistudio.AccountLease]
	// servedAt 是当前账户开始这次尝试的时刻，tried 是生成途中换号时跳过的账户，lost 是其中只断开过连接、其他账户都接不了时可以回到的账户，switchedTo 是途中换到过的账户
	// settled 表示当前账户的失败已在途中记录并冷却，handedOver 表示当前账户只断开过一次连接就交给下一次尝试换号；这些字段由生成的 goroutine 写入，尝试结束后才读取
	servedAt   time.Time
	tried      map[string]struct{}
	lost       map[string]struct{}
	switchedTo []string
	settled    bool
	handedOver bool
	// failures 是请求已用掉的非额度换号次数，生成途中换号在此基础上计数，startFailures 是尝试开始时的值
	failures, startFailures int
	// quotaFailures 是请求已用掉的额度失败换号次数，生成途中换号在此基础上计数，startQuotaFailures 是尝试开始时的值
	quotaFailures, startQuotaFailures int
	// highDemandFailures 是请求已用掉的上游 503 单独计数换号次数，生成途中换号在此基础上计数，startHighDemandFailures 是尝试开始时的值
	highDemandFailures, startHighDemandFailures int
	// interaction 是租约账户与通道对该模型的 Interaction 选路
	interaction aistudio.InteractionRouting
	// replyTool 表示本次尝试在租约账户与通道上实际是否启用回复工具
	replyTool bool
	// headerWait 是请求开始联网后等待上游响应头的时长
	headerWait time.Duration
	// media 是请求发往上游时引用的 Drive 文件，没有引用时为空
	media atomic.Pointer[attemptMedia]
	// quota 是续写轮额度失败时本次请求撞限的账户中最早恢复的一个，由生成的 goroutine 写入，收到其额度错误事件后才读取
	quota *quotaCooldownError
}

// generateRetry 是生成请求跨尝试的换号与恢复状态
type generateRetry struct {
	maxAttempts       int
	attempted         map[string]struct{}
	recoveredWorker   map[string]struct{}
	recoveryAccountID string
	// sameAccountID 固定模型组在当前账户遇到模型级额度 429 后继续尝试该账户其余成员（不跳过 MODEL_ACCOUNTS 限制）
	sameAccountID       string
	sameAccountQuotaErr error
	buildRejection      *rejectedBuildAttempt
	// buildOnly 表示请求只能经 Build 通道发送，Build 拒绝参数时不改用 Playground
	buildOnly bool
	// continuesInteraction 表示请求续接上游 interaction，上游 404 指 interaction 不存在而非模型下架
	continuesInteraction bool
	// attemptFailure 是最近一次既非额度冷却也非 Build 参数拒绝的尝试错误
	attemptFailure error
	// missingInlineMedia 表示已因复用的内联附件文件不存在而在同一账户重试过
	missingInlineMedia bool
	// cooled 是本次请求排队等冷却恢复累计的时长
	cooled time.Duration
	// rejectionUntil 是本次请求中因上游 403、协议错误码 7 而冷却的账户最早的恢复时刻
	rejectionUntil time.Time
	// fallbackAccountID 是本次请求中第一个被上游 403、协议错误码 7 拒绝且没有冷却，等待响应头满 protectedReplayLimit 后断开，或收到响应头后断开一次就换号的账户，没有其他账户可换时在它上面重试一次
	fallbackAccountID string
	// fallbackAccountLabel 是 fallbackAccountID 的账户标签
	fallbackAccountLabel string
	// fallbackRetried 表示已在 fallbackAccountID 上重试过
	fallbackRetried bool
	// idleOnly 表示下一次尝试只换到能立即使用的账户，没有时回到 fallbackAccountID，不排队
	idleOnly bool
	// failures 是本次请求中换号重试的非额度失败次数
	failures int
	// quotaFailures 是本次请求中因额度用尽换号重试的次数
	quotaFailures int
	// highDemandFailures 是本次请求中上游返回 503 后单独计数的换号次数
	highDemandFailures int
	// lastSwitchFailureAt 是上次准备换号时的失败时刻，用于满足最短换号间隔
	lastSwitchFailureAt time.Time
	// mediaNote 是最近一次尝试没有收到响应头就超时、且引用了 Drive 文件时附在错误后的说明
	mediaNote string
	// generation 是请求各次生成共用的重新生成次数与能否再次发送
	generation aistudio.GenerationState
}

// attemptOutcome 是失败尝试处理后的错误与换号决定
type attemptOutcome struct {
	err       error
	retryable bool
	// exhausted 表示错误可以换号重试而换号次数已用完
	exhausted     bool
	recoverWorker bool
	sameAccount   bool
	failedAt      time.Time
	accountID     string
	accountLabel  string
}

func (service *trackedService) buildMemberSelection(
	requestCtx context.Context,
	member preparedMember,
	resourceID string,
	selectionResourceID string,
	selectionAccountID string,
	allowedAccountIDs []string,
	buildRejected bool,
	buildNativeNonstream bool,
) (aistudio.AccountSelection, string, *aistudio.InlineMediaDriveRequiredError) {
	selection := aistudio.AccountSelection{
		ModelID: member.modelID, GoogleSearch: member.googleSearch, Method: "generateContent",
		AccountID: selectionAccountID, ResourceID: selectionResourceID,
		AllowedAccountIDs: allowedAccountIDs,
		RequestSize:       requestInputBytes(member.request),
	}
	if member.assistant {
		selection.PreferredAccountID = service.service.(aistudio.AssistantService).AssistantAccount(requestCtx, member.request)
	}
	if resourceID != "" || member.request.Config.SpeechConfig != nil && member.request.Config.SpeechConfig.Mode != "" {
		selection.PlaygroundOnly = true
	}
	if member.continuationRounds > 1 && (member.request.Config.MaxOutputTokens != nil || !aistudio.RequestNeedsBuild(member.request)) {
		selection.PlaygroundOnly = true
	}
	if !member.assistant && !selection.PlaygroundOnly && service.pool.BuildEnabled() && aistudio.RequestNeedsBuild(member.request) {
		selection.Channel = aistudio.ChannelBuild
	}
	fallbackReason := ""
	if member.request.Unary {
		switch {
		case member.assistant:
		case selection.PlaygroundOnly:
			fallbackReason = "请求包含 Playground 专用能力或文件引用"
		case selection.Channel != "":
		case !service.pool.BuildEnabled():
		case !buildNativeNonstream:
			fallbackReason = "Build 非流式优先选项已关闭"
		default:
			selection.PreferredChannel = aistudio.ChannelBuild
		}
	}
	if buildRejected {
		selection.PlaygroundOnly = true
		selection.PreferredChannel = ""
		fallbackReason = "Build 拒绝请求参数"
	}
	if !member.assistant && selection.Channel != aistudio.ChannelBuild &&
		service.pool.RoutingStrategy() != "round-robin" &&
		aistudio.RequestNeedsSyncDriveUpload(member.request.Contents, member.keepImages) {
		if preferred := service.pool.InlineMediaAccounts(member.request.Contents, selection.AllowedAccountIDs); len(preferred) > 0 {
			selection.PreferredAccountIDs = preferred
			selection.PreferIdlePage = true
		}
	}
	var driveRequired *aistudio.InlineMediaDriveRequiredError
	if !member.assistant && selection.Channel != aistudio.ChannelBuild && selectionAccountID == "" && resourceID == "" {
		selection.PreferDrive = aistudio.RequestPrefersDrive(member.request.Contents, member.keepImages)
		driveRequired = aistudio.RequestDriveRequirement(member.request.Contents, false)
		selection.RequireDrive = driveRequired != nil
		if member.keepImages && driveRequired == nil {
			driveRequired = aistudio.RequestDriveRequirement(member.request.Contents, true)
			selection.RequireInteractionDrive = driveRequired != nil
		}
	}
	if selectionResourceID == "" {
		selection.CopyResourceID = resourceID
	}
	return selection, fallbackReason, driveRequired
}

func (service *trackedService) generatePrepared(
	clientCtx context.Context,
	requestCtx context.Context,
	cancel context.CancelFunc,
	generationStartedAt time.Time,
	members []preparedMember,
	isGroup bool,
	resourceID string,
	destination chan<- aistudio.Event,
) {
	base := members[0]
	request := base.request
	requestedAccountID := strings.TrimSpace(request.AccountID)
	modelID := base.modelID
	unbound := requestedAccountID == "" && resourceID == ""
	fileBound := requestedAccountID == "" && resourceID != ""
	retry := &generateRetry{maxAttempts: 1, recoveredWorker: make(map[string]struct{}), buildOnly: base.buildOnly, continuesInteraction: request.PreviousInteractionID != ""}
	if unbound || fileBound {
		retry.maxAttempts = max(len(service.pool.EnabledAccounts()), 1)
	}
	retry.attempted = make(map[string]struct{}, retry.maxAttempts)
	requestCtx = aistudio.ContextWithGenerationState(requestCtx, &retry.generation, request.Tools)
	quotaHits := cmp.Or(request.QuotaHits, new(sync.Map))
	requestSize := requestInputBytes(request)
	fePolicy := service.currentFirstEventPolicy()
	buildNativeNonstream := service.buildNativeNonstream.Load()
	hedged := false
	var winner *generateAttempt
	var activity *upstreamActivity
	var err error
	copyFiles := false
	// bursting 是请求开始时成片断连的通道，settled 是请求非备用尝试用过的账户，broken 是其中前两个账户里首次尝试在这些通道上以连接断开失败的账户
	bursting := service.disconnects.bursting(modelID, generationStartedAt)
	var lastChannel aistudio.Channel
	settled, broken := make(map[string]struct{}), make(map[string]struct{})
	for attempt := 0; attempt < retry.maxAttempts; attempt++ {
		selectionAccountID := requestedAccountID
		recoveryID := retry.recoveryAccountID
		recoveringAccount := recoveryID != ""
		retry.recoveryAccountID = ""
		sameAccountID := retry.sameAccountID
		sameAccountQuotaErr := retry.sameAccountQuotaErr
		retry.sameAccountID = ""
		retry.sameAccountQuotaErr = nil
		selectionResourceID, copyResourceID := resourceID, ""
		if copyFiles {
			selectionResourceID, copyResourceID = "", resourceID
		}
		var allowedAccountIDs []string
		if sameAccountID != "" {
			allowedAccountIDs = []string{sameAccountID}
		} else if recoveringAccount && requestedAccountID == "" {
			// 内部 Worker 恢复用 AllowedAccountIDs 固定账户，避免写入 AccountID 跳过 MODEL_ACCOUNTS 限定
			allowedAccountIDs = []string{recoveryID}
		} else if (unbound || fileBound) && len(retry.attempted) > 0 {
			allowedAccountIDs = []string{}
			for _, accountID := range service.pool.EnabledAccounts() {
				if _, exists := retry.attempted[accountID]; !exists {
					allowedAccountIDs = append(allowedAccountIDs, accountID)
				}
			}
		}
		var selection aistudio.AccountSelection
		fallbackReason := ""
		var driveRequired *aistudio.InlineMediaDriveRequiredError
		var memberFallbacks []string
		if isGroup {
			memberOpts := make([]aistudio.AccountSelection, len(members))
			memberFallbacks = make([]string, len(members))
			for i, member := range members {
				opt, fb, dr := service.buildMemberSelection(requestCtx, member, resourceID, selectionResourceID, selectionAccountID, allowedAccountIDs, retry.buildRejection != nil, buildNativeNonstream)
				memberOpts[i] = opt
				memberFallbacks[i] = fb
				if driveRequired == nil && dr != nil {
					driveRequired = dr
				}
			}
			selection = aistudio.AccountSelection{
				Models:            memberOpts,
				Method:            "generateContent",
				AccountID:         selectionAccountID,
				ResourceID:        selectionResourceID,
				AllowedAccountIDs: allowedAccountIDs,
				RequestSize:       requestSize,
				CopyResourceID:    copyResourceID,
				PlaygroundOnly:    retry.buildRejection != nil,
			}
		} else {
			selection, fallbackReason, driveRequired = service.buildMemberSelection(requestCtx, base, resourceID, selectionResourceID, selectionAccountID, allowedAccountIDs, retry.buildRejection != nil, buildNativeNonstream)
		}
		selection.QuotaHits = quotaHits
		if len(retry.attempted) > 0 {
			service.requests.markQueued(request.ID, request.AccountID)
		}
		if !retry.lastSwitchFailureAt.IsZero() {
			hasCandidate := (!unbound && !fileBound) || len(selection.AllowedAccountIDs) > 0
			if hasCandidate {
				if _, checkErr := service.pool.ClassifyCandidates(requestCtx, selection, nil); checkErr != nil {
					hasCandidate = false
				}
			}
			if hasCandidate {
				waitErr := service.waitSwitchInterval(requestCtx, request.ID, retry.lastSwitchFailureAt)
				retry.lastSwitchFailureAt = time.Time{}
				if waitErr != nil {
					err = waitErr
					break
				}
			} else {
				retry.lastSwitchFailureAt = time.Time{}
			}
		}
		queueStartedAt := time.Now()
		queueWait := startWaitReporter(func(waited time.Duration) {
			service.requests.logRequestProgress(request.ID, "request", "WARN", "排队等待", "waited", waited, "model", modelID)
		})
		quotaFallback := selection.ResourceID == ""
		leaseCtx := requestCtx
		if mediaCount, _ := inlineMediaInput(request.Contents); resourceID != "" || mediaCount > 0 {
			leaseCtx = context.WithValue(requestCtx, pageReadyLeaseKey{}, true)
		}
		idleOnly := retry.idleOnly
		retry.idleOnly = false
		if idleOnly {
			leaseCtx = context.WithValue(leaseCtx, idleLeaseKey{}, true)
		}
		cooled := &retry.cooled
		if fileBound && !copyFiles {
			// 文件所属账户冷却时不等它恢复，改在包括它在内的全部账户中选择
			limit := cooldownQueueLimit
			cooled = &limit
		}
		lease, acquireErr := service.acquireWarmLease(leaseCtx, selection, quotaFallback, &retry.failures, cooled)
		var buildCooling *aistudio.AllCoolingError
		if acquireErr != nil && selection.Channel == aistudio.ChannelBuild && requestCtx.Err() == nil && !base.buildOnly &&
			(errors.Is(acquireErr, aistudio.ErrNoEligibleAccount) || errors.As(acquireErr, &buildCooling)) {
			// 没有账户能经 Build 服务时改用 Playground，Playground 无法表达的设置按其最接近的形式发送
			selection.Channel = ""
			fallbackReason = "Build 通道没有可用账户"
			lease, acquireErr = service.acquireWarmLease(leaseCtx, selection, quotaFallback, &retry.failures, &retry.cooled)
		}
		queueDelayed := queueWait.finish()
		if acquireErr == nil && selection.PreferredChannel == aistudio.ChannelBuild && lease.Channel() != aistudio.ChannelBuild {
			fallbackReason = "账户 Build 通道冷却或不支持此模型"
		}
		if acquireErr != nil {
			if idleOnly && requestCtx.Err() == nil && service.retryFallbackAccount(request.ID, modelID, retry, err) {
				continue
			}
			if sameAccountID != "" && unbound && requestCtx.Err() == nil {
				retry.attempted[sameAccountID] = struct{}{}
				if !service.countSwitchFailure(&retry.failures, &retry.quotaFailures, &retry.highDemandFailures, sameAccountQuotaErr) {
					err = sameAccountQuotaErr
					break
				}
				continue
			}
			if errors.Is(acquireErr, aistudio.ErrNoEligibleAccount) && service.awaitCatalogSync(requestCtx) {
				retry.maxAttempts++
				continue
			}
			var ownerCooling *aistudio.AllCoolingError
			if fileBound && !copyFiles && (errors.Is(acquireErr, aistudio.ErrNoEligibleAccount) || errors.As(acquireErr, &ownerCooling)) && requestCtx.Err() == nil {
				copyFiles = true
				retry.maxAttempts++
				continue
			}
			var cooling *aistudio.AllCoolingError
			limited := earliestQuotaHit(quotaHits)
			switch {
			case err != nil && !errors.Is(err, aistudio.ErrAccountCoolingDown) && aistudio.NoMoreEligibleAccounts(acquireErr):
			case driveRequired != nil && errors.Is(acquireErr, aistudio.ErrNoDriveAccount):
				driveRequired.QuotaExceeded = service.pool.DriveFull()
				err = driveRequired
			case retry.attemptFailure != nil && errors.As(acquireErr, &cooling):
				err = retry.attemptFailure
			case limited != nil && errors.As(acquireErr, &cooling):
				err = limited.allCooling(cooling)
			case limited != nil && aistudio.NoMoreEligibleAccounts(acquireErr):
				err = limited
			default:
				err = acquireErr
			}
			if recoveringAccount && unbound && requestCtx.Err() == nil {
				retry.attempted[recoveryID] = struct{}{}
				continue
			}
			if requestCtx.Err() == nil && service.retryFallbackAccount(request.ID, modelID, retry, err) {
				continue
			}
			break
		}
		err = nil
		pm, pmIndex := findMember(members, lease.ModelID())
		if isGroup {
			fallbackReason = memberFallbacks[pmIndex]
		}
		attemptModel := pm.modelID
		attemptRequest := pm.request
		attemptSelection := selection
		attemptSelection.GoogleSearch = pm.googleSearch
		accountLabel := lease.Account().Config.Label
		retry.attempted[lease.Account().ID] = struct{}{}
		service.markAttemptAccount(requestCtx, request.ID, attemptModel, lease)
		api.MarkAccessLogScheduled(requestCtx)
		if queueDelayed {
			service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "排队结束", "waited", time.Since(queueStartedAt))
		}
		service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "等待上游响应")
		attemptFirstEventTimeout := fePolicy.firstEventTimeout
		if attemptFirstEventTimeout > 0 && (unbound || fileBound) {
			canSwitch := int64(retry.failures) < service.maxAccountSwitches.Load()
			if canSwitch {
				copyRes := ""
				if fileBound && !copyFiles {
					copyRes = resourceID
				}
				_, canSwitch = service.classifySwitchableCandidates(requestCtx, selection, retry.attempted, copyRes)
			}
			if !canSwitch {
				attemptFirstEventTimeout = 0
			}
		}
		primary := service.startAttempt(requestCtx, attemptRequest, resourceID, attemptModel, fallbackReason, lease, attemptSelection, false, retry, attemptFirstEventTimeout)
		var plan *hedgePlan
		if pm.hedgeable && !primary.interaction.IsAgent() && !primary.replyTool && !hedged {
			if delay, ok := service.hedgeDelay(attemptModel, string(lease.Channel())); ok {
				fixed := resourceID != "" || requestedAccountID != ""
				plan = &hedgePlan{delay: delay, selections: service.hedgeSelections(selection, lease.Account().ID, fixed, retry.attempted)}
				plan.start = func(hedgeLease *aistudio.AccountLease, hedgeSelection aistudio.AccountSelection) *generateAttempt {
					hedged = true
					retry.attempted[hedgeLease.Account().ID] = struct{}{}
					hm, hmIdx := findMember(members, hedgeLease.ModelID())
					if isGroup {
						fallbackReason = memberFallbacks[hmIdx]
					}
					hedgeSelection.GoogleSearch = hm.googleSearch
					hedgeCtx := requestCtx
					if media, _ := primary.unansweredMedia(time.Now()); media != nil && hedgeLease.Account().ID == primary.lease.Account().ID {
						hedgeCtx = aistudio.ContextWithoutInlineMedia(requestCtx, media.files)
					}
					hedgeFirstEventTimeout := fePolicy.firstEventTimeout
					if hedgeFirstEventTimeout > 0 && (unbound || fileBound) {
						canSwitch := int64(retry.failures) < service.maxAccountSwitches.Load()
						if canSwitch {
							copyRes := ""
							if fileBound && !copyFiles {
								copyRes = resourceID
							}
							_, canSwitch = service.classifySwitchableCandidates(requestCtx, selection, retry.attempted, copyRes)
						}
						if !canSwitch {
							hedgeFirstEventTimeout = 0
						}
					}
					return service.startAttempt(hedgeCtx, hm.request, resourceID, hm.modelID, fallbackReason, hedgeLease, hedgeSelection, true, retry, hedgeFirstEventTimeout)
				}
			}
		}
		var last attemptOutcome
		winner = service.awaitFirstEvent(requestCtx, request, attemptModel, primary, plan, func(failed *generateAttempt, sameAccountPending bool) {
			activity = failed.activity
			failedModel := attemptModel
			if chosen := failed.serving.Load().ModelID(); chosen != "" {
				failedModel = chosen
			}
			outcome := service.settleAttempt(requestCtx, request.ID, failedModel, failed, retry, !sameAccountPending)
			// 原请求以可重试的错误失败后，备用请求被拒不结束整个请求，换号次数用完时照常结束
			if !failed.hedge || !last.retryable || outcome.retryable || outcome.exhausted {
				last = outcome
			}
			lastChannel = failed.serving.Load().Channel()
			if _, seen := settled[last.accountID]; !failed.hedge && !seen {
				settled[last.accountID] = struct{}{}
				if len(settled) <= 2 && bursting[lastChannel] && disconnected(last.err) {
					broken[last.accountID] = struct{}{}
				}
			}
		})
		var speed *streamSpeedTracker
		if winner != nil {
			winnerModel := attemptModel
			if chosen := winner.serving.Load().ModelID(); chosen != "" {
				winnerModel = chosen
			}
			activity = winner.activity
			if winner.hedge {
				service.markAttemptAccount(requestCtx, request.ID, winnerModel, winner.serving.Load())
			}
			var firstOutput int64
			if usage := winner.first.FrameUsage; usage != nil {
				firstOutput = usage.OutputTokens + usage.ReasoningTokens
			}
			api.SetAccessLogFirstEvent(requestCtx, winner.firstAt.Sub(generationStartedAt), firstOutput)
			speed = &streamSpeedTracker{startedAt: generationStartedAt}
			speed.observe(winner.first, winner.firstAt)
			api.SetAccessLogTarget(requestCtx, cmp.Or(winner.first.ProviderModel, winnerModel), winner.serving.Load().Account().Config.Label)
			if request.Unary {
				service.requests.markData(request.ID, winner.firstAt)
				collected, collectErr := collectGenerateEventsTracked(requestCtx, winner.source, speed, func(at time.Time) {
					service.requests.markData(request.ID, at)
				}, func(waited time.Duration, events []aistudio.Event) {
					reasoning, content := 0, 0
					for _, event := range events {
						switch event.Kind {
						case aistudio.EventReasoning:
							reasoning++
						case aistudio.EventText:
							content++
						}
					}
					service.requests.logRequestProgress(request.ID, winner.accountLabel, "INFO", "收集完整响应",
						append([]any{"waited", waited, "reasoning_events", reasoning, "text_events", content, "model", winnerModel}, winner.activity.logFields(time.Now())...)...)
				})
				if collectErr != nil {
					winner.err = collectErr
					switch {
					case !winner.settled:
						last = service.settleAttempt(requestCtx, request.ID, winnerModel, winner, retry, true)
					case winner.quota != nil:
						last = attemptOutcome{err: winner.quota}
					default:
						last = attemptOutcome{err: collectErr}
					}
					winner = nil
					speed = nil
				} else {
					speed.sealed = true
					winner.source = collected
				}
			}
		}
		if winner != nil {
			winner.speed = speed
			winnerModel := attemptModel
			if chosen := winner.serving.Load().ModelID(); chosen != "" {
				winnerModel = chosen
			}
			service.proxies.ReportSuccess(winner.proxy)
			service.disconnects.record(winnerModel, winner.serving.Load().Channel(), false, time.Now())
			if retry.buildRejection != nil {
				service.coolRejectedBuild(request.ID, retry.buildRejection, winnerModel, winner.accountLabel)
			}
			break
		}
		err = last.err
		if !last.retryable {
			break
		}
		if len(broken) == 2 {
			service.requests.logRequestProgress(request.ID, last.accountLabel, "WARN", "同模型同通道最近两个请求都因连接断开失败，本请求也连续两次连接断开，停止重试", attemptFields(modelID, err)...)
			break
		}
		if last.recoverWorker {
			retry.recoveryAccountID = last.accountID
			delete(retry.attempted, last.accountID)
			retry.maxAttempts++
		}
		if attempt+1 == retry.maxAttempts {
			if service.retryFallbackAccount(request.ID, modelID, retry, err) {
				continue
			}
			break
		}
		if last.recoverWorker && errors.Is(err, aistudio.ErrProtectedTransport) {
			service.requests.logRequestProgress(request.ID, last.accountLabel, "WARN", "受保护请求网络错误，同账户重放当前请求", attemptFields(modelID, err)...)
			continue
		}
		if last.recoverWorker {
			service.requests.logRequestProgress(request.ID, last.accountLabel, "WARN", "WAA Worker 重建，重放当前请求", attemptFields(modelID, err)...)
			continue
		}
		if !last.sameAccount {
			if unbound || fileBound {
				copyRes := ""
				if fileBound && !copyFiles {
					copyRes = resourceID
				}
				eligible, usable := service.classifySwitchableCandidates(requestCtx, selection, retry.attempted, copyRes)
				if !eligible || (!usable && earliestQuotaHit(quotaHits) == nil) {
					if service.retryFallbackAccount(request.ID, modelID, retry, err) {
						continue
					}
					break
				}
				if !usable {
					// 剩余合格账户均处于超过排队上限的冷却期：继续下一轮由 acquireWarmLease 合并最早额度恢复时间，不误报账号切换。
					continue
				}
			}
			retry.lastSwitchFailureAt = last.failedAt
		}
		service.requests.logRequestProgress(request.ID, last.accountLabel, "WARN", "账号切换", attemptFields(modelID, err)...)
	}
	if winner == nil {
		if disconnected(err) {
			service.disconnects.record(modelID, lastChannel, true, time.Now())
		}
		if activity != nil {
			api.SetAccessLogUpstreamBytes(requestCtx, activity.bytes.Load())
		}
		var quota *quotaCooldownError
		// 续写轮换号时已计入其他账户恢复时刻的错误可能早于本次请求各账户撞限的恢复时刻
		if errors.As(err, &quota) {
			if hit := earliestQuotaHit(quotaHits); !quota.until.Before(hit.until) {
				err = hit
			}
		}
		err = accountsUnavailable(endedRequestError(requestCtx, err), retry.rejectionUntil)
		if retry.mediaNote != "" && errors.Is(err, context.DeadlineExceeded) {
			err = &unansweredMediaError{err: err, note: retry.mediaNote}
		}
		api.SetAccessLogError(requestCtx, err)
		service.requests.finish(request.ID, finalRequestState(err))
		select {
		case destination <- aistudio.Event{Kind: aistudio.EventError, Err: err}:
		case <-clientCtx.Done():
		}
		cancel()
		close(destination)
		return
	}
	winnerModel := modelID
	if chosen := winner.serving.Load().ModelID(); chosen != "" {
		winnerModel = chosen
	}
	if isGroup && winner.first.ProviderModel == "" {
		winner.first.ProviderModel = winnerModel
	}
	service.forwardEvents(
		clientCtx, requestCtx, func() { winner.cancel(); cancel() }, request.ID,
		winner, destination, winnerModel,
	)
}

// classifySwitchableCandidates 检查尚未尝试的启用账户中，是否还存在符合本次选择（含模型权益、渠道与 MODEL_ACCOUNTS 限制）的候选账户。
// eligible 表示至少存在 1 个合格账户（含冷却中）；usable 表示至少存在 1 个当前可用或处于可排队短冷却期（<= cooldownQueueLimit）的账户。
func (service *trackedService) classifySwitchableCandidates(
	ctx context.Context,
	base aistudio.AccountSelection,
	attempted map[string]struct{},
	copyResourceID string,
) (eligible bool, usable bool) {
	enabled := service.pool.EnabledAccounts()
	remaining := make([]string, 0, len(enabled))
	for _, id := range enabled {
		if _, tried := attempted[id]; !tried {
			remaining = append(remaining, id)
		}
	}
	if len(remaining) == 0 {
		return false, false
	}
	probe := base
	probe.AccountID = ""
	probe.AllowedAccountIDs = remaining
	if copyResourceID != "" {
		probe.ResourceID = ""
		probe.CopyResourceID = copyResourceID
	}
	if len(probe.Models) > 0 {
		models := make([]aistudio.AccountSelection, len(probe.Models))
		for i, m := range probe.Models {
			m.AccountID = ""
			m.AllowedAccountIDs = remaining
			if copyResourceID != "" {
				m.ResourceID = ""
				m.CopyResourceID = copyResourceID
			}
			models[i] = m
		}
		probe.Models = models
	}
	groups, err := service.pool.ClassifyCandidates(ctx, probe, nil)
	if err != nil || !groups.Eligible {
		return false, false
	}
	available := len(groups.WarmReady) + len(groups.StandbyReady) + len(groups.WarmAvailable) + len(groups.StandbyBusy) + len(groups.WarmBusy)
	waitable := !groups.EarliestCooldown.Until.IsZero() && time.Until(groups.EarliestCooldown.Until) <= cooldownQueueLimit
	return true, available > 0 || waitable
}

// markAttemptAccount 把访问日志与活动请求的执行账户与通道记为该租约
func (service *trackedService) markAttemptAccount(requestCtx context.Context, requestID, modelID string, lease *aistudio.AccountLease) {
	label := lease.Account().Config.Label
	api.SetAccessLogChannel(requestCtx, string(lease.Channel()))
	api.SetAccessLogTarget(requestCtx, modelID, label)
	service.requests.markRunning(requestID, lease.Account().ID, label)
	service.requests.markChannel(requestID, string(lease.Channel()))
}

// accountLabel 返回账户的显示标签，账户已不在账户池时返回账户 ID
func (service *trackedService) accountLabel(accountID string) string {
	for _, status := range service.pool.Status() {
		if status.ID == accountID {
			return status.Label
		}
	}
	return accountID
}

// startAttempt 在租约账户上准备并发送请求，后台等待首事件，结束时关闭 done；retry 给出请求已用掉的换号次数与已尝试的账户，只在返回前读取
func (service *trackedService) startAttempt(
	requestCtx context.Context,
	request aistudio.GenerateRequest,
	resourceID string,
	modelID string,
	fallbackReason string,
	lease *aistudio.AccountLease,
	selection aistudio.AccountSelection,
	hedge bool,
	retry *generateRetry,
	firstEventTimeout time.Duration,
) *generateAttempt {
	retry.generation.Restart()
	unbound := strings.TrimSpace(request.AccountID) == "" && resourceID == ""
	request.AccountID = lease.Account().ID
	interaction := lease.InteractionRoute(modelID)
	replyTool := lease.ReplyToolActive(request, modelID)
	attempt := &generateAttempt{
		lease: lease, selection: selection, hedge: hedge, unbound: unbound, accountLabel: lease.Account().Config.Label,
		proxy: service.proxies.Binding(request.AccountID), workerGeneration: service.workers.WorkerGeneration(request.AccountID),
		startedAt: time.Now(), activity: &upstreamActivity{}, done: make(chan struct{}), interaction: interaction, replyTool: replyTool,
		tried: make(map[string]struct{}), lost: make(map[string]struct{}), failures: retry.failures, startFailures: retry.failures, quotaFailures: retry.quotaFailures, startQuotaFailures: retry.quotaFailures,
		highDemandFailures: retry.highDemandFailures, startHighDemandFailures: retry.highDemandFailures,
	}
	attempt.servedAt = attempt.startedAt
	maps.Copy(attempt.tried, retry.attempted)
	attempt.serving.Store(lease)
	attemptCtx, cancel := context.WithCancelCause(requestCtx)
	attempt.cancel = func() { cancel(context.Canceled) }
	if firstEventTimeout > 0 && !request.Background && !attempt.interaction.IsAgent() {
		timeout := firstEventTimeout
		var mu sync.Mutex
		stopped := false
		timer := time.AfterFunc(timeout, func() {
			mu.Lock()
			defer mu.Unlock()
			if !stopped {
				cancel(&firstEventTimeoutError{timeout: timeout})
			}
		})
		attempt.stopFirstEvent = func() {
			mu.Lock()
			stopped = true
			timer.Stop()
			mu.Unlock()
		}
	}
	go func() {
		defer close(attempt.done)
		service.runAttempt(attemptCtx, request, resourceID, modelID, fallbackReason, attempt)
	}()
	return attempt
}

// runAttempt 复制文件引用、上传内联附件、发送请求并等待首事件，结果写入 attempt
func (service *trackedService) runAttempt(
	ctx context.Context,
	request aistudio.GenerateRequest,
	resourceID string,
	modelID string,
	fallbackReason string,
	attempt *generateAttempt,
) {
	if attempt.stopFirstEvent != nil {
		defer attempt.stopFirstEvent()
	}
	lease, accountLabel := attempt.lease, attempt.accountLabel
	servingLabel := func() string { return attempt.serving.Load().Account().Config.Label }
	if attempt.interaction.IsAgent() {
		// agent 后台任务只发送 AgentInput 选出的内容，其余轮次的文件不复制、附件不上传
		request.Contents = aistudio.AgentInput(request.Contents, request.PreviousInteractionID != "")
	}
	originalContents := request.Contents
	ctx = aistudio.ContextWithAccountLease(ctx, lease)
	ctx = aistudio.ContextWithPageModel(ctx, modelID)
	ctx = aistudio.ContextWithUpstreamModeObserver(ctx, service.upstreamModeObserver(request.ID, lease, fallbackReason))
	var err error
	copiedFileCount := 0
	if resourceID != "" {
		request.Contents, attempt.copies, err = service.service.(interface {
			CopyFileReferencesToLease(context.Context, *aistudio.AccountLease, []aistudio.Content) ([]aistudio.Content, *aistudio.TemporaryFileCopies, error)
		}).CopyFileReferencesToLease(ctx, lease, originalContents)
		if err == nil {
			copiedFileCount = attempt.copies.Count()
		}
	}
	mediaCount, mediaBytes := inlineMediaInput(request.Contents)
	if attempt.unbound {
		if mediaCount == 0 {
			ctx = aistudio.ContextWithContinuationAccounts(ctx, func(roundCtx context.Context, err error) (context.Context, error) {
				return service.continuationAccount(roundCtx, request.ID, modelID, attempt, attempt.tried, err)
			})
		}
		ctx = aistudio.ContextWithRegenerationAccounts(ctx, func(roundCtx context.Context, err error, delivered bool) (context.Context, error) {
			if delivered && mediaCount > 0 {
				// 附件已上传到当前账户，途中不换号
				return nil, aistudio.ErrNoEligibleAccount
			}
			return service.regenerationAccount(roundCtx, request.ID, modelID, attempt, err, delivered)
		})
	}
	var asyncUploadGate *aistudio.AsyncUploadGate
	if err == nil && mediaCount > 0 {
		asyncUploadGate = aistudio.NewAsyncUploadGate()
		defer asyncUploadGate.Abort()
		ctx = aistudio.ContextWithAsyncUploadGate(ctx, asyncUploadGate)
		uploadStartedAt := time.Now()
		var mediaTiming aistudio.InlineMediaTiming
		uploadCtx := aistudio.ContextWithInlineMediaTiming(ctx, &mediaTiming)
		request.Contents, attempt.copies, err = service.service.(interface {
			UploadInlineMediaToLease(context.Context, *aistudio.AccountLease, []aistudio.Content, *aistudio.TemporaryFileCopies, bool) ([]aistudio.Content, *aistudio.TemporaryFileCopies, error)
		}).UploadInlineMediaToLease(uploadCtx, lease, request.Contents, attempt.copies, attempt.interaction.IsInteraction())
		mediaFields := []any{
			"attachments", mediaCount,
			"bytes", fmt.Sprintf("%d B", mediaBytes),
			"duration", time.Since(uploadStartedAt),
			"token_folder", mediaTiming.TokenFolder,
			"media_upload", mediaTiming.Upload,
			"reused", mediaTiming.Reused,
			"uploaded", mediaTiming.Uploaded,
		}
		if err == nil {
			service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "内联附件处理完成", mediaFields...)
		} else {
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "内联附件处理失败", append(mediaFields, "error", err)...)
		}
	}
	if err == nil {
		err = service.workers.awaitStartup(ctx, lease)
	}
	prepareStartedAt := time.Now()
	prepareTiming := newRequestPreparationTiming(prepareStartedAt)
	prepareWait := startWaitReporter(func(waited time.Duration) {
		current, _, _ := prepareTiming.snapshot(time.Now())
		service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "请求准备等待", "waited", waited, "current_step", current, "model", modelID)
	})
	ctx = aistudio.ContextWithStreamActivityObserver(ctx, attempt.activity.observe)
	ctx = aistudio.ContextWithUpstreamEventObserver(ctx, func() {
		if !attempt.answering.Swap(true) && attempt.stopFirstEvent != nil {
			attempt.stopFirstEvent()
		}
	})
	ctx = aistudio.ContextWithRegenerationObserver(ctx, func(regenerated int, reason string) {
		service.requests.logRequestProgress(request.ID, servingLabel(), "WARN", "重新生成", "attempt", regenerated, "model", modelID, "reason", reason)
	})
	ctx = aistudio.ContextWithReplyToolBypassObserver(ctx, func() {
		service.requests.logRequestProgress(request.ID, servingLabel(), "INFO", "模型没有使用回复工具", "model", modelID)
	})
	ctx = aistudio.ContextWithReplyToolObserver(ctx, aistudio.ReplyToolObserver{
		OnActive: func(enabled bool) {
			api.SetAccessLogReplyTool(ctx, enabled)
		},
		OnCall: func() {
			api.AddAccessLogReplyToolCall(ctx)
		},
		OnContinuation: func() {
			api.AddAccessLogReplyToolContinuation(ctx)
		},
	})
	ctx = aistudio.ContextWithRequestPhaseObserver(ctx, prepareTiming.observe)
	if files, userFiles := aistudio.InlineMediaFiles(request.Contents); len(files) > 0 || userFiles {
		attempt.media.Store(&attemptMedia{files: files, userFiles: userFiles, timing: prepareTiming})
	}
	if err == nil {
		attempt.source, err = service.service.Generate(ctx, request)
	}
	if err == nil && copiedFileCount > 0 {
		sourceLabels := make([]string, 0, len(attempt.copies.SourceAccountIDs()))
		for _, sourceID := range attempt.copies.SourceAccountIDs() {
			sourceLabels = append(sourceLabels, service.accountLabel(sourceID))
		}
		service.requests.log(accountLabel, "INFO", "文件引用复制", "from_accounts", strings.Join(sourceLabels, ","), "files", copiedFileCount)
	}
	prepareElapsed := time.Since(prepareStartedAt)
	if prepareWait.finish() {
		_, waa, responseHeader := prepareTiming.snapshot(time.Now())
		service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "请求准备结束",
			"waited", prepareElapsed, "waa", waa, "response_headers", responseHeader, "model", modelID)
	}
	if err == nil {
		upstreamStartedAt := time.Now()
		firstEventDelayed := false
		attempt.first, err = firstGenerateEvent(ctx, attempt.source, func(waited time.Duration) {
			firstEventDelayed = true
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "上游首事件等待",
				append([]any{"waited", waited, "model", modelID}, attempt.activity.logFields(time.Now())...)...)
		})
		attempt.firstAt = time.Now()
		if firstEventDelayed && err == nil {
			service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "上游首事件到达",
				"waited", time.Since(upstreamStartedAt), "first_event", attempt.first.Kind, "model", modelID)
		}
	}
	if attempt.stopFirstEvent != nil {
		attempt.stopFirstEvent()
	}
	var timedOut *firstEventTimeoutError
	if errors.As(context.Cause(ctx), &timedOut) {
		var rpcErr *aistudio.RPCError
		if err == nil || !errors.As(err, &rpcErr) {
			if err == nil && attempt.source != nil {
				for range attempt.source {
				}
				attempt.source = nil
			}
			err = timedOut
		}
	}
	if asyncUploadGate != nil && err == nil {
		asyncUploadGate.Release()
	}
	_, _, attempt.headerWait = prepareTiming.snapshot(time.Now())
	if media := attempt.media.Load(); err == nil && media != nil {
		service.mediaWaits.clear(media.files)
	}
	attempt.err = err
}

// upstreamModeObserver 返回把租约账户的上游调用方式记入请求日志的观察函数，回退流式时附上 fallbackReason
func (service *trackedService) upstreamModeObserver(requestID string, lease *aistudio.AccountLease, fallbackReason string) func(string, string, int, string) {
	accountLabel := lease.Account().Config.Label
	return func(method, mode string, round int, reason string) {
		level, message := "INFO", "上游调用"
		attrs := []any{"channel", lease.Channel(), "mode", mode, "rpc", method}
		if round > 0 {
			attrs = append(attrs, "continuation", round)
		}
		if reason != "" && service.pool.BuildEnabled() {
			level, message = "WARN", "上游调用回退流式"
			if fallbackReason != "" {
				reason = fallbackReason + "; " + reason
			}
			attrs = append(attrs, "reason", reason)
		}
		service.requests.logRequestProgress(requestID, accountLabel, level, message, attrs...)
	}
}

// continuationAccount 在续写轮或重新生成被账户拒绝后记录尝试、按需冷却并释放当前租约，换取未失败账户的新租约与上下文
// 换号计数同时校验非额度与额度上限，超限时返回 ErrNoEligibleAccount
func (service *trackedService) continuationAccount(ctx context.Context, requestID string, modelID string, attempt *generateAttempt, failed map[string]struct{}, err error) (context.Context, error) {
	current := attempt.serving.Load()
	recordServingFailure(ctx, modelID, attempt, err)
	attempt.settled = true
	failed[current.Account().ID] = struct{}{}
	delete(attempt.lost, current.Account().ID)
	// 之前的账户撞限不是当前账户失败的原因
	attempt.quota = nil
	if _, stateErr := service.settleAccountFailure(ctx, requestID, modelID, current, err); stateErr != nil {
		return nil, stateErr
	}
	if cooldown, quota := aistudio.QuotaCooldownForError(err, time.Now()); quota {
		until, stateErr := service.markQuotaCooldown(requestID, modelID, current, cooldown)
		if stateErr != nil {
			return nil, stateErr
		}
		if !until.IsZero() {
			recordQuotaHit(attempt.selection.QuotaHits, current.Account().ID, &quotaCooldownError{err: err, reason: cooldown.Reason, until: until})
			attempt.quota = earliestQuotaHit(attempt.selection.QuotaHits)
		}
	}
	if releaseErr := current.Release(); releaseErr != nil {
		return nil, releaseErr
	}
	if !service.countSwitchFailure(&attempt.failures, &attempt.quotaFailures, &attempt.highDemandFailures, err) {
		return nil, aistudio.ErrNoEligibleAccount
	}
	if waitErr := service.waitSwitchInterval(ctx, requestID, time.Now()); waitErr != nil {
		return nil, waitErr
	}
	selection := service.continuationSelection(modelID, attempt, failed)
	if len(attempt.lost) > 0 && len(service.idleAccounts(ctx, selection)) == 0 {
		for accountID := range attempt.lost {
			delete(failed, accountID)
		}
		clear(attempt.lost)
		selection = service.continuationSelection(modelID, attempt, failed)
	}
	lease, acquireErr := service.acquireWarmLease(ctx, selection, false, &attempt.failures, new(time.Duration))
	if acquireErr != nil {
		if aistudio.NoMoreEligibleAccounts(acquireErr) {
			return nil, aistudio.ErrNoEligibleAccount
		}
		var others *aistudio.AllCoolingError
		if attempt.quota != nil && errors.As(acquireErr, &others) {
			others = attempt.quota.allCooling(others)
			attempt.quota = &quotaCooldownError{err: others, reason: others.Reason, until: others.Until}
			return nil, aistudio.ErrNoEligibleAccount
		}
		return nil, acquireErr
	}
	return service.serveFrom(ctx, requestID, modelID, attempt, lease, err), nil
}

// regenerationAccount 在连接断开、上游 5xx 或 404 后换到能立即使用的另一个账户，取得新租约后才归还当前租约；没有这样的账户或换号次数用完时返回 ErrNoEligibleAccount
// delivered 为 false 时调用方还没有收到事件，有其他账户时返回 err，由 generatePrepared 换号
func (service *trackedService) regenerationAccount(ctx context.Context, requestID string, modelID string, attempt *generateAttempt, err error, delivered bool) (context.Context, error) {
	current := attempt.serving.Load()
	attempt.tried[current.Account().ID] = struct{}{}
	failures, quotaFailures, highDemandFailures := attempt.failures, attempt.quotaFailures, attempt.highDemandFailures
	if !service.countSwitchFailure(&failures, &quotaFailures, &highDemandFailures, err) {
		return nil, aistudio.ErrNoEligibleAccount
	}
	selection := service.continuationSelection(modelID, attempt, attempt.tried)
	if selection.AllowedAccountIDs = service.idleAccounts(ctx, selection); len(selection.AllowedAccountIDs) == 0 {
		return nil, aistudio.ErrNoEligibleAccount
	}
	if !delivered {
		attempt.handedOver = true
		return nil, err
	}
	if waitErr := service.waitSwitchInterval(ctx, requestID, time.Now()); waitErr != nil {
		return nil, waitErr
	}
	lease, acquireErr := service.acquireWarmLease(context.WithValue(ctx, idleLeaseKey{}, true), selection, false, &failures, new(time.Duration))
	if acquireErr != nil {
		return nil, cmp.Or(ctx.Err(), aistudio.ErrNoEligibleAccount)
	}
	attempt.failures, attempt.quotaFailures, attempt.highDemandFailures = failures, quotaFailures, highDemandFailures
	attempt.lost[current.Account().ID] = struct{}{}
	recordServingFailure(ctx, modelID, attempt, err)
	if label := current.Account().Config.Label; proxyNetworkError(ctx, err) {
		service.reportProxyFailure(service.proxies.Binding(current.Account().ID), label, err)
	}
	next := service.serveFrom(ctx, requestID, modelID, attempt, lease, err)
	if releaseErr := current.Release(); releaseErr != nil {
		service.requests.log(current.Account().Config.Label, "WARN", "账户租约释放失败", "error", releaseErr)
	}
	return next, nil
}

// idleAccounts 返回 selection 中有空闲槽位的账户：已有 Worker 的，没有时为可以立即启动 Worker 的
func (service *trackedService) idleAccounts(ctx context.Context, selection aistudio.AccountSelection) []string {
	groups, err := service.pool.ClassifyCandidates(ctx, selection, service.workers.ReadyWarmAccountIDs())
	if err != nil {
		return nil
	}
	if warm := append(groups.WarmReady, groups.WarmAvailable...); len(warm) > 0 {
		return warm
	}
	if len(service.workers.WarmAccountIDs()) >= service.workers.activeLimit() && service.workers.idleWarmVictim("") == "" {
		return nil
	}
	standby, _ := service.workers.runtimeAvailable(groups.StandbyReady)
	return standby
}

// continuationSelection 返回生成途中换号的选号条件，跳过 tried 中的账户
func (service *trackedService) continuationSelection(modelID string, attempt *generateAttempt, tried map[string]struct{}) aistudio.AccountSelection {
	selection := aistudio.AccountSelection{ModelID: modelID, GoogleSearch: attempt.selection.GoogleSearch || attempt.lease.GoogleSearch(), Method: "generateContent", PlaygroundOnly: true, AllowedAccountIDs: []string{}}
	for _, accountID := range service.pool.EnabledAccounts() {
		if _, exists := tried[accountID]; !exists {
			selection.AllowedAccountIDs = append(selection.AllowedAccountIDs, accountID)
		}
	}
	return selection
}

// recordServingFailure 把当前账户在生成途中的失败记入请求的尝试
func recordServingFailure(ctx context.Context, modelID string, attempt *generateAttempt, err error) {
	current := attempt.serving.Load()
	api.AddAccessLogAttempt(ctx, api.RequestAttempt{
		Account: current.Account().Config.Label, Tier: current.BenefitTier().String(), Model: modelID, Channel: string(current.Channel()), Error: err.Error(),
		DurationMS: time.Since(attempt.servedAt).Milliseconds(), Hedge: attempt.hedge,
	})
}

// serveFrom 让 lease 的账户接替当前账户继续生成，返回带新租约的上下文，cause 是换号原因
func (service *trackedService) serveFrom(ctx context.Context, requestID string, modelID string, attempt *generateAttempt, lease *aistudio.AccountLease, cause error) context.Context {
	previous := attempt.serving.Swap(lease)
	attempt.servedAt, attempt.switchedTo, attempt.settled, attempt.handedOver = time.Now(), append(attempt.switchedTo, lease.Account().ID), false, false
	service.requests.logRequestProgress(requestID, previous.Account().Config.Label, "WARN", "账号切换", attemptFields(modelID, cause)...)
	service.markAttemptAccount(ctx, requestID, modelID, lease)
	next := aistudio.ContextWithAccountLease(ctx, lease)
	return aistudio.ContextWithUpstreamModeObserver(next, service.upstreamModeObserver(requestID, lease, ""))
}

// markQuotaCooldown 以收到失败的时刻按额度失败冷却租约账户在该模型、搜索或全局范围上的调度，冷却改变时记入请求日志，返回该范围生效的恢复时刻
func (service *trackedService) markQuotaCooldown(requestID, modelID string, lease *aistudio.AccountLease, cooldown aistudio.QuotaCooldown) (time.Time, error) {
	scope := lease.CooldownScope(modelID)
	scopeLabel := scope
	if cooldown.SearchOnly {
		scope, scopeLabel = aistudio.SearchCooldownScope, "搜索"
	} else if cooldown.Global {
		scope, scopeLabel = "", "全局"
	}
	until, changed, err := service.pool.MarkQuotaCooldownIfGeneration(lease.Account().ID, scope, lease.ModelAccessGeneration(), time.Now(), cooldown)
	if err == nil && changed {
		service.requests.logRequestProgress(requestID, lease.Account().Config.Label, "WARN", "账号冷却",
			"kind", cooldown.Kind, "scope", scopeLabel, "until", until.Local().Format(time.RFC3339))
	}
	return until, err
}

// quotaCooldownError 是一个账户的额度失败，带它的冷却原因与恢复时刻
type quotaCooldownError struct {
	err    error
	reason string
	until  time.Time
}

// recordQuotaHit 把账户的额度失败记入本次请求撞限的账户，该账户上次的冷却还没结束时保留恢复较早的一次
func recordQuotaHit(hits *sync.Map, accountID string, failure *quotaCooldownError) {
	last, exists := hits.Load(accountID)
	if !exists || !last.(*quotaCooldownError).until.After(time.Now()) || failure.until.Before(last.(*quotaCooldownError).until) {
		hits.Store(accountID, failure)
	}
}

// earliestQuotaHit 返回本次请求撞限的账户中最早恢复的一个，没有撞限时返回 nil
func earliestQuotaHit(hits *sync.Map) (earliest *quotaCooldownError) {
	hits.Range(func(_, hit any) bool {
		if failure := hit.(*quotaCooldownError); earliest == nil || failure.until.Before(earliest.until) {
			earliest = failure
		}
		return true
	})
	return earliest
}

// allCooling 返回该账户额度失败、其余账户都在冷却时的错误，原因与恢复时刻取自其中最早恢复的额度冷却
func (err *quotaCooldownError) allCooling(others *aistudio.AllCoolingError) *aistudio.AllCoolingError {
	if others.HTTPStatus() == http.StatusTooManyRequests && others.Until.Before(err.until) {
		return others
	}
	return &aistudio.AllCoolingError{ModelID: others.ModelID, Until: err.until, Reason: err.reason}
}

func (err *quotaCooldownError) Error() string {
	return err.err.Error()
}

func (err *quotaCooldownError) Unwrap() error {
	return err.err
}

// RetryAt 返回该账户的冷却恢复时刻
func (err *quotaCooldownError) RetryAt(time.Time) time.Time {
	return err.until
}

// keepFallback 记下没有其他账户可换时重试的账户，已记下或已重试过时不变
func (retry *generateRetry) keepFallback(accountID string, accountLabel string) {
	if !retry.fallbackRetried && retry.fallbackAccountID == "" {
		retry.fallbackAccountID, retry.fallbackAccountLabel = accountID, accountLabel
	}
}

// retryFallbackAccount 在没有其他账户可换、重新生成次数没有用完时把 fallbackAccountID 排为下一次尝试，返回是否已排入
func (service *trackedService) retryFallbackAccount(requestID string, modelID string, retry *generateRetry, err error) bool {
	accountID := retry.fallbackAccountID
	if accountID == "" || retry.generation.Exhausted() {
		return false
	}
	retry.recoveryAccountID = accountID
	delete(retry.attempted, accountID)
	retry.maxAttempts++
	service.requests.logRequestProgress(requestID, retry.fallbackAccountLabel, "WARN", "没有其他账户可换，同账户重试当前请求", attemptFields(modelID, err)...)
	retry.fallbackAccountID, retry.fallbackAccountLabel, retry.fallbackRetried = "", "", true
	return true
}

// accountsUnavailableError 是最后一次失败为上游暂时拒绝账户（403、协议错误码 7）或认证失败（401）的请求交给客户端的 503
type accountsUnavailableError struct {
	rpc   *aistudio.RPCError
	err   error
	until time.Time
}

// accountsUnavailable 把最后一次失败为上游 403 协议错误码 7 或 401 的错误改为 503，until 为被拒账户最早的冷却恢复时刻；其余错误原样返回
func accountsUnavailable(err error, until time.Time) error {
	var rpcError *aistudio.RPCError
	if !errors.As(err, &rpcError) {
		return err
	}
	if _, rejected := aistudio.AccountRejectionCooldown(err); !rejected && aistudio.RestrictionDenial(err) == nil && rpcError.StatusCode != http.StatusUnauthorized {
		return err
	}
	return &accountsUnavailableError{rpc: rpcError, err: err, until: until}
}

// Error 返回上游方法、gRPC 状态名、协议错误码与原因
func (err *accountsUnavailableError) Error() string {
	return err.rpc.StatusError()
}

func (err *accountsUnavailableError) Unwrap() error {
	return err.err
}

func (err *accountsUnavailableError) HTTPStatus() int {
	return http.StatusServiceUnavailable
}

// ErrorCode 返回 OpenAI 兼容的账户暂时不可用错误代码
func (err *accountsUnavailableError) ErrorCode() string {
	return "account_unavailable"
}

// RetryAt 返回被拒账户最早的冷却恢复时刻，晚于 cooldownQueueLimit 时返回零值
func (err *accountsUnavailableError) RetryAt(now time.Time) time.Time {
	if err.until.Sub(now) > cooldownQueueLimit {
		return time.Time{}
	}
	return err.until
}

// settleAttempt 处理失败的尝试：在正在生成回答的账户上记录访问日志、冷却与认证失败，释放其租约，mayRecover 为真时按需重建 Worker
func (service *trackedService) settleAttempt(
	requestCtx context.Context,
	requestID string,
	modelID string,
	attempt *generateAttempt,
	retry *generateRetry,
	mayRecover bool,
) attemptOutcome {
	err := attempt.err
	resendable := aistudio.Resendable(requestCtx, err)
	mayRecover = mayRecover && resendable
	retry.mediaNote = service.settleStalledMedia(requestCtx, requestID, modelID, attempt)
	lease := attempt.serving.Load()
	accountID, accountLabel := lease.Account().ID, lease.Account().Config.Label
	// 生成途中的换号并入请求的已尝试账户与换号次数
	for _, switched := range attempt.switchedTo {
		retry.attempted[switched] = struct{}{}
	}
	retry.failures += attempt.failures - attempt.startFailures
	retry.quotaFailures += attempt.quotaFailures - attempt.startQuotaFailures
	retry.highDemandFailures += attempt.highDemandFailures - attempt.startHighDemandFailures
	proxy, workerGeneration := attempt.proxy, attempt.workerGeneration
	if lease != attempt.lease {
		proxy, workerGeneration = service.proxies.Binding(accountID), service.workers.WorkerGeneration(accountID)
	}
	missingInlineMedia := false
	if attempt.copies != nil {
		err = errors.Join(err, attempt.copies.Cleanup())
		if !retry.missingInlineMedia && requestCtx.Err() == nil {
			var forgetErr error
			missingInlineMedia, forgetErr = attempt.copies.ForgetMissingInlineMedia(requestCtx, attempt.err)
			err = errors.Join(err, forgetErr)
		}
	}
	api.AddAccessLogAttempt(requestCtx, api.RequestAttempt{
		Account: accountLabel, Tier: lease.BenefitTier().String(), Model: modelID, Channel: string(lease.Channel()), Error: err.Error(),
		DurationMS: time.Since(cmp.Or(attempt.servedAt, attempt.startedAt)).Milliseconds(), Hedge: attempt.hedge,
	})
	var policy *aistudio.ContentPolicyError
	var abnormal *aistudio.AbnormalFinishError
	var feedback *aistudio.PromptFeedbackError
	switch {
	case errors.As(err, &policy) && policy.Usage != nil:
		api.SetAccessLogGenerationResult(requestCtx, policy.Usage, 0)
	case errors.As(err, &abnormal) && abnormal.Usage != nil:
		api.SetAccessLogGenerationResult(requestCtx, abnormal.Usage, 0)
	case errors.As(err, &feedback) && feedback.Usage != nil:
		api.SetAccessLogGenerationResult(requestCtx, feedback.Usage, 0)
	}
	if proxyNetworkError(requestCtx, err) {
		service.reportProxyFailure(proxy, accountLabel, err)
	}
	workerFailed := service.workers.WorkerFailed(accountID)
	waaRuntimeFailed := aistudio.DefinitiveWAARuntimeFailure(err)
	workerReplaced := errors.Is(err, errAccountWorkerReplaced)
	if attempt.handedOver {
		retry.keepFallback(accountID, accountLabel)
		retry.idleOnly = retry.fallbackAccountID != "" && !retry.generation.Exhausted()
	}
	protectedTransport := errors.Is(err, aistudio.ErrProtectedTransport) && requestCtx.Err() == nil
	if protectedTransport && attempt.headerWait >= protectedReplayLimit {
		protectedTransport = false
		retry.keepFallback(accountID, accountLabel)
	}
	localWorkerFailure := (workerFailed || workerReplaced) && requestCtx.Err() == nil
	retryable := retryableGenerateAccountError(requestCtx, err) || localWorkerFailure
	if aistudio.DefinitiveAuthenticationFailure(err) {
		if stateErr := lease.ConfirmAuthenticationFailure(requestCtx, err); stateErr != nil {
			err = errors.Join(err, stateErr)
			retryable = false
		}
	}
	// cooledUntil 是这次失败使账户在该模型上冷却到的时刻
	var cooledUntil time.Time
	sameAccountChannel := false
	cooldown, quotaFailure := aistudio.QuotaCooldownForError(err, time.Now())
	if quotaFailure {
		cooldown.RequestSize = attempt.selection.RequestSize
		until, stateErr := service.markQuotaCooldown(requestID, modelID, lease, cooldown)
		if stateErr != nil {
			err = errors.Join(err, stateErr)
			retryable = false
		} else {
			cooledUntil = until
			if !until.IsZero() {
				failure := &quotaCooldownError{err: err, reason: cooldown.Reason, until: until}
				recordQuotaHit(attempt.selection.QuotaHits, accountID, failure)
				err = failure
			}
			if !cooldown.Global && !cooldown.SearchOnly && service.pool.AccountChannelAvailable(accountID, attempt.selection) {
				sameAccountChannel = true
				if len(attempt.selection.Models) > 0 && attempt.selection.AccountID == "" {
					retry.sameAccountID = accountID
					retry.sameAccountQuotaErr = err
				}
				delete(retry.attempted, accountID)
				retry.maxAttempts++
			}
		}
	}
	denial := aistudio.RestrictionDenial(err)
	if denial != nil {
		if stateErr := service.pool.MarkRestricted(accountID, denial); stateErr != nil {
			err = errors.Join(err, stateErr)
			retryable = false
		}
	}
	if region, unsupported := aistudio.RegionRejectionCooldown(err); unsupported {
		if _, stateErr := service.markQuotaCooldown(requestID, modelID, lease, region); stateErr != nil {
			err = errors.Join(err, stateErr)
			retryable = false
		}
	}
	rejection, rejected := aistudio.AccountRejectionCooldown(err)
	if rejected {
		until, stateErr := service.markQuotaCooldown(requestID, modelID, lease, rejection)
		if stateErr == nil {
			cooledUntil = until
		}
		switch {
		case stateErr != nil:
			err = errors.Join(err, stateErr)
			retryable = false
		case !until.After(time.Now()):
			retry.keepFallback(accountID, accountLabel)
		case retry.rejectionUntil.IsZero() || until.Before(retry.rejectionUntil):
			retry.rejectionUntil = until
		}
	}
	var rpcErr *aistudio.RPCError
	buildRejected := lease.Channel() == aistudio.ChannelBuild && service.pool.PlaygroundEnabled() && requestCtx.Err() == nil &&
		errors.As(err, &rpcErr) && rpcErr.StatusCode == http.StatusBadRequest && rpcErr.Code == 3 && !retry.buildOnly &&
		!aistudio.BuildGenerationDisabled(err)
	if buildRejected {
		retry.buildRejection = &rejectedBuildAttempt{
			accountID: accountID, generation: lease.ModelAccessGeneration(), checkedAt: lease.CheckedAt(), err: err,
		}
		playground := attempt.selection
		playground.PlaygroundOnly = true
		if service.pool.AccountChannelAvailable(accountID, playground) {
			retry.recoveryAccountID = accountID
		}
		delete(retry.attempted, accountID)
		retry.maxAttempts++
		retryable = true
	}
	if missingInlineMedia {
		retry.missingInlineMedia = true
		retry.recoveryAccountID = accountID
		delete(retry.attempted, accountID)
		retry.maxAttempts++
		retryable = true
	}
	// coolingDown 表示租约账户在发送前进入冷却、请求没有发往上游，该账户不计为已尝试
	coolingDown := errors.Is(err, aistudio.ErrAccountCoolingDown)
	if coolingDown {
		delete(retry.attempted, accountID)
		retry.maxAttempts++
	}
	if retryable && !resendable {
		retryable, err = false, aistudio.NotResent(requestCtx, err)
	}
	if !quotaFailure && !buildRejected && !coolingDown {
		retry.attemptFailure = err
	}
	if releaseErr := lease.Release(); releaseErr != nil {
		return attemptOutcome{err: errors.Join(err, releaseErr), failedAt: time.Now(), accountID: accountID, accountLabel: accountLabel}
	}
	if !retry.continuesInteraction && service.modelRemoved(requestCtx, accountID, modelID, err, retry.attempted) {
		return attemptOutcome{err: fmt.Errorf("%w: %s", aistudio.ErrModelNotFound, modelID), failedAt: time.Now(), accountID: accountID, accountLabel: accountLabel}
	}
	if service.switchInterval() == 0 {
		service.workers.spareForCooling(requestCtx, attempt.selection, accountID, cooledUntil)
	}
	recoverWorker := false
	var firstEventTimedOut *firstEventTimeoutError
	// 上游以额度、权限拒绝、服务受限或首字超时结束尝试时不重建 Worker 重放，直接换号
	if requestCtx.Err() == nil && mayRecover && !quotaFailure && !rejected && denial == nil && !errors.As(err, &firstEventTimedOut) {
		var resetErr error
		recoverWorker, _, resetErr = service.recoverWorkerOnce(
			requestCtx, accountID, workerGeneration, retry.recoveredWorker,
			needsWAARuntimeRecovery(err, workerFailed, workerReplaced) || protectedTransport,
			workerFailed || waaRuntimeFailed,
		)
		if resetErr != nil {
			err = errors.Join(err, resetErr)
			retryable = false
		}
	}
	exhausted := false
	if retryable && !buildRejected && !missingInlineMedia && !recoverWorker && !sameAccountChannel {
		retryable = service.countSwitchFailure(&retry.failures, &retry.quotaFailures, &retry.highDemandFailures, err)
		exhausted = !retryable
	}
	return attemptOutcome{
		err: err, retryable: retryable, exhausted: exhausted, recoverWorker: recoverWorker,
		sameAccount: recoverWorker || buildRejected || missingInlineMedia || coolingDown || sameAccountChannel,
		failedAt:    time.Now(), accountID: accountID, accountLabel: accountLabel,
	}
}

// countSwitchFailure 判断 err 引起的换号是否仍在上限内并递增对应计数
// 登录失效与发送前冷却不计数；额度失败按 MAX_QUOTA_SWITCHES（默认不限），上游 503 设了 MAX_HIGH_DEMAND_SWITCHES 时按它，其余按 MAX_ACCOUNT_SWITCHES
func (service *trackedService) countSwitchFailure(failures *int, quotaFailures *int, highDemandFailures *int, err error) bool {
	if aistudio.DefinitiveAuthenticationFailure(err) || errors.Is(err, aistudio.ErrRenewalUnfinished) || errors.Is(err, aistudio.ErrAccountCoolingDown) {
		return true
	}
	if _, quota := aistudio.QuotaCooldownForError(err, time.Now()); quota {
		encoded := service.quotaSwitchLimit.Load()
		if encoded <= 0 || quotaFailures == nil {
			return true
		}
		*quotaFailures++
		return int64(*quotaFailures) <= encoded-1
	}
	if encoded := service.highDemandSwitchLimit.Load(); encoded > 0 && highDemandFailures != nil && aistudio.UpstreamHighDemand(err) {
		*highDemandFailures++
		return int64(*highDemandFailures) <= encoded-1
	}
	*failures++
	return int64(*failures) <= service.maxAccountSwitches.Load()
}

// rejectedBuildAttempt 表示 Build 以参数错误拒绝、改由 Playground 重试的尝试
type rejectedBuildAttempt struct {
	accountID  string
	generation uint64
	checkedAt  time.Time
	err        error
}

// coolRejectedBuild 在 Playground 对被 Build 拒绝的请求返回首个事件后递增冷却被拒账户该模型的 Build 通道
func (service *trackedService) coolRejectedBuild(requestID string, rejection *rejectedBuildAttempt, modelID string, accountLabel string) {
	cooldown, ok := aistudio.BuildRejectionCooldown(rejection.err)
	if !ok {
		return
	}
	scope := aistudio.ChannelCooldownScope(aistudio.ChannelBuild, modelID)
	until, changed, err := service.pool.MarkQuotaCooldownIfGeneration(rejection.accountID, scope, rejection.generation, rejection.checkedAt, cooldown)
	if err != nil {
		service.requests.logRequestProgress(requestID, accountLabel, "WARN", "账号冷却失败", "kind", cooldown.Kind, "scope", scope, "error", err)
		return
	}
	if !changed {
		return
	}
	service.requests.logRequestProgress(requestID, accountLabel, "WARN", "账号冷却",
		"kind", cooldown.Kind, "scope", scope, "until", until.Local().Format(time.RFC3339))
}

var errStreamClosedBeforeFirstEvent = errors.New("AI Studio stream closed before first event")
var errStreamClosedBeforeFinish = errors.New("AI Studio stream closed before finish")

// firstGenerateEvent 等待首个非错误事件，遇错误事件时在 ctx 期限内排空源通道后再返回错误
// 等待达 streamStallThreshold 后每隔 waitReportInterval 以已等时长调用 onWait
func firstGenerateEvent(ctx context.Context, source <-chan aistudio.Event, onWait func(time.Duration)) (aistudio.Event, error) {
	startedAt := time.Now()
	timer := time.NewTimer(streamStallThreshold)
	defer timer.Stop()
	for {
		select {
		case event, ok := <-source:
			if !ok {
				return aistudio.Event{}, errStreamClosedBeforeFirstEvent
			}
			if event.Kind != aistudio.EventError {
				return event, nil
			}
			for {
				select {
				case _, ok := <-source:
					if !ok {
						return aistudio.Event{}, event.Err
					}
				case <-ctx.Done():
					return aistudio.Event{}, ctx.Err()
				}
			}
		case <-timer.C:
			onWait(time.Since(startedAt).Round(time.Second))
			timer.Reset(waitReportInterval)
		case <-ctx.Done():
			return aistudio.Event{}, ctx.Err()
		}
	}
}

// collectGenerateEventsTracked 收齐非流式请求首事件后的全部事件并转为重放通道，以可换号的错误结束时排空并返回该错误
// 每收到事件回调 onEvent；耗时达 streamStallThreshold 后每隔 waitReportInterval 回调 onWait
func collectGenerateEventsTracked(ctx context.Context, source <-chan aistudio.Event, speed *streamSpeedTracker, onEvent func(time.Time), onWait func(time.Duration, []aistudio.Event)) (<-chan aistudio.Event, error) {
	startedAt := time.Now()
	timer := time.NewTimer(streamStallThreshold)
	defer timer.Stop()
	var events []aistudio.Event
	for {
		select {
		case event, ok := <-source:
			if !ok {
				replay := make(chan aistudio.Event, len(events))
				for _, event := range events {
					replay <- event
				}
				close(replay)
				return replay, nil
			}
			if event.Kind == aistudio.EventError && retryableGenerateAccountError(ctx, event.Err) {
				for range source {
				}
				return nil, event.Err
			}
			now := time.Now()
			speed.observe(event, now)
			onEvent(now)
			events = append(events, event)
		case <-timer.C:
			onWait(time.Since(startedAt).Round(time.Second), events)
			timer.Reset(waitReportInterval)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// streamSpeedTracker 记录单次生成流中语义输出事件的末次到达时刻、分块计数、最长停顿间隔与是否出现非流式块
type streamSpeedTracker struct {
	startedAt       time.Time
	lastAt          time.Time
	lastOutput      time.Duration
	outputChunks    int
	reasoningChunks int
	maxGap          time.Duration
	nonStreamBlock  bool
	sealed          bool
}

func isSpeedContentEvent(kind aistudio.EventKind) bool {
	switch kind {
	case aistudio.EventText, aistudio.EventReasoning, aistudio.EventToolCall, aistudio.EventServerToolCall,
		aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult, aistudio.EventMedia:
		return true
	}
	return false
}

func isNonStreamContentEvent(kind aistudio.EventKind) bool {
	switch kind {
	case aistudio.EventToolCall, aistudio.EventServerToolCall,
		aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult, aistudio.EventMedia:
		return true
	}
	return false
}

func (t *streamSpeedTracker) observe(event aistudio.Event, at time.Time) {
	if t == nil || t.sealed || !isSpeedContentEvent(event.Kind) {
		return
	}
	if isNonStreamContentEvent(event.Kind) {
		t.nonStreamBlock = true
	}
	elapsed := max(time.Duration(0), at.Sub(t.startedAt))
	if t.outputChunks == 0 {
		t.outputChunks = 1
		if event.Kind == aistudio.EventReasoning {
			t.reasoningChunks = 1
		}
		t.lastAt = at
		t.lastOutput = elapsed
		return
	}
	gap := at.Sub(t.lastAt)
	if gap >= time.Millisecond {
		t.outputChunks++
		if gap > t.maxGap {
			t.maxGap = gap
		}
	}
	if event.Kind == aistudio.EventReasoning && (gap >= time.Millisecond || t.reasoningChunks == 0) {
		t.reasoningChunks++
	}
	t.lastAt = at
	t.lastOutput = elapsed
}

func (t *streamSpeedTracker) apply(ctx context.Context) {
	if t == nil || t.outputChunks == 0 {
		return
	}
	api.SetAccessLogStreamMetrics(ctx, t.nonStreamBlock, t.lastOutput, t.outputChunks, t.reasoningChunks, t.maxGap)
}

// retryableGenerateAccountError 表示请求以 err 失败后可以换账户再次发送
func retryableGenerateAccountError(ctx context.Context, err error) bool {
	if aistudio.Unrepeatable(ctx) {
		return false
	}
	if errors.Is(err, errStreamClosedBeforeFirstEvent) || errors.Is(err, aistudio.ErrAccountCoolingDown) {
		return true
	}
	if errors.Is(err, aistudio.ErrRenewalUnfinished) {
		return ctx.Err() == nil
	}
	var interrupted *aistudio.StreamInterruptedError
	if errors.As(err, &interrupted) {
		return ctx.Err() == nil
	}
	var readError *aistudio.ResponseReadError
	if errors.As(err, &readError) {
		return ctx.Err() == nil
	}
	var workerInitError *accountWorkerInitError
	if errors.As(err, &workerInitError) {
		return ctx.Err() == nil
	}
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var transportError *url.Error
	if errors.As(err, &transportError) {
		return ctx.Err() == nil
	}
	var driveRequired *aistudio.InlineMediaDriveRequiredError
	if errors.As(err, &driveRequired) {
		return ctx.Err() == nil
	}
	var rpcError *aistudio.RPCError
	if !errors.As(err, &rpcError) {
		return false
	}
	status := rpcError.HTTPStatus()
	return status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound ||
		status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

func (service *trackedService) lifecycleRequestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	requestCtx, cancel := context.WithTimeout(ctx, service.requestTimeout())
	stopLifecycle := context.AfterFunc(service.lifecycle, cancel)
	return requestCtx, func() {
		stopLifecycle()
		cancel()
	}
}

// dataRequestContext 返回绑定数据面生命周期的请求上下文，上游连续 REQUEST_TIMEOUT 没有数据时到期
func (service *trackedService) dataRequestContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	service.lifecycleMu.Lock()
	if service.state.Load() != serviceRunning || service.dataContext == nil {
		service.lifecycleMu.Unlock()
		return nil, nil, service.stoppedError()
	}
	deadline, cancel := newIdleDeadlineContext(ctx, service.requestTimeout())
	run := service.dataContext
	stopData := context.AfterFunc(run, cancel)
	service.lifecycleMu.Unlock()
	return aistudio.ContextWithServiceRun(aistudio.ContextWithStreamActivityObserver(deadline, deadline.observe), run), func() {
		stopData()
		cancel()
	}, nil
}

// endedRequestError 在请求所属的生成服务已停止或上游连续没有数据超过 REQUEST_TIMEOUT 时把非空的 err 换成说明原因的错误，其余原样返回 err
func endedRequestError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if aistudio.ServiceStopped(ctx) {
		return &serviceStoppedError{}
	}
	if deadline, ok := ctx.Value(idleDeadlineKey{}).(*idleDeadlineContext); ok {
		deadline.mu.Lock()
		cause := deadline.cause
		deadline.mu.Unlock()
		if cause != nil {
			return cause
		}
	}
	return err
}

// idleDeadlineContext 是上游连续 timeout 无数据时到期的上下文（含首字节前等待），到期时 Err 为 context.DeadlineExceeded
// 锁与并发：active（距 started 的纳秒数）由读流协程原子写入；mu 保护 timer、stop、err 与 cause
type idleDeadlineContext struct {
	parent  context.Context
	timeout time.Duration
	started time.Time
	active  atomic.Int64
	done    chan struct{}
	mu      sync.Mutex
	timer   *time.Timer
	stop    func() bool
	err     error
	// cause 是上游连续没有数据超过 REQUEST_TIMEOUT 时说明原因的错误，其余结束方式为 nil
	cause error
}

type idleDeadlineKey struct{}

// upstreamIdleError 是上游连续 REQUEST_TIMEOUT 没有数据时请求的结束原因
type upstreamIdleError struct {
	timeout time.Duration
}

func (e *upstreamIdleError) Error() string {
	return fmt.Sprintf("上游连续 %s 没有数据，超过 REQUEST_TIMEOUT", e.timeout)
}

func (e *upstreamIdleError) Is(target error) bool {
	return target == context.DeadlineExceeded
}

// firstEventTimeoutError 是单次尝试在 FIRST_EVENT_TIMEOUT 内没有收到首个上游事件的失败原因
type firstEventTimeoutError struct {
	timeout time.Duration
}

func (e *firstEventTimeoutError) Error() string {
	return fmt.Sprintf("上游 %s 没有返回首个事件，超过 FIRST_EVENT_TIMEOUT", e.timeout)
}

func (e *firstEventTimeoutError) Is(target error) bool {
	return target == context.DeadlineExceeded
}

// newIdleDeadlineContext 返回上游连续 timeout 没有数据时到期、随 parent 结束的请求上下文
func newIdleDeadlineContext(parent context.Context, timeout time.Duration) (*idleDeadlineContext, context.CancelFunc) {
	ctx := &idleDeadlineContext{parent: parent, timeout: timeout, started: time.Now(), done: make(chan struct{})}
	ctx.mu.Lock()
	ctx.timer = time.AfterFunc(timeout, ctx.expire)
	ctx.stop = context.AfterFunc(parent, func() { ctx.finish(parent.Err(), nil) })
	ctx.mu.Unlock()
	return ctx, func() { ctx.finish(context.Canceled, nil) }
}

func (ctx *idleDeadlineContext) observe(int) {
	ctx.active.Store(int64(time.Since(ctx.started)))
}

// expire 在计时到达时结束请求，计时期间收到过上游数据时改为从最近一次数据起再计 timeout
func (ctx *idleDeadlineContext) expire() {
	remaining := time.Duration(ctx.active.Load()) + ctx.timeout - time.Since(ctx.started)
	if remaining <= 0 {
		ctx.finish(context.DeadlineExceeded, &upstreamIdleError{timeout: ctx.timeout})
		return
	}
	ctx.mu.Lock()
	defer ctx.mu.Unlock()
	if ctx.err == nil {
		ctx.timer.Reset(remaining)
	}
}

// finish 以 err 结束请求上下文，cause 为说明原因的错误
func (ctx *idleDeadlineContext) finish(err error, cause error) {
	ctx.mu.Lock()
	defer ctx.mu.Unlock()
	if ctx.err != nil {
		return
	}
	ctx.err, ctx.cause = err, cause
	ctx.timer.Stop()
	ctx.stop()
	close(ctx.done)
}

// Deadline 返回最近一次收到上游数据之后 timeout 的时刻
func (ctx *idleDeadlineContext) Deadline() (time.Time, bool) {
	return ctx.started.Add(time.Duration(ctx.active.Load()) + ctx.timeout), true
}

func (ctx *idleDeadlineContext) Done() <-chan struct{} {
	return ctx.done
}

func (ctx *idleDeadlineContext) Err() error {
	ctx.mu.Lock()
	defer ctx.mu.Unlock()
	return ctx.err
}

func (ctx *idleDeadlineContext) Value(key any) any {
	if key == (idleDeadlineKey{}) {
		return ctx
	}
	return ctx.parent.Value(key)
}

func (service *trackedService) forwardEvents(
	clientCtx context.Context,
	requestCtx context.Context,
	cancel context.CancelFunc,
	requestID string,
	attempt *generateAttempt,
	destination chan<- aistudio.Event,
	requestedModelID string,
) {
	state := "completed"
	var requestErr error
	terminal := false
	accountLabel := func() string { return attempt.serving.Load().Account().Config.Label }
	modelID := strings.TrimPrefix(strings.TrimSpace(attempt.first.ProviderModel), "models/")
	var lastEventAt time.Time
	lastEventKind := "-"
	reasoningEvents := 0
	contentEvents := 0
	var usage *aistudio.Usage
	toolCalls := 0
	var mediaCounter outputMediaCounter
	stalled := false
	stallTimer := time.NewTimer(streamStallThreshold)
	stallTimer.Stop()
	defer stallTimer.Stop()
	var stall <-chan time.Time
	finishFromContext := func() {
		requestErr = endedRequestError(requestCtx, requestCtx.Err())
		state = finalRequestState(requestErr)
		if requestErr == nil || terminal || clientCtx.Err() != nil {
			return
		}
		select {
		case destination <- aistudio.Event{Kind: aistudio.EventError, Err: requestErr}:
		case <-clientCtx.Done():
		}
	}
	defer cancel()
	defer func() {
		attempt.speed.apply(requestCtx)
		api.SetAccessLogUpstreamBytes(requestCtx, attempt.activity.bytes.Load())
		api.SetAccessLogGenerationResult(requestCtx, usage, toolCalls)
		api.AddAccessLogOutputMedia(requestCtx, mediaCounter.images, mediaCounter.songs)
		if attempt.copies != nil {
			release, label := attempt.serving.Load().Retain(), accountLabel()
			// cleanup 删除临时 Drive 副本后归还保留的租约，有副本时在后台运行，下游事件通道不等删除
			cleanup := func() {
				if err := attempt.copies.Cleanup(); err != nil {
					service.requests.log(label, "WARN", "临时文件清理失败", "error", err)
				}
				if err := release(); err != nil {
					service.requests.log(label, "WARN", "账户租约释放失败", "error", err)
				}
			}
			if attempt.copies.Count() > 0 {
				go cleanup()
			} else {
				cleanup()
			}
		}
		if err := attempt.serving.Load().Release(); err != nil {
			state = "failed"
			requestErr = errors.Join(requestErr, err)
			if clientCtx.Err() == nil {
				select {
				case destination <- aistudio.Event{Kind: aistudio.EventError, Err: err}:
				case <-clientCtx.Done():
				}
			}
		}
		api.SetAccessLogError(requestCtx, requestErr)
		service.requests.finish(requestID, state)
		close(destination)
	}()
	pendingFirst := true
	verified := false
	// frameOutput 是最近一帧累计的思考与回复 token 数，变小表示上游从头重新生成
	var frameOutput int64
	for {
		var event aistudio.Event
		var ok bool
		isFirst := pendingFirst
		if pendingFirst {
			event = attempt.first
			ok = true
			pendingFirst = false
		} else {
			select {
			case event, ok = <-attempt.source:
			case <-stall:
				stalled = true
				stallTimer.Reset(waitReportInterval)
				service.requests.logRequestProgress(requestID, accountLabel(), "INFO", "等待模型继续输出",
					append([]any{"model", modelID, "waited", time.Since(lastEventAt).Round(time.Second), "last_event", lastEventKind,
						"reasoning_events", reasoningEvents, "text_events", contentEvents}, attempt.activity.logFields(time.Now())...)...)
				continue
			case <-requestCtx.Done():
				finishFromContext()
				return
			}
		}
		if !ok {
			if err := requestCtx.Err(); err != nil {
				finishFromContext()
			} else if !terminal {
				requestErr = errStreamClosedBeforeFinish
				state = "failed"
				select {
				case destination <- aistudio.Event{Kind: aistudio.EventError, Err: requestErr}:
				case <-clientCtx.Done():
				}
			}
			return
		}
		now := time.Now()
		if !isFirst {
			attempt.speed.observe(event, now)
		}
		if stalled {
			service.requests.logRequestProgress(requestID, accountLabel(), "INFO", "模型继续输出",
				"model", modelID, "waited", now.Sub(lastEventAt), "current_event", event.Kind)
			stalled = false
		}
		lastEventAt = now
		service.requests.markData(requestID, now)
		lastEventKind = string(event.Kind)
		if frame := event.FrameUsage; frame != nil {
			output := frame.OutputTokens + frame.ReasoningTokens
			if output < frameOutput {
				api.ResetAccessLogFirstOutput(requestCtx)
			}
			frameOutput = output
		}
		switch event.Kind {
		case aistudio.EventReasoning:
			reasoningEvents++
		case aistudio.EventText:
			contentEvents++
		case aistudio.EventUsage:
			usage = event.Usage
		case aistudio.EventToolCall:
			toolCalls++
		}
		mediaCounter.observe(event)
		if event.ProviderModel == "" && requestedModelID != "" {
			event.ProviderModel = requestedModelID
		}
		api.MarkAccessLogSearch(requestCtx, event.Grounding)
		api.SetAccessLogTarget(requestCtx, event.ProviderModel, accountLabel())
		if terminal {
			continue
		}
		if event.Kind == aistudio.EventError {
			event.Err = endedRequestError(requestCtx, event.Err)
			if attempt.settled {
				event.Err = accountsUnavailable(event.Err, time.Time{})
			} else {
				event.Err = service.settleStreamError(requestCtx, requestID, requestedModelID, attempt.serving.Load(), event.Err)
			}
			if _, quota := aistudio.QuotaCooldownForError(event.Err, now); quota && attempt.quota != nil {
				event.Err = attempt.quota
			}
			requestErr = event.Err
			state = finalRequestState(event.Err)
			terminal = true
		}
		if event.Kind == aistudio.EventFinish {
			api.SetAccessLogFinishReason(requestCtx, cmp.Or(trailingFinishReason(event.TrailingError), event.FinishReason))
			if event.TrailingError != nil {
				api.SetAccessLogTrailingError(requestCtx, event.TrailingError)
				service.requests.logRequestProgress(requestID, accountLabel(), "WARN", "函数调用之后上游结束生成", "error", event.TrailingError)
			}
			if event.OutputStepLimited {
				service.requests.logRequestProgress(requestID, accountLabel(), "INFO", "回答分多轮生成后达到输出上限；可在设置中调大长输出每轮上限", "model", modelID)
			}
			state = "completed"
			terminal = true
		}
		if terminal {
			stall = nil
		} else {
			stallTimer.Reset(streamStallThreshold)
			stall = stallTimer.C
		}
		select {
		case destination <- event:
		case <-requestCtx.Done():
			finishFromContext()
			return
		}
		if !verified && event.Kind == aistudio.EventFinish {
			verified = true
			lease := attempt.serving.Load()
			service.markModelAccessVerifiedAsync(
				lease.Account().ID, lease.Account().Config.Label, lease.CooldownScope(requestedModelID), lease.ModelAccessGeneration(), lease.CheckedAt(),
			)
		}
	}
}

// settleStreamError 按首事件前相同规则处理流中上游错误，将 403/Code 7 与 401 映射为 503
func (service *trackedService) settleStreamError(requestCtx context.Context, requestID string, modelID string, lease *aistudio.AccountLease, err error) error {
	until, stateErr := service.settleAccountFailure(requestCtx, requestID, modelID, lease, err)
	if stateErr != nil {
		return errors.Join(err, stateErr)
	}
	return accountsUnavailable(err, until)
}

// settleAccountFailure 依次处理生成途中账户失败的认证失败确认、服务受限标记，以及权限拒绝与地区不支持冷却，返回权限拒绝冷却的恢复时刻，详见 docs/protocol.md「Finish 与错误」
func (service *trackedService) settleAccountFailure(ctx context.Context, requestID string, modelID string, lease *aistudio.AccountLease, err error) (time.Time, error) {
	if aistudio.DefinitiveAuthenticationFailure(err) {
		if stateErr := lease.ConfirmAuthenticationFailure(ctx, err); stateErr != nil {
			return time.Time{}, stateErr
		}
	}
	if denial := aistudio.RestrictionDenial(err); denial != nil {
		if stateErr := service.pool.MarkRestricted(lease.Account().ID, denial); stateErr != nil {
			return time.Time{}, stateErr
		}
	}
	var until time.Time
	if rejection, rejected := aistudio.AccountRejectionCooldown(err); rejected {
		var stateErr error
		if until, stateErr = service.markQuotaCooldown(requestID, modelID, lease, rejection); stateErr != nil {
			return time.Time{}, stateErr
		}
	}
	if region, unsupported := aistudio.RegionRejectionCooldown(err); unsupported {
		if _, stateErr := service.markQuotaCooldown(requestID, modelID, lease, region); stateErr != nil {
			return time.Time{}, stateErr
		}
	}
	return until, nil
}

// trailingFinishReason 返回函数调用之后上游结束生成的内容策略原因，其他错误返回空字符串
func trailingFinishReason(err error) string {
	var policy *aistudio.ContentPolicyError
	if errors.As(err, &policy) {
		return policy.Reason
	}
	return ""
}

func finalRequestState(err error) string {
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if err != nil {
		return "failed"
	}
	return "completed"
}

// outputMediaCounter 统计单次生成输出的图片张数与歌曲首数，按 Interactions 步骤或相邻同格式音频片段去重
type outputMediaCounter struct {
	images        int
	songs         int
	audioSteps    map[int64]bool
	lastAudioMIME string
}

func (counter *outputMediaCounter) observe(event aistudio.Event) {
	if event.Kind != aistudio.EventMedia {
		if event.HasContent() && event.Kind != aistudio.EventThoughtSignature {
			counter.lastAudioMIME = ""
		}
		return
	}
	if event.Part.InlineData == nil {
		return
	}
	rawMIME := strings.ToLower(strings.TrimSpace(event.Part.InlineData.MIME))
	baseMIME, _, _ := strings.Cut(rawMIME, ";")
	baseMIME = strings.TrimSpace(baseMIME)
	switch {
	case strings.HasPrefix(baseMIME, "image/") && baseMIME != "image/svg+xml":
		counter.images++
		counter.lastAudioMIME = ""
	case strings.HasPrefix(baseMIME, "audio/") && !strings.HasPrefix(baseMIME, "audio/pcm") && baseMIME != "audio/l16":
		if event.MediaStep > 0 {
			if !counter.audioSteps[event.MediaStep] {
				if counter.audioSteps == nil {
					counter.audioSteps = make(map[int64]bool)
				}
				counter.audioSteps[event.MediaStep] = true
				counter.songs++
			}
			counter.lastAudioMIME = ""
			return
		}
		if counter.lastAudioMIME != baseMIME {
			counter.songs++
			counter.lastAudioMIME = baseMIME
		}
	default:
		counter.lastAudioMIME = ""
	}
}

func requestUsesGoogleSearch(request aistudio.GenerateRequest) bool {
	return request.Tools.GoogleSearch != nil ||
		slices.Contains(request.Tools.Google, "google_search") ||
		slices.Contains(request.Tools.Google, "image_search")
}

var _ aistudio.Service = (*trackedService)(nil)
