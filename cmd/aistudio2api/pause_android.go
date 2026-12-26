package main

import (
	"log/slog"
	"time"
)

const (
	// pauseCheckInterval 是核对定时器有没有迟到的间隔
	pauseCheckInterval = time.Second
	// pauseThreshold 是判为被系统暂停过的最短时长
	pauseThreshold = 5 * time.Second
)

// init 定时核对本程序有没有被安卓系统暂停，恢复后把暂停时长与避免办法记入日志
// 约束：按不含手机睡眠的单调时钟判断定时器迟到多久，手机睡眠不算暂停；记录的时长按墙上时钟计
func init() {
	go func() {
		for {
			before := time.Now()
			time.Sleep(pauseCheckInterval)
			now := time.Now()
			if now.Sub(before) >= pauseThreshold {
				slog.Warn("安卓系统暂停了 Termux，期间服务没有回应，在手机设置中允许 Termux 在后台运行可以避免", "seconds", int(now.Round(0).Sub(before.Round(0)).Seconds()))
			}
		}
	}()
}
