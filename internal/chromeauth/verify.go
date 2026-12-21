package chromeauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

const aiStudioChatURL = "https://aistudio.google.com/prompts/new_chat"

const maxCookieAuthUsers = 10

// ErrSignedOut 表示 Cookie 打开 AI Studio 时被转到登录页
var ErrSignedOut = errors.New("Cookie 未登录 AI Studio 或已失效")

// accountEmailPattern 匹配 AI Studio 页面全局数据中当前登录账户的邮箱
var accountEmailPattern = regexp.MustCompile(`"oPEP7c":("(?:[^"\\]|\\.)*")`)

// Verification 保存 AI Studio 登录页与模型目录验收结果
type Verification struct {
	Email      string
	ModelCount int
}

// CookieAccount 是同一份 Cookie 中一个 Google 会话序号上登录 AI Studio 的账户
type CookieAccount struct {
	AuthUser int
	Email    string
	// BenefitTier 是识别阶段顺带读取的账户权益等级，读取失败时为空
	BenefitTier string
	// Restricted 是该会话打开 AI Studio 时被转到 Google 受限页的原因，此时邮箱为空
	Restricted string
}

// Verifier 复用一次 AI Studio 首页公共头读取，为同一出口下各账号分别建立隔离的 HTTP 客户端执行验证与访问检查
type Verifier struct {
	proxy   string
	headers http.Header
}

// NewVerifier 经 proxy 读取一次 AI Studio 官网公共头并返回可并发复用的 Verifier
func NewVerifier(ctx context.Context, proxy string) (*Verifier, error) {
	client, err := aistudio.NewProxyHTTPClient(proxy)
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()
	headers, err := aistudio.DiscoverPublicHeaders(ctx, client)
	if err != nil {
		return nil, err
	}
	return &Verifier{proxy: proxy, headers: headers}, nil
}

// NewLazyVerifier 在后台异步读取一次 AI Studio 官网公共头，返回可并发调用的函数；读取失败时不缓存，后续调用重试并在成功后复用
func NewLazyVerifier(ctx context.Context, proxy string) func() (*Verifier, error) {
	return newLazyVerifier(ctx, func(callCtx context.Context) (*Verifier, error) {
		return NewVerifier(callCtx, proxy)
	})
}

func newLazyVerifier(ctx context.Context, build func(context.Context) (*Verifier, error)) func() (*Verifier, error) {
	type result struct {
		verifier *Verifier
		err      error
	}
	ch := make(chan result, 1)
	go func() {
		verifier, err := build(ctx)
		ch <- result{verifier, err}
	}()
	var (
		mu     sync.Mutex
		cached *Verifier
		waited bool
	)
	return func() (*Verifier, error) {
		mu.Lock()
		defer mu.Unlock()
		if cached != nil {
			return cached, nil
		}
		if !waited {
			waited = true
			res := <-ch
			if res.err == nil {
				cached = res.verifier
				return cached, nil
			}
			return nil, res.err
		}
		verifier, err := build(ctx)
		if err != nil {
			return nil, err
		}
		cached = verifier
		return cached, nil
	}
}

