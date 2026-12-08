// Package rhythm 生成并描述一个账户在官网页面上点击与粘贴时各组可信事件之间的间隔
package rhythm

import (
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

// official 是 Firefox 158 官网新对话页现场中各间隔的毫秒取值，click 到取 proof 只取页面在点击后 100 ms 内取 proof 的 10 次
var official = struct {
	press, hold, proof, control, key, release []float64
	pasteLeadRange, rerunHoverRange           [2]float64
}{
	press:           []float64{9, 5, 66, 8, 1, 6, 3, 11, 4, 12, 10, 3, 10, 18},
	hold:            []float64{69, 143, 86, 67, 63, 88, 83, 68, 65, 63, 68, 73, 64, 70},
	proof:           []float64{79, 77, 57, 56, 49, 40, 87, 58, 74, 52},
	control:         []float64{31, 28},
	key:             []float64{108, 101},
	release:         []float64{27, 29},
	pasteLeadRange:  [2]float64{7, 18},
	rerunHoverRange: [2]float64{750, 1250},
}

// New 为一个账户生成一套节奏基线：每个间隔取官网现场的一个值加上 ±1.5 ms 的均匀抖动并限制在现场范围内，焦点到粘贴与悬停 Rerun 按账户在真实区间内取值
func New() Rhythm {
	return Rhythm{
		Press:      sample(official.press),
		Hold:       sample(official.hold),
		Proof:      sample(official.proof),
		Control:    sample(official.control),
		Key:        sample(official.key),
		Release:    sample(official.release),
		PasteLead:  uniform(official.pasteLeadRange[0], official.pasteLeadRange[1]),
		RerunHover: uniform(official.rerunHoverRange[0], official.rerunHoverRange[1]),
	}
}

// FillMissing 为旧指纹中尚未保存的账户节奏字段按真实分布补齐，返回是否有字段被补齐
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

// Sample 围绕账户基线为单次操作采样各间隔，使同一账户连续操作落在基线附近的真实分布内而非零方差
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
		Control:    jitter(value.Control, 1.5, slices.Min(official.control), slices.Max(official.control)),
		Key:        jitter(value.Key, 2.5, slices.Min(official.key), slices.Max(official.key)),
		Release:    jitter(value.Release, 1.0, slices.Min(official.release), slices.Max(official.release)),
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

// uniform 返回 [low, high) 内的均匀随机数
func uniform(low, high float64) float64 {
	return low + rand.Float64()*(high-low)
}

// jitter 在 base ± spread 与 [min(base, lower), max(base, upper)] 的交集内做三角分布采样，零值保持为 0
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

// Duration 返回毫秒间隔对应的时长
func Duration(milliseconds float64) time.Duration {
	return time.Duration(milliseconds * float64(time.Millisecond))
}
