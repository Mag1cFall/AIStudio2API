package aistudio

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// quotaResetTimezone 是 Google AI 每日配额重置时区（太平洋时间次日 00:00）
const quotaResetTimezone = "America/Los_Angeles"

// ShortLimitKind 是短期限额冷却的类型名，也是其冷却原因的前缀
const ShortLimitKind = "短期限额"

// PlanLimitKind 是套餐限额冷却的类型名，也是其冷却原因的前缀
const PlanLimitKind = "套餐限额"

// DailyLimitKind 是每日限额冷却的类型名，也是其冷却原因的前缀
const DailyLimitKind = "每日限额"

// SearchLimitKind 是搜索每日额度冷却的类型名，也是其冷却原因的前缀
const SearchLimitKind = "搜索限额"

// SearchCooldownScope 是账户级 Google Search 额度冷却键，只限制带搜索的请求
const SearchCooldownScope = "search"

// RequestQuotaCooldown 判断冷却原因是上游按每个请求判定是否放行的套餐限额或每日限额，用尽后较短的请求仍可能完成
func RequestQuotaCooldown(reason string) bool {
	return strings.HasPrefix(reason, PlanLimitKind) || strings.HasPrefix(reason, DailyLimitKind)
}

// quotaCooldownKinds 是上游以 429 限制额度时冷却的类型名
var quotaCooldownKinds = []string{ShortLimitKind, "分钟限额", DailyLimitKind, SearchLimitKind, PlanLimitKind, "无配额"}

// quotaCooldownReason 判断冷却原因是否来自上游 429 额度限制
func quotaCooldownReason(reason string) bool {
	return slices.ContainsFunc(quotaCooldownKinds, func(kind string) bool { return strings.HasPrefix(reason, kind+": ") })
}

// planLimitBackoff 为没有恢复时间的套餐限额与短期限额按连续次数递增的冷却时长
var planLimitBackoff = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour}

// rejectedSizeBackoff 为套餐限额与每日限额的拒绝记录失效后再次被拒时依次进入的有效期
var rejectedSizeBackoff = []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour}

// quotaLimitPattern 匹配额度错误中逐项列出的额度上限
var quotaLimitPattern = regexp.MustCompile(`limit: (\d+)`)

// usageLimitResetPattern 匹配套餐限额错误中 resets in 之后的恢复等待时长片段
var usageLimitResetPattern = regexp.MustCompile(`resets in\s+(\d+\s+(?:days?|hours?|minutes?|seconds?)(?:(?:,\s*(?:and\s+)?|\s+and\s+|\s+)\d+\s+(?:days?|hours?|minutes?|seconds?))*)`)

// usageLimitResetUnitPattern 匹配恢复等待时长片段中的每一项数值与单位
var usageLimitResetUnitPattern = regexp.MustCompile(`(\d+)\s+(day|hour|minute|second)s?`)

// CooldownState 表示账户或模型暂时不可调度的状态
type CooldownState struct {
	Until  time.Time `json:"until"`
	Reason string    `json:"reason,omitempty"`
	// Level 是递增冷却在 planLimitBackoff 中的档位（0 表示非递增，范围 1..len(planLimitBackoff)）
	Level int `json:"level,omitempty"`
	// Fallback 是套餐限额或每日限额冷却期间，忽略这两类冷却的回退选号另受的较早结束的冷却
	Fallback *CooldownState `json:"fallback,omitempty"`
	// RejectedSize 是套餐限额或每日限额冷却期间上游在 RejectedUntil 之前以额度拒绝过的最小请求输入字节数
	RejectedSize int64 `json:"rejected_size,omitempty"`
	// RejectedUntil 是 RejectedSize 失效的时刻
	RejectedUntil time.Time `json:"rejected_until,omitzero"`
	// RejectedLevel 是拒绝记录有效期在 rejectedSizeBackoff 中的档位，取值范围 1..len(rejectedSizeBackoff)
	RejectedLevel int `json:"rejected_level,omitempty"`
}

// Active 判断冷却状态当前是否生效
func (c CooldownState) Active(now time.Time) bool {
	return !c.Until.IsZero() && now.Before(c.Until)
}

// rejects 判断上游在拒绝记录有效期内以套餐限额或每日限额拒绝过不大于 size 的请求
func (c CooldownState) rejects(size int64, now time.Time) bool {
	return size > 0 && c.RejectedSize > 0 && now.Before(c.RejectedUntil) && size >= c.RejectedSize
}

