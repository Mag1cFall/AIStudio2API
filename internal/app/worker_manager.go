package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/chromeauth"
	"github.com/Mag1cFall/AIStudio2API/internal/egress"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
)

// accountWorkerManager 管理各账户常驻 WAA Worker 的生命周期、热池容量与空闲回收
// 锁归属：mu 保护 accounts 与 closed；fillMu 串行化预热轮次；rebalanceMu 保护 openings 并串行化槽位核算与摘除；
// 叶子锁 signalMu/victimMu/backgroundMu/headersMu 各自保护对应字段且不嵌套其他锁
// 加锁顺序：fillMu -> account.startupMu -> rebalanceMu -> account.mu -> manager.mu
// manager.mu 写锁见于 Add、Close 与 Remove（在 rebalanceMu 内）；嵌套在 account.mu 内时只取读锁复核
// Close 须先释放 manager.mu 再等待 renewals、fillMu 与各账户停机
// 原子字段 hotGlobalProxy、initTimeout（纳秒）、warmTarget、maxActive、warming 及
// camoufoxHeaded、camoufoxSharedBrowser 支持无锁热更
type accountWorkerManager struct {
	mu             sync.RWMutex
	fillMu         sync.Mutex
	rebalanceMu    sync.Mutex
	pool           *aistudio.AccountPool
	accounts       map[string]*accountWorker
	openings       map[string]chan struct{}
	requests       *requestRegistry
	refresher      *authRuntimeRefresher
	proxyFailed    func(proxy string, accountID string, err error)
	camoufox              string
	camoufoxHeaded        atomic.Bool
	camoufoxSharedBrowser atomic.Bool
	hotGlobalProxy        atomic.Pointer[string]
	initTimeout    atomic.Int64
	warmTarget     atomic.Int64
	maxActive      atomic.Int64
	startup        startupLimiter
	egressNav      egressNavGate
	lifecycle      context.Context
	cancel         context.CancelFunc
	closed         bool
	// renewals 在后台续签循环退出后结束等待
	renewals       sync.WaitGroup
	signalMu       sync.Mutex
	signal         chan struct{}
	dispatch       *dispatchQueue
	victimMu       sync.Mutex
	victims        map[string]struct{}
	backgroundMu   sync.Mutex
	background     context.Context
	stopBackground context.CancelFunc
	headersMu      sync.Mutex
	// pageHeaders 是各账户最近一次页面载入的公共协议头，由 headersMu 保护
	pageHeaders map[string]http.Header
	// warming 表示一轮预热已开始而还没有给出第一个结果
	warming atomic.Bool
	// startups 记录页面就绪时提前交出租约对应的 Worker 启动结果，租约归还后移除
	// 键为 *aistudio.AccountLease，值为 *workerStartup
	startups sync.Map
}

// managedWorker 是账户常驻 WAA Worker 的运行期接口，由 *aistudio.NativeWorker 实现
type managedWorker interface {
	aistudio.ProtectedPreparer
	aistudio.ProtocolHeaderProvider
	BrowserStorageState(context.Context) (aistudio.StorageState, error)
	MergeSetCookieHeaders(context.Context, []string, string) error
	PageCatalog() camoufoxnative.PageCatalog
	PageModel() string
	PageLoadedAt() time.Time
	IsSpiderMonkey() bool
	RotateSessionCookies(context.Context) (aistudio.RotateCookiesResult, error)
	TakeReceivedCookies() []aistudio.CookieBatch
	Reload(context.Context) error
	State() aistudio.WorkerState
	Retire()
	Close() error
}

// accountWorker 保存单个账户的 WAA Worker 运行态、跨进程 runtime 租约与占用退避状态
// 锁归属与顺序：startupMu -> mu
//   - startupMu：串行化冷启动、配置更新与停机；可经 pending preparer 或 accountWorkerUpdate 跨函数移交
//   - mu：保护 label、config、worker、runtimeLease、cleanupWorker、cleanupLease、
//     busy*、expandFailedUntil 与 closing
//   - 原子字段：warm、readyAt（Unix 纳秒）、generation（每次替换或关闭在用 Worker 递增）
type accountWorker struct {
	mu                sync.Mutex
	startupMu         sync.Mutex
	id                string
	label             string
	config              camoufoxnative.Options
	worker              managedWorker
	workerHeadless      bool
	workerSharedBrowser bool
	runtimeLease        *aistudio.AccountRuntimeLease
	cleanupWorker     managedWorker
	cleanupLease      *aistudio.AccountRuntimeLease
	warm              atomic.Bool
	readyAt           atomic.Int64
	generation        atomic.Uint64
	busyUntil         time.Time
	busyDelay         time.Duration
	busyErr           error
	expandFailedUntil time.Time
	// closing 是持有启动锁的调用方正在释放状态锁关闭的 Worker
	closing managedWorker
}

// accountWorkerPreparer 是账户 Worker 的受保护请求 preparer
// 约束：pending 为 true 时 Worker 尚未发布且持有 account.startupMu
// 必须由 activateAccountWorker、discardAccountWorker 或 closePendingWorker 释放该锁
type accountWorkerPreparer struct {
	account      *accountWorker
	worker       managedWorker
	pageModel    string
	manager      *accountWorkerManager
	runtimeLease *aistudio.AccountRuntimeLease
	ownsLease    bool
	startedAt    time.Time
	options      camoufoxnative.Options
	pending      bool
}

// accountWorkerUpdate 表示待发布的单账户 Worker 配置更新
// 约束：由 prepareUpdate 持 account.startupMu 返回，调用方必须以 Commit 或 Discard 释放该锁
type accountWorkerUpdate struct {
	account *accountWorker
	config  camoufoxnative.Options
	label   string
}

var errAccountWorkerReplaced = errors.New("WAA worker 已更新")
var errAccountWorkerOpening = errors.New("WAA worker 正在启动")

// errAccountWorkerCapacity 表示当前没有可立即使用的 Worker 槽位
var errAccountWorkerCapacity = errors.New("WAA worker 槽位已满")
var errAccountWorkerCleanupPending = errors.New("WAA worker 清理未完成")

// errPrewarmRunning 表示已有一轮预热在进行且还没有 Worker 就绪
var errPrewarmRunning = errors.New("WAA 预热已在进行")

// errAccountRuntimeBusy 表示账户 WAA runtime 租约由其他进程持有
var errAccountRuntimeBusy = errors.New("WAA runtime 由其他进程占用")

const (
	// runtimeBusyInitialDelay 为账户被其他进程占用后首次重新探测的间隔
	runtimeBusyInitialDelay = 5 * time.Second
	// runtimeBusyMaxDelay 为占用账户重新探测间隔的上限
	runtimeBusyMaxDelay = time.Minute
)

const (
	// workerEvictionTimeout 是驱逐空闲 Worker 时等待账户独占租约的上限，超时视作账户已变忙
	workerEvictionTimeout = 100 * time.Millisecond
)

// Prepare 在账户 Worker 有效期间生成 proof
func (preparer *accountWorkerPreparer) Prepare(ctx context.Context, request aistudio.ProtectedRequest) (aistudio.PreparedProtectedRequest, error) {
	if !preparer.current() {
		return aistudio.PreparedProtectedRequest{}, errAccountWorkerReplaced
	}
	startedAt := time.Now()
	timing := &prooftime.Timing{}
	defer func() {
		proof := accessLogProof(timing)
		proof.Total = time.Since(startedAt)
		api.AddAccessLogProof(ctx, proof)
	}()
	prepared, err := preparer.worker.Prepare(prooftime.With(ctx, timing), request)
	if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok && prepared.Proof != "" {
		lease.ProofDone()
	}
	if err != nil && !preparer.current() {
		return aistudio.PreparedProtectedRequest{}, errAccountWorkerReplaced
	}
	return prepared, err
}

// SendProtected 校验当前账户 Worker 后发送浏览器请求，界面运行时页面取 proof 的分项计入请求的 WAA 耗时
func (preparer *accountWorkerPreparer) SendProtected(ctx context.Context, request aistudio.ProtectedRequest) (*aistudio.RPCResponse, error) {
	if !preparer.current() {
		return nil, errAccountWorkerReplaced
	}
	if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
		defer lease.ProofDone()
	}
	timing := &prooftime.Timing{}
	defer func() { api.AddAccessLogProof(ctx, accessLogProof(timing)) }()
	return preparer.worker.SendProtected(prooftime.With(ctx, timing), request)
}

func accessLogProof(timing *prooftime.Timing) api.ProofTiming {
	proof := api.ProofTiming{
		Lock: timing.Duration(prooftime.Lock), Interaction: timing.Duration(prooftime.Interaction),
		Refresh: timing.Duration(prooftime.Refresh), Compute: timing.Duration(prooftime.Compute), SettingsSkipped: timing.Skipped(),
	}
	proof.Total = proof.Lock + proof.Interaction + proof.Refresh + proof.Compute
	return proof
}

// BrowserStorageState 返回同一有效账户 Worker 的浏览器 Cookie 状态，Worker 正在关闭时仍可读取
func (preparer *accountWorkerPreparer) BrowserStorageState(ctx context.Context) (aistudio.StorageState, error) {
	if !preparer.current() && !preparer.closing() {
		return aistudio.StorageState{}, errAccountWorkerReplaced
	}
	state, err := preparer.worker.BrowserStorageState(ctx)
	if err != nil && !preparer.current() {
		return aistudio.StorageState{}, errAccountWorkerReplaced
	}
	return state, err
}

// current 在账户锁内核对 Worker 未被替换，浏览器 RPC 在锁外执行，失败后再次核对
func (preparer *accountWorkerPreparer) current() bool {
	preparer.account.mu.Lock()
	defer preparer.account.mu.Unlock()
	return preparer.account.worker == preparer.worker
}

// closing 报告 Worker 正在关闭
func (preparer *accountWorkerPreparer) closing() bool {
	preparer.account.mu.Lock()
	defer preparer.account.mu.Unlock()
	return preparer.account.closing == preparer.worker
}

// accountWorkerInitError 表示单账户 WAA Worker 初始化失败
// authHandled 为 true 表示已执行过认证恢复或确认，调用方不再重复续签；proxy 记录失败时所用出口
type accountWorkerInitError struct {
	err         error
	authHandled bool
	proxy       string
}

func (err *accountWorkerInitError) Error() string {
	return err.err.Error()
}

func (err *accountWorkerInitError) Unwrap() error {
	return err.err
}

// newAccountWorkerManager 初始化账户 Worker 管理器并启动池变更转发、空闲回收与后台会话续签协程
func newAccountWorkerManager(
	pool *aistudio.AccountPool,
	accounts []*aistudio.Account,
	requests *requestRegistry,
	camoufoxPath string,
	globalProxy string,
	initTimeout time.Duration,
	warmTarget int,
	maxActive int,
	warmConcurrency int,
) *accountWorkerManager {
	lifecycle, cancel := context.WithCancel(context.Background())
	manager := &accountWorkerManager{
		pool: pool, accounts: make(map[string]*accountWorker, len(accounts)), requests: requests, camoufox: camoufoxPath,
		openings:  make(map[string]chan struct{}),
		lifecycle: lifecycle, cancel: cancel, signal: make(chan struct{}), dispatch: newDispatchQueue(),
		victims: make(map[string]struct{}), pageHeaders: make(map[string]http.Header),
	}
	manager.SetGlobalProxy(globalProxy)
	manager.SetInitTimeout(initTimeout)
	manager.setLimits(warmTarget, maxActive, warmConcurrency)
	manager.background, manager.stopBackground = context.WithCancel(lifecycle)
	for _, account := range accounts {
		manager.accounts[account.ID] = manager.newAccountWorker(account)
	}
	go manager.forwardPoolChanges()
	go manager.reapIdleWorkers()
	manager.renewals.Go(func() { manager.renewSessions(boundRenewInterval) })
	return manager
}

// camoufoxModeMismatchLocked 判断当前运行中的 Camoufox Worker 启动方式是否与目标配置不一致；调用方须持有 account.mu
func (account *accountWorker) camoufoxModeMismatchLocked() bool {
	return account.worker != nil &&
		account.config.ExecutablePath != "" &&
		(account.workerHeadless != account.config.Headless || account.workerSharedBrowser != account.config.SharedBrowser)
}

// SetCamoufoxOptions 设置 Camoufox Worker 的有头与共享浏览器选项，返回选项是否发生变化
// 对已运行且方式不匹配的旧 Worker，在账户空闲后后台关闭，下一次请求直接按新方式启动，不中断进行中的请求
func (manager *accountWorkerManager) SetCamoufoxOptions(headed, sharedBrowser bool) bool {
	if manager == nil {
		return false
	}
	prevHeaded := manager.camoufoxHeaded.Swap(headed)
	prevShared := manager.camoufoxSharedBrowser.Swap(sharedBrowser)
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	var mismatched []string
	for _, account := range accounts {
		account.mu.Lock()
		account.config.Headless = !headed
		account.config.SharedBrowser = sharedBrowser
		if account.camoufoxModeMismatchLocked() {
			mismatched = append(mismatched, account.id)
		}
		account.mu.Unlock()
	}
	if len(mismatched) > 0 {
		manager.scheduleMismatchedReset(mismatched...)
	}
	return prevHeaded != headed || prevShared != sharedBrowser
}

