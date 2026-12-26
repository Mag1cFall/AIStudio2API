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

// uplinkConn 是上行限速的客户端连接：写入先放进发送缓冲，缓冲满时等待，数据按 rate 字节每秒送出
type uplinkConn struct {
	net.Conn
	rate int
	// buffer 是发送缓冲，每项最多 uplinkPart 字节
	buffer chan []byte
	closed chan struct{}
	close  sync.Once
}

// uplinkPart 是限速连接一次送出的字节数上限
const uplinkPart = 16 << 10

// limitUplink 让传输之后建立的连接上行为每秒 rate 字节，发送缓冲约 buffer 字节；rate 为零时数据一直留在缓冲中
func limitUplink(transport *browserRoundTripper, rate, buffer int) {
	dial := transport.pool.dial
	transport.pool.dial = func(ctx context.Context, address string, anonymous bool, timing *connectionTiming) (net.Conn, error) {
		raw, err := dial(ctx, address, anonymous, timing)
		if err != nil {
			return nil, err
		}
		conn := &uplinkConn{Conn: raw, rate: rate, buffer: make(chan []byte, buffer/uplinkPart), closed: make(chan struct{})}
		go conn.send()
		return conn, nil
	}
}

func (conn *uplinkConn) send() {
	for {
		select {
		case <-conn.closed:
			return
		case part := <-conn.buffer:
			time.Sleep(time.Duration(len(part)) * time.Second / time.Duration(conn.rate))
			if _, err := conn.Conn.Write(part); err != nil {
				return
			}
		}
	}
}

func (conn *uplinkConn) Write(data []byte) (int, error) {
	for part := range slices.Chunk(slices.Clone(data), uplinkPart) {
		select {
		case <-conn.closed:
			return 0, net.ErrClosed
		case conn.buffer <- part:
		}
	}
	return len(data), nil
}

func (conn *uplinkConn) Close() error {
	conn.close.Do(func() { close(conn.closed) })
	return conn.Conn.Close()
}

// TestSlowUploadSentOnce 上行慢时本机地址变化，或同一连接上另一个请求等不到回应，正在上传的正文只发一次，用时与没有这些事时相同
func TestSlowUploadSentOnce(t *testing.T) {
	events := map[string]func(*testing.T, *resendServer, *browserRoundTripper){
		"本机地址变化": func(_ *testing.T, server *resendServer, _ *browserRoundTripper) { server.move() },
		"同一连接上有预检": func(t *testing.T, _ *resendServer, transport *browserRoundTripper) {
			request, _ := stdhttp.NewRequestWithContext(t.Context(), stdhttp.MethodPost, "https://example.test/other", strings.NewReader("{}"))
			request.Header.Set("Origin", "https://page.test")
			request.Header.Set("X-Goog-Api-Key", "k")
			response, err := transport.RoundTrip(request)
			if err != nil {
				t.Error(err)
				return
			}
			_ = response.Body.Close()
		},
	}
	for _, rate := range []int{25 << 10, 50 << 10, 100 << 10, 200 << 10} {
		for _, size := range []int{1 << 20, 20 << 20} {
			undisturbed := slowUpload(t, rate, size, nil)
			for name, event := range events {
				t.Run(fmt.Sprintf("每秒 %d KB/%d MB/%s", rate>>10, size>>20, name), func(t *testing.T) {
					// 网络变化与预检多发出几个帧，相差以毫秒计
					if elapsed := slowUpload(t, rate, size, event); (elapsed - undisturbed).Abs() > time.Second {
						t.Errorf("用时 %v，没有变化时为 %v", elapsed, undisturbed)
					}
				})
			}
		}
	}
}

