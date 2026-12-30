package setup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/chromeauth"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/egress"
	"github.com/Mag1cFall/AIStudio2API/internal/i18n"
)

type setupStrings []string

func (values *setupStrings) String() string {
	return strings.Join(*values, ",")
}

func (values *setupStrings) Set(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf("参数值不能为空")
	}
	*values = append(*values, value)
	return nil
}

type setupOptions struct {
	storageState string
	cookies      string
	cdp          string
	login        bool
	chromeRoot   string
	profiles     setupStrings
	emails       setupStrings
	proxy        string
	egress       string
	locale       string
	timezone     string
	authUser     int
	authUserSet  bool
	remote       string
	token        string
	renew        bool
	// proxies 在本机导入且 PROXY 有多个代理时为各账户分配出口，其余情况为 nil
	proxies *aistudio.ProxyPool
	// poolProxy 是保存账户时绑定的代理池代理
	poolProxy string
}

// accountTarget 是导入账户的保存位置，Save 的 poolProxy 是账户绑定的代理池代理，没有时为空
type accountTarget interface {
	Save(ctx context.Context, accountConfig aistudio.AccountConfig, state aistudio.StorageState, fingerprintDirectory string, poolProxy string) (string, error)
}

// Run 执行本机 Chrome 导入、文件导入或隔离登录，结果写入本机账户目录或远程实例；systemProxy 返回当前的系统代理，没有时为空
// 上传到远程实例的账户若含 Chrome OAuth 材料，则留在前台持续续签
func Run(ctx context.Context, cfg config.Config, args []string, systemProxy func() string) error {
	camoufoxnative.ConfigureSource(cfg.CamoufoxPath, cfg.CamoufoxVersion)
	options, err := parseSetupFlags(args, cfg)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: cfg.RequestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	if options.renew {
		renewals, err := originRenewals(options.remote)
		if err != nil {
			return err
		}
		return renewRemote(ctx, renewals, i18n.Stdout, pushTo(client, systemProxy))
	}
	renewalProxy := options.egress
	options.applySystemProxy(systemProxy)
	input := bufio.NewReader(os.Stdin)
	var target accountTarget
	var remote *remoteTarget
	if options.remote != "" {
		token := options.token
		if token == "" {
			if token, err = readPairingToken(input, i18n.Stdout); err != nil {
				return err
			}
		}
		remote = &remoteTarget{client: client, origin: options.remote, token: token, proxy: renewalProxy}
		target = remote
	} else {
		if err := validateSetupRoot(cfg.AuthStates); err != nil {
			return err
		}
		store := aistudio.NewAccountStore(cfg.AuthStates)
		target = localTarget{store: store}
		if options.proxies, err = exitPool(ctx, store, options.proxy, config.ProxyList(cfg.Proxy)); err != nil {
			return err
		}
	}
	importErr := importAccounts(ctx, cfg, target, options, input)
	if remote == nil || len(remote.renewals) == 0 {
		return importErr
	}
	if err := saveRenewals(remote.renewals); err != nil || importErr != nil {
		return errors.Join(importErr, err)
	}
	return renewRemote(ctx, remote.renewals, i18n.Stdout, pushTo(client, systemProxy))
}

func importAccounts(ctx context.Context, cfg config.Config, target accountTarget, options setupOptions, input io.Reader) error {
	if options.storageState == "" && options.cookies == "" && options.cdp == "" && !options.login {
		return importChromeAccounts(ctx, cfg, target, options, input, i18n.Stdout)
	}
	options = options.nextExit()
	if options.remote == "" {
		options.locale, options.timezone = exitEnvironment(ctx, options)
	}
	if options.storageState != "" {
		return importStorageState(ctx, target, options)
	}
	if options.cookies != "" || options.cdp != "" {
		return importCookies(ctx, target, options)
	}
	if !camoufoxnative.HasDisplay() {
		return camoufoxnative.ErrNoDisplay
	}
	driver, err := defaultSetupLoginDriver(ctx, options.egress)
	if err != nil {
		return err
	}
	return importIsolatedLogin(ctx, target, options, driver)
}

type localTarget struct {
	store *aistudio.AccountStore
}

