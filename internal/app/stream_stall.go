package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

type streamLimits struct{ tool, normal, extended time.Duration }

var defaultStreamLimits = streamLimits{30 * time.Second, time.Minute, 3 * time.Minute}

const streamCleanupLimit = time.Second

type streamStallError struct {
	timeout time.Duration
	tool    bool
}

func (e *streamStallError) Error() string {
	if e.tool {
		return fmt.Sprintf("工具调用后连续 %gs 无有效输出，已终止上游等待", e.timeout.Seconds())
	}
	return fmt.Sprintf("流式输出连续 %gs 无有效进展，已终止上游等待", e.timeout.Seconds())
}
func (*streamStallError) HTTPStatus() int   { return http.StatusGatewayTimeout }
func (*streamStallError) ErrorCode() string { return "stream_stall_timeout" }

func extendedStreamWait(pool *aistudio.AccountPool, model string, c aistudio.GenerationConfig) bool {
	switch strings.ToLower(strings.TrimSpace(c.ReasoningEffort)) {
	case "high", "xhigh", "extra_high", "max":
		return true
	}
	if c.ThinkingBudget != nil && *c.ThinkingBudget > 8192 || c.ImageConfig != nil || c.VideoConfig != nil || c.SpeechConfig != nil ||
		slices.Contains(c.ResponseModalities, aistudio.ResponseModalityImage) || slices.Contains(c.ResponseModalities, aistudio.ResponseModalityAudio) {
		return true
	}
	for _, capability := range []string{"image_route", "video_route", "speech_route", "music_route"} {
		if pool.ModelHasCapability(model, capability) {
			return true
		}
	}
	return false
}

type streamProgress struct {
	at                         time.Time
	kind                       aistudio.EventKind
	usage                      *aistudio.Usage
	output, reasoning          int64
	toolCalls, texts, thoughts int
}

// 解码协程也能报告隐藏的思考与暂存用量。只保存累计值，不向下游暴露隐藏内容。
type streamWatch struct {
	mu                 sync.Mutex
	progress           streamProgress
	hiddenThinkingAt   time.Time
	disabled, extended bool
	limits             streamLimits
	requestTimeout     time.Duration
	// 以下字段只在首事件胜出后由唯一读端访问。
	timer    *time.Timer
	reported time.Time
}

func (w *streamWatch) snapshot() streamProgress {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.progress
}

func (w *streamWatch) observe(e aistudio.Event, hidden bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	p := &w.progress
	kind := e.Kind
	advanced, thinking := false, false
	frame := e.FrameUsage
	if e.Usage != nil {
		frame = e.Usage
	}
	if frame != nil {
		output := frame.OutputTokens + frame.ReasoningTokens
		advanced = output > p.output
		thinking = frame.ReasoningTokens > p.reasoning
		if output >= p.output || !hidden && e.Kind == aistudio.EventUsage {
			usage := *frame
			p.usage = &usage
		}
		p.output = max(output, p.output)
		p.reasoning = max(frame.ReasoningTokens, p.reasoning)
	}
	switch {
	case e.Kind == aistudio.EventToolCall:
		p.toolCalls++
	case e.Kind == aistudio.EventText && strings.TrimSpace(e.Text) != "":
		p.texts++
	case e.Kind == aistudio.EventReasoning && (hidden || strings.TrimSpace(e.Text) != ""):
		p.thoughts++
	case e.Kind == aistudio.EventThoughtSignature:
		if p.kind == aistudio.EventReasoning || thinking {
			kind = aistudio.EventReasoning
		}
	case e.Kind == aistudio.EventMedia,
		e.Kind == aistudio.EventServerToolResponse, e.Kind == aistudio.EventServerToolCall,
		e.Kind == aistudio.EventCodeExecutionResult, e.Kind == aistudio.EventExecutableCode:
	case e.Kind == aistudio.EventFinish && aistudio.ValidFinishReason(e.FinishReason):
		// 解码层暂存的完成帧结束工具等待，续写轮仍须接受进度检查。
	case advanced:
		kind = aistudio.EventUsage
		if thinking {
			kind = aistudio.EventReasoning
		}
	case p.at.IsZero() && !hidden:
		kind = "-"
	default:
		return
	}
	now := time.Now()
	// 隐藏回调在解码端同步执行，公开队列中的正文可能比它更早生成。
	// 在本轮思考窗口内保留延长等待，排队正文只更新计数，不延长窗口。
	switch {
	case hidden && kind == aistudio.EventReasoning:
		w.hiddenThinkingAt = now
	case kind == aistudio.EventToolCall || kind == aistudio.EventFinish:
		w.hiddenThinkingAt = time.Time{}
	case now.Sub(w.hiddenThinkingAt) < w.limits.extended && (kind == aistudio.EventText || kind == aistudio.EventThoughtSignature || kind == aistudio.EventUsage):
		kind = aistudio.EventReasoning
	}
	p.kind, p.at = kind, now
}

