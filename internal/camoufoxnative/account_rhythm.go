package camoufoxnative

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

// AccountRhythm 返回账户 Camoufox 指纹中保存的点击与粘贴事件节奏，指纹不存在时按当前版本生成并保存
func AccountRhythm(options Options) (rhythm.Rhythm, error) {
	if _, err := AccountFingerprint(options); err != nil {
		return rhythm.Rhythm{}, err
	}
	return loadAccountRhythm(options.StorageStatePath)
}

// loadAccountRhythm 读取账户 Camoufox 指纹中保存的事件节奏
func loadAccountRhythm(storageStatePath string) (rhythm.Rhythm, error) {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(storageStatePath), "camoufox-fingerprint.json"))
	if err != nil {
		return rhythm.Rhythm{}, fmt.Errorf("读取账户 Camoufox 指纹: %w", err)
	}
	var saved savedFingerprint
	if err := json.Unmarshal(data, &saved); err != nil {
		return rhythm.Rhythm{}, fmt.Errorf("解析账户 Camoufox 指纹: %w", err)
	}
	if saved.Rhythm == nil {
		return rhythm.Rhythm{}, errors.New("账户 Camoufox 指纹缺少事件节奏")
	}
	return *saved.Rhythm, nil
}

// newPointerStyle 按真实桌面鼠标操纵分布生成账户级速度、曲率与落点偏好，平均移动耗时与基线持平
func newPointerStyle() PointerStyle {
	return PointerStyle{
		MoveScale:    0.80 + (rand.Float64()+rand.Float64())/2*0.40,
		CurveScale:   0.04 + rand.Float64()*0.08,
		CurveBias:    -0.35 + rand.Float64()*0.70,
		LandingSigma: 0.11 + rand.Float64()*0.06,
		LandingBiasX: -0.06 + rand.Float64()*0.12,
		LandingBiasY: -0.06 + rand.Float64()*0.12,
	}
}

// fillMissing 为旧指纹补齐缺失的鼠标风格字段
func (style *PointerStyle) fillMissing() bool {
	if style.MoveScale > 0 && style.CurveScale > 0 && style.LandingSigma > 0 {
		return false
	}
	fresh := newPointerStyle()
	if style.MoveScale <= 0 {
		style.MoveScale = fresh.MoveScale
	}
	if style.CurveScale <= 0 {
		style.CurveScale = fresh.CurveScale
		style.CurveBias = fresh.CurveBias
	}
	if style.LandingSigma <= 0 {
		style.LandingSigma = fresh.LandingSigma
		style.LandingBiasX = fresh.LandingBiasX
		style.LandingBiasY = fresh.LandingBiasY
	}
	return true
}

// normalized 在未加载账户风格（零值）时返回中性默认参数
func (style PointerStyle) normalized() PointerStyle {
	if style.MoveScale <= 0 {
		style.MoveScale = 1.0
	}
	if style.CurveScale <= 0 {
		style.CurveScale = 0.08
	}
	if style.LandingSigma <= 0 {
		style.LandingSigma = 0.14
	}
	return style
}

// sampledLandingPoint 按账户落点偏移与截断高斯分布在目标可见矩形 [25%, 75%] 内采样点击坐标
func sampledLandingPoint(left, top, width, height float64, style PointerStyle) (int, int) {
	style = style.normalized()
	drawFrac := func(bias float64) float64 {
		center := 0.5 + bias
		for range 16 {
			v := center + rand.NormFloat64()*style.LandingSigma
			if v >= 0.25 && v <= 0.75 {
				return v
			}
		}
		return min(0.75, max(0.25, center))
	}
	return int(math.Round(left + width*drawFrac(style.LandingBiasX))), int(math.Round(top + height*drawFrac(style.LandingBiasY)))
}

// initialPointerPosition 为尚未发生指针移动的新标签页生成视口内部自然起点，避免始终从 (0, 0) 出发
func initialPointerPosition(vw, vh int) (int, int) {
	if vw < 200 {
		vw = 1280
	}
	if vh < 200 {
		vh = 720
	}
	x := int(math.Round(float64(vw) * (0.15 + rand.Float64()*0.70)))
	y := int(math.Round(float64(vh) * (0.12 + rand.Float64()*0.63)))
	return x, y
}

