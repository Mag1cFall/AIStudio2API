package app

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// firstEventSampleLimit 是每个模型与通道保留的近期原请求首事件样本数
const firstEventSampleLimit = 200

// firstEventSampleAge 是首事件样本参与统计的最长时间
const firstEventSampleAge = 24 * time.Hour

// firstEventMinSamples 是按近期 p95 决定备用请求延迟的最少样本数。
const firstEventMinSamples = 20

// hedgeLimit 是同时进行的备用请求数上限
const hedgeLimit = 4

// firstEventKey 是首事件样本所属的模型与通道
type firstEventKey struct {
	model   string
	channel string
}

// firstEventSample 是一次原请求从开始发送到首事件或被备用请求取代的时长
type firstEventSample struct {
	at   time.Time
	wait time.Duration
}

// firstEventStats 按模型与通道保存近期原请求的首事件等待，备用请求不计入
// mu 保护 samples；每键最多保留 firstEventSampleLimit 条，统计时仅计入 firstEventSampleAge 内样本
type firstEventStats struct {
	mu      sync.Mutex
	samples map[firstEventKey][]firstEventSample
}

func newFirstEventStats() *firstEventStats {
	return &firstEventStats{samples: make(map[firstEventKey][]firstEventSample)}
}

// observe 记录一个原请求样本，每个模型与通道只保留最近 firstEventSampleLimit 个
func (stats *firstEventStats) observe(model, channel string, at time.Time, wait time.Duration) {
	stats.mu.Lock()
	defer stats.mu.Unlock()
	key := firstEventKey{model: model, channel: channel}
	samples := append(stats.samples[key], firstEventSample{at: at, wait: wait})
	stats.samples[key] = samples[max(0, len(samples)-firstEventSampleLimit):]
}

// p95 返回模型与通道 firstEventSampleAge 内样本的 p95 与样本数
func (stats *firstEventStats) p95(model, channel string, now time.Time) (time.Duration, int) {
	stats.mu.Lock()
	waits := recentWaits(stats.samples[firstEventKey{model: model, channel: channel}], now)
	stats.mu.Unlock()
	return percentile95(waits), len(waits)
}

// latencies 返回各模型与通道近期样本的 p95（P95MS 单位为毫秒），跳过无有效样本项并按模型与通道排序
func (stats *firstEventStats) latencies(now time.Time) []api.FirstEventLatency {
	stats.mu.Lock()
	defer stats.mu.Unlock()
	latencies := make([]api.FirstEventLatency, 0, len(stats.samples))
	for key, samples := range stats.samples {
		waits := recentWaits(samples, now)
		if len(waits) == 0 {
			continue
		}
		latencies = append(latencies, api.FirstEventLatency{
			Model: key.model, Channel: key.channel, Samples: len(waits), P95MS: percentile95(waits).Milliseconds(),
		})
	}
	slices.SortFunc(latencies, func(a, b api.FirstEventLatency) int {
		return cmp.Or(strings.Compare(a.Model, b.Model), strings.Compare(a.Channel, b.Channel))
	})
	return latencies
}

// seed 按时间顺序从请求账本补入原请求首事件样本，跳过启用回复工具的记录
// 若原请求曾被备用请求取代，取其尝试耗时 DurationMS；
// 否则仅对首事件 > 0 且无非备用失败尝试的记录，取 FirstEventMS - QueueMS
func (stats *firstEventStats) seed(records []api.UsageRecord) {
	slices.SortFunc(records, func(a, b api.UsageRecord) int { return a.Time.Compare(b.Time) })
	for _, record := range records {
		if record.ReplyTool {
			continue
		}
		model := strings.TrimPrefix(record.Model, "models/")
		superseded := slices.IndexFunc(record.Attempts, func(attempt api.RequestAttempt) bool { return attempt.Superseded && !attempt.Hedge })
		switch {
		case superseded >= 0:
			attempt := record.Attempts[superseded]
			stats.observe(model, attempt.Channel, record.Time, time.Duration(attempt.DurationMS)*time.Millisecond)
		case record.FirstEventMS > 0 && !slices.ContainsFunc(record.Attempts, func(attempt api.RequestAttempt) bool { return !attempt.Hedge }):
			stats.observe(model, record.Channel, record.Time, time.Duration(record.FirstEventMS-record.QueueMS)*time.Millisecond)
		}
	}
}

