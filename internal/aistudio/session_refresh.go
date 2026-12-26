package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// SessionRefresh 是无头会话续期的结果；Authenticated=false 表示 Google 要求人工登录
type SessionRefresh struct {
	Authenticated bool
	Reason        string
	StorageState  StorageState
	RefreshedAt   time.Time
}

// SessionRefresher 定义按已保存 Cookie 续期浏览器会话的能力
type SessionRefresher interface {
	RefreshSession(context.Context, IsolatedLoginRequest, StorageState) (SessionRefresh, error)
}

var _ SessionRefresher = (*NativeLoginDriver)(nil)

// sessionRefreshSettle 留给页面完成 Cookie 轮换请求的时间
const sessionRefreshSettle = 8 * time.Second

// RefreshSession 无头打开 AI Studio 续期 Cookie；保留原 storage state 的扩展字段（来源、OAuth 材料）
func (driver *NativeLoginDriver) RefreshSession(
	ctx context.Context,
	request IsolatedLoginRequest,
	state StorageState,
) (SessionRefresh, error) {
	if driver == nil {
		return SessionRefresh{}, errors.New("纯 Go Camoufox 登录驱动未初始化")
	}
	if err := state.Validate(); err != nil {
		return SessionRefresh{}, err
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return SessionRefresh{}, fmt.Errorf("编码会话续期状态: %w", err)
	}
	result, err := camoufoxnative.Refresh(ctx, driver.browserOptions(request), encoded, sessionRefreshSettle)
	if err != nil {
		return SessionRefresh{}, err
	}
	refresh := SessionRefresh{Authenticated: result.Authenticated, Reason: result.Reason, RefreshedAt: result.RefreshedAt}
	if !result.Authenticated {
		return refresh, nil
	}
	var refreshed StorageState
	if err := json.Unmarshal(result.StorageStateJSON, &refreshed); err != nil {
		return SessionRefresh{}, fmt.Errorf("解析续期 storage state: %w", err)
	}
	if err := refreshed.Validate(); err != nil {
		return SessionRefresh{}, err
	}
	extension, exists, err := state.AuthExtension()
	if err != nil {
		return SessionRefresh{}, err
	}
	if exists {
		refreshed.SetAuthExtension(extension)
	}
	refresh.StorageState = refreshed
	return refresh, nil
}
