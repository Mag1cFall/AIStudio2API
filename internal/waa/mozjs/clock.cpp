// clock.cpp 实现 clock.h：performance.now、事件时间戳与 Date 共用的线程 VM 时钟
// 依据见 aistudio/waa/waa.md「3. 解释器、VM 与 Realm / 事件循环」与「不变量」
#include "clock.h"

#include "mozjs.h"

#include <algorithm>
#include <chrono>

#include "js/Date.h"

#ifdef _WIN32
#  include <windows.h>
#  include <intrin.h>
#else
#  include <time.h>
#endif

// 当前任务开始时的 VM 时钟毫秒数
static thread_local double clockBase = 0;
// 当前任务开始时的线程 CPU 毫秒数（mz_cpu）
static thread_local double clockStart = 0;
// 任务内 VM 时钟相对线程 CPU 时间的倍率
static thread_local double clockPace = 1;
// 任务内 VM 时钟最多推进的毫秒上限
static thread_local double clockLimit = 0;

extern "C" void mz_set_clock(double base, double pace, double limit) {
  clockBase = base;
  clockStart = mz_cpu();
  clockPace = pace;
  clockLimit = limit;
}

extern "C" double mz_clock(void) { return clockBase + std::min(clockLimit, clockPace * (mz_cpu() - clockStart)); }

extern "C" double mz_clock_task(void) { return clockBase; }

#ifdef _WIN32
// CyclesPerMillisecond 返回每毫秒 TSC 周期数，首次调用以 2 ms 高分辨率等待定时器配合单调时钟标定
// 结果在进程内缓存一次（由 Init 后台预热），供 Windows 下将 QueryThreadCycleTime 换算为毫秒
static double CyclesPerMillisecond() {
  static const double value = [] {
    auto started = std::chrono::steady_clock::now();
    unsigned long long counter = __rdtsc();
#  ifndef CREATE_WAITABLE_TIMER_HIGH_RESOLUTION
#    define CREATE_WAITABLE_TIMER_HIGH_RESOLUTION 0x00000002
#  endif
    HANDLE timer = CreateWaitableTimerExW(nullptr, nullptr, CREATE_WAITABLE_TIMER_HIGH_RESOLUTION, TIMER_ALL_ACCESS);
    bool waited = false;
    if (timer != nullptr) {
      LARGE_INTEGER due;
      due.QuadPart = -20000LL; // 2 ms（100 ns 为单位，负值表示相对时长）
      if (SetWaitableTimer(timer, &due, 0, nullptr, nullptr, FALSE)) {
        WaitForSingleObject(timer, 20);
        waited = true;
      }
      CloseHandle(timer);
    }
    if (!waited) {
      Sleep(2);
    }
    unsigned long long elapsed = __rdtsc() - counter;
    double ms = std::chrono::duration<double, std::milli>(std::chrono::steady_clock::now() - started).count();
    if (ms <= 0) ms = 2.0;
    return double(elapsed) / ms;
  }();
  return value;
}

extern "C" double mz_cpu(void) {
  ULONG64 cycles = 0;
  QueryThreadCycleTime(GetCurrentThread(), &cycles);
  return double(cycles) / CyclesPerMillisecond();
}
#else
extern "C" double mz_cpu(void) {
  timespec spec;
  clock_gettime(CLOCK_THREAD_CPUTIME_ID, &spec);
  return double(spec.tv_sec) * 1000.0 + double(spec.tv_nsec) / 1e6;
}
#endif

// ShiftedTime 将 Date 读取的系统时间（微秒）按本线程 VM 时钟与单调时钟之差平移
static double ShiftedTime(double microseconds, JS::RTPCallerTypeToken, JSContext*) {
  return microseconds + (mz_clock() - mz_now()) * 1000;
}

// mz_clock_realm 注册全局时间精度回调并为目标 Realm 设置调用方标记以启用 Date 时钟平移
void mz_clock_realm(JS::RealmOptions& options) {
  JS::SetReduceMicrosecondTimePrecisionCallback(ShiftedTime);
  options.behaviors().setReduceTimerPrecisionCallerType(JS::RTPCallerTypeToken{0});
}
