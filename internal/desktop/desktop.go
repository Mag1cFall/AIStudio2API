//go:build desktop && !windows

package desktop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Mag1cFall/AIStudio2API/internal/i18n"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/updater"
)

// App 承载桌面应用的窗口、系统托盘与托盘菜单
//
// 除构造后只读的 app 外，其余运行期状态字段均由 mu 保护：
//   - trayed/tray/menu：无系统托盘时 trayed 为 false；tray 仅 macOS 使用，menu 仅 Linux 自绘菜单使用
//   - window/busy/closing：无主窗口时 window 为 nil；页面忙碌期间关闭窗口仅隐藏并置 closing，空闲后销毁
type App struct {
	app     *application.App
	trayed  bool
	tray    *application.SystemTray
	window  *application.WebviewWindow
	origin  string
	url     string
	target  string
	loaded  bool
	busy    bool
	closing bool
	bounds  application.Rect
	maxed   bool
	mu      sync.Mutex
	menu    *application.WebviewWindow
	locale  string
	theme   string
	dropSeq atomic.Uint64
}

// New 创建桌面应用与系统托盘；若已有实例运行，则唤醒已有窗口并退出当前进程
//
//   - show：为 true 时创建主窗口
//   - hideDock：为 true 时在 macOS 上以 Accessory 模式隐藏 Dock 图标
//   - webviewDir：仅 Windows 使用的 WebView2 用户数据目录
//   - stop：窗口与托盘关闭后、进程退出前的收尾回调
func New(show, hideDock bool, _ string, stop func(urgent bool)) *App {
	shell := &App{}
	policy := application.ActivationPolicyRegular
	if hideDock {
		policy = application.ActivationPolicyAccessory
	}
	postStop := func() {
		if stop != nil {
			stop(false)
		}
	}
	shell.app = application.New(application.Options{
		Name:        "AIStudio2API",
		Description: "AIStudio2API",
		Icon:        platformAppIcon(),
		Mac: application.MacOptions{
			ActivationPolicy: policy,
		},
		Linux: application.LinuxOptions{
			DisableQuitOnLastWindowClosed: true,
			ProgramName:                   "aistudio2api",
		},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID:               singleInstanceID,
			OnSecondInstanceLaunch: func(application.SecondInstanceData) { shell.show() },
		},
		RawMessageHandler: shell.handleMessage,
		PostShutdown:      postStop,
		ErrorHandler:      func(err error) { slog.Error("桌面窗口错误", "error", err) },
		WarningHandler:    func(message string) { slog.Warn("桌面窗口警告", "message", message) },
	})
	shell.startTray()
	if show || !shell.hasTray() {
		shell.createWindow()
	}
	shell.app.Event.OnApplicationEvent(events.Mac.ApplicationShouldHandleReopen, func(*application.ApplicationEvent) {
		shell.show()
	})
	return shell
}

func (s *App) hasTray() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trayed
}

// windowBackground 返回与管理页面画布同色的窗口背景：亮色主题为 #f6f8fa，其余为启动画面与深色主题的 #0d1117
func windowBackground(theme string) application.RGBA {
	if theme == "light" {
		return application.NewRGB(246, 248, 250)
	}
	return application.NewRGB(13, 17, 23)
}

