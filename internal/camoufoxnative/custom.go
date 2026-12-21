package camoufoxnative

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	camoufoxVersionsDirName        = "camoufox-versions"
	camoufoxMinSharedBrowserLabel  = "159.0-beta.44-stealth.2"
	camoufoxMinSkipPaintLabel      = "159.0-beta.44-stealth.2"
	camoufoxMinBiDiStealthLabel    = "159.0-beta.43-stealth.1"
	camoufoxMinLocaleFixesLabel    = "159.0-beta.44-stealth.1"
	camoufoxDefaultReleasesAPIURL  = "https://api.github.com/repos/Mag1cFall/camoufox/releases?per_page=100"
	camoufoxNoticeScanBufferBytes  = 256 * 1024
	camoufoxNoticeScanOverlapBytes = 128
)

// camoufoxReleasesAPIURL 是读取可用 Camoufox Release 列表的 GitHub API 地址，供测试替换
var camoufoxReleasesAPIURL = camoufoxDefaultReleasesAPIURL

// CamoufoxCapabilities 描述一个 Camoufox 构建具备的本产品自建改动能力
type CamoufoxCapabilities struct {
	SharedBrowser       bool `json:"shared_browser"`
	SkipPaint           bool `json:"skip_paint"`
	BiDiStealth         bool `json:"bidi_stealth"`
	LocaleTimezoneFixes bool `json:"locale_timezone_fixes"`
}

// CamoufoxBuildInfo 是已定位 Camoufox 可执行文件的版本、不一致提醒与功能支持信息
type CamoufoxBuildInfo struct {
	Path                string               `json:"path"`
	Version             string               `json:"version"`
	BuildID             string               `json:"build_id,omitempty"`
	FirefoxMajor        int                  `json:"firefox_major"`
	Builtin             bool                 `json:"builtin"`
	SameMajor           bool                 `json:"same_major"`
	Warning             string               `json:"warning,omitempty"`
	Capabilities        CamoufoxCapabilities `json:"capabilities"`
	UnavailableFeatures []string             `json:"unavailable_features,omitempty"`
}

// ReleaseVersion 是 Mag1cFall/camoufox 上的一个浏览器发行版本条目
type ReleaseVersion struct {
	Tag          string `json:"tag"`
	Version      string `json:"version"`
	Builtin      bool   `json:"builtin"`
	SameMajor    bool   `json:"same_major"`
	FirefoxMajor int    `json:"firefox_major"`
	HasAsset     bool   `json:"has_asset"`
	Asset        string `json:"asset,omitempty"`
	Size         int64  `json:"size,omitempty"`
	PublishedAt  string `json:"published_at,omitempty"`
	Installed    bool   `json:"installed"`
}

// ReleaseCatalog 是管理端读取的可用 Camoufox 版本列表响应
type ReleaseCatalog struct {
	BuiltinVersion string           `json:"builtin_version"`
	FirefoxMajor   int              `json:"firefox_major"`
	Versions       []ReleaseVersion `json:"versions"`
}

// LocalInstallation 是自动识别到的本机 Camoufox 安装信息
type LocalInstallation struct {
	Path                string   `json:"path"`
	Dir                 string   `json:"dir"`
	Version             string   `json:"version"`
	Source              string   `json:"source"`
	Builtin             bool     `json:"builtin"`
	SameMajor           bool     `json:"same_major"`
	FirefoxMajor        int      `json:"firefox_major"`
	Warning             string   `json:"warning,omitempty"`
	UnavailableFeatures []string `json:"unavailable_features,omitempty"`
}

// LocalCatalog 是管理端读取的本机已安装 Camoufox 列表响应
type LocalCatalog struct {
	BuiltinVersion string              `json:"builtin_version"`
	FirefoxMajor   int                 `json:"firefox_major"`
	Installations  []LocalInstallation `json:"installations"`
}

// sourceState 保存当前进程生效的自定义 Camoufox 来源配置与变更世代
var sourceState struct {
	mu         sync.Mutex
	configured bool
	path       string
	version    string
	gen        uint64
}

// ConfigureSource 设置管理配置提供的 CAMOUFOX_PATH 与 CAMOUFOX_VERSION，来源变化时清理解析缓存
func ConfigureSource(path string, version string) {
	path = strings.TrimSpace(path)
	version = strings.TrimSpace(version)
	sourceState.mu.Lock()
	changed := !sourceState.configured || sourceState.path != path || sourceState.version != version
	sourceState.configured = true
	sourceState.path = path
	sourceState.version = version
	if changed {
		sourceState.gen++
	}
	sourceState.mu.Unlock()
	if changed {
		preparation.mu.Lock()
		preparation.path = ""
		preparation.failure = nil
		preparation.mu.Unlock()
		buildNoticeCache.mu.Lock()
		buildNoticeCache.valid = false
		buildNoticeCache.mu.Unlock()
	}
}

func currentSource() (string, string, uint64) {
	sourceState.mu.Lock()
	defer sourceState.mu.Unlock()
	if !sourceState.configured {
		return strings.TrimSpace(os.Getenv("CAMOUFOX_PATH")), strings.TrimSpace(os.Getenv("CAMOUFOX_VERSION")), sourceState.gen
	}
	return sourceState.path, sourceState.version, sourceState.gen
}

func currentSourceGen() uint64 {
	sourceState.mu.Lock()
	defer sourceState.mu.Unlock()
	return sourceState.gen
}

