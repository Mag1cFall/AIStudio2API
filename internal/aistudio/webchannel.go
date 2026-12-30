package aistudio

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	bidiWebChannelURL = "https://webchannel-alkalimakersuite-pa.clients6.google.com/v1/bidiGenerateContent"
)

var errBidiWebChannelClosed = errors.New("bidi WebChannel closed")

// ErrBidiSessionLost 表示上游不再认识进行中的 Live 会话：WebChannel 以 HTTP 400 “Unknown SID” 拒绝会话的请求，重发同一请求仍被拒绝，只能重新建立会话
var ErrBidiSessionLost error = bidiSessionLostError{}

type bidiSessionLostError struct{}

func (bidiSessionLostError) Error() string {
	return "AI Studio 丢失了这个 Live 会话（Unknown SID），请开始新的会话"
}

func (bidiSessionLostError) HTTPStatus() int {
	return http.StatusServiceUnavailable
}

func (bidiSessionLostError) ErrorCode() string {
	return "session_lost"
}

// webChannelError 解码 WebChannel 的非 200 响应
func webChannelError(statusCode int, body []byte) error {
	if statusCode == http.StatusBadRequest && bytes.Contains(body, []byte("Unknown SID")) {
		return ErrBidiSessionLost
	}
	return DecodeRPCError("BidiGenerateContent", statusCode, body)
}

type bidiBackchannelNetworkError struct {
	err error
}

func (err *bidiBackchannelNetworkError) Error() string {
	return err.err.Error()
}

func (err *bidiBackchannelNetworkError) Unwrap() error {
	return err.err
}

// BidiService 创建 Gemini Live 或 Robotics Streaming 会话
type BidiService interface {
	OpenBidi(context.Context, BidiRequest) (*BidiSession, error)
}

// BidiProtectedTransport 建立持有当前账户租约的 WebChannel 会话
type BidiProtectedTransport interface {
	OpenBidiProtected(context.Context, BidiRequest, RequestContext, *AccountLease, func() error) (*BidiSession, error)
}

// BidiSession 保存一条 Google WebChannel 双向会话，可并发发送客户端帧与消费服务端事件
// 协议与帧序（见 docs/protocol.md「Live 与 Robotics WebSocket」）：
// - rid（请求序）初始化于 [10000, 99999]，握手收到响应后与每次前向 POST 发出时递增
// - offset（ofs）记录前向通道已发出的累计消息数，按批量大小递增
// - aid（数组序）记录已解码的最高下行包序号，重复或乱序旧包（aid <= s.aid）丢弃
// 锁归属（各锁互不嵌套）：
// - outboxMu：outbox 与 outboxErr；headerMu：headers（Cookie 轮换写、发请求读）
// - stateMu：aid、rid、offset、latestResumptionToken 及 qualification* 资格状态
// - releaseMu：releaseErr（由 runBackchannel 退出时写、Close 等待 done 后读）
type BidiSession struct {
	ctx                 context.Context
	cancel              context.CancelFunc
	lease               *AccountLease
	release             func() error
	worker              ProtectedPreparer
	client              *http.Client
	headers             http.Header
	gsessionID          string
	sid                 string
	model               string
	mode                BidiMode
	buildPath           string
	modelAccessScope    string
	capabilities        map[string]bool
	interaction         bool        // 会话走 createInteractionBidiStream
	pendingTurns        []BidiTurn  // Interactions Live 会话中 turnComplete 为 false 的 clientContent 批次，只由发送客户端消息的协程使用
	duplex              bool        // 全双工模型
	manualActivity      bool        // Interactions Live 会话关闭了自动语音检测
	activityOpen        bool        // 手动语音检测处于 activity_start 与 activity_end 之间，只由发送客户端消息的协程使用
	holdAudio           bool        // Interactions Live 会话的 activity_handling 为不打断
	modelSpeaking       atomic.Bool // Interactions Live 会话的模型正在回答，由 forwardInteractionEvents 维护
	heldMu              sync.Mutex
	heldAudio           [][]byte                               // 模型回答期间暂存的用户音频消息，由 heldMu 保护
	transcripts         map[int64]interactionTranscriptSegment // 按来源保存上一段最终转写，只由 runBackchannel 协程使用
	accountID           string
	modelAccessObserver func()
	headerMu            sync.RWMutex

	stateMu                sync.Mutex
	aid                    int64
	rid                    int64
	offset                 int64
	latestResumptionToken  string
	functionNamesToWire    map[string]string
	functionNamesToOrig    map[string]string
	qualificationPending   int
	qualificationCheckedAt time.Time
	qualificationLastAt    time.Time

	outboxMu   sync.Mutex
	outbox     []bidiOutgoing
	outboxErr  error
	outboxWake chan struct{}
	// stopBackchannel 在前向通道得知会话丢失时停止后向长连接，由 outboxMu 保护
	stopBackchannel context.CancelFunc
	outboxOnce      sync.Once

	events      chan BidiEvent
	wireEvents  chan BidiEvent
	forwarding  chan bool
	forwardDone chan struct{}
	done        chan struct{}
	releaseMu   sync.Mutex
	releaseErr  error
	closeErr    error
	closeOnce   sync.Once
}

const (
	// bidiForwardBatchLimit 是官网前向通道单次 POST 携带的最大消息数
	bidiForwardBatchLimit = 25
	// bidiForwardRequestLimit 是官网前向通道同时在途的最大 POST 数
	bidiForwardRequestLimit = 3
)

// bidiOutgoing 表示等待前向通道发送的一条 WebChannel 消息
type bidiOutgoing struct {
	payload   []byte
	qualifies bool
	done      chan error
}

var _ BidiService = (*PooledService)(nil)
var _ BidiProtectedTransport = (*WorkerProtectedTransport)(nil)

