package aistudio

import (
	"encoding/json"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"
)

// 官网运行设置与模型面板中界面元素的 VE 编号
const (
	// veModelTab 是模型面板的分类页签
	veModelTab = 274388
	// veModelRow 是模型面板中的一行模型，veModelBadge、veModelInfo 与 veModelDocs 是该行的标记、说明与文档按钮
	veModelRow   = 274387
	veModelBadge = 358946
	veModelInfo  = 274385
	veModelDocs  = 274386
	// veGrounding 是工具中的 Grounding with Google Search 开关，veMaps 与 veBrowse 是 Grounding with Google Maps 与 URL context 开关
	veGrounding = 242417
	veMaps      = 329280
	veBrowse    = 249371
	// veAdvanced 是运行设置面板中 Advanced settings 的分组标题
	veAdvanced = 228155
	// veFunctions 是工具中的 Function calling 开关，veFunctionsEdit 是它的编辑按钮
	veFunctions     = 233241
	veFunctionsEdit = 233242
	// veSystemText 是系统指令面板中的输入框
	veSystemText = 324611
	// veModelEnvironment 与 veAgentPricing 是模型面板中带运行环境的模型一行的环境标记与价格链接，veModelPricing 是其余模型行的价格链接
	veModelEnvironment = 341307
	veAgentPricing     = 394642
	veModelPricing     = 394644
	// veSearchClear 是模型面板搜索框的清除按钮
	veSearchClear = 394638
)

// systemPanelElements 是打开系统指令面板时曝光并跟踪可见性的元素
var systemPanelElements = []int{324606, 324609, 324610, veSystemText}

// allTab 是模型面板中列出全部模型的分类
const allTab = "All"

// modelTabs 是模型面板按官网顺序排列的分类页签
var modelTabs = []string{"alt_view", allTab, "Featured", "Gemini", "Live", "Images", "Video", "Audio", "Music", "Agents", "Gemma"}

// 官网模型面板 All 分类与运行设置面板的布局，单位为 CSS 像素
const (
	// panelTop 是模型列表在视口中的上缘，panelBottom 是列表下缘到视口底部的距离，panelGap 是相邻两行的间距
	panelTop    = 211
	panelBottom = 26
	panelGap    = 17
	// rowButtonTop 与 rowButtonSize 是一行中标记、说明与文档按钮相对行上缘的位置与边长
	rowButtonTop  = 20
	rowButtonSize = 28
	// veVisibleSize 是官网 VE 记录器把元素记为可见时它与视口相交部分的最小宽高
	veVisibleSize = 10
)

// categoryCards 是新对话页在页面模型没有入门卡片系列时列出的各分类卡片
var categoryCards = []string{"Featured", "Gemini", "Images", "Video", "Audio", "Live"}

// showCategories 在 at 曝光新对话页的各分类卡片；调用方持有 mu
func (log *pageElements) showCategories(at time.Time) {
	for _, name := range categoryCards {
		log.shown(veModelTab, at, []any{nil, []any{nil, nil, name}}, false)
	}
}

// inView 判断上缘为 top、高为 height 的元素与视口相交的高度达到官网 VE 记录器记为可见的大小
func (log *pageElements) inView(top, height float64) bool {
	return min(top+height, log.viewport)-max(top, 0) >= veVisibleSize
}

// panelRow 是模型面板当前分类列出的一行：model 为 ListModels 中的下标，elements 为该行各元素的曝光序号、VE 与是否还没有进入视口（1 为没有）
type panelRow struct {
	model    int
	elements [][3]int
}

// rowLinks 是一个模型行第一次渲染时随行曝光的链接与标记：seq 为那次行曝光的序号，children 各带是否还没有进入视口；面板换分类后行内元素保留，进入视口时仍记在那次曝光下
type rowLinks struct {
	seq      int
	children []veElement
}

// listTops 返回 rows 各行相对列表顶部的上缘与列表总高
func (log *pageElements) listTops(rows []panelRow) ([]float64, float64) {
	tops := make([]float64, len(rows))
	var offset float64
	for index, row := range rows {
		tops[index] = offset
		offset += log.rowHeight(log.models[row.model]) + panelGap
	}
	return tops, max(offset-panelGap, 0)
}

