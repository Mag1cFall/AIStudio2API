package aistudio

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

const (
	// googleFontsHost 是官网文档引用的字体样式表主机
	googleFontsHost = "fonts.googleapis.com"
	// cookieBarScript 是官网文档引用的 Cookie 提示条脚本
	cookieBarScript = "https://www.gstatic.com/glue/cookienotificationbar/cookienotificationbar.min.js"
	// cookieBarConfig 是 Cookie 提示条脚本读取的文案配置
	cookieBarConfig = "https://www.gstatic.com/glue/cookienotificationbar/config/2a.json"
	// cookieBarSite 是官网页面交给 Cookie 提示条的站点名
	cookieBarSite = "Google AI Studio"
	// cookieBarStorageKey 是 Cookie 提示条记录用户选择的 localStorage 项
	cookieBarStorageKey = "glue.CookieNotificationBar"
	// auditRecordURL 是 Cookie 提示条记录用户选择的 CreateAuditRecord 地址
	auditRecordURL = "https://auditrecording-pa.googleapis.com/$rpc/google.internal.api.auditrecording.v1.AuditRecordingMobileService/CreateAuditRecord"
	// gapiLoaderScript 是官网文档预取、页面随后载入的 gapi 加载脚本
	gapiLoaderScript = "https://apis.google.com/js/api.js"
	// feedbackScript 是官网页面载入的反馈服务脚本
	feedbackScript = "https://www.gstatic.com/feedback/js/help/prod/service/lazy.min.js"
	// peopleBatchURL 是页面经 gapi 读取账户头像的批量请求地址，后接 boundary
	peopleBatchURL = "https://people-pa.clients6.google.com/batch?%24ct=multipart%2Fmixed%3B%20boundary%3D"
	// lockupImage 与 lockupDarkImage 是页面框架左上角的浅色与深色产品标志（官网按账户主题与 prefers-color-scheme 选择）
	lockupImage     = "https://www.gstatic.com/aistudio/icons/ai_studio_lockup.svg"
	lockupDarkImage = "https://www.gstatic.com/aistudio/icons/ai_studio_lockup_dark.svg"
	// googleLogoImage 是新对话页主体中的 Google 标志
	googleLogoImage = "https://www.gstatic.com/images/branding/productlogos/googleg/v6/24px.svg"
	// imageAccept 是 Firefox 159 图片请求的 Accept
	imageAccept = "image/avif,image/jxl,image/webp,image/png,image/svg+xml,image/*;q=0.8,*/*;q=0.5"
	// fontAccept 是 Firefox 159 字体请求的 Accept
	fontAccept = "application/font-woff2;q=1.0,application/font-woff;q=0.9,*/*;q=0.8"
	// pageStorageFile 是账户目录下保存 SpiderMonkey 页面写入的 localStorage 项的文件
	pageStorageFile = "spidermonkey-storage.json"
	// userPreferenceStorageKey 是官网页面保存用户偏好（含上次所选对话模型）的 localStorage 项
	userPreferenceStorageKey = "aiStudioUserPreference"
	// xapTourStorageKey 与 xapTourExpireStorageKey 是官网页面引导组件每次载入写入的 localStorage 项
	xapTourStorageKey       = "xap-tour"
	xapTourExpireStorageKey = "xap-tour-expire"
	// xapTourLifetimeMs 是官网 xap-tour 过期时长（180 天，对应官网 PXb 中的 15552E6）
	xapTourLifetimeMs = int64(15552_000_000)
	// windowIDStorageKey 是官网页面写入 sessionStorage 的浏览器窗口 ID 键
	windowIDStorageKey = "maker_suite_browser_window_id"
	// tryModelPromoPrefix 是官网对推广模型写入的已关闭推广提示 localStorage 键前缀
	tryModelPromoPrefix = "dismissed_try_model_promo_"
)

var (
	// cookieBarKeyPattern 匹配 Cookie 提示条脚本中 CreateAuditRecord 的 API key
	cookieBarKeyPattern = regexp.MustCompile(`"X-Goog-Api-Key":"(AIza[0-9A-Za-z_-]+)"`)
	// gapiBasePattern 匹配 api.js 配置中 gapi 模块的路径与 rs 参数
	gapiBasePattern = regexp.MustCompile(`h:"m;(/_/scs/abc-static/_/js/k=[^/"]+)/d=1/rs=([^/"]+)/m=__features__"`)
	// gapiExtensionsPattern 匹配 api.js 配置中的 le 列表
	gapiExtensionsPattern = regexp.MustCompile(`\ble:\[([^\]]*)\]`)
	// gapiPushedExtensionPattern 匹配 api.js 末尾追加到 le 的扩展
	gapiPushedExtensionPattern = regexp.MustCompile(`"le",\[\]\)\.push\("([^"]+)"\)`)
	// fontFacePattern 匹配样式表中的一个 @font-face 块
	fontFacePattern = regexp.MustCompile(`@font-face\s*\{([^}]*)\}`)
	// fontFamilyPattern 匹配 @font-face 中的字体族名
	fontFamilyPattern = regexp.MustCompile(`font-family:\s*'([^']+)'`)
	// fontSourcePattern 匹配 @font-face 中的字体地址
	fontSourcePattern = regexp.MustCompile(`src:\s*url\(([^)]+)\)`)
	// peoplePhotoPattern 匹配 people-pa 响应中账户头像的地址
	peoplePhotoPattern = regexp.MustCompile(`"url":\s*"(https://lh3\.googleusercontent\.com/[^"]+)"`)
)

// latinFontFaces 返回 Google Fonts 样式表中拉丁字符子集（unicode-range 以 U+0000-00FF 开头）的字体地址，按字体族名索引
func latinFontFaces(css []byte) map[string]string {
	faces := map[string]string{}
	for _, block := range fontFacePattern.FindAllSubmatch(css, -1) {
		family, source := fontFamilyPattern.FindSubmatch(block[1]), fontSourcePattern.FindSubmatch(block[1])
		if family == nil || source == nil || !bytes.Contains(block[1], []byte("unicode-range: U+0000-00FF")) {
			continue
		}
		if _, ok := faces[string(family[1])]; !ok {
			faces[string(family[1])] = string(source[1])
		}
	}
	return faces
}

// gapiClientURL 按 api.js 中的配置推出 gapi.load("client") 载入的模块地址
func gapiClientURL(script []byte) (string, error) {
	base := gapiBasePattern.FindSubmatch(script)
	names, ok := gapiExtensions(script)
	if base == nil || !ok {
		return "", errors.New("api.js 缺少 gapi 模块配置")
	}
	for _, match := range gapiPushedExtensionPattern.FindAllSubmatch(script, -1) {
		names = append(names, string(match[1]))
	}
	return "https://apis.google.com" + string(base[1]) + "/m=client/rt=j/sv=1/d=1/ed=1/rs=" + string(base[2]) + "/cb=gapi.loaded_0?le=" + strings.Join(names, ","), nil
}

// gapiExtensions 返回 gapi 加载脚本配置中声明的 le 列表，配置中没有 le 时返回 false
func gapiExtensions(script []byte) ([]string, bool) {
	extensions := gapiExtensionsPattern.FindSubmatch(script)
	if extensions == nil {
		return nil, false
	}
	var names []string
	for _, item := range strings.Split(string(extensions[1]), ",") {
		if name := strings.Trim(strings.TrimSpace(item), `"`); name != "" {
			names = append(names, name)
		}
	}
	return names, true
}

