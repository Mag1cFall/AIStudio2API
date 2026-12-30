package app

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/chromeauth"
)

type chromeCookieRefreshFunc func(context.Context, aistudio.AuthSource, aistudio.ChromeOAuthMaterial, string) ([]aistudio.StateCookie, *aistudio.BoundSession, error)

// boundRefreshThreshold 是主动刷新 DBSC 绑定会话的剩余有效期阈值，见 docs/protocol.md「Windows Chrome DBSC 导入」
const boundRefreshThreshold = 2 * time.Minute

// unboundDefaultRotateInterval 是 SpiderMonkey 页面载入后首次 RotateCookies 的默认间隔，与上游 identity.hfcr 一致
var unboundDefaultRotateInterval = 10 * time.Minute

// unboundMinRotateInterval 是非绑定会话两次 RotateCookies 之间的最短间隔
var unboundMinRotateInterval = 10 * time.Minute

// unboundCaptchaBackoff 是非绑定会话触发人机验证后的退避时长
var unboundCaptchaBackoff = time.Hour

// unboundRotationState 记录单个运行中 SpiderMonkey 非绑定 Worker 的定时 RotateCookies 调度状态
// 失败按 5m 指数退避至 30m（带 20% 抖动），触发人机验证退避 unboundCaptchaBackoff，已登出则置 stopped 停止轮换直至代际变化
type unboundRotationState struct {
	nextAt    time.Time
	authGen   uint64
	workerGen uint64
	stopped   bool
	captcha   bool
	backoff   time.Duration
}

// authRuntimeRefresher 负责 Chrome OAuth 续签、DBSC 绑定刷新，以及非绑定会话的 RotateCookies 与 LSID 恢复
// 认证恢复约定见 docs/protocol.md「Windows Chrome DBSC 导入」
// 并发与锁序（严格满足 boundLocks -> unboundMu）：
//   - boundLocks：按 accountID 存放 *sync.Mutex，串行化单账户 DBSC 刷新与非绑定 RotateCookies
//   - unboundMu：保护 unboundSchedules，持锁期间不获取 boundLocks
//   - hotGlobalProxy：原子指针，支持运行期热替换默认出口代理
type authRuntimeRefresher struct {
	pool          *aistudio.AccountPool
	store         *aistudio.AccountStore
	refresh       chromeCookieRefreshFunc
	importCurrent func(context.Context, aistudio.AuthSource, aistudio.ChromeOAuthMaterial, string) (aistudio.StorageState, error)
	reset         func(string) error
	prepareWorker func(*aistudio.Account, aistudio.AccountConfig) (*accountWorkerUpdate, error)
	// rotate 刷新账户的 DBSC 会话并返回响应 Cookie
	rotate func(context.Context, aistudio.StorageState, aistudio.AuthExtension, string) ([]string, error)
	// bootstrapLSID 以账户自身 Firefox 159 身份与代理，仅凭 accounts.google.com 的 LSID
	// 经 ServiceLogin -> BootstrapSession 重签核心会话 Cookie
	bootstrapLSID func(context.Context, aistudio.StorageState, camoufoxnative.Options) (aistudio.BootstrapResult, error)
	// mergeWorker 把响应 Cookie 写入账户当前 Worker 的页面
	mergeWorker func(context.Context, string, []string, string) error
	// workerGeneration 返回账户当前运行中 Worker 的版本号
	workerGeneration func(string) (uint64, bool)
	// workerStorageState 读取账户当前运行中 Worker 的浏览器 Cookie 状态与版本号
	workerStorageState func(context.Context, string) (aistudio.StorageState, uint64, bool, error)
	// resetWorkerGeneration 仅关闭版本号未变的运行中 Worker，以便按磁盘认证重建
	resetWorkerGeneration func(string, uint64) error
	// boundLocks 是各账户会话刷新的互斥锁
	boundLocks sync.Map
	// boundRefreshGens 记录各账户成功写回新 DBSC Cookie 的递增序号，供后台退避状态感知请求路径的刷新
	boundRefreshGens sync.Map
	// unboundMu 保护 unboundSchedules
	unboundMu        sync.Mutex
	unboundSchedules map[string]*unboundRotationState
	hotGlobalProxy   atomic.Pointer[string]
	camoufoxHeaded   atomic.Bool
	requests         *requestRegistry
}

// SetCamoufoxHeaded 替换认证续签经浏览器恢复时使用的有头模式设置
func (refresher *authRuntimeRefresher) SetCamoufoxHeaded(headed bool) {
	if refresher == nil {
		return
	}
	refresher.camoufoxHeaded.Store(headed)
}

// SetGlobalProxy 替换认证续签使用的默认出口代理
func (refresher *authRuntimeRefresher) SetGlobalProxy(proxy string) {
	if refresher == nil {
		return
	}
	trimmed := strings.TrimSpace(proxy)
	refresher.hotGlobalProxy.Store(&trimmed)
}

func (refresher *authRuntimeRefresher) currentGlobalProxy() string {
	if refresher == nil {
		return ""
	}
	if proxy := refresher.hotGlobalProxy.Load(); proxy != nil {
		return *proxy
	}
	return ""
}

// authRetryTransport 为普通 RPC 执行一次认证续签重试
type authRetryTransport struct {
	transport aistudio.RPCTransport
	refresher *authRuntimeRefresher
}

// authRetryProtectedTransport 为受保护 RPC 执行一次认证续签重试
type authRetryProtectedTransport struct {
	transport aistudio.ProtectedTransport
	refresher *authRuntimeRefresher
}

