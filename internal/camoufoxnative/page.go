package camoufoxnative

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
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

const workerPageReadyExpression = `(location.hostname === 'accounts.google.com' || location.pathname === '/onboarding' || ` + promptReadyExpression + `)`

// loggingContextReadyExpression 检查官网页面已收到 GetLoggingContext 响应，此后页面 RPC 才带 x-goog-ext-519733851-bin
const loggingContextReadyExpression = `performance.getEntriesByType('resource').some(entry => entry.name.endsWith('/GetLoggingContext'))`

func normalizePromptNewlines(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
}

// normalizePromptForPaste 返回 Firefox 剪贴板粘贴进输入框后的文本：去掉空字符并把 CRLF/CR 统一成 LF
func normalizePromptForPaste(value string) string {
	return normalizePromptNewlines(strings.ReplaceAll(value, "\x00", ""))
}

// fillPromptStatements 仅经原生 HTMLTextAreaElement.value setter 同步可见提示框，不派发合成输入事件
// 向后续语句暴露 textarea、setValue 与 synced（页面值是否与 prompt 一致）
const fillPromptStatements = pageDOMHelpers + `
  const textarea = uniqueVisible('ms-prompt-box textarea', '提示词输入框');
  if (!textarea) throw new Error('提示词输入框不存在');
  const setValue = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
  if (textarea.value !== prompt) setValue.call(textarea, prompt);
  const synced = textarea.value === prompt;
`

// proofTimingFunction 在调用官网高层 proof 函数前挂载计时器，区分等待初始化/重建与实际计算耗时
// 监听 WAA service 及其 VM 管理对象上所有待决 Promise 的完成时刻，先于官网函数对同一 Promise 的等待记录分界点
// 返回的无参函数给出 {refresh, compute} 毫秒数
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

