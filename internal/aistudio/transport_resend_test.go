package aistudio

import (
	"context"
	"errors"
	"io"
	"net"
	stdhttp "net/http"
	"net/http/httptrace"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/http2"
)

// silentConn 是可以静默的服务端连接：静默后收到的数据丢弃、写出的数据不送达，连接不关闭
// delay 不为零时下一次写出的数据晚这么久送达
// 断网期间两端的数据都留在本端，恢复后再送达
type silentConn struct {
	net.Conn
	silent atomic.Bool
	delay  atomic.Int64
	// mu 保护以下字段
	mu sync.Mutex
	// outage 不为 nil 时表示断网，恢复时关闭；held 是断网期间客户端发出的数据
	outage chan struct{}
	held   []byte
	// received 是客户端发来的字节，times 是每次读到数据后的总长度与时刻
	received []byte
	times    []receivedAt
}

type receivedAt struct {
	length int
	at     time.Time
}

// frames 返回客户端在连接上发出的 PING（不含应答）与 GOAWAY 帧，按先后排列
func (conn *silentConn) frames() (names []string, at []time.Time) {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	for offset := len(http2.ClientPreface); offset+9 <= len(conn.received); {
		header := conn.received[offset : offset+9]
		offset += 9 + int(header[0])<<16 + int(header[1])<<8 + int(header[2])
		kind := http2.FrameType(header[3])
		if kind != http2.FrameGoAway && (kind != http2.FramePing || header[4] != 0) {
			continue
		}
		names = append(names, kind.String())
		index := slices.IndexFunc(conn.times, func(read receivedAt) bool { return read.length >= offset })
		at = append(at, conn.times[index].at)
	}
	return names, at
}

// unplug 让连接断网，返回恢复的函数
func (conn *silentConn) unplug() (restore func()) {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	outage := make(chan struct{})
	conn.outage = outage
	return func() {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		conn.outage = nil
		close(outage)
		// 唤醒正在等客户端数据的读取，送达断网期间留下的数据
		_ = conn.Conn.SetReadDeadline(time.Now())
	}
}

func (conn *silentConn) Read(buffer []byte) (int, error) {
	for {
		conn.mu.Lock()
		if conn.outage == nil && len(conn.held) > 0 {
			read := copy(buffer, conn.held)
			conn.held = conn.held[read:]
			conn.mu.Unlock()
			return read, nil
		}
		conn.mu.Unlock()
		read, err := conn.Conn.Read(buffer)
		conn.mu.Lock()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			_ = conn.Conn.SetReadDeadline(time.Time{})
			conn.mu.Unlock()
			continue
		}
		if conn.outage != nil && err == nil {
			conn.held = append(conn.held, buffer[:read]...)
			conn.mu.Unlock()
			continue
		}
		conn.received = append(conn.received, buffer[:read]...)
		conn.times = append(conn.times, receivedAt{len(conn.received), time.Now()})
		conn.mu.Unlock()
		if err != nil || !conn.silent.Load() {
			return read, err
		}
	}
}

func (conn *silentConn) Write(buffer []byte) (int, error) {
	if conn.silent.Load() {
		return len(buffer), nil
	}
	conn.mu.Lock()
	outage := conn.outage
	conn.mu.Unlock()
	if outage != nil {
		<-outage
	}
	time.Sleep(time.Duration(conn.delay.Swap(0)))
	return conn.Conn.Write(buffer)
}

// resendServer 是内存中的 HTTP/2 上游，dials 为已建立的连接，requests 为收到的请求数
// 约束：mu 保护 dials、address、route、offline 与 slept
type resendServer struct {
	// http2 是上游的 HTTP/2 设置
	http2    http2.Server
	mu       sync.Mutex
	dials    []*silentConn
	requests atomic.Int32
	// address 与 route 是客户端读到的本机地址与访问外网所用的地址，slept 是累计睡眠时长；offline 表示断网，建连立即失败
	address, route string
	offline        bool
	slept          time.Duration
	// dial 不为 nil 时在建立第 n 条连接（从 1 开始）前调用，返回错误则这次建连失败
	dial func(ctx context.Context, n int) error
}

