package app

import (
	"errors"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

const (
	neonModel  = "gemini-4-neon"
	neonSlow   = 20 * time.Second
	neonLong   = 45 * time.Second
	neonMemory = 30 * time.Minute
)

// neonRouting 按账户 ID 保存近期首事件表现。只影响排序和自动备用请求，不写入额度冷却。
type neonRouting struct {
	mu        sync.Mutex
	accounts  map[string]neonSample
	nextSweep time.Time
}

type neonSample struct {
	at           time.Time
	wait         time.Duration
	repeatedLong bool
}

// observe 只把被取代或超时的等待当作下界，短时间内取消不能证明账户已经恢复。
func (r *neonRouting) observe(id string, at time.Time, wait time.Duration, first bool) {
	if id == "" || wait <= 0 || !first && wait <= neonSlow {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.accounts == nil {
		r.accounts = make(map[string]neonSample)
	}
	if !at.Before(r.nextSweep) {
		for key, sample := range r.accounts {
			if at.Sub(sample.at) >= neonMemory {
				delete(r.accounts, key)
			}
		}
		r.nextSweep = at.Add(neonMemory)
	}
	prev := r.accounts[id]
	if at.Before(prev.at) {
		return
	}
	r.accounts[id] = neonSample{
		at: at, wait: wait,
		repeatedLong: wait >= neonLong && prev.wait >= neonLong && at.Sub(prev.at) < neonMemory,
	}
}

// penalties 不排除任何账户。降权到期后随正常轮询重试，无需额外发探测请求。
func (r *neonRouting) penalties(sel aistudio.AccountSelection, now time.Time) map[string]uint8 {
	if sel.ModelID != neonModel || sel.Method != "generateContent" || len(sel.Models) != 0 ||
		sel.Channel == aistudio.ChannelBuild || sel.AccountID != "" || sel.ResourceID != "" || len(sel.AllowedAccountIDs) < 2 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var penalties map[string]uint8
	for _, id := range sel.AllowedAccountIDs {
		s := r.accounts[id]
		var rank uint8
		switch {
		case s.repeatedLong && now.Sub(s.at) < 10*time.Minute:
			rank = 2
		case s.wait > neonSlow && now.Sub(s.at) < 5*time.Minute:
			rank = 1
		default:
			continue
		}
		if penalties == nil {
			penalties = make(map[string]uint8)
		}
		penalties[id] = rank
	}
	return penalties
}

// otherDelay 仅提前尝试其他空闲账户。同账户重发仍等模型阈值，避免额外挤占原账户。
func (r *neonRouting) otherDelay(primary *generateAttempt, baseline time.Duration, now time.Time) time.Duration {
	if !neonAttempt(primary) || !primary.unbound {
		return baseline
	}
	r.mu.Lock()
	s, ok := r.accounts[primary.lease.Account().ID]
	r.mu.Unlock()
	if !ok || now.Sub(s.at) >= neonMemory {
		return baseline
	}
	if s.repeatedLong {
		return min(baseline, 12*time.Second)
	}
	if s.wait > neonSlow {
		return min(baseline, 15*time.Second)
	}
	// 给近期正常返回的账户留 5 秒余量，避免刚好在上次首字时间重复发出请求。
	return min(baseline, max(15*time.Second, s.wait+5*time.Second))
}

func neonAttempt(a *generateAttempt) bool {
	return a.lease.ModelID() == neonModel && a.lease.Channel() == aistudio.ChannelPlayground &&
		len(a.selection.Models) == 0 && !a.replyTool && !a.interaction.IsAgent()
}

// completed 只读已完成一方的结果。另一方尚未结束时只能用它自己的开始时间推算等待下界。
func (r *neonRouting) completed(a, other *generateAttempt) {
	if !neonAttempt(a) {
		return
	}
	id := a.lease.Account().ID
	if a.err != nil {
		var timeout *firstEventTimeoutError
		if errors.As(a.err, &timeout) {
			r.observe(id, a.startedAt.Add(timeout.timeout), timeout.timeout, false)
		}
		return
	}
	r.observe(id, a.firstAt, a.firstAt.Sub(a.startedAt), true)
	if other != nil && neonAttempt(other) && other.lease.Account().ID != id && !attemptFinished(other.done) {
		r.observe(other.lease.Account().ID, a.firstAt, a.firstAt.Sub(other.startedAt), false)
	}
}
