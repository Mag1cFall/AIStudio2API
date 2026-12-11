// mozjs.cpp 实现 mozjs.h：上下文、根表、XDR 求值、微任务、异步派发、Go 回调与 WebIDL 宿主加速
#include "mozjs.h"
#include "clock.h"

#include <atomic>
#include <chrono>
#include <condition_variable>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <deque>
#include <list>
#include <memory>
#include <mutex>
#include <string>
#include <thread>
#include <unordered_map>
#include <unordered_set>
#include <utility>
#include <vector>

#include "jsapi.h"
#include "jsfriendapi.h"
#include "js/Array.h"
#include "js/ArrayBuffer.h"
#include "js/BuildId.h"
#include "js/HelperThreadAPI.h"
#include "js/Transcoding.h"
#include "js/experimental/JSStencil.h"
#include "js/CallAndConstruct.h"
#include "js/CharacterEncoding.h"
#include "js/CompilationAndEvaluation.h"
#include "js/ContextOptions.h"
#include "js/Conversions.h"
#include "js/ErrorReport.h"
#include "js/Exception.h"
#include "js/GCAPI.h"
#include "js/GlobalObject.h"
#include "js/Initialization.h"
#include "js/Interrupt.h"
#include "js/JSON.h"
#include "js/LocaleSensitive.h"
#include "js/MemoryFunctions.h"
#include "js/Object.h"
#include "js/Promise.h"
#include "js/PropertyAndElement.h"
#include "js/PropertyDescriptor.h"
#include "js/Proxy.h"
#include "js/Realm.h"
#include "js/RealmOptions.h"
#include "js/SavedFrameAPI.h"
#include "js/SourceText.h"
#include "js/Stack.h"
#include "js/String.h"
#include "js/Warnings.h"
#include "js/WeakMap.h"
#include "js/Wrapper.h"
#include "js/experimental/TypedData.h"
#include "js/friend/MicroTask.h"

#ifdef _WIN32
#  include <windows.h>
extern "C" __declspec(dllimport) void WINAPI GetCurrentThreadStackLimits(PULONG_PTR low, PULONG_PTR high);
#else
#  include <pthread.h>
#endif

extern "C" bool mzGoNative(uintptr_t id, int32_t native, mz_call* call);
extern "C" void mzGoWakeAsync(uintptr_t id);
extern "C" void mozjs_set_camou_locale(const char* locale);
extern "C" bool mozjs_delete_global_property(JSContext* cx, JSObject* global, JS::HandleId id);

class HostJobQueue;

// Rejection 记录一次 Promise 拒绝跟踪事件，promise 由 TraceRoots 保持 GC 存活
struct Rejection {
  JS::Heap<JSObject*> promise;
  bool handled;
};

// CapturedException 保存失败调用捕获的异常，line 与 column 为 1 起始，value 非 0 时为根表句柄
struct CapturedException {
  std::string message;
  std::string stack;
  std::string filename;
  uint32_t line = 0;
  uint32_t column = 0;
  uint32_t value = 0;
  bool present = false;
};

// mz_context 持有单个 JSContext 及其根表、微任务、异步派发队列与宿主状态
// 线程与锁归属：
// - interrupt 与 activeVMID 为原子字段，供跨线程中断与定向中断核对
// - dispatchables 与 shuttingDown 由 dispatchMu 保护，供后台辅助线程入队与主线程排空
// - 其余字段绑定创建它的锁定 OS 线程；slots 与 rejections 由 TraceRoots 参与 GC 追踪
struct mz_context {
  JSContext* cx = nullptr;
  uintptr_t id = 0;
  // slots 为 1 起始句柄对应的根表（handle = index + 1），freeSlots 保存已回收的 0 起始下标
  std::deque<JS::Heap<JS::Value>> slots;
  std::vector<uint32_t> freeSlots;
  std::deque<Rejection> rejections;
  HostJobQueue* jobQueue = nullptr;
  uint32_t microtaskReporter = 0;
  uint32_t trustedRegistry = 0;
  uint32_t anchorGlobal = 0;
  uint32_t emptyArr = 0;
  // atomCache 以进程级只读 MemberSpec/CtorSpec 字符串地址为键缓存本上下文原子句柄
  std::unordered_map<const std::string*, uint32_t> atomCache;
  bool blockStrings = false;
  // draining 防止微任务排空期间（如回调或异常上报触发检查点）重入 RunMicrotasks
  bool draining = false;
  // listenerDepth 记录嵌套的 HostCallListener 层数，仅在最外层返回时执行微任务检查点
  uint32_t listenerDepth = 0;
  // scriptDispatchDepth 记录页面经 WebIDL 方法或 setter 同步进入宿主的 C++ 嵌套层数，由 RAII 维护不受中断泄漏
  uint32_t scriptDispatchDepth = 0;
  // resolving 防止标准类或惰性全局属性解析期间访问全局对象重入 WindowResolve
  bool resolving = false;
  // interrupt 由任意线程经中断接口置位，JSContext 线程在中断回调与微任务循环中轮询
  std::atomic<bool> interrupt{false};
  // activeVMID 记录当前在共享上下文中运行的 VM 编号，供跨线程定向中断核对
  std::atomic<uint64_t> activeVMID{0};
  std::string throwFile;
  uint32_t throwLine = 0;
  uint32_t throwColumn = 0;
  CapturedException exception;
  // dispatchMu 保护 dispatchables、dispatchableOwner 与 shuttingDown，协调后台线程（如 Wasm 异步编译）入队、归属 VM 查找与关闭排空
  struct PendingDispatchable {
    js::UniquePtr<JS::Dispatchable> task;
    uint64_t vmID;
  };
  std::mutex dispatchMu;
  std::deque<PendingDispatchable> dispatchables;
  std::unordered_map<JS::Dispatchable*, uint64_t> dispatchableOwner;
  std::atomic<bool> hasDispatchables{false};
  bool shuttingDown = false;
};

struct mz_call {
  JSContext* cx;
  JS::CallArgs* args;
  mz_context* mz;
};

static bool WindowResolve(JSContext* cx, JS::HandleObject object, JS::HandleId id, bool* resolved);
static bool WindowEnumerate(JSContext* cx, JS::HandleObject object, JS::MutableHandleIdVector properties, bool enumerableOnly);
static void WindowFinalize(JS::GCContext* gcx, JSObject* object);

// LazyKeyFilter 是 4096 位布隆过滤器（3 组 12 位 FNV-1a 探针），用于快速排除未登记的全局名或原型成员名
// 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序」
struct LazyKeyFilter {
  uint64_t bits[64] = {};

  static uint64_t hashChars(const unsigned char* data, size_t len) {
    uint64_t h = 14695981039346656037ULL;
    for (size_t index = 0; index < len; index++) {
      h = (h ^ data[index]) * 1099511628211ULL;
    }
    return h;
  }

  static uint64_t hashChars16(const char16_t* data, size_t len) {
    uint64_t h = 14695981039346656037ULL;
    for (size_t index = 0; index < len; index++) {
      h = (h ^ static_cast<uint64_t>(data[index])) * 1099511628211ULL;
    }
    return h;
  }

  void add(uint64_t h) {
    uint32_t b1 = static_cast<uint32_t>(h) & 4095U;
    uint32_t b2 = static_cast<uint32_t>(h >> 12) & 4095U;
    uint32_t b3 = static_cast<uint32_t>(h >> 24) & 4095U;
    bits[b1 >> 6] |= (1ULL << (b1 & 63U));
    bits[b2 >> 6] |= (1ULL << (b2 & 63U));
    bits[b3 >> 6] |= (1ULL << (b3 & 63U));
  }

  bool mightContain(uint64_t h) const {
    uint32_t b1 = static_cast<uint32_t>(h) & 4095U;
    uint32_t b2 = static_cast<uint32_t>(h >> 12) & 4095U;
    uint32_t b3 = static_cast<uint32_t>(h >> 24) & 4095U;
    return (bits[b1 >> 6] & (1ULL << (b1 & 63U))) &&
           (bits[b2 >> 6] & (1ULL << (b2 & 63U))) &&
           (bits[b3 >> 6] & (1ULL << (b3 & 63U)));
  }
};

// HashLinearString 计算线性 JSString 的 FNV-1a 哈希，不分配内存
static uint64_t HashLinearString(JSLinearString* linear) {
  JS::AutoCheckCannotGC nogc;
  size_t len = JS::GetLinearStringLength(linear);
  if (JS::LinearStringHasLatin1Chars(linear)) {
    const JS::Latin1Char* chars = JS::GetLatin1LinearStringChars(nogc, linear);
    return LazyKeyFilter::hashChars(chars, len);
  }
  const char16_t* chars = JS::GetTwoByteLinearStringChars(nogc, linear);
  return LazyKeyFilter::hashChars16(chars, len);
}

// WindowClassOps 按形状表惰性解析与枚举全局名称
static const JSClassOps WindowClassOps = {
    .newEnumerate = WindowEnumerate,
    .resolve = WindowResolve,
    .finalize = WindowFinalize,
    .trace = JS_GlobalObjectTraceHook,
};

// WindowClass 在 JSCLASS_GLOBAL_SLOT_COUNT 之后保留 7 个宿主槽：
// - +0：惰性解析回调；+1：枚举回调；+2：堆分配的 LazyKeyFilter*（所有权归 Window 对象）
// - +3：本 Realm 缓存的 performance 单例；+4：本 Realm 缓存的 document 单例；+5：Realm 起点 VM 时钟（ms）
// - +6：快路径状态位掩码（WindowFastFlags，Int32Value）
// JSCLASS_FOREGROUND_FINALIZE 确保槽 +2 在主线程析构；依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 惰性全局名称」
static const JSClass WindowClass = {"Window", JSCLASS_GLOBAL_FLAGS_WITH_SLOTS(7) | JSCLASS_FOREGROUND_FINALIZE, &WindowClassOps};

// ClearWindowCacheSlots 仅清空 Window 单例、起点时钟与快路径状态缓存槽，保留惰性解析回调与名称过滤器随窗口对象由 GC 回收
static void ClearWindowCacheSlots(JSObject* object) {
  JS::SetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT + 3, JS::UndefinedValue());
  JS::SetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT + 4, JS::UndefinedValue());
  JS::SetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT + 5, JS::UndefinedValue());
  JS::SetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT + 6, JS::UndefinedValue());
}

// ClearWindowSlots 清空 Window 全部宿主槽并提前释放槽 +2 的 LazyKeyFilter，用于整 VM 关闭时立即断开引用
static void ClearWindowSlots(JSObject* object) {
  JS::SetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT, JS::UndefinedValue());
  JS::SetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT + 1, JS::UndefinedValue());
  JS::Value slot = JS::GetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT + 2);
  if (!slot.isUndefined()) {
    delete static_cast<LazyKeyFilter*>(slot.toPrivate());
    JS::SetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT + 2, JS::UndefinedValue());
  }
  ClearWindowCacheSlots(object);
}

static void WindowFinalize(JS::GCContext* gcx, JSObject* object) {
  JS::Value slot = JS::GetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT + 2);
  if (!slot.isUndefined()) {
    delete static_cast<LazyKeyFilter*>(slot.toPrivate());
    JS::SetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT + 2, JS::UndefinedValue());
  }
}

// Keep 将值写入根表并返回 1 起始句柄，优先复用 freeSlots
static uint32_t Keep(mz_context* mz, const JS::Value& value) {
  if (!mz->freeSlots.empty()) {
    uint32_t index = mz->freeSlots.back();
    mz->freeSlots.pop_back();
    mz->slots[index] = value;
    return index + 1;
  }
  mz->slots.emplace_back(value);
  return uint32_t(mz->slots.size());
}

// Slot 返回句柄对应的值，0 为 undefined
static JS::Value Slot(mz_context* mz, uint32_t handle) {
  if (handle == 0 || handle > mz->slots.size()) {
    return JS::UndefinedValue();
  }
  return mz->slots[handle - 1].get();
}

// TraceRoots 追踪根表与拒绝记录中的值
static void TraceRoots(JSTracer* trc, void* data) {
  auto* mz = static_cast<mz_context*>(data);
  for (auto& slot : mz->slots) {
    JS::TraceEdge(trc, &slot, "mozjs slot");
  }
  for (auto& rejection : mz->rejections) {
    JS::TraceEdge(trc, &rejection.promise, "mozjs rejection");
  }
}

static char* CopyString(const char* data, size_t len) {
  char* copy = static_cast<char*>(malloc(len + 1));
  if (len) {
    memcpy(copy, data, len);
  }
  copy[len] = 0;
  return copy;
}

static bool EncodeUTF8(JSContext* cx, JS::HandleString str, std::string* out) {
  JS::UniqueChars chars = JS_EncodeStringToUTF8(cx, str);
  if (!chars) {
    return false;
  }
  out->assign(chars.get());
  return true;
}

// ToJS 将跨边界值转为当前 Realm 的 JS 值，句柄值自动执行跨 compartment 包装
static bool ToJS(mz_context* mz, JSContext* cx, const mz_value& value, JS::MutableHandleValue out) {
  switch (value.kind) {
    case MZ_NULL:
      out.setNull();
      return true;
    case MZ_BOOL:
      out.setBoolean(value.boolean);
      return true;
    case MZ_NUMBER:
      out.setNumber(value.number);
      return true;
    case MZ_STRING: {
      JSString* str = JS_NewStringCopyUTF8N(cx, JS::UTF8Chars(value.str, value.len));
      if (!str) {
        return false;
      }
      out.setString(str);
      return true;
    }
    case MZ_HANDLE:
      out.set(Slot(mz, value.handle));
      return JS_WrapValue(cx, out);
    default:
      out.setUndefined();
      return true;
  }
}

// FromJS 将 JS 值转为跨边界值
// 字符串以 malloc 复制为 UTF-8（须经 mz_free 释放），非原始值写入根表（须经 mz_release 释放）
static bool FromJS(mz_context* mz, JSContext* cx, JS::HandleValue value, mz_value* out) {
  memset(out, 0, sizeof(*out));
  if (value.isUndefined()) {
    out->kind = MZ_UNDEFINED;
  } else if (value.isNull()) {
    out->kind = MZ_NULL;
  } else if (value.isBoolean()) {
    out->kind = MZ_BOOL;
    out->boolean = value.toBoolean();
  } else if (value.isNumber()) {
    out->kind = MZ_NUMBER;
    out->number = value.toNumber();
  } else if (value.isString()) {
    JSLinearString* linear = JS_EnsureLinearString(cx, value.toString());
    if (!linear) {
      return false;
    }
    out->kind = MZ_STRING;
    out->len = JS::GetDeflatedUTF8StringLength(linear);
    out->str = static_cast<char*>(malloc(out->len + 1));
    JS::DeflateStringToUTF8Buffer(linear, mozilla::Span(out->str, out->len));
    out->str[out->len] = 0;
  } else {
    out->kind = MZ_HANDLE;
    out->handle = Keep(mz, value);
  }
  return true;
}

// WindowResolve 将首次访问的全局名称交给所属 Realm 的宿主解析，未挂钩子时回退标准类解析
// 经 mz->resolving 防止重入，并先以槽 +2 的布隆过滤器排除未登记名称
// 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 惰性全局名称」
static bool WindowResolve(JSContext* cx, JS::HandleObject object, JS::HandleId id, bool* resolved) {
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  *resolved = false;
  if (mz->resolving) {
    return true;
  }
  JS::RootedValue callback(cx, JS::GetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT));
  if (callback.isUndefined()) {
    mz->resolving = true;
    bool ok = JS_ResolveStandardClass(cx, object, id, resolved);
    mz->resolving = false;
    return ok;
  }
  if (!id.isString()) {
    return true;
  }
  JS::Value filterSlot = JS::GetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT + 2);
  if (!filterSlot.isUndefined()) {
    auto* filter = static_cast<LazyKeyFilter*>(filterSlot.toPrivate());
    if (filter && !filter->mightContain(HashLinearString(id.toLinearString()))) {
      return true;
    }
  }
  JS::RootedValue argument(cx);
  if (!JS_IdToValue(cx, id, &argument)) {
    return false;
  }
  mz->resolving = true;
  JS::RootedValue result(cx);
  bool ok = JS::Call(cx, JS::UndefinedHandleValue, callback, JS::HandleValueArray(argument), &result);
  mz->resolving = false;
  *resolved = ok && result.toBoolean();
  return ok;
}

// WindowEnumerate 按宿主枚举回调列出尚未解析的名称，再由引擎追加已定义属性
// 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 全局枚举顺序」
static bool WindowEnumerate(JSContext* cx, JS::HandleObject object, JS::MutableHandleIdVector properties, bool enumerableOnly) {
  JS::RootedValue callback(cx, JS::GetReservedSlot(object, JSCLASS_GLOBAL_SLOT_COUNT + 1));
  if (callback.isUndefined()) {
    return JS_NewEnumerateStandardClasses(cx, object, properties, enumerableOnly);
  }
  JS::RootedValue argument(cx, JS::BooleanValue(enumerableOnly));
  JS::RootedValue result(cx);
  if (!JS::Call(cx, JS::UndefinedHandleValue, callback, JS::HandleValueArray(argument), &result)) {
    return false;
  }
  JS::RootedObject names(cx, &result.toObject());
  uint32_t count;
  if (!JS::GetArrayLength(cx, names, &count)) {
    return false;
  }
  JS::RootedValue name(cx);
  JS::RootedId id(cx);
  for (uint32_t index = 0; index < count; index++) {
    if (!JS_GetElement(cx, names, index, &name) || !JS_ValueToId(cx, name, &id) || !properties.append(id)) {
      return false;
    }
  }
  return true;
}

