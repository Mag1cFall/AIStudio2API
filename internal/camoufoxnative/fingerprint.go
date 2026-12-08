package camoufoxnative

import (
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/rhythm"
)

var firefoxVersionPattern = regexp.MustCompile(`\b1[0-9]{2}\.0\b`)

const camoufoxFirefoxMajor = 159

type savedFingerprint struct {
	FirefoxVersion int            `json:"firefox_version"`
	Locale         string         `json:"locale"`
	Timezone       string         `json:"timezone"`
	Config         map[string]any `json:"config"`
	// Rhythm 是账户点击与粘贴的事件节奏
	Rhythm *rhythm.Rhythm `json:"rhythm,omitempty"`
}

// fingerprintMu 串行化账户指纹文件的读写
var fingerprintMu sync.Mutex

// PersistAccountFingerprint 将隔离登录指纹保存到账户目录
func PersistAccountFingerprint(sourceDirectory string, targetDirectory string) error {
	fingerprintMu.Lock()
	defer fingerprintMu.Unlock()
	source := filepath.Join(sourceDirectory, "camoufox-fingerprint.json")
	data, err := os.ReadFile(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取隔离登录 Camoufox 指纹: %w", err)
	}
	var saved savedFingerprint
	if err := json.Unmarshal(data, &saved); err != nil {
		return fmt.Errorf("解析隔离登录 Camoufox 指纹: %w", err)
	}
	if len(saved.Config) == 0 {
		return fmt.Errorf("隔离登录 Camoufox 指纹为空")
	}
	return writeAccountCamoufoxConfig(filepath.Join(targetDirectory, "camoufox-fingerprint.json"), saved)
}

// buildCamoufoxConfig 生成与实际 Camoufox 版本一致的 Windows Firefox 指纹
func buildCamoufoxConfig(ffVersion int, locale string, timezone string) (map[string]any, error) {
	locale = normalizeLocale(locale)
	version := fmt.Sprintf("%d.0", ffVersion)
	userAgent := fmt.Sprintf("Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:%s) Gecko/20100101 Firefox/%s", version, version)
	config := map[string]any{
		"navigator.userAgent":           userAgent,
		"navigator.appVersion":          "5.0 (Windows)",
		"navigator.oscpu":               "Windows NT 10.0; Win64; x64",
		"navigator.platform":            "Win32",
		"navigator.hardwareConcurrency": firefoxHardwareConcurrency(),
		"screen.colorDepth":             24,
		"screen.pixelDepth":             24,
		"headers.User-Agent":            userAgent,
	}
	applyWindowsDisplay(config)
	config["showcursor"] = false
	config["fonts"] = windowsFontSubset(locale)
	maps.Copy(config, windowsWebGLByVendor())
	applyLocaleTimezone(config, locale, timezone)
	normalizeCamoufoxConfig(config)
	return config, nil
}

// loadAccountCamoufoxConfig 按账户复用非敏感 Camoufox 指纹
func loadAccountCamoufoxConfig(storageStatePath string, ffVersion int, locale string, timezone string) (map[string]any, error) {
	locale = normalizeLocale(locale)
	timezone = strings.TrimSpace(timezone)
	if timezone == "" {
		timezone = "UTC"
	}
	path := filepath.Join(filepath.Dir(storageStatePath), "camoufox-fingerprint.json")
	fingerprintMu.Lock()
	defer fingerprintMu.Unlock()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		config, buildErr := buildCamoufoxConfig(ffVersion, locale, timezone)
		if buildErr != nil {
			return nil, buildErr
		}
		account := rhythm.New()
		if writeErr := writeAccountCamoufoxConfig(path, savedFingerprint{FirefoxVersion: ffVersion, Locale: locale, Timezone: timezone, Config: config, Rhythm: &account}); writeErr != nil {
			return nil, writeErr
		}
		return config, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取账户 Camoufox 指纹: %w", err)
	}
	var saved savedFingerprint
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, fmt.Errorf("解析账户 Camoufox 指纹: %w", err)
	}
	if len(saved.Config) == 0 {
		return nil, fmt.Errorf("账户 Camoufox 指纹为空")
	}
	changed := false
	if saved.Rhythm == nil {
		account := rhythm.New()
		saved.Rhythm = &account
		changed = true
	} else if saved.Rhythm.FillMissing() {
		changed = true
	}
	if saved.FirefoxVersion != ffVersion {
		version := fmt.Sprintf("%d.0", ffVersion)
		for _, key := range []string{"navigator.userAgent", "navigator.appVersion", "headers.User-Agent"} {
			if value, ok := saved.Config[key].(string); ok {
				saved.Config[key] = replaceFirefoxVersion(value, version)
			}
		}
		saved.FirefoxVersion = ffVersion
		changed = true
	}
	if saved.Locale != locale || saved.Timezone != timezone {
		applyLocaleTimezone(saved.Config, locale, timezone)
		saved.Locale = locale
		saved.Timezone = timezone
		changed = true
	}
	before, err := json.Marshal(saved.Config)
	if err != nil {
		return nil, fmt.Errorf("编码账户 Camoufox 指纹: %w", err)
	}
	normalizeCamoufoxConfig(saved.Config)
	after, err := json.Marshal(saved.Config)
	if err != nil {
		return nil, fmt.Errorf("编码账户 Camoufox 指纹: %w", err)
	}
	if changed || string(before) != string(after) {
		if err := writeAccountCamoufoxConfig(path, saved); err != nil {
			return nil, err
		}
	}
	return saved.Config, nil
}

