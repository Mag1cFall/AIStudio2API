package camoufoxnative

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

// GenerateTurn 描述在页面界面运行的一轮 GenerateContent 请求
//   - Body[ProofStart:ProofEnd]：待替换为页面为 Digest 现算 proof 的 JSON 字段切片
//   - Digest：binding 的 SHA-256 十六进制串
//   - Result：末轮为函数结果时粘贴进函数调用块的文本，普通对话为空
type GenerateTurn struct {
	Body []byte
	// Contents 可选：已归一化的每轮对话指纹（内联媒体与转 Drive 引用同形），为空时由 Body 解析
	Contents   []json.RawMessage
	ProofStart int
	ProofEnd   int
	Digest     string
	Result     string
	// Step 在进入每个界面步骤与页面发出 GenerateContent 时回调
	Step func(GenerateStep)
}

// GenerateStep 是界面运行一轮 GenerateContent 所在的界面步骤，取值为步骤说明
type GenerateStep string

const (
	StepAcquireTab GenerateStep = "取得标签页"
	StepLockInput  GenerateStep = "等待其他请求的界面操作"
	// StepSelectTab 选中标签页并等上一轮生成结束
	StepSelectTab    GenerateStep = "选中标签页"
	StepNewChat      GenerateStep = "新开对话"
	StepPastePrompt  GenerateStep = "粘贴提示词"
	StepWaitRunnable GenerateStep = "等待 Run 可点"
	StepClickRun     GenerateStep = "点击 Run"
	StepClickRerun   GenerateStep = "点击 Rerun"
	StepPasteResult  GenerateStep = "粘贴函数结果"
	StepClickSubmit  GenerateStep = "点击提交"
	StepWaitSent     GenerateStep = "等待页面发出请求"
	// StepSent 页面已发出 GenerateContent，此后等待响应头
	StepSent GenerateStep = "页面已发出请求"
)

// 界面运行各步骤的等待上限
const (
	// chatAcquireTimeout 是取得界面对话标签页并提高其刷新帧率的上限，与新标签页载入官网页面时等输入框出现的上限相同
	chatAcquireTimeout = 2 * time.Minute
	// inputLockTimeout 是等待其他请求界面操作结束的上限，与重新载入页面期间持有界面输入时等输入框出现的上限相同
	inputLockTimeout = 2 * time.Minute
	// turnInputTimeout 是一轮界面输入从选中标签页到点击结束的上限，覆盖其中等上一轮生成结束、新开对话各步的上限之和与页面忙碌时的等待
	turnInputTimeout = time.Minute
	// pageSendTimeout 是页面进入运行后发出 GenerateContent 的上限，与载入页面时等官网 WAA service 与 WAA 程序图片请求的上限相同
	pageSendTimeout = 30 * time.Second
	// functionTabReserveDuration 是函数调用完成后为回传函数结果保留标签页不被其他对话抢占的时长
	functionTabReserveDuration = 2 * time.Minute
)

func (turn GenerateTurn) report(step GenerateStep) {
	if turn.Step != nil {
		turn.Step(step)
	}
}

func stepTimeout(step GenerateStep, limit time.Duration) error {
	return fmt.Errorf("界面运行停在%s，%s 内没有完成", step, limit)
}

// chatTab 是运行界面对话的标签页，除 contextID、page 与 activeGen 外均由 worker.mu 保护
type chatTab struct {
	contextID string
	page      pageHandle
	// busy 表示标签页正在运行一轮对话
	busy bool
	// contents 是标签页上一轮成功完成的 GenerateContent 的 contents，页面没有对话或上一轮未成功完成时为空
	contents []json.RawMessage
	// rerunContents 是上一轮收到 200 响应头但在流完成前中止时的 contents，若页面最后一轮渲染了 Rerun 按钮则同对话重试时直接 Rerun 而不重新粘贴
	rerunContents []json.RawMessage
	// model 是标签页当前选中的官网模型（models/<id> 形式），用于减少重复切模型操作
	model string
	// desiredModel 是本标签页最近请求期望使用的官网模型，在页面空闲时间内异步切换
	desiredModel string
	// unselectable 记录在该标签页模型选择面板中未找到的官网模型，避免后续请求反复打开面板
	unselectable map[string]bool
	// resetting 表示一轮对话结束后正在后台新开对话、空闲切模型或页面正在原标签页重新载入
	resetting bool
	// idlePrepTimer 与 idlePrepGen 在标签页就绪或后台清空后短暂静置且无新请求到来时触发后台空闲准备（按需切模型、预装常驻拦截与预悬停 Run）
	idlePrepTimer *time.Timer
	idlePrepGen   uint64
	// idlePrepCancel 在前台请求需要标签页时取消正在进行的后台空闲准备
	idlePrepCancel context.CancelFunc
	// idleCloseTimer 与 idleCloseGen 在并发多出的非主标签页持续空闲 extraTabIdleDelay 后关闭并回收该标签页
	idleCloseTimer *time.Timer
	idleCloseGen   uint64
	// runHovered 表示空闲准备或后台新开对话后指针已沿微弧悬停在 Run 按钮上
	runHovered bool
	// unsent 表示输入框或函数响应输入框中留有已粘贴、页面没有发出的输入，下一轮全选后粘贴，原本要 Rerun 时先开新对话
	unsent bool
	// awaitingFunctionUntil 为函数调用回答完成后保留本标签页等待客户端回传函数结果的截止时刻
	awaitingFunctionUntil time.Time
	// activeGen 是本标签页当前正在进行的 Generate 会话
	activeGen atomic.Pointer[generateSession]
}

// extraTabIdleDelay 为并发多出的非主标签页空闲后关闭回收的等待时长
var extraTabIdleDelay = 5 * time.Minute

// resetYield 是后台新开对话最多推迟的时长，其间到达的请求先在空白标签页上操作界面
// resetYieldTaken 是空白标签页被取走、请求的界面操作结束后再等的时长
const (
	resetYield      = 3 * time.Second
	resetYieldTaken = 100 * time.Millisecond
)

// stopExtraTabTimer 停止非主标签页尚未触发的空闲回收定时器；调用方持有 worker.mu
func stopExtraTabTimer(tab *chatTab) {
	tab.idleCloseGen++
	if tab.idleCloseTimer != nil {
		tab.idleCloseTimer.Stop()
		tab.idleCloseTimer = nil
	}
}

// scheduleExtraTabReclaim 在非主标签页空闲时安排关闭回收；调用方须持有 worker.mu
// 若仍在函数结果预留期内，则在预留到期后再等待 extraTabIdleDelay 回收
func (worker *Worker) scheduleExtraTabReclaim(tab *chatTab) {
	if worker.closed || worker.client == nil || tab == nil || tab.contextID == worker.contextID || len(worker.chats) <= 1 ||
		tab.busy || tab.resetting {
		return
	}
	stopExtraTabTimer(tab)
	delay := extraTabIdleDelay
	if remaining := time.Until(tab.awaitingFunctionUntil); remaining > 0 {
		delay += remaining
	}
	gen := tab.idleCloseGen
	tab.idleCloseTimer = time.AfterFunc(delay, func() {
		worker.reclaimExtraTab(tab, gen)
	})
}

// reclaimExtraTab 在定时器到期且该非主标签页仍空闲无在途请求时将其移出 chats、关闭标签页并触发一次内存回收
func (worker *Worker) reclaimExtraTab(tab *chatTab, gen uint64) {
	worker.mu.Lock()
	if worker.closed || worker.client == nil || tab.idleCloseGen != gen || tab.busy || tab.resetting ||
		tab.contextID == worker.contextID || len(worker.chats) <= 1 {
		worker.mu.Unlock()
		return
	}
	if use := worker.tabs[tab.contextID]; use != nil && use.requests > 0 {
		tab.idleCloseTimer = nil
		worker.mu.Unlock()
		return
	}
	idx := slices.Index(worker.chats, tab)
	if idx < 0 {
		tab.idleCloseTimer = nil
		worker.mu.Unlock()
		return
	}
	stopIdlePrepare(tab)
	tab.idleCloseTimer = nil
	worker.chats = slices.Delete(worker.chats, idx, idx+1)
	worker.clearSelectedLocked(tab.contextID)
	worker.syncReadyPages()
	worker.notifyChats()
	worker.mu.Unlock()
	if err := worker.closeTab(tab.contextID); err != nil {
		slog.Warn("关闭空闲多余 Camoufox 标签页失败", "context", tab.contextID, "error", err)
		return
	}
	if worker.options.Headless && !worker.options.liveView {
		go worker.minimizeMemory()
	}
}

// stopIdlePrepare 停止标签页上尚未触发或进行中的后台空闲准备；调用方持有 worker.mu
func stopIdlePrepare(tab *chatTab) {
	tab.idlePrepGen++
	if tab.idlePrepTimer != nil {
		tab.idlePrepTimer.Stop()
		tab.idlePrepTimer = nil
	}
	if tab.idlePrepCancel != nil {
		tab.idlePrepCancel()
		tab.idlePrepCancel = nil
	}
}

// chatAction 是一轮界面对话在标签页上的操作
type chatAction int

const (
	// chatContinue 在页面当前对话后输入提示词并点击 Run
	chatContinue chatAction = iota
	// chatNew 先点 New chat 并丢弃当前对话，再输入提示词并点击 Run
	chatNew
	// chatRerun 点击最后一轮的 Rerun
	chatRerun
)

func generateContents(body []byte) ([]json.RawMessage, error) {
	fields, ok := jsonscan.SplitArray(body)
	if !ok || len(fields) < 2 {
		var raw []json.RawMessage
		err := json.Unmarshal(body, &raw)
		return nil, fmt.Errorf("GenerateContent 正文缺少 contents: %v", err)
	}
	contents, ok := jsonscan.SplitArray(fields[1])
	if !ok {
		var raw []json.RawMessage
		err := json.Unmarshal(fields[1], &raw)
		return nil, fmt.Errorf("解析 GenerateContent contents: %w", err)
	}
	return contents, nil
}

// generateModel 返回 GenerateContent 正文的模型全名（models/<id>），无效时返回空串
func generateModel(body []byte) string {
	model, ok := jsonscan.FirstString(body)
	if !ok {
		return ""
	}
	return fullModelName(strings.TrimSpace(model))
}

func fullModelName(model string) string {
	if model == "" {
		return ""
	}
	if strings.HasPrefix(model, "models/") {
		return model
	}
	return "models/" + model
}

// shortModelName 去掉模型名的 models/ 前缀，与官网页面 URL 参数和模型列表 ID 一致
func shortModelName(model string) string {
	return strings.TrimPrefix(model, "models/")
}

const countTokensPath = "/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/CountTokens"

// contentRole 返回 wire 轮次 [parts, role] 的角色
func contentRole(content json.RawMessage) string {
	fields, ok := jsonscan.SplitArray(content)
	if !ok || len(fields) <= 1 {
		return ""
	}
	var role string
	_ = json.Unmarshal(fields[1], &role)
	return role
}

// contentText 返回 wire 轮次各 Part 去掉空字符后的非空文本以空格连接的结果
func contentText(content json.RawMessage) string {
	fields, ok := jsonscan.SplitArray(content)
	if !ok || len(fields) == 0 {
		return ""
	}
	rawParts, ok := jsonscan.SplitArray(fields[0])
	if !ok {
		return ""
	}
	values := make([]string, 0, len(rawParts))
	for _, rawPart := range rawParts {
		part, ok := jsonscan.SplitArray(rawPart)
		if !ok || len(part) <= 1 || bytes.Equal(part[1], []byte("null")) {
			continue
		}
		var text string
		if json.Unmarshal(part[1], &text) == nil {
			if text = strings.ReplaceAll(text, "\x00", ""); text != "" {
				values = append(values, text)
			}
		}
	}
	return strings.Join(values, " ")
}

// GeneratePrompt 返回 GenerateContent 正文最后一个轮次去掉空字符后的文本（官网输入框粘贴的提示词）
// 最后一个轮次不是带非空文本的 user 轮次时返回 false
func GeneratePrompt(body []byte) (string, bool) {
	contents, err := generateContents(body)
	if err != nil || len(contents) == 0 || contentRole(contents[len(contents)-1]) != "user" {
		return "", false
	}
	text := contentText(contents[len(contents)-1])
	return text, text != ""
}

func lastUserParts(body []byte) [][]json.RawMessage {
	contents, err := generateContents(body)
	if err != nil || len(contents) == 0 || contentRole(contents[len(contents)-1]) != "user" {
		return nil
	}
	turn, ok := jsonscan.SplitArray(contents[len(contents)-1])
	if !ok || len(turn) == 0 {
		return nil
	}
	rawParts, ok := jsonscan.SplitArray(turn[0])
	if !ok {
		return nil
	}
	parts := make([][]json.RawMessage, 0, len(rawParts))
	for _, rawPart := range rawParts {
		part, ok := jsonscan.SplitArray(rawPart)
		if !ok {
			return nil
		}
		parts = append(parts, part)
	}
	return parts
}

// GenerateAttachments 返回 GenerateContent 正文最后一个 user 轮次中
// 内联数据、Drive 文件与外部媒体 Part 的个数（官网输入框中加入的附件数）
func GenerateAttachments(body []byte) int {
	count := 0
	for _, part := range lastUserParts(body) {
		for _, index := range []int{2, 5, 6} {
			if len(part) > index && !bytes.Equal(part[index], []byte("null")) {
				count++
				break
			}
		}
	}
	return count
}

// GenerateFiles 返回 GenerateContent 正文最后一个 user 轮次中各 Drive 文件 Part 的文件 ID，顺序与正文相同
func GenerateFiles(body []byte) []string {
	var files []string
	for _, part := range lastUserParts(body) {
		var file []string
		if len(part) > 5 && json.Unmarshal(part[5], &file) == nil && len(file) > 0 {
			files = append(files, file[0])
		}
	}
	return files
}

