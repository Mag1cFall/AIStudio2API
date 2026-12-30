package camoufoxnative

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/i18n"
	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
	"github.com/gofrs/flock"
	"github.com/gorilla/websocket"
)

const aiStudioOrigin = "https://aistudio.google.com"

const generateContentPath = "/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/GenerateContent"

// directGenerateMark 是 SendProtected 发出的 GenerateContent 在页面 XHR 的 Content-Type 值后追加的参数，浏览器桥在请求发出前删去，不发往上游
const directGenerateMark = "; aistudio2api-direct=1"

// publicHeaderNames 是页面 MakerSuite 请求共用的公共头，x-goog-ext-519733851-bin 由页面 GetLoggingContext 响应得出
var publicHeaderNames = []string{
	"x-goog-api-key",
	"x-goog-authuser",
	"x-user-agent",
	"x-aistudio-visit-id",
	"user-agent",
}

// Worker 保存单个账户的长驻 Camoufox 进程、标签页池与 WAA service
//
// 锁归属：
//   - mu：保护主页状态（contextID/page/state/closed/pageCatalog/driveToken*/interactionOrigins）、
//     标签页池（tabs/chats/chatsChanged/chatOpening/chatOpenErr/reloads/selected）与主窗口通道缓存（chrome*）
//   - inputMu：串行化页面可信输入与标签页切换（配合原子计数 inputWaiters 让前台优先）
//   - frameMu：单进程模式下保护 frameBoosts、frameClosed、unboostTimers、idle、settle、minimizePending 与帧率切换；
//     共享宿主模式下改由 host.frameMu 接管并保护 workerBoosts（host/userContext/userContextID 启动后不变）
//   - genRouteMu：保护 genRouteChanged、directGen、armedGen（同标签页界面 Generate 与 SendProtected 互斥）
//   - bridgeInitMu：串行化主窗口常驻流式响应桥的首次安装
//   - bridgeMu：保护 bridgeStreams 与 bridgeCancel
//
// 跨锁顺序：inputMu → frameMu / host.frameMu → mu；
// inputMu → bridgeInitMu → genRouteMu / mu；
// bridgeInitMu → bridgeMu；mu、genRouteMu 与 bridgeMu 为叶锁，持有期间不再获取其余锁
type Worker struct {
	mu         sync.Mutex
	process    *browserProcess
	connection *websocket.Conn
	client     *bidiClient
	contextID  string
	rhythm     rhythm.Rhythm
	profile    AccountProfile
	// page 为页面主世界中保存官方 WAA service 与受保护请求状态的对象
	page   pageHandle
	state  State
	closed bool
	// closedReason 是窗口被用户关掉或浏览器没有回应而结束时的原因，服务自己关闭时为空
	closedReason error
	// abandoned 在 closedReason 非空时为真，供调度无锁读取
	abandoned atomic.Bool
	// openTabs 是有头窗口中账户打开着的标签页数
	openTabs  atomic.Int32
	cacheLock *flock.Flock
	// cookieChanges 是尚未交给 options.CookiesChanged 的登录 Cookie 变化次数
	cookieChanges atomic.Int32
	// cookieOrder 是启动时写入浏览器的各 Cookie 的序号
	cookieOrder map[cookieKey]int
	// interactionOrigins 是已恢复 Cookie 对应站点及官网的 origin 列表，用于写入与刷新 Firefox 交互权限
	interactionOrigins []string
	pageCatalog        PageCatalog
	// driveToken、driveTokenAt 与 driveDenied 是页面冷启动 GenerateAccessToken 观察到的 Drive 令牌与 401 状态
	driveToken   string
	driveTokenAt time.Time
	driveDenied  bool
	// options 是启动选项，重新载入页面时沿用
	options Options
	// tabs 是有进行中受保护请求或已被替换的标签页，键为标签页的 context
	tabs map[string]*tabUse
	// chats 是可运行界面对话的标签页，第一个是当前页面所在的标签页
	chats []*chatTab
	// readyPages 是当前未重置的可立即接收请求的界面对话标签页数，供选号路径无锁读取
	readyPages atomic.Int32
	// chatsChanged 在界面对话标签页空出或新开结束时关闭
	chatsChanged chan struct{}
	// chatOpening 表示正在后台新开界面对话标签页，chatOpenErr 是最近一次新开失败的原因
	chatOpening atomic.Bool
	chatOpenErr error
	// reloads 是重新载入切换标签页的次数，用于丢弃切换前开始新开的标签页
	reloads uint64
	// selected 是浏览器窗口中选中的标签页
	selected string
	inputMu  sync.Mutex
	// inputWaiters 是正在等待 inputMu 的前台操作数
	inputWaiters atomic.Int32
	frameMu      sync.Mutex
	// frameBoosts 是进行中的界面操作数，大于 0 时 vsync 不分频并启用图层绘制
	frameBoosts int
	// frameClosed 表示 Worker 已开始关闭，不再发送帧率或内存回收命令
	frameClosed bool
	// unboostTimers 保存响应结束后尚未到期的延迟降帧定时器
	unboostTimers map[*time.Timer]struct{}
	// idle 在最后一次界面操作 idleMinimizeDelay 后发出 memory-pressure
	idle *time.Timer
	// settle 在 Worker 就绪 readyMinimizeDelay 后发出一次 memory-pressure
	settle *time.Timer
	// minimizePending 表示有一次内存回收因界面提帧而被推迟，待 frameBoosts 归零后按 readyMinimizeDelay 补发
	minimizePending bool
	genRouteMu      sync.Mutex
	genRouteChanged chan struct{}
	// directGen 记录各标签页正在经 SendProtected 直接发出的 GenerateContent 请求数
	directGen map[string]int
	// armedGen 记录各标签页当前已登记等待界面 GenerateContent 发出的状态
	armedGen map[string]bool
	// chromeCtxID 缓存浏览器主窗口界面层的 BiDi context ID
	chromeCtxID string
	// chromeSubscribed 表示已为浏览器主窗口订阅 script.message
	chromeSubscribed bool
	// chromeBridgeReady 表示浏览器主窗口常驻流式响应桥已安装
	chromeBridgeReady bool
	// chromeBridgeChID 是常驻主窗口流式响应桥使用的 script.message 通道 ID
	chromeBridgeChID string
	bridgeInitMu     sync.Mutex
	bridgeMu         sync.Mutex
	// bridgeStreams 按 streamID 分发主窗口流式响应桥推送的发出确认、响应头、正文块与结束标记
	bridgeStreams map[string]*bridgeStream
	// bridgeCancel 结束主窗口流式响应桥的分发协程
	bridgeCancel context.CancelCauseFunc

	// host 为多账户共享单浏览器进程时的宿主对象，单进程直接启动模式为 nil
	host *browserHost
	// userContext 与 userContextID 为共享宿主上本账户容器的 BiDi UUID 与 Firefox 内部编号（slot 0 为空/0）
	userContext       string
	userContextID     uint32
	windowOuterW      int
	windowOuterH      int
	// window0 是独立浏览器模式下让默认上下文报出指纹窗口几何的设置，共用浏览器模式为空
	window0           defaultContextWindow
	containerPrefKeys []string
	proxyRelay        *proxydial.Relay
	// workerBoosts 记录本账户在共享宿主上的活跃提帧计数，由 host.frameMu 保护
	workerBoosts int

	window windowStatus
}

// tabUse 是一个标签页中进行中的受保护请求数，retired 表示该标签页已被重新载入的页面替换
type tabUse struct {
	requests int
	retired  bool
}

// Start 启动隔离 Camoufox 并完成一次官网 WAA bootstrap
func Start(ctx context.Context, options Options) (*Worker, error) {
	state, err := loadStorageState(options.StorageStatePath)
	if err != nil {
		return nil, err
	}
	options.reportStartup(StartupPreparingBrowser)
	ffVersion := camoufoxFirefoxMajor
	fingerprint, err := loadAccountCamoufoxConfig(options.StorageStatePath, ffVersion, options.Locale, options.Timezone)
	if err != nil {
		return nil, err
	}
	account, err := loadAccountRhythm(options.StorageStatePath)
	if err != nil {
		return nil, err
	}
	accountProfile, err := loadAccountProfile(options.StorageStatePath)
	if err != nil {
		return nil, err
	}
	cacheDirectory, cacheLock, pending, err := lockAccountCache(options.StorageStatePath)
	if err != nil {
		return nil, err
	}
	if pending {
		if _, err := cacheLock.TryLockContext(ctx, cacheLockPoll); err != nil {
			return nil, fmt.Errorf("等待旧 Worker 释放账户浏览器缓存: %w", err)
		}
	}
	options.CacheDirectory = cacheDirectory
	worker := &Worker{cacheLock: cacheLock, options: options, tabs: make(map[string]*tabUse), rhythm: account, profile: accountProfile}
	failed := true
	defer func() {
		if failed {
			_ = worker.abort()
		}
	}()
	if canShareBrowser(options) {
		host, _, err := acquireSharedBrowser(ctx, worker, options, fingerprint)
		if err != nil {
			return nil, err
		}
		worker.host = host
		worker.process = host.process
		worker.connection = host.connection
		worker.client = host.client
		if err := worker.setupContainer(ctx, options, fingerprint); err != nil {
			return nil, err
		}
	} else {
		worker.window0 = newDefaultContextWindow(fingerprint)
		for {
			err := worker.launch(ctx, options, fingerprint)
			if err == nil {
				break
			}
			if !errors.Is(err, errBrowserStartupStalled) {
				return nil, err
			}
			if err := worker.closeBrowser(); err != nil {
				return nil, err
			}
		}
	}
	if err := worker.bootstrap(ctx, options, state); err != nil {
		return nil, err
	}
	if options.Headless && !options.liveView {
		containerDiv := max(interactiveFrameRate, worker.profile.FrameRate)
		if host := worker.host; host != nil {
			var apply bool
			var globalDiv int
			var wSeq, gSeq uint64
			host.frameMu.Lock()
			if !host.frameClosed {
				if worker.workerBoosts == 0 {
					apply = true
					wSeq = host.nextContainerFrameSeqLocked(worker.userContextID)
					if host.frameBoosts == 0 {
						globalDiv = host.idleDivisor
						host.globalFrameSeq++
						gSeq = host.globalFrameSeq
					}
				}
				host.ensureSharedHostTimersLocked()
			}
			host.frameMu.Unlock()
			if apply {
				if err := worker.applySharedRenderState(ctx, worker.contextID, false, containerDiv, globalDiv, wSeq, gSeq); err != nil {
					return nil, fmt.Errorf("停止 Camoufox 标签页绘制: %w", err)
				}
			}
		} else {
			if _, err := worker.chromeEvaluate(ctx, containerRenderStateExpr(0, worker.contextID, false, containerDiv, containerDiv, 0, 0)); err != nil {
				return nil, fmt.Errorf("停止 Camoufox 标签页绘制: %w", err)
			}
			worker.frameMu.Lock()
			if !worker.frameClosed {
				worker.idle = time.AfterFunc(idleMinimizeDelay, worker.minimizeMemory)
				worker.settle = time.AfterFunc(readyMinimizeDelay, worker.minimizeMemory)
			}
			worker.frameMu.Unlock()
		}
	}
	if len(worker.chats) > 0 {
		worker.scheduleIdlePrepare(worker.chats[0])
	}
	worker.showIdle(i18n.Translate(i18n.Console, "空闲"), false)
	failed = false
	return worker, nil
}

