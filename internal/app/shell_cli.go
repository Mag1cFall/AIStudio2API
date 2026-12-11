//go:build !desktop

package app

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
)

func prepareShell([]string) error {
	return nil
}

// uiShell 为命令行版的管理界面宿主，服务就绪后按需用系统浏览器打开管理页面
type uiShell struct {
	open bool
}

// newShell 创建命令行版的管理界面宿主，open 为 true 时打开系统浏览器；生成服务在 run 返回后结束
func newShell(open, _ bool, _ func(urgent bool)) *uiShell {
	return &uiShell{open: open}
}

func (s *uiShell) pickPath() func(start string) (string, error) {
	return nil
}

// run 等待管理服务就绪后按需打开浏览器，直到 ctx 结束；start 失败时返回 nil，错误由服务协程上报
func (s *uiShell) run(ctx context.Context, start func() (serviceReady, error)) error {
	service, err := start()
	if err != nil {
		return nil
	}
	pageURL, log := service.url, service.log
	if s.open {
		if err := openBrowser(pageURL); err != nil {
			log("WARN", "无法打开浏览器，请手动打开管理页面", "addr", pageURL, "error", err)
		} else {
			log("INFO", "管理页面已打开", "addr", pageURL)
		}
	}
	<-ctx.Done()
	return nil
}

// openBrowser 使用当前平台的系统命令打开管理界面
func openBrowser(url string) error {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		command = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		command = exec.Command("open", url)
	default:
		command = exec.Command("xdg-open", url)
	}
	if err := command.Start(); err != nil {
		return fmt.Errorf("打开管理界面: %w", err)
	}
	if err := command.Process.Release(); err != nil {
		return fmt.Errorf("释放管理界面启动进程: %w", err)
	}
	return nil
}
