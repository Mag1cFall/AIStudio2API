//go:build desktop && linux

package desktop

import "github.com/wailsapp/wails/v3/pkg/application"

func platformAppIcon() []byte {
	return appIcon
}

func applyTrayIcon(tray *application.SystemTray) {
	tray.SetIcon(trayIcon)
}