// cookieBarLanguages 是 Cookie 提示条有文案的语言
var cookieBarLanguages = strings.Fields("ar bg ca cs da de el en en-GB es es-419 et eu fi fr fr-CA gl hr hu is it iw ja ko lt lv mt nl no pl pt-BR pt-PT ro ru sk sl sr sv tr uk")

// cookieBarLanguage 按 Cookie 提示条脚本的规则从文档 lang 选出文案语言：先取“语言-地区”，再取语言，都没有文案时为空
func cookieBarLanguage(lang string) string {
	parts := strings.FieldsFunc(lang, func(r rune) bool { return r == '-' || r == '_' })
	if len(parts) == 0 {
		return ""
	}
	region := parts[0]
	if len(parts) > 1 {
		region = parts[1]
	}
	if tag := parts[0] + "-" + strings.ToUpper(region); slices.Contains(cookieBarLanguages, tag) {
		return tag
	}
	if slices.Contains(cookieBarLanguages, parts[0]) {
		return parts[0]
	}
	return ""
}

// cookieBarConfigURL 返回 Cookie 提示条按文案语言读取的配置地址
func cookieBarConfigURL(language string) string {
	if language == "" {
		return cookieBarConfig
	}
	return cookieBarConfig + "?hl=" + language
}

// cookieBarReady 返回本次页面启动的 2a.json 请求结束时关闭的通道
func (runtime *goWAARuntime) cookieBarReady() chan struct{} {
	runtime.cookieBarOnce.Do(func() { runtime.cookieBarDone = make(chan struct{}) })
	return runtime.cookieBarDone
}

// loadPageScripts 在文档子资源载入后按官网时序请求后续脚本与配置
// 依次预取 api.js、载入反馈脚本与 Cookie 提示条 2a.json（回调载入 GTM）、载入 gapi client 并拉取账户资料与头像
func (runtime *goWAARuntime) loadPageScripts(ctx context.Context) {
	ready := runtime.cookieBarReady()
	configStarted := false
	var group sync.WaitGroup
	defer group.Wait()
	defer func() {
		if !configStarted {
			close(ready)
		}
	}()
	start := time.Now()
	wait := func(offset time.Duration) bool {
		timer := time.NewTimer(time.Until(start.Add(offset + time.Duration(rand.IntN(40))*time.Millisecond)))
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		}
	}
	// 同账户的第二个标签页从缓存载入 gapi 的加载脚本与 client 模块，页面应用开始请求后 180–720 ms 读取账户资料
	client := runtime.pageCache.notes(gapiLoaderScript).Gapi
	loaderEntry, loaderCached := runtime.pageCache.lookup(gapiLoaderScript, start)
	_, clientCached := runtime.pageCache.lookup(client, start)
	cached := client != "" && loaderCached && clientCached
	if cached {
		group.Go(func() {
			if wait(time.Duration(180+rand.IntN(500)) * time.Millisecond) {
				runtime.loadAvatar(ctx)
			}
		})
	}
	if !wait(770 * time.Millisecond) {
		return
	}
	var loaderHeaders http.Header
	if loaderEntry.Received.IsZero() {
		loaderHeaders = http.Header{}
		loaderHeaders.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		loaderHeaders.Set("Referer", aiStudioOrigin+"/")
		loaderHeaders.Set("Sec-Purpose", "prefetch")
		loaderHeaders.Set("Sec-Fetch-Dest", "empty")
		loaderHeaders.Set("Sec-Fetch-Mode", "no-cors")
		loaderHeaders.Set("Sec-Fetch-Site", fetchSite(gapiLoaderScript))
		loaderHeaders.Set("Priority", "u=6")
	} else {
		// 缓存过期需要条件重验时按普通脚本请求，不带 Sec-Purpose: prefetch
		loaderHeaders = subresourceHeaders(gapiLoaderScript, "*/*", "script", "")
	}
	loaded := make(chan error, 1)
	group.Go(func() { loaded <- runtime.fetchCached(ctx, gapiLoaderScript, loaderHeaders) })
	group.Go(func() {
		_ = runtime.fetchCached(ctx, feedbackScript, subresourceHeaders(feedbackScript, "*/*", "script", ""))
	})
	configStarted = true
	group.Go(func() {
		target := cookieBarConfigURL(runtime.cookieBarLanguage)
		err := runtime.fetchCached(ctx, target, corsHeaders(target))
		if err == nil && runtime.pageCache.notes(target).ConsentOptional {
			runtime.vitals.setCookieBar(false)
		}
		close(ready)
		if err == nil && closedBefore(ctx, runtime.settled) {
			runtime.analytics.load(ctx)
		}
	})
	if <-loaded != nil || cached || !wait(1410*time.Millisecond) {
		return
	}
	client = runtime.pageCache.notes(gapiLoaderScript).Gapi
	if client == "" || runtime.fetchCached(ctx, client, subresourceHeaders(client, "*/*", "script", "")) != nil || !wait(2320*time.Millisecond) {
		return
	}
	runtime.loadAvatar(ctx)
}

// loadAvatar 经 gapi 读取账户资料并载入页面右上角头像，忽略失败
func (runtime *goWAARuntime) loadAvatar(ctx context.Context) {
	photo, err := runtime.loadProfile(ctx)
	if err != nil || photo == "" {
		return
	}
	_ = runtime.fetchCached(ctx, photo, subresourceHeaders(photo, imageAccept, "image", "u=5, i"))
}

// corsHeaders 返回 Firefox 从官网页面以 fetch 跨域读取资源的请求头
func corsHeaders(target string) http.Header {
	headers := http.Header{}
	headers.Set("Accept", "*/*")
	headers.Set("Referer", aiStudioOrigin+"/")
	headers.Set("Origin", aiStudioOrigin)
	headers.Set("Sec-Fetch-Dest", "empty")
	headers.Set("Sec-Fetch-Mode", "cors")
	headers.Set("Sec-Fetch-Site", fetchSite(target))
	headers.Set("Priority", "u=4")
	return headers
}

// peopleAPIKey 返回官网页面 WIZ 数据中经 gapi 读取账户资料的 API key（PeqOqb）
func peopleAPIKey(body []byte) string {
	for _, match := range wizDataPattern.FindAllSubmatch(body, -1) {
		var data struct {
			Key string `json:"PeqOqb"`
		}
		if json.Unmarshal(match[1], &data) == nil && data.Key != "" {
			return data.Key
		}
	}
	return ""
}

// loadProfile 像页面经 gapi client 一样以 multipart 批量请求读取账户的姓名、邮箱与头像，返回页面右上角头像的 64 像素地址
func (runtime *goWAARuntime) loadProfile(ctx context.Context) (string, error) {
	if runtime.peopleKey == "" {
		return "", errors.New("页面缺少 PeqOqb")
	}
	authorization, err := NewSigner().AuthorizationAt(runtime.cookies(), time.Now())
	if err != nil {
		return "", err
	}
	boundary := "batch" + strconv.FormatUint(rand.Uint64()>>1, 10)
	lines := []string{
		"--" + boundary,
		"Content-Type: application/http",
		"Content-Transfer-Encoding: binary",
		"Content-ID: <" + boundary + "+gapiRequest@googleapis.com>",
		"",
		"GET /v2/people?personId=me&requestMask.includeContainer=ACCOUNT&requestMask.includeContainer=PROFILE&requestMask.includeContainer=DOMAIN_PROFILE&requestMask.includeField=person.name%2Cperson.email%2Cperson.photo&key=" + runtime.peopleKey,
		"X-JavaScript-User-Agent: google-api-javascript-client/1.1.0",
		"X-Requested-With: XMLHttpRequest",
		"X-Goog-Encode-Response-If-Executable: base64",
		"X-Goog-AuthUser: " + strconv.Itoa(runtime.options.AuthUser),
		"Authorization: " + authorization,
		"X-ClientDetails: " + runtime.clientDetails,
		"",
		"--" + boundary + "--",
		"",
	}
	headers := corsHeaders(peopleBatchURL)
	headers.Set("Content-Type", "text/plain; charset=UTF-8")
	headers.Del("Priority")
	response, err := runtime.do(ctx, http.MethodPost, peopleBatchURL+boundary, []byte(strings.Join(lines, "\r\n")), headers)
	if err != nil {
		return "", err
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		return "", err
	}
	match := peoplePhotoPattern.FindSubmatch(body)
	if match == nil {
		return "", nil
	}
	photo := string(match[1])
	base, options, found := strings.Cut(photo, "=")
	if !found {
		return photo + "=s64-cc", nil
	}
	return base + "=s64-cc-" + options, nil
}

