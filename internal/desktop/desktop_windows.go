//go:build desktop && windows

package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/Mag1cFall/AIStudio2API/internal/i18n"
	"github.com/wailsapp/wails/v3/pkg/updater"
	"github.com/wailsapp/wails/v3/pkg/w32"
	"golang.org/x/sys/windows"
)

const (
	mainWindowClass   = "WailsWebviewWindow"
	watcherClassName  = "AIStudio2APITrayWatcher"
	trayIconID        = 1
	wmTrayCallback    = w32.WM_USER + 1
	wmInvoke          = w32.WM_APP + 1
	wmWakeInstance    = w32.WM_APP + 2
	wmQueryEndSession = 0x0011
	wmEndSession      = 0x0016
	wmSettingChange   = 0x001A
	notifyVersion4    = 4
	nimSetVersion     = 4
	iconSmall         = 0
	iconBig           = 1
	mfByCommand       = 0x00000000
	mfEnabled         = 0x00000000
	mfGrayed          = 0x00000001
	defaultWinWidth   = 1280
	defaultWinHeight  = 820
	minWinWidth       = 800
	minWinHeight      = 560
	wsExAppWindow     = 0x00040000
	wsExControlParent = 0x00010000
)

// defaultBrowserArgs 为 WebView2 默认附加命令行参数，限制本地磁盘缓存上限
var defaultBrowserArgs = []string{"--disk-cache-size=33554432"}

var (
	user32Win             = windows.NewLazySystemDLL("user32.dll")
	procFindWindowExW     = user32Win.NewProc("FindWindowExW")
	procEnableMenuItem    = user32Win.NewProc("EnableMenuItem")
	procIsZoomed          = user32Win.NewProc("IsZoomed")
	procIsIconic          = user32Win.NewProc("IsIconic")
	currentWindowsDesktop atomic.Pointer[App]
	registerMainOnce      sync.Once
	registerUIOnce        sync.Once
	registerWatcherOnce   sync.Once
	msgTaskbarCreated     uint32
)

// nonClientRegion 为管理页面上报的标题栏及窗口按钮物理像素区域
type nonClientRegion struct {
	Kind   string `json:"kind"`
	Left   int    `json:"left"`
	Top    int    `json:"top"`
	Right  int    `json:"right"`
	Bottom int    `json:"bottom"`
}

// App 承载 Windows 原生桌面窗口、系统托盘、自绘托盘菜单与单实例协调
type App struct {
	webview      bool
	installing   bool
	open         bool
	webviewDir   string
	stop         func(urgent bool)
	cleanupOnce  sync.Once
	stopOnce     sync.Once
	mutex        windows.Handle
	siClass      string
	siTitle      string
	uiThreadID   uint32
	uiHwnd       w32.HWND
	watcherHwnd  w32.HWND
	uiReady      chan struct{}
	appIconBig   w32.HICON
	appIconSmall w32.HICON
	trayIconH    w32.HICON
	window       *winWindow

	dispatchMu sync.Mutex
	dispatchQ  []func()

	mu      sync.Mutex
	origin  string
	url     string
	target  string
	loaded  bool
	busy    bool
	closing bool
	bounds  w32.RECT
	maxed   bool
	locale  string
	theme   string
	exiting bool

	updaterMu   sync.Mutex
	updaterInst *updater.Updater
	updaterInit bool
}

// winWindow 为主窗口及其合成托管的 WebView2 状态，仅在主 GUI 线程上操作
type winWindow struct {
	app            *App
	hwnd           w32.HWND
	wv             *webview2Host
	bottomPad      int32
	cursor         w32.HCURSOR
	regions        []nonClientRegion
	activeNCButton uintptr
	activeNCHover  bool
}

// New 初始化 Windows 桌面壳：启用每显示器 DPI 感知并获取单实例锁，已有实例运行时唤醒对方并退出
func New(show, _ bool, webviewDir string, stop func(urgent bool)) *App {
	_ = w32.SetProcessDpiAwarenessContext(^uintptr(3))
	id := "wails-app-" + singleInstanceID
	siClass := id + "-sic"
	siTitle := id + "-siw"
	mutexName := id + "-sim"

	mutex, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(mutexName))
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if mutex != 0 {
			_ = windows.CloseHandle(mutex)
		}
		wakeExistingInstance(siClass, siTitle)
		os.Exit(0)
	}

	shell := &App{
		webview:    webview2Available(),
		open:       show,
		webviewDir: webviewDir,
		stop:       stop,
		mutex:      mutex,
		siClass:    siClass,
		siTitle:    siTitle,
		uiReady:    make(chan struct{}),
		locale:     i18n.Console,
	}
	if _, ok := trayLabels[shell.locale]; !ok {
		shell.locale = "en"
	}
	if !shell.webview && show {
		shell.installing = true
	} else if !shell.webview {
		slog.Warn("没有找到 WebView2 运行时，管理页面在默认浏览器中打开")
	}
	currentWindowsDesktop.Store(shell)
	return shell
}

