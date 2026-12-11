//go:build !desktop

package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// platformUpdateMode 返回命令行版的更新方式：原地替换可执行文件
func platformUpdateMode() string {
	return "binary"
}

// install 经 resolveUpdateStream 取得目标可执行文件并原地替换
// 清单可用时优先差分补丁或 .zst 整包，清单缺项时回落传统压缩包
func (u *selfUpdater) install(ctx context.Context, release *githubRelease) error {
	name, binary := releasePackage(release.TagName)
	targetKey := runtime.GOOS + "-" + runtime.GOARCH
	executable, _, err := u.resolveUpdateStream(ctx, release, targetKey, u.executable, name, binary)
	if err != nil {
		return err
	}
	defer executable.Close()
	u.setStage("install")
	u.requests.logStage("service", "INFO", api.LogStage{Name: "在线更新", Step: 2, Steps: 2}, "替换可执行文件", "version", release.TagName)
	return replaceExecutable(u.executable, executable)
}

// replaceExecutable 以同目录原子改名方式替换 targetPath（默认权限 0o755，目标存在时沿用原权限）：
// 先解析符号链接定位真实文件，写出 .<名>.new 后将原文件移为 .<名>.old 再换入新文件，失败时尝试回滚
// Windows 无法删除运行中的旧文件时将其设为隐藏，留待下次启动清理
func replaceExecutable(targetPath string, src io.Reader) error {
	if resolved, err := filepath.EvalSymlinks(targetPath); err == nil {
		targetPath = resolved
	}
	mode := os.FileMode(0o755)
	if info, err := os.Stat(targetPath); err == nil {
		mode = info.Mode().Perm()
	}
	dir := filepath.Dir(targetPath)
	name := filepath.Base(targetPath)
	newPath := filepath.Join(dir, "."+name+".new")
	oldPath := filepath.Join(dir, "."+name+".old")

	file, err := os.OpenFile(newPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("替换可执行文件: %w", err)
	}
	_, writeErr := io.Copy(file, src)
	closeErr := file.Close()
	if writeErr != nil {
		_ = os.Remove(newPath)
		return fmt.Errorf("替换可执行文件: %w", writeErr)
	}
	if closeErr != nil {
		_ = os.Remove(newPath)
		return fmt.Errorf("替换可执行文件: %w", closeErr)
	}

	_ = os.Remove(oldPath)
	if err := os.Rename(targetPath, oldPath); err != nil {
		_ = os.Remove(newPath)
		return fmt.Errorf("替换可执行文件: %w", err)
	}
	if err := os.Rename(newPath, targetPath); err != nil {
		if rollback := os.Rename(oldPath, targetPath); rollback != nil {
			return fmt.Errorf("替换可执行文件: %w；恢复原文件失败: %v", err, rollback)
		}
		_ = os.Remove(newPath)
		return fmt.Errorf("替换可执行文件: %w", err)
	}
	if err := os.Remove(oldPath); err != nil {
		_ = hideReplacedFile(oldPath)
	}
	return nil
}

// updateRestart 返回在线更新完成后的重启动作：结束当前服务，由 Run 以原参数启动替换后的可执行文件
func updateRestart(stop func(), restarting *atomic.Bool, _ func(level, message string, attrs ...any)) func() {
	return func() {
		restarting.Store(true)
		stop()
	}
}

// releasePackage 返回当前系统与架构的发行包文件名与其中的可执行文件名
func releasePackage(tag string) (string, string) {
	base := fmt.Sprintf("aistudio2api-%s-%s-%s", tag, runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		return base + ".zip", "aistudio2api.exe"
	}
	return base + ".tar.gz", "aistudio2api"
}
