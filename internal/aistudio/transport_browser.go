package aistudio

import (
	"context"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"log/slog"
	"net"
	stdhttp "net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	"golang.org/x/sync/singleflight"
	fhttp "github.com/Mag1cFall/fhttp"
	"github.com/Mag1cFall/fhttp/http2"
	fhttptrace "github.com/Mag1cFall/fhttp/httptrace"
	tls "github.com/bogdanfinn/utls"
	"github.com/bogdanfinn/utls/dicttls"
)

const (
	// firefoxPingThreshold 是 Firefox network.http.http2.ping-threshold，连接持续没有收到数据达到该时长时发送 PING
	firefoxPingThreshold = 58 * time.Second
	// firefoxPingTimeout 是 Firefox network.http.http2.ping-timeout，发送 PING 后超过该时长没有收到任何数据时关闭连接
	firefoxPingTimeout = 8 * time.Second
	// replyCheckDelay 是 withResend 的请求每次等待连接、响应头或下一段正文的时长，到时仍未等到便检查所用连接
	replyCheckDelay = 3 * time.Second
	// replyCheckTimeout 是检查时等待 PING 应答的上限，也是建连超过 replyCheckDelay 后再等的时长
	replyCheckTimeout = 2 * time.Second
	// idleCheckThreshold 是连接安静多久后随生成请求发送 PING，与 Chrome 的 connection_at_risk_of_loss_time 相同
	idleCheckThreshold = 10 * time.Second
	// writeBlockLimit 是一次写入的时长上限，超过后新请求不再使用这条连接；关闭连接时也最多等这么久发完队列
	writeBlockLimit = time.Second
	// uploadQueueLimit 是连接的写入队列中的字节数上限，达到后请求正文等队列发出再继续
	uploadQueueLimit = 64 << 10
	// uploadTurn 是排在最前的请求正文多久没有写入后，同一连接上的其余正文可以写入，也是页面后台的大正文开始写入前等其他请求的时长
	uploadTurn = 100 * time.Millisecond
	// slowestUpload 是估计正文何时传完所用的上行速度，单位为字节每秒
	slowestUpload = 16 << 10
	// nssTLSGREASEECHInner 是 NSS 为 TCP ClientHello GREASE ECH 估算的内层 ClientHello 基础字节长度
	nssTLSGREASEECHInner = 217
	// firefoxConnectionTimeout 是 Firefox network.http.connection-timeout，直连 TCP 拨号在系统未先放弃时的上限
	firefoxConnectionTimeout = 90 * time.Second
	// firefoxTLSHandshakeTimeout 是 Firefox network.http.tls-handshake-timeout
	firefoxTLSHandshakeTimeout = 30 * time.Second
	// backupDialDelay 是一条连接拨号与 TLS 握手多久没有完成就另拨一条
	backupDialDelay = 5 * time.Second
	// browserIdleConnTimeout 是 Firefox network.http.http2.timeout，空闲 HTTP/2 连接保留该时长后关闭
	browserIdleConnTimeout = 170 * time.Second
	// firefoxInitialStreamID 是 Firefox 在每条 HTTP/2 连接上首个请求流的 ID
	firefoxInitialStreamID = 3
	// firefoxConnectionWindowUpdate 是 Firefox 在 SETTINGS 后把连接接收窗口开到 12 MiB 的 WINDOW_UPDATE 增量
	firefoxConnectionWindowUpdate = 12517377
	// firefoxStreamWindowUpdate 是 Firefox 在每个请求流 HEADERS 后把流接收窗口开到 12 MiB 的 WINDOW_UPDATE 增量
	firefoxStreamWindowUpdate = 12451840
	// firefoxWindowUpdateThreshold 是 Firefox 累计未确认字节达到后才归还接收窗口的阈值
	firefoxWindowUpdateThreshold = 4 << 20
	// firefoxMaxPersistentConns 对应 network.http.max-persistent-connections-per-server
	// 限制单类请求对同一主机的已建立与建立中连接总数
	firefoxMaxPersistentConns = 6
)

// firefoxDirectDialer 是直连拨号器，按 Firefox network.http.connection-timeout 设置 90 秒上限
var firefoxDirectDialer = &net.Dialer{Timeout: firefoxConnectionTimeout}

// firefoxHTTP2Settings 是 Firefox 159 在每条 HTTP/2 连接开头发送的 SETTINGS
var firefoxHTTP2Settings = map[http2.SettingID]uint32{
	http2.SettingHeaderTableSize:   65536,
	http2.SettingEnablePush:        0,
	http2.SettingInitialWindowSize: 131072,
	http2.SettingMaxFrameSize:      16384,
}

// firefoxHTTP2SettingsOrder 是 firefoxHTTP2Settings 在 SETTINGS 帧中的顺序
var firefoxHTTP2SettingsOrder = []http2.SettingID{
	http2.SettingHeaderTableSize,
	http2.SettingEnablePush,
	http2.SettingInitialWindowSize,
	http2.SettingMaxFrameSize,
}

// firefoxPseudoHeaderOrder 是 Firefox 请求 HEADERS 帧的伪头顺序
var firefoxPseudoHeaderOrder = []string{":method", ":path", ":authority", ":scheme"}

// firefoxStreamPriority 返回 Firefox 按请求目的地与 Priority 头为 HEADERS 帧写入的优先级
// Weight 为帧中的权重字节，实际权重为它加 1
func firefoxStreamPriority(header fhttp.Header) http2.PriorityParam {
	priority, destination := header.Get("Priority"), header.Get("Sec-Fetch-Dest")
	switch {
	case destination == "document" || priority == "u=0" || priority == "u=1":
		return http2.PriorityParam{Weight: 41}
	case destination == "font":
		return http2.PriorityParam{Weight: 31}
	case destination == "image" && priority == "u=4, i":
		return http2.PriorityParam{Weight: 12}
	case destination == "image" && priority != "u=6":
		return http2.PriorityParam{Weight: 11}
	case destination != "image" && priority == "u=6":
		return http2.PriorityParam{Weight: 1}
	}
	return http2.PriorityParam{Weight: 21}
}

// firefoxRequestHeaderOrder 是 Firefox 159 发出官网页面请求的请求头顺序
var firefoxRequestHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"access-control-request-method",
	"access-control-request-headers",
	"referer",
	"sec-purpose",
	"x-aistudio-g1-tier",
	"x-aistudio-visit-id",
	"x-goog-ext-519733851-bin",
	"x-goog-api-key",
	"x-goog-authuser",
	"authorization",
	"content-encoding",
	"content-type",
	"x-user-agent",
	"content-length",
	"origin",
	"sec-fetch-storage-access",
	"cookie",
	"upgrade-insecure-requests",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"sec-fetch-user",
	"if-modified-since",
	"if-none-match",
	"priority",
	"te",
}

// waaHost 是官网 Waa/Create 的主机，其页面脚本先写 authorization 再写 x-goog-authuser
const waaHost = "waa-pa.clients6.google.com"

// clearcutHost 是官网 clearcut 上报的主机，2712 上报脚本同样先写 authorization 再写 x-goog-authuser
const clearcutHost = "play.google.com"

// gapiRequestHeaderOrder 是 Firefox 159 发出官网页面 gapi 请求（Drive discovery 与上传）的请求头顺序
var gapiRequestHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"access-control-request-method",
	"access-control-request-headers",
	"referer",
	"content-type",
	"x-javascript-user-agent",
	"x-requested-with",
	"x-goog-encode-response-if-executable",
	"x-goog-authuser",
	"authorization",
	"x-clientdetails",
	"content-length",
	"origin",
	"sec-fetch-storage-access",
	"cookie",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"priority",
	"te",
}

// uploadStartHeaderOrder 是 Firefox 159 发出官网 /_/upload 可续传上传 start 请求的请求头顺序
var uploadStartHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"referer",
	"x-goog-authuser",
	"x-goog-hash",
	"x-goog-upload-header-content-length",
	"x-goog-upload-header-content-type",
	"x-goog-upload-protocol",
	"x-goog-upload-command",
	"content-type",
	"content-length",
	"origin",
	"cookie",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"te",
}

// uploadFinalizeHeaderOrder 是 Firefox 159 发出官网 /_/upload 上传 finalize 请求的请求头顺序
var uploadFinalizeHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"referer",
	"x-goog-authuser",
	"content-type",
	"x-goog-hash",
	"x-goog-upload-command",
	"x-goog-upload-offset",
	"content-length",
	"origin",
	"cookie",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"te",
}

// noStoreFetchHeaderOrder 是 Firefox 159 以 fetch cache:"no-store" 发出请求的头顺序（带 Pragma/Cache-Control）
// 无正文的 POST 在 orderedHeaderNames 中将 content-length 移到 te 之前
var noStoreFetchHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"content-type",
	"referer",
	"content-length",
	"origin",
	"sec-fetch-storage-access",
	"cookie",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"priority",
	"pragma",
	"cache-control",
	"te",
}

// rotateCookiesHeaderOrder 是 Firefox 159 在 RotateCookiesPage iframe 发 POST /RotateCookies 的头顺序
// 带 Pragma 与 Cache-Control，且 referer 位于 content-type 之前
var rotateCookiesHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"referer",
	"content-type",
	"content-length",
	"origin",
	"cookie",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"priority",
	"pragma",
	"cache-control",
	"te",
}

// gapiHosts 是官网页面 gapi 请求的主机
var gapiHosts = map[string]bool{"clients6.google.com": true, "content.googleapis.com": true}

// feedbackHost 是页面 HaTS 问卷代理 iframe 与问卷请求的主机
const feedbackHost = "feedback-pa.clients6.google.com"

// feedbackRequestHeaderOrder 是 Firefox 159 载入问卷代理 iframe 并从中发出问卷请求的请求头顺序
var feedbackRequestHeaderOrder = []string{
	"user-agent",
	"accept",
	"accept-language",
	"accept-encoding",
	"x-clientdetails",
	"authorization",
	"x-goog-authuser",
	"x-requested-with",
	"x-javascript-user-agent",
	"x-goog-api-key",
	"content-type",
	"x-origin",
	"x-referer",
	"x-goog-encode-response-if-executable",
	"content-length",
	"origin",
	"referer",
	"cookie",
	"upgrade-insecure-requests",
	"sec-fetch-dest",
	"sec-fetch-mode",
	"sec-fetch-site",
	"priority",
	"te",
}

// browserManagedHeaders 是浏览器自行附加、不进入 CORS 预检 access-control-request-headers 的请求头
var browserManagedHeaders = map[string]struct{}{
	"user-agent": {}, "accept": {}, "accept-language": {}, "accept-encoding": {}, "referer": {}, "origin": {}, "cookie": {},
	"content-length": {}, "host": {}, "upgrade-insecure-requests": {}, "sec-fetch-dest": {}, "sec-fetch-mode": {}, "sec-fetch-site": {},
	"sec-fetch-user": {}, "sec-fetch-storage-access": {}, "priority": {}, "te": {},
}

