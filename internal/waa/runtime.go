package waa

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/mozjs"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

// Options 定义一份 BotGuard VM 的解释器、宿主现场与网络依赖
type Options struct {
	Challenge   Challenge
	Interpreter string
	Profile     Profile
	LoadImage   func(string) bool
	// LoadFrame 以浏览器 iframe 导航形状载入地址，返回是否收到文档响应
	LoadFrame func(string) bool
	// Pointer 是页面上可信指针与焦点所在的位置，同一页面先后新建的 VM 共用；为 nil 时按刚载入的页面
	Pointer *Pointer
	// Rhythm 是账户点击与粘贴的事件节奏
	Rhythm rhythm.Rhythm
	// Start 是页面 load 事件结束的时刻，晚于现在时真实等到这一时刻再新建 VM
	Start time.Time
}

// Pointer 是页面上可信指针与焦点所在的位置
type Pointer struct {
	mu sync.Mutex
	// at 是指针所在的位置（prompt、run、turn、rerun、content、result、submit），指针还没进入页面时为空
	at string
	// focus 是焦点所在的位置（prompt、run、rerun、result、submit），焦点不在页面元素上时为空
	focus string
	// rounds 是最近一次 Rerun 时对话的轮数，决定最后一轮与其 Rerun 按钮的位置
	rounds int
	// edited 表示焦点进入提示词或函数响应输入框后粘贴过内容，焦点移出时 Firefox 派发 change
	edited bool
	// clicked 是最近一次派发可信 click 的时刻
	clicked time.Time
	// streamed 是流式回答中最近一次派发指针下元素变化事件的时刻
	streamed time.Time
}

// Clicked 返回最近一次点击 Run 或 Rerun 时派发可信 click 的时刻
func (pointer *Pointer) Clicked() time.Time {
	pointer.mu.Lock()
	defer pointer.mu.Unlock()
	return pointer.clicked
}

// NewPointer 返回刚载入的页面上的位置：指针还没进入页面，焦点在提示词输入框
func NewPointer() *Pointer {
	return &Pointer{focus: "prompt"}
}

// Runtime 在嵌入的 SpiderMonkey 中持有一份与官网页面同形态的 BotGuard 生命周期
type Runtime struct {
	loop       *eventLoop
	agent      *agent
	snapshot   mozjs.Handle
	shutdown   mozjs.Handle
	prompt     mozjs.Handle
	mouse      mozjs.Handle
	key        mozjs.Handle
	clear      mozjs.Handle
	options    mozjs.Handle
	bind       mozjs.Handle
	deliver    mozjs.Handle
	results    map[float64]func(string)
	nextResult float64
	// metrics 是上次取出以来按官网包装层记录的 BotGuard 指标，只在事件循环中读写
	metrics     []BotGuardMetric
	operationMu sync.Mutex
	pointer     *Pointer
	rhythm      rhythm.Rhythm
	closeOnce   sync.Once
	// idle 在最后一次操作 idleGCDelay 后执行普通 GC
	idle *time.Timer
	// longIdle 在最后一次操作 longIdleGCDelay 后执行收缩 GC，释放长期闲置账户的 JIT 代码与空闲堆内存
	longIdle *time.Timer
}

// idleGCDelay 为 VM 最后一次操作后执行普通 GC 的空闲时长，普通 GC 回收空闲前的垃圾并保留 JIT 代码
const idleGCDelay = 5 * time.Minute

// longIdleGCDelay 为 VM 长时间无请求后执行收缩 GC 回收 JIT 代码与空闲内存的空闲时长
var longIdleGCDelay = 30 * time.Minute

