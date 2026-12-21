package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
	"github.com/gofrs/flock"
	"github.com/gorilla/websocket"
)

// sharedHostKey 标识可复用同一共享 Camoufox 进程的启动参数组合、无头模式与账户根目录
type sharedHostKey struct {
	executablePath string
	accountsRoot   string
	headless       bool
}

// browserHost 管理可由多个账户 Worker 共用的单个 Camoufox 进程与 BiDi 连接
// key、cacheDir、process、connection、client 与 idleDivisor 启动发布后只读
// 锁归属：
//   - createCtxMu：串行化 account-ucids.json 读写与 ContextualIdentityService 容器分配
//   - mu：保护 cacheLock、refCount、closed、chromeCtxID、initialBlankCtxID 与 defaultProxy*
//   - frameMu：保护 frameBoosts、globalFrameSeq、containerFrameSeqs、frameClosed、unboostTimers、idle、settle、minimizePending
//     以及本宿主各账户的 Worker.workerBoosts
// 锁顺序：sharedHosts.mu（仅查建槽）；slot.launchMu → host.mu；host.createCtxMu → host.mu；
// Worker.inputMu → host.frameMu → Worker.mu / host.mu；host.mu 为叶锁
type browserHost struct {
	key        sharedHostKey
	cacheDir   string
	cacheLock  *flock.Flock
	process    *browserProcess
	connection *websocket.Conn
	client     *bidiClient

	createCtxMu sync.Mutex

	mu                sync.Mutex
	refCount          int
	closed            bool
	chromeCtxID        string
	initialBlankCtxID  string
	defaultProxyPinned bool
	defaultProxyRelay  *proxydial.Relay

	frameMu            sync.Mutex
	frameBoosts        int
	globalFrameSeq     uint64
	containerFrameSeqs map[uint32]uint64
	frameClosed        bool
	unboostTimers   map[*time.Timer]pendingUnboost
	idle            *time.Timer
	settle          *time.Timer
	minimizePending bool
	idleDivisor     int
}

// pendingUnboost 是共享宿主中尚未到期的一次延迟降帧及其所属 Worker
type pendingUnboost struct {
	worker  *Worker
	unboost func()
}

type sharedHostSlot struct {
	launchMu sync.Mutex
	host     *browserHost
}

var sharedHosts struct {
	mu    sync.Mutex
	slots map[sharedHostKey]*sharedHostSlot
}

func getSharedHostSlot(key sharedHostKey) *sharedHostSlot {
	sharedHosts.mu.Lock()
	defer sharedHosts.mu.Unlock()
	if sharedHosts.slots == nil {
		sharedHosts.slots = make(map[sharedHostKey]*sharedHostSlot)
	}
	slot := sharedHosts.slots[key]
	if slot == nil {
		slot = &sharedHostSlot{}
		sharedHosts.slots[key] = slot
	}
	return slot
}

// canShareBrowser 判断 options 是否允许加入多账户共享 Camoufox 进程（支持无头与有头模式）
func canShareBrowser(options Options) bool {
	return options.SharedBrowser && !options.liveView && options.StorageStatePath != ""
}

func sharedAccountsRoot(storageStatePath string) string {
	if storageStatePath == "" {
		return ""
	}
	return filepath.Clean(filepath.Dir(filepath.Dir(storageStatePath)))
}

func (host *browserHost) alive() bool {
	if host == nil || host.process == nil || host.client == nil {
		return false
	}
	host.mu.Lock()
	closed := host.closed
	host.mu.Unlock()
	if closed {
		return false
	}
	select {
	case <-host.process.done:
		return false
	case <-host.client.done:
		return false
	default:
		return true
	}
}

const (
	sharedCacheDirName       = ".camoufox-shared-cache"
	sharedHeadedCacheDirName = ".camoufox-shared-cache-headed"
	sharedAccountUCIDsFile   = "account-ucids.json"
	sharedAccountUCIDsLock   = ".account-ucids.lock"
	firstStableUserContext   = uint32(10)
)

type persistedAccountUCIDs struct {
	Next     uint32            `json:"next"`
	Accounts map[string]uint32 `json:"accounts"`
}

// acquireSharedHostCacheLock 为共享浏览器宿主对应的 HTTP 磁盘缓存目录获取排他锁，无头与有头使用独立目录
func acquireSharedHostCacheLock(ctx context.Context, accountsRoot string, headless bool) (string, *flock.Flock, error) {
	if accountsRoot == "" {
		return "", nil, nil
	}
	dirName := sharedCacheDirName
	if !headless {
		dirName = sharedHeadedCacheDirName
	}
	dir := filepath.Join(accountsRoot, dirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, fmt.Errorf("创建浏览器缓存目录失败: %w", err)
	}
	lock := flock.New(filepath.Join(dir, ".lock"))
	if _, err := lock.TryLockContext(ctx, cacheLockPoll); err != nil {
		return "", nil, fmt.Errorf("上一次的浏览器还在退出，稍后自动重试: %w", err)
	}
	return dir, lock, nil
}

// releaseHostCacheLock 原子取出并释放宿主占用的共享缓存目录锁，可安全重复调用
func (host *browserHost) releaseHostCacheLock() error {
	if host == nil {
		return nil
	}
	host.mu.Lock()
	lock := host.cacheLock
	host.cacheLock = nil
	host.mu.Unlock()
	return releaseAccountCache(lock)
}

// closeDefaultProxyRelay 关闭并清空宿主为 ucid=0 固定出口持有的本地代理中转
func (host *browserHost) closeDefaultProxyRelay() {
	if host == nil {
		return
	}
	host.mu.Lock()
	relay := host.defaultProxyRelay
	host.defaultProxyRelay = nil
	host.mu.Unlock()
	if relay != nil {
		_ = relay.Close()
	}
}

// cleanupDeadHost 立即回收已失效宿主的残余进程树并释放共享缓存锁，避免新启动宿主与旧 Worker 释放路径互相等待
func (host *browserHost) cleanupDeadHost() {
	if host == nil {
		return
	}
	host.mu.Lock()
	host.closed = true
	conn := host.connection
	proc := host.process
	host.mu.Unlock()
	host.closeDefaultProxyRelay()
	host.stopFrameTimers()
	if conn != nil {
		_ = conn.Close()
	}
	if proc != nil {
		_ = proc.Close()
		if proc.terminated() {
			_ = host.releaseHostCacheLock()
		}
		return
	}
	_ = host.releaseHostCacheLock()
}

