// Package mozjs 经 cgo 嵌入 SpiderMonkey，提供线程绑定的上下文、根表句柄、求值、Go 原生函数、微任务与中断
package mozjs

/*
#cgo CXXFLAGS: -std=c++20 -fno-rtti -fno-exceptions -DSTATIC_JS_API -DJS_STANDALONE -Wno-invalid-offsetof -Wno-attributes
#cgo windows,amd64 CXXFLAGS: -DXP_WIN
#cgo windows,amd64 LDFLAGS: -ljs_static -ljsrust -Wl,-Bstatic -lc++ -lunwind -Wl,-Bdynamic -lws2_32 -lwinmm -lpsapi -ldbghelp -lntdll -luserenv -lbcrypt -ladvapi32 -lshell32 -lole32 -loleaut32 -luuid -lsynchronization
#cgo linux,amd64 CXXFLAGS: -DXP_UNIX -DXP_LINUX
#cgo linux,amd64 LDFLAGS: -ljs_static -ljsrust -Wl,-Bstatic -lstdc++ -Wl,-Bdynamic -lm -ldl -lpthread
#cgo linux,arm64,!android CXXFLAGS: -DXP_UNIX -DXP_LINUX
#cgo linux,arm64,!android LDFLAGS: -ljs_static -ljsrust -Wl,-Bstatic -lstdc++ -Wl,-Bdynamic -lm -ldl -lpthread
#cgo android,arm64 CXXFLAGS: -DXP_UNIX -DXP_LINUX -DANDROID -pthread
#cgo android,arm64 LDFLAGS: -ljs_static -ljsrust -lmozglue -Wl,-Bstatic -lc++_static -lc++abi -lunwind -Wl,-Bdynamic -lm -ldl -llog -landroid
#cgo darwin,amd64 CXXFLAGS: -DXP_UNIX -DXP_DARWIN -DXP_MACOSX
#cgo darwin,amd64 LDFLAGS: -ljs_static -ljsrust -lc++ -framework CoreFoundation -framework Security
#cgo darwin,arm64 CXXFLAGS: -DXP_UNIX -DXP_DARWIN -DXP_MACOSX
#cgo darwin,arm64 LDFLAGS: -ljs_static -ljsrust -lc++ -framework CoreFoundation -framework Security
#include <stdlib.h>
#include "mozjs.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"
)

// Handle 是上下文根表中 JS 值的句柄，0 表示 undefined，非 0 句柄须经 Context.Release 释放
type Handle uint32

type Kind int32

const (
	KindUndefined Kind = C.MZ_UNDEFINED
	KindNull      Kind = C.MZ_NULL
	KindBool      Kind = C.MZ_BOOL
	KindNumber    Kind = C.MZ_NUMBER
	KindString    Kind = C.MZ_STRING
	KindHandle    Kind = C.MZ_HANDLE
)

// Value 是跨边界的 JS 值：原始值按种类保存，Kind 为 KindHandle 时须经 Context.ReleaseValue 释放
type Value struct {
	Kind   Kind
	Bool   bool
	Number float64
	String string
	Handle Handle
}

func Undefined() Value { return Value{} }

func Null() Value { return Value{Kind: KindNull} }

func Bool(value bool) Value { return Value{Kind: KindBool, Bool: value} }

func Number(value float64) Value { return Value{Kind: KindNumber, Number: value} }

func String(value string) Value { return Value{Kind: KindString, String: value} }

func Object(handle Handle) Value { return Value{Kind: KindHandle, Handle: handle} }

// NativeFunc 是由 JS 调用的 Go 函数，返回 *ThrowError 按指定类型抛出，其余错误以 Error 抛出
type NativeFunc func(call *Call) error

// ThrowError 让原生函数以当前全局对象中名为 Type 的错误构造器抛出 Message
type ThrowError struct {
	Type    string
	Message string
}

func (err *ThrowError) Error() string { return err.Type + ": " + err.Message }

// Error 是 JS 抛出的异常，Line 与 Column 为 1 起始
// Value 非 0 时为异常值根表句柄，由调用方负责经 Context.Release 释放
type Error struct {
	Message  string
	Stack    string
	Filename string
	Line     int
	Column   int
	Value    Handle
}

func (err *Error) Error() string {
	if err.Stack != "" {
		return err.Message + "\n" + err.Stack
	}
	return err.Message
}

// Options 是新建上下文的参数；HeapBytes 为 0 时使用 SpiderMonkey 默认上限，Locale 为空时沿用默认区域
type Options struct {
	HeapBytes uint32
	Locale    string
}

// Context 是绑定到创建它的锁定 OS 线程的 JSContext
// 并发约束：除 Interrupt、InterruptVM 与 SetAsyncWake 外，其余方法与 Close 均须在创建线程调用
type Context struct {
	c           *C.mz_context
	id          uintptr
	natives     []NativeFunc
	freeNatives []int32
	onAsyncWake func()
	// mu 保护 closed 与 onAsyncWake，使 Close 与跨线程的 Interrupt、InterruptVM 及后台唤醒互斥
	mu     sync.Mutex
	closed bool
}

var (
	initOnce sync.Once
	initErr  error
	contexts sync.Map
	nextID   atomic.Uintptr
	// stackSlack 为设置 JS 原生栈配额时从 OS 线程栈扣除的 C++/cgo 帧预留字节数
	stackSlack = 256 << 10
)

// Init 初始化进程内的 SpiderMonkey，只执行一次，并在后台预热 Windows TSC 频率标定
func Init() error {
	initOnce.Do(func() {
		if reason := C.mz_init(); reason != nil {
			initErr = fmt.Errorf("初始化 SpiderMonkey: %s", C.GoString(reason))
		} else {
			go func() { _ = CPU() }()
		}
	})
	return initErr
}

// NewContext 在当前 OS 线程创建上下文，调用方须先锁定线程（runtime.LockOSThread）并在同线程 Close
func NewContext(options Options) (*Context, error) {
	if err := Init(); err != nil {
		return nil, err
	}
	quota := int(C.mz_thread_stack_size()) - stackSlack
	if quota < 512<<10 {
		quota = 512 << 10
	}
	id := nextID.Add(1)
	locale := C.CString(options.Locale)
	defer C.free(unsafe.Pointer(locale))
	handle := C.mz_context_new(C.uintptr_t(id), C.uint32_t(options.HeapBytes), C.size_t(quota), locale)
	if handle == nil {
		return nil, errors.New("创建 SpiderMonkey 上下文失败")
	}
	context := &Context{c: handle, id: id}
	contexts.Store(id, context)
	return context, nil
}

// Now 返回单调时钟的毫秒数（微秒精度），可并发调用
func Now() float64 { return float64(C.mz_now()) }

// Close 排空异步任务并在创建线程销毁 JSContext 及其根表
func (cx *Context) Close() {
	cx.mu.Lock()
	defer cx.mu.Unlock()
	if cx.closed {
		return
	}
	cx.closed = true
	contexts.Delete(cx.id)
	C.mz_context_free(cx.c)
}

func (cx *Context) takeError() error {
	var exception C.mz_exception
	if !C.mz_take_exception(cx.c, &exception) {
		return errors.New("SpiderMonkey 调用失败")
	}
	err := &Error{
		Message: C.GoString(exception.message), Stack: C.GoString(exception.stack), Filename: C.GoString(exception.filename),
		Line: int(exception.line), Column: int(exception.column), Value: Handle(exception.value),
	}
	C.mz_free(unsafe.Pointer(exception.message))
	C.mz_free(unsafe.Pointer(exception.stack))
	C.mz_free(unsafe.Pointer(exception.filename))
	return err
}

// fromC 把 mz_value 转为 Value 并释放其字符串
func fromC(value *C.mz_value) Value {
	result := Value{Kind: Kind(value.kind), Bool: bool(value.boolean), Number: float64(value.number), Handle: Handle(value.handle)}
	if result.Kind == KindString {
		result.String = C.GoStringN(value.str, C.int(value.len))
		C.mz_free(unsafe.Pointer(value.str))
	}
	return result
}

// cValues 把参数写入 buf（容量足够时复用栈上数组），返回写入切片与 C 字符串释放函数
func cValues(values []Value, buf []C.mz_value) ([]C.mz_value, func()) {
	if len(values) == 0 {
		return nil, func() {}
	}
	var converted []C.mz_value
	if len(values) <= len(buf) {
		converted = buf[:len(values)]
	} else {
		converted = make([]C.mz_value, len(values))
	}
	var strBuf [8]*C.char
	strings := strBuf[:0]
	for index, value := range values {
		item := &converted[index]
		item.kind = C.int32_t(value.Kind)
		item.boolean = C.bool(value.Bool)
		item.number = C.double(value.Number)
		item.handle = C.uint32_t(value.Handle)
		if value.Kind == KindString {
			item.str = C.CString(value.String)
			item.len = C.size_t(len(value.String))
			strings = append(strings, item.str)
		}
	}
	if len(strings) == 0 {
		return converted, func() {}
	}
	return converted, func() {
		for _, pointer := range strings {
			C.free(unsafe.Pointer(pointer))
		}
	}
}

func (cx *Context) Release(handle Handle) {
	if handle != 0 {
		C.mz_release(cx.c, C.uint32_t(handle))
	}
}

func (cx *Context) ReleaseValue(value Value) {
	if value.Kind == KindHandle {
		cx.Release(value.Handle)
	}
}

// SetLocale 同步更新当前线程的 Camoufox 区域覆盖与运行时默认区域（空串时复位）
func (cx *Context) SetLocale(locale string) {
	cLocale := C.CString(locale)
	defer C.free(unsafe.Pointer(cLocale))
	C.mz_set_locale(cx.c, cLocale)
}

// NewGlobal 新建 Window 全局对象并返回句柄；same 非 0 时共用其 compartment 与 Zone，否则新建
// timezone 与 locale 非空时写入该 Realm 覆盖
func (cx *Context) NewGlobal(same Handle, timezone, locale string) (Handle, error) {
	zone := C.CString(timezone)
	defer C.free(unsafe.Pointer(zone))
	var cLocale *C.char
	if locale != "" {
		cLocale = C.CString(locale)
		defer C.free(unsafe.Pointer(cLocale))
	}
	handle := Handle(C.mz_global_new(cx.c, C.uint32_t(same), zone, cLocale))
	if handle == 0 {
		return 0, cx.takeError()
	}
	return handle, nil
}

// SetNonLive 标记全局对象所属 Realm 已停用并清空其 Window 保留槽
func (cx *Context) SetNonLive(global Handle) {
	if global != 0 {
		C.mz_set_non_live(cx.c, C.uint32_t(global))
	}
}

// SetAnchorGlobal 登记分片锚点全局对象句柄，供跳板识别并重建锚点 Realm 异常
func (cx *Context) SetAnchorGlobal(global Handle) {
	C.mz_set_anchor_global(cx.c, C.uint32_t(global))
}

// SetActiveVM 设置当前正在执行的 VM 编号并清除陈旧中断标志
func (cx *Context) SetActiveVM(vmID uint64) {
	C.mz_set_active_vm(cx.c, C.uint64_t(vmID))
}

// ClearInterrupt 清除当前上下文的中断标志
func (cx *Context) ClearInterrupt() {
	C.mz_clear_interrupt(cx.c)
}

// ClearRejections 清空尚未派发的 Promise 拒绝记录
func (cx *Context) ClearRejections() {
	C.mz_clear_rejections(cx.c)
}

// AfterTask 在任务结束后清理 WeakRef 存活表；track 非 0 且有待派发拒绝时调用 track 与 notify 并排空微任务
func (cx *Context) AfterTask(track, notify Handle) error {
	if !C.mz_after_task(cx.c, C.uint32_t(track), C.uint32_t(notify)) {
		return cx.takeError()
	}
	return nil
}

// SnapshotResult 是 RunSnapshot 的返回结果，ClockEnd 与 CPUMS 单位均为毫秒
// Done 为假表示结果未在当前微任务检查点内产出，将经 deliver 异步回调
type SnapshotResult struct {
	Proof    string
	Done     bool
	ClockEnd float64
	CPUMS    float64
}

// RunSnapshot 在单次 cgo 调用内重置 VM 时钟、执行 snapshot、排空微任务、处理拒绝并采样耗时
// started 与 limit 单位为毫秒，hasDigest 为假时向 runner 传 undefined
func (cx *Context) RunSnapshot(started, pace, limit float64, runner, snapshotFn Handle, digest string, hasDigest bool, deliver Handle, id float64, track, notify Handle) (SnapshotResult, error) {
	var cDigest *C.char
	var stackBuf [128]C.char
	if hasDigest {
		if len(digest) < len(stackBuf) {
			for i := 0; i < len(digest); i++ {
				stackBuf[i] = C.char(digest[i])
			}
			stackBuf[len(digest)] = 0
			cDigest = &stackBuf[0]
		} else {
			cDigest = C.CString(digest)
			defer C.free(unsafe.Pointer(cDigest))
		}
	}
	var raw C.mz_snapshot_result
	ok := C.mz_run_snapshot(cx.c, C.double(started), C.double(pace), C.double(limit), C.uint32_t(runner),
		C.uint32_t(snapshotFn), cDigest, C.size_t(len(digest)), C.bool(hasDigest),
		C.uint32_t(deliver), C.double(id), C.uint32_t(track), C.uint32_t(notify), &raw)
	res := SnapshotResult{
		Done:     bool(raw.done),
		ClockEnd: float64(raw.clock_end),
		CPUMS:    float64(raw.cpu_ms),
	}
	if raw.proof != nil {
		res.Proof = C.GoStringN(raw.proof, C.int(raw.proof_len))
		C.mz_free(unsafe.Pointer(raw.proof))
	}
	if !ok {
		return res, cx.takeError()
	}
	return res, nil
}

// Evaluate 在 global 的 Realm 中编译（复用进程级 XDR 缓存）并执行脚本，line 为 1 起始行号
func (cx *Context) Evaluate(global Handle, source, filename string, line int) (Value, error) {
	cSource := C.CString(source)
	defer C.free(unsafe.Pointer(cSource))
	cName := C.CString(filename)
	defer C.free(unsafe.Pointer(cName))
	var out C.mz_value
	if !C.mz_evaluate(cx.c, C.uint32_t(global), cSource, C.size_t(len(source)), cName, C.uint32_t(line), &out) {
		return Value{}, cx.takeError()
	}
	return fromC(&out), nil
}

// RunTimedCall 在单次 cgo 内完成设表、调用函数 fn、执行 AfterTask 并返回结束 VM 时钟
// started、limit 与返回时钟单位为毫秒；wantResult 为 false 时在 C 侧丢弃返回值
func (cx *Context) RunTimedCall(started, pace, limit float64, fn, this Handle, track, notify Handle, wantResult bool, args ...Value) (Value, float64, error) {
	var buf [8]C.mz_value
	converted, free := cValues(args, buf[:])
	defer free()
	var pointer *C.mz_value
	if len(converted) > 0 {
		pointer = &converted[0]
	}
	var out C.mz_value
	var outPtr *C.mz_value
	if wantResult {
		outPtr = &out
	}
	var clockEnd C.double
	if !C.mz_run_timed_call(cx.c, C.double(started), C.double(pace), C.double(limit), C.uint32_t(fn), C.uint32_t(this),
		pointer, C.int(len(converted)), C.uint32_t(track), C.uint32_t(notify), outPtr, &clockEnd) {
		return Value{}, float64(clockEnd), cx.takeError()
	}
	if !wantResult {
		return Value{}, float64(clockEnd), nil
	}
	return fromC(&out), float64(clockEnd), nil
}

// Call 以 this 调用函数 fn，this 为 0 时为 undefined
func (cx *Context) Call(fn Handle, this Handle, args ...Value) (Value, error) {
	var buf [8]C.mz_value
	converted, free := cValues(args, buf[:])
	defer free()
	var pointer *C.mz_value
	if len(converted) > 0 {
		pointer = &converted[0]
	}
	var out C.mz_value
	if !C.mz_call_function(cx.c, C.uint32_t(fn), C.uint32_t(this), pointer, C.int(len(converted)), &out) {
		return Value{}, cx.takeError()
	}
	return fromC(&out), nil
}

func (cx *Context) Get(object Handle, name string) (Value, error) {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	var out C.mz_value
	if !C.mz_get_property(cx.c, C.uint32_t(object), cName, &out) {
		return Value{}, cx.takeError()
	}
	return fromC(&out), nil
}

func (cx *Context) Set(object Handle, name string, value Value) error {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	var item C.mz_value
	item.kind = C.int32_t(value.Kind)
	item.boolean = C.bool(value.Bool)
	item.number = C.double(value.Number)
	item.handle = C.uint32_t(value.Handle)
	if value.Kind == KindString {
		item.str = C.CString(value.String)
		item.len = C.size_t(len(value.String))
		defer C.free(unsafe.Pointer(item.str))
	}
	if !C.mz_set_property(cx.c, C.uint32_t(object), cName, &item) {
		return cx.takeError()
	}
	return nil
}

// NewObject 在 global 的 Realm 中新建普通对象
func (cx *Context) NewObject(global Handle) (Handle, error) {
	handle := Handle(C.mz_new_object(cx.c, C.uint32_t(global)))
	if handle == 0 {
		return 0, cx.takeError()
	}
	return handle, nil
}

// ParseJSON 在 global 的 Realm 中解析 JSON
func (cx *Context) ParseJSON(global Handle, text string) (Value, error) {
	cText := C.CString(text)
	defer C.free(unsafe.Pointer(cText))
	var out C.mz_value
	if !C.mz_parse_json(cx.c, C.uint32_t(global), cText, C.size_t(len(text)), &out) {
		return Value{}, cx.takeError()
	}
	return fromC(&out), nil
}

// NewFunction 在 global 的 Realm 中新建调用 fn 的原生函数，nargs 为函数 length
// 槽位随 Context 存活；需在单 VM 关闭时回收的闭包改用 NewFunctionTracked
func (cx *Context) NewFunction(global Handle, name string, nargs int, fn NativeFunc) (Handle, error) {
	handle, _, err := cx.NewFunctionTracked(global, name, nargs, fn)
	return handle, err
}

// NewFunctionTracked 在 global 的 Realm 中新建调用 fn 的原生函数并返回可经 ReleaseNative 归还的槽位编号
func (cx *Context) NewFunctionTracked(global Handle, name string, nargs int, fn NativeFunc) (Handle, int32, error) {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	var slot int32
	if n := len(cx.freeNatives); n > 0 {
		slot = cx.freeNatives[n-1]
		cx.freeNatives = cx.freeNatives[:n-1]
		cx.natives[slot] = fn
	} else {
		slot = int32(len(cx.natives))
		cx.natives = append(cx.natives, fn)
	}
	handle := Handle(C.mz_new_function(cx.c, C.uint32_t(global), cName, C.uint32_t(nargs), C.int32_t(slot)))
	if handle == 0 {
		cx.natives[slot] = nil
		cx.freeNatives = append(cx.freeNatives, slot)
		return 0, -1, cx.takeError()
	}
	return handle, slot, nil
}

// ReleaseNative 释放先前经 NewFunctionTracked 登记的 Go 原生函数闭包，允许槽位复用
func (cx *Context) ReleaseNative(slot int32) {
	if slot < 0 || int(slot) >= len(cx.natives) || cx.natives[slot] == nil {
		return
	}
	cx.natives[slot] = nil
	cx.freeNatives = append(cx.freeNatives, slot)
}

// InstallHostNatives 在 target 上定义全部 C++ 宿主原生函数（共 25 个）：
//   - 时钟与诊断：now、taskStarted、kindOf、throwLocation、incumbent、
//     callListener、microtaskCheckpoint、promiseResult
//   - 惰性全局与 Realm：lazyGlobals、resolveStandard、stdClassNames、
//     arrayProtoValues、hasOwn、setNonLive、setRealmClock
//   - WebIDL 原型与跳板：hasProtoSpec、registerProtoSpec、newLazyProto、setLazyProtoCtor、
//     makeWebIDLGetter、makeWebIDLSetter、makeWebIDLMethod、makeWebIDLCtor、makeRealmFn、webidlSource
func (cx *Context) InstallHostNatives(target Handle) error {
	if !C.mz_install_host_natives(cx.c, C.uint32_t(target)) {
		return cx.takeError()
	}
	return nil
}

// InstallWindowNatives 在全局对象上定义 queueMicrotask、atob 与 btoa
func (cx *Context) InstallWindowNatives(global Handle) error {
	if !C.mz_install_window_natives(cx.c, C.uint32_t(global)) {
		return cx.takeError()
	}
	return nil
}

// RunJobs 执行微任务检查点并清理当前 WeakRef 存活表
func (cx *Context) RunJobs() { C.mz_run_jobs(cx.c) }

// PeekDispatchable 查看队首后台异步任务所属 VM 编号（0 表示未绑定），队列为空时返回 false
func (cx *Context) PeekDispatchable() (uint64, bool) {
	var vmID C.uint64_t
	if !C.mz_peek_dispatchable(cx.c, &vmID) {
		return 0, false
	}
	return uint64(vmID), true
}

// RunNextDispatchable 弹出并执行一个后台异步任务，shuttingDown 为假时同步排空微任务，为真时中止释放
func (cx *Context) RunNextDispatchable(shuttingDown bool) bool {
	return bool(C.mz_run_next_dispatchable(cx.c, C.bool(shuttingDown)))
}

// SetAsyncWake 设置后台异步任务入队时唤醒事件循环的回调（可跨线程调用，须非阻塞）
func (cx *Context) SetAsyncWake(fn func()) {
	cx.mu.Lock()
	cx.onAsyncWake = fn
	cx.mu.Unlock()
}

// ClearKeptObjects 结束当前任务的 WeakRef 存活期
func (cx *Context) ClearKeptObjects() { C.mz_clear_kept_objects(cx.c) }

// SetMicrotaskReporter 设置微任务异常报告函数（参数为 global, exception），fn 为 0 时清除
func (cx *Context) SetMicrotaskReporter(fn Handle) { C.mz_set_microtask_reporter(cx.c, C.uint32_t(fn)) }

// FlushRejections 按发生顺序以 (promise, handled, global) 调用 fn 并清空 Promise 拒绝记录
func (cx *Context) FlushRejections(fn Handle) error {
	if !C.mz_flush_rejections(cx.c, C.uint32_t(fn)) {
		return cx.takeError()
	}
	return nil
}

// SetTrustedTypes 设置 TrustedScript 源码 WeakMap 句柄与字符串代码编译拦截开关，registry 为 0 时停用校验
func (cx *Context) SetTrustedTypes(registry Handle, block bool) {
	C.mz_set_trusted_types(cx.c, C.uint32_t(registry), C.bool(block))
}

// SetThrowLocation 设置宿主 throwLocation 返回的抛出位置
func (cx *Context) SetThrowLocation(filename string, line, column int) {
	cName := C.CString(filename)
	defer C.free(unsafe.Pointer(cName))
	C.mz_set_throw_location(cx.c, cName, C.uint32_t(line), C.uint32_t(column))
}

// Interrupt 请求终止正在执行的脚本，可跨 goroutine 调用
func (cx *Context) Interrupt() {
	cx.mu.Lock()
	defer cx.mu.Unlock()
	if !cx.closed {
		C.mz_request_interrupt(cx.c)
	}
}

// InterruptVM 在指定 VM 正在执行或 vmID 为 0 时请求中断，可跨 goroutine 调用
func (cx *Context) InterruptVM(vmID uint64) {
	cx.mu.Lock()
	defer cx.mu.Unlock()
	if !cx.closed {
		C.mz_request_interrupt_vm(cx.c, C.uint64_t(vmID))
	}
}

// GC 执行一次完整 GC，保留 JIT 代码
func (cx *Context) GC() { C.mz_gc(cx.c, false) }

// ShrinkGC 执行一次收缩的完整 GC，归还空闲内存并丢弃 JIT 代码
func (cx *Context) ShrinkGC() { C.mz_gc(cx.c, true) }

// MaybeGC 在任务时钟之外检查堆阈值并按需执行保留 JIT 的常规 GC
func (cx *Context) MaybeGC() { C.mz_maybe_gc(cx.c) }

// Call 封装单次 JS 调用 Go 原生函数的上下文，仅在对应 NativeFunc 返回前有效
type Call struct {
	c       *C.mz_call
	context *Context
}

// Arg 返回第 index 个参数，对象等值的句柄由调用方释放
func (call *Call) Arg(index int) Value {
	var out C.mz_value
	if !C.mz_call_arg(call.c, C.uint32_t(index), &out) {
		return Value{}
	}
	return fromC(&out)
}

// ArgString 返回第 index 个参数的字符串，不是字符串时为空串
func (call *Call) ArgString(index int) string {
	value := call.Arg(index)
	call.context.ReleaseValue(value)
	return value.String
}

// ArgNumber 返回第 index 个参数的数值，不是数值时为 0
func (call *Call) ArgNumber(index int) float64 {
	value := call.Arg(index)
	call.context.ReleaseValue(value)
	return value.Number
}

// ArgBytes 复制第 index 个参数（ArrayBuffer 或视图）的字节，非二进制数据时返回 nil, false
func (call *Call) ArgBytes(index int) ([]byte, bool) {
	var data *C.uint8_t
	var size C.size_t
	if !C.mz_call_arg_bytes(call.c, C.uint32_t(index), &data, &size) {
		return nil, false
	}
	defer C.mz_free(unsafe.Pointer(data))
	return C.GoBytes(unsafe.Pointer(data), C.int(size)), true
}

func (call *Call) Return(value Value) {
	var item C.mz_value
	item.kind = C.int32_t(value.Kind)
	item.boolean = C.bool(value.Bool)
	item.number = C.double(value.Number)
	item.handle = C.uint32_t(value.Handle)
	if value.Kind == KindString {
		item.str = C.CString(value.String)
		item.len = C.size_t(len(value.String))
		defer C.free(unsafe.Pointer(item.str))
	}
	C.mz_call_return(call.c, &item)
}

// ReturnBytes 以字节新建 ArrayBuffer 作为返回值
func (call *Call) ReturnBytes(data []byte) {
	var pointer *C.uint8_t
	if len(data) > 0 {
		pointer = (*C.uint8_t)(unsafe.Pointer(&data[0]))
	}
	C.mz_call_return_bytes(call.c, pointer, C.size_t(len(data)))
}

func (call *Call) throw(kind, message string) {
	cKind, cMessage := C.CString(kind), C.CString(message)
	defer C.free(unsafe.Pointer(cKind))
	defer C.free(unsafe.Pointer(cMessage))
	C.mz_call_throw(call.c, cKind, cMessage)
}

//export mzGoWakeAsync
func mzGoWakeAsync(id C.uintptr_t) {
	value, ok := contexts.Load(uintptr(id))
	if !ok {
		return
	}
	context := value.(*Context)
	context.mu.Lock()
	wake := context.onAsyncWake
	context.mu.Unlock()
	if wake != nil {
		wake()
	}
}

//export mzGoNative
func mzGoNative(id C.uintptr_t, native C.int32_t, raw *C.mz_call) C.bool {
	value, _ := contexts.Load(uintptr(id))
	context := value.(*Context)
	call := &Call{c: raw, context: context}
	fn := context.natives[native]
	if fn == nil {
		return true
	}
	if err := fn(call); err != nil {
		var thrown *ThrowError
		if errors.As(err, &thrown) {
			call.throw(thrown.Type, thrown.Message)
		} else {
			call.throw("Error", err.Error())
		}
		return false
	}
	return true
}
