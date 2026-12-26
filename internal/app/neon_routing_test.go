package app

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 使用真实账户池和调度队列，所有账户只在内存中存在，不启动浏览器或连接上游。
func neonFixture(ids ...string) (*trackedService, aistudio.AccountSelection) {
	models := []aistudio.Model{
		{ID: neonModel, Methods: []string{"generateContent"}},
		{ID: "gemini-4-hydrogen", Methods: []string{"generateContent"}},
	}
	var accounts []*aistudio.Account
	workers := &accountWorkerManager{accounts: make(map[string]*accountWorker), dispatch: newDispatchQueue()}
	for _, id := range ids {
		accounts = append(accounts, &aistudio.Account{ID: id, Config: aistudio.DefaultAccountConfig(id), State: aistudio.AccountReady,
			BenefitTier: aistudio.BenefitTierPro, Models: models})
		w := &accountWorker{id: id, worker: &stubManagedWorker{NativeWorker: &aistudio.NativeWorker{}}}
		w.warm.Store(true)
		workers.accounts[id] = w
	}
	workers.pool = aistudio.NewAccountPool(accounts, 2)
	svc := &trackedService{pool: workers.pool, workers: workers, requests: &requestRegistry{firstEvents: newFirstEventStats()}}
	setTestRouting(svc, config.RoutingNeonAdaptive)
	return svc, aistudio.AccountSelection{ModelID: neonModel, Method: "generateContent"}
}

func setTestRouting(svc *trackedService, strategy string) {
	cfg := config.Default()
	cfg.RoutingStrategy = strategy
	cfg.FirstEventHedge = "auto"
	cfg.FirstEventHedgeModels = neonModel
	admin := runtimeAdmin{pool: svc.pool}
	admin.ApplyAccountSelection(cfg)
	svc.ApplyHotConfig(cfg)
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
	setTestRouting(svc, config.RoutingFillFirst)
	svc.pool.SetAccountOrder([]string{"a", "b", "c"})
	_ = neonLease(t, svc, sel, "a").Release()
}

func TestNeonStrategyModelIsolation(t *testing.T) {
	svc, neon := neonFixture("a", "b", "c")
	other := neon
	other.ModelID = "gemini-4-hydrogen"
	svc.requests.neon.observe("a", time.Now(), 55*time.Second, true)
	for i, want := range []string{"a", "b", "c", "a", "b", "c"} {
		_ = neonLease(t, svc, other, want).Release()
		_ = neonLease(t, svc, neon, []string{"b", "c"}[i%2]).Release()
	}
	setTestRouting(svc, config.RoutingRoundRobin)
	_ = neonLease(t, svc, neon, "a").Release()
}

func TestNeonStrategyHotSwitch(t *testing.T) {
	svc, sel := neonFixture("a", "b")
	svc.requests.neon.observe("a", time.Now(), time.Minute, true)
	first := neonLease(t, svc, sel, "b")
	_ = first.Release()
	setTestRouting(svc, config.RoutingRoundRobin)
	primary := &generateAttempt{lease: neonLease(t, svc, sel, "a"), unbound: true}
	defer primary.lease.Release()
	plan := func() *hedgePlan {
		return svc.planHedge(primary, neonModel, sel, false, map[string]struct{}{"a": {}}, svc.currentFirstEventPolicy())
	}
	if plan() != nil {
		t.Fatal("normal rotation must wait for p95 samples")
	}
	setTestRouting(svc, config.RoutingNeonAdaptive)
	if p := plan(); p == nil || p.delay != 30*time.Second {
		t.Fatalf("adaptive cold plan = %+v", p)
	}
	for range firstEventMinSamples {
		svc.requests.firstEvents.observe(neonModel, "playground", time.Now(), 80*time.Second)
	}
	for _, strategy := range []string{config.RoutingFillFirst, config.RoutingRoundRobin} {
		setTestRouting(svc, strategy)
		if p := plan(); p == nil || p.delay != 80*time.Second {
			t.Fatalf("%s: expected raw p95 with no early window, got %+v", strategy, p)
		}
	}
	setTestRouting(svc, config.RoutingNeonAdaptive)
	if p := plan(); p == nil || p.delay != 30*time.Second {
		t.Fatalf("adaptive warm plan = %+v", p)
	}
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

// TestNeonRoutingHedgeReplay 核对两次尝试分别计时，慢账户记录只影响排序。
func TestNeonRoutingHedgeReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, sel := neonFixture("a", "b", "c")
		stats := svc.requests.firstEvents
		for range firstEventMinSamples {
			stats.observe(neonModel, "playground", time.Now(), time.Minute)
		}
		primary := &generateAttempt{lease: neonLease(t, svc, sel, "a"), startedAt: time.Now(), unbound: true, done: make(chan struct{})}
		primary.cancel = func() { close(primary.done) }
		policy := svc.currentFirstEventPolicy()
		makePlan := func() *hedgePlan {
			return svc.planHedge(primary, neonModel, sel, false, map[string]struct{}{"a": {}}, policy)
		}
		plan := makePlan()
		svc.requests.neon.observe("b", time.Now(), time.Minute, false)
		plan.start = func(lease *aistudio.AccountLease, selection aistudio.AccountSelection) *generateAttempt {
			if lease.Account().ID != "c" || time.Since(primary.startedAt) != 30*time.Second {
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
		if samples["a"].wait != 45*time.Second || samples["c"].wait != 15*time.Second {
			t.Fatalf("bad attempt durations %+v", samples)
		}
		svc.requests.neon.observe("a", time.Now(), 46*time.Second, true)
		if plan = makePlan(); plan.delay != 30*time.Second || len(plan.selections) != 2 || plan.selections[0].allowBusy || !plan.selections[1].allowBusy {
			t.Fatalf("slow history changed the configured delay or candidate order: %+v", plan)
		}
		if bound := svc.planHedge(primary, neonModel, sel, true, nil, policy); bound.delay != 30*time.Second || len(bound.selections) != 1 {
			t.Fatal("fixed account changed")
		}
		policy.hedgeAuto, policy.hedgeAfter = false, 75*time.Second
		if manual := makePlan(); manual.delay != 75*time.Second {
			t.Fatal("manual delay changed")
		}
		policy = firstEventPolicy{}
		if makePlan() != nil {
			t.Fatal("off must not hedge")
		}
	})
}

