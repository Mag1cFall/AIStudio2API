package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/mozjs"
)

const (
	// pageElementsSource 是官网页面界面元素日志的 log source
	pageElementsSource = 2712
	// pageElementsDelay 是官网界面元素日志从一批的第一条事件到发出这批的延迟
	pageElementsDelay = 10 * time.Second
	// pageElementsBurst 是虚拟时钟上一串界面操作在真实时间中执行完所需的上限，发出时刻已过的一批等它结束再发出
	pageElementsBurst = 200 * time.Millisecond
	// pageElementsBeaconSize 与 pageElementsBeacons 是页面隐藏时每个 sendBeacon 的事件数与 sendBeacon 个数上限
	pageElementsBeaconSize, pageElementsBeacons = 32, 10
	// pageElementsPath 是界面元素日志上下文中官网新对话页的路由
	pageElementsPath = "/" + pageRoute
	// pageElementsHost 是界面元素日志上下文中的页面主机名
	pageElementsHost = "aistudio.google.com"
	// starterModule 是官网新对话页按需加载、内含各模型入门卡片的前端模块
	starterModule = "AgQvWc"
	// starterDependency 是官网新对话页在 starterModule 之前加载的前端模块
	starterDependency = "XVDWwe"
	// starterFollowup 是官网新对话页在 starterDependency 与 starterModule 之后按需加载的前端模块
	starterFollowup = "QrZRi"
)

// 官网新对话页界面元素的 VE 编号
const (
	veLoaded   = 319850
	veRun      = 225921
	veCard     = 261405
	veAnswered = 312781
	veRerun    = 228331
	veUpgrade  = 365044
	// veSelector 是运行设置中的模型选择卡片
	veSelector = 274382
	// veSystem 是运行设置中的系统指令卡片
	veSystem = 274527
	// veLevel 是运行设置中的思考档位下拉框
	veLevel = 334163
	// veInsert 是输入框旁插入图片、视频、音频与文件的按钮
	veInsert = 225926
	// veImageBlock、veImageOverlay 与 veImageAction 为图片附件块 VE（前两者跟踪可见性，后者不跟踪）
	veImageBlock   = 253131
	veImageAction  = 253132
	veImageOverlay = 253133
)

// systemDetail 是系统指令卡片在对话页的元素参数
var systemDetail = []any{nil, nil, nil, nil, nil, nil, nil, "CHAT"}

// levelDetail 返回思考档位下拉框取值为目录编号 level 时的元素参数
func levelDetail(level int64) []any {
	return append(make([]any, 17), []any{strconv.FormatInt(level, 10)})
}

// pageTrackedElements 是页面框架渲染时曝光并跟踪可见性的元素
var pageTrackedElements = []int{281710, 281711, 268858, 281712, 281713}

// pageShellElements 是页面框架渲染时在跟踪元素之后曝光的元素
var pageShellElements = []int{305470, 227591, 227417, 317577}

// pageMainElements 是权益与模型目录返回后新对话页在第一个元素与入门卡片之后曝光的元素
var pageMainElements = []int{veInsert, 296303, 282217, veRun, veSelector, veSystem, veLevel, 228153, 228152, 228154, 233242, 233241, 242417, 329280, 249371, 228155}

// pageMainFirst 是权益与模型目录返回后新对话页第一个曝光的元素，入门卡片与它同时渲染时紧跟其后
const pageMainFirst = 233240

// pageTurnElements 是对话每个模型轮次下方的一组按钮，第二个与第四个为 Rerun 按钮，这一轮回答的 veTurnLate 在下一次扫描中单独曝光
var pageTurnElements = []int{228330, veRerun, veTurnLate, veRerun}

// pageThoughtTurnElements 是带思考的模型轮次在回答结束时曝光的一组按钮，最后的正文段更多选项按钮在 Rerun 中随正文段曝光
var pageThoughtTurnElements = []int{228330, veRerun, veRerun, veRerun, veChunkOptions}

// veTurnLate 是模型轮次下方按钮组的第三个元素
const veTurnLate = 269715

// pageRunElements 是回答结束后输入区重新曝光的元素
var pageRunElements = []int{234541, 234542}

// pageFunctionCallElements 是回答为函数调用时在回答结束时曝光的模型轮次按钮，输入区不重新曝光
var pageFunctionCallElements = []int{228330, veRerun, veTurnLate}

// pageFunctionCallBlock 是函数调用块渲染时曝光的函数响应输入区
var pageFunctionCallBlock = []int{273046, 273045}

// pageFunctionResultElements 是在函数调用块中提交函数结果后的回答结束时曝光的两个模型轮次的按钮与输入区
var pageFunctionResultElements = []int{228330, veRerun, veTurnLate, veRerun, veTurnLate, veRerun, 234541, 234542}

// veData 是界面元素事件的附加数据，按 JS 对象整数键的升序编码：126 为事件毫秒时刻，340 为页面事件参数，618 为曝光毫秒时刻，1174 为元素参数
type veData struct {
	at     int64
	page   any
	shown  int64
	detail any
}

// MarshalJSON 按官网页面的键序编码附加数据
func (data veData) MarshalJSON() ([]byte, error) {
	wire := struct {
		At     [][1]int64 `json:"126,omitempty"`
		Page   any        `json:"340,omitempty"`
		Shown  [][1]int64 `json:"618,omitempty"`
		Detail any        `json:"1174,omitempty"`
	}{Page: data.page, Detail: data.detail}
	if data.at != 0 {
		wire.At = [][1]int64{{data.at}}
	}
	if data.shown != 0 {
		wire.Shown = [][1]int64{{data.shown}}
	}
	encoded, err := scriptJSON(wire)
	return []byte(encoded), err
}

// starterSeries 是 starterModule 中一个模型系列的入门卡片，Models 为匹配页面模型的名单
// GalleryTag 非空时示例应用由 GetAppletGalleryConfig 按标签匹配，Carousel 表示轮播展示
type starterSeries struct {
	ID         string        `json:"id"`
	Models     []string      `json:"models"`
	Cards      []starterCard `json:"cards"`
	GalleryTag string        `json:"gallery_tag,omitempty"`
	Carousel   bool          `json:"carousel,omitempty"`
}

// galleryApplet 是 GetAppletGalleryConfig 响应中的一个画廊示例应用
type galleryApplet struct {
	ID      string
	Title   string
	Tags    []string
	Preview string
}

// starterCard 是一张入门卡片，applet 为示例应用 ID、preview 为示例应用的预览图，提示词卡片为空
type starterCard struct {
	Title   string `json:"title"`
	Applet  string `json:"applet,omitempty"`
	Preview string `json:"preview,omitempty"`
}

var (
	// starterSeriesPattern 匹配 starterModule 中一个系列对象的开头
	starterSeriesPattern = regexp.MustCompile(`\{id:"([^"\\]+)",type:"[a-z]+"`)
	// starterListPattern 匹配系列以 includes 判断模型名单的变量，属性名随官网构建变化
	starterListPattern = regexp.MustCompile(`[\w$]+:a=>(?:[^,]*?)([\w$]+)\.includes\(a\.getName\(\)\)`)
	// starterArrayPattern 匹配系列中卡片数组的开头，第一个是提示词卡片数组，属性名随官网构建变化
	starterArrayPattern = regexp.MustCompile(`[,{\s]([\w$]+):\[\s*\{\s*title:`)
	// starterTitlePattern 匹配卡片对象的标题
	starterTitlePattern = regexp.MustCompile(`(?:^\{|,)\s*title:("(?:[^"\\]|\\.)*")`)
	// starterAppletPattern 匹配卡片对象的示例应用 ID
	starterAppletPattern = regexp.MustCompile(`,\s*appletId:("(?:[^"\\]|\\.)*")`)
	// starterPreviewPattern 匹配卡片对象的预览图地址
	starterPreviewPattern = regexp.MustCompile(`,\s*preview:("(?:[^"\\]|\\.)*")`)
	// starterGalleryDirectPattern 匹配 examples 直接调用 _.gSa(<标签或变量>, ...) 的形式
	starterGalleryDirectPattern = regexp.MustCompile(`^examples:[\w$.]+\((?:"([^"\\]+)"|([\w$]+))`)
	// starterGallerySpreadPattern 匹配 examples 数组内展开 ..._.gSa(<标签或变量>) 的形式
	starterGallerySpreadPattern = regexp.MustCompile(`\.\.\.[\w$.]+\((?:"([^"\\]+)"|([\w$]+))`)
)

// resolveStarterTagVar 解析 starterModule 中桌面端画廊标签变量的值（如 mQc=_.np()?"...-mobile":"..."）
func resolveStarterTagVar(text, name string) string {
	pattern := regexp.MustCompile(`[,;\s]` + regexp.QuoteMeta(name) + `=(?:[^;,\n]*\?[^;,\n]*:)?("(?:[^"\\]|\\.)*")`)
	match := pattern.FindStringSubmatch(text)
	if match == nil {
		return ""
	}
	tag, err := strconv.Unquote(match[1])
	if err != nil {
		return ""
	}
	return strings.Clone(tag)
}

