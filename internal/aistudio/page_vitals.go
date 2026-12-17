package aistudio

import (
	"math/rand/v2"
	"sync"
	"time"
)

const (
	// pageVitalsSource 是官网页面 web vitals logger 的 log source
	pageVitalsSource = 1957
	// pageCountersSource 是官网 clearcut 传输为 web vitals logger 上报发送计数的 log source
	pageCountersSource = 2584
	// pageVitalsInterval 是官网 web vitals logger 从 load 事件结束起发出积攒记录的周期
	pageVitalsInterval = 30 * time.Second
	// pageCountersDelay 是官网 clearcut 传输从计数窗口内第一次记录到发出计数上报的延迟
	pageCountersDelay = 60 * time.Second
	// pageApplication 是官网页面应用名
	pageApplication = "alkali-makersuite"
	// pageRoute 是官网新对话页的路由
	pageRoute = "prompts/new_chat"
	// pageLCPSelector 是官网新对话页显示 Cookie 提示条时最大内容绘制元素的选择器
	pageLCPSelector = "#glue-cookie-notification-bar-1>p.glue-cookie-notification-bar__text"
	// pageMessageLCPSelector 是官网新对话页没有 Cookie 提示条时最大内容绘制元素的选择器
	pageMessageLCPSelector = "div.main-content-container>div.incognito-container.ng-star-inserted>p.message"
)

// pageVitalsState 描述本次页面载入的可见状态与资源缓存命中情况
type pageVitalsState struct {
	cookieBar bool
	warmCache bool
}

// pageRouteTimes 是官网会话现场中点 New chat 后路由切换的耗时（毫秒）
var pageRouteTimes = []int{10, 19, 36, 210}

// pageVitals 是一次页面载入的官网 web vitals 上报（1957/2584）
// mu 保护 timer、closed、loaded、routes、seq、counter、window、logged 与 payload 变更
// 锁序：mu -> session.mu / bgMu
type pageVitals struct {
	send      func(clearcutShape, []byte)
	telemetry pageTelemetry
	locale    string
	zone      *time.Location
	// origin 是页面导航开始的时刻，2584 的时间窗口以它为零点
	origin time.Time
	// payload 是载入记录的 1957 载荷字段，按 0-based JSPB 下标存放
	payload []any

	mu       sync.Mutex
	timer    *time.Timer
	lastTick time.Time
	closed   bool
	// loaded 表示载入记录还没有发出
	loaded bool
	// routes 是积攒的路由切换记录
	routes []any
	// seq 是已记录的 1957 事件数
	seq int
	// counter 是计数上报的定时器，计数窗口没有记录时为 nil，window 是计数窗口的起点（以导航开始为零点的毫秒数），logged 是窗口内的记录数
	counter *time.Timer
	window  int64
	logged  int
}

// navigationInt 返回导航计时中的整数毫秒值
func navigationInt(navigation map[string]any, name string) int {
	value, _ := navigation[name].(int)
	return value
}