// scheduleMismatchedReset 为配置不匹配的账户立即登记独占等待者以阻挡新普通租约，并在后台等全部在途租约结束后关闭旧 Worker
func (manager *accountWorkerManager) scheduleMismatchedReset(accountIDs ...string) {
	if len(accountIDs) == 0 || manager.pool == nil {
		return
	}
	ctx := manager.backgroundContext()
	scheduled := false
	for _, accountID := range accountIDs {
		wait, err := manager.pool.BeginExclusiveAccount(accountID)
		if err != nil {
			continue
		}
		scheduled = true
		go manager.resetMismatchedWhenIdle(ctx, accountID, wait)
	}
	if scheduled {
		manager.notifyScheduling()
	}
}

// resetMismatchedWhenIdle 等待账户当前在途租约全部结束后，仅在独占空闲状态下关闭与目标配置不匹配的旧 Worker
func (manager *accountWorkerManager) resetMismatchedWhenIdle(
	ctx context.Context,
	accountID string,
	wait func(context.Context) (*aistudio.AccountLease, error),
) {
	lease, err := wait(ctx)
	if err != nil {
		return
	}
	defer func() { _ = lease.Release() }()
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return
	}
	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	if !account.camoufoxModeMismatchLocked() {
		return
	}
	_ = manager.stopAccountWorker(account, "config_change")
}

// SetGlobalProxy 替换后续新建或重建 Worker 使用的默认代理
func (manager *accountWorkerManager) SetGlobalProxy(proxy string) {
	if manager == nil {
		return
	}
	trimmed := strings.TrimSpace(proxy)
	manager.hotGlobalProxy.Store(&trimmed)
}

func (manager *accountWorkerManager) currentGlobalProxy() string {
	if manager == nil {
		return ""
	}
	if proxy := manager.hotGlobalProxy.Load(); proxy != nil {
		return *proxy
	}
	return ""
}

// SetInitTimeout 替换后续冷启动与重新载入页面使用的初始化超时
func (manager *accountWorkerManager) SetInitTimeout(timeout time.Duration) {
	if manager == nil {
		return
	}
	manager.initTimeout.Store(int64(timeout))
}

func (manager *accountWorkerManager) currentInitTimeout() time.Duration {
	if manager == nil {
		return 0
	}
	return time.Duration(manager.initTimeout.Load())
}

// SetCapacity 设置常驻 Worker 数、峰值 Worker 上限与 Camoufox 启动并发，随后关闭超出峰值上限的空闲 Worker
func (manager *accountWorkerManager) SetCapacity(warmTarget int, maxActive int, startupConcurrency int) {
	manager.setLimits(warmTarget, maxActive, startupConcurrency)
	manager.dispatch.wakeHeads()
	go func() {
		for manager.reapIdleWorker(time.Now().Add(-workerIdleTimeout)) {
		}
	}()
}

// setLimits 保存 Worker 数量上限，SpiderMonkey 后端启动并发直接取峰值上限 maxActive
func (manager *accountWorkerManager) setLimits(warmTarget int, maxActive int, startupConcurrency int) {
	if manager.camoufox == "" {
		startupConcurrency = maxActive
	}
	manager.warmTarget.Store(int64(warmTarget))
	manager.maxActive.Store(int64(maxActive))
	manager.startup.setLimit(max(startupConcurrency, 1))
}

func (manager *accountWorkerManager) warmLimit() int {
	return int(manager.warmTarget.Load())
}

func (manager *accountWorkerManager) activeLimit() int {
	return int(manager.maxActive.Load())
}

// expandFailureBackoff 是后台预起待命账户失败后的退避时长
const expandFailureBackoff = time.Minute

// expandInBackground 在后台为账户启动 Worker，就绪后由调度信号唤醒排队请求
// 真正启动失败时记下 expandFailureBackoff 退避期，期间不再为该账户触发后台预起
func (manager *accountWorkerManager) expandInBackground(accountID string, modelID string) {
	ctx := manager.backgroundContext()
	go func() {
		_, err := manager.ensureWorker(ctx, accountID, modelID, false, false)
		if err == nil {
			manager.clearExpandFailed(accountID)
			return
		}
		if ctx.Err() != nil || errors.Is(err, errAccountWorkerOpening) ||
			errors.Is(err, errAccountWorkerCapacity) || errors.Is(err, errAccountRuntimeBusy) {
			return
		}
		manager.markExpandFailed(accountID)
		manager.requests.log(accountID, "WARN", "WAA Worker 后台扩容失败", "error", err)
		var startup *accountWorkerInitError
		if manager.proxyFailed != nil && errors.As(err, &startup) && proxyNetworkError(ctx, err) {
			manager.proxyFailed(startup.proxy, accountID, err)
		}
	}()
}

func (manager *accountWorkerManager) markExpandFailed(accountID string) {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return
	}
	account.mu.Lock()
	account.expandFailedUntil = time.Now().Add(expandFailureBackoff)
	account.mu.Unlock()
}

func (manager *accountWorkerManager) clearExpandFailed(accountID string) {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return
	}
	account.mu.Lock()
	account.expandFailedUntil = time.Time{}
	account.mu.Unlock()
}

func (manager *accountWorkerManager) withoutExpandBackoff(accountIDs []string) []string {
	now := time.Now()
	filtered := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		manager.mu.RLock()
		account := manager.accounts[accountID]
		manager.mu.RUnlock()
		if account != nil {
			account.mu.Lock()
			until := account.expandFailedUntil
			account.mu.Unlock()
			if until.After(now) {
				continue
			}
		}
		filtered = append(filtered, accountID)
	}
	return filtered
}

// spareForCooling 在热 Worker 账户进入长冷却（超 cooldownQueueLimit）且峰值未满时后台预起备选账户
// 原冷却 Worker 保留给其他模型或指定账户请求
func (manager *accountWorkerManager) spareForCooling(ctx context.Context, selection aistudio.AccountSelection, accountID string, until time.Time) {
	if time.Until(until) <= cooldownQueueLimit {
		return
	}
	warm := manager.WarmAccountIDs()
	if !slices.Contains(warm, accountID) || len(warm)+manager.openingCount() >= manager.activeLimit() {
		return
	}
	selection.AccountID, selection.ResourceID, selection.PreferredAccountID, selection.IgnoreQuotaCooldown = "", "", "", false
	groups, err := manager.pool.ClassifyCandidates(ctx, selection, manager.ReadyWarmAccountIDs())
	if err != nil {
		return
	}
	standby, _ := manager.runtimeAvailable(groups.StandbyReady)
	standby, _ = manager.withoutOpening(standby)
	standby = manager.withoutExpandBackoff(standby)
	if cold := manager.coldAccounts(standby); len(cold) > 0 {
		manager.expandInBackground(cold[0], selection.ModelID)
	}
}

// backgroundContext 返回后台扩容使用的 context，ResetAll 时取消
func (manager *accountWorkerManager) backgroundContext() context.Context {
	manager.backgroundMu.Lock()
	defer manager.backgroundMu.Unlock()
	return manager.background
}

// cancelBackgroundStartups 取消进行中的后台扩容并为后续扩容建立新 context
func (manager *accountWorkerManager) cancelBackgroundStartups() {
	manager.backgroundMu.Lock()
	manager.stopBackground()
	manager.background, manager.stopBackground = context.WithCancel(manager.lifecycle)
	manager.backgroundMu.Unlock()
}

// markRuntimeBusy 让被其他进程占用的账户按指数退避暂时退出候选，每段占用只记录一次
func (manager *accountWorkerManager) markRuntimeBusy(account *accountWorker, cause error) error {
	account.mu.Lock()
	first := account.busyDelay == 0
	if first {
		account.busyDelay = runtimeBusyInitialDelay
	} else {
		account.busyDelay = min(account.busyDelay*2, runtimeBusyMaxDelay)
	}
	delay := account.busyDelay
	account.busyUntil = time.Now().Add(delay)
	account.busyErr = fmt.Errorf("%w: %w", errAccountRuntimeBusy, cause)
	busyErr := account.busyErr
	label := account.label
	account.mu.Unlock()
	if first {
		manager.requests.log(label, "WARN", "WAA Worker 账户由其他进程占用", "paused", delay, "error", cause)
	}
	time.AfterFunc(delay, manager.notifyScheduling)
	return busyErr
}

// clearRuntimeBusy 在重新取得 runtime 租约后恢复账户调度
func (manager *accountWorkerManager) clearRuntimeBusy(account *accountWorker) {
	account.mu.Lock()
	wasBusy := account.busyDelay != 0
	account.busyDelay = 0
	account.busyUntil = time.Time{}
	account.busyErr = nil
	label := account.label
	account.mu.Unlock()
	if wasBusy {
		manager.requests.log(label, "INFO", "WAA Worker 账户占用解除")
	}
}

// runtimeAvailable 过滤仍在占用退避期内的账户，并返回其中一个占用原因
func (manager *accountWorkerManager) runtimeAvailable(accountIDs []string) ([]string, error) {
	now := time.Now()
	available := make([]string, 0, len(accountIDs))
	var busyErr error
	for _, accountID := range accountIDs {
		manager.mu.RLock()
		account := manager.accounts[accountID]
		manager.mu.RUnlock()
		if account == nil {
			available = append(available, accountID)
			continue
		}
		account.mu.Lock()
		busy := now.Before(account.busyUntil)
		if busy && busyErr == nil {
			busyErr = account.busyErr
		}
		account.mu.Unlock()
		if !busy {
			available = append(available, accountID)
		}
	}
	return available, busyErr
}

// workerIdleTimeout 为超出热池目标的 Worker 空闲多久后关闭
const workerIdleTimeout = 5 * time.Minute

// boundRenewInterval 是后台维护账户会话的周期
// 详见 docs/protocol.md「Windows Chrome DBSC 导入」
var boundRenewInterval = 30 * time.Second

const (
	// boundInitialBackoff 是后台 DBSC 刷新出现瞬时错误后的初始退避时长
	boundInitialBackoff = 5 * time.Minute
	// boundMaxBackoff 是后台 DBSC 刷新退避的上限
	boundMaxBackoff = 30 * time.Minute
)

// boundCaptchaBackoff 是后台 DBSC 刷新触发人机验证后的退避时长
var boundCaptchaBackoff = time.Hour

// renewBackoffRandN 是退避抖动所用的随机源，默认使用 math/rand/v2
var renewBackoffRandN = rand.N[time.Duration]

// renewBackoffDelay 对普通瞬时错误退避施加最多 20% 向下随机抖动（与 Chromium DBSC 一致），防止多账户同刻失败后挤在同一轮重试
func renewBackoffDelay(delay time.Duration) time.Duration {
	return delay - renewBackoffRandN(delay/5+1)
}

// boundRenewState 记录单个常驻账户在后台 DBSC 刷新中的被拒与退避状态
type boundRenewState struct {
	workerGen  uint64
	authGen    uint64
	refreshGen uint64
	rejected   bool
	captcha    bool
	backoff    time.Duration
	nextAt     time.Time
}

// agingRenewGap 是开始维护会话后首次提前续签、两次提前续签之间，以及账户最近一次请求到提前续签之间的最短间隔
const agingRenewGap = 5 * time.Minute

// backgroundRenewTimeout 为后台巡检中单个账户执行一次会话刷新或轮换的超时上限，沿用 oauthClientTimeout
var backgroundRenewTimeout = 30 * time.Second

// renewSessions 按 interval 在后台维护账户会话
// 每轮把页面收到的 Cookie 写回账户，再为常驻 Worker 续签 DBSC 会话与轮换非绑定会话，最后提前续签一个签发已久的会话
func (manager *accountWorkerManager) renewSessions(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	bound := make(map[string]*boundRenewState)
	lastAging, tried := time.Now(), make(map[string]time.Time)
	for {
		select {
		case <-manager.lifecycle.Done():
			return
		case <-ticker.C:
			for _, accountID := range manager.WarmAccountIDs() {
				if worker := manager.residentWorker(accountID); worker != nil {
					manager.saveReceivedCookies(accountID, worker)
				}
			}
			manager.renewBoundOnceClock(bound, time.Now)
			manager.renewUnboundOnce()
			lastAging = manager.renewAgingOnce(time.Now(), lastAging, tried)
		}
	}
}

// saveReceivedCookies 把 Worker 页面收到的 Cookie 写回账户，失败时记日志
func (manager *accountWorkerManager) saveReceivedCookies(accountID string, worker managedWorker) {
	if manager.refresher == nil || manager.pool == nil {
		return
	}
	_, authGen, ok := manager.pool.StorageStateSnapshot(accountID)
	if !ok {
		return
	}
	if err := manager.refresher.saveCookies(accountID, authGen, worker.TakeReceivedCookies()); err != nil {
		manager.requests.log(manager.accountLabel(accountID), "WARN", "页面 Cookie 写回失败", "error", err)
	}
}

