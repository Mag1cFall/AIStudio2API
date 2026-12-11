// mozjs.h 声明 Go 经 cgo 调用的 SpiderMonkey C 接口
// 线程归属：凡接收 mz_context* 或 mz_call* 的接口，除 mz_request_interrupt 与 mz_request_interrupt_vm 外，
// 均须在创建该 mz_context 的锁定 OS 线程调用
// 所有权：返回非 0 根表句柄须经 mz_release 释放；接口分配的字符串或字节缓冲区须经 mz_free 释放
#ifndef MOZJS_SHIM_H
#define MOZJS_SHIM_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

// mz_context 是一个线程上的 JSContext 与其根表、微任务队列和宿主状态
typedef struct mz_context mz_context;

// mz_call 封装单次 JS 调用 Go 原生函数期间的参数、上下文与返回值，仅在回调返回前有效
typedef struct mz_call mz_call;

// MZ_* 是 mz_value 的种类
enum {
  MZ_UNDEFINED = 0,
  MZ_NULL = 1,
  MZ_BOOL = 2,
  MZ_NUMBER = 3,
  MZ_STRING = 4,
  MZ_HANDLE = 5
};

// mz_value 是跨边界传递的值：MZ_STRING 为 UTF-8 字节串，MZ_HANDLE 为根表句柄（0 表示 undefined）
// 作为输出参数时，str 由本接口 malloc 分配须经 mz_free 释放，非 0 handle 须经 mz_release 释放
typedef struct {
  int32_t kind;
  bool boolean;
  double number;
  char* str;
  size_t len;
  uint32_t handle;
} mz_value;

// mz_exception 是取出的待决异常，line 与 column 均为 1 起始
// message、stack、filename 须经 mz_free 释放，非 0 的 value 句柄须经 mz_release 释放
typedef struct {
  char* message;
  char* stack;
  char* filename;
  uint32_t line;
  uint32_t column;
  uint32_t value;
} mz_exception;

// mz_snapshot_result 是 mz_run_snapshot 的输出，clock_end 与 cpu_ms 单位均为毫秒
// done 为真且 proof 非空时，proof 须经 mz_free 释放；done 为假表示结果将异步回调
typedef struct {
  char* proof;
  size_t proof_len;
  bool done;
  double clock_end;
  double cpu_ms;
} mz_snapshot_result;

// mz_init 初始化进程内 SpiderMonkey 与 4 线程辅助池，失败时返回静态错误描述
const char* mz_init(void);

// mz_context_new 在当前 OS 线程创建 JSContext，id 为 Go 侧上下文编号
// heap_bytes 为 0 时取默认堆上限，stack_quota 单位为字节，locale 为空时沿用默认区域
mz_context* mz_context_new(uintptr_t id, uint32_t heap_bytes, size_t stack_quota, const char* locale);

// mz_context_free 排空并终止异步任务，销毁 JSContext、根表与微任务队列，调用方须确保无并发中断
void mz_context_free(mz_context* mz);

// mz_set_locale 同步更新当前线程的 Camoufox 区域覆盖与运行时默认区域（为空时复位）
// 依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 时区与 Intl」
void mz_set_locale(mz_context* mz, const char* locale);

// mz_global_new 新建 Window 全局对象并返回其句柄，失败返回 0
// same 非 0 时共用其 compartment 与 Zone，否则新建；timezone 与 locale 非空时写入 Realm 覆盖
// 依据见 aistudio/waa/waa.md「3. 解释器、VM 与 Realm / Realm」
uint32_t mz_global_new(mz_context* mz, uint32_t same, const char* timezone, const char* locale);

// mz_set_non_live 标记全局对象所属 Realm 已停用并清空其 Window 保留槽
void mz_set_non_live(mz_context* mz, uint32_t global);

// mz_set_anchor_global 登记分片锚点全局对象句柄，供跨 Realm 异常重建识别锚点 Realm
void mz_set_anchor_global(mz_context* mz, uint32_t global);