// HostLazyGlobals 挂起目标全局对象的惰性属性并安装 Window 钩子
// 参数：(resolveCb, enumCb, deleteNames, lazyNames[, targetGlobal])，省略 targetGlobal 时取当前全局对象
// 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 惰性全局名称」
static bool HostLazyGlobals(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JSObject* rawTarget = (args.length() >= 5 && args[4].isObject()) ? js::CheckedUnwrapStatic(&args[4].toObject())
                                                                   : JS::CurrentGlobalOrNull(cx);
  if (!rawTarget) {
    return false;
  }
  JS::RootedObject global(cx, rawTarget);
  // 在调用方 Realm 读取待删除键名与布隆过滤器列表，再切入目标 Realm 应用（支持跨 compartment/Zone）
  std::vector<std::string> delNames;
  {
    JS::RootedObject names(cx, &args[2].toObject());
    uint32_t count = 0;
    if (!JS::GetArrayLength(cx, names, &count)) {
      return false;
    }
    delNames.reserve(count);
    JS::RootedValue name(cx);
    for (uint32_t index = 0; index < count; index++) {
      if (!JS_GetElement(cx, names, index, &name)) {
        return false;
      }
      if (name.isString()) {
        JSLinearString* lin = JS_EnsureLinearString(cx, name.toString());
        if (!lin) {
          return false;
        }
        std::string utf8;
        size_t len = JS::GetDeflatedUTF8StringLength(lin);
        utf8.resize(len);
        if (len > 0) {
          JS::DeflateStringToUTF8Buffer(lin, mozilla::Span(utf8.data(), len));
        }
        delNames.push_back(std::move(utf8));
      }
    }
  }
  LazyKeyFilter* newFilter = nullptr;
  if (args.length() >= 4 && args[3].isObject()) {
    JS::RootedObject lazyNames(cx, &args[3].toObject());
    uint32_t lazyCount = 0;
    if (!JS::GetArrayLength(cx, lazyNames, &lazyCount)) {
      return false;
    }
    newFilter = new LazyKeyFilter();
    JS::RootedValue item(cx);
    for (uint32_t index = 0; index < lazyCount; index++) {
      if (!JS_GetElement(cx, lazyNames, index, &item)) {
        delete newFilter;
        return false;
      }
      if (item.isString()) {
        JSLinearString* linear = JS_EnsureLinearString(cx, item.toString());
        if (!linear) {
          delete newFilter;
          return false;
        }
        newFilter->add(HashLinearString(linear));
      }
    }
  }
  {
    JSAutoRealm ar(cx, global);
    JS::RootedId id(cx);
    for (const std::string& utf8 : delNames) {
      JSString* str = JS_NewStringCopyUTF8N(cx, JS::UTF8Chars(utf8.data(), utf8.size()));
      if (!str || !JS_StringToId(cx, JS::RootedString(cx, str), &id) ||
          !mozjs_delete_global_property(cx, global, id)) {
        delete newFilter;
        return false;
      }
    }
    JS::RootedValue resolveCb(cx, args[0]);
    JS::RootedValue enumCb(cx, args[1]);
    if (!JS_WrapValue(cx, &resolveCb) || !JS_WrapValue(cx, &enumCb)) {
      delete newFilter;
      return false;
    }
    JS::SetReservedSlot(global, JSCLASS_GLOBAL_SLOT_COUNT, resolveCb);
    JS::SetReservedSlot(global, JSCLASS_GLOBAL_SLOT_COUNT + 1, enumCb);
    JS::Value oldFilter = JS::GetReservedSlot(global, JSCLASS_GLOBAL_SLOT_COUNT + 2);
    if (!oldFilter.isUndefined()) {
      delete static_cast<LazyKeyFilter*>(oldFilter.toPrivate());
      JS::SetReservedSlot(global, JSCLASS_GLOBAL_SLOT_COUNT + 2, JS::UndefinedValue());
    }
    if (newFilter) {
      JS::SetReservedSlot(global, JSCLASS_GLOBAL_SLOT_COUNT + 2, JS::PrivateValue(newFilter));
    }
  }
  args.rval().setUndefined();
  return true;
}

// HostHasOwn 检查 targetGlobal 上是否已存在自有属性 id，不触发 WindowResolve 或标准类物化
static bool HostHasOwn(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  if (args.length() < 2 || !args[0].isObject()) {
    args.rval().setBoolean(false);
    return true;
  }
  JSObject* unwrapped = js::CheckedUnwrapStatic(&args[0].toObject());
  if (!unwrapped) {
    args.rval().setBoolean(false);
    return true;
  }
  JS::RootedObject targetGlobal(cx, unwrapped);
  JS::RootedValue keyVal(cx, args[1]);
  bool found = false;
  {
    JSAutoRealm ar(cx, targetGlobal);
    if (!JS_WrapValue(cx, &keyVal)) {
      return false;
    }
    JS::RootedId id(cx);
    if (!JS_ValueToId(cx, keyVal, &id)) {
      return false;
    }
    if (!JS_AlreadyHasOwnPropertyById(cx, targetGlobal, id, &found)) {
      return false;
    }
  }
  args.rval().setBoolean(found);
  return true;
}

// HostResolveStandard 在 targetGlobal 上按需物化单个标准类，期间置位 resolving 防止重入 WindowResolve
static bool HostResolveStandard(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  if (args.length() < 2 || !args[0].isObject()) {
    args.rval().setBoolean(false);
    return true;
  }
  JSObject* unwrapped = js::CheckedUnwrapStatic(&args[0].toObject());
  if (!unwrapped) {
    args.rval().setBoolean(false);
    return true;
  }
  JS::RootedObject targetGlobal(cx, unwrapped);
  JS::RootedValue keyVal(cx, args[1]);
  bool resolved = false;
  {
    JSAutoRealm ar(cx, targetGlobal);
    if (!JS_WrapValue(cx, &keyVal)) {
      return false;
    }
    JS::RootedId id(cx);
    if (!JS_ValueToId(cx, keyVal, &id)) {
      return false;
    }
    auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
    bool prev = mz->resolving;
    mz->resolving = true;
    bool ok = JS_ResolveStandardClass(cx, targetGlobal, id, &resolved);
    mz->resolving = prev;
    if (!ok) {
      return false;
    }
  }
  args.rval().setBoolean(resolved);
  return true;
}

// HostStdClassNames 返回 SpiderMonkey 全部标准类名称列表（含已解析类），不触发任何标准类物化
static bool HostStdClassNames(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JSObject* unwrapped = js::CheckedUnwrapStatic(&args[0].toObject());
  if (!unwrapped) {
    return false;
  }
  JS::RootedObject targetGlobal(cx, unwrapped);
  std::vector<std::string> names;
  {
    JSAutoRealm ar(cx, targetGlobal);
    JS::RootedIdVector ids(cx);
    if (!JS_NewEnumerateStandardClassesIncludingResolved(cx, targetGlobal, &ids, false)) {
      return false;
    }
    names.reserve(ids.length());
    for (size_t i = 0; i < ids.length(); i++) {
      if (ids[i].isString()) {
        JSLinearString* lin = ids[i].toLinearString();
        size_t len = JS::GetDeflatedUTF8StringLength(lin);
        std::string s(len, '\0');
        if (len > 0) {
          JS::DeflateStringToUTF8Buffer(lin, mozilla::Span(s.data(), len));
        }
        names.push_back(std::move(s));
      }
    }
  }
  JS::RootedObject arr(cx, JS::NewArrayObject(cx, names.size()));
  if (!arr) {
    return false;
  }
  JS::RootedValue val(cx);
  for (size_t i = 0; i < names.size(); i++) {
    JSString* s = JS_NewStringCopyUTF8N(cx, JS::UTF8Chars(names[i].data(), names[i].size()));
    if (!s) {
      return false;
    }
    val.setString(s);
    if (!JS_DefineElement(cx, arr, uint32_t(i), val, JSPROP_ENUMERATE)) {
      return false;
    }
  }
  args.rval().setObject(*arr);
  return true;
}

// HostArrayProtoValues 在 targetGlobal 所属 Realm 读取 Array.prototype.values 并包装返回
static bool HostArrayProtoValues(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  if (args.length() < 1 || !args[0].isObject()) {
    args.rval().setUndefined();
    return true;
  }
  JSObject* unwrapped = js::CheckedUnwrapStatic(&args[0].toObject());
  if (!unwrapped) {
    args.rval().setUndefined();
    return true;
  }
  JS::RootedObject targetGlobal(cx, unwrapped);
  JS::RootedValue val(cx);
  {
    JSAutoRealm ar(cx, targetGlobal);
    JS::RootedObject arrProto(cx, JS::GetRealmArrayPrototype(cx));
    if (!arrProto || !JS_GetProperty(cx, arrProto, "values", &val)) {
      return false;
    }
  }
  if (!JS_WrapValue(cx, &val)) {
    return false;
  }
  args.rval().set(val);
  return true;
}

// HostSetNonLive 标记已从 DOM 移除的 iframe 全局对象所属 Realm 为非活跃并仅清理缓存槽，保留惰性全局解析与枚举随窗口由 GC 回收
static bool HostSetNonLive(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  if (args.length() >= 1 && args[0].isObject()) {
    JSObject* obj = js::CheckedUnwrapStatic(&args[0].toObject());
    if (obj && JS::GetClass(obj) == &WindowClass) {
      ClearWindowCacheSlots(obj);
      if (JS::Realm* realm = JS::GetObjectRealmOrNull(obj)) {
        JS::SetRealmNonLive(realm);
      }
    }
  }
  args.rval().setUndefined();
  return true;
}

// HostSetRealmClock 在目标 Window 槽 +5 记录该 Realm 的起点 VM 时钟，供 Performance.now 零跨 Realm 快路径使用
static bool HostSetRealmClock(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  if (args.length() >= 2 && args[0].isObject() && args[1].isNumber()) {
    JSObject* obj = js::CheckedUnwrapStatic(&args[0].toObject());
    if (obj && JS::GetClass(obj) == &WindowClass) {
      JS::SetReservedSlot(obj, JSCLASS_GLOBAL_SLOT_COUNT + 5, JS::DoubleValue(args[1].toNumber()));
    }
  }
  args.rval().setUndefined();
  return true;
}

// --- WebIDL 惰性原型与 C++ JSNative 跳板 ---

// WebIDLValKind 表示常量原型成员的预解码值类型，WEBIDL_VAL_JS 表示回退至 JS 侧 dispatchDecode 解码
enum WebIDLValKind : uint8_t {
  WEBIDL_VAL_UNDEF = 0,
  WEBIDL_VAL_NULL = 1,
  WEBIDL_VAL_BOOL = 2,
  WEBIDL_VAL_NUM = 3,
  WEBIDL_VAL_STR = 4,
  WEBIDL_VAL_JS = 5,
};

// FastMemberKind 标识可在 C++ 跳板入口直接完成的无副作用高频成员，接收者或状态不匹配时回退至宿主 JS 派发
enum FastMemberKind : uint8_t {
  FAST_NONE = 0,
  FAST_WINDOW_WINDOW = 1,
  FAST_WINDOW_SELF = 2,
  FAST_WINDOW_PERFORMANCE = 3,
  FAST_WINDOW_DOCUMENT = 4,
  FAST_DOCUMENT_HIDDEN = 5,
  FAST_PERFORMANCE_NOW = 6,
};

// WindowFastFlags 记录 Window 槽 +6 的快路径校验与失效位：
// 首读经完整路径校验（防止 Profile 覆盖误入快路径）；带 setter 的 self/performance 被赋值后永久置脏位并停止缓存回填
// 约束：FAST_FLAG_DOC_HIDDEN_SET/TRUE 缓存首次读到的值，改变文档可见性的宿主代码须清除这两位
enum WindowFastFlags : int32_t {
  FAST_FLAG_SELF_DIRTY = 1 << 0,
  FAST_FLAG_PERF_DIRTY = 1 << 1,
  FAST_FLAG_WINDOW_VERIFIED = 1 << 2,
  FAST_FLAG_WINDOW_DIRTY = 1 << 3,
  FAST_FLAG_SELF_VERIFIED = 1 << 4,
  FAST_FLAG_DOC_DIRTY = 1 << 5,
  FAST_FLAG_DOC_HIDDEN_SET = 1 << 6,
  FAST_FLAG_DOC_HIDDEN_TRUE = 1 << 7,
  FAST_FLAG_PERF_VERIFIED = 1 << 8,
};

static inline int32_t GetWindowFastFlags(JSObject* win) {
  JS::Value v = JS::GetReservedSlot(win, JSCLASS_GLOBAL_SLOT_COUNT + 6);
  return v.isInt32() ? v.toInt32() : 0;
}

static inline void SetWindowFastFlag(JSObject* win, int32_t bit) {
  int32_t flags = GetWindowFastFlags(win) | bit;
  JS::SetReservedSlot(win, JSCLASS_GLOBAL_SLOT_COUNT + 6, JS::Int32Value(flags));
}

static uint8_t ClassifyFastMember(const std::string& iface, const std::string& name, uint8_t kind, bool isStatic) {
  if (isStatic) {
    return FAST_NONE;
  }
  if (kind == 'a') {
    if (iface == "Window") {
      if (name == "window") {
        return FAST_WINDOW_WINDOW;
      }
      if (name == "self") {
        return FAST_WINDOW_SELF;
      }
      if (name == "performance") {
        return FAST_WINDOW_PERFORMANCE;
      }
      if (name == "document") {
        return FAST_WINDOW_DOCUMENT;
      }
    } else if (iface == "Document" && name == "hidden") {
      return FAST_DOCUMENT_HIDDEN;
    }
  } else if (kind == 'm' && iface == "Performance" && name == "now") {
    return FAST_PERFORMANCE_NOW;
  }
  return FAST_NONE;
}

struct ScopedDepth {
  uint32_t* depth;
  ScopedDepth(uint32_t* d, bool active) : depth(active ? d : nullptr) {
    if (depth) {
      (*depth)++;
    }
  }
  ~ScopedDepth() {
    if (depth) {
      (*depth)--;
    }
  }
};

// MemberSpec 是进程内只读共享的单条 WebIDL 成员元信息，注册后不可变且生命周期持续至进程退出
// kind 取值：'a' 访问器、'm' 方法、'v' 数据值、'i' 构造器引用；attrs 为 JSPROP_* 位掩码
struct MemberSpec {
  std::string iface;
  std::string name;
  std::string fnName;
  std::string setterName;
  std::string sourceName;
  std::string valStr;
  double valNum = 0;
  uint8_t kind = 0;  // 'a', 'm', 'v', 'i'
  uint8_t attrs = 0;
  uint8_t getterLen = 0;
  uint8_t setterLen = 1;
  uint8_t methodLen = 0;
  uint8_t requiredArity = 0;
  uint8_t valKind = WEBIDL_VAL_UNDEF;
  uint8_t fastKind = FAST_NONE;
  bool valBool = false;
  bool hasGetter = false;
  bool hasSetter = false;
  bool isPromise = false;
  bool isOverloaded = false;
  bool isStatic = false;
};

// ProtoSpec 是进程内只读共享的接口原型成员表，注册后不可变且生命周期持续至进程退出
struct ProtoSpec {
  std::string iface;
  std::vector<MemberSpec> members;
  std::unordered_map<std::string, uint32_t> byName;
  LazyKeyFilter filter;
};

// CtorSpec 是进程内只读共享的 WebIDL 构造器元信息，注册后不可变且生命周期持续至进程退出
struct CtorSpec {
  std::string name;
  std::string callBehavior;
  std::string constructBehavior;
};

// LazyProtoData 挂在 LazyProtoClass 槽 0，归该原型对象所有并由 LazyProtoFinalize 释放
// spec 指向进程级只读 ProtoSpec；deleted 按需分配，记录已被 delete 的成员下标以防再次物化
struct LazyProtoData {
  const ProtoSpec* spec = nullptr;
  std::unordered_set<uint32_t>* deleted = nullptr;
};

// gWebIDLMutex 保护以下三个进程级只读元信息表；表项一经写入不再修改或移除，取出指针后可无锁读取
static std::mutex gWebIDLMutex;
static std::unordered_map<std::string, std::unique_ptr<ProtoSpec>> gProtoSpecs;
static std::unordered_map<std::string, std::unique_ptr<MemberSpec>> gStandaloneMembers;
static std::unordered_map<std::string, std::unique_ptr<CtorSpec>> gCtorSpecs;

static const ProtoSpec* FindProtoSpec(const std::string& iface) {
  std::lock_guard<std::mutex> lock(gWebIDLMutex);
  auto it = gProtoSpecs.find(iface);
  return it == gProtoSpecs.end() ? nullptr : it->second.get();
}

static const MemberSpec* InternMemberSpec(const std::string& key, MemberSpec&& spec) {
  std::lock_guard<std::mutex> lock(gWebIDLMutex);
  auto it = gStandaloneMembers.find(key);
  if (it != gStandaloneMembers.end()) {
    return it->second.get();
  }
  auto owned = std::make_unique<MemberSpec>(std::move(spec));
  const MemberSpec* ptr = owned.get();
  gStandaloneMembers.emplace(key, std::move(owned));
  return ptr;
}

static const CtorSpec* InternCtorSpec(const std::string& name, const std::string& callBeh,
                                      const std::string& constructBeh) {
  std::string key = name + "|" + callBeh + "|" + constructBeh;
  std::lock_guard<std::mutex> lock(gWebIDLMutex);
  auto it = gCtorSpecs.find(key);
  if (it != gCtorSpecs.end()) {
    return it->second.get();
  }
  auto owned = std::make_unique<CtorSpec>(CtorSpec{name, callBeh, constructBeh});
  const CtorSpec* ptr = owned.get();
  gCtorSpecs.emplace(key, std::move(owned));
  return ptr;
}

static bool LinearToStdString(JSContext* cx, JSLinearString* linear, std::string* out) {
  size_t len = JS::GetDeflatedUTF8StringLength(linear);
  out->resize(len);
  if (len > 0) {
    JS::DeflateStringToUTF8Buffer(linear, mozilla::Span(out->data(), len));
  }
  return true;
}

static JSString* AtomString(JSContext* cx, const std::string& s) {
  return JS_AtomizeStringN(cx, s.data(), s.size());
}

static bool ThrowNamed(JSContext* cx, const char* type, const char* message, const char* name);
static bool ReadStringProp(JSContext* cx, JS::HandleObject obj, const char* prop, std::string* out);

static JS::Realm* AnchorRealm(mz_context* mz) {
  if (!mz || !mz->anchorGlobal) {
    return nullptr;
  }
  JS::Value v = Slot(mz, mz->anchorGlobal);
  if (!v.isObject()) {
    return nullptr;
  }
  return JS::GetObjectRealmOrNull(&v.toObject());
}

static bool IsFromAnchorRealm(JS::Realm* anchor, JS::HandleValue v) {
  if (!anchor || !v.isObject()) {
    return false;
  }
  JSObject* raw = js::UncheckedUnwrap(&v.toObject());
  return raw && JS::GetObjectRealmOrNull(raw) == anchor;
}

static bool SetAtomArg(JSContext* cx, JS::MutableHandleValue slot, const std::string& text) {
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  if (mz) {
    auto it = mz->atomCache.find(&text);
    if (it != mz->atomCache.end()) {
      slot.set(Slot(mz, it->second));
      return true;
    }
  }
  JSString* s = AtomString(cx, text);
  if (!s) {
    return false;
  }
  slot.setString(s);
  if (mz) {
    mz->atomCache.emplace(&text, Keep(mz, slot));
  }
  return true;
}

// EmptyArgsArray 在当前（锚点）Realm 复用只读冻结空数组，供无参 WebIDL 跳板共用
static JSObject* EmptyArgsArray(JSContext* cx) {
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  if (mz && mz->emptyArr != 0) {
    return &Slot(mz, mz->emptyArr).toObject();
  }
  JS::RootedObject arr(cx, JS::NewArrayObject(cx, 0));
  if (!arr || !JS_FreezeObject(cx, arr)) {
    return nullptr;
  }
  if (mz) {
    mz->emptyArr = Keep(mz, JS::ObjectValue(*arr));
  }
  return arr;
}

static bool ArgToStdString(JSContext* cx, JS::HandleValue v, std::string* out) {
  if (!v.isString()) {
    return false;
  }
  JSLinearString* lin = JS_EnsureLinearString(cx, v.toString());
  return lin && LinearToStdString(cx, lin, out);
}

