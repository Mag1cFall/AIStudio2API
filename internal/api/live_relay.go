package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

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

// liveTurn 是会话中一轮的说话方与文本，speaker 为 User、Model 或 Function call
type liveTurn struct {
	speaker string
	text    string
}

// liveReplayWindow 是会话丢失后重发的实时音频从客户端发来起保留的时长
const liveReplayWindow = 30 * time.Second

// liveInput 是一次发给上游的输入，kind 为 audio、image、activity_start 或 activity_end，其他输入为空；turns 是它写进对话的文本
// at 是客户端发来的时刻；from、to 与 activityBefore 在登记时写入：它的文本在 liveRelay.turns 中的起止位置、登记前的 activityOpen
type liveInput struct {
	kind           string
	turns          []liveTurn
	send           func(context.Context, liveUpstream) error
	at             time.Time
	from, to       int
	activityBefore bool
}

// liveRelay 是 Interactions Live 模型的会话中转：会话中更新系统指令或工具、或客户端要求上下文压缩且上游到达时长上限或丢失会话时，以新设置与已有对话重建上游会话
// 上游网页通道的系统指令与工具只在建连时设置；转写、文本输入与函数调用按顺序记为对话
// 约束：Send 系列方法只由发送客户端消息的协程调用；全部状态字段（liveUpstream、request、turns、activityOpen、unanswered、answering、segment、calls、earlierCalls、gen、sending、ending、rebuilding、rebuildErr、closing、notify）都由 mu 保护，且持有 mu 时不执行网络 I/O 或阻塞 channel 操作
// 会话切换、决定发往哪个会话、发送前登记输入与失败后撤销由 sending/ending/rebuilding 串行协调，重建期间的输入等新会话就绪后按顺序在新会话上发送
type liveRelay struct {
	// ctx 是客户端连接的 context，时长上限后的重建以它打开新会话
	ctx           context.Context
	open          func(context.Context, aistudio.BidiRequest) (liveUpstream, error)
	events        chan aistudio.BidiEvent
	swap          chan liveSwap
	closed        chan struct{}
	forwardDone   chan struct{}
	once          sync.Once
	autoReconnect bool

	mu           sync.Mutex
	liveUpstream liveUpstream
	request      aistudio.BidiRequest
	turns        []liveTurn
	// activityOpen 表示客户端处于手动 activityStart 与 activityEnd 之间，重建后在新会话上恢复
	activityOpen bool
	// unanswered 是模型还没有回答的输入，只在 autoReconnect 时记录，上游丢失会话后按顺序在新会话上重发；实时音频保留最近 liveReplayWindow 内发来的，实时图像保留最近一张
	unanswered []*liveInput
	// answering 表示模型正在回答 unanswered 之前的输入，segment 是这次回答的转写片段 ID，每次回答的 ID 不同
	answering bool
	segment   string
	// calls 与 earlierCalls 是当前会话与此前各会话里模型发起的函数调用的参数，键为调用 ID
	calls, earlierCalls map[string]json.RawMessage
	// gen 在每次重建成功替换 liveUpstream 时递增
	gen uint64
	// sending 为 true 表示一次发送或会话重建正在独占当前会话
	sending bool
	// ending 为 true 表示当前会话已收到时长上限 goAway(0s)，等待重建替换为新会话
	ending bool
	// rebuilding 为 true 表示正在关闭旧会话并打开新会话
	rebuilding bool
	// rebuildErr 记录不可恢复的重建失败原因，供等待切换结果的发送方直接返回
	rebuildErr error
	// closing 为 true 表示中转已开始关闭
	closing bool
	// notify 在上述状态变化时关闭并替换，用于唤醒等待发送或切换结果的协程
	notify chan struct{}

	// saveTo 在每轮结束时保存对话，重新连接或以 handle 恢复时写进新会话；handle 为 true 时同时发出以它的 ID 为 handle 的会话恢复更新
	saveTo *liveInteraction
	handle bool
}

// liveSwap 是会话中更新交给转发协程的切换：next 与 err 都为空表示暂停读取原会话，next 为新会话，err 为重建失败的原因
type liveSwap struct {
	next liveUpstream
	err  error
}

