package camoufoxnative

import (
	"maps"
	"math"
	"math/rand/v2"
	"strings"
)

type weighted[T any] struct {
	value  T
	weight float64
}

func draw[T any](items []weighted[T]) T {
	total := 0.0
	for _, item := range items {
		total += item.weight
	}
	point := rand.Float64() * total
	for _, item := range items {
		if point < item.weight {
			return item.value
		}
		point -= item.weight
	}
	return items[len(items)-1].value
}

// windowsDisplay 是一块 Windows 主屏的物理分辨率与按 Windows 默认缩放规则可能的缩放比例
type windowsDisplay struct {
	width, height int
	scales        []weighted[float64]
}

// firefoxDisplays 是 Firefox 硬件报告 2026-11-02 一周中 Windows 常见主屏物理分辨率的占比，缩放比例按 Windows 依面板像素密度推荐的默认缩放
var firefoxDisplays = []weighted[windowsDisplay]{
	{windowsDisplay{1920, 1080, []weighted[float64]{{1, 0.5}, {1.25, 0.35}, {1.5, 0.15}}}, 0.5115},
	{windowsDisplay{1366, 768, []weighted[float64]{{1, 1}}}, 0.1332},
	{windowsDisplay{1920, 1200, []weighted[float64]{{1, 0.4}, {1.25, 0.3}, {1.5, 0.3}}}, 0.0507},
	{windowsDisplay{2560, 1440, []weighted[float64]{{1, 0.45}, {1.25, 0.3}, {1.5, 0.25}}}, 0.0438},
	{windowsDisplay{1600, 900, []weighted[float64]{{1, 0.85}, {1.25, 0.15}}}, 0.0402},
	{windowsDisplay{3840, 2160, []weighted[float64]{{1.5, 0.55}, {1.25, 0.1}, {1.75, 0.1}, {2, 0.15}, {2.5, 0.1}}}, 0.0210},
	{windowsDisplay{1440, 900, []weighted[float64]{{1, 1}}}, 0.0199},
	{windowsDisplay{1280, 1024, []weighted[float64]{{1, 1}}}, 0.0182},
	{windowsDisplay{1680, 1050, []weighted[float64]{{1, 1}}}, 0.0116},
	{windowsDisplay{1024, 768, []weighted[float64]{{1, 1}}}, 0.0112},
	{windowsDisplay{3440, 1440, []weighted[float64]{{1, 1}}}, 0.0103},
}

// firefoxTaskbar 是 Firefox 159 指纹保护（ScreenAvailToResolution）在 Windows 上报告可用区域时从屏幕高度减去的 DIP 数，与实际任务栏高度无关
const firefoxTaskbar = 48

// firefoxGPUVendors 是 Firefox 硬件报告中 Windows 硬件显卡厂商占比，剔除 Microsoft Basic Render Driver 软件渲染器
var firefoxGPUVendors = map[string]float64{"Intel": 0.6381, "AMD": 0.1422, "NVIDIA": 0.1308}

// laptopMediaDeviceCounts 是 Windows 笔记本常见麦克风、摄像头与扬声器个数组合占比（内建摄像头占比约 90%）
var laptopMediaDeviceCounts = []weighted[[3]int]{
	{[3]int{1, 1, 1}, 0.49},
	{[3]int{1, 1, 2}, 0.25},
	{[3]int{2, 1, 2}, 0.09},
	{[3]int{1, 1, 3}, 0.05},
	{[3]int{0, 1, 1}, 0.02},
	{[3]int{1, 0, 1}, 0.05},
	{[3]int{1, 0, 2}, 0.03},
	{[3]int{0, 0, 1}, 0.02},
}

