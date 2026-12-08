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

	"github.com/Mag1cFall/AIStudio2API/internal/waa/prooftime"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

// GenerateTurn 是在页面界面运行的一轮 GenerateContent：Body 第 ProofStart 到 ProofEnd 字节是 proof 字段，发送时换成页面应用为 Digest 取得的 proof；Digest 为 binding 的 SHA-256 十六进制，Result 是最后一个 user 轮次为函数结果时官网用户在函数调用块中输入的函数结果，其余为空
type GenerateTurn struct {
	Body       []byte
	ProofStart int
	ProofEnd   int
	Digest     string
	Result     string
	// Step 在界面运行进入每个界面步骤与页面发出 GenerateContent 时调用，为空时不报告
	Step func(GenerateStep)
}

// GenerateStep 是界面运行一轮 GenerateContent 所在的界面步骤，取值为步骤说明
type GenerateStep string

const (
	// StepAcquireTab 等待空闲的界面对话标签页
	StepAcquireTab GenerateStep = "取得标签页"
	// StepLockInput 等待其他请求的界面操作结束
	StepLockInput GenerateStep = "等待其他请求的界面操作"
	// StepSelectTab 选中标签页并等上一轮生成结束
	StepSelectTab GenerateStep = "选中标签页"
	// StepNewChat 点 New chat 并丢弃当前对话
	StepNewChat GenerateStep = "新开对话"
	// StepPastePrompt 点击输入框并粘贴提示词
	StepPastePrompt GenerateStep = "粘贴提示词"
	// StepWaitRunnable 等官网 Run 按钮可点
	StepWaitRunnable GenerateStep = "等待 Run 可点"
	// StepClickRun 点击 Run
	StepClickRun GenerateStep = "点击 Run"
	// StepClickRerun 点击最后一轮的 Rerun
	StepClickRerun GenerateStep = "点击 Rerun"
	// StepPasteResult 在函数调用块中点击函数响应输入框并粘贴函数结果
	StepPasteResult GenerateStep = "粘贴函数结果"
	// StepClickSubmit 点击函数调用块的提交按钮
	StepClickSubmit GenerateStep = "点击提交"
	// StepWaitSent 点击后等页面应用发出 GenerateContent
	StepWaitSent GenerateStep = "等待页面发出请求"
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
)

// report 报告界面运行进入 step
func (turn GenerateTurn) report(step GenerateStep) {
	if turn.Step != nil {
		turn.Step(step)
	}
}

// stepTimeout 返回界面运行在 step 等满 limit 的错误
func stepTimeout(step GenerateStep, limit time.Duration) error {
	return fmt.Errorf("界面运行停在%s，%s 内没有完成", step, limit)
}

// chatTab 是运行界面对话的标签页
type chatTab struct {
	contextID string
	page      pageHandle
	// busy 表示标签页正在运行一轮对话
	busy bool
	// contents 是标签页上一轮成功完成的 GenerateContent 的 contents，页面没有对话或上一轮未成功完成时为空
	contents []json.RawMessage
	// model 是标签页当前选中的官网模型（models/<id> 形式），用于减少重复切模型操作
	model string
	// desiredModel 是本标签页最近请求期望使用的官网模型，在页面空闲时间内异步切换
	desiredModel string
	// unselectable 记录在该标签页模型选择面板中未找到的官网模型，避免后续请求反复打开面板
	unselectable map[string]bool
	// resetting 表示一轮对话结束后正在后台新开对话、空闲切模型或页面正在原标签页重新载入
	resetting bool
	// idlePrepTimer 在标签页就绪或后台清空后短暂静置且无新请求到来时触发后台空闲准备（按需切模型、预装常驻拦截与预悬停 Run），由 worker.mu 保护
	idlePrepTimer *time.Timer
	// idlePrepCancel 在前台请求需要标签页时取消正在进行的后台空闲准备，由 worker.mu 保护
	idlePrepCancel context.CancelFunc
	// runHovered 表示空闲准备或后台新开对话后指针已沿微弧悬停在 Run 按钮上，由 worker.mu 保护
	runHovered bool
	// unsent 表示输入框或函数响应输入框中留有已粘贴、页面没有发出的输入，下一轮全选后粘贴，原本要 Rerun 时先开新对话
	unsent bool
	// activeGen 是本标签页当前正在进行的 Generate 会话，供常驻 BiDi 拦截器并发安全读取
	activeGen atomic.Pointer[generateSession]
	// genIntercept 保存本标签页预挂的常驻 GenerateContent BiDi 拦截器清理函数，由 worker.mu 保护
	genIntercept func()
	// countIntercept 与 countInterceptTimer 保存未切 UI 模型时延迟清理的伴随 CountTokens 拦截器，由 worker.mu 保护
	countIntercept      func()
	countInterceptTimer *time.Timer
}

// stopIdlePrepare 停止标签页上尚未触发或进行中的后台空闲准备；调用方持有 worker.mu
func stopIdlePrepare(tab *chatTab) {
	if tab.idlePrepTimer != nil {
		tab.idlePrepTimer.Stop()
		tab.idlePrepTimer = nil
	}
	if tab.idlePrepCancel != nil {
		tab.idlePrepCancel()
		tab.idlePrepCancel = nil
	}
}

// takeTabGenIntercept 取出并清空标签页上预挂的常驻 GenerateContent 拦截器清理函数；调用方持有 worker.mu
func takeTabGenIntercept(tab *chatTab) func() {
	cleanup := tab.genIntercept
	tab.genIntercept = nil
	return cleanup
}

// takeTabCountIntercept 取出并清空标签页上挂起的 CountTokens 拦截器清理函数；调用方持有 worker.mu
func takeTabCountIntercept(tab *chatTab) func() {
	if tab.countInterceptTimer != nil {
		tab.countInterceptTimer.Stop()
		tab.countInterceptTimer = nil
	}
	cleanup := tab.countIntercept
	tab.countIntercept = nil
	return cleanup
}

