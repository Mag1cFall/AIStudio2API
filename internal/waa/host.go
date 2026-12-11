package waa

import (
	"bytes"
	"compress/gzip"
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
// 机制见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序」
const hostScriptName = "self-hosted"

func gunzip(data []byte) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

func firefoxShapeJSON() (string, error) {
	data, err := gunzip(firefoxShapeGzip)
	return string(data), err
}

// shapeTable 是进程内准备一次、各 VM 共用的只读形状表，各 VM 仅在首次读取某接口时按需解析
// 结构见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 形状表结构」
type shapeTable struct {
	// parts 将 defaults/builtins 置空、interfaces 压缩为索引后按 Closure 监听表全局名切分，供各 VM 拼入随机名
	parts []string
	// names 是 defaults 的接口名按原顺序编码的 JSON 数组
	names string
	// defaults、members、ifaces 分别按接口名保存实例默认值、原型成员与接口元信息的 JSON
	defaults map[string]string
	members  map[string]string
	ifaces   map[string]string
}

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

// splitInterfaces 拆分接口表，将各接口的 pr 移入 members、其余元信息移入 ifaces
// 形状表本身仅保留继承链 parents、别名 aliases 与成对迭代器列表 pi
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
// 字段映射见 aistudio/waa/waa.md「2. SpiderMonkey bootstrap 与网络输入 / 账户、指纹与网络形状」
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
	Globals        map[string]any
	LocalStorage   map[string]string
	SessionStorage map[string]string
	HasFocus       bool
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
// 其余属性取形状表 iframe 取值，见 aistudio/waa/waa.md「2. SpiderMonkey bootstrap 与网络输入 / 账户、指纹与网络形状」
var frameWindowNames = []string{"outerWidth", "outerHeight", "screenX", "screenY", "screenLeft", "screenTop", "devicePixelRatio", "mozInnerScreenX"}

// hostJavaScript 为一个 Realm 安装 Function.prototype.toString、计时器与 Firefox DOM，外层逻辑在分片内仅编译一次
// 计时器与 requestIdleCallback 语义见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / Realm 基础能力」
const hostJavaScript = `
(() => {
  'use strict';
  const idleFrameMs = 1000 / 60;
  const hasLiveIdle = (st, queue) => queue.some(entry => st.entries.has(entry.handle));
  const cancelNextIdleIfEmpty = st => {
    if (!hasLiveIdle(st, st.nextQueue)) st.nextQueue.length = 0;
    if (st.nextTask && !hasLiveIdle(st, st.nextQueue) && !hasLiveIdle(st, st.curQueue)) {
      st.input.cancelTask(st.nextTask);
      st.nextTask = 0;
    }
    if (st.curTask && !hasLiveIdle(st, st.curQueue)) {
      st.input.cancelTask(st.curTask);
      st.curTask = 0;
      st.curQueue.length = 0;
    }
  };
  const runIdleEntry = (st, entry, timedOut, periodEnd) => {
    if (!st.entries.delete(entry.handle)) return;
    if (entry.timeoutTask) {
      st.input.cancelTask(entry.timeoutTask);
      entry.timeoutTask = 0;
    }
    cancelNextIdleIfEmpty(st);
    const previous = st.inIdle;
    st.inIdle = !timedOut;
    try {
      const deadline = timedOut ? 0 : (entry.timeout > 0 ? Math.min(periodEnd, entry.requested + entry.timeout) : periodEnd);
      entry.callback(st.domAPI.idleDeadline(timedOut, timedOut ? () => 0 : () => Math.max(0, Math.min(50, deadline - st.input.performanceNow()))));
    } finally {
      st.inIdle = previous;
    }
  };
  const scheduleNextIdle = st => {
    if (st.nextTask || (!hasLiveIdle(st, st.nextQueue) && !hasLiveIdle(st, st.curQueue))) return;
    st.nextTask = st.input.queueTask(idleFrameMs, () => {
      st.nextTask = 0;
      while (st.nextQueue.length > 0) st.curQueue.push(st.nextQueue.shift());
      if (hasLiveIdle(st, st.curQueue)) drainIdleQueue(st);
    });
  };
  const drainIdleQueue = st => {
    const periodEnd = st.input.preciseNow() + 50;
    st.draining = true;
    try {
      while (st.curQueue.length > 0) {
        const entry = st.curQueue.shift();
        if (!st.entries.has(entry.handle)) continue;
        const now = st.input.preciseNow();
        const timedOut = entry.timeout > 0 && now >= entry.requested + entry.timeout;
        if (!timedOut && now >= periodEnd) {
          st.curQueue.unshift(entry);
          scheduleNextIdle(st);
          break;
        }
        runIdleEntry(st, entry, timedOut, periodEnd);
      }
    } finally {
      st.draining = false;
      if (hasLiveIdle(st, st.nextQueue)) scheduleNextIdle(st);
    }
  };
  const scheduleCurrentIdle = st => {
    if (st.curTask || !hasLiveIdle(st, st.curQueue)) return;
    st.curTask = st.input.queueTask(1, () => {
      st.curTask = 0;
      drainIdleQueue(st);
    });
  };
  const ensureIdle = st => st.entries ? st : (st.entries = new Map(), st.curQueue = [], st.nextQueue = [], st);
  const reqIdle = (st, g, callback, options = {}) => {
    if (typeof callback !== 'function') throw new g.TypeError('Window.requestIdleCallback: Argument 1 is not callable.');
    ensureIdle(st);
    const rawTimeout = options && options.timeout !== undefined ? Number(options.timeout) : 0;
    const timeout = rawTimeout > 0 && Number.isFinite(rawTimeout) ? rawTimeout : 0;
    const handle = ++st.handle;
    const entry = { handle, callback, requested: st.input.preciseNow(), timeout, timeoutTask: 0 };
    st.entries.set(handle, entry);
    if (st.inIdle || st.draining) {
      st.nextQueue.push(entry);
    } else {
      st.curQueue.push(entry);
      scheduleCurrentIdle(st);
    }
    if (timeout > 0) {
      entry.timeoutTask = st.input.queueTask(timeout, () => {
        entry.timeoutTask = 0;
        if (!st.entries.has(handle)) return;
        runIdleEntry(st, entry, true, 0);
      });
    }
    return handle;
  };
  const cancelIdle = (st, handle) => {
    if (!st.entries) return;
    const entry = st.entries.get(handle);
    if (!entry) return;
    st.entries.delete(handle);
    if (entry.timeoutTask) {
      st.input.cancelTask(entry.timeoutTask);
      entry.timeoutTask = 0;
    }
    cancelNextIdleIfEmpty(st);
  };
  return (g, input) => {
    const makeRealmFn = input.makeRealmFn;
    const nativeSourceOf = input.nativeSource;
    const originalFunctionToString = g.Function.prototype.toString;
    g.Function.prototype.toString = makeRealmFn(g, 'toString', 0, 'toString', function toString() {
      const marked = nativeSourceOf(this);
      if (marked !== undefined) return marked;
      return originalFunctionToString.call(this);
    });
    const timers = input.timers;
    g.setTimeout = makeRealmFn(g, 'setTimeout', 2, 'setTimeout', timers.setTimeout);
    g.setInterval = makeRealmFn(g, 'setInterval', 2, 'setInterval', timers.setInterval);
    g.clearTimeout = makeRealmFn(g, 'clearTimeout', 1, 'clearTimeout', timers.clear);
    g.clearInterval = makeRealmFn(g, 'clearInterval', 1, 'clearInterval', timers.clear);
    const idleSt = { input, domAPI: null, handle: 0, inIdle: false, draining: false, curTask: 0, nextTask: 0, entries: null, curQueue: null, nextQueue: null };
    g.requestIdleCallback = makeRealmFn(g, 'requestIdleCallback', 1, 'requestIdleCallback', (cb, opts) => reqIdle(idleSt, g, cb, opts));
    g.cancelIdleCallback = makeRealmFn(g, 'cancelIdleCallback', 1, 'cancelIdleCallback', h => cancelIdle(idleSt, h));
    input.setTimeout = g.setTimeout;
    input.clearTimeout = g.clearTimeout;
    const domAPI = input.installDOM(g, input.shape, input.profile, input);
    idleSt.domAPI = domAPI;
    return domAPI;
  };
})()
`

// realmHost 保存 Realm 的全局对象句柄；仅顶层 Realm 持有持久的 dispatch 与 report 句柄
type realmHost struct {
	name     string
	global   mozjs.Handle
	dispatch mozjs.Handle
	report   mozjs.Handle
}

// agent 保存单个账户 VM 的宿主状态，挂靠在所属 waaShard 的共享 JSContext 中运行
// 可变字段与方法仅在所属分片 OS 线程读写；cx、loop、loadImage、loadFrame 创建后不变，可跨 goroutine 读取
type agent struct {
	shard               *waaShard
	cx                  *mozjs.Context
	loop                *eventLoop
	profile             Profile
	loadImage           func(string) bool
	loadFrame           func(string) bool
	pending             int
	settled             []chan struct{}
	timezone            string
	locale              string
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
	reporter            mozjs.Handle
	trusted             mozjs.Handle
	vmNatives           mozjs.Handle
	tasks               map[float64]*bool
	nativeIDs           []int32
	top                 *realmHost
}

// activateVM 在共享分片切换到本 VM 前恢复区域、微任务报告、Trusted Types 与定向中断状态
func (state *agent) activateVM() {
	cx := state.cx
	cx.SetActiveVM(state.loop.vmID)
	if state.shard.curLocale != state.locale {
		cx.SetLocale(state.locale)
		state.shard.curLocale = state.locale
	}
	cx.SetMicrotaskReporter(state.reporter)
	cx.SetTrustedTypes(state.trusted, state.profile.TrustedTypes)
	cx.SetThrowLocation("", 0, 0)
}

// close 仅在分片线程调用，停用顶层 Realm 并释放本 VM 的全部根表句柄与原生函数槽位，保留共享 JSContext
func (state *agent) close() {
	cx := state.cx
	if cx == nil {
		return
	}
	if state.top != nil {
		if state.top.global != 0 {
			cx.SetNonLive(state.top.global)
			cx.Release(state.top.global)
			state.top.global = 0
		}
		cx.Release(state.top.dispatch)
		state.top.dispatch = 0
		cx.Release(state.top.report)
		state.top.report = 0
	}
	cx.Release(state.shared)
	cx.Release(state.track)
	cx.Release(state.notify)
	cx.Release(state.activate)
	cx.Release(state.mouseInput)
	cx.Release(state.keyInput)
	cx.Release(state.warm)
	cx.Release(state.reporter)
	cx.Release(state.trusted)
	cx.Release(state.vmNatives)
	state.shared, state.track, state.notify, state.activate = 0, 0, 0, 0
	state.mouseInput, state.keyInput, state.warm, state.reporter, state.trusted, state.vmNatives = 0, 0, 0, 0, 0, 0
	for _, id := range state.nativeIDs {
		cx.ReleaseNative(id)
	}
	state.nativeIDs = nil
	clear(state.tasks)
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

// report 把回调抛出的 JS 异常交给所属 Realm 的 reportException，并接管释放 thrown.Value 句柄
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

// afterTask 在每个任务结束后为 Promise 拒绝派发 unhandledrejection 与 rejectionhandled，无待发拒绝时直接清理存活表
func (state *agent) afterTask() {
	state.depth++
	err := state.cx.AfterTask(state.track, state.notify)
	state.depth--
	if err != nil {
		state.release(err)
	}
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
// iframe（name != "top"）不向 Go 侧保留持久句柄，从 DOM 移除后可立即由 GC 回收
// Realm 隔离与形状见 aistudio/waa/waa.md「3. 解释器、VM 与 Realm / Realm」
func (state *agent) installRealm(name string, same mozjs.Handle) (*realmHost, error) {
	cx := state.cx
	global, err := cx.NewGlobal(same, state.timezone, state.locale)
	if err != nil {
		return nil, fmt.Errorf("新建 WAA %s Realm: %w", name, err)
	}
	if err := cx.InstallWindowNatives(global); err != nil {
		cx.Release(global)
		return nil, err
	}
	installDOM := state.shard.installDOM
	install := state.shard.installHost
	build := state.shard.buildHost
	stateless := state.shard.statelessNatives
	shardShape := state.shard.shape
	if state.tasks == nil {
		state.tasks = map[float64]*bool{}
	}
	if state.vmNatives == 0 {
		vmObj, err := cx.NewObject(global)
		if err != nil {
			cx.Release(global)
			return nil, err
		}
		for nativeName, native := range state.statefulNatives() {
			fn, slot, err := cx.NewFunctionTracked(global, nativeName, native.arity, native.call)
			if err != nil {
				cx.Release(vmObj)
				cx.Release(global)
				return nil, err
			}
			state.nativeIDs = append(state.nativeIDs, slot)
			err = cx.Set(vmObj, nativeName, mozjs.Object(fn))
			cx.Release(fn)
			if err != nil {
				cx.Release(vmObj)
				cx.Release(global)
				return nil, err
			}
		}
		state.vmNatives = vmObj
	}
	config, err := cx.NewObject(global)
	if err != nil {
		cx.Release(global)
		return nil, err
	}
	defer cx.Release(config)
	profileJSON, err := json.Marshal(state.realmProfile(name))
	if err != nil {
		cx.Release(global)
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
		closureName := "closure_lm_" + strconv.Itoa(rand.IntN(1000000))
		fields["closureName"] = mozjs.String(closureName)
	}
	for key, value := range fields {
		if err := cx.Set(config, key, value); err != nil {
			cx.Release(global)
			return nil, err
		}
	}
	sharedVal := mozjs.Undefined()
	if state.shared != 0 {
		sharedVal = mozjs.Object(state.shared)
	}
	resVal, err := state.invoke(build, 0, mozjs.Object(global), mozjs.Object(stateless), mozjs.Object(state.vmNatives), mozjs.Object(installDOM), mozjs.Object(install), mozjs.Object(config), sharedVal, mozjs.Object(shardShape))
	if err != nil {
		state.release(err)
		cx.Release(global)
		return nil, fmt.Errorf("安装 WAA %s 宿主: %w", name, err)
	}
	defer cx.ReleaseValue(resVal)
	realm := &realmHost{name: name, global: global}
	if name != "top" {
		return realm, nil
	}
	if resVal.Kind != mozjs.KindHandle {
		cx.Release(global)
		return nil, fmt.Errorf("安装 WAA %s 宿主: %w", name, errors.New("not an object"))
	}
	result := resVal.Handle
	if realm.dispatch, err = handleOf(cx.Get(result, "dispatch")); err != nil {
		cx.Release(global)
		return nil, err
	}
	if realm.report, err = handleOf(cx.Get(result, "report")); err != nil {
		cx.Release(realm.dispatch)
		cx.Release(global)
		return nil, err
	}
	if state.shared == 0 {
		if err := state.installAgent(result); err != nil {
			cx.Release(realm.dispatch)
			cx.Release(realm.report)
			cx.Release(global)
			return nil, err
		}
	}
	return realm, nil
}

// installAgent 保存顶层宿主返回的共享状态、交互输入与预热入口、Promise 拒绝及微任务异常回调和 TrustedScript 登记表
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
	if state.reporter, err = handleOf(cx.Get(result, "reportMicrotask")); err != nil {
		return err
	}
	cx.SetMicrotaskReporter(state.reporter)
	registry, err := handleOf(cx.Get(state.shared, "registry"))
	if err != nil {
		return err
	}
	state.trusted, err = handleOf(cx.Get(registry, "trusted"))
	cx.Release(registry)
	if err != nil {
		return err
	}
	cx.SetTrustedTypes(state.trusted, state.profile.TrustedTypes)
	return nil
}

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

// statefulNatives 返回单个账户 VM 独占的调度、iframe 创建与网络载入原生函数，供顶层与所有 iframe 共用
func (state *agent) statefulNatives() map[string]hostNative {
	natives := map[string]hostNative{
		"schedule": {2, func(call *mozjs.Call) error {
			delay, id := call.ArgNumber(0), call.ArgNumber(1)
			wait := time.Duration(delay * float64(time.Millisecond))
			if delay != delay || wait < 0 {
				wait = 0
			}
			halted := state.loop.scheduleCancelable(wait, func() {
				delete(state.tasks, id)
				state.dispatch(state.top, id, mozjs.Undefined())
			})
			state.tasks[id] = halted
			return nil
		}},
		"cancel": {1, func(call *mozjs.Call) error {
			id := call.ArgNumber(0)
			if halted, ok := state.tasks[id]; ok {
				delete(state.tasks, id)
				state.loop.cancel(halted)
			}
			return nil
		}},
		"createIframeWindow": {0, func(call *mozjs.Call) error {
			frame, err := state.installRealm("frame", state.top.global)
			if err != nil {
				return err
			}
			call.Return(mozjs.Object(frame.global))
			// 立即释放 Go 侧根表句柄，由 DOM/JS 持有，iframe 从 DOM 移除后即可回收
			state.cx.Release(frame.global)
			return nil
		}},
	}
	if state.loadImage != nil {
		natives["loadImage"] = hostNative{2, func(call *mozjs.Call) error {
			address, id := call.ArgString(0), call.ArgNumber(1)
			state.pending++
			// 完成回调排在发出时的 VM 时刻加真实网络耗时处，见 aistudio/waa/waa.md「3. 解释器、VM 与 Realm / 事件循环」
			issued, started := state.loop.now(), time.Now()
			go func() {
				loaded := state.loadImage(address)
				state.loop.push(&task{at: issued + milliseconds(time.Since(started)), job: func() {
					state.dispatch(state.top, id, mozjs.Bool(loaded))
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
					state.dispatch(state.top, id, mozjs.Bool(loaded))
					state.loaded()
				}})
			}()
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
		// iframe 导航时序按毫秒生成单调递增的站内文档加载阶段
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
	if len(profile.SessionStorage) > 0 {
		sessionStorage := make(map[string]any, len(profile.SessionStorage))
		for key, value := range profile.SessionStorage {
			sessionStorage[key] = value
		}
		result["sessionStorage"] = sessionStorage
	}
	if realm == "top" && profile.PageURL != "" {
		result["location"] = locationProfile(profile.PageURL)
	}
	if realm == "top" && profile.BaseURI != "" {
		result["baseURI"] = profile.BaseURI
	}
	return result
}

// locationProfile 按无显式端口的页面地址拆出 Location 各字段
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