// OpenBidi 使用支持目标模型的账户创建双向会话
func (s *PooledService) OpenBidi(ctx context.Context, request BidiRequest) (*BidiSession, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if modelID == "" {
		return nil, fmt.Errorf("%w: bidi model 不能为空", ErrInvalidArgument)
	}
	modelAccessScope := strings.TrimSpace(request.ModelAccessScope)
	if modelAccessScope == "" {
		modelAccessScope = modelID
	}
	request.ModelAccessScope = modelAccessScope
	transport := s.client.protected.(BidiProtectedTransport)
	request.method = s.pool.BidiMethod(modelID)
	selection := AccountSelection{
		ModelID: modelID, Method: request.method, AccountID: strings.TrimSpace(request.AccountID),
		ModelAccessScope:  modelAccessScope,
		ResourceID:        strings.TrimSpace(request.SessionToken),
		AllowedAccountIDs: append([]string(nil), request.AllowedAccountIDs...),
	}
	pinned := selection.AccountID != "" || selection.ResourceID != ""
	if _, exists := AccountLeaseFromContext(ctx); exists {
		pinned = true
	}
	baseAccountID := selection.AccountID
	maxAttempts := accountAttemptLimit(s.pool, pinned)
	recoveryAccountID := ""
	var requestErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		selection.AccountID = baseAccountID
		if recoveryAccountID != "" {
			selection.AccountID = recoveryAccountID
			recoveryAccountID = ""
		}
		lease, owned, err := resolveAccountLease(ctx, s.pool, selection)
		if err != nil {
			if selection.ResourceID != "" && errors.Is(err, ErrResourceNotFound) {
				return nil, fmt.Errorf("%w: 会话恢复句柄不存在或已过期", ErrInvalidArgument)
			}
			if requestErr != nil && NoMoreEligibleAccounts(err) {
				return nil, requestErr
			}
			return nil, err
		}
		request.AccountID = lease.Account().ID
		var session *BidiSession
		if lease.Channel() == ChannelPlayground {
			entry, entryErr := s.client.modelEntry(ctx, request.AccountID, modelID)
			if entryErr != nil {
				if owned {
					entryErr = errors.Join(entryErr, lease.Release())
				}
				return nil, entryErr
			}
			request.generationDefaults = entry.defaults
			request.defaultVoice = entry.model.DefaultVoice
			request.capabilities = entry.model.Capabilities
			if request.Mode == BidiModeLive {
				request.variant = bidiVariantFor(entry.model)
				request.interaction = LiveInteractionModel(entry.model)
				request.duplex = entry.model.Capabilities["capability_code_99"]
			}
			err = s.client.EnsureDisclaimerAcknowledged(ContextWithAccountLease(ctx, lease), request.AccountID, request.Mode)
		}
		if err == nil {
			runtime := RequestContext{}
			if s.client.contextProvider != nil {
				var runtimeErr error
				runtime, runtimeErr = s.client.contextProvider.RequestContext(ctx, request.AccountID)
				if runtimeErr != nil {
					if owned {
						runtimeErr = errors.Join(runtimeErr, lease.Release())
					}
					return nil, fmt.Errorf("读取 AI Studio bidi 请求上下文: %w", runtimeErr)
				}
			}
			var release func() error
			if owned {
				release = lease.Release
			}
			attemptCtx := ContextWithAccountLease(ctx, lease)
			session, err = transport.OpenBidiProtected(attemptCtx, request, runtime, lease, release)
		}
		if err == nil {
			if stateErr := lease.MarkAuthenticationValid(); stateErr != nil {
				slog.Error("Bidi 账户认证状态保存失败", "account", request.AccountID, "error", stateErr)
			}
			if modelAccessScope == modelID {
				checkedAt := lease.CheckedAt()
				accountID := request.AccountID
				accessGeneration := lease.ModelAccessGeneration()
				changed, stateErr := s.pool.MarkModelAccessVerifiedIfGeneration(
					accountID, lease.CooldownScope(modelAccessScope), accessGeneration, checkedAt,
				)
				if stateErr != nil {
					slog.Error("Bidi 模型资格保存失败", "account", accountID, "model", modelID, "error", stateErr)
				} else if changed {
					session.notifyModelAccessChanged()
				}
			} else {
				if stateErr := s.pool.ClearCooldownIfGeneration(
					request.AccountID, "", lease.ModelAccessGeneration(), lease.CheckedAt(),
				); stateErr != nil {
					slog.Error("Bidi 账户冷却状态保存失败", "account", request.AccountID, "error", stateErr)
				}
			}
			return session, nil
		}
		if !owned {
			return nil, err
		}
		requestErr = errors.Join(err, lease.Release())
		if request.RecoverWAARuntime != nil {
			recovered, recoveryErr := request.RecoverWAARuntime(ctx, request.AccountID, err)
			if recoveryErr != nil {
				return nil, errors.Join(requestErr, recoveryErr)
			}
			if recovered {
				recoveryAccountID = request.AccountID
				maxAttempts++
				continue
			}
		}
		if !retryableBidiOpenError(ctx, err) {
			return nil, requestErr
		}
		if request.ObserveAccountFailure != nil {
			request.ObserveAccountFailure(request.AccountID, err)
		}
		if stateErr := s.markRetryableFailure(ctx, lease, lease.CooldownScope(modelAccessScope), err); stateErr != nil {
			return nil, errors.Join(requestErr, stateErr)
		}
		selection.AllowedAccountIDs = removeBidiAccount(selection.AllowedAccountIDs, request.AccountID)
	}
	return nil, requestErr
}

func removeBidiAccount(accountIDs []string, accountID string) []string {
	result := accountIDs[:0]
	for _, candidate := range accountIDs {
		if candidate != accountID {
			result = append(result, candidate)
		}
	}
	return result
}

func retryableBidiOpenError(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrInvalidArgument) {
		return false
	}
	if retryableAccountError(err) || DefinitiveWAARuntimeFailure(err) {
		return true
	}
	var rpcError *RPCError
	if errors.As(err, &rpcError) {
		return false
	}
	var evidenceError *ProtocolEvidenceError
	return !errors.As(err, &evidenceError)
}

// Events 返回上游按网络顺序产生的事件
func (s *BidiSession) Events() <-chan BidiEvent {
	return s.events
}

// Done 在 WebChannel 释放账户后关闭
func (s *BidiSession) Done() <-chan struct{} {
	return s.done
}

// Model 返回会话使用的模型
func (s *BidiSession) Model() string {
	return s.model
}

// Interaction 返回会话是否走 createInteractionBidiStream
func (s *BidiSession) Interaction() bool {
	return s.interaction
}

// IsTranscription 判断会话模型是否为实时转录模型
func (s *BidiSession) IsTranscription() bool {
	return s.capabilities["transcription_output"]
}

func (s *BidiSession) notifyModelAccessChanged() {
	if s.modelAccessObserver != nil {
		s.modelAccessObserver()
	}
}

// SendText 发送一条官网文本输入帧
func (s *BidiSession) SendText(ctx context.Context, text string) error {
	if s.interaction {
		body, err := encodeInteractionBidiText(text)
		if err != nil {
			return err
		}
		return s.enqueueMessage(ctx, body, s.modelAccessScope == s.model, true)
	}
	body, proofAt, binding, err := s.liveFrame(
		func() ([]byte, int, string, error) { return EncodeBidiTextRequest(text) },
		func() ([]byte, int, string, error) { return encodeBuildLiveText(text) },
	)
	if err != nil {
		return err
	}
	return s.sendProtected(
		ctx, body, proofAt, binding, text,
		s.modelAccessScope != "" && (s.mode == BidiModeRobotics || s.modelAccessScope == s.model), true,
	)
}

