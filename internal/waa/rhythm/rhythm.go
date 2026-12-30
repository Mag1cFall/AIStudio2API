// Package rhythm 生成并描述一个账户在官网页面上点击与粘贴时各组可信事件之间的间隔
package rhythm

import (
	"math"
	"math/rand/v2"
	"slices"
	"time"
)

// Rhythm 是一个账户在官网页面上点击与粘贴时各组可信事件之间的毫秒间隔基线
type Rhythm struct {
	// Press 是指针移到按钮到按下
	Press float64 `json:"press"`
	// Hold 是按下到抬起
	Hold float64 `json:"hold"`
	// Proof 是 click 到页面应用为 GenerateContent 取 proof
	Proof float64 `json:"proof"`
	// Control 是按下 Control 到按下 V
	Control float64 `json:"control"`
	// Key 是按下 V 到抬起 V
	Key float64 `json:"key"`
	// Release 是抬起 V 到抬起 Control
	Release float64 `json:"release"`
	// PasteLead 是焦点进入输入框到按下 Control 的间隔
	PasteLead float64 `json:"paste_lead,omitempty"`
	// RerunHover 是把指针移到最后一轮中心到 Rerun 按钮出现、指针移到按钮上的间隔
	RerunHover float64 `json:"rerun_hover,omitempty"`
}

// official 保存官网新对话页现场采样的事件毫秒间隔与分布参数
// press、hold、proof 为官网点击实测值（proof 取点击后 100 ms 内触发的 10 次样本）
// controlDist、keyDist、relDist 结合官网 Ctrl+V 采样与人类打字键时分布（Dhakal et al., CHI 2018）设定
var official = struct {
	press, hold, proof              []float64
	controlDist, keyDist, relDist   logNormalRange
	pasteLeadRange, rerunHoverRange [2]float64
}{
	press:           []float64{9, 5, 66, 8, 1, 6, 3, 11, 4, 12, 10, 3, 10, 18},
	hold:            []float64{69, 143, 86, 67, 63, 88, 83, 68, 65, 63, 68, 73, 64, 70},
	proof:           []float64{79, 77, 57, 56, 49, 40, 87, 58, 74, 52},
	controlDist:     logNormalRange{median: 26.5, sigma: 0.28, low: 14, high: 52},
	keyDist:         logNormalRange{median: 93.0, sigma: 0.20, low: 58, high: 145},
	relDist:         logNormalRange{median: 25.5, sigma: 0.26, low: 14, high: 48},
	pasteLeadRange:  [2]float64{7, 18},
	rerunHoverRange: [2]float64{750, 1250},
}

// logNormalRange 描述有界对数正态分布的毫秒中位数、对数标准差与开区间边界
type logNormalRange struct {
	median, sigma, low, high float64
}

// New 为账户生成一套事件节奏基线
// 点击间隔按官网现场样本采样，键盘快捷键按有界对数正态分布采样，焦点到粘贴与悬停 Rerun 在区间内均匀取值
func New() Rhythm {
	return Rhythm{
		Press:      sample(official.press),
		Hold:       sample(official.hold),
		Proof:      sample(official.proof),
		Control:    sampleLogNormal(official.controlDist),
		Key:        sampleLogNormal(official.keyDist),
		Release:    sampleLogNormal(official.relDist),
		PasteLead:  uniform(official.pasteLeadRange[0], official.pasteLeadRange[1]),
		RerunHover: uniform(official.rerunHoverRange[0], official.rerunHoverRange[1]),
	}
}

// FillMissing 为缺失（<= 0）的 PasteLead 与 RerunHover 字段按分布补齐，返回是否有字段被更新
func (value *Rhythm) FillMissing() bool {
	changed := false
	if value.PasteLead <= 0 {
		value.PasteLead = uniform(official.pasteLeadRange[0], official.pasteLeadRange[1])
		changed = true
	}
	if value.RerunHover <= 0 {
		value.RerunHover = uniform(official.rerunHoverRange[0], official.rerunHoverRange[1])
		changed = true
	}
	return changed
}

