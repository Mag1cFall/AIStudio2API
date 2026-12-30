package aistudio

import (
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	queryUnbiasedInterruptTime = windows.NewLazySystemDLL("kernel32.dll").NewProc("QueryUnbiasedInterruptTime")
	startedUnbiased            = unbiasedInterruptTime()
	// watchedAddresses 是最近一次系统通知网络接口或地址变化后读到的地址，订阅前为 nil
	watchedAddresses atomic.Pointer[string]
	// networkCallback 是全部订阅共用的系统回调，创建后不能释放
	networkCallback = sync.OnceValue(func() uintptr {
		var mu sync.Mutex
		return windows.NewCallback(func(_, _ uintptr, _ uint32) uintptr {
			mu.Lock()
			defer mu.Unlock()
			if addresses, ok := networkAddresses(); ok {
				watchedAddresses.Store(&addresses)
			}
			return 0
		})
	})
	// networkWatch 是当前的订阅，count 为仍在使用它的服务数，handles 中订阅失败的一项为 0
	// 系统回调不取得 mu，注销时等待回调结束不会死锁；系统在回调之后才写入句柄，handles 的地址不能改变
	networkWatch struct {
		mu      sync.Mutex
		count   int
		handles [2]windows.Handle
	}
)

// WatchNetwork 订阅系统的 IPv4 网络接口变化与地址变化通知，返回的函数注销订阅；订阅失败时不判断网络变化
// 网卡不断开、只有地址变化时系统只发送地址变化通知；接口变化的订阅立即回调一次，读取当前的地址
func WatchNetwork() (stop func()) {
	networkWatch.mu.Lock()
	defer networkWatch.mu.Unlock()
	if networkWatch.count++; networkWatch.count == 1 {
		_ = windows.NotifyIpInterfaceChange(windows.AF_INET, networkCallback(), nil, true, &networkWatch.handles[0])
		_ = windows.NotifyUnicastIpAddressChange(windows.AF_INET, networkCallback(), nil, false, &networkWatch.handles[1])
	}
	return sync.OnceFunc(func() {
		networkWatch.mu.Lock()
		defer networkWatch.mu.Unlock()
		if networkWatch.count--; networkWatch.count > 0 {
			return
		}
		for _, handle := range networkWatch.handles {
			if handle != 0 {
				_ = windows.CancelMibChangeNotify2(handle)
			}
		}
		networkWatch.handles = [2]windows.Handle{}
	})
}

// currentAddresses 返回最近一次通知后读到的本机地址
func currentAddresses() (string, bool) {
	if addresses := watchedAddresses.Load(); addresses != nil {
		return *addresses, true
	}
	return "", false
}

// enabledAddress 返回 address 是否在已启用的网卡上，读取失败时返回 true；网线拔出后 Windows 的路由仍指向原来的网卡
func enabledAddress(address net.IP) bool {
	interfaces, err := net.Interfaces()
	if err != nil {
		return true
	}
	for _, item := range interfaces {
		if item.Flags&net.FlagUp == 0 {
			continue
		}
		addresses, err := item.Addrs()
		if err != nil {
			return true
		}
		if slices.ContainsFunc(addresses, func(found net.Addr) bool {
			network, ok := found.(*net.IPNet)
			return ok && network.IP.Equal(address)
		}) {
			return true
		}
	}
	return false
}

// unbiasedInterruptTime 返回开机后不含睡眠的时长；Go 的单调时钟在 Windows 上含睡眠
func unbiasedInterruptTime() time.Duration {
	var ticks uint64
	_, _, _ = queryUnbiasedInterruptTime.Call(uintptr(unsafe.Pointer(&ticks)))
	return time.Duration(ticks) * 100
}

// awakeTime 返回进程启动后不含睡眠的时长
func awakeTime() time.Duration {
	return unbiasedInterruptTime() - startedUnbiased
}
