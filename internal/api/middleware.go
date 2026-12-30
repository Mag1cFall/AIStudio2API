package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
)

type accessLogContextKey struct{}

// accessLogMetadata 在单次 HTTP 请求生命周期内汇总访问日志字段，由 requestLoggingMiddleware 注入 ctx
// mu 保护结构体全部可变字段；start 释放 mu 后再回调 admin.RecordAccessStart
type accessLogMetadata struct {
	mu                     sync.Mutex
	admin                  AdminService
	method                 string
	path                   string
	started                bool
	generation             bool
	model                  string
	account                string
	channel                string
	finishReason           string
	err                    string
	canceled               bool
	detached               bool
	failureStatus          int
	streamErr              error // 错误事件投递超时后，供消费端从请求上下文恢复流尾错误
	firstEvent             time.Duration
	firstOutput            int64
	lastOutput             time.Duration
	outputChunks           int
	reasoningChunks        int
	maxChunkGap            time.Duration
	nonStream              bool
	trailingError          string
	upstreamBytes          int64
	usage                  *aistudio.Usage
	toolCalls              int
	replyTool              bool
	replyToolCalls         int
	replyToolContinuations int
	inputMessages          int
	inputTextChars         int
	inputMedia             int
	inputMediaBytes        int64
	inputFiles             int
	temperature            string
	topP                   string
	thinking               string
	maxOutputTokens        string
	requestID              string
	modelGroup             string
	startedAt              time.Time
	queueWait              time.Duration
	queuedUntil            time.Time
	attemptStart           time.Duration
	attemptFailedAt        time.Time
	proof                  ProofTiming
	attempts               []RequestAttempt
	upstreamCalls          []UpstreamCall
	searched               bool
	outputImages           int
	outputSongs            int
	audioSeconds           int64
	audioVideoSeconds      int64
	authorized             bool
	apiKey                 string
}

type accessLogResponseWriter struct {
	http.ResponseWriter
	status   int
	metadata *accessLogMetadata
}

func (writer *accessLogResponseWriter) WriteHeader(status int) {
	if writer.status != 0 {
		return
	}
	writer.status = status
	writer.ResponseWriter.WriteHeader(status)
}

func (writer *accessLogResponseWriter) Write(data []byte) (int, error) {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	return writer.ResponseWriter.Write(data)
}

// FlushError 记录状态并向响应控制器返回底层刷新错误
func (writer *accessLogResponseWriter) FlushError() error {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	return flushResponse(writer.ResponseWriter)
}

func (writer *accessLogResponseWriter) Unwrap() http.ResponseWriter {
	return writer.ResponseWriter
}

func (writer *accessLogResponseWriter) setError(message string) {
	if message = strings.TrimSpace(message); message != "" {
		writer.metadata.mu.Lock()
		writer.metadata.err = message
		writer.metadata.mu.Unlock()
	}
}

func (metadata *accessLogMetadata) start(force bool) {
	metadata.mu.Lock()
	if metadata.started || !force && metadata.account == "" {
		metadata.mu.Unlock()
		return
	}
	metadata.started = true
	admin := metadata.admin
	entry := AccessLog{
		Method: metadata.method, Path: metadata.path, Model: metadata.model, Account: metadata.account, Channel: metadata.channel,
		Temperature: metadata.temperature, TopP: metadata.topP, Thinking: metadata.thinking,
		MaxOutputTokens: metadata.maxOutputTokens, Generation: metadata.generation, RequestID: metadata.requestID,
		InputMessages: metadata.inputMessages, InputTextChars: metadata.inputTextChars,
		InputMedia: metadata.inputMedia, InputMediaBytes: metadata.inputMediaBytes, InputFiles: metadata.inputFiles,
	}
	metadata.mu.Unlock()
	if admin != nil {
		admin.RecordAccessStart(entry)
	}
}

