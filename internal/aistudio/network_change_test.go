package aistudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	stdhttp "net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/http2"
)

// networkChanges 是让现有连接不再接新请求的两种情况
var networkChanges = map[string]func(*resendServer){
	"本机地址变化": (*resendServer).move,
	"睡眠醒来":   func(server *resendServer) { server.sleep(time.Hour) },
}

// TestNetworkChangeUsesNewConnection 网络变化或睡眠醒来后第一个请求立即用新连接，不等已断开的旧连接
func TestNetworkChangeUsesNewConnection(t *testing.T) {
	for name, change := range networkChanges {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{}
				transport := server.transport(t, echo)
				if _, _, err := fetch(t.Context(), transport, ""); err != nil {
					t.Fatal(err)
				}
				server.silence()
				change(server)
				body, elapsed, err := fetch(t.Context(), transport, "正文")
				if err != nil || body != "正文完成" || elapsed != 0 || len(server.dials) != 2 {
					t.Errorf("读到 %q、%v，用时 %v，建立了 %d 条连接", body, err, elapsed, len(server.dials))
				}
			})
		})
	}
}

// TestNetworkChangeFailsWaitingRequest 正在等响应的请求在变化后一次检查间隔加 firefoxPingTimeout 内以连接断开失败
func TestNetworkChangeFailsWaitingRequest(t *testing.T) {
	for name, change := range networkChanges {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{}
				transport := server.transport(t, echo)
				if _, _, err := fetch(t.Context(), transport, ""); err != nil {
					t.Fatal(err)
				}
				server.silence()
				time.AfterFunc(2500*time.Millisecond, func() { change(server) })
				_, elapsed, err := fetch(t.Context(), transport, "正文")
				if want := 3*time.Second + firefoxPingTimeout; err == nil || elapsed != want {
					t.Errorf("错误为 %v，用时 %v，应为 %v", err, elapsed, want)
				}
			})
		})
	}
}

// TestNetworkChangeKeepsStream 正在接收响应的连接在网络变化后读完全部内容才发送 GOAWAY 并关闭，之后的请求用新连接；距上次收到数据不足 networkIdleThreshold 时不发送 PING
func TestNetworkChangeKeepsStream(t *testing.T) {
	const length = 30 * time.Second
	for name, test := range map[string]struct {
		interval time.Duration
		frames   []string
	}{"每秒一段": {time.Second, []string{"PING", "GOAWAY"}}, "每 0.1 秒一段": {100 * time.Millisecond, []string{"GOAWAY"}}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{}
				transport := server.transport(t, func(writer stdhttp.ResponseWriter, _ *stdhttp.Request) {
					for range length / test.interval {
						_, _ = io.WriteString(writer, "段")
						writer.(stdhttp.Flusher).Flush()
						time.Sleep(test.interval)
					}
				})
				time.AfterFunc(5550*time.Millisecond, func() {
					server.move()
					go func() { _, _, _ = fetch(t.Context(), transport, "") }()
				})
				body, _, err := fetch(t.Context(), transport, "")
				if want := int(length/test.interval) * len("段"); err != nil || len(body) != want {
					t.Errorf("读到 %d 字节、%v，应为 %d", len(body), err, want)
				}
				ended := time.Now()
				time.Sleep(time.Minute)
				frames, at := server.dials[0].frames()
				if len(server.dials) != 2 || !slices.Equal(frames, test.frames) || at[len(at)-1].Before(ended) {
					t.Errorf("建立了 %d 条连接，旧连接上发出 %v，时刻 %v，响应结束于 %v", len(server.dials), frames, at, ended)
				}
			})
		})
	}
}

