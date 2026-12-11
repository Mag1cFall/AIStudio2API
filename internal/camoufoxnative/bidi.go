package camoufoxnative

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

const bidiCommandTimeout = 150 * time.Second

type bidiClient struct {
	connection *websocket.Conn
	// writeLock 串行化连接写入，与 mu 不嵌套
	writeLock sync.Mutex
	// actionsMu 仅串行化共享浏览器内并发的“写剪贴板加 Ctrl+V”临界区，防止跨窗口覆盖系统剪贴板，不包前导停顿、普通按键与鼠标点击，不与 mu 嵌套
	actionsMu sync.Mutex
	// mu 保护连接可变状态：nextID、pending、channels、failure、denials、listener、pointerPos、
	// contextRhythms、contextPointerStyles、pageHandles、loads、localStoragePreloads、
	// intercepts、removingIntercepts 与 writeErr
	mu       sync.Mutex
	nextID   int
	pending  map[int]bidiPending
	channels map[string]*bidiChannel
	// failure 为读取连接失败的原因，之后的命令立即以它返回
	failure error
	// done 在读取连接失败时关闭
	done chan struct{}
	// accessTokenStatus 为最近一次 GenerateAccessToken 的响应状态
	accessTokenStatus atomic.Int64
	// multiContext 为真表示连接服务多个独立账户容器，拒绝态严格按 contextID 隔离而不波及无 context 参数命令
	multiContext bool
	// headed 为真表示浏览器以可见窗口运行，粘贴时共享宿主机系统剪贴板并改用全进程剪贴板锁
	headed bool
	// denials 按标签页 contextID 保存导航到官网拒绝页时的原因，该标签页之后的命令立即以它返回
	denials map[string]*AccessDenial
	// listener 接收 BiDi 事件，在读取连接的协程中调用
	listener func(map[string]any)
	// rhythm 是默认账户点击与粘贴的事件节奏，未登记按标签页覆盖时使用
	rhythm rhythm.Rhythm
	// pointerStyle 是默认账户持久化的指针移动与落点风格，未登记按标签页覆盖时使用
	pointerStyle PointerStyle
	// contextRhythms 与 contextPointerStyles 按标签页隔离多账户共享浏览器时的账户节奏与指针风格
	contextRhythms       map[string]rhythm.Rhythm
	contextPointerStyles map[string]PointerStyle
	// pointerPos 记录各标签页最近一次可信指针落点，供分段弧线轨迹计算起点
	pointerPos map[string]pointerPoint
	// pageHandles 记录各标签页最近由 pageObjectFunction 创建的页面对象句柄，供剪贴板激活复用
	pageHandles map[string]pageHandle
	// loads 是正在载入官网页面的标签页记下的网络状态，键为标签页的 context
	loads map[string]*pageLoad
	// localStoragePreloads 是各标签页载入前安装的 localStorage preload 脚本 ID，在 endLoad 时移除
	localStoragePreloads map[string]string
	// intercepts 是 addRequestIntercept 登记的 beforeRequestSent 回调，键为 BiDi intercept ID
	intercepts map[string]func(context.Context, interceptedRequest) requestContinue
	// removingIntercepts 是正在移除的 intercept ID，期间到达的阻塞请求直接原样放行
	removingIntercepts map[string]struct{}
	// browser 是提供这条连接的 Camoufox 进程，连接断开时据它判断浏览器是否已退出
	browser *browserProcess
	// writeErr 是第一次写出失败的原因，连接因此关闭时作为连接断开的原因
	writeErr error
}

// pageLoad 是一个标签页载入官网页面期间从网络事件记下的状态
type pageLoad struct {
	notify chan struct{}
	// responses 是目录 RPC 响应完成时的请求 ID，键为 RPC 方法名；由主窗口桥直接送达正文时值为 "bridge"
	responses map[string]string
	// rpcBodies 是主窗口桥直接解压缩并送达的目录 RPC 响应正文，键为 RPC 方法名
	rpcBodies map[string][]byte
	// headers 是页面第一个带 x-aistudio-visit-id 的 MakerSuite 请求的请求头，键为小写名称
	headers map[string]string
	// image 表示官方 WAA 程序的 /generate_204 图片请求已结束，网络错误与 204 一样在页面中以 error 事件结束
	image bool
	// bundle 是页面载入的官网前端主程序（boq-makersuite 的 m=_b 模块）地址
	bundle string
	// accessTokenRequest、accessTokenBody、accessTokenStatus 与 accessTokenAt 记录冷启动
	// GenerateAccessToken 的请求 ID、响应正文、状态码与完成时刻
	accessTokenRequest string
	accessTokenBody    []byte
	accessTokenStatus  int
	accessTokenAt      time.Time
}

type bidiPending struct {
	method   string
	response chan bidiResponse
}

type bidiCommandError struct {
	method  string
	code    string
	message string
}

func commandErrorContains(err error, text string) bool {
	var command *bidiCommandError
	return errors.As(err, &command) && strings.Contains(command.message, text)
}

func (err *bidiCommandError) Error() string {
	return fmt.Sprintf("BiDi %s 失败: %s", err.method, err.code+": "+err.message)
}

// newBiDiClient 创建 browser 进程上的 WebDriver BiDi 客户端，读取协程按命令 ID 交付响应并分发事件，多条命令可同时等待响应
func newBiDiClient(connection *websocket.Conn, browser *browserProcess) *bidiClient {
	client := &bidiClient{
		connection:           connection,
		pending:              make(map[int]bidiPending),
		channels:             make(map[string]*bidiChannel),
		done:                 make(chan struct{}),
		denials:              make(map[string]*AccessDenial),
		contextRhythms:       make(map[string]rhythm.Rhythm),
		contextPointerStyles: make(map[string]PointerStyle),
		pointerPos:           make(map[string]pointerPoint),
		pageHandles:          make(map[string]pageHandle),
		loads:                make(map[string]*pageLoad),
		localStoragePreloads: make(map[string]string),
		intercepts:           make(map[string]func(context.Context, interceptedRequest) requestContinue),
		removingIntercepts:   make(map[string]struct{}),
		browser:              browser,
	}
	go client.read()
	return client
}

type bidiResponse struct {
	result map[string]any
	err    error
}

