package chromeauth

import (
	"context"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	http "github.com/Mag1cFall/fhttp"
	"github.com/Mag1cFall/fhttp/cookiejar"
	"github.com/Mag1cFall/fhttp/http2"
	tls "github.com/bogdanfinn/utls"
)

const (
	// oauthClientTimeout 是单次 OAuthMultilogin 与 DBSC 刷新请求的超时上限
	oauthClientTimeout = 30 * time.Second
	// quickDialLimit 是还可以重发时建立连接的上限
	quickDialLimit = 5 * time.Second
	// quickPingDelay 是还可以重发时没有收到数据多久后发送 PING，quickPingTimeout 是等待应答的上限
	quickPingDelay        = 3 * time.Second
	quickPingTimeout      = 2 * time.Second
	chromeIdleConnTimeout = 90 * time.Second
	// chromeConnectionFlow 是 Chrome 157 在 HTTP/2 SETTINGS 后发送的连接级 WINDOW_UPDATE 增量
	chromeConnectionFlow uint32 = 15663105
)

// chromePriority 是 Chrome 网络栈的请求优先级在 HTTP/2 HEADERS 帧中的权重与 priority 请求头
type chromePriority struct {
	weight uint8
	header string
}

var (
	// chromeIdle 是 GaiaAuthFetcher 与 DBSC 主动刷新使用的 IDLE 优先级
	chromeIdle = chromePriority{weight: 109, header: "u=4, i"}
	// chromeHighest 是请求因缺少绑定 Cookie 被挂起时 DBSC 刷新使用的 HIGHEST 优先级
	chromeHighest = chromePriority{weight: 255, header: "u=0, i"}
)

// chromeTrustAnchors 是 Chrome 157 trust_anchors（0xca34）扩展载荷，即 Chrome 根证书库的信任锚 ID 列表
var chromeTrustAnchors, _ = hex.DecodeString("00b80582df1302010582df1302060582df13020d0582df13020e0582df13020f0582df1302120582df1302130582df13021408839a648c9b2d010708839a648c9b2d010808839a648c9b2d010908839a648c9b2d010a08839a648c9b2d010b08839a648c9b2d010c08839a648c9b2d010d08839a648c9b2d011208839a648c9b2d011304d679090104d679090404d679090504d679090604d679090704d679090804d679090a04d679090b04d679090c04d679090d04d679090f")

// chromeHTTP2Settings 是 Chrome 157 在每条 HTTP/2 连接开头发送的 SETTINGS
var chromeHTTP2Settings = map[http2.SettingID]uint32{
	http2.SettingHeaderTableSize:   65536,
	http2.SettingEnablePush:        0,
	http2.SettingInitialWindowSize: 6291456,
	http2.SettingMaxHeaderListSize: 262144,
}

// chromeHTTP2SettingsOrder 是 Chrome 157 在 HTTP/2 SETTINGS 帧中的参数线序
var chromeHTTP2SettingsOrder = []http2.SettingID{
	http2.SettingHeaderTableSize,
	http2.SettingEnablePush,
	http2.SettingInitialWindowSize,
	http2.SettingMaxHeaderListSize,
}

// chromePseudoHeaderOrder 是 Chrome 157 请求 HEADERS 帧的伪头顺序
var chromePseudoHeaderOrder = []string{":method", ":authority", ":scheme", ":path"}

