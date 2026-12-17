package api

import (
	"context"
	"crypto/rand"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/chromeauth"
)

// AccountTask 是服务端异步运行的账户任务（登录、重新登录、验证、刷新或导入），管理页关闭后继续运行，结束后保留到手动关闭
type AccountTask struct {
	ID        string            `json:"id"`
	Kind      string            `json:"kind"`
	View      string            `json:"view,omitempty"`
	State     string            `json:"state"`
	Items     []AccountTaskItem `json:"items"`
	StartedAt time.Time         `json:"started_at"`
}

// AccountTaskItem 是任务中的单个账户条目
// Label 为账户标识或邮箱，新建登录完成前为空；Step 为处理中的当前步骤（TaskStep*）
type AccountTaskItem struct {
	Label string `json:"label"`
	State string `json:"state"`
	Step  string `json:"step,omitempty"`
	Code  string `json:"code,omitempty"`
	Error string `json:"error,omitempty"`
	// Note 是进行中的条目最近一次核对没有成功的原因，核对成功或条目结束时清空
	Note string `json:"note,omitempty"`
}

// 账户任务中一个账户的步骤：等待在浏览器中登录、读取浏览器里的登录状态、检查 AI Studio 访问、保存账户、核对验证状态、等待在验证页完成验证
const (
	TaskStepLogin     = "login"
	TaskStepReading   = "reading"
	TaskStepChecking  = "checking"
	TaskStepSaving    = "saving"
	TaskStepVerifying = "verifying"
	TaskStepVerify    = "verify"
)

type taskStepContextKey struct{}

type taskLabelContextKey struct{}

type taskLabelReportContextKey struct{}

type taskNoteContextKey struct{}

// TaskLabel 返回 ctx 所属账户任务当前处理的账户标签，未关联任务时返回空串
func TaskLabel(ctx context.Context) string {
	label, _ := ctx.Value(taskLabelContextKey{}).(string)
	return label
}

// ReportTaskStep 更新 ctx 所属账户任务中当前账户的步骤
func ReportTaskStep(ctx context.Context, step string) {
	if report, ok := ctx.Value(taskStepContextKey{}).(func(string)); ok {
		report(step)
	}
}

// ReportTaskNote 更新 ctx 所属账户任务中当前账户最近一次核对没有成功的原因，空串表示清除
func ReportTaskNote(ctx context.Context, note string) {
	if report, ok := ctx.Value(taskNoteContextKey{}).(func(string)); ok {
		report(note)
	}
}

// ReportTaskLabel 更新 ctx 所属账户任务中当前账户的标签
func ReportTaskLabel(ctx context.Context, label string) {
	if report, ok := ctx.Value(taskLabelReportContextKey{}).(func(string)); ok {
		report(label)
	}
}

type chromeImportRequest struct {
	Accounts []struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	} `json:"accounts"`
	Proxy    string `json:"proxy"`
	Locale   string `json:"locale"`
	Timezone string `json:"timezone"`
}

// cookieImportItem 表示单条 Cookie 导入项：Cookies 与 CDP 二选一，AuthUser 为浏览器多账号会话序号
type cookieImportItem struct {
	Email    string `json:"email"`
	Cookies  string `json:"cookies"`
	CDP      string `json:"cdp"`
	AuthUser int    `json:"auth_user"`
}

// cookieImportRequest 为批量 Cookie 导入请求，Locale 与 Timezone 为空时按出口位置补全
type cookieImportRequest struct {
	Items    []cookieImportItem `json:"items"`
	Proxy    string             `json:"proxy"`
	Locale   string             `json:"locale"`
	Timezone string             `json:"timezone"`
}

// accountTasks 管理进行中与待关闭的账户任务，并在变更时推送快照给管理事件流
// mu 保护 tasks、各条目的 task 状态与 subscribers 集合
type accountTasks struct {
	mu          sync.Mutex
	tasks       []*accountTaskEntry
	subscribers map[chan []AccountTask]struct{}
}

type accountTaskEntry struct {
	task   AccountTask
	cancel context.CancelFunc
}

// accountTaskUpdate 在持锁状态下更新任务进度并广播快照，任务已移除后忽略更新
type accountTaskUpdate func(func(*AccountTask))

func (task AccountTask) clone() AccountTask {
	task.Items = slices.Clone(task.Items)
	return task
}