// isCleanupCommand 判断 method 是否属于关闭或资源回收命令，页面触发拒绝跳转后仍须放行以释放拦截器、收集器、标签页与浏览器
func isCleanupCommand(method string, params map[string]any) bool {
	switch method {
	case "network.removeDataCollector", "network.removeIntercept",
		"script.removePreloadScript", "session.unsubscribe",
		"browsingContext.close", "browser.removeUserContext", "browser.close", "session.end":
		return true
	case "browsingContext.navigate":
		rawURL, _ := params["url"].(string)
		return rawURL == "about:blank"
	default:
		return false
	}
}

// commandContextID 提取 BiDi 命令参数指向的单个标签页 contextID，浏览器级或多标签页命令返回空串
func commandContextID(params map[string]any) string {
	if contextID, _ := params["context"].(string); contextID != "" {
		return contextID
	}
	if target, _ := params["target"].(map[string]any); target != nil {
		if contextID, _ := target["context"].(string); contextID != "" {
			return contextID
		}
	}
	if contexts, _ := params["contexts"].([]string); len(contexts) == 1 {
		return contexts[0]
	}
	return ""
}

// denialForLocked 返回 contextID 对应的页面拒绝原因，调用方持有 mu
// 经典单账户模式（!multiContext）下任意标签页命中拒绝页即令整条连接立即失败
func (client *bidiClient) denialForLocked(contextID string) *AccessDenial {
	if len(client.denials) == 0 {
		return nil
	}
	if !client.multiContext {
		if denial := client.denials[contextID]; denial != nil {
			return denial
		}
		if denial := client.denials[""]; denial != nil {
			return denial
		}
		for _, denial := range client.denials {
			if denial != nil {
				return denial
			}
		}
		return nil
	}
	if contextID != "" {
		if denial := client.denials[contextID]; denial != nil {
			return denial
		}
		return client.denials[""]
	}
	return client.denials[""]
}

// command 发送 BiDi 命令并等待响应，ctx 取消或超过 bidiCommandTimeout 时丢弃迟到响应并返回
// 写出失败时关闭连接并等待读取协程汇总真实断连原因，超时或取消时回退返回写出错误
func (client *bidiClient) command(ctx context.Context, method string, params map[string]any) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, bidiCommandTimeout)
	defer cancel()
	response := make(chan bidiResponse, 1)
	contextID := commandContextID(params)
	client.mu.Lock()
	if !isCleanupCommand(method, params) {
		if denial := client.denialForLocked(contextID); denial != nil {
			client.mu.Unlock()
			return nil, denial
		}
	}
	if client.failure != nil {
		failure := client.failure
		client.mu.Unlock()
		return nil, failure
	}
	client.nextID++
	id := client.nextID
	client.pending[id] = bidiPending{method: method, response: response}
	client.mu.Unlock()
	if err := client.write(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		client.mu.Lock()
		if client.writeErr == nil {
			client.writeErr = err
		}
		client.mu.Unlock()
		_ = client.connection.Close()
		select {
		case result := <-response:
			return nil, result.err
		case <-ctx.Done():
			client.forget(id)
			return nil, err
		}
	}
	select {
	case result := <-response:
		return result.result, result.err
	case <-ctx.Done():
		client.forget(id)
		return nil, ctx.Err()
	}
}

func (client *bidiClient) write(message map[string]any) error {
	client.writeLock.Lock()
	defer client.writeLock.Unlock()
	if err := client.connection.SetWriteDeadline(time.Now().Add(bidiCommandTimeout)); err != nil {
		return err
	}
	return client.connection.WriteJSON(message)
}

func (client *bidiClient) forget(id int) {
	client.mu.Lock()
	delete(client.pending, id)
	client.mu.Unlock()
}

// read 读取连接上的全部消息：带 ID 的交付给等待的命令，其余作为事件处理；连接出错时结束全部等待中的命令与通道
func (client *bidiClient) read() {
	for {
		var message map[string]any
		if err := client.connection.ReadJSON(&message); err != nil {
			client.fail(err)
			return
		}
		if id, ok := number(message["id"]); ok {
			client.respond(int(id), message)
			continue
		}
		client.observe(message)
	}
}

func (client *bidiClient) respond(id int, message map[string]any) {
	client.mu.Lock()
	pending, ok := client.pending[id]
	delete(client.pending, id)
	client.mu.Unlock()
	if !ok {
		return
	}
	if message["type"] != "success" {
		code, _ := message["error"].(string)
		detail, _ := message["message"].(string)
		pending.response <- bidiResponse{err: &bidiCommandError{method: pending.method, code: code, message: detail}}
		return
	}
	result, _ := message["result"].(map[string]any)
	pending.response <- bidiResponse{result: result}
}

// fail 记录连接失败并结束全部等待中的命令与通道：连接因写出失败而关闭时原因为写出错误，Camoufox 进程随之退出时为写明退出码与最近输出的 browserExited
func (client *bidiClient) fail(err error) {
	client.mu.Lock()
	if client.writeErr != nil {
		err = client.writeErr
	}
	client.mu.Unlock()
	failure := client.browser.exitFailure(browserExitWait)
	if failure == nil {
		failure = fmt.Errorf("BiDi 连接已断开: %w", err)
	}
	client.mu.Lock()
	client.failure = failure
	pending, channels := client.pending, client.channels
	client.pending, client.channels = map[int]bidiPending{}, map[string]*bidiChannel{}
	client.mu.Unlock()
	close(client.done)
	for _, item := range pending {
		item.response <- bidiResponse{err: failure}
	}
	for _, channel := range channels {
		channel.finish(failure)
	}
}

func (client *bidiClient) setListener(listener func(map[string]any)) {
	client.mu.Lock()
	client.listener = listener
	client.mu.Unlock()
}

