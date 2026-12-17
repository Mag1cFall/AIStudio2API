package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stubTaskInteractionRPC struct {
	mu             sync.Mutex
	requests       []RPCRequest
	protectedCalls []GenerateRequest
	proofSeq       int
	doFunc         func(context.Context, RPCRequest) (*RPCResponse, error)
}

func (s *stubTaskInteractionRPC) Do(ctx context.Context, req RPCRequest) (*RPCResponse, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	fn := s.doFunc
	s.mu.Unlock()
	return fn(ctx, req)
}

// DoProtected 模拟 WAA 签名写入，在副本上注入递增 proof 验证每次重连都会重新签名且不污染原请求体
func (s *stubTaskInteractionRPC) DoProtected(ctx context.Context, genReq GenerateRequest, req RPCRequest) (*RPCResponse, error) {
	s.mu.Lock()
	s.proofSeq++
	seq := s.proofSeq
	s.protectedCalls = append(s.protectedCalls, genReq)
	s.mu.Unlock()
	if req.ProofAt > 0 && len(req.Body) > 0 {
		req.Body = PreparedProtectedRequest{
			Body:    req.Body,
			ProofAt: req.ProofAt,
			Proof:   fmt.Sprintf("!proof-%d", seq),
		}.Payload()
	}
	return s.Do(ctx, req)
}

