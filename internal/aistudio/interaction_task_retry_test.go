package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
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
	origStreamBase, origStreamCap, origStreamJitter := interactionStreamRetryBase, interactionStreamRetryCap, interactionStreamRetryJitter
	origCancelWin, origCancelBase, origCancelCap := interactionCancelRetryWindow, interactionCancelRetryBase, interactionCancelRetryCap
	interactionStreamRetryBase = time.Millisecond
	interactionStreamRetryCap = 4 * time.Millisecond
	interactionStreamRetryJitter = func() float64 { return 1.0 }
	interactionCancelRetryWindow = 100 * time.Millisecond
	interactionCancelRetryBase = 10 * time.Millisecond
	interactionCancelRetryCap = 20 * time.Millisecond
	t.Cleanup(func() {
		interactionStreamRetryBase, interactionStreamRetryCap, interactionStreamRetryJitter = origStreamBase, origStreamCap, origStreamJitter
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
	body, proofAt, err := encodeGetInteractionRequest("int-1", "deep-research-preview-04-2026", false, true)
	if err != nil || proofAt <= 0 {
		t.Fatalf("encodeGetInteractionRequest failed: proofAt=%d err=%v", proofAt, err)
	}
	var decoded []any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 7 || decoded[6] != "models/deep-research-preview-04-2026" {
		t.Fatalf("default GetInteractionStream body = %s", string(body))
	}

	hostedBody, _, err := encodeGetInteractionRequest("int-1", "deep-research-preview-04-2026", true, true)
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

// taskReplayPicture 是重接用例中 agent 输出的图片
const taskReplayPicture = `[null,[1,"iVBORw0KGgo="]]`

// taskReplayEvents 是一个后台任务按顺序输出的事件：步骤 0 为思考，步骤 1 为正文、图片与引用，步骤 2 为正文；size 为每个文字分片的字节数
func taskReplayEvents(size int) []string {
	delta := func(step int, content string) string {
		return fmt.Sprintf(`[null,null,null,null,null,null,null,null,null,null,[%d,%s]]`, step, content)
	}
	start := func(step int, kind string) string {
		return fmt.Sprintf(`[null,null,null,null,null,null,null,null,null,[%d,%s]]`, step, kind)
	}
	split := func(step int, text, format string) []string {
		var events []string
		for len(text) > 0 {
			count := min(size, len(text))
			events = append(events, delta(step, fmt.Sprintf(format, text[:count])))
			text = text[count:]
		}
		return events
	}
	events := []string{start(0, `[null,null,[]]`)}
	events = append(events, split(0, "planning the research", `[null,null,null,null,null,[[[%q]]]]`)...)
	events = append(events, start(1, `[null,[]]`))
	events = append(events, split(1, "first section of the report", `[[%q]]`)...)
	events = append(events, delta(1, taskReplayPicture))
	events = append(events, delta(1, `[null,null,null,null,null,null,null,null,null,[[[0,5,null,["https://example.com/a","A"]]]]]`))
	events = append(events, start(2, `[null,[]]`))
	return append(events, split(2, "second section, second section", `[[%q]]`)...)
}

const taskReplayFinal = `[null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[["int-replay",3]]]`

// taskReplayPolled 是同一任务完成后 GetInteraction 返回的内容，步骤依次为用户输入、思考与两个模型输出，text 为第一段正文
func taskReplayPolled(text string) string {
	return fmt.Sprintf(`["int-replay",3,null,null,null,null,null,null,null,null,null,null,[7,null,null,null,5,null,null,null,3,15],null,null,null,null,null,null,null,null,null,null,null,null,[[[[["research"]]]],[null,null,[null,[["planning the research"]]]],[null,[[[[%q,[[0,5,null,["https://example.com/a","A"]]]]],%s]]],[null,[[[["second section, second section"]]]]]]]`, text, taskReplayPicture)
}

// taskReplayOutcome 是一次重接用例中客户端收到的内容与上游收到的请求次数
type taskReplayOutcome struct {
	thoughts, text      string
	pictures, citations int
	finished            bool
	err                 error
	created, streams    int
	polls, canceled     int
}

// runTaskReplay 依次以 bodies 回答 GetInteractionStream，用完后重复最后一个，返回客户端收到的内容
func runTaskReplay(t *testing.T, bodies ...func() io.Reader) taskReplayOutcome {
	t.Helper()
	return runTaskPoll(t, nil, bodies...)
}

// runTaskPoll 与 runTaskReplay 相同，另依次以 polls 回答 GetInteraction，用完后重复最后一个：string 为正文，error 为发送失败
func runTaskPoll(t *testing.T, polls []any, bodies ...func() io.Reader) taskReplayOutcome {
	t.Helper()
	withFastInteractionTaskRetry(t)
	var created, streams, polled, canceled atomic.Int32
	stub := &stubTaskInteractionRPC{doFunc: func(_ context.Context, req RPCRequest) (*RPCResponse, error) {
		switch req.Method {
		case "CreateInteraction":
			created.Add(1)
			return taskJSONProtoResponse(http.StatusOK, `["int-replay"]`), nil
		case "GetInteractionStream":
			index := min(int(streams.Add(1)), len(bodies)) - 1
			response := taskJSONProtoResponse(http.StatusOK, "")
			response.Body = io.NopCloser(bodies[index]())
			return response, nil
		case "GetInteraction":
			index := int(polled.Add(1))
			if want := fmt.Sprintf(`["int-replay",null,null,null,"!proof-%d",1,"models/gemini-nano-banana-3"]`, int(created.Load()+streams.Load())+index); string(req.Body) != want {
				t.Errorf("GetInteraction 请求为 %s，应为 %s", req.Body, want)
			}
			if len(polls) == 0 {
				return taskJSONProtoResponse(http.StatusNotFound, `[,[5,"Requested entity was not found."]]`), nil
			}
			if failure, ok := polls[min(index, len(polls))-1].(error); ok {
				return nil, failure
			}
			return taskJSONProtoResponse(http.StatusOK, polls[min(index, len(polls))-1].(string)), nil
		case "CancelInteraction":
			canceled.Add(1)
			return taskJSONProtoResponse(http.StatusOK, `[]`), nil
		}
		return nil, errors.New("unexpected RPC: " + req.Method)
	}}
	client := NewClient(ClientOptions{Transport: stub, Protected: stub})
	client.catalogs["acc1"] = newTaskCatalog(t, "gemini-nano-banana-3")
	events, err := client.Generate(context.Background(), GenerateRequest{
		AccountID: "acc1", Model: "gemini-nano-banana-3",
		Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "research"}}}},
	})
	outcome := taskReplayOutcome{err: err}
	for err == nil {
		event, ok := <-events
		if !ok {
			break
		}
		switch event.Kind {
		case EventReasoning:
			outcome.thoughts += event.Text
		case EventText:
			outcome.text += event.Text
		case EventMedia:
			outcome.pictures++
		case EventCitation:
			outcome.citations++
		case EventGrounding:
			outcome.citations += len(event.Grounding.Chunks)
		case EventFinish:
			outcome.finished = true
		case EventError:
			outcome.err = event.Err
		}
	}
	outcome.created, outcome.streams, outcome.polls = int(created.Load()), int(streams.Load()), int(polled.Load())
	if outcome.err != nil {
		for deadline := time.Now().Add(time.Second); canceled.Load() == 0 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
	}
	outcome.canceled = int(canceled.Load())
	return outcome
}