// parseGalleryApplets 从 GetAppletGalleryConfig 响应提取全部画廊示例应用并按首次出现顺序去重
// 0-based 元组字段：[0] ID、[1] 标题、[6] 标签字符串数组、[5] 或 [8] 预览图地址
func parseGalleryApplets(body []byte) []galleryApplet {
	var root any
	if json.Unmarshal(body, &root) != nil {
		return nil
	}
	var applets []galleryApplet
	seen := map[string]struct{}{}
	var walk func(node any)
	walk = func(node any) {
		list, ok := node.([]any)
		if !ok {
			return
		}
		if len(list) >= 9 {
			id, okID := list[0].(string)
			title, okTitle := list[1].(string)
			rawTags, okTags := list[6].([]any)
			if okID && okTitle && okTags && id != "" && title != "" {
				tags := make([]string, 0, len(rawTags))
				allStrings := len(rawTags) > 0
				for _, item := range rawTags {
					tag, ok := item.(string)
					if !ok {
						allStrings = false
						break
					}
					tags = append(tags, tag)
				}
				if allStrings {
					if _, dup := seen[id]; !dup {
						seen[id] = struct{}{}
						preview, _ := list[5].(string)
						if preview == "" {
							preview, _ = list[8].(string)
						}
						applets = append(applets, galleryApplet{ID: id, Title: title, Tags: tags, Preview: preview})
					}
					return
				}
			}
		}
		for _, child := range list {
			walk(child)
		}
	}
	walk(root)
	return applets
}

// galleryCardsForSeries 按官网 tyi 与轮播首屏逻辑为 series 匹配画廊示例卡片，跳过与内联示例重复的 appletId
func galleryCardsForSeries(series *starterSeries, applets []galleryApplet) []starterCard {
	if series == nil || series.GalleryTag == "" || len(applets) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	inlineExamples := 0
	for _, card := range series.Cards {
		if card.Applet != "" {
			seen[card.Applet] = struct{}{}
			inlineExamples++
		}
	}
	limit := len(applets)
	if series.Carousel {
		limit = max(3-inlineExamples, 0)
	}
	if limit == 0 {
		return nil
	}
	cards := make([]starterCard, 0, min(limit, 4))
	for _, item := range applets {
		if _, dup := seen[item.ID]; dup || !slices.Contains(item.Tags, series.GalleryTag) {
			continue
		}
		seen[item.ID] = struct{}{}
		cards = append(cards, starterCard{Title: item.Title, Applet: item.ID, Preview: item.Preview})
		if len(cards) >= limit {
			break
		}
	}
	return cards
}

// galleryCarouselNextCard 返回轮播系列在首屏 3 张之后的第 4 张画廊示例卡片（官网轮播约 6 秒自动前进一步时加载）
func galleryCarouselNextCard(series *starterSeries, applets []galleryApplet) (starterCard, bool) {
	if series == nil || !series.Carousel || series.GalleryTag == "" || len(applets) == 0 {
		return starterCard{}, false
	}
	seen := map[string]struct{}{}
	inlineExamples := 0
	for _, card := range series.Cards {
		if card.Applet != "" {
			seen[card.Applet] = struct{}{}
			inlineExamples++
		}
	}
	initial := max(3-inlineExamples, 0)
	matched := 0
	for _, item := range applets {
		if _, dup := seen[item.ID]; dup || !slices.Contains(item.Tags, series.GalleryTag) {
			continue
		}
		seen[item.ID] = struct{}{}
		if matched == initial {
			return starterCard{Title: item.Title, Applet: item.ID, Preview: item.Preview}, true
		}
		matched++
	}
	return starterCard{}, false
}

// parseStarterSeries 从 starterModule 提取以 includes 判断模型名单的各系列与入门卡片
// 先列提示词卡片再列 examples 示例卡片；跳过引用模块外示例（无标题）的系列
// 返回的字符串均已克隆，不引用 script 底层内存
func parseStarterSeries(script []byte) ([]starterSeries, error) {
	text := string(script)
	starts := starterSeriesPattern.FindAllStringSubmatchIndex(text, -1)
	var result []starterSeries
	for index, start := range starts {
		end := len(text)
		if index+1 < len(starts) {
			end = starts[index+1][0]
		}
		block := text[start[0]:end]
		series := starterSeries{ID: strings.Clone(text[start[2]:start[3]])}
		match := starterListPattern.FindStringSubmatch(block)
		if match == nil {
			continue
		}
		definition := regexp.MustCompile(`[,;\s]` + regexp.QuoteMeta(match[1]) + `=(\[[^\]]*\])`).FindStringSubmatch(text)
		if definition == nil || json.Unmarshal([]byte(definition[1]), &series.Models) != nil {
			return nil, fmt.Errorf("入门卡片模块缺少系列 %s 的模型名单 %s", series.ID, match[1])
		}
		var arrays []int
		if prompts := starterArrayPattern.FindStringSubmatchIndex(block); prompts != nil && block[prompts[2]:prompts[3]] != "examples" {
			arrays = append(arrays, prompts[3]+1)
		}
		if position := strings.Index(block, "examples:["); position >= 0 {
			open := position + len("examples:")
			arrays = append(arrays, open)
			exSlice := block[open:jsSpan(block, open)]
			if gm := starterGallerySpreadPattern.FindStringSubmatch(exSlice); gm != nil {
				if gm[1] != "" {
					series.GalleryTag = strings.Clone(gm[1])
				} else if gm[2] != "" {
					series.GalleryTag = resolveStarterTagVar(text, gm[2])
				}
			}
		} else if position := strings.Index(block, "examples:"); position >= 0 {
			if gm := starterGalleryDirectPattern.FindStringSubmatch(block[position:]); gm != nil {
				if gm[1] != "" {
					series.GalleryTag = strings.Clone(gm[1])
				} else if gm[2] != "" {
					series.GalleryTag = resolveStarterTagVar(text, gm[2])
				}
			}
		}
		series.Carousel = strings.Contains(block, `:"carousel"`)
		complete := true
		for _, open := range arrays {
			array := block[open:jsSpan(block, open)]
			for _, item := range jsObjects(array) {
				title := starterTitlePattern.FindStringSubmatch(item)
				if title == nil {
					complete = false
					break
				}
				card := starterCard{}
				var err error
				if card.Title, err = strconv.Unquote(title[1]); err != nil {
					return nil, fmt.Errorf("入门卡片模块系列 %s 的卡片标题: %w", series.ID, err)
				}
				if applet := starterAppletPattern.FindStringSubmatch(item); applet != nil {
					if card.Applet, err = strconv.Unquote(applet[1]); err != nil {
						return nil, fmt.Errorf("入门卡片模块系列 %s 的示例应用: %w", series.ID, err)
					}
				}
				if preview := starterPreviewPattern.FindStringSubmatch(item); preview != nil {
					if card.Preview, err = strconv.Unquote(preview[1]); err != nil {
						return nil, fmt.Errorf("入门卡片模块系列 %s 的预览图: %w", series.ID, err)
					}
				}
				series.Cards = append(series.Cards, starterCard{Title: strings.Clone(card.Title), Applet: strings.Clone(card.Applet), Preview: strings.Clone(card.Preview)})
			}
		}
		if complete && len(series.Cards) > 0 {
			result = append(result, series)
		}
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("入门卡片模块缺少模型系列")
	}
	return result, nil
}

// jsSpan 返回 text 中 start 处的括号与之配对的右括号之后的位置，跳过字符串字面量，括号不配对时返回 len(text)
func jsSpan(text string, start int) int {
	depth := 0
	for index := start; index < len(text); index++ {
		switch character := text[index]; character {
		case '"', '\'', '`':
			for index++; index < len(text) && text[index] != character; index++ {
				if text[index] == '\\' {
					index++
				}
			}
		case '[', '{', '(':
			depth++
		case ']', '}', ')':
			depth--
			if depth == 0 {
				return index + 1
			}
		}
	}
	return len(text)
}

// jsObjects 返回 JS 数组字面量中各个顶层对象字面量的文本
func jsObjects(array string) []string {
	var objects []string
	for index := 1; index < len(array); index++ {
		if array[index] == '{' {
			end := jsSpan(array, index)
			objects = append(objects, array[index:end])
			index = end - 1
		}
	}
	return objects
}

// starterModuleURLs 按官网新对话页的按需加载由文档预载的 exm=_b 模块地址推出 starterDependency 与 starterModule 的地址
func starterModuleURLs(document pageDocument) (dependency, module string, err error) {
	for _, resource := range document.resources {
		if resource.kind != pagePreloadScript || !strings.Contains(resource.url, "/exm=_b/") {
			continue
		}
		slash := strings.LastIndex(resource.url, "/")
		if !strings.HasPrefix(resource.url[slash+1:], "m=") {
			continue
		}
		base := resource.url[:slash+1]
		return base + "m=" + starterDependency, strings.Replace(base, "/exm=_b/", "/exm="+starterDependency+",_b/", 1) + "m=" + starterModule, nil
	}
	return "", "", fmt.Errorf("AI Studio 页面缺少 exm=_b 的预载模块")
}