// bidiReleaseGate 协调 OpenBidiProtected 认证重试期间的底层租约释放时机
// mu 保护 requested、committed、abandoned 状态；once 保证底层 release 至多执行一次
// 状态机：Commit 前收到 Release 仅记 requested；可重试认证失败时调用 Abandon 保留租约供下次重连
// 成功或终态失败时调用 Commit，若此前已有 Release 请求则立即执行释放
type bidiReleaseGate struct {
	mu        sync.Mutex
	once      sync.Once
	release   func() error
	requested bool
	committed bool
	abandoned bool
	err       error
}

func newBidiReleaseGate(release func() error) *bidiReleaseGate {
	return &bidiReleaseGate{release: release}
}

func (gate *bidiReleaseGate) Release() error {
	gate.mu.Lock()
	if gate.abandoned {
		gate.mu.Unlock()
		return nil
	}
	if !gate.committed {
		gate.requested = true
		gate.mu.Unlock()
		return nil
	}
	gate.mu.Unlock()
	return gate.releaseNow()
}

func (gate *bidiReleaseGate) Commit() error {
	gate.mu.Lock()
	gate.committed = true
	requested := gate.requested
	gate.mu.Unlock()
	if !requested {
		return nil
	}
	return gate.releaseNow()
}

func (gate *bidiReleaseGate) Abandon() {
	gate.mu.Lock()
	gate.abandoned = true
	gate.mu.Unlock()
}

func (gate *bidiReleaseGate) releaseNow() error {
	gate.once.Do(func() {
		if gate.release != nil {
			gate.err = gate.release()
		}
	})
	return gate.err
}

func (transport *authRetryTransport) UploadDrive(
	ctx context.Context,
	accountID string,
	token string,
	request aistudio.UploadRequest,
) (aistudio.FileRef, error) {
	return transport.transport.(aistudio.DriveTransport).UploadDrive(ctx, accountID, token, request)
}

func (transport *authRetryTransport) DownloadDrive(
	ctx context.Context,
	accountID string,
	token string,
	fileID string,
) (aistudio.MediaStream, error) {
	return transport.transport.(aistudio.DriveTransport).DownloadDrive(ctx, accountID, token, fileID)
}

func (transport *authRetryTransport) DeleteDrive(
	ctx context.Context,
	accountID string,
	token string,
	fileID string,
) error {
	return transport.transport.(aistudio.DriveTransport).DeleteDrive(ctx, accountID, token, fileID)
}

func (transport *authRetryTransport) ShareDrive(ctx context.Context, accountID string, token string, fileID string) error {
	return transport.transport.(aistudio.DriveSharer).ShareDrive(ctx, accountID, token, fileID)
}

func (transport *authRetryTransport) DriveFileExists(ctx context.Context, accountID string, token string, fileID string) (bool, error) {
	return transport.transport.(aistudio.DriveFileChecker).DriveFileExists(ctx, accountID, token, fileID)
}

func (transport *authRetryTransport) ReadDriveFile(ctx context.Context, accountID string, token string, fileID string) {
	transport.transport.(aistudio.DriveFileReader).ReadDriveFile(ctx, accountID, token, fileID)
}

// UploadAssistantFile 将写代码助手附件上传委托给同一认证传输，上传前刷新即将到期的 DBSC 会话，401 后续签同一账户并重放一次
func (transport *authRetryTransport) UploadAssistantFile(ctx context.Context, accountID string, blob aistudio.Blob) (string, error) {
	var path string
	_, err := transport.refresher.do(ctx, "Upload", func() (*aistudio.RPCResponse, error) {
		var err error
		path, err = transport.transport.(aistudio.AssistantUploader).UploadAssistantFile(ctx, accountID, blob)
		return &aistudio.RPCResponse{StatusCode: http.StatusOK}, err
	})
	return path, err
}

func newAuthRuntimeRefresher(
	workers *accountWorkerManager,
	requests *requestRegistry,
	globalProxy string,
) *authRuntimeRefresher {
	refresher := &authRuntimeRefresher{
		pool:    workers.pool,
		refresh: chromeauth.Refresh, importCurrent: importCurrentChromeState,
		reset: workers.Reset, prepareWorker: workers.prepareUpdate,
		rotate:                chromeauth.RotateBoundCookies,
		bootstrapLSID:         aistudio.BootstrapSessionFromLSID,
		mergeWorker:           workers.MergeCookies,
		workerGeneration:      workers.currentWorkerGeneration,
		workerStorageState:    workers.WorkerBrowserStorageState,
		resetWorkerGeneration: workers.ResetForGeneration,
		unboundSchedules:      make(map[string]*unboundRotationState),
		requests:              requests,
	}
	refresher.SetGlobalProxy(globalProxy)
	return refresher
}

// importCurrentChromeState 从原 Chrome User Data 按邮箱与 GaiaID 匹配原账户（优先原 Profile）并重新导入
func importCurrentChromeState(ctx context.Context, source aistudio.AuthSource, material aistudio.ChromeOAuthMaterial, proxy string) (aistudio.StorageState, error) {
	root, err := chromeauth.ChromeRoot(source.Root)
	if err != nil {
		return aistudio.StorageState{}, err
	}
	session, err := chromeauth.OpenSession(root)
	if err != nil {
		return aistudio.StorageState{}, err
	}
	var selected chromeauth.Account
	for _, account := range session.Accounts() {
		if !account.Importable || !strings.EqualFold(account.Email, source.Email) || account.GaiaID != material.GaiaID {
			continue
		}
		selected = account
		if account.Profile == source.Profile {
			break
		}
	}
	if selected.ID == "" {
		return aistudio.StorageState{}, fmt.Errorf("Chrome 中没有可更新的原账户 %s", source.Email)
	}
	result, err := session.ImportAccount(ctx, proxy, selected)
	if err != nil {
		return aistudio.StorageState{}, err
	}
	if !strings.EqualFold(result.Email, source.Email) {
		return aistudio.StorageState{}, fmt.Errorf("Chrome 更新账户与原账户不匹配")
	}
	return result.State, nil
}

