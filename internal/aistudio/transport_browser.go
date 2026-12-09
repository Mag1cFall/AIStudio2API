package aistudio

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	stdhttp "net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	fhttp "github.com/Mag1cFall/fhttp"
	"github.com/Mag1cFall/fhttp/http2"
	fhttptrace "github.com/Mag1cFall/fhttp/httptrace"
	tls "github.com/bogdanfinn/utls"
	"github.com/bogdanfinn/utls/dicttls"
	"golang.org/x/net/proxy"
	"golang.org/x/sync/singleflight"
)

const (
	// firefoxPingThreshold 是 Firefox network.http.http2.ping-threshold，连接持续未收到帧达到该时长时发送 PING
	firefoxPingThreshold = 58 * time.Second
	// firefoxPingTimeout 是 Firefox network.http.http2.ping-timeout，PING 超过该时长未应答时关闭连接
	firefoxPingTimeout = 8 * time.Second
	// nssTLSGREASEECHInner 是 NSS 为 TCP ClientHello 的 GREASE ECH 估算的内层 ClientHello 基础长度
	nssTLSGREASEECHInner = 217
	// firefoxConnectionTimeout 是 Firefox network.http.connection-timeout，直连 TCP 拨号在系统未先放弃时的上限
	firefoxConnectionTimeout = 90 * time.Second
	// firefoxTLSHandshakeTimeout 是 Firefox network.http.tls-handshake-timeout
	firefoxTLSHandshakeTimeout = 30 * time.Second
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
	// firefoxMaxPersistentConns 是 Firefox network.http.max-persistent-connections-per-server：一类请求对一个主机的已建立与建立中连接数上限
	firefoxMaxPersistentConns = 6
)

// firefoxDirectDialer 是直连拨号器，按 Firefox network.http.connection-timeout 设置 90 秒上限
var firefoxDirectDialer = &net.Dialer{Timeout: firefoxConnectionTimeout}

// firefoxHTTP2Settings 是 Firefox 158 在每条 HTTP/2 连接开头发送的 SETTINGS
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

// firefoxRequestHeaderOrder 是 Firefox 158 发出官网页面请求的请求头顺序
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

// gapiRequestHeaderOrder 是 Firefox 158 发出官网页面 gapi 请求（Drive discovery 与上传）的请求头顺序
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

// uploadStartHeaderOrder 是 Firefox 158 发出官网 /_/upload 可续传上传 start 请求的请求头顺序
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

// uploadFinalizeHeaderOrder 是 Firefox 158 发出官网 /_/upload 上传 finalize 请求的请求头顺序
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

// noStoreFetchHeaderOrder 是 Firefox 158 发出页面脚本以 fetch 的 cache: "no-store" 发出的请求（带 Pragma 与 Cache-Control）的请求头顺序，没有正文的 POST 把 content-length 写在 te 之前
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

// rotateCookiesHeaderOrder 是 Firefox 159 在 RotateCookiesPage iframe 中以 XMLHttpRequest 发出 POST /RotateCookies（带 Pragma 与 Cache-Control）的请求头顺序，referer 在 content-type 之前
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

// feedbackRequestHeaderOrder 是 Firefox 158 载入问卷代理 iframe、从中发出问卷请求的请求头顺序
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
	body    io.ReadCloser
	source  *fhttp.Response
	trailer stdhttp.Header
}