// SendMedia 把一条官网实时音频或图像输入帧排入前向通道，发送失败在后续调用返回
func (s *BidiSession) SendMedia(ctx context.Context, mimeType string, data []byte) error {
	if s.interaction && strings.HasPrefix(strings.TrimSpace(mimeType), "audio/") {
		s.heldMu.Lock()
		defer s.heldMu.Unlock()
		messages, err := s.interactionActivityMessages("audio", mimeType, data)
		for _, message := range messages {
			if err == nil {
				err = s.enqueueMessage(ctx, message, s.modelAccessScope != "", false)
			}
		}
		return err
	}
	if s.interaction {
		body, err := encodeInteractionBidiMedia(mimeType, data)
		if err != nil {
			return err
		}
		return s.enqueueMessage(ctx, body, s.modelAccessScope != "", false)
	}
	body, proofAt, binding, err := s.liveFrame(
		func() ([]byte, int, string, error) { return EncodeBidiMediaRequest(mimeType, data) },
		func() ([]byte, int, string, error) { return encodeBuildLiveMedia(mimeType, data) },
	)
	if err != nil {
		return err
	}
	return s.sendProtected(ctx, body, proofAt, binding, "", s.modelAccessScope != "", false)
}

// SendMediaEnd 发送官网实时媒体结束帧并等待送达
// Interactions Live 会话自动语音检测时补发静音让上游处理已发送的音频，手动检测时不发送
func (s *BidiSession) SendMediaEnd(ctx context.Context) error {
	if s.interaction {
		return s.sendInteractionActivity(ctx, "stream_end")
	}
	body, proofAt, binding, err := s.liveFrame(EncodeBidiMediaEndRequest, func() ([]byte, int, string, error) {
		return encodeBuildBidiMessage(buildLivePath, map[string]any{"realtimeInput": map[string]any{"audioStreamEnd": true}})
	})
	if err != nil {
		return err
	}
	return s.sendProtected(ctx, body, proofAt, binding, "", false, true)
}

// sendInteractionActivity 把活动信号换算成 Interactions Live 消息后排队发送，不需要发送时直接返回
func (s *BidiSession) sendInteractionActivity(ctx context.Context, activity string) error {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	messages, err := s.interactionActivityMessages(activity, "", nil)
	if err != nil || len(messages) == 0 {
		return err
	}
	return s.enqueueMessages(ctx, messages, false)
}

// SendActivityStart 发送手动活动开始信号并等待送达
func (s *BidiSession) SendActivityStart(ctx context.Context) error {
	if s.interaction {
		_, err := s.interactionActivityMessages("activity_start", "", nil)
		return err
	}
	body, proofAt, binding, err := s.liveFrame(EncodeBidiActivityStartRequest, func() ([]byte, int, string, error) {
		return encodeBuildBidiMessage(buildLivePath, map[string]any{"realtimeInput": map[string]any{"activityStart": map[string]any{}}})
	})
	if err != nil {
		return err
	}
	return s.sendProtected(ctx, body, proofAt, binding, "", false, true)
}

// SendActivityEnd 发送手动活动结束信号并等待送达
func (s *BidiSession) SendActivityEnd(ctx context.Context) error {
	if s.interaction {
		return s.sendInteractionActivity(ctx, "activity_end")
	}
	body, proofAt, binding, err := s.liveFrame(EncodeBidiActivityEndRequest, func() ([]byte, int, string, error) {
		return encodeBuildBidiMessage(buildLivePath, map[string]any{"realtimeInput": map[string]any{"activityEnd": map[string]any{}}})
	})
	if err != nil {
		return err
	}
	return s.sendProtected(ctx, body, proofAt, binding, "", false, true)
}

// SendToolResponses 发送官网函数响应帧
func (s *BidiSession) SendToolResponses(ctx context.Context, results []FunctionResult) error {
	s.stateMu.Lock()
	toWire := s.functionNamesToWire
	s.stateMu.Unlock()
	if s.interaction {
		messages, err := encodeInteractionBidiToolResponsesWithNames(results, toWire)
		if err != nil {
			return err
		}
		return s.enqueueMessages(ctx, messages, false)
	}
	body, proofAt, binding, err := s.liveFrame(
		func() ([]byte, int, string, error) { return encodeBidiToolResponseRequestWithNames(results, toWire) },
		func() ([]byte, int, string, error) { return encodeBuildLiveToolResponses(results) },
	)
	if err != nil {
		return err
	}
	return s.sendProtected(ctx, body, proofAt, binding, "", false, true)
}

// SendClientContent 发送官网 clientContent 帧
func (s *BidiSession) SendClientContent(ctx context.Context, turns []BidiTurn, turnComplete bool) error {
	if s.interaction {
		s.pendingTurns = append(s.pendingTurns, turns...)
		if !turnComplete {
			return nil
		}
		turns, s.pendingTurns = s.pendingTurns, nil
		messages, err := encodeInteractionBidiTurns(turns, s.duplex)
		if err != nil {
			return err
		}
		return s.enqueueMessages(ctx, messages, s.modelAccessScope != "")
	}
	body, proofAt, binding, err := s.liveFrame(
		func() ([]byte, int, string, error) { return EncodeBidiClientContentRequest(turns, turnComplete) },
		nil,
	)
	if err != nil {
		return err
	}
	page, hasMedia := bidiTurnsPagePrompt(turns)
	return s.sendProtectedPage(
		ctx, body, proofAt, binding, page,
		turnComplete && s.modelAccessScope != "" && (hasMedia || s.mode == BidiModeRobotics || s.modelAccessScope == s.model), true,
	)
}

// bidiTurnsPagePrompt 提取 clientContent 中的文本以空格拼接并返回是否含内联媒体，不把 Base64 写入页面提示词
func bidiTurnsPagePrompt(turns []BidiTurn) (string, bool) {
	var texts []string
	hasMedia := false
	for _, turn := range turns {
		for _, part := range turn.Parts {
			if part.InlineData != nil {
				hasMedia = true
				continue
			}
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, " "), hasMedia
}

// SendContextUpdate 发送官网 contextUpdate 帧，系统指令与工具的更新分别需要目录能力码 100 与 101
func (s *BidiSession) SendContextUpdate(ctx context.Context, update BidiContextUpdate) error {
	if s.interaction {
		return errInteractionBidiUnsupported(s.model, "context_update")
	}
	body, proofAt, binding, err := s.liveFrame(func() ([]byte, int, string, error) {
		if update.SystemInstruction != nil && !s.capabilities["capability_code_100"] {
			return nil, 0, "", fmt.Errorf("%w: 模型 %s 不支持 %s", ErrInvalidArgument, s.model, "context_update.system_instruction")
		}
		if update.UpdateTools && !s.capabilities["capability_code_101"] {
			return nil, 0, "", fmt.Errorf("%w: 模型 %s 不支持 %s", ErrInvalidArgument, s.model, "context_update.tools")
		}
		return EncodeBidiContextUpdateRequest(update)
	}, nil)
	if err != nil {
		return err
	}
	err = s.sendProtected(ctx, body, proofAt, binding, "", false, true)
	if err == nil && update.UpdateTools {
		toWire, toOrig := buildFunctionNameMap(update.Tools)
		s.stateMu.Lock()
		s.functionNamesToWire, s.functionNamesToOrig = toWire, toOrig
		s.stateMu.Unlock()
	}
	return err
}

// Close 取消网络读取并等待账户租约释放，上游已丢失的会话不再发送结束请求
func (s *BidiSession) Close() error {
	s.closeOnce.Do(func() {
		s.outboxMu.Lock()
		lost := errors.Is(s.outboxErr, ErrBidiSessionLost)
		s.outboxMu.Unlock()
		if s.ctx.Err() == nil && !lost {
			s.closeErr = s.terminate()
		}
		s.cancel()
	})
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-s.done:
	case <-timer.C:
		return errors.Join(s.closeErr, fmt.Errorf("等待 bidi WebChannel 关闭超时"))
	}
	s.releaseMu.Lock()
	defer s.releaseMu.Unlock()
	return errors.Join(s.closeErr, s.releaseErr)
}