// transport 返回连接 handler 的浏览器传输，测试结束时关闭全部连接并等连接上的后台写入结束
func (server *resendServer) transport(t *testing.T, handler stdhttp.HandlerFunc) *browserRoundTripper {
	t.Helper()
	roundTripper, err := newBrowserRoundTripper("")
	if err != nil {
		t.Fatal(err)
	}
	transport := roundTripper.(*browserRoundTripper)
	transport.pool.network = &networkMonitor{addresses: func() (string, bool) {
		server.mu.Lock()
		defer server.mu.Unlock()
		return server.address, true
	}, route: func() string {
		server.mu.Lock()
		defer server.mu.Unlock()
		return server.route
	}, slept: func() time.Duration {
		server.mu.Lock()
		defer server.mu.Unlock()
		return server.slept
	}}
	count := 0
	transport.pool.dial = func(ctx context.Context, _ string, _ bool, _ *connectionTiming) (net.Conn, error) {
		server.mu.Lock()
		count++
		n, offline := count, server.offline
		server.mu.Unlock()
		unreachable := &net.OpError{Op: "dial", Err: syscall.EHOSTUNREACH}
		if offline {
			return nil, unreachable
		}
		if server.dial != nil {
			if err := server.dial(ctx, n); err != nil {
				return nil, err
			}
		}
		client, remote := net.Pipe()
		conn := &silentConn{Conn: remote}
		server.mu.Lock()
		defer server.mu.Unlock()
		if server.offline {
			_ = remote.Close()
			return nil, unreachable
		}
		server.dials = append(server.dials, conn)
		go server.http2.ServeConn(conn, &http2.ServeConnOpts{Handler: stdhttp.HandlerFunc(func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
			server.requests.Add(1)
			handler(writer, request)
		})})
		return client, nil
	}
	t.Cleanup(func() {
		server.mu.Lock()
		server.offline = true
		dials := slices.Clone(server.dials)
		server.mu.Unlock()
		for _, conn := range dials {
			_ = conn.Close()
		}
		time.Sleep(time.Minute)
	})
	return transport
}

// move 更换客户端读到的本机地址
func (server *resendServer) move() {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.address += "以太网 192.0.2.2"
}

// unplug 让全部连接断网，本机地址变为 address、访问外网所用的地址变为 route；返回的函数恢复原来的地址与路由，上游重传的数据再过 lag 送达
func (server *resendServer) unplug(address, route string, lag time.Duration) (restore func()) {
	server.mu.Lock()
	defer server.mu.Unlock()
	before, beforeRoute := server.address, server.route
	server.address, server.route, server.offline = address, route, true
	var plugs []func()
	for _, conn := range server.dials {
		plugs = append(plugs, conn.unplug())
	}
	return func() {
		server.mu.Lock()
		server.address, server.route, server.offline = before, beforeRoute, false
		server.mu.Unlock()
		time.AfterFunc(lag, func() {
			for _, plug := range plugs {
				plug()
			}
		})
	}
}

// sleep 增加客户端读到的累计睡眠时长
func (server *resendServer) sleep(length time.Duration) {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.slept += length
}

// silence 让已建立的全部连接静默
func (server *resendServer) silence() {
	server.mu.Lock()
	defer server.mu.Unlock()
	for _, conn := range server.dials {
		conn.silent.Store(true)
	}
}

// fetch 发送一个请求并返回正文与从发出到收到响应头的时长
func fetch(ctx context.Context, transport *browserRoundTripper, body string) (string, time.Duration, error) {
	var reader io.Reader
	method := stdhttp.MethodGet
	if body != "" {
		reader, method = strings.NewReader(body), stdhttp.MethodPost
	}
	request, err := stdhttp.NewRequestWithContext(ctx, method, "https://example.test/", reader)
	if err != nil {
		return "", 0, err
	}
	started := time.Now()
	response, err := transport.RoundTrip(request)
	if err != nil {
		return "", time.Since(started), err
	}
	elapsed := time.Since(started)
	data, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	return string(data), elapsed, err
}

// dialInSecond 让每次建连用 1 秒，同时发出的请求因此各自建立连接
func dialInSecond(context.Context, int) error {
	time.Sleep(time.Second)
	return nil
}