// starterFollowupURL 由 starterModule 地址推出其后按需加载的 starterFollowup 模块地址
func starterFollowupURL(module string) string {
	fromExm := "/exm=" + starterDependency + ",_b/"
	suffix := "/m=" + starterModule
	if !strings.Contains(module, fromExm) || !strings.HasSuffix(module, suffix) {
		return ""
	}
	toExm := "/exm=" + starterModule + "," + starterDependency + ",_b/"
	return strings.Replace(strings.TrimSuffix(module, suffix), fromExm, toExm, 1) + "/m=" + starterFollowup
}

// loadStarters 像官网新对话页一样以脚本请求并发载入 starterDependency 与 starterModule，读出页面模型的入门卡片
func (runtime *goWAARuntime) loadStarters(ctx context.Context, dependency, module string) {
	errs := make([]error, 2)
	var group sync.WaitGroup
	for index, target := range []string{dependency, module} {
		group.Go(func() {
			errs[index] = runtime.fetchCached(ctx, target, subresourceHeaders(target, "*/*", "script", ""))
		})
	}
	group.Wait()
	if err := errors.Join(errs...); err != nil {
		slog.Warn("载入官网入门卡片模块失败", "error", err)
		return
	}
	runtime.elements.starters(runtime.pageCache.starters(module))
}

// pageElements 是一次页面载入的官网界面元素日志（2712），规则见 aistudio/waa/waa.md「与官网会话的差异」
// mu 保护 mu 以下全部可变字段及关联 pageTurn/pageChips
// 锁序：mu -> elementsMu / session.mu / storage.mu / pageCache.mu / bgMu
type pageElements struct {
	send   func(clearcutShape, []byte)
	locale string
	zone   *time.Location
	// context 是上下文中权益之前的字段
	context []any
	model   string

	mu     sync.Mutex
	closed bool
	// origin 是第一条事件的微秒时刻，各事件以它与序号引用
	origin int64
	seq    int
	batch  []encodedEvent
	timer  *time.Timer
	// due 是这一批按第一条事件时刻应发出的时刻，之后时刻的事件进入下一批
	due  time.Time
	tier string
	// contextJSON 是带 contextTier 权益的上下文编码后的 JSON 字符串字面量，同一权益的事件共用
	contextJSON []byte
	contextTier string
	// shellAt 是页面框架元素的曝光时刻，shellDone 表示已曝光
	shellAt   time.Time
	shellDone bool
	// mainAt 是主体元素的曝光时刻，权益与模型目录返回前为零值，mainShown 表示主体已曝光，mainTier 是从主体元素起写入上下文的权益串
	mainAt    time.Time
	mainShown bool
	mainTier  string
	// tracked 是页面框架中跟踪可见性元素的序号与 VE，trackedSeen 表示它们已进入视口
	tracked     [][2]int
	trackedSeen bool
	// series 是页面模型所属的入门卡片系列，cardsAt 非零时入门卡片已到渲染时刻、等待 series
	series            *starterSeries
	cardsAt           time.Time
	cards             bool
	galleryApplets    []galleryApplet
	galleryRequested  bool
	galleryCardsShown bool
	// needGallery 在主体渲染且页面模型所属系列引用画廊示例时触发一次后台 GetAppletGalleryConfig 请求；onMainShown 在主体渲染发出字体请求后回调
	needGallery func()
	onMainShown func()
	// exposed 是各元素最近一次曝光的序号，点击引用它
	exposed map[int]int
	// level 是思考档位下拉框的当前值，页面模型没有思考档位时为 0
	level int64
	// levelChanged 表示上次点击 Run 之后改过思考档位，下一次回答随回答占位再曝光一次下拉框
	levelChanged bool
	// models 是页面 ListModels 中的模型，模型面板按它列出各行
	models []catalogModel
	// recorded 是上一条事件的时刻
	recorded time.Time
	// queued 是以 later 安排、尚未执行的后续事件
	queued []laterAction
	// allSeries 是 starterModule 中全部模型系列，换模型后按新模型取入门卡片
	allSeries []starterSeries
	// tabs 是模型面板各分类页签的曝光序号与 VE
	tabs [][2]int
	// listing 是模型面板当前分类的元素参数，rows 是各模型行最近一次曝光的序号，listed 是当前分类列出的各行，listScroll 是列表的滚动位置
	listing    string
	rows       map[string]int
	listed     []panelRow
	listScroll float64
	// viewport 与 width 是页面视口的高度与宽度（CSS 像素）
	viewport, width float64
	// answers 是本页已完成的回答数
	answers int
	// chips 是上次点击 Run 之后输入框中附件的 CountTokens，还没有时为 nil
	chips   *pageChips
	pending *pageTurn
	// imageFiles 是本页经 Drive 上传的图片附件文件 ID 集合，供渲染回答占位时区分图片与非图片附件
	imageFiles map[string]bool
	// scanned 是 VE 记录器上一次扫描曝光元素的时刻，scanQueued 表示节流窗口结束时还有一次扫描
	scanned    time.Time
	scanQueued bool
	// render 在页面框架、主体与入门卡片渲染时请求其中的图片与字体
	render func(part pageRenderPart, images []string)
}

// pageRenderPart 是页面依次渲染的部分
type pageRenderPart int

const (
	// pageRenderShell 是页面框架
	pageRenderShell pageRenderPart = iota
	// pageRenderMain 是新对话页主体
	pageRenderMain
	// pageRenderCards 是入门卡片
	pageRenderCards
)

// rendered 在页面某部分渲染时请求其中的资源；调用方持有 mu
func (log *pageElements) rendered(part pageRenderPart, images []string) {
	if log.render != nil {
		log.render(part, images)
	}
}

// newPageElements 建立页面载入的界面元素日志：window 为浏览器窗口 ID，experiments 为页面 WIZ 数据的实验 ID
func newPageElements(send func(clearcutShape, []byte), locale string, zone *time.Location, experiments []int64, window string, language string, model string) *pageElements {
	return &pageElements{
		send: send, locale: locale, zone: zone, model: model, exposed: map[int]int{}, rows: map[string]int{}, width: chatColumn + chatSides,
		context: []any{nil, nil, nil, nil, experiments, pageElementsPath, window, nil, language, nil, pageElementsHost, newUUIDv4()},
	}
}

// pageWindowID 返回官网页面存入 sessionStorage 的浏览器窗口 ID
func pageWindowID() string {
	return strings.ToUpper(newUUIDv4())
}

// ref 返回事件引用 [[origin(微秒), 0, 0], seq]；调用方持有 mu
func (log *pageElements) ref(seq int) []any {
	return []any{[]any{log.origin, 0, 0}, seq}
}

// record 以下一个序号记录 body 构造的事件，事件时刻为 at（早于上一条事件时取上一条的时刻），第一条事件开始计时发出这一批；调用方持有 mu
func (log *pageElements) record(at time.Time, body func(seq int) []any) int {
	log.runPending(at)
	log.seq++
	if log.contextJSON == nil || log.contextTier != log.tier {
		context := log.context
		if log.tier != "" {
			context = append(slices.Clone(context), nil, nil, log.tier)
		}
		encodedContext, _ := scriptJSON(context)
		literal, _ := scriptJSON(encodedContext)
		log.contextJSON, log.contextTier = []byte(literal), log.tier
	}
	now := at
	if now.Before(log.recorded) {
		now = log.recorded
	}
	log.recorded = now
	if log.timer != nil && !now.Before(log.due) {
		log.timer.Stop()
		events := log.batch
		log.batch, log.timer = nil, nil
		log.sendGzip(clearcutClient(log.locale, nil, 4), events, time.Now())
	}
	_, offset := now.In(log.zone).Zone()
	head := append(strconv.AppendInt([]byte{'['}, now.UnixMilli(), 10), ",null,null,null,null,null,null,"...)
	tail := strconv.AppendInt([]byte(",null,null,null,null,null,null,"), int64(-offset), 10)
	tail = strconv.AppendInt(append(tail, ",null,null,null,null,null,"...), int64(log.seq), 10)
	encodedBody, _ := scriptJSON(body(log.seq))
	encodedLiteral, _ := scriptJSON(encodedBody)
	tail = append(append(append(tail, ",null,null,"...), encodedLiteral...), ']')
	log.batch = append(log.batch, encodedEvent{head: head, context: log.contextJSON, tail: tail})
	if log.timer == nil {
		log.due = now.Add(pageElementsDelay)
		log.timer = time.AfterFunc(max(time.Until(log.due), pageElementsBurst), log.flush)
	}
	return log.seq
}

