package app

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 使用真实账户池和调度队列，所有账户只在内存中存在，不启动浏览器或连接上游。
func neonFixture(ids ...string) (*trackedService, aistudio.AccountSelection) {
	model := aistudio.Model{ID: neonModel, Methods: []string{"generateContent"}}
	var accounts []*aistudio.Account
	workers := &accountWorkerManager{accounts: make(map[string]*accountWorker), dispatch: newDispatchQueue()}
	for _, id := range ids {
		accounts = append(accounts, &aistudio.Account{ID: id, Config: aistudio.DefaultAccountConfig(id), State: aistudio.AccountReady,
			BenefitTier: aistudio.BenefitTierPro, Models: []aistudio.Model{model}})
		w := &accountWorker{id: id, worker: &stubManagedWorker{NativeWorker: &aistudio.NativeWorker{}}}
		w.warm.Store(true)
		workers.accounts[id] = w
	}
	workers.pool = aistudio.NewAccountPool(accounts, 2)
	return &trackedService{pool: workers.pool, workers: workers, requests: &requestRegistry{firstEvents: newFirstEventStats()}},
		aistudio.AccountSelection{ModelID: neonModel, Method: "generateContent"}
}

func neonLease(t *testing.T, svc *trackedService, sel aistudio.AccountSelection, want string) *aistudio.AccountLease {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	lease, err := svc.acquireWarmLease(ctx, sel, false, new(int), new(time.Duration))
	if err != nil || lease == nil {
		t.Fatalf("expected %s, lease error %v", want, err)
	}
	if lease.Account().ID != want {
		t.Fatalf("picked %s, want %s", lease.Account().ID, want)
	}
	return lease
}

func TestNeonRoutingRoundRobin(t *testing.T) {
	svc, sel := neonFixture("a", "b", "c")
	svc.requests.neon.observe("a", time.Now(), 55*time.Second, true)
	for _, want := range []string{"b", "c", "b", "c"} {
		_ = neonLease(t, svc, sel, want).Release()
	}
	// 偏好、显式指定和模型绑定不应被速度覆盖。
	sel.PreferredAccountID = "a"
	_ = neonLease(t, svc, sel, "a").Release()
	sel.PreferredAccountID, sel.AccountID = "", "a"
	_ = neonLease(t, svc, sel, "a").Release()
	sel.AccountID = ""
	svc.pool.SetModelAccounts(map[string][]string{neonModel: {"a"}})
	_ = neonLease(t, svc, sel, "a").Release()
	svc.pool.SetModelAccounts(nil)
	svc.pool.SetRoutingStrategy("fill-first")
	svc.pool.SetAccountOrder([]string{"a", "b", "c"})
	_ = neonLease(t, svc, sel, "a").Release()
}

func TestNeonRoutingRecovery(t *testing.T) {
	var r neonRouting
	now := time.Now()
	sel := aistudio.AccountSelection{ModelID: neonModel, Method: "generateContent", AllowedAccountIDs: []string{"a", "b"}}
	rank := func(after time.Duration, want uint8) {
		t.Helper()
		if got := r.penalties(sel, now.Add(after))["a"]; got != want {
			t.Fatalf("after %s got %d, want %d", after, got, want)
		}
	}
	r.observe("a", now, 20*time.Second, true)
	rank(0, 0)
	r.observe("a", now, 45*time.Second, false)
	rank(0, 1)
	rank(5*time.Minute, 0)
	r.observe("a", now.Add(time.Minute), 50*time.Second, true)
	r.observe("a", now.Add(2*time.Minute), 2*time.Second, false)
	rank(10*time.Minute, 2)
	rank(11*time.Minute, 0)
	r.observe("a", now.Add(3*time.Minute), 6*time.Second, true)
	rank(3*time.Minute, 0)
	r.observe("a", now, time.Minute, false)
	rank(3*time.Minute, 0)
	r.observe("a", now.Add(time.Hour), time.Minute, true)
	rank(time.Hour, 1)
	sel.ModelID = "other"
	rank(time.Hour, 0)
	sel.ModelID, sel.Channel = neonModel, aistudio.ChannelBuild
	rank(time.Hour, 0)
}

