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
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/i18n"
)

// ProtectedResponse 表示由固定指纹浏览器流式返回的 MakerSuite 响应，Proof 为界面运行时页面应用写入请求的 proof
type ProtectedResponse struct {
	StatusCode int
	Header     http.Header
	Body       io.ReadCloser
	Proof      string
}

type protectedSentKey struct{}

// WithProtectedSent 注册受保护请求实际发出到上游时的回调
func WithProtectedSent(ctx context.Context, onSent func()) context.Context {
	if onSent == nil {
		return ctx
	}
	return context.WithValue(ctx, protectedSentKey{}, onSent)
}

// ProtectedSent 返回上下文中注册的受保护请求发出回调，没有时返回 nil
func ProtectedSent(ctx context.Context) func() {
	onSent, _ := ctx.Value(protectedSentKey{}).(func())
	return onSent
}

// protectedMessage 是受保护请求 BiDi 通道上以 '{' 开头的控制消息，其余消息为 Base64 正文块
// 消息顺序：界面运行时先发带 proof 的发出标记，随后是状态码与响应头，最后是结束标记或错误
type protectedMessage struct {
	Sent  bool   `json:"sent"`
	Proof string `json:"proof"`
	pageProofTiming
	Status  int         `json:"status"`
	Headers [][2]string `json:"headers"`
	Done    bool        `json:"done"`
	Error   string      `json:"error"`
}

// protectedSendKey 为一次 WebDriver Pause（U+E00B）可信按键，用于以用户激活触发页面发出受保护请求
var protectedSendKey = []any{map[string]any{"type": "key", "id": "keyboard", "actions": []any{
	map[string]any{"type": "keyDown", "value": ""},
	map[string]any{"type": "keyUp", "value": ""},
}}}

// protectedGrantBatch 是 Go 端每消费多少个正文块向页面授予一次额度，页面的初始额度为它的两倍
const protectedGrantBatch = 4

// protectedPump 在页面内流式转发 request.xhr 的响应头、正文块与结束/错误标记到 BiDi 通道
// 正文按 65536 UTF-16 码元分块（避开代理对截断）以 UTF-8 Base64 发送，并受 request.credit 流控
// 依赖外层函数作用域提供 page、id、request、failure、loaded、next 与 emit
const protectedPump = `
  (async () => {
    try {
      while ((!request.xhr || request.xhr.readyState < 2) && !failure) await next();
      if (failure) throw new Error(failure);
      const xhr = request.xhr;
      const lines = xhr.getAllResponseHeaders().split(/\r\n/).filter(Boolean);
      emit(JSON.stringify({status: xhr.status, headers: lines.map(line => [line.slice(0, line.indexOf(":")), line.slice(line.indexOf(":") + 1).trim()])}));
      const encoder = new TextEncoder();
      for (let sent = 0;;) {
        const text = xhr.responseText;
        if (sent < text.length) {
          while (request.credit <= 0 && !failure) await new Promise(resolve => request.resume = resolve);
          if (failure) throw new Error(failure);
          let end = Math.min(text.length, sent + 65536);
          if (end < text.length && text.charCodeAt(end - 1) >= 0xd800 && text.charCodeAt(end - 1) <= 0xdbff) end--;
          const block = encoder.encode(text.slice(sent, end));
          let binary = "";
          for (let start = 0; start < block.length; start += 32768) {
            binary += String.fromCharCode(...block.subarray(start, start + 32768));
          }
          emit(btoa(binary));
          request.credit--;
          sent = end;
          continue;
        }
        if (failure) throw new Error(failure);
        if (loaded) break;
        await next();
      }
      emit(JSON.stringify({done: true}));
    } catch (error) {
      emit(JSON.stringify({error: String(error)}));
    } finally {
      page.requests.delete(id);
    }
  })();
`