// observe 在读取协程中分发 BiDi 事件：通知 listener、路由 script.message 与阻塞拦截请求
// 同时记录载入中标签页的目录 RPC、公共请求头、WAA 图片、GenerateAccessToken 状态与页面拒绝跳转
func (client *bidiClient) observe(message map[string]any) {
	client.mu.Lock()
	listener := client.listener
	client.mu.Unlock()
	if listener != nil && message["type"] == "event" {
		listener(message)
	}
	method, _ := message["method"].(string)
	params, _ := message["params"].(map[string]any)
	switch {
	case method == "script.message":
		name, _ := params["channel"].(string)
		client.mu.Lock()
		channel := client.channels[name]
		client.mu.Unlock()
		if channel == nil {
			return
		}
		data, _ := params["data"].(map[string]any)
		if handle, ok := data["handle"].(string); ok {
			channel.push(handle)
		} else {
			channel.push(remoteBytesValue(data))
		}
		return
	case method == "browsingContext.navigationStarted":
		rawURL, _ := params["url"].(string)
		navContextID, _ := params["context"].(string)
		if parsed, err := url.Parse(rawURL); err == nil {
			if denial := PageDenial(parsed); denial != nil {
				client.mu.Lock()
				if client.denials == nil {
					client.denials = make(map[string]*AccessDenial)
				}
				client.denials[navContextID] = denial
				if client.multiContext && navContextID != "" {
					if load := client.loads[navContextID]; load != nil && load.notify != nil {
						select {
						case load.notify <- struct{}{}:
						default:
						}
					}
				} else {
					for _, load := range client.loads {
						if load != nil && load.notify != nil {
							select {
							case load.notify <- struct{}{}:
							default:
							}
						}
					}
				}
				client.mu.Unlock()
			}
		}
		return
	case !strings.HasPrefix(method, "network."):
		return
	}
	request, _ := params["request"].(map[string]any)
	rawURL, _ := request["url"].(string)
	requestMethod, _ := request["method"].(string)
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return
	}
	contextID, _ := params["context"].(string)
	if method == "network.beforeRequestSent" {
		if blocked, _ := params["isBlocked"].(bool); blocked {
			client.maybeDispatchIntercept(contextID, params, request, rawURL, requestMethod)
		}
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	load := client.loads[contextID]
	signalLoad := func(l *pageLoad) {
		if l != nil && l.notify != nil {
			select {
			case l.notify <- struct{}{}:
			default:
			}
		}
	}
	if load != nil && (method == "network.responseCompleted" || method == "network.fetchError") && strings.EqualFold(parsed.Hostname(), "aistudio.google.com") && path.Base(parsed.Path) == "generate_204" {
		load.image = true
		signalLoad(load)
		return
	}
	if load != nil && method == "network.responseCompleted" && load.bundle == "" && FrontendBundle(parsed) {
		load.bundle = rawURL
		return
	}
	if !strings.EqualFold(parsed.Hostname(), "alkalimakersuite-pa.clients6.google.com") || requestMethod != http.MethodPost {
		return
	}
	if parsed.Path == accessTokenPath {
		response, _ := params["response"].(map[string]any)
		if status, ok := number(response["status"]); ok && method == "network.responseCompleted" {
			code := int(status)
			client.accessTokenStatus.Store(int64(code))
			if load != nil {
				load.accessTokenStatus = code
				load.accessTokenAt = time.Now()
				if code == http.StatusOK {
					load.accessTokenRequest, _ = request["request"].(string)
				} else {
					load.accessTokenRequest = ""
				}
			}
		}
	}
	if load == nil {
		return
	}
	if name := path.Base(parsed.Path); method == "network.responseCompleted" && slices.Contains(pageCatalogRPCs, name) {
		load.responses[name], _ = request["request"].(string)
		signalLoad(load)
	}
	if method != "network.beforeRequestSent" || load.headers != nil {
		return
	}
	headers := make(map[string]string)
	items, _ := request["headers"].([]any)
	for _, item := range items {
		header, _ := item.(map[string]any)
		name, _ := header["name"].(string)
		if name != "" {
			headers[strings.ToLower(name)] = remoteBytesValue(header["value"])
		}
	}
	if headers["x-aistudio-visit-id"] != "" {
		load.headers = headers
		signalLoad(load)
	}
}

// bidiChannel 按到达顺序缓存一个 script.message 通道收到的字符串，连接断开时以连接错误结束
type bidiChannel struct {
	mu     sync.Mutex
	queue  []string
	err    error
	notify chan struct{}
}

func (channel *bidiChannel) push(value string) {
	channel.mu.Lock()
	channel.queue = append(channel.queue, value)
	channel.mu.Unlock()
	select {
	case channel.notify <- struct{}{}:
	default:
	}
}

func (channel *bidiChannel) finish(err error) {
	channel.mu.Lock()
	channel.err = err
	channel.mu.Unlock()
	select {
	case channel.notify <- struct{}{}:
	default:
	}
}