// markAuthenticationRequired 在 cause 为明确认证失败且 ctx 未取消时确认账户需重新登录并推送账户状态
func (refresher *authRuntimeRefresher) markAuthenticationRequired(ctx context.Context, cause error) error {
	lease, ok := aistudio.AccountLeaseFromContext(ctx)
	if !ok || ctx.Err() != nil || !aistudio.DefinitiveAuthenticationFailure(cause) {
		return cause
	}
	err := lease.ConfirmAuthenticationFailure(ctx, cause)
	if refresher.requests != nil {
		refresher.requests.publishAccounts(refresher.pool, refresher.store)
	}
	return errors.Join(cause, err)
}

// authGeneration 返回 ctx 中账户租约的当前认证版本号，没有租约时为 0
func authGeneration(ctx context.Context) uint64 {
	lease, ok := aistudio.AccountLeaseFromContext(ctx)
	if !ok {
		return 0
	}
	return lease.AuthGeneration()
}

// unfinishedRenewalError 保持底层真实错误文本与最内层原因不变，同时标记本次会话刷新/恢复未完成以触发换号或退避重试
type unfinishedRenewalError struct{ err error }

func (e unfinishedRenewalError) Error() string { return e.err.Error() }

func (e unfinishedRenewalError) Unwrap() []error {
	return []error{e.err, aistudio.ErrRenewalUnfinished}
}

// boundRefreshGen 返回账户最近一次成功写回 DBSC Cookie 的序号
func (refresher *authRuntimeRefresher) boundRefreshGen(accountID string) uint64 {
	if value, ok := refresher.boundRefreshGens.Load(accountID); ok {
		return value.(*atomic.Uint64).Load()
	}
	return 0
}

// noteBoundRefreshed 递增账户成功写回 DBSC Cookie 的序号
func (refresher *authRuntimeRefresher) noteBoundRefreshed(accountID string) {
	value, _ := refresher.boundRefreshGens.LoadOrStore(accountID, &atomic.Uint64{})
	value.(*atomic.Uint64).Add(1)
}

// renewalInterrupted 判断续签失败是否只因网络、代理、Google 登录服务或账户正忙，再试可能成功；Google 拒绝登录材料与本机不能续签时返回 false
func renewalInterrupted(err error) bool {
	if errors.Is(err, chromeauth.ErrCredentialsRejected) {
		return false
	}
	var request *url.Error
	return errors.As(err, &request) || slices.ContainsFunc([]error{
		camoufoxnative.ErrProxyUnreachable, aistudio.ErrSignInUnavailable, aistudio.ErrSessionCaptcha, chromeauth.ErrBoundCaptcha, aistudio.ErrAccountLeased, context.Canceled, context.DeadlineExceeded,
	}, func(cause error) bool { return errors.Is(err, cause) })
}

// Recover 为 generation 下失效的认证恢复一次登录，因 renewalInterrupted 所列原因没有完成时返回 ErrRenewalUnfinished，其余失败确认账户需要重新登录
func (refresher *authRuntimeRefresher) Recover(ctx context.Context, cause error, generation uint64) error {
	var startup *accountWorkerInitError
	if errors.As(cause, &startup) && startup.authHandled {
		return cause
	}
	if refresher.Available(ctx) {
		err := refresher.Refresh(ctx, generation)
		if err == nil {
			return nil
		}
		if renewalInterrupted(err) {
			return fmt.Errorf("%w: %w", aistudio.ErrRenewalUnfinished, err)
		}
		cause = errors.Join(cause, err)
	}
	return refresher.markAuthenticationRequired(ctx, cause)
}

// currentWorkerGeneration 返回 ctx 中租约账户当前运行中 Worker 的版本号
func (refresher *authRuntimeRefresher) currentWorkerGeneration(ctx context.Context) (uint64, bool) {
	if refresher == nil || refresher.workerGeneration == nil {
		return 0, false
	}
	lease, ok := aistudio.AccountLeaseFromContext(ctx)
	if !ok {
		return 0, false
	}
	return refresher.workerGeneration(lease.Account().ID)
}

// recoverWorkerFromDisk 在运行中 Worker 的浏览器丢失签名 Cookie 而磁盘认证仍有效时，按版本号关闭该 Worker 以便从磁盘重建
func (refresher *authRuntimeRefresher) recoverWorkerFromDisk(ctx context.Context, generation uint64, workerGen uint64, hadWorker bool) (bool, error) {
	if startup, _ := ctx.Value(workerStartupRenewalKey{}).(bool); startup {
		return false, nil
	}
	if refresher.workerStorageState == nil || refresher.resetWorkerGeneration == nil {
		return false, nil
	}
	lease, ok := aistudio.AccountLeaseFromContext(ctx)
	if !ok {
		return false, nil
	}
	account := lease.Account()
	diskState, err := lease.ReloadStorageState()
	if err != nil {
		return false, nil
	}
	if _, err := aistudio.NewSigner().Authorization(diskState); err != nil {
		return false, nil
	}
	browserState, currentGen, running, err := refresher.workerStorageState(ctx, account.ID)
	if hadWorker && currentGen != workerGen {
		return true, nil
	}
	if !running || err != nil {
		return false, nil
	}
	if _, err := aistudio.NewSigner().Authorization(browserState); err == nil {
		return false, nil
	}
	endRefresh, ok := lease.BeginAuthRefresh()
	if !ok {
		return false, fmt.Errorf("%w: 账户存在活动生成", aistudio.ErrAccountLeased)
	}
	defer endRefresh()
	if err := lease.WaitForAuthRefresh(ctx, generation); err != nil {
		return false, err
	}
	if err := lease.RecoverRuntime(generation, func() error {
		if refresher.workerGeneration != nil {
			latestGen, stillRunning := refresher.workerGeneration(account.ID)
			if !stillRunning || latestGen != currentGen {
				return nil
			}
		}
		if err := refresher.resetWorkerGeneration(account.ID, currentGen); err != nil {
			return fmt.Errorf("重置 Cookie 失效的账户 %s runtime: %w", account.ID, err)
		}
		return nil
	}); err != nil {
		return false, err
	}
	return true, nil
}

