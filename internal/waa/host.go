package waa

import (
	"bytes"
	"compress/gzip"
	cryptorand "crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/mozjs"
)

//go:embed dom.js
var domJavaScript string

//go:embed firefox159.json.gz
var firefoxShapeGzip []byte

//go:embed smhost.js
var smHostJavaScript string

// hostScriptName 是宿主脚本的来源名，SpiderMonkey 按自托管脚本把它们排除在调用栈与调用方定位之外
const hostScriptName = "self-hosted"

// gunzip 解压内嵌的 gzip 数据
func gunzip(data []byte) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

// firefoxShapeJSON 解压内嵌的 Firefox 形状表
func firefoxShapeJSON() (string, error) {
	data, err := gunzip(firefoxShapeGzip)
	return string(data), err
}

// shapeTable 是进程内准备一次、各 VM 共用的只读形状表
// parts 为把 defaults 与 builtins 换成空对象、interfaces 换成仅含继承关系与迭代器列表的紧凑索引后在 Closure 监听表全局名处切开的各段，各 VM 以自己的随机名拼回
// defaults、members 与 ifaces 为各接口默认值、原型成员与接口元信息的 JSON，names 为 defaults 的接口名按原顺序的 JSON 数组
// 各 VM 只在首次读取某接口时解析它
type shapeTable struct {
	parts    []string
	names    string
	defaults map[string]string
	members  map[string]string
	ifaces   map[string]string
}

// firefoxShape 从内嵌的 Firefox 形状表准备 shapeTable
var firefoxShape = sync.OnceValues(func() (*shapeTable, error) {
	shape, err := firefoxShapeJSON()
	if err != nil {
		return nil, err
	}
	table := &shapeTable{defaults: map[string]string{}, members: map[string]string{}, ifaces: map[string]string{}}
	var text strings.Builder
	last := 0
	decoder := json.NewDecoder(strings.NewReader(shape))
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		var replaced string
		switch key {
		case "defaults":
			replaced, err = "{}", table.splitDefaults(value)
		case "interfaces":
			replaced, err = table.splitInterfaces(value)
		case "builtins":
			replaced, err = "{}", nil
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		end := int(decoder.InputOffset())
		text.WriteString(shape[last : end-len(value)])
		text.WriteString(replaced)
		last = end
	}
	text.WriteString(shape[last:])
	table.parts = closureListenerMapPattern.Split(text.String(), -1)
	return table, nil
})

// splitDefaults 把各接口默认值按接口名移入 defaults，并按原顺序记下接口名
func (table *shapeTable) splitDefaults(value json.RawMessage) error {
	entries := json.NewDecoder(bytes.NewReader(value))
	if _, err := entries.Token(); err != nil {
		return err
	}
	var names []string
	for entries.More() {
		name, err := entries.Token()
		if err != nil {
			return err
		}
		var entry json.RawMessage
		if err := entries.Decode(&entry); err != nil {
			return err
		}
		names = append(names, name.(string))
		table.defaults[name.(string)] = string(entry)
	}
	encoded, err := json.Marshal(names)
	table.names = string(encoded)
	return err
}

// splitInterfaces 把接口表中各接口的 pr 移入 members、其余元信息移入 ifaces，只把继承链 parents、别名 aliases 与成对迭代器列表 pi 留在形状表中
func (table *shapeTable) splitInterfaces(value json.RawMessage) (string, error) {
	var interfaces []map[string]json.RawMessage
	if err := json.Unmarshal(value, &interfaces); err != nil {
		return "", err
	}
	parents := make(map[string]any, len(interfaces))
	aliases := make(map[string]string)
	var pi []string
	seen := make(map[string]bool, len(interfaces))
	for _, info := range interfaces {
		var name, cn, p, pp string
		if err := json.Unmarshal(info["n"], &name); err != nil {
			return "", err
		}
		_ = json.Unmarshal(info["cn"], &cn)
		_ = json.Unmarshal(info["p"], &p)
		_ = json.Unmarshal(info["pp"], &pp)
		var members []struct {
			N  string `json:"n"`
			Fn string `json:"fn"`
		}
		if err := json.Unmarshal(info["pr"], &members); err != nil {
			return "", err
		}
		for _, member := range members {
			if member.N == "@@iterator" && member.Fn == "entries" {
				pi = append(pi, name)
				break
			}
		}
		table.members[name] = string(info["pr"])
		delete(info, "pr")
		seen[name] = true
		if cn != name {
			aliases[name] = cn
			continue
		}
		var parent any
		if pp != "" && pp != "Object" && seen[pp] {
			parent = pp
		} else if p != "" {
			parent = p
		}
		parents[name] = parent
		encodedInfo, err := json.Marshal(info)
		if err != nil {
			return "", err
		}
		table.ifaces[name] = string(encodedInfo)
	}
	encoded, err := json.Marshal(struct {
		Parents map[string]any    `json:"parents"`
		Aliases map[string]string `json:"aliases"`
		PI      []string          `json:"pi"`
	}{Parents: parents, Aliases: aliases, PI: pi})
	return string(encoded), err
}