// mz_set_active_vm 记录当前正在执行的 VM 编号并清除陈旧中断标志
void mz_set_active_vm(mz_context* mz, uint64_t vm_id);

// mz_clear_interrupt 清除当前上下文的中断标志
void mz_clear_interrupt(mz_context* mz);

// mz_request_interrupt_vm 在目标 VM 正在执行或 vm_id 为 0 时请求中断，可跨线程调用
void mz_request_interrupt_vm(mz_context* mz, uint64_t vm_id);

// mz_clear_rejections 清空尚未派发的 Promise 拒绝记录
void mz_clear_rejections(mz_context* mz);

// mz_after_task 在任务结束后清理 WeakRef 存活表
// track 非 0 且存在待派发拒绝时依次调用 track、notify（非 0 时）并排空微任务
bool mz_after_task(mz_context* mz, uint32_t track, uint32_t notify);

// mz_run_timed_call 在单次 cgo 内设表、调用 fn、排空微任务、收尾任务并写出结束 VM 时钟
// started、limit 与 *clock_end 单位为毫秒；out 为 NULL 时丢弃返回值
bool mz_run_timed_call(mz_context* mz, double started, double pace, double limit, uint32_t fn, uint32_t thisv,
                       const mz_value* args, int argc, uint32_t track, uint32_t notify, mz_value* out,
                       double* clock_end);

// mz_run_snapshot 设时钟、执行 runner(snapshot_fn, digest, deliver, id)、排空微任务并收尾任务
// started 与 limit 单位为毫秒，has_digest 为假时第二参传 undefined，结果写入 out
bool mz_run_snapshot(mz_context* mz, double started, double pace, double limit, uint32_t runner,
                     uint32_t snapshot_fn, const char* digest, size_t digest_len, bool has_digest,
                     uint32_t deliver, double id, uint32_t track, uint32_t notify, mz_snapshot_result* out);

// mz_release 释放根表句柄并归还槽位，handle 为 0 或越界时忽略
void mz_release(mz_context* mz, uint32_t handle);

// mz_free 释放本接口分配的字符串或字节缓冲区
void mz_free(void* pointer);

// mz_evaluate 在 global 的 Realm 中编译（复用进程级 XDR 缓存）并执行 UTF-8 脚本，line 为 1 起始行号
bool mz_evaluate(mz_context* mz, uint32_t global, const char* source, size_t len, const char* filename, uint32_t line, mz_value* out);

// mz_call_function 以 thisv 调用 fn，thisv 为 0 时为 undefined
bool mz_call_function(mz_context* mz, uint32_t fn, uint32_t thisv, const mz_value* args, int argc, mz_value* out);

// mz_get_property 在 object 所属 Realm 读取属性 name 写入 out
bool mz_get_property(mz_context* mz, uint32_t object, const char* name, mz_value* out);

// mz_set_property 在 object 所属 Realm 写入属性 name
bool mz_set_property(mz_context* mz, uint32_t object, const char* name, const mz_value* value);

// mz_new_object 在 global 的 Realm 中新建普通对象并返回句柄，失败返回 0
uint32_t mz_new_object(mz_context* mz, uint32_t global);

// mz_parse_json 在 global 的 Realm 中解析 UTF-8 JSON
bool mz_parse_json(mz_context* mz, uint32_t global, const char* json, size_t len, mz_value* out);

// mz_new_function 在 global 的 Realm 中新建转调 Go 槽位 native 的函数，nargs 为函数 length
uint32_t mz_new_function(mz_context* mz, uint32_t global, const char* name, uint32_t nargs, int32_t native);

// mz_install_host_natives 在 target 上定义 C++ 实现的浏览器宿主原生函数
bool mz_install_host_natives(mz_context* mz, uint32_t target);

