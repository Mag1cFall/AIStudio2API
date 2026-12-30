package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/chromeauth"
)

// renewBoundOnce 为使用固定时刻的测试提供一轮后台 DBSC 刷新入口
func (manager *accountWorkerManager) renewBoundOnce(states map[string]*boundRenewState, now time.Time) {
	manager.renewBoundOnceClock(states, func() time.Time { return now })
}

func setRenewBackoffRand(t *testing.T, fn func(time.Duration) time.Duration) {
	t.Helper()
	orig := renewBackoffRandN
	renewBackoffRandN = fn
	t.Cleanup(func() { renewBackoffRandN = orig })
}

// stubReloadWorker 模拟常驻 Worker，在 PageCatalog 重载与非绑定轮换中注入指定错误
type stubReloadWorker struct {
	managedWorker
	reloadErr  error
	rotateErr  error
	pageLoaded time.Time
	spider     bool
}

func (w *stubReloadWorker) State() aistudio.WorkerState {
	return aistudio.WorkerState{Phase: aistudio.WorkerReady}
}
func (w *stubReloadWorker) Reload(context.Context) error { return w.reloadErr }
func (w *stubReloadWorker) IsSpiderMonkey() bool         { return w.spider }
func (w *stubReloadWorker) PageLoadedAt() time.Time      { return w.pageLoaded }
func (w *stubReloadWorker) RotateSessionCookies(context.Context) (aistudio.RotateCookiesResult, error) {
	return aistudio.RotateCookiesResult{}, w.rotateErr
}
func (w *stubReloadWorker) PageCatalog() camoufoxnative.PageCatalog {
	return camoufoxnative.PageCatalog{}
}
func (w *stubReloadWorker) PageModel() string { return "" }
func (w *stubReloadWorker) ProtocolHeaders(context.Context, string) (http.Header, error) {
	return http.Header{}, nil
}
func (w *stubReloadWorker) TakeReceivedCookies() []aistudio.CookieBatch { return nil }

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
	setRenewBackoffRand(t, func(time.Duration) time.Duration { return 0 })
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