// browserStartupTimeout 为 Camoufox 完成启动并响应 session.new 的最长等待
const browserStartupTimeout = 30 * time.Second

// pageImageTimeout 为页面载入等待官方 WAA 程序图片请求结束的上限，到期后页面照常就绪
const pageImageTimeout = 3 * time.Second

// pageReleaseTimeout 为页面载入结束后移除载入期间 BiDi 资源的期限
const pageReleaseTimeout = 10 * time.Second

var errBrowserStartupStalled = errors.New("Camoufox 启动未完成")

var ErrProxyUnreachable = errors.New("代理不可达")

const proxyWatchInterval = 2 * time.Second

// watchProxy 在返回的 context 结束前定期连接代理，连接失败时以 ErrProxyUnreachable 取消该 context
func watchProxy(ctx context.Context, proxy string) (context.Context, func()) {
	watchCtx, cancel := context.WithCancelCause(ctx)
	stop := func() { cancel(nil) }
	parsed, err := url.Parse(strings.TrimSpace(proxy))
	if err != nil || parsed.Host == "" {
		return watchCtx, stop
	}
	address := proxydial.Address(parsed)
	go func() {
		ticker := time.NewTicker(proxyWatchInterval)
		defer ticker.Stop()
		dialer := net.Dialer{Timeout: proxyWatchInterval}
		for {
			select {
			case <-watchCtx.Done():
				return
			case <-ticker.C:
			}
			connection, err := dialer.DialContext(watchCtx, "tcp", address)
			if err != nil {
				if watchCtx.Err() == nil {
					cancel(fmt.Errorf("%w %s: %v", ErrProxyUnreachable, address, err))
				}
				return
			}
			_ = connection.Close()
		}
	}()
	return watchCtx, stop
}

func (worker *Worker) launch(ctx context.Context, options Options, fingerprint map[string]any) error {
	options.reportStartup(StartupLaunchingBrowser)
	process, endpoint, err := launchBrowser(ctx, options, fingerprint)
	if err != nil {
		return err
	}
	worker.process = process
	options.reportStartup(StartupConnectingBiDi)
	worker.connection, worker.client, err = openBrowserSession(ctx, endpoint, process, worker.rhythm, worker.profile)
	if err != nil {
		return err
	}
	if runtime.GOOS != "windows" && options.Headless {
		return placeWindow(ctx, worker.client)
	}
	return nil
}

// openBrowserSession 连接浏览器的 BiDi 端点并建立会话，浏览器在 browserStartupTimeout 内没有回应连接或 session.new 时返回 errBrowserStartupStalled
func openBrowserSession(ctx context.Context, endpoint string, process *browserProcess, account rhythm.Rhythm, profile AccountProfile) (*websocket.Conn, *bidiClient, error) {
	dialer := websocket.Dialer{HandshakeTimeout: browserStartupTimeout}
	connection, _, err := dialer.DialContext(ctx, endpoint, nil)
	if err != nil {
		if ctx.Err() == nil && os.IsTimeout(err) {
			return nil, nil, errBrowserStartupStalled
		}
		return nil, nil, fmt.Errorf("连接 Camoufox BiDi: %w", err)
	}
	client := newBiDiClient(connection, process)
	client.headed = process.headed
	client.rhythm = account
	client.pointerStyle = profile.Pointer
	sessionCtx, cancel := context.WithTimeout(ctx, browserStartupTimeout)
	defer cancel()
	if _, err := client.command(sessionCtx, "session.new", map[string]any{"capabilities": map[string]any{}}); err != nil {
		_ = connection.Close()
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, errBrowserStartupStalled
		}
		return nil, nil, err
	}
	return connection, client, nil
}

// placeWindow 移动主窗口，使页面内容区的屏幕坐标与 Windows 版一致
func placeWindow(ctx context.Context, client *bidiClient) error {
	result, err := client.command(ctx, "browser.getClientWindows", map[string]any{})
	if err != nil {
		return err
	}
	window := result["clientWindows"].([]any)[0].(map[string]any)
	_, err = client.command(ctx, "browser.setClientWindowState", map[string]any{
		"clientWindow": window["clientWindow"], "state": "normal", "x": windowsWindowPosition, "y": windowsWindowPosition + windowsChromeHeight - hostChromeHeight,
	})
	return err
}

// defaultContextWindow 是独立浏览器模式下默认上下文（编号 0）的页面报出账户指纹窗口几何所需的设置
type defaultContextWindow struct {
	// prefs 是 Camoufox 按上下文读的外窗与窗口位置默认值 roverfox.s.win_ow_0、win_oh_0、win_sx_0、win_sy_0
	prefs map[string]string
	// x、y、width、height 是指纹内容区的屏幕坐标与内窗尺寸，CSS 像素；width 为 0 时不移动窗口
	x, y, width, height int
}

// newDefaultContextWindow 由账户指纹得出默认上下文的窗口设置
// 内容区原点按外窗与内窗之差推出：左右与下边框各占宽度差的一半，与 SpiderMonkey 宿主相同
func newDefaultContextWindow(config map[string]any) defaultContextWindow {
	sx, okSX := integer(config, "window.screenX")
	sy, okSY := integer(config, "window.screenY")
	ow, okOW := integer(config, "window.outerWidth")
	oh, okOH := integer(config, "window.outerHeight")
	iw, okIW := integer(config, "window.innerWidth")
	ih, okIH := integer(config, "window.innerHeight")
	var window defaultContextWindow
	if !okSX || !okSY || !okOW || !okOH || ow <= 0 || oh <= 0 {
		return window
	}
	window.prefs = map[string]string{
		"win_ow_0": strconv.Itoa(ow),
		"win_oh_0": strconv.Itoa(oh),
		"win_sx_0": strconv.Itoa(sx),
		"win_sy_0": strconv.Itoa(sy),
	}
	if okIW && okIH && iw > 0 && ih > 0 && ow >= iw && oh >= ih {
		side := (ow - iw) / 2
		window.x, window.y, window.width, window.height = sx+side, sy+oh-ih-side, iw, ih
	}
	return window
}

// defaultContextWindowExpression 在浏览器主窗口写入默认上下文的窗口偏好，再移动并缩放主窗口，使选中标签页内容区的屏幕坐标与尺寸等于指纹
// 内窗、mozInnerScreenX/Y、iframe 与指针事件的屏幕坐标由真实窗口给出，外窗与窗口位置由偏好报出
// 约束：缩放后浏览器界面的高度会变，每次缩放后重新量，最多缩放 3 次，尺寸一致后再移动；差值不到半个 CSS 像素即为一致
const defaultContextWindowExpression = `(() => {
  const def = Services.prefs.getDefaultBranch("roverfox.s.");
  for (const [k, v] of Object.entries(%s)) def.setStringPref(k, v);
  const target = %s;
  if (!target.width) return;
  for (let pass = 0; pass < 3; pass++) {
    const r = gBrowser.selectedBrowser.getBoundingClientRect();
    const dw = target.width - r.width, dh = target.height - r.height;
    if (Math.abs(dw) >= 0.5 || Math.abs(dh) >= 0.5) {
      window.resizeTo(Math.round(window.outerWidth + dw), Math.round(window.outerHeight + dh));
      continue;
    }
    const dx = target.x - (window.mozInnerScreenX + r.left), dy = target.y - (window.mozInnerScreenY + r.top);
    if (Math.abs(dx) >= 0.5 || Math.abs(dy) >= 0.5) window.moveTo(Math.round(window.screenX + dx), Math.round(window.screenY + dy));
    return;
  }
})()`

// applyDefaultContextWindow 在首次导航前让默认上下文的页面报出账户指纹的窗口几何；共用浏览器模式由容器偏好负责
func (worker *Worker) applyDefaultContextWindow(ctx context.Context) error {
	if worker.window0.prefs == nil {
		return nil
	}
	prefs, err := json.Marshal(worker.window0.prefs)
	if err != nil {
		return err
	}
	target, err := json.Marshal(map[string]int{"x": worker.window0.x, "y": worker.window0.y, "width": worker.window0.width, "height": worker.window0.height})
	if err != nil {
		return err
	}
	if _, err := worker.chromeEvaluate(ctx, fmt.Sprintf(defaultContextWindowExpression, prefs, target)); err != nil {
		return fmt.Errorf("设置 Camoufox 窗口几何: %w", err)
	}
	return nil
}

// interactiveFrameRate 是无头 Worker 未指定账户刷新率时的默认软件 vsync 频率（Hz）
const interactiveFrameRate = 60

// idleMinimizeDelay 为无头 Worker 最后一次界面操作后发出 memory-pressure 的空闲时长
const idleMinimizeDelay = 25 * time.Second

// readyMinimizeDelay 为无头 Worker 就绪后发出一次 memory-pressure 的延迟，回收浏览器启动与首次载入留下的渲染目标与 GC 垃圾
const readyMinimizeDelay = 2 * time.Second

// responseUnboostDelay 为流式响应结束后保持高刷新帧率的宽限时长，覆盖伴随 CountTokens、HaTS 与页面后台动画帧
var responseUnboostDelay = 3 * time.Second

// minimizeMemory 在无界面操作时发出 memory-pressure heap-minimize，回收各进程 GC 堆与软件 WebRender 缓存
// 界面操作期间到期时记为 minimizePending，待操作结束后按 readyMinimizeDelay 补发
func (worker *Worker) minimizeMemory() {
	if worker.host != nil {
		worker.host.minimizeMemory()
		return
	}
	worker.frameMu.Lock()
	if worker.frameClosed {
		worker.frameMu.Unlock()
		return
	}
	if worker.frameBoosts > 0 {
		worker.minimizePending = true
		worker.frameMu.Unlock()
		return
	}
	worker.minimizePending = false
	worker.frameMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := worker.chromeEvaluate(ctx, "Services.obs.notifyObservers(null, 'memory-pressure', 'heap-minimize')"); err != nil {
		slog.Warn("Camoufox 空闲回收内存失败", "error", err)
	}
}

