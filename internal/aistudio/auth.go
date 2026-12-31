package aistudio

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// StateCookie 表示 Playwright storage state 中的 Cookie
// 约束：Expires 单位为 Unix 秒，负值表示会话 Cookie；格式见 docs/protocol.md「storage-state.json 结构」
type StateCookie struct {
	Name         string  `json:"name"`
	Value        string  `json:"value"`
	Domain       string  `json:"domain"`
	Path         string  `json:"path"`
	Expires      float64 `json:"expires"`
	HTTPOnly     bool    `json:"httpOnly"`
	Secure       bool    `json:"secure"`
	SameSite     string  `json:"sameSite"`
	PartitionKey string  `json:"partitionKey,omitempty"`
}

// rotatingCookieNames 是 Google 每次响应都会轮换的 Cookie 名
var rotatingCookieNames = map[string]bool{"SIDCC": true, "__Secure-1PSIDCC": true, "__Secure-3PSIDCC": true}

// rotatingCookieWriteInterval 是只有轮换 Cookie 变化时磁盘状态的最短写入间隔
const rotatingCookieWriteInterval = 30 * time.Second

// onlyRotatingCookiesChanged 判断 next 与 previous 是否只在轮换 Cookie 的值与过期时间上不同
func onlyRotatingCookiesChanged(previous []StateCookie, next []StateCookie) bool {
	if len(previous) != len(next) {
		return false
	}
	for index, cookie := range next {
		old := previous[index]
		if rotatingCookieNames[cookie.Name] {
			old.Value, old.Expires = cookie.Value, cookie.Expires
		}
		if old != cookie {
			return false
		}
	}
	return true
}

// StorageItem 表示浏览器本地存储项
type StorageItem struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// StorageOrigin 表示 Playwright storage state 中的站点数据
type StorageOrigin struct {
	Origin       string        `json:"origin"`
	LocalStorage []StorageItem `json:"localStorage"`
}

// StorageState 表示可原样写回的 Playwright storage state
// extra 保留顶层未知扩展字段（含 aistudio2api），见 docs/protocol.md「storage-state.json 结构」
type StorageState struct {
	Cookies []StateCookie   `json:"cookies"`
	Origins []StorageOrigin `json:"origins"`
	extra   map[string]json.RawMessage
}

// AuthSource 记录认证状态的来源
type AuthSource struct {
	Browser string `json:"browser"`
	Root    string `json:"root,omitempty"`
	Profile string `json:"profile,omitempty"`
	Email   string `json:"email,omitempty"`
}

// ChromeOAuthMaterial 保存 Chrome OAuth 续签材料，设备绑定密钥可为空
type ChromeOAuthMaterial struct {
	GaiaID            string `json:"gaia_id"`
	RefreshToken      string `json:"refresh_token"`
	WrappedBindingKey []byte `json:"wrapped_binding_key,omitempty"`
}

// BoundSession 是 OAuthMultilogin 登记的 Google DBSC 会话，以 OAuth 材料的设备绑定密钥刷新
type BoundSession struct {
	ID          string   `json:"id"`
	RefreshURL  string   `json:"refresh_url"`
	Credentials []string `json:"credentials"`
}

// AuthExtension 保存 aistudio2api 认证扩展
type AuthExtension struct {
	Source      AuthSource           `json:"source"`
	OAuth       *ChromeOAuthMaterial `json:"oauth,omitempty"`
	Bound       *BoundSession        `json:"bound_session,omitempty"`
	DeviceBound bool                 `json:"device_bound,omitempty"`
}

const authExtensionKey = "aistudio2api"

// SetAuthExtension 写入 aistudio2api 认证扩展
func (s *StorageState) SetAuthExtension(extension AuthExtension) {
	raw, _ := json.Marshal(extension)
	copied := make(map[string]json.RawMessage, len(s.extra)+1)
	for key, value := range s.extra {
		copied[key] = value
	}
	copied[authExtensionKey] = raw
	s.extra = copied
}

// AuthExtension 返回 aistudio2api 认证扩展
func (s StorageState) AuthExtension() (AuthExtension, bool, error) {
	raw, exists := s.extra[authExtensionKey]
	if !exists {
		return AuthExtension{}, false, nil
	}
	var extension AuthExtension
	if err := json.Unmarshal(raw, &extension); err != nil {
		return AuthExtension{}, true, fmt.Errorf("解析认证扩展: %w", err)
	}
	return extension, true, nil
}

