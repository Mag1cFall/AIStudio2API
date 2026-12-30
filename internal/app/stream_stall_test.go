package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

const stallTestModel = "gemini-4-hydrogen"

type stalledUpstream struct {
	aistudio.Service
	calls      atomic.Int32
	closed     atomic.Bool
	first      aistudio.Event
	heartbeat  bool
	firstDelay time.Duration
}

func (s *stalledUpstream) Generate(ctx context.Context, _ aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	s.calls.Add(1)
	events := make(chan aistudio.Event, 1)
	r, w := io.Pipe()
	context.AfterFunc(ctx, func() { _ = r.Close() })
	go func() {
		defer close(events)
		defer w.Close()
		if s.first.Kind != "" {
			time.Sleep(s.firstDelay)
			events <- s.first
		}
		if s.heartbeat {
			ticker := time.NewTicker(4 * time.Second)
			defer ticker.Stop()
		loop:
			for {
				select {
				case <-ctx.Done():
					break loop
				case <-ticker.C:
					select {
					case events <- aistudio.Event{Kind: aistudio.EventText, Part: aistudio.Part{Text: " \n"}, FrameUsage: s.first.FrameUsage}:
					case <-ctx.Done():
						break loop
					}
				}
			}
		}
		_, err := r.Read(make([]byte, 1))
		s.closed.Store(errors.Is(err, io.ErrClosedPipe))
	}()
	return events, nil
}

func stallFixture(t *testing.T, upstream aistudio.Service, ids ...string) *trackedService {
	t.Helper()
	models := []aistudio.Model{{ID: stallTestModel, Methods: []string{"generateContent"}}}
	var accounts []*aistudio.Account
	workers := &accountWorkerManager{accounts: make(map[string]*accountWorker), dispatch: newDispatchQueue()}
	for _, id := range ids {
		accounts = append(accounts, &aistudio.Account{ID: id, Config: aistudio.DefaultAccountConfig(id), State: aistudio.AccountReady, Models: models})
		worker := &accountWorker{id: id, worker: &stubManagedWorker{NativeWorker: &aistudio.NativeWorker{}}}
		worker.warm.Store(true)
		workers.accounts[id] = worker
	}
	workers.pool = aistudio.NewAccountPool(accounts, 2)
	svc := &trackedService{service: upstream, pool: workers.pool, workers: workers, requests: &requestRegistry{firstEvents: newFirstEventStats()}}
	svc.lifecycle, svc.dataContext = t.Context(), t.Context()
	svc.state.Store(serviceRunning)
	svc.requests.active = make(map[string]trackedRequest)
	svc.workers.requests = svc.requests
	svc.workers.signal = make(chan struct{})
	svc.proxies = aistudio.NewProxyPool(svc.pool, nil)
	svc.timeout.Store(int64(5 * time.Minute))
	svc.firstEventPolicy.Store(&firstEventPolicy{})
	return svc
}

func TestStreamStallStopsAttempt(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		tool, unary, heartbeat bool
		limit                  time.Duration
	}{
		{"tool", true, false, false, 30 * time.Second},
		{"tool-unary", true, true, false, 30 * time.Second},
		{"text", false, false, false, 60 * time.Second},
		{"blank-and-repeated-frame", false, false, true, 60 * time.Second},
		{"short-request-timeout", true, false, false, 9 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first := aistudio.Event{Kind: aistudio.EventText, Part: aistudio.Part{Text: "hi"}, FrameUsage: &aistudio.Usage{OutputTokens: 2}}
				if tc.tool {
					first.Kind = aistudio.EventToolCall
				}
				u := &stalledUpstream{first: first, heartbeat: tc.heartbeat}
				svc := stallFixture(t, u, "a", "b")
				if tc.limit < 30*time.Second {
					svc.timeout.Store(int64(tc.limit))
				}
				start := time.Now()
				events, err := svc.Generate(t.Context(), aistudio.GenerateRequest{ID: "stalled", Model: stallTestModel, Unary: tc.unary})
				if err != nil {
					t.Fatal(err)
				}
				var last aistudio.Event
				for e := range events {
					if e.Kind == aistudio.EventFinish {
						t.Fatal("fake success")
					}
					last = e
				}
				var stall *streamStallError
				if last.Kind != aistudio.EventError || !errors.As(last.Err, &stall) || stall.HTTPStatus() != 504 || stall.tool != tc.tool || time.Since(start) != tc.limit || !strings.Contains(stall.Error(), "已终止上游等待") {
					t.Fatalf("after %v got %v", time.Since(start), last.Err)
				}
				synctest.Wait()
				if u.calls.Load() != 1 || !u.closed.Load() || svc.requests.count() != 0 {
					t.Fatalf("calls=%d closed=%v active=%d", u.calls.Load(), u.closed.Load(), svc.requests.count())
				}
				for _, a := range svc.pool.Status() {
					if a.ActiveRequests != 0 {
						t.Fatal("lease not released", a.ID)
					}
				}
			})
		})
	}
}

