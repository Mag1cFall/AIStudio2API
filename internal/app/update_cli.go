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

// install 下载当前系统与架构的发行包并原地替换可执行文件
func (u *selfUpdater) install(ctx context.Context, release *githubRelease) error {
	name, binary := releasePackage(release.TagName)
	archive, err := u.download(ctx, release, name)
	if err != nil {
		return err
	}
	executable, _, err := openArchiveExecutable(archive, name, binary)
	if err != nil {
		return err
	}
	defer executable.Close()
	u.setStage("install")
	u.requests.logStage("service", "INFO", api.LogStage{Name: "在线更新", Step: 2, Steps: 2}, "替换可执行文件", "version", release.TagName)
	return replaceExecutable(u.executable, executable)
}

// replaceExecutable 以原子改名方式替换 targetPath：先解析符号链接定位真实可执行文件，再从 src 流式写出 .<文件名>.new，把原文件移为 .<文件名>.old 并换入新文件，失败时尝试回滚；Windows 无法删除运行中的旧文件时将其设为隐藏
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