// TestNetworkChangeClosesIdleConnection 没有请求的连接在网络变化后依次发送 PING 与 GOAWAY 并立即关闭，刚收到过数据时只发送 GOAWAY
func TestNetworkChangeClosesIdleConnection(t *testing.T) {
	for idle, want := range map[time.Duration][]string{time.Second: {"PING", "GOAWAY"}, 100 * time.Millisecond: {"GOAWAY"}} {
		t.Run(idle.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{}
				transport := server.transport(t, echo)
				for range 2 {
					if _, _, err := fetch(t.Context(), transport, "正文"); err != nil {
						t.Fatal(err)
					}
					time.Sleep(idle)
					server.move()
				}
				if frames, _ := server.dials[0].frames(); !slices.Equal(frames, want) {
					t.Errorf("旧连接上发出 %v，应为 %v", frames, want)
				}
			})
		})
	}
}

// TestNetworkUnchangedKeepsConnection 本机地址与睡眠时长不变时一直使用同一条连接
func TestNetworkUnchangedKeepsConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{address: "以太网 192.0.2.1"}
		transport := server.transport(t, echo)
		for range 20 {
			if _, _, err := fetch(t.Context(), transport, "正文"); err != nil {
				t.Fatal(err)
			}
			time.Sleep(30 * time.Second)
		}
		if len(server.dials) != 1 {
			t.Errorf("建立了 %d 条连接，应为 1", len(server.dials))
		}
	})
}

// TestOutageKeepsRequests 断网后以原来的地址恢复，正在接收与正在等的响应都在上游重传后收完；期间后台一直在发可重发的请求
func TestOutageKeepsRequests(t *testing.T) {
	const local, virtual, tunnel = "以太网 192.0.2.1", "vEthernet 172.16.0.1", "TUN 198.18.0.1"
	for name, network := range map[string]struct{ address, route, left, leftRoute string }{
		"只有一块网卡":  {local, "192.0.2.1", "", ""},
		"另有虚拟网卡":  {local + "\n" + virtual, "192.0.2.1", virtual, ""},
		"经虚拟网卡代理": {tunnel + "\n" + local, "198.18.0.1", tunnel, "198.18.0.1"},
	} {
		for _, length := range []time.Duration{2 * time.Second, 10 * time.Second, 19 * time.Second} {
			for scene, before := range map[string]string{"流式途中": "前半", "等响应": ""} {
				t.Run(fmt.Sprintf("%s/%v/%s", name, length, scene), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						server := &resendServer{address: network.address, route: network.route}
						transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
							if request.Method == stdhttp.MethodGet {
								return
							}
							_, _ = io.WriteString(writer, before)
							if before != "" {
								writer.(stdhttp.Flusher).Flush()
							}
							time.Sleep(3 * time.Second)
							_, _ = io.WriteString(writer, "后半")
						})
						if _, _, err := fetch(t.Context(), transport, ""); err != nil {
							t.Fatal(err)
						}
						// 上游重传的间隔随断网时长增加，恢复后最晚再过同样的时长送达
						time.AfterFunc(time.Second, func() {
							time.AfterFunc(length, server.unplug(network.left, network.leftRoute, length))
						})
						started := time.Now()
						ctx, stop := context.WithCancel(t.Context())
						var background sync.WaitGroup
						background.Go(func() {
							for ctx.Err() == nil {
								time.Sleep(500 * time.Millisecond)
								_, _, _ = fetch(withResend(ctx), transport, "")
							}
						})
						body, _, err := fetch(t.Context(), transport, "正文")
						if want := max(3*time.Second, time.Second+2*length); body != before+"后半" || err != nil || time.Since(started) != want {
							t.Errorf("读到 %q，错误 %v，用时 %v，应为 %v", body, err, time.Since(started), want)
						}
						stop()
						background.Wait()
					})
				})
			}
		}
	}
}