func taskJSONProtoResponse(status int, body string) *RPCResponse {
	return &RPCResponse{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{JSONProtobufContentType}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func taskSuccessStream(text string) string {
	encoded, _ := json.Marshal(text)
	return `[[[null,null,null,null,null,null,null,null,null,null,[0,[[` + string(encoded) + `]]]],[null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[["int-1",3]]]]]`
}

func taskTerminalStream(status int, message string) string {
	if status == 4 {
		encoded, _ := json.Marshal(message)
		errorsArr := make([]any, 28)
		errorsArr[0] = "int-1"
		errorsArr[1] = 4
		errorsArr[27] = []any{[]any{nil, json.RawMessage(encoded)}}
		rawInteraction, _ := json.Marshal(errorsArr)
		return `[[[null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[` + string(rawInteraction) + `]]]]`
	}
	return fmt.Sprintf(`[[[null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[["int-1",%d]]]]]`, status)
}

func newTaskCatalog(t *testing.T, modelID string) modelCatalog {
	t.Helper()
	taskRow := listModelRowWithField79(modelID, []any{nil, nil, 1, 2})
	raw, err := json.Marshal([]any{[]any{taskRow}})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := parseModelCatalog(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func withFastInteractionTaskRetry(t *testing.T) {
	t.Helper()
	origStreamBase, origStreamCap, origStreamJitter, origStreamMax := interactionStreamRetryBase, interactionStreamRetryCap, interactionStreamRetryJitter, interactionStreamMaxRetries
	origDeadlineAuthMax, origForbiddenMax, origUnauthenticatedAfter := interactionStreamMaxDeadlineAuthRetries, interactionStreamMaxForbiddenRetries, interactionStreamUnauthenticatedRetryAfter
	origCancelWin, origCancelBase, origCancelCap := interactionCancelRetryWindow, interactionCancelRetryBase, interactionCancelRetryCap
	interactionStreamRetryBase = time.Millisecond
	interactionStreamRetryCap = 4 * time.Millisecond
	interactionStreamRetryJitter = func() float64 { return 1.0 }
	interactionStreamMaxRetries = 5
	interactionStreamMaxDeadlineAuthRetries = 3
	interactionStreamMaxForbiddenRetries = 3
	interactionStreamUnauthenticatedRetryAfter = time.Minute
	interactionCancelRetryWindow = 100 * time.Millisecond
	interactionCancelRetryBase = 10 * time.Millisecond
	interactionCancelRetryCap = 20 * time.Millisecond
	t.Cleanup(func() {
		interactionStreamRetryBase, interactionStreamRetryCap, interactionStreamRetryJitter, interactionStreamMaxRetries = origStreamBase, origStreamCap, origStreamJitter, origStreamMax
		interactionStreamMaxDeadlineAuthRetries, interactionStreamMaxForbiddenRetries, interactionStreamUnauthenticatedRetryAfter = origDeadlineAuthMax, origForbiddenMax, origUnauthenticatedAfter
		interactionCancelRetryWindow, interactionCancelRetryBase, interactionCancelRetryCap = origCancelWin, origCancelBase, origCancelCap
	})
}

func TestInteractionCreateResponseHostedFlag(t *testing.T) {
	t.Run("missing field 30 defaults false", func(t *testing.T) {
		id, hosted, err := decodeCreateInteractionResponse([]byte(`["int-1"]`))
		if err != nil || id != "int-1" || hosted {
			t.Fatalf("got (%q, %v, %v), want (int-1, false, nil)", id, hosted, err)
		}
	})

	t.Run("sparse JSPB array field 30", func(t *testing.T) {
		sparse := `["int-sparse"` + strings.Repeat(",", 29) + `1]`
		id, hosted, err := decodeCreateInteractionResponse([]byte(sparse))
		if err != nil || id != "int-sparse" || !hosted {
			t.Fatalf("got (%q, %v, %v), want (int-sparse, true, nil)", id, hosted, err)
		}
	})

	t.Run("int and bool field 30", func(t *testing.T) {
		for _, tc := range []struct {
			raw  any
			want bool
		}{
			{1, true},
			{0, false},
			{true, true},
			{false, false},
		} {
			arr := make([]any, 30)
			arr[0] = "int-2"
			arr[29] = tc.raw
			raw, _ := json.Marshal(arr)
			id, hosted, err := decodeCreateInteractionResponse(raw)
			if err != nil || id != "int-2" || hosted != tc.want {
				t.Fatalf("raw=%v: got (%q, %v, %v), want (int-2, %v, nil)", tc.raw, id, hosted, err, tc.want)
			}
		}
	})

	t.Run("invalid field 30 returns ProtocolEvidenceError", func(t *testing.T) {
		arr := make([]any, 30)
		arr[0] = "int-bad"
		arr[29] = "unexpected-string"
		raw, _ := json.Marshal(arr)
		_, _, err := decodeCreateInteractionResponse(raw)
		var evidence *ProtocolEvidenceError
		if !errors.As(err, &evidence) || evidence.Method != "CreateInteraction" || evidence.Path != "$[29]" {
			t.Fatalf("err = %v, want *ProtocolEvidenceError at CreateInteraction $[29]", err)
		}
	})
}

func TestInteractionStreamAndCancelPayloads(t *testing.T) {
	body, proofAt, err := EncodeGetInteractionStreamRequest("int-1", "deep-research-preview-04-2026")
	if err != nil || proofAt <= 0 {
		t.Fatalf("EncodeGetInteractionStreamRequest failed: proofAt=%d err=%v", proofAt, err)
	}
	var decoded []any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 7 || decoded[6] != "models/deep-research-preview-04-2026" {
		t.Fatalf("default GetInteractionStream body = %s", string(body))
	}

	hostedBody, _, err := encodeGetInteractionStreamRequest("int-1", "deep-research-preview-04-2026", true)
	if err != nil {
		t.Fatal(err)
	}
	decoded = nil
	if err := json.Unmarshal(hostedBody, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 8 || decoded[7] != float64(1) {
		t.Fatalf("hosted GetInteractionStream body = %s, want field 8 = 1", string(hostedBody))
	}

	cases := []struct {
		model  string
		hosted bool
		want   string
	}{
		{" deep-research-preview-04-2026 ", true, `["interactions/int-1",1,"models/deep-research-preview-04-2026"]`},
		{"deep-research-preview-04-2026", false, `["interactions/int-1",null,"models/deep-research-preview-04-2026"]`},
		{"", true, `["interactions/int-1",1]`},
		{"   ", false, `["interactions/int-1"]`},
	}
	for _, tc := range cases {
		if got := string(encodeCancelInteractionPayload("int-1", tc.model, tc.hosted)); got != tc.want {
			t.Fatalf("cancel(%q, %v) = %s, want %s", tc.model, tc.hosted, got, tc.want)
		}
	}
}

func TestInteractionStreamBackoffSchedule(t *testing.T) {
	origJitter := interactionStreamRetryJitter
	interactionStreamRetryJitter = func() float64 { return 1.0 }
	t.Cleanup(func() { interactionStreamRetryJitter = origJitter })

	want := []time.Duration{
		time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		30 * time.Second,
		30 * time.Second,
	}
	for i, w := range want {
		if got := interactionStreamBackoff(i + 1); got != w {
			t.Fatalf("backoff(%d) = %v, want %v", i+1, got, w)
		}
	}
	interactionStreamRetryJitter = func() float64 { return 0.75 }
	if got := interactionStreamBackoff(1); got != 750*time.Millisecond {
		t.Fatalf("jittered backoff(1) = %v, want 750ms", got)
	}
}

func TestInteractionTaskStreamRetriesAndHostedFlag(t *testing.T) {
	withFastInteractionTaskRetry(t)
	catalog := newTaskCatalog(t, "gemini-nano-banana-3")

	createdArr := make([]any, 30)
	createdArr[0] = "int-bg-1"
	createdArr[29] = 1
	createdJSON, _ := json.Marshal(createdArr)

	// 建连 503/码 14 -> 建连 504/码 4 -> 流内首包前码 14 -> 流内首包前码 4 -> 成功
	var createCount, streamAttempts, cancelCount atomic.Int32
	var mu sync.Mutex
	var streamBodies []string
	stub := &stubTaskInteractionRPC{
		doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
			switch req.Method {
			case "CreateInteraction":
				createCount.Add(1)
				return taskJSONProtoResponse(http.StatusOK, string(createdJSON)), nil
			case "GetInteractionStream":
				n := streamAttempts.Add(1)
				mu.Lock()
				streamBodies = append(streamBodies, string(req.Body))
				mu.Unlock()
				switch n {
				case 1:
					return taskJSONProtoResponse(http.StatusServiceUnavailable, `[14,"UNAVAILABLE"]`), nil
				case 2:
					return taskJSONProtoResponse(http.StatusGatewayTimeout, `[4,"DEADLINE_EXCEEDED"]`), nil
				case 3:
					return taskJSONProtoResponse(http.StatusOK, `[[],[14,"transient backend unavailable"]]`), nil
				case 4:
					return taskJSONProtoResponse(http.StatusOK, `[[],[4,"deadline exceeded"]]`), nil
				default:
					return taskJSONProtoResponse(http.StatusOK, taskSuccessStream("done")), nil
				}
			case "CancelInteraction":
				cancelCount.Add(1)
				return taskJSONProtoResponse(http.StatusOK, `[]`), nil
			default:
				return nil, errors.New("unexpected RPC: " + req.Method)
			}
		},
	}
	client := NewClient(ClientOptions{Transport: stub, Protected: stub})
	client.catalogs["acc1"] = catalog

	events, err := client.Generate(context.Background(), GenerateRequest{
		AccountID:         "acc1",
		Model:             "gemini-nano-banana-3",
		continuationProof: "stale-proof-must-be-cleared",
		Contents:          []Content{{Role: RoleUser, Parts: []Part{{Text: "draw"}}}},
	})
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	var gotText strings.Builder
	for ev := range events {
		if ev.Kind == EventText {
			gotText.WriteString(ev.Text)
		}
	}
	if gotText.String() != "done" {
		t.Fatalf("got text %q, want done", gotText.String())
	}
	if createCount.Load() != 1 {
		t.Fatalf("CreateInteraction calls = %d, want 1", createCount.Load())
	}
	if streamAttempts.Load() != 5 {
		t.Fatalf("GetInteractionStream attempts = %d, want 5", streamAttempts.Load())
	}
	if cancelCount.Load() != 0 {
		t.Fatalf("unexpected CancelInteraction calls = %d", cancelCount.Load())
	}
	seenProofs := make(map[string]bool)
	for i, body := range streamBodies {
		var decoded []any
		if err := json.Unmarshal([]byte(body), &decoded); err != nil {
			t.Fatalf("unmarshal streamBody[%d]: %v", i, err)
		}
		proof, _ := decoded[4].(string)
		if !strings.HasPrefix(proof, "!proof-") || seenProofs[proof] {
			t.Fatalf("attempt %d did not receive fresh unique proof: %q", i+1, proof)
		}
		seenProofs[proof] = true
		if len(decoded) != 8 || decoded[6] != "models/gemini-nano-banana-3" || decoded[7] != float64(1) {
			t.Fatalf("unexpected GetInteractionStream body[%d]: %s", i, body)
		}
	}
	for i, call := range stub.protectedCalls[1:] {
		if call.continuationProof != "" {
			t.Fatalf("GetInteractionStream call %d retained stale continuationProof: %q", i, call.continuationProof)
		}
		if len(call.Contents) != 1 || len(call.Contents[0].Parts) != 1 || call.Contents[0].Parts[0].Text != "int-bg-1" {
			t.Fatalf("GetInteractionStream binding contents mismatch: %+v", call.Contents)
		}
	}
}

func TestInteractionTaskStreamHostedFalseEndToEnd(t *testing.T) {
	withFastInteractionTaskRetry(t)
	catalog := newTaskCatalog(t, "gemini-nano-banana-3")

	var streamBody string
	cancelCh := make(chan string, 1)
	stub := &stubTaskInteractionRPC{
		doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
			switch req.Method {
			case "CreateInteraction":
				return taskJSONProtoResponse(http.StatusOK, `["int-unhosted"]`), nil
			case "GetInteractionStream":
				streamBody = string(req.Body)
				return taskJSONProtoResponse(http.StatusBadRequest, `[3,"INVALID_ARGUMENT"]`), nil
			case "CancelInteraction":
				cancelCh <- string(req.Body)
				return taskJSONProtoResponse(http.StatusOK, `[]`), nil
			default:
				return nil, errors.New("unexpected RPC: " + req.Method)
			}
		},
	}
	client := NewClient(ClientOptions{Transport: stub, Protected: stub})
	client.catalogs["acc1"] = catalog
	if _, err := client.Generate(context.Background(), GenerateRequest{
		AccountID: "acc1",
		Model:     "gemini-nano-banana-3",
		Contents:  []Content{{Role: RoleUser, Parts: []Part{{Text: "draw"}}}},
	}); err == nil {
		t.Fatalf("expected 400 error")
	}
	var decoded []any
	if err := json.Unmarshal([]byte(streamBody), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 7 {
		t.Fatalf("unhosted GetInteractionStream body = %s, want 7 fields (omit field 8)", streamBody)
	}
	select {
	case gotCancel := <-cancelCh:
		wantCancel := `["interactions/int-unhosted",null,"models/gemini-nano-banana-3"]`
		if gotCancel != wantCancel {
			t.Fatalf("cancel body = %s, want %s", gotCancel, wantCancel)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for CancelInteraction")
	}
}

func TestInteractionTaskStreamDoesNotRetryTerminalOrNonTransientErrors(t *testing.T) {
	withFastInteractionTaskRetry(t)
	catalog := newTaskCatalog(t, "gemini-nano-banana-3")

	t.Run("terminal failed/cancelled status does not retry or cancel", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			msg    string
		}{
			{"failed", 4, "generation failed"},
			{"cancelled", 5, "interaction cancelled"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var streamAttempts, cancelCount atomic.Int32
				stub := &stubTaskInteractionRPC{
					doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
						switch req.Method {
						case "CreateInteraction":
							return taskJSONProtoResponse(http.StatusOK, `["int-term"]`), nil
						case "GetInteractionStream":
							streamAttempts.Add(1)
							return taskJSONProtoResponse(http.StatusOK, taskTerminalStream(tc.status, tc.msg)), nil
						case "CancelInteraction":
							cancelCount.Add(1)
							return taskJSONProtoResponse(http.StatusOK, `[]`), nil
						default:
							return nil, errors.New("unexpected RPC: " + req.Method)
						}
					},
				}
				client := NewClient(ClientOptions{Transport: stub, Protected: stub})
				client.catalogs["acc1"] = catalog
				_, err := client.Generate(context.Background(), GenerateRequest{
					AccountID: "acc1",
					Model:     "gemini-nano-banana-3",
					Contents:  []Content{{Role: RoleUser, Parts: []Part{{Text: "draw"}}}},
				})
				var rpcErr *RPCError
				if !errors.As(err, &rpcErr) || rpcErr.StatusCode != http.StatusBadGateway {
					t.Fatalf("err = %v, want *RPCError 502", err)
				}
				if streamAttempts.Load() != 1 {
					t.Fatalf("stream attempts = %d, want 1 (terminal status must not retry)", streamAttempts.Load())
				}
				if cancelCount.Load() != 0 {
					t.Fatalf("cancel calls = %d, want 0 (terminal task already ended)", cancelCount.Load())
				}
			})
		}
	})

	t.Run("deterministic 403, early 401 and other RPC codes do not retry", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"unmapped trailer code 10 ABORTED", http.StatusOK, `[[],[10,"aborted"]]`},
			{"deterministic 403 Region not supported", http.StatusForbidden, `[7,"Region not supported."]`},
			{"500 internal", http.StatusInternalServerError, `[13,"INTERNAL"]`},
			{"429 quota", http.StatusTooManyRequests, `[8,"RESOURCE_EXHAUSTED"]`},
			{"401 unauthenticated", http.StatusUnauthorized, `[16,"UNAUTHENTICATED"]`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var streamAttempts atomic.Int32
				cancelCh := make(chan struct{}, 2)
				stub := &stubTaskInteractionRPC{
					doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
						switch req.Method {
						case "CreateInteraction":
							return taskJSONProtoResponse(http.StatusOK, `["int-nonretry"]`), nil
						case "GetInteractionStream":
							streamAttempts.Add(1)
							return taskJSONProtoResponse(tc.status, tc.body), nil
						case "CancelInteraction":
							cancelCh <- struct{}{}
							return taskJSONProtoResponse(http.StatusOK, `[]`), nil
						default:
							return nil, errors.New("unexpected RPC: " + req.Method)
						}
					},
				}
				client := NewClient(ClientOptions{Transport: stub, Protected: stub})
				client.catalogs["acc1"] = catalog
				if _, err := client.Generate(context.Background(), GenerateRequest{
					AccountID: "acc1",
					Model:     "gemini-nano-banana-3",
					Contents:  []Content{{Role: RoleUser, Parts: []Part{{Text: "draw"}}}},
				}); err == nil {
					t.Fatalf("expected error")
				}
				if streamAttempts.Load() != 1 {
					t.Fatalf("stream attempts = %d, want 1", streamAttempts.Load())
				}
				select {
				case <-cancelCh:
				case <-time.After(time.Second):
					t.Fatalf("timed out waiting for CancelInteraction")
				}
			})
		}
	})
}

