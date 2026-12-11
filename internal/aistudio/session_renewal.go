package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

const (
	// defaultRotateInterval 为轮换页或响应未返回有效间隔时的默认轮换周期（600 秒）
	defaultRotateInterval = 600 * time.Second
	// minRotateInterval 限制单次轮换的最小间隔（60 秒），低于该值的上游间隔回退为默认值
	minRotateInterval = 60 * time.Second
	// maxBootstrapHops 是 ServiceLogin 重定向追踪的最大跳数
	maxBootstrapHops = 6
)

// ErrSessionSignedOut 表示 Google 会话或 accounts.google.com 的 LSID 已失效，需重新登录
var ErrSessionSignedOut = errors.New("Google 会话已失效")

// ErrSessionCaptcha 表示 Google 会话刷新或恢复触发了人机验证页
var ErrSessionCaptcha = errors.New("Google 会话刷新触发人机验证")

var (
	rotateCookiesPageURL     = "https://accounts.google.com/RotateCookiesPage?og_pid=658&rot=3&origin=https%3A%2F%2Faistudio.google.com&exp_id=0"
	rotateCookiesURL         = "https://accounts.google.com/RotateCookies"
	bootstrapServiceLoginURL = ""
	newSessionHTTPClient     = newGoWAAHTTPClient
	rotateInitPattern        = regexp.MustCompile(`init\('(-?\d+)',\s*([\d.]+)\s*,\s*([\d.]+)\s*,\s*([\d.]+)\s*,\s*([\d.]+)\s*\)`)
)

// CookieBatch 记录单个上游响应地址及其下发的 Set-Cookie 响应头
type CookieBatch struct {
	RequestURL string
	Headers    []string
}

// RotateCookiesResult 保存一次非绑定会话 RotateCookies 的下发 Cookie、下次轮换间隔与状态
type RotateCookiesResult struct {
	Batches     []CookieBatch
	Interval    time.Duration
	IssuedSIDTS bool
	RateLimited bool
}

// BootstrapResult 保存一次经 accounts.google.com LSID 重签 .google.com 会话 Cookie 的结果
type BootstrapResult struct {
	Batches []CookieBatch
}

// accountBrowserIdentity 返回账户持久化指纹中的 Firefox User-Agent 与 Accept-Language，缺少指纹文件时按区域回退
func accountBrowserIdentity(options camoufoxnative.Options) (string, string) {
	if options.StorageStatePath != "" {
		if fingerprint, err := camoufoxnative.AccountFingerprint(options); err == nil {
			_, userAgent, acceptLanguage := profileFromFingerprint(fingerprint)
			return userAgent, acceptLanguage
		}
	}
	acceptLanguage := camoufoxnative.AcceptLanguageHeader(options.Locale)
	if strings.TrimSpace(acceptLanguage) == "" {
		acceptLanguage = defaultAcceptLanguage
	}
	return publicDiscoveryUserAgent, acceptLanguage
}

// bootstrapStartURL 返回 AI Studio 未登录时跳转至 accounts.google.com/ServiceLogin 的完整地址，与真实 Firefox 现场一致
func bootstrapStartURL(authUser int) string {
	if bootstrapServiceLoginURL != "" {
		return bootstrapServiceLoginURL
	}
	pagePath := "/prompts/new_chat"
	if authUser > 0 {
		pagePath = fmt.Sprintf("/u/%d/prompts/new_chat", authUser)
	}
	target := aiStudioOrigin + pagePath
	return "https://accounts.google.com/ServiceLogin?passive=1209600&continue=" + target + "&followup=" + target + "&ltmpl=aistudio"
}