// nextChatAction 按上一轮 contents 判断本轮界面操作：为空时直接输入，完全相同时 Rerun
// 在上一轮后恰追加 model 与 user 两轮时继续当前对话，其余情况先新开对话
func nextChatAction(previous, contents []json.RawMessage) chatAction {
	if previous == nil {
		return chatContinue
	}
	equal := func(left, right []json.RawMessage) bool {
		if len(left) != len(right) {
			return false
		}
		for index := range left {
			if !bytes.Equal(left[index], right[index]) {
				return false
			}
		}
		return true
	}
	if equal(previous, contents) {
		return chatRerun
	}
	if len(contents) == len(previous)+2 && equal(previous, contents[:len(previous)]) && contentRole(contents[len(previous)]) == "model" {
		return chatContinue
	}
	return chatNew
}

// StartsNewChat 返回页面上一次发出的对话 previous 之后要发出 contents 时是否先开新对话
func StartsNewChat(previous, contents []json.RawMessage) bool {
	return nextChatAction(previous, contents) == chatNew
}

// generateArmFunction 为下一次 Run 安装一次性钩子，拦截 makerSuite[page.key] 注入 digest 并挂载点击取消护栏
// 参数依次为页面对象、请求 ID、digest 与通道；取到 proof 后经通道发出 {sent: true, proof, refresh, compute}，失败时发出 {error}
// request.release 之后返回的 proof 不再通知通道；request.cancel 之后的下一次可信点击在捕获阶段整次拦下
const generateArmFunction = `(page, id, digest, emit) => {
  const makerSuite = window.default_MakerSuite;
  const request = {};
  (page.requests ||= new Map()).set(id, request);
  const guarded = ["pointerdown", "mousedown", "pointerup", "mouseup", "click"];
  let canceled = false, blocking = false, released = false;
  const unguard = () => guarded.forEach(type => removeEventListener(type, guard, true));
  const guard = event => {
    if (!event.isTrusted) return;
    if (event.type === "pointerdown") blocking = canceled;
    if (blocking) {
      event.preventDefault();
      event.stopImmediatePropagation();
    }
    if (event.type === "click") unguard();
  };
  guarded.forEach(type => addEventListener(type, guard, true));
  request.cancel = () => canceled = true;
  makerSuite[page.key] = function(service) {
    makerSuite[page.key] = page.original;
    request.started = true;
    const timing = (` + proofTimingFunction + `)(service);
    return page.original.call(this, service, digest).then(proof => {
      if (!released) {
        const {refresh, compute} = timing();
        emit(JSON.stringify({sent: true, proof, refresh, compute}));
      }
      page.requests?.delete(id);
      return proof;
    }, err => {
      if (!released) emit(JSON.stringify({error: String(err)}));
      page.requests?.delete(id);
      throw err;
    });
  };
  request.release = () => {
    released = true;
    unguard();
    if (makerSuite[page.key] !== page.original) makerSuite[page.key] = page.original;
    page.requests?.delete(id);
  };
}`

