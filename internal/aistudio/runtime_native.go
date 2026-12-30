package aistudio

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
)

// NativeWorker 将单个账户的 Camoufox 或 SpiderMonkey WAA runtime 适配为受保护请求 preparer
// 锁归属：reloadMu 串行化 Reload；operationMu 串行化主页面界面操作与关闭；openingMu 串行化后台新开页
// tabsMu 保护 tabs、onPage、openErr、tabsChanged 及各 pageTab 字段，spare 的写入也由它保护、读取无锁；runtimeMu 保护 runtime
// stateMu 保护 state；锁序：reloadMu -> operationMu -> openingMu -> tabsMu
// tabsMu 之下可按需获取 runtimeMu、stateMu、lease.operation 或 lease.pool.mu
type NativeWorker struct {
	accountID string
	runtimeMu sync.RWMutex
	runtime   workerRuntime
	// camoufox 指向 Camoufox 后端 Worker，供无锁读取可用标签页数
	camoufox    *camoufoxnative.Worker
	reloadMu    sync.Mutex
	operationMu sync.Mutex
	stateMu     sync.RWMutex
	state       WorkerState
	// tabsMu 保护 tabs（首项为主页面，其余为并发按需新开页与待租约归还的退役页）及 onPage
	tabsMu sync.Mutex
	tabs   []*pageTab
	// onPage 保存等待页面就绪的租约回调，租约取得页面时执行并移除，租约归还时清理
	onPage map[*AccountLease][]func(context.Context, workerRuntime)
	// readyPages 是 SpiderMonkey 后端当前未退役的可用页面数（0 表示仅主页面，-1 表示已关闭），供选号路径无锁读取
	readyPages atomic.Int32
	// openingMu 串行化后台新开页；openErr 与 tabsChanged（页面状态变化广播）由 tabsMu 保护，spare 的写入由 tabsMu 保护、读取无锁
	openingMu   sync.Mutex
	spare       atomic.Bool
	openErr     error
	tabsChanged chan struct{}
}

// ErrProtectedTransport 表示 SpiderMonkey 后端受保护请求在出口连接上失败，VM 与页面状态不受影响
var ErrProtectedTransport = errors.New("受保护请求网络错误")

var _ ProtectedPreparer = (*NativeWorker)(nil)
var _ ProtocolHeaderProvider = (*NativeWorker)(nil)

// camoufoxRuntime 是 Camoufox 后端的 workerRuntime，重新载入在同一浏览器中进行
type camoufoxRuntime struct {
	*camoufoxnative.Worker
}

// Reload 在新标签页中按官网冷启动重新载入页面，载入成功后切换过去并关闭空闲原标签页，原标签页有进行中的请求时在其请求结束后关闭；返回同一 runtime
func (runtime camoufoxRuntime) Reload(ctx context.Context) (workerRuntime, error) {
	return runtime, runtime.Worker.Reload(ctx)
}

// PageModel 返回 Camoufox 当前页面选中的模型短名（不含 models/ 前缀）
func (runtime camoufoxRuntime) PageModel() string {
	return runtime.Worker.State().PageModel
}

// SendProtected 在页面中以 fetch 发出写入 proof 后的完整正文
func (runtime camoufoxRuntime) SendProtected(ctx context.Context, rawURL string, headers http.Header, body protectedBody) (*camoufoxnative.ProtectedResponse, error) {
	return runtime.Worker.SendProtected(ctx, rawURL, headers, body.Bytes())
}

// MergeSetCookieHeaders 把账户在页面之外取得的响应 Cookie 写入浏览器
func (runtime camoufoxRuntime) MergeSetCookieHeaders(ctx context.Context, headers []string, requestURL string) error {
	var state StorageState
	if err := state.MergeSetCookieHeaders(headers, requestURL, time.Now()); err != nil {
		return err
	}
	encoded, err := json.Marshal(state.Cookies)
	if err != nil {
		return err
	}
	return runtime.Worker.SetCookies(ctx, encoded)
}

// acceptedTerms 照官网 AcceptTerms 成功后改写页面目录中的日志上下文
func (runtime camoufoxRuntime) acceptedTerms() {
	if body := acceptedLoggingContext(runtime.PageCatalog().Logging); body != nil {
		runtime.SetLoggingContext(body)
	}
}