// taskReplayBody 返回输出 events 后以 tail 结束的流，failure 非空时读完后返回该错误
func taskReplayBody(events []string, tail string, failure error) func() io.Reader {
	return func() io.Reader {
		body := io.Reader(strings.NewReader(`[[` + strings.Join(events, ",") + tail))
		if failure != nil {
			body = io.MultiReader(body, iotest.ErrReader(failure))
		}
		return body
	}
}

// TestInteractionTaskStreamReconnectsAfterOutput 核对后台任务已经输出内容后断开时以同一任务重接：重放的流按不同大小分片，客户端收到的思考、正文、图片与引用各只有一份，只创建一个任务且不取消它
func TestInteractionTaskStreamReconnectsAfterOutput(t *testing.T) {
	complete := taskReplayBody(append(taskReplayEvents(11), taskReplayFinal), `]]`, nil)
	first := taskReplayEvents(4)
	for name, tail := range map[string]struct {
		tail    string
		failure error
	}{
		"码 14":      {`],[14,"unavailable"]]`, nil},
		"码 4":       {`],[4,"deadline exceeded"]]`, nil},
		"没有最终结果就结束": {`]]`, nil},
		"正文提前结束":    {``, nil},
		"连接断开":      {``, errors.New("read tcp: connection reset by peer")},
	} {
		for _, count := range []int{1, 3, 9, 14, 15, 16, len(first)} {
			t.Run(fmt.Sprintf("%s，已收 %d 个事件", name, count), func(t *testing.T) {
				got := runTaskReplay(t, taskReplayBody(first[:count], tail.tail, tail.failure), complete)
				want := taskReplayOutcome{thoughts: "planning the research", text: "first section of the reportsecond section, second section", pictures: 1, citations: 1, finished: true, created: 1, streams: 2}
				if got != want {
					t.Fatalf("得到 %+v\n应为 %+v", got, want)
				}
			})
		}
	}
}

