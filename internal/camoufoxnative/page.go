package camoufoxnative

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

// pageDOMHelpers 定义官网页面共用的可见目标与按钮状态判断
const pageDOMHelpers = `
  const visible = element => element.checkVisibility({visibilityProperty: true});
  const uniqueVisible = (selector, label) => {
    const items = [...document.querySelectorAll(selector)].filter(visible);
    if (items.length > 1) throw new Error(label + ' 匹配多个可见目标');
    return items[0];
  };
  const buttonEnabled = button => !button.matches(':disabled') && !button.closest('[aria-disabled="true"]');
`

// promptReadyExpression 检查登录与生成流程使用的同一个可见输入框
const promptReadyExpression = `(() => {` + pageDOMHelpers + `
  return Boolean(uniqueVisible('ms-prompt-box textarea', '提示词输入框'));
})()`

// workerPageReadyExpression 等待输入框出现或页面跳转到登录入口
const workerPageReadyExpression = `(location.hostname === 'accounts.google.com' || ` + promptReadyExpression + `)`

// loggingContextReadyExpression 检查官网页面已收到 GetLoggingContext 响应，此后页面 RPC 才带 x-goog-ext-519733851-bin
const loggingContextReadyExpression = `performance.getEntriesByType('resource').some(entry => entry.name.endsWith('/GetLoggingContext'))`

// normalizePromptNewlines 把 CRLF/CR 统一成 LF
func normalizePromptNewlines(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
}

// normalizePromptForPaste 返回 Firefox 剪贴板粘贴进输入框后的文本：去掉空字符并把 CRLF/CR 统一成 LF
func normalizePromptForPaste(value string) string {
	return normalizePromptNewlines(strings.ReplaceAll(value, "\x00", ""))
}

// fillPromptStatements 向当前可见提示框写入参数 prompt，只通过原生 value setter 同步值、不派发非可信合成输入事件，textarea 为该输入框，setValue 为 value 的原生 setter，synced 表示页面值与 prompt 相同
const fillPromptStatements = pageDOMHelpers + `
  const textarea = uniqueVisible('ms-prompt-box textarea', '提示词输入框');
  if (!textarea) throw new Error('提示词输入框不存在');
  const setValue = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
  if (textarea.value !== prompt) setValue.call(textarea, prompt);
  const synced = textarea.value === prompt;
`

// proofTimingFunction 是在调用官网高层 proof 函数之前开始计时的函数声明：参数为官网 WAA service，service 自身与其 VM 管理对象上的初始化与到期重建 Promise 每完成一个记下一次时刻，先于官网函数对同一 Promise 的等待；返回的函数给出等待初始化与重建、生成 proof 的毫秒数
const proofTimingFunction = `service => {
  const started = performance.now();
  let refreshed = started;
  const done = () => { refreshed = performance.now(); };
  const vm = Object.values(service).find(value => typeof value?.snapshot === 'function');
  for (const wait of [...Object.values(service), ...Object.values(vm ?? {}).map(value => value?.promise)]) {
    if (typeof wait?.then === 'function') wait.then(done, done);
  }
  return () => ({refresh: refreshed - started, compute: performance.now() - refreshed});
}`

// pageProofTiming 是页面一次取 proof 的分项毫秒数
type pageProofTiming struct {
	// Refresh 是等待官网 WAA 初始化与 VM 到期重建的毫秒数
	Refresh float64 `json:"refresh"`
	// Compute 是 VM 生成 proof 的毫秒数
	Compute float64 `json:"compute"`
}

// observe 把分项累计进 ctx 所带的取 proof 耗时，自 started 起的其余时间记为界面操作
func (timing pageProofTiming) observe(ctx context.Context, started time.Time) {
	refresh := time.Duration(timing.Refresh * float64(time.Millisecond))
	compute := time.Duration(timing.Compute * float64(time.Millisecond))
	prooftime.Observe(ctx, prooftime.Refresh, refresh)
	prooftime.Observe(ctx, prooftime.Compute, compute)
	prooftime.Observe(ctx, prooftime.Interaction, time.Since(started)-refresh-compute)
}