// pageControlsScript 一次编译返回顶层页面模拟输入框、鼠标、键盘与清空的四个操作函数，按需建出并缓存各组 DOM 节点，避免每次事件重复遍历 DOM 与重建全部 21 处布局
const pageControlsScript = `(() => {
  let promptBox = null, textarea = null, runBox = null, run = null, runLabel = null;
  let funcChunk = null, form = null, fieldHost = null, fieldWrap1 = null, fieldWrap2 = null, field = null, send = null;
  let settingsRoot = null, settingsNodes = null, settingsTargets = null;
  let toolbarBox = null, toolbar = null, toolbarSpan = null, backdrop = null, dialog = null, discard = null, discardSpan = null, category = null;
  let turnWrap = null, turn = null, turnP = null, turnDiv = null, rerun = null, rerunSvg = null, rerunG = null, rerunPath = null;
  let textareaSetter = null;
  const typesCache = Object.create(null);
  const typesList = t => typeof t === 'string' ? (typesCache[t] || (typesCache[t] = t.split(','))) : t;
  const valueSetter = () => textareaSetter || (textareaSetter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set);
  const settingsSpots = [['selector', 'button', 'span'], ['row', 'li', 'h3'], ['level', 'mat-select', 'span'], ['option', 'mat-option', 'span'], ['system', 'button', 'span'], ['instructions', 'textarea', ''], ['close', 'button', 'span'], ['grounding', 'button', 'span'], ['functions', 'button', 'span'], ['edit', 'button', 'span'], ['declarations', 'textarea', ''], ['save', 'button', 'span'], ['all', 'button', 'span']];
  const ensurePrompt = () => {
    if (promptBox) return;
    promptBox = document.querySelector('ms-prompt-box');
    if (!promptBox) {
      promptBox = document.body.appendChild(document.createElement('ms-prompt-box'));
      textarea = promptBox.appendChild(document.createElement('textarea'));
      runBox = document.body.appendChild(document.createElement('ms-run-button'));
      run = runBox.appendChild(document.createElement('button'));
      runLabel = run.appendChild(document.createElement('span'));
    } else {
      textarea = promptBox.querySelector('textarea');
      runBox = document.querySelector('ms-run-button');
      run = runBox.querySelector('button');
      runLabel = run.firstElementChild;
    }
  };
  const ensureFunc = () => {
    if (funcChunk) return;
    funcChunk = document.querySelector('ms-function-call-chunk');
    if (!funcChunk) {
      funcChunk = document.body.appendChild(document.createElement('ms-function-call-chunk'));
      form = funcChunk.appendChild(document.createElement('form'));
      fieldHost = form.appendChild(document.createElement('ms-input-field'));
      fieldWrap1 = fieldHost.appendChild(document.createElement('div'));
      fieldWrap2 = fieldWrap1.appendChild(document.createElement('div'));
      field = fieldWrap2.appendChild(document.createElement('input'));
      send = form.appendChild(document.createElement('button'));
    } else {
      form = funcChunk.querySelector('form');
      field = form.querySelector('input');
      fieldWrap2 = field.parentElement;
      fieldWrap1 = fieldWrap2.parentElement;
      fieldHost = fieldWrap1.parentElement;
      send = form.querySelector('button');
    }
  };
  const ensureSettings = () => {
    if (settingsRoot) return;
    settingsRoot = document.querySelector('ms-run-settings');
    settingsNodes = Object.create(null);
    settingsTargets = Object.create(null);
    if (!settingsRoot) {
      settingsRoot = document.body.appendChild(document.createElement('ms-run-settings'));
      for (let i = 0; i < settingsSpots.length; i++) {
        const [spot, tag, inner] = settingsSpots[i];
        const node = settingsRoot.appendChild(document.createElement(tag));
        const target = inner ? node.appendChild(document.createElement(inner)) : node;
        settingsNodes[spot] = node;
        settingsTargets[spot] = target;
      }
    } else {
      const kids = settingsRoot.children;
      for (let i = 0; i < settingsSpots.length; i++) {
        const spot = settingsSpots[i][0];
        const node = kids[i];
        settingsNodes[spot] = node;
        settingsTargets[spot] = node.firstElementChild ?? node;
      }
    }
  };
  const ensureNewChat = () => {
    if (toolbarBox) return;
    toolbarBox = document.querySelector('ms-playground-toolbar');
    if (!toolbarBox) {
      toolbarBox = document.body.appendChild(document.createElement('ms-playground-toolbar'));
      toolbar = toolbarBox.appendChild(document.createElement('button'));
      toolbarSpan = toolbar.appendChild(document.createElement('span'));
      const overlay = document.body.appendChild(document.createElement('ms-dialog-overlay'));
      backdrop = overlay.appendChild(document.createElement('div'));
      dialog = overlay.appendChild(document.createElement('mat-dialog-container'));
      discard = dialog.appendChild(document.createElement('button'));
      discardSpan = discard.appendChild(document.createElement('span'));
      category = document.body.appendChild(document.createElement('ms-zero-state')).appendChild(document.createElement('button'));
    } else {
      toolbar = toolbarBox.querySelector('button');
      toolbarSpan = toolbar.firstElementChild;
      backdrop = document.querySelector('ms-dialog-overlay').firstElementChild;
      dialog = document.querySelector('mat-dialog-container');
      discard = dialog.querySelector('button');
      discardSpan = discard.firstElementChild;
      category = document.querySelector('ms-zero-state').querySelector('button');
    }
  };
  const ensureTurn = () => {
    if (turn) return;
    turn = document.querySelector('ms-chat-turn');
    if (!turn) {
      turnWrap = document.body.appendChild(document.createElement('div'));
      turn = turnWrap.appendChild(document.createElement('ms-chat-turn'));
      turnP = turn.appendChild(document.createElement('p'));
      const svg = 'http://www.w3.org/2000/svg';
      turnDiv = turn.appendChild(document.createElement('div'));
      rerun = turnDiv.appendChild(document.createElement('button'));
      rerunSvg = rerun.appendChild(document.createElementNS(svg, 'svg'));
      rerunG = rerunSvg.appendChild(document.createElementNS(svg, 'g'));
      rerunPath = rerunG.appendChild(document.createElementNS(svg, 'path'));
    } else {
      turnWrap = turn.parentElement;
      turnP = turn.firstElementChild;
      rerun = turn.querySelector('button');
      turnDiv = rerun.parentElement;
      rerunSvg = rerun.querySelector('svg');
      rerunG = rerun.querySelector('g');
      rerunPath = rerun.querySelector('path');
    }
  };
  const settingRect = (name, iw, col) => {
    switch (name) {
      case 'selector': return [col + 16.8, 60, 268, 99];
      case 'row': return [iw - 553, 256, 540, 50];
      case 'level': return [col + 24.8, 290, 252, 24];
      case 'option': return [col + 16, 330, 268, 48];
      case 'system': return [col + 16.8, 167, 268, 63];
      case 'instructions': return [iw - 525, 356, 500, 300];
      case 'close': return [iw - 47, 13, 40, 40];
      case 'grounding': return [iw - 50, 549, 36, 20];
      case 'functions': return [iw - 50, 502, 36, 20];
      case 'edit': return [iw - 104.2, 476, 51, 32];
      case 'declarations': return [iw / 2 - 300, 110, 600, 320];
      case 'save': return [iw / 2 + 303, 618, 104, 36];
      case 'all': return [iw - 550, 117, 80, 36];
      default: return null;
    }
  };
  const spotOf = (name, iw, ih, rounds) => {
    const section = Math.max(iw - 520, 220);
    const box = Math.min(section, 1000);
    const left = 220 + (section - box) / 2;
    switch (name) {
      case 'prompt':
        return { target: textarea, point: [Math.round(left + box / 2), Math.round(ih - 94.5)], nodes: [textarea, promptBox], rects: [[left + 25, ih - 105, box - 50, 21], [left + 25, ih - 105, box - 50, 36]] };
      case 'run': {
        const x = Math.fround(left + box - 126.2);
        const y = ih - 59;
        const button = [x, y, Math.fround(101.2), 32];
        return { target: runLabel, point: [Math.round(x + Math.fround(101.2) / 2), y + 16], nodes: [runLabel, run, runBox], rects: [[Math.fround(x + 45), y + 6, Math.fround(24.2), 20], button, button] };
      }
      case 'turn': {
        const top = Math.min(197.5 + 212 * (rounds - 1), ih - 307.5);
        return { target: turnP, point: [Math.round(left + box / 2), Math.round(top + 62.75)], nodes: [turn], rects: [[left, top, box, 125.5]] };
      }
      case 'rerun': {
        const top = Math.min(197.5 + 212 * (rounds - 1), ih - 307.5);
        const icon = [Math.fround(left + box - 81 + 25 / 60), Math.fround(top - 10.5 - 5 / 60), Math.fround(15 + 11 / 60), Math.fround(15 + 11 / 60)];
        return { target: rerunPath, point: [Math.round(left + box - 73), Math.round(top - 3)], nodes: [rerunPath, rerunG, rerunSvg, rerun, turnDiv], rects: [icon, icon, [left + box - 83, top - 13, 20, 20], [left + box - 89, top - 19, 32, 32], [left + box - 133, top - 23, 120, 40]] };
      }
      case 'content': {
        const top = Math.min(197.5 + 212 * (rounds - 1), ih - 307.5);
        return { target: turnWrap, point: [Math.round(left + box - 73), Math.round(top - 3)], nodes: [turnWrap], rects: [[left, 88, box, top + 81.5]] };
      }
      case 'answer': {
        const top = Math.min(197.5 + 212 * (rounds - 1), ih - 307.5);
        return { target: turnP, point: [Math.round(left + box - 73), Math.round(top - 3)], nodes: [turnP, turnWrap], rects: [[left, 88, box, top + 81.5], [left, 88, box, top + 81.5]] };
      }
      case 'result': {
        const top = Math.min(197.5 + 212 * (rounds - 1), ih - 307.5);
        const fieldRect = [left + 26, top + 231.5, Math.fround(box - 120 - 1 / 3), 32];
        const formRect = [left + 14, top + 193.5, box - 28, 82];
        return { target: field, point: [Math.round(left + 26 + (box - 120 - 1 / 3) / 2), Math.round(top + 247.5)], nodes: [field, fieldWrap2, fieldWrap1, fieldHost, form], rects: [fieldRect, fieldRect, fieldRect, [left + 26, top + 205.5, Math.fround(box - 120 - 1 / 3), 58], formRect] };
      }
      case 'submit': {
        const top = Math.min(197.5 + 212 * (rounds - 1), ih - 307.5);
        const formRect = [left + 14, top + 193.5, box - 28, 82];
        return { target: send, point: [Math.round(left + box - 86 - 1 / 3 + (60 + 1 / 3) / 2), Math.round(top + 247.5)], nodes: [send, form], rects: [[Math.fround(left + box - 86 - 1 / 3), top + 231.5, Math.fround(60 + 1 / 3), 32], formRect] };
      }
      case 'newchat':
        return { target: toolbarSpan, point: [iw - 372, 32], nodes: [toolbarSpan, toolbar], rects: [[iw - 384, 20, 24, 24], [iw - 392, 12, 40, 40]] };
      case 'backdrop':
        return { target: backdrop, point: [iw - 372, 32], nodes: [backdrop], rects: [[0, 0, iw, ih]] };
      case 'discard': {
        const dp = [Math.round(iw / 2 + 137), Math.round(ih / 2 + 33.5)];
        return { target: discardSpan, point: dp, nodes: [discardSpan, discard, dialog], rects: [[dp[0] - 63, dp[1] - 10, 126, 20], [dp[0] - 75, dp[1] - 18, 150, 36], [iw / 2 - 280, ih / 2 - 110, 560, 220]] };
      }
      case 'category': {
        const dp = [Math.round(iw / 2 + 137), Math.round(ih / 2 + 33.5)];
        return { target: category, point: dp, nodes: [category], rects: [[dp[0] - 120, dp[1] - 40, 240, 80]] };
      }
      default: {
        const col = iw - 300;
        const rect = settingRect(name, iw, col);
        const node = settingsNodes[name];
        const target = settingsTargets[name];
        return { target, point: [Math.round(rect[0] + rect[2] / 2), Math.round(rect[1] + rect[3] / 2)], nodes: target === node ? [node, settingsRoot] : [target, node, settingsRoot], rects: target === node ? [rect, [col, 0, 300, ih]] : [rect, rect, [col, 0, 300, ih]] };
      }
    }
  };
  const focusableOf = name => {
    switch (name) {
      case '': return null;
      case 'prompt': return textarea;
      case 'run': return run;
      case 'rerun': return rerun;
      case 'result': return field;
      case 'submit': return send;
      case 'newchat': return toolbar;
      case 'dialog': return dialog;
      default: return settingsNodes[name] ?? null;
    }
  };
  return {
    prompt(text) {
      ensurePrompt();
      valueSetter().call(textarea, text);
      textarea.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertText', data: text }));
      textarea.dispatchEvent(new Event('change', { bubbles: true }));
      return textarea.value === text;
    },
    mouse(input, from, to, blurred, focused, rounds, types) {
      ensurePrompt();
      ensureFunc();
      ensureSettings();
      ensureNewChat();
      ensureTurn();
      const iw = innerWidth, ih = innerHeight;
      const spot = spotOf(to, iw, ih, rounds);
      let leftTarget = null;
      let movement;
      if (from) {
        const fromSpot = from === to ? spot : spotOf(from, iw, ih, rounds);
        leftTarget = fromSpot.target;
        movement = from === to ? [0, 0] : [spot.point[0] - fromSpot.point[0], spot.point[1] - fromSpot.point[1]];
      } else {
        movement = [0, 0];
      }
      input(spot.nodes, spot.rects, spot.target, leftTarget, spot.point, movement, focusableOf(blurred), focusableOf(focused), typesList(types));
    },
    key(input, text, types, target) {
      ensurePrompt();
      ensureFunc();
      ensureSettings();
      const element = target === 'result' ? field : target === 'prompt' ? textarea : settingsNodes[target];
      input(element, text, typesList(types));
      return element.value === text;
    },
    clear() {
      if (!promptBox) {
        promptBox = document.querySelector('ms-prompt-box');
        if (!promptBox) return;
        textarea = promptBox.querySelector('textarea');
      }
      valueSetter().call(textarea, '');
    },
  };
})()`