// protectedSend 在页面内通过 XMLHttpRequest 发起受保护请求并经 protectedPump 流式回传响应
// activate 非空时等待下一次可信按键并在捕获阶段拦截该按键后发出，初始流控额度 credit=8
const protectedSend = `(page, id, url, headers, body, activate, emit) => {
  const xhr = new XMLHttpRequest();
  const request = {xhr, credit: 8, resume: null};
  (page.requests ||= new Map()).set(id, request);
  let loaded = false, failure = "", wake = null;
  const changed = () => {
    wake?.();
    wake = null;
  };
  const next = () => new Promise(resolve => wake = resolve);
  const send = () => {
    xhr.open("POST", url);
    xhr.withCredentials = true;
    for (const [name, value] of JSON.parse(headers)) xhr.setRequestHeader(name, value);
    xhr.onreadystatechange = xhr.onprogress = changed;
    xhr.onload = () => {
      loaded = true;
      changed();
    };
    xhr.onerror = () => {
      failure = "NetworkError when attempting to fetch resource.";
      changed();
    };
    xhr.onabort = () => {
      failure = "AbortError: The operation was aborted.";
      changed();
      request.resume?.();
    };
    xhr.send(body);
  };
  const keydown = event => {
    if (!event.isTrusted) return;
    event.preventDefault();
    event.stopImmediatePropagation();
    removeEventListener("keydown", keydown, true);
    send();
  };
  const keyup = event => {
    if (!event.isTrusted) return;
    event.preventDefault();
    event.stopImmediatePropagation();
    removeEventListener("keyup", keyup, true);
  };
  request.release = () => {
    page.pause?.release(send);
    removeEventListener("keydown", keydown, true);
    removeEventListener("keyup", keyup, true);
    if (xhr.readyState === 0) {
      failure = "AbortError: The operation was aborted.";
      changed();
    }
  };
  if (activate) {
    if (page.pause) {
      page.pause.arm(send);
    } else {
      addEventListener("keydown", keydown, true);
      addEventListener("keyup", keyup, true);
    }
  } else {
    send();
  }
` + protectedPump + `}`

const protectedCancel = `(page, id) => {
  const request = page.requests?.get(id);
  request?.release();
  request?.xhr?.abort();
  request?.resume?.();
  page.requests?.delete(id);
}`

const protectedGrant = `(page, id, count) => {
  const request = page.requests?.get(id);
  if (!request) return;
  request.credit += Number(count);
  request.resume?.();
  request.resume = null;
}`

// SendProtected 通过固定指纹 Camoufox 页面发送受保护请求，保留原生 TLS、HTTP/2、Cookie 与页面指纹
// 请求头带 Priority: u=0 时经一次可信 Pause 按键激活后发出
func (worker *Worker) SendProtected(ctx context.Context, rawURL string, headers http.Header, body []byte) (response *ProtectedResponse, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	shown := worker.showRequest(ctx, i18n.Translate(i18n.Console, "正在处理请求"))
	defer func() { shown(response, err) }()
	worker.lockInput()
	worker.mu.Lock()
	if worker.closed {
		err := worker.closedErrorLocked()
		worker.mu.Unlock()
		worker.unlockInput()
		return nil, err
	}
	client := worker.client
	contextID, page := worker.beginRequest()
	worker.mu.Unlock()
	worker.unlockInput()
	response, err = worker.sendProtected(ctx, client, contextID, page, rawURL, headers, body)
	if err != nil {
		worker.finishRequest(contextID)
	}
	return response, err
}

func (worker *Worker) sendProtected(ctx context.Context, client *bidiClient, contextID string, page pageHandle, rawURL string, headers http.Header, body []byte) (*ProtectedResponse, error) {
	pageHeaders := browserRequestHeaders(headers)
	requestID := rand.Text()
	if strings.HasSuffix(rawURL, generateContentPath) {
		leaveDirect, err := worker.enterDirectGenerate(ctx, contextID)
		if err != nil {
			return nil, fmt.Errorf("浏览器发送受保护请求: %w", err)
		}
		defer leaveDirect()
		worker.mu.Lock()
		bridged := worker.chromeBridgeReady
		worker.mu.Unlock()
		if bridged {
			for index, header := range pageHeaders {
				if header[0] == "Content-Type" {
					pageHeaders[index][1] = header[1] + directGenerateMark
				}
			}
		}
	}
	encodedHeaders, err := json.Marshal(pageHeaders)
	if err != nil {
		return nil, fmt.Errorf("编码浏览器请求头: %w", err)
	}
	channel, err := client.openChannel(requestID)
	if err != nil {
		return nil, fmt.Errorf("浏览器发送受保护请求: %w", err)
	}
	activate := ""
	if headers.Get("Priority") == "u=0" {
		activate = "keydown"
	}
	if activate != "" {
		// 挂捕获阶段键盘监听并派发 Pause 键须与页面键盘输入（如 Ctrl+V）串行，避免吞掉并发按键
		if err := worker.lockInputWithin(ctx, 5*time.Second); err != nil {
			client.closeChannel(requestID)
			return nil, fmt.Errorf("浏览器发送受保护请求: %w", err)
		}
	}
	startCtx, cancelStart := context.WithTimeout(ctx, 5*time.Second)
	_, err = client.callFunction(startCtx, contextID, protectedSend, page, requestID, rawURL, string(encodedHeaders), string(body), activate, bidiChannelArgument(requestID))
	if err == nil && activate != "" {
		_, err = client.command(startCtx, "input.performActions", map[string]any{"context": contextID, "actions": protectedSendKey})
	}
	cancelStart()
	if activate != "" {
		worker.unlockInput()
	}
	if err != nil {
		return nil, worker.abandonProtectedRequest(ctx, contextID, page, requestID, fmt.Errorf("浏览器发送受保护请求: %w", err))
	}
	if onSent := ProtectedSent(ctx); onSent != nil {
		onSent()
	}
	status, header, err := readResponseHead(ctx, channel)
	if err != nil {
		return nil, worker.abandonProtectedRequest(ctx, contextID, page, requestID, err)
	}
	bodyCtx, cancelBody := context.WithCancel(ctx)
	return &ProtectedResponse{
		StatusCode: status,
		Header:     header,
		Body: &protectedResponseBody{
			ctx: bodyCtx, cancel: cancelBody, worker: worker, contextID: contextID, page: page, requestID: requestID, channel: channel,
		},
	}, nil
}