// proofFunction 写入提示词后以保存的官方 WAA service 为 digest 调用官网 snapshot 函数，返回 proof 与 pageProofTiming 分项的 JSON，之后清空输入框（不派发非可信合成输入事件）；页面值与提示词不同时不调用 snapshot，返回 null
const proofFunction = `async (page, prompt, digest) => {
  if (!page.service) throw new Error('官方 WAA service 尚未就绪');` + fillPromptStatements + `  try {
    if (!synced) return null;
    const timing = (` + proofTimingFunction + `)(page.service);
    const proof = await page.snapshot(digest);
    return JSON.stringify({proof, ...timing()});
  } finally {
    if (textarea.value !== '') setValue.call(textarea, '');
  }
}`

// clipboardWriteFunction 把参数文本写入剪贴板，捕获异常并以字符串返回状态，避免 Firefox BiDi 缺栈协议错
const clipboardWriteFunction = `async text => {
  try {
    await navigator.clipboard.writeText(text);
    return 'ok';
  } catch (error) {
    return 'err:' + (error?.name || String(error));
  }
}`

// pastePauseArmFunction 开启早期捕获吞掉下一次可信 Pause 键以刷新页面瞬时用户激活，供剪贴板写入使用
const pastePauseArmFunction = `page => {
  if (!page?.pause) return false;
  page.pause.arm(() => {});
  return true;
}`

// pastePauseReleaseFunction 取消未触发的剪贴板 Pause 键拦截，避免残留状态
const pastePauseReleaseFunction = `page => {
  page?.pause?.release();
}`

// pause 返回让 Firefox 派发的两组事件相隔 interval 毫秒的 BiDi 停顿动作
func pause(interval float64) map[string]any {
	return map[string]any{"type": "pause", "duration": int(math.Round(interval))}
}

// pasteKeyActions 返回按账户节奏在官网输入框按 Ctrl+V 的可信键盘动作：按下 Control 与 V，按住后依次抬起；shift 为真时在 Control 之后按下 Shift、抬起 V 之后抬起 Shift，以 Ctrl+Shift+V 粘贴
func pasteKeyActions(account rhythm.Rhythm, shift bool) []map[string]any {
	if !shift {
		return []map[string]any{
			{"type": "keyDown", "value": "\uE009"}, pause(account.Control),
			{"type": "keyDown", "value": "v"}, pause(account.Key),
			{"type": "keyUp", "value": "v"}, pause(account.Release),
			{"type": "keyUp", "value": "\uE009"},
		}
	}
	return []map[string]any{
		{"type": "keyDown", "value": "\uE009"}, pause(account.Control),
		{"type": "keyDown", "value": "\uE008"}, pause(account.Control),
		{"type": "keyDown", "value": "v"}, pause(account.Key),
		{"type": "keyUp", "value": "v"}, pause(account.Release),
		{"type": "keyUp", "value": "\uE008"}, pause(account.Release),
		{"type": "keyUp", "value": "\uE009"},
	}
}

// pasteLinkPattern 匹配官网提示词输入框按 Ctrl+V 粘贴时取出为附件的 Google 文档与云端硬盘、YouTube 与 Figma 链接（官网对 YouTube 链接不要求协议头）；按住 Shift 粘贴时页面不取出
var pasteLinkPattern = regexp.MustCompile(`(?i)(?:docs\.google\.com|drive\.google\.com|youtube(?:-nocookie)?\.com|youtu\.be|figma\.com)/`)

// promptValueFunction 返回可见提示框的当前值
const promptValueFunction = `() => {` + pageDOMHelpers + `
  const textarea = uniqueVisible('ms-prompt-box textarea', '提示词输入框');
  if (!textarea) throw new Error('提示词输入框不存在');
  return textarea.value;
}`

// clipboardSandbox 是写入剪贴板使用的独立 BiDi sandbox，避免带用户激活的调用污染主世界激活态
const clipboardSandbox = "aistudio2api-clipboard"