// pointerScript 供测试直接调用页面鼠标布局计算函数
const pointerScript = `(` + pageControlsScript + `).mouse`

// pointerStep 是一次可信指针操作与它之前的间隔
// move 把指针移到 to，press 按下并把焦点移到指针下的按钮，release 抬起并点击
// replace 为页面替换了指针下的元素，stream 为流式回答使指针下的元素在对话区与回答段落之间变化
// focus 与 refocus 为页面把焦点移到 to，refocus 时原焦点所在元素已移除
// cover 为 to 处的遮罩盖住指针下的元素，uncover 为遮罩移除后指针下为 to
type pointerStep struct {
	delay  time.Duration
	action string
	to     string
}

// streamFrame 是 Firefox 在内容移动后为静止指针补发离开与进入事件的最小间隔，即 60 Hz 下的一帧
const streamFrame = 16 * time.Millisecond

// click 返回以可信指针移到 to、按账户节奏的单次采样按下再抬起的各步
func (runtime *Runtime) click(to string) []pointerStep {
	step := runtime.rhythm.Sample()
	return []pointerStep{{0, "move", to}, {rhythm.Duration(step.Press), "press", ""}, {rhythm.Duration(step.Hold), "release", ""}}
}

// rerunClick 返回把指针移到最后一轮中心、等 Rerun 按钮出现后以同样方式点击它的各步
func (runtime *Runtime) rerunClick() []pointerStep {
	step := runtime.rhythm.Sample()
	steps := runtime.click("rerun")
	steps[0].delay = rhythm.Duration(step.RerunHover)
	return append([]pointerStep{{0, "move", "turn"}}, steps...)
}

// keyStep 是一组可信键盘与输入事件与它之前的间隔
type keyStep struct {
	delay time.Duration
	types []string
}

// pasteKeys 返回按账户节奏的单次采样在官网输入框按 Ctrl+V 粘贴的各组事件：按下 Control，再按下 V 并粘贴，抬起 V，抬起 Control
func (runtime *Runtime) pasteKeys() []keyStep {
	step := runtime.rhythm.Sample()
	return []keyStep{
		{rhythm.Duration(step.PasteLead), []string{"keydown:Control"}},
		{rhythm.Duration(step.Control), []string{"keydown:v", "paste", "beforeinput", "input"}},
		{rhythm.Duration(step.Key), []string{"keyup:v"}},
		{rhythm.Duration(step.Release), []string{"keyup:Control"}},
	}
}

// events 返回 step 在当前位置上 Firefox 依次派发的事件与事件涉及的位置，并把位置更新为操作之后
// 按下时焦点移到指针下的元素，确认框的 Discard and continue 按钮不取得焦点
// Run 按钮切换为 Stop 或切换回 Run 时指针下为新按钮
// Rerun 后最后一轮被移除时指针下为对话区，焦点随按钮移除而不在页面元素上，不派发 focusout
func (pointer *Pointer) events(step pointerStep, at time.Time) (from, to, blurred, focused string, rounds int, types []string) {
	pointer.mu.Lock()
	defer pointer.mu.Unlock()
	from, to, blurred, focused, rounds = pointer.at, pointer.at, pointer.focus, pointer.focus, pointer.rounds
	switch step.action {
	case "move":
		to = step.to
		switch from {
		case to:
			types = []string{"pointermove", "mousemove"}
		case "":
			types = []string{"pointerover", "pointermove", "mouseover", "mousemove"}
		default:
			types = []string{"pointerout", "pointerover", "pointermove", "mouseout", "mouseover", "mousemove"}
		}
	case "press":
		types = []string{"pointerdown", "mousedown"}
		if from == "discard" {
			break
		}
		if focused = from; focused != blurred {
			if (blurred == "prompt" || blurred == "result" || blurred == "instructions" || blurred == "declarations") && pointer.edited {
				types = append(types, "change")
				pointer.edited = false
			}
			if blurred != "" {
				types = append(types, "focusout")
			}
			types = append(types, "focusin")
		}
	case "release":
		types = []string{"pointerup", "mouseup", "click"}
		pointer.clicked = at
	case "replace":
		switch from {
		case "run":
		case "rerun":
			to = "content"
			if focused == "rerun" {
				focused = ""
			}
		case "submit":
			to = "content"
		default:
			return
		}
		from = ""
		types = []string{"pointerover", "mouseover"}
	case "stream":
		switch from {
		case "content":
			to = "answer"
		case "answer":
			to = "content"
		default:
			return
		}
		if at.Sub(pointer.streamed) < streamFrame {
			return
		}
		pointer.streamed = at
		types = []string{"pointerout", "pointerover", "mouseout", "mouseover"}
	case "focus":
		focused = step.to
		types = []string{"focusout", "focusin"}
	case "refocus":
		focused = step.to
		types = []string{"focusin"}
	case "cover":
		to = step.to
		types = []string{"pointerout", "pointerover", "mouseout", "mouseover"}
	case "uncover":
		to = step.to
		from = ""
		types = []string{"pointerover", "mouseover"}
	}
	pointer.at, pointer.focus = to, focused
	return
}

