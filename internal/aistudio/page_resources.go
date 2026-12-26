package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// pageResourceKind 是官网文档 HTML 引用、浏览器解析文档时请求的子资源类别
type pageResourceKind int

const (
	// pageStylesheet 是 <link rel="stylesheet">
	pageStylesheet pageResourceKind = iota
	// pagePreloadScript 是 <link rel="preload" as="script">
	pagePreloadScript
	// pageScript 是没有预载的同步 <script src>
	pageScript
)

// pageResource 是官网文档 HTML 引用的一个子资源
type pageResource struct {
	url  string
	kind pageResourceKind
}

// pageIcon 是官网文档 HTML 中的一个图标链接，width 为 sizes 中第一个有效尺寸的宽度，没有时为 -1
type pageIcon struct {
	url   string
	width int
	// rich 表示 apple-touch-icon、apple-touch-icon-precomposed 或 fluid-icon
	rich bool
}

// pageDocument 是从官网文档 HTML 中解析出的子资源与图标，顺序与文档相同
type pageDocument struct {
	resources []pageResource
	icons     []pageIcon
	// lang 是 html 元素的 lang 属性
	lang string
	// baseURI 是文档首个带 href 属性的 base 元素解析后的地址，没有时为空
	baseURI string
	// symbolsFont 是文档内联样式中 Google Symbols 字体的地址
	symbolsFont string
	// monoFont 是文档内联样式中 Google Sans Mono 字体的地址
	monoFont string
}

// monoFontPattern 匹配文档内联样式中 Google Sans Mono 字体的地址
var monoFontPattern = regexp.MustCompile(`font-family:'Google Sans Mono';[^}]*?src:url\((https://fonts\.gstatic\.com/[^)]+)\)`)

// symbolsFontPattern 匹配文档内联样式中 Google Symbols 字体的地址
var symbolsFontPattern = regexp.MustCompile(`font-family:'Google Symbols';[^}]*?src:url\((https://fonts\.gstatic\.com/l/font\?kit=[^)]+)\)`)

// iconSizePattern 匹配 sizes 属性中的一个有效尺寸
var iconSizePattern = regexp.MustCompile(`(?i)^([1-9][0-9]*)x[1-9][0-9]*$`)

