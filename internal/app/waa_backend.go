package app

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// camoufoxHasDisplay 判断当前环境能否显示可见的 Camoufox 浏览器窗口，供测试替换
// 默认实现除平台显示检测外，在 /.dockerenv 或 /run/.containerenv 存在时视为无可见窗口
var camoufoxHasDisplay = defaultCamoufoxHasDisplay

func defaultCamoufoxHasDisplay() bool {
	if !camoufoxnative.HasDisplay() {
		return false
	}
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return false
		}
	}
	return true
}

// effectiveCamoufoxOptions 返回 Camoufox 后端实际生效的有头模式、共享浏览器开关与是否因无图形界面回退无头
func effectiveCamoufoxOptions(cfg config.Config, hasDisplay bool) (headed bool, sharedBrowser bool, noDisplayFallback bool) {
	if cfg.WAABackend != config.WAABackendCamoufox {
		return false, false, false
	}
	sharedBrowser = cfg.CamoufoxBrowserMode == config.CamoufoxBrowserModeShared
	if cfg.CamoufoxHeaded {
		if hasDisplay {
			return true, sharedBrowser, false
		}
		return false, sharedBrowser, true
	}
	return false, sharedBrowser, false
}

// camoufoxHostCleanupOnce 保证每进程仅在启动时后台清理一次宿主机遗留 Camoufox 快捷方式、跳转列表与通知标识
var camoufoxHostCleanupOnce sync.Once

// camoufoxWorkerPath 是 Camoufox 后端 Worker 选项中的可执行文件路径，Worker 启动时换成已就绪的 Camoufox
const camoufoxWorkerPath = "camoufox"

// prepareWAABackend 按 WAA 后端返回 Worker 路径与登录驱动
// SpiderMonkey 返回空路径并后台清理账户 Camoufox 缓存；Camoufox 后台下载并返回占位路径；登录始终用 Camoufox
func prepareWAABackend(cfg config.Config, requests *requestRegistry, accounts []*aistudio.Account, proxy func() string) (string, aistudio.IsolatedLoginDriver) {
	camoufoxnative.ConfigureSource(cfg.CamoufoxPath, cfg.CamoufoxVersion)
	go removeStaleCamoufoxProfiles(requests)
	removeStaleCamoufoxHostArtifactsAsync(requests)
	login := camoufoxLoginDriver{proxy: proxy, timeout: cfg.RequestTimeout}
	if cfg.WAABackend == config.WAABackendSpiderMonkey {
		requests.logStage("service", "INFO", api.LogStage{Name: "运行时装配", Step: 2, Steps: 3}, "使用 SpiderMonkey WAA 后端", "accounts", len(accounts))
		if len(accounts) > 0 {
			targets := make([]struct{ id, storage string }, len(accounts))
			for i, account := range accounts {
				targets[i] = struct{ id, storage string }{id: account.ID, storage: account.StoragePath}
			}
			go func() {
				for _, target := range targets {
					if err := camoufoxnative.RemoveAccountCache(target.storage); err != nil {
						requests.log(target.id, "WARN", "Camoufox 缓存清理失败", "error", err)
					}
				}
			}()
		}
		return "", login
	}
	requests.logStage("service", "INFO", api.LogStage{Name: "运行时装配", Step: 2, Steps: 3}, "使用 Camoufox WAA 后端", "accounts", len(accounts))
	if build, ok := camoufoxnative.ResolveBuildNotice(); ok {
		if build.Warning != "" {
			requests.log("service", "WARN", build.Warning, "version", build.Version, "builtin_version", camoufoxnative.BuiltinVersion())
		}
		if len(build.UnavailableFeatures) > 0 {
			requests.log("service", "WARN", "当前 Camoufox 缺少部分自建改动，对应功能不可用", "version", build.Version, "unavailable_features", build.UnavailableFeatures)
		}
	}
	if _, _, noDisplayFallback := effectiveCamoufoxOptions(cfg, camoufoxHasDisplay()); noDisplayFallback {
		requests.log("service", "WARN", "当前环境没有图形界面，Camoufox 有头模式不可用，改按无头模式运行")
	}
	camoufoxnative.PrepareInBackground(proxy())
	return camoufoxWorkerPath, login
}