// helperScript 返回宿主在顶层 Realm 中新建数组、snapshot 选项与按序号回传结果的函数
const helperScript = `({
  array: (...items) => items,
  options: digest => [digest === undefined ? undefined : { content: digest }, undefined, undefined, undefined],
  bind: (deliver, id) => value => deliver(id, value),
})`

// recorderScript 返回官网 BotGuard 包装层传给初始化函数的计时回调与四个记录函数：h、u 事件逐次计数并记录耗时，k 事件按随机计数约每 200 次记录一次
const recorderScript = `(record => {
  let skip = Math.floor(Math.random() * 200);
  return [
    (u, w, B, F) => {
      const name = w ? 'h' : B ? 'u' : 'k';
      if (name !== 'k') {
        if (F !== 0) record('ec', name, 1), record('el', name, u);
      } else if (skip <= 0) {
        record('ec', name, 1), record('el', name, u);
        skip = Math.floor(Math.random() * 200);
      } else skip--;
    },
    (u, w) => record('el', u, w),
    u => record('cec', String(u), 1),
    u => record('od/p', '', u),
    (u, w) => record('od/n', u, w),
  ];
})`

// BotGuardMetric 是官网 BotGuard 包装层记录的一条 client streamz 指标，Metric 为 ec 或 cec 时 Value 是计数增量，其余为分布取值
type BotGuardMetric struct {
	Metric string
	Label  string
	Value  float64
}

// NewRuntime 在 Firefox 宿主中加载解释器并初始化 challenge program
func NewRuntime(ctx context.Context, options Options) (*Runtime, error) {
	return newRuntime(ctx, options, "")
}

// newRuntime 创建 VM，prelude 在顶层宿主安装后、解释器执行前运行，VM 就绪后以保留 JIT 代码的完整 GC 回收初始化留下的对象
func newRuntime(ctx context.Context, options Options, prelude string) (*Runtime, error) {
	if options.Interpreter == "" {
		return nil, errors.New("WAA 解释器为空")
	}
	if options.Challenge.Program == "" || options.Challenge.GlobalName == "" {
		return nil, errors.New("WAA challenge 缺少 program")
	}
	sourceName := options.Challenge.InterpreterURL
	if sourceName == "" {
		sourceName = "https://www.google.com/js/bg/" + options.Challenge.InterpreterHash + ".js"
	}
	zone := options.Profile.TimeZone
	if zone == "" {
		zone = "UTC"
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return nil, err
	}
	if wait := time.Until(options.Start); wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
	loop := newEventLoop()
	pointer := options.Pointer
	if pointer == nil {
		pointer = NewPointer()
	}
	runtime := &Runtime{loop: loop, results: make(map[float64]func(string)), pointer: pointer, rhythm: options.Rhythm}
	ready := make(chan error, 1)
	var readyOnce sync.Once
	complete := func(err error) { readyOnce.Do(func() { ready <- err }) }
	if !loop.post(func() {
		mozjs.SetCamouLocale(options.Profile.Locale)
		cx, err := mozjs.NewContext(mozjs.Options{HeapBytes: 1 << 30, Locale: options.Profile.Locale})
		if err != nil {
			complete(err)
			return
		}
		state := &agent{cx: cx, loop: loop, profile: options.Profile, loadImage: options.LoadImage, loadFrame: options.LoadFrame, timezone: location.String(), navigationStart: options.Profile.NavigationStart}
		runtime.agent = state
		loop.cleanup = cx.Close
		loop.afterTask = state.afterTask
		if err := runtime.start(options, sourceName, prelude, complete); err != nil {
			complete(err)
		}
	}) {
		loop.close()
		<-loop.exited
		return nil, errors.New("WAA 事件循环未启动")
	}
	select {
	case err := <-ready:
		if err != nil {
			loop.close()
			<-loop.exited
			return nil, err
		}
		// 启动就绪后在宿主空闲中先预热请求路径热接口，再执行收缩 GC 回收一次性初始化 JIT 代码与空块，不推进 VM 时钟也不占用空闲区间
		loop.postHost(func() {
			if runtime.agent.warm != 0 {
				warm := runtime.agent.warm
				runtime.agent.warm = 0
				if value, err := runtime.agent.cx.Call(warm, 0); err == nil {
					runtime.agent.cx.ReleaseValue(value)
				} else {
					runtime.agent.release(err)
				}
				runtime.agent.cx.Release(warm)
			}
			runtime.agent.cx.ShrinkGC()
		})
		runtime.idle = time.AfterFunc(idleGCDelay, func() { loop.postHost(runtime.agent.cx.GC) })
		runtime.longIdle = time.AfterFunc(longIdleGCDelay, func() { loop.postHost(runtime.agent.cx.ShrinkGC) })
		return runtime, nil
	case <-ctx.Done():
		loop.close()
		<-loop.exited
		return nil, ctx.Err()
	}
}