// chromeStreamBridgeFunction 在浏览器主窗口界面层一次性安装常驻 XPCOM 网络桥（window.__aistudioBridge）
//   - 页面载入监听（startLoad/endLoad）：采集目录 RPC、GenerateAccessToken、公共头、/generate_204 图片与前端主程序 URL
//   - 请求改写（http-on-modify-request）：替换已登记 GenerateContent 正文与伴随 CountTokens 模型名，
//     未登记或已取消的 GenerateContent 以 NS_BINDING_ABORTED 中止
//   - 响应转发（http-on-examine-*response）：经 nsIStreamListenerTee 与 nsIStreamConverterService 解压，
//     按 "streamId|payload" 流式推回 BiDi 通道
//   - 登录 Cookie（cookie-changed）：同一批变化合并为一次 "cookies|" 通知，每次响应都变的 SIDCC 除外
const chromeStreamBridgeFunction = `(emit, filterUcid) => {
  if (window.__aistudioBridge) return;
  const targetUcid = Number(filterUcid) || 0;
  const { NetUtil } = ChromeUtils.importESModule("resource://gre/modules/NetUtil.sys.mjs");
  const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
  const armedByContext = new Map();
  const boundByChannelId = new Map();
  const activeByStream = new Map();
  const pendingChannels = new Map();
  const readyBodies = new Map();
  const lastTailByContext = new Map();
  const countRewriteByContext = new Map();
  const loadWatch = new Map();
  const loadRespChannels = new Map();
  const loadRPCNames = new Set(["GetLoggingContext", "GetAiStudioBenefitTier", "ListModels"]);
  const statusErrorMessage = code => code === Cr.NS_BINDING_ABORTED
    ? "AbortError: The operation was aborted."
    : "NetworkError when attempting to fetch resource.";
  const bytesToBase64 = bytes => {
    if (typeof bytes.toBase64 === "function") return bytes.toBase64();
    let binary = "";
    for (let start = 0; start < bytes.length; start += 32768) {
      binary += String.fromCharCode(...bytes.subarray(start, start + 32768));
    }
    return btoa(binary);
  };
  const matchContextId = httpChannel => {
    try {
      const li = httpChannel.loadInfo;
      if (!li) return "";
      const bcId = li.browsingContextID || li.frameBrowsingContextID || li.topBrowsingContextID;
      if (!bcId) return "";
      const bc = BrowsingContext.get(bcId);
      if (!bc) return "";
      return NavigableManager.getIdForBrowsingContext(bc) || NavigableManager.getIdForBrowsingContext(bc.top) || "";
    } catch (_) {
      return "";
    }
  };
  const matchTopContextId = httpChannel => {
    try {
      const li = httpChannel.loadInfo;
      if (!li) return "";
      const bcId = li.topBrowsingContextID || li.browsingContextID || li.frameBrowsingContextID;
      if (!bcId) return "";
      const bc = BrowsingContext.get(bcId);
      if (!bc) return "";
      return NavigableManager.getIdForBrowsingContext(bc.top || bc) || NavigableManager.getIdForBrowsingContext(bc) || "";
    } catch (_) {
      return "";
    }
  };
  const channelKey = httpChannel => {
    try {
      return String(httpChannel.QueryInterface(Ci.nsIIdentifiableChannel).channelId);
    } catch (_) {
      try { return String(ChannelWrapper.get(httpChannel).id); } catch (_) { return ""; }
    }
  };
  const teeResponse = (httpChannel, encodingHeader, onChunk, onDone, onError) => {
    const state = {finished: false, pipe: null};
    const finishError = msg => {
      if (state.finished) return;
      state.finished = true;
      try { state.pipe?.outputStream?.close(); } catch (_) {}
      try { state.pipe?.inputStream?.close(); } catch (_) {}
      onError(msg);
    };
    const cancel = () => {
      state.finished = true;
      try { state.pipe?.outputStream?.close(); } catch (_) {}
      try { state.pipe?.inputStream?.close(); } catch (_) {}
    };
    try {
      const pipe = Cc["@mozilla.org/pipe;1"].createInstance(Ci.nsIPipe);
      pipe.init(true, true, 8192, 0xffffffff, null);
      state.pipe = pipe;
      let converter = null, activeReq = null, offset = 0, stopReceived = false, stopStatus = Cr.NS_OK, streamClosed = false;
      const emitSink = {
        QueryInterface: ChromeUtils.generateQI(["nsIStreamListener", "nsIRequestObserver"]),
        onStartRequest() {},
        onDataAvailable(request, inputStream, off, count) {
          if (count <= 0) return;
          const buf = NetUtil.readInputStream(inputStream, count);
          if (state.finished) return;
          onChunk(new Uint8Array(buf));
        },
        onStopRequest() {},
      };
      const maybeFinish = () => {
        if (state.finished || !stopReceived || !streamClosed) return;
        if (!Components.isSuccessCode(stopStatus)) {
          finishError(statusErrorMessage(stopStatus));
          return;
        }
        try { converter?.onStopRequest(activeReq, stopStatus); } catch (err) { finishError(String(err)); return; }
        state.finished = true;
        try { pipe.inputStream.close(); } catch (_) {}
        onDone();
      };
      const reader = {
        QueryInterface: ChromeUtils.generateQI(["nsIInputStreamCallback"]),
        onInputStreamReady() { drain(); },
      };
      const drain = () => {
        if (state.finished) return;
        const sink = converter || emitSink;
        for (;;) {
          let avail = -1;
          try { avail = pipe.inputStream.available(); } catch (_) { avail = -1; }
          if (avail > 0) {
            try { sink.onDataAvailable(activeReq, pipe.inputStream, offset, avail); } catch (err) { finishError(String(err)); return; }
            offset += avail;
            continue;
          }
          if (avail === 0) {
            pipe.inputStream.asyncWait(reader, 0, 0, Services.tm.mainThread);
            return;
          }
          streamClosed = true;
          maybeFinish();
          return;
        }
      };
      const tee = Cc["@mozilla.org/network/stream-listener-tee;1"].createInstance(Ci.nsIStreamListenerTee);
      const requestObserver = {
        QueryInterface: ChromeUtils.generateQI(["nsIRequestObserver"]),
        onStartRequest(request) {
          activeReq = request;
          const encodings = encodingHeader.split(",").map(s => s.trim().toLowerCase()).filter(s => s && s !== "identity");
          if (encodings.length > 0) {
            const scs = Cc["@mozilla.org/streamConverters;1"].getService(Ci.nsIStreamConverterService);
            let nextListener = emitSink;
            for (const rawEnc of encodings) {
              const enc = rawEnc === "x-gzip" ? "gzip" : rawEnc;
              converter = scs.asyncConvertData(enc, "uncompressed", nextListener, null);
              nextListener = converter;
            }
            converter?.onStartRequest(request, null);
          }
          drain();
        },
        onStopRequest(request, statusCode) {
          activeReq = request;
          stopReceived = true;
          stopStatus = statusCode;
          try { pipe.outputStream.close(); } catch (_) {}
          drain();
          if (!state.finished && !Components.isSuccessCode(statusCode)) {
            finishError(statusErrorMessage(statusCode));
          }
        },
      };
      const originalListener = httpChannel.QueryInterface(Ci.nsITraceableChannel).setNewListener(tee);
      tee.init(originalListener, pipe.outputStream, requestObserver);
    } catch (err) {
      finishError(String(err));
    }
    return {cancel};
  };
  const applyBodyBytes = (httpChannel, bin) => {
    const hi = httpChannel.QueryInterface(Ci.nsIHttpChannelInternal);
    const prevObservers = hi.requestObserversCalled;
    hi.requestObserversCalled = false;
    try {
      const up = httpChannel.QueryInterface(Ci.nsIUploadChannel2);
      const stream = Cc["@mozilla.org/io/string-input-stream;1"].createInstance(Ci.nsIStringInputStream);
      stream.setByteStringData(bin);
      up.explicitSetUploadStream(stream, null, -1, httpChannel.requestMethod, false);
      httpChannel.setRequestHeader("Content-Length", String(bin.length), false);
    } finally {
      hi.requestObserversCalled = prevObservers;
    }
  };
  const readUploadBody = httpChannel => {
    let stream;
    try { stream = httpChannel.QueryInterface(Ci.nsIUploadChannel).uploadStream; } catch (_) { return null; }
    if (!stream) return null;
    let seekable = null;
    try { seekable = stream.QueryInterface(Ci.nsISeekableStream); } catch (_) {}
    let pos = 0;
    if (seekable) {
      try { pos = seekable.tell(); seekable.seek(Ci.nsISeekableStream.NS_SEEK_SET, 0); } catch (_) {}
    }
    let raw = "";
    try {
      const avail = stream.available();
      if (avail > 0) {
        const bis = Cc["@mozilla.org/binaryinputstream;1"].createInstance(Ci.nsIBinaryInputStream);
        bis.setInputStream(stream);
        raw = bis.readBytes(avail);
      }
    } finally {
      if (seekable) {
        try { seekable.seek(Ci.nsISeekableStream.NS_SEEK_SET, pos); } catch (_) {}
      }
    }
    const sep = raw.indexOf("\r\n\r\n");
    if (sep >= 0 && !raw.startsWith("[") && raw.slice(0, sep).toLowerCase().includes("content-type:")) {
      return raw.slice(sep + 4);
    }
    return raw;
  };
  const parseUploadFields = bin => {
    if (!bin) return null;
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    try {
      const fields = JSON.parse(new TextDecoder().decode(bytes));
      return Array.isArray(fields) ? fields : null;
    } catch (_) {
      return null;
    }
  };
  const b64urlAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";
  const makeResponseId = () => {
    const rnd = new Uint8Array(46);
    crypto.getRandomValues(rnd);
    let a = "", b = "";
    for (let i = 0; i < 23; i++) a += b64urlAlphabet[rnd[i] & 63];
    for (let i = 23; i < 46; i++) b += b64urlAlphabet[rnd[i] & 63];
    return "v1_" + btoa("\x0a\x17" + a + "\x12\x17" + b).replace(/=+$/, "");
  };
  const extractBalancedArray = (text, endIdx) => {
    if (endIdx < 0 || text[endIdx] !== "]") return null;
    let depth = 0, inStr = false, esc = false;
    for (let i = endIdx; i >= 0; i--) {
      const ch = text[i];
      if (inStr) {
        if (ch === '"' && !esc) {
          let slashes = 0;
          for (let j = i - 1; j >= 0 && text[j] === "\\"; j--) slashes++;
          if ((slashes & 1) === 0) inStr = false;
        }
        continue;
      }
      if (ch === '"') { inStr = true; continue; }
      if (ch === "]") depth++;
      else if (ch === "[") {
        depth--;
        if (depth === 0) {
          try {
            const parsed = JSON.parse(text.slice(i, endIdx + 1));
            return Array.isArray(parsed) ? parsed : null;
          } catch (_) {
            return null;
          }
        }
      }
    }
    return null;
  };
  const extractResponseTailMeta = text => {
    let timing = null;
    const timingMarker = text.lastIndexOf(",[null,null,null,[");
    if (timingMarker >= 0) {
      let depth = 0, inStr = false;
      for (let i = timingMarker + 1; i < text.length; i++) {
        const ch = text[i];
        if (inStr) {
          if (ch === "\\") { i++; continue; }
          if (ch === '"') inStr = false;
          continue;
        }
        if (ch === '"') { inStr = true; continue; }
        if (ch === "[") depth++;
        else if (ch === "]") {
          depth--;
          if (depth === 0) {
            try {
              const parsed = JSON.parse(text.slice(timingMarker + 1, i + 1));
              if (Array.isArray(parsed) && parsed.length === 4 && Array.isArray(parsed[3]) && parsed[3].length >= 3) {
                timing = parsed[3];
              }
            } catch (_) {}
            break;
          }
        }
      }
    }
    let usage = null;
    const idMarker = text.lastIndexOf(',null,null,null,null,"v1_');
    if (idMarker > 0) {
      usage = extractBalancedArray(text, idMarker - 1);
    }
    return usage || timing ? {usage, timing} : null;
  };
  const buildContinuationEndBody = ctxId => {
    const meta = lastTailByContext.get(ctxId);
    let promptTokens = 0;
    if (meta && Array.isArray(meta.usage)) {
      if (typeof meta.usage[2] === "number" && meta.usage[2] > 0) promptTokens = meta.usage[2];
      else if (typeof meta.usage[0] === "number" && meta.usage[0] > 0) promptTokens = meta.usage[0];
    }
    const usage = [promptTokens, null, promptTokens, null, [[1, promptTokens]]];
    const chunks = [
      [[[[[[null, ""]], "model"], 1]], null, usage, null, null, null, null, makeResponseId()],
    ];
    if (meta && Array.isArray(meta.timing) && meta.timing.length >= 3) {
      chunks.push([null, null, null, [String(Date.now() * 1000), meta.timing[1], meta.timing[2]]]);
    }
    return JSON.stringify([chunks]);
  };
  const replyContinuationEnd = (ctxId, httpChannel) => {
    const replaced = Cc["@mozilla.org/network/replaced-http-response;1"].createInstance(Ci.nsIReplacedHttpResponse);
    replaced.responseStatus = 200;
    replaced.responseStatusText = "OK";
    replaced.responseBody = buildContinuationEndBody(ctxId);
    replaced.setResponseHeader("Content-Type", "application/json+protobuf; charset=UTF-8", false);
    replaced.setResponseHeader("Access-Control-Allow-Origin", "https://aistudio.google.com", false);
    replaced.setResponseHeader("Access-Control-Allow-Credentials", "true", false);
    replaced.setResponseHeader("Cache-Control", "private", false);
    httpChannel.QueryInterface(Ci.nsIHttpChannelInternal).setResponseOverride(replaced);
  };
  const rewriteCountModel = (bin, targetModel) => {
    if (!bin || !targetModel) return null;
    const fields = parseUploadFields(bin);
    if (!fields || fields.length === 0 || typeof fields[0] !== "string" || !fields[0].startsWith("models/")) {
      return null;
    }
    let changed = false;
    if (fields[0] !== targetModel) {
      fields[0] = targetModel;
      changed = true;
    }
    if (fields.length > 2 && Array.isArray(fields[2]) && fields[2].length > 0 && typeof fields[2][0] === "string" && fields[2][0].startsWith("models/") && fields[2][0] !== targetModel) {
      fields[2][0] = targetModel;
      changed = true;
    }
    if (!changed) return null;
    const encoded = new TextEncoder().encode(JSON.stringify(fields));
    let out = "";
    for (let start = 0; start < encoded.length; start += 32768) {
      out += String.fromCharCode(...encoded.subarray(start, start + 32768));
    }
    return out;
  };
  const observer = {
    observe(subject, topic) {
      let httpChannel;
      try { httpChannel = subject.QueryInterface(Ci.nsIHttpChannel); } catch (_) { return; }
      if (targetUcid > 0 && (httpChannel.loadInfo?.originAttributes?.userContextId || 0) !== targetUcid) return;
      if (topic === "http-on-modify-request") {
        let filePath = "";
        try { filePath = httpChannel.URI.filePath; } catch (_) { return; }
        if (loadWatch.size > 0) {
          let host = "";
          try { host = httpChannel.URI.asciiHost.toLowerCase(); } catch (_) {}
          if (httpChannel.requestMethod === "POST" && host === "alkalimakersuite-pa.clients6.google.com") {
            const ctxId = matchTopContextId(httpChannel);
            const watch = ctxId ? loadWatch.get(ctxId) : null;
            if (watch) {
              if (!watch.headersSent) {
                let visitId = "";
                try { visitId = httpChannel.getRequestHeader("x-aistudio-visit-id"); } catch (_) {}
                if (visitId) {
                  const hdrs = {};
                  try {
                    httpChannel.visitRequestHeaders({
                      visitHeader(name, value) {
                        if (name) hdrs[name.toLowerCase()] = value;
                      },
                    });
                  } catch (_) {}
                  watch.headersSent = true;
                  emit("load|" + ctxId + "|" + JSON.stringify({headers: hdrs}));
                }
              }
              if (filePath === "` + accessTokenPath + `") {
                const key = channelKey(httpChannel);
                if (key) loadRespChannels.set(key, {ctxId, kind: "accessToken"});
              } else {
                const base = filePath.slice(filePath.lastIndexOf("/") + 1);
                if (loadRPCNames.has(base)) {
                  const key = channelKey(httpChannel);
                  if (key) loadRespChannels.set(key, {ctxId, kind: "rpc", name: base});
                }
              }
            }
          } else if (host === "aistudio.google.com" && (filePath === "/generate_204" || filePath.endsWith("/generate_204"))) {
            const ctxId = matchTopContextId(httpChannel);
            const watch = ctxId ? loadWatch.get(ctxId) : null;
            if (watch && !watch.imageSent) {
              const key = channelKey(httpChannel);
              if (key) loadRespChannels.set(key, {ctxId, kind: "image"});
            }
          } else if (host === "www.gstatic.com" && filePath.includes("/boq-makersuite/_/js/") && filePath.endsWith("/m=_b")) {
            const ctxId = matchTopContextId(httpChannel);
            const watch = ctxId ? loadWatch.get(ctxId) : null;
            if (watch && !watch.bundleSent) {
              const key = channelKey(httpChannel);
              if (key) loadRespChannels.set(key, {ctxId, kind: "bundle", url: httpChannel.URI.spec});
            }
          }
        }
        if (httpChannel.requestMethod !== "POST") return;
        if (filePath.endsWith("` + generateContentPath + `")) {
          let contentType = "";
          try { contentType = httpChannel.getRequestHeader("Content-Type"); } catch (_) {}
          const directAt = contentType.indexOf("` + directGenerateMark + `");
          if (directAt >= 0) {
            httpChannel.setRequestHeader("Content-Type", contentType.slice(0, directAt), false);
            return;
          }
          const ctxId = matchContextId(httpChannel);
          if (!ctxId) return;
          const streamId = armedByContext.get(ctxId);
          if (!streamId) {
            replyContinuationEnd(ctxId, httpChannel);
            return;
          }
          armedByContext.delete(ctxId);
          const key = channelKey(httpChannel);
          if (!key) {
            readyBodies.delete(streamId);
            try { httpChannel.cancel(Cr.NS_BINDING_ABORTED); } catch (_) {}
            emit(streamId + "|" + JSON.stringify({error: "缺少网络请求标识"}));
            return;
          }
          const ready = readyBodies.get(streamId);
          if (ready !== undefined) {
            readyBodies.delete(streamId);
            try {
              applyBodyBytes(httpChannel, atob(ready));
            } catch (err) {
              try { httpChannel.cancel(Cr.NS_BINDING_ABORTED); } catch (_) {}
              emit(streamId + "|" + JSON.stringify({error: "替换请求正文失败: " + String(err)}));
              return;
            }
            boundByChannelId.set(key, {streamId, ctxId, channel: httpChannel});
            emit(streamId + "|" + JSON.stringify({sent: true}));
          } else {
            boundByChannelId.set(key, {streamId, ctxId, channel: httpChannel});
            httpChannel.suspend();
            pendingChannels.set(streamId, {channel: httpChannel, key});
          }
          return;
        }
        if (countRewriteByContext.size > 0 && filePath.endsWith("` + countTokensPath + `")) {
          const ctxId = matchContextId(httpChannel);
          if (!ctxId) return;
          const rule = countRewriteByContext.get(ctxId);
          if (!rule) return;
          countRewriteByContext.delete(ctxId);
          if (Date.now() > rule.until) return;
          try {
            const raw = readUploadBody(httpChannel);
            const rewritten = rewriteCountModel(raw, rule.model);
            if (rewritten !== null) {
              applyBodyBytes(httpChannel, rewritten);
            }
          } catch (_) {}
        }
        return;
      }
      if (boundByChannelId.size === 0 && loadRespChannels.size === 0) return;
      const key = channelKey(httpChannel);
      if (!key) return;
      const loadEntry = loadRespChannels.get(key);
      if (loadEntry) {
        loadRespChannels.delete(key);
        const watch = loadWatch.get(loadEntry.ctxId);
        if (!watch) return;
        if (loadEntry.kind === "image") {
          watch.imageSent = true;
          emit("load|" + loadEntry.ctxId + "|" + JSON.stringify({image: true}));
          return;
        }
        if (loadEntry.kind === "bundle") {
          if (topic !== "http-on-stop-request") {
            watch.bundleSent = true;
            emit("load|" + loadEntry.ctxId + "|" + JSON.stringify({bundle: loadEntry.url}));
          }
          return;
        }
        if (topic === "http-on-stop-request") return;
        let status = 0;
        try { status = httpChannel.responseStatus; } catch (_) {}
        if (loadEntry.kind === "accessToken" && status !== 200) {
          emit("load|" + loadEntry.ctxId + "|" + JSON.stringify({accessTokenStatus: status}));
          return;
        }
        let encodingHeader = "";
        try {
          httpChannel.visitResponseHeaders({
            visitHeader(name, value) {
              if (name.toLowerCase() === "content-encoding") {
                encodingHeader = encodingHeader ? encodingHeader + "," + value : value;
              }
            },
          });
        } catch (_) {}
        const chunks = [];
        teeResponse(
          httpChannel,
          encodingHeader,
          bytes => chunks.push(bytes),
          () => {
            if (!loadWatch.has(loadEntry.ctxId)) return;
            let total = 0;
            for (const c of chunks) total += c.length;
            const merged = new Uint8Array(total);
            let pos = 0;
            for (const c of chunks) { merged.set(c, pos); pos += c.length; }
            const b64 = bytesToBase64(merged);
            if (loadEntry.kind === "rpc") {
              emit("load|" + loadEntry.ctxId + "|" + JSON.stringify({rpc: loadEntry.name, bodyB64: b64}));
            } else {
              emit("load|" + loadEntry.ctxId + "|" + JSON.stringify({accessTokenStatus: 200, accessTokenBodyB64: b64}));
            }
          },
          () => {},
        );
        return;
      }
      const bound = boundByChannelId.get(key);
      if (!bound) return;
      const streamId = bound.streamId;
      boundByChannelId.delete(key);
      const send = payload => emit(streamId + "|" + payload);
      if (topic === "http-on-stop-request") {
        const code = httpChannel.status || 0;
        send(JSON.stringify({error: Components.isSuccessCode(code) ? "NetworkError: response ended without headers." : statusErrorMessage(code)}));
        return;
      }
      const headers = [];
      let encodingHeader = "";
      try {
        httpChannel.visitResponseHeaders({
          visitHeader(name, value) {
            const lower = name.toLowerCase();
            if (lower === "content-encoding") {
              encodingHeader = encodingHeader ? encodingHeader + "," + value : value;
              return;
            }
            if (lower === "content-length") return;
            headers.push([name, value]);
          },
        });
      } catch (_) {}
      let status = 0;
      try { status = httpChannel.responseStatus; } catch (_) {}
      send(JSON.stringify({status, headers}));
      const tailChunks = [];
      let tailBytes = 0;
      const handle = teeResponse(
        httpChannel,
        encodingHeader,
        bytes => {
          tailChunks.push(bytes);
          tailBytes += bytes.length;
          while (tailBytes > 4096 && tailChunks.length > 1) {
            tailBytes -= tailChunks.shift().length;
          }
          send(bytesToBase64(bytes));
        },
        () => {
          activeByStream.delete(streamId);
          if (tailBytes > 0 && bound.ctxId) {
            const merged = new Uint8Array(tailBytes);
            let pos = 0;
            for (const c of tailChunks) { merged.set(c, pos); pos += c.length; }
            const tailSlice = merged.length > 4096 ? merged.subarray(merged.length - 4096) : merged;
            const meta = extractResponseTailMeta(new TextDecoder("utf-8", {fatal: false}).decode(tailSlice));
            if (meta) lastTailByContext.set(bound.ctxId, meta);
          }
          send(JSON.stringify({done: true}));
        },
        msg => {
          activeByStream.delete(streamId);
          send(JSON.stringify({error: msg}));
        },
      );
      activeByStream.set(streamId, handle);
    },
  };
  const bridgeTopics = [
    "http-on-modify-request",
    "http-on-examine-response",
    "http-on-examine-cached-response",
    "http-on-examine-merged-response",
    "http-on-stop-request",
  ];
  for (const t of bridgeTopics) Services.obs.addObserver(observer, t);
  let cookiesQueued = false;
  const cookieObserver = {
    observe(subject) {
      const cookie = subject?.QueryInterface(Ci.nsICookieNotification).cookie;
      if (!cookie || cookiesQueued || (cookie.originAttributes.userContextId || 0) !== targetUcid) return;
      if (!cookie.name.includes("SID") || cookie.name.endsWith("SIDCC")) return;
      cookiesQueued = true;
      Services.tm.dispatchToMainThread(() => {
        cookiesQueued = false;
        if (!destroyed) emit("cookies|");
      });
    },
  };
  Services.obs.addObserver(cookieObserver, "cookie-changed");
  let destroyed = false;
  const destroy = () => {
    if (destroyed) return;
    destroyed = true;
    for (const t of bridgeTopics) {
      try { Services.obs.removeObserver(observer, t); } catch (_) {}
    }
    try { Services.obs.removeObserver(cookieObserver, "cookie-changed"); } catch (_) {}
    lastTailByContext.clear();
    delete window.__aistudioBridge;
  };
  window.addEventListener("unload", destroy, { once: true });
  window.__aistudioBridge = {
    destroy,
    startLoad(contextId) {
      loadWatch.set(String(contextId), {headersSent: false, bundleSent: false, imageSent: false});
    },
    endLoad(contextId) {
      const ctx = String(contextId);
      loadWatch.delete(ctx);
      for (const [k, v] of loadRespChannels) {
        if (v.ctxId === ctx) loadRespChannels.delete(k);
      }
    },
    armContext(contextId, streamId, countModel, countTtlMs) {
      const ctx = String(contextId), sid = String(streamId);
      readyBodies.delete(sid);
      armedByContext.set(ctx, sid);
      const model = String(countModel || "");
      if (model) {
        countRewriteByContext.set(ctx, {model, until: Date.now() + Number(countTtlMs || 0)});
      } else {
        countRewriteByContext.delete(ctx);
      }
    },
    deliverBody(streamId, b64) {
      const sid = String(streamId);
      const pending = pendingChannels.get(sid);
      if (pending) {
        pendingChannels.delete(sid);
        try {
          applyBodyBytes(pending.channel, atob(String(b64)));
        } catch (err) {
          boundByChannelId.delete(pending.key);
          try { pending.channel.cancel(Cr.NS_BINDING_ABORTED); } catch (_) {}
          try { pending.channel.resume(); } catch (_) {}
          throw err;
        }
        emit(sid + "|" + JSON.stringify({sent: true}));
        pending.channel.resume();
        return "resumed";
      }
      for (const value of armedByContext.values()) {
        if (value === sid) {
          readyBodies.set(sid, String(b64));
          return "queued";
        }
      }
      return "canceled";
    },
    unarm(contextId, streamId) {
      const ctx = String(contextId), sid = String(streamId);
      if (armedByContext.get(ctx) === sid) armedByContext.delete(ctx);
      countRewriteByContext.delete(ctx);
      readyBodies.delete(sid);
      const pending = pendingChannels.get(sid);
      if (pending) {
        pendingChannels.delete(sid);
        boundByChannelId.delete(pending.key);
        try { pending.channel.cancel(Cr.NS_BINDING_ABORTED); } catch (_) {}
        try { pending.channel.resume(); } catch (_) {}
      }
      for (const [k, v] of boundByChannelId) {
        if (v.streamId === sid) {
          boundByChannelId.delete(k);
        }
      }
      const st = activeByStream.get(sid);
      if (st) {
        activeByStream.delete(sid);
        st.cancel();
      }
    },
  };
}`

