package app

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
)

// proxyProbeInterval 为代理池后台定时探测的间隔
const proxyProbeInterval = 5 * time.Minute

// proxyProbeTarget 为代理探测建立 TCP 隧道的目标地址
const proxyProbeTarget = "aistudio.google.com:443"

// checkProxy 经代理向 AI Studio 建立 TCP 隧道（单次拨号超时 15s），proxy 为空时直连，建连成功即判定出口可用并关闭连接
func checkProxy(ctx context.Context, proxy string) error {
	var dialer proxydial.ContextDialer = &net.Dialer{}
	if proxy = strings.TrimSpace(proxy); proxy != "" {
		parsed, err := url.Parse(proxy)
		if err != nil {
			return err
		}
		if dialer, err = proxydial.Dialer(parsed); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	connection, err := dialer.DialContext(ctx, "tcp", proxyProbeTarget)
	if err != nil {
		return err
	}
	return connection.Close()
}

// CheckProxies 手动检测当前池中的出口。与定时探测分离，避免一次诊断触发账户换绑。
func (manager *runtimeManager) CheckProxies(ctx context.Context, indices []int) ([]api.ProxyCheck, error) {
	if !manager.proxyCheckMu.TryLock() {
		return nil, &adminOperationError{status: http.StatusConflict, code: "proxy_check_busy", message: "Proxy check in progress"}
	}
	defer manager.proxyCheckMu.Unlock()
	current, done := manager.generation()
	_, pool := current.admin.ProxyState()
	done()
	return checkProxyBatch(ctx, pool, indices, checkProxy)
}

func checkProxyBatch(ctx context.Context, pool []api.AdminProxy, indices []int, check func(context.Context, string) error) ([]api.ProxyCheck, error) {
	seen := make(map[int]bool)
	for _, index := range indices {
		if index < 0 || index >= len(pool) || seen[index] {
			return nil, invalidConfigError(errors.New("Invalid proxy selection"))
		}
		seen[index] = true
	}
	results := make([]api.ProxyCheck, len(indices))
	var workers sync.WaitGroup
	const parallel = 6
	for worker := range min(parallel, len(indices)) {
		workers.Go(func() {
			for i := worker; i < len(indices) && ctx.Err() == nil; i += parallel {
				index := indices[i]
				start := time.Now()
				err := check(ctx, pool[index].Proxy)
				results[i] = api.ProxyCheck{Index: index, Available: err == nil, DurationMS: time.Since(start).Milliseconds(), CheckedAt: time.Now().UTC()}
			}
		})
	}
	workers.Wait()
	return results, ctx.Err()
}

// networkReachable 判断启用账户的出口中是否有能连到 AI Studio 的
func (service *trackedService) networkReachable(ctx context.Context) bool {
	checked := make(map[string]bool)
	for _, accountID := range service.pool.EnabledAccounts() {
		proxy, err := service.pool.EffectiveProxy(accountID, service.workers.currentGlobalProxy())
		if err != nil || checked[proxy] {
			continue
		}
		checked[proxy] = true
		if checkProxy(ctx, proxy) == nil {
			return true
		}
	}
	return false
}

// proxyNetworkError 判断请求失败是否为经代理的网络错误，ctx 已取消时返回 false
// 识别 *url.Error、Camoufox 代理不可达与浏览器 fetch 网络错误
func proxyNetworkError(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var transportError *url.Error
	return errors.As(err, &transportError) || errors.Is(err, camoufoxnative.ErrProxyUnreachable) || strings.Contains(err.Error(), "NetworkError when attempting to fetch resource")
}

// reportProxyFailure 记录经 proxy 的网络错误，代理被判定不可用时改绑其上的账户，使用系统代理时重新读取系统代理
func (service *trackedService) reportProxyFailure(proxy string, label string, err error) {
	changed, proxyErr := service.proxies.ReportFailure(proxy, err)
	if proxyErr != nil {
		service.requests.log(label, "WARN", "代理改绑失败", "error", proxyErr)
	}
	if len(changed) > 0 && service.rebindAccounts != nil {
		service.rebindAccounts(changed)
	}
	service.refreshSystemProxy()
}

// probeProxyPool 在生成服务启动且代理数 >= 2 时检测代理池，先改绑不可用代理上的账户再预热 Worker
func (service *trackedService) probeProxyPool(ctx context.Context) {
	proxies := len(service.proxies.Status())
	if proxies < 2 {
		return
	}
	service.enterLaunchStep("probe_proxies")
	service.requests.logStage("service", "INFO", api.LogStage{Name: "生成服务启动"}, "检测代理池", "proxies", proxies)
	changed, err := service.proxies.Probe(ctx, checkProxy)
	if err != nil && ctx.Err() == nil {
		service.requests.log("service", "WARN", "代理改绑失败", "error", err)
	}
	service.rebindAccounts(changed)
}

// probeProxies 定时检测代理池并改绑不可用代理上的账户
func (admin *runtimeAdmin) probeProxies(ctx context.Context) {
	ticker := time.NewTicker(proxyProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		changed, err := admin.proxies.Probe(ctx, checkProxy)
		if err != nil && ctx.Err() == nil {
			admin.requests.log("service", "WARN", "代理改绑失败", "error", err)
		}
		admin.rebindAccounts(changed)
	}
}

// syncProxyProbe 在 admin.probeMu 下按代理数量启停后台定时探测协程（<= 1 时停止，> 1 时保活）
// 代理数 > 1 且 initialProbe 为 true 时（无论定时协程是否已在运行）均异步立即探测一次
func (admin *runtimeAdmin) syncProxyProbe(proxyCount int, initialProbe bool) {
	admin.probeMu.Lock()
	if proxyCount <= 1 {
		cancel := admin.probeCancel
		admin.probeCancel = nil
		admin.probeMu.Unlock()
		if cancel != nil {
			cancel()
		}
		return
	}
	if admin.probeCancel != nil {
		admin.probeMu.Unlock()
		if initialProbe {
			go admin.runProxyProbeOnce(admin.lifecycle)
		}
		return
	}
	probeCtx, stopProbe := context.WithCancel(admin.lifecycle)
	admin.probeCancel = stopProbe
	admin.probeMu.Unlock()
	if initialProbe {
		go admin.runProxyProbeOnce(probeCtx)
	}
	go admin.probeProxies(probeCtx)
}

// stopProxyProbe 在 admin.probeMu 下停止代理池定时探测协程
func (admin *runtimeAdmin) stopProxyProbe() {
	admin.probeMu.Lock()
	cancel := admin.probeCancel
	admin.probeCancel = nil
	admin.probeMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (admin *runtimeAdmin) runProxyProbeOnce(ctx context.Context) {
	changed, err := admin.proxies.Probe(ctx, checkProxy)
	if err != nil && ctx.Err() == nil {
		admin.requests.log("service", "WARN", "代理改绑失败", "error", err)
	}
	admin.rebindAccounts(changed)
}

// rebindAccounts 为受代理变更影响的账户登记独占租约，再各自启动后台协程重建客户端与 Worker；返回后预热与请求不再在旧出口上使用这些账户
func (admin *runtimeAdmin) rebindAccounts(accountIDs []string) {
	for _, accountID := range accountIDs {
		acquire, err := admin.pool.BeginExclusiveAccount(accountID)
		if err != nil {
			admin.requests.log(accountID, "WARN", "代理改绑失败", "error", err)
			continue
		}
		go func() {
			if err := admin.rebindAccount(admin.lifecycle, acquire); err != nil && admin.lifecycle.Err() == nil {
				admin.requests.log(accountID, "WARN", "代理改绑失败", "error", err)
			}
		}()
	}
}

func (admin *runtimeAdmin) rebindAccount(ctx context.Context, acquire func(context.Context) (*aistudio.AccountLease, error)) error {
	lease, err := acquire(ctx)
	if err != nil {
		return err
	}
	account := lease.Account()
	workerUpdate, err := admin.workers.prepareUpdate(account, account.Config)
	if err != nil {
		return errors.Join(err, lease.Release())
	}
	workerUpdate.Commit()
	admin.requests.log(account.Config.Label, "WARN", "代理已改绑", "egress", redactedProxy(account.EffectiveProxy(admin.currentGlobalProxy())))
	err = lease.Release()
	if admin.service != nil {
		admin.publishRuntimeSnapshot(admin.lifecycle)
	}
	return err
}