// loadRenderedResources 在页面各部分渲染时在后台请求对应图片与字体
// 框架请求产品标志、Inter 与 Google Symbols；主体请求 Inter Tight 与 Google 标志；入门卡片错峰请求示例预览图；代码编辑框请求 Google Sans Mono
func (runtime *goWAARuntime) loadRenderedResources(ctx context.Context, document pageDocument, part pageRenderPart, images []string) {
	var fonts [][2]string
	switch part {
	case pageRenderShell:
		images = append(images, runtime.lockupImageURL())
		fonts = append(fonts, [2]string{runtime.fontURL(document, "Inter"), "https://" + googleFontsHost + "/"}, [2]string{document.symbolsFont, aiStudioOrigin + "/"})
	case pageRenderMain:
		images = append(images, googleLogoImage)
		fonts = append(fonts, [2]string{runtime.fontURL(document, "Inter Tight"), "https://" + googleFontsHost + "/"})
	case pageRenderCode:
		fonts = append(fonts, [2]string{document.monoFont, aiStudioOrigin + "/"})
	}
	priority := "u=4, i"
	if part == pageRenderCards {
		priority = "u=5, i"
	}
	if part == pageRenderCards && len(images) > 1 {
		ordered := slices.Clone(images)
		runtime.startBackground(ctx, func(bg context.Context) {
			for index, target := range ordered {
				if index > 0 {
					pauseContext(bg, time.Duration(3+rand.IntN(3))*time.Millisecond)
					if bg.Err() != nil {
						return
					}
				}
				imageURL := target
				runtime.startBackground(bg, func(fetchCtx context.Context) {
					_ = runtime.fetchCached(fetchCtx, imageURL, subresourceHeaders(imageURL, imageAccept, "image", priority))
				})
			}
		})
	} else {
		for _, image := range images {
			target := image
			runtime.startBackground(ctx, func(bg context.Context) {
				_ = runtime.fetchCached(bg, target, subresourceHeaders(target, imageAccept, "image", priority))
			})
		}
	}
	for _, font := range fonts {
		if font[0] == "" {
			continue
		}
		target := font[0]
		headers := http.Header{}
		headers.Set("Accept", fontAccept)
		headers.Set("Accept-Encoding", "identity")
		headers.Set("Origin", aiStudioOrigin)
		headers.Set("Referer", font[1])
		headers.Set("Sec-Fetch-Dest", "font")
		headers.Set("Sec-Fetch-Mode", "cors")
		headers.Set("Sec-Fetch-Site", fetchSite(target))
		runtime.startBackground(ctx, func(bg context.Context) {
			_ = runtime.fetchCached(bg, target, headers)
		})
	}
}

// fontURL 返回文档引用的 Google Fonts 样式表中该字体族拉丁字符子集的地址
func (runtime *goWAARuntime) fontURL(document pageDocument, family string) string {
	for _, resource := range document.resources {
		if strings.HasPrefix(resource.url, "https://"+googleFontsHost+"/") {
			if address := runtime.pageCache.notes(resource.url).Fonts[family]; address != "" {
				return address
			}
		}
	}
	return ""
}

// pageTheme 返回官网页面的主题偏好（1 为浅色、2 为深色、3 为跟随系统）与页面是否显示深色，跟随系统时取账户的 prefers-color-scheme
func (runtime *goWAARuntime) pageTheme() (int, bool) {
	theme := ""
	if runtime.storage != nil {
		var pref struct {
			Theme string `json:"theme"`
		}
		if json.Unmarshal([]byte(runtime.storage.snapshot()[userPreferenceStorageKey]), &pref) == nil {
			theme = strings.ToLower(strings.TrimSpace(pref.Theme))
		}
	}
	switch theme {
	case "light":
		return 1, false
	case "dark":
		return 2, true
	default:
		return 3, strings.EqualFold(strings.TrimSpace(runtime.profile.ColorScheme), "dark")
	}
}

// lockupImageURL 按页面主题返回左上角产品标志地址
func (runtime *goWAARuntime) lockupImageURL() string {
	if _, dark := runtime.pageTheme(); dark {
		return lockupDarkImage
	}
	return lockupImage
}

// pageStorage 是 SpiderMonkey 页面写入并落盘的 localStorage 项
// mu 保护 items、dirty、writing 与 done；writeLoop 在锁外执行原子写盘
type pageStorage struct {
	mu      sync.Mutex
	path    string
	items   map[string]string
	dirty   bool
	writing bool
	done    chan struct{}
}

// pageStorageRegistry 按规范化后的存储路径在同账户多个页面间共享同一 *pageStorage 实例（受 pageStorageRegistryMu 保护）
var (
	pageStorageRegistryMu sync.Mutex
	pageStorageRegistry   = map[string]*pageStorage{}
)

// loadPageStorage 读取或复用账户目录中页面写入的 localStorage 项，文件不存在时为空
func loadPageStorage(storageStatePath string) (*pageStorage, error) {
	target := filepath.Clean(filepath.Join(filepath.Dir(storageStatePath), pageStorageFile))
	pageStorageRegistryMu.Lock()
	defer pageStorageRegistryMu.Unlock()
	if existing, ok := pageStorageRegistry[target]; ok {
		return existing, nil
	}
	storage := &pageStorage{path: target, items: map[string]string{}}
	data, err := os.ReadFile(storage.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("读取页面 localStorage: %w", err)
	}
	if err == nil {
		if err := json.Unmarshal(data, &storage.items); err != nil {
			return nil, fmt.Errorf("解析页面 localStorage: %w", err)
		}
	}
	pageStorageRegistry[target] = storage
	return storage, nil
}

// snapshot 返回当前 localStorage 项的浅拷贝
func (storage *pageStorage) snapshot() map[string]string {
	storage.mu.Lock()
	defer storage.mu.Unlock()
	return maps.Clone(storage.items)
}

// updateAsync 持 mu 执行 mutate 合并更新，有变更时触发后台串行落盘，返回更新后的浅拷贝
func (storage *pageStorage) updateAsync(mutate func(items map[string]string) bool) map[string]string {
	storage.mu.Lock()
	changed := mutate(storage.items)
	snap := maps.Clone(storage.items)
	if changed && storage.path != "" {
		storage.dirty = true
		if !storage.writing {
			storage.writing = true
			storage.done = make(chan struct{})
			go storage.writeLoop()
		}
	}
	storage.mu.Unlock()
	return snap
}