// start 登记任务并在不随请求取消的 context 中运行 run，run 返回后有账户失败时任务为 failed，否则为 done
func (tasks *accountTasks) start(r *http.Request, task AccountTask, run func(context.Context, accountTaskUpdate)) AccountTask {
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	task.ID = rand.Text()
	task.State = "running"
	task.StartedAt = time.Now().UTC()
	entry := &accountTaskEntry{task: task.clone(), cancel: cancel}
	tasks.mu.Lock()
	tasks.tasks = append(tasks.tasks, entry)
	tasks.publishLocked()
	tasks.mu.Unlock()
	update := func(change func(*AccountTask)) {
		tasks.mu.Lock()
		defer tasks.mu.Unlock()
		if slices.Contains(tasks.tasks, entry) {
			change(&entry.task)
			tasks.publishLocked()
		}
	}
	go func() {
		defer cancel()
		run(ctx, update)
		update(func(task *AccountTask) {
			task.State = "done"
			if slices.ContainsFunc(task.Items, func(item AccountTaskItem) bool { return item.State == "failed" }) {
				task.State = "failed"
			}
		})
	}()
	return task
}

func (tasks *accountTasks) list() []AccountTask {
	tasks.mu.Lock()
	defer tasks.mu.Unlock()
	return tasks.snapshotLocked()
}

// remove 取消进行中的任务或关闭已结束的任务，任务不存在时返回 false
func (tasks *accountTasks) remove(id string) bool {
	tasks.mu.Lock()
	defer tasks.mu.Unlock()
	index := slices.IndexFunc(tasks.tasks, func(entry *accountTaskEntry) bool { return entry.task.ID == id })
	if index < 0 {
		return false
	}
	tasks.tasks[index].cancel()
	tasks.tasks = slices.Delete(tasks.tasks, index, index+1)
	tasks.publishLocked()
	return true
}

// subscribe 订阅任务列表快照，先送出当前列表并在读取滞后时丢旧留新，ctx 结束时自动退订
func (tasks *accountTasks) subscribe(ctx context.Context) <-chan []AccountTask {
	updates := make(chan []AccountTask, 1)
	tasks.mu.Lock()
	if tasks.subscribers == nil {
		tasks.subscribers = make(map[chan []AccountTask]struct{})
	}
	tasks.subscribers[updates] = struct{}{}
	updates <- tasks.snapshotLocked()
	tasks.mu.Unlock()
	context.AfterFunc(ctx, func() {
		tasks.mu.Lock()
		delete(tasks.subscribers, updates)
		tasks.mu.Unlock()
	})
	return updates
}

func (tasks *accountTasks) snapshotLocked() []AccountTask {
	list := make([]AccountTask, len(tasks.tasks))
	for index, entry := range tasks.tasks {
		list[index] = entry.task.clone()
	}
	return list
}

// publishLocked 在持锁状态下向所有订阅者广播最新快照，覆盖未读旧值
func (tasks *accountTasks) publishLocked() {
	list := tasks.snapshotLocked()
	for updates := range tasks.subscribers {
		select {
		case <-updates:
		default:
		}
		updates <- list
	}
}

// runAccountTaskItems 并发执行任务中的各账户条目并独立回写结果
// 传给 run 的 ctx 注入当前条目的标签、标签更新回调与步骤回调；ctx 取消后跳过尚未开始的条目
func runAccountTaskItems(ctx context.Context, update accountTaskUpdate, count int, run func(context.Context, int) (AdminAccount, error)) {
	var group sync.WaitGroup
	for index := range count {
		group.Go(func() {
			if ctx.Err() != nil {
				return
			}
			var label string
			update(func(task *AccountTask) {
				task.Items[index].State = "running"
				label = task.Items[index].Label
			})
			itemCtx := context.WithValue(ctx, taskLabelContextKey{}, label)
			itemCtx = context.WithValue(itemCtx, taskLabelReportContextKey{}, func(nextLabel string) {
				if nextLabel == "" {
					return
				}
				update(func(task *AccountTask) { task.Items[index].Label = nextLabel })
			})
			itemCtx = context.WithValue(itemCtx, taskNoteContextKey{}, func(note string) {
				update(func(task *AccountTask) { task.Items[index].Note = note })
			})
			account, err := run(context.WithValue(itemCtx, taskStepContextKey{}, func(step string) {
				update(func(task *AccountTask) { task.Items[index].Step = step })
			}), index)
			update(func(task *AccountTask) {
				item := &task.Items[index]
				item.Step, item.Note = "", ""
				if err != nil {
					item.State, item.Code, item.Error = "failed", codeFromError(err, ""), err.Error()
					return
				}
				item.State, item.Label = "done", account.Label
			})
		})
	}
	group.Wait()
}