// slowUpload 以每秒 rate 字节的上行上传 size 字节，途中调用 event，返回用时；正文没有恰好发一次时测试失败
func slowUpload(t *testing.T, rate, size int, event func(*testing.T, *resendServer, *browserRoundTripper)) (elapsed time.Duration) {
	// windowUpdate 是上游归还一次窗口前收下的字节数，其间不向客户端发送数据
	const windowUpdate = 300 << 10
	synctest.Test(t, func(t *testing.T) {
		server, uploads := &resendServer{http2: http2.Server{MaxReadFrameSize: 16 << 10}}, 0
		transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
			if request.Method == stdhttp.MethodOptions {
				writer.Header().Set("Access-Control-Allow-Methods", "POST")
				writer.Header().Set("Access-Control-Allow-Headers", "x-goog-api-key")
				return
			}
			if request.ContentLength == int64(size) {
				uploads++
				for err := error(nil); err == nil; _, err = io.CopyN(io.Discard, request.Body, windowUpdate) {
					time.Sleep(windowUpdate * time.Second / time.Duration(rate))
				}
			}
			_, _ = io.WriteString(writer, "完成")
		})
		limitUplink(transport, rate, 5<<20)
		// 用过两次的连接才与预检共用
		for range 2 {
			if _, _, err := fetch(t.Context(), transport, "a"); err != nil {
				t.Fatal(err)
			}
		}
		if event != nil {
			// 刚归还过一次窗口，每秒 25 KB 时此后 8 秒内上游不再发来数据
			time.AfterFunc(windowUpdate*time.Second/time.Duration(rate)+time.Second, func() { event(t, server, transport) })
		}
		var err error
		if _, elapsed, err = fetch(t.Context(), transport, strings.Repeat("x", size)); err != nil || uploads != 1 {
			t.Errorf("错误 %v，正文发了 %d 次", err, uploads)
		}
	})
	return elapsed
}

// TestRequestDuringUpload 上传途中同一连接上的小请求只等已经放进发送缓冲与写入队列的数据，不等整个正文
func TestRequestDuringUpload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const rate, buffer = 200 << 10, 64 << 10
		server := &resendServer{http2: http2.Server{MaxReadFrameSize: 16 << 10, MaxUploadBufferPerConnection: 8 << 20, MaxUploadBufferPerStream: 8 << 20}}
		transport := server.transport(t, echo)
		limitUplink(transport, rate, buffer)
		if _, _, err := fetch(t.Context(), transport, ""); err != nil {
			t.Fatal(err)
		}
		var group sync.WaitGroup
		group.Go(func() {
			if _, _, err := fetch(t.Context(), transport, strings.Repeat("x", 4<<20)); err != nil {
				t.Error(err)
			}
		})
		time.Sleep(5 * time.Second)
		_, elapsed, err := fetch(t.Context(), transport, "正文")
		// 队列与发送缓冲各可能多出一段，另有正在送出的一段
		limit := (uploadQueueLimit + buffer + 3*uplinkPart) * time.Second / rate
		if err != nil || elapsed > limit || len(server.dials) != 1 {
			t.Errorf("错误 %v，用时 %v，应不超过 %v，建立了 %d 条连接", err, elapsed, limit, len(server.dials))
		}
		group.Wait()
	})
}

// TestUploadOrder 几个大正文同时上传时逐个传完：用户的请求先于页面后台的，同类的先开始的在前；全部传完的时长不变
func TestUploadOrder(t *testing.T) {
	const rate, size = 200 << 10, 1536 << 10
	background := func(t *testing.T) context.Context { return context.WithValue(t.Context(), backgroundKey{}, true) }
	for name, test := range map[string]struct {
		contexts []func(*testing.T) context.Context
		order    []int
		buffer   int
	}{
		"后台的先开始":      {[]func(*testing.T) context.Context{background, (*testing.T).Context}, []int{1, 0}, 64 << 10},
		"系统缓冲能收下全部正文": {[]func(*testing.T) context.Context{background, (*testing.T).Context}, []int{1, 0}, 4 << 20},
		"两个用户请求":      {[]func(*testing.T) context.Context{(*testing.T).Context, (*testing.T).Context}, []int{0, 1}, 64 << 10},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{http2: http2.Server{MaxReadFrameSize: 16 << 10, MaxUploadBufferPerConnection: 8 << 20, MaxUploadBufferPerStream: 8 << 20}}
				transport := server.transport(t, echo)
				limitUplink(transport, rate, test.buffer)
				if _, _, err := fetch(t.Context(), transport, ""); err != nil {
					t.Fatal(err)
				}
				started := time.Now()
				ends := make([]time.Duration, len(test.contexts))
				var group sync.WaitGroup
				for i, ctx := range test.contexts {
					group.Go(func() {
						if _, _, err := fetch(ctx(t), transport, strings.Repeat("x", size)); err != nil {
							t.Error(err)
						}
						ends[i] = time.Since(started)
					})
					time.Sleep(10 * time.Millisecond)
				}
				group.Wait()
				// 每个正文传完的时刻最多晚一个队列、一个发送缓冲与正在送出的几段
				const slack = (uploadQueueLimit + 64<<10 + 4*uplinkPart) * time.Second / rate
				for place, i := range test.order {
					if want := time.Duration(place+1) * size * time.Second / rate; ends[i] > want+slack {
						t.Errorf("第 %d 个传完的用时 %v，应不超过 %v", place+1, ends[i], want+slack)
					}
				}
			})
		})
	}
}

