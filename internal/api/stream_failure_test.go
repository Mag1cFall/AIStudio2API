package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func TestInvalidFinishDoesNotCompleteStream(t *testing.T) {
	for _, reason := range []string{"  ", "unspecified", "FINISH_REASON_UNSPECIFIED", "provider_   "} {
		events := make(chan aistudio.Event, 1)
		events <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: reason}
		close(events)
		result, err := consumeEvents(t.Context(), events)
		if err != errIncompleteStream || result.finished || result.finishReason != "" {
			t.Fatalf("reason %q: finished=%v, err=%v", reason, result.finished, err)
		}
	}
}

type testStreamStall struct{}

func (testStreamStall) Error() string     { return "upstream output stalled" }
func (testStreamStall) HTTPStatus() int   { return http.StatusGatewayTimeout }
func (testStreamStall) ErrorCode() string { return "stream_stall_timeout" }

type failedStreamService struct {
	aistudio.Service
	err error
}

func (failedStreamService) Models(context.Context) ([]aistudio.Model, error) {
	return []aistudio.Model{{ID: "gemini-test"}}, nil
}

func (s failedStreamService) Generate(ctx context.Context, _ aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	SetAccessLogFirstEvent(ctx, 8*time.Millisecond, 2)
	events := make(chan aistudio.Event, 3)
	events <- aistudio.Event{
		Kind: aistudio.EventText, Part: aistudio.Part{Text: "partial output"},
		FrameUsage: &aistudio.Usage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12},
	}
	events <- aistudio.Event{
		Kind: aistudio.EventToolCall, Part: aistudio.Part{FunctionCall: &aistudio.FunctionCall{ID: "call_1", Name: "lookup", Arguments: []byte(`{}`)}},
		FrameUsage: &aistudio.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
	}
	events <- aistudio.Event{Kind: aistudio.EventError, Err: s.err}
	close(events)
	return events, nil
}

type streamLogRecorder struct {
	AdminService
	entry AccessLog
}

func (rec *streamLogRecorder) RecordAccessLog(entry AccessLog) { rec.entry = entry }