// boundSIDTSMinFieldLength 是 DBSC 设备绑定会话 __Secure-1PSIDTS / __Secure-3PSIDTS 的 protobuf 字段 1 字节下限
// 约束：DBSC 会话字段 1 为 53 至 55 字节，非绑定会话为 49 至 50 字节或无该 Cookie
const boundSIDTSMinFieldLength = 52

// HasBoundCookie 表示认证状态包含未分区的设备绑定 __Secure-1PSIDRTS Cookie
func (s StorageState) HasBoundCookie() bool {
	for _, cookie := range s.Cookies {
		if cookie.PartitionKey == "" && cookie.Name == "__Secure-1PSIDRTS" {
			return true
		}
	}
	return false
}

// isBoundSIDTSValue 判断 sidts- 值解码后 protobuf 字段 1（tag 0x0a）长度是否达到 DBSC 下限
func isBoundSIDTSValue(value string) bool {
	encoded, ok := strings.CutPrefix(value, "sidts-")
	if !ok || len(encoded) < 60 {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(encoded, "="))
	if err != nil || len(raw) < 2 || raw[0] != 0x0a {
		return false
	}
	length, n := binary.Uvarint(raw[1:])
	if n <= 0 || int(length) > len(raw)-1-n {
		return false
	}
	return length >= boundSIDTSMinFieldLength
}

// HasBoundSIDTSCookie 表示认证状态包含未分区的 DBSC 设备绑定 __Secure-1PSIDTS 或 __Secure-3PSIDTS Cookie
func (s StorageState) HasBoundSIDTSCookie() bool {
	for _, cookie := range s.Cookies {
		if cookie.PartitionKey != "" {
			continue
		}
		if (cookie.Name == "__Secure-1PSIDTS" || cookie.Name == "__Secure-3PSIDTS") &&
			strings.EqualFold(strings.TrimPrefix(cookie.Domain, "."), "google.com") &&
			isBoundSIDTSValue(cookie.Value) {
			return true
		}
	}
	return false
}

// HasUnboundSIDTSCookie 表示认证状态包含未分区的非设备绑定 __Secure-1PSIDTS 或 __Secure-3PSIDTS Cookie
// 约束：只有已带 1PSIDTS 的非绑定会话需要定时 RotateCookies，对不带 1PSIDTS 的长期会话轮换会使上游从此校验它的新鲜度
func (s StorageState) HasUnboundSIDTSCookie() bool {
	for _, cookie := range s.Cookies {
		if cookie.PartitionKey != "" || cookie.Value == "" {
			continue
		}
		if (cookie.Name == "__Secure-1PSIDTS" || cookie.Name == "__Secure-3PSIDTS") &&
			strings.EqualFold(strings.TrimPrefix(cookie.Domain, "."), "google.com") &&
			!isBoundSIDTSValue(cookie.Value) {
			return true
		}
	}
	return false
}

// HasBoundSessionCookie 表示认证状态包含 __Secure-1PSIDRTS 或 DBSC 载荷长度的 __Secure-1PSIDTS / __Secure-3PSIDTS
func (s StorageState) HasBoundSessionCookie() bool {
	return s.HasBoundCookie() || s.HasBoundSIDTSCookie()
}

// MarkDeviceBound 在缺少 Chrome OAuth 续签材料时持久化设备绑定会话标记，状态发生变化时返回 true
func (s *StorageState) MarkDeviceBound() bool {
	extension, exists, err := s.AuthExtension()
	if err != nil {
		return false
	}
	if exists && extension.OAuth != nil && strings.TrimSpace(extension.OAuth.RefreshToken) != "" {
		return false
	}
	if exists && extension.DeviceBound {
		return false
	}
	extension.DeviceBound = true
	s.SetAuthExtension(extension)
	return true
}

// needsMarkDeviceBound 判断状态是否含设备绑定 Cookie 且尚未持久化设备绑定标记
func (s StorageState) needsMarkDeviceBound() bool {
	if !s.HasBoundSessionCookie() {
		return false
	}
	extension, exists, err := s.AuthExtension()
	if err != nil {
		return false
	}
	if exists && extension.OAuth != nil && strings.TrimSpace(extension.OAuth.RefreshToken) != "" {
		return false
	}
	return !(exists && extension.DeviceBound)
}