// finished 生成请求结束时的访问日志快照，status 为已写出的 HTTP 状态码，disconnected 表示客户端连接已断开
// 客户端断开且未 Detach 时状态记为 499，响应头已以 200 提交的失败取 failureStatus，并为未定态的 upstreamCalls 补全终态
func (metadata *accessLogMetadata) finished(status int, disconnected bool) AccessLog {
	metadata.mu.Lock()
	defer metadata.mu.Unlock()
	canceled := metadata.canceled || !metadata.detached && disconnected
	message := metadata.err
	if canceled {
		status = 499
		if message == "" {
			message = context.Canceled.Error()
		}
	} else if status < http.StatusBadRequest && metadata.failureStatus >= http.StatusBadRequest {
		status = metadata.failureStatus
	}
	calls := slices.Clone(metadata.upstreamCalls)
	for i := range calls {
		if calls[i].State != "" {
			continue
		}
		if status == 499 || len(calls) > 1 {
			calls[i].State = "cancelled"
		} else if status >= http.StatusBadRequest || metadata.err != "" {
			calls[i].State = "failed"
		} else {
			calls[i].State = "completed"
		}
	}
	return AccessLog{
		Status: status, FirstEvent: metadata.firstEvent, FirstOutput: metadata.firstOutput,
		LastOutput: metadata.lastOutput, OutputChunks: metadata.outputChunks, ReasoningChunks: metadata.reasoningChunks, MaxChunkGap: metadata.maxChunkGap,
		NonStream:     metadata.nonStream,
		TrailingError: metadata.trailingError, QueueWait: metadata.queueWait, AttemptStart: metadata.attemptStart, Proof: metadata.proof,
		UpstreamBytes: metadata.upstreamBytes, Usage: metadata.usage, ToolCalls: metadata.toolCalls,
		ReplyTool: metadata.replyTool, ReplyToolCalls: metadata.replyToolCalls, ReplyToolContinuations: metadata.replyToolContinuations,
		InputMessages: metadata.inputMessages, InputTextChars: metadata.inputTextChars,
		InputMedia: metadata.inputMedia, InputMediaBytes: metadata.inputMediaBytes, InputFiles: metadata.inputFiles,
		Temperature: metadata.temperature, TopP: metadata.topP, Thinking: metadata.thinking, MaxOutputTokens: metadata.maxOutputTokens,
		RequestID: metadata.requestID, Model: metadata.model, ModelGroup: metadata.modelGroup, Account: metadata.account, Channel: metadata.channel,
		FinishReason: metadata.finishReason, Error: message, Canceled: canceled, Generation: metadata.generation,
		Attempts: slices.Clone(metadata.attempts), UpstreamCalls: calls, Searched: metadata.searched,
		OutputImages: metadata.outputImages, OutputSongs: metadata.outputSongs,
		AudioSeconds: metadata.audioSeconds, AudioVideoSeconds: metadata.audioVideoSeconds,
		Authorized: metadata.authorized, APIKey: metadata.apiKey,
	}
}

func (metadata *accessLogMetadata) id() string {
	metadata.mu.Lock()
	defer metadata.mu.Unlock()
	return metadata.requestID
}

// MarkAccessLogScheduled 在取得本次执行账户时累计排队时间并记录尝试开始时刻：排队从进入服务或上一次尝试失败算起，不含失败尝试的执行时间
// 一次多路的请求各路同时排队，同一段时间只计一次，queuedUntil 为已计入排队的截止时刻
func MarkAccessLogScheduled(ctx context.Context) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		if !metadata.startedAt.IsZero() {
			now := time.Now()
			waitedFrom := metadata.startedAt
			for _, at := range []time.Time{metadata.attemptFailedAt, metadata.queuedUntil} {
				if at.After(waitedFrom) {
					waitedFrom = at
				}
			}
			metadata.queueWait += now.Sub(waitedFrom)
			metadata.queuedUntil = now
			metadata.attemptStart = now.Sub(metadata.startedAt)
		}
		metadata.mu.Unlock()
	}
}

// DetachAccessLog 标记请求的生成不随客户端连接关闭而结束，访问日志的状态按生成结果记录
func DetachAccessLog(ctx context.Context) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.detached = true
		metadata.mu.Unlock()
	}
}

// markAccessLogAuthorized 标记请求已通过公开 API key 校验，apiKey 是所用 key 的标识，没有配置 key 时为空
func markAccessLogAuthorized(ctx context.Context, apiKey string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.authorized = true
		metadata.apiKey = apiKey
		metadata.mu.Unlock()
	}
}

