//go:build linux

package procscan

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// List 遍历 /proc 返回当前系统全部进程的 PID、PPID 与命令行参数
func List(ctx context.Context) ([]Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dirs, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(dirs))
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !dir.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(dir.Name())
		if err != nil || pid <= 0 {
			continue
		}
		base := filepath.Join("/proc", dir.Name())
		entries = append(entries, Entry{
			PID:  int32(pid),
			PPID: readLinuxPPID(filepath.Join(base, "stat")),
			Args: readLinuxCmdline(filepath.Join(base, "cmdline")),
		})
	}
	return entries, nil
}

// readLinuxPPID 解析 /proc/<pid>/stat 中最后一个右括号之后的父进程号
func readLinuxPPID(path string) int32 {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	end := bytes.LastIndexByte(data, ')')
	if end < 0 || end+2 >= len(data) {
		return 0
	}
	fields := strings.Fields(string(data[end+2:]))
	if len(fields) < 2 {
		return 0
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0
	}
	return int32(ppid)
}

// readLinuxCmdline 读取 /proc/<pid>/cmdline 并按 NUL 字节拆分为参数切片
func readLinuxCmdline(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return nil
	}
	data = bytes.TrimRight(data, "\x00")
	if len(data) == 0 {
		return nil
	}
	parts := bytes.Split(data, []byte{0})
	args := make([]string, len(parts))
	for i, part := range parts {
		args[i] = string(part)
	}
	return args
}

// Kill 向指定 PID 发送 SIGKILL，进程不存在时返回 os.ErrProcessDone
func Kill(pid int32) error {
	err := syscall.Kill(int(pid), syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