// saveBrowserCookies 把 Camoufox 中变化后的 Cookie 写回账户，认证版本号已不是 authGen 时丢弃
func (manager *accountWorkerManager) saveBrowserCookies(accountID string, authGen uint64, encoded []byte) {
	var cookies []aistudio.StateCookie
	err := json.Unmarshal(encoded, &cookies)
	if err == nil {
		err = manager.pool.ReplaceCookiesForGeneration(accountID, authGen, cookies)
	}
	if err != nil {
		manager.requests.log(manager.accountLabel(accountID), "WARN", "页面 Cookie 写回失败", "error", err)
	}
}

// recoverSession 为后台发现会话失效的账户恢复一次登录，有 Worker 时先重新载入页面确认，Google 拒绝登录材料时账户转为需要登录
// 忽略额度冷却以免处于冷却的空闲账户无法恢复；账户正忙时返回包装 ErrRenewalUnfinished 的错误供后台稍后重试
func (manager *accountWorkerManager) recoverSession(accountID string, cause error) error {
	ctx, cancel := context.WithTimeout(manager.lifecycle, manager.currentInitTimeout())
	defer cancel()
	lease, waitable, err := manager.pool.TryAcquireFor(ctx, aistudio.AccountSelection{AccountID: accountID, IgnoreQuotaCooldown: true})
	if err != nil {
		return errors.Join(cause, err)
	}
	if lease == nil {
		if waitable {
			return unfinishedRenewalError{err: cause}
		}
		return cause
	}
	defer lease.Release()
	ctx = aistudio.ContextWithAccountLease(ctx, lease)
	if manager.residentWorker(accountID) != nil {
		_, err := manager.PageCatalog(ctx, accountID, true)
		if err != nil && !aistudio.DefinitiveAuthenticationFailure(err) && renewalInterrupted(err) {
			return unfinishedRenewalError{err: err}
		}
		return err
	}
	return manager.refresher.Recover(ctx, cause, lease.AuthGeneration())
}

// renewAgingOnce 在 now 为至多一个签发已久的会话提前重新签发登录，返回这次续签的时间，没有续签时返回 last
// last 是上一次提前续签或开始维护会话的时间，距它不足 agingRenewGap 时不处理；tried 是各账户上一次提前续签的时间，24 小时内不再尝试
func (manager *accountWorkerManager) renewAgingOnce(now time.Time, last time.Time, tried map[string]time.Time) time.Time {
	if manager.refresher == nil || manager.pool == nil || now.Sub(last) < agingRenewGap {
		return last
	}
	for _, accountID := range manager.pool.EnabledAccounts() {
		if now.Sub(tried[accountID]) < 24*time.Hour || !manager.refresher.sessionAging(accountID, now) {
			continue
		}
		if busy, used := manager.pool.Activity(accountID); busy || now.Sub(used) < agingRenewGap {
			continue
		}
		if !manager.renewAging(accountID) {
			continue
		}
		tried[accountID] = now
		return now
	}
	return last
}

// renewAging 为账户提前重新签发登录并重建原有的 Worker，续签失败时现有会话继续使用；未拿到租约时返回 false
func (manager *accountWorkerManager) renewAging(accountID string) bool {
	ctx, cancel := context.WithTimeout(manager.lifecycle, manager.currentInitTimeout())
	defer cancel()
	lease, _, err := manager.pool.TryAcquireFor(ctx, aistudio.AccountSelection{AccountID: accountID, IgnoreQuotaCooldown: true})
	if err != nil || lease == nil {
		return false
	}
	defer lease.Release()
	ctx = aistudio.ContextWithAccountLease(ctx, lease)
	resident := manager.residentWorker(accountID) != nil
	err = manager.refresher.Refresh(ctx, lease.AuthGeneration())
	if errors.Is(err, chromeauth.ErrCredentialsRejected) {
		manager.pool.MarkLoginExpiring(accountID)
	}
	if err == nil && resident {
		_, _ = manager.PageCatalog(ctx, accountID, false)
	}
	return true
}

// renewUnboundOnce 对运行中的 SpiderMonkey 非设备绑定 Worker 在空闲期执行到期 RotateCookies
// Camoufox 后端由浏览器自行维护
func (manager *accountWorkerManager) renewUnboundOnce() {
	if manager.refresher == nil || manager.pool == nil {
		return
	}
	warm := manager.WarmAccountIDs()
	manager.refresher.pruneUnboundSchedules(warm)
	if len(warm) == 0 {
		return
	}
	for _, accountID := range warm {
		if manager.lifecycle.Err() != nil {
			return
		}
		manager.mu.RLock()
		account := manager.accounts[accountID]
		manager.mu.RUnlock()
		if account == nil {
			continue
		}
		account.mu.Lock()
		worker := account.worker
		generation := account.generation.Load()
		label := account.label
		account.mu.Unlock()
		if worker == nil || !worker.IsSpiderMonkey() {
			continue
		}
		state, authGen, ok := manager.pool.StorageStateSnapshot(accountID)
		if !ok {
			continue
		}
		err := manager.refresher.renewUnboundWorkerState(manager.lifecycle, accountID, state, authGen, generation, worker.PageLoadedAt(), worker.RotateSessionCookies)
		if err == nil {
			continue
		}
		if manager.lifecycle.Err() != nil {
			return
		}
		_, latestAuthGen, ok := manager.pool.StorageStateSnapshot(accountID)
		if !ok || manager.WorkerGeneration(accountID) != generation || latestAuthGen != authGen {
			manager.refresher.resetUnboundSchedule(accountID)
			continue
		}
		if aistudio.DefinitiveAuthenticationFailure(err) {
			err = manager.recoverSession(accountID, err)
			if err == nil {
				manager.refresher.resetUnboundSchedule(accountID)
				continue
			}
			if errors.Is(err, aistudio.ErrRenewalUnfinished) {
				manager.refresher.recordUnboundFailure(accountID, authGen, generation, err, time.Now())
			}
		}
		if err != nil {
			if manager.lifecycle.Err() != nil {
				return
			}
			manager.requests.log(label, "WARN", "后台轮换非绑定会话 Cookie 失败", "error", err)
		}
	}
}

// boundRenewBackoff 返回本次 DBSC 刷新失败后的基础退避时长及是否属于人机验证退避
func boundRenewBackoff(previous *boundRenewState, err error) (time.Duration, bool) {
	if errors.Is(err, chromeauth.ErrBoundCaptcha) || errors.Is(err, aistudio.ErrSessionCaptcha) {
		return boundCaptchaBackoff, true
	}
	if previous == nil || previous.captcha || previous.backoff < boundInitialBackoff {
		return boundInitialBackoff, false
	}
	return min(previous.backoff*2, boundMaxBackoff), false
}

// renewBoundOnceClock 以 nowFn 为每个账户分别取当前时刻执行一轮后台 DBSC 刷新，会话被拒的代际跳过重试，瞬时失败按指数退避重试
func (manager *accountWorkerManager) renewBoundOnceClock(states map[string]*boundRenewState, nowFn func() time.Time) {
	warm := manager.WarmAccountIDs()
	if len(warm) == 0 || manager.refresher == nil || manager.pool == nil {
		clear(states)
		return
	}
	for id := range states {
		if !slices.Contains(warm, id) {
			delete(states, id)
		}
	}
	for _, accountID := range warm {
		if manager.lifecycle.Err() != nil {
			return
		}
		now := nowFn()
		generation := manager.WorkerGeneration(accountID)
		_, authGen, ok := manager.pool.StorageStateSnapshot(accountID)
		if !ok {
			delete(states, accountID)
			continue
		}
		refreshGen := manager.refresher.boundRefreshGen(accountID)
		entry := states[accountID]
		if entry != nil && (entry.workerGen != generation || entry.authGen != authGen || entry.refreshGen != refreshGen) {
			delete(states, accountID)
			entry = nil
		}
		if entry != nil && (entry.rejected || now.Before(entry.nextAt)) {
			continue
		}
		renewCtx, cancel := context.WithTimeout(manager.lifecycle, backgroundRenewTimeout)
		err := manager.refresher.ensureBoundAccount(renewCtx, accountID)
		cancel()
		if err == nil {
			delete(states, accountID)
			continue
		}
		if manager.lifecycle.Err() != nil {
			return
		}
		// 刷新在途若账户已重新登录、Worker 已重建或请求路径已成功刷新，丢弃旧代际错误，避免对新会话误触发恢复或退避
		_, latestAuthGen, ok := manager.pool.StorageStateSnapshot(accountID)
		latestRefreshGen := manager.refresher.boundRefreshGen(accountID)
		if !ok || manager.WorkerGeneration(accountID) != generation || latestAuthGen != authGen || latestRefreshGen != refreshGen {
			delete(states, accountID)
			continue
		}
		if errors.Is(err, camoufoxnative.ErrAuthenticationRequired) {
			if err = manager.recoverSession(accountID, err); err == nil {
				delete(states, accountID)
				continue
			}
			if !errors.Is(err, aistudio.ErrRenewalUnfinished) {
				states[accountID] = &boundRenewState{workerGen: generation, authGen: authGen, refreshGen: refreshGen, rejected: true}
				manager.requests.log(manager.accountLabel(accountID), "WARN", "后台刷新绑定会话失败", "error", err)
				continue
			}
		}
		backoff, captcha := boundRenewBackoff(entry, err)
		delay := backoff
		if !captcha {
			delay = renewBackoffDelay(backoff)
		}
		states[accountID] = &boundRenewState{
			workerGen:  generation,
			authGen:    authGen,
			refreshGen: refreshGen,
			captcha:    captcha,
			backoff:    backoff,
			nextAt:     nowFn().Add(delay),
		}
		manager.requests.log(manager.accountLabel(accountID), "WARN", "后台刷新绑定会话失败", "error", err)
	}
}

// reapIdleWorkers 定期关闭不可用账户的 Worker，以及超出热池目标且空闲超时的 Worker
func (manager *accountWorkerManager) reapIdleWorkers() {
	ticker := time.NewTicker(workerIdleTimeout / 10)
	defer ticker.Stop()
	for {
		select {
		case <-manager.lifecycle.Done():
			return
		case <-ticker.C:
			manager.reapUnusableWorkers()
			for manager.reapIdleWorker(time.Now().Add(-workerIdleTimeout)) {
			}
		}
	}
}

// reapUnusableWorkers 关闭需要重新登录或服务受限的账户的空闲 Worker，并用可用账户补足常驻名额
func (manager *accountWorkerManager) reapUnusableWorkers() {
	reaped := false
	for _, accountID := range manager.pool.UnusableAccounts(manager.WarmAccountIDs()) {
		if busy, _ := manager.pool.Activity(accountID); busy || manager.victimReserved(accountID) {
			continue
		}
		manager.reserveVictim(accountID)
		evicted, err := manager.evictIdleWorker(manager.lifecycle, accountID, "account_unusable")
		manager.releaseVictim(accountID)
		if err != nil {
			manager.requests.log(accountID, "WARN", "WAA Worker 空闲回收失败", "error", err)
			continue
		}
		reaped = reaped || evicted
	}
	if reaped {
		manager.StartPrewarm(manager.backgroundContext())
	}
}

// reapIdleWorker 关闭一个多余的空闲 Worker 并返回是否关闭：超出峰值上限时立即关闭，否则只关闭最近使用早于 before 的
func (manager *accountWorkerManager) reapIdleWorker(before time.Time) bool {
	manager.rebalanceMu.Lock()
	warm := len(manager.WarmAccountIDs())
	if len(manager.openings) > 0 || warm <= manager.warmLimit() {
		manager.rebalanceMu.Unlock()
		return false
	}
	victim := manager.idleWarmVictim("")
	if victim == "" {
		manager.rebalanceMu.Unlock()
		return false
	}
	manager.mu.RLock()
	account := manager.accounts[victim]
	manager.mu.RUnlock()
	_, lastUsed := manager.pool.Activity(victim)
	if warm <= manager.activeLimit() &&
		(lastUsed.After(before) || account != nil && time.Unix(0, account.readyAt.Load()).After(before)) {
		manager.rebalanceMu.Unlock()
		return false
	}
	manager.reserveVictim(victim)
	manager.rebalanceMu.Unlock()
	evicted, err := manager.evictIdleWorker(manager.lifecycle, victim, "idle_reclaim")
	manager.releaseVictim(victim)
	if err != nil {
		manager.requests.log(victim, "WARN", "WAA Worker 空闲回收失败", "error", err)
		return false
	}
	return evicted
}

// forwardPoolChanges 在账户池租约或状态变化后唤醒排队请求
func (manager *accountWorkerManager) forwardPoolChanges() {
	changed := manager.pool.Changed()
	for {
		select {
		case <-manager.lifecycle.Done():
			return
		case <-changed:
			// 先取下一次变化的通道，唤醒期间的变化才不会漏掉
			changed = manager.pool.Changed()
			manager.dispatch.wakeHeads()
		}
	}
}

// schedulingChanged 返回下一次 Worker 容量或热池状态变化时关闭的通道
func (manager *accountWorkerManager) schedulingChanged() <-chan struct{} {
	manager.signalMu.Lock()
	defer manager.signalMu.Unlock()
	return manager.signal
}

