package aistudio

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// RequestOptions 保存单次请求与目录同步可热替换的行为选项
type RequestOptions struct {
	BuildNativeNonstream   bool
	BuildChatProtocol      string
	YouTubeLinks           bool
	YouTubeLinksAgentic    bool
	DiscoverHiddenModels   bool
	StripThoughtSignatures bool
	ContinuationRewrite    bool
	ContinuationPrompt     string
	// ContinuationStep 是自动续写每轮的输出 token 数，0 表示按官网每轮 32768
	ContinuationStep int64
	// FileSharing 表示允许把上传的文件与生成的视频设为知道链接的任何人可查看
	FileSharing bool
	// FileSharingUploads 表示允许分享时，没有指定 share 的上传也分享
	FileSharingUploads bool
	// FileSharingVideos 表示允许分享时，没有指定 share 的视频任务也分享结果视频
	FileSharingVideos bool
}

// PooledService 在账户池并发槽位租约内调用协议客户端，可跨 goroutine 并发使用
// options 经 atomic.Pointer 无锁读写；inlineMediaMu 保护 inlineMediaUses；omniVideos 为 sync.Map
type PooledService struct {
	pool   *AccountPool
	client *Client
	// options 为运行时热替换的原子请求行为快照
	options atomic.Pointer[RequestOptions]
	// omniVideos 记录本进程中尚无结果文件的 Omni 视频任务：值为 nil 时仍在生成，为 error 时生成失败
	omniVideos sync.Map
	// inlineMediaMu 保护 inlineMediaUses
	inlineMediaMu sync.Mutex
	// inlineMediaUses 是本进程进行中的请求引用的内联附件文件 ID 与引用数
	inlineMediaUses map[string]int
	// asyncInlineUploads 追踪后台异步上传到 Drive 的小附件协程
	asyncInlineUploads sync.WaitGroup
}

// SetRequestOptions 原子替换后续请求与目录同步使用的行为选项，不中断进行中的请求
func (s *PooledService) SetRequestOptions(opts RequestOptions) {
	copyOpts := opts
	s.options.Store(&copyOpts)
	if s.client != nil {
		s.client.SetBuildChatProtocol(opts.BuildChatProtocol)
	}
}

// requestOptions 返回当前生效的行为选项快照，未设置时为零值
func (s *PooledService) requestOptions() RequestOptions {
	if opts := s.options.Load(); opts != nil {
		return *opts
	}
	return RequestOptions{}
}

// ClearHiddenModels 从内存目录与磁盘目录缓存中移除全部官网隐藏模型，返回发生变化的账户数
func (s *PooledService) ClearHiddenModels() int {
	changed := s.pool.ClearHiddenModels()
	for _, accountID := range changed {
		s.client.ClearHiddenModels(accountID)
		if err := s.pool.SaveCatalogCache(accountID, s.client.modelCatalogSource(accountID)); err != nil {
			slog.Warn("账户模型目录缓存保存失败", "account", accountID, "error", err)
		}
	}
	return len(changed)
}

// RefreshBuildCatalog 为单个账户拉取并保存 Build 通道模型目录
func (s *PooledService) RefreshBuildCatalog(ctx context.Context, accountID string) (bool, error) {
	lease, owned, err := resolveAccountLease(ctx, s.pool, AccountSelection{AccountID: accountID})
	if err != nil {
		return false, err
	}
	if owned {
		defer func() { _ = lease.Release() }()
	}
	models, err := s.client.BuildModelsForAccount(ContextWithAccountLease(ctx, lease), accountID)
	if err != nil {
		return false, err
	}
	if err := s.pool.SetBuildCatalog(accountID, models); err != nil {
		return false, err
	}
	if err := s.pool.SaveCatalogCache(accountID, s.client.modelCatalogSource(accountID)); err != nil {
		slog.Warn("账户模型目录缓存保存失败", "account", accountID, "error", err)
	}
	return len(models) > 0, nil
}

// PoolRequestContextProvider 从租约账户读取协议上下文
type PoolRequestContextProvider struct {
	pool *AccountPool
}

// ProtectedPreparer 为一次请求写入 fresh WAA proof 并以账户固定指纹发送
type ProtectedPreparer interface {
	Prepare(context.Context, ProtectedRequest) (PreparedProtectedRequest, error)
	BrowserStorageState(context.Context) (StorageState, error)
	SendProtected(context.Context, ProtectedRequest) (*RPCResponse, error)
}

// ProtectedPreparerProvider 按账户返回 lazy WAA preparer
type ProtectedPreparerProvider interface {
	Worker(context.Context, string, string) (ProtectedPreparer, error)
}

// WorkerProtectedTransportOptions 定义受保护请求的 proof 与 HTTP 依赖
type WorkerProtectedTransportOptions struct {
	Transport    *MakerSuiteHTTPTransport
	Workers      ProtectedPreparerProvider
	SetupTimeout time.Duration
}

// WorkerProtectedTransport 为受保护请求取得 fresh WAA proof 后经账户运行时发送
// setupTimeout 经 atomic.Int64 保存实时会话建连超时（纳秒），供热更新无锁读取
type WorkerProtectedTransport struct {
	transport    *MakerSuiteHTTPTransport
	workers      ProtectedPreparerProvider
	setupTimeout atomic.Int64
	runs         *pageRuns
}

// SetSetupTimeout 更新后续实时会话建连使用的初始化超时
func (t *WorkerProtectedTransport) SetSetupTimeout(timeout time.Duration) {
	t.setupTimeout.Store(int64(timeout))
}

var _ Service = (*PooledService)(nil)
var _ RequestContextProvider = (*PoolRequestContextProvider)(nil)
var _ ProtectedTransport = (*WorkerProtectedTransport)(nil)
var _ TitleProtectedTransport = (*WorkerProtectedTransport)(nil)

// NewPooledService 创建多账户协议服务，并将账户池已恢复的权益与模型目录缓存同步到 client
func NewPooledService(pool *AccountPool, client *Client) *PooledService {
	for accountID, tier := range pool.cachedBenefitTiers() {
		client.setBenefitTier(accountID, tier)
	}
	for accountID, catalog := range pool.takeCachedCatalogs() {
		client.setModelCatalog(accountID, catalog)
	}
	return &PooledService{pool: pool, client: client}
}

func NewPoolRequestContextProvider(pool *AccountPool) *PoolRequestContextProvider {
	return &PoolRequestContextProvider{pool: pool}
}

// NewWorkerProtectedTransport 创建受保护传输，初始化同对话 Rerun 追踪器与初始建连超时
func NewWorkerProtectedTransport(options WorkerProtectedTransportOptions) *WorkerProtectedTransport {
	transport := &WorkerProtectedTransport{
		transport: options.Transport, workers: options.Workers, runs: newPageRuns(),
	}
	transport.setupTimeout.Store(int64(options.SetupTimeout))
	return transport
}