func accessLogAPIKey(ctx context.Context) string {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		defer metadata.mu.Unlock()
		return metadata.apiKey
	}
	return ""
}

// AddAccessLogAttempt 追加一次未成功的上游尝试
func AddAccessLogAttempt(ctx context.Context, attempt RequestAttempt) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.attempts = append(metadata.attempts, attempt)
		metadata.attemptFailedAt = time.Now()
		metadata.mu.Unlock()
	}
}

// ProofTiming 是请求各次生成 WAA proof 的累计耗时：Total 为整个准备过程，其中等待操作锁、界面操作、等待 VM 重建与 VM 生成 proof 分项累计
type ProofTiming struct {
	Total       time.Duration
	Lock        time.Duration
	Interaction time.Duration
	Refresh     time.Duration
	Compute     time.Duration
	// SettingsSkipped 是空闲不够而没有做的运行设置步数
	SettingsSkipped int
}

// AddAccessLogProof 累计请求等待并生成 WAA proof 的总耗时与分项
func AddAccessLogProof(ctx context.Context, timing ProofTiming) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.proof.Total += timing.Total
		metadata.proof.Lock += timing.Lock
		metadata.proof.Interaction += timing.Interaction
		metadata.proof.Refresh += timing.Refresh
		metadata.proof.Compute += timing.Compute
		metadata.proof.SettingsSkipped += timing.SettingsSkipped
		metadata.mu.Unlock()
	}
}

// SetAccessLogFirstEvent 写入首个上游语义事件耗时与该事件所在帧已累计的思考与回复 token 数，仅首次调用生效
func SetAccessLogFirstEvent(ctx context.Context, firstEvent time.Duration, firstOutput int64) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		if metadata.firstEvent == 0 {
			metadata.firstEvent = firstEvent
			metadata.firstOutput = firstOutput
		}
		metadata.mu.Unlock()
	}
}

// SetAccessLogGenerationConfig 将请求标记为生成请求并记录温度、TopP、思考与最大输出参数
func SetAccessLogGenerationConfig(ctx context.Context, config aistudio.GenerationConfig) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.generation = true
		metadata.temperature = formatLogFloat(config.Temperature)
		metadata.topP = formatLogFloat(config.TopP)
		metadata.thinking = formatLogThinking(config)
		metadata.maxOutputTokens = formatLogInt(config.MaxOutputTokens)
		metadata.mu.Unlock()
	}
}

// SetAccessLogGenerationInput 统计生成请求的输入消息、字符、媒体与文件数，并同步 requestID
func SetAccessLogGenerationInput(ctx context.Context, request aistudio.GenerateRequest) {
	metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata)
	if !ok {
		return
	}
	textChars := utf8.RuneCountInString(aistudio.SystemText(request.System))
	media := 0
	var mediaBytes int64
	files := 0
	for _, content := range request.Contents {
		for _, part := range content.Parts {
			textChars += utf8.RuneCountInString(part.Text)
			if part.InlineData != nil {
				media++
				mediaBytes += int64(part.InlineData.Size())
			}
			if part.ExternalMedia != nil {
				media++
			}
			if part.File != nil {
				files++
			}
		}
	}
	metadata.mu.Lock()
	metadata.requestID = strings.TrimSpace(request.ID)
	metadata.inputMessages = len(request.Contents)
	metadata.inputTextChars = textChars
	metadata.inputMedia = media
	metadata.inputMediaBytes = mediaBytes
	metadata.inputFiles = files
	if request.Unary {
		metadata.nonStream = true
	}
	metadata.mu.Unlock()
}

func SetAccessLogUpstreamBytes(ctx context.Context, bytes int64) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.upstreamBytes = bytes
		metadata.mu.Unlock()
	}
}

// StartAccessLog 立即写入已经完成解析的请求开始记录
func StartAccessLog(ctx context.Context) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.start(true)
	}
}

func formatLogFloat(value *float64) string {
	if value == nil {
		return "默认"
	}
	return strconv.FormatFloat(*value, 'f', -1, 64)
}

func formatLogInt(value *int64) string {
	if value == nil {
		return "默认"
	}
	return strconv.FormatInt(*value, 10)
}

