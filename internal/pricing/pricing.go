// Package pricing 按 Gemini API 与 Vertex AI 公布的模型单价历史分段估算请求费用
package pricing

import (
	"slices"
	"strings"
	"time"
	_ "time/tzdata"
)

// LongContext 是长上下文分档的输入 token 界限，输入超过该值的请求按长上下文单价计费
const LongContext = 200_000

// price 是一个模型在某一时段内每百万 token 或按次、按时长计费的美元单价
// from 零值表示自始生效；cached、inputAudio、cachedAudio、inputMedia、cachedMedia、outputImage、outputVideo、outputAudio 为 0 时沿用基础单价
// long 前缀为 0 表示不分长上下文档；requiresBreakdown 为 true 时缺少按模态或计数明细的历史行记为 0 并保留在未定价列表
type price struct {
	from                              time.Time
	input, cached, output             float64
	inputAudio, cachedAudio           float64
	inputMedia, cachedMedia           float64
	outputImage                       float64
	outputVideo                       float64
	outputAudio                       float64
	longInput, longCached, longOutput float64
	perImage                          float64
	perSong                           float64
	audioPerMin                       float64
	audioVideoPerMin                  float64
	requiresBreakdown                 bool
}

// Usage 是一组同模型同分档请求参与计费的 token、按模态明细与按次、按时长计数
type Usage struct {
	Input             int64
	Cached            int64
	InputAudio        int64
	CachedAudio       int64
	InputMedia        int64
	CachedMedia       int64
	Output            int64
	OutputImage       int64
	OutputVideo       int64
	OutputAudio       int64
	OutputImageCount  int64
	OutputSongCount   int64
	AudioSeconds      int64
	AudioVideoSeconds int64
	// Breakdown 表示该记录来自已采集按模态与计数字段的新请求
	Breakdown bool
}

// pacificLocation 是官方价格页调价日期所用的美国太平洋时区
var pacificLocation = func() *time.Location {
	location, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		panic(err)
	}
	return location
}()

func pacificDate(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, pacificLocation).UTC()
}

var (
	dec2026 = pacificDate(2026, time.December, 1)
	jan2027 = pacificDate(2027, time.January, 1)
)