// parsePageDocument 按 Firefox 规则提取文档 HTML 中的样式表、预载脚本、同步脚本与图标
// 地址按文档首个 <base href> 解析
func parsePageDocument(body []byte, pageURL string) pageDocument {
	base, _ := url.Parse(pageURL)
	resolve := func(raw string) string {
		target, err := base.Parse(strings.TrimSpace(raw))
		if err != nil {
			return ""
		}
		return target.String()
	}
	var document pageDocument
	preloaded := map[string]bool{}
	noscript := false
	pos, n := 0, len(body)
	for pos < n {
		lt := bytes.IndexByte(body[pos:], '<')
		if lt < 0 {
			return document
		}
		pos += lt + 1
		if pos >= n {
			return document
		}
		if body[pos] == '!' {
			if pos+2 < n && body[pos+1] == '-' && body[pos+2] == '-' {
				if end := bytes.Index(body[pos+3:], []byte("-->")); end >= 0 {
					pos = pos + 3 + end + 3
					continue
				}
				return document
			}
			if end := bytes.IndexByte(body[pos:], '>'); end >= 0 {
				pos += end + 1
				continue
			}
			return document
		}
		closing := false
		if body[pos] == '/' {
			closing = true
			pos++
		}
		nameStart := pos
		for pos < n && isHTMLTagNameByte(body[pos]) {
			pos++
		}
		if pos == nameStart {
			continue
		}
		tag := strings.ToLower(string(body[nameStart:pos]))
		if closing {
			if end := bytes.IndexByte(body[pos:], '>'); end >= 0 {
				pos += end + 1
			} else {
				pos = n
			}
			if tag == "noscript" {
				noscript = false
			}
			continue
		}
		needAttrs := !noscript && (tag == "html" || tag == "base" || tag == "link" || tag == "script")
		var attributes map[string]string
		if needAttrs {
			attributes = make(map[string]string)
		}
		var selfClosing bool
		pos, selfClosing = scanHTMLAttributes(body, pos, attributes)
		if tag == "noscript" {
			if !selfClosing {
				noscript = true
			}
			continue
		}
		if tag == "style" {
			endIdx, nextPos := findHTMLRawTextEnd(body, pos, "</style")
			if !noscript {
				if match := symbolsFontPattern.FindSubmatch(body[pos:endIdx]); match != nil && document.symbolsFont == "" {
					document.symbolsFont = string(match[1])
				}
				if match := monoFontPattern.FindSubmatch(body[pos:endIdx]); match != nil && document.monoFont == "" {
					document.monoFont = string(match[1])
				}
			}
			pos = nextPos
			continue
		}
		if tag == "script" {
			if !noscript {
				_, async := attributes["async"]
				_, deferred := attributes["defer"]
				source := resolve(attributes["src"])
				if attributes["src"] != "" && !async && !deferred && attributes["type"] != "module" && !preloaded[source] {
					document.resources = append(document.resources, pageResource{url: source, kind: pageScript})
				}
			}
			if !selfClosing {
				_, pos = findHTMLRawTextEnd(body, pos, "</script")
			}
			continue
		}
		if noscript {
			continue
		}
		switch tag {
		case "html":
			document.lang = attributes["lang"]
		case "base":
			if document.baseURI == "" {
				if href, ok := attributes["href"]; ok {
					if parsed, err := base.Parse(strings.TrimSpace(href)); err == nil {
						base = parsed
						document.baseURI = parsed.String()
					}
				}
			}
		case "link":
			href := resolve(attributes["href"])
			if href == "" {
				continue
			}
			rels := strings.Fields(strings.ToLower(attributes["rel"]))
			switch {
			case slices.Contains(rels, "stylesheet"):
				document.resources = append(document.resources, pageResource{url: href, kind: pageStylesheet})
			case slices.Contains(rels, "preload") && strings.EqualFold(attributes["as"], "script"):
				document.resources = append(document.resources, pageResource{url: href, kind: pagePreloadScript})
				preloaded[href] = true
			default:
				rich := slices.Contains(rels, "apple-touch-icon") || slices.Contains(rels, "apple-touch-icon-precomposed") || slices.Contains(rels, "fluid-icon")
				if rich || slices.Contains(rels, "icon") {
					document.icons = append(document.icons, pageIcon{url: href, width: iconWidth(attributes["sizes"]), rich: rich})
				}
			}
		}
	}
	return document
}

func isHTMLTagNameByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == ':'
}

func isHTMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

// unescapeHTMLAttr 反转义常见属性实体与数字字符引用，不触发标准库实体表初始化；遇到非常见命名实体时回落到 html.UnescapeString
func unescapeHTMLAttr(raw string) string {
	amp := strings.IndexByte(raw, '&')
	if amp < 0 {
		return raw
	}
	var out strings.Builder
	out.Grow(len(raw))
	i := 0
	for i < len(raw) {
		next := strings.IndexByte(raw[i:], '&')
		if next < 0 {
			out.WriteString(raw[i:])
			return out.String()
		}
		out.WriteString(raw[i : i+next])
		i += next
		semi := strings.IndexByte(raw[i+1:], ';')
		if semi < 0 {
			out.WriteString(raw[i:])
			return out.String()
		}
		entity := raw[i+1 : i+1+semi]
		switch entity {
		case "amp":
			out.WriteByte('&')
		case "lt":
			out.WriteByte('<')
		case "gt":
			out.WriteByte('>')
		case "quot":
			out.WriteByte('"')
		case "apos":
			out.WriteByte('\'')
		default:
			if len(entity) > 1 && entity[0] == '#' {
				var code uint64
				var err error
				if entity[1] == 'x' || entity[1] == 'X' {
					code, err = strconv.ParseUint(entity[2:], 16, 32)
				} else {
					code, err = strconv.ParseUint(entity[1:], 10, 32)
				}
				if err == nil && code > 0 && code <= 0x10FFFF {
					out.WriteRune(rune(code))
					i += semi + 2
					continue
				}
			}
			// 非已知实体（或 URL 查询串裸 &）：若 entity 含非字母则原样保留，仅疑似命名实体回落 stdhtml
			allAlphaNum := len(entity) > 0
			for k := 0; k < len(entity); k++ {
				c := entity[k]
				if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
					allAlphaNum = false
					break
				}
			}
			if allAlphaNum {
				return stdhtml.UnescapeString(raw)
			}
			out.WriteByte('&')
			i++
			continue
		}
		i += semi + 2
	}
	return out.String()
}