// applySharedRenderState 在不持有 host.frameMu 的前提下切换共享宿主中本账户容器的刷新分频与图层绘制状态
func (worker *Worker) applySharedRenderState(ctx context.Context, ctxID string, active bool, containerDiv, globalDiv int, wSeq, gSeq uint64) error {
	expr := containerRenderStateExpr(worker.userContextID, ctxID, active, containerDiv, globalDiv, wSeq, gSeq)
	worker.mu.Lock()
	ownChrome := worker.chromeCtxID
	worker.mu.Unlock()
	if ownChrome != "" {
		_, err := worker.client.evaluate(ctx, ownChrome, expr)
		return err
	}
	_, err := worker.host.chromeEvaluate(ctx, expr)
	return err
}

// boostFrames 在无头 Worker 界面操作期间将本账户容器的刷新分频设为 1、关闭空闲布局节流并开启本窗口图层绘制
// 返回的释放函数幂等；本账户全部并发操作结束后恢复本账户的 1 Hz 空闲分频与 500 ms 空闲节流，宿主全部空闲时再恢复主进程 vsync 分频
// 共享宿主模式下在 host.frameMu 内维护计数、序号与定时器，BiDi IPC 在锁外执行
func (worker *Worker) boostFrames(ctx context.Context) (func(), error) {
	if !worker.options.Headless || worker.options.liveView {
		return func() {}, nil
	}
	containerDiv := max(interactiveFrameRate, worker.profile.FrameRate)
	if host := worker.host; host != nil {
		var needWorker, needGlobal bool
		var ctxID string
		var globalDiv int
		var wSeq, gSeq uint64
		host.frameMu.Lock()
		if host.frameClosed {
			host.frameMu.Unlock()
			return func() {}, nil
		}
		if worker.workerBoosts == 0 {
			needWorker = true
			wSeq = host.nextContainerFrameSeqLocked(worker.userContextID)
			worker.mu.Lock()
			ctxID = worker.contextID
			worker.mu.Unlock()
		}
		if host.frameBoosts == 0 {
			needGlobal = true
			globalDiv = 1
			host.globalFrameSeq++
			gSeq = host.globalFrameSeq
			if host.idle != nil {
				host.idle.Stop()
			}
			if host.settle != nil && host.settle.Stop() {
				host.minimizePending = true
			}
		}
		worker.workerBoosts++
		host.frameBoosts++
		host.frameMu.Unlock()

		release := sync.OnceFunc(func() {
			var restoreWorker, restoreGlobal bool
			var restoreCtxID string
			var restoreDiv int
			var rwSeq, rgSeq uint64
			host.frameMu.Lock()
			worker.workerBoosts--
			host.frameBoosts--
			if host.frameClosed {
				host.frameMu.Unlock()
				return
			}
			if worker.workerBoosts == 0 {
				restoreWorker = true
				rwSeq = host.nextContainerFrameSeqLocked(worker.userContextID)
				worker.mu.Lock()
				restoreCtxID = worker.contextID
				worker.mu.Unlock()
			}
			if host.frameBoosts == 0 {
				restoreGlobal = true
				restoreDiv = host.idleDivisor
				host.globalFrameSeq++
				rgSeq = host.globalFrameSeq
				if host.minimizePending {
					if host.settle != nil {
						host.settle.Reset(readyMinimizeDelay)
					} else {
						host.settle = time.AfterFunc(readyMinimizeDelay, host.minimizeMemory)
					}
				}
				if host.idle != nil {
					host.idle.Reset(idleMinimizeDelay)
				}
			}
			host.frameMu.Unlock()
			if restoreWorker || restoreGlobal {
				restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := worker.applySharedRenderState(restoreCtx, restoreCtxID, false, containerDiv, restoreDiv, rwSeq, rgSeq); err != nil {
					slog.Warn("恢复 Camoufox 刷新帧率失败", "ucid", worker.userContextID, "error", err)
				}
			}
		})
		if needWorker || needGlobal {
			applyCtx, cancelApply := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			err := worker.applySharedRenderState(applyCtx, ctxID, true, containerDiv, globalDiv, wSeq, gSeq)
			cancelApply()
			if err != nil {
				release()
				return nil, fmt.Errorf("提高 Camoufox 刷新帧率: %w", err)
			}
		}
		return release, nil
	}
	worker.frameMu.Lock()
	defer worker.frameMu.Unlock()
	if worker.frameClosed {
		return func() {}, nil
	}
	if worker.frameBoosts == 0 {
		worker.mu.Lock()
		ctxID := worker.contextID
		worker.mu.Unlock()
		if _, err := worker.chromeEvaluate(ctx, containerRenderStateExpr(0, ctxID, true, containerDiv, 1, 0, 0)); err != nil {
			return nil, fmt.Errorf("提高 Camoufox 刷新帧率: %w", err)
		}
		if worker.idle != nil {
			worker.idle.Stop()
		}
		if worker.settle != nil && worker.settle.Stop() {
			worker.minimizePending = true
		}
	}
	worker.frameBoosts++
	var once sync.Once
	return func() {
		once.Do(func() {
			worker.frameMu.Lock()
			defer worker.frameMu.Unlock()
			worker.frameBoosts--
			if worker.frameBoosts > 0 || worker.frameClosed {
				return
			}
			restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			worker.mu.Lock()
			ctxID := worker.contextID
			worker.mu.Unlock()
			if _, err := worker.chromeEvaluate(restoreCtx, containerRenderStateExpr(0, ctxID, false, containerDiv, containerDiv, 0, 0)); err != nil {
				slog.Warn("恢复 Camoufox 刷新帧率失败", "error", err)
			}
			if worker.minimizePending {
				if worker.settle != nil {
					worker.settle.Reset(readyMinimizeDelay)
				} else {
					worker.settle = time.AfterFunc(readyMinimizeDelay, worker.minimizeMemory)
				}
			}
			if worker.idle != nil {
				worker.idle.Reset(idleMinimizeDelay)
			}
		})
	}, nil
}

// unboostAfter 在 delay 后释放一次帧率提升；Worker 关闭前已排队的定时器被取消
func (worker *Worker) unboostAfter(unboost func(), delay time.Duration) {
	if delay <= 0 {
		unboost()
		return
	}
	if host := worker.host; host != nil {
		host.frameMu.Lock()
		if host.frameClosed {
			host.frameMu.Unlock()
			return
		}
		if host.unboostTimers == nil {
			host.unboostTimers = make(map[*time.Timer]pendingUnboost)
		}
		var timer *time.Timer
		timer = time.AfterFunc(delay, func() {
			host.frameMu.Lock()
			delete(host.unboostTimers, timer)
			closed := host.frameClosed
			host.frameMu.Unlock()
			if !closed {
				unboost()
			}
		})
		host.unboostTimers[timer] = pendingUnboost{worker: worker, unboost: unboost}
		host.frameMu.Unlock()
		return
	}
	worker.frameMu.Lock()
	if worker.frameClosed {
		worker.frameMu.Unlock()
		return
	}
	if worker.unboostTimers == nil {
		worker.unboostTimers = make(map[*time.Timer]struct{})
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		worker.frameMu.Lock()
		delete(worker.unboostTimers, timer)
		closed := worker.frameClosed
		worker.frameMu.Unlock()
		if !closed {
			unboost()
		}
	})
	worker.unboostTimers[timer] = struct{}{}
	worker.frameMu.Unlock()
}

// stopFrameTimers 停止全部空闲回收与延迟降帧定时器，并阻止关闭后继续发送帧率恢复命令
func (worker *Worker) stopFrameTimers() {
	worker.frameMu.Lock()
	worker.frameClosed = true
	if worker.idle != nil {
		worker.idle.Stop()
	}
	if worker.settle != nil {
		worker.settle.Stop()
	}
	for timer := range worker.unboostTimers {
		timer.Stop()
		delete(worker.unboostTimers, timer)
	}
	worker.frameMu.Unlock()
}

const browserWindowURL = "chrome://browser/content/browser.xhtml"

// bindOwnChromeContext 查找并缓存承载 contentCtxID 所在顶层浏览器窗口的 BiDi chrome context ID
func (worker *Worker) bindOwnChromeContext(ctx context.Context, contentCtxID string) error {
	if worker.host == nil || contentCtxID == "" {
		return nil
	}
	expr := fmt.Sprintf(`(() => {
  try {
    const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
    for (const win of Services.wm.getEnumerator("navigator:browser")) {
      const tab = win.gBrowser?.tabs.find(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q);
      if (tab) return NavigableManager.getIdForBrowsingContext(win.browsingContext) || "";
    }
  } catch {}
  return "";
})()`, contentCtxID)
	res, err := worker.host.chromeEvaluate(ctx, expr)
	if err != nil {
		return err
	}
	if id, _ := res["value"].(string); id != "" {
		worker.mu.Lock()
		worker.chromeCtxID = id
		worker.mu.Unlock()
		return nil
	}
	return errors.New("Camoufox BiDi 没有浏览器主窗口")
}

// chromeContext 返回当前 Worker 所属浏览器窗口界面层的 BiDi context ID，首次查询后缓存在 Worker 上
func (worker *Worker) chromeContext(ctx context.Context) (string, error) {
	worker.mu.Lock()
	cached := worker.chromeCtxID
	worker.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	if worker.host != nil {
		return worker.host.chromeContext(ctx)
	}
	tree, err := worker.client.command(ctx, "browsingContext.getTree", map[string]any{"maxDepth": 0, "moz:scope": "chrome"})
	if err != nil {
		return "", err
	}
	contexts, _ := tree["contexts"].([]any)
	for _, item := range contexts {
		window, _ := item.(map[string]any)
		if window["url"] == browserWindowURL {
			id, _ := window["context"].(string)
			if id != "" {
				worker.mu.Lock()
				worker.chromeCtxID = id
				worker.mu.Unlock()
				return id, nil
			}
		}
	}
	return "", errors.New("Camoufox BiDi 没有浏览器主窗口")
}