// Profile 保存账户指纹与页面状态决定的宿主现场值
type Profile struct {
	PageURL string
	// BaseURI 是顶层页面首个带 href 属性的 base 元素解析后的地址，没有 base 元素时为空
	BaseURI      string
	Locale       string
	TimeZone     string
	Window       map[string]any
	Navigator    map[string]any
	Screen       map[string]any
	Document     map[string]any
	Globals      map[string]any
	LocalStorage map[string]string
	HasFocus     bool
	// TrustedTypes 表示页面 CSP 要求脚本注入点使用 Trusted Types
	TrustedTypes bool
	// NavigationStart 是页面导航开始的时间，为零时页面时间起点取宿主安装时刻
	NavigationStart time.Time
	// Navigation 是顶层页面 PerformanceNavigationTiming 的取值，以导航开始为零点的毫秒数
	Navigation map[string]any
	// DOMLoading 是顶层页面旧版 performance.timing.domLoading 相对导航开始的毫秒数
	DOMLoading int
	// MediaInputs 是页面未授权时 enumerateDevices 列出的输入设备种类，按 audioinput、videoinput 顺序
	MediaInputs []string
	// ColorScheme 是账户持久化的 prefers-color-scheme 配色偏好（"dark" 或 "light"），为空时沿用形状表默认
	ColorScheme string
	// FrameRate 是账户持久化的显示器刷新率（Hz），不大于 0 时按 60 Hz
	FrameRate int
	// HistoryLength 是顶层页面初始 history.length，不大于 0 时沿用形状表默认 1
	HistoryLength int
}

// closureListenerMapPattern 匹配 Closure 事件库在页面载入时以随机数命名的监听表全局名
var closureListenerMapPattern = regexp.MustCompile(`closure_lm_\d+`)

// frameWindowNames 是 iframe 与顶层页面共享取值的 Window 属性
var frameWindowNames = []string{"outerWidth", "outerHeight", "screenX", "screenY", "screenLeft", "screenTop", "devicePixelRatio", "mozInnerScreenX"}