// ProtocolHeaders 返回页面的公共协议头，X-Goog-Ext-519733851-Bin 与官网页面一样由 GetLoggingContext 的响应及其页内改写得出
func (runtime camoufoxRuntime) ProtocolHeaders(ctx context.Context) (http.Header, error) {
	headers, err := runtime.Worker.ProtocolHeaders(ctx)
	if err != nil {
		return nil, err
	}
	encoded, err := encodeJSPBFields(runtime.PageCatalog().Logging)
	if err != nil {
		return nil, fmt.Errorf("编码官网日志上下文: %w", err)
	}
	headers.Set("X-Goog-Ext-519733851-Bin", base64.StdEncoding.EncodeToString(encoded))
	return headers, nil
}

// NewNativeWorker 启动单个账户的 Camoufox WAA runtime
func NewNativeWorker(ctx context.Context, accountID string, options camoufoxnative.Options) (*NativeWorker, error) {
	runtime, err := camoufoxnative.Start(ctx, options)
	if err != nil {
		return nil, err
	}
	runtimeState := runtime.State()
	worker := &NativeWorker{
		accountID: accountID,
		runtime:   camoufoxRuntime{runtime},
		camoufox:  runtime,
		state: WorkerState{
			AccountID: accountID,
			Phase:     WorkerReady,
			PID:       runtimeState.PID,
			RuntimeID: "native-webdriver-bidi",
			PageURL:   runtimeState.PageURL,
		},
	}
	pageWorkers.Store(accountID, worker)
	return worker, nil
}

// pageGenerator 是在页面界面运行 GenerateContent 的 workerRuntime，页面应用点击 Run 后自己取 proof 并发出请求
type pageGenerator interface {
	Generate(context.Context, camoufoxnative.GenerateTurn) (*camoufoxnative.ProtectedResponse, error)
}

// functionContinuer 是能判断页面最后一轮是否为请求所回应的函数调用的 workerRuntime
type functionContinuer interface {
	ContinuesFunctionCall([]byte) bool
}

// functionContentsContinuer 按已归一化的轮次指纹列表判断页面最后一轮是否为请求所回应的函数调用
type functionContentsContinuer interface {
	ContinuesFunctionCallContents([]json.RawMessage) bool
}

// materializeProtectedBody 把可能分段的受保护请求正文拼为连续字节切片，并返回 proof 字段偏移
func materializeProtectedBody(request ProtectedRequest) ([]byte, int) {
	if len(request.Body) > 0 || len(request.BodyParts) == 0 {
		return request.Body, request.ProofAt
	}
	total := 0
	for _, seg := range request.BodyParts {
		total += len(seg)
	}
	body := make([]byte, 0, total)
	proofAt := request.ProofAt
	for i, seg := range request.BodyParts {
		if i == request.ProofPart {
			proofAt = len(body)
		}
		body = append(body, seg...)
	}
	return body, proofAt
}

// skipFunctionTabKey 标记请求在函数调用标签页不可用后改走非界面取 proof 路径
type skipFunctionTabKey struct{}

// generator 返回可在页面界面运行该请求的 runtime：要求 Camoufox 后端且未带 proof 的 GenerateContent
// 末尾轮次须为带文本或附件的 user 轮次，或回应页面最后一轮函数调用的函数结果（未设 skipFunctionTabKey）
func (worker *NativeWorker) generator(ctx context.Context, request ProtectedRequest) (pageGenerator, bool) {
	runtime := worker.current()
	generator, ok := runtime.(pageGenerator)
	if !ok || request.Proof != "" || !strings.HasSuffix(request.URL, "/GenerateContent") {
		return nil, false
	}
	meta := request.bodyMeta()
	if meta == nil {
		return nil, false
	}
	if meta.HasLastUserPrompt {
		return generator, true
	}
	if meta.HasFunctionResult {
		if ctx.Value(skipFunctionTabKey{}) != nil {
			return nil, false
		}
		if continuer, ok := runtime.(functionContentsContinuer); ok && len(meta.Contents) > 0 {
			return generator, continuer.ContinuesFunctionCallContents(meta.Contents)
		}
		continuer, ok := runtime.(functionContinuer)
		if !ok {
			return nil, false
		}
		body, _ := materializeProtectedBody(request)
		return generator, continuer.ContinuesFunctionCall(body)
	}
	return generator, meta.LastUserAttachments > 0
}