func (worker *Worker) chromeEvaluate(ctx context.Context, expression string) (map[string]any, error) {
	worker.mu.Lock()
	ownChrome := worker.chromeCtxID
	worker.mu.Unlock()
	if ownChrome == "" && worker.host != nil {
		return worker.host.chromeEvaluate(ctx, expression)
	}
	contextID, err := worker.chromeContext(ctx)
	if err != nil {
		return nil, err
	}
	return worker.client.evaluate(ctx, contextID, expression)
}

// ensureChromeChannel 缓存浏览器主窗口 context 并一次性订阅 script.message
func (worker *Worker) ensureChromeChannel(ctx context.Context) (string, error) {
	contextID, err := worker.chromeContext(ctx)
	if err != nil {
		return "", err
	}
	worker.mu.Lock()
	subscribed := worker.chromeSubscribed
	worker.mu.Unlock()
	if !subscribed {
		// 优先仅为当前浏览器窗口订阅 script.message，若引擎限制 contexts 为内容页则退回全局订阅（BiDi 规范保证去重）
		if _, err := worker.client.command(ctx, "session.subscribe", map[string]any{
			"events":   []string{"script.message"},
			"contexts": []string{contextID},
		}); err != nil {
			if _, globalErr := worker.client.command(ctx, "session.subscribe", map[string]any{
				"events": []string{"script.message"},
			}); globalErr != nil {
				return "", fmt.Errorf("订阅主窗口 script.message: %w", globalErr)
			}
		}
		worker.mu.Lock()
		worker.chromeSubscribed = true
		worker.mu.Unlock()
	}
	return contextID, nil
}

// chromeCallFunction 在浏览器主窗口的界面层调用函数声明，支持传入 bidiChannelArgument 接收流式消息
func (worker *Worker) chromeCallFunction(ctx context.Context, declaration string, arguments ...any) (map[string]any, error) {
	contextID, err := worker.ensureChromeChannel(ctx)
	if err != nil {
		return nil, err
	}
	return worker.client.callFunction(ctx, contextID, declaration, arguments...)
}

const selectTabExpression = `(() => {
  const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
  for (const win of Services.wm.getEnumerator("navigator:browser")) {
    const tab = win.gBrowser?.tabs.find(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q);
    if (tab) { win.gBrowser.selectedTab = tab; break; }
  }
})()`

const selectTabAndRenderExpression = `(() => {
  const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
  for (const win of Services.wm.getEnumerator("navigator:browser")) {
    const tab = win.gBrowser?.tabs.find(t => NavigableManager.getIdForBrowser(t.linkedBrowser) === %q);
    if (tab) {
      win.gBrowser.selectedTab = tab;
      if (tab.linkedBrowser) tab.linkedBrowser.renderLayers = true;
      break;
    }
  }
})()`

// trackTab 登记账户新开的标签页：按账户设置它的输入节奏，有头窗口另记下用户关掉它时的处理
func (worker *Worker) trackTab(contextID string) {
	worker.client.setContextBehavior(contextID, worker.rhythm, worker.profile.Pointer)
	if worker.headedWindow() {
		worker.openTabs.Add(1)
		worker.client.watchTab(contextID, worker.tabClosed)
	}
}

func (worker *Worker) createWindow(ctx context.Context) (string, error) {
	params := map[string]any{"type": "window"}
	if worker.userContext != "" {
		params["userContext"] = worker.userContext
	}
	created, err := worker.client.command(ctx, "browsingContext.create", params)
	if err != nil {
		return "", fmt.Errorf("打开浏览器新窗口失败: %w", err)
	}
	contextID, _ := created["context"].(string)
	if contextID == "" {
		return "", errors.New("浏览器打开新窗口失败")
	}
	worker.trackTab(contextID)
	return contextID, nil
}

func (worker *Worker) createTab(ctx context.Context) (string, error) {
	params := map[string]any{"type": "tab", "background": true}
	worker.mu.Lock()
	refContext := worker.contextID
	worker.mu.Unlock()
	if refContext != "" {
		params["referenceContext"] = refContext
	}
	if worker.userContext != "" {
		params["userContext"] = worker.userContext
	}
	created, err := worker.client.command(ctx, "browsingContext.create", params)
	if err != nil {
		return "", fmt.Errorf("打开新标签页: %w", err)
	}
	contextID, _ := created["context"].(string)
	if contextID == "" {
		return "", errors.New("Camoufox BiDi 新标签页无效")
	}
	worker.trackTab(contextID)
	return contextID, nil
}

func (worker *Worker) inputMutex() *sync.Mutex {
	return &worker.inputMu
}

func (worker *Worker) inputWaiterCount() *atomic.Int32 {
	return &worker.inputWaiters
}

func (worker *Worker) unlockInput() {
	worker.inputMutex().Unlock()
}

// lockInput 为前台操作取得 inputMu
func (worker *Worker) lockInput() {
	waiters := worker.inputWaiterCount()
	waiters.Add(1)
	worker.inputMutex().Lock()
	waiters.Add(-1)
}

// lockInputWithin 为前台操作取得 inputMu，ctx 结束或等满 limit 时放弃等待并返回错误，此后取得的 inputMu 立即释放
func (worker *Worker) lockInputWithin(ctx context.Context, limit time.Duration) error {
	waiters := worker.inputWaiterCount()
	mu := worker.inputMutex()
	waiters.Add(1)
	locked := make(chan struct{})
	go func() {
		mu.Lock()
		close(locked)
	}()
	timeout := time.NewTimer(limit)
	defer timeout.Stop()
	var err error
	select {
	case <-locked:
	case <-ctx.Done():
		err = ctx.Err()
	case <-timeout.C:
		err = context.DeadlineExceeded
	}
	waiters.Add(-1)
	if err != nil {
		go func() {
			<-locked
			mu.Unlock()
		}()
	}
	return err
}

// lockInputIdle 在没有前台操作等待时取得 inputMu，后台新开对话让界面运行先接收输入
func (worker *Worker) lockInputIdle() {
	waiters := worker.inputWaiterCount()
	mu := worker.inputMutex()
	for {
		mu.Lock()
		if waiters.Load() == 0 {
			return
		}
		mu.Unlock()
		runtime.Gosched()
	}
}

func (worker *Worker) getSelected() string {
	worker.mu.Lock()
	selected := worker.selected
	worker.mu.Unlock()
	return selected
}

func (worker *Worker) setSelected(contextID string) {
	worker.mu.Lock()
	worker.selected = contextID
	worker.mu.Unlock()
}

// clearSelectedLocked 在持有 worker.mu 时清除与 contextID 匹配的选中记录
func (worker *Worker) clearSelectedLocked(contextID string) {
	if worker.selected == contextID {
		worker.selected = ""
	}
}

// selectTab 经浏览器界面层选中标签页并记为选中；调用方持有 inputMu
func (worker *Worker) selectTab(ctx context.Context, contextID string) error {
	if _, err := worker.chromeEvaluate(ctx, fmt.Sprintf(selectTabExpression, contextID)); err != nil {
		return fmt.Errorf("选中新标签页: %w", err)
	}
	worker.setSelected(contextID)
	return nil
}

// openTab 在后台新建标签页并选中它，返回其 context；调用方持有 inputMu
func (worker *Worker) openTab(ctx context.Context) (string, error) {
	contextID, err := worker.createTab(ctx)
	if err != nil {
		return "", err
	}
	if err := worker.selectTab(ctx, contextID); err != nil {
		return "", errors.Join(err, worker.closeTab(contextID))
	}
	return contextID, nil
}

// closeBrowser 关闭未完成启动的 Camoufox，保留账户缓存锁
func (worker *Worker) closeBrowser() error {
	err := worker.process.Close()
	worker.process = nil
	return err
}

func (worker *Worker) abort() error {
	if worker == nil {
		return nil
	}
	worker.mu.Lock()
	if worker.closed {
		worker.mu.Unlock()
		return nil
	}
	worker.closed = true
	var contexts []string
	seen := make(map[string]struct{}, len(worker.chats)+len(worker.tabs)+1)
	for _, tab := range worker.chats {
		stopIdlePrepare(tab)
		stopExtraTabTimer(tab)
		if tab.contextID != "" {
			contexts = append(contexts, tab.contextID)
			seen[tab.contextID] = struct{}{}
		}
	}
	for contextID := range worker.tabs {
		if _, ok := seen[contextID]; !ok {
			contexts = append(contexts, contextID)
			seen[contextID] = struct{}{}
		}
	}
	if worker.contextID != "" {
		if _, ok := seen[worker.contextID]; !ok {
			contexts = append(contexts, worker.contextID)
		}
	}
	worker.syncReadyPages()
	host := worker.host
	connection := worker.connection
	process := worker.process
	worker.mu.Unlock()
	worker.closeProxyRelay()
	if host != nil {
		return worker.releaseSharedHost(false, contexts)
	}
	worker.stopFrameTimers()
	worker.stopChromeStreamBridge()
	if connection != nil {
		_ = connection.Close()
	}
	closeErr := process.Close()
	if process == nil || process.terminated() {
		closeErr = errors.Join(closeErr, releaseAccountCache(worker.cacheLock))
	}
	return closeErr
}

// PageCatalog 返回当前页面载入时 GetLoggingContext、GetAiStudioBenefitTier 与 ListModels 的响应正文
func (worker *Worker) PageCatalog() PageCatalog {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	return worker.pageCatalog
}

// SetLoggingContext 以页内改写后的 GetLoggingContext 响应替换当前页面目录中的日志上下文
func (worker *Worker) SetLoggingContext(body []byte) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	worker.pageCatalog.Logging = body
}

// DriveAccessToken 返回当前页面冷启动时观察到的 Drive access token、取得时刻与是否被 401 拒绝
func (worker *Worker) DriveAccessToken() (string, time.Time, bool) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	return worker.driveToken, worker.driveTokenAt, worker.driveDenied
}

// Reload 在新标签页按官网冷启动重新载入页面，成功后切换过去并保留原页面直至其进行中请求结束
// 载入失败时关闭新标签页，原页面保持不变
func (worker *Worker) Reload(ctx context.Context) error {
	worker.mu.Lock()
	if worker.closed {
		err := worker.closedErrorLocked()
		worker.mu.Unlock()
		return err
	}
	options := worker.options
	worker.mu.Unlock()
	options.StartupProgress = nil
	worker.lockInput()
	defer worker.unlockInput()
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return err
	}
	defer unboost()
	if err := worker.grantInteractionPermissions(ctx, worker.currentInteractionOrigins()); err != nil {
		return err
	}
	contextID, err := worker.openTab(ctx)
	if err != nil {
		return err
	}
	loaded, err := worker.openPage(ctx, options, contextID, true)
	if err != nil {
		worker.mu.Lock()
		worker.clearSelectedLocked(contextID)
		worker.mu.Unlock()
		return errors.Join(err, worker.closeTab(contextID))
	}
	return worker.switchTab(contextID, loaded)
}

