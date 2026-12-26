package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 后台会话续期（session keeper）：定期使用已保存的 storage state 无头打开 AI Studio，
// 触发 Google Cookie 轮换并写回最新状态；对处于 auth_required 的账户优先尝试恢复，
// 若浏览器会话仍然有效且 Drive 令牌可用则自动回到 ready。
// 若 Google 要求重新登录（密码/2FA），仅标记 needs_login，不自动填写任何表单。
const (
	sessionKeeperFirstDelay     = 90 * time.Second
	sessionKeeperPoll           = 2 * time.Minute
	sessionKeeperDefaultEvery   = 6 * time.Hour
	sessionKeeperAttemptTimeout = 3 * time.Minute
	sessionKeeperAcquireTimeout = 20 * time.Second
	sessionKeeperBaseBackoff    = 10 * time.Minute
	sessionKeeperMaxBackoff     = 2 * time.Hour
	sessionKeeperLoginBackoff   = 6 * time.Hour
	sessionKeeperHelperCommand  = `aistudio2api setup --login`

	// needs* 是需要人工处理的原因
	needsActionLogin = "login"
	needsActionDrive = "drive_consent"
)

type sessionKeeperAccount struct {
	lastAttempt time.Time
	lastSuccess time.Time
	lastResult  string
	failures    int
	nextAt      time.Time
	needs       string
}

type sessionKeeper struct {
	admin     *runtimeAdmin
	refresher aistudio.SessionRefresher
	// driveCheck 在恢复 ready 前确认账户能取得 Drive 令牌（生成图片/视频后的下载依赖它）
	driveCheck func(context.Context, *aistudio.AccountLease) error
	interval   time.Duration
	enabled    bool
	// attemptTimeout 是单次续期（含无头登录与页面载入）的期限，随 REQUEST_TIMEOUT 放宽
	attemptTimeout time.Duration

	mu       sync.Mutex
	accounts map[string]*sessionKeeperAccount
	lastPass time.Time
	running  string
}

// sessionKeeperAttemptLimit 返回单次续期的期限：默认 3 分钟，REQUEST_TIMEOUT 更长时随它放宽，
// 但不超过 8 分钟，避免一次续期长期占用账户租约
func sessionKeeperAttemptLimit(configured time.Duration) time.Duration {
	const upper = 8 * time.Minute
	if configured <= 0 {
		return sessionKeeperAttemptTimeout
	}
	return min(max(configured, sessionKeeperAttemptTimeout), upper)
}