// prices 是按 API 模型 ID 索引的文本、TTS 与非 Live 转写单价历史分段，每项按生效时间升序排列，输出单价包含思考 token
var prices = map[string][]price{
	"gemini-4-carbon": {
		{input: 2, cached: 0.10, output: 10},
		{from: dec2026, input: 4, cached: 0.20, output: 20},
	},
	"gemini-4-argon": {
		{input: 2, cached: 0.10, output: 10},
		{from: dec2026, input: 4, cached: 0.20, output: 20},
	},
	"gemini-4-neon": {
		{input: 3, cached: 0.15, output: 15},
	},
	"gemini-4-hydrogen": {
		{input: 1.50, cached: 0.075, output: 7.50},
	},
	"gemini-helium": {
		{input: 1.50, cached: 0.075, output: 7.50},
	},
	"gemini-3.8-flash": {
		{input: 0.75, cached: 0.075, output: 3.75},
		{from: jan2027, input: 1.50, cached: 0.15, output: 7.50},
	},
	"gemini-3.7-flash": {
		{input: 0.75, cached: 0.075, output: 3.75},
		{from: jan2027, input: 1.50, cached: 0.15, output: 7.50},
	},
	"gemini-3.6-flash": {
		{input: 0.75, cached: 0.075, output: 3.75},
		{from: jan2027, input: 1.50, cached: 0.15, output: 7.50},
	},
	"gemini-3.5-flash": {
		{input: 1.50, cached: 0.15, output: 9},
	},
	"gemini-3.5-flash-lite": {
		{input: 0.30, cached: 0.03, output: 2.50},
	},
	"gemini-3.1-pro-preview": {
		{input: 2, cached: 0.20, output: 12, longInput: 4, longCached: 0.40, longOutput: 18},
	},
	"gemini-3.1-pro-preview-customtools": {
		{input: 2, cached: 0.20, output: 12, longInput: 4, longCached: 0.40, longOutput: 18},
	},
	"gemini-3.1-flash-lite": {
		{input: 0.25, cached: 0.025, inputAudio: 0.50, cachedAudio: 0.05, output: 1.50},
	},
	"gemini-3-flash-preview": {
		{input: 0.50, cached: 0.05, inputAudio: 1, cachedAudio: 0.10, output: 3},
	},
	"gemini-2.5-pro": {
		{input: 1.25, cached: 0.125, output: 10, longInput: 2.50, longCached: 0.25, longOutput: 15},
	},
	"gemini-2.5-flash": {
		{input: 0.30, cached: 0.03, inputAudio: 1, cachedAudio: 0.10, output: 2.50},
	},
	"gemini-2.5-flash-lite": {
		{input: 0.10, cached: 0.01, inputAudio: 0.30, cachedAudio: 0.03, output: 0.40},
	},
	"gemini-robotics-er-2-preview": {
		{input: 1, cached: 0.10, output: 5},
		{from: jan2027, input: 2, cached: 0.20, output: 10},
	},
	"gemini-robotics-er-2-streaming-preview": {
		{input: 1, output: 5},
		{from: jan2027, input: 2, output: 10},
	},
	"gemini-decision-1": {
		{input: 0.10},
	},
	"gemini-decision-2": {
		{input: 0.10},
	},
	"gemini-3.8-flash-tts": {
		{input: 0.50, output: 9},
		{from: jan2027, input: 1, output: 18},
	},
	"gemini-3.8-flash-lite-tts": {
		{input: 0.50, output: 6},
		{from: jan2027, input: 1, output: 12},
	},
	"gemini-3.1-flash-tts-preview": {
		{input: 1, output: 20},
	},
	"gemini-2.5-flash-preview-tts": {
		{input: 0.50, output: 10},
	},
	"gemini-2.5-pro-preview-tts": {
		{input: 1, output: 20},
	},
	"gemini-transcribe-1": {
		{input: 1.25, output: 7.50},
	},
	"gemini-3.5-transcribe": {
		{input: 2, output: 12},
	},
	"gemini-nano-banana-3": {
		{input: 1.50, output: 7.50, outputImage: 30, requiresBreakdown: true},
	},
	"gemini-nano-banana-2.1": {
		{input: 1.50, output: 7.50, outputImage: 30, requiresBreakdown: true},
	},
	"gemini-3.1-flash-image": {
		{input: 0.50, output: 3, outputImage: 60, requiresBreakdown: true},
	},
	"gemini-3.1-flash-lite-image": {
		{input: 0.25, output: 1.50, outputImage: 30, requiresBreakdown: true},
	},
	"gemini-3-pro-image": {
		{input: 2, output: 12, outputImage: 120, requiresBreakdown: true},
	},
	"gemini-2.5-flash-image": {
		{input: 0.30, output: 2.50, perImage: 0.039, requiresBreakdown: true},
	},
	"gemini-omni-1.2-flash": {
		{input: 1.50, output: 9, outputVideo: 12, requiresBreakdown: true},
	},
	"genie-4": {
		{input: 1.50, output: 9, outputVideo: 17.50, requiresBreakdown: true},
	},
	"gemini-omni-1.1-flash": {
		{input: 1.50, output: 9, outputVideo: 17.50, requiresBreakdown: true},
	},
	"lyria-4": {
		{perSong: 0.10, requiresBreakdown: true},
	},
	"lyria-3.5": {
		{perSong: 0.08, requiresBreakdown: true},
	},
	"lyria-3-pro-preview": {
		{perSong: 0.08, requiresBreakdown: true},
	},
	"lyria-3-clip-preview": {
		{perSong: 0.04, requiresBreakdown: true},
	},
	"lyria-2": {
		{perSong: 0.06, requiresBreakdown: true},
	},
	"gemini-transcribe-live-1": {
		{input: 2.50, output: 15},
	},
	"gemini-3.5-transcribe-live": {
		{input: 3.50, output: 21},
	},
	"gemini-4-live-translate": {
		{input: 3.50, output: 21},
	},
	"gemini-3.5-live-translate-preview": {
		{input: 3.50, output: 21},
	},
	"gemini-live-1": {
		{input: 0.75, cached: 0.0375, inputAudio: 3, cachedAudio: 0.15, inputMedia: 1, cachedMedia: 0.05, output: 4.50, outputAudio: 12, requiresBreakdown: true},
	},
	"gemini-4-live": {
		{input: 0.75, inputAudio: 3, inputMedia: 1, output: 4.50, outputAudio: 12, requiresBreakdown: true},
	},
	"gemini-3.8-live": {
		{input: 0.75, inputAudio: 3, inputMedia: 1, output: 4.50, outputAudio: 12, requiresBreakdown: true},
	},
	"gemini-3.8-live-extended-thinking": {
		{input: 0.75, inputAudio: 3, inputMedia: 1, output: 4.50, outputAudio: 12, requiresBreakdown: true},
	},
	"gemini-3.1-flash-live-preview": {
		{input: 0.75, inputAudio: 3, inputMedia: 1, output: 4.50, outputAudio: 12, requiresBreakdown: true},
	},
	"gemini-live-duplex-1": {
		{input: 1.50, cached: 0.075, output: 7.50, audioPerMin: 0.09, audioVideoPerMin: 0.105, requiresBreakdown: true},
	},
	"gemini-2.5-flash-native-audio-preview-12-2025": {
		{input: 0.50, inputAudio: 3, inputMedia: 3, output: 2, outputAudio: 12, requiresBreakdown: true},
	},
}

