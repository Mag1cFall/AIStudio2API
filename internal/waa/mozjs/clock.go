package mozjs

// #include "clock.h"
import "C"

// SetClock 将当前 OS 线程的 VM 时钟重置为 base（毫秒），按线程 CPU 时间的 pace 倍推进至上限 limit（毫秒）
// 线程归属：仅在持有 JSContext 的锁定 OS 线程调用；依据见 aistudio/waa/waa.md「3. 解释器、VM 与 Realm / 事件循环」
func SetClock(base, pace, limit float64) {
	C.mz_set_clock(C.double(base), C.double(pace), C.double(limit))
}

// CPU 返回当前 OS 线程累计 CPU 时间（毫秒），Windows 首次调用时执行 TSC 频率标定
func CPU() float64 { return float64(C.mz_cpu()) }

// Clock 返回当前 OS 线程的 VM 时钟毫秒数，须在与 SetClock 同一锁定线程调用
func Clock() float64 { return float64(C.mz_clock()) }
