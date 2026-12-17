package waa

import (
	"container/heap"
	cryptorand "crypto/rand"
	"encoding/json"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/mozjs"
)

func defaultMaxShards() int {
	n := runtime.GOMAXPROCS(0) / 2
	if n < 2 {
		return 2
	}
	if n > 6 {
		return 6
	}
	return n
}

// maxShards 是进程内共享 SpiderMonkey JSContext 的分片上限，默认取 GOMAXPROCS/2 并钳位到 [2, 6]
var maxShards = defaultMaxShards()

// nextVMID 为每个挂载到分片的 VM 分配进程内唯一编号（从 1 起），0 表示无活跃 VM
var nextVMID atomic.Uint64

// shardPool 管理进程内按需创建、空载自动回收的 SpiderMonkey 分片池
// 锁序：须先获取 shardPool.mu，再获取任意 waaShard.mu，禁止反序加锁
type shardPool struct {
	mu     sync.Mutex
	shards []*waaShard
	nextID int
}

var defaultShardPool = &shardPool{}

// acquire 为新 VM 选定分片并登记事件循环，调用方须在 VM 结束时调用 loop.close 并等待 loop.exited
// 未达 maxShards 时优先新建分片并行执行；达上限后优先选空闲分片，其次选挂载 VM 与排队任务最少者
// 阻塞至目标分片初始化完成，初始化失败时自动清理已登记的 loop 并返回错误
func (pool *shardPool) acquire() (*waaShard, *eventLoop, error) {
	pool.mu.Lock()
	var chosen *waaShard
	var chosenIdle bool
	active := 0
	minLoad := math.MaxInt
	minQueued := math.MaxInt
	for _, shard := range pool.shards {
		shard.mu.Lock()
		load := len(shard.vms)
		queued := len(shard.ready)
		closed := shard.closed
		shard.mu.Unlock()
		if closed {
			continue
		}
		active++
		idle := queued == 0 && !shard.busy.Load()
		if chosen == nil ||
			(idle && !chosenIdle) ||
			(idle == chosenIdle && (load < minLoad || (load == minLoad && queued < minQueued))) {
			chosen = shard
			chosenIdle = idle
			minLoad = load
			minQueued = queued
		}
	}
	if chosen == nil || active < maxShards {
		pool.nextID++
		chosen = newWaaShard(pool, pool.nextID)
		pool.shards = append(pool.shards, chosen)
	}
	loop := &eventLoop{
		shard:   chosen,
		vmID:    nextVMID.Add(1),
		heapIdx: -1,
		done:    make(chan struct{}),
		exited:  make(chan struct{}),
	}
	chosen.mu.Lock()
	chosen.vms[loop] = struct{}{}
	chosen.mu.Unlock()
	pool.mu.Unlock()

	<-chosen.inited
	if chosen.initErr != nil {
		loop.close()
		<-loop.exited
		return nil, nil, chosen.initErr
	}
	return chosen, loop, nil
}

// readyVMHeap 按各 VM 队首任务的真实可执行时刻与入队序号排序的小顶堆，仅在持有 waaShard.mu 时读写
type readyVMHeap []*eventLoop

func (h readyVMHeap) Len() int { return len(h) }
func (h readyVMHeap) Less(i, j int) bool {
	return h[i].heapReadyAt < h[j].heapReadyAt ||
		(h[i].heapReadyAt == h[j].heapReadyAt && h[i].heapSeq < h[j].heapSeq)
}
func (h readyVMHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx = i
	h[j].heapIdx = j
}
func (h *readyVMHeap) Push(x any) {
	vm := x.(*eventLoop)
	vm.heapIdx = len(*h)
	*h = append(*h, vm)
}
func (h *readyVMHeap) Pop() any {
	old := *h
	n := len(old)
	vm := old[n-1]
	old[n-1] = nil
	vm.heapIdx = -1
	*h = old[:n-1]
	return vm
}