// boundaries 是全部模型单价分段切换时刻的升序去重列表
var boundaries = collectBoundaries()

func collectBoundaries() []time.Time {
	var result []time.Time
	for _, entries := range prices {
		for _, entry := range entries {
			if !entry.from.IsZero() {
				result = append(result, entry.from)
			}
		}
	}
	slices.SortFunc(result, time.Time.Compare)
	return slices.CompactFunc(result, time.Time.Equal)
}

func priceAt(entries []price, at time.Time) price {
	selected := entries[0]
	for _, entry := range entries[1:] {
		if at.Before(entry.from) {
			break
		}
		selected = entry
	}
	return selected
}

// Boundaries 返回严格落在开区间 (from, to) 内的全部单价切换时刻，按时间升序排列
func Boundaries(from, to time.Time) []time.Time {
	var result []time.Time
	for _, at := range boundaries {
		if at.After(from) && at.Before(to) {
			result = append(result, at)
		}
	}
	return result
}

// aliases 是官网模型目录中按时间切换的别名当前指向的目标模型 ID
var aliases = map[string]string{
	"gemini-pro-latest":        "gemini-3.1-pro-preview",
	"gemini-flash-latest":      "gemini-3.8-flash",
	"gemini-flash-lite-latest": "gemini-3.5-flash-lite",
}

func resolve(model string) string {
	model = strings.TrimSuffix(model, "-build")
	if target, ok := aliases[model]; ok {
		return target
	}
	return model
}

// HasLongContext 返回模型是否存在超过 LongContext 的长上下文单价档
func HasLongContext(model string) bool {
	for _, entry := range prices[resolve(model)] {
		if entry.longInput > 0 {
			return true
		}
	}
	return false
}

