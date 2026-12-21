package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// requestBodyLimit 是请求正文与响应正文各自保存的最大字节数
const requestBodyLimit = 64 << 10

const usageMaxSpan = 93 * 24 * time.Hour

const usageMaxBuckets = 1500

// ErrRequestBodyNotFound 表示请求没有保存正文
var ErrRequestBodyNotFound = errors.New("请求正文不存在")

// RequestLedger 提供请求用量统计、请求记录与可选的正文记录
type RequestLedger interface {
	BodyCapture() bool
	SaveBody(RequestBody)
	Usage(context.Context, UsageQuery) (UsageReport, error)
	UsagePairs(context.Context, UsageQuery) ([]UsagePair, error)
	Quotas(context.Context, time.Time) (QuotaReport, error)
	Records(context.Context, UsageRecordQuery) (UsageRecordPage, error)
	ExportRecords(context.Context, UsageRecordQuery, io.Writer) error
	RequestBody(context.Context, string) (RequestBody, error)
}

// UsageDimensions 是用量可筛选与分组的维度
var UsageDimensions = []string{"model", "account", "channel", "protocol", "state", "api_key"}

// UsageFilters 按维度限定参与统计的请求，同一维度内多个取值为或关系
type UsageFilters map[string][]string

type UsageQuery struct {
	From     time.Time
	To       time.Time
	Bucket   time.Duration
	Location *time.Location
	Filters  UsageFilters
	Stack    string
	// Attempts 为真时 UsagePairs 按实际发往上游的尝试汇总各账户与模型的次数，含对冲落败、换号前失败与内容策略失败
	Attempts bool
}

type UsageLatency struct {
	AvgMS float64 `json:"avg_ms"`
	P50MS float64 `json:"p50_ms"`
	P95MS float64 `json:"p95_ms"`
	P99MS float64 `json:"p99_ms"`
}

// UsageStats 汇总一组请求的结果、token 与耗时；成功包含工具调用、输出上限与上游终止
type UsageStats struct {
	Requests        int64        `json:"requests"`
	Succeeded       int64        `json:"succeeded"`
	Failed          int64        `json:"failed"`
	Canceled        int64        `json:"canceled"`
	RateLimited     int64        `json:"rate_limited"`
	InputTokens     int64        `json:"input_tokens"`
	CachedTokens    int64        `json:"cached_tokens"`
	ReasoningTokens int64        `json:"reasoning_tokens"`
	ReplyTokens     int64        `json:"reply_tokens"`
	TotalTokens     int64        `json:"total_tokens"`
	Duration        UsageLatency `json:"duration"`
	FirstEvent      UsageLatency `json:"first_event"`
	QueueAvgMS      float64      `json:"queue_avg_ms"`
	LastAt          *time.Time   `json:"last_at,omitempty"`
	// Searches 是上游响应带有 Google 搜索依据的请求数
	Searches int64 `json:"searches"`
}

// UsageBucket 保存一个时间分桶的汇总与按 API 单价估算的美元费用
type UsageBucket struct {
	At   time.Time `json:"at"`
	Cost float64   `json:"cost"`
	UsageStats
}

type UsageGroup struct {
	Key string `json:"key"`
	UsageStats
	// Upstream 是账户与模型维度中该行实际发往上游的生成调用，其余维度为空
	Upstream *UsageUpstream `json:"upstream,omitempty"`
}

// UsageUpstream 汇总实际发往上游的生成调用，含换号前失败与对冲落败的每一次
type UsageUpstream struct {
	Calls     int64 `json:"calls"`
	Succeeded int64 `json:"succeeded"`
	Failed    int64 `json:"failed"`
	Canceled  int64 `json:"canceled"`
}

type UsagePair struct {
	Account string `json:"account"`
	Model   string `json:"model"`
	UsageStats
}