// do 执行一次尚未产生语义输出的普通或受保护 RPC，按以下状态机处理认证恢复
// - 发送前先刷新即将到期的 DBSC 会话；遇明确认证失败且未标 authHandled 时进入恢复，ctx 由 aistudio.ContextWithoutAuthRenewal 标记时直接返回认证失败原因
// - 至多执行一次磁盘恢复（workerRecovered）与一次认证续签（authRefreshed），仍失败则确认需重新登录
func (refresher *authRuntimeRefresher) do(ctx context.Context, method string, send func() (*aistudio.RPCResponse, error)) (*aistudio.RPCResponse, error) {
	workerRecovered := false
	authRefreshed := false
	for {
		generation := authGeneration(ctx)
		workerGen, hadWorker := refresher.currentWorkerGeneration(ctx)
		var response *aistudio.RPCResponse
		err := refresher.ensureBound(ctx)
		if err == nil {
			response, err = send()
		}
		if err == nil && authenticationFailed(response) {
			original, readErr := readAuthenticationFailure(method, response)
			if readErr != nil {
				return nil, readErr
			}
			err = original
			response = nil
		}
		if !aistudio.DefinitiveAuthenticationFailure(err) {
			return response, err
		}
		if aistudio.AuthRenewalSkipped(ctx) {
			return nil, err
		}
		var startup *accountWorkerInitError
		if errors.As(err, &startup) && startup.authHandled {
			return nil, err
		}
		if !workerRecovered {
			recovered, recoverErr := refresher.recoverWorkerFromDisk(ctx, generation, workerGen, hadWorker)
			if recoverErr != nil {
				return nil, fmt.Errorf("%w: %w", aistudio.ErrRenewalUnfinished, recoverErr)
			}
			if recovered {
				workerRecovered = true
				continue
			}
		}
		if authRefreshed {
			return nil, refresher.markAuthenticationRequired(ctx, err)
		}
		if err := refresher.Recover(ctx, err, generation); err != nil {
			return nil, err
		}
		authRefreshed = true
	}
}

// Do 在 401 后续签同一账户并重放一次请求
func (transport *authRetryTransport) Do(ctx context.Context, request aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
	return transport.refresher.do(ctx, request.Method, func() (*aistudio.RPCResponse, error) {
		return transport.transport.Do(ctx, request)
	})
}

// DoProtected 在 401 后续签同一账户并重放一次受保护请求
func (transport *authRetryProtectedTransport) DoProtected(
	ctx context.Context,
	request aistudio.GenerateRequest,
	rpc aistudio.RPCRequest,
) (*aistudio.RPCResponse, error) {
	return transport.refresher.do(ctx, rpc.Method, func() (*aistudio.RPCResponse, error) {
		return transport.transport.DoProtected(ctx, request, rpc)
	})
}

// OpenBidiProtected 建立受保护 WebChannel，认证失败时经 bidiReleaseGate 保留租约
// 至多执行一次磁盘恢复与一次认证续签后重建连接，仍失败则提交释放并确认需重新登录
func (transport *authRetryProtectedTransport) OpenBidiProtected(
	ctx context.Context,
	request aistudio.BidiRequest,
	runtime aistudio.RequestContext,
	lease *aistudio.AccountLease,
	release func() error,
) (*aistudio.BidiSession, error) {
	bidiTransport := transport.transport.(aistudio.BidiProtectedTransport)
	workerRecovered := false
	authRefreshed := false
	for {
		gate := newBidiReleaseGate(release)
		generation := authGeneration(ctx)
		workerGen, hadWorker := transport.refresher.currentWorkerGeneration(ctx)
		var session *aistudio.BidiSession
		err := transport.refresher.ensureBound(ctx)
		if err == nil {
			session, err = bidiTransport.OpenBidiProtected(ctx, request, runtime, lease, gate.Release)
		}
		if err == nil {
			if releaseErr := gate.Commit(); releaseErr != nil {
				return nil, errors.Join(releaseErr, session.Close())
			}
			return session, nil
		}
		if !aistudio.DefinitiveAuthenticationFailure(err) {
			return nil, errors.Join(err, gate.Commit())
		}
		var startup *accountWorkerInitError
		if errors.As(err, &startup) && startup.authHandled {
			return nil, errors.Join(err, gate.Commit())
		}
		if authRefreshed {
			return nil, errors.Join(transport.refresher.markAuthenticationRequired(ctx, err), gate.Commit())
		}
		gate.Abandon()
		if !workerRecovered {
			recovered, recoverErr := transport.refresher.recoverWorkerFromDisk(ctx, generation, workerGen, hadWorker)
			if recoverErr != nil {
				return nil, fmt.Errorf("%w: %w", aistudio.ErrRenewalUnfinished, recoverErr)
			}
			if recovered {
				workerRecovered = true
				continue
			}
		}
		if recoverErr := transport.refresher.Recover(ctx, err, generation); recoverErr != nil {
			return nil, recoverErr
		}
		authRefreshed = true
	}
}

