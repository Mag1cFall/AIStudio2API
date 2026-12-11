//go:build desktop && darwin

package desktop

import (
	_ "embed"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// macAppIcon 为 macOS 的 Dock 与对话框图标，按 macOS 图标网格留白，与应用包内的 icons.icns 同源
//
//go:embed icons/appicon-mac.png
var macAppIcon []byte

// trayTemplateIcon 为 macOS 菜单栏模板图标
//
//go:embed icons/tray-template.png
var trayTemplateIcon []byte

func platformAppIcon() []byte {
	return macAppIcon
}

func applyTrayIcon(tray *application.SystemTray) {
	tray.SetTemplateIcon(trayTemplateIcon)
}