// missingFunctionTab 判断请求是否为 Camoufox 后端带函数结果的 GenerateContent（在 generator 落空后表示函数调用标签页已不可用）
func (worker *NativeWorker) missingFunctionTab(request ProtectedRequest) bool {
	if !strings.HasSuffix(request.URL, "/GenerateContent") {
		return false
	}
	runtime := worker.current()
	if _, ok := runtime.(pageGenerator); !ok {
		return false
	}
	if _, ok := runtime.(functionContinuer); !ok {
		return false
	}
	meta := request.bodyMeta()
	return meta != nil && meta.HasFunctionResult
}

// resultSubmitter 是像官网用户一样在函数调用块中粘贴函数结果并点击提交后取 proof 的 workerRuntime
type resultSubmitter interface {
	SubmitProof(ctx context.Context, digest, result string, rounds int) (string, error)
}

// Prepare 生成 fresh proof（已带 Proof 时沿用），正文原样返回并在发送时于 ProofAt/ProofPart 写入 proof
// 在页面界面运行的 GenerateContent 由页面应用自行取 proof，此处仅返回公共协议头
func (worker *NativeWorker) Prepare(ctx context.Context, request ProtectedRequest) (PreparedProtectedRequest, error) {
	if _, ok := worker.termsCompleter(request); ok {
		headers, err := worker.current().ProtocolHeaders(ctx)
		if err != nil {
			return PreparedProtectedRequest{}, err
		}
		return PreparedProtectedRequest{Body: request.Body, Headers: headers}, nil
	}
	if _, ok := worker.generator(ctx, request); ok {
		headers, err := worker.current().ProtocolHeaders(ctx)
		if err != nil {
			return PreparedProtectedRequest{}, err
		}
		return PreparedProtectedRequest{Body: request.Body, BodyParts: request.BodyParts, ProofPart: request.ProofPart, Headers: headers, PagePrompt: request.PagePrompt}, nil
	}
	proof, page := request.Proof, request.PagePrompt
	var headers http.Header
	var err error
	if proof == "" {
		gesture := ctx
		if !strings.HasSuffix(request.URL, "/GenerateTitle") {
			gesture = context.WithValue(ctx, userGestureKey{}, true)
		}
		_, rerun := ctx.Value(pageRerunKey{}).(int)
		generate := strings.HasSuffix(request.URL, "/GenerateContent")
		assistantGen := strings.HasSuffix(request.URL, "/StreamRunAgentTask") || strings.HasSuffix(request.URL, "/CodeAssistantOffline")
		meta := request.bodyMeta()
		result, submit := "", false
		if generate && request.PagePrompt == "" && !rerun && meta != nil {
			result, submit = meta.FunctionResult, meta.HasFunctionResult
		}
		runBody := request.Body
		if assistantGen {
			runBody = nil
		}
		proof, page, headers, err = worker.proofAndHeaders(withBodyMeta(gesture, meta), proofDigest(request), request.PagePrompt, runBody, (generate && (request.PagePrompt != "" || rerun)) || (assistantGen && request.PagePrompt != ""), result, submit)
	} else {
		headers, err = worker.current().ProtocolHeaders(ctx)
	}
	if err != nil {
		return PreparedProtectedRequest{}, err
	}
	return PreparedProtectedRequest{Body: request.Body, BodyParts: request.BodyParts, ProofAt: request.ProofAt, ProofPart: request.ProofPart, Headers: headers, Proof: proof, PagePrompt: page}, nil
}

// pageRunner 是按 GenerateContent 正文点击 Run 或 Rerun 后取 proof 的 workerRuntime，返回 proof 与粘贴进页面的提示词
type pageRunner interface {
	RunProof(ctx context.Context, digest, prompt string, body []byte) (string, string, error)
}