// scanHTMLAttributes 扫描开始标签内直到 '>' 的全部属性，attrs 非空时保留同名属性的首个取值
func scanHTMLAttributes(body []byte, pos int, attrs map[string]string) (next int, selfClosing bool) {
	n := len(body)
	for pos < n {
		for pos < n && isHTMLSpace(body[pos]) {
			pos++
		}
		if pos >= n {
			return n, false
		}
		if body[pos] == '>' {
			return pos + 1, selfClosing
		}
		if body[pos] == '/' {
			selfClosing = true
			pos++
			continue
		}
		selfClosing = false
		keyStart := pos
		for pos < n && !isHTMLSpace(body[pos]) && body[pos] != '=' && body[pos] != '>' && body[pos] != '/' {
			pos++
		}
		key := ""
		if attrs != nil {
			key = strings.ToLower(string(body[keyStart:pos]))
		}
		for pos < n && isHTMLSpace(body[pos]) {
			pos++
		}
		val := ""
		if pos < n && body[pos] == '=' {
			pos++
			for pos < n && isHTMLSpace(body[pos]) {
				pos++
			}
			if pos < n && (body[pos] == '"' || body[pos] == '\'') {
				quote := body[pos]
				pos++
				valStart := pos
				for pos < n && body[pos] != quote {
					pos++
				}
				if attrs != nil {
					val = unescapeHTMLAttr(string(body[valStart:pos]))
				}
				if pos < n {
					pos++
				}
			} else {
				valStart := pos
				for pos < n && !isHTMLSpace(body[pos]) && body[pos] != '>' {
					pos++
				}
				if attrs != nil {
					val = unescapeHTMLAttr(string(body[valStart:pos]))
				}
			}
		}
		if attrs != nil && key != "" {
			if _, exists := attrs[key]; !exists {
				attrs[key] = val
			}
		}
	}
	return n, false
}

// findHTMLRawTextEnd 在原始文本元素内大小写不敏感地定位结束标签（如 "</script"）及其后的 '>'
func findHTMLRawTextEnd(body []byte, pos int, closePrefix string) (textEnd int, next int) {
	n := len(body)
	m := len(closePrefix)
	for i := pos; i+m <= n; i++ {
		if body[i] != '<' || body[i+1] != '/' {
			continue
		}
		if !strings.EqualFold(string(body[i:i+m]), closePrefix) {
			continue
		}
		j := i + m
		if j < n && !isHTMLSpace(body[j]) && body[j] != '>' && body[j] != '/' {
			continue
		}
		end := bytes.IndexByte(body[j:], '>')
		if end < 0 {
			return i, n
		}
		return i, j + end + 1
	}
	return n, n
}

// iconWidth 按 Firefox 读取 sizes 中第一个有效尺寸的宽度，any 或没有有效尺寸时为 -1
func iconWidth(sizes string) int {
	for _, size := range strings.Fields(sizes) {
		if strings.EqualFold(size, "any") {
			return -1
		}
		if match := iconSizePattern.FindStringSubmatch(size); match != nil {
			width, _ := strconv.Atoi(match[1])
			return width
		}
	}
	return -1
}

// firefoxRichIconMinWidth 是 Firefox 将普通图标也算作富图标的最小宽度（像素）
const firefoxRichIconMinWidth = 96