// chrome157ClientHello 返回 Chrome 157 的 TLS ClientHello 定义
// 签名算法含随机 GREASE 与 ML-DSA-44/65/87（0x0904..0x0906），扩展 0xca34 携带 Chrome 根证书库 trust_anchors
func chrome157ClientHello() tls.ClientHelloID {
	return tls.ClientHelloID{
		Client:  "Chrome",
		Version: "157",
		SpecFactory: func() (tls.ClientHelloSpec, error) {
			grease := tls.SignatureScheme(0x0a0a + 0x1010*rand.N(16))
			return tls.ClientHelloSpec{
				CipherSuites: []uint16{
					tls.GREASE_PLACEHOLDER,
					tls.TLS_AES_128_GCM_SHA256,
					tls.TLS_AES_256_GCM_SHA384,
					tls.TLS_CHACHA20_POLY1305_SHA256,
					tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
					tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
					tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
					tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
					tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_RSA_WITH_AES_128_CBC_SHA,
					tls.TLS_RSA_WITH_AES_256_CBC_SHA,
				},
				CompressionMethods: []byte{tls.CompressionNone},
				Extensions: []tls.TLSExtension{
					&tls.UtlsGREASEExtension{},
					&tls.KeyShareExtension{KeyShares: []tls.KeyShare{
						{Group: tls.CurveID(tls.GREASE_PLACEHOLDER), Data: []byte{0}},
						{Group: tls.X25519MLKEM768},
						{Group: tls.X25519},
					}},
					&tls.SNIExtension{},
					&tls.ApplicationSettingsExtensionNew{SupportedProtocols: []string{"h2"}},
					&tls.RenegotiationInfoExtension{Renegotiation: tls.RenegotiateOnceAsClient},
					&tls.SupportedCurvesExtension{Curves: []tls.CurveID{
						tls.GREASE_PLACEHOLDER,
						tls.X25519MLKEM768,
						tls.X25519,
						tls.CurveP256,
						tls.CurveP384,
					}},
					&tls.UtlsCompressCertExtension{Algorithms: []tls.CertCompressionAlgo{tls.CertCompressionBrotli}},
					&tls.SessionTicketExtension{},
					&tls.StatusRequestExtension{},
					&tls.ExtendedMasterSecretExtension{},
					&tls.SupportedVersionsExtension{Versions: []uint16{
						tls.GREASE_PLACEHOLDER,
						tls.VersionTLS13,
						tls.VersionTLS12,
					}},
					&tls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []tls.SignatureScheme{
						grease,
						0x0904,
						0x0905,
						0x0906,
						tls.ECDSAWithP256AndSHA256,
						tls.PSSWithSHA256,
						tls.PKCS1WithSHA256,
						tls.ECDSAWithP384AndSHA384,
						tls.PSSWithSHA384,
						tls.PKCS1WithSHA384,
						tls.PSSWithSHA512,
						tls.PKCS1WithSHA512,
					}},
					&tls.SCTExtension{},
					&tls.SupportedPointsExtension{SupportedPoints: []byte{tls.PointFormatUncompressed}},
					tls.BoringGREASEECH(),
					&tls.ALPNExtension{AlpnProtocols: []string{"h2", "http/1.1"}},
					&tls.PSKKeyExchangeModesExtension{Modes: []uint8{tls.PskModeDHE}},
					&tls.GenericExtension{Id: 0xca34, Data: chromeTrustAnchors},
					&tls.UtlsGREASEExtension{},
				},
			}, nil
		},
	}
}

// chromeRoundTripper 按 Chrome 157 的 TLS 与 HTTP/2 形状建立连接，按 ALPN 分派 HTTP/2 或 HTTP/1.1 传输
// 首次访问某 HTTPS 地址时，transportFor 先完成一次 TLS 握手探测 ALPN，并将已建连接暂存至 stashed[addr]；
// 随后底层传输调用 dialTLS 消费该连接复用握手，若 RoundTrip 返回时仍未被消费则由 discardStash 关闭防泄漏
// 锁归属与锁序：transportsMu 保护 transports，stashMu 保护 stashed；同时持锁时按 transportsMu → stashMu 获取
type chromeRoundTripper struct {
	dialer   proxydial.ContextDialer
	priority chromePriority
	rootCAs  *x509.CertPool
	// quick 表示请求还可以重发，建立连接与等待数据都改用较短的上限
	quick bool

	transportsMu sync.Mutex
	transports   map[string]http.RoundTripper

	stashMu sync.Mutex
	stashed map[string]net.Conn
}

