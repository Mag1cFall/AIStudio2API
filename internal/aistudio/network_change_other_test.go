//go:build !windows

package aistudio

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// watchInterfaces 让 transport 按 read 读到的网卡地址与上游的 route 判断网络变化
func watchInterfaces(transport *browserRoundTripper, read func() (string, bool)) {
	reader := &interfaceReader{read: read}
	route := transport.pool.network.route
	transport.pool.network.addresses = func() (string, bool) { return reader.addresses(route()), true }
}

// TestInterfaceChangeUsesNewConnection 开着 VPN 时访问外网所用的地址不变，网卡的地址变化后第一个请求仍立即用新连接
func TestInterfaceChangeUsesNewConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{route: "172.19.0.1"}
		transport := server.transport(t, echo)
		var interfaces atomic.Value
		interfaces.Store("rmnet_data3 192.0.2.29\ntun0 172.19.0.1")
		watchInterfaces(transport, func() (string, bool) { return interfaces.Load().(string), true })
		if _, _, err := fetch(t.Context(), transport, ""); err != nil {
			t.Fatal(err)
		}
		server.silence()
		interfaces.Store("tun0 172.19.0.1\nwlan0 198.51.100.4")
		body, elapsed, err := fetch(t.Context(), transport, "正文")
		if err != nil || body != "正文完成" || elapsed != 0 || len(server.dials) != 2 {
			t.Errorf("读到 %q、%v，用时 %v，建立了 %d 条连接", body, err, elapsed, len(server.dials))
		}
	})
}

// TestInterfaceReadHangs 读取网卡一直不返回时，请求最多等一次 interfaceReadWait，只有一次读取在进行，连接照常复用，访问外网改用另一个地址时仍换新连接
func TestInterfaceReadHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{route: "192.0.2.4"}
		transport := server.transport(t, echo)
		released := make(chan struct{})
		defer close(released)
		var reads atomic.Int32
		watchInterfaces(transport, func() (string, bool) {
			if reads.Add(1) > 1 {
				<-released
			}
			return "wlan0 192.0.2.4", true
		})
		var waited time.Duration
		send := func() {
			t.Helper()
			body, elapsed, err := fetch(t.Context(), transport, "正文")
			if waited += elapsed; err != nil || body != "正文完成" {
				t.Fatalf("读到 %q、%v", body, err)
			}
		}
		for range 5 {
			send()
		}
		if waited != interfaceReadWait || reads.Load() != 2 || len(server.dials) != 1 {
			t.Errorf("共等 %v，应为 %v；读取 %d 次，应为 2；建立了 %d 条连接，应为 1", waited, interfaceReadWait, reads.Load(), len(server.dials))
		}
		server.mu.Lock()
		server.route = "198.51.100.4"
		server.mu.Unlock()
		if send(); len(server.dials) != 2 || waited != interfaceReadWait {
			t.Errorf("换网络后建立了 %d 条连接，应为 2；共等 %v", len(server.dials), waited)
		}
	})
}