// TestIdleConnectionSilent 闲置后静默断开的连接上，不能重发的请求在 PING 之后 firefoxPingTimeout 失败，用时与闲置多久无关
func TestIdleConnectionSilent(t *testing.T) {
	for _, idle := range []time.Duration{0, 10 * time.Second, 20 * time.Second, 30 * time.Second} {
		t.Run(idle.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{address: "以太网 192.0.2.1", route: "192.0.2.1"}
				transport := server.transport(t, echo)
				if _, _, err := fetch(t.Context(), transport, ""); err != nil {
					t.Fatal(err)
				}
				time.Sleep(idle)
				server.silence()
				var other sync.WaitGroup
				other.Go(func() {
					if _, _, err := fetch(withResend(t.Context()), transport, ""); err != nil {
						t.Error(err)
					}
				})
				_, elapsed, err := fetch(t.Context(), transport, "正文")
				if want := replyCheckDelay + firefoxPingTimeout; !errors.Is(err, errConnSilent) || elapsed != want {
					t.Errorf("错误 %v，用时 %v，应为 %v", err, elapsed, want)
				}
				other.Wait()
			})
		})
	}
}

// generate 发送一个生成请求并返回正文与总时长
func generate(ctx context.Context, transport *browserRoundTripper) (string, time.Duration, error) {
	request, err := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodPost, "https://example.test/GenerateContent", strings.NewReader("正文"))
	if err != nil {
		return "", 0, err
	}
	started := time.Now()
	response, err := transport.RoundTrip(request)
	if err != nil {
		return "", time.Since(started), err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	return string(data), time.Since(started), err
}

// TestGenerateAfterIdleSilent 闲置后全部连接静默断开时，单独一个生成请求在 firefoxPingTimeout 失败，此时新连接已建好；其他账户的下一个请求在 replyCheckTimeout 后改用新连接
func TestGenerateAfterIdleSilent(t *testing.T) {
	for _, idle := range []time.Duration{12 * time.Second, 30 * time.Second, 45 * time.Second} {
		t.Run(idle.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{address: "以太网 192.0.2.1", route: "192.0.2.1"}
				transport, other := server.transport(t, echo), server.transport(t, echo)
				other.pool.network = transport.pool.network
				server.dial = dialInSecond
				var warm sync.WaitGroup
				for _, one := range []*browserRoundTripper{transport, transport, transport, other, other, other} {
					warm.Go(func() {
						if _, _, err := fetch(t.Context(), one, ""); err != nil {
							t.Error(err)
						}
					})
				}
				warm.Wait()
				server.dial = nil
				time.Sleep(idle)
				server.silence()
				if _, elapsed, err := generate(t.Context(), transport); !errors.Is(err, errConnSilent) || elapsed != firefoxPingTimeout {
					t.Errorf("错误 %v，用时 %v，应为 %v", err, elapsed, firefoxPingTimeout)
				}
				if body, elapsed, err := generate(t.Context(), transport); body != "正文完成" || err != nil || elapsed != 0 {
					t.Errorf("同账户重试读到 %q，错误 %v，用时 %v", body, err, elapsed)
				}
				if body, elapsed, err := generate(t.Context(), other); body != "正文完成" || err != nil || elapsed != replyCheckTimeout {
					t.Errorf("其他账户读到 %q，错误 %v，用时 %v，应为 %v", body, err, elapsed, replyCheckTimeout)
				}
			})
		})
	}
}

// streams 返回连接上收到的请求数
func (conn *silentConn) streams() (count int) {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	for offset := len(http2.ClientPreface); offset+9 <= len(conn.received); {
		header := conn.received[offset : offset+9]
		if http2.FrameType(header[3]) == http2.FrameHeaders {
			count++
		}
		offset += 9 + int(header[0])<<16 + int(header[1])<<8 + int(header[2])
	}
	return count
}