// setTabCountIntercept 在标签页上挂起伴随 CountTokens 拦截器的延迟清理，替换并立即返回此前残留的清理函数
func (worker *Worker) setTabCountIntercept(tab *chatTab, cleanup func(), delay time.Duration) {
	worker.mu.Lock()
	previous := takeTabCountIntercept(tab)
	if cleanup != nil && !worker.closed {
		tab.countIntercept = cleanup
		var timer *time.Timer
		timer = time.AfterFunc(delay, func() {
			worker.mu.Lock()
			if tab.countInterceptTimer != timer {
				worker.mu.Unlock()
				return
			}
			tab.countInterceptTimer = nil
			fn := tab.countIntercept
			tab.countIntercept = nil
			worker.mu.Unlock()
			if fn != nil {
				fn()
			}
		})
		tab.countInterceptTimer = timer
	}
	worker.mu.Unlock()
	if previous != nil {
		previous()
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

// generateContents 返回 GenerateContent 正文的 contents
func generateContents(body []byte) ([]json.RawMessage, error) {
	var fields []json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || len(fields) < 2 {
		return nil, fmt.Errorf("GenerateContent 正文缺少 contents: %v", err)
	}
	var contents []json.RawMessage
	if err := json.Unmarshal(fields[1], &contents); err != nil {
		return nil, fmt.Errorf("解析 GenerateContent contents: %w", err)
	}
	return contents, nil
}

// generateModel 返回 GenerateContent 正文的模型全名（models/<id>），无效时返回空串
func generateModel(body []byte) string {
	var fields []json.RawMessage
	if json.Unmarshal(body, &fields) != nil || len(fields) == 0 {
		return ""
	}
	var model string
	if json.Unmarshal(fields[0], &model) != nil {
		return ""
	}
	return fullModelName(strings.TrimSpace(model))
}

// fullModelName 把模型名规范为带 models/ 前缀的形式，空串返回空串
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

// countTokensPath 是官网伴随 CountTokens 的 RPC 路径
const countTokensPath = "/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/CountTokens"

// contentRole 返回 wire 轮次 [parts, role] 的角色
func contentRole(content json.RawMessage) string {
	var fields []json.RawMessage
	var role string
	if json.Unmarshal(content, &fields) == nil && len(fields) > 1 {
		_ = json.Unmarshal(fields[1], &role)
	}
	return role
}

// contentText 返回 wire 轮次各 Part 去掉空字符后的非空文本以空格连接的结果
func contentText(content json.RawMessage) string {
	var fields []json.RawMessage
	var parts [][]json.RawMessage
	if json.Unmarshal(content, &fields) != nil || len(fields) == 0 || json.Unmarshal(fields[0], &parts) != nil {
		return ""
	}
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		var text string
		if len(part) > 1 && json.Unmarshal(part[1], &text) == nil {
			if text = strings.ReplaceAll(text, "\x00", ""); text != "" {
				values = append(values, text)
			}
		}
	}
	return strings.Join(values, " ")
}

// GeneratePrompt 返回 GenerateContent 正文最后一个轮次去掉空字符后的文本，即官网用户在输入框中粘贴的提示词；最后一个轮次不是带非空文本的 user 轮次时返回 false
func GeneratePrompt(body []byte) (string, bool) {
	contents, err := generateContents(body)
	if err != nil || len(contents) == 0 || contentRole(contents[len(contents)-1]) != "user" {
		return "", false
	}
	text := contentText(contents[len(contents)-1])
	return text, text != ""
}

// lastUserParts 返回 GenerateContent 正文最后一个轮次是 user 轮次时它的各 Part，否则为 nil
func lastUserParts(body []byte) [][]json.RawMessage {
	contents, err := generateContents(body)
	if err != nil || len(contents) == 0 || contentRole(contents[len(contents)-1]) != "user" {
		return nil
	}
	var turn []json.RawMessage
	var parts [][]json.RawMessage
	if json.Unmarshal(contents[len(contents)-1], &turn) != nil || len(turn) == 0 || json.Unmarshal(turn[0], &parts) != nil {
		return nil
	}
	return parts
}

// GenerateAttachments 返回 GenerateContent 正文最后一个 user 轮次中内联数据、Drive 文件与外部媒体 Part 的个数，即官网用户在输入框中加入的附件数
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

// nextChatAction 按标签页上一轮的 contents 判断本轮的操作：contents 相同时 Rerun，在上一轮后追加 model 与 user 两轮时继续当前对话，上一轮 contents 为空时在当前对话后直接输入，其余情况先开新对话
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

// generateArmFunction 是在页面上为下一次 Run 安装一次性钩子的函数声明，仅拦截 makerSuite[page.key] 注入 digest 与点击取消护栏，不改写 XMLHttpRequest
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

// chromeStreamBridgeFunction 在浏览器主窗口界面层一次性预装常驻流式响应桥，按标签页 contextID 与 GenerateContent 路径自动捕获响应头、经 nsIStreamListenerTee 与 nsIStreamConverterService 实时解压并按 "streamId|payload" 推回，全程不接触页面主世界与 XMLHttpRequest，且 beforeRequestSent 回调零主窗口往返
const chromeStreamBridgeFunction = `emit => {
  if (window.__aistudioBridge) return;
  const { NetUtil } = ChromeUtils.importESModule("resource://gre/modules/NetUtil.sys.mjs");
  const { NetworkUtils } = ChromeUtils.importESModule("resource://devtools/shared/network-observer/NetworkUtils.sys.mjs");
  const { NavigableManager } = ChromeUtils.importESModule("chrome://remote/content/shared/NavigableManager.sys.mjs");
  const armedByContext = new Map();
  const boundByChannelId = new Map();
  const activeByStream = new Map();
  const statusErrorMessage = code => code === Cr.NS_BINDING_ABORTED
    ? "AbortError: The operation was aborted."
    : "NetworkError when attempting to fetch resource.";
  const matchContextId = httpChannel => {
    try {
      const bcId = NetworkUtils.getChannelBrowsingContextID(httpChannel);
      const bc = BrowsingContext.get(bcId);
      if (!bc) return "";
      return NavigableManager.getIdForBrowsingContext(bc) || NavigableManager.getIdForBrowsingContext(bc.top) || "";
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
  const observer = {
    observe(subject, topic) {
      if (topic === "http-on-modify-request") {
        if (armedByContext.size === 0) return;
        let httpChannel;
        try { httpChannel = subject.QueryInterface(Ci.nsIHttpChannel); } catch (_) { return; }
        if (httpChannel.requestMethod !== "POST") return;
        let filePath = "";
        try { filePath = httpChannel.URI.filePath; } catch (_) { return; }
        if (!filePath.endsWith("` + generateContentPath + `")) return;
        const ctxId = matchContextId(httpChannel);
        if (!ctxId) return;
        const streamId = armedByContext.get(ctxId);
        if (!streamId) return;
        const key = channelKey(httpChannel);
        if (!key) return;
        armedByContext.delete(ctxId);
        boundByChannelId.set(key, streamId);
        return;
      }
      if (boundByChannelId.size === 0) return;
      let httpChannel;
      try { httpChannel = subject.QueryInterface(Ci.nsIHttpChannel); } catch (_) { return; }
      const key = channelKey(httpChannel);
      if (!key) return;
      const streamId = boundByChannelId.get(key);
      if (!streamId) return;
      boundByChannelId.delete(key);
      const send = payload => emit(streamId + "|" + payload);
      const state = {finished: false, pipe: null};
      activeByStream.set(streamId, state);
      const finishError = msg => {
        if (state.finished) return;
        state.finished = true;
        activeByStream.delete(streamId);
        try { state.pipe?.outputStream?.close(); } catch (_) {}
        try { state.pipe?.inputStream?.close(); } catch (_) {}
        send(JSON.stringify({error: msg}));
      };
      if (topic === "http-on-stop-request") {
        const code = httpChannel.status || 0;
        finishError(Components.isSuccessCode(code) ? "NetworkError: response ended without headers." : statusErrorMessage(code));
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
            const bytes = new Uint8Array(buf);
            let binary = "";
            for (let start = 0; start < bytes.length; start += 32768) {
              binary += String.fromCharCode(...bytes.subarray(start, start + 32768));
            }
            send(btoa(binary));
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
          activeByStream.delete(streamId);
          try { pipe.inputStream.close(); } catch (_) {}
          send(JSON.stringify({done: true}));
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
    },
  };
  Services.obs.addObserver(observer, "http-on-modify-request");
  Services.obs.addObserver(observer, "http-on-examine-response");
  Services.obs.addObserver(observer, "http-on-examine-cached-response");
  Services.obs.addObserver(observer, "http-on-stop-request");
  window.__aistudioBridge = {
    armContext(contextId, streamId) {
      armedByContext.set(String(contextId), String(streamId));
    },
    unarm(contextId, streamId) {
      const ctx = String(contextId), sid = String(streamId);
      if (armedByContext.get(ctx) === sid) armedByContext.delete(ctx);
      for (const [k, v] of boundByChannelId) {
        if (v === sid) boundByChannelId.delete(k);
      }
      const st = activeByStream.get(sid);
      if (st) {
        st.finished = true;
        activeByStream.delete(sid);
        try { st.pipe?.outputStream?.close(); } catch (_) {}
        try { st.pipe?.inputStream?.close(); } catch (_) {}
      }
    },
  };
}`

// ensureChromeStreamBridge 一次性在浏览器主窗口界面层安装常驻流式响应桥并启动单通道分发协程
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
	if _, err := worker.chromeCallFunction(ctx, chromeStreamBridgeFunction, bidiChannelArgument(bridgeChID)); err != nil {
		worker.client.closeChannel(bridgeChID)
		return fmt.Errorf("安装主窗口流式响应桥: %w", err)
	}
	bridgeCtx, cancel := context.WithCancel(context.Background())
	worker.bridgeMu.Lock()
	if worker.bridgeStreams == nil {
		worker.bridgeStreams = make(map[string]*bidiChannel)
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
				worker.bridgeMu.Lock()
				for _, ch := range worker.bridgeStreams {
					ch.finish(err)
				}
				worker.bridgeMu.Unlock()
				return
			}
			sid, payload, ok := strings.Cut(raw, "|")
			if !ok {
				continue
			}
			worker.bridgeMu.Lock()
			ch := worker.bridgeStreams[sid]
			worker.bridgeMu.Unlock()
			if ch != nil {
				ch.push(payload)
			}
		}
	}()
	return nil
}