func (channel *bidiChannel) next(ctx context.Context) (string, error) {
	for {
		channel.mu.Lock()
		if len(channel.queue) > 0 {
			value := channel.queue[0]
			channel.queue[0] = ""
			channel.queue = channel.queue[1:]
			if len(channel.queue) == 0 {
				channel.queue = nil
			}
			channel.mu.Unlock()
			return value, nil
		}
		err := channel.err
		channel.mu.Unlock()
		if err != nil {
			return "", err
		}
		select {
		case <-channel.notify:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// openChannel 注册一个 script.message 通道，作为 bidiChannelArgument 传入页面函数后接收该函数发出的消息
func (client *bidiClient) openChannel(name string) (*bidiChannel, error) {
	channel := &bidiChannel{notify: make(chan struct{}, 1)}
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.failure != nil {
		return nil, client.failure
	}
	client.channels[name] = channel
	return channel, nil
}

func (client *bidiClient) closeChannel(name string) {
	client.mu.Lock()
	delete(client.channels, name)
	client.mu.Unlock()
}

// installCookies 按 storage state 的顺序与分区逐个恢复 Cookie
func (client *bidiClient) installCookies(ctx context.Context, cookies []storageCookie) error {
	return client.installCookiesForContext(ctx, cookies, "")
}

// installCookiesForContext 按 storage state 的顺序与分区逐个恢复 Cookie，userContext 非空时限定写入该账户容器
func (client *bidiClient) installCookiesForContext(ctx context.Context, cookies []storageCookie, userContext string) error {
	for _, item := range cookies {
		cookie := map[string]any{
			"name":     item.Name,
			"value":    map[string]any{"type": "string", "value": item.Value},
			"domain":   item.Domain,
			"path":     item.Path,
			"httpOnly": item.HTTPOnly,
			"secure":   item.Secure,
		}
		if item.Expires > 0 {
			cookie["expiry"] = int64(math.Floor(item.Expires))
		}
		sameSite := strings.ToLower(item.SameSite)
		if sameSite == "strict" || sameSite == "lax" || sameSite == "none" && item.Secure {
			cookie["sameSite"] = sameSite
		}
		params := map[string]any{"cookie": cookie}
		var partition map[string]any
		if userContext != "" {
			partition = map[string]any{"type": "storageKey", "userContext": userContext}
		}
		if item.PartitionKey != "" {
			sourceOrigin := item.PartitionKey
			if strings.HasPrefix(sourceOrigin, "(") && strings.HasSuffix(sourceOrigin, ")") {
				parts := strings.Split(sourceOrigin[1:len(sourceOrigin)-1], ",")
				if len(parts) >= 2 && (parts[0] == "http" || parts[0] == "https") && parts[1] != "" {
					sourceOrigin = parts[0] + "://" + parts[1]
					if len(parts) >= 3 && parts[2] != "" {
						if _, portErr := strconv.Atoi(parts[2]); portErr == nil {
							sourceOrigin += ":" + parts[2]
						}
					}
				}
			} else if parsed, err := url.Parse(sourceOrigin); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" {
				sourceOrigin = parsed.Scheme + "://" + parsed.Host
			}
			if partition == nil {
				partition = map[string]any{"type": "storageKey"}
			}
			partition["sourceOrigin"] = sourceOrigin
		}
		if partition != nil {
			params["partition"] = partition
		}
		if _, err := client.command(ctx, "storage.setCookie", params); err != nil {
			if item.PartitionKey != "" {
				slog.Warn("跳过无法恢复的分区 Cookie", "name", item.Name, "domain", item.Domain, "partition_key", item.PartitionKey, "error", err)
				continue
			}
			return fmt.Errorf("写入 Cookie %s: %w", item.Name, err)
		}
	}
	return nil
}

const localStorageSandbox = "aistudio2api-storage"

// installLocalStorage 在站点脚本前恢复各 origin 的 localStorage，无有效条目时跳过，登记的 preload 在 endLoad 时移除
func (client *bidiClient) installLocalStorage(ctx context.Context, contextID string, origins []storageOrigin) error {
	values := make(map[string]map[string]string, len(origins))
	for _, origin := range origins {
		if len(origin.LocalStorage) == 0 {
			continue
		}
		items := make(map[string]string, len(origin.LocalStorage))
		for _, item := range origin.LocalStorage {
			items[item.Name] = item.Value
		}
		values[origin.Origin] = items
	}
	if len(values) == 0 {
		return nil
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return err
	}
	function := fmt.Sprintf(`() => {
  const all = %s;
  const current = all[location.origin];
  if (!current) return;
  for (const [name, value] of Object.entries(current)) {
    if (localStorage.getItem(name) === null) localStorage.setItem(name, value);
  }
}`, encoded)
	preload, err := client.command(ctx, "script.addPreloadScript", map[string]any{
		"functionDeclaration": function,
		"contexts":            []string{contextID},
		"sandbox":             localStorageSandbox,
	})
	if err != nil {
		return fmt.Errorf("安装 localStorage preload: %w", err)
	}
	if scriptID, _ := preload["script"].(string); scriptID != "" {
		client.mu.Lock()
		if client.localStoragePreloads == nil {
			client.localStoragePreloads = make(map[string]string)
		}
		client.localStoragePreloads[contextID] = scriptID
		client.mu.Unlock()
	}
	return nil
}

func (client *bidiClient) evaluate(ctx context.Context, contextID, expression string) (map[string]any, error) {
	result, err := client.command(ctx, "script.evaluate", map[string]any{
		"expression":   expression,
		"target":       map[string]any{"context": contextID},
		"awaitPromise": true,
	})
	if err != nil {
		return nil, err
	}
	if result["type"] == "exception" {
		encoded, _ := json.Marshal(result)
		return nil, fmt.Errorf("页面表达式异常: %s", encoded)
	}
	remote, _ := result["result"].(map[string]any)
	return remote, nil
}

// pageHandle 是 BiDi 为 Worker 持有的页面主世界对象句柄，页面脚本无法从全局对象访问该对象
type pageHandle string

// bidiChannelArgument 作为页面函数参数时成为向同名 script.message 通道发送消息的函数
type bidiChannelArgument string

func (client *bidiClient) callFunction(ctx context.Context, contextID, declaration string, arguments ...any) (map[string]any, error) {
	return client.invoke(ctx, contextID, declaration, arguments, map[string]any{})
}

func (client *bidiClient) callFunctionString(ctx context.Context, contextID, declaration string, arguments ...any) (string, error) {
	result, err := client.callFunction(ctx, contextID, declaration, arguments...)
	if err != nil {
		return "", err
	}
	value, _ := result["value"].(string)
	return value, nil
}

// callFunctionHandle 调用函数声明并由 BiDi 持有返回的对象，返回其句柄，函数返回非对象值时句柄为空
func (client *bidiClient) callFunctionHandle(ctx context.Context, contextID, declaration string, arguments ...any) (pageHandle, error) {
	result, err := client.invoke(ctx, contextID, declaration, arguments, map[string]any{
		"resultOwnership":      "root",
		"serializationOptions": map[string]any{"maxObjectDepth": 0},
	})
	if err != nil {
		return "", err
	}
	handle, _ := result["handle"].(string)
	if handle != "" && declaration == pageObjectFunction {
		client.setPageHandle(contextID, pageHandle(handle))
	}
	return pageHandle(handle), nil
}

// invoke 发送 script.callFunction，按参数类型映射 BiDi 值：
// pageHandle 传句柄引用，bidiChannelArgument 传通道，bool 与整数传对应类型，其余传字符串
func (client *bidiClient) invoke(ctx context.Context, contextID, declaration string, arguments []any, params map[string]any) (map[string]any, error) {
	values := make([]map[string]any, len(arguments))
	for index, argument := range arguments {
		switch item := argument.(type) {
		case pageHandle:
			values[index] = map[string]any{"handle": string(item)}
		case bidiChannelArgument:
			values[index] = map[string]any{"type": "channel", "value": map[string]any{"channel": string(item)}}
		case bool:
			values[index] = map[string]any{"type": "boolean", "value": item}
		case int:
			values[index] = map[string]any{"type": "number", "value": item}
		case int64:
			values[index] = map[string]any{"type": "number", "value": item}
		default:
			values[index] = map[string]any{"type": "string", "value": argument}
		}
	}
	params["functionDeclaration"] = declaration
	params["arguments"] = values
	target := map[string]any{"context": contextID}
	if sandbox, ok := params["sandbox"].(string); ok && sandbox != "" {
		target["sandbox"] = sandbox
		delete(params, "sandbox")
	}
	params["target"] = target
	params["awaitPromise"] = true
	result, err := client.command(ctx, "script.callFunction", params)
	if err != nil {
		return nil, err
	}
	if result["type"] == "exception" {
		encoded, _ := json.Marshal(result)
		return nil, fmt.Errorf("页面函数异常: %s", encoded)
	}
	remote, _ := result["result"].(map[string]any)
	return remote, nil
}

func (client *bidiClient) evaluateString(ctx context.Context, contextID, expression string) (string, error) {
	result, err := client.evaluate(ctx, contextID, expression)
	if err != nil {
		return "", err
	}
	value, _ := result["value"].(string)
	return value, nil
}

func (client *bidiClient) evaluateBool(ctx context.Context, contextID, expression string) (bool, error) {
	result, err := client.evaluate(ctx, contextID, expression)
	if err != nil {
		return false, err
	}
	value, _ := result["value"].(bool)
	return value, nil
}

const pagePollInterval = 50 * time.Millisecond

// waitFor 在 timeout 内轮询页面表达式为真，忽略导航期间可重试的上下文销毁错误
func (client *bidiClient) waitFor(ctx context.Context, contextID, expression string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready, err := client.evaluateBool(ctx, contextID, expression)
		if err != nil && !retryablePageEvaluation(err) {
			return err
		}
		if err == nil && ready {
			return nil
		}
		if err := waitContext(ctx, pagePollInterval); err != nil {
			return err
		}
	}
	return fmt.Errorf("等待页面条件超时: %s", expression)
}

func retryablePageEvaluation(err error) bool {
	var commandError *bidiCommandError
	if !errors.As(err, &commandError) || commandError.method != "script.evaluate" && commandError.method != "script.callFunction" {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(commandError.code))
	if code == "no such frame" || code == "no such browsing context" {
		return true
	}
	message := strings.ToLower(commandError.message)
	contextLost := strings.Contains(message, "browsing context") || strings.Contains(message, "realm")
	destroyed := strings.Contains(message, "discarded") || strings.Contains(message, "destroyed") || strings.Contains(message, "navigation")
	return (code == "no such handle" || code == "unknown error") && contextLost && destroyed
}

func waitContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// servicePreloadFunction 是先于官网页面脚本执行、经通道交出官网 WAA service 实例并抢先拦截 Pause 键的 preload
// 只在仍在解析的顶层官网文档中生效；实例首次调用 getMetadata 时换回原方法，
// 并经临时 Symbol 附带按键拦截控制器交出实例，由 pageObjectFunction 取出并删除该 Symbol
const servicePreloadFunction = `emit => {
  if (window !== window.top || location.origin !== 'https://aistudio.google.com' || document.readyState !== 'loading') return;
  let pendingSend = null, swallowKeyup = false;
  const pause = Object.assign(Object.create(null), {
    arm: fn => { pendingSend = fn; swallowKeyup = false; },
    release: fn => { if (!fn) { pendingSend = null; swallowKeyup = false; } else if (pendingSend === fn) { pendingSend = null; } },
  });
  window.addEventListener('keydown', event => {
    if (!event.isTrusted || event.key !== 'Pause' || !pendingSend) return;
    event.preventDefault();
    event.stopImmediatePropagation();
    const fn = pendingSend;
    pendingSend = null;
    swallowKeyup = true;
    fn();
  }, true);
  window.addEventListener('keyup', event => {
    if (!event.isTrusted || event.key !== 'Pause' || !swallowKeyup) return;
    swallowKeyup = false;
    event.preventDefault();
    event.stopImmediatePropagation();
  }, true);
  const pauseSymbol = Symbol();
  Object.defineProperty(window, 'default_MakerSuite', {configurable: true, enumerable: false, get: () => undefined, set: namespace => {
    delete window.default_MakerSuite;
    window.default_MakerSuite = namespace;
    queueMicrotask(() => {
      for (const key of Object.keys(namespace)) {
        let prototype, original;
        try {
          prototype = typeof namespace[key] === 'function' ? namespace[key].prototype : null;
          original = prototype && Object.getOwnPropertyDescriptor(prototype, 'getMetadata')?.value;
          if (typeof original !== 'function' || typeof prototype.initialize !== 'function' || !String(original).includes('X-Goog-Api-Key')) continue;
        } catch (_) {
          continue;
        }
        prototype.getMetadata = function() {
          prototype.getMetadata = original;
          this[pauseSymbol] = pause;
          emit(this);
          return original.apply(this, arguments);
        };
        return;
      }
    });
  }});
}`

// pageObjectFunction 从官网 WAA service 构造 Worker 持有的页面对象，找不到高层 proof 函数时返回 null
//   - key、original：default_MakerSuite 中调用 .snapshot({ 的高层 proof 函数名与引用
//   - pause：早期捕获 Pause 键的控制器（提取后立即删除 service 上的临时 Symbol）
//   - snapshot(digest)：以该 service 为上下文调用 original 取 proof
const pageObjectFunction = `service => {
  let pause = null;
  for (const symbol of Object.getOwnPropertySymbols(service)) {
    const value = service[symbol];
    if (value && Object.getPrototypeOf(value) === null && typeof value.arm === 'function' && typeof value.release === 'function') {
      pause = value;
      delete service[symbol];
      break;
    }
  }
  const makerSuite = window.default_MakerSuite;
  for (const key of Object.keys(makerSuite)) {
    let original;
    try {
      original = makerSuite[key];
      if (typeof original !== 'function') continue;
      const source = original.toString();
      if (!source.includes('.snapshot({') || !source.includes('content') || !source.includes('yield')) continue;
    } catch (_) {
      continue;
    }
    return {key, original, service, pause, snapshot: digest => original.call(makerSuite, service, digest)};
  }
  return null;
}`

// pageCatalogRPCs 是官网页面载入时读取条款状态、权益与模型目录的 RPC
var pageCatalogRPCs = []string{"GetLoggingContext", "GetAiStudioBenefitTier", "ListModels"}

func (client *bidiClient) startLoad(contextID string) {
	client.mu.Lock()
	client.loads[contextID] = &pageLoad{
		notify:    make(chan struct{}, 1),
		responses: make(map[string]string),
		rpcBodies: make(map[string][]byte),
	}
	client.mu.Unlock()
}

// bridgeLoadEvent 是主窗口桥在页面载入期间推送的单条网络摘要事件
type bridgeLoadEvent struct {
	Headers            map[string]string `json:"headers"`
	RPC                string            `json:"rpc"`
	BodyB64            string            `json:"bodyB64"`
	Image              bool              `json:"image"`
	Bundle             string            `json:"bundle"`
	AccessTokenStatus  int               `json:"accessTokenStatus"`
	AccessTokenBodyB64 string            `json:"accessTokenBodyB64"`
}

func (client *bidiClient) applyBridgeLoadEvent(contextID, payload string) {
	var event bridgeLoadEvent
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		return
	}
	if event.AccessTokenStatus != 0 {
		client.accessTokenStatus.Store(int64(event.AccessTokenStatus))
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	load := client.loads[contextID]
	if load == nil {
		return
	}
	signal := func() {
		if load.notify != nil {
			select {
			case load.notify <- struct{}{}:
			default:
			}
		}
	}
	if len(event.Headers) > 0 && load.headers == nil {
		load.headers = event.Headers
		signal()
	}
	if event.Image && !load.image {
		load.image = true
		signal()
	}
	if event.Bundle != "" && load.bundle == "" {
		load.bundle = event.Bundle
	}
	if event.RPC != "" && slices.Contains(pageCatalogRPCs, event.RPC) {
		if decoded, err := base64.StdEncoding.DecodeString(event.BodyB64); err == nil {
			if load.rpcBodies == nil {
				load.rpcBodies = make(map[string][]byte)
			}
			load.rpcBodies[event.RPC] = decoded
			load.responses[event.RPC] = "bridge"
			signal()
		}
	}
	if event.AccessTokenStatus != 0 {
		load.accessTokenStatus = event.AccessTokenStatus
		load.accessTokenAt = time.Now()
		if event.AccessTokenStatus == http.StatusOK && event.AccessTokenBodyB64 != "" {
			if decoded, err := base64.StdEncoding.DecodeString(event.AccessTokenBodyB64); err == nil {
				load.accessTokenBody = decoded
				load.accessTokenRequest = "bridge"
			}
		} else {
			load.accessTokenBody = nil
			load.accessTokenRequest = ""
		}
	}
}

// endLoad 停止记下 contextID 标签页的网络状态，并移除载入前安装的 localStorage preload
func (client *bidiClient) endLoad(contextID string) {
	client.mu.Lock()
	delete(client.loads, contextID)
	scriptID := client.localStoragePreloads[contextID]
	delete(client.localStoragePreloads, contextID)
	client.mu.Unlock()
	if scriptID != "" {
		removeCtx, cancel := context.WithTimeout(context.Background(), pageReleaseTimeout)
		defer cancel()
		_, _ = client.command(removeCtx, "script.removePreloadScript", map[string]any{"script": scriptID})
	}
}

// waitLoad 在 timeout 内等待 contextID 标签页的载入状态满足 ready，遇到页面拒绝跳转或浏览器断连时立即返回真实原因，what 为超时错误中页面没有做到的事
func (client *bidiClient) waitLoad(ctx context.Context, contextID string, timeout time.Duration, what string, ready func(*pageLoad) bool) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		client.mu.Lock()
		denial := client.denialForLocked(contextID)
		failure := client.failure
		load := client.loads[contextID]
		done := load != nil && ready(load)
		var notify chan struct{}
		if load != nil {
			notify = load.notify
		}
		client.mu.Unlock()
		if denial != nil {
			return denial
		}
		if done {
			return nil
		}
		if failure != nil {
			return failure
		}
		select {
		case <-notify:
		case <-client.done:
			client.mu.Lock()
			err := client.failure
			client.mu.Unlock()
			if err != nil {
				return err
			}
			return errors.New("BiDi 连接已断开")
		case <-timer.C:
			return fmt.Errorf("页面载入 %s 内没有%s", timeout, what)
		case <-ctx.Done():
			return fmt.Errorf("等待页面载入%s: %w", what, ctx.Err())
		}
	}
}