// DoProtected 写入 fresh proof 后经账户 WAA 运行时发送受保护生成请求（Playground/Build/写代码助手）
// - binding 与页面提示词均取自关联函数结果后的 contents，页面提示词为最后一轮文本
// - 同一账户页面重跑同一对话的 GenerateContent 时按官网 Rerun 流程不写入提示词
func (t *WorkerProtectedTransport) DoProtected(ctx context.Context, request GenerateRequest, rpc RPCRequest) (*RPCResponse, error) {
	contents, err := linkedContents(request.Contents)
	if err != nil {
		return nil, err
	}
	var prompt, digest string
	switch rpc.Method {
	case buildProxyStreamedMethod, buildProxyUnaryMethod:
		prompt, err = buildBindingPrompt(rpc.Body)
	default:
		digest, err = bindingDigest(contents)
	}
	if err != nil {
		return nil, err
	}
	page := contentsText(contents[max(len(contents)-1, 0):])
	if lease, ok := AccountLeaseFromContext(ctx); ok && rpc.Method == "GenerateContent" && t.runs.rerun(lease.Account().ID, request.turnChain.tipOf(request.Contents)) {
		page = ""
		rounds := 0
		for _, content := range request.Contents {
			if content.Role == RoleUser {
				rounds++
			}
		}
		ctx = context.WithValue(ctx, pageRerunKey{}, rounds)
	}
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if rpc.Method == "GenerateContent" {
		ctx = context.WithValue(ctx, pageModelKey{}, modelID)
	}
	return t.doPreparedDigest(ctx, prompt, digest, page, request.continuationProof, AccountSelection{
		ModelID: modelID, Method: "generateContent", AccountID: strings.TrimSpace(request.AccountID),
	}, rpc)
}

func (t *WorkerProtectedTransport) doPrepared(
	ctx context.Context,
	prompt string,
	page string,
	proof string,
	selection AccountSelection,
	rpc RPCRequest,
) (*RPCResponse, error) {
	return t.doPreparedDigest(ctx, prompt, "", page, proof, selection, rpc)
}

// doPreparedDigest 取得或沿用 proof，经账户 WAA 运行时发送请求并在后台写回浏览器 Cookie
// - proof 非空时直接写入 rpc.ProofAt；否则由页面应用在界面运行中生成 proof 并构造头（不签 Authorization）
// - 准备结果不含 proof 时，由运行时在页面发出请求后报告 RequestPhaseSendingUpstream
func (t *WorkerProtectedTransport) doPreparedDigest(
	ctx context.Context,
	prompt string,
	digest string,
	page string,
	proof string,
	selection AccountSelection,
	rpc RPCRequest,
) (*RPCResponse, error) {
	if rpc.Meta == nil && rpc.Method == "GenerateContent" && len(rpc.Body) > 0 {
		rpc.Meta = parseGenerateBodyMeta(rpc.Body)
	}
	var (
		lease    *AccountLease
		worker   ProtectedPreparer
		response *RPCResponse
	)
	scope := selectionAccessScope(selection)
	counted := countedUpstreamMethod(rpc.Method) && selection.Method != "countTokens"
	generation := generationState(ctx)
	if counted {
		generation.Restart()
	}
	// 取 proof 占用账户的页面，账户已在冷却时不取
	if held, ok := AccountLeaseFromContext(ctx); ok && held.CoolingDown(scope) {
		return nil, ErrAccountCoolingDown
	}
	for retried := false; ; retried = true {
		attemptCtx := ctx
		if retried {
			attemptCtx = context.WithValue(ctx, skipFunctionTabKey{}, true)
		}
		var (
			preparedRPC RPCRequest
			prepared    PreparedProtectedRequest
			err         error
		)
		lease, worker, preparedRPC, prepared, err = t.prepareProtectedRequest(attemptCtx, prompt, digest, page, proof, selection, rpc)
		if err != nil {
			return nil, err
		}
		headers := preparedRPC.Header
		if prepared.Proof != "" {
			browserState, err := worker.BrowserStorageState(ctx)
			if err != nil {
				return nil, fmt.Errorf("读取浏览器 Cookie: %w", err)
			}
			authorization, err := t.transport.signer.Authorization(browserState)
			if err != nil {
				return nil, err
			}
			headers = preparedRPC.Header.Clone()
			headers.Set("Authorization", authorization)
		}
		if lease.CoolingDown(scope) {
			return nil, ErrAccountCoolingDown
		}
		if prepared.Proof != "" {
			reportRequestPhase(ctx, RequestPhaseSendingUpstream)
		}
		var (
			callMu   sync.Mutex
			settle   func(string, bool)
			sendDone bool
		)
		markSent := func() {
			if !counted {
				return
			}
			callMu.Lock()
			if sendDone || settle != nil {
				callMu.Unlock()
				return
			}
			callModel := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
			if chosen := lease.ModelID(); chosen != "" {
				callModel = chosen
			}
			settle = beginUpstreamCall(ctx, lease, callModel)
			generation.stage.Store(stageSent)
			callMu.Unlock()
		}
		if counted {
			attemptCtx = camoufoxnative.WithProtectedSent(attemptCtx, markSent)
			attemptCtx = httptrace.WithClientTrace(attemptCtx, &httptrace.ClientTrace{WroteHeaders: markSent})
		}
		response, err = worker.SendProtected(attemptCtx, ProtectedRequest{
			URL: preparedRPC.URL, Headers: headers, Body: preparedRPC.Body, BodyParts: preparedRPC.BodyParts, ProofAt: preparedRPC.ProofAt, ProofPart: preparedRPC.ProofPart, Prompt: prompt, Digest: digest, PagePrompt: prepared.PagePrompt, Proof: prepared.Proof, Meta: preparedRPC.Meta,
		})
		if err != nil && !retried && prepared.Proof == "" && errors.Is(err, camoufoxnative.ErrFunctionTabUnavailable) {
			callMu.Lock()
			sendDone = true
			callMu.Unlock()
			continue
		}
		callMu.Lock()
		if err == nil && counted && settle == nil {
			callModel := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
			if chosen := lease.ModelID(); chosen != "" {
				callModel = chosen
			}
			settle = beginUpstreamCall(ctx, lease, callModel)
		}
		if err == nil && counted {
			if response.StatusCode >= http.StatusBadRequest && response.StatusCode < http.StatusInternalServerError {
				generation.Restart()
			} else {
				generation.stage.Store(stageAnswered)
			}
		}
		sendDone = true
		callSettle := settle
		callMu.Unlock()
		if err != nil {
			settleUpstreamCall(callSettle, err)
			return nil, err
		}
		if response.StatusCode != http.StatusOK && callSettle != nil {
			callSettle("failed", response.StatusCode == http.StatusTooManyRequests)
		} else if callSettle != nil {
			var finishOnce sync.Once
			response.finishCall = func(callErr error) {
				finishOnce.Do(func() { settleUpstreamCall(callSettle, callErr) })
			}
		}
		break
	}
	if response.StatusCode != http.StatusUnauthorized {
		saveCtx := context.WithoutCancel(ctx)
		lease.SaveCookies(func() (StorageState, error) { return worker.BrowserStorageState(saveCtx) })
	}
	if response.finishCall != nil {
		response.Body = &settlingBody{ReadCloser: response.Body, ctx: ctx, finish: response.finishCall}
	}
	reportRequestPhase(ctx, RequestPhaseStreaming)
	return response, nil
}