const (
	chromeBridgeStartLoadFunction   = `contextId => window.__aistudioBridge?.startLoad(contextId)`
	chromeBridgeEndLoadFunction     = `contextId => window.__aistudioBridge?.endLoad(contextId)`
	chromeBridgeArmFunction         = `(contextId, streamId, countModel, countTtlMs) => window.__aistudioBridge?.armContext(contextId, streamId, countModel, countTtlMs)`
	chromeBridgeDeliverBodyFunction = `(streamId, b64) => window.__aistudioBridge ? window.__aistudioBridge.deliverBody(streamId, b64) : "missing"`
	chromeBridgeUnarmFunction       = `(contextId, streamId) => window.__aistudioBridge?.unarm(contextId, streamId)`
)

// bridgeStream 聚合主窗口流式桥为单次 Generate 转发的响应通道与发出确认通道
type bridgeStream struct {
	channel *bidiChannel
	sentAck chan string
}

// ensureChromeStreamBridge 一次性在当前账户窗口界面层安装常驻流式响应桥并启动单通道分发协程
func (worker *Worker) ensureChromeStreamBridge(ctx context.Context) error {
	worker.mu.Lock()
	if worker.chromeBridgeReady {
		worker.mu.Unlock()
		return nil
	}
	worker.mu.Unlock()
	worker.bridgeInitMu.Lock()
	defer worker.bridgeInitMu.Unlock()
	worker.mu.Lock()
	if worker.chromeBridgeReady {
		worker.mu.Unlock()
		return nil
	}
	worker.mu.Unlock()
	if _, err := worker.ensureChromeChannel(ctx); err != nil {
		return err
	}
	bridgeChID := "bridge:" + rand.Text()
	bridgeCh, err := worker.client.openChannel(bridgeChID)
	if err != nil {
		return fmt.Errorf("打开主窗口流式响应桥通道: %w", err)
	}
	if _, err := worker.chromeCallFunction(ctx, chromeStreamBridgeFunction, bidiChannelArgument(bridgeChID), int(worker.userContextID)); err != nil {
		worker.client.closeChannel(bridgeChID)
		return fmt.Errorf("安装主窗口流式响应桥: %w", err)
	}
	bridgeCtx, cancel := context.WithCancelCause(context.Background())
	worker.bridgeMu.Lock()
	if worker.bridgeStreams == nil {
		worker.bridgeStreams = make(map[string]*bridgeStream)
	}
	worker.bridgeCancel = cancel
	worker.bridgeMu.Unlock()
	worker.mu.Lock()
	worker.chromeBridgeReady = true
	worker.chromeBridgeChID = bridgeChID
	worker.mu.Unlock()
	go func() {
		for {
			raw, err := bridgeCh.next(bridgeCtx)
			if err != nil {
				if bridgeCtx.Err() != nil {
					err = context.Cause(bridgeCtx)
				}
				worker.bridgeMu.Lock()
				for _, entry := range worker.bridgeStreams {
					select {
					case entry.sentAck <- err.Error():
					default:
					}
					entry.channel.finish(err)
				}
				worker.bridgeMu.Unlock()
				return
			}
			sid, payload, ok := strings.Cut(raw, "|")
			if !ok {
				continue
			}
			if sid == "cookies" {
				worker.reportCookies()
				continue
			}
			if sid == "load" {
				if ctxID, body, ok := strings.Cut(payload, "|"); ok {
					worker.client.applyBridgeLoadEvent(ctxID, body)
				}
				continue
			}
			worker.bridgeMu.Lock()
			entry := worker.bridgeStreams[sid]
			worker.bridgeMu.Unlock()
			if entry == nil {
				continue
			}
			if payload == `{"sent":true}` {
				select {
				case entry.sentAck <- "":
				default:
				}
				continue
			}
			if strings.HasPrefix(payload, `{"error":`) {
				var msg protectedMessage
				if json.Unmarshal([]byte(payload), &msg) == nil && msg.Error != "" {
					select {
					case entry.sentAck <- msg.Error:
					default:
					}
				}
			}
			entry.channel.push(payload)
		}
	}()
	return nil
}

func (worker *Worker) stopChromeStreamBridge() {
	worker.bridgeMu.Lock()
	cancel := worker.bridgeCancel
	worker.bridgeCancel = nil
	worker.bridgeMu.Unlock()
	worker.mu.Lock()
	reason := worker.closedReason
	worker.mu.Unlock()
	if cancel != nil {
		cancel(reason)
	}
	worker.mu.Lock()
	chID := worker.chromeBridgeChID
	chromeCtxID := worker.chromeCtxID
	wasReady := worker.chromeBridgeReady
	client := worker.client
	host := worker.host
	worker.chromeBridgeChID = ""
	worker.chromeBridgeReady = false
	worker.mu.Unlock()
	if wasReady && chromeCtxID != "" && client != nil && (host == nil || host.alive()) {
		destroyCtx, cancelDestroy := context.WithTimeout(context.Background(), time.Second)
		_, _ = client.evaluate(destroyCtx, chromeCtxID, "window.__aistudioBridge?.destroy?.()")
		cancelDestroy()
	}
	if chID != "" && client != nil {
		client.closeChannel(chID)
	}
}

func (worker *Worker) openBridgeStream(streamID string) *bridgeStream {
	entry := &bridgeStream{
		channel: &bidiChannel{notify: make(chan struct{}, 1)},
		sentAck: make(chan string, 1),
	}
	worker.bridgeMu.Lock()
	if worker.bridgeStreams == nil {
		worker.bridgeStreams = make(map[string]*bridgeStream)
	}
	worker.bridgeStreams[streamID] = entry
	worker.bridgeMu.Unlock()
	return entry
}

func (worker *Worker) closeBridgeStream(streamID string) {
	worker.bridgeMu.Lock()
	delete(worker.bridgeStreams, streamID)
	worker.bridgeMu.Unlock()
}

// notifyGenRoute 唤醒等待同一标签页 GenerateContent 路由槽释放的协程；调用方持有 genRouteMu
func (worker *Worker) notifyGenRoute() {
	if worker.genRouteChanged != nil {
		close(worker.genRouteChanged)
		worker.genRouteChanged = nil
	}
}

// acquireArmedGenerate 等待标签页上正在进行的 SendProtected(GenerateContent) 结束后登记界面 Generate 占用
func (worker *Worker) acquireArmedGenerate(ctx context.Context, contextID string) error {
	for {
		worker.genRouteMu.Lock()
		if worker.directGen[contextID] == 0 {
			if worker.armedGen == nil {
				worker.armedGen = make(map[string]bool)
			}
			worker.armedGen[contextID] = true
			worker.genRouteMu.Unlock()
			return nil
		}
		if worker.genRouteChanged == nil {
			worker.genRouteChanged = make(chan struct{})
		}
		changed := worker.genRouteChanged
		worker.genRouteMu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (worker *Worker) releaseArmedGenerate(contextID string) {
	worker.genRouteMu.Lock()
	if worker.armedGen[contextID] {
		delete(worker.armedGen, contextID)
		worker.notifyGenRoute()
	}
	worker.genRouteMu.Unlock()
}

// enterDirectGenerate 等待标签页上在途的界面 Generate 发出后登记 SendProtected(GenerateContent)，返回幂等释放函数
func (worker *Worker) enterDirectGenerate(ctx context.Context, contextID string) (func(), error) {
	for {
		worker.genRouteMu.Lock()
		if !worker.armedGen[contextID] {
			if worker.directGen == nil {
				worker.directGen = make(map[string]int)
			}
			worker.directGen[contextID]++
			worker.genRouteMu.Unlock()
			break
		}
		if worker.genRouteChanged == nil {
			worker.genRouteChanged = make(chan struct{})
		}
		changed := worker.genRouteChanged
		worker.genRouteMu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			worker.genRouteMu.Lock()
			if worker.directGen[contextID] <= 1 {
				delete(worker.directGen, contextID)
			} else {
				worker.directGen[contextID]--
			}
			worker.notifyGenRoute()
			worker.genRouteMu.Unlock()
		})
	}, nil
}

// countTokensRewriteWindow 是未切 UI 模型时在浏览器桥内保留伴随 CountTokens 模型改写的有效期
const countTokensRewriteWindow = 2 * time.Minute

// generateSession 管理单轮界面 Generate 的 proof 通道、正文替换交付与流接收通道
type generateSession struct {
	worker          *Worker
	tab             *chatTab
	requestID       string
	proofChannelID  string
	streamChannelID string
	proofChannel    *bidiChannel
	streamChannel   *bidiChannel
	sentAck         chan string
	targetModel     string
	turn            GenerateTurn

	proofCancel context.CancelFunc
	sentCh      chan protectedMessage
	delivering  atomic.Bool

	mu          sync.Mutex
	bridgeArmed bool
}