// switchTab 切换到已载入页面的标签页，关闭空闲的额外标签页并退役在用标签页，在用标签页在其中最后一个请求结束后关闭
func (worker *Worker) switchTab(contextID string, loaded loadedPage) error {
	worker.mu.Lock()
	previous := worker.contextID
	for _, tab := range worker.chats {
		stopIdlePrepare(tab)
		stopExtraTabTimer(tab)
	}
	var extra []*chatTab
	if len(worker.chats) > 1 {
		extra = worker.chats[1:]
	}
	worker.reloads++
	worker.contextID, worker.page, worker.state, worker.pageCatalog = contextID, loaded.page, loaded.state, loaded.catalog
	worker.driveToken, worker.driveTokenAt, worker.driveDenied = loaded.driveToken, loaded.driveTokenAt, loaded.driveDenied
	worker.chats = []*chatTab{{contextID: contextID, page: loaded.page, model: loaded.model}}
	worker.syncReadyPages()
	if previous != contextID || worker.selected == "" {
		worker.selected = contextID
	}
	var closing []string
	retire := func(id string) {
		if use := worker.tabs[id]; use != nil {
			use.retired = true
			return
		}
		worker.clearSelectedLocked(id)
		closing = append(closing, id)
	}
	if previous != contextID {
		retire(previous)
	}
	for _, tab := range extra {
		retire(tab.contextID)
	}
	worker.notifyChats()
	worker.mu.Unlock()
	var err error
	for _, id := range closing {
		err = errors.Join(err, worker.closeTab(id))
	}
	return err
}

// beginRequest 记下当前标签页的一个受保护请求并返回其 contextID 与页面对象，调用方须持有 mu
func (worker *Worker) beginRequest() (string, pageHandle) {
	worker.useTab(worker.contextID)
	return worker.contextID, worker.page
}

// useTab 记下 contextID 标签页中开始的一个请求，调用方持有 mu
func (worker *Worker) useTab(contextID string) {
	use := worker.tabs[contextID]
	if use == nil {
		use = &tabUse{}
		worker.tabs[contextID] = use
	}
	use.requests++
}

// finishRequest 结束标签页中的一个受保护请求，已被替换的标签页在其中最后一个请求结束后关闭
func (worker *Worker) finishRequest(contextID string) {
	worker.mu.Lock()
	use := worker.tabs[contextID]
	use.requests--
	idle := use.requests == 0
	if idle {
		delete(worker.tabs, contextID)
	}
	closing := idle && use.retired && !worker.closed
	if closing {
		worker.clearSelectedLocked(contextID)
	}
	worker.mu.Unlock()
	if closing {
		if err := worker.closeTab(contextID); err != nil {
			slog.Warn("关闭已替换的 Camoufox 标签页失败", "context", contextID, "error", err)
		}
	}
}

func (worker *Worker) closeTab(contextID string) error {
	worker.mu.Lock()
	client := worker.client
	worker.mu.Unlock()
	if client == nil {
		return nil
	}
	if client.unwatchTab(contextID) != nil {
		worker.openTabs.Add(-1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.command(ctx, "browsingContext.close", map[string]any{"context": contextID}); err != nil {
		return fmt.Errorf("关闭标签页: %w", err)
	}
	client.clearContextState(contextID)
	return nil
}

// ProtocolHeaders 返回当前页面观察到的 MakerSuite 公共请求头副本（publicHeaderNames）
func (worker *Worker) ProtocolHeaders(ctx context.Context) (http.Header, error) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if worker.closed {
		return nil, worker.closedErrorLocked()
	}
	return worker.state.Headers.Clone(), nil
}

// Proof 在一次页面调用中写入官网 prompt 并为 SHA-256 digest 生成 fresh WAA proof，页面值未同步时最多重试 5 秒
func (worker *Worker) Proof(ctx context.Context, digest string, prompt string) (string, error) {
	lockStarted := time.Now()
	worker.lockInput()
	defer worker.unlockInput()
	worker.mu.Lock()
	defer worker.mu.Unlock()
	locked := time.Now()
	prooftime.Observe(ctx, prooftime.Lock, locked.Sub(lockStarted))
	if worker.closed {
		return "", worker.closedErrorLocked()
	}
	prompt = normalizePromptNewlines(prompt)
	deadline := time.Now().Add(5 * time.Second)
	for {
		result, err := worker.client.callFunction(ctx, worker.contextID, proofFunction, worker.page, prompt, digest)
		if err != nil {
			return "", fmt.Errorf("生成 fresh WAA proof: %w", err)
		}
		if result["type"] != "null" {
			value, _ := result["value"].(string)
			var page struct {
				Proof string `json:"proof"`
				pageProofTiming
			}
			if err := json.Unmarshal([]byte(value), &page); err != nil {
				return "", fmt.Errorf("解析 fresh WAA proof: %w", err)
			}
			if !strings.HasPrefix(page.Proof, "!") {
				return "", errors.New("fresh WAA proof 前缀无效")
			}
			page.observe(ctx, locked)
			return page.Proof, nil
		}
		if time.Now().After(deadline) {
			return "", errors.New("官网 prompt 状态未同步")
		}
		if err := waitContext(ctx, 100*time.Millisecond); err != nil {
			return "", err
		}
	}
}

// State 返回 runtime 的不可变状态副本
func (worker *Worker) State() State {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	state := worker.state
	state.Headers = state.Headers.Clone()
	return state
}

// pageUnloadDelay 是标签页离开官网页面后等浏览器发出页面卸载时 sendBeacon 上报的时长
const pageUnloadDelay = time.Second

// Close 像用户离开页面一样先把各标签页导航到空白页，等页面卸载时的上报发出后结束 BiDi session 并清理 Camoufox profile
func (worker *Worker) Close() error {
	if worker == nil {
		return nil
	}
	worker.mu.Lock()
	closed := worker.closed
	worker.mu.Unlock()
	if closed {
		return nil
	}
	if err := worker.shutdown(true); err != nil {
		return err
	}
	worker.mu.Lock()
	worker.closed = true
	for _, tab := range worker.chats {
		stopIdlePrepare(tab)
		stopExtraTabTimer(tab)
	}
	worker.syncReadyPages()
	worker.mu.Unlock()
	return nil
}

// retiring 跟踪仍在后台关闭中的 Worker
var retiring sync.WaitGroup

// Retire 将 Worker 标记关闭并在后台执行卸载上报与进程清理，调用后立即返回
// 期间同账户新启动的 Worker 会等待其释放账户缓存锁；后续调用 Close 直接返回
func (worker *Worker) Retire() {
	if worker != nil {
		worker.retire(nil)
	}
}

// Abandoned 报告 Worker 是否因窗口被用户关掉或浏览器没有回应而结束
func (worker *Worker) Abandoned() bool {
	return worker.abandoned.Load()
}

// closedErrorLocked 返回已结束的 Worker 拒绝请求的原因，调用方持有 mu
func (worker *Worker) closedErrorLocked() error {
	if worker.closedReason != nil {
		return worker.closedReason
	}
	return errors.New("Camoufox runtime 已关闭")
}

// retire 将 Worker 标记关闭并在后台清理，reason 非空表示窗口已被用户关掉或浏览器没有回应
func (worker *Worker) retire(reason error) {
	worker.mu.Lock()
	if worker.closed {
		worker.mu.Unlock()
		return
	}
	worker.closed, worker.closedReason = true, reason
	worker.abandoned.Store(reason != nil)
	for _, tab := range worker.chats {
		stopIdlePrepare(tab)
		stopExtraTabTimer(tab)
	}
	worker.syncReadyPages()
	worker.notifyChats()
	worker.mu.Unlock()
	if reason != nil {
		slog.Info("下一次请求时重新打开账户的浏览器窗口", "source", worker.accountName(), "reason", reason)
	}
	directory := worker.options.CacheDirectory
	if directory != "" {
		retiringCaches.Store(directory, struct{}{})
	}
	retiring.Go(func() {
		if err := worker.shutdown(false); err != nil {
			slog.Warn("Camoufox Worker 后台关闭失败", "error", err)
		}
		retiringCaches.Delete(directory)
	})
}

// WaitRetired 等待在后台关闭中的 Worker 全部关闭
func WaitRetired() {
	retiring.Wait()
}

// gracefulBrowserExitTimeout 为正常关闭发送 browser.close 后等待浏览器自行退出的上限，覆盖并行高负载下的 SQLite 落盘
const gracefulBrowserExitTimeout = 15 * time.Second

// gracefulLeaveTimeout 为正常关闭时标签页离开官网页面的上限
const gracefulLeaveTimeout = 6 * time.Second

// CloseTimeout 是正常关闭一个 Worker 的最长时间：离开页面、等浏览器自行退出，没有退出时结束进程树并等主进程退出，再删除 profile
const CloseTimeout = gracefulLeaveTimeout + gracefulBrowserExitTimeout + 2*browserProcessCloseTimeout + profileRemoveTimeout

// shutdown 将全部标签页导航至 about:blank 等待卸载上报，随后关闭浏览器并释放账户缓存锁
//   - graceful=true（Close）：先并行导航空白页并等待卸载上报，再经 browser.close 给足退出窗口落盘持久化站点状态
//   - graceful=false（Retire）：3 秒上限，直接结束会话并回收进程，不等待落盘
//   - closedReason 非空：不再操作页面；用户关掉窗口时等浏览器自行退出至多 windowCloseWait，没有回应时立即结束进程树；共用浏览器只清理本账户
func (worker *Worker) shutdown(graceful bool) error {
	worker.mu.Lock()
	host := worker.host
	client := worker.client
	connection := worker.connection
	process := worker.process
	reason := worker.closedReason
	contexts := make([]string, 0, len(worker.chats)+len(worker.tabs))
	seen := make(map[string]struct{}, len(worker.chats)+len(worker.tabs))
	for _, tab := range worker.chats {
		stopIdlePrepare(tab)
		stopExtraTabTimer(tab)
		contexts = append(contexts, tab.contextID)
		seen[tab.contextID] = struct{}{}
	}
	for contextID := range worker.tabs {
		if _, ok := seen[contextID]; !ok {
			contexts = append(contexts, contextID)
		}
	}
	worker.mu.Unlock()
	if host != nil {
		if reason == nil && client != nil && connection != nil && host.alive() {
			limit := 3 * time.Second
			if graceful {
				limit = gracefulLeaveTimeout
			}
			closeCtx, cancel := context.WithTimeout(context.Background(), limit)
			client.leavePages(closeCtx, contexts)
			if graceful {
				saveCtx, cancelSave := context.WithTimeout(context.Background(), gracefulBrowserExitTimeout)
				if err := worker.saveContainerPersistedState(saveCtx); err != nil {
					slog.Warn("保存浏览器站点数据失败", "error", err)
				}
				cancelSave()
			}
			cancel()
		}
		return worker.releaseSharedHost(graceful, contexts)
	}
	worker.stopFrameTimers()
	if reason != nil {
		client.abandon(reason)
	}
	worker.stopChromeStreamBridge()
	if errors.Is(reason, errWindowClosed) {
		timer := time.NewTimer(windowCloseWait)
		select {
		case <-process.done:
		case <-timer.C:
		}
		timer.Stop()
	}
	exitedCleanly := false
	if reason == nil && client != nil && connection != nil {
		limit := 3 * time.Second
		if graceful {
			limit = gracefulLeaveTimeout
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), limit)
		client.leavePages(closeCtx, contexts)
		if graceful {
			// 独立计时等待 browser.close 与进程树退出，避免导航空白页或并行负载挤压 SQLite 落盘窗口
			graceCtx, cancelGrace := context.WithTimeout(context.Background(), gracefulBrowserExitTimeout)
			_, _ = client.command(graceCtx, "browser.close", map[string]any{})
			if process != nil {
				select {
				case <-process.done:
					exitedCleanly = true
				case <-graceCtx.Done():
				}
			}
			cancelGrace()
		}
		if !exitedCleanly {
			_, _ = client.command(closeCtx, "session.end", map[string]any{})
		}
		cancel()
		_ = connection.Close()
	}
	if exitedCleanly {
		process.markCleanShutdown()
	}
	closeErr := process.Close()
	// 浏览器进程树已确认终结时即使删除临时 profile 或收尾返回错误，也必须释放账户缓存锁，防止新建 Worker 永久等待超时
	if process == nil || process.terminated() {
		closeErr = errors.Join(closeErr, releaseAccountCache(worker.cacheLock))
	}
	return closeErr
}