// allocateStableUserContextID 为账户分配或复用持久化的唯一 userContextId（>= 10）
// 无头与有头共享宿主共用同一份 account-ucids.json，返回容器编号与当前已登记的账户总数，调用方须持有 host.createCtxMu
func (host *browserHost) allocateStableUserContextID(accountCacheDir string) (uint32, int, error) {
	if host.cacheDir == "" || accountCacheDir == "" {
		return 0, 0, errors.New("准备账户浏览器环境失败，请重试")
	}
	ucidsDir := host.cacheDir
	if host.key.accountsRoot != "" {
		ucidsDir = filepath.Join(host.key.accountsRoot, sharedCacheDirName)
		if err := os.MkdirAll(ucidsDir, 0o700); err != nil {
			return 0, 0, err
		}
	}
	ucidsLock := flock.New(filepath.Join(ucidsDir, sharedAccountUCIDsLock))
	if err := ucidsLock.Lock(); err != nil {
		return 0, 0, err
	}
	defer func() { _ = ucidsLock.Unlock() }()
	tablePath := filepath.Join(ucidsDir, sharedAccountUCIDsFile)
	table := persistedAccountUCIDs{Next: firstStableUserContext, Accounts: make(map[string]uint32)}
	if raw, err := os.ReadFile(tablePath); err == nil && len(raw) > 0 {
		if json.Unmarshal(raw, &table) == nil {
			if table.Accounts == nil {
				table.Accounts = make(map[string]uint32)
			}
			if table.Next < firstStableUserContext {
				table.Next = firstStableUserContext
			}
		}
	}
	key := filepath.Clean(accountCacheDir)
	if existing := table.Accounts[key]; existing >= firstStableUserContext {
		return existing, len(table.Accounts), nil
	}
	used := make(map[uint32]struct{}, len(table.Accounts))
	for _, id := range table.Accounts {
		used[id] = struct{}{}
	}
	id := table.Next
	for {
		if _, taken := used[id]; !taken && id >= firstStableUserContext {
			break
		}
		id++
	}
	table.Accounts[key] = id
	table.Next = id + 1
	encoded, err := json.MarshalIndent(table, "", "  ")
	if err != nil {
		return 0, 0, err
	}
	tmp, err := os.CreateTemp(ucidsDir, ".account-ucids-*.tmp")
	if err != nil {
		return 0, 0, err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return 0, 0, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return 0, 0, err
	}
	if err := os.Rename(tmpPath, tablePath); err != nil {
		_ = os.Remove(tmpPath)
		return 0, 0, err
	}
	return id, len(table.Accounts), nil
}

// acquireSharedBrowser 复用同配置同模式的存活共享浏览器宿主或启动新宿主
// 返回宿主、是否为本次新建宿主与错误；宿主所有账户（含首个账户）均各自进入独立持久化容器与窗口
func acquireSharedBrowser(ctx context.Context, worker *Worker, options Options, fingerprint map[string]any) (*browserHost, bool, error) {
	if err := checkSharedBrowserSupported(options.ExecutablePath); err != nil {
		return nil, false, err
	}
	key := sharedHostKey{
		executablePath: options.ExecutablePath,
		accountsRoot:   sharedAccountsRoot(options.StorageStatePath),
		headless:       options.Headless,
	}
	slot := getSharedHostSlot(key)
	slot.launchMu.Lock()
	var deadHost *browserHost
	if slot.host != nil && slot.host.alive() {
		host := slot.host
		host.mu.Lock()
		if !host.closed && host.refCount > 0 {
			host.refCount++
			host.mu.Unlock()
			slot.launchMu.Unlock()
			return host, false, nil
		}
		host.mu.Unlock()
		deadHost = slot.host
		slot.host = nil
	} else if slot.host != nil {
		deadHost = slot.host
		slot.host = nil
	}
	defer slot.launchMu.Unlock()
	if deadHost != nil {
		deadHost.cleanupDeadHost()
	}

	hostCacheDir, hostCacheLock, err := acquireSharedHostCacheLock(ctx, key.accountsRoot, key.headless)
	if err != nil {
		return nil, false, err
	}
	hostOpts := options
	hostOpts.CacheDirectory = hostCacheDir
	hostOpts.Proxy = ""
	hostOpts.ProxyBypass = ""

	var host *browserHost
	for {
		var launchErr error
		host, launchErr = launchBrowserHost(ctx, key, hostOpts, hostCacheDir, hostCacheLock, fingerprint, worker.rhythm, worker.profile)
		if launchErr == nil {
			break
		}
		if !errors.Is(launchErr, errBrowserStartupStalled) {
			_ = releaseAccountCache(hostCacheLock)
			return nil, false, launchErr
		}
	}
	host.refCount = 1
	host.idleDivisor = max(interactiveFrameRate, worker.profile.FrameRate)
	host.client.mu.Lock()
	host.client.multiContext = true
	host.client.mu.Unlock()
	slot.host = host
	return host, true, nil
}

func launchBrowserHost(ctx context.Context, key sharedHostKey, options Options, cacheDir string, cacheLock *flock.Flock, fingerprint map[string]any, account rhythm.Rhythm, profile AccountProfile) (*browserHost, error) {
	options.reportStartup(StartupLaunchingBrowser)
	process, endpoint, err := launchBrowser(ctx, options, fingerprint)
	if err != nil {
		return nil, err
	}
	process.startupCacheOnly = true
	options.reportStartup(StartupConnectingBiDi)
	dialer := websocket.Dialer{HandshakeTimeout: 30 * time.Second}
	connection, _, err := dialer.DialContext(ctx, endpoint, nil)
	if err != nil {
		_ = process.Close()
		return nil, fmt.Errorf("连接 Camoufox BiDi: %w", err)
	}
	client := newBiDiClient(connection, process)
	client.headed = !options.Headless
	client.rhythm = account
	client.pointerStyle = profile.Pointer
	sessionCtx, cancel := context.WithTimeout(ctx, browserStartupTimeout)
	defer cancel()
	if _, err := client.command(sessionCtx, "session.new", map[string]any{"capabilities": map[string]any{}}); err != nil {
		_ = connection.Close()
		_ = process.Close()
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, errBrowserStartupStalled
		}
		return nil, err
	}
	host := &browserHost{
		key:        key,
		cacheDir:   cacheDir,
		cacheLock:  cacheLock,
		process:    process,
		connection: connection,
		client:     client,
	}
	if runtime.GOOS != "windows" && options.Headless {
		if err := placeWindow(sessionCtx, host.client); err != nil {
			_ = connection.Close()
			_ = process.Close()
			return nil, err
		}
	}
	// 记录启动时自带的默认空白标签页，待首个账户窗口建立后关闭，避免单账户多出一个顶层窗口与空白内容进程
	if tree, err := client.command(sessionCtx, "browsingContext.getTree", map[string]any{"maxDepth": 0}); err == nil {
		if contexts, _ := tree["contexts"].([]any); len(contexts) > 0 {
			if first, _ := contexts[0].(map[string]any); first != nil {
				if id, _ := first["context"].(string); id != "" {
					host.initialBlankCtxID = id
				}
			}
		}
	}
	return host, nil
}

// claimInitialBlankTab 取出并清空宿主启动时自带的默认空白标签页 ID，供首个账户复用初始浏览器窗口
func (host *browserHost) claimInitialBlankTab() string {
	if host == nil {
		return ""
	}
	host.mu.Lock()
	blankID := host.initialBlankCtxID
	host.initialBlankCtxID = ""
	host.mu.Unlock()
	return blankID
}

func (host *browserHost) chromeContext(ctx context.Context) (string, error) {
	host.mu.Lock()
	cached := host.chromeCtxID
	host.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	tree, err := host.client.command(ctx, "browsingContext.getTree", map[string]any{"maxDepth": 0, "moz:scope": "chrome"})
	if err != nil {
		return "", err
	}
	contexts, _ := tree["contexts"].([]any)
	for _, item := range contexts {
		window, _ := item.(map[string]any)
		if window["url"] == browserWindowURL {
			id, _ := window["context"].(string)
			if id != "" {
				host.mu.Lock()
				host.chromeCtxID = id
				host.mu.Unlock()
				return id, nil
			}
		}
	}
	return "", errors.New("Camoufox BiDi 没有浏览器主窗口")
}