func newGenerateSession(worker *Worker, tab *chatTab, requestID string, turn GenerateTurn) (*generateSession, error) {
	proofChannelID := requestID + ":proof"
	proofChannel, err := worker.client.openChannel(proofChannelID)
	if err != nil {
		return nil, err
	}
	bridge := worker.openBridgeStream(requestID)
	proofCtx, proofCancel := context.WithCancel(context.Background())
	session := &generateSession{
		worker:          worker,
		tab:             tab,
		requestID:       requestID,
		proofChannelID:  proofChannelID,
		streamChannelID: requestID,
		proofChannel:    proofChannel,
		streamChannel:   bridge.channel,
		sentAck:         bridge.sentAck,
		targetModel:     generateModel(turn.Body),
		turn:            turn,
		proofCancel:     proofCancel,
		sentCh:          make(chan protectedMessage, 1),
	}
	go func() {
		failSent := func(msg protectedMessage) {
			session.unwatchResponse()
			select {
			case session.sentCh <- msg:
			default:
			}
		}
		msg, err := readProtectedMessage(proofCtx, proofChannel)
		if err != nil {
			if proofCtx.Err() == nil {
				failSent(protectedMessage{Error: err.Error()})
			}
			return
		}
		if msg.Error != "" {
			failSent(msg)
			return
		}
		encodedProof, marshalErr := json.Marshal(msg.Proof)
		if marshalErr != nil {
			failSent(protectedMessage{Error: fmt.Sprintf("编码 proof 失败: %v", marshalErr)})
			return
		}
		head := session.turn.Body[:session.turn.ProofStart]
		tail := session.turn.Body[session.turn.ProofEnd:]
		replaced := make([]byte, 0, len(head)+len(encodedProof)+len(tail))
		replaced = append(replaced, head...)
		replaced = append(replaced, encodedProof...)
		replaced = append(replaced, tail...)
		b64 := base64.StdEncoding.EncodeToString(replaced)
		session.delivering.Store(true)
		deliverCtx, cancelDeliver := context.WithTimeout(proofCtx, 10*time.Second)
		res, deliverErr := worker.chromeCallFunction(deliverCtx, chromeBridgeDeliverBodyFunction, session.streamChannelID, b64)
		cancelDeliver()
		if deliverErr != nil {
			if proofCtx.Err() == nil {
				failSent(protectedMessage{Error: fmt.Sprintf("交付替换正文失败: %v", deliverErr)})
			}
			return
		}
		status, _ := res["value"].(string)
		switch status {
		case "canceled":
			return
		case "missing":
			failSent(protectedMessage{Error: "浏览器流式响应桥未安装"})
			return
		case "resumed":
			msg.Sent = true
			select {
			case session.sentCh <- msg:
			default:
			}
			return
		}
		select {
		case ackErr := <-session.sentAck:
			if ackErr != "" {
				failSent(protectedMessage{Error: ackErr})
				return
			}
			msg.Sent = true
			select {
			case session.sentCh <- msg:
			default:
			}
		case <-proofCtx.Done():
		}
	}()
	return session, nil
}

// unwatchResponse 清理浏览器主窗口流式桥中本轮登记的上下文监听、挂起请求与活动流
func (session *generateSession) unwatchResponse() {
	session.mu.Lock()
	armed := session.bridgeArmed
	session.bridgeArmed = false
	session.mu.Unlock()
	if !armed {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = session.worker.chromeCallFunction(ctx, chromeBridgeUnarmFunction, session.tab.contextID, session.streamChannelID)
	session.worker.releaseArmedGenerate(session.tab.contextID)
}

func (session *generateSession) abort() {
	session.proofCancel()
	session.worker.client.closeChannel(session.proofChannelID)
	session.worker.closeBridgeStream(session.streamChannelID)
	session.unwatchResponse()
}

func (session *generateSession) closeProof() {
	session.proofCancel()
	session.worker.client.closeChannel(session.proofChannelID)
}

// generateResponseBody 读取浏览器主窗口界面层流式转发的明文响应正文，检测函数调用标记并在关闭时释放标签页与延迟降帧
type generateResponseBody struct {
	ctx     context.Context
	cancel  context.CancelFunc
	session *generateSession
	stop    func() error
	release func(completed, call bool)

	// mu 保护其后各字段
	mu sync.Mutex
	responseChunks
	closed bool
}

func (body *generateResponseBody) Read(target []byte) (int, error) {
	body.mu.Lock()
	defer body.mu.Unlock()
	if body.closed {
		return 0, io.ErrClosedPipe
	}
	for len(body.buffer) == 0 && !body.done {
		value, err := body.session.streamChannel.next(body.ctx)
		if err := body.ctx.Err(); err != nil {
			return 0, err
		}
		if err != nil {
			body.done = true
			body.session.unwatchResponse()
			body.session.worker.closeBridgeStream(body.session.streamChannelID)
			return 0, err
		}
		if !strings.HasPrefix(value, "{") {
			if err := body.decode(value); err != nil {
				return 0, err
			}
			continue
		}
		err = body.control(value)
		if body.done {
			body.session.worker.closeBridgeStream(body.session.streamChannelID)
		}
		if err != nil {
			return 0, err
		}
	}
	return body.take(target)
}

func (body *generateResponseBody) Close() error {
	body.cancel()
	body.mu.Lock()
	if body.closed {
		body.mu.Unlock()
		return nil
	}
	body.closed = true
	done, completed, call := body.done, body.completed, body.call
	body.mu.Unlock()
	if body.release != nil {
		defer body.release(completed, call)
	}
	if done {
		return nil
	}
	body.session.unwatchResponse()
	body.session.worker.closeBridgeStream(body.session.streamChannelID)
	if body.stop != nil {
		return body.stop()
	}
	return nil
}

const generateCancelFunction = `(page, id) => page.requests?.get(id)?.cancel()`

// Generate 在标签页界面运行一轮 GenerateContent
// 页面应用自己取 proof、构造请求头并发出请求，发送时正文换成 turn 的正文
// 最后一个 user 轮次是函数结果时，在最后一轮是其所回应函数调用的标签页中运行
// 一轮成功完成后在后台新开对话，回答为函数调用时留在当前对话；上游返回错误时下一轮在当前对话中继续
// 全部标签页都在运行对话时在新标签页中载入官网页面
func (worker *Worker) Generate(ctx context.Context, turn GenerateTurn) (response *ProtectedResponse, err error) {
	shown := worker.showRequest(ctx, generatingText(generateModel(turn.Body)))
	defer func() { shown(response, err) }()
	contents := turn.Contents
	if len(contents) == 0 {
		contents, err = generateContents(turn.Body)
		if err != nil {
			return nil, err
		}
	}
	prompt, ok := GeneratePrompt(turn.Body)
	if !ok && turn.Result == "" {
		if GenerateAttachments(turn.Body) == 0 {
			return nil, errors.New("GenerateContent 最后一个轮次不是带文本、附件或函数结果的 user 轮次")
		}
		prompt = "."
	}
	lockStarted := time.Now()
	turn.report(StepAcquireTab)
	if err := worker.checkResponding(ctx); err != nil {
		return nil, err
	}
	acquireCtx, cancel := context.WithTimeout(ctx, chatAcquireTimeout)
	defer cancel()
	var tab *chatTab
	model := generateModel(turn.Body)
	if turn.Result != "" {
		tab, err = worker.acquireFunctionChat(contents)
	} else {
		tab, err = worker.acquireChat(acquireCtx, model)
	}
	var unboost func()
	if err == nil {
		if unboost, err = worker.boostFrames(acquireCtx); err != nil {
			worker.releaseChat(tab, false)
		}
	}
	if err != nil {
		if ctx.Err() == nil && acquireCtx.Err() != nil {
			err = fmt.Errorf("%w: %w", stepTimeout(StepAcquireTab, chatAcquireTimeout), err)
		}
		return nil, err
	}
	prooftime.Observe(ctx, prooftime.Lock, time.Since(lockStarted))
	response, err = worker.generate(ctx, tab, unboost, turn, contents, prompt)
	if err != nil {
		worker.releaseChat(tab, false)
	}
	return response, err
}

// generate 在已取得并提高了刷新帧率的标签页上运行一轮对话并等待响应头，失败时立即调用 unboost，成功后推迟至响应结束 responseUnboostDelay 后再降帧率
func (worker *Worker) generate(ctx context.Context, tab *chatTab, unboost func(), turn GenerateTurn, contents []json.RawMessage, prompt string) (*ProtectedResponse, error) {
	requestID := rand.Text()
	session, err := newGenerateSession(worker, tab, requestID, turn)
	if err != nil {
		unboost()
		return nil, fmt.Errorf("界面运行 GenerateContent: %w", err)
	}
	tab.activeGen.Store(session)
	inputStarted := time.Now()
	if err := worker.acquireArmedGenerate(ctx, tab.contextID); err != nil {
		tab.activeGen.CompareAndSwap(session, nil)
		unboost()
		session.abort()
		return nil, fmt.Errorf("界面运行 GenerateContent: %w", err)
	}
	turn.report(StepLockInput)
	if err := worker.lockInputWithin(ctx, inputLockTimeout); err != nil {
		tab.activeGen.CompareAndSwap(session, nil)
		unboost()
		session.abort()
		worker.releaseArmedGenerate(tab.contextID)
		if ctx.Err() == nil {
			err = stepTimeout(StepLockInput, inputLockTimeout)
		}
		return nil, err
	}
	locked := time.Now()
	prooftime.Observe(ctx, prooftime.Lock, locked.Sub(inputStarted))
	turned := make(chan error, 1)
	go func() {
		defer worker.unlockInput()
		// input 是界面操作使用的上下文，只在 turnInputTimeout 到期时结束；turnCtx 是它的子上下文，另随 ctx 结束
		input, cancelInput := context.WithTimeoutCause(context.WithoutCancel(ctx), turnInputTimeout, errTurnInputTimeout)
		turnCtx, cancelTurn := context.WithCancelCause(input)
		stop := context.AfterFunc(ctx, func() { cancelTurn(context.Cause(ctx)) })
		current := StepSelectTab
		err := worker.startTurn(turnCtx, input, tab, turn, contents, prompt, requestID, func(step GenerateStep) {
			current = step
			turn.report(step)
		})
		if err != nil && context.Cause(input) == errTurnInputTimeout {
			err = fmt.Errorf("%w: %w", stepTimeout(current, turnInputTimeout), err)
		}
		stop()
		cancelTurn(nil)
		cancelInput()
		turned <- err
	}()
	sent, err := worker.waitSent(ctx, tab, turn, requestID, session.sentCh, turned)
	if err != nil {
		tab.activeGen.CompareAndSwap(session, nil)
		unboost()
		session.abort()
		worker.releaseArmedGenerate(tab.contextID)
		prooftime.Observe(ctx, prooftime.Interaction, time.Since(locked))
		abandonErr := worker.abandonProtectedRequest(ctx, tab.contextID, tab.page, requestID, err)
		if session.delivering.Load() {
			return nil, errors.Join(abandonErr, worker.stopTurn(tab))
		}
		return nil, abandonErr
	}
	tab.activeGen.CompareAndSwap(session, nil)
	worker.releaseArmedGenerate(tab.contextID)
	session.closeProof()
	turn.report(StepSent)
	sent.observe(ctx, locked)
	worker.mu.Lock()
	tab.contents = nil
	tab.rerunContents = nil
	tab.unsent = false
	tab.awaitingFunctionUntil = time.Time{}
	worker.mu.Unlock()
	status, header, err := readResponseHead(ctx, session.streamChannel)
	if err != nil {
		unboost()
		session.abort()
		return nil, errors.Join(err, worker.stopTurn(tab))
	}
	bodyCtx, cancelBody := context.WithCancel(ctx)
	return &ProtectedResponse{
		StatusCode: status,
		Header:     header,
		Proof:      sent.Proof,
		Body: &generateResponseBody{
			ctx: bodyCtx, cancel: cancelBody, session: session,
			stop: func() error { return worker.stopTurn(tab) },
			release: func(completed, call bool) {
				ok := completed && status == http.StatusOK
				worker.mu.Lock()
				if ok {
					tab.contents = contents
					tab.rerunContents = nil
					if call {
						tab.awaitingFunctionUntil = time.Now().Add(functionTabReserveDuration)
					} else {
						tab.awaitingFunctionUntil = time.Time{}
					}
				} else {
					if status == http.StatusOK && !completed {
						tab.rerunContents = contents
					} else {
						tab.rerunContents = nil
					}
					tab.awaitingFunctionUntil = time.Time{}
				}
				worker.mu.Unlock()
				worker.releaseChat(tab, ok && !call)
				worker.unboostAfter(unboost, responseUnboostDelay)
			},
		},
	}, nil
}

var errTurnInputTimeout = errors.New("界面输入超时")

// startTurn 在已持有 inputMu 的前提下完成单轮界面操作：关闭已知弹层、按需新开对话与粘贴提示词（或提交函数结果），
// 安装钩子后以可信指针点击 Run 或 Rerun；input 控制不可中断的单步界面操作，ctx 取消只在步骤间生效
func (worker *Worker) startTurn(ctx, input context.Context, tab *chatTab, turn GenerateTurn, contents []json.RawMessage, prompt string, requestID string, step func(GenerateStep)) error {
	client := worker.client
	step(StepSelectTab)
	if err := worker.selectChat(input, tab); err != nil {
		return err
	}
	preflight, err := readTurnPreflight(ctx, client, tab.contextID)
	if err != nil {
		return err
	}
	var dismissed int
	var promptFocusedKnown bool
	var promptFocused bool
	if preflight.Running {
		if err := client.waitFor(ctx, tab.contextID, `!`+generationRunningExpression, 15*time.Second); err != nil {
			return fmt.Errorf("等待上一轮生成结束: %w", err)
		}
		dismissed, err = dismissKnownOverlays(input, client, tab.contextID)
		if err != nil {
			return err
		}
	} else {
		dismissed, err = dismissOverlaySelectors(input, client, tab.contextID, preflight.Overlays)
		if err != nil {
			return err
		}
		if dismissed == 0 {
			promptFocusedKnown = true
			promptFocused = preflight.Focused
		}
	}
	worker.mu.Lock()
	previous := tab.contents
	rerunPrevious := tab.rerunContents
	unsent := tab.unsent
	action := nextChatAction(previous, contents)
	hovered := tab.runHovered && dismissed == 0
	tab.runHovered = false
	if unsent && action == chatRerun {
		action = chatNew
	}
	worker.mu.Unlock()
	if turn.Result != "" {
		return worker.submitResult(ctx, input, tab, turn, requestID, step)
	}
	if action == chatContinue && previous == nil && !unsent && rerunPrevious != nil && nextChatAction(rerunPrevious, contents) == chatRerun {
		if hasRerun, err := client.evaluateBool(ctx, tab.contextID, `Boolean(document.querySelector('`+rerunButtonSelector+`'))`); err == nil && hasRerun {
			action = chatRerun
		}
	}
	if action == chatNew {
		hovered = false
		promptFocusedKnown = false
		if err := ctx.Err(); err != nil {
			return err
		}
		step(StepNewChat)
		if err := worker.newChat(input, tab); err != nil {
			return err
		}
	}
	if model := generateModel(turn.Body); model != "" {
		worker.mu.Lock()
		tab.desiredModel = model
		worker.mu.Unlock()
	}
	if action != chatRerun {
		if err := ctx.Err(); err != nil {
			return err
		}
		step(StepPastePrompt)
		if !promptFocusedKnown {
			focused, err := client.evaluate(input, tab.contextID, promptFocusedExpression)
			if err != nil {
				return fmt.Errorf("检查官网输入框焦点: %w", err)
			}
			promptFocused = focused["value"] == true
		}
		if !promptFocused {
			hovered = false
			if err := worker.click(input, tab.contextID, promptBoxSelector, "", "官网输入框", pointerMoveDuration); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		worker.mu.Lock()
		unsent := tab.unsent
		tab.unsent = true
		worker.mu.Unlock()
		if unsent {
			if err := pressKeys(input, client, tab.contextID, selectAllKeyActions(client.rhythmFor(tab.contextID).Sample())); err != nil {
				return fmt.Errorf("全选官网输入框中未发出的输入: %w", err)
			}
		}
		if err := pastePrompt(input, client, tab.contextID, promptHead(normalizePromptForPaste(prompt))); err != nil {
			return err
		}
		step(StepWaitRunnable)
		if err := worker.waitRunnable(ctx, tab); err != nil {
			return fmt.Errorf("等待官网 Run 按钮启用: %w", err)
		}
	}
	if err := worker.arm(ctx, tab, turn, requestID); err != nil {
		return err
	}
	if action == chatRerun {
		step(StepClickRerun)
		if _, err := client.pointer(input, tab.contextID, lastTurnSelector, "", false, pointerMoveDuration); err != nil {
			return fmt.Errorf("指针移到最后一轮: %w", err)
		}
		if err := client.waitFor(ctx, tab.contextID, `Boolean(document.querySelector('`+rerunButtonSelector+`'))`, 5*time.Second); err != nil {
			return fmt.Errorf("等待官网 Rerun 按钮: %w", err)
		}
		return worker.clickArmed(ctx, tab, requestID, rerunButtonSelector, "官网 Rerun 按钮", rerunMoveDuration(client.rhythmFor(tab.contextID).Sample()))
	}
	step(StepClickRun)
	return worker.clickArmedAt(ctx, tab, requestID, runButtonSelector, "官网 Run 按钮", hovered, pointerMoveDuration)
}

func (worker *Worker) clickArmed(ctx context.Context, tab *chatTab, requestID, selector, name string, move int) error {
	return worker.clickArmedAt(ctx, tab, requestID, selector, name, false, move)
}

// clickArmedAt 在已安装钩子的标签页上点击目标按钮；hovered 为真且指针仍在按钮可见矩形内时原地点击，否则沿微弧移动 move 毫秒后点击
// ctx 在点击前已结束时不点击；点击期间结束时通知页面拦截未落下的点击并返回 ctx 错误
func (worker *Worker) clickArmedAt(ctx context.Context, tab *chatTab, requestID, selector, name string, hovered bool, move int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var cancelErr error
	canceled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(canceled)
		cancelCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := worker.client.callFunction(cancelCtx, tab.contextID, generateCancelFunction, tab.page, requestID); err != nil {
			cancelErr = fmt.Errorf("让页面拦下点击%s: %w", name, err)
		}
	})
	clickCtx := context.WithoutCancel(ctx)
	var err error
	if hovered {
		err = worker.clickHovered(clickCtx, tab.contextID, selector, "", name, move)
	} else {
		err = worker.click(clickCtx, tab.contextID, selector, "", name, move)
	}
	if !stop() {
		<-canceled
		return errors.Join(err, ctx.Err(), cancelErr)
	}
	return err
}