func (storage *pageStorage) writeLoop() {
	for {
		storage.mu.Lock()
		if !storage.dirty {
			storage.writing = false
			close(storage.done)
			storage.mu.Unlock()
			return
		}
		storage.dirty = false
		data, err := json.Marshal(storage.items)
		storage.mu.Unlock()
		if err == nil {
			_ = atomicWriteExistingDirFile(storage.path, data, 0o600)
		}
	}
}

// flush 等待在途的后台落盘完成
func (storage *pageStorage) flush() {
	if storage == nil {
		return
	}
	for {
		storage.mu.Lock()
		if !storage.writing {
			storage.mu.Unlock()
			return
		}
		done := storage.done
		storage.mu.Unlock()
		<-done
	}
}

// fullModelName 返回带 models/ 前缀的模型名，空串返回空串
func fullModelName(model string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		return ""
	}
	return "models/" + strings.TrimPrefix(model, "models/")
}

// defaultUserPreference 返回官网新对话页临时对话模式（_.Uz）的默认用户偏好字段
func defaultUserPreference(defaultModel string) map[string]any {
	pref := map[string]any{
		"isAdvancedOpen":                        false,
		"isSafetySettingsOpen":                  false,
		"areToolsOpen":                          true,
		"autocompleteEnabled":                   true,
		"autosaveEnabled":                       false,
		"hasShownDrivePermissionDialog":         false,
		"hasDismissedDrivePermissionNudge":      false,
		"drawingColor":                          nil,
		"pinnedApplets":                         []any{},
		"lastUsedCloudRunDeploymentProjectId":   "",
		"hasSeenImageGenerationOnboarding":      false,
		"hasCompletedBuildTour":                 false,
		"hasSeenArenaTabSwitchHint":             false,
		"hasSeenShareConfirmationDialog":        false,
		"designModeVersion":                     "focus_mode",
		"enterKeyBehavior":                      2,
		"theme":                                 "system",
		"chatLayout":                            "bubble",
		"bidiOutputFormat":                      3,
		"codeAssistantMode":                     "DEFAULT",
		"codeAssistantModel":                    "default",
		"codeAssistantNotifications":            "default",
		"codeAssistantShowSuggestions":          true,
		"codeAssistantShowThoughtsAfterTurn":    false,
		"codeAssistantThinkingLevel":            "high",
		"isSystemInstructionsOpen":              true,
		"appletCustomSystemInstructions":        "",
		"getCodeLanguage":                       "Python",
		"getCodeHistoryToggle":                  false,
		"hasAcceptedContributorPromoDialog":     false,
		"enableSearchAsATool":                   true,
		"selectedSystemInstructionsConfigName":  nil,
		"selectedFramework":                     0,
		"thinkingBudgetsByModel":                map[string]any{},
		"lastVisitedRouteToRedirectTo":          "prompts/new_chat",
		"buildDevModeEnabled":                   false,
		"buildMobileDevModeEnabled":             false,
		"buildMobileShowStatusBar":              false,
		"buildShowModelAndThinkingOnStartPage":  false,
		"onboardingIntents":                     []any{},
		"audioDevice":                           "default",
		"dismissedPublishZeroStateApplets":      []any{},
		"monacoEditorTextWrap":                  false,
		"monacoEditorFontLigatures":             true,
		"monacoEditorMinimap":                   false,
		"monacoEditorFolding":                   false,
		"monacoEditorLineNumbers":               true,
		"monacoEditorStickyScrollEnabled":       true,
		"monacoEditorGuidesIndentation":         true,
	}
	if defaultModel != "" {
		full := fullModelName(defaultModel)
		pref["promptModel"] = full
		pref["_promptModelOverride"] = full
	}
	return pref
}

// syncUserPreference 按官网 dGb 与临时对话页逻辑合并 aiStudioUserPreference 与默认模型开关 45863024
// 返回编码后的 JSON 与选出的 promptModel（models/<ID>）
func syncUserPreference(raw string, defaultModel string) (string, string) {
	defaultFull := fullModelName(defaultModel)
	existing := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &existing)
	}
	merged := defaultUserPreference(defaultFull)
	for key, value := range existing {
		merged[key] = value
	}
	override, _ := existing["_promptModelOverride"].(string)
	savedPrompt, _ := existing["promptModel"].(string)
	promptModel := fullModelName(savedPrompt)
	if defaultFull != "" {
		if fullModelName(override) != defaultFull || promptModel == "" {
			promptModel = defaultFull
		}
		merged["_promptModelOverride"] = defaultFull
	}
	if promptModel != "" {
		merged["promptModel"] = promptModel
	}
	merged["autosaveEnabled"] = false
	merged["lastVisitedRouteToRedirectTo"] = "prompts/new_chat"
	encoded, err := json.Marshal(merged)
	if err != nil {
		return raw, promptModel
	}
	return string(encoded), promptModel
}

// withPromptModel 更新 aiStudioUserPreference 中的 promptModel，保留已有 _promptModelOverride 与其余字段
func withPromptModel(raw string, model string) string {
	full := fullModelName(model)
	if full == "" {
		return raw
	}
	existing := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &existing)
	}
	merged := defaultUserPreference("")
	for key, value := range existing {
		merged[key] = value
	}
	merged["promptModel"] = full
	merged["autosaveEnabled"] = false
	merged["lastVisitedRouteToRedirectTo"] = "prompts/new_chat"
	encoded, err := json.Marshal(merged)
	if err != nil {
		return raw
	}
	return string(encoded)
}

// updatePickedModelPreference 按官网模型选择器选中 model 后的规则更新 aiStudioUserPreference
// 写入 promptModel、lastSelectedModelCategory 与 _promptModelOverride
func updatePickedModelPreference(raw string, model string, defaultModel string, featured bool) string {
	defaultFull := fullModelName(defaultModel)
	modelFull := fullModelName(model)
	existing := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &existing)
	}
	merged := defaultUserPreference(defaultFull)
	for key, value := range existing {
		merged[key] = value
	}
	if modelFull != "" {
		merged["promptModel"] = modelFull
	}
	if featured {
		merged["lastSelectedModelCategory"] = featuredTab
	} else {
		merged["lastSelectedModelCategory"] = "All"
	}
	if defaultFull != "" {
		merged["_promptModelOverride"] = defaultFull
	}
	merged["autosaveEnabled"] = false
	merged["lastVisitedRouteToRedirectTo"] = "prompts/new_chat"
	encoded, err := json.Marshal(merged)
	if err != nil {
		return raw
	}
	return string(encoded)
}

// syncXapTourStorage 按官网 RXb 构造逻辑维护 xap-tour 与 xap-tour-expire（有效期 180 天）
func syncXapTourStorage(storage map[string]string, now time.Time) (string, string) {
	tour := storage[xapTourStorageKey]
	if expireRaw := strings.TrimSpace(storage[xapTourExpireStorageKey]); expireRaw != "" {
		if expireMs, err := strconv.ParseInt(expireRaw, 10, 64); err == nil && expireMs < now.UnixMilli() {
			tour = ""
		}
	}
	return tour, strconv.FormatInt(now.UnixMilli()+xapTourLifetimeMs, 10)
}

