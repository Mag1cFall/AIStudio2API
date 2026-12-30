package aistudio

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// 与官网对齐的 Firefox 159 默认 UA 与编码头，见 docs/protocol.md「协议范围、入口与公共头」
const (
	publicDiscoveryUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:159.0) Gecko/20100101 Firefox/159.0"
	defaultAcceptLanguage    = "en-US,en;q=0.9"
	firefoxAcceptEncoding    = "gzip, deflate, br, zstd"
)

// accountAcceptLanguage 返回账户的 Accept-Language 请求头，未配置语言时回退到默认值
func accountAcceptLanguage(account *Account) string {
	if account != nil {
		if language := account.AcceptLanguage(); language != "" {
			return language
		}
	}
	return defaultAcceptLanguage
}

var makerSuiteAPIKeyPattern = regexp.MustCompile(`"WIu0Nc":"([^"]+)"`)

// ProtocolHeaderProvider 按账户提供官方运行时发现的动态公共头
type ProtocolHeaderProvider interface {
	ProtocolHeaders(context.Context, string) (http.Header, error)
}

// ProtocolHeaderProviderFunc 将函数适配为 ProtocolHeaderProvider
type ProtocolHeaderProviderFunc func(context.Context, string) (http.Header, error)

func (f ProtocolHeaderProviderFunc) ProtocolHeaders(ctx context.Context, accountID string) (http.Header, error) {
	return f(ctx, accountID)
}

// HTTPTransportOptions 定义普通 MakerSuite RPC 的账户与网络依赖
type HTTPTransportOptions struct {
	Pool        *AccountPool
	Signer      *Signer
	Headers     ProtocolHeaderProvider
	GlobalProxy string
}

// accountHTTPClient 保存单个账户当前出口代理对应的 HTTP 客户端
type accountHTTPClient struct {
	proxyURL string
	client   *http.Client
}

// MakerSuiteHTTPTransport 使用账户固定出口发送普通 MakerSuite RPC，可跨 goroutine 并发使用
// 锁归属（各锁彼此独立、不嵌套）：
// - clientsMu：clients 与 accountClients（按代理/账户隔离的 HTTP 客户端）
// - driveMu：driveDiscovered 与 driveStarting；gapiFpMu：gapiFp
// - globalProxy 经 atomic.Pointer 无锁读写
type MakerSuiteHTTPTransport struct {
	pool           *AccountPool
	signer         *Signer
	headers        ProtocolHeaderProvider
	globalProxy    atomic.Pointer[string]
	now            func() time.Time
	clientsMu      sync.Mutex
	clients        map[string]*http.Client
	accountClients map[string]accountHTTPClient
	// driveMu 保护 driveDiscovered 与 driveStarting
	driveMu sync.Mutex
	// driveDiscovered 记录已按官网页面读取 Drive discovery 文档的账户指针，账户删除重导后自动失效
	driveDiscovered map[string]*Account
	// driveStarting 记录正在后台发起 Drive discovery 的账户，通道在 GET discovery 写入网络后关闭
	driveStarting map[string]chan struct{}
	// gapiFpMu 保护按账户缓存的 gapi 指纹字段（appVersion 与 platform）
	gapiFpMu sync.Mutex
	gapiFp   map[string]cachedGapiFingerprint
}

// gapiFingerprint 缓存从账户指纹文件读取的 X-ClientDetails 不变字段
type gapiFingerprint struct {
	appVersion string
	platform   string
}

// cachedGapiFingerprint 绑定账户指针与路径/区域键缓存 gapi 指纹，删除重导同名账户时不带出旧指纹
type cachedGapiFingerprint struct {
	account *Account
	key     string
	fp      gapiFingerprint
}

type accountLeaseContextKey struct{}
type flightAccountContextKey struct{}
type flightPageContextKey struct{}
type accountSelectionObserverContextKey struct{}

// contextWithFlightAccount 剥离单请求租约并注入只读账户指针，供共享内部调用在取消方退出后继续执行
// 若该租约此刻已持有 WAA 页面，一并注入页面以复用发起请求的页面发出共享调用
func contextWithFlightAccount(ctx context.Context, account *Account) context.Context {
	stripped := contextWithoutAccountLease{Context: ctx}
	if account == nil {
		return stripped
	}
	flight := context.WithValue(stripped, flightAccountContextKey{}, account)
	if lease, ok := AccountLeaseFromContext(ctx); ok {
		if worker := pageWorker(account.ID); worker != nil {
			if page := worker.heldPage(lease); page != nil {
				flight = context.WithValue(flight, flightPageContextKey{}, page)
			}
		}
	}
	return flight
}