// arm 在已占有标签页 GenerateContent 路由槽的前提下并行安装页面钩子与主窗口流式桥监听
// 当目标模型与页面当前模型不一致时，同步登记伴随 CountTokens 的模型改写规则
func (worker *Worker) arm(ctx context.Context, tab *chatTab, turn GenerateTurn, requestID string) error {
	session := tab.activeGen.Load()
	if session == nil {
		return errors.New("安装界面运行钩子: 缺少活动会话")
	}
	if err := worker.ensureChromeStreamBridge(ctx); err != nil {
		return err
	}
	worker.mu.Lock()
	needCountRewrite := session.targetModel != "" && tab.model != session.targetModel
	worker.mu.Unlock()
	countModel := ""
	countTTL := 0
	if needCountRewrite {
		countModel = session.targetModel
		countTTL = int(countTokensRewriteWindow.Milliseconds())
	}
	session.mu.Lock()
	session.bridgeArmed = true
	session.mu.Unlock()
	tasks := []func() error{
		func() error {
			if _, err := worker.chromeCallFunction(ctx, chromeBridgeArmFunction, tab.contextID, session.streamChannelID, countModel, countTTL); err != nil {
				return fmt.Errorf("登记浏览器流式响应监听: %w", err)
			}
			return nil
		},
		func() error {
			if _, err := worker.client.callFunction(ctx, tab.contextID, generateArmFunction, tab.page, requestID, turn.Digest, bidiChannelArgument(session.proofChannelID)); err != nil {
				return fmt.Errorf("安装界面运行钩子: %w", err)
			}
			return nil
		},
	}
	if err := parallel(tasks...); err != nil {
		session.unwatchResponse()
		return err
	}
	return nil
}

const (
	modelSelectorCardSelector = "button.model-selector-card"
	// modelSelectorAllTabSelector 是模型选择面板中的分类页签按钮（VE 274388）
	modelSelectorAllTabSelector      = `button[jslog*="274388"]`
	modelSelectorSearchInputSelector = `.cdk-overlay-pane input, [role="dialog"] input, ms-model-selector-v3 input, ms-model-selector input, input[aria-label="Search"]`
	runSettingsToggleSelector        = `button[aria-label="Toggle run settings panel"]`
	runSettingsCloseSelector         = `button[aria-label="Close run settings panel"]`
)

// coldPrepareDelay 为标签页首次就绪后立即安排预装常驻拦截与预悬停 Run 的延迟（不打开模态抽屉）
var coldPrepareDelay = 50 * time.Millisecond

// idleModelSwitchDelay 为响应结束后页面确实静置无紧随请求再启动后台切模型抽屉的空闲时长，避免在连续对话间隔中打开抽屉被新请求打断
var idleModelSwitchDelay = 5 * time.Second

// modelPanelSlidInExpression 判断模型选择抽屉已完全滑入视口水平范围（贴右边界时 r.right == innerWidth）
// 无外层抽屉容器的最小页面回退检查可见模型行
const modelPanelSlidInExpression = `(() => {
  const vis = el => el.checkVisibility({visibilityProperty: true});
  const inX = el => {
    const r = el.getBoundingClientRect();
    return r.width > 0 && r.height > 0 && r.left >= 0 && r.right <= window.innerWidth + 1;
  };
  const panels = [...document.querySelectorAll('.cdk-overlay-pane, [role="dialog"], ms-model-selector-v3, ms-model-selector')].filter(el => vis(el) && el.querySelector('button.content-button, button[jslog*="274388"], input'));
  if (panels.length > 0) return panels.some(inX);
  const btns = [...document.querySelectorAll('button.content-button')].filter(vis);
  return btns.length > 0 && btns.some(inX);
})()`

const modelPanelClosedExpression = `![
  ...document.querySelectorAll('button.content-button'),
  ...document.querySelectorAll('.cdk-overlay-pane input, [role="dialog"] input, ms-model-selector-v3 input, ms-model-selector input'),
].some(node => node.checkVisibility({visibilityProperty: true}))`

// locateModelRowFunction 在模型选择面板可见行中匹配 modelID，滚入视口并确认未被遮挡后返回可见矩形与状态 JSON
const locateModelRowFunction = `(modelID) => {
  const visible = el => el.checkVisibility({visibilityProperty: true});
  const rows = [...document.querySelectorAll('button.content-button')].filter(visible);
  const match = rows.find(row => {
    const sub = row.querySelector('.model-subtitle')?.textContent.trim();
    if (sub) return sub === modelID;
    if (row.getAttribute('data-model-id') === modelID) return true;
    return row.textContent.trim().split(/\s+/).includes(modelID);
  });
  if (!match) return JSON.stringify({status: 'missing', rows: rows.length});
  const clickable = el => {
    const r = el.getBoundingClientRect();
    if (r.width <= 0 || r.height <= 0) return false;
    if (r.left < 0 || r.top < 0 || r.right > window.innerWidth + 1 || r.bottom > window.innerHeight + 1) return false;
    const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
    return Boolean(hit && (hit === el || el.contains(hit)));
  };
  match.scrollIntoView({block: 'center', inline: 'nearest'});
  if (!clickable(match)) match.scrollIntoView({block: 'end', inline: 'nearest'});
  if (!clickable(match)) return JSON.stringify({status: 'offscreen'});
  const box = match.getBoundingClientRect();
  const vw = window.innerWidth || Math.ceil(box.right);
  const vh = window.innerHeight || Math.ceil(box.bottom);
  const left = Math.max(0, box.left);
  const top = Math.max(0, box.top);
  const right = Math.min(vw, box.right);
  const bottom = Math.min(vh, box.bottom);
  return JSON.stringify({status: 'found', left, top, width: Math.max(0, right - left), height: Math.max(0, bottom - top), vw, vh});
}`

type modelRowLocation struct {
	Status string `json:"status"`
	pointerRect
}

func locateModelRow(ctx context.Context, client *bidiClient, contextID, modelID string) (modelRowLocation, error) {
	raw, err := client.callFunctionString(ctx, contextID, locateModelRowFunction, modelID)
	if err != nil {
		return modelRowLocation{}, err
	}
	var loc modelRowLocation
	if err := json.Unmarshal([]byte(raw), &loc); err != nil {
		return modelRowLocation{}, err
	}
	return loc, nil
}

// modelAllTabLabelPattern 返回匹配模型选择面板中 All/全部 分类按钮文字的正则（官网首位按钮可能是 "4" 等专题分类）
func modelAllTabLabelPattern() string {
	labels := map[string]string{
		"en": "All", "zh-CN": "全部", "ja": "すべて|全て", "fr": "Tous", "de": "Alle", "es": "Todos",
	}
	return "^(" + labels["en"] + "|" + labels["zh-CN"] + "|" + labels["ja"] + "|" + labels["fr"] + "|" + labels["de"] + "|" + labels["es"] + ")$"
}