// newPageVitalsState 按 BotGuard 同一份导航计时建立页面载入的 web vitals 上报并安排发送
// state.cookieBar 为假时 LCP 选择器取主体消息文字；state.warmCache 为真时资源耗时取缓存命中范围
// 首次内容绘制取 domInteractive 到 domComplete 之间官网现场区段，资源统计按类别与耗时范围抽样
func newPageVitalsState(send func(clearcutShape, []byte), telemetry pageTelemetry, locale string, zone *time.Location, origin time.Time, navigation map[string]any, path string, state pageVitalsState) *pageVitals {
	nav := func(name string) int { return navigationInt(navigation, name) }
	interactive, complete := nav("domInteractive"), nav("domComplete")
	paint := interactive + int(float64(complete-interactive)*(0.15+0.35*rand.Float64()))
	firstByte := nav("responseStart")
	lookup, connect, connected := nav("domainLookupStart"), nav("connectStart"), nav("connectEnd")
	selector := pageMessageLCPSelector
	if state.cookieBar {
		selector = pageLCPSelector
	}
	scripts := 20 + rand.IntN(6)
	resources := []any{1, 200 + rand.IntN(100), nil, nil, 9 + rand.IntN(2), 800 + rand.IntN(150), 6, 1300 + rand.IntN(1600), scripts, 1400 + rand.IntN(250)}
	if state.warmCache {
		resources = []any{1, 20 + rand.IntN(60), nil, nil, 10 + rand.IntN(2), 20 + rand.IntN(120), 6, 30 + rand.IntN(180), scripts, 60 + rand.IntN(320)}
	}
	payload := make([]any, 18)
	payload[4] = []any{nil, nil, "aistudio.google.com", pageApplication + "-" + pageRoute, pageApplication, path, nil, 3, pageVitalsID(time.Now()), telemetry.bundle, 1}
	payload[7] = []any{1, nav("startTime"), nav("fetchStart"), lookup, nav("domainLookupEnd"), connect, connected, nav("requestStart"), firstByte, nav("responseEnd"), interactive, complete, nav("loadEventStart"), nav("loadEventEnd")}
	payload[8] = []any{nil, paint, nil, paint, firstByte}
	payload[9] = resources
	payload[10] = []any{nil, paint}
	payload[12] = []any{[]any{[]any{"", pageRoute, 1100 + rand.IntN(500)}}}
	payload[13] = []any{
		nil, []any{paint, firstByte, paint - firstByte}, nil,
		[]any{paint, selector, nil, firstByte, 0, 0, paint - firstByte},
		[]any{firstByte, lookup, connect - lookup, connected - connect, firstByte - connected},
	}
	payload[17] = telemetry.sampling
	vitals := &pageVitals{send: send, telemetry: telemetry, locale: locale, zone: zone, origin: origin, payload: payload, loaded: true}
	at := origin.Add(time.Duration(nav("loadEventEnd"))*time.Millisecond + pageVitalsInterval + time.Duration(5+rand.IntN(15))*time.Millisecond)
	vitals.timer = time.AfterFunc(time.Until(at), vitals.tick)
	return vitals
}

// pageVitalsID 返回官网 web vitals logger 的页面实例编号：当前毫秒数与一个随机小数的 36 进制拼接
func pageVitalsID(now time.Time) string {
	const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
	var prefix []byte
	for value := uint64(now.UnixMilli()); value > 0; value /= 36 {
		prefix = append([]byte{digits[value%36]}, prefix...)
	}
	fraction := make([]byte, 10+rand.IntN(2))
	for index := range fraction {
		fraction[index] = digits[rand.IntN(36)]
	}
	return string(prefix) + string(fraction)
}

// setCookieBar 在载入记录发出前按 Cookie 提示条是否显示更新 LCP 选择器
func (vitals *pageVitals) setCookieBar(visible bool) {
	if vitals == nil {
		return
	}
	vitals.mu.Lock()
	defer vitals.mu.Unlock()
	if vitals.closed || !vitals.loaded {
		return
	}
	selector := pageMessageLCPSelector
	if visible {
		selector = pageLCPSelector
	}
	vitals.payload[13].([]any)[3].([]any)[1] = selector
}

// tick 发出积攒的记录；仍有待发记录时按原周期续排，否则停表待新路由切换按原相位补排
func (vitals *pageVitals) tick() {
	vitals.mu.Lock()
	defer vitals.mu.Unlock()
	if vitals.closed {
		return
	}
	now := time.Now()
	vitals.flush(now)
	vitals.lastTick = now
	if vitals.loaded || len(vitals.routes) > 0 {
		vitals.timer = time.AfterFunc(pageVitalsInterval+time.Duration(rand.IntN(7))*time.Millisecond, vitals.tick)
		return
	}
	vitals.timer = nil
}

// route 记录页面内路由切换到新对话页：官网点 New chat 后 Angular 路由从开始到结束的耗时，按原 30s 周期相位发出
func (vitals *pageVitals) route() {
	vitals.mu.Lock()
	defer vitals.mu.Unlock()
	if vitals.closed {
		return
	}
	took := pageRouteTimes[rand.IntN(len(pageRouteTimes))]
	vitals.routes = append(vitals.routes, []any{pageRoute, pageRoute, took + rand.IntN(took/5+1)})
	if vitals.timer == nil {
		delay := pageVitalsInterval
		if !vitals.lastTick.IsZero() {
			if elapsed := time.Since(vitals.lastTick); elapsed >= 0 {
				delay = pageVitalsInterval - elapsed%pageVitalsInterval
			}
		}
		vitals.timer = time.AfterFunc(delay+time.Duration(rand.IntN(7))*time.Millisecond, vitals.tick)
	}
}