func (w *streamWatch) limit(p streamProgress) time.Duration {
	if w.disabled {
		return 0
	}
	limit := w.limits.normal
	if p.kind == aistudio.EventToolCall {
		limit = w.limits.tool
	} else if w.extended || p.kind == aistudio.EventReasoning || p.kind == aistudio.EventMedia {
		limit = w.limits.extended
	}
	if w.requestTimeout > 0 {
		limit = min(limit, w.requestTimeout)
	}
	return limit
}

func (a *generateAttempt) progressFields(model string, p streamProgress) []any {
	now := time.Now()
	at := p.at
	if at.IsZero() {
		at = a.startedAt
	}
	return append([]any{"model", model, "waited", now.Sub(at).Round(time.Millisecond), "last_event", p.kind,
		"reasoning_events", p.thoughts, "text_events", p.texts, "tool_calls", p.toolCalls}, a.activity.logFields(now)...)
}

// nextStreamEvent 共用于 SSE 转发和非流式收集。以最后一次语义进展为绝对计时起点，
// 无增量帧即使一直可读也不能让定时器饥饿。隐藏进展只会推迟检查，唤醒时重读快照。
func (service *trackedService) nextStreamEvent(ctx context.Context, requestID, model string, a *generateAttempt) (aistudio.Event, bool, error) {
	w := &a.watch
	for {
		p := w.snapshot()
		limit := w.limit(p)
		waited := time.Since(p.at)
		err := endedRequestError(ctx, ctx.Err())
		var idle *upstreamIdleError
		if limit > 0 && (err == nil && waited >= limit || errors.As(err, &idle)) {
			a.cancel()
			return aistudio.Event{}, false, &streamStallError{timeout: limit, tool: p.kind == aistudio.EventToolCall}
		}
		if err != nil {
			return aistudio.Event{}, false, err
		}
		next := p.at.Add(streamStallThreshold)
		if !w.reported.IsZero() {
			if p.at.After(w.reported) {
				service.requests.logRequestProgress(requestID, a.accountLabel, "INFO", "模型继续输出", "model", model, "current_event", p.kind)
				w.reported = time.Time{}
			} else {
				next = w.reported.Add(waitReportInterval)
			}
		}
		if time.Until(next) <= 0 {
			service.requests.logRequestProgress(requestID, a.accountLabel, "WARN", "等待模型继续输出", a.progressFields(model, p)...)
			w.reported = time.Now()
			continue
		}
		delay := time.Until(next)
		if limit > 0 {
			delay = min(delay, time.Until(p.at.Add(limit)))
		}
		if w.timer == nil {
			w.timer = time.NewTimer(delay)
		} else {
			w.timer.Reset(delay)
		}
		select {
		case e, ok := <-a.source:
			if ctx.Err() != nil {
				continue
			}
			if ok {
				w.observe(e, false)
			}
			return e, ok, nil
		case <-ctx.Done():
		case <-w.timer.C:
		}
	}
}

func drainStream(source <-chan aistudio.Event) {
	if source == nil {
		return
	}
	timer := time.NewTimer(streamCleanupLimit)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-source:
			if !ok {
				return
			}
		case <-timer.C:
			return
		}
	}
}

// 下游阻塞期间单独计时，暂停上游空闲和语义停顿检测。
func (w *streamWatch) sendStreamEvent(ctx context.Context, destination chan<- aistudio.Event, event aistudio.Event) error {
	select {
	case destination <- event:
		return nil
	default:
	}
	blocked := time.Now()
	if idle, ok := ctx.Value(idleDeadlineKey{}).(*idleDeadlineContext); ok {
		idle.pauseIdle()
		defer idle.resumeIdle()
	}
	timeout := w.requestTimeout
	if timeout <= 0 {
		timeout = defaultStreamLimits.extended
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case destination <- event:
		// 保留阻塞前已等待的时间，空白帧不能重置停顿计时。阻塞中若有隐藏进展，
		// 只扣除进展发生后与下游阻塞重叠的部分。
		w.mu.Lock()
		now := time.Now()
		for _, at := range []*time.Time{&w.progress.at, &w.hiddenThinkingAt, &w.reported} {
			if at.After(blocked) {
				*at = now
			} else if !at.IsZero() {
				*at = at.Add(now.Sub(blocked))
			}
		}
		w.mu.Unlock()
		return endedRequestError(ctx, ctx.Err())
	case <-ctx.Done():
		return endedRequestError(ctx, ctx.Err())
	case <-timer.C:
		return fmt.Errorf("下游连续 %s 未接收流式事件: %w", timeout, context.DeadlineExceeded)
	}
}

func sendStreamError(ctx context.Context, destination chan<- aistudio.Event, err error) {
	if ctx.Err() != nil {
		return
	}
	timer := time.NewTimer(streamCleanupLimit)
	defer timer.Stop()
	select {
	case destination <- aistudio.Event{Kind: aistudio.EventError, Err: err}:
	case <-ctx.Done():
	case <-timer.C:
		api.SetUndeliveredStreamError(ctx, err)
	}
}