// hostJavaScript 为一个 Realm 安装 Function.prototype.toString、计时器与 Firefox DOM
const hostJavaScript = `
(input => {
  const markNative = input.markNative;
  const nativeSourceOf = input.nativeSource;
  const originalFunctionToString = Function.prototype.toString;
  const nativeFunction = (name, implementation) => {
    Object.defineProperty(implementation, 'name', { configurable: true, value: name });
    markNative(implementation, 'function ' + name + '() {\n    [native code]\n}');
    return implementation;
  };
  const functionToString = function toString() {
    'use strict';
    const marked = nativeSourceOf(this);
    if (marked !== undefined) return marked;
    return originalFunctionToString.call(this);
  };
  markNative(functionToString, 'function toString() {\n    [native code]\n}');
  Function.prototype.toString = functionToString;
  const timers = input.timers;
  globalThis.setTimeout = nativeFunction('setTimeout', function setTimeout(callback, delay, ...args) { return timers.setTimeout(callback, delay, ...args); });
  globalThis.setInterval = nativeFunction('setInterval', function setInterval(callback, delay, ...args) { return timers.setInterval(callback, delay, ...args); });
  globalThis.clearTimeout = nativeFunction('clearTimeout', function clearTimeout(id) { timers.clear(id); });
  globalThis.clearInterval = nativeFunction('clearInterval', function clearInterval(id) { timers.clear(id); });
  let domAPI;
  let idleHandle = 0;
  let inIdlePeriod = false;
  let drainingIdle = false;
  let currentIdleTask = 0;
  let nextIdleTask = 0;
  const idleFrameMs = 1000 / 60;
  const idleEntries = new Map();
  const currentIdleQueue = [];
  const nextIdleQueue = [];
  const hasLiveIdle = queue => queue.some(entry => idleEntries.has(entry.handle));
  const cancelNextIdleIfEmpty = () => {
    if (!hasLiveIdle(nextIdleQueue)) nextIdleQueue.length = 0;
    if (nextIdleTask && !hasLiveIdle(nextIdleQueue) && !hasLiveIdle(currentIdleQueue)) {
      input.cancelTask(nextIdleTask);
      nextIdleTask = 0;
    }
    if (currentIdleTask && !hasLiveIdle(currentIdleQueue)) {
      input.cancelTask(currentIdleTask);
      currentIdleTask = 0;
      currentIdleQueue.length = 0;
    }
  };
  const runIdleEntry = (entry, timedOut, periodEnd) => {
    if (!idleEntries.delete(entry.handle)) return;
    if (entry.timeoutTask) {
      input.cancelTask(entry.timeoutTask);
      entry.timeoutTask = 0;
    }
    cancelNextIdleIfEmpty();
    const previous = inIdlePeriod;
    inIdlePeriod = !timedOut;
    try {
      const deadline = timedOut ? 0 : (entry.timeout > 0 ? Math.min(periodEnd, entry.requested + entry.timeout) : periodEnd);
      entry.callback(domAPI.idleDeadline(timedOut, timedOut ? () => 0 : () => Math.max(0, Math.min(50, deadline - input.performanceNow()))));
    } finally {
      inIdlePeriod = previous;
    }
  };
  const drainIdleQueue = () => {
    const periodEnd = input.preciseNow() + 50;
    drainingIdle = true;
    try {
      while (currentIdleQueue.length > 0) {
        const entry = currentIdleQueue.shift();
        if (!idleEntries.has(entry.handle)) continue;
        const now = input.preciseNow();
        const timedOut = entry.timeout > 0 && now >= entry.requested + entry.timeout;
        if (!timedOut && now >= periodEnd) {
          currentIdleQueue.unshift(entry);
          scheduleNextIdle();
          break;
        }
        runIdleEntry(entry, timedOut, periodEnd);
      }
    } finally {
      drainingIdle = false;
      if (hasLiveIdle(nextIdleQueue)) scheduleNextIdle();
    }
  };
  const scheduleCurrentIdle = () => {
    if (currentIdleTask || !hasLiveIdle(currentIdleQueue)) return;
    currentIdleTask = input.queueTask(1, () => {
      currentIdleTask = 0;
      drainIdleQueue();
    });
  };
  const scheduleNextIdle = () => {
    if (nextIdleTask || (!hasLiveIdle(nextIdleQueue) && !hasLiveIdle(currentIdleQueue))) return;
    nextIdleTask = input.queueTask(idleFrameMs, () => {
      nextIdleTask = 0;
      while (nextIdleQueue.length > 0) currentIdleQueue.push(nextIdleQueue.shift());
      if (hasLiveIdle(currentIdleQueue)) drainIdleQueue();
    });
  };
  globalThis.requestIdleCallback = nativeFunction('requestIdleCallback', function requestIdleCallback(callback, options = {}) {
    if (typeof callback !== 'function') throw new TypeError('Window.requestIdleCallback: Argument 1 is not callable.');
    const rawTimeout = options && options.timeout !== undefined ? Number(options.timeout) : 0;
    const timeout = rawTimeout > 0 && Number.isFinite(rawTimeout) ? rawTimeout : 0;
    const handle = ++idleHandle;
    const entry = { handle, callback, requested: input.preciseNow(), timeout, timeoutTask: 0 };
    idleEntries.set(handle, entry);
    if (inIdlePeriod || drainingIdle) {
      nextIdleQueue.push(entry);
    } else {
      currentIdleQueue.push(entry);
      scheduleCurrentIdle();
    }
    if (timeout > 0) {
      entry.timeoutTask = input.queueTask(timeout, () => {
        entry.timeoutTask = 0;
        if (!idleEntries.has(handle)) return;
        runIdleEntry(entry, true, 0);
      });
    }
    return handle;
  });
  globalThis.cancelIdleCallback = nativeFunction('cancelIdleCallback', function cancelIdleCallback(handle) {
    const entry = idleEntries.get(handle);
    if (!entry) return;
    idleEntries.delete(handle);
    if (entry.timeoutTask) {
      input.cancelTask(entry.timeoutTask);
      entry.timeoutTask = 0;
    }
    cancelNextIdleIfEmpty();
  });
  domAPI = input.installDOM(input.shape, input.profile, {
    markNative,
    brands: input.brands,
    listenerCounts: input.listenerCounts,
    isA: input.isA,
    brandCheck: input.brandCheck,
    storage: input.storage,
    blobURLs: input.blobURLs,
    realm: input.realm,
    topRealm: input.topRealm,
    trust: input.trust,
    setTimeout: globalThis.setTimeout,
    clearTimeout: globalThis.clearTimeout,
    queueTask: input.queueTask,
    cancelTask: input.cancelTask,
    incumbent: input.incumbent,
    kindOf: input.kindOf,
    transferBuffer: input.transferBuffer,
    bufferDetached: input.bufferDetached,
    throwLocation: input.throwLocation,
    callListener: input.callListener,
    digest: input.digest,
    encodingName: input.encodingName,
    decodeText: input.decodeText,
    decodeDataImage: input.decodeDataImage,
    decodeBlobImage: input.decodeBlobImage,
    parseURL: input.parseURL,
    updateURL: input.updateURL,
    randomUUID: input.randomUUID,
    randomBytes: input.randomBytes,
    performanceNow: input.performanceNow,
    inputNow: input.inputNow,
    timeOrigin: input.timeOrigin,
    createIframeWindow: input.createIframeWindow,
    loadImage: input.loadImage,
    loadFrame: input.loadFrame,
    resolveInterface: input.resolveInterface,
    orderKeys: input.orderKeys,
  });
  return domAPI;
})
`

