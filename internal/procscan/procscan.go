// Package procscan 以各平台原生系统调用枚举本机进程、读取命令行参数并结束进程
package procscan

// Entry 是一个本机进程的标识、父进程标识与命令行参数
type Entry struct {
	PID  int32
	PPID int32
	Args []string
}