// TestRenewBoundOnceJitterSpreadsCohortAndAvoidsDrift 验证多账户同刻失败按 20% 向下抖动分散到不同巡检周期、串行慢失败不引发漂移，且人机验证退避不受抖动缩短
func TestRenewBoundOnceJitterSpreadsCohortAndAvoidsDrift(t *testing.T) {
	t0 := time.Now()
	const n = 12
	accounts := make([]*aistudio.Account, n)
	workers := make(map[string]*accountWorker, n)
	for i := range n {
		id := fmt.Sprintf("cohort-%02d@example.com", i)
		acc, _ := newTestBoundAccount(t, id, t0, 30*time.Second)
		accounts[i] = acc
		aw := &accountWorker{id: id, label: id}
		aw.warm.Store(true)
		workers[id] = aw
	}
	pool := aistudio.NewAccountPool(accounts, 1)
	requests := newRequestRegistry()
	t.Cleanup(requests.close)
	lifecycle, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// 注入确定性随机源序列，避免偶发随机落入同桶
	var step atomic.Int64
	setRenewBackoffRand(t, func(limit time.Duration) time.Duration {
		k := step.Add(1) - 1
		return time.Duration(k%5) * (limit - 1) / 4
	})

	var clockMu sync.Mutex
	cur := t0
	finishedAt := make(map[string]time.Time, n)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return cur
	}
	var calls atomic.Int32
	manager := &accountWorkerManager{
		pool:     pool,
		accounts: workers,
		requests: requests,
		refresher: &authRuntimeRefresher{
			pool: pool,
			rotate: func(_ context.Context, _ aistudio.StorageState, ext aistudio.AuthExtension, _ string) ([]string, error) {
				calls.Add(1)
				clockMu.Lock()
				cur = cur.Add(30 * time.Second)
				finishedAt[ext.Source.Email] = cur
				clockMu.Unlock()
				return nil, errors.New("EOF")
			},
			requests: requests,
		},
		lifecycle: lifecycle,
		cancel:    cancel,
	}
	states := make(map[string]*boundRenewState)
	// 单轮 12 个账户串行各耗 30s（共 6m），超过 5m 初始退避
	manager.renewBoundOnceClock(states, nowFn)
	if got := calls.Load(); got != n {
		t.Fatalf("first round calls = %d, want %d", got, n)
	}
	for _, acc := range accounts {
		entry := states[acc.ID]
		end := finishedAt[acc.ID]
		if entry == nil || end.IsZero() {
			t.Fatalf("missing state or finish time for %s", acc.ID)
		}
		delta := entry.nextAt.Sub(end)
		if delta < 4*time.Minute || delta > 5*time.Minute {
			t.Fatalf("account %s backoff from own finish = %v, want within [4m, 5m]", acc.ID, delta)
		}
	}

	// 同刻 12 账户失败时，抖动窗口 [4m, 5m] 确定分散在多个 30s 周期而非全部挤在同一时刻
	step.Store(0)
	states2 := make(map[string]*boundRenewState)
	manager.refresher.rotate = func(_ context.Context, _ aistudio.StorageState, _ aistudio.AuthExtension, _ string) ([]string, error) {
		return nil, errors.New("EOF")
	}
	manager.renewBoundOnce(states2, t0)
	buckets := make(map[int]int)
	for _, acc := range accounts {
		entry := states2[acc.ID]
		if entry == nil {
			t.Fatalf("missing backoff state for %s", acc.ID)
		}
		delta := entry.nextAt.Sub(t0)
		if delta < 4*time.Minute || delta > 5*time.Minute {
			t.Fatalf("account %s jittered backoff %v outside [4m, 5m]", acc.ID, delta)
		}
		buckets[int(delta/(30*time.Second))]++
	}
	if len(buckets) < 3 {
		t.Fatalf("expected 12 accounts to spread across at least 3 ticks, got buckets=%v", buckets)
	}

	// 即使随机源返回最大向下抖动，人机验证仍严格固定 1 小时（DBSC 与非绑定均如此）
	setRenewBackoffRand(t, func(limit time.Duration) time.Duration { return limit - 1 })
	cAcc, _ := newTestBoundAccount(t, "exact-captcha@example.com", t0, 30*time.Second)
	cMgr, _, _ := newTestBoundRenewManager(t, cAcc, func(context.Context, aistudio.StorageState, aistudio.AuthExtension, string) ([]string, error) {
		return nil, fmt.Errorf("%w (HTTP 302)", chromeauth.ErrBoundCaptcha)
	})
	cStates := make(map[string]*boundRenewState)
	cMgr.renewBoundOnce(cStates, t0)
	if got := cStates[cAcc.ID].nextAt.Sub(t0); got != boundCaptchaBackoff {
		t.Fatalf("bound captcha backoff = %v, want exact %v", got, boundCaptchaBackoff)
	}
	unboundRef := &authRuntimeRefresher{unboundSchedules: make(map[string]*unboundRotationState)}
	unboundRef.recordUnboundFailure("u-captcha@example.com", 1, 1, aistudio.ErrSessionCaptcha, t0)
	if got := unboundRef.unboundSchedules["u-captcha@example.com"].nextAt.Sub(t0); got != unboundCaptchaBackoff {
		t.Fatalf("unbound captcha backoff = %v, want exact %v", got, unboundCaptchaBackoff)
	}
}

