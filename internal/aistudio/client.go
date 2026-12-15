package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

const (
	// MakerSuiteRPCBase 是 AI Studio RPC 根地址
	MakerSuiteRPCBase = "https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/"
	// appletControlRPCBase 是 Build 应用文件系统 RPC 根地址
	appletControlRPCBase = "https://alkalimakersuite-pa.clients6.google.com/$rpc/google.alkali.boq.makersuite.makersuiteappletcontrol.proto.MakersuiteAppletControlService/"
	// appletAuthRPCBase 是 Build 应用开发环境认证 RPC 根地址
	appletAuthRPCBase = "https://alkalimakersuiteapplets.pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.applets.AppletAuthService/"
	// JSONProtobufContentType 是 MakerSuite 使用的数组协议媒体类型
	JSONProtobufContentType = "application/json+protobuf"
)

// RPCRequest 描述交给认证传输层的单次 MakerSuite 请求
type RPCRequest struct {
	Method    string
	URL       string
	AccountID string
	RequestID string
	Header    http.Header
	Body      []byte
	BodyParts [][]byte
	// ProofAt 是 Body 中 WAA proof 占位 null 的起始字节偏移
	// BodyParts 非空时改为由 ProofPart 指定占位段下标（未分段时为 -1）
	ProofAt   int
	ProofPart int
	Streaming bool
	// Meta 保存编码阶段提取的 GenerateContent 轻量元数据，供运行时直接读取
	Meta *GenerateBodyMeta
}

// RPCResponse 描述认证传输层返回的响应头和实时正文，Proof 为受保护请求写入的 WAA proof
type RPCResponse struct {
	StatusCode int
	Header     http.Header
	Body       io.ReadCloser
	Proof      string
	finishCall func(error)
}

// finish 以本次读取或解码结果结算上游调用终态，幂等
func (r *RPCResponse) finish(err error) {
	if r != nil && r.finishCall != nil {
		r.finishCall(err)
	}
}

// countedUpstreamMethod 判断 RPC 方法属于消耗生成额度的上游模型调用
func countedUpstreamMethod(method string) bool {
	switch method {
	case "GenerateContent", "GenerateImage", "CreateDecision",
		buildProxyStreamedMethod, buildProxyUnaryMethod,
		"CreateInteractionStream", "CreateInteraction",
		assistantStreamMethod, assistantOfflineMethod:
		return true
	default:
		return false
	}
}

// settleUpstreamCall 把一次实际发往上游调用的终态与是否 429 写入结算函数
func settleUpstreamCall(settle func(state string, rateLimited bool), err error) {
	if settle == nil {
		return
	}
	if err == nil || errors.Is(err, errStopSequenceMatched) {
		settle("completed", false)
		return
	}
	if errors.Is(err, context.Canceled) {
		settle("cancelled", false)
		return
	}
	var rpcErr *RPCError
	settle("failed", errors.As(err, &rpcErr) && rpcErr.StatusCode == http.StatusTooManyRequests)
}

// RPCTransport 负责认证、账户租约、Cookie 写回和真实网络发送
type RPCTransport interface {
	Do(context.Context, RPCRequest) (*RPCResponse, error)
}

// ProtectedTransport 原子完成 fresh WAA proof、field 5 写入和同 context 发送
type ProtectedTransport interface {
	DoProtected(context.Context, GenerateRequest, RPCRequest) (*RPCResponse, error)
}

// RequestContext 保存账户运行时提供的协议上下文
type RequestContext struct {
	Timezone string
}

// RequestContextProvider 按账户返回当前协议上下文
type RequestContextProvider interface {
	RequestContext(context.Context, string) (RequestContext, error)
}

// ClientOptions 定义协议客户端的窄依赖
type ClientOptions struct {
	Transport       RPCTransport
	Protected       ProtectedTransport
	ContextProvider RequestContextProvider
	Pages           PageCatalogProvider
	Static          StaticFetcher
}