// 已收到内容与工具调用后再失败，HTTP 仍是 200，最后一帧与请求日志都应反映失败。
func TestSSEStreamStall(t *testing.T) {
	const chat = `{"model":"gemini-test","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	const input = `{"model":"gemini-test","stream":true,"input":"hi"}`
	for _, tc := range []struct {
		name, path, request, frame, detail, success string
	}{
		{"Chat", "/v1/chat/completions", chat, `data: {"error":`, `"code":"stream_stall_timeout"`, "[DONE]"},
		{"Responses", "/v1/responses", input, "event: response.failed", `"code":"server_error"`, "event: response.completed"},
		{"Anthropic", "/v1/messages", chat, "event: error", `"type":"overloaded_error"`, "event: message_stop"},
		{"Gemini", "/v1beta/models/gemini-test:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, `data: {"error":`, `"status":"DEADLINE_EXCEEDED"`, `"finishReason"`},
		{"Interactions", "/v1beta/interactions", input, "event: error", `"code":"DEADLINE_EXCEEDED"`, "event: interaction.completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := fmt.Errorf("generation: %w", testStreamStall{})
			admin := &streamLogRecorder{}
			handler := NewHandler(failedStreamService{err: failure}, Config{APIKeys: func() string { return "" }, Admin: admin})
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.request)))
			body := w.Body.String()
			if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" || !strings.Contains(body, "partial output") || strings.Contains(body, tc.success) {
				t.Fatalf("HTTP %d, body %s", w.Code, body)
			}
			frames := strings.Split(strings.TrimSpace(body), "\n\n")
			last := frames[len(frames)-1]
			if !strings.HasPrefix(last, tc.frame) || !strings.Contains(last, tc.detail) || !strings.Contains(last, testStreamStall{}.Error()) {
				t.Fatalf("unexpected last frame: %s", last)
			}
			entry := admin.entry
			if entry.Status != http.StatusGatewayTimeout || entry.Error != failure.Error() || entry.Canceled || entry.FinishReason != "" || entry.FirstEvent != 8*time.Millisecond || entry.FirstOutput != 2 || entry.ToolCalls != 1 || entry.Usage == nil || entry.Usage.TotalTokens != 15 {
				t.Fatalf("access log: %+v, usage: %+v", entry, entry.Usage)
			}
		})
	}
}

func TestSSESpeechStallAfterUsage(t *testing.T) {
	admin := &streamLogRecorder{}
	handler := requestLoggingMiddleware(admin, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		events := make(chan aistudio.Event, 3)
		events <- aistudio.Event{
			Kind: aistudio.EventMedia, Part: aistudio.Part{InlineData: &aistudio.Blob{MIME: "audio/pcm", Data: make([]byte, 12)}},
			FrameUsage: &aistudio.Usage{TotalTokens: 5},
		}
		events <- aistudio.Event{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{TotalTokens: 10}}
		events <- aistudio.Event{Kind: aistudio.EventError, Err: testStreamStall{}}
		close(events)
		streamSpeech(w, r, events, &speechEncoder{format: "pcm"})
	}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil))
	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, "speech.audio.delta") || !strings.Contains(body, `"code":"stream_stall_timeout"`) || strings.Contains(body, "speech.audio.done") || admin.entry.Status != http.StatusGatewayTimeout || admin.entry.Usage == nil || admin.entry.Usage.TotalTokens != 10 {
		t.Fatalf("HTTP %d, body %s, log %+v", w.Code, body, admin.entry)
	}
}

func TestSSECanceledEventPreservesMetrics(t *testing.T) {
	admin := &streamLogRecorder{}
	handler := requestLoggingMiddleware(admin, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		SetAccessLogFirstEvent(ctx, 12*time.Millisecond, 1)
		SetAccessLogGenerationResult(ctx, &aistudio.Usage{TotalTokens: 17}, 2)
		events, _ := failedStreamService{err: context.Canceled}.Generate(ctx, aistudio.GenerateRequest{})
		(&server{}).streamResponses(w, r, responsesRequest{}, responsesPreparation{}, "resp_1", 1, eventStream{ch: events}, nil)
	}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
	entry := admin.entry
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "event: response.failed") || !entry.Canceled || entry.Status != 499 || entry.Error != context.Canceled.Error() || entry.FirstEvent != 12*time.Millisecond || entry.FirstOutput != 1 || entry.ToolCalls != 2 || entry.Usage == nil || entry.Usage.TotalTokens != 17 {
		t.Fatalf("HTTP %d, body %s, log %+v", w.Code, w.Body, entry)
	}
}

func TestSSEClientDisconnect(t *testing.T) {
	metadata := &accessLogMetadata{startedAt: time.Now().Add(-time.Second)}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), accessLogContextKey{}, metadata))
	defer cancel()
	first := aistudio.Event{Kind: aistudio.EventText, Part: aistudio.Part{Text: "partial"}, FrameUsage: &aistudio.Usage{OutputTokens: 3}}
	stream := eventStream{first: first, hasFirst: true}
	_, err := collectStreamEvents(ctx, stream, func(aistudio.Event) error {
		cancel()
		return nil
	}, true)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/messages", nil)
	entry := metadata.finished(http.StatusOK, true)
	if err != context.Canceled || shouldWriteRequestError(req, err) || !entry.Canceled || entry.Status != 499 || entry.FirstEvent < time.Second || entry.FirstOutput != 3 || entry.Usage == nil || entry.Usage.OutputTokens != 3 {
		t.Fatalf("error %v, log %+v", err, entry)
	}
}

func TestSSEModelGroupFailureAfterHeartbeat(t *testing.T) {
	admin := &streamLogRecorder{}
	handler := requestLoggingMiddleware(admin, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		SetAccessLogModelGroup(r.Context(), "test-group")
		events := make(chan aistudio.Event, 1)
		events <- aistudio.Event{Kind: aistudio.EventError, Err: testStreamStall{}}
		close(events)
		(&server{}).streamResponses(w, r, responsesRequest{}, responsesPreparation{}, "resp_1", 1, eventStream{ch: events}, nil)
	}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/responses", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "event: response.failed") || admin.entry.Status != http.StatusGatewayTimeout || admin.entry.FirstEvent != 0 || admin.entry.Error == "" {
		t.Fatalf("HTTP %d, body %s, log %+v", w.Code, w.Body, admin.entry)
	}
}
