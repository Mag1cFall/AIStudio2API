package api

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// liveUpstream 是标准 Live、/v1/live 与 Live Interactions 发送客户端消息与读取事件所用的上游会话
type liveUpstream interface {
	SendText(context.Context, string) error
	SendMedia(context.Context, string, []byte) error
	SendMediaEnd(context.Context) error
	SendActivityStart(context.Context) error
	SendActivityEnd(context.Context) error
	SendToolResponses(context.Context, []aistudio.FunctionResult) error
	SendClientContent(context.Context, []aistudio.BidiTurn, bool) error
	SendContextUpdate(context.Context, aistudio.BidiContextUpdate) error
	SendMusicPrompts(context.Context, []aistudio.WeightedPrompt) error
	SendMusicConfig(context.Context, json.RawMessage) error
	SendPlaybackControl(context.Context, string) error
	Events() <-chan aistudio.BidiEvent
	Close() error
}

// liveHistoryPrefix 引出写进系统指令的已有对话
const liveHistoryPrefix = "Earlier conversation in this session, provided as context only; do not reply to it:"

// liveTurn 是会话中一轮的说话方与文本，speaker 为 User 或 Model
type liveTurn struct {
	speaker string
	text    string
}

// liveRelay 是 Interactions Live 模型的会话中转：会话中更新系统指令或工具时以新设置重建上游会话，已有对话写进新会话的系统指令
// 上游网页通道的系统指令与工具只在建连时设置；转写与文本输入按顺序记为对话
// 约束：Send 系列方法只由发送客户端消息的协程调用；turns 由 mu 保护，嵌入的当前会话由发送协程改写，改写与 Close 读取由 mu 保护
type liveRelay struct {
	liveUpstream
	open    func(context.Context, aistudio.BidiRequest) (liveUpstream, error)
	request aistudio.BidiRequest
	events  chan aistudio.BidiEvent
	swap    chan liveUpstream
	closed  chan struct{}
	once    sync.Once
	mu      sync.Mutex
	turns   []liveTurn
	// saveTo 在每轮结束时保存对话，重新连接或以 handle 恢复时写进新会话；handle 为 true 时同时发出以它的 ID 为 handle 的会话恢复更新
	saveTo *liveInteraction
	handle bool
}

// newLiveRelay 以 saveTo 保存的对话为已有对话打开上游会话，saveTo 与 handle 的含义见 liveRelay
func newLiveRelay(ctx context.Context, open func(context.Context, aistudio.BidiRequest) (liveUpstream, error), request aistudio.BidiRequest, saveTo *liveInteraction, handle bool) (*liveRelay, error) {
	relay := &liveRelay{open: open, request: request, saveTo: saveTo, handle: handle}
	if saveTo != nil {
		saveTo.mu.Lock()
		relay.turns = slices.Clone(saveTo.turns)
		saveTo.mu.Unlock()
	}
	upstream, err := open(ctx, relay.seeded(request))
	if err != nil {
		return nil, err
	}
	relay.start(upstream)
	return relay, nil
}

// wrapLiveRelay 让已按 request 打开的 Interactions Live 会话支持会话中更新，saveTo 由 newSaveTo 在需要时创建；其他会话原样返回
func wrapLiveRelay(service aistudio.BidiService, request aistudio.BidiRequest, session *aistudio.BidiSession, newSaveTo func() *liveInteraction) liveUpstream {
	if !session.Interaction() {
		return session
	}
	relay := &liveRelay{open: openLiveUpstream(service), request: request}
	if newSaveTo != nil {
		relay.saveTo, relay.handle = newSaveTo(), true
	}
	relay.start(session)
	return relay
}

// openLiveUpstream 返回以 service 打开上游会话的函数
func openLiveUpstream(service aistudio.BidiService) func(context.Context, aistudio.BidiRequest) (liveUpstream, error) {
	return func(ctx context.Context, request aistudio.BidiRequest) (liveUpstream, error) {
		return service.OpenBidi(ctx, request)
	}
}

// start 以 upstream 为当前会话开始转发事件
func (r *liveRelay) start(upstream liveUpstream) {
	r.events, r.swap, r.closed = make(chan aistudio.BidiEvent, 16), make(chan liveUpstream), make(chan struct{})
	r.liveUpstream = upstream
	go r.forward(upstream)
}

// seeded 返回把已有对话写进系统指令后的会话请求
func (r *liveRelay) seeded(request aistudio.BidiRequest) aistudio.BidiRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.turns) == 0 {
		return request
	}
	lines := []string{liveHistoryPrefix}
	for _, turn := range r.turns {
		lines = append(lines, turn.speaker+": "+turn.text)
	}
	request.SystemInstruction = strings.TrimSpace(request.SystemInstruction + "\n\n" + strings.Join(lines, "\n"))
	return request
}