// listHeight 返回模型列表在视口中的高度
func (log *pageElements) listHeight() float64 {
	return log.viewport - panelTop - panelBottom
}

// clampScroll 返回列表总高为 total 时 scroll 在可滚动范围内的值
func (log *pageElements) clampScroll(scroll, total float64) float64 {
	return max(min(scroll, total-log.listHeight()), 0)
}

// rowsInView 记录搜索框按钮、分类页签与 log.listed 中在列表滚到 log.listScroll 后进入视口的元素在 seen 可见，每个元素一次，按行与行内元素的顺序；调用方持有 mu
func (log *pageElements) rowsInView(seen time.Time) {
	for _, item := range log.tabs {
		log.visible(item[0], seen, [2]int{0, item[1]})
	}
	log.tabs = nil
	tops, _ := log.listTops(log.listed)
	for index, row := range log.listed {
		model := log.models[row.model]
		inView := func(ve int) bool {
			offset, height := log.listedBox(model, ve)
			return log.inView(panelTop+tops[index]-log.listScroll+offset, height)
		}
		for number, item := range row.elements {
			var items [][2]int
			if item[2] == 1 && inView(item[1]) {
				row.elements[number][2] = 0
				items = append(items, [2]int{0, item[1]})
			}
			// 行进入视口后，行内还没有进入视口的链接与标记随之进入视口：属于这次行曝光时与行合为一条，属于之前分类中的行曝光时另记一条
			var children [][2]int
			links := log.links[model.name]
			if item[1] == veModelRow && row.elements[number][2] == 0 && links != nil {
				for child, element := range links.children {
					if element.tracked && inView(element.ve) {
						links.children[child].tracked = false
						children = append(children, [2]int{child + 1, element.ve})
					}
				}
			}
			if links != nil && links.seq == item[0] {
				items, children = append(items, children...), nil
			}
			if len(items) > 0 {
				log.visible(item[0], seen, items...)
			}
			if len(children) > 0 {
				log.visible(links.seq, seen, children...)
			}
		}
	}
}

// showRow 在 at 曝光模型面板当前分类中 ListModels 下标为 index 的一行，seen 判断行内元素是否已在视口内；行第一次渲染时带上属于它的链接与标记；调用方持有 mu
func (log *pageElements) showRow(at time.Time, index int, seen func(ve int) bool) panelRow {
	model := log.models[index]
	row := panelRow{model: index}
	var links *rowLinks
	if _, rendered := log.rows[model.name]; !rendered {
		links = &rowLinks{}
		switch {
		case model.environment:
			links.children = []veElement{{ve: veModelEnvironment, detail: append(make([]any, 22), []any{2, model.name})}, {ve: veAgentPricing, detail: rowDetail(log.listing, model.name)}}
		case model.pricing > 0:
			links.children = []veElement{{ve: veModelPricing}}
		}
		for child := range links.children {
			links.children[child].tracked = !seen(links.children[child].ve)
		}
	}
	for _, ve := range rowElements(model) {
		waiting, children := !seen(ve), []veElement(nil)
		if ve == veModelRow && links != nil {
			children = links.children
		}
		seq := log.expose(at, waiting, veElement{ve: ve, detail: rowElementDetail(ve, log.listing, model.name)}, children...)
		flag := 0
		if waiting {
			flag = 1
		}
		row.elements = append(row.elements, [3]int{seq, ve, flag})
		if ve == veModelRow {
			log.rows[model.name] = seq
			if links != nil {
				links.seq = seq
				log.links[model.name] = links
			}
		}
	}
	return row
}

// rowHeight 返回模型面板中 model 一行的高度（CSS 像素）：深色主题下运行环境标记带上下边框，带运行环境的行随之增高
func (log *pageElements) rowHeight(model catalogModel) float64 {
	if model.environment && log.dark {
		return model.height + 2*agentMarkBorder
	}
	return model.height
}