// TestRenewBoundOnceClearsBackoffAfterRequestRefresh 验证退避期间请求路径刷新成功后后台清除退避，以及 Worker 写入 Cookie 失败时错误不被吞掉
func TestRenewBoundOnceClearsBackoffAfterRequestRefresh(t *testing.T) {
	setRenewBackoffRand(t, func(time.Duration) time.Duration { return 0 })
	t0 := time.Now()
	account, _ := newTestBoundAccount(t, "req-refresh@example.com", t0, 30*time.Second)

	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	var nextExpires atomic.Int64
	nextExpires.Store(t0.Add(10 * time.Minute).Unix())
	rotate := func(_ context.Context, _ aistudio.StorageState, _ aistudio.AuthExtension, _ string) ([]string, error) {
		calls.Add(1)
		if fail.Load() {
			return nil, errors.New("EOF")
		}
		exp := time.Unix(nextExpires.Load(), 0).UTC().Format("Mon, 02-Jan-2006 15:04:05 GMT")
		return []string{fmt.Sprintf("__Secure-1PSIDRTS=refreshed; Domain=.google.com; Path=/; Expires=%s; Secure; HttpOnly", exp)}, nil
	}
	manager, pool, _ := newTestBoundRenewManager(t, account, rotate)
	states := make(map[string]*boundRenewState)

	// 后台连续失败推到 10m 退避
	manager.renewBoundOnce(states, t0)
	manager.renewBoundOnce(states, t0.Add(5*time.Minute))
	if got := calls.Load(); got != 2 {
		t.Fatalf("after 2 bg failures calls = %d, want 2", got)
	}

	// 网络恢复，请求路径在退避期间（t0+6m）立即当场刷新成功
	fail.Store(false)
	nextExpires.Store(t0.Add(16 * time.Minute).Unix())
	lease, err := pool.AcquireAccount(context.Background(), account.ID)
	if err != nil {
		t.Fatal(err)
	}
	reqCtx := aistudio.ContextWithAccountLease(context.Background(), lease)
	if err := manager.refresher.ensureBound(reqCtx); err != nil {
		lease.Release()
		t.Fatalf("request-path ensureBound failed: %v", err)
	}
	lease.Release()
	if got := calls.Load(); got != 3 {
		t.Fatalf("request-path refresh calls = %d, want 3", got)
	}

	// 下一轮后台检查（t0+6m30s，仍在原 10m 退避窗口内）：立即清除退避且不重复发请求
	manager.renewBoundOnce(states, t0.Add(6*time.Minute+30*time.Second))
	if _, exists := states[account.ID]; exists {
		t.Fatalf("expected backoff state to clear after request-path refresh, still have %+v", states[account.ID])
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("unexpected extra rotate after fresh request refresh: calls = %d", got)
	}

	// 写盘成功但 mergeWorker 写入浏览器失败时，错误不被当成旧代际吞掉，应记录退避状态
	mAcc, _ := newTestBoundAccount(t, "merge-fail@example.com", t0, 30*time.Second)
	exp := t0.Add(10 * time.Minute).UTC().Format("Mon, 02-Jan-2006 15:04:05 GMT")
	mMgr, _, _ := newTestBoundRenewManager(t, mAcc, func(context.Context, aistudio.StorageState, aistudio.AuthExtension, string) ([]string, error) {
		return []string{fmt.Sprintf("__Secure-1PSIDRTS=disk-ok; Domain=.google.com; Path=/; Expires=%s; Secure; HttpOnly", exp)}, nil
	})
	mMgr.refresher.mergeWorker = func(context.Context, string, []string, string) error {
		return errors.New("browser bridge closed")
	}
	mStates := make(map[string]*boundRenewState)
	mMgr.renewBoundOnce(mStates, t0)
	if st := mStates[mAcc.ID]; st == nil || st.backoff != boundInitialBackoff {
		t.Fatalf("mergeWorker failure state = %+v, want %v backoff (error must not be swallowed)", st, boundInitialBackoff)
	}
}

// TestRenewBoundOnceCaptchaThenTransientStartsAtInitialBackoff 验证人机验证 1h 退避后转瞬时错误时从 5m 重起，不直跳 30m
func TestRenewBoundOnceCaptchaThenTransientStartsAtInitialBackoff(t *testing.T) {
	setRenewBackoffRand(t, func(time.Duration) time.Duration { return 0 })
	t0 := time.Now()
	account, _ := newTestBoundAccount(t, "captcha-reset@example.com", t0, 30*time.Second)

	var mode atomic.Int32
	var calls atomic.Int32
	rotate := func(_ context.Context, _ aistudio.StorageState, _ aistudio.AuthExtension, _ string) ([]string, error) {
		calls.Add(1)
		if mode.Load() == 0 {
			return nil, fmt.Errorf("%w (HTTP 302)", chromeauth.ErrBoundCaptcha)
		}
		return nil, errors.New("EOF")
	}
	manager, _, _ := newTestBoundRenewManager(t, account, rotate)
	states := make(map[string]*boundRenewState)

	manager.renewBoundOnce(states, t0)
	mode.Store(1)
	t1 := t0.Add(boundCaptchaBackoff)
	manager.renewBoundOnce(states, t1)
	if got := calls.Load(); got != 2 {
		t.Fatalf("after captcha backoff calls = %d, want 2", got)
	}
	if states[account.ID].backoff != boundInitialBackoff {
		t.Fatalf("backoff after captcha->transient = %v, want %v", states[account.ID].backoff, boundInitialBackoff)
	}
	manager.renewBoundOnce(states, t1.Add(boundInitialBackoff))
	if got := calls.Load(); got != 3 {
		t.Fatalf("retry at +5m after transient calls = %d, want 3", got)
	}
}