func normalizeLocale(locale string) string {
	locale = strings.TrimSpace(locale)
	if locale == "" {
		return "en-US"
	}
	return locale
}

func localeValues(locale string) []string {
	language, _, found := strings.Cut(locale, "-")
	if !found {
		return []string{locale}
	}
	return []string{locale, strings.ToLower(language)}
}

func applyLocaleTimezone(config map[string]any, locale string, timezone string) {
	language, region, found := strings.Cut(locale, "-")
	config["navigator.language"] = locale
	config["locale:language"] = strings.ToLower(language)
	if found {
		config["locale:region"] = strings.ToUpper(region)
	} else {
		delete(config, "locale:region")
	}
	config["locale:all"] = strings.Join(localeValues(locale), ", ")
	config["timezone"] = timezone
	config["voices"] = windowsVoices(locale)
}

// writeAccountCamoufoxConfig 先写入同目录临时文件并刷盘，再以 os.Rename 替换账户指纹文件
func writeAccountCamoufoxConfig(path string, saved savedFingerprint) error {
	encoded, err := json.Marshal(saved)
	if err != nil {
		return fmt.Errorf("编码账户 Camoufox 指纹: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return fmt.Errorf("创建账户 Camoufox 指纹临时文件: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if _, err := temporary.Write(encoded); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("写入账户 Camoufox 指纹: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("同步账户 Camoufox 指纹: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("关闭账户 Camoufox 指纹临时文件: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("写入账户 Camoufox 指纹: %w", err)
	}
	return nil
}

// sessionVariables 是 Firefox 以 root 运行时检查属主的环境变量
var sessionVariables = []string{"HOME", "XDG_RUNTIME_DIR", "XAUTHORITY"}

// camoufoxEnvironment 将指纹 JSON 分片写入 Camoufox 环境变量
func camoufoxEnvironment(config map[string]any) ([]string, error) {
	encoded, err := json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("编码 Camoufox 指纹: %w", err)
	}
	values := make(map[string]string)
	for _, item := range os.Environ() {
		name, value, ok := strings.Cut(item, "=")
		if ok && !strings.HasPrefix(name, "CAMOU_CONFIG_") && (!slices.Contains(sessionVariables, name) || !foreignUserPath(value)) {
			values[name] = value
		}
	}
	const chunkSize = 2047
	for offset, index := 0, 1; offset < len(encoded); index++ {
		end := min(offset+chunkSize, len(encoded))
		for end < len(encoded) && end > offset && !utf8.RuneStart(encoded[end]) {
			end--
		}
		values[fmt.Sprintf("CAMOU_CONFIG_%d", index)] = string(encoded[offset:end])
		offset = end
	}
	env := make([]string, 0, len(values))
	for name, value := range values {
		env = append(env, name+"="+value)
	}
	return env, nil
}

func replaceFirefoxVersion(value, version string) string {
	return firefoxVersionPattern.ReplaceAllString(value, version)
}

// windowsProfileJSON 为 Camoufox 官方启动器的 Windows 字体清单
//
//go:embed windows_profile.json
var windowsProfileJSON []byte

// windowsProfileData 为解析后的 Windows 字体清单
type windowsProfileData struct {
	Fonts                []string `json:"fonts"`
	LegacyLocalizedFonts []string `json:"legacy_localized_fonts"`
}

var windowsProfile = sync.OnceValue(func() windowsProfileData {
	var profile windowsProfileData
	if err := json.Unmarshal(windowsProfileJSON, &profile); err != nil {
		panic(err)
	}
	return profile
})

// windowsWebGLJSON 为 Camoufox 官方 WebGL 数据中支持 WebGL2 的 Windows 条目及其权重
//
//go:embed windows_webgl.json
var windowsWebGLJSON []byte

// windowsWebGLProfile 为一组 Windows 显卡的 WebGL 配置及其出现权重
type windowsWebGLProfile struct {
	Weight float64        `json:"weight"`
	Config map[string]any `json:"config"`
}

var windowsWebGLProfiles = sync.OnceValue(func() []windowsWebGLProfile {
	var profiles []windowsWebGLProfile
	if err := json.Unmarshal(windowsWebGLJSON, &profiles); err != nil {
		panic(err)
	}
	return profiles
})

// windowsFontsJSON 为 Windows 版 Firefox 字体偏好、Camoufox 发行包 Windows 字体的字体族名分组与 Windows 字体替换表
//
//go:embed windows_fonts.json
var windowsFontsJSON []byte

// windowsFontTable 为 Linux 上按 Windows 解析字体所需的偏好、字体族名分组与替换表
type windowsFontTable struct {
	Prefs       map[string]any    `json:"prefs"`
	Families    [][]string        `json:"families"`
	Substitutes map[string]string `json:"substitutes"`
}

var windowsFontData = sync.OnceValue(func() windowsFontTable {
	var table windowsFontTable
	if err := json.Unmarshal(windowsFontsJSON, &table); err != nil {
		panic(err)
	}
	for key, value := range table.Prefs {
		if number, ok := value.(float64); ok {
			table.Prefs[key] = int(number)
		}
	}
	return table
})

// windowsFontAliases 返回发行包中所在字体文件都带有已声明名称的其他字体族名
func windowsFontAliases(fonts []string) []string {
	declared := map[string]bool{}
	for _, font := range fonts {
		declared[strings.ToLower(font)] = true
	}
	allowed := map[string]bool{}
	var names []string
	for _, family := range windowsFontData().Families {
		hit := slices.ContainsFunc(family, func(name string) bool { return declared[strings.ToLower(name)] })
		for _, name := range family {
			key := strings.ToLower(name)
			if declared[key] {
				continue
			}
			if previous, seen := allowed[key]; seen {
				allowed[key] = previous && hit
				continue
			}
			allowed[key] = hit
			names = append(names, name)
		}
	}
	return slices.DeleteFunc(names, func(name string) bool { return !allowed[strings.ToLower(name)] })
}

// windowsEssentialFonts 为 Windows 字体子集必须包含的字体，含各语言版本 Windows 都预装的东亚界面字体
var windowsEssentialFonts = []string{
	"Arial", "Times New Roman", "Courier New", "Verdana", "Georgia",
	"Trebuchet MS", "Tahoma", "Segoe UI", "Calibri", "Cambria Math",
	"Nirmala UI", "Consolas",
	"Microsoft JhengHei", "Microsoft JhengHei UI", "Microsoft YaHei", "Microsoft YaHei UI", "SimSun", "NSimSun", "PMingLiU-ExtB",
	"Yu Gothic", "Yu Gothic UI", "MS Gothic", "MS PGothic", "MS UI Gothic", "Malgun Gothic", "Segoe UI Emoji", "Segoe UI Symbol",
}

// windowsMarkerFonts 为识别 Windows 系统的标记字体
var windowsMarkerFonts = []string{"Segoe UI", "Tahoma", "Cambria Math", "Nirmala UI"}

// windowsFontSubset 返回完整的 Windows 预装基础字体与该语言的 Windows 补充字体，不再随机删减系统自带字体；Windows 宿主机按实装字体过滤
func windowsFontSubset(locale string) []string {
	profile := windowsProfile()
	result := make([]string, 0, len(profile.Fonts)+len(windowsMarkerFonts)+16)
	seen := make(map[string]bool, len(profile.Fonts)+32)
	appendUnique := func(list []string) {
		for _, font := range list {
			if !seen[font] {
				seen[font] = true
				result = append(result, font)
			}
		}
	}
	appendUnique(profile.Fonts)
	appendUnique(windowsMarkerFonts)
	appendUnique(localeFonts(locale))
	return filterWindowsHostFonts(result)
}

// withWindowsEssentialFonts 补全缺失的 Windows 基础预装字体与标记字体，并在 Windows 宿主机按实装字体过滤，避免裁剪发行包声明宿主机不存在的字体
func withWindowsEssentialFonts(fonts []string) []string {
	profile := windowsProfile()
	seen := make(map[string]bool, len(fonts)+len(profile.Fonts))
	result := make([]string, 0, len(fonts)+len(profile.Fonts))
	appendUnique := func(list []string) {
		for _, font := range list {
			if !seen[font] {
				seen[font] = true
				result = append(result, font)
			}
		}
	}
	appendUnique(fonts)
	appendUnique(profile.Fonts)
	appendUnique(windowsEssentialFonts)
	appendUnique(windowsMarkerFonts)
	return filterWindowsHostFonts(result)
}

var (
	windowsHostFontsOnce sync.Once
	windowsHostFontsSet  map[string]bool
)

// installedWindowsFonts 扫描 Windows 宿主机字体目录（支持 TTF/OTF/TTC）与随包 Twemoji Mozilla，返回小写字体族名集合
func installedWindowsFonts() map[string]bool {
	windowsHostFontsOnce.Do(func() {
		if runtime.GOOS != "windows" {
			return
		}
		windir := strings.TrimSpace(os.Getenv("WINDIR"))
		if windir == "" {
			windir = `C:\Windows`
		}
		dirs := []string{filepath.Join(windir, "Fonts")}
		if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
			dirs = append(dirs, filepath.Join(localAppData, "Microsoft", "Windows", "Fonts"))
		}
		installed := map[string]bool{"twemoji mozilla": true}
		foundAny := false
		for _, dir := range dirs {
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				switch strings.ToLower(filepath.Ext(entry.Name())) {
				case ".ttf", ".otf", ".ttc":
					if collectFontFileFamilies(filepath.Join(dir, entry.Name()), installed) {
						foundAny = true
					}
				}
			}
		}
		if foundAny {
			windowsHostFontsSet = installed
		}
	})
	return windowsHostFontsSet
}