// listedBox 返回模型面板中 model 一行内 ve 元素相对行上缘的偏移与高度（CSS 像素）
func (log *pageElements) listedBox(model catalogModel, ve int) (float64, float64) {
	switch ve {
	case veModelRow:
		return 0, log.rowHeight(model)
	case veModelEnvironment:
		return model.height - agentMarkBottom, agentMarkHeight + log.rowHeight(model) - model.height
	case veAgentPricing:
		return log.rowHeight(model) - rowPadding - rowLine, rowLine
	case veModelPricing:
		return model.pricing, rowLine
	}
	return rowButtonTop, rowButtonSize
}

// settingsTops 是页面模型卡片高 settingsCardHeight、系统指令为空、Grounding with Google Search 打开且列出 Google Maps 与 URL context 开关时运行设置面板中各元素在视口中的上缘与高度
var settingsTops = map[int][2]float64{
	veSelector: {60, settingsCardHeight}, veSystem: {194, systemCardHeight}, veLevel: {335, 24}, 228153: {444, 32}, 228152: {449.1, 21.7}, 228154: {488, 21.7},
	veFunctionsEdit: {521.7, 32}, veFunctions: {526.8, 21.7}, veGrounding: {574.3, 21.7}, veMaps: {616.7, 21.7}, veBrowse: {658.3, 21.7}, veAdvanced: {721, 36},
}

// 官网运行设置面板中随页面模型与设置变化的高度，单位为 CSS 像素
const (
	// settingsCardHeight 是两行说明的模型卡片高度，systemCardHeight 是系统指令为空时的系统指令卡片高度
	settingsCardHeight = 101
	systemCardHeight   = 81
	// systemCardBase、systemLine、systemWidth 与 systemLines 是系统指令卡片中正文之外的高度、正文行高、行宽与最多显示的行数
	systemCardBase = 45
	systemLine     = 18
	systemWidth    = 244
	systemLines    = 4
	// temperatureRow 是模型带温度滑块时系统指令卡片之后多出的高度
	temperatureRow = 88
	// searchSourceAbove 与 searchSource 是 Grounding with Google Search 打开时开关之上与之下多出的来源一行
	searchSourceAbove = 8.6
	searchSource      = 17.3
	// mapsRow 与 browseRow 是 Google Maps 与 URL context 开关各占的高度
	mapsRow   = 41.6
	browseRow = 37.7
)

// pageCatalogModel 返回页面模型在 ListModels 中的条目，没有时为两行说明、列出全部工具开关的模型；调用方持有 mu
func (log *pageElements) pageCatalogModel() catalogModel {
	if index := slices.IndexFunc(log.models, func(item catalogModel) bool { return item.name == log.model }); index >= 0 {
		return log.models[index]
	}
	return catalogModel{card: settingsCardHeight, maps: true, browse: true}
}

// settingsInView 判断运行设置面板中的 ve 元素在视口内，不在运行设置面板中的元素都在视口内；调用方持有 mu
func (log *pageElements) settingsInView(ve int) bool {
	top, height, ok := log.settingsBox(ve)
	return !ok || log.inView(top, height)
}

// settingsBox 返回运行设置面板中 ve 元素在视口中的上缘与高度，不在面板中时 ok 为 false：模型卡片与系统指令卡片按说明与正文行数增高，带温度滑块的模型其后下移，Grounding with Google Search 关闭时来源一行收起，没有的工具开关不占位；调用方持有 mu
func (log *pageElements) settingsBox(ve int) (top, height float64, ok bool) {
	box, ok := settingsTops[ve]
	if !ok {
		return 0, 0, false
	}
	model := log.pageCatalogModel()
	if ve == veSelector {
		return box[0], model.card, true
	}
	top = box[0] + model.card - settingsCardHeight
	system := float64(systemCardHeight)
	if log.instructions != "" {
		system = systemCardBase + float64(min(interLines(log.instructions, systemWidth), systemLines)*systemLine)
	}
	if ve == veSystem {
		return top, system, true
	}
	top += system - systemCardHeight
	if model.temperature {
		top += temperatureRow
	}
	order := slices.Index(pageMainElements, ve)
	if log.groundingOff && !model.searchFixed {
		switch {
		case ve == veGrounding:
			top -= searchSourceAbove
		case order > slices.Index(pageMainElements, veGrounding):
			top -= searchSource
		}
	}
	if !model.maps && order > slices.Index(pageMainElements, veMaps) {
		top -= mapsRow
	}
	if !model.browse && order > slices.Index(pageMainElements, veBrowse) {
		top -= browseRow
	}
	return top, box[1], true
}