// notifyScheduling 在 Worker 容量或热池变化后唤醒等待请求
func (manager *accountWorkerManager) notifyScheduling() {
	manager.signalMu.Lock()
	close(manager.signal)
	manager.signal = make(chan struct{})
	manager.signalMu.Unlock()
	manager.dispatch.wakeHeads()
}

// finishOpening 结束账户 Worker 启动占位并唤醒等待容量的请求；调用方必须持有 rebalanceMu
func (manager *accountWorkerManager) finishOpening(accountID string, opening chan struct{}) {
	delete(manager.openings, accountID)
	close(opening)
	manager.notifyScheduling()
}

func (manager *accountWorkerManager) Add(account *aistudio.Account) error {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.closed {
		return fmt.Errorf("WAA worker manager 已关闭")
	}
	if _, exists := manager.accounts[account.ID]; exists {
		return fmt.Errorf("WAA worker 账户已存在: %s", account.ID)
	}
	manager.accounts[account.ID] = manager.newAccountWorker(account)
	return nil
}

// Reset 关闭账户当前 WAA worker 并保留重建配置
func (manager *accountWorkerManager) Reset(accountID string) error {
	return manager.reset(accountID, "")
}

// reset 关闭账户当前 WAA worker 并保留重建配置，trigger 为停止日志记录的起因，为空时不记录
func (manager *accountWorkerManager) reset(accountID string, trigger string) error {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return fmt.Errorf("WAA worker 账户不存在: %s", accountID)
	}
	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	return manager.stopAccountWorker(account, trigger)
}

// stopAccountWorker 关闭账户当前 Worker 并记录停止阶段日志，调用方必须持有 account.startupMu 与 account.mu
// trigger 为 idle_reclaim 时结束日志附带关闭后的热池 Worker 数
func (manager *accountWorkerManager) stopAccountWorker(account *accountWorker, trigger string) error {
	if account.worker == nil && account.cleanupWorker == nil && account.runtimeLease == nil && account.cleanupLease == nil {
		return nil
	}
	startedAt := time.Now()
	pid := 0
	if account.worker != nil {
		pid = account.worker.State().PID
	} else if account.cleanupWorker != nil {
		pid = account.cleanupWorker.State().PID
	}
	stage := api.LogStage{Name: "WAA Worker 停止"}
	var attrs []any
	if trigger != "" {
		attrs = append(attrs, "trigger", trigger)
	}
	manager.requests.logStage(account.label, "INFO", stage, "WAA Worker 停止", append(attrs, "pid", pid)...)
	if err := manager.closeAccountWorker(account); err != nil {
		stage.State = "failed"
		manager.requests.logStage(account.label, "ERROR", stage, "WAA Worker 停止失败", append(attrs, "pid", pid, "duration", time.Since(startedAt), "error", err)...)
		return err
	}
	if trigger == "idle_reclaim" {
		attrs = append(attrs, "workers", fmt.Sprintf("%d/%d", len(manager.WarmAccountIDs()), manager.activeLimit()))
	}
	stage.State = "completed"
	manager.requests.logStage(account.label, "INFO", stage, "WAA Worker 已停止", append(attrs, "pid", pid, "duration", time.Since(startedAt))...)
	return nil
}

// MergeCookies 把账户在页面之外取得的响应 Cookie 写入账户当前 Worker 的页面，没有 Worker 时直接返回
func (manager *accountWorkerManager) MergeCookies(ctx context.Context, accountID string, headers []string, requestURL string) error {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return nil
	}
	account.mu.Lock()
	worker := account.worker
	account.mu.Unlock()
	if worker == nil {
		return nil
	}
	return worker.MergeSetCookieHeaders(ctx, headers, requestURL)
}

// WorkerGeneration 返回账户当前 Worker 代际号，账户不存在时返回 0
func (manager *accountWorkerManager) WorkerGeneration(accountID string) uint64 {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return 0
	}
	return account.generation.Load()
}

// currentWorkerGeneration 返回账户当前运行中 Worker 的版本号，没有运行中 Worker 时 ok 为 false
func (manager *accountWorkerManager) currentWorkerGeneration(accountID string) (uint64, bool) {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return 0, false
	}
	account.mu.Lock()
	running := account.worker != nil
	generation := account.generation.Load()
	account.mu.Unlock()
	return generation, running
}

// WorkerBrowserStorageState 返回账户当前运行中 Worker 的浏览器 Cookie 状态与版本号，没有运行中 Worker 时 running 为 false
func (manager *accountWorkerManager) WorkerBrowserStorageState(ctx context.Context, accountID string) (aistudio.StorageState, uint64, bool, error) {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return aistudio.StorageState{}, 0, false, nil
	}
	account.mu.Lock()
	worker := account.worker
	generation := account.generation.Load()
	account.mu.Unlock()
	if worker == nil {
		return aistudio.StorageState{}, generation, false, nil
	}
	state, err := worker.BrowserStorageState(ctx)
	return state, generation, true, err
}

// ResetForGeneration 在调用方已持有认证刷新窗口时，仅关闭版本号仍为 generation 的运行中 Worker
func (manager *accountWorkerManager) ResetForGeneration(accountID string, generation uint64) error {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return nil
	}
	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	if account.worker == nil || account.generation.Load() != generation {
		return nil
	}
	account.worker.Retire()
	return manager.stopAccountWorker(account, "cookie_recovery")
}

// ResetIfGeneration 等待活动请求结束后仅关闭产生当前失败的 Worker
func (manager *accountWorkerManager) ResetIfGeneration(ctx context.Context, accountID string, generation uint64) (err error) {
	lease, err := manager.pool.AcquireAccount(ctx, accountID)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lease.Release()) }()
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return fmt.Errorf("WAA worker 账户不存在: %s", accountID)
	}
	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	if account.generation.Load() != generation {
		return nil
	}
	if account.worker != nil {
		account.worker.Retire()
	}
	return manager.stopAccountWorker(account, "")
}

// prepareUpdate 关闭账户旧 Worker 并持 account.startupMu 返回待发布更新
// 调用方必须随后调用 Commit 或 Discard 释放启动锁
func (manager *accountWorkerManager) prepareUpdate(
	account *aistudio.Account,
	config aistudio.AccountConfig,
) (*accountWorkerUpdate, error) {
	manager.mu.RLock()
	worker := manager.accounts[account.ID]
	manager.mu.RUnlock()
	if worker == nil {
		return nil, fmt.Errorf("WAA worker 账户不存在: %s", account.ID)
	}
	update := &accountWorkerUpdate{
		account: worker, config: manager.workerConfigFor(account, config), label: config.Label,
	}
	worker.startupMu.Lock()
	worker.mu.Lock()
	if worker.worker != nil || worker.cleanupWorker != nil || worker.runtimeLease != nil || worker.cleanupLease != nil {
		if err := manager.closeAccountWorker(worker); err != nil {
			worker.mu.Unlock()
			worker.startupMu.Unlock()
			return nil, err
		}
	}
	worker.mu.Unlock()
	return update, nil
}

// Commit 写入已准备的 Worker 配置与标签并释放 account.startupMu
func (update *accountWorkerUpdate) Commit() {
	update.account.mu.Lock()
	update.account.config = update.config
	update.account.label = update.label
	update.account.mu.Unlock()
	update.account.startupMu.Unlock()
}

// Discard 放弃已准备的 Worker 更新并释放 account.startupMu
func (update *accountWorkerUpdate) Discard() {
	update.account.startupMu.Unlock()
}

// ResetAll 关闭全部账户当前 worker 并保留后续按需重建能力
func (manager *accountWorkerManager) ResetAll() error {
	manager.cancelBackgroundStartups()
	manager.mu.RLock()
	accountIDs := make([]string, 0, len(manager.accounts))
	for accountID := range manager.accounts {
		accountIDs = append(accountIDs, accountID)
	}
	manager.mu.RUnlock()
	resetResults := make(chan error, len(accountIDs))
	var resets sync.WaitGroup
	for _, accountID := range accountIDs {
		resets.Add(1)
		go func(accountID string) {
			defer resets.Done()
			resetResults <- manager.Reset(accountID)
		}(accountID)
	}
	resets.Wait()
	close(resetResults)
	var resetErrors []error
	for resetErr := range resetResults {
		resetErrors = append(resetErrors, resetErr)
	}
	return errors.Join(resetErrors...)
}

// Remove 从管理器摘除账户配置并关闭其 Worker；先在 rebalanceMu 与 mu 下摘除，释锁后再关闭
func (manager *accountWorkerManager) Remove(accountID string) error {
	manager.rebalanceMu.Lock()
	manager.mu.Lock()
	account := manager.accounts[accountID]
	if account == nil {
		manager.mu.Unlock()
		manager.rebalanceMu.Unlock()
		return fmt.Errorf("WAA worker 账户不存在: %s", accountID)
	}
	delete(manager.accounts, accountID)
	manager.mu.Unlock()
	manager.rebalanceMu.Unlock()

	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	return manager.closeAccountWorker(account)
}

func (manager *accountWorkerManager) newAccountWorker(account *aistudio.Account) *accountWorker {
	return &accountWorker{id: account.ID, label: account.Config.Label, config: manager.workerConfig(account)}
}

func (manager *accountWorkerManager) workerConfig(account *aistudio.Account) camoufoxnative.Options {
	return manager.workerConfigFor(account, account.Config)
}

func (manager *accountWorkerManager) workerConfigFor(
	account *aistudio.Account,
	config aistudio.AccountConfig,
) camoufoxnative.Options {
	proxy := strings.TrimSpace(config.Proxy)
	if proxy == "" {
		proxy = account.PoolProxy(manager.currentGlobalProxy())
	}
	return camoufoxnative.Options{
		ExecutablePath:   manager.camoufox,
		StorageStatePath: account.StoragePath,
		Locale:           config.Locale,
		Timezone:         config.Timezone,
		Proxy:            proxy,
		Headless:         !manager.camoufoxHeaded.Load(),
		SharedBrowser:    manager.camoufoxSharedBrowser.Load(),
		AuthUser:         config.AuthUser,
	}
}

// WarmAccountIDs 返回当前驻留热池的账户 ID（仅检查 warm 标记，不校验 Worker 健康状态）
func (manager *accountWorkerManager) WarmAccountIDs() []string {
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	warm := make([]string, 0, len(accounts))
	for _, account := range accounts {
		if account.warm.Load() {
			warm = append(warm, account.id)
		}
	}
	return warm
}

type workerOccupancy struct {
	accountIDs []string
	slots      int
}

// occupiedWorkers 返回仍持有进程或运行锁的账户与容量槽位
func (manager *accountWorkerManager) occupiedWorkers() workerOccupancy {
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	occupied := workerOccupancy{accountIDs: make([]string, 0, len(accounts))}
	for _, account := range accounts {
		account.mu.Lock()
		if account.worker != nil || account.cleanupWorker != nil || account.runtimeLease != nil || account.cleanupLease != nil {
			occupied.accountIDs = append(occupied.accountIDs, account.id)
		}
		if account.worker != nil {
			occupied.slots++
		}
		if account.cleanupWorker != nil {
			occupied.slots++
		}
		if account.worker == nil && account.cleanupWorker == nil && account.runtimeLease != nil {
			occupied.slots++
		}
		if account.cleanupWorker == nil && account.cleanupLease != nil {
			occupied.slots++
		}
		account.mu.Unlock()
	}
	return occupied
}

// ReadyWarmAccountIDs 返回热池中处于 WorkerReady 或 WorkerBusy、可立即生成 proof 的账户 ID
func (manager *accountWorkerManager) ReadyWarmAccountIDs() []string {
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	warm := make([]string, 0, len(accounts))
	for _, account := range accounts {
		if !account.warm.Load() {
			continue
		}
		account.mu.Lock()
		worker := account.worker
		matches := worker != nil && !account.camoufoxModeMismatchLocked()
		if matches {
			phase := worker.State().Phase
			matches = phase == aistudio.WorkerReady || phase == aistudio.WorkerBusy
		}
		account.mu.Unlock()
		if matches {
			warm = append(warm, account.id)
		}
	}
	return warm
}

func (manager *accountWorkerManager) coldAccounts(accountIDs []string) []string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	cold := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		account := manager.accounts[accountID]
		if account != nil && !account.warm.Load() {
			cold = append(cold, accountID)
		}
	}
	return cold
}

// PrewarmTarget 返回当前配置需要预热的账户数
func (manager *accountWorkerManager) PrewarmTarget() int {
	available := 0
	for _, status := range manager.pool.Status() {
		if !status.Enabled || (status.State != aistudio.AccountReady && status.State != aistudio.AccountBusy && status.State != aistudio.AccountCooldown) {
			continue
		}
		if models, err := manager.pool.BootstrapModels(status.ID); err == nil && len(models) > 0 {
			available++
		}
	}
	return min(int(manager.warmTarget.Load()), available)
}