// 回放原请求等待 45 秒，备用账户只等 15 秒就胜出的时间线。
func TestNeonRoutingHedgeReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, sel := neonFixture("a", "b", "c")
		stats := svc.requests.firstEvents
		for range firstEventMinSamples {
			stats.observe(neonModel, "playground", time.Now(), time.Minute)
		}
		primary := &generateAttempt{lease: neonLease(t, svc, sel, "a"), startedAt: time.Now(), unbound: true, done: make(chan struct{})}
		primary.cancel = func() { close(primary.done) }
		policy := firstEventPolicy{hedgeAuto: true}
		makePlan := func() *hedgePlan {
			return svc.planHedge(primary, neonModel, sel, false, map[string]struct{}{"a": {}}, policy)
		}
		plan := makePlan()
		svc.requests.neon.observe("b", time.Now(), time.Minute, false)
		plan.start = func(lease *aistudio.AccountLease, selection aistudio.AccountSelection) *generateAttempt {
			if lease.Account().ID != "c" || time.Since(primary.startedAt) != 45*time.Second {
				t.Fatalf("unexpected backup %s after %s", lease.Account().ID, time.Since(primary.startedAt))
			}
			a := &generateAttempt{lease: lease, hedge: true, startedAt: time.Now(), done: make(chan struct{})}
			go func() {
				<-time.After(15 * time.Second)
				a.firstAt = time.Now()
				close(a.done)
			}()
			return a
		}
		winner := svc.awaitFirstEvent(t.Context(), aistudio.GenerateRequest{ID: "replay"}, neonModel, primary, plan, nil)
		if winner == nil || !winner.hedge || !attemptFinished(primary.done) || svc.hedges.Load() != 0 {
			t.Fatal("backup should win, cancel primary and return hedge slot")
		}
		_ = winner.lease.Release()
		synctest.Wait()
		samples := svc.requests.neon.accounts
		if samples["a"].wait != time.Minute || samples["c"].wait != 15*time.Second {
			t.Fatalf("bad attempt durations %+v", samples)
		}
		plan = makePlan()
		if plan.otherDelay != 15*time.Second || plan.delay != 45*time.Second {
			t.Fatalf("bad follow-up plan %+v", plan)
		}
		if choices, d := plan.candidates(15 * time.Second); len(choices) != 1 || choices[0].allowBusy || d != 15*time.Second || choices[0].selection.Channel != aistudio.ChannelPlayground {
			t.Fatal("early window must only use another idle Playground account")
		}
		if choices, d := plan.candidates(45 * time.Second); len(choices) != 2 || !choices[1].allowBusy || d != 45*time.Second {
			t.Fatal("normal hedge fallback lost")
		}
		svc.requests.neon.observe("a", time.Now(), 46*time.Second, true)
		if makePlan().otherDelay != 12*time.Second {
			t.Fatal("repeated long wait should hedge at 12s")
		}
		if bound := svc.planHedge(primary, neonModel, sel, true, nil, policy); bound.otherDelay != 0 || len(bound.selections) != 1 {
			t.Fatal("fixed account changed")
		}
		policy = firstEventPolicy{hedgeAfter: 75 * time.Second}
		if manual := makePlan(); manual.delay != 75*time.Second || manual.otherDelay != 0 {
			t.Fatal("manual delay changed")
		}
		policy = firstEventPolicy{}
		if makePlan() != nil {
			t.Fatal("off must not hedge")
		}
	})
}

// 第二个账户存在但受绑定限制时，不能在提前窗口内复用主账户的另一个槽位。
func TestNeonRoutingEarlyWindow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bound bool
		want  string
		delay time.Duration
	}{
		{"idle peer", false, "b", 15 * time.Second},
		{"only original", true, "a", 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc, sel := neonFixture("a", "b")
				primary := &generateAttempt{lease: neonLease(t, svc, sel, "a"), startedAt: time.Now(), unbound: true, done: make(chan struct{})}
				primary.cancel = func() { close(primary.done) }
				if tc.bound {
					svc.pool.SetModelAccounts(map[string][]string{neonModel: {"a"}})
				}
				svc.requests.neon.observe("a", time.Now(), time.Minute, false)
				plan := svc.planHedge(primary, neonModel, sel, false, map[string]struct{}{"a": {}}, firstEventPolicy{hedgeAuto: true})
				plan.start = func(lease *aistudio.AccountLease, _ aistudio.AccountSelection) *generateAttempt {
					if elapsed := time.Since(primary.startedAt); elapsed != tc.delay || lease.Account().ID != tc.want {
						t.Fatalf("unexpected backup %s after %s", lease.Account().ID, elapsed)
					}
					backup := &generateAttempt{lease: lease, hedge: true, startedAt: time.Now(), done: make(chan struct{})}
					backup.firstAt = time.Now().Add(time.Second)
					time.AfterFunc(time.Second, func() { close(backup.done) })
					return backup
				}
				winner := svc.awaitFirstEvent(t.Context(), aistudio.GenerateRequest{ID: "early"}, neonModel, primary, plan, nil)
				if winner == nil || !winner.hedge || svc.hedges.Load() != 0 {
					t.Fatal("hedge did not settle")
				}
				_ = winner.lease.Release()
				synctest.Wait()
				if got := svc.requests.neon.accounts[tc.want].wait; got != time.Second {
					t.Fatalf("winner sample = %v", got)
				}
			})
		})
	}
}

func TestNeonRoutingConcurrent(t *testing.T) {
	var r neonRouting
	sel := aistudio.AccountSelection{ModelID: neonModel, Method: "generateContent", AllowedAccountIDs: []string{"a", "b"}}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			for range 50 {
				r.observe("a", time.Now(), time.Duration(i*4+1)*time.Second, true)
				_ = r.penalties(sel, time.Now())
			}
		})
	}
	wg.Wait()
}