// featuredTab 是打开模型面板时选中的分类
const featuredTab = 10

// 官网在一次点击后渲染并曝光新元素的间隔：打开模型面板、切换到 All 分类、选中一行后关闭面板、打开系统指令面板
const (
	selectorRender = 150 * time.Millisecond
	allRender      = 340 * time.Millisecond
	pickedRender   = 380 * time.Millisecond
	systemRender   = 100 * time.Millisecond
)

// hoverLead 是指针移到面板中的按钮上、其中元素进入视口到点击它的间隔
const hoverLead = 170 * time.Millisecond

// rowDetail 返回模型面板中 tab 分类下 model 一行的元素参数
func rowDetail(tab string, model string) []any {
	return []any{nil, []any{nil, nil, tab, model}}
}

// featuredModel 判断 model 在页面 ListModels 中属于模型面板打开时的分类
func (log *pageElements) featuredModel(model string) bool {
	log.mu.Lock()
	defer log.mu.Unlock()
	index := slices.IndexFunc(log.models, func(item catalogModel) bool { return item.name == model })
	return index >= 0 && slices.Contains(log.models[index].categories, featuredTab)
}

// listedModel 判断 model 在页面 ListModels 中，模型面板的 All 分类列出它
func (log *pageElements) listedModel(model string) bool {
	log.mu.Lock()
	defer log.mu.Unlock()
	return slices.ContainsFunc(log.models, func(item catalogModel) bool { return item.name == model })
}

// pageLevel 返回页面换成 model 之后思考档位下拉框的值：model 与页面模型相同或不在 ListModels 中时为当前值，否则为 model 的默认档位
func (log *pageElements) pageLevel(model string) int64 {
	log.mu.Lock()
	defer log.mu.Unlock()
	if model == log.model {
		return log.level
	}
	index := slices.IndexFunc(log.models, func(item catalogModel) bool { return item.name == model })
	if index < 0 {
		return log.level
	}
	return log.models[index].level
}

// rowElements 返回模型面板中 model 一行的元素：行、标记、说明，有文档链接时再加文档按钮
func rowElements(model catalogModel) []int {
	if model.docs {
		return []int{veModelRow, veModelBadge, veModelInfo, veModelDocs}
	}
	return []int{veModelRow, veModelBadge, veModelInfo}
}

// rowElementDetail 返回模型面板中 tab 分类下 model 一行中 ve 元素的参数
func rowElementDetail(ve int, tab string, model string) []any {
	if ve == veModelBadge {
		return []any{nil, []any{nil, nil, tab, model, nil, 1}}
	}
	return rowDetail(tab, model)
}

// openSelector 记录在 at 点击模型选择卡片，随后曝光搜索框按钮、各分类页签与 Featured 分类模型行，列表把页面模型所在的行滚到中央
// 面板展开时元素还没有进入视口；页面保留展开过的面板，再次打开时只重新曝光换过分类的模型行
func (log *pageElements) openSelector(at time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.runPending(at)
	log.clicked(log.exposed[veSelector], veSelector, nil, at)
	shown := at.Add(selectorRender)
	log.later(shown, func() {
		if log.listing == "" {
			log.tabs = append(log.tabs, [2]int{log.shown(veSearchClear, shown, nil, true), veSearchClear})
			for _, name := range modelTabs {
				seq := log.shown(veModelTab, shown, []any{nil, []any{nil, nil, name}}, true)
				log.tabs = append(log.tabs, [2]int{seq, veModelTab})
				if name == allTab {
					log.allTab = seq
				}
			}
		}
		if log.listing == "" {
			log.listing = strconv.Itoa(featuredTab)
			log.listed = nil
			for index, model := range log.models {
				if slices.Contains(model.categories, featuredTab) {
					log.listed = append(log.listed, log.showRow(shown, index, func(int) bool { return false }))
				}
			}
		}
		tops, total := log.listTops(log.listed)
		log.listScroll = 0
		if selected := slices.IndexFunc(log.listed, func(row panelRow) bool { return log.models[row.model].name == log.model }); selected >= 0 {
			log.listScroll = log.clampScroll(tops[selected]+log.rowHeight(log.models[log.listed[selected].model])/2-log.listHeight()/2, total)
		}
		if log.levelChanged {
			log.shown(veLevel, shown, levelDetail(log.level), false)
			log.levelChanged = false
		}
	})
}