// BuiltinVersion 返回本产品内置对齐的 Camoufox 发行版本
func BuiltinVersion() string {
	return camoufoxRelease
}

// FirefoxMajor 返回本产品账户指纹固定使用的 Firefox 主版本
func FirefoxMajor() int {
	return camoufoxFirefoxMajor
}

// NormalizeReleaseVersion 去掉版本标签空白与前导 v，返回裸版本号与带 v 的 Release 标签
func NormalizeReleaseVersion(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	version := strings.TrimPrefix(strings.TrimPrefix(trimmed, "v"), "V")
	if version == "" {
		return "", ""
	}
	return version, "v" + version
}

// ParseFirefoxMajor 从 Camoufox 版本字符串开头解析 Firefox 主版本号
func ParseFirefoxMajor(version string) (int, bool) {
	bare, _ := NormalizeReleaseVersion(version)
	if bare == "" {
		return 0, false
	}
	end := 0
	for end < len(bare) && bare[end] >= '0' && bare[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	major, err := strconv.Atoi(bare[:end])
	if err != nil || major <= 0 {
		return 0, false
	}
	return major, true
}

// ValidateReleaseVersion 校验 CAMOUFOX_VERSION 格式合法性（不限制主版本，返回规范化裸版本号）
func ValidateReleaseVersion(raw string) (string, error) {
	version, _ := NormalizeReleaseVersion(raw)
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	if version == "" || strings.ContainsAny(version, `/\:*?"<>|`) || strings.Contains(version, "..") || strings.ContainsAny(version, " \t\r\n") {
		return "", fmt.Errorf("CAMOUFOX_VERSION %q 格式无效", raw)
	}
	if _, ok := ParseFirefoxMajor(version); !ok {
		return "", fmt.Errorf("CAMOUFOX_VERSION %q 不是有效的浏览器版本标签", raw)
	}
	return version, nil
}

// camoufoxVersionWarning 构造实际版本与内置版本不一致时的提醒文案
func camoufoxVersionWarning(version string) string {
	bare, _ := NormalizeReleaseVersion(version)
	if bare == "" || bare == camoufoxRelease {
		return ""
	}
	major, ok := ParseFirefoxMajor(bare)
	if ok && major != camoufoxFirefoxMajor {
		return fmt.Sprintf("当前使用的 Camoufox 版本为 %s（Firefox %d），内置版本为 %s（Firefox %d），账户指纹按内置版本生成，两者不一致，未随本版本验证过，不建议使用", bare, major, camoufoxRelease, camoufoxFirefoxMajor)
	}
	return fmt.Sprintf("当前使用的 Camoufox 版本为 %s，内置版本为 %s，未随本版本验证过，不建议使用", bare, camoufoxRelease)
}

// ValidateExecutablePath 校验 CAMOUFOX_PATH（可执行文件本体或安装目录）并读取版本与能力信息
func ValidateExecutablePath(path string) (string, CamoufoxBuildInfo, error) {
	return validateExecutablePathForOS(path, runtime.GOOS)
}

func validateExecutablePathForOS(raw string, hostOS string) (string, CamoufoxBuildInfo, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", CamoufoxBuildInfo{}, errors.New("Camoufox 路径为空")
	}
	absolute, err := filepath.Abs(trimmed)
	if err != nil {
		return "", CamoufoxBuildInfo{}, fmt.Errorf("解析 Camoufox 路径: %w", err)
	}
	info, err := os.Stat(absolute)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", CamoufoxBuildInfo{}, fmt.Errorf("Camoufox 路径不存在: %s", absolute)
		}
		return "", CamoufoxBuildInfo{}, fmt.Errorf("读取 Camoufox 路径: %w", err)
	}
	executable := absolute
	if info.IsDir() {
		resolved, resolveErr := resolveExecutableInDir(absolute, hostOS)
		if resolveErr != nil {
			return "", CamoufoxBuildInfo{}, resolveErr
		}
		executable = resolved
	}
	build, err := inspectBuild(executable, hostOS)
	if err != nil {
		return "", CamoufoxBuildInfo{}, err
	}
	return executable, build, nil
}

