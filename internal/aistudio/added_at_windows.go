//go:build windows

package aistudio

import (
	"os"
	"syscall"
	"time"
)

// accountAddedAtFallback 在账户配置缺少 added_at 时优先取目录创建时间，不可用时回退配置文件修改时间
func accountAddedAtFallback(directory string, configPath string) time.Time {
	if info, err := os.Stat(directory); err == nil {
		if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
			if ns := data.CreationTime.Nanoseconds(); ns > 0 {
				return time.Unix(0, ns).UTC()
			}
		}
	}
	if info, err := os.Stat(configPath); err == nil {
		return info.ModTime().UTC()
	}
	return time.Time{}
}