// flightAccountFromContext 返回共享内部调用上下文中绑定的只读账户指针
func flightAccountFromContext(ctx context.Context) (*Account, bool) {
	account, ok := ctx.Value(flightAccountContextKey{}).(*Account)
	return account, ok
}

// flightPageFromContext 返回共享内部调用上下文中绑定的发起请求所在的页面
func flightPageFromContext(ctx context.Context) (workerRuntime, bool) {
	page, ok := ctx.Value(flightPageContextKey{}).(workerRuntime)
	return page, ok
}

type residentCatalogContextKey struct{}

// ContextWithResidentCatalog 返回要求账户目录读取在常驻 Worker 的页面上进行、不临时载入页面的 ctx
func ContextWithResidentCatalog(ctx context.Context) context.Context {
	return context.WithValue(ctx, residentCatalogContextKey{}, true)
}

// ResidentCatalog 判断 ctx 是否要求账户目录读取在常驻 Worker 的页面上进行
func ResidentCatalog(ctx context.Context) bool {
	resident, _ := ctx.Value(residentCatalogContextKey{}).(bool)
	return resident
}

// ContextWithAccountLease 将上层已持有的租约传给协议传输
func ContextWithAccountLease(ctx context.Context, lease *AccountLease) context.Context {
	return context.WithValue(ctx, accountLeaseContextKey{}, lease)
}

// authRenewalSkipKey 是认证失败时不续签的请求上下文键
type authRenewalSkipKey struct{}

// ContextWithoutAuthRenewal 返回认证失败时不续签、直接返回认证失败原因的请求上下文
func ContextWithoutAuthRenewal(ctx context.Context) context.Context {
	return context.WithValue(ctx, authRenewalSkipKey{}, true)
}

// AuthRenewalSkipped 报告 ctx 是否由 ContextWithoutAuthRenewal 标记
func AuthRenewalSkipped(ctx context.Context) bool {
	skipped, _ := ctx.Value(authRenewalSkipKey{}).(bool)
	return skipped
}

// AccountLeaseFromContext 返回当前请求上下文携带的账户租约（缺失或账户为空时返回 false）
func AccountLeaseFromContext(ctx context.Context) (*AccountLease, bool) {
	lease, ok := ctx.Value(accountLeaseContextKey{}).(*AccountLease)
	return lease, ok && lease != nil && lease.Account() != nil
}

// ContextWithAccountSelectionObserver 观察请求最终取得的账户租约
func ContextWithAccountSelectionObserver(ctx context.Context, observer func(*AccountLease)) context.Context {
	return context.WithValue(ctx, accountSelectionObserverContextKey{}, observer)
}

func observeAccountSelection(ctx context.Context, lease *AccountLease) {
	if observer, ok := ctx.Value(accountSelectionObserverContextKey{}).(func(*AccountLease)); ok {
		observer(lease)
	}
}

// NewMakerSuiteHTTPTransport 初始化普通 MakerSuite 传输并校验 GlobalProxy 可建立客户端
func NewMakerSuiteHTTPTransport(options HTTPTransportOptions) (*MakerSuiteHTTPTransport, error) {
	signer := options.Signer
	if signer == nil {
		signer = NewSigner()
	}
	transport := &MakerSuiteHTTPTransport{
		pool:            options.Pool,
		signer:          signer,
		headers:         options.Headers,
		now:             time.Now,
		clients:         make(map[string]*http.Client),
		accountClients:  make(map[string]accountHTTPClient),
		driveDiscovered: make(map[string]*Account),
		driveStarting:   make(map[string]chan struct{}),
		gapiFp:          make(map[string]cachedGapiFingerprint),
	}
	if err := transport.SetGlobalProxy(options.GlobalProxy); err != nil {
		return nil, err
	}
	return transport, nil
}

// GlobalProxy 返回当前默认出口代理
func (t *MakerSuiteHTTPTransport) GlobalProxy() string {
	if proxy := t.globalProxy.Load(); proxy != nil {
		return *proxy
	}
	return ""
}