// TestInteractionTaskStreamReplayMismatch 核对重放的内容与已输出的不同时以断开时的错误结束，不输出重放中的内容，并取消上游任务
func TestInteractionTaskStreamReplayMismatch(t *testing.T) {
	first := taskReplayEvents(4)
	for name, replace := range map[string][2]string{
		"思考不同":  {"planning", "thinking"},
		"正文不同":  {"first sect", "other sect"},
		"图片不同":  {"iVBORw0KGgo=", "iVBORw0KGgoB"},
		"引用不同":  {"example.com/a", "example.com/b"},
		"步骤被重排": {`,null,[0,`, `,null,[7,`},
	} {
		t.Run(name, func(t *testing.T) {
			other := taskReplayEvents(40)
			for index := range other {
				other[index] = strings.Replace(other[index], replace[0], replace[1], 1)
			}
			if name == "步骤被重排" {
				other = append([]string{`[null,null,null,null,null,null,null,null,null,null,[0,[["moved"]]]]`}, other...)
			}
			got := runTaskReplay(t, taskReplayBody(first, `],[14,"unavailable"]]`, nil), taskReplayBody(append(other, taskReplayFinal), `]]`, nil))
			var rpc *RPCError
			if !errors.As(got.err, &rpc) || rpc.Code != 14 || got.finished || got.streams != 2 || got.created != 1 || got.canceled != 1 {
				t.Fatalf("应以码 14 结束并取消任务：%+v", got)
			}
			if got.thoughts != "planning the research" || got.text != "first section of the reportsecond section, second section" || got.pictures != 1 || got.citations != 0 {
				t.Fatalf("输出了重放中的内容：%+v", got)
			}
		})
	}
}

// TestInteractionTaskStreamReconnectLimit 核对收到的事件比以往多时次数从 1 重新计算，连续没有进展时码 14 重接 5 次、码 4 重接 4 次后以真实错误结束并取消任务
func TestInteractionTaskStreamReconnectLimit(t *testing.T) {
	events := taskReplayEvents(4)
	for _, test := range []struct {
		code    int64
		streams int
	}{{14, 6}, {4, 5}} {
		tail := fmt.Sprintf(`],[%d,"interrupted"]]`, test.code)
		got := runTaskReplay(t, taskReplayBody(events[:5], tail, nil))
		var rpc *RPCError
		if !errors.As(got.err, &rpc) || rpc.Code != test.code || got.streams != test.streams || got.canceled != 1 {
			t.Fatalf("码 %d：%+v，应取流 %d 次", test.code, got, test.streams)
		}
		growing := make([]func() io.Reader, 0, len(events))
		for count := 2; count <= len(events); count++ {
			growing = append(growing, taskReplayBody(events[:count], tail, nil))
		}
		got = runTaskReplay(t, append(growing, taskReplayBody(append(events, taskReplayFinal), `]]`, nil))...)
		if got.err != nil || !got.finished || got.created != 1 || got.streams != len(events) || got.text != "first section of the reportsecond section, second section" {
			t.Fatalf("码 %d：每次都有进展时应一直重接到完成：%+v", test.code, got)
		}
	}
}