// mz_install_window_natives 在全局对象上定义 queueMicrotask、atob 与 btoa
bool mz_install_window_natives(mz_context* mz, uint32_t global);

// mz_set_trusted_types 设置 TrustedScript 源码 WeakMap 句柄与字符串代码编译拦截开关
// registry 为 0 时停用登记表校验；依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / Realm 基础能力」
void mz_set_trusted_types(mz_context* mz, uint32_t registry, bool block_strings);

// mz_call_arg 读取第 index 个调用参数写入 out，越界时为 MZ_UNDEFINED
bool mz_call_arg(mz_call* call, uint32_t index, mz_value* out);

// mz_call_arg_bytes 复制第 index 个参数（ArrayBuffer 或视图）字节到 *data，非二进制数据时返回 false
// 返回 true 时调用方须经 mz_free 释放 *data（即使 *len 为 0）
bool mz_call_arg_bytes(mz_call* call, uint32_t index, uint8_t** data, size_t* len);

// mz_call_return 将跨边界值转为当前 Realm JS 值并设为本次调用返回值
bool mz_call_return(mz_call* call, const mz_value* value);

// mz_call_return_bytes 以字节新建 ArrayBuffer 作为返回值
bool mz_call_return_bytes(mz_call* call, const uint8_t* data, size_t len);

// mz_call_throw 以当前全局对象中名为 type 的错误构造器抛出 message，找不到构造器时回退普通错误
void mz_call_throw(mz_call* call, const char* type, const char* message);

// mz_take_exception 取出并清除上下文保存的待决异常，无待决异常时返回 false
bool mz_take_exception(mz_context* mz, mz_exception* out);

// mz_set_throw_location 设置宿主 throwLocation 返回的最近一次抛出位置
void mz_set_throw_location(mz_context* mz, const char* filename, uint32_t line, uint32_t column);

// mz_run_jobs 执行微任务检查点并清理当前 WeakRef 存活表，回调异常经微任务报告函数上报
void mz_run_jobs(mz_context* mz);

// mz_peek_dispatchable 查看队首待处理后台异步任务所属 VM 编号（0 表示未绑定），无待处理任务时返回 false
bool mz_peek_dispatchable(mz_context* mz, uint64_t* out_vm_id);

// mz_run_next_dispatchable 弹出并执行一个后台异步任务；shutting_down 为假时同步排空微任务与 WeakRef 存活表，为真时中止释放
bool mz_run_next_dispatchable(mz_context* mz, bool shutting_down);

// mz_clear_kept_objects 结束当前任务的 WeakRef 存活期
void mz_clear_kept_objects(mz_context* mz);

// mz_set_microtask_reporter 设置微任务异常报告函数（参数为 global, exception），report 为 0 时清除
void mz_set_microtask_reporter(mz_context* mz, uint32_t report);

// mz_flush_rejections 按发生顺序以 (promise, handled, global) 调用 fn 并清空记录的 Promise 拒绝事件
bool mz_flush_rejections(mz_context* mz, uint32_t fn);

// mz_request_interrupt 请求中断当前执行，可在任意线程调用
void mz_request_interrupt(mz_context* mz);

// mz_now 返回单调时钟的毫秒数（微秒精度）
double mz_now(void);

// mz_gc 执行一次完整 GC，shrink 时收缩堆、归还空闲内存并丢弃 JIT 代码，否则保留 JIT 代码
// 依据见 aistudio/waa/waa.md「6. 生命周期、运行数据与失败处理 / VM 生命周期」
void mz_gc(mz_context* mz, bool shrink);

// mz_maybe_gc 触发 SpiderMonkey 堆阈值检查并按需执行常规 GC，须在任务时钟之外调用
void mz_maybe_gc(mz_context* mz);

// mz_thread_stack_size 返回当前 OS 线程原生栈总字节数
size_t mz_thread_stack_size(void);

#ifdef __cplusplus
}
#endif

#endif