// UsageSeries 是堆叠趋势中一个维度取值逐桶的请求数与 token，Other 合并排名之外的取值
type UsageSeries struct {
	Key      string  `json:"key"`
	Other    bool    `json:"other,omitempty"`
	Requests []int64 `json:"requests"`
	Tokens   []int64 `json:"tokens"`
}

// UsageRecent 汇总最近几分钟的请求与 token，用于计算当前吞吐
type UsageRecent struct {
	Minutes  int   `json:"minutes"`
	Requests int64 `json:"requests"`
	Tokens   int64 `json:"tokens"`
}

type UsageReport struct {
	From           time.Time               `json:"from"`
	To             time.Time               `json:"to"`
	BucketSeconds  int64                   `json:"bucket_seconds"`
	GeneratedAt    time.Time               `json:"generated_at"`
	LatestAt       *time.Time              `json:"latest_at,omitempty"`
	Totals         UsageStats              `json:"totals"`
	Previous       UsageStats              `json:"previous"`
	Cost           float64                 `json:"cost"`
	PreviousCost   float64                 `json:"previous_cost"`
	APIKeyCost     map[string]float64      `json:"api_key_cost"`
	UnpricedModels []string                `json:"unpriced_models"`
	Recent         UsageRecent             `json:"recent"`
	Buckets        []UsageBucket           `json:"buckets"`
	StackBy        string                  `json:"stack_by"`
	Series         []UsageSeries           `json:"series"`
	Groups         map[string][]UsageGroup `json:"groups"`
	Options        map[string][]string     `json:"options"`
}

// RequestAttempt 记录一次未成功的上游尝试
type RequestAttempt struct {
	Account    string `json:"account"`
	Model      string `json:"model,omitempty"`
	Channel    string `json:"channel"`
	Error      string `json:"error"`
	DurationMS int64  `json:"duration_ms"`
	// Hedge 表示首事件超时后发起的备用请求，Superseded 表示另一方先返回首事件后被取消
	Hedge      bool `json:"hedge,omitempty"`
	Superseded bool `json:"superseded,omitempty"`
}

// UpstreamCall 记录一次实际发往上游的生成调用
type UpstreamCall struct {
	Account     string `json:"account"`
	Model       string `json:"model,omitempty"`
	Channel     string `json:"channel"`
	State       string `json:"state,omitempty"`
	RateLimited bool   `json:"rate_limited,omitempty"`
}

// FirstEventLatency 是一个模型与通道近期原请求首事件等待的 p95 与样本数
type FirstEventLatency struct {
	Model   string `json:"model"`
	Channel string `json:"channel"`
	Samples int    `json:"samples"`
	P95MS   int64  `json:"p95_ms"`
}

type UsageRecordQuery struct {
	From    time.Time
	To      time.Time
	Filters UsageFilters
	Status  int
	Search  string
	Before  *UsageCursor
	Limit   int
}

// UsageCursor 是请求记录分页位置，下一页从该记录之后的更早记录开始
type UsageCursor struct {
	Time time.Time
	ID   string
}

// EncodeUsageCursor 将分页游标编码为 base64url 字符串（格式为毫秒时间戳|ID）
func EncodeUsageCursor(cursor UsageCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(cursor.Time.UnixMilli(), 10) + "|" + cursor.ID))
}

func decodeUsageCursor(value string) (*UsageCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return nil, fmt.Errorf("cursor 无效")
	}
	at, id, found := strings.Cut(string(raw), "|")
	milliseconds, err := strconv.ParseInt(at, 10, 64)
	if !found || err != nil || id == "" {
		return nil, fmt.Errorf("cursor 无效")
	}
	return &UsageCursor{Time: time.UnixMilli(milliseconds).UTC(), ID: id}, nil
}

// ProofPhasesMS 是生成 WAA proof 的分项毫秒数：等待操作锁、界面操作、等待 VM 重建与 VM 生成 proof
type ProofPhasesMS struct {
	LockMS        float64 `json:"lock_ms"`
	InteractionMS float64 `json:"interaction_ms"`
	RefreshMS     float64 `json:"refresh_ms"`
	ComputeMS     float64 `json:"compute_ms"`
}