// newLiveRelay 以 saveTo 保存的对话为已有对话打开上游会话，saveTo 与 handle 的含义见 liveRelay，autoReconnect 为 true（客户端要求上下文压缩）时在上游到达时长上限或丢失会话后重建上游会话
func newLiveRelay(ctx context.Context, open func(context.Context, aistudio.BidiRequest) (liveUpstream, error), request aistudio.BidiRequest, saveTo *liveInteraction, handle bool, autoReconnect bool) (*liveRelay, error) {
	relay := &liveRelay{ctx: ctx, open: open, request: request, saveTo: saveTo, handle: handle, autoReconnect: autoReconnect}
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

// wrapLiveRelay 让已按 request 打开的 Interactions Live 会话支持会话中更新与时长上限后的重建，saveTo 由 newSaveTo 在需要时创建；其他会话原样返回
func wrapLiveRelay(ctx context.Context, service aistudio.BidiService, request aistudio.BidiRequest, session *aistudio.BidiSession, newSaveTo func() *liveInteraction, autoReconnect bool) liveUpstream {
	if !session.Interaction() {
		return session
	}
	relay := &liveRelay{ctx: ctx, open: openLiveUpstream(service), request: request, autoReconnect: autoReconnect}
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
	r.events = make(chan aistudio.BidiEvent, 16)
	r.swap = make(chan liveSwap)
	r.closed = make(chan struct{})
	r.forwardDone = make(chan struct{})
	r.notify = make(chan struct{})
	r.liveUpstream = upstream
	r.calls, r.earlierCalls = make(map[string]json.RawMessage), make(map[string]json.RawMessage)
	go r.forward(upstream)
}

// notifyLocked 唤醒所有等待中转状态变化的协程，调用方须持有 mu
func (r *liveRelay) notifyLocked() {
	close(r.notify)
	r.notify = make(chan struct{})
}

// seeded 返回把已有对话写进系统指令后的会话请求
func (r *liveRelay) seeded(request aistudio.BidiRequest) aistudio.BidiRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return seedTurns(request, r.turns)
}

// seedTurns 把对话写进系统指令
func seedTurns(request aistudio.BidiRequest, turns []liveTurn) aistudio.BidiRequest {
	if len(turns) == 0 {
		return request
	}
	lines := []string{liveHistoryPrefix}
	for _, turn := range turns {
		lines = append(lines, turn.speaker+": "+turn.text)
	}
	request.SystemInstruction = strings.TrimSpace(request.SystemInstruction + "\n\n" + strings.Join(lines, "\n"))
	return request
}

// record 把一段转写或一条文本输入记进对话；fragment 为 true 的转写片段与上一轮说话方相同时接在后面
func (r *liveRelay) record(speaker string, text string, fragment bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recordLocked(speaker, text, fragment)
}

