//go:build !windows

package aistudio

import (
	"net"
	"sync/atomic"
	"time"
)

// interfaceReadWait 是等待一次网卡读取的最长时间
const interfaceReadWait = 20 * time.Millisecond

// interfaceReader 在后台读取网卡地址，同时最多一次在读
// 约束：Termux 的旧版 proot 中读取会一直不返回，期间不再读取，也不等待
type interfaceReader struct {
	read    func() (string, bool)
	reading atomic.Bool
	last    atomic.Pointer[string]
}

// localInterfaces 是本机网卡的读取状态
var localInterfaces = &interfaceReader{read: networkAddresses}

// addresses 返回访问外网所用的地址 outbound 与各网卡的地址，每行一个；读取超过 interfaceReadWait 或上一次还没有返回时，网卡取最近一次读到的
func (reader *interfaceReader) addresses(outbound string) string {
	if reader.reading.CompareAndSwap(false, true) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer reader.reading.Store(false)
			if addresses, ok := reader.read(); ok {
				reader.last.Store(&addresses)
			}
		}()
		select {
		case <-done:
		case <-time.After(interfaceReadWait):
		}
	}
	if last := reader.last.Load(); last != nil {
		return outbound + "\n" + *last
	}
	return outbound
}

// WatchNetwork 在 Linux、macOS 与安卓上不需要订阅，发请求时直接读取本机地址
func WatchNetwork() (stop func()) {
	return func() {}
}

// currentAddresses 返回访问外网所用的本机地址与各网卡的地址，开着 VPN 时换网络只有后者变化
func currentAddresses() (string, bool) {
	return localInterfaces.addresses(outboundAddress()), true
}

// enabledAddress 在 Linux、macOS 与安卓上始终为 true，停用的网卡没有路由
func enabledAddress(net.IP) bool { return true }

// awakeTime 返回进程启动后不含睡眠的时长；Go 的单调时钟在 Linux 与 macOS 上不含睡眠
func awakeTime() time.Duration {
	return time.Since(startedAt)
}