// FinalizeTrampoline 完成跨 Realm 跳板的返回与异常收尾：正常返回时将 rval 包装到调用方 Realm
// 异常来自共享锚点 Realm 且调用方非锚点时，按 name/message 在调用方 Realm 重建异常以隔离锚点原型
// 其余异常保留原异常栈（跨 compartment 时包装）
static bool FinalizeTrampoline(JSContext* cx, JS::HandleObject callee, JS::MutableHandleValue rval, bool ok) {
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  JS::Realm* anchor = AnchorRealm(mz);
  JS::Realm* targetRealm = JS::GetObjectRealmOrNull(callee);
  if (ok) {
    return JS_WrapValue(cx, rval);
  }
  if (!JS_IsExceptionPending(cx)) {
    return false;
  }
  JS::ExceptionStack exnStack(cx);
  if (!JS::StealPendingExceptionStack(cx, &exnStack)) {
    return false;
  }
  JS::RootedValue exnVal(cx, exnStack.exception());
  if (anchor && targetRealm != anchor && IsFromAnchorRealm(anchor, exnVal)) {
    JSObject* raw = js::UncheckedUnwrap(&exnVal.toObject());
    std::string errName = "Error";
    std::string errMsg;
    {
      JSAutoRealm arSrc(cx, raw);
      JS::RootedObject rawObj(cx, raw);
      ReadStringProp(cx, rawObj, "name", &errName);
      ReadStringProp(cx, rawObj, "message", &errMsg);
      JS_ClearPendingException(cx);
    }
    if (errName.empty()) {
      errName = "Error";
    }
    const char* ctorType = "Error";
    if (errName == "TypeError" || errName == "RangeError" || errName == "ReferenceError" ||
        errName == "SyntaxError" || errName == "URIError" || errName == "EvalError" ||
        errName == "InternalError") {
      ctorType = errName.c_str();
    }
    ThrowNamed(cx, ctorType, errMsg.c_str(), nullptr);
    if (strcmp(ctorType, errName.c_str()) != 0 && JS_IsExceptionPending(cx)) {
      JS::RootedValue newExn(cx);
      if (JS_GetPendingException(cx, &newExn) && newExn.isObject()) {
        JS_ClearPendingException(cx);
        JS::RootedObject newObj(cx, &newExn.toObject());
        JSString* ns = JS_NewStringCopyUTF8N(cx, JS::UTF8Chars(errName.data(), errName.size()));
        if (ns) {
          JS::RootedValue nv(cx, JS::StringValue(ns));
          JS_SetProperty(cx, newObj, "name", nv);
        }
        JS_SetPendingException(cx, newExn);
      }
    }
    return false;
  }
  if (!exnVal.isObject() || JS::GetCompartment(&exnVal.toObject()) == JS::GetCompartment(callee)) {
    JS::SetPendingExceptionStack(cx, exnStack);
  } else {
    if (!JS_WrapValue(cx, &exnVal)) {
      return false;
    }
    JS_SetPendingException(cx, exnVal);
  }
  return false;
}

// WebIDL*Trampoline 系列将 C++ 原生函数调用转交宿主 JS 派发回调（槽 0 为只读 Spec 指针，槽 1 为派发函数）
// 派发前切入回调所在 Realm 并包装参数，返回前经 FinalizeTrampoline 包装返回值与异常
static bool WebIDLGetterTrampoline(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JS::RootedObject callee(cx, &args.callee());
  auto* spec = static_cast<const MemberSpec*>(js::GetFunctionNativeReserved(callee, 0).toPrivate());
  if (spec->fastKind != FAST_NONE) {
    JSObject* curGlobal = JS::CurrentGlobalOrNull(cx);
    if (curGlobal && JS::GetClass(curGlobal) == &WindowClass) {
      int32_t flags = GetWindowFastFlags(curGlobal);
      bool isOwnWindow = args.thisv().isNullOrUndefined() ||
                         (args.thisv().isObject() && &args.thisv().toObject() == curGlobal);
      if (spec->fastKind == FAST_WINDOW_WINDOW && isOwnWindow) {
        if ((flags & (FAST_FLAG_WINDOW_VERIFIED | FAST_FLAG_WINDOW_DIRTY)) == FAST_FLAG_WINDOW_VERIFIED) {
          args.rval().setObject(*curGlobal);
          return true;
        }
      } else if (spec->fastKind == FAST_WINDOW_SELF && isOwnWindow) {
        if ((flags & (FAST_FLAG_SELF_VERIFIED | FAST_FLAG_SELF_DIRTY)) == FAST_FLAG_SELF_VERIFIED) {
          args.rval().setObject(*curGlobal);
          return true;
        }
      } else if (spec->fastKind == FAST_WINDOW_PERFORMANCE && isOwnWindow) {
        if (!(flags & FAST_FLAG_PERF_DIRTY)) {
          JS::Value cached = JS::GetReservedSlot(curGlobal, JSCLASS_GLOBAL_SLOT_COUNT + 3);
          if (cached.isObject()) {
            args.rval().set(cached);
            return true;
          }
        }
      } else if (spec->fastKind == FAST_WINDOW_DOCUMENT && isOwnWindow) {
        if (!(flags & FAST_FLAG_DOC_DIRTY)) {
          JS::Value cached = JS::GetReservedSlot(curGlobal, JSCLASS_GLOBAL_SLOT_COUNT + 4);
          if (cached.isObject()) {
            args.rval().set(cached);
            return true;
          }
        }
      } else if (spec->fastKind == FAST_DOCUMENT_HIDDEN && args.thisv().isObject() &&
                 (flags & FAST_FLAG_DOC_HIDDEN_SET)) {
        JS::Value cachedDoc = JS::GetReservedSlot(curGlobal, JSCLASS_GLOBAL_SLOT_COUNT + 4);
        if (cachedDoc.isObject() && &args.thisv().toObject() == &cachedDoc.toObject()) {
          args.rval().setBoolean((flags & FAST_FLAG_DOC_HIDDEN_TRUE) != 0);
          return true;
        }
      }
    }
  }
  JS::RootedValue fn(cx, js::GetFunctionNativeReserved(callee, 1));
  JSObject* fnRaw = js::CheckedUnwrapStatic(&fn.toObject());
  if (!fnRaw) {
    return false;
  }
  bool ok = false;
  {
    JSAutoRealm ar(cx, fnRaw);
    JS::RootedValue fnVal(cx, JS::ObjectValue(*fnRaw));
    JS::RootedValueArray<5> argv(cx);
    argv[0].set(args.thisv());
    argv[4].setBoolean(spec->isPromise);
    if (JS_WrapValue(cx, argv[0]) && SetAtomArg(cx, argv[1], spec->iface) && SetAtomArg(cx, argv[2], spec->name) &&
        SetAtomArg(cx, argv[3], spec->fnName)) {
      ok = JS::Call(cx, JS::UndefinedHandleValue, fnVal, argv, args.rval());
    }
  }
  if (!FinalizeTrampoline(cx, callee, args.rval(), ok)) {
    return false;
  }
  if (spec->fastKind != FAST_NONE) {
    JSObject* curGlobal = JS::CurrentGlobalOrNull(cx);
    if (curGlobal && JS::GetClass(curGlobal) == &WindowClass) {
      int32_t flags = GetWindowFastFlags(curGlobal);
      bool isOwnWindow = args.thisv().isNullOrUndefined() ||
                         (args.thisv().isObject() && &args.thisv().toObject() == curGlobal);
      if (spec->fastKind == FAST_WINDOW_WINDOW && isOwnWindow && !(flags & FAST_FLAG_WINDOW_DIRTY)) {
        if (args.rval().isObject() && &args.rval().toObject() == curGlobal) {
          SetWindowFastFlag(curGlobal, FAST_FLAG_WINDOW_VERIFIED);
        } else {
          SetWindowFastFlag(curGlobal, FAST_FLAG_WINDOW_DIRTY);
        }
      } else if (spec->fastKind == FAST_WINDOW_SELF && isOwnWindow && !(flags & FAST_FLAG_SELF_DIRTY)) {
        if (args.rval().isObject() && &args.rval().toObject() == curGlobal) {
          SetWindowFastFlag(curGlobal, FAST_FLAG_SELF_VERIFIED);
        } else {
          SetWindowFastFlag(curGlobal, FAST_FLAG_SELF_DIRTY);
        }
      } else if (spec->fastKind == FAST_WINDOW_PERFORMANCE && isOwnWindow && !(flags & FAST_FLAG_PERF_DIRTY)) {
        if (args.rval().isObject() &&
            JS::GetObjectRealmOrNull(&args.rval().toObject()) == JS::GetObjectRealmOrNull(curGlobal)) {
          JS::SetReservedSlot(curGlobal, JSCLASS_GLOBAL_SLOT_COUNT + 3, args.rval());
        } else {
          SetWindowFastFlag(curGlobal, FAST_FLAG_PERF_DIRTY);
        }
      } else if (spec->fastKind == FAST_WINDOW_DOCUMENT && isOwnWindow && !(flags & FAST_FLAG_DOC_DIRTY)) {
        if (args.rval().isObject() &&
            JS::GetObjectRealmOrNull(&args.rval().toObject()) == JS::GetObjectRealmOrNull(curGlobal)) {
          JS::SetReservedSlot(curGlobal, JSCLASS_GLOBAL_SLOT_COUNT + 4, args.rval());
        } else {
          SetWindowFastFlag(curGlobal, FAST_FLAG_DOC_DIRTY);
        }
      } else if (spec->fastKind == FAST_DOCUMENT_HIDDEN && args.thisv().isObject() && args.rval().isBoolean()) {
        JS::Value cachedDoc = JS::GetReservedSlot(curGlobal, JSCLASS_GLOBAL_SLOT_COUNT + 4);
        if (cachedDoc.isObject() && &args.thisv().toObject() == &cachedDoc.toObject()) {
          SetWindowFastFlag(curGlobal,
                            FAST_FLAG_DOC_HIDDEN_SET | (args.rval().toBoolean() ? FAST_FLAG_DOC_HIDDEN_TRUE : 0));
        }
      }
    }
  }
  return true;
}

static bool WebIDLSetterTrampoline(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JS::RootedObject callee(cx, &args.callee());
  auto* spec = static_cast<const MemberSpec*>(js::GetFunctionNativeReserved(callee, 0).toPrivate());
  JS::RootedObject targetWin(cx);
  if (spec->fastKind == FAST_WINDOW_SELF || spec->fastKind == FAST_WINDOW_PERFORMANCE) {
    JSObject* raw = nullptr;
    if (args.thisv().isNullOrUndefined()) {
      raw = JS::CurrentGlobalOrNull(cx);
    } else if (args.thisv().isObject()) {
      raw = js::CheckedUnwrapStatic(&args.thisv().toObject());
    }
    if (raw && JS::GetClass(raw) == &WindowClass) {
      targetWin = raw;
    }
  }
  JS::RootedValue fn(cx, js::GetFunctionNativeReserved(callee, 1));
  JSObject* fnRaw = js::CheckedUnwrapStatic(&fn.toObject());
  if (!fnRaw) {
    return false;
  }
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  bool ok = false;
  {
    ScopedDepth dispatchGuard(mz ? &mz->scriptDispatchDepth : nullptr, true);
    JSAutoRealm ar(cx, fnRaw);
    JS::RootedValue fnVal(cx, JS::ObjectValue(*fnRaw));
    JS::RootedValueArray<5> argv(cx);
    argv[0].set(args.thisv());
    argv[1].set(args.get(0));
    if (JS_WrapValue(cx, argv[0]) && JS_WrapValue(cx, argv[1]) && SetAtomArg(cx, argv[2], spec->iface) &&
        SetAtomArg(cx, argv[3], spec->name) && SetAtomArg(cx, argv[4], spec->setterName)) {
      ok = JS::Call(cx, JS::UndefinedHandleValue, fnVal, argv, args.rval());
    }
  }
  if (!FinalizeTrampoline(cx, callee, args.rval(), ok)) {
    return false;
  }
  if (targetWin) {
    SetWindowFastFlag(targetWin, spec->fastKind == FAST_WINDOW_SELF ? FAST_FLAG_SELF_DIRTY : FAST_FLAG_PERF_DIRTY);
  }
  return true;
}

static bool WebIDLMethodTrampoline(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JS::RootedObject callee(cx, &args.callee());
  auto* spec = static_cast<const MemberSpec*>(js::GetFunctionNativeReserved(callee, 0).toPrivate());
  if (spec->fastKind == FAST_PERFORMANCE_NOW && args.thisv().isObject()) {
    JSObject* recvRaw = js::CheckedUnwrapStatic(&args.thisv().toObject());
    JSObject* recvGlobal = recvRaw ? JS::GetNonCCWObjectGlobal(recvRaw) : nullptr;
    if (recvGlobal && JS::GetClass(recvGlobal) == &WindowClass &&
        (GetWindowFastFlags(recvGlobal) & FAST_FLAG_PERF_VERIFIED)) {
      JS::Value cachedPerf = JS::GetReservedSlot(recvGlobal, JSCLASS_GLOBAL_SLOT_COUNT + 3);
      JS::Value startedVal = JS::GetReservedSlot(recvGlobal, JSCLASS_GLOBAL_SLOT_COUNT + 5);
      if (cachedPerf.isObject() && recvRaw == &cachedPerf.toObject() && startedVal.isNumber()) {
        args.rval().setNumber(std::floor(mz_clock() - startedVal.toNumber()));
        return true;
      }
    }
  }
  JS::RootedValue fn(cx, js::GetFunctionNativeReserved(callee, 1));
  JSObject* fnRaw = js::CheckedUnwrapStatic(&fn.toObject());
  if (!fnRaw) {
    return false;
  }
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  bool ok = false;
  {
    ScopedDepth dispatchGuard(mz ? &mz->scriptDispatchDepth : nullptr, true);
    JSAutoRealm ar(cx, fnRaw);
    JS::RootedValue fnVal(cx, JS::ObjectValue(*fnRaw));
    JS::RootedObject argArr(cx);
    if (argc == 0) {
      argArr = EmptyArgsArray(cx);
    } else {
      JS::RootedValueVector wrappedArgs(cx);
      bool argsOk = wrappedArgs.reserve(argc);
      for (unsigned i = 0; argsOk && i < argc; i++) {
        JS::RootedValue item(cx, args[i]);
        if (!JS_WrapValue(cx, &item) || !wrappedArgs.append(item)) {
          argsOk = false;
        }
      }
      if (argsOk) {
        argArr = JS::NewArrayObject(cx, wrappedArgs);
      }
    }
    JS::RootedValueArray<7> argv(cx);
    argv[0].set(args.thisv());
    if (argArr) {
      argv[3].setBoolean(spec->isPromise);
      argv[4].setInt32(spec->requiredArity);
      argv[5].setBoolean(spec->isOverloaded);
      argv[6].setObject(*argArr);
      if (JS_WrapValue(cx, argv[0]) && SetAtomArg(cx, argv[1], spec->iface) && SetAtomArg(cx, argv[2], spec->name)) {
        ok = JS::Call(cx, JS::UndefinedHandleValue, fnVal, argv, args.rval());
      }
    }
  }
  if (!FinalizeTrampoline(cx, callee, args.rval(), ok)) {
    return false;
  }
  if (spec->fastKind == FAST_PERFORMANCE_NOW && args.thisv().isObject()) {
    JSObject* recvRaw = js::CheckedUnwrapStatic(&args.thisv().toObject());
    JSObject* recvGlobal = recvRaw ? JS::GetNonCCWObjectGlobal(recvRaw) : nullptr;
    if (recvGlobal && JS::GetClass(recvGlobal) == &WindowClass) {
      JS::Value cachedPerf = JS::GetReservedSlot(recvGlobal, JSCLASS_GLOBAL_SLOT_COUNT + 3);
      if (cachedPerf.isObject() && recvRaw == &cachedPerf.toObject()) {
        SetWindowFastFlag(recvGlobal, FAST_FLAG_PERF_VERIFIED);
      }
    }
  }
  return true;
}

static bool WebIDLStaticGetterTrampoline(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JS::RootedObject callee(cx, &args.callee());
  auto* spec = static_cast<const MemberSpec*>(js::GetFunctionNativeReserved(callee, 0).toPrivate());
  JS::RootedValue fn(cx, js::GetFunctionNativeReserved(callee, 1));
  JSObject* fnRaw = js::CheckedUnwrapStatic(&fn.toObject());
  if (!fnRaw) {
    return false;
  }
  bool ok = false;
  {
    JSAutoRealm ar(cx, fnRaw);
    JS::RootedValue fnVal(cx, JS::ObjectValue(*fnRaw));
    JS::RootedValueArray<2> argv(cx);
    if (SetAtomArg(cx, argv[0], spec->iface) && SetAtomArg(cx, argv[1], spec->name)) {
      ok = JS::Call(cx, JS::UndefinedHandleValue, fnVal, argv, args.rval());
    }
  }
  return FinalizeTrampoline(cx, callee, args.rval(), ok);
}

static bool WebIDLStaticMethodTrampoline(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JS::RootedObject callee(cx, &args.callee());
  auto* spec = static_cast<const MemberSpec*>(js::GetFunctionNativeReserved(callee, 0).toPrivate());
  JS::RootedValue fn(cx, js::GetFunctionNativeReserved(callee, 1));
  JSObject* fnRaw = js::CheckedUnwrapStatic(&fn.toObject());
  if (!fnRaw) {
    return false;
  }
  bool ok = false;
  {
    JSAutoRealm ar(cx, fnRaw);
    JS::RootedValue fnVal(cx, JS::ObjectValue(*fnRaw));
    JS::RootedObject argArr(cx);
    if (argc == 0) {
      argArr = EmptyArgsArray(cx);
    } else {
      JS::RootedValueVector wrappedArgs(cx);
      bool argsOk = wrappedArgs.reserve(argc);
      for (unsigned i = 0; argsOk && i < argc; i++) {
        JS::RootedValue item(cx, args[i]);
        if (!JS_WrapValue(cx, &item) || !wrappedArgs.append(item)) {
          argsOk = false;
        }
      }
      if (argsOk) {
        argArr = JS::NewArrayObject(cx, wrappedArgs);
      }
    }
    JS::RootedValueArray<6> argv(cx);
    argv[0].set(args.thisv());
    if (argArr) {
      argv[3].setInt32(spec->requiredArity);
      argv[4].setBoolean(spec->isOverloaded);
      argv[5].setObject(*argArr);
      if (JS_WrapValue(cx, argv[0]) && SetAtomArg(cx, argv[1], spec->iface) && SetAtomArg(cx, argv[2], spec->name)) {
        ok = JS::Call(cx, JS::UndefinedHandleValue, fnVal, argv, args.rval());
      }
    }
  }
  return FinalizeTrampoline(cx, callee, args.rval(), ok);
}

static bool WebIDLCtorTrampoline(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JS::RootedObject callee(cx, &args.callee());
  auto* spec = static_cast<const CtorSpec*>(js::GetFunctionNativeReserved(callee, 0).toPrivate());
  JS::RootedValue fn(cx, js::GetFunctionNativeReserved(callee, 1));
  JSObject* fnRaw = js::CheckedUnwrapStatic(&fn.toObject());
  if (!fnRaw) {
    return false;
  }
  bool ok = false;
  {
    JSAutoRealm ar(cx, fnRaw);
    JS::RootedValue fnVal(cx, JS::ObjectValue(*fnRaw));
    JS::RootedObject argArr(cx);
    if (argc == 0) {
      argArr = EmptyArgsArray(cx);
    } else {
      JS::RootedValueVector wrappedArgs(cx);
      bool argsOk = wrappedArgs.reserve(argc);
      for (unsigned i = 0; argsOk && i < argc; i++) {
        JS::RootedValue item(cx, args[i]);
        if (!JS_WrapValue(cx, &item) || !wrappedArgs.append(item)) {
          argsOk = false;
        }
      }
      if (argsOk) {
        argArr = JS::NewArrayObject(cx, wrappedArgs);
      }
    }
    JS::RootedValueArray<5> argv(cx);
    if (argArr) {
      argv[1].setBoolean(args.isConstructing());
      argv[4].setObject(*argArr);
      if (SetAtomArg(cx, argv[0], spec->name) && SetAtomArg(cx, argv[2], spec->callBehavior) &&
          SetAtomArg(cx, argv[3], spec->constructBehavior)) {
        ok = JS::Call(cx, JS::UndefinedHandleValue, fnVal, argv, args.rval());
      }
    }
  }
  return FinalizeTrampoline(cx, callee, args.rval(), ok);
}