func formatLogThinking(config aistudio.GenerationConfig) string {
	if effort := strings.TrimSpace(config.ReasoningEffort); effort != "" {
		return effort
	}
	if config.ThinkingBudget != nil {
		return "预算" + strconv.FormatInt(*config.ThinkingBudget, 10)
	}
	return "默认"
}

// SetAccessLogTarget 写入实际模型（去掉 models/ 前缀）与账户，账户就绪时触发开始日志记录
func SetAccessLogTarget(ctx context.Context, model string, account string) {
	metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata)
	if !ok {
		return
	}
	metadata.mu.Lock()
	if model = strings.TrimSpace(model); model != "" {
		metadata.model = strings.TrimPrefix(model, "models/")
	}
	if account = strings.TrimSpace(account); account != "" {
		metadata.account = account
	}
	metadata.mu.Unlock()
	metadata.start(false)
}

func SetAccessLogChannel(ctx context.Context, channel string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.channel = strings.TrimSpace(channel)
		metadata.mu.Unlock()
	}
}

// SetAccessLogModelGroup 记录请求经由的模型组名（未经过模型组时为空）
func SetAccessLogModelGroup(ctx context.Context, group string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.modelGroup = strings.TrimSpace(group)
		metadata.mu.Unlock()
	}
}

// AccessLogModelGroup 返回请求经由的模型组名，未经过模型组时为空
func AccessLogModelGroup(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		defer metadata.mu.Unlock()
		return metadata.modelGroup
	}
	return ""
}

// responseModel 在请求经由模型组且已知实际回答模型时返回实际模型，其余返回原请求模型
func responseModel(ctx context.Context, requested, provider string) string {
	if AccessLogModelGroup(ctx) != "" && provider != "" {
		return provider
	}
	return requested
}

// SetUndeliveredStreamError 在下游队列已满、错误帧无法投递时保存原始错误，必须在关闭通道前调用。
func SetUndeliveredStreamError(ctx context.Context, err error) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.streamErr = err
		metadata.mu.Unlock()
	}
}

func incompleteStreamError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		defer metadata.mu.Unlock()
		if metadata.streamErr != nil {
			return metadata.streamErr
		}
	}
	return errIncompleteStream
}

// SetAccessLogError 记录请求最终错误并推算 failureStatus（context.Canceled 记为 499 并标记 canceled）
func SetAccessLogError(ctx context.Context, err error) {
	if err == nil {
		return
	}
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.err = strings.TrimSpace(err.Error())
		metadata.canceled = errors.Is(err, context.Canceled)
		if metadata.canceled {
			metadata.failureStatus = 499
		} else {
			metadata.failureStatus = statusFromError(err)
		}
		metadata.mu.Unlock()
	}
}

// setAccessLogFailureStatus 记录响应头以 200 提交后才确定的失败状态
func setAccessLogFailureStatus(ctx context.Context, status int) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok && status >= http.StatusBadRequest {
		metadata.mu.Lock()
		metadata.failureStatus = status
		metadata.mu.Unlock()
	}
}

// SetAccessLogNonStream 将请求标记为非流式或包含非流式输出块
func SetAccessLogNonStream(ctx context.Context) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.nonStream = true
		metadata.mu.Unlock()
	}
}

// SetAccessLogStreamMetrics 写入输出流的末次内容时刻、分块计数、思考分块数、流中最大停顿间隔及是否出现非流式输出块
func SetAccessLogStreamMetrics(ctx context.Context, nonStreamBlock bool, lastOutput time.Duration, outputChunks int, reasoningChunks int, maxChunkGap time.Duration) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		if nonStreamBlock {
			metadata.nonStream = true
		}
		metadata.lastOutput = lastOutput
		metadata.outputChunks = outputChunks
		metadata.reasoningChunks = reasoningChunks
		metadata.maxChunkGap = maxChunkGap
		metadata.mu.Unlock()
	}
}

// ResetAccessLogFirstOutput 在上游从头重新生成时清零首帧已累计的 token 数，重新生成的输出都在首个事件之后到达
func ResetAccessLogFirstOutput(ctx context.Context) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.firstOutput = 0
		metadata.mu.Unlock()
	}
}

// SetAccessLogTrailingError 写入函数调用之后上游结束生成的错误，请求仍按正常完成记录
func SetAccessLogTrailingError(ctx context.Context, err error) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.trailingError = strings.TrimSpace(err.Error())
		metadata.mu.Unlock()
	}
}