func (manager *accountWorkerManager) classifyBootstrapCandidates(
	ctx context.Context,
	warm []string,
) (aistudio.AccountCandidateGroups, error) {
	combined := aistudio.AccountCandidateGroups{}
	seenWarmReady := make(map[string]struct{})
	seenWarmAvailable := make(map[string]struct{})
	seenWarmBusy := make(map[string]struct{})
	seenStandbyReady := make(map[string]struct{})
	seenStandbyBusy := make(map[string]struct{})
	appendUnique := func(target *[]string, seen map[string]struct{}, values []string) {
		for _, value := range values {
			if _, exists := seen[value]; exists {
				continue
			}
			seen[value] = struct{}{}
			*target = append(*target, value)
		}
	}
	modelIDs := make([]string, 0)
	seenModels := make(map[string]struct{})
	for _, status := range manager.pool.Status() {
		if !status.Enabled {
			continue
		}
		models, err := manager.pool.BootstrapModels(status.ID)
		if err != nil {
			continue
		}
		for _, modelID := range models {
			if _, exists := seenModels[modelID]; exists {
				continue
			}
			seenModels[modelID] = struct{}{}
			modelIDs = append(modelIDs, modelID)
		}
	}
	var matched bool
	for _, modelID := range modelIDs {
		groups, err := manager.pool.ClassifyCandidates(ctx, aistudio.AccountSelection{
			ModelID: modelID, Method: "generateContent",
		}, warm)
		if errors.Is(err, aistudio.ErrModelNotFound) {
			continue
		}
		if err != nil {
			return aistudio.AccountCandidateGroups{}, err
		}
		matched = true
		combined.Eligible = combined.Eligible || groups.Eligible
		if combined.EarliestCooldown.Until.IsZero() || !groups.EarliestCooldown.Until.IsZero() && groups.EarliestCooldown.Until.Before(combined.EarliestCooldown.Until) {
			combined.EarliestCooldown = groups.EarliestCooldown
		}
		appendUnique(&combined.WarmReady, seenWarmReady, groups.WarmReady)
		appendUnique(&combined.WarmAvailable, seenWarmAvailable, groups.WarmAvailable)
		appendUnique(&combined.WarmBusy, seenWarmBusy, groups.WarmBusy)
		appendUnique(&combined.StandbyReady, seenStandbyReady, groups.StandbyReady)
		appendUnique(&combined.StandbyBusy, seenStandbyBusy, groups.StandbyBusy)
	}
	if !matched {
		return aistudio.AccountCandidateGroups{}, aistudio.ErrNoEligibleAccount
	}
	combined.StandbyReady = manager.pool.PreferWarmPool(combined.StandbyReady, warm)
	combined.StandbyBusy = manager.pool.PreferWarmPool(combined.StandbyBusy, warm)
	return combined, nil
}

// WorkerFailed 返回账户驻留 worker 是否已经失败
func (manager *accountWorkerManager) WorkerFailed(accountID string) bool {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return false
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	return account.worker != nil && account.worker.State().Phase == aistudio.WorkerFailed
}

// Worker 在活动上限内返回账户的通用 WAA preparer
func (manager *accountWorkerManager) Worker(ctx context.Context, accountID string, modelID string) (aistudio.ProtectedPreparer, error) {
	return manager.ensureWorker(ctx, accountID, modelID, true, false)
}

// PageCatalog 返回账户页面载入时目录 RPC 的响应
// - 已有常驻 Worker：直接返回当前页面目录；reload 为 true 时先刷新 DBSC 并重载页面，认证失效时恢复后重建
// - 无常驻 Worker：常驻名额未满或 ctx 要求 ResidentCatalog 时启动常驻 Worker，否则临时载入页面后即关闭
func (manager *accountWorkerManager) PageCatalog(ctx context.Context, accountID string, reload bool) (camoufoxnative.PageCatalog, error) {
	if err := manager.waitOpening(ctx, accountID); err != nil {
		return camoufoxnative.PageCatalog{}, err
	}
	if worker := manager.residentWorker(accountID); worker != nil {
		if !reload {
			return worker.PageCatalog(), nil
		}
		generation := authGeneration(ctx)
		var workerGen uint64
		var hadWorker bool
		if manager.refresher != nil {
			workerGen, hadWorker = manager.refresher.currentWorkerGeneration(ctx)
		}
		var err error
		if manager.refresher != nil {
			err = manager.refresher.ensureBoundAccount(ctx, accountID)
		}
		if err == nil {
			err = manager.reloadWorker(ctx, accountID, worker)
		}
		if err == nil {
			return worker.PageCatalog(), nil
		}
		if !aistudio.DefinitiveAuthenticationFailure(err) || manager.refresher == nil {
			return camoufoxnative.PageCatalog{}, err
		}
		recovered, recoverErr := manager.refresher.recoverWorkerFromDisk(ctx, generation, workerGen, hadWorker)
		if recoverErr != nil {
			return camoufoxnative.PageCatalog{}, &accountWorkerInitError{err: fmt.Errorf("%w: %w", aistudio.ErrRenewalUnfinished, recoverErr), authHandled: true}
		}
		if !recovered {
			if err := manager.refresher.Recover(ctx, err, generation); err != nil {
				return camoufoxnative.PageCatalog{}, &accountWorkerInitError{err: err, authHandled: true}
			}
		}
	}
	preparer, err := manager.ensureWorker(ctx, accountID, "", true, !aistudio.ResidentCatalog(ctx))
	if err == nil {
		return preparer.(*accountWorkerPreparer).worker.PageCatalog(), nil
	}
	if !errors.Is(err, errAccountWorkerCapacity) {
		return camoufoxnative.PageCatalog{}, err
	}
	return manager.loadTemporaryPage(ctx, accountID)
}

// ProtocolHeaders 返回账户页面的公共协议头：有常驻 Worker 时取其当前页面，否则取最近一次页面载入，账户没有载入过页面时先临时载入
func (manager *accountWorkerManager) ProtocolHeaders(ctx context.Context, accountID string) (http.Header, error) {
	if worker := manager.residentWorker(accountID); worker != nil {
		return worker.ProtocolHeaders(ctx, accountID)
	}
	if headers := manager.lastPageHeaders(accountID); headers != nil {
		return headers, nil
	}
	if _, err := manager.PageCatalog(ctx, accountID, false); err != nil {
		return nil, err
	}
	if worker := manager.residentWorker(accountID); worker != nil {
		return worker.ProtocolHeaders(ctx, accountID)
	}
	return manager.lastPageHeaders(accountID), nil
}

// waitOpening 等待账户正在启动的常驻 Worker 结束启动
func (manager *accountWorkerManager) waitOpening(ctx context.Context, accountID string) error {
	manager.rebalanceMu.Lock()
	opening := manager.openings[accountID]
	manager.rebalanceMu.Unlock()
	if opening == nil {
		return nil
	}
	endWait := beginOpeningWait(ctx)
	defer endWait()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-opening:
		return nil
	}
}

// beginOpeningWait 将 ctx 中账户租约标为等待 Worker 启动占位，使启动期认证续签不等待它
func beginOpeningWait(ctx context.Context) func() {
	lease, ok := aistudio.AccountLeaseFromContext(ctx)
	if !ok {
		return func() {}
	}
	return lease.BeginOpeningWait()
}

// residentWorker 返回账户已就绪的常驻 Worker，没有时返回 nil
func (manager *accountWorkerManager) residentWorker(accountID string) managedWorker {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return nil
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	if account.worker == nil {
		return nil
	}
	if phase := account.worker.State().Phase; phase != aistudio.WorkerReady && phase != aistudio.WorkerBusy {
		return nil
	}
	return account.worker
}

// reloadWorker 占用一个启动名额在常驻 Worker 中按官网冷启动重新载入页面，新页面就绪后切换
func (manager *accountWorkerManager) reloadWorker(ctx context.Context, accountID string, worker managedWorker) error {
	label := manager.accountLabel(accountID)
	if err := manager.startup.acquire(ctx, ""); err != nil {
		return err
	}
	defer manager.startup.release()
	startedAt := time.Now()
	reloadCtx, cancel := context.WithTimeout(ctx, manager.currentInitTimeout())
	err := worker.Reload(reloadCtx)
	cancel()
	if err != nil {
		manager.requests.log(label, "WARN", "WAA Worker 重新载入页面失败", "duration", time.Since(startedAt), "error", err)
		return err
	}
	if err := manager.rememberPageHeaders(accountID, worker); err != nil {
		return err
	}
	if pageModel := worker.PageModel(); pageModel != "" {
		manager.requests.log(label, "INFO", "WAA Worker 页面已重新载入", "page_model", pageModel, "duration", time.Since(startedAt))
	} else {
		manager.requests.log(label, "INFO", "WAA Worker 页面已重新载入", "duration", time.Since(startedAt))
	}
	return nil
}

// loadTemporaryPage 以账户 runtime 临时载入页面，取得目录响应与公共头后关闭
func (manager *accountWorkerManager) loadTemporaryPage(ctx context.Context, accountID string) (camoufoxnative.PageCatalog, error) {
	preparer, err := manager.startAuthenticatedWorker(context.WithValue(ctx, temporaryPageKey{}, true), accountID)
	if err != nil {
		return camoufoxnative.PageCatalog{}, err
	}
	catalog := preparer.worker.PageCatalog()
	if !preparer.pending {
		return catalog, nil
	}
	if err := closePendingWorker(preparer); err != nil {
		return camoufoxnative.PageCatalog{}, err
	}
	manager.requests.logStage(preparer.account.label, "INFO", api.LogStage{Name: "WAA Worker 启动", State: "completed"}, "WAA Worker 临时页面已关闭",
		"page_model", preparer.pageModel, "duration", time.Since(preparer.startedAt))
	return catalog, nil
}

// rememberPageHeaders 记下账户最近一次页面载入的公共协议头，把载入期间收到的 Cookie 写回账户，并在后台记下页面得知的 Drive 授权状态
func (manager *accountWorkerManager) rememberPageHeaders(accountID string, worker managedWorker) error {
	headers, err := worker.ProtocolHeaders(context.Background(), accountID)
	if err != nil {
		return err
	}
	manager.headersMu.Lock()
	manager.pageHeaders[accountID] = headers
	manager.headersMu.Unlock()
	manager.saveReceivedCookies(accountID, worker)
	if native, ok := worker.(*aistudio.NativeWorker); ok && manager.pool != nil {
		manager.pool.ObservePageDriveAccess(accountID, native)
	}
	return nil
}

// lastPageHeaders 返回账户最近一次页面载入的公共协议头，没有载入过时返回 nil
func (manager *accountWorkerManager) lastPageHeaders(accountID string) http.Header {
	manager.headersMu.Lock()
	defer manager.headersMu.Unlock()
	return manager.pageHeaders[accountID].Clone()
}

func (manager *accountWorkerManager) accountLabel(accountID string) string {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return accountID
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	return account.label
}

// readyWorker 检查账户是否已有就绪的常驻 Worker；正在关闭时返回未就绪，残留待清理资源时返回错误
func (manager *accountWorkerManager) readyWorker(accountID string) (aistudio.ProtectedPreparer, bool, error) {
	manager.mu.RLock()
	if manager.closed {
		manager.mu.RUnlock()
		return nil, false, fmt.Errorf("WAA worker manager 已关闭")
	}
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return nil, false, fmt.Errorf("账户不存在: %s", accountID)
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	manager.mu.RLock()
	active := !manager.closed && manager.accounts[accountID] == account
	manager.mu.RUnlock()
	if !active {
		return nil, false, fmt.Errorf("账户不存在: %s", accountID)
	}
	if account.closing != nil {
		return nil, false, nil
	}
	if accountWorkerCleanupPending(account) {
		return nil, false, fmt.Errorf("%w: %s", errAccountWorkerCleanupPending, accountID)
	}
	if account.worker != nil {
		phase := account.worker.State().Phase
		if phase == aistudio.WorkerReady || phase == aistudio.WorkerBusy {
			return &accountWorkerPreparer{
				account: account, worker: account.worker, pageModel: account.worker.PageModel(),
			}, true, nil
		}
	}
	return nil, false, nil
}

