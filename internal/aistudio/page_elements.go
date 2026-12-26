package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
)

// 官网新对话页界面元素的 VE 编号
const (
	veLoaded   = 319850
	veRun      = 225921
	veCard     = 261405
	veAnswered = 312781
	veRerun    = 228331
	// veUpgrade 是侧栏推广位的升级卡片，vePromo 是其中可直接使用的模型的试用卡片，vePromoDismiss 是卡片的关闭按钮
	veUpgrade      = 365044
	vePromo        = 394564
	vePromoDismiss = 394563
	// veDefaultUpgrade 是没有可用的模型推广时免费账户的通用升级卡片
	veDefaultUpgrade = 317593
	// veNewChat 是顶栏的 New chat 按钮，veDiscard 与 veGoBack 是点它之后确认框的 Discard and continue 与 Go back 按钮
	veNewChat = 394533
	veDiscard = 394517
	veGoBack  = 394518
	// veCopy 是对话中一段内容的复制按钮，veTurnStatus 是生成期间显示已用秒数的轮次状态
	veCopy       = 282205
	veTurnStatus = 243616
	// veDeclarationsSave 是函数声明编辑框的保存按钮
	veDeclarationsSave = 397444
	// veSelector 是运行设置中的模型选择卡片
	veSelector = 274382
	// veSystem 是运行设置中的系统指令卡片
	veSystem = 274527
	// veLevel 是运行设置中的思考档位下拉框
	veLevel = 334163
	// veInsert 是输入框旁插入图片、视频、音频与文件的按钮
	veInsert = 225926
	// veImageBlock、veImageOverlay 与 veImageAction 为用户轮次中图片附件块的图片、遮罩与操作按钮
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

// shellElement 是页面框架中的一个元素，tracked 表示跟踪可见性
type shellElement struct {
	ve      int
	tracked bool
}

// pageShellElements 是页面框架渲染时按页面顺序曝光的元素
var pageShellElements = []shellElement{
	{ve: 394562}, {ve: 394569}, {281710, true}, {394547, true}, {281711, true}, {394548, true}, {268858, true}, {281712, true}, {281713, true},
	{ve: 305470}, {ve: 227591}, {ve: 394565}, {ve: 227417}, {ve: 317577},
}

// pageModuleElements 是前端模块载入后在侧栏渲染的元素：WvFmde 为五个模态的入口，tU9ySb 为年度回顾入口
var pageModuleElements = map[string][]int{
	"WvFmde": {281710, 396524, 396528, 396522, 396523},
	"tU9ySb": {391302},
}

// pageModuleOrder 是侧栏模块元素的页面顺序，同一次扫描渲染的模块按它曝光
var pageModuleOrder = []string{"WvFmde", "tU9ySb"}

// pageMainElements 是权益与模型目录返回后新对话页在第一个元素与入门卡片之后曝光的元素
var pageMainElements = []int{veInsert, 296303, 282217, veRun, veSelector, veSystem, veLevel, 228153, 228152, 228154, 233242, 233241, 242417, veMaps, veBrowse, veAdvanced}

// pageMainHeader 是权益与模型目录返回后新对话页最先曝光的顶栏元素（比较按钮、New chat 与更多菜单），入门卡片与它们同时渲染时紧跟其后
var pageMainHeader = []int{233240, veNewChat, 394536}

const (
	// headerSides 是视口宽度中导航栏、运行设置面板与对话区两侧留白的宽度，headerStacked 是临时对话页顶栏把比较按钮收进更多菜单、标题与 token 数分两行显示的最大宽度（CSS 像素）
	headerSides   = 560
	headerStacked = 880
	// headerStackedRow 是顶栏两行显示时多出的高度
	headerStackedRow = 10
)

// headerElements 返回新对话页顶栏曝光的元素，顶栏不宽于 headerStacked 时没有比较按钮；调用方持有 mu
func (log *pageElements) headerElements() []int {
	if log.width-headerSides > headerStacked {
		return pageMainHeader
	}
	return pageMainHeader[1:]
}

// declarationsElements 是函数声明编辑框打开时曝光的元素
var declarationsElements = []int{397441, 397442, 397450, 397443, veDeclarationsSave}

// veTurnLate 是模型轮次下方按钮组的第三个元素
const veTurnLate = 269715

// pageRunElements 是回答结束后输入区重新曝光的元素
var pageRunElements = []int{234541, 234542}

// pageFunctionCallElements 是回答为函数调用时在回答结束时曝光的模型轮次按钮，veTurnLate 与 Run 按钮随后，输入区不重新曝光
var pageFunctionCallElements = []int{228330, veRerun}

// pageFunctionCallBlock 是函数调用块渲染时曝光的函数响应输入区
var pageFunctionCallBlock = []int{273046, 273045}

// pageFunctionResultElements 是在函数调用块中提交函数结果后的回答结束时曝光的两个模型轮次的按钮，正文段、输入区与 Run 按钮随后，veTurnLate 在下一次扫描中单独曝光
var pageFunctionResultElements = []int{228330, veRerun, veTurnLate, veRerun, veRerun}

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

// deferredModule 是官网新对话页渲染后按需加载的一个前端模块
type deferredModule struct {
	name string
	// flag 非空时只在该页面开关开启时加载
	flag string
	// wait 是距上一个模块请求的间隔
	wait time.Duration
}

// deferredModules 是官网新对话页在 starterModule 载入后依次加载的前端模块：侧栏记录浮层、画廊浮层、页面主体与冬季特效
var deferredModules = []deferredModule{
	{name: "WvFmde", flag: "45929849", wait: 390 * time.Millisecond},
	{name: "tU9ySb", wait: 110 * time.Millisecond},
	{name: "QrZRi"},
	{name: "ZgM5id", flag: "45931160", wait: 2450 * time.Millisecond},
}

// moduleReferencePattern 匹配前端模块中按需加载另一个模块的调用，载入函数名随官网构建变化
var moduleReferencePattern = regexp.MustCompile(`\(0,_\.[\w$]+\)\("(\w+)"\)`)

// moduleReferences 返回前端模块按需加载的模块名，按字节序排列，没有时为空切片
func moduleReferences(body []byte) []string {
	names := []string{}
	for _, match := range moduleReferencePattern.FindAllSubmatch(body, -1) {
		names = append(names, string(match[1]))
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// pageModules 是一次页面载入中官网模块载入器的状态，只由载入模块的协程使用
type pageModules struct {
	// prefix 与 suffix 是模块地址中 exm 列表之前与之后、模块名之前的部分
	prefix, suffix string
	// loaded 是已请求的模块
	loaded []string
}

// newPageModules 由文档预载的模块地址与文档 wLLAl 列出的启动模块建立载入器状态
func newPageModules(document pageDocument, startup []string) (*pageModules, error) {
	for _, resource := range document.resources {
		if resource.kind != pagePreloadScript {
			continue
		}
		prefix, rest, found := strings.Cut(resource.url, "/exm=")
		loaded, rest, more := strings.Cut(rest, "/")
		path, _, last := strings.Cut(rest, "/m=")
		if found && more && last {
			return &pageModules{prefix: prefix + "/exm=", suffix: "/" + path + "/m=", loaded: append(strings.Split(loaded, ","), startup...)}, nil
		}
	}
	return nil, errors.New("AI Studio 页面缺少带 exm 的预载模块")
}

// next 返回载入模块 name 的地址并把它计入已请求的模块，exm 按字节序列出此前请求的模块
func (modules *pageModules) next(name string) string {
	slices.Sort(modules.loaded)
	address := modules.prefix + strings.Join(modules.loaded, ",") + modules.suffix + name
	modules.loaded = append(modules.loaded, name)
	return address
}

// loadDeferred 依次请求页面开关开启且 references 中仍有引用的 deferredModules
func (runtime *goWAARuntime) loadDeferred(ctx context.Context, modules *pageModules, references []string) {
	var missing []string
	for _, deferred := range deferredModules {
		if deferred.flag != "" && !runtime.pageFlags.deferred[deferred.flag] {
			continue
		}
		if !slices.Contains(references, deferred.name) {
			missing = append(missing, deferred.name)
			continue
		}
		pauseContext(ctx, deferred.wait)
		if ctx.Err() != nil {
			return
		}
		target := modules.next(deferred.name)
		runtime.startBackground(ctx, func(bg context.Context) {
			if runtime.fetchCached(bg, target, subresourceHeaders(target, "*/*", "script", "")) == nil {
				runtime.elements.moduleLoaded(deferred.name, time.Now())
			}
		})
	}
	if len(missing) > 0 {
		slog.Warn("官网页面脚本中没有该模块，跳过载入，不影响使用", "modules", strings.Join(missing, ","))
	}
}

// loadStarters 像官网新对话页一样以脚本请求并发载入 starterDependency 与 starterModule，读出页面模型的入门卡片，返回是否都已载入
func (runtime *goWAARuntime) loadStarters(ctx context.Context, dependency, module string) bool {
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
		return false
	}
	runtime.elements.starters(runtime.pageCache.starters(module))
	return true
}

// pageElements 是一次页面载入的官网界面元素日志（2712）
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
	// due 是这一批按第一条事件时刻应发出的时刻，之后时刻的事件进入下一批，tier 是写入事件上下文的权益串
	due  time.Time
	tier string
	// contextJSON 是带 contextTier 权益的上下文编码后的 JSON 字符串字面量，同一权益的事件共用
	contextJSON []byte
	contextTier string
	// shellAt 是页面框架元素的曝光时刻，shellDone 表示已曝光
	shellAt   time.Time
	shellDone bool
	// mainAt 是主体元素的曝光时刻，权益与模型目录返回前为零值，mainShown 表示主体已曝光，mainTier 是账户的权益串，主体曝光后随权益页面事件写入上下文
	mainAt    time.Time
	mainShown bool
	mainTier  string
	// benefit 是主体曝光后记录的权益页面事件，没有时为 0
	benefit int
	// modules 是已载入、即将在侧栏渲染的前端模块与渲染它们的扫描完成时刻
	modules map[string]time.Time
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
	// promos 是页面数据中的模型推广，promoShown 表示推广位已曝光
	promos     []promoCard
	promoShown bool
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
	// tabs 是模型面板中还没有进入视口的搜索框按钮与分类页签的曝光序号与 VE，allTab 是 All 页签的曝光序号
	tabs   [][2]int
	allTab int
	// listing 是模型面板当前分类的元素参数，还没有打开过面板时为空；rows 是各模型行最近一次曝光的序号，links 是各模型行第一次渲染时随行曝光的链接与标记，listed 是当前分类列出的各行，listScroll 是列表的滚动位置
	listing    string
	rows       map[string]int
	links      map[string]*rowLinks
	listed     []panelRow
	listScroll float64
	// theme 是页面主题偏好（1 为浅色、2 为深色、3 为跟随系统），dark 表示页面显示深色
	theme int
	dark  bool
	// viewport 与 width 是页面视口的高度与宽度（CSS 像素）
	viewport, width float64
	// instructions 是写入页面的系统指令，groundingOff 表示关闭了 Grounding with Google Search
	instructions string
	groundingOff bool
	// navigated 表示当前对话的轮次导航已在页面上，ran 表示本页已渲染过对话轮次
	navigated, ran bool
	// answers 是本页已完成的回答数，thoughts 是当前对话中各已完成的回答是否带思考
	answers  int
	thoughts []bool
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
	// pageRenderCode 是函数声明编辑框中的代码
	pageRenderCode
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
		send: send, locale: locale, zone: zone, model: model, exposed: map[int]int{}, rows: map[string]int{}, links: map[string]*rowLinks{}, modules: map[string]time.Time{}, theme: 3, width: chatColumn + chatSides,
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
	return log.expose(at, tracked, veElement{ve: ve, detail: detail})
}

// veElement 是一次曝光中的一个元素与它的参数，tracked 表示作为子元素曝光时还没有进入视口
type veElement struct {
	ve      int
	detail  any
	tracked bool
}

// expose 记录 element 与页面上属于它的 children 在 at 一起曝光，tracked 表示 element 曝光时还没有进入视口，返回事件序号；调用方持有 mu
func (log *pageElements) expose(at time.Time, tracked bool, element veElement, children ...veElement) int {
	seq := log.record(at, func(seq int) []any {
		var list []any
		for index, item := range append([]veElement{element}, children...) {
			fields := []any{item.ve}
			if index == 0 && len(children) > 0 {
				numbers := make([]any, len(children))
				for child := range children {
					numbers[child] = child + 1
				}
				fields = append(fields, nil, nil, numbers)
			}
			if index == 0 && tracked || index > 0 && item.tracked {
				fields = append(append(fields, make([]any, 5-len(fields))...), 1)
			}
			list = append(list, append(fields, veData{shown: at.UnixMilli(), detail: item.detail}))
		}
		return []any{log.ref(seq), list, nil, nil, nil, nil, nil, nil, []any{log.ref(seq)}}
	})
	log.exposed[element.ve] = seq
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

// visible 记录序号为 target 的曝光中 items（元素在这次曝光中的下标与 VE）进入视口；调用方持有 mu
func (log *pageElements) visible(target int, at time.Time, items ...[2]int) int {
	return log.record(at, func(seq int) []any {
		state := make([]any, len(items))
		for index, item := range items {
			state[index] = []any{[]any{nil, []any{item[0], item[1]}, log.ref(target)}, 1, nil, at.UnixMilli() * 1000}
		}
		return []any{log.ref(seq), nil, log.ref(target), nil, nil, nil, []any{state}, nil, []any{log.ref(target)}}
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
		scheme := 1
		if log.dark {
			scheme = 2
		}
		log.pageEvent(veLoaded, loaded, []any{nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{log.theme, scheme}})
		log.after(log.shellAt, log.showShell)
	})
}

// showShell 曝光页面框架元素，主体元素的渲染时刻已定时随后安排主体元素；调用方持有 mu
func (log *pageElements) showShell() {
	if log.shellDone {
		return
	}
	for _, element := range pageShellElements {
		seq := log.shown(element.ve, log.shellAt, nil, element.tracked)
		if element.tracked {
			log.tracked = append(log.tracked, [2]int{seq, element.ve})
		}
	}
	log.shellDone = true
	log.rendered(pageRenderShell, nil)
	seen := log.shellAt.Add(time.Duration(405+rand.IntN(10)) * time.Millisecond)
	log.later(seen, func() { log.showTracked(seen) })
	if !log.mainAt.IsZero() && !log.mainShown {
		log.after(log.mainAt, log.showMain)
	}
}

// moduleLoaded 在前端模块 name 于 at 载入后曝光它在侧栏渲染的元素
// 新元素取代框架中同编号的跟踪元素，还没有进入视口的那个不再记录
func (log *pageElements) moduleLoaded(name string, at time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed || len(pageModuleElements[name]) == 0 {
		return
	}
	if at.Before(log.shellAt) {
		at = log.shellAt
	}
	render := at.Add(time.Duration(150+rand.IntN(80)) * time.Millisecond)
	log.later(render, func() {
		shown := scanFrame(log.scan(render))
		log.modules[name] = shown
		log.later(shown, func() { log.showModules(shown) })
	})
}

// showModules 在扫描完成时刻 shown 按页面顺序曝光这次扫描渲染的各模块元素；调用方持有 mu
func (log *pageElements) showModules(shown time.Time) {
	// 同一次扫描的其余模块先就位，再按页面顺序一并曝光
	log.runPending(shown)
	for _, name := range pageModuleOrder {
		if due, ok := log.modules[name]; !ok || !due.Equal(shown) {
			continue
		}
		delete(log.modules, name)
		for _, ve := range pageModuleElements[name] {
			log.tracked = slices.DeleteFunc(log.tracked, func(item [2]int) bool { return item[1] == ve })
			log.shown(ve, shown, nil, false)
		}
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
		log.visible(item[0], at, [2]int{0, item[1]})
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
// tier 为官网权益串（免费账户为空），benefit 为主体曝光后的权益页面事件（见 benefitEvent），models 为页面 ListModels 解析结果，思考档位取当前页面模型默认值
func (log *pageElements) catalog(at time.Time, tier string, benefit int, models []catalogModel) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.benefit = benefit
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
// 推广位有一半机会先于首个元素曝光，否则与随后的入门卡片同时曝光；页面模型需付费时曝光付费提示，无入门系列时曝光分类卡片
// 入门卡片已载入时有一半机会随首个元素同时曝光，随后安排跟踪元素可见与其余入门卡片
func (log *pageElements) showMain() {
	if log.mainShown {
		return
	}
	log.mainShown = true
	main := log.mainAt
	if rand.IntN(2) == 0 {
		log.showPromo(main)
	}
	for _, ve := range log.headerElements() {
		log.shown(ve, main, nil, false)
	}
	benefit := main.Add(time.Duration(35+rand.IntN(15)) * time.Millisecond)
	log.after(benefit, func() {
		log.tier = log.mainTier
		if log.benefit != 0 {
			log.pageEvent(log.benefit, benefit, nil)
		}
	})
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
		if log.cards && log.promoShown {
			return
		}
		cards := main.Add(time.Duration(260+rand.IntN(750)) * time.Millisecond)
		log.after(cards, func() {
			log.showPromo(cards)
			if log.cards {
				return
			}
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

// promoCard 是官网页面数据中的一条模型推广
type promoCard struct {
	ID      string `json:"id"`
	ModelID string `json:"modelId"`
	// Surfaces 是推广出现的页面，1 为对话页
	Surfaces []int `json:"surfaces"`
	// DismissBehavior 为 2 时升级卡片也能关闭
	DismissBehavior int `json:"dismissBehavior"`
}

// promoCardsPattern 匹配页面数据中的 ptWgs
var promoCardsPattern = regexp.MustCompile(`"ptWgs":("(?:[^"\\]|\\.)*")`)

// parsePromoCards 读取官网页面数据中的模型推广，没有时为空
func parsePromoCards(body []byte) []promoCard {
	match := promoCardsPattern.FindSubmatch(body)
	var text string
	var config struct {
		PromoCards []promoCard `json:"promoCards"`
	}
	if match == nil || json.Unmarshal(match[1], &text) != nil || json.Unmarshal([]byte(text), &config) != nil {
		return nil
	}
	return config.PromoCards
}

// showPromo 在 at 曝光侧栏推广位，每页一次；调用方持有 mu
// 取第一条模型在账户目录中的推广：账户能用该模型时为试用卡片（页面模型已是它时不显示），不能用时为升级卡片；免费账户没有可用推广时为通用升级卡片
func (log *pageElements) showPromo(at time.Time) {
	if log.promoShown {
		return
	}
	log.promoShown = true
	for _, promo := range log.promos {
		name := fullModelName(promo.ModelID)
		index := slices.IndexFunc(log.models, func(model catalogModel) bool { return model.name == name })
		if index < 0 || !slices.Contains(promo.Surfaces, 1) {
			continue
		}
		switch blocked := log.models[index].paid && log.mainTier == ""; {
		case blocked:
			detail := []any{nil, nil, nil, promo.ID + "-upgrade"}
			log.shown(veUpgrade, at, detail, false)
			if promo.DismissBehavior == 2 {
				log.shown(vePromoDismiss, at, detail, false)
			}
		case name != log.model:
			detail := []any{nil, nil, nil, promo.ID + "-try"}
			log.shown(vePromo, at, detail, false)
			log.shown(vePromoDismiss, at, detail, false)
		}
		return
	}
	if len(log.promos) > 0 && log.mainTier == "" {
		log.shown(veDefaultUpgrade, at, []any{nil, nil, nil, "upgrade"}, false)
	}
}

// showMainElements 在 at 曝光新对话页输入区与运行设置面板的元素，运行设置面板中在视口之外的元素跟踪可见性；调用方持有 mu
func (log *pageElements) showMainElements(at time.Time) {
	model := log.pageCatalogModel()
	for _, ve := range pageMainElements {
		var detail any
		switch ve {
		case veMaps:
			if !model.maps {
				continue
			}
		case veBrowse:
			if !model.browse {
				continue
			}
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

// newChat 记录在 opened 点 New chat、在 confirmed 点 Discard and continue，页面在 at 切换到新对话页，之后的回答重新按首次回答计数
// 同一时刻曝光主体元素（无入门系列或需付费时曝光零态），有可用入门系列时在 400–449 ms 后曝光入门卡片
func (log *pageElements) newChat(opened, confirmed, at time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.runPending(opened)
	log.clicked(log.exposed[veNewChat], veNewChat, nil, opened)
	dialog := opened.Add(dialogRender())
	log.later(dialog, func() {
		log.shown(veGoBack, dialog, nil, false)
		log.shown(veDiscard, dialog, nil, false)
	})
	log.later(confirmed, func() { log.clicked(log.exposed[veDiscard], veDiscard, nil, confirmed) })
	log.later(at, func() { log.showNewChat(at) })
}

// showNewChat 在 at 曝光新对话页，见 newChat；调用方持有 mu
func (log *pageElements) showNewChat(at time.Time) {
	log.answers, log.thoughts, log.navigated = 0, nil, false
	log.cards = false
	log.galleryCardsShown = false
	for _, ve := range log.headerElements() {
		log.shown(ve, at, nil, false)
	}
	if log.series == nil || log.paidNotice() {
		log.showZeroState(at)
	}
	log.showMainElements(at)
	if log.series != nil && !log.paidNotice() {
		cards := at.Add(260 * time.Millisecond)
		log.later(cards, func() { log.showCards(cards) })
	}
}

// vePaidNotice 是免费账户的页面模型需要付费时新对话页在入门卡片处显示的付费提示
const vePaidNotice = 296304

const (
	// veSubscribed 与 veTrial 是 Pro、Ultra 账户的权益载入后页面记录的付费订阅与试用订阅事件
	veSubscribed = 396967
	veTrial      = 396968
)

// benefitEvent 返回 GetAiStudioBenefitTier 响应 raw 对应的权益页面事件：Pro 与 Ultra 账户 field 3 为真时为 veSubscribed、为假时为 veTrial，其余为 0
func benefitEvent(raw []byte) int {
	var root []json.RawMessage
	var tier BenefitTier
	var paid any
	if json.Unmarshal(raw, &root) != nil || len(root) < 3 || json.Unmarshal(root[0], &tier) != nil || tier != BenefitTierPro && tier != BenefitTierUltra || json.Unmarshal(root[2], &paid) != nil {
		return 0
	}
	switch paid {
	case true, float64(1):
		return veSubscribed
	case false, float64(0):
		return veTrial
	}
	return 0
}

// paidNotice 判断新对话页显示付费提示：免费账户的页面模型在 ListModels 中标为需要付费；调用方持有 mu
func (log *pageElements) paidNotice() bool {
	if log.mainTier != "" {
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

// gallery 在 GetAppletGalleryConfig 返回后记下画廊示例，当前页面正在显示引用画廊的系列时在随后的扫描中曝光对应示例卡片并加载预览图
func (log *pageElements) gallery(applets []galleryApplet) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.galleryApplets = applets
	if !log.closed && log.cards && !log.galleryCardsShown && log.series != nil && log.series.GalleryTag != "" {
		log.changed(time.Now(), func(shown time.Time) {
			if log.cards && log.series != nil && log.series.GalleryTag != "" {
				log.showGalleryCards(shown)
			}
		})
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
	log.renderCards(at, log.model)
}

// renderCards 曝光当前系列的入门卡片，model 为页面选中的模型；调用方持有 mu
func (log *pageElements) renderCards(at time.Time, model string) {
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
		log.shown(veCard, at, []any{nil, []any{model}, applet, nil, log.series.ID + ":" + card.Title}, false)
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
	// turns 是回答后对话中的模型轮次数，blocks 是此前各模型轮次在对话中的位置
	turns  int
	blocks []turnBlock
	// first 表示这是本页第一次回答，overflowing 表示点击后渲染出的对话（含回答占位）超出对话容器
	first, overflowing bool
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
	// result 表示这是提交函数结果后的回答，call 表示回答中出现了函数调用 Part
	result, call bool
	// block 与 text 表示函数调用块的输入区与回答正文段还没有曝光，与回答结束组同一次扫描时按页面顺序排在模型轮次按钮之后
	block, text bool
	// texted 是最近一个回答正文 Part 到达的时刻，blanked 是结尾没有其余字段的空正文 Part 到达的时刻，没有时为零值
	texted, blanked time.Time
	// rest 是回答结束组中晚一次扫描曝光、还没有执行的部分，endShown 是回答结束组的扫描完成时刻，railAt 是流式回答安排的轮次导航的扫描完成时刻，都是还没有安排或已曝光时为零值
	rest             func(shown time.Time)
	endShown, railAt time.Time
	// ended 表示响应已结束
	ended bool
	// users 是对话中的用户轮次数，height 是点击 Run 后对话各轮与回答的思考面板的高度（CSS 像素），answer 是已到达正文，scrolled 标记轮次导航已在页面上
	users    int
	height   float64
	answer   string
	scrolled bool
	// input、output 与 total 是响应最后一帧 usage 中的输入、可见输出与总 token 数
	input, output, total int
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
	turn.turns, turn.users, turn.height = 1, 1, chatPadTop
	if meta != nil {
		if meta.Model != "" {
			turn.model = meta.Model
		}
		for index, item := range meta.Turns {
			images := 0
			if !item.isModel && index < len(meta.Contents) {
				images = log.contentImages(meta.Contents[index])
			}
			turn.addTurn(index, item.isModel, item.text, images)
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
		images := 0
		for index, raw := range contents {
			content, _ := wireArray(raw)
			var role string
			model := len(content) > 1 && json.Unmarshal(content[1], &role) == nil && role == "model"
			images = 0
			if !model {
				images = log.contentImages(raw)
			}
			turn.addTurn(index, model, wireText(content), images)
		}
		turn.attachments = camoufoxnative.GenerateAttachments(body)
		turn.imageAttachments = images
	}
	// 新一问带图片附件时轮次导航随回答占位渲染
	turn.overflowing = turn.height+chatPlaceholder > log.chatHeight()
	turn.scrolled = !turn.rerun && !turn.result && (turn.overflowing || turn.imageAttachments > 0)
	turn.height += chatThoughts
	turn.first = log.answers == 0
	turn.chips, log.chips = log.chips, nil
	if turn.chips != nil {
		turn.chips.turn = turn
	}
	turn.counting = counting
	return turn
}

// addTurn 把对话中第 index 轮计入用户轮次数、模型轮次的位置与对话高度，没有文字的 user 轮次为函数响应，显示在函数调用块中，images 是 user 轮次中图片附件块的个数；调用方持有 mu
func (turn *pageTurn) addTurn(index int, model bool, text string, images int) {
	block := turnBlock{thoughts: turn.height}
	if model {
		if index := len(turn.blocks); index < len(turn.log.thoughts) && turn.log.thoughts[index] {
			turn.height += chatThoughts
		}
	} else if index > 0 && text == "" {
		turn.height += chatCall
	} else if index > 0 {
		turn.users++
		turn.height += chatGap
	}
	block.answer = turn.height
	turn.height += chatTurn + float64(turn.log.chatLines(text))*chatLine + float64(images)*chatImage
	if model {
		block.end = turn.height
		turn.turns++
		turn.blocks = append(turn.blocks, block)
	}
}

// turnBlock 是对话中一个模型轮次的位置：思考面板与回答的上缘和回答的下缘（CSS 像素），没有思考面板时 thoughts 等于 answer
type turnBlock struct {
	thoughts, answer, end float64
}

// answerBlock 返回这一轮回答的位置；调用方持有 mu
func (turn *pageTurn) answerBlock() turnBlock {
	block := turnBlock{thoughts: turn.height - chatThoughts, answer: turn.height}
	if !turn.thoughts {
		block.answer = block.thoughts
	}
	block.end = block.answer + chatTurn + chatLast + float64(turn.log.chatLines(turn.answer))*chatLine
	return block
}

// showButtons 在回答结束的扫描中曝光一个模型轮次的按钮，earlier 表示此前的轮次，这一轮的 veTurnLate 在下一次扫描中单独曝光，last 为 false 时不含最后一段的 Rerun；调用方持有 mu
func (turn *pageTurn) showButtons(block turnBlock, top float64, shown time.Time, earlier, last bool) {
	turn.showAt(block.end, top, shown, 228330, veRerun)
	if block.answer > block.thoughts {
		turn.showAt(block.answer, top, shown, veRerun)
	}
	if earlier {
		turn.showAt(block.end, top, shown, veTurnLate)
	}
	if last {
		turn.showAt(block.end, top, shown, veRerun)
	}
}

// showAt 在 shown 曝光下缘在对话中 bottom 处的 elements；调用方持有 mu
// top 是滚到末尾的对话容器上缘在对话中的位置：不在对话容器内的元素曝光时跟踪可见性，离容器超过两倍容器高的不在页面上
func (turn *pageTurn) showAt(bottom, top float64, shown time.Time, elements ...int) {
	log := turn.log
	if bottom <= top-2*log.chatHeight() {
		return
	}
	for _, ve := range elements {
		log.shown(ve, shown, nil, bottom <= top)
	}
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

// contentImages 返回一个 user 轮次对话内容 raw 中图片附件的个数（内联 image/* 或已登记的 Drive 图片文件）；调用方持有 mu
func (log *pageElements) contentImages(raw json.RawMessage) int {
	content, ok := wireArray(raw)
	if !ok || len(content) == 0 {
		return 0
	}
	parts, ok := wireArray(content[0])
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

// showImageActions 曝光每个图片附件块在图片载入后渲染的操作按钮；图片载入后对话不再超出对话容器时轮次导航随之移除；调用方持有 mu
func (turn *pageTurn) showImageActions(shown time.Time) {
	if turn.imageAttachments == 0 {
		return
	}
	for range turn.imageAttachments {
		turn.log.shown(veImageAction, shown, nil, false)
	}
	if turn.height <= turn.log.chatHeight() {
		turn.scrolled, turn.log.navigated = false, false
	}
}

// changed 安排页面内容在 at 时刻变化并按 VE 节流扫描，show 在扫描完成时刻曝光新渲染元素；调用方持有 mu
func (log *pageElements) changed(at time.Time, show func(shown time.Time)) {
	log.later(at, func() {
		shown := scanFrame(log.scan(at))
		log.later(shown, func() { show(shown) })
	})
}

// started 在点击 Run、Rerun 或提交函数结果后安排页面渲染对话轮次与回答占位的曝光
// Rerun 时这一轮清空：原有思考面板时曝光新的面板操作按钮，Run 换成 Stop；清空后对话不再超出对话容器时轮次导航随之移除
func (turn *pageTurn) started() {
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	if turn.rerun {
		render := turn.pressed.Add(time.Duration(80+rand.IntN(70)) * time.Millisecond)
		thoughts := len(log.thoughts) > 0 && log.thoughts[len(log.thoughts)-1]
		if !turn.overflowing {
			log.navigated = false
		}
		log.changed(render, func(shown time.Time) {
			if thoughts {
				log.shown(veChunkOptions, shown, nil, false)
			}
			log.shown(250044, shown, modelDetail(turn.model), false)
		})
		return
	}
	// 本页第一次渲染对话轮次更慢：官网现场点击 Run 到回答占位曝光为第一次 234–543 ms、其后 149–473 ms
	render := turn.pressed.Add(time.Duration(135+rand.IntN(295)) * time.Millisecond)
	if !log.ran {
		render = turn.pressed.Add(time.Duration(220+rand.IntN(280)) * time.Millisecond)
	}
	log.ran = true
	var placeholder time.Time
	together := false
	log.changed(render, func(shown time.Time) {
		together = placeholder.Equal(shown)
		if turn.first {
			log.shown(313896, shown, nil, false)
		}
		// 用户轮次中附件排在正文之前：图片附件为图片块、遮罩与操作菜单，其余附件为操作菜单
		for range turn.imageAttachments {
			log.shown(veImageBlock, shown, nil, false)
			log.shown(veImageOverlay, shown, nil, false)
			log.shown(veChunkOptions, shown, nil, false)
		}
		for range turn.attachments - turn.imageAttachments {
			log.shown(veChunkOptions, shown, nil, false)
		}
		if turn.result {
			log.shown(veChunkOptions, shown, nil, false)
		} else {
			log.shown(veCopy, shown, nil, false)
			log.shown(veChunkOptions, shown, nil, false)
			log.shown(veChunkOptions, shown, nil, false)
		}
		if together {
			turn.showImageActions(shown)
		}
		if turn.scrolled {
			items := turn.users
			if log.navigated {
				items = 1
			}
			log.navigated = true
			for range items {
				log.shown(veScrollbar, shown, nil, false)
			}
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
				turn.showImageActions(placeholder)
			}
		})
	})
}

// thoughtRender 是第一个思考 Part 到达到页面渲染出思考面板的间隔
const thoughtRender = 10 * time.Millisecond

// thought 在回答的第一个思考 Part 到达（at）后渲染思考面板与轮次状态（官网现场到面板曝光 25–197 ms），面板曝光后随即渲染思考标题，页面在这次扫描的节流窗口结束时再扫描一次；带图片以外附件的对话约 1 s 后长出对话区滚动条
func (turn *pageTurn) thought(at time.Time) {
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	turn.thoughts = true
	log.changed(at.Add(thoughtRender), func(shown time.Time) {
		log.shown(veChunkOptions, shown, nil, false)
		log.shown(veThoughts, shown, append(make([]any, 20), []any{2, nil, 0, 0}), false)
		log.shown(veTurnStatus, shown, nil, turn.text)
		log.scan(shown)
	})
	if turn.attachments > turn.imageAttachments && !turn.rerun && !turn.scrolled {
		turn.scrolled, log.navigated = true, true
		scrollbar := at.Add(time.Duration(980+rand.IntN(30)) * time.Millisecond)
		log.changed(scrollbar, func(shown time.Time) { log.shown(veScrollbar, shown, nil, false) })
	}
}

// answerText 在首个回答正文 Part 到达（at）时渲染正文段并曝光其中的按钮与轮次状态
// 与回答结束同一次扫描时由 done 按页面顺序排在模型轮次按钮之后，此时轮次状态已不显示
func (turn *pageTurn) answerText(at time.Time) {
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	turn.text, turn.texted = true, at
	turn.part(at, func(shown time.Time) {
		// 与回答结束组同一次扫描时正文段归入结束组
		if turn.text && !turn.endShown.Equal(shown) {
			turn.showText(shown)
			log.shown(veTurnStatus, shown, nil, false)
		}
	})
}

// showText 曝光回答正文段的按钮；调用方持有 mu
func (turn *pageTurn) showText(shown time.Time) {
	turn.text = false
	turn.log.shown(veCopy, shown, nil, false)
	if turn.thoughts {
		turn.log.shown(veChunkOptions, shown, nil, false)
	}
}

// functionCall 在回答的第一个函数调用 Part 到达（at）时渲染函数调用块，在其后的扫描中曝光其中的函数响应输入区
func (turn *pageTurn) functionCall(at time.Time) {
	log := turn.log
	log.mu.Lock()
	defer log.mu.Unlock()
	turn.call, turn.block = true, true
	turn.part(at, func(shown time.Time) {
		if turn.block {
			turn.showBlock(shown)
		}
	})
}

// partRender 是响应中的正文或函数调用 Part 到达后页面渲染它的间隔
const partRender = 35 * time.Millisecond

// part 安排在 at 到达的 Part 渲染后的扫描中执行 show，渲染之前响应已结束时由回答结束组曝光它；调用方持有 mu
func (turn *pageTurn) part(at time.Time, show func(shown time.Time)) {
	render := at.Add(partRender)
	turn.log.later(render, func() {
		if turn.ended {
			return
		}
		turn.log.changed(render, func(shown time.Time) {
			turn.log.later(shown, func() { show(shown) })
		})
	})
}

// showBlock 曝光函数调用块的输入区；调用方持有 mu
func (turn *pageTurn) showBlock(shown time.Time) {
	turn.block = false
	for _, ve := range pageFunctionCallBlock {
		turn.log.shown(ve, shown, nil, false)
	}
}

// endRail 在回答结束组的扫描 shown 曝光同一次扫描中的轮次导航，按页面顺序排在输入区之后、Run 之前：流式回答安排的导航到了这次扫描，或回答结束组撑出对话容器（Rerun 时导航随结束组重新渲染）；调用方持有 mu
func (turn *pageTurn) endRail(shown time.Time) {
	if turn.railAt.Equal(shown) {
		turn.showRail(shown)
		return
	}
	if turn.overflows(chatDisclaimer) {
		for range turn.users {
			turn.log.shown(veScrollbar, shown, nil, false)
		}
	}
}

// flushRest 在 shown 曝光回答结束组中晚一次扫描的部分，页面上它排在同一次扫描曝光的轮次导航之前；调用方持有 mu
func (turn *pageTurn) flushRest(shown time.Time) {
	if rest := turn.rest; rest != nil {
		turn.rest = nil
		rest(shown)
	}
}

// blankPart 记录回答在 at 到达结尾没有其余字段的空正文 Part
func (turn *pageTurn) blankPart(at time.Time) {
	turn.log.mu.Lock()
	turn.blanked = at
	turn.log.mu.Unlock()
}

// grew 记录点击 Run 的回答在 at 到达增量正文 text
func (turn *pageTurn) grew(at time.Time, text string) {
	turn.log.mu.Lock()
	defer turn.log.mu.Unlock()
	turn.answer += text
	turn.texted = at
	if !turn.ended {
		turn.navigate(at.Add(navigationRender), chatDisclaimer)
	}
}

// navigationRender 是流式回答超出对话容器后页面渲染出轮次导航的间隔
const navigationRender = 500 * time.Millisecond

// overflows 判断这一轮回答加 extra 使对话首次超出对话容器，是则记下轮次导航已渲染；调用方持有 mu
func (turn *pageTurn) overflows(extra float64) bool {
	log := turn.log
	if turn.scrolled || log.navigated || turn.answerBlock().end+extra <= log.chatHeight() {
		return false
	}
	turn.scrolled, log.navigated = true, true
	return true
}

// navigate 在流式回答加 extra 首次超出对话容器时安排轮次导航在 at 之后的扫描中曝光，每个用户轮次一项，返回是否安排；调用方持有 mu
func (turn *pageTurn) navigate(at time.Time, extra float64) bool {
	log := turn.log
	if turn.rerun || !turn.overflows(extra) {
		return false
	}
	log.later(at, func() {
		shown := scanFrame(log.scan(at))
		turn.railAt = shown
		log.later(shown, func() { turn.showRail(shown) })
	})
	return true
}

// showRail 在 shown 曝光安排好的轮次导航，同一次扫描中已随回答结束组曝光时跳过；调用方持有 mu
func (turn *pageTurn) showRail(shown time.Time) {
	if turn.railAt.IsZero() {
		return
	}
	turn.railAt = time.Time{}
	turn.flushRest(shown)
	for range turn.users {
		turn.log.shown(veScrollbar, shown, nil, false)
	}
}

// 官网对话区的排版，单位为 CSS 像素
// chatLine 是正文行高，chatTurn 是一轮正文之外的高度与它到上一轮的间距，chatThoughts 是模型轮次收起的思考面板与间距，chatImage 是用户轮次中一个图片附件块与它到下一块的间距，chatPlaceholder 是点击后渲染出的回答占位与它到用户轮次的间距
// chatPadTop 是对话容器的上内边距，chatGap 是相邻两问之间的间距，chatCall 是函数调用块中函数响应的高度，chatLast 是最后一轮的下内边距，chatDisclaimer 是不在生成时对话末尾的提示
// chatChrome 是视口中对话容器之外的高度，chatColumn 与 chatMinColumn 是对话列的最大与最小宽度
// chatSides 是视口宽度中导航栏与运行设置面板，chatPadding 是一轮正文两侧的内边距，chatFont 是正文字号
const (
	chatLine        = 20
	chatTurn        = 77
	chatThoughts    = 84.5
	chatImage       = 131.5
	chatPlaceholder = 125
	chatPadTop      = 20
	chatGap         = 20
	chatCall        = 300
	chatLast        = 24
	chatDisclaimer  = 44
	chatChrome      = 186
	chatColumn      = 1000
	chatMinColumn   = 220
	chatSides       = 600
	chatPadding     = 48
	chatFont        = 14
)

// chatHeight 返回对话容器的高度：顶栏两行显示时（见 headerElements）再矮 headerStackedRow；调用方持有 mu
func (log *pageElements) chatHeight() float64 {
	if log.width-headerSides > headerStacked {
		return log.viewport - chatChrome
	}
	return log.viewport - chatChrome - headerStackedRow
}

// chatLines 返回 text 在对话区按正文字号与行宽折行的行数，每个换行另起一行；CJK 字符按全角宽度计
func (log *pageElements) chatLines(text string) int {
	if text == "" {
		return 0
	}
	// column 与 width 的单位为 1/720 像素：interGlyph 的 1/60 像素按 12px 计
	column := int(max(chatMinColumn, min(chatColumn, log.width-chatSides)-chatPadding) * 720)
	lines, width := 0, 0
	for _, char := range text {
		switch {
		case char == '\n':
			lines += max(1, (width+column-1)/column)
			width = 0
		case char >= 0x2E80:
			width += 720 * chatFont
		default:
			width += interGlyph(char) * chatFont
		}
	}
	return lines + max(1, (width+column-1)/column)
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

// done 在响应正文于 at 关闭后安排渲染各模型轮次的按钮与输入区并曝光，点击 Run 的回答再记录回答结束
func (turn *pageTurn) done(at time.Time) {
	log := turn.log
	log.mu.Lock()
	turn.ended = true
	render := at.Add(time.Duration(50+rand.IntN(10)) * time.Millisecond)
	if turn.block {
		// 函数调用块随回答结束渲染：官网现场响应结束到结束组曝光 161–207 ms，正文回答 40–94 ms
		render = at.Add(time.Duration(146+rand.IntN(18)) * time.Millisecond)
	}
	log.later(render, func() {
		scan := log.scan(render)
		shown := scanFrame(scan)
		turn.endShown = shown
		log.later(shown, func() { turn.showEnd(shown, scan.Equal(render)) })
	})
	if turn.rerun || turn.result {
		log.mu.Unlock()
		return
	}
	turn.closed = at
	turn.scheduleAnswered()
	log.mu.Unlock()
}

// showEnd 在回答结束组的扫描完成时刻 shown 曝光各模型轮次的按钮与输入区，prompt 表示这次扫描紧随渲染、没有被节流推迟；调用方持有 mu
func (turn *pageTurn) showEnd(shown time.Time, prompt bool) {
	log := turn.log
	log.answers++
	if turn.rerun && len(log.thoughts) > 0 {
		log.thoughts = log.thoughts[:len(log.thoughts)-1]
	}
	log.thoughts = append(log.thoughts, turn.thoughts)
	late := func(shown time.Time) {
		log.changed(shown.Add(10*time.Millisecond), func(late time.Time) { log.shown(veTurnLate, late, nil, false) })
	}
	if turn.result {
		for _, ve := range pageFunctionResultElements {
			log.shown(ve, shown, nil, false)
		}
		if turn.text {
			turn.showText(shown)
		}
		for _, ve := range pageRunElements {
			log.shown(ve, shown, nil, false)
		}
		log.shown(veRun, shown, modelDetail(turn.model), false)
		late(shown)
		return
	}
	if turn.call {
		for _, ve := range pageFunctionCallElements {
			log.shown(ve, shown, nil, false)
		}
		if turn.block {
			turn.showBlock(shown)
		}
		log.shown(veTurnLate, shown, nil, false)
		log.shown(veRun, shown, modelDetail(turn.model), false)
		return
	}
	answer := turn.answerBlock()
	top := max(answer.end+chatDisclaimer-log.chatHeight(), 0)
	for _, block := range turn.blocks {
		turn.showButtons(block, top, shown, true, true)
	}
	// split 表示回答以空正文 Part 结尾、正文段还没有曝光且回答结束组的扫描紧随渲染、正文还没有渲染完：这一段的 Rerun、正文按钮与输入区在下一次扫描中曝光，Run 先曝光，veTurnLate 再晚一次扫描
	split := turn.text && !turn.blanked.IsZero() && prompt
	turn.showButtons(answer, top, shown, false, !split)
	rest := func(shown time.Time) {
		if split {
			turn.showAt(answer.end, top, shown, veRerun)
		}
		if turn.text {
			turn.showText(shown)
		}
		// 空正文 Part 在上一段正文渲染之后到达时单独成为一段
		if !turn.blanked.IsZero() && turn.blanked.Sub(turn.texted) >= partRender {
			turn.showText(shown)
		}
		for _, ve := range pageRunElements {
			log.shown(ve, shown, nil, false)
		}
	}
	if split {
		turn.rest = func(shown time.Time) {
			rest(shown)
			turn.endRail(shown)
			late(shown)
		}
		log.changed(shown, func(shown time.Time) {
			// 同一次扫描中的轮次导航先执行，由它在曝光前带出这一段
			log.runPending(shown)
			turn.flushRest(shown)
		})
	} else {
		rest(shown)
		turn.endRail(shown)
	}
	log.shown(veRun, shown, modelDetail(turn.model), false)
	if !split {
		late(shown)
	}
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
	// veScrollbar 是对话区轮次导航中的一项，每个用户轮次一项，对话内容超出容器时显示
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
	// pricing 是模型面板该行中价格说明链接相对行上缘的位置，没有链接时为 0
	pricing float64
	// environment 表示模型带能力码 65（运行环境），模型面板 All 分类中该行带环境标记
	environment bool
	// height 是模型面板中该行的高度，card 是运行设置中该模型卡片的高度（CSS 像素）
	height, card float64
	// paid 表示模型在免费账户上需要付费（ListModels 下标 77 为 2）
	paid bool
	// chat 表示模型支持 generateContent 且具备 chat_model 能力（能力码 1）
	chat bool
	// temperature、maps 与 browse 表示运行设置面板列出温度滑块（能力码 62）、Grounding with Google Maps（58）与 URL context（13）开关，searchFixed 表示 Grounding with Google Search 固定开启（50）
	temperature, maps, browse, searchFixed bool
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
			model.temperature, model.maps, model.browse = slices.Contains(capabilities, 62), slices.Contains(capabilities, 58), slices.Contains(capabilities, 13)
			model.searchFixed = slices.Contains(capabilities, 50)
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
		model.height, model.card, model.pricing = modelLayout(details, model.environment)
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
