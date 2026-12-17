package waa

import (
	"container/heap"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/mozjs"
)

// eventLoop 在 waaShard 固定的 OS 线程上按 VM 时钟顺序串行执行单个 VM 的任务与计时器回调
// 调度与锁约束：
//   - 任务在到期时刻与上一个任务结束时刻中较晚的 VM 时刻开始，晚于真实时间时真实等待，VM 时钟始终不超前于真实时间
//   - heapIdx、heapReadyAt、heapSeq、tasks 与 closed 由 shard.mu 保护
//   - activate、afterTask 与 cleanup 仅在分片线程调用
//
type eventLoop struct {
	shard       *waaShard
	vmID        uint64
	heapIdx     int
	heapReadyAt float64
	heapSeq     uint64

	tasks   taskQueue
	done    chan struct{}
	exited  chan struct{}
	closed  bool
	running bool
	// last 是上一个任务结束时的 VM 时钟毫秒数，仅在分片线程写入并由 shard.mu 同步读取
	last      float64
	activate  func()
	afterTask func()
	cleanup   func()
}

// task 是事件循环中的单个调度任务
type task struct {
	// at 是按 VM 时钟计算的到期毫秒数
	at  float64
	seq uint64
	job func()
	// customRun 非空时代替默认 SetClock/job/afterTask/Clock 流程，在单次 cgo 中完成并返回结束 VM 时钟毫秒数
	customRun func(started, pace, limit float64) float64
	// pace 含义同 timedJob.pace
	pace float64
	// limit 大于 0 时限制本任务内 VM 时钟最多推进的毫秒数
	limit float64
	// host 为真时表示宿主维护任务：不推进 VM 时钟、不占用空闲区间，其内不得产生页面可见副作用
	host bool
	// rest 是同一串界面操作的后续步骤，下一步排在本步开始时刻加 step.after 处
	rest []timedJob
	// halt 含义同 timedJob.halt，写入须持有 shard.mu，由分片线程读取
	halt *bool
}

// taskQueue 是按到期时刻与入队顺序排列的任务小顶堆，仅在持有 waaShard.mu 时读写
type taskQueue []*task

func (queue taskQueue) Len() int { return len(queue) }
func (queue taskQueue) Less(i, j int) bool {
	return queue[i].at < queue[j].at || queue[i].at == queue[j].at && queue[i].seq < queue[j].seq
}
func (queue taskQueue) Swap(i, j int)   { queue[i], queue[j] = queue[j], queue[i] }
func (queue *taskQueue) Push(value any) { *queue = append(*queue, value.(*task)) }
func (queue *taskQueue) Pop() any {
	old := *queue
	last := old[len(old)-1]
	old[len(old)-1] = nil
	*queue = old[:len(old)-1]
	return last
}

func milliseconds(duration time.Duration) float64 {
	return float64(duration) / float64(time.Millisecond)
}

// push 把任务按到期时刻放入队列并唤醒分片循环，可跨 goroutine 调用，循环已关闭时返回 false
func (loop *eventLoop) push(item *task) bool {
	shard := loop.shard
	shard.mu.Lock()
	if loop.closed || shard.closed {
		shard.mu.Unlock()
		return false
	}
	shard.seq++
	item.seq = shard.seq
	heap.Push(&loop.tasks, item)
	shard.syncVMReadyLocked(loop)
	shard.mu.Unlock()
	shard.signalWake()
	return true
}

// post 把任务排在当前真实时刻，可跨 goroutine 调用，循环已关闭时返回 false
func (loop *eventLoop) post(job func()) bool {
	return loop.push(&task{at: mozjs.Now(), job: job})
}

// idle 返回事件循环是否仍在运行且当前无待执行、执行中任务或后台异步回调
// closed 为 true 表示事件循环或所属分片已关闭
func (loop *eventLoop) idle() (isIdle, closed bool) {
	shard := loop.shard
	shard.mu.Lock()
	closed = loop.closed || shard.closed
	isIdle = !closed && !loop.running && len(loop.tasks) == 0 && !shard.hasDispatchable.Load()
	shard.mu.Unlock()
	return isIdle, closed
}

// postHost 把宿主维护任务排在当前真实时刻执行，可跨 goroutine 调用，循环已关闭时返回 false
// 宿主维护任务不推进 VM 时钟、不占用空闲区间，其内调用宿主 JS 不得产生页面可见副作用
func (loop *eventLoop) postHost(job func()) bool {
	return loop.push(&task{at: mozjs.Now(), job: job, host: true})
}

// now 返回当前任务中的 VM 时钟毫秒数，只在事件循环线程中调用
func (loop *eventLoop) now() float64 {
	return mozjs.Clock()
}