// parseActiveModelPromos 从 ListPromos 响应提取未过期的 /prompts/new_chat?model=<ID> 推广模型短名集合
// 0-based 字段 promo[12][0] 为过期 Unix 秒数，promo[4][1] 为目标路由列表
func parseActiveModelPromos(body []byte, now time.Time) map[string]bool {
	var root []json.RawMessage
	if json.Unmarshal(body, &root) != nil || len(root) == 0 {
		return nil
	}
	var promos [][]json.RawMessage
	if json.Unmarshal(root[0], &promos) != nil {
		return nil
	}
	active := map[string]bool{}
	for _, promo := range promos {
		if len(promo) < 5 {
			continue
		}
		if len(promo) > 12 && !isJSONNull(promo[12]) {
			var expire []string
			if json.Unmarshal(promo[12], &expire) == nil && len(expire) > 0 {
				if sec, err := strconv.ParseInt(expire[0], 10, 64); err == nil && sec <= now.Unix() {
					continue
				}
			}
		}
		var target []json.RawMessage
		if json.Unmarshal(promo[4], &target) != nil || len(target) < 2 {
			continue
		}
		var routes []string
		if json.Unmarshal(target[1], &routes) != nil {
			continue
		}
		for _, route := range routes {
			const prefix = "prompts/new_chat?model="
			if modelID, ok := strings.CutPrefix(route, prefix); ok {
				if cut := strings.IndexByte(modelID, '&'); cut >= 0 {
					modelID = modelID[:cut]
				}
				if modelID != "" {
					active[modelID] = true
				}
			}
		}
	}
	return active
}

// syncLocalStorageToVM 将多项 localStorage 更新同步到当前活跃 VM（短暂持 vmMu，不得在持 vmMu 时调用）
func (runtime *goWAARuntime) syncLocalStorageToVM(ctx context.Context, entries map[string]string) {
	runtime.vmMu.Lock()
	vm := runtime.vm
	runtime.vmMu.Unlock()
	if vm == nil {
		return
	}
	for name, value := range entries {
		_ = vm.SetLocalStorage(ctx, name, value)
	}
}

// persistPickedModel 在模型选择器点击后更新 aiStudioUserPreference 与推广关闭标记
// 通过后台任务异步调用 syncLocalStorageToVM（调用方持有 vmMu，不能同步重入）
func (runtime *goWAARuntime) persistPickedModel(ctx context.Context, model string, featured bool) {
	if runtime.storage == nil || model == "" {
		return
	}
	defaultModel := runtime.pageFlags.defaultModel
	shortID := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	isPromo := shortID != "" && runtime.isPromoModel(shortID)
	entries := map[string]string{}
	runtime.storage.updateAsync(func(items map[string]string) bool {
		updated := updatePickedModelPreference(items[userPreferenceStorageKey], model, defaultModel, featured)
		changed := items[userPreferenceStorageKey] != updated
		items[userPreferenceStorageKey] = updated
		entries[userPreferenceStorageKey] = updated
		if isPromo {
			promoKey := tryModelPromoPrefix + shortID
			if items[promoKey] != "true" {
				items[promoKey] = "true"
				changed = true
			}
			entries[promoKey] = "true"
		}
		return changed
	})
	runtime.startBackground(ctx, func(bg context.Context) {
		if bg.Err() == nil {
			runtime.syncLocalStorageToVM(bg, entries)
		}
	})
}

// setPromoModels 记录 ListPromos 返回的未过期推广模型集合，若当前页面模型在集合中则同步写入已关闭推广标记
func (runtime *goWAARuntime) setPromoModels(ctx context.Context, promos map[string]bool) {
	if len(promos) == 0 {
		return
	}
	runtime.promoMu.Lock()
	runtime.promoModels = promos
	runtime.promoMu.Unlock()
	if runtime.storage == nil || runtime.elements == nil {
		return
	}
	shortID := strings.TrimPrefix(runtime.elements.pageModel(), "models/")
	if shortID != "" && promos[shortID] {
		key := tryModelPromoPrefix + shortID
		wrote := false
		runtime.storage.updateAsync(func(items map[string]string) bool {
			if items[key] == "true" {
				return false
			}
			items[key] = "true"
			wrote = true
			return true
		})
		if wrote {
			runtime.syncLocalStorageToVM(ctx, map[string]string{key: "true"})
		}
	}
}

// isPromoModel 判断短模型 ID 是否在本页 ListPromos 返回的未过期推广模型中
func (runtime *goWAARuntime) isPromoModel(shortID string) bool {
	runtime.promoMu.Lock()
	defer runtime.promoMu.Unlock()
	return runtime.promoModels[shortID]
}

// cookieBarRecord 是 Cookie 提示条在 localStorage 中记录的一次选择
type cookieBarRecord struct {
	Category string `json:"category"`
	Date     string `json:"date"`
	SiteID   string `json:"siteId"`
	Status   string `json:"status"`
	UUID     string `json:"uuid"`
}

// welcomeSeenPreference 是把 has_seen_g1_welcome_dialog 记为已看过的 UpdateUserPreferences 请求体
const welcomeSeenPreference = `[[null,null,null,null,null,null,null,null,null,null,null,1],[["has_seen_g1_welcome_dialog"]]]`

// dismissOverlays 在页面启动完成后关闭启动弹层
// Google AI 方案账户未看过欢迎框时发 UpdateUserPreferences；2a.json 就绪且需显示提示条时发拒绝记录
func (runtime *goWAARuntime) dismissOverlays(ctx context.Context) {
	if !closedBefore(ctx, runtime.startupDone) {
		return
	}
	tier, _ := decodeBenefitTier(runtime.pageCatalog.Tier)
	if tier.HeaderValue() != "" && !welcomeSeen(runtime.preferences) {
		runtime.sendPageRPCs(ctx, runtime.headers.Get("x-goog-api-key"), runtime.headers.Get("x-aistudio-visit-id"), runtime.currentLoggingExtension(), []pageRPC{{"UpdateUserPreferences", welcomeSeenPreference}})
	}
	if !closedBefore(ctx, runtime.cookieBarReady()) {
		return
	}
	_ = runtime.rejectCookieBar(ctx)
}

// requestGDPProfile 在权益 benefitTier 满足导航栏条件时读取 Google Developer Program 权益并处理额度入口
// 各请求在发出时带 extension 返回的日志上下文，GetLoggingContext 尚未返回时为空
func (runtime *goWAARuntime) requestGDPProfile(ctx context.Context, apiKey string, visitID string, benefitTier []byte, extension func() string) {
	if !runtime.pageFlags.requestsGDPProfile(benefitTier) {
		return
	}
	profile := runtime.sendPageRPCs(ctx, apiKey, visitID, extension(), []pageRPC{gdpProfileRPC})[0]
	runtime.loadGDPCredits(ctx, apiKey, visitID, extension(), profile)
}

// gdpProfile 是 GetGdpProfileAndBenefits 响应中决定导航栏额度入口的字段
type gdpProfile struct {
	// member 对应 0-based 下标 0（field 1）：账户已加入 Google Developer Program
	member bool
	// offers 对应 0-based 下标 1（field 2）的条数：可兑换的额度
	offers int
	// claimable 对应 0-based 下标 3（field 4）非空：可领取的每月额度
	claimable bool
}

// parseGDPProfile 解析 GetGdpProfileAndBenefits 的 JSPB 响应
func parseGDPProfile(body []byte) (gdpProfile, error) {
	var fields []json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return gdpProfile{}, err
	}
	field := func(index int) string {
		if index < len(fields) {
			return string(fields[index])
		}
		return "null"
	}
	var offers []json.RawMessage
	if err := json.Unmarshal([]byte(field(1)), &offers); err != nil {
		return gdpProfile{}, err
	}
	return gdpProfile{member: field(0) == "1" || field(0) == "true", offers: len(offers), claimable: field(3) != "null"}, nil
}

