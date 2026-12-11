//go:build !windows

package camoufoxnative

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// foreignUserPath 表示本进程以 root 运行而 path 属于其他用户，Firefox 的会话变量指向这种路径时拒绝启动
func foreignUserPath(path string) bool {
	var info syscall.Stat_t
	return os.Geteuid() == 0 && syscall.Stat(path, &info) == nil && info.Uid != 0
}

func configureBrowserProcess(command *exec.Cmd, _ bool) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

type browserTree struct{}

func attachBrowserProcess(*exec.Cmd) (browserTree, error) {
	return browserTree{}, nil
}

func releaseBrowserTree(browserTree) {}

func waitBrowserTreeExited(_ context.Context, _ *browserProcess) error {
	return nil
}

func terminateBrowserProcess(_ context.Context, process *browserProcess) error {
	err := syscall.Kill(-process.command.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