// QuotaCooldown 表示上游额度或拒绝错误对应的调度冷却
type QuotaCooldown struct {
	Until time.Time
	// Global 为 true 时冷却整个账户全部模型，否则仅冷却当前 scope
	Global bool
	// SearchOnly 为 true 时仅冷却带 Google Search 的请求，不影响同一账户上的普通生成
	SearchOnly bool
	Kind       string
	Reason     string
	// Escalate 为 true 时按 planLimitBackoff 逐次升级时长，否则直接使用 Until
	Escalate bool
	// RequestSize 是被拒请求输入正文的字节数，0 表示未知
	RequestSize int64
}

// ShouldRefreshBenefitTier 判断该冷却来自不带周期、重试时间与限额详情的 429，应触发该账户订阅状态刷新
func (c QuotaCooldown) ShouldRefreshBenefitTier() bool {
	return c.Kind == ShortLimitKind && c.Escalate
}

// QuotaCooldownForError 将 HTTP 429 上游错误解析为对应的额度冷却
// 依次识别每日限额（太平洋时间次日重置）、分钟限额、无配额（limit: 0）、RetryDelay 与套餐重置等待时长
// 无明确恢复时间时进入递增退避（Escalate=true），按元数据区分全账户与单模型范围
func QuotaCooldownForError(err error, now time.Time) (QuotaCooldown, bool) {
	var rpcError *RPCError
	if !errors.As(err, &rpcError) || rpcError.StatusCode != http.StatusTooManyRequests {
		return QuotaCooldown{}, false
	}
	metadata := strings.ToLower(strings.Join([]string{
		rpcError.Metadata["quota_metric"],
		rpcError.Metadata["quota_limit"],
		rpcError.Metadata["quota_unit"],
	}, " "))
	message := strings.ToLower(rpcError.Message)
	searchOnly := isSearchQuotaEvidence(metadata) || isSearchQuotaEvidence(message)
	global := !searchOnly && (strings.Contains(metadata, "_global") || strings.Contains(metadata, "perprojectperuser")) &&
		!strings.Contains(metadata, "per_model") && !strings.Contains(metadata, "permodel") && !strings.Contains(metadata, "{model}")
	until, kind := now.Add(time.Minute), ShortLimitKind
	for _, evidence := range []string{rpcError.Metadata["quota_unit"], rpcError.Metadata["quota_limit"], rpcError.Metadata["quota_metric"], message} {
		evidence = strings.ToLower(evidence)
		if dailyQuotaEvidence(evidence) {
			until, kind = nextQuotaDay(now), DailyLimitKind
			break
		}
		if minuteQuotaEvidence(evidence) {
			until, kind = minuteQuotaReset(rpcError.Metadata["window_start_time"], now), "分钟限额"
			break
		}
	}
	reset, hasReset := usageLimitReset(message)
	isPlan := hasReset || rpcError.PerUserQuota || strings.Contains(message, "reached your usage limit")
	if zeroQuotaLimit(rpcError.Message) {
		kind = "无配额"
	} else if kind == ShortLimitKind && isPlan {
		kind = PlanLimitKind
	}
	escalate := false
	if rpcError.RetryDelay > 0 {
		until = now.Add(rpcError.RetryDelay)
	} else if kind == PlanLimitKind && hasReset {
		until = now.Add(reset)
	} else if kind == PlanLimitKind || kind == ShortLimitKind {
		escalate = true
	}
	if searchOnly && kind == DailyLimitKind {
		kind = SearchLimitKind
	}
	return QuotaCooldown{Until: until, Global: global, SearchOnly: searchOnly, Kind: kind, Reason: kind + ": " + err.Error(), Escalate: escalate}, true
}

// searchQuotaMetric 是 Google 搜索每日额度的指标名
const searchQuotaMetric = "search_grounding_request_per_project_per_day_per_user"

// isSearchQuotaEvidence 判断小写的额度元数据或报文是否指向 Google Search 每日额度
func isSearchQuotaEvidence(value string) bool {
	return strings.Contains(value, searchQuotaMetric)
}

// SearchQuotaLimit 从已记录的 429 错误文本取 Google 搜索的每日限额，文本中其他指标的上限不算，没有搜索限额时返回 0
func SearchQuotaLimit(errText string) int64 {
	_, search, _ := strings.Cut(errText, searchQuotaMetric)
	return quotaLimit(search)
}