// newOAuthClient 返回按 Chrome 157 TLS/HTTP2 形状、以 priority 发出请求的客户端
// 每条连接随机排列 TLS 扩展顺序，不自动跟随重定向（由调用方检查 3xx 状态）
func newOAuthClient(proxyURL string, priority chromePriority) (*http.Client, error) {
	var dialer proxydial.ContextDialer = &net.Dialer{Timeout: oauthClientTimeout, KeepAlive: 30 * time.Second}
	if proxyURL = strings.TrimSpace(proxyURL); proxyURL != "" {
		parsed, err := url.Parse(proxyURL)
		if err != nil || parsed.Hostname() == "" {
			return nil, fmt.Errorf("创建 OAuth HTTP 客户端: 代理 URL 无效")
		}
		if strings.EqualFold(parsed.Scheme, "socks5h") {
			copied := *parsed
			copied.Scheme = "socks5"
			parsed = &copied
		}
		switch strings.ToLower(parsed.Scheme) {
		case "http", "https", "socks5":
		default:
			return nil, fmt.Errorf("创建 OAuth HTTP 客户端: 不支持的代理协议 %q", parsed.Scheme)
		}
		dialer, err = proxydial.Dialer(parsed)
		if err != nil {
			return nil, fmt.Errorf("创建 OAuth HTTP 客户端: %w", err)
		}
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("创建 OAuth HTTP 客户端: %w", err)
	}
	rt := &chromeRoundTripper{
		dialer:     dialer,
		priority:   priority,
		transports: map[string]http.RoundTripper{},
		stashed:    map[string]net.Conn{},
	}
	return &http.Client{
		Timeout:   oauthClientTimeout,
		Transport: rt,
		Jar:       jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// openOAuthClient 创建续签请求的客户端，测试换成连到内存上游的客户端
var openOAuthClient = newOAuthClient

// withReconnect 以新客户端执行 attempt，连接断开、没有回应或建得太慢时换新客户端再执行一次，成功后记一条日志，仍失败时只返回错误
// Chrome 对这两种请求也在网络出错后重发：OAuthMultilogin 见 OAuthMultiloginHelper，DBSC 刷新见 RegistrationFetcherImpl
func withReconnect(ctx context.Context, account string, proxyURL string, priority chromePriority, attempt func(*http.Client) error) error {
	run := func(quick bool) error {
		client, err := openOAuthClient(proxyURL, priority)
		if err != nil {
			return err
		}
		defer client.CloseIdleConnections()
		client.Transport.(*chromeRoundTripper).quick = quick
		return attempt(client)
	}
	err := run(true)
	if ctx.Err() != nil || !connectionLost(err) {
		return err
	}
	if again := run(false); again != nil {
		return again
	}
	slog.Warn("与上游的连接不通，换一条连接重发", "account", account, "error", err)
	return nil
}

// connectionLost 判断请求是否因连接断开、没有回应或建得太慢而失败，连不上代理或目标主机与上游响应超时时返回 false
func connectionLost(err error) bool {
	var request *url.Error
	var operation *net.OpError
	return errors.As(err, &request) && !request.Timeout() && !(errors.As(err, &operation) && operation.Op == "dial")
}

func (rt *chromeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	addr := oauthDialAddr(req.URL)
	tr, stashed, err := rt.transportFor(req, addr)
	if err != nil {
		return nil, err
	}
	resp, err := tr.RoundTrip(req)
	if stashed != nil {
		rt.discardStash(addr, stashed)
	}
	return resp, err
}

func (rt *chromeRoundTripper) CloseIdleConnections() {
	rt.transportsMu.Lock()
	for _, tr := range rt.transports {
		if idler, ok := tr.(interface{ CloseIdleConnections() }); ok {
			idler.CloseIdleConnections()
		}
	}
	rt.transportsMu.Unlock()

	rt.stashMu.Lock()
	for addr, conn := range rt.stashed {
		_ = conn.Close()
		delete(rt.stashed, addr)
	}
	rt.stashMu.Unlock()
}

func (rt *chromeRoundTripper) transportFor(req *http.Request, addr string) (http.RoundTripper, net.Conn, error) {
	rt.transportsMu.Lock()
	defer rt.transportsMu.Unlock()
	if tr, ok := rt.transports[addr]; ok {
		return tr, nil, nil
	}
	switch strings.ToLower(req.URL.Scheme) {
	case "http":
		tr := rt.buildHTTP1Transport()
		rt.transports[addr] = tr
		return tr, nil, nil
	case "https":
	default:
		return nil, nil, fmt.Errorf("不支持的协议: %s", req.URL.Scheme)
	}
	conn, err := rt.dialFreshTLS(req.Context(), "tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	var tr http.RoundTripper
	if conn.ConnectionState().NegotiatedProtocol == http2.NextProtoTLS {
		http2Transport := &http2.Transport{
			DialTLS:           rt.dialTLSHTTP2,
			TLSClientConfig:   &tls.Config{RootCAs: rt.rootCAs, OmitEmptyPsk: true},
			ConnectionFlow:    chromeConnectionFlow,
			HeaderPriority:    &http2.PriorityParam{Exclusive: true, Weight: rt.priority.weight},
			IdleConnTimeout:   chromeIdleConnTimeout,
			PseudoHeaderOrder: chromePseudoHeaderOrder,
			PushHandler:       &http2.DefaultPushHandler{},
			Settings:          chromeHTTP2Settings,
			SettingsOrder:     chromeHTTP2SettingsOrder,
		}
		if rt.quick {
			http2Transport.ReadIdleTimeout, http2Transport.PingTimeout = quickPingDelay, quickPingTimeout
		}
		tr = http2Transport
	} else {
		tr = rt.buildHTTP1Transport()
	}
	rt.transports[addr] = tr
	rt.stashMu.Lock()
	if prev := rt.stashed[addr]; prev != nil {
		_ = prev.Close()
	}
	rt.stashed[addr] = conn
	rt.stashMu.Unlock()
	return tr, conn, nil
}

func (rt *chromeRoundTripper) buildHTTP1Transport() *http.Transport {
	return &http.Transport{
		DialContext:     rt.dialer.DialContext,
		DialTLSContext:  rt.dialTLS,
		TLSClientConfig: &tls.Config{RootCAs: rt.rootCAs, OmitEmptyPsk: true},
		ConnectionFlow:  chromeConnectionFlow,
		IdleConnTimeout: chromeIdleConnTimeout,
	}
}

func (rt *chromeRoundTripper) discardStash(addr string, target net.Conn) {
	rt.stashMu.Lock()
	if rt.stashed[addr] == target {
		delete(rt.stashed, addr)
		_ = target.Close()
	}
	rt.stashMu.Unlock()
}

func (rt *chromeRoundTripper) dialTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	rt.stashMu.Lock()
	if conn := rt.stashed[addr]; conn != nil {
		delete(rt.stashed, addr)
		rt.stashMu.Unlock()
		return conn, nil
	}
	rt.stashMu.Unlock()
	return rt.dialFreshTLS(ctx, network, addr)
}

func (rt *chromeRoundTripper) dialTLSHTTP2(network, addr string, _ *tls.Config) (net.Conn, error) {
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(oauthClientTimeout, cancel)
	conn, err := rt.dialTLS(ctx, network, addr)
	if !timer.Stop() {
		if err == nil {
			_ = conn.Close()
		}
		return nil, fmt.Errorf("HTTP/2 拨号超时: %w", context.DeadlineExceeded)
	}
	return conn, err
}

// dialFreshTLS 建立一条 TLS 连接，quick 时超过 quickDialLimit 返回写明时长的错误
func (rt *chromeRoundTripper) dialFreshTLS(ctx context.Context, network, addr string) (*tls.UConn, error) {
	if !rt.quick {
		return rt.dialChrome(ctx, network, addr)
	}
	limited, cancel := context.WithTimeout(ctx, quickDialLimit)
	defer cancel()
	conn, err := rt.dialChrome(limited, network, addr)
	if err != nil && limited.Err() != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("建立到 %s 的连接超过 %s", addr, quickDialLimit)
	}
	return conn, err
}

func (rt *chromeRoundTripper) dialChrome(ctx context.Context, network, addr string) (*tls.UConn, error) {
	rawConn, err := rt.dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	tlsConfig := &tls.Config{
		ServerName:   host,
		RootCAs:      rt.rootCAs,
		OmitEmptyPsk: true,
	}
	conn := tls.UClient(rawConn, tlsConfig, chrome157ClientHello(), true, false, false)
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func oauthDialAddr(target *url.URL) string {
	host := target.Hostname()
	if port := target.Port(); port != "" {
		return net.JoinHostPort(host, port)
	}
	if strings.EqualFold(target.Scheme, "http") {
		return net.JoinHostPort(host, "80")
	}
	return net.JoinHostPort(host, "443")
}