// startReservedWorker 获取账户启动锁与跨进程 runtime 租约后冷启动 Worker
// 成功且新启动时返回 pending 为 true 的 preparer（仍持有 account.startupMu），复用已就绪实例或失败时释放锁
func (manager *accountWorkerManager) startReservedWorker(
	ctx context.Context,
	accountID string,
) (*accountWorkerPreparer, error) {
	manager.mu.RLock()
	if manager.closed {
		manager.mu.RUnlock()
		return nil, fmt.Errorf("WAA worker manager 已关闭")
	}
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return nil, fmt.Errorf("账户不存在: %s", accountID)
	}
	account.startupMu.Lock()
	account.mu.Lock()
	manager.mu.RLock()
	active := !manager.closed && manager.accounts[accountID] == account
	manager.mu.RUnlock()
	if !active {
		account.mu.Unlock()
		account.startupMu.Unlock()
		return nil, fmt.Errorf("账户不存在: %s", accountID)
	}
	if accountWorkerCleanupPending(account) {
		account.mu.Unlock()
		account.startupMu.Unlock()
		return nil, fmt.Errorf("%w: %s", errAccountWorkerCleanupPending, accountID)
	}
	if account.worker != nil {
		phase := account.worker.State().Phase
		if phase == aistudio.WorkerReady || phase == aistudio.WorkerBusy {
			preparer := &accountWorkerPreparer{
				account: account, worker: account.worker, pageModel: account.worker.PageModel(),
			}
			account.mu.Unlock()
			account.startupMu.Unlock()
			return preparer, nil
		}
	}
	startedAt := time.Now()
	label := account.label
	options := account.config
	runtimeLease := account.runtimeLease
	ownsLease := false
	account.mu.Unlock()
	if runtimeLease == nil {
		var err error
		runtimeLease, err = aistudio.AcquireAccountRuntimeLease(account.id)
		if errors.Is(err, aistudio.ErrAccountLeased) {
			account.startupMu.Unlock()
			return nil, manager.markRuntimeBusy(account, err)
		}
		if err != nil {
			account.startupMu.Unlock()
			manager.requests.logStage(label, "ERROR", api.LogStage{Name: "WAA Worker 启动", State: "failed"}, "WAA Worker 启动失败", "duration", time.Since(startedAt), "error", err)
			return nil, &accountWorkerInitError{err: err}
		}
		ownsLease = true
		manager.clearRuntimeBusy(account)
	}
	temporary := ""
	if page, _ := ctx.Value(temporaryPageKey{}).(bool); page {
		temporary = accountID
	}
	err := manager.startup.acquire(ctx, temporary)
	if reservation, ok := ctx.Value(startupReservationKey{}).(*startupReservation); ok {
		reservation.release()
	}
	if err != nil {
		if ownsLease {
			_ = runtimeLease.Release()
		}
		account.startupMu.Unlock()
		return nil, err
	}
	reload, _ := ctx.Value(workerReloadKey{}).(bool)
	logStep := func(step int, message string, attrs ...any) {
		if reload {
			manager.requests.logStage(label, "INFO", api.LogStage{Name: "WAA Worker 启动"}, fmt.Sprintf("重新载入：%s", message), attrs...)
			return
		}
		manager.requests.logStage(label, "INFO", api.LogStage{Name: "WAA Worker 启动", Step: step, Steps: 7}, message, attrs...)
	}
	logStep(1, "初始化页面")
	initCtx, cancel := context.WithTimeout(ctx, manager.currentInitTimeout())
	options.StartupProgress = func(stage camoufoxnative.StartupStage) {
		logStep(workerStartupProgress(stage))
	}
	options.PageReady, _ = ctx.Value(workerPageReadyKey{}).(func())
	if manager.refresher != nil {
		options.RefreshCookies = func(refreshCtx context.Context) error {
			return manager.refresher.ensureBoundAccount(refreshCtx, account.id)
		}
	}
	if manager.pool != nil {
		_, authGen, _ := manager.pool.StorageStateSnapshot(account.id)
		options.CookiesChanged = func(encoded []byte) { manager.saveBrowserCookies(account.id, authGen, encoded) }
	}
	worker, initErr := newWAAWorker(initCtx, account.id, options)
	if initErr == nil {
		if initErr = manager.rememberPageHeaders(account.id, worker); initErr != nil {
			initErr = errors.Join(initErr, worker.Close())
		}
	}
	cancel()
	manager.startup.release()
	if initErr != nil {
		if ownsLease {
			_ = runtimeLease.Release()
		}
		account.startupMu.Unlock()
		if err := ctx.Err(); err != nil {
			manager.requests.logStage(label, "WARN", api.LogStage{Name: "WAA Worker 启动", State: "cancelled"}, "WAA Worker 启动已取消",
				"duration", time.Since(startedAt))
			return nil, err
		}
		if manager.refresher != nil && !reload && aistudio.DefinitiveAuthenticationFailure(initErr) {
			manager.requests.logStage(label, "INFO", api.LogStage{Name: "WAA Worker 启动"}, "登录态失效，账户认证续签", "error", initErr)
			return nil, &accountWorkerInitError{err: initErr, proxy: options.Proxy}
		}
		manager.requests.logStage(label, "ERROR", api.LogStage{Name: "WAA Worker 启动", State: "failed"}, "WAA Worker 启动失败",
			"duration", time.Since(startedAt), "error", initErr)
		return nil, &accountWorkerInitError{err: initErr, proxy: options.Proxy}
	}
	pageModel := worker.PageModel()
	return &accountWorkerPreparer{
		account: account, worker: worker, pageModel: pageModel, manager: manager,
		runtimeLease: runtimeLease, ownsLease: ownsLease, startedAt: startedAt, options: options, pending: true,
	}, nil
}

// activateAccountWorker 将 pending Worker 发布到热池并释放 account.startupMu
// replacing 为 true 或发布后超出常驻目标时，就绪日志记录触发原因与当前热池占用
func activateAccountWorker(preparer *accountWorkerPreparer, replacing bool) error {
	if !preparer.pending {
		return nil
	}
	preparer.account.mu.Lock()
	preparer.manager.mu.RLock()
	active := !preparer.manager.closed && preparer.manager.accounts[preparer.account.id] == preparer.account
	preparer.manager.mu.RUnlock()
	if !active {
		preparer.account.mu.Unlock()
		return errors.Join(fmt.Errorf("账户不存在: %s", preparer.account.id), discardAccountWorker(preparer))
	}
	oldWorker := preparer.account.worker
	if oldWorker != nil {
		preparer.account.worker = nil
		if closeErr := preparer.manager.closeUnlocked(preparer.account, oldWorker); closeErr != nil {
			preparer.account.worker = oldWorker
			label := preparer.account.label
			preparer.account.mu.Unlock()
			cleanupErr := discardAccountWorker(preparer)
			preparer.manager.requests.log(label, "ERROR", "WAA Worker 旧实例停止失败", "error", closeErr)
			return errors.Join(closeErr, cleanupErr)
		}
	}
	preparer.account.worker = preparer.worker
	preparer.account.workerHeadless = preparer.options.Headless
	preparer.account.workerSharedBrowser = preparer.options.SharedBrowser
	if preparer.ownsLease {
		preparer.account.runtimeLease = preparer.runtimeLease
	}
	if oldWorker != nil {
		preparer.account.generation.Add(1)
	}
	preparer.account.warm.Store(true)
	preparer.account.readyAt.Store(time.Now().UnixNano())
	mismatch := preparer.account.camoufoxModeMismatchLocked()
	label := preparer.account.label
	preparer.account.mu.Unlock()
	preparer.manager.notifyScheduling()
	var attrs []any
	warm := len(preparer.manager.WarmAccountIDs())
	if replacing || warm > preparer.manager.warmLimit() {
		trigger := "scale_up"
		if replacing {
			trigger = "replace"
		}
		attrs = append(attrs, "trigger", trigger, "workers", fmt.Sprintf("%d/%d", warm, preparer.manager.activeLimit()))
	}
	preparer.manager.requests.logStage(label, "INFO", api.LogStage{Name: "WAA Worker 启动", State: "completed"}, "WAA Worker 就绪",
		append(attrs, "page_model", preparer.pageModel, "pid", preparer.worker.State().PID, "duration", time.Since(preparer.startedAt))...)
	preparer.pending = false
	preparer.account.startupMu.Unlock()
	if mismatch {
		preparer.manager.scheduleMismatchedReset(preparer.account.id)
	}
	return nil
}

// discardAccountWorker 关闭未发布的 pending Worker、释放 account.startupMu 并记录启动取消日志
func discardAccountWorker(preparer *accountWorkerPreparer) error {
	if !preparer.pending {
		return nil
	}
	cleanupErr := closePendingWorker(preparer)
	preparer.account.mu.Lock()
	label := preparer.account.label
	preparer.account.mu.Unlock()
	preparer.manager.requests.logStage(label, "WARN", api.LogStage{Name: "WAA Worker 启动", State: "cancelled"}, "WAA Worker 启动已取消",
		"page_model", preparer.pageModel, "duration", time.Since(preparer.startedAt))
	return cleanupErr
}

// closePendingWorker 关闭尚未发布的 Worker 并释放其 runtime 租约与账户启动锁，关闭失败的 Worker 与租约留待清理
func closePendingWorker(preparer *accountWorkerPreparer) error {
	workerErr := preparer.worker.Close()
	var leaseErr error
	if workerErr == nil && preparer.ownsLease {
		leaseErr = preparer.runtimeLease.Release()
	}
	cleanupErr := errors.Join(workerErr, leaseErr)
	if cleanupErr != nil {
		preparer.account.mu.Lock()
		if workerErr != nil {
			preparer.account.cleanupWorker = preparer.worker
		}
		if preparer.ownsLease {
			preparer.account.cleanupLease = preparer.runtimeLease
		}
		preparer.account.mu.Unlock()
	}
	preparer.pending = false
	preparer.account.startupMu.Unlock()
	return cleanupErr
}

// closeUnlocked 在持有账户启动锁与状态锁时等 Cookie 写回账户后关闭 worker，期间释放状态锁，其他账户的调度与本账户的状态读取不等这次关闭
func (manager *accountWorkerManager) closeUnlocked(account *accountWorker, worker managedWorker) error {
	account.closing = worker
	account.mu.Unlock()
	if manager.pool != nil {
		manager.pool.WaitCookieSaves(account.id)
	}
	err := worker.Close()
	account.mu.Lock()
	account.closing = nil
	return err
}

// accountWorkerCleanupPending 判断账户是否仍有未释放的 Worker 或 runtime 租约；调用方必须持有 account.mu
func accountWorkerCleanupPending(account *accountWorker) bool {
	if account.cleanupWorker != nil || account.cleanupLease != nil || account.worker == nil && account.runtimeLease != nil {
		return true
	}
	return account.worker != nil && account.worker.State().Phase == aistudio.WorkerClosing
}

func workerStartupProgress(stage camoufoxnative.StartupStage) (int, string) {
	switch stage {
	case camoufoxnative.StartupPreparingBrowser:
		return 2, "准备浏览器配置"
	case camoufoxnative.StartupLaunchingBrowser:
		return 3, "启动 Camoufox"
	case camoufoxnative.StartupConnectingBiDi:
		return 4, "连接 WebDriver BiDi"
	case camoufoxnative.StartupLoadingAIStudio:
		return 5, "载入 AI Studio"
	case camoufoxnative.StartupLocatingWAA:
		return 6, "定位 WAA 服务"
	case camoufoxnative.StartupBootstrappingWAA:
		return 7, "执行 WAA Bootstrap"
	}
	panic(fmt.Sprintf("未知 WAA Worker 启动阶段: %s", stage))
}

func (manager *accountWorkerManager) idleWarmVictim(excludeID string) string {
	return manager.idleWarmVictimFor(excludeID, "", false)
}

// reserveVictim 标记已被某次替换选中的旧 Worker
func (manager *accountWorkerManager) reserveVictim(accountID string) {
	manager.victimMu.Lock()
	manager.victims[accountID] = struct{}{}
	manager.victimMu.Unlock()
}

// releaseVictim 解除旧 Worker 的替换标记
func (manager *accountWorkerManager) releaseVictim(accountID string) {
	manager.victimMu.Lock()
	delete(manager.victims, accountID)
	manager.victimMu.Unlock()
}

func (manager *accountWorkerManager) victimReserved(accountID string) bool {
	manager.victimMu.Lock()
	defer manager.victimMu.Unlock()
	_, reserved := manager.victims[accountID]
	return reserved
}

// idleWarmVictimFor 选择空闲热 Worker，优先冷却中的账户，其次最久未用；coolingOnly 时只返回冷却中的账户
func (manager *accountWorkerManager) idleWarmVictimFor(excludeID string, modelID string, coolingOnly bool) string {
	return manager.idleWarmVictimMinCooldown(excludeID, modelID, coolingOnly, 0)
}

// idleWarmVictimMinCooldown 选择空闲热 Worker；minCooling 大于 0 时仅将剩余冷却超过该时长的账户视为冷却
func (manager *accountWorkerManager) idleWarmVictimMinCooldown(
	excludeID string,
	modelID string,
	coolingOnly bool,
	minCooling time.Duration,
) string {
	warm := manager.WarmAccountIDs()
	var selected string
	var selectedUsed time.Time
	selectedCooling := false
	for _, accountID := range warm {
		if accountID == excludeID || manager.victimReserved(accountID) {
			continue
		}
		manager.mu.RLock()
		account := manager.accounts[accountID]
		manager.mu.RUnlock()
		if account == nil {
			continue
		}
		account.mu.Lock()
		cleanupPending := accountWorkerCleanupPending(account)
		account.mu.Unlock()
		if cleanupPending {
			continue
		}
		busy, lastUsed := manager.pool.Activity(accountID)
		if busy {
			continue
		}
		until := manager.pool.AccountCooldownUntil(accountID, modelID)
		cooling := !until.IsZero() && (minCooling <= 0 || time.Until(until) > minCooling)
		if coolingOnly && !cooling {
			continue
		}
		if selected == "" || cooling && !selectedCooling || cooling == selectedCooling && lastUsed.Before(selectedUsed) {
			selected = accountID
			selectedUsed = lastUsed
			selectedCooling = cooling
		}
	}
	return selected
}