// OpenBidiProtected 使用当前租约建立 WebChannel 会话
func (t *WorkerProtectedTransport) OpenBidiProtected(
	ctx context.Context,
	request BidiRequest,
	runtime RequestContext,
	lease *AccountLease,
	release func() error,
) (*BidiSession, error) {
	webChannelURL, buildPath, page := bidiWebChannelURL, "", ""
	var body []byte
	var proofAt int
	var binding string
	var err error
	rpcMethod := "BidiGenerateContent"
	if lease.Channel() == ChannelBuild {
		webChannelURL, buildPath = buildBidiWebChannelURL, buildBidiPath(request.method)
		body, proofAt, binding, err = EncodeBuildBidiSetup(request)
	} else if request.interaction {
		webChannelURL, rpcMethod = interactionBidiWebChannelURL, "CreateInteractionBidiStream"
		body, proofAt, binding, err = EncodeInteractionBidiSetupRequest(request)
		page = binding
		if ignored := interactionIgnoredSettings(request); err == nil && len(ignored) > 0 {
			slog.Warn("Live 会话的这些设置在 AI Studio 网页通道上没有生效", "model", request.Model, "account", lease.Account().ID, "settings", strings.Join(ignored, ", "))
		}
	} else {
		body, proofAt, binding, err = EncodeBidiSetupRequest(request, runtime)
		page = binding
	}
	if err != nil {
		return nil, err
	}
	worker, err := t.workers.Worker(ctx, lease.Account().ID, request.Model)
	if err != nil {
		return nil, fmt.Errorf("获取账户 WAA preparer: %w", err)
	}
	if request.ObserveWAARuntime != nil {
		if observed, ok := worker.(interface{ WorkerGeneration() uint64 }); ok {
			request.ObserveWAARuntime(lease.Account().ID, observed.WorkerGeneration())
		}
	}
	prepared, err := worker.Prepare(ctx, ProtectedRequest{
		URL: webChannelURL, Headers: http.Header{"Content-Type": []string{JSONProtobufContentType}},
		Body: body, ProofAt: proofAt, Prompt: binding, PagePrompt: page,
	})
	if err != nil {
		return nil, fmt.Errorf("准备 bidi setup fresh WAA proof: %w", err)
	}
	headerProvider := ProtocolHeaderProviderFunc(func(context.Context, string) (http.Header, error) {
		return prepared.Headers.Clone(), nil
	})
	_, protocolHeaders, err := prepareProtocolHeaders(
		ctx, lease, RPCRequest{Method: rpcMethod, URL: webChannelURL},
		t.transport.signer, headerProvider, t.transport.now(), true,
	)
	if err != nil {
		return nil, err
	}
	client, err := t.transport.clientForAccount(lease.Account())
	if err != nil {
		return nil, err
	}
	requestCtx, cancel := context.WithCancel(ctx)
	setupCtx, cancelSetup := context.WithTimeout(ctx, time.Duration(t.setupTimeout.Load()))
	defer cancelSetup()
	toWire, toOrig := buildFunctionNameMap(request.Tools)
	session := &BidiSession{
		ctx: requestCtx, cancel: cancel, lease: lease, release: release, worker: worker, client: client,
		headers: webChannelHeaders(protocolHeaders), model: strings.TrimPrefix(strings.TrimSpace(request.Model), "models/"),
		mode: request.Mode, buildPath: buildPath, modelAccessScope: strings.TrimSpace(request.ModelAccessScope), capabilities: request.capabilities,
		interaction: request.interaction && buildPath == "", duplex: request.duplex, transcripts: make(map[int64]interactionTranscriptSegment),
		manualActivity:      request.interaction && request.AutomaticActivityDetection != nil && request.AutomaticActivityDetection.Disabled,
		holdAudio:           request.interaction && request.ActivityHandling == 2,
		modelAccessObserver: request.ObserveModelAccessChange,
		accountID:           lease.Account().ID, rid: newWebChannelRID(), latestResumptionToken: strings.TrimSpace(request.SessionToken),
		functionNamesToWire: toWire, functionNamesToOrig: toOrig,
		events: make(chan BidiEvent, 32), wireEvents: make(chan BidiEvent, 32),
		forwarding: make(chan bool, 1), forwardDone: make(chan struct{}), done: make(chan struct{}),
	}
	if err := session.handshake(setupCtx, protocolHeaders); err != nil {
		cancel()
		return nil, err
	}
	ready := make(chan error, 1)
	go session.runBackchannel(ready)
	select {
	case err = <-ready:
	case <-setupCtx.Done():
		err = setupCtx.Err()
	}
	var settle func(string, bool)
	if err == nil {
		settle = beginUpstreamCall(ctx, lease, session.model)
		err = session.postBatch(setupCtx, []bidiOutgoing{{payload: prepared.Payload()}}, session.nextForward(1))
	}
	if err == nil {
		err = session.awaitSetup(setupCtx)
	}
	settleUpstreamCall(settle, err)
	if err != nil {
		session.disableEventForwarding()
		cancel()
		<-session.done
		return nil, err
	}
	return session, nil
}

func (s *BidiSession) awaitSetup(ctx context.Context) error {
	pending := make([]BidiEvent, 0, 4)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-s.wireEvents:
			if !ok {
				return errBidiWebChannelClosed
			}
			pending = append(pending, event)
			switch event.Kind {
			case BidiEventSetupComplete:
				go s.forwardEvents(pending)
				s.forwarding <- true
				return nil
			case BidiEventError:
				return event.Err
			case BidiEventClosed:
				return errBidiWebChannelClosed
			}
		}
	}
}

func (s *BidiSession) forwardEvents(pending []BidiEvent) {
	defer close(s.forwardDone)
	defer close(s.events)
	for _, event := range pending {
		if !s.forwardEvent(event) {
			return
		}
	}
	if s.interaction {
		s.forwardInteractionEvents()
		return
	}
	for event := range s.wireEvents {
		if !s.forwardEvent(event) {
			return
		}
	}
}

func (s *BidiSession) disableEventForwarding() {
	select {
	case s.forwarding <- false:
	default:
	}
}