// DeviceBoundSession 表示会话为设备绑定副本且缺少本地 Chrome OAuth 续签材料，约 2 小时内失效
func (s StorageState) DeviceBoundSession() bool {
	extension, exists, err := s.AuthExtension()
	if err == nil && exists && extension.OAuth != nil && strings.TrimSpace(extension.OAuth.RefreshToken) != "" {
		return false
	}
	if err == nil && exists && extension.DeviceBound {
		return true
	}
	return s.HasBoundSessionCookie()
}

// HasLSID 报告认证状态在 accounts.google.com 上是否包含未过期的登录会话 Cookie
func (s StorageState) HasLSID(now time.Time) bool {
	if _, ok := s.CookieValue("LSID", "https://accounts.google.com/", now); ok {
		return true
	}
	_, ok := s.CookieValue("__Host-1PLSID", "https://accounts.google.com/", now)
	return ok
}

// BoundCookieLifetime 按 Chromium MinimumBoundCookieLifetime 返回 DBSC 绑定 Cookie 最短剩余时长
// 任一绑定项缺失或已过期返回 0；会话 Cookie（Expires < 0）或超长过期值视为未到期
func (s StorageState) BoundCookieLifetime(session BoundSession, now time.Time) time.Duration {
	if len(session.Credentials) == 0 {
		return 0
	}
	lifetime := time.Duration(1<<63 - 1)
	for _, name := range session.Credentials {
		bestForName := time.Duration(0)
		for _, cookie := range s.Cookies {
			if cookie.PartitionKey != "" || cookie.Name != name || !strings.EqualFold(cookie.Domain, ".google.com") || cookie.Value == "" {
				continue
			}
			var candidate time.Duration
			if cookie.Expires < 0 || cookie.Expires > 9e9 {
				candidate = time.Duration(1<<63 - 1)
			} else {
				candidate = max(time.Unix(0, int64(cookie.Expires*1e9)).Sub(now), 0)
			}
			if candidate > bestForName {
				bestForName = candidate
			}
		}
		lifetime = min(lifetime, bestForName)
	}
	return lifetime
}

// IsolatedLoginRequest 描述独立浏览器登录所需的稳定环境，View 不为空时登录画面显示在管理页登录窗口
type IsolatedLoginRequest struct {
	Directory          string
	Proxy              string
	Locale             string
	Timezone           string
	View               *camoufoxnative.LiveView
	OnLoggedIn         func(context.Context, IsolatedLoginResult) error
	CheckVerification  func(context.Context, StorageState) (bool, error)
	OnVerifyStep       func(string)
	VerifyPollInterval time.Duration
}

// IsolatedLoginResult 返回独立浏览器导出的认证状态
type IsolatedLoginResult struct {
	StorageState        StorageState
	Email               string
	VerifiedAt          time.Time
	DriveError          string
	CloseError          string
	Saved               bool
	VerificationPending bool
	VerificationError   string
}

// IsolatedLoginDriver 定义独立浏览器登录
type IsolatedLoginDriver interface {
	Login(context.Context, IsolatedLoginRequest) (IsolatedLoginResult, error)
}

// AccountVerifyRequest 描述在独立浏览器中打开账户验证页所需的环境与核对回调
type AccountVerifyRequest struct {
	Directory         string
	StorageState      StorageState
	AuthUser          int
	Proxy             string
	Locale            string
	Timezone          string
	View              *camoufoxnative.LiveView
	CheckVerification func(context.Context, StorageState) (bool, error)
	OnVerifyStep      func(string)
	PollInterval      time.Duration
}

// AccountVerifyDriver 定义在独立浏览器中打开账户验证页并自动再核对的能力
type AccountVerifyDriver interface {
	Verify(context.Context, AccountVerifyRequest) (bool, error)
}

// LoadStorageState 读取并校验 Playwright storage state
func LoadStorageState(filePath string) (StorageState, error) {
	var data []byte
	err := retryFileBusy(filePath, func() (err error) {
		data, err = os.ReadFile(filePath)
		return err
	})
	if err != nil {
		return StorageState{}, fmt.Errorf("读取 storage state: %w", err)
	}
	var state StorageState
	if err := json.Unmarshal(data, &state); err != nil {
		return StorageState{}, fmt.Errorf("解析 storage state: %w", err)
	}
	if err := state.Validate(); err != nil {
		return StorageState{}, err
	}
	return state, nil
}

