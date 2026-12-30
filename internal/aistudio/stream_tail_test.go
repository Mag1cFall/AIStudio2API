package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func tailClient(body func() io.ReadCloser) (*Client, *stubTaskInteractionRPC) {
	rpc := &stubTaskInteractionRPC{doFunc: func(context.Context, RPCRequest) (*RPCResponse, error) {
		return &RPCResponse{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: body()}, nil
	}}
	client := NewClient(ClientOptions{Protected: rpc})
	model := Model{ID: "m", Capabilities: map[string]bool{"function_declarations": true}}
	client.setModelCatalog("a", modelCatalog{entries: map[string]modelEntry{"m": {model: model}}})
	return client, rpc
}

// 经过真实的 Generate、Playground 解码与重新生成路径，仅替换传输层。
func tailGenerate(t *testing.T, ctx context.Context, body func() io.ReadCloser) (<-chan Event, *stubTaskInteractionRPC) {
	t.Helper()
	client, rpc := tailClient(body)
	events, err := client.Generate(ctx, GenerateRequest{
		Model: "m", AccountID: "a", Config: GenerationConfig{HideThinking: true},
		Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "hello"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return events, rpc
}

func tailEvents(events <-chan Event) []Event {
	var got []Event
	for event := range events {
		got = append(got, event)
	}
	return got
}

func TestStreamTailHiddenProgressAndTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer writer.Close()
		var progress []Event
		var parentCalls int
		ctx := ContextWithStreamProgressObserver(t.Context(), func(Event) { parentCalls++ })
		ctx = ContextWithStreamProgressObserver(ctx, func(event Event) {
			progress = append(progress, event)
			if parentCalls != len(progress) {
				t.Error("parent observer must run first")
			}
		})
		events, rpc := tailGenerate(t, ctx, func() io.ReadCloser { return reader })
		write := func(data string) {
			t.Helper()
			if _, err := io.WriteString(writer, data); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		write(`[[[[[[[[null,"secret",null,null,null,null,null,null,null,null,null,null,true]],"model"]]],null,[2,0,5,null,null,null,null,null,null,3]]`)
		if len(progress) != 1 || progress[0].Kind != EventReasoning || !progress[0].Thought || progress[0].Text != "" || progress[0].FrameUsage == nil || progress[0].FrameUsage.ReasoningTokens != 3 {
			t.Fatalf("hidden progress = %+v", progress)
		}
		write(`,[[[[[[null,"  ",null,null,null,null,null,null,null,null,null,null,true]],"model"]]]]`)
		write(`,[null,null,[2,0,6]],[[[null]],null,[2,0,7]]`)
		if len(progress) != 3 || progress[1].Kind != EventUsage || progress[1].Usage.TotalTokens != 6 || progress[2].Usage.TotalTokens != 7 {
			t.Fatalf("usage-only progress = %+v", progress)
		}
		time.Sleep(12 * time.Second)
		start := time.Now()
		write(`,[[[[[[null,"answer"]],"model"],1]],null,[2,1,8]]`)
		if len(progress) != 5 || progress[3].Kind != EventUsage || progress[3].Usage.TotalTokens != 8 || progress[4].Kind != EventFinish || progress[4].FinishReason != "stop" {
			t.Fatalf("buffered progress = %+v", progress)
		}
		if len(events) != 1 {
			t.Fatalf("public events before tail = %d", len(events))
		}
		time.Sleep(7 * time.Second)
		write(`  `)
		got := tailEvents(events)
		if elapsed := time.Since(start); elapsed != 8*time.Second || len(rpc.requests) != 1 {
			t.Fatalf("elapsed = %v, calls = %d", elapsed, len(rpc.requests))
		}
		if len(got) != 3 || got[0].Kind != EventText || got[0].Text != "answer" || got[1].Kind != EventUsage || got[1].Usage.TotalTokens != 8 || got[2].Kind != EventFinish || got[2].FinishReason != "stop" {
			t.Fatalf("public events = %+v", got)
		}
	})
}

