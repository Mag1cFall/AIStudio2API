//go:build desktop && darwin

package desktop

// startTray 创建托盘，macOS 总有系统托盘
func (s *App) startTray() {
	s.createTray()
}