func SetAccessLogFinishReason(ctx context.Context, reason string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.finishReason = strings.TrimSpace(reason)
		metadata.mu.Unlock()
	}
}

// setAccessLogPartialResult 在消费事件失败时补齐已收到的结果，避免等待上游协程收尾，优先保留上游记录的指标。
func setAccessLogPartialResult(ctx context.Context, firstAt time.Time, firstOutput int64, usage *aistudio.Usage, toolCalls int) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		if metadata.firstEvent == 0 && !metadata.startedAt.IsZero() && !firstAt.IsZero() {
			metadata.firstEvent = firstAt.Sub(metadata.startedAt)
			metadata.firstOutput = firstOutput
		}
		if metadata.usage == nil && usage != nil {
			value := *usage
			metadata.usage = &value
		}
		metadata.toolCalls = max(metadata.toolCalls, toolCalls)
		metadata.mu.Unlock()
	}
}

func SetAccessLogGenerationResult(ctx context.Context, usage *aistudio.Usage, toolCalls int) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		if usage != nil {
			value := *usage
			metadata.usage = &value
		}
		metadata.toolCalls = toolCalls
		metadata.mu.Unlock()
	}
}

// SetAccessLogReplyTool 记录本次生成尝试是否实际启用回复工具并重置 final 调用与续接轮数计数
func SetAccessLogReplyTool(ctx context.Context, enabled bool) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.replyTool = enabled
		metadata.replyToolCalls = 0
		metadata.replyToolContinuations = 0
		metadata.mu.Unlock()
	}
}

// AddAccessLogReplyToolCall 累加本次生成解包的回复工具 final 调用次数
func AddAccessLogReplyToolCall(ctx context.Context) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.replyToolCalls++
		metadata.mu.Unlock()
	}
}

// AddAccessLogReplyToolContinuation 累加本次生成回复工具 more=true 触发的自动续接轮数
func AddAccessLogReplyToolContinuation(ctx context.Context) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.replyToolContinuations++
		metadata.mu.Unlock()
	}
}

// AddAccessLogOutputMedia 累加本次生成输出的图片张数与音频首数
func AddAccessLogOutputMedia(ctx context.Context, images, songs int) {
	if images <= 0 && songs <= 0 {
		return
	}
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.outputImages += images
		metadata.outputSongs += songs
		metadata.mu.Unlock()
	}
}

// SetAccessLogLiveDuration 记录 Live 会话的纯音频与音视频整秒时长
func SetAccessLogLiveDuration(ctx context.Context, audioSeconds, audioVideoSeconds int64) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.audioSeconds = audioSeconds
		metadata.audioVideoSeconds = audioVideoSeconds
		metadata.mu.Unlock()
	}
}

// MarkAccessLogSearch 在上游事件带有 Google 搜索依据时记下本次请求执行了搜索
func MarkAccessLogSearch(ctx context.Context, grounding *aistudio.GroundingMetadata) {
	if grounding == nil || grounding.SearchEntryPoint == nil && len(grounding.WebSearchQueries) == 0 && len(grounding.ImageSearchQueries) == 0 {
		return
	}
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.searched = true
		metadata.mu.Unlock()
	}
}

// upstreamCallObserver 返回上游调用观察器：登记每次实际调用，返回的完成回调经 sync.Once 至多记录一次终态
func (metadata *accessLogMetadata) upstreamCallObserver() func(account, model, channel string, search bool) func(state string, rateLimited bool) {
	return func(account, model, channel string, search bool) func(state string, rateLimited bool) {
		metadata.mu.Lock()
		index := len(metadata.upstreamCalls)
		metadata.upstreamCalls = append(metadata.upstreamCalls, UpstreamCall{Account: account, Model: model, Channel: channel, Search: search})
		metadata.mu.Unlock()
		var once sync.Once
		return func(state string, rateLimited bool) {
			once.Do(func() {
				metadata.mu.Lock()
				metadata.upstreamCalls[index].State = state
				metadata.upstreamCalls[index].RateLimited = rateLimited
				metadata.mu.Unlock()
			})
		}
	}
}

