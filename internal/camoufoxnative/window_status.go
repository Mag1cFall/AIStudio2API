package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/i18n"
)

// windowStatus 是有头窗口标题与标签栏右侧显示的账户与状态，页面读不到
// mu 保护全部字段
type windowStatus struct {
	mu sync.Mutex
	// base 是没有请求时的状态
	base string
	// running 是进行中的各请求的说明，按开始顺序排列
	running []*string
	// failed 表示 base 是上一次请求的失败原因
	failed bool
	// pushing 表示有协程正在把最新状态写到窗口
	pushing bool
	shown   string
}

// windowStatusFunction 改写窗口标题并在标签栏空白处显示同一文字，不改变页面区域的大小
const windowStatusFunction = `((title, color) => {
  gBrowser.getWindowTitleForBrowser = () => title;
  gBrowser.updateTitlebar();
  let label = document.getElementById("aistudio2api-status");
  if (!label) {
    label = document.createXULElement("label");
    label.id = "aistudio2api-status";
    label.setAttribute("crop", "end");
    label.style.cssText = "margin: auto 12px; max-width: 45vw; font-weight: 600;";
    document.querySelector("#TabsToolbar .titlebar-buttonbox-container").before(label);
  }
  label.value = title;
  label.style.color = color;
})`

// keepMinimizedActiveExpression 让窗口最小化后保持活动：Firefox 按界面窗口是否活动决定页面是否运行、标签页切换与鼠标移动能否完成
const keepMinimizedActiveExpression = `window.browsingContext.forceAppWindowActive = true`

// containerNameExpression 把共用浏览器地址栏右侧显示的容器名改为账户，参数为容器编号与账户
const containerNameExpression = `ChromeUtils.importESModule("moz-src:///toolkit/components/contextualidentity/ContextualIdentityService.sys.mjs").ContextualIdentityService.update(%d, %q, "fingerprint", "blue")`

// errWindowClosed 表示账户的有头窗口已被用户关掉
var errWindowClosed = errors.New("账户的浏览器窗口已被关闭")

// errBrowserNotResponding 表示有头浏览器在 browserResponseLimit 内没有处理界面命令
var errBrowserNotResponding = errors.New("账户的浏览器没有回应")

const (
	// windowCloseWait 是用户关掉窗口后等浏览器自行退出的上限，到期后结束它的进程树
	windowCloseWait = 3 * time.Second
	// browserResponseLimit 是新请求开始时等有头浏览器回应界面命令的上限，到期后结束它的进程树
	browserResponseLimit = 10 * time.Second
)

// tabClosed 在用户关掉账户的一个标签页时由读取 BiDi 的协程调用，窗口中一个标签页都不剩时在后台结束这个 Worker
func (worker *Worker) tabClosed() {
	if worker.openTabs.Add(-1) > 0 {
		return
	}
	if worker.host == nil {
		worker.client.abandon(errWindowClosed)
	}
	go worker.retire(errWindowClosed)
}

// checkResponding 确认账户自己的有头浏览器在处理界面命令，超过 browserResponseLimit 时结束这个 Worker
// 共用浏览器同时承载其他账户的请求，不在此结束
func (worker *Worker) checkResponding(ctx context.Context) error {
	if !worker.headedWindow() || worker.host != nil {
		return nil
	}
	limited, cancel := context.WithTimeout(ctx, browserResponseLimit)
	defer cancel()
	if _, err := worker.chromeEvaluate(limited, "0"); err == nil || ctx.Err() != nil || limited.Err() == nil {
		return nil
	}
	worker.retire(errBrowserNotResponding)
	return errBrowserNotResponding
}

func (worker *Worker) headedWindow() bool {
	return !worker.options.Headless && !worker.options.liveView && worker.options.StorageStatePath != ""
}

// accountName 返回账户目录名，即账户的邮箱
func (worker *Worker) accountName() string {
	return filepath.Base(filepath.Dir(worker.options.StorageStatePath))
}

