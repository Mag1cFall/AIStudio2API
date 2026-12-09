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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
	"github.com/gofrs/flock"
	"github.com/gorilla/websocket"
)

const aiStudioOrigin = "https://aistudio.google.com"

// generateContentPath 是官网 GenerateContent 的 RPC 路径
const generateContentPath = "/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/GenerateContent"

// collectedBodyLimit 为 BiDi 数据收集器保存的单个正文上限
const collectedBodyLimit = 20_000_000

// publicHeaderNames 是页面 MakerSuite 请求共用的公共头，x-goog-ext-519733851-bin 由页面 GetLoggingContext 响应得出
var publicHeaderNames = []string{
	"x-goog-api-key",
	"x-goog-authuser",
	"x-user-agent",
	"x-aistudio-visit-id",
	"user-agent",
}

// Worker 保存单个账户的长驻 Camoufox 与 WAA service
type Worker struct {
	mu         sync.Mutex
	process    *browserProcess
	connection *websocket.Conn
	client     *bidiClient
	contextID  string
	// rhythm 是账户点击与粘贴的事件节奏
	rhythm rhythm.Rhythm
	// profile 是账户持久化的外观、刷新率、历史深度与指针风格特征
	profile AccountProfile
	// page 为页面主世界中保存官方 WAA service 与受保护请求状态的对象
	page      pageHandle
	state     State
	closed    bool
	cacheLock *flock.Flock
	// cookieOrder 是启动时写入浏览器的各 Cookie 的序号
	cookieOrder map[cookieKey]int
	// interactionOrigins 是已恢复 Cookie 对应站点及官网的 origin 列表，用于写入与刷新 Firefox 交互权限，由 mu 保护
	interactionOrigins []string
	// pageCatalog 是页面载入时目录 RPC 的响应正文
	pageCatalog PageCatalog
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
	chatOpening bool
	chatOpenErr error
	// reloads 是重新载入切换标签页的次数，用于丢弃切换前开始新开的标签页
	reloads uint64
	// selected 是浏览器窗口中选中的标签页
	selected string
	// inputMu 串行化页面输入与标签页切换，同一时刻只有一个标签页接收指针与输入
	inputMu sync.Mutex
	// inputWaiters 是正在等待 inputMu 的前台操作数
	inputWaiters atomic.Int32
	// frameMu 保护 frameBoosts、frameClosed、unboostTimers 与刷新帧率的切换
	frameMu sync.Mutex
	// frameBoosts 是进行中的界面操作数，大于 0 时页面以 interactiveFrameRate 刷新
	frameBoosts int
	// frameClosed 表示 Worker 已开始关闭，不再发送帧率或内存回收命令
	frameClosed bool
	// unboostTimers 保存响应结束后尚未到期的延迟降帧定时器，由 frameMu 保护
	unboostTimers map[*time.Timer]struct{}
	// idle 在最后一次界面操作 idleMinimizeDelay 后发出 memory-pressure，由 frameMu 保护
	idle *time.Timer
	// settle 在 Worker 就绪 readyMinimizeDelay 后发出一次 memory-pressure，由 frameMu 保护
	settle *time.Timer
	// minimizePending 表示有一次启动期或空闲期内存回收因界面提帧而被推迟，待 frameBoosts 归零后按 readyMinimizeDelay 补发，由 frameMu 保护
	minimizePending bool
	// genRouteMu 与 genRouteChanged 协调同一标签页上界面 Generate（arm 至发出）与 SendProtected(GenerateContent) 互斥，避免跨请求劫持
	genRouteMu      sync.Mutex
	genRouteChanged chan struct{}
	// directGen 记录各标签页正在经 SendProtected 直接发出的 GenerateContent 请求数，由 genRouteMu 保护
	directGen map[string]int
	// armedGen 记录各标签页当前已登记等待界面 GenerateContent 发出的状态，由 genRouteMu 保护
	armedGen map[string]bool
	// bridgeDirectMu 串行化主窗口桥就绪切换与 directAllowed 的增减同步，防止计数漂移
	bridgeDirectMu sync.Mutex
	// chromeCtxID 缓存浏览器主窗口界面层的 BiDi context ID，由 mu 保护
	chromeCtxID string
	// chromeSubscribed 表示已为浏览器主窗口订阅 script.message，由 mu 保护
	chromeSubscribed bool
	// chromeBridgeReady 表示浏览器主窗口常驻流式响应桥已安装，由 mu 保护
	chromeBridgeReady bool
	// chromeBridgeChID 是常驻主窗口流式响应桥使用的 script.message 通道 ID，由 mu 保护
	chromeBridgeChID string
	// bridgeInitMu 串行化主窗口常驻流式响应桥的首次安装
	bridgeInitMu sync.Mutex
	// bridgeMu 保护 bridgeStreams 与 bridgeCancel
	bridgeMu sync.Mutex
	// bridgeStreams 按 streamID 分发主窗口流式响应桥推送的发出确认、响应头、正文块与结束标记
	bridgeStreams map[string]*bridgeStream
	// bridgeCancel 结束主窗口流式响应桥的分发协程
	bridgeCancel context.CancelFunc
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
	if options.Model == "" {
		return nil, errors.New("WAA bootstrap 缺少实时目录聊天模型")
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
	if err := worker.bootstrap(ctx, options, state); err != nil {
		return nil, err
	}
	if options.Headless && !options.liveView {
		if _, err := worker.chromeEvaluate(ctx, worker.idleRenderingExpr()); err != nil {
			return nil, fmt.Errorf("停止 Camoufox 标签页绘制: %w", err)
		}
		worker.idle = time.AfterFunc(idleMinimizeDelay, worker.minimizeMemory)
		worker.settle = time.AfterFunc(readyMinimizeDelay, worker.minimizeMemory)
	}
	if len(worker.chats) > 0 {
		worker.scheduleIdlePrepare(worker.chats[0])
	}
	failed = false
	return worker, nil
}

// browserStartupTimeout 为 Camoufox 完成启动并响应 session.new 的最长等待
const browserStartupTimeout = 30 * time.Second

// pageImageTimeout 为页面载入等待官方 WAA 程序图片请求结束的上限，到期后页面照常就绪
const pageImageTimeout = 30 * time.Second

// pageReleaseTimeout 为页面载入结束后移除载入期间 BiDi 资源的期限
const pageReleaseTimeout = 10 * time.Second

// errBrowserStartupStalled 表示 Camoufox 未在 browserStartupTimeout 内完成启动
var errBrowserStartupStalled = errors.New("Camoufox 启动未完成")

// ErrProxyUnreachable 表示 Worker 载入 AI Studio 期间无法连接代理
var ErrProxyUnreachable = errors.New("代理不可达")

// proxyWatchInterval 为载入 AI Studio 期间检查代理连接的间隔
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

// launch 启动 Camoufox、连接 BiDi 并创建 session
func (worker *Worker) launch(ctx context.Context, options Options, fingerprint map[string]any) error {
	options.reportStartup(StartupLaunchingBrowser)
	process, endpoint, err := launchBrowser(ctx, options, fingerprint)
	if err != nil {
		return err
	}
	worker.process = process
	options.reportStartup(StartupConnectingBiDi)
	dialer := websocket.Dialer{HandshakeTimeout: 30 * time.Second}
	connection, _, err := dialer.DialContext(ctx, endpoint, nil)
	if err != nil {
		return fmt.Errorf("连接 Camoufox BiDi: %w", err)
	}
	worker.connection = connection
	worker.client = newBiDiClient(connection, process)
	worker.client.rhythm = worker.rhythm
	worker.client.pointerStyle = worker.profile.Pointer
	sessionCtx, cancel := context.WithTimeout(ctx, browserStartupTimeout)
	defer cancel()
	if _, err := worker.client.command(sessionCtx, "session.new", map[string]any{"capabilities": map[string]any{}}); err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return errBrowserStartupStalled
		}
		return err
	}
	if runtime.GOOS != "windows" && options.Headless {
		return worker.placeWindow(sessionCtx)
	}
	return nil
}