// WriteStorageState 校验后以 0o600 权限原子写回 Playwright storage state
func WriteStorageState(filePath string, state StorageState) error {
	if err := state.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 storage state: %w", err)
	}
	data = append(data, '\n')
	return atomicWriteFile(filePath, data, 0o600)
}

// Validate 校验 storage state 的浏览器字段
func (s StorageState) Validate() error {
	for index, cookie := range s.Cookies {
		if strings.TrimSpace(cookie.Name) == "" || strings.TrimSpace(cookie.Domain) == "" {
			return fmt.Errorf("storage state Cookie %d 缺少名称或域", index)
		}
		if cookie.Path == "" || cookie.Path[0] != '/' {
			return fmt.Errorf("storage state Cookie %s 的路径无效", cookie.Name)
		}
		switch cookie.SameSite {
		case "", "Lax", "Strict", "None":
		default:
			return fmt.Errorf("storage state Cookie %s 的 SameSite 无效", cookie.Name)
		}
	}
	for index, origin := range s.Origins {
		parsed, err := url.Parse(origin.Origin)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			return fmt.Errorf("storage state origin %d 无效", index)
		}
	}
	return nil
}

// CookieHeader 为目标 URL 构造有效未分区 Cookie 头，按 path 长度降序、同长度保持原序
// 规则见 docs/protocol.md「storage-state.json 结构」
func (s StorageState) CookieHeader(targetURL string, now time.Time) (string, error) {
	target, err := url.Parse(targetURL)
	if err != nil {
		return "", err
	}
	nowSec := float64(now.UnixNano()) / 1e9
	isHTTPS := strings.EqualFold(target.Scheme, "https")
	host := target.Hostname()
	reqPath := target.EscapedPath()
	var idxBuf [64]int
	indices := idxBuf[:0]
	samePathLen := true
	firstPathLen := -1
	totalLen := 0
	for index := range s.Cookies {
		cookie := &s.Cookies[index]
		if cookie.PartitionKey != "" || cookie.Value == "" || (cookie.Expires >= 0 && cookie.Expires <= nowSec) {
			continue
		}
		if cookie.Secure && !isHTTPS {
			continue
		}
		if !cookieDomainMatches(cookie.Domain, host) || !cookiePathMatches(cookie.Path, reqPath) {
			continue
		}
		if firstPathLen < 0 {
			firstPathLen = len(cookie.Path)
		} else if len(cookie.Path) != firstPathLen {
			samePathLen = false
		}
		if len(indices) > 0 {
			totalLen += 2
		}
		totalLen += len(cookie.Name) + 1 + len(cookie.Value)
		indices = append(indices, index)
	}
	if len(indices) == 0 {
		return "", nil
	}
	if !samePathLen {
		sort.SliceStable(indices, func(left, right int) bool {
			li, ri := indices[left], indices[right]
			lp, rp := len(s.Cookies[li].Path), len(s.Cookies[ri].Path)
			if lp == rp {
				return li < ri
			}
			return lp > rp
		})
	}
	var b strings.Builder
	b.Grow(totalLen)
	for i, index := range indices {
		if i > 0 {
			b.WriteString("; ")
		}
		cookie := &s.Cookies[index]
		b.WriteString(cookie.Name)
		b.WriteByte('=')
		b.WriteString(cookie.Value)
	}
	return b.String(), nil
}

// CookieValue 返回目标 URL 下最具体的同名 Cookie
func (s StorageState) CookieValue(name string, targetURL string, now time.Time) (string, bool) {
	target, err := url.Parse(targetURL)
	if err != nil {
		return "", false
	}
	return s.cookieValueFor(name, target.Hostname(), target.EscapedPath(), strings.EqualFold(target.Scheme, "https"), float64(now.UnixNano())/1e9)
}