func readResponseHead(ctx context.Context, channel *bidiChannel) (int, http.Header, error) {
	metadata, err := readProtectedMessage(ctx, channel)
	if err == nil && metadata.Error != "" {
		err = errors.New(metadata.Error)
	}
	if err != nil {
		return 0, nil, err
	}
	header := make(http.Header, len(metadata.Headers)+1)
	for _, pair := range metadata.Headers {
		header.Add(pair[0], pair[1])
	}
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "application/json+protobuf")
	}
	return metadata.Status, header, nil
}

func readProtectedMessage(ctx context.Context, channel *bidiChannel) (protectedMessage, error) {
	value, err := channel.next(ctx)
	if err != nil {
		return protectedMessage{}, err
	}
	var message protectedMessage
	if err := json.Unmarshal([]byte(value), &message); err != nil {
		return message, fmt.Errorf("解析浏览器响应消息: %w", err)
	}
	return message, nil
}

func browserRequestHeaders(headers http.Header) [][2]string {
	order := []string{
		"X-AIStudio-G1-Tier",
		"X-AIStudio-Visit-Id",
		"X-Goog-Ext-519733851-bin",
		"X-Goog-Api-Key",
		"X-Goog-AuthUser",
		"Authorization",
		"Content-Type",
		"X-User-Agent",
	}
	result := make([][2]string, 0, len(order))
	for _, name := range order {
		if value := strings.TrimSpace(headers.Get(name)); value != "" {
			result = append(result, [2]string{name, value})
		}
	}
	return result
}

// SetCookies 按 storage state 的 Cookie 格式写入固定指纹浏览器
func (worker *Worker) SetCookies(ctx context.Context, encoded []byte) error {
	var cookies []storageCookie
	if err := json.Unmarshal(encoded, &cookies); err != nil {
		return fmt.Errorf("解析 Cookie: %w", err)
	}
	worker.mu.Lock()
	if worker.closed {
		err := worker.closedErrorLocked()
		worker.mu.Unlock()
		return err
	}
	worker.mu.Unlock()
	return worker.applyCookies(ctx, cookies, false)
}

// chromeReadCookiesExpression 经主窗口 Services.cookies.cookies 导出指定 userContextId 的全部 Cookie
// 同时保留 CHIPS/dFPI 分区键
const chromeReadCookiesExpression = `(() => {
  const ucid = %d;
  const sameSiteName = value => {
    if (value === Ci.nsICookie.SAMESITE_LAX) return "Lax";
    if (value === Ci.nsICookie.SAMESITE_STRICT) return "Strict";
    if (value === Ci.nsICookie.SAMESITE_NONE) return "None";
    return "";
  };
  const formatPartitionKey = raw => {
    if (!raw || !raw.startsWith("(") || !raw.endsWith(")")) return "";
    const parts = raw.slice(1, -1).split(",");
    if (parts.length < 2 || !parts[0] || !parts[1]) return "";
    if (parts.length === 2) return parts[0] + "://" + parts[1];
    if (parts.length === 3 && /^\d+$/.test(parts[2])) return parts[0] + "://" + parts[1] + ":" + parts[2];
    return raw;
  };
  const out = [];
  for (const c of Services.cookies.cookies) {
    if ((c.originAttributes?.userContextId || 0) !== ucid) continue;
    if (!c.name || !c.host || !c.path) continue;
    const item = {
      name: c.name,
      value: c.value,
      domain: c.host,
      path: c.path,
      expires: c.isSession ? -1 : Math.round(c.expiry / 1000),
      httpOnly: Boolean(c.isHttpOnly),
      secure: Boolean(c.isSecure),
    };
    const ss = sameSiteName(c.sameSite);
    if (ss) item.sameSite = ss;
    const pk = formatPartitionKey(c.originAttributes?.partitionKey || "");
    if (pk) item.partitionKey = pk;
    out.push(item);
  }
  return JSON.stringify(out);
})()`