// proofAndHeaders 在锁定页面后为 digest 生成 fresh proof 并取公共协议头
// run 为真时粘贴提示词并点击 Run；submit 为真时在函数调用块中粘贴 result 并点击提交；否则仅同步提示词
// 返回 proof、页面输入框实际提示词与协议头，非取消失败时将 Worker 阶段置为 WorkerFailed
func (worker *NativeWorker) proofAndHeaders(ctx context.Context, digest, page string, body []byte, run bool, result string, submit bool) (string, string, http.Header, error) {
	lockStarted := time.Now()
	tab, err := worker.usePage(ctx)
	if err != nil {
		return "", "", nil, err
	}
	runtime, unlock := worker.lockPage(tab)
	defer unlock()
	prooftime.Observe(ctx, prooftime.Lock, time.Since(lockStarted))
	worker.setPhase(WorkerBusy)
	var proof string
	submitter, submits := runtime.(resultSubmitter)
	if runner, ok := runtime.(pageRunner); ok && run {
		proof, page, err = runner.RunProof(ctx, digest, page, body)
	} else if submits && submit {
		rounds := 1
		if meta := bodyMetaFrom(ctx); meta != nil {
			rounds = meta.SubmitRounds
		}
		proof, err = submitter.SubmitProof(ctx, digest, result, rounds)
	} else {
		proof, err = runtime.Proof(ctx, digest, page)
	}
	var headers http.Header
	if err == nil {
		headers, err = runtime.ProtocolHeaders(ctx)
	}
	if err != nil {
		if ctx.Err() != nil {
			worker.setPhase(WorkerReady)
		} else {
			worker.setPhase(WorkerFailed)
		}
		return "", "", nil, err
	}
	worker.setPhase(WorkerReady)
	return proof, page, headers, nil
}

// marshalWAAArray 将 wire 编码为与 json.Marshal 相同的 JSON 数组
// field 为 1-based 的 WAA proof 字段号（占位值为 nil），返回编码正文与该 null 起始字节偏移
func marshalWAAArray(wire []any, field int) ([]byte, int, error) {
	buffer := make([]byte, 0, estimateWAAJSON(wire))
	buffer = append(buffer, '[')
	at := 0
	for index, item := range wire {
		if index > 0 {
			buffer = append(buffer, ',')
		}
		if index == field-1 {
			at = len(buffer)
		}
		var err error
		buffer, err = appendWAAJSONValue(buffer, item)
		if err != nil {
			return nil, 0, err
		}
	}
	buffer = append(buffer, ']')
	return buffer, at, nil
}

// protectedBody 是发往上游的受保护请求正文
// 单块模式在 data 第 at 字节起的 null 处替换 proof；分段模式替换 parts[proofPart] 并零拷贝流式写出
type protectedBody struct {
	data      []byte
	at        int
	parts     [][]byte
	proofPart int
	proof     []byte
}

// newProtectedBody 返回在 data 第 at 字节起的 null 处写入 proof 的正文，proof 为空时原样发送
func newProtectedBody(data []byte, at int, proof string) protectedBody {
	if proof == "" {
		return protectedBody{data: data}
	}
	encoded, _ := json.Marshal(proof)
	return protectedBody{data: data, at: at, proof: encoded}
}

// newProtectedBodyFromRequest 按 ProtectedRequest 构造单块或零拷贝分段发送正文
func newProtectedBodyFromRequest(request ProtectedRequest) protectedBody {
	if len(request.BodyParts) == 0 {
		return newProtectedBody(request.Body, request.ProofAt, request.Proof)
	}
	var encoded []byte
	if request.Proof != "" {
		encoded, _ = json.Marshal(request.Proof)
	}
	return protectedBody{parts: request.BodyParts, proofPart: request.ProofPart, proof: encoded}
}

// Len 返回发送的正文字节数
func (body protectedBody) Len() int {
	if len(body.parts) > 0 {
		total := 0
		for i, seg := range body.parts {
			if body.proof != nil && i == body.proofPart {
				total += len(body.proof)
			} else {
				total += len(seg)
			}
		}
		return total
	}
	if body.proof == nil {
		return len(body.data)
	}
	return len(body.data) - len("null") + len(body.proof)
}

type partsReader struct {
	parts     [][]byte
	proofPart int
	proof     []byte
	idx       int
	off       int
}

func (r *partsReader) Read(p []byte) (int, error) {
	total := 0
	for len(p) > 0 && r.idx < len(r.parts) {
		seg := r.parts[r.idx]
		if r.proof != nil && r.idx == r.proofPart {
			seg = r.proof
		}
		if r.off >= len(seg) {
			r.idx++
			r.off = 0
			continue
		}
		n := copy(p, seg[r.off:])
		r.off += n
		total += n
		p = p[n:]
		if r.off >= len(seg) {
			r.idx++
			r.off = 0
		}
	}
	if total == 0 {
		return 0, io.EOF
	}
	return total, nil
}