// Client 实现 AI Studio 私有协议核心，可跨 goroutine 并发使用
// 锁归属（各锁彼此独立、不嵌套）：
// - catalogMu：catalogs；tierMu：tiers；termsMu：termsAccepted、disclaimers
// - frontendMu：frontend；driveCacheMu：Drive 缓存与在途去重表；inlineUploadMu：inlineUploads
type Client struct {
	transport       RPCTransport
	protected       ProtectedTransport
	contextProvider RequestContextProvider
	pages           PageCatalogProvider
	static          StaticFetcher
	catalogMu       sync.RWMutex
	catalogs        map[string]modelCatalog
	tierMu          sync.RWMutex
	tiers           map[string]BenefitTier
	termsMu         sync.Mutex
	termsAccepted   map[string]struct{}
	disclaimers     map[string]struct{}
	turns           *modelTurnHistory
	assistants      *assistantAppletCache
	frontendMu      sync.Mutex
	// frontend 是按地址解析过的官网前端主程序推荐模型
	frontend map[string]frontendModels
	// driveCacheMu 保护账户级 Drive access token 与应用文件夹缓存及在途去重表
	driveCacheMu      sync.Mutex
	driveTokens       map[string]cachedDriveValue
	appFolders        map[string]cachedDriveValue
	driveTokenFlights map[string]*cancellableFlight[string]
	appFolderFlights  map[string]*cancellableFlight[string]
	// inlineUploadMu 保护同账户同新附件的在途上传去重表
	inlineUploadMu sync.Mutex
	inlineUploads  map[inlineUploadFlightKey]*cancellableFlight[FileRef]
}

// cachedDriveValue 保存按账户与认证代次缓存的 Drive 令牌或应用文件夹 ID
type cachedDriveValue struct {
	value   string
	account *Account
	authGen uint64
	at      time.Time
}

// cancellableFlight 合并同键并发请求，所有等待方取消后立即中止底层调用
// waiters 由所在表的互斥锁保护，Drive 令牌与应用文件夹表为 Client.driveCacheMu，内联附件表为 Client.inlineUploadMu
type cancellableFlight[V any] struct {
	waiters int
	cancel  context.CancelFunc
	done    chan struct{}
	value   V
	err     error
}

// inlineUploadFlightKey 标识同账户下同一个待上传内联附件
type inlineUploadFlightKey struct {
	accountID string
	key       inlineMediaKey
}

// NewClient 初始化协议客户端并分配按账户隔离的目录、权益、Drive 与上传去重缓存
func NewClient(options ClientOptions) *Client {
	return &Client{
		transport:       options.Transport,
		protected:       options.Protected,
		contextProvider: options.ContextProvider,
		pages:           options.Pages,
		static:          options.Static,
		catalogs:        make(map[string]modelCatalog),
		tiers:           make(map[string]BenefitTier),
		termsAccepted:   make(map[string]struct{}),
		disclaimers:     make(map[string]struct{}),
		turns:           newModelTurnHistory(),
		assistants:      newAssistantAppletCache(),
		frontend:        make(map[string]frontendModels),
		driveTokens:     make(map[string]cachedDriveValue),
		appFolders:      make(map[string]cachedDriveValue),
		inlineUploads:   make(map[inlineUploadFlightKey]*cancellableFlight[FileRef]),
	}
}

// accountDriveInvalidator 清理传输层上按账户缓存的 Drive discovery 与指纹状态
type accountDriveInvalidator interface {
	InvalidateAccountDrive(string)
}

// InvalidateDriveCache 清除账户缓存的 Drive access token、应用文件夹 ID 及传输层 Drive 状态
func (c *Client) InvalidateDriveCache(accountID string) {
	c.driveCacheMu.Lock()
	delete(c.driveTokens, accountID)
	delete(c.appFolders, accountID)
	c.driveCacheMu.Unlock()
	if invalidator, ok := c.transport.(accountDriveInvalidator); ok {
		invalidator.InvalidateAccountDrive(accountID)
	}
	if invalidator, ok := c.static.(accountDriveInvalidator); ok {
		invalidator.InvalidateAccountDrive(accountID)
	}
}

// RPCError 保存上游状态和协议错误码
type RPCError struct {
	Method     string
	StatusCode int
	Code       int64
	Message    string
	Metadata   map[string]string
	RetryDelay time.Duration
	// PerUserQuota 表示写代码助手步骤失败带每用户额度标记
	PerUserQuota bool
}