// browserRoundTripper 以 Firefox 159 网络形状执行 HTTP/2 请求并管理 CORS 预检缓存
// mu 保护 preflights，不跨网络 I/O 持有，与 pool.mu 无嵌套加锁关系
type browserRoundTripper struct {
	transport *http2.Transport
	pool      *firefoxConnPool
	mu        sync.Mutex
	// preflights 按 preflightKey 记录 CORS 预检缓存
	preflights map[string]preflightGrant
	// gapiPreflights 仅对 gapiHosts 合并并发的 CORS 预检，使用独立超时上下文防取消传播
	gapiPreflights singleflight.Group
}

// prewarmDual 同时在后台预拨目标主机的匿名连接（供 CORS OPTIONS）与凭据连接（供后续请求）
func (transport *browserRoundTripper) prewarmDual(address string) {
	transport.pool.speculate(address, requestClass{anonymous: true})
	transport.pool.speculate(address, requestClass{anonymous: false})
}

// preflightGrant 是一个 URL 的 CORS 预检缓存：预检响应允许的方法与请求头（小写）各自的到期时刻，与 Firefox nsPreflightCache 相同
type preflightGrant struct {
	methods map[string]time.Time
	headers map[string]time.Time
}

// allows 判断缓存是否覆盖请求：GET 与 POST 不查方法，其余方法与每个脚本设置的请求头都在有效期内
func (grant preflightGrant) allows(method string, headers []string, now time.Time) bool {
	if method != stdhttp.MethodGet && method != stdhttp.MethodPost && !now.Before(grant.methods[method]) {
		return false
	}
	for _, name := range headers {
		if !now.Before(grant.headers[name]) {
			return false
		}
	}
	return true
}

type browserResponseBody struct {
	body        io.ReadCloser
	source      *fhttp.Response
	trailer     stdhttp.Header
	trailerOnce sync.Once
}

// newBrowserRoundTripper 创建 Firefox 159 网络形状的 HTTP/2 传输
func newBrowserRoundTripper(proxyURL string) (stdhttp.RoundTripper, error) {
	proxyURL = strings.TrimSpace(proxyURL)
	var proxyDialer proxydial.ContextDialer = firefoxDirectDialer
	sessions := &firefoxSessionCache{compact: map[firefoxSessionPeer][]compactSession{}}
	if proxyURL != "" {
		parsed, err := url.Parse(proxyURL)
		if err != nil || parsed.Hostname() == "" {
			return nil, fmt.Errorf("代理 URL 无效")
		}
		switch strings.ToLower(parsed.Scheme) {
		case "http", "https":
			sessions.tunnel = true
		case "socks5":
		default:
			return nil, fmt.Errorf("代理协议必须是 http、https 或 socks5")
		}
		proxyDialer, err = proxydial.Dialer(parsed)
		if err != nil {
			return nil, err
		}
	}
	pool := &firefoxConnPool{
		dial: func(ctx context.Context, address string, anonymous bool, timing *connectionTiming) (net.Conn, error) {
			return dialBackup(ctx, timing, func(ctx context.Context, timing *connectionTiming) (net.Conn, error) {
				return dialBrowserTLS(ctx, timing.dialer(proxyDialer, sessions.tunnel), sessions, address, anonymous)
			})
		},
		conns:       map[string][]*http2.ClientConn{},
		experienced: map[*http2.ClientConn]bool{},
		dialing:     map[string]int{},
		silent:      map[*http2.ClientConn]chan struct{}{},
		usage:       map[*http2.ClientConn]*connUsage{},
		network:     localNetwork,
		added:       make(chan struct{}),
	}
	pool.transport = &http2.Transport{
		ConnPool:                   pool,
		ConnectionFlow:             firefoxConnectionWindowUpdate,
		IdleConnTimeout:            browserIdleConnTimeout,
		InitialStreamID:            firefoxInitialStreamID,
		PseudoHeaderOrder:          firefoxPseudoHeaderOrder,
		PushHandler:                &http2.DefaultPushHandler{},
		Settings:                   firefoxHTTP2Settings,
		SettingsOrder:              firefoxHTTP2SettingsOrder,
		StrictMaxConcurrentStreams: true,
		StreamWindowUpdate:         firefoxStreamWindowUpdate,
		WindowUpdateThreshold:      firefoxWindowUpdateThreshold,
	}
	return &browserRoundTripper{preflights: map[string]preflightGrant{}, transport: pool.transport, pool: pool}, nil
}

// connectionTimingKey 是请求 context 中记录该请求自己建立连接各阶段时刻的 *connectionTiming
type connectionTimingKey struct{}

// connectionTiming 记录单次请求自行建连各阶段时刻，复用连接时 dialed 为 false
// mu 保护由 httptrace 回调写入的时刻字段；dialed 在拨号前设置
type connectionTiming struct {
	mu     sync.Mutex
	dialed bool
	// dnsStart 与 dnsDone 是解析目标主机或代理主机的起止时刻，地址为 IP 时为零值
	dnsStart, dnsDone time.Time
	// connectStart 与 connectDone 是与目标主机或代理建立 TCP 连接的起止时刻
	connectStart, connectDone time.Time
	// tunneled 是 HTTP 代理返回 CONNECT 应答的时刻，直连与 SOCKS5 代理时为零值
	tunneled time.Time
}

// dialer 返回记录各阶段时刻的拨号器，tunnel 表示经 HTTP 代理的 CONNECT 隧道
func (timing *connectionTiming) dialer(dialer proxydial.ContextDialer, tunnel bool) proxydial.ContextDialer {
	return tracedDialer{ContextDialer: dialer, timing: timing, tunnel: tunnel}
}

// adopt 把所用那条连接的各阶段时刻 used 记到请求的 timing，请求不记录时刻时 timing 为 nil
func (timing *connectionTiming) adopt(used *connectionTiming) {
	if timing == nil {
		return
	}
	used.mu.Lock()
	defer used.mu.Unlock()
	timing.dnsStart, timing.dnsDone = used.dnsStart, used.dnsDone
	timing.connectStart, timing.connectDone, timing.tunneled = used.connectStart, used.connectDone, used.tunneled
}

func (timing *connectionTiming) mark(at *time.Time) {
	timing.mu.Lock()
	*at = time.Now()
	timing.mu.Unlock()
}

// tracedDialer 以 httptrace 记下拨号的 DNS 与 TCP 起止时刻，经 HTTP 代理时记下 CONNECT 应答时刻
type tracedDialer struct {
	proxydial.ContextDialer
	timing *connectionTiming
	tunnel bool
}

func (dialer tracedDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	timing := dialer.timing
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		DNSStart:     func(httptrace.DNSStartInfo) { timing.mark(&timing.dnsStart) },
		DNSDone:      func(httptrace.DNSDoneInfo) { timing.mark(&timing.dnsDone) },
		ConnectStart: func(string, string) { timing.mark(&timing.connectStart) },
		ConnectDone:  func(string, string, error) { timing.mark(&timing.connectDone) },
	})
	conn, err := dialer.ContextDialer.DialContext(ctx, network, address)
	if err == nil && dialer.tunnel {
		timing.mark(&timing.tunneled)
	}
	return conn, err
}

// firefoxConnPool 按 Firefox 规则选择与复用 HTTP/2 连接，匿名与携带凭据请求分池建连
// mu 保护 conns、experienced、dialing、silent、usage 与 added，持有期间不调用连接的方法，也不进行拨号等网络 I/O
type firefoxConnPool struct {
	transport *http2.Transport
	dial      func(ctx context.Context, address string, anonymous bool, timing *connectionTiming) (net.Conn, error)
	mu        sync.Mutex
	conns     map[string][]*http2.ClientConn
	// experienced 记录握手完成后又分派过请求的连接，即 Firefox 的 IsExperienced
	experienced map[*http2.ClientConn]bool
	// dialing 记录各连接池键正在建立的连接数
	dialing map[string]int
	// silent 是各连接的通道，连接不应答 PING 时关闭，连接关闭后移除
	silent map[*http2.ClientConn]chan struct{}
	// checks 合并同一连接上同时进行的 PING 检查
	checks singleflight.Group
	// usage 是各连接的使用情况，连接关闭后移除
	usage map[*http2.ClientConn]*connUsage
	// network 是所用的网络状态，epoch 是现有连接所属的网络变化次数，disconnected 是上次读到的是否断网
	network      *networkMonitor
	epoch        uint64
	disconnected bool
	// received 是全部连接收到数据的时刻
	received receivedTimes
	// added 在池中加入或移出连接、一次拨号结束时关闭并换新，等待的请求据此改用可用的连接或补上拨号
	added chan struct{}
}

// requestClass 标记请求在连接池中的类别：匿名请求（CORS 预检）与携带凭据的请求按类别建连，优先复用本类连接
type requestClass struct {
	anonymous bool
}

type requestClassKey struct{}

func withRequestClass(ctx context.Context, class requestClass) context.Context {
	return context.WithValue(ctx, requestClassKey{}, class)
}

func requestClassOf(ctx context.Context) requestClass {
	class, _ := ctx.Value(requestClassKey{}).(requestClass)
	return class
}

func poolKey(address string, class requestClass) string {
	if class.anonymous {
		address += "|anonymous"
	}
	return address
}

func (pool *firefoxConnPool) GetClientConn(request *fhttp.Request, address string) (*http2.ClientConn, error) {
	conn, err := pool.get(request.Context(), address)
	if use, ok := request.Context().Value(connUseKey{}).(*connUse); ok && err == nil {
		generating := strings.HasSuffix(request.URL.Path, "/GenerateContent") || strings.HasSuffix(request.URL.Path, "/GenerateImage")
		quiet := generating && !pool.uploading()
		use.hold(conn)
		if quiet {
			pool.probe(conn, address, requestClassOf(request.Context()), use.plain)
		}
	}
	if bound, ok := request.Context().Value(boundConnKey{}).(chan *http2.ClientConn); ok && err == nil {
		select {
		case bound <- conn:
		default:
		}
	}
	return conn, err
}

// uploading 返回账户的连接上是否有按 slowestUpload 估计要 replyCheckTimeout 以上才传完的正文，这时 PING 的应答会排在正文后面
func (pool *firefoxConnPool) uploading() bool {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, usage := range pool.usage {
		if usage.uploads > 0 && time.Duration(usage.uploaded-uptime()) > replyCheckTimeout {
			return true
		}
	}
	return false
}

// probe 在安静了 idleCheckThreshold 以上的连接上发出生成请求或它的 CORS 预检后，不能重发的等 replyCheckDelay、可以重发的等 replyCheckTimeout：其间连接收到过数据时不发 PING，没有收到时发 PING 并按没有应答处理，firefoxPingTimeout 从检查起算的时刻算起；不能重发的随后检查其余连接并立刻拨一条新的
// 连接上还有正文没写出或按 slowestUpload 估计还没传完时等到传完再等一次；plain 为 false 的请求由重发检查其余连接与拨号
func (pool *firefoxConnPool) probe(conn *http2.ClientConn, address string, class requestClass, plain bool) {
	usage := pool.usageOf(conn)
	if usage == nil || time.Duration(uptime()-usage.wire.heard.Load()) < idleCheckThreshold {
		return
	}
	wait := replyCheckDelay
	if !plain {
		wait = replyCheckTimeout
	}
	// since 是请求发出的时刻，start 是检查起算的时刻，连接上还有正文没传完时改为传完后的那一次检查，再等 wait
	since := uptime()
	start, settled := since, true
	var later func()
	later = func() {
		switch {
		case usage.wire.heard.Load() >= since || pool.usageOf(conn) == nil:
			return
		case usage.wire.sending() || pool.uploadLeft(usage) > 0:
			settled = false
			time.AfterFunc(wait, later)
			return
		case !settled:
			start, settled = uptime(), true
			time.AfterFunc(wait, later)
			return
		}
		if pool.checkFrom(conn, start, 0) || !plain {
			return
		}
		pool.checkAll()
		key := poolKey(address, class)
		pool.mu.Lock()
		dialing := pool.dialing[key] > 0
		if !dialing {
			pool.dialing[key]++
		}
		pool.mu.Unlock()
		if !dialing {
			_, _ = pool.connect(context.Background(), address, class, nil)
		}
	}
	time.AfterFunc(wait, later)
}