// Reader 依次读出正文的各段并在 proof 位写入 proof，不复制正文
func (body protectedBody) Reader() io.Reader {
	if len(body.parts) > 0 {
		return &partsReader{parts: body.parts, proofPart: body.proofPart, proof: body.proof}
	}
	if body.proof == nil {
		return bytes.NewReader(body.data)
	}
	return io.MultiReader(bytes.NewReader(body.data[:body.at]), bytes.NewReader(body.proof), bytes.NewReader(body.data[body.at+len("null"):]))
}

// Bytes 返回写入 proof 后的完整正文
func (body protectedBody) Bytes() []byte {
	if len(body.parts) > 0 {
		out := make([]byte, 0, body.Len())
		for i, seg := range body.parts {
			if body.proof != nil && i == body.proofPart {
				out = append(out, body.proof...)
			} else {
				out = append(out, seg...)
			}
		}
		return out
	}
	if body.proof == nil {
		return body.data
	}
	return slices.Concat(body.data[:body.at], body.proof, body.data[body.at+len("null"):])
}

// pageCountTokensDelayMin 与 pageCountTokensDelaySpan 定义 GenerateContent 后伴随 CountTokens 的发出时延
// 实际在 [1970, 2150) ms 内抽样
const (
	pageCountTokensDelayMin  = 1970 * time.Millisecond
	pageCountTokensDelaySpan = 180 * time.Millisecond
)

func pageCountTokensDelay() time.Duration {
	return pageCountTokensDelayMin + rand.N(pageCountTokensDelaySpan)
}

// pageSubmitCountDelay 是提交函数结果后伴随 CountTokens 的最短时延，实际在 [1800, 1950) ms 内抽样
// 官网在粘贴结果约 2.25 s 后统计，页面粘贴后约 0.35 s 发出 GenerateContent
const pageSubmitCountDelay = 1800 * time.Millisecond

// SendProtected 经账户 WAA runtime 流式发送已准备的请求，响应带实际写入的 proof
// Camoufox 后端未带 proof 的 GenerateContent 在页面界面运行，请求头、proof 与随后的 CountTokens 由页面应用产生
// 其余 GenerateContent 发出 pageCountTokensDelay 后由 runtime 以相同请求头统计页面提示词的 token
func (worker *NativeWorker) SendProtected(ctx context.Context, request ProtectedRequest) (*RPCResponse, error) {
	if lease, ok := AccountLeaseFromContext(ctx); ok {
		ctx = worker.reportSent(ctx, lease)
	}
	if completer, ok := worker.termsCompleter(request); ok {
		if err := completer.CompleteTerms(ctx); err != nil {
			return nil, err
		}
		worker.acceptedTerms()
		return &RPCResponse{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: io.NopCloser(strings.NewReader("[]"))}, nil
	}
	if generator, ok := worker.generator(ctx, request); ok {
		return worker.generate(ctx, generator, request)
	}
	if request.Proof == "" && worker.missingFunctionTab(request) {
		return nil, camoufoxnative.ErrFunctionTabUnavailable
	}
	if body, delay, ok := countTokensBody(request); ok {
		ctx = withFollowUp(ctx, followUp{URL: makerSuiteRPCURL + "CountTokens", Body: body, Delay: delay})
	}
	headers := request.Headers
	if strings.HasSuffix(request.URL, "/GenerateContent") || strings.HasSuffix(request.URL, "/StreamRunAgentTask") || strings.HasSuffix(request.URL, "/CodeAssistantOffline") {
		headers = headers.Clone()
		headers.Set("Priority", "u=0")
	}
	tab, err := worker.usePage(ctx)
	if err != nil {
		return nil, err
	}
	response, err := worker.tabPage(tab).SendProtected(withBodyMeta(ctx, request.bodyMeta()), request.URL, headers, newProtectedBodyFromRequest(request))
	if err != nil {
		var transport *url.Error
		if errors.As(err, &transport) {
			return nil, fmt.Errorf("%w: %w", ErrProtectedTransport, err)
		}
		if ctx.Err() == nil {
			worker.setPhase(WorkerFailed)
		}
		return nil, err
	}
	if response.StatusCode == http.StatusOK && strings.HasSuffix(request.URL, "/AcceptTerms") {
		worker.acceptedTerms()
	}
	return &RPCResponse{
		StatusCode: response.StatusCode,
		Header:     response.Header,
		Body:       response.Body,
		Proof:      request.Proof,
	}, nil
}