// ContextOverflow 返回错误是否为上游报告的输入 token 超过模型上限
func (e *RPCError) ContextOverflow() bool {
	return e.StatusCode == http.StatusBadRequest && strings.Contains(e.Message, "input token count exceeds the maximum number of tokens allowed")
}

// accessDenial 将上游拒绝错误映射为官网对应的 AccessDenial，未匹配时返回 nil
// 识别 403/code 7 的账号拒绝消息，以及 400/code 9 的出口地区不支持错误
func (e *RPCError) accessDenial() *camoufoxnative.AccessDenial {
	if e.StatusCode == http.StatusBadRequest && e.Code == 9 && e.Message == "User location is not supported for the API use." {
		return &camoufoxnative.AccessDenial{Err: camoufoxnative.ErrRegionNotSupported, URL: camoufoxnative.AvailableRegionsURL}
	}
	if e.StatusCode != http.StatusForbidden || e.Code != 7 {
		return nil
	}
	return camoufoxnative.DenialForMessage(e.Message)
}

func (e *RPCError) Error() string {
	if denial := e.accessDenial(); denial != nil {
		return fmt.Sprintf("AI Studio %s 返回 HTTP %d、协议错误码 %d: %s（%v）", e.Method, e.StatusCode, e.Code, e.Message, denial)
	}
	if e.Code != 0 {
		return fmt.Sprintf("AI Studio %s 返回 HTTP %d、协议错误码 %d: %s", e.Method, e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("AI Studio %s 返回 HTTP %d: %s", e.Method, e.StatusCode, e.Message)
}

// StatusError 以 gRPC 状态名代替 HTTP 状态码写出 401 或 403 的上游方法、协议错误码与原因
func (e *RPCError) StatusError() string {
	status := "PERMISSION_DENIED"
	if e.StatusCode == http.StatusUnauthorized {
		status = "UNAUTHENTICATED"
	}
	if e.Code != 0 {
		return fmt.Sprintf("AI Studio %s 返回 %s、协议错误码 %d: %s", e.Method, status, e.Code, e.Message)
	}
	return fmt.Sprintf("AI Studio %s 返回 %s: %s", e.Method, status, e.Message)
}

// Unwrap 把官网会跳转拒绝页的错误映射为对应的 camoufoxnative.AccessDenial
func (e *RPCError) Unwrap() error {
	if denial := e.accessDenial(); denial != nil {
		return denial
	}
	return nil
}

// HTTPStatus 返回上游 HTTP 状态，上游以 400 报告出口地区不受支持时与页面载入阶段的地区拒绝同为 403
func (e *RPCError) HTTPStatus() int {
	if e.StatusCode == http.StatusBadRequest && e.accessDenial() != nil {
		return http.StatusForbidden
	}
	return e.StatusCode
}

// RetryAt 返回上游给出的可重试时刻，没有重试时长时返回零值
func (e *RPCError) RetryAt(now time.Time) time.Time {
	if e.RetryDelay <= 0 {
		return time.Time{}
	}
	return now.Add(e.RetryDelay)
}

func (c *Client) do(ctx context.Context, method string, accountID string, requestID string, body []byte, streaming bool) (*RPCResponse, error) {
	return c.send(ctx, newRPCRequest(method, accountID, requestID, body, streaming))
}

// send 附加账户权益头后经普通传输发送 RPC，并校验响应状态与 Content-Type
func (c *Client) send(ctx context.Context, rpc RPCRequest) (*RPCResponse, error) {
	c.applyBenefitTier(rpc.Method, rpc.AccountID, rpc.Header)
	response, err := c.transport.Do(ctx, rpc)
	if err != nil {
		return nil, fmt.Errorf("发送 AI Studio %s: %w", rpc.Method, err)
	}
	return validateRPCResponse(ctx, rpc.Method, response)
}

func (c *Client) doProtected(ctx context.Context, request GenerateRequest, body []byte, proofAt int) (*RPCResponse, error) {
	return c.doProtectedParts(ctx, request, body, proofAt, nil, -1, nil)
}

func (c *Client) doProtectedParts(ctx context.Context, request GenerateRequest, body []byte, proofAt int, parts [][]byte, proofPart int, meta *GenerateBodyMeta) (*RPCResponse, error) {
	rpc := newRPCRequest("GenerateContent", request.AccountID, request.ID, body, true)
	rpc.ProofAt = proofAt
	rpc.BodyParts = parts
	rpc.ProofPart = proofPart
	rpc.Meta = meta
	c.applyBenefitTier(rpc.Method, request.AccountID, rpc.Header)
	response, err := c.protected.DoProtected(ctx, request, rpc)
	if err != nil {
		return nil, fmt.Errorf("发送 AI Studio GenerateContent: %w", err)
	}
	return validateRPCResponse(ctx, "GenerateContent", response)
}

func newRPCRequest(method string, accountID string, requestID string, body []byte, streaming bool) RPCRequest {
	return RPCRequest{
		Method:    method,
		URL:       MakerSuiteRPCBase + method,
		AccountID: accountID,
		RequestID: requestID,
		Header: http.Header{
			"Content-Type": []string{JSONProtobufContentType},
		},
		Body:      body,
		Streaming: streaming,
	}
}

// ResponseReadError 表示收到上游非 200 响应头后读取错误响应体失败
type ResponseReadError struct {
	Err error
}

func (e *ResponseReadError) Error() string {
	return e.Err.Error()
}

func (e *ResponseReadError) Unwrap() error {
	return e.Err
}

// contextResponseBody 将响应体绑定到 ctx，ctx 取消时幂等关闭底层响应体并在读取失败时返回 ctx 错误
type contextResponseBody struct {
	body      io.ReadCloser
	ctx       context.Context
	stop      func() bool
	closeOnce sync.Once
	closeErr  error
}

// bindResponseBody 包装 body，使 ctx 取消时自动关闭底层响应体并唤醒阻塞读取
func bindResponseBody(ctx context.Context, body io.ReadCloser) io.ReadCloser {
	wrapped := &contextResponseBody{body: body, ctx: ctx}
	wrapped.stop = context.AfterFunc(ctx, func() {
		_ = wrapped.closeBody()
	})
	return wrapped
}

func (b *contextResponseBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if err == io.EOF {
		b.stop()
	} else if err != nil && b.ctx.Err() != nil {
		return n, b.ctx.Err()
	}
	return n, err
}

func (b *contextResponseBody) Close() error {
	b.stop()
	return b.closeBody()
}

func (b *contextResponseBody) closeBody() error {
	b.closeOnce.Do(func() {
		b.closeErr = b.body.Close()
	})
	return b.closeErr
}

// validateRPCResponse 校验上游 RPC 状态与 Content-Type，并将响应体绑定到 ctx 取消生命周期
func validateRPCResponse(ctx context.Context, method string, response *RPCResponse) (*RPCResponse, error) {
	if response.StatusCode != http.StatusOK {
		body := bindResponseBody(ctx, response.Body)
		defer body.Close()
		raw, readErr := io.ReadAll(body)
		if readErr != nil {
			return nil, &ResponseReadError{Err: fmt.Errorf("读取 AI Studio %s 错误响应: %w", method, readErr)}
		}
		rpcError := DecodeRPCError(method, response.StatusCode, raw)
		if rpcError.RetryDelay <= 0 {
			value := strings.TrimSpace(response.Header.Get("Retry-After"))
			if delay, err := time.ParseDuration(value + "s"); err == nil && delay > 0 {
				rpcError.RetryDelay = delay
			} else if until, err := http.ParseTime(value); err == nil {
				rpcError.RetryDelay = max(0, time.Until(until))
			}
		}
		return nil, rpcError
	}
	contentType := response.Header.Get("Content-Type")
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || !strings.EqualFold(mediaType, JSONProtobufContentType) {
		err = fmt.Errorf("AI Studio %s 返回未识别的 Content-Type %q", method, contentType)
		response.finish(err)
		response.Body.Close()
		return nil, err
	}
	response.Body = bindResponseBody(ctx, response.Body)
	return response, nil
}

// DecodeRPCError 解析独立状态 [code, msg, details] 与流式封装 [null, [...]] 中的上游错误
// 优先取 RetryInfo 重试时长，缺失时解析消息中的 retry in；见 docs/protocol.md「Finish 与错误」
func DecodeRPCError(method string, statusCode int, raw []byte) *RPCError {
	rpcError := &RPCError{
		Method:     method,
		StatusCode: statusCode,
		Message:    http.StatusText(statusCode),
	}
	value, err := decodeJSONValue(raw)
	if err != nil {
		return rpcError
	}
	root, err := rawArray(value, "$", value)
	if err != nil || len(root) < 2 || isJSONNull(root[1]) {
		return rpcError
	}
	provider, providerPath := root, "$"
	if bytes.HasPrefix(bytes.TrimSpace(root[1]), []byte("[")) {
		provider, err = rawArray(root[1], "$[1]", value)
		if err != nil || len(provider) < 2 {
			return rpcError
		}
		providerPath = "$[1]"
	}
	if code, err := rawInt64(provider[0], providerPath+"[0]", value); err == nil {
		rpcError.Code = code
	}
	if message, err := rawString(provider[1], providerPath+"[1]", value); err == nil && message != "" {
		rpcError.Message = message
	}
	if len(provider) > 2 && !isJSONNull(provider[2]) {
		decodeRPCErrorMetadata(rpcError, provider[2])
	}
	if rpcError.RetryDelay <= 0 {
		rpcError.RetryDelay = messageRetryDelay(rpcError.Message)
	}
	return rpcError
}

// messageRetryDelay 读取错误消息中 retry in 之后的等待时长
func messageRetryDelay(message string) time.Duration {
	_, rest, _ := strings.Cut(strings.ToLower(message), "retry in ")
	value, _, _ := strings.Cut(rest, " ")
	delay, _ := time.ParseDuration(strings.TrimRight(value, "."))
	return delay
}

// decodeRPCErrorMetadata 从状态 details 数组解析 RetryInfo 重试时长与 ErrorInfo 元数据键值对
func decodeRPCErrorMetadata(rpcError *RPCError, raw json.RawMessage) {
	var details [][]json.RawMessage
	if err := json.Unmarshal(raw, &details); err != nil {
		return
	}
	for _, detail := range details {
		if len(detail) < 2 {
			continue
		}
		var typeURL string
		if err := json.Unmarshal(detail[0], &typeURL); err != nil {
			continue
		}
		if typeURL == "type.googleapis.com/google.rpc.RetryInfo" {
			var info []json.RawMessage
			if json.Unmarshal(detail[1], &info) == nil && len(info) > 0 {
				rpcError.RetryDelay = max(rpcError.RetryDelay, decodeRPCRetryDuration(info[0]))
			}
			continue
		}
		if typeURL != "type.googleapis.com/google.rpc.ErrorInfo" {
			continue
		}
		var info []json.RawMessage
		if err := json.Unmarshal(detail[1], &info); err != nil || len(info) < 3 {
			continue
		}
		var metadata [][]string
		if err := json.Unmarshal(info[2], &metadata); err != nil {
			continue
		}
		for _, pair := range metadata {
			if len(pair) < 2 || pair[0] == "" {
				continue
			}
			if rpcError.Metadata == nil {
				rpcError.Metadata = make(map[string]string)
			}
			rpcError.Metadata[pair[0]] = pair[1]
		}
	}
}

// decodeRPCRetryDuration 读取 RetryInfo 中的秒与纳秒
func decodeRPCRetryDuration(raw json.RawMessage) time.Duration {
	var fields []json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) == 0 {
		return 0
	}
	var seconds json.Number
	if json.Unmarshal(fields[0], &seconds) != nil {
		return 0
	}
	delay, err := time.ParseDuration(seconds.String() + "s")
	if err != nil || delay < 0 {
		return 0
	}
	if len(fields) > 1 && !isJSONNull(fields[1]) {
		var nanos int64
		if json.Unmarshal(fields[1], &nanos) != nil || nanos < 0 || nanos >= int64(time.Second) {
			return 0
		}
		delay += time.Duration(nanos)
	}
	return delay
}