// writeClipboard 在独立 sandbox 中把 text 写入剪贴板：先不带 userActivation 直接写入（已有瞬时激活时单次完成），瞬时激活过期报 NotAllowedError 时优先借早期捕获零泄露 Pause 键刷新激活，未装 preload 的页面再回退至 sandbox userActivation
func writeClipboard(ctx context.Context, client *bidiClient, contextID, text string) error {
	writeOnce := func(activate bool) (string, error) {
		params := map[string]any{"sandbox": clipboardSandbox}
		if activate {
			params["userActivation"] = true
		}
		remote, err := client.invoke(ctx, contextID, clipboardWriteFunction, []any{text}, params)
		if err != nil {
			return "", err
		}
		status, _ := remote["value"].(string)
		return status, nil
	}
	status, err := writeOnce(false)
	if err != nil {
		return err
	}
	if status == "ok" {
		return nil
	}
	if status == "err:NotAllowedError" {
		if page := client.pageHandleFor(contextID); page != "" {
			armedRemote, armErr := client.callFunction(ctx, contextID, pastePauseArmFunction, page)
			if armErr == nil {
				if armed, _ := armedRemote["value"].(bool); armed {
					defer func() {
						releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pageReleaseTimeout)
						defer cancel()
						_, _ = client.callFunction(releaseCtx, contextID, pastePauseReleaseFunction, page)
					}()
					if _, err := client.command(ctx, "input.performActions", map[string]any{
						"context": contextID,
						"actions": protectedSendKey,
					}); err != nil {
						return err
					}
					status, err = writeOnce(false)
					if err != nil {
						return err
					}
					if status == "ok" {
						return nil
					}
				}
			}
		}
		status, err = writeOnce(true)
		if err != nil {
			return err
		}
		if status == "ok" {
			return nil
		}
	}
	return fmt.Errorf("%s", status)
}

// pasteText 在独立 sandbox 中把 text 写入剪贴板，再以可信键盘按 Ctrl+V 粘贴到有焦点的输入框，shift 为真时按 Ctrl+Shift+V
func pasteText(ctx context.Context, client *bidiClient, contextID, text string, shift bool) error {
	if err := writeClipboard(ctx, client, contextID, text); err != nil {
		return fmt.Errorf("写入剪贴板: %w", err)
	}
	return pressKeys(ctx, client, contextID, pasteKeyActions(client.rhythm.Sample(), shift))
}

// pressKeys 以可信键盘依次执行 actions
func pressKeys(ctx context.Context, client *bidiClient, contextID string, actions []map[string]any) error {
	_, err := client.command(ctx, "input.performActions", map[string]any{
		"context": contextID,
		"actions": []map[string]any{{"type": "key", "id": "keyboard", "actions": actions}},
	})
	return err
}

// pastePrompt 把按 Firefox 剪贴板粘贴规则规范化的提示词写入剪贴板，再以可信键盘按 Ctrl+V 粘贴到有焦点的官网提示框，提示词含页面会取出为附件的链接时按 Ctrl+Shift+V，页面值与之不同时返回错误
func pastePrompt(ctx context.Context, client *bidiClient, contextID, prompt string) error {
	prompt = normalizePromptForPaste(prompt)
	if err := pasteText(ctx, client, contextID, prompt, pasteLinkPattern.MatchString(prompt)); err != nil {
		return fmt.Errorf("粘贴提示词: %w", err)
	}
	value, err := client.callFunctionString(ctx, contextID, promptValueFunction)
	if err != nil {
		return fmt.Errorf("读取提示词: %w", err)
	}
	if value != prompt {
		return fmt.Errorf("粘贴提示词后页面值不同 prompt=%q", prompt)
	}
	return nil
}