// termsCompleter 是在页面界面中像用户一样同意条款、由页面应用自己发送 AcceptTerms 的 workerRuntime
type termsCompleter interface {
	CompleteTerms(context.Context) error
}

// termsCompleter 返回 AcceptTerms 请求在页面界面中完成时所用的 runtime
func (worker *NativeWorker) termsCompleter(request ProtectedRequest) (termsCompleter, bool) {
	completer, ok := worker.current().(termsCompleter)
	return completer, ok && strings.HasSuffix(request.URL, "/AcceptTerms")
}

// termsPage 是能照官网在页内记下条款同意的 workerRuntime
type termsPage interface {
	acceptedTerms()
}

// acceptedTerms 在账户当前的全部页面上记下条款同意，此后各页请求带同意后的 X-Goog-Ext-519733851-Bin
func (worker *NativeWorker) acceptedTerms() {
	pages := []workerRuntime{worker.current()}
	worker.tabsMu.Lock()
	for _, tab := range worker.tabs {
		if tab.extra != nil {
			pages = append(pages, tab.extra.runtime)
		}
	}
	worker.tabsMu.Unlock()
	for _, page := range pages {
		if page, ok := page.(termsPage); ok {
			page.acceptedTerms()
		}
	}
}

// reportSent 让 ctx 中的受保护请求发完时调用 lease.Sent：SpiderMonkey 为 HTTP/2 正文写完，Camoufox 为页面已发出请求
func (worker *NativeWorker) reportSent(ctx context.Context, lease *AccountLease) context.Context {
	if worker.camoufox == nil {
		return withRequestSent(ctx, lease.Sent)
	}
	onSent := camoufoxnative.ProtectedSent(ctx)
	return camoufoxnative.WithProtectedSent(ctx, func() {
		if onSent != nil {
			onSent()
		}
		lease.Sent()
	})
}

// generate 在页面界面运行 GenerateContent，proof 绑定 request.Digest 或 request.Prompt 的 SHA-256
// 发出前按界面步骤上报请求阶段，发出后触发 ProtectedSent 回调并上报等待响应头
func (worker *NativeWorker) generate(ctx context.Context, generator pageGenerator, request ProtectedRequest) (*RPCResponse, error) {
	digest := proofDigest(request)
	var result string
	var contents []json.RawMessage
	if meta := request.bodyMeta(); meta != nil {
		result = meta.FunctionResult
		contents = meta.Contents
	}
	body, proofAt := materializeProtectedBody(request)
	worker.setPhase(WorkerBusy)
	response, err := generator.Generate(ctx, camoufoxnative.GenerateTurn{
		Body: body, Contents: contents, ProofStart: proofAt, ProofEnd: proofAt + len("null"), Digest: digest, Result: result,
		Step: func(step camoufoxnative.GenerateStep) {
			if step == camoufoxnative.StepSent {
				if onSent := camoufoxnative.ProtectedSent(ctx); onSent != nil {
					onSent()
				}
				reportRequestPhase(ctx, RequestPhaseSendingUpstream)
				return
			}
			reportRequestPhase(ctx, RequestPhase(step))
		},
	})
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, camoufoxnative.ErrFunctionTabUnavailable) {
			worker.setPhase(WorkerReady)
		} else {
			worker.setPhase(WorkerFailed)
		}
		return nil, err
	}
	worker.setPhase(WorkerReady)
	return &RPCResponse{StatusCode: response.StatusCode, Header: response.Header, Body: response.Body, Proof: response.Proof}, nil
}

