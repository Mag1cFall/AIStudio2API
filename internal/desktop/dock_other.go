//go:build desktop && !darwin

package desktop

func setDockIcon(bool) {}

func activateApp() {}

func (s *App) localizeMenus(string) {}