// evictIdleWorker 取得账户租约后关闭账户的空闲 Worker，trigger 为停止日志记录的起因
func (manager *accountWorkerManager) evictIdleWorker(ctx context.Context, accountID string, trigger string) (bool, error) {
	evictionCtx, cancel := context.WithTimeout(ctx, workerEvictionTimeout)
	defer cancel()
	lease, err := manager.pool.AcquireAccount(evictionCtx, accountID)
	if err != nil {
		if ctx.Err() == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return false, nil
		}
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, errors.Join(err, lease.Release())
	}
	resetErr := manager.reset(accountID, trigger)
	releaseErr := lease.Release()
	return true, errors.Join(resetErr, releaseErr)
}

// ensureWorker 返回账户就绪的 Worker；无就绪实例时在峰值上限内启动，满额时替换空闲热 Worker
// - warmOnly 为 true 时仅在常驻名额未满时启动，不驱逐其他账户 Worker
// - waitForOpening 为 false 时遇同账户正在启动或满额直接返回哨兵错误，ctx 缺租约时自动获取
func (manager *accountWorkerManager) ensureWorker(
	ctx context.Context,
	accountID string,
	modelID string,
	waitForOpening bool,
	warmOnly bool,
) (aistudio.ProtectedPreparer, error) {
	workerCtx, cancel := context.WithCancel(ctx)
	stopLifecycle := context.AfterFunc(manager.lifecycle, cancel)
	defer func() {
		stopLifecycle()
		cancel()
	}()
	ctx = workerCtx
	if _, leased := aistudio.AccountLeaseFromContext(ctx); !leased {
		lease, err := manager.pool.AcquireFor(ctx, aistudio.AccountSelection{AccountID: accountID})
		if err != nil {
			return nil, err
		}
		defer lease.Release()
		ctx = aistudio.ContextWithAccountLease(ctx, lease)
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		manager.rebalanceMu.Lock()
		if opening := manager.openings[accountID]; opening != nil {
			manager.rebalanceMu.Unlock()
			if !waitForOpening {
				return nil, errAccountWorkerOpening
			}
			endWait := beginOpeningWait(ctx)
			select {
			case <-ctx.Done():
				endWait()
				return nil, ctx.Err()
			case <-opening:
				endWait()
				continue
			}
		}
		preparer, ready, err := manager.readyWorker(accountID)
		if err != nil {
			manager.rebalanceMu.Unlock()
			return nil, err
		}
		if ready {
			manager.rebalanceMu.Unlock()
			return preparer, nil
		}
		occupancy := manager.occupiedWorkers()
		occupied := make(map[string]struct{}, len(occupancy.accountIDs)+len(manager.openings))
		for _, occupiedAccountID := range occupancy.accountIDs {
			occupied[occupiedAccountID] = struct{}{}
		}
		for openingAccountID := range manager.openings {
			occupied[openingAccountID] = struct{}{}
			occupancy.slots++
		}
		_, replacing := occupied[accountID]
		if warmOnly && (len(manager.WarmAccountIDs())+len(manager.openings) >= manager.warmLimit() || !replacing && occupancy.slots >= manager.activeLimit()) {
			manager.rebalanceMu.Unlock()
			return nil, errAccountWorkerCapacity
		}
		victim := ""
		if !replacing && occupancy.slots >= manager.activeLimit() {
			victim = manager.idleWarmVictimFor(accountID, modelID, len(manager.openings) > 0)
			if victim == "" {
				manager.rebalanceMu.Unlock()
				if !waitForOpening {
					return nil, errAccountWorkerCapacity
				}
				if err := waitScheduling(ctx, nil, 100*time.Millisecond); err != nil {
					return nil, err
				}
				continue
			}
			manager.reserveVictim(victim)
		}
		opening := make(chan struct{})
		manager.openings[accountID] = opening
		reservation := manager.startup.reserve(accountID)
		manager.rebalanceMu.Unlock()
		return manager.detachStartup(context.WithValue(ctx, startupReservationKey{}, reservation), func(ctx context.Context) (*accountWorkerPreparer, error) {
			return manager.openWorker(ctx, accountID, modelID, opening, reservation, victim)
		})
	}
}

// openWorker 在已登记的 openings 占位上启动并发布 Worker，返回前总是清理占位并唤醒调度
// victim 非空表示峰值已满，须先回收该空闲 Worker（变忙时重选）再发布新 Worker
func (manager *accountWorkerManager) openWorker(
	ctx context.Context,
	accountID string,
	modelID string,
	opening chan struct{},
	reservation *startupReservation,
	victim string,
) (*accountWorkerPreparer, error) {
	defer reservation.release()
	replacing := victim != ""
	preparer, err := manager.startAuthenticatedWorker(ctx, accountID)
	if err == nil && replacing {
		victim, err = manager.evictForOpening(ctx, accountID, modelID, victim)
	}
	manager.releaseVictim(victim)
	if err == nil {
		err = ctx.Err()
		if err != nil {
			err = errors.Join(err, discardAccountWorker(preparer))
		} else {
			err = activateAccountWorker(preparer, replacing)
		}
	} else if preparer != nil {
		err = errors.Join(err, discardAccountWorker(preparer))
	}
	manager.rebalanceMu.Lock()
	manager.finishOpening(accountID, opening)
	manager.rebalanceMu.Unlock()
	if err != nil {
		return nil, err
	}
	return preparer, nil
}

// evictForOpening 回收一个空闲 Worker 为启动中的账户腾出名额，victim 为已预留的候选，回收前候选变忙时改选其他空闲 Worker，返回最后预留的候选
func (manager *accountWorkerManager) evictForOpening(ctx context.Context, accountID string, modelID string, victim string) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return victim, err
		}
		if victim == "" {
			manager.rebalanceMu.Lock()
			victim = manager.idleWarmVictimFor(accountID, modelID, false)
			if victim != "" {
				manager.reserveVictim(victim)
			}
			manager.rebalanceMu.Unlock()
		}
		if victim == "" {
			if err := waitScheduling(ctx, nil, 100*time.Millisecond); err != nil {
				return "", err
			}
			continue
		}
		evicted, err := manager.evictIdleWorker(ctx, victim, "replace")
		if err != nil || evicted {
			return victim, err
		}
		manager.releaseVictim(victim)
		victim = ""
	}
}