// filterWindowsHostFonts 在 Windows 宿主机上滤除本机未安装的字体族名，非 Windows 宿主机或无法扫描字体目录时原样返回
func filterWindowsHostFonts(fonts []string) []string {
	installed := installedWindowsFonts()
	if len(installed) == 0 {
		return fonts
	}
	filtered := make([]string, 0, len(fonts))
	for _, font := range fonts {
		if installed[strings.ToLower(font)] {
			filtered = append(filtered, font)
		}
	}
	if len(filtered) == 0 {
		return fonts
	}
	return filtered
}

// collectFontFileFamilies 读取单个 TTF/OTF/TTC 字体文件的 name 表，把全部 Windows 平台字体族名（含本地化名）写入 out
func collectFontFileFamilies(path string, out map[string]bool) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	header := make([]byte, 12)
	if _, err := io.ReadFull(file, header); err != nil {
		return false
	}
	added := false
	if string(header[:4]) == "ttcf" {
		count := int(binary.BigEndian.Uint32(header[8:12]))
		if count <= 0 || count > 256 {
			return false
		}
		offsets := make([]byte, 4*count)
		if _, err := file.ReadAt(offsets, 12); err != nil {
			return false
		}
		for i := range count {
			off := int64(binary.BigEndian.Uint32(offsets[4*i : 4*i+4]))
			if collectSfntFamilies(file, off, out) {
				added = true
			}
		}
		return added
	}
	return collectSfntFamilies(file, 0, out)
}

