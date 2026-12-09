package chromeauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"

	http "github.com/Mag1cFall/fhttp"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// ErrBoundSessionRejected 表示 Google 拒绝刷新保存的 DBSC 会话
var ErrBoundSessionRejected = errors.New("Google DBSC 会话刷新被拒绝")

// ErrBoundCaptcha 表示 Google 对 DBSC 刷新请求返回了人机验证跳转
var ErrBoundCaptcha = errors.New("Google DBSC 会话刷新触发人机验证")

// boundChallengePattern 匹配 Secure-Session-Challenge 结构化列表中的一项挑战与会话 id
var boundChallengePattern = regexp.MustCompile(`"([^"]+)"(?:;id="([^"]*)")?`)

// boundRefreshHeaderOrder 是 Chrome DBSC 刷新请求的请求头顺序：RegistrationFetcher 设置的头在前，网络栈添加的 User-Agent、Accept-Encoding、Accept-Language 与 Cookie 在后，priority 由 HTTP/2 层最后加入
var boundRefreshHeaderOrder = []string{"content-length", "sec-fetch-mode", "sec-fetch-dest", "sec-fetch-site", "origin", "sec-secure-session-id", "secure-session-response", "user-agent", "accept-encoding", "accept-language", "cookie", "priority"}

// openBoundBindingKey 打开用于签发 DBSC 刷新令牌的设备绑定密钥
var openBoundBindingKey = openDeviceBindingKey

// RotateBoundCookies 按 Chromium RegistrationFetcher 的刷新流程以设备绑定密钥刷新 google.com 的 DBSC 会话，返回各次响应的 Set-Cookie；绑定 Cookie 仍有效时按 Chrome 主动刷新以 IDLE 优先级发出，已缺少或到期时按挂起请求触发的刷新以 HIGHEST 优先级发出；收到完整响应前遭遇连接关闭或重置时换用新连接立即重发一次
func RotateBoundCookies(ctx context.Context, state aistudio.StorageState, extension aistudio.AuthExtension, proxy string) ([]string, error) {
	identity, proxyURL, err := sourceIdentity(extension.Source, proxy)
	if err != nil {
		return nil, err
	}
	session := *extension.Bound
	priority := chromeIdle
	if state.BoundCookieLifetime(session, time.Now()) == 0 {
		priority = chromeHighest
	}
	client, err := newOAuthClient(proxyURL, priority)
	if err != nil {
		return nil, err
	}
	defer func() { client.CloseIdleConnections() }()
	status, header, err := requestBoundRefreshWithRetry(ctx, &client, proxyURL, identity, &state, session, "", priority)
	setCookies := header.Values("Set-Cookie")
	if err != nil || status == http.StatusOK {
		return setCookies, err
	}
	challenge := boundChallenge(header.Get("Secure-Session-Challenge"), session.ID)
	if status != http.StatusForbidden || challenge == "" {
		return nil, boundRefreshStatusError(status, header.Get("Location"))
	}
	if extension.OAuth == nil || len(extension.OAuth.WrappedBindingKey) == 0 {
		return nil, fmt.Errorf("%w: 缺少设备绑定密钥", ErrBoundSessionRejected)
	}
	key, err := openBoundBindingKey(extension.OAuth.WrappedBindingKey)
	if err != nil {
		return nil, err
	}
	defer key.Close()
	signed, err := signBoundRefresh(key, challenge)
	if err != nil {
		return nil, err
	}
	status, header, err = requestBoundRefreshWithRetry(ctx, &client, proxyURL, identity, &state, session, signed, priority)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, boundRefreshStatusError(status, header.Get("Location"))
	}
	return append(setCookies, header.Values("Set-Cookie")...), nil
}

// requestBoundRefreshWithRetry 发出一次 DBSC 刷新请求；在收到完整响应前因对端关闭或重置连接失败时换用新连接立即重发一次
func requestBoundRefreshWithRetry(
	ctx context.Context,
	client **http.Client,
	proxyURL string,
	identity chromeIdentity,
	state *aistudio.StorageState,
	session aistudio.BoundSession,
	signed string,
	priority chromePriority,
) (int, http.Header, error) {
	status, header, err := requestBoundRefresh(ctx, *client, identity, state, session, signed, priority)
	if !isBoundRefreshTransportClose(ctx, err) {
		return status, header, err
	}
	retryClient, clientErr := newOAuthClient(proxyURL, priority)
	if clientErr != nil {
		return 0, nil, err
	}
	(*client).CloseIdleConnections()
	*client = retryClient
	return requestBoundRefresh(ctx, *client, identity, state, session, signed, priority)
}