// resolveExecutableInDir 在给定的 Camoufox 安装目录（或 macOS .app）内定位可执行文件
func resolveExecutableInDir(dir string, hostOS string) (string, error) {
	var candidates []string
	switch hostOS {
	case "windows":
		candidates = []string{filepath.Join(dir, "camoufox.exe")}
	case "linux":
		candidates = []string{
			filepath.Join(dir, "camoufox-bin"),
			filepath.Join(dir, "camoufox"),
		}
	case "darwin":
		candidates = []string{
			filepath.Join(dir, "Camoufox.app", "Contents", "MacOS", "camoufox"),
			filepath.Join(dir, "Contents", "MacOS", "camoufox"),
			filepath.Join(dir, "camoufox"),
		}
	default:
		return "", fmt.Errorf("Camoufox 不支持 %s", hostOS)
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("目录 %s 中没有找到 Camoufox 可执行文件", dir)
}

// IsCamoufoxExecutableName 判断文件名是否为各平台 Camoufox 可执行文件
func IsCamoufoxExecutableName(name string) bool {
	switch strings.ToLower(name) {
	case "camoufox.exe", "camoufox-bin", "camoufox":
		return true
	default:
		return false
	}
}

// InspectBuild 读取可执行文件旁的版本与自建改动能力信息
func InspectBuild(executable string) (CamoufoxBuildInfo, error) {
	return inspectBuild(executable, runtime.GOOS)
}

func inspectBuild(executable string, hostOS string) (CamoufoxBuildInfo, error) {
	absolute, err := requireRegularExecutable(executable)
	if err != nil {
		return CamoufoxBuildInfo{}, fmt.Errorf("不是有效的 Camoufox（%w）", err)
	}
	version, buildID, err := camoufoxVersionAndBuildID(absolute)
	if err != nil {
		return CamoufoxBuildInfo{}, fmt.Errorf("不是有效的 Camoufox（%w）", err)
	}
	bare, _ := NormalizeReleaseVersion(version)
	major, _ := ParseFirefoxMajor(bare)
	caps := detectCapabilities(absolute, bare, hostOS)
	build := CamoufoxBuildInfo{
		Path:                absolute,
		Version:             bare,
		BuildID:             buildID,
		FirefoxMajor:        major,
		Builtin:             bare == camoufoxRelease,
		SameMajor:           major == camoufoxFirefoxMajor,
		Warning:             camoufoxVersionWarning(bare),
		Capabilities:        caps,
		UnavailableFeatures: unavailableFeaturesFor(caps),
	}
	return build, nil
}

func unavailableFeaturesFor(caps CamoufoxCapabilities) []string {
	var missing []string
	if !caps.SharedBrowser {
		missing = append(missing, fmt.Sprintf("共用浏览器方式（需 %s 及以上）", camoufoxMinSharedBrowserLabel))
	}
	if !caps.SkipPaint {
		missing = append(missing, fmt.Sprintf("无头空闲降帧与跳过绘制（需 %s 及以上）", camoufoxMinSkipPaintLabel))
	}
	if !caps.BiDiStealth {
		missing = append(missing, fmt.Sprintf("BiDi 调试器隐身（需 %s 及以上）", camoufoxMinBiDiStealthLabel))
	}
	if !caps.LocaleTimezoneFixes {
		missing = append(missing, fmt.Sprintf("document.lastModified 时区与语言修复（需 %s 及以上）", camoufoxMinLocaleFixesLabel))
	}
	return missing
}

var capabilityScanCache struct {
	mu    sync.Mutex
	items map[string]cachedScanResult
}

type cachedScanResult struct {
	size    int64
	modTime int64
	found   []bool
}

// scanReaderNeedles 从 reader 流式查找全部目标字节串，仅在完整读到末尾或全部命中时返回 ok=true
func scanReaderNeedles(reader io.Reader, needles [][]byte) ([]bool, bool) {
	found := make([]bool, len(needles))
	remaining := len(needles)
	buf := make([]byte, camoufoxNoticeScanBufferBytes+camoufoxNoticeScanOverlapBytes)
	overlap := 0
	for remaining > 0 {
		n, readErr := reader.Read(buf[overlap:])
		if n > 0 {
			window := buf[:overlap+n]
			for i, needle := range needles {
				if !found[i] && bytes.Contains(window, needle) {
					found[i] = true
					remaining--
				}
			}
			if remaining > 0 {
				keep := min(camoufoxNoticeScanOverlapBytes, len(window))
				copy(buf[:keep], window[len(window)-keep:])
				overlap = keep
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return found, true
			}
			return nil, false
		}
	}
	return found, true
}

func scanFileNeedles(path string, needles [][]byte) ([]bool, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return nil, false
	}
	key := path + "\x00" + strconv.Itoa(len(needles))
	mod := info.ModTime().UnixNano()
	capabilityScanCache.mu.Lock()
	if cached, ok := capabilityScanCache.items[key]; ok && cached.size == info.Size() && cached.modTime == mod {
		out := slices.Clone(cached.found)
		capabilityScanCache.mu.Unlock()
		return out, true
	}
	capabilityScanCache.mu.Unlock()

	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()

	found, ok := scanReaderNeedles(file, needles)
	if !ok {
		return nil, false
	}

	capabilityScanCache.mu.Lock()
	if capabilityScanCache.items == nil {
		capabilityScanCache.items = make(map[string]cachedScanResult)
	}
	capabilityScanCache.items[key] = cachedScanResult{size: info.Size(), modTime: mod, found: slices.Clone(found)}
	capabilityScanCache.mu.Unlock()
	return found, true
}

func xulLibraryPath(executable string, hostOS string) string {
	dir := filepath.Dir(executable)
	switch hostOS {
	case "windows":
		return filepath.Join(dir, "xul.dll")
	case "linux":
		return filepath.Join(dir, "libxul.so")
	case "darwin":
		return filepath.Join(dir, "XUL")
	default:
		return filepath.Join(dir, "xul.dll")
	}
}

func omniJarPath(executable string, hostOS string) string {
	dir := filepath.Dir(executable)
	if hostOS == "darwin" {
		return filepath.Join(filepath.Dir(dir), "Resources", "omni.ja")
	}
	return filepath.Join(dir, "omni.ja")
}

var omniStealthCache struct {
	mu    sync.Mutex
	items map[string]cachedOmniResult
}

type cachedOmniResult struct {
	size    int64
	modTime int64
	stealth bool
}