// stopChromeStreamBridge 停止主窗口流式响应桥分发协程并关闭常驻桥通道
func (worker *Worker) stopChromeStreamBridge() {
	worker.bridgeMu.Lock()
	cancel := worker.bridgeCancel
	worker.bridgeCancel = nil
	worker.bridgeMu.Unlock()
	if cancel != nil {
		cancel()
	}
	worker.mu.Lock()
	chID := worker.chromeBridgeChID
	client := worker.client
	worker.chromeBridgeChID = ""
	worker.chromeBridgeReady = false
	worker.mu.Unlock()
	if chID != "" && client != nil {
		client.closeChannel(chID)
	}
}

// openBridgeStream 为单次 Generate 请求登记一个本地流接收通道
func (worker *Worker) openBridgeStream(streamID string) *bidiChannel {
	ch := &bidiChannel{notify: make(chan struct{}, 1)}
	worker.bridgeMu.Lock()
	if worker.bridgeStreams == nil {
		worker.bridgeStreams = make(map[string]*bidiChannel)
	}
	worker.bridgeStreams[streamID] = ch
	worker.bridgeMu.Unlock()
	return ch
}

// closeBridgeStream 注销单次 Generate 请求的本地流接收通道
func (worker *Worker) closeBridgeStream(streamID string) {
	worker.bridgeMu.Lock()
	delete(worker.bridgeStreams, streamID)
	worker.bridgeMu.Unlock()
}

// ensureTabGenerateIntercept 在标签页上预挂一条常驻 GenerateContent BiDi 请求拦截器，仅在 tab.activeGen 非空时替换正文，平时原样放行，消除每轮热路径装卸拦截器的 BiDi 往返
func (worker *Worker) ensureTabGenerateIntercept(ctx context.Context, tab *chatTab) error {
	worker.mu.Lock()
	installed := tab.genIntercept != nil
	worker.mu.Unlock()
	if installed {
		return nil
	}
	remove, err := worker.client.addRequestIntercept(ctx, []string{tab.contextID}, []interceptPattern{{Pathname: generateContentPath}}, func(hCtx context.Context, req interceptedRequest) requestContinue {
		if req.Method != http.MethodPost || !strings.HasSuffix(req.URL, generateContentPath) {
			return requestContinue{}
		}
		session := tab.activeGen.Load()
		if session == nil || !session.genHandled.CompareAndSwap(false, true) {
			return requestContinue{}
		}
		var proofMsg protectedMessage
		select {
		case proofMsg = <-session.proofCh:
		case <-hCtx.Done():
			select {
			case session.sentCh <- protectedMessage{Error: fmt.Sprintf("等待页面 proof 超时: %v", hCtx.Err())}:
			default:
			}
			return requestContinue{}
		}
		if proofMsg.Error != "" {
			select {
			case session.sentCh <- proofMsg:
			default:
			}
			return requestContinue{}
		}
		encodedProof, err := json.Marshal(proofMsg.Proof)
		if err != nil {
			select {
			case session.sentCh <- protectedMessage{Error: fmt.Sprintf("编码 proof 失败: %v", err)}:
			default:
			}
			return requestContinue{}
		}
		head := session.turn.Body[:session.turn.ProofStart]
		tail := session.turn.Body[session.turn.ProofEnd:]
		replaced := make([]byte, 0, len(head)+len(encodedProof)+len(tail))
		replaced = append(replaced, head...)
		replaced = append(replaced, encodedProof...)
		replaced = append(replaced, tail...)
		proofMsg.Sent = true
		select {
		case session.sentCh <- proofMsg:
		default:
		}
		return requestContinue{Body: replaced}
	})
	if err != nil {
		return fmt.Errorf("预挂 GenerateContent 常驻网络拦截: %w", err)
	}
	cleanup := func() {
		removeCtx, cancel := context.WithTimeout(context.Background(), pageReleaseTimeout)
		defer cancel()
		_ = remove(removeCtx)
	}
	worker.mu.Lock()
	if worker.closed || tab.genIntercept != nil {
		worker.mu.Unlock()
		cleanup()
		return nil
	}
	tab.genIntercept = cleanup
	worker.mu.Unlock()
	return nil
}