// start 安装顶层 Realm、执行解释器并调用 BotGuard 初始化函数，snapshot 函数就绪时调用 complete
func (runtime *Runtime) start(options Options, sourceName, prelude string, complete func(error)) error {
	state := runtime.agent
	cx := state.cx
	top, err := state.installRealm("top", 0)
	if err != nil {
		return err
	}
	state.top = top
	helpers, err := handleOf(state.evaluate(top.global, helperScript, hostScriptName))
	if err != nil {
		return fmt.Errorf("编译 WAA 宿主辅助函数: %w", err)
	}
	defer cx.Release(helpers)
	if state.array, err = handleOf(cx.Get(helpers, "array")); err != nil {
		return err
	}
	if runtime.options, err = handleOf(cx.Get(helpers, "options")); err != nil {
		return err
	}
	if runtime.bind, err = handleOf(cx.Get(helpers, "bind")); err != nil {
		return err
	}
	controls, err := handleOf(state.evaluate(top.global, pageControlsScript, hostScriptName))
	if err != nil {
		return fmt.Errorf("编译 WAA 页面操作脚本: %w", err)
	}
	defer cx.Release(controls)
	if runtime.prompt, err = handleOf(cx.Get(controls, "prompt")); err != nil {
		return err
	}
	if runtime.mouse, err = handleOf(cx.Get(controls, "mouse")); err != nil {
		return err
	}
	if runtime.key, err = handleOf(cx.Get(controls, "key")); err != nil {
		return err
	}
	if runtime.clear, err = handleOf(cx.Get(controls, "clear")); err != nil {
		return err
	}
	if prelude != "" {
		value, err := state.evaluate(top.global, prelude, "")
		if err != nil {
			return fmt.Errorf("执行 prelude: %w", err)
		}
		cx.ReleaseValue(value)
	}
	value, err := state.evaluate(top.global, options.Interpreter, sourceName)
	if err != nil {
		return fmt.Errorf("执行 WAA 解释器: %w", err)
	}
	cx.ReleaseValue(value)
	object, err := handleOf(cx.Get(top.global, options.Challenge.GlobalName))
	if err != nil {
		return errors.New("WAA 解释器未定义全局对象")
	}
	defer cx.Release(object)
	initialize, err := handleOf(cx.Get(object, "a"))
	if err != nil {
		return errors.New("WAA 解释器缺少初始化函数")
	}
	defer cx.Release(initialize)
	signals, state0, err := experimentSignals(cx, top.global, options.Challenge.ClientExperimentsStateBlob)
	if err != nil {
		return err
	}
	defer cx.ReleaseValue(signals)
	initStarted := runtime.loop.now()
	runtime.metrics = append(runtime.metrics, BotGuardMetric{Metric: "ec", Label: "t", Value: 1})
	callback, err := cx.NewFunction(top.global, "", 2, func(call *mozjs.Call) error {
		snapshot := call.Arg(0)
		if snapshot.Kind != mozjs.KindHandle {
			complete(errors.New("WAA 解释器未返回 snapshot 函数"))
			return nil
		}
		runtime.metrics = append(runtime.metrics, BotGuardMetric{Metric: "el", Label: "t", Value: math.Floor(runtime.loop.now() - initStarted)})
		runtime.snapshot = snapshot.Handle
		if shutdown := call.Arg(1); shutdown.Kind == mozjs.KindHandle {
			runtime.shutdown = shutdown.Handle
		}
		complete(nil)
		return nil
	})
	if err != nil {
		return err
	}
	defer cx.Release(callback)
	if runtime.deliver, err = runtime.newDeliver(); err != nil {
		return err
	}
	record, err := cx.NewFunction(top.global, "", 3, func(call *mozjs.Call) error {
		label := call.Arg(1)
		cx.ReleaseValue(label)
		text := label.String
		if label.Kind == mozjs.KindNumber {
			text = fmt.Sprint(label.Number)
		}
		runtime.metrics = append(runtime.metrics, BotGuardMetric{Metric: call.ArgString(0), Label: text, Value: call.ArgNumber(2)})
		return nil
	})
	if err != nil {
		return err
	}
	defer cx.Release(record)
	recorder, err := handleOf(state.evaluate(top.global, recorderScript, ""))
	if err != nil {
		return err
	}
	defer cx.Release(recorder)
	recorded, err := handleOf(state.invoke(recorder, 0, mozjs.Object(record)))
	if err != nil {
		return err
	}
	defer cx.Release(recorded)
	callbacks := make([]mozjs.Value, 5)
	for index := range callbacks {
		callbacks[index], err = cx.Get(recorded, fmt.Sprint(index))
		if err != nil {
			return err
		}
		defer cx.ReleaseValue(callbacks[index])
	}
	loggers, err := state.newArray(callbacks[1], callbacks[2], callbacks[3], callbacks[4])
	if err != nil {
		return err
	}
	defer cx.ReleaseValue(loggers)
	result, err := state.invoke(initialize, object, mozjs.String(options.Challenge.Program), mozjs.Object(callback), mozjs.Bool(true), mozjs.Undefined(), callbacks[0], signals, state0, mozjs.Bool(false), loggers)
	if err != nil {
		return fmt.Errorf("初始化 WAA program: %w", err)
	}
	cx.ReleaseValue(result)
	return nil
}

