//go:build !windows

package chromeauth

import (
	"errors"
	"fmt"
	"syscall"
)

// DefaultChromeRoot 在非 Windows 平台恒返回不支持错误（Chrome OAuth 导入仅支持 Windows）
func DefaultChromeRoot() (string, error) {
	return "", fmt.Errorf("Chrome OAuth 导入仅支持 Windows")
}

func ensurePlatformImport() error {
	return fmt.Errorf("Chrome OAuth 导入仅支持 Windows")
}

// Discover 在非 Windows 平台恒返回不支持错误（Chrome OAuth 导入仅支持 Windows）
func Discover(string) ([]Account, error) {
	return nil, fmt.Errorf("Chrome OAuth 导入仅支持 Windows")
}

func readTokenService(string, string, string) (string, []byte, []byte, error) {
	return "", nil, nil, fmt.Errorf("Chrome OAuth 导入仅支持 Windows")
}

func isConnResetError(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED)
}
