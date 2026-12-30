package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func stallLease(t *testing.T, svc *trackedService, sel aistudio.AccountSelection, id string) *aistudio.AccountLease {
	t.Helper()
	sel.AccountID = id
	lease, _, err := svc.pool.TryAcquireFor(t.Context(), sel)
	if err != nil || lease == nil || lease.Account().ID != id {
		t.Fatalf("cannot acquire lease for %s: %v", id, err)
	}
	return lease
}

func TestRegenerationLeaseHandoff(t *testing.T) {
	for _, delivered := range []bool{false, true} {
		name := "before-first-event"
		if delivered {
			name = "after-first-event"
		}
		t.Run(name, func(t *testing.T) {
			svc := stallFixture(t, nil, "a", "b")
			svc.maxAccountSwitches.Store(1)
			sel := aistudio.AccountSelection{ModelID: stallTestModel, Method: "generateContent"}
			a := &generateAttempt{lease: stallLease(t, svc, sel, "a"), selection: sel, servedAt: time.Now(),
				tried: make(map[string]struct{}), lost: make(map[string]struct{})}
			a.serving.Store(a.lease)
			failure := errors.New("disconnected")
			next, err := svc.regenerationAccount(t.Context(), "switch", stallTestModel, a, failure, delivered)
			if !delivered {
				if err != failure || next != nil || !a.handedOver || a.lastLease() != a.lease || a.failures != 0 {
					t.Fatal("expected outer retry to own the original attempt")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				lease, ok := aistudio.AccountLeaseFromContext(next)
				if !ok || lease != a.serving.Load() || lease.Account().ID != "b" || a.failures != 1 || a.settled || a.handedOver {
					t.Fatal("second account did not take over generation")
				}
				if _, lost := a.lost["a"]; !lost || svc.pool.Status()[0].ActiveRequests != 0 {
					t.Fatal("expected original lease released but available as fallback")
				}
			}
			if err := a.releaseLease(); err != nil {
				t.Fatal(err)
			}
			for _, status := range svc.pool.Status() {
				if status.ActiveRequests != 0 {
					t.Fatalf("leaked lease on %s", status.ID)
				}
			}
		})
	}
}

func TestContinuationLeaseHandoff(t *testing.T) {
	for _, order := range []string{"finish-first", "switch-first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc := stallFixture(t, nil, "a", "b")
				sel := aistudio.AccountSelection{ModelID: stallTestModel, Method: "generateContent"}
				a := &generateAttempt{lease: stallLease(t, svc, sel, "a")}
				a.serving.Store(a.lease)
				if err := a.releaseForContinuation(a.lease); err != nil {
					t.Fatal(err)
				}
				// B 已取出，但尚未发布，模拟换号与流式收尾交错。
				b := stallLease(t, svc, sel, "b")
				start := make(chan struct{})
				result := make(chan error, 1)
				go func() {
					<-start
					result <- a.acceptContinuation(t.Context(), b)
				}()
				if order != "finish-first" {
					close(start)
				}
				if order == "switch-first" {
					synctest.Wait()
				}
				if err := a.releaseLease(); err != nil {
					t.Fatal(err)
				}
				if order == "finish-first" {
					close(start)
				}
				err := <-result
				if err == nil {
					if order == "finish-first" || a.serving.Load() != b {
						t.Fatal("invalid continuation handoff")
					}
				} else if order == "switch-first" || !errors.Is(err, context.Canceled) || a.serving.Load() != nil {
					t.Fatalf("unexpected rejected handoff: %v", err)
				}
				for _, account := range svc.pool.Status() {
					if account.ActiveRequests != 0 {
						t.Fatalf("account %s still has %d active leases", account.ID, account.ActiveRequests)
					}
				}
			})
		})
	}
}

func TestContinuationLeaseAfterStreamExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := stallFixture(t, nil, "a", "b")
		svc.maxAccountSwitches.Store(1)
		svc.accountSwitchInterval.Store(int64(time.Second))
		sel := aistudio.AccountSelection{ModelID: stallTestModel, Method: "generateContent"}
		a := &generateAttempt{
			lease: stallLease(t, svc, sel, "a"), activity: &upstreamActivity{},
			err: context.Canceled, cancel: func() {},
		}
		a.serving.Store(a.lease)
		// 故障注入：换号协程忽略流取消，继续等待并取出 B。
		result := make(chan error, 1)
		go func() {
			_, err := svc.continuationAccount(t.Context(), "test", stallTestModel, a, make(map[string]struct{}), errors.New("injected switch"))
			result <- err
		}()
		synctest.Wait()
		if svc.pool.Status()[0].ActiveRequests != 0 {
			t.Fatal("original lease still held during switch interval")
		}
		svc.forwardEvents(t.Context(), t.Context(), func() {}, "test", a, make(chan aistudio.Event, 1), stallTestModel)
		if err := <-result; !errors.Is(err, context.Canceled) || a.serving.Load() != nil {
			t.Fatalf("late switch published after forwarding ended: %v", err)
		}
		for _, account := range svc.pool.Status() {
			if account.ActiveRequests != 0 {
				t.Fatalf("leaked lease on account %s", account.ID)
			}
		}
	})
}