func TestInteractionTaskStreamRetryCapsAndContextCancel(t *testing.T) {
	withFastInteractionTaskRetry(t)
	catalog := newTaskCatalog(t, "gemini-nano-banana-3")

	createdArr := make([]any, 30)
	createdArr[0] = "int-cap"
	createdArr[29] = 1
	createdJSON, _ := json.Marshal(createdArr)

	t.Run("RPC code 4 caps at 3 retries (4 total attempts)", func(t *testing.T) {
		var attempts atomic.Int32
		cancelCh := make(chan string, 2)
		stub := &stubTaskInteractionRPC{
			doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
				switch req.Method {
				case "CreateInteraction":
					return taskJSONProtoResponse(http.StatusOK, string(createdJSON)), nil
				case "GetInteractionStream":
					attempts.Add(1)
					return taskJSONProtoResponse(http.StatusGatewayTimeout, `[4,"DEADLINE_EXCEEDED"]`), nil
				case "CancelInteraction":
					cancelCh <- string(req.Body)
					return taskJSONProtoResponse(http.StatusOK, `[]`), nil
				default:
					return nil, errors.New("unexpected RPC")
				}
			},
		}
		client := NewClient(ClientOptions{Transport: stub, Protected: stub})
		client.catalogs["acc1"] = catalog
		if _, err := client.Generate(context.Background(), GenerateRequest{
			AccountID: "acc1",
			Model:     "gemini-nano-banana-3",
			Contents:  []Content{{Role: RoleUser, Parts: []Part{{Text: "draw"}}}},
		}); err == nil {
			t.Fatalf("expected DEADLINE_EXCEEDED error after retry cap")
		}
		if attempts.Load() != 4 {
			t.Fatalf("code 4 attempts = %d, want 4 (1 initial + 3 retries)", attempts.Load())
		}
		select {
		case gotCancel := <-cancelCh:
			want := `["interactions/int-cap",1,"models/gemini-nano-banana-3"]`
			if gotCancel != want {
				t.Fatalf("cancel body = %s, want %s", gotCancel, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for CancelInteraction")
		}
	})

	t.Run("403 short race caps at 3 retries (4 total attempts)", func(t *testing.T) {
		var attempts atomic.Int32
		cancelCh := make(chan string, 2)
		stub := &stubTaskInteractionRPC{
			doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
				switch req.Method {
				case "CreateInteraction":
					return taskJSONProtoResponse(http.StatusOK, string(createdJSON)), nil
				case "GetInteractionStream":
					attempts.Add(1)
					return taskJSONProtoResponse(http.StatusForbidden, `[7,"PERMISSION_DENIED"]`), nil
				case "CancelInteraction":
					cancelCh <- string(req.Body)
					return taskJSONProtoResponse(http.StatusOK, `[]`), nil
				default:
					return nil, errors.New("unexpected RPC")
				}
			},
		}
		client := NewClient(ClientOptions{Transport: stub, Protected: stub})
		client.catalogs["acc1"] = catalog
		if _, err := client.Generate(context.Background(), GenerateRequest{
			AccountID: "acc1",
			Model:     "gemini-nano-banana-3",
			Contents:  []Content{{Role: RoleUser, Parts: []Part{{Text: "draw"}}}},
		}); err == nil {
			t.Fatalf("expected 403 error after retry cap")
		}
		if attempts.Load() != 4 {
			t.Fatalf("403 attempts = %d, want 4 (1 initial + 3 retries)", attempts.Load())
		}
		select {
		case gotCancel := <-cancelCh:
			want := `["interactions/int-cap",1,"models/gemini-nano-banana-3"]`
			if gotCancel != want {
				t.Fatalf("cancel body = %s, want %s", gotCancel, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for CancelInteraction")
		}
	})

	t.Run("RPC code 16 after a minute-long attempt shares the code 4 cap", func(t *testing.T) {
		origAfter := interactionStreamUnauthenticatedRetryAfter
		interactionStreamUnauthenticatedRetryAfter = 0
		t.Cleanup(func() { interactionStreamUnauthenticatedRetryAfter = origAfter })
		var attempts atomic.Int32
		cancelCh := make(chan struct{}, 2)
		stub := &stubTaskInteractionRPC{
			doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
				switch req.Method {
				case "CreateInteraction":
					return taskJSONProtoResponse(http.StatusOK, string(createdJSON)), nil
				case "GetInteractionStream":
					if attempts.Add(1)%2 == 1 {
						return taskJSONProtoResponse(http.StatusUnauthorized, `[16,"UNAUTHENTICATED"]`), nil
					}
					return taskJSONProtoResponse(http.StatusGatewayTimeout, `[4,"DEADLINE_EXCEEDED"]`), nil
				case "CancelInteraction":
					cancelCh <- struct{}{}
					return taskJSONProtoResponse(http.StatusOK, `[]`), nil
				default:
					return nil, errors.New("unexpected RPC")
				}
			},
		}
		client := NewClient(ClientOptions{Transport: stub, Protected: stub})
		client.catalogs["acc1"] = catalog
		if _, err := client.Generate(context.Background(), GenerateRequest{
			AccountID: "acc1",
			Model:     "gemini-nano-banana-3",
			Contents:  []Content{{Role: RoleUser, Parts: []Part{{Text: "draw"}}}},
		}); err == nil {
			t.Fatalf("expected error after the code 4 and 16 retry cap")
		}
		if attempts.Load() != 4 {
			t.Fatalf("code 16/4 attempts = %d, want 4 (16, 4, 16 retried; the fourth failure exceeds the shared cap)", attempts.Load())
		}
		select {
		case <-cancelCh:
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for CancelInteraction")
		}
	})

	t.Run("RPC code 14 caps at 5 retries (6 total attempts)", func(t *testing.T) {
		var attempts atomic.Int32
		cancelCh := make(chan struct{}, 2)
		stub := &stubTaskInteractionRPC{
			doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
				switch req.Method {
				case "CreateInteraction":
					return taskJSONProtoResponse(http.StatusOK, string(createdJSON)), nil
				case "GetInteractionStream":
					attempts.Add(1)
					return taskJSONProtoResponse(http.StatusServiceUnavailable, `[14,"UNAVAILABLE"]`), nil
				case "CancelInteraction":
					cancelCh <- struct{}{}
					return taskJSONProtoResponse(http.StatusOK, `[]`), nil
				default:
					return nil, errors.New("unexpected RPC")
				}
			},
		}
		client := NewClient(ClientOptions{Transport: stub, Protected: stub})
		client.catalogs["acc1"] = catalog
		if _, err := client.Generate(context.Background(), GenerateRequest{
			AccountID: "acc1",
			Model:     "gemini-nano-banana-3",
			Contents:  []Content{{Role: RoleUser, Parts: []Part{{Text: "draw"}}}},
		}); err == nil {
			t.Fatalf("expected 503 error after max retries")
		}
		if attempts.Load() != 6 {
			t.Fatalf("code 14 attempts = %d, want 6 (1 initial + 5 retries)", attempts.Load())
		}
		select {
		case <-cancelCh:
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for CancelInteraction")
		}
	})

	t.Run("context cancelled during backoff exits promptly and cancels task", func(t *testing.T) {
		origBase, origCap := interactionStreamRetryBase, interactionStreamRetryCap
		interactionStreamRetryBase = 5 * time.Second
		interactionStreamRetryCap = 5 * time.Second
		t.Cleanup(func() {
			interactionStreamRetryBase, interactionStreamRetryCap = origBase, origCap
		})

		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		var attempts atomic.Int32
		var cancelOnce sync.Once
		cancelCh := make(chan struct{}, 2)
		stub := &stubTaskInteractionRPC{
			doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
				switch req.Method {
				case "CreateInteraction":
					return taskJSONProtoResponse(http.StatusOK, string(createdJSON)), nil
				case "GetInteractionStream":
					attempts.Add(1)
					cancelOnce.Do(func() {
						go func() {
							time.Sleep(15 * time.Millisecond)
							stop()
						}()
					})
					return taskJSONProtoResponse(http.StatusServiceUnavailable, `[14,"UNAVAILABLE"]`), nil
				case "CancelInteraction":
					cancelCh <- struct{}{}
					return taskJSONProtoResponse(http.StatusOK, `[]`), nil
				default:
					return nil, errors.New("unexpected RPC")
				}
			},
		}
		client := NewClient(ClientOptions{Transport: stub, Protected: stub})
		client.catalogs["acc1"] = catalog
		_, err := client.Generate(ctx, GenerateRequest{
			AccountID: "acc1",
			Model:     "gemini-nano-banana-3",
			Contents:  []Content{{Role: RoleUser, Parts: []Part{{Text: "draw"}}}},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("stream attempts = %d, want 1 (must cancel during first backoff without retrying)", attempts.Load())
		}
		select {
		case <-cancelCh:
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for CancelInteraction")
		}
	})
}