func TestStreamTailCancelBlockedRead(t *testing.T) {
	for _, prefix := range []string{`[[`, `[[[[[null,1]]]`} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reader, writer := io.Pipe()
			defer writer.Close()
			events, rpc := tailGenerate(t, ctx, func() io.ReadCloser { return reader })
			if _, err := io.WriteString(writer, prefix); err != nil {
				t.Fatal(err)
			}
			synctest.Wait() // 解码器已在下一次 Read 等待，传输层不监听 ctx。
			start := time.Now()
			cancel()
			if got := tailEvents(events); len(got) != 0 || time.Since(start) != 0 || len(rpc.requests) != 1 {
				t.Fatalf("events = %+v, elapsed = %v, calls = %d", got, time.Since(start), len(rpc.requests))
			}
			if _, err := io.WriteString(writer, " "); !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("body still open, write returned %v", err)
			}
		})
	}
}

func TestStreamTailAbnormalFinishDoesNotRegenerateOnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer writer.Close()
		events, rpc := tailGenerate(t, t.Context(), func() io.ReadCloser { return reader })
		if _, err := io.WriteString(writer, `[[[[[null,10]],null,[2,0,2]]`); err != nil {
			t.Fatal(err)
		}
		got := tailEvents(events)
		var abnormal *AbnormalFinishError
		if len(rpc.requests) != 1 || len(got) != 1 || !errors.As(got[0].Err, &abnormal) || abnormal.Reason != "malformed_function_call" {
			t.Fatalf("calls = %d, events = %+v", len(rpc.requests), got)
		}
	})
}

func TestStreamTailBlankFinishDoesNotStartTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer writer.Close()
		go func() {
			time.Sleep(10 * time.Second)
			_ = writer.Close()
		}()
		decode := func(source io.Reader, emit func(Event) error) error {
			for _, reason := range []string{" \t", "0", " UNSPECIFIED ", "FINISH_REASON_UNSPECIFIED", "provider_ ", "provider_\t"} {
				if err := emit(Event{Kind: EventFinish, FinishReason: reason}); err != nil {
					return err
				}
			}
			_, err := io.Copy(io.Discard, source)
			return err
		}
		start := time.Now()
		response := &RPCResponse{Body: reader}
		err := response.readStream(t.Context(), decode, func(Event) error { return nil })
		if err != nil || time.Since(start) != 10*time.Second {
			t.Fatalf("blank finish started timer, elapsed = %v, err = %v", time.Since(start), err)
		}
	})
}

func TestStreamTailBuildUsageOnly(t *testing.T) {
	var progress []Event
	decoder := &BuildStreamDecoder{progress: func(event Event) { progress = append(progress, event) }}
	events, err := decoder.Decode([]byte(`{"usageMetadata":{"promptTokenCount":2,"thoughtsTokenCount":5,"totalTokenCount":7}}`))
	if err != nil || len(events) != 0 || len(progress) != 1 || progress[0].Kind != EventUsage || progress[0].Usage.ReasoningTokens != 5 {
		t.Fatalf("public = %+v, progress = %+v, err = %v", events, progress, err)
	}
}

func TestStreamTailInteractionTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer writer.Close()
		go func() { _, _ = io.WriteString(writer, `[[[null,[["id",3]]]`) }()
		decoder := newInteractionStreamDecoder("CreateInteractionStream")
		var got []Event
		start := time.Now()
		err := decoder.read(t.Context(), &RPCResponse{Body: reader}, func(e Event) error {
			got = append(got, e)
			return nil
		})
		if err != nil || time.Since(start) != 8*time.Second || len(got) != 1 || got[0].Kind != EventFinish || got[0].FinishReason != "stop" {
			t.Fatalf("events = %+v, elapsed = %v, err = %v", got, time.Since(start), err)
		}
	})
}