// rewriteCountTokensBody 将伴随 CountTokens 请求体中的模型名对齐为 targetModel，未变化时返回 false
func rewriteCountTokensBody(raw []byte, targetModel string) ([]byte, bool) {
	if targetModel == "" || len(raw) == 0 {
		return nil, false
	}
	var fields []json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) == 0 {
		return nil, false
	}
	var first string
	if json.Unmarshal(fields[0], &first) != nil || !strings.HasPrefix(first, "models/") {
		return nil, false
	}
	changed := false
	encodedTarget, err := json.Marshal(targetModel)
	if err != nil {
		return nil, false
	}
	if first != targetModel {
		fields[0] = encodedTarget
		changed = true
	}
	if len(fields) > 2 {
		var nested []json.RawMessage
		if json.Unmarshal(fields[2], &nested) == nil && len(nested) > 0 {
			var nestedModel string
			if json.Unmarshal(nested[0], &nestedModel) == nil && strings.HasPrefix(nestedModel, "models/") && nestedModel != targetModel {
				nested[0] = encodedTarget
				if updated, err := json.Marshal(nested); err == nil {
					fields[2] = updated
					changed = true
				}
			}
		}
	}
	if !changed {
		return nil, false
	}
	rewritten, err := json.Marshal(fields)
	if err != nil {
		return nil, false
	}
	return rewritten, true
}

// countTokensRewriteWindow 是未切 UI 模型时在 GenerateContent 收到响应头后继续拦截伴随 CountTokens 的保留窗口
const countTokensRewriteWindow = 4 * time.Second

// generateSession 管理单轮界面 Generate 的 proof 通道、流接收通道与可选伴随 CountTokens 拦截器
type generateSession struct {
	worker          *Worker
	tab             *chatTab
	requestID       string
	proofChannelID  string
	streamChannelID string
	proofChannel    *bidiChannel
	streamChannel   *bidiChannel
	targetModel     string
	turn            GenerateTurn

	proofCancel context.CancelFunc
	proofCh     chan protectedMessage
	sentCh      chan protectedMessage
	genHandled  atomic.Bool

	mu               sync.Mutex
	needCountRewrite bool
	bridgeArmed      bool
	removeCount      func(context.Context) error
	countCollectorID string
	countCleaned     bool
}

func newGenerateSession(worker *Worker, tab *chatTab, requestID string, turn GenerateTurn) (*generateSession, error) {
	proofChannelID := requestID + ":proof"
	proofChannel, err := worker.client.openChannel(proofChannelID)
	if err != nil {
		return nil, err
	}
	streamChannel := worker.openBridgeStream(requestID)
	proofCtx, proofCancel := context.WithCancel(context.Background())
	session := &generateSession{
		worker:          worker,
		tab:             tab,
		requestID:       requestID,
		proofChannelID:  proofChannelID,
		streamChannelID: requestID,
		proofChannel:    proofChannel,
		streamChannel:   streamChannel,
		targetModel:     generateModel(turn.Body),
		turn:            turn,
		proofCancel:     proofCancel,
		proofCh:         make(chan protectedMessage, 1),
		sentCh:          make(chan protectedMessage, 1),
	}
	go func() {
		msg, err := readProtectedMessage(proofCtx, proofChannel)
		if err != nil {
			if proofCtx.Err() == nil {
				errMsg := protectedMessage{Error: err.Error()}
				select {
				case session.proofCh <- errMsg:
				default:
				}
				select {
				case session.sentCh <- errMsg:
				default:
				}
			}
			return
		}
		select {
		case session.proofCh <- msg:
		default:
		}
		if msg.Error != "" {
			select {
			case session.sentCh <- msg:
			default:
			}
		}
	}()
	return session, nil
}

// cleanupCountIntercept 移除按需安装的伴随 CountTokens 拦截器与请求正文收集器，幂等可重复调用
func (session *generateSession) cleanupCountIntercept() {
	session.mu.Lock()
	if session.countCleaned {
		session.mu.Unlock()
		return
	}
	session.countCleaned = true
	remove := session.removeCount
	collector := session.countCollectorID
	session.removeCount = nil
	session.countCollectorID = ""
	session.mu.Unlock()
	if remove == nil && collector == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), pageReleaseTimeout)
	defer cancel()
	if remove != nil {
		_ = remove(ctx)
	}
	if collector != "" {
		_, _ = session.worker.client.command(ctx, "network.removeDataCollector", map[string]any{"collector": collector})
	}
}

// unwatchResponse 清理浏览器主窗口流式桥中本轮登记的上下文监听与活动流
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
	_, _ = session.worker.chromeEvaluate(ctx, fmt.Sprintf(`window.__aistudioBridge?.unarm(%q,%q)`, session.tab.contextID, session.streamChannelID))
}

// abort 彻底清理未进入响应体阶段的本轮会话资源
func (session *generateSession) abort() {
	session.proofCancel()
	session.worker.client.closeChannel(session.proofChannelID)
	session.worker.closeBridgeStream(session.streamChannelID)
	session.unwatchResponse()
	session.cleanupCountIntercept()
}

// closeProof 停止 proof 读取协程并关闭 proof 通道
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
	call    bool
	tail    []byte

	mu        sync.Mutex
	buffer    []byte
	done      bool
	completed bool
	closed    bool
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
			start := len(body.buffer)
			body.buffer, err = base64.StdEncoding.AppendDecode(body.buffer, []byte(value))
			if err != nil {
				return 0, fmt.Errorf("解码浏览器响应块: %w", err)
			}
			if !body.call {
				window := append(body.tail, body.buffer[start:]...)
				body.call = bytes.Contains(window, FunctionCallMarker)
				body.tail = window[max(len(window)-len(FunctionCallMarker)+1, 0):]
			}
			continue
		}
		var message protectedMessage
		if err := json.Unmarshal([]byte(value), &message); err != nil {
			return 0, fmt.Errorf("解析浏览器响应消息: %w", err)
		}
		if message.Error != "" || message.Done {
			body.done = true
			body.completed = message.Done && message.Error == ""
			body.session.worker.closeBridgeStream(body.session.streamChannelID)
		}
		if message.Error != "" {
			return 0, errors.New(message.Error)
		}
	}
	if len(body.buffer) == 0 {
		return 0, io.EOF
	}
	n := copy(target, body.buffer)
	body.buffer = body.buffer[n:]
	return n, nil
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