// billingTargetingFeature 是官网以 EvaluateTargeting 查询结算账号时的固定功能字段
const billingTargetingFeature = `[2,[2,3,4]]`

// loadGDPCredits 按官网导航栏规则处理 Google Developer Program 权益响应
// 已加入且有可兑换额度、或开启 gdpClaim 且未加入但可领取时查 ListBillingAccounts，再按开关查 EvaluateTargeting
func (runtime *goWAARuntime) loadGDPCredits(ctx context.Context, apiKey string, visitID string, extension string, body []byte) {
	profile, err := parseGDPProfile(body)
	if err != nil {
		return
	}
	flags := runtime.pageFlags
	claim := flags.gdpClaim && !profile.member && profile.claimable
	if claim || profile.member && profile.offers > 0 {
		if extension == "" {
			extension = runtime.currentLoggingExtension()
		}
		accounts := runtime.sendPageRPCs(ctx, apiKey, visitID, extension, []pageRPC{{"ListBillingAccounts", "[]"}})[0]
		if targeting := billingTargetingBody(accounts); flags.billingTargeting && targeting != "" {
			if extension == "" {
				extension = runtime.currentLoggingExtension()
			}
			runtime.sendPageRPCs(ctx, apiKey, visitID, extension, []pageRPC{{"EvaluateTargeting", targeting}})
		}
	}
}

// billingTargetingBody 按 ListBillingAccounts 响应顺序构造 EvaluateTargeting 正文
// 账号名去掉 billingAccounts/ 前缀，无结算账号时返回空串
func billingTargetingBody(accounts []byte) string {
	var response []json.RawMessage
	if json.Unmarshal(accounts, &response) != nil || len(response) == 0 {
		return ""
	}
	var list [][]json.RawMessage
	if json.Unmarshal(response[0], &list) != nil {
		return ""
	}
	ids := make([]string, 0, len(list))
	for _, account := range list {
		var name string
		if len(account) > 0 && json.Unmarshal(account[0], &name) == nil {
			ids = append(ids, strings.TrimPrefix(name, "billingAccounts/"))
		}
	}
	if len(ids) == 0 {
		return ""
	}
	encoded, _ := json.Marshal(ids)
	return `[null,` + string(encoded) + `,` + billingTargetingFeature + `]`
}

// mediaDisclaimer 是 UserPreferences 中首次上传素材确认的 0-based 下标（field 2）与 field mask 名称
var mediaDisclaimer = bidiDisclaimer{index: 1, mask: "uploading_media_disclaimer_ack"}

// pageTokenLifetime 是页面载入时取得的 Drive access token 在上传附件时仍沿用的时长
const pageTokenLifetime = 50 * time.Minute

// insertPause 返回插入文件时相邻两步之间的停顿：点开插入菜单后点上传文件、选好文件、阅读确认框后点确认
func insertPause() time.Duration {
	return 800*time.Millisecond + rand.N(600*time.Millisecond)
}