// RealmFnTrampoline 将目标 Realm 的轻量原生函数转调槽 0 保存的实现闭包（槽 1 保存源码函数名）
static bool RealmFnTrampoline(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JS::RootedObject callee(cx, &args.callee());
  JS::RootedValue impl(cx, js::GetFunctionNativeReserved(callee, 0));
  JSObject* implRaw = impl.isObject() ? js::CheckedUnwrapStatic(&impl.toObject()) : nullptr;
  if (!implRaw) {
    return false;
  }
  bool ok = false;
  {
    JSAutoRealm ar(cx, implRaw);
    JS::RootedValue implVal(cx, JS::ObjectValue(*implRaw));
    JS::RootedValue wrappedThis(cx, args.thisv());
    JS::RootedValueVector wrappedArgs(cx);
    bool argsOk = JS_WrapValue(cx, &wrappedThis) && wrappedArgs.reserve(argc);
    for (unsigned i = 0; argsOk && i < argc; i++) {
      JS::RootedValue item(cx, args[i]);
      if (!JS_WrapValue(cx, &item) || !wrappedArgs.append(item)) {
        argsOk = false;
      }
    }
    if (argsOk) {
      ok = JS::Call(cx, wrappedThis, implVal, wrappedArgs, args.rval());
    }
  }
  return FinalizeTrampoline(cx, callee, args.rval(), ok);
}

// NewWebIDLFunction 在当前 Realm 创建 WebIDL 跳板函数，槽 0 存进程级只读 specPtr，槽 1 存包装后的 dispatch
static JSObject* NewWebIDLFunction(JSContext* cx, JSNative native, unsigned nargs, unsigned flags,
                                   const char* name, const void* specPtr, JS::HandleValue dispatch) {
  JS::RootedValue wrappedDispatch(cx, dispatch);
  if (!JS_WrapValue(cx, &wrappedDispatch)) {
    return nullptr;
  }
  JSFunction* fn = js::NewFunctionWithReserved(cx, native, nargs, flags, name);
  if (!fn) {
    return nullptr;
  }
  JSObject* obj = JS_GetFunctionObject(fn);
  js::SetFunctionNativeReserved(obj, 0, JS::PrivateValue(const_cast<void*>(specPtr)));
  js::SetFunctionNativeReserved(obj, 1, wrappedDispatch);
  return obj;
}

static bool LazyProtoResolve(JSContext* cx, JS::HandleObject obj, JS::HandleId id, bool* resolved);
static bool LazyProtoEnumerate(JSContext* cx, JS::HandleObject obj, JS::MutableHandleIdVector properties,
                               bool enumerableOnly);
static bool LazyProtoDelProperty(JSContext* cx, JS::HandleObject obj, JS::HandleId id, JS::ObjectOpResult& result);
static void LazyProtoFinalize(JS::GCContext* gcx, JSObject* obj);

static const JSClassOps LazyProtoClassOps = {
    .delProperty = LazyProtoDelProperty,
    .newEnumerate = LazyProtoEnumerate,
    .resolve = LazyProtoResolve,
    .finalize = LazyProtoFinalize,
};

// LazyProtoClass 通过 C++ resolve/newEnumerate/delProperty 惰性物化 WebIDL 原型字符串成员（不含 @@ 符号成员）
// 4 个保留槽约定（JSCLASS_FOREGROUND_FINALIZE 确保槽 0 在主线程释放）：
// - 槽 0：LazyProtoData*；槽 1：派发数组 [get, set, method, staticGet, staticMethod, ctor, decode]
// - 槽 2：接口构造器（解析 constructor 时使用，可由 HostSetLazyProtoCtor 回填）；槽 3：缓存的 entries 方法对象
// 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序」
static const JSClass LazyProtoClass = {"Object", JSCLASS_HAS_RESERVED_SLOTS(4) | JSCLASS_FOREGROUND_FINALIZE,
                                       &LazyProtoClassOps};

static void LazyProtoFinalize(JS::GCContext* gcx, JSObject* obj) {
  JS::Value slot = JS::GetReservedSlot(obj, 0);
  if (!slot.isUndefined()) {
    auto* data = static_cast<LazyProtoData*>(slot.toPrivate());
    delete data->deleted;
    delete data;
    JS::SetReservedSlot(obj, 0, JS::UndefinedValue());
  }
}

// LazyProtoDelProperty 记录被删的原型成员下标，防止后续访问或枚举再次物化已删除属性
static bool LazyProtoDelProperty(JSContext* cx, JS::HandleObject obj, JS::HandleId id, JS::ObjectOpResult& result) {
  if (id.isString()) {
    JS::Value slot = JS::GetReservedSlot(obj, 0);
    if (!slot.isUndefined()) {
      auto* data = static_cast<LazyProtoData*>(slot.toPrivate());
      const ProtoSpec* spec = data->spec;
      if (spec && spec->filter.mightContain(HashLinearString(id.toLinearString()))) {
        std::string key;
        if (LinearToStdString(cx, id.toLinearString(), &key)) {
          auto it = spec->byName.find(key);
          if (it != spec->byName.end()) {
            if (!data->deleted) {
              data->deleted = new std::unordered_set<uint32_t>();
            }
            data->deleted->insert(it->second);
          }
        }
      }
    }
  }
  return result.succeed();
}

static bool LazyProtoResolve(JSContext* cx, JS::HandleObject obj, JS::HandleId id, bool* resolved) {
  *resolved = false;
  if (!id.isString()) {
    return true;
  }
  JS::Value slot = JS::GetReservedSlot(obj, 0);
  if (slot.isUndefined()) {
    return true;
  }
  auto* data = static_cast<LazyProtoData*>(slot.toPrivate());
  const ProtoSpec* spec = data->spec;
  if (!spec || !spec->filter.mightContain(HashLinearString(id.toLinearString()))) {
    return true;
  }
  std::string key;
  if (!LinearToStdString(cx, id.toLinearString(), &key)) {
    return false;
  }
  auto it = spec->byName.find(key);
  if (it == spec->byName.end()) {
    return true;
  }
  uint32_t idx = it->second;
  if (data->deleted && data->deleted->count(idx)) {
    return true;
  }
  const MemberSpec& m = spec->members[idx];
  JSAutoRealm ar(cx, obj);
  JS::RootedObject dispatchArr(cx, &JS::GetReservedSlot(obj, 1).toObject());
  unsigned attrs = static_cast<unsigned>(m.attrs) | JSPROP_RESOLVING;

  if (m.kind == 'i') {
    JS::RootedValue ctorVal(cx, JS::GetReservedSlot(obj, 2));
    if (!JS_DefinePropertyById(cx, obj, id, ctorVal, attrs)) {
      return false;
    }
    *resolved = true;
    return true;
  }
  if (m.kind == 'v') {
    JS::RootedValue val(cx);
    switch (m.valKind) {
      case WEBIDL_VAL_UNDEF:
        val.setUndefined();
        break;
      case WEBIDL_VAL_NULL:
        val.setNull();
        break;
      case WEBIDL_VAL_BOOL:
        val.setBoolean(m.valBool);
        break;
      case WEBIDL_VAL_NUM:
        val.setNumber(m.valNum);
        break;
      case WEBIDL_VAL_STR: {
        JSString* s = JS_NewStringCopyUTF8N(cx, JS::UTF8Chars(m.valStr.data(), m.valStr.size()));
        if (!s) {
          return false;
        }
        val.setString(s);
        break;
      }
      default: {
        JS::RootedValue decodeFn(cx);
        if (!JS_GetElement(cx, dispatchArr, 6, &decodeFn)) {
          return false;
        }
        JS::RootedValueArray<2> dargs(cx);
        if (!SetAtomArg(cx, dargs[0], spec->iface) || !SetAtomArg(cx, dargs[1], m.name)) {
          return false;
        }
        if (!JS::Call(cx, JS::UndefinedHandleValue, decodeFn, dargs, &val)) {
          return false;
        }
        break;
      }
    }
    if (!JS_DefinePropertyById(cx, obj, id, val, attrs)) {
      return false;
    }
    *resolved = true;
    return true;
  }
  if (m.kind == 'm') {
    JS::RootedObject fnObj(cx);
    if (m.name == "entries") {
      JS::Value cached = JS::GetReservedSlot(obj, 3);
      if (cached.isObject()) {
        fnObj = &cached.toObject();
      }
    }
    if (!fnObj) {
      JS::RootedValue callFn(cx);
      if (!JS_GetElement(cx, dispatchArr, 2, &callFn)) {
        return false;
      }
      fnObj = NewWebIDLFunction(cx, WebIDLMethodTrampoline, m.methodLen, 0, m.fnName.c_str(), &m, callFn);
      if (!fnObj) {
        return false;
      }
      if (m.name == "entries") {
        JS::SetReservedSlot(obj, 3, JS::ObjectValue(*fnObj));
      }
    }
    if (!JS_DefinePropertyById(cx, obj, id, fnObj, attrs)) {
      return false;
    }
    *resolved = true;
    return true;
  }
  if (m.kind == 'a') {
    JS::RootedObject getterObj(cx);
    JS::RootedObject setterObj(cx);
    if (m.hasGetter) {
      JS::RootedValue getFn(cx);
      if (!JS_GetElement(cx, dispatchArr, 0, &getFn)) {
        return false;
      }
      getterObj = NewWebIDLFunction(cx, WebIDLGetterTrampoline, m.getterLen, 0, m.fnName.c_str(), &m, getFn);
      if (!getterObj) {
        return false;
      }
    }
    if (m.hasSetter) {
      JS::RootedValue setFn(cx);
      if (!JS_GetElement(cx, dispatchArr, 1, &setFn)) {
        return false;
      }
      setterObj = NewWebIDLFunction(cx, WebIDLSetterTrampoline, m.setterLen, 0, m.setterName.c_str(), &m, setFn);
      if (!setterObj) {
        return false;
      }
    }
    unsigned accAttrs = (attrs & ~(JSPROP_READONLY));
    if (!JS_DefinePropertyById(cx, obj, id, getterObj, setterObj, accAttrs)) {
      return false;
    }
    *resolved = true;
    return true;
  }
  return true;
}

static bool LazyProtoEnumerate(JSContext* cx, JS::HandleObject obj, JS::MutableHandleIdVector properties,
                               bool enumerableOnly) {
  JS::Value slot = JS::GetReservedSlot(obj, 0);
  if (slot.isUndefined()) {
    return true;
  }
  auto* data = static_cast<LazyProtoData*>(slot.toPrivate());
  const ProtoSpec* spec = data->spec;
  if (!spec) {
    return true;
  }
  JS::RootedId id(cx);
  JS::RootedString nameStr(cx);
  JS::Rooted<mozilla::Maybe<JS::PropertyDescriptor>> desc(cx);
  for (uint32_t i = 0; i < spec->members.size(); i++) {
    if (data->deleted && data->deleted->count(i)) {
      continue;
    }
    const MemberSpec& m = spec->members[i];
    nameStr = AtomString(cx, m.name);
    if (!nameStr || !JS_StringToId(cx, nameStr, &id)) {
      return false;
    }
    bool hasOwn = false;
    if (!JS_AlreadyHasOwnPropertyById(cx, obj, id, &hasOwn)) {
      return false;
    }
    if (hasOwn) {
      if (!enumerableOnly) {
        if (!properties.append(id)) {
          return false;
        }
      } else {
        if (!JS_GetOwnPropertyDescriptorById(cx, obj, id, &desc)) {
          return false;
        }
        if (desc.isSome() && desc->enumerable()) {
          if (!properties.append(id)) {
            return false;
          }
        }
      }
    } else {
      if (!enumerableOnly || (m.attrs & JSPROP_ENUMERATE)) {
        if (!properties.append(id)) {
          return false;
        }
      }
    }
  }
  return true;
}

static bool ReadStringProp(JSContext* cx, JS::HandleObject obj, const char* prop, std::string* out) {
  JS::RootedValue v(cx);
  if (!JS_GetProperty(cx, obj, prop, &v)) {
    return false;
  }
  if (v.isString()) {
    JSLinearString* lin = JS_EnsureLinearString(cx, v.toString());
    if (!lin) {
      return false;
    }
    return LinearToStdString(cx, lin, out);
  }
  out->clear();
  return true;
}

// FlagsToAttrs 将形状表描述符标志串（c/e/w）转为 JSPROP_* 位掩码
static uint8_t FlagsToAttrs(const std::string& flags, bool isAccessor) {
  uint8_t attrs = 0;
  if (flags.find('c') == std::string::npos) {
    attrs |= JSPROP_PERMANENT;
  }
  if (flags.find('e') != std::string::npos) {
    attrs |= JSPROP_ENUMERATE;
  }
  if (!isAccessor && flags.find('w') == std::string::npos) {
    attrs |= JSPROP_READONLY;
  }
  return attrs;
}

static bool HostHasProtoSpec(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  std::string iface;
  if (args.length() >= 1 && args[0].isString()) {
    JSLinearString* lin = JS_EnsureLinearString(cx, args[0].toString());
    if (!lin || !LinearToStdString(cx, lin, &iface)) {
      return false;
    }
  }
  args.rval().setBoolean(FindProtoSpec(iface) != nullptr);
  return true;
}

// HostRegisterProtoSpec 将接口字符串成员表编译为进程级只读 ProtoSpec（不含 @@ 符号成员与报错条目）
// 参数：(iface, membersArr[, promiseMap[, overloadedMap]])，已注册时直接返回 true
static bool HostRegisterProtoSpec(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  std::string iface;
  JSLinearString* ifaceLin = JS_EnsureLinearString(cx, args[0].toString());
  if (!ifaceLin || !LinearToStdString(cx, ifaceLin, &iface)) {
    return false;
  }
  if (FindProtoSpec(iface) != nullptr) {
    args.rval().setBoolean(true);
    return true;
  }
  JS::RootedObject arr(cx, &args[1].toObject());
  JS::RootedObject promiseObj(cx, args.length() >= 3 && args[2].isObject() ? &args[2].toObject() : nullptr);
  JS::RootedObject overloadedObj(cx, args.length() >= 4 && args[3].isObject() ? &args[3].toObject() : nullptr);
  uint32_t len = 0;
  if (!JS::GetArrayLength(cx, arr, &len)) {
    return false;
  }
  auto spec = std::make_unique<ProtoSpec>();
  spec->iface = iface;
  spec->members.reserve(len);
  JS::RootedValue elem(cx);
  JS::RootedValue propVal(cx);
  for (uint32_t i = 0; i < len; i++) {
    if (!JS_GetElement(cx, arr, i, &elem) || !elem.isObject()) {
      return false;
    }
    JS::RootedObject entry(cx, &elem.toObject());
    if (!JS_GetProperty(cx, entry, "err", &propVal)) {
      return false;
    }
    if (JS::ToBoolean(propVal)) {
      continue;
    }
    std::string name, kindStr, flagsStr;
    if (!ReadStringProp(cx, entry, "n", &name) || !ReadStringProp(cx, entry, "k", &kindStr)) {
      return false;
    }
    if (name.size() >= 2 && name[0] == '@' && name[1] == '@') {
      continue;
    }
    if (kindStr.empty()) {
      continue;
    }
    uint8_t kind = static_cast<uint8_t>(kindStr[0]);
    if (kind != 'v' && kind != 'm' && kind != 'a' && !(kind == 'i' && name == "constructor")) {
      continue;
    }
    if (!ReadStringProp(cx, entry, "f", &flagsStr)) {
      return false;
    }
    MemberSpec m;
    m.iface = iface;
    m.name = name;
    m.kind = kind;
    m.attrs = FlagsToAttrs(flagsStr, kind == 'a');
    m.fastKind = ClassifyFastMember(iface, name, kind, false);
    if (kind == 'a') {
      std::string gStr, sStr;
      if (!ReadStringProp(cx, entry, "g", &gStr) || !ReadStringProp(cx, entry, "s", &sStr)) {
        return false;
      }
      m.hasGetter = !gStr.empty();
      m.hasSetter = !sStr.empty();
      m.fnName = gStr;
      m.setterName = sStr;
      m.sourceName = name;
      if (!JS_GetProperty(cx, entry, "gl", &propVal)) {
        return false;
      }
      m.getterLen = propVal.isNumber() ? static_cast<uint8_t>(propVal.toNumber()) : 0;
      if (!JS_GetProperty(cx, entry, "sl", &propVal)) {
        return false;
      }
      m.setterLen = propVal.isUndefined() ? 1 : static_cast<uint8_t>(propVal.toNumber());
      if (promiseObj) {
        std::string pk = iface + "." + name + ":get";
        bool hasP = false;
        if (!JS_HasOwnProperty(cx, promiseObj, pk.c_str(), &hasP)) {
          return false;
        }
        m.isPromise = hasP;
      }
    } else if (kind == 'm') {
      std::string fnStr;
      if (!ReadStringProp(cx, entry, "fn", &fnStr)) {
        return false;
      }
      m.fnName = fnStr.empty() ? name : fnStr;
      m.sourceName = m.fnName;
      if (!JS_GetProperty(cx, entry, "l", &propVal)) {
        return false;
      }
      uint8_t arity = propVal.isNumber() ? static_cast<uint8_t>(propVal.toNumber()) : 0;
      m.methodLen = arity;
      if (!JS_GetProperty(cx, entry, "nat", &propVal)) {
        return false;
      }
      m.requiredArity = (propVal.isBoolean() && !propVal.toBoolean()) ? 0 : arity;
      if (promiseObj) {
        std::string pk = iface + "." + name;
        bool hasP = false;
        if (!JS_HasOwnProperty(cx, promiseObj, pk.c_str(), &hasP)) {
          return false;
        }
        m.isPromise = hasP;
      }
      if (overloadedObj) {
        std::string ok = iface + "." + name;
        bool hasO = false;
        if (!JS_HasOwnProperty(cx, overloadedObj, ok.c_str(), &hasO)) {
          return false;
        }
        m.isOverloaded = hasO;
      }
    } else if (kind == 'v') {
      if (!JS_GetProperty(cx, entry, "v", &propVal)) {
        return false;
      }
      if (propVal.isObject()) {
        JS::RootedObject vObj(cx, &propVal.toObject());
        std::string tStr;
        if (!ReadStringProp(cx, vObj, "t", &tStr)) {
          return false;
        }
        if (tStr == "u" || tStr == "ref" || tStr == "o") {
          m.valKind = WEBIDL_VAL_UNDEF;
        } else if (tStr == "null") {
          m.valKind = WEBIDL_VAL_NULL;
        } else if (tStr == "b") {
          JS::RootedValue bv(cx);
          if (!JS_GetProperty(cx, vObj, "v", &bv)) {
            return false;
          }
          m.valKind = WEBIDL_VAL_BOOL;
          m.valBool = JS::ToBoolean(bv);
        } else if (tStr == "n") {
          JS::RootedValue nv(cx);
          if (!JS_GetProperty(cx, vObj, "v", &nv)) {
            return false;
          }
          double d = 0;
          if (!JS::ToNumber(cx, nv, &d)) {
            return false;
          }
          m.valKind = WEBIDL_VAL_NUM;
          m.valNum = d;
        } else if (tStr == "s") {
          if (!ReadStringProp(cx, vObj, "v", &m.valStr)) {
            return false;
          }
          m.valKind = WEBIDL_VAL_STR;
        } else {
          m.valKind = WEBIDL_VAL_JS;
        }
      }
    }
    uint32_t idx = static_cast<uint32_t>(spec->members.size());
    spec->filter.add(LazyKeyFilter::hashChars(reinterpret_cast<const unsigned char*>(name.data()), name.size()));
    spec->byName.emplace(name, idx);
    spec->members.push_back(std::move(m));
  }
  {
    std::lock_guard<std::mutex> lock(gWebIDLMutex);
    if (gProtoSpecs.find(iface) == gProtoSpecs.end()) {
      gProtoSpecs.emplace(iface, std::move(spec));
    }
  }
  args.rval().setBoolean(true);
  return true;
}