// createWindow 返回主窗口，没有时以上次销毁前的位置、大小与最大化状态创建
func (s *App) createWindow() *application.WebviewWindow {
	s.mu.Lock()
	window, target, bounds, maxed, theme := s.window, s.target, s.bounds, s.maxed, s.theme
	s.mu.Unlock()
	if window != nil {
		return window
	}
	options := application.WebviewWindowOptions{
		Name:             "main",
		Title:            "AIStudio2API",
		Width:            1280,
		Height:           820,
		MinWidth:         800,
		MinHeight:        560,
		HTML:             splashPage,
		Frameless:        runtime.GOOS != "darwin",
		EnableFileDrop:   true,
		BackgroundColour: windowBackground(theme),
		Mac: application.MacWindow{
			TitleBar:                application.MacTitleBarHiddenInset,
			InvisibleTitleBarHeight: 40,
		},
		Linux: application.LinuxWindow{WebviewGpuPolicy: application.WebviewGpuPolicyNever},
	}
	if target != "" {
		options.HTML, options.URL = "", target
	}
	if bounds.Width > 0 {
		options.InitialPosition = application.WindowXY
		options.X, options.Y, options.Width, options.Height = bounds.X, bounds.Y, bounds.Width, bounds.Height
	}
	window = s.app.Window.NewWithOptions(options)
	if maxed {
		window.Maximise()
	}
	window.RegisterHook(events.Common.WindowClosing, func(event *application.WindowEvent) {
		if !s.hasTray() {
			go s.app.Quit()
			return
		}
		maxed, minimised, bounds := window.IsMaximised(), window.IsMinimised(), window.Bounds()
		s.mu.Lock()
		keep := s.window == window && s.busy
		if keep {
			s.closing = true
		} else if s.window == window {
			s.window, s.loaded, s.busy, s.closing, s.maxed = nil, false, false, false, maxed
			if !maxed && !minimised {
				s.bounds = bounds
			}
		}
		s.mu.Unlock()
		if keep {
			event.Cancel()
			window.Hide()
		}
	})
	s.mu.Lock()
	s.window, s.loaded = window, target != ""
	s.mu.Unlock()
	return window
}

// handleFileDrop 接收 Wails 运行时经原生 postMessage 转来的拖放文件路径与落点坐标，并在后台分块送回页面
func (s *App) handleFileDrop(window application.Window, payload string) {
	wv, ok := window.(*application.WebviewWindow)
	if !ok {
		return
	}
	var drop struct {
		X     int      `json:"x"`
		Y     int      `json:"y"`
		Files []string `json:"files"`
	}
	if err := json.Unmarshal([]byte(payload), &drop); err != nil || len(drop.Files) == 0 {
		return
	}
	go s.deliverDroppedFiles(wv, drop.X, drop.Y, drop.Files)
}

// deliverDroppedFiles 在 macOS 与 Linux 桌面版将用户拖入目标区域的本地文件分块转交给页面已有的 drop 处理，不暴露读取路径的 HTTP 接口
func (s *App) deliverDroppedFiles(window *application.WebviewWindow, x, y int, paths []string) {
	s.mu.Lock()
	active := s.window == window && s.loaded && s.origin != ""
	s.mu.Unlock()
	if !active {
		return
	}
	batch := s.dropSeq.Add(1)
	const chunkSize = 768 * 1024
	buf := make([]byte, chunkSize)
	began := false
	for _, filePath := range paths {
		info, err := os.Stat(filePath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		file, err := os.Open(filePath)
		if err != nil {
			slog.Warn("读取拖入文件失败", "path", filePath, "error", err)
			continue
		}
		if !began {
			window.ExecJS(fmt.Sprintf("window.__aistudioDropBegin?.(%d,%d,%d)", batch, x, y))
			began = true
		}
		name := filepath.Base(filePath)
		mimeType := mime.TypeByExtension(filepath.Ext(name))
		nameJSON, _ := json.Marshal(name)
		mimeJSON, _ := json.Marshal(mimeType)
		window.ExecJS(fmt.Sprintf("window.__aistudioDropFile?.(%d,%s,%s)", batch, nameJSON, mimeJSON))
		readErr := false
		for {
			n, rerr := file.Read(buf)
			if n > 0 {
				chunkJSON, _ := json.Marshal(base64.StdEncoding.EncodeToString(buf[:n]))
				window.ExecJS(fmt.Sprintf("window.__aistudioDropChunk?.(%d,%s)", batch, chunkJSON))
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				slog.Warn("读取拖入文件失败", "path", filePath, "error", rerr)
				readErr = true
				break
			}
		}
		_ = file.Close()
		if readErr {
			window.ExecJS(fmt.Sprintf("window.__aistudioDropAbort?.(%d)", batch))
			return
		}
	}
	if began {
		window.ExecJS(fmt.Sprintf("window.__aistudioDropEnd?.(%d)", batch))
	}
}

// setBusy 记录页面是否有进行中的工作或未保存的内容，窗口已关闭隐藏且页面空闲时销毁窗口与 WebView
func (s *App) setBusy(busy bool) {
	s.mu.Lock()
	s.busy = busy
	window, release := s.window, !busy && s.closing
	s.mu.Unlock()
	if release && window != nil {
		window.Close()
	}
}

// setRoute 记录管理页面当前的路由，重新创建窗口时打开它
func (s *App) setRoute(route string) {
	address, err := url.Parse(route)
	if err != nil || !strings.HasPrefix(address.Path, "/") {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.target = s.origin + pageAddress(address)
}

// Run 启动桌面事件循环，直到用户退出或 ctx 取消
//
// start 返回管理页面地址后替换启动画面，出错时以系统语言弹窗提示并退出
func (s *App) Run(ctx context.Context, start func() (string, error)) error {
	s.app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		go func() {
			pageURL, err := start()
			if err != nil {
				if ctx.Err() == nil {
					s.app.Dialog.Error().SetTitle("AIStudio2API").SetMessage(i18n.Translate(i18n.Console, err.Error())).Show()
				}
				s.app.Quit()
				return
			}
			s.navigate(pageURL)
		}()
	})
	stop := context.AfterFunc(ctx, s.app.Quit)
	defer stop()
	return s.app.Run()
}