func hasBiDiStealthInOmni(omniPath string) (bool, bool) {
	info, err := os.Stat(omniPath)
	if err != nil || info.IsDir() {
		return false, false
	}
	mod := info.ModTime().UnixNano()
	omniStealthCache.mu.Lock()
	if cached, ok := omniStealthCache.items[omniPath]; ok && cached.size == info.Size() && cached.modTime == mod {
		omniStealthCache.mu.Unlock()
		return cached.stealth, true
	}
	omniStealthCache.mu.Unlock()

	zr, err := zip.OpenReader(omniPath)
	if err != nil {
		return false, false
	}
	defer zr.Close()
	stealth := false
	for _, entry := range zr.File {
		if entry.Name != "chrome/remote/content/shared/Realm.sys.mjs" {
			continue
		}
		rc, err := entry.Open()
		if err != nil {
			return false, false
		}
		data, err := io.ReadAll(io.LimitReader(rc, 2<<20))
		_ = rc.Close()
		if err != nil {
			return false, false
		}
		stealth = bytes.Contains(data, []byte("invisibleToContent"))
		break
	}
	omniStealthCache.mu.Lock()
	if omniStealthCache.items == nil {
		omniStealthCache.items = make(map[string]cachedOmniResult)
	}
	omniStealthCache.items[omniPath] = cachedOmniResult{size: info.Size(), modTime: mod, stealth: stealth}
	omniStealthCache.mu.Unlock()
	return stealth, true
}

// isAtLeastStealthBuild 按 <major>.0-beta.<beta>-stealth.<stealth> 格式判断构建是否不低于目标版本
func isAtLeastStealthBuild(version string, minMajor int, minBeta int, minStealth int) bool {
	major, ok := ParseFirefoxMajor(version)
	if !ok {
		return false
	}
	if major > minMajor {
		return true
	}
	if major < minMajor {
		return false
	}
	_, rest, hasBeta := strings.Cut(version, "-beta.")
	if !hasBeta {
		return false
	}
	betaStr, stealthPart, hasStealth := strings.Cut(rest, "-stealth.")
	if !hasStealth {
		return false
	}
	beta, err1 := strconv.Atoi(leadingDigits(betaStr))
	stealth, err2 := strconv.Atoi(leadingDigits(stealthPart))
	if err1 != nil || err2 != nil {
		return false
	}
	if beta != minBeta {
		return beta > minBeta
	}
	return stealth >= minStealth
}

func leadingDigits(s string) string {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	return s[:end]
}

// detectCapabilities 优先从可执行文件旁的 xul 库与 omni.ja 探测自建改动标记，文件缺失（测试桩）时按版本推断
func detectCapabilities(executable string, version string, hostOS string) CamoufoxCapabilities {
	caps := CamoufoxCapabilities{
		LocaleTimezoneFixes: version == camoufoxRelease || isAtLeastStealthBuild(version, 159, 44, 1),
	}
	needles := [][]byte{
		[]byte("fission.camoufox.share_user_context_process"),
		[]byte("security.hsts.isolate_by_user_context"),
		[]byte("layout.camoufox.skip_paint"),
		[]byte("raf_div_"),
	}
	if found, ok := scanFileNeedles(xulLibraryPath(executable, hostOS), needles); ok {
		caps.SharedBrowser = found[0] && found[1]
		caps.SkipPaint = found[2] && found[3]
	} else {
		hasLatest := version == camoufoxRelease || isAtLeastStealthBuild(version, 159, 44, 2)
		caps.SharedBrowser = hasLatest
		caps.SkipPaint = hasLatest
	}
	if stealth, ok := hasBiDiStealthInOmni(omniJarPath(executable, hostOS)); ok {
		caps.BiDiStealth = stealth
	} else {
		caps.BiDiStealth = version == camoufoxRelease || isAtLeastStealthBuild(version, 159, 43, 1)
	}
	return caps
}

// customSourceConfigured 报告是否填了 CAMOUFOX_PATH 或 CAMOUFOX_VERSION；两项留空时使用的一定是内置版本
func customSourceConfigured() bool {
	path, version, _ := currentSource()
	return path != "" || version != ""
}

// checkSharedBrowserSupported 在进入共用浏览器方式前校验自定义的 Camoufox 是否具备按容器隔离改动
func checkSharedBrowserSupported(executable string) error {
	if !customSourceConfigured() {
		return nil
	}
	build, err := inspectBuild(executable, runtime.GOOS)
	if err != nil {
		return err
	}
	if !build.Capabilities.SharedBrowser {
		return fmt.Errorf("共用浏览器方式需要 %s 及以上的自建 Camoufox（当前为 %s，缺少按容器隔离改动）；请改用独立浏览器方式或切换到支持的版本", camoufoxMinSharedBrowserLabel, build.Version)
	}
	return nil
}

var buildNoticeLogged sync.Map

func logBuildNotice(build CamoufoxBuildInfo) {
	if build.Warning == "" && len(build.UnavailableFeatures) == 0 {
		return
	}
	key := build.Path + "\x00" + build.Version
	if _, loaded := buildNoticeLogged.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	if build.Warning != "" {
		slog.Warn(build.Warning, "version", build.Version, "builtin_version", camoufoxRelease, "path", build.Path)
	}
	if len(build.UnavailableFeatures) > 0 {
		slog.Warn("当前 Camoufox 缺少部分自建改动，对应功能不可用", "version", build.Version, "unavailable_features", strings.Join(build.UnavailableFeatures, "、"))
	}
}