// HostNewLazyProto 在 targetGlobal 的 Realm 中新建基于 LazyProtoClass 的接口原型对象
// 参数：(targetGlobal, parentProto, iface, dispatchArr[, ctor])
static bool HostNewLazyProto(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JSObject* unwrappedTarget = js::CheckedUnwrapStatic(&args[0].toObject());
  if (!unwrappedTarget) {
    return false;
  }
  JS::RootedObject targetGlobal(cx, unwrappedTarget);
  JS::RootedObject parentProto(cx, args[1].isObject() ? &args[1].toObject() : nullptr);
  std::string iface;
  JSLinearString* ifaceLin = JS_EnsureLinearString(cx, args[2].toString());
  if (!ifaceLin || !LinearToStdString(cx, ifaceLin, &iface)) {
    return false;
  }
  const ProtoSpec* spec = FindProtoSpec(iface);
  JS::RootedValue rval(cx);
  {
    JSAutoRealm ar(cx, targetGlobal);
    if (parentProto && !JS_WrapObject(cx, &parentProto)) {
      return false;
    }
    JS::RootedValue dispVal(cx, args[3]);
    JS::RootedValue ctorVal(cx, args.get(4));
    if (!JS_WrapValue(cx, &dispVal) || !JS_WrapValue(cx, &ctorVal)) {
      return false;
    }
    JS::RootedObject proto(cx, JS_NewObjectWithGivenProto(cx, &LazyProtoClass, parentProto));
    if (!proto) {
      return false;
    }
    auto* data = new LazyProtoData{spec, nullptr};
    JS::SetReservedSlot(proto, 0, JS::PrivateValue(data));
    JS::SetReservedSlot(proto, 1, dispVal);
    JS::SetReservedSlot(proto, 2, ctorVal);
    JS::SetReservedSlot(proto, 3, JS::UndefinedValue());
    rval.setObject(*proto);
  }
  if (!JS_WrapValue(cx, &rval)) {
    return false;
  }
  args.rval().set(rval);
  return true;
}

// HostSetLazyProtoCtor 回填 LazyProtoClass 原型对象的槽 2 构造器引用
static bool HostSetLazyProtoCtor(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JSObject* proto = js::CheckedUnwrapStatic(&args[0].toObject());
  if (!proto) {
    return false;
  }
  JS::RootedObject protoRoot(cx, proto);
  JS::RootedValue ctorVal(cx, args[1]);
  {
    JSAutoRealm ar(cx, protoRoot);
    if (!JS_WrapValue(cx, &ctorVal)) {
      return false;
    }
    JS::SetReservedSlot(protoRoot, 2, ctorVal);
  }
  args.rval().setUndefined();
  return true;
}

// HostMakeWebIDLGetter 在 targetGlobal 的 Realm 中新建 WebIDL getter 跳板函数
// 参数：(targetGlobal, iface, name, getterName, length, isPromise, isStatic, dispatchFn)
static bool HostMakeWebIDLGetter(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JSObject* unwrappedTarget = js::CheckedUnwrapStatic(&args[0].toObject());
  if (!unwrappedTarget) {
    return false;
  }
  JS::RootedObject targetGlobal(cx, unwrappedTarget);
  std::string iface, name, gName;
  if (!ArgToStdString(cx, args[1], &iface) || !ArgToStdString(cx, args[2], &name) ||
      !ArgToStdString(cx, args[3], &gName)) {
    return false;
  }
  uint8_t length = args[4].isNumber() ? static_cast<uint8_t>(args[4].toNumber()) : 0;
  bool isPromise = JS::ToBoolean(args[5]);
  bool isStatic = JS::ToBoolean(args[6]);
  MemberSpec m;
  m.iface = iface;
  m.name = name;
  m.fnName = gName;
  m.sourceName = name;
  m.kind = 'a';
  m.hasGetter = true;
  m.getterLen = length;
  m.isPromise = isPromise;
  m.isStatic = isStatic;
  m.fastKind = ClassifyFastMember(iface, name, 'a', isStatic);
  std::string key = (isStatic ? "SG|" : "G|") + iface + "|" + name + "|" + gName + "|" + std::to_string(length) + "|" +
                    (isPromise ? "1" : "0");
  const MemberSpec* spec = InternMemberSpec(key, std::move(m));
  JS::RootedValue rval(cx);
  {
    JSAutoRealm ar(cx, targetGlobal);
    JSObject* fn = NewWebIDLFunction(cx, isStatic ? WebIDLStaticGetterTrampoline : WebIDLGetterTrampoline, length, 0,
                                     spec->fnName.c_str(), spec, args[7]);
    if (!fn) {
      return false;
    }
    rval.setObject(*fn);
  }
  if (!JS_WrapValue(cx, &rval)) {
    return false;
  }
  args.rval().set(rval);
  return true;
}

// HostMakeWebIDLSetter 在 targetGlobal 的 Realm 中新建 WebIDL setter 跳板函数
// 参数：(targetGlobal, iface, name, setterName, length, dispatchFn)
static bool HostMakeWebIDLSetter(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JSObject* unwrappedTarget = js::CheckedUnwrapStatic(&args[0].toObject());
  if (!unwrappedTarget) {
    return false;
  }
  JS::RootedObject targetGlobal(cx, unwrappedTarget);
  std::string iface, name, sName;
  if (!ArgToStdString(cx, args[1], &iface) || !ArgToStdString(cx, args[2], &name) ||
      !ArgToStdString(cx, args[3], &sName)) {
    return false;
  }
  uint8_t length = args[4].isUndefined() ? 1 : static_cast<uint8_t>(args[4].toNumber());
  MemberSpec m;
  m.iface = iface;
  m.name = name;
  m.setterName = sName;
  m.sourceName = name;
  m.kind = 'a';
  m.hasSetter = true;
  m.setterLen = length;
  m.fastKind = ClassifyFastMember(iface, name, 'a', false);
  std::string key = "S|" + iface + "|" + name + "|" + sName + "|" + std::to_string(length);
  const MemberSpec* spec = InternMemberSpec(key, std::move(m));
  JS::RootedValue rval(cx);
  {
    JSAutoRealm ar(cx, targetGlobal);
    JSObject* fn = NewWebIDLFunction(cx, WebIDLSetterTrampoline, length, 0, spec->setterName.c_str(), spec, args[5]);
    if (!fn) {
      return false;
    }
    rval.setObject(*fn);
  }
  if (!JS_WrapValue(cx, &rval)) {
    return false;
  }
  args.rval().set(rval);
  return true;
}

// HostMakeWebIDLMethod 在 targetGlobal 的 Realm 中新建 WebIDL 方法跳板函数
// 参数：(targetGlobal, iface, name, fnName, length, requiredArity,
//        isPromise, isOverloaded, isStatic, dispatchFn)
static bool HostMakeWebIDLMethod(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JSObject* unwrappedTarget = js::CheckedUnwrapStatic(&args[0].toObject());
  if (!unwrappedTarget) {
    return false;
  }
  JS::RootedObject targetGlobal(cx, unwrappedTarget);
  std::string iface, name, fnName;
  if (!ArgToStdString(cx, args[1], &iface) || !ArgToStdString(cx, args[2], &name) ||
      !ArgToStdString(cx, args[3], &fnName)) {
    return false;
  }
  uint8_t length = args[4].isNumber() ? static_cast<uint8_t>(args[4].toNumber()) : 0;
  uint8_t required = args[5].isNumber() ? static_cast<uint8_t>(args[5].toNumber()) : 0;
  bool isPromise = JS::ToBoolean(args[6]);
  bool isOverloaded = JS::ToBoolean(args[7]);
  bool isStatic = JS::ToBoolean(args[8]);
  MemberSpec m;
  m.iface = iface;
  m.name = name;
  m.fnName = fnName;
  m.sourceName = fnName;
  m.kind = 'm';
  m.methodLen = length;
  m.requiredArity = required;
  m.isPromise = isPromise;
  m.isOverloaded = isOverloaded;
  m.isStatic = isStatic;
  m.fastKind = ClassifyFastMember(iface, name, 'm', isStatic);
  std::string key = (isStatic ? "SM|" : "M|") + iface + "|" + name + "|" + fnName + "|" + std::to_string(length) +
                    "|" + std::to_string(required) + "|" + (isPromise ? "1" : "0") + (isOverloaded ? "1" : "0");
  const MemberSpec* spec = InternMemberSpec(key, std::move(m));
  JS::RootedValue rval(cx);
  {
    JSAutoRealm ar(cx, targetGlobal);
    JSObject* fn = NewWebIDLFunction(cx, isStatic ? WebIDLStaticMethodTrampoline : WebIDLMethodTrampoline, length, 0,
                                     spec->fnName.c_str(), spec, args[9]);
    if (!fn) {
      return false;
    }
    rval.setObject(*fn);
  }
  if (!JS_WrapValue(cx, &rval)) {
    return false;
  }
  args.rval().set(rval);
  return true;
}

// HostMakeWebIDLCtor 在 targetGlobal 的 Realm 中新建 WebIDL 构造器跳板函数
// 参数：(targetGlobal, name, length, proto, protoWritable,
//        callBehavior, constructBehavior, dispatchFn)
static bool HostMakeWebIDLCtor(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JSObject* unwrappedTarget = js::CheckedUnwrapStatic(&args[0].toObject());
  if (!unwrappedTarget) {
    return false;
  }
  JS::RootedObject targetGlobal(cx, unwrappedTarget);
  std::string name, callBeh, constructBeh;
  if (!ArgToStdString(cx, args[1], &name) || !ArgToStdString(cx, args[5], &callBeh) ||
      !ArgToStdString(cx, args[6], &constructBeh)) {
    return false;
  }
  uint8_t length = args[2].isNumber() ? static_cast<uint8_t>(args[2].toNumber()) : 0;
  bool protoWritable = JS::ToBoolean(args[4]);
  const CtorSpec* spec = InternCtorSpec(name, callBeh, constructBeh);
  JS::RootedValue rval(cx);
  {
    JSAutoRealm ar(cx, targetGlobal);
    JS::RootedObject ctor(cx, NewWebIDLFunction(cx, WebIDLCtorTrampoline, length, JSFUN_CONSTRUCTOR, spec->name.c_str(),
                                                spec, args[7]));
    if (!ctor) {
      return false;
    }
    // 先解析 length 与 name，使 OwnPropertyNames 保持 [length, name, prototype, ...statics] 顺序
    // 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 内建对象成员与键顺序」
    JS::RootedValue tmp(cx);
    if (!JS_GetProperty(cx, ctor, "length", &tmp) || !JS_GetProperty(cx, ctor, "name", &tmp)) {
      return false;
    }
    unsigned pattrs = JSPROP_PERMANENT | (protoWritable ? 0 : JSPROP_READONLY);
    JS::RootedValue protoVal(cx, args[3]);
    if (!JS_WrapValue(cx, &protoVal) || !JS_DefineProperty(cx, ctor, "prototype", protoVal, pattrs)) {
      return false;
    }
    rval.setObject(*ctor);
  }
  if (!JS_WrapValue(cx, &rval)) {
    return false;
  }
  args.rval().set(rval);
  return true;
}

// HostMakeRealmFn 在 targetGlobal 的 Realm 中新建 C++ 跳板函数，槽 0 存 implFn、槽 1 存 sourceName
// 参数：(targetGlobal, name, nargs, sourceName, implFn)
static bool HostMakeRealmFn(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JSObject* unwrappedTarget = js::CheckedUnwrapStatic(&args[0].toObject());
  if (!unwrappedTarget) {
    return false;
  }
  JS::RootedObject targetGlobal(cx, unwrappedTarget);
  std::string name, srcName;
  if (!ArgToStdString(cx, args[1], &name)) {
    return false;
  }
  if (args[3].isString() && !ArgToStdString(cx, args[3], &srcName)) {
    return false;
  }
  unsigned nargs = args[2].isNumber() ? static_cast<unsigned>(args[2].toNumber()) : 0;
  JS::RootedValue rval(cx);
  {
    JSAutoRealm ar(cx, targetGlobal);
    JS::RootedValue implVal(cx, args[4]);
    if (!JS_WrapValue(cx, &implVal)) {
      return false;
    }
    JS::RootedString srcStr(cx, JS_NewStringCopyUTF8N(cx, JS::UTF8Chars(srcName.data(), srcName.size())));
    if (!srcStr) {
      return false;
    }
    JSFunction* fn = js::NewFunctionWithReserved(cx, RealmFnTrampoline, nargs, 0, name.c_str());
    if (!fn) {
      return false;
    }
    JS::RootedObject obj(cx, JS_GetFunctionObject(fn));
    js::SetFunctionNativeReserved(obj, 0, implVal);
    js::SetFunctionNativeReserved(obj, 1, JS::StringValue(srcStr));
    rval.setObject(*obj);
  }
  if (!JS_WrapValue(cx, &rval)) {
    return false;
  }
  args.rval().set(rval);
  return true;
}

// HostWebIDLSource 返回 C++ 跳板与 Realm 原生函数的 "[native code]" 源码文本，其余值返回 undefined
static bool HostWebIDLSource(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  if (args.length() < 1 || !args[0].isObject()) {
    args.rval().setUndefined();
    return true;
  }
  JSObject* obj = js::CheckedUnwrapStatic(&args[0].toObject());
  if (!obj) {
    args.rval().setUndefined();
    return true;
  }
  const char* src = nullptr;
  size_t srcLen = 0;
  std::string realmSrc;
  if (JS_IsNativeFunction(obj, WebIDLGetterTrampoline) || JS_IsNativeFunction(obj, WebIDLSetterTrampoline) ||
      JS_IsNativeFunction(obj, WebIDLMethodTrampoline) || JS_IsNativeFunction(obj, WebIDLStaticGetterTrampoline) ||
      JS_IsNativeFunction(obj, WebIDLStaticMethodTrampoline)) {
    auto* spec = static_cast<const MemberSpec*>(js::GetFunctionNativeReserved(obj, 0).toPrivate());
    src = spec->sourceName.data();
    srcLen = spec->sourceName.size();
  } else if (JS_IsNativeFunction(obj, WebIDLCtorTrampoline)) {
    auto* spec = static_cast<const CtorSpec*>(js::GetFunctionNativeReserved(obj, 0).toPrivate());
    src = spec->name.data();
    srcLen = spec->name.size();
  } else if (JS_IsNativeFunction(obj, RealmFnTrampoline)) {
    JS::Value slot = js::GetFunctionNativeReserved(obj, 1);
    if (slot.isString()) {
      JSLinearString* lin = JS_EnsureLinearString(cx, slot.toString());
      if (!lin || !LinearToStdString(cx, lin, &realmSrc)) {
        return false;
      }
      src = realmSrc.data();
      srcLen = realmSrc.size();
    }
  }
  if (!src) {
    args.rval().setUndefined();
    return true;
  }
  std::string out;
  out.reserve(srcLen + 30);
  out.append("function ");
  out.append(src, srcLen);
  out.append("() {\n    [native code]\n}");
  JSString* str = JS_NewStringCopyUTF8N(cx, JS::UTF8Chars(out.data(), out.size()));
  if (!str) {
    return false;
  }
  args.rval().setString(str);
  return true;
}

// FrameLocation 读取 SavedFrame 栈中首个非 self-hosted 帧的来源、行号与 1 起始列号
// 依据见 aistudio/waa/waa.md「7. 上游变化定位与引擎对照 / SpiderMonkey 构建与补丁」
static void FrameLocation(JSContext* cx, JS::HandleObject stack, std::string* file, uint32_t* line, uint32_t* column) {
  if (!stack) {
    return;
  }
  JS::RootedString source(cx);
  if (JS::GetSavedFrameSource(cx, nullptr, stack, &source, JS::SavedFrameSelfHosted::Exclude) == JS::SavedFrameResult::Ok && source) {
    EncodeUTF8(cx, source, file);
  }
  JS::GetSavedFrameLine(cx, nullptr, stack, line, JS::SavedFrameSelfHosted::Exclude);
  JS::TaggedColumnNumberOneOrigin tagged;
  if (JS::GetSavedFrameColumn(cx, nullptr, stack, &tagged, JS::SavedFrameSelfHosted::Exclude) == JS::SavedFrameResult::Ok) {
    *column = tagged.oneOriginValue();
  }
}

// Capture 取出当前待决异常存入上下文，没有可捕获的异常时记为终止执行
static void Capture(mz_context* mz) {
  JSContext* cx = mz->cx;
  CapturedException& captured = mz->exception;
  if (captured.value) {
    mz_release(mz, captured.value);
  }
  captured = CapturedException();
  captured.present = true;
  if (!JS_IsExceptionPending(cx)) {
    captured.message = mz->interrupt.load() ? "执行已中断" : "执行已终止";
    return;
  }
  JS::ExceptionStack exnStack(cx);
  if (!JS::StealPendingExceptionStack(cx, &exnStack)) {
    captured.message = "无法读取异常";
    JS_ClearPendingException(cx);
    return;
  }
  captured.value = Keep(mz, exnStack.exception());
  JS::ErrorReportBuilder report(cx);
  if (report.init(cx, exnStack, JS::ErrorReportBuilder::NoSideEffects)) {
    if (report.toStringResult()) {
      captured.message = report.toStringResult().c_str();
    }
    if (JSErrorReport* error = report.report()) {
      if (error->filename) {
        captured.filename = error->filename.c_str();
      }
      captured.line = error->lineno;
      captured.column = error->column.oneOriginValue();
    }
  }
  JS_ClearPendingException(cx);
  if (exnStack.stack()) {
    JS::RootedObject stack(cx, exnStack.stack());
    JS::RootedString text(cx);
    if (JS::BuildStackString(cx, nullptr, stack, &text) && text) {
      EncodeUTF8(cx, text, &captured.stack);
    }
    std::string file;
    uint32_t line = 0, column = 0;
    FrameLocation(cx, stack, &file, &line, &column);
    if (!file.empty() || line) {
      mz->throwFile = file;
      mz->throwLine = line;
      mz->throwColumn = column;
    }
  }
  JS_ClearPendingException(cx);
}