func TestContinuationStallBetweenLeases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := stallFixture(t, nil, "a", "b")
		svc.maxAccountSwitches.Store(1)
		svc.accountSwitchInterval.Store(int64(90 * time.Second))
		sel := aistudio.AccountSelection{ModelID: stallTestModel, Method: "generateContent"}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a := &generateAttempt{
			lease: stallLease(t, svc, sel, "a"), activity: &upstreamActivity{},
			first: textBurst(1)[0], source: make(chan aistudio.Event), cancel: cancel,
		}
		a.serving.Store(a.lease)
		a.watch.limits = defaultStreamLimits
		a.watch.observe(a.first, false)
		start := time.Now()
		result := make(chan error, 1)
		go func() {
			_, err := svc.continuationAccount(ctx, "gap", stallTestModel, a, make(map[string]struct{}), errors.New("injected failure"))
			result <- err
		}()
		synctest.Wait()
		if a.serving.Load() != nil || svc.pool.Status()[0].ActiveRequests != 0 {
			t.Fatal("old account still serving during switch interval")
		}
		out := make(chan aistudio.Event, 2)
		svc.forwardEvents(t.Context(), t.Context(), func() {}, "gap", a, out, stallTestModel)
		var stall *streamStallError
		if (<-out).Kind != aistudio.EventText || !errors.As((<-out).Err, &stall) || time.Since(start) != time.Minute {
			t.Fatal("expected a stall while waiting for the next lease")
		}
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("switch not cancelled: %v", err)
		}
		synctest.Wait()
		for _, account := range svc.pool.Status() {
			if account.ActiveRequests != 0 {
				t.Fatalf("leaked lease on account %s", account.ID)
			}
		}
	})
}

type delayedHedgeCopies struct {
	*aistudio.TemporaryFileCopies
	calls atomic.Int32
	start chan struct{}
	allow chan struct{}
}

func (c *delayedHedgeCopies) Cleanup() error {
	if c.calls.Add(1) == 1 {
		close(c.start)
	}
	<-c.allow
	return errors.New("injected cleanup failure")
}

func TestHedgeLeaseCleanup(t *testing.T) {
	for _, order := range []string{"late-preparation", "already-prepared", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				svc := stallFixture(t, nil, "a")
				sel := aistudio.AccountSelection{ModelID: stallTestModel, Method: "generateContent"}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				loser := &generateAttempt{lease: stallLease(t, svc, sel, "a"), done: make(chan struct{}), cancel: cancel}
				loser.serving.Store(loser.lease)
				copies := &delayedHedgeCopies{start: make(chan struct{}), allow: make(chan struct{})}
				prepare := make(chan struct{})
				go func() {
					defer loser.finishPreparation()
					<-prepare // 故障注入：准备阶段忽略取消，仍会创建临时副本。
					loser.copies = copies
				}()
				if order != "late-preparation" {
					close(prepare)
				}
				if order == "already-prepared" {
					<-loser.done
				}
				start := time.Now()
				svc.supersede(t.Context(), "test", loser, "test")
				if ctx.Err() == nil || time.Since(start) > streamCleanupLimit {
					t.Fatal("supersede did not promptly cancel and return")
				}
				if order == "late-preparation" {
					time.Sleep(3 * streamCleanupLimit)
					synctest.Wait()
					if attemptFinished(loser.done) || copies.calls.Load() != 0 || svc.pool.Status()[0].ActiveRequests != 1 {
						t.Fatal("released or cleaned up while preparation was still running")
					}
					close(prepare)
				}
				synctest.Wait()
				if !attemptFinished(loser.done) || !attemptFinished(copies.start) || svc.pool.Status()[0].ActiveRequests != 1 {
					t.Fatal("cleanup did not keep the lease until file deletion finished")
				}
				close(copies.allow)
				synctest.Wait()
				if copies.calls.Load() != 1 || svc.pool.Status()[0].ActiveRequests != 0 {
					t.Fatal("expected a single cleanup and release even after cleanup failure")
				}
			})
		})
	}
}
