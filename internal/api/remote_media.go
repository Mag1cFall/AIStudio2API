package api

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"golang.org/x/sync/errgroup"
)

const remoteMediaUserAgent = "AIStudio2API (+https://github.com/Mag1cFall/AIStudio2API)"

// remoteMediaClient 是下载外部媒体的 HTTP 客户端，每次重定向前检查目标主机
var remoteMediaClient = &http.Client{Transport: remoteMediaTransport(), CheckRedirect: func(request *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return checkRemoteMediaHost(request.Context(), request.URL.Hostname())
}}

const remoteMediaHeaderTimeout = 30 * time.Second

// remoteMediaTransport 构造外部媒体下载专用 Transport
// 命中环境变量代理时直拨代理，直连时在建立连接阶段校验对端实际 IP 拒绝非公网地址
func remoteMediaTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = remoteMediaHeaderTimeout
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	direct := *dialer
	direct.Control = func(_, address string, _ syscall.RawConn) error {
		return checkRemoteMediaAddress(netip.MustParseAddrPort(address).Addr())
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if remoteMediaProxy(address) {
			return dialer.DialContext(ctx, network, address)
		}
		return direct.DialContext(ctx, network, address)
	}
	return transport
}

// remoteMediaProxy 判断连接地址是否为进程环境变量中 http 或 https 请求的代理
func remoteMediaProxy(address string) bool {
	for _, scheme := range []string{"http", "https"} {
		proxy, _ := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: scheme, Host: "remote-media.invalid"}})
		if proxy != nil && net.JoinHostPort(proxy.Hostname(), cmp.Or(proxy.Port(), proxyDefaultPorts[proxy.Scheme])) == address {
			return true
		}
	}
	return false
}

var proxyDefaultPorts = map[string]string{"http": "80", "https": "443", "socks5": "1080", "socks5h": "1080"}

// remoteMediaConcurrency 是一次请求同时下载的外部媒体 URL 数上限
const remoteMediaConcurrency = 4

// inlineRemoteMedia 将内容中的 http(s) 文件引用并发下载并替换为内联媒体
// 同一 URL 去重只下载一次，不同 URL 并发上限为 remoteMediaConcurrency，任一失败即取消其余下载
// Gemini Files API 的文件 URI 保持原样不下载
func inlineRemoteMedia(ctx context.Context, contents []aistudio.Content) error {
	var parts []*aistudio.Part
	// first 是每个 URL 第一次出现的片段，下载时取它声明的 MIME
	var first []*aistudio.Part
	var index map[string]int
	for contentIndex := range contents {
		for partIndex := range contents[contentIndex].Parts {
			part := &contents[contentIndex].Parts[partIndex]
			if part.File == nil || !remoteMediaURL(part.File.ID) || geminiFilesAPIURI(part.File.ID) {
				continue
			}
			parts = append(parts, part)
			if index == nil {
				index = make(map[string]int)
			}
			if _, ok := index[part.File.ID]; !ok {
				index[part.File.ID] = len(first)
				first = append(first, part)
			}
		}
	}
	if len(first) == 0 {
		return nil
	}
	blobs := make([]*aistudio.Blob, len(first))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(remoteMediaConcurrency)
	for i, part := range first {
		url, declared := part.File.ID, part.File.MIME
		group.Go(func() error {
			var err error
			if blobs[i], err = downloadRemoteMedia(groupCtx, url, declared); err != nil {
				return fmt.Errorf("Error while downloading %s: %w", url, err)
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	for _, part := range parts {
		blob := blobs[index[part.File.ID]]
		part.DisplayName = cmp.Or(part.DisplayName, part.File.Name)
		part.File, part.InlineData = nil, blob
	}
	return nil
}

func remoteMediaURL(value string) bool {
	lower := strings.ToLower(value)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

// checkRemoteMediaHost 拒绝解析结果含非公网地址（本机、私网、链路本地、组播或未指定）的主机
func checkRemoteMediaHost(ctx context.Context, host string) error {
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return err
	}
	for _, address := range addresses {
		if err := checkRemoteMediaAddress(address); err != nil {
			return fmt.Errorf("host %s resolves to %w", host, err)
		}
	}
	return nil
}

func checkRemoteMediaAddress(address netip.Addr) error {
	address = address.Unmap()
	if address.IsLoopback() || address.IsPrivate() || address.IsLinkLocalUnicast() || address.IsMulticast() || address.IsUnspecified() {
		return fmt.Errorf("non-public address %s", address)
	}
	return nil
}

// downloadRemoteMedia 下载外部媒体并规范化图片负载，单文件大小上限为 openAIFileMaxBytes
// MIME 优先取非八位字节流的响应 Content-Type，其次按声明值、URL 文件名与内容嗅探判定
func downloadRemoteMedia(ctx context.Context, url string, declared string) (*aistudio.Blob, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if err := checkRemoteMediaHost(ctx, request.URL.Hostname()); err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", remoteMediaUserAgent)
	response, err := remoteMediaClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("HTTP %s", response.Status)
	}
	if response.ContentLength > openAIFileMaxBytes {
		return nil, fmt.Errorf("content exceeds %d bytes", openAIFileMaxBytes)
	}
	buffer := bytes.NewBuffer(make([]byte, 0, max(response.ContentLength, 0)+bytes.MinRead))
	if _, err := buffer.ReadFrom(io.LimitReader(response.Body, openAIFileMaxBytes+1)); err != nil {
		return nil, err
	}
	data := buffer.Bytes()
	if int64(len(data)) > openAIFileMaxBytes {
		return nil, fmt.Errorf("content exceeds %d bytes", openAIFileMaxBytes)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("response body is empty")
	}
	mimeType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mimeType == "application/octet-stream" || mimeType == "binary/octet-stream" {
		mimeType = declared
	}
	mimeType, data = normalizeImagePayload(attachmentMIME(mimeType, path.Base(response.Request.URL.Path), data), data)
	return &aistudio.Blob{MIME: mimeType, Data: data}, nil
}