// TestGenerateAfterSilentPreflight 闲置后全部连接静默断开时，生成请求的 CORS 预检在 replyCheckTimeout 后换连接重发，生成请求等其余连接验证完再发，不落在断开的连接上；新建的每条连接都有请求使用
func TestGenerateAfterSilentPreflight(t *testing.T) {
	for _, count := range []int{1, 3} {
		t.Run(fmt.Sprintf("预热 %d 个请求", count), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{address: "以太网 192.0.2.1", route: "192.0.2.1", dial: dialInSecond}
				var mu sync.Mutex
				var methods []string
				transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
					mu.Lock()
					methods = append(methods, request.Method)
					mu.Unlock()
					writer.Header().Set("Access-Control-Allow-Methods", stdhttp.MethodPost)
					writer.Header().Set("Access-Control-Allow-Headers", "x-goog-api-key")
					echo(writer, request)
				})
				ask := func() (time.Duration, error) {
					request, err := stdhttp.NewRequestWithContext(t.Context(), stdhttp.MethodPost, "https://example.test/GenerateContent", strings.NewReader("正文"))
					if err != nil {
						return 0, err
					}
					request.Header.Set("Origin", "https://page.test")
					request.Header.Set("X-Goog-Api-Key", "key")
					started := time.Now()
					response, err := transport.RoundTrip(request)
					if err != nil {
						return time.Since(started), err
					}
					return time.Since(started), response.Body.Close()
				}
				var warm sync.WaitGroup
				for range count {
					warm.Go(func() {
						if _, err := ask(); err != nil {
							t.Error(err)
						}
					})
				}
				warm.Wait()
				server.dial = nil
				time.Sleep(12 * time.Second)
				server.silence()
				before := len(server.dials)
				methods = nil
				if elapsed, err := ask(); err != nil || elapsed > 2*replyCheckTimeout {
					t.Errorf("错误 %v，用时 %v，应不超过 %v", err, elapsed, 2*replyCheckTimeout)
				}
				time.Sleep(replyCheckTimeout)
				if !slices.Equal(methods, []string{stdhttp.MethodOptions, stdhttp.MethodPost}) {
					t.Errorf("上游依次收到 %v，应为 OPTIONS、POST", methods)
				}
				for index, conn := range server.dials[before:] {
					if conn.streams() == 0 {
						t.Errorf("新建的第 %d 条连接没有请求使用", index+1)
					}
				}
			})
		})
	}
}

// TestGenerateJoinsCheck 同一连接上可重发的请求 replyCheckDelay 没有响应、检查已写出 PING 还在等应答时，生成请求立即发出，不等它，也不再写第二个 PING
func TestGenerateJoinsCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{address: "以太网 192.0.2.1", route: "192.0.2.1"}
		arrived := make(chan time.Time, 1)
		var slow atomic.Bool
		transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
			if request.Method == stdhttp.MethodPost {
				arrived <- time.Now()
			} else if slow.Load() {
				time.Sleep(10 * time.Second)
			}
			echo(writer, request)
		})
		if _, _, err := fetch(t.Context(), transport, ""); err != nil {
			t.Fatal(err)
		}
		time.Sleep(12 * time.Second)
		slow.Store(true)
		server.dials[0].delay.Store(int64(time.Second))
		waiting := make(chan error, 1)
		go func() {
			_, _, err := fetch(withResend(t.Context()), transport, "")
			waiting <- err
		}()
		time.Sleep(replyCheckDelay)
		synctest.Wait()
		started := time.Now()
		if body, _, err := generate(t.Context(), transport); body != "正文完成" || err != nil {
			t.Fatalf("读到 %q，错误 %v", body, err)
		}
		if waited := (<-arrived).Sub(started); waited != 0 {
			t.Errorf("生成请求等了 %v 才发出", waited)
		}
		if frames, _ := server.dials[0].frames(); len(frames) != 1 {
			t.Errorf("发出 %v，应只有一个 PING", frames)
		}
		if err := <-waiting; err != nil {
			t.Error(err)
		}
	})
}