// newDeliver 新建把 (序号, 结果) 交给等待中的请求的原生函数
func (runtime *Runtime) newDeliver() (mozjs.Handle, error) {
	state := runtime.agent
	deliver, err := state.cx.NewFunction(state.top.global, "deliver", 2, func(call *mozjs.Call) error {
		id := call.ArgNumber(0)
		value := call.Arg(1)
		state.cx.ReleaseValue(value)
		text := value.String
		if value.Kind != mozjs.KindString {
			text = fmt.Sprint(value.Number)
		}
		if finish, ok := runtime.results[id]; ok {
			delete(runtime.results, id)
			finish(text)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deliver, nil
}

// experimentSignals 按官网规则从 client experiments blob 派生 signal lists 与持久状态
func experimentSignals(cx *mozjs.Context, global mozjs.Handle, blob string) (mozjs.Value, mozjs.Value, error) {
	state := mozjs.Undefined()
	if blob == "" {
		signals, err := cx.ParseJSON(global, "[[],[]]")
		return signals, state, err
	}
	var fields []json.RawMessage
	if err := json.Unmarshal([]byte(blob), &fields); err != nil {
		return mozjs.Value{}, state, fmt.Errorf("解析 client experiments blob: %w", err)
	}
	var low, high []float64
	if len(fields) > 5 {
		var entries [][]json.RawMessage
		_ = json.Unmarshal(fields[5], &entries)
		for _, entry := range entries {
			if len(entry) < 2 {
				continue
			}
			var value, key float64
			if json.Unmarshal(entry[0], &value) != nil || json.Unmarshal(entry[1], &key) != nil {
				continue
			}
			if key <= 53 {
				low = append(low, value)
			} else {
				high = append(high, value)
			}
		}
	}
	if len(fields) > 4 {
		var stored string
		if json.Unmarshal(fields[4], &stored) == nil && stored != "" {
			state = mozjs.String(stored)
		}
	}
	list := make([]float64, 0, len(low)+len(high))
	types := make([]int, 0, len(low)+len(high))
	for _, value := range low {
		list = append(list, value)
		types = append(types, 1)
	}
	for _, value := range high {
		list = append(list, value)
		types = append(types, 2)
	}
	encoded, err := json.Marshal([]any{list, types})
	if err != nil {
		return mozjs.Value{}, state, err
	}
	signals, err := cx.ParseJSON(global, string(encoded))
	return signals, state, err
}

// Settle 等待 VM 发出的页面资源请求完成，请求完成回调中发出的新请求一并等待
func (runtime *Runtime) Settle(ctx context.Context) error {
	done := make(chan struct{})
	if !runtime.loop.post(func() {
		if runtime.agent.pending == 0 {
			close(done)
			return
		}
		runtime.agent.settled = append(runtime.agent.settled, done)
	}) {
		return errors.New("WAA runtime 已关闭")
	}
	select {
	case <-done:
		return nil
	case <-runtime.loop.done:
		return errors.New("WAA runtime 已关闭")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// action 是一次界面操作中的一步：after 为与上一步的 VM 时钟间隔，run 在事件循环中执行这一步，span 与 pace 见 timedJob，holds 与 frees 是这一步按下与抬起的指针或按键
type action struct {
	after time.Duration
	run   func() error
	span  float64
	pace  float64
	holds string
	frees string
}

// perform 把 actions 按各自的间隔排进 VM 此前的空闲区间并等到最后一步执行完：VM 空闲足够长时各步不真实等待，不够时只等差额；一步出错或 ctx 结束后立即抬起已按下的指针与按键，其余各步不再执行，也不推进 VM 时钟
func (runtime *Runtime) perform(ctx context.Context, actions []action) error {
	return runtime.performFitted(ctx, func(float64) []action { return actions })
}

// performFitted 与 perform 相同，各步由 build 在事件循环中按此前空闲的 VM 时钟毫秒数给出
func (runtime *Runtime) performFitted(ctx context.Context, build func(idle float64) []action) error {
	result := make(chan error, 1)
	failed := false
	var actions []action
	done := 0
	// release 返回其余各步中抬起已按下、还没有抬起的指针与按键的各步，只在事件循环中调用
	release := func() []action {
		held := map[string]bool{}
		for _, item := range actions[:done] {
			if item.holds != "" {
				held[item.holds] = true
			}
			delete(held, item.frees)
		}
		var pending []action
		for _, item := range actions[done:] {
			if held[item.frees] {
				delete(held, item.frees)
				pending = append(pending, item)
			}
		}
		return pending
	}
	// stop 在事件循环中停止其余各步，并依次执行 release 给出的各步
	stop := func() error {
		failed = true
		var errs []error
		for _, item := range release() {
			errs = append(errs, item.run())
		}
		if err := errors.Join(errs...); err != nil {
			return fmt.Errorf("抬起按下的指针与按键: %w", err)
		}
		return nil
	}
	if !runtime.loop.arrange(func(idle float64) []timedJob {
		actions = build(idle)
		jobs := make([]timedJob, len(actions))
		for index, item := range actions {
			jobs[index] = timedJob{after: item.after, span: item.span, pace: item.pace, halt: &failed, job: func() {
				if err := ctx.Err(); err != nil {
					result <- errors.Join(err, stop())
					return
				}
				err := item.run()
				done = index + 1
				if err != nil {
					result <- errors.Join(err, stop())
					return
				}
				if index == len(actions)-1 {
					result <- nil
				}
			}}
		}
		return jobs
	}) {
		return errors.New("WAA runtime 已关闭")
	}
	select {
	case err := <-result:
		return err
	case <-runtime.loop.done:
		return errors.New("WAA runtime 已关闭")
	case <-ctx.Done():
		// 停止其余各步与抬起按下的指针与按键都排在取消时刻，此后排进事件循环的操作都在它们之后
		at := mozjs.Now()
		runtime.loop.push(&task{at: at, host: true, job: func() {
			if failed || done == len(actions) || len(release()) == 0 {
				failed = true
				return
			}
			runtime.loop.push(&task{at: at, job: func() {
				if failed {
					return
				}
				if err := stop(); err != nil {
					slog.Warn("取消界面操作后抬起按下的指针与按键失败", "error", err)
				}
			}})
		}})
		return ctx.Err()
	}
}

// actionsNeed 返回 actions 排进空闲区间所需的 VM 时钟毫秒数
func actionsNeed(actions []action) float64 {
	var total float64
	for _, item := range actions {
		total += need(item.after, item.span, item.pace)
	}
	return total
}

// fillPrompt 返回向页面提示词输入框写入文本并派发官网 Worker 相同事件的一步
func (runtime *Runtime) fillPrompt(prompt string) []action {
	prompt = textareaValue(prompt)
	return []action{{run: func() error {
		value, err := runtime.agent.invoke(runtime.prompt, 0, mozjs.String(prompt))
		if err != nil {
			runtime.agent.release(err)
			return fmt.Errorf("写入页面提示词: %w", err)
		}
		runtime.agent.cx.ReleaseValue(value)
		if value.Kind != mozjs.KindBool || !value.Bool {
			return errors.New("页面提示词状态未同步")
		}
		return nil
	}}}
}

// textareaValue 返回按 Firefox textarea 取值规则把 CRLF 与 CR 规范为 LF 的文本
func textareaValue(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, "\r\n", "\n"), "\r", "\n")
}

// Proof 同步页面提示词后为 SHA-256 digest 生成 snapshot proof，结束后清空输入框
func (runtime *Runtime) Proof(ctx context.Context, digest string, prompt string) (string, error) {
	return runtime.proof(ctx, digest, prompt, func(text string, _ float64) []action { return runtime.fillPrompt(text) }, nil)
}

// RunProof 以可信键盘把文本粘贴进页面提示词输入框（输入框没有焦点时先以可信指针点击它）并点击 Run 后为 SHA-256 digest 生成 fresh proof，与官网用户粘贴提示词、点击 Run 后页面为 GenerateContent 取 proof 的顺序相同，返回前清空输入框
func (runtime *Runtime) RunProof(ctx context.Context, digest string, prompt string) (string, error) {
	return runtime.proof(ctx, digest, prompt, func(text string, _ float64) []action { return runtime.paste(text) }, runtime.click("run"))
}

// SettingStep 是点击 Run 之前在运行设置中的一次可信指针点击
// Wait 为与上一步的间隔，Text 非空时点击后以可信键盘粘贴 Text
// To 为点击的位置：selector、all、row、level、option、system、instructions、close、grounding、functions、edit、declarations、save
// Clicked 在抬起后以 click 事件发生时的 VM 墙上时刻调用
type SettingStep struct {
	Wait    time.Duration
	To      string
	Text    string
	Clicked func(at time.Time)
}

// RunProofAfter 做完运行设置操作后粘贴文本并点击 Run，为 SHA-256 digest 生成 fresh proof
// groups 按顺序做，放不下的一组与其后各组这次不做，步数计入 prooftime 的跳过步数
// newChat 不为 nil 且连同运行设置与粘贴都放得下时先点顶栏 New chat 并在确认框点 Discard and continue
// 放不下时这次不点 New chat，两次点击计入跳过步数；点击确认后以 click 事件发生时的 VM 墙上时刻调用 newChat
// 做过运行设置时隔 back 以可信指针点击提示词输入框
// 各步按 VM 时钟排进此前的空闲区间，空闲不够时只真实等待差额
func (runtime *Runtime) RunProofAfter(ctx context.Context, digest string, prompt string, newChat func(at time.Time), groups [][]SettingStep, back time.Duration) (string, error) {
	return runtime.proof(ctx, digest, prompt, func(text string, idle float64) []action {
		click := runtime.click("prompt")
		click[0].delay = back
		resume := append(runtime.pointerActions(click), runtime.pasteInto("prompt", text)...)
		var settings []action
		done := 0
		for ; done < len(groups); done++ {
			group := runtime.settingActions(groups[done])
			if actionsNeed(settings)+actionsNeed(group)+actionsNeed(resume) > idle {
				break
			}
			settings = append(settings, group...)
		}
		skipped := 0
		for _, group := range groups[done:] {
			skipped += len(group)
		}
		var actions []action
		if newChat != nil {
			chat := runtime.newChatActions(newChat)
			paste := runtime.pasteInto("prompt", text)
			if len(settings) > 0 {
				paste = resume
			}
			if actionsNeed(chat)+actionsNeed(settings)+actionsNeed(paste) <= idle {
				actions = chat
			} else {
				skipped += newChatClicks
			}
		}
		prooftime.Skip(ctx, skipped)
		if len(settings) == 0 {
			if len(actions) > 0 {
				return append(actions, runtime.pasteInto("prompt", text)...)
			}
			return runtime.paste(text)
		}
		return append(append(actions, settings...), resume...)
	}, runtime.click("run"))
}

// newChatClicks 是开启新对话的点击数：顶栏 New chat 与确认框的 Discard and continue
const newChatClicks = 2

// 官网点顶栏 New chat 后确认框各步的间隔
const (
	// newChatDialogFocus 是点击 New chat 到焦点移入确认框
	newChatDialogFocus = 18 * time.Millisecond
	// newChatBackdrop 是焦点移入确认框到遮罩出现在指针下
	newChatBackdrop = 860 * time.Millisecond
	// newChatDiscardMove 是遮罩出现到指针移到 Discard and continue
	newChatDiscardMove = 300 * time.Millisecond
	// newChatPromptFocus 是点击 Discard and continue 到新对话页的提示词输入框取得焦点
	newChatPromptFocus = 383 * time.Millisecond
	// newChatUncover 是提示词输入框取得焦点到确认框移除后指针下为新对话页内容
	newChatUncover = 560 * time.Millisecond
)

// newChatActions 返回点顶栏 New chat、焦点移入确认框、遮罩出现在指针下、点 Discard and continue、新对话页提示词输入框取得焦点、确认框移除的各步，点击确认后以 click 事件发生时的 VM 墙上时刻调用 discarded
func (runtime *Runtime) newChatActions(discarded func(at time.Time)) []action {
	actions := runtime.pointerActions(runtime.click("newchat"))
	confirm := runtime.click("discard")
	confirm[0].delay = newChatDiscardMove
	actions = append(actions, runtime.pointerActions([]pointerStep{{newChatDialogFocus, "focus", "dialog"}, {newChatBackdrop, "cover", "backdrop"}})...)
	confirmed := runtime.pointerActions(confirm)
	release := confirmed[len(confirmed)-1].run
	confirmed[len(confirmed)-1].run = func() error {
		if err := release(); err != nil {
			return err
		}
		discarded(runtime.pointer.Clicked())
		return nil
	}
	actions = append(actions, confirmed...)
	return append(actions, runtime.pointerActions([]pointerStep{{newChatPromptFocus, "refocus", "prompt"}, {newChatUncover, "uncover", "category"}})...)
}

// settingActions 返回以可信指针点击 steps 各位置、需要时以可信键盘粘贴的各步，Clicked 在抬起后调用
func (runtime *Runtime) settingActions(steps []SettingStep) []action {
	var actions []action
	for _, step := range steps {
		click := runtime.click(step.To)
		click[0].delay = step.Wait
		pointer := runtime.pointerActions(click)
		if step.Clicked != nil {
			release := pointer[len(pointer)-1].run
			pointer[len(pointer)-1].run = func() error {
				if err := release(); err != nil {
					return err
				}
				step.Clicked(runtime.pointer.Clicked())
				return nil
			}
		}
		actions = append(actions, pointer...)
		if step.Text != "" {
			actions = append(actions, runtime.pasteInto(step.To, step.Text)...)
		}
	}
	return actions
}

// SubmitProof 在 rounds 轮的对话上以可信指针点击最后一轮函数调用块中的函数响应输入框、以可信键盘粘贴 result，再点击提交后为 SHA-256 digest 生成 fresh proof，与官网用户提交函数结果后页面为 GenerateContent 取 proof 的顺序相同
func (runtime *Runtime) SubmitProof(ctx context.Context, digest string, result string, rounds int) (string, error) {
	runtime.pointer.mu.Lock()
	runtime.pointer.rounds = rounds
	runtime.pointer.mu.Unlock()
	return runtime.proof(ctx, digest, result, func(text string, _ float64) []action {
		return append(runtime.pointerActions(runtime.click("result")), runtime.pasteInto("result", text)...)
	}, runtime.click("submit"))
}

// paste 返回在输入框没有焦点时以可信指针点击输入框、再按 pasteKeys 以可信键盘粘贴提示词的各步
func (runtime *Runtime) paste(prompt string) []action {
	runtime.pointer.mu.Lock()
	focused := runtime.pointer.focus == "prompt"
	runtime.pointer.mu.Unlock()
	var actions []action
	if !focused {
		actions = runtime.pointerActions(runtime.click("prompt"))
	}
	return append(actions, runtime.pasteInto("prompt", prompt)...)
}

// pasteInto 返回按 pasteKeys 以可信键盘把 text 粘贴进有焦点的 target 输入框（prompt 或 result）的各步
func (runtime *Runtime) pasteInto(target string, text string) []action {
	prompt := textareaValue(text)
	keys := runtime.pasteKeys()
	actions := make([]action, len(keys))
	for index, step := range keys {
		pasted := step.types[len(step.types)-1] == "input"
		actions[index] = action{after: step.delay, run: func() error {
			text := ""
			if pasted {
				text = prompt
			}
			same, err := runtime.keyInput(target, text, step.types)
			if err != nil {
				return err
			}
			if pasted {
				if !same {
					return errors.New("页面提示词状态未同步")
				}
				runtime.pointer.mu.Lock()
				runtime.pointer.edited = true
				runtime.pointer.mu.Unlock()
			}
			return nil
		}}
		if key, ok := strings.CutPrefix(step.types[0], "keydown:"); ok {
			actions[index].holds = key
		} else if key, ok := strings.CutPrefix(step.types[0], "keyup:"); ok {
			actions[index].frees = key
		}
	}
	return actions
}

// keyInput 在事件循环中以可信键盘向 target 输入框（prompt 或 result）派发 types 中的事件，text 为粘贴与输入事件的正文，返回输入框的值是否与 text 相同
func (runtime *Runtime) keyInput(target string, text string, types []string) (bool, error) {
	state := runtime.agent
	returned, err := state.invoke(runtime.key, 0, mozjs.Object(state.keyInput), mozjs.String(text), mozjs.String(strings.Join(types, ",")), mozjs.String(target))
	if err != nil {
		state.release(err)
		return false, fmt.Errorf("派发键盘事件: %w", err)
	}
	return returned.Kind == mozjs.KindBool && returned.Bool, nil
}

// RerunProof 在 rounds 轮的对话上点击最后一轮的 Rerun 后为 SHA-256 digest 生成 fresh proof，与官网 Rerun 一样不写入提示词
func (runtime *Runtime) RerunProof(ctx context.Context, digest string, rounds int) (string, error) {
	runtime.pointer.mu.Lock()
	runtime.pointer.rounds = rounds
	runtime.pointer.mu.Unlock()
	return runtime.proof(ctx, digest, "", nil, runtime.rerunClick())
}

// proof 以 write 返回的各步写入提示词，按 click 以可信鼠标点击，再按账户节奏在 click 后为 digest 生成 proof，各步按 VM 时钟排进此前的空闲区间，空闲不够时只真实等待差额，返回前清空输入框；write 在事件循环中调用，idle 为点击与取 proof 之外剩余的空闲 VM 时钟毫秒数
func (runtime *Runtime) proof(ctx context.Context, digest string, prompt string, write func(text string, idle float64) []action, click []pointerStep) (string, error) {
	lockStarted := time.Now()
	runtime.operationMu.Lock()
	defer runtime.operationMu.Unlock()
	locked := time.Now()
	prooftime.Observe(ctx, prooftime.Lock, locked.Sub(lockStarted))
	defer runtime.idle.Reset(idleGCDelay)
	defer runtime.longIdle.Reset(longIdleGCDelay)
	defer runtime.loop.post(func() {
		if value, err := runtime.agent.invoke(runtime.clear, 0); err == nil {
			runtime.agent.cx.ReleaseValue(value)
		} else {
			runtime.agent.release(err)
		}
	})
	var tail []action
	var delay time.Duration
	if click != nil {
		tail = runtime.pointerActions(click)
		delay = rhythm.Duration(runtime.rhythm.Sample().Proof)
	}
	result := make(chan snapshotResult, 1)
	var computeStarted time.Time
	cost := newProofCost()
	tail = append(tail, action{after: delay, span: cost, pace: proofPace(cost), run: func() error {
		computeStarted = time.Now()
		return runtime.startSnapshot(mozjs.String(digest), func(value string, err error) { result <- snapshotResult{value, err} })
	}})
	if err := runtime.performFitted(ctx, func(idle float64) []action {
		if write == nil {
			return tail
		}
		return append(write(prompt, idle-actionsNeed(tail)), tail...)
	}); err != nil {
		return "", err
	}
	select {
	case output := <-result:
		prooftime.Observe(ctx, prooftime.Interaction, computeStarted.Sub(locked))
		prooftime.Observe(ctx, prooftime.Compute, time.Since(computeStarted))
		return output.value, output.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// pointerActions 返回按 steps 的顺序与间隔以可信鼠标操作的各步
func (runtime *Runtime) pointerActions(steps []pointerStep) []action {
	actions := make([]action, len(steps))
	for index, step := range steps {
		actions[index] = action{after: step.delay, run: func() error { return runtime.pointerInput(step) }}
		switch step.action {
		case "press":
			actions[index].holds = "mouse"
		case "release":
			actions[index].frees = "mouse"
		}
	}
	return actions
}

// Replaced 在页面替换指针下的元素时派发 Firefox 的 pointerover 与 mouseover：点击 Run 后按钮切换为 Stop 与切换回 Run，点击 Rerun 后最后一轮被移除，提交函数结果后函数调用块被替换；指针不在这三处时不派发
func (runtime *Runtime) Replaced(ctx context.Context) error {
	result := make(chan error, 1)
	if !runtime.loop.post(func() { result <- runtime.pointerInput(pointerStep{action: "replace"}) }) {
		return errors.New("WAA runtime 已关闭")
	}
	select {
	case err := <-result:
		return err
	case <-runtime.loop.done:
		return errors.New("WAA runtime 已关闭")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Streamed 在回答正文流式渲染、对话区内容在静止的指针下移动时排入一组 Firefox 的 pointerout、pointerover、mouseout 与 mouseover：指针在对话区（Rerun 或提交函数结果之后）时指针下的元素在对话区与回答段落之间交替，同一帧内只派发一组，指针不在对话区时不派发；不等待派发
func (runtime *Runtime) Streamed() {
	runtime.loop.post(func() { _ = runtime.pointerInput(pointerStep{action: "stream"}) })
}

// pointerInput 在事件循环中按 step 与页面当前的指针和焦点位置派发可信鼠标与焦点事件
func (runtime *Runtime) pointerInput(step pointerStep) error {
	from, to, blurred, focused, rounds, types := runtime.pointer.events(step, runtime.loop.wall())
	if len(types) == 0 {
		return nil
	}
	state := runtime.agent
	value, err := state.invoke(runtime.mouse, 0, mozjs.Object(state.mouseInput), mozjs.String(from), mozjs.String(to), mozjs.String(blurred), mozjs.String(focused), mozjs.Number(float64(rounds)), mozjs.String(strings.Join(types, ",")))
	if err != nil {
		state.release(err)
		return fmt.Errorf("派发鼠标事件: %w", err)
	}
	state.cx.ReleaseValue(value)
	return nil
}

// Activate 记录一次用户点击或按键：此后 navigator.userActivation 的 hasBeenActive 为 true，5 秒内 isActive 为 true
func (runtime *Runtime) Activate(ctx context.Context) error {
	result := make(chan error, 1)
	if !runtime.loop.post(func() {
		value, err := runtime.agent.invoke(runtime.agent.activate, 0)
		if err != nil {
			runtime.agent.release(err)
			result <- fmt.Errorf("记录用户操作: %w", err)
			return
		}
		runtime.agent.cx.ReleaseValue(value)
		result <- nil
	}) {
		return errors.New("WAA runtime 已关闭")
	}
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SetLocalStorage 把页面外部写入的 localStorage 键值同步到当前活跃 VM 的顶层 Realm
func (runtime *Runtime) SetLocalStorage(ctx context.Context, key, value string) error {
	keyJSON, _ := json.Marshal(key)
	valJSON, _ := json.Marshal(value)
	script := `localStorage.setItem(` + string(keyJSON) + `,` + string(valJSON) + `); 'ok'`
	done := make(chan error, 1)
	if !runtime.loop.post(func() {
		value, err := runtime.agent.evaluate(runtime.agent.top.global, script, hostScriptName)
		if err != nil {
			runtime.agent.release(err)
			done <- err
			return
		}
		runtime.agent.cx.ReleaseValue(value)
		done <- nil
	}) {
		return errors.New("WAA runtime 已关闭")
	}
	select {
	case err := <-done:
		return err
	case <-runtime.loop.done:
		return errors.New("WAA runtime 已关闭")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RefreshSnapshot 生成官网刷新 Waa/Create 时携带的无绑定 snapshot，与取 proof 一样从官网取 proof 耗时中抽值并排进此前的空闲区间
func (runtime *Runtime) RefreshSnapshot(ctx context.Context) (string, error) {
	runtime.operationMu.Lock()
	defer runtime.operationMu.Unlock()
	defer runtime.idle.Reset(idleGCDelay)
	defer runtime.longIdle.Reset(longIdleGCDelay)
	result := make(chan snapshotResult, 1)
	cost := newProofCost()
	if err := runtime.perform(ctx, []action{{span: cost, pace: proofPace(cost), run: func() error {
		return runtime.startSnapshot(mozjs.Undefined(), func(value string, err error) { result <- snapshotResult{value, err} })
	}}}); err != nil {
		return "", err
	}
	select {
	case output := <-result:
		return output.value, output.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// snapshotResult 是一次 snapshot 的输出与错误
type snapshotResult struct {
	value string
	err   error
}

// startSnapshot 在事件循环中为 digest 调用 snapshot，snapshot 交回结果时以结果调用 finish；调用失败时返回错误、不调用 finish
func (runtime *Runtime) startSnapshot(digest mozjs.Value, finish func(string, error)) error {
	state := runtime.agent
	runtime.nextResult++
	id := runtime.nextResult
	runtime.metrics = append(runtime.metrics, BotGuardMetric{Metric: "ec", Label: "n", Value: 1})
	started, cpu := runtime.loop.now(), mozjs.CPU()
	runtime.results[id] = func(value string) {
		recordSnapshotCost(mozjs.CPU() - cpu)
		runtime.metrics = append(runtime.metrics,
			BotGuardMetric{Metric: "el", Label: "n", Value: math.Floor(runtime.loop.now() - started)},
			BotGuardMetric{Metric: "frs", Value: float64(len(value))})
		finish(value, nil)
	}
	callback, err := handleOf(state.invoke(runtime.bind, 0, mozjs.Object(runtime.deliver), mozjs.Number(id)))
	if err != nil {
		delete(runtime.results, id)
		return err
	}
	defer state.cx.Release(callback)
	options, err := handleOf(state.invoke(runtime.options, 0, digest))
	if err != nil {
		delete(runtime.results, id)
		return err
	}
	defer state.cx.Release(options)
	value, err := state.invoke(runtime.snapshot, 0, mozjs.Object(callback), mozjs.Object(options))
	if err != nil {
		delete(runtime.results, id)
		state.release(err)
		return fmt.Errorf("执行 WAA snapshot: %w", err)
	}
	state.cx.ReleaseValue(value)
	return nil
}

// TakeMetrics 在事件循环中取出上次以来记录的 BotGuard 指标，排在已排队的任务之后执行，与官网包装层以 setTimeout(0) 上报的时机相同
func (runtime *Runtime) TakeMetrics(ctx context.Context) ([]BotGuardMetric, error) {
	result := make(chan []BotGuardMetric, 1)
	if !runtime.loop.postHost(func() {
		taken := runtime.metrics
		runtime.metrics = nil
		result <- taken
	}) {
		return nil, errors.New("WAA runtime 已关闭")
	}
	select {
	case metrics := <-result:
		return metrics, nil
	case <-runtime.loop.done:
		return nil, errors.New("WAA runtime 已关闭")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close 结束 VM 生命周期并停止事件循环，关闭超时时中断仍在执行的脚本
func (runtime *Runtime) Close() {
	runtime.closeOnce.Do(func() {
		if runtime.idle != nil {
			runtime.idle.Stop()
		}
		if runtime.longIdle != nil {
			runtime.longIdle.Stop()
		}
		if runtime.shutdown != 0 {
			done := make(chan struct{})
			if runtime.loop.post(func() {
				if value, err := runtime.agent.invoke(runtime.shutdown, 0); err == nil {
					runtime.agent.cx.ReleaseValue(value)
				} else {
					runtime.agent.release(err)
				}
				close(done)
			}) {
				select {
				case <-done:
				case <-time.After(time.Second):
				}
			}
		}
		runtime.loop.close()
		select {
		case <-runtime.loop.exited:
		case <-time.After(time.Second):
			if runtime.agent != nil {
				runtime.agent.cx.Interrupt()
			}
		}
	})
}
