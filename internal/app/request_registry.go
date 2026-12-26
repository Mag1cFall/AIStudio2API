package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// requestRegistry 保存进程级活动请求、内存日志与管理页 SSE 订阅者
// mu 保护 active、logs、subscribers、consoleClosed 与向 console 的非阻塞写入（缓冲 256，满时丢弃）
// 锁序：accountsPublishMu → mu → eventSubscriber.mu
type requestRegistry struct {
	mu            sync.Mutex
	active        map[string]trackedRequest
	logs          []api.AdminLog
	subscribers   map[*eventSubscriber]struct{}
	console       chan api.AdminLog
	consoleClosed bool
	consoleDone   chan struct{}
	// firstEvents 是各模型与通道近期原请求的首事件等待，生成服务重启后保留
	firstEvents *firstEventStats
	// neon 只根据本进程中实际尝试的时间调度，账本中的整条请求耗时无法还原备用账户的首字。
	neon neonRouting
	// accountsPublishMu 串行化管理端账户快照的读取与发布
	accountsPublishMu sync.Mutex
}

// eventSubscriber 为单个管理页 SSE 连接维护有界合并队列
// mu 保护 pending、head、baseSeq、singletonSeq、requestSeq、pendingLogs 与 pendingRequests
// singletonSeq 与 requestSeq 记录队列内逻辑序号（baseSeq 偏移），使同类快照与同 ID 请求原地覆盖合并
// events（缓冲 16）在 ctx 取消且 run 退出后关闭；wake（缓冲 1）合并唤醒信号
type eventSubscriber struct {
	ctx             context.Context
	mu              sync.Mutex
	events          chan api.AdminEvent
	wake            chan struct{}
	pending         []api.AdminEvent
	head            int
	baseSeq         int
	singletonSeq    map[string]int
	requestSeq      map[string]int
	pendingLogs     int
	pendingRequests int
}

// 日志与请求队列达到 CompactAt 上限时裁剪至 Retain 条，新订阅者首包至多回放 adminLogInitialEvents 条日志
// adminRequestRefreshLatency（50ms）为管理页快照推送的合并防抖延迟
const (
	adminLogRetain             = 2000
	adminLogCompactAt          = 2200
	adminLogInitialEvents      = 200
	adminRequestRetain         = 512
	adminRequestCompactAt      = 640
	adminRequestRefreshLatency = 50 * time.Millisecond
	// adminRequestDataInterval 是正在输出的请求向管理页发布最近收到输出时刻的最短间隔
	adminRequestDataInterval = time.Second
)

type trackedRequest struct {
	request api.AdminRequest
	cancel  context.CancelFunc
	// publishedDataAt 是最近一次发布给管理页的收到输出时刻
	publishedDataAt time.Time
}

// newRequestRegistry 创建活动请求注册表，进程退出前调用 close 排空控制台日志队列
func newRequestRegistry() *requestRegistry {
	registry := &requestRegistry{
		active:      make(map[string]trackedRequest),
		logs:        make([]api.AdminLog, 0, 128),
		subscribers: make(map[*eventSubscriber]struct{}),
		console:     make(chan api.AdminLog, 256),
		consoleDone: make(chan struct{}),
		firstEvents: newFirstEventStats(),
	}
	go registry.writeConsole()
	return registry
}

func (registry *requestRegistry) start(request aistudio.GenerateRequest, cancel context.CancelFunc) {
	tracked := trackedRequest{
		request: api.AdminRequest{
			ID: request.ID, Model: request.Model, AccountID: request.AccountID,
			State: "queued", StartedAt: time.Now(),
		},
		cancel: cancel,
	}
	registry.mu.Lock()
	registry.active[request.ID] = tracked
	registry.publishLocked(api.AdminEvent{Type: "request", Data: tracked.request})
	registry.mu.Unlock()
}