// desktopMediaDeviceCounts 是 Windows 台式机常见麦克风、摄像头与扬声器个数组合占比（约 52% 无摄像头、约 54% 多音频输出）
var desktopMediaDeviceCounts = []weighted[[3]int]{
	{[3]int{1, 0, 1}, 0.19},
	{[3]int{1, 0, 2}, 0.14},
	{[3]int{2, 0, 2}, 0.06},
	{[3]int{1, 0, 3}, 0.04},
	{[3]int{0, 0, 1}, 0.10},
	{[3]int{0, 0, 2}, 0.03},
	{[3]int{1, 1, 1}, 0.19},
	{[3]int{1, 1, 2}, 0.16},
	{[3]int{2, 1, 2}, 0.05},
	{[3]int{1, 1, 3}, 0.04},
}

// windowsTouchPoints 是 Windows 触屏的同时触点数（SM_MAXIMUMTOUCHES）占比：常见触屏笔记本与二合一报 10（Firefox 指纹保护在 Windows 上同样报 10），Windows 认证下限 5
var windowsTouchPoints = []weighted[int]{{10, 0.8}, {5, 0.2}}

// maximizedShare 是新指纹中 Firefox 窗口为最大化状态的比例
const maximizedShare = 0.68

// bookmarksToolbarShare 是新指纹中默认常驻显示书签工具栏的比例
const bookmarksToolbarShare = 0.38

// windowsBookmarksChromeHeight 是开启书签工具栏时 Firefox 顶部界面的典型 CSS 像素高度
const windowsBookmarksChromeHeight = 113

// windowsHardwareSample 是单次按硬件档位联合抽取的设备组合，保证 CPU、GPU、屏幕、刷新率、触屏与媒体设备彼此一致
type windowsHardwareSample struct {
	threads          int
	display          windowsDisplay
	scale            float64
	webgl            map[string]any
	frameRate        int
	touchPoints      int
	mediaCounts      [3]int
	bookmarksToolbar bool
	audioSampleRate  int
	audioMaxChannels int
}

// hardwareTier 描述一类真实 Windows 整机的联合配置范围（依据 Firefox 硬件报告 2026-11 与 Steam 硬件调查）
type hardwareTier struct {
	laptop       bool
	touchShare   float64
	threads      []weighted[int]
	gpuVendors   []weighted[string]
	gpuAllow     func(renderer string) bool
	displays     []weighted[windowsDisplay]
	frameRates   []weighted[int]
	highHzMinRes int
}