// ThrowNamed 以当前全局对象中名为 type 的构造器抛出异常（name 非空时作第二参数，如 DOMException）
// 找不到构造器时回退 JS_ReportErrorUTF8，始终返回 false 供 JSNative 直接返回
static bool ThrowNamed(JSContext* cx, const char* type, const char* message, const char* name) {
  JS::RootedObject global(cx, JS::CurrentGlobalOrNull(cx));
  JS::RootedValue ctor(cx);
  if (!global || !JS_GetProperty(cx, global, type, &ctor) || !ctor.isObject() || !JS::IsConstructor(&ctor.toObject())) {
    JS_ReportErrorUTF8(cx, "%s", message);
    return false;
  }
  JS::RootedValueArray<2> args(cx);
  JSString* text = JS_NewStringCopyUTF8Z(cx, JS::ConstUTF8CharsZ(message, strlen(message)));
  if (!text) {
    return false;
  }
  args[0].setString(text);
  unsigned argc = 1;
  if (name) {
    JSString* nameText = JS_NewStringCopyZ(cx, name);
    if (!nameText) {
      return false;
    }
    args[1].setString(nameText);
    argc = 2;
  }
  JS::RootedObject error(cx);
  if (!JS::Construct(cx, ctor, JS::HandleValueArray::subarray(args, 0, argc), &error)) {
    return false;
  }
  JS::RootedValue value(cx, JS::ObjectValue(*error));
  JS_SetPendingException(cx, value);
  return false;
}

// ReportMicrotask 捕获微任务待决异常并交由 microtaskReporter(global, exception) 上报，忽略上报器自身异常
static void ReportMicrotask(mz_context* mz, JS::HandleObject global) {
  JSContext* cx = mz->cx;
  if (!JS_IsExceptionPending(cx)) {
    return;
  }
  Capture(mz);
  uint32_t value = mz->exception.value;
  mz->exception.value = 0;
  if (!mz->microtaskReporter || !value) {
    mz_release(mz, value);
    return;
  }
  JS::RootedValue reporter(cx, Slot(mz, mz->microtaskReporter));
  if (!reporter.isObject()) {
    mz_release(mz, value);
    return;
  }
  JS::RootedValueArray<2> args(cx);
  args[0].setObject(*global);
  args[1].set(Slot(mz, value));
  mz_release(mz, value);
  JS::RootedValue rval(cx);
  if (!JS::Call(cx, JS::UndefinedHandleValue, reporter, args, &rval)) {
    JS_ClearPendingException(cx);
  }
}

// RunMicrotasks 依次排空微任务队列（JS Promise 任务与 queueMicrotask 嵌入方回调）
// 受 mz->draining 防重入保护；检测到 mz->interrupt 置位时提前中止
static void RunMicrotasks(mz_context* mz) {
  JSContext* cx = mz->cx;
  if (mz->draining) {
    return;
  }
  mz->draining = true;
  JS::Rooted<mozilla::Maybe<JS::MicroTask>> task(cx);
  JS::RootedObject global(cx);
  while (JS::HasAnyMicroTasks(cx)) {
    if (mz->interrupt.load()) {
      break;
    }
    task = JS::DequeueNextMicroTask(cx);
    if (!JS::HasAnyMicroTasks(cx)) {
      JS::JobQueueIsEmpty(cx);
    }
    if (task.get().isNothing()) {
      continue;
    }
    if (task.get()->isJS()) {
      global = task.get()->asJS().executionGlobal();
      if (!global) {
        continue;
      }
      JSAutoRealm ar(cx, global);
      if (!JS::RunJSMicroTask(cx, task)) {
        ReportMicrotask(mz, global);
      }
    } else if (task.get()->embedderValue().isObject()) {
      JS::RootedValue fn(cx, task.get()->embedderValue());
      JS::RootedObject callback(cx, &fn.toObject());
      global = JS::GetNonCCWObjectGlobal(callback);
      JSAutoRealm ar(cx, callback);
      JS::RootedValue rval(cx);
      if (!JS::Call(cx, JS::UndefinedHandleValue, fn, JS::HandleValueArray::empty(), &rval)) {
        ReportMicrotask(mz, global);
      }
    }
  }
  mz->draining = false;
}

// HostJobQueue 是使用引擎内微任务队列的宿主任务队列
class HostJobQueue : public JS::JobQueue {
 public:
  explicit HostJobQueue(mz_context* mz) : mz_(mz) {}

  bool getHostDefinedData(JSContext* cx, JS::MutableHandle<JSObject*> incumbentGlobal,
                          JS::MutableHandle<JSObject*> optionalHostDefinedData) const override {
    incumbentGlobal.set(nullptr);
    optionalHostDefinedData.set(nullptr);
    return true;
  }

  bool getHostDefinedGlobal(JSContext* cx, JS::MutableHandle<JSObject*> data) const override { return true; }

  void runJobs(JSContext* cx) override { RunMicrotasks(mz_); }

  bool isDrainingStopped() const override { return false; }

 private:
  // SavedQueue 保存调试器打断时的微任务队列
  class SavedQueue : public JS::JobQueue::SavedJobQueue {
   public:
    SavedQueue(JSContext* cx, js::UniquePtr<JS::SavedMicroTaskQueue> saved) : cx_(cx), saved_(std::move(saved)) {}
    ~SavedQueue() override { JS::RestoreMicroTaskQueue(cx_, std::move(saved_)); }

   private:
    JSContext* cx_;
    js::UniquePtr<JS::SavedMicroTaskQueue> saved_;
  };

  js::UniquePtr<SavedJobQueue> saveJobQueue(JSContext* cx) override {
    js::UniquePtr<JS::SavedMicroTaskQueue> saved = JS::SaveMicroTaskQueue(cx);
    if (!saved) {
      return nullptr;
    }
    return js::MakeUnique<SavedQueue>(cx, std::move(saved));
  }

  mz_context* mz_;
};

static void TrackRejection(JSContext* cx, bool mutedErrors, JS::HandleObject promise,
                           JS::PromiseRejectionHandlingState state, void* data) {
  auto* mz = static_cast<mz_context*>(data);
  mz->rejections.push_back(Rejection{JS::Heap<JSObject*>(promise.get()), state == JS::PromiseRejectionHandlingState::Handled});
}

static bool InterruptCallback(JSContext* cx) {
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  return !mz->interrupt.load();
}

static void IgnoreWarning(JSContext* cx, JSErrorReport* report) {}

// TrustedSource 从 TrustedScript 登记表读取对象的源码，不是 TrustedScript 时为 nullptr
static bool TrustedSource(JSContext* cx, mz_context* mz, JS::HandleValue value, JS::MutableHandleString out) {
  out.set(nullptr);
  if (!mz->trustedRegistry || !value.isObject()) {
    return true;
  }
  JS::Value regVal = Slot(mz, mz->trustedRegistry);
  if (!regVal.isObject()) {
    return true;
  }
  JS::RootedObject registry(cx, &regVal.toObject());
  JS::RootedValue entry(cx);
  if (!JS::GetWeakMapEntry(cx, registry, value, &entry)) {
    return false;
  }
  if (entry.isString()) {
    out.set(entry.toString());
  }
  return true;
}

// CodeForEvalGets 把 eval 的 TrustedScript 参数解包为源码
static bool CodeForEvalGets(JSContext* cx, JS::HandleObject code, JS::MutableHandle<JSString*> outCode) {
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  JS::RootedValue value(cx, JS::ObjectValue(*code));
  return TrustedSource(cx, mz, value, outCode);
}

// ContentSecurityPolicyAllows 校验 eval/Function 参数，在开启 Trusted Types 时仅放行 TrustedScript 与无参 Function
// 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / Realm 基础能力」
static bool ContentSecurityPolicyAllows(JSContext* cx, JS::RuntimeCode kind, JS::Handle<JSString*> codeString,
                                        JS::CompilationType compilationType,
                                        JS::Handle<JS::StackGCVector<JSString*>> parameterStrings,
                                        JS::Handle<JSString*> bodyString,
                                        JS::Handle<JS::StackGCVector<JS::Value>> parameterArgs,
                                        JS::Handle<JS::Value> bodyArg, bool* outCanCompileStrings) {
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  *outCanCompileStrings = true;
  if (!mz->blockStrings || kind != JS::RuntimeCode::JS || compilationType == JS::CompilationType::Undefined) {
    return true;
  }
  if (compilationType == JS::CompilationType::Function && parameterArgs.empty() && bodyArg.isUndefined()) {
    return true;
  }
  JS::RootedString source(cx);
  if (!TrustedSource(cx, mz, bodyArg, &source)) {
    return false;
  }
  bool allowed = source != nullptr;
  if (compilationType == JS::CompilationType::Function) {
    JS::RootedValue parameter(cx);
    for (size_t index = 0; allowed && index < parameterArgs.length(); index++) {
      parameter = parameterArgs[index];
      if (!TrustedSource(cx, mz, parameter, &source)) {
        return false;
      }
      allowed = source != nullptr;
    }
  }
  *outCanCompileStrings = allowed;
  return true;
}

static const JSSecurityCallbacks SecurityCallbacks = {ContentSecurityPolicyAllows, CodeForEvalGets, nullptr};

// StencilBuildId 是进程内 XDR 编码使用的构建标识
static bool StencilBuildId(JS::BuildIdCharVector* buildId) { return buildId->append("aistudio2api", 12); }

// kStencilCacheLimit 是进程内 XDR 编译缓存的 LRU 上限
// 依据见 aistudio/waa/waa.md「7. 上游变化定位与引擎对照 / SpiderMonkey 构建与补丁」
static constexpr size_t kStencilCacheLimit = 32;
// kHelperThreadCount 是 SpiderMonkey 后台编译与 GC 辅助线程池的上限
static constexpr size_t kHelperThreadCount = 4;

// StencilCacheEntry 是按最近使用顺序排列的 XDR 缓存条目
struct StencilCacheEntry {
  std::string key;
  std::shared_ptr<JS::TranscodeBuffer> buffer;
};

// stencilMutex 保护 stencilOrder 与 stencilIndex
static std::mutex stencilMutex;
static std::list<StencilCacheEntry> stencilOrder;
static std::unordered_map<std::string, std::list<StencilCacheEntry>::iterator> stencilIndex;

// StencilKey 返回脚本来源名、起始行号、字节长度与双 64 位摘要拼成的短键，不保存完整源码副本
static std::string StencilKey(const char* filename, uint32_t line, const char* source, size_t len) {
  uint64_t h1 = 14695981039346656037ULL;
  uint64_t h2 = 0x9e3779b97f4a7c15ULL;
  for (size_t index = 0; index < len; index++) {
    uint64_t byte = static_cast<unsigned char>(source[index]);
    h1 = (h1 ^ byte) * 1099511628211ULL;
    h2 = (h2 ^ (byte + 0x9e3779b97f4a7c15ULL + (h2 << 6) + (h2 >> 2))) * 0xbf58476d1ce4e5b9ULL;
  }
  return std::string(filename ? filename : "") + "|" + std::to_string(line) + "|" + std::to_string(len) + "|" +
         std::to_string(h1) + "|" + std::to_string(h2);
}

// HelperPool 为 SpiderMonkey 维护固定数量的常驻后台工作线程，生命周期持续至进程退出
struct HelperPool {
  std::mutex mu;
  std::condition_variable cv;
  std::deque<JS::HelperThreadTask*> queue;

  void start(size_t count) {
    for (size_t index = 0; index < count; index++) {
      std::thread([this] {
        for (;;) {
          JS::HelperThreadTask* task = nullptr;
          {
            std::unique_lock<std::mutex> lock(mu);
            cv.wait(lock, [this] { return !queue.empty(); });
            task = queue.front();
            queue.pop_front();
          }
          JS::RunHelperThreadTask(task);
        }
      }).detach();
    }
  }

  void push(JS::HelperThreadTask* task) {
    {
      std::lock_guard<std::mutex> lock(mu);
      queue.push_back(task);
    }
    cv.notify_one();
  }
};

static HelperPool* helperPool = nullptr;

static void DispatchHelperTask(JS::HelperThreadTask* task) { helperPool->push(task); }

// AsyncTaskStarted 在主线程发起后台异步任务时记录其所属 VM 编号，供完成回调前恢复对应 VM 宿主状态
static void AsyncTaskStarted(void* closure, JS::Dispatchable* dispatchable) {
  auto* mz = static_cast<mz_context*>(closure);
  std::lock_guard<std::mutex> lock(mz->dispatchMu);
  mz->dispatchableOwner[dispatchable] = mz->activeVMID.load(std::memory_order_acquire);
}

// AsyncTaskFinished 在主线程任务完成或取消时移除归属记录
static void AsyncTaskFinished(void* closure, JS::Dispatchable* dispatchable) {
  auto* mz = static_cast<mz_context*>(closure);
  std::lock_guard<std::mutex> lock(mz->dispatchMu);
  mz->dispatchableOwner.erase(dispatchable);
}

// DispatchToEventLoop 由后台辅助线程将异步任务连同所属 VM 编号入队，释放 dispatchMu 后再回调 Go 唤醒事件循环
static bool DispatchToEventLoop(void* closure, js::UniquePtr<JS::Dispatchable>&& dispatchable) {
  auto* mz = static_cast<mz_context*>(closure);
  {
    std::lock_guard<std::mutex> lock(mz->dispatchMu);
    if (mz->shuttingDown) {
      return false;
    }
    uint64_t owner = 0;
    auto it = mz->dispatchableOwner.find(dispatchable.get());
    if (it != mz->dispatchableOwner.end()) {
      owner = it->second;
    }
    mz->dispatchables.push_back(mz_context::PendingDispatchable{std::move(dispatchable), owner});
    mz->hasDispatchables.store(true, std::memory_order_release);
  }
  mzGoWakeAsync(mz->id);
  return true;
}

static bool DelayedDispatchToEventLoop(void* closure, js::UniquePtr<JS::Dispatchable>&& dispatchable, uint32_t delayMs) {
  if (delayMs == 0) {
    return DispatchToEventLoop(closure, std::move(dispatchable));
  }
  auto* mz = static_cast<mz_context*>(closure);
  {
    std::lock_guard<std::mutex> lock(mz->dispatchMu);
    if (mz->shuttingDown) {
      return false;
    }
  }
  // 极少使用的延迟异步任务（如 Atomics.waitAsync）延迟后转交事件循环线程执行
  JS::Dispatchable* raw = dispatchable.release();
  std::thread([mz, raw, delayMs]() {
    std::this_thread::sleep_for(std::chrono::milliseconds(delayMs));
    js::UniquePtr<JS::Dispatchable> task(raw);
    if (!DispatchToEventLoop(mz, std::move(task))) {
      JS::Dispatchable::ReleaseFailedTask(std::move(task));
    }
  }).detach();
  return true;
}

// DrainDispatchables 在上下文关闭阶段批量换出并中止全部待处理后台异步任务
static void DrainDispatchables(mz_context* mz, JS::Dispatchable::MaybeShuttingDown status) {
  for (;;) {
    std::deque<mz_context::PendingDispatchable> batch;
    {
      std::lock_guard<std::mutex> lock(mz->dispatchMu);
      if (mz->dispatchables.empty()) {
        mz->hasDispatchables.store(false, std::memory_order_release);
        break;
      }
      batch.swap(mz->dispatchables);
      mz->hasDispatchables.store(false, std::memory_order_release);
    }
    while (!batch.empty()) {
      auto entry = std::move(batch.front());
      batch.pop_front();
      JS::Dispatchable::Run(mz->cx, std::move(entry.task), status);
    }
  }
}

extern "C" bool mz_peek_dispatchable(mz_context* mz, uint64_t* out_vm_id) {
  if (!mz || !mz->cx || !mz->hasDispatchables.load(std::memory_order_acquire)) {
    return false;
  }
  std::lock_guard<std::mutex> lock(mz->dispatchMu);
  if (mz->dispatchables.empty()) {
    mz->hasDispatchables.store(false, std::memory_order_release);
    return false;
  }
  if (out_vm_id) {
    *out_vm_id = mz->dispatchables.front().vmID;
  }
  return true;
}

extern "C" bool mz_run_next_dispatchable(mz_context* mz, bool shutting_down) {
  if (!mz || !mz->cx) {
    return false;
  }
  js::UniquePtr<JS::Dispatchable> task;
  {
    std::lock_guard<std::mutex> lock(mz->dispatchMu);
    if (mz->dispatchables.empty()) {
      mz->hasDispatchables.store(false, std::memory_order_release);
      return false;
    }
    task = std::move(mz->dispatchables.front().task);
    mz->dispatchables.pop_front();
    if (mz->dispatchables.empty()) {
      mz->hasDispatchables.store(false, std::memory_order_release);
    }
  }
  auto status = shutting_down ? JS::Dispatchable::ShuttingDown : JS::Dispatchable::NotShuttingDown;
  JS::Dispatchable::Run(mz->cx, std::move(task), status);
  if (!shutting_down) {
    RunMicrotasks(mz);
    JS::ClearKeptObjects(mz->cx);
  }
  return true;
}

extern "C" const char* mz_init(void) {
  JS::SetProcessBuildIdOp(StencilBuildId);
  const char* err = JS_InitWithFailureDiagnostic();
  if (!err) {
    helperPool = new HelperPool();
    helperPool->start(kHelperThreadCount);
    JS::SetHelperThreadTaskCallback(DispatchHelperTask, kHelperThreadCount, 512 * 1024);
  }
  return err;
}

// selfHostedMutex 保护进程内复用的自托管脚本编码缓存，生命周期持续至进程退出
static std::mutex selfHostedMutex;
static std::vector<uint8_t> selfHostedCache;

static bool WriteSelfHostedCache(JSContext*, JS::SelfHostedCache cache) {
  selfHostedCache.assign(cache.begin(), cache.end());
  return true;
}