// record 把一段转写或一条文本输入记进对话；fragment 为 true 的转写片段与上一轮说话方相同时接在后面
func (r *liveRelay) record(speaker string, text string, fragment bool) {
	if strings.TrimSpace(text) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if last := len(r.turns) - 1; fragment && last >= 0 && r.turns[last].speaker == speaker {
		r.turns[last].text += text
		return
	}
	r.turns = append(r.turns, liveTurn{speaker: speaker, text: strings.TrimLeft(text, " ")})
}

// Turns 返回已记下的对话
func (r *liveRelay) Turns() []liveTurn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.turns)
}

// forward 把当前上游会话的事件转发到 events；从 swap 收到 nil 时暂停读取，收到新会话后改读新会话，不转发新会话的 setup complete，当前会话结束时关闭 events
func (r *liveRelay) forward(current liveUpstream) {
	defer close(r.events)
	source := current.Events()
	rebuilt := false
	for {
		select {
		case next := <-r.swap:
			source, rebuilt = nil, false
			if next != nil {
				source, rebuilt = next.Events(), true
			}
			continue
		case event, ok := <-source:
			if !ok {
				return
			}
			if rebuilt && event.Kind == aistudio.BidiEventSetupComplete {
				rebuilt = false
				continue
			}
			if event.Transcription != nil {
				switch event.Kind {
				case aistudio.BidiEventInputTranscription:
					r.record("User", event.Transcription.Text, true)
				case aistudio.BidiEventOutputTranscription:
					r.record("Model", event.Transcription.Text, true)
				}
			}
			if !r.send(event) {
				return
			}
			if event.Kind == aistudio.BidiEventTurnComplete && r.saveTo != nil {
				turns := r.Turns()
				r.saveTo.mu.Lock()
				r.saveTo.turns = turns
				r.saveTo.mu.Unlock()
				if r.handle && !r.send(aistudio.BidiEvent{Kind: aistudio.BidiEventSessionResumption, SessionToken: r.saveTo.id, Resumable: true}) {
					return
				}
			}
		case <-r.closed:
			return
		}
	}
}

// send 把事件交给 events，中转关闭时返回 false
func (r *liveRelay) send(event aistudio.BidiEvent) bool {
	select {
	case r.events <- event:
		return true
	case <-r.closed:
		return false
	}
}

// Events 返回跨重建连续的会话事件
func (r *liveRelay) Events() <-chan aistudio.BidiEvent {
	return r.events
}

// Close 关闭当前上游会话
func (r *liveRelay) Close() error {
	r.once.Do(func() { close(r.closed) })
	r.mu.Lock()
	current := r.liveUpstream
	r.mu.Unlock()
	return current.Close()
}

// SendText 发送文本输入并记进对话
func (r *liveRelay) SendText(ctx context.Context, text string) error {
	r.record("User", text, false)
	return r.liveUpstream.SendText(ctx, text)
}

// SendClientContent 发送对话轮并把其中的文本记进对话
func (r *liveRelay) SendClientContent(ctx context.Context, turns []aistudio.BidiTurn, turnComplete bool) error {
	for _, turn := range turns {
		speaker := "User"
		if turn.Role == "model" {
			speaker = "Model"
		}
		for _, part := range turn.Parts {
			r.record(speaker, part.Text, false)
		}
	}
	return r.liveUpstream.SendClientContent(ctx, turns, turnComplete)
}

// SendContextUpdate 以更新后的系统指令或工具与已有对话重建上游会话：先关闭原会话让出账户的并发名额，再打开新会话；设置没有变化时不重建
// 新会话的设置写回 saveTo，重新连接时沿用
func (r *liveRelay) SendContextUpdate(ctx context.Context, update aistudio.BidiContextUpdate) error {
	next := r.request
	if update.SystemInstruction != nil {
		next.SystemInstruction = *update.SystemInstruction
	}
	if update.UpdateTools {
		next.Tools, next.GoogleSearch = update.Tools, update.GoogleSearch
	}
	if reflect.DeepEqual(next, r.request) {
		return nil
	}
	select {
	case r.swap <- nil:
	case <-r.closed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	r.mu.Lock()
	previous := r.liveUpstream
	r.mu.Unlock()
	_ = previous.Close()
	upstream, err := r.open(ctx, r.seeded(next))
	if err != nil {
		return err
	}
	r.mu.Lock()
	select {
	case <-r.closed:
		r.mu.Unlock()
		return upstream.Close()
	default:
	}
	r.request, r.liveUpstream = next, upstream
	r.mu.Unlock()
	if r.saveTo != nil {
		r.saveTo.mu.Lock()
		r.saveTo.request.SystemInstruction, r.saveTo.request.Tools, r.saveTo.request.GoogleSearch = next.SystemInstruction, next.Tools, next.GoogleSearch
		r.saveTo.mu.Unlock()
	}
	select {
	case r.swap <- upstream:
	case <-r.closed:
	}
	return nil
}