func sessionKeeperInterval() time.Duration {
	value := strings.TrimSpace(os.Getenv("SESSION_REFRESH_INTERVAL"))
	if value == "" {
		return sessionKeeperDefaultEvery
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval < 10*time.Minute {
		return sessionKeeperDefaultEvery
	}
	return interval
}

func sessionKeeperEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SESSION_REFRESH"))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// startSessionKeeper 启动后台会话续期；SESSION_REFRESH=0 关闭，SESSION_REFRESH_INTERVAL 调整周期
func (admin *runtimeAdmin) startSessionKeeper(driveCheck func(context.Context, *aistudio.AccountLease) error) {
	refresher, _ := admin.login.(aistudio.SessionRefresher)
	keeper := &sessionKeeper{
		admin: admin, refresher: refresher, driveCheck: driveCheck, interval: sessionKeeperInterval(),
		enabled:        sessionKeeperEnabled() && refresher != nil,
		attemptTimeout: sessionKeeperAttemptLimit(admin.config.RequestTimeout),
		accounts:       make(map[string]*sessionKeeperAccount),
	}
	admin.keeper = keeper
	if !keeper.enabled {
		return
	}
	admin.requests.log("session-keeper", "INFO", fmt.Sprintf("会话续期已启用 | 周期=%s", keeper.interval))
	go func() {
		timer := time.NewTimer(sessionKeeperFirstDelay)
		defer timer.Stop()
		for {
			select {
			case <-admin.lifecycle.Done():
				return
			case <-timer.C:
			}
			keeper.pass(admin.lifecycle)
			timer.Reset(sessionKeeperPoll)
		}
	}()
}

// pass 每轮最多续期一个账户，避免同时占用多个账户
func (keeper *sessionKeeper) pass(ctx context.Context) {
	keeper.mu.Lock()
	keeper.lastPass = time.Now()
	keeper.mu.Unlock()
	if keeper.admin.service.State() != "RUNNING" {
		return
	}
	accountID, recovering := keeper.next(time.Now())
	if accountID == "" {
		return
	}
	keeper.refreshAccount(ctx, accountID, recovering)
}

// next 选择到期的账户：auth_required 优先，其次最久未续期的空闲账户
func (keeper *sessionKeeper) next(now time.Time) (string, bool) {
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	type candidate struct {
		id         string
		recovering bool
		since      time.Time
	}
	candidates := make([]candidate, 0)
	for _, status := range keeper.admin.pool.Status() {
		state := keeper.accounts[status.ID]
		if state == nil {
			state = &sessionKeeperAccount{}
			keeper.accounts[status.ID] = state
		}
		if !status.Enabled || now.Before(state.nextAt) {
			continue
		}
		switch status.State {
		case aistudio.AccountAuthRequired:
			candidates = append(candidates, candidate{id: status.ID, recovering: true, since: state.lastAttempt})
		case aistudio.AccountReady, aistudio.AccountCooldown:
			if now.Sub(state.lastSuccess) >= keeper.interval {
				candidates = append(candidates, candidate{id: status.ID, since: state.lastSuccess})
			}
		}
	}
	if len(candidates) == 0 {
		return "", false
	}
	sort.SliceStable(candidates, func(left, right int) bool {
		if candidates[left].recovering != candidates[right].recovering {
			return candidates[left].recovering
		}
		return candidates[left].since.Before(candidates[right].since)
	})
	return candidates[0].id, candidates[0].recovering
}

// refreshAccount 无头续期一个账户的 Cookie，成功后写回 storage state 并恢复 ready
func (keeper *sessionKeeper) refreshAccount(parent context.Context, accountID string, recovering bool) {
	admin := keeper.admin
	startedAt := time.Now()
	keeper.mu.Lock()
	keeper.running = accountID
	keeper.mu.Unlock()
	defer func() {
		keeper.mu.Lock()
		keeper.running = ""
		keeper.mu.Unlock()
	}()
	acquireCtx, cancelAcquire := context.WithTimeout(parent, sessionKeeperAcquireTimeout)
	lease, err := admin.pool.AcquireAccount(acquireCtx, accountID)
	cancelAcquire()
	if err != nil {
		// 账户正在生成：下一轮再试，不算失败
		admin.requests.log(accountID, "INFO", "会话续期跳过 | 账户占用中")
		return
	}
	account := lease.Account()
	label := account.Config.Label
	mode := "计划续期"
	if recovering {
		mode = "恢复 auth_required"
	}
	admin.requests.log(label, "INFO", fmt.Sprintf("会话续期开始 | %s | 无头 Camoufox", mode))
	ctx, cancel := context.WithTimeout(parent, keeper.attemptTimeout)
	defer cancel()
	result, err := keeper.refresher.RefreshSession(ctx, admin.loginRequest(account, account.Directory), account.StorageState)
	if err != nil {
		keeper.recordFailure(accountID, err.Error(), "")
		admin.requests.log(label, "ERROR", fmt.Sprintf(
			"会话续期失败 | 耗时=%s | 错误=%s", time.Since(startedAt).Round(time.Second), strings.TrimSpace(err.Error()),
		))
		if releaseErr := lease.Release(); releaseErr != nil {
			admin.requests.log(label, "ERROR", "释放账户租约失败: "+releaseErr.Error())
		}
		return
	}
	if !result.Authenticated {
		reason := strings.TrimSpace(result.Reason)
		if reason == "" {
			reason = "AI Studio 登录已失效"
		}
		keeper.recordFailure(accountID, "needs_login: "+reason, needsActionLogin)
		markErr := admin.service.changeModels(func() error {
			return admin.pool.MarkAuthRequired(account.ID, reason+" | 需要人工登录: "+strings.Replace(sessionKeeperHelperCommand, "<email>", account.ID, 1))
		})
		admin.service.publishModelAccess()
		admin.requests.log(label, "WARN", fmt.Sprintf(
			"会话续期: Google 要求重新登录 | 运行 %s", strings.Replace(sessionKeeperHelperCommand, "<email>", account.ID, 1),
		))
		if err := errors.Join(markErr, lease.Release()); err != nil {
			admin.requests.log(label, "ERROR", "标记 auth_required 失败: "+err.Error())
		}
		return
	}
	err = lease.RefreshStorageState(lease.AuthGeneration(), func(state *aistudio.StorageState) error {
		extension, exists, extErr := state.AuthExtension()
		if extErr != nil {
			return extErr
		}
		state.Cookies = result.StorageState.Cookies
		if len(result.StorageState.Origins) > 0 {
			state.Origins = result.StorageState.Origins
		}
		if exists {
			state.SetAuthExtension(extension)
		}
		return nil
	}, func() error {
		if recovering {
			if resetErr := admin.workers.Reset(account.ID); resetErr != nil {
				return fmt.Errorf("重置账户 %s runtime: %w", account.ID, resetErr)
			}
		}
		return nil
	})
	// 计划续期也检查：重启后账户默认 ready，缺少 Drive 授权的账户应在被调度前排除
	if err == nil && keeper.driveCheck != nil {
		if driveErr := keeper.driveCheck(ctx, lease); driveErr != nil {
			keeper.blockRecovery(account, lease, driveErr)
			return
		}
	}
	if err == nil && recovering {
		err = admin.service.changeModels(func() error { return admin.pool.MarkReady(account.ID) })
	}
	err = errors.Join(err, lease.Release())
	if err != nil {
		keeper.recordFailure(accountID, err.Error(), "")
		admin.requests.log(label, "ERROR", fmt.Sprintf(
			"会话续期保存失败 | 耗时=%s | 错误=%s", time.Since(startedAt).Round(time.Second), err.Error(),
		))
		return
	}
	if recovering {
		admin.service.publishModelAccess()
	}
	keeper.recordSuccess(accountID)
	admin.requests.log(label, "INFO", fmt.Sprintf(
		"会话续期完成 | %s | Cookie=%d | 耗时=%s",
		mode, len(result.StorageState.Cookies), time.Since(startedAt).Round(time.Second),
	))
}

// blockRecovery 会话已续期，但 Drive 令牌不可用：账户保持 auth_required，避免生成后下载失败的循环
func (keeper *sessionKeeper) blockRecovery(account *aistudio.Account, lease *aistudio.AccountLease, driveErr error) {
	admin := keeper.admin
	message := strings.TrimSpace(driveErr.Error())
	needs := ""
	reason := "会话已续期，但 GenerateAccessToken 失败: " + message
	if strings.Contains(message, "unauthorized_client") {
		needs = needsActionDrive
		reason = "Google Drive 未授权 AI Studio (OAuth unauthorized_client) | 需要人工: 用该账户打开 aistudio.google.com 并允许访问 Google Drive"
	}
	keeper.recordFailure(account.ID, reason, needs)
	markErr := admin.service.changeModels(func() error { return admin.pool.MarkAuthRequired(account.ID, reason) })
	admin.service.publishModelAccess()
	admin.requests.log(account.Config.Label, "WARN", "会话续期: 保持 auth_required | "+reason)
	if err := errors.Join(markErr, lease.Release()); err != nil {
		admin.requests.log(account.Config.Label, "ERROR", "标记 auth_required 失败: "+err.Error())
	}
}

func (keeper *sessionKeeper) recordSuccess(accountID string) {
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	state := keeper.accounts[accountID]
	if state == nil {
		state = &sessionKeeperAccount{}
		keeper.accounts[accountID] = state
	}
	now := time.Now()
	*state = sessionKeeperAccount{lastAttempt: now, lastSuccess: now, lastResult: "ok"}
}

func (keeper *sessionKeeper) recordFailure(accountID string, message string, needs string) {
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	state := keeper.accounts[accountID]
	if state == nil {
		state = &sessionKeeperAccount{}
		keeper.accounts[accountID] = state
	}
	now := time.Now()
	state.lastAttempt = now
	state.lastResult = message
	state.failures++
	state.needs = needs
	delay := sessionKeeperBaseBackoff << (state.failures - 1)
	if delay > sessionKeeperMaxBackoff || delay <= 0 {
		delay = sessionKeeperMaxBackoff
	}
	if needs != "" {
		delay = sessionKeeperLoginBackoff
	}
	state.nextAt = now.Add(delay)
}

// status 返回 /api/status 的会话续期摘要
func (keeper *sessionKeeper) status() *api.SessionKeeperStatus {
	if keeper == nil {
		return nil
	}
	keeper.mu.Lock()
	defer keeper.mu.Unlock()
	out := &api.SessionKeeperStatus{Enabled: keeper.enabled, Interval: keeper.interval.String(), Running: keeper.running}
	if !keeper.lastPass.IsZero() {
		lastPass := keeper.lastPass
		out.LastPass = &lastPass
	}
	ok, pending := 0, 0
	needsLogin := make([]string, 0)
	needsDrive := make([]string, 0)
	failing := make([]string, 0)
	ids := make([]string, 0, len(keeper.accounts))
	for id := range keeper.accounts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		state := keeper.accounts[id]
		item := api.SessionKeeperAccount{ID: id, LastResult: state.lastResult, Failures: state.failures, NeedsAction: state.needs}
		if !state.lastSuccess.IsZero() {
			value := state.lastSuccess
			item.LastRefresh = &value
		}
		if !state.nextAt.IsZero() {
			value := state.nextAt
			item.NextAttempt = &value
		} else if !state.lastSuccess.IsZero() {
			value := state.lastSuccess.Add(keeper.interval)
			item.NextAttempt = &value
		}
		out.Accounts = append(out.Accounts, item)
		switch {
		case state.needs == needsActionLogin:
			needsLogin = append(needsLogin, id)
		case state.needs == needsActionDrive:
			needsDrive = append(needsDrive, id)
		case state.lastResult == "ok":
			ok++
		case state.lastResult == "":
			pending++
		default:
			failing = append(failing, id)
		}
	}
	if !keeper.enabled {
		out.Summary = "session-keeper: off"
		return out
	}
	parts := []string{fmt.Sprintf("session-keeper: refreshed %d/%d", ok, len(ids))}
	if pending > 0 {
		parts = append(parts, fmt.Sprintf("pending %d", pending))
	}
	if keeper.running != "" {
		parts = append(parts, "now "+keeper.running)
	}
	if len(failing) > 0 {
		parts = append(parts, "retrying "+strings.Join(failing, ","))
	}
	if len(needsLogin) > 0 {
		parts = append(parts, "needs_login "+strings.Join(needsLogin, ",")+" (run "+sessionKeeperHelperCommand+")")
	}
	if len(needsDrive) > 0 {
		parts = append(parts, "needs_drive_consent "+strings.Join(needsDrive, ",")+" (allow Google Drive in AI Studio)")
	}
	out.Summary = strings.Join(parts, " | ")
	return out
}