func requestLoggingMiddleware(admin AdminService, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		metadata := &accessLogMetadata{admin: admin, method: r.Method, path: r.URL.Path, requestID: newID("req"), startedAt: started}
		writer := &accessLogResponseWriter{ResponseWriter: w, metadata: metadata}
		ctx := context.WithValue(r.Context(), accessLogContextKey{}, metadata)
		ctx = aistudio.ContextWithUpstreamCallObserver(ctx, metadata.upstreamCallObserver())
		request := r.WithContext(ctx)
		next.ServeHTTP(writer, request)
		if admin == nil {
			return
		}
		status := writer.status
		if status == 0 {
			status = http.StatusOK
		}
		entry := metadata.finished(status, errors.Is(r.Context().Err(), context.Canceled))
		entry.Latency, entry.Method, entry.Path = time.Since(started), r.Method, r.URL.Path
		admin.RecordAccessLog(entry)
	})
}

func setAccessLogResponseError(w http.ResponseWriter, message string) {
	if writer, ok := w.(interface{ setError(string) }); ok {
		writer.setError(message)
	}
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Expose-Headers", "*")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Headers", r.Header.Get("Access-Control-Request-Headers"))
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isLoopbackRequest 判断请求来自本机且没有经反向代理转发：对端与 Host 都是回环地址，不带转发头
func isLoopbackRequest(r *http.Request) bool {
	return !remoteRequest(r) && loopbackHost(r.Host)
}

func loopbackMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackRequest(r) {
			writeAdminError(w, http.StatusForbidden, "control_plane_forbidden", "Control plane is only available from loopback")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func loopbackHost(host string) bool {
	name := host
	if hostname, _, err := net.SplitHostPort(host); err == nil {
		name = hostname
	}
	name = strings.Trim(name, "[]")
	if strings.EqualFold(name, "localhost") {
		return true
	}
	ip := net.ParseIP(name)
	return ip != nil && ip.IsLoopback()
}

// browserOriginMiddleware 在未配置 API key 时拒绝外部网页与 null 来源的浏览器请求
func browserOriginMiddleware(requiredKey func() string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(requiredKey()) != "" {
			next.ServeHTTP(w, r)
			return
		}
		originValue := strings.TrimSpace(r.Header.Get("Origin"))
		if originValue == "" {
			next.ServeHTTP(w, r)
			return
		}
		origin, err := url.Parse(originValue)
		webOrigin := err != nil || originValue == "null" || origin.Scheme == "http" || origin.Scheme == "https"
		if webOrigin && (err != nil || !loopbackHost(origin.Host)) {
			writeAuthError(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// maxPublicBodyBytes 为公开接口请求体上限，可容纳 Base64 编码后的最大文件
const maxPublicBodyBytes = openAIFileMaxBytes/3*4 + openAIFileRequestOverhead

func bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxPublicBodyBytes)
		next.ServeHTTP(w, r)
	})
}

// requestEncodingMiddleware 按 Content-Encoding 从外到内依次解压 gzip 与 zstd 请求体
// 解压后的正文同样受 maxPublicBodyBytes 约束，不支持的编码返回 415
func requestEncodingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := strings.Join(r.Header.Values("Content-Encoding"), ",")
		if header == "" {
			next.ServeHTTP(w, r)
			return
		}
		encodings := strings.Split(header, ",")
		var body io.Reader = r.Body
		for index := len(encodings) - 1; index >= 0; index-- {
			switch encoding := strings.ToLower(strings.TrimSpace(encodings[index])); encoding {
			case "", "identity":
			case "gzip", "x-gzip":
				reader, err := gzip.NewReader(body)
				if err != nil {
					writeRequestBodyError(w, r, http.StatusBadRequest, fmt.Sprintf("invalid gzip request body: %v", err))
					return
				}
				defer reader.Close()
				body = reader
			case "zstd":
				decoder, err := zstd.NewReader(body, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(uint64(maxPublicBodyBytes)))
				if err != nil {
					writeRequestBodyError(w, r, http.StatusBadRequest, fmt.Sprintf("invalid zstd request body: %v", err))
					return
				}
				defer decoder.Close()
				body = decoder
			default:
				writeRequestBodyError(w, r, http.StatusUnsupportedMediaType, fmt.Sprintf("unsupported Content-Encoding %q", encoding))
				return
			}
		}
		r.Body = http.MaxBytesReader(w, io.NopCloser(body), maxPublicBodyBytes)
		r.Header.Del("Content-Encoding")
		r.ContentLength = -1
		next.ServeHTTP(w, r)
	})
}

