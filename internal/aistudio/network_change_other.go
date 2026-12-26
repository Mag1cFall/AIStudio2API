//go:build !windows

package aistudio

import "time"

// WatchNetwork 在 Linux 与 macOS 上不需要订阅，发请求时直接读取本机地址
func WatchNetwork() (stop func()) {
	return func() {}
}

// currentAddresses 返回本机当前的地址
func currentAddresses() (string, bool) {
	return networkAddresses()
}

// awakeTime 返回进程启动后不含睡眠的时长；Go 的单调时钟在 Linux 与 macOS 上不含睡眠
func awakeTime() time.Duration {
	return time.Since(startedAt)
}