// TestNeonRoutingConfiguredDelay 使用虚拟时钟核对实际发出备用请求的时间。
func TestNeonRoutingConfiguredDelay(t *testing.T) {
	for _, tc := range []struct {
		name     string
		bound    bool
		lastWait time.Duration
		fastP95  bool
		want     string
		seconds  int
	}{
		{"idle peer", false, time.Minute, false, "b", 30},
		{"fast account", false, 4 * time.Second, false, "b", 30},
		{"fast p95", false, 4 * time.Second, true, "b", 40},
		{"repeated slow account", false, time.Minute, true, "b", 30},
		{"only original", true, time.Minute, false, "a", 37},
		{"short custom delay", false, time.Minute, false, "b", 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc, sel := neonFixture("a", "b")
				primary := &generateAttempt{lease: neonLease(t, svc, sel, "a"), startedAt: time.Now(), unbound: true, done: make(chan struct{})}
				primary.cancel = func() { close(primary.done) }
				if tc.bound {
					svc.pool.SetModelAccounts(map[string][]string{neonModel: {"a"}})
				}
				cfg := config.Default()
				cfg.RoutingStrategy, cfg.FirstEventHedge = config.RoutingNeonAdaptive, config.FirstEventHedgeAuto
				cfg.NeonHedgeSeconds = tc.seconds
				svc.ApplyHotConfig(cfg)
				svc.requests.neon.observe("a", time.Now().Add(-time.Minute), tc.lastWait, true)
				svc.requests.neon.observe("a", time.Now(), tc.lastWait, true)
				if tc.fastP95 {
					for range firstEventMinSamples {
						svc.requests.firstEvents.observe(neonModel, "playground", time.Now(), 4*time.Second)
					}
				}
				plan := svc.planHedge(primary, neonModel, sel, false, map[string]struct{}{"a": {}}, svc.currentFirstEventPolicy())
				plan.start = func(lease *aistudio.AccountLease, _ aistudio.AccountSelection) *generateAttempt {
					if elapsed := time.Since(primary.startedAt); elapsed != time.Duration(tc.seconds)*time.Second || lease.Account().ID != tc.want {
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

func TestNeonHedgeSwitch(t *testing.T) {
	svc, sel := neonFixture("a", "b")
	primary := &generateAttempt{lease: neonLease(t, svc, sel, "a"), unbound: true}
	defer primary.lease.Release()
	cfg := config.Default()
	cfg.RoutingStrategy = config.RoutingNeonAdaptive
	cfg.NeonHedgeEnabled = false
	cfg.NeonHedgeSeconds = 48
	for _, mode := range []string{"auto", "9"} {
		cfg.FirstEventHedge = mode
		svc.ApplyHotConfig(cfg)
		policy := svc.currentFirstEventPolicy()
		if svc.planHedge(primary, neonModel, sel, false, nil, policy) != nil {
			t.Fatalf("Neon switch off, global mode %s", mode)
		}
		if mode == "9" {
			if delay, ok := svc.hedgeDelay("other", "playground", policy); !ok || delay != 9*time.Second {
				t.Fatal("Neon switch affected other models")
			}
		}
	}
	cfg.NeonHedgeEnabled, cfg.FirstEventHedge = true, "auto"
	cfg.FirstEventHedgeModels = "other"
	svc.ApplyHotConfig(cfg)
	if svc.canHedge(aistudio.GenerateRequest{}, false, neonModel) {
		t.Fatal("model filter bypassed")
	}
	cfg.FirstEventHedgeModels = neonModel
	svc.ApplyHotConfig(cfg)
	if plan := svc.planHedge(primary, neonModel, sel, false, nil, svc.currentFirstEventPolicy()); plan == nil || plan.delay != 48*time.Second {
		t.Fatalf("saved wait after enabling: %+v", plan)
	}
}

func TestNeonPrimaryBeforeDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc, sel := neonFixture("a", "b")
		primary := &generateAttempt{lease: neonLease(t, svc, sel, "a"), unbound: true, startedAt: time.Now(), done: make(chan struct{})}
		defer primary.lease.Release()
		plan := svc.planHedge(primary, neonModel, sel, false, map[string]struct{}{"a": {}}, svc.currentFirstEventPolicy())
		plan.start = func(*aistudio.AccountLease, aistudio.AccountSelection) *generateAttempt {
			t.Fatal("unexpected backup before 30s")
			return nil
		}
		time.AfterFunc(29*time.Second, func() { primary.firstAt = time.Now(); close(primary.done) })
		if got := svc.awaitFirstEvent(t.Context(), aistudio.GenerateRequest{}, neonModel, primary, plan, nil); got != primary || svc.hedges.Load() != 0 {
			t.Fatal("primary should finish alone")
		}
	})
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