// waaShard 在固定 OS 线程上为多个账户 VM 共享同一 JSContext、只读形状表与宿主脚本
// 并发与通道约定：
//   - mu 保护 vms、ready、closing、seq、closed、needCloseGC 及各挂载 eventLoop 的队列与状态，锁序位于 shardPool.mu 之后
//   - wake（容量 1）用于跨 goroutine 或后台异步任务非阻塞唤醒分片循环
//   - inited 在 initOnThread 完成后关闭，此后 initErr 对其他 goroutine 只读可见
//   - done 在空载摘除分片或初始化失败时关闭；exited 在分片 OS 线程退出时关闭；busy 标记非宿主任务执行中供无锁判空
//
type waaShard struct {
	pool        *shardPool
	id          int
	mu          sync.Mutex
	vms         map[*eventLoop]struct{}
	ready       readyVMHeap
	closing     []*eventLoop
	seq         uint64
	wake        chan struct{}
	done        chan struct{}
	exited      chan struct{}
	closed      bool
	needCloseGC bool

	inited          chan struct{}
	initErr         error
	busy            atomic.Bool
	hasDispatchable atomic.Bool

	// 以下字段中 cx 创建后不变（支持跨线程 Interrupt/InterruptVM），其余字段仅在分片锁定的 OS 线程中读写
	cx               *mozjs.Context
	anchor           mozjs.Handle
	shape            mozjs.Handle
	statelessNatives mozjs.Handle
	installDOM       mozjs.Handle
	installHost      mozjs.Handle
	buildHost        mozjs.Handle
	controlsFactory  mozjs.Handle
	curLocale        string
	activeVM         *eventLoop
	lastGC           time.Time
}

// gcIfDue 仅在分片线程调用，以 5 秒窗口合并相近完成的初始化普通 GC（保留 JIT）
func (shard *waaShard) gcIfDue() {
	now := time.Now()
	if now.Sub(shard.lastGC) < 5*time.Second {
		return
	}
	shard.lastGC = now
	shard.cx.GC()
}

func newWaaShard(pool *shardPool, id int) *waaShard {
	shard := &waaShard{
		pool:   pool,
		id:     id,
		vms:    make(map[*eventLoop]struct{}),
		wake:   make(chan struct{}, 1),
		done:   make(chan struct{}),
		exited: make(chan struct{}),
		inited: make(chan struct{}),
	}
	go shard.run()
	return shard
}

// initOnThread 在已锁定的分片 OS 线程上创建 1 GiB 堆上限的 JSContext 与锚点 Realm，并初始化共享资产
func (shard *waaShard) initOnThread() error {
	cx, err := mozjs.NewContext(mozjs.Options{HeapBytes: 1 << 30})
	if err != nil {
		return err
	}
	shard.cx = cx
	cx.SetAsyncWake(func() {
		shard.hasDispatchable.Store(true)
		shard.signalWake()
	})
	anchor, err := cx.NewGlobal(0, "UTC", "")
	if err != nil {
		cx.Close()
		shard.cx = nil
		return fmt.Errorf("编译 WAA Realm 宿主: %w", err)
	}
	shard.anchor = anchor
	cx.SetAnchorGlobal(anchor)
	if err := shard.initSharedAssets(); err != nil {
		cx.Close()
		shard.cx = nil
		return err
	}
	cx.ShrinkGC()
	return nil
}