// StorageCookies 导出当前固定指纹浏览器 Cookie 并保留 CHIPS/dFPI 分区键，启动时写入的 Cookie 保持写入顺序，之后出现的 Cookie 排在其后
func (worker *Worker) StorageCookies(ctx context.Context) ([]byte, error) {
	worker.mu.Lock()
	if worker.closed {
		err := worker.closedErrorLocked()
		worker.mu.Unlock()
		return nil, err
	}
	client := worker.client
	order := worker.cookieOrder
	ucid := worker.userContextID
	userContext := worker.userContext
	worker.mu.Unlock()
	var cookies []storageCookie
	if res, err := worker.chromeEvaluate(ctx, fmt.Sprintf(chromeReadCookiesExpression, ucid)); err == nil {
		if raw, ok := res["value"].(string); ok && raw != "" {
			if err := json.Unmarshal([]byte(raw), &cookies); err != nil {
				return nil, fmt.Errorf("解析浏览器 Cookie: %w", err)
			}
		}
	} else {
		partitionContext := userContext
		if partitionContext == "" {
			partitionContext = "default"
		}
		params := map[string]any{
			"partition": map[string]any{"type": "storageKey", "userContext": partitionContext},
		}
		result, err := client.command(ctx, "storage.getCookies", params)
		if err != nil {
			return nil, fmt.Errorf("导出浏览器 Cookie: %w", err)
		}
		items, _ := result["cookies"].([]any)
		cookies = make([]storageCookie, 0, len(items))
		for _, raw := range items {
			value, _ := raw.(map[string]any)
			if cookie, ok := decodeStorageCookie(value); ok {
				cookies = append(cookies, cookie)
			}
		}
	}
	rank := func(cookie storageCookie) int {
		if index, installed := order[cookie.key()]; installed {
			return index
		}
		return len(order)
	}
	sort.SliceStable(cookies, func(left, right int) bool {
		if leftRank, rightRank := rank(cookies[left]), rank(cookies[right]); leftRank != rightRank {
			return leftRank < rightRank
		}
		if cookies[left].Domain != cookies[right].Domain {
			return cookies[left].Domain < cookies[right].Domain
		}
		if cookies[left].Name != cookies[right].Name {
			return cookies[left].Name < cookies[right].Name
		}
		return cookies[left].Path < cookies[right].Path
	})
	return json.Marshal(cookies)
}

// reportCookies 在后台把浏览器当前的 Cookie 交给 options.CookiesChanged，进行中又有变化时结束后再交一次
func (worker *Worker) reportCookies() {
	if worker.options.CookiesChanged == nil || worker.cookieChanges.Add(1) > 1 {
		return
	}
	go func() {
		for {
			pending := worker.cookieChanges.Load()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			// 浏览器已结束时读取失败，此前的变化已经交出
			if cookies, err := worker.StorageCookies(ctx); err == nil {
				worker.options.CookiesChanged(cookies)
			}
			cancel()
			if worker.cookieChanges.CompareAndSwap(pending, 0) {
				return
			}
		}
	}()
}

type protectedResponseBody struct {
	ctx    context.Context
	cancel context.CancelFunc
	worker *Worker
	// contextID 与 page 是发出请求的标签页与其中的 WAA 页面对象
	contextID string
	page      pageHandle
	requestID string
	channel   *bidiChannel
	// stop 在正文读完前关闭时中止请求，为空时在页面中止 XHR
	stop func() error
	// release 在关闭时结束请求所在的标签页使用，参数表示正文已正常读完与正文中出现了函数调用；为空时按受保护请求结束
	release func(completed, call bool)

	// mu 保护其后各字段
	mu sync.Mutex
	responseChunks
	consumed int
	closed   bool
}