// get 返回本类可用连接，无则复用另一类已复用连接，仍无则自行拨号（gapiHosts 在途建连时合并等待）
// 单类连接与拨号总数达到 firefoxMaxPersistentConns 时使用被写入堵住的连接，没有时等待池变化或 ctx 取消
func (pool *firefoxConnPool) get(ctx context.Context, address string) (*http2.ClientConn, error) {
	pool.followNetwork()
	class := requestClassOf(ctx)
	key := poolKey(address, class)
	inverted := poolKey(address, requestClass{anonymous: !class.anonymous})
	host, _, _ := net.SplitHostPort(address)
	reuseInflight := gapiHosts[host]
	replacing := ctx.Value(replacingKey{}) != nil
	for {
		pool.mu.Lock()
		added := pool.added
		var reusable []*http2.ClientConn
		if !replacing {
			reusable = append(slices.Clone(pool.conns[key]), pool.experiencedLocked(inverted)...)
		}
		pool.mu.Unlock()
		conn, blocked := pool.pick(reusable)
		if conn != nil {
			return conn, nil
		}
		pool.mu.Lock()
		own, dialing := len(pool.conns[key]), pool.dialing[key]
		full := own+dialing >= firefoxMaxPersistentConns
		if replacing || !full && !(reuseInflight && own == 0 && dialing > 0) {
			pool.dialing[key]++
			pool.mu.Unlock()
			break
		}
		pool.mu.Unlock()
		if full && blocked != nil {
			return blocked, nil
		}
		select {
		case <-added:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	timing, _ := ctx.Value(connectionTimingKey{}).(*connectionTiming)
	if timing != nil {
		timing.dialed = true
	}
	return pool.connect(ctx, address, class, timing)
}

// connect 拨出一条 class 类别的连接并放入池中，调用方已为它计入 dialing，拨号随 ctx 取消而中止
func (pool *firefoxConnPool) connect(ctx context.Context, address string, class requestClass, timing *connectionTiming) (*http2.ClientConn, error) {
	var conn *http2.ClientConn
	var wire *wireConn
	raw, err := pool.dial(ctx, address, class.anonymous, timing)
	if err == nil {
		if ctx.Err() != nil {
			_ = raw.Close()
			err = ctx.Err()
		} else {
			wire = &wireConn{Conn: raw, received: &pool.received}
			wire.heard.Store(uptime())
			conn, err = pool.transport.NewClientConn(wire)
			if err != nil {
				_ = raw.Close()
			}
		}
	}
	key := poolKey(address, class)
	pool.mu.Lock()
	pool.dialing[key]--
	if err == nil {
		pool.conns[key] = append(pool.conns[key], conn)
		pool.silent[conn] = make(chan struct{})
		usage := &connUsage{wire: wire, busy: wire.heard.Load()}
		usage.touch()
		usage.ticker = time.AfterFunc(firefoxPingThreshold, func() { pool.tick(conn) })
		pool.usage[conn] = usage
	}
	pool.notifyLocked()
	pool.mu.Unlock()
	return conn, err
}

// speculate 与 Firefox 为需要预检的跨域请求预先连接实际请求所属的连接类别一样，本类没有连接或拨号且另一类没有可复用的已复用连接时在后台拨出一条
func (pool *firefoxConnPool) speculate(address string, class requestClass) {
	key := poolKey(address, class)
	pool.mu.Lock()
	reusable := pool.experiencedLocked(poolKey(address, requestClass{anonymous: !class.anonymous}))
	pool.mu.Unlock()
	if conn, _ := pool.pick(reusable); conn != nil {
		return
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if len(pool.conns[key])+pool.dialing[key] > 0 {
		return
	}
	pool.dialing[key]++
	go func() { _, _ = pool.connect(context.Background(), address, class, nil) }()
}

// experiencedLocked 返回 key 的已复用连接；调用方持有 mu
func (pool *firefoxConnPool) experiencedLocked(key string) []*http2.ClientConn {
	var found []*http2.ClientConn
	for _, conn := range pool.conns[key] {
		if pool.experienced[conn] {
			found = append(found, conn)
		}
	}
	return found
}

// pick 返回 conns 中第一条可用连接并记为已复用，跳过断网恢复后没有应答与写入堵住的连接，blocked 是写入堵住的第一条
func (pool *firefoxConnPool) pick(conns []*http2.ClientConn) (picked, blocked *http2.ClientConn) {
	for _, conn := range conns {
		usage := pool.usageOf(conn)
		switch {
		case usage == nil:
		case usage.unverified.Load() && !pool.check(conn):
		case !usage.wire.free():
			if blocked == nil {
				blocked = conn
			}
		case conn.CanTakeNewRequest():
			pool.mu.Lock()
			defer pool.mu.Unlock()
			if pool.usage[conn] != nil {
				pool.experienced[conn] = true
			}
			return conn, blocked
		}
	}
	return nil, blocked
}

// usageOf 返回连接的使用情况，连接已关闭时返回 nil
func (pool *firefoxConnPool) usageOf(conn *http2.ClientConn) *connUsage {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.usage[conn]
}

// silence 返回连接不应答 PING 时关闭的通道，连接已关闭时返回 nil
func (pool *firefoxConnPool) silence(conn *http2.ClientConn) <-chan struct{} {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.silent[conn]
}

// check 向连接发送 PING 并返回 replyCheckTimeout 内是否收到数据，没有时把它移出池并关闭它的 silence 通道，其上的请求继续等
// 超过 firefoxPingTimeout 仍没有收到数据时关闭连接，其上的请求以连接没有回应失败；连接上还有正文没有传完时等到传完再判断
// 网络中断过时，等上游重传的数据送达再判断；断网时不检查，返回 true；已移出池的连接不再检查，返回 false
func (pool *firefoxConnPool) check(conn *http2.ClientConn) bool {
	return pool.checkFrom(conn, uptime(), replyCheckTimeout)
}

// checkFrom 与 check 相同，是否收到数据与 firefoxPingTimeout 都从 sent 算起，为 uptime；发出 PING 后等 wait 没有收到数据即按没有回应处理，之后收到的应答或数据让其上的请求继续
// probe 以请求发出的时刻为 sent、wait 为 0 调用：连接此前已等过一段没有收到数据
func (pool *firefoxConnPool) checkFrom(conn *http2.ClientConn, sent int64, wait time.Duration) bool {
	_, err, _ := pool.checks.Do(fmt.Sprintf("%p", conn), func() (any, error) {
		usage := pool.usageOf(conn)
		if usage == nil {
			return nil, errConnSilent
		}
		select {
		case <-pool.silence(conn):
			return nil, errConnSilent
		default:
		}
		if pool.offline() {
			return nil, nil
		}
		replied := make(chan error, 1)
		go func() { replied <- ping(conn) }()
		var alive int64
		var expire func()
		expire = func() {
			if usage.wire.heard.Load() >= sent || pool.usageOf(conn) == nil || pool.offline() {
				return
			}
			if left := max(firefoxPingTimeout-time.Duration(uptime()-sent), pool.uploadLeft(usage), pool.recoveryLeft(usage, sent, &alive)); left > 0 {
				time.AfterFunc(min(left, networkCheckInterval), expire)
				return
			}
			if usage.wire.heard.Load() >= sent {
				return
			}
			pool.network.silentAt.Store(sent)
			usage.wire.fail(errConnSilent)
		}
		time.AfterFunc(networkCheckInterval, expire)
		select {
		case err := <-replied:
			if err == nil {
				usage.unverified.Store(false)
				return nil, nil
			}
		case <-time.After(wait):
			if usage.wire.heard.Load() >= sent {
				usage.unverified.Store(false)
				return nil, nil
			}
		}
		if pool.offline() {
			return nil, nil
		}
		pool.mu.Lock()
		defer pool.mu.Unlock()
		if silent := pool.silent[conn]; silent != nil {
			select {
			case <-silent:
			default:
				pool.removeLocked(conn)
				close(silent)
			}
		}
		return nil, errConnSilent
	})
	return err == nil
}

// offline 返回本机是否断网，断网时记下，恢复后由 followNetwork 检查全部连接
func (pool *firefoxConnPool) offline() bool {
	_, offline := pool.network.current()
	if offline {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		pool.disconnected = true
	}
	return offline
}

// recoveryLeft 返回还要等多久才能确定在 sent 发送 PING 后没有应答的连接已经断开，零或负数表示现在就能确定
// 换了网络或其上的请求都能重发时不等；其他连接也没有收到数据时说明网络不通，继续等
// 网络中断过时，重传的间隔随中断时长倍增，恢复后再等与有数据没送达的时长相同的时间；alive 记下恢复的时刻，为 uptime
func (pool *firefoxConnPool) recoveryLeft(usage *connUsage, sent int64, alive *int64) time.Duration {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if usage.retired || usage.plain == 0 {
		return 0
	}
	if pool.received.last.Load() < sent {
		return networkCheckInterval
	}
	if *alive == 0 {
		*alive = pool.received.since.Load()
	}
	return time.Duration(2**alive - max(usage.wire.heard.Load(), usage.busy) - uptime())
}

// ping 发送 PING 并等待应答，最多等 firefoxPingTimeout
func ping(conn *http2.ClientConn) error {
	ctx, cancel := context.WithTimeout(context.Background(), firefoxPingTimeout)
	defer cancel()
	return conn.Ping(ctx)
}

// tick 在连接 firefoxPingThreshold 没有收到数据时发送 PING，再过 firefoxPingTimeout 仍没有收到数据时关闭连接，与 Firefox 的 Http2Session::ReadTimeoutTick 相同；断网时等到恢复再判断；连接上还有按 slowestUpload 估计没传完的正文时等到传完再判断，PING 排在正文后面
// 约束：由连接的 ticker 依次调用
func (pool *firefoxConnPool) tick(conn *http2.ClientConn) {
	usage := pool.usageOf(conn)
	if usage == nil {
		return
	}
	switch quiet := time.Duration(uptime() - usage.wire.heard.Load()); {
	case quiet < firefoxPingThreshold:
		usage.pinged = false
		usage.ticker.Reset(firefoxPingThreshold - quiet)
	case pool.offline():
		usage.pinged = false
		usage.ticker.Reset(networkCheckInterval)
	case usage.pinged && pool.uploadLeft(usage) > 0:
		usage.ticker.Reset(min(pool.uploadLeft(usage), networkCheckInterval))
	case usage.pinged:
		usage.wire.fail(errConnSilent)
	default:
		usage.pinged = true
		go func() { _ = ping(conn) }()
		usage.ticker.Reset(firefoxPingTimeout)
	}
}

// checkAll 在后台检查池中的全部连接，replyCheckTimeout 内没有收到过数据的连接在得到应答前不接新请求
func (pool *firefoxConnPool) checkAll() {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, conns := range pool.conns {
		for _, conn := range conns {
			if usage := pool.usage[conn]; usage != nil && time.Duration(uptime()-usage.wire.heard.Load()) > replyCheckTimeout {
				usage.unverified.Store(true)
			}
			go pool.check(conn)
		}
	}
}

func (pool *firefoxConnPool) MarkDead(dead *http2.ClientConn) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	pool.removeLocked(dead)
	delete(pool.silent, dead)
	if usage := pool.usage[dead]; usage != nil {
		usage.ticker.Stop()
		delete(pool.usage, dead)
	}
}

// removeLocked 把连接移出池并唤醒等待连接的请求；调用方持有 mu
func (pool *firefoxConnPool) removeLocked(dead *http2.ClientConn) {
	for address, conns := range pool.conns {
		pool.conns[address] = slices.DeleteFunc(conns, func(conn *http2.ClientConn) bool { return conn == dead })
	}
	delete(pool.experienced, dead)
	pool.notifyLocked()
}

// notifyLocked 唤醒等待连接的请求；调用方持有 mu
func (pool *firefoxConnPool) notifyLocked() {
	close(pool.added)
	pool.added = make(chan struct{})
}

// followNetwork 在换了网络或电脑睡眠醒来后让全部连接不再接新请求；断网后以原来的网络恢复时检查全部连接，有应答的继续使用
// 有连接因没有回应而关闭时，检查此后没有收到过数据的连接
func (pool *firefoxConnPool) followNetwork() {
	epoch, offline := pool.network.current()
	pool.mu.Lock()
	defer pool.mu.Unlock()
	restored := pool.disconnected && !offline
	pool.disconnected = offline
	switch {
	case epoch > pool.epoch:
		pool.epoch = epoch
		pool.retireLocked()
	case restored:
		for conn, usage := range pool.usage {
			if !usage.retired {
				usage.unverified.Store(true)
				go pool.check(conn)
			}
		}
	default:
		silentAt := pool.network.silentAt.Load()
		for conn, usage := range pool.usage {
			if silentAt != 0 && !usage.retired && usage.wire.heard.Load() < silentAt && !usage.unverified.Swap(true) {
				go pool.check(conn)
			}
		}
	}
}

// retireLocked 让全部连接不再接新请求：没有请求的立即关闭，有请求的等最后一个做完关闭，空闲满 networkIdleThreshold 的先发送 PING
// 发出的帧与 Firefox 的 nsHttpConnection::CheckForTraffic 与 DontReuse 相同
func (pool *firefoxConnPool) retireLocked() {
	for conn, usage := range pool.usage {
		retired, idle := usage.retired, usage.idle() >= networkIdleThreshold
		usage.retired = true
		switch {
		case usage.uses > 0 && idle:
			go pool.check(conn)
		case usage.uses == 0 && !retired:
			go func() {
				if idle {
					sent, cancel := context.WithCancel(context.Background())
					cancel()
					_ = conn.Ping(sent)
				}
				_ = conn.Shutdown(context.Background())
			}()
		}
	}
	pool.conns = map[string][]*http2.ClientConn{}
	pool.experienced = map[*http2.ClientConn]bool{}
	pool.notifyLocked()
}

// writeBuffers 是 wireConn 写入队列重用的缓冲，元素为 *[]byte
var writeBuffers = sync.Pool{New: func() any { return new([]byte) }}

// wireConn 是池中一条连接的底层连接，写入放进队列后立即返回，由后台 goroutine 依次发出
// HTTP/2 连接在持锁时写入，网络写不出去时锁因此不会被占住
type wireConn struct {
	net.Conn
	// heard 是最近一次收到数据的时刻，为 uptime，received 是所在连接池的
	heard    atomic.Int64
	received *receivedTimes
	// mu 保护以下字段，持有期间不读写网络
	mu sync.Mutex
	// queue 是还没有开始写入的数据，取自 writeBuffers，size 是它与正在写入的一段的总字节数
	queue []*[]byte
	size  int
	// writing 表示后台 goroutine 正在运行，since 是当前这一段开始写入的时刻，为 uptime
	writing bool
	since   int64
	// moved 在当前这一段写完或连接失败时关闭，没有等待方时为 nil
	moved chan struct{}
	// uploads 是正在发送的请求正文，按 order 排列，相同时先开始的在前
	uploads []*uploadBody
	// closing 表示队列发完后关闭连接，err 是连接失败的原因
	closing bool
	err     error
}

// receivedTimes 是收到数据的时刻，为 uptime：last 是最近一次，since 是间隔超过 replyCheckTimeout 之后的第一次
type receivedTimes struct {
	last, since atomic.Int64
}

func (times *receivedTimes) mark(now int64) {
	if now-times.last.Swap(now) > int64(replyCheckTimeout) {
		times.since.Store(now)
	}
}

// uptime 返回进程启动后的时长
func uptime() int64 {
	return int64(time.Since(startedAt))
}

func (conn *wireConn) Read(buffer []byte) (int, error) {
	read, err := conn.Conn.Read(buffer)
	if read > 0 {
		now := uptime()
		conn.heard.Store(now)
		conn.received.mark(now)
	}
	if err != nil {
		conn.mu.Lock()
		defer conn.mu.Unlock()
		if conn.err != nil {
			err = conn.err
		}
	}
	return read, err
}

func (conn *wireConn) Write(data []byte) (int, error) {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	switch {
	case conn.err != nil:
		return 0, conn.err
	case conn.closing:
		return 0, net.ErrClosed
	}
	buffer := writeBuffers.Get().(*[]byte)
	*buffer = append((*buffer)[:0], data...)
	conn.queue = append(conn.queue, buffer)
	conn.size += len(data)
	conn.flushLocked()
	return len(data), nil
}

// flushLocked 启动发出队列的 goroutine；调用方持有 mu
func (conn *wireConn) flushLocked() {
	if !conn.writing {
		conn.writing, conn.since = true, uptime()
		go conn.flush()
	}
}

// flush 依次写入队列中的数据，写完后在需要时关闭连接
func (conn *wireConn) flush() {
	conn.mu.Lock()
	for len(conn.queue) > 0 && conn.err == nil {
		part := conn.queue[0]
		conn.queue[0] = nil
		conn.queue = conn.queue[1:]
		conn.since = uptime()
		conn.mu.Unlock()
		_, err := conn.Conn.Write(*part)
		conn.mu.Lock()
		conn.size -= len(*part)
		writeBuffers.Put(part)
		if conn.err == nil {
			conn.err = err
		}
		conn.moveLocked()
	}
	for _, part := range conn.queue {
		conn.size -= len(*part)
		writeBuffers.Put(part)
	}
	conn.queue, conn.writing = nil, false
	done := conn.closing || conn.err != nil
	conn.mu.Unlock()
	if done {
		_ = conn.Conn.Close()
	}
}

// moveLocked 唤醒等待当前这一段写完的一方；调用方持有 mu
func (conn *wireConn) moveLocked() {
	if conn.moved != nil {
		close(conn.moved)
		conn.moved = nil
	}
}

// movedLocked 返回当前这一段写完或连接失败时关闭的通道；调用方持有 mu
func (conn *wireConn) movedLocked() <-chan struct{} {
	if conn.moved == nil {
		conn.moved = make(chan struct{})
	}
	return conn.moved
}

// Close 发完队列后关闭连接，写入堵住时 writeBlockLimit 后直接关闭；不等待关闭完成
func (conn *wireConn) Close() error {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if conn.closing || conn.err != nil {
		return nil
	}
	conn.closing = true
	if conn.writing {
		time.AfterFunc(writeBlockLimit, func() { conn.fail(net.ErrClosed) })
	}
	conn.flushLocked()
	return nil
}

// fail 立即关闭连接，进行中与之后的读写以 cause 失败
func (conn *wireConn) fail(cause error) {
	conn.mu.Lock()
	if conn.err == nil {
		conn.err = cause
	}
	conn.moveLocked()
	conn.mu.Unlock()
	_ = conn.Conn.Close()
}

// free 返回连接是否能及时写入，正在写入时等当前这一段写完，它超过 writeBlockLimit 时返回 false
func (conn *wireConn) free() bool {
	conn.mu.Lock()
	if !conn.writing {
		conn.mu.Unlock()
		return true
	}
	left, moved := writeBlockLimit-time.Duration(uptime()-conn.since), conn.movedLocked()
	conn.mu.Unlock()
	if left <= 0 {
		return false
	}
	select {
	case <-moved:
		return true
	case <-time.After(left):
		return false
	}
}

// sending 返回连接上是否还有没发完的请求正文或没写出的数据，连接已失败时为 false
func (conn *wireConn) sending() bool {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	return conn.err == nil && (len(conn.uploads) > 0 || conn.size > 0)
}

// drain 等到轮到 body 写入队列，连接失败或请求结束时返回错误
// 排在最前的正文在队列少于 uploadQueueLimit 时写入；它在等对方的流量窗口、超过 uploadTurn 没有写入时，其余的用空出的上行
func (conn *wireConn) drain(body *uploadBody) error {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if !slices.Contains(conn.uploads, body) {
		after := slices.IndexFunc(conn.uploads, func(other *uploadBody) bool { return other.order > body.order })
		if after < 0 {
			after = len(conn.uploads)
		}
		conn.uploads = slices.Insert(conn.uploads, after, body)
	}
	body.waiting = true
	defer func() { body.waiting = false }()
	for conn.err == nil {
		wait := conn.turnLocked(body)
		if wait <= 0 {
			break
		}
		moved := conn.movedLocked()
		conn.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-moved:
		case <-timer.C:
		case <-body.ctx.Done():
		}
		timer.Stop()
		conn.mu.Lock()
		if err := body.ctx.Err(); err != nil {
			return err
		}
	}
	body.started, body.wrote = true, uptime()
	if len(conn.uploads) > 1 {
		// 让其余正文从现在起计时
		conn.moveLocked()
	}
	return conn.err
}

// turnLocked 返回最多再等多久轮到 body 写入，零或负数表示现在就轮到；调用方持有 mu
func (conn *wireConn) turnLocked(body *uploadBody) time.Duration {
	if conn.size >= uploadQueueLimit {
		return math.MaxInt64
	}
	var wait time.Duration
	for _, ahead := range conn.uploads {
		if ahead == body {
			if body.order == 2 && !body.started {
				wait = max(wait, uploadTurn-time.Duration(uptime()-body.wrote))
			}
			break
		}
		if ahead.waiting {
			return math.MaxInt64
		}
		wait = max(wait, uploadTurn-time.Duration(uptime()-ahead.wrote))
	}
	return wait
}

// uploaded 移出已经发完或不再发送的 body，并让后面的正文继续
func (conn *wireConn) uploaded(body *uploadBody) {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	if index := slices.Index(conn.uploads, body); index >= 0 {
		conn.uploads = slices.Delete(conn.uploads, index, index+1)
		conn.moveLocked()
	}
}

// uploadBody 是请求正文，每次读取前等轮到它写入所用连接的队列
type uploadBody struct {
	io.ReadCloser
	ctx  context.Context
	wire *atomic.Pointer[wireConn]
	// order 是同一连接上的先后：0 为不超过 uploadQueueLimit 的正文，1 为其余请求的，2 为页面后台请求的
	order int
	// waiting 表示正在等轮到它写入，started 表示已经轮到过，wrote 是最近一次轮到或创建的时刻，为 uptime；由 wireConn.mu 保护
	waiting, started bool
	wrote            int64
}

// newUploadBody 返回 size 字节的请求正文，size 为负时表示未知
func newUploadBody(ctx context.Context, body io.ReadCloser, size int64, wire *atomic.Pointer[wireConn]) *uploadBody {
	order := 1
	if size >= 0 && size <= uploadQueueLimit {
		order = 0
	} else if ctx.Value(backgroundKey{}) != nil {
		order = 2
	}
	return &uploadBody{ReadCloser: body, ctx: ctx, wire: wire, order: order, wrote: uptime()}
}

func (body *uploadBody) Read(buffer []byte) (int, error) {
	wire := body.wire.Load()
	if wire != nil {
		if err := wire.drain(body); err != nil {
			return 0, err
		}
	}
	read, err := body.ReadCloser.Read(buffer)
	if err != nil && wire != nil {
		wire.uploaded(body)
	}
	return read, err
}

func (body *uploadBody) Close() error {
	if wire := body.wire.Load(); wire != nil {
		wire.uploaded(body)
	}
	return body.ReadCloser.Close()
}

// connUsage 是一条连接的使用情况，uses、busy、retired、uploads 与 uploaded 由 firefoxConnPool.mu 保护
type connUsage struct {
	wire *wireConn
	// ticker 定时调用 tick，pinged 表示 tick 已发送 PING 而还没有收到数据
	ticker *time.Timer
	pinged bool
	// uses 是正在使用连接的请求数，busy 是闲置并收到过数据之后第一个请求开始使用它的时刻，为 uptime，retired 表示不再接新请求
	uses    int
	busy    int64
	retired bool
	// plain 是其中不能重发的请求数，由 firefoxConnPool.mu 保护；unverified 表示断网恢复或其他连接没有回应之后还没有收到应答
	plain      int
	unverified atomic.Bool
	// uploads 是带正文而还没有收到响应头的请求数，uploaded 是按 slowestUpload 估计的正文全部传完的时刻，为 uptime
	uploads  int
	uploaded int64
	// received 是最近一次收到响应头或正文的时刻，为 startedAt 之后的时长
	received atomic.Int64
}

func (usage *connUsage) touch() {
	usage.received.Store(uptime())
}

// idle 返回距最近一次收到响应头或正文的时长
func (usage *connUsage) idle() time.Duration {
	return time.Duration(uptime() - usage.received.Load())
}

// uploadLeft 返回估计连接上的正文还要多久传完，没有正文在传时为零或负数
func (pool *firefoxConnPool) uploadLeft(usage *connUsage) time.Duration {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if usage.uploads == 0 {
		return 0
	}
	return time.Duration(usage.uploaded - uptime())
}

// connUseKey 在上下文中携带 *connUse
type connUseKey struct{}

// connUse 是一个请求正在使用的连接，除 wire 外只在发出请求与读取响应的 goroutine 中访问
type connUse struct {
	pool  *firefoxConnPool
	conn  *http2.ClientConn
	usage *connUsage
	// body 是请求正文的字节数，uploading 表示已计入 usage.uploads，plain 表示请求不能重发
	body      int64
	uploading bool
	plain     bool
	// wire 是请求正文写往的连接
	wire atomic.Pointer[wireConn]
}

// hold 归还原来的连接并改用 conn
func (use *connUse) hold(conn *http2.ClientConn) {
	use.release()
	use.pool.mu.Lock()
	defer use.pool.mu.Unlock()
	if usage := use.pool.usage[conn]; usage != nil {
		if usage.uses == 0 && usage.wire.heard.Load() >= usage.busy {
			usage.busy = uptime()
		}
		usage.uses++
		if use.plain {
			usage.plain++
		}
		use.conn, use.usage = conn, usage
		use.wire.Store(usage.wire)
		if use.body > 0 {
			from := uptime()
			if usage.uploads > 0 {
				from = max(from, usage.uploaded)
			}
			use.uploading = true
			usage.uploads++
			usage.uploaded = from + use.body*int64(time.Second)/slowestUpload
		}
	}
}

// deliveredLocked 记下请求的正文已经传完；调用方持有 pool.mu
func (use *connUse) deliveredLocked() {
	if !use.uploading {
		return
	}
	use.uploading = false
	use.usage.uploads--
}

// release 归还所用连接，它不再接新请求且没有其他请求时关闭
func (use *connUse) release() {
	if use.usage == nil {
		return
	}
	use.pool.mu.Lock()
	defer use.pool.mu.Unlock()
	use.deliveredLocked()
	if use.plain {
		use.usage.plain--
	}
	if use.usage.uses--; use.usage.uses == 0 && use.usage.retired {
		conn := use.conn
		go func() { _ = conn.Shutdown(context.Background()) }()
	}
	use.usage = nil
}

// usedBody 是占用连接的响应体，读完、出错或关闭时归还连接
type usedBody struct {
	io.ReadCloser
	use *connUse
	mu  sync.Mutex
}

func (body *usedBody) Read(buffer []byte) (int, error) {
	read, err := body.ReadCloser.Read(buffer)
	body.mu.Lock()
	defer body.mu.Unlock()
	if read > 0 && body.use.usage != nil {
		body.use.usage.touch()
	}
	if err != nil {
		body.use.release()
	}
	return read, err
}

func (body *usedBody) Close() error {
	err := body.ReadCloser.Close()
	body.mu.Lock()
	defer body.mu.Unlock()
	body.use.release()
	return err
}

// send 发送请求并在响应结束前占用所用的连接
func (transport *browserRoundTripper) send(request *fhttp.Request) (*fhttp.Response, error) {
	_, resend := request.Context().Value(resendKey{}).(int)
	use := &connUse{pool: transport.pool, body: request.ContentLength, plain: !resend}
	request = request.WithContext(context.WithValue(request.Context(), connUseKey{}, use))
	if request.Body != nil && request.Body != fhttp.NoBody {
		wrap := func(body io.ReadCloser) io.ReadCloser { return newUploadBody(request.Context(), body, request.ContentLength, &use.wire) }
		request.Body = wrap(request.Body)
		if again := request.GetBody; again != nil {
			request.GetBody = func() (io.ReadCloser, error) {
				body, err := again()
				if err != nil {
					return nil, err
				}
				return wrap(body), nil
			}
		}
	}
	response, err := transport.transport.RoundTrip(request)
	if err != nil {
		use.release()
		return nil, err
	}
	if use.usage != nil {
		use.usage.touch()
		transport.pool.mu.Lock()
		use.deliveredLocked()
		transport.pool.mu.Unlock()
	}
	response.Body = &usedBody{ReadCloser: response.Body, use: use}
	return response, nil
}

// shutdown 让池中全部连接在已有请求结束后关闭，之后的请求重新拨号
func (pool *firefoxConnPool) shutdown() {
	pool.mu.Lock()
	conns := pool.conns
	pool.conns = map[string][]*http2.ClientConn{}
	pool.experienced = map[*http2.ClientConn]bool{}
	pool.notifyLocked()
	pool.mu.Unlock()
	for _, list := range conns {
		for _, conn := range list {
			go func() { _ = conn.Shutdown(context.Background()) }()
		}
	}
}

// firefoxSessionsPerPeer 对应 network.ssl_tokens_cache_records_per_entry，每 peer 最多保存票据张数
const firefoxSessionsPerPeer = 10

// firefoxSessionPeer 是 Firefox 区分 TLS 会话票据的 peer：主机与连接是否匿名
type firefoxSessionPeer struct {
	host      string
	anonymous bool
}

// compactSession 以扁平字节保存 TLS 会话票据与序列化状态，证书链段经 internSessionCerts 进程内共享
type compactSession struct {
	ticket []byte
	prefix []byte
	certs  string
	suffix []byte
}

// splitSessionCerts 按 utls SessionState.Bytes 格式切分前缀、证书与已验证链段、尾部，解析失败时返回 ok=false
func splitSessionCerts(raw []byte) (prefix []byte, certs string, suffix []byte, ok bool) {
	// 头部定长：version(2) + typ(1) + cipherSuite(2) + createdAt(8) = 13 字节
	if len(raw) < 13+1 {
		return nil, "", nil, false
	}
	pos := 13
	secretLen := int(raw[pos])
	pos += 1 + secretLen
	if pos+3 > len(raw) {
		return nil, "", nil, false
	}
	extraLen := int(raw[pos])<<16 | int(raw[pos+1])<<8 | int(raw[pos+2])
	pos += 3 + extraLen
	// extMasterSecret(1 字节) + earlyData(1 字节)
	if pos+2 > len(raw) {
		return nil, "", nil, false
	}
	pos += 2
	certStart := pos
	// certList（3 字节大端长度前缀）
	if pos+3 > len(raw) {
		return nil, "", nil, false
	}
	certListLen := int(raw[pos])<<16 | int(raw[pos+1])<<8 | int(raw[pos+2])
	pos += 3 + certListLen
	// verifiedChains（3 字节大端长度前缀）
	if pos+3 > len(raw) {
		return nil, "", nil, false
	}
	chainListLen := int(raw[pos])<<16 | int(raw[pos+1])<<8 | int(raw[pos+2])
	pos += 3 + chainListLen
	if pos > len(raw) || pos <= certStart {
		return nil, "", nil, false
	}
	tailStart := pos
	prefix = make([]byte, certStart)
	copy(prefix, raw[:certStart])
	suffix = make([]byte, len(raw)-tailStart)
	copy(suffix, raw[tailStart:])
	return prefix, internSessionCerts(raw[certStart:tailStart]), suffix, true
}

// bytes 把去重保存的 compactSession 还原为与 utls SessionState.Bytes 逐字节一致的编码
func (entry compactSession) bytes() []byte {
	if len(entry.certs) == 0 && len(entry.suffix) == 0 {
		return entry.prefix
	}
	out := make([]byte, len(entry.prefix)+len(entry.certs)+len(entry.suffix))
	n := copy(out, entry.prefix)
	n += copy(out[n:], entry.certs)
	copy(out[n:], entry.suffix)
	return out
}

// pskLength 直接按序列化字节判断票据是否仍可用于 TLS 1.3 恢复并返回 pre_shared_key 扩展字节长度
// 读取 prefix[0:2] 版本、prefix[3:5] 密码套件及尾部倒数 12..4 字节的过期秒数，不可用时返回 0
func (entry compactSession) pskLength() int {
	if len(entry.prefix) < 5 {
		return 0
	}
	tail := entry.suffix
	if len(tail) < 12 {
		if len(entry.certs) == 0 && len(entry.prefix) >= 12 {
			tail = entry.prefix
		} else {
			return 0
		}
	}
	if binary.BigEndian.Uint16(entry.prefix) != tls.VersionTLS13 || time.Now().After(time.Unix(int64(binary.BigEndian.Uint64(tail[len(tail)-12:])), 0)) {
		return 0
	}
	binder := 32
	if binary.BigEndian.Uint16(entry.prefix[3:]) == tls.TLS_AES_256_GCM_SHA384 {
		binder = 48
	}
	return 2 + 2 + len(entry.ticket) + 4 + 2 + 1 + binder
}

// firefoxSessionCache 按 peer 保存服务器下发的 TLS 会话票据（FIFO、单次使用），mu 保护 compact
type firefoxSessionCache struct {
	mu      sync.Mutex
	compact map[firefoxSessionPeer][]compactSession
	// tunnel 表示连接经 HTTP 代理的 CONNECT 隧道建立，Firefox 此时建 socket 时取出的票据在隧道建立后的握手重置中丢弃，再取下一张
	tunnel  bool
	rootCAs *x509.CertPool
}

// take 取出 peer 最早收到且仍能用于 TLS 1.3 恢复的票据与恢复时 pre_shared_key 扩展的长度，途经的不可用票据一并丢弃
func (cache *firefoxSessionCache) take(peer firefoxSessionPeer) (*tls.ClientSessionState, int) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for len(cache.compact[peer]) > 0 {
		entry := cache.compact[peer][0]
		cache.compact[peer] = cache.compact[peer][1:]
		psk := entry.pskLength()
		if psk <= 0 {
			continue
		}
		state, err := tls.ParseSessionState(entry.bytes())
		if err != nil {
			continue
		}
		session, err := tls.NewResumptionState(entry.ticket, state)
		if err != nil {
			continue
		}
		return session, psk
	}
	return nil, 0
}