// realmHost 是一个 Realm 的全局对象与宿主的任务派发、异常报告函数
type realmHost struct {
	name     string
	global   mozjs.Handle
	dispatch mozjs.Handle
	report   mozjs.Handle
	tasks    map[float64]*bool
}

// agent 保存一个 SpiderMonkey 上下文内各 Realm 共享的宿主数据
type agent struct {
	cx                  *mozjs.Context
	loop                *eventLoop
	profile             Profile
	loadImage           func(string) bool
	loadFrame           func(string) bool
	pending             int
	settled             []chan struct{}
	timezone            string
	navigationStart     time.Time
	defaultLastModified string
	depth               int
	shared              mozjs.Handle
	track               mozjs.Handle
	notify              mozjs.Handle
	activate            mozjs.Handle
	mouseInput          mozjs.Handle
	keyInput            mozjs.Handle
	warm                mozjs.Handle
	array               mozjs.Handle
	top                 *realmHost
}

// invoke 调用 JS 函数，最外层调用返回后执行微任务检查点
func (state *agent) invoke(fn, this mozjs.Handle, args ...mozjs.Value) (mozjs.Value, error) {
	state.depth++
	value, err := state.cx.Call(fn, this, args...)
	state.depth--
	if state.depth == 0 {
		state.cx.RunJobs()
	}
	return value, err
}

// evaluate 在 Realm 中执行脚本，最外层执行返回后执行微任务检查点
func (state *agent) evaluate(global mozjs.Handle, source, name string) (mozjs.Value, error) {
	state.depth++
	value, err := state.cx.Evaluate(global, source, name, 1)
	state.depth--
	if state.depth == 0 {
		state.cx.RunJobs()
	}
	return value, err
}

// report 把回调抛出的 JS 异常交给所属 Realm 的 reportException
func (state *agent) report(realm *realmHost, err error) {
	var thrown *mozjs.Error
	if !errors.As(err, &thrown) || thrown.Value == 0 {
		return
	}
	defer state.cx.Release(thrown.Value)
	state.cx.SetThrowLocation(thrown.Filename, thrown.Line, thrown.Column)
	if _, err := state.invoke(realm.report, 0, mozjs.Object(thrown.Value)); err != nil {
		state.release(err)
	}
}

// release 释放错误持有的异常值句柄
func (state *agent) release(err error) {
	var thrown *mozjs.Error
	if errors.As(err, &thrown) {
		state.cx.Release(thrown.Value)
	}
}