func removeStaleCamoufoxProfiles(requests *requestRegistry) {
	if removed, err := camoufoxnative.RemoveStaleProfiles(); err != nil {
		requests.log("service", "WARN", "遗留 Camoufox profile 清理失败", "removed", removed, "error", err)
	} else if removed > 0 {
		requests.log("service", "INFO", "遗留 Camoufox profile 已清理", "removed", removed)
	}
}

func removeStaleCamoufoxHostArtifactsAsync(requests *requestRegistry) {
	camoufoxHostCleanupOnce.Do(func() {
		go func() {
			result, err := camoufoxnative.RemoveStaleHostArtifacts()
			if err != nil {
				requests.log("service", "WARN", "遗留 Camoufox 系统快捷方式清理失败", "shortcuts", result.Shortcuts, "jumplists", result.JumpLists, "toasts", result.ToastAppIDs, "error", err)
				return
			}
			if result.Total() > 0 {
				requests.log("service", "INFO", "遗留 Camoufox 系统快捷方式已清理", "shortcuts", result.Shortcuts, "jumplists", result.JumpLists, "toasts", result.ToastAppIDs)
			}
		}()
	})
}

// newWAAWorker 按 ExecutablePath 启动账户 Worker：空路径走 SpiderMonkey，非空经 ReadyPath 取 Camoufox
// Camoufox 尚未就绪时返回准备进度或失败原因
func newWAAWorker(ctx context.Context, accountID string, options camoufoxnative.Options) (*aistudio.NativeWorker, error) {
	if options.ExecutablePath == "" {
		return aistudio.NewSpiderMonkeyWorker(ctx, accountID, options)
	}
	path, err := camoufoxnative.ReadyPath()
	if err != nil {
		return nil, err
	}
	options.ExecutablePath = path
	return aistudio.NewNativeWorker(ctx, accountID, options)
}

// camoufoxLoginDriver 在登录时准备 Camoufox，同一进程内的登录与生成服务共用一次进行中的下载
type camoufoxLoginDriver struct {
	proxy   func() string
	timeout time.Duration
}

// Login 等 Camoufox 就绪后执行隔离登录
func (driver camoufoxLoginDriver) Login(ctx context.Context, request aistudio.IsolatedLoginRequest) (aistudio.IsolatedLoginResult, error) {
	proxy := ""
	if driver.proxy != nil {
		proxy = driver.proxy()
	}
	path, err := camoufoxnative.Prepare(ctx, proxy)
	if err != nil {
		return aistudio.IsolatedLoginResult{}, err
	}
	login, err := aistudio.NewNativeLoginDriver(path, driver.timeout)
	if err != nil {
		return aistudio.IsolatedLoginResult{}, err
	}
	return login.Login(ctx, request)
}

// RefreshSession 使用按需准备的 Camoufox 无头续期会话 Cookie
var _ aistudio.SessionRefresher = (*camoufoxLoginDriver)(nil)

func (driver camoufoxLoginDriver) RefreshSession(
	ctx context.Context, request aistudio.IsolatedLoginRequest, state aistudio.StorageState,
) (aistudio.SessionRefresh, error) {
	proxy := ""
	if driver.proxy != nil {
		proxy = driver.proxy()
	}
	path, err := camoufoxnative.Prepare(ctx, proxy)
	if err != nil {
		return aistudio.SessionRefresh{}, err
	}
	login, err := aistudio.NewNativeLoginDriver(path, driver.timeout)
	if err != nil {
		return aistudio.SessionRefresh{}, err
	}
	return login.RefreshSession(ctx, request, state)
}

// Verify 等 Camoufox 就绪后打开账户验证页并自动再核对，返回账户是否仍需验证（准备失败时保守返回 true）
func (driver camoufoxLoginDriver) Verify(ctx context.Context, request aistudio.AccountVerifyRequest) (bool, error) {
	proxy := ""
	if driver.proxy != nil {
		proxy = driver.proxy()
	}
	path, err := camoufoxnative.Prepare(ctx, proxy)
	if err != nil {
		return true, err
	}
	login, err := aistudio.NewNativeLoginDriver(path, driver.timeout)
	if err != nil {
		return true, err
	}
	return login.Verify(ctx, request)
}