// flush 发出积攒的一批事件：持锁取出这一批并记下发出时刻，编码与压缩在锁外进行
func (log *pageElements) flush() {
	log.mu.Lock()
	if log.closed {
		log.mu.Unlock()
		return
	}
	events, now := log.batch, time.Now()
	log.batch, log.timer = nil, nil
	log.mu.Unlock()
	log.sendGzip(clearcutClient(log.locale, nil, 4), events, now)
}

// sendGzip 以官网页面 CompressionStream 压缩的 gzip 正文发出 events，客户端信息为 client，now 为发出时刻
func (log *pageElements) sendGzip(client []any, events []encodedEvent, now time.Time) {
	body := elementsPayloads.Get().(*bytes.Buffer)
	body.Reset()
	writeElementsPayload(body, client, events, now)
	compressed := mozjs.Gzip(body.Bytes())
	elementsPayloads.Put(body)
	log.send(clearcutGzip, compressed)
}

// elementsPayloads 是压缩界面元素日志批次前复用的正文缓冲区
var elementsPayloads = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// writeElementsPayload 把客户端信息为 client、发出时刻为 now 的一批事件按官网上报正文写入 writer
func writeElementsPayload(writer io.Writer, client []any, events []encodedEvent, now time.Time) {
	head, _ := scriptJSON([]any{client, pageElementsSource})
	_, _ = writer.Write([]byte(head[:len(head)-1] + ",["))
	for index, event := range events {
		if index > 0 {
			_, _ = writer.Write([]byte{','})
		}
		_, _ = writer.Write(event.head)
		_, _ = writer.Write(event.context)
		_, _ = writer.Write(event.tail)
	}
	_, _ = writer.Write([]byte("]," + strconv.FormatInt(now.UnixMilli(), 10) + "]"))
}

// encodedEvent 是一条已编码为 JSON 的界面元素事件：载荷之前的字段、上下文载荷与载荷之后的字段
type encodedEvent struct {
	head, context, tail []byte
}

// pageEvent 记录页面事件；调用方持有 mu
func (log *pageElements) pageEvent(ve int, at time.Time, page any) int {
	return log.record(at, func(seq int) []any {
		element := append([]any{ve, nil, 1}, make([]any, 11)...)
		element = append(element, []any{veData{at: at.UnixMilli(), page: page}})
		return []any{log.ref(seq), nil, nil, element, nil, nil, nil, nil, []any{}}
	})
}

// shown 记录元素曝光并记下序号，tracked 表示跟踪可见性；调用方持有 mu
func (log *pageElements) shown(ve int, at time.Time, detail any, tracked bool) int {
	seq := log.record(at, func(seq int) []any {
		element := []any{ve, veData{shown: at.UnixMilli(), detail: detail}}
		if tracked {
			element = []any{ve, nil, nil, nil, nil, 1, veData{shown: at.UnixMilli(), detail: detail}}
		}
		return []any{log.ref(seq), []any{element}, nil, nil, nil, nil, nil, nil, []any{log.ref(seq)}}
	})
	log.exposed[ve] = seq
	log.settleScan(at)
	if !log.scanQueued && !at.Before(log.scanned.Add(veThrottle)) {
		log.scanned = at
	}
	return seq
}

// veThrottle 是官网 VE 记录器扫描曝光元素的节流间隔：页面内容变化（对话区滚动、载入）后立即扫描，此后这段时间内的变化合并到窗口结束时再扫描一次
const veThrottle = 500 * time.Millisecond

// scan 返回 at 时刻页面内容变化后 VE 记录器扫描的时刻：节流窗口外即为 at，窗口内为窗口结束时；调用方持有 mu
func (log *pageElements) scan(at time.Time) time.Time {
	log.settleScan(at)
	if end := log.scanned.Add(veThrottle); at.Before(end) {
		log.scanQueued = true
		return end
	}
	log.scanned = at
	return at
}

// settleScan 把 at 之前已到窗口结束时刻的扫描记为上一次扫描；调用方持有 mu
func (log *pageElements) settleScan(at time.Time) {
	if end := log.scanned.Add(veThrottle); log.scanQueued && !at.Before(end) {
		log.scanned, log.scanQueued = end, false
	}
}

// scanFrame 返回扫描时刻 scan 之后在其后的动画帧中完成扫描、曝光新元素的时刻（15–44 ms 后），同一次扫描的元素时刻相同
func scanFrame(scan time.Time) time.Time {
	return scan.Add(time.Duration(15+scan.UnixMilli()%30) * time.Millisecond)
}

// visible 记录跟踪元素进入视口；调用方持有 mu
func (log *pageElements) visible(target int, ve int, at time.Time) int {
	return log.record(at, func(seq int) []any {
		state := []any{[]any{[]any{[]any{nil, []any{0, ve}, log.ref(target)}, 1, nil, at.UnixMilli() * 1000}}}
		return []any{log.ref(seq), nil, log.ref(target), nil, nil, nil, state, nil, []any{log.ref(target)}}
	})
}

// clicked 记录对 target 处元素的点击；调用方持有 mu
func (log *pageElements) clicked(target int, ve int, detail any, at time.Time) int {
	return log.record(at, func(seq int) []any {
		element := []any{ve}
		if detail != nil {
			element = append(element, detail)
		}
		action := append([]any{ve, 0, 3}, make([]any, 10)...)
		action = append(action, []any{element}, []any{veData{at: at.UnixMilli()}})
		return []any{log.ref(seq), nil, log.ref(target), action, nil, nil, nil, nil, []any{log.ref(target)}}
	})
}

// laterAction 是以 later 安排在 at 时刻执行的后续事件
type laterAction struct {
	at     time.Time
	action func()
}

// later 安排在 at 时刻持有 mu 执行 action，at 之后时刻的事件记录前先执行它，日志关闭后不再执行；调用方持有 mu
func (log *pageElements) later(at time.Time, action func()) {
	log.queued = append(log.queued, laterAction{at, action})
	time.AfterFunc(time.Until(at), func() {
		log.mu.Lock()
		defer log.mu.Unlock()
		if !log.closed {
			log.runPending(at)
		}
	})
}

// runPending 按时刻先后执行 at 及之前以 later 安排的后续事件；调用方持有 mu
func (log *pageElements) runPending(at time.Time) {
	for {
		index := -1
		for current, item := range log.queued {
			if !item.at.After(at) && (index < 0 || item.at.Before(log.queued[index].at)) {
				index = current
			}
		}
		if index < 0 {
			return
		}
		item := log.queued[index]
		log.queued = slices.Delete(log.queued, index, index+1)
		item.action()
	}
}

// after 在 at 时刻持有 mu 执行 action，日志关闭后不再执行
func (log *pageElements) after(at time.Time, action func()) {
	time.AfterFunc(time.Until(at), func() {
		log.mu.Lock()
		defer log.mu.Unlock()
		if !log.closed {
			action()
		}
	})
}

// modelDetail 返回带模型名的元素参数
func modelDetail(model string) []any {
	return []any{nil, []any{model}}
}

// load 按官网页面应用启动的顺序安排页面载入事件与页面框架元素的曝光：interactive 为导航计时的 domInteractive 时刻
func (log *pageElements) load(interactive time.Time) {
	loaded := interactive.Add(time.Duration(60+rand.IntN(140)) * time.Millisecond)
	log.mu.Lock()
	log.shellAt = loaded.Add(time.Duration(60+rand.IntN(220)) * time.Millisecond)
	log.mu.Unlock()
	log.after(loaded, func() {
		log.origin = loaded.UnixMicro()
		log.pageEvent(veLoaded, loaded, []any{nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{3, 2}})
		log.after(log.shellAt, log.showShell)
	})
}

// showShell 曝光页面框架元素，主体元素的渲染时刻已定时随后安排主体元素；调用方持有 mu
func (log *pageElements) showShell() {
	if log.shellDone {
		return
	}
	for _, ve := range pageTrackedElements {
		log.tracked = append(log.tracked, [2]int{log.shown(ve, log.shellAt, nil, true), ve})
	}
	for _, ve := range pageShellElements {
		log.shown(ve, log.shellAt, nil, false)
	}
	log.shellDone = true
	log.rendered(pageRenderShell, nil)
	seen := log.shellAt.Add(time.Duration(405+rand.IntN(10)) * time.Millisecond)
	log.later(seen, func() { log.showTracked(seen) })
	if !log.mainAt.IsZero() && !log.mainShown {
		log.after(log.mainAt, log.showMain)
	}
}

// showTracked 记录页面框架跟踪元素在 at 进入视口，每页仅执行一次；调用方持有 mu
// 框架曝光约 405–414 ms 后触发，主体先渲染时在其后 4–6 ms 提前触发
func (log *pageElements) showTracked(at time.Time) {
	if log.trackedSeen {
		return
	}
	log.trackedSeen = true
	for _, item := range log.tracked {
		log.visible(item[0], item[1], at)
	}
}

// setInitialModel 在页面载入取得 ListModels 并按官网顺序确定实际页面模型后更新模型名，必须在 catalog 之前调用
func (log *pageElements) setInitialModel(model string) {
	if model == "" {
		return
	}
	log.mu.Lock()
	log.model = model
	if len(log.allSeries) > 0 {
		log.series = modelSeries(log.allSeries, log.model)
	}
	log.mu.Unlock()
}