func (registry *requestRegistry) markRunning(id string, accountID string, accountLabel string) {
	registry.mu.Lock()
	tracked, exists := registry.active[id]
	if exists {
		tracked.request.AccountID = accountID
		tracked.request.AccountLabel = accountLabel
		tracked.request.State = "running"
		tracked.request.SentAt = time.Now()
		registry.active[id] = tracked
		registry.publishLocked(api.AdminEvent{Type: "request", Data: tracked.request})
	}
	registry.mu.Unlock()
}

// markQueued 把换号后重新等待账户的请求改回等待执行，accountID 为请求指定的账户，清掉上一次尝试的账户、通道、发出与收到输出的时刻
func (registry *requestRegistry) markQueued(id string, accountID string) {
	registry.mu.Lock()
	if tracked, exists := registry.active[id]; exists {
		tracked.request.AccountID, tracked.request.AccountLabel, tracked.request.Channel = accountID, "", ""
		tracked.request.State = "queued"
		tracked.request.SentAt, tracked.request.LastDataAt, tracked.publishedDataAt = time.Time{}, time.Time{}, time.Time{}
		registry.active[id] = tracked
		registry.publishLocked(api.AdminEvent{Type: "request", Data: tracked.request})
	}
	registry.mu.Unlock()
}

// markChannel 记录请求本次尝试使用的上游通道
func (registry *requestRegistry) markChannel(id string, channel string) {
	registry.mu.Lock()
	if tracked, exists := registry.active[id]; exists {
		tracked.request.Channel = channel
		registry.active[id] = tracked
		registry.publishLocked(api.AdminEvent{Type: "request", Data: tracked.request})
	}
	registry.mu.Unlock()
}

// markData 记下请求最近一次收到上游输出的时刻，首个输出立即发布，之后至多每 adminRequestDataInterval 发布一次
func (registry *requestRegistry) markData(id string, at time.Time) {
	registry.mu.Lock()
	if tracked, exists := registry.active[id]; exists {
		tracked.request.LastDataAt = at
		if at.Sub(tracked.publishedDataAt) >= adminRequestDataInterval {
			tracked.publishedDataAt = at
			registry.publishLocked(api.AdminEvent{Type: "request", Data: tracked.request})
		}
		registry.active[id] = tracked
	}
	registry.mu.Unlock()
}

func (registry *requestRegistry) finish(id string, state string) {
	registry.mu.Lock()
	tracked, exists := registry.active[id]
	if exists {
		delete(registry.active, id)
		tracked.request.State = state
		registry.publishLocked(api.AdminEvent{Type: "request", Data: tracked.request})
	}
	registry.mu.Unlock()
}

func (registry *requestRegistry) list() []api.AdminRequest {
	registry.mu.Lock()
	requests := make([]api.AdminRequest, 0, len(registry.active))
	for _, tracked := range registry.active {
		requests = append(requests, tracked.request)
	}
	registry.mu.Unlock()
	sort.Slice(requests, func(left int, right int) bool {
		return requests[left].StartedAt.Before(requests[right].StartedAt)
	})
	return requests
}

func (registry *requestRegistry) count() int {
	registry.mu.Lock()
	count := len(registry.active)
	registry.mu.Unlock()
	return count
}

func (registry *requestRegistry) cancel(id string) error {
	registry.mu.Lock()
	tracked, exists := registry.active[id]
	registry.mu.Unlock()
	if !exists {
		return &adminOperationError{
			status: http.StatusNotFound, code: "request_not_found",
			message: fmt.Sprintf("活动请求不存在: %s", id),
		}
	}
	tracked.cancel()
	return nil
}

func (registry *requestRegistry) cancelAll() {
	registry.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(registry.active))
	for _, tracked := range registry.active {
		cancels = append(cancels, tracked.cancel)
	}
	registry.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// log 记录一条运行日志，attrs 须成对传入 string 字段标识与取值
func (registry *requestRegistry) log(source, level, message string, attrs ...any) {
	registry.recordLog(api.AdminLog{Source: source, Level: level, Message: message, Fields: logFields(attrs), Event: "runtime.message"})
}