// collectSfntFamilies 从 sfnt 表目录偏移处定位并解析 name 表，写入全部 Windows 平台族名（nameID 1/16/21）
func collectSfntFamilies(file *os.File, offset int64, out map[string]bool) bool {
	header := make([]byte, 12)
	if _, err := file.ReadAt(header, offset); err != nil {
		return false
	}
	switch string(header[:4]) {
	case "\x00\x01\x00\x00", "OTTO", "true":
	default:
		return false
	}
	numTables := int(binary.BigEndian.Uint16(header[4:6]))
	if numTables <= 0 || numTables > 256 {
		return false
	}
	directory := make([]byte, 16*numTables)
	if _, err := file.ReadAt(directory, offset+12); err != nil {
		return false
	}
	for i := 0; i < len(directory); i += 16 {
		if string(directory[i:i+4]) != "name" {
			continue
		}
		tableOff := int64(binary.BigEndian.Uint32(directory[i+8 : i+12]))
		tableLen := int(binary.BigEndian.Uint32(directory[i+12 : i+16]))
		if tableLen < 6 || tableLen > 4*1024*1024 {
			return false
		}
		table := make([]byte, tableLen)
		if _, err := file.ReadAt(table, tableOff); err != nil {
			return false
		}
		count := int(binary.BigEndian.Uint16(table[2:4]))
		storageOff := int(binary.BigEndian.Uint16(table[4:6]))
		if storageOff > len(table) {
			return false
		}
		added := false
		for r := range count {
			recOff := 6 + 12*r
			if recOff+12 > len(table) {
				break
			}
			platform := binary.BigEndian.Uint16(table[recOff : recOff+2])
			encoding := binary.BigEndian.Uint16(table[recOff+2 : recOff+4])
			nameID := binary.BigEndian.Uint16(table[recOff+6 : recOff+8])
			length := int(binary.BigEndian.Uint16(table[recOff+8 : recOff+10]))
			strOff := int(binary.BigEndian.Uint16(table[recOff+10 : recOff+12]))
			if platform != 3 || (encoding != 0 && encoding != 1 && encoding != 10) || (nameID != 1 && nameID != 16 && nameID != 21) {
				continue
			}
			start := storageOff + strOff
			if start+length > len(table) || length < 2 {
				continue
			}
			units := make([]uint16, length/2)
			for u := range units {
				units[u] = binary.BigEndian.Uint16(table[start+2*u : start+2*u+2])
			}
			if name := strings.TrimSpace(string(utf16.Decode(units))); name != "" {
				out[strings.ToLower(name)] = true
				added = true
			}
		}
		return added
	}
	return false
}