type UsageRecord struct {
	ID                     string           `json:"id"`
	Time                   time.Time        `json:"time"`
	Protocol               string           `json:"protocol"`
	Path                   string           `json:"path"`
	Model                  string           `json:"model"`
	ModelGroup             string           `json:"model_group,omitempty"`
	Account                string           `json:"account"`
	Channel                string           `json:"channel"`
	APIKey                 string           `json:"api_key"`
	Status                 int              `json:"status"`
	State                  string           `json:"state"`
	DurationMS             int64            `json:"duration_ms"`
	FirstEventMS           int64            `json:"first_event_ms"`
	LastOutputMS           int64            `json:"last_output_ms"`
	FirstOutputTokens      int64            `json:"first_output_tokens"`
	OutputChunks           int              `json:"output_chunks"`
	ReasoningChunks        int              `json:"reasoning_chunks"`
	MaxChunkGapMS          int64            `json:"max_chunk_gap_ms"`
	NonStream              bool             `json:"non_stream"`
	QueueMS                int64            `json:"queue_ms"`
	ProofMS                int64            `json:"proof_ms"`
	ProofPhases            ProofPhasesMS    `json:"proof_phases"`
	InputTokens            int64            `json:"input_tokens"`
	CachedTokens           int64            `json:"cached_tokens"`
	ReasoningTokens        int64            `json:"reasoning_tokens"`
	ReplyTokens            int64            `json:"reply_tokens"`
	TotalTokens            int64            `json:"total_tokens"`
	ToolCalls              int              `json:"tool_calls"`
	ReplyTool              bool             `json:"reply_tool"`
	ReplyToolCalls         int              `json:"reply_tool_calls"`
	ReplyToolContinuations int              `json:"reply_tool_continuations"`
	Error                  string           `json:"error"`
	Attempts               []RequestAttempt `json:"attempts"`
	HasBody                bool             `json:"has_body"`
}