// nssGREASEECHPayload 按内层基础长度 inner 与 psk 长度计算 GREASE ECH 密文长度（不含 AEAD 标签，单位字节）
// 按 RFC 9849 向上补齐到 32 字节整数倍
func nssGREASEECHPayload(inner int, psk int) uint16 {
	if psk > 0 {
		inner += 4 + psk
	}
	return uint16(inner + 31 - (inner-1)%32)
}

// put 把服务器下发的票据以去重扁平字节存到 peer 名下，已满时丢弃最早收到的一张
func (cache *firefoxSessionCache) put(peer firefoxSessionPeer, session *tls.ClientSessionState) {
	ticket, state, err := session.ResumptionState()
	if err != nil || state == nil {
		return
	}
	encoded, err := state.Bytes()
	if err != nil || len(encoded) == 0 {
		return
	}
	var entry compactSession
	if prefix, certs, suffix, ok := splitSessionCerts(encoded); ok {
		entry = compactSession{ticket: ticket, prefix: prefix, certs: certs, suffix: suffix}
	} else {
		entry = compactSession{ticket: ticket, prefix: encoded}
	}
	cache.mu.Lock()
	if cache.compact == nil {
		cache.compact = map[firefoxSessionPeer][]compactSession{}
	}
	list := append(cache.compact[peer], entry)
	if len(list) > firefoxSessionsPerPeer {
		list = list[1:]
	}
	cache.compact[peer] = list
	cache.mu.Unlock()
}