func echo(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
	_, _ = io.Copy(writer, request.Body)
	_, _ = io.WriteString(writer, "完成")
}

// TestResendOnSilentConnection 连接静默断开时，同一连接上等待的请求一起换到新连接，正文完整重发
func TestResendOnSilentConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{}
		transport := server.transport(t, echo)
		ctx := withResend(t.Context())
		if _, _, err := fetch(ctx, transport, ""); err != nil {
			t.Fatal(err)
		}
		server.silence()
		started := time.Now()
		var group sync.WaitGroup
		for i := range 3 {
			group.Go(func() {
				time.Sleep(time.Duration(i) * time.Second)
				body, _, err := fetch(ctx, transport, "正文")
				if err != nil || body != "正文完成" {
					t.Errorf("第 %d 个请求返回 %q、%v", i, body, err)
				}
				if elapsed := time.Since(started); elapsed > replyCheckDelay+replyCheckTimeout+time.Second {
					t.Errorf("第 %d 个请求在连接断开 %v 后才完成", i, elapsed)
				}
			})
		}
		group.Wait()
		if got := server.requests.Load(); got != 4 {
			t.Errorf("上游共收到 %d 个请求，应为 4", got)
		}
	})
}

// TestResendDialsNewConnection 同一主机的几条连接一起断开时，重发建立新连接，不用池中其余的连接
func TestResendDialsNewConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{dial: dialInSecond}
		transport := server.transport(t, echo)
		ctx := withResend(t.Context())
		var group sync.WaitGroup
		for range 3 {
			group.Go(func() { _, _, _ = fetch(ctx, transport, "") })
		}
		group.Wait()
		if got := len(server.dials); got != 3 {
			t.Fatalf("建立了 %d 条连接，应为 3", got)
		}
		server.silence()
		if _, elapsed, err := fetch(ctx, transport, ""); err != nil || elapsed != replyCheckDelay+replyCheckTimeout+time.Second {
			t.Errorf("错误 %v，用时 %v", err, elapsed)
		}
	})
}

// TestResendWaitsForSlowReply 上游应答 PING 时一直等同一个请求，不重发
func TestResendWaitsForSlowReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{}
		transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
			time.Sleep(40 * time.Second)
			echo(writer, request)
		})
		body, elapsed, err := fetch(withResend(t.Context()), transport, "正文")
		if err != nil || body != "正文完成" || elapsed != 40*time.Second {
			t.Errorf("返回 %q、%v，用时 %v", body, err, elapsed)
		}
		if got := server.requests.Load(); got != 1 || len(server.dials) != 1 {
			t.Errorf("上游收到 %d 个请求、%d 条连接，应各为 1", got, len(server.dials))
		}
	})
}

// TestResendUsesLateReply 连接只是慢、应答晚于 replyCheckTimeout 时，原请求先收到响应就用它
func TestResendUsesLateReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{dial: func(ctx context.Context, n int) error {
			if n == 1 {
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		}}
		transport := server.transport(t, echo)
		ctx := withResend(t.Context())
		if _, _, err := fetch(ctx, transport, ""); err != nil {
			t.Fatal(err)
		}
		server.dials[0].delay.Store(int64(6 * time.Second))
		body, elapsed, err := fetch(ctx, transport, "正文")
		if err != nil || body != "正文完成" {
			t.Errorf("读到 %q、%v，用时 %v", body, err, elapsed)
		}
	})
}

// TestResendOnce 每个请求最多重发一次，再次断开时返回写明原因的错误
func TestResendOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{}
		transport := server.transport(t, func(_ stdhttp.ResponseWriter, request *stdhttp.Request) {
			server.silence()
			<-request.Context().Done()
		})
		_, elapsed, err := fetch(withResend(t.Context()), transport, "")
		if err == nil || !strings.Contains(err.Error(), "没有回应") {
			t.Errorf("错误为 %v", err)
		}
		if want := replyCheckDelay + replyCheckTimeout + replyCheckDelay + firefoxPingTimeout; elapsed != want {
			t.Errorf("用时 %v，应为 %v", elapsed, want)
		}
		if got := len(server.dials); got != 2 {
			t.Errorf("建立了 %d 条连接，应为 2", got)
		}
	})
}