// rotateSessionCookies 在 SpiderMonkey 上以账户 Firefox 159 身份执行 RotateCookiesPage -> RotateCookies
// 请求头集合与顺序对齐 Firefox 159 现场；runtime.session.mu 仅保护缓存的 rotateBody，网络请求均在锁外执行
// 发生非 429 失败时清空 rotateBody，下次重新拉取轮换页
func (runtime *goWAARuntime) rotateSessionCookies(ctx context.Context) (RotateCookiesResult, error) {
	var batches []CookieBatch
	interval := defaultRotateInterval

	runtime.session.mu.Lock()
	body := runtime.session.rotateBody
	runtime.session.mu.Unlock()

	if body == "" {
		if cookieHeader, err := runtime.cookies().CookieHeader(rotateCookiesPageURL, time.Now()); err != nil {
			return RotateCookiesResult{}, err
		} else if cookieHeader == "" {
			return RotateCookiesResult{}, ErrSessionSignedOut
		}
		pageHeaders := http.Header{}
		pageHeaders.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		pageHeaders.Set("Referer", aiStudioOrigin+"/")
		pageHeaders.Set("Upgrade-Insecure-Requests", "1")
		pageHeaders.Set("Sec-Fetch-Dest", "iframe")
		pageHeaders.Set("Sec-Fetch-Mode", "navigate")
		pageHeaders.Set("Sec-Fetch-Site", "same-site")
		pageHeaders.Set("Priority", "u=4")

		pageResp, err := runtime.do(ctx, http.MethodGet, rotateCookiesPageURL, nil, pageHeaders)
		if err != nil {
			return RotateCookiesResult{}, fmt.Errorf("打开 Cookie 轮换页: %w", err)
		}
		pageBody, readErr := io.ReadAll(io.LimitReader(pageResp.Body, 512<<10))
		pageResp.Body.Close()
		if readErr != nil {
			return RotateCookiesResult{}, fmt.Errorf("读取 Cookie 轮换页: %w", readErr)
		}
		if pageCookies := pageResp.Header.Values("Set-Cookie"); len(pageCookies) > 0 {
			batches = append(batches, CookieBatch{RequestURL: rotateCookiesPageURL, Headers: pageCookies})
		}
		if err := classifySessionStatus(pageResp.StatusCode, pageResp.Header.Get("Location"), "Cookie 轮换页"); err != nil {
			return RotateCookiesResult{}, err
		}
		parsedBody, parsedInterval, ok := parseRotatePageInit(pageBody)
		if !ok {
			return RotateCookiesResult{}, errors.New("Cookie 轮换页缺少 init 参数")
		}
		body = parsedBody
		if parsedInterval >= minRotateInterval {
			interval = parsedInterval
		}
		runtime.session.mu.Lock()
		runtime.session.rotateBody = body
		runtime.session.mu.Unlock()
	}

	if cookieHeader, err := runtime.cookies().CookieHeader(rotateCookiesURL, time.Now()); err != nil {
		return RotateCookiesResult{}, err
	} else if cookieHeader == "" {
		return RotateCookiesResult{}, ErrSessionSignedOut
	}
	postHeaders := http.Header{}
	postHeaders.Set("Accept", "*/*")
	postHeaders.Set("Referer", rotateCookiesPageURL)
	postHeaders.Set("Content-Type", "application/json")
	postHeaders.Set("Origin", "https://accounts.google.com")
	postHeaders.Set("Sec-Fetch-Dest", "empty")
	postHeaders.Set("Sec-Fetch-Mode", "same-origin")
	postHeaders.Set("Sec-Fetch-Site", "same-origin")
	postHeaders.Set("Priority", "u=4")
	postHeaders.Set("Pragma", "no-cache")
	postHeaders.Set("Cache-Control", "no-cache")

	rotResp, err := runtime.do(ctx, http.MethodPost, rotateCookiesURL, []byte(body), postHeaders)
	if err != nil {
		return RotateCookiesResult{}, fmt.Errorf("调用 RotateCookies: %w", err)
	}
	rotBody, readErr := io.ReadAll(io.LimitReader(rotResp.Body, 256<<10))
	rotResp.Body.Close()
	if readErr != nil {
		return RotateCookiesResult{}, fmt.Errorf("读取 RotateCookies 响应: %w", readErr)
	}
	rotCookies := rotResp.Header.Values("Set-Cookie")
	if len(rotCookies) > 0 {
		batches = append(batches, CookieBatch{RequestURL: rotateCookiesURL, Headers: rotCookies})
	}
	if parsedInterval, ok := parseRotateInterval(rotBody); ok && parsedInterval >= minRotateInterval {
		interval = parsedInterval
	}
	issuedSIDTS := headersContainCookie(rotCookies, "__Secure-1PSIDTS")
	if rotResp.StatusCode == http.StatusTooManyRequests && !isSorryTargetURL(rotResp.Header.Get("Location")) {
		return RotateCookiesResult{
			Batches:     batches,
			Interval:    interval,
			IssuedSIDTS: issuedSIDTS,
			RateLimited: true,
		}, nil
	}
	if err := classifySessionStatus(rotResp.StatusCode, rotResp.Header.Get("Location"), "RotateCookies"); err != nil {
		runtime.session.mu.Lock()
		runtime.session.rotateBody = ""
		runtime.session.mu.Unlock()
		return RotateCookiesResult{}, err
	}
	return RotateCookiesResult{
		Batches:     batches,
		Interval:    interval,
		IssuedSIDTS: issuedSIDTS,
	}, nil
}

