package api

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

const maxChatChoices = 128

// chatChoices 管理单次请求按 n 并发启动的多路生成，任一路失败时记录首个错误并停止其余路
// once 保证 err 仅写入一次；running 跟踪各上游生产协程退出
type chatChoices struct {
	ctx        context.Context
	cancel     context.CancelFunc
	streams    []eventStream
	firstModel string
	// partial 表示各路结果逐路输出，一路失败时已发往上游的其余路照常完成
	partial bool
	// generations 是各路生成的取消函数与发送状态，只有一路时为空
	generations []choiceGeneration
	// startErr 是逐路输出时首个结果就绪之前最先失败的一路的错误
	startErr error
	err      error
	once     sync.Once
	running  sync.WaitGroup
}

// choiceGeneration 是一路生成的取消函数，sent 是它发往上游且没有失败的调用数，备用请求与原请求各计一次
type choiceGeneration struct {
	cancel context.CancelFunc
	sent   atomic.Int32
}

// observe 返回在上游调用开始与结束时更新 sent 的上下文，调用同时记入访问日志
func (generation *choiceGeneration) observe(ctx context.Context) context.Context {
	metadata, logged := ctx.Value(accessLogContextKey{}).(*accessLogMetadata)
	return aistudio.ContextWithUpstreamCallObserver(ctx, func(account, model, channel string, search bool) func(string, bool) {
		settle := func(string, bool) {}
		if logged {
			settle = metadata.upstreamCallObserver()(account, model, channel, search)
		}
		generation.sent.Add(1)
		var once sync.Once
		return func(state string, rateLimited bool) {
			once.Do(func() {
				if state != "completed" {
					generation.sent.Add(-1)
				}
			})
			settle(state, rateLimited)
		}
	})
}

// startChatChoices 为每个 choice 启动独立生成与事件转发协程；带 Seed 时按序号递增以区分候选
// 非流式等待全部 Generate 返回，流式等待首个就绪，全部失败时返回首个错误
func (s *server) startChatChoices(ctx context.Context, request aistudio.GenerateRequest, count int, stream bool) *chatChoices {
	choices := &chatChoices{streams: make([]eventStream, count)}
	choices.ctx, choices.cancel = context.WithCancel(ctx)
	if count == 1 {
		upstream, err := s.generate(choices.ctx, request)
		source := eventStream{ch: upstream}
		if err == nil && stream {
			source, _, err = awaitStreamStart(choices.ctx, upstream)
		}
		if err != nil {
			choices.fail(err)
			if upstream != nil {
				go func() {
					for range upstream {
					}
				}()
			}
			failed := make(chan aistudio.Event, 1)
			failed <- aistudio.Event{Kind: aistudio.EventError, Err: err}
			close(failed)
			source = eventStream{ch: failed}
		}
		choices.streams[0] = source
		if source.hasFirst {
			choices.firstModel = source.first.ProviderModel
		}
		return choices
	}
	request.QuotaHits = new(sync.Map)
	choices.partial = stream
	choices.generations = make([]choiceGeneration, count)
	type choiceStart struct {
		err   error
		model string
	}
	started := make(chan choiceStart, count)
	for index := range count {
		choice := request
		if index > 0 {
			choice.ID = fmt.Sprintf("%s-%d", request.ID, index)
			choice.Contents = cloneResponseContents(request.Contents)
			if request.Config.Seed != nil {
				seed := *request.Config.Seed + int64(index)
				choice.Config.Seed = &seed
			}
		}
		events := make(chan aistudio.Event)
		choices.streams[index] = eventStream{ch: events}
		generation := &choices.generations[index]
		var generateCtx context.Context
		generateCtx, generation.cancel = context.WithCancel(choices.ctx)
		generateCtx = generation.observe(generateCtx)
		choices.running.Add(1)
		go func() {
			defer choices.running.Done()
			upstream, err := s.generate(generateCtx, choice)
			source := eventStream{ch: upstream}
			if err == nil && stream {
				source, _, err = awaitStreamStart(choices.ctx, upstream)
			}
			started <- choiceStart{err: err, model: source.first.ProviderModel}
			if err != nil {
				failed := make(chan aistudio.Event, 1)
				failed <- aistudio.Event{Kind: aistudio.EventError, Err: err}
				close(failed)
				source = eventStream{ch: failed}
			}
			relayEvents(choices.ctx, source, events)
			if upstream != nil {
				for range upstream {
				}
			}
		}()
	}
	for range count {
		res := <-started
		if res.err != nil {
			if !stream {
				choices.fail(res.err)
				return choices
			}
			choices.startErr = cmp.Or(choices.startErr, res.err)
			choices.cancelUnsent()
			continue
		}
		if choices.firstModel == "" && res.model != "" {
			choices.firstModel = res.model
		}
		if stream {
			return choices
		}
	}
	if choices.startErr != nil {
		choices.fail(choices.startErr)
	}
	return choices
}

