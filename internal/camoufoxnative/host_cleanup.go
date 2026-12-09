package camoufoxnative

import (
	"path/filepath"
	"strings"
)

// HostCleanupResult 记录启动期宿主机遗留 Camoufox 产物的清理数量
type HostCleanupResult struct {
	Shortcuts   int
	JumpLists   int
	ToastAppIDs int
}

// Total 返回本次清理的宿主机遗留产物总数
func (result HostCleanupResult) Total() int {
	return result.Shortcuts + result.JumpLists + result.ToastAppIDs
}

// hostCleanupTargets 为待清理的精确文件路径集合，收录已确认属于本产品的 Camoufox 目录中的目标文件
type hostCleanupTargets struct {
	executables map[string]struct{}
	toastIcons  map[string]struct{}
	toastDLLs   map[string]struct{}
}

func newHostCleanupTargets() hostCleanupTargets {
	return hostCleanupTargets{
		executables: make(map[string]struct{}),
		toastIcons:  make(map[string]struct{}),
		toastDLLs:   make(map[string]struct{}),
	}
}

func (targets *hostCleanupTargets) addCamoufoxDir(dir string) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return
	}
	clean := filepath.Clean(abs)
	if clean == "" {
		return
	}
	for _, name := range []string{"camoufox.exe", "private_browsing.exe"} {
		if norm := normalizeWindowsPath(filepath.Join(clean, name)); norm != "" {
			targets.executables[norm] = struct{}{}
		}
	}
	if norm := normalizeWindowsPath(filepath.Join(clean, "browser", "VisualElements", "VisualElements_70.png")); norm != "" {
		targets.toastIcons[norm] = struct{}{}
	}
	if norm := normalizeWindowsPath(filepath.Join(clean, "notificationserver.dll")); norm != "" {
		targets.toastDLLs[norm] = struct{}{}
	}
}

func (targets hostCleanupTargets) empty() bool {
	return len(targets.executables) == 0
}

func (targets hostCleanupTargets) hasExecutable(path string) bool {
	norm := normalizeWindowsPath(path)
	if norm == "" {
		return false
	}
	_, ok := targets.executables[norm]
	return ok
}

func (targets hostCleanupTargets) hasToastIcon(path string) bool {
	norm := normalizeWindowsPath(path)
	if norm == "" {
		return false
	}
	_, ok := targets.toastIcons[norm]
	return ok
}

func (targets hostCleanupTargets) hasToastDLL(path string) bool {
	norm := normalizeWindowsPath(path)
	if norm == "" {
		return false
	}
	_, ok := targets.toastDLLs[norm]
	return ok
}

// normalizeWindowsPath 规范化路径用于精确路径相等比较：去引号与 \\?\ 前缀，按不区分大小写清洗
func normalizeWindowsPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.Trim(trimmed, `"`)
	trimmed = strings.TrimPrefix(trimmed, `\\?\`)
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	return strings.ToLower(cleaned)
}
