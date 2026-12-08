//go:build windows

package procscan

import (
	"context"
	"errors"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// processCommandLineInformation 为 NtQueryInformationProcess 的 ProcessCommandLineInformation 信息类
	processCommandLineInformation = 60
	// windowsStillActive 为 GetExitCodeProcess 表示进程仍在运行的退出码 STILL_ACTIVE
	windowsStillActive = 259
)

// unicodeString 对应 Windows 的 UNICODE_STRING 结构
type unicodeString struct {
	Length        uint16
	MaximumLength uint16
	Buffer        *uint16
}

// List 返回当前系统全部进程的 PID、PPID 与可访问进程的命令行参数，无权访问的进程 Args 为 nil
func List(ctx context.Context) ([]Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snapshot)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := windows.Process32First(snapshot, &entry); err != nil {
		return nil, err
	}
	var entries []Entry
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries = append(entries, Entry{
			PID:  int32(entry.ProcessID),
			PPID: int32(entry.ParentProcessID),
			Args: readCmdline(entry.ProcessID),
		})
		if err := windows.Process32Next(snapshot, &entry); err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				break
			}
			return nil, err
		}
	}
	return entries, nil
}

// readCmdline 通过 NtQueryInformationProcess(ProcessCommandLineInformation) 读取进程命令行并按 Win32 规则拆分为参数切片
func readCmdline(pid uint32) []string {
	if pid == 0 {
		return nil
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(handle)

	buf := make([]byte, 1024)
	for range 3 {
		var retLen uint32
		err = windows.NtQueryInformationProcess(handle, processCommandLineInformation, unsafe.Pointer(&buf[0]), uint32(len(buf)), &retLen)
		if err == nil {
			break
		}
		if retLen <= uint32(len(buf)) || retLen > 4<<20 {
			return nil
		}
		buf = make([]byte, retLen)
	}
	if err != nil {
		return nil
	}
	if len(buf) < int(unsafe.Sizeof(unicodeString{})) {
		return nil
	}
	us := (*unicodeString)(unsafe.Pointer(&buf[0]))
	if us.Length == 0 || us.Buffer == nil {
		return nil
	}
	units := unsafe.Slice(us.Buffer, us.Length/2)
	// CommandLineToArgvW 对空白命令行会返回当前可执行文件路径，先过滤全空白串
	if strings.TrimSpace(windows.UTF16ToString(units)) == "" {
		return nil
	}
	wide := make([]uint16, len(units)+1)
	copy(wide, units)
	var argc int32
	argv, err := windows.CommandLineToArgv(&wide[0], &argc)
	if err != nil {
		return nil
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(argv)))
	args := make([]string, 0, argc)
	for i := range int(argc) {
		args = append(args, windows.UTF16PtrToString(&argv[i][0]))
	}
	return args
}

// Kill 强制结束指定 PID 的进程，进程已退出时返回 os.ErrProcessDone
func Kill(pid int32) error {
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return os.ErrProcessDone
		}
		return err
	}
	defer windows.CloseHandle(handle)
	if err := windows.TerminateProcess(handle, 1); err != nil {
		var code uint32
		if windows.GetExitCodeProcess(handle, &code) == nil && code != windowsStillActive {
			return os.ErrProcessDone
		}
		return err
	}
	return nil
}