// logStage 记录一条属于 stage 的运行日志，attrs 须成对传入 string 字段标识与取值
func (registry *requestRegistry) logStage(source, level string, stage api.LogStage, message string, attrs ...any) {
	registry.recordLog(api.AdminLog{Source: source, Level: level, Message: message, Fields: logFields(attrs), Stage: &stage, Event: "runtime.message"})
}

// logFields 将成对排列的 string 标识与取值转为日志字段；取值去首尾空白，time.Duration 舍入到毫秒
func logFields(attrs []any) []api.LogField {
	if len(attrs) == 0 {
		return nil
	}
	fields := make([]api.LogField, 0, len(attrs)/2)
	for index := 0; index+1 < len(attrs); index += 2 {
		value := attrs[index+1]
		if duration, ok := value.(time.Duration); ok {
			value = duration.Round(time.Millisecond)
		}
		fields = append(fields, api.LogField{Key: attrs[index].(string), Value: strings.TrimSpace(fmt.Sprint(value))})
	}
	return fields
}

// recordLog 将结构化日志发布到管理页与控制台，时间为本地时间；控制台队列满时直接丢弃以防阻塞调用方
func (registry *requestRegistry) recordLog(entry api.AdminLog) {
	entry.Time = time.Now()
	registry.mu.Lock()
	registry.logs = append(registry.logs, entry)
	if len(registry.logs) >= adminLogCompactAt {
		copy(registry.logs, registry.logs[len(registry.logs)-adminLogRetain:])
		registry.logs = registry.logs[:adminLogRetain]
	}
	registry.publishLocked(api.AdminEvent{Type: "log", Data: entry})
	if !registry.consoleClosed {
		select {
		case registry.console <- entry:
		default:
		}
	}
	registry.mu.Unlock()
}

// close 关闭控制台日志队列并等待已缓冲日志全部写出
func (registry *requestRegistry) close() {
	registry.mu.Lock()
	if !registry.consoleClosed {
		registry.consoleClosed = true
		close(registry.console)
	}
	registry.mu.Unlock()
	<-registry.consoleDone
}

func (registry *requestRegistry) writeConsole() {
	defer close(registry.consoleDone)
	for entry := range registry.console {
		level := slog.LevelInfo
		switch entry.Level {
		case "ERROR":
			level = slog.LevelError
		case "WARN":
			level = slog.LevelWarn
		}
		record := slog.NewRecord(entry.Time, level, entry.Message, 0)
		record.AddAttrs(slog.String("event", entry.Event), slog.String("source", entry.Source))
		if entry.Stage != nil {
			record.AddAttrs(slog.Any("stage", entry.Stage))
		}
		for _, field := range entry.Fields {
			record.AddAttrs(slog.String(field.Key, field.Value))
		}
		if entry.Request != nil {
			record.AddAttrs(slog.Any("request", entry.Request))
		}
		_ = slog.Default().Handler().Handle(context.Background(), record)
	}
}

func (registry *requestRegistry) clearLogs() {
	registry.mu.Lock()
	registry.logs = registry.logs[:0]
	registry.mu.Unlock()
}

func newEventSubscriber(ctx context.Context) *eventSubscriber {
	return &eventSubscriber{
		ctx:          ctx,
		events:       make(chan api.AdminEvent, 16),
		wake:         make(chan struct{}, 1),
		pending:      make([]api.AdminEvent, 0, 256),
		singletonSeq: make(map[string]int, 4),
		requestSeq:   make(map[string]int, 64),
	}
}

func (subscriber *eventSubscriber) enqueue(event api.AdminEvent) {
	subscriber.mu.Lock()
	subscriber.enqueueLocked(event)
	subscriber.mu.Unlock()
	subscriber.notify()
}