// pageCatalog 等页面目录 RPC 的响应都完成后返回它们的正文，主窗口桥已送达的正文直接使用，其余经 collector 读取
func (client *bidiClient) pageCatalog(ctx context.Context, contextID, collector string, timeout time.Duration) (PageCatalog, error) {
	if err := client.waitLoad(ctx, contextID, timeout, "完成目录 RPC", func(load *pageLoad) bool { return len(load.responses) == len(pageCatalogRPCs) }); err != nil {
		client.mu.Lock()
		completed := slices.Sorted(maps.Keys(client.loads[contextID].responses))
		client.mu.Unlock()
		return PageCatalog{}, fmt.Errorf("%w，已完成 %v", err, completed)
	}
	client.mu.Lock()
	requests := maps.Clone(client.loads[contextID].responses)
	preloaded := maps.Clone(client.loads[contextID].rpcBodies)
	bundle := client.loads[contextID].bundle
	client.mu.Unlock()
	bodies := make(map[string][]byte, len(requests))
	for name, requestID := range requests {
		if body, ok := preloaded[name]; ok {
			bodies[name] = body
			continue
		}
		data, err := client.command(ctx, "network.getData", map[string]any{"request": requestID, "dataType": "response", "collector": collector})
		if err != nil {
			return PageCatalog{}, fmt.Errorf("读取页面 %s 响应: %w", name, err)
		}
		bodies[name], err = remoteBytes(data["bytes"])
		if err != nil {
			return PageCatalog{}, fmt.Errorf("解码页面 %s 响应: %w", name, err)
		}
	}
	return PageCatalog{Logging: bodies["GetLoggingContext"], Tier: bodies["GetAiStudioBenefitTier"], Models: bodies["ListModels"], Bundle: bundle}, nil
}