// openAll 记录在 at 点击模型面板 All 页签：已在 All 分类时列表不变，否则列表回到顶部，随后按 ListModels 顺序曝光全部模型行，同一次扫描中打开面板时跟踪的页签进入视口
func (log *pageElements) openAll(at time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.runPending(at)
	log.clicked(log.allTab, veModelTab, veData{detail: []any{nil, []any{nil, nil, allTab}}}, at)
	if log.listing == allTab {
		return
	}
	shown := at.Add(allRender)
	log.later(shown, func() {
		log.listing, log.listScroll = allTab, 0
		top := float64(panelTop)
		log.listed = nil
		for index, model := range log.models {
			log.listed = append(log.listed, log.showRow(shown, index, func(ve int) bool {
				offset, height := log.listedBox(model, ve)
				return log.inView(top+offset, height)
			}))
			top += log.rowHeight(model) + panelGap
		}
		visible := shown.Add(tabsVisible)
		log.after(visible, func() {
			for _, item := range log.tabs {
				log.visible(item[0], visible, [2]int{0, item[1]})
			}
			log.tabs = nil
		})
	})
}

// tabsVisible 是模型面板换到 All 分类的扫描曝光新列表到打开面板时跟踪的页签进入视口的间隔
const tabsVisible = 15 * time.Millisecond

// pickModel 记录模型行滚入列表后的可见性（seen）与点击（at），目标行超出视口时列表把它滚到中央
// 点击后切换页面模型与默认思考档位
// 面板关闭后重新曝光入门卡片（无系列为分类卡片，免费账户选付费模型为付费提示与画廊示例卡片）、Run、变化的档位框与新出现的工具开关
func (log *pageElements) pickModel(seen, at time.Time, model string) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.runPending(seen)
	if target := slices.IndexFunc(log.listed, func(row panelRow) bool { return log.models[row.model].name == model }); target >= 0 {
		tops, total := log.listTops(log.listed)
		height := log.rowHeight(log.models[log.listed[target].model])
		if top := panelTop + tops[target] - log.listScroll; top < 0 || top+height > log.viewport {
			log.listScroll = log.clampScroll(tops[target]+height/2-log.listHeight()/2, total)
		}
	}
	log.rowsInView(seen)
	log.clicked(log.rows[model], veModelRow, veData{detail: rowDetail(log.listing, model)}, at)
	before := log.pageCatalogModel()
	log.model = model
	previous := log.level
	log.level = 0
	if index := slices.IndexFunc(log.models, func(item catalogModel) bool { return item.name == model }); index >= 0 {
		log.level = log.models[index].level
	}
	shown := at.Add(pickedRender)
	log.later(shown, func() {
		log.series = modelSeries(log.allSeries, model)
		log.galleryCardsShown = false
		switch {
		case log.series != nil && !log.paidNotice():
			log.cards = true
			log.renderCards(shown, model)
		case log.series != nil && log.series.GalleryTag != "":
			// 付费提示之外照常列出系列引用的画廊示例卡片
			log.showZeroState(shown)
			log.cards = true
			if len(log.galleryApplets) > 0 {
				log.showGalleryCards(shown)
			} else {
				log.ensureGalleryLocked()
			}
		default:
			log.showZeroState(shown)
		}
		log.shown(veRun, shown, modelDetail(model), false)
		if log.level != 0 && log.level != previous {
			log.shown(veLevel, shown, levelDetail(log.level), false)
		}
		// 新模型带有上一个模型没有的工具开关时开关随之渲染
		after := log.pageCatalogModel()
		for _, toggle := range []struct {
			ve       int
			was, now bool
		}{{veMaps, before.maps, after.maps}, {veBrowse, before.browse, after.browse}} {
			if toggle.now && !toggle.was {
				log.shown(toggle.ve, shown, nil, !log.settingsInView(toggle.ve))
			}
		}
	})
}