// handshakeSessions 是一次握手所用的会话缓存：Get 返回为这次握手取出的票据，服务器下发的新票据存到这条连接的 peer 名下
type handshakeSessions struct {
	cache   *firefoxSessionCache
	peer    firefoxSessionPeer
	session *tls.ClientSessionState
}

func (sessions handshakeSessions) Get(string) (*tls.ClientSessionState, bool) {
	return sessions.session, sessions.session != nil
}

func (sessions handshakeSessions) Put(_ string, session *tls.ClientSessionState) {
	if session != nil {
		sessions.cache.put(sessions.peer, session)
	}
}

// dialBackup 以 dial 建立连接，backupDialDelay 内没有完成时另拨一条，另一条先成功时改用它
// 约束：第一条的结果先到时不论成败都直接返回，两条都不通时不比只拨一条晚；两条各记各的时刻，timing 只取所用那条的
func dialBackup(ctx context.Context, timing *connectionTiming, dial func(context.Context, *connectionTiming) (net.Conn, error)) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type dialed struct {
		conn   net.Conn
		timing *connectionTiming
		err    error
	}
	start := func() chan dialed {
		result := make(chan dialed, 1)
		go func() {
			own := &connectionTiming{}
			conn, err := dial(ctx, own)
			result <- dialed{conn, own, err}
		}()
		return result
	}
	// drop 关闭没有用上的一条
	drop := func(result chan dialed) {
		if late := <-result; late.conn != nil {
			_ = late.conn.Close()
		}
	}
	first := start()
	var second chan dialed
	backup := time.NewTimer(backupDialDelay)
	defer backup.Stop()
	for {
		select {
		case <-backup.C:
			second = start()
		case result := <-first:
			if second != nil {
				go drop(second)
			}
			timing.adopt(result.timing)
			return result.conn, result.err
		case result := <-second:
			if result.err == nil {
				go drop(first)
				timing.adopt(result.timing)
				return result.conn, nil
			}
			second = nil
		}
	}
}