// UsageCost 按模型单价、生效时间、长上下文分档与模态或计数明细估算美元费用
// unpriced 为 true 表示模型无单价，或需要明细的记录缺少对应明细/计数/时长，或按 token 计价的 Live 会话只有时长没有上游用量
func UsageCost(model string, at time.Time, long bool, usage Usage) (cost float64, unpriced bool) {
	entries := prices[resolve(model)]
	hasVolume := usage.Input+usage.Output+usage.OutputImageCount+usage.OutputSongCount+usage.AudioSeconds+usage.AudioVideoSeconds > 0
	if len(entries) == 0 {
		return 0, hasVolume
	}
	value := priceAt(entries, at)
	if value.perSong > 0 {
		if usage.OutputSongCount > 0 || usage.Breakdown {
			return float64(usage.OutputSongCount) * value.perSong, false
		}
		return 0, hasVolume
	}
	if value.requiresBreakdown && !usage.Breakdown {
		switch {
		case value.perImage > 0 && usage.Input+usage.Output == 0 && usage.OutputImageCount > 0:
			return float64(usage.OutputImageCount) * value.perImage, false
		case (value.audioPerMin > 0 || value.audioVideoPerMin > 0) && usage.AudioSeconds+usage.AudioVideoSeconds > 0 &&
			value.inputAudio == 0 && value.inputMedia == 0 && value.outputImage == 0 && value.outputVideo == 0 && value.outputAudio == 0:
			// 仅按时长与基础 token 计价的模型已采到时长时直接按现有字段计费
		default:
			return 0, hasVolume
		}
	}
	if value.audioPerMin == 0 && value.audioVideoPerMin == 0 && value.perSong == 0 && value.perImage == 0 && usage.Input+usage.Output == 0 && usage.AudioSeconds+usage.AudioVideoSeconds > 0 {
		return 0, true
	}
	if value.longInput > 0 && long {
		value.input, value.cached, value.output = value.longInput, value.longCached, value.longOutput
	}
	cachedRate := value.cached
	if cachedRate == 0 {
		cachedRate = value.input
	}
	inputAudioRate := value.inputAudio
	if inputAudioRate == 0 {
		inputAudioRate = value.input
	}
	cachedAudioRate := value.cachedAudio
	if cachedAudioRate == 0 {
		if value.cached > 0 {
			cachedAudioRate = value.cached
		} else {
			cachedAudioRate = inputAudioRate
		}
	}
	inputMediaRate := value.inputMedia
	if inputMediaRate == 0 {
		inputMediaRate = value.input
	}
	cachedMediaRate := value.cachedMedia
	if cachedMediaRate == 0 {
		if value.cached > 0 {
			cachedMediaRate = value.cached
		} else {
			cachedMediaRate = inputMediaRate
		}
	}
	cachedAudio := min(max(usage.CachedAudio, 0), max(usage.Cached, 0))
	cachedMedia := min(max(usage.CachedMedia, 0), max(usage.Cached-cachedAudio, 0))
	cachedOther := max(usage.Cached-cachedAudio-cachedMedia, 0)
	uncachedTotal := max(usage.Input-usage.Cached, 0)
	uncachedAudio := min(max(usage.InputAudio-cachedAudio, 0), uncachedTotal)
	uncachedMedia := min(max(usage.InputMedia-cachedMedia, 0), uncachedTotal-uncachedAudio)
	uncachedOther := max(uncachedTotal-uncachedAudio-uncachedMedia, 0)
	total := (float64(uncachedOther)*value.input + float64(cachedOther)*cachedRate +
		float64(uncachedAudio)*inputAudioRate + float64(cachedAudio)*cachedAudioRate +
		float64(uncachedMedia)*inputMediaRate + float64(cachedMedia)*cachedMediaRate) / 1e6

	remOutput := max(usage.Output, 0)
	imgTok := min(max(usage.OutputImage, 0), remOutput)
	remOutput -= imgTok
	vidTok := min(max(usage.OutputVideo, 0), remOutput)
	remOutput -= vidTok
	audTok := min(max(usage.OutputAudio, 0), remOutput)
	remOutput -= audTok
	total += float64(remOutput) * value.output / 1e6
	if value.perImage > 0 {
		total += float64(usage.OutputImageCount) * value.perImage
	} else {
		imgRate := value.outputImage
		if imgRate == 0 {
			imgRate = value.output
		}
		total += float64(imgTok) * imgRate / 1e6
	}
	vidRate := value.outputVideo
	if vidRate == 0 {
		vidRate = value.output
	}
	total += float64(vidTok) * vidRate / 1e6
	audRate := value.outputAudio
	if audRate == 0 {
		audRate = value.output
	}
	total += float64(audTok) * audRate / 1e6
	if value.audioPerMin > 0 {
		total += float64(usage.AudioSeconds) * value.audioPerMin / 60
	}
	if value.audioVideoPerMin > 0 {
		total += float64(usage.AudioVideoSeconds) * value.audioVideoPerMin / 60
	}
	return total, false
}