// settlingBody 是关闭时结算上游调用终态的上游正文
type settlingBody struct {
	io.ReadCloser
	ctx    context.Context
	finish func(error)
}

// Close 关闭上游正文，请求已取消时以取消原因结算
func (body *settlingBody) Close() error {
	err := body.ReadCloser.Close()
	body.finish(cmp.Or(body.ctx.Err(), err))
	return err
}

func (t *WorkerProtectedTransport) prepareProtectedRequest(
	ctx context.Context,
	prompt string,
	digest string,
	page string,
	proof string,
	selection AccountSelection,
	rpc RPCRequest,
) (*AccountLease, ProtectedPreparer, RPCRequest, PreparedProtectedRequest, error) {
	lease, ok := AccountLeaseFromContext(ctx)
	if !ok {
		return nil, nil, RPCRequest{}, PreparedProtectedRequest{}, fmt.Errorf("受保护请求缺少账户租约")
	}
	if err := validateLeaseSelection(lease, selection); err != nil {
		return nil, nil, RPCRequest{}, PreparedProtectedRequest{}, err
	}
	worker, err := t.workers.Worker(ctx, lease.Account().ID, selection.ModelID)
	if err != nil {
		return nil, nil, RPCRequest{}, PreparedProtectedRequest{}, fmt.Errorf("获取账户 WAA preparer: %w", err)
	}
	reportRequestPhase(ctx, RequestPhasePreparingWAA)
	prepared, err := worker.Prepare(ctx, ProtectedRequest{
		URL: rpc.URL, Headers: rpc.Header.Clone(), Body: rpc.Body, BodyParts: rpc.BodyParts, ProofAt: rpc.ProofAt, ProofPart: rpc.ProofPart,
		Prompt: prompt, Digest: digest, PagePrompt: page, Proof: proof, Meta: rpc.Meta,
	})
	if err != nil {
		return nil, nil, RPCRequest{}, PreparedProtectedRequest{}, fmt.Errorf("准备 fresh WAA proof: %w", err)
	}
	if prepared.Headers == nil || (len(prepared.Body) == 0 && len(prepared.BodyParts) == 0) {
		return nil, nil, RPCRequest{}, PreparedProtectedRequest{}, fmt.Errorf("WAA preparer 返回空请求")
	}
	requestHeaders := rpc.Header
	rpc.AccountID = lease.Account().ID
	rpc.Header = prepared.Headers.Clone()
	for name, values := range requestHeaders {
		rpc.Header.Del(name)
		for _, value := range values {
			rpc.Header.Add(name, value)
		}
	}
	rpc.Header.Set("Content-Type", JSONProtobufContentType)
	return lease, worker, rpc, prepared, nil
}

// DoProtectedTerms 写入 fresh proof 后经 Worker 页面发送条款同意与官网随后的受保护请求，binding 为 proof 绑定原文，页面输入框为空
func (t *WorkerProtectedTransport) DoProtectedTerms(ctx context.Context, binding string, rpc RPCRequest) (*RPCResponse, error) {
	return t.doPrepared(ctx, binding, "", "", AccountSelection{AccountID: rpc.AccountID}, rpc)
}

// DoProtectedTitle 写入 GenerateTitle fresh proof 后经 Worker 页面发送请求，binding 为提示词与回答以空格连接，页面输入框为空
func (t *WorkerProtectedTransport) DoProtectedTitle(ctx context.Context, request TitleRequest, rpc RPCRequest) (*RPCResponse, error) {
	return t.doPrepared(ctx, request.Prompt+" "+request.Answer, "", "", AccountSelection{ModelID: request.Model}, rpc)
}

// contentsText 返回各 Part 的文本以空格连接，作为写入页面输入框的提示词
func contentsText(contents []Content) string {
	values := make([]string, 0)
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.Text != "" {
				values = append(values, part.Text)
			}
		}
	}
	return strings.Join(values, " ")
}

// RequestContext 返回账户时区
func (p *PoolRequestContextProvider) RequestContext(_ context.Context, accountID string) (RequestContext, error) {
	p.pool.mu.Lock()
	defer p.pool.mu.Unlock()
	account := p.pool.byID[accountID]
	if account == nil {
		return RequestContext{}, fmt.Errorf("账户不存在: %s", accountID)
	}
	return RequestContext{Timezone: account.Config.Timezone}, nil
}

// Models 刷新可用账户并返回实时模型并集
func (s *PooledService) Models(ctx context.Context) ([]Model, error) {
	if lease, ok := AccountLeaseFromContext(ctx); ok {
		return s.modelsForLease(ctx, lease, false)
	}
	statuses := s.pool.Status()
	targets := make([]AccountStatus, 0, len(statuses))
	for _, status := range statuses {
		if status.Enabled && (status.State == AccountReady || status.State == AccountBusy) {
			targets = append(targets, status)
		}
	}
	var lists [][]Model
	available := 0
	var failures GroupedErrors
	for _, result := range s.refreshModelCatalogs(ctx, targets) {
		lists = append(lists, result.models)
		if result.available {
			available++
		}
		if result.err != nil {
			failures.Add(result.accountID, result.err)
		}
	}
	if ctx.Err() != nil {
		failures.Add("", ctx.Err())
	}
	if available == 0 {
		if len(failures) > 0 {
			return nil, failures.Join(AccountError)
		}
		return nil, ErrNoEligibleAccount
	}
	return mergeModels(lists...), nil
}

// RefreshAccountModels 占用指定账户的一个普通槽位刷新其权益与模型目录，不受账户启用、调度状态与冷却限制；reload 为 true 时重新载入账户页面
func (s *PooledService) RefreshAccountModels(ctx context.Context, accountID string, reload bool) ([]Model, error) {
	accountID = strings.TrimSpace(accountID)
	enter := s.refreshSteps(ctx, accountID, true)
	lease, err := s.pool.AcquireFor(ctx, AccountSelection{AccountID: accountID, anyState: true})
	if err != nil {
		return nil, err
	}
	enter(AccountStepCatalog)
	models, requestErr := s.modelsForLease(ContextWithAccountLease(ctx, lease), lease, reload)
	releaseErr := lease.Release()
	if requestErr != nil {
		return nil, fmt.Errorf("刷新模型目录: %w", errors.Join(requestErr, releaseErr))
	}
	if releaseErr != nil {
		return models, fmt.Errorf("释放模型目录租约: %w", releaseErr)
	}
	return models, nil
}

// AccountRefresh 为一次账户状态刷新前后的权益与模型数，ModelsChanged 表示该账户的目录条目有变化
type AccountRefresh struct {
	PreviousTier   BenefitTier
	Tier           BenefitTier
	PreviousModels int
	Models         int
	ModelsChanged  bool
	Skipped        bool
}