func (s *server) startAccountTask(w http.ResponseWriter, r *http.Request, task AccountTask, run func(context.Context, accountTaskUpdate)) {
	writeJSON(w, http.StatusAccepted, map[string]AccountTask{"task": s.accountTasks.start(r, task, run)})
}

func (s *server) handleAccountTasks(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string][]AccountTask{"tasks": s.accountTasks.list()})
}

func (s *server) handleDeleteAccountTask(w http.ResponseWriter, r *http.Request) {
	if !s.accountTasks.remove(r.PathValue("id")) {
		writeAdminError(w, http.StatusNotFound, "task_not_found", "Account task not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleCreateAccount 在账户任务中以浏览器登录添加账户，登录显示在管理页登录窗口时任务带登录窗口 ID
func (s *server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var input struct {
		AccountCreateInput
		View string `json:"view"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	view, release := s.loginView(r, input.View)
	task := AccountTask{Kind: "login", Items: []AccountTaskItem{{State: "pending"}}}
	if view != nil {
		task.View = input.View
	}
	s.startAccountTask(w, r, task, func(ctx context.Context, update accountTaskUpdate) {
		defer release()
		runAccountTaskItems(ctx, update, 1, func(ctx context.Context, _ int) (AdminAccount, error) {
			return s.config.Admin.CreateAccount(ctx, input.AccountCreateInput, view)
		})
	})
}

func (s *server) handleLoginAccount(w http.ResponseWriter, r *http.Request) {
	var input struct {
		View string `json:"view"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &input); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}
	id := r.PathValue("id")
	view, release := s.loginView(r, input.View)
	task := AccountTask{Kind: "relogin", Items: []AccountTaskItem{{Label: id, State: "pending"}}}
	if view != nil {
		task.View = input.View
	}
	s.startAccountTask(w, r, task, func(ctx context.Context, update accountTaskUpdate) {
		defer release()
		runAccountTaskItems(ctx, update, 1, func(ctx context.Context, _ int) (AdminAccount, error) {
			return s.config.Admin.LoginAccount(ctx, id, view)
		})
	})
}

// handleVerifyAccount 在账户任务中打开浏览器停在验证页供用户完成验证，验证后自动核对
func (s *server) handleVerifyAccount(w http.ResponseWriter, r *http.Request) {
	var input struct {
		View string `json:"view"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &input); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}
	id := r.PathValue("id")
	view, release := s.loginView(r, input.View)
	task := AccountTask{Kind: "verify", Items: []AccountTaskItem{{Label: id, State: "pending"}}}
	if view != nil {
		task.View = input.View
	}
	s.startAccountTask(w, r, task, func(ctx context.Context, update accountTaskUpdate) {
		defer release()
		runAccountTaskItems(ctx, update, 1, func(ctx context.Context, _ int) (AdminAccount, error) {
			return s.config.Admin.VerifyAccount(ctx, id, view)
		})
	})
}

const refreshTaskConcurrency = 4

func (s *server) handleRefreshAccounts(w http.ResponseWriter, r *http.Request) {
	var input struct {
		IDs []string `json:"ids"`
	}
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	task := AccountTask{Kind: "refresh", Items: make([]AccountTaskItem, len(input.IDs))}
	next := make(chan int, len(input.IDs))
	for index, id := range input.IDs {
		task.Items[index] = AccountTaskItem{Label: id, State: "pending"}
		next <- index
	}
	close(next)
	s.startAccountTask(w, r, task, func(ctx context.Context, update accountTaskUpdate) {
		var group sync.WaitGroup
		for range min(refreshTaskConcurrency, len(input.IDs)) {
			group.Go(func() {
				for index := range next {
					if ctx.Err() != nil {
						return
					}
					update(func(task *AccountTask) { task.Items[index].State = "running" })
					_, err := s.config.Admin.RefreshAccount(ctx, input.IDs[index])
					update(func(task *AccountTask) {
						item := &task.Items[index]
						if err != nil {
							item.State, item.Code, item.Error = "failed", codeFromError(err, ""), err.Error()
							return
						}
						item.State = "done"
					})
				}
			})
		}
		group.Wait()
	})
}

func (s *server) handleImportChromeAccounts(w http.ResponseWriter, r *http.Request) {
	var input chromeImportRequest
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	task := AccountTask{Kind: "chrome", Items: make([]AccountTaskItem, len(input.Accounts))}
	for index, account := range input.Accounts {
		task.Items[index] = AccountTaskItem{Label: account.Email, State: "pending"}
	}
	s.startAccountTask(w, r, task, func(ctx context.Context, update accountTaskUpdate) {
		runAccountTaskItems(ctx, update, len(input.Accounts), func(ctx context.Context, index int) (AdminAccount, error) {
			accounts, err := s.config.Admin.ImportChromeAccounts(ctx, ChromeImportInput{
				AccountIDs: []string{input.Accounts[index].ID},
				Proxy:      input.Proxy, Locale: input.Locale, Timezone: input.Timezone,
			})
			if err != nil {
				return AdminAccount{}, err
			}
			return accounts[0], nil
		})
	})
}

func (s *server) handleImportCookieAccounts(w http.ResponseWriter, r *http.Request) {
	var input cookieImportRequest
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	task := AccountTask{Kind: "cookies", Items: make([]AccountTaskItem, len(input.Items))}
	for index, item := range input.Items {
		task.Items[index] = AccountTaskItem{Label: item.Email, State: "pending"}
		if strings.TrimSpace(item.CDP) != "" {
			task.Kind = "browser"
		}
	}
	s.startAccountTask(w, r, task, func(ctx context.Context, update accountTaskUpdate) {
		reads := newBrowserCookieCache(ctx)
		runAccountTaskItems(ctx, update, len(input.Items), func(ctx context.Context, index int) (AdminAccount, error) {
			return s.importCookieAccount(ctx, input.Items[index], input.Proxy, input.Locale, input.Timezone, reads.read)
		})
	})
}

// browserCookieCache 在单次导入任务内按调试地址合并并缓存浏览器 Cookie 读取（singleflight）
// mu 保护 entries；首个调用者使用 taskCtx 读取并在写入结果后关闭 done，其余调用者等待 done 变为可读
type browserCookieCache struct {
	taskCtx context.Context
	mu      sync.Mutex
	entries map[string]*browserCookieEntry
}

type browserCookieEntry struct {
	done    chan struct{}
	cookies string
	err     error
}

func newBrowserCookieCache(taskCtx context.Context) *browserCookieCache {
	return &browserCookieCache{taskCtx: taskCtx, entries: make(map[string]*browserCookieEntry)}
}

// read 读取并缓存 address 的浏览器 Cookie；底层读取绑定 taskCtx，ctx 取消仅中断当前调用者的等待
func (cache *browserCookieCache) read(ctx context.Context, address string) (string, error) {
	cache.mu.Lock()
	entry, exists := cache.entries[address]
	if !exists {
		entry = &browserCookieEntry{done: make(chan struct{})}
		cache.entries[address] = entry
		cache.mu.Unlock()
		browser, err := chromeauth.ReadBrowserCookies(cache.taskCtx, address)
		entry.cookies, entry.err = browser.Cookies, err
		close(entry.done)
		return entry.cookies, entry.err
	}
	cache.mu.Unlock()
	select {
	case <-entry.done:
		return entry.cookies, entry.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (s *server) importCookieAccount(ctx context.Context, item cookieImportItem, proxy string, locale string, timezone string, readBrowser func(context.Context, string) (string, error)) (AdminAccount, error) {
	cookies := item.Cookies
	if address := strings.TrimSpace(item.CDP); address != "" {
		ReportTaskStep(ctx, TaskStepReading)
		var err error
		cookies, err = readBrowser(ctx, address)
		if err != nil {
			return AdminAccount{}, err
		}
	}
	state, err := aistudio.ParseCookieText(cookies)
	if err != nil {
		return AdminAccount{}, err
	}
	return s.config.Admin.ImportAccountState(ctx, AccountStateInput{
		Label: item.Email, Proxy: proxy, Locale: locale, Timezone: timezone, AuthUser: item.AuthUser, StorageState: state,
	})
}