func (subscriber *eventSubscriber) enqueueLocked(event api.AdminEvent) {
	switch event.Type {
	case "status", "models", "accounts", "cooldowns":
		if seq, ok := subscriber.singletonSeq[event.Type]; ok {
			index := subscriber.head + (seq - subscriber.baseSeq)
			if index >= subscriber.head && index < len(subscriber.pending) {
				subscriber.pending[index] = event
				return
			}
		}
		seq := subscriber.baseSeq + (len(subscriber.pending) - subscriber.head)
		subscriber.pending = append(subscriber.pending, event)
		subscriber.singletonSeq[event.Type] = seq
		return
	case "request":
		request := event.Data.(api.AdminRequest)
		if seq, ok := subscriber.requestSeq[request.ID]; ok {
			index := subscriber.head + (seq - subscriber.baseSeq)
			if index >= subscriber.head && index < len(subscriber.pending) {
				subscriber.pending[index] = event
				return
			}
		}
		seq := subscriber.baseSeq + (len(subscriber.pending) - subscriber.head)
		subscriber.pending = append(subscriber.pending, event)
		subscriber.requestSeq[request.ID] = seq
		subscriber.pendingRequests++
		if subscriber.pendingRequests >= adminRequestCompactAt {
			subscriber.trimPendingLocked("request", adminRequestRetain)
		}
		return
	case "log":
		subscriber.pending = append(subscriber.pending, event)
		subscriber.pendingLogs++
		if subscriber.pendingLogs >= adminLogCompactAt {
			subscriber.trimPendingLocked("log", adminLogRetain)
		}
		return
	}
	subscriber.pending = append(subscriber.pending, event)
}

func (subscriber *eventSubscriber) trimPendingLocked(eventType string, retain int) {
	count := subscriber.pendingLogs
	if eventType == "request" {
		count = subscriber.pendingRequests
	}
	drop := count - retain
	active := subscriber.pending[subscriber.head:]
	write := 0
	clear(subscriber.singletonSeq)
	clear(subscriber.requestSeq)
	for _, event := range active {
		if event.Type == eventType && drop > 0 {
			drop--
			continue
		}
		subscriber.pending[write] = event
		switch event.Type {
		case "status", "models", "accounts", "cooldowns":
			subscriber.singletonSeq[event.Type] = write
		case "request":
			subscriber.requestSeq[event.Data.(api.AdminRequest).ID] = write
		}
		write++
	}
	clear(subscriber.pending[write:])
	subscriber.pending = subscriber.pending[:write]
	subscriber.head = 0
	subscriber.baseSeq = 0
	if eventType == "request" {
		subscriber.pendingRequests = retain
	} else {
		subscriber.pendingLogs = retain
	}
}

// activate 以 initial 重置待发队列并叠加激活前暂存的非日志事件
// 日志已在 activateSubscriber 持 registry.mu 时纳入 initial，跳过暂存日志避免重复推送
func (subscriber *eventSubscriber) activate(initial []api.AdminEvent) {
	subscriber.mu.Lock()
	buffered := append([]api.AdminEvent(nil), subscriber.pending[subscriber.head:]...)
	clear(subscriber.pending)
	subscriber.pending = subscriber.pending[:0]
	subscriber.head = 0
	subscriber.baseSeq = 0
	clear(subscriber.singletonSeq)
	clear(subscriber.requestSeq)
	subscriber.pendingLogs = 0
	subscriber.pendingRequests = 0
	for _, event := range initial {
		subscriber.enqueueLocked(event)
	}
	for _, event := range buffered {
		if event.Type != "log" {
			subscriber.enqueueLocked(event)
		}
	}
	subscriber.mu.Unlock()
	subscriber.notify()
}

func (subscriber *eventSubscriber) notify() {
	select {
	case subscriber.wake <- struct{}{}:
	default:
	}
}

