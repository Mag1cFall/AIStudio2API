//go:build !windows && !linux && !darwin

package procscan

import (
	"context"
	"errors"
	"os"
)

// List 在未实现的平台上返回不支持错误
func List(context.Context) ([]Entry, error) {
	return nil, errors.New("当前平台不支持枚举进程")
}

// Kill 结束指定 PID 的进程
func Kill(pid int32) error {
	process, err := os.FindProcess(int(pid))
	if err != nil {
		return err
	}
	return process.Kill()
}
