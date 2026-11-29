package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// StateCookie 表示 Playwright storage state 中的 Cookie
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
	Source AuthSource           `json:"source"`
	OAuth  *ChromeOAuthMaterial `json:"oauth,omitempty"`
	Bound  *BoundSession        `json:"bound_session,omitempty"`
}

const authExtensionKey = "aistudio2api"

// SetAuthExtension 写入 aistudio2api 认证扩展
func (s *StorageState) SetAuthExtension(extension AuthExtension) {
	raw, _ := json.Marshal(extension)
	if s.extra == nil {
		s.extra = make(map[string]json.RawMessage)
	}
	s.extra[authExtensionKey] = raw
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

// HasBoundCookie 表示认证状态包含设备绑定的 __Secure-1PSIDRTS Cookie
func (s StorageState) HasBoundCookie() bool {
	for _, cookie := range s.Cookies {
		if cookie.Name == "__Secure-1PSIDRTS" {
			return true
		}
	}
	return false
}

// DeviceBoundSession 表示会话带 __Secure-1PSIDRTS 且缺少本地 Chrome OAuth 续签材料，属于约 2 小时内失效的设备绑定副本
func (s StorageState) DeviceBoundSession() bool {
	if !s.HasBoundCookie() {
		return false
	}
	extension, exists, err := s.AuthExtension()
	if err == nil && exists && extension.OAuth != nil && strings.TrimSpace(extension.OAuth.RefreshToken) != "" {
		return false
	}
	return true
}

// BoundCookieLifetime 按 Chromium MinimumBoundCookieLifetime 返回 DBSC 会话绑定 Cookie 中最早到期者的剩余时间，缺少或已到期时为 0
func (s StorageState) BoundCookieLifetime(session BoundSession, now time.Time) time.Duration {
	lifetime := time.Duration(1<<63 - 1)
	for _, name := range session.Credentials {
		remaining := time.Duration(0)
		for _, cookie := range s.Cookies {
			if cookie.Name != name || cookie.Domain != ".google.com" || cookie.Value == "" {
				continue
			}
			if cookie.Expires < 0 {
				remaining = lifetime
			} else {
				remaining = max(time.Unix(0, int64(cookie.Expires*1e9)).Sub(now), 0)
			}
		}
		lifetime = min(lifetime, remaining)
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
	data, err := os.ReadFile(filePath)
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

// WriteStorageState 原子写回 Playwright storage state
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

// CookieHeader 为目标 URL 构造当前有效的 Cookie 请求头
func (s StorageState) CookieHeader(targetURL string, now time.Time) (string, error) {
	target, err := url.Parse(targetURL)
	if err != nil {
		return "", err
	}
	type candidate struct {
		cookie StateCookie
		index  int
	}
	candidates := make([]candidate, 0, len(s.Cookies))
	for index, cookie := range s.Cookies {
		if cookie.Value == "" || cookie.Expires >= 0 && cookie.Expires <= float64(now.UnixNano())/1e9 {
			continue
		}
		if cookie.Secure && !strings.EqualFold(target.Scheme, "https") {
			continue
		}
		if !cookieDomainMatches(cookie.Domain, target.Hostname()) || !cookiePathMatches(cookie.Path, target.EscapedPath()) {
			continue
		}
		candidates = append(candidates, candidate{cookie: cookie, index: index})
	}
	sort.SliceStable(candidates, func(left, right int) bool {
		if len(candidates[left].cookie.Path) == len(candidates[right].cookie.Path) {
			return candidates[left].index < candidates[right].index
		}
		return len(candidates[left].cookie.Path) > len(candidates[right].cookie.Path)
	})
	parts := make([]string, 0, len(candidates))
	for _, item := range candidates {
		parts = append(parts, item.cookie.Name+"="+item.cookie.Value)
	}
	return strings.Join(parts, "; "), nil
}

// CookieValue 返回目标 URL 下最具体的同名 Cookie
func (s StorageState) CookieValue(name string, targetURL string, now time.Time) (string, bool) {
	target, err := url.Parse(targetURL)
	if err != nil {
		return "", false
	}
	selectedPath := -1
	selected := ""
	for _, cookie := range s.Cookies {
		if cookie.Name != name || cookie.Value == "" {
			continue
		}
		if cookie.Expires >= 0 && cookie.Expires <= float64(now.UnixNano())/1e9 {
			continue
		}
		if cookie.Secure && !strings.EqualFold(target.Scheme, "https") {
			continue
		}
		if !cookieDomainMatches(cookie.Domain, target.Hostname()) || !cookiePathMatches(cookie.Path, target.EscapedPath()) {
			continue
		}
		if len(cookie.Path) > selectedPath {
			selected = cookie.Value
			selectedPath = len(cookie.Path)
		}
	}
	return selected, selectedPath >= 0
}

// MergeSetCookieHeaders 将响应轮换的 Cookie 合并到 storage state，替换的 Cookie 保留原有位置
func (s *StorageState) MergeSetCookieHeaders(headers []string, sourceURL string, now time.Time) error {
	source, err := url.Parse(sourceURL)
	if err != nil {
		return err
	}
	for _, header := range headers {
		response := http.Response{Header: http.Header{"Set-Cookie": []string{header}}}
		cookies := response.Cookies()
		if len(cookies) != 1 {
			return fmt.Errorf("Set-Cookie 格式无效")
		}
		incoming := cookies[0]
		domain := strings.ToLower(incoming.Domain)
		if domain == "" {
			domain = strings.ToLower(source.Hostname())
		}
		cookiePath := incoming.Path
		if cookiePath == "" {
			cookiePath = defaultCookiePath(source.EscapedPath())
		}
		index := -1
		for existingIndex, existing := range s.Cookies {
			if existing.Name == incoming.Name && strings.EqualFold(existing.Domain, domain) && existing.Path == cookiePath && existing.PartitionKey == "" {
				index = existingIndex
				break
			}
		}
		if incoming.MaxAge < 0 || !incoming.Expires.IsZero() && !incoming.Expires.After(now) {
			if index >= 0 {
				s.Cookies = append(s.Cookies[:index], s.Cookies[index+1:]...)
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
			s.Cookies[index] = cookie
		} else {
			s.Cookies = append(s.Cookies, cookie)
		}
	}
	return nil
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
	domain := strings.TrimPrefix(strings.ToLower(cookieDomain), ".")
	host := strings.ToLower(hostname)
	return host == domain || strings.HasSuffix(host, "."+domain)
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
	if err := os.Rename(temporaryPath, target); err != nil {
		return fmt.Errorf("替换文件: %w", err)
	}
	return nil
}
