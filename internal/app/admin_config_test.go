package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

type stubStateService struct {
	managedService
	state string
}

func (s *stubStateService) State() string { return s.state }

// TestAdminConfig 验证凭据保存、密码保留、热加载键不触发重启与仅必要键触发重启标记
func TestNeonHedgeEnvironmentOverrides(t *testing.T) {
	t.Setenv("NEON_HEDGE_ENABLED", "false")
	t.Setenv("NEON_HEDGE_SECONDS", "52")
	path := filepath.Join(t.TempDir(), ".env")
	pool := aistudio.NewAccountPool(nil, 1)
	admin := &runtimeAdmin{configPath: path, requests: newRequestRegistry(), pool: pool, service: &trackedService{pool: pool}}
	value, err := admin.RuntimeConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	*value.NeonHedgeEnabled, *value.NeonHedgeSeconds = true, 17
	got, err := admin.UpdateRuntimeConfig(t.Context(), value)
	if err != nil {
		t.Fatal(err)
	}
	if *got.NeonHedgeEnabled || *got.NeonHedgeSeconds != 52 {
		t.Fatal("admin update overrode environment-locked Neon configuration")
	}
}

func TestAdminConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	cfg := config.Default()
	cfg.AdminAuthEnabled = true
	cfg.AdminUsername = "operator"
	cfg.AdminPassword = "test-password"
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := aistudio.NewAccountPool(nil, 1)
	requests := newRequestRegistry()
	admin := &runtimeAdmin{configPath: path, requests: requests, pool: pool, service: &trackedService{pool: pool}}
	value, err := admin.RuntimeConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "test-password") || !value.AdminPasswordSet || !value.BuildNativeNonstream {
		t.Fatalf("config=%s", raw)
	}
	if value.AccountSwitchInterval != config.AccountSwitchIntervalOff || value.MaxQuotaSwitches != config.MaxQuotaSwitchesOff {
		t.Fatalf("default switch policy = interval:%q quota:%q", value.AccountSwitchInterval, value.MaxQuotaSwitches)
	}
	value.Proxy = "http://127.0.0.1:1234"
	value.AutoStart = true
	value.AccountSwitchInterval = "5"
	value.MaxQuotaSwitches = "1"
	if _, err := admin.UpdateRuntimeConfig(ctx, value); err != nil {
		t.Fatal(err)
	}
	saved, err := config.Load(path)
	if err != nil || saved.AdminPassword != cfg.AdminPassword {
		t.Fatalf("password changed: %v", err)
	}
	if !saved.AutoStart || saved.AccountSwitchInterval != "5" || saved.MaxQuotaSwitches != "1" {
		t.Fatalf("saved fields mismatch: auto_start=%v interval=%q quota=%q", saved.AutoStart, saved.AccountSwitchInterval, saved.MaxQuotaSwitches)
	}
	stateSvc := &stubStateService{state: "RUNNING"}
	requests.start(aistudio.GenerateRequest{ID: "req-active", Model: "gemini-flash-latest"}, func() {})
	manager := &runtimeManager{
		activeManagement: cfg,
		requests:         requests,
		current:          &runtimeGeneration{service: stateSvc, config: cfg},
	}
	password := "new-test-password"
	value.AdminPassword = &password
	value.APIKey = "new-hot-api-key"
	value.BuildNativeNonstream = false
	value.YouTubeLinks = false
	value.StripThoughtSignatures = true
	value.ContinuationRewrite = false
	value.ContinuationPrompt = "custom prompt"
	value.RequestTimeout = "90s"
	value.InitTimeout = "45s"
	value.FirstEventTimeout = "30"
	if value.NeonHedgeEnabled == nil || !*value.NeonHedgeEnabled || value.NeonHedgeSeconds == nil || *value.NeonHedgeSeconds != 30 {
		t.Fatal("expected Neon defaults enabled with 30s wait")
	}
	*value.NeonHedgeEnabled = false
	*value.NeonHedgeSeconds = 42
	value.FirstEventHedge = "10"
	value.FirstEventHedgeModels = "gemini-2.5-pro"
	value.UpstreamChannels = []string{"playground", "build"}
	value.DiscoverHiddenModels = true
	value, err = admin.UpdateRuntimeConfig(ctx, value)
	if err != nil {
		t.Fatal(err)
	}
	if *value.NeonHedgeEnabled || *value.NeonHedgeSeconds != 42 {
		t.Fatal("custom Neon wait must persist when disabled")
	}
	decorated := manager.decorateRuntimeConfig(value, cfg)
	if decorated.ManagementRestartRequired || decorated.ServiceRestartRequired || decorated.AdminPassword != nil || decorated.ActiveRequests != 1 {
		t.Fatalf("hot reload fields should not require restart and should report active_requests=1: %+v", decorated)
	}
	// 仅修改监听地址或预览监听地址才触发管理进程重启
	value.ListenAddr = "127.0.0.1:2999"
	decorated = manager.decorateRuntimeConfig(value, cfg)
	if !decorated.ManagementRestartRequired {
		t.Fatalf("listen_addr change should require management restart: %+v", decorated)
	}
	value.ListenAddr = cfg.ListenAddr
	value.PreviewListenAddr = "127.0.0.1:3050"
	decorated = manager.decorateRuntimeConfig(value, cfg)
	if !decorated.ManagementRestartRequired {
		t.Fatalf("preview_listen_addr change should require management restart: %+v", decorated)
	}
	value.PreviewListenAddr = cfg.PreviewListenAddr
	// 修改 WAA_BACKEND / AISTUDIO_AUTH_STATES 仅在生成服务运行时触发重启标记，已停止时不触发
	value.WAABackend = config.WAABackendCamoufox
	stateSvc.state = "STOPPED"
	if got := manager.decorateRuntimeConfig(value, cfg); got.ServiceRestartRequired {
		t.Fatalf("stopped service should not require restart: %+v", got)
	}
	stateSvc.state = "RUNNING"
	if got := manager.decorateRuntimeConfig(value, cfg); !got.ServiceRestartRequired {
		t.Fatalf("running service should require restart on WAA_BACKEND change: %+v", got)
	}
	value.WAABackend = cfg.WAABackend
	value.AuthStates = "auth-other"
	if got := manager.decorateRuntimeConfig(value, cfg); !got.ServiceRestartRequired {
		t.Fatalf("running service should require restart on AISTUDIO_AUTH_STATES change: %+v", got)
	}
	value.AuthStates = cfg.AuthStates
	// 非法换号间隔与额度换号上限返回 400
	badInterval := value
	badInterval.AccountSwitchInterval = "0"
	if _, err := admin.UpdateRuntimeConfig(ctx, badInterval); err == nil {
		t.Fatal("ACCOUNT_SWITCH_INTERVAL=0 should be rejected")
	}
	badQuota := value
	badQuota.MaxQuotaSwitches = "-1"
	if _, err := admin.UpdateRuntimeConfig(ctx, badQuota); err == nil {
		t.Fatal("MAX_QUOTA_SWITCHES=-1 should be rejected")
	}
	value.AdminPassword = new(string)
	_, err = admin.UpdateRuntimeConfig(ctx, value)
	var status interface{ HTTPStatus() int }
	if !errors.As(err, &status) || status.HTTPStatus() != http.StatusBadRequest {
		t.Fatalf("empty enabled password error = %v", err)
	}
	value.AdminAuthEnabled = false
	if _, err := admin.UpdateRuntimeConfig(ctx, value); err != nil {
		t.Fatal(err)
	}
}