// recentWaits 返回距 now 不超过 firstEventSampleAge（含边界）的样本时长
func recentWaits(samples []firstEventSample, now time.Time) []time.Duration {
	waits := make([]time.Duration, 0, len(samples))
	for _, sample := range samples {
		if now.Sub(sample.at) <= firstEventSampleAge {
			waits = append(waits, sample.wait)
		}
	}
	return waits
}

// percentile95 按最近秩法返回时长的 p95，无样本时为 0；会原地排序 waits
func percentile95(waits []time.Duration) time.Duration {
	if len(waits) == 0 {
		return 0
	}
	slices.Sort(waits)
	return waits[(len(waits)*95+99)/100-1]
}

// canHedge 判断请求是否允许在等待首事件超时后发起备用请求，后台任务与助手模型不发起备用请求，回复工具按每次尝试实际是否启用判断
// 没有设置备用请求模型时，目录能力含 output_continuation 的模型发起备用请求
func (service *trackedService) canHedge(request aistudio.GenerateRequest, assistant bool, modelID string) bool {
	policy := service.currentFirstEventPolicy()
	if request.Background || assistant || !policy.hedgeAuto && policy.hedgeAfter <= 0 {
		return false
	}
	if len(policy.hedgeModels) == 0 {
		return service.pool.ModelHasCapability(modelID, "output_continuation")
	}
	return slices.Contains(policy.hedgeModels, modelID)
}

// hedgeDelay 返回原请求等待首事件多久后发起备用请求，不发起时第二个返回值为 false
func (service *trackedService) hedgeDelay(modelID, channel string, policy firstEventPolicy) (time.Duration, bool) {
	if !policy.hedgeAuto {
		return policy.hedgeAfter, policy.hedgeAfter > 0
	}
	p95, samples := service.requests.firstEvents.p95(modelID, channel, time.Now())
	// Neon 的首事件长尾可能达到数分钟。仅在自动模式下限制 Playground
	// 的等待时间，保留真实 p95 供诊断，不改变手动等待秒数或单次超时。
	if modelID == neonModel && channel == string(aistudio.ChannelPlayground) {
		if samples < firstEventMinSamples {
			return 30 * time.Second, true
		}
		return min(45*time.Second, max(20*time.Second, p95)), true
	}
	return p95, samples >= firstEventMinSamples
}

// hedgeSelection 是备用请求的一次选号候选，allowBusy 为真时允许复用原账户其余并发槽位（WarmAvailable）
type hedgeSelection struct {
	selection aistudio.AccountSelection
	allowBusy bool
}

// hedgeSelections 返回备用请求依次尝试的账户选择：引用已上传文件或指定账户的请求只用原账户；其余先用尚未尝试的其他账户，再用原账户
// 未固定账户时的同账户候选经 AllowedAccountIDs 缩小范围，不写入 AccountID 以免绕过 MODEL_ACCOUNTS 限定
func (service *trackedService) hedgeSelections(primary aistudio.AccountSelection, accountID string, fixed bool, attempted map[string]struct{}) []hedgeSelection {
	same := primary
	same.AllowedAccountIDs = nil
	if fixed {
		same.AccountID = accountID
		return []hedgeSelection{{selection: same, allowBusy: true}}
	}
	same.AllowedAccountIDs = []string{accountID}
	other := primary
	other.AllowedAccountIDs = nil
	for _, id := range service.pool.EnabledAccounts() {
		if _, tried := attempted[id]; !tried {
			other.AllowedAccountIDs = append(other.AllowedAccountIDs, id)
		}
	}
	return []hedgeSelection{{selection: other}, {selection: same, allowBusy: true}}
}

