package aistudio

import (
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// networkCheckInterval 是请求等待响应头期间判断网络变化的间隔
	networkCheckInterval = time.Second
	// networkIdleThreshold 是网络变化时向连接发送 PING 所需的最短空闲时长，与 Firefox 相同
	networkIdleThreshold = 500 * time.Millisecond
	// sleepThreshold 是判为电脑睡眠过的最短时长
	sleepThreshold = 5 * time.Second
)

// networkMonitor 在需要时判断本机是否断网、是否换了网络，电脑是否睡眠过
// 约束：mu 保护全部字段
type networkMonitor struct {
	// addresses 返回已启用网卡的名称与 IPv4 地址以及是否已读到，route 返回访问外网所用的本机地址，slept 返回电脑累计的睡眠时长
	addresses func() (string, bool)
	route     func() string
	slept     func() time.Duration
	mu        sync.Mutex
	// known 表示 last 是读到过的地址，lastRoute 是当时访问外网所用的地址
	known           bool
	last, lastRoute string
	lastSlept       time.Duration
	// offline 表示断网，epoch 是换网络与睡眠醒来的次数
	offline bool
	epoch   uint64
	// silentAt 是最近一次因没有回应而关闭的连接发出 PING 的时刻，为 uptime，0 表示没有过
	silentAt atomic.Int64
	// seen 是最近一次读到的地址
	seen string
}

// localNetwork 是全部账户共用的网络状态
var localNetwork = &networkMonitor{addresses: currentAddresses, route: outboundAddress, slept: sleptTime}

// current 返回换网络与睡眠醒来的次数以及现在是否断网
// 没有到外网的路由时为断网，恢复后再与断网前比较；出现新的地址，或地址减少并且访问外网改用另一个地址时为换了网络
func (monitor *networkMonitor) current() (epoch uint64, offline bool) {
	monitor.mu.Lock()
	defer monitor.mu.Unlock()
	addresses, ok := monitor.addresses()
	changed := false
	if ok && (!monitor.known || monitor.offline || addresses != monitor.last || addresses != monitor.seen) {
		monitor.seen = addresses
		route := monitor.route()
		if monitor.offline = route == "" && monitor.lastRoute != ""; monitor.offline {
			return monitor.epoch, true
		}
		changed = monitor.known && (route != monitor.lastRoute || appeared(monitor.last, addresses))
		if !monitor.known || changed {
			monitor.known, monitor.last, monitor.lastRoute = true, addresses, route
		}
	}
	slept := monitor.slept()
	if changed || slept-monitor.lastSlept > sleepThreshold {
		monitor.epoch++
	}
	monitor.lastSlept = slept
	return monitor.epoch, false
}

// appeared 返回 after 中是否有 before 没有的地址
func appeared(before, after string) bool {
	known := strings.Split(before, "\n")
	return slices.ContainsFunc(strings.Split(after, "\n"), func(address string) bool { return address != "" && !slices.Contains(known, address) })
}

// outboundAddress 返回访问外网所用的本机地址，没有到外网的路由或它所在的网卡已断开时为空；只查询路由，不发送数据
// 约束：网线拔出后 Windows 的路由仍指向原来的网卡，因此要核对网卡是否启用
func outboundAddress() string {
	for _, target := range []string{"8.8.8.8:53", "[2001:4860:4860::8888]:53"} {
		conn, err := net.Dial("udp", target)
		if err != nil {
			continue
		}
		address := conn.LocalAddr().(*net.UDPAddr).IP
		_ = conn.Close()
		if enabledAddress(address) {
			return address.String()
		}
	}
	return ""
}

// enabledAddress 返回 address 是否在已启用的网卡上，读取失败时返回 true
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

// networkAddresses 返回已启用的非回环网卡名称与 IPv4 地址，读取失败时第二个值为 false
// 范围与 Firefox 在 Windows 上触发网络变化的范围相同：不含 VMware 的 VMnet 网卡，IPv6 地址变化不计
func networkAddresses() (string, bool) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", false
	}
	var found []string
	for _, item := range interfaces {
		if item.Flags&net.FlagUp == 0 || item.Flags&net.FlagLoopback != 0 || strings.Contains(item.Name, "VMnet") {
			continue
		}
		addresses, err := item.Addrs()
		if err != nil {
			return "", false
		}
		for _, address := range addresses {
			if network, ok := address.(*net.IPNet); ok && network.IP.To4() != nil {
				found = append(found, item.Name+" "+network.IP.String())
			}
		}
	}
	slices.Sort(found)
	return strings.Join(found, "\n"), true
}

// startedAt 是进程启动的时刻
var startedAt = time.Now()

// sleptTime 返回进程启动后电脑累计的睡眠时长，系统时间被调整时含调整量
func sleptTime() time.Duration {
	return time.Now().Round(0).Sub(startedAt.Round(0)) - awakeTime()
}