// proofFunction 写入提示词并调用官网 snapshot(digest)，返回 {proof, refresh, compute} JSON 后清空输入框
// 写入与清空均不派发合成输入事件；页面值与 prompt 不一致时跳过 snapshot 并返回 null
// prompt 为空且页面没有提示词输入框（条款 onboarding 页）时直接调用 snapshot
const proofFunction = `async (page, prompt, digest) => {
  if (!page.service) throw new Error('官方 WAA service 尚未就绪');
  const snapshot = async () => {
    const timing = (` + proofTimingFunction + `)(page.service);
    const proof = await page.snapshot(digest);
    return JSON.stringify({proof, ...timing()});
  };
  if (prompt === '' && !document.querySelector('ms-prompt-box textarea')) return snapshot();` + fillPromptStatements + `  try {
    if (!synced) return null;
    return await snapshot();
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

const pastePauseReleaseFunction = `page => {
  page?.pause?.release();
}`

func pause(interval float64) map[string]any {
	return map[string]any{"type": "pause", "duration": int(math.Round(interval))}
}

// pasteKeyActions 按账户节奏生成 Ctrl+V（shift 为真时为 Ctrl+Shift+V）的可信键盘动作，\uE009=Ctrl、\uE008=Shift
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

// pasteLinkPattern 匹配官网输入框按 Ctrl+V 时会自动提取为附件的链接（Google Docs/Drive、YouTube、Figma）
// 官网对 YouTube 链接不要求协议头；改按 Ctrl+Shift+V 粘贴可避免提取为附件
var pasteLinkPattern = regexp.MustCompile(`(?i)(?:docs\.google\.com|drive\.google\.com|youtube(?:-nocookie)?\.com|youtu\.be|figma\.com)/`)

const promptValueFunction = `() => {` + pageDOMHelpers + `
  const textarea = uniqueVisible('ms-prompt-box textarea', '提示词输入框');
  if (!textarea) throw new Error('提示词输入框不存在');
  return textarea.value;
}`

// clipboardSandbox 是写入剪贴板使用的独立 BiDi sandbox，避免带用户激活的调用污染主世界激活态
const clipboardSandbox = "aistudio2api-clipboard"

// refreshClipboardActivation 发送被预载脚本拦下的 Pause 键刷新页面瞬时用户激活
// 返回是否已装 preload 并成功发送 Pause 键
func refreshClipboardActivation(ctx context.Context, client *bidiClient, contextID string) (bool, error) {
	page := client.pageHandleFor(contextID)
	if page == "" {
		return false, nil
	}
	armedRemote, armErr := client.callFunction(ctx, contextID, pastePauseArmFunction, page)
	if armErr != nil {
		return false, nil
	}
	armed, _ := armedRemote["value"].(bool)
	if !armed {
		return false, nil
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pageReleaseTimeout)
		defer cancel()
		_, _ = client.callFunction(releaseCtx, contextID, pastePauseReleaseFunction, page)
	}()
	if _, err := client.command(ctx, "input.performActions", map[string]any{
		"context": contextID,
		"actions": protectedSendKey,
	}); err != nil {
		return true, err
	}
	return true, nil
}

// writeClipboard 在独立 sandbox 中写入剪贴板，按以下顺序获取瞬时用户激活：
//  1. 不带 userActivation 直接写入（已有瞬时激活时单次完成）
//  2. 遇 NotAllowedError 时优先借早期捕获的 Pause 键刷新激活并重试
//  3. 未装 preload 或仍被拒时回退至 sandbox userActivation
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
		activated, actErr := refreshClipboardActivation(ctx, client, contextID)
		if actErr != nil {
			return actErr
		}
		if activated {
			status, err = writeOnce(false)
			if err != nil {
				return err
			}
			if status == "ok" {
				return nil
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

// headedClipboardMu 在有头模式下跨全进程串行化“写系统剪贴板加 Ctrl+V”临界区，避免多个独立浏览器窗口同时覆盖系统剪贴板
var headedClipboardMu sync.Mutex

func pasteText(ctx context.Context, client *bidiClient, contextID, text string, shift bool) error {
	step := client.rhythmFor(contextID).Sample()
	if step.PasteLead > 0 {
		if err := waitContext(ctx, time.Duration(math.Round(step.PasteLead))*time.Millisecond); err != nil {
			return err
		}
	}
	if client.headed {
		headedClipboardMu.Lock()
		defer headedClipboardMu.Unlock()
	} else {
		client.actionsMu.Lock()
		defer client.actionsMu.Unlock()
	}
	if err := writeClipboard(ctx, client, contextID, text); err != nil {
		return fmt.Errorf("写入剪贴板: %w", err)
	}
	return pressKeys(ctx, client, contextID, pasteKeyActions(step, shift))
}

func pressKeys(ctx context.Context, client *bidiClient, contextID string, actions []map[string]any) error {
	_, err := client.command(ctx, "input.performActions", map[string]any{
		"context": contextID,
		"actions": []map[string]any{{"type": "key", "id": "keyboard", "actions": actions}},
	})
	return err
}

// pastePrompt 规范化并粘贴提示词到已聚焦的官网提示框，命中附件链接时改用 Ctrl+Shift+V 并校验页面值一致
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

// runStateFunction 先经 setTimeout 让出宏任务等待页面排空已排队任务，再采集官网 Run 按钮、遮挡与弹窗状态 JSON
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

const chatEmptyExpression = `document.querySelectorAll('ms-chat-turn').length === 0`

// temporaryChatExpression 检查页面显示临时对话标识
const temporaryChatExpression = `[...document.querySelectorAll('ms-incognito-mode-indicator')].some(node => node.checkVisibility({visibilityProperty: true}))`

const (
	promptBoxSelector = "ms-prompt-box textarea"
	// runButtonSelector 是生成前显示 Run、生成中显示 Stop 的按钮
	runButtonSelector = "ms-run-button button"
	// newChatButtonSelector 是顶栏的 New chat 按钮
	newChatButtonSelector = `ms-playground-toolbar button[data-test-clear="outside"]`
	// discardButtonSelector 是 New chat 确认弹窗中丢弃当前对话的按钮
	discardButtonSelector = `ms-confirm-clear-dialog mat-dialog-actions button:not([variant="borderless"]), ms-confirm-clear-dialog button[cdkfocusinitial]`
	// lastTurnSelector 是最后一个对话轮次，指针悬停其上时显示 Rerun 按钮
	lastTurnSelector    = "ms-chat-turn:last-of-type"
	rerunButtonSelector = `ms-chat-turn:last-of-type button[name="rerun-button"], ms-chat-turn:last-of-type button.rerun-button, ms-chat-turn:last-of-type button[aria-label^="Rerun" i], ms-chat-turn:last-of-type button[aria-label="Run the prompt" i]`
)

// pointerTargetFunction 查找首个可见且文本/aria-label 匹配 pattern 的元素，滚入视口并返回可见边界框与视口尺寸 JSON
// 传入 checkX/checkY 时同时校验该点是否仍命中元素可见矩形（elementFromPoint），无匹配时返回空串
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

// pointer 以可信指针沿自然微弧移到 selector 与 pattern 匹配的可见元素内部随机落点，click 为真时再按账户节奏停顿、按下、停顿并抬起，返回是否找到该元素
func (client *bidiClient) pointer(ctx context.Context, contextID, selector, pattern string, click bool, move int) (bool, error) {
	return client.pointerAction(ctx, contextID, selector, pattern, click, false, move)
}

// clickHovered 在当前指针仍命中目标可见矩形时直接原地点击，不发送 pointerMove
// 若目标移位或指针已离开元素，则按 fallbackMove 毫秒沿微弧移动后再点击
func (client *bidiClient) clickHovered(ctx context.Context, contextID, selector, pattern string, fallbackMove int) (bool, error) {
	return client.pointerAction(ctx, contextID, selector, pattern, true, true, fallbackMove)
}

// pointerRect 是目标元素在视口内的可见边界框、视口尺寸与上次指针命中标记
type pointerRect struct {
	Left   float64 `json:"left"`
	Top    float64 `json:"top"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	VW     int     `json:"vw"`
	VH     int     `json:"vh"`
	Hit    bool    `json:"hit"`
}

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
	var target pointerRect
	if err := json.Unmarshal([]byte(located), &target); err != nil {
		return false, err
	}
	return true, client.pointerToRect(ctx, contextID, target, click, inPlaceIfHovered, move)
}