var windowsHardwareTiers = []weighted[hardwareTier]{
	{
		// 入门办公机/旧笔记本：2–8 线程、Intel/AMD 核显或旧卡、60/75 Hz 常见屏（条件概率经 IPF 迭代对齐 Firefox 硬件报告 2026-11-02，各边际误差 <0.1%）
		value: hardwareTier{
			laptop:     false,
			touchShare: 0.08,
			threads:    []weighted[int]{{2, 0.3957}, {4, 0.4887}, {6, 0.0635}, {8, 0.0521}},
			gpuVendors: []weighted[string]{{"Intel", 0.8146}, {"AMD", 0.1551}, {"NVIDIA", 0.0303}},
			gpuAllow: func(r string) bool {
				return !strings.Contains(r, "Arc(TM)") && !strings.Contains(r, "GTX 980") && !strings.Contains(r, "R9 200")
			},
			displays: []weighted[windowsDisplay]{
				{windowsDisplay{1366, 768, []weighted[float64]{{1, 1}}}, 0.3601},
				{windowsDisplay{1920, 1080, []weighted[float64]{{1, 0.7}, {1.25, 0.3}}}, 0.2385},
				{windowsDisplay{1600, 900, []weighted[float64]{{1, 0.85}, {1.25, 0.15}}}, 0.1371},
				{windowsDisplay{1440, 900, []weighted[float64]{{1, 1}}}, 0.0951},
				{windowsDisplay{1280, 1024, []weighted[float64]{{1, 1}}}, 0.0870},
				{windowsDisplay{1024, 768, []weighted[float64]{{1, 1}}}, 0.0535},
				{windowsDisplay{1680, 1050, []weighted[float64]{{1, 1}}}, 0.0286},
			},
			frameRates:   []weighted[int]{{60, 0.92}, {75, 0.08}},
			highHzMinRes: 1920,
		},
		weight: 0.24,
	},
	{
		// 主流现代笔记本：4–16 线程、Intel UHD/Iris/Arc 或 Ryzen 核显、1080p/1200p/1440p 屏、约 32% 触控本
		value: hardwareTier{
			laptop:     true,
			touchShare: 0.32,
			threads:    []weighted[int]{{4, 0.3386}, {6, 0.0443}, {8, 0.3059}, {12, 0.2111}, {16, 0.1001}},
			gpuVendors: []weighted[string]{{"Intel", 0.8542}, {"AMD", 0.1458}},
			gpuAllow: func(r string) bool {
				return !strings.Contains(r, "vs_4_1") && !strings.Contains(r, "HD 5850") && !strings.Contains(r, "Arc(TM)") && !strings.Contains(r, "R9 200")
			},
			displays: []weighted[windowsDisplay]{
				{windowsDisplay{1920, 1080, []weighted[float64]{{1, 0.35}, {1.25, 0.45}, {1.5, 0.20}}}, 0.7407},
				{windowsDisplay{1366, 768, []weighted[float64]{{1, 1}}}, 0.1795},
				{windowsDisplay{1920, 1200, []weighted[float64]{{1, 0.30}, {1.25, 0.35}, {1.5, 0.35}}}, 0.0704},
				{windowsDisplay{2560, 1440, []weighted[float64]{{1.25, 0.45}, {1.5, 0.55}}}, 0.0094},
			},
			frameRates:   []weighted[int]{{60, 0.72}, {75, 0.06}, {120, 0.14}, {144, 0.08}},
			highHzMinRes: 1920,
		},
		weight: 0.37,
	},
	{
		// 中端台式机：4–16 线程、Intel/AMD/NVIDIA 现代显卡、1080p/1440p 台式显示器、无触屏
		value: hardwareTier{
			laptop:     false,
			touchShare: 0,
			threads:    []weighted[int]{{4, 0.1798}, {6, 0.0712}, {8, 0.2660}, {12, 0.2823}, {16, 0.2007}},
			gpuVendors: []weighted[string]{{"Intel", 0.6615}, {"AMD", 0.1368}, {"NVIDIA", 0.2017}},
			gpuAllow: func(r string) bool {
				return !strings.Contains(r, "vs_4_1") && !strings.Contains(r, "GTX 480") && !strings.Contains(r, "HD 5850")
			},
			displays: []weighted[windowsDisplay]{
				{windowsDisplay{1920, 1080, []weighted[float64]{{1, 0.72}, {1.25, 0.28}}}, 0.8044},
				{windowsDisplay{1600, 900, []weighted[float64]{{1, 1}}}, 0.0696},
				{windowsDisplay{2560, 1440, []weighted[float64]{{1, 0.65}, {1.25, 0.35}}}, 0.0549},
				{windowsDisplay{1920, 1200, []weighted[float64]{{1, 0.80}, {1.25, 0.20}}}, 0.0372},
				{windowsDisplay{1680, 1050, []weighted[float64]{{1, 1}}}, 0.0339},
			},
			frameRates:   []weighted[int]{{60, 0.52}, {75, 0.12}, {120, 0.10}, {144, 0.18}, {165, 0.08}},
			highHzMinRes: 1920,
		},
		weight: 0.19,
	},
	{
		// 游戏/创作工作站：8–32 线程、独立显卡（NVIDIA/AMD/Intel Arc）、高分高刷或超宽屏、无触屏
		value: hardwareTier{
			laptop:     false,
			touchShare: 0,
			threads:    []weighted[int]{{8, 0.0599}, {12, 0.1377}, {16, 0.1958}, {20, 0.1701}, {22, 0.0154}, {24, 0.2448}, {32, 0.1763}},
			gpuVendors: []weighted[string]{{"NVIDIA", 0.6654}, {"AMD", 0.2314}, {"Intel", 0.1033}},
			gpuAllow: func(r string) bool {
				return strings.Contains(r, "GTX 980") || strings.Contains(r, "R9 200") || strings.Contains(r, "Arc(TM)")
			},
			displays: []weighted[windowsDisplay]{
				{windowsDisplay{1920, 1080, []weighted[float64]{{1, 0.85}, {1.25, 0.15}}}, 0.7338},
				{windowsDisplay{2560, 1440, []weighted[float64]{{1, 0.65}, {1.25, 0.35}}}, 0.1394},
				{windowsDisplay{3440, 1440, []weighted[float64]{{1, 1}}}, 0.0844},
				{windowsDisplay{3840, 2160, []weighted[float64]{{1.25, 0.25}, {1.5, 0.60}, {1.75, 0.15}}}, 0.0424},
			},
			frameRates:   []weighted[int]{{60, 0.18}, {75, 0.04}, {120, 0.14}, {144, 0.38}, {165, 0.26}},
			highHzMinRes: 1920,
		},
		weight: 0.14,
	},
	{
		// 高分超极本/二合一：8–24 线程、现代核显或轻薄独显、HiDPI 1200p/1440p/4K、约 35% 触控屏
		value: hardwareTier{
			laptop:     true,
			touchShare: 0.35,
			threads:    []weighted[int]{{8, 0.1626}, {12, 0.3005}, {16, 0.2592}, {20, 0.1529}, {22, 0.0314}, {24, 0.0935}},
			gpuVendors: []weighted[string]{{"Intel", 0.8107}, {"AMD", 0.1090}, {"NVIDIA", 0.0803}},
			gpuAllow: func(r string) bool {
				return !strings.Contains(r, "vs_4_1") && !strings.Contains(r, "GTX 480") && !strings.Contains(r, "HD 5850") && !strings.Contains(r, "Arc(TM)") && !strings.Contains(r, "R9 200")
			},
			displays: []weighted[windowsDisplay]{
				{windowsDisplay{1920, 1200, []weighted[float64]{{1.25, 0.5}, {1.5, 0.5}}}, 0.4174},
				{windowsDisplay{3840, 2160, []weighted[float64]{{1.5, 0.50}, {1.75, 0.15}, {2, 0.25}, {2.5, 0.10}}}, 0.3026},
				{windowsDisplay{2560, 1440, []weighted[float64]{{1.25, 0.4}, {1.5, 0.6}}}, 0.2800},
			},
			frameRates:   []weighted[int]{{60, 0.50}, {120, 0.38}, {144, 0.12}},
			highHzMinRes: 1920,
		},
		weight: 0.06,
	},
}