// detachStartup 运行已占用启动名额的 Worker 启动，调用方离开后启动继续完成并发布到热池，启动结束前保持 ctx 中的账户租约
// ResetAll、换用新的系统代理或关闭时取消，返回 errAccountWorkerReplaced
func (manager *accountWorkerManager) detachStartup(
	ctx context.Context,
	start func(context.Context) (*accountWorkerPreparer, error),
) (aistudio.ProtectedPreparer, error) {
	startupCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(manager.backgroundContext(), cancel)
	release := func() error { return nil }
	lease, leased := aistudio.AccountLeaseFromContext(ctx)
	if leased {
		release = lease.Retain()
	}
	type startResult struct {
		preparer *accountWorkerPreparer
		err      error
	}
	done := make(chan startResult, 1)
	go func() {
		defer func() {
			stop()
			cancel()
			if err := release(); err != nil {
				manager.requests.log(lease.Account().Config.Label, "WARN", "账户租约释放失败", "error", err)
			}
		}()
		preparer, err := start(startupCtx)
		if err != nil && startupCtx.Err() != nil {
			err = errAccountWorkerReplaced
		}
		done <- startResult{preparer: preparer, err: err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-done:
		return result.preparer, result.err
	}
}

// workerReloadKey 标记认证恢复后的重新载入，进度并入同一条启动日志
type workerReloadKey struct{}

// workerStartupRenewalKey 标记 Worker 启动中的认证续签，结果由启动日志报告
type workerStartupRenewalKey struct{}

// workerPageReadyKey 携带 Worker 启动的页面就绪回调，值为 func()，Worker 页面载入完成而 WAA 尚未就绪时调用，可重复调用
type workerPageReadyKey struct{}

// workerStartup 是一次 Worker 启动的结果：done 关闭后 err 为启动结果
type workerStartup struct {
	done chan struct{}
	err  error
}

func (startup *workerStartup) finished() bool {
	select {
	case <-startup.done:
		return true
	default:
		return false
	}
}

// startWorker 异步执行 Worker 启动 run 并返回结果句柄
// early 为 true 时在页面就绪回调触发后即返回（可提前上传附件），取 proof 前须再等 startup.done
func startWorker(ctx context.Context, early bool, run func(context.Context) error) *workerStartup {
	startup := &workerStartup{done: make(chan struct{})}
	ready := make(chan struct{})
	if early {
		var once sync.Once
		ctx = context.WithValue(ctx, workerPageReadyKey{}, func() { once.Do(func() { close(ready) }) })
	}
	go func() {
		startup.err = run(ctx)
		close(startup.done)
	}()
	select {
	case <-ready:
	case <-startup.done:
	}
	return startup
}

// holdStartup 记下提前交出的租约对应的 Worker 启动，awaitStartup 凭租约取用，租约归还后移除
func (manager *accountWorkerManager) holdStartup(lease *aistudio.AccountLease, startup *workerStartup) {
	manager.startups.Store(lease, startup)
	lease.AfterRelease(func() { manager.startups.Delete(lease) })
}

// awaitStartup 等 lease 对应的 Worker 启动结束并返回启动结果，lease 不是提前交出的租约时立即返回
func (manager *accountWorkerManager) awaitStartup(ctx context.Context, lease *aistudio.AccountLease) error {
	held, ok := manager.startups.Load(lease)
	if !ok {
		return nil
	}
	startup := held.(*workerStartup)
	select {
	case <-startup.done:
		return startup.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startAuthenticatedWorker 刷新即将到期的 DBSC 会话并冷启动 Worker
// 启动遇明确认证失败时在释放启动锁后执行一次认证恢复并重试启动，仍失败则标记 authHandled 避免上层重复续签
func (manager *accountWorkerManager) startAuthenticatedWorker(ctx context.Context, accountID string) (*accountWorkerPreparer, error) {
	lease, leased := aistudio.AccountLeaseFromContext(ctx)
	if !leased {
		var err error
		lease, err = manager.pool.AcquireFor(ctx, aistudio.AccountSelection{AccountID: accountID})
		if err != nil {
			return nil, err
		}
		defer lease.Release()
		ctx = aistudio.ContextWithAccountLease(ctx, lease)
	}
	if _, busyErr := manager.runtimeAvailable([]string{accountID}); busyErr != nil {
		return nil, busyErr
	}
	generation := lease.AuthGeneration()
	var worker *accountWorkerPreparer
	var err error
	if manager.refresher != nil {
		err = manager.refresher.ensureBound(ctx)
	}
	started := err == nil
	if started {
		worker, err = manager.startReservedWorker(ctx, accountID)
	}
	if denial := aistudio.RestrictionDenial(err); denial != nil {
		return nil, errors.Join(err, manager.pool.MarkRestricted(accountID, denial))
	}
	if !aistudio.DefinitiveAuthenticationFailure(err) {
		return worker, err
	}
	if manager.refresher != nil {
		recoverCtx := context.WithValue(ctx, workerStartupRenewalKey{}, true)
		if recoverErr := manager.refresher.Recover(recoverCtx, err, generation); recoverErr == nil {
			worker, err = manager.startReservedWorker(context.WithValue(ctx, workerReloadKey{}, started), accountID)
			if err == nil {
				return worker, nil
			}
			if denial := aistudio.RestrictionDenial(err); denial != nil {
				return nil, errors.Join(err, manager.pool.MarkRestricted(accountID, denial))
			}
			err = manager.refresher.markAuthenticationRequired(ctx, err)
		} else {
			err = recoverErr
			manager.requests.logStage(lease.Account().Config.Label, "ERROR", api.LogStage{Name: "WAA Worker 启动", State: "failed"}, "WAA Worker 启动失败", "error", err)
		}
	} else if ctx.Err() == nil {
		err = errors.Join(err, lease.ConfirmAuthenticationFailure(ctx, err))
	}
	return nil, &accountWorkerInitError{err: err, authHandled: true}
}

func (manager *accountWorkerManager) withoutOpening(accountIDs []string) ([]string, bool) {
	manager.rebalanceMu.Lock()
	defer manager.rebalanceMu.Unlock()
	result := make([]string, 0, len(accountIDs))
	pending := false
	for _, accountID := range accountIDs {
		if manager.openings[accountID] != nil {
			pending = true
			continue
		}
		result = append(result, accountID)
	}
	return result, pending
}

// StartPrewarm 启动异步有界预热并返回首个结果通道（已有预热进行中时直接返回）
// 通道在首个 Worker 就绪、预热完成或无可用账户失败时收到结果并关闭
func (manager *accountWorkerManager) StartPrewarm(ctx context.Context) <-chan error {
	first := make(chan error, 1)
	manager.mu.RLock()
	closed := manager.closed
	manager.mu.RUnlock()
	if closed {
		first <- fmt.Errorf("WAA worker manager 已关闭")
		close(first)
		return first
	}
	if !manager.fillMu.TryLock() {
		if len(manager.WarmAccountIDs()) > 0 {
			first <- nil
		} else {
			first <- errPrewarmRunning
		}
		close(first)
		return first
	}
	manager.warming.Store(true)
	fillContext, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(manager.lifecycle, cancel)
	go manager.fillWarm(fillContext, first, func() {
		stop()
		cancel()
	})
	return first
}

// FirstWarmPending 返回是否有一轮预热已开始而还没有给出第一个结果
func (manager *accountWorkerManager) FirstWarmPending() bool {
	return manager.warming.Load()
}

// temporaryPageKey 是 context 中标记临时页面载入的键，临时页面载入只在除同账户预约外没有启动等待名额时取得名额
type temporaryPageKey struct{}

// startupReservationKey 是 context 中常驻或按需启动的启动名额预约的键，启动取得名额后结束预约
type startupReservationKey struct{}

var lookupEgress = egress.Lookup

const (
	egressNavIPTTL         = 5 * time.Minute
	egressNavLookupTimeout = 3 * time.Second
)

var egressNavIPFailTTL = 30 * time.Second

type egressNavIPCache struct {
	ip      string
	expires time.Time
}

// egressNavGate 串行化预热阶段同一出口公网 IP 的 AI Studio 页面导航，不同出口 IP 互不阻塞
// mu 保护 slots、ips（成功按 egressNavIPTTL、失败按 egressNavIPFailTTL 缓存）与 inflight（合并同代理并发出口 IP 查询）
type egressNavGate struct {
	mu       sync.Mutex
	slots    map[string]chan struct{}
	ips      map[string]egressNavIPCache
	inflight map[string]chan struct{}
}

func (g *egressNavGate) resolveIP(ctx context.Context, proxy string) string {
	key := strings.TrimSpace(proxy)
	for {
		now := time.Now()
		g.mu.Lock()
		if cached, ok := g.ips[key]; ok && now.Before(cached.expires) {
			g.mu.Unlock()
			return cached.ip
		}
		if wait, ok := g.inflight[key]; ok {
			g.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return ""
			}
		}
		if g.inflight == nil {
			g.inflight = make(map[string]chan struct{})
		}
		wait := make(chan struct{})
		g.inflight[key] = wait
		g.mu.Unlock()

		lookupCtx, cancel := context.WithTimeout(ctx, egressNavLookupTimeout)
		exit, err := lookupEgress(lookupCtx, key)
		cancel()
		ip := ""
		if err == nil {
			ip = strings.TrimSpace(exit.IP)
		}
		g.mu.Lock()
		if g.ips == nil {
			g.ips = make(map[string]egressNavIPCache)
		}
		if ip != "" {
			g.ips[key] = egressNavIPCache{ip: ip, expires: time.Now().Add(egressNavIPTTL)}
		} else if ctx.Err() == nil {
			g.ips[key] = egressNavIPCache{ip: "", expires: time.Now().Add(egressNavIPFailTTL)}
		}
		delete(g.inflight, key)
		close(wait)
		g.mu.Unlock()
		return ip
	}
}

func (g *egressNavGate) acquire(ctx context.Context, proxy string, resolveIP bool) (func(), error) {
	key := "proxy:" + strings.TrimSpace(proxy)
	if resolveIP {
		if ip := g.resolveIP(ctx, proxy); ip != "" {
			key = "ip:" + ip
		}
	}
	g.mu.Lock()
	if g.slots == nil {
		g.slots = make(map[string]chan struct{})
	}
	slot := g.slots[key]
	if slot == nil {
		slot = make(chan struct{}, 1)
		g.slots[key] = slot
	}
	g.mu.Unlock()
	select {
	case slot <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-slot }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (manager *accountWorkerManager) accountProxy(accountID string) string {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return ""
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	return strings.TrimSpace(account.config.Proxy)
}

func (manager *accountWorkerManager) hasMultipleAccountProxies() bool {
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	first := ""
	hasFirst := false
	for _, account := range accounts {
		account.mu.Lock()
		proxy := strings.TrimSpace(account.config.Proxy)
		account.mu.Unlock()
		if !hasFirst {
			first = proxy
			hasFirst = true
		} else if proxy != first {
			return true
		}
	}
	return false
}

// fillWarm 按启动并发上限并行补足常驻 Worker，首个就绪后立即通知 first；调用方须先持有 fillMu，结束时释放
func (manager *accountWorkerManager) fillWarm(ctx context.Context, first chan<- error, cleanup func()) {
	startedAt := time.Now()
	defer cleanup()
	defer manager.fillMu.Unlock()
	defer close(first)
	notified := false
	notify := func(err error) {
		if notified {
			return
		}
		notified = true
		manager.warming.Store(false)
		manager.dispatch.wakeHeads()
		first <- err
	}
	var failures aistudio.GroupedErrors
	failedAccounts := make(map[string]struct{})
	starting := make(map[string]struct{})
	launched := 0
	results := make(chan warmResult)
	collect := func(result warmResult) {
		delete(starting, result.accountID)
		if result.err == nil {
			notify(nil)
			return
		}
		if ctx.Err() != nil {
			return
		}
		failures.Add(result.accountID, result.err)
		failedAccounts[result.accountID] = struct{}{}
	}
	waitResult := func() {
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
		case result := <-results:
			collect(result)
		case <-timer.C:
		}
		timer.Stop()
	}
	defer func() {
		for len(starting) > 0 {
			collect(<-results)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			notify(errors.Join(failures.Join(warmAccountError), err))
			return
		}
		warm := manager.WarmAccountIDs()
		limit := manager.warmLimit()
		if len(warm) >= limit {
			if launched > 0 {
				manager.requests.log("service", "INFO", "WAA Worker 预热完成",
					"workers", fmt.Sprintf("%d/%d", len(warm), manager.PrewarmTarget()), "duration", time.Since(startedAt))
			}
			notify(nil)
			return
		}
		opening := manager.openingCount()
		inFlight := max(opening, len(starting))
		concurrency := max(1, manager.startup.currentLimit())
		launch := min(limit-len(warm)-inFlight, concurrency-inFlight)
		if launch <= 0 {
			if len(starting) > 0 {
				waitResult()
				continue
			}
			if opening > 0 {
				if len(warm) > 0 {
					notify(nil)
				}
				if err := waitScheduling(ctx, nil, 100*time.Millisecond); err != nil {
					notify(errors.Join(failures.Join(warmAccountError), err))
				}
				continue
			}
		}
		groups, err := manager.classifyBootstrapCandidates(ctx, warm)
		var runtimeBusyErr error
		if err != nil {
			failures.Add("", err)
		} else {
			groups.StandbyReady = excludeAccountIDs(excludeAccountIDs(groups.StandbyReady, failedAccounts), starting)
			groups.StandbyBusy = excludeAccountIDs(excludeAccountIDs(groups.StandbyBusy, failedAccounts), starting)
			var readyBusyErr, standbyBusyErr error
			groups.StandbyReady, readyBusyErr = manager.runtimeAvailable(groups.StandbyReady)
			groups.StandbyBusy, standbyBusyErr = manager.runtimeAvailable(groups.StandbyBusy)
			runtimeBusyErr = errors.Join(readyBusyErr, standbyBusyErr)
		}
		pendingBusy := err == nil && len(groups.StandbyBusy) > 0
		if err == nil {
			ready := groups.StandbyReady[:max(0, min(launch, len(groups.StandbyReady)))]
			resolveIP := len(ready) > 0 && manager.hasMultipleAccountProxies()
			for _, accountID := range ready {
				starting[accountID] = struct{}{}
				launched++
				proxy := manager.accountProxy(accountID)
				if resolveIP {
					go manager.egressNav.resolveIP(ctx, proxy)
				}
				warmCtx := camoufoxnative.WithPrewarmNavigateGate(ctx, func(navCtx context.Context) (func(), error) {
					return manager.egressNav.acquire(navCtx, proxy, resolveIP)
				})
				go func() {
					_, err := manager.Worker(warmCtx, accountID, "")
					results <- warmResult{accountID: accountID, err: err}
				}()
			}
			if len(ready) > 0 {
				continue
			}
		}
		if len(starting) > 0 {
			waitResult()
			continue
		}
		if pendingBusy {
			if err := waitScheduling(ctx, nil, 100*time.Millisecond); err != nil {
				notify(errors.Join(failures.Join(warmAccountError), err))
			}
			continue
		}
		if opening > 0 {
			if len(warm) > 0 {
				notify(nil)
			}
			if err := waitScheduling(ctx, nil, 100*time.Millisecond); err != nil {
				notify(errors.Join(failures.Join(warmAccountError), err))
			}
			continue
		}
		warm = manager.WarmAccountIDs()
		if len(warm) > 0 {
			if launched > 0 {
				manager.requests.log("service", "INFO", "WAA Worker 预热完成",
					"workers", fmt.Sprintf("%d/%d", len(warm), manager.PrewarmTarget()), "failed", len(failedAccounts), "duration", time.Since(startedAt))
			}
			notify(nil)
			return
		}
		if err == nil && runtimeBusyErr == nil && !groups.EarliestCooldown.Until.IsZero() {
			if !notified {
				manager.requests.log("service", "INFO", "WAA Worker 预热等待账户冷却", "until", groups.EarliestCooldown.Until.Local().Format(time.RFC3339))
			}
			notify(nil)
			if err := waitScheduling(ctx, nil, min(time.Until(groups.EarliestCooldown.Until), schedulingRecheck)); err != nil {
				return
			}
			continue
		}
		if runtimeBusyErr != nil {
			failures.Add("", runtimeBusyErr)
		}
		if len(failures) == 0 {
			failures.Add("", aistudio.ErrNoEligibleAccount)
		}
		notify(fmt.Errorf("没有可预热的账户: %w", failures.Join(warmAccountError)))
		return
	}
}

func (manager *accountWorkerManager) openingCount() int {
	manager.rebalanceMu.Lock()
	defer manager.rebalanceMu.Unlock()
	return len(manager.openings)
}

type warmResult struct {
	accountID string
	err       error
}

// warmAccountError 以“预热账户 <ID>: <原因>”写明预热失败的账户，供 GroupedErrors.Join 使用
func warmAccountError(accountIDs string, err error) error {
	return fmt.Errorf("预热账户 %s: %w", accountIDs, err)
}

func excludeAccountIDs(accountIDs []string, excluded map[string]struct{}) []string {
	result := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		if _, exists := excluded[accountID]; !exists {
			result = append(result, accountID)
		}
	}
	return result
}

func (manager *accountWorkerManager) waitPrewarm() {
	manager.fillMu.Lock()
	manager.fillMu.Unlock()
}

// Close 取消生命周期并关闭全部账户 Worker；须先释放 manager.mu 再等待续签、预热与各账户停机
func (manager *accountWorkerManager) Close() error {
	manager.mu.Lock()
	if manager.closed {
		manager.mu.Unlock()
		return nil
	}
	manager.closed = true
	manager.cancel()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.Unlock()
	manager.renewals.Wait()
	manager.waitPrewarm()
	closeResults := make(chan error, len(accounts))
	var closes sync.WaitGroup
	for _, account := range accounts {
		closes.Add(1)
		go func(account *accountWorker) {
			defer closes.Done()
			account.startupMu.Lock()
			defer account.startupMu.Unlock()
			account.mu.Lock()
			defer account.mu.Unlock()
			if account.worker != nil || account.cleanupWorker != nil || account.runtimeLease != nil || account.cleanupLease != nil {
				closeResults <- manager.closeAccountWorker(account)
			}
		}(account)
	}
	closes.Wait()
	close(closeResults)
	var closeErrors []error
	for closeErr := range closeResults {
		closeErrors = append(closeErrors, closeErr)
	}
	return errors.Join(closeErrors...)
}

// closeAccountWorker 在持有账户启动锁与状态锁时关闭账户的 Worker 并释放 runtime 租约，关闭期间释放状态锁
func (manager *accountWorkerManager) closeAccountWorker(account *accountWorker) error {
	var closeErrors []error
	if worker := account.worker; worker != nil {
		account.worker = nil
		if closeErr := manager.closeUnlocked(account, worker); closeErr != nil {
			account.worker = worker
			closeErrors = append(closeErrors, closeErr)
		} else {
			account.generation.Add(1)
		}
	}
	if worker := account.cleanupWorker; worker != nil {
		if closeErr := manager.closeUnlocked(account, worker); closeErr != nil {
			closeErrors = append(closeErrors, closeErr)
		} else {
			account.cleanupWorker = nil
		}
	}
	if account.cleanupWorker == nil && account.cleanupLease != nil {
		if releaseErr := account.cleanupLease.Release(); releaseErr != nil {
			closeErrors = append(closeErrors, releaseErr)
		} else {
			account.cleanupLease = nil
		}
	}
	if account.worker == nil && account.cleanupWorker == nil && account.cleanupLease == nil && account.runtimeLease != nil {
		if releaseErr := account.runtimeLease.Release(); releaseErr != nil {
			closeErrors = append(closeErrors, releaseErr)
		} else {
			account.runtimeLease = nil
		}
	}
	if account.worker == nil && account.cleanupWorker == nil && account.runtimeLease == nil && account.cleanupLease == nil {
		account.warm.Store(false)
		manager.notifyScheduling()
	}
	return errors.Join(closeErrors...)
}