// TestRenewBoundOnceRecoveryAndInFlightGenerationChange 验证 401 恢复忽略限额冷却、恢复耗时不计入退避、常驻 Worker 重载超时转退避、在途代际变化丢弃旧错
func TestRenewBoundOnceRecoveryAndInFlightGenerationChange(t *testing.T) {
	setRenewBackoffRand(t, func(time.Duration) time.Duration { return 0 })
	t0 := time.Now()

	t.Run("额度冷却中的空闲账户仍可完成 401 恢复并清退避", func(t *testing.T) {
		account, _ := newTestBoundAccount(t, "cooldown-recover@example.com", t0, 0)
		ext, _, _ := account.StorageState.AuthExtension()
		ext.OAuth = &aistudio.ChromeOAuthMaterial{GaiaID: "g1", RefreshToken: "rt"}
		account.StorageState.SetAuthExtension(ext)
		if err := aistudio.WriteStorageState(account.StoragePath, account.StorageState); err != nil {
			t.Fatal(err)
		}
		var refreshed atomic.Int32
		manager, pool, _ := newTestBoundRenewManager(t, account, func(context.Context, aistudio.StorageState, aistudio.AuthExtension, string) ([]string, error) {
			return nil, errors.Join(chromeauth.ErrBoundSessionRejected, errors.New("HTTP 401"))
		})
		manager.initTimeout.Store(int64(10 * time.Second))
		manager.refresher.refresh = func(context.Context, aistudio.AuthSource, aistudio.ChromeOAuthMaterial, string) ([]aistudio.StateCookie, *aistudio.BoundSession, error) {
			refreshed.Add(1)
			return account.StorageState.Cookies, nil, nil
		}
		manager.refresher.reset = func(string) error { return nil }
		until, changed, err := pool.MarkQuotaCooldownIfGeneration(account.ID, "", 0, t0, aistudio.QuotaCooldown{Until: t0.Add(time.Hour), Reason: aistudio.DailyLimitKind + ": 429"})
		if err != nil || !changed || until.IsZero() {
			t.Fatalf("MarkQuotaCooldownIfGeneration until=%v changed=%v err=%v", until, changed, err)
		}
		// 确认冷却确实生效并挡住普通选号
		if lease, _, err := pool.TryAcquireFor(context.Background(), aistudio.AccountSelection{AccountID: account.ID}); err != nil || lease != nil {
			if lease != nil {
				lease.Release()
			}
			t.Fatalf("expected normal TryAcquireFor to be blocked by cooldown, got lease=%v err=%v", lease, err)
		}

		states := make(map[string]*boundRenewState)
		manager.renewBoundOnce(states, t0)
		if got := refreshed.Load(); got != 1 {
			t.Fatalf("cooldown account recovery refreshes = %d, want 1", got)
		}
		if _, exists := states[account.ID]; exists {
			t.Fatalf("expected backoff cleared after successful recovery, got %+v", states[account.ID])
		}
	})

	t.Run("账户正忙、恢复遇瞬时失败与恢复耗时不计入退避", func(t *testing.T) {
		account, _ := newTestBoundAccount(t, "busy-recover@example.com", t0, 0)
		ext, _, _ := account.StorageState.AuthExtension()
		ext.OAuth = &aistudio.ChromeOAuthMaterial{GaiaID: "g2", RefreshToken: "rt"}
		account.StorageState.SetAuthExtension(ext)
		if err := aistudio.WriteStorageState(account.StoragePath, account.StorageState); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		cur := t0
		nowFn := func() time.Time { mu.Lock(); defer mu.Unlock(); return cur }

		var refreshCalls atomic.Int32
		var transientRefresh atomic.Bool
		transientRefresh.Store(true)
		manager, pool, _ := newTestBoundRenewManager(t, account, func(context.Context, aistudio.StorageState, aistudio.AuthExtension, string) ([]string, error) {
			return nil, errors.Join(chromeauth.ErrBoundSessionRejected, errors.New("HTTP 401"))
		})
		manager.initTimeout.Store(int64(10 * time.Second))
		manager.refresher.refresh = func(context.Context, aistudio.AuthSource, aistudio.ChromeOAuthMaterial, string) ([]aistudio.StateCookie, *aistudio.BoundSession, error) {
			refreshCalls.Add(1)
			if transientRefresh.Load() {
				// 模拟恢复请求自身耗时 2 分钟才返回 503
				mu.Lock()
				cur = cur.Add(2 * time.Minute)
				mu.Unlock()
				return nil, nil, fmt.Errorf("%w: HTTP 503", aistudio.ErrSignInUnavailable)
			}
			return account.StorageState.Cookies, nil, nil
		}
		manager.refresher.reset = func(string) error { return nil }

		// 1) 账户被活动请求占用 -> recoverSession 返回 ErrRenewalUnfinished -> 进 5m 退避（rejected=false）
		lease, err := pool.AcquireAccount(context.Background(), account.ID)
		if err != nil {
			t.Fatal(err)
		}
		states := make(map[string]*boundRenewState)
		manager.renewBoundOnceClock(states, nowFn)
		lease.Release()
		if states[account.ID] == nil || states[account.ID].rejected || states[account.ID].backoff != boundInitialBackoff {
			t.Fatalf("busy recover state = %+v, want non-rejected 5m backoff", states[account.ID])
		}

		// 2) 5m 后恢复耗时 2m 返回 503 -> 退避应从恢复返回后（t0+7m）起算满 10m（nextAt = t0+17m），而非从恢复前算
		mu.Lock()
		cur = t0.Add(boundInitialBackoff)
		mu.Unlock()
		manager.renewBoundOnceClock(states, nowFn)
		afterRecover := nowFn()
		if refreshCalls.Load() != 1 || states[account.ID].rejected || states[account.ID].backoff != 10*time.Minute {
			t.Fatalf("transient recover calls=%d state=%+v, want 1 call and 10m backoff", refreshCalls.Load(), states[account.ID])
		}
		if got := states[account.ID].nextAt.Sub(afterRecover); got != 10*time.Minute {
			t.Fatalf("backoff from recovery finish = %v, want full 10m0s", got)
		}

		// 3) 10m 后恢复成功 -> 清除退避
		transientRefresh.Store(false)
		mu.Lock()
		cur = afterRecover.Add(10 * time.Minute)
		mu.Unlock()
		manager.renewBoundOnceClock(states, nowFn)
		if refreshCalls.Load() != 2 {
			t.Fatalf("recovered refreshes = %d, want 2", refreshCalls.Load())
		}
		if _, exists := states[account.ID]; exists {
			t.Fatalf("expected state cleared after recovery, got %+v", states[account.ID])
		}
	})

	t.Run("常驻 Worker 401 后重载页面超时转退避而非永久停刷", func(t *testing.T) {
		// 非绑定常驻 Worker：401 后 PageCatalog -> reloadWorker 超时，不应保留 stopped=true
		storagePath := filepath.Join(t.TempDir(), "storage-state.json")
		uState := aistudio.StorageState{
			Cookies: []aistudio.StateCookie{
				{Name: "SAPISID", Value: "s", Domain: ".google.com", Path: "/", Expires: -1, Secure: true},
				{Name: "__Secure-1PAPISID", Value: "s", Domain: ".google.com", Path: "/", Expires: -1, Secure: true},
				{Name: "__Secure-3PAPISID", Value: "s", Domain: ".google.com", Path: "/", Expires: -1, Secure: true},
				{Name: "__Secure-1PSIDTS", Value: "ts", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, HTTPOnly: true},
			},
		}
		if err := aistudio.WriteStorageState(storagePath, uState); err != nil {
			t.Fatal(err)
		}
		uAcc := &aistudio.Account{
			ID: "unbound-reload@example.com", Config: aistudio.AccountConfig{Label: "unbound-reload@example.com", Enabled: true},
			State: aistudio.AccountReady, StoragePath: storagePath, StorageState: uState,
		}
		uMgr, _, uAw := newTestBoundRenewManager(t, uAcc, nil)
		uMgr.startup.setLimit(1)
		uMgr.initTimeout.Store(int64(5 * time.Second))
		uAw.worker = &stubReloadWorker{
			spider:     true,
			pageLoaded: t0.Add(-20 * time.Minute),
			rotateErr:  fmt.Errorf("%w: HTTP 401", aistudio.ErrSessionSignedOut),
			reloadErr:  context.DeadlineExceeded,
		}
		uMgr.renewUnboundOnce()
		if entry := uMgr.refresher.unboundSchedules[uAcc.ID]; entry == nil || entry.stopped || entry.backoff != boundInitialBackoff {
			t.Fatalf("unbound 401 + reload timeout entry = %+v, want stopped=false and 5m backoff", entry)
		}

		// 绑定常驻 Worker：401 后 PageCatalog -> reloadWorker 超时，不应置 rejected=true
		bAcc, _ := newTestBoundAccount(t, "bound-reload@example.com", t0, 0)
		var bCalls atomic.Int32
		bMgr, _, bAw := newTestBoundRenewManager(t, bAcc, func(context.Context, aistudio.StorageState, aistudio.AuthExtension, string) ([]string, error) {
			if bCalls.Add(1) == 1 {
				return nil, errors.Join(chromeauth.ErrBoundSessionRejected, errors.New("HTTP 401"))
			}
			return nil, nil
		})
		bMgr.startup.setLimit(1)
		bMgr.initTimeout.Store(int64(5 * time.Second))
		bAw.worker = &stubReloadWorker{reloadErr: context.DeadlineExceeded}
		bStates := make(map[string]*boundRenewState)
		bMgr.renewBoundOnce(bStates, t0)
		if st := bStates[bAcc.ID]; st == nil || st.rejected || st.backoff != boundInitialBackoff {
			t.Fatalf("bound 401 + reload timeout state = %+v, want rejected=false and 5m backoff", st)
		}
	})

	t.Run("刷新在途重登后丢弃旧代际 401，不触发新会话恢复", func(t *testing.T) {
		account, _ := newTestBoundAccount(t, "inflight-gen@example.com", t0, 0)
		entered := make(chan struct{})
		release := make(chan struct{})
		var refreshCalls atomic.Int32
		manager, pool, _ := newTestBoundRenewManager(t, account, func(context.Context, aistudio.StorageState, aistudio.AuthExtension, string) ([]string, error) {
			close(entered)
			<-release
			return nil, errors.Join(chromeauth.ErrBoundSessionRejected, errors.New("HTTP 401"))
		})
		manager.refresher.refresh = func(context.Context, aistudio.AuthSource, aistudio.ChromeOAuthMaterial, string) ([]aistudio.StateCookie, *aistudio.BoundSession, error) {
			refreshCalls.Add(1)
			return nil, nil, errors.New("should not be called")
		}
		states := make(map[string]*boundRenewState)
		done := make(chan struct{})
		go func() {
			manager.renewBoundOnce(states, t0)
			close(done)
		}()
		<-entered
		lease, err := pool.AcquireAccount(context.Background(), account.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := lease.RefreshStorageState(lease.AuthGeneration(), func(*aistudio.StorageState) error { return nil }, func() error { return nil }); err != nil {
			lease.Release()
			t.Fatal(err)
		}
		lease.Release()
		close(release)
		<-done

		if refreshCalls.Load() != 0 {
			t.Fatalf("stale in-flight 401 triggered recoverSession %d times", refreshCalls.Load())
		}
		if account.State != aistudio.AccountReady {
			t.Fatalf("account state = %s, want ready", account.State)
		}
		if _, exists := states[account.ID]; exists {
			t.Fatalf("expected stale in-flight error to leave no backoff state, got %+v", states[account.ID])
		}
	})
}

// TestEnsureBoundTransientAndCaptchaFailover 验证请求路径 DBSC 刷新遇到 429、5xx、/sorry 时返回可换号错误并保持账户状态与真实原因（跨平台无 Chrome 依赖）
func TestEnsureBoundTransientAndCaptchaFailover(t *testing.T) {
	if !renewalInterrupted(fmt.Errorf("%w (HTTP 302)", aistudio.ErrSessionCaptcha)) {
		t.Fatal("renewalInterrupted should return true for aistudio.ErrSessionCaptcha")
	}
	cases := []struct {
		name        string
		rotateErr   error
		wantContain string
	}{
		{name: "429", rotateErr: fmt.Errorf("%w: %w", errors.New("RotateBoundCookies 返回 HTTP 429"), aistudio.ErrSignInUnavailable), wantContain: "HTTP 429"},
		{name: "503", rotateErr: fmt.Errorf("%w: %w", errors.New("RotateBoundCookies 返回 HTTP 503"), aistudio.ErrSignInUnavailable), wantContain: "HTTP 503"},
		{name: "sorry", rotateErr: fmt.Errorf("%w (HTTP 302)", chromeauth.ErrBoundCaptcha), wantContain: "人机验证"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			account, _ := newTestBoundAccount(t, tc.name+"@example.com", time.Now(), 0)
			pool := aistudio.NewAccountPool([]*aistudio.Account{account}, 1)
			lease, err := pool.AcquireAccount(context.Background(), account.ID)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { lease.Release() })
			refresher := &authRuntimeRefresher{
				pool: pool,
				rotate: func(context.Context, aistudio.StorageState, aistudio.AuthExtension, string) ([]string, error) {
					return nil, tc.rotateErr
				},
			}
			ctx := aistudio.ContextWithAccountLease(context.Background(), lease)
			err = refresher.ensureBound(ctx)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !errors.Is(err, aistudio.ErrRenewalUnfinished) {
				t.Fatalf("err = %v, want ErrRenewalUnfinished for account failover", err)
			}
			if aistudio.DefinitiveAuthenticationFailure(err) {
				t.Fatalf("err = %v should not be definitive auth failure", err)
			}
			if !retryableGenerateAccountError(ctx, err) {
				t.Fatalf("retryableGenerateAccountError = false for %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantContain) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantContain)
			}
			if account.State != aistudio.AccountReady {
				t.Fatalf("account state = %s, want ready", account.State)
			}
		})
	}
}