// UsageRecordPage 是按完成时间倒序的一页请求记录，NextCursor 为空表示没有更早的记录
type UsageRecordPage struct {
	Items      []UsageRecord `json:"items"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

// RequestBody 保存一次请求截断后的请求与响应正文
type RequestBody struct {
	ID           string    `json:"id"`
	Time         time.Time `json:"time"`
	Request      string    `json:"request"`
	RequestSize  int64     `json:"request_size"`
	Response     string    `json:"response"`
	ResponseSize int64     `json:"response_size"`
}

// QuotaReport 是按太平洋配额日汇总的号池额度趋势、单账号当日用量与预估依据
type QuotaReport struct {
	TodayQDay  string              `json:"today_qday"`
	QuotaStart time.Time           `json:"quota_start"`
	NextReset  time.Time           `json:"next_reset"`
	Models     []QuotaModelSummary `json:"models"`
	Accounts   []QuotaAccountUsage `json:"accounts"`
}

// QuotaModelSummary 是一个模型在历史有效配额日的撞限基线、波动状态与当日用量
type QuotaModelSummary struct {
	ID               string          `json:"id"`
	ActiveDays       int             `json:"active_days"`
	TPDDays          int             `json:"tpd_days"`
	TotalOK          int64           `json:"total_ok"`
	TotalInTokens    int64           `json:"total_in_tokens"`
	AvgDayOK         int64           `json:"avg_day_ok"`
	AvgDayInTokens   int64           `json:"avg_day_in_tokens"`
	BaselineTPDIn    int64           `json:"baseline_tpd_in"`
	BaselineOKMed    int64           `json:"baseline_ok_med"`
	ObservedRPDLimit int64           `json:"observed_rpd_limit"`
	LatestTPDIn      int64           `json:"latest_tpd_in"`
	LatestTPDQDay    string          `json:"latest_tpd_qday"`
	LatestTPDAccts   int             `json:"latest_tpd_accts"`
	LatestTPDMedOK   int64           `json:"latest_tpd_med_ok"`
	LatestTPDMinOK   int64           `json:"latest_tpd_min_ok"`
	LatestTPDMaxOK   int64           `json:"latest_tpd_max_ok"`
	DeltaPct         *float64        `json:"delta_pct,omitempty"`
	Verdict          string          `json:"verdict"`
	RecentHourOK     int64           `json:"recent_hour_ok"`
	RecentHourIn     int64           `json:"recent_hour_in"`
	Today            QuotaDailyModel `json:"today"`
}

// QuotaAccountUsage 是一个账号在一个模型上当前配额日的已用量、撞限计数与该账号历史观测上限
type QuotaAccountUsage struct {
	Account       string `json:"account"`
	Model         string `json:"model"`
	Requests      int64  `json:"requests"`
	InputTokens   int64  `json:"input_tokens"`
	CachedTokens  int64  `json:"cached_tokens"`
	OutputTokens  int64  `json:"output_tokens"`
	TPDHits       int64  `json:"tpd_hits"`
	RPDHits       int64  `json:"rpd_hits"`
	RPDLimit      int64  `json:"rpd_limit"`
	ObservedTPDIn int64  `json:"observed_tpd_in,omitempty"`
}

// QuotaDailyModel 是一个模型在单个太平洋配额日的用量与撞限分布
type QuotaDailyModel struct {
	QDay           string   `json:"qday"`
	Model          string   `json:"model"`
	OK             int64    `json:"ok"`
	Reqs           int64    `json:"reqs"`
	ZeroTokOK      int64    `json:"zero_tok_ok"`
	InTokens       int64    `json:"in_tokens"`
	UncachedTokens int64    `json:"uncached_tokens"`
	CachedTokens   int64    `json:"cached_tokens"`
	OutTokens      int64    `json:"out_tokens"`
	AcctsUsed      int      `json:"accts_used"`
	TPDAccts       int      `json:"tpd_accts"`
	RPDAccts       int      `json:"rpd_accts"`
	TPDMedIn       int64    `json:"tpd_med_in"`
	TPDMinIn       int64    `json:"tpd_min_in"`
	TPDMaxIn       int64    `json:"tpd_max_in"`
	TPDMedOK       int64    `json:"tpd_med_ok"`
	TPDMinOK       int64    `json:"tpd_min_ok"`
	TPDMaxOK       int64    `json:"tpd_max_ok"`
	VsBasePct      *float64 `json:"vs_base_pct,omitempty"`
	StatusFlag     string   `json:"status_flag"`
}

func (s *server) registerLedger(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/usage", s.handleUsage)
	mux.HandleFunc("GET /api/usage/pairs", s.handleUsagePairs)
	mux.HandleFunc("GET /api/usage/quotas", s.handleUsageQuotas)
	mux.HandleFunc("GET /api/usage/records", s.handleUsageRecords)
	mux.HandleFunc("GET /api/usage/records.csv", s.handleUsageExport)
	mux.HandleFunc("GET /api/requests/{id}/body", s.handleRequestBody)
}

var usageBucketSizes = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 24 * time.Hour}

func autoUsageBucket(span time.Duration) time.Duration {
	switch {
	case span <= 2*time.Hour:
		return time.Minute
	case span <= 12*time.Hour:
		return 5 * time.Minute
	case span <= 8*24*time.Hour:
		return time.Hour
	}
	return 24 * time.Hour
}

func parseUsageRange(values url.Values) (time.Time, time.Time, error) {
	from, err := time.Parse(time.RFC3339, values.Get("from"))
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("from 必须是 RFC 3339 时间")
	}
	to, err := time.Parse(time.RFC3339, values.Get("to"))
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("to 必须是 RFC 3339 时间")
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, fmt.Errorf("from 必须早于 to")
	}
	if to.Sub(from) > usageMaxSpan {
		return time.Time{}, time.Time{}, fmt.Errorf("时间范围不能超过 93 天")
	}
	return from.UTC(), to.UTC(), nil
}

// parseUsageFilters 读取各维度的筛选值，逗号分隔多个取值，空字符串筛出该维度为空的记录，重复值被忽略
func parseUsageFilters(values map[string][]string) UsageFilters {
	filters := UsageFilters{}
	for _, dimension := range UsageDimensions {
		for _, value := range values[dimension] {
			for _, item := range strings.Split(value, ",") {
				if item = strings.TrimSpace(item); !slices.Contains(filters[dimension], item) {
					filters[dimension] = append(filters[dimension], item)
				}
			}
		}
	}
	return filters
}

func (s *server) handleUsage(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	from, to, err := parseUsageRange(values)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	query := UsageQuery{From: from, To: to, Location: time.UTC, Filters: parseUsageFilters(values), Stack: "model"}
	if name := values.Get("tz"); name != "" {
		if query.Location, err = time.LoadLocation(name); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "tz 必须是 IANA 时区名")
			return
		}
	}
	query.Bucket = autoUsageBucket(to.Sub(from))
	if value := values.Get("bucket"); value != "" && value != "auto" {
		seconds, err := strconv.Atoi(value)
		query.Bucket = time.Duration(seconds) * time.Second
		if err != nil || !slices.Contains(usageBucketSizes, query.Bucket) {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "bucket 必须是 auto、60、300、900、3600 或 86400")
			return
		}
	}
	if to.Sub(from)/query.Bucket > usageMaxBuckets {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("分桶数超过 %d，请选择更大的粒度", usageMaxBuckets))
		return
	}
	if value := values.Get("stack"); value != "" {
		if !slices.Contains(UsageDimensions, value) {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "stack 必须是 model、account、channel、protocol、state 或 api_key")
			return
		}
		query.Stack = value
	}
	report, err := s.config.Ledger.Usage(r.Context(), query)
	if err != nil {
		writeAdminError(w, statusFromError(err), "usage_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *server) handleUsagePairs(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	from, to, err := parseUsageRange(values)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	attempts := values.Get("attempts") == "1" || strings.EqualFold(values.Get("attempts"), "true")
	pairs, err := s.config.Ledger.UsagePairs(r.Context(), UsageQuery{From: from, To: to, Filters: parseUsageFilters(values), Attempts: attempts})
	if err != nil {
		writeAdminError(w, statusFromError(err), "usage_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string][]UsagePair{"pairs": pairs})
}

func (s *server) handleUsageQuotas(w http.ResponseWriter, r *http.Request) {
	report, err := s.config.Ledger.Quotas(r.Context(), time.Now())
	if err != nil {
		writeAdminError(w, statusFromError(err), "usage_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func parseUsageRecordQuery(r *http.Request) (UsageRecordQuery, error) {
	values := r.URL.Query()
	from, to, err := parseUsageRange(values)
	if err != nil {
		return UsageRecordQuery{}, err
	}
	query := UsageRecordQuery{
		From: from, To: to, Filters: parseUsageFilters(values),
		Search: strings.TrimSpace(values.Get("q")), Limit: 50,
	}
	if value := values.Get("cursor"); value != "" {
		if query.Before, err = decodeUsageCursor(value); err != nil {
			return UsageRecordQuery{}, err
		}
	}
	if value := values.Get("status"); value != "" {
		if query.Status, err = strconv.Atoi(value); err != nil || query.Status < 100 || query.Status > 599 {
			return UsageRecordQuery{}, fmt.Errorf("status 必须是 HTTP 状态码")
		}
	}
	if value := values.Get("limit"); value != "" {
		if query.Limit, err = strconv.Atoi(value); err != nil || query.Limit < 1 || query.Limit > 200 {
			return UsageRecordQuery{}, fmt.Errorf("limit 必须是 1 到 200")
		}
	}
	return query, nil
}

func (s *server) handleUsageRecords(w http.ResponseWriter, r *http.Request) {
	query, err := parseUsageRecordQuery(r)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	page, err := s.config.Ledger.Records(r.Context(), query)
	if err != nil {
		writeAdminError(w, statusFromError(err), "usage_records_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *server) handleUsageExport(w http.ResponseWriter, r *http.Request) {
	query, err := parseUsageRecordQuery(r)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	name := fmt.Sprintf("usage-%s-%s.csv", query.From.Format("20060102T150405Z"), query.To.Format("20060102T150405Z"))
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	if err := s.config.Ledger.ExportRecords(r.Context(), query, w); err != nil {
		SetAccessLogError(r.Context(), err)
	}
}

func (s *server) handleRequestBody(w http.ResponseWriter, r *http.Request) {
	body, err := s.config.Ledger.RequestBody(r.Context(), r.PathValue("id"))
	if errors.Is(err, ErrRequestBodyNotFound) {
		writeAdminError(w, http.StatusNotFound, "request_body_not_found", err.Error())
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "request_body_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// bodyCapture 并发记录单向正文的前 requestBodyLimit 字节与原始总字节数
// mu 保护 data 与 size；发生截断时 result 会裁去末尾不完整的 UTF-8 序列
type bodyCapture struct {
	mu   sync.Mutex
	data strings.Builder
	size int64
}

func (capture *bodyCapture) add(data []byte) {
	capture.mu.Lock()
	capture.size += int64(len(data))
	if room := requestBodyLimit - capture.data.Len(); room > 0 {
		capture.data.Write(data[:min(room, len(data))])
	}
	capture.mu.Unlock()
}

func (capture *bodyCapture) result() (string, int64) {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	text := capture.data.String()
	if capture.size > int64(len(text)) {
		text = trimIncompleteUTF8(text)
	}
	return text, capture.size
}

// trimIncompleteUTF8 截断字节前缀时去掉末尾不完整的 UTF-8 多字节序列，不产生 U+FFFD
func trimIncompleteUTF8(text string) string {
	end := len(text)
	for cut := 1; cut < utf8.UTFMax && cut <= end; cut++ {
		start := end - cut
		if utf8.RuneStart(text[start]) {
			if utf8.FullRuneInString(text[start:end]) {
				return text
			}
			return text[:start]
		}
	}
	return text
}

type captureReader struct {
	io.ReadCloser
	capture *bodyCapture
}

func (reader *captureReader) Read(data []byte) (int, error) {
	count, err := reader.ReadCloser.Read(data)
	reader.capture.add(data[:count])
	return count, err
}

type captureWriter struct {
	http.ResponseWriter
	capture *bodyCapture
}

func (writer *captureWriter) Write(data []byte) (int, error) {
	count, err := writer.ResponseWriter.Write(data)
	writer.capture.add(data[:count])
	return count, err
}

func (writer *captureWriter) Unwrap() http.ResponseWriter {
	return writer.ResponseWriter
}

func (writer *captureWriter) setError(message string) {
	setAccessLogResponseError(writer.ResponseWriter, message)
}

// requestBodyMiddleware 在正文记录开启时捕获 POST 请求与响应的截断正文并写入账本；须位于 requestLoggingMiddleware 之内
func requestBodyMiddleware(ledger RequestLedger, next http.Handler) http.Handler {
	if ledger == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !ledger.BodyCapture() {
			next.ServeHTTP(w, r)
			return
		}
		request, response := &bodyCapture{}, &bodyCapture{}
		request.data.Grow(int(min(max(r.ContentLength, 0), requestBodyLimit)))
		r.Body = &captureReader{ReadCloser: r.Body, capture: request}
		next.ServeHTTP(&captureWriter{ResponseWriter: w, capture: response}, r)
		body := RequestBody{ID: r.Context().Value(accessLogContextKey{}).(*accessLogMetadata).id(), Time: time.Now().UTC()}
		body.Request, body.RequestSize = request.result()
		body.Response, body.ResponseSize = response.result()
		ledger.SaveBody(body)
	})
}
