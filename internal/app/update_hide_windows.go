//go:build !desktop && windows

package app

import "syscall"

// hideReplacedFile 在 Windows 上为无法立即删除的旧版可执行文件设置隐藏属性
func hideReplacedFile(path string) error {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return syscall.SetFileAttributes(name, syscall.FILE_ATTRIBUTE_HIDDEN)
}