func (transport *authRetryProtectedTransport) RanBefore(accountID string, contents []aistudio.Content) bool {
	return transport.transport.(aistudio.PageRunsProtectedTransport).RanBefore(accountID, contents)
}

func (transport *authRetryProtectedTransport) DoProtectedTitle(
	ctx context.Context,
	request aistudio.TitleRequest,
	rpc aistudio.RPCRequest,
) (*aistudio.RPCResponse, error) {
	return transport.refresher.do(ctx, rpc.Method, func() (*aistudio.RPCResponse, error) {
		return transport.transport.(aistudio.TitleProtectedTransport).DoProtectedTitle(ctx, request, rpc)
	})
}

func (transport *authRetryProtectedTransport) DoProtectedTerms(
	ctx context.Context,
	binding string,
	rpc aistudio.RPCRequest,
) (*aistudio.RPCResponse, error) {
	return transport.refresher.do(ctx, rpc.Method, func() (*aistudio.RPCResponse, error) {
		return transport.transport.(aistudio.TermsProtectedTransport).DoProtectedTerms(ctx, binding, rpc)
	})
}

func (transport *authRetryProtectedTransport) DoProtectedApplet(
	ctx context.Context,
	request aistudio.AppletProtectedRequest,
	rpc aistudio.RPCRequest,
) (*aistudio.RPCResponse, error) {
	return transport.refresher.do(ctx, rpc.Method, func() (*aistudio.RPCResponse, error) {
		return transport.transport.(aistudio.AppletProtectedTransport).DoProtectedApplet(ctx, request, rpc)
	})
}

func (transport *authRetryProtectedTransport) DoProtectedImage(
	ctx context.Context,
	request aistudio.ImageRequest,
	rpc aistudio.RPCRequest,
) (*aistudio.RPCResponse, error) {
	return transport.refresher.do(ctx, rpc.Method, func() (*aistudio.RPCResponse, error) {
		return transport.transport.(aistudio.ImageProtectedTransport).DoProtectedImage(ctx, request, rpc)
	})
}

func (transport *authRetryProtectedTransport) DoProtectedDecision(
	ctx context.Context,
	request aistudio.DecisionRequest,
	rpc aistudio.RPCRequest,
) (*aistudio.RPCResponse, error) {
	return transport.refresher.do(ctx, rpc.Method, func() (*aistudio.RPCResponse, error) {
		return transport.transport.(aistudio.DecisionProtectedTransport).DoProtectedDecision(ctx, request, rpc)
	})
}

// Refresh 在 generation 下独占续签租约账户并保存新认证状态，若已有更新代际提交则直接复用
// 有 Chrome OAuth 材料时执行 OAuth 续签（凭据被拒时从原 Chrome 重导）并归零 AuthUser，否则对非绑定会话尝试 LSID 恢复
func (refresher *authRuntimeRefresher) Refresh(ctx context.Context, generation uint64) error {
	lease, ok := aistudio.AccountLeaseFromContext(ctx)
	if !ok {
		return fmt.Errorf("认证续签缺少账户租约")
	}
	endRefresh, ok := lease.BeginAuthRefresh()
	if !ok {
		return fmt.Errorf("%w: 账户存在活动生成", aistudio.ErrAccountLeased)
	}
	defer endRefresh()
	if err := lease.WaitForAuthRefresh(ctx, generation); err != nil {
		return err
	}
	account := lease.Account()
	startedAt := time.Now()
	refreshed := false
	resetAuthUser := false
	logRenewal := func(level string, stage api.LogStage, message string, attrs ...any) {
		if refresher.requests == nil {
			return
		}
		if startup, _ := ctx.Value(workerStartupRenewalKey{}).(bool); !startup {
			stage.Name = "账户认证续签"
			refresher.requests.logStage(account.Config.Label, level, stage, message, attrs...)
		}
	}
	err := lease.RefreshStorageState(generation, func(state *aistudio.StorageState) error {
		refreshed = true
		logRenewal("INFO", api.LogStage{Step: 1, Steps: 2}, "刷新 Cookie")
		extension, _, err := state.AuthExtension()
		if err != nil {
			return err
		}
		proxy := account.EffectiveProxy(refresher.currentGlobalProxy())
		if extension.OAuth == nil {
			if state.DeviceBoundSession() {
				return fmt.Errorf("账户 %s 为设备绑定副本且没有续签材料，需要重新登录", account.ID)
			}
			if refresher.bootstrapLSID == nil || !state.HasLSID(time.Now()) {
				return fmt.Errorf("账户 %s 没有续签材料，需要重新登录", account.ID)
			}
			bootOptions := camoufoxnative.Options{
				StorageStatePath: account.StoragePath,
				Locale:           account.Config.Locale,
				Timezone:         account.Config.Timezone,
				Proxy:            proxy,
				Headless:         !refresher.camoufoxHeaded.Load(),
				AuthUser:         account.Config.AuthUser,
			}
			boot, bootErr := refresher.bootstrapLSID(ctx, *state, bootOptions)
			if bootErr != nil {
				return fmt.Errorf("经 LSID 恢复账户 %s: %w", account.ID, bootErr)
			}
			if err := aistudio.ApplyBootstrapResult(state, boot, time.Now()); err != nil {
				return fmt.Errorf("合并账户 %s 恢复后的 Cookie: %w", account.ID, err)
			}
			_, err = aistudio.NewSigner().Authorization(*state)
			return err
		}
		resetAuthUser = true
		var cookies []aistudio.StateCookie
		cookies, extension.Bound, err = refresher.refresh(ctx, extension.Source, *extension.OAuth, proxy)
		if errors.Is(err, chromeauth.ErrCredentialsRejected) {
			if extension.Source.Browser != "chrome" || !strings.EqualFold(extension.Source.Email, account.ID) {
				return errors.Join(fmt.Errorf("账户 %s 缺少可更新的 Chrome 来源", account.ID), err)
			}
			logRenewal("INFO", api.LogStage{}, "更新 Chrome 来源材料")
			updated, importErr := refresher.importCurrent(ctx, extension.Source, *extension.OAuth, proxy)
			var request *url.Error
			switch {
			case errors.As(importErr, &request):
				return fmt.Errorf("更新 Chrome 来源材料: %w", importErr)
			case importErr != nil:
				return errors.Join(err, importErr)
			}
			current, exists, importErr := updated.AuthExtension()
			if importErr != nil || !exists || current.OAuth == nil || !strings.EqualFold(current.Source.Email, account.ID) ||
				current.OAuth.GaiaID != extension.OAuth.GaiaID {
				return errors.Join(fmt.Errorf("Chrome 更新结果与账户 %s 不匹配", account.ID), err)
			}
			extension = current
			cookies, err = updated.Cookies, nil
		}
		if err != nil {
			return fmt.Errorf("续签账户 %s: %w", account.ID, err)
		}
		state.SetAuthExtension(extension)
		state.Cookies = cookies
		_, err = aistudio.NewSigner().Authorization(*state)
		return err
	}, func() error {
		logRenewal("INFO", api.LogStage{Step: 2, Steps: 2}, "重置协议运行时")
		if err := refresher.reset(account.ID); err != nil {
			return fmt.Errorf("重置账户 %s runtime: %w", account.ID, err)
		}
		return nil
	})
	if err != nil {
		wrapped := fmt.Errorf("保存账户 %s 认证状态: %w", account.ID, err)
		logRenewal("ERROR", api.LogStage{State: "failed"}, "账户认证续签失败", "duration", time.Since(startedAt), "error", wrapped)
		return wrapped
	}
	if !refreshed {
		return nil
	}
	refresher.resetUnboundSchedule(account.ID)
	if resetAuthUser {
		if err := setImportedAccountConfig(lease, 0, "", refresher.prepareWorker); err != nil {
			return fmt.Errorf("保存账户 %s 会话序号: %w", account.ID, err)
		}
	}
	logRenewal("INFO", api.LogStage{State: "completed"}, "账户认证续签完成", "duration", time.Since(startedAt))
	return nil
}