// catalog 在权益与模型目录返回（at）后定下新对话页主体渲染时刻（at 后 30–104 ms，不早于 shellAt）
// tier 为官网权益串（免费账户为空），models 为页面 ListModels 解析结果，思考档位取当前页面模型默认值
func (log *pageElements) catalog(at time.Time, tier string, models []catalogModel) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if index := slices.IndexFunc(models, func(model catalogModel) bool { return model.name == log.model }); index >= 0 {
		log.level = models[index].level
	}
	log.models = models
	log.mainTier = tier
	log.mainAt = at.Add(time.Duration(30+rand.IntN(75)) * time.Millisecond)
	if log.mainAt.Before(log.shellAt) {
		log.mainAt = log.shellAt
	}
	if log.shellDone && !log.mainShown {
		log.after(log.mainAt, log.showMain)
	}
}

// showMain 曝光新对话页主体元素并触发画廊请求；调用方持有 mu
// 免费账户先曝光升级卡片；页面模型需付费时曝光付费提示，无入门系列时曝光分类卡片
// 入门卡片已载入时有一半机会随首个元素同时曝光，随后安排跟踪元素可见与其余入门卡片
func (log *pageElements) showMain() {
	if log.mainShown {
		return
	}
	log.mainShown = true
	main := log.mainAt
	log.tier = log.mainTier
	if log.tier == "" {
		log.shown(veUpgrade, main, nil, false)
	}
	log.shown(pageMainFirst, main, nil, false)
	log.rendered(pageRenderMain, nil)
	if log.onMainShown != nil {
		log.onMainShown()
	}
	if log.series != nil && log.series.GalleryTag != "" {
		log.ensureGalleryLocked()
	}
	paid := log.paidNotice()
	switch {
	case paid:
		log.shown(vePaidNotice, main, nil, false)
		log.cards = true
		if log.series != nil && log.series.GalleryTag != "" && len(log.galleryApplets) > 0 {
			log.showGalleryCards(main)
		}
	case log.series != nil && rand.IntN(2) == 0:
		log.showCards(main)
	case len(log.allSeries) > 0 && log.series == nil:
		log.showCategories(main)
		log.cards = true
	}
	log.showMainElements(main)
	visible := main.Add(time.Duration(4+rand.IntN(3)) * time.Millisecond)
	log.after(visible, func() {
		log.showTracked(visible)
		if log.cards {
			return
		}
		cards := main.Add(time.Duration(260+rand.IntN(750)) * time.Millisecond)
		log.after(cards, func() {
			log.cardsAt = cards
			if log.paidNotice() {
				log.shown(vePaidNotice, cards, nil, false)
				log.cards = true
				return
			}
			if log.series != nil {
				log.showCards(cards)
			} else if len(log.allSeries) > 0 {
				log.showCategories(cards)
				log.cards = true
			}
		})
	})
}

// showMainElements 在 at 曝光新对话页输入区与运行设置面板的元素，运行设置面板中在视口之外的元素跟踪可见性；调用方持有 mu
func (log *pageElements) showMainElements(at time.Time) {
	for _, ve := range pageMainElements {
		var detail any
		switch ve {
		case veRun:
			detail = modelDetail(log.model)
		case veSystem:
			detail = systemDetail
		case veLevel:
			if log.level == 0 {
				continue
			}
			detail = levelDetail(log.level)
		}
		log.shown(ve, at, detail, !log.settingsInView(ve))
	}
}

// newChat 记录点 New chat 并确认后页面在 at 切换到新对话页，之后的回答重新按首次回答计数
// 同一时刻曝光主体元素（无入门系列或需付费时曝光零态），有可用入门系列时在 400–449 ms 后曝光入门卡片
func (log *pageElements) newChat(at time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if !log.closed {
		log.later(at, func() { log.showNewChat(at) })
	}
}

// showNewChat 在 at 曝光新对话页，见 newChat；调用方持有 mu
func (log *pageElements) showNewChat(at time.Time) {
	log.answers = 0
	log.cards = false
	log.galleryCardsShown = false
	log.shown(pageMainFirst, at, nil, false)
	if log.series == nil || log.paidNotice() {
		log.showZeroState(at)
	}
	log.showMainElements(at)
	if log.series != nil && !log.paidNotice() {
		cards := at.Add(time.Duration(400+rand.IntN(50)) * time.Millisecond)
		log.later(cards, func() { log.showCards(cards) })
	}
}

// vePaidNotice 是免费账户的页面模型需要付费时新对话页在入门卡片处显示的付费提示
const vePaidNotice = 296304

// paidNotice 判断新对话页显示付费提示：免费账户的页面模型在 ListModels 中标为需要付费；调用方持有 mu
func (log *pageElements) paidNotice() bool {
	return log.paidNoticeFor(log.tier)
}

func (log *pageElements) paidNoticeFor(tier string) bool {
	if tier != "" {
		return false
	}
	index := slices.IndexFunc(log.models, func(item catalogModel) bool { return item.name == log.model })
	return index >= 0 && log.models[index].paid
}

// ensureGalleryLocked 在需要画廊示例且尚未发出 GetAppletGalleryConfig 时触发后台请求；调用方持有 mu
func (log *pageElements) ensureGalleryLocked() {
	if log.galleryRequested || log.closed || log.needGallery == nil {
		return
	}
	log.galleryRequested = true
	go log.needGallery()
}

// gallery 在 GetAppletGalleryConfig 返回后记下画廊示例，当前页面正在显示引用画廊的系列时随即曝光对应示例卡片并加载预览图
func (log *pageElements) gallery(applets []galleryApplet) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.galleryApplets = applets
	if !log.closed && log.cards && !log.galleryCardsShown && log.series != nil && log.series.GalleryTag != "" {
		log.showGalleryCards(time.Now())
	}
}

// showGalleryCards 曝光当前系列从画廊匹配的示例应用卡片并请求预览图；调用方持有 mu
func (log *pageElements) showGalleryCards(at time.Time) {
	if log.galleryCardsShown {
		return
	}
	cards := galleryCardsForSeries(log.series, log.galleryApplets)
	if len(cards) == 0 {
		return
	}
	log.galleryCardsShown = true
	var previews []string
	for _, card := range cards {
		if card.Preview != "" {
			previews = append(previews, card.Preview)
		}
	}
	if len(previews) > 0 {
		log.rendered(pageRenderCards, previews)
	}
	for _, card := range cards {
		var applet any
		if card.Applet != "" {
			applet = []any{card.Applet}
		}
		log.shown(veCard, at, []any{nil, []any{log.model}, applet, nil, log.series.ID + ":" + card.Title}, false)
	}
	if log.series.Carousel {
		if nextCard, ok := galleryCarouselNextCard(log.series, log.galleryApplets); ok {
			series := log.series
			slideAt := at.Add(time.Duration(6000+rand.IntN(200)) * time.Millisecond)
			log.after(slideAt, func() {
				if log.closed || log.answers > 0 || log.pending != nil || log.series != series {
					return
				}
				if nextCard.Preview != "" {
					log.rendered(pageRenderCards, []string{nextCard.Preview})
				}
				var applet any
				if nextCard.Applet != "" {
					applet = []any{nextCard.Applet}
				}
				log.shown(veCard, slideAt, []any{nil, []any{log.model}, applet, nil, series.ID + ":" + nextCard.Title}, false)
			})
		}
	}
}

// showZeroState 在 at 曝光页面模型没有入门卡片时新对话页的内容：付费提示或各分类卡片；调用方持有 mu
func (log *pageElements) showZeroState(at time.Time) {
	if log.paidNotice() {
		log.shown(vePaidNotice, at, nil, false)
		return
	}
	log.showCategories(at)
}

// starters 设置 starterModule 的模型系列，主体已渲染且尚未触发画廊时补发画廊请求，入门卡片已到渲染时刻时随即曝光
func (log *pageElements) starters(series []starterSeries) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.allSeries = series
	log.series = modelSeries(series, log.model)
	if log.mainShown && log.series != nil && log.series.GalleryTag != "" {
		log.ensureGalleryLocked()
	}
	if !log.closed && !log.cards && !log.cardsAt.IsZero() && !log.paidNotice() {
		if log.series != nil {
			log.showCards(time.Now())
		} else {
			log.showCategories(time.Now())
			log.cards = true
		}
	}
}

// modelSeries 返回以 includes 判断模型名单包含 model 的第一个系列，没有时为 nil
func modelSeries(series []starterSeries, model string) *starterSeries {
	for index := range series {
		if slices.Contains(series[index].Models, model) {
			return &series[index]
		}
	}
	return nil
}