// TestResendOnDialFailure 连上代理后建连出错时重新建连一次，仍出错时返回后一次的错误；连不上代理时不重发
func TestResendOnDialFailure(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	for name, test := range map[string]struct {
		failures, dials int
		err             error
	}{"失败一次": {1, 2, io.EOF}, "一直失败": {9, 2, io.EOF}, "连不上代理": {9, 1, refused}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dials := 0
				server := &resendServer{dial: func(_ context.Context, n int) error {
					dials = n
					if n <= test.failures {
						return test.err
					}
					return nil
				}}
				_, _, err := fetch(withResend(t.Context()), server.transport(t, echo), "")
				if test.failures == 1 && err != nil || test.failures > 1 && !errors.Is(err, test.err) {
					t.Errorf("错误为 %v", err)
				}
				if dials != test.dials {
					t.Errorf("建连 %d 次，应为 %d", dials, test.dials)
				}
			})
		})
	}
}

// TestResendChecksSlowReplacement 重发所用的连接建得慢、建好后没有回应时，同样在检查后返回错误
func TestResendChecksSlowReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{dial: func(_ context.Context, n int) error {
			if n == 1 {
				return io.EOF
			}
			time.Sleep(10 * time.Second)
			return nil
		}}
		transport := server.transport(t, func(_ stdhttp.ResponseWriter, request *stdhttp.Request) {
			server.silence()
			<-request.Context().Done()
		})
		_, elapsed, err := fetch(withResend(t.Context()), transport, "")
		if want := 10*time.Second + replyCheckDelay + firefoxPingTimeout; err == nil || elapsed != want {
			t.Errorf("错误 %v，用时 %v，应为 %v", err, elapsed, want)
		}
	})
}

// TestResendKeepsSlowDial 建连缓慢时另建一条连接，先建好的一条承载请求
func TestResendKeepsSlowDial(t *testing.T) {
	for name, delays := range map[string][2]time.Duration{"第一条先好": {8 * time.Second, 8 * time.Second}, "第二条先好": {time.Hour, time.Second}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{dial: func(ctx context.Context, n int) error {
					select {
					case <-time.After(delays[n-1]):
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}}
				_, elapsed, err := fetch(withResend(t.Context()), server.transport(t, echo), "")
				if want := min(delays[0], replyCheckDelay+replyCheckTimeout+delays[1]); err != nil || elapsed != want {
					t.Errorf("错误 %v，用时 %v，应为 %v", err, elapsed, want)
				}
				if got := server.requests.Load(); got != 1 {
					t.Errorf("上游收到 %d 个请求，应为 1", got)
				}
			})
		})
	}
}

// TestResendBeyondConnectionLimit 每个主机的连接数已满且都卡在建连时，重发仍能立即建立新连接
func TestResendBeyondConnectionLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{dial: func(ctx context.Context, n int) error {
			if n <= firefoxMaxPersistentConns {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}}
		transport := server.transport(t, echo)
		var group sync.WaitGroup
		for range firefoxMaxPersistentConns {
			group.Go(func() {
				if _, elapsed, err := fetch(withResend(t.Context()), transport, ""); err != nil || elapsed != replyCheckDelay+replyCheckTimeout {
					t.Errorf("错误 %v，用时 %v", err, elapsed)
				}
			})
		}
		group.Wait()
	})
}

// TestResendChecksOtherConnections 一条连接断开后，其余已断开的连接在下一个请求用到之前就已换掉
func TestResendChecksOtherConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{dial: dialInSecond}
		transport := server.transport(t, echo)
		ctx := withResend(t.Context())
		anonymous := withRequestClass(ctx, requestClass{anonymous: true})
		var group sync.WaitGroup
		for _, class := range []context.Context{ctx, anonymous} {
			group.Go(func() { _, _, _ = fetch(class, transport, "") })
		}
		group.Wait()
		if got := len(server.dials); got != 2 {
			t.Fatalf("建立了 %d 条连接，应为 2", got)
		}
		server.silence()
		if _, _, err := fetch(ctx, transport, ""); err != nil {
			t.Fatal(err)
		}
		time.Sleep(replyCheckTimeout)
		if _, elapsed, err := fetch(anonymous, transport, ""); err != nil || elapsed != time.Second {
			t.Errorf("错误 %v，用时 %v", err, elapsed)
		}
	})
}