// flush 以 sendBeacon 发出积攒的记录并为它计数，没有记录时不发；调用方持有 mu
func (vitals *pageVitals) flush(now time.Time) {
	var payload []any
	switch {
	case vitals.loaded:
		payload = vitals.payload
		vitals.loaded = false
	case len(vitals.routes) > 0:
		payload = make([]any, 18)
		payload[4] = vitals.payload[4]
		payload[12] = []any{vitals.routes}
		payload[17] = vitals.telemetry.sampling
		vitals.routes = nil
	default:
		return
	}
	vitals.seq++
	vitals.send(clearcutBeacon, vitals.body(payload, vitals.seq, now))
	if vitals.counter == nil {
		if vitals.seq == 1 {
			vitals.window = now.Sub(vitals.origin).Milliseconds()
		}
		vitals.counter = time.AfterFunc(pageCountersDelay, vitals.count)
	}
	vitals.logged++
}

// body 编码第 seq 个 1957 事件为 payload 的上报
func (vitals *pageVitals) body(payload []any, seq int, now time.Time) []byte {
	encoded, _ := scriptJSON(payload)
	event := clearcutEvent(21, now, vitals.zone, encoded)
	event[15] = []any{nil, []any{vitals.telemetry.token}}
	event[20] = seq
	request := make([]any, 18)
	request[0] = clearcutClient(vitals.locale, vitals.telemetry.label, 3)
	request[1] = pageVitalsSource
	request[2] = []any{event}
	request[3] = now.UnixMilli()
	request[17] = []any{[]any{nil, []any{nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, vitals.telemetry.client}}, 9}
	body, _ := scriptJSON(request)
	return []byte(body)
}

// count 是 2584 计数定时器回调，发出当前窗口计数
func (vitals *pageVitals) count() {
	vitals.mu.Lock()
	defer vitals.mu.Unlock()
	if !vitals.closed {
		vitals.sendCounters(time.Now())
	}
}

// sendCounters 发出计数窗口到 now 的 2584 计数并开始下一个窗口；调用方持有 mu
func (vitals *pageVitals) sendCounters(now time.Time) {
	end := now.Sub(vitals.origin).Milliseconds()
	vitals.send(clearcutPlain, vitals.countersBody(vitals.window, vitals.logged, now))
	vitals.window, vitals.logged = end, 0
	vitals.counter.Stop()
	vitals.counter = nil
}

// countersBody 编码 2584 计数：时间窗口从 window 到 now，以导航开始为零点的毫秒数，窗口内记录与发出的 1957 事件各 logged 个
func (vitals *pageVitals) countersBody(window int64, logged int, now time.Time) []byte {
	payload, _ := scriptJSON([]any{nil, 0, window, now.Sub(vitals.origin).Milliseconds(), []any{pageVitalsSource, logged, logged}})
	event := clearcutEvent(16, now, vitals.zone, payload)
	event[15] = []any{nil, []any{vitals.telemetry.token}}
	body, _ := scriptJSON([]any{clearcutClient(vitals.locale, vitals.telemetry.label, 4), pageCountersSource, []any{event}, now.UnixMilli()})
	return []byte(body)
}

// close 在页面卸载时停止定时上报并收尾发送
// 载入记录已发出后才补发积攒的路由记录，计数窗口非空时一并补发 2584 计数
func (vitals *pageVitals) close() {
	vitals.mu.Lock()
	defer vitals.mu.Unlock()
	if vitals.closed {
		return
	}
	vitals.closed = true
	if vitals.timer != nil {
		vitals.timer.Stop()
		vitals.timer = nil
	}
	now := time.Now()
	if !vitals.loaded {
		vitals.flush(now)
	}
	if vitals.counter != nil {
		vitals.sendCounters(now)
	}
}