// leavePages 把各标签页导航到空白页并等页面的卸载请求发出
func (client *bidiClient) leavePages(ctx context.Context, contexts []string) {
	if len(contexts) == 0 {
		return
	}
	navCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tasks := make([]func() error, len(contexts))
	for i, contextID := range contexts {
		tasks[i] = func() error {
			_, err := client.command(navCtx, "browsingContext.navigate", map[string]any{"context": contextID, "url": "about:blank", "wait": "complete"})
			return err
		}
	}
	_ = parallel(tasks...)
	_ = waitContext(ctx, pageUnloadDelay)
}

func parallel(functions ...func() error) error {
	errs := make([]error, len(functions))
	var wait sync.WaitGroup
	for index, function := range functions {
		wait.Go(func() { errs[index] = function() })
	}
	wait.Wait()
	return errors.Join(errs...)
}

// cookieInteractionOrigins 提取恢复 Cookie 涉及的站点与官网 origin，过滤 IP 字面量与无效主机名
func cookieInteractionOrigins(cookies []storageCookie) []string {
	origins := make([]string, 0, len(cookies)+1)
	seen := make(map[string]struct{}, len(cookies)+1)
	addHost := func(raw string) {
		host := strings.Trim(strings.ToLower(strings.TrimSpace(raw)), ".")
		if host == "" || strings.ContainsAny(host, " \t\r\n/:@") {
			return
		}
		if net.ParseIP(strings.Trim(host, "[]")) != nil {
			return
		}
		origin := "https://" + host
		if _, ok := seen[origin]; ok {
			return
		}
		seen[origin] = struct{}{}
		origins = append(origins, origin)
	}
	seen[aiStudioOrigin] = struct{}{}
	origins = append(origins, aiStudioOrigin)
	for _, cookie := range cookies {
		addHost(cookie.Domain)
		if cookie.PartitionKey != "" {
			if strings.HasPrefix(cookie.PartitionKey, "(") && strings.HasSuffix(cookie.PartitionKey, ")") {
				parts := strings.Split(cookie.PartitionKey[1:len(cookie.PartitionKey)-1], ",")
				if len(parts) >= 2 && (parts[0] == "http" || parts[0] == "https") {
					addHost(parts[1])
				}
			} else if parsed, err := url.Parse(cookie.PartitionKey); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") {
				addHost(parsed.Hostname())
			}
		}
	}
	return origins
}

func (worker *Worker) recordInteractionOrigins(origins []string) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	seen := make(map[string]struct{}, len(worker.interactionOrigins)+len(origins))
	for _, existing := range worker.interactionOrigins {
		seen[existing] = struct{}{}
	}
	for _, origin := range origins {
		if origin == "" {
			continue
		}
		if _, ok := seen[origin]; ok {
			continue
		}
		seen[origin] = struct{}{}
		worker.interactionOrigins = append(worker.interactionOrigins, origin)
	}
}

// currentInteractionOrigins 返回 Worker 已记录的交互权限 origin 副本，至少包含官网 origin
func (worker *Worker) currentInteractionOrigins() []string {
	worker.mu.Lock()
	origins := append([]string(nil), worker.interactionOrigins...)
	worker.mu.Unlock()
	if len(origins) == 0 {
		return []string{aiStudioOrigin}
	}
	return origins
}

// grantInteractionPermissionsBodyJS 为主窗口脚本片段，给指定来源与当前容器全部 Cookie 站点写入 storageAccessAPI 交互权限
// 由 grantInteractionPermissions 与 installCookiesChrome 共用
const grantInteractionPermissionsBodyJS = `
  const ucid = %d;
  const oa = ucid ? { userContextId: ucid } : {};
  const expire = Date.now() + Services.prefs.getIntPref("privacy.userInteraction.expiration", 3888000) * 1000;
  const seen = new Set();
  const grant = origin => {
    if (!origin) return;
    let principal;
    try {
      principal = ucid
        ? Services.scriptSecurityManager.createContentPrincipal(Services.io.newURI(origin), oa)
        : Services.scriptSecurityManager.createContentPrincipalFromOrigin(origin);
    } catch {
      return;
    }
    let base;
    try {
      base = principal.baseDomain;
    } catch {
      base = principal.asciiHost;
    }
    if (!base || seen.has(base)) return;
    seen.add(base);
    Services.perms.addFromPrincipal(principal, "storageAccessAPI", Ci.nsIPermissionManager.ALLOW_ACTION, Ci.nsIPermissionManager.EXPIRE_TIME, expire);
  };
  for (const origin of %s) grant(origin);
  try {
    for (const c of Services.cookies.cookies) {
      if ((c.originAttributes?.userContextId || 0) !== ucid) continue;
      if (c.rawHost) grant("https://" + c.rawHost);
      const pk = c.originAttributes?.partitionKey || "";
      if (pk.startsWith("(") && pk.endsWith(")")) {
        const parts = pk.slice(1, -1).split(",");
        if (parts.length >= 2 && (parts[0] === "http" || parts[0] === "https") && parts[1]) {
          grant(parts[0] + "://" + parts[1]);
        }
      }
    }
  } catch {}`

// grantInteractionPermissions 按 baseDomain 为已恢复及当前持有的全部 Cookie 站点写入 storageAccessAPI 权限
// 有效期沿用 Firefox 首选项 privacy.userInteraction.expiration
func (worker *Worker) grantInteractionPermissions(ctx context.Context, origins []string) error {
	if len(origins) == 0 {
		origins = []string{aiStudioOrigin}
	}
	encoded, err := json.Marshal(origins)
	if err != nil {
		return err
	}
	expression := "(() => {" + fmt.Sprintf(grantInteractionPermissionsBodyJS, worker.userContextID, encoded) + "\n})()"
	if _, err := worker.chromeEvaluate(ctx, expression); err != nil {
		return fmt.Errorf("写入 Firefox 站点交互权限: %w", err)
	}
	return nil
}

// chromeCookiePayload 是经主窗口 Services.cookies.add 批量写入的单条 Cookie
type chromeCookiePayload struct {
	Name         string `json:"name"`
	Value        string `json:"value"`
	Domain       string `json:"domain"`
	Path         string `json:"path"`
	Expiry       *int64 `json:"expiry"`
	HTTPOnly     bool   `json:"httpOnly"`
	Secure       bool   `json:"secure"`
	SameSite     string `json:"sameSite"`
	SourceOrigin string `json:"sourceOrigin"`
}