// Sample 围绕账户基线为单次操作按三角分布采样各毫秒间隔，并钳位在官网现场范围内
// PasteLead、RerunHover 非正时分别回退为 10 ms 与 1000 ms
func (value Rhythm) Sample() Rhythm {
	pasteLead := value.PasteLead
	if pasteLead <= 0 {
		pasteLead = 10
	}
	rerunHover := value.RerunHover
	if rerunHover <= 0 {
		rerunHover = 1000
	}
	return Rhythm{
		Press:      jitter(value.Press, min(2.0, max(0.5, value.Press*0.15)), slices.Min(official.press), slices.Max(official.press)),
		Hold:       jitter(value.Hold, min(5.0, max(2.0, value.Hold*0.06)), 62, slices.Max(official.hold)),
		Proof:      jitter(value.Proof, min(5.0, max(2.0, value.Proof*0.07)), slices.Min(official.proof), slices.Max(official.proof)),
		Control:    jitter(value.Control, min(2.0, max(1.0, value.Control*0.07)), 12, 58),
		Key:        jitter(value.Key, min(3.2, max(2.0, value.Key*0.032)), 52, 155),
		Release:    jitter(value.Release, min(1.8, max(1.0, value.Release*0.065)), 12, 54),
		PasteLead:  jitter(pasteLead, 2.0, 6, 20),
		RerunHover: jitter(rerunHover, 80, 650, 1350),
	}
}

// sample 取 values 中的一个值，在 values 的最小与最大值之间、该值 ±1.5 ms 的范围内均匀采样
func sample(values []float64) float64 {
	base := values[rand.IntN(len(values))]
	low, high := max(slices.Min(values), base-1.5), min(slices.Max(values), base+1.5)
	return low + rand.Float64()*(high-low)
}

// sampleLogNormal 在开区间 (low, high) 内按对数正态分布拒绝采样，避免端点堆积；64 次未命中时回退 median
func sampleLogNormal(spec logNormalRange) float64 {
	mu := math.Log(spec.median)
	for range 64 {
		value := math.Exp(mu + rand.NormFloat64()*spec.sigma)
		if value > spec.low && value < spec.high {
			return value
		}
	}
	return spec.median
}

// Landing 是账户点击落点在目标矩形内的个人偏好，按目标宽高的比例
type Landing struct {
	// BiasX 与 BiasY 是落点中心相对矩形中心的偏移
	BiasX, BiasY float64
	// Sigma 是截断高斯的标准差，为 0 时每次都落在中心加偏移处
	Sigma float64
}

// Fraction 为一次点击取落点在目标宽高中的比例，取值在 [0.25, 0.75]
func (style Landing) Fraction() (float64, float64) {
	return landingFraction(style.BiasX, style.Sigma), landingFraction(style.BiasY, style.Sigma)
}

// landingFraction 在 [0.25, 0.75] 内以 0.5+bias 为中心按截断高斯取值，16 次未命中时取钳位后的中心
func landingFraction(bias, sigma float64) float64 {
	center := 0.5 + bias
	for range 16 {
		value := center + rand.NormFloat64()*sigma
		if value >= 0.25 && value <= 0.75 {
			return value
		}
	}
	return min(0.75, max(0.25, center))
}

func uniform(low, high float64) float64 {
	return low + rand.Float64()*(high-low)
}

// jitter 在 base ± spread 与 [min(base, lower), max(base, upper)] 的交集内做三角分布采样，非正值返回 0
func jitter(base, spread, lower, upper float64) float64 {
	if base <= 0 {
		return 0
	}
	low := max(min(base, lower), base-spread)
	high := min(max(base, upper), base+spread)
	if high <= low {
		return base
	}
	return low + (rand.Float64()+rand.Float64())/2*(high-low)
}

func Duration(milliseconds float64) time.Duration {
	return time.Duration(milliseconds * float64(time.Millisecond))
}