func camoufoxVersionAndBuildID(executable string) (string, string, error) {
	directory := filepath.Dir(executable)
	for _, candidate := range []string{
		filepath.Join(directory, "application.ini"),
		filepath.Join(filepath.Dir(directory), "Resources", "application.ini"),
	} {
		data, err := os.ReadFile(candidate)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", "", fmt.Errorf("读取 Camoufox 版本: %w", err)
		}
		var section, version, buildID string
		scanner := bufio.NewScanner(bytes.NewReader(data))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
				continue
			}
			if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
				section = line
				continue
			}
			if section != "" && section != "[App]" {
				continue
			}
			if key, val, ok := strings.Cut(line, "="); ok {
				switch strings.TrimSpace(key) {
				case "Version":
					version = strings.TrimSpace(val)
				case "BuildID":
					buildID = strings.TrimSpace(val)
				}
			}
		}
		if version != "" {
			return version, buildID, nil
		}
	}
	return "", "", fmt.Errorf("Camoufox 缺少 application.ini 版本")
}

var buildNoticeCache struct {
	mu      sync.Mutex
	valid   bool
	gen     uint64
	active  string
	exeSize int64
	exeMod  int64
	build   CamoufoxBuildInfo
}

// ResolveBuildNotice 返回当前已就绪或已配置的 Camoufox 版本、不一致提醒与不可用功能列表，两项留空时为内置版本
func ResolveBuildNotice() (CamoufoxBuildInfo, bool) {
	if !customSourceConfigured() {
		return CamoufoxBuildInfo{
			Version: camoufoxRelease, FirefoxMajor: camoufoxFirefoxMajor, Builtin: true, SameMajor: true,
			Capabilities: CamoufoxCapabilities{SharedBrowser: true, SkipPaint: true, BiDiStealth: true, LocaleTimezoneFixes: true},
		}, true
	}
	configuredPath, configuredVersion, gen := currentSource()
	preparation.mu.Lock()
	active := preparation.path
	preparation.mu.Unlock()
	if active != "" {
		if info, err := os.Stat(active); err == nil && !info.IsDir() {
			mod := info.ModTime().UnixNano()
			buildNoticeCache.mu.Lock()
			if buildNoticeCache.valid && buildNoticeCache.gen == gen && buildNoticeCache.active == active && buildNoticeCache.exeSize == info.Size() && buildNoticeCache.exeMod == mod {
				cached := buildNoticeCache.build
				buildNoticeCache.mu.Unlock()
				return cached, true
			}
			buildNoticeCache.mu.Unlock()
			if build, err := inspectBuild(active, runtime.GOOS); err == nil {
				buildNoticeCache.mu.Lock()
				buildNoticeCache.valid = true
				buildNoticeCache.gen = gen
				buildNoticeCache.active = active
				buildNoticeCache.exeSize = info.Size()
				buildNoticeCache.exeMod = mod
				buildNoticeCache.build = build
				buildNoticeCache.mu.Unlock()
				return build, true
			}
		}
	}
	if configuredPath != "" {
		resolved, build, err := validateExecutablePathForOS(configuredPath, runtime.GOOS)
		if err != nil {
			return CamoufoxBuildInfo{}, false
		}
		if info, statErr := os.Stat(resolved); statErr == nil && !info.IsDir() {
			buildNoticeCache.mu.Lock()
			buildNoticeCache.valid = true
			buildNoticeCache.gen = gen
			buildNoticeCache.active = resolved
			buildNoticeCache.exeSize = info.Size()
			buildNoticeCache.exeMod = info.ModTime().UnixNano()
			buildNoticeCache.build = build
			buildNoticeCache.mu.Unlock()
		}
		return build, true
	}
	name, err := camoufoxExecutablePath()
	if err != nil {
		return CamoufoxBuildInfo{}, false
	}
	var path string
	var ok bool
	if configuredVersion != "" {
		bare, _ := NormalizeReleaseVersion(configuredVersion)
		path, ok = installedExecutableForVersion(context.Background(), name, bare)
	} else {
		path, ok = installedExecutable(context.Background(), name)
	}
	if !ok {
		return CamoufoxBuildInfo{}, false
	}
	build, err := inspectBuild(path, runtime.GOOS)
	if err != nil {
		return CamoufoxBuildInfo{}, false
	}
	if info, statErr := os.Stat(path); statErr == nil && !info.IsDir() {
		buildNoticeCache.mu.Lock()
		buildNoticeCache.valid = true
		buildNoticeCache.gen = gen
		buildNoticeCache.active = path
		buildNoticeCache.exeSize = info.Size()
		buildNoticeCache.exeMod = info.ModTime().UnixNano()
		buildNoticeCache.build = build
		buildNoticeCache.mu.Unlock()
	}
	return build, true
}

func camoufoxVersionInstallRoot(version string) (string, error) {
	if version == "" {
		return camoufoxInstallRoot()
	}
	root, err := filepath.Abs(filepath.Join("runtime", camoufoxVersionsDirName, version))
	if err != nil {
		return "", fmt.Errorf("定位 Camoufox 版本目录: %w", err)
	}
	return root, nil
}

func installedExecutableForVersion(ctx context.Context, name string, version string) (string, bool) {
	if version == "" {
		return installedExecutable(ctx, name)
	}
	candidates := []string{filepath.Join("runtime", camoufoxVersionsDirName, version, name)}
	if executable, executableErr := os.Executable(); executableErr == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(executable), "runtime", camoufoxVersionsDirName, version, name))
	}
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			return "", false
		}
		build, err := inspectBuild(candidate, runtime.GOOS)
		if err == nil && build.Version == version {
			abs, absErr := filepath.Abs(candidate)
			if absErr == nil {
				return abs, true
			}
			return candidate, true
		}
	}
	return "", false
}