// showCards 曝光页面模型所属系列的入门卡片，每页一次；调用方持有 mu
func (log *pageElements) showCards(at time.Time) {
	if log.cards {
		return
	}
	log.cards = true
	var previews []string
	for _, card := range log.series.Cards {
		if card.Preview != "" {
			previews = append(previews, card.Preview)
		}
	}
	if len(previews) > 0 {
		log.rendered(pageRenderCards, previews)
	}
	for _, card := range log.series.Cards {
		var applet any
		if card.Applet != "" {
			applet = []any{card.Applet}
		}
		log.shown(veCard, at, []any{nil, []any{log.model}, applet, nil, log.series.ID + ":" + card.Title}, false)
	}
	if log.series.GalleryTag != "" {
		if len(log.galleryApplets) > 0 {
			log.showGalleryCards(at)
		} else {
			log.ensureGalleryLocked()
		}
	}
}

// press 在 at 时刻记录一次点击 Run（rerun 时为 Rerun），随后发出的 GenerateContent 由 turn 取走
func (log *pageElements) press(at time.Time, rerun bool) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.runPending(at)
	if rerun {
		log.clicked(log.exposed[veRerun], veRerun, nil, at)
	} else {
		log.clicked(log.exposed[veRun], veRun, veData{detail: modelDetail(log.model)}, at)
	}
	log.pending = &pageTurn{log: log, rerun: rerun, pressed: at}
}

// submit 记录在函数调用块中提交函数结果：提交按钮没有点击事件，随后的回答按提交函数结果的回答记录
func (log *pageElements) submit() {
	log.mu.Lock()
	defer log.mu.Unlock()
	if !log.closed {
		log.pending = &pageTurn{log: log, result: true, pressed: time.Now()}
	}
}

// pageTurn 是一次点击后页面发出的 GenerateContent 在界面上的回答，全部可变字段由 log.mu 保护
type pageTurn struct {
	log   *pageElements
	rerun bool
	// pressed 是点击 Run、Rerun 或提交函数结果的时刻
	pressed time.Time
	model   string
	// turns 是回答后对话中的模型轮次数
	turns int
	// first 表示这是本页第一次回答
	first bool
	// counting 表示回答伴随一次 CountTokens，counted 为它完成的时刻，prompted 为它统计的输入框 token 数
	counting bool
	counted  time.Time
	prompted int
	// chips 是这一轮输入框中附件的 CountTokens，没有附件时为 nil
	chips  *pageChips
	closed time.Time
	// answeredScheduled 标记本轮已安排回答结束事件，防止重复调度
	answeredScheduled bool
	// attachments 是最后一个 user 轮次的附件数，每个附件在对话中是单独一段；imageAttachments 是其中的图片附件数
	attachments      int
	imageAttachments int
	// thoughts 表示回答中出现了思考 Part
	thoughts bool
	// stopped 表示 Rerun 换成 Stop 的按钮已安排曝光，回答结束时 Run 按钮随之重新曝光
	stopped bool
	// result 表示这是提交函数结果后的回答，call 表示回答中出现了函数调用 Part
	result, call bool
	// block 是函数调用块的输入区等待曝光的扫描时刻，与回答结束组同一次扫描时按页面顺序排在模型轮次按钮之后
	block time.Time
	// tracked 是 Rerun 中跟踪可见性的正文段等待曝光的扫描时刻
	tracked time.Time
	// height 是点击 Run 后对话各轮与回答占位不含回答正文的估算高度（CSS 像素），answer 是已到达正文，scrolled 标记已曝光滚动条
	height   float64
	answer   string
	scrolled bool
	// input、output 与 total 是响应最后一帧 usage 中的输入、可见输出与总 token 数
	input, output, total int
}

// turn 取走等待中的点击并按 GenerateContent 正文建立回答，没有点击时返回 nil；counting 表示请求伴随 CountTokens
func (log *pageElements) turn(body []byte, counting bool) *pageTurn {
	return log.turnMeta(body, nil, counting)
}

// turnMeta 取走等待中的点击建立回答，meta 非空时直接复用预解析结果，否则解析 body
func (log *pageElements) turnMeta(body []byte, meta *GenerateBodyMeta, counting bool) *pageTurn {
	log.mu.Lock()
	defer log.mu.Unlock()
	turn := log.pending
	log.pending = nil
	if turn == nil {
		return nil
	}
	turn.model = log.model
	turn.turns = 1
	turn.height = chatTurn
	if meta != nil {
		if meta.Model != "" {
			turn.model = meta.Model
		}
		for _, item := range meta.Turns {
			if item.isModel {
				turn.turns++
				turn.height += chatThoughts
			}
			turn.height += chatTurn + float64(log.chatLines(item.text))*chatLine
		}
		turn.attachments = meta.LastUserAttachments
		imgCount := meta.LastUserInlineImgs
		if len(log.imageFiles) > 0 {
			for _, fileID := range meta.LastUserFileIDs {
				if log.imageFiles[fileID] {
					imgCount++
				}
			}
		}
		turn.imageAttachments = imgCount
	} else {
		var contents []json.RawMessage
		if fields, ok := wireArray(body); ok && len(fields) > 1 {
			_ = json.Unmarshal(fields[0], &turn.model)
			contents, _ = wireArray(fields[1])
		}
		for _, raw := range contents {
			content, _ := wireArray(raw)
			var role string
			if len(content) > 1 && json.Unmarshal(content[1], &role) == nil && role == "model" {
				turn.turns++
				turn.height += chatThoughts
			}
			turn.height += chatTurn + float64(log.chatLines(wireText(content)))*chatLine
		}
		turn.attachments = camoufoxnative.GenerateAttachments(body)
		turn.imageAttachments = log.countLastUserImageAttachments(contents)
	}
	turn.scrolled = !turn.rerun && !turn.result && turn.height > log.viewport-chatChrome
	turn.first = log.answers == 0
	turn.chips, log.chips = log.chips, nil
	if turn.chips != nil {
		turn.chips.turn = turn
	}
	turn.counting = counting
	return turn
}

// recordImageFile 记录经 Drive 上传的图片附件文件 ID，供随后这一轮对话渲染图片附件块 VE
func (log *pageElements) recordImageFile(id string) {
	log.mu.Lock()
	if log.imageFiles == nil {
		log.imageFiles = map[string]bool{}
	}
	log.imageFiles[id] = true
	log.mu.Unlock()
}

// countLastUserImageAttachments 统计最后一个 user 轮次中图片附件数（内联 image/* 或已登记的 Drive 图片文件）；调用方持有 mu
func (log *pageElements) countLastUserImageAttachments(contents []json.RawMessage) int {
	if len(contents) == 0 {
		return 0
	}
	last, ok := wireArray(contents[len(contents)-1])
	if !ok || len(last) == 0 {
		return 0
	}
	var role string
	if len(last) > 1 && json.Unmarshal(last[1], &role) == nil && role != "" && role != "user" {
		return 0
	}
	parts, ok := wireArray(last[0])
	if !ok {
		return 0
	}
	count := 0
	for _, rawPart := range parts {
		part, ok := wireArray(rawPart)
		if !ok {
			continue
		}
		if len(part) > 2 {
			if inline, ok := wireArray(part[2]); ok && len(inline) > 0 {
				var mime string
				if json.Unmarshal(inline[0], &mime) == nil && strings.HasPrefix(strings.ToLower(mime), "image/") {
					count++
					continue
				}
			}
		}
		if len(part) > 5 && len(log.imageFiles) > 0 {
			if ref, ok := wireArray(part[5]); ok && len(ref) > 0 {
				var fileID string
				if json.Unmarshal(ref[0], &fileID) == nil && log.imageFiles[fileID] {
					count++
				}
			}
		}
	}
	return count
}

// showImageAttachments 按官网顺序曝光每个图片附件块（253131/253133 跟踪可见性，253132 不跟踪）
// 调用方持有 mu
func (turn *pageTurn) showImageAttachments(shown time.Time) {
	for range turn.imageAttachments {
		turn.log.shown(veImageBlock, shown, nil, true)
		turn.log.shown(veImageOverlay, shown, nil, true)
		turn.log.shown(veImageAction, shown, nil, false)
	}
}

// changed 安排页面内容在 at 时刻变化并按 VE 节流扫描；调用方持有 mu
// show 在扫描完成时刻曝光新渲染元素，为 nil 时仅推进节流窗口
func (log *pageElements) changed(at time.Time, show func(shown time.Time)) {
	log.later(at, func() {
		scan := log.scan(at)
		if show == nil {
			return
		}
		shown := scanFrame(scan)
		log.later(shown, func() { show(shown) })
	})
}