func (target localTarget) Save(
	_ context.Context,
	accountConfig aistudio.AccountConfig,
	state aistudio.StorageState,
	fingerprintDirectory string,
	poolProxy string,
) (string, error) {
	account, publishLease, err := target.store.Create(accountConfig, state)
	if err != nil {
		return "", err
	}
	if fingerprintDirectory != "" {
		if err := camoufoxnative.PersistAccountFingerprint(fingerprintDirectory, account.Directory); err != nil {
			return "", errors.Join(err, target.store.Delete(account), publishLease.Release())
		}
	}
	if poolProxy != "" {
		if err := publishLease.BindProxy(poolProxy); err != nil {
			return "", errors.Join(fmt.Errorf("保存账户绑定的代理: %w", err), target.store.Delete(account), publishLease.Release())
		}
	}
	return account.Config.Label, publishLease.Release()
}

// remoteTarget 凭配对令牌将账户上传到远程实例，记下带 Chrome OAuth 材料的账户的续签材料
type remoteTarget struct {
	client   *http.Client
	origin   string
	token    string
	proxy    string
	renewals []remoteRenewal
}

// Save 上传认证状态与隔离登录指纹，DBSC 会话登记只留在持有设备绑定密钥的本机
func (target *remoteTarget) Save(
	ctx context.Context,
	accountConfig aistudio.AccountConfig,
	state aistudio.StorageState,
	fingerprintDirectory string,
	_ string,
) (string, error) {
	if extension, exists, err := state.AuthExtension(); err == nil && exists && extension.Bound != nil {
		extension.Bound = nil
		state.SetAuthExtension(extension)
	}
	input := api.AccountStateInput{
		Label: accountConfig.Label, Note: accountConfig.Note, Locale: accountConfig.Locale, Timezone: accountConfig.Timezone,
		AuthUser: accountConfig.AuthUser, StorageState: state,
	}
	if fingerprintDirectory != "" {
		data, err := os.ReadFile(filepath.Join(fingerprintDirectory, "camoufox-fingerprint.json"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("读取 Camoufox 指纹: %w", err)
		}
		input.Fingerprint = data
	}
	payload, err := json.Marshal(input)
	if err != nil {
		return "", fmt.Errorf("编码账户: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.origin+"/api/pairing/accounts", bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+target.token)
	request.Header.Set("Content-Type", "application/json")
	response, err := target.client.Do(request)
	if err != nil {
		return "", fmt.Errorf("连接远程实例: %w", err)
	}
	defer response.Body.Close()
	var result struct {
		api.PairingAccountResult
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	decodeErr := json.NewDecoder(response.Body).Decode(&result)
	if response.StatusCode != http.StatusCreated {
		if result.Error.Message != "" {
			return "", fmt.Errorf("远程实例导入失败: HTTP %d: %s", response.StatusCode, result.Error.Message)
		}
		return "", fmt.Errorf("远程实例导入失败: HTTP %d", response.StatusCode)
	}
	if decodeErr != nil {
		return "", fmt.Errorf("解析远程实例响应: %w", decodeErr)
	}
	if extension, exists, err := state.AuthExtension(); err == nil && exists && extension.OAuth != nil {
		target.renewals = append(target.renewals, remoteRenewal{
			Origin: target.origin, Account: result.Account.ID, Token: result.RenewalToken,
			Source: extension.Source, OAuth: *extension.OAuth, Proxy: target.proxy,
		})
	}
	return result.Account.Label, nil
}

// readPairingToken 从标准输入读取配对令牌，令牌不进入命令历史
func readPairingToken(input *bufio.Reader, output io.Writer) (string, error) {
	fmt.Fprint(output, "请粘贴远程实例账户页生成的配对令牌: ")
	line, err := input.ReadString('\n')
	if err != nil && err != io.EOF {
		return "", fmt.Errorf("读取配对令牌: %w", err)
	}
	token := strings.TrimSpace(line)
	if token == "" {
		return "", fmt.Errorf("配对令牌不能为空")
	}
	return token, nil
}

// remoteOrigin 校验远程实例地址只含协议、主机与反向代理的子目录，不以 / 结尾；HTTP 只用于本机与局域网 IP 地址
func remoteOrigin(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("--remote 必须是远程实例的 origin，例如 https://example.com")
	}
	ip := net.ParseIP(parsed.Hostname())
	local := strings.EqualFold(parsed.Hostname(), "localhost") || ip != nil && (ip.IsLoopback() || ip.IsPrivate())
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !local) {
		return "", fmt.Errorf("--remote 必须使用 HTTPS；只有本机与局域网地址可以使用 HTTP")
	}
	return parsed.Scheme + "://" + parsed.Host + strings.TrimRight(parsed.EscapedPath(), "/"), nil
}

var verifyAuthUser = chromeauth.VerifyAuthUser

func importStorageState(ctx context.Context, target accountTarget, options setupOptions) error {
	state, err := aistudio.LoadStorageState(options.storageState)
	if err != nil {
		return err
	}
	if _, err := aistudio.NewSigner().Authorization(state); err != nil {
		return fmt.Errorf("认证状态无法用于 AI Studio: %w", err)
	}
	if state.HasBoundSessionCookie() {
		state.MarkDeviceBound()
	}
	label := ""
	if extension, exists, err := state.AuthExtension(); err != nil {
		return err
	} else if exists && strings.TrimSpace(extension.Source.Email) != "" {
		label = strings.ToLower(strings.TrimSpace(extension.Source.Email))
	}
	if label == "" {
		verification, err := verifyAuthUser(ctx, &state, options.egress, options.authUser)
		if err != nil {
			return fmt.Errorf("识别 Cookie 登录的账户: %w", err)
		}
		label = strings.ToLower(strings.TrimSpace(verification.Email))
	}
	saved, err := target.Save(ctx, setupAccountConfig(label, options), state, "", options.poolProxy)
	if err != nil {
		return err
	}
	fmt.Fprintf(i18n.Stdout, "账户已保存: %s\n", saved)
	return nil
}

// importCookies 把 --cookie、--cookie-file 或 --cdp 浏览器中的 Cookie 导入为账户，未给 --email 时以 Cookie 登录的账户邮箱为账户
func importCookies(ctx context.Context, target accountTarget, options setupOptions) error {
	if options.cdp != "" {
		browser, err := chromeauth.ReadBrowserCookies(ctx, options.cdp)
		if err != nil {
			return err
		}
		options.cookies = browser.Cookies
	}
	state, err := aistudio.ParseCookieText(options.cookies)
	if err != nil {
		return err
	}
	if _, err := aistudio.NewSigner().Authorization(state); err != nil {
		return fmt.Errorf("认证状态无法用于 AI Studio: %w", err)
	}
	if state.HasBoundSessionCookie() {
		state.MarkDeviceBound()
	}
	email := ""
	if len(options.emails) == 1 {
		email = options.emails[0]
	}
	if email == "" || options.authUserSet {
		verification, err := verifyAuthUser(ctx, &state, options.egress, options.authUser)
		if err != nil {
			return fmt.Errorf("识别 Cookie 登录的账户: %w", err)
		}
		if email != "" && !strings.EqualFold(email, verification.Email) {
			return fmt.Errorf("Cookie 中 u/%d 登录的账户是 %s，与 --email %s 不同", options.authUser, verification.Email, email)
		}
		email = strings.ToLower(verification.Email)
	}
	if err := checkAccess(ctx, email, &state, options.egress, options.authUser); err != nil {
		return err
	}
	saved, err := target.Save(ctx, setupAccountConfig(email, options), state, "", options.poolProxy)
	if err != nil {
		return err
	}
	fmt.Fprintf(i18n.Stdout, "账户已保存: %s\n", saved)
	return nil
}

func importIsolatedLogin(
	ctx context.Context,
	target accountTarget,
	options setupOptions,
	driver aistudio.IsolatedLoginDriver,
) error {
	loginDirectory, err := os.MkdirTemp("", "aistudio2api-login-*")
	if err != nil {
		return fmt.Errorf("创建隔离登录目录: %w", err)
	}
	defer os.RemoveAll(loginDirectory)
	locale, timezone := exitEnvironment(ctx, options)
	result, err := driver.Login(ctx, aistudio.IsolatedLoginRequest{
		Directory: loginDirectory, Proxy: options.egress,
		Locale: locale, Timezone: timezone,
	})
	if err != nil {
		return err
	}
	if _, err := aistudio.NewSigner().Authorization(result.StorageState); err != nil {
		return fmt.Errorf("认证状态无法用于 AI Studio: %w", err)
	}
	saved, err := target.Save(ctx, setupAccountConfig(result.Email, options), result.StorageState, loginDirectory, options.poolProxy)
	if err != nil {
		return err
	}
	fmt.Fprintf(i18n.Stdout, "账户已保存: %s\n", saved)
	if result.DriveError != "" {
		fmt.Fprintf(i18n.Stdout, "Drive 授权失败: %s\n", result.DriveError)
	}
	if result.CloseError != "" {
		fmt.Fprintf(i18n.Stdout, "关闭 Camoufox 失败: %s\n", result.CloseError)
	}
	return nil
}

func importChromeAccounts(ctx context.Context, cfg config.Config, target accountTarget, options setupOptions, input io.Reader, output io.Writer) error {
	root := options.chromeRoot
	if root == "" {
		var err error
		root, err = chromeauth.DefaultChromeRoot()
		if err != nil {
			return err
		}
	}
	session, err := chromeauth.OpenSession(root)
	if err != nil {
		return err
	}
	var accountIDs []string
	if len(options.profiles) == 0 && len(options.emails) == 0 {
		accountIDs, err = promptChromeAccounts(session.Accounts(), input, output)
		if err != nil {
			return err
		}
	}
	selected, err := session.SelectAccounts(chromeauth.ImportOptions{
		ChromeRoot: root, Proxy: options.egress, Profiles: options.profiles, Emails: options.emails, AccountIDs: accountIDs,
	})
	if err != nil {
		return err
	}
	accounts := make([]setupOptions, len(selected))
	exits := make(map[string]importExit)
	for index := range selected {
		account := options.nextExit()
		accounts[index] = account
		if _, exists := exits[account.egress]; !exists {
			exits[account.egress] = importExit{
				environment: sync.OnceValues(func() (string, string) { return exitEnvironment(ctx, account) }),
				verifier:    chromeauth.NewLazyVerifier(ctx, account.egress),
			}
		}
	}
	var saving sync.Mutex
	var group sync.WaitGroup
	failures := make([]error, len(selected))
	jobs := make(chan int, len(selected))
	for index := range selected {
		jobs <- index
	}
	close(jobs)
	for range min(chromeauth.MaxImportConcurrency, len(selected)) {
		group.Go(func() {
			for index := range jobs {
				if ctx.Err() != nil {
					failures[index] = ctx.Err()
					return
				}
				failures[index] = importChromeAccount(ctx, cfg, target, accounts[index], session, selected[index], exits[accounts[index].egress], &saving, output)
			}
		})
	}
	group.Wait()
	return errors.Join(failures...)
}

// importExit 是经同一出口导入的 Chrome 账号共用的语言时区查询与公共头验证器
type importExit struct {
	environment func() (string, string)
	verifier    func() (*chromeauth.Verifier, error)
}

// importChromeAccount 复用会话与同一出口的 exit 导入、校验并保存单个 Chrome 账号，saving 串行化保存与输出
func importChromeAccount(ctx context.Context, cfg config.Config, target accountTarget, options setupOptions, session *chromeauth.Session, account chromeauth.Account, exit importExit, saving *sync.Mutex, output io.Writer) error {
	result, err := session.ImportAccount(ctx, options.egress, account)
	if err != nil {
		return fmt.Errorf("导入 %s: %w", account.Profile, err)
	}
	verifier, err := exit.verifier()
	if err != nil {
		return fmt.Errorf("验证 %s: %w", result.Email, err)
	}
	verifyContext, cancel := context.WithTimeout(ctx, cfg.RequestTimeout)
	verification, err := verifier.VerifyAndCheckAccess(verifyContext, &result.State, 0)
	cancel()
	if err != nil {
		if denial := aistudio.RestrictionDenial(err); denial != nil {
			return fmt.Errorf("%s 服务受限，未导入：%v", result.Email, denial)
		}
		return fmt.Errorf("验证 %s: %w", result.Email, err)
	}
	if options.remote == "" {
		options.locale, options.timezone = exit.environment()
	}
	saving.Lock()
	defer saving.Unlock()
	accountConfig := setupAccountConfig(result.Email, options)
	accountConfig.Note = aistudio.TruncateAccountNote(result.DisplayName)
	if _, err := target.Save(ctx, accountConfig, result.State, "", options.poolProxy); err != nil {
		return err
	}
	fmt.Fprintf(output, "已导入: %s (%s)，%d 个模型\n", result.Email, result.Profile, verification.ModelCount)
	return nil
}

func promptChromeAccounts(accounts []chromeauth.Account, input io.Reader, output io.Writer) ([]string, error) {
	available := make([]chromeauth.Account, 0, len(accounts))
	table := tabwriter.NewWriter(output, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, i18n.Translate(i18n.Console, "编号\t状态\tProfile\t显示名\t邮箱"))
	for _, account := range accounts {
		index := "-"
		status := i18n.Translate(i18n.Console, "不可导入")
		if account.Importable {
			available = append(available, account)
			index = strconv.Itoa(len(available))
			status = i18n.Translate(i18n.Console, "可导入")
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", index, status, account.Profile, account.DisplayName, account.Email)
	}
	if err := table.Flush(); err != nil {
		return nil, fmt.Errorf("输出 Chrome 账号列表: %w", err)
	}
	if len(available) == 0 {
		return nil, fmt.Errorf("本机 Chrome 没有可导入账号")
	}
	fmt.Fprint(output, "请输入逗号分隔的编号: ")
	line, err := bufio.NewReader(input).ReadString('\n')
	if err != nil && err != io.EOF {
		return nil, fmt.Errorf("读取账号选择: %w", err)
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return nil, fmt.Errorf("未选择账号")
	}
	selected := make([]string, 0)
	seen := make(map[int]struct{})
	for _, raw := range strings.Split(line, ",") {
		index, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || index < 1 || index > len(available) {
			return nil, fmt.Errorf("账号编号 %q 无效", strings.TrimSpace(raw))
		}
		if _, exists := seen[index]; exists {
			continue
		}
		seen[index] = struct{}{}
		selected = append(selected, available[index-1].ID)
	}
	return selected, nil
}

func parseSetupFlags(args []string, cfg config.Config) (setupOptions, error) {
	flags := flag.NewFlagSet("aistudio2api setup", flag.ContinueOnError)
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Chrome 导入: aistudio2api setup")
		fmt.Fprintln(flags.Output(), "文件导入: aistudio2api setup --storage-state <file>")
		fmt.Fprintln(flags.Output(), "Cookie 导入: aistudio2api setup --cookie <Cookie 请求头>、--cookie-file <file> 或 --cdp <调试地址>")
		fmt.Fprintln(flags.Output(), "隔离登录: aistudio2api setup --login")
		fmt.Fprintln(flags.Output(), "导入远程实例: 以上命令加 --remote <origin>")
		fmt.Fprintln(flags.Output(), "恢复远程续签: aistudio2api setup --remote <origin> --renew")
		flags.PrintDefaults()
	}
	var profiles setupStrings
	var emails setupStrings
	flags.Var(&profiles, "profile", "要导入的 Chrome Profile，可重复")
	flags.Var(&emails, "email", "要导入的 Google 邮箱，可重复；Cookie 导入时指定账户邮箱，省略时按 Cookie 识别")
	storageState := flags.String("storage-state", "", "Playwright storage state 文件")
	cookieHeader := flags.String("cookie", "", "一行 Cookie 请求头")
	cookieFile := flags.String("cookie-file", "", "浏览器导出的 Cookie JSON 或 Netscape cookies.txt 文件")
	cdp := flags.String("cdp", "", "支持远程调试的 Chromium 或 Firefox 浏览器调试地址，读取其中的 Cookie")
	login := flags.Bool("login", false, "使用隔离 Camoufox 登录")
	chromeRoot := flags.String("chrome-root", "", "Chrome User Data 目录")
	proxy := flags.String("proxy", "", "账户固定 HTTP、HTTPS 或 SOCKS5 代理")
	locale := flags.String("locale", "", "账户语言，省略时按出口位置")
	timezone := flags.String("timezone", "", "账户时区，省略时按出口位置")
	authUser := flags.Int("authuser", 0, "Google 多账号会话序号 (0..9，对应 /u/0、/u/1...)")
	remote := flags.String("remote", "", "远程实例 origin，账户上传到该实例")
	token := flags.String("token", "", "远程实例账户页生成的配对令牌，省略时从标准输入读取")
	renew := flags.Bool("renew", false, "在前台为本机上传到 --remote 实例的 Chrome 导入账户按时续签，用于重启电脑后恢复续签")
	flags.SetOutput(i18n.Stderr)
	flags.VisitAll(func(item *flag.Flag) { item.Usage = i18n.Translate(i18n.Console, item.Usage) })
	if err := flags.Parse(args); err != nil {
		return setupOptions{}, err
	}
	if flags.NArg() != 0 {
		return setupOptions{}, fmt.Errorf("未知参数 %q", flags.Arg(0))
	}
	if *authUser < 0 || *authUser > 9 {
		return setupOptions{}, fmt.Errorf("--authuser 必须在 0..9 之间")
	}
	options := setupOptions{
		storageState: strings.TrimSpace(*storageState), login: *login,
		chromeRoot: strings.TrimSpace(*chromeRoot), profiles: profiles, emails: emails,
		proxy:  strings.TrimSpace(*proxy),
		locale: strings.TrimSpace(*locale), timezone: aistudio.NormalizeTimezone(*timezone),
		authUser: *authUser,
		token:    strings.TrimSpace(*token),
		renew:    *renew,
	}
	if strings.TrimSpace(*timezone) != "" {
		if options.timezone == "" || strings.EqualFold(options.timezone, "local") {
			return setupOptions{}, fmt.Errorf("账户 timezone 无效: %q", *timezone)
		}
		if _, err := time.LoadLocation(options.timezone); err != nil {
			return setupOptions{}, fmt.Errorf("账户 timezone 无效: %q", *timezone)
		}
	}
	options.egress = options.proxy
	if proxies := config.ProxyList(cfg.Proxy); options.egress == "" && len(proxies) > 0 {
		options.egress = proxies[0]
	}
	if strings.TrimSpace(*remote) != "" {
		origin, err := remoteOrigin(*remote)
		if err != nil {
			return setupOptions{}, err
		}
		options.remote = origin
	} else if options.token != "" {
		return setupOptions{}, fmt.Errorf("--token 需要与 --remote 同时使用")
	}
	options.cookies = strings.TrimSpace(*cookieHeader)
	if path := strings.TrimSpace(*cookieFile); path != "" {
		if options.cookies != "" {
			return setupOptions{}, fmt.Errorf("--cookie 与 --cookie-file 只能选一个")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return setupOptions{}, fmt.Errorf("读取 Cookie 文件: %w", err)
		}
		if options.cookies = strings.TrimSpace(string(data)); options.cookies == "" {
			return setupOptions{}, fmt.Errorf("Cookie 文件为空")
		}
	}
	options.cdp = strings.TrimSpace(*cdp)
	if options.cdp != "" && options.cookies != "" {
		return setupOptions{}, fmt.Errorf("--cdp 不能与 --cookie、--cookie-file 同时使用")
	}
	if options.cookies != "" || options.cdp != "" {
		if options.storageState != "" || options.login || options.chromeRoot != "" || len(options.profiles) != 0 {
			return setupOptions{}, fmt.Errorf("--cookie、--cookie-file、--cdp 不能与 --storage-state、--login 或 Chrome 导入参数同时使用")
		}
		if len(options.emails) > 1 {
			return setupOptions{}, fmt.Errorf("Cookie 导入最多用 --email 指定一个账户邮箱")
		}
	}
	flags.Visit(func(value *flag.Flag) {
		if value.Name == "authuser" {
			options.authUserSet = true
		}
	})
	if options.authUserSet && options.cookies == "" && options.cdp == "" {
		return setupOptions{}, fmt.Errorf("--authuser 只能与 --cookie、--cookie-file 或 --cdp 同时使用")
	}
	chromeSelection := options.cookies == "" && options.cdp == "" && (options.chromeRoot != "" || len(options.profiles) != 0 || len(options.emails) != 0)
	if options.storageState != "" && (options.login || chromeSelection) {
		return setupOptions{}, fmt.Errorf("--storage-state 不能与 Chrome 导入或 --login 同时使用")
	}
	if options.login && chromeSelection {
		return setupOptions{}, fmt.Errorf("--login 不能与 Chrome 导入参数同时使用")
	}
	if options.renew && (options.remote == "" || options.token != "" || options.storageState != "" || options.cookies != "" || options.cdp != "" || options.login || chromeSelection) {
		return setupOptions{}, fmt.Errorf("--renew 只与 --remote 一起使用，不带 --token 与导入参数")
	}
	if err := config.ValidateProxy(options.proxy); err != nil {
		return setupOptions{}, err
	}
	return options, nil
}

// applySystemProxy 在 --proxy 与 PROXY 都未设置时以系统代理为本次 setup 的出口，不写入账户配置
func (options *setupOptions) applySystemProxy(systemProxy func() string) {
	if options.egress == "" {
		options.egress = systemProxy()
	}
}

// exitPool 返回为本机导入的账户分配出口的代理池：检测各代理，绑定数取自 store 中已有账户保存的绑定，已有账户只读；指定了 --proxy 或 PROXY 不足两个代理时为 nil
func exitPool(ctx context.Context, store *aistudio.AccountStore, accountProxy string, proxies []string) (*aistudio.ProxyPool, error) {
	if accountProxy != "" || len(proxies) < 2 {
		return nil, nil
	}
	accounts, err := store.Load()
	if err != nil {
		return nil, err
	}
	for _, account := range accounts {
		account.SetPoolProxy(account.SavedPoolProxy())
	}
	pool := aistudio.NewProxyPool(aistudio.NewAccountPool(accounts, 1), proxies)
	return pool, pool.Check(ctx, egress.Check)
}

// nextExit 返回导入下一个账户所用的选项，有代理池时以绑定账户最少的可用代理为出口与账户绑定的代理
func (options setupOptions) nextExit() setupOptions {
	if proxy, _ := options.proxies.Reserve(); proxy != "" {
		options.egress, options.poolProxy = proxy, proxy
	}
	return options
}

// exitEnvironment 返回账户语言与时区：未用 --locale、--timezone 指定的项按 options.egress 的地理位置填写，查询出口失败时取本机的语言与时区并写入 WARN 日志
func exitEnvironment(ctx context.Context, options setupOptions) (string, string) {
	exit, err := egress.Environment(ctx, options.egress, options.locale, options.timezone)
	if err != nil {
		slog.Warn("查询出口位置失败，账户语言与时区使用本机设置", "locale", exit.Locale, "timezone", exit.Timezone, "error", err)
	} else if exit.IP != "" {
		fmt.Fprintf(i18n.Stdout, "按出口 %s（%s）设置账户语言 %s、时区 %s\n", exit.IP, exit.Country, exit.Locale, exit.Timezone)
	}
	return exit.Locale, exit.Timezone
}

func setupAccountConfig(label string, options setupOptions) aistudio.AccountConfig {
	accountConfig := aistudio.DefaultAccountConfig(label)
	accountConfig.Proxy = options.proxy
	accountConfig.Locale = options.locale
	accountConfig.Timezone = options.timezone
	accountConfig.AuthUser = options.authUser
	return accountConfig
}

func defaultSetupLoginDriver(ctx context.Context, egress string) (aistudio.IsolatedLoginDriver, error) {
	camoufoxPath, err := camoufoxnative.FindExecutable(ctx, egress)
	if err != nil {
		return nil, err
	}
	return aistudio.NewNativeLoginDriver(camoufoxPath)
}

func validateSetupRoot(root string) error {
	if strings.Contains(root, ",") {
		return fmt.Errorf("setup 需要 AISTUDIO_AUTH_STATES 指向单个账户目录")
	}
	info, err := os.Stat(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取账户目录: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("setup 需要 AISTUDIO_AUTH_STATES 指向账户目录")
	}
	return nil
}

func checkAccess(ctx context.Context, email string, state *aistudio.StorageState, egress string, authUser int) error {
	_, err := chromeauth.CheckAccess(ctx, state, egress, authUser)
	if denial := aistudio.RestrictionDenial(err); denial != nil {
		return fmt.Errorf("%s 服务受限，未导入：%v", email, denial)
	}
	return err
}
