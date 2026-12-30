package chromeauth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// MaxCookieAge 是 Chrome 允许 Cookie 从写入到到期的最长时长，即 400 天，更晚的到期时间按它截断
const MaxCookieAge = 400 * 24 * time.Hour

// MaxImportConcurrency 是同一出口上并发导入 Chrome 账号与校验的请求数上限
const MaxImportConcurrency = 8

type tokenRecord struct {
	encryptedToken []byte
	bindingKey     []byte
}

// Account 描述本机 Chrome 中可发现的 Google 账号
type Account struct {
	ID             string `json:"id"`
	GaiaID         string `json:"-"`
	Profile        string `json:"profile"`
	DisplayName    string `json:"display_name"`
	Email          string `json:"email"`
	Importable     bool   `json:"importable"`
	token          tokenRecord
	hasToken       bool
	acceptLanguage string
}

// Session 在单次批量 Chrome 导入内复用账号发现结果、Chrome 主版本与 App-Bound 主密钥
type Session struct {
	root        string
	accounts    []Account
	chromeMajor func() (string, error)
	masterKey   func() ([]byte, error)
}

// OpenSession 发现 chromeRoot 中的账号并返回可并发复用的导入会话
func OpenSession(chromeRoot string) (*Session, error) {
	if err := ensurePlatformImport(); err != nil {
		return nil, err
	}
	root, err := ChromeRoot(chromeRoot)
	if err != nil {
		return nil, err
	}
	accounts, err := Discover(root)
	if err != nil {
		return nil, err
	}
	return &Session{
		root:        root,
		accounts:    accounts,
		chromeMajor: sync.OnceValues(func() (string, error) { return readChromeMajor(root) }),
		masterKey:   sync.OnceValues(func() ([]byte, error) { return retrieveV20Key(root) }),
	}, nil
}

// Accounts 返回发现的本机 Chrome 账号列表
func (s *Session) Accounts() []Account {
	return s.accounts
}

// SelectAccounts 按 Profiles、Emails 与 AccountIDs 的并集选出待导入账号并按邮箱去重
func (s *Session) SelectAccounts(options ImportOptions) ([]Account, error) {
	return selectAccounts(s.accounts, options.Profiles, options.Emails, options.AccountIDs)
}

// ImportAccount 复用会话缓存的主密钥、Chrome 主版本与已发现的 token_service 记录导入单个账号
func (s *Session) ImportAccount(ctx context.Context, proxy string, account Account) (ImportResult, error) {
	proxyURL := strings.TrimSpace(proxy)
	if err := config.ValidateProxy(proxyURL); err != nil {
		return ImportResult{}, err
	}
	major, err := s.chromeMajor()
	if err != nil {
		return ImportResult{}, err
	}
	masterKey, err := s.masterKey()
	if err != nil {
		return ImportResult{}, err
	}
	return importAccount(ctx, s.root, proxyURL, account, masterKey, major)
}

// ImportOptions 保存 Chrome 批量导入参数，ChromeRoot 为空时使用稳定版默认目录
// AccountIDs、Profiles 与 Emails 取并集匹配并按邮箱去重
type ImportOptions struct {
	AccountIDs []string
	ChromeRoot string
	Proxy      string
	Profiles   []string
	Emails     []string
}

// ImportResult 是单个 Chrome 账号导入后、尚未做 AI Studio 可访问性验证的 StorageState 与元信息
type ImportResult struct {
	Profile     string
	DisplayName string
	Email       string
	CookieCount int
	State       aistudio.StorageState
}

// ProfileTierResult 是按需检测单个本机 Chrome 账号权益的结果
type ProfileTierResult struct {
	ID          string
	BenefitTier string
	Restricted  string
	Error       string
}

// CheckProfileTiers 复用一次主密钥读取与官网公共头，并发（最多 MaxImportConcurrency 路）检测所选 Chrome 账号的 AI Studio 权益
// onResult 由内部互斥锁串行回调，ctx 取消后不再触发回调
func CheckProfileTiers(ctx context.Context, options ImportOptions, onResult func(ProfileTierResult)) error {
	if err := ensurePlatformImport(); err != nil {
		return err
	}
	proxyURL := strings.TrimSpace(options.Proxy)
	if err := config.ValidateProxy(proxyURL); err != nil {
		return err
	}
	session, err := OpenSession(options.ChromeRoot)
	if err != nil {
		return err
	}
	selected, err := session.SelectAccounts(options)
	if err != nil {
		return err
	}
	masterKey, err := session.masterKey()
	if err != nil {
		return err
	}
	major, err := session.chromeMajor()
	if err != nil {
		return err
	}
	client, err := aistudio.NewProxyHTTPClient(proxyURL)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	headers, err := aistudio.DiscoverPublicHeaders(ctx, client)
	if err != nil {
		return err
	}
	sem := make(chan struct{}, MaxImportConcurrency)
	var emitMu sync.Mutex
	var group sync.WaitGroup
	for _, account := range selected {
		if ctx.Err() != nil {
			break
		}
		account := account
		group.Go(func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			item := ProfileTierResult{ID: account.ID}
			imported, err := importAccount(ctx, session.root, proxyURL, account, masterKey, major)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				item.Error = err.Error()
			} else if tier, err := fetchBenefitTier(ctx, client, &imported.State, headers, 0); err != nil {
				if ctx.Err() != nil {
					return
				}
				if denial := aistudio.RestrictionDenial(err); denial != nil {
					item.Restricted = denial.Error()
				} else {
					item.Error = err.Error()
				}
			} else {
				item.BenefitTier = tier.String()
			}
			if onResult != nil && ctx.Err() == nil {
				emitMu.Lock()
				onResult(item)
				emitMu.Unlock()
			}
		})
	}
	group.Wait()
	return ctx.Err()
}

