//go:build bundle_resources

// Package bundle 从应用包内的共享资源目录（Contents/Resources/bundle）读取多架构共用的只读资源。
package bundle

import (
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

var root = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		panic("bundle: locate executable: " + err.Error())
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Join(filepath.Dir(exe), "..", "Resources", "bundle")
})

// DirFS 返回共享资源目录下子目录 sub 的只读文件系统。
func DirFS(sub string) fs.FS {
	return os.DirFS(filepath.Join(root(), sub))
}

// ReadFile 读取共享资源目录下相对路径文件的字节内容。
func ReadFile(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join(root(), name))
}
