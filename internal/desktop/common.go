//go:build desktop

// Package desktop 以系统原生窗口与系统托盘承载管理页面
package desktop

import (
	"context"
	_ "embed"
	"io"
	"net/url"
	"runtime"
	"sync"

	"github.com/wailsapp/wails/v3/pkg/updater"
)

// appIcon 为 Windows 与 Linux 的窗口图标
//
//go:embed icons/appicon.png
var appIcon []byte

// trayIcon 为 Windows 与 Linux 托盘图标
//
//go:embed icons/tray.png
var trayIcon []byte

// splashPage 为管理服务就绪前主窗口显示的启动画面
//
//go:embed splash.html
var splashPage string

// messagePrefix 为管理页面发给桌面壳的消息前缀
const messagePrefix = "aistudio2api:"

// singleInstanceID 为单实例互斥锁与跨实例唤醒标识
const singleInstanceID = "io.github.mag1cfall.aistudio2api"

// trayLabels 为各界面语言的托盘菜单文字：显示窗口、在浏览器中打开、开机自启动、退出
var trayLabels = map[string][4]string{
	"zh-CN": {"显示窗口", "在浏览器中打开", "开机自启动", "退出"},
	"zh-TW": {"顯示視窗", "在瀏覽器中開啟", "開機自動啟動", "結束"},
	"en":    {"Show Window", "Open in Browser", "Start at Login", "Quit"},
	"ja":    {"ウィンドウを表示", "ブラウザで開く", "ログイン時に起動", "終了"},
	"ko":    {"창 표시", "브라우저에서 열기", "로그인 시 실행", "종료"},
	"de":    {"Fenster anzeigen", "Im Browser öffnen", "Bei Anmeldung starten", "Beenden"},
	"fr":    {"Afficher la fenêtre", "Ouvrir dans le navigateur", "Lancer à l’ouverture de session", "Quitter"},
}

// HandleUpdateHelper 在更新器辅助进程中完成文件替换并退出，其他进程直接返回
func HandleUpdateHelper() {
	updater.HandleHelperMode()
}

func pageAddress(address *url.URL) string {
	query := address.Query()
	query.Set("shell", "desktop")
	query.Set("platform", runtime.GOOS)
	return (&url.URL{Path: address.Path, RawQuery: query.Encode()}).String()
}

// slot 为更新器的唯一更新来源，转交每次安装传入的来源
var slot = &providerSlot{}

// providerSlot 把调用转交给最近一次设置的更新来源
type providerSlot struct {
	mu      sync.Mutex
	current updater.Provider
}

func (s *providerSlot) set(provider updater.Provider) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = provider
}

func (s *providerSlot) get() updater.Provider {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

func (s *providerSlot) Name() string { return "aistudio2api" }

func (s *providerSlot) Check(ctx context.Context, request updater.CheckRequest) (*updater.Release, error) {
	return s.get().Check(ctx, request)
}

func (s *providerSlot) Download(ctx context.Context, release *updater.Release, dst io.Writer, onProgress func(written, total int64)) error {
	return s.get().Download(ctx, release, dst, onProgress)
}