// TestRenewUnboundAndAgingHorizontalFixes 验证非绑定轮换清理/退避重置与提前续签冷却处理的横向修复
func TestRenewUnboundAndAgingHorizontalFixes(t *testing.T) {
	setRenewBackoffRand(t, func(time.Duration) time.Duration { return 0 })
	t0 := time.Now()

	t.Run("recordUnboundFailure 人机验证后转瞬时错误从 5m 重起且未完成恢复不置 stopped", func(t *testing.T) {
		refresher := &authRuntimeRefresher{unboundSchedules: make(map[string]*unboundRotationState)}
		id := "unbound@example.com"
		refresher.recordUnboundFailure(id, 1, 1, aistudio.ErrSessionCaptcha, t0)
		entry := refresher.unboundSchedules[id]
		if !entry.captcha || entry.backoff != unboundCaptchaBackoff {
			t.Fatalf("after captcha entry = %+v", entry)
		}
		refresher.recordUnboundFailure(id, 1, 1, errors.New("EOF"), t0.Add(time.Hour))
		if entry.captcha || entry.backoff != boundInitialBackoff {
			t.Fatalf("after captcha->EOF entry = %+v, want backoff %v", entry, boundInitialBackoff)
		}
		refresher.recordUnboundFailure(id, 1, 1, errors.Join(aistudio.ErrSessionSignedOut, aistudio.ErrRenewalUnfinished), t0.Add(2*time.Hour))
		if entry.stopped {
			t.Fatalf("signedOut wrapped with ErrRenewalUnfinished should stay retryable, got stopped=true")
		}
		refresher.pruneUnboundSchedules([]string{"other@example.com"})
		if _, exists := refresher.unboundSchedules[id]; exists {
			t.Fatalf("pruneUnboundSchedules did not remove evicted account %s", id)
		}
	})

	t.Run("renewAgingOnce 未获租约不占 24h 冷却且忽略限额冷却", func(t *testing.T) {
		storagePath := filepath.Join(t.TempDir(), "storage-state.json")
		oldSIDExp := float64(t0.Add(chromeauth.MaxCookieAge - 20*24*time.Hour).Unix())
		state := aistudio.StorageState{
			Cookies: []aistudio.StateCookie{
				{Name: "SID", Value: "sid", Domain: ".google.com", Path: "/", Expires: oldSIDExp, Secure: true},
				{Name: "SAPISID", Value: "s", Domain: ".google.com", Path: "/", Expires: -1, Secure: true},
				{Name: "__Secure-1PAPISID", Value: "s", Domain: ".google.com", Path: "/", Expires: -1, Secure: true},
				{Name: "__Secure-3PAPISID", Value: "s", Domain: ".google.com", Path: "/", Expires: -1, Secure: true},
			},
		}
		state.SetAuthExtension(aistudio.AuthExtension{
			Source: aistudio.AuthSource{Browser: "chrome", Email: "aging@example.com"},
			OAuth:  &aistudio.ChromeOAuthMaterial{GaiaID: "g", RefreshToken: "rt"},
		})
		if err := aistudio.WriteStorageState(storagePath, state); err != nil {
			t.Fatal(err)
		}
		account := &aistudio.Account{
			ID: "aging@example.com", Config: aistudio.AccountConfig{Label: "aging@example.com", Enabled: true},
			State: aistudio.AccountReady, StoragePath: storagePath, StorageState: state,
		}
		var refreshes atomic.Int32
		manager, pool, _ := newTestBoundRenewManager(t, account, nil)
		manager.initTimeout.Store(int64(10 * time.Second))
		manager.refresher.refresh = func(context.Context, aistudio.AuthSource, aistudio.ChromeOAuthMaterial, string) ([]aistudio.StateCookie, *aistudio.BoundSession, error) {
			refreshes.Add(1)
			return state.Cookies, nil, nil
		}
		manager.refresher.reset = func(string) error { return nil }

		// 1) 账户处于非限额临时冷却（Activity 不为 busy，能走入 renewAging）：TryAcquireFor 返回 nil -> renewAging 返回 false -> 不占 24h tried
		until, changed, err := pool.MarkQuotaCooldownIfGeneration(account.ID, "", 0, t0, aistudio.QuotaCooldown{Until: t0.Add(2 * time.Minute), Reason: "HTTP 500"})
		if err != nil || !changed || until.IsZero() {
			t.Fatalf("MarkQuotaCooldownIfGeneration(500) until=%v changed=%v err=%v", until, changed, err)
		}
		tried := make(map[string]time.Time)
		last := t0.Add(-10 * time.Minute)
		gotLast := manager.renewAgingOnce(t0, last, tried)
		if !gotLast.Equal(last) || !tried[account.ID].IsZero() || refreshes.Load() != 0 {
			t.Fatalf("unacquired renewAging should not consume 24h tried slot: last=%v tried=%v refreshes=%d", gotLast, tried, refreshes.Load())
		}

		// 2) 切换为每日限额冷却并确认普通选号被挡住，renewAgingOnce 经 IgnoreQuotaCooldown=true 成功提前续签
		if err := pool.ClearCooldownIfGeneration(account.ID, "", 0, t0.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		dailyAt := t0.Add(2 * time.Second)
		until, changed, err = pool.MarkQuotaCooldownIfGeneration(account.ID, "", 0, dailyAt, aistudio.QuotaCooldown{Until: dailyAt.Add(time.Hour), Reason: aistudio.DailyLimitKind + ": 429"})
		if err != nil || !changed || until.IsZero() {
			t.Fatalf("MarkQuotaCooldownIfGeneration(daily) until=%v changed=%v err=%v", until, changed, err)
		}
		if lease, _, err := pool.TryAcquireFor(context.Background(), aistudio.AccountSelection{AccountID: account.ID}); err != nil || lease != nil {
			if lease != nil {
				lease.Release()
			}
			t.Fatalf("expected normal TryAcquireFor to be blocked by daily cooldown, got lease=%v err=%v", lease, err)
		}
		t1 := t0.Add(10 * time.Minute)
		gotLast = manager.renewAgingOnce(t1, last, tried)
		if !gotLast.Equal(t1) || refreshes.Load() != 1 {
			t.Fatalf("aging renew under daily quota cooldown failed: last=%v refreshes=%d", gotLast, refreshes.Load())
		}
	})
}

// TestSessionAgingWindowBeforeNineDays 验证非设备绑定 Chrome 会话在签发满 5 至 7 天内进入提前续签（早于约 9 天失效），并按账户错开天数
func TestSessionAgingWindowBeforeNineDays(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	emails := []string{
		"user9@example.com",
		"user5@example.com",
		"user1@example.com",
		"user19@example.com",
		"user22@example.com",
	}
	makeAccount := func(id string, issued time.Time, bound *aistudio.BoundSession, withOAuth bool) *aistudio.Account {
		state := aistudio.StorageState{
			Cookies: []aistudio.StateCookie{
				{Name: "SID", Value: "sid", Domain: ".google.com", Path: "/", Expires: float64(issued.Add(chromeauth.MaxCookieAge).Unix()), Secure: true, HTTPOnly: true},
			},
		}
		if withOAuth {
			state.SetAuthExtension(aistudio.AuthExtension{
				Source: aistudio.AuthSource{Browser: "chrome", Email: id},
				OAuth:  &aistudio.ChromeOAuthMaterial{GaiaID: "g-" + id, RefreshToken: "rt"},
				Bound:  bound,
			})
		}
		return &aistudio.Account{
			ID: id, Config: aistudio.AccountConfig{Label: id, Enabled: true},
			State: aistudio.AccountReady, StoragePath: filepath.Join(t.TempDir(), "storage-state.json"), StorageState: state,
		}
	}

	triggerDays := make(map[int]int)
	for _, email := range emails {
		firstDay := -1
		for day := 1; day <= 9; day++ {
			issued := now.Add(-time.Duration(day) * 24 * time.Hour)
			pool := aistudio.NewAccountPool([]*aistudio.Account{makeAccount(email, issued, nil, true)}, 1)
			refresher := &authRuntimeRefresher{pool: pool}
			if refresher.sessionAging(email, now) {
				firstDay = day
				break
			}
		}
		if firstDay < 5 || firstDay > 7 {
			t.Fatalf("%s 首次触发提前续签为第 %d 天，期望在 5 至 7 天内（早于约 9 天失效）", email, firstDay)
		}
		triggerDays[firstDay]++
	}
	if len(triggerDays) < 2 {
		t.Fatalf("多个账户未错开续签天数: %v", triggerDays)
	}

	// 设备绑定会话与无 OAuth 材料的账户不触发提前续签
	old := now.Add(-8 * 24 * time.Hour)
	boundAcc := makeAccount("bound@example.com", old, &aistudio.BoundSession{ID: "sidts_session"}, true)
	noOAuthAcc := makeAccount("nooauth@example.com", old, nil, false)
	pool := aistudio.NewAccountPool([]*aistudio.Account{boundAcc, noOAuthAcc}, 1)
	refresher := &authRuntimeRefresher{pool: pool}
	if refresher.sessionAging("bound@example.com", now) {
		t.Fatalf("设备绑定会话不应触发提前续签")
	}
	if refresher.sessionAging("nooauth@example.com", now) {
		t.Fatalf("无 OAuth 材料账户不应触发提前续签")
	}
}