func wakeExistingInstance(className, title string) {
	classPtr := windows.StringToUTF16Ptr(className)
	titlePtr := windows.StringToUTF16Ptr(title)
	for range 40 {
		hwnd, _, _ := procFindWindowExW.Call(w32.HWND_MESSAGE, 0, uintptr(unsafe.Pointer(classPtr)), uintptr(unsafe.Pointer(titlePtr)))
		if hwnd != 0 {
			w32.PostMessage(w32.HWND(hwnd), wmWakeInstance, 0, 0)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Run 在锁定的 Win32 STA 线程上运行托盘、窗口与消息循环，直到用户退出或 ctx 取消
func (s *App) Run(ctx context.Context, start func() (string, error)) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if oleInitialize() {
		defer oleUninitialize()
	}
	s.uiThreadID = windows.GetCurrentThreadId()
	s.loadIcons()
	s.createMessageWindows()
	s.addTrayIcon()
	close(s.uiReady)

	if s.webview && s.open {
		s.createWindowOnUI()
	}
	if s.installing {
		go s.installRuntime()
	}

	go func() {
		pageURL, err := start()
		if err != nil {
			if ctx.Err() == nil {
				messageBox(i18n.Translate(i18n.Console, err.Error()), windows.MB_OK|windows.MB_ICONERROR|windows.MB_SYSTEMMODAL)
			}
			s.quit()
			return
		}
		s.navigate(pageURL)
	}()

	stopWatch := context.AfterFunc(ctx, s.quit)
	defer stopWatch()

	var msg w32.MSG
	for {
		ret := w32.GetMessage(&msg, 0, 0, 0)
		if ret <= 0 {
			break
		}
		w32.TranslateMessage(&msg)
		w32.DispatchMessage(&msg)
	}

	s.shutdownNow(false)
	return nil
}

// shutdownNow 同步执行服务停机（落盘账本与本地库）并释放窗口与托盘，保证正常退出与系统关机/注销只执行一次
// urgent 为 true 时对应系统关机/注销（WM_ENDSESSION），走短时限停机并优先关闭三个本地库
func (s *App) shutdownNow(urgent bool) {
	s.mu.Lock()
	s.exiting = true
	s.mu.Unlock()
	s.stopOnce.Do(func() {
		if s.stop != nil {
			s.stop(urgent)
		}
	})
	s.cleanupOnce.Do(s.cleanupOnUI)
}

func (s *App) loadIcons() {
	if icon, err := w32.CreateLargeHIconFromImage(appIcon); err == nil {
		s.appIconBig = icon
	}
	if icon, err := w32.CreateSmallHIconFromImage(appIcon); err == nil {
		s.appIconSmall = icon
	}
	if s.appIconBig == 0 {
		s.appIconBig = w32.LoadIconWithResourceID(w32.GetModuleHandle(""), 3)
	}
	if s.appIconSmall == 0 {
		s.appIconSmall = s.appIconBig
	}
	if icon, err := w32.CreateSmallHIconFromImage(trayIcon); err == nil {
		s.trayIconH = icon
	} else {
		s.trayIconH = s.appIconSmall
	}
}

func (s *App) createMessageWindows() {
	inst := w32.GetModuleHandle("")
	registerUIOnce.Do(func() {
		msgTaskbarCreated = w32.RegisterWindowMessage(w32.MustStringToUTF16Ptr("TaskbarCreated"))
		class := w32.WNDCLASSEX{
			WndProc:   syscall.NewCallback(uiWndProc),
			Instance:  inst,
			ClassName: w32.MustStringToUTF16Ptr(s.siClass),
		}
		class.Size = uint32(unsafe.Sizeof(class))
		w32.RegisterClassEx(&class)
	})
	s.uiHwnd = w32.CreateWindowEx(
		0,
		w32.MustStringToUTF16Ptr(s.siClass),
		w32.MustStringToUTF16Ptr(s.siTitle),
		0, 0, 0, 0, 0,
		w32.HWND_MESSAGE, 0, inst, nil,
	)

	registerWatcherOnce.Do(func() {
		class := w32.WNDCLASSEX{
			WndProc:   syscall.NewCallback(watcherWndProc),
			Instance:  inst,
			ClassName: w32.MustStringToUTF16Ptr(watcherClassName),
		}
		class.Size = uint32(unsafe.Sizeof(class))
		w32.RegisterClassEx(&class)
	})
	s.watcherHwnd = w32.CreateWindowEx(
		w32.WS_EX_TOOLWINDOW,
		w32.MustStringToUTF16Ptr(watcherClassName),
		w32.MustStringToUTF16Ptr(""),
		w32.WS_POPUP, 0, 0, 0, 0,
		0, 0, inst, nil,
	)
}

func (s *App) addTrayIcon() {
	if s.uiHwnd == 0 {
		return
	}
	var nid w32.NOTIFYICONDATA
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = s.uiHwnd
	nid.UID = trayIconID
	nid.UFlags = w32.NIF_MESSAGE | w32.NIF_ICON | w32.NIF_TIP
	nid.UCallbackMessage = wmTrayCallback
	nid.HIcon = s.trayIconH
	copy(nid.SzTip[:len(nid.SzTip)-1], windows.StringToUTF16("AIStudio2API"))
	if w32.ShellNotifyIcon(w32.NIM_ADD, &nid) {
		nid.UVersion = notifyVersion4
		w32.ShellNotifyIcon(nimSetVersion, &nid)
	}
}

func (s *App) removeTrayIcon() {
	if s.uiHwnd == 0 {
		return
	}
	var nid w32.NOTIFYICONDATA
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = s.uiHwnd
	nid.UID = trayIconID
	w32.ShellNotifyIcon(w32.NIM_DELETE, &nid)
}

func (s *App) cleanupOnUI() {
	if activeMenu != nil {
		w32.DestroyWindow(activeMenu.hwnd)
	}
	if s.window != nil {
		w := s.window
		s.window = nil
		w.closeWebView()
		if w.hwnd != 0 {
			w32.DestroyWindow(w.hwnd)
		}
	}
	s.removeTrayIcon()
	if s.watcherHwnd != 0 {
		w32.DestroyWindow(s.watcherHwnd)
		s.watcherHwnd = 0
	}
	if s.uiHwnd != 0 {
		w32.DestroyWindow(s.uiHwnd)
		s.uiHwnd = 0
	}
	if s.mutex != 0 {
		_ = windows.CloseHandle(s.mutex)
		s.mutex = 0
	}
}

func (s *App) dispatch(fn func()) {
	<-s.uiReady
	s.dispatchMu.Lock()
	s.dispatchQ = append(s.dispatchQ, fn)
	s.dispatchMu.Unlock()
	if s.uiHwnd != 0 {
		w32.PostMessage(s.uiHwnd, wmInvoke, 0, 0)
	}
}

func (s *App) dispatchSync(fn func()) {
	<-s.uiReady
	if windows.GetCurrentThreadId() == s.uiThreadID {
		fn()
		return
	}
	done := make(chan struct{})
	s.dispatch(func() {
		defer close(done)
		fn()
	})
	<-done
}

func (s *App) drainDispatch() {
	for {
		s.dispatchMu.Lock()
		if len(s.dispatchQ) == 0 {
			s.dispatchMu.Unlock()
			return
		}
		batch := s.dispatchQ
		s.dispatchQ = nil
		s.dispatchMu.Unlock()
		for _, fn := range batch {
			fn()
		}
	}
}

func (s *App) quit() {
	s.mu.Lock()
	if s.exiting {
		s.mu.Unlock()
		return
	}
	s.exiting = true
	s.mu.Unlock()
	s.dispatch(func() {
		w32.PostQuitMessage(0)
	})
}

func (s *App) show() {
	s.mu.Lock()
	webview := s.webview
	s.mu.Unlock()
	if !webview {
		s.openPage()
		return
	}
	s.dispatch(s.showOnUI)
}

func (s *App) showOnUI() {
	s.mu.Lock()
	webview := s.webview
	s.closing = false
	s.mu.Unlock()
	if !webview {
		go s.openPage()
		return
	}
	w := s.createWindowOnUI()
	if w == nil || w.hwnd == 0 {
		return
	}
	if isIconic(w.hwnd) {
		w32.ShowWindow(w.hwnd, w32.SW_RESTORE)
	} else if !w32.IsWindowVisible(w.hwnd) {
		s.mu.Lock()
		maxed := s.maxed
		s.mu.Unlock()
		if maxed {
			w32.ShowWindow(w.hwnd, w32.SW_SHOWMAXIMIZED)
		} else {
			w32.ShowWindow(w.hwnd, w32.SW_SHOW)
		}
	}
	w32.SetForegroundWindow(w.hwnd)
	if w.wv != nil {
		w.wv.setVisible(true)
		w.wv.moveFocus()
	}
}

func (s *App) createWindowOnUI() *winWindow {
	if s.window != nil && s.window.hwnd != 0 {
		return s.window
	}
	inst := w32.GetModuleHandle("")
	registerMainOnce.Do(func() {
		class := w32.WNDCLASSEX{
			Style:     w32.CS_HREDRAW | w32.CS_VREDRAW | w32.CS_DBLCLKS,
			WndProc:   syscall.NewCallback(mainWndProc),
			Instance:  inst,
			Icon:      s.appIconBig,
			IconSm:    s.appIconSmall,
			Cursor:    w32.LoadCursorWithResourceID(0, w32.IDC_ARROW),
			ClassName: w32.MustStringToUTF16Ptr(mainWindowClass),
		}
		class.Size = uint32(unsafe.Sizeof(class))
		w32.RegisterClassEx(&class)
	})

	s.mu.Lock()
	target, bounds, maxed, theme := s.target, s.bounds, s.maxed, s.theme
	s.mu.Unlock()

	x, y, width, height := initialWindowRect(bounds)
	w := &winWindow{app: s, bottomPad: 1}
	s.window = w

	hwnd := w32.CreateWindowEx(
		wsExControlParent|wsExAppWindow,
		w32.MustStringToUTF16Ptr(mainWindowClass),
		w32.MustStringToUTF16Ptr("AIStudio2API"),
		w32.WS_OVERLAPPEDWINDOW,
		x, y, width, height,
		0, 0, inst, nil,
	)
	if hwnd == 0 {
		s.window = nil
		slog.Error("桌面窗口错误", "error", "create main window failed")
		return nil
	}
	w.hwnd = hwnd
	if s.appIconBig != 0 {
		w32.SendMessage(hwnd, w32.WM_SETICON, iconBig, uintptr(s.appIconBig))
	}
	if s.appIconSmall != 0 {
		w32.SendMessage(hwnd, w32.WM_SETICON, iconSmall, uintptr(s.appIconSmall))
	}
	w.applyThemeFrame(theme)
	w32.SetWindowPos(hwnd, 0, 0, 0, 0, 0, w32.SWP_FRAMECHANGED|w32.SWP_NOMOVE|w32.SWP_NOSIZE|w32.SWP_NOZORDER|w32.SWP_NOACTIVATE)

	bg := argbColor(255, 13, 17, 23)
	if theme == "light" {
		bg = argbColor(255, 246, 248, 250)
	}
	wv := &webview2Host{
		hwnd:    hwnd,
		bgColor: bg,
		onReady: func() {
			w.syncBounds()
		},
		onMessage: func(message, source string) {
			w.handleWebMessage(message, source)
		},
		onCursor: func(cur w32.HCURSOR, sysID uint32) {
			if cur == 0 && sysID != 0 {
				cur = w32.LoadCursorWithResourceID(0, uint16(sysID))
			}
			if cur != 0 {
				w.cursor = cur
				w32.SetCursor(cur)
			}
		},
		onError: func(err error) {
			slog.Error("桌面窗口错误", "error", err)
		},
	}
	if target != "" {
		wv.pendingURL = target
	} else {
		wv.pendingHTM = splashPage
	}
	w.wv = wv
	if err := wv.start(s.webviewDir, defaultBrowserArgs); err != nil {
		slog.Error("桌面窗口错误", "error", err)
	}

	s.mu.Lock()
	s.loaded = target != ""
	s.mu.Unlock()

	if maxed {
		w32.ShowWindow(hwnd, w32.SW_SHOWMAXIMIZED)
	} else {
		w32.ShowWindow(hwnd, w32.SW_SHOW)
	}
	w32.SetForegroundWindow(hwnd)
	return w
}

func initialWindowRect(saved w32.RECT) (x, y, width, height int) {
	if saved.Right-saved.Left > 0 && saved.Bottom-saved.Top > 0 {
		return int(saved.Left), int(saved.Top), int(saved.Right - saved.Left), int(saved.Bottom - saved.Top)
	}
	monitor := w32.MonitorFromPoint(0, 0, w32.MONITOR_DEFAULTTOPRIMARY)
	var dpiX, dpiY w32.UINT = 96, 96
	if monitor != 0 {
		w32.GetDPIForMonitor(monitor, w32.MDT_EFFECTIVE_DPI, &dpiX, &dpiY)
	}
	if dpiX == 0 {
		dpiX = 96
	}
	width = w32.MulDiv(defaultWinWidth, int(dpiX), 96)
	height = w32.MulDiv(defaultWinHeight, int(dpiX), 96)
	var info w32.MONITORINFO
	info.CbSize = uint32(unsafe.Sizeof(info))
	if monitor != 0 && w32.GetMonitorInfo(monitor, &info) {
		workW := int(info.RcWork.Right - info.RcWork.Left)
		workH := int(info.RcWork.Bottom - info.RcWork.Top)
		width = min(width, workW)
		height = min(height, workH)
		x = int(info.RcWork.Left) + (workW-width)/2
		y = int(info.RcWork.Top) + (workH-height)/2
		return x, y, width, height
	}
	return w32.CW_USEDEFAULT, w32.CW_USEDEFAULT, width, height
}

func (s *App) navigate(pageURL string) {
	address, _ := url.Parse(pageURL)
	origin := address.Scheme + "://" + address.Host
	target := origin + pageAddress(address)
	s.mu.Lock()
	s.origin, s.url, s.target = origin, pageURL, target
	loaded := s.loaded
	browse := !s.webview && !s.installing && s.open
	hiddenStart := !s.open
	s.mu.Unlock()
	if browse {
		s.openPage()
	}
	if loaded {
		s.dispatch(func() {
			if s.window != nil && s.window.wv != nil {
				s.window.wv.navigate(target)
			}
		})
	}
	if hiddenStart {
		s.scheduleTrimMemory()
	}
}

func (s *App) splashLoaded() {
	s.mu.Lock()
	first, target := !s.loaded, s.target
	s.loaded = true
	s.mu.Unlock()
	if first && target != "" && s.window != nil && s.window.wv != nil {
		s.window.wv.navigate(target)
	}
}

func (s *App) installRuntime() {
	installed := installWebView2()
	s.mu.Lock()
	s.webview, s.installing = installed, false
	s.mu.Unlock()
	if installed {
		s.show()
		return
	}
	slog.Warn("没有找到 WebView2 运行时，管理页面在默认浏览器中打开")
	s.openPage()
}

func (s *App) setBusy(busy bool) {
	s.mu.Lock()
	s.busy = busy
	release := !busy && s.closing
	s.mu.Unlock()
	if release {
		s.dispatch(func() {
			if s.window != nil && s.window.hwnd != 0 {
				w32.PostMessage(s.window.hwnd, w32.WM_CLOSE, 0, 0)
			}
		})
	}
}

func (s *App) setRoute(route string) {
	address, err := url.Parse(route)
	if err != nil || !strings.HasPrefix(address.Path, "/") {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.target = s.origin + pageAddress(address)
}

func (s *App) setLocale(locale string) {
	if _, ok := trayLabels[locale]; !ok {
		return
	}
	s.mu.Lock()
	s.locale = locale
	s.mu.Unlock()
}

func (s *App) labels() [4]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return trayLabels[s.locale]
}

func (s *App) toggleAutostart() {
	enabled, err := s.autostartEnabled()
	if err == nil {
		err = s.setAutostart(!enabled)
	}
	if err != nil {
		slog.Warn("开机自启动设置失败", "error", err)
		messageBox(err.Error(), windows.MB_OK|windows.MB_ICONERROR|windows.MB_SYSTEMMODAL)
	}
}

// openBrowserURL 在系统默认浏览器中打开指定地址
func openBrowserURL(target string) error {
	return w32.ShellExecute(0, "open", target, "", "", w32.SW_SHOWNORMAL)
}

func (s *App) openPage() {
	s.mu.Lock()
	pageURL := s.url
	s.mu.Unlock()
	if pageURL == "" {
		return
	}
	if err := openBrowserURL(pageURL); err != nil {
		slog.Warn("管理页面打开失败", "error", err)
	}
}

func (s *App) openExternal(link string) {
	address, err := url.Parse(link)
	if err != nil || (address.Scheme != "http" && address.Scheme != "https") {
		return
	}
	if err := openBrowserURL(address.String()); err != nil {
		slog.Warn("链接打开失败", "error", err)
	}
}

// PickPath 以系统文件夹对话框选择账户目录，以当前主窗口为所有者；用户取消时返回空串
func (s *App) PickPath(start string) (string, error) {
	var (
		picked string
		err    error
	)
	s.dispatchSync(func() {
		var owner w32.HWND
		if s.window != nil {
			owner = s.window.hwnd
		}
		picked, err = pickFolderDialog(owner, start)
	})
	return picked, err
}

// scheduleTrimMemory 在无可见主窗口时回收 Go 堆内存并向系统归还空闲页，降低托盘常驻实际私有内存
func (s *App) scheduleTrimMemory() {
	go func() {
		trimMemoryOnce(s)
		time.Sleep(1500 * time.Millisecond)
		trimMemoryOnce(s)
	}()
}

func trimMemoryOnce(s *App) {
	var hasWindow bool
	s.dispatchSync(func() {
		hasWindow = s.window != nil && s.window.hwnd != 0
	})
	if hasWindow {
		return
	}
	debug.FreeOSMemory()
}

// 主窗口消息与非客户区实现

func (w *winWindow) closeWebView() {
	if w.wv != nil {
		w.wv.close()
		w.wv = nil
	}
}

func (w *winWindow) syncBounds() {
	if w.wv != nil {
		w.wv.resizeToClient(w.bottomPad)
	}
}

func (w *winWindow) applyThemeFrame(theme string) {
	dark := int32(0)
	if theme == "dark" || (theme == "" && w32.IsCurrentlyDarkMode()) {
		dark = 1
	}
	w32.DwmSetWindowAttribute(w.hwnd, w32.DwmwaUseImmersiveDarkMode, unsafe.Pointer(&dark), unsafe.Sizeof(dark))
	w.extendFrame()
}

func (w *winWindow) extendFrame() {
	// 顶部不扩展 DWM 帧，避免 Windows 11 贴靠布局浮层遮挡标题栏最大化按钮
	_ = w32.ExtendFrameIntoClientAreaWithMargins(w.hwnd, w32.MARGINS{
		CxLeftWidth:    1,
		CxRightWidth:   1,
		CyTopHeight:    0,
		CyBottomHeight: 1,
	})
}

func (w *winWindow) handleWebMessage(message, source string) {
	if message == "wails:drag" {
		w32.ReleaseCapture()
		w32.PostMessage(w.hwnd, w32.WM_NCLBUTTONDOWN, w32.HTCAPTION, 0)
		return
	}
	if payload, ok := strings.CutPrefix(message, "wails:non-client-region:"); ok {
		var msg struct {
			Regions []nonClientRegion `json:"regions"`
		}
		if err := json.Unmarshal([]byte(payload), &msg); err == nil {
			w.regions = slices.Clone(msg.Regions)
		}
		return
	}
	command, found := strings.CutPrefix(message, messagePrefix)
	if !found {
		return
	}
	if command == "splash" {
		w.app.splashLoaded()
		return
	}
	w.app.mu.Lock()
	page := w.app.origin
	w.app.mu.Unlock()
	if parsed, err := url.Parse(source); page != "" && (err != nil || parsed.Scheme+"://"+parsed.Host != page) {
		return
	}
	switch command {
	case "minimise":
		w32.ShowWindow(w.hwnd, w32.SW_MINIMIZE)
	case "toggle-maximise":
		if isZoomed(w.hwnd) {
			w32.ShowWindow(w.hwnd, w32.SW_RESTORE)
		} else {
			w32.ShowWindow(w.hwnd, w32.SW_MAXIMIZE)
		}
	case "close":
		w32.PostMessage(w.hwnd, w32.WM_CLOSE, 0, 0)
	default:
		if locale, ok := strings.CutPrefix(command, "locale:"); ok {
			w.app.setLocale(locale)
		} else if theme, ok := strings.CutPrefix(command, "theme:"); ok {
			w.app.mu.Lock()
			w.app.theme = theme
			w.app.mu.Unlock()
			w.applyThemeFrame(theme)
		} else if busy, ok := strings.CutPrefix(command, "busy:"); ok {
			w.app.setBusy(busy == "1")
		} else if route, ok := strings.CutPrefix(command, "route:"); ok && page != "" {
			w.app.setRoute(route)
		} else if link, ok := strings.CutPrefix(command, "open:"); ok && page != "" {
			go w.app.openExternal(link)
		}
	}
}

func (w *winWindow) hitTestNonClient(screenX, screenY int) (uintptr, bool) {
	for i := len(w.regions) - 1; i >= 0; i-- {
		r := w.regions[i]
		left, top := w32.ClientToScreen(w.hwnd, r.Left, r.Top)
		right, bottom := w32.ClientToScreen(w.hwnd, r.Right, r.Bottom)
		if screenX < left || screenX >= right || screenY < top || screenY >= bottom {
			continue
		}
		switch r.Kind {
		case "maximize":
			return w32.HTMAXBUTTON, true
		case "caption":
			return w32.HTCAPTION, true
		case "minimize":
			return w32.HTMINBUTTON, true
		case "close":
			return w32.HTCLOSE, true
		}
	}
	return 0, false
}

func (w *winWindow) hitTestResizeBorder(screenX, screenY int) (uintptr, bool) {
	if isZoomed(w.hwnd) {
		return 0, false
	}
	rect := w32.GetWindowRect(w.hwnd)
	width := int(rect.Right - rect.Left)
	height := int(rect.Bottom - rect.Top)
	if width <= 0 || height <= 0 {
		return 0, false
	}
	x := screenX - int(rect.Left)
	y := screenY - int(rect.Top)
	if x < 0 || y < 0 || x >= width || y >= height {
		return 0, false
	}
	dpi := windowDPI(w.hwnd)
	borderX := metricForDPI(w32.SM_CXSIZEFRAME, dpi) + metricForDPI(w32.SM_CXPADDEDBORDER, dpi)
	borderY := metricForDPI(w32.SM_CYSIZEFRAME, dpi) + metricForDPI(w32.SM_CXPADDEDBORDER, dpi)
	borderX = max(borderX, 4)
	borderY = max(borderY, 4)
	left, right := x < borderX, x >= width-borderX
	top, bottom := y < borderY, y >= height-borderY
	switch {
	case top && left:
		return w32.HTTOPLEFT, true
	case top && right:
		return w32.HTTOPRIGHT, true
	case bottom && left:
		return w32.HTBOTTOMLEFT, true
	case bottom && right:
		return w32.HTBOTTOMRIGHT, true
	case top:
		return w32.HTTOP, true
	case bottom:
		return w32.HTBOTTOM, true
	case left:
		return w32.HTLEFT, true
	case right:
		return w32.HTRIGHT, true
	default:
		return 0, false
	}
}

func (w *winWindow) showCaptionSystemMenu(screenX, screenY int) bool {
	menu := w32.GetSystemMenu(w.hwnd, false)
	if menu == 0 {
		return false
	}
	zoomed := isZoomed(w.hwnd)
	setMenuEnabled(menu, w32.SC_RESTORE, zoomed)
	setMenuEnabled(menu, w32.SC_MOVE, !zoomed)
	setMenuEnabled(menu, w32.SC_SIZE, !zoomed)
	setMenuEnabled(menu, w32.SC_MAXIMIZE, !zoomed)

	w32.SetForegroundWindow(w.hwnd)
	cmd := w32.TrackPopupMenuCommand(
		menu,
		w32.TPM_LEFTALIGN|w32.TPM_TOPALIGN|w32.TPM_RIGHTBUTTON,
		int32(screenX),
		int32(screenY),
		w.hwnd,
		nil,
	)
	w32.PostMessage(w.hwnd, w32.WM_NULL, 0, 0)
	if cmd != 0 {
		w32.SendMessage(w.hwnd, w32.WM_SYSCOMMAND, cmd, 0)
	}
	return true
}

func (w *winWindow) trackMouseLeave(nonClient bool) {
	flags := uint32(w32.TME_LEAVE)
	if nonClient {
		flags |= w32.TME_NONCLIENT
	}
	track := w32.TRACKMOUSEEVENT{
		CbSize:    uint32(unsafe.Sizeof(w32.TRACKMOUSEEVENT{})),
		DwFlags:   flags,
		HwndTrack: w.hwnd,
	}
	w32.TrackMouseEvent(&track)
}

func (w *winWindow) forwardMouse(msg uint32, wParam, lParam uintptr) bool {
	if w.wv == nil {
		return false
	}
	var kind uint32
	switch msg {
	case w32.WM_MOUSELEAVE:
		kind = 675
	case w32.WM_MOUSEMOVE:
		kind = 512
		w.trackMouseLeave(false)
	case w32.WM_LBUTTONDOWN:
		kind = 513
	case w32.WM_LBUTTONUP:
		kind = 514
	case w32.WM_LBUTTONDBLCLK:
		kind = 515
	case w32.WM_RBUTTONDOWN:
		kind = 516
	case w32.WM_RBUTTONUP:
		kind = 517
	case w32.WM_RBUTTONDBLCLK:
		kind = 518
	case w32.WM_MBUTTONDOWN:
		kind = 519
	case w32.WM_MBUTTONUP:
		kind = 520
	case w32.WM_MBUTTONDBLCLK:
		kind = 521
	case w32.WM_MOUSEWHEEL:
		kind = 522
	case w32.WM_XBUTTONDOWN:
		kind = 523
	case w32.WM_XBUTTONUP:
		kind = 524
	case w32.WM_XBUTTONDBLCLK:
		kind = 525
	case w32.WM_MOUSEHWHEEL:
		kind = 526
	default:
		return false
	}

	var clientX, clientY int
	switch msg {
	case w32.WM_MOUSELEAVE:
	case w32.WM_MOUSEWHEEL, w32.WM_MOUSEHWHEEL:
		var ok bool
		clientX, clientY, ok = w32.ScreenToClient(w.hwnd, int(w32.GET_X_LPARAM(lParam)), int(w32.GET_Y_LPARAM(lParam)))
		if !ok {
			return false
		}
	default:
		clientX, clientY = int(w32.GET_X_LPARAM(lParam)), int(w32.GET_Y_LPARAM(lParam))
	}

	if msg == w32.WM_MOUSEMOVE && w.activeNCButton != 0 && w32.GetCapture() == w.hwnd {
		if sx, sy, ok := w32.GetCursorPos(); ok {
			hit, hitOK := w.hitTestNonClient(sx, sy)
			if hitOK && hit == w.activeNCButton {
				w.activeNCHover = true
			} else {
				if w.activeNCHover {
					w.wv.sendMouseInput(675, 0, 0, 0, 0)
					w.activeNCHover = false
				}
				return true
			}
		}
	}

	var mouseData uint32
	switch msg {
	case w32.WM_MOUSEWHEEL, w32.WM_MOUSEHWHEEL:
		mouseData = uint32(int16(wParam >> 16))
	case w32.WM_XBUTTONDOWN, w32.WM_XBUTTONUP, w32.WM_XBUTTONDBLCLK:
		mouseData = uint32(wParam >> 16)
	}
	if !w.wv.sendMouseInput(kind, uint32(wParam)&0xffff, mouseData, int32(clientX), int32(clientY)) {
		return false
	}
	w.updateCapture(msg)
	return true
}

func (w *winWindow) updateCapture(msg uint32) {
	switch msg {
	case w32.WM_LBUTTONDOWN, w32.WM_NCLBUTTONDOWN, w32.WM_NCLBUTTONDBLCLK,
		w32.WM_RBUTTONDOWN, w32.WM_MBUTTONDOWN, w32.WM_XBUTTONDOWN:
		if w32.GetCapture() != w.hwnd {
			w32.SetCapture(w.hwnd)
		}
	case w32.WM_LBUTTONUP, w32.WM_NCLBUTTONUP,
		w32.WM_RBUTTONUP, w32.WM_MBUTTONUP, w32.WM_XBUTTONUP:
		if w32.GetCapture() == w.hwnd {
			w32.ReleaseCapture()
			w.activeNCButton = 0
			w.activeNCHover = false
		}
	}
}

func (w *winWindow) handleClose() {
	s := w.app
	maxed, minimised := isZoomed(w.hwnd), isIconic(w.hwnd)
	rect := w32.GetWindowRect(w.hwnd)
	s.mu.Lock()
	keep := s.busy
	if keep {
		s.closing = true
	} else {
		s.loaded, s.busy, s.closing, s.maxed = false, false, false, maxed
		if !maxed && !minimised && rect != nil {
			s.bounds = *rect
		}
	}
	s.mu.Unlock()
	if keep {
		w32.ShowWindow(w.hwnd, w32.SW_HIDE)
		if w.wv != nil {
			w.wv.setVisible(false)
		}
		return
	}
	s.window = nil
	w.closeWebView()
	w32.DestroyWindow(w.hwnd)
	s.scheduleTrimMemory()
}

func (w *winWindow) wndProc(hwnd w32.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case w32.WM_NCCALCSIZE:
		if wParam != 0 {
			rgrc := ptrFromRaw[w32.RECT](lParam)
			if isZoomed(hwnd) {
				monitor := w32.MonitorFromRect(rgrc, w32.MONITOR_DEFAULTTONEAREST)
				var info w32.MONITORINFO
				info.CbSize = uint32(unsafe.Sizeof(info))
				if monitor != 0 && w32.GetMonitorInfo(monitor, &info) {
					*rgrc = info.RcWork
				}
				w.bottomPad = 0
			} else {
				rgrc.Bottom += 1
				w.bottomPad = 1
			}
			return 0
		}
	case w32.WM_GETMINMAXINFO:
		mmi := ptrFromRaw[w32.MINMAXINFO](lParam)
		dpi := windowDPI(hwnd)
		mmi.PtMinTrackSize.X = int32(w32.MulDiv(minWinWidth, int(dpi), 96))
		mmi.PtMinTrackSize.Y = int32(w32.MulDiv(minWinHeight, int(dpi), 96))
		return 0
	case w32.WM_ERASEBKGND:
		dc := w32.HDC(wParam)
		rect := w32.GetClientRect(hwnd)
		if rect != nil {
			color := w32.RGB(13, 17, 23)
			w.app.mu.Lock()
			if w.app.theme == "light" {
				color = w32.RGB(246, 248, 250)
			}
			w.app.mu.Unlock()
			fill(dc, *rect, color)
		}
		return 1
	case w32.WM_NCHITTEST:
		if hit, handled := w32.DwmDefWindowProc(hwnd, msg, wParam, lParam); handled && hit != w32.HTCLIENT && hit != w32.HTNOWHERE {
			return hit
		}
		sx, sy := int(w32.GET_X_LPARAM(lParam)), int(w32.GET_Y_LPARAM(lParam))
		if hit, ok := w.hitTestResizeBorder(sx, sy); ok {
			return hit
		}
		if hit, ok := w.hitTestNonClient(sx, sy); ok {
			return hit
		}
		return w32.HTCLIENT
	case w32.WM_NCMOUSEMOVE:
		sx, sy := int(w32.GET_X_LPARAM(lParam)), int(w32.GET_Y_LPARAM(lParam))
		if hit, ok := w.hitTestNonClient(sx, sy); ok && hit == wParam {
			w.trackMouseLeave(true)
			if cx, cy, ok := w32.ScreenToClient(hwnd, sx, sy); ok && w.wv != nil {
				w.wv.sendMouseInput(512, 0, 0, int32(cx), int32(cy))
			}
			if res, handled := w32.DwmDefWindowProc(hwnd, msg, wParam, lParam); handled {
				return res
			}
		}
	case w32.WM_NCMOUSELEAVE:
		if w32.GetCapture() == hwnd && w.activeNCButton != 0 {
			return 0
		}
		if w.wv != nil {
			w.wv.sendMouseInput(675, 0, 0, 0, 0)
		}
	case w32.WM_NCLBUTTONDOWN, w32.WM_NCLBUTTONUP, w32.WM_NCLBUTTONDBLCLK:
		if wParam == w32.HTMINBUTTON || wParam == w32.HTMAXBUTTON || wParam == w32.HTCLOSE {
			sx, sy := int(w32.GET_X_LPARAM(lParam)), int(w32.GET_Y_LPARAM(lParam))
			if hit, ok := w.hitTestNonClient(sx, sy); ok && hit == wParam {
				if cx, cy, ok := w32.ScreenToClient(hwnd, sx, sy); ok && w.wv != nil {
					var kind, vkeys uint32
					switch msg {
					case w32.WM_NCLBUTTONDOWN:
						kind, vkeys = 513, 1
					case w32.WM_NCLBUTTONUP:
						kind, vkeys = 514, 0
					case w32.WM_NCLBUTTONDBLCLK:
						kind, vkeys = 515, 1
					}
					if w.wv.sendMouseInput(kind, vkeys, 0, int32(cx), int32(cy)) {
						if msg == w32.WM_NCLBUTTONDOWN || msg == w32.WM_NCLBUTTONDBLCLK {
							w.activeNCButton = wParam
							w.activeNCHover = true
						}
						w.updateCapture(msg)
						return 0
					}
				}
			}
		}
	case w32.WM_NCRBUTTONUP:
		if wParam == w32.HTCAPTION || wParam == w32.HTSYSMENU {
			sx, sy := int(w32.GET_X_LPARAM(lParam)), int(w32.GET_Y_LPARAM(lParam))
			if hit, ok := w.hitTestNonClient(sx, sy); ok && hit == w32.HTCAPTION {
				if w.showCaptionSystemMenu(sx, sy) {
					return 0
				}
			}
		}
	case w32.WM_MOUSEMOVE, w32.WM_MOUSELEAVE,
		w32.WM_LBUTTONDOWN, w32.WM_LBUTTONUP, w32.WM_LBUTTONDBLCLK,
		w32.WM_RBUTTONDOWN, w32.WM_RBUTTONUP, w32.WM_RBUTTONDBLCLK,
		w32.WM_MBUTTONDOWN, w32.WM_MBUTTONUP, w32.WM_MBUTTONDBLCLK,
		w32.WM_XBUTTONDOWN, w32.WM_XBUTTONUP, w32.WM_XBUTTONDBLCLK,
		w32.WM_MOUSEWHEEL, w32.WM_MOUSEHWHEEL:
		if w.forwardMouse(msg, wParam, lParam) {
			return 0
		}
	case w32.WM_SETCURSOR:
		if w.cursor != 0 && uint16(lParam&0xffff) == w32.HTCLIENT {
			w32.SetCursor(w.cursor)
			return 1
		}
	case w32.WM_SIZE:
		if wParam == w32.SIZE_MINIMIZED {
			if w.wv != nil {
				w.wv.setVisible(false)
			}
		} else {
			if w.wv != nil {
				w.wv.setVisible(true)
			}
			w.syncBounds()
		}
		return 0
	case w32.WM_MOVE, w32.WM_MOVING:
		if w.wv != nil {
			w.wv.notifyPositionChanged()
		}
	case w32.WM_WINDOWPOSCHANGED:
		if w.wv != nil {
			w.wv.notifyPositionChanged()
		}
	case w32.WM_ENTERSIZEMOVE:
		w32.SetFocus(hwnd)
	case w32.WM_ACTIVATE:
		state := wParam & 0xffff
		if state == w32.WA_ACTIVE || state == w32.WA_CLICKACTIVE {
			w.extendFrame()
			if w.wv != nil {
				w.wv.moveFocus()
			}
		}
	case w32.WM_SETFOCUS:
		if w.wv != nil {
			w.wv.moveFocus()
		}
	case w32.WM_DPICHANGED:
		suggested := ptrFromRaw[w32.RECT](lParam)
		if suggested != nil {
			w32.SetWindowPos(hwnd, 0, int(suggested.Left), int(suggested.Top), int(suggested.Right-suggested.Left), int(suggested.Bottom-suggested.Top), w32.SWP_NOZORDER|w32.SWP_NOACTIVATE)
			w.syncBounds()
		}
		return 0
	case wmSettingChange:
		w.app.mu.Lock()
		theme := w.app.theme
		w.app.mu.Unlock()
		if theme == "" {
			w.applyThemeFrame("")
		}
	case wmQueryEndSession:
		return 1
	case wmEndSession:
		if wParam != 0 {
			w.app.shutdownNow(true)
			w32.PostQuitMessage(0)
		}
		return 0
	case w32.WM_SYSCOMMAND:
		if wParam&0xfff0 == w32.SC_KEYMENU && !w32.IsWindowVisible(hwnd) {
			return 0
		}
	case w32.WM_CLOSE:
		w.handleClose()
		return 0
	case w32.WM_DESTROY:
		w.closeWebView()
		return 0
	}
	return w32.DefWindowProc(hwnd, msg, wParam, lParam)
}

func mainWndProc(hwnd w32.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	app := currentWindowsDesktop.Load()
	if app != nil && app.window != nil && (app.window.hwnd == hwnd || app.window.hwnd == 0) {
		if app.window.hwnd == 0 {
			app.window.hwnd = hwnd
		}
		return app.window.wndProc(hwnd, msg, wParam, lParam)
	}
	return w32.DefWindowProc(hwnd, msg, wParam, lParam)
}

func uiWndProc(hwnd w32.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	app := currentWindowsDesktop.Load()
	if app == nil {
		return w32.DefWindowProc(hwnd, msg, wParam, lParam)
	}
	switch msg {
	case wmInvoke:
		app.drainDispatch()
		return 0
	case wmWakeInstance, w32.WM_COPYDATA:
		app.showOnUI()
		return 0
	case wmTrayCallback:
		if res, handled := app.trayMessage(uintptr(hwnd), msg, wParam, lParam); handled {
			return res
		}
		if lParam&0xffff == w32.WM_LBUTTONDBLCLK {
			app.showOnUI()
		}
		return 0
	}
	return w32.DefWindowProc(hwnd, msg, wParam, lParam)
}

func watcherWndProc(hwnd w32.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	if msgTaskbarCreated != 0 && msg == msgTaskbarCreated {
		if app := currentWindowsDesktop.Load(); app != nil {
			app.addTrayIcon()
		}
		return 0
	}
	switch msg {
	case wmQueryEndSession:
		return 1
	case wmEndSession:
		if wParam != 0 {
			if app := currentWindowsDesktop.Load(); app != nil {
				app.shutdownNow(true)
				w32.PostQuitMessage(0)
			}
		}
		return 0
	}
	return w32.DefWindowProc(hwnd, msg, wParam, lParam)
}

func isZoomed(hwnd w32.HWND) bool {
	r, _, _ := procIsZoomed.Call(uintptr(hwnd))
	return r != 0
}

func isIconic(hwnd w32.HWND) bool {
	r, _, _ := procIsIconic.Call(uintptr(hwnd))
	return r != 0
}

func setMenuEnabled(menu w32.HMENU, cmd uintptr, enabled bool) {
	flag := uintptr(mfByCommand | mfGrayed)
	if enabled {
		flag = mfByCommand | mfEnabled
	}
	_, _, _ = procEnableMenuItem.Call(uintptr(menu), cmd, flag)
}

func windowDPI(hwnd w32.HWND) w32.UINT {
	if hwnd != 0 && w32.HasGetDpiForWindowFunc() {
		if dpi := w32.GetDpiForWindow(hwnd); dpi != 0 {
			return dpi
		}
	}
	return 96
}

func metricForDPI(index int, dpi w32.UINT) int {
	if dpi != 0 && w32.HasGetSystemMetricsForDpiFunc() {
		return w32.GetSystemMetricsForDpi(index, dpi)
	}
	return w32.GetSystemMetrics(index)
}

// 在线更新器适配（零反射直接驱动 wails/v3/pkg/updater）

type winUpdaterHost struct {
	app *App
}

func (winUpdaterHost) Emit(string, ...any) bool                     { return false }
func (winUpdaterHost) OnEvent(string, func(any)) func()             { return func() {} }
func (winUpdaterHost) OpenWindow(updater.WindowOptions) updater.WindowHandle { return nil }
func (h winUpdaterHost) Quit() {
	if h.app != nil {
		h.app.quit()
	}
}

func (s *App) ensureUpdater(version string) (*updater.Updater, error) {
	s.updaterMu.Lock()
	defer s.updaterMu.Unlock()
	if s.updaterInst == nil {
		s.updaterInst = updater.New(winUpdaterHost{app: s})
	}
	if !s.updaterInit {
		if err := s.updaterInst.Init(updater.Config{
			CurrentVersion: version,
			Providers:      []updater.Provider{slot},
			Window:         updater.WindowNone,
		}); err != nil {
			return nil, err
		}
		s.updaterInit = true
	}
	return s.updaterInst, nil
}

// Install 以 provider 检查、下载、校验并暂存新版本，version 为当前版本号
func Install(ctx context.Context, version string, provider updater.Provider) error {
	app := currentWindowsDesktop.Load()
	if app == nil {
		return errors.New("desktop shell not initialized")
	}
	slot.set(provider)
	up, err := app.ensureUpdater(version)
	if err != nil {
		return err
	}
	release, err := up.Check(ctx)
	if err != nil {
		return err
	}
	if release == nil {
		return errors.New("没有可安装的新版本")
	}
	return up.DownloadAndInstall(ctx)
}

// Restart 启动更新器辅助进程并退出桌面应用，辅助进程在当前进程结束后替换文件并启动新版本
func Restart() error {
	app := currentWindowsDesktop.Load()
	if app == nil {
		return errors.New("desktop shell not initialized")
	}
	app.updaterMu.Lock()
	up := app.updaterInst
	app.updaterMu.Unlock()
	if up == nil {
		return errors.New("updater not initialized")
	}
	return up.Restart(context.Background())
}