// started 在点击 Run、Rerun 或提交函数结果后安排页面渲染对话轮次与回答占位的曝光
func (turn *pageTurn) started() {
	if turn.rerun {
		return
	}
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	render := turn.pressed.Add(time.Duration(80+rand.IntN(70)) * time.Millisecond)
	var placeholder time.Time
	together := false
	log.changed(render, func(shown time.Time) {
		together = placeholder.Equal(shown)
		if turn.first {
			log.shown(313896, shown, nil, false)
		}
		chunks := 2 + turn.attachments
		if turn.result {
			chunks = 1
		}
		for range chunks {
			log.shown(veChunkOptions, shown, nil, false)
		}
		if together {
			turn.showImageAttachments(shown)
			log.shown(243616, shown, nil, true)
		}
		if turn.scrolled {
			log.shown(veScrollbar, shown, nil, false)
		}
		log.shown(250044, shown, modelDetail(turn.model), false)
		if log.levelChanged {
			log.shown(veLevel, shown, levelDetail(log.level), false)
			log.levelChanged = false
		}
	})
	tracked := render.Add(25 * time.Millisecond)
	log.later(tracked, func() {
		placeholder = scanFrame(log.scan(tracked))
		log.later(placeholder, func() {
			if !together {
				turn.showImageAttachments(placeholder)
				log.shown(243616, placeholder, nil, true)
			}
		})
	})
}

// thought 在回答的第一个思考 Part 到达（at）时渲染思考面板，带附件的对话约 1 s 后长出对话区滚动条
func (turn *pageTurn) thought(at time.Time) {
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	turn.thoughts = true
	turn.change(at, func(shown time.Time) {
		log.shown(veThoughts, shown, append(make([]any, 20), []any{2, nil, 0, 0}), false)
	})
	if turn.attachments > 0 && !turn.rerun && !turn.scrolled {
		turn.scrolled = true
		scrollbar := at.Add(time.Duration(980+rand.IntN(30)) * time.Millisecond)
		log.changed(scrollbar, func(shown time.Time) { log.shown(veScrollbar, shown, nil, false) })
	}
}

// answerText 在 Rerun 思考后首个回答正文 Part 到达（at）时渲染正文段并曝光更多选项按钮
// 跟踪可见性的正文段（243616）在节流窗口结束时曝光，与回答结束同次扫描时排在输入区之后
func (turn *pageTurn) answerText(at time.Time) {
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	turn.change(at, func(shown time.Time) { log.shown(veChunkOptions, shown, nil, false) })
	text := at.Add(10 * time.Millisecond)
	log.later(text, func() {
		shown := scanFrame(log.scan(text))
		turn.tracked = shown
		log.later(shown, func() {
			log.later(shown, func() {
				if turn.tracked.Equal(shown) {
					turn.tracked = time.Time{}
					log.shown(243616, shown, nil, true)
				}
			})
		})
	})
}

// functionCall 在回答的第一个函数调用 Part 到达（at）时渲染函数调用块，在其后的扫描中曝光其中的函数响应输入区
func (turn *pageTurn) functionCall(at time.Time) {
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	turn.call = true
	turn.change(at, func(shown time.Time) {
		turn.block = shown
		log.later(shown, func() {
			if turn.block.Equal(shown) {
				turn.block = time.Time{}
				turn.showBlock(shown)
			}
		})
	})
}

// showBlock 曝光函数调用块的输入区；调用方持有 mu
func (turn *pageTurn) showBlock(shown time.Time) {
	for _, ve := range pageFunctionCallBlock {
		turn.log.shown(ve, shown, nil, false)
	}
}

// grew 记录点击 Run 的回答在 at 到达增量正文 text，首次估算超出视口时在扫描中曝光两个滚动条（273488）
// 回答占位时已超出视口、Rerun 或提交函数结果不再触发，排版参数见 aistudio/waa/waa.md「与官网会话的差异」
func (turn *pageTurn) grew(at time.Time, text string) {
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	if turn.rerun || turn.result || turn.scrolled {
		return
	}
	turn.answer += text
	height := turn.height + float64(log.chatLines(turn.answer))*chatLine
	if turn.thoughts {
		height += chatThoughts
	}
	if height <= log.viewport-chatChrome {
		return
	}
	turn.scrolled = true
	turn.change(at, func(shown time.Time) {
		log.shown(veScrollbar, shown, nil, false)
		log.shown(veScrollbar, shown, nil, false)
	})
}

// 官网对话区的排版，单位为 CSS 像素
// chatLine 是正文行高，chatTurn 是一轮正文之外的高度，chatThoughts 是模型轮次收起的思考面板
// chatChrome 是视口中顶栏与输入框占去的高度，chatColumn 与 chatMinColumn 是对话列的最大与最小宽度
// chatSides 是视口宽度中导航栏与运行设置面板，chatPadding 是一轮正文两侧的内边距，chatFont 是正文字号
const (
	chatLine      = 20
	chatTurn      = 30
	chatThoughts  = 40
	chatChrome    = 182
	chatColumn    = 1000
	chatMinColumn = 220
	chatSides     = 600
	chatPadding   = 48
	chatFont      = 14
)

// chatLines 返回 text 在对话区按正文字号与行宽折行的行数，每个换行另起一行；CJK 字符按全角宽度计
func (log *pageElements) chatLines(text string) int {
	if text == "" {
		return 0
	}
	column := max(chatMinColumn, min(chatColumn, log.width-chatSides)-chatPadding)
	lines := 0
	for line := range strings.SplitSeq(text, "\n") {
		width := 0.0
		for _, char := range line {
			if char >= 0x2E80 {
				width += chatFont
			} else {
				width += interWidth(string(char)) * chatFont / 12
			}
		}
		lines += max(1, int(math.Ceil(width/column)))
	}
	return lines
}

// wireText 返回 GenerateContent 正文单个对话轮次的非思考正文（0-based part[1] 文本，跳过 part[12]==1 思考）
func wireText(content []json.RawMessage) string {
	if len(content) == 0 {
		return ""
	}
	parts, _ := wireArray(content[0])
	var text strings.Builder
	for _, raw := range parts {
		part, _ := wireArray(raw)
		var value string
		if len(part) < 2 || json.Unmarshal(part[1], &value) != nil || len(part) > 12 && string(part[12]) == "1" {
			continue
		}
		text.WriteString(value)
	}
	return text.String()
}

// streamed 记录回答在 at 时刻又到达一段正文，对话区随之滚动
func (turn *pageTurn) streamed(at time.Time) {
	turn.log.mu.Lock()
	turn.change(at, nil)
	turn.log.mu.Unlock()
}

// change 安排回答中的页面内容在 at 时刻变化，Rerun 换成 Stop 的按钮在点击后的第一次扫描中随其余元素之后曝光；调用方持有 mu
func (turn *pageTurn) change(at time.Time, show func(shown time.Time)) {
	if !turn.rerun || turn.stopped {
		turn.log.changed(at, show)
		return
	}
	turn.stopped = true
	turn.log.changed(at, func(shown time.Time) {
		if show != nil {
			show(shown)
		}
		turn.log.shown(250044, shown, modelDetail(turn.model), false)
	})
}

// done 在响应正文于 at 关闭后安排渲染各模型轮次的按钮与输入区并曝光，点击 Run 的回答再记录回答结束
func (turn *pageTurn) done(at time.Time) {
	log := turn.log
	log.mu.Lock()
	log.changed(at.Add(time.Duration(50+rand.IntN(10))*time.Millisecond), func(shown time.Time) {
		log.answers++
		if turn.call || turn.result {
			elements := pageFunctionCallElements
			if turn.result {
				elements = pageFunctionResultElements
			}
			block := turn.block.Equal(shown)
			turn.block = time.Time{}
			for _, ve := range elements {
				log.shown(ve, shown, nil, false)
			}
			if block {
				turn.showBlock(shown)
			}
			log.shown(veRun, shown, modelDetail(turn.model), false)
			return
		}
		text := turn.thoughts && (!turn.rerun || turn.tracked.Equal(shown))
		if text {
			turn.tracked = time.Time{}
		}
		for group := 1; group < turn.turns; group++ {
			for _, ve := range pageTurnElements {
				log.shown(ve, shown, nil, false)
			}
		}
		if turn.thoughts {
			elements := pageThoughtTurnElements
			if turn.rerun {
				elements = elements[:len(elements)-1]
			}
			for _, ve := range elements {
				log.shown(ve, shown, nil, false)
			}
		} else {
			for _, ve := range pageTurnElements {
				if ve != veTurnLate {
					log.shown(ve, shown, nil, false)
				}
			}
		}
		for _, ve := range pageRunElements {
			log.shown(ve, shown, nil, false)
		}
		if text {
			log.shown(243616, shown, nil, true)
		}
		if !turn.rerun || turn.stopped {
			log.shown(veRun, shown, modelDetail(turn.model), false)
		}
		log.changed(shown.Add(10*time.Millisecond), func(late time.Time) { log.shown(veTurnLate, late, nil, false) })
	})
	if turn.rerun || turn.result {
		log.mu.Unlock()
		return
	}
	turn.closed = at
	turn.scheduleAnswered()
	log.mu.Unlock()
}

// count 记录伴随的 CountTokens 在 at 时刻完成、统计出 tokens 个 token，正文已关闭且附件的 CountTokens 都已返回时随即安排回答结束
func (turn *pageTurn) count(at time.Time, tokens int) {
	log := turn.log
	log.mu.Lock()
	turn.counted = at
	turn.prompted = tokens
	turn.scheduleAnswered()
	log.mu.Unlock()
}