// installedVersionSet 收集本产品 runtime/camoufox 与 runtime/camoufox-versions 下已安装的版本号
func installedVersionSet() map[string]bool {
	found := make(map[string]bool)
	name, err := camoufoxExecutablePath()
	if err != nil {
		return found
	}
	var baseDirs []string
	if abs, err := filepath.Abs("runtime"); err == nil {
		baseDirs = append(baseDirs, abs)
	}
	if executable, err := os.Executable(); err == nil {
		if abs, absErr := filepath.Abs(filepath.Join(filepath.Dir(executable), "runtime")); absErr == nil && !slices.Contains(baseDirs, abs) {
			baseDirs = append(baseDirs, abs)
		}
	}
	recordDir := func(dir string) {
		exe, err := requireRegularExecutable(filepath.Join(dir, name))
		if err != nil {
			return
		}
		if ver, _, err := camoufoxVersionAndBuildID(exe); err == nil && ver != "" {
			if bare, _ := NormalizeReleaseVersion(ver); bare != "" {
				found[bare] = true
			}
		}
	}
	for _, runtimeDir := range baseDirs {
		recordDir(filepath.Join(runtimeDir, "camoufox"))
		versionsDir := filepath.Join(runtimeDir, camoufoxVersionsDirName)
		entries, err := os.ReadDir(versionsDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			recordDir(filepath.Join(versionsDir, entry.Name()))
		}
	}
	return found
}

type githubReleaseAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type githubRelease struct {
	TagName     string               `json:"tag_name"`
	Draft       bool                 `json:"draft"`
	PublishedAt string               `json:"published_at"`
	Assets      []githubReleaseAsset `json:"assets"`
}

func isBrowserRelease(release githubRelease) bool {
	if release.Draft {
		return false
	}
	if _, ok := ParseFirefoxMajor(release.TagName); !ok {
		return false
	}
	for _, asset := range release.Assets {
		lower := strings.ToLower(asset.Name)
		if strings.HasPrefix(lower, "camoufox-") && (strings.HasSuffix(lower, ".tar.zst") || strings.HasSuffix(lower, ".zip")) {
			return true
		}
	}
	return false
}

func findReleaseAsset(release githubRelease, version string, target string) (githubReleaseAsset, bool) {
	want := []string{
		fmt.Sprintf("camoufox-%s-%s.tar.zst", version, target),
		fmt.Sprintf("camoufox-%s-%s.zip", version, target),
	}
	for _, name := range want {
		for _, asset := range release.Assets {
			if asset.Name == name {
				return asset, true
			}
		}
	}
	// 兜底匹配同平台后缀（如部分历史版本文件名前缀略异）
	suffixes := []string{"-" + target + ".tar.zst", "-" + target + ".zip"}
	for _, suffix := range suffixes {
		for _, asset := range release.Assets {
			if strings.HasPrefix(asset.Name, "camoufox-") && strings.HasSuffix(asset.Name, suffix) {
				return asset, true
			}
		}
	}
	return githubReleaseAsset{}, false
}

func findChecksumAsset(release githubRelease, assetName string) (githubReleaseAsset, bool) {
	candidates := []string{
		assetName + ".sha256",
		assetName + ".sha256sum",
		"SHA256SUMS",
		"SHA256SUMS.txt",
		"sha256sums.txt",
		"checksums.txt",
	}
	for _, want := range candidates {
		for _, asset := range release.Assets {
			if asset.Name == want {
				return asset, true
			}
		}
	}
	return githubReleaseAsset{}, false
}

func newDownloadHTTPClient(proxy string, timeout time.Duration) (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if proxy != "" {
		proxyURL, err := url.Parse(proxy)
		if err != nil {
			return nil, fmt.Errorf("解析 Camoufox 下载代理: %w", err)
		}
		transport.Proxy = http.ProxyURL(proxyURL)
	}
	return &http.Client{Transport: transport, Timeout: timeout}, nil
}

func fetchGitHubReleases(ctx context.Context, proxy string) ([]githubRelease, error) {
	client, err := newDownloadHTTPClient(proxy, 20*time.Second)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, camoufoxReleasesAPIURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "AIStudio2API")
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("获取 Camoufox 版本列表失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("获取 Camoufox 版本列表失败: HTTP %d", resp.StatusCode)
	}
	var releases []githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&releases); err != nil {
		return nil, fmt.Errorf("解析 Camoufox 版本列表失败: %w", err)
	}
	return releases, nil
}

func fetchReleaseChecksum(ctx context.Context, checksumURL string, assetName string, proxy string) (string, error) {
	client, err := newDownloadHTTPClient(proxy, 20*time.Second)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checksumURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "AIStudio2API")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("下载 Camoufox 校验文件: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载 Camoufox 校验文件: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", fmt.Errorf("读取 Camoufox 校验文件: %w", err)
	}
	return parseSHA256ForAsset(string(data), assetName)
}

func parseSHA256ForAsset(text string, assetName string) (string, error) {
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 1 && len(fields[0]) == 64 {
			return strings.ToLower(fields[0]), nil
		}
		if len(fields) >= 2 && len(fields[0]) == 64 {
			name := strings.TrimPrefix(fields[len(fields)-1], "*")
			if filepath.Base(name) == assetName || name == assetName {
				return strings.ToLower(fields[0]), nil
			}
		}
	}
	return "", fmt.Errorf("校验文件中未找到 %s 的 SHA-256", assetName)
}

