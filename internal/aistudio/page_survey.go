package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// feedbackOrigin 是页面 HaTS 问卷代理 iframe 与问卷请求的来源
	feedbackOrigin = "https://" + feedbackHost
	// gapiProxyScript 是问卷代理 iframe 载入的 gapi 代理脚本
	gapiProxyScript = "https://apis.google.com/js/googleapis.proxy.js?onload=startup"
	// surveyProductID 是前端主程序创建 HaTS 服务时的产品 ID
	surveyProductID = "5292923"
	// surveyStartupKey 是反馈服务脚本读取问卷启动配置的 API key
	surveyStartupKey = "AIzaSyCB6OnnfuitFnaYWu4BvtGKaoLFk4cm-GE"
	// surveyLibraryVersion 是反馈服务脚本的问卷库版本
	surveyLibraryVersion = 438217234
	// surveyLanguage 是前端主程序创建 HaTS 服务时的问卷语言
	surveyLanguage = "en-US"
	// surveyModelDelay 是需要模型名的问卷在回答结束后等待的时长，期间开始新的回答即取消
	surveyModelDelay = 15 * time.Second
)

// pageSurvey 是 /prompts 页面回答正常结束后参与抽取的一份 HaTS 问卷
type pageSurvey struct {
	id     string
	weight int
	// model 表示问卷只在对话只用过一个模型时参与，抽中后延迟 surveyModelDelay 请求
	model bool
}

// chatSurveys 是 /prompts 页面回答结束时参与抽取的 HaTS 问卷，见 aistudio/waa/waa.md「与官网会话的差异」
// 前两项不限路径，第三项限 /prompts 且仅在对话单模型时参与
var chatSurveys = []pageSurvey{
	{id: "aDN5do7X05EkxwRzbsZ80SRWcZYV", weight: 50},
	{id: "rtXjx6tD05EkxwRzbsZ80Q7A5Ahj", weight: 50},
	{id: "Dmtva3pY05EkxwRzbsZ80Nhsckdf", weight: 80, model: true},
}

// gapiClientModulePattern 匹配 gapi client 模块地址中的模块版本路径与 rs 参数
var gapiClientModulePattern = regexp.MustCompile(`^https://apis\.google\.com(/_/scs/abc-static/_/js/k=[^/]+)/m=client/rt=j/sv=1/d=1/ed=1/rs=([^/]+)/`)

// pageSurveys 维护页面 HaTS 问卷的抽取与请求状态
// mu 保护 triggered（已请求问卷）、models（当前对话用过的模型）与 timer（延迟请求定时器）
// frame（sync.Once）保证代理 iframe 仅载入一次并写入 framed（失败时为空）；锁序：mu -> bgMu
type pageSurveys struct {
	mu        sync.Mutex
	triggered map[string]bool
	models    map[string]bool
	timer     *time.Timer
	frame     sync.Once
	framed    string
}

// stop 取消等待中的延迟请求，调用方持有 mu
func (surveys *pageSurveys) stop() {
	if surveys.timer != nil {
		surveys.timer.Stop()
		surveys.timer = nil
	}
}

// close 在页面关闭时取消等待中的延迟请求
func (surveys *pageSurveys) close() {
	surveys.mu.Lock()
	surveys.stop()
	surveys.mu.Unlock()
}

// surveyStarted 在页面为 turn 发出 GenerateContent 时取消等待中的问卷请求并记下对话用过的模型，新对话的第一次回答先清空
func (runtime *goWAARuntime) surveyStarted(turn *pageTurn) {
	surveys := &runtime.surveys
	surveys.mu.Lock()
	defer surveys.mu.Unlock()
	surveys.stop()
	if surveys.models == nil || turn.turns == 1 && !turn.rerun {
		surveys.models = map[string]bool{}
	}
	surveys.models[turn.model] = true
}