// changeLevel 记录在 at 从思考档位下拉框选中目录编号 level 的档位
func (log *pageElements) changeLevel(at time.Time, level int64) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.runPending(at)
	log.record(at, func(seq int) []any {
		action := append([]any{veLevel, nil, 3}, make([]any, 10)...)
		action = append(action, []any{[]any{veLevel, veData{detail: levelDetail(level)}}}, []any{veData{at: at.UnixMilli()}})
		return []any{log.ref(seq), nil, nil, action, nil, nil, nil, nil, []any{}}
	})
	log.level = level
	log.levelChanged = true
}

// openSystem 记录在 at 点击系统指令卡片，系统指令面板随后曝光，滑入后各元素进入视口
func (log *pageElements) openSystem(at time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.runPending(at)
	log.clicked(log.exposed[veSystem], veSystem, veData{detail: systemDetail}, at)
	shown := at.Add(systemRender)
	log.later(shown, func() {
		for _, ve := range systemPanelElements {
			log.shown(ve, shown, nil, true)
		}
	})
	seen := shown.Add(veThrottle + 100*time.Millisecond)
	log.later(seen, func() {
		for _, ve := range systemPanelElements {
			log.visible(log.exposed[ve], seen, [2]int{0, ve})
		}
	})
}

// editSystem 记录在 at 点击系统指令输入框并写入 text
func (log *pageElements) editSystem(at time.Time, text string) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	log.runPending(at)
	log.clicked(log.exposed[veSystemText], veSystemText, nil, at)
	log.instructions = text
}

// dialogRender 返回官网点击按钮后弹出的对话框渲染并曝光其中元素的间隔
func dialogRender() time.Duration {
	return time.Duration(70+rand.IntN(160)) * time.Millisecond
}

// openDeclarations 记录在 at 点击 Function calling 的编辑按钮，函数声明编辑框随后曝光
func (log *pageElements) openDeclarations(at time.Time) {
	log.toggle(at, veFunctionsEdit)
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.closed {
		return
	}
	shown := at.Add(dialogRender())
	log.later(shown, func() {
		for _, ve := range declarationsElements {
			log.shown(ve, shown, nil, false)
		}
	})
}

// editDeclarations 在点击函数声明编辑框后请求其中代码的字体
func (log *pageElements) editDeclarations(time.Time) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if !log.closed {
		log.rendered(pageRenderCode, nil)
	}
}

// toggle 记录在 at 点击 ve 处的开关或按钮
func (log *pageElements) toggle(at time.Time, ve int) {
	log.mu.Lock()
	defer log.mu.Unlock()
	if !log.closed {
		log.runPending(at)
		log.clicked(log.exposed[ve], ve, nil, at)
		if ve == veGrounding {
			log.groundingOff = !log.groundingOff
		}
	}
}

// interGlyphs 是官网 12px Inter 中 ASCII 可见字符的宽度，单位为 Firefox 的 1/60 像素，下标为字符码减 32
var interGlyphs = [95]uint16{
	203, 207, 335, 456, 462, 707, 464, 216, 263, 263, 361, 476, 207, 331, 207, 259,
	454, 293, 439, 445, 465, 427, 446, 407, 445, 446, 207, 217, 476, 476, 476, 368,
	695, 497, 471, 526, 520, 433, 425, 537, 535, 193, 411, 484, 407, 650, 542, 551,
	460, 551, 463, 462, 465, 536, 497, 709, 491, 489, 453, 263, 259, 263, 339, 328,
	232, 404, 441, 411, 441, 420, 266, 442, 426, 174, 174, 395, 174, 631, 425, 432,
	441, 441, 271, 380, 236, 426, 405, 589, 393, 405, 398, 307, 239, 307, 476,
}

// interSymbols 是官网模型说明中出现的其余字符在 12px Inter 中的宽度，单位为 1/60 像素
var interSymbols = map[rune]uint16{'•': 405, '—': 720, '–': 360, '’': 188, '…': 622, 'é': 420}

// interWidth 返回 text 以 12px Inter 排版的宽度，单位为像素，未列出的字符按小写字母的平均宽度计
func interWidth(text string) float64 {
	var total int
	for _, char := range text {
		total += interGlyph(char)
	}
	return float64(total) / 60
}