// installCookiesChrome 在浏览器主窗口一次 XPCOM 调用中按顺序批量写入 Cookie 与对应站点的 storageAccessAPI 权限
// 直接调用 Services.cookies.add，避免加载 WebDriver BiDi storage/network 模块
func (worker *Worker) installCookiesChrome(ctx context.Context, cookies []storageCookie, origins []string, focusBrowser bool) error {
	if len(origins) == 0 {
		origins = []string{aiStudioOrigin}
	}
	items := make([]chromeCookiePayload, 0, len(cookies))
	for _, item := range cookies {
		var expiry *int64
		if item.Expires > 0 {
			v := int64(math.Floor(item.Expires))
			expiry = &v
		}
		sameSite := strings.ToLower(item.SameSite)
		if sameSite != "strict" && sameSite != "lax" && !(sameSite == "none" && item.Secure) {
			sameSite = ""
		}
		sourceOrigin := item.PartitionKey
		if sourceOrigin != "" && !(strings.HasPrefix(sourceOrigin, "(") && strings.HasSuffix(sourceOrigin, ")")) {
			if parsed, err := url.Parse(sourceOrigin); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" {
				sourceOrigin = parsed.Scheme + "://" + parsed.Host
			}
		}
		pathVal := item.Path
		if pathVal == "" {
			pathVal = "/"
		}
		items = append(items, chromeCookiePayload{
			Name:         item.Name,
			Value:        item.Value,
			Domain:       item.Domain,
			Path:         pathVal,
			Expiry:       expiry,
			HTTPOnly:     item.HTTPOnly,
			Secure:       item.Secure,
			SameSite:     sameSite,
			SourceOrigin: sourceOrigin,
		})
	}
	encodedCookies, err := json.Marshal(items)
	if err != nil {
		return err
	}
	encodedOrigins, err := json.Marshal(origins)
	if err != nil {
		return err
	}
	focusExpr := ""
	if focusBrowser && worker.options.Headless && !worker.options.liveView && worker.host == nil {
		focusExpr = "\n  try { Services.focus.activeWindow = window; gBrowser?.selectedBrowser?.focus(); } catch {}"
	}
	expression := fmt.Sprintf(`(() => {
  const cookies = %s;
  const cookieUcid = %d;
  const skipped = [];
  const sameSiteValue = s => {
    if (s === "lax") return Ci.nsICookie.SAMESITE_LAX;
    if (s === "strict") return Ci.nsICookie.SAMESITE_STRICT;
    if (s === "none") return Ci.nsICookie.SAMESITE_NONE;
    return Ci.nsICookie.SAMESITE_UNSET;
  };
  for (const c of cookies) {
    const isSession = c.expiry === null;
    const expiryMs = isSession ? Number.MAX_SAFE_INTEGER : Services.cookies.maybeCapExpiry(c.expiry * 1000);
    const originAttributes = cookieUcid ? { userContextId: cookieUcid } : {};
    const hasPartition = Boolean(c.sourceOrigin);
    try {
      if (hasPartition) {
        if (c.sourceOrigin.startsWith("(") && c.sourceOrigin.endsWith(")")) {
          originAttributes.partitionKey = c.sourceOrigin;
        } else {
          originAttributes.partitionKey = ChromeUtils.getPartitionKeyFromURL(c.sourceOrigin, "", false);
        }
      }
      const isPartitioned = (originAttributes.partitionKey?.length || 0) > 0 && !!c.secure;
      const schemeType = c.secure ? Ci.nsICookie.SCHEME_HTTPS : Ci.nsICookie.SCHEME_HTTP;
      const cv = Services.cookies.add(
        c.domain,
        c.path || "/",
        c.name,
        c.value,
        !!c.secure,
        !!c.httpOnly,
        isSession,
        expiryMs,
        originAttributes,
        sameSiteValue(c.sameSite),
        schemeType,
        isPartitioned
      );
      if (cv.result !== Ci.nsICookieValidation.eOK) {
        throw new Error("写入 Cookie " + c.name + ": " + cv.errorString);
      }
    } catch (err) {
      if (hasPartition) {
        skipped.push({ name: c.name, domain: c.domain, partitionKey: c.sourceOrigin, error: String(err) });
        continue;
      }
      throw err;
    }
  }`+grantInteractionPermissionsBodyJS+focusExpr+`
  return JSON.stringify(skipped);
})()`, encodedCookies, worker.userContextID, worker.userContextID, encodedOrigins)
	res, err := worker.chromeEvaluate(ctx, expression)
	if err != nil {
		return fmt.Errorf("写入 Cookie 与站点交互权限: %w", err)
	}
	if raw, ok := res["value"].(string); ok && raw != "" && raw != "[]" {
		var skipped []struct {
			Name         string `json:"name"`
			Domain       string `json:"domain"`
			PartitionKey string `json:"partitionKey"`
			Error        string `json:"error"`
		}
		if json.Unmarshal([]byte(raw), &skipped) == nil {
			for _, s := range skipped {
				slog.Warn("跳过无法恢复的分区 Cookie", "name", s.Name, "domain", s.Domain, "partition_key", s.PartitionKey, "error", s.Error)
			}
		}
	}
	return nil
}

// applyCookies 按顺序写入 Cookie 并记录与写入对应站点的 Firefox 交互权限，供启动恢复与运行期 SetCookies 共用
func (worker *Worker) applyCookies(ctx context.Context, cookies []storageCookie, focusBrowser bool) error {
	origins := cookieInteractionOrigins(cookies)
	worker.recordInteractionOrigins(origins)
	return worker.installCookiesChrome(ctx, cookies, origins, focusBrowser)
}

func (worker *Worker) restoreCookies(ctx context.Context, cookies []storageCookie) error {
	worker.cookieOrder = make(map[cookieKey]int, len(cookies))
	for index, cookie := range cookies {
		worker.cookieOrder[cookie.key()] = index
	}
	return worker.applyCookies(ctx, cookies, true)
}

// openSharedAccountContext 在共享宿主中为当前账户打开独立顶层窗口；首个账户复用启动自带窗口并关闭空白页
func (worker *Worker) openSharedAccountContext(ctx context.Context) (string, error) {
	if blankID := worker.host.claimInitialBlankTab(); blankID != "" {
		created, err := worker.client.command(ctx, "browsingContext.create", map[string]any{
			"type": "tab", "referenceContext": blankID, "userContext": worker.userContext,
		})
		if err != nil {
			return "", err
		}
		createdID, _ := created["context"].(string)
		if createdID == "" {
			return "", errors.New("浏览器打开新窗口失败")
		}
		worker.trackTab(createdID)
		worker.setSelected(createdID)
		if err := worker.bindOwnChromeContext(ctx, createdID); err != nil {
			return "", errors.Join(err, worker.closeTab(createdID))
		}
		worker.sizeHeadedSharedWindow(ctx)
		closeCtx, cancelClose := context.WithTimeout(ctx, 5*time.Second)
		_, _ = worker.client.command(closeCtx, "browsingContext.close", map[string]any{"context": blankID})
		cancelClose()
		return createdID, nil
	}
	createdID, err := worker.createWindow(ctx)
	if err != nil {
		return "", err
	}
	worker.setSelected(createdID)
	if err := worker.bindOwnChromeContext(ctx, createdID); err != nil {
		return "", errors.Join(err, worker.closeTab(createdID))
	}
	worker.sizeHeadedSharedWindow(ctx)
	return createdID, nil
}

// sizeHeadedSharedWindow 在共享有头模式下将当前账户的顶层窗口尺寸设为账户指纹外框
func (worker *Worker) sizeHeadedSharedWindow(ctx context.Context) {
	if worker.options.Headless || worker.windowOuterW <= 0 || worker.windowOuterH <= 0 {
		return
	}
	expr := fmt.Sprintf(`(() => {
  try {
    const w = Math.min(%d, window.screen?.availWidth || %d);
    const h = Math.min(%d, window.screen?.availHeight || %d);
    if (w > 0 && h > 0) window.resizeTo(w, h);
  } catch {}
})()`, worker.windowOuterW, worker.windowOuterW, worker.windowOuterH, worker.windowOuterH)
	_, _ = worker.chromeEvaluate(ctx, expr)
}

func (worker *Worker) bootstrap(ctx context.Context, options Options, storage storageState) error {
	client := worker.client
	var contextID string
	if worker.userContext != "" {
		unboost, err := worker.boostFrames(ctx)
		if err != nil {
			return err
		}
		defer unboost()
		createdID, err := worker.openSharedAccountContext(ctx)
		if err != nil {
			return err
		}
		contextID = createdID
	} else {
		tree, err := client.command(ctx, "browsingContext.getTree", map[string]any{"maxDepth": 0})
		if err != nil {
			return err
		}
		contexts, _ := tree["contexts"].([]any)
		if len(contexts) == 0 {
			return errors.New("Camoufox BiDi 未返回初始 tab")
		}
		root, _ := contexts[0].(map[string]any)
		for _, item := range contexts {
			candidate, _ := item.(map[string]any)
			if uc, _ := candidate["userContext"].(string); uc == "" || uc == "default" {
				root = candidate
				break
			}
		}
		contextID, _ = root["context"].(string)
		if contextID == "" {
			return errors.New("Camoufox BiDi 初始 tab 无效")
		}
		worker.trackTab(contextID)
		worker.setSelected(contextID)
	}
	worker.contextID = contextID
	if err := worker.prepareHeadedWindow(ctx); err != nil {
		return err
	}
	if err := parallel(
		func() error { return client.installLocalStorage(ctx, contextID, storage.Origins) },
		func() error { return worker.restoreCookies(ctx, storage.Cookies) },
		func() error { return worker.applyDefaultContextWindow(ctx) },
	); err != nil {
		return err
	}
	loaded, err := worker.openPage(ctx, options, contextID, true)
	if err != nil {
		return err
	}
	worker.page, worker.state, worker.pageCatalog = loaded.page, loaded.state, loaded.catalog
	worker.driveToken, worker.driveTokenAt, worker.driveDenied = loaded.driveToken, loaded.driveTokenAt, loaded.driveDenied
	worker.chats = []*chatTab{{contextID: contextID, page: loaded.page, model: loaded.model}}
	worker.selected = contextID
	worker.syncReadyPages()
	return nil
}

// syncReadyPages 按可接收请求的界面对话标签页数更新 readyPages：正在新开对话的不算，后台空闲准备随时可被请求打断，照算；调用方持有 mu
func (worker *Worker) syncReadyPages() {
	if worker.closed {
		worker.readyPages.Store(0)
		return
	}
	ready := 0
	for _, tab := range worker.chats {
		if !tab.resetting || tab.idlePrepCancel != nil {
			ready++
		}
	}
	worker.readyPages.Store(int32(ready))
}

// OpeningPage 无锁判断是否正在后台新开界面对话标签页
func (worker *Worker) OpeningPage() bool {
	return worker.chatOpening.Load()
}

// ReadyPages 返回当前可立即接收请求的界面对话标签页数
func (worker *Worker) ReadyPages() int {
	return int(worker.readyPages.Load())
}

// loadedPage 是一次官网页面载入取得的 WAA 页面对象、页面状态与目录 RPC 响应
type loadedPage struct {
	page         pageHandle
	model        string
	state        State
	catalog      PageCatalog
	driveToken   string
	driveTokenAt time.Time
	driveDenied  bool
}

// pageSelectedModelExpression 读取官网页面当前选中的模型 ID：优先模型选择卡片的模型名，否则回退 localStorage 中的用户偏好
const pageSelectedModelExpression = `(() => {
  const name = document.querySelector('.model-selector-card [data-test-id="model-name"]')?.textContent?.trim();
  if (name) return name;
  try {
    const pref = JSON.parse(localStorage.getItem('aiStudioUserPreference') || '{}');
    if (typeof pref.promptModel === 'string' && pref.promptModel) return pref.promptModel;
  } catch {}
  return '';
})()`

