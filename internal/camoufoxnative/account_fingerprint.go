package camoufoxnative

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
)

// PointerStyle 描述一个账户的鼠标移动速度、微弧偏好与点击落点分布
type PointerStyle struct {
	// MoveScale 是指针移动总时长的个人倍率（0.80–1.20，均值 1.0）
	MoveScale float64 `json:"move_scale"`
	// CurveScale 是微弧偏离距离的比例系数（0.04–0.12）
	CurveScale float64 `json:"curve_scale"`
	// CurveBias 是微弧左右弯向的个人倾向（-0.35 至 +0.35）
	CurveBias float64 `json:"curve_bias"`
	// LandingSigma 是目标矩形内截断高斯落点的标准差比例（0.11–0.17）
	LandingSigma float64 `json:"landing_sigma"`
	// LandingBiasX 与 LandingBiasY 是目标矩形内的个人中心偏移（-0.06 至 +0.06）
	LandingBiasX float64 `json:"landing_bias_x"`
	LandingBiasY float64 `json:"landing_bias_y"`
}

// AccountProfile 是账户在配色、刷新率、书签栏、初始历史条数、音频输出与鼠标风格上的持久化特征
type AccountProfile struct {
	// ColorScheme 为网页配色偏好（"dark" 或 "light"）
	ColorScheme string `json:"color_scheme"`
	// FrameRate 为显示器刷新率（Hz：60、75、120、144、165）
	FrameRate int `json:"frame_rate"`
	// BookmarksToolbar 表示浏览器是否常驻显示书签工具栏
	BookmarksToolbar bool `json:"bookmarks_toolbar"`
	// HistoryLength 为新标签页载入 AI Studio 时的初始 history.length（1–3）
	HistoryLength int `json:"history_length"`
	// AudioSampleRate 为 AudioContext 默认采样率（Hz：48000 或 44100）
	AudioSampleRate int `json:"audio_sample_rate"`
	// AudioMaxChannels 为 AudioContext 最大声道数（2、6 或 8）
	AudioMaxChannels int `json:"audio_max_channels"`
	// Pointer 为账户鼠标移动与点击落点风格
	Pointer PointerStyle `json:"pointer"`
}

// AccountFingerprint 返回账户固定 Camoufox 指纹配置，不存在时按当前版本生成并保存
func AccountFingerprint(options Options) (map[string]any, error) {
	return loadAccountCamoufoxConfig(options.StorageStatePath, camoufoxFirefoxMajor, options.Locale, options.Timezone)
}

// AccountProfileConfig 返回账户保存的持久化外观与行为特征，指纹不存在时一并生成并保存
func AccountProfileConfig(options Options) (AccountProfile, error) {
	if _, err := AccountFingerprint(options); err != nil {
		return AccountProfile{}, err
	}
	return loadAccountProfile(options.StorageStatePath)
}

// loadAccountProfile 读取账户指纹文件中保存的持久化外观与行为特征
func loadAccountProfile(storageStatePath string) (AccountProfile, error) {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(storageStatePath), "camoufox-fingerprint.json"))
	if err != nil {
		return AccountProfile{}, fmt.Errorf("读取账户 Camoufox 指纹: %w", err)
	}
	var saved savedFingerprint
	if err := json.Unmarshal(data, &saved); err != nil {
		return AccountProfile{}, fmt.Errorf("解析账户 Camoufox 指纹: %w", err)
	}
	if saved.Profile == nil {
		return AccountProfile{}, errors.New("账户 Camoufox 指纹缺少行为特征")
	}
	return *saved.Profile, nil
}

// newAccountProfile 按真实桌面分布生成账户配色、刷新率、书签栏、历史条数、音频输出与鼠标风格
func newAccountProfile(frameRate int, bookmarksToolbar bool, audioSampleRate int, audioMaxChannels int) AccountProfile {
	if audioSampleRate <= 0 {
		audioSampleRate = drawAudioSampleRate()
	}
	if audioMaxChannels <= 0 {
		audioMaxChannels = 2
	}
	return AccountProfile{
		ColorScheme:      drawColorScheme(),
		FrameRate:        frameRate,
		BookmarksToolbar: bookmarksToolbar,
		HistoryLength:    drawHistoryLength(),
		AudioSampleRate:  audioSampleRate,
		AudioMaxChannels: audioMaxChannels,
		Pointer:          newPointerStyle(),
	}
}

