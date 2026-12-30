package api

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// replayUpstream 是按顺序记下客户端消息的上游会话，onText 不为空时在文本送达后、SendText 返回前调用
type replayUpstream struct {
	liveUpstream
	events chan aistudio.BidiEvent
	system string
	inputs []string
	onText func()
}

func (u *replayUpstream) Events() <-chan aistudio.BidiEvent { return u.events }

func (u *replayUpstream) Close() error { return nil }

func (u *replayUpstream) SendText(_ context.Context, text string) error {
	u.inputs = append(u.inputs, "text:"+text)
	if u.onText != nil {
		u.onText()
	}
	return nil
}

func (u *replayUpstream) SendMedia(_ context.Context, mimeType string, data []byte) error {
	u.inputs = append(u.inputs, mimeType+":"+string(data))
	return nil
}

func (u *replayUpstream) SendClientContent(_ context.Context, turns []aistudio.BidiTurn, _ bool) error {
	u.inputs = append(u.inputs, "content:"+turns[0].Parts[0].Text)
	return nil
}

func (u *replayUpstream) SendToolResponses(_ context.Context, results []aistudio.FunctionResult) error {
	for _, result := range results {
		u.inputs = append(u.inputs, "result:"+result.ID+string(result.Content))
	}
	return nil
}

// TestLiveRelayReplaysUnansweredInput 上游丢失会话后，新会话的系统指令只含模型已经回答的对话，模型还没有回答的输入按原顺序各重发一次
func TestLiveRelayReplaysUnansweredInput(t *testing.T) {
	// model 返回模型的一段转写，文本的首字母作片段 ID：同一次回答的片段 ID 相同
	model := func(text string) aistudio.BidiEvent {
		return aistudio.BidiEvent{Kind: aistudio.BidiEventOutputTranscription, Transcription: &aistudio.BidiTranscription{Text: text, SegmentID: text[:1]}}
	}
	user := func(text string) aistudio.BidiEvent {
		return aistudio.BidiEvent{Kind: aistudio.BidiEventInputTranscription, Transcription: &aistudio.BidiTranscription{Text: text, Finished: true}}
	}
	silence := aistudio.BidiEvent{Kind: aistudio.BidiEventMedia, Media: aistudio.NewBlob("audio/pcm;rate=24000", make([]byte, 960))}
	done := aistudio.BidiEvent{Kind: aistudio.BidiEventTurnComplete}
	call := func(id string, city string) aistudio.BidiEvent {
		return aistudio.BidiEvent{Kind: aistudio.BidiEventToolCall, ToolCall: &aistudio.FunctionCall{ID: id, Name: "weather", Arguments: []byte(`{"city":"` + city + `"}`)}}
	}
	result := func(id string) []aistudio.FunctionResult {
		return []aistudio.FunctionResult{{ID: id, Name: "weather", Content: []byte(`17`)}}
	}
	called := `User: A
Function call: weather({"city":"Tokyo"})`
	type step any
	type answerBeforeACK []aistudio.BidiEvent
	for _, test := range []struct {
		name    string
		steps   []step
		history string
		inputs  []string
	}{
		{"全双工模型的静音不算回答", []step{silence, []byte("a"), user("A"), silence}, "", []string{"audio/pcm:a"}},
		{"全双工模型回答后的静音", []step{silence, []byte("a"), user("A"), silence, model("a"), silence}, "User: A\nModel: a", nil},
		{"已回答的输入不重发", []step{"A", model("a"), done}, "User: A\nModel: a", nil},
		{"回答期间的新问题", []step{"A", model("a1"), "B", model("a2")}, "User: A\nModel: a1\nModel: a2", []string{"text:B"}},
		{"新问题打断回答并在同一轮得到回答", []step{"A", model("a1"), "B", model("a2"), model("b"), done}, "User: A\nModel: a1\nUser: B\nModel: a2b", nil},
		{"回答结束后还没有回答的新问题", []step{"A", model("a1"), "B", model("a2"), done}, "User: A\nModel: a1\nModel: a2", []string{"text:B"}},
		{"回答先于发送确认到达", []step{answerBeforeACK{model("a"), done}, "A"}, "User: A\nModel: a", nil},
		{"说到一半", []step{"A", model("a"), done, []byte("b1"), user("B"), []byte("b2")}, "User: A\nModel: a", []string{"audio/pcm:b1", "audio/pcm:b2"}},
		{"说话打断回答并在同一轮得到回答", []step{"A", model("a"), []byte("b1"), user("B"), model("b"), done, []byte("c1")}, "User: A\nModel: a\nUser: B\nModel: b", []string{"audio/pcm:c1"}},
		{"函数结果还没有交回", []step{"A", call("1", "Tokyo"), call("2", "Paris")}, called + `
Function call: weather({"city":"Paris"})`, nil},
		{"函数结果还没有得到回答", []step{"A", call("1", "Tokyo"), result("1")}, called, []string{`result:1{"arguments":{"city":"Tokyo"},"result":17}`}},
		{"函数结果已得到回答", []step{"A", call("1", "Tokyo"), result("1"), model("a")}, called + "\nModel: a", nil},
		{"对话轮", []step{[]aistudio.BidiTurn{{Role: "user", Parts: []aistudio.Part{{Text: "A"}}}}}, "", []string{"content:A"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var sessions []*replayUpstream
				open := func(_ context.Context, request aistudio.BidiRequest) (liveUpstream, error) {
					sessions = append(sessions, &replayUpstream{events: make(chan aistudio.BidiEvent), system: request.SystemInstruction})
					return sessions[len(sessions)-1], nil
				}
				relay, err := newLiveRelay(t.Context(), open, aistudio.BidiRequest{Model: "gemini-live-1"}, nil, false, true)
				if err != nil {
					t.Fatal(err)
				}
				defer relay.Close()
				go func() {
					for range relay.Events() {
					}
				}()
				emit := func(events ...aistudio.BidiEvent) {
					for _, event := range events {
						sessions[0].events <- event
						synctest.Wait()
					}
				}
				for _, value := range test.steps {
					switch value := value.(type) {
					case aistudio.BidiEvent:
						emit(value)
					case answerBeforeACK:
						sessions[0].onText = func() { emit(value...) }
					case string:
						err = relay.SendText(t.Context(), value)
					case []byte:
						err = relay.SendMedia(t.Context(), "audio/pcm", value)
					case []aistudio.FunctionResult:
						err = relay.SendToolResponses(t.Context(), value)
					case []aistudio.BidiTurn:
						err = relay.SendClientContent(t.Context(), value, true)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				// 会话丢失两次，第二次时新会话上重发的输入仍没有回答
				for lost := range 2 {
					sessions[lost].events <- aistudio.BidiEvent{Kind: aistudio.BidiEventError, Err: aistudio.ErrBidiSessionLost}
					synctest.Wait()
					next := sessions[lost+1]
					if history := strings.TrimPrefix(strings.TrimPrefix(next.system, liveHistoryPrefix), "\n"); history != test.history || !slices.Equal(next.inputs, test.inputs) {
						t.Fatalf("第 %d 次丢失后，新会话的对话 = %q，重发 = %q；期望 %q，%q", lost+1, history, next.inputs, test.history, test.inputs)
					}
				}
			})
		})
	}
}