// placeWindow 移动主窗口，使页面内容区的屏幕坐标与 Windows 版一致
func (worker *Worker) placeWindow(ctx context.Context) error {
	result, err := worker.client.command(ctx, "browser.getClientWindows", map[string]any{})
	if err != nil {
		return err
	}
	window := result["clientWindows"].([]any)[0].(map[string]any)
	_, err = worker.client.command(ctx, "browser.setClientWindowState", map[string]any{
		"clientWindow": window["clientWindow"], "state": "normal", "x": windowsWindowPosition, "y": windowsWindowPosition + windowsChromeHeight - hostChromeHeight,
	})
	return err
}

// stopRendering 经浏览器界面层关闭当前标签页的 renderLayers，标签页不再光栅化与合成，页面的可见状态、焦点、动画帧与定时器不变
func (worker *Worker) stopRendering(ctx context.Context) error {
	_, err := worker.chromeEvaluate(ctx, "gBrowser.selectedBrowser.renderLayers = false")
	return err
}

// interactiveFrameRate 是无头 Worker 的软件 vsync 频率，界面操作期间页面按此频率刷新，与官网页面在 60 Hz 显示器上相同
const interactiveFrameRate = 60

// idleFrameDivisor 是无头 Worker 空闲时的 vsync 分频，页面每秒刷新 1 次
const idleFrameDivisor = interactiveFrameRate