// sameOriginMiddleware 只放行同源页面与非浏览器的管理请求：浏览器以 Sec-Fetch-Site 写明同源时不看 Host，反向代理改写 Host 时照常可用；没有这个头时比较 Origin 与 Host
func sameOriginMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Sec-Fetch-Site") {
		case "same-origin":
			next.ServeHTTP(w, r)
			return
		case "cross-site":
			writeAdminError(w, http.StatusForbidden, "control_plane_origin_forbidden", "Control plane requires a same-origin browser request")
			return
		}
		originValue := strings.TrimSpace(r.Header.Get("Origin"))
		if originValue == "" {
			next.ServeHTTP(w, r)
			return
		}
		origin, err := url.Parse(originValue)
		if err != nil || (origin.Scheme != "http" && origin.Scheme != "https") || origin.User != nil || origin.Host == "" || !strings.EqualFold(origin.Host, r.Host) {
			writeAdminError(w, http.StatusForbidden, "control_plane_origin_forbidden", "Control plane requires a same-origin browser request")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// authMiddleware 校验公开请求的 API key，成功后记下脱敏标识并把匹配的 key 与准入时的账户范围快照放进请求上下文
func authMiddleware(keyState func() (string, map[string][]string), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		configured, accounts := keyState()
		keys := apiKeys(configured)
		label := ""
		if len(keys) > 0 {
			key, ok := matchedAPIKey(r, keys)
			if !ok {
				writeAuthError(w, r)
				return
			}
			label = apiKeyLabel(key)
			ctx := aistudio.ContextWithAPIKey(r.Context(), key)
			if scope, bound := accounts[key]; bound {
				ctx = aistudio.ContextWithAccountScope(ctx, scope)
			}
			r = r.WithContext(ctx)
		}
		markAccessLogAuthorized(r.Context(), label)
		next.ServeHTTP(w, r)
	})
}

func requestedAccount(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get("X-AIStudio-Account"))
}

// accountContextMiddleware 把 X-AIStudio-Account 请求头指定的账户放进请求上下文，账户池只用该账户
func accountContextMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if accountID := requestedAccount(r); accountID != "" {
			r = r.WithContext(aistudio.ContextWithAccount(r.Context(), accountID))
		}
		next.ServeHTTP(w, r)
	})
}

func apiKeys(configuredKeys string) []string {
	var keys []string
	for key := range strings.SplitSeq(configuredKeys, ",") {
		if key = strings.TrimSpace(key); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

func apiKeyCandidates(r *http.Request) []string {
	queryKey := ""
	if r.URL.RawQuery != "" {
		queryKey = r.URL.Query().Get("key")
	}
	candidates := []string{
		r.Header.Get("X-Goog-API-Key"),
		r.Header.Get("X-API-Key"),
		bearerToken(r.Header.Get("Authorization")),
		queryKey,
	}
	for index, candidate := range candidates {
		candidates[index] = strings.TrimSpace(candidate)
	}
	return candidates
}

func matchedAPIKey(r *http.Request, keys []string) (string, bool) {
	for _, cand := range apiKeyCandidates(r) {
		if cand == "" {
			continue
		}
		for _, key := range keys {
			if subtle.ConstantTimeCompare([]byte(cand), []byte(key)) == 1 {
				return key, true
			}
		}
	}
	return "", false
}

// apiKeyLabel 返回请求记录中 API key 的标识：圆点加 key 的末 4 个字符，不足 8 个字符的 key 只取后一半；末几位相同的 key 为同一个标识
func apiKeyLabel(key string) string {
	runes := []rune(key)
	return "••••" + string(runes[len(runes)-min(4, len(runes)/2):])
}

func bearerToken(authorization string) string {
	scheme, key, ok := strings.Cut(strings.TrimSpace(authorization), " ")
	if ok && strings.EqualFold(scheme, "Bearer") {
		return strings.TrimSpace(key)
	}
	return ""
}