// TestResendBodyStall 正文下到一半时连接断开，读取在检查连接后返回错误；连接有回应时一直读到结束
func TestResendBodyStall(t *testing.T) {
	for name, silent := range map[string]bool{"连接断开": true, "上游缓慢": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{}
				transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
					_, _ = io.WriteString(writer, "前半")
					writer.(stdhttp.Flusher).Flush()
					if silent {
						time.Sleep(time.Second)
						server.silence()
					}
					select {
					case <-time.After(40 * time.Second):
						_, _ = io.WriteString(writer, "后半")
					case <-request.Context().Done():
					}
				})
				started := time.Now()
				body, _, err := fetch(withResend(t.Context()), transport, "")
				if silent && (body != "前半" || err == nil || time.Since(started) != replyCheckDelay+replyCheckTimeout) || !silent && (body != "前半后半" || err != nil) {
					t.Errorf("读到 %q、%v，用时 %v", body, err, time.Since(started))
				}
			})
		})
	}
}

// TestFetchResendsInterruptedBody 正文中断时换连接重发并读完；等响应头时已重发过的请求不再重发，返回写明原因的错误
func TestFetchResendsInterruptedBody(t *testing.T) {
	for name, silentFirst := range map[string]bool{"正文中断": false, "先后两次中断": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{}
				stall := false
				transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
					if !stall {
						echo(writer, request)
						return
					}
					stall = false
					_, _ = io.WriteString(writer, "前半")
					writer.(stdhttp.Flusher).Flush()
					time.Sleep(time.Second)
					server.silence()
					<-request.Context().Done()
				})
				runtime := &goWAARuntime{client: &stdhttp.Client{Transport: transport}, session: &sessionCookies{}}
				ctx := withResend(t.Context())
				if silentFirst {
					if _, _, err := fetch(ctx, transport, ""); err != nil {
						t.Fatal(err)
					}
					server.silence()
				}
				stall = true
				started := time.Now()
				_, body, err := runtime.fetchBody(ctx, stdhttp.MethodPost, "https://example.test/", []byte("正文"), stdhttp.Header{})
				elapsed := time.Since(started)
				if silentFirst && (err == nil || !strings.Contains(err.Error(), "没有回应")) || !silentFirst && (err != nil || string(body) != "正文完成") {
					t.Errorf("读到 %q、%v", body, err)
				}
				want := replyCheckDelay + replyCheckTimeout
				if silentFirst {
					want += replyCheckDelay + firefoxPingTimeout
				}
				if len(server.dials) != 2 || elapsed != want {
					t.Errorf("建立了 %d 条连接，用时 %v，应为 %v", len(server.dials), elapsed, want)
				}
			})
		})
	}
}

// TestCheckFailsOtherRequests 检查发现连接断开时，其上不重发的请求在 firefoxPingTimeout 后以连接断开失败；应答只是来得慢时照常完成
func TestCheckFailsOtherRequests(t *testing.T) {
	for name, slow := range map[string]bool{"连接断开": false, "应答缓慢": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{}
				transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
					if request.Method == stdhttp.MethodPost {
						select {
						case <-time.After(20 * time.Second):
						case <-request.Context().Done():
						}
					}
					echo(writer, request)
				})
				if _, _, err := fetch(t.Context(), transport, ""); err != nil {
					t.Fatal(err)
				}
				var group sync.WaitGroup
				group.Go(func() {
					body, elapsed, err := fetch(t.Context(), transport, "正文")
					if slow && (err != nil || body != "正文完成") || !slow && (err == nil || elapsed != time.Second+replyCheckDelay+firefoxPingTimeout) {
						t.Errorf("读到 %q、%v，用时 %v", body, err, elapsed)
					}
				})
				time.Sleep(time.Second)
				if slow {
					server.dials[0].delay.Store(int64(5 * time.Second))
				} else {
					server.silence()
				}
				if _, _, err := fetch(withResend(t.Context()), transport, ""); err != nil {
					t.Error(err)
				}
				group.Wait()
			})
		})
	}
}