// selectPageIcons 按 Firefox FaviconLoader selectIcons 选出富图标与标签页图标
// preferredWidth 为 16 乘以向上取整的 devicePixelRatio（像素）
func selectPageIcons(icons []pageIcon, preferredWidth int) (rich, tab string) {
	var largestRich, bestSized, fallback *pageIcon
	for index := range icons {
		icon := &icons[index]
		if icon.rich || icon.width >= firefoxRichIconMinWidth {
			if largestRich == nil || largestRich.width < icon.width {
				largestRich = icon
			}
		} else {
			fallback = icon
		}
		if icon.width >= preferredWidth && (bestSized == nil || bestSized.width >= icon.width) {
			bestSized = icon
		}
	}
	if largestRich != nil {
		rich = largestRich.url
	}
	switch {
	case bestSized != nil:
		tab = bestSized.url
	case fallback != nil:
		tab = fallback.url
	}
	return rich, tab
}

// fetchSite 返回从官网页面发起的请求的 Sec-Fetch-Site
func fetchSite(target string) string {
	parsed, err := url.Parse(target)
	if err != nil {
		return "cross-site"
	}
	host := parsed.Hostname()
	switch {
	case host == "aistudio.google.com":
		return "same-origin"
	case host == "google.com" || strings.HasSuffix(host, ".google.com"):
		return "same-site"
	}
	return "cross-site"
}

// subresourceHeaders 返回 Firefox 从官网页面请求无 CORS 子资源的请求头
func subresourceHeaders(target, accept, destination, priority string) http.Header {
	headers := http.Header{}
	headers.Set("Accept", accept)
	headers.Set("Referer", aiStudioOrigin+"/")
	site := fetchSite(target)
	if site == "cross-site" {
		headers.Set("Sec-Fetch-Storage-Access", "none")
	}
	headers.Set("Sec-Fetch-Dest", destination)
	headers.Set("Sec-Fetch-Mode", "no-cors")
	headers.Set("Sec-Fetch-Site", site)
	if priority != "" {
		headers.Set("Priority", priority)
	}
	return headers
}

// frontendBundle 返回文档引用的官网前端主程序地址，没有时返回空字符串
func (document pageDocument) frontendBundle() string {
	for _, resource := range document.resources {
		if address, err := url.Parse(resource.url); err == nil && camoufoxnative.FrontendBundle(address) {
			return resource.url
		}
	}
	return ""
}

// optionalDocumentResource 判断官网文档子资源在真实 Firefox 中失败时页面是否照常运行：全部样式表与 Cookie 提示条脚本为可选
func optionalDocumentResource(resource pageResource) bool {
	return resource.kind == pageStylesheet || resource.url == cookieBarScript
}

// loadDocumentResources 按文档顺序并发请求样式表与脚本，全部完成后返回
// 样式表与 Cookie 提示条脚本非取消错误不中止页面载入，ctx 取消时照常返回取消错误
func (runtime *goWAARuntime) loadDocumentResources(ctx context.Context, document pageDocument) error {
	errs := make([]error, len(document.resources))
	var group sync.WaitGroup
	for index, resource := range document.resources {
		accept, destination, priority := "*/*", "script", "u=2"
		switch resource.kind {
		case pageStylesheet:
			accept, destination = "text/css,*/*;q=0.1", "style"
		case pagePreloadScript:
			priority = "u=1"
		}
		headers := subresourceHeaders(resource.url, accept, destination, priority)
		group.Go(func() {
			if err := runtime.fetchCached(ctx, resource.url, headers); err != nil {
				if optionalDocumentResource(resource) && ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					return
				}
				errs[index] = fmt.Errorf("载入官网页面资源 %s: %w", resource.url, err)
			}
		})
	}
	group.Wait()
	return errors.Join(errs...)
}