// TestInteractionTaskPollsAfterReconnects 核对重接次数用完后以 GetInteraction 查询同一任务：进行中与连接失败时继续查询，完成后只输出还没有输出过的正文、图片与引用，内容相同的图片按张数计；任务失败、正文对不上、查询被拒、连续失败 6 次与查询满 20 次时以对应的错误结束
func TestInteractionTaskPollsAfterReconnects(t *testing.T) {
	const text = "first section of the reportsecond section, second section"
	events := taskReplayEvents(4)
	running := `["int-replay",1,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[[[[["research"]]]]]]`
	lost := &url.Error{Op: "Post", URL: "https://example.invalid", Err: io.ErrUnexpectedEOF}
	complete := taskReplayPolled("first section of the report")
	for name, test := range map[string]struct {
		count int
		polls []any
		want  taskReplayOutcome
		// reason 是结束错误的文字，为空时请求完成
		reason string
	}{
		"没有输出过":     {0, []any{running, lost, complete}, taskReplayOutcome{text: text, pictures: 1, citations: 1, finished: true, polls: 3}, ""},
		"已输出部分正文":   {9, []any{complete}, taskReplayOutcome{thoughts: "planning the research", text: text, pictures: 1, citations: 1, finished: true, polls: 1}, ""},
		"已输出全部内容":   {len(events), []any{complete}, taskReplayOutcome{thoughts: "planning the research", text: text, pictures: 1, citations: 1, finished: true, polls: 1}, ""},
		"图片之后的正文不同": {9, []any{taskReplayPolled("fi")}, taskReplayOutcome{thoughts: "planning the research", text: "firs", polls: 1, canceled: 1}, "unavailable"},
		"两张相同的图片":   {16, []any{strings.Replace(complete, taskReplayPicture, taskReplayPicture+","+taskReplayPicture, 1)}, taskReplayOutcome{thoughts: "planning the research", text: text, pictures: 2, citations: 1, finished: true, polls: 1}, ""},
		"正文与已输出的不同": {9, []any{taskReplayPolled("another section of the report")}, taskReplayOutcome{thoughts: "planning the research", text: "firs", polls: 1, canceled: 1}, "unavailable"},
		"任务失败":      {0, []any{running, `["int-replay",4]`}, taskReplayOutcome{polls: 2}, "interaction failed"},
		"查询被拒":      {0, nil, taskReplayOutcome{polls: 1, canceled: 1}, "unavailable"},
		"一直连不上":     {0, []any{lost}, taskReplayOutcome{polls: 6, canceled: 1}, "unavailable"},
		"一直没有完成":    {0, []any{running}, taskReplayOutcome{polls: 20, canceled: 1}, "unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			got := runTaskPoll(t, test.polls, taskReplayBody(events[:test.count], `],[14,"unavailable"]]`, nil))
			err := got.err
			// 取流 1 次，之后重接 5 次
			got.err, test.want.created, test.want.streams = nil, 1, 6
			if got != test.want || test.reason == "" && err != nil || test.reason != "" && (err == nil || !strings.Contains(err.Error(), test.reason)) {
				t.Fatalf("得到 %+v 错误 %v\n应为 %+v 错误 %q", got, err, test.want, test.reason)
			}
		})
	}
}