// TestGenerateAfterIdleAlive 闲置的连接仍通时生成请求立即发出并只发一次；回答在 replyCheckDelay 内开始时不发 PING，否则发一次
// PING 在请求发出 replyCheckDelay 后发出，应答在请求发出 firefoxPingTimeout 内送达时请求在原连接上完成，晚于它时连接关闭、请求在 firefoxPingTimeout 以连接没有回应失败
func TestGenerateAfterIdleAlive(t *testing.T) {
	for name, test := range map[string]struct {
		idle, delay, answer time.Duration
		pings               int
		silent              bool
	}{
		"安静不满十秒":    {9 * time.Second, 0, 20 * time.Second, 0, false},
		"回答三秒内开始":   {30 * time.Second, 0, time.Second, 0, false},
		"安静十秒以上":    {30 * time.Second, 0, 20 * time.Second, 1, false},
		"应答晚四秒":     {30 * time.Second, 4 * time.Second, 20 * time.Second, 1, false},
		"应答晚四点九秒":   {30 * time.Second, 4900 * time.Millisecond, 20 * time.Second, 1, false},
		"应答晚七秒":     {30 * time.Second, 7 * time.Second, 20 * time.Second, 1, true},
		"应答与回答都慢":   {30 * time.Second, 4 * time.Second, 40 * time.Second, 1, false},
		"应答晚七秒且回答慢": {30 * time.Second, 7 * time.Second, 40 * time.Second, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{address: "以太网 192.0.2.1", route: "192.0.2.1"}
				transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
					if request.Method == stdhttp.MethodPost {
						time.Sleep(test.answer)
					}
					echo(writer, request)
				})
				if _, _, err := fetch(t.Context(), transport, ""); err != nil {
					t.Fatal(err)
				}
				time.Sleep(test.idle)
				server.dials[0].delay.Store(int64(test.delay))
				body, elapsed, err := generate(t.Context(), transport)
				switch {
				case test.silent:
					if !errors.Is(err, errConnSilent) || elapsed != firefoxPingTimeout || server.requests.Load() != 2 {
						t.Errorf("读到 %q，错误 %v，用时 %v，上游收到 %d 个请求，应在 %v 以连接没有回应失败", body, err, elapsed, server.requests.Load(), firefoxPingTimeout)
					}
				case body != "正文完成" || err != nil || elapsed < test.answer || elapsed > test.answer+test.delay || server.requests.Load() != 2:
					t.Errorf("读到 %q，错误 %v，用时 %v，上游收到 %d 个请求", body, err, elapsed, server.requests.Load())
				}
				frames, _ := server.dials[0].frames()
				if pings := len(slices.DeleteFunc(frames, func(frame string) bool { return frame != "PING" })); pings != test.pings {
					t.Errorf("发出 %d 个 PING，应为 %d", pings, test.pings)
				}
			})
		})
	}
}

// failingWrite 是写入在 gate 关闭后失败的连接
type failingWrite struct {
	net.Conn
	gate chan struct{}
}

func (conn failingWrite) Write([]byte) (int, error) {
	<-conn.gate
	return 0, errors.New("写入失败")
}

func (failingWrite) Close() error { return nil }

// TestQueuedWritesAfterFailure 连接上排队的几段数据中第一段写入失败后，队列清空、不再算作有数据没发完
func TestQueuedWritesAfterFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		conn := &wireConn{Conn: failingWrite{gate: gate}, received: &receivedTimes{}}
		for _, part := range []string{"第一段", "第二段", "第三段"} {
			_, _ = conn.Write([]byte(part))
		}
		close(gate)
		synctest.Wait()
		conn.mu.Lock()
		size := conn.size
		conn.mu.Unlock()
		if size != 0 || conn.sending() {
			t.Errorf("写入失败后还剩 %d 字节，sending 为 %v", size, conn.sending())
		}
	})
}