// initSharedAssets 在分片锚点 Realm 中编译只读宿主脚本、解析共享形状表并登记无状态 Go 原生函数
func (shard *waaShard) initSharedAssets() error {
	cx := shard.cx
	anchor := shard.anchor
	var err error
	if shard.installDOM, err = handleOf(cx.Evaluate(anchor, domJavaScript, hostScriptName, 1)); err != nil {
		return fmt.Errorf("编译 WAA DOM 宿主: %w", err)
	}
	if shard.installHost, err = handleOf(cx.Evaluate(anchor, hostJavaScript, hostScriptName, 1)); err != nil {
		return fmt.Errorf("编译 WAA Realm 宿主: %w", err)
	}
	if shard.buildHost, err = handleOf(cx.Evaluate(anchor, smHostJavaScript, hostScriptName, 1)); err != nil {
		return fmt.Errorf("编译 WAA 宿主接口: %w", err)
	}
	if shard.controlsFactory, err = handleOf(cx.Evaluate(anchor, pageControlsFactoryScript, hostScriptName, 1)); err != nil {
		return fmt.Errorf("编译 WAA 页面操作脚本: %w", err)
	}
	natives, err := cx.NewObject(anchor)
	if err != nil {
		return err
	}
	shard.statelessNatives = natives
	if err := cx.InstallHostNatives(natives); err != nil {
		return err
	}
	for name, native := range statelessHostNatives() {
		fn, err := cx.NewFunction(anchor, name, native.arity, native.call)
		if err != nil {
			return err
		}
		err = cx.Set(natives, name, mozjs.Object(fn))
		cx.Release(fn)
		if err != nil {
			return err
		}
	}
	shape, err := firefoxShape()
	if err != nil {
		return fmt.Errorf("读取 Firefox 形状表: %w", err)
	}
	initShapeFn, err := handleOf(cx.Evaluate(anchor, shardShapeInitScript, hostScriptName, 1))
	if err != nil {
		return fmt.Errorf("编译 WAA DOM 宿主: %w", err)
	}
	defer cx.Release(initShapeFn)
	shapeJSON := strings.Join(shape.parts, closurePlaceholder)
	shapeVal, err := handleOf(cx.Call(initShapeFn, 0, mozjs.String(shapeJSON), mozjs.String(shape.names), mozjs.Object(natives)))
	if err != nil {
		return fmt.Errorf("读取 Firefox 形状表: %w", err)
	}
	shard.shape = shapeVal
	return nil
}

// closurePlaceholder 是分片共享形状表中的占位名，各账户顶层 Realm 按各自随机名替换
const closurePlaceholder = "closure_lm_0"

// shardShapeInitScript 在分片锚点 Realm 中解析一次只读形状表并挂载按需懒加载的 defaults/members/iface
const shardShapeInitScript = `(shapeJSON, shapeDefaultsJSON, natives) => {
  'use strict';
  const parseJSON = JSON.parse;
  const defineProperty = Object.defineProperty;
  const shape = parseJSON(shapeJSON);
  const defaults = shape.defaults;
  for (const name of parseJSON(shapeDefaultsJSON)) {
    defineProperty(defaults, name, {
      configurable: true,
      enumerable: true,
      get() {
        const value = parseJSON(natives.shapeEntry('defaults', name));
        defineProperty(defaults, name, { configurable: true, enumerable: true, writable: true, value });
        return value;
      },
    });
  }
  const members = new Map();
  shape.members = name => {
    let value = members.get(name);
    if (!value) members.set(name, value = parseJSON(natives.shapeEntry('pr', name)));
    return value;
  };
  const ifaces = new Map();
  shape.iface = name => {
    let value = ifaces.get(name);
    if (!value) {
      const raw = natives.shapeEntry('iface', name);
      if (!raw) return undefined;
      ifaces.set(name, value = parseJSON(raw));
    }
    return value;
  };
  shape.ancestors = Object.create(null);
  return shape;
}`

// syncVMReadyLocked 在持有 shard.mu 时同步 vm 在 shard.ready 堆中的位置
func (shard *waaShard) syncVMReadyLocked(vm *eventLoop) {
	if vm.closed || len(vm.tasks) == 0 {
		if vm.heapIdx >= 0 {
			heap.Remove(&shard.ready, vm.heapIdx)
		}
		return
	}
	head := vm.tasks[0]
	started := max(head.at, vm.last)
	vm.heapReadyAt = started + clockLead(head.limit, head.pace)
	vm.heapSeq = head.seq
	if vm.heapIdx < 0 {
		heap.Push(&shard.ready, vm)
	} else {
		heap.Fix(&shard.ready, vm.heapIdx)
	}
}

func (shard *waaShard) signalWake() {
	select {
	case shard.wake <- struct{}{}:
	default:
	}
}