// Refresh 以来源 Chrome profile 身份用保存的 OAuth 续签材料重新签发 Google Cookie，并返回 google.com 的 DBSC 会话登记
func Refresh(ctx context.Context, source aistudio.AuthSource, material aistudio.ChromeOAuthMaterial, proxy string) ([]aistudio.StateCookie, *aistudio.BoundSession, error) {
	identity, proxyURL, err := sourceIdentity(source, proxy)
	if err != nil {
		return nil, nil, err
	}
	cookies, bound, err := fetchGoogleCookies(ctx, identity, material.GaiaID, material.RefreshToken, material.WrappedBindingKey, proxyURL)
	if err != nil {
		return nil, nil, err
	}
	return toStorageCookies(cookies), bound, nil
}

// ChromeRoot 返回非空的自定义 Chrome User Data 目录，root 为空时返回稳定版默认目录
func ChromeRoot(root string) (string, error) {
	if trimmed := strings.TrimSpace(root); trimmed != "" {
		return trimmed, nil
	}
	return DefaultChromeRoot()
}

func sourceIdentity(source aistudio.AuthSource, proxy string) (chromeIdentity, string, error) {
	if err := ensurePlatformImport(); err != nil {
		return chromeIdentity{}, "", err
	}
	proxyURL := strings.TrimSpace(proxy)
	err := config.ValidateProxy(proxyURL)
	if err != nil {
		return chromeIdentity{}, "", err
	}
	root, err := ChromeRoot(source.Root)
	if err != nil {
		return chromeIdentity{}, "", err
	}
	identity, err := readChromeIdentity(root, source.Profile)
	identity.account = source.Email
	return identity, proxyURL, err
}

func importAccount(ctx context.Context, chromeRoot string, proxy string, account Account, masterKey []byte, chromeMajor string) (ImportResult, error) {
	var (
		gaiaID         string
		encryptedToken []byte
		wrappedKey     []byte
		err            error
	)
	if account.hasToken {
		if len(account.token.encryptedToken) == 0 {
			return ImportResult{}, fmt.Errorf("%s 的 token_service 缺少认证材料", account.Profile)
		}
		gaiaID, encryptedToken, wrappedKey = account.GaiaID, account.token.encryptedToken, account.token.bindingKey
	} else {
		gaiaID, encryptedToken, wrappedKey, err = readTokenService(chromeRoot, account.Profile, account.GaiaID)
		if err != nil {
			return ImportResult{}, err
		}
	}
	token, err := decryptV20Token(masterKey, encryptedToken)
	if err != nil {
		return ImportResult{}, err
	}
	var identity chromeIdentity
	if chromeMajor != "" {
		acceptLanguage := account.acceptLanguage
		if acceptLanguage == "" {
			acceptLanguage = acceptLanguageHeader(profileLanguages(chromeRoot, account.Profile))
		}
		identity = chromeIdentity{
			userAgent:      chromeUserAgent(chromeMajor),
			acceptLanguage: acceptLanguage,
		}
	} else {
		identity, err = readChromeIdentity(chromeRoot, account.Profile)
		if err != nil {
			return ImportResult{}, err
		}
	}
	identity.account = account.Email
	cookies, bound, err := fetchGoogleCookies(ctx, identity, gaiaID, token, wrappedKey, proxy)
	if err != nil {
		return ImportResult{}, err
	}
	state := aistudio.StorageState{Cookies: toStorageCookies(cookies), Origins: []aistudio.StorageOrigin{}}
	state.SetAuthExtension(aistudio.AuthExtension{
		Source: aistudio.AuthSource{Browser: "chrome", Root: chromeRoot, Profile: account.Profile, Email: strings.ToLower(strings.TrimSpace(account.Email))},
		OAuth: &aistudio.ChromeOAuthMaterial{
			GaiaID: gaiaID, RefreshToken: token, WrappedBindingKey: append([]byte(nil), wrappedKey...),
		},
		Bound: bound,
	})
	return ImportResult{
		Profile: account.Profile, DisplayName: account.DisplayName,
		Email:       strings.ToLower(strings.TrimSpace(account.Email)),
		CookieCount: len(cookies), State: state,
	}, nil
}