// interGlyph 返回 char 以 12px Inter 排版的宽度，单位为 Firefox 的 1/60 像素
func interGlyph(char rune) int {
	if char >= 32 && char < 127 {
		return int(interGlyphs[char-32])
	}
	if width, ok := interSymbols[char]; ok {
		return int(width)
	}
	return 420
}

// interLines 返回 text 在宽 width 的行框中以 12px Inter 按空格折行的行数
func interLines(text string, width float64) int {
	lines, line := 1, 0.0
	space := interWidth(" ")
	for index, word := range strings.Split(text, " ") {
		size := interWidth(word)
		switch {
		case index == 0:
			line = size
		case line+space+size > width:
			lines++
			line = size
		default:
			line += space + size
		}
	}
	return lines
}

// 官网模型面板一行与运行设置模型卡片的排版，单位为 CSS 像素
const (
	// rowHeader 为标题区高，rowPadding 为详情下留白，rowItemGap 为项间距，rowLine/rowText 为行高与行宽
	rowHeader  = 64
	rowPadding = 12
	rowItemGap = 8
	rowLine    = 16
	rowText    = 458
	// agentRow 是带运行环境的模型一行在详情列表之后的所选模型与价格两栏，agentMarkBottom 与 agentMarkHeight 是浅色主题下其中环境标记距行下缘的距离与高度，agentMarkBorder 是深色主题下标记的边框宽度
	agentRow        = 8 + 45 + 8 + 16
	agentMarkBottom = 56
	agentMarkHeight = 20
	agentMarkBorder = 1
	// cardBase 是模型卡片中说明之外的高度，cardLine、cardText 与 cardLines 是说明的行高、行宽与最多显示的行数
	cardBase  = 65
	cardLine  = 18
	cardText  = 227
	cardLines = 3
)

// modelLayout 按 ListModels 模型说明字段（0-based 下标 38）计算面板行高与设置卡片高度（CSS 像素）
// 详情依次取 details[18] 停用通知、details[14] 别名、details[9] 说明、details[0] 价格（带链接加 Learn more）与 details[19] 发布日期
// environment 为真时不列价格，改计所选模型与价格两栏高度（agentRow）；第三个返回值是价格说明链接相对行上缘的位置，没有链接时为 0
func modelLayout(details []json.RawMessage, environment bool) (float64, float64, float64) {
	field := func(index int) string {
		var text string
		if len(details) > index {
			_ = json.Unmarshal(details[index], &text)
		}
		return text
	}
	var items []int
	if notice := field(18); notice != "" {
		items = append(items, interLines(notice, rowText))
	}
	if alias := field(14); alias != "" {
		items = append(items, interLines(alias, rowText))
	}
	description := field(9)
	if description != "" {
		items = append(items, interLines(description, rowText))
	}
	priced := -1
	var pricing []json.RawMessage
	if !environment && len(details) > 0 && json.Unmarshal(details[0], &pricing) == nil {
		var note, link string
		if len(pricing) > 4 && json.Unmarshal(pricing[3], &note) == nil && note != "" {
			if json.Unmarshal(pricing[4], &link) == nil && link != "" {
				note += " Learn more"
				priced = len(items)
			}
			items = append(items, interLines(note, rowText))
		} else {
			tiers := 0
			for _, side := range pricing[:min(len(pricing), 2)] {
				var groups [][]json.RawMessage
				if json.Unmarshal(side, &groups) == nil && len(groups) > 0 {
					tiers = max(tiers, len(groups[0]))
				}
			}
			for range tiers {
				items = append(items, 1)
			}
		}
	}
	var released []string
	if len(details) > 19 && json.Unmarshal(details[19], &released) == nil && len(released) > 0 {
		items = append(items, 1)
	}
	height, link := float64(rowHeader+rowPadding), 0.0
	for index, lines := range items {
		if index > 0 {
			height += rowItemGap
		}
		if index == priced {
			link = height - rowPadding
		}
		height += float64(lines * rowLine)
	}
	if environment {
		height += agentRow
	}
	card := float64(cardBase)
	if description != "" {
		card += float64(min(interLines(description, cardText), cardLines) * cardLine)
	}
	return height, card, link
}