// navigate 记录管理页面地址，启动画面已加载时让主窗口显示带桌面参数的管理页面
func (s *App) navigate(pageURL string) {
	address, _ := url.Parse(pageURL)
	origin := address.Scheme + "://" + address.Host
	target := origin + pageAddress(address)
	s.mu.Lock()
	s.origin, s.url, s.target = origin, pageURL, target
	window, loaded := s.window, s.loaded
	s.mu.Unlock()
	if window != nil && loaded {
		window.SetURL(target)
	}
}

// splashLoaded 记录启动画面已加载，管理页面地址已知时让主窗口显示管理页面
func (s *App) splashLoaded() {
	s.mu.Lock()
	first, target, window := !s.loaded, s.target, s.window
	s.loaded = true
	s.mu.Unlock()
	if first && target != "" && window != nil {
		window.SetURL(target)
	}
}

// createTray 创建托盘图标与托盘菜单，菜单文字在页面加载前跟随系统语言
func (s *App) createTray() {
	tray := s.app.SystemTray.New()
	applyTrayIcon(tray)
	tray.SetTooltip("AIStudio2API")
	s.attachMenu(tray)
	s.setLocale(i18n.Console)
	s.mu.Lock()
	s.trayed = true
	s.mu.Unlock()
}

func (s *App) toggleAutostart() {
	enabled, err := s.autostartEnabled()
	if err == nil {
		err = s.setAutostart(!enabled)
	}
	if err != nil {
		slog.Warn("开机自启动设置失败", "error", err)
		s.app.Dialog.Error().SetTitle("AIStudio2API").SetMessage(err.Error()).Show()
	}
}

// openPage 在默认浏览器中打开管理页面
func (s *App) openPage() {
	s.mu.Lock()
	pageURL := s.url
	s.mu.Unlock()
	if pageURL == "" {
		return
	}
	if err := s.app.Browser.OpenURL(pageURL); err != nil {
		slog.Warn("管理页面打开失败", "error", err)
	}
}

// PickPath 以系统对话框选择账户目录，从 start 开始，start 为空时从系统默认位置开始；用户取消时返回空串
func (s *App) PickPath(start string) (string, error) {
	dialog := s.app.Dialog.OpenFile().CanChooseDirectories(true).CanChooseFiles(false).CanCreateDirectories(true).SetDirectory(start)
	s.mu.Lock()
	window := s.window
	s.mu.Unlock()
	if window != nil {
		dialog.AttachToWindow(window)
	}
	path, err := dialog.PromptForSingleSelection()
	if err != nil && err.Error() == "cancelled by user" {
		return "", nil
	}
	return path, err
}