func (s StorageState) cookieValueFor(name, host, reqPath string, isHTTPS bool, nowSec float64) (string, bool) {
	selectedPath := -1
	selected := ""
	for index := range s.Cookies {
		cookie := &s.Cookies[index]
		if cookie.PartitionKey != "" || cookie.Name != name || cookie.Value == "" {
			continue
		}
		if cookie.Expires >= 0 && cookie.Expires <= nowSec {
			continue
		}
		if cookie.Secure && !isHTTPS {
			continue
		}
		if !cookieDomainMatches(cookie.Domain, host) || !cookiePathMatches(cookie.Path, reqPath) {
			continue
		}
		if len(cookie.Path) > selectedPath {
			selected = cookie.Value
			selectedPath = len(cookie.Path)
		}
	}
	return selected, selectedPath >= 0
}

// MergeSetCookieHeaders 将响应 Set-Cookie 合并到未分区条目：替换保留原位、新项追加末尾、过期删除
// 约束：改写在 Cookies 的副本上进行，与 s 共用切片的其他状态不变
func (s *StorageState) MergeSetCookieHeaders(headers []string, sourceURL string, now time.Time) error {
	source, err := url.Parse(sourceURL)
	if err != nil {
		return err
	}
	parsed := make([]*http.Cookie, 0, len(headers))
	for _, header := range headers {
		response := http.Response{Header: http.Header{"Set-Cookie": []string{header}}}
		cookies := response.Cookies()
		if len(cookies) != 1 {
			return fmt.Errorf("Set-Cookie 格式无效")
		}
		parsed = append(parsed, cookies[0])
	}
	cookies := slices.Clone(s.Cookies)
	for _, incoming := range parsed {
		rawDomain := strings.ToLower(strings.TrimSpace(incoming.Domain))
		domainCookie := rawDomain != ""
		domain := rawDomain
		if !domainCookie {
			domain = strings.ToLower(source.Hostname())
		} else if !strings.HasPrefix(domain, ".") {
			domain = "." + domain
		}
		cookiePath := incoming.Path
		if cookiePath == "" {
			cookiePath = defaultCookiePath(source.EscapedPath())
		}
		index := -1
		for existingIndex, existing := range cookies {
			if existing.Name != incoming.Name || existing.Path != cookiePath || existing.PartitionKey != "" {
				continue
			}
			if sameCookieDomain(existing.Domain, domain, domainCookie) {
				index = existingIndex
				break
			}
		}
		expired := incoming.MaxAge < 0 || (incoming.MaxAge == 0 && !incoming.Expires.IsZero() && !incoming.Expires.After(now))
		if expired {
			if index >= 0 {
				cookies = slices.Delete(cookies, index, index+1)
			}
			continue
		}
		expires := float64(-1)
		if incoming.MaxAge > 0 {
			expires = float64(now.Add(time.Duration(incoming.MaxAge)*time.Second).UnixNano()) / 1e9
		} else if !incoming.Expires.IsZero() {
			expires = float64(incoming.Expires.UnixNano()) / 1e9
		}
		cookie := StateCookie{
			Name:     incoming.Name,
			Value:    incoming.Value,
			Domain:   domain,
			Path:     cookiePath,
			Expires:  expires,
			HTTPOnly: incoming.HttpOnly,
			Secure:   incoming.Secure,
			SameSite: sameSiteText(incoming.SameSite),
		}
		if index >= 0 {
			cookies[index] = cookie
		} else {
			cookies = append(cookies, cookie)
		}
	}
	s.Cookies = cookies
	return nil
}

// sameCookieDomain 比较既有 Cookie 与新 Cookie 的域是否一致；带 Domain 属性的 Cookie 忽略前导点差异
func sameCookieDomain(existing string, incoming string, domainCookie bool) bool {
	if strings.EqualFold(existing, incoming) {
		return true
	}
	if !domainCookie {
		return false
	}
	return strings.EqualFold(strings.TrimPrefix(existing, "."), strings.TrimPrefix(incoming, "."))
}

// MarshalJSON 保留 storage state 的扩展根字段
func (s StorageState) MarshalJSON() ([]byte, error) {
	value := make(map[string]json.RawMessage, len(s.extra)+2)
	for key, raw := range s.extra {
		value[key] = append(json.RawMessage(nil), raw...)
	}
	cookieValues := s.Cookies
	if cookieValues == nil {
		cookieValues = []StateCookie{}
	}
	cookies, err := json.Marshal(cookieValues)
	if err != nil {
		return nil, err
	}
	originValues := s.Origins
	if originValues == nil {
		originValues = []StorageOrigin{}
	}
	origins, err := json.Marshal(originValues)
	if err != nil {
		return nil, err
	}
	value["cookies"] = cookies
	value["origins"] = origins
	return json.Marshal(value)
}