// sampleWindowsHardware 按硬件档位联合抽取一组自洽的 Windows 硬件与显示参数
func sampleWindowsHardware() windowsHardwareSample {
	tier := draw(windowsHardwareTiers)
	display := draw(tier.displays)
	scale := draw(display.scales)
	threads := draw(tier.threads)
	vendor := draw(tier.gpuVendors)
	webgl := windowsWebGLForVendor(vendor, tier.gpuAllow)
	frameRate := draw(tier.frameRates)
	if display.width < tier.highHzMinRes && frameRate > 75 {
		frameRate = 60
	}
	touchPoints := 0
	renderer, _ := webgl["webGl:renderer"].(string)
	touchDisplayOK := display.width == 1366 || display.width == 1920 || display.width == 2560 || display.width == 3840
	desktopGPU := strings.Contains(renderer, "GTX 480") || strings.Contains(renderer, "HD 5850") || strings.Contains(renderer, "Arc(TM)") || strings.Contains(renderer, "R9 200")
	if tier.touchShare > 0 && touchDisplayOK && !desktopGPU && rand.Float64() < tier.touchShare {
		touchPoints = draw(windowsTouchPoints)
	}
	var media [3]int
	if tier.laptop || touchPoints > 0 {
		media = draw(laptopMediaDeviceCounts)
	} else {
		media = draw(desktopMediaDeviceCounts)
	}
	return windowsHardwareSample{
		threads:          threads,
		display:          display,
		scale:            scale,
		webgl:            webgl,
		frameRate:        frameRate,
		touchPoints:      touchPoints,
		mediaCounts:      media,
		bookmarksToolbar: rand.Float64() < bookmarksToolbarShare,
		audioSampleRate:  drawAudioSampleRate(),
		audioMaxChannels: drawAudioMaxChannels(tier.laptop || touchPoints > 0),
	}
}