func TestInteractionTaskMidStreamCancelAndPendingCancelLock(t *testing.T) {
	withFastInteractionTaskRetry(t)
	catalog := newTaskCatalog(t, "gemini-nano-banana-3")

	createdArr := make([]any, 30)
	createdArr[0] = "int-mid"
	createdArr[29] = 1
	createdJSON, _ := json.Marshal(createdArr)

	// 1) 首包提交后调用方取消，双状态锁放行并精准触发一次 CancelInteraction
	midCancelCh := make(chan string, 2)
	pipeR, pipeW := io.Pipe()
	t.Cleanup(func() {
		_ = pipeW.Close()
		_ = pipeR.Close()
	})
	midStub := &stubTaskInteractionRPC{
		doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
			switch req.Method {
			case "CreateInteraction":
				return taskJSONProtoResponse(http.StatusOK, string(createdJSON)), nil
			case "GetInteractionStream":
				return &RPCResponse{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{JSONProtobufContentType}},
					Body:       pipeR,
				}, nil
			case "CancelInteraction":
				midCancelCh <- string(req.Body)
				return taskJSONProtoResponse(http.StatusOK, `[]`), nil
			default:
				return nil, errors.New("unexpected RPC")
			}
		},
	}
	go func() {
		_, _ = pipeW.Write([]byte(`[[[null,null,null,null,null,null,null,null,null,null,[0,[["partial"]]]]`))
	}()
	midClient := NewClient(ClientOptions{Transport: midStub, Protected: midStub})
	midClient.catalogs["acc1"] = catalog
	midCtx, midStop := context.WithCancel(context.Background())
	midEvents, err := midClient.Generate(midCtx, GenerateRequest{
		AccountID: "acc1",
		Model:     "gemini-nano-banana-3",
		Contents:  []Content{{Role: RoleUser, Parts: []Part{{Text: "draw"}}}},
	})
	if err != nil {
		t.Fatalf("mid-stream Generate failed: %v", err)
	}
	ev := <-midEvents
	if ev.Kind != EventText || ev.Text != "partial" {
		t.Fatalf("first event = %+v, want text partial", ev)
	}
	midStop()
	_ = pipeW.Close()
	for range midEvents {
	}
	select {
	case gotCancel := <-midCancelCh:
		want := `["interactions/int-mid",1,"models/gemini-nano-banana-3"]`
		if gotCancel != want {
			t.Fatalf("mid-stream cancel body = %s, want %s", gotCancel, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for CancelInteraction after mid-stream cancel")
	}

	// 2) 首包已发但流紧接着以非终态截断（覆盖 committed/cancelPending 交错竞态路径），仍精准触发一次 CancelInteraction
	truncCancelCh := make(chan string, 2)
	truncStub := &stubTaskInteractionRPC{
		doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
			switch req.Method {
			case "CreateInteraction":
				return taskJSONProtoResponse(http.StatusOK, string(createdJSON)), nil
			case "GetInteractionStream":
				// 发出一个文本事件后流未给最终 interaction 即关闭，触发首包后截断错误
				return taskJSONProtoResponse(http.StatusOK, `[[[null,null,null,null,null,null,null,null,null,null,[0,[["first"]]]]]]`), nil
			case "CancelInteraction":
				truncCancelCh <- string(req.Body)
				return taskJSONProtoResponse(http.StatusOK, `[]`), nil
			default:
				return nil, errors.New("unexpected RPC")
			}
		},
	}
	truncClient := NewClient(ClientOptions{Transport: truncStub, Protected: truncStub})
	truncClient.catalogs["acc1"] = catalog
	truncEvents, err := truncClient.Generate(context.Background(), GenerateRequest{
		AccountID: "acc1",
		Model:     "gemini-nano-banana-3",
		Contents:  []Content{{Role: RoleUser, Parts: []Part{{Text: "draw"}}}},
	})
	if err != nil {
		t.Fatalf("truncated stream Generate failed before first event: %v", err)
	}
	for range truncEvents {
	}
	select {
	case gotCancel := <-truncCancelCh:
		want := `["interactions/int-mid",1,"models/gemini-nano-banana-3"]`
		if gotCancel != want {
			t.Fatalf("truncated cancel body = %s, want %s", gotCancel, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for CancelInteraction on post-commit truncated stream")
	}
}

func TestInteractionCancelRetryAndIdempotency(t *testing.T) {
	t.Run("404 retries within window and stops on 200", func(t *testing.T) {
		var attempts atomic.Int32
		stub := &stubTaskInteractionRPC{
			doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
				if attempts.Add(1) == 1 {
					return taskJSONProtoResponse(http.StatusNotFound, `[5,"NOT_FOUND"]`), nil
				}
				return taskJSONProtoResponse(http.StatusOK, `[]`), nil
			},
		}
		client := NewClient(ClientOptions{Transport: stub, Protected: stub})
		client.cancelInteraction(context.Background(), "acc1", "int-1", "gemini-nano-banana-3", true, interactionCancelParams{
			window: 500 * time.Millisecond,
			base:   5 * time.Millisecond,
			cap:    20 * time.Millisecond,
		})
		if attempts.Load() != 2 {
			t.Fatalf("cancel attempts = %d, want 2 (404 -> 200)", attempts.Load())
		}
	})

	t.Run("non-404 errors do not retry", func(t *testing.T) {
		for _, status := range []int{http.StatusForbidden, http.StatusInternalServerError} {
			var attempts atomic.Int32
			stub := &stubTaskInteractionRPC{
				doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
					attempts.Add(1)
					return taskJSONProtoResponse(status, `[7,"ERR"]`), nil
				},
			}
			client := NewClient(ClientOptions{Transport: stub, Protected: stub})
			client.cancelInteraction(context.Background(), "acc1", "int-1", "gemini-nano-banana-3", true, interactionCancelParams{
				window: 200 * time.Millisecond,
				base:   5 * time.Millisecond,
				cap:    20 * time.Millisecond,
			})
			if attempts.Load() != 1 {
				t.Fatalf("status=%d cancel attempts = %d, want 1", status, attempts.Load())
			}
		}
	})

	t.Run("newInteractionCancel is idempotent via sync.Once", func(t *testing.T) {
		var attempts atomic.Int32
		done := make(chan struct{}, 4)
		stub := &stubTaskInteractionRPC{
			doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
				attempts.Add(1)
				done <- struct{}{}
				return taskJSONProtoResponse(http.StatusOK, `[]`), nil
			},
		}
		client := NewClient(ClientOptions{Transport: stub, Protected: stub})
		cancelFn := client.newInteractionCancel("acc1", "int-1", "gemini-nano-banana-3", true)
		cancelFn()
		cancelFn()
		cancelFn()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for idempotent cancel")
		}
		select {
		case <-done:
			t.Fatalf("second CancelInteraction sent, want exactly one")
		case <-time.After(100 * time.Millisecond):
		}
		if attempts.Load() != 1 {
			t.Fatalf("cancel attempts = %d, want 1", attempts.Load())
		}
	})
}