// generateCancelFunction 是让页面拦下界面运行还没有按下的点击的函数声明，参数为页面对象与请求 ID
const generateCancelFunction = `(page, id) => page.requests?.get(id)?.cancel()`

// Generate 在标签页界面运行一轮 GenerateContent
// 页面应用自己取 proof、构造请求头并发出请求，发送时正文换成 turn 的正文
// 最后一个 user 轮次是函数结果时，在最后一轮是其所回应函数调用的标签页中运行
// 一轮成功完成后在后台新开对话，回答为函数调用时留在当前对话；上游返回错误时下一轮在当前对话中继续
// 全部标签页都在运行对话时在新标签页中载入官网页面
func (worker *Worker) Generate(ctx context.Context, turn GenerateTurn) (*ProtectedResponse, error) {
	contents, err := generateContents(turn.Body)
	if err != nil {
		return nil, err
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
	response, err := worker.generate(ctx, tab, unboost, turn, contents, prompt)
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
	turn.report(StepLockInput)
	if err := worker.lockInputWithin(ctx, inputLockTimeout); err != nil {
		tab.activeGen.CompareAndSwap(session, nil)
		unboost()
		session.abort()
		if ctx.Err() == nil {
			err = stepTimeout(StepLockInput, inputLockTimeout)
		}
		return nil, err
	}
	locked := time.Now()
	prooftime.Observe(ctx, prooftime.Lock, locked.Sub(inputStarted))
	turned := make(chan error, 1)
	go func() {
		defer worker.inputMu.Unlock()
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
		prooftime.Observe(ctx, prooftime.Interaction, time.Since(locked))
		return nil, worker.abandonProtectedRequest(ctx, tab.contextID, tab.page, requestID, err)
	}
	tab.activeGen.CompareAndSwap(session, nil)
	session.closeProof()
	turn.report(StepSent)
	sent.observe(ctx, locked)
	worker.mu.Lock()
	tab.contents = nil
	tab.unsent = false
	worker.mu.Unlock()
	status, header, err := readResponseHead(ctx, session.streamChannel)
	if err != nil {
		unboost()
		session.abort()
		return nil, errors.Join(err, worker.stopTurn(tab))
	}
	if session.needCountRewrite {
		worker.setTabCountIntercept(tab, session.cleanupCountIntercept, countTokensRewriteWindow)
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
				if ok {
					worker.mu.Lock()
					tab.contents = contents
					worker.mu.Unlock()
				}
				worker.releaseChat(tab, ok && !call)
				worker.unboostAfter(unboost, responseUnboostDelay)
			},
		},
	}, nil
}

// errTurnInputTimeout 是一轮界面输入超过 turnInputTimeout 时输入上下文的结束原因
var errTurnInputTimeout = errors.New("界面输入超时")