// fontList 读取配置中的字体名列表
func fontList(value any) []string {
	var fonts []string
	switch items := value.(type) {
	case []string:
		fonts = items
	case []any:
		for _, item := range items {
			font, _ := item.(string)
			fonts = append(fonts, font)
		}
	}
	return fonts
}

// windowsFonts 判断字体列表是否全部来自官方 Windows 字体清单、该语言的 Windows 补充字体或旧版指纹中已保存的 Windows 本地化字体名
func windowsFonts(value any, locale string) bool {
	fonts := fontList(value)
	if len(fonts) == 0 {
		return false
	}
	profile := windowsProfile()
	for _, font := range fonts {
		if !slices.Contains(profile.Fonts, font) && !slices.Contains(localeFonts(locale), font) && !slices.Contains(profile.LegacyLocalizedFonts, font) {
			return false
		}
	}
	return true
}

// windowsVoiceListsJSON 为真实 Windows Firefox 指纹中的语音清单及其出现次数
//
//go:embed windows_voices.json
var windowsVoiceListsJSON []byte

// windowsVoiceList 为一台 Windows 上 Firefox 列出的全部语音（名称:语言:local）与它在真实指纹中的出现次数
type windowsVoiceList struct {
	Weight float64  `json:"weight"`
	Voices []string `json:"voices"`
}

var windowsVoiceLists = sync.OnceValue(func() []windowsVoiceList {
	var lists []windowsVoiceList
	if err := json.Unmarshal(windowsVoiceListsJSON, &lists); err != nil {
		panic(err)
	}
	return lists
})

// voiceLanguages 返回语音清单所属系统的小写语言标签，各语言系统都带的 Zira Desktop 不计，只有它或为空的清单属于英文系统
func voiceLanguages(list windowsVoiceList) []string {
	var languages []string
	for _, entry := range list.Voices {
		parts := strings.Split(entry, ":")
		language := strings.ToLower(parts[len(parts)-2])
		if !strings.HasPrefix(entry, "Microsoft Zira Desktop ") && !slices.Contains(languages, language) {
			languages = append(languages, language)
		}
	}
	if len(languages) == 0 {
		return []string{"en-us"}
	}
	return languages
}