// isBoundRefreshTransportClose 报告 DBSC 刷新请求是否因对端关闭或重置连接而失败，排除取消与超时
func isBoundRefreshTransportClose(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || isConnResetError(err)
}

// requestBoundRefresh 以 state 中的 Cookie 按 Chrome 的请求头顺序向刷新地址发出一次 DBSC 刷新请求，并把响应 Cookie 合并回 state
func requestBoundRefresh(ctx context.Context, client *http.Client, identity chromeIdentity, state *aistudio.StorageState, session aistudio.BoundSession, signed string, priority chromePriority) (int, http.Header, error) {
	cookie, err := state.CookieHeader(session.RefreshURL, time.Now())
	if err != nil {
		return 0, nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, session.RefreshURL, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("创建 DBSC 刷新请求: %w", err)
	}
	request.Header.Set("Sec-Secure-Session-Id", session.ID)
	if signed != "" {
		request.Header.Set("Secure-Session-Response", signed)
	}
	request.Header.Set("Origin", "https://accounts.google.com")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	request.Header.Set("Sec-Fetch-Mode", "no-cors")
	request.Header.Set("Sec-Fetch-Dest", "empty")
	request.Header.Set("User-Agent", identity.userAgent)
	request.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	request.Header.Set("Accept-Language", identity.acceptLanguage)
	request.Header.Set("Cookie", cookie)
	request.Header.Set("Priority", priority.header)
	request.Header[http.HeaderOrderKey] = boundRefreshHeaderOrder
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, fmt.Errorf("DBSC 刷新请求失败: %w", err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		return 0, nil, fmt.Errorf("读取 DBSC 刷新响应: %w", err)
	}
	if err := state.MergeSetCookieHeaders(response.Header.Values("Set-Cookie"), session.RefreshURL, time.Now()); err != nil {
		return 0, nil, err
	}
	return response.StatusCode, response.Header, nil
}

// boundChallenge 返回 Secure-Session-Challenge 中属于 sessionID 或未指明会话的挑战
func boundChallenge(header string, sessionID string) string {
	for _, match := range boundChallengePattern.FindAllStringSubmatch(header, -1) {
		if match[2] == "" || match[2] == sessionID {
			return match[1]
		}
	}
	return ""
}

// signBoundRefresh 按 Chromium CreateKeyRefreshHeaderAndPayload 以设备绑定密钥签发 dbsc+jwt 刷新令牌
func signBoundRefresh(key deviceBindingKey, challenge string) (string, error) {
	header, err := json.Marshal(struct {
		Algorithm string `json:"alg"`
		Type      string `json:"typ"`
	}{"ES256", "dbsc+jwt"})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(struct {
		JWTID string `json:"jti"`
	}{challenge})
	if err != nil {
		return "", err
	}
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	signature, err := key.SignSHA256([]byte(input))
	if err != nil {
		return "", err
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// boundRefreshStatusError 按 Chromium 把 DBSC 刷新的 3xx 与 4xx 归为会话被拒绝，3xx 跳转人机验证页单列为 ErrBoundCaptcha，429 与 5xx 保留为普通错误
func boundRefreshStatusError(status int, location string) error {
	if status >= 300 && status < 400 && isSorryRedirect(location) {
		return fmt.Errorf("%w (HTTP %d)", ErrBoundCaptcha, status)
	}
	err := fmt.Errorf("RotateBoundCookies 返回 HTTP %d", status)
	if status >= 300 && status < 500 && status != http.StatusTooManyRequests {
		return errors.Join(ErrBoundSessionRejected, err)
	}
	return err
}

// isSorryRedirect 报告重定向目标是否为 Google 的人机验证页
func isSorryRedirect(location string) bool {
	parsed, err := url.Parse(strings.TrimSpace(location))
	if err != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return (host == "google.com" || strings.HasSuffix(host, ".google.com")) && strings.HasPrefix(parsed.Path, "/sorry")
}