// TestOutageAfterIdle 连接闲置后断网，断网途中先发出可重发的请求、后发出不能重发的请求，恢复后等到上游重传的数据送达
func TestOutageAfterIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const length = 20 * time.Second
		server := &resendServer{address: "以太网 192.0.2.1", route: "192.0.2.1"}
		transport := server.transport(t, echo)
		if _, _, err := fetch(t.Context(), transport, ""); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		time.AfterFunc(length, server.unplug("", "", length))
		var other sync.WaitGroup
		other.Go(func() { _, _, _ = fetch(withResend(t.Context()), transport, "") })
		time.Sleep(15 * time.Second)
		body, elapsed, err := fetch(t.Context(), transport, "正文")
		if want := 2*length - 15*time.Second; body != "正文完成" || err != nil || elapsed != want {
			t.Errorf("读到 %q，错误 %v，用时 %v，应为 %v", body, err, elapsed, want)
		}
		other.Wait()
	})
}

// TestOutageRecovery 断网恢复后的第一个请求：地址没变而旧连接仍通时继续用它，不通时在 replyCheckTimeout 后用新连接，地址变了时立即用新连接
func TestOutageRecovery(t *testing.T) {
	for name, test := range map[string]struct {
		silent, moved bool
		elapsed       time.Duration
		dials         int
	}{
		"地址没变，旧连接仍通": {false, false, 0, 1},
		"地址没变，旧连接不通": {true, false, replyCheckTimeout, 2},
		"地址变了":       {true, true, 0, 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{address: "以太网 192.0.2.1", route: "192.0.2.1"}
				transport := server.transport(t, echo)
				if _, _, err := fetch(t.Context(), transport, ""); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				restore := server.unplug("", "", 0)
				transport.pool.followNetwork()
				time.Sleep(10 * time.Second)
				if test.silent {
					server.silence()
				}
				restore()
				synctest.Wait()
				if frames, _ := server.dials[0].frames(); len(frames) != 0 {
					t.Errorf("断网期间发出 %v", frames)
				}
				if test.moved {
					server.move()
				}
				_, elapsed, err := fetch(t.Context(), transport, "正文")
				if err != nil || elapsed != test.elapsed || len(server.dials) != test.dials {
					t.Errorf("错误 %v，用时 %v，建立了 %d 条连接", err, elapsed, len(server.dials))
				}
			})
		})
	}
}

// TestAddressRemoved 访问外网所用的地址不变时，另一个地址消失或重新出现都继续使用原来的连接；改用另一个地址时换新连接，包括地址恢复成原来那几个的时候
func TestAddressRemoved(t *testing.T) {
	const wired, wireless = "192.0.2.1", "198.51.100.1"
	const both = "WLAN 198.51.100.1\n以太网 192.0.2.1"
	type state struct{ address, route string }
	for name, test := range map[string]struct {
		states []state
		dials  int
	}{
		"出口不变":       {[]state{{both, wired}, {"以太网 192.0.2.1", wired}}, 1},
		"出口改变":       {[]state{{both, wired}, {"WLAN 198.51.100.1", wireless}}, 2},
		"地址恢复而出口不变":  {[]state{{both, wired}, {"以太网 192.0.2.1", wired}, {both, wired}}, 1},
		"地址恢复而出口改变":  {[]state{{both, wireless}, {"WLAN 198.51.100.1", wireless}, {both, wired}}, 2},
		"出口断开后恢复原来的": {[]state{{both, wired}, {"WLAN 198.51.100.1", wireless}, {both, wired}}, 3},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{address: test.states[0].address, route: test.states[0].route}
				transport := server.transport(t, echo)
				for _, state := range test.states {
					server.mu.Lock()
					server.address, server.route = state.address, state.route
					server.mu.Unlock()
					if _, _, err := fetch(t.Context(), transport, ""); err != nil {
						t.Fatal(err)
					}
				}
				if len(server.dials) != test.dials {
					t.Errorf("建立了 %d 条连接，应为 %d", len(server.dials), test.dials)
				}
			})
		})
	}
}
