package app

import (
	"context"
	"sync"
)

// startupLimiter 限制同时启动的 Worker 数，支持运行期动态调整上限（下调不影响已在途的启动）
// mu 保护全部字段；waiting 计入普通等待者与所有预约（reserved 之和），changed 用于广播唤醒
// 优先级：普通启动仅需 active < limit；临时页面载入还需除自身预约外无其他普通等待者或预约
type startupLimiter struct {
	mu       sync.Mutex
	limit    int
	active   int
	waiting  int
	reserved map[string]int
	changed  chan struct{}
}

// setLimit 调整同时启动上限并广播唤醒等待者
func (limiter *startupLimiter) setLimit(limit int) {
	limiter.mu.Lock()
	limiter.limit = limit
	limiter.notifyLocked()
	limiter.mu.Unlock()
}

func (limiter *startupLimiter) currentLimit() int {
	limiter.mu.Lock()
	limit := limiter.limit
	limiter.mu.Unlock()
	return limit
}

// acquire 等待一个启动名额，ctx 取消时返回其错误
// temporary 非空表示该账户的临时页面载入，仅当除自身预约外无其他普通等待者时才放行
func (limiter *startupLimiter) acquire(ctx context.Context, temporary string) error {
	low := temporary != ""
	counted := false
	for {
		limiter.mu.Lock()
		if limiter.active < limiter.limit && (!low || limiter.waiting == limiter.reserved[temporary]) {
			limiter.active++
			if counted {
				limiter.waiting--
				limiter.notifyLocked()
			}
			limiter.mu.Unlock()
			return nil
		}
		if !low && !counted {
			limiter.waiting++
			counted = true
		}
		if limiter.changed == nil {
			limiter.changed = make(chan struct{})
		}
		changed := limiter.changed
		limiter.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			if counted {
				limiter.mu.Lock()
				limiter.waiting--
				limiter.notifyLocked()
				limiter.mu.Unlock()
			}
			return ctx.Err()
		}
	}
}

// startupReservation 是常驻或按需启动登记后、取得启动名额前对名额的预约
type startupReservation struct {
	limiter   *startupLimiter
	accountID string
	once      sync.Once
}

// reserve 为账户预约一个启动名额，预约释放前阻止其他账户的临时页面载入抢占名额
// 调用方须调用返回对象的 release 归还预约（可安全重复调用）
func (limiter *startupLimiter) reserve(accountID string) *startupReservation {
	limiter.mu.Lock()
	limiter.waiting++
	if limiter.reserved == nil {
		limiter.reserved = make(map[string]int)
	}
	limiter.reserved[accountID]++
	limiter.mu.Unlock()
	return &startupReservation{limiter: limiter, accountID: accountID}
}

// release 结束预约并唤醒等待者，重复调用无效
func (reservation *startupReservation) release() {
	reservation.once.Do(func() {
		limiter := reservation.limiter
		limiter.mu.Lock()
		limiter.waiting--
		if limiter.reserved[reservation.accountID]--; limiter.reserved[reservation.accountID] == 0 {
			delete(limiter.reserved, reservation.accountID)
		}
		limiter.notifyLocked()
		limiter.mu.Unlock()
	})
}

// release 归还一个启动名额并唤醒等待者
func (limiter *startupLimiter) release() {
	limiter.mu.Lock()
	limiter.active--
	limiter.notifyLocked()
	limiter.mu.Unlock()
}

// notifyLocked 关闭并清空 changed 以广播唤醒全部等待者，调用方须持有 limiter.mu
func (limiter *startupLimiter) notifyLocked() {
	if limiter.changed != nil {
		close(limiter.changed)
		limiter.changed = nil
	}
}