// countTokensBody 按 GenerateContent 构造伴随 CountTokens 正文与发出时延
// 带页面提示词时统计该提示词，提交函数结果时统计最后两轮（函数调用与结果），其余情况返回 false
func countTokensBody(generate ProtectedRequest) ([]byte, time.Duration, bool) {
	meta := generate.bodyMeta()
	if meta == nil || meta.Model == "" {
		return nil, 0, false
	}
	if generate.PagePrompt != "" {
		body, err := json.Marshal([]any{meta.Model, []any{[]any{[]any{[]any{nil, generate.PagePrompt}}, "user"}}})
		return body, pageCountTokensDelay(), err == nil
	}
	if !meta.HasFunctionResult || len(meta.FunctionCountBody) == 0 {
		return nil, 0, false
	}
	return meta.FunctionCountBody, pageSubmitCountDelay + rand.N(150*time.Millisecond), true
}

// storageStateProvider 由进程内 runtime 实现，直接返回结构化的 StorageState
type storageStateProvider interface {
	StorageState(ctx context.Context) (StorageState, error)
}

// BrowserStorageState 返回账户 WAA runtime 当前 Cookie 状态
func (worker *NativeWorker) BrowserStorageState(ctx context.Context) (StorageState, error) {
	current := worker.current()
	if provider, ok := current.(storageStateProvider); ok {
		return provider.StorageState(ctx)
	}
	encoded, err := current.StorageCookies(ctx)
	if err != nil {
		return StorageState{}, err
	}
	var cookies []StateCookie
	if err := json.Unmarshal(encoded, &cookies); err != nil {
		return StorageState{}, fmt.Errorf("解析浏览器 Cookie: %w", err)
	}
	state := StorageState{Cookies: cookies}
	if err := state.Validate(); err != nil {
		return StorageState{}, err
	}
	return state, nil
}

// SendPageRPC 在当前页面中发出一次 MakerSuite RPC，Cookie 由页面附带
// 请求头合并页面公共协议头与 rpc.Header，并以页面当前 Cookie 生成 Authorization 签名
func (worker *NativeWorker) SendPageRPC(ctx context.Context, signer *Signer, rpc RPCRequest) (*RPCResponse, error) {
	state, err := worker.BrowserStorageState(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取浏览器 Cookie: %w", err)
	}
	authorization, err := signer.Authorization(state)
	if err != nil {
		return nil, err
	}
	runtime := worker.pageForRPC(ctx)
	headers, err := runtime.ProtocolHeaders(ctx)
	if err != nil {
		return nil, err
	}
	for name, values := range rpc.Header {
		headers.Del(name)
		for _, value := range values {
			headers.Add(name, value)
		}
	}
	headers.Set("Authorization", authorization)
	response, err := runtime.SendProtected(ctx, rpc.URL, headers, protectedBody{data: rpc.Body, parts: rpc.BodyParts})
	if err != nil {
		return nil, err
	}
	return &RPCResponse{StatusCode: response.StatusCode, Header: response.Header, Body: response.Body}, nil
}

// MergeSetCookieHeaders 把账户在页面之外取得的响应 Cookie 写入当前页面
func (worker *NativeWorker) MergeSetCookieHeaders(ctx context.Context, headers []string, requestURL string) error {
	return worker.current().MergeSetCookieHeaders(ctx, headers, requestURL)
}

// IsSpiderMonkey 报告当前 Worker 是否运行在进程内 SpiderMonkey 后端（非 Camoufox 浏览器后端）
func (worker *NativeWorker) IsSpiderMonkey() bool {
	return worker != nil && worker.camoufox == nil
}

// PageLoadedAt 返回 SpiderMonkey 后端当前页面载入完成的时刻，Camoufox 后端返回零值
func (worker *NativeWorker) PageLoadedAt() time.Time {
	if worker == nil || worker.camoufox != nil {
		return time.Time{}
	}
	if rt, ok := worker.current().(*goWAARuntime); ok {
		return rt.pageLoaded
	}
	return time.Time{}
}

// RotateSessionCookies 在 SpiderMonkey 后端以当前页面身份与传输执行 RotateCookiesPage -> RotateCookies
// Camoufox 后端由真实浏览器维护会话，直接返回零值
func (worker *NativeWorker) RotateSessionCookies(ctx context.Context) (RotateCookiesResult, error) {
	if worker == nil || worker.camoufox != nil {
		return RotateCookiesResult{}, nil
	}
	if rt, ok := worker.current().(*goWAARuntime); ok {
		return rt.rotateSessionCookies(ctx)
	}
	return RotateCookiesResult{}, nil
}