// dispatch 执行 Realm 中到期的宿主任务并报告其异常
func (state *agent) dispatch(realm *realmHost, id float64, argument mozjs.Value) {
	value, err := state.invoke(realm.dispatch, 0, mozjs.Number(id), argument)
	if err != nil {
		state.report(realm, err)
		return
	}
	state.cx.ReleaseValue(value)
}

// loaded 结束一个页面资源请求，没有进行中的请求时唤醒等待静置的调用方
func (state *agent) loaded() {
	state.pending--
	if state.pending > 0 {
		return
	}
	for _, done := range state.settled {
		close(done)
	}
	state.settled = nil
}

// afterTask 在每个任务结束后为 Promise 拒绝派发 unhandledrejection 与 rejectionhandled
func (state *agent) afterTask() {
	defer state.cx.ClearKeptObjects()
	if state.track == 0 {
		return
	}
	state.depth++
	err := state.cx.FlushRejections(state.track)
	state.depth--
	if err != nil {
		state.release(err)
	}
	if value, err := state.invoke(state.notify, 0); err != nil {
		state.release(err)
	} else {
		state.cx.ReleaseValue(value)
	}
}

// newArray 在顶层 Realm 中以给定元素新建数组
func (state *agent) newArray(items ...mozjs.Value) (mozjs.Value, error) {
	state.depth++
	defer func() { state.depth-- }()
	return state.cx.Call(state.array, 0, items...)
}

// handleOf 取出值的句柄，非对象值返回错误
func handleOf(value mozjs.Value, err error) (mozjs.Handle, error) {
	if err != nil {
		return 0, err
	}
	if value.Kind != mozjs.KindHandle {
		return 0, errors.New("结果不是对象")
	}
	return value.Handle, nil
}

// installRealm 新建 Realm 全局对象并安装 Firefox 宿主，same 非 0 时与其共用 compartment
func (state *agent) installRealm(name string, same mozjs.Handle) (*realmHost, error) {
	cx := state.cx
	global, err := cx.NewGlobal(same, state.timezone)
	if err != nil {
		return nil, fmt.Errorf("新建 WAA %s Realm: %w", name, err)
	}
	realm := &realmHost{name: name, global: global, tasks: map[float64]*bool{}}
	if err := cx.InstallWindowNatives(global); err != nil {
		return nil, err
	}
	installDOM, err := handleOf(state.evaluate(global, domJavaScript, hostScriptName))
	if err != nil {
		return nil, fmt.Errorf("编译 WAA DOM 宿主: %w", err)
	}
	defer cx.Release(installDOM)
	install, err := handleOf(state.evaluate(global, hostJavaScript, hostScriptName))
	if err != nil {
		return nil, fmt.Errorf("编译 WAA Realm 宿主: %w", err)
	}
	defer cx.Release(install)
	build, err := handleOf(state.evaluate(global, smHostJavaScript, hostScriptName))
	if err != nil {
		return nil, fmt.Errorf("编译 WAA 宿主接口: %w", err)
	}
	defer cx.Release(build)
	natives, err := cx.NewObject(global)
	if err != nil {
		return nil, err
	}
	defer cx.Release(natives)
	if err := cx.InstallHostNatives(natives); err != nil {
		return nil, err
	}
	for nativeName, native := range state.natives(realm) {
		fn, err := cx.NewFunction(global, nativeName, native.arity, native.call)
		if err != nil {
			return nil, err
		}
		err = cx.Set(natives, nativeName, mozjs.Object(fn))
		cx.Release(fn)
		if err != nil {
			return nil, err
		}
	}
	config, err := cx.NewObject(global)
	if err != nil {
		return nil, err
	}
	defer cx.Release(config)
	profileJSON, err := json.Marshal(state.realmProfile(name))
	if err != nil {
		return nil, err
	}
	realmStarted := state.loop.wall()
	if name == "top" && !state.navigationStart.IsZero() {
		realmStarted = state.navigationStart
	}
	fields := map[string]mozjs.Value{
		"realm": mozjs.String(name), "trustedTypes": mozjs.Bool(state.profile.TrustedTypes), "profileJSON": mozjs.String(string(profileJSON)),
		"timeOrigin": mozjs.Number(float64(realmStarted.UnixMilli())), "started": mozjs.Number(mozjs.Clock() - float64(state.loop.wall().Sub(realmStarted).Microseconds())/1000),
	}
	if state.shared == 0 {
		shape, err := firefoxShape()
		if err != nil {
			return nil, fmt.Errorf("读取 Firefox 形状表: %w", err)
		}
		fields["shapeJSON"] = mozjs.String(strings.Join(shape.parts, "closure_lm_"+strconv.Itoa(rand.IntN(1000000))))
		fields["shapeDefaults"] = mozjs.String(shape.names)
	}
	for key, value := range fields {
		if err := cx.Set(config, key, value); err != nil {
			return nil, err
		}
	}
	shared := mozjs.Undefined()
	if state.shared != 0 {
		shared = mozjs.Object(state.shared)
	}
	result, err := handleOf(state.invoke(build, 0, mozjs.Object(natives), mozjs.Object(installDOM), mozjs.Object(install), mozjs.Object(config), shared))
	if err != nil {
		return nil, fmt.Errorf("安装 WAA %s 宿主: %w", name, err)
	}
	defer cx.Release(result)
	if realm.dispatch, err = handleOf(cx.Get(result, "dispatch")); err != nil {
		return nil, err
	}
	if realm.report, err = handleOf(cx.Get(result, "report")); err != nil {
		return nil, err
	}
	if state.shared == 0 {
		if err := state.installAgent(result); err != nil {
			return nil, err
		}
	}
	return realm, nil
}