func TestStreamTailFinishReasonNormalization(t *testing.T) {
	for _, reason := range []string{"", " \t", "0", "UNSPECIFIED", " FINISH_REASON_UNSPECIFIED ", "FINISH_REASON_", "provider_  "} {
		decoder := &BuildStreamDecoder{}
		encoded, _ := json.Marshal(reason)
		events, err := decoder.Decode([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":` + string(encoded) + `}]}`))
		if err != nil || len(events) != 1 || events[0].Kind != EventText || events[0].FinishFrame || !errors.Is(decoder.End(), errMissingFinishFrame) {
			t.Fatalf("Build %q: events = %+v, err = %v, end = %v", reason, events, err, decoder.End())
		}
		events, err = decoder.Decode([]byte(`{"candidates":[{"finishReason":" FINISH_REASON_STOP "}]}`))
		if err != nil || len(events) != 1 || events[0].FinishReason != "stop" || decoder.End() != nil {
			t.Fatalf("Build stop after %q: events = %+v, err = %v", reason, events, err)
		}
	}
	if got := buildFinishReason("FUTURE_REASON"); got != "provider_future_reason" || !ValidFinishReason(got) {
		t.Fatalf("unknown Build reason = %q", got)
	}
	decoder := NewFrameDecoder()
	events, err := decoder.decodeValid([]byte(`[[[null,0]],null,[2,1,3]]`))
	if err != nil || len(events) != 0 || !errors.Is(decoder.End(), errMissingFinishFrame) {
		t.Fatalf("Playground 0: events = %+v, err = %v, end = %v", events, err, decoder.End())
	}
	events, err = decoder.decodeValid([]byte(`[[[null,1]]]`))
	if err != nil || len(events) != 2 || events[0].Usage.TotalTokens != 3 || events[1].FinishReason != "stop" || decoder.End() != nil {
		t.Fatalf("Playground stop: events = %+v, err = %v", events, err)
	}
}

func TestStreamTailInteractionCommit(t *testing.T) {
	for _, tc := range []struct {
		name, tail string
		wantError  bool
	}{
		{"normal", `,[0]]`, false},
		{"timeout", ``, false},
		{"trailer", `,[13,"internal"]]`, true},
		{"trailerBeforeStall", `,[13,"internal"]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reader, writer := io.Pipe()
				defer writer.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var progress []Event
				ctx = ContextWithStreamProgressObserver(ctx, func(e Event) { progress = append(progress, e) })
				client := &Client{turns: newModelTurnHistory()}
				go func() {
					_, _ = io.WriteString(writer, `[[[null,null,null,null,null,null,null,null,null,null,[0,[["answer"],null,null,null,null,null,["sig"]]]],[null,[["id",3]]]]`)
				}()
				events, err := client.interactionEvents(ctx, GenerateRequest{}, modelEntry{}, func(emit func(Event) error) error {
					return newInteractionStreamDecoder("CreateInteractionStream").read(ctx, &RPCResponse{Body: reader}, emit)
				}, nil, nil, "key", true)
				if err != nil {
					t.Fatal(err)
				}
				restoredParts := func() []Part {
					restored, _, _ := client.turns.restore("key", []Content{{Role: RoleAssistant, Parts: []Part{{Text: "answer"}}}})
					return restored[0].Parts
				}
				synctest.Wait()
				if len(progress) != 1 || progress[0].FinishReason != "stop" || len(events) != 2 || len(restoredParts()) != 1 {
					t.Fatalf("before trailer: progress = %+v, queued = %d, restored = %+v", progress, len(events), restoredParts())
				}
				if text, sig := <-events, <-events; text.Text != "answer" || sig.ThoughtSignature != "sig" {
					t.Fatalf("text = %+v, signature = %+v", text, sig)
				}
				start := time.Now()
				if tc.tail != "" {
					if _, err := io.WriteString(writer, tc.tail); err != nil {
						t.Fatal(err)
					}
				}
				last := <-events
				cancel() // 下游在终态到达时立即停止消费。
				parts := restoredParts()
				if tc.wantError {
					var rpc *RPCError
					if last.Kind != EventError || !errors.As(last.Err, &rpc) || len(parts) != 1 || time.Since(start) != 0 {
						t.Fatalf("expected immediate trailer failure: %+v, restored = %+v", last, parts)
					}
				} else {
					if last.Kind != EventFinish || last.FinishReason != "stop" || len(parts) != 2 || parts[1].ThoughtSignature != "sig" {
						t.Fatalf("finish = %+v, restored = %+v", last, parts)
					}
					if tc.tail == "" && time.Since(start) != streamTailTimeout || tc.tail != "" && time.Since(start) != 0 {
						t.Fatalf("elapsed = %v", time.Since(start))
					}
				}
				if extra, ok := <-events; ok {
					t.Fatalf("unexpected event after terminal event: %+v", extra)
				}
			})
		})
	}
}

func TestStreamTailToolCallFrameUsageImmutable(t *testing.T) {
	reader, writer := io.Pipe()
	defer writer.Close()
	events, _ := tailGenerate(t, t.Context(), func() io.ReadCloser { return reader })
	if _, err := io.WriteString(writer, `[[[[[[[[null,null,null,null,null,null,null,null,null,null,["tool"]]],"model"]]],null,[2,null,7]]`); err != nil {
		t.Fatal(err)
	}
	call := <-events
	if call.Kind != EventToolCall || call.FrameUsage == nil {
		t.Fatalf("expected tool call with usage: %+v", call)
	}
	// 读取已发事件与上游中断后的用量补全并发执行，-race 可捕获原地修改。
	go func() { _ = writer.CloseWithError(io.ErrUnexpectedEOF) }()
	before := *call.FrameUsage
	got := tailEvents(events)
	if !before.OutputTokensMissing || before.OutputTokens != 0 || *call.FrameUsage != before {
		t.Fatalf("frame usage changed: before = %+v, after = %+v", before, call.FrameUsage)
	}
	if len(got) != 2 || got[0].Kind != EventUsage || got[0].Usage.OutputTokens != 5 || got[0].Usage.OutputTokensMissing || got[1].Kind != EventFinish || got[1].TrailingError == nil {
		t.Fatalf("completed events = %+v", got)
	}
}

func TestStreamTailTrailerReadAtTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer writer.Close()
		reads := 0
		ctx := ContextWithStreamActivityObserver(t.Context(), func(int) {
			reads++
			if reads == 2 {
				// 底层已经读到错误 trailer，让计时器在 Read 返回给解码器之前触发。
				time.Sleep(streamTailTimeout + time.Millisecond)
			}
		})
		events, rpc := tailGenerate(t, ctx, func() io.ReadCloser { return reader })
		for _, chunk := range []string{`[[[[[[[[null,"answer"]],"model"],1]],null,[2,1,3]]`, `],[13,"internal"]]`} {
			if _, err := io.WriteString(writer, chunk); err != nil {
				t.Fatal(err)
			}
		}
		got := tailEvents(events)
		var rpcErr *RPCError
		if len(rpc.requests) != 1 || len(got) != 2 || got[0].Text != "answer" || got[1].Kind != EventError || !errors.As(got[1].Err, &rpcErr) {
			t.Fatalf("calls = %d, events = %+v", len(rpc.requests), got)
		}
	})
}

func TestStreamTailReplyToolContinuation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chunks := []string{"first", "second", "last"}
		round := 0
		client, rpc := tailClient(func() io.ReadCloser {
			if round >= len(chunks) {
				return io.NopCloser(strings.NewReader(""))
			}
			args := encodeWireStruct(map[string]any{"content": chunks[round], "more": round+1 < len(chunks)})
			round++
			data, _ := json.Marshal(args)
			body := `[[[[[[[[null,null,null,null,null,null,null,null,null,null,["final",` + string(data) + `]]],"model"],1]],null,[3,1,4]]`
			reader, writer := io.Pipe()
			go func() { _, _ = io.WriteString(writer, body) }() // 每轮完成后均阻塞至受控超时。
			return reader
		})
		start := time.Now()
		events, err := client.Generate(t.Context(), GenerateRequest{
			Model: "m", AccountID: "a", ReplyTool: true,
			Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "hello"}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		got := tailEvents(events)
		if len(rpc.requests) != 3 || len(got) != 5 || time.Since(start) != 3*streamTailTimeout {
			t.Fatalf("calls = %d, elapsed = %v, events = %+v", len(rpc.requests), time.Since(start), got)
		}
		if got[0].Text+got[1].Text+got[2].Text != strings.Join(chunks, "\n\n") || got[3].Kind != EventUsage || got[3].Usage.OutputTokens != 3 || got[4].FinishReason != "stop" || got[4].TrailingError != nil {
			t.Fatalf("reply tool events = %+v", got)
		}
	})
}

func TestStreamTailPlaygroundRestoreBeforeFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer writer.Close()
		client, _ := tailClient(func() io.ReadCloser { return reader })
		ctx, cancel := context.WithCancel(ContextWithAPIKey(t.Context(), "key"))
		defer cancel()
		request := GenerateRequest{
			Model: "m", AccountID: "a", restoreModelTurns: true,
			Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "hello"}}}},
		}
		events, err := client.Generate(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		// 正文和用量恰好填满通道，将生产者阻塞在发送终态的位置。
		count := cap(events) - 1
		parts := strings.Repeat(`[null,"x"],`, count-1) + `[null,"x"]`
		if _, err := io.WriteString(writer, `[[[[[[[`+parts+`],"model"],1]],null,[2,1,3],null,null,null,null,"token"]]]`); err != nil {
			t.Fatal(err)
		}
		_ = writer.Close()
		synctest.Wait()
		contents := append(request.Contents, Content{Role: RoleAssistant, Parts: []Part{{Text: strings.Repeat("x", count)}}})
		_, token, _ := client.turns.restore("key", contents)
		if token != "token" {
			t.Fatalf("before finish delivery: token = %q", token)
		}
		for event := range events {
			if event.Kind == EventFinish {
				cancel()
				_, token, _ = client.turns.restore("key", contents)
				if token != "token" {
					t.Fatalf("immediately after finish: token = %q", token)
				}
				return
			}
		}
		t.Fatal("missing finish")
	})
}

func TestStreamTailRegenerationBeforeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer writer.Close()
		client, rpc := tailClient(func() io.ReadCloser { return reader })
		original := rpc.doFunc
		rpc.doFunc = func(ctx context.Context, req RPCRequest) (*RPCResponse, error) {
			switch len(rpc.requests) {
			case 1:
				return taskJSONProtoResponse(http.StatusOK, `[[[[[null,10]]]]]`), nil
			case 2:
				return nil, errors.New(BrowserNetworkError)
			case 3:
				return original(ctx, req)
			default:
				return nil, errors.New("unexpected regeneration")
			}
		}
		state := &GenerationState{}
		ctx := ContextWithGenerationState(t.Context(), state, Tools{})
		var switches int
		ctx = ContextWithRegenerationAccounts(ctx, func(_ context.Context, err error, delivered bool) (context.Context, error) {
			switches++
			if delivered || !connectionLost(err) {
				t.Errorf("delivered = %v, err = %v", delivered, err)
			}
			return nil, ErrNoEligibleAccount
		})
		events, err := client.Generate(ctx, GenerateRequest{Model: "m", AccountID: "a", Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "hello"}}}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, `[[[[[null,10]],null,[2,0,2]]`); err != nil {
			t.Fatal(err)
		}
		got := tailEvents(events)
		var abnormal *AbnormalFinishError
		if len(got) != 1 || !errors.As(got[0].Err, &abnormal) || len(rpc.requests) != 3 || switches != 1 || state.regenerated.Load() != 2 {
			t.Fatalf("calls = %d, switches = %d, regenerated = %d, events = %+v", len(rpc.requests), switches, state.regenerated.Load(), got)
		}
	})
}

func TestStreamTailUnaryNoReplay(t *testing.T) {
	for _, tc := range []struct {
		name, part string
		mcp        bool
	}{
		{"text", `[null,"answer"]`, false},
		{"hidden MCP", `[` + strings.Repeat(`null,`, 25) + `[1,"write",null,"id"]]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `[[[[[[[` + tc.part + `],"model"],1]],null,[2,1,3]]],[13,"internal"]]`
			client, rpc := tailClient(func() io.ReadCloser { return io.NopCloser(strings.NewReader(body)) })
			request := GenerateRequest{Model: "m", AccountID: "a", Unary: true, Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "hello"}}}}}
			if tc.mcp {
				request.Tools.MCPServers = []MCPServer{{Name: "tools", URL: "https://mcp.example/mcp"}}
			}
			state := &GenerationState{}
			ctx := ContextWithGenerationState(t.Context(), state, request.Tools)
			observed := 0
			ctx = ContextWithUpstreamEventObserver(ctx, func() { observed++ })
			events, err := client.Generate(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			got := tailEvents(events)
			if len(rpc.requests) != 1 || state.regenerated.Load() != 0 || observed != 1 || Unrepeatable(ctx) != tc.mcp {
				t.Fatalf("calls = %d, regenerated = %d, observed = %d, unrepeatable = %v, events = %+v", len(rpc.requests), state.regenerated.Load(), observed, Unrepeatable(ctx), got)
			}
			var unresent *UnresentError
			var rpcErr *RPCError
			if tc.mcp {
				if len(got) != 1 || !errors.As(got[0].Err, &unresent) {
					t.Fatalf("MCP events = %+v", got)
				}
			} else if len(got) != 2 || got[0].Text != "answer" || !errors.As(got[1].Err, &rpcErr) {
				t.Fatalf("text events = %+v", got)
			}
		})
	}
}

func TestStreamTailInteractionRetryDiscardsBufferedEvents(t *testing.T) {
	var observed, reasoning int
	ctx := ContextWithUpstreamEventObserver(t.Context(), func() { observed++ })
	ctx = ContextWithStreamProgressObserver(ctx, func(event Event) {
		if event.Kind == EventReasoning && event.Text == "" {
			reasoning++
		}
	})
	attempts := 0
	read := func(emit func(Event) error) error {
		attempts++
		if attempts == 1 {
			for _, event := range []Event{
				{Kind: EventReasoning, Thought: true, Text: "discard", ThoughtSignature: "sig"},
				{Kind: EventUsage, Usage: &Usage{TotalTokens: 9}},
				{Kind: EventFinish, FinishReason: "stop"},
			} {
				if err := emit(event); err != nil {
					return err
				}
			}
			return &RPCError{StatusCode: http.StatusInternalServerError}
		}
		return DecodeInteractionStream("CreateInteractionStream", strings.NewReader(taskSuccessStream("answer")), emit)
	}
	again := func(err error, delivered bool) (bool, error) {
		if delivered || !upstreamFailed(err) || attempts != 1 {
			t.Errorf("delivered = %v, attempt = %d, err = %v", delivered, attempts, err)
			return false, err
		}
		return true, nil
	}
	events, err := (&Client{}).interactionEvents(ctx, GenerateRequest{Unary: true}, modelEntry{}, read, again, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	got := tailEvents(events)
	if attempts != 2 || observed != 5 || reasoning != 1 || len(got) != 2 || got[0].Text != "answer" || got[1].Kind != EventFinish {
		t.Fatalf("attempts = %d, observed = %d, reasoning = %d, events = %+v", attempts, observed, reasoning, got)
	}
}

func TestStreamTailRealErrorsStillRegenerate(t *testing.T) {
	for _, first := range []string{`[[[[[null,10]]]]]`, `[[[[[null,1]]]],[13,"internal"]]`} {
		body := first
		events, rpc := tailGenerate(t, t.Context(), func() io.ReadCloser {
			r := strings.NewReader(body)
			body = `[[[[[null,1]],null,[2,0,2]]]]`
			return io.NopCloser(r)
		})
		got := tailEvents(events)
		if len(rpc.requests) != 2 || len(got) != 2 || got[1].Kind != EventFinish || got[1].FinishReason != "stop" {
			t.Fatalf("first = %q, calls = %d, events = %+v", first, len(rpc.requests), got)
		}
	}
}