// UnmarshalJSON 解析 storage state 并保存扩展根字段
func (s *StorageState) UnmarshalJSON(data []byte) error {
	var value map[string]json.RawMessage
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	var cookies []StateCookie
	if raw, ok := value["cookies"]; ok {
		if err := json.Unmarshal(raw, &cookies); err != nil {
			return err
		}
	}
	var origins []StorageOrigin
	if raw, ok := value["origins"]; ok {
		if err := json.Unmarshal(raw, &origins); err != nil {
			return err
		}
	}
	delete(value, "cookies")
	delete(value, "origins")
	s.Cookies = cookies
	s.Origins = origins
	s.extra = value
	return nil
}

func cookieDomainMatches(cookieDomain string, hostname string) bool {
	domain := strings.TrimPrefix(cookieDomain, ".")
	if len(hostname) == len(domain) {
		return strings.EqualFold(hostname, domain)
	}
	if len(hostname) > len(domain) && hostname[len(hostname)-len(domain)-1] == '.' {
		return strings.EqualFold(hostname[len(hostname)-len(domain):], domain)
	}
	return false
}

func cookiePathMatches(cookiePath string, requestPath string) bool {
	if requestPath == "" {
		requestPath = "/"
	}
	if cookiePath == "/" {
		return true
	}
	if requestPath == cookiePath {
		return true
	}
	return strings.HasPrefix(requestPath, cookiePath) && (strings.HasSuffix(cookiePath, "/") || len(requestPath) > len(cookiePath) && requestPath[len(cookiePath)] == '/')
}

func defaultCookiePath(requestPath string) string {
	if requestPath == "" || requestPath[0] != '/' {
		return "/"
	}
	return path.Dir(requestPath)
}

func sameSiteText(value http.SameSite) string {
	switch value {
	case http.SameSiteStrictMode:
		return "Strict"
	case http.SameSiteNoneMode:
		return "None"
	default:
		return "Lax"
	}
}

func atomicWriteFile(filePath string, data []byte, mode os.FileMode) error {
	return atomicWrite(filePath, data, mode, true)
}

// atomicWriteExistingDirFile 原子写入已有目录中的文件，父目录不存在时返回错误而不重建目录
func atomicWriteExistingDirFile(filePath string, data []byte, mode os.FileMode) error {
	return atomicWrite(filePath, data, mode, false)
}

func atomicWrite(filePath string, data []byte, mode os.FileMode, createDir bool) error {
	target, err := filepath.Abs(filePath)
	if err != nil {
		return fmt.Errorf("解析文件路径: %w", err)
	}
	dir := filepath.Dir(target)
	if createDir {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建文件目录: %w", err)
		}
	}
	temporary, err := os.CreateTemp(dir, "."+filepath.Base(target)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时文件: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return fmt.Errorf("设置文件权限: %w", err)
	}
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return fmt.Errorf("写入临时文件: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("同步临时文件: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("关闭临时文件: %w", err)
	}
	if err := retryFileBusy(target, func() error { return os.Rename(temporaryPath, target) }); err != nil {
		return fmt.Errorf("替换文件: %w", err)
	}
	return nil
}

// retryFileBusy 执行读取或替换 filePath 的 run，文件正被别处打开时每 10 ms 重试，最多 2 秒；其他错误立即返回
func retryFileBusy(filePath string, run func() error) error {
	err := run()
	for deadline := time.Now().Add(2 * time.Second); fileBusy(filePath, err) && time.Now().Before(deadline); err = run() {
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

// fileBusy 判断 err 是否因 Windows 上 filePath 正被别处打开：读取时为错误码 32，替换时为与权限不足相同的错误码 5，以文件本身能否打开写入区分
func fileBusy(filePath string, err error) bool {
	const accessDenied, sharingViolation = syscall.Errno(5), syscall.Errno(32)
	if runtime.GOOS != "windows" || !errors.Is(err, accessDenied) {
		return runtime.GOOS == "windows" && errors.Is(err, sharingViolation)
	}
	file, openErr := os.OpenFile(filePath, os.O_WRONLY, 0)
	if openErr != nil {
		return errors.Is(openErr, sharingViolation)
	}
	_ = file.Close()
	return true
}