// RefreshAccountState 重新载入账户页面读取权益与模型目录，登录失效时标记需要登录
// - 因上游要求验证而受限的账户在常驻 Worker 页面读目录后，追加一次最小生成请求核对状态
// - wait 为 true 时等待该账户的一个普通槽位且忽略调度状态，否则仅使用就绪账户的空闲槽位
func (s *PooledService) RefreshAccountState(ctx context.Context, accountID string, wait bool) (AccountRefresh, error) {
	accountID = strings.TrimSpace(accountID)
	enter := s.refreshSteps(ctx, accountID, wait)
	var lease *AccountLease
	var err error
	if wait {
		lease, err = s.pool.AcquireFor(ctx, AccountSelection{AccountID: accountID, anyState: true})
	} else {
		lease, _, err = s.pool.TryAcquireFor(ctx, AccountSelection{AccountID: accountID})
	}
	if lease == nil {
		return AccountRefresh{Skipped: err == nil}, err
	}
	account := lease.Account()
	s.pool.mu.Lock()
	refresh := AccountRefresh{PreviousTier: account.BenefitTier, PreviousModels: len(account.Models)}
	previous := slices.Clone(account.Models)
	s.pool.mu.Unlock()
	catalogCtx := ctx
	if s.pool.verificationRestricted(accountID) {
		catalogCtx = ContextWithResidentCatalog(ctx)
	}
	enter(AccountStepCatalog)
	models, err := s.modelsForLease(ContextWithAccountLease(catalogCtx, lease), lease, true)
	if err == nil && s.pool.verificationRestricted(accountID) {
		enter(AccountStepVerifying)
		verifyCtx, cancel := context.WithTimeout(ctx, accountVerificationTimeout)
		err = verificationTimeout(ctx, verifyCtx, AccountStepVerifying, s.checkAccountVerification(verifyCtx, lease))
		cancel()
	}
	if err != nil {
		return refresh, errors.Join(err, lease.Release())
	}
	s.pool.mu.Lock()
	refresh.Tier = account.BenefitTier
	refresh.ModelsChanged = !reflect.DeepEqual(previous, account.Models)
	s.pool.mu.Unlock()
	refresh.Models = len(models)
	return refresh, lease.Release()
}

type refreshStepsContextKey struct{}

// ContextWithRefreshSteps 让账户刷新与目录同步在进入每一步时调用 report，index 从 1 开始，total 为这次操作的步数
func ContextWithRefreshSteps(ctx context.Context, report func(step AccountStep, index, total int)) context.Context {
	return context.WithValue(ctx, refreshStepsContextKey{}, report)
}

// refreshSteps 返回向 ctx 中的步骤回调报告进入一步的函数；wait 为 true 且账户没有空闲槽位时先报告等待在途请求
// 步数为读取目录一步，加上等待与因要求验证而受限时的核对各一步
func (s *PooledService) refreshSteps(ctx context.Context, accountID string, wait bool) func(AccountStep) {
	report, _ := ctx.Value(refreshStepsContextKey{}).(func(AccountStep, int, int))
	if report == nil {
		return func(AccountStep) {}
	}
	waiting := wait && s.pool.SlotBusy(accountID)
	steps, done := 1, 0
	if waiting {
		steps++
	}
	if s.pool.verificationRestricted(accountID) {
		steps++
	}
	enter := func(step AccountStep) {
		done++
		report(step, done, max(steps, done))
	}
	if waiting {
		enter(AccountStepWaiting)
	}
	return enter
}

// accountVerificationTimeout 是一次验证核对从等待槽位、读取目录到生成请求结束的最长用时
var accountVerificationTimeout = 3 * time.Minute

// AccountVerificationTimeoutError 表示验证核对停在 Step 这一步，到 Limit 仍没有结果
type AccountVerificationTimeoutError struct {
	Step  AccountStep
	Limit time.Duration
}

func (e *AccountVerificationTimeoutError) Error() string {
	switch e.Step {
	case AccountStepWaiting:
		return fmt.Sprintf("核对验证状态 %d 分钟没有结果：一直在等这个账户的在途请求结束", int(e.Limit.Minutes()))
	case AccountStepCatalog:
		return fmt.Sprintf("核对验证状态 %d 分钟没有结果：账户页面一直没有载入完成", int(e.Limit.Minutes()))
	}
	return fmt.Sprintf("核对验证状态 %d 分钟没有结果：核对用的生成请求一直没有返回", int(e.Limit.Minutes()))
}

// verificationTimeout 在 bounded 到期而 parent 仍有效时把 err 换成停在 step 的 AccountVerificationTimeoutError
func verificationTimeout(parent context.Context, bounded context.Context, step AccountStep, err error) error {
	if err != nil && parent.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded) {
		return &AccountVerificationTimeoutError{Step: step, Limit: accountVerificationTimeout}
	}
	return err
}

// VerifyAccount 占用指定账户的一个普通槽位同步目录并发一次最小生成请求核对验证状态，正常时解除受限、上游要求验证时标为需要验证
// 整个核对以 accountVerificationTimeout 为限，到期时返回停在哪一步的 AccountVerificationTimeoutError
func (s *PooledService) VerifyAccount(ctx context.Context, accountID string) error {
	accountID = strings.TrimSpace(accountID)
	enter := s.verifySteps(ctx, accountID)
	verifyCtx, cancel := context.WithTimeout(ctx, accountVerificationTimeout)
	defer cancel()
	lease, err := s.pool.AcquireFor(verifyCtx, AccountSelection{AccountID: accountID, anyState: true})
	if err != nil {
		return verificationTimeout(ctx, verifyCtx, AccountStepWaiting, err)
	}
	enter(AccountStepCatalog)
	step := AccountStepCatalog
	_, err = s.modelsForLease(ContextWithAccountLease(ContextWithResidentCatalog(verifyCtx), lease), lease, true)
	if err == nil {
		enter(AccountStepVerifying)
		step = AccountStepVerifying
		err = s.checkAccountVerification(verifyCtx, lease)
	}
	return errors.Join(verificationTimeout(ctx, verifyCtx, step, err), lease.Release())
}

// verifySteps 返回验证核对流程的步骤报告函数，总步数包含目录读取、生成核对以及等待在途请求
func (s *PooledService) verifySteps(ctx context.Context, accountID string) func(AccountStep) {
	report, _ := ctx.Value(refreshStepsContextKey{}).(func(AccountStep, int, int))
	if report == nil {
		return func(AccountStep) {}
	}
	waiting := s.pool.SlotBusy(accountID)
	steps, done := 2, 0
	if waiting {
		steps++
	}
	enter := func(step AccountStep) {
		done++
		report(step, done, max(steps, done))
	}
	if waiting {
		enter(AccountStepWaiting)
	}
	return enter
}

// checkAccountVerification 在租约内以目录选出的大额度低价对话模型发起最小生成请求核对验证状态
// - 首次遇上游 403/code 7 拒绝时同账户重试一次；成功则解除受限
// - 上游仍拒绝账户时按对应原因保持受限，其余失败保持受限并返回原错误
func (s *PooledService) checkAccountVerification(ctx context.Context, lease *AccountLease) error {
	accountID := lease.Account().ID
	model, err := s.pool.VerificationModel(accountID)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		err = s.verificationGeneration(ctx, lease, model)
		if _, rejected := AccountRejectionCooldown(err); !rejected {
			break
		}
	}
	if denial := RestrictionDenial(err); denial != nil {
		return s.pool.MarkRestricted(accountID, denial)
	}
	if err != nil {
		return err
	}
	return s.pool.clearRestriction(accountID)
}