// runStateFunction 是等页面执行完已排队的任务后读取官网 Run 按钮状态的函数声明，页面忙于处理时随之等待；参数为 Worker 页面对象与界面运行的请求 ID，返回 runState 的 JSON
const runStateFunction = `async (page, id) => {` + pageDOMHelpers + `
  await new Promise(resolve => setTimeout(resolve));
  const describe = node => (node?.getAttribute('aria-describedby') || '').split(' ').map(name => document.getElementById(name)?.textContent.trim()).filter(Boolean).join(' ');
  const texts = selector => [...document.querySelectorAll(selector)].filter(visible).map(node => node.innerText.trim()).filter(Boolean);
  const button = uniqueVisible('ms-run-button button', '官网 Run 按钮');
  const box = document.querySelector('ms-prompt-box .prompt-box-container');
  let cover = '';
  if (button) {
    const rect = button.getBoundingClientRect();
    const top = document.elementFromPoint(rect.left + rect.width / 2, rect.top + rect.height / 2);
    if (top && !button.contains(top)) cover = (top.innerText || top.getAttribute('aria-label') || top.tagName).trim();
  }
  return JSON.stringify({
    found: Boolean(button), enabled: Boolean(button && buttonEnabled(button)) && !cover, running: Boolean(button?.querySelector('.spin')),
    started: Boolean(page.requests?.get(id)?.started),
    tooltip: describe(button), boxTooltip: box?.classList.contains('disabled') ? describe(box) : '',
    dialogs: texts('mat-dialog-container'), notices: texts('mat-snack-bar-container'), cover,
    prompt: document.querySelector('ms-prompt-box textarea')?.value.length ?? -1
  });
}`

// runState 是页面空闲时官网 Run 按钮与页面提示的状态
type runState struct {
	// Found 与 Enabled 表示 Run 按钮可见与可点，按钮中心被其他元素遮挡时不可点
	Found   bool `json:"found"`
	Enabled bool `json:"enabled"`
	// Running 表示 Run 按钮已切换为 Stop
	Running bool `json:"running"`
	// Started 表示页面应用已为本次请求调用高层 proof 函数
	Started bool `json:"started"`
	// Tooltip 与 BoxTooltip 是 Run 按钮与停用的输入框的悬停提示
	Tooltip    string   `json:"tooltip"`
	BoxTooltip string   `json:"boxTooltip"`
	Dialogs    []string `json:"dialogs"`
	Notices    []string `json:"notices"`
	// Cover 是遮挡 Run 按钮中心的元素文字
	Cover string `json:"cover"`
	// Prompt 是输入框文本的 UTF-16 长度，没有输入框时为 -1
	Prompt int `json:"prompt"`
}

// readRunState 读取页面空闲时官网 Run 按钮的状态，id 为界面运行的请求 ID
func readRunState(ctx context.Context, client *bidiClient, contextID string, page pageHandle, id string) (runState, error) {
	var state runState
	value, err := client.callFunctionString(ctx, contextID, runStateFunction, page, id)
	if err != nil {
		return state, fmt.Errorf("读取官网 Run 按钮状态: %w", err)
	}
	if err := json.Unmarshal([]byte(value), &state); err != nil {
		return state, fmt.Errorf("解析官网 Run 按钮状态: %w", err)
	}
	return state, nil
}

// reason 返回官网页面给出的 Run 按钮不可点或点击后没有运行的原因
func (state runState) reason() string {
	var parts []string
	if !state.Found {
		parts = append(parts, "Run 按钮不存在")
	}
	for _, dialog := range state.Dialogs {
		parts = append(parts, fmt.Sprintf("对话框 %q", dialog))
	}
	if state.Cover != "" {
		parts = append(parts, fmt.Sprintf("遮挡 Run 按钮的元素 %q", state.Cover))
	}
	if state.BoxTooltip != "" {
		parts = append(parts, fmt.Sprintf("输入框提示 %q", state.BoxTooltip))
	}
	if state.Tooltip != "" {
		parts = append(parts, fmt.Sprintf("Run 按钮提示 %q", state.Tooltip))
	}
	for _, notice := range state.Notices {
		parts = append(parts, fmt.Sprintf("提示条 %q", notice))
	}
	parts = append(parts, fmt.Sprintf("输入框 %d 字", state.Prompt))
	return strings.Join(parts, " | ")
}