// SetGlobalProxy 替换默认出口代理并校验可建立代理客户端，不中断进行中的请求
func (t *MakerSuiteHTTPTransport) SetGlobalProxy(proxy string) error {
	trimmed := strings.TrimSpace(proxy)
	if _, err := t.clientForProxy(trimmed); err != nil {
		return err
	}
	t.globalProxy.Store(&trimmed)
	return nil
}

// sendHTTP 发送 HTTP 请求，请求失败时错误中的地址不含查询参数
func sendHTTP(client *http.Client, request *http.Request) (*http.Response, error) {
	response, err := client.Do(request)
	var requestErr *url.Error
	if errors.As(err, &requestErr) {
		requestErr.URL, _, _ = strings.Cut(requestErr.URL, "?")
	}
	return response, err
}

// DiscoverPublicHeaders 从 AI Studio 首页提取 WIu0Nc 等公开头，见 docs/protocol.md「协议范围、入口与公共头」
func DiscoverPublicHeaders(ctx context.Context, client *http.Client) (http.Header, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, aiStudioOrigin+"/", nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", publicDiscoveryUserAgent)
	request.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	request.Header.Set("Accept-Language", defaultAcceptLanguage)
	request.Header.Set("Accept-Encoding", firefoxAcceptEncoding)
	request.Header.Set("Upgrade-Insecure-Requests", "1")
	request.Header.Set("Sec-Fetch-Dest", "document")
	request.Header.Set("Sec-Fetch-Mode", "navigate")
	request.Header.Set("Sec-Fetch-Site", "none")
	request.Header.Set("Sec-Fetch-User", "?1")
	request.Header.Set("Priority", "u=0, i")
	response, err := sendHTTP(client, request)
	if err != nil {
		return nil, fmt.Errorf("读取 AI Studio 首页: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("AI Studio 首页返回 HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("读取 AI Studio 首页正文: %w", err)
	}
	match := makerSuiteAPIKeyPattern.FindSubmatch(body)
	if match == nil {
		return nil, fmt.Errorf("AI Studio 首页缺少 WIu0Nc")
	}
	visitID, err := newVisitID()
	if err != nil {
		return nil, err
	}
	return http.Header{
		"User-Agent":          []string{publicDiscoveryUserAgent},
		"X-Aistudio-Visit-Id": []string{visitID},
		"X-Goog-Api-Key":      []string{string(match[1])},
		"X-Goog-Authuser":     []string{"0"},
		"X-User-Agent":        []string{"grpc-web-javascript/0.1"},
	}, nil
}

func newVisitID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", fmt.Errorf("生成 AI Studio visit ID: %w", err)
	}
	value[6] = value[6]&0x0f | 0x40
	value[8] = value[8]&0x3f | 0x80
	uuid := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		value[0:4], value[4:6], value[6:8], value[8:10], value[10:16],
	)
	return "v1_" + base64.StdEncoding.EncodeToString([]byte(uuid)), nil
}

// NewProxyHTTPClient 创建普通 HTTP、HTTPS 或 SOCKS5 固定出口客户端
func NewProxyHTTPClient(proxyURL string) (*http.Client, error) {
	roundTripper, err := newBrowserRoundTripper(proxyURL)
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: roundTripper}, nil
}