func (client *bidiClient) pointerToRect(ctx context.Context, contextID string, target pointerRect, click, inPlaceIfHovered bool, move int) error {
	prev, hasPrev := client.lastPointer(contextID)
	var actions []map[string]any
	x, y := prev.X, prev.Y
	moved := false
	if !(inPlaceIfHovered && hasPrev && target.Hit) {
		startX, startY := prev.X, prev.Y
		if !hasPrev {
			startX, startY = initialPointerPosition(target.VW, target.VH)
		}
		style := client.pointerStyleFor(contextID)
		x, y = sampledLandingPoint(target.Left, target.Top, target.Width, target.Height, style)
		actions = curvedMoveActionsWithStyle(startX, startY, x, y, move, target.VW-1, target.VH-1, style)
		moved = true
	}
	if click {
		step := client.rhythmFor(contextID).Sample()
		actions = append(actions, pause(step.Press), map[string]any{"type": "pointerDown", "button": 0}, pause(step.Hold), map[string]any{"type": "pointerUp", "button": 0})
	}
	_, err := client.command(ctx, "input.performActions", map[string]any{
		"context": contextID,
		"actions": []map[string]any{{"type": "pointer", "id": "mouse", "parameters": map[string]any{"pointerType": "mouse"}, "actions": actions}},
	})
	if err == nil && moved {
		client.setPointer(contextID, x, y)
	}
	return err
}

// knownOverlaySelectorsJS 是官网已知弹层按钮的 JS 选择器数组字面量
const knownOverlaySelectorsJS = `[
    'ms-g1-welcome-dialog button',
    'ms-copyright-acknowledgement-dialog button[cdkfocusinitial]',
    'button.xap-tour-exit-button',
    '#glue-cookie-notification-bar-1 .glue-cookie-notification-bar__reject',
    '#glue-cookie-notification-bar-1:not(:has(.glue-cookie-notification-bar__reject)) .glue-cookie-notification-bar__accept'
  ]`

// dismissOverlaysExpression 返回当前可见且可交互的官网已知弹层按钮选择器列表
// 覆盖 G1 欢迎对话框、Robotics 模型的首次使用确认框（点 Acknowledge）、引导浏览浮层与 Cookie 提示条（有拒绝按钮时优先拒绝，只有确认按钮时确认）
const dismissOverlaysExpression = `(() => {` + pageDOMHelpers + `
  const selectors = ` + knownOverlaySelectorsJS + `;
  const targets = [];
  for (const selector of selectors) {
    const button = uniqueVisible(selector, '启动弹层按钮');
    if (button && buttonEnabled(button)) {
      targets.push(selector);
    }
  }
  return JSON.stringify(targets);
})()`

func findKnownOverlays(ctx context.Context, client *bidiClient, contextID string) ([]string, error) {
	raw, err := client.evaluateString(ctx, contextID, dismissOverlaysExpression)
	if err != nil {
		return nil, fmt.Errorf("处理 AI Studio 启动覆盖层: %w", err)
	}
	var selectors []string
	if err := json.Unmarshal([]byte(raw), &selectors); err != nil {
		return nil, fmt.Errorf("解析 AI Studio 启动覆盖层: %w", err)
	}
	return selectors, nil
}

// turnPreflightExpression 在单次只读求值中同时采集生成态、启动弹层与输入框焦点状态
const turnPreflightExpression = `(() => {` + pageDOMHelpers + `
  const runBtn = uniqueVisible('ms-run-button button', '官网 Run 按钮');
  const running = Boolean(runBtn && runBtn.querySelector('.spin'));
  const selectors = ` + knownOverlaySelectorsJS + `;
  const overlays = [];
  for (const selector of selectors) {
    const button = uniqueVisible(selector, '启动弹层按钮');
    if (button && buttonEnabled(button)) overlays.push(selector);
  }
  const focused = Boolean(document.activeElement && document.activeElement.matches('` + promptBoxSelector + `'));
  return JSON.stringify({ running, overlays, focused });
})()`

type turnPreflightState struct {
	Running  bool     `json:"running"`
	Overlays []string `json:"overlays"`
	Focused  bool     `json:"focused"`
}

func readTurnPreflight(ctx context.Context, client *bidiClient, contextID string) (turnPreflightState, error) {
	var state turnPreflightState
	raw, err := client.evaluateString(ctx, contextID, turnPreflightExpression)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return state, err
	}
	return state, nil
}

func dismissOverlaySelectors(ctx context.Context, client *bidiClient, contextID string, selectors []string) (int, error) {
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

func dismissKnownOverlays(ctx context.Context, client *bidiClient, contextID string) (int, error) {
	selectors, err := findKnownOverlays(ctx, client, contextID)
	if err != nil {
		return 0, err
	}
	return dismissOverlaySelectors(ctx, client, contextID, selectors)
}