// TestUploadWaitingForWindow 排在前面的正文等上游的流量窗口时，后面的正文照常传完
func TestUploadWaitingForWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size = 512 << 10
		server := &resendServer{http2: http2.Server{MaxReadFrameSize: 16 << 10, MaxUploadBufferPerConnection: 8 << 20, MaxUploadBufferPerStream: 64 << 10}}
		transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
			if request.Header.Get("Slow") != "" {
				time.Sleep(time.Minute)
			}
			echo(writer, request)
		})
		if _, _, err := fetch(t.Context(), transport, ""); err != nil {
			t.Fatal(err)
		}
		var group sync.WaitGroup
		group.Go(func() {
			request, _ := stdhttp.NewRequestWithContext(t.Context(), stdhttp.MethodPost, "https://example.test/", strings.NewReader(strings.Repeat("x", size)))
			request.Header.Set("Slow", "1")
			response, err := transport.RoundTrip(request)
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		})
		time.Sleep(time.Second)
		if _, elapsed, err := fetch(t.Context(), transport, strings.Repeat("y", size)); err != nil || elapsed > time.Second {
			t.Errorf("错误 %v，用时 %v，应不超过 1 秒", err, elapsed)
		}
		group.Wait()
	})
}

// TestBlockedUploadLeavesOtherRequests 上传写满发送缓冲后断网：同一账户发往其他主机的请求立即完成，发往同一主机的在 writeBlockLimit 内换新连接，
// 同一连接上取消或到期的请求立即返回，上传在最后一次收到数据 firefoxPingThreshold 加 firefoxPingTimeout 后以没有回应失败
func TestBlockedUploadLeavesOtherRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &resendServer{http2: http2.Server{MaxReadFrameSize: 16 << 10, MaxUploadBufferPerConnection: 4 << 20, MaxUploadBufferPerStream: 4 << 20}}
		transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
			if request.Method == stdhttp.MethodGet {
				_, _ = io.WriteString(writer, "前半")
				writer.(stdhttp.Flusher).Flush()
				<-request.Context().Done()
				return
			}
			echo(writer, request)
		})
		var first *cutConn
		dial := transport.pool.dial
		transport.pool.dial = func(ctx context.Context, address string, anonymous bool, timing *connectionTiming) (net.Conn, error) {
			raw, err := dial(ctx, address, anonymous, timing)
			if err != nil || first != nil {
				return raw, err
			}
			first = &cutConn{Conn: raw, closed: make(chan struct{})}
			return first, nil
		}
		// open 以剩余期限 limit 在同一条连接上打开一个一直不结束的响应
		open := func(limit time.Duration) (context.CancelFunc, <-chan time.Time) {
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			request, _ := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodGet, "https://example.test/", nil)
			response, err := transport.RoundTrip(request)
			if err != nil {
				t.Fatal(err)
			}
			ended := make(chan time.Time, 1)
			go func() {
				_, _ = io.ReadAll(response.Body)
				_ = response.Body.Close()
				ended <- time.Now()
			}()
			return cancel, ended
		}
		cancelled, cancelledAt := open(time.Hour)
		expiring, expiredAt := open(10 * time.Second)
		defer expiring()
		synctest.Wait()
		started := time.Now()
		first.cut.Store(true)
		var group sync.WaitGroup
		group.Go(func() {
			_, elapsed, err := fetch(t.Context(), transport, strings.Repeat("x", 1<<20))
			if want := firefoxPingThreshold + firefoxPingTimeout; !errors.Is(err, errConnSilent) || elapsed != want {
				t.Errorf("上传：错误 %v，用时 %v，应为 %v", err, elapsed, want)
			}
		})
		synctest.Wait()
		for i, want := range []time.Duration{0, writeBlockLimit, 0} {
			host := []string{"other.test", "example.test", "example.test"}[i]
			request, _ := stdhttp.NewRequestWithContext(t.Context(), stdhttp.MethodPost, "https://"+host+"/", strings.NewReader("正文"))
			sent := time.Now()
			response, err := transport.RoundTrip(request)
			if err != nil {
				t.Fatal(err)
			}
			_ = response.Body.Close()
			if elapsed := time.Since(sent); elapsed != want {
				t.Errorf("第 %d 个请求（%s）用时 %v，应为 %v", i+1, host, elapsed, want)
			}
		}
		cancelled()
		if elapsed := time.Since(started); (<-cancelledAt).Sub(started) != elapsed {
			t.Errorf("取消 %v 后才返回", time.Since(started)-elapsed)
		}
		if elapsed := (<-expiredAt).Sub(started); elapsed != 10*time.Second {
			t.Errorf("期限为 10 秒的请求 %v 后返回", elapsed)
		}
		group.Wait()
	})
}