// ready 判断回答结束所需的统计都已到齐：正文已关闭，伴随的 CountTokens 与输入框中附件的 CountTokens 都已返回；调用方持有 mu
func (turn *pageTurn) ready() bool {
	return !turn.closed.IsZero() && (!turn.counting || !turn.counted.IsZero()) && (turn.chips == nil || turn.chips.pending == 0)
}

// usage 记下响应最后一帧 usage 中的输入、可见输出与总 token 数
func (turn *pageTurn) usage(input, output, total int) {
	turn.log.mu.Lock()
	turn.input, turn.output, turn.total = input, output, total
	turn.log.mu.Unlock()
}

// pageChips 记录点击 Run 前输入框附件的 CountTokens 状态，由所属 pageElements.mu 保护
// pending 为未返回数，tokens 为已统计 token 总和，counted 为最近返回时刻，turn 指向关联回答
type pageChips struct {
	pending int
	tokens  int
	counted time.Time
	turn    *pageTurn
}

// chipCounting 记下输入框中一个附件发出了 CountTokens，返回它返回时以统计出的 token 数（失败为 0）调用的函数，带这个附件的回答在等它时随即安排回答结束
func (log *pageElements) chipCounting() func(tokens int) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.chips == nil {
		log.chips = &pageChips{}
	}
	chips := log.chips
	chips.pending++
	return func(tokens int) {
		log.mu.Lock()
		chips.pending--
		chips.tokens += tokens
		chips.counted = time.Now()
		turn := chips.turn
		if turn != nil {
			turn.scheduleAnswered()
		}
		log.mu.Unlock()
	}
}

// scheduleAnswered 在正文关闭后 44–49 ms 及伴随/附件 CountTokens 完成后 4 ms 中的最晚时刻记录回答结束；调用方持有 log.mu
// 输入 token 为伴随 CountTokens 与各附件 token 之和
// 输出 token 取可见输出，显示思考面板时改为 total - input（含思考）
func (turn *pageTurn) scheduleAnswered() {
	if turn.answeredScheduled || !turn.ready() {
		return
	}
	turn.answeredScheduled = true
	at := turn.closed.Add(time.Duration(44+rand.IntN(6)) * time.Millisecond)
	if counted := turn.counted.Add(4 * time.Millisecond); counted.After(at) {
		at = counted
	}
	input := turn.prompted
	if turn.chips != nil {
		input += turn.chips.tokens
		if counted := turn.chips.counted.Add(4 * time.Millisecond); counted.After(at) {
			at = counted
		}
	}
	model := turn.model
	log := turn.log
	log.after(at, func() {
		output := turn.output
		if turn.thoughts {
			output = turn.total - turn.input
		}
		log.pageEvent(veAnswered, at, []any{nil, nil, nil, nil, nil, nil, nil, nil, []any{input, output, nil, model}})
	})
}

// close 在页面隐藏或卸载时刷出剩余事件并停止日志，客户端标记为页面隐藏
// 先按每批 pageElementsBeaconSize 条发至多 pageElementsBeacons 个明文 sendBeacon，剩余以 gzip 发出
func (log *pageElements) close() {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.closed = true
	if log.timer != nil {
		log.timer.Stop()
	}
	client := clearcutClient(log.locale, nil, 3)
	client[10].([]any)[9] = []any{3, 1}
	now := time.Now()
	for beacons := 0; len(log.batch) > 0 && beacons < pageElementsBeacons; beacons++ {
		size := min(len(log.batch), pageElementsBeaconSize)
		var body bytes.Buffer
		writeElementsPayload(&body, client, log.batch[:size], now)
		log.send(clearcutBeacon, body.Bytes())
		log.batch = log.batch[size:]
	}
	if len(log.batch) > 0 {
		log.sendGzip(client, log.batch, now)
	}
	log.batch = nil
}

// 官网对话区中界面元素的 VE 编号
const (
	// veThoughts 是回答中的思考面板
	veThoughts = 339191
	// veScrollbar 是对话区的滚动条
	veScrollbar = 273488
	// veChunkOptions 是对话中每段内容的更多选项按钮
	veChunkOptions = 228332
)

// catalogModel 是页面 ListModels 中一个模型的名称、默认思考档位、在模型面板中的分类与排版
type catalogModel struct {
	name string
	// level 是默认思考档位的目录编号，没有思考档位时为 0
	level int64
	// categories 是模型所在的模型面板分类编号
	categories []int64
	// docs 表示模型有文档链接，模型面板中该行多一个文档按钮
	docs bool
	// environment 表示模型带能力码 65（运行环境），模型面板 All 分类中该行带环境标记
	environment bool
	// height 是模型面板中该行的高度，card 是运行设置中该模型卡片的高度（CSS 像素）
	height, card float64
	// paid 表示模型在免费账户上需要付费（ListModels 下标 77 为 2）
	paid bool
	// chat 表示模型支持 generateContent 且具备 chat_model 能力（能力码 1）
	chat bool
}

// parseCatalogModels 按目录顺序解析 ListModels 响应的各模型元数据与面板排版高度
// 0-based 字段：[0] 名称、[7] 方法、[38] 详情、[64] 能力、[71][5] 默认档位、[74] 分类、[77] 计费
func parseCatalogModels(body []byte) []catalogModel {
	raw, err := io.ReadAll(newSparseJSONReader(bytes.NewReader(body)))
	if err != nil {
		return nil
	}
	var root []json.RawMessage
	var rows [][]json.RawMessage
	if json.Unmarshal(raw, &root) != nil || len(root) == 0 || json.Unmarshal(root[0], &rows) != nil {
		return nil
	}
	models := make([]catalogModel, 0, len(rows))
	for _, row := range rows {
		var model catalogModel
		if len(row) == 0 || json.Unmarshal(row[0], &model.name) != nil {
			continue
		}
		var methods []string
		hasGenerate := len(row) > 7 && json.Unmarshal(row[7], &methods) == nil && slices.Contains(methods, "generateContent")
		var thinking []json.RawMessage
		if len(row) > 71 && json.Unmarshal(row[71], &thinking) == nil && len(thinking) > 5 {
			_ = json.Unmarshal(thinking[5], &model.level)
		}
		if len(row) > 74 {
			_ = json.Unmarshal(row[74], &model.categories)
		}
		var capabilities []int64
		if len(row) > 64 && json.Unmarshal(row[64], &capabilities) == nil {
			model.environment = slices.Contains(capabilities, 65)
			model.chat = hasGenerate && slices.Contains(capabilities, 1)
		}
		var details []json.RawMessage
		var docs string
		if len(row) > 38 && json.Unmarshal(row[38], &details) == nil && len(details) > 15 && json.Unmarshal(details[15], &docs) == nil {
			model.docs = docs != ""
		}
		var billing int
		if len(row) > 77 && json.Unmarshal(row[77], &billing) == nil {
			model.paid = billing == 2
		}
		model.height, model.card = modelLayout(details, model.environment)
		models = append(models, model)
	}
	return models
}

// resolveInitialPageModel 按官网 H() 与 _.yz 的顺序确定新对话页实际选中的对话模型全名（models/<ID>）
// 依次优先带对话能力的 prefModel、defaultModel 与目录首个对话模型，无可用模型时返回空串
func resolveInitialPageModel(models []catalogModel, prefModel, defaultModel string) string {
	hasChat := func(name string) bool {
		if name == "" {
			return false
		}
		return slices.ContainsFunc(models, func(item catalogModel) bool { return item.name == name && item.chat })
	}
	if candidate := fullModelName(prefModel); hasChat(candidate) {
		return candidate
	}
	if candidate := fullModelName(defaultModel); hasChat(candidate) {
		return candidate
	}
	for _, item := range models {
		if item.chat {
			return item.name
		}
	}
	return ""
}

// pageModel 返回页面当前的模型
func (log *pageElements) pageModel() string {
	log.mu.Lock()
	defer log.mu.Unlock()
	return log.model
}

// lastRecorded 返回页面上一条已记录事件的时刻
func (log *pageElements) lastRecorded() time.Time {
	log.mu.Lock()
	defer log.mu.Unlock()
	return log.recorded
}

// veDisclaimer 是首次上传素材提示确认框中的确认按钮
const veDisclaimer = 265442

// insertClicked 记录点击输入框旁的插入按钮：官网插入文件时先点它打开菜单，再点菜单中的上传文件，两次都记为该按钮的点击
func (log *pageElements) insertClicked(at time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if !log.closed {
		log.clicked(log.exposed[veInsert], veInsert, nil, at)
	}
}

// disclaimer 记录选好文件后弹出的首次上传素材提示确认框在 shown 显示、在 confirmed 点击确认
func (log *pageElements) disclaimer(shown, confirmed time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if !log.closed {
		log.clicked(log.shown(veDisclaimer, shown, nil, false), veDisclaimer, nil, confirmed)
	}
}