// installAgent 保存顶层宿主返回的 agent 共享状态、Promise 拒绝回调、微任务异常报告函数与 TrustedScript 登记表
func (state *agent) installAgent(result mozjs.Handle) error {
	cx := state.cx
	var err error
	if state.shared, err = handleOf(cx.Get(result, "shared")); err != nil {
		return err
	}
	if state.track, err = handleOf(cx.Get(result, "track")); err != nil {
		return err
	}
	if state.notify, err = handleOf(cx.Get(result, "notify")); err != nil {
		return err
	}
	if state.activate, err = handleOf(cx.Get(result, "activate")); err != nil {
		return err
	}
	if state.mouseInput, err = handleOf(cx.Get(result, "mouseInput")); err != nil {
		return err
	}
	if state.keyInput, err = handleOf(cx.Get(result, "keyInput")); err != nil {
		return err
	}
	if state.warm, err = handleOf(cx.Get(result, "warm")); err != nil {
		return err
	}
	reporter, err := handleOf(cx.Get(result, "reportMicrotask"))
	if err != nil {
		return err
	}
	cx.SetMicrotaskReporter(reporter)
	registry, err := handleOf(cx.Get(state.shared, "registry"))
	if err != nil {
		return err
	}
	trusted, err := handleOf(cx.Get(registry, "trusted"))
	cx.Release(registry)
	if err != nil {
		return err
	}
	cx.SetTrustedTypes(trusted, state.profile.TrustedTypes)
	return nil
}

// hostNative 是一个 Go 宿主原生函数与其形参个数
type hostNative struct {
	arity int
	call  mozjs.NativeFunc
}

// urlJSON 把 URL 记录编码为 JSON，记录为空时返回 null
func urlJSON(record map[string]any) mozjs.Value {
	if record == nil {
		return mozjs.Null()
	}
	data, _ := json.Marshal(record)
	return mozjs.String(string(data))
}