func (host *browserHost) chromeEvaluate(ctx context.Context, expression string) (map[string]any, error) {
	contextID, err := host.chromeContext(ctx)
	if err != nil {
		return nil, err
	}
	res, err := host.client.evaluate(ctx, contextID, expression)
	if err == nil {
		return res, nil
	}
	var cmdErr *bidiCommandError
	if !errors.As(err, &cmdErr) {
		return nil, err
	}
	host.mu.Lock()
	if host.chromeCtxID == contextID {
		host.chromeCtxID = ""
	}
	host.mu.Unlock()
	nextID, nextErr := host.chromeContext(ctx)
	if nextErr != nil || nextID == contextID {
		return nil, err
	}
	return host.client.evaluate(ctx, nextID, expression)
}

type containerProxyFilterEntry struct {
	Mode string `json:"mode"` // direct | manual
	Type string `json:"type,omitempty"`
	Host string `json:"host,omitempty"`
	Port int    `json:"port,omitempty"`
}

func buildContainerProxyFilterEntry(proxyValue string) (containerProxyFilterEntry, error) {
	proxyValue = strings.TrimSpace(proxyValue)
	if proxyValue == "" {
		return containerProxyFilterEntry{Mode: "direct"}, nil
	}
	parsed, err := url.Parse(proxyValue)
	if err != nil || parsed.Hostname() == "" || parsed.Port() == "" {
		return containerProxyFilterEntry{}, fmt.Errorf("Camoufox 代理 URL 无效")
	}
	portNum, err := strconv.Atoi(parsed.Port())
	if err != nil || portNum <= 0 {
		return containerProxyFilterEntry{}, fmt.Errorf("Camoufox 代理缺少有效端口")
	}
	var ptype string
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		ptype = "http"
	case "socks4":
		ptype = "socks4"
	case "socks5":
		ptype = "socks"
	default:
		return containerProxyFilterEntry{}, fmt.Errorf("Camoufox 代理协议必须是 http、https、socks4 或 socks5")
	}
	return containerProxyFilterEntry{
		Mode: "manual",
		Type: ptype,
		Host: parsed.Hostname(),
		Port: portNum,
	}, nil
}

const containerProxyFilterInstallJS = `
  const sharedProxyGlobal = Cu.getGlobalForObject(Services);
  if (!sharedProxyGlobal.__camoufoxContainerProxies) {
    sharedProxyGlobal.__camoufoxContainerProxies = new Map();
    const pps = Cc["@mozilla.org/network/protocol-proxy-service;1"].getService(Ci.nsIProtocolProxyService);
    const isLoopbackURI = uri => {
      if (!uri) return false;
      let host = "";
      try { host = (uri.host || "").toLowerCase(); } catch { return false; }
      if (host.startsWith("[") && host.endsWith("]")) host = host.slice(1, -1);
      if (host === "localhost" || host.endsWith(".localhost") || host === "::1") return true;
      return /^127\.(?:25[0-5]|2[0-4]\d|1?\d?\d)\.(?:25[0-5]|2[0-4]\d|1?\d?\d)\.(?:25[0-5]|2[0-4]\d|1?\d?\d)$/.test(host);
    };
    sharedProxyGlobal.__camoufoxProxyFilter = {
      QueryInterface: ChromeUtils.generateQI([Ci.nsIProtocolProxyChannelFilter]),
      applyFilter(channel, defaultProxyInfo, proxyFilter) {
        try {
          const ucid = channel.loadInfo?.originAttributes?.userContextId || 0;
          const entry = sharedProxyGlobal.__camoufoxContainerProxies.get(ucid);
          if (!entry) {
            proxyFilter.onProxyFilterResult(defaultProxyInfo);
            return;
          }
          if (entry.mode === "direct") {
            proxyFilter.onProxyFilterResult(null);
            return;
          }
          if (!Services.prefs.getBoolPref("network.proxy.allow_hijacking_localhost", false) && isLoopbackURI(channel.originalURI)) {
            proxyFilter.onProxyFilterResult(null);
            return;
          }
          const pi = pps.newProxyInfo(
            entry.type, entry.host, entry.port, "", "",
            Ci.nsIProxyInfo.TRANSPARENT_PROXY_RESOLVES_HOST, 0xffffffff, null
          );
          proxyFilter.onProxyFilterResult(pi);
          return;
        } catch {}
        proxyFilter.onProxyFilterResult(defaultProxyInfo);
      },
    };
    pps.registerChannelFilter(sharedProxyGlobal.__camoufoxProxyFilter, 1);
  }
`

// setContainerProxyFilter 为容器注册独立代理；宿主首个带代理的账户固定 ucid=0 出口并在宿主整个生命周期内保持不变
func (host *browserHost) setContainerProxyFilter(ctx context.Context, ucid uint32, rawProxy, proxyValue string) error {
	entry, err := buildContainerProxyFilterEntry(proxyValue)
	if err != nil {
		return err
	}
	var pinDefault bool
	var defaultEntry containerProxyFilterEntry
	host.mu.Lock()
	needDefaultPin := !host.defaultProxyPinned && entry.Mode == "manual"
	host.mu.Unlock()

	if needDefaultPin {
		var defaultRelay *proxydial.Relay
		candidateEntry := entry
		if rawProxy != "" && rawProxy != proxyValue {
			relay, relayedURL, relayErr := browserProxy(rawProxy)
			if relayErr != nil {
				return relayErr
			}
			relayedEntry, entryErr := buildContainerProxyFilterEntry(relayedURL)
			if entryErr != nil {
				if relay != nil {
					_ = relay.Close()
				}
				return entryErr
			}
			defaultRelay = relay
			candidateEntry = relayedEntry
		}
		host.mu.Lock()
		if !host.defaultProxyPinned {
			host.defaultProxyPinned = true
			host.defaultProxyRelay = defaultRelay
			pinDefault = true
			defaultEntry = candidateEntry
			defaultRelay = nil
		}
		host.mu.Unlock()
		if defaultRelay != nil {
			_ = defaultRelay.Close()
		}
	}

	encoded, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	var setDefaultJS string
	if pinDefault {
		encodedDefault, err := json.Marshal(defaultEntry)
		if err != nil {
			return err
		}
		setDefaultJS = fmt.Sprintf("\n  sharedProxyGlobal.__camoufoxContainerProxies.set(0, %s);", string(encodedDefault))
	}
	expr := "(() => {\n" + containerProxyFilterInstallJS + fmt.Sprintf("\n  sharedProxyGlobal.__camoufoxContainerProxies.set(%d, %s);%s\n  return \"ok\";\n})()", ucid, string(encoded), setDefaultJS)
	_, err = host.chromeEvaluate(ctx, expr)
	if err != nil && pinDefault {
		host.mu.Lock()
		host.defaultProxyPinned = false
		host.mu.Unlock()
		host.closeDefaultProxyRelay()
	}
	return err
}

func (host *browserHost) deleteContainerProxyFilter(ctx context.Context, ucid uint32) {
	if host == nil || !host.alive() || ucid == 0 {
		return
	}
	expr := fmt.Sprintf(`(() => { try { const g = Cu.getGlobalForObject(Services); g.__camoufoxContainerProxies?.delete(%d); } catch {} return "ok"; })()`, ucid)
	_, _ = host.chromeEvaluate(ctx, expr)
}