// verificationGeneration 在租约内以 model 发一次最小生成请求并读完响应，返回生成或读取中的错误
func (s *PooledService) verificationGeneration(ctx context.Context, lease *AccountLease, model string) error {
	events, err := s.Generate(ContextWithAccountLease(ctx, lease), GenerateRequest{
		Model: model, AccountID: lease.Account().ID, Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "Hi"}}}},
	})
	if err != nil {
		return err
	}
	for event := range events {
		if event.Kind == EventError {
			err = event.Err
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	return err
}

// CachedModels 返回启用账户最近同步目录的并集
func (s *PooledService) CachedModels() []Model {
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	lists := make([][]Model, 0, len(s.pool.accounts)+1)
	var common []Model
	sameShared := true
	for _, account := range s.pool.accounts {
		if account != nil && account.Config.Enabled && len(account.Models) > 0 {
			lists = append(lists, account.Models)
			if common == nil {
				common = account.Models
			} else if len(account.Models) != len(common) || &account.Models[0] != &common[0] {
				sameShared = false
			}
		}
	}
	buildOnly := s.pool.buildOnlyModelsLocked()
	if len(buildOnly) == 0 && len(common) > 0 && sameShared && isSharedModelSlice(common) {
		return common
	}
	return mergeModels(append(lists, buildOnly)...)
}

type accountModelsResult struct {
	accountID string
	models    []Model
	available bool
	err       error
}

// modelCatalogRefreshConcurrency 是同时刷新模型目录的账户数上限
const modelCatalogRefreshConcurrency = 32

// refreshModelCatalogs 并发刷新各账户的模型目录，结果按 statuses 的顺序排列
func (s *PooledService) refreshModelCatalogs(ctx context.Context, statuses []AccountStatus) []accountModelsResult {
	results := make([]accountModelsResult, len(statuses))
	limit := make(chan struct{}, modelCatalogRefreshConcurrency)
	var refreshes sync.WaitGroup
	for index, status := range statuses {
		limit <- struct{}{}
		refreshes.Go(func() {
			defer func() { <-limit }()
			results[index] = s.modelsForStatus(ctx, status)
		})
	}
	refreshes.Wait()
	return results
}

func (s *PooledService) modelsForStatus(ctx context.Context, status AccountStatus) accountModelsResult {
	cached := s.cachedModels(status.ID)
	if status.State == AccountBusy {
		if len(cached) > 0 {
			return accountModelsResult{models: cached, available: true}
		}
		return accountModelsResult{accountID: status.ID, err: errors.New("正在使用且没有缓存模型目录")}
	}
	lease, err := s.pool.AcquireFor(ctx, AccountSelection{AccountID: status.ID})
	if err != nil {
		return accountModelsResult{
			accountID: status.ID, models: cached, available: len(cached) > 0,
			err: fmt.Errorf("获取模型目录租约: %w", err),
		}
	}
	accountModels, requestErr := s.modelsForLease(ContextWithAccountLease(ctx, lease), lease, false)
	releaseErr := lease.Release()
	if requestErr != nil {
		failure := fmt.Errorf("刷新模型目录: %w", errors.Join(requestErr, releaseErr))
		return accountModelsResult{accountID: status.ID, models: cached, available: len(cached) > 0, err: failure}
	}
	if releaseErr != nil {
		return accountModelsResult{
			accountID: status.ID, models: accountModels, available: true,
			err: fmt.Errorf("释放模型目录租约: %w", releaseErr),
		}
	}
	return accountModelsResult{models: accountModels, available: true}
}

func (s *PooledService) cachedModels(accountID string) []Model {
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	account := s.pool.byID[accountID]
	if account == nil {
		return nil
	}
	return cloneModels(account.Models)
}

// Model 返回租约账户实时目录中的模型
func (l *AccountLease) Model(modelID string) (Model, bool) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return Model{}, false
	}
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	for _, model := range l.account.Models {
		if modelMatchesID(model, modelID) {
			return cloneModel(model), true
		}
	}
	return Model{}, false
}

// InteractionRoute 返回模型在租约账户与当前通道上的 Interaction 选路
func (l *AccountLease) InteractionRoute(modelID string) InteractionRouting {
	model, ok := l.Model(modelID)
	if !ok {
		return ResolveInteractionRouting(0, false)
	}
	return l.routeFor(interactionRouting(model, GenerationDefaults{}, l.Channel()))
}

// DefinitiveAuthenticationFailure 判断上游是否明确要求重新认证，合并错误中任一子错误满足即返回 true
func DefinitiveAuthenticationFailure(err error) bool {
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		if joined, ok := cur.(interface{ Unwrap() []error }); ok {
			return slices.ContainsFunc(joined.Unwrap(), DefinitiveAuthenticationFailure)
		}
	}
	if errors.Is(err, camoufoxnative.ErrAuthenticationRequired) {
		return true
	}
	var rpcError *RPCError
	return errors.As(err, &rpcError) && !driveAuthorizationMissing(err) &&
		(rpcError.StatusCode == http.StatusUnauthorized || rpcError.Code == 16)
}

// DefinitiveWAARuntimeFailure 判断上游是否明确拒绝当前 WAA 运行态
func DefinitiveWAARuntimeFailure(err error) bool {
	var rpcError *RPCError
	return errors.As(err, &rpcError) && modelBoundRPCMethod(rpcError.Method) &&
		rpcError.StatusCode == http.StatusNotFound && rpcError.Code == 5 &&
		strings.Contains(rpcError.Message, "Ambiguous request for service ''")
}

func modelBoundRPCMethod(method string) bool {
	switch strings.ToLower(strings.TrimSpace(method)) {
	case "generatecontent", "generatevideo", "bidigeneratecontent":
		return true
	default:
		return false
	}
}

// markRetryableFailure 记录可换号的失败：认证失败时确认账户会话，发送前冷却与续签没有完成时账户状态不变，其余失败以收到失败的时刻为检查时刻按额度或 30 秒冷却该账户
func (s *PooledService) markRetryableFailure(ctx context.Context, lease *AccountLease, modelAccessScope string, err error) error {
	accountID := lease.Account().ID
	if DefinitiveAuthenticationFailure(err) {
		return lease.ConfirmAuthenticationFailure(ctx, err)
	}
	if errors.Is(err, ErrAccountCoolingDown) || errors.Is(err, ErrRenewalUnfinished) {
		return nil
	}
	now := time.Now()
	cooldown, ok := QuotaCooldownForError(err, now)
	if !ok {
		cooldown = QuotaCooldown{Until: now.Add(30 * time.Second), Reason: err.Error()}
	}
	if cooldown.SearchOnly {
		modelAccessScope = SearchCooldownScope
	} else if cooldown.Global {
		modelAccessScope = ""
	}
	_, _, markErr := s.pool.MarkQuotaCooldownIfGeneration(accountID, modelAccessScope, lease.ModelAccessGeneration(), now, cooldown)
	return markErr
}