// boundRefreshDue 报告认证状态是否带 DBSC 绑定会话且绑定 Cookie 剩余不足 boundRefreshThreshold
func boundRefreshDue(state aistudio.StorageState, now time.Time) (aistudio.AuthExtension, bool, error) {
	extension, _, err := state.AuthExtension()
	if err != nil || extension.Bound == nil {
		return extension, false, err
	}
	return extension, state.BoundCookieLifetime(*extension.Bound, now) <= boundRefreshThreshold, nil
}

// ensureBound 在租约账户 DBSC 会话的绑定 Cookie 剩余不足 boundRefreshThreshold 时刷新，并写回账户与当前 Worker 的页面
func (refresher *authRuntimeRefresher) ensureBound(ctx context.Context) error {
	if refresher.rotate == nil {
		return nil
	}
	lease, ok := aistudio.AccountLeaseFromContext(ctx)
	if !ok {
		return nil
	}
	state, err := lease.CachedStorageState()
	if err != nil {
		return err
	}
	if _, due, err := boundRefreshDue(state, time.Now()); err != nil || !due {
		return err
	}
	account := lease.Account()
	err = refresher.ensureBoundWith(
		ctx,
		account.ID,
		account.EffectiveProxy(refresher.currentGlobalProxy()),
		lease.ReloadStorageState,
		lease.MergeSetCookieHeadersChecked,
	)
	if err != nil && ctx.Err() == nil && !aistudio.DefinitiveAuthenticationFailure(err) && renewalInterrupted(err) {
		return unfinishedRenewalError{err: err}
	}
	return err
}

// ensureBoundAccount 为指定账户刷新即将到期的 DBSC 会话并写回磁盘与当前 Worker
// ctx 携带同账户租约时直接经租约读写，否则按捕获的认证代际校验写回以防覆盖新登录
func (refresher *authRuntimeRefresher) ensureBoundAccount(ctx context.Context, accountID string) error {
	if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok && lease.Account().ID == accountID {
		return refresher.ensureBound(ctx)
	}
	if refresher.pool == nil {
		return nil
	}
	proxy, err := refresher.pool.EffectiveProxy(accountID, refresher.currentGlobalProxy())
	if err != nil {
		return err
	}
	var capturedGen uint64
	return refresher.ensureBoundWith(
		ctx,
		accountID,
		proxy,
		func() (aistudio.StorageState, error) {
			state, gen, err := refresher.pool.ReloadStorageStateWithGeneration(accountID)
			if err != nil {
				return state, err
			}
			capturedGen = gen
			return state, nil
		},
		func(headers []string, requestURL string, now time.Time) (bool, error) {
			return refresher.pool.MergeSetCookieHeadersForGeneration(accountID, capturedGen, headers, requestURL, now)
		},
	)
}