// setupContainer 在共享浏览器宿主中为当前 Worker 分配永久容器编号、注册独立代理、写入全部 C++ 按容器指纹偏好、恢复持久化状态与 BiDi 仿真覆盖
func (worker *Worker) setupContainer(ctx context.Context, options Options, fingerprint map[string]any) error {
	host := worker.host
	config := maps.Clone(fingerprint)
	applyLaunchConfig(config, runtime.GOOS)
	prepareAccountLaunchConfig(config, options.Headless)
	applyAccountProfileLaunchConfig(config, worker.profile)

	rawProxy := strings.TrimSpace(options.Proxy)
	relay, proxyValue, err := browserProxy(rawProxy)
	if err != nil {
		return err
	}
	worker.proxyRelay = relay

	host.createCtxMu.Lock()
	stableUcid, totalAccounts, err := host.allocateStableUserContextID(options.CacheDirectory)
	if err != nil {
		host.createCtxMu.Unlock()
		return err
	}
	var userContext string
	var ucid uint32
	var reusedContainer bool
	var prevLast int64 = -1
	var prepOK bool
	prepRes, prepErr := host.chromeEvaluate(ctx, fmt.Sprintf(`(() => {
  try {
    const target = %d;
    const { ContextualIdentityService } = ChromeUtils.importESModule("moz-src:///toolkit/components/contextualidentity/ContextualIdentityService.sys.mjs");
    const { UserContextManager } = ChromeUtils.importESModule("chrome://remote/content/shared/UserContextManager.sys.mjs");
    ContextualIdentityService.ensureDataReady();
    const existing = UserContextManager.getIdByInternalId(target);
    if (existing) return JSON.stringify({ reused: true, uc: existing });
    const prev = ContextualIdentityService._lastUserContextId;
    ContextualIdentityService._lastUserContextId = target - 1;
    return JSON.stringify({ reused: false, prev });
  } catch {
    return "";
  }
})()`, stableUcid))
	if prepErr == nil {
		if raw, ok := prepRes["value"].(string); ok && strings.HasPrefix(raw, "{") {
			var prep struct {
				Reused bool   `json:"reused"`
				UC     string `json:"uc"`
				Prev   int64  `json:"prev"`
			}
			if json.Unmarshal([]byte(raw), &prep) == nil {
				prepOK = true
				if prep.Reused && prep.UC != "" {
					userContext = prep.UC
					ucid = stableUcid
					reusedContainer = true
				} else {
					prevLast = prep.Prev
				}
			}
		}
	}
	if !prepOK {
		host.createCtxMu.Unlock()
		if prepErr != nil {
			return fmt.Errorf("准备账户浏览器环境失败，请重试: %w", prepErr)
		}
		return errors.New("准备账户浏览器环境失败，请重试")
	}
	if userContext == "" {
		created, createErr := host.client.command(ctx, "browser.createUserContext", map[string]any{})
		if prevLast >= 0 {
			_, _ = host.chromeEvaluate(ctx, fmt.Sprintf(`(() => {
  try {
    const { ContextualIdentityService } = ChromeUtils.importESModule("moz-src:///toolkit/components/contextualidentity/ContextualIdentityService.sys.mjs");
    ContextualIdentityService._lastUserContextId = Math.max(%d, %d);
  } catch {}
  return "ok";
})()`, prevLast, stableUcid))
		}
		if createErr != nil {
			host.createCtxMu.Unlock()
			return fmt.Errorf("启动 Camoufox: %w", createErr)
		}
		userContext, _ = created["userContext"].(string)
		if userContext == "" {
			host.createCtxMu.Unlock()
			return fmt.Errorf("启动 Camoufox: %w", errors.New("empty userContext"))
		}
		idRes, idErr := host.chromeEvaluate(ctx, fmt.Sprintf(
			`String(ChromeUtils.importESModule("chrome://remote/content/shared/UserContextManager.sys.mjs").UserContextManager.getInternalIdById(%q))`,
			userContext,
		))
		if idErr != nil {
			_, _ = host.client.command(ctx, "browser.removeUserContext", map[string]any{"userContext": userContext})
			host.createCtxMu.Unlock()
			return fmt.Errorf("启动 Camoufox: %w", idErr)
		}
		idText, _ := idRes["value"].(string)
		ucid64, parseErr := strconv.ParseUint(strings.TrimSpace(idText), 10, 32)
		if parseErr != nil || uint32(ucid64) != stableUcid {
			_, _ = host.client.command(ctx, "browser.removeUserContext", map[string]any{"userContext": userContext})
			host.createCtxMu.Unlock()
			return errors.New("准备账户浏览器环境失败，请重试")
		}
		ucid = uint32(ucid64)
	}
	host.createCtxMu.Unlock()
	worker.userContext = userContext
	worker.userContextID = ucid

	if err := host.setContainerProxyFilter(ctx, ucid, rawProxy, proxyValue); err != nil {
		return fmt.Errorf("设置浏览器代理失败: %w", err)
	}

	kv, outerW, outerH, innerW, innerH, dpr, lang, tz, ua, err := buildContainerFingerprintPrefs(ucid, config, worker.profile)
	if err != nil {
		return err
	}
	worker.windowOuterW = outerW
	worker.windowOuterH = outerH
	worker.containerPrefKeys = make([]string, 0, len(kv))
	for k := range kv {
		worker.containerPrefKeys = append(worker.containerPrefKeys, k)
	}

	encodedKV, err := json.Marshal(kv)
	if err != nil {
		return err
	}
	cacheCapacityKB := max(1, totalAccounts) * accountCacheCapacityKB
	setExpr := fmt.Sprintf(`(() => {
  const def = Services.prefs.getDefaultBranch("roverfox.s.");
  const kv = %s;
  for (const [k, v] of Object.entries(kv)) {
    if (v !== undefined && v !== null && v !== "") def.setStringPref(k, String(v));
  }
  try { Services.prefs.setIntPref("browser.cache.disk.capacity", %d); } catch {}
  return "ok";
})()`, encodedKV, cacheCapacityKB)
	if _, err := host.chromeEvaluate(ctx, setExpr); err != nil {
		return fmt.Errorf("启动 Camoufox: %w", err)
	}

	if options.CacheDirectory != "" && host.process != nil {
		if reusedContainer {
			worker.clearContainerRuntimeState(ctx, ucid)
		}
		if err := restoreContainerStorageDefault(options.CacheDirectory, host.process.profile, ucid); err != nil {
			slog.Warn("恢复浏览器站点数据失败", "error", err)
		}
		if err := worker.restoreContainerPersistedState(ctx); err != nil {
			slog.Warn("恢复浏览器站点数据失败", "error", err)
		}
	}

	overrideTasks := []func() error{
		func() error {
			_, err := host.client.command(ctx, "emulation.setLocaleOverride", map[string]any{
				"locale": lang, "userContexts": []string{userContext},
			})
			return err
		},
		func() error {
			_, err := host.client.command(ctx, "emulation.setTimezoneOverride", map[string]any{
				"timezone": tz, "userContexts": []string{userContext},
			})
			return err
		},
		func() error {
			if ua == "" {
				return nil
			}
			_, err := host.client.command(ctx, "emulation.setUserAgentOverride", map[string]any{
				"userAgent": ua, "userContexts": []string{userContext},
			})
			return err
		},
	}
	if worker.profile.ColorScheme == "dark" || worker.profile.ColorScheme == "light" {
		scheme := worker.profile.ColorScheme
		overrideTasks = append(overrideTasks, func() error {
			_, err := host.client.command(ctx, "emulation.setMediaFeaturesOverride", map[string]any{
				"features": map[string]any{"prefers-color-scheme": scheme}, "userContexts": []string{userContext},
			})
			return err
		})
	}
	if options.Headless && innerW > 0 && innerH > 0 {
		vpParams := map[string]any{
			"userContexts": []string{userContext},
			"viewport":     map[string]any{"width": innerW, "height": innerH},
		}
		if dpr > 0 {
			vpParams["devicePixelRatio"] = dpr
		}
		overrideTasks = append(overrideTasks, func() error {
			_, err := host.client.command(ctx, "browsingContext.setViewport", vpParams)
			return err
		})
	} else if !options.Headless && dpr > 0 {
		overrideTasks = append(overrideTasks, func() error {
			_, err := host.client.command(ctx, "browsingContext.setViewport", map[string]any{
				"userContexts":     []string{userContext},
				"devicePixelRatio": dpr,
			})
			return err
		})
	}
	if err := parallel(overrideTasks...); err != nil {
		return fmt.Errorf("启动 Camoufox: %w", err)
	}
	return nil
}

