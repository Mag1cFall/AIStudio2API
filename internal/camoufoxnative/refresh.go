package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// rotateCookiesExpression 在已登录页面内调用 Google 自身的 Cookie 轮换端点
// 浏览器按常规页面行为接收新的 __Secure-*PSIDTS；no-cors 下响应不可读，只关心 Set-Cookie
const rotateCookiesExpression = `fetch('https://accounts.google.com/RotateCookies', {
  method: 'POST', mode: 'no-cors', credentials: 'include',
  body: '[000,"-0000000000000000000"]'
}).then(() => 'ok', error => String(error))`

// RefreshResult 返回无头会话续期后的 storage state
type RefreshResult struct {
	Authenticated    bool
	Reason           string
	PageURL          string
	StorageStateJSON []byte
	RotateResult     string
	RefreshedAt      time.Time
}

// Refresh 使用已保存的 storage state 无头打开 AI Studio，轮换会话 Cookie 并导出新状态
// 页面落到 Google 登录入口时返回 Authenticated=false，不尝试任何表单输入
func Refresh(ctx context.Context, options LoginOptions, storageStateJSON []byte, settle time.Duration) (result RefreshResult, err error) {
	options.Headless = true
	options, err = validateLoginOptions(options)
	if err != nil {
		return RefreshResult{}, err
	}
	var state storageState
	if err := json.Unmarshal(storageStateJSON, &state); err != nil {
		return RefreshResult{}, fmt.Errorf("解析 storage state: %w", err)
	}
	if len(state.Cookies) == 0 {
		return RefreshResult{}, errors.New("storage state 没有 Cookie")
	}
	refreshCtx, cancel := context.WithTimeout(ctx, options.Timeout)
	defer cancel()
	session, err := startLoginSession(refreshCtx, options, state, "")
	if err != nil {
		return RefreshResult{}, err
	}
	defer func() {
		err = errors.Join(err, session.Close())
	}()
	pageURL, authenticated, reason, err := session.waitSessionPage(refreshCtx)
	if err != nil {
		return RefreshResult{}, err
	}
	result = RefreshResult{Authenticated: authenticated, Reason: reason, PageURL: pageURL, RefreshedAt: time.Now().UTC()}
	if !authenticated {
		return result, nil
	}
	rotate, rotateErr := session.client.evaluateString(refreshCtx, session.contextID, rotateCookiesExpression)
	if rotateErr != nil {
		rotate = rotateErr.Error()
	}
	result.RotateResult = rotate
	if err := waitContext(refreshCtx, settle); err != nil {
		return RefreshResult{}, err
	}
	origins := make(map[string]storageOrigin, len(state.Origins))
	for _, origin := range state.Origins {
		origins[origin.Origin] = origin
	}
	session.captureCurrentOrigin(refreshCtx, pageURL, origins)
	exported, err := session.exportStorageState(refreshCtx, origins)
	if err != nil {
		return RefreshResult{}, err
	}
	encoded, err := json.Marshal(exported)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("编码 storage state: %w", err)
	}
	result.StorageStateJSON = encoded
	result.RefreshedAt = time.Now().UTC()
	return result, nil
}

// waitSessionPage 等待已载入 storage state 的页面进入 AI Studio 或跳到 Google 登录页
func (session *loginSession) waitSessionPage(ctx context.Context) (string, bool, string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", false, "", err
		}
		pageURL, err := session.client.evaluateString(ctx, session.contextID, "location.href")
		if err != nil {
			if !retryablePageEvaluation(err) {
				return "", false, "", fmt.Errorf("读取隔离验证页面: %w", err)
			}
			if err := waitContext(ctx, 200*time.Millisecond); err != nil {
				return "", false, "", err
			}
			continue
		}
		if isGoogleLoginURL(pageURL) {
			return pageURL, false, "AI Studio 登录已失效", nil
		}
		ready, err := session.client.evaluateBool(ctx, session.contextID, promptReadyExpression)
		if err != nil && !retryablePageEvaluation(err) {
			return "", false, "", fmt.Errorf("检查隔离验证页面: %w", err)
		}
		if err == nil && ready && strings.HasPrefix(pageURL, aiStudioOrigin+"/") {
			return pageURL, true, "", nil
		}
		if err := waitContext(ctx, 200*time.Millisecond); err != nil {
			return "", false, "", err
		}
	}
}