// fillMissing 为旧指纹中缺失的持久化外观与行为特征一次性按真实分布补齐，已有字段保持不变
func (profile *AccountProfile) fillMissing(config map[string]any) bool {
	changed := false
	if profile.ColorScheme != "dark" && profile.ColorScheme != "light" {
		profile.ColorScheme = drawColorScheme()
		changed = true
	}
	if profile.FrameRate <= 0 {
		profile.FrameRate = inferAccountFrameRate(config)
		changed = true
	}
	if profile.HistoryLength < 1 || profile.HistoryLength > 3 {
		profile.HistoryLength = drawHistoryLength()
		changed = true
	}
	if profile.AudioSampleRate != 44100 && profile.AudioSampleRate != 48000 {
		profile.AudioSampleRate = drawAudioSampleRate()
		changed = true
	}
	if profile.AudioMaxChannels <= 0 {
		profile.AudioMaxChannels = drawAudioMaxChannels(false)
		changed = true
	}
	if profile.Pointer.fillMissing() {
		changed = true
	}
	return changed
}

// drawAudioSampleRate 按 Windows WASAPI 默认采样率分布抽取 48000 Hz（78%）或 44100 Hz（22%）
func drawAudioSampleRate() int {
	if rand.Float64() < 0.78 {
		return 48000
	}
	return 44100
}

// drawAudioMaxChannels 按 Windows 音频设备声道分布抽取最大声道数：笔记本固定 2 声道，台式机 92% 为 2 声道、5% 为 5.1（6）、3% 为 7.1（8）
func drawAudioMaxChannels(laptop bool) int {
	if laptop {
		return 2
	}
	return draw([]weighted[int]{{2, 0.92}, {6, 0.05}, {8, 0.03}})
}

// drawColorScheme 按桌面用户配色分布抽取亮暗主题（约 55% 暗色、45% 亮色）
func drawColorScheme() string {
	if rand.Float64() < 0.55 {
		return "dark"
	}
	return "light"
}

// drawHistoryLength 按真实浏览器新开页进入站点的历史深度分布抽取 1–3（1 占 25%、2 占 50%、3 占 25%）
func drawHistoryLength() int {
	return draw([]weighted[int]{{1, 0.25}, {2, 0.50}, {3, 0.25}})
}

// applyAccountProfilePreferences 把账户持久化的配色、刷新率、书签栏写入 Firefox 启动首选项，并将 intl.locale.requested 收敛至 Camoufox 内置语言包防止未打包语种阻塞 session.new
func applyAccountProfilePreferences(prefs map[string]any, profile AccountProfile, options Options) {
	if req, ok := prefs["intl.locale.requested"].(string); ok && req != "" {
		prefs["intl.locale.requested"] = packagedUILocale(req)
	}
	switch profile.ColorScheme {
	case "dark":
		prefs["layout.css.prefers-color-scheme.content-override"] = 0
	case "light":
		prefs["layout.css.prefers-color-scheme.content-override"] = 1
	}
	if options.Headless && !options.liveView && profile.FrameRate > 0 {
		prefs["layout.frame_rate"] = profile.FrameRate
	}
	if profile.BookmarksToolbar {
		prefs["browser.toolbars.bookmarks.visibility"] = "always"
	}
}

// applyAccountProfileLaunchConfig 在启动期配置副本上补齐账户持久化音频采样率与声道数，避免 Windows 宿主机透传本机声卡参数
func applyAccountProfileLaunchConfig(config map[string]any, profile AccountProfile) {
	if profile.AudioSampleRate > 0 {
		config["AudioContext:sampleRate"] = profile.AudioSampleRate
	}
	if profile.AudioMaxChannels > 0 {
		config["AudioContext:maxChannelCount"] = profile.AudioMaxChannels
	}
}

// accountHistoryPreNavURLs 返回新标签页在导航到官网前需本地预导航的零网络 data URL 列表，使 history.length 落在 profile.HistoryLength
func accountHistoryPreNavURLs(profile AccountProfile) []string {
	switch {
	case profile.HistoryLength <= 1:
		return nil
	case profile.HistoryLength == 2:
		return []string{"data:text/html,"}
	default:
		return []string{"data:text/html,", "data:text/html,2"}
	}
}
