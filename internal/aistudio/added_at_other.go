//go:build !windows

package aistudio

import (
	"os"
	"time"
)

// accountAddedAtFallback 在账户配置缺少 added_at 时回退为配置文件修改时间
func accountAddedAtFallback(_ string, configPath string) time.Time {
	if info, err := os.Stat(configPath); err == nil {
		return info.ModTime().UTC()
	}
	return time.Time{}
}