// buildContainerFingerprintPrefs 将账户 Camoufox 配置与行为特征编码为 roverfox.s.*_<ucid> 偏好字典与窗口/视口尺寸
func buildContainerFingerprintPrefs(ucid uint32, config map[string]any, profile AccountProfile) (map[string]string, int, int, int, int, float64, string, string, string, error) {
	id := strconv.FormatUint(uint64(ucid), 10)
	lang, _ := config["navigator.language"].(string)
	if lang == "" {
		lang = requestedLocale(config)
	}
	lang = normalizeLocale(lang)
	langs := LocaleLanguages(lang)
	tz, _ := config["timezone"].(string)
	if tz == "" {
		tz = "UTC"
	}
	ua, _ := config["navigator.userAgent"].(string)
	plat, _ := config["navigator.platform"].(string)
	if plat == "" {
		plat = "Win32"
	}
	oscpu, _ := config["navigator.oscpu"].(string)
	if oscpu == "" {
		oscpu = "Windows NT 10.0; Win64; x64"
	}
	appver, _ := config["navigator.appVersion"].(string)
	if appver == "" {
		appver = "5.0 (Windows)"
	}
	hwc, ok := integer(config, "navigator.hardwareConcurrency")
	if !ok || hwc <= 0 {
		hwc = 8
	}
	mtp, _ := integer(config, "navigator.maxTouchPoints")
	if mtp < 0 {
		mtp = 0
	}
	sw, ok := integer(config, "screen.width")
	if !ok || sw <= 0 {
		sw = 1920
	}
	sh, ok := integer(config, "screen.height")
	if !ok || sh <= 0 {
		sh = 1080
	}
	sdepth, ok := integer(config, "screen.colorDepth")
	if !ok || sdepth <= 0 {
		sdepth = 24
	}
	sal, _ := integer(config, "screen.availLeft")
	sat, _ := integer(config, "screen.availTop")
	saw, ok := integer(config, "screen.availWidth")
	if !ok || saw <= 0 {
		saw = sw
	}
	sah, ok := integer(config, "screen.availHeight")
	if !ok || sah <= 0 {
		sah = sh
	}
	ow, ok := integer(config, "window.outerWidth")
	if !ok || ow <= 0 {
		ow = 1280
	}
	oh, ok := integer(config, "window.outerHeight")
	if !ok || oh <= 0 {
		oh = 800
	}
	sx, _ := integer(config, "window.screenX")
	sy, _ := integer(config, "window.screenY")
	chromeH := windowsChromeHeight
	if profile.BookmarksToolbar {
		chromeH = windowsBookmarksChromeHeight
	}
	innerW := ow
	innerH := max(200, oh-chromeH)
	if iw, ok := integer(config, "window.innerWidth"); ok && iw > 0 {
		innerW = iw
	}
	if ih, ok := integer(config, "window.innerHeight"); ok && ih > 0 {
		innerH = ih
	}
	dpr, ok := number(config["window.devicePixelRatio"])
	if !ok || dpr <= 0 {
		dpr = 1
	}
	// 对齐 Gecko AppUnitsPerDevPixel 在设备像素整数域相加后再换算为 CSS 像素的 mozInnerScreenX/Y
	innerScreenX := float64(sx)
	innerScreenY := float64(sy) + float64(chromeH)
	if dpr != 1 {
		devX := math.Round(float64(sx) * dpr)
		devY := math.Round(float64(sy) * dpr)
		devChromeH := math.Floor(float64(chromeH) * dpr)
		innerScreenX = float64(float32(devX / dpr))
		innerScreenY = float64(float32((devY + devChromeH) / dpr))
	}
	fps := max(interactiveFrameRate, profile.FrameRate)

	webglObj := map[string]any{}
	if v, ok := config["webGl:parameters"]; ok {
		webglObj["params"] = v
	}
	if v, ok := config["webGl2:parameters"]; ok {
		webglObj["params2"] = v
	}
	if v, ok := config["webGl:supportedExtensions"]; ok {
		webglObj["exts"] = v
	}
	if v, ok := config["webGl2:supportedExtensions"]; ok {
		webglObj["exts2"] = v
	}
	if v, ok := config["webGl:shaderPrecisionFormats"]; ok {
		webglObj["shader"] = v
	}
	if v, ok := config["webGl2:shaderPrecisionFormats"]; ok {
		webglObj["shader2"] = v
	}
	webglBytes, err := json.Marshal(webglObj)
	if err != nil {
		return nil, 0, 0, 0, 0, 0, "", "", "", err
	}

	mdevObj := map[string]any{}
	for _, pair := range [][2]string{
		{"mediaDevices:micros", "micros"},
		{"mediaDevices:webcams", "webcams"},
		{"mediaDevices:speakers", "speakers"},
		{"mediaDevices:microphoneLabels", "microphoneLabels"},
		{"mediaDevices:microphoneGroups", "microphoneGroups"},
		{"mediaDevices:webcamLabels", "webcamLabels"},
		{"mediaDevices:webcamGroups", "webcamGroups"},
		{"mediaDevices:speakerLabels", "speakerLabels"},
		{"mediaDevices:speakerGroups", "speakerGroups"},
	} {
		if v, ok := config[pair[0]]; ok {
			mdevObj[pair[1]] = v
		}
	}
	mdevBytes, err := json.Marshal(mdevObj)
	if err != nil {
		return nil, 0, 0, 0, 0, 0, "", "", "", err
	}

	voicesBytes, err := json.Marshal(config["voices"])
	if err != nil {
		return nil, 0, 0, 0, 0, 0, "", "", "", err
	}
	if string(voicesBytes) == "null" {
		voicesBytes = []byte("[]")
	}

	kv := map[string]string{
		"nav_plat_" + id:         plat,
		"nav_oscpu_" + id:        oscpu,
		"nav_hwc_" + id:          strconv.Itoa(hwc),
		"nav_mtp_" + id:          strconv.Itoa(mtp),
		"nav_ua_" + id:           ua,
		"nav_appver_" + id:       appver,
		"nav_langs_" + id:        strings.Join(langs, ","),
		"nav_al_" + id:           AcceptLanguageHeader(lang),
		"nav_loc_" + id:          lang,
		"scr_w_" + id:            strconv.Itoa(sw),
		"scr_h_" + id:            strconv.Itoa(sh),
		"scr_depth_" + id:        strconv.Itoa(sdepth),
		"scr_al_" + id:           strconv.Itoa(sal),
		"scr_at_" + id:           strconv.Itoa(sat),
		"scr_aw_" + id:           strconv.Itoa(saw),
		"scr_ah_" + id:           strconv.Itoa(sah),
		"win_ow_" + id:           strconv.Itoa(ow),
		"win_oh_" + id:           strconv.Itoa(oh),
		"win_sx_" + id:           strconv.Itoa(sx),
		"win_sy_" + id:           strconv.Itoa(sy),
		"win_isx_" + id:          strconv.FormatFloat(innerScreenX, 'g', 17, 64),
		"win_isy_" + id:          strconv.FormatFloat(innerScreenY, 'g', 17, 64),
		"win_dpr_" + id:          strconv.FormatFloat(dpr, 'f', -1, 64),
		"timezone_" + id:         tz,
		"webgl_cfg_" + id:        string(webglBytes),
		"fontlist_" + id:         strings.Join(fontList(config["fonts"]), ","),
		"spvoices_json_" + id:    string(voicesBytes),
		"mdev_cfg_" + id:         string(mdevBytes),
		"raf_hz_" + id:           strconv.Itoa(fps),
		"raf_div_" + id:          "1",
		"idle_throttle_ms_" + id: "0",
	}
	if vendor, _ := config["webGl:vendor"].(string); vendor != "" {
		kv["webgl_vendor_"+id] = vendor
	}
	if renderer, _ := config["webGl:renderer"].(string); renderer != "" {
		kv["webgl_renderer_"+id] = renderer
	}
	if sr, ok := integer(config, "AudioContext:sampleRate"); ok && sr > 0 {
		kv["audio_sr_"+id] = strconv.Itoa(sr)
	}
	if ch, ok := integer(config, "AudioContext:maxChannelCount"); ok && ch > 0 {
		kv["audio_ch_"+id] = strconv.Itoa(ch)
	}
	return kv, ow, oh, innerW, innerH, dpr, lang, tz, ua, nil
}