extern "C" mz_context* mz_context_new(uintptr_t id, uint32_t heap_bytes, size_t stack_quota, const char* locale) {
  JSContext* cx = JS_NewContext(heap_bytes ? heap_bytes : JS::DefaultHeapMaxBytes);
  if (!cx) {
    return nullptr;
  }
  auto* mz = new mz_context();
  mz->cx = cx;
  mz->id = id;
  JS_SetContextPrivate(cx, mz);
  if (stack_quota) {
    JS_SetNativeStackQuota(cx, JS::NativeStackSize(stack_quota));
  }
  bool selfHostedOK = false;
  {
    std::lock_guard<std::mutex> lock(selfHostedMutex);
    if (selfHostedCache.empty()) {
      selfHostedOK = JS::InitSelfHostedCode(cx, nullptr, WriteSelfHostedCache);
    } else {
      selfHostedOK =
          JS::InitSelfHostedCode(cx, JS::SelfHostedCache(selfHostedCache.data(), selfHostedCache.size()), nullptr);
    }
  }
  if (!selfHostedOK) {
    JS_DestroyContext(cx);
    delete mz;
    return nullptr;
  }
  mz->jobQueue = new HostJobQueue(mz);
  JS::SetJobQueue(cx, mz->jobQueue);
  JS::InitAsyncTaskCallbacks(cx, DispatchToEventLoop, DelayedDispatchToEventLoop, AsyncTaskStarted, AsyncTaskFinished, mz);
  JS::SetPromiseRejectionTrackerCallback(cx, TrackRejection, mz);
  JS_AddInterruptCallback(cx, InterruptCallback);
  JS_AddExtraGCRootsTracer(cx, TraceRoots, mz);
  JS::SetWarningReporter(cx, IgnoreWarning);
  JS_SetSecurityCallbacks(cx, &SecurityCallbacks);
  JS::ContextOptionsRef(cx).setAsyncStackCaptureDebuggeeOnly(true);
  // nursery 与空 chunk 参数依据见 aistudio/waa/waa.md「6. 生命周期、运行数据与失败处理 / VM 生命周期」
  JS_SetGCParameter(cx, JSGC_MIN_NURSERY_BYTES, 64 * 1024);
  JS_SetGCParameter(cx, JSGC_MAX_NURSERY_BYTES, 4 * 1024 * 1024);
  JS_SetGCParameter(cx, JSGC_MIN_EMPTY_CHUNK_COUNT, 0);
  if (locale && *locale) {
    JS_SetDefaultLocale(JS_GetRuntime(cx), locale);
  }
  return mz;
}

// mz_context_free 须按顺序执行：置位关闭并排空异步任务 -> 清空根表并移除 GC Tracer -> 销毁上下文与队列
extern "C" void mz_context_free(mz_context* mz) {
  if (!mz) {
    return;
  }
  {
    std::lock_guard<std::mutex> lock(mz->dispatchMu);
    mz->shuttingDown = true;
  }
  DrainDispatchables(mz, JS::Dispatchable::ShuttingDown);
  JS::ShutdownAsyncTasks(mz->cx);
  {
    std::lock_guard<std::mutex> lock(mz->dispatchMu);
    mz->dispatchableOwner.clear();
  }
  for (auto& slot : mz->slots) {
    slot = JS::UndefinedValue();
  }
  for (auto& rejection : mz->rejections) {
    rejection.promise = nullptr;
  }
  JS_RemoveExtraGCRootsTracer(mz->cx, TraceRoots, mz);
  mz->slots.clear();
  mz->rejections.clear();
  JS_DestroyContext(mz->cx);
  delete mz->jobQueue;
  delete mz;
}

extern "C" void mz_set_locale(mz_context* mz, const char* locale) {
  mozjs_set_camou_locale(locale);
  if (mz && mz->cx) {
    if (locale && *locale) {
      JS_SetDefaultLocale(JS_GetRuntime(mz->cx), locale);
    } else {
      JS_ResetDefaultLocale(JS_GetRuntime(mz->cx));
    }
  }
}

extern "C" uint32_t mz_global_new(mz_context* mz, uint32_t same, const char* timezone, const char* locale) {
  JSContext* cx = mz->cx;
  JS::RealmOptions options;
  // 按非跨源隔离页面隐藏 SharedArrayBuffer 构造器，并开启 PreserveJitCode 以在常规 GC 中保留 JIT 代码
  options.creationOptions().setSharedMemoryAndAtomicsEnabled(true).setDefineSharedArrayBufferConstructor(false).setPreserveJitCode(true);
  if (same) {
    options.creationOptions().setExistingCompartment(&Slot(mz, same).toObject());
  } else {
    options.creationOptions().setNewCompartmentAndZone();
  }
  if (timezone && *timezone) {
    options.behaviors().setTimeZoneOverride(timezone);
  }
  if (locale && *locale) {
    options.behaviors().setLocaleOverride(locale);
  }
  mz_clock_realm(options);
  JS::RootedObject global(cx, JS_NewGlobalObject(cx, &WindowClass, nullptr, JS::DontFireOnNewGlobalHook, options));
  if (!global) {
    Capture(mz);
    return 0;
  }
  JSAutoRealm ar(cx, global);
  JS_FireOnNewGlobalObject(cx, global);
  return Keep(mz, JS::ObjectValue(*global));
}

extern "C" void mz_set_non_live(mz_context* mz, uint32_t global) {
  JS::Value val = Slot(mz, global);
  if (!val.isObject()) {
    return;
  }
  JSObject* obj = &val.toObject();
  if (JS::GetClass(obj) == &WindowClass) {
    ClearWindowSlots(obj);
  }
  if (JS::Realm* realm = JS::GetObjectRealmOrNull(obj)) {
    JS::SetRealmNonLive(realm);
  }
}

extern "C" void mz_set_anchor_global(mz_context* mz, uint32_t global) {
  if (mz) {
    mz->anchorGlobal = global;
  }
}

extern "C" void mz_set_active_vm(mz_context* mz, uint64_t vm_id) {
  mz->interrupt.store(false, std::memory_order_relaxed);
  mz->activeVMID.store(vm_id, std::memory_order_release);
}

extern "C" void mz_clear_interrupt(mz_context* mz) {
  mz->interrupt.store(false, std::memory_order_relaxed);
}

extern "C" void mz_request_interrupt_vm(mz_context* mz, uint64_t vm_id) {
  if (vm_id == 0 || mz->activeVMID.load(std::memory_order_acquire) == vm_id) {
    mz->interrupt.store(true, std::memory_order_release);
    JS_RequestInterruptCallback(mz->cx);
  }
}

extern "C" void mz_clear_rejections(mz_context* mz) {
  for (auto& rejection : mz->rejections) {
    rejection.promise = nullptr;
  }
  mz->rejections.clear();
}

extern "C" void mz_release(mz_context* mz, uint32_t handle) {
  if (handle == 0 || handle > mz->slots.size()) {
    return;
  }
  mz->slots[handle - 1] = JS::UndefinedValue();
  mz->freeSlots.push_back(handle - 1);
}

extern "C" void mz_free(void* pointer) { free(pointer); }

extern "C" void mz_clear_kept_objects(mz_context* mz) { JS::ClearKeptObjects(mz->cx); }

extern "C" bool mz_evaluate(mz_context* mz, uint32_t global, const char* source, size_t len, const char* filename,
                            uint32_t line, mz_value* out) {
  JSContext* cx = mz->cx;
  JS::RootedObject target(cx, &Slot(mz, global).toObject());
  JSAutoRealm ar(cx, target);
  JS::CompileOptions options(cx);
  options.setFileAndLine(filename, line).setIsRunOnce(true);
  JS::SourceText<mozilla::Utf8Unit> text;
  JS::RootedValue rval(cx);
  std::string key = StencilKey(filename, line, source, len);
  std::shared_ptr<JS::TranscodeBuffer> cached;
  {
    std::lock_guard<std::mutex> lock(stencilMutex);
    auto found = stencilIndex.find(key);
    if (found != stencilIndex.end()) {
      stencilOrder.splice(stencilOrder.begin(), stencilOrder, found->second);
      cached = found->second->buffer;
    }
  }
  RefPtr<JS::Stencil> stencil;
  if (cached) {
    JS::DecodeOptions decode(options);
    JS::TranscodeRange range(cached->begin(), cached->length());
    JS::Stencil* decoded = nullptr;
    if (JS::DecodeStencil(cx, decode, range, &decoded) != JS::TranscodeResult::Ok) {
      Capture(mz);
      return false;
    }
    stencil = already_AddRefed<JS::Stencil>(decoded);
  } else {
    if (!text.init(cx, source, len, JS::SourceOwnership::Borrowed)) {
      Capture(mz);
      return false;
    }
    stencil = JS::CompileGlobalScriptToStencil(cx, options, text);
    if (!stencil) {
      Capture(mz);
      return false;
    }
    auto buffer = std::make_shared<JS::TranscodeBuffer>();
    if (JS::EncodeStencil(cx, stencil, *buffer) == JS::TranscodeResult::Ok) {
      std::lock_guard<std::mutex> lock(stencilMutex);
      auto found = stencilIndex.find(key);
      if (found != stencilIndex.end()) {
        found->second->buffer = buffer;
        stencilOrder.splice(stencilOrder.begin(), stencilOrder, found->second);
      } else {
        stencilOrder.push_front(StencilCacheEntry{key, buffer});
        stencilIndex[key] = stencilOrder.begin();
        while (stencilOrder.size() > kStencilCacheLimit) {
          stencilIndex.erase(stencilOrder.back().key);
          stencilOrder.pop_back();
        }
      }
    }
  }
  JS::InstantiateOptions instantiate(options);
  JS::RootedScript script(cx, JS::InstantiateGlobalStencil(cx, instantiate, stencil));
  if (!script || !JS_ExecuteScript(cx, script, &rval) || !FromJS(mz, cx, rval, out)) {
    Capture(mz);
    return false;
  }
  return true;
}

extern "C" bool mz_call_function(mz_context* mz, uint32_t fn, uint32_t thisv, const mz_value* args, int argc,
                                 mz_value* out) {
  JSContext* cx = mz->cx;
  JS::RootedValue callee(cx, Slot(mz, fn));
  if (!callee.isObject()) {
    if (mz->exception.value) {
      mz_release(mz, mz->exception.value);
    }
    mz->exception = CapturedException();
    mz->exception.present = true;
    mz->exception.message = "callee is not an object";
    return false;
  }
  JS::RootedObject calleeObject(cx, &callee.toObject());
  JSAutoRealm ar(cx, calleeObject);
  JS::RootedValueVector argv(cx);
  JS::RootedValue item(cx);
  for (int index = 0; index < argc; index++) {
    if (!ToJS(mz, cx, args[index], &item) || !argv.append(item)) {
      Capture(mz);
      return false;
    }
  }
  JS::RootedValue self(cx, Slot(mz, thisv));
  JS::RootedValue rval(cx);
  if (!JS_WrapValue(cx, &self) || !JS::Call(cx, self, callee, argv, &rval) || !FromJS(mz, cx, rval, out)) {
    Capture(mz);
    return false;
  }
  return true;
}

extern "C" bool mz_get_property(mz_context* mz, uint32_t object, const char* name, mz_value* out) {
  JSContext* cx = mz->cx;
  JS::RootedObject target(cx, &Slot(mz, object).toObject());
  JSAutoRealm ar(cx, target);
  JS::RootedValue value(cx);
  if (!JS_GetProperty(cx, target, name, &value) || !FromJS(mz, cx, value, out)) {
    Capture(mz);
    return false;
  }
  return true;
}

extern "C" bool mz_set_property(mz_context* mz, uint32_t object, const char* name, const mz_value* value) {
  JSContext* cx = mz->cx;
  JS::RootedObject target(cx, &Slot(mz, object).toObject());
  JSAutoRealm ar(cx, target);
  JS::RootedValue item(cx);
  if (!ToJS(mz, cx, *value, &item) || !JS_SetProperty(cx, target, name, item)) {
    Capture(mz);
    return false;
  }
  return true;
}

extern "C" uint32_t mz_new_object(mz_context* mz, uint32_t global) {
  JSContext* cx = mz->cx;
  JS::RootedObject target(cx, &Slot(mz, global).toObject());
  JSAutoRealm ar(cx, target);
  JSObject* object = JS_NewPlainObject(cx);
  if (!object) {
    Capture(mz);
    return 0;
  }
  return Keep(mz, JS::ObjectValue(*object));
}

extern "C" bool mz_parse_json(mz_context* mz, uint32_t global, const char* json, size_t len, mz_value* out) {
  JSContext* cx = mz->cx;
  JS::RootedObject target(cx, &Slot(mz, global).toObject());
  JSAutoRealm ar(cx, target);
  JS::RootedString text(cx, JS_NewStringCopyUTF8N(cx, JS::UTF8Chars(json, len)));
  JS::RootedValue value(cx);
  if (!text || !JS_ParseJSON(cx, text, &value) || !FromJS(mz, cx, value, out)) {
    Capture(mz);
    return false;
  }
  return true;
}

// GoTrampoline 把原生调用转给 Go，函数保留槽 0 为 Go 原生函数编号
static bool GoTrampoline(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  int32_t native = js::GetFunctionNativeReserved(&args.callee(), 0).toInt32();
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  mz_call call{cx, &args, mz};
  args.rval().setUndefined();
  return mzGoNative(mz->id, native, &call);
}

extern "C" uint32_t mz_new_function(mz_context* mz, uint32_t global, const char* name, uint32_t nargs, int32_t native) {
  JSContext* cx = mz->cx;
  JS::RootedObject target(cx, &Slot(mz, global).toObject());
  JSAutoRealm ar(cx, target);
  JSFunction* fn = js::NewFunctionWithReserved(cx, GoTrampoline, nargs, 0, name);
  if (!fn) {
    Capture(mz);
    return 0;
  }
  js::SetFunctionNativeReserved(JS_GetFunctionObject(fn), 0, JS::Int32Value(native));
  return Keep(mz, JS::ObjectValue(*JS_GetFunctionObject(fn)));
}

extern "C" void mz_set_trusted_types(mz_context* mz, uint32_t registry, bool block_strings) {
  mz->trustedRegistry = registry;
  mz->blockStrings = block_strings;
}

extern "C" bool mz_call_arg(mz_call* call, uint32_t index, mz_value* out) {
  return FromJS(call->mz, call->cx, call->args->get(index), out);
}

extern "C" bool mz_call_arg_bytes(mz_call* call, uint32_t index, uint8_t** data, size_t* len) {
  JS::HandleValue value = call->args->get(index);
  *data = nullptr;
  *len = 0;
  if (!value.isObject()) {
    return false;
  }
  JSObject* object = js::CheckedUnwrapStatic(&value.toObject());
  if (!object) {
    return false;
  }
  if (JS::IsArrayBufferObject(object)) {
    size_t length = 0;
    bool shared = false;
    uint8_t* bytes = nullptr;
    JS::GetArrayBufferLengthAndData(object, &length, &shared, &bytes);
    *data = static_cast<uint8_t*>(malloc(length ? length : 1));
    if (length) {
      memcpy(*data, bytes, length);
    }
    *len = length;
    return true;
  }
  if (JS_IsArrayBufferViewObject(object)) {
    size_t length = JS_GetArrayBufferViewByteLength(object);
    *data = static_cast<uint8_t*>(malloc(length ? length : 1));
    bool shared = false;
    JS::AutoCheckCannotGC nogc;
    void* bytes = JS_GetArrayBufferViewData(object, &shared, nogc);
    if (length) {
      memcpy(*data, bytes, length);
    }
    *len = length;
    return true;
  }
  return false;
}

extern "C" bool mz_call_return(mz_call* call, const mz_value* value) {
  JS::RootedValue item(call->cx);
  if (!ToJS(call->mz, call->cx, *value, &item)) {
    return false;
  }
  call->args->rval().set(item);
  return true;
}

extern "C" bool mz_call_return_bytes(mz_call* call, const uint8_t* data, size_t len) {
  JSContext* cx = call->cx;
  JSObject* buffer;
  if (len == 0) {
    buffer = JS::NewArrayBuffer(cx, 0);
  } else {
    void* contents = JS_malloc(cx, len);
    if (!contents) {
      return false;
    }
    memcpy(contents, data, len);
    buffer = JS::NewArrayBufferWithContents(cx, len, mozilla::UniquePtr<void, JS::FreePolicy>(contents));
  }
  if (!buffer) {
    return false;
  }
  call->args->rval().setObject(*buffer);
  return true;
}

extern "C" void mz_call_throw(mz_call* call, const char* type, const char* message) {
  ThrowNamed(call->cx, type, message, nullptr);
}

extern "C" bool mz_take_exception(mz_context* mz, mz_exception* out) {
  memset(out, 0, sizeof(*out));
  CapturedException& captured = mz->exception;
  if (!captured.present) {
    return false;
  }
  out->message = CopyString(captured.message.data(), captured.message.size());
  out->stack = CopyString(captured.stack.data(), captured.stack.size());
  out->filename = CopyString(captured.filename.data(), captured.filename.size());
  out->line = captured.line;
  out->column = captured.column;
  out->value = captured.value;
  captured = CapturedException();
  return true;
}

extern "C" void mz_set_throw_location(mz_context* mz, const char* filename, uint32_t line, uint32_t column) {
  mz->throwFile = filename ? filename : "";
  mz->throwLine = line;
  mz->throwColumn = column;
}

extern "C" void mz_run_jobs(mz_context* mz) {
  RunMicrotasks(mz);
  JS::ClearKeptObjects(mz->cx);
}

extern "C" void mz_set_microtask_reporter(mz_context* mz, uint32_t report) { mz->microtaskReporter = report; }

extern "C" bool mz_flush_rejections(mz_context* mz, uint32_t fn) {
  if (mz->rejections.empty()) {
    return true;
  }
  JSContext* cx = mz->cx;
  JS::RootedObjectVector promises(cx);
  std::vector<bool> handled;
  for (auto& rejection : mz->rejections) {
    if (!promises.append(rejection.promise.get())) {
      return false;
    }
    handled.push_back(rejection.handled);
  }
  for (auto& rejection : mz->rejections) {
    rejection.promise = nullptr;
  }
  mz->rejections.clear();
  JS::RootedValue callee(cx, Slot(mz, fn));
  JS::RootedObject calleeObject(cx, &callee.toObject());
  JSAutoRealm ar(cx, calleeObject);
  JS::RootedValueArray<3> args(cx);
  JS::RootedValue rval(cx);
  for (size_t index = 0; index < promises.length(); index++) {
    args[0].setObject(*promises[index]);
    args[1].setBoolean(handled[index]);
    args[2].setObject(*JS::GetNonCCWObjectGlobal(promises[index]));
    if (!JS_WrapValue(cx, args[0]) || !JS_WrapValue(cx, args[2]) ||
        !JS::Call(cx, JS::UndefinedHandleValue, callee, args, &rval)) {
      Capture(mz);
      return false;
    }
  }
  return true;
}

extern "C" bool mz_after_task(mz_context* mz, uint32_t track, uint32_t notify) {
  bool ok = true;
  if (track && !mz->rejections.empty()) {
    if (!mz_flush_rejections(mz, track)) {
      ok = false;
    } else if (notify) {
      JSContext* cx = mz->cx;
      JS::RootedValue callee(cx, Slot(mz, notify));
      if (callee.isObject()) {
        JS::RootedObject calleeObject(cx, &callee.toObject());
        JSAutoRealm ar(cx, calleeObject);
        JS::RootedValue rval(cx);
        if (!JS::Call(cx, JS::UndefinedHandleValue, callee, JS::HandleValueArray::empty(), &rval)) {
          Capture(mz);
          ok = false;
        } else {
          RunMicrotasks(mz);
        }
      }
    }
  }
  JS::ClearKeptObjects(mz->cx);
  return ok;
}

extern "C" bool mz_run_timed_call(mz_context* mz, double started, double pace, double limit, uint32_t fn,
                                  uint32_t thisv, const mz_value* args, int argc, uint32_t track, uint32_t notify,
                                  mz_value* out, double* clock_end) {
  mz_set_clock(started, pace, limit);
  mz_value ignored{};
  bool ok = mz_call_function(mz, fn, thisv, args, argc, out ? out : &ignored);
  if (!out && ignored.kind == MZ_HANDLE && ignored.handle != 0) {
    mz_release(mz, ignored.handle);
  } else if (!out && ignored.kind == MZ_STRING && ignored.str != nullptr) {
    free(ignored.str);
  }
  mz_run_jobs(mz);
  if (!mz_after_task(mz, track, notify) && ok) {
    ok = false;
  }
  if (clock_end) {
    *clock_end = mz_clock();
  }
  return ok;
}