// BootstrapSessionFromLSID 凭 accounts.google.com LSID 经 ServiceLogin 与 BootstrapSession 重签会话 Cookie
// 使用账户自身的 Firefox 159 身份、传输与代理（无状态，请求结束关闭临时连接池），最多追踪 maxBootstrapHops 跳
func BootstrapSessionFromLSID(ctx context.Context, state StorageState, options camoufoxnative.Options) (BootstrapResult, error) {
	now := time.Now()
	if !state.HasLSID(now) {
		return BootstrapResult{}, fmt.Errorf("%w: 缺少 accounts.google.com LSID", ErrSessionSignedOut)
	}
	userAgent, acceptLanguage := accountBrowserIdentity(options)
	client, err := newSessionHTTPClient(options.Proxy)
	if err != nil {
		return BootstrapResult{}, err
	}
	defer client.CloseIdleConnections()

	startURL := bootstrapStartURL(options.AuthUser)
	startParsed, err := url.Parse(startURL)
	if err != nil {
		return BootstrapResult{}, err
	}
	// 只携带 accounts.google.com Cookie 发起 ServiceLogin，避免已失效的 .google.com 会话阻断 BootstrapSession 重签
	work := StorageState{}
	for _, cookie := range state.Cookies {
		if cookie.PartitionKey == "" &&
			(strings.EqualFold(cookie.Domain, "accounts.google.com") || strings.EqualFold(cookie.Domain, startParsed.Hostname())) {
			work.Cookies = append(work.Cookies, cookie)
		}
	}

	var batches []CookieBatch
	currentURL := startURL
	for hop := 0; hop < maxBootstrapHops; hop++ {
		cookieHeader, err := work.CookieHeader(currentURL, time.Now())
		if err != nil {
			return BootstrapResult{}, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL, nil)
		if err != nil {
			return BootstrapResult{}, err
		}
		// 请求头集合与顺序对齐真实 Firefox 159 导航至 ServiceLogin / BootstrapSession 现场
		request.Header.Set("User-Agent", userAgent)
		request.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		request.Header.Set("Accept-Language", acceptLanguage)
		request.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
		if cookieHeader != "" {
			request.Header.Set("Cookie", cookieHeader)
		}
		request.Header.Set("Upgrade-Insecure-Requests", "1")
		request.Header.Set("Sec-Fetch-Dest", "document")
		request.Header.Set("Sec-Fetch-Mode", "navigate")
		request.Header.Set("Sec-Fetch-Site", "none")
		request.Header.Set("Sec-Fetch-User", "?1")
		request.Header.Set("Priority", "u=0, i")

		response, err := sendHTTP(client, request)
		if err != nil {
			return BootstrapResult{}, fmt.Errorf("LSID 恢复请求失败: %w", err)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 256<<10))
		response.Body.Close()

		if setCookies := response.Header.Values("Set-Cookie"); len(setCookies) > 0 {
			batches = append(batches, CookieBatch{RequestURL: currentURL, Headers: setCookies})
			if err := work.MergeSetCookieHeaders(setCookies, currentURL, time.Now()); err != nil {
				return BootstrapResult{}, err
			}
		}
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			location := strings.TrimSpace(response.Header.Get("Location"))
			if location == "" {
				break
			}
			nextParsed, err := url.Parse(location)
			if err != nil {
				return BootstrapResult{}, fmt.Errorf("解析 LSID 恢复跳转地址: %w", err)
			}
			baseParsed, _ := url.Parse(currentURL)
			resolved := baseParsed.ResolveReference(nextParsed)
			if isSorryTarget(resolved) {
				return BootstrapResult{}, ErrSessionCaptcha
			}
			if isSignInTarget(resolved) {
				return BootstrapResult{}, fmt.Errorf("%w: ServiceLogin 要求交互登录", ErrSessionSignedOut)
			}
			if strings.EqualFold(resolved.Hostname(), "aistudio.google.com") {
				break
			}
			if !strings.EqualFold(resolved.Hostname(), startParsed.Hostname()) {
				break
			}
			currentURL = resolved.String()
			continue
		}
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			return BootstrapResult{}, fmt.Errorf("%w: HTTP %d", ErrSessionSignedOut, response.StatusCode)
		}
		break
	}

	if _, ok := work.CookieValue("__Secure-1PSID", aiStudioOrigin+"/", time.Now()); !ok {
		return BootstrapResult{}, fmt.Errorf("%w: BootstrapSession 未下发 __Secure-1PSID", ErrSessionSignedOut)
	}
	if _, err := NewSigner().Authorization(work); err != nil {
		return BootstrapResult{}, fmt.Errorf("%w: BootstrapSession 未下发签名 Cookie", ErrSessionSignedOut)
	}
	return BootstrapResult{Batches: batches}, nil
}