// TestDialBackup 核对新连接 5 秒没有建好时另建一条：第一条一直没有回应时用另一条，两条都不通时在第一条到期时返回，5 秒内建好时只拨一次
func TestDialBackup(t *testing.T) {
	for _, test := range []struct {
		name  string
		waits []time.Duration
		fails bool
		dials int
		took  time.Duration
	}{
		{"第一条没有回应", []time.Duration{30 * time.Second, 200 * time.Millisecond}, false, 2, backupDialDelay + 200*time.Millisecond},
		{"第一条较慢但先建好", []time.Duration{6 * time.Second, 20 * time.Second}, false, 2, 6 * time.Second},
		{"两条都不通", []time.Duration{30 * time.Second, 30 * time.Second}, true, 2, 30 * time.Second},
		{"正常", []time.Duration{300 * time.Millisecond}, false, 1, 300 * time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var dials, open atomic.Int64
				start := time.Now()
				conn, err := dialBackup(t.Context(), nil, func(ctx context.Context, _ *connectionTiming) (net.Conn, error) {
					n := dials.Add(1)
					select {
					case <-time.After(test.waits[n-1]):
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					if test.fails || test.waits[n-1] == 30*time.Second {
						return nil, context.DeadlineExceeded
					}
					open.Add(1)
					client, _ := net.Pipe()
					return client, nil
				})
				if took := time.Since(start); took != test.took || (err != nil) != test.fails || (conn == nil) != test.fails {
					t.Fatalf("用时 %v、错误 %v，应用时 %v", took, err, test.took)
				}
				synctest.Wait()
				if dials.Load() != int64(test.dials) || !test.fails && open.Load() != 1 {
					t.Fatalf("拨号 %d 次、建好 %d 条，应拨 %d 次", dials.Load(), open.Load(), test.dials)
				}
			})
		})
	}
}

// stagedDialer 用 connect 建好 TCP、再用 tunnel 建好隧道，取消时与 net.Dialer 一样报告 TCP 连接以错误结束
type stagedDialer struct{ connect, tunnel time.Duration }

func (dialer stagedDialer) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	trace := httptrace.ContextClientTrace(ctx)
	trace.ConnectStart("tcp", "")
	select {
	case <-time.After(dialer.connect):
	case <-ctx.Done():
	}
	trace.ConnectDone("tcp", "", ctx.Err())
	select {
	case <-time.After(dialer.tunnel):
	case <-ctx.Done():
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	client, _ := net.Pipe()
	return client, nil
}

// TestDialBackupTiming 核对两条连接同时在拨时，请求的建连时刻全部取自所用的那条
func TestDialBackupTiming(t *testing.T) {
	for _, test := range []struct {
		name                     string
		dialers                  []stagedDialer
		connect, done, tunnelled time.Duration
	}{
		{"另一条先建好", []stagedDialer{{30 * time.Second, 0}, {100 * time.Millisecond, 900 * time.Millisecond}}, backupDialDelay, backupDialDelay + 100*time.Millisecond, backupDialDelay + time.Second},
		{"第一条先建好", []stagedDialer{{100 * time.Millisecond, 5900 * time.Millisecond}, {20 * time.Second, 0}}, 0, 100 * time.Millisecond, 6 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var dials atomic.Int64
				start, timing := time.Now(), &connectionTiming{dialed: true}
				conn, err := dialBackup(t.Context(), timing, func(ctx context.Context, timing *connectionTiming) (net.Conn, error) {
					return timing.dialer(test.dialers[dials.Add(1)-1], true).DialContext(ctx, "tcp", "")
				})
				synctest.Wait()
				if err != nil || conn == nil || !timing.dialed {
					t.Fatalf("没有建好连接：%v", err)
				}
				connect, done, tunnelled := timing.connectStart.Sub(start), timing.connectDone.Sub(start), timing.tunneled.Sub(start)
				if connect != test.connect || done != test.done || tunnelled != test.tunnelled {
					t.Fatalf("TCP 开始 %v、结束 %v、隧道 %v，应为 %v、%v、%v", connect, done, tunnelled, test.connect, test.done, test.tunnelled)
				}
			})
		})
	}
}