// containerIdleThrottleMs 为账户容器完全空闲时的周期布局与动画节流间隔（毫秒）
const containerIdleThrottleMs = 500

// containerRenderStateExpr 构造单次 Chrome 表达式，设置本账户容器的刷新分频、空闲布局节流与本窗口图层绘制
// globalDivisor > 0 时同步设置宿主主进程 vsync 分频；workerSeq 与 globalSeq 大于 0 时在主进程按递增序号去重
func containerRenderStateExpr(ucid uint32, contextID string, active bool, containerIdleDivisor int, globalDivisor int, workerSeq uint64, globalSeq uint64) string {
	div := containerIdleDivisor
	throttle := containerIdleThrottleMs
	if active {
		div = 1
		throttle = 0
	}
	var b strings.Builder
	b.WriteString("(() => {\n  const def = Services.prefs.getDefaultBranch(\"roverfox.s.\");\n")
	if workerSeq > 0 || globalSeq > 0 {
		b.WriteString("  const g = Cu.getGlobalForObject(Services);\n  if (!g.__camoufoxFrameState) g.__camoufoxFrameState = { globalSeq: 0, workers: new Map() };\n  const st = g.__camoufoxFrameState;\n")
	}
	if workerSeq > 0 {
		fmt.Fprintf(&b, "  if (%d > (st.workers.get(%d) || 0)) {\n    st.workers.set(%d, %d);\n", workerSeq, ucid, ucid, workerSeq)
	}
	if ucid > 0 {
		fmt.Fprintf(&b, "    def.setStringPref(\"raf_div_%d\", \"%d\");\n", ucid, div)
	}
	fmt.Fprintf(&b, "    def.setStringPref(\"idle_throttle_ms_%d\", \"%d\");\n", ucid, throttle)
	if contextID != "" {
		if active {
			fmt.Fprintf(&b, `    try {
      const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
      let targetWin = null;
      if (typeof gBrowser !== "undefined" && gBrowser?.tabs.some(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q)) {
        targetWin = window;
      } else {
        for (const win of Services.wm.getEnumerator("navigator:browser")) {
          if (win.gBrowser?.tabs.some(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q)) {
            targetWin = win;
            break;
          }
        }
      }
      if (targetWin?.gBrowser?.selectedBrowser) targetWin.gBrowser.selectedBrowser.renderLayers = true;
    } catch {}
`, contextID, contextID)
		} else {
			fmt.Fprintf(&b, `    try {
      const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
      let targetWin = null;
      if (typeof gBrowser !== "undefined" && gBrowser?.tabs.some(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q)) {
        targetWin = window;
      } else {
        for (const win of Services.wm.getEnumerator("navigator:browser")) {
          if (win.gBrowser?.tabs.some(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q)) {
            targetWin = win;
            break;
          }
        }
      }
      if (targetWin?.gBrowser) {
        for (const tab of targetWin.gBrowser.tabs) {
          if (tab.linkedBrowser) tab.linkedBrowser.renderLayers = false;
        }
      }
    } catch {}
`, contextID, contextID)
		}
	}
	if workerSeq > 0 {
		b.WriteString("  }\n")
	}
	if globalDivisor > 0 {
		if globalSeq > 0 {
			fmt.Fprintf(&b, "  if (%d > st.globalSeq) {\n    st.globalSeq = %d;\n    Services.prefs.setIntPref(\"gfx.display.frame-rate-divisor\", %d);\n  }\n", globalSeq, globalSeq, globalDivisor)
		} else {
			fmt.Fprintf(&b, "  Services.prefs.setIntPref(\"gfx.display.frame-rate-divisor\", %d);\n", globalDivisor)
		}
	}
	b.WriteString("})()")
	return b.String()
}

const originAttrHelpersJS = `
  const parseSuffix = suffix => {
    const oa = {};
    if (!suffix || !suffix.startsWith("^")) return { ucid: 0, oa };
    for (const part of suffix.slice(1).split("&")) {
      const eq = part.indexOf("=");
      if (eq <= 0) continue;
      const k = part.slice(0, eq), v = part.slice(eq + 1);
      if (k === "userContextId") oa.userContextId = Number(v) || 0;
      else if (k === "privateBrowsingId") oa.privateBrowsingId = Number(v) || 0;
      else oa[k] = v;
    }
    return { ucid: oa.userContextId || 0, oa };
  };
  const makeSuffix = (oa, targetUcid) => {
    const next = { ...oa };
    if (targetUcid > 0) next.userContextId = targetUcid;
    else delete next.userContextId;
    if (Object.keys(next).length === 0) return "";
    return Services.scriptSecurityManager.createContentPrincipal(Services.io.newURI("https://example.com"), next).originSuffix;
  };
`