// newBrowserRoundTripper 创建与当前 Camoufox 网络形状一致的 HTTP/2 传输
func newBrowserRoundTripper(proxyURL string) (stdhttp.RoundTripper, error) {
	proxyURL = strings.TrimSpace(proxyURL)
	var proxyDialer proxy.ContextDialer = firefoxDirectDialer
	sessions := &firefoxSessionCache{sessions: map[firefoxSessionPeer][]*tls.ClientSessionState{}}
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
			proxyDialer := timing.dialer(proxyDialer, sessions.tunnel)
			return dialBrowserTLS(ctx, proxyDialer, sessions, address, anonymous)
		},
		conns:       map[string][]*http2.ClientConn{},
		experienced: map[*http2.ClientConn]bool{},
		dialing:     map[string]int{},
		added:       make(chan struct{}),
	}
	pool.transport = &http2.Transport{
		ConnPool:                   pool,
		ConnectionFlow:             firefoxConnectionWindowUpdate,
		IdleConnTimeout:            browserIdleConnTimeout,
		InitialStreamID:            firefoxInitialStreamID,
		PingTimeout:                firefoxPingTimeout,
		PseudoHeaderOrder:          firefoxPseudoHeaderOrder,
		PushHandler:                &http2.DefaultPushHandler{},
		ReadIdleTimeout:            firefoxPingThreshold,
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

// connectionTiming 是一次请求自己建立连接时各阶段的时刻，请求复用已有连接时 dialed 为 false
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

// dialer 返回记录各阶段时刻的拨号器，tunnel 表示经 HTTP 代理的 CONNECT 隧道，timing 为 nil 时原样返回
func (timing *connectionTiming) dialer(dialer proxy.ContextDialer, tunnel bool) proxy.ContextDialer {
	if timing == nil {
		return dialer
	}
	return tracedDialer{ContextDialer: dialer, timing: timing, tunnel: tunnel}
}

// mark 在 timing 的锁内记下一个时刻
func (timing *connectionTiming) mark(at *time.Time) {
	timing.mu.Lock()
	*at = time.Now()
	timing.mu.Unlock()
}

// tracedDialer 以 httptrace 记下拨号的 DNS 与 TCP 起止时刻，经 HTTP 代理时记下 CONNECT 应答时刻
type tracedDialer struct {
	proxy.ContextDialer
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

// firefoxConnPool 按 Firefox 选择 HTTP/2 连接，匿名请求与携带凭据的请求分开建连
type firefoxConnPool struct {
	transport *http2.Transport
	dial      func(ctx context.Context, address string, anonymous bool, timing *connectionTiming) (net.Conn, error)
	mu        sync.Mutex
	conns     map[string][]*http2.ClientConn
	// experienced 记录握手完成后又分派过请求的连接，即 Firefox 的 IsExperienced
	experienced map[*http2.ClientConn]bool
	// dialing 记录各连接池键正在建立的连接数
	dialing map[string]int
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

// poolKey 是地址与请求类别组成的连接池键
func poolKey(address string, class requestClass) string {
	if class.anonymous {
		address += "|anonymous"
	}
	return address
}

func (pool *firefoxConnPool) GetClientConn(request *fhttp.Request, address string) (*http2.ClientConn, error) {
	return pool.get(request.Context(), address)
}

// get 返回 context 所标类别下能接受新请求的连接，没有时取另一类已复用过的连接，仍没有时拨号并使用自己拨出的连接
func (pool *firefoxConnPool) get(ctx context.Context, address string) (*http2.ClientConn, error) {
	class := requestClassOf(ctx)
	key := poolKey(address, class)
	inverted := poolKey(address, requestClass{anonymous: !class.anonymous})
	host, _, _ := net.SplitHostPort(address)
	reuseInflight := gapiHosts[host]
	pool.mu.Lock()
	conn := pool.availableLocked(key, inverted)
	for conn == nil && (len(pool.conns[key])+pool.dialing[key] >= firefoxMaxPersistentConns ||
		reuseInflight && len(pool.conns[key]) == 0 && pool.dialing[key] > 0) {
		added := pool.added
		pool.mu.Unlock()
		select {
		case <-added:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		pool.mu.Lock()
		conn = pool.availableLocked(key, inverted)
	}
	if conn != nil {
		pool.mu.Unlock()
		return conn, nil
	}
	pool.dialing[key]++
	pool.mu.Unlock()
	timing, _ := ctx.Value(connectionTimingKey{}).(*connectionTiming)
	if timing != nil {
		timing.dialed = true
	}
	return pool.connect(ctx, address, class, timing)
}

// connect 拨出一条 class 类别的连接并放入池中，调用方已为它计入 dialing，拨号随 ctx 取消而中止
func (pool *firefoxConnPool) connect(ctx context.Context, address string, class requestClass, timing *connectionTiming) (*http2.ClientConn, error) {
	var conn *http2.ClientConn
	raw, err := pool.dial(ctx, address, class.anonymous, timing)
	if err == nil {
		if ctx.Err() != nil {
			_ = raw.Close()
			err = ctx.Err()
		} else {
			conn, err = pool.transport.NewClientConn(raw)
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
	}
	pool.notifyLocked()
	pool.mu.Unlock()
	return conn, err
}

// speculate 与 Firefox 为需要预检的跨域请求预先连接实际请求所属的连接类别一样，本类没有连接或拨号且另一类没有可复用的已复用连接时在后台拨出一条
func (pool *firefoxConnPool) speculate(address string, class requestClass) {
	key := poolKey(address, class)
	inverted := poolKey(address, requestClass{anonymous: !class.anonymous})
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if len(pool.conns[key])+pool.dialing[key] > 0 {
		return
	}
	if slices.ContainsFunc(pool.conns[inverted], func(conn *http2.ClientConn) bool {
		return pool.experienced[conn] && conn.CanTakeNewRequest()
	}) {
		return
	}
	pool.dialing[key]++
	go func() { _, _ = pool.connect(context.Background(), address, class, nil) }()
}

// availableLocked 返回本类能接受新请求的最早连接并把它记为已复用，没有时返回另一类已复用过的连接
func (pool *firefoxConnPool) availableLocked(key string, inverted string) *http2.ClientConn {
	for _, conn := range pool.conns[key] {
		if conn.CanTakeNewRequest() {
			pool.experienced[conn] = true
			return conn
		}
	}
	for _, conn := range pool.conns[inverted] {
		if pool.experienced[conn] && conn.CanTakeNewRequest() {
			return conn
		}
	}
	return nil
}

func (pool *firefoxConnPool) MarkDead(dead *http2.ClientConn) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for address, conns := range pool.conns {
		pool.conns[address] = slices.DeleteFunc(conns, func(conn *http2.ClientConn) bool { return conn == dead })
	}
	delete(pool.experienced, dead)
	pool.notifyLocked()
}

// notifyLocked 唤醒等待连接的请求
func (pool *firefoxConnPool) notifyLocked() {
	close(pool.added)
	pool.added = make(chan struct{})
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

// firefoxSessionsPerPeer 是 Firefox network.ssl_tokens_cache_records_per_entry 的默认值，即每个 peer 最多保存的会话票据张数
const firefoxSessionsPerPeer = 10

// firefoxSessionPeer 是 Firefox 区分 TLS 会话票据的 peer：主机与连接是否匿名
type firefoxSessionPeer struct {
	host      string
	anonymous bool
}

// firefoxSessionCache 按 peer 保存服务器下发的 TLS 会话票据，与 Firefox 一样先用最早收到的票据，每张只用于一次握手
type firefoxSessionCache struct {
	mu       sync.Mutex
	sessions map[firefoxSessionPeer][]*tls.ClientSessionState
	// tunnel 表示连接经 HTTP 代理的 CONNECT 隧道建立，Firefox 此时建 socket 时取出的票据在隧道建立后的握手重置中丢弃，再取下一张
	tunnel bool
}

// take 取出 peer 最早收到且仍能用于 TLS 1.3 恢复的票据与恢复时 pre_shared_key 扩展的长度，途经的不可用票据一并丢弃
func (cache *firefoxSessionCache) take(peer firefoxSessionPeer) (*tls.ClientSessionState, int) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for len(cache.sessions[peer]) > 0 {
		session := cache.sessions[peer][0]
		cache.sessions[peer] = cache.sessions[peer][1:]
		if ticket, state, _ := session.ResumptionState(); state != nil {
			if encoded, err := state.Bytes(); err == nil {
				if psk := resumptionPSKLength(encoded, len(ticket)); psk > 0 {
					return session, psk
				}
			}
		}
	}
	return nil, 0
}

// resumptionPSKLength 返回以编码为 raw（utls SessionState.Bytes）的 TLS 1.3 客户端会话恢复时 pre_shared_key 扩展的长度，会话不是 TLS 1.3 或票据已过期时为 0
func resumptionPSKLength(raw []byte, ticket int) int {
	if binary.BigEndian.Uint16(raw) != tls.VersionTLS13 || time.Now().After(time.Unix(int64(binary.BigEndian.Uint64(raw[len(raw)-12:])), 0)) {
		return 0
	}
	binder := 32
	if binary.BigEndian.Uint16(raw[3:]) == tls.TLS_AES_256_GCM_SHA384 {
		binder = 48
	}
	return 2 + 2 + ticket + 4 + 2 + 1 + binder
}

// nssGREASEECHPayload 是 NSS 按内层基础长度 inner 与 pre_shared_key 扩展长度 psk 算出的 GREASE ECH 密文长度（不含 AEAD 标签），按 RFC 9849 补齐到 32 字节的整数倍
func nssGREASEECHPayload(inner int, psk int) uint16 {
	if psk > 0 {
		inner += 4 + psk
	}
	return uint16(inner + 31 - (inner-1)%32)
}

// put 把服务器下发的票据存到 peer 名下，已满时丢弃最早收到的一张
func (cache *firefoxSessionCache) put(peer firefoxSessionPeer, session *tls.ClientSessionState) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	sessions := append(cache.sessions[peer], session)
	if len(sessions) > firefoxSessionsPerPeer {
		sessions = sessions[1:]
	}
	cache.sessions[peer] = sessions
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

// dialBrowserTLS 以 Firefox ClientHello 建立 TLS 连接并要求协商 HTTP/2，拨号与 TLS 握手随 ctx 取消而中止（握手另套 30 秒上限），按 Firefox 取票据的时机在建 socket 时与 CONNECT 隧道建立后取用会话票据
func dialBrowserTLS(ctx context.Context, dialer proxy.ContextDialer, sessions *firefoxSessionCache, address string, anonymous bool) (net.Conn, error) {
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
	connection := tls.UClient(raw, &tls.Config{ServerName: host, OmitEmptyPsk: true, ClientSessionCache: handshakeSessions{sessions, peer, session}}, firefox159ClientHello(psk), false, false, false)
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
	return connection, nil
}

type requestWroteHeadersKey struct{}
type beforeActualRequestKey struct{}

// withRequestWroteHeaders 在主请求（不含 CORS 预检）的 HTTP/2 请求头写入连接后回调 onWrote
func withRequestWroteHeaders(ctx context.Context, onWrote func()) context.Context {
	if onWrote == nil {
		return ctx
	}
	return context.WithValue(ctx, requestWroteHeadersKey{}, onWrote)
}

// withBeforeActualRequest 在主请求的 CORS 预检完成之后、发出主请求之前调用 wait
func withBeforeActualRequest(ctx context.Context, wait func(context.Context)) context.Context {
	if wait == nil {
		return ctx
	}
	return context.WithValue(ctx, beforeActualRequestKey{}, wait)
}

// RoundTrip 按缓存先发 CORS 预检再发送请求，context 标为匿名类别的请求经不带凭据的连接发送，请求在收到响应头前失败时清除它的预检缓存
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

// roundTrip 经 HTTP/2 以 Firefox 的 HEADERS 帧优先级执行上游请求，anonymous 表示不携带凭据的请求（CORS 预检与 CSP 报告），请求 context 结束时中止拨号并立即返回
func (transport *browserRoundTripper) roundTrip(request *fhttp.Request, anonymous bool) (*fhttp.Response, error) {
	ctx := withRequestClass(request.Context(), requestClass{anonymous: anonymous})
	request = request.WithContext(http2.WithHeaderPriority(ctx, firefoxStreamPriority(request.Header)))
	type result struct {
		response *fhttp.Response
		err      error
	}
	done := make(chan result, 1)
	go func() {
		response, err := transport.transport.RoundTrip(request)
		done <- result{response, err}
	}()
	select {
	case value := <-done:
		if value.err != nil && request.Context().Err() != nil {
			return nil, request.Context().Err()
		}
		return value.response, value.err
	case <-request.Context().Done():
		go func() {
			if value := <-done; value.response != nil {
				_ = value.response.Body.Close()
			}
		}()
		return nil, request.Context().Err()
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
	clear(body.trailer)
	for name, values := range body.source.Trailer {
		body.trailer[name] = append([]string(nil), values...)
	}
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

// ensurePreflight 为带 Origin 的跨域 cors 请求按 Firefox 的流程先发 CORS 预检：携带凭据的请求先在后台预先拨出带凭据的连接，预检走匿名连接，预检响应允许的方法与请求头按 Access-Control-Max-Age（上限 24 小时）逐个缓存；no-cors 请求与只带安全头的 GET、HEAD、POST 不预检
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

// sendPreflight 发出单次 CORS 预检请求并将允许的方法与请求头写入预检缓存
func (transport *browserRoundTripper) sendPreflight(ctx context.Context, request *stdhttp.Request, key string, class requestClass, unsafe []string) error {
	target := request.URL.String()
	if !class.anonymous {
		port := request.URL.Port()
		if port == "" {
			port = "443"
		}
		transport.pool.speculate(net.JoinHostPort(request.URL.Hostname(), port), class)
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

// corsRequestHeaders 返回页面脚本设置、需要写入预检 access-control-request-headers 的小写请求头名，按字母排序；值为 text/plain、multipart/form-data 或 application/x-www-form-urlencoded 的 content-type 属于 CORS 安全头，不列出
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

// requestHeaderOrder 返回目标主机的请求头顺序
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

// orderedHeaderNames 返回按 Firefox 顺序排列的全部请求头名，顺序表之外的头按字母序排在最后；可续传上传的 start 与 finalize 请求各用一张顺序表，跨源样式表引用的字体在 CORS 加上 origin 之后才写入 referer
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

// firefox159ClientHello 返回 Firefox 159 的 ClientHello
// psk 为 pre_shared_key 扩展长度，非 0 时去掉 session_ticket、末尾加 pre_shared_key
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
