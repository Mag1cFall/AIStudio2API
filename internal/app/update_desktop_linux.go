//go:build desktop && linux

package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// platformUpdateMode 返回 Linux 桌面版的更新方式：AppImage 与 deb 都原地更新
func platformUpdateMode() string {
	return "binary"
}

// install 下载当前架构的新版本：
// AppImage 经 resolveUpdateStream 优先取差分或 .zst 整包（缺项时回落整份 AppImage）覆盖 APPIMAGE；
// deb 安装由 pkexec 经桌面认证对话框提权后以 apt-get 安装
func (u *selfUpdater) install(ctx context.Context, release *githubRelease) error {
	image := os.Getenv("APPIMAGE")
	if image != "" {
		fallback := fmt.Sprintf("aistudio2api-%s-linux-%s.AppImage", release.TagName, runtime.GOARCH)
		src, _, err := u.resolveUpdateStream(ctx, release, "linux-"+runtime.GOARCH+"-appimage", image, fallback, "")
		if err != nil {
			return err
		}
		defer src.Close()
		u.setStage("install")
		u.requests.logStage("service", "INFO", api.LogStage{Name: "在线更新", Step: 2, Steps: 2}, "替换 AppImage", "version", release.TagName)
		return replaceAppImage(image, src)
	}
	payload, err := u.download(ctx, release, fmt.Sprintf("aistudio2api-%s-linux-%s.deb", release.TagName, runtime.GOARCH))
	if err != nil {
		return err
	}
	u.setStage("install")
	u.requests.logStage("service", "INFO", api.LogStage{Name: "在线更新", Step: 2, Steps: 2}, "安装 deb", "version", release.TagName)
	return installDeb(payload)
}

// replaceAppImage 将新版本写入 image 同目录临时文件（确保同文件系统原子改名），保留原权限后覆盖 image
func replaceAppImage(image string, src io.Reader) error {
	info, err := os.Stat(image)
	if err != nil {
		return fmt.Errorf("替换 AppImage: %w", err)
	}
	file, err := os.CreateTemp(filepath.Dir(image), ".aistudio2api-*.AppImage")
	if err != nil {
		return fmt.Errorf("替换 AppImage: %w", err)
	}
	defer os.Remove(file.Name())
	_, err = io.Copy(file, src)
	if err == nil {
		err = file.Chmod(info.Mode().Perm())
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(file.Name(), image)
	}
	if err != nil {
		return fmt.Errorf("替换 AppImage: %w", err)
	}
	return nil
}

// installDeb 把 deb 写入临时文件，由 pkexec 经桌面认证对话框取得管理员权限后以 apt-get 安装
func installDeb(payload []byte) error {
	file, err := os.CreateTemp("", "aistudio2api-*.deb")
	if err != nil {
		return fmt.Errorf("安装 deb: %w", err)
	}
	defer os.Remove(file.Name())
	_, err = file.Write(payload)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("安装 deb: %w", err)
	}
	if output, err := exec.Command("pkexec", "apt-get", "install", "-y", file.Name()).CombinedOutput(); err != nil {
		return fmt.Errorf("安装 deb: %w：%s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// updateRestart 返回在线更新完成后的重启动作：启动等待当前进程退出后运行新版本的进程，再结束服务与桌面应用
func updateRestart(stop func(), _ *atomic.Bool, log func(level, message string, attrs ...any)) func() {
	return func() {
		if err := startSuccessor(); err != nil {
			log("ERROR", "在线更新重启失败", "error", err)
			return
		}
		stop()
	}
}

// startSuccessor 在独立会话（Setsid）启动 sh，每 0.2s 轮询当前 PID 退出后 exec 新版本（AppImage 或可执行文件）
// 启动前对 /proc/self/fd 中 fd > 2 均设 CloseOnExec，避免 AppImage 挂载管道泄漏给新进程导致旧挂载无法卸载
func startSuccessor() error {
	target := os.Getenv("APPIMAGE")
	if target == "" {
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		target = executable
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if fd, err := strconv.Atoi(entry.Name()); err == nil && fd > 2 {
			syscall.CloseOnExec(fd)
		}
	}
	command := exec.Command("/bin/sh", "-c", `while kill -0 "$1" 2>/dev/null; do sleep 0.2; done; exec "$2"`, "sh", strconv.Itoa(os.Getpid()), target)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		return err
	}
	return command.Process.Release()
}