// responseChunks 是页面经 BiDi 通道分块送出的响应正文，由所在正文的 mu 保护
type responseChunks struct {
	// buffer 是已解码、尚未读走的正文
	buffer []byte
	// call 表示正文中出现了函数调用 Part，tail 是已解码正文末尾不足一个标记长度的字节
	call bool
	tail []byte
	// done 表示页面已送出全部正文或报错，completed 表示正文完整
	done      bool
	completed bool
}

// decode 解码一个 base64 响应块并检查其中是否出现函数调用
func (chunks *responseChunks) decode(value string) error {
	start := len(chunks.buffer)
	var err error
	if chunks.buffer, err = base64.StdEncoding.AppendDecode(chunks.buffer, []byte(value)); err != nil {
		return fmt.Errorf("解码浏览器响应块: %w", err)
	}
	if !chunks.call {
		window := append(chunks.tail, chunks.buffer[start:]...)
		chunks.call = bytes.Contains(window, FunctionCallMarker)
		chunks.tail = window[max(len(window)-len(FunctionCallMarker)+1, 0):]
	}
	return nil
}

// control 处理页面送出的结束或出错消息，返回页面报告的错误
func (chunks *responseChunks) control(value string) error {
	var message protectedMessage
	if err := json.Unmarshal([]byte(value), &message); err != nil {
		return fmt.Errorf("解析浏览器响应消息: %w", err)
	}
	if message.Error != "" {
		chunks.done = true
		return errors.New(message.Error)
	}
	chunks.done, chunks.completed = message.Done, message.Done
	return nil
}

// take 读走已解码的正文，没有剩余时返回 io.EOF
func (chunks *responseChunks) take(target []byte) (int, error) {
	if len(chunks.buffer) == 0 {
		return 0, io.EOF
	}
	n := copy(target, chunks.buffer)
	if chunks.buffer = chunks.buffer[n:]; len(chunks.buffer) == 0 {
		chunks.buffer = nil
	}
	return n, nil
}

func (body *protectedResponseBody) Read(target []byte) (int, error) {
	body.mu.Lock()
	defer body.mu.Unlock()
	if body.closed {
		return 0, io.ErrClosedPipe
	}
	for len(body.buffer) == 0 && !body.done {
		value, err := body.channel.next(body.ctx)
		if err := body.ctx.Err(); err != nil {
			return 0, err
		}
		if err != nil {
			body.done = true
			return 0, errors.Join(err, body.worker.cancelProtectedRequest(body.contextID, body.page, body.requestID))
		}
		if !strings.HasPrefix(value, "{") {
			if err := body.decode(value); err != nil {
				return 0, err
			}
			if body.consumed++; body.consumed == protectedGrantBatch {
				body.consumed = 0
				if _, err := body.worker.client.callFunction(body.ctx, body.contextID, protectedGrant, body.page, body.requestID, strconv.Itoa(protectedGrantBatch)); err != nil {
					return 0, fmt.Errorf("浏览器继续读取受保护响应: %w", err)
				}
			}
			continue
		}
		err = body.control(value)
		if body.done {
			body.worker.client.closeChannel(body.requestID)
		}
		if err != nil {
			return 0, err
		}
	}
	return body.take(target)
}

func (body *protectedResponseBody) Close() error {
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
	} else {
		defer body.worker.finishRequest(body.contextID)
	}
	if done {
		return nil
	}
	if body.stop != nil {
		body.worker.client.closeChannel(body.requestID)
		return body.stop()
	}
	return body.worker.cancelProtectedRequest(body.contextID, body.page, body.requestID)
}

// abandonProtectedRequest 在受保护请求出错时中止页面请求并返回 err，请求已取消时在后台中止，不等待忙碌的页面
func (worker *Worker) abandonProtectedRequest(ctx context.Context, contextID string, page pageHandle, requestID string, err error) error {
	if ctx.Err() != nil {
		go func() { _ = worker.cancelProtectedRequest(contextID, page, requestID) }()
		return err
	}
	return errors.Join(err, worker.cancelProtectedRequest(contextID, page, requestID))
}

func (worker *Worker) cancelProtectedRequest(contextID string, page pageHandle, requestID string) error {
	worker.client.closeChannel(requestID)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := worker.client.callFunction(ctx, contextID, protectedCancel, page, requestID)
	return err
}