// natives 返回 Realm 宿主使用的 Go 原生函数
func (state *agent) natives(realm *realmHost) map[string]hostNative {
	natives := map[string]hostNative{
		"schedule": {2, func(call *mozjs.Call) error {
			delay, id := call.ArgNumber(0), call.ArgNumber(1)
			wait := time.Duration(delay * float64(time.Millisecond))
			if delay != delay || wait < 0 {
				wait = 0
			}
			halted := state.loop.scheduleCancelable(wait, func() {
				delete(realm.tasks, id)
				state.dispatch(realm, id, mozjs.Undefined())
			})
			realm.tasks[id] = halted
			return nil
		}},
		"cancel": {1, func(call *mozjs.Call) error {
			id := call.ArgNumber(0)
			if halted, ok := realm.tasks[id]; ok {
				delete(realm.tasks, id)
				state.loop.cancel(halted)
			}
			return nil
		}},
		"decodeDataImage": {1, func(call *mozjs.Call) error {
			data, _ := json.Marshal(decodeDataImage(call.ArgString(0)))
			call.Return(mozjs.String(string(data)))
			return nil
		}},
		"decodeBlobImage": {2, func(call *mozjs.Call) error {
			raw, _ := call.ArgBytes(0)
			data, _ := json.Marshal(decodeBlobImage(raw, call.ArgString(1)))
			call.Return(mozjs.String(string(data)))
			return nil
		}},
		"digest": {2, func(call *mozjs.Call) error {
			data, _ := call.ArgBytes(1)
			call.ReturnBytes(digestBytes(call.ArgString(0), data))
			return nil
		}},
		"encodingName": {1, func(call *mozjs.Call) error {
			call.Return(mozjs.String(encodingName(call.ArgString(0))))
			return nil
		}},
		"decodeText": {3, func(call *mozjs.Call) error {
			data, _ := call.ArgBytes(1)
			text, err := decodeText(call.ArgString(0), data, call.Arg(2).Bool)
			if err != nil {
				return &mozjs.ThrowError{Type: "TypeError", Message: "TextDecoder.decode: Decoding failed."}
			}
			call.Return(mozjs.String(text))
			return nil
		}},
		"parseURL": {2, func(call *mozjs.Call) error {
			var base *string
			if value := call.Arg(1); value.Kind == mozjs.KindString {
				base = &value.String
			}
			call.Return(urlJSON(parseURL(call.ArgString(0), base)))
			return nil
		}},
		"updateURL": {3, func(call *mozjs.Call) error {
			call.Return(urlJSON(updateURL(call.ArgString(0), call.ArgString(1), call.ArgString(2))))
			return nil
		}},
		"randomUUID": {0, func(call *mozjs.Call) error {
			call.Return(mozjs.String(randomUUID()))
			return nil
		}},
		"randomBytes": {1, func(call *mozjs.Call) error {
			data := make([]byte, max(0, int(call.ArgNumber(0))))
			_, _ = cryptorand.Read(data)
			call.ReturnBytes(data)
			return nil
		}},
	}
	if state.loadImage != nil {
		natives["loadImage"] = hostNative{2, func(call *mozjs.Call) error {
			address, id := call.ArgString(0), call.ArgNumber(1)
			state.pending++
			issued, started := state.loop.now(), time.Now()
			go func() {
				loaded := state.loadImage(address)
				state.loop.push(&task{at: issued + milliseconds(time.Since(started)), job: func() {
					state.dispatch(realm, id, mozjs.Bool(loaded))
					state.loaded()
				}})
			}()
			return nil
		}}
	}
	if state.loadFrame != nil {
		natives["loadFrame"] = hostNative{2, func(call *mozjs.Call) error {
			address, id := call.ArgString(0), call.ArgNumber(1)
			state.pending++
			issued, started := state.loop.now(), time.Now()
			go func() {
				loaded := state.loadFrame(address)
				state.loop.push(&task{at: issued + milliseconds(time.Since(started)), job: func() {
					state.dispatch(realm, id, mozjs.Bool(loaded))
					state.loaded()
				}})
			}()
			return nil
		}}
	}
	if realm.name == "top" {
		natives["shapeEntry"] = hostNative{2, func(call *mozjs.Call) error {
			shape, err := firefoxShape()
			if err != nil {
				return err
			}
			var entries map[string]string
			switch call.ArgString(0) {
			case "pr":
				entries = shape.members
			case "iface":
				entries = shape.ifaces
			default:
				entries = shape.defaults
			}
			call.Return(mozjs.String(entries[call.ArgString(1)]))
			return nil
		}}
		natives["createIframeWindow"] = hostNative{0, func(call *mozjs.Call) error {
			frame, err := state.installRealm("frame", state.top.global)
			if err != nil {
				return err
			}
			call.Return(mozjs.Object(frame.global))
			return nil
		}}
	}
	return natives
}