// windowsVoices 按出现次数从含账户语言语音的真实 Windows Firefox 语音清单中抽取一份：先找同一语言标签，再找同一语言，都没有时取只有英文语音的清单；Firefox 158 不标默认语音
func windowsVoices(locale string) []map[string]any {
	tag := strings.ToLower(locale)
	prefix, _, _ := strings.Cut(tag, "-")
	english := func(language string) bool { return strings.HasPrefix(language, "en-") }
	matches := []func([]string) bool{
		func(languages []string) bool { return slices.Contains(languages, tag) },
		func(languages []string) bool {
			return slices.ContainsFunc(languages, func(language string) bool { return strings.HasPrefix(language, prefix+"-") })
		},
		func(languages []string) bool {
			return !slices.ContainsFunc(languages, func(language string) bool { return !english(language) })
		},
	}
	var lists []weighted[windowsVoiceList]
	for _, match := range matches {
		for _, list := range windowsVoiceLists() {
			if match(voiceLanguages(list)) {
				lists = append(lists, weighted[windowsVoiceList]{list, list.Weight})
			}
		}
		if len(lists) > 0 {
			break
		}
	}
	list := draw(lists)
	voices := make([]map[string]any, 0, len(list.Voices))
	for _, entry := range list.Voices {
		last := strings.LastIndex(entry, ":")
		separator := strings.LastIndex(entry[:last], ":")
		name, language := entry[:separator], entry[separator+1:last]
		voices = append(voices, map[string]any{
			"name":           name,
			"lang":           language,
			"voiceUri":       "urn:moz-tts:sapi:" + name + "?" + language,
			"isDefault":      false,
			"isLocalService": entry[last+1:] == "local",
		})
	}
	return voices
}

// truthy 按官方启动器规则判断 BrowserForge 取值是否写入配置
func truthy(value any) bool {
	switch item := value.(type) {
	case nil:
		return false
	case bool:
		return item
	case int:
		return item != 0
	case float64:
		return item != 0
	case string:
		return item != ""
	case []string:
		return len(item) > 0
	case []any:
		return len(item) > 0
	default:
		return true
	}
}

// normalizeCamoufoxConfig 按官方启动器修正指纹中的空值、隐私信号、窗口几何、字体、WebGL 与媒体设备，删除 Camoufox 已移除的配置项；指纹为没有触屏、窗口在主屏上的 Windows 桌面，可用区域取 Firefox 158 指纹保护报告的值，字体含 Windows 必有字体
func normalizeCamoufoxConfig(config map[string]any) {
	for key, value := range config {
		derived := strings.HasPrefix(key, "navigator.") || strings.HasPrefix(key, "screen.") ||
			strings.HasPrefix(key, "window.") || strings.HasPrefix(key, "battery:")
		if derived && key != "window.screenX" && key != "window.screenY" && !truthy(value) {
			delete(config, key)
		}
	}
	for _, key := range []string{
		"window.history.length", "canvas:aaOffset", "canvas:aaCapOffset", "canvas:seed", "audio:seed", "fonts:spacing_seed",
		"navigator.doNotTrack", "navigator.globalPrivacyControl",
		"navigator.appCodeName", "navigator.appName", "navigator.languages", "navigator.product",
		"webGl:contextAttributes", "webGl2:contextAttributes", "allowMainWorld",
		"headers.Accept-Encoding", "headers.Accept-Language",
		"battery:charging", "battery:chargingTime", "battery:dischargingTime", "battery:level",
	} {
		delete(config, key)
	}
	language, _ := config["navigator.language"].(string)
	if !windowsFonts(config["fonts"], language) {
		config["fonts"] = windowsFontSubset(language)
	}
	config["fonts"] = withWindowsEssentialFonts(fontList(config["fonts"]))
	delete(config, "navigator.maxTouchPoints")
	delete(config, "screen.availLeft")
	delete(config, "screen.availTop")
	renderer, hasRenderer := config["webGl:renderer"].(string)
	vendor, _ := config["webGl:vendor"].(string)
	if !hasRenderer || strings.Contains(vendor, "Microsoft") || strings.Contains(renderer, "Microsoft Basic Render Driver") {
		for key := range config {
			if strings.HasPrefix(key, "webGl:") || strings.HasPrefix(key, "webGl2:") {
				delete(config, key)
			}
		}
		maps.Copy(config, windowsWebGLByVendor())
	} else {
		ensureWebGLExtensions(config, "webGl:supportedExtensions", windowsWebGL1RequiredExtensions)
		ensureWebGLExtensions(config, "webGl2:supportedExtensions", windowsWebGL2RequiredExtensions)
	}
	hasMediaDevices := false
	for key := range config {
		hasMediaDevices = hasMediaDevices || strings.HasPrefix(key, "mediaDevices:")
	}
	if !hasMediaDevices {
		maps.Copy(config, windowsMediaDevices())
	} else {
		micros, _ := integer(config, "mediaDevices:micros")
		webcams, _ := integer(config, "mediaDevices:webcams")
		speakers, hasSpeakers := integer(config, "mediaDevices:speakers")
		if hasSpeakers && micros > 0 && webcams > 0 && speakers == 0 {
			config["mediaDevices:speakers"] = 1
		}
	}
	normalizeVoices(config, language)
	reportAvailArea(config)
	normalizeLegacyDisplay(config)
	clampWindowDimensions(config)
	clampWindowPosition(config)
}