// modelsForLease 以账户会话页面载入时的响应更新权益与模型目录，reload 为 true 时重新载入页面
func (s *PooledService) modelsForLease(ctx context.Context, lease *AccountLease, reload bool) ([]Model, error) {
	account := lease.Account()
	leaseCtx := ContextWithAccountLease(ctx, lease)
	tier, models, err := s.client.loadPageCatalog(leaseCtx, account.ID, reload)
	if err != nil {
		return nil, s.catalogFailure(leaseCtx, lease, err)
	}
	opts := s.requestOptions()
	var hidden map[string]string
	if opts.DiscoverHiddenModels {
		if hidden, err = s.client.DiscoverHiddenModels(leaseCtx, account.ID); err != nil {
			slog.Warn("探测官网隐藏模型失败", "account", account.ID, "error", err)
		}
		models = s.client.accountModels(account.ID)
	}
	if err := s.pool.SetHiddenModels(account.ID, hidden, opts.DiscoverHiddenModels && err == nil); err != nil {
		return nil, err
	}
	buildEnabled := s.pool.BuildEnabled()
	var buildModels []Model
	var buildErr error
	if buildEnabled {
		buildModels, buildErr = s.client.BuildModelsForAccount(leaseCtx, account.ID)
	}
	if err := errors.Join(
		lease.MarkAuthenticationValid(),
		s.pool.ClearPageCooldownIfGeneration(account.ID, lease.ModelAccessGeneration(), lease.CheckedAt()),
	); err != nil {
		return nil, err
	}
	if err := s.pool.SetCatalog(account.ID, tier, models); err != nil {
		return nil, err
	}
	s.pool.SetDefaultModel(account.ID, s.client.modelCatalogDefaultModel(account.ID))
	if buildEnabled && buildErr == nil {
		if err := s.pool.SetBuildCatalog(account.ID, buildModels); err != nil {
			return models, err
		}
	}
	if err := s.pool.SaveCatalogCache(account.ID, s.client.modelCatalogSource(account.ID)); err != nil {
		slog.Warn("账户模型目录缓存保存失败", "account", account.ID, "error", err)
	} else {
		s.client.clearModelCatalogSource(account.ID)
	}
	if buildEnabled && buildErr != nil {
		err := fmt.Errorf("读取 Build 模型目录: %w", buildErr)
		if !errors.Is(buildErr, context.Canceled) {
			s.pool.recordCatalogFailure(account.ID, err)
		}
		return models, err
	}
	return models, nil
}

// catalogFailure 按失败类型更新账户状态：认证失败确认会话，Google 拒绝标为服务受限
// 其余非 context.Canceled 错误记为账户最近一次目录读取失败
func (s *PooledService) catalogFailure(ctx context.Context, lease *AccountLease, err error) error {
	if DefinitiveAuthenticationFailure(err) {
		return errors.Join(err, lease.ConfirmAuthenticationFailure(ctx, err))
	}
	if denial := RestrictionDenial(err); denial != nil {
		return errors.Join(err, s.pool.MarkRestricted(lease.Account().ID, denial))
	}
	if !errors.Is(err, context.Canceled) {
		s.pool.recordCatalogFailure(lease.Account().ID, err)
	}
	return err
}