// ListAvailableVersions 经 proxy 访问 Mag1cFall/camoufox Releases，返回全部非草稿浏览器版本（含不同主版本并标记 same_major）
func ListAvailableVersions(ctx context.Context, proxy string) (ReleaseCatalog, error) {
	releases, err := fetchGitHubReleases(ctx, proxy)
	if err != nil {
		return ReleaseCatalog{}, err
	}
	target, targetErr := camoufoxTarget()
	installed := installedVersionSet()
	catalog := ReleaseCatalog{
		BuiltinVersion: camoufoxRelease,
		FirefoxMajor:   camoufoxFirefoxMajor,
		Versions:       make([]ReleaseVersion, 0, len(releases)),
	}
	for _, release := range releases {
		if !isBrowserRelease(release) {
			continue
		}
		bare, _ := NormalizeReleaseVersion(release.TagName)
		major, _ := ParseFirefoxMajor(bare)
		item := ReleaseVersion{
			Tag:          release.TagName,
			Version:      bare,
			Builtin:      bare == camoufoxRelease,
			SameMajor:    major == camoufoxFirefoxMajor,
			FirefoxMajor: major,
			PublishedAt:  release.PublishedAt,
			Installed:    installed[bare],
		}
		if targetErr == nil {
			if asset, ok := findReleaseAsset(release, bare, target); ok {
				item.HasAsset = true
				item.Asset = asset.Name
				item.Size = asset.Size
			}
		}
		catalog.Versions = append(catalog.Versions, item)
	}
	return catalog, nil
}

// installCamoufoxVersion 下载并安装指定版本的 Camoufox 到 runtime/camoufox-versions/<version>/
func installCamoufoxVersion(ctx context.Context, executableName string, proxy string, rawVersion string) (string, error) {
	version, err := ValidateReleaseVersion(rawVersion)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	target, err := camoufoxTarget()
	if err != nil {
		return "", err
	}
	releases, err := fetchGitHubReleases(ctx, proxy)
	if err != nil {
		return "", err
	}
	var availableTags []string
	var matched *githubRelease
	for i := range releases {
		release := &releases[i]
		if !isBrowserRelease(*release) {
			continue
		}
		availableTags = append(availableTags, release.TagName)
		bare, _ := NormalizeReleaseVersion(release.TagName)
		if bare == version {
			matched = release
		}
	}
	if matched == nil {
		if len(availableTags) > 0 {
			return "", fmt.Errorf("未找到 Camoufox 版本标签 %s；可用标签：%s", "v"+version, strings.Join(availableTags, "、"))
		}
		return "", fmt.Errorf("未找到 Camoufox 版本标签 %s", "v"+version)
	}
	asset, ok := findReleaseAsset(*matched, version, target)
	if !ok {
		if len(availableTags) > 0 {
			return "", fmt.Errorf("Camoufox 版本 %s 没有 %s 平台安装包；可用标签：%s", matched.TagName, target, strings.Join(availableTags, "、"))
		}
		return "", fmt.Errorf("Camoufox 版本 %s 没有 %s 平台安装包", matched.TagName, target)
	}
	root, err := camoufoxVersionInstallRoot(version)
	if err != nil {
		return "", err
	}
	address := asset.BrowserDownloadURL
	if address == "" {
		address = fmt.Sprintf("%s/%s/%s", camoufoxDownloadBaseURL, matched.TagName, asset.Name)
	}
	spec := installSpec{
		version:        version,
		executableName: executableName,
		root:           root,
		assetName:      asset.Name,
		address:        address,
		proxy:          proxy,
		isZip:          strings.HasSuffix(strings.ToLower(asset.Name), ".zip"),
	}
	// 内置版本优先使用代码内置校验值；其他版本使用 Release 自带校验文件，没有时记录提示并照常使用
	if version == camoufoxRelease && camoufoxAssetChecksums[target] != "" {
		spec.checksum = camoufoxAssetChecksums[target]
		spec.requireChecksum = true
	} else if checksumAsset, hasChecksum := findChecksumAsset(*matched, asset.Name); hasChecksum {
		spec.checksumURL = checksumAsset.BrowserDownloadURL
		if spec.checksumURL == "" {
			spec.checksumURL = fmt.Sprintf("%s/%s/%s", camoufoxDownloadBaseURL, matched.TagName, checksumAsset.Name)
		}
	}
	return installCamoufoxSpec(ctx, spec)
}

// extractCamoufoxZip 解压历史版本的 .zip Camoufox 发行包，保持与 tar.zst 相同的路径越界检查
func extractCamoufoxZip(ctx context.Context, archivePath string, destination string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("打开 Camoufox 压缩包: %w", err)
	}
	defer zr.Close()
	buffer := make([]byte, 256*1024)
	for _, entry := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		target, isRoot, err := safeArchiveTarget(destination, entry.Name)
		if err != nil {
			return err
		}
		mode := entry.Mode().Perm()
		if entry.FileInfo().IsDir() {
			if mode == 0 {
				mode = 0o755
			}
			if err := os.MkdirAll(target, mode|0o700); err != nil {
				return err
			}
			continue
		}
		if isRoot {
			return fmt.Errorf("Camoufox 压缩包包含无效路径 %q", entry.Name)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if entry.Mode()&os.ModeSymlink != 0 {
			rc, err := entry.Open()
			if err != nil {
				return fmt.Errorf("解压 Camoufox %s: %w", entry.Name, err)
			}
			linkBytes, readErr := io.ReadAll(io.LimitReader(rc, 4096))
			_ = rc.Close()
			if readErr != nil || !safeSymlinkTarget(destination, target, string(linkBytes)) {
				return fmt.Errorf("Camoufox 压缩包包含无效路径 %q", entry.Name)
			}
			_ = os.Remove(target)
			if err := os.Symlink(string(linkBytes), target); err != nil {
				return fmt.Errorf("解压 Camoufox %s: %w", entry.Name, err)
			}
			continue
		}
		rc, err := entry.Open()
		if err != nil {
			return fmt.Errorf("解压 Camoufox %s: %w", entry.Name, err)
		}
		if mode == 0 {
			mode = 0o644
		}
		extractErr := extractCamoufoxFile(ctx, rc, entry.Name, target, mode, buffer)
		_ = rc.Close()
		if extractErr != nil {
			return extractErr
		}
	}
	return nil
}