// quotaLimit 返回小写额度错误文本写明的额度上限，没有写明时为 0
func quotaLimit(text string) int64 {
	match := quotaLimitPattern.FindStringSubmatch(text)
	if match == nil {
		return 0
	}
	limit, _ := strconv.ParseInt(match[1], 10, 64)
	return limit
}

// ClassifyDailyQuotaErrorText 复用 QuotaCooldownForError 判断已记录的 429 错误文本属于 TPD、RPD 或其他限额
// 仅每日限额返回 "tpd" 或 "rpd"（RPD 同时从报文提取单日次数上限），分钟限额、搜索限额等返回 "other"
func ClassifyDailyQuotaErrorText(errText string) (kind string, limit int64) {
	cooldown, ok := QuotaCooldownForError(&RPCError{StatusCode: http.StatusTooManyRequests, Message: errText}, time.Unix(0, 0).UTC())
	if !ok || cooldown.Kind != DailyLimitKind {
		return "other", 0
	}
	low := strings.ToLower(errText)
	if strings.Contains(low, "requests_per_model_per_user") {
		return "rpd", quotaLimit(low)
	}
	if strings.Contains(low, "tokens_per_model_per_user") {
		return "tpd", 0
	}
	return "other", 0
}

// BuildRejectionCooldown 返回 Build 代理以参数错误拒绝、同账户 Playground 完成的请求对应的 Build 递增冷却
func BuildRejectionCooldown(err error) (QuotaCooldown, bool) {
	var rpcError *RPCError
	if !errors.As(err, &rpcError) || rpcError.StatusCode != http.StatusBadRequest || rpcError.Code != 3 {
		return QuotaCooldown{}, false
	}
	return QuotaCooldown{Kind: "Build 拒绝", Reason: "Build 拒绝: " + err.Error(), Escalate: true}, true
}

// AccountRejectionKind 是上游以 403、协议错误码 7 暂时拒绝账户时冷却的类型名，也是其冷却原因的前缀
const AccountRejectionKind = "权限拒绝"

// RegionRejectionKind 是上游在生成请求中以出口地区不受支持拒绝账户时冷却的类型名，也是其冷却原因的前缀
const RegionRejectionKind = "地区不支持"

// RegionRejectionCooldown 返回上游在生成请求中以出口地区不受支持拒绝账户时该账户全部模型的递增冷却
func RegionRejectionCooldown(err error) (QuotaCooldown, bool) {
	var rpcError *RPCError
	if !errors.As(err, &rpcError) || !errors.Is(err, camoufoxnative.ErrRegionNotSupported) {
		return QuotaCooldown{}, false
	}
	return QuotaCooldown{Global: true, Kind: RegionRejectionKind, Reason: RegionRejectionKind + ": " + rpcError.Error(), Escalate: true}, true
}

// AccountRejectionCooldown 返回上游 403/code 7 拒绝且官网不跳转拒绝页时的递增冷却
// 账户在该模型自上次成功后首次被拒仅记录不冷却，再次被拒按 planLimitBackoff 递增
func AccountRejectionCooldown(err error) (QuotaCooldown, bool) {
	var rpcError *RPCError
	if !errors.As(err, &rpcError) || rpcError.StatusCode != http.StatusForbidden || rpcError.Code != 7 || rpcError.accessDenial() != nil {
		return QuotaCooldown{}, false
	}
	return QuotaCooldown{Kind: AccountRejectionKind, Reason: AccountRejectionKind + ": " + rpcError.StatusError(), Escalate: true}, true
}

// BuildGenerationDisabled 判断错误是上游停用 Build 代理生成的 PROXY_GENERATION_DISABLED
func BuildGenerationDisabled(err error) bool {
	var rpcError *RPCError
	return errors.As(err, &rpcError) && rpcError.StatusCode == http.StatusBadRequest && rpcError.Code == 3 &&
		strings.Contains(rpcError.Message, "PROXY_GENERATION_DISABLED")
}

// zeroQuotaLimit 判断额度错误列出的每个额度项上限都为 0
func zeroQuotaLimit(message string) bool {
	matches := quotaLimitPattern.FindAllStringSubmatch(message, -1)
	for _, match := range matches {
		if match[1] != "0" {
			return false
		}
	}
	return len(matches) > 0
}