// TestCamoufoxAdvancedAdminConfigAndOptions 核对 Camoufox 高级设置的管理端保存、重启标记、无图形环境回退与 Worker 选项传递
func TestCamoufoxAdvancedAdminConfigAndOptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	cfg := config.Default()
	cfg.WAABackend = config.WAABackendCamoufox
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	origHasDisplay := camoufoxHasDisplay
	t.Cleanup(func() { camoufoxHasDisplay = origHasDisplay })
	camoufoxHasDisplay = func() bool { return false }

	ctx := context.Background()
	pool := aistudio.NewAccountPool(nil, 1)
	requests := newRequestRegistry()
	admin := &runtimeAdmin{configPath: path, requests: requests, pool: pool, service: &trackedService{pool: pool}}

	value, err := admin.RuntimeConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if value.CamoufoxHeaded || value.CamoufoxBrowserMode != config.CamoufoxBrowserModeIsolated || value.CamoufoxDisplayAvailable {
		t.Fatalf("initial value = %+v", value)
	}

	// 非法浏览器实例方式返回 400
	bad := value
	bad.CamoufoxBrowserMode = "invalid"
	if _, err := admin.UpdateRuntimeConfig(ctx, bad); err == nil {
		t.Fatal("invalid CAMOUFOX_BROWSER_MODE should fail")
	}

	// 保存非默认值并核对生成服务重启标记
	value.CamoufoxHeaded = true
	value.CamoufoxBrowserMode = config.CamoufoxBrowserModeShared
	updated, err := admin.UpdateRuntimeConfig(ctx, value)
	if err != nil {
		t.Fatal(err)
	}
	if !updated.CamoufoxHeaded || updated.CamoufoxBrowserMode != config.CamoufoxBrowserModeShared {
		t.Fatalf("updated = %+v", updated)
	}

	stateSvc := &stubStateService{state: "RUNNING"}
	manager := &runtimeManager{
		activeManagement: cfg,
		requests:         requests,
		current:          &runtimeGeneration{service: stateSvc, config: cfg},
	}
	if got := manager.decorateRuntimeConfig(updated, cfg); got.ServiceRestartRequired {
		t.Fatalf("camoufox running service should apply camoufox advanced change on next request without restart: %+v", got)
	}
	// SpiderMonkey 后端运行时同样不因 Camoufox 高级设置要求重启
	smCfg := config.Default()
	smUpdated := updated
	smUpdated.WAABackend = config.WAABackendSpiderMonkey
	if got := manager.decorateRuntimeConfig(smUpdated, smCfg); got.ServiceRestartRequired {
		t.Fatalf("spidermonkey running service should not require restart: %+v", got)
	}

	// 核对 CAMOUFOX_PATH / CAMOUFOX_VERSION 校验（缺失路径与非法版本拒绝，自定义值在 Camoufox 运行中触发重启标记）
	missingPath := value
	missingPath.CamoufoxPath = filepath.Join(t.TempDir(), "missing-camoufox")
	if _, err := admin.UpdateRuntimeConfig(ctx, missingPath); err == nil {
		t.Fatal("missing CAMOUFOX_PATH should fail")
	}
	badVer := value
	badVer.CamoufoxVersion = "../bad"
	if _, err := admin.UpdateRuntimeConfig(ctx, badVer); err == nil {
		t.Fatal("invalid CAMOUFOX_VERSION should fail")
	}
	withVer := value
	withVer.CamoufoxVersion = "158.0.1-clock.2"
	savedWithVer, err := admin.UpdateRuntimeConfig(ctx, withVer)
	if err != nil {
		t.Fatalf("different major CAMOUFOX_VERSION should be allowed: %v", err)
	}
	if got := manager.decorateRuntimeConfig(savedWithVer, cfg); !got.ServiceRestartRequired {
		t.Fatalf("changing camoufox_version while camoufox backend running should require restart: %+v", got)
	}
	smUpdated.CamoufoxVersion = "158.0.1-clock.2"
	if got := manager.decorateRuntimeConfig(smUpdated, smCfg); got.ServiceRestartRequired {
		t.Fatalf("spidermonkey running service should not require restart on camoufox_version change: %+v", got)
	}

	// 核对 effectiveCamoufoxOptions 全部组合（有头与共用可自由组合，无显示环境回退无头）
	headed, shared, fallback := effectiveCamoufoxOptions(config.Config{
		WAABackend:          config.WAABackendCamoufox,
		CamoufoxHeaded:      true,
		CamoufoxBrowserMode: config.CamoufoxBrowserModeShared,
	}, true)
	if !headed || !shared || fallback {
		t.Fatalf("headed shared with display = (%v, %v, %v), want (true, true, false)", headed, shared, fallback)
	}
	headed, shared, fallback = effectiveCamoufoxOptions(config.Config{
		WAABackend:          config.WAABackendCamoufox,
		CamoufoxHeaded:      true,
		CamoufoxBrowserMode: config.CamoufoxBrowserModeIsolated,
	}, true)
	if !headed || shared || fallback {
		t.Fatalf("headed isolated with display = (%v, %v, %v), want (true, false, false)", headed, shared, fallback)
	}
	headed, shared, fallback = effectiveCamoufoxOptions(config.Config{
		WAABackend:          config.WAABackendCamoufox,
		CamoufoxHeaded:      true,
		CamoufoxBrowserMode: config.CamoufoxBrowserModeShared,
	}, false)
	if headed || !shared || !fallback {
		t.Fatalf("headed shared without display = (%v, %v, %v), want (false, true, true)", headed, shared, fallback)
	}
	headed, shared, fallback = effectiveCamoufoxOptions(config.Config{
		WAABackend:          config.WAABackendCamoufox,
		CamoufoxHeaded:      false,
		CamoufoxBrowserMode: config.CamoufoxBrowserModeShared,
	}, true)
	if headed || !shared || fallback {
		t.Fatalf("headless shared = (%v, %v, %v), want (false, true, false)", headed, shared, fallback)
	}
	headed, shared, fallback = effectiveCamoufoxOptions(config.Config{
		WAABackend:          config.WAABackendCamoufox,
		CamoufoxHeaded:      false,
		CamoufoxBrowserMode: config.CamoufoxBrowserModeIsolated,
	}, true)
	if headed || shared || fallback {
		t.Fatalf("headless isolated = (%v, %v, %v), want (false, false, false)", headed, shared, fallback)
	}
	for _, hasDisplay := range []bool{true, false} {
		headed, shared, fallback = effectiveCamoufoxOptions(config.Config{
			WAABackend:          config.WAABackendSpiderMonkey,
			CamoufoxHeaded:      true,
			CamoufoxBrowserMode: config.CamoufoxBrowserModeShared,
		}, hasDisplay)
		if headed || shared || fallback {
			t.Fatalf("spidermonkey with headed (hasDisplay=%v) = (%v, %v, %v), want (false, false, false)", hasDisplay, headed, shared, fallback)
		}
	}

	// 核对 SetCamoufoxOptions 与 workerConfigFor 传递 Headless 与 SharedBrowser，以及热切换不匹配判定
	acct := &aistudio.Account{ID: "a@example.com", StoragePath: filepath.Join(t.TempDir(), "state.json")}
	wmHeaded := &accountWorkerManager{camoufox: camoufoxWorkerPath, accounts: map[string]*accountWorker{
		acct.ID: {id: acct.ID, config: camoufoxnative.Options{ExecutablePath: camoufoxWorkerPath, Headless: true, SharedBrowser: false}},
	}}
	if !wmHeaded.SetCamoufoxOptions(true, true) {
		t.Fatal("SetCamoufoxOptions(true, true) should report changed")
	}
	if wmHeaded.SetCamoufoxOptions(true, true) {
		t.Fatal("duplicate SetCamoufoxOptions(true, true) should report unchanged")
	}
	if wmHeaded.accounts[acct.ID].config.Headless || !wmHeaded.accounts[acct.ID].config.SharedBrowser {
		t.Fatalf("existing account config after SetCamoufoxOptions(true, true) = %+v, want Headless=false SharedBrowser=true", wmHeaded.accounts[acct.ID].config)
	}
	if opts := wmHeaded.workerConfigFor(acct, aistudio.AccountConfig{}); opts.Headless || !opts.SharedBrowser {
		t.Fatalf("headed shared worker opts = %+v, want Headless=false SharedBrowser=true", opts)
	}
	// 模拟已运行无头独立 Worker，切到有头共用后应被识别为不匹配（已有租约继续沿用原 Worker，由独占空闲路径关闭）
	wmHeaded.accounts[acct.ID].worker = &stubManagedWorker{NativeWorker: &aistudio.NativeWorker{}}
	wmHeaded.accounts[acct.ID].workerHeadless = true
	wmHeaded.accounts[acct.ID].workerSharedBrowser = false
	if !wmHeaded.accounts[acct.ID].camoufoxModeMismatchLocked() {
		t.Fatal("running headless isolated worker should mismatch headed shared target")
	}
	wmHeadless := &accountWorkerManager{camoufox: camoufoxWorkerPath, accounts: map[string]*accountWorker{
		acct.ID: {id: acct.ID, config: camoufoxnative.Options{ExecutablePath: camoufoxWorkerPath, Headless: false, SharedBrowser: false}},
	}}
	wmHeadless.SetCamoufoxOptions(false, true)
	if !wmHeadless.accounts[acct.ID].config.Headless || !wmHeadless.accounts[acct.ID].config.SharedBrowser {
		t.Fatalf("existing account config after SetCamoufoxOptions(false, true) = %+v, want Headless=true SharedBrowser=true", wmHeadless.accounts[acct.ID].config)
	}
	if opts := wmHeadless.workerConfigFor(acct, aistudio.AccountConfig{}); !opts.Headless || !opts.SharedBrowser {
		t.Fatalf("headless shared worker opts = %+v, want Headless=true SharedBrowser=true", opts)
	}
}