// drainDispatchables 逐条取出后台异步完成任务，先按所属 VM 激活宿主状态与时钟再执行回调、微任务与任务收尾
// 所属 VM 已关闭时以 shuttingDown 中止释放任务，不触发回调；队列为空时无锁快返
func (shard *waaShard) drainDispatchables(lastBusy *time.Time, idleGCDone, longIdleGCDone, needMaybeGC *bool) {
	for {
		shard.hasDispatchable.Store(false)
		vmID, ok := shard.cx.PeekDispatchable()
		if !ok {
			return
		}
		shard.hasDispatchable.Store(true)
		if vmID == 0 {
			shard.cx.RunNextDispatchable(false)
			continue
		}
		var vm *eventLoop
		var started float64
		shard.mu.Lock()
		for candidate := range shard.vms {
			if candidate.vmID == vmID && !candidate.closed {
				vm = candidate
				vm.running = true
				started = max(mozjs.Now(), candidate.last)
				break
			}
		}
		shard.mu.Unlock()
		if vm == nil {
			shard.cx.RunNextDispatchable(true)
			continue
		}
		if wait := started - mozjs.Now(); wait > 0 {
			time.Sleep(time.Duration(wait * float64(time.Millisecond)))
		}
		if shard.activeVM != vm {
			if vm.activate != nil {
				vm.activate()
			}
			shard.activeVM = vm
		} else {
			shard.cx.ClearInterrupt()
		}
		shard.busy.Store(true)
		mozjs.SetClock(started, taskPace(), math.Inf(1))
		shard.cx.RunNextDispatchable(false)
		if vm.afterTask != nil {
			vm.afterTask()
		}
		clockEnd := mozjs.Clock()
		shard.busy.Store(false)
		*needMaybeGC = true
		*lastBusy = time.Now()
		*idleGCDone = false
		*longIdleGCDone = false
		shard.mu.Lock()
		vm.last = clockEnd
		vm.running = false
		if len(vm.tasks) > 0 {
			shard.syncVMReadyLocked(vm)
		}
		shard.mu.Unlock()
	}
}

