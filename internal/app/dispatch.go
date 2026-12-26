package app

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// dispatchQueue 按到达先后协调取号请求，可用账户重叠的同条件请求按 FIFO 取用共同账户
// mu 保护 waiters 切片及各 dispatchWaiter 的 starting 与 demand 字段
type dispatchQueue struct {
	mu      sync.Mutex
	waiters []*dispatchWaiter
}

// dispatchWaiter 表示一个正在取号的请求，wake 为缓冲 1 的唤醒通道以合并重复信号
type dispatchWaiter struct {
	// key 是请求的模型、方法、能力、资源与是否只用 Playground，相同时请求可以互相替代
	key string
	// accounts 是请求按指定账户、API key 与模型绑定收窄后可用的账户，nil 表示全部账户，空切片表示没有账户可用、不排队
	accounts []string
	wake     chan struct{}
	// starting 表示请求已取得账户、正在等它的 Worker 启动，排在后面的请求不必等它（受 queue.mu 保护）
	starting bool
	// demand 是判断请求此刻能用哪些账户的条件，修改时整体替换（受 queue.mu 保护）
	demand *dispatchDemand
}

// dispatchDemand 是一个取号请求当前的账户条件，建立后只读
type dispatchDemand struct {
	ctx       context.Context
	selection aistudio.AccountSelection
	// failed 是 Worker 启动失败、本请求不再使用的账户
	failed map[string]struct{}
	// cooled 是本请求已等待冷却恢复的时长
	cooled time.Duration
}

func newDispatchQueue() *dispatchQueue {
	return &dispatchQueue{}
}

// dispatchKey 返回可互相替代的请求共用的条件键
func dispatchKey(selection aistudio.AccountSelection) string {
	return strings.Join([]string{
		selection.ModelID, selection.Method, selection.Capability, selection.ResourceID, strconv.FormatBool(selection.PlaygroundOnly),
	}, "\x00")
}

// join 把已收窄账户范围的请求排到末尾
func (queue *dispatchQueue) join(ctx context.Context, selection aistudio.AccountSelection, cooled time.Duration) *dispatchWaiter {
	waiter := &dispatchWaiter{
		key: dispatchKey(selection), accounts: selection.AllowedAccountIDs, wake: make(chan struct{}, 1),
		demand: &dispatchDemand{ctx: ctx, selection: selection, cooled: cooled},
	}
	if selection.AccountID != "" {
		waiter.accounts = []string{}
		if selection.AllowedAccountIDs == nil || slices.Contains(selection.AllowedAccountIDs, selection.AccountID) {
			waiter.accounts = []string{selection.AccountID}
		}
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	queue.waiters = append(queue.waiters, waiter)
	return waiter
}

// update 修改请求的账户条件
func (queue *dispatchQueue) update(waiter *dispatchWaiter, change func(*dispatchDemand)) {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	demand := *waiter.demand
	change(&demand)
	waiter.demand = &demand
}

// demands 返回请求自己与排在它前面、条件相同、未在等 Worker 启动且账户范围重叠的请求的账户条件
func (queue *dispatchQueue) demands(waiter *dispatchWaiter) (own *dispatchDemand, ahead []*dispatchDemand) {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	for _, other := range queue.waiters {
		if other == waiter {
			break
		}
		if other.key == waiter.key && !other.starting && accountsOverlap(other.accounts, waiter.accounts) {
			ahead = append(ahead, other.demand)
		}
	}
	return waiter.demand, ahead
}

// turn 返回请求这一轮要让给前面请求的账户；ok 为 false 表示它此刻能用的账户都要先让给前面的请求
// usable 返回一个请求此刻能用的账户，请求自己没有能用的账户时不排队
func (queue *dispatchQueue) turn(waiter *dispatchWaiter, usable func(*dispatchDemand) []string) (reserved map[string]struct{}, ok bool) {
	own, ahead := queue.demands(waiter)
	if len(ahead) == 0 {
		return nil, true
	}
	free := usable(own)
	if len(free) == 0 {
		return nil, true
	}
	reserved = make(map[string]struct{})
	for _, demand := range ahead {
		for _, accountID := range usable(demand) {
			reserved[accountID] = struct{}{}
		}
		if free = excludeAccountIDs(free, reserved); len(free) == 0 {
			return nil, false
		}
	}
	return reserved, true
}

// accountsOverlap 判断两组可用账户是否有共同的账户，nil 表示全部账户
func accountsOverlap(left, right []string) bool {
	switch {
	case left == nil:
		return right == nil || len(right) > 0
	case right == nil:
		return len(left) > 0
	}
	return slices.ContainsFunc(left, func(accountID string) bool { return slices.Contains(right, accountID) })
}

// setStarting 记录请求是否在等 Worker 启动并唤醒随之轮到取号的请求
func (queue *dispatchQueue) setStarting(waiter *dispatchWaiter, starting bool) {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	waiter.starting = starting
	queue.wakeTurnLocked(waiter.key)
}

// leave 移除请求并唤醒随之轮到取号的请求
func (queue *dispatchQueue) leave(waiter *dispatchWaiter) {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	queue.waiters = slices.DeleteFunc(queue.waiters, func(other *dispatchWaiter) bool { return other == waiter })
	queue.wakeTurnLocked(waiter.key)
}

// wakeHeads 在账户或 Worker 状态变化后唤醒全部轮到取号的请求
func (queue *dispatchQueue) wakeHeads() {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	queue.wakeTurnLocked("")
}

// wakeTurnLocked 唤醒条件为 key（为空表示全部条件）、按账户范围轮到取号的请求，调用方须持有 queue.mu
// 只比较账户范围、单遍扫描；前面的请求此刻用不了共同账户的，由请求自己每隔 schedulingRecheck 的复查发现
func (queue *dispatchQueue) wakeTurnLocked(key string) {
	// claim 按条件记录排在前面、不在等 Worker 启动的请求：anyAccount 表示其中有请求可用全部账户，reserved 是其余请求可用的账户
	type claim struct {
		anyAccount bool
		reserved   map[string]struct{}
	}
	claims := make(map[string]*claim)
	for _, waiter := range queue.waiters {
		if waiter.starting || key != "" && waiter.key != key {
			continue
		}
		ahead := claims[waiter.key]
		if ahead == nil {
			ahead = &claim{}
			claims[waiter.key] = ahead
		}
		switch {
		case waiter.accounts != nil && len(waiter.accounts) == 0:
			waiter.signal()
		case ahead.anyAccount:
		case waiter.accounts == nil:
			waiter.signal()
			ahead.anyAccount = true
		default:
			if slices.ContainsFunc(waiter.accounts, func(accountID string) bool {
				_, taken := ahead.reserved[accountID]
				return !taken
			}) {
				waiter.signal()
			}
			if ahead.reserved == nil {
				ahead.reserved = make(map[string]struct{}, len(waiter.accounts))
			}
			for _, accountID := range waiter.accounts {
				ahead.reserved[accountID] = struct{}{}
			}
		}
	}
}

func (waiter *dispatchWaiter) signal() {
	select {
	case waiter.wake <- struct{}{}:
	default:
	}
}
