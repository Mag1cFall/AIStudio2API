package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/chromeauth"
)

func newTestBoundAccount(t *testing.T, id string, now time.Time, remaining time.Duration) (*aistudio.Account, string) {
	t.Helper()
	storagePath := filepath.Join(t.TempDir(), "storage-state.json")
	state := aistudio.StorageState{
		Cookies: []aistudio.StateCookie{
			{Name: "SAPISID", Value: "test-sapisid", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "Lax"},
			{Name: "__Secure-1PAPISID", Value: "test-1papisid", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "Lax"},
			{Name: "__Secure-3PAPISID", Value: "test-3papisid", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None"},
			{Name: "__Secure-1PSIDRTS", Value: "test-1psidrts", Domain: ".google.com", Path: "/", Expires: float64(now.Add(remaining).Unix()), Secure: true, HTTPOnly: true, SameSite: "None"},
		},
	}
	state.SetAuthExtension(aistudio.AuthExtension{
		Source: aistudio.AuthSource{Browser: "chrome", Email: id},
		Bound: &aistudio.BoundSession{
			ID:          "sidts_session",
			RefreshURL:  "https://accounts.google.com/RotateBoundCookies",
			Credentials: []string{"__Secure-1PSIDRTS"},
		},
	})
	if err := aistudio.WriteStorageState(storagePath, state); err != nil {
		t.Fatal(err)
	}
	return &aistudio.Account{
		ID:           id,
		Config:       aistudio.AccountConfig{Label: id, Enabled: true},
		State:        aistudio.AccountReady,
		StoragePath:  storagePath,
		StorageState: state,
	}, storagePath
}

func newTestBoundRenewManager(
	t *testing.T,
	account *aistudio.Account,
	rotate func(context.Context, aistudio.StorageState, aistudio.AuthExtension, string) ([]string, error),
) (*accountWorkerManager, *aistudio.AccountPool, *accountWorker) {
	t.Helper()
	pool := aistudio.NewAccountPool([]*aistudio.Account{account}, 1)
	requests := newRequestRegistry()
	t.Cleanup(requests.close)
	lifecycle, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	refresher := &authRuntimeRefresher{
		pool:     pool,
		rotate:   rotate,
		requests: requests,
	}
	aw := &accountWorker{id: account.ID, label: account.ID}
	aw.warm.Store(true)
	manager := &accountWorkerManager{
		pool:      pool,
		accounts:  map[string]*accountWorker{account.ID: aw},
		requests:  requests,
		refresher: refresher,
		lifecycle: lifecycle,
		cancel:    cancel,
	}
	return manager, pool, aw
}

// TestRenewBoundOnceBackoffAndReset 验证瞬时失败按 5m 倍增退避至 30m，成功刷新后清除退避
func TestRenewBoundOnceBackoffAndReset(t *testing.T) {
	t0 := time.Now()
	account, _ := newTestBoundAccount(t, "bound@example.com", t0, 30*time.Second)

	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	rotate := func(_ context.Context, _ aistudio.StorageState, _ aistudio.AuthExtension, _ string) ([]string, error) {
		calls.Add(1)
		if fail.Load() {
			return nil, errors.New("EOF")
		}
		expires := time.Now().Add(10 * time.Minute).UTC().Format("Mon, 02-Jan-2006 15:04:05 GMT")
		return []string{fmt.Sprintf("__Secure-1PSIDRTS=refreshed; Domain=.google.com; Path=/; Expires=%s; Secure; HttpOnly", expires)}, nil
	}

	manager, _, _ := newTestBoundRenewManager(t, account, rotate)
	states := make(map[string]*boundRenewState)

	// t0: 首次失败后进入 5m 退避
	manager.renewBoundOnce(states, t0)
	if got := calls.Load(); got != 1 {
		t.Fatalf("t0 calls = %d, want 1", got)
	}
	manager.renewBoundOnce(states, t0.Add(30*time.Second))
	manager.renewBoundOnce(states, t0.Add(5*time.Minute-time.Second))
	if got := calls.Load(); got != 1 {
		t.Fatalf("within 5m backoff calls = %d, want 1", got)
	}

	// t0+5m: 第 2 次失败后进入 10m 退避
	t1 := t0.Add(5 * time.Minute)
	manager.renewBoundOnce(states, t1)
	if got := calls.Load(); got != 2 {
		t.Fatalf("t0+5m calls = %d, want 2", got)
	}
	manager.renewBoundOnce(states, t1.Add(10*time.Minute-time.Second))
	if got := calls.Load(); got != 2 {
		t.Fatalf("within 10m backoff calls = %d, want 2", got)
	}

	// t0+15m: 第 3 次失败后进入 20m 退避
	t2 := t1.Add(10 * time.Minute)
	manager.renewBoundOnce(states, t2)
	if got := calls.Load(); got != 3 {
		t.Fatalf("t0+15m calls = %d, want 3", got)
	}
	manager.renewBoundOnce(states, t2.Add(20*time.Minute-time.Second))
	if got := calls.Load(); got != 3 {
		t.Fatalf("within 20m backoff calls = %d, want 3", got)
	}

	// t0+35m: 第 4 次失败后达到 30m 上限
	t3 := t2.Add(20 * time.Minute)
	manager.renewBoundOnce(states, t3)
	if got := calls.Load(); got != 4 {
		t.Fatalf("t0+35m calls = %d, want 4", got)
	}
	manager.renewBoundOnce(states, t3.Add(30*time.Minute-time.Second))
	if got := calls.Load(); got != 4 {
		t.Fatalf("within 30m backoff calls = %d, want 4", got)
	}

	// t0+65m: 恢复成功后清除退避记录
	fail.Store(false)
	t4 := t3.Add(30 * time.Minute)
	manager.renewBoundOnce(states, t4)
	if got := calls.Load(); got != 5 {
		t.Fatalf("t0+65m recovery calls = %d, want 5", got)
	}
	if _, exists := states[account.ID]; exists {
		t.Fatalf("expected bound renew backoff to be cleared after success")
	}
}

// TestRenewBoundOnceCaptchaBackoff 验证触发 DBSC 人机验证跳转时退避 boundCaptchaBackoff
func TestRenewBoundOnceCaptchaBackoff(t *testing.T) {
	t0 := time.Now()
	account, _ := newTestBoundAccount(t, "captcha@example.com", t0, 30*time.Second)

	var calls atomic.Int32
	rotate := func(_ context.Context, _ aistudio.StorageState, _ aistudio.AuthExtension, _ string) ([]string, error) {
		calls.Add(1)
		return nil, fmt.Errorf("%w (HTTP 302)", chromeauth.ErrBoundCaptcha)
	}

	manager, _, _ := newTestBoundRenewManager(t, account, rotate)
	states := make(map[string]*boundRenewState)

	manager.renewBoundOnce(states, t0)
	if got := calls.Load(); got != 1 {
		t.Fatalf("t0 calls = %d, want 1", got)
	}
	manager.renewBoundOnce(states, t0.Add(boundCaptchaBackoff-time.Second))
	if got := calls.Load(); got != 1 {
		t.Fatalf("within captcha backoff calls = %d, want 1", got)
	}
	manager.renewBoundOnce(states, t0.Add(boundCaptchaBackoff))
	if got := calls.Load(); got != 2 {
		t.Fatalf("after captcha backoff calls = %d, want 2", got)
	}
}

// TestRenewBoundOnceResetsOnGenerationOrWarmChange 验证 Worker 代际变化、认证代际变化或移出热池会重置退避，且会话被拒在同一代际内不重复请求
func TestRenewBoundOnceResetsOnGenerationOrWarmChange(t *testing.T) {
	t0 := time.Now()
	account, _ := newTestBoundAccount(t, "gen@example.com", t0, 30*time.Second)

	var calls atomic.Int32
	var rejectAuth atomic.Bool
	rotate := func(_ context.Context, _ aistudio.StorageState, _ aistudio.AuthExtension, _ string) ([]string, error) {
		calls.Add(1)
		if rejectAuth.Load() {
			return nil, errors.Join(chromeauth.ErrBoundSessionRejected, errors.New("HTTP 401"))
		}
		return nil, errors.New("EOF")
	}

	manager, pool, aw := newTestBoundRenewManager(t, account, rotate)
	states := make(map[string]*boundRenewState)

	// 瞬时错误进入退避后，递增 Worker 代际立即恢复尝试
	manager.renewBoundOnce(states, t0)
	manager.renewBoundOnce(states, t0.Add(30*time.Second))
	if got := calls.Load(); got != 1 {
		t.Fatalf("before worker generation change calls = %d, want 1", got)
	}
	aw.generation.Add(1)
	manager.renewBoundOnce(states, t0.Add(30*time.Second))
	if got := calls.Load(); got != 2 {
		t.Fatalf("after worker generation change calls = %d, want 2", got)
	}

	// 移出热池再回到热池后立即恢复尝试
	aw.warm.Store(false)
	manager.renewBoundOnce(states, t0.Add(40*time.Second))
	aw.warm.Store(true)
	manager.renewBoundOnce(states, t0.Add(50*time.Second))
	if got := calls.Load(); got != 3 {
		t.Fatalf("after warm eviction and rejoin calls = %d, want 3", got)
	}

	// 递增认证代际后立即恢复尝试
	lease, err := pool.AcquireAccount(context.Background(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = lease.RefreshStorageState(lease.AuthGeneration(), func(*aistudio.StorageState) error { return nil }, func() error { return nil })
	lease.Release()
	if err != nil {
		t.Fatal(err)
	}
	manager.renewBoundOnce(states, t0.Add(time.Minute))
	if got := calls.Load(); got != 4 {
		t.Fatalf("after auth generation change calls = %d, want 4", got)
	}

	// 会话被拒在同一代际内不再重复请求，即使超过退避时间
	rejectAuth.Store(true)
	aw.generation.Add(1)
	manager.renewBoundOnce(states, t0.Add(2*time.Minute))
	manager.renewBoundOnce(states, t0.Add(3*time.Hour))
	if got := calls.Load(); got != 5 {
		t.Fatalf("after bound rejection same generation calls = %d, want 5", got)
	}
}