// hasLocaleVoiceCatalog 判断 windowsVoiceLists 中是否存在匹配 locale 语种的真实 Windows SAPI 语音清单
func hasLocaleVoiceCatalog(locale string) bool {
	tag := strings.ToLower(strings.TrimSpace(locale))
	if tag == "" {
		return false
	}
	prefix, _, _ := strings.Cut(tag, "-")
	for _, list := range windowsVoiceLists() {
		langs := voiceLanguages(list)
		if slices.Contains(langs, tag) || slices.ContainsFunc(langs, func(l string) bool { return strings.HasPrefix(l, prefix+"-") }) {
			return true
		}
	}
	return false
}

// normalizeVoices 迁移旧版 53 语音全集、与账户语种失配的语音（如 ja-JP 仅有英文语音）以及非真实的 isDefault=true，保持合法现存语音不变
func normalizeVoices(config map[string]any, locale string) {
	raw, ok := config["voices"]
	if !ok || raw == nil {
		return
	}
	var items []map[string]any
	switch typed := raw.(type) {
	case []map[string]any:
		items = typed
	case []any:
		items = make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			if m, ok := entry.(map[string]any); ok {
				items = append(items, m)
			}
		}
	default:
		return
	}
	if len(items) == 0 {
		return
	}
	needRedraw := len(items) > 25
	if !needRedraw && hasLocaleVoiceCatalog(locale) {
		tag := strings.ToLower(strings.TrimSpace(locale))
		prefix, _, _ := strings.Cut(tag, "-")
		matched := false
		for _, item := range items {
			lang := strings.ToLower(strings.TrimSpace(fmt.Sprint(item["lang"])))
			if lang == tag || strings.HasPrefix(lang, prefix+"-") {
				matched = true
				break
			}
		}
		if !matched {
			needRedraw = true
		}
	}
	if needRedraw {
		config["voices"] = windowsVoices(normalizeLocale(locale))
		return
	}
	for _, item := range items {
		if def, _ := item["isDefault"].(bool); def {
			item["isDefault"] = false
		}
	}
}

// inferDisplayScale 从已知 Windows 桌面屏幕分辨率推算缺失的 devicePixelRatio，未匹配时取 1
func inferDisplayScale(width, height int) float64 {
	for _, item := range firefoxDisplays {
		if item.value.width == width && item.value.height == height {
			return 1
		}
	}
	for _, item := range firefoxDisplays {
		for _, scale := range item.value.scales {
			if int(math.Round(float64(item.value.width)/scale.value)) == width && int(math.Round(float64(item.value.height)/scale.value)) == height {
				return scale.value
			}
		}
	}
	return 1
}

// normalizeLegacyDisplay 为缺失 devicePixelRatio 或内窗尺寸的旧账户一次性补齐与真实 Windows Firefox 一致的窗口几何，保留原有屏幕尺寸
func normalizeLegacyDisplay(config map[string]any) {
	width, _ := integer(config, "screen.width")
	height, _ := integer(config, "screen.height")
	if width == 0 || height == 0 {
		return
	}
	scale, hasDPR := number(config["window.devicePixelRatio"])
	if !hasDPR || scale <= 0 {
		scale = inferDisplayScale(width, height)
		config["window.devicePixelRatio"] = scale
	}
	_, hasInnerW := integer(config, "window.innerWidth")
	_, hasInnerH := integer(config, "window.innerHeight")
	if hasInnerW && hasInnerH {
		return
	}
	border := windowBorder(config)
	availHeight := height - firefoxTaskbar
	outerW, _ := integer(config, "window.outerWidth")
	outerH, _ := integer(config, "window.outerHeight")
	sx, hasSX := integer(config, "window.screenX")
	sy, hasSY := integer(config, "window.screenY")
	if outerW == width && (!hasSX || sx == 0) && (!hasSY || sy == 0) {
		config["window.screenX"], config["window.screenY"] = -border, -border
		config["window.outerWidth"], config["window.outerHeight"] = width+2*border, availHeight+2*border
		config["window.innerWidth"] = width
		config["window.innerHeight"] = availHeight + 2*border - int(math.Round(85+18/scale))
		return
	}
	if !hasInnerW && outerW > 0 {
		config["window.innerWidth"] = max(1, outerW-2*border)
	}
	if !hasInnerH && outerH > 0 {
		config["window.innerHeight"] = max(1, outerH-int(math.Round(83+11/scale)))
	}
}