func (s *BidiSession) forwardEvent(event BidiEvent) bool {
	if event.ToolCall != nil {
		s.stateMu.Lock()
		orig, ok := s.functionNamesToOrig[event.ToolCall.Name]
		s.stateMu.Unlock()
		if ok {
			call := *event.ToolCall
			call.Name = orig
			event.ToolCall = &call
		}
	}
	select {
	case s.events <- event:
		return true
	case <-s.ctx.Done():
		return false
	}
}

// post 向 WebChannel 发送一次表单请求并合并响应 Cookie，返回响应头与正文，stage 是错误说明中的步骤名
func (s *BidiSession) post(ctx context.Context, stage string, query url.Values, form string) (http.Header, []byte, error) {
	requestURL := s.webChannelURL() + "?" + query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, strings.NewReader(form))
	if err != nil {
		return nil, nil, fmt.Errorf("创建 bidi WebChannel %s: %w", stage, err)
	}
	request.Header = s.cloneHeaders()
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := sendHTTP(s.client, request)
	if err != nil {
		return nil, nil, fmt.Errorf("执行 bidi WebChannel %s: %w", stage, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("读取 bidi WebChannel %s: %w", stage, err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, nil, webChannelError(response.StatusCode, body)
	}
	return response.Header, body, s.mergeCookies(response, requestURL)
}

// handshake 执行 WebChannel 初始化握手（POST count=0），获取 gsessionid 与 SID 并递增 rid
func (s *BidiSession) handshake(ctx context.Context, protocolHeaders http.Header) error {
	query := url.Values{
		"VER":               []string{"8"},
		"RID":               []string{strconv.FormatInt(s.rid, 10)},
		"CVER":              []string{"22"},
		"X-HTTP-Session-Id": []string{"gsessionid"},
		"$httpHeaders":      []string{webChannelAuthHeaders(protocolHeaders)},
		"zx":                []string{newWebChannelZX()},
		"t":                 []string{"1"},
	}
	header, body, err := s.post(ctx, "handshake", query, "count=0")
	if err != nil {
		return err
	}
	s.gsessionID = strings.TrimSpace(header.Get("X-HTTP-Session-Id"))
	if s.gsessionID == "" {
		return fmt.Errorf("bidi WebChannel handshake 缺少 gsessionid")
	}
	sid, err := parseWebChannelHandshake(bytes.NewReader(body))
	if err != nil {
		return err
	}
	s.sid = sid
	s.rid++
	return nil
}

// sendProtected 为客户端消息在 proofAt 处写入 fresh proof 后排入前向通道
// 页面提示词在 Playground 通道为 binding，在 Build 通道为消息用户文本 text
func (s *BidiSession) sendProtected(ctx context.Context, body []byte, proofAt int, binding string, text string, qualifies bool, wait bool) error {
	page := binding
	if s.buildPath != "" {
		page = text
	}
	return s.sendProtectedPage(ctx, body, proofAt, binding, page, qualifies, wait)
}

func (s *BidiSession) sendProtectedPage(ctx context.Context, body []byte, proofAt int, binding string, page string, qualifies bool, wait bool) error {
	requestCtx, cancel := context.WithCancel(ctx)
	stopSession := context.AfterFunc(s.ctx, cancel)
	defer func() {
		stopSession()
		cancel()
	}()
	prepared, err := s.worker.Prepare(requestCtx, ProtectedRequest{
		URL: s.webChannelURL(), Headers: http.Header{"Content-Type": []string{JSONProtobufContentType}},
		Body: body, ProofAt: proofAt, Prompt: binding, PagePrompt: page,
	})
	if err != nil {
		return fmt.Errorf("准备 bidi fresh WAA proof: %w", err)
	}
	return s.enqueueMessage(requestCtx, prepared.Payload(), qualifies, wait)
}

// enqueueMessages 按顺序排入不带 proof 的多条消息并等待全部送达，qualifies 记在最后一条
func (s *BidiSession) enqueueMessages(ctx context.Context, messages [][]byte, qualifies bool) error {
	for index, message := range messages {
		if err := s.enqueueMessage(ctx, message, qualifies && index == len(messages)-1, true); err != nil {
			return err
		}
	}
	return nil
}

// enqueueMessage 按调用顺序把消息交给前向通道，wait 为 true 时等待该消息的 ACK
func (s *BidiSession) enqueueMessage(ctx context.Context, payload []byte, qualifies bool, wait bool) error {
	s.outboxOnce.Do(func() {
		s.outboxWake = make(chan struct{}, 1)
		go s.runForwardChannel()
	})
	entry := bidiOutgoing{payload: payload, qualifies: qualifies}
	if wait {
		entry.done = make(chan error, 1)
	}
	s.outboxMu.Lock()
	if s.outboxErr != nil {
		err := s.outboxErr
		s.outboxMu.Unlock()
		return err
	}
	s.outbox = append(s.outbox, entry)
	s.outboxMu.Unlock()
	select {
	case s.outboxWake <- struct{}{}:
	default:
	}
	if !wait {
		return nil
	}
	select {
	case err := <-entry.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// runForwardChannel 像官网 WebChannel 一样把排队消息合并为多条 req 的 POST 发送，最多 bidiForwardRequestLimit 个同时在途，请求头按 RID 顺序写入连接
func (s *BidiSession) runForwardChannel() {
	slots := make(chan struct{}, bidiForwardRequestLimit)
	for {
		select {
		case <-s.ctx.Done():
			s.failOutbox(s.ctx.Err())
			return
		case <-s.outboxWake:
		}
		for {
			slots <- struct{}{}
			s.outboxMu.Lock()
			count := min(len(s.outbox), bidiForwardBatchLimit)
			batch := append([]bidiOutgoing(nil), s.outbox[:count]...)
			s.outbox = s.outbox[count:]
			s.outboxMu.Unlock()
			if count == 0 {
				<-slots
				break
			}
			order := s.nextForward(count)
			written := make(chan struct{})
			wrote := sync.OnceFunc(func() { close(written) })
			go func() {
				err := s.postBatch(withRequestWroteHeaders(s.ctx, wrote), batch, order)
				if err != nil {
					s.failOutbox(err)
				}
				wrote()
				<-slots
				for _, entry := range batch {
					if entry.done != nil {
						entry.done <- err
					}
				}
			}()
			<-written
		}
	}
}

// failOutbox 让尚未发送与后续排队的消息返回前向通道错误，会话丢失时停止后向长连接，由它报出 ErrBidiSessionLost
func (s *BidiSession) failOutbox(err error) {
	s.outboxMu.Lock()
	pending := s.outbox
	s.outbox = nil
	if s.outboxErr == nil {
		s.outboxErr = err
	}
	if errors.Is(err, ErrBidiSessionLost) && s.stopBackchannel != nil {
		s.stopBackchannel()
	}
	s.outboxMu.Unlock()
	for _, entry := range pending {
		if entry.done != nil {
			entry.done <- err
		}
	}
}

// forwardOrder 是一个前向 POST 的序号：aid 为发出时已解码的最高下行包序号，offset 为它之前的累计消息数
type forwardOrder struct {
	aid, rid, offset int64
}

// nextForward 为携带 count 条消息的前向 POST 分配序号，按发出顺序调用
func (s *BidiSession) nextForward(count int) forwardOrder {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	order := forwardOrder{aid: s.aid, rid: s.rid, offset: s.offset}
	s.rid++
	s.offset += int64(count)
	return order
}

// postBatch 以序号 order 发送一批前向消息（req0..reqN）并等待 ACK，任一步骤失败时回滚本批登记的资格计数
func (s *BidiSession) postBatch(ctx context.Context, batch []bidiOutgoing, order forwardOrder) (resultErr error) {
	qualifying := 0
	for _, entry := range batch {
		if entry.qualifies {
			s.beginQualificationAttempt()
			qualifying++
		}
	}
	defer func() {
		if resultErr != nil {
			for range qualifying {
				s.rollbackQualificationAttempt()
			}
		}
	}()
	requestCtx, cancel := context.WithCancel(ctx)
	stopSession := context.AfterFunc(s.ctx, cancel)
	defer func() {
		stopSession()
		cancel()
	}()
	query := url.Values{
		"VER":        []string{"8"},
		"gsessionid": []string{s.gsessionID},
		"SID":        []string{s.sid},
		"RID":        []string{strconv.FormatInt(order.rid, 10)},
		"AID":        []string{strconv.FormatInt(order.aid, 10)},
		"zx":         []string{newWebChannelZX()},
		"t":          []string{"1"},
	}
	var form strings.Builder
	form.WriteString("count=" + strconv.Itoa(len(batch)) + "&ofs=" + strconv.FormatInt(order.offset, 10))
	for index, entry := range batch {
		form.WriteString("&req" + strconv.Itoa(index) + "___data__=" + url.QueryEscape(string(entry.payload)))
	}
	_, body, err := s.post(requestCtx, "message", query, form.String())
	if err != nil {
		return err
	}
	return parseWebChannelACK(bytes.NewReader(body))
}

// runBackchannel 持续维持下行长轮询，建连后遇网络错误退避 250ms 以最新 aid 续连
// 退出时按序关闭 wireEvents、等待转发结束、取消会话上下文、释放账户租约并关闭 done
func (s *BidiSession) runBackchannel(ready chan<- error) {
	established := false
	readyOnce := sync.Once{}
	reportReady := func(err error) {
		readyOnce.Do(func() {
			if err == nil {
				established = true
			}
			ready <- err
			close(ready)
		})
	}
	var streamErr error
	terminalEvent := false
	defer func() {
		readyErr := streamErr
		if readyErr == nil && s.ctx.Err() != nil {
			readyErr = s.ctx.Err()
		}
		reportReady(readyErr)
		if streamErr != nil && s.ctx.Err() == nil {
			s.emit(BidiEvent{Kind: BidiEventError, Err: streamErr})
		}
		if s.ctx.Err() == nil && !terminalEvent {
			s.emit(BidiEvent{Kind: BidiEventClosed})
		}
		close(s.wireEvents)
		if <-s.forwarding {
			<-s.forwardDone
		} else {
			close(s.events)
			close(s.forwardDone)
		}
		s.cancel()
		if s.release != nil {
			s.releaseMu.Lock()
			s.releaseErr = s.release()
			s.releaseMu.Unlock()
		}
		close(s.done)
	}()
	ctx, stop := context.WithCancel(s.ctx)
	defer stop()
	s.outboxMu.Lock()
	s.stopBackchannel = stop
	s.outboxMu.Unlock()
	first := true
	for s.ctx.Err() == nil {
		_, err := s.readBackchannel(ctx, first, reportReady)
		first = false
		if ctx.Err() != nil && s.ctx.Err() == nil {
			streamErr = ErrBidiSessionLost
			return
		}
		if err != nil {
			if errors.Is(err, errBidiWebChannelClosed) {
				terminalEvent = true
				return
			}
			if s.ctx.Err() != nil {
				return
			}
			var networkErr *bidiBackchannelNetworkError
			if established && errors.As(err, &networkErr) {
				timer := time.NewTimer(250 * time.Millisecond)
				select {
				case <-timer.C:
				case <-s.ctx.Done():
					timer.Stop()
					return
				}
				timer.Stop()
				continue
			}
			streamErr = err
			return
		}
	}
}

func (s *BidiSession) readBackchannel(ctx context.Context, first bool, ready func(error)) (int, error) {
	s.stateMu.Lock()
	aid := s.aid
	s.stateMu.Unlock()
	query := url.Values{
		"gsessionid": []string{s.gsessionID},
		"VER":        []string{"8"},
		"RID":        []string{"rpc"},
		"SID":        []string{s.sid},
		"AID":        []string{strconv.FormatInt(aid, 10)},
		"CI":         []string{"0"},
		"TYPE":       []string{"xmlhttp"},
		"zx":         []string{newWebChannelZX()},
		"t":          []string{"1"},
	}
	requestURL := s.webChannelURL() + "?" + query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return 0, fmt.Errorf("创建 bidi WebChannel backchannel: %w", err)
	}
	request.Header = s.cloneHeaders()
	response, err := sendHTTP(s.client, request)
	if err != nil {
		if first {
			ready(err)
		}
		return 0, &bidiBackchannelNetworkError{err: fmt.Errorf("执行 bidi WebChannel backchannel: %w", err)}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(response.Body)
		if readErr != nil {
			return 0, readErr
		}
		return 0, webChannelError(response.StatusCode, body)
	}
	if err := s.mergeCookies(response, requestURL); err != nil {
		return 0, err
	}
	if first {
		ready(nil)
	}
	parsed := 0
	err = readWebChannelFrames(bidiBackchannelReader{source: response.Body}, func(frame json.RawMessage) error {
		count, frameErr := s.consumeBackchannelFrame(frame)
		parsed += count
		return frameErr
	})
	if errors.Is(err, io.EOF) {
		err = nil
	} else if errors.Is(err, io.ErrUnexpectedEOF) {
		err = &bidiBackchannelNetworkError{err: err}
	}
	return parsed, err
}

// bidiBackchannelReader 把 backchannel 响应体的非 EOF 读取错误标为可重连网络错误，帧格式与协议解析错误保持原样
type bidiBackchannelReader struct {
	source io.Reader
}

func (reader bidiBackchannelReader) Read(buffer []byte) (int, error) {
	count, err := reader.source.Read(buffer)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return count, &bidiBackchannelNetworkError{err: err}
	}
	return count, err
}

// consumeBackchannelFrame 按序消费下行包 [[aid, payload], ...]
// 丢弃 aid <= s.aid 的重复包，仅在 payload 解码成功后推进 s.aid 以便重连重收未处理帧
func (s *BidiSession) consumeBackchannelFrame(raw json.RawMessage) (int, error) {
	envelopes, err := rawArray(raw, "$webchannel", raw)
	if err != nil {
		return 0, withBidiMethod(err)
	}
	parsed := 0
	for index, envelopeRaw := range envelopes {
		envelope, err := rawArray(envelopeRaw, fmt.Sprintf("$webchannel[%d]", index), raw)
		if err != nil {
			return parsed, withBidiMethod(err)
		}
		if len(envelope) < 2 {
			return parsed, &ProtocolEvidenceError{
				Method: "BidiGenerateContent", Path: fmt.Sprintf("$webchannel[%d]", index),
				Detail: "WebChannel envelope 字段不足", Raw: cloneRaw(envelopeRaw),
			}
		}
		aid, err := rawInt64(envelope[0], fmt.Sprintf("$webchannel[%d][0]", index), raw)
		if err != nil {
			return parsed, withBidiMethod(err)
		}
		s.stateMu.Lock()
		duplicate := aid <= s.aid
		s.stateMu.Unlock()
		if duplicate {
			continue
		}
		events, err := s.parsePayload(envelope[1])
		if err != nil {
			return parsed, err
		}
		s.stateMu.Lock()
		if aid > s.aid {
			s.aid = aid
		}
		s.stateMu.Unlock()
		parsed++
		for _, event := range events {
			s.recordScopedModelAccess(&event)
			if event.Kind == BidiEventSessionResumption {
				token := strings.TrimSpace(event.SessionToken)
				if token != "" {
					s.stateMu.Lock()
					previous := s.latestResumptionToken
					s.stateMu.Unlock()
					if token != previous {
						if err := s.lease.ReplaceResource(previous, token, "bidi-session"); err != nil {
							return parsed, fmt.Errorf("绑定 bidi 恢复令牌: %w", err)
						}
						s.stateMu.Lock()
						s.latestResumptionToken = token
						s.stateMu.Unlock()
					}
				}
			}
			if !s.emit(event) {
				return parsed, s.ctx.Err()
			}
			if event.Kind == BidiEventClosed || event.Kind == BidiEventError || event.Kind == BidiEventGoAway && event.TimeLeft == "0s" {
				return parsed, errBidiWebChannelClosed
			}
		}
	}
	return parsed, nil
}

func (s *BidiSession) recordScopedModelAccess(event *BidiEvent) {
	if event.Kind == BidiEventError {
		if cooldown, ok := QuotaCooldownForError(event.Err, time.Now()); ok {
			scope := s.modelAccessScope
			if scope == "" {
				scope = s.model
			}
			scope = s.lease.CooldownScope(scope)
			if cooldown.Global {
				scope = ""
			}
			checkedAt := s.finishQualificationAttempt(true)
			if _, _, err := s.lease.pool.MarkQuotaCooldownIfGeneration(s.accountID, scope, s.lease.ModelAccessGeneration(), checkedAt, cooldown); err != nil {
				event.Err = errors.Join(event.Err, err)
			} else {
				s.notifyModelAccessChanged()
			}
			return
		}
	}
	if s.modelAccessScope == "" {
		return
	}
	if event.Kind == BidiEventError && DefinitiveAuthenticationFailure(event.Err) {
		checkedAt := s.finishQualificationAttempt(true)
		if err := s.lease.confirmAuthenticationFailureAt(s.ctx, event.Err, checkedAt); err != nil {
			event.Err = errors.Join(event.Err, err)
		}
		return
	}
	if event.Kind != BidiEventTurnComplete {
		return
	}
	checkedAt := s.finishQualificationAttempt(false)
	if checkedAt.IsZero() {
		return
	}
	if err := s.lease.markAuthenticationValidAt(checkedAt); err != nil {
		slog.Error("Bidi 账户认证状态保存失败", "account", s.accountID, "error", err)
	}
	accountID := s.accountID
	accessScope := s.lease.CooldownScope(s.modelAccessScope)
	generation := s.lease.ModelAccessGeneration()
	go func() {
		changed, err := s.lease.pool.MarkModelAccessVerifiedIfGeneration(
			accountID, accessScope, generation, checkedAt,
		)
		if err != nil {
			slog.Error("Bidi 媒体资格保存失败", "account", accountID, "model", s.model, "error", err)
			return
		}
		if changed {
			s.notifyModelAccessChanged()
		}
	}()
}

// beginQualificationAttempt 登记当前双向轮次中的资格请求
func (s *BidiSession) beginQualificationAttempt() {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.qualificationPending == 0 {
		s.qualificationCheckedAt = s.nextQualificationCheckedAtLocked()
	}
	s.qualificationPending++
}

// rollbackQualificationAttempt 撤销发送失败的资格请求
func (s *BidiSession) rollbackQualificationAttempt() {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.qualificationPending == 0 {
		return
	}
	s.qualificationPending--
	if s.qualificationPending == 0 {
		s.qualificationCheckedAt = time.Time{}
	}
}

// finishQualificationAttempt 结束当前资格轮次并返回其顺序时间
func (s *BidiSession) finishQualificationAttempt(allowUnbound bool) time.Time {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.qualificationPending > 0 {
		checkedAt := s.qualificationCheckedAt
		s.qualificationPending = 0
		s.qualificationCheckedAt = time.Time{}
		return checkedAt
	}
	if allowUnbound {
		last := s.qualificationLastAt
		if leaseCheckedAt := s.lease.CheckedAt(); last.Before(leaseCheckedAt) {
			last = leaseCheckedAt
		}
		checkedAt := last.Add(time.Nanosecond)
		s.qualificationLastAt = checkedAt
		return checkedAt
	}
	return time.Time{}
}

// nextQualificationCheckedAtLocked 返回会话内严格递增的资格顺序时间，调用方持有 s.stateMu
func (s *BidiSession) nextQualificationCheckedAtLocked() time.Time {
	last := s.qualificationLastAt
	if leaseCheckedAt := s.lease.CheckedAt(); last.Before(leaseCheckedAt) {
		last = leaseCheckedAt
	}
	checkedAt := time.Now().UTC()
	if !checkedAt.After(last) {
		checkedAt = last.Add(time.Nanosecond)
	}
	s.qualificationLastAt = checkedAt
	return checkedAt
}

func (s *BidiSession) terminate() error {
	s.stateMu.Lock()
	rid := s.rid
	s.stateMu.Unlock()
	query := url.Values{
		"VER":        []string{"8"},
		"gsessionid": []string{s.gsessionID},
		"SID":        []string{s.sid},
		"RID":        []string{strconv.FormatInt(rid, 10)},
		"TYPE":       []string{"terminate"},
		"zx":         []string{newWebChannelZX()},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.webChannelURL()+"?"+query.Encode(), nil)
	if err != nil {
		return fmt.Errorf("创建 bidi WebChannel terminate: %w", err)
	}
	request.Header = s.cloneHeaders()
	request.Header.Set("Content-Type", "text/plain;charset=UTF-8")
	response, err := sendHTTP(s.client, request)
	if err != nil {
		return fmt.Errorf("执行 bidi WebChannel terminate: %w", err)
	}
	defer response.Body.Close()
	_, readErr := io.Copy(io.Discard, response.Body)
	return readErr
}

func (s *BidiSession) emit(event BidiEvent) bool {
	select {
	case s.wireEvents <- event:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *BidiSession) mergeCookies(response *http.Response, requestURL string) error {
	setCookies := response.Header.Values("Set-Cookie")
	if len(setCookies) == 0 {
		return nil
	}
	if err := s.lease.MergeSetCookieHeaders(setCookies, requestURL, time.Now()); err != nil {
		return fmt.Errorf("合并 bidi WebChannel Cookie: %w", err)
	}
	state, err := s.lease.ReloadStorageState()
	if err != nil {
		return fmt.Errorf("读取 bidi WebChannel Cookie: %w", err)
	}
	cookie, err := state.CookieHeader(s.webChannelURL(), time.Now())
	if err != nil {
		return fmt.Errorf("构造 bidi WebChannel Cookie: %w", err)
	}
	s.headerMu.Lock()
	s.headers.Set("Cookie", cookie)
	s.headerMu.Unlock()
	return nil
}

func (s *BidiSession) cloneHeaders() http.Header {
	s.headerMu.RLock()
	defer s.headerMu.RUnlock()
	return s.headers.Clone()
}

func webChannelHeaders(protocolHeaders http.Header) http.Header {
	headers := make(http.Header)
	for _, name := range []string{
		"Accept", "Accept-Language", "User-Agent", "Origin", "Referer", "Sec-Fetch-Dest", "Sec-Fetch-Mode", "Sec-Fetch-Site", "Cookie",
	} {
		for _, value := range protocolHeaders.Values(name) {
			headers.Add(name, value)
		}
	}
	return headers
}

func webChannelAuthHeaders(headers http.Header) string {
	return strings.Join([]string{
		"Authorization:" + headers.Get("Authorization"),
		"X-Goog-Api-Key:" + headers.Get("X-Goog-Api-Key"),
		"X-Goog-AuthUser:" + headers.Get("X-Goog-Authuser"),
		"X-WebChannel-Content-Type:" + JSONProtobufContentType,
	}, "\r\n") + "\r\n"
}

func parseWebChannelHandshake(source io.Reader) (string, error) {
	var frame json.RawMessage
	if err := readWebChannelFrames(source, func(raw json.RawMessage) error {
		if frame == nil {
			frame = cloneRaw(raw)
		}
		return nil
	}); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	root, err := rawArray(frame, "$handshake", frame)
	if err != nil {
		return "", withBidiMethod(err)
	}
	if len(root) != 1 {
		return "", &ProtocolEvidenceError{Method: "BidiGenerateContent", Path: "$handshake", Detail: "握手 envelope 数量无效", Raw: frame}
	}
	envelope, err := rawArray(root[0], "$handshake[0]", frame)
	if err != nil {
		return "", withBidiMethod(err)
	}
	control, err := rawArray(rawAt(envelope, 1), "$handshake[0][1]", frame)
	if err != nil {
		return "", withBidiMethod(err)
	}
	marker, err := rawString(rawAt(control, 0), "$handshake[0][1][0]", frame)
	if err != nil {
		return "", withBidiMethod(err)
	}
	if marker != "c" {
		return "", &ProtocolEvidenceError{Method: "BidiGenerateContent", Path: "$handshake[0][1][0]", Detail: "握手类型不是 c", Raw: frame}
	}
	sid, err := rawString(rawAt(control, 1), "$handshake[0][1][1]", frame)
	if err != nil || sid == "" {
		if err != nil {
			return "", withBidiMethod(err)
		}
		return "", &ProtocolEvidenceError{Method: "BidiGenerateContent", Path: "$handshake[0][1][1]", Detail: "握手 SID 为空", Raw: frame}
	}
	return sid, nil
}

func parseWebChannelACK(source io.Reader) error {
	var frame json.RawMessage
	if err := readWebChannelFrames(source, func(raw json.RawMessage) error {
		if frame == nil {
			frame = cloneRaw(raw)
		}
		return nil
	}); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	ack, err := rawArray(frame, "$ack", frame)
	if err != nil {
		return withBidiMethod(err)
	}
	if len(ack) != 3 {
		return &ProtocolEvidenceError{Method: "BidiGenerateContent", Path: "$ack", Detail: "WebChannel ACK 字段数量无效", Raw: frame}
	}
	if _, err := rawInt64(ack[0], "$ack[0]", frame); err != nil {
		return withBidiMethod(err)
	}
	if _, err := rawInt64(ack[1], "$ack[1]", frame); err != nil {
		return withBidiMethod(err)
	}
	if _, err := rawInt64(ack[2], "$ack[2]", frame); err != nil {
		return withBidiMethod(err)
	}
	return nil
}

// readWebChannelFrames 解析 WebChannel 分帧流：每帧为 "<UTF-16 码元长度>\n<JSON>"
func readWebChannelFrames(source io.Reader, emit func(json.RawMessage) error) error {
	reader := bufio.NewReader(source)
	for {
		lengthLine, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		length, err := strconv.Atoi(strings.TrimSpace(lengthLine))
		if err != nil || length < 0 {
			return fmt.Errorf("bidi WebChannel frame 长度无效: %q", strings.TrimSpace(lengthLine))
		}
		frame, err := readUTF16Units(reader, length)
		if err != nil {
			return fmt.Errorf("读取 bidi WebChannel frame: %w", err)
		}
		if !json.Valid(frame) {
			return &ProtocolEvidenceError{Method: "BidiGenerateContent", Path: "$webchannel", Detail: "frame 不是有效 JSON", Raw: cloneRaw(frame)}
		}
		if err := emit(frame); err != nil {
			return err
		}
	}
}

// readUTF16Units 读取 WebChannel 长度前缀所计的 UTF-16 码元数对应的 UTF-8 文本
func readUTF16Units(reader *bufio.Reader, units int) ([]byte, error) {
	frame := make([]byte, 0, units)
	for units > 0 {
		value, size, err := reader.ReadRune()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		if value == utf8.RuneError && size == 1 {
			return nil, fmt.Errorf("bidi WebChannel frame 含无效 UTF-8")
		}
		frame = utf8.AppendRune(frame, value)
		units -= utf16.RuneLen(value)
	}
	if units < 0 {
		return nil, fmt.Errorf("bidi WebChannel frame 长度截断代理对")
	}
	return frame, nil
}

// newWebChannelRID 生成 [10000, 99999] 范围内的随机初始 RID
func newWebChannelRID() int64 {
	var raw [4]byte
	rand.Read(raw[:])
	return int64(binary.BigEndian.Uint32(raw[:])%90000) + 10000
}

func newWebChannelZX() string {
	var raw [8]byte
	rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}