// startTurn 在标签页上关闭页面启动后出现的已知弹层，完成本轮的界面输入（输入框没有焦点时先点击输入框；函数结果在最后一轮的函数调用块中输入并提交），安装一次性钩子后以可信指针移向并点击 Run 或 Rerun，进入每个界面步骤时调用 step；调用方持有 inputMu
// input 是界面操作使用的上下文：ctx 被取消只在两次操作之间生效，页面不会停在确认弹窗等操作中途
func (worker *Worker) startTurn(ctx, input context.Context, tab *chatTab, turn GenerateTurn, contents []json.RawMessage, prompt string, requestID string, step func(GenerateStep)) error {
	client := worker.client
	step(StepSelectTab)
	if err := worker.selectChat(input, tab); err != nil {
		return err
	}
	if err := client.waitFor(ctx, tab.contextID, `!`+generationRunningExpression, 15*time.Second); err != nil {
		return fmt.Errorf("等待上一轮生成结束: %w", err)
	}
	dismissed, err := dismissKnownOverlays(input, client, tab.contextID)
	if err != nil {
		return err
	}
	worker.mu.Lock()
	action := nextChatAction(tab.contents, contents)
	hovered := tab.runHovered && dismissed == 0
	tab.runHovered = false
	if tab.unsent && action == chatRerun {
		action = chatNew
	}
	worker.mu.Unlock()
	if turn.Result != "" {
		return worker.submitResult(ctx, input, tab, turn, requestID, step)
	}
	if action == chatNew {
		hovered = false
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
		focused, err := client.evaluate(input, tab.contextID, promptFocusedExpression)
		if err != nil {
			return fmt.Errorf("检查官网输入框焦点: %w", err)
		}
		if focused["value"] != true {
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
			if err := pressKeys(input, client, tab.contextID, selectAllKeyActions(client.rhythm.Sample())); err != nil {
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
		return worker.clickArmed(ctx, tab, requestID, rerunButtonSelector, "官网 Rerun 按钮", pointerMoveDuration)
	}
	step(StepClickRun)
	return worker.clickArmedAt(ctx, tab, requestID, runButtonSelector, "官网 Run 按钮", hovered, pointerMoveDuration)
}

// clickArmed 以可信指针用 move 毫秒移到已安装一次性钩子的标签页上 selector 匹配的可见按钮并点击，name 为错误中的按钮名；ctx 在点击前结束时不点击，点击期间结束时让页面拦下还没有按下的这次点击，两种情况都返回 ctx 的错误
func (worker *Worker) clickArmed(ctx context.Context, tab *chatTab, requestID, selector, name string, move int) error {
	return worker.clickArmedAt(ctx, tab, requestID, selector, name, false, move)
}

// clickArmedAt 在已安装一次性钩子的标签页上点击 selector 匹配的可见按钮；hovered 为真且指针仍在按钮可见矩形内时原地按下抬起，否则沿微弧用 move 毫秒移到按钮后点击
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

// arm 在标签页上复用预挂的常驻 GenerateContent 拦截器与主窗口流式桥，并行安装 generateArmFunction 一次性钩子与主窗口上下文监听，仅在页面模型未对齐时按需安装伴随 CountTokens 拦截器
func (worker *Worker) arm(ctx context.Context, tab *chatTab, turn GenerateTurn, requestID string) error {
	session := tab.activeGen.Load()
	if session == nil {
		return errors.New("安装界面运行钩子: 缺少活动会话")
	}
	worker.setTabCountIntercept(tab, nil, 0)
	// 首次运行若空闲预挂尚未完成则就地预装常驻桥与常驻 GenerateContent 拦截器，之后每轮零装卸开销
	if err := parallel(
		func() error { return worker.ensureChromeStreamBridge(ctx) },
		func() error { return worker.ensureTabGenerateIntercept(ctx, tab) },
	); err != nil {
		return err
	}
	worker.mu.Lock()
	needCountRewrite := session.targetModel != "" && tab.model != session.targetModel
	worker.mu.Unlock()
	tasks := []func() error{
		func() error {
			if _, err := worker.chromeEvaluate(ctx, fmt.Sprintf(`window.__aistudioBridge.armContext(%q,%q)`, tab.contextID, session.streamChannelID)); err != nil {
				return fmt.Errorf("登记浏览器流式响应监听: %w", err)
			}
			session.mu.Lock()
			session.bridgeArmed = true
			session.mu.Unlock()
			return nil
		},
		func() error {
			if _, err := worker.client.callFunction(ctx, tab.contextID, generateArmFunction, tab.page, requestID, turn.Digest, bidiChannelArgument(session.proofChannelID)); err != nil {
				return fmt.Errorf("安装界面运行钩子: %w", err)
			}
			return nil
		},
	}
	if needCountRewrite {
		tasks = append(tasks, func() error {
			collectorResp, err := worker.client.command(ctx, "network.addDataCollector", map[string]any{
				"dataTypes":          []string{"request"},
				"maxEncodedDataSize": 1_000_000,
				"contexts":           []string{tab.contextID},
			})
			if err != nil {
				slog.Warn("安装 CountTokens 请求正文收集器失败，跳过伴随 CountTokens 改写", "error", err)
				return nil
			}
			countCollector, _ := collectorResp["collector"].(string)
			var countHandled atomic.Bool
			remove, err := worker.client.addRequestIntercept(ctx, []string{tab.contextID}, []interceptPattern{{Pathname: countTokensPath}}, func(hCtx context.Context, req interceptedRequest) requestContinue {
				if req.Method != http.MethodPost || !strings.HasSuffix(req.URL, countTokensPath) {
					return requestContinue{}
				}
				if !countHandled.CompareAndSwap(false, true) {
					return requestContinue{}
				}
				raw, err := worker.client.requestData(hCtx, req.RequestID, countCollector)
				go worker.setTabCountIntercept(tab, nil, 0)
				if err != nil {
					return requestContinue{}
				}
				if rewritten, ok := rewriteCountTokensBody(raw, session.targetModel); ok {
					return requestContinue{Body: rewritten}
				}
				return requestContinue{}
			})
			if err != nil {
				_, _ = worker.client.command(context.WithoutCancel(ctx), "network.removeDataCollector", map[string]any{"collector": countCollector})
				slog.Warn("安装 CountTokens 网络拦截失败，跳过伴随 CountTokens 改写", "error", err)
				return nil
			}
			session.mu.Lock()
			session.needCountRewrite = true
			session.removeCount = remove
			session.countCollectorID = countCollector
			session.mu.Unlock()
			return nil
		})
	}
	if err := parallel(tasks...); err != nil {
		session.unwatchResponse()
		session.cleanupCountIntercept()
		return err
	}
	return nil
}

const (
	// modelSelectorCardSelector 是运行设置面板中打开模型选择面板的卡片按钮
	modelSelectorCardSelector = "button.model-selector-card"
	// modelSelectorAllTabSelector 是模型选择面板中的分类页签按钮（VE 274388）
	modelSelectorAllTabSelector = `button[jslog*="274388"]`
	// modelSelectorSearchInputSelector 是模型选择抽屉顶部的搜索输入框
	modelSelectorSearchInputSelector = `.cdk-overlay-pane input, [role="dialog"] input, ms-model-selector-v3 input, ms-model-selector input, input[aria-label="Search"]`
	// modelOptionButtonSelector 是模型选择面板中的一行模型按钮
	modelOptionButtonSelector = "button.content-button"
	// targetModelAttrSelector 是 markModelRowFunction 为目标模型行打上的临时属性选择器
	targetModelAttrSelector = `button.content-button[data-aistudio-target-model="1"]`
	// runSettingsToggleSelector 是窄屏下展开运行设置抽屉的按钮
	runSettingsToggleSelector = `button[aria-label="Toggle run settings panel"]`
	// runSettingsCloseSelector 是窄屏下关闭运行设置抽屉的按钮
	runSettingsCloseSelector = `button[aria-label="Close run settings panel"]`
)

// coldPrepareDelay 为标签页首次就绪后立即安排预装常驻拦截与预悬停 Run 的延迟（不打开模态抽屉）
var coldPrepareDelay = 50 * time.Millisecond

// idleModelSwitchDelay 为响应结束后页面确实静置无紧随请求再启动后台切模型抽屉的空闲时长，避免在连续对话间隔中打开抽屉被新请求打断
var idleModelSwitchDelay = 5 * time.Second

// modelPanelSlidInExpression 判断整个模型选择抽屉容器已完全滑入视口水平范围（抽屉静止贴右边界时 r.right == innerWidth，搜索结果为空时同样成立；无外层抽屉容器的最小页面回退检查可见模型行）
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

// modelPanelClosedExpression 判断模型选择面板已关闭（无可见模型行且无可见抽屉搜索框）
const modelPanelClosedExpression = `![
  ...document.querySelectorAll('button.content-button'),
  ...document.querySelectorAll('.cdk-overlay-pane input, [role="dialog"] input, ms-model-selector-v3 input, ms-model-selector input'),
].some(node => node.checkVisibility({visibilityProperty: true}))`

// markModelRowFunction 在模型选择面板的可见行中精确匹配模型 ID，命中时滚入视口中央并确认可点击后打上 data-aistudio-target-model="1" 返回 "found"，若滚后仍不在视口则返回 "offscreen"，未命中返回当前可见行数
const markModelRowFunction = `(modelID) => {
  for (const el of document.querySelectorAll('[data-aistudio-target-model]')) el.removeAttribute('data-aistudio-target-model');
  const visible = el => el.checkVisibility({visibilityProperty: true});
  const rows = [...document.querySelectorAll('button.content-button')].filter(visible);
  const match = rows.find(row => {
    const sub = row.querySelector('.model-subtitle')?.textContent.trim();
    if (sub) return sub === modelID;
    if (row.getAttribute('data-model-id') === modelID) return true;
    return row.textContent.trim().split(/\s+/).includes(modelID);
  });
  if (!match) return String(rows.length);
  const clickable = el => {
    const r = el.getBoundingClientRect();
    if (r.width <= 0 || r.height <= 0) return false;
    if (r.left < 0 || r.top < 0 || r.right > window.innerWidth + 1 || r.bottom > window.innerHeight + 1) return false;
    const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
    return Boolean(hit && (hit === el || el.contains(hit)));
  };
  match.scrollIntoView({block: 'center', inline: 'nearest'});
  if (!clickable(match)) match.scrollIntoView({block: 'end', inline: 'nearest'});
  if (!clickable(match)) return 'offscreen';
  match.setAttribute('data-aistudio-target-model', '1');
  return 'found';
}`

// modelAllTabLabelPattern 返回匹配模型选择面板中 All/全部 分类按钮文字的正则（官网首位按钮可能是 "4" 等专题分类）
func modelAllTabLabelPattern() string {
	labels := map[string]string{
		"en": "All", "zh-CN": "全部", "ja": "すべて|全て", "fr": "Tous", "de": "Alle", "es": "Todos",
	}
	return "^(" + labels["en"] + "|" + labels["zh-CN"] + "|" + labels["ja"] + "|" + labels["fr"] + "|" + labels["de"] + "|" + labels["es"] + ")$"
}

// switchModel 在页面空闲时间内经官网模型选择面板切换到 model，对齐 2712 界面遥测与伴随 CountTokens；先在当前列表查找并滚入视口中央，未列出时使用抽屉内搜索框或 All 分类筛选，仍未找到则按 Escape 关闭并记入 tab.unselectable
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
	urlModel, err := client.evaluateString(ctx, tab.contextID, `new URL(location.href).searchParams.get('model') || ''`)
	if err == nil && fullModelName(urlModel) == model {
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
			_ = pressKeys(closeCtx, client, tab.contextID, selectAllKeyActions(client.rhythm.Sample()))
			_ = pressKeys(closeCtx, client, tab.contextID, []map[string]any{
				{"type": "keyDown", "value": "\uE003"}, pause(25), {"type": "keyUp", "value": "\uE003"},
			})
		}
		_ = pressKeys(closeCtx, client, tab.contextID, []map[string]any{
			{"type": "keyDown", "value": "\uE00C"}, pause(25), {"type": "keyUp", "value": "\uE00C"},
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
	mark, err := client.callFunctionString(ctx, tab.contextID, markModelRowFunction, wantID)
	if err != nil {
		return err
	}
	if mark != "found" && mark != "offscreen" {
		searched := false
		hasSearch, _ := client.evaluateBool(ctx, tab.contextID, `[...document.querySelectorAll('`+modelSelectorSearchInputSelector+`')].some(node => { const r = node.getBoundingClientRect(); return node.checkVisibility({visibilityProperty: true}) && r.width > 0 && r.left >= 0 && r.right <= window.innerWidth + 1; })`)
		if hasSearch {
			if found, clickErr := client.pointer(ctx, tab.contextID, modelSelectorSearchInputSelector, "", true, pointerMoveDuration); clickErr == nil && found {
				_ = pressKeys(ctx, client, tab.contextID, selectAllKeyActions(client.rhythm.Sample()))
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
				mark, err = client.callFunctionString(ctx, tab.contextID, markModelRowFunction, wantID)
				if err != nil || mark == "found" || mark == "offscreen" {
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
	if mark != "found" {
		closePanel()
		worker.mu.Lock()
		if tab.unselectable == nil {
			tab.unselectable = make(map[string]bool)
		}
		tab.unselectable[model] = true
		worker.mu.Unlock()
		return nil
	}
	if err := worker.click(ctx, tab.contextID, targetModelAttrSelector, "", "官网模型行 "+wantID, pointerMoveDuration); err != nil {
		return err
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

// selectAllKeyActions 返回按账户节奏在有焦点的输入框按 Ctrl+A 全选的可信键盘动作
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

// errInputEnded 表示本轮界面输入已经结束
var errInputEnded = errors.New("界面输入已结束")

// waitSent 等页面应用发出本轮 GenerateContent 并返回发出标记，turned 送出本轮界面输入的结果；页面在界面输入结束前发出时立即返回发出标记，没有提前发出时等界面输入结束后报告 StepWaitSent 并继续等待，输入失败时返回它的错误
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

// waitStarted 在界面输入结束后等页面应用发出本轮 GenerateContent 并返回发出标记；页面忙于处理时随之等待，开始运行后最多等 pageSendTimeout，点击后页面空闲时持续没有开始运行或弹出对话框时以页面给出的原因失败
func (worker *Worker) waitStarted(ctx context.Context, tab *chatTab, requestID string, sentCh <-chan protectedMessage) (protectedMessage, error) {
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
		if len(state.Dialogs) > 0 || checks == runSettleChecks {
			return protectedMessage{}, fmt.Errorf("点击 Run 后页面没有开始运行: %s", state.reason())
		}
	}
}

// sentProof 返回通道上第一条消息表示的发送结果，页面已发出 GenerateContent 时返回带 proof 与取 proof 分项耗时的发出标记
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
	tab.unsent = false
	worker.mu.Unlock()
	return nil
}

// stopTurn 像官网用户一样点击标签页上的 Stop 中止本轮生成，生成已结束时不操作
func (worker *Worker) stopTurn(tab *chatTab) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	worker.lockInput()
	defer worker.inputMu.Unlock()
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

// click 以可信指针用 move 毫秒移到 contextID 标签页上 selector 与 pattern 匹配的可见元素并点击，name 为错误中的元素名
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

// clickHovered 在指针仍命中目标元素可见矩形时原地按下抬起，否则按 move 毫秒沿自然微弧移动后再点击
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

// acquireChat 取得一个空闲的界面对话标签页并标为忙碌：优先选同模型的空白标签页，其次选其余空白标签页，再选空闲的非空白标签页（不抢占等待函数结果的标签页）；没有空闲标签页时等待后台新开对话或新建标签页
func (worker *Worker) acquireChat(ctx context.Context, model string) (*chatTab, error) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	waited := false
	for {
		if worker.closed {
			return nil, errors.New("Camoufox runtime 已关闭")
		}
		resetting := false
		var cleanSame, clean, fallbackSame, fallback *chatTab
		for _, tab := range worker.chats {
			if !tab.busy {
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
			chosen.busy = true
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
		if !resetting && !worker.chatOpening {
			if waited && worker.chatOpenErr != nil {
				return nil, worker.chatOpenErr
			}
			worker.openChat()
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

// openChat 在后台新建标签页并载入官网页面，结束后把它作为空闲标签页加入或记下失败原因，并唤醒等待标签页的请求；期间发生重新载入时关闭该旧标签页；调用方持有 mu
func (worker *Worker) openChat() {
	worker.chatOpening, worker.chatOpenErr = true, nil
	generation := worker.reloads
	options := worker.options
	options.StartupProgress = nil
	go func() {
		tab, err := worker.loadChat(context.Background(), options)
		worker.mu.Lock()
		closed := worker.closed
		stale := worker.reloads != generation
		if stale {
			worker.chatOpenErr = nil
		} else {
			worker.chatOpenErr = err
		}
		worker.chatOpening = false
		if err == nil && !closed && !stale {
			worker.chats = append(worker.chats, tab)
			worker.syncReadyPages()
		} else if err == nil && worker.selected == tab.contextID {
			worker.selected = ""
		}
		worker.notifyChats()
		worker.mu.Unlock()
		if err == nil && !closed && stale {
			if closeErr := worker.closeTab(tab.contextID); closeErr != nil {
				slog.Warn("关闭重新载入前新开的 Camoufox 标签页失败", "context", tab.contextID, "error", closeErr)
			}
		}
	}()
}

// loadChat 新建标签页、提高刷新帧率并选中后在其中载入官网页面，返回空闲的界面对话标签页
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
	worker.inputMu.Unlock()
	if err != nil {
		return nil, errors.Join(err, worker.closeTab(contextID))
	}
	loaded, err := worker.openPage(ctx, options, contextID)
	if err != nil {
		return nil, errors.Join(err, worker.closeTab(contextID))
	}
	return &chatTab{contextID: contextID, page: loaded.page, model: fullModelName(options.Model)}, nil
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
	worker.notifyChats()
	worker.mu.Unlock()
	worker.finishRequest(tab.contextID)
}

// triggerIdlePrepare 在页面确实空闲（无前台请求占用或等待）时后台完成切模型与提前聚焦输入框；一旦有前台请求到来立即取消并释放标签页，不增加请求等待
func (worker *Worker) triggerIdlePrepare(tab *chatTab, timer *time.Timer) {
	worker.mu.Lock()
	if worker.closed || tab.idlePrepTimer != timer || tab.busy || tab.resetting ||
		worker.chatsChanged != nil || worker.inputWaiters.Load() > 0 || !slices.Contains(worker.chats, tab) {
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
	worker.syncReadyPages()
	worker.notifyChats()
	worker.mu.Unlock()
	worker.finishRequest(tab.contextID)
	if err != nil && !closed && !errors.Is(err, context.Canceled) {
		slog.Warn("Camoufox 空闲准备标签页失败", "model", targetModel, "error", err)
	}
}

// runIdlePrepare 在不阻塞前台操作的前提下选中标签页，按需切换模型并提前点击聚焦输入框，若前台开始等待或上下文被取消则立即放弃
func (worker *Worker) runIdlePrepare(ctx context.Context, tab *chatTab, targetModel string) error {
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return err
	}
	defer unboost()
	worker.lockInputIdle()
	defer worker.inputMu.Unlock()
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
	// 空闲时预装常驻流式响应桥与常驻 GenerateContent 拦截器，使请求到来时热路径零装卸开销
	if err := worker.ensureChromeStreamBridge(ctx); err != nil {
		return err
	}
	if err := worker.ensureTabGenerateIntercept(ctx, tab); err != nil {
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
	if !worker.closed && !tab.busy && !tab.resetting && tab.idlePrepTimer == nil && worker.chatsChanged == nil && worker.inputWaiters.Load() == 0 {
		var prepTimer *time.Timer
		prepTimer = time.AfterFunc(coldPrepareDelay, func() {
			worker.triggerIdlePrepare(tab, prepTimer)
		})
		tab.idlePrepTimer = prepTimer
	}
	worker.mu.Unlock()
}

// resetChat 像官网用户开始新话题一样在标签页上点 New chat 并丢弃当前对话，结束后标签页变为空闲；若期望模型与页面模型尚不一致则再安排可中断的空闲切模型
func (worker *Worker) resetChat(tab *chatTab) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := worker.clearChat(ctx, tab)
	cancel()
	worker.mu.Lock()
	closed := worker.closed
	tab.busy, tab.resetting = false, false
	needIdleSwitch := !closed && tab.desiredModel != "" && tab.desiredModel != tab.model && !tab.unselectable[tab.desiredModel] &&
		worker.chatsChanged == nil && worker.inputWaiters.Load() == 0
	if needIdleSwitch && tab.idlePrepTimer == nil {
		var prepTimer *time.Timer
		prepTimer = time.AfterFunc(idleModelSwitchDelay, func() {
			worker.triggerIdlePrepare(tab, prepTimer)
		})
		tab.idlePrepTimer = prepTimer
	}
	worker.syncReadyPages()
	worker.notifyChats()
	worker.mu.Unlock()
	worker.finishRequest(tab.contextID)
	if err != nil && !closed {
		slog.Warn("Camoufox 标签页新开对话失败", "context", tab.contextID, "error", err)
	}
}

// clearChat 在标签页上等上一轮生成结束、关闭已知弹层后点 New chat 清空对话，预装常驻拦截、确保输入框有焦点并把指针沿微弧移到 Run 按钮上
func (worker *Worker) clearChat(ctx context.Context, tab *chatTab) error {
	unboost, err := worker.boostFrames(ctx)
	if err != nil {
		return err
	}
	defer unboost()
	worker.lockInputIdle()
	defer worker.inputMu.Unlock()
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
	if err := worker.ensureTabGenerateIntercept(ctx, tab); err != nil {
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

// selectChat 选中标签页；调用方持有 inputMu 并已提高帧率，界面操作结束时停止选中标签页的绘制
func (worker *Worker) selectChat(ctx context.Context, tab *chatTab) error {
	worker.mu.Lock()
	selected := worker.selected
	worker.mu.Unlock()
	if selected == tab.contextID {
		return nil
	}
	if _, err := worker.chromeEvaluate(ctx, fmt.Sprintf(selectTabExpression, tab.contextID)); err != nil {
		return fmt.Errorf("选中标签页: %w", err)
	}
	if err := worker.client.waitFor(ctx, tab.contextID, `document.visibilityState === 'visible'`, 10*time.Second); err != nil {
		return fmt.Errorf("等待标签页可见: %w", err)
	}
	worker.mu.Lock()
	worker.selected = tab.contextID
	worker.mu.Unlock()
	return nil
}
