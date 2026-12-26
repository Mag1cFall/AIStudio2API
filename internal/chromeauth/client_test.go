package chromeauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	stdtls "crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"net"
	stdhttp "net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	http "github.com/Mag1cFall/fhttp"
	"golang.org/x/net/http2"
)

// renewalConn 是上游一侧的连接：silent 后收到的数据丢弃、写出的数据不送达，连接不关闭
type renewalConn struct {
	net.Conn
	silent atomic.Bool
	// written 是写出而对端还没有读取的数据，TLS 1.3 握手两端会同时写
	written chan []byte
	closed  chan struct{}
	close   sync.Once
}

// send 依次送出 written 中的数据，直到连接关闭
func (conn *renewalConn) send() {
	for {
		select {
		case <-conn.closed:
			return
		case data := <-conn.written:
			if _, err := conn.Conn.Write(data); err != nil {
				return
			}
		}
	}
}

func (conn *renewalConn) Read(buffer []byte) (int, error) {
	for {
		read, err := conn.Conn.Read(buffer)
		if err != nil || !conn.silent.Load() {
			return read, err
		}
	}
}

func (conn *renewalConn) Close() error {
	conn.close.Do(func() { close(conn.closed) })
	return conn.Conn.Close()
}

func (conn *renewalConn) Write(buffer []byte) (int, error) {
	if !conn.silent.Load() {
		conn.written <- bytes.Clone(buffer)
	}
	return len(buffer), nil
}

// renewalServer 是内存中的 accounts.google.com，dial 在建立第 n 条连接（从 1 开始）时调用，返回错误则这次建连失败
type renewalServer struct {
	dial     func(n int, conn *renewalConn) error
	handler  stdhttp.HandlerFunc
	identity stdtls.Certificate
	dials    int
	conns    []io.Closer
}

func (server *renewalServer) DialContext(context.Context, string, string) (net.Conn, error) {
	client, remote := net.Pipe()
	conn := &renewalConn{Conn: remote, written: make(chan []byte, 1<<10), closed: make(chan struct{})}
	server.dials++
	if err := server.dial(server.dials, conn); err != nil {
		return nil, err
	}
	server.conns = append(server.conns, conn, client)
	go conn.send()
	go func() {
		secure := stdtls.Server(conn, &stdtls.Config{Certificates: []stdtls.Certificate{server.identity}, NextProtos: []string{"h2"}})
		if secure.Handshake() == nil {
			(&http2.Server{}).ServeConn(secure, &http2.ServeConnOpts{Handler: server.handler, Context: context.WithValue(context.Background(), renewalConnKey{}, conn)})
		}
	}()
	return client, nil
}

// renewalConnKey 是请求 context 中所用 *renewalConn 的键
type renewalConnKey struct{}

// serve 让续签请求在测试期间连到 server
func (server *renewalServer) serve(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"accounts.google.com"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	encoded, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(encoded)
	if err != nil {
		t.Fatal(err)
	}
	server.identity = stdtls.Certificate{Certificate: [][]byte{encoded}, PrivateKey: key}
	roots := x509.NewCertPool()
	roots.AddCert(certificate)
	open := openOAuthClient
	openOAuthClient = func(proxyURL string, priority chromePriority) (*http.Client, error) {
		client, err := newOAuthClient(proxyURL, priority)
		if err == nil {
			client.Transport.(*chromeRoundTripper).dialer, client.Transport.(*chromeRoundTripper).rootCAs = server, roots
		}
		return client, err
	}
	t.Cleanup(func() {
		openOAuthClient = open
		for _, conn := range server.conns {
			_ = conn.Close()
		}
		time.Sleep(time.Minute)
	})
}

// TestRenewalResends 续签登录的连接断开或没有回应时换新连接重发一次，仍不通时返回网络原因；上游回应慢与连不上代理时不重发
func TestRenewalResends(t *testing.T) {
	const cookies = `)]}'{"status":"OK","cookies":[{"name":"SAPISID","value":"a","domain":".google.com"},{"name":"__Secure-1PSID","value":"b","domain":".google.com"}]}`
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	quick := quickPingDelay + quickPingTimeout
	for name, test := range map[string]struct {
		// broken 是出故障的连接数，dial 在建立这些连接时调用，handle 在它们收到请求时调用
		broken   int
		dial     func(*renewalConn) error
		handle   func(*renewalConn)
		requests int32
		dials    int
		elapsed  time.Duration
		fails    string
	}{
		"握手途中断开":     {broken: 1, dial: func(conn *renewalConn) error { conn.silent.Store(true); return nil }, requests: 1, dials: 2, elapsed: quickDialLimit},
		"代理断开隧道":     {broken: 1, dial: func(*renewalConn) error { return io.ErrUnexpectedEOF }, requests: 1, dials: 2},
		"请求送达后断开":    {broken: 1, handle: func(conn *renewalConn) { conn.silent.Store(true) }, requests: 2, dials: 2, elapsed: quick},
		"两条连接都断开":    {broken: 2, handle: func(conn *renewalConn) { conn.silent.Store(true) }, requests: 2, dials: 2, elapsed: quick + oauthClientTimeout, fails: "OAuthMultilogin 请求失败"},
		"连不上代理":      {broken: 9, dial: func(*renewalConn) error { return refused }, dials: 1, fails: "connection refused"},
		"上游 20 秒才回应": {broken: 1, handle: func(*renewalConn) { time.Sleep(20 * time.Second) }, requests: 1, dials: 1, elapsed: 20 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var requests atomic.Int32
				server := &renewalServer{}
				server.dial = func(n int, conn *renewalConn) error {
					if test.dial != nil && n <= test.broken {
						return test.dial(conn)
					}
					return nil
				}
				server.handler = func(writer stdhttp.ResponseWriter, request *stdhttp.Request) {
					if requests.Add(1) <= int32(test.broken) && test.handle != nil {
						test.handle(request.Context().Value(renewalConnKey{}).(*renewalConn))
					}
					_, _ = io.WriteString(writer, cookies)
				}
				server.serve(t)
				started := time.Now()
				got, _, err := fetchGoogleCookies(t.Context(), chromeIdentity{userAgent: "Chrome", acceptLanguage: "en"}, "1", "token", nil, "")
				if elapsed := time.Since(started); elapsed != test.elapsed {
					t.Errorf("用时 %v，应为 %v", elapsed, test.elapsed)
				}
				if test.fails == "" && (err != nil || len(got) != 2) || test.fails != "" && (err == nil || !strings.Contains(err.Error(), test.fails)) {
					t.Errorf("得到 %d 个 Cookie，错误 %v", len(got), err)
				}
				if requests.Load() != test.requests || server.dials != test.dials {
					t.Errorf("上游收到 %d 个请求、%d 条连接，应为 %d 与 %d", requests.Load(), server.dials, test.requests, test.dials)
				}
			})
		})
	}
}