// CountTokens 占用支持目标模型的账户并发槽位按客户端对话计数
// 仅含系统指令时改以 user 轮计数，再扣除角色 token 还原为系统指令明细
func (s *PooledService) CountTokens(ctx context.Context, request TokenCountRequest) (TokenCount, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if modelID == "" {
		return TokenCount{}, fmt.Errorf("%w: CountTokens model 不能为空", ErrInvalidArgument)
	}
	opts := s.requestOptions()
	request.System = clientSystem(request.System)
	request.Contents = dropUserRejected(request.Contents)
	if opts.YouTubeLinks {
		request.Contents = attachYouTubeLinks(request.Contents, opts.YouTubeLinksAgentic)
	}
	if opts.StripThoughtSignatures {
		request.Contents = stripThoughtSignatures(request.Contents)
	}
	var droppedMedia *assistantMediaCountMap
	request.Contents, droppedMedia = dropUnsupportedAssistantMedia(request.Contents, true)
	if err := validateMediaParts(request.Contents); err != nil {
		return TokenCount{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	systemOnly := len(request.Contents) == 0
	if systemOnly {
		if strings.TrimSpace(SystemText(request.System)) == "" {
			return TokenCount{}, fmt.Errorf("%w: 请求没有系统提示或对话内容", ErrInvalidArgument)
		}
		request.System, request.Contents = nil, []Content{{Role: RoleUser, Parts: []Part{{Text: SystemText(request.System)}}}}
	}
	request.Contents = s.pool.withFileMIME(ctx, request.Contents)
	modelAccessScope := ModelAccessKey("count-tokens", modelID)
	selection := AccountSelection{ModelID: modelID, ModelAccessScope: modelAccessScope, Method: "countTokens"}
	if len(request.Members) > 0 {
		selection = AccountSelection{Method: "countTokens"}
		for _, member := range request.Members {
			selection.Models = append(selection.Models, AccountSelection{ModelID: member, ModelAccessScope: ModelAccessKey("count-tokens", member)})
		}
	}
	count, err := withAccountAttempts(ctx, s, selection, modelAccessScope, func(ctx context.Context, accountID string) (TokenCount, error) {
		if lease, _ := AccountLeaseFromContext(ctx); len(request.Members) > 0 {
			request.Model = lease.ModelID()
		}
		return s.client.CountTokensForAccount(ctx, accountID, request)
	})
	if systemOnly && len(count.Contents) == 1 {
		count = systemOnlyCount(count)
	}
	if err == nil && droppedMedia != nil {
		count.Contents = droppedMedia.restore(count.Contents, count.System != nil)
	}
	return count, err
}

// lostConnectionSwitches 是 withAccountAttempts 因连接断开或续签没有完成换账户的次数上限，与 MAX_ACCOUNT_SWITCHES 的默认值相同
const lostConnectionSwitches = 3

// withAccountAttempts 按 selection 取得账户租约并调用 call，遇可换号失败时切换其他账户重试
// - 成功清除 scope 冷却；认证失败确认会话；账户拒绝标为受限；连接断开与续签没有完成不冷却，换到还没有这样失败过的账户；其余可换号失败写冷却后换号
// - 模型组的冷却范围取租约选中的成员
// - 尝试上限为初始可调度账户数，指定账户或沿用上下文租约时仅试一次
// - 全部候选冷却且超出排队上限时返回 AllCoolingError
func withAccountAttempts[T any](ctx context.Context, s *PooledService, selection AccountSelection, scope string, call func(context.Context, string) (T, error)) (T, error) {
	_, leased := AccountLeaseFromContext(ctx)
	limit := accountAttemptLimit(s.pool, leased || selection.AccountID != "")
	var result T
	var requestErr error
	var lost []string
	for attempt := 0; attempt < limit; attempt++ {
		lease, owned, err := acquireQueuedLease(ctx, s.pool, selection)
		if err != nil {
			if requestErr != nil && errors.Is(err, ErrNoEligibleAccount) {
				return result, requestErr
			}
			return result, err
		}
		accountID := lease.Account().ID
		result, requestErr = call(ContextWithAccountLease(ctx, lease), accountID)
		for _, member := range selection.Models {
			if member.ModelID == lease.ModelID() {
				scope = member.ModelAccessScope
			}
		}
		cooldownScope := lease.CooldownScope(scope)
		retryable := retryableAccountError(requestErr)
		var stateErr error
		if requestErr == nil {
			stateErr = errors.Join(
				lease.MarkAuthenticationValid(),
				s.pool.ClearCooldownIfGeneration(accountID, cooldownScope, lease.ModelAccessGeneration(), lease.CheckedAt()),
			)
		} else if DefinitiveAuthenticationFailure(requestErr) {
			stateErr = lease.ConfirmAuthenticationFailure(ctx, requestErr)
		} else if denial := RestrictionDenial(requestErr); denial != nil {
			stateErr = s.pool.MarkRestricted(accountID, denial)
		} else if retryable && !errors.Is(requestErr, ErrRenewalUnfinished) {
			stateErr = s.markRetryableFailure(ctx, lease, cooldownScope, requestErr)
		} else if retryable = ctx.Err() == nil && (retryable || connectionLost(requestErr)) && len(lost) < lostConnectionSwitches; retryable {
			lost = append(lost, accountID)
			selection.AllowedAccountIDs = slices.DeleteFunc(s.pool.EnabledAccounts(), func(id string) bool { return slices.Contains(lost, id) })
		}
		var releaseErr error
		if owned {
			releaseErr = lease.Release()
		}
		if requestErr == nil || !retryable || !owned {
			return result, errors.Join(requestErr, stateErr, releaseErr)
		}
		requestErr = errors.Join(requestErr, stateErr, releaseErr)
		if stateErr != nil || releaseErr != nil {
			return result, requestErr
		}
	}
	return result, requestErr
}

// systemOnlyCount 把只有系统指令的请求以 user 轮计数的结果还原为系统指令明细，与系统指令一样不计角色 token
func systemOnlyCount(count TokenCount) TokenCount {
	role := count.Contents[0].RoleTokens
	count.InputTokens -= role
	count.PromptTokensDetails = subtractTextTokens(count.PromptTokensDetails, role)
	count.System, count.Contents = &ContentTokens{PartTokens: count.Contents[0].PartTokens}, nil
	return count
}

// ValidateGenerateRequest 在选择账户前校验与上游通道无关的生成参数
func (s *PooledService) ValidateGenerateRequest(request GenerateRequest) error {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if modelID == "" {
		return fmt.Errorf("%w: GenerateContent model 不能为空", ErrInvalidArgument)
	}
	opts := s.requestOptions()
	request.System, request.Contents = normalizeTurns(request.System, request.Contents, shouldRewriteAssistantTail(modelID, opts.ContinuationRewrite), opts.ContinuationPrompt)
	if len(request.Contents) == 0 {
		return fmt.Errorf("%w: 请求没有系统提示或对话内容", ErrInvalidArgument)
	}
	request, _, err := prepareToolRequest(request, false)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	return s.client.validateGenerateRequest(request)
}

// generateTurns 返回 Generate 发往上游前改写的系统指令与对话轮
func (s *PooledService) generateTurns(request GenerateRequest) ([]string, []Content) {
	return s.generateTurnsWith(request, s.requestOptions())
}

// generateTurnsWith 按指定选项快照改写系统指令与对话轮
func (s *PooledService) generateTurnsWith(request GenerateRequest, opts RequestOptions) ([]string, []Content) {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	system, contents := normalizeTurns(request.System, request.Contents, shouldRewriteAssistantTail(modelID, opts.ContinuationRewrite), opts.ContinuationPrompt)
	if opts.YouTubeLinks {
		contents = attachYouTubeLinks(contents, opts.YouTubeLinksAgentic)
	}
	if opts.StripThoughtSignatures {
		contents = stripThoughtSignatures(contents)
	}
	return system, contents
}

// Generate 占用支持目标模型的账户并发槽位生成事件流，事件流结束或取消时释放租约
func (s *PooledService) Generate(ctx context.Context, request GenerateRequest) (<-chan Event, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if modelID == "" {
		return nil, fmt.Errorf("%w: GenerateContent model 不能为空", ErrInvalidArgument)
	}
	opts := s.requestOptions()
	request.System, request.Contents = s.generateTurnsWith(request, opts)
	if len(request.Contents) == 0 {
		return nil, fmt.Errorf("%w: 请求没有系统提示或对话内容", ErrInvalidArgument)
	}
	request.restoreModelTurns = !opts.StripThoughtSignatures
	request.continuationStep = opts.ContinuationStep
	resourceID, err := s.pool.ResourceIDForContents(ctx, request.Contents)
	if err != nil {
		return nil, err
	}
	request.Contents = s.pool.withFileMIME(ctx, request.Contents)
	selection := AccountSelection{
		ModelID:    modelID,
		Method:     "generateContent",
		AccountID:  strings.TrimSpace(request.AccountID),
		ResourceID: resourceID,
	}
	if RequestNeedsBuild(request) || request.Unary && opts.BuildNativeNonstream {
		selection.PreferredChannel = ChannelBuild
	}
	pinned := selection.AccountID != "" || selection.ResourceID != ""
	if _, ok := AccountLeaseFromContext(ctx); ok {
		pinned = true
	}
	var requestErr error
	for attempt := 0; attempt < accountAttemptLimit(s.pool, pinned); attempt++ {
		lease, owned, err := resolveAccountLease(ctx, s.pool, selection)
		if err != nil {
			if requestErr != nil && errors.Is(err, ErrNoEligibleAccount) {
				return nil, requestErr
			}
			return nil, err
		}
		accountID := lease.Account().ID
		request.AccountID = accountID
		events, err := s.client.Generate(ContextWithAccountLease(ctx, lease), request)
		if err == nil {
			if !owned {
				return events, nil
			}
			forwarded := make(chan Event, 8)
			go forwardEventsWithLease(ctx, events, forwarded, lease, s.pool, modelID)
			return forwarded, nil
		}
		requestErr = err
		retryable := retryableAccountError(err)
		var stateErr error
		if owned && retryable {
			stateErr = s.markRetryableFailure(ctx, lease, lease.CooldownScope(modelID), err)
		}
		if owned {
			requestErr = errors.Join(requestErr, stateErr, lease.Release())
		}
		if !retryable || !owned || stateErr != nil {
			return nil, requestErr
		}
	}
	return nil, requestErr
}

func accountAttemptLimit(pool *AccountPool, pinned bool) int {
	if pinned {
		return 1
	}
	eligible := 0
	for _, status := range pool.Status() {
		if status.Enabled && (status.State == AccountReady || status.State == AccountBusy) {
			eligible++
		}
	}
	return max(eligible, 1)
}

// BrowserNetworkError 是 Camoufox 页面中的请求因连接断开失败的错误文字
const BrowserNetworkError = "NetworkError when attempting to fetch resource"

// connectionLost 表示请求因连接断开失败：没有收到响应头，或生成流在完成帧之前读取出错
func connectionLost(err error) bool {
	var interrupted *StreamInterruptedError
	if errors.As(err, &interrupted) {
		return !errors.Is(err, errMissingFinishFrame)
	}
	var transport *url.Error
	return errors.As(err, &transport) || strings.Contains(err.Error(), BrowserNetworkError)
}

func retryableAccountError(err error) bool {
	if driveAuthorizationMissing(err) {
		return false
	}
	if errors.Is(err, ErrAccountCoolingDown) || errors.Is(err, ErrRenewalUnfinished) {
		return true
	}
	var readError *ResponseReadError
	if errors.As(err, &readError) {
		return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
	}
	var rpcError *RPCError
	if !errors.As(err, &rpcError) {
		return false
	}
	return rpcError.StatusCode == http.StatusUnauthorized || rpcError.StatusCode == http.StatusForbidden ||
		rpcError.StatusCode == http.StatusTooManyRequests || rpcError.StatusCode >= http.StatusInternalServerError
}

// forwardEventsWithLease 转发事件并在结束或取消时释放账户租约
func forwardEventsWithLease(
	ctx context.Context,
	source <-chan Event,
	destination chan<- Event,
	lease *AccountLease,
	pool *AccountPool,
	modelID string,
) {
	defer close(destination)
	defer func() {
		if err := lease.Release(); err != nil {
			select {
			case destination <- Event{Kind: EventError, Err: err}:
			case <-ctx.Done():
			}
		}
	}()
	terminal := false
	accountID := lease.Account().ID
	accessGeneration := lease.ModelAccessGeneration()
	checkedAt := lease.CheckedAt()
	for {
		var event Event
		select {
		case next, ok := <-source:
			if !ok {
				return
			}
			event = next
		case <-ctx.Done():
			return
		}
		if terminal {
			continue
		}
		if event.Kind == EventError {
			terminal = true
			if DefinitiveAuthenticationFailure(event.Err) {
				if err := lease.ConfirmAuthenticationFailure(ctx, event.Err); err != nil {
					event.Err = errors.Join(event.Err, err)
				}
			} else if cooldown, ok := QuotaCooldownForError(event.Err, time.Now()); ok {
				scope := lease.CooldownScope(modelID)
				if cooldown.SearchOnly {
					scope = SearchCooldownScope
				} else if cooldown.Global {
					scope = ""
				}
				if _, _, err := pool.MarkQuotaCooldownIfGeneration(accountID, scope, accessGeneration, time.Now(), cooldown); err != nil {
					event.Err = errors.Join(event.Err, err)
				}
			}
		}
		select {
		case destination <- event:
		case <-ctx.Done():
			return
		}
		if event.Kind == EventFinish {
			terminal = true
			if err := lease.MarkAuthenticationValid(); err != nil {
				slog.Error("账户认证状态保存失败", "account", accountID, "error", err)
			}
			go func() {
				if _, err := pool.MarkModelAccessVerifiedIfGeneration(
					accountID, lease.CooldownScope(modelID), accessGeneration, checkedAt,
				); err != nil {
					slog.Error("账户模型资格保存失败", "account", accountID, "model", modelID, "error", err)
				}
			}()
		}
	}
}

// mergeModels 依次合并多个目录，同一 ID 的模型合并方法、能力与选项，顺序按各目录的上游顺序，每个模型只复制一次
func mergeModels(lists ...[]Model) []Model {
	merged := make(map[string]Model)
	for _, models := range lists {
		for _, model := range models {
			current, exists := merged[model.ID]
			if !exists {
				merged[model.ID] = cloneModel(model)
				continue
			}
			current.Methods = unionOrdered(current.Methods, model.Methods)
			if current.Name == "" {
				current.Name = model.Name
			}
			if current.Description == "" {
				current.Description = model.Description
			}
			current.InputTokenLimit = minimumPositive(current.InputTokenLimit, model.InputTokenLimit)
			current.OutputTokenLimit = minimumPositive(current.OutputTokenLimit, model.OutputTokenLimit)
			if current.Capabilities == nil && len(model.Capabilities) > 0 {
				current.Capabilities = make(map[string]bool, len(model.Capabilities))
			}
			for name, enabled := range model.Capabilities {
				current.Capabilities[name] = current.Capabilities[name] || enabled
			}
			if current.CapabilityOptions == nil && len(model.CapabilityOptions) > 0 {
				current.CapabilityOptions = make(map[string][]string, len(model.CapabilityOptions))
			}
			for name, values := range model.CapabilityOptions {
				current.CapabilityOptions[name] = unionOrdered(current.CapabilityOptions[name], values)
			}
			if len(current.VoiceDetails) == 0 {
				current.VoiceDetails = model.VoiceDetails
			}
			if current.DefaultVoice == "" {
				current.DefaultVoice = model.DefaultVoice
			}
			if len(current.Languages) == 0 {
				current.Languages = model.Languages
			}
			current.AccessModes = unionInt64(current.AccessModes, model.AccessModes)
			current.Paid = current.Paid || model.Paid
			merged[model.ID] = current
		}
	}
	result := make([]Model, 0, len(merged))
	for _, id := range upstreamModelOrder(lists...) {
		model := merged[id]
		model.Methods = unionOrdered(nil, model.Methods)
		result = append(result, model)
	}
	return result
}

// upstreamModelOrder 按各目录的上游顺序合并模型 ID
func upstreamModelOrder(lists ...[]Model) []string {
	var order []string
	for _, models := range lists {
		previous := len(order) - 1
		if index := slices.IndexFunc(models, func(model Model) bool { return slices.Contains(order, model.ID) }); index >= 0 {
			previous = slices.Index(order, models[index].ID) - 1
		}
		for _, model := range models {
			if index := slices.Index(order, model.ID); index >= 0 {
				previous = index
				continue
			}
			previous++
			order = slices.Insert(order, previous, model.ID)
		}
	}
	return order
}

func unionInt64(left []int64, right []int64) []int64 {
	values := make(map[int64]struct{}, len(left)+len(right))
	for _, value := range left {
		values[value] = struct{}{}
	}
	for _, value := range right {
		values[value] = struct{}{}
	}
	result := make([]int64, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Slice(result, func(left int, right int) bool { return result[left] < result[right] })
	return result
}

// unionOrdered 按首次出现的顺序合并两组取值并去重
func unionOrdered(left []string, right []string) []string {
	result := left
	for _, value := range right {
		if !slices.Contains(result, value) {
			if len(result) == len(left) {
				result = slices.Clone(left)
			}
			result = append(result, value)
		}
	}
	return result
}

func minimumPositive(left int64, right int64) int64 {
	if left <= 0 {
		return right
	}
	if right <= 0 || left < right {
		return left
	}
	return right
}