// recordLocked 在持有 mu 时把一段转写或一条文本输入记进对话
func (r *liveRelay) recordLocked(speaker string, text string, fragment bool) {
	if strings.TrimSpace(text) == "" {
		return
	}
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

// registerLocked 在发送前登记一次输入：文本记进对话，更新 activityOpen，并记为模型还没有回答；调用方须持有 mu
func (r *liveRelay) registerLocked(input *liveInput) {
	input.from, input.activityBefore = len(r.turns), r.activityOpen
	for _, turn := range input.turns {
		r.recordLocked(turn.speaker, turn.text, false)
	}
	input.to = len(r.turns)
	switch input.kind {
	case "activity_start":
		r.activityOpen = true
	case "activity_end":
		r.activityOpen = false
	}
	if !r.autoReconnect {
		return
	}
	r.unanswered = slices.DeleteFunc(r.unanswered, func(kept *liveInput) bool {
		return kept.kind == "image" && input.kind == "image" || kept.kind == "audio" && input.at.Sub(kept.at) > liveReplayWindow
	})
	r.unanswered = append(r.unanswered, input)
}

// withdrawLocked 撤销发送失败的输入的登记，调用方须持有 mu
func (r *liveRelay) withdrawLocked(input *liveInput) {
	r.turns = slices.Delete(r.turns, input.from, input.to)
	r.activityOpen = input.activityBefore
	r.unanswered = slices.DeleteFunc(r.unanswered, func(kept *liveInput) bool { return kept == input })
}

// takeUnansweredLocked 取出模型还没有回答的输入，对话与 activityOpen 退回到它们之前，期间模型说的话保留；调用方须持有 mu
func (r *liveRelay) takeUnansweredLocked() []*liveInput {
	inputs := r.unanswered
	if len(inputs) == 0 {
		return nil
	}
	r.unanswered, r.activityOpen = nil, inputs[0].activityBefore
	from := inputs[0].from
	r.turns = append(r.turns[:from:from], slices.DeleteFunc(slices.Clone(r.turns[from:]), func(turn liveTurn) bool { return turn.speaker == "User" })...)
	return inputs
}

// follow 按上游事件更新哪些输入已得到回答：模型开始一次回答或发起函数调用时此前的输入都已处理，回答中途被新的输入打断时同一轮里接着开始下一次回答；函数调用记进对话
func (r *liveRelay) follow(event aistudio.BidiEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch kind := event.Kind; {
	case kind.InteractionAnswer():
		segment := r.segment
		if event.Transcription != nil {
			segment = event.Transcription.SegmentID
		}
		if !r.answering || r.segment != "" && segment != r.segment {
			r.unanswered = nil
		}
		r.answering, r.segment = true, segment
	case kind == aistudio.BidiEventToolCall:
		call := event.ToolCall
		r.recordLocked("Function call", fmt.Sprintf("%s(%s)", call.Name, call.Arguments), false)
		r.calls[call.ID] = call.Arguments
		r.answering, r.segment, r.unanswered = false, "", nil
	case kind == aistudio.BidiEventTurnComplete || kind == aistudio.BidiEventInterrupted:
		r.answering, r.segment = false, ""
	}
}

// rebuild 关闭当前会话让出账户的并发名额，以 next 与已有对话打开新会话并恢复手动活动状态；调用方须已置位 sending 与 rebuilding，返回时两者均已释放
// lost 表示上游丢失了会话：模型还没有回答的输入不写进对话，按顺序在新会话上重发
// 重建失败时记录 rebuildErr；中转已关闭时关闭新会话并返回 nil 会话
func (r *liveRelay) rebuild(ctx context.Context, next aistudio.BidiRequest, lost bool) (liveUpstream, error) {
	r.mu.Lock()
	var inputs []*liveInput
	if lost {
		inputs = r.takeUnansweredLocked()
	}
	old, activityOpen, seeded := r.liveUpstream, r.activityOpen, seedTurns(next, r.turns)
	for _, input := range inputs {
		r.registerLocked(input)
	}
	r.answering, r.segment = false, ""
	maps.Copy(r.earlierCalls, r.calls)
	clear(r.calls)
	r.mu.Unlock()
	_ = old.Close()
	upstream, err := r.open(ctx, seeded)
	if err == nil {
		if activityOpen {
			err = upstream.SendActivityStart(ctx)
		}
		for _, input := range inputs {
			if err == nil {
				err = input.send(ctx, upstream)
			}
		}
		if err != nil {
			_ = upstream.Close()
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.notifyLocked()
	r.sending, r.rebuilding = false, false
	if err != nil {
		r.rebuildErr = err
		return nil, err
	}
	if r.closing {
		_ = upstream.Close()
		return nil, nil
	}
	r.request, r.liveUpstream, r.ending = next, upstream, false
	r.gen++
	return upstream, nil
}

// handleGoAway 标记当前会话已到达时长上限或被上游丢失（lost），等待进行中的发送或会话中更新结束后重建会话；返回新会话事件通道与是否继续转发
func (r *liveRelay) handleGoAway(apply func(liveSwap) bool, lost bool) (<-chan aistudio.BidiEvent, bool, bool) {
	r.mu.Lock()
	r.ending = true
	r.notifyLocked()
	r.mu.Unlock()
	for {
		r.mu.Lock()
		if r.closing {
			r.mu.Unlock()
			return nil, false, false
		}
		if !r.sending && !r.rebuilding {
			r.sending, r.rebuilding = true, true
			request := r.request
			r.notifyLocked()
			r.mu.Unlock()
			next, err := r.rebuild(r.ctx, request, lost)
			if err == nil && next != nil && lost {
				slog.Warn("AI Studio 丢失了进行中的 Live 会话，已带着此前的对话重新建立", "model", request.Model)
			}
			if err != nil {
				r.send(aistudio.BidiEvent{Kind: aistudio.BidiEventError, Err: err})
				return nil, false, false
			}
			if next == nil {
				return nil, false, false
			}
			return next.Events(), true, true
		}
		ch := r.notify
		r.mu.Unlock()
		select {
		case change := <-r.swap:
			if !apply(change) {
				return nil, false, false
			}
			if change.next != nil {
				return change.next.Events(), true, true
			}
			// 收到会话中更新的暂停信号后，等待同一轮切换交来新会话或错误
			select {
			case change = <-r.swap:
				if !apply(change) || change.next == nil {
					return nil, false, false
				}
				return change.next.Events(), true, true
			case <-r.closed:
				return nil, false, false
			}
		case <-ch:
		case <-r.closed:
			return nil, false, false
		}
	}
}

// forward 把当前上游会话的事件转发到 events；从 swap 收到暂停时停止读取，收到新会话后改读新会话，不转发新会话的 setup complete；
// 启用 autoReconnect 且上游到达时长上限发来 goAway(0s) 或丢失会话时紧接着以已有对话重建上游会话；重建失败时以失败原因结束，当前会话结束时关闭 events
func (r *liveRelay) forward(current liveUpstream) {
	defer close(r.events)
	defer close(r.forwardDone)
	source := current.Events()
	rebuilt := false
	// apply 处理一次会话中更新的切换，返回 false 时结束转发
	apply := func(change liveSwap) bool {
		switch {
		case change.err != nil:
			r.send(aistudio.BidiEvent{Kind: aistudio.BidiEventError, Err: change.err})
			return false
		case change.next != nil:
			source, rebuilt = change.next.Events(), true
		default:
			source, rebuilt = nil, false
		}
		return true
	}
	for {
		select {
		case change := <-r.swap:
			if !apply(change) {
				return
			}
		case event, ok := <-source:
			if !ok {
				return
			}
			if rebuilt && event.Kind == aistudio.BidiEventSetupComplete {
				rebuilt = false
				continue
			}
			lost := errors.Is(event.Err, aistudio.ErrBidiSessionLost)
			if r.autoReconnect && (lost || event.Kind == aistudio.BidiEventGoAway && event.TimeLeft == "0s") {
				nextSource, nextRebuilt, keepGoing := r.handleGoAway(apply, lost)
				if !keepGoing {
					return
				}
				source, rebuilt = nextSource, nextRebuilt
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
			r.follow(event)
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

// Close 标记中转关闭、唤醒等待者并关闭当前上游会话
func (r *liveRelay) Close() error {
	r.mu.Lock()
	r.closing = true
	r.once.Do(func() { close(r.closed) })
	r.notifyLocked()
	upstream := r.liveUpstream
	r.mu.Unlock()
	return upstream.Close()
}

// acquireSend 等待当前会话空闲且未处于重建切换中，然后独占发送权并返回目标会话与代数
func (r *liveRelay) acquireSend(ctx context.Context) (liveUpstream, uint64, error) {
	for {
		r.mu.Lock()
		if r.closing {
			r.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			return nil, 0, context.Canceled
		}
		if r.rebuildErr != nil {
			err := r.rebuildErr
			r.mu.Unlock()
			return nil, 0, err
		}
		if !r.sending && !r.ending && !r.rebuilding {
			r.sending = true
			used, gen := r.liveUpstream, r.gen
			r.mu.Unlock()
			return used, gen, nil
		}
		ch := r.notify
		r.mu.Unlock()
		select {
		case <-ch:
		case <-r.forwardDone:
			r.mu.Lock()
			err := r.rebuildErr
			r.mu.Unlock()
			if err != nil {
				return nil, 0, err
			}
			return nil, 0, context.Canceled
		case <-r.closed:
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			return nil, 0, context.Canceled
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
}

// waitForNewSession 等待代数超过 gen 的新会话就绪，失败、关闭或转发退出时返回真实原因而不返回 nil
func (r *liveRelay) waitForNewSession(ctx context.Context, gen uint64, sendErr error) (bool, error) {
	for {
		r.mu.Lock()
		switch {
		case r.gen != gen:
			r.mu.Unlock()
			return true, nil
		case r.rebuildErr != nil:
			err := r.rebuildErr
			r.mu.Unlock()
			return false, err
		case r.closing:
			r.mu.Unlock()
			return false, sendErr
		}
		ch := r.notify
		r.mu.Unlock()
		select {
		case <-ch:
		case <-r.forwardDone:
			r.mu.Lock()
			rebuildErr := r.rebuildErr
			changed := r.gen != gen
			r.mu.Unlock()
			if rebuildErr != nil {
				return false, rebuildErr
			}
			if changed {
				return true, nil
			}
			return false, sendErr
		case <-r.closed:
			return false, sendErr
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// sendOnCurrent 串行执行取得目标会话、登记 input 与发送，发送失败时撤销登记，input 为空时只发送；上游的回答可能先于发送的 ACK 到达，因此先登记再发送；启用 autoReconnect 时，旧会话因到达时长上限或被上游丢失而发送失败后等待重建完成并在新会话上重发
func (r *liveRelay) sendOnCurrent(ctx context.Context, call func(context.Context, liveUpstream) error, input *liveInput) error {
	for {
		used, gen, err := r.acquireSend(ctx)
		if err != nil {
			return err
		}
		if input != nil {
			r.mu.Lock()
			r.registerLocked(input)
			r.mu.Unlock()
		}
		err = call(ctx, used)
		r.mu.Lock()
		if err == nil {
			r.sending = false
			r.notifyLocked()
			r.mu.Unlock()
			return nil
		}
		if input != nil {
			r.withdrawLocked(input)
		}
		waitRebuild := r.autoReconnect &&
			ctx.Err() == nil &&
			!errors.Is(err, aistudio.ErrInvalidArgument) &&
			!r.closing &&
			r.rebuildErr == nil &&
			((r.ending && r.gen == gen) || errors.Is(err, context.Canceled) || errors.Is(err, aistudio.ErrBidiSessionLost))
		r.sending = false
		r.notifyLocked()
		r.mu.Unlock()
		if !waitRebuild {
			return err
		}
		retry, waitErr := r.waitForNewSession(ctx, gen, err)
		if !retry {
			return waitErr
		}
	}
}

// sendInput 发送一次需要模型回答的输入
func (r *liveRelay) sendInput(ctx context.Context, input liveInput) error {
	input.at = time.Now()
	return r.sendOnCurrent(ctx, input.send, &input)
}

// SendText 发送文本输入并记进对话
func (r *liveRelay) SendText(ctx context.Context, text string) error {
	return r.sendInput(ctx, liveInput{
		turns: []liveTurn{{speaker: "User", text: text}},
		send:  func(ctx context.Context, u liveUpstream) error { return u.SendText(ctx, text) },
	})
}

// SendMedia 发送实时音频或图像输入
func (r *liveRelay) SendMedia(ctx context.Context, mimeType string, data []byte) error {
	kind, _, _ := strings.Cut(strings.TrimSpace(mimeType), "/")
	return r.sendInput(ctx, liveInput{kind: kind, send: func(ctx context.Context, u liveUpstream) error { return u.SendMedia(ctx, mimeType, data) }})
}

// SendMediaEnd 发送实时媒体结束信号
func (r *liveRelay) SendMediaEnd(ctx context.Context) error {
	return r.sendInput(ctx, liveInput{send: func(ctx context.Context, u liveUpstream) error { return u.SendMediaEnd(ctx) }})
}

// SendActivityStart 发送手动活动开始信号并记下活动状态
func (r *liveRelay) SendActivityStart(ctx context.Context) error {
	return r.sendInput(ctx, liveInput{kind: "activity_start", send: func(ctx context.Context, u liveUpstream) error { return u.SendActivityStart(ctx) }})
}

// SendActivityEnd 发送手动活动结束信号并清除活动状态
func (r *liveRelay) SendActivityEnd(ctx context.Context) error {
	return r.sendInput(ctx, liveInput{kind: "activity_end", send: func(ctx context.Context, u liveUpstream) error { return u.SendActivityEnd(ctx) }})
}

// SendToolResponses 发送函数响应
func (r *liveRelay) SendToolResponses(ctx context.Context, results []aistudio.FunctionResult) error {
	return r.sendInput(ctx, liveInput{send: func(ctx context.Context, u liveUpstream) error {
		return u.SendToolResponses(ctx, r.describeResults(results))
	}})
}

// describeResults 给此前会话里发起的函数调用的结果附上调用参数，当前会话的模型没有发起过这些调用，看不出结果属于哪一次
func (r *liveRelay) describeResults(results []aistudio.FunctionResult) []aistudio.FunctionResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	results = slices.Clone(results)
	for index, result := range results {
		if arguments, ok := r.earlierCalls[result.ID]; ok {
			results[index].Content, _ = json.Marshal(map[string]json.RawMessage{"arguments": arguments, "result": result.Content})
		}
	}
	return results
}

// SendClientContent 发送对话轮，其中的文本记进对话
func (r *liveRelay) SendClientContent(ctx context.Context, turns []aistudio.BidiTurn, turnComplete bool) error {
	input := liveInput{send: func(ctx context.Context, u liveUpstream) error {
		return u.SendClientContent(ctx, turns, turnComplete)
	}}
	for _, turn := range turns {
		speaker := "User"
		if turn.Role == "model" {
			speaker = "Model"
		}
		for _, part := range turn.Parts {
			input.turns = append(input.turns, liveTurn{speaker: speaker, text: part.Text})
		}
	}
	return r.sendInput(ctx, input)
}

// SendMusicPrompts 发送实时音乐提示词
func (r *liveRelay) SendMusicPrompts(ctx context.Context, prompts []aistudio.WeightedPrompt) error {
	return r.sendOnCurrent(ctx, func(ctx context.Context, u liveUpstream) error { return u.SendMusicPrompts(ctx, prompts) }, nil)
}

// SendMusicConfig 发送实时音乐配置
func (r *liveRelay) SendMusicConfig(ctx context.Context, config json.RawMessage) error {
	return r.sendOnCurrent(ctx, func(ctx context.Context, u liveUpstream) error { return u.SendMusicConfig(ctx, config) }, nil)
}

// SendPlaybackControl 发送实时音乐播放控制
func (r *liveRelay) SendPlaybackControl(ctx context.Context, control string) error {
	return r.sendOnCurrent(ctx, func(ctx context.Context, u liveUpstream) error { return u.SendPlaybackControl(ctx, control) }, nil)
}

// SendContextUpdate 以更新后的系统指令或工具与已有对话重建上游会话：先关闭原会话让出账户的并发名额，再打开新会话；设置没有变化时不重建
// 新会话的设置写回 saveTo，重新连接时沿用
func (r *liveRelay) SendContextUpdate(ctx context.Context, update aistudio.BidiContextUpdate) error {
	var next aistudio.BidiRequest
	for {
		r.mu.Lock()
		if r.closing {
			r.mu.Unlock()
			return nil
		}
		if r.rebuildErr != nil {
			err := r.rebuildErr
			r.mu.Unlock()
			return err
		}
		if !r.sending && !r.ending && !r.rebuilding {
			current := r.request
			next = current
			if update.SystemInstruction != nil {
				next.SystemInstruction = *update.SystemInstruction
			}
			if update.UpdateTools {
				next.Tools, next.GoogleSearch = update.Tools, update.GoogleSearch
			}
			if reflect.DeepEqual(next, current) {
				r.mu.Unlock()
				return nil
			}
			r.sending, r.rebuilding = true, true
			r.notifyLocked()
			r.mu.Unlock()
			break
		}
		ch := r.notify
		r.mu.Unlock()
		select {
		case <-ch:
		case <-r.forwardDone:
			r.mu.Lock()
			err := r.rebuildErr
			r.mu.Unlock()
			return err
		case <-r.closed:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	releaseSwap := func() {
		r.mu.Lock()
		r.sending, r.rebuilding = false, false
		r.notifyLocked()
		r.mu.Unlock()
	}
	select {
	case r.swap <- liveSwap{}:
	case <-r.forwardDone:
		releaseSwap()
		r.mu.Lock()
		err := r.rebuildErr
		r.mu.Unlock()
		if err != nil {
			return err
		}
		return context.Canceled
	case <-r.closed:
		releaseSwap()
		return nil
	case <-ctx.Done():
		releaseSwap()
		return ctx.Err()
	}
	upstream, err := r.rebuild(ctx, next, false)
	if err == nil && upstream == nil {
		return nil
	}
	if err == nil && r.saveTo != nil {
		r.saveTo.mu.Lock()
		r.saveTo.request.SystemInstruction, r.saveTo.request.Tools, r.saveTo.request.GoogleSearch = next.SystemInstruction, next.Tools, next.GoogleSearch
		r.saveTo.mu.Unlock()
	}
	select {
	case r.swap <- liveSwap{next: upstream, err: err}:
	case <-r.forwardDone:
	case <-r.closed:
	}
	return err
}