// run 是分片专属的 OS 线程主循环：锁定线程确保 JSContext 全程单线程访问并在退出前同线程销毁
// 每轮先排空后台异步任务与 closing 队列，再按最小堆调度到期任务，空载后依次按 5 min / 30 min 触发普通与收缩 GC
func (shard *waaShard) run() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(shard.exited)

	if err := shard.initOnThread(); err != nil {
		shard.initErr = err
		close(shard.inited)
		shard.drainAllOnFail()
		return
	}
	close(shard.inited)

	var timer *time.Timer
	var idleTimer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		if idleTimer != nil {
			idleTimer.Stop()
		}
	}()
	lastBusy := time.Now()
	idleGCDone := true
	longIdleGCDone := true
	needMaybeGC := false

	for {
		shard.drainDispatchables(&lastBusy, &idleGCDone, &longIdleGCDone, &needMaybeGC)
		shard.mu.Lock()
		if len(shard.closing) > 0 {
			closing := shard.closing
			shard.closing = nil
			shard.mu.Unlock()
			for _, vm := range closing {
				if shard.activeVM == vm {
					shard.activeVM = nil
					shard.cx.SetActiveVM(0)
					shard.cx.SetMicrotaskReporter(0)
					shard.cx.SetTrustedTypes(0, false)
					shard.cx.ClearRejections()
				}
				if vm.cleanup != nil {
					vm.cleanup()
				}
				close(vm.exited)
			}
			shard.pool.mu.Lock()
			shard.mu.Lock()
			for _, vm := range closing {
				delete(shard.vms, vm)
			}
			empty := len(shard.vms) == 0 && len(shard.closing) == 0
			if empty {
				shard.closed = true
				close(shard.done)
				for i, s := range shard.pool.shards {
					if s == shard {
						shard.pool.shards = append(shard.pool.shards[:i], shard.pool.shards[i+1:]...)
						break
					}
				}
			} else {
				shard.needCloseGC = true
			}
			shard.mu.Unlock()
			shard.pool.mu.Unlock()
			if empty {
				shard.cx.Close()
				shard.cx = nil
				return
			}
			continue
		}

		// 清理队首已取消的任务并校准最早可执行时刻
		for len(shard.ready) > 0 {
			vm := shard.ready[0]
			for len(vm.tasks) > 0 && vm.tasks[0].halt != nil && *vm.tasks[0].halt {
				heap.Pop(&vm.tasks)
			}
			if vm.closed || len(vm.tasks) == 0 {
				heap.Pop(&shard.ready)
				continue
			}
			head := vm.tasks[0]
			started := max(head.at, vm.last)
			readyAt := started + clockLead(head.limit, head.pace)
			if readyAt != vm.heapReadyAt || head.seq != vm.heapSeq {
				vm.heapReadyAt = readyAt
				vm.heapSeq = head.seq
				heap.Fix(&shard.ready, 0)
				continue
			}
			break
		}

		if len(shard.ready) == 0 {
			if shard.needCloseGC {
				shard.needCloseGC = false
				needMaybeGC = false
				shard.mu.Unlock()
				// VM 关闭后仅做保留 JIT 的普通 GC，避免丢弃同分片兄弟账户的热 JIT 代码
				shard.cx.GC()
				shard.lastGC = time.Now()
				continue
			}
			if needMaybeGC {
				needMaybeGC = false
				shard.mu.Unlock()
				// 在任务批次结束后、进入空闲前检查共享 Zone 堆阈值，既不计入 VM 时钟也不打断交互连发
				shard.busy.Store(true)
				shard.cx.MaybeGC()
				shard.busy.Store(false)
				continue
			}
			shard.mu.Unlock()
			var gcWait time.Duration
			if !longIdleGCDone && time.Until(lastBusy.Add(longIdleGCDelay)) <= 0 {
				// 连续空闲满 longIdleGCDelay 后执行收缩 GC，丢弃 JIT 代码并归还空闲内存
				shard.cx.ShrinkGC()
				shard.lastGC = time.Now()
				idleGCDone = true
				longIdleGCDone = true
				continue
			}
			if !idleGCDone {
				gcWait = time.Until(lastBusy.Add(idleGCDelay))
				if gcWait <= 0 {
					shard.cx.GC()
					shard.lastGC = time.Now()
					idleGCDone = true
					continue
				}
			}
			if !longIdleGCDone {
				wait := time.Until(lastBusy.Add(longIdleGCDelay))
				if gcWait == 0 || wait < gcWait {
					gcWait = wait
				}
			}
			if gcWait > 0 {
				if idleTimer == nil {
					idleTimer = time.NewTimer(gcWait)
				} else {
					idleTimer.Reset(gcWait)
				}
				select {
				case <-idleTimer.C:
				case <-shard.wake:
					idleTimer.Stop()
				case <-shard.done:
					idleTimer.Stop()
					return
				}
				continue
			}
			select {
			case <-shard.wake:
			case <-shard.done:
				return
			}
			continue
		}

		vm := shard.ready[0]
		next := vm.tasks[0]
		started := max(next.at, vm.last)
		if wait := vm.heapReadyAt - mozjs.Now(); wait > 0 {
			if needMaybeGC {
				needMaybeGC = false
				shard.mu.Unlock()
				shard.busy.Store(true)
				shard.cx.MaybeGC()
				shard.busy.Store(false)
				continue
			}
			shard.mu.Unlock()
			if timer == nil {
				timer = time.NewTimer(time.Duration(wait * float64(time.Millisecond)))
			} else {
				timer.Reset(time.Duration(wait * float64(time.Millisecond)))
			}
			select {
			case <-timer.C:
			case <-shard.wake:
				timer.Stop()
			case <-shard.done:
				timer.Stop()
				return
			}
			continue
		}

		heap.Pop(&vm.tasks)
		vm.running = true
		shard.syncVMReadyLocked(vm)
		shard.mu.Unlock()

		if shard.activeVM != vm {
			if vm.activate != nil {
				vm.activate()
			}
			shard.activeVM = vm
		} else {
			shard.cx.ClearInterrupt()
		}

		if next.host {
			next.job()
			shard.mu.Lock()
			vm.running = false
			shard.mu.Unlock()
			continue
		}
		pace := next.pace
		if pace == 0 {
			pace = taskPace()
		}
		limit := math.Inf(1)
		if next.limit > 0 {
			limit = next.limit
		}
		var clockEnd float64
		shard.busy.Store(true)
		if next.customRun != nil {
			clockEnd = next.customRun(started, pace, limit)
		} else {
			mozjs.SetClock(started, pace, limit)
			next.job()
			if vm.afterTask != nil {
				vm.afterTask()
			}
			clockEnd = mozjs.Clock()
		}
		shard.busy.Store(false)
		needMaybeGC = true
		lastBusy = time.Now()
		idleGCDone = false
		longIdleGCDone = false
		shard.mu.Lock()
		vm.last = clockEnd
		if len(next.rest) > 0 && (next.halt == nil || !*next.halt) && !vm.closed && !shard.closed {
			step := next.rest[0]
			shard.seq++
			heap.Push(&vm.tasks, &task{
				at:        started + milliseconds(step.after),
				seq:       shard.seq,
				job:       step.job,
				customRun: step.customRun,
				pace:      step.pace,
				limit:     stepLimit(step, next.rest[1:]),
				rest:      next.rest[1:],
				halt:      step.halt,
			})
		}
		vm.running = false
		if len(vm.tasks) > 0 {
			shard.syncVMReadyLocked(vm)
		}
		shard.mu.Unlock()
	}
}