// ApplyBootstrapResult 将 LSID 恢复下发的 Cookie 批次合并到 state，并移除旧会话遗留的 .google.com 1PSIDTS/3PSIDTS
func ApplyBootstrapResult(state *StorageState, result BootstrapResult, now time.Time) error {
	filtered := make([]StateCookie, 0, len(state.Cookies))
	for _, cookie := range state.Cookies {
		if (cookie.Name == "__Secure-1PSIDTS" || cookie.Name == "__Secure-3PSIDTS") &&
			strings.EqualFold(strings.TrimPrefix(cookie.Domain, "."), "google.com") {
			continue
		}
		filtered = append(filtered, cookie)
	}
	state.Cookies = filtered
	for _, batch := range result.Batches {
		if err := state.MergeSetCookieHeaders(batch.Headers, batch.RequestURL, now); err != nil {
			return err
		}
	}
	return nil
}

// parseRotatePageInit 解析 RotateCookiesPage 的 init(会话值, og_pid, 字段 3, 字段 4, 间隔秒数)
// 编码为 POST 正文数组 [og_pid, 会话值, 字段 3, 字段 4]（0 置 null 并裁剪尾部 null，至少保留前 2 槽），间隔单位为秒
func parseRotatePageInit(body []byte) (string, time.Duration, bool) {
	match := rotateInitPattern.FindSubmatch(body)
	if match == nil {
		return "", 0, false
	}
	fields := make([]any, 4)
	fields[1] = string(match[1])
	for index, slot := range []int{0, 2, 3} {
		value, _ := strconv.ParseFloat(string(match[index+2]), 64)
		if value != 0 {
			fields[slot] = int64(value)
		}
	}
	for len(fields) > 2 && fields[len(fields)-1] == nil {
		fields = fields[:len(fields)-1]
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return "", 0, false
	}
	seconds, _ := strconv.ParseFloat(string(match[5]), 64)
	interval := defaultRotateInterval
	if seconds > 0 {
		interval = time.Duration(seconds * float64(time.Second))
	}
	return string(encoded), interval, true
}

// parseRotateInterval 去除 Google XSSI 前缀 ")]}'" 后解析 RotateCookies 响应中的 identity.hfcr 轮换间隔（单位秒，须 > 0）
func parseRotateInterval(body []byte) (time.Duration, bool) {
	text := strings.TrimSpace(string(body))
	text = strings.TrimPrefix(text, ")]}'")
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, false
	}
	var pairs [][]any
	if err := json.Unmarshal([]byte(text), &pairs); err != nil {
		return 0, false
	}
	for _, pair := range pairs {
		if len(pair) < 2 {
			continue
		}
		key, ok := pair[0].(string)
		if !ok || key != "identity.hfcr" {
			continue
		}
		if seconds, ok := pair[1].(float64); ok && seconds > 0 {
			return time.Duration(seconds * float64(time.Second)), true
		}
	}
	return 0, false
}

// headersContainCookie 报告 Set-Cookie 响应头列表是否下发了指定非空 Cookie
func headersContainCookie(headers []string, name string) bool {
	for _, raw := range headers {
		first, _, _ := strings.Cut(raw, ";")
		key, value, ok := strings.Cut(first, "=")
		if ok && strings.TrimSpace(key) == name && strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

// classifySessionStatus 归类 RotateCookiesPage 与 RotateCookies 的异常状态码与跳转目标
func classifySessionStatus(status int, location string, label string) error {
	if status == http.StatusOK {
		return nil
	}
	if status >= 300 && status < 400 {
		if isSorryTargetURL(location) {
			return ErrSessionCaptcha
		}
		if parsed, err := url.Parse(strings.TrimSpace(location)); err == nil && isSignInTarget(parsed) {
			return fmt.Errorf("%w: %s 跳转登录页", ErrSessionSignedOut, label)
		}
		return fmt.Errorf("%s 返回重定向 HTTP %d", label, status)
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return fmt.Errorf("%w: %s 返回 HTTP %d", ErrSessionSignedOut, label, status)
	}
	return fmt.Errorf("%s 返回 HTTP %d", label, status)
}

func isSorryTargetURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return isSorryTarget(parsed)
}

func isSorryTarget(parsed *url.URL) bool {
	if parsed == nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return (host == "google.com" || strings.HasSuffix(host, ".google.com")) && strings.HasPrefix(parsed.Path, "/sorry")
}

func isSignInTarget(parsed *url.URL) bool {
	if parsed == nil {
		return false
	}
	lower := strings.ToLower(parsed.Path)
	return strings.Contains(lower, "/v3/signin") ||
		strings.Contains(lower, "/interactivelogin") ||
		strings.Contains(lower, "/accountchooser") ||
		strings.Contains(lower, "/signin/rejected")
}