// dialBrowserTLS 以 Firefox 159 ClientHello 建立 TLS 连接并要求协商 HTTP/2，握手另设 30 s 超时
// 按 Firefox 时机在建 socket 时取票据；经 HTTP CONNECT 隧道时重置后再取下一张
func dialBrowserTLS(ctx context.Context, dialer proxydial.ContextDialer, sessions *firefoxSessionCache, address string, anonymous bool) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(address)
	peer := firefoxSessionPeer{host: host, anonymous: anonymous}
	session, psk := sessions.take(peer)
	raw, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = raw.Close()
		return nil, err
	}
	if sessions.tunnel {
		session, psk = sessions.take(peer)
	}
	connection := tls.UClient(raw, &tls.Config{ServerName: host, RootCAs: sessions.rootCAs, OmitEmptyPsk: true, ClientSessionCache: handshakeSessions{sessions, peer, session}}, firefox159ClientHello(psk), false, false, false)
	handshakeCtx, cancel := context.WithTimeout(ctx, firefoxTLSHandshakeTimeout)
	defer cancel()
	if err := connection.HandshakeContext(handshakeCtx); err != nil {
		_ = connection.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if protocol := connection.ConnectionState().NegotiatedProtocol; protocol != http2.NextProtoTLS {
		_ = connection.Close()
		return nil, fmt.Errorf("%s 未协商 HTTP/2，实际协议为 %q", address, protocol)
	}
	// 握手完成后清空 UConn 的握手态与扩展列表（Conn.handshakeFn 仍间接引用 UConn），释放 ClientHello、扩展与 ML-KEM 私钥等握手态对象
	connection.HandshakeState = tls.PubClientHandshakeState{}
	connection.Extensions = nil
	return connection.Conn, nil
}

type requestWroteHeadersKey struct{}
type requestSentKey struct{}
type beforeActualRequestKey struct{}

// withRequestWroteHeaders 在主请求（不含 CORS 预检）的 HTTP/2 请求头写入连接后回调 onWrote
func withRequestWroteHeaders(ctx context.Context, onWrote func()) context.Context {
	if onWrote == nil {
		return ctx
	}
	return context.WithValue(ctx, requestWroteHeadersKey{}, onWrote)
}

// withRequestSent 在主请求（不含 CORS 预检）的正文写完后回调 onSent
func withRequestSent(ctx context.Context, onSent func()) context.Context {
	return context.WithValue(ctx, requestSentKey{}, onSent)
}

// withBeforeActualRequest 在主请求的 CORS 预检完成之后、发出主请求之前调用 wait
func withBeforeActualRequest(ctx context.Context, wait func(context.Context)) context.Context {
	if wait == nil {
		return ctx
	}
	return context.WithValue(ctx, beforeActualRequestKey{}, wait)
}

// RoundTrip 按缓存先发 CORS 预检再发送主请求，匿名类别经不带凭据的连接发送
// 收到响应头前失败时清除预检缓存（gapiHosts 在 ctx 取消时保留缓存）
func (transport *browserRoundTripper) RoundTrip(request *stdhttp.Request) (*stdhttp.Response, error) {
	err := transport.ensurePreflight(request)
	if err == nil {
		if wait, ok := request.Context().Value(beforeActualRequestKey{}).(func(context.Context)); ok {
			wait(request.Context())
			err = request.Context().Err()
		}
	}
	var upstream *fhttp.Request
	if err == nil {
		upstreamCtx := request.Context()
		if onWrote, ok := upstreamCtx.Value(requestWroteHeadersKey{}).(func()); ok {
			upstreamCtx = fhttptrace.WithClientTrace(upstreamCtx, &fhttptrace.ClientTrace{WroteHeaders: onWrote})
		}
		if onSent, ok := upstreamCtx.Value(requestSentKey{}).(func()); ok {
			upstreamCtx = fhttptrace.WithClientTrace(upstreamCtx, &fhttptrace.ClientTrace{WroteRequest: func(fhttptrace.WroteRequestInfo) { onSent() }})
		}
		upstream, err = fhttp.NewRequestWithContext(upstreamCtx, request.Method, request.URL.String(), request.Body)
	}
	if err != nil {
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return nil, err
	}
	upstream.Host = request.Host
	upstream.ContentLength = request.ContentLength
	upstream.GetBody = request.GetBody
	if request.Body == stdhttp.NoBody {
		upstream.Body = fhttp.NoBody
		upstream.GetBody = func() (io.ReadCloser, error) { return fhttp.NoBody, nil }
	}
	upstream.Header = make(fhttp.Header, len(request.Header)+2)
	for name, values := range request.Header {
		upstream.Header[name] = append([]string(nil), values...)
	}
	upstream.Header.Set("Te", "trailers")
	upstream.Header[fhttp.HeaderOrderKey] = orderedHeaderNames(upstream.Header, request.URL.Host)
	response, err := transport.roundTrip(upstream, requestClassOf(request.Context()).anonymous)
	if err != nil {
		if !gapiHosts[request.URL.Hostname()] || request.Context().Err() == nil {
			transport.mu.Lock()
			delete(transport.preflights, preflightKey(request))
			transport.mu.Unlock()
		}
		return nil, err
	}
	responseTrailer := standardHeader(response.Trailer)
	responseRequest := new(stdhttp.Request)
	*responseRequest = *request
	responseRequest.Body = nil
	return &stdhttp.Response{
		Status:           response.Status,
		StatusCode:       response.StatusCode,
		Proto:            response.Proto,
		ProtoMajor:       response.ProtoMajor,
		ProtoMinor:       response.ProtoMinor,
		Header:           standardHeader(response.Header),
		Body:             &browserResponseBody{body: response.Body, source: response, trailer: responseTrailer},
		ContentLength:    response.ContentLength,
		TransferEncoding: append([]string(nil), response.TransferEncoding...),
		Close:            response.Close,
		Uncompressed:     response.Uncompressed,
		Trailer:          responseTrailer,
		Request:          responseRequest,
	}, nil
}