func TestStreamCancelReleasesLease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := &stalledUpstream{first: aistudio.Event{Kind: aistudio.EventToolCall}}
		svc := stallFixture(t, u, "a")
		ctx, cancel := context.WithCancel(t.Context())
		events, err := svc.Generate(ctx, aistudio.GenerateRequest{ID: "cancel", Model: stallTestModel})
		if err != nil {
			t.Fatal(err)
		}
		if (<-events).Kind != aistudio.EventToolCall {
			t.Fatal("missing call")
		}
		cancel()
		for event := range events {
			if !errors.Is(event.Err, context.Canceled) {
				t.Fatal(event)
			}
		}
		synctest.Wait()
		if !u.closed.Load() || svc.pool.Status()[0].ActiveRequests != 0 {
			t.Fatal("cancellation did not close upstream or release lease")
		}
	})
}

func TestStreamReasoningProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := stallFixture(t, nil, "a")
		source := make(chan aistudio.Event)
		a := &generateAttempt{source: source, activity: &upstreamActivity{}, cancel: func() { t.Error("cancelled while thinking") }}
		a.watch.limits = defaultStreamLimits
		a.watch.observe(aistudio.Event{Kind: aistudio.EventReasoning, Part: aistudio.Part{Text: "thinking"}}, false)
		go func() {
			for i := int64(1); i <= 3; i++ {
				time.Sleep(120 * time.Second)
				a.watch.observe(aistudio.Event{Kind: aistudio.EventUsage, FrameUsage: &aistudio.Usage{ReasoningTokens: i}}, true)
			}
			time.Sleep(120 * time.Second)
			source <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
		}()
		e, ok, err := svc.nextStreamEvent(t.Context(), "thinking", stallTestModel, a)
		if err != nil || !ok || e.Kind != aistudio.EventFinish || a.watch.snapshot().usage.ReasoningTokens != 3 {
			t.Fatal("premature stop", err)
		}
		a.watch.timer.Stop()
		for _, cfg := range []aistudio.GenerationConfig{{ReasoningEffort: "high"}, {ResponseModalities: []aistudio.ResponseModality{aistudio.ResponseModalityImage}}, {SpeechConfig: &aistudio.SpeechConfig{}}, {VideoConfig: &aistudio.VideoConfig{}}} {
			if !extendedStreamWait(svc.pool, stallTestModel, cfg) {
				t.Fatal(cfg)
			}
		}
	})
}

func TestHiddenThinkingStallBeforeFirstPublicEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &generateAttempt{source: make(chan aistudio.Event)}
		a.watch.limits = defaultStreamLimits
		start := time.Now()
		go func() {
			// 未收到任何进展时仍归首字策略管理。第二次隐藏思考重新起算 180s。
			time.Sleep(200 * time.Second)
			a.watch.observe(aistudio.Event{Kind: aistudio.EventReasoning}, true)
			time.Sleep(100 * time.Second)
			a.watch.observe(aistudio.Event{Kind: aistudio.EventReasoning}, true)
		}()
		_, err := a.firstGenerateEvent(t.Context(), func(time.Duration) {})
		var stall *streamStallError
		if !errors.As(err, &stall) || stall.timeout != 180*time.Second || time.Since(start) != 480*time.Second {
			t.Fatalf("hidden thinking stalled after %v: %v", time.Since(start), err)
		}
	})
}

func TestStreamPreservesFirstEventTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := &stalledUpstream{}
		svc := stallFixture(t, u, "a")
		svc.firstEventPolicy.Store(&firstEventPolicy{firstEventTimeout: 10 * time.Millisecond})
		events, err := svc.Generate(t.Context(), aistudio.GenerateRequest{ID: "first", Model: stallTestModel})
		if err != nil {
			t.Fatal(err)
		}
		var timeout *firstEventTimeoutError
		for event := range events {
			if !errors.As(event.Err, &timeout) {
				t.Fatal(event.Err)
			}
		}
		if timeout == nil || svc.pool.Status()[0].ActiveRequests != 0 {
			t.Fatal("bad first timeout or leaked lease", timeout)
		}
	})
}