// restoreContainerPersistedState 从账户缓存目录恢复跨重启保存的权限、HSTS 与 Alt-Svc 到当前容器
func (worker *Worker) restoreContainerPersistedState(ctx context.Context) error {
	raw := readContainerStateJSON(worker.options.CacheDirectory)
	if len(raw) == 0 {
		return nil
	}
	expr := fmt.Sprintf(`(() => {
  const ucid = %d;
  const state = %s;
`+originAttrHelpersJS+`
  for (const p of state.permissions || []) {
    try {
      const oa = {};
      if (ucid > 0) oa.userContextId = ucid;
      if (p.partition_key) oa.partitionKey = p.partition_key;
      const principal = Services.scriptSecurityManager.createContentPrincipal(Services.io.newURI(p.uri), oa);
      Services.perms.addFromPrincipal(principal, p.type, p.capability, p.expire_type, p.expire_time);
    } catch {}
  }
  try {
    const dsm = Cc["@mozilla.org/security/datastoragemanager;1"].getService(Ci.nsIDataStorageManager);
    const hstsStore = dsm.get(Ci.nsIDataStorageManager.SiteSecurityServiceState);
    for (const item of state.hsts || []) {
      try {
        const caret = item.key.indexOf("^");
        const host = caret >= 0 ? item.key.slice(0, caret) : item.key;
        const suffix = caret >= 0 ? item.key.slice(caret) : "";
        const { oa } = parseSuffix(suffix);
        hstsStore.put(host + makeSuffix(oa, ucid), item.value, Ci.nsIDataStorage.Persistent);
      } catch {}
    }
    const altStore = dsm.get(Ci.nsIDataStorageManager.AlternateServices);
    for (const item of state.alt_svc || []) {
      try {
        const kParts = item.key.split(":");
        if (kParts.length < 6) continue;
        const { oa } = parseSuffix(kParts[kParts.length - 2]);
        kParts[kParts.length - 2] = makeSuffix(oa, ucid);
        let val = item.value;
        const pipe = val.indexOf("|");
        if (pipe >= 0) {
          const vHead = val.slice(0, pipe).split(":");
          if (vHead.length >= 13) {
            const { oa: vOa } = parseSuffix(vHead[vHead.length - 2]);
            vHead[vHead.length - 2] = makeSuffix(vOa, ucid);
            val = vHead.join(":") + val.slice(pipe);
          }
        }
        altStore.put(kParts.join(":"), val, Ci.nsIDataStorage.Persistent);
      } catch {}
    }
  } catch {}
  return "ok";
})()`, worker.userContextID, string(raw))
	_, err := worker.chromeEvaluate(ctx, expr)
	return err
}

// saveContainerPersistedState 刷新当前容器的 IndexedDB/QuotaManager 落盘
// 随后导出权限、HSTS、Alt-Svc 与 storage/default 回写账户缓存目录
func (worker *Worker) saveContainerPersistedState(ctx context.Context) error {
	if worker.options.CacheDirectory == "" || worker.process == nil {
		return nil
	}
	origins := listContainerStorageOrigins(worker.process.profile, worker.userContextID)
	if origins == nil {
		origins = []string{}
	}
	encodedOrigins, err := json.Marshal(origins)
	if err != nil {
		return err
	}
	expr := fmt.Sprintf(`(async () => {
  const ucid = %d;
  const origins = %s;
`+originAttrHelpersJS+`
  const prevQMTesting = Services.prefs.getBoolPref("dom.quotaManager.testing", false);
  if (!prevQMTesting) Services.prefs.setBoolPref("dom.quotaManager.testing", true);
  try {
    for (const origin of origins) {
      try {
        const principal = Services.scriptSecurityManager.createContentPrincipalFromOrigin(origin);
        await new Promise(resolve => {
          try {
            const req = Services.qms.resetStoragesForPrincipal(principal);
            req.callback = () => resolve();
          } catch { resolve(); }
        });
      } catch {}
    }
  } finally {
    if (!prevQMTesting) Services.prefs.clearUserPref("dom.quotaManager.testing");
  }
  const permissions = [];
  try {
    for (const p of Services.perms.all) {
      const oa = p.principal?.originAttributes;
      if (!oa || (oa.userContextId || 0) !== ucid) continue;
      if (p.expireType === Ci.nsIPermissionManager.EXPIRE_SESSION) continue;
      const uri = p.principal.URI?.spec || "";
      if (!uri || (!uri.startsWith("http://") && !uri.startsWith("https://"))) continue;
      permissions.push({
        uri,
        partition_key: oa.partitionKey || "",
        type: p.type,
        capability: p.capability,
        expire_type: p.expireType,
        expire_time: p.expireTime,
      });
    }
  } catch {}
  const hsts = [];
  const alt_svc = [];
  try {
    const dsm = Cc["@mozilla.org/security/datastoragemanager;1"].getService(Ci.nsIDataStorageManager);
    const hstsStore = dsm.get(Ci.nsIDataStorageManager.SiteSecurityServiceState);
    for (const item of hstsStore.getAll()) {
      if (item.type !== Ci.nsIDataStorage.Persistent) continue;
      const caret = item.key.indexOf("^");
      const host = caret >= 0 ? item.key.slice(0, caret) : item.key;
      const suffix = caret >= 0 ? item.key.slice(caret) : "";
      const { ucid: entryUcid, oa } = parseSuffix(suffix);
      if (entryUcid !== ucid) continue;
      hsts.push({ key: host + makeSuffix(oa, 0), value: item.value });
    }
    const altStore = dsm.get(Ci.nsIDataStorageManager.AlternateServices);
    for (const item of altStore.getAll()) {
      if (item.type !== Ci.nsIDataStorage.Persistent) continue;
      const kParts = item.key.split(":");
      if (kParts.length < 6) continue;
      const { ucid: entryUcid, oa } = parseSuffix(kParts[kParts.length - 2]);
      if (entryUcid !== ucid) continue;
      kParts[kParts.length - 2] = makeSuffix(oa, 0);
      let val = item.value;
      const pipe = val.indexOf("|");
      if (pipe >= 0) {
        const vHead = val.slice(0, pipe).split(":");
        if (vHead.length >= 13) {
          const { oa: vOa } = parseSuffix(vHead[vHead.length - 2]);
          vHead[vHead.length - 2] = makeSuffix(vOa, 0);
          val = vHead.join(":") + val.slice(pipe);
        }
      }
      alt_svc.push({ key: kParts.join(":"), value: val });
    }
  } catch {}
  return JSON.stringify({ permissions, hsts, alt_svc });
})()`, worker.userContextID, string(encodedOrigins))
	res, err := worker.chromeEvaluate(ctx, expr)
	if err != nil {
		return err
	}
	if raw, ok := res["value"].(string); ok && strings.HasPrefix(raw, "{") {
		if err := saveContainerStateJSON(worker.options.CacheDirectory, []byte(raw)); err != nil {
			return err
		}
	}
	return saveContainerStorageDefault(worker.process.profile, worker.options.CacheDirectory, worker.userContextID)
}

// clearContainerRuntimeState 清除指定容器残留在主进程中的 Cookie、权限、HSTS、Alt-Svc 与 QuotaManager 存储
func (worker *Worker) clearContainerRuntimeState(ctx context.Context, ucid uint32) {
	expr := fmt.Sprintf(`(async () => {
  const ucid = %d;
`+originAttrHelpersJS+`
  try {
    Services.cookies.removeCookiesWithOriginAttributes(JSON.stringify({ userContextId: ucid }));
  } catch {}
  try {
    for (const p of [...Services.perms.all]) {
      if ((p.principal?.originAttributes?.userContextId || 0) === ucid) {
        try { Services.perms.removeFromPrincipal(p.principal, p.type); } catch {}
      }
    }
  } catch {}
  try {
    const dsm = Cc["@mozilla.org/security/datastoragemanager;1"].getService(Ci.nsIDataStorageManager);
    const hstsStore = dsm.get(Ci.nsIDataStorageManager.SiteSecurityServiceState);
    for (const item of hstsStore.getAll()) {
      const caret = item.key.indexOf("^");
      const suffix = caret >= 0 ? item.key.slice(caret) : "";
      if (parseSuffix(suffix).ucid === ucid) {
        try { hstsStore.remove(item.key, item.type); } catch {}
      }
    }
    const altStore = dsm.get(Ci.nsIDataStorageManager.AlternateServices);
    for (const item of altStore.getAll()) {
      const kParts = item.key.split(":");
      if (kParts.length >= 6 && parseSuffix(kParts[kParts.length - 2]).ucid === ucid) {
        try { altStore.remove(item.key, item.type); } catch {}
      }
    }
  } catch {}
  try {
    await new Promise(resolve => {
      try {
        const req = Services.qms.clearStoragesForOriginAttributesPattern(JSON.stringify({ userContextId: ucid }));
        req.callback = () => resolve();
      } catch { resolve(); }
    });
  } catch {}
  return "ok";
})()`, ucid)
	if worker.host != nil {
		_, _ = worker.host.chromeEvaluate(ctx, expr)
		return
	}
	_, _ = worker.chromeEvaluate(ctx, expr)
}

