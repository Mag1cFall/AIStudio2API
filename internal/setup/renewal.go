package setup

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/chromeauth"
)

// renewalInterval 是为配对账户推送新会话的间隔，短于会话签发后约 2 小时的有效期
const renewalInterval = 100 * time.Minute

const renewalRetry = 5 * time.Minute

var errRenewalRevoked = errors.New("远程账户已删除或续签凭据失效")

var renewalsPath = filepath.Join("runtime", "remote-renewals.json")

// remoteRenewal 是本机为远程实例上一个配对账户签发新会话所需的材料
type remoteRenewal struct {
	Origin  string                       `json:"origin"`
	Account string                       `json:"account"`
	Token   string                       `json:"token"`
	Source  aistudio.AuthSource          `json:"source"`
	OAuth   aistudio.ChromeOAuthMaterial `json:"oauth"`
	Proxy   string                       `json:"proxy,omitempty"`
}

func readRenewals() ([]remoteRenewal, error) {
	data, err := os.ReadFile(renewalsPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取续签记录: %w", err)
	}
	var renewals []remoteRenewal
	if err := json.Unmarshal(data, &renewals); err != nil {
		return nil, fmt.Errorf("解析续签记录: %w", err)
	}
	return renewals, nil
}

func saveRenewals(added []remoteRenewal) error {
	renewals, err := readRenewals()
	if err != nil {
		return err
	}
	kept := make([]remoteRenewal, 0, len(renewals)+len(added))
	for _, renewal := range renewals {
		if !slices.ContainsFunc(added, func(item remoteRenewal) bool { return item.Origin == renewal.Origin && item.Account == renewal.Account }) {
			kept = append(kept, renewal)
		}
	}
	return writeRenewals(append(kept, added...))
}

func removeRenewal(removed remoteRenewal) error {
	renewals, err := readRenewals()
	if err != nil {
		return err
	}
	return writeRenewals(slices.DeleteFunc(renewals, func(item remoteRenewal) bool {
		return item.Origin == removed.Origin && item.Account == removed.Account && item.Token == removed.Token
	}))
}

func writeRenewals(renewals []remoteRenewal) error {
	data, err := json.MarshalIndent(renewals, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(renewalsPath), 0o755); err != nil {
		return fmt.Errorf("创建续签记录目录: %w", err)
	}
	if err := os.WriteFile(renewalsPath, data, 0o600); err != nil {
		return fmt.Errorf("保存续签记录: %w", err)
	}
	return nil
}

func originRenewals(origin string) ([]remoteRenewal, error) {
	renewals, err := readRenewals()
	if err != nil {
		return nil, err
	}
	var selected []remoteRenewal
	for _, renewal := range renewals {
		if renewal.Origin == origin {
			selected = append(selected, renewal)
		}
	}
	if len(selected) == 0 {
		return nil, fmt.Errorf("本机没有 %s 的续签记录，先用 setup --remote 上传 Chrome 导入的账户", origin)
	}
	return selected, nil
}

// renewalState 是一个配对账户的续签材料、下次续签时刻与本机签发后尚未推送成功的会话
type renewalState struct {
	renewal  remoteRenewal
	due      time.Time
	cookies  []aistudio.StateCookie
	mintedAt time.Time
}

// renewRemote 在前台并发为每个配对账户按时签发并推送新会话，直到 ctx 结束或无剩余账户
// 成功后距会话签发 renewalInterval 再次推送，失败后等待 renewalRetry 重试
// 遇到 errRenewalRevoked 时停止该账户并从本机续签记录中删除
func renewRemote(ctx context.Context, renewals []remoteRenewal, output io.Writer, push func(context.Context, *renewalState) error) error {
	fmt.Fprintln(output, "保持此窗口打开，本机按时为这些账户续签")
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// records 串行化各账户的输出与续签记录写入
	var records sync.Mutex
	var group sync.WaitGroup
	for _, renewal := range renewals {
		group.Go(func() {
			state := renewalState{renewal: renewal}
			for {
				err := push(ctx, &state)
				now := time.Now()
				records.Lock()
				switch {
				case ctx.Err() != nil:
					records.Unlock()
					return
				case errors.Is(err, errRenewalRevoked):
					fmt.Fprintf(output, "%s 账户 %s 停止续签: %v\n", now.Format(time.DateTime), state.renewal.Account, err)
					if err := removeRenewal(state.renewal); err != nil {
						cancel(err)
					}
					records.Unlock()
					return
				case err != nil:
					state.due = now.Add(renewalRetry)
					fmt.Fprintf(output, "%s 账户 %s 续签失败，5 分钟后重试: %v\n", now.Format(time.DateTime), state.renewal.Account, err)
				default:
					state.due = state.mintedAt.Add(renewalInterval)
					fmt.Fprintf(output, "%s 账户 %s 已续签，下次续签 %s\n", now.Format(time.DateTime), state.renewal.Account, state.due.Format(time.TimeOnly))
				}
				records.Unlock()
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Until(state.due)):
				}
			}
		})
	}
	group.Wait()
	if err := context.Cause(ctx); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// pushTo 返回 renewRemote 的推送函数，续签记录没有代理的账户经调用时的系统代理签发新会话
func pushTo(client *http.Client, systemProxy func() string) func(context.Context, *renewalState) error {
	return func(ctx context.Context, state *renewalState) error {
		return pushRenewal(ctx, client, state, cmp.Or(state.renewal.Proxy, systemProxy()))
	}
}

// pushRenewal 凭续签凭据把会话 Cookie 写入远程实例；state 中没有签发不到 renewalInterval、尚未推送成功的会话时先经 proxy 以本机 Chrome 来源与 OAuth 材料签发新会话
func pushRenewal(ctx context.Context, client *http.Client, state *renewalState, proxy string) error {
	renewal := state.renewal
	if state.cookies == nil || time.Since(state.mintedAt) >= renewalInterval {
		cookies, _, err := chromeauth.Refresh(ctx, renewal.Source, renewal.OAuth, proxy)
		if err != nil {
			return err
		}
		state.cookies, state.mintedAt = cookies, time.Now()
	}
	payload, err := json.Marshal(api.PairingRenewalInput{Cookies: state.cookies})
	if err != nil {
		return fmt.Errorf("编码 Cookie: %w", err)
	}
	address := renewal.Origin + "/api/pairing/accounts/" + url.PathEscape(renewal.Account) + "/cookies"
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, address, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+renewal.Token)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("连接远程实例: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusOK {
		state.cookies = nil
		return nil
	}
	var result struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	failure := fmt.Errorf("远程实例续签失败: HTTP %d", response.StatusCode)
	if json.NewDecoder(response.Body).Decode(&result) == nil && result.Error.Message != "" {
		failure = fmt.Errorf("远程实例续签失败: HTTP %d: %s", response.StatusCode, result.Error.Message)
	}
	if result.Error.Code == "pairing_renewal_invalid" || result.Error.Code == "account_not_found" {
		return fmt.Errorf("%w: %w", errRenewalRevoked, failure)
	}
	return failure
}