func (v *Verifier) newClient(state *aistudio.StorageState) (*http.Client, error) {
	if _, err := aistudio.NewSigner().Authorization(*state); err != nil {
		return nil, err
	}
	client, err := aistudio.NewProxyHTTPClient(v.proxy)
	if err != nil {
		return nil, err
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client, nil
}

type responseCookies struct {
	sourceURL string
	values    []string
}

func captureResponseCookies(response *http.Response, sourceURL string) responseCookies {
	return responseCookies{sourceURL: sourceURL, values: response.Header.Values("Set-Cookie")}
}

func (c responseCookies) mergeInto(state *aistudio.StorageState) error {
	if len(c.values) == 0 {
		return nil
	}
	return state.MergeSetCookieHeaders(c.values, c.sourceURL, time.Now())
}

// runChecks 复用一次公共头读取并发执行对话页、可选的模型目录与 GetLoggingContext 校验
// 并发期间仅只读访问 state，结束后按对话页、模型目录、日志上下文顺序检查错误并合并 Set-Cookie
func (v *Verifier) runChecks(ctx context.Context, client *http.Client, state *aistudio.StorageState, authUser int, withModels bool, withLogging bool) (Verification, error) {
	var (
		email        string
		chatCookies  responseCookies
		chatErr      error
		models       int
		modelCookies responseCookies
		modelsErr    error
		logCookies   responseCookies
		loggingErr   error
		group        sync.WaitGroup
	)
	group.Go(func() {
		email, chatCookies, chatErr = fetchChatPage(ctx, client, state, v.headers.Get("User-Agent"), authUser)
	})
	if withModels {
		group.Go(func() {
			models, modelCookies, modelsErr = fetchModels(ctx, client, state, v.headers, authUser)
		})
	}
	if withLogging {
		group.Go(func() {
			logCookies, loggingErr = fetchLoggingContext(ctx, client, state, v.headers, authUser)
		})
	}
	group.Wait()
	if chatErr != nil {
		return Verification{}, chatErr
	}
	if withModels && modelsErr != nil {
		return Verification{}, modelsErr
	}
	if withLogging && loggingErr != nil && !errors.Is(loggingErr, camoufoxnative.ErrRegionNotSupported) {
		return Verification{}, loggingErr
	}
	for _, batch := range []responseCookies{chatCookies, modelCookies, logCookies} {
		if err := batch.mergeInto(state); err != nil {
			return Verification{}, err
		}
	}
	return Verification{Email: email, ModelCount: models}, nil
}

// VerifyAndCheckAccess 并发完成登录页校验、实时模型目录读取与 GetLoggingContext 访问检查
// 账户受限时返回对应拒绝错误，但出口地区不受支持（ErrRegionNotSupported）不视为拒绝
func (v *Verifier) VerifyAndCheckAccess(ctx context.Context, state *aistudio.StorageState, authUser int) (Verification, error) {
	client, err := v.newClient(state)
	if err != nil {
		return Verification{}, err
	}
	defer client.CloseIdleConnections()
	return v.runChecks(ctx, client, state, authUser, true, true)
}

// CheckAccess 以第 authUser 个会话并发打开对话页并调用 GetLoggingContext，返回登录账户邮箱
// 账户受限时返回对应拒绝错误，但出口地区不受支持（ErrRegionNotSupported）不视为拒绝
func (v *Verifier) CheckAccess(ctx context.Context, state *aistudio.StorageState, authUser int) (string, error) {
	client, err := v.newClient(state)
	if err != nil {
		return "", err
	}
	defer client.CloseIdleConnections()
	result, err := v.runChecks(ctx, client, state, authUser, false, true)
	if err != nil {
		return "", err
	}
	return result.Email, nil
}

// VerifyAuthUser 验证 Cookie 中第 authUser 个会话可打开 AI Studio 对话页并读取实时模型目录，同时将响应 Cookie 合并回 state
func VerifyAuthUser(ctx context.Context, state *aistudio.StorageState, proxy string, authUser int) (Verification, error) {
	client, headers, err := newVerifyClient(ctx, state, proxy)
	if err != nil {
		return Verification{}, err
	}
	defer client.CloseIdleConnections()
	return (&Verifier{proxy: proxy, headers: headers}).runChecks(ctx, client, state, authUser, true, false)
}

// CheckAccess 以 Cookie 中第 authUser 个会话打开对话页并调用 GetLoggingContext，返回登录账户邮箱
// 账户被 Google 限制使用 AI Studio 时返回对应拒绝错误，但出口地区不受支持（ErrRegionNotSupported）不视为拒绝
func CheckAccess(ctx context.Context, state *aistudio.StorageState, proxy string, authUser int) (string, error) {
	client, headers, err := newVerifyClient(ctx, state, proxy)
	if err != nil {
		return "", err
	}
	defer client.CloseIdleConnections()
	result, err := (&Verifier{proxy: proxy, headers: headers}).runChecks(ctx, client, state, authUser, false, true)
	if err != nil {
		return "", err
	}
	return result.Email, nil
}

// DiscoverCookieAccounts 从 u/0 起依次探测 Cookie 中各会话登录的 AI Studio 账户（最多 maxCookieAuthUsers 个）
// 遇到受限跳转页时，对 u/1+ 追加 GetLoggingContext 核对是否因序号不存在返回鉴权失败；有效受限会话记录原因并继续
// 遇到 u/1+ 未登录、鉴权失败或邮箱与先前会话重复时终止扫描，随后并发补拉各正常会话的权益等级
func DiscoverCookieAccounts(ctx context.Context, state *aistudio.StorageState, proxy string) ([]CookieAccount, error) {
	client, headers, err := newVerifyClient(ctx, state, proxy)
	if err != nil {
		return nil, err
	}
	defer client.CloseIdleConnections()
	return discoverSessions(ctx, client, state, headers)
}

func discoverSessions(ctx context.Context, client *http.Client, state *aistudio.StorageState, headers http.Header) ([]CookieAccount, error) {
	var accounts []CookieAccount
	for authUser := range maxCookieAuthUsers {
		email, err := verifyChatPage(ctx, client, state, headers.Get("User-Agent"), authUser)
		if authUser > 0 && errors.Is(err, ErrSignedOut) {
			break
		}
		if denial := aistudio.RestrictionDenial(err); denial != nil {
			if authUser > 0 && aistudio.DefinitiveAuthenticationFailure(verifyLoggingContext(ctx, client, state, headers, authUser)) {
				break
			}
			accounts = append(accounts, CookieAccount{AuthUser: authUser, Restricted: denial.Error()})
			continue
		}
		if err != nil {
			return nil, err
		}
		email = strings.ToLower(email)
		if slices.ContainsFunc(accounts, func(account CookieAccount) bool { return account.Email == email }) {
			break
		}
		accounts = append(accounts, CookieAccount{AuthUser: authUser, Email: email})
	}
	var group sync.WaitGroup
	for index := range accounts {
		if accounts[index].Restricted != "" || accounts[index].Email == "" {
			continue
		}
		accountIndex := index
		authUser := accounts[accountIndex].AuthUser
		group.Go(func() {
			if tier, err := fetchBenefitTier(ctx, client, state, headers, authUser); err == nil {
				accounts[accountIndex].BenefitTier = tier.String()
			}
		})
	}
	group.Wait()
	return accounts, nil
}

// newVerifyClient 创建验证用的 HTTP 客户端并读取官网公共请求头，客户端不跟随重定向
func newVerifyClient(ctx context.Context, state *aistudio.StorageState, proxy string) (*http.Client, http.Header, error) {
	if _, err := aistudio.NewSigner().Authorization(*state); err != nil {
		return nil, nil, err
	}
	client, err := aistudio.NewProxyHTTPClient(proxy)
	if err != nil {
		return nil, nil, err
	}
	headers, err := aistudio.DiscoverPublicHeaders(ctx, client)
	if err != nil {
		client.CloseIdleConnections()
		return nil, nil, err
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return client, headers, nil
}

func chatURLForAuthUser(authUser int) string {
	if authUser > 0 {
		return fmt.Sprintf("https://aistudio.google.com/u/%d/prompts/new_chat", authUser)
	}
	return aiStudioChatURL
}

func fetchChatPage(ctx context.Context, client *http.Client, state *aistudio.StorageState, userAgent string, authUser int) (string, responseCookies, error) {
	targetURL := chatURLForAuthUser(authUser)
	cookie, err := state.CookieHeader(targetURL, time.Now())
	if err != nil {
		return "", responseCookies{}, err
	}
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	request.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	request.Header.Set("Cookie", cookie)
	request.Header.Set("User-Agent", userAgent)
	response, err := client.Do(request)
	if err != nil {
		return "", responseCookies{}, fmt.Errorf("访问 AI Studio 登录页: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return "", responseCookies{}, fmt.Errorf("读取 AI Studio 登录页: %w", err)
	}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		if location, err := response.Location(); err == nil {
			if denial := camoufoxnative.PageDenial(location); denial != nil {
				return "", responseCookies{}, denial
			}
		}
		return "", responseCookies{}, ErrSignedOut
	}
	if response.StatusCode != http.StatusOK {
		return "", responseCookies{}, fmt.Errorf("AI Studio 登录页返回 HTTP %d", response.StatusCode)
	}
	var email string
	if match := accountEmailPattern.FindSubmatch(body); match == nil || json.Unmarshal(match[1], &email) != nil || !strings.Contains(email, "@") {
		return "", responseCookies{}, fmt.Errorf("AI Studio 页面缺少登录账户")
	}
	return email, captureResponseCookies(response, targetURL), nil
}

func verifyChatPage(ctx context.Context, client *http.Client, state *aistudio.StorageState, userAgent string, authUser int) (string, error) {
	email, cookies, err := fetchChatPage(ctx, client, state, userAgent, authUser)
	if err != nil {
		return "", err
	}
	return email, cookies.mergeInto(state)
}

func fetchBenefitTier(ctx context.Context, client *http.Client, state *aistudio.StorageState, headers http.Header, authUser int) (aistudio.BenefitTier, error) {
	response, err := makerSuiteRequest(ctx, client, state, headers, authUser, "GetAiStudioBenefitTier")
	if err != nil {
		return aistudio.BenefitTierFree, fmt.Errorf("读取 AI Studio 账户权益: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return aistudio.BenefitTierFree, err
	}
	if response.StatusCode != http.StatusOK {
		return aistudio.BenefitTierFree, aistudio.DecodeRPCError("GetAiStudioBenefitTier", response.StatusCode, body)
	}
	return aistudio.DecodeBenefitTier(body)
}

func fetchLoggingContext(ctx context.Context, client *http.Client, state *aistudio.StorageState, headers http.Header, authUser int) (responseCookies, error) {
	response, err := makerSuiteRequest(ctx, client, state, headers, authUser, "GetLoggingContext")
	if err != nil {
		return responseCookies{}, fmt.Errorf("读取 AI Studio 日志上下文: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return responseCookies{}, err
	}
	if response.StatusCode != http.StatusOK {
		return responseCookies{}, aistudio.DecodeRPCError("GetLoggingContext", response.StatusCode, body)
	}
	return captureResponseCookies(response, aistudio.MakerSuiteRPCBase+"GetLoggingContext"), nil
}

func verifyLoggingContext(ctx context.Context, client *http.Client, state *aistudio.StorageState, headers http.Header, authUser int) error {
	cookies, err := fetchLoggingContext(ctx, client, state, headers, authUser)
	if err != nil {
		return err
	}
	return cookies.mergeInto(state)
}

func makerSuiteRequest(ctx context.Context, client *http.Client, state *aistudio.StorageState, headers http.Header, authUser int, method string) (*http.Response, error) {
	url := aistudio.MakerSuiteRPCBase + method
	cookie, err := state.CookieHeader(url, time.Now())
	if err != nil {
		return nil, err
	}
	authorization, err := aistudio.NewSigner().Authorization(*state)
	if err != nil {
		return nil, err
	}
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte("[]")))
	request.Header = headers.Clone()
	request.Header.Set("Accept", "*/*")
	request.Header.Set("Authorization", authorization)
	request.Header.Set("Content-Type", aistudio.JSONProtobufContentType)
	request.Header.Set("Cookie", cookie)
	request.Header.Set("Origin", "https://aistudio.google.com")
	request.Header.Set("Referer", "https://aistudio.google.com/")
	request.Header.Set("Sec-Fetch-Dest", "empty")
	request.Header.Set("Sec-Fetch-Mode", "cors")
	request.Header.Set("Sec-Fetch-Site", "same-site")
	request.Header.Set("X-Goog-Authuser", strconv.Itoa(authUser))
	return client.Do(request)
}

func fetchModels(ctx context.Context, client *http.Client, state *aistudio.StorageState, headers http.Header, authUser int) (int, responseCookies, error) {
	url := aistudio.MakerSuiteRPCBase + "ListModels"
	response, err := makerSuiteRequest(ctx, client, state, headers, authUser, "ListModels")
	if err != nil {
		return 0, responseCookies{}, fmt.Errorf("读取 AI Studio 模型目录: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		return 0, responseCookies{}, fmt.Errorf("AI Studio ListModels 返回 HTTP %d", response.StatusCode)
	}
	if !strings.HasPrefix(strings.ToLower(response.Header.Get("Content-Type")), aistudio.JSONProtobufContentType) {
		return 0, responseCookies{}, fmt.Errorf("AI Studio ListModels 返回未识别的 Content-Type %q", response.Header.Get("Content-Type"))
	}
	models, err := aistudio.ParseModels(response.Body)
	if err != nil {
		return 0, responseCookies{}, err
	}
	if len(models) == 0 {
		return 0, responseCookies{}, fmt.Errorf("AI Studio ListModels 返回空目录")
	}
	return len(models), captureResponseCookies(response, url), nil
}