// wall 返回当前任务中 VM 时钟对应的墙上时刻，只在事件循环线程中调用
func (loop *eventLoop) wall() time.Time {
	return time.Now().Add(time.Duration((mozjs.Clock() - mozjs.Now()) * float64(time.Millisecond)))
}

// schedule 在 VM 时钟 delay（负值按 0 计）之后执行任务，只在事件循环线程中调用
func (loop *eventLoop) schedule(delay time.Duration, job func()) {
	loop.push(&task{at: loop.now() + milliseconds(max(delay, 0)), job: job})
}

// scheduleCancelable 在 VM 时钟 delay 之后执行任务，只在事件循环线程中调用
// 返回取消指针供 cancel 标记；取消后任务不再等待或推进 VM 时钟
func (loop *eventLoop) scheduleCancelable(delay time.Duration, job func()) *bool {
	halted := false
	loop.push(&task{at: loop.now() + milliseconds(max(delay, 0)), job: job, halt: &halted})
	return &halted
}

// cancel 持 shard.mu 标记任务已取消，可跨 goroutine 调用
func (loop *eventLoop) cancel(halted *bool) {
	if halted == nil {
		return
	}
	shard := loop.shard
	shard.mu.Lock()
	*halted = true
	shard.mu.Unlock()
}

// timedJob 是一串界面操作中的单步任务
type timedJob struct {
	// after 是与上一步开始时刻的 VM 时钟间隔
	after     time.Duration
	job       func()
	customRun func(started, pace, limit float64) float64
	// span 大于 0 时限制本步 VM 耗时为 span 毫秒，走到后停住
	span float64
	// pace 大于 0 时本步 VM 时钟按线程 CPU 时间的 pace 倍推进，为 0 时取 taskPace()
	pace float64
	// halt 指向的值为真时，本步及后续步骤不再执行且不推进 VM 时钟
	halt *bool
}

// arrange 把 build 返回的非空界面操作序列排入此前的空闲区间，可跨 goroutine 调用，循环已关闭时返回 false
// build 在事件循环线程中调用，参数 idle 为距上一个任务结束的 VM 空闲毫秒数
// 序列按各步 need 之和反推起点使最后一步落在当前时刻且不早于上一个任务结束，空闲不足时真实等待差额
func (loop *eventLoop) arrange(build func(idle float64) []timedJob) bool {
	return loop.push(&task{at: mozjs.Now(), host: true, job: func() {
		now := mozjs.Now()
		jobs := build(now - loop.last)
		var total float64
		for _, item := range jobs {
			total += need(item.after, item.span, item.pace)
		}
		start := max(loop.last, now-total)
		loop.push(&task{at: start + milliseconds(jobs[0].after), job: jobs[0].job, customRun: jobs[0].customRun, pace: jobs[0].pace, limit: stepLimit(jobs[0], jobs[1:]), rest: jobs[1:], halt: jobs[0].halt})
	}})
}

// stepLimit 返回界面操作单步的 VM 耗时上限（毫秒），无上限时返回 0
// 设了 span 时取 span；否则若存在下一步则取到下一步的间隔（官网页面在下一次输入前完成本步处理）
func stepLimit(step timedJob, rest []timedJob) float64 {
	if step.span > 0 {
		return step.span
	}
	if len(rest) > 0 {
		return milliseconds(rest[0].after)
	}
	return 0
}

// need 返回一步排进空闲区间所需的 VM 时钟毫秒数：与上一步的间隔加这一步 VM 耗时 span 的 clockLead
func need(after time.Duration, span, pace float64) float64 {
	return milliseconds(after) + clockLead(span, pace)
}

// clockLead 返回 VM 时钟按 pace 倍走过 limit 毫秒时超出真实耗时 limit/pace 的毫秒数，pace 不大于 1 或没有上限时为 0
func clockLead(limit, pace float64) float64 {
	if limit <= 0 || pace <= 1 {
		return 0
	}
	return limit - limit/pace
}

// close 幂等标记事件循环关闭并清空待执行队列，可跨 goroutine 调用
// 实际句柄与原生回调释放由分片线程异步执行 cleanup 后关闭 loop.exited
func (loop *eventLoop) close() {
	shard := loop.shard
	shard.mu.Lock()
	if loop.closed {
		shard.mu.Unlock()
		return
	}
	loop.closed = true
	if loop.heapIdx >= 0 {
		heap.Remove(&shard.ready, loop.heapIdx)
	}
	clear(loop.tasks)
	loop.tasks = nil
	alreadyDead := shard.closed
	if !alreadyDead {
		shard.closing = append(shard.closing, loop)
	}
	shard.mu.Unlock()
	close(loop.done)
	if !alreadyDead {
		shard.signalWake()
	}
}