// cutConn 是可以断网的客户端连接：cut 后写入一直阻塞到连接关闭
type cutConn struct {
	net.Conn
	cut    atomic.Bool
	closed chan struct{}
	close  sync.Once
}

func (conn *cutConn) Write(data []byte) (int, error) {
	if conn.cut.Load() {
		<-conn.closed
		return 0, net.ErrClosed
	}
	return conn.Conn.Write(data)
}

func (conn *cutConn) Close() error {
	conn.close.Do(func() { close(conn.closed) })
	return conn.Conn.Close()
}

// TestPingQuietConnection 连接 firefoxPingThreshold 没有收到数据时发送 PING，再过 firefoxPingTimeout 仍没有收到数据时其上的请求以没有回应失败
func TestPingQuietConnection(t *testing.T) {
	for name, silent := range map[string]bool{"连接断开": true, "上游缓慢": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &resendServer{}
				transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
					select {
					case <-time.After(2*firefoxPingThreshold + time.Second):
						echo(writer, request)
					case <-request.Context().Done():
					}
				})
				started := time.Now()
				time.AfterFunc(time.Second, func() {
					if silent {
						server.silence()
					}
				})
				_, elapsed, err := fetch(t.Context(), transport, "正文")
				want, pings := 2*firefoxPingThreshold+time.Second, 2
				if silent {
					want, pings = firefoxPingThreshold+firefoxPingTimeout, 1
				}
				if errors.Is(err, errConnSilent) != silent || elapsed != want {
					t.Errorf("错误 %v，用时 %v，应为 %v", err, elapsed, want)
				}
				frames, at := server.dials[0].frames()
				if len(frames) != pings || at[0].Sub(started) != firefoxPingThreshold {
					t.Errorf("发出 %v，时刻 %v，开始于 %v", frames, at, started)
				}
			})
		})
	}
}

// TestPingAnsweredByOtherData PING 排在没传完的正文后面，应答晚于 firefoxPingTimeout，期间收到过其他数据的连接照常使用
func TestPingAnsweredByOtherData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const rate, size = 25 << 10, 3 << 20
		server := &resendServer{http2: http2.Server{MaxReadFrameSize: 16 << 10, MaxUploadBufferPerConnection: 8 << 20, MaxUploadBufferPerStream: 8 << 20}}
		transport := server.transport(t, func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
			time.Sleep(firefoxPingThreshold + 3*time.Second)
			echoed, _ := io.Copy(io.Discard, request.Body)
			_, _ = fmt.Fprint(writer, echoed)
		})
		limitUplink(transport, rate, 5<<20)
		body, _, err := fetch(t.Context(), transport, strings.Repeat("x", size))
		if err != nil || body != fmt.Sprint(size) || len(server.dials) != 1 {
			t.Errorf("读到 %q、%v，建立了 %d 条连接", body, err, len(server.dials))
		}
	})
}