// TestLiveRelayReplaysRecentAudio 会话丢失后重发实时音频中最近 30 秒内发来的部分
func TestLiveRelayReplaysRecentAudio(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sessions []*replayUpstream
		open := func(context.Context, aistudio.BidiRequest) (liveUpstream, error) {
			sessions = append(sessions, &replayUpstream{events: make(chan aistudio.BidiEvent)})
			return sessions[len(sessions)-1], nil
		}
		relay, err := newLiveRelay(t.Context(), open, aistudio.BidiRequest{Model: "gemini-live-1"}, nil, false, true)
		if err != nil {
			t.Fatal(err)
		}
		defer relay.Close()
		for second := range 40 {
			if second > 0 {
				time.Sleep(time.Second)
			}
			if err := relay.SendMedia(t.Context(), "audio/pcm", []byte{byte(second)}); err != nil {
				t.Fatal(err)
			}
		}
		sessions[0].events <- aistudio.BidiEvent{Kind: aistudio.BidiEventError, Err: aistudio.ErrBidiSessionLost}
		synctest.Wait()
		if got := sessions[1].inputs; len(got) != 31 || got[0] != "audio/pcm:\x09" || got[30] != "audio/pcm:\x27" {
			t.Fatalf("重发 %d 段：%q", len(got), got)
		}
	})
}

// TestLiveRelayDescribesEarlierCalls 重建后交回的函数结果附上调用参数，新会话的模型据此知道结果属于哪一次调用；同一会话里的调用原样发送
func TestLiveRelayDescribesEarlierCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var sessions []*replayUpstream
		open := func(context.Context, aistudio.BidiRequest) (liveUpstream, error) {
			sessions = append(sessions, &replayUpstream{events: make(chan aistudio.BidiEvent)})
			return sessions[len(sessions)-1], nil
		}
		relay, err := newLiveRelay(t.Context(), open, aistudio.BidiRequest{Model: "gemini-live-1"}, nil, false, true)
		if err != nil {
			t.Fatal(err)
		}
		defer relay.Close()
		call := func(session int, id string, city string) {
			sessions[session].events <- aistudio.BidiEvent{Kind: aistudio.BidiEventToolCall, ToolCall: &aistudio.FunctionCall{ID: id, Name: "weather", Arguments: []byte(`{"city":"` + city + `"}`)}}
			synctest.Wait()
		}
		call(0, "1", "Tokyo")
		call(0, "2", "Paris")
		sessions[0].events <- aistudio.BidiEvent{Kind: aistudio.BidiEventError, Err: aistudio.ErrBidiSessionLost}
		synctest.Wait()
		call(1, "3", "Rome")
		for _, id := range []string{"2", "1", "3"} {
			if err := relay.SendToolResponses(t.Context(), []aistudio.FunctionResult{{ID: id, Name: "weather", Content: []byte(id)}}); err != nil {
				t.Fatal(err)
			}
		}
		want := []string{`result:2{"arguments":{"city":"Paris"},"result":2}`, `result:1{"arguments":{"city":"Tokyo"},"result":1}`, "result:33"}
		if got := sessions[1].inputs; !slices.Equal(got, want) {
			t.Fatalf("新会话收到 %q，期望 %q", got, want)
		}
	})
}