// runSettleChecks 是页面空闲时 Run 按钮持续不可点、点击后仍没有开始运行时判定失败所需的连续检查次数，页面空闲时约 3 秒
const runSettleChecks = 40

// generationRunningExpression 检查官网 Run 按钮已切换为 Stop（按钮内出现 .spin）
const generationRunningExpression = `(() => {` + pageDOMHelpers + `
  const button = uniqueVisible('ms-run-button button', '官网 Run 按钮');
  return Boolean(button && button.querySelector('.spin'));
})()`

// promptFocusedExpression 检查输入框已获得焦点，官网新开对话后焦点在输入框中
const promptFocusedExpression = `Boolean(document.activeElement && document.activeElement.matches('` + promptBoxSelector + `'))`

// chatEmptyExpression 检查页面没有对话轮次
const chatEmptyExpression = `document.querySelectorAll('ms-chat-turn').length === 0`

// temporaryChatExpression 检查页面显示临时对话标识
const temporaryChatExpression = `[...document.querySelectorAll('ms-incognito-mode-indicator')].some(node => node.checkVisibility({visibilityProperty: true}))`

const (
	// promptBoxSelector 是提示词输入框
	promptBoxSelector = "ms-prompt-box textarea"
	// runButtonSelector 是生成前显示 Run、生成中显示 Stop 的按钮
	runButtonSelector = "ms-run-button button"
	// newChatButtonSelector 是顶栏的 New chat 按钮
	newChatButtonSelector = `ms-playground-toolbar button[data-test-clear="outside"]`
	// discardButtonSelector 是 New chat 确认弹窗中丢弃当前对话的按钮
	discardButtonSelector = `ms-confirm-clear-dialog mat-dialog-actions button:not([variant="borderless"]), ms-confirm-clear-dialog button[cdkfocusinitial]`
	// lastTurnSelector 是最后一个对话轮次，指针悬停其上时显示 Rerun 按钮
	lastTurnSelector = "ms-chat-turn:last-of-type"
	// rerunButtonSelector 是最后一个对话轮次的 Rerun 按钮
	rerunButtonSelector = `ms-chat-turn:last-of-type button[name="rerun-button"], ms-chat-turn:last-of-type button.rerun-button`
)

// pointerTargetFunction 把 selector 匹配且文字或 aria-label 匹配 pattern 的第一个可见元素滚动到视口内，返回其在视口内可见边界框与视口尺寸的 JSON；传入 checkX/checkY 时一并检查该点是否仍落在该元素可见矩形内且命中该元素，没有时返回空字符串
const pointerTargetFunction = `(selector, pattern, checkX, checkY) => {
  const expression = new RegExp(pattern, 'i');
  const item = [...document.querySelectorAll(selector)].find(node => node.checkVisibility({visibilityProperty: true}) && expression.test((node.innerText || node.getAttribute('aria-label') || '').trim()));
  if (!item) return '';
  item.scrollIntoView({block: 'nearest', inline: 'nearest'});
  const box = item.getBoundingClientRect();
  const vw = window.innerWidth || Math.ceil(box.right);
  const vh = window.innerHeight || Math.ceil(box.bottom);
  const left = Math.max(0, box.left);
  const top = Math.max(0, box.top);
  const right = Math.min(vw, box.right);
  const bottom = Math.min(vh, box.bottom);
  let hit = false;
  if (checkX !== '' && checkY !== '' && checkX !== undefined && checkY !== undefined) {
    const cx = Number(checkX), cy = Number(checkY);
    if (cx >= left + 1 && cx <= right - 1 && cy >= top + 1 && cy <= bottom - 1) {
      const topEl = document.elementFromPoint(cx, cy);
      hit = Boolean(topEl && (topEl === item || item.contains(topEl)));
    }
  }
  return JSON.stringify({left, top, width: Math.max(0, right - left), height: Math.max(0, bottom - top), vw, vh, hit});
}`