// DetectLocalInstallations 自动识别本机已存在的 Camoufox（托管目录、camoufox 默认缓存、Playwright 缓存与 PATH）
func DetectLocalInstallations() LocalCatalog {
	return detectLocalInstallationsForOS(runtime.GOOS)
}

func detectLocalInstallationsForOS(hostOS string) LocalCatalog {
	catalog := LocalCatalog{
		BuiltinVersion: camoufoxRelease,
		FirefoxMajor:   camoufoxFirefoxMajor,
		Installations:  make([]LocalInstallation, 0),
	}
	seen := make(map[string]struct{})
	addCandidate := func(path string, source string) {
		if path == "" {
			return
		}
		exe, build, err := validateExecutablePathForOS(path, hostOS)
		if err != nil {
			return
		}
		key := exe
		if hostOS == "windows" {
			key = normalizeWindowsPath(exe)
		}
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		catalog.Installations = append(catalog.Installations, LocalInstallation{
			Path:                exe,
			Dir:                 filepath.Dir(exe),
			Version:             build.Version,
			Source:              source,
			Builtin:             build.Builtin,
			SameMajor:           build.SameMajor,
			FirefoxMajor:        build.FirefoxMajor,
			Warning:             build.Warning,
			UnavailableFeatures: build.UnavailableFeatures,
		})
	}
	scanSubdirs := func(parent string, source string) {
		if parent == "" {
			return
		}
		addCandidate(parent, source)
		entries, err := os.ReadDir(parent)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			addCandidate(filepath.Join(parent, entry.Name()), source)
		}
	}

	// 1. 本产品 runtime/camoufox 与 runtime/camoufox-versions
	var runtimeDirs []string
	if abs, err := filepath.Abs("runtime"); err == nil {
		runtimeDirs = append(runtimeDirs, abs)
	}
	if self, err := os.Executable(); err == nil {
		if abs, err := filepath.Abs(filepath.Join(filepath.Dir(self), "runtime")); err == nil && !slices.Contains(runtimeDirs, abs) {
			runtimeDirs = append(runtimeDirs, abs)
		}
	}
	for _, runtimeDir := range runtimeDirs {
		addCandidate(filepath.Join(runtimeDir, "camoufox"), "builtin")
		scanSubdirs(filepath.Join(runtimeDir, camoufoxVersionsDirName), "managed_version")
	}

	// 2. CAMOUFOX_INSTALL_DIR（camoufox-js 等工具自定义目录）
	if envDir := strings.TrimSpace(os.Getenv("CAMOUFOX_INSTALL_DIR")); envDir != "" {
		scanSubdirs(envDir, "env")
	}

	// 3. Python camoufox 默认下载目录（platformdirs.user_cache_dir("camoufox")）与 Playwright 缓存目录
	for _, dir := range camoufoxDefaultCacheDirs(hostOS) {
		scanSubdirs(dir, "camoufox_cache")
		scanSubdirs(filepath.Join(dir, "versions"), "camoufox_cache")
	}
	for _, dir := range playwrightDefaultCacheDirs(hostOS) {
		scanSubdirs(dir, "playwright_cache")
	}

	// 4. 系统 PATH
	var names []string
	switch hostOS {
	case "windows":
		names = []string{"camoufox.exe"}
	case "linux":
		names = []string{"camoufox-bin", "camoufox"}
	default:
		names = []string{"camoufox"}
	}
	for _, name := range names {
		if found, err := exec.LookPath(name); err == nil {
			addCandidate(found, "path")
		}
	}
	return catalog
}

func camoufoxDefaultCacheDirs(hostOS string) []string {
	var dirs []string
	switch hostOS {
	case "windows":
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			dirs = append(dirs, filepath.Join(local, "camoufox", "camoufox", "Cache"))
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, "Library", "Caches", "camoufox"))
		}
	default:
		if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
			dirs = append(dirs, filepath.Join(xdg, "camoufox"))
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, ".cache", "camoufox"))
		}
	}
	return dirs
}

func playwrightDefaultCacheDirs(hostOS string) []string {
	var dirs []string
	if env := strings.TrimSpace(os.Getenv("PLAYWRIGHT_BROWSERS_PATH")); env != "" && env != "0" {
		dirs = append(dirs, env)
	}
	switch hostOS {
	case "windows":
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			dirs = append(dirs, filepath.Join(local, "ms-playwright"))
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, "Library", "Caches", "ms-playwright"))
		}
	default:
		if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
			dirs = append(dirs, filepath.Join(xdg, "ms-playwright"))
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, ".cache", "ms-playwright"))
		}
	}
	return dirs
}