// realmProfile 生成指定 Realm 的地址、窗口、导航器、屏幕与文档现场值
func (state *agent) realmProfile(realm string) map[string]any {
	profile := state.profile
	values := map[string]any{}
	if len(profile.Navigator) > 0 {
		values["navigator"] = profile.Navigator
	}
	if len(profile.Screen) > 0 {
		values["screen"] = profile.Screen
	}
	window := map[string]any{}
	if state.defaultLastModified == "" {
		loc, _ := time.LoadLocation(state.timezone)
		at := state.navigationStart
		if at.IsZero() {
			at = time.Now()
		}
		state.defaultLastModified = at.In(loc).Format("01/02/2006 15:04:05")
	}
	lastMod, _ := profile.Document["lastModified"].(string)
	if lastMod == "" {
		lastMod = state.defaultLastModified
	}
	if realm == "top" {
		for name, value := range profile.Window {
			window[name] = value
		}
		document := map[string]any{}
		for name, value := range profile.Document {
			document[name] = value
		}
		document["lastModified"] = lastMod
		values["document"] = document
		if width, ok := profile.Window["innerWidth"]; ok {
			values["visualViewport"] = map[string]any{"width": width, "height": profile.Window["innerHeight"]}
		}
		if len(profile.Navigation) > 0 {
			values["performance.navigationEntry"] = profile.Navigation
		}
		if profile.HistoryLength > 0 {
			values["history"] = map[string]any{"length": profile.HistoryLength}
		}
	} else {
		for _, name := range frameWindowNames {
			if value, ok := profile.Window[name]; ok {
				window[name] = value
			}
		}
		document := map[string]any{"lastModified": lastMod}
		if value, ok := profile.Document["cookie"]; ok {
			document["cookie"] = value
		}
		values["document"] = document
		reqStart := 2 + rand.IntN(4)
		respStart := 40 + rand.IntN(140)
		domInt := respStart + 2 + rand.IntN(6)
		domDone := domInt + 1 + rand.IntN(4)
		values["performance.navigationEntry"] = map[string]any{
			"requestStart":               reqStart,
			"finalResponseHeadersStart":  respStart,
			"responseStart":              respStart,
			"responseEnd":                respStart,
			"domInteractive":             domInt,
			"domContentLoadedEventStart": domInt,
			"domContentLoadedEventEnd":   domInt,
			"domComplete":                domDone,
			"loadEventStart":             domDone,
			"loadEventEnd":               domDone,
			"duration":                   domDone,
		}
	}
	// screenLeft 与 screenTop 在 Firefox 中是 screenX 与 screenY 的别名
	for alias, name := range map[string]string{"screenLeft": "screenX", "screenTop": "screenY"} {
		if value, ok := profile.Window[name]; ok {
			window[alias] = value
		}
	}
	result := map[string]any{"hasFocus": profile.HasFocus, "window": window, "values": values, "mediaInputs": append([]string{}, profile.MediaInputs...)}
	if profile.ColorScheme != "" {
		result["colorScheme"] = profile.ColorScheme
	}
	if profile.FrameRate > 0 {
		result["frameRate"] = profile.FrameRate
	}
	if realm == "top" && len(profile.Navigation) > 0 {
		result["domLoading"] = profile.DOMLoading
	}
	if realm == "top" && len(profile.Globals) > 0 {
		result["globals"] = profile.Globals
	}
	if len(profile.LocalStorage) > 0 {
		localStorage := make(map[string]any, len(profile.LocalStorage))
		for key, value := range profile.LocalStorage {
			localStorage[key] = value
		}
		result["localStorage"] = localStorage
	}
	if realm == "top" && profile.PageURL != "" {
		result["location"] = locationProfile(profile.PageURL)
	}
	if realm == "top" && profile.BaseURI != "" {
		result["baseURI"] = profile.BaseURI
	}
	return result
}

// locationProfile 拆分页面地址为 Location 各字段
func locationProfile(raw string) map[string]any {
	protocol, rest, _ := strings.Cut(raw, "//")
	host, path := rest, "/"
	if index := strings.IndexByte(rest, '/'); index >= 0 {
		host, path = rest[:index], rest[index:]
	}
	search, hash := "", ""
	if index := strings.IndexByte(path, '#'); index >= 0 {
		path, hash = path[:index], path[index:]
	}
	if index := strings.IndexByte(path, '?'); index >= 0 {
		path, search = path[:index], path[index:]
	}
	return map[string]any{
		"href": raw, "origin": protocol + "//" + host, "protocol": protocol, "host": host, "hostname": host,
		"port": "", "pathname": path, "search": search, "hash": hash,
	}
}