// pointerMoveDuration 是可信指针从别处移到目标元素所用的基准毫秒数
const pointerMoveDuration = 120

// pointerStepDuration 为 60 Hz 下单帧对齐的指针步进毫秒数，确保 6–7 步总实测耗时不高于单步 pointerMoveDuration
const pointerStepDuration = 10

// randomPointInRect 在可见矩形内部 [25%, 75%] 区间随机取整数落点，避免每次击中同一像素中心
func randomPointInRect(left, top, width, height float64) (int, int) {
	rx := 0.25 + rand.Float64()*0.5
	ry := 0.25 + rand.Float64()*0.5
	return int(math.Round(left + width*rx)), int(math.Round(top + height*ry))
}

// curvedMoveActions 生成从 (x0, y0) 到 (x1, y1) 的缓入缓出二次贝塞尔微弧轨迹；每步以单帧对齐的 pointerStepDuration 派发，总耗时与原单步 move 一致，且中间点钳制在视口 [0, maxX] x [0, maxY] 内
func curvedMoveActions(x0, y0, x1, y1, move, maxX, maxY int) []map[string]any {
	if move <= 0 {
		return []map[string]any{{"type": "pointerMove", "x": x1, "y": y1, "duration": 0}}
	}
	dx, dy := float64(x1-x0), float64(y1-y0)
	dist := math.Hypot(dx, dy)
	if dist < 8 {
		return []map[string]any{{"type": "pointerMove", "x": x1, "y": y1, "duration": min(move, 20)}}
	}
	steps := min(7, max(4, move/20+rand.IntN(2)))
	stepMs := min(pointerStepDuration, max(1, move/steps))
	sign := 1.0
	if rand.IntN(2) == 0 {
		sign = -1.0
	}
	offset := min(36.0, max(6.0, dist*(0.05+rand.Float64()*0.08))) * sign
	nx, ny := -dy/dist, dx/dist
	along := 0.35 + rand.Float64()*0.3
	cx := float64(x0) + dx*along + nx*offset
	cy := float64(y0) + dy*along + ny*offset
	actions := make([]map[string]any, 0, steps)
	for i := 1; i <= steps; i++ {
		var px, py int
		if i == steps {
			px, py = x1, y1
		} else {
			u := float64(i) / float64(steps)
			t := u * u * (3 - 2*u)
			omt := 1 - t
			px = int(math.Round(omt*omt*float64(x0) + 2*omt*t*cx + t*t*float64(x1)))
			py = int(math.Round(omt*omt*float64(y0) + 2*omt*t*cy + t*t*float64(y1)))
			if maxX > 0 {
				px = min(max(px, 0), maxX)
			} else if px < 0 {
				px = 0
			}
			if maxY > 0 {
				py = min(max(py, 0), maxY)
			} else if py < 0 {
				py = 0
			}
		}
		actions = append(actions, map[string]any{"type": "pointerMove", "x": px, "y": py, "duration": stepMs})
	}
	return actions
}

// pointer 以可信指针沿自然微弧移到 selector 与 pattern 匹配的可见元素内部随机落点，click 为真时再按账户节奏停顿、按下、停顿并抬起，返回是否找到该元素
func (client *bidiClient) pointer(ctx context.Context, contextID, selector, pattern string, click bool, move int) (bool, error) {
	return client.pointerAction(ctx, contextID, selector, pattern, click, false, move)
}

// clickHovered 在指针当前位置仍命中目标元素可见矩形时直接原地按下抬起，不重抽落点也不发送 pointerMove；若目标移位或指针已不在元素内，则按 fallbackMove 毫秒沿自然微弧移动后再点击
func (client *bidiClient) clickHovered(ctx context.Context, contextID, selector, pattern string, fallbackMove int) (bool, error) {
	return client.pointerAction(ctx, contextID, selector, pattern, true, true, fallbackMove)
}