// relayEventBufferLimit 是 relayEvents 内存队列的事件数上限，队列满时暂停读取上游
const relayEventBufferLimit = 256

// relayEvents 经内存队列把 source 的事件转发到 out，已发出的槽位清空，队列发空时从头复用，队列达到上限时暂停读取上游
func relayEvents(ctx context.Context, source eventStream, out chan<- aistudio.Event) {
	var queue []aistudio.Event
	if source.hasFirst {
		queue = append(queue, source.first)
	}
	upstream := source.ch
	for upstream != nil || len(queue) > 0 {
		var send chan<- aistudio.Event
		var next aistudio.Event
		if len(queue) > 0 {
			send, next = out, queue[0]
		}
		receive := upstream
		if len(queue) >= relayEventBufferLimit {
			receive = nil
		}
		select {
		case <-ctx.Done():
			return
		case send <- next:
			queue[0] = aistudio.Event{}
			if len(queue) == 1 {
				queue = queue[:0]
			} else {
				queue = queue[1:]
			}
		case event, ok := <-receive:
			if !ok {
				upstream = nil
				continue
			}
			queue = append(queue, event)
		}
	}
	close(out)
}

// fail 记录首个错误并取消全部生成
func (choices *chatChoices) fail(err error) {
	choices.once.Do(func() {
		choices.err = err
		choices.cancel()
	})
}

// failChoice 处理一路失败：逐路输出时只取消还没有发往上游的生成，否则取消全部生成
func (choices *chatChoices) failChoice(err error) {
	if !choices.partial {
		choices.fail(err)
		return
	}
	choices.once.Do(func() { choices.err = cmp.Or(choices.startErr, err) })
	choices.cancelUnsent()
}

// cancelUnsent 取消还没有发往上游或发送后已失败的生成
func (choices *chatChoices) cancelUnsent() {
	for index := range choices.generations {
		if generation := &choices.generations[index]; generation.sent.Load() == 0 {
			generation.cancel()
		}
	}
}

// run 并发消费各 choice 的事件流并按 index 返回结果，有一路失败时返回首个错误与已完成的各路结果
func (choices *chatChoices) run(consume func(int, eventStream) (generationResult, error)) ([]generationResult, error) {
	results := make([]generationResult, len(choices.streams))
	if len(choices.streams) == 1 {
		result, err := consume(0, choices.streams[0])
		if err != nil {
			choices.fail(err)
		}
		results[0] = result
		return results, choices.err
	}
	var wait sync.WaitGroup
	for index, stream := range choices.streams {
		wait.Add(1)
		go func() {
			defer wait.Done()
			result, err := consume(index, stream)
			if err != nil {
				choices.failChoice(err)
			}
			results[index] = result
		}()
	}
	wait.Wait()
	return results, choices.err
}

// settle 取消未结束的生成；多个 choice 时等待各生成退出，再把访问日志的错误设为首个错误
func (choices *chatChoices) settle(ctx context.Context) {
	choices.cancel()
	if len(choices.streams) < 2 {
		return
	}
	choices.running.Wait()
	SetAccessLogError(ctx, choices.err)
}