// UploadAssistantFile 按官网对话面板的 /_/upload 可续传协议上传附件并返回上传路径
// 两阶段协议（start → upload, finalize）见 docs/build.md「附件上传」
func (t *MakerSuiteHTTPTransport) UploadAssistantFile(ctx context.Context, accountID string, blob Blob) (string, error) {
	lease, owned, err := resolveAccountLease(ctx, t.pool, AccountSelection{AccountID: accountID})
	if err != nil {
		return "", err
	}
	if owned {
		defer lease.Release()
	}
	account := lease.Account()
	public, err := t.headers.ProtocolHeaders(ctx, account.ID)
	if err != nil {
		return "", fmt.Errorf("读取账户动态公共头: %w", err)
	}
	client, err := t.clientForAccount(account)
	if err != nil {
		return "", err
	}
	rawData := blob.Bytes()
	digest := blob.SHA256()
	hash := "sha256=" + base64.StdEncoding.EncodeToString(digest[:])
	send := func(address string, header http.Header, body []byte) (http.Header, []byte, error) {
		state, err := lease.ReloadStorageState()
		if err != nil {
			return nil, nil, fmt.Errorf("读取账户 storage state: %w", err)
		}
		cookie, err := state.CookieHeader(address, t.now())
		if err != nil {
			return nil, nil, err
		}
		header.Set("User-Agent", public.Get("User-Agent"))
		header.Set("Accept", "*/*")
		header.Set("Accept-Language", accountAcceptLanguage(account))
		header.Set("Accept-Encoding", firefoxAcceptEncoding)
		header.Set("Origin", aiStudioOrigin)
		header.Set("Referer", aiStudioOrigin+"/")
		header.Set("Sec-Fetch-Dest", "empty")
		header.Set("Sec-Fetch-Mode", "cors")
		header.Set("Sec-Fetch-Site", "same-origin")
		if account.Config.AuthUser > 0 {
			header.Set("X-Goog-Authuser", strconv.Itoa(account.Config.AuthUser))
		}
		header.Set("Cookie", cookie)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
		if err != nil {
			return nil, nil, fmt.Errorf("创建写代码助手附件上传请求: %w", err)
		}
		request.Header = header
		response, err := sendHTTP(client, request)
		if err != nil {
			return nil, nil, fmt.Errorf("执行写代码助手附件上传: %w", err)
		}
		defer response.Body.Close()
		if setCookies := response.Header.Values("Set-Cookie"); len(setCookies) > 0 {
			if err := lease.MergeSetCookieHeaders(setCookies, address, t.now()); err != nil {
				return nil, nil, fmt.Errorf("合并写代码助手附件上传响应 Cookie: %w", err)
			}
		}
		raw, err := io.ReadAll(response.Body)
		if err != nil {
			return nil, nil, fmt.Errorf("读取写代码助手附件上传响应: %w", err)
		}
		if response.StatusCode != http.StatusOK {
			return nil, nil, DecodeRPCError(assistantUploadMethod, response.StatusCode, raw)
		}
		return response.Header, raw, nil
	}
	header, _, err := send(aiStudioOrigin+"/_/upload", http.Header{
		"Content-Type":                        {"application/x-www-form-urlencoded;charset=utf-8"},
		"X-Goog-Upload-Header-Content-Length": {strconv.Itoa(len(rawData))},
		"X-Goog-Upload-Header-Content-Type":   {blob.MIME},
		"X-Goog-Hash":                         {hash},
		"X-Goog-Upload-Protocol":              {"resumable"},
		"X-Goog-Upload-Command":               {"start"},
	}, nil)
	if err != nil {
		return "", err
	}
	address := header.Get("X-Goog-Upload-URL")
	if address == "" {
		return "", fmt.Errorf("写代码助手附件上传响应缺少 X-Goog-Upload-URL")
	}
	_, raw, err := send(address, http.Header{
		"Content-Type":          {blob.MIME},
		"X-Goog-Hash":           {hash},
		"X-Goog-Upload-Command": {"upload, finalize"},
		"X-Goog-Upload-Offset":  {"0"},
	}, rawData)
	if err != nil {
		return "", err
	}
	path := strings.TrimSpace(string(raw))
	if path == "" {
		return "", fmt.Errorf("写代码助手附件上传响应缺少上传路径")
	}
	return path, nil
}