func (subscriber *eventSubscriber) next() (api.AdminEvent, bool) {
	subscriber.mu.Lock()
	defer subscriber.mu.Unlock()
	if subscriber.head >= len(subscriber.pending) {
		return api.AdminEvent{}, false
	}
	seq := subscriber.baseSeq
	event := subscriber.pending[subscriber.head]
	subscriber.pending[subscriber.head] = api.AdminEvent{}
	subscriber.head++
	subscriber.baseSeq++
	switch event.Type {
	case "status", "models", "accounts", "cooldowns":
		if subscriber.singletonSeq[event.Type] == seq {
			delete(subscriber.singletonSeq, event.Type)
		}
	case "request":
		id := event.Data.(api.AdminRequest).ID
		if subscriber.requestSeq[id] == seq {
			delete(subscriber.requestSeq, id)
		}
		subscriber.pendingRequests--
	case "log":
		subscriber.pendingLogs--
	}
	if subscriber.head >= len(subscriber.pending) {
		subscriber.pending = subscriber.pending[:0]
		subscriber.head = 0
		subscriber.baseSeq = 0
	} else if subscriber.head >= 256 && subscriber.head*2 >= len(subscriber.pending) {
		remaining := copy(subscriber.pending, subscriber.pending[subscriber.head:])
		clear(subscriber.pending[remaining:])
		subscriber.pending = subscriber.pending[:remaining]
		subscriber.head = 0
	}
	return event, true
}

func (subscriber *eventSubscriber) run() {
	defer close(subscriber.events)
	for {
		if event, ok := subscriber.next(); ok {
			select {
			case subscriber.events <- event:
				continue
			case <-subscriber.ctx.Done():
				return
			}
		}
		select {
		case <-subscriber.wake:
		case <-subscriber.ctx.Done():
			return
		}
	}
}

func (registry *requestRegistry) subscribe(ctx context.Context) *eventSubscriber {
	subscriber := newEventSubscriber(ctx)
	registry.mu.Lock()
	registry.subscribers[subscriber] = struct{}{}
	registry.mu.Unlock()
	go func() {
		<-ctx.Done()
		registry.mu.Lock()
		delete(registry.subscribers, subscriber)
		registry.mu.Unlock()
	}()
	return subscriber
}

// activateSubscriber 在持有 registry.mu 期间截取最近日志与活动请求快照并激活订阅者
// 保证快照与后续实时事件无缝衔接，且按 StartedAt 升序输出活动请求
func (registry *requestRegistry) activateSubscriber(
	subscriber *eventSubscriber,
	prefix []api.AdminEvent,
	suffix []api.AdminEvent,
) <-chan api.AdminEvent {
	registry.mu.Lock()
	initialLogs := registry.logs
	if len(initialLogs) > adminLogInitialEvents {
		initialLogs = initialLogs[len(initialLogs)-adminLogInitialEvents:]
	}
	initial := make([]api.AdminEvent, 0, len(prefix)+len(initialLogs)+len(suffix)+len(registry.active))
	initial = append(initial, prefix...)
	for _, entry := range initialLogs {
		initial = append(initial, api.AdminEvent{Type: "log", Data: entry})
	}
	initial = append(initial, suffix...)
	requests := make([]api.AdminRequest, 0, len(registry.active))
	for _, tracked := range registry.active {
		requests = append(requests, tracked.request)
	}
	sort.Slice(requests, func(left int, right int) bool {
		return requests[left].StartedAt.Before(requests[right].StartedAt)
	})
	for _, request := range requests {
		initial = append(initial, api.AdminEvent{Type: "request", Data: request})
	}
	subscriber.activate(initial)
	registry.mu.Unlock()
	go subscriber.run()
	return subscriber.events
}

func (registry *requestRegistry) publishLocked(event api.AdminEvent) {
	for subscriber := range registry.subscribers {
		subscriber.enqueue(event)
	}
}

// publish 向管理页订阅者发布增量事件
func (registry *requestRegistry) publish(event api.AdminEvent) {
	registry.mu.Lock()
	registry.publishLocked(event)
	registry.mu.Unlock()
}

// publishAccounts 串行读取当前账户快照并推送给管理页订阅者，避免旧快照晚于新快照到达
func (registry *requestRegistry) publishAccounts(pool *aistudio.AccountPool, store *aistudio.AccountStore) {
	registry.accountsPublishMu.Lock()
	defer registry.accountsPublishMu.Unlock()
	registry.publish(api.AdminEvent{Type: "accounts", Data: map[string]any{"accounts": adminAccountsSnapshot(pool, store)}})
}