// loadPageIcons 在后台按 FaviconLoader 规则请求富图标与标签页图标，忽略请求错误
func (runtime *goWAARuntime) loadPageIcons(ctx context.Context, document pageDocument) {
	ratio, ok := numberValue(runtime.profile.Window["devicePixelRatio"])
	if !ok {
		ratio = 1
	}
	rich, tab := selectPageIcons(document.icons, 16*int(math.Ceil(ratio)))
	for _, icon := range []string{rich, tab} {
		if icon == "" {
			continue
		}
		target := icon
		runtime.startBackground(ctx, func(bg context.Context) {
			_ = runtime.fetchCached(bg, target, subresourceHeaders(target, imageAccept, "image", "u=6"))
		})
	}
}

// fetchCached 按账户页面缓存请求子资源：新鲜缓存直接返回，过期且有校验值时发条件请求
// 需要从正文提取字段的资源（由 noteReader 指定）若缓存未保存提取内容，忽略旧校验值重新完整下载
// 读完 200/304 响应后更新缓存并落盘
func (runtime *goWAARuntime) fetchCached(ctx context.Context, target string, headers http.Header) error {
	requested := time.Now()
	address, err := url.Parse(target)
	if err != nil {
		return err
	}
	read := noteReader(address)
	entry, fresh := runtime.pageCache.lookup(target, requested)
	if read != nil && (entry.pageCacheNotes.empty() || strings.HasSuffix(address.Path, "/m="+starterModule) && entry.Modules == nil) {
		entry, fresh = pageCacheEntry{}, false
	}
	if fresh {
		return nil
	}
	if entry.LastModified != "" {
		headers.Set("If-Modified-Since", entry.LastModified)
	}
	if entry.ETag != "" {
		headers.Set("If-None-Match", entry.ETag)
	}
	var body []byte
	response, err := runtime.fetch(ctx, http.MethodGet, target, nil, headers, func(response *http.Response) (err error) {
		if read != nil && response.StatusCode == http.StatusOK {
			body, err = io.ReadAll(response.Body)
		} else {
			_, err = io.Copy(io.Discard, response.Body)
		}
		return err
	})
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusNotModified {
		return fmt.Errorf("HTTP %d", response.StatusCode)
	}
	var notes pageCacheNotes
	if read != nil && response.StatusCode == http.StatusOK {
		if notes, err = read(body); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return runtime.pageCache.store(target, response, time.Now(), notes)
}

// empty 判断缓存条目没有记下任何正文内容
func (notes pageCacheNotes) empty() bool {
	return notes.Loader == nil && !notes.LoaderMissing && notes.Starters == nil && notes.Modules == nil && notes.Fonts == nil && notes.AuditKey == "" && notes.Consent == "" && !notes.ConsentOptional && notes.Gapi == "" && notes.GapiProxy == "" && notes.Tags == nil
}

// noteReader 返回从该资源正文读出缓存内容的函数，不需要读正文的资源返回 nil
func noteReader(address *url.URL) func([]byte) (pageCacheNotes, error) {
	switch {
	case camoufoxnative.FrontendBundle(address):
		return func(body []byte) (pageCacheNotes, error) {
			position, err := scriptLoaderPosition(body)
			if err != nil {
				slog.Warn("AI Studio 前端主程序缺少脚本加载调用，跳过 CSP 行列定位", "url", address.String(), "error", err)
				return pageCacheNotes{LoaderMissing: true}, nil
			}
			return pageCacheNotes{Loader: &position}, nil
		}
	case strings.HasSuffix(address.Path, "/m="+starterModule):
		return func(body []byte) (pageCacheNotes, error) {
			series, err := parseStarterSeries(body)
			return pageCacheNotes{Starters: series, Modules: moduleReferences(body)}, err
		}
	case strings.HasSuffix(address.Path, "/m="+starterDependency):
		return func(body []byte) (pageCacheNotes, error) {
			return pageCacheNotes{Modules: moduleReferences(body)}, nil
		}
	case address.Host == googleFontsHost:
		return func(body []byte) (pageCacheNotes, error) {
			return pageCacheNotes{Fonts: latinFontFaces(body)}, nil
		}
	case address.String() == cookieBarScript:
		return func(body []byte) (pageCacheNotes, error) {
			match := cookieBarKeyPattern.FindSubmatch(body)
			if match == nil {
				return pageCacheNotes{}, errors.New("Cookie 提示条脚本缺少 API key")
			}
			return pageCacheNotes{AuditKey: string(match[1])}, nil
		}
	case strings.HasPrefix(address.String(), cookieBarConfig):
		return cookieBarConfigNotes
	case address.String() == gapiLoaderScript:
		return func(body []byte) (pageCacheNotes, error) {
			loader, err := gapiClientURL(body)
			return pageCacheNotes{Gapi: loader}, err
		}
	case address.String() == gapiProxyScript:
		return func(body []byte) (pageCacheNotes, error) {
			extensions, err := gapiProxyExtensions(body)
			return pageCacheNotes{GapiProxy: extensions}, err
		}
	case address.Scheme+"://"+address.Host == tagManagerOrigin && address.Path == "/gtm.js":
		return func(body []byte) (pageCacheNotes, error) {
			script, err := parseContainerScript(body)
			return pageCacheNotes{Tags: &script}, err
		}
	case address.Scheme+"://"+address.Host == tagManagerOrigin && address.Path == "/gtag/js":
		return func(body []byte) (pageCacheNotes, error) {
			script, err := parseGtagScript(body)
			return pageCacheNotes{Tags: &script}, err
		}
	}
	return nil
}

// notes 返回地址的缓存条目中从正文读出的内容
func (cache *pageCache) notes(target string) pageCacheNotes {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.entries[target].pageCacheNotes
}

// firefoxRedirectionLimit 是 Firefox network.http.redirection-limit 的默认值
const firefoxRedirectionLimit = 20

// navigateFrame 以 Firefox iframe 导航的请求头载入地址并跟随跳转，返回是否收到文档响应
func (runtime *goWAARuntime) navigateFrame(ctx context.Context, target string) bool {
	for redirect := 0; redirect <= firefoxRedirectionLimit; redirect++ {
		headers := http.Header{}
		headers.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		headers.Set("Referer", aiStudioOrigin+"/")
		headers.Set("Upgrade-Insecure-Requests", "1")
		headers.Set("Sec-Fetch-Dest", "iframe")
		headers.Set("Sec-Fetch-Mode", "navigate")
		headers.Set("Sec-Fetch-Site", fetchSite(target))
		headers.Set("Priority", "u=4")
		response, err := runtime.do(ctx, http.MethodGet, target, nil, headers)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode < 300 || response.StatusCode >= 400 {
			return true
		}
		location, err := response.Location()
		if err != nil {
			return false
		}
		target = location.String()
	}
	return false
}

// loadFrame 以 30 s 超时和 Firefox iframe 导航形状载入 WAA 程序插入的 iframe 地址
func (runtime *goWAARuntime) loadFrame(address string) bool {
	ctx, cancel := context.WithTimeout(withResend(context.Background()), 30*time.Second)
	defer cancel()
	return runtime.navigateFrame(ctx, address)
}

// authWarmup 以隐藏 iframe 载入 Cloud Console auth_warmup 并跟随跳转至 authcheck
func (runtime *goWAARuntime) authWarmup(ctx context.Context) {
	target := "https://console.cloud.google.com/onboarding/auth_warmup?origin=" + url.QueryEscape(aiStudioOrigin)
	if runtime.options.AuthUser > 0 {
		target += "&authuser=" + strconv.Itoa(runtime.options.AuthUser)
	}
	runtime.navigateFrame(ctx, target)
}

// pageCacheFile 是账户目录下保存 SpiderMonkey 页面子资源 HTTP 缓存元数据的文件
const pageCacheFile = "spidermonkey-cache.json"

// pageCache 按 Firefox HTTP 缓存新鲜度规则记录账户页面子资源的响应时刻与校验值
// mu 保护 entries，落盘文件为 spidermonkey-cache.json
type pageCache struct {
	mu      sync.Mutex
	path    string
	entries map[string]pageCacheEntry
}

// pageCacheEntry 是一个子资源最近一次响应的缓存元数据
type pageCacheEntry struct {
	// Received 是收到响应的时刻
	Received time.Time `json:"received"`
	// LastUsed 是最近一次命中或写入缓存的时刻，条目数超限时按它淘汰最久未用的
	LastUsed     time.Time `json:"lastUsed,omitempty"`
	Date         string    `json:"date,omitempty"`
	Age          string    `json:"age,omitempty"`
	CacheControl string    `json:"cacheControl,omitempty"`
	LastModified string    `json:"lastModified,omitempty"`
	ETag         string    `json:"etag,omitempty"`
	pageCacheNotes
}

// pageCacheNotes 是从子资源正文中读出、随缓存条目保存的内容，每种资源只有对应的一项
type pageCacheNotes struct {
	// Loader 是前端主程序中脚本加载调用的位置
	Loader *sourcePosition `json:"loader,omitempty"`
	// LoaderMissing 表示已解析过前端主程序且未找到脚本加载调用，命中缓存时不再重下
	LoaderMissing bool `json:"loaderMissing,omitempty"`
	// Starters 是入门卡片模块中各模型系列的入门卡片
	Starters []starterSeries `json:"starters,omitempty"`
	// Modules 是新对话页前端模块中按需加载的模块名，正文中没有时为空切片，没有解析过时为 nil
	Modules []string `json:"modules,omitzero"`
	// Fonts 是 Google Fonts 样式表中拉丁字符子集的字体地址，按字体族名索引
	Fonts map[string]string `json:"fonts,omitempty"`
	// AuditKey 是 Cookie 提示条脚本发 CreateAuditRecord 用的 API key
	AuditKey string `json:"auditKey,omitempty"`
	// Consent 是 Cookie 提示条按页面语言显示的正文
	Consent string `json:"consent,omitempty"`
	// ConsentOptional 表示 2a.json 声明当前地区不需要显示 Cookie 提示条（required 为 false）
	ConsentOptional bool `json:"consentOptional,omitempty"`
	// Gapi 是 api.js 加载 gapi client 模块的地址
	Gapi string `json:"gapi,omitempty"`
	// GapiProxy 是 googleapis.proxy.js 载入代理模块时附加的 le 列表
	GapiProxy string `json:"gapiProxy,omitempty"`
	// Tags 是 GTM 容器脚本或 gtag 脚本中生成 GA4 命中用到的值
	Tags *tagScript `json:"tagScript,omitempty"`
}

// loadPageCache 读取账户目录中的页面缓存元数据，文件不存在时为空缓存
func loadPageCache(storageStatePath string) (*pageCache, error) {
	cache := &pageCache{path: filepath.Join(filepath.Dir(storageStatePath), pageCacheFile), entries: map[string]pageCacheEntry{}}
	data, err := os.ReadFile(cache.path)
	if errors.Is(err, os.ErrNotExist) {
		return cache, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取页面缓存: %w", err)
	}
	if err := json.Unmarshal(data, &cache.entries); err != nil {
		return nil, fmt.Errorf("解析页面缓存: %w", err)
	}
	for target, entry := range cache.entries {
		entry.pageCacheNotes = internPageCacheNotes(target, entry.ETag, entry.LastModified, entry.pageCacheNotes)
		cache.entries[target] = entry
	}
	return cache, nil
}

// lookup 返回地址的缓存条目，以及它在 now 时刻按 max-age 是否仍新鲜；新鲜命中时在内存记录 LastUsed，随下次 store 落盘
func (cache *pageCache) lookup(target string, now time.Time) (pageCacheEntry, bool) {
	cache.mu.Lock()
	entry, ok := cache.entries[target]
	if !ok {
		cache.mu.Unlock()
		return entry, false
	}
	maxAge, cacheable := cacheMaxAge(entry.CacheControl)
	if !cacheable {
		cache.mu.Unlock()
		return entry, false
	}
	age := time.Duration(0)
	if date, err := http.ParseTime(entry.Date); err == nil && entry.Received.After(date) {
		age = entry.Received.Sub(date)
	}
	if seconds, err := strconv.Atoi(entry.Age); err == nil {
		age = max(age, time.Duration(seconds)*time.Second)
	}
	fresh := age+now.Sub(entry.Received) < maxAge
	if fresh {
		entry.LastUsed = now
		cache.entries[target] = entry
	}
	cache.mu.Unlock()
	return entry, fresh
}

// loader 返回前端主程序缓存条目中脚本加载调用的位置
func (cache *pageCache) loader(target string) (sourcePosition, error) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry, ok := cache.entries[target]
	if !ok || entry.Loader == nil {
		return sourcePosition{}, fmt.Errorf("页面缓存缺少前端主程序 %s 的脚本加载调用位置", target)
	}
	return *entry.Loader, nil
}