// Do 发送普通 MakerSuite RPC 并由响应 Body 持有账户租约直到读完或关闭
// 账户存在 WAA Worker 时，pageIssuedRPCs 与页面上下文标记的请求改经页面发出
func (t *MakerSuiteHTTPTransport) Do(ctx context.Context, rpc RPCRequest) (*RPCResponse, error) {
	var lease *AccountLease
	var owned bool
	var account *Account
	if flightAccount, ok := flightAccountFromContext(ctx); ok && flightAccount.ID == rpc.AccountID && t.pool.isCurrentAccount(flightAccount) {
		account = flightAccount
	} else {
		var err error
		lease, owned, err = resolveAccountLease(ctx, t.pool, AccountSelection{AccountID: rpc.AccountID})
		if err != nil {
			return nil, err
		}
		account = lease.Account()
	}
	releaseOnError := func(requestErr error) error {
		if !owned {
			return requestErr
		}
		return errors.Join(requestErr, lease.Release())
	}
	finish := func() error {
		if owned {
			return lease.Release()
		}
		return nil
	}
	if worker := pageWorker(account.ID); worker != nil && (pageIssuedRPCs[rpc.Method] || ctx.Value(pageIssuedKey{}) != nil) {
		response, err := worker.SendPageRPC(ctx, t.signer, rpc)
		if err != nil {
			return nil, releaseOnError(fmt.Errorf("页面发送 MakerSuite %s 请求: %w", rpc.Method, err))
		}
		response.Body = &leaseResponseBody{body: response.Body, finish: finish}
		return response, nil
	}
	var headers http.Header
	var flightGen uint64
	var err error
	if lease != nil {
		_, headers, err = prepareProtocolHeaders(ctx, lease, rpc, t.signer, t.headers, t.now(), true)
	} else {
		_, flightGen, headers, err = prepareProtocolHeadersForAccount(ctx, t.pool, account, rpc, t.signer, t.headers, t.now(), true)
	}
	if err != nil {
		return nil, releaseOnError(err)
	}
	var reqBody io.Reader
	var pb protectedBody
	if len(rpc.BodyParts) > 0 {
		pb = protectedBody{parts: rpc.BodyParts}
		reqBody = pb.Reader()
	} else {
		reqBody = bytes.NewReader(rpc.Body)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, rpc.URL, reqBody)
	if err != nil {
		return nil, releaseOnError(fmt.Errorf("创建 MakerSuite %s 请求: %w", rpc.Method, err))
	}
	if len(rpc.BodyParts) > 0 {
		request.ContentLength = int64(pb.Len())
		request.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(pb.Reader()), nil }
	}
	request.Header = headers
	client, err := t.clientForAccount(account)
	if err != nil {
		return nil, releaseOnError(err)
	}
	response, err := sendHTTP(client, request)
	if err != nil {
		return nil, releaseOnError(fmt.Errorf("执行 MakerSuite %s 请求: %w", rpc.Method, err))
	}
	if setCookies := response.Header.Values("Set-Cookie"); len(setCookies) > 0 {
		var mergeErr error
		if lease != nil {
			mergeErr = lease.MergeSetCookieHeaders(setCookies, rpc.URL, t.now())
		} else {
			_, mergeErr = t.pool.mergeCookiesFor(account, true, flightGen, []CookieBatch{{RequestURL: rpc.URL, Headers: setCookies}}, t.now())
		}
		if mergeErr != nil {
			_ = response.Body.Close()
			return nil, releaseOnError(fmt.Errorf("合并 MakerSuite %s 响应 Cookie: %w", rpc.Method, mergeErr))
		}
	}
	body := &leaseResponseBody{body: response.Body, finish: finish}
	return &RPCResponse{StatusCode: response.StatusCode, Header: response.Header.Clone(), Body: body}, nil
}

// pageIssuedRPCs 是官网页面为对话附件上传自己发出的 RPC，账户有 WAA Worker 时由页面以页面的登录凭据发出
var pageIssuedRPCs = map[string]bool{"GenerateAccessToken": true, "GetAppFolder": true}