type scriptedStream struct {
	aistudio.Service
	calls  atomic.Int32
	events []aistudio.Event
	stall  bool
}

func (s *scriptedStream) Generate(ctx context.Context, _ aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	s.calls.Add(1)
	ch := make(chan aistudio.Event, len(s.events))
	for _, e := range s.events {
		ch <- e
	}
	if s.stall {
		context.AfterFunc(ctx, func() { close(ch) })
	} else {
		close(ch)
	}
	return ch, nil
}

func textBurst(n int) []aistudio.Event {
	events := make([]aistudio.Event, n)
	for i := range events {
		events[i] = aistudio.Event{Kind: aistudio.EventText, Part: aistudio.Part{Text: "chunk"}}
	}
	return events
}

func TestStreamSlowReaderRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := &scriptedStream{events: append(textBurst(12), aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"})}
		svc := stallFixture(t, u, "a")
		events, err := svc.Generate(t.Context(), aistudio.GenerateRequest{ID: "slow", Model: stallTestModel})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(events) != cap(events) || len(events) >= len(u.events) {
			t.Fatal("downstream not blocked")
		}
		time.Sleep(90 * time.Second)
		for i, want := range u.events {
			if got := <-events; got.Kind != want.Kind || got.Text != want.Text || got.FinishReason != want.FinishReason {
				t.Fatalf("event %d: %s, %v", i, got.Kind, got.Err)
			}
		}
		if _, ok := <-events; ok {
			t.Fatal("unexpected extra event after downstream recovered")
		}
	})
}

func TestBackpressurePausesRequestIdle(t *testing.T) {
	for _, previousWait := range []time.Duration{0, 15 * time.Second} {
		t.Run(previousWait.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const timeout = 40 * time.Second
				ctx, cancel := newIdleDeadlineContext(t.Context(), timeout)
				defer cancel()
				svc := stallFixture(t, nil, "a")
				source := make(chan aistudio.Event, 1)
				a := &generateAttempt{source: source, activity: &upstreamActivity{}, cancel: func() { t.Error("false upstream stall") }}
				a.watch.limits, a.watch.requestTimeout = defaultStreamLimits, timeout
				time.Sleep(previousWait)
				text := textBurst(1)[0]
				a.watch.observe(text, false)
				out := make(chan aistudio.Event)
				go func() {
					time.Sleep(35 * time.Second)
					select {
					case <-out:
					case <-ctx.Done():
						return
					}
					time.Sleep(10 * time.Second)
					source <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
				}()
				if err := a.watch.sendStreamEvent(ctx, out, text); err != nil {
					t.Fatal(err)
				}
				ctx.expire() // 模拟恢复后才获得锁的旧回调。
				e, ok, err := svc.nextStreamEvent(ctx, "recover", stallTestModel, a)
				if !ok || err != nil || e.Kind != aistudio.EventFinish {
					t.Fatalf("after recovery: %v %v", e.Kind, err)
				}
				a.watch.timer.Stop()
				start := time.Now()
				<-ctx.Done()
				if time.Since(start) != 30*time.Second || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					t.Fatalf("idle timer was not rearmed: %v, %v", time.Since(start), ctx.Err())
				}
			})
		})
	}
}

func TestQueuedTextCannotDowngradeHiddenThinking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := stallFixture(t, nil, "a")
		source := make(chan aistudio.Event, 2)
		a := &generateAttempt{source: source, activity: &upstreamActivity{}, cancel: func() { t.Error("premature stall") }}
		a.watch.limits = defaultStreamLimits
		go func() {
			source <- textBurst(1)[0]
			a.watch.observe(aistudio.Event{Kind: aistudio.EventReasoning, FrameUsage: &aistudio.Usage{ReasoningTokens: 4}}, true)
			source <- aistudio.Event{Kind: aistudio.EventThoughtSignature}
			time.Sleep(120 * time.Second)
			source <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
		}()
		synctest.Wait()
		a.watch.observe(<-source, false)
		if p := a.watch.snapshot(); p.texts != 1 || a.watch.limit(p) != 180*time.Second {
			t.Fatalf("queued text downgraded thinking: %+v", p)
		}
		for _, want := range []aistudio.EventKind{aistudio.EventThoughtSignature, aistudio.EventFinish} {
			e, ok, err := svc.nextStreamEvent(t.Context(), "thinking", stallTestModel, a)
			if !ok || err != nil || e.Kind != want {
				t.Fatalf("expected %v, got %v, %v", want, e.Kind, err)
			}
		}
		a.watch.timer.Stop()
		a.watch.observe(textBurst(1)[0], false)
		if a.watch.limit(a.watch.snapshot()) != time.Minute {
			t.Fatal("thinking leaked into next round")
		}
	})
}

func TestStreamBackpressurePreservesPriorWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := streamWatch{limits: defaultStreamLimits, requestTimeout: 5 * time.Minute}
		w.observe(aistudio.Event{Kind: aistudio.EventText, Part: aistudio.Part{Text: "first"}}, false)
		time.Sleep(25 * time.Second)
		blank := aistudio.Event{Kind: aistudio.EventText, Part: aistudio.Part{Text: " "}}
		w.observe(blank, false)
		out := make(chan aistudio.Event)
		go func() {
			time.Sleep(90 * time.Second)
			<-out
		}()
		if err := w.sendStreamEvent(t.Context(), out, blank); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(w.snapshot().at); waited != 25*time.Second {
			t.Fatalf("upstream wait after sending blank frame = %v", waited)
		}
	})
}

func TestStreamWatchOwnsUsageAndKeepsThinking(t *testing.T) {
	w := streamWatch{limits: defaultStreamLimits}
	frame := &aistudio.Usage{ReasoningTokens: 2, OutputTokensMissing: true}
	w.observe(aistudio.Event{Kind: aistudio.EventReasoning, FrameUsage: frame}, true)
	w.observe(aistudio.Event{Kind: aistudio.EventThoughtSignature}, false)
	p := w.snapshot()
	if p.kind != aistudio.EventReasoning || w.limit(p) != 180*time.Second {
		t.Fatalf("signature downgraded reasoning to %v", w.limit(p))
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		frame.OutputTokens, frame.OutputTokensMissing = 3, false
		w.observe(aistudio.Event{Kind: aistudio.EventUsage, Usage: frame}, false)
	}()
	if p.usage.OutputTokens != 0 || !p.usage.OutputTokensMissing {
		t.Error("previous snapshot changed")
	}
	<-done
	frame.OutputTokens = 4
	if p.usage.OutputTokens != 0 || w.snapshot().usage.OutputTokens != 3 {
		t.Fatal("snapshot aliases external usage")
	}
}

func TestUnarySwitchAfterUpstreamFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first aistudio.Event
		calls int32
	}{
		{"reasoning", aistudio.Event{Kind: aistudio.EventReasoning, Part: aistudio.Part{Text: "thinking"}}, 2},
		{"text", textBurst(1)[0], 1},
		{"tool", aistudio.Event{Kind: aistudio.EventToolCall}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := &aistudio.RPCError{StatusCode: http.StatusInternalServerError}
			u := &scriptedStream{events: []aistudio.Event{tc.first, {Kind: aistudio.EventError, Err: failure}}}
			svc := stallFixture(t, u, "a", "b")
			svc.maxAccountSwitches.Store(1)
			events, err := svc.Generate(t.Context(), aistudio.GenerateRequest{ID: "unary", Model: stallTestModel, Unary: true})
			if err != nil {
				t.Fatal(err)
			}
			got := <-events
			if _, ok := <-events; ok || got.Kind != aistudio.EventError || !errors.Is(got.Err, failure) || u.calls.Load() != tc.calls {
				t.Fatalf("calls=%d, first event=%s, error=%v", u.calls.Load(), got.Kind, got.Err)
			}
		})
	}
}