extern "C" bool mz_run_snapshot(mz_context* mz, double started, double pace, double limit, uint32_t runner,
                                uint32_t snapshot_fn, const char* digest, size_t digest_len, bool has_digest,
                                uint32_t deliver, double id, uint32_t track, uint32_t notify,
                                mz_snapshot_result* out) {
  memset(out, 0, sizeof(*out));
  mz_set_clock(started, pace, limit);
  double cpuStart = mz_cpu();
  JSContext* cx = mz->cx;
  JS::RootedValue runnerVal(cx, Slot(mz, runner));
  if (!runnerVal.isObject()) {
    Capture(mz);
    out->clock_end = mz_clock();
    out->cpu_ms = mz_cpu() - cpuStart;
    return false;
  }
  JS::RootedObject runnerObj(cx, &runnerVal.toObject());
  JSAutoRealm ar(cx, runnerObj);
  JS::RootedValueArray<4> argv(cx);
  argv[0].set(Slot(mz, snapshot_fn));
  if (!JS_WrapValue(cx, argv[0])) {
    Capture(mz);
    out->clock_end = mz_clock();
    out->cpu_ms = mz_cpu() - cpuStart;
    return false;
  }
  if (has_digest) {
    JSString* dstr = JS_NewStringCopyUTF8N(cx, JS::UTF8Chars(digest, digest_len));
    if (!dstr) {
      Capture(mz);
      out->clock_end = mz_clock();
      out->cpu_ms = mz_cpu() - cpuStart;
      return false;
    }
    argv[1].setString(dstr);
  } else {
    argv[1].setUndefined();
  }
  argv[2].set(Slot(mz, deliver));
  if (!JS_WrapValue(cx, argv[2])) {
    Capture(mz);
    out->clock_end = mz_clock();
    out->cpu_ms = mz_cpu() - cpuStart;
    return false;
  }
  argv[3].setNumber(id);
  JS::RootedValue boxVal(cx);
  if (!JS::Call(cx, JS::UndefinedHandleValue, runnerVal, argv, &boxVal)) {
    Capture(mz);
    mz_run_jobs(mz);
    mz_after_task(mz, track, notify);
    out->clock_end = mz_clock();
    out->cpu_ms = mz_cpu() - cpuStart;
    return false;
  }
  mz_run_jobs(mz);
  out->cpu_ms = mz_cpu() - cpuStart;
  if (boxVal.isObject()) {
    JS::RootedObject box(cx, &boxVal.toObject());
    JS::RootedValue doneVal(cx);
    if (JS_GetProperty(cx, box, "done", &doneVal) && JS::ToBoolean(doneVal)) {
      JS::RootedValue val(cx);
      if (JS_GetProperty(cx, box, "value", &val) && val.isString()) {
        JSLinearString* linear = JS_EnsureLinearString(cx, val.toString());
        if (linear) {
          out->proof_len = JS::GetDeflatedUTF8StringLength(linear);
          out->proof = static_cast<char*>(malloc(out->proof_len + 1));
          JS::DeflateStringToUTF8Buffer(linear, mozilla::Span(out->proof, out->proof_len));
          out->proof[out->proof_len] = 0;
          out->done = true;
        }
      }
    } else {
      // 同步微任务内未产出结果时标记 box.async，通知回调改经 deliver 异步回传
      JS::RootedValue asyncVal(cx, JS::BooleanValue(true));
      JS_SetProperty(cx, box, "async", asyncVal);
      out->done = false;
    }
  }
  if (!mz_after_task(mz, track, notify)) {
    JS_ClearPendingException(cx);
  }
  out->clock_end = mz_clock();
  return true;
}

extern "C" void mz_request_interrupt(mz_context* mz) {
  mz->interrupt.store(true);
  JS_RequestInterruptCallback(mz->cx);
}

extern "C" double mz_now(void) {
  auto elapsed = std::chrono::steady_clock::now().time_since_epoch();
  return double(std::chrono::duration_cast<std::chrono::microseconds>(elapsed).count()) / 1000.0;
}

extern "C" void mz_gc(mz_context* mz, bool shrink) {
  JS::PrepareForFullGC(mz->cx);
  JS::NonIncrementalGC(mz->cx, shrink ? JS::GCOptions::Shrink : JS::GCOptions::Normal, JS::GCReason::API);
}

extern "C" void mz_maybe_gc(mz_context* mz) { JS_MaybeGC(mz->cx); }

extern "C" size_t mz_thread_stack_size(void) {
#ifdef _WIN32
  ULONG_PTR low = 0, high = 0;
  GetCurrentThreadStackLimits(&low, &high);
  return size_t(high - low);
#elif defined(__APPLE__)
  return pthread_get_stacksize_np(pthread_self());
#else
  pthread_attr_t attr;
  size_t size = 0;
  void* base = nullptr;
  if (pthread_getattr_np(pthread_self(), &attr) == 0) {
    pthread_attr_getstack(&attr, &base, &size);
    pthread_attr_destroy(&attr);
  }
  return size;
#endif
}

// HostNow 返回本线程由线程 CPU 时间驱动的 VM 时钟毫秒数（mz_clock）
static bool HostNow(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  args.rval().setDouble(mz_clock());
  return true;
}

// HostTaskStarted 返回本线程当前任务开始时的 VM 时钟毫秒数
static bool HostTaskStarted(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  args.rval().setDouble(mz_clock_task());
  return true;
}

// KindName 按内部类返回对象种类名
static const char* KindName(JSContext* cx, JS::HandleObject object, std::string* className) {
  if (js::IsScriptedProxy(object)) {
    return "Proxy";
  }
  bool isArray = false;
  if (JS::IsArrayObject(cx, object, &isArray) && isArray) {
    return "Array";
  }
  if (JS::IsArrayBufferObject(object)) {
    return "ArrayBuffer";
  }
  if (JS_IsTypedArrayObject(object)) {
    return "TypedArray";
  }
  if (JS_IsArrayBufferViewObject(object)) {
    return "DataView";
  }
  if (JS::IsWeakMapObject(object)) {
    return "WeakMap";
  }
  js::ESClass cls = js::ESClass::Other;
  if (!JS::GetBuiltinClass(cx, object, &cls)) {
    JS_ClearPendingException(cx);
  }
  switch (cls) {
    case js::ESClass::Map: return "Map";
    case js::ESClass::Set: return "Set";
    case js::ESClass::Date: return "Date";
    case js::ESClass::RegExp: return "RegExp";
    case js::ESClass::Error: return "Error";
    case js::ESClass::Promise: return "Promise";
    case js::ESClass::Arguments: return "Arguments";
    case js::ESClass::String: return "String";
    case js::ESClass::Boolean: return "Boolean";
    case js::ESClass::Number: return "Number";
    case js::ESClass::BigInt: return "BigInt";
    case js::ESClass::Function: return "Function";
    default: break;
  }
  if (JS::IsCallable(object)) {
    return "Function";
  }
  const char* name = JS::GetClass(object)->name;
  if (strcmp(name, "WeakSet") == 0 || strcmp(name, "Symbol") == 0) {
    return name;
  }
  if (strstr(name, "Iterator") || strstr(name, "Generator")) {
    className->assign(name);
    return className->c_str();
  }
  return "Object";
}

// HostKindOf 返回值的内部种类，原始值为空串
static bool HostKindOf(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  const char* kind = "";
  std::string className;
  if (args.get(0).isObject()) {
    JS::RootedObject object(cx, &args[0].toObject());
    kind = KindName(cx, object, &className);
  }
  JSString* str = JS_NewStringCopyZ(cx, kind);
  if (!str) {
    return false;
  }
  args.rval().setString(str);
  return true;
}

// HostThrowLocation 返回最近一次记录的抛出位置 [文件, 行, 列]
static bool HostThrowLocation(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  JS::RootedValueArray<3> items(cx);
  JSString* file = JS_NewStringCopyUTF8N(cx, JS::UTF8Chars(mz->throwFile.data(), mz->throwFile.size()));
  if (!file) {
    return false;
  }
  items[0].setString(file);
  items[1].setNumber(mz->throwLine);
  items[2].setNumber(mz->throwColumn);
  JSObject* array = JS::NewArrayObject(cx, items);
  if (!array) {
    return false;
  }
  args.rval().setObject(*array);
  return true;
}

// HostCallListener 调用事件监听器：宿主派发且 JS 栈清空时按 HTML clean up after running script 执行微任务检查点；异常离开回调时保存来源位置
static bool HostCallListener(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  bool checkpoint = argc > 0 && JS::ToBoolean(args[0]);
  bool ok = false;
  {
    ScopedDepth listenerGuard(&mz->listenerDepth, true);
    ok = JS::Call(cx, args.get(2), args.get(1), JS::HandleValueArray::subarray(args, 3, argc > 3 ? argc - 3 : 0), args.rval());
  }
  if (ok) {
    if (checkpoint && mz->listenerDepth == 0 && mz->scriptDispatchDepth == 0 && !mz->draining && JS::HasAnyMicroTasks(cx)) {
      RunMicrotasks(mz);
      if (mz->interrupt.load()) {
        return false;
      }
    }
    return true;
  }
  JS::ExceptionStack stack(cx);
  if (!JS::GetPendingExceptionStack(cx, &stack)) {
    return false;
  }
  JS::RootedObject frame(cx, stack.stack());
  FrameLocation(cx, frame, &mz->throwFile, &mz->throwLine, &mz->throwColumn);
  if (mz->throwFile.empty()) {
    JS::AutoFilename filename;
    JS::ColumnNumberOneOrigin column;
    JS::DescribeScriptedCaller(&filename, cx, &mz->throwLine, &column);
    mz->throwColumn = column.oneOriginValue();
    if (filename.get()) {
      mz->throwFile = filename.get();
    }
  }
  return false;
}

// HostMicrotaskCheckpoint 在监听器异常上报完毕且 JS 调用栈为空时执行微任务检查点
static bool HostMicrotaskCheckpoint(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  auto* mz = static_cast<mz_context*>(JS_GetContextPrivate(cx));
  if (mz->listenerDepth == 0 && mz->scriptDispatchDepth == 0 && !mz->draining && JS::HasAnyMicroTasks(cx)) {
    RunMicrotasks(mz);
    if (mz->interrupt.load()) {
      return false;
    }
  }
  args.rval().setUndefined();
  return true;
}

// HostIncumbent 返回调用栈上最近一帧非 self-hosted 脚本所属 Realm 的全局对象
// 依据见 aistudio/waa/waa.md「7. 上游变化定位与引擎对照 / SpiderMonkey 构建与补丁」
static bool HostIncumbent(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JS::RootedObject global(cx, JS::GetScriptedCallerGlobal(cx));
  if (!global) {
    args.rval().setUndefined();
    return true;
  }
  args.rval().setObject(*global);
  return JS_WrapValue(cx, args.rval());
}

static bool QueueMicrotask(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  if (argc < 1) {
    return ThrowNamed(cx, "TypeError", "Window.queueMicrotask: At least 1 argument required, but only 0 passed", nullptr);
  }
  if (!args[0].isObject() || !JS::IsCallable(&args[0].toObject())) {
    return ThrowNamed(cx, "TypeError", "Window.queueMicrotask: Argument 1 is not callable.", nullptr);
  }
  JS::JobQueueMayNotBeEmpty(cx);
  if (!JS::EnqueueMicroTask(cx, JS::MicroTask::FromEmbedderValue(args[0]))) {
    return false;
  }
  args.rval().setUndefined();
  return true;
}

static const char Base64Alphabet[] = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

static bool InvalidCharacter(JSContext* cx) {
  return ThrowNamed(cx, "DOMException", "String contains an invalid character", "InvalidCharacterError");
}

// ArgumentChars 把第一个参数按 DOMString 转为 UTF-16 码元
static bool ArgumentChars(JSContext* cx, JS::CallArgs& args, const char* method, std::u16string* out) {
  if (args.length() < 1) {
    std::string message = std::string("Window.") + method + ": At least 1 argument required, but only 0 passed";
    return ThrowNamed(cx, "TypeError", message.c_str(), nullptr);
  }
  JS::RootedString str(cx, JS::ToString(cx, args[0]));
  if (!str) {
    return false;
  }
  size_t length = JS_GetStringLength(str);
  out->resize(length);
  return length == 0 || JS_CopyStringChars(cx, mozilla::Range<char16_t>(out->data(), length), str);
}

static bool Btoa(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  std::u16string input;
  if (!ArgumentChars(cx, args, "btoa", &input)) {
    return false;
  }
  std::string output;
  output.reserve((input.size() + 2) / 3 * 4);
  for (size_t index = 0; index < input.size(); index += 3) {
    uint32_t chunk = 0;
    size_t count = std::min<size_t>(3, input.size() - index);
    for (size_t offset = 0; offset < 3; offset++) {
      char16_t unit = offset < count ? input[index + offset] : 0;
      if (unit > 0xff) {
        return InvalidCharacter(cx);
      }
      chunk = (chunk << 8) | unit;
    }
    output.push_back(Base64Alphabet[(chunk >> 18) & 63]);
    output.push_back(Base64Alphabet[(chunk >> 12) & 63]);
    output.push_back(count > 1 ? Base64Alphabet[(chunk >> 6) & 63] : '=');
    output.push_back(count > 2 ? Base64Alphabet[chunk & 63] : '=');
  }
  JSString* str = JS_NewStringCopyN(cx, output.data(), output.size());
  if (!str) {
    return false;
  }
  args.rval().setString(str);
  return true;
}

// Atob 按 WHATWG forgiving-base64 解码实现 Window.atob
static bool Atob(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  std::u16string input;
  if (!ArgumentChars(cx, args, "atob", &input)) {
    return false;
  }
  std::u16string data;
  for (char16_t unit : input) {
    if (unit != ' ' && unit != '\t' && unit != '\n' && unit != '\f' && unit != '\r') {
      data.push_back(unit);
    }
  }
  if (data.size() % 4 == 0 && !data.empty() && data.back() == '=') {
    data.pop_back();
    if (!data.empty() && data.back() == '=') {
      data.pop_back();
    }
  }
  if (data.size() % 4 == 1) {
    return InvalidCharacter(cx);
  }
  std::string output;
  uint32_t buffer = 0;
  int bits = 0;
  for (char16_t unit : data) {
    const char* found = unit < 128 && unit ? strchr(Base64Alphabet, char(unit)) : nullptr;
    if (!found) {
      return InvalidCharacter(cx);
    }
    buffer = (buffer << 6) | uint32_t(found - Base64Alphabet);
    bits += 6;
    if (bits >= 8) {
      bits -= 8;
      output.push_back(char((buffer >> bits) & 0xff));
    }
  }
  JSString* str = JS_NewStringCopyN(cx, output.data(), output.size());
  if (!str) {
    return false;
  }
  args.rval().setString(str);
  return true;
}

// HostPromiseResult 返回已敲定 Promise 的内部结果值，非 Promise 值返回 undefined
static bool HostPromiseResult(JSContext* cx, unsigned argc, JS::Value* vp) {
  JS::CallArgs args = JS::CallArgsFromVp(argc, vp);
  JS::RootedObject promise(cx, args.get(0).isObject() ? &args[0].toObject() : nullptr);
  if (!promise || !JS::IsPromiseObject(promise)) {
    args.rval().setUndefined();
    return true;
  }
  args.rval().set(JS::GetPromiseResult(promise));
  return JS_WrapValue(cx, args.rval());
}

extern "C" bool mz_install_host_natives(mz_context* mz, uint32_t target) {
  JSContext* cx = mz->cx;
  JS::RootedObject object(cx, &Slot(mz, target).toObject());
  JSAutoRealm ar(cx, object);
  if (!JS_DefineFunction(cx, object, "now", HostNow, 0, 0) || !JS_DefineFunction(cx, object, "taskStarted", HostTaskStarted, 0, 0) ||
      !JS_DefineFunction(cx, object, "kindOf", HostKindOf, 1, 0) ||
      !JS_DefineFunction(cx, object, "throwLocation", HostThrowLocation, 0, 0) ||
      !JS_DefineFunction(cx, object, "incumbent", HostIncumbent, 0, 0) ||
      !JS_DefineFunction(cx, object, "lazyGlobals", HostLazyGlobals, 3, 0) ||
      !JS_DefineFunction(cx, object, "resolveStandard", HostResolveStandard, 2, 0) ||
      !JS_DefineFunction(cx, object, "stdClassNames", HostStdClassNames, 1, 0) ||
      !JS_DefineFunction(cx, object, "arrayProtoValues", HostArrayProtoValues, 1, 0) ||
      !JS_DefineFunction(cx, object, "hasOwn", HostHasOwn, 2, 0) ||
      !JS_DefineFunction(cx, object, "setNonLive", HostSetNonLive, 1, 0) ||
      !JS_DefineFunction(cx, object, "setRealmClock", HostSetRealmClock, 2, 0) ||
      !JS_DefineFunction(cx, object, "callListener", HostCallListener, 4, 0) ||
      !JS_DefineFunction(cx, object, "microtaskCheckpoint", HostMicrotaskCheckpoint, 0, 0) ||
      !JS_DefineFunction(cx, object, "promiseResult", HostPromiseResult, 1, 0) ||
      !JS_DefineFunction(cx, object, "hasProtoSpec", HostHasProtoSpec, 1, 0) ||
      !JS_DefineFunction(cx, object, "registerProtoSpec", HostRegisterProtoSpec, 4, 0) ||
      !JS_DefineFunction(cx, object, "newLazyProto", HostNewLazyProto, 5, 0) ||
      !JS_DefineFunction(cx, object, "setLazyProtoCtor", HostSetLazyProtoCtor, 2, 0) ||
      !JS_DefineFunction(cx, object, "makeWebIDLGetter", HostMakeWebIDLGetter, 8, 0) ||
      !JS_DefineFunction(cx, object, "makeWebIDLSetter", HostMakeWebIDLSetter, 6, 0) ||
      !JS_DefineFunction(cx, object, "makeWebIDLMethod", HostMakeWebIDLMethod, 10, 0) ||
      !JS_DefineFunction(cx, object, "makeWebIDLCtor", HostMakeWebIDLCtor, 8, 0) ||
      !JS_DefineFunction(cx, object, "makeRealmFn", HostMakeRealmFn, 5, 0) ||
      !JS_DefineFunction(cx, object, "webidlSource", HostWebIDLSource, 1, 0)) {
    Capture(mz);
    return false;
  }
  return true;
}

extern "C" bool mz_install_window_natives(mz_context* mz, uint32_t global) {
  JSContext* cx = mz->cx;
  JS::RootedObject object(cx, &Slot(mz, global).toObject());
  JSAutoRealm ar(cx, object);
  unsigned attrs = JSPROP_ENUMERATE;
  if (!JS_DefineFunction(cx, object, "queueMicrotask", QueueMicrotask, 1, attrs) ||
      !JS_DefineFunction(cx, object, "atob", Atob, 1, attrs) || !JS_DefineFunction(cx, object, "btoa", Btoa, 1, attrs)) {
    Capture(mz);
    return false;
  }
  return true;
}