// switchModel 在页面空闲期经官网模型选择面板切换至 model，以对齐 2712 界面遥测与伴随 CountTokens
// 先在当前列表查找，未命中时用抽屉搜索框或 All 分类筛选；仍未找到则按 Escape 关闭并记入 tab.unselectable
func (worker *Worker) switchModel(ctx context.Context, tab *chatTab, model string) error {
	wantID := shortModelName(model)
	if wantID == "" {
		return nil
	}
	worker.mu.Lock()
	if tab.model == model || tab.unselectable[model] {
		worker.mu.Unlock()
		return nil
	}
	worker.mu.Unlock()
	client := worker.client
	currentModel := ""
	if raw, evalErr := client.evaluateString(ctx, tab.contextID, pageSelectedModelExpression); evalErr == nil {
		currentModel = fullModelName(raw)
	}
	if currentModel == model {
		worker.mu.Lock()
		tab.model = model
		worker.mu.Unlock()
		return nil
	}
	cardVisible, err := client.evaluateBool(ctx, tab.contextID, `[...document.querySelectorAll('`+modelSelectorCardSelector+`')].some(node => node.checkVisibility({visibilityProperty: true}))`)
	if err != nil {
		return err
	}
	openedDrawer := false
	if !cardVisible {
		worker.mu.Lock()
		tab.runHovered = false
		worker.mu.Unlock()
		found, err := client.pointer(ctx, tab.contextID, runSettingsToggleSelector, "", true, pointerMoveDuration)
		if err != nil || !found {
			return err
		}
		openedDrawer = true
		if err := client.waitFor(ctx, tab.contextID, `[...document.querySelectorAll('`+modelSelectorCardSelector+`')].some(node => { const r = node.getBoundingClientRect(); return node.checkVisibility({visibilityProperty: true}) && r.width > 0 && r.left >= 0 && r.right <= window.innerWidth + 1; })`, 3*time.Second); err != nil {
			return err
		}
	}
	panelOpen := false
	usedSearch := false
	closePanel := func() {
		if !panelOpen {
			return
		}
		panelOpen = false
		canceled := ctx.Err() != nil
		closeLimit, waitLimit := 2*time.Second, 1500*time.Millisecond
		if canceled {
			closeLimit, waitLimit = 400*time.Millisecond, 200*time.Millisecond
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), closeLimit)
		defer cancel()
		if usedSearch && !canceled {
			_ = pressKeys(closeCtx, client, tab.contextID, selectAllKeyActions(client.rhythmFor(tab.contextID).Sample()))
			_ = pressKeys(closeCtx, client, tab.contextID, []map[string]any{
				{"type": "keyDown", "value": "\uE003"}, pause(client.rhythmFor(tab.contextID).Sample().Release), {"type": "keyUp", "value": "\uE003"},
			})
		}
		_ = pressKeys(closeCtx, client, tab.contextID, []map[string]any{
			{"type": "keyDown", "value": "\uE00C"}, pause(client.rhythmFor(tab.contextID).Sample().Release), {"type": "keyUp", "value": "\uE00C"},
		})
		_ = client.waitFor(closeCtx, tab.contextID, modelPanelClosedExpression, waitLimit)
	}
	defer func() {
		closePanel()
		if openedDrawer {
			drawerLimit := 2 * time.Second
			if ctx.Err() != nil {
				drawerLimit = 400 * time.Millisecond
			}
			closeCtx, cancel := context.WithTimeout(context.Background(), drawerLimit)
			defer cancel()
			_, _ = client.pointer(closeCtx, tab.contextID, runSettingsCloseSelector, "", true, pointerMoveDuration)
		}
	}()
	worker.mu.Lock()
	tab.runHovered = false
	worker.mu.Unlock()
	if err := worker.click(ctx, tab.contextID, modelSelectorCardSelector, "", "官网模型选择卡片", pointerMoveDuration); err != nil {
		return err
	}
	panelOpen = true
	if err := client.waitFor(ctx, tab.contextID, modelPanelSlidInExpression, 2*time.Second); err != nil {
		return fmt.Errorf("等待官网模型选择面板滑入视口: %w", err)
	}
	loc, err := locateModelRow(ctx, client, tab.contextID, wantID)
	if err != nil {
		return err
	}
	if loc.Status != "found" && loc.Status != "offscreen" {
		searched := false
		hasSearch, _ := client.evaluateBool(ctx, tab.contextID, `[...document.querySelectorAll('`+modelSelectorSearchInputSelector+`')].some(node => { const r = node.getBoundingClientRect(); return node.checkVisibility({visibilityProperty: true}) && r.width > 0 && r.left >= 0 && r.right <= window.innerWidth + 1; })`)
		if hasSearch {
			if found, clickErr := client.pointer(ctx, tab.contextID, modelSelectorSearchInputSelector, "", true, pointerMoveDuration); clickErr == nil && found {
				_ = pressKeys(ctx, client, tab.contextID, selectAllKeyActions(client.rhythmFor(tab.contextID).Sample()))
				if pasteErr := pasteText(ctx, client, tab.contextID, wantID, false); pasteErr == nil {
					searched = true
					usedSearch = true
				}
			}
		}
		if !searched {
			clickedAll, err := client.pointer(ctx, tab.contextID, modelSelectorAllTabSelector, modelAllTabLabelPattern(), true, pointerMoveDuration)
			if err != nil {
				return err
			}
			if !clickedAll {
				clickedAll, err = client.pointer(ctx, tab.contextID, modelSelectorAllTabSelector, "", true, pointerMoveDuration)
				if err != nil {
					return err
				}
			}
			searched = clickedAll
		}
		if searched {
			deadline := time.Now().Add(800 * time.Millisecond)
			for time.Now().Before(deadline) {
				loc, err = locateModelRow(ctx, client, tab.contextID, wantID)
				if err != nil || loc.Status == "found" || loc.Status == "offscreen" {
					break
				}
				if err := waitContext(ctx, pagePollInterval); err != nil {
					return err
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if loc.Status != "found" {
		closePanel()
		worker.mu.Lock()
		if tab.unselectable == nil {
			tab.unselectable = make(map[string]bool)
		}
		tab.unselectable[model] = true
		worker.mu.Unlock()
		return nil
	}
	if err := client.pointerToRect(ctx, tab.contextID, loc.pointerRect, true, false, pointerMoveDuration); err != nil {
		return fmt.Errorf("点击官网模型行 %s: %w", wantID, err)
	}
	if err := client.waitFor(ctx, tab.contextID, modelPanelClosedExpression, 2*time.Second); err != nil {
		return fmt.Errorf("点击官网模型行 %s 后选择面板未关闭: %w", wantID, err)
	}
	panelOpen = false
	worker.mu.Lock()
	tab.model = model
	worker.mu.Unlock()
	return nil
}

func selectAllKeyActions(account rhythm.Rhythm) []map[string]any {
	return []map[string]any{
		{"type": "keyDown", "value": "\uE009"}, pause(account.Control),
		{"type": "keyDown", "value": "a"}, pause(account.Key),
		{"type": "keyUp", "value": "a"}, pause(account.Release),
		{"type": "keyUp", "value": "\uE009"},
	}
}

// promptFillLimit 是界面运行写入官网输入框的最多 UTF-16 码元数，与官网把更长的粘贴转为文本附件的长度相同；页面发出时正文整体换成服务的正文
const promptFillLimit = 25000

// promptHead 返回界面运行写入官网输入框的提示词开头，最多 promptFillLimit 个 UTF-16 码元，不拆开代理对
func promptHead(prompt string) string {
	units := 0
	for index, char := range prompt {
		units += utf16.RuneLen(char)
		if units > promptFillLimit {
			return prompt[:index]
		}
	}
	return prompt
}

// waitRunnable 等页面处理完输入后官网 Run 按钮可点；期间弹出的已知弹层在此关闭，页面忙于处理时随之等待，页面空闲时 Run 按钮持续不可点时以页面给出的原因失败
func (worker *Worker) waitRunnable(ctx context.Context, tab *chatTab) error {
	for checks := 1; ; checks++ {
		state, err := readRunState(ctx, worker.client, tab.contextID, tab.page, "")
		if err != nil {
			return err
		}
		if state.Enabled {
			return nil
		}
		if len(state.Dialogs) > 0 || state.Cover != "" {
			clicked, err := dismissKnownOverlays(ctx, worker.client, tab.contextID)
			if err != nil {
				return err
			}
			if clicked > 0 {
				checks = 0
			}
		}
		if checks == runSettleChecks {
			return fmt.Errorf("页面空闲后仍不可点: %s", state.reason())
		}
		if err := waitContext(ctx, pagePollInterval); err != nil {
			return err
		}
	}
}

var errInputEnded = errors.New("界面输入已结束")

// waitSent 等待页面应用发出 GenerateContent 并返回发出标记，同时监听界面输入结果通道 turned
// 若页面在输入协程收尾前已发出则直接返回；否则待输入结束后报告 StepWaitSent 并转入 waitStarted
func (worker *Worker) waitSent(ctx context.Context, tab *chatTab, turn GenerateTurn, requestID string, sentCh <-chan protectedMessage, turned <-chan error) (protectedMessage, error) {
	inputCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var inputErr error
	ended := make(chan struct{})
	go func() {
		inputErr = <-turned
		close(ended)
		cancel(errInputEnded)
	}()
	select {
	case message := <-sentCh:
		sent, err := sentProof(message)
		if err != nil {
			<-ended
			return protectedMessage{}, fmt.Errorf("等待页面应用发出 GenerateContent: %w", err)
		}
		return sent, nil
	case <-inputCtx.Done():
	}
	<-ended
	if inputErr != nil {
		return protectedMessage{}, inputErr
	}
	if context.Cause(inputCtx) != errInputEnded {
		return protectedMessage{}, fmt.Errorf("等待页面应用发出 GenerateContent: %w", inputCtx.Err())
	}
	turn.report(StepWaitSent)
	sent, err := worker.waitStarted(ctx, tab, requestID, sentCh)
	if err != nil {
		return protectedMessage{}, fmt.Errorf("等待页面应用发出 GenerateContent: %w", err)
	}
	return sent, nil
}

// waitStarted 在界面输入结束后轮询页面状态并等待发出标记
// 页面进入运行态后最多再等 pageSendTimeout；弹出已知弹层时关闭后继续等待，弹出其他对话框或连续 runSettleChecks 次仍未运行则以页面原因失败
func (worker *Worker) waitStarted(ctx context.Context, tab *chatTab, requestID string, sentCh <-chan protectedMessage) (protectedMessage, error) {
	dismissed := false
	for checks := 1; ; checks++ {
		timer := time.NewTimer(pagePollInterval)
		select {
		case message := <-sentCh:
			timer.Stop()
			return sentProof(message)
		case <-ctx.Done():
			timer.Stop()
			return protectedMessage{}, ctx.Err()
		case <-timer.C:
		}
		state, err := readRunState(ctx, worker.client, tab.contextID, tab.page, requestID)
		if err != nil {
			return protectedMessage{}, err
		}
		if state.Started || state.Running {
			sendTimer := time.NewTimer(pageSendTimeout)
			select {
			case message := <-sentCh:
				sendTimer.Stop()
				return sentProof(message)
			case <-ctx.Done():
				sendTimer.Stop()
				return protectedMessage{}, ctx.Err()
			case <-sendTimer.C:
				return protectedMessage{}, fmt.Errorf("%w: 页面已开始运行，官网取 proof 的函数已调用=%t", stepTimeout(StepWaitSent, pageSendTimeout), state.Started)
			}
		}
		if len(state.Dialogs) > 0 && !dismissed {
			dismissed = true
			clicked, err := worker.dismissRunDialog(ctx, tab)
			if err != nil {
				return protectedMessage{}, err
			}
			if clicked > 0 {
				checks = 0
				continue
			}
		}
		if len(state.Dialogs) > 0 || checks == runSettleChecks {
			return protectedMessage{}, fmt.Errorf("点击 Run 后页面没有开始运行: %s", state.reason())
		}
	}
}

// dismissRunDialog 取得界面输入锁并选中标签页后关闭点击 Run 后弹出的已知弹层并等对话框移除，返回点击的按钮数；官网在首次使用确认框点 Acknowledge 后继续本次运行
func (worker *Worker) dismissRunDialog(ctx context.Context, tab *chatTab) (int, error) {
	worker.lockInput()
	defer worker.unlockInput()
	if err := worker.selectChat(ctx, tab); err != nil {
		return 0, err
	}
	clicked, err := dismissKnownOverlays(ctx, worker.client, tab.contextID)
	if err != nil || clicked == 0 {
		return clicked, err
	}
	return clicked, worker.client.waitFor(ctx, tab.contextID, `!document.querySelector('mat-dialog-container')`, 5*time.Second)
}

func sentProof(message protectedMessage) (protectedMessage, error) {
	if message.Error != "" {
		return protectedMessage{}, errors.New(message.Error)
	}
	if !message.Sent {
		return protectedMessage{}, errors.New("页面应用没有发出 GenerateContent")
	}
	return message, nil
}

// newChat 点击顶栏 New chat，在确认弹窗中丢弃当前对话，等页面清空并显示临时对话标识，临时对话中打开的新对话仍是临时对话
func (worker *Worker) newChat(ctx context.Context, tab *chatTab) error {
	client := worker.client
	if err := worker.click(ctx, tab.contextID, newChatButtonSelector, "", "官网 New chat 按钮", pointerMoveDuration); err != nil {
		return err
	}
	discard := fmt.Sprintf(`[...document.querySelectorAll(%q)].some(node => node.checkVisibility({visibilityProperty: true}))`, discardButtonSelector)
	if err := client.waitFor(ctx, tab.contextID, discard, 5*time.Second); err != nil {
		return fmt.Errorf("等待官网新对话确认: %w", err)
	}
	if err := worker.click(ctx, tab.contextID, discardButtonSelector, "", "官网 Discard and continue 按钮", pointerMoveDuration); err != nil {
		return err
	}
	if err := client.waitFor(ctx, tab.contextID, chatEmptyExpression, 10*time.Second); err != nil {
		return fmt.Errorf("等待官网新对话: %w", err)
	}
	if err := client.waitFor(ctx, tab.contextID, temporaryChatExpression, 10*time.Second); err != nil {
		return fmt.Errorf("等待官网临时对话: %w", err)
	}
	worker.mu.Lock()
	tab.contents = nil
	tab.rerunContents = nil
	tab.unsent = false
	tab.awaitingFunctionUntil = time.Time{}
	worker.mu.Unlock()
	return nil
}

// stopTurn 在标签页仍处于生成态时点击 Stop 按钮中止本轮生成，避免误点已恢复的 Run 按钮
func (worker *Worker) stopTurn(tab *chatTab) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	worker.lockInput()
	defer worker.unlockInput()
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return err
	}
	defer unboost()
	if err := worker.selectChat(ctx, tab); err != nil {
		return err
	}
	running, err := worker.client.evaluateBool(ctx, tab.contextID, generationRunningExpression)
	if err != nil || !running {
		return err
	}
	return worker.click(ctx, tab.contextID, runButtonSelector, "", "官网 Stop 按钮", pointerMoveDuration)
}

func (worker *Worker) click(ctx context.Context, contextID, selector, pattern, name string, move int) error {
	found, err := worker.client.pointer(ctx, contextID, selector, pattern, true, move)
	if err != nil {
		return fmt.Errorf("点击%s: %w", name, err)
	}
	if !found {
		return fmt.Errorf("%s不存在", name)
	}
	return nil
}

func (worker *Worker) clickHovered(ctx context.Context, contextID, selector, pattern, name string, move int) error {
	found, err := worker.client.clickHovered(ctx, contextID, selector, pattern, move)
	if err != nil {
		return fmt.Errorf("点击%s: %w", name, err)
	}
	if !found {
		return fmt.Errorf("%s不存在", name)
	}
	return nil
}

// acquireChat 取得空闲的界面对话标签页并标为忙碌（跳过仍在函数结果预留期内的标签页）
// 优先级：同模型空白页 > 其余空白页 > 同模型非空白页 > 其余空闲页；无空闲页时等待重置或后台新建标签页
func (worker *Worker) acquireChat(ctx context.Context, model string) (*chatTab, error) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	waited := false
	for {
		if worker.closed {
			return nil, worker.closedErrorLocked()
		}
		now := time.Now()
		resetting := false
		var cleanSame, clean, fallbackSame, fallback *chatTab
		for _, tab := range worker.chats {
			if !tab.busy {
				if now.Before(tab.awaitingFunctionUntil) {
					continue
				}
				sameModel := model != "" && tab.model == model
				if tab.contents == nil && !tab.unsent {
					if sameModel && cleanSame == nil {
						cleanSame = tab
					}
					if clean == nil {
						clean = tab
					}
				}
				if sameModel && fallbackSame == nil {
					fallbackSame = tab
				}
				if fallback == nil {
					fallback = tab
				}
				continue
			}
			resetting = resetting || tab.resetting
		}
		chosen := cleanSame
		if chosen == nil {
			chosen = clean
		}
		if chosen == nil {
			chosen = fallbackSame
		}
		if chosen == nil {
			chosen = fallback
		}
		if chosen != nil {
			stopIdlePrepare(chosen)
			stopExtraTabTimer(chosen)
			chosen.busy = true
			chosen.awaitingFunctionUntil = time.Time{}
			worker.useTab(chosen.contextID)
			return chosen, nil
		}
		// 若有标签页正进行可中断的空闲准备，立即取消让它释放给前台请求
		for _, tab := range worker.chats {
			if tab.idlePrepCancel != nil {
				tab.idlePrepCancel()
				tab.idlePrepCancel = nil
			}
		}
		if !resetting && !worker.chatOpening.Load() {
			if waited && worker.chatOpenErr != nil {
				return nil, worker.chatOpenErr
			}
			worker.openChat(model)
		}
		if worker.chatsChanged == nil {
			worker.chatsChanged = make(chan struct{})
		}
		changed := worker.chatsChanged
		worker.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			worker.mu.Lock()
			return nil, ctx.Err()
		}
		worker.mu.Lock()
		waited = true
	}
}