// openPage 在 contextID 标签页按官网冷启动流程载入新对话页并返回页面对象、目录与公共头
//   - 安装 preload 在官网 WAA service 首次调用 getMetadata 时交出实例
//   - 载入期间采集目录 RPC、GenerateAccessToken、首个带 x-aistudio-visit-id 的公共头与 WAA 图片请求
//   - holdsInput 为真表示调用方已持有 inputMu 且目标标签页处于选中状态，否则关闭启动弹层时自行加锁切页
func (worker *Worker) openPage(ctx context.Context, options Options, contextID string, holdsInput bool) (loadedPage, error) {
	client := worker.client
	serviceChannel := rand.Text()
	services, err := client.openChannel(serviceChannel)
	if err != nil {
		return loadedPage{}, err
	}
	defer client.closeChannel(serviceChannel)
	client.startLoad(contextID)
	defer client.endLoad(contextID)
	var preloadScript string
	var bridgeLoadActive, released bool
	// release 移除载入期间登记的主窗口桥监听与 preload，原请求超时或取消后仍以独立期限执行
	release := func() error {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pageReleaseTimeout)
		defer cancel()
		var removals []func() error
		if bridgeLoadActive {
			removals = append(removals, func() error {
				_, err := worker.chromeCallFunction(releaseCtx, chromeBridgeEndLoadFunction, contextID)
				return err
			})
		}
		if preloadScript != "" {
			removals = append(removals, func() error {
				if _, err := client.command(releaseCtx, "script.removePreloadScript", map[string]any{"script": preloadScript}); err != nil {
					return fmt.Errorf("移除官网 WAA service preload: %w", err)
				}
				return nil
			})
		}
		released = true
		return parallel(removals...)
	}
	defer func() {
		if !released {
			_ = release()
		}
	}()
	for _, preURL := range accountHistoryPreNavURLs(worker.profile) {
		if _, err := client.command(ctx, "browsingContext.navigate", map[string]any{
			"context": contextID,
			"url":     preURL,
			"wait":    "complete",
		}); err != nil {
			return loadedPage{}, fmt.Errorf("初始化标签页历史深度: %w", err)
		}
	}
	setupTasks := []func() error{
		func() error {
			if _, err := client.command(ctx, "session.subscribe", map[string]any{
				"events":   []string{"browsingContext.navigationStarted", "script.message"},
				"contexts": []string{contextID},
			}); err != nil {
				return err
			}
			return nil
		},
		func() error {
			preload, err := client.command(ctx, "script.addPreloadScript", map[string]any{
				"functionDeclaration": servicePreloadFunction,
				"arguments": []map[string]any{{"type": "channel", "value": map[string]any{
					"channel": serviceChannel, "ownership": "root", "serializationOptions": map[string]any{"maxObjectDepth": 0},
				}}},
				"contexts": []string{contextID},
			})
			if err != nil {
				return fmt.Errorf("安装官网 WAA service preload: %w", err)
			}
			preloadScript, _ = preload["script"].(string)
			return nil
		},
		func() error {
			if err := worker.ensureChromeStreamBridge(ctx); err != nil {
				return err
			}
			if _, err := worker.chromeCallFunction(ctx, chromeBridgeStartLoadFunction, contextID); err != nil {
				return fmt.Errorf("开启页面载入桥监听: %w", err)
			}
			bridgeLoadActive = true
			return nil
		},
	}
	if err := parallel(setupTasks...); err != nil {
		return loadedPage{}, err
	}
	var releaseNav func()
	if release, navErr := AcquirePrewarmNavigate(ctx); navErr != nil {
		return loadedPage{}, navErr
	} else if release != nil {
		releaseNav = release
		defer func() {
			if releaseNav != nil {
				releaseNav()
			}
		}()
	}
	options.reportStartup(StartupLoadingAIStudio)
	pagePath := "/prompts/new_chat"
	if options.AuthUser > 0 {
		pagePath = fmt.Sprintf("/u/%d/prompts/new_chat", options.AuthUser)
	}
	target := aiStudioOrigin + pagePath + "?temporary=true"
	if short := shortModelName(options.Model); short != "" {
		target += "&model=" + url.QueryEscape(short)
	}
	pageCtx, stopWatch := watchProxy(ctx, options.Proxy)
	defer stopWatch()
	if _, err := client.command(pageCtx, "browsingContext.navigate", map[string]any{
		"context": contextID,
		"url":     target,
		"wait":    "interactive",
	}); err != nil && !commandErrorContains(err, "NS_ERROR_ABORT") {
		if cause := context.Cause(pageCtx); errors.Is(cause, ErrProxyUnreachable) {
			return loadedPage{}, cause
		}
		if commandErrorContains(err, "NS_ERROR_PROXY_") {
			return loadedPage{}, fmt.Errorf("%w: 导航 AI Studio: %v", ErrProxyUnreachable, err)
		}
		return loadedPage{}, fmt.Errorf("导航 AI Studio: %w", err)
	}
	if err := client.waitFor(pageCtx, contextID, workerPageReadyExpression, 120*time.Second); err != nil {
		if cause := context.Cause(pageCtx); errors.Is(cause, ErrProxyUnreachable) {
			return loadedPage{}, cause
		}
		var denial *AccessDenial
		if errors.As(err, &denial) {
			return loadedPage{}, err
		}
		pageURL, _ := client.evaluateString(ctx, contextID, "location.href")
		return loadedPage{}, fmt.Errorf("AI Studio 输入框未就绪 url=%s: %w", pageURL, err)
	}
	stopWatch()
	pageURL, err := client.evaluateString(ctx, contextID, "location.href")
	if err != nil {
		return loadedPage{}, err
	}
	if location, parseErr := url.Parse(pageURL); parseErr == nil && location.Hostname() == "accounts.google.com" {
		if denial := PageDenial(location); denial != nil {
			return loadedPage{}, denial
		}
		return loadedPage{}, fmt.Errorf("%w url=%s", ErrAuthenticationRequired, pageURL)
	}
	if err := client.waitFor(ctx, contextID, loggingContextReadyExpression, 30*time.Second); err != nil {
		return loadedPage{}, fmt.Errorf("等待官网 GetLoggingContext 响应: %w", err)
	}
	catalog, err := client.pageCatalog(ctx, contextID, 30*time.Second)
	if releaseNav != nil {
		releaseNav()
		releaseNav = nil
	}
	if err != nil {
		return loadedPage{}, err
	}
	if tsdtv, evalErr := client.evaluateString(ctx, contextID, pageTSDtVExpression); evalErr == nil {
		catalog.BuildAgency = BuildAgencyFromTSDtV(tsdtv)
		catalog.InteractionModels, catalog.InteractionBackground = InteractionModelsFromTSDtV(tsdtv)
		catalog.DefaultModel = DefaultPromptModelFromTSDtV(tsdtv)
	}
	options.reportStartup(StartupLocatingWAA)
	serviceCtx, cancelService := context.WithTimeout(ctx, 30*time.Second)
	service, err := services.next(serviceCtx)
	cancelService()
	if err != nil {
		return loadedPage{}, fmt.Errorf("等待官网 WAA service: %w", err)
	}
	if err := client.waitLoad(ctx, contextID, 30*time.Second, "发出带 x-aistudio-visit-id 的 MakerSuite 请求", func(load *pageLoad) bool { return load.headers != nil }); err != nil {
		return loadedPage{}, err
	}
	options.reportStartup(StartupBootstrappingWAA)
	if err := client.waitLoad(ctx, contextID, pageImageTimeout, "完成官方 WAA 程序的图片请求", func(load *pageLoad) bool { return load.image }); err != nil {
		if ctx.Err() != nil {
			return loadedPage{}, err
		}
		slog.Warn("官方 WAA 程序的图片请求没有结束，继续载入页面", "error", err)
	}
	client.mu.Lock()
	observed := client.loads[contextID].headers
	client.mu.Unlock()
	driveToken, driveTokenAt, driveDenied := client.pageAccessToken(contextID)
	if err := release(); err != nil {
		return loadedPage{}, err
	}
	if selectors, err := findKnownOverlays(ctx, client, contextID); err != nil {
		return loadedPage{}, err
	} else if len(selectors) > 0 {
		if !holdsInput {
			worker.lockInput()
			err = worker.selectTab(ctx, contextID)
			if err == nil {
				_, err = dismissKnownOverlays(ctx, client, contextID)
			}
			worker.unlockInput()
			if err != nil {
				return loadedPage{}, err
			}
		} else if _, err := dismissKnownOverlays(ctx, client, contextID); err != nil {
			return loadedPage{}, err
		}
	}
	page, err := client.callFunctionHandle(ctx, contextID, pageObjectFunction, pageHandle(service))
	if err != nil {
		return loadedPage{}, fmt.Errorf("构造官网 WAA 页面对象: %w", err)
	}
	if page == "" {
		return loadedPage{}, errors.New("官网高层 snapshot 函数不存在")
	}
	snapshotKey, err := client.callFunctionString(ctx, contextID, `page => page.key`, page)
	if err != nil {
		return loadedPage{}, fmt.Errorf("读取官网 snapshot 函数名: %w", err)
	}
	headers := make(http.Header, len(publicHeaderNames))
	for _, name := range publicHeaderNames {
		if value := observed[name]; value != "" {
			headers.Set(name, value)
		}
	}
	for _, name := range []string{"user-agent", "x-goog-api-key", "x-goog-authuser", "x-user-agent"} {
		if headers.Get(name) == "" {
			return loadedPage{}, fmt.Errorf("官网 MakerSuite 请求缺少必要公共头 %s", name)
		}
	}
	pageModel := ""
	if rawModel, evalErr := client.evaluateString(ctx, contextID, pageSelectedModelExpression); evalErr == nil {
		pageModel = fullModelName(rawModel)
	}
	if pageModel == "" {
		pageModel = fullModelName(catalog.DefaultModel)
	}
	if pageModel == "" {
		pageModel = fullModelName(options.Model)
	}
	return loadedPage{page: page, model: pageModel, catalog: catalog, driveToken: driveToken, driveTokenAt: driveTokenAt, driveDenied: driveDenied, state: State{
		PID:         worker.process.command.Process.Pid,
		PageURL:     pageURL,
		PageModel:   shortModelName(pageModel),
		UserAgent:   headers.Get("user-agent"),
		SnapshotKey: snapshotKey,
		Headers:     headers,
	}}, nil
}

func loadStorageState(path string) (storageState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return storageState{}, fmt.Errorf("读取 storage state: %w", err)
	}
	var state storageState
	if err := json.Unmarshal(data, &state); err != nil {
		return storageState{}, fmt.Errorf("解析 storage state: %w", err)
	}
	if len(state.Cookies) == 0 {
		return storageState{}, errors.New("storage state 没有 Cookie")
	}
	return state, nil
}