// surveyEnded 在 GenerateContent 响应正文关闭时取消等待中的问卷并按结果抽取
// completed 为真时从未请求问卷中按权重抽一份：需模型名的仅单模型对话参与且延迟 surveyModelDelay，其余立即请求
// completed 为假时仅取消等待中的延迟请求
func (runtime *goWAARuntime) surveyEnded(completed bool) {
	surveys := &runtime.surveys
	surveys.mu.Lock()
	defer surveys.mu.Unlock()
	surveys.stop()
	if !completed {
		return
	}
	var candidates []pageSurvey
	total := 0
	for _, survey := range chatSurveys {
		if !surveys.triggered[survey.id] && (!survey.model || len(surveys.models) == 1) {
			candidates = append(candidates, survey)
			total += survey.weight
		}
	}
	if total == 0 {
		return
	}
	pick := rand.IntN(total)
	for _, survey := range candidates {
		if pick -= survey.weight; pick >= 0 {
			continue
		}
		if !survey.model {
			surveys.trigger(survey.id)
			id := survey.id
			runtime.startBackground(nil, func(bg context.Context) {
				runtime.requestSurvey(bg, id)
			})
			return
		}
		var timer *time.Timer
		id := survey.id
		timer = time.AfterFunc(surveyModelDelay, func() {
			surveys.mu.Lock()
			defer surveys.mu.Unlock()
			if surveys.timer != timer {
				return
			}
			surveys.timer = nil
			surveys.trigger(id)
			runtime.startBackground(nil, func(bg context.Context) {
				runtime.requestSurvey(bg, id)
			})
		})
		surveys.timer = timer
		return
	}
}

// trigger 记下本页已请求过问卷 id，调用方持有 mu
func (surveys *pageSurveys) trigger(id string) {
	if surveys.triggered == nil {
		surveys.triggered = map[string]bool{}
	}
	surveys.triggered[id] = true
}

// requestSurvey 延迟 20–34 ms 后按反馈服务流程请求问卷 id（单次超时 30 s）
// 首次请求先载入问卷代理 iframe，读取 startup_config 确认开启后再发 trigger
func (runtime *goWAARuntime) requestSurvey(parent context.Context, id string) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	pauseContext(ctx, time.Duration(20+rand.IntN(15))*time.Millisecond)
	if ctx.Err() != nil {
		return
	}
	surveys := &runtime.surveys
	surveys.frame.Do(func() {
		frame, err := runtime.loadSurveyFrame(ctx)
		if err != nil {
			return
		}
		surveys.framed = frame
	})
	if surveys.framed == "" {
		return
	}
	config, err := runtime.surveyRPC(ctx, surveys.framed, "startup_config", surveyStartupKey, `["`+surveyProductID+`",null,1]`)
	if err != nil || !surveyEnabled(config) {
		return
	}
	_, _ = runtime.surveyRPC(ctx, surveys.framed, "trigger", runtime.headers.Get("x-goog-api-key"), surveyTriggerBodyForLang(id, runtime.pageLang, time.Now().In(runtime.location())))
}

// loadSurveyFrame 以 iframe 导航载入 feedback-pa 的 gapi 代理页，返回代理页地址
// 按代理页顺序载入 googleapis.proxy.js 与对应 googleapis_proxy 模块
func (runtime *goWAARuntime) loadSurveyFrame(ctx context.Context) (string, error) {
	match := gapiClientModulePattern.FindStringSubmatch(runtime.pageCache.notes(gapiLoaderScript).Gapi)
	if match == nil {
		return "", errors.New("页面缺少 gapi client 模块地址")
	}
	frame := feedbackOrigin + "/static/proxy.html?usegapi=1&jsh=" + url.QueryEscape("m;"+match[1]+"/d=1/rs="+match[2]+"/m=__features__")
	if !runtime.navigateFrame(ctx, frame) {
		return "", errors.New("问卷代理页载入失败")
	}
	script := func(target string) error {
		headers := subresourceHeaders(target, "*/*", "script", "")
		headers.Set("Referer", feedbackOrigin+"/")
		return runtime.fetchCached(ctx, target, headers)
	}
	if err := script(gapiProxyScript); err != nil {
		return "", err
	}
	module := "https://apis.google.com" + match[1] + "/m=googleapis_proxy/rt=j/sv=1/d=1/ed=1/rs=" + match[2] + "/cb=gapi.loaded_0?le=" + runtime.pageCache.notes(gapiProxyScript).GapiProxy
	if err := script(module); err != nil {
		return "", err
	}
	return frame, nil
}