// inferAccountFrameRate 按指纹已保存的显卡与屏幕物理宽度推算显示器刷新率
func inferAccountFrameRate(config map[string]any) int {
	renderer, _ := config["webGl:renderer"].(string)
	width, _ := integer(config, "screen.width")
	dpr, ok := number(config["window.devicePixelRatio"])
	if !ok || dpr <= 0 {
		dpr = 1
	}
	physW := int(math.Round(float64(width) * dpr))
	switch {
	case strings.Contains(renderer, "vs_4_1") || strings.Contains(renderer, "GTX 480") || strings.Contains(renderer, "HD 5850") || physW < 1920:
		return draw([]weighted[int]{{60, 0.92}, {75, 0.08}})
	case strings.Contains(renderer, "GTX 980") || strings.Contains(renderer, "R9 200") || strings.Contains(renderer, "Arc(TM)"):
		return draw([]weighted[int]{{60, 0.30}, {75, 0.06}, {120, 0.14}, {144, 0.32}, {165, 0.18}})
	default:
		return draw([]weighted[int]{{60, 0.70}, {75, 0.08}, {120, 0.14}, {144, 0.08}})
	}
}

// applyWindowsDisplayGeometry 按主屏、缩放与工具栏高度写入屏幕、可用区域与有界面 Windows Firefox 的最大化或浮动窗口几何
// 最大化窗口位于 (-windowBorder, -windowBorder)、外窗四边各超出可用区域 windowBorder，浮动窗口内窗比外窗窄 2 倍 windowBorder；边框与内外窗高度差取有界面 Firefox 158 实测
func applyWindowsDisplayGeometry(config map[string]any, display windowsDisplay, scale float64, chromeHeight int) {
	width := int(math.Round(float64(display.width) / scale))
	height := int(math.Round(float64(display.height) / scale))
	availHeight := height - firefoxTaskbar
	config["screen.width"], config["screen.height"] = width, height
	config["screen.availWidth"], config["screen.availHeight"] = width, availHeight
	config["window.devicePixelRatio"] = scale
	border := windowBorder(config)
	if rand.Float64() < maximizedShare || availHeight-floatingChrome(chromeHeight, scale) < 520 {
		config["window.screenX"], config["window.screenY"] = -border, -border
		config["window.outerWidth"], config["window.outerHeight"] = width+2*border, availHeight+2*border
		config["window.innerWidth"] = width
		config["window.innerHeight"] = availHeight + 2*border - maximizedChrome(chromeHeight, scale)
		return
	}
	outerWidth := int(math.Round(float64(width) * (0.58 + 0.36*rand.Float64())))
	outerHeight := int(math.Round(float64(availHeight) * (0.72 + 0.24*rand.Float64())))
	minOuterH := min(availHeight, max(540, 520+floatingChrome(chromeHeight, scale)))
	outerHeight = min(availHeight, max(outerHeight, minOuterH))
	minOuterW := min(width, max(760, outerHeight+100))
	outerWidth = min(width, max(outerWidth, minOuterW))
	config["window.screenX"], config["window.screenY"] = rand.IntN(width-outerWidth+1), rand.IntN(availHeight-outerHeight+1)
	config["window.outerWidth"], config["window.outerHeight"] = outerWidth, outerHeight
	config["window.innerWidth"] = outerWidth - 2*border
	config["window.innerHeight"] = outerHeight - floatingChrome(chromeHeight, scale)
}

// maximizedChrome 返回最大化窗口外窗与内窗的高度差（CSS 像素），chromeHeight 为顶部界面高度
func maximizedChrome(chromeHeight int, scale float64) int {
	return int(math.Round(float64(chromeHeight) + 18/scale))
}

