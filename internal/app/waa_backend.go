package app

import (
	"context"
	"sync"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// camoufoxHostCleanupOnce 保证每进程仅在启动时后台清理一次宿主机遗留 Camoufox 快捷方式、跳转列表与通知标识
var camoufoxHostCleanupOnce sync.Once

// camoufoxWorkerPath 是 Camoufox 后端 Worker 选项中的可执行文件路径，Worker 启动时换成已就绪的 Camoufox
const camoufoxWorkerPath = "camoufox"

// prepareWAABackend 按 WAA 后端返回 Worker 选项中的 Camoufox 路径与账户登录驱动，Camoufox 后端在后台准备 Camoufox
func prepareWAABackend(cfg config.Config, requests *requestRegistry, accounts []*aistudio.Account, proxy func() string) (string, aistudio.IsolatedLoginDriver) {
	removeStaleCamoufoxProfiles(requests)
	removeStaleCamoufoxHostArtifactsAsync(requests)
	login := camoufoxLoginDriver{proxy: proxy}
	if cfg.WAABackend == config.WAABackendSpiderMonkey {
		requests.logStage("service", "INFO", api.LogStage{Name: "运行时装配", Step: 2, Steps: 3}, "使用 SpiderMonkey WAA 后端", "accounts", len(accounts))
		for _, account := range accounts {
			if err := camoufoxnative.RemoveAccountCache(account.StoragePath); err != nil {
				requests.log(account.ID, "WARN", "Camoufox 缓存清理失败", "error", err)
			}
		}
		return "", login
	}
	requests.logStage("service", "INFO", api.LogStage{Name: "运行时装配", Step: 2, Steps: 3}, "使用 Camoufox WAA 后端", "accounts", len(accounts))
	camoufoxnative.PrepareInBackground(proxy())
	return camoufoxWorkerPath, login
}

// removeStaleCamoufoxProfiles 清理上次进程遗留的 Camoufox profile
func removeStaleCamoufoxProfiles(requests *requestRegistry) {
	if removed, err := camoufoxnative.RemoveStaleProfiles(); err != nil {
		requests.log("service", "WARN", "遗留 Camoufox profile 清理失败", "removed", removed, "error", err)
	} else if removed > 0 {
		requests.log("service", "INFO", "遗留 Camoufox profile 已清理", "removed", removed)
	}
}

// removeStaleCamoufoxHostArtifactsAsync 在后台清理宿主机遗留的 Camoufox 开始菜单快捷方式、跳转列表与通知标识，不阻塞启动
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

// newWAAWorker 启动账户的 Camoufox 或 SpiderMonkey Worker，Camoufox 尚未就绪时返回正在准备的进度或准备失败的原因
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
	proxy func() string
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
	login, err := aistudio.NewNativeLoginDriver(path)
	if err != nil {
		return aistudio.IsolatedLoginResult{}, err
	}
	return login.Login(ctx, request)
}

// Verify 等 Camoufox 就绪后打开账户验证页并自动再核对
func (driver camoufoxLoginDriver) Verify(ctx context.Context, request aistudio.AccountVerifyRequest) (bool, error) {
	proxy := ""
	if driver.proxy != nil {
		proxy = driver.proxy()
	}
	path, err := camoufoxnative.Prepare(ctx, proxy)
	if err != nil {
		return true, err
	}
	login, err := aistudio.NewNativeLoginDriver(path)
	if err != nil {
		return true, err
	}
	return login.Verify(ctx, request)
}