// drainAllOnFail 在分片初始化失败时按 shardPool.mu -> waaShard.mu 锁序摘除分片，并唤醒全部已登记 VM 的 exited
func (shard *waaShard) drainAllOnFail() {
	shard.pool.mu.Lock()
	shard.mu.Lock()
	shard.closed = true
	close(shard.done)
	for i, s := range shard.pool.shards {
		if s == shard {
			shard.pool.shards = append(shard.pool.shards[:i], shard.pool.shards[i+1:]...)
			break
		}
	}
	var all []*eventLoop
	for vm := range shard.vms {
		all = append(all, vm)
	}
	shard.vms = nil
	shard.closing = nil
	shard.mu.Unlock()
	shard.pool.mu.Unlock()
	for _, vm := range all {
		close(vm.exited)
	}
}

// statelessHostNatives 返回与账户状态无关、在分片内所有 VM 共用的 10 个 Go 原生函数
func statelessHostNatives() map[string]hostNative {
	return map[string]hostNative{
		"decodeDataImage": {1, func(call *mozjs.Call) error {
			data, _ := json.Marshal(decodeDataImage(call.ArgString(0)))
			call.Return(mozjs.String(string(data)))
			return nil
		}},
		"decodeBlobImage": {2, func(call *mozjs.Call) error {
			raw, _ := call.ArgBytes(0)
			data, _ := json.Marshal(decodeBlobImage(raw, call.ArgString(1)))
			call.Return(mozjs.String(string(data)))
			return nil
		}},
		"digest": {2, func(call *mozjs.Call) error {
			data, _ := call.ArgBytes(1)
			call.ReturnBytes(digestBytes(call.ArgString(0), data))
			return nil
		}},
		"encodingName": {1, func(call *mozjs.Call) error {
			call.Return(mozjs.String(encodingName(call.ArgString(0))))
			return nil
		}},
		"decodeText": {3, func(call *mozjs.Call) error {
			data, _ := call.ArgBytes(1)
			text, err := decodeText(call.ArgString(0), data, call.Arg(2).Bool)
			if err != nil {
				// 返回 null 由调用方在目标 Realm 构造对应 TypeError，避免跨 Realm 错误原型不一致
				call.Return(mozjs.Null())
				return nil
			}
			call.Return(mozjs.String(text))
			return nil
		}},
		"parseURL": {2, func(call *mozjs.Call) error {
			var base *string
			if value := call.Arg(1); value.Kind == mozjs.KindString {
				base = &value.String
			}
			call.Return(urlJSON(parseURL(call.ArgString(0), base)))
			return nil
		}},
		"updateURL": {3, func(call *mozjs.Call) error {
			call.Return(urlJSON(updateURL(call.ArgString(0), call.ArgString(1), call.ArgString(2))))
			return nil
		}},
		"randomUUID": {0, func(call *mozjs.Call) error {
			call.Return(mozjs.String(randomUUID()))
			return nil
		}},
		"randomBytes": {1, func(call *mozjs.Call) error {
			data := make([]byte, max(0, int(call.ArgNumber(0))))
			_, _ = cryptorand.Read(data)
			call.ReturnBytes(data)
			return nil
		}},
		"shapeEntry": {2, func(call *mozjs.Call) error {
			shape, err := firefoxShape()
			if err != nil {
				return err
			}
			var entries map[string]string
			switch call.ArgString(0) {
			case "pr":
				entries = shape.members
			case "iface":
				entries = shape.ifaces
			default:
				entries = shape.defaults
			}
			call.Return(mozjs.String(entries[call.ArgString(1)]))
			return nil
		}},
	}
}