// idleRenderingForDivisor 返回按 divisor 设置空闲 vsync 分频并停止全部标签页图层绘制的界面层脚本
func idleRenderingForDivisor(divisor int) string {
	return fmt.Sprintf(
		"Services.prefs.setIntPref('gfx.display.frame-rate-divisor', %d); for (const tab of gBrowser.tabs) { if (tab.linkedBrowser) tab.linkedBrowser.renderLayers = false; }",
		divisor,
	)
}

// idleRenderingExpr 按账户刷新率计算空闲 1 Hz 所需的 vsync 分频表达式
func (worker *Worker) idleRenderingExpr() string {
	divisor := max(interactiveFrameRate, worker.profile.FrameRate)
	return idleRenderingForDivisor(divisor)
}

// idleMinimizeDelay 为无头 Worker 最后一次界面操作后发出 memory-pressure 的空闲时长
const idleMinimizeDelay = 25 * time.Second

// readyMinimizeDelay 为无头 Worker 就绪后发出一次 memory-pressure 的延迟，回收浏览器启动与首次载入留下的渲染目标与 GC 垃圾
const readyMinimizeDelay = 2 * time.Second

// responseUnboostDelay 为流式响应结束后保持高刷新帧率的宽限时长，覆盖伴随 CountTokens、HaTS 与页面后台动画帧
var responseUnboostDelay = 3 * time.Second