// stubManagedWorker 是用于生命周期单测的带桩关闭计数 Worker，状态始终为就绪
type stubManagedWorker struct {
	*aistudio.NativeWorker
	closeCalls atomic.Int32
}

func (worker *stubManagedWorker) Retire() {}

func (worker *stubManagedWorker) State() aistudio.WorkerState {
	return aistudio.WorkerState{Phase: aistudio.WorkerReady}
}

func (worker *stubManagedWorker) Close() error {
	worker.closeCalls.Add(1)
	return nil
}

// TestCamoufoxHotConfigDoesNotInterruptInFlightLease 验证同账户存在两条在途普通租约时保存有头/共用设置，
// 第二条已持租约请求不会提前关闭第一条在途流所用的旧 Worker；新到达的第三条租约等待全部在途租约释放并关闭旧 Worker 后才继续
func TestCamoufoxHotConfigDoesNotInterruptInFlightLease(t *testing.T) {
	dir := t.TempDir()
	acctDir := filepath.Join(dir, "a@example.com")
	if err := os.MkdirAll(acctDir, 0o700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(acctDir, "storage-state.json")
	if err := os.WriteFile(statePath, []byte(`{"cookies":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	acct := &aistudio.Account{
		ID:          "a@example.com",
		Directory:   acctDir,
		StoragePath: statePath,
		RuntimePath: filepath.Join(acctDir, "runtime-state.json"),
		State:       aistudio.AccountReady,
		Config:      aistudio.AccountConfig{Label: "a@example.com", Enabled: true},
	}
	pool := aistudio.NewAccountPool([]*aistudio.Account{acct}, 2)
	manager := newAccountWorkerManager(pool, []*aistudio.Account{acct}, newRequestRegistry(), camoufoxWorkerPath, "", 5*time.Second, 1, 1, 1)
	defer func() { _ = manager.Close() }()

	aw := manager.accounts[acct.ID]
	oldWorker := &stubManagedWorker{NativeWorker: &aistudio.NativeWorker{}}
	aw.mu.Lock()
	aw.worker = oldWorker
	aw.workerHeadless = true
	aw.workerSharedBrowser = false
	aw.warm.Store(true)
	aw.mu.Unlock()

	// 请求 A 正在流式输出，请求 B 已拿到同账户第二条普通租约（PER_ACCOUNT_CONCURRENCY=2）
	leaseA, ok, err := pool.TryAcquireFor(context.Background(), aistudio.AccountSelection{AccountID: acct.ID})
	if err != nil || !ok {
		t.Fatalf("acquire leaseA: ok=%v err=%v", ok, err)
	}
	defer func() {
		if leaseA != nil {
			_ = leaseA.Release()
		}
	}()
	leaseB, ok, err := pool.TryAcquireFor(context.Background(), aistudio.AccountSelection{AccountID: acct.ID})
	if err != nil || !ok {
		t.Fatalf("acquire leaseB: ok=%v err=%v", ok, err)
	}
	defer func() {
		if leaseB != nil {
			_ = leaseB.Release()
		}
	}()

	// 保存设置：无头独立 -> 有头共用
	if !manager.SetCamoufoxOptions(true, true) {
		t.Fatal("SetCamoufoxOptions(true, true) should report changed")
	}

	// 请求 B 在持有普通租约期间进入准备路径，拿回请求 A 正在使用的旧 Worker 且不关闭它
	preparer, err := manager.startReservedWorker(aistudio.ContextWithAccountLease(context.Background(), leaseB), acct.ID)
	if err != nil || preparer == nil || preparer.worker != oldWorker {
		t.Fatalf("请求 B 准备 Worker：err=%v preparer=%+v，期望拿回旧 Worker", err, preparer)
	}

	aw.mu.Lock()
	stillOld := aw.worker == oldWorker
	aw.mu.Unlock()
	if !stillOld || oldWorker.closeCalls.Load() != 0 {
		t.Fatalf("请求 B 持普通租约准备期间提前关闭了请求 A 正在使用的旧 Worker: stillOld=%v closeCalls=%d", stillOld, oldWorker.closeCalls.Load())
	}
	if gen := aw.generation.Load(); gen != 0 {
		t.Fatalf("请求 A 结束前旧 Worker 世代发生变更: %d", gen)
	}

	// 新到达的请求 C 必须等待全部在途租约释放且旧 Worker 切换关闭后才拿到租约
	leaseCCh := make(chan *aistudio.AccountLease, 1)
	leaseCErrCh := make(chan error, 1)
	ctxC, cancelC := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelC()
	go func() {
		l, e := pool.AcquireFor(ctxC, aistudio.AccountSelection{AccountID: acct.ID})
		if e != nil {
			leaseCErrCh <- e
			return
		}
		leaseCCh <- l
	}()

	// 释放 B 后请求 A 仍在途，旧 Worker 仍不得关闭，且请求 C 不得抢先拿到租约
	_ = leaseB.Release()
	leaseB = nil
	select {
	case l := <-leaseCCh:
		_ = l.Release()
		t.Fatal("请求 A 仍在途时请求 C 提前拿到了租约，绕过了切换等待")
	case err := <-leaseCErrCh:
		t.Fatalf("请求 C 意外失败: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	aw.mu.Lock()
	stillOldAfterB := aw.worker == oldWorker
	aw.mu.Unlock()
	if !stillOldAfterB || oldWorker.closeCalls.Load() != 0 {
		t.Fatalf("仅释放请求 B、请求 A 仍在途时旧 Worker 已被提前关闭: stillOld=%v closeCalls=%d", stillOldAfterB, oldWorker.closeCalls.Load())
	}

	// 释放最后一条在途租约 A 后，独占切换路径应关闭旧 Worker，随后请求 C 立即拿到租约并见到新配置
	_ = leaseA.Release()
	leaseA = nil

	var leaseC *aistudio.AccountLease
	select {
	case leaseC = <-leaseCCh:
	case err := <-leaseCErrCh:
		t.Fatalf("请求 C 等待切换后获取租约失败: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("释放全部在途租约后，请求 C 超时未解除阻塞")
	}
	defer func() { _ = leaseC.Release() }()

	aw.mu.Lock()
	workerAfterSwitch := aw.worker
	cfgAfterSwitch := aw.config
	aw.mu.Unlock()
	if workerAfterSwitch != nil || oldWorker.closeCalls.Load() != 1 {
		t.Fatalf("全部在途租约结束后旧 Worker 未被独占路径关闭: worker=%v closeCalls=%d", workerAfterSwitch, oldWorker.closeCalls.Load())
	}
	if gen := aw.generation.Load(); gen != 1 {
		t.Fatalf("独占路径关闭旧 Worker 后世代应递增为 1，实际 %d", gen)
	}
	if cfgAfterSwitch.Headless || !cfgAfterSwitch.SharedBrowser {
		t.Fatalf("切换后目标配置错误: %+v, want Headless=false SharedBrowser=true", cfgAfterSwitch)
	}
}

type noopRunningService struct {
	stubStateService
}

func (s *noopRunningService) ApplyCapacity(int, int, int, int) {}
func (s *noopRunningService) SetAPIKeyAccounts(map[string][]string) {}
func (s *noopRunningService) SetRequestPolicy([]config.ModelAlias, int) {}
func (s *noopRunningService) ApplyHotConfig(config.Config) {}
func (s *noopRunningService) ApplyChannelsAndHidden(config.Config) {}

// TestUpdateRuntimeConfigDoesNotClearRunningCamoufoxSource 验证运行 Camoufox 后端时同时把后端改为 SpiderMonkey 并修改来源，不清空运行中的准备状态
func TestUpdateRuntimeConfigDoesNotClearRunningCamoufoxSource(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".env")
	exeName := "camoufox.exe"
	cfDir := filepath.Join(dir, "cf-active")
	if err := os.MkdirAll(cfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfExe := filepath.Join(cfDir, exeName)
	if err := os.WriteFile(cfExe, []byte("stub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfDir, "application.ini"), []byte("[App]\nVersion=159.0-beta.44-stealth.2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { camoufoxnative.ConfigureSource("", "") })
	camoufoxnative.ConfigureSource(cfExe, "")
	if got, err := camoufoxnative.Prepare(context.Background(), ""); err != nil || got != cfExe {
		t.Fatalf("initial Prepare = %q, %v", got, err)
	}

	cfg := config.Default()
	cfg.WAABackend = config.WAABackendCamoufox
	cfg.CamoufoxPath = cfExe
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	pool := aistudio.NewAccountPool(nil, 1)
	requests := newRequestRegistry()
	admin := &runtimeAdmin{configPath: cfgPath, requests: requests, pool: pool, service: &trackedService{pool: pool}}
	stateSvc := &noopRunningService{stubStateService: stubStateService{state: "RUNNING"}}
	manager := &runtimeManager{
		configPath:       cfgPath,
		activeManagement: cfg,
		requests:         requests,
		logs:             &logOutput{dir: t.TempDir()},
		current:          &runtimeGeneration{service: stateSvc, admin: admin, config: cfg},
	}

	value, err := admin.RuntimeConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	value.WAABackend = config.WAABackendSpiderMonkey
	value.CamoufoxPath = ""
	value.CamoufoxVersion = "159.0-beta.44-stealth.1"
	if _, err := manager.UpdateRuntimeConfig(context.Background(), value); err != nil {
		t.Fatal(err)
	}
	ready, err := camoufoxnative.ReadyPath()
	if err != nil || ready != cfExe {
		t.Fatalf("saving spidermonkey+new source cleared running Camoufox ready state: ready=%q err=%v", ready, err)
	}
}