// parseAccessToken 解析 GenerateAccessToken 响应数组首槽中的 OAuth access token，非字符串数组时返回空串
func parseAccessToken(body []byte) string {
	var fields []json.RawMessage
	if json.Unmarshal(body, &fields) != nil || len(fields) == 0 {
		return ""
	}
	var token string
	if json.Unmarshal(fields[0], &token) != nil {
		return ""
	}
	return strings.TrimSpace(token)
}

// pageAccessToken 读取冷启动期间已完成的 GenerateAccessToken 响应，401 返回 denied=true，未完成或读取失败返回空值
func (client *bidiClient) pageAccessToken(ctx context.Context, contextID, collector string) (string, time.Time, bool) {
	client.mu.Lock()
	load := client.loads[contextID]
	var status int
	var requestID string
	var raw []byte
	var at time.Time
	if load != nil {
		status, requestID, raw, at = load.accessTokenStatus, load.accessTokenRequest, load.accessTokenBody, load.accessTokenAt
	}
	client.mu.Unlock()
	if status == http.StatusUnauthorized {
		return "", at, true
	}
	if status != http.StatusOK {
		return "", time.Time{}, false
	}
	if len(raw) == 0 {
		if requestID == "" || collector == "" {
			return "", time.Time{}, false
		}
		data, err := client.command(ctx, "network.getData", map[string]any{"request": requestID, "dataType": "response", "collector": collector})
		if err != nil {
			return "", time.Time{}, false
		}
		var errDecode error
		raw, errDecode = remoteBytes(data["bytes"])
		if errDecode != nil {
			return "", time.Time{}, false
		}
	}
	token := parseAccessToken(raw)
	if token == "" {
		return "", time.Time{}, false
	}
	return token, at, false
}