// starters 返回入门卡片模块缓存条目中的模型系列
func (cache *pageCache) starters(target string) []starterSeries {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.entries[target].Starters
}

// pageCacheMaxEntries 是 spidermonkey-cache.json 保留的最大缓存条目数，超出时淘汰最久未用的条目
const pageCacheMaxEntries = 64

// store 按响应更新缓存条目并落盘：304 刷新新鲜度，200 替换条目与正文提取结果，no-store 删除条目
// 条目数超过 pageCacheMaxEntries 时淘汰最久未用条目（保留本次写入的 target）
func (cache *pageCache) store(target string, response *http.Response, received time.Time, notes pageCacheNotes) error {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry := cache.entries[target]
	header := response.Header
	if response.StatusCode == http.StatusOK {
		etag, lastMod := header.Get("ETag"), header.Get("Last-Modified")
		entry = pageCacheEntry{LastModified: lastMod, ETag: etag, pageCacheNotes: internPageCacheNotes(target, etag, lastMod, notes)}
	}
	entry.Received, entry.LastUsed, entry.Date, entry.Age = received, received, header.Get("Date"), header.Get("Age")
	if value := header.Get("Cache-Control"); value != "" || response.StatusCode == http.StatusOK {
		entry.CacheControl = value
	}
	if strings.Contains(strings.ToLower(entry.CacheControl), "no-store") {
		delete(cache.entries, target)
	} else {
		cache.entries[target] = entry
	}
	cache.pruneLocked(target)
	data, err := json.Marshal(cache.entries)
	if err != nil {
		return err
	}
	return atomicWriteExistingDirFile(cache.path, data, 0o600)
}