// usageLimitReset 返回套餐限额错误写明的恢复等待时长
func usageLimitReset(message string) (time.Duration, bool) {
	match := usageLimitResetPattern.FindStringSubmatch(message)
	if match == nil {
		return 0, false
	}
	var total time.Duration
	for _, unit := range usageLimitResetUnitPattern.FindAllStringSubmatch(match[1], -1) {
		value, err := strconv.Atoi(unit[1])
		if err != nil {
			continue
		}
		switch unit[2] {
		case "day":
			total += time.Duration(value) * 24 * time.Hour
		case "hour":
			total += time.Duration(value) * time.Hour
		case "minute":
			total += time.Duration(value) * time.Minute
		case "second":
			total += time.Duration(value) * time.Second
		}
	}
	if total <= 0 {
		return 0, false
	}
	return total, true
}

// planLimitCooldown 按同一范围上一次套餐限额冷却计算本次冷却；上一次仍未结束时沿用它
func planLimitCooldown(previous CooldownState, exists bool, now time.Time, reason string) CooldownState {
	level := 1
	if exists && previous.Level > 0 {
		if previous.Active(now) {
			return previous
		}
		level = min(previous.Level+1, len(planLimitBackoff))
	}
	return CooldownState{Until: now.Add(planLimitBackoff[level-1]).UTC(), Reason: reason, Level: level}
}

// samePlanWindow 判断两个套餐限额冷却的恢复时刻相差不到一分钟，套餐限额的恢复时间只精确到分钟
func samePlanWindow(previous, next CooldownState) bool {
	return strings.HasPrefix(previous.Reason, PlanLimitKind) && strings.HasPrefix(next.Reason, PlanLimitKind) && next.Until.Sub(previous.Until).Abs() < time.Minute
}

// withRejection 返回沿用 previous 拒绝记录的冷却；size > 0 时记录被套餐或每日限额拒绝的输入字节数
// 原记录有效期内取较小字节数，已失效时递增 RejectedLevel 并进入下一档有效期
func (c CooldownState) withRejection(previous CooldownState, size int64, now time.Time) CooldownState {
	c.RejectedSize, c.RejectedUntil, c.RejectedLevel = previous.RejectedSize, previous.RejectedUntil, previous.RejectedLevel
	switch {
	case size <= 0:
	case now.Before(previous.RejectedUntil):
		c.RejectedSize = min(size, previous.RejectedSize)
	default:
		c.RejectedLevel = min(previous.RejectedLevel+1, len(rejectedSizeBackoff))
		c.RejectedSize, c.RejectedUntil = size, now.Add(rejectedSizeBackoff[c.RejectedLevel-1]).UTC()
	}
	return c
}

func minuteQuotaEvidence(value string) bool {
	return strings.Contains(value, "/min/") || strings.Contains(value, "perminute") ||
		strings.Contains(value, "per_min") || strings.Contains(value, "per minute")
}

func dailyQuotaEvidence(value string) bool {
	return strings.Contains(value, "/day/") || strings.Contains(value, "perday") ||
		strings.Contains(value, "per_day") || strings.Contains(value, "per day") ||
		strings.Contains(value, "daily limit") || strings.Contains(value, "try again tomorrow")
}

// minuteQuotaLag 是分钟窗口已结束而上游仍按它拒绝时的冷却时长
const minuteQuotaLag = 10 * time.Second

// minuteQuotaReset 按 windowStart（Unix 秒）计算分钟窗口结束时刻，窗口在 1 分钟内刚结束时为 now+minuteQuotaLag，windowStart 无效时为 now+1m
func minuteQuotaReset(windowStart string, now time.Time) time.Time {
	seconds, err := strconv.ParseInt(strings.TrimSpace(windowStart), 10, 64)
	until := time.Unix(seconds, 0).Add(time.Minute)
	remaining := until.Sub(now)
	switch {
	case err != nil || remaining > time.Minute || remaining <= -time.Minute:
		return now.Add(time.Minute)
	case remaining <= 0:
		return now.Add(minuteQuotaLag)
	}
	return until
}

func nextQuotaDay(now time.Time) time.Time {
	location, err := time.LoadLocation(quotaResetTimezone)
	if err != nil {
		panic(err)
	}
	local := now.In(location)
	return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, location)
}

// UpstreamHighDemand 判断错误是上游返回的 HTTP 503（模型负载过高或服务暂时不可用）
func UpstreamHighDemand(err error) bool {
	var rpcError *RPCError
	return errors.As(err, &rpcError) && rpcError.StatusCode == http.StatusServiceUnavailable
}