// ensureBoundWith 按账户级互斥锁在 DBSC 绑定 Cookie 剩余不足 boundRefreshThreshold 时刷新并写回账户与当前 Worker
func (refresher *authRuntimeRefresher) ensureBoundWith(
	ctx context.Context,
	accountID string,
	proxy string,
	reload func() (aistudio.StorageState, error),
	merge func([]string, string, time.Time) (bool, error),
) error {
	if refresher.rotate == nil {
		return nil
	}
	due := func() (aistudio.StorageState, aistudio.AuthExtension, bool, error) {
		state, err := reload()
		if err != nil {
			return state, aistudio.AuthExtension{}, false, err
		}
		extension, _, err := state.AuthExtension()
		if err != nil || extension.Bound == nil {
			return state, extension, false, err
		}
		return state, extension, state.BoundCookieLifetime(*extension.Bound, time.Now()) <= boundRefreshThreshold, nil
	}
	if _, _, refresh, err := due(); err != nil || !refresh {
		return err
	}
	value, _ := refresher.boundLocks.LoadOrStore(accountID, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	state, extension, refresh, err := due()
	if err != nil || !refresh {
		return err
	}
	headers, err := refresher.rotate(ctx, state, extension, proxy)
	if errors.Is(err, chromeauth.ErrBoundSessionRejected) {
		return errors.Join(camoufoxnative.ErrAuthenticationRequired, err)
	}
	if err != nil {
		return fmt.Errorf("刷新账户 %s DBSC 会话: %w", accountID, err)
	}
	if len(headers) == 0 {
		return nil
	}
	applied, err := merge(headers, extension.Bound.RefreshURL, time.Now())
	if err != nil {
		return fmt.Errorf("保存账户 %s DBSC 会话 Cookie: %w", accountID, err)
	}
	if !applied {
		return nil
	}
	if refresher.mergeWorker != nil {
		if err := refresher.mergeWorker(ctx, accountID, headers, extension.Bound.RefreshURL); err != nil {
			return err
		}
	}
	refresher.noteBoundRefreshed(accountID)
	return nil
}

// resetUnboundSchedule 清除账户的非绑定轮换退避与停止记录，让新认证按默认节奏恢复轮换
func (refresher *authRuntimeRefresher) resetUnboundSchedule(accountID string) {
	refresher.unboundMu.Lock()
	delete(refresher.unboundSchedules, accountID)
	refresher.unboundMu.Unlock()
}

// pruneUnboundSchedules 清除已离开常驻热池的账户非绑定轮换退避记录
func (refresher *authRuntimeRefresher) pruneUnboundSchedules(warm []string) {
	refresher.unboundMu.Lock()
	for id := range refresher.unboundSchedules {
		if !slices.Contains(warm, id) {
			delete(refresher.unboundSchedules, id)
		}
	}
	refresher.unboundMu.Unlock()
}

// renewUnboundWorker 在 SpiderMonkey 非绑定页面到期时经该 Worker 传输执行一次 RotateCookies，并推进下次轮换计划
func (refresher *authRuntimeRefresher) renewUnboundWorker(
	ctx context.Context,
	accountID string,
	workerGen uint64,
	pageLoadedAt time.Time,
	rotate func(context.Context) (aistudio.RotateCookiesResult, error),
) error {
	if refresher == nil || refresher.pool == nil || rotate == nil {
		return nil
	}
	state, authGen, ok := refresher.pool.StorageStateSnapshot(accountID)
	if !ok {
		return nil
	}
	return refresher.renewUnboundWorkerState(ctx, accountID, state, authGen, workerGen, pageLoadedAt, rotate)
}

// renewUnboundWorkerState 复用已读取的认证快照与代际执行到期 RotateCookies
func (refresher *authRuntimeRefresher) renewUnboundWorkerState(
	ctx context.Context,
	accountID string,
	state aistudio.StorageState,
	authGen uint64,
	workerGen uint64,
	pageLoadedAt time.Time,
	rotate func(context.Context) (aistudio.RotateCookiesResult, error),
) error {
	if rotate == nil || state.DeviceBoundSession() || !state.HasUnboundSIDTSCookie() {
		return nil
	}
	if extension, _, err := state.AuthExtension(); err != nil || extension.Bound != nil || extension.OAuth != nil {
		return nil
	}
	if !refresher.unboundRotateDue(accountID, authGen, workerGen, pageLoadedAt, time.Now()) {
		return nil
	}
	value, _ := refresher.boundLocks.LoadOrStore(accountID, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	rotateCtx, cancel := context.WithTimeout(ctx, backgroundRenewTimeout)
	result, err := rotate(rotateCtx)
	cancel()
	if err == nil {
		err = refresher.saveCookies(accountID, authGen, result.Batches)
	}
	if err != nil {
		refresher.recordUnboundFailure(accountID, authGen, workerGen, err, time.Now())
		if errors.Is(err, aistudio.ErrSessionSignedOut) {
			return errors.Join(camoufoxnative.ErrAuthenticationRequired, err)
		}
		return err
	}
	refresher.recordUnboundSuccess(accountID, authGen, workerGen, time.Now().Add(max(result.Interval, unboundMinRotateInterval)))
	return nil
}

// sessionAging 报告账户由 Chrome OAuth 材料签发的非绑定会话是否已签发满 5 至 7 天，天数按账户错开
// 签发时间由 SID 的到期时间减去 chromeauth.MaxCookieAge 得出，依据见 docs/protocol.md「提前续签」
func (refresher *authRuntimeRefresher) sessionAging(accountID string, now time.Time) bool {
	state, _, ok := refresher.pool.StorageStateSnapshot(accountID)
	if !ok {
		return false
	}
	if extension, _, err := state.AuthExtension(); err != nil || extension.OAuth == nil || extension.Bound != nil {
		return false
	}
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(accountID))
	age := time.Duration(5+hash.Sum32()%3) * 24 * time.Hour
	return slices.ContainsFunc(state.Cookies, func(cookie aistudio.StateCookie) bool {
		issued := time.Unix(int64(cookie.Expires), 0).Add(-chromeauth.MaxCookieAge)
		return cookie.Name == "SID" && cookie.Domain == ".google.com" && now.Sub(issued) >= age
	})
}

// saveCookies 把页面或轮换收到的 Cookie 按顺序写回账户，认证版本号已不是 authGen 时丢弃
func (refresher *authRuntimeRefresher) saveCookies(accountID string, authGen uint64, batches []aistudio.CookieBatch) error {
	if len(batches) == 0 {
		return nil
	}
	if _, err := refresher.pool.MergeCookieBatches(accountID, authGen, batches, time.Now()); err != nil {
		return fmt.Errorf("保存账户 %s 的 Cookie: %w", accountID, err)
	}
	return nil
}

// unboundRotateDue 判断运行中 SpiderMonkey Worker 在 now 是否到期执行 RotateCookies
// 首次见到该 authGen/workerGen 时自 pageLoadedAt 起算首个间隔，已标记 stopped 时返回 false
func (refresher *authRuntimeRefresher) unboundRotateDue(accountID string, authGen uint64, workerGen uint64, pageLoadedAt time.Time, now time.Time) bool {
	refresher.unboundMu.Lock()
	defer refresher.unboundMu.Unlock()
	if refresher.unboundSchedules == nil {
		refresher.unboundSchedules = make(map[string]*unboundRotationState)
	}
	entry, exists := refresher.unboundSchedules[accountID]
	if !exists || entry.authGen != authGen || entry.workerGen != workerGen {
		base := pageLoadedAt
		if base.IsZero() {
			base = now
		}
		nextAt := base.Add(unboundDefaultRotateInterval)
		refresher.unboundSchedules[accountID] = &unboundRotationState{nextAt: nextAt, authGen: authGen, workerGen: workerGen}
		return !now.Before(nextAt)
	}
	if entry.stopped {
		return false
	}
	return !now.Before(entry.nextAt)
}

func (refresher *authRuntimeRefresher) recordUnboundSuccess(accountID string, authGen uint64, workerGen uint64, nextAt time.Time) {
	refresher.unboundMu.Lock()
	defer refresher.unboundMu.Unlock()
	if refresher.unboundSchedules == nil {
		refresher.unboundSchedules = make(map[string]*unboundRotationState)
	}
	refresher.unboundSchedules[accountID] = &unboundRotationState{nextAt: nextAt, authGen: authGen, workerGen: workerGen}
}

func (refresher *authRuntimeRefresher) recordUnboundFailure(accountID string, authGen uint64, workerGen uint64, err error, now time.Time) {
	refresher.unboundMu.Lock()
	defer refresher.unboundMu.Unlock()
	if refresher.unboundSchedules == nil {
		refresher.unboundSchedules = make(map[string]*unboundRotationState)
	}
	entry := refresher.unboundSchedules[accountID]
	if entry == nil || entry.authGen != authGen || entry.workerGen != workerGen {
		entry = &unboundRotationState{authGen: authGen, workerGen: workerGen}
		refresher.unboundSchedules[accountID] = entry
	}
	switch {
	case errors.Is(err, aistudio.ErrSessionSignedOut) && !errors.Is(err, aistudio.ErrRenewalUnfinished):
		entry.stopped = true
		entry.captcha = false
	case errors.Is(err, aistudio.ErrSessionCaptcha):
		entry.stopped = false
		entry.captcha = true
		entry.backoff = unboundCaptchaBackoff
		entry.nextAt = now.Add(unboundCaptchaBackoff)
	default:
		entry.stopped = false
		if entry.captcha || entry.backoff < boundInitialBackoff {
			entry.backoff = boundInitialBackoff
		} else {
			entry.backoff = min(entry.backoff*2, boundMaxBackoff)
		}
		entry.captcha = false
		entry.nextAt = now.Add(renewBackoffDelay(entry.backoff))
	}
}

// Available 返回当前租约账户是否具备自动续签或恢复能力（Chrome OAuth 材料，或非设备绑定会话的 LSID）
func (refresher *authRuntimeRefresher) Available(ctx context.Context) bool {
	lease, ok := aistudio.AccountLeaseFromContext(ctx)
	if !ok {
		return false
	}
	state, err := lease.ReloadStorageState()
	if err != nil {
		return false
	}
	extension, _, err := state.AuthExtension()
	if err != nil {
		return false
	}
	if extension.OAuth != nil {
		return true
	}
	return refresher.bootstrapLSID != nil && !state.DeviceBoundSession() && state.HasLSID(time.Now())
}

func authenticationFailed(response *aistudio.RPCResponse) bool {
	return response.StatusCode == http.StatusUnauthorized
}

// readAuthenticationFailure 读取并关闭认证失败响应，返回原始原因
func readAuthenticationFailure(method string, response *aistudio.RPCResponse) (*aistudio.RPCError, error) {
	body, readErr := io.ReadAll(response.Body)
	if err := errors.Join(readErr, response.Body.Close()); err != nil {
		return nil, &aistudio.ResponseReadError{Err: fmt.Errorf("读取认证失败响应: %w", err)}
	}
	return aistudio.DecodeRPCError(method, response.StatusCode, body), nil
}

var _ aistudio.RPCTransport = (*authRetryTransport)(nil)
var _ aistudio.DriveTransport = (*authRetryTransport)(nil)
var _ aistudio.ProtectedTransport = (*authRetryProtectedTransport)(nil)
var _ aistudio.BidiProtectedTransport = (*authRetryProtectedTransport)(nil)