// closeProxyRelay 关闭并清空当前 Worker 持有的本地代理中转
func (worker *Worker) closeProxyRelay() {
	if worker.proxyRelay != nil {
		_ = worker.proxyRelay.Close()
		worker.proxyRelay = nil
	}
}

// teardownContainer 清理共享宿主上该容器的代理过滤、运行期状态（保留 cache2 HTTP 磁盘缓存以供同账户跨重启复用）与偏好，并关闭本地代理中转
func (worker *Worker) teardownContainer(ctx context.Context) {
	worker.closeProxyRelay()
	if worker.host == nil || !worker.host.alive() {
		return
	}
	ucid := worker.userContextID
	if ucid > 0 {
		worker.host.deleteContainerProxyFilter(ctx, ucid)
		worker.clearContainerRuntimeState(ctx, ucid)
	}
	if len(worker.containerPrefKeys) > 0 {
		if encoded, err := json.Marshal(worker.containerPrefKeys); err == nil {
			expr := fmt.Sprintf(`(() => { const def = Services.prefs.getDefaultBranch("roverfox.s."); for (const k of %s) { try { def.setStringPref(k, ""); } catch {} } })()`, encoded)
			_, _ = worker.host.chromeEvaluate(ctx, expr)
		}
	}
}

// releaseSharedHost 原子递减共享宿主引用；非最后使用者当场执行本账户排队的延迟降帧，关闭本账户全部标签页并清理容器态（宿主缓存锁保持持有），最后使用者负责关闭浏览器并释放宿主缓存锁
func (worker *Worker) releaseSharedHost(graceful bool, contexts []string) error {
	worker.closeProxyRelay()
	worker.stopChromeStreamBridge()
	host := worker.host
	if host == nil {
		return releaseAccountCache(worker.cacheLock)
	}
	slot := getSharedHostSlot(host.key)
	slot.launchMu.Lock()
	host.mu.Lock()
	host.refCount--
	last := host.refCount <= 0
	if last {
		host.closed = true
		if slot.host == host {
			slot.host = nil
		}
	}
	host.mu.Unlock()
	slot.launchMu.Unlock()

	if !last {
		var pending []func()
		host.frameMu.Lock()
		for timer, entry := range host.unboostTimers {
			if entry.worker == worker {
				timer.Stop()
				delete(host.unboostTimers, timer)
				pending = append(pending, entry.unboost)
			}
		}
		host.frameMu.Unlock()
		for _, unboost := range pending {
			unboost()
		}
		if host.alive() {
			cleanCtx, cancelClean := context.WithTimeout(context.Background(), 4*time.Second)
			for _, contextID := range contexts {
				worker.mu.Lock()
				worker.clearSelectedLocked(contextID)
				worker.mu.Unlock()
				_ = worker.closeTab(contextID)
			}
			worker.mu.Lock()
			closedChrome := worker.chromeCtxID
			worker.chromeCtxID = ""
			worker.mu.Unlock()
			if closedChrome != "" {
				host.mu.Lock()
				if host.chromeCtxID == closedChrome {
					host.chromeCtxID = ""
				}
				host.mu.Unlock()
			}
			worker.teardownContainer(cleanCtx)
			cancelClean()
		}
		return releaseAccountCache(worker.cacheLock)
	}

	host.stopFrameTimers()
	host.closeDefaultProxyRelay()
	exitedCleanly := false
	if host.client != nil && host.connection != nil {
		if graceful {
			graceCtx, cancelGrace := context.WithTimeout(context.Background(), gracefulBrowserExitTimeout)
			_, _ = host.client.command(graceCtx, "browser.close", map[string]any{})
			if host.process != nil {
				select {
				case <-host.process.done:
					exitedCleanly = true
				case <-graceCtx.Done():
				}
			}
			cancelGrace()
		}
		if !exitedCleanly {
			endCtx, cancelEnd := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = host.client.command(endCtx, "session.end", map[string]any{})
			cancelEnd()
		}
		_ = host.connection.Close()
	}
	if exitedCleanly {
		host.process.markCleanShutdown()
	}
	closeErr := host.process.Close()
	if host.process == nil || host.process.terminated() {
		closeErr = errors.Join(closeErr, host.releaseHostCacheLock())
		closeErr = errors.Join(closeErr, releaseAccountCache(worker.cacheLock))
	}
	return closeErr
}

func (host *browserHost) stopFrameTimers() {
	host.frameMu.Lock()
	host.frameClosed = true
	if host.idle != nil {
		host.idle.Stop()
	}
	if host.settle != nil {
		host.settle.Stop()
	}
	for timer := range host.unboostTimers {
		timer.Stop()
		delete(host.unboostTimers, timer)
	}
	host.frameMu.Unlock()
}

func (host *browserHost) minimizeMemory() {
	host.frameMu.Lock()
	if host.frameClosed {
		host.frameMu.Unlock()
		return
	}
	if host.frameBoosts > 0 {
		host.minimizePending = true
		host.frameMu.Unlock()
		return
	}
	host.minimizePending = false
	host.frameMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := host.chromeEvaluate(ctx, "Services.obs.notifyObservers(null, 'memory-pressure', 'heap-minimize')"); err != nil {
		slog.Warn("Camoufox 空闲回收内存失败", "error", err)
	}
}

// nextContainerFrameSeqLocked 分配并返回容器 ucid 在本宿主上的下一个单调帧切换序号，调用方须持有 host.frameMu
func (host *browserHost) nextContainerFrameSeqLocked(ucid uint32) uint64 {
	if host.containerFrameSeqs == nil {
		host.containerFrameSeqs = make(map[uint32]uint64)
	}
	seq := host.containerFrameSeqs[ucid] + 1
	host.containerFrameSeqs[ucid] = seq
	return seq
}

// ensureSharedHostTimersLocked 启动共享宿主的空闲与就绪内存回收定时器，调用方须持有 host.frameMu
func (host *browserHost) ensureSharedHostTimersLocked() {
	if host.frameClosed {
		return
	}
	if host.idle == nil {
		host.idle = time.AfterFunc(idleMinimizeDelay, host.minimizeMemory)
	} else if host.frameBoosts == 0 {
		host.idle.Reset(idleMinimizeDelay)
	}
	if host.settle == nil {
		host.settle = time.AfterFunc(readyMinimizeDelay, host.minimizeMemory)
	} else if host.frameBoosts == 0 {
		host.settle.Reset(readyMinimizeDelay)
	}
}