// windowsWebGL1RequiredExtensions 与 windowsWebGL2RequiredExtensions 为 Firefox 159 Windows ANGLE D3D11 必有扩展
var (
	windowsWebGL1RequiredExtensions = []string{"EXT_clip_control", "EXT_depth_clamp", "EXT_polygon_offset_clamp", "EXT_texture_mirror_clamp_to_edge"}
	windowsWebGL2RequiredExtensions = []string{"EXT_clip_control", "EXT_depth_clamp", "EXT_polygon_offset_clamp", "EXT_texture_mirror_clamp_to_edge", "EXT_texture_norm16"}
)

// ensureWebGLExtensions 在已保存指纹的 WebGL 扩展列表中补齐缺失的必有扩展并按 Firefox 大小写不敏感顺序排列
func ensureWebGLExtensions(config map[string]any, key string, required []string) {
	exts := fontList(config[key])
	if len(exts) == 0 {
		return
	}
	missing := false
	for _, req := range required {
		if !slices.Contains(exts, req) {
			missing = true
			break
		}
	}
	if !missing {
		return
	}
	updated := slices.Clone(exts)
	for _, req := range required {
		if !slices.Contains(updated, req) {
			updated = append(updated, req)
		}
	}
	slices.SortFunc(updated, func(a, b string) int {
		return strings.Compare(strings.ToLower(a), strings.ToLower(b))
	})
	config[key] = updated
}

// integer 读取配置中的整数值
func integer(config map[string]any, key string) (int, bool) {
	value, ok := number(config[key])
	return int(value), ok
}

// reportAvailArea 按 Firefox 158 在 Windows 上的指纹保护写入可用区域：宽为屏幕宽，高为屏幕高减 firefoxTaskbar
func reportAvailArea(config map[string]any) {
	width, _ := integer(config, "screen.width")
	height, _ := integer(config, "screen.height")
	if width == 0 || height == 0 {
		return
	}
	config["screen.availWidth"] = width
	config["screen.availHeight"] = height - firefoxTaskbar
}

// windowBorder 返回 Firefox 窗口 9 个物理像素边框按 devicePixelRatio 折算的 CSS 像素数，没有 devicePixelRatio 时为 0
func windowBorder(config map[string]any) int {
	ratio, ok := number(config["window.devicePixelRatio"])
	if !ok || ratio <= 0 {
		return 0
	}
	return int(math.Round(9 / ratio))
}

// windowsTaskbarMin 是 Windows 任务栏以 DIP 计的最小高度（Windows 10）
const windowsTaskbarMin = 40

// clampWindowDimensions 保证两个方向上 inner 不大于 outer、outer 不大于 Windows 工作区加两侧边框：工作区宽为屏幕宽，高最多为屏幕高减 windowsTaskbarMin
func clampWindowDimensions(config map[string]any) {
	border := windowBorder(config)
	for _, axis := range []string{"Width", "Height"} {
		screen, _ := integer(config, "screen."+strings.ToLower(axis))
		outer, _ := integer(config, "window.outer"+axis)
		inner, _ := integer(config, "window.inner"+axis)
		outerCap := 0
		if screen != 0 {
			outerCap = screen + 2*border
			if axis == "Height" {
				outerCap -= windowsTaskbarMin
			}
		}
		if outer != 0 && outerCap != 0 && outer > outerCap {
			chrome := 0
			if inner != 0 {
				chrome = max(0, outer-inner)
			}
			config["window.outer"+axis] = outerCap
			outer = outerCap
			if inner != 0 {
				inner = max(1, outerCap-chrome)
				config["window.inner"+axis] = inner
			}
		}
		if inner != 0 && outer != 0 && inner > outer {
			config["window.inner"+axis] = outer
		}
	}
}

// clampWindowPosition 保证窗口除两侧边框外位于 Windows 工作区内：水平在屏幕内，垂直底边不超过屏幕高减 windowsTaskbarMin 加边框
func clampWindowPosition(config map[string]any) {
	border := windowBorder(config)
	for axis, key := range map[string]string{"Width": "window.screenX", "Height": "window.screenY"} {
		screen, _ := integer(config, "screen."+strings.ToLower(axis))
		outer, _ := integer(config, "window.outer"+axis)
		position, ok := integer(config, key)
		if !ok || screen == 0 || outer == 0 {
			continue
		}
		limit := screen - outer + border
		if axis == "Height" {
			limit -= windowsTaskbarMin
		}
		config[key] = max(-border, min(position, limit))
	}
}