// prepareHeadedWindow 在账户的有头窗口打开后安装最小化与关窗处理，并在窗口上显示账户与载入状态
func (worker *Worker) prepareHeadedWindow(ctx context.Context) error {
	if !worker.headedWindow() {
		return nil
	}
	if _, err := worker.client.command(ctx, "session.subscribe", map[string]any{"events": []string{"browsingContext.contextDestroyed"}}); err != nil {
		return fmt.Errorf("启动 Camoufox: %w", err)
	}
	if _, err := worker.chromeEvaluate(ctx, keepMinimizedActiveExpression); err != nil {
		return fmt.Errorf("启动 Camoufox: %w", err)
	}
	if worker.host != nil {
		if _, err := worker.chromeEvaluate(ctx, fmt.Sprintf(containerNameExpression, worker.userContextID, worker.accountName())); err != nil {
			return fmt.Errorf("启动 Camoufox: %w", err)
		}
	}
	worker.showIdle(i18n.Translate(i18n.Console, "载入 AI Studio"), false)
	return nil
}

// showIdle 设置没有请求时窗口显示的状态
func (worker *Worker) showIdle(text string, failed bool) {
	if !worker.headedWindow() {
		return
	}
	status := &worker.window
	status.mu.Lock()
	status.base, status.failed = text, failed
	worker.pushStatusLocked()
	status.mu.Unlock()
}

// showRequest 在窗口显示一个进行中的请求，返回的函数在请求返回响应或出错时调用，响应正文关闭后窗口恢复空闲或显示失败原因
func (worker *Worker) showRequest(ctx context.Context, text string) func(*ProtectedResponse, error) {
	if !worker.headedWindow() {
		return func(*ProtectedResponse, error) {}
	}
	status := &worker.window
	entry := &text
	status.mu.Lock()
	status.running = append(status.running, entry)
	worker.pushStatusLocked()
	status.mu.Unlock()
	end := func(failure string) {
		status.mu.Lock()
		defer status.mu.Unlock()
		for index, item := range status.running {
			if item == entry {
				status.running = append(status.running[:index:index], status.running[index+1:]...)
				break
			}
		}
		status.base, status.failed = failure, failure != ""
		if failure == "" {
			status.base = i18n.Translate(i18n.Console, "空闲")
		}
		worker.pushStatusLocked()
	}
	return func(response *ProtectedResponse, err error) {
		switch {
		case err == nil:
			failure := ""
			if response.StatusCode >= 400 {
				failure = i18n.Translate(i18n.Console, fmt.Sprintf("上次请求失败（HTTP %d）", response.StatusCode))
			}
			response.Body = &shownBody{ReadCloser: response.Body, end: sync.OnceFunc(func() { end(failure) })}
		case ctx.Err() != nil:
			end("")
		default:
			end(i18n.Translate(i18n.Console, "上次请求失败，原因见日志"))
		}
	}
}

// shownBody 在响应正文关闭时结束窗口上的请求显示
type shownBody struct {
	io.ReadCloser
	end func()
}

func (body *shownBody) Close() error {
	defer body.end()
	return body.ReadCloser.Close()
}

// textLocked 返回窗口当前应显示的文字与颜色，调用方持有 mu
func (status *windowStatus) textLocked(account string) (string, string) {
	text, color := status.base, "GrayText"
	if status.failed {
		color = "#e5484d"
	}
	if count := len(status.running); count > 0 {
		text, color = *status.running[count-1], "#30a46c"
		if count > 1 {
			text = i18n.Translate(i18n.Console, fmt.Sprintf("正在同时处理 %d 个请求", count))
		}
	}
	return account + " · " + text, color
}

// pushStatusLocked 在后台把最新状态写到窗口，写入期间的变化合并为一次，不阻塞请求；调用方持有 window.mu
func (worker *Worker) pushStatusLocked() {
	status := &worker.window
	if status.pushing {
		return
	}
	status.pushing = true
	account := worker.accountName()
	go func() {
		for {
			status.mu.Lock()
			title, color := status.textLocked(account)
			if title == status.shown {
				status.pushing = false
				status.mu.Unlock()
				return
			}
			status.shown = title
			status.mu.Unlock()
			arguments, _ := json.Marshal([]string{title, color})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			// 窗口已被关闭时没有可显示的地方，失败由使用该窗口的请求报告
			_, _ = worker.chromeEvaluate(ctx, windowStatusFunction+"(..."+string(arguments)+")")
			cancel()
		}
	}()
}

// generatingText 返回生成请求在窗口上的说明
func generatingText(model string) string {
	return i18n.Translate(i18n.Console, fmt.Sprintf("正在生成 %s", strings.TrimPrefix(model, "models/")))
}