// FetchStatic 经账户的固定出口以 GET 读取官网静态资源
func (t *MakerSuiteHTTPTransport) FetchStatic(ctx context.Context, accountID string, address string) ([]byte, error) {
	account, err := t.pool.Account(accountID)
	if err != nil {
		return nil, err
	}
	client, err := t.clientForProxy(account.EffectiveProxy(t.GlobalProxy()))
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	priority := ""
	if parsed, err := url.Parse(address); err == nil && camoufoxnative.FrontendBundle(parsed) {
		priority = "u=1"
	}
	headers := subresourceHeaders(address, "*/*", "script", priority)
	headers.Set("User-Agent", publicDiscoveryUserAgent)
	headers.Set("Accept-Language", accountAcceptLanguage(account))
	headers.Set("Accept-Encoding", firefoxAcceptEncoding)
	request.Header = headers
	response, err := sendHTTP(client, request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	return io.ReadAll(response.Body)
}

// CloseIdleConnections 关闭全部固定出口的空闲连接
func (t *MakerSuiteHTTPTransport) CloseIdleConnections() {
	t.clientsMu.Lock()
	defer t.clientsMu.Unlock()
	for _, client := range t.clients {
		client.CloseIdleConnections()
	}
	for _, entry := range t.accountClients {
		entry.client.CloseIdleConnections()
	}
}

// clientForAccount 返回账户专用的固定出口客户端，与每账户一个浏览器的 Firefox 一致，按账户隔离连接池、预检缓存与 TLS 票据缓存
func (t *MakerSuiteHTTPTransport) clientForAccount(account *Account) (*http.Client, error) {
	proxyURL := account.EffectiveProxy(t.GlobalProxy())
	t.clientsMu.Lock()
	if entry, ok := t.accountClients[account.ID]; ok && entry.proxyURL == proxyURL {
		t.clientsMu.Unlock()
		return entry.client, nil
	}
	client, err := NewProxyHTTPClient(proxyURL)
	if err != nil {
		t.clientsMu.Unlock()
		return nil, err
	}
	previous := t.accountClients[account.ID].client
	t.accountClients[account.ID] = accountHTTPClient{proxyURL: proxyURL, client: client}
	t.clientsMu.Unlock()
	if previous != nil {
		t.driveMu.Lock()
		delete(t.driveDiscovered, account.ID)
		t.driveMu.Unlock()
		previous.CloseIdleConnections()
	}
	return client, nil
}

// InvalidateAccountDrive 清除指定账户缓存的 Drive discovery 标记与 gapi 指纹字段
func (t *MakerSuiteHTTPTransport) InvalidateAccountDrive(accountID string) {
	t.driveMu.Lock()
	delete(t.driveDiscovered, accountID)
	t.driveMu.Unlock()
	t.gapiFpMu.Lock()
	delete(t.gapiFp, accountID)
	t.gapiFpMu.Unlock()
}

// PrewarmDriveUpload 后台预拨 content.googleapis.com 与 clients6.google.com 的匿名及凭据连接
// 匿名连接供 CORS 预检，凭据连接供上传与 discovery，降低首次冷上传的 TLS 握手延迟
func (t *MakerSuiteHTTPTransport) PrewarmDriveUpload(ctx context.Context, accountID string) {
	var account *Account
	if lease, ok := AccountLeaseFromContext(ctx); ok && lease.Account() != nil && lease.Account().ID == accountID {
		account = lease.Account()
	} else if flightAccount, ok := flightAccountFromContext(ctx); ok && flightAccount.ID == accountID {
		account = flightAccount
	} else {
		account, _ = t.pool.Account(accountID)
	}
	if account == nil {
		return
	}
	client, err := t.clientForAccount(account)
	if err != nil {
		return
	}
	if rt, ok := client.Transport.(*browserRoundTripper); ok {
		rt.prewarmDual("content.googleapis.com:443")
		t.driveMu.Lock()
		discovered := t.driveDiscovered[account.ID] == account
		t.driveMu.Unlock()
		if !discovered {
			rt.prewarmDual("clients6.google.com:443")
		}
	}
}

// clientForProxy 返回按代理共用的无凭据客户端，供不带账户 Cookie 与授权头的公开静态资源请求使用
func (t *MakerSuiteHTTPTransport) clientForProxy(proxyURL string) (*http.Client, error) {
	t.clientsMu.Lock()
	defer t.clientsMu.Unlock()
	if client := t.clients[proxyURL]; client != nil {
		return client, nil
	}
	client, err := NewProxyHTTPClient(proxyURL)
	if err != nil {
		return nil, err
	}
	t.clients[proxyURL] = client
	return client, nil
}

func prepareProtocolHeaders(
	ctx context.Context,
	lease *AccountLease,
	rpc RPCRequest,
	signer *Signer,
	provider ProtocolHeaderProvider,
	now time.Time,
	includeCookie bool,
) (StorageState, http.Header, error) {
	state, err := lease.ReloadStorageState()
	if err != nil {
		return StorageState{}, nil, fmt.Errorf("读取账户 storage state: %w", err)
	}
	return buildProtocolHeaders(ctx, lease.Account(), state, rpc, signer, provider, now, includeCookie)
}

func prepareProtocolHeadersForAccount(
	ctx context.Context,
	pool *AccountPool,
	account *Account,
	rpc RPCRequest,
	signer *Signer,
	provider ProtocolHeaderProvider,
	now time.Time,
	includeCookie bool,
) (StorageState, uint64, http.Header, error) {
	state, generation, err := pool.reloadStorageStateWithGeneration(account)
	if err != nil {
		return StorageState{}, 0, nil, fmt.Errorf("读取账户 storage state: %w", err)
	}
	builtState, headers, err := buildProtocolHeaders(ctx, account, state, rpc, signer, provider, now, includeCookie)
	return builtState, generation, headers, err
}

func buildProtocolHeaders(
	ctx context.Context,
	account *Account,
	state StorageState,
	rpc RPCRequest,
	signer *Signer,
	provider ProtocolHeaderProvider,
	now time.Time,
	includeCookie bool,
) (StorageState, http.Header, error) {
	publicHeaders, err := provider.ProtocolHeaders(ctx, account.ID)
	if err != nil {
		return StorageState{}, nil, fmt.Errorf("读取账户动态公共头: %w", err)
	}
	if publicHeaders == nil {
		return StorageState{}, nil, fmt.Errorf("账户动态公共头为空")
	}
	headers := publicHeaders.Clone()
	for name, values := range rpc.Header {
		headers.Del(name)
		for _, value := range values {
			headers.Add(name, value)
		}
	}
	if account.Config.AuthUser > 0 {
		headers.Set("X-Goog-Authuser", strconv.Itoa(account.Config.AuthUser))
	}
	for _, name := range []string{"User-Agent", "X-Goog-Api-Key", "X-Goog-Authuser", "X-User-Agent"} {
		if strings.TrimSpace(headers.Get(name)) == "" {
			return StorageState{}, nil, fmt.Errorf("账户动态公共头缺少 %s", name)
		}
	}
	authorization, err := signer.Authorization(state)
	if err != nil {
		return StorageState{}, nil, err
	}
	headers.Set("Authorization", authorization)
	headers.Set("Accept", "*/*")
	headers.Set("Accept-Encoding", firefoxAcceptEncoding)
	headers.Set("Origin", aiStudioOrigin)
	headers.Set("Referer", aiStudioOrigin+"/")
	headers.Set("Sec-Fetch-Dest", "empty")
	headers.Set("Sec-Fetch-Mode", "cors")
	headers.Set("Sec-Fetch-Site", "same-site")
	headers.Set("Accept-Language", accountAcceptLanguage(account))
	if includeCookie {
		cookie, err := state.CookieHeader(rpc.URL, now)
		if err != nil {
			return StorageState{}, nil, err
		}
		headers.Set("Cookie", cookie)
	}
	return state, headers, nil
}

// CooldownQueueLimit 为全部候选账户冷却时一个请求排队等待恢复的累计上限，覆盖分钟限额窗口
const CooldownQueueLimit = time.Minute

// QueuedCoolingError 判断全部候选账户冷却时是否继续排队：返回 nil 表示可等待，否则返回 AllCoolingError
// 仅当最早恢复时刻在剩余排队额度（CooldownQueueLimit - queued）与 ctx 期限内、且非权限拒绝冷却时允许等待
func QueuedCoolingError(ctx context.Context, modelID string, cooldown CooldownState, queued time.Duration) error {
	deadline, bounded := ctx.Deadline()
	if time.Until(cooldown.Until) <= CooldownQueueLimit-queued && !(bounded && cooldown.Until.After(deadline)) &&
		!strings.HasPrefix(cooldown.Reason, AccountRejectionKind) {
		return nil
	}
	return &AllCoolingError{ModelID: modelID, Until: cooldown.Until, Reason: cooldown.Reason}
}

// resourceOwnerError 返回资源 resourceID 属于账户 owner、与指定的账户 accountID 不同时的错误
func resourceOwnerError(resourceID, owner, accountID string) error {
	return fmt.Errorf("%w：资源 %s 属于账户 %s，与指定的账户 %s 不同", ErrNoEligibleAccount, resourceID, owner, accountID)
}

// queueRecheck 是排队取得租约时重新判断候选账户是否全部冷却的间隔
const queueRecheck = time.Second

// acquireQueuedLease 类似 resolveAccountLease 取得租约，每间隔 queueRecheck 重评候选账户状态
// 全部候选处于冷却时累计排队时长，超出 QueuedCoolingError 允许上限时返回 AllCoolingError
func acquireQueuedLease(ctx context.Context, pool *AccountPool, selection AccountSelection) (*AccountLease, bool, error) {
	if _, ok := AccountLeaseFromContext(ctx); ok {
		return resolveAccountLease(ctx, pool, selection)
	}
	var cooled time.Duration
	for {
		groups, err := pool.ClassifyCandidates(ctx, selection, nil)
		if err != nil {
			return nil, false, err
		}
		available := len(groups.WarmReady) + len(groups.WarmAvailable) + len(groups.WarmBusy) + len(groups.StandbyReady) + len(groups.StandbyBusy)
		cooling := available == 0 && !groups.EarliestCooldown.Until.IsZero()
		if cooling {
			if err := QueuedCoolingError(ctx, selection.ModelID, groups.EarliestCooldown, cooled); err != nil {
				return nil, false, err
			}
		}
		waitCtx, cancel := context.WithTimeout(ctx, queueRecheck)
		started := time.Now()
		lease, owned, err := resolveAccountLease(waitCtx, pool, selection)
		cancel()
		if cooling {
			cooled += time.Since(started)
		}
		if err == nil || ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
			return lease, owned, err
		}
	}
}