// floatingChrome 返回浮动窗口外窗与内窗的高度差（CSS 像素），chromeHeight 为顶部界面高度
func floatingChrome(chromeHeight int, scale float64) int {
	return int(math.Round(float64(chromeHeight) - 2 + 11/scale))
}

// windowsWebGLByVendor 按 Firefox 硬件报告的显卡厂商占比抽取一组 Firefox 159 模糊化后的 Windows WebGL 配置，同一厂商内按官方启动器的权重
func windowsWebGLByVendor() map[string]any {
	vendor := draw([]weighted[string]{{"Intel", firefoxGPUVendors["Intel"]}, {"AMD", firefoxGPUVendors["AMD"]}, {"NVIDIA", firefoxGPUVendors["NVIDIA"]}})
	return windowsWebGLForVendor(vendor, nil)
}

// windowsWebGLForVendor 在指定显卡厂商与可选过滤条件下抽取一组 Firefox 159 模糊化后的 Windows WebGL 配置
func windowsWebGLForVendor(vendor string, allow func(renderer string) bool) map[string]any {
	var profiles []weighted[map[string]any]
	var fallback []weighted[map[string]any]
	for _, profile := range windowsWebGLProfiles() {
		renderer, _ := profile.Config["webGl:renderer"].(string)
		if profile.Config["webGl:vendor"] == "Google Inc. ("+vendor+")" && strings.HasSuffix(renderer, ", or similar") {
			item := weighted[map[string]any]{profile.Config, profile.Weight}
			fallback = append(fallback, item)
			if allow == nil || allow(renderer) {
				profiles = append(profiles, item)
			}
		}
	}
	if len(profiles) == 0 {
		profiles = fallback
	}
	return maps.Clone(draw(profiles))
}

func mediaDevicesMap(counts [3]int) map[string]any {
	return map[string]any{"mediaDevices:enabled": true, "mediaDevices:micros": counts[0], "mediaDevices:webcams": counts[1], "mediaDevices:speakers": counts[2]}
}

// windowsLocaleFonts 是 Windows 以该语言为显示语言时自动安装的补充字体与预装东亚字体的本地化族名，英文名与本地化名都列出
var windowsLocaleFonts = map[string][]string{
	"zh-TW": {"DFKai-SB", "標楷體", "MingLiU", "細明體", "PMingLiU", "新細明體", "MingLiU_HKSCS", "細明體_HKSCS", "微軟正黑體", "微軟正黑體 Light", "細明體-ExtB", "新細明體-ExtB", "細明體_HKSCS-ExtB"},
	"zh-CN": {"DengXian", "等线", "DengXian Light", "等线 Light", "FangSong", "仿宋", "KaiTi", "楷体", "SimHei", "黑体", "宋体", "新宋体", "微软雅黑", "微软雅黑 Light"},
	"ja":    {"Meiryo", "メイリオ", "Meiryo UI", "MS Mincho", "ＭＳ 明朝", "MS PMincho", "ＭＳ Ｐ明朝", "Yu Mincho", "游明朝", "游ゴシック", "游ゴシック Light", "游ゴシック Medium", "ＭＳ ゴシック", "ＭＳ Ｐゴシック"},
	"ko":    {"Batang", "바탕", "BatangChe", "바탕체", "Dotum", "돋움", "DotumChe", "돋움체", "Gulim", "굴림", "GulimChe", "굴림체", "Gungsuh", "궁서", "GungsuhChe", "궁서체", "맑은 고딕", "맑은 고딕 Semilight"},
}

// localeFonts 返回语言对应的 Windows 补充字体，繁体中文地区共用 zh-TW
func localeFonts(locale string) []string {
	language, region, _ := strings.Cut(locale, "-")
	switch strings.ToLower(language) {
	case "zh":
		if region == "TW" || region == "HK" || region == "MO" {
			return windowsLocaleFonts["zh-TW"]
		}
		return windowsLocaleFonts["zh-CN"]
	case "ja", "ko":
		return windowsLocaleFonts[strings.ToLower(language)]
	}
	return nil
}