// tryHedgeLease 按顺序立即取得不会启用回复工具的备用请求租约，无合适槽位时返回 nil
// 其他账户仅用已就绪且空闲的 Worker（WarmReady），原账户可复用同账户其余并发槽位（WarmAvailable）
func (service *trackedService) tryHedgeLease(ctx context.Context, candidates []hedgeSelection, request aistudio.GenerateRequest, modelID string) (*aistudio.AccountLease, aistudio.AccountSelection) {
	for _, cand := range candidates {
		selection := cand.selection
		if selection.AccountID == "" && len(selection.AllowedAccountIDs) == 0 {
			continue
		}
		groups, err := service.pool.ClassifyCandidates(ctx, selection, service.workers.ReadyWarmAccountIDs())
		if err != nil {
			continue
		}
		idle := groups.WarmReady
		if cand.allowBusy {
			idle = append(slices.Clone(idle), groups.WarmAvailable...)
		}
		for len(idle) > 0 {
			selection.AllowedAccountIDs = idle
			selection.PlaygroundPenalty = service.requests.neon.penalties(selection, time.Now())
			lease, _, err := service.pool.TryAcquireFor(ctx, selection)
			if err != nil || lease == nil {
				break
			}
			chosenModel := modelID
			if actual := lease.ModelID(); actual != "" {
				chosenModel = actual
			}
			if !lease.ReplyToolActive(request, chosenModel) {
				return lease, selection
			}
			rejectedID := lease.Account().ID
			_ = lease.Release()
			if cand.allowBusy {
				break
			}
			idle = slices.DeleteFunc(slices.Clone(idle), func(id string) bool { return id == rejectedID })
		}
	}
	return nil, aistudio.AccountSelection{}
}

// hedgePlan 是原请求可以发起的备用请求：等待阈值、依次尝试的账户选择与启动方式
type hedgePlan struct {
	delay time.Duration
	// otherDelay 早于 delay 时，提前的窗口只允许使用其他空闲账户的 Playground 槽位。
	otherDelay time.Duration
	selections []hedgeSelection
	start      func(*aistudio.AccountLease, aistudio.AccountSelection) *generateAttempt
}

// planHedge 使用同一份策略快照计算常规阈值和仅限其他账户的提前窗口。
func (service *trackedService) planHedge(primary *generateAttempt, model string, selection aistudio.AccountSelection, fixed bool, attempted map[string]struct{}, policy firstEventPolicy) *hedgePlan {
	delay, enabled := service.hedgeDelay(model, string(primary.lease.Channel()), policy)
	if !enabled {
		return nil
	}
	choices := service.hedgeSelections(selection, primary.lease.Account().ID, fixed, attempted)
	plan := &hedgePlan{delay: delay, selections: choices}
	if policy.hedgeAuto && !fixed && len(choices[0].selection.AllowedAccountIDs) > 0 {
		plan.otherDelay = service.requests.neon.otherDelay(primary, delay, time.Now())
	}
	return plan
}

// candidates 返回当前可用的选择和日志应显示的触发阈值。提前窗口内不扩大到原账户或其他通道。
func (plan *hedgePlan) candidates(waited time.Duration) ([]hedgeSelection, time.Duration) {
	if plan.otherDelay > 0 && waited < plan.delay && len(plan.selections) > 1 {
		other := plan.selections[0]
		other.selection.Channel = aistudio.ChannelPlayground
		return []hedgeSelection{other}, plan.otherDelay
	}
	return plan.selections, plan.delay
}

