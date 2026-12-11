// clock.h 声明按线程隔离的 VM 时钟 C 接口，供 performance.now、事件时间戳与 Date 共用
// 线程归属：时钟状态存于 thread_local，所有接口须在对应事件循环线程调用
// 依据见 aistudio/waa/waa.md「3. 解释器、VM 与 Realm / 事件循环」
#ifndef MOZJS_CLOCK_H
#define MOZJS_CLOCK_H

#ifdef __cplusplus
extern "C" {
#endif

// mz_set_clock 将本线程 VM 时钟重置为 base（毫秒），按线程 CPU 时间的 pace 倍推进
// 推进量上限为 limit（毫秒，+Inf 表示无上限），达到后停住
void mz_set_clock(double base, double pace, double limit);

// mz_cpu 返回本线程累计 CPU 时间（毫秒），不含挂起、换出与系统调用等待
double mz_cpu(void);

// mz_clock 返回本线程 VM 时钟的毫秒数
double mz_clock(void);

// mz_clock_task 返回本线程最近一次 mz_set_clock 设定的任务起始毫秒数
double mz_clock_task(void);

#ifdef __cplusplus
}

#include "js/RealmOptions.h"

// mz_clock_realm 配置 options，使建出的 Realm 中 Date 经时间精度回调平移到本线程 VM 时钟
void mz_clock_realm(JS::RealmOptions& options);
#endif

#endif
