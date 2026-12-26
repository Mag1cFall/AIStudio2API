//go:build windows

package camoufoxnative

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	browserJobMu     sync.Mutex
	browserJob       windows.Handle
	ntResumeProcess  = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")
	browserJobAccess = uint32(windows.PROCESS_SET_QUOTA | windows.PROCESS_TERMINATE | windows.PROCESS_SUSPEND_RESUME)
)

// configureBrowserProcess 以挂起态启动 Camoufox，确保 attachBrowserProcess 在子进程派生前将其纳入 Job
func configureBrowserProcess(command *exec.Cmd, headless bool) {
	attributes := &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_SUSPENDED}
	if headless {
		attributes.CreationFlags |= windows.CREATE_NO_WINDOW
		attributes.HideWindow = true
	}
	command.SysProcAttr = attributes
}

// serviceBrowserJob 返回服务进程退出时终止全部 Camoufox 的 Job，首次成功创建后共用
func serviceBrowserJob() (windows.Handle, error) {
	browserJobMu.Lock()
	defer browserJobMu.Unlock()
	if browserJob != 0 {
		return browserJob, nil
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("创建 Camoufox Job: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	// 以 uintptr 传入的地址在调用途中须保持不变
	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(&info)
	if _, err := windows.SetInformationJobObject(
		job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)),
	); err != nil {
		windows.CloseHandle(job)
		return 0, fmt.Errorf("配置 Camoufox Job: %w", err)
	}
	browserJob = job
	return browserJob, nil
}

// browserTree 是只含一个 Camoufox 及其全部子孙进程的嵌套 Job
type browserTree windows.Handle

// jobAccountingInformation 对应 Win32 JOBOBJECT_BASIC_ACCOUNTING_INFORMATION 布局
type jobAccountingInformation struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

// attachBrowserProcess 把挂起的 Camoufox 加入服务 Job 与它自己的嵌套 Job 后恢复执行，返回该嵌套 Job
func attachBrowserProcess(command *exec.Cmd) (browserTree, error) {
	job, err := serviceBrowserJob()
	if err != nil {
		return 0, err
	}
	process, err := windows.OpenProcess(browserJobAccess, false, uint32(command.Process.Pid))
	if err != nil {
		return 0, fmt.Errorf("打开 Camoufox 进程: %w", err)
	}
	defer windows.CloseHandle(process)
	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		return 0, fmt.Errorf("加入 Camoufox Job: %w", err)
	}
	tree, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("创建 Camoufox 进程树 Job: %w", err)
	}
	if err := windows.AssignProcessToJobObject(tree, process); err != nil {
		windows.CloseHandle(tree)
		return 0, fmt.Errorf("加入 Camoufox 进程树 Job: %w", err)
	}
	if status, _, _ := ntResumeProcess.Call(uintptr(process)); status != 0 {
		windows.CloseHandle(tree)
		return 0, fmt.Errorf("恢复 Camoufox 进程: NTSTATUS 0x%x", status)
	}
	return browserTree(tree), nil
}

// waitBrowserTreeExited 在主进程已自行退出后短暂等待嵌套 Job 内剩余子进程释放文件句柄，超时则终止进程树
func waitBrowserTreeExited(ctx context.Context, process *browserProcess) error {
	tree := windows.Handle(process.tree)
	if tree == 0 {
		return nil
	}
	active, err := waitTreeEmpty(ctx, tree)
	if active == 0 {
		return err
	}
	termCtx, cancel := context.WithTimeout(context.Background(), browserProcessCloseTimeout)
	defer cancel()
	return terminateBrowserProcess(termCtx, process)
}

// waitTreeEmpty 每 20 ms 查询一次 Job，等到没有活动进程或 ctx 结束，返回仍在运行的进程数
func waitTreeEmpty(ctx context.Context, tree windows.Handle) (uint32, error) {
	var info jobAccountingInformation
	// 以 uintptr 传入的地址在调用途中须保持不变
	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(&info)
	for {
		if err := windows.QueryInformationJobObject(
			tree, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil,
		); err != nil {
			return 0, fmt.Errorf("查询 Camoufox 进程树: %w", err)
		}
		if info.ActiveProcesses == 0 {
			return 0, nil
		}
		select {
		case <-ctx.Done():
			return info.ActiveProcesses, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// terminateBrowserProcess 终止嵌套 Job 并轮询至 ActiveProcesses 归零（TerminateJobObject 本身异步）
func terminateBrowserProcess(ctx context.Context, process *browserProcess) error {
	tree := windows.Handle(process.tree)
	if err := windows.TerminateJobObject(tree, 1); err != nil {
		return fmt.Errorf("结束 Camoufox 进程树: %w", err)
	}
	active, err := waitTreeEmpty(ctx, tree)
	if active > 0 {
		return fmt.Errorf("等待 Camoufox 进程树退出: %d 个进程仍在运行: %w", active, err)
	}
	return err
}

func releaseBrowserTree(tree browserTree) {
	windows.CloseHandle(windows.Handle(tree))
}

func foreignUserPath(string) bool {
	return false
}