// resendKey 是请求 context 中连接出错或没有回应时还可以重发的次数，取值为 1 或 0；0 时只检查连接，不重发
type resendKey struct{}

// withResend 让请求在连接出错或没有回应时换一条连接重发一次，用于 CORS 预检与启动、重建 VM 时等到响应才能继续的请求
func withResend(ctx context.Context) context.Context {
	return context.WithValue(ctx, resendKey{}, 1)
}

// logAccountKey 是请求 context 中写入日志的账户 ID
type logAccountKey struct{}

// logResend 记录换连接重发后成功的请求，cause 为原连接不通的原因；重发后仍失败的请求由发起方以返回的错误记录
func logResend(ctx context.Context, cause error) {
	account, _ := ctx.Value(logAccountKey{}).(string)
	if lease, ok := AccountLeaseFromContext(ctx); ok && account == "" {
		account = lease.Account().ID
	}
	slog.Warn("与上游的连接不通，换一条连接重发", "account", account, "error", cause)
}

// boundConnKey 是请求 context 中接收该请求所用连接的 chan *http2.ClientConn，容量为 1
type boundConnKey struct{}

// replacingKey 标记请求的重发，它总是建立新连接，不受每个主机的连接数上限限制
type replacingKey struct{}

// roundTripAttempt 是请求的一次发送，response 与 err 在它送入结果通道后可读
type roundTripAttempt struct {
	bound  chan *http2.ClientConn
	cancel context.CancelFunc
	// conn 是所用连接，建连完成前为 nil；silent 在它不应答 PING 时关闭
	conn     *http2.ClientConn
	silent   <-chan struct{}
	response *fhttp.Response
	err      error
	// quiet 表示所用连接在 replyCheckTimeout 内没有应答 PING
	quiet bool
	// dropped 表示已出错或不再需要，结果不采用
	dropped bool
}

// attempt 在后台发送一次请求，结束后把自己送入 results
func (transport *browserRoundTripper) attempt(request *fhttp.Request, results chan<- *roundTripAttempt) *roundTripAttempt {
	attempt := &roundTripAttempt{bound: make(chan *http2.ClientConn, 1)}
	ctx, cancel := context.WithCancel(context.WithValue(request.Context(), boundConnKey{}, attempt.bound))
	attempt.cancel = cancel
	request = request.WithContext(ctx)
	go func() {
		attempt.response, attempt.err = transport.send(request)
		results <- attempt
	}()
	return attempt
}

// roundTripResend 发送 withResend 的请求，在 limit 次以内重发，返回先收到的响应
// 连接没有回应或出错、建连超过 replyCheckDelay 与 replyCheckTimeout 之和时换连接重发，并检查池中其余连接；没有出错的那次继续等
// 连不上代理或目标主机时不重发，立即返回错误
func (transport *browserRoundTripper) roundTripResend(request *fhttp.Request, limit int) (*fhttp.Response, error) {
	ctx := request.Context()
	results := make(chan *roundTripAttempt, 2)
	attempts := []*roundTripAttempt{transport.attempt(request, results)}
	running := 1
	defer func() {
		for _, attempt := range attempts {
			if attempt.dropped {
				attempt.cancel()
			}
		}
		if running > 0 {
			go func(running int) {
				for ; running > 0; running-- {
					if late := <-results; late.response != nil {
						_ = late.response.Body.Close()
					}
				}
			}(running)
		}
	}()
	timer := time.NewTimer(replyCheckDelay)
	defer timer.Stop()
	slow := false
	var lost error
	for {
		latest := attempts[len(attempts)-1]
		var failure error
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case conn := <-latest.bound:
			latest.conn, latest.silent = conn, transport.pool.silence(conn)
			timer.Reset(replyCheckDelay)
			continue
		case attempt := <-results:
			running--
			switch {
			case attempt.err == nil && !attempt.dropped:
				for _, other := range attempts {
					other.dropped = other != attempt
				}
				select {
				case attempt.conn = <-attempt.bound:
				default:
				}
				if lost != nil {
					logResend(ctx, lost)
				}
				attempt.response.Body = &checkedBody{ReadCloser: attempt.response.Body, attempt: attempt, pool: transport.pool, host: request.URL.Host, resend: len(attempts) <= limit}
				return attempt.response, nil
			case attempt.err == nil:
				_ = attempt.response.Body.Close()
				continue
			case attempt.dropped:
				continue
			case ctx.Err() != nil:
				return nil, ctx.Err()
			}
			attempt.dropped = true
			failure = attempt.err
			if attempt.quiet {
				failure = silentError(request.URL.Host)
			}
			var operation *net.OpError
			if len(attempts) == 1 && errors.As(failure, &operation) && operation.Op == "dial" {
				return nil, failure
			}
		case <-latest.silent:
			latest.silent, latest.quiet = nil, true
			if len(attempts) > limit {
				continue
			}
			failure = silentError(request.URL.Host)
		case <-timer.C:
			switch {
			case latest.conn != nil:
				go transport.pool.check(latest.conn)
				timer.Reset(replyCheckDelay)
				continue
			case !slow:
				slow = true
				timer.Reset(replyCheckTimeout)
				continue
			case len(attempts) > limit:
				continue
			}
			failure = fmt.Errorf("建立到 %s 的连接超过 %s", request.URL.Host, replyCheckDelay+replyCheckTimeout)
		}
		if len(attempts) > limit {
			if slices.ContainsFunc(attempts, func(attempt *roundTripAttempt) bool { return !attempt.dropped }) {
				continue
			}
			return nil, failure
		}
		lost = failure
		transport.pool.checkAll()
		again := request.WithContext(context.WithValue(ctx, replacingKey{}, true))
		if request.GetBody != nil {
			body, err := request.GetBody()
			if err != nil {
				return nil, err
			}
			again.Body = body
		}
		slow = false
		timer.Reset(replyCheckDelay)
		attempts = append(attempts, transport.attempt(again, results))
		running++
	}
}

// errConnSilent 表示连接不应答 PING
var errConnSilent = errors.New("与上游的连接没有回应")

// silentError 是请求所用连接不应答 PING 的错误
func silentError(host string) error {
	return fmt.Errorf("%w: %s", errConnSilent, host)
}

// interruptedError 是 withResend 请求的正文没有读完就中断的错误，resend 表示请求还可以重发
type interruptedError struct {
	error
	resend bool
}

func (err interruptedError) Unwrap() error { return err.error }

// checkedBody 是 withResend 请求的响应体，读不到数据时每隔 replyCheckDelay 检查连接，正文中断时读取返回 interruptedError
// 还可以重发时连接在 replyCheckTimeout 内没有应答即中断并检查池中其余连接，否则等到连接关闭
type checkedBody struct {
	io.ReadCloser
	attempt *roundTripAttempt
	pool    *firefoxConnPool
	host    string
	resend  bool
}

func (body *checkedBody) Read(buffer []byte) (int, error) {
	var silent atomic.Bool
	done := make(chan struct{})
	defer close(done)
	timer := time.AfterFunc(replyCheckDelay, func() {
		for {
			quiet := !body.pool.check(body.attempt.conn)
			silent.Store(quiet)
			if quiet && body.resend {
				body.attempt.cancel()
				return
			}
			select {
			case <-done:
				return
			case <-time.After(replyCheckDelay):
			}
		}
	})
	defer timer.Stop()
	read, err := body.ReadCloser.Read(buffer)
	if err == nil || err == io.EOF {
		return read, err
	}
	if silent.Load() {
		err = silentError(body.host)
	}
	if body.resend {
		body.pool.checkAll()
	}
	return read, interruptedError{err, body.resend}
}

// roundTrip 经 HTTP/2 按 Firefox HEADERS 帧优先级执行请求，anonymous 标记无凭据连接（如预检与 CSP 报告）
// ctx 结束时立即返回取消并在后台关闭迟到的响应体
func (transport *browserRoundTripper) roundTrip(request *fhttp.Request, anonymous bool) (*fhttp.Response, error) {
	ctx := withRequestClass(request.Context(), requestClass{anonymous: anonymous})
	request = request.WithContext(http2.WithHeaderPriority(ctx, firefoxStreamPriority(request.Header)))
	if limit, ok := ctx.Value(resendKey{}).(int); ok && (request.Body == nil || request.GetBody != nil) {
		return transport.roundTripResend(request, limit)
	}
	type result struct {
		response *fhttp.Response
		err      error
	}
	done := make(chan result, 1)
	go func() {
		response, err := transport.send(request)
		done <- result{response, err}
	}()
	ticker := time.NewTicker(networkCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case value := <-done:
			if value.err != nil && request.Context().Err() != nil {
				return nil, request.Context().Err()
			}
			return value.response, value.err
		case <-ticker.C:
			transport.pool.followNetwork()
		case <-request.Context().Done():
			go func() {
				if value := <-done; value.response != nil {
					_ = value.response.Body.Close()
				}
			}()
			return nil, request.Context().Err()
		}
	}
}

func (body *browserResponseBody) Read(buffer []byte) (int, error) {
	read, err := body.body.Read(buffer)
	if err == io.EOF {
		body.syncTrailer()
	}
	return read, err
}

func (body *browserResponseBody) Close() error {
	err := body.body.Close()
	body.syncTrailer()
	return err
}

func (body *browserResponseBody) syncTrailer() {
	// 主动关闭可能与读取 EOF 并发，避免重复写入同一份响应头。
	body.trailerOnce.Do(func() {
		clear(body.trailer)
		for name, values := range body.source.Trailer {
			body.trailer[name] = append([]string(nil), values...)
		}
	})
}

func (transport *browserRoundTripper) CloseIdleConnections() {
	transport.pool.shutdown()
}

func standardHeader(source fhttp.Header) stdhttp.Header {
	result := make(stdhttp.Header, len(source))
	for name, values := range source {
		result[name] = append([]string(nil), values...)
	}
	return result
}

// preflightKey 返回请求的 CORS 预检缓存键：与 Firefox nsPreflightCache 一样按 URL 与是否携带凭据区分
func preflightKey(request *stdhttp.Request) string {
	if requestClassOf(request.Context()).anonymous {
		return "anonymous " + request.URL.String()
	}
	return request.URL.String()
}