// minimizeMemory 在没有进行中的界面操作时发出 memory-pressure heap-minimize，各进程回收 GC 堆与软件 WebRender 的渲染缓存；界面操作期间到期时记为待补发
func (worker *Worker) minimizeMemory() {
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

// boostFrames 在无头 Worker 的界面操作期间把 vsync 分频设为 1 并恢复选中标签页的图层绘制，页面从下一次 vsync 起按 interactiveFrameRate 刷新，可信指针事件像可见标签页一样派发；返回的函数结束本次操作，全部操作结束后恢复 idleFrameDivisor 并停止选中标签页的绘制
func (worker *Worker) boostFrames(ctx context.Context) (func(), error) {
	if !worker.options.Headless || worker.options.liveView {
		return func() {}, nil
	}
	worker.frameMu.Lock()
	defer worker.frameMu.Unlock()
	if worker.frameClosed {
		return func() {}, nil
	}
	if worker.frameBoosts == 0 {
		if _, err := worker.chromeEvaluate(ctx, "Services.prefs.setIntPref('gfx.display.frame-rate-divisor', 1); gBrowser.selectedBrowser.renderLayers = true"); err != nil {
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
			if _, err := worker.chromeEvaluate(restoreCtx, worker.idleRenderingExpr()); err != nil {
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

// browserWindowURL 是浏览器主窗口界面层文档的地址
const browserWindowURL = "chrome://browser/content/browser.xhtml"

// chromeContext 返回浏览器主窗口界面层的 BiDi context ID，首次查询后缓存在 Worker 上
func (worker *Worker) chromeContext(ctx context.Context) (string, error) {
	worker.mu.Lock()
	cached := worker.chromeCtxID
	worker.mu.Unlock()
	if cached != "" {
		return cached, nil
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

// chromeEvaluate 在浏览器主窗口的界面层执行表达式
func (worker *Worker) chromeEvaluate(ctx context.Context, expression string) (map[string]any, error) {
	contextID, err := worker.chromeContext(ctx)
	if err != nil {
		return nil, err
	}
	return worker.client.evaluate(ctx, contextID, expression)
}

// ensureChromeChannel 预先缓存浏览器主窗口 context 并订阅 script.message，避免在请求热路径触发跨进程会话订阅等待
func (worker *Worker) ensureChromeChannel(ctx context.Context) (string, error) {
	contextID, err := worker.chromeContext(ctx)
	if err != nil {
		return "", err
	}
	worker.mu.Lock()
	subscribed := worker.chromeSubscribed
	worker.mu.Unlock()
	if !subscribed {
		// 优先仅为浏览器主窗口订阅 script.message，若引擎限制 contexts 为内容页则退回全局订阅（BiDi 规范保证去重）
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

// selectTabExpression 选中 WebDriver BiDi context 为 %q 的标签页
const selectTabExpression = `(() => {
  const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
  gBrowser.selectedTab = gBrowser.getTabForBrowser(NavigableManager.getBrowsingContextById(%q).embedderElement);
})()`

// createTab 在后台新建标签页，返回其 context
func (worker *Worker) createTab(ctx context.Context) (string, error) {
	created, err := worker.client.command(ctx, "browsingContext.create", map[string]any{"type": "tab", "background": true})
	if err != nil {
		return "", fmt.Errorf("打开新标签页: %w", err)
	}
	contextID, _ := created["context"].(string)
	if contextID == "" {
		return "", errors.New("Camoufox BiDi 新标签页无效")
	}
	return contextID, nil
}

// lockInput 为前台操作取得 inputMu
func (worker *Worker) lockInput() {
	worker.inputWaiters.Add(1)
	worker.inputMu.Lock()
	worker.inputWaiters.Add(-1)
}

// lockInputWithin 为前台操作取得 inputMu，ctx 结束或等满 limit 时放弃等待并返回错误，此后取得的 inputMu 立即释放
func (worker *Worker) lockInputWithin(ctx context.Context, limit time.Duration) error {
	worker.inputWaiters.Add(1)
	locked := make(chan struct{})
	go func() {
		worker.inputMu.Lock()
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
	worker.inputWaiters.Add(-1)
	if err != nil {
		go func() {
			<-locked
			worker.inputMu.Unlock()
		}()
	}
	return err
}

// lockInputIdle 在没有前台操作等待时取得 inputMu，后台新开对话让界面运行先接收输入
func (worker *Worker) lockInputIdle() {
	for {
		worker.inputMu.Lock()
		if worker.inputWaiters.Load() == 0 {
			return
		}
		worker.inputMu.Unlock()
		runtime.Gosched()
	}
}

// selectTab 经浏览器界面层选中标签页并记为选中；调用方持有 inputMu
func (worker *Worker) selectTab(ctx context.Context, contextID string) error {
	if _, err := worker.chromeEvaluate(ctx, fmt.Sprintf(selectTabExpression, contextID)); err != nil {
		return fmt.Errorf("选中新标签页: %w", err)
	}
	worker.mu.Lock()
	worker.selected = contextID
	worker.mu.Unlock()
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
	worker.stopChromeStreamBridge()
	_ = worker.connection.Close()
	err := worker.process.Close()
	worker.connection, worker.client, worker.process = nil, nil, nil
	worker.chromeCtxID, worker.chromeSubscribed, worker.chromeBridgeReady, worker.chromeBridgeChID = "", false, false, ""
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
	for _, tab := range worker.chats {
		stopIdlePrepare(tab)
		stopExtraTabTimer(tab)
	}
	worker.syncReadyPages()
	connection := worker.connection
	process := worker.process
	worker.mu.Unlock()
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

// DriveAccessToken 返回当前页面冷启动时观察到的 Drive access token、取得时刻与是否被 401 拒绝
func (worker *Worker) DriveAccessToken() (string, time.Time, bool) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	return worker.driveToken, worker.driveTokenAt, worker.driveDenied
}

// Reload 在新标签页中按官网冷启动重新载入页面，载入成功后切换过去并关闭空闲旧标签页，有进行中请求的旧标签页在其请求结束后关闭；载入失败时关闭新标签页并保留原页面
func (worker *Worker) Reload(ctx context.Context) error {
	worker.mu.Lock()
	if worker.closed {
		worker.mu.Unlock()
		return errors.New("Camoufox runtime 已关闭")
	}
	options := worker.options
	worker.mu.Unlock()
	options.StartupProgress = nil
	worker.lockInput()
	defer worker.inputMu.Unlock()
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
		if worker.selected == contextID {
			worker.selected = ""
		}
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
	worker.chats = []*chatTab{{contextID: contextID, page: loaded.page, model: fullModelName(worker.options.Model)}}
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
		if worker.selected == id {
			worker.selected = ""
		}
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

// beginRequest 记下当前标签页中开始的一个受保护请求，返回该标签页与其中的 WAA 页面对象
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
	if closing && worker.selected == contextID {
		worker.selected = ""
	}
	worker.mu.Unlock()
	if closing {
		if err := worker.closeTab(contextID); err != nil {
			slog.Warn("关闭已替换的 Camoufox 标签页失败", "context", contextID, "error", err)
		}
	}
}

// closeTab 关闭标签页
func (worker *Worker) closeTab(contextID string) error {
	worker.mu.Lock()
	client := worker.client
	worker.mu.Unlock()
	if client == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := client.command(ctx, "browsingContext.close", map[string]any{"context": contextID}); err != nil {
		return fmt.Errorf("关闭标签页: %w", err)
	}
	return nil
}

// ProtocolHeaders 返回官网为 GenerateContent 构造的六个公共头
func (worker *Worker) ProtocolHeaders(ctx context.Context) (http.Header, error) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if worker.closed {
		return nil, errors.New("Camoufox runtime 已关闭")
	}
	return worker.state.Headers.Clone(), nil
}

// Proof 在一次页面调用中写入官网 prompt 并为 SHA-256 digest 生成 fresh WAA proof，页面值未同步时最多重试 5 秒
func (worker *Worker) Proof(ctx context.Context, digest string, prompt string) (string, error) {
	lockStarted := time.Now()
	worker.lockInput()
	defer worker.inputMu.Unlock()
	worker.mu.Lock()
	defer worker.mu.Unlock()
	locked := time.Now()
	prooftime.Observe(ctx, prooftime.Lock, locked.Sub(lockStarted))
	if worker.closed {
		return "", errors.New("Camoufox runtime 已关闭")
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

// retiring 是在后台关闭中的 Worker
var retiring sync.WaitGroup

// Retire 让 Worker 退出服务后立即返回，Close 的离开页面、等待上报、结束 session 与清理都在后台进行；同账户随后启动的 Worker 先启动浏览器，载入页面前等账户缓存释放；之后的 Close 直接返回
func (worker *Worker) Retire() {
	if worker == nil {
		return
	}
	worker.mu.Lock()
	if worker.closed {
		worker.mu.Unlock()
		return
	}
	worker.closed = true
	for _, tab := range worker.chats {
		stopIdlePrepare(tab)
		stopExtraTabTimer(tab)
	}
	worker.syncReadyPages()
	worker.mu.Unlock()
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

// shutdown 把各标签页导航到空白页，等页面卸载时的上报发出后结束 BiDi session、关闭浏览器并释放账户缓存；graceful 为 true（服务停机 Close）时经 browser.close 正常退出并回写精简持久状态，为 false（运行期故障重建 Retire）时按基线 3 秒上限快速退出不等待额外落盘
func (worker *Worker) shutdown(graceful bool) error {
	worker.mu.Lock()
	client := worker.client
	connection := worker.connection
	process := worker.process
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
	worker.stopFrameTimers()
	worker.stopChromeStreamBridge()
	exitedCleanly := false
	if client != nil && connection != nil {
		limit := 3 * time.Second
		if graceful {
			limit = 6 * time.Second
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), limit)
		for _, contextID := range contexts {
			_, _ = client.command(closeCtx, "browsingContext.navigate", map[string]any{"context": contextID, "url": "about:blank", "wait": "complete"})
		}
		if len(contexts) > 0 {
			_ = waitContext(closeCtx, pageUnloadDelay)
		}
		if graceful {
			// 通过 BiDi browser.close 正常关闭浏览器，促使 Firefox 落盘 SiteSecurityServiceState.bin 与 SQLite 站点存储
			graceCtx, cancelGrace := context.WithTimeout(closeCtx, 2500*time.Millisecond)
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

// parallel 同时执行各函数并合并它们的错误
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

// recordInteractionOrigins 将 origin 合并保存到 Worker 的交互权限列表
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

// grantInteractionPermissionsBodyJS 是为给定来源列表与运行期全部 Cookie 站点写入 storageAccessAPI 交互权限的主窗口脚本片段，由 grantInteractionPermissions 与 installCookiesChrome 共用
const grantInteractionPermissionsBodyJS = `
  const expire = Date.now() + Services.prefs.getIntPref("privacy.userInteraction.expiration", 3888000) * 1000;
  const seen = new Set();
  const grant = origin => {
    if (!origin) return;
    let principal;
    try {
      principal = Services.scriptSecurityManager.createContentPrincipalFromOrigin(origin);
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

// grantInteractionPermissions 为已恢复及运行期当前持有的全部 Cookie 站点按 baseDomain 写入真实 Firefox 的 storageAccessAPI 用户交互权限，有效期沿用 privacy.userInteraction.expiration
func (worker *Worker) grantInteractionPermissions(ctx context.Context, origins []string) error {
	if len(origins) == 0 {
		origins = []string{aiStudioOrigin}
	}
	encoded, err := json.Marshal(origins)
	if err != nil {
		return err
	}
	expression := "(() => {" + fmt.Sprintf(grantInteractionPermissionsBodyJS, encoded) + "\n})()"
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

// installCookiesChrome 在浏览器主窗口一次 XPCOM 调用中按 storage state 顺序批量写入 Cookie 并写入对应站点的 storageAccessAPI 交互权限，不触发 WebDriver BiDi storage/network 模块加载
func (worker *Worker) installCookiesChrome(ctx context.Context, cookies []storageCookie, origins []string) error {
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
	expression := fmt.Sprintf(`(() => {
  const cookies = %s;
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
    const originAttributes = {};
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
  }`+grantInteractionPermissionsBodyJS+`
  return JSON.stringify(skipped);
})()`, encodedCookies, encodedOrigins)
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
func (worker *Worker) applyCookies(ctx context.Context, client *bidiClient, useChrome bool, cookies []storageCookie) error {
	origins := cookieInteractionOrigins(cookies)
	worker.recordInteractionOrigins(origins)
	if useChrome {
		return worker.installCookiesChrome(ctx, cookies, origins)
	}
	if err := client.installCookies(ctx, cookies); err != nil {
		return err
	}
	return worker.grantInteractionPermissions(ctx, origins)
}

// restoreCookies 按 storage state 的顺序写入 Cookie，记下各 Cookie 的序号并写入对应站点的 Firefox 交互权限
func (worker *Worker) restoreCookies(ctx context.Context, cookies []storageCookie) error {
	worker.cookieOrder = make(map[cookieKey]int, len(cookies))
	for index, cookie := range cookies {
		worker.cookieOrder[cookie.key()] = index
	}
	return worker.applyCookies(ctx, worker.client, chromeSystemAccess(worker.options), cookies)
}

func (worker *Worker) bootstrap(ctx context.Context, options Options, storage storageState) error {
	client := worker.client
	tree, err := client.command(ctx, "browsingContext.getTree", map[string]any{"maxDepth": 0})
	if err != nil {
		return err
	}
	contexts, _ := tree["contexts"].([]any)
	if len(contexts) == 0 {
		return errors.New("Camoufox BiDi 未返回初始 tab")
	}
	root, _ := contexts[0].(map[string]any)
	contextID, _ := root["context"].(string)
	if contextID == "" {
		return errors.New("Camoufox BiDi 初始 tab 无效")
	}
	worker.contextID = contextID
	if err := parallel(
		func() error { return client.installLocalStorage(ctx, contextID, storage.Origins) },
		func() error { return worker.restoreCookies(ctx, storage.Cookies) },
	); err != nil {
		return err
	}
	loaded, err := worker.openPage(ctx, options, contextID, true)
	if err != nil {
		return err
	}
	worker.page, worker.state, worker.pageCatalog = loaded.page, loaded.state, loaded.catalog
	worker.driveToken, worker.driveTokenAt, worker.driveDenied = loaded.driveToken, loaded.driveTokenAt, loaded.driveDenied
	worker.chats, worker.selected = []*chatTab{{contextID: contextID, page: loaded.page, model: fullModelName(options.Model)}}, contextID
	worker.syncReadyPages()
	return nil
}

// syncReadyPages 按当前未重置的界面对话标签页数更新 readyPages，调用方持有 mu
func (worker *Worker) syncReadyPages() {
	if worker.closed {
		worker.readyPages.Store(0)
		return
	}
	ready := 0
	for _, tab := range worker.chats {
		if !tab.resetting {
			ready++
		}
	}
	worker.readyPages.Store(int32(ready))
}

// ReadyPages 返回当前可立即接收请求的界面对话标签页数
func (worker *Worker) ReadyPages() int {
	return int(worker.readyPages.Load())
}

// loadedPage 是一次官网页面载入取得的 WAA 页面对象、页面状态与目录 RPC 响应
type loadedPage struct {
	page         pageHandle
	state        State
	catalog      PageCatalog
	driveToken   string
	driveTokenAt time.Time
	driveDenied  bool
}

// openPage 在 contextID 标签页中按官网冷启动载入新对话页：preload 在官网 WAA service 首次取请求头时交出该实例，页面载入期间记下目录 RPC 响应与第一个带 x-aistudio-visit-id 的 MakerSuite 请求的公共头，等官方 WAA 程序的图片请求结束或到达上限后返回页面对象；holdsInput 表示调用方已持有 inputMu 且目标标签页处于选中状态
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
	useChromeBridge := chromeSystemAccess(options)
	var catalogCollector, preloadScript, networkSubscription string
	var bridgeLoadActive, released bool
	// release 移除载入期间登记的主窗口桥监听（或 BiDi 响应收集器与 network 事件订阅）以及 preload，原请求超时或取消后仍以独立期限执行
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
		if catalogCollector != "" {
			removals = append(removals, func() error {
				if _, err := client.command(releaseCtx, "network.removeDataCollector", map[string]any{"collector": catalogCollector}); err != nil {
					return fmt.Errorf("移除页面目录响应收集: %w", err)
				}
				return nil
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
		if networkSubscription != "" {
			removals = append(removals, func() error {
				_, err := client.command(releaseCtx, "session.unsubscribe", map[string]any{"subscriptions": []string{networkSubscription}})
				return err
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
			if useChromeBridge {
				return nil
			}
			subscription, err := client.command(ctx, "session.subscribe", map[string]any{
				"events":   []string{"network.beforeRequestSent", "network.responseCompleted", "network.fetchError"},
				"contexts": []string{contextID},
			})
			if err != nil {
				return err
			}
			networkSubscription, _ = subscription["subscription"].(string)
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
	}
	if useChromeBridge {
		setupTasks = append(setupTasks, func() error {
			if err := worker.ensureChromeStreamBridge(ctx); err != nil {
				return err
			}
			if _, err := worker.chromeCallFunction(ctx, chromeBridgeStartLoadFunction, contextID); err != nil {
				return fmt.Errorf("开启页面载入桥监听: %w", err)
			}
			bridgeLoadActive = true
			return nil
		})
	} else {
		setupTasks = append(setupTasks, func() error {
			collector, err := client.command(ctx, "network.addDataCollector", map[string]any{
				"dataTypes":          []string{"response"},
				"maxEncodedDataSize": collectedBodyLimit,
				"contexts":           []string{contextID},
			})
			if err != nil {
				return fmt.Errorf("安装页面目录响应收集: %w", err)
			}
			catalogCollector, _ = collector["collector"].(string)
			return nil
		})
	}
	if err := parallel(setupTasks...); err != nil {
		return loadedPage{}, err
	}
	options.reportStartup(StartupLoadingAIStudio)
	pagePath := "/prompts/new_chat"
	if options.AuthUser > 0 {
		pagePath = fmt.Sprintf("/u/%d/prompts/new_chat", options.AuthUser)
	}
	target := aiStudioOrigin + pagePath + "?model=" + url.QueryEscape(options.Model) + "&temporary=true"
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
	catalog, err := client.pageCatalog(ctx, contextID, catalogCollector, 30*time.Second)
	if err != nil {
		return loadedPage{}, err
	}
	if tsdtv, evalErr := client.evaluateString(ctx, contextID, pageTSDtVExpression); evalErr == nil {
		catalog.BuildAgency = BuildAgencyFromTSDtV(tsdtv)
		catalog.InteractionModels, catalog.InteractionBackground = InteractionModelsFromTSDtV(tsdtv)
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
	driveToken, driveTokenAt, driveDenied := client.pageAccessToken(ctx, contextID, catalogCollector)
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
			worker.inputMu.Unlock()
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
	return loadedPage{page: page, catalog: catalog, driveToken: driveToken, driveTokenAt: driveTokenAt, driveDenied: driveDenied, state: State{
		PID:         worker.process.command.Process.Pid,
		PageURL:     pageURL,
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
