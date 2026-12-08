//go:build !desktop && !windows

package app

// hideReplacedFile 在非 Windows 平台上无需额外隐藏旧文件
func hideReplacedFile(string) error {
	return nil
}