// ensurePreflight 为带 Origin 的跨域 cors 请求按 Firefox 流程检查并发送 CORS 预检
// 携带凭据请求在发匿名预检的同时后台预拨带凭据连接；no-cors 及仅含安全头的 GET/HEAD/POST 不预检
// 预检结果按 Access-Control-Max-Age（默认 5 s，上限 24 h）缓存；gapiHosts 并发预检经 gapiPreflights 合并（30 s 超时）
func (transport *browserRoundTripper) ensurePreflight(request *stdhttp.Request) error {
	origin, err := url.Parse(request.Header.Get("Origin"))
	if request.Method == stdhttp.MethodOptions || request.Header.Get("Sec-Fetch-Mode") == "no-cors" || err != nil || origin.Host == "" || origin.Host == request.URL.Host {
		return nil
	}
	unsafe := corsRequestHeaders(request.Header)
	if len(unsafe) == 0 && (request.Method == stdhttp.MethodGet || request.Method == stdhttp.MethodHead || request.Method == stdhttp.MethodPost) {
		return nil
	}
	class := requestClassOf(request.Context())
	key := preflightKey(request)
	transport.mu.Lock()
	cached := transport.preflights[key].allows(request.Method, unsafe, time.Now())
	transport.mu.Unlock()
	if cached {
		return nil
	}
	if !gapiHosts[request.URL.Hostname()] {
		return transport.sendPreflight(request.Context(), request, key, class, unsafe)
	}
	flightKey := key + "|" + request.Method + "|" + strings.Join(unsafe, ",")
	ch := transport.gapiPreflights.DoChan(flightKey, func() (any, error) {
		transport.mu.Lock()
		hit := transport.preflights[key].allows(request.Method, unsafe, time.Now())
		transport.mu.Unlock()
		if hit {
			return nil, nil
		}
		pfCtx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), 30*time.Second)
		defer cancel()
		return nil, transport.sendPreflight(pfCtx, request, key, class, unsafe)
	})
	select {
	case result := <-ch:
		return result.Err
	case <-request.Context().Done():
		return fmt.Errorf("CORS 预检: %w", request.Context().Err())
	}
}

// sendPreflight 发出单次 CORS 预检请求（连接中断时换连接重发一次）并将允许的方法与请求头写入预检缓存
func (transport *browserRoundTripper) sendPreflight(ctx context.Context, request *stdhttp.Request, key string, class requestClass, unsafe []string) error {
	target := request.URL.String()
	if !class.anonymous {
		port := request.URL.Port()
		if port == "" {
			port = "443"
		}
		transport.pool.speculate(net.JoinHostPort(request.URL.Hostname(), port), class)
	}
	if ctx.Value(resendKey{}) == nil {
		ctx = withResend(ctx)
	}
	preflight, err := fhttp.NewRequestWithContext(ctx, stdhttp.MethodOptions, target, nil)
	if err != nil {
		return err
	}
	preflight.Header = make(fhttp.Header, 14)
	for _, name := range []string{"User-Agent", "Accept-Language", "Accept-Encoding", "Referer", "Origin", "Sec-Fetch-Storage-Access", "Sec-Fetch-Dest", "Sec-Fetch-Mode", "Sec-Fetch-Site"} {
		if value := request.Header.Get(name); value != "" {
			preflight.Header.Set(name, value)
		}
	}
	preflight.Header.Set("Accept", "*/*")
	preflight.Header.Set("Access-Control-Request-Method", request.Method)
	preflight.Header.Set("Access-Control-Request-Headers", strings.Join(unsafe, ","))
	preflight.Header.Set("Priority", "u=4")
	preflight.Header.Set("Te", "trailers")
	preflight.Header[fhttp.HeaderOrderKey] = orderedHeaderNames(preflight.Header, request.URL.Host)
	response, err := transport.roundTrip(preflight, true)
	if err != nil {
		return fmt.Errorf("CORS 预检: %w", err)
	}
	_, _ = io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("CORS 预检返回 HTTP %d", response.StatusCode)
	}
	maxAge := 5 * time.Second
	if seconds, err := strconv.Atoi(response.Header.Get("Access-Control-Max-Age")); err == nil {
		maxAge = min(time.Duration(seconds)*time.Second, 24*time.Hour)
	}
	expiry := time.Now().Add(maxAge)
	transport.mu.Lock()
	grant := transport.preflights[key]
	if grant.headers == nil {
		grant = preflightGrant{methods: map[string]time.Time{}, headers: map[string]time.Time{}}
		transport.preflights[key] = grant
	}
	for _, method := range strings.Split(response.Header.Get("Access-Control-Allow-Methods"), ",") {
		grant.methods[strings.TrimSpace(method)] = expiry
	}
	for _, name := range strings.Split(response.Header.Get("Access-Control-Allow-Headers"), ",") {
		grant.headers[strings.ToLower(strings.TrimSpace(name))] = expiry
	}
	transport.mu.Unlock()
	return nil
}

// corsRequestHeaders 返回需写入预检 access-control-request-headers 的小写非安全请求头名（按字母排序）
// text/plain、multipart/form-data、application/x-www-form-urlencoded 的 content-type 视为安全头
func corsRequestHeaders(headers stdhttp.Header) []string {
	names := make([]string, 0, len(headers))
	for name, values := range headers {
		name = strings.ToLower(name)
		if _, managed := browserManagedHeaders[name]; managed {
			continue
		}
		if name == "content-type" {
			essence, _, _ := strings.Cut(values[0], ";")
			switch strings.ToLower(strings.TrimSpace(essence)) {
			case "text/plain", "multipart/form-data", "application/x-www-form-urlencoded":
				continue
			}
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// requestHeaderOrder 返回目标主机的请求头顺序，waaHost 与 clearcutHost 将 authorization 置于 x-goog-authuser 之前
func requestHeaderOrder(host string) []string {
	if gapiHosts[host] {
		return gapiRequestHeaderOrder
	}
	if host == feedbackHost {
		return feedbackRequestHeaderOrder
	}
	if host != waaHost && host != clearcutHost {
		return firefoxRequestHeaderOrder
	}
	order := slices.Clone(firefoxRequestHeaderOrder)
	authUser, authorization := slices.Index(order, "x-goog-authuser"), slices.Index(order, "authorization")
	order[authUser], order[authorization] = order[authorization], order[authUser]
	return order
}

// orderedHeaderNames 返回按 Firefox 159 顺序排列的全部请求头名，顺序表外按字母序排在末尾
// 上传 start/finalize 与带 Pragma 的请求使用对应专用顺序表；跨源字体将 origin 排在 referer 之前
func orderedHeaderNames(headers fhttp.Header, host string) []string {
	order := requestHeaderOrder(host)
	switch headers.Get("X-Goog-Upload-Command") {
	case "start":
		order = uploadStartHeaderOrder
	case "upload, finalize":
		order = uploadFinalizeHeaderOrder
	}
	if headers.Get("Pragma") != "" {
		if host == "accounts.google.com" {
			order = rotateCookiesHeaderOrder
		} else {
			order = noStoreFetchHeaderOrder
			if headers.Get("Content-Type") == "" {
				order = slices.DeleteFunc(slices.Clone(order), func(name string) bool { return name == "content-length" })
				order = slices.Insert(order, slices.Index(order, "te"), "content-length")
			}
		}
	}
	if headers.Get("Sec-Fetch-Dest") == "font" && !strings.HasPrefix(headers.Get("Referer"), headers.Get("Origin")+"/") {
		order = slices.DeleteFunc(slices.Clone(order), func(name string) bool { return name == "origin" })
		order = slices.Insert(order, slices.Index(order, "referer"), "origin")
	}
	seen := make(map[string]struct{}, len(order))
	for _, name := range order {
		seen[name] = struct{}{}
	}
	remaining := make([]string, 0, len(headers))
	for name := range headers {
		name = strings.ToLower(name)
		if _, ok := seen[name]; ok || name == strings.ToLower(fhttp.HeaderOrderKey) {
			continue
		}
		remaining = append(remaining, name)
	}
	sort.Strings(remaining)
	return append(slices.Clone(order), remaining...)
}

// firefox159ClientHello 返回 Firefox 159 的 TLS ClientHello
// psk 为 pre_shared_key 扩展字节长度，非 0 时省略 session_ticket 并在末尾附加 pre_shared_key
func firefox159ClientHello(psk int) tls.ClientHelloID {
	return tls.ClientHelloID{
		Client:  "Firefox",
		Version: "159",
		SpecFactory: func() (tls.ClientHelloSpec, error) {
			extensions := []tls.TLSExtension{
				&tls.SNIExtension{},
				&tls.ExtendedMasterSecretExtension{},
				&tls.RenegotiationInfoExtension{Renegotiation: tls.RenegotiateOnceAsClient},
				&tls.SupportedCurvesExtension{Curves: []tls.CurveID{
					tls.X25519MLKEM768,
					tls.X25519,
					tls.CurveP256,
					tls.CurveP384,
					tls.CurveP521,
				}},
				&tls.SupportedPointsExtension{SupportedPoints: []byte{tls.PointFormatUncompressed}},
			}
			if psk == 0 {
				extensions = append(extensions, &tls.SessionTicketExtension{})
			}
			extensions = append(extensions,
				&tls.ALPNExtension{AlpnProtocols: []string{"h2", "http/1.1"}},
				&tls.StatusRequestExtension{},
				&tls.DelegatedCredentialsExtension{SupportedSignatureAlgorithms: []tls.SignatureScheme{
					tls.ECDSAWithP256AndSHA256,
					tls.ECDSAWithP384AndSHA384,
					tls.ECDSAWithP521AndSHA512,
					tls.ECDSAWithSHA1,
				}},
				&tls.SCTExtension{},
				&tls.KeyShareExtension{KeyShares: []tls.KeyShare{
					{Group: tls.X25519MLKEM768},
					{Group: tls.X25519},
					{Group: tls.CurveP256},
				}},
				&tls.SupportedVersionsExtension{Versions: []uint16{tls.VersionTLS13, tls.VersionTLS12}},
				&tls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []tls.SignatureScheme{
					tls.ECDSAWithP256AndSHA256,
					tls.ECDSAWithP384AndSHA384,
					tls.ECDSAWithP521AndSHA512,
					tls.PSSWithSHA256,
					tls.PSSWithSHA384,
					tls.PSSWithSHA512,
					tls.PKCS1WithSHA256,
					tls.PKCS1WithSHA384,
					tls.PKCS1WithSHA512,
					tls.ECDSAWithSHA1,
					tls.PKCS1WithSHA1,
				}},
				&tls.PSKKeyExchangeModesExtension{Modes: []uint8{tls.PskModeDHE}},
				&tls.FakeRecordSizeLimitExtension{Limit: 0x4001},
				&tls.UtlsCompressCertExtension{Algorithms: []tls.CertCompressionAlgo{
					tls.CertCompressionZlib,
					tls.CertCompressionBrotli,
					tls.CertCompressionZstd,
				}},
				&tls.GREASEEncryptedClientHelloExtension{
					CandidateCipherSuites: []tls.HPKESymmetricCipherSuite{
						{KdfId: dicttls.HKDF_SHA256, AeadId: dicttls.AEAD_AES_128_GCM},
						{KdfId: dicttls.HKDF_SHA256, AeadId: dicttls.AEAD_CHACHA20_POLY1305},
					},
					CandidatePayloadLens: []uint16{nssGREASEECHPayload(nssTLSGREASEECHInner, psk)},
				},
			)
			if psk > 0 {
				extensions = append(extensions, &tls.UtlsPreSharedKeyExtension{})
			}
			return tls.ClientHelloSpec{
				CipherSuites: []uint16{
					tls.TLS_AES_128_GCM_SHA256,
					tls.TLS_CHACHA20_POLY1305_SHA256,
					tls.TLS_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
					tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
					tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
					tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
					tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
					tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
					tls.TLS_RSA_WITH_AES_128_CBC_SHA,
					tls.TLS_RSA_WITH_AES_256_CBC_SHA,
				},
				CompressionMethods: []byte{tls.CompressionNone},
				Extensions:         extensions,
			}, nil
		},
	}
}