func selectAccounts(accounts []Account, profiles []string, emails []string, ids []string) ([]Account, error) {
	requestedIDs := normalizedSet(ids)
	requestedProfiles := normalizedSet(profiles)
	requestedEmails := normalizedSet(emails)
	if len(requestedProfiles) == 0 && len(requestedEmails) == 0 && len(requestedIDs) == 0 {
		return nil, fmt.Errorf("未选择 Chrome 账号")
	}
	selected := make([]Account, 0, len(accounts))
	foundIDs := make(map[string]struct{})
	foundProfiles := make(map[string]struct{})
	foundEmails := make(map[string]struct{})
	for _, account := range accounts {
		profile := strings.ToLower(strings.TrimSpace(account.Profile))
		email := strings.ToLower(strings.TrimSpace(account.Email))
		_, profileMatch := requestedProfiles[profile]
		_, emailMatch := requestedEmails[email]
		_, idMatch := requestedIDs[strings.ToLower(account.ID)]
		if !profileMatch && !emailMatch && !idMatch {
			continue
		}
		if !account.Importable {
			return nil, fmt.Errorf("%s 缺少可导入的 OAuth 认证材料", account.Profile)
		}
		if !strings.Contains(email, "@") {
			return nil, fmt.Errorf("%s 缺少账号邮箱", account.Profile)
		}
		foundIDs[strings.ToLower(account.ID)] = struct{}{}
		foundProfiles[profile] = struct{}{}
		if _, exists := foundEmails[email]; exists {
			continue
		}
		selected = append(selected, account)
		foundEmails[email] = struct{}{}
	}
	if missing := missingValues(requestedIDs, foundIDs); len(missing) != 0 {
		return nil, fmt.Errorf("找不到选中的 Chrome 账号")
	}
	if missing := missingValues(requestedProfiles, foundProfiles); len(missing) != 0 {
		return nil, fmt.Errorf("找不到 Chrome Profile: %s", strings.Join(missing, ", "))
	}
	if missing := missingValues(requestedEmails, foundEmails); len(missing) != 0 {
		return nil, fmt.Errorf("找不到 Chrome 账号: %s", strings.Join(missing, ", "))
	}
	return selected, nil
}

func normalizedSet(values []string) map[string]struct{} {
	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value != "" {
			result[value] = struct{}{}
		}
	}
	return result
}

func missingValues(requested map[string]struct{}, found map[string]struct{}) []string {
	missing := make([]string, 0)
	for value := range requested {
		if _, ok := found[value]; !ok {
			missing = append(missing, value)
		}
	}
	sort.Strings(missing)
	return missing
}

// decryptV20Token 用 App-Bound 主密钥解密 Chrome v20 格式的 refresh token
// 密文帧布局（总长至少 31 字节，无 AAD）：3B 前缀 "v20" + 12B AES-GCM nonce + 密文与末尾 16B tag
func decryptV20Token(masterKey []byte, encrypted []byte) (string, error) {
	if len(encrypted) < 3+12+16 || string(encrypted[:3]) != "v20" {
		return "", fmt.Errorf("refresh token 密文版本不是 v20")
	}
	block, err := aes.NewCipher(masterKey)
	if err != nil {
		return "", fmt.Errorf("创建 AES 解密器: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("创建 GCM 解密器: %w", err)
	}
	plaintext, err := gcm.Open(nil, encrypted[3:15], encrypted[15:], nil)
	if err != nil {
		return "", fmt.Errorf("refresh token 解密失败")
	}
	return string(plaintext), nil
}

func toStorageCookies(cookies []multiloginCookie) []aistudio.StateCookie {
	now := time.Now()
	result := make([]aistudio.StateCookie, 0, len(cookies))
	for _, cookie := range cookies {
		domain := cookie.Domain
		if domain == "" && cookie.Host != "" && !strings.HasPrefix(cookie.Host, ".") {
			domain = cookie.Host
		}
		expires := float64(-1)
		if cookie.MaxAge != nil {
			lifetime := time.Duration(*cookie.MaxAge * float64(time.Second))
			if lifetime > MaxCookieAge {
				lifetime = MaxCookieAge
			}
			expires = float64(now.Add(lifetime).UnixNano()) / 1e9
		}
		path := cookie.Path
		if path == "" {
			path = "/"
		}
		sameSite := strings.ToLower(cookie.SameSite)
		if sameSite != "none" && sameSite != "lax" && sameSite != "strict" {
			sameSite = ""
		} else {
			sameSite = strings.ToUpper(sameSite[:1]) + sameSite[1:]
		}
		result = append(result, aistudio.StateCookie{
			Name: cookie.Name, Value: cookie.Value, Domain: domain, Path: path,
			Expires: expires, HTTPOnly: cookie.IsHTTPOnly, Secure: cookie.IsSecure, SameSite: sameSite,
		})
	}
	return result
}