// remoteBytes 按 Firefox network.getData 的编码还原响应正文
// Firefox 先按 UTF-8 解码正文，base64 为其逐字符 Latin-1 编码；含 U+00FF 以上字符时直接返回原文本
func remoteBytes(value any) ([]byte, error) {
	item, _ := value.(map[string]any)
	raw, _ := item["value"].(string)
	if item["type"] != "base64" || strings.ContainsFunc(raw, func(code rune) bool { return code > 0xFF }) {
		return []byte(raw), nil
	}
	latin1, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, err
	}
	text := make([]rune, len(latin1))
	for index, code := range latin1 {
		text[index] = rune(code)
	}
	return []byte(string(text)), nil
}

func remoteBytesValue(value any) string {
	item, _ := value.(map[string]any)
	raw, _ := item["value"].(string)
	return raw
}

// interceptedRequest 是 BiDi network.beforeRequestSent 阶段拦下的请求
type interceptedRequest struct {
	RequestID string
	ContextID string
	URL       string
	Method    string
	Headers   [][2]string
}

// requestContinue 是放行或中止被拦截请求时的选项，零值字段保持原样
type requestContinue struct {
	URL     string
	Method  string
	Headers [][2]string
	// Body 非 nil 时以 base64 替换请求正文，未显式传 Headers 时原地更新 Content-Length 以保持原头顺序
	Body []byte
	// Fail 为 true 时以 network.failRequest 取消该请求而不发往上游
	Fail bool
}

// interceptPattern 是 network.addIntercept 的 urlPatterns 匹配项，空字段不限制
type interceptPattern struct {
	Protocol string
	Hostname string
	Port     string
	Pathname string
}

// addRequestIntercept 拦截 contexts 上匹配 patterns 的 beforeRequestSent 请求并在独立协程调用 handle
// 返回的清理函数幂等移除拦截器与对应的事件订阅
func (client *bidiClient) addRequestIntercept(
	ctx context.Context,
	contexts []string,
	patterns []interceptPattern,
	handle func(context.Context, interceptedRequest) requestContinue,
) (func(context.Context) error, error) {
	subParams := map[string]any{"events": []string{"network.beforeRequestSent"}}
	if len(contexts) > 0 {
		subParams["contexts"] = contexts
	}
	subscription, err := client.command(ctx, "session.subscribe", subParams)
	if err != nil {
		return nil, fmt.Errorf("订阅网络拦截事件: %w", err)
	}
	subID, _ := subscription["subscription"].(string)
	interceptParams := map[string]any{"phases": []string{"beforeRequestSent"}}
	if len(contexts) > 0 {
		interceptParams["contexts"] = contexts
	}
	if len(patterns) > 0 {
		urlPatterns := make([]map[string]any, 0, len(patterns))
		for _, item := range patterns {
			pattern := map[string]any{"type": "pattern"}
			if item.Protocol != "" {
				pattern["protocol"] = item.Protocol
			}
			if item.Hostname != "" {
				pattern["hostname"] = item.Hostname
			}
			if item.Port != "" {
				pattern["port"] = item.Port
			}
			if item.Pathname != "" {
				pattern["pathname"] = item.Pathname
			}
			urlPatterns = append(urlPatterns, pattern)
		}
		interceptParams["urlPatterns"] = urlPatterns
	}
	added, err := client.command(ctx, "network.addIntercept", interceptParams)
	if err != nil {
		if subID != "" {
			_, _ = client.command(context.WithoutCancel(ctx), "session.unsubscribe", map[string]any{"subscriptions": []string{subID}})
		}
		return nil, fmt.Errorf("安装网络请求拦截: %w", err)
	}
	interceptID, _ := added["intercept"].(string)
	if interceptID == "" {
		if subID != "" {
			_, _ = client.command(context.WithoutCancel(ctx), "session.unsubscribe", map[string]any{"subscriptions": []string{subID}})
		}
		return nil, errors.New("BiDi network.addIntercept 未返回拦截 ID")
	}
	client.mu.Lock()
	if client.intercepts == nil {
		client.intercepts = make(map[string]func(context.Context, interceptedRequest) requestContinue)
	}
	client.intercepts[interceptID] = handle
	client.mu.Unlock()
	var once sync.Once
	remove := func(removeCtx context.Context) error {
		var removeErr error
		once.Do(func() {
			client.mu.Lock()
			delete(client.intercepts, interceptID)
			if client.removingIntercepts == nil {
				client.removingIntercepts = make(map[string]struct{})
			}
			client.removingIntercepts[interceptID] = struct{}{}
			client.mu.Unlock()
			defer func() {
				client.mu.Lock()
				delete(client.removingIntercepts, interceptID)
				client.mu.Unlock()
			}()
			_, err1 := client.command(removeCtx, "network.removeIntercept", map[string]any{"intercept": interceptID})
			var err2 error
			if subID != "" {
				_, err2 = client.command(removeCtx, "session.unsubscribe", map[string]any{"subscriptions": []string{subID}})
			}
			removeErr = errors.Join(err1, err2)
		})
		return removeErr
	}
	return remove, nil
}