// show 显示、还原并聚焦主窗口，没有窗口时先创建，关闭后仍隐藏保留的窗口取消销毁
func (s *App) show() {
	window := s.createWindow()
	s.mu.Lock()
	s.closing = false
	s.mu.Unlock()
	window.Show()
	window.UnMinimise()
	window.Focus()
	activateApp()
}

// handleMessage 分发 WebView 经 postMessage 发来的指令；主窗口除 splash 外校验消息来源与管理页同源
func (s *App) handleMessage(window application.Window, message string, origin *application.OriginInfo) {
	command, found := strings.CutPrefix(message, messagePrefix)
	if !found {
		return
	}
	if window.Name() == "tray" {
		window.Close()
		switch command {
		case "tray:show":
			s.show()
		case "tray:browser":
			s.openPage()
		case "tray:autostart":
			s.toggleAutostart()
		case "tray:quit":
			s.app.Quit()
		}
		return
	}
	if command == "splash" {
		s.splashLoaded()
		return
	}
	s.mu.Lock()
	page := s.origin
	s.mu.Unlock()
	if source, err := url.Parse(origin.Origin); page != "" && (err != nil || source.Scheme+"://"+source.Host != page) {
		return
	}
	switch command {
	case "minimise":
		window.Minimise()
	case "toggle-maximise":
		window.ToggleMaximise()
	case "close":
		window.Close()
	default:
		if locale, ok := strings.CutPrefix(command, "locale:"); ok {
			s.setLocale(locale)
		} else if theme, ok := strings.CutPrefix(command, "theme:"); ok {
			s.mu.Lock()
			s.theme = theme
			s.mu.Unlock()
		} else if dock, ok := strings.CutPrefix(command, "dock:"); ok {
			setDockIcon(dock == "show")
		} else if busy, ok := strings.CutPrefix(command, "busy:"); ok {
			s.setBusy(busy == "1")
		} else if route, ok := strings.CutPrefix(command, "route:"); ok && page != "" {
			s.setRoute(route)
		} else if link, ok := strings.CutPrefix(command, "open:"); ok && page != "" {
			s.openExternal(link)
		} else if payload, ok := strings.CutPrefix(command, "drop:"); ok && page != "" {
			s.handleFileDrop(window, payload)
		}
	}
}

func (s *App) openExternal(link string) {
	address, err := url.Parse(link)
	if err != nil || (address.Scheme != "http" && address.Scheme != "https") {
		return
	}
	if err := s.app.Browser.OpenURL(address.String()); err != nil {
		slog.Warn("链接打开失败", "error", err)
	}
}

// setLocale 记录管理页面的界面语言，托盘菜单打开时按它取文字，界面语言变化时重设 macOS 的原生菜单
func (s *App) setLocale(locale string) {
	_, ok := trayLabels[locale]
	if !ok {
		return
	}
	s.mu.Lock()
	changed := s.locale != locale
	s.locale = locale
	s.mu.Unlock()
	if changed {
		s.localizeMenus(locale)
	}
}

func (s *App) labels() [4]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return trayLabels[s.locale]
}

var configure sync.Once

// Install 以 provider 检查、下载、校验并暂存新版本，version 为当前版本号
func Install(ctx context.Context, version string, provider updater.Provider) error {
	app := application.Get()
	slot.set(provider)
	var err error
	configure.Do(func() {
		err = app.Updater.Init(updater.Config{CurrentVersion: version, Providers: []updater.Provider{slot}, Window: updater.WindowNone})
	})
	if err != nil {
		return err
	}
	release, err := app.Updater.Check(ctx)
	if err != nil {
		return err
	}
	if release == nil {
		return errors.New("没有可安装的新版本")
	}
	return app.Updater.DownloadAndInstall(ctx)
}

// Restart 启动更新器辅助进程并退出桌面应用，辅助进程在当前进程结束后替换文件并启动新版本
func Restart() error {
	return application.Get().Updater.Restart(context.Background())
}
