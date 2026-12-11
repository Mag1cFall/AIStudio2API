package waa

import (
	"math/rand/v2"
	"slices"
	"sync"
)

// proofCosts 是官网 Firefox 页面 1828 上报中 BotGuard 取 proof 的毫秒耗时（向下取整值）
// 采样与时钟节奏规则见 aistudio/waa/waa.md「3. 解释器、VM 与 Realm / 事件循环」
var proofCosts = []float64{5, 4, 3, 5, 5, 3}

// firefoxProofCost 是官网取 proof 耗时在向下取整前的均值
var firefoxProofCost = func() float64 {
	var total float64
	for _, cost := range proofCosts {
		total += cost
	}
	return total/float64(len(proofCosts)) + 0.5
}()

// snapshotCosts 以容量 9 的环形缓冲保存本进程最近各次取 proof 的线程 CPU 毫秒耗时
// 所有读写由内嵌 sync.Mutex 保护，供多个分片线程并发访问
var snapshotCosts struct {
	sync.Mutex
	recent [9]float64
	count  int
}

// newProofCost 抽取一次官网取 proof 的毫秒耗时，在向下取整前的 1 ms 区间内均匀取值
func newProofCost() float64 {
	return proofCosts[rand.IntN(len(proofCosts))] + rand.Float64()
}

func recordSnapshotCost(milliseconds float64) {
	snapshotCosts.Lock()
	snapshotCosts.recent[snapshotCosts.count%len(snapshotCosts.recent)] = milliseconds
	snapshotCosts.count++
	snapshotCosts.Unlock()
}

func recentSnapshotCosts() []float64 {
	snapshotCosts.Lock()
	defer snapshotCosts.Unlock()
	return slices.Sorted(slices.Values(snapshotCosts.recent[:min(snapshotCosts.count, len(snapshotCosts.recent))]))
}

// proofPace 返回取 proof 步骤中 VM 时钟相对线程 CPU 时间的倍率，尚未采样时返回 1
// cost 单位为毫秒；倍率取 cost / (0.7 * 最近最短 CPU 耗时)，可大于 1 以确保走满 cost 后停住
// 超出真实耗时的部分由调度层的 clockLead 预留或等待，见 aistudio/waa/waa.md「不变量」
func proofPace(cost float64) float64 {
	recent := recentSnapshotCosts()
	if len(recent) == 0 || recent[0] <= 0 {
		return 1
	}
	return cost / (0.7 * recent[0])
}

// taskPace 返回常规任务中 VM 时钟相对线程 CPU 时间的倍率（上限 1，尚未采样时为 1）
// 取官网取 proof 均值与本进程 CPU 耗时中位数之比，宿主较慢时按官网 Firefox 速度呈现耗时且不超前真实时间
func taskPace() float64 {
	recent := recentSnapshotCosts()
	if len(recent) == 0 || recent[len(recent)/2] <= 0 {
		return 1
	}
	return min(1, firefoxProofCost/recent[len(recent)/2])
}