func resolveAccountLease(ctx context.Context, pool *AccountPool, selection AccountSelection) (*AccountLease, bool, error) {
	if lease, ok := AccountLeaseFromContext(ctx); ok {
		if err := validateLeaseSelection(lease, selection); err != nil {
			return nil, false, err
		}
		observeAccountSelection(ctx, lease)
		return lease, false, nil
	}
	lease, err := pool.AcquireFor(ctx, selection)
	if err != nil {
		return nil, false, err
	}
	observeAccountSelection(ctx, lease)
	return lease, true, nil
}

func validateLeaseSelection(lease *AccountLease, selection AccountSelection) error {
	lease.pool.mu.Lock()
	defer lease.pool.mu.Unlock()
	account := lease.Account()
	if lease.pool.byID[account.ID] != account {
		return fmt.Errorf("context 租约账户不存在: %s", account.ID)
	}
	if accountID := strings.TrimSpace(selection.AccountID); accountID != "" && account.ID != accountID {
		return fmt.Errorf("context 租约账户 %s 与请求账户 %s 不一致", account.ID, accountID)
	}
	if selection.AllowedAccountIDs != nil {
		allowed := false
		for _, accountID := range selection.AllowedAccountIDs {
			if strings.TrimSpace(accountID) == account.ID {
				allowed = true
				break
			}
		}
		if !allowed {
			return ErrNoEligibleAccount
		}
	}
	if resourceID := strings.TrimSpace(selection.ResourceID); resourceID != "" {
		owner, exists := lease.pool.resources[resourceID]
		if !exists {
			return ErrResourceNotFound
		}
		if owner != account.ID {
			return resourceOwnerError(resourceID, owner, account.ID)
		}
	}
	if selection.Channel != "" && generationChannelSelection(selection) && lease.Channel() != selection.Channel {
		return fmt.Errorf("context 租约账户 %s 的 %s 通道不满足请求要求的 %s 通道", account.ID, lease.Channel(), selection.Channel)
	}
	modelID := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	if lease.Channel() == ChannelBuild {
		if modelID != "" && !lease.pool.channelSupportsLocked(account, ChannelBuild, selection) {
			return fmt.Errorf("context 租约账户 %s 的 Build 通道不支持模型 %s", account.ID, modelID)
		}
		return nil
	}
	if modelID != "" && !account.SupportsModel(modelID) {
		return fmt.Errorf("context 租约账户 %s 不支持模型 %s", account.ID, modelID)
	}
	if selection.Method != "" && !account.SupportsMethod(modelID, selection.Method) {
		return fmt.Errorf("context 租约账户 %s 不支持方法 %s", account.ID, selection.Method)
	}
	capability := strings.TrimSpace(selection.Capability)
	if capability != "" {
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) && model.Capabilities[capability] {
				return nil
			}
		}
		return fmt.Errorf("context 租约账户 %s 不支持能力 %s", account.ID, capability)
	}
	return nil
}

// leaseResponseBody 包装上游响应体，在读到 EOF 或 Close 时通过 once 恰好释放一次账户租约
type leaseResponseBody struct {
	body      io.ReadCloser
	finish    func() error
	once      sync.Once
	finishErr error
}

func (b *leaseResponseBody) Read(destination []byte) (int, error) {
	count, err := b.body.Read(destination)
	if err == io.EOF {
		b.finalize()
		if b.finishErr != nil {
			return count, errors.Join(err, b.finishErr)
		}
	}
	return count, err
}

func (b *leaseResponseBody) Close() error {
	closeErr := b.body.Close()
	b.finalize()
	return errors.Join(closeErr, b.finishErr)
}

func (b *leaseResponseBody) finalize() {
	b.once.Do(func() {
		b.finishErr = b.finish()
	})
}