// notifyChats 唤醒等待界面对话标签页空出或新开结束的请求；调用方持有 mu
func (worker *Worker) notifyChats() {
	if worker.chatsChanged != nil {
		close(worker.chatsChanged)
		worker.chatsChanged = nil
	}
}

// openChat 在后台新建标签页并按请求的 model 载入官网页面（与 ?temporary=true&model=<模型> 一致，不改写偏好）
// 结束后将其作为空闲标签页加入或记下失败原因并唤醒等待请求；期间发生重新载入时关闭该旧标签页；调用方持有 mu
func (worker *Worker) openChat(model string) {
	worker.chatOpenErr = nil
	worker.chatOpening.Store(true)
	generation := worker.reloads
	options := worker.options
	options.StartupProgress = nil
	options.Model = shortModelName(model)
	go func() {
		tab, err := worker.loadChat(context.Background(), options)
		worker.mu.Lock()
		closed := worker.closed
		stale := worker.reloads != generation
		shared := worker.host != nil
		if stale {
			worker.chatOpenErr = nil
		} else {
			worker.chatOpenErr = err
		}
		worker.chatOpening.Store(false)
		if err == nil && !closed && !stale {
			worker.chats = append(worker.chats, tab)
			worker.scheduleExtraTabReclaim(tab)
			worker.syncReadyPages()
		} else if err == nil {
			worker.clearSelectedLocked(tab.contextID)
		}
		worker.notifyChats()
		worker.mu.Unlock()
		if err == nil && ((!closed && stale) || (closed && shared)) {
			if closeErr := worker.closeTab(tab.contextID); closeErr != nil && !closed {
				slog.Warn("关闭重新载入前新开的 Camoufox 标签页失败", "context", tab.contextID, "error", closeErr)
			}
		}
	}()
}

// PreparePage 在界面对话标签页少于 want 与 limit 且没有标签页正在新开时，于后台按 model 新开一个留给之后的请求
func (worker *Worker) PreparePage(model string, want int, limit int) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	if worker.closed || worker.chatOpening.Load() || len(worker.chats) >= min(want, limit) {
		return
	}
	worker.openChat(model)
}

func (worker *Worker) loadChat(ctx context.Context, options Options) (*chatTab, error) {
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return nil, err
	}
	defer unboost()
	contextID, err := worker.createTab(ctx)
	if err != nil {
		return nil, err
	}
	worker.lockInput()
	err = worker.selectTab(ctx, contextID)
	worker.unlockInput()
	if err != nil {
		return nil, errors.Join(err, worker.closeTab(contextID))
	}
	loaded, err := worker.openPage(ctx, options, contextID, false)
	if err != nil {
		return nil, errors.Join(err, worker.closeTab(contextID))
	}
	return &chatTab{contextID: contextID, page: loaded.page, model: loaded.model}, nil
}

// releaseChat 结束标签页上的一轮对话；completed 表示本轮成功完成，标签页未退役时立即在后台新开对话，下一轮在空白对话中直接输入
func (worker *Worker) releaseChat(tab *chatTab, completed bool) {
	worker.mu.Lock()
	stopIdlePrepare(tab)
	retired := worker.tabs[tab.contextID] != nil && worker.tabs[tab.contextID].retired
	reset := completed && !worker.closed && !retired
	if reset {
		tab.resetting = true
		worker.syncReadyPages()
		worker.mu.Unlock()
		go worker.resetChat(tab)
		return
	}
	tab.busy = false
	worker.scheduleExtraTabReclaim(tab)
	worker.notifyChats()
	worker.mu.Unlock()
	worker.finishRequest(tab.contextID)
}

// triggerIdlePrepare 在标签页完全空闲且无前台等待时启动可中断的后台准备（预装桥、切模型、预聚焦与预悬停 Run）
func (worker *Worker) triggerIdlePrepare(tab *chatTab, gen uint64) {
	worker.mu.Lock()
	if worker.closed || tab.idlePrepGen != gen || tab.idlePrepTimer == nil || tab.busy || tab.resetting ||
		worker.chatsChanged != nil || worker.inputWaiterCount().Load() > 0 || !slices.Contains(worker.chats, tab) {
		worker.mu.Unlock()
		return
	}
	if use := worker.tabs[tab.contextID]; use != nil && use.retired {
		tab.idlePrepTimer = nil
		worker.mu.Unlock()
		return
	}
	targetModel := ""
	if tab.desiredModel != "" && tab.desiredModel != tab.model && !tab.unselectable[tab.desiredModel] {
		targetModel = tab.desiredModel
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	tab.idlePrepTimer = nil
	tab.idlePrepCancel = cancel
	tab.busy = true
	tab.resetting = true
	worker.useTab(tab.contextID)
	worker.syncReadyPages()
	worker.mu.Unlock()

	err := worker.runIdlePrepare(ctx, tab, targetModel)
	cancel()

	worker.mu.Lock()
	closed := worker.closed
	tab.idlePrepCancel = nil
	tab.busy, tab.resetting = false, false
	worker.scheduleExtraTabReclaim(tab)
	worker.syncReadyPages()
	worker.notifyChats()
	worker.mu.Unlock()
	worker.finishRequest(tab.contextID)
	if err != nil && !closed && !errors.Is(err, context.Canceled) {
		slog.Warn("Camoufox 空闲准备标签页失败", "model", targetModel, "error", err)
	}
}

func (worker *Worker) runIdlePrepare(ctx context.Context, tab *chatTab, targetModel string) error {
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return err
	}
	defer unboost()
	worker.lockInputIdle()
	defer worker.unlockInput()
	if err := ctx.Err(); err != nil {
		return err
	}
	worker.mu.Lock()
	retired := worker.closed || (worker.tabs[tab.contextID] != nil && worker.tabs[tab.contextID].retired)
	worker.mu.Unlock()
	if retired {
		return nil
	}
	if err := worker.selectChat(ctx, tab); err != nil {
		return err
	}
	if err := worker.client.waitFor(ctx, tab.contextID, `!`+generationRunningExpression, 5*time.Second); err != nil {
		return err
	}
	// 空闲时预装常驻流式响应桥，使请求到来时热路径零装卸开销
	if err := worker.ensureChromeStreamBridge(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if targetModel != "" {
		if err := worker.switchModel(ctx, tab, targetModel); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	focused, err := worker.client.evaluateBool(ctx, tab.contextID, promptFocusedExpression)
	if err != nil {
		return err
	}
	if !focused {
		worker.mu.Lock()
		tab.runHovered = false
		worker.mu.Unlock()
		if err := worker.click(ctx, tab.contextID, promptBoxSelector, "", "官网输入框", pointerMoveDuration); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	worker.mu.Lock()
	alreadyHovered := tab.runHovered
	worker.mu.Unlock()
	if alreadyHovered {
		return nil
	}
	found, err := worker.client.pointer(ctx, tab.contextID, runButtonSelector, "", false, pointerMoveDuration)
	if err != nil {
		return fmt.Errorf("空闲指针移到官网 Run 按钮: %w", err)
	}
	if !found || ctx.Err() != nil {
		return ctx.Err()
	}
	worker.mu.Lock()
	tab.runHovered = true
	worker.mu.Unlock()
	return nil
}

// scheduleIdlePrepare 在标签页首次就绪后的空闲时间内安排一次可中断的预装拦截、预聚焦与指针预悬停
func (worker *Worker) scheduleIdlePrepare(tab *chatTab) {
	if tab == nil {
		return
	}
	worker.mu.Lock()
	if !worker.closed && !tab.busy && !tab.resetting && tab.idlePrepTimer == nil && worker.chatsChanged == nil && worker.inputWaiterCount().Load() == 0 {
		tab.idlePrepGen++
		gen := tab.idlePrepGen
		tab.idlePrepTimer = time.AfterFunc(coldPrepareDelay, func() {
			worker.triggerIdlePrepare(tab, gen)
		})
	}
	worker.mu.Unlock()
}

// resetChat 像官网用户开始新话题一样在标签页上点 New chat 并丢弃当前对话，结束后标签页变为空闲；若期望模型与页面模型尚不一致则再安排可中断的空闲切模型
func (worker *Worker) resetChat(tab *chatTab) {
	worker.yieldReset()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := worker.clearChat(ctx, tab)
	cancel()
	worker.mu.Lock()
	closed := worker.closed
	tab.busy, tab.resetting = false, false
	needIdleSwitch := !closed && tab.desiredModel != "" && tab.desiredModel != tab.model && !tab.unselectable[tab.desiredModel] &&
		worker.chatsChanged == nil && worker.inputWaiterCount().Load() == 0
	if needIdleSwitch && tab.idlePrepTimer == nil {
		tab.idlePrepGen++
		gen := tab.idlePrepGen
		tab.idlePrepTimer = time.AfterFunc(idleModelSwitchDelay, func() {
			worker.triggerIdlePrepare(tab, gen)
		})
	}
	worker.scheduleExtraTabReclaim(tab)
	worker.syncReadyPages()
	worker.notifyChats()
	worker.mu.Unlock()
	worker.finishRequest(tab.contextID)
	if err != nil && !closed {
		slog.Warn("Camoufox 标签页新开对话失败", "context", tab.contextID, "error", err)
	}
}

// yieldReset 在另有空白标签页或请求正在其他标签页操作界面时推迟后台新开对话，最多推迟 resetYield
// 最近一次看到这两种情况后再等 resetYieldTaken，让取消后紧接着的请求先取得界面输入
func (worker *Worker) yieldReset() {
	var seen time.Time
	for deadline := time.Now().Add(resetYield); time.Now().Before(deadline); time.Sleep(resetYieldTaken / 5) {
		worker.mu.Lock()
		closed := worker.closed
		yield := slices.ContainsFunc(worker.chats, func(tab *chatTab) bool {
			return tab.activeGen.Load() != nil || !tab.busy && tab.contents == nil && !tab.unsent
		})
		worker.mu.Unlock()
		if yield {
			seen = time.Now()
		}
		if closed || time.Since(seen) >= resetYieldTaken {
			return
		}
	}
}

func (worker *Worker) clearChat(ctx context.Context, tab *chatTab) error {
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return err
	}
	defer unboost()
	worker.lockInputIdle()
	defer worker.unlockInput()
	worker.mu.Lock()
	retired := worker.closed || (worker.tabs[tab.contextID] != nil && worker.tabs[tab.contextID].retired)
	worker.mu.Unlock()
	if retired {
		return nil
	}
	if err := worker.selectChat(ctx, tab); err != nil {
		return err
	}
	if err := worker.client.waitFor(ctx, tab.contextID, `!`+generationRunningExpression, 15*time.Second); err != nil {
		return fmt.Errorf("等待上一轮生成结束: %w", err)
	}
	if _, err := dismissKnownOverlays(ctx, worker.client, tab.contextID); err != nil {
		return err
	}
	if err := worker.newChat(ctx, tab); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := worker.ensureChromeStreamBridge(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	focused, err := worker.client.evaluateBool(ctx, tab.contextID, promptFocusedExpression)
	if err != nil {
		return err
	}
	if !focused {
		if err := worker.click(ctx, tab.contextID, promptBoxSelector, "", "官网输入框", pointerMoveDuration); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	found, err := worker.client.pointer(ctx, tab.contextID, runButtonSelector, "", false, pointerMoveDuration)
	if err != nil {
		return fmt.Errorf("指针移到官网 Run 按钮: %w", err)
	}
	if !found || ctx.Err() != nil {
		return ctx.Err()
	}
	worker.mu.Lock()
	tab.runHovered = true
	worker.mu.Unlock()
	return nil
}

// selectChat 选中标签页并确保其图层绘制处于开启状态；调用方持有 inputMu 并已提高帧率，界面操作结束时停止全部标签页的绘制
func (worker *Worker) selectChat(ctx context.Context, tab *chatTab) error {
	if worker.getSelected() == tab.contextID {
		return nil
	}
	expr := fmt.Sprintf(selectTabExpression, tab.contextID)
	if worker.options.Headless && !worker.options.liveView {
		expr = fmt.Sprintf(selectTabAndRenderExpression, tab.contextID)
	}
	if _, err := worker.chromeEvaluate(ctx, expr); err != nil {
		return fmt.Errorf("选中标签页: %w", err)
	}
	if err := worker.client.waitFor(ctx, tab.contextID, `document.visibilityState === 'visible'`, 10*time.Second); err != nil {
		return fmt.Errorf("等待标签页可见: %w", err)
	}
	worker.setSelected(tab.contextID)
	return nil
}