// TestInteractionTaskStopSequenceCancelsTask 检查后台任务未到终态时本地命中 stop sequence：调用方以 stop_sequence 结束，云端任务收到一次取消
func TestInteractionTaskStopSequenceCancelsTask(t *testing.T) {
	withFastInteractionTaskRetry(t)
	catalog := newTaskCatalog(t, "gemini-nano-banana-3")

	pipeR, pipeW := io.Pipe()
	t.Cleanup(func() {
		_ = pipeW.Close()
		_ = pipeR.Close()
	})
	cancelCh := make(chan string, 2)
	stub := &stubTaskInteractionRPC{
		doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
			switch req.Method {
			case "CreateInteraction":
				return taskJSONProtoResponse(http.StatusOK, `["int-stop"]`), nil
			case "GetInteractionStream":
				return &RPCResponse{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{JSONProtobufContentType}},
					Body:       pipeR,
				}, nil
			case "CancelInteraction":
				cancelCh <- string(req.Body)
				return taskJSONProtoResponse(http.StatusOK, `[]`), nil
			default:
				return nil, errors.New("unexpected RPC: " + req.Method)
			}
		},
	}
	go func() {
		_, _ = pipeW.Write([]byte(`[[[null,null,null,null,null,null,null,null,null,null,[0,[["before STOP after"]]]]`))
	}()
	client := NewClient(ClientOptions{Transport: stub, Protected: stub})
	client.catalogs["acc1"] = catalog
	events, err := client.Generate(context.Background(), GenerateRequest{
		AccountID: "acc1",
		Model:     "gemini-nano-banana-3",
		Contents:  []Content{{Role: RoleUser, Parts: []Part{{Text: "draw"}}}},
		Config:    GenerationConfig{StopSequences: []string{"STOP"}},
	})
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	var text strings.Builder
	var finish Event
	for event := range events {
		switch event.Kind {
		case EventText:
			text.WriteString(event.Text)
		case EventFinish:
			finish = event
		}
	}
	if text.String() != "before " || finish.FinishReason != "stop_sequence" || finish.StopSequence != "STOP" {
		t.Fatalf("text = %q, finish = %+v, want text before the stop sequence and finish stop_sequence", text.String(), finish)
	}
	select {
	case got := <-cancelCh:
		if want := `["interactions/int-stop",null,"models/gemini-nano-banana-3"]`; got != want {
			t.Fatalf("cancel body = %s, want %s", got, want)
		}
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for CancelInteraction after the local stop sequence")
	}
	select {
	case got := <-cancelCh:
		t.Fatalf("second CancelInteraction %s, want exactly one", got)
	case <-time.After(100 * time.Millisecond):
	}
}
