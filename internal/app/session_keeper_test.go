package app

import (
	"strings"
	"testing"
	"time"
)

func newTestKeeper() *sessionKeeper {
	return &sessionKeeper{enabled: true, interval: 6 * time.Hour, accounts: make(map[string]*sessionKeeperAccount)}
}

func TestSessionKeeperBackoffGrowsAndCaps(t *testing.T) {
	keeper := newTestKeeper()
	var previous time.Duration
	for attempt := 1; attempt <= 8; attempt++ {
		keeper.recordFailure("a@x", "proxy down", "")
		state := keeper.accounts["a@x"]
		delay := state.nextAt.Sub(state.lastAttempt)
		if delay < previous || delay > sessionKeeperMaxBackoff {
			t.Fatalf("attempt %d: delay %s (previous %s)", attempt, delay, previous)
		}
		previous = delay
	}
	if previous != sessionKeeperMaxBackoff {
		t.Fatalf("backoff did not reach cap: %s", previous)
	}
	keeper.recordSuccess("a@x")
	if state := keeper.accounts["a@x"]; state.failures != 0 || !state.nextAt.IsZero() || state.lastResult != "ok" {
		t.Fatalf("success did not reset state: %+v", state)
	}
}

func TestSessionKeeperStatusSummary(t *testing.T) {
	keeper := newTestKeeper()
	keeper.recordSuccess("ok@x")
	keeper.recordFailure("dead@x", "needs_login: AI Studio 登录已失效", needsActionLogin)
	keeper.recordFailure("drive@x", "unauthorized_client", needsActionDrive)
	keeper.accounts["new@x"] = &sessionKeeperAccount{}
	status := keeper.status()
	for _, want := range []string{"refreshed 1/4", "pending 1", "needs_login dead@x", "setup --login", "needs_drive_consent drive@x"} {
		if !strings.Contains(status.Summary, want) {
			t.Fatalf("summary %q lacks %q", status.Summary, want)
		}
	}
	if delay := keeper.accounts["dead@x"].nextAt.Sub(keeper.accounts["dead@x"].lastAttempt); delay != sessionKeeperLoginBackoff {
		t.Fatalf("needs_login backoff = %s", delay)
	}
	var nilKeeper *sessionKeeper
	if nilKeeper.status() != nil {
		t.Fatal("nil keeper must report nil status")
	}
}

func TestSessionKeeperAttemptLimit(t *testing.T) {
	if got := sessionKeeperAttemptLimit(0); got != sessionKeeperAttemptTimeout {
		t.Fatalf("zero timeout = %s, want %s", got, sessionKeeperAttemptTimeout)
	}
	if got := sessionKeeperAttemptLimit(time.Minute); got != sessionKeeperAttemptTimeout {
		t.Fatalf("short timeout = %s, want %s", got, sessionKeeperAttemptTimeout)
	}
	if got := sessionKeeperAttemptLimit(5 * time.Minute); got != 5*time.Minute {
		t.Fatalf("5m timeout = %s, want 5m", got)
	}
	if got := sessionKeeperAttemptLimit(30 * time.Minute); got != 8*time.Minute {
		t.Fatalf("30m timeout = %s, want 8m cap", got)
	}
}