// pointerAction 查找目标可见元素并执行指针移动与点击；inPlaceIfHovered 为真且上次落点仍命中该元素时跳过移动原地点击
func (client *bidiClient) pointerAction(ctx context.Context, contextID, selector, pattern string, click, inPlaceIfHovered bool, move int) (bool, error) {
	prev, hasPrev := client.lastPointer(contextID)
	var located string
	var err error
	if inPlaceIfHovered && hasPrev {
		located, err = client.callFunctionString(ctx, contextID, pointerTargetFunction, selector, pattern, strconv.Itoa(prev.X), strconv.Itoa(prev.Y))
	} else {
		located, err = client.callFunctionString(ctx, contextID, pointerTargetFunction, selector, pattern)
	}
	if err != nil || located == "" {
		return false, err
	}
	var target struct {
		Left   float64 `json:"left"`
		Top    float64 `json:"top"`
		Width  float64 `json:"width"`
		Height float64 `json:"height"`
		VW     int     `json:"vw"`
		VH     int     `json:"vh"`
		Hit    bool    `json:"hit"`
	}
	if err := json.Unmarshal([]byte(located), &target); err != nil {
		return false, err
	}
	var actions []map[string]any
	x, y := prev.X, prev.Y
	moved := false
	if !(inPlaceIfHovered && hasPrev && target.Hit) {
		x, y = randomPointInRect(target.Left, target.Top, target.Width, target.Height)
		actions = curvedMoveActions(prev.X, prev.Y, x, y, move, target.VW-1, target.VH-1)
		moved = true
	}
	if click {
		step := client.rhythm.Sample()
		actions = append(actions, pause(step.Press), map[string]any{"type": "pointerDown", "button": 0}, pause(step.Hold), map[string]any{"type": "pointerUp", "button": 0})
	}
	_, err = client.command(ctx, "input.performActions", map[string]any{
		"context": contextID,
		"actions": []map[string]any{{"type": "pointer", "id": "mouse", "parameters": map[string]any{"pointerType": "mouse"}, "actions": actions}},
	})
	if err == nil && moved {
		client.setPointer(contextID, x, y)
	}
	return true, err
}

// dismissOverlaysExpression 返回当前可见且可交互的官网已知启动弹层按钮选择器列表：G1 欢迎对话框、引导浏览浮层与 Cookie 提示条，提示条有拒绝按钮时拒绝，只有确认按钮时确认
const dismissOverlaysExpression = `(() => {` + pageDOMHelpers + `
  const selectors = [
    'ms-g1-welcome-dialog button',
    'button.xap-tour-exit-button',
    '#glue-cookie-notification-bar-1 .glue-cookie-notification-bar__reject',
    '#glue-cookie-notification-bar-1:not(:has(.glue-cookie-notification-bar__reject)) .glue-cookie-notification-bar__accept'
  ];
  const targets = [];
  for (const selector of selectors) {
    const button = uniqueVisible(selector, '启动弹层按钮');
    if (button && buttonEnabled(button)) {
      targets.push(selector);
    }
  }
  return JSON.stringify(targets);
})()`

// dismissKnownOverlays 以可信指针点击关闭官网已知启动弹层，返回点击的按钮数
func dismissKnownOverlays(ctx context.Context, client *bidiClient, contextID string) (int, error) {
	raw, err := client.evaluateString(ctx, contextID, dismissOverlaysExpression)
	if err != nil {
		return 0, fmt.Errorf("处理 AI Studio 启动覆盖层: %w", err)
	}
	var selectors []string
	if err := json.Unmarshal([]byte(raw), &selectors); err != nil {
		return 0, fmt.Errorf("解析 AI Studio 启动覆盖层: %w", err)
	}
	clicked := 0
	for _, selector := range selectors {
		found, err := client.pointer(ctx, contextID, selector, "", true, pointerMoveDuration)
		if err != nil {
			return clicked, fmt.Errorf("点击 AI Studio 启动覆盖层: %w", err)
		}
		if found {
			clicked++
		}
	}
	return clicked, nil
}