func TestUnaryInterruptedAfterOutputDoesNotReplay(t *testing.T) {
	// 从完整的内容帧之后注入读取错误，使用真实解码器生成中断事件。
	decode := func(part string, kind aistudio.EventKind) (aistudio.Event, error) {
		t.Helper()
		wire := `[[[[[[[` + part + `],"model"]]],null,[2,1,3]]`
		reader := io.MultiReader(strings.NewReader(wire), iotest.ErrReader(io.ErrUnexpectedEOF))
		var got aistudio.Event
		err := aistudio.DecodeGenerateStream(reader, aistudio.NewFrameDecoder(), func(event aistudio.Event) error {
			got = event
			return nil
		})
		var interrupted *aistudio.StreamInterruptedError
		if got.Kind != kind || !errors.As(err, &interrupted) || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("decoded %s, expected %s, error=%v", got.Kind, kind, err)
		}
		return got, err
	}
	text, textErr := decode(`[null,"answer"]`, aistudio.EventText)
	tool, toolErr := decode(`[null,null,null,null,null,null,null,null,null,null,["charge"]]`, aistudio.EventToolCall)
	usage := aistudio.Event{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{InputTokens: 2}}
	for _, tc := range []struct {
		name        string
		output      []aistudio.Event
		interrupted error
	}{
		{"text-first", []aistudio.Event{text, usage}, textErr},
		{"tool-first", []aistudio.Event{tool}, toolErr},
		{"later-tool", []aistudio.Event{usage, tool, usage}, toolErr},
		{"later-text", []aistudio.Event{usage, text}, textErr},
		{"media", []aistudio.Event{{Kind: aistudio.EventMedia, Part: aistudio.Part{InlineData: &aistudio.Blob{MIME: "image/png", Data: []byte{1}}}}}, textErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			interrupted := tc.interrupted
			u := &scriptedStream{events: append(tc.output, aistudio.Event{Kind: aistudio.EventError, Err: interrupted})}
			svc := stallFixture(t, u, "a", "b")
			svc.maxAccountSwitches.Store(1)
			events, err := svc.Generate(t.Context(), aistudio.GenerateRequest{ID: "interrupted", Model: stallTestModel, Unary: true})
			if err != nil {
				t.Fatal(err)
			}
			got := <-events
			if _, ok := <-events; ok || got.Kind != aistudio.EventError || !errors.Is(got.Err, interrupted) || u.calls.Load() != 1 || svc.requests.count() != 0 {
				t.Fatalf("calls=%d, first event=%s, error=%v", u.calls.Load(), got.Kind, got.Err)
			}
		})
	}
}

// 延后把已启动的事件流交给 HTTP 消费端，让转发队列保持满载直到错误投递超时。
type delayedStreamReader struct{ *trackedService }

func (s delayedStreamReader) Generate(ctx context.Context, req aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	events, err := s.trackedService.Generate(ctx, req)
	if err != nil {
		return nil, err
	}
	time.Sleep(62 * time.Second)
	// 只允许已经入队的正文；若投递端仍然阻塞，读取时会出现额外的错误帧。
	buffered := make(chan aistudio.Event, cap(events))
	for event := range events {
		if event.Kind != aistudio.EventText || len(buffered) == cap(buffered) {
			return nil, errors.New("error delivery did not time out")
		}
		buffered <- event
	}
	close(buffered)
	return buffered, nil
}

func TestStreamUndeliveredStallError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := &scriptedStream{events: textBurst(8), stall: true}
		svc := stallFixture(t, u, "a")
		rec := &stallAccessRecorder{}
		h := api.NewHandler(delayedStreamReader{svc}, api.Config{APIKeys: func() string { return "" }, Admin: rec})
		body := `{"model":"gemini-4-hydrogen","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		w := httptest.NewRecorder()
		start := time.Now()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
		if time.Since(start) != 62*time.Second || svc.requests.count() != 0 || svc.pool.Status()[0].ActiveRequests != 0 {
			t.Fatal("unbounded cleanup or lease leak")
		}
		frames := strings.Split(strings.TrimSpace(w.Body.String()), "\n\n")
		last := frames[len(frames)-1]
		if w.Code != 200 || !strings.Contains(last, `"code":"stream_stall_timeout"`) || rec.entry.Status != 504 || !strings.Contains(rec.entry.Error, "连续 60s") {
			t.Fatalf("last frame=%s, log=%+v", last, rec.entry)
		}
	})
}

type stallAccessRecorder struct {
	api.AdminService
	entry api.AccessLog
}

func (*stallAccessRecorder) RecordAccessStart(api.AccessLog)       {}
func (r *stallAccessRecorder) RecordAccessLog(entry api.AccessLog) { r.entry = entry }

func TestStreamStallLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := &stalledUpstream{firstDelay: 7 * time.Millisecond, first: aistudio.Event{Kind: aistudio.EventToolCall, Part: aistudio.Part{FunctionCall: &aistudio.FunctionCall{Name: "lookup", Arguments: []byte(`{}`)}}, FrameUsage: &aistudio.Usage{InputTokens: 5, OutputTokens: 2, TotalTokens: 7}}}
		svc := stallFixture(t, u, "a")
		rec := &stallAccessRecorder{}
		h := api.NewHandler(svc, api.Config{APIKeys: func() string { return "" }, Admin: rec})
		body := `{"model":"gemini-4-hydrogen","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
		log, _, _ := finishedRequestLog(rec.entry)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "stream_stall_timeout") || log.Status != 504 || log.State != "failed" || log.FirstEventMS != 7 || log.ToolCalls != 1 || log.Usage == nil || log.Usage.TotalTokens != 7 || !strings.Contains(log.Error, "工具调用后连续 30s") {
			t.Fatalf("status %d body %s log %+v", w.Code, w.Body, log)
		}
	})
}
