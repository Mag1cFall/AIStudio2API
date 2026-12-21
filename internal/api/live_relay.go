package api

import (
	"context"
	"encoding/json"
	"errors"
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

// liveRelay 是 Interactions Live 模型的会话中转：会话中更新系统指令或工具、或客户端要求上下文压缩且上游到达时长上限结束连接时，以新设置与已有对话重建上游会话
// 上游网页通道的系统指令与工具只在建连时设置；转写与文本输入按顺序记为对话
// 约束：Send 系列方法只由发送客户端消息的协程调用；全部状态字段（liveUpstream、request、turns、activityOpen、gen、sending、ending、rebuilding、rebuildErr、closing、notify）都由 mu 保护，且持有 mu 时不执行网络 I/O 或阻塞 channel 操作
// 会话切换、决定发往哪个会话、发送成功后记入历史与更新 activityOpen 由 sending/ending/rebuilding 串行协调，重建期间的输入等新会话就绪后按顺序在新会话上发送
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
	// activityOpen 表示客户端处于手动 activityStart 与 activityEnd 之间，发送成功后更新，重建后在新会话上恢复
	activityOpen bool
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

// newLiveRelay 以 saveTo 保存的对话为已有对话打开上游会话，saveTo 与 handle 的含义见 liveRelay，autoReconnect 为 true（客户端要求上下文压缩）时在上游到达时长上限后重建上游会话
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
	return r.seededLocked(request)
}

// seededLocked 把已有对话写进系统指令，调用方须持有 mu
func (r *liveRelay) seededLocked(request aistudio.BidiRequest) aistudio.BidiRequest {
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

// rebuild 关闭当前会话让出账户的并发名额，以 next 与已有对话打开新会话并恢复手动活动状态；调用方须已置位 sending 与 rebuilding，返回时两者均已释放
// 重建失败时记录 rebuildErr；中转已关闭时关闭新会话并返回 nil 会话
func (r *liveRelay) rebuild(ctx context.Context, next aistudio.BidiRequest) (liveUpstream, error) {
	r.mu.Lock()
	old := r.liveUpstream
	activityOpen := r.activityOpen
	seeded := r.seededLocked(next)
	r.mu.Unlock()
	_ = old.Close()
	upstream, err := r.open(ctx, seeded)
	if err == nil && activityOpen {
		if err = upstream.SendActivityStart(ctx); err != nil {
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

// handleGoAway 标记当前会话已到达时长上限，等待进行中的发送或会话中更新结束后重建会话；返回新会话事件通道与是否继续转发
func (r *liveRelay) handleGoAway(apply func(liveSwap) bool) (<-chan aistudio.BidiEvent, bool, bool) {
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
			next, err := r.rebuild(r.ctx, request)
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
// 启用 autoReconnect 且上游到达时长上限发来 goAway(0s) 时紧接着以已有对话重建上游会话；重建失败时以失败原因结束，当前会话结束时关闭 events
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
			if event.Kind == aistudio.BidiEventGoAway && event.TimeLeft == "0s" && r.autoReconnect {
				nextSource, nextRebuilt, keepGoing := r.handleGoAway(apply)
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

// sendOnCurrent 串行执行取得目标会话、发送与成功后记入状态；启用 autoReconnect 时，旧会话因到达时长上限发送失败后等待重建完成并在新会话上重发
func (r *liveRelay) sendOnCurrent(ctx context.Context, call func(liveUpstream) error, onSuccessLocked func()) error {
	for {
		used, gen, err := r.acquireSend(ctx)
		if err != nil {
			return err
		}
		err = call(used)
		r.mu.Lock()
		if err == nil {
			if onSuccessLocked != nil {
				onSuccessLocked()
			}
			r.sending = false
			r.notifyLocked()
			r.mu.Unlock()
			return nil
		}
		waitRebuild := r.autoReconnect &&
			ctx.Err() == nil &&
			!errors.Is(err, aistudio.ErrInvalidArgument) &&
			!r.closing &&
			r.rebuildErr == nil &&
			((r.ending && r.gen == gen) || errors.Is(err, context.Canceled))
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

// SendText 发送文本输入，成功后记进对话
func (r *liveRelay) SendText(ctx context.Context, text string) error {
	return r.sendOnCurrent(ctx, func(u liveUpstream) error {
		return u.SendText(ctx, text)
	}, func() {
		r.recordLocked("User", text, false)
	})
}

// SendMedia 发送实时音频或图像输入
func (r *liveRelay) SendMedia(ctx context.Context, mimeType string, data []byte) error {
	return r.sendOnCurrent(ctx, func(u liveUpstream) error { return u.SendMedia(ctx, mimeType, data) }, nil)
}

// SendMediaEnd 发送实时媒体结束信号
func (r *liveRelay) SendMediaEnd(ctx context.Context) error {
	return r.sendOnCurrent(ctx, func(u liveUpstream) error { return u.SendMediaEnd(ctx) }, nil)
}

// SendActivityStart 发送手动活动开始信号，成功后记下活动状态
func (r *liveRelay) SendActivityStart(ctx context.Context) error {
	return r.sendOnCurrent(ctx, func(u liveUpstream) error {
		return u.SendActivityStart(ctx)
	}, func() {
		r.activityOpen = true
	})
}

// SendActivityEnd 发送手动活动结束信号，成功后清除活动状态
func (r *liveRelay) SendActivityEnd(ctx context.Context) error {
	return r.sendOnCurrent(ctx, func(u liveUpstream) error {
		return u.SendActivityEnd(ctx)
	}, func() {
		r.activityOpen = false
	})
}

// SendToolResponses 发送函数响应
func (r *liveRelay) SendToolResponses(ctx context.Context, results []aistudio.FunctionResult) error {
	return r.sendOnCurrent(ctx, func(u liveUpstream) error { return u.SendToolResponses(ctx, results) }, nil)
}

// SendClientContent 发送对话轮，成功后把其中的文本记进对话
func (r *liveRelay) SendClientContent(ctx context.Context, turns []aistudio.BidiTurn, turnComplete bool) error {
	return r.sendOnCurrent(ctx, func(u liveUpstream) error {
		return u.SendClientContent(ctx, turns, turnComplete)
	}, func() {
		for _, turn := range turns {
			speaker := "User"
			if turn.Role == "model" {
				speaker = "Model"
			}
			for _, part := range turn.Parts {
				r.recordLocked(speaker, part.Text, false)
			}
		}
	})
}

// SendMusicPrompts 发送实时音乐提示词
func (r *liveRelay) SendMusicPrompts(ctx context.Context, prompts []aistudio.WeightedPrompt) error {
	return r.sendOnCurrent(ctx, func(u liveUpstream) error { return u.SendMusicPrompts(ctx, prompts) }, nil)
}

// SendMusicConfig 发送实时音乐配置
func (r *liveRelay) SendMusicConfig(ctx context.Context, config json.RawMessage) error {
	return r.sendOnCurrent(ctx, func(u liveUpstream) error { return u.SendMusicConfig(ctx, config) }, nil)
}

// SendPlaybackControl 发送实时音乐播放控制
func (r *liveRelay) SendPlaybackControl(ctx context.Context, control string) error {
	return r.sendOnCurrent(ctx, func(u liveUpstream) error { return u.SendPlaybackControl(ctx, control) }, nil)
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
	upstream, err := r.rebuild(ctx, next)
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