// record 在多个 choice 时把用量与工具调用数之和写入访问日志
func (choices *chatChoices) record(ctx context.Context, results []generationResult) {
	if len(choices.streams) < 2 {
		return
	}
	toolCalls := 0
	usages := make([]*aistudio.Usage, len(results))
	for index := range results {
		toolCalls += len(results[index].toolCalls)
		usages[index] = results[index].usage
	}
	SetAccessLogGenerationResult(ctx, sumUsage(usages), toolCalls)
}

// choicesUsage 返回多个 choice 或候选对外报告的用量：输入与缓存按一次计，输出、思考与工具 token 及其模态细分逐个相加，均无用量时返回 nil
func choicesUsage(results []generationResult) *aistudio.Usage {
	var total *aistudio.Usage
	for index := range results {
		usage := results[index].usage
		if usage == nil {
			continue
		}
		if total == nil {
			value := *usage
			if usage.Details != nil {
				details := *usage.Details
				value.Details = &details
			}
			total = &value
			continue
		}
		total.OutputTokens += usage.OutputTokens
		total.ReasoningTokens += usage.ReasoningTokens
		total.ToolTokens += usage.ToolTokens
		total.TotalTokens += usage.TotalTokens - usage.InputTokens
		total.OutputTokensMissing = total.OutputTokensMissing || usage.OutputTokensMissing
		if total.Details == nil || usage.Details == nil {
			total.Details = nil
			continue
		}
		total.Details.CandidatesTokensDetails = addModalityTokens(total.Details.CandidatesTokensDetails, usage.Details.CandidatesTokensDetails)
		total.Details.ToolUsePromptTokensDetails = addModalityTokens(total.Details.ToolUsePromptTokensDetails, usage.Details.ToolUsePromptTokensDetails)
		total.Details.BilledToolCalls, total.Details.ToolCallStats, total.Details.ModelInvocationTokenCounts, total.Details.NonGroundingModelInvocationTokenCounts = nil, nil, nil, nil
	}
	return total
}

func addModalityTokens(base, added []aistudio.ModalityTokenCount) []aistudio.ModalityTokenCount {
	sum := slices.Clone(base)
	for _, count := range added {
		index := slices.IndexFunc(sum, func(item aistudio.ModalityTokenCount) bool { return item.Modality == count.Modality })
		if index < 0 {
			sum = append(sum, count)
			continue
		}
		sum[index].TokenCount += count.TokenCount
	}
	return sum
}

// sumUsage 返回各次生成实际消耗的用量之和，各次都带模态细分时细分一并相加，均无用量时返回 nil
func sumUsage(usages []*aistudio.Usage) *aistudio.Usage {
	var total *aistudio.Usage
	for _, usage := range usages {
		if usage == nil {
			continue
		}
		if total == nil {
			value := *usage
			if usage.Details != nil {
				details := *usage.Details
				value.Details = &details
			}
			total = &value
			continue
		}
		total.InputTokens += usage.InputTokens
		total.CachedTokens += usage.CachedTokens
		total.OutputTokens += usage.OutputTokens
		total.ReasoningTokens += usage.ReasoningTokens
		total.ToolTokens += usage.ToolTokens
		total.TotalTokens += usage.TotalTokens
		total.OutputTokensMissing = total.OutputTokensMissing || usage.OutputTokensMissing
		if total.Details == nil || usage.Details == nil {
			total.Details = nil
			continue
		}
		total.Details.PromptTokensDetails = addModalityTokens(total.Details.PromptTokensDetails, usage.Details.PromptTokensDetails)
		total.Details.CacheTokensDetails = addModalityTokens(total.Details.CacheTokensDetails, usage.Details.CacheTokensDetails)
		total.Details.CandidatesTokensDetails = addModalityTokens(total.Details.CandidatesTokensDetails, usage.Details.CandidatesTokensDetails)
		total.Details.ToolUsePromptTokensDetails = addModalityTokens(total.Details.ToolUsePromptTokensDetails, usage.Details.ToolUsePromptTokensDetails)
		total.Details.RawPromptTokenCount += usage.Details.RawPromptTokenCount
		total.Details.BilledToolCalls, total.Details.ToolCallStats, total.Details.ModelInvocationTokenCounts, total.Details.NonGroundingModelInvocationTokenCounts = nil, nil, nil, nil
	}
	return total
}