// pruneLocked 在条目数超 pageCacheMaxEntries 时按 LastUsed（缺失取 Received）淘汰最久未用项
// 保留本次写入的 keep；调用方持有 mu
func (cache *pageCache) pruneLocked(keep string) {
	if len(cache.entries) <= pageCacheMaxEntries {
		return
	}
	type aged struct {
		address string
		used    time.Time
	}
	list := make([]aged, 0, len(cache.entries))
	for address, entry := range cache.entries {
		if address == keep {
			continue
		}
		used := entry.LastUsed
		if used.IsZero() {
			used = entry.Received
		}
		list = append(list, aged{address: address, used: used})
	}
	slices.SortFunc(list, func(a, b aged) int {
		if a.used.Before(b.used) {
			return -1
		}
		if a.used.After(b.used) {
			return 1
		}
		return strings.Compare(a.address, b.address)
	})
	excess := len(cache.entries) - pageCacheMaxEntries
	for index := 0; index < excess && index < len(list); index++ {
		delete(cache.entries, list[index].address)
	}
}

// cacheMaxAge 返回 Cache-Control 的 max-age，no-cache、no-store 或没有 max-age 时不可直接使用缓存
func cacheMaxAge(value string) (time.Duration, bool) {
	maxAge, found := time.Duration(0), false
	for _, directive := range strings.Split(strings.ToLower(value), ",") {
		name, argument, _ := strings.Cut(strings.TrimSpace(directive), "=")
		switch name {
		case "no-cache", "no-store":
			return 0, false
		case "max-age":
			seconds, err := strconv.Atoi(strings.Trim(argument, `"`))
			if err != nil {
				return 0, false
			}
			maxAge, found = time.Duration(seconds)*time.Second, true
		}
	}
	return maxAge, found
}