// surveyRPC 从问卷代理页以 gapi 请求形状向 feedback-pa 发出一个问卷请求，返回 HTTP 200 的响应正文
func (runtime *goWAARuntime) surveyRPC(ctx context.Context, frame, method, key, body string) ([]byte, error) {
	authorization, err := NewSigner().AuthorizationAt(runtime.cookies(), time.Now())
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	headers.Set("Accept", "*/*")
	headers.Set("X-ClientDetails", runtime.clientDetails)
	headers.Set("Authorization", authorization)
	headers.Set("X-Goog-AuthUser", strconv.Itoa(runtime.options.AuthUser))
	headers.Set("X-Requested-With", "XMLHttpRequest")
	headers.Set("X-JavaScript-User-Agent", "google-api-javascript-client/1.1.0")
	headers.Set("X-Goog-Api-Key", key)
	headers.Set("Content-Type", "application/json+protobuf")
	headers.Set("X-Origin", aiStudioOrigin)
	headers.Set("X-Referer", aiStudioOrigin)
	headers.Set("X-Goog-Encode-Response-If-Executable", "base64")
	headers.Set("Origin", feedbackOrigin)
	headers.Set("Referer", frame)
	headers.Set("Sec-Fetch-Dest", "empty")
	headers.Set("Sec-Fetch-Mode", "cors")
	headers.Set("Sec-Fetch-Site", "same-origin")
	response, err := runtime.do(ctx, http.MethodPost, feedbackOrigin+"/v1/survey/"+method+"?key="+key, []byte(body), headers)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("问卷请求 %s 返回 HTTP %d", method, response.StatusCode)
	}
	return data, nil
}

// surveyEnabled 判断问卷启动配置是否开启问卷（0-based 字段 fields[0][0] 为 1 或 true）
func surveyEnabled(config []byte) bool {
	var fields []json.RawMessage
	if json.Unmarshal(config, &fields) != nil || len(fields) == 0 {
		return false
	}
	var enabled []json.RawMessage
	if json.Unmarshal(fields[0], &enabled) != nil || len(enabled) == 0 {
		return false
	}
	value := string(enabled[0])
	return value == "1" || value == "true"
}

// surveyTriggerBodyForLang 返回请求问卷 id 的 JSPB 正文
// 含问卷 ID、文档语言（为空回退 surveyLanguage）、at 时区相对 UTC 秒数（0 时为空数组）及库平台/形式/版本
func surveyTriggerBodyForLang(id string, lang string, at time.Time) string {
	if lang == "" {
		lang = surveyLanguage
	}
	_, offset := at.Zone()
	timezone := "[]"
	if offset != 0 {
		timezone = "[" + strconv.Itoa(offset) + "]"
	}
	encodedLang, _ := json.Marshal(lang)
	return `[["` + id + `",[` + string(encodedLang) + `]],[[null,null,` + timezone + `],[1,null,[1,2],` + strconv.Itoa(surveyLibraryVersion) + `]]]`
}

// gapiProxyExtensions 返回 googleapis.proxy.js 配置中声明的逗号分隔 le 列表
// 按地址 jsh 载入代理模块时不附带脚本末尾追加的扩展
func gapiProxyExtensions(script []byte) (string, error) {
	names, ok := gapiExtensions(script)
	if !ok {
		return "", errors.New("googleapis.proxy.js 缺少 le 配置")
	}
	return strings.Join(names, ","), nil
}