// maybeDispatchIntercept 把命中本客户端拦截器的阻塞请求派发到独立协程处理，避免阻塞 BiDi 读取协程
func (client *bidiClient) maybeDispatchIntercept(contextID string, params, request map[string]any, rawURL, requestMethod string) {
	ids, _ := params["intercepts"].([]any)
	if len(ids) == 0 {
		return
	}
	var handle func(context.Context, interceptedRequest) requestContinue
	matched := false
	client.mu.Lock()
	for _, raw := range ids {
		id, _ := raw.(string)
		if fn, ok := client.intercepts[id]; ok {
			handle = fn
			matched = true
			break
		}
		if _, removing := client.removingIntercepts[id]; removing {
			matched = true
			break
		}
	}
	client.mu.Unlock()
	if !matched {
		return
	}
	requestID, _ := request["request"].(string)
	if requestID == "" {
		return
	}
	items, _ := request["headers"].([]any)
	headers := make([][2]string, 0, len(items))
	for _, item := range items {
		header, _ := item.(map[string]any)
		name, _ := header["name"].(string)
		if name != "" {
			headers = append(headers, [2]string{name, remoteBytesValue(header["value"])})
		}
	}
	req := interceptedRequest{
		RequestID: requestID,
		ContextID: contextID,
		URL:       rawURL,
		Method:    requestMethod,
		Headers:   headers,
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var options requestContinue
		if handle != nil {
			options = handle(ctx, req)
		}
		if options.Fail {
			_, _ = client.command(ctx, "network.failRequest", map[string]any{"request": req.RequestID})
			return
		}
		_ = client.continueRequest(ctx, req.RequestID, req.Headers, options)
	}()
}

func (client *bidiClient) continueRequest(ctx context.Context, requestID string, origHeaders [][2]string, options requestContinue) error {
	params := map[string]any{"request": requestID}
	if options.URL != "" {
		params["url"] = options.URL
	}
	if options.Method != "" {
		params["method"] = options.Method
	}
	if options.Body != nil {
		params["body"] = map[string]any{
			"type":  "base64",
			"value": base64.StdEncoding.EncodeToString(options.Body),
		}
		if options.Headers == nil {
			// 替换正文时原地更新 Content-Length 以保持原请求头顺序（删头重算会将其追加到 sec-fetch-site 之后）
			params["headers"] = bidiRequestHeaders(origHeaders, len(options.Body))
		}
	}
	if options.Headers != nil {
		params["headers"] = bidiRequestHeaders(options.Headers, -1)
	}
	_, err := client.command(ctx, "network.continueRequest", params)
	return err
}

func (client *bidiClient) requestData(ctx context.Context, requestID, collector string) ([]byte, error) {
	data, err := client.command(ctx, "network.getData", map[string]any{
		"request":   requestID,
		"dataType":  "request",
		"collector": collector,
	})
	if err != nil {
		return nil, err
	}
	return remoteBytes(data["bytes"])
}

func bidiRequestHeaders(headers [][2]string, contentLength int) []map[string]any {
	result := make([]map[string]any, 0, len(headers))
	for _, pair := range headers {
		if pair[0] == "" || strings.HasPrefix(pair[0], ":") {
			continue
		}
		value := pair[1]
		if contentLength >= 0 && strings.EqualFold(pair[0], "content-length") {
			value = strconv.Itoa(contentLength)
		}
		result = append(result, map[string]any{
			"name":  pair[0],
			"value": map[string]any{"type": "string", "value": value},
		})
	}
	return result
}

type pointerPoint struct {
	X int
	Y int
}

func (client *bidiClient) lastPointer(contextID string) (pointerPoint, bool) {
	client.mu.Lock()
	defer client.mu.Unlock()
	pos, ok := client.pointerPos[contextID]
	return pos, ok
}

func (client *bidiClient) setPointer(contextID string, x, y int) {
	client.mu.Lock()
	if client.pointerPos == nil {
		client.pointerPos = make(map[string]pointerPoint)
	}
	client.pointerPos[contextID] = pointerPoint{X: x, Y: y}
	client.mu.Unlock()
}

func (client *bidiClient) setPageHandle(contextID string, handle pageHandle) {
	client.mu.Lock()
	if client.pageHandles == nil {
		client.pageHandles = make(map[string]pageHandle)
	}
	client.pageHandles[contextID] = handle
	client.mu.Unlock()
}

func (client *bidiClient) pageHandleFor(contextID string) pageHandle {
	client.mu.Lock()
	defer client.mu.Unlock()
	return client.pageHandles[contextID]
}

func (client *bidiClient) setContextBehavior(contextID string, account rhythm.Rhythm, style PointerStyle) {
	client.mu.Lock()
	if client.contextRhythms == nil {
		client.contextRhythms = make(map[string]rhythm.Rhythm)
	}
	if client.contextPointerStyles == nil {
		client.contextPointerStyles = make(map[string]PointerStyle)
	}
	client.contextRhythms[contextID] = account
	client.contextPointerStyles[contextID] = style
	client.mu.Unlock()
}

func (client *bidiClient) rhythmFor(contextID string) rhythm.Rhythm {
	client.mu.Lock()
	defer client.mu.Unlock()
	if account, ok := client.contextRhythms[contextID]; ok {
		return account
	}
	return client.rhythm
}

func (client *bidiClient) pointerStyleFor(contextID string) PointerStyle {
	client.mu.Lock()
	defer client.mu.Unlock()
	if style, ok := client.contextPointerStyles[contextID]; ok {
		return style
	}
	return client.pointerStyle
}

func (client *bidiClient) clearContextState(contextID string) {
	client.mu.Lock()
	delete(client.pointerPos, contextID)
	delete(client.pageHandles, contextID)
	// 经典单账户模式下关闭标签页仍保留 denials，使整条连接后续命令继续按拒绝态立即失败
	if client.multiContext {
		delete(client.denials, contextID)
	}
	delete(client.contextRhythms, contextID)
	delete(client.contextPointerStyles, contextID)
	client.mu.Unlock()
}

func number(value any) (float64, bool) {
	switch item := value.(type) {
	case float64:
		return item, true
	case int:
		return float64(item), true
	default:
		return 0, false
	}
}