// TakeReceivedCookies 取走 SpiderMonkey 页面收到而尚未写回账户的 Cookie，Camoufox 后端没有
func (worker *NativeWorker) TakeReceivedCookies() []CookieBatch {
	if rt, ok := worker.current().(*goWAARuntime); ok {
		return rt.session.takeReceived()
	}
	return nil
}

// pageModelProvider 返回页面当前选中的模型短名（不含 models/ 前缀）
type pageModelProvider interface {
	PageModel() string
}

// PageModel 返回账户当前页面选中的模型短名（不含 models/ 前缀），未知时返回空串
func (worker *NativeWorker) PageModel() string {
	if worker == nil {
		return ""
	}
	if provider, ok := worker.current().(pageModelProvider); ok {
		return provider.PageModel()
	}
	return ""
}

// PageCatalog 返回账户当前页面载入时目录 RPC 的响应正文
func (worker *NativeWorker) PageCatalog() camoufoxnative.PageCatalog {
	return worker.current().PageCatalog()
}

// ProtocolHeaders 返回当前账户官网请求的动态公共头
func (worker *NativeWorker) ProtocolHeaders(ctx context.Context, _ string) (http.Header, error) {
	return worker.current().ProtocolHeaders(ctx)
}

func (worker *NativeWorker) current() workerRuntime {
	worker.runtimeMu.RLock()
	defer worker.runtimeMu.RUnlock()
	return worker.runtime
}

// Reload 按官网冷启动重新载入账户页面并在就绪后切换主 runtime
// 已绑定旧页或额外页的在途请求在原页完成并于租约归还后关闭，新请求立即使用新页面
// 持 reloadMu 串行化，切换时按 operationMu -> runtimeMu 加锁，随后经 retirePages 处置旧页
func (worker *NativeWorker) Reload(ctx context.Context) error {
	worker.reloadMu.Lock()
	defer worker.reloadMu.Unlock()
	previous := worker.current()
	next, err := previous.Reload(ctx)
	if err != nil || next == previous {
		return err
	}
	worker.operationMu.Lock()
	if phase := worker.State().Phase; phase == WorkerClosing || phase == WorkerClosed {
		worker.operationMu.Unlock()
		return errors.Join(errors.New("WAA runtime 已关闭"), next.Close())
	}
	worker.runtimeMu.Lock()
	worker.runtime = next
	worker.runtimeMu.Unlock()
	worker.operationMu.Unlock()
	return worker.retirePages(previous)
}

// State 返回账户 WAA runtime 状态
// 有头窗口已被用户关掉或浏览器没有回应而结束时阶段为 WorkerFailed
func (worker *NativeWorker) State() WorkerState {
	worker.stateMu.RLock()
	state := worker.state
	worker.stateMu.RUnlock()
	if worker.camoufox != nil && (state.Phase == WorkerReady || state.Phase == WorkerBusy) && worker.camoufox.Abandoned() {
		state.Phase = WorkerFailed
	}
	return state
}

// Retire 仅对 Camoufox 后端生效，在后台离开页面并关闭浏览器，使后续 Close 无需等待
func (worker *NativeWorker) Retire() {
	if runtime, ok := worker.current().(camoufoxRuntime); ok {
		runtime.Worker.Retire()
	}
}

// Close 持 operationMu 同时关闭全部额外页与当前主页面，将阶段置为 WorkerClosing（无错时置为 WorkerClosed）
func (worker *NativeWorker) Close() error {
	worker.operationMu.Lock()
	defer worker.operationMu.Unlock()
	pageWorkers.CompareAndDelete(worker.accountID, worker)
	worker.setPhase(WorkerClosing)
	worker.readyPages.Store(-1)
	var extraErr error
	var closing sync.WaitGroup
	closing.Go(func() { extraErr = worker.closeExtraPages() })
	err := worker.current().Close()
	closing.Wait()
	err = errors.Join(extraErr, err)
	if err == nil {
		worker.setPhase(WorkerClosed)
	}
	return err
}

// setPhase 更新账户 WAA runtime 阶段，进入关闭后只接受 WorkerClosed
func (worker *NativeWorker) setPhase(phase WorkerPhase) {
	worker.stateMu.Lock()
	defer worker.stateMu.Unlock()
	if current := worker.state.Phase; (current == WorkerClosing || current == WorkerClosed) && phase != WorkerClosed {
		return
	}
	worker.state.Phase = phase
}