// pauseContext 等待 duration，ctx 先结束时提前返回
func pauseContext(ctx context.Context, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// requestStartup 按 offsets 在 pageStarted 后分组并发发出 pageStartupRPCs
// GetUserPreferences 返回后关闭 preferencesReady，GenerateAccessToken 返回后关闭 tokenReady
// 全部启动请求结束后关闭 startupDone
func (runtime *goWAARuntime) requestStartup(ctx context.Context, apiKey string, visitID string, pageStarted time.Time, offsets [5]time.Duration) {
	runtime.startupDone, runtime.preferencesReady, runtime.tokenReady = make(chan struct{}), make(chan struct{}), make(chan struct{})
	started := runtime.startBackground(ctx, func(bg context.Context) {
		var group sync.WaitGroup
		for index, slot := range []int{0, 2, 3} {
			for position := range pageStartupRPCs[index] {
				group.Go(func() {
					pauseContext(bg, time.Until(pageStarted.Add(offsets[slot])))
					var body []byte
					status := 0
					if bg.Err() == nil {
						body, status = runtime.sendPageRPC(bg, apiKey, visitID, runtime.currentLoggingExtension(), pageStartupRPCs[index][position])
					}
					switch {
					case index == 0 && position == 0:
						runtime.preferences = body
						close(runtime.preferencesReady)
					case index == 1:
						if len(body) > 0 {
							runtime.accessToken, _ = parseFirstString(bytes.NewReader(body), "GenerateAccessToken", "bearer token")
							runtime.tokenAt = time.Now()
						}
						runtime.tokenStatus = status
						close(runtime.tokenReady)
					case index == 2 && position == 1:
						if len(body) > 0 {
							runtime.setPromoModels(bg, parseActiveModelPromos(body, time.Now()))
						}
					}
				})
			}
		}
		group.Wait()
		close(runtime.startupDone)
	})
	if !started {
		close(runtime.preferencesReady)
		close(runtime.tokenReady)
		close(runtime.startupDone)
	}
}

// closedBefore 等待 ready 关闭，ctx 先结束时返回 false
func closedBefore(ctx context.Context, ready chan struct{}) bool {
	select {
	case <-ready:
		return true
	case <-ctx.Done():
		return false
	}
}

// driveDenied 判断页面载入时的 GenerateAccessToken 没有取得 Drive access token（账户未授权 Drive）
func (runtime *goWAARuntime) driveDenied(ctx context.Context) bool {
	return closedBefore(ctx, runtime.tokenReady) && runtime.accessToken == ""
}

// acknowledged 判断 GetUserPreferences 响应中是否已确认 disclaimer 的首次使用提示（对应下标非空）
func acknowledged(preferences []byte, disclaimer bidiDisclaimer) bool {
	var fields []json.RawMessage
	return json.Unmarshal(preferences, &fields) == nil && len(fields) > disclaimer.index && !isJSONNull(fields[disclaimer.index])
}

// beforeUpload 在上传附件前记录官网插入文件的界面操作，返回页面载入时取得的 access token
// 整组操作排入此前空闲区间，放不下时跳过并将步数计入 skippedInserts
// rerun 为真且本页面点过 Run 时跳过界面操作；需等待 GenerateAccessToken（及记录操作时的 GetUserPreferences）返回
// ctx 先结束、无令牌或令牌超过 pageTokenLifetime 时返回空串
func (runtime *goWAARuntime) beforeUpload(ctx context.Context, rerun bool) string {
	if !closedBefore(ctx, runtime.tokenReady) {
		return ""
	}
	if rerun && !runtime.pointer.Clicked().IsZero() {
		return runtime.pageToken()
	}
	if !closedBefore(ctx, runtime.preferencesReady) {
		return ""
	}
	runtime.recordInsert(ctx)
	return runtime.pageToken()
}

// recordInsert 把插入文件的界面操作排入此前空闲区间，放不下时跳过并将步数计入 skippedInserts；调用前 GetUserPreferences 已返回
func (runtime *goWAARuntime) recordInsert(ctx context.Context) {
	dialog := !runtime.mediaAcknowledged.Load() && !acknowledged(runtime.preferences, mediaDisclaimer)
	menu, picker := insertPause(), insertPause()
	var reading time.Duration
	steps := 2
	if dialog {
		reading, steps = insertPause(), 3
	}
	finished := time.Now()
	opened := finished.Add(-menu - picker - reading)
	if opened.Before(runtime.elements.lastRecorded()) {
		runtime.skippedInserts.Add(int64(steps))
		return
	}
	runtime.elements.insertClicked(opened)
	runtime.elements.insertClicked(opened.Add(menu))
	if dialog {
		runtime.mediaAcknowledged.Store(true)
		runtime.elements.disclaimer(opened.Add(menu+picker), finished)
		runtime.acknowledge(ctx, mediaDisclaimer, finished)
	}
}

// pageToken 返回页面载入时取得、仍在 pageTokenLifetime 内的 access token，没有时为空
func (runtime *goWAARuntime) pageToken() string {
	if time.Since(runtime.tokenAt) > pageTokenLifetime {
		return ""
	}
	return runtime.accessToken
}

// acknowledgeRobotics 在页面首次运行 Robotics 模型且账户没有确认过该模型的首次使用提示时发出确认，不等待响应；GetUserPreferences 尚未返回时留到下一次运行
func (runtime *goWAARuntime) acknowledgeRobotics(ctx context.Context, model string) {
	if !strings.HasPrefix(model, "models/gemini-robotics") || runtime.roboticsAcknowledged.Load() {
		return
	}
	select {
	case <-runtime.preferencesReady:
	default:
		return
	}
	disclaimer := bidiDisclaimers[BidiModeRobotics]
	if runtime.roboticsAcknowledged.Store(true); !acknowledged(runtime.preferences, disclaimer) {
		runtime.acknowledge(ctx, disclaimer, time.Now())
	}
}

// acknowledge 在后台以 Priority u=0 发出 disclaimer 的确认时刻为 confirmed 的 UpdateUserPreferences
func (runtime *goWAARuntime) acknowledge(ctx context.Context, disclaimer bidiDisclaimer, confirmed time.Time) {
	headers, err := runtime.rpcHeaders(runtime.headers.Get("x-goog-api-key"))
	if err != nil {
		return
	}
	headers.Set("X-AIStudio-Visit-Id", runtime.headers.Get("x-aistudio-visit-id"))
	if extension := runtime.currentLoggingExtension(); extension != "" {
		headers.Set("X-Goog-Ext-519733851-Bin", extension)
	}
	headers.Set("Priority", "u=0")
	body, _ := json.Marshal(disclaimerBody(disclaimer, confirmed))
	runtime.startBackground(ctx, func(bg context.Context) {
		runtime.drain(runtime.do(bg, http.MethodPost, makerSuiteRPCURL+"UpdateUserPreferences", body, headers))
	})
}

// uploaded 在附件上传后立即经 drive.count 为各附件并发发出单文件 CountTokens
// 仅对非 image/* Drive 文件登记到 attachedFiles 供发送后读缩略图；图片文件登记到 elements 供回答占位曝光 VE
func (runtime *goWAARuntime) uploaded(ctx context.Context, files []FileRef, drive pageDrive) {
	model := runtime.elements.pageModel()
	for _, file := range files {
		body, _ := json.Marshal([]any{model, nil, []any{model, []any{[]any{[]any{[]any{nil, nil, nil, nil, nil, []string{file.ID}}}, "user"}}}})
		runtime.countChip(ctx, body, drive.count)
		if strings.HasPrefix(strings.ToLower(file.MIME), "image/") {
			runtime.elements.recordImageFile(file.ID)
		} else {
			runtime.attachedFiles.Store(file.ID, drive)
		}
	}
}

// marshalInlineCountBody 单次预分配构造内联附件伴随 CountTokens 的请求正文，与 json.Marshal 逐字节一致
func marshalInlineCountBody(model string, file inlineFile) []byte {
	modelJSON, _ := json.Marshal(model)
	mimeJSON, _ := json.Marshal(file.blob.MIME)
	nameJSON, _ := json.Marshal(file.name)
	rawB64 := file.blob.RawBase64()
	var rawData []byte
	b64Len := len(rawB64)
	if b64Len == 0 {
		rawData = file.blob.Bytes()
		b64Len = base64.StdEncoding.EncodedLen(len(rawData))
	}
	// [model,null,[model,[[[[null,null,[mime,"<b64>",null,null,null,name]]],"user"]]]]
	buf := make([]byte, 0, 2*len(modelJSON)+len(mimeJSON)+len(nameJSON)+b64Len+48)
	buf = append(buf, '[')
	buf = append(buf, modelJSON...)
	buf = append(buf, `,null,[`...)
	buf = append(buf, modelJSON...)
	buf = append(buf, `,[[[[null,null,[`...)
	buf = append(buf, mimeJSON...)
	buf = append(buf, `,"`...)
	if len(rawB64) > 0 {
		buf = append(buf, rawB64...)
	} else if len(rawData) > 0 {
		start := len(buf)
		buf = buf[:start+b64Len]
		base64simd.Encode(buf[start:], rawData)
	}
	buf = append(buf, `",null,null,null,`...)
	buf = append(buf, nameJSON...)
	buf = append(buf, `]]],"user"]]]]`...)
	return buf
}

// marshalInlineCountParts 返回内联附件 CountTokens 的零拷贝分段正文；已编码 Base64 不足 4096 字节时返回 nil
func marshalInlineCountParts(model string, file inlineFile) [][]byte {
	rawB64 := file.blob.RawBase64()
	if len(rawB64) < 4096 {
		return nil
	}
	modelJSON, _ := json.Marshal(model)
	mimeJSON, _ := json.Marshal(file.blob.MIME)
	nameJSON, _ := json.Marshal(file.name)
	prefix := make([]byte, 0, 2*len(modelJSON)+len(mimeJSON)+32)
	prefix = append(prefix, '[')
	prefix = append(prefix, modelJSON...)
	prefix = append(prefix, `,null,[`...)
	prefix = append(prefix, modelJSON...)
	prefix = append(prefix, `,[[[[null,null,[`...)
	prefix = append(prefix, mimeJSON...)
	prefix = append(prefix, `,"`...)
	suffix := make([]byte, 0, len(nameJSON)+32)
	suffix = append(suffix, `",null,null,null,`...)
	suffix = append(suffix, nameJSON...)
	suffix = append(suffix, `]]],"user"]]]]`...)
	return [][]byte{prefix, rawB64, suffix}
}

// inlined 在附件内联时经 count 为每个附件并发发出只含该文件内联数据的 CountTokens
// rerun 为真且本页面点过 Run 时附件已在对话中，跳过发送
func (runtime *goWAARuntime) inlined(ctx context.Context, rerun bool, files []inlineFile, count func(context.Context, []byte) ([]byte, error)) {
	runtime.inlinedWith(ctx, rerun, files, count, nil)
}

// inlinedWith 与 inlined 相同；提供 countParts 且附件达分段阈值（4096 字节）时按分段零拷贝发送
func (runtime *goWAARuntime) inlinedWith(ctx context.Context, rerun bool, files []inlineFile, count func(context.Context, []byte) ([]byte, error), countParts func(context.Context, [][]byte) ([]byte, error)) {
	runtime.inlinedAfter(ctx, rerun, files, count, countParts, nil)
}

// inlinedAfter 与 inlinedWith 相同，附件当场登记为统计中，gate 放行后才发出 CountTokens；gate 取消或页面已关闭时按 0 结清
func (runtime *goWAARuntime) inlinedAfter(ctx context.Context, rerun bool, files []inlineFile, count func(context.Context, []byte) ([]byte, error), countParts func(context.Context, [][]byte) ([]byte, error), gate *AsyncUploadGate) {
	if rerun && !runtime.pointer.Clicked().IsZero() {
		return
	}
	model := runtime.elements.pageModel()
	for _, file := range files {
		file := file
		counted := runtime.elements.chipCounting()
		started := runtime.startBackground(ctx, func(bg context.Context) {
			if !gate.wait() {
				counted(0)
				return
			}
			tokens := 0
			var response []byte
			var err error
			if countParts != nil {
				if parts := marshalInlineCountParts(model, file); len(parts) > 0 {
					response, err = countParts(bg, parts)
				} else {
					response, err = count(bg, marshalInlineCountBody(model, file))
				}
			} else {
				response, err = count(bg, marshalInlineCountBody(model, file))
			}
			if err == nil {
				usage, _ := ParseTokenCount(bytes.NewReader(response))
				tokens = int(usage.InputTokens)
			}
			counted(tokens)
		})
		if !started {
			counted(0)
		}
	}
}

// countChip 在后台经 count 发出输入框单个附件的 CountTokens，仅随页面关闭取消
// 统计出的 token 数回填至 pageElements，计入带该附件的回答结束事件
func (runtime *goWAARuntime) countChip(ctx context.Context, body []byte, count func(context.Context, []byte) ([]byte, error)) {
	counted := runtime.elements.chipCounting()
	started := runtime.startBackground(ctx, func(bg context.Context) {
		tokens := 0
		if response, err := count(bg, body); err == nil {
			usage, _ := ParseTokenCount(bytes.NewReader(response))
			tokens = int(usage.InputTokens)
		}
		counted(tokens)
	})
	if !started {
		counted(0)
	}
}

// readAttachedMeta 在发出 GenerateContent 后 [700, 900) ms 经上传时登记的 pageDrive 读取末个 user 轮的非图片 Drive 附件
func (runtime *goWAARuntime) readAttachedMeta(ctx context.Context, body []byte, meta *GenerateBodyMeta) {
	var ids []string
	if meta != nil {
		ids = meta.LastUserFileIDs
	} else {
		ids = camoufoxnative.GenerateFiles(body)
	}
	for _, id := range ids {
		if drive, ok := runtime.attachedFiles.LoadAndDelete(id); ok {
			fileID := id
			target := drive.(pageDrive)
			runtime.afterBackground(ctx, 700*time.Millisecond+rand.N(200*time.Millisecond), func(bg context.Context) {
				target.read(bg, fileID)
			})
		}
	}
}

// welcomeSeen 判断 GetUserPreferences 响应 0-based 下标 11（field 12，欢迎对话框已看标记）是否为 1 或 true
func welcomeSeen(preferences []byte) bool {
	var fields []json.RawMessage
	if json.Unmarshal(preferences, &fields) != nil || len(fields) < 12 {
		return false
	}
	value := string(fields[11])
	return value == "1" || value == "true"
}

// rejectCookieBar 在未记录提示条选择且当前地区需要显示时发出 CreateAuditRecord
// 随后将拒绝记录写入 pageStorage 并同步至活跃 VM，每个账户仅执行一次
func (runtime *goWAARuntime) rejectCookieBar(ctx context.Context) error {
	if _, ok := runtime.profile.LocalStorage[cookieBarStorageKey]; ok {
		return nil
	}
	notes := runtime.pageCache.notes(cookieBarConfigURL(runtime.cookieBarLanguage))
	if notes.ConsentOptional {
		return nil
	}
	text := notes.Consent
	key := runtime.pageCache.notes(cookieBarScript).AuditKey
	if text == "" || key == "" {
		return errors.New("Cookie 提示条文案或 API key 未载入")
	}
	now := time.Now()
	runtime.analytics.rejected(now)
	record := cookieBarRecord{Category: "2A", Date: now.UTC().Format("2006-01-02T15:04:05.000Z"), SiteID: cookieBarSite, Status: "REJECTED", UUID: newUUIDv4()}
	body, err := json.Marshal([]any{auditRecordBody(text, record), 264, []any{nil, nil, nil, nil, []any{runtime.userAgent, runtime.cookieBarLanguage}}, []any{now.UnixMilli(), now.UnixMilli()}})
	if err != nil {
		return err
	}
	headers := corsHeaders(auditRecordURL)
	headers.Set("Priority", "u=0")
	headers.Set("X-Goog-Api-Key", key)
	headers.Set("Content-Type", "application/json+protobuf")
	headers.Set("X-User-Agent", "grpc-web-javascript/0.1")
	runtime.drain(runtime.do(ctx, http.MethodPost, auditRecordURL, body, headers))
	encoded, err := json.Marshal([]cookieBarRecord{record})
	if err != nil {
		return err
	}
	cookieBarValue := string(encoded)
	runtime.storage.updateAsync(func(items map[string]string) bool {
		if items[cookieBarStorageKey] == cookieBarValue {
			return false
		}
		items[cookieBarStorageKey] = cookieBarValue
		return true
	})
	runtime.vmMu.Lock()
	vm := runtime.vm
	runtime.vmMu.Unlock()
	if vm != nil {
		_ = vm.SetLocalStorage(ctx, cookieBarStorageKey, cookieBarValue)
	}
	return nil
}

// auditRecordBody 编码 Cookie 提示条拒绝选择的审计记录（Base64 protobuf）
// 字段布局：field 2 拒绝选择（535/87/1/1=2），field 3 提示条正文与站点名（969/60），field 4/5 为记录 UUID（19/1）
func auditRecordBody(text string, record cookieBarRecord) string {
	field := func(number int, value []byte) []byte {
		out := appendVarint(nil, uint64(number<<3|2))
		out = appendVarint(out, uint64(len(value)))
		return append(out, value...)
	}
	varint := func(number int, value uint64) []byte {
		return appendVarint(appendVarint(nil, uint64(number<<3)), value)
	}
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	identifier := field(19, field(1, []byte(record.UUID)))
	message := join(
		field(2, join(varint(1, 535), field(2, field(87, field(1, varint(1, 2)))))),
		field(3, join(varint(1, 969), field(3, field(60, join(field(1, []byte(text)), field(2, []byte(record.SiteID))))))),
		field(4, identifier),
		field(5, identifier),
	)
	return base64.StdEncoding.EncodeToString(message)
}

// cookieBarConfigNotes 解析 2a.json 为缓存条目：required 为 false 时标记当前地区不需要提示条，否则推出提示条正文
func cookieBarConfigNotes(config []byte) (pageCacheNotes, error) {
	var parsed struct {
		Required *bool `json:"required"`
	}
	if err := json.Unmarshal(config, &parsed); err != nil {
		return pageCacheNotes{}, errors.New("Cookie 提示条文案无效")
	}
	if parsed.Required != nil && !*parsed.Required {
		return pageCacheNotes{ConsentOptional: true}, nil
	}
	text, err := cookieBarText(config)
	return pageCacheNotes{Consent: text}, err
}

// cookieBarText 按 2a.json 的文案推出提示条正文：站点名替换 [This site]，末尾接“了解详情”链接
func cookieBarText(config []byte) (string, error) {
	var parsed struct {
		Content struct {
			MainText string `json:"mainText"`
			MoreText string `json:"moreText"`
			MoreURL  string `json:"moreUrl"`
		} `json:"content"`
	}
	if err := json.Unmarshal(config, &parsed); err != nil || parsed.Content.MainText == "" {
		return "", errors.New("Cookie 提示条文案无效")
	}
	return strings.Replace(parsed.Content.MainText, "[This site]", cookieBarSite, 1) + " <a href='" + parsed.Content.MoreURL + "'>" + parsed.Content.MoreText + "</a>", nil
}