// awaitFirstEvent 等待原请求首事件，plan 非 nil 时超过阈值发起备用请求，先出首事件者胜出
// 全局同时在途备用请求受 service.hedges <= hedgeLimit 限制，满额或无空闲租约时按 schedulingRecheck（1s）重试
// 全部失败时返回 nil；failed 回调的第二参数指示同账户另一尝试是否仍在等待首事件
func (service *trackedService) awaitFirstEvent(
	requestCtx context.Context,
	request aistudio.GenerateRequest,
	modelID string,
	primary *generateAttempt,
	plan *hedgePlan,
	failed func(*generateAttempt, bool),
) *generateAttempt {
	primaryDone := primary.done
	var hedge *generateAttempt
	var hedgeDone <-chan struct{}
	var check <-chan time.Time
	if plan != nil {
		timer := time.NewTimer(cmp.Or(plan.otherDelay, plan.delay) - time.Since(primary.startedAt))
		defer timer.Stop()
		check = timer.C
	}
	defer func() {
		if hedge != nil {
			service.hedges.Add(-1)
		}
	}()
	for primaryDone != nil || hedgeDone != nil {
		select {
		case <-primaryDone:
			if !request.Background && requestCtx.Err() == nil {
				service.requests.neon.completed(primary, hedge)
			}
			primaryDone = nil
			check = nil
			if primary.err == nil {
				if !primary.replyTool {
					service.requests.firstEvents.observe(modelID, string(primary.lease.Channel()), primary.firstAt, primary.firstAt.Sub(primary.startedAt))
				}
				if hedgeDone != nil {
					service.supersede(requestCtx, request.ID, hedge, "原请求先返回首事件")
					service.requests.logRequestProgress(request.ID, primary.accountLabel, "INFO", "原请求胜出，取消备用请求", "hedge_account", hedge.accountLabel, "model", modelID)
				}
				return primary
			}
			failed(primary, hedgeDone != nil && hedge.lease.Account().ID == primary.lease.Account().ID)
		case <-hedgeDone:
			if requestCtx.Err() == nil {
				service.requests.neon.completed(hedge, primary)
			}
			hedgeDone = nil
			if hedge.err == nil {
				waited := time.Since(primary.startedAt)
				if primaryDone != nil {
					if !primary.replyTool {
						service.requests.firstEvents.observe(modelID, string(primary.lease.Channel()), time.Now(), waited)
					}
					if media, stalled := primary.unansweredMedia(time.Now()); media != nil && (hedge.lease.Account().ID == primary.lease.Account().ID || stalled >= service.mediaStallWait(modelID, primary.lease.Channel())) {
						go service.expireMedia(requestCtx, request.ID, primary, media.files, stalled)
					}
					service.supersede(requestCtx, request.ID, primary, "备用请求先返回首事件")
				}
				service.requests.logRequestProgress(request.ID, hedge.accountLabel, "INFO", "备用请求胜出", "primary_waited", waited, "waited", hedge.firstAt.Sub(hedge.startedAt), "model", modelID)
				return hedge
			}
			failed(hedge, primaryDone != nil && primary.lease.Account().ID == hedge.lease.Account().ID)
		case <-check:
			check = nil
			// 首个事件与计时器可能同时就绪。已有结果或请求取消时避免多消耗一次额度。
			if requestCtx.Err() != nil || attemptFinished(primaryDone) {
				continue
			}
			if service.hedges.Add(1) > hedgeLimit {
				service.hedges.Add(-1)
				check = time.After(schedulingRecheck)
				continue
			}
			choices, threshold := plan.candidates(time.Since(primary.startedAt))
			lease, selection := service.tryHedgeLease(requestCtx, choices, request, modelID)
			if lease == nil {
				service.hedges.Add(-1)
				check = time.After(schedulingRecheck)
				continue
			}
			if requestCtx.Err() != nil || attemptFinished(primaryDone) {
				service.hedges.Add(-1)
				_ = lease.Release()
				continue
			}
			hedge = plan.start(lease, selection)
			hedgeDone = hedge.done
			service.requests.logRequestProgress(request.ID, hedge.accountLabel, "WARN", "备用请求发起",
				"primary_waited", time.Since(primary.startedAt), "threshold", threshold, "model", modelID)
		}
	}
	return nil
}

func attemptFinished(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// supersede 取消落败尝试并记入访问日志，后台排空其事件流后清理临时文件并释放租约
func (service *trackedService) supersede(requestCtx context.Context, requestID string, loser *generateAttempt, reason string) {
	loser.cancel()
	api.AddAccessLogAttempt(requestCtx, api.RequestAttempt{
		Account: loser.accountLabel, Channel: string(loser.lease.Channel()), Error: reason,
		DurationMS: time.Since(loser.startedAt).Milliseconds(), Hedge: loser.hedge, Superseded: true,
	})
	go func() {
		<-loser.done
		if loser.source != nil {
			for range loser.source {
			}
		}
		if loser.copies != nil {
			if err := loser.copies.Cleanup(); err != nil {
				service.requests.log(loser.accountLabel, "WARN", "临时文件清理失败", "error", err)
			}
		}
		if err := loser.lease.Release(); err != nil {
			service.requests.logRequestProgress(requestID, loser.accountLabel, "WARN", "账户租约释放失败", "error", err)
		}
	}()
}

// seedFirstEvents 从请求账本读取 firstEventSampleAge 内的全部记录补入首事件样本
func (manager *runtimeManager) seedFirstEvents(ctx context.Context) error {
	now := time.Now()
	page, err := manager.ledger.Records(ctx, api.UsageRecordQuery{From: now.Add(-firstEventSampleAge), To: now, Limit: 1 << 20})
	if err != nil {
		return err
	}
	manager.requests.firstEvents.seed(page.Items)
	return nil
}

// FirstEventLatencies 返回各模型与通道近期原请求首事件等待的 p95
func (manager *runtimeManager) FirstEventLatencies() []api.FirstEventLatency {
	return manager.requests.firstEvents.latencies(time.Now())
}
