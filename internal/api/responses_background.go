package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// backgroundRun 是进行中后台响应的取消函数与结束信号，done 在移除登记后关闭
type backgroundRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// startBackground 登记后台响应并返回不随客户端连接关闭而取消的生成 context，返回的 finish 在生成结束后调用
func (s *server) startBackground(r *http.Request, id string) (context.Context, func()) {
	DetachAccessLog(r.Context())
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	run := backgroundRun{cancel: cancel, done: make(chan struct{})}
	s.background.Store(id, run)
	return ctx, func() {
		s.background.Delete(id)
		cancel()
		close(run.done)
	}
}

// writeClosingJSON 以 200 写出完整 JSON 正文并关闭连接，处理函数随后在本请求内继续生成时客户端的下一个请求走新连接
func writeClosingJSON(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Connection", "close")
	_, _ = w.Write(body)
	_ = http.NewResponseController(w).Flush()
}

// stopBackground 终止进行中的后台响应并等待生成结束
func (s *server) stopBackground(id string) {
	if value, running := s.background.Load(id); running {
		run := value.(backgroundRun)
		run.cancel()
		<-run.done
	}
}

// storeBackgroundEnd 保存后台响应的结束状态：被 cancel 接口终止时为 cancelled，生成出错时为 failed，error 按 responsesError
func (s *server) storeBackgroundEnd(ctx context.Context, id string, created int64, request responsesRequest, prepared responsesPreparation, err error) {
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		s.storeResponse(id, request, prepared, generationResult{}, responseShell(id, created, "cancelled", request))
	case err != nil:
		failed := responseShell(id, created, "failed", request)
		failed["error"] = responsesError(err)
		s.storeResponse(id, request, prepared, generationResult{}, failed)
	}
}

// respondBackground 保存并返回 queued 状态的响应对象，随后在本请求内完成生成，开始后保存为 in_progress，结束后保存最终对象
func (s *server) respondBackground(w http.ResponseWriter, r *http.Request, request responsesRequest, prepared responsesPreparation, id string) {
	ctx, finish := s.startBackground(r, id)
	defer finish()
	created := time.Now().Unix()
	queued := responseShell(id, created, "queued", request)
	s.storeResponse(id, request, prepared, generationResult{}, queued)
	body, _ := json.Marshal(queued)
	writeClosingJSON(w, body)

	compaction, err := s.compactOverThreshold(ctx, &request, &prepared, id)
	request.Input, request.split = nil, splitInput{}
	var events <-chan aistudio.Event
	if err == nil {
		generate := prepared.generate
		generate.Unary = true
		generate.Background = true
		events, err = s.generate(ctx, generate)
	}
	var result generationResult
	if err == nil {
		s.storeResponse(id, request, prepared, generationResult{}, responseShell(id, created, "in_progress", request))
		result, err = consumeEvents(ctx, events)
	}
	var response map[string]any
	if err == nil {
		response, err = buildResponsesObjectWithContext(ctx, id, created, request, result, outputPrefix(compaction, prepared))
	}
	if err == nil && ctx.Err() == nil {
		s.storeResponse(id, request, prepared, result, response)
		return
	}
	s.storeBackgroundEnd(ctx, id, created, request, prepared, err)
}

// streamBackground 以后台模式发送流式响应，事件写入 streamLog 供跟随与续传，客户端断开后生成继续
// 被 cancel 接口终止时仅保存为 cancelled，其他错误写出 response.failed 并保存为 failed
func (s *server) streamBackground(w http.ResponseWriter, r *http.Request, request responsesRequest, prepared responsesPreparation, id string) {
	ctx, finish := s.startBackground(r, id)
	stream := newStreamLog()
	prepared.stream = stream
	following := make(chan struct{})
	go func() {
		defer close(following)
		out, err := openStream(w, sseHeartbeat)
		defer out.stop()
		if err == nil {
			_ = stream.follow(r.Context(), out, -1)
		}
	}()
	defer func() {
		stream.finish()
		<-following
		finish()
	}()
	created := time.Now().Unix()
	queued := responseShell(id, created, "queued", request)
	s.storeResponse(id, request, prepared, generationResult{}, queued)
	writer := newResponsesWriter(stream, id, created, request)
	writer.output.ctx = ctx
	_ = writer.emit("response.created", map[string]any{"response": queued})
	_ = writer.emit("response.queued", map[string]any{"response": queued})

	compaction, err := s.compactOverThreshold(ctx, &request, &prepared, id)
	request.Input, request.split = nil, splitInput{}
	prepared.stream = stream
	prepared.generate.Background = true
	var events <-chan aistudio.Event
	if err == nil {
		events, err = s.generate(ctx, prepared.generate)
	}
	reported := func(error) bool { return !errors.Is(ctx.Err(), context.Canceled) }
	if err == nil {
		inProgress := responseShell(id, created, "in_progress", request)
		s.storeResponse(id, request, prepared, generationResult{}, inProgress)
		_ = writer.emit("response.in_progress", map[string]any{"response": inProgress})
		err = s.streamOutput(ctx, writer, prepared, eventStream{ch: events}, compaction, reported)
	} else if reported(err) {
		_ = writer.failed(err)
	}
	if err != nil || ctx.Err() != nil {
		s.storeBackgroundEnd(ctx, id, created, request, prepared, err)
	}
}

// streamLog 保存后台流式响应写出的事件帧，下标对应 sequence_number，实现 http.ResponseWriter 接收写出器输出
// 约束：mu 保护 frames、done 与 wake；frames 只追加不改元素，wake 每次写入关闭并重建以广播跟随者，finish 置 done 并关闭 wake 且仅调用一次
type streamLog struct {
	header http.Header
	mu     sync.Mutex
	frames [][]byte
	done   bool
	wake   chan struct{}
}

func newStreamLog() *streamLog {
	return &streamLog{header: http.Header{}, wake: make(chan struct{})}
}

func (l *streamLog) Header() http.Header { return l.header }

func (l *streamLog) WriteHeader(int) {}

func (l *streamLog) Flush() {}

func (l *streamLog) Write(frame []byte) (int, error) {
	l.mu.Lock()
	l.frames = append(l.frames, bytes.Clone(frame))
	close(l.wake)
	l.wake = make(chan struct{})
	l.mu.Unlock()
	return len(frame), nil
}

func (l *streamLog) finish() {
	l.mu.Lock()
	l.done = true
	close(l.wake)
	l.mu.Unlock()
}

// follow 从序号 after+1 起回放事件帧并持续跟随，直到事件写完、客户端断开或写出失败（after 为 -1 时从首帧开始）
func (l *streamLog) follow(ctx context.Context, w http.ResponseWriter, after int) error {
	next := after + 1
	for {
		l.mu.Lock()
		frames, done, wake := l.frames[min(next, len(l.frames)):], l.done, l.wake
		l.mu.Unlock()
		for _, frame := range frames {
			if _, err := w.Write(frame); err != nil {
				return err
			}
			next++
		}
		if len(frames) > 0 {
			if err := http.NewResponseController(w).Flush(); err != nil {
				return err
			}
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		}
	}
}