// curvedMoveActionsWithStyle 按账户速度、微弧偏好与 Fitts 距离对数项生成非对称缓入缓出二次贝塞尔轨迹，平均总时长不高于原 6–7 步 × 10 ms 基线
func curvedMoveActionsWithStyle(x0, y0, x1, y1, move, maxX, maxY int, style PointerStyle) []map[string]any {
	if move <= 0 {
		return []map[string]any{{"type": "pointerMove", "x": x1, "y": y1, "duration": 0}}
	}
	style = style.normalized()
	dx, dy := float64(x1-x0), float64(y1-y0)
	dist := math.Hypot(dx, dy)
	if dist < 8 {
		return []map[string]any{{"type": "pointerMove", "x": x1, "y": y1, "duration": min(move, 20)}}
	}
	distFactor := min(1.20, max(0.72, 0.62+0.11*math.Log2(max(dist, 16)/16)))
	targetMs := float64(move) * 0.45 * distFactor * style.MoveScale
	targetMs = min(88.0, max(30.0, targetMs))
	steps := min(9, max(4, int(math.Round(targetMs/10.5))))
	sign := -1.0
	if rand.Float64() < 0.5+style.CurveBias {
		sign = 1.0
	}
	scale := style.CurveScale * (0.70 + rand.Float64()*0.60)
	offset := min(36.0, max(5.0, dist*scale)) * sign
	nx, ny := -dy/dist, dx/dist
	along := 0.30 + rand.Float64()*0.35
	cx := float64(x0) + dx*along + nx*offset
	cy := float64(y0) + dy*along + ny*offset
	accelExp := 0.82 + rand.Float64()*0.14

	// 把 targetMs 分配到各步并附轻微自然抖动，总时长严格等于 targetMs
	weights := make([]float64, steps)
	sumW := 0.0
	for i := range steps {
		w := 0.82 + rand.Float64()*0.36
		weights[i] = w
		sumW += w
	}
	actions := make([]map[string]any, 0, steps)
	remaining := int(math.Round(targetMs))
	for i := 1; i <= steps; i++ {
		var px, py int
		if i == steps {
			px, py = x1, y1
		} else {
			u := float64(i) / float64(steps)
			v := math.Pow(u, accelExp)
			t := v * v * (3 - 2*v)
			omt := 1 - t
			px = int(math.Round(omt*omt*float64(x0) + 2*omt*t*cx + t*t*float64(x1)))
			py = int(math.Round(omt*omt*float64(y0) + 2*omt*t*cy + t*t*float64(y1)))
			if maxX > 0 {
				px = min(max(px, 0), maxX)
			} else if px < 0 {
				px = 0
			}
			if maxY > 0 {
				py = min(max(py, 0), maxY)
			} else if py < 0 {
				py = 0
			}
		}
		var stepMs int
		if i == steps {
			stepMs = max(5, remaining)
		} else {
			stepMs = max(6, min(16, int(math.Round(targetMs*weights[i-1]/sumW))))
			remaining -= stepMs
		}
		actions = append(actions, map[string]any{"type": "pointerMove", "x": px, "y": py, "duration": stepMs})
	}
	return actions
}

// pasteKeyActionsWithLead 在按账户节奏粘贴前加入聚焦到按下的 PasteLead 停顿，总平均粘贴耗时不高于基线
func pasteKeyActionsWithLead(account rhythm.Rhythm, shift bool) []map[string]any {
	actions := pasteKeyActions(account, shift)
	if account.PasteLead > 0 {
		return append([]map[string]any{pause(account.PasteLead)}, actions...)
	}
	return actions
}

// rerunMoveDuration 把账户的 RerunHover 基线映射为悬停最后一轮后移向 Rerun 按钮的指针耗时（70–125 ms，均值约 100 ms 不增等待）
func rerunMoveDuration(step rhythm.Rhythm) int {
	if step.RerunHover <= 0 {
		return pointerMoveDuration
	}
	return min(125, max(70, int(math.Round(step.RerunHover/10))))
}
