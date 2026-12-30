package requestdb

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/pricing"
)

// stackLimit 是堆叠趋势单独显示的维度取值数，其余合并为其他
const stackLimit = 8

// recentWindow 是当前吞吐的统计窗口
const recentWindow = 5 * time.Minute

// entry 是参与汇总的一条原始记录或一组同键汇总
type entry struct {
	time            int64
	model           string
	account         string
	channel         string
	protocol        string
	apiKey          string
	state           string
	status          int
	requests        int64
	inputTokens     int64
	cachedTokens    int64
	reasoningTokens int64
	replyTokens     int64
	totalTokens     int64
	// long*Tokens 是输入超过长上下文阈值的请求的输入、缓存与输出 token，按长上下文分档计费
	longInputTokens  int64
	longCachedTokens int64
	longOutputTokens int64
	durationMS       int64
	firstEventMS     int64
	firstEvents      int64
	queueMS          int64
	duration         counts
	firstEvent       counts
	lastTime         int64
	// searches 是上游响应带有 Google 搜索依据的请求数
	searches          int64
	breakdown         int
	inputAudioTokens  int64
	inputMediaTokens  int64
	cachedAudioTokens int64
	cachedMediaTokens int64
	outputImageTokens int64
	outputVideoTokens int64
	outputAudioTokens int64
	outputImageCount  int64
	outputSongCount   int64
	audioSeconds      int64
	audioVideoSeconds int64
}

// markLong 在单条请求的输入超过长上下文阈值时把它的全部 token 记入长上下文分档，否则清零
func (value *entry) markLong() {
	value.longInputTokens, value.longCachedTokens, value.longOutputTokens = 0, 0, 0
	if value.inputTokens > pricing.LongContext {
		value.longInputTokens, value.longCachedTokens, value.longOutputTokens = value.inputTokens, value.cachedTokens, value.reasoningTokens+value.replyTokens
	}
}

func rowEntry(row *Row) *entry {
	value := &entry{
		time: row.Time.UnixMilli(), model: row.Model, account: row.Account, channel: row.Channel, protocol: row.Protocol,
		apiKey: row.APIKey, state: row.State, status: row.Status, requests: 1, inputTokens: row.InputTokens, cachedTokens: row.CachedTokens, reasoningTokens: row.ReasoningTokens,
		replyTokens: row.ReplyTokens, totalTokens: row.TotalTokens, durationMS: row.Duration.Milliseconds(),
		queueMS: row.Queue.Milliseconds(), duration: single(row.Duration.Milliseconds()), lastTime: row.Time.UnixMilli(),
	}
	value.markLong()
	if row.Searched {
		value.searches = 1
	}
	if row.HasBreakdown {
		value.breakdown = 1
	}
	value.inputAudioTokens, value.inputMediaTokens = row.InputAudioTokens, row.InputMediaTokens
	value.cachedAudioTokens, value.cachedMediaTokens = row.CachedAudioTokens, row.CachedMediaTokens
	value.outputImageTokens, value.outputVideoTokens, value.outputAudioTokens = row.OutputImageTokens, row.OutputVideoTokens, row.OutputAudioTokens
	value.outputImageCount, value.outputSongCount = row.OutputImageCount, row.OutputSongCount
	value.audioSeconds, value.audioVideoSeconds = row.AudioSeconds, row.AudioVideoSeconds
	if first := row.FirstEvent.Milliseconds(); first > 0 {
		value.firstEventMS, value.firstEvents, value.firstEvent = first, 1, single(first)
	}
	return value
}

// clone 返回不与扫描缓冲共享分布的副本
func (value *entry) clone() *entry {
	copied := *value
	copied.duration, copied.firstEvent = slices.Clone(value.duration), slices.Clone(value.firstEvent)
	return &copied
}

func (value *entry) combine(other *entry) {
	value.requests += other.requests
	value.inputTokens += other.inputTokens
	value.cachedTokens += other.cachedTokens
	value.reasoningTokens += other.reasoningTokens
	value.replyTokens += other.replyTokens
	value.totalTokens += other.totalTokens
	value.longInputTokens += other.longInputTokens
	value.longCachedTokens += other.longCachedTokens
	value.longOutputTokens += other.longOutputTokens
	value.durationMS += other.durationMS
	value.firstEventMS += other.firstEventMS
	value.firstEvents += other.firstEvents
	value.queueMS += other.queueMS
	value.duration = mergeCounts(value.duration, other.duration)
	value.firstEvent = mergeCounts(value.firstEvent, other.firstEvent)
	value.lastTime = max(value.lastTime, other.lastTime)
	value.searches += other.searches
	value.inputAudioTokens += other.inputAudioTokens
	value.inputMediaTokens += other.inputMediaTokens
	value.cachedAudioTokens += other.cachedAudioTokens
	value.cachedMediaTokens += other.cachedMediaTokens
	value.outputImageTokens += other.outputImageTokens
	value.outputVideoTokens += other.outputVideoTokens
	value.outputAudioTokens += other.outputAudioTokens
	value.outputImageCount += other.outputImageCount
	value.outputSongCount += other.outputSongCount
	value.audioSeconds += other.audioSeconds
	value.audioVideoSeconds += other.audioVideoSeconds
}

func statusText(code int) string {
	switch code {
	case 0:
		return "0"
	case 200:
		return "200"
	case 400:
		return "400"
	case 401:
		return "401"
	case 403:
		return "403"
	case 404:
		return "404"
	case 429:
		return "429"
	case 499:
		return "499"
	case 500:
		return "500"
	case 502:
		return "502"
	case 503:
		return "503"
	case 504:
		return "504"
	}
	return strconv.Itoa(code)
}

func (value *entry) dimension(name string) string {
	switch name {
	case "model":
		return value.model
	case "account":
		return value.account
	case "channel":
		return value.channel
	case "protocol":
		return value.protocol
	case "api_key":
		return value.apiKey
	case "state":
		return value.state
	case "status":
		return statusText(value.status)
	}
	return ""
}

// aggregate 累计一组条目；耗时与首个事件只统计成功请求，工具调用、输出上限与上游终止都计为成功
type aggregate struct {
	requests        int64
	succeeded       int64
	failed          int64
	canceled        int64
	rateLimited     int64
	inputTokens     int64
	cachedTokens    int64
	reasoningTokens int64
	replyTokens     int64
	totalTokens     int64
	durationMS      int64
	firstEventMS    int64
	firstEvents     int64
	queueMS         int64
	duration        dense
	firstEvent      dense
	lastTime        int64
	searches        int64
}

func (total *aggregate) add(value *entry) {
	total.requests += value.requests
	switch value.state {
	case "failed":
		total.failed += value.requests
	case "cancelled":
		total.canceled += value.requests
	default:
		total.succeeded += value.requests
		total.durationMS += value.durationMS
		total.firstEventMS += value.firstEventMS
		total.firstEvents += value.firstEvents
		total.duration.add(value.duration)
		total.firstEvent.add(value.firstEvent)
	}
	if value.status == 429 {
		total.rateLimited += value.requests
	}
	total.inputTokens += value.inputTokens
	total.cachedTokens += value.cachedTokens
	total.reasoningTokens += value.reasoningTokens
	total.replyTokens += value.replyTokens
	total.totalTokens += value.totalTokens
	total.queueMS += value.queueMS
	total.lastTime = max(total.lastTime, value.lastTime)
	total.searches += value.searches
}

func (total *aggregate) stats() api.UsageStats {
	stats := api.UsageStats{
		Requests: total.requests, Succeeded: total.succeeded, Failed: total.failed, Canceled: total.canceled,
		RateLimited: total.rateLimited, InputTokens: total.inputTokens, CachedTokens: total.cachedTokens, ReasoningTokens: total.reasoningTokens,
		ReplyTokens: total.replyTokens, TotalTokens: total.totalTokens, Searches: total.searches,
	}
	if total.succeeded > 0 {
		stats.Duration = latency(total.durationMS, total.succeeded, &total.duration)
	}
	if total.firstEvents > 0 {
		stats.FirstEvent = latency(total.firstEventMS, total.firstEvents, &total.firstEvent)
	}
	if total.requests > 0 {
		stats.QueueAvgMS = float64(total.queueMS) / float64(total.requests)
	}
	if total.lastTime > 0 {
		last := time.UnixMilli(total.lastTime).UTC()
		stats.LastAt = &last
	}
	return stats
}

func latency(sum int64, count int64, distribution *dense) api.UsageLatency {
	values := distribution.quantiles(0.5, 0.95, 0.99)
	return api.UsageLatency{AvgMS: float64(sum) / float64(count), P50MS: values[0], P95MS: values[1], P99MS: values[2]}
}

type source int

const (
	fromRequests source = iota
	fromHours
	fromDays
)

func (from source) table() (string, string) {
	switch from {
	case fromHours:
		return "hours", "start"
	case fromDays:
		return "days", "start"
	}
	return "requests", "time"
}

// segment 是从同一来源读取的半开时间段 [from, to)（Unix 毫秒）
type segment struct {
	from   int64
	to     int64
	source source
}

// localDay 返回包含该时间的服务器本地日起止毫秒；夏令时跳过零点时以 time.Date 归一化后的时刻为界
func localDay(at int64) (int64, int64) {
	year, month, day := time.UnixMilli(at).In(time.Local).Date()
	midnight := func(offset int) int64 { return time.Date(year, month, day+offset, 0, 0, 0, 0, time.Local).UnixMilli() }
	if next := midnight(1); at >= next {
		return next, midnight(2)
	}
	return midnight(0), midnight(1)
}

// bucketStarts 返回覆盖 [from, to) 的对齐分桶起点；按天分桶按时区自然日对齐，其余按查询起点的时区偏移对齐
func bucketStarts(from, to time.Time, size time.Duration, location *time.Location) []int64 {
	var starts []int64
	if size >= 24*time.Hour {
		year, month, day := from.In(location).Date()
		for offset := 0; ; offset++ {
			start := time.Date(year, month, day+offset, 0, 0, 0, 0, location)
			if !start.Before(to) {
				return starts
			}
			starts = append(starts, start.UnixMilli())
		}
	}
	_, offset := from.In(location).Zone()
	step, shift := size.Milliseconds(), int64(offset)*1000
	for at := floorDiv(from.UnixMilli()+shift, step)*step - shift; at < to.UnixMilli(); at += step {
		starts = append(starts, at)
	}
	return starts
}

func bucketIndex(starts []int64, at int64) int {
	return sort.Search(len(starts), func(index int) bool { return starts[index] > at }) - 1
}

// sameBucket 判断 [from, to) 是否落在单个分桶内，没有分桶时视为同一分桶
func sameBucket(starts []int64, from, to int64) bool {
	return starts == nil || bucketIndex(starts, from) == bucketIndex(starts, to-1)
}

func appendSegment(segments []segment, part segment) []segment {
	if count := len(segments); count > 0 && segments[count-1].source == part.source && segments[count-1].to == part.from {
		segments[count-1].to = part.to
		return segments
	}
	return append(segments, part)
}

// samePriceWindow 判断 (from, to) 开区间内没有单价切换时刻
func samePriceWindow(cuts []int64, from, to int64) bool {
	return !slices.ContainsFunc(cuts, func(cut int64) bool { return cut > from && cut < to })
}

// priceCuts 返回严格落在开区间 (from, to) 内的单价切换时刻（Unix 毫秒）
func priceCuts(from, to int64) []int64 {
	var cuts []int64
	for _, at := range pricing.Boundaries(time.UnixMilli(from), time.UnixMilli(to)) {
		cuts = append(cuts, at.UnixMilli())
	}
	return cuts
}

// plan 把 [from, to) 切成连续段：完整落在范围、单个分桶与单个单价区间内的服务器本地日读取日汇总，其余部分按 planHours 切分；cuts 是单价切换时刻
func plan(from, to int64, starts, cuts []int64) []segment {
	var segments []segment
	for start, end := localDay(from); start < to; start, end = localDay(end) {
		if start >= from && end <= to && sameBucket(starts, start, end) && samePriceWindow(cuts, start, end) {
			segments = appendSegment(segments, segment{from: start, to: end, source: fromDays})
			continue
		}
		for _, part := range planHours(max(start, from), min(end, to), starts, cuts) {
			segments = appendSegment(segments, part)
		}
	}
	return segments
}

// planHours 把 [from, to) 切成连续段：完整落在范围、单个分桶与单个单价区间内的整小时读取小时汇总，其余读取原始记录
func planHours(from, to int64, starts, cuts []int64) []segment {
	var segments []segment
	for hour := floorDiv(from, hourMS) * hourMS; hour < to; hour += hourMS {
		end, part := hour+hourMS, segment{from: max(hour, from), to: min(hour+hourMS, to)}
		if hour >= from && end <= to && sameBucket(starts, hour, end) && samePriceWindow(cuts, hour, end) {
			part.source = fromHours
		}
		segments = appendSegment(segments, part)
	}
	return segments
}

// filterSQL 返回维度筛选的 SQL 条件与参数，维度名同时是三张表的列名
func filterSQL(filters api.UsageFilters) (string, []any) {
	var clause strings.Builder
	var args []any
	for _, dimension := range api.UsageDimensions {
		values := filters[dimension]
		if len(values) == 0 {
			continue
		}
		clause.WriteString(" AND " + dimension + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(values)), ",") + ")")
		for _, value := range values {
			args = append(args, value)
		}
	}
	return clause.String(), args
}

// scan 读取一个时间段内符合筛选的条目；visit 收到的条目在返回后会被复用
func (store *Store) scan(ctx context.Context, part segment, filters api.UsageFilters, visit func(*entry)) error {
	clause, filterArgs := filterSQL(filters)
	args := append([]any{part.from, part.to}, filterArgs...)
	table, column := part.source.table()
	value := &entry{}
	if part.source != fromRequests {
		rows, err := store.db.QueryContext(ctx, `SELECT start, model, account, channel, protocol, api_key, state, status, requests,
 input_tokens, cached_tokens, reasoning_tokens, reply_tokens, total_tokens,
 long_input_tokens, long_cached_tokens, long_output_tokens, duration_ms, first_event_ms, first_events, queue_ms,
 duration_hist, first_event_hist, last_time, searches, breakdown,
 input_audio_tokens, input_media_tokens, cached_audio_tokens, cached_media_tokens,
 output_image_tokens, output_video_tokens, output_audio_tokens, output_image_count, output_song_count,
 audio_seconds, audio_video_seconds FROM `+table+` WHERE `+column+` >= ? AND `+column+` < ?`+clause, args...)
		if err != nil {
			return err
		}
		var durations, firstEvents []byte
		var durBuf, firstBuf counts
		for rows.Next() {
			if err := rows.Scan(&value.time, &value.model, &value.account, &value.channel, &value.protocol, &value.apiKey, &value.state,
				&value.status, &value.requests, &value.inputTokens, &value.cachedTokens, &value.reasoningTokens, &value.replyTokens,
				&value.totalTokens, &value.longInputTokens, &value.longCachedTokens, &value.longOutputTokens,
				&value.durationMS, &value.firstEventMS, &value.firstEvents, &value.queueMS, &durations, &firstEvents,
				&value.lastTime, &value.searches, &value.breakdown,
				&value.inputAudioTokens, &value.inputMediaTokens, &value.cachedAudioTokens, &value.cachedMediaTokens,
				&value.outputImageTokens, &value.outputVideoTokens, &value.outputAudioTokens, &value.outputImageCount, &value.outputSongCount,
				&value.audioSeconds, &value.audioVideoSeconds); err != nil {
				return errors.Join(err, rows.Close())
			}
			if durBuf, err = decodeCountsInto(durations, durBuf); err != nil {
				return errors.Join(err, rows.Close())
			}
			if firstBuf, err = decodeCountsInto(firstEvents, firstBuf); err != nil {
				return errors.Join(err, rows.Close())
			}
			value.duration, value.firstEvent = durBuf, firstBuf
			visit(value)
		}
		return errors.Join(rows.Err(), rows.Close())
	}
	rows, err := store.db.QueryContext(ctx, `SELECT time, model, account, channel, protocol, api_key, state, status,
 duration_ms, first_event_ms, queue_ms, input_tokens, reasoning_tokens, reply_tokens, total_tokens, cached_tokens, search, breakdown,
 input_audio_tokens, input_media_tokens, cached_audio_tokens, cached_media_tokens,
 output_image_tokens, output_video_tokens, output_audio_tokens, output_image_count, output_song_count,
 audio_seconds, audio_video_seconds
 FROM requests WHERE time >= ? AND time < ? AND `+usageRows+clause, args...)
	if err != nil {
		return err
	}
	var duration, firstEvent [1]bucketCount
	value.requests = 1
	for rows.Next() {
		if err := rows.Scan(&value.time, &value.model, &value.account, &value.channel, &value.protocol, &value.apiKey, &value.state,
			&value.status, &value.durationMS, &value.firstEventMS, &value.queueMS, &value.inputTokens, &value.reasoningTokens, &value.replyTokens,
			&value.totalTokens, &value.cachedTokens, &value.searches, &value.breakdown,
			&value.inputAudioTokens, &value.inputMediaTokens, &value.cachedAudioTokens, &value.cachedMediaTokens,
			&value.outputImageTokens, &value.outputVideoTokens, &value.outputAudioTokens, &value.outputImageCount, &value.outputSongCount,
			&value.audioSeconds, &value.audioVideoSeconds); err != nil {
			return errors.Join(err, rows.Close())
		}
		value.markLong()
		value.lastTime = value.time
		duration[0] = bucketCount{bucket: histogramBucket(value.durationMS), count: 1}
		value.duration, value.firstEvent, value.firstEvents = duration[:], nil, 0
		if value.firstEventMS > 0 {
			firstEvent[0] = bucketCount{bucket: histogramBucket(value.firstEventMS), count: 1}
			value.firstEvent, value.firstEvents = firstEvent[:], 1
		}
		visit(value)
	}
	return errors.Join(rows.Err(), rows.Close())
}

// scanAll 依次读取各时间段内符合筛选的条目
func (store *Store) scanAll(ctx context.Context, segments []segment, filters api.UsageFilters, visit func(*entry)) error {
	for _, part := range segments {
		if err := store.scan(ctx, part, filters, visit); err != nil {
			return err
		}
	}
	return nil
}

// cost 是一段时间内按 API 单价估算的美元费用、各分桶与各 API key 的费用，以及有 token 但没有单价的模型
type cost struct {
	total    float64
	buckets  []float64
	keys     map[string]float64
	unpriced map[string]bool
	longCtx  map[string]bool
}

// add 按条目的长上下文分档与模态或计数明细累加估算费用，bucket 不小于 0 时同时累加到该分桶；汇总条目由 plan 保证不跨分桶与单价切换，与逐条请求计价相同
func (target *cost) add(value *entry, bucket int) {
	output := value.reasoningTokens + value.replyTokens
	hasLong, known := target.longCtx[value.model]
	if !known {
		hasLong = pricing.HasLongContext(value.model)
		if target.longCtx == nil {
			target.longCtx = map[string]bool{}
		}
		target.longCtx[value.model] = hasLong
	}
	at := time.UnixMilli(value.time)
	var amount float64
	var isUnpriced bool
	if hasLong {
		amount, isUnpriced = pricing.UsageCost(value.model, at, false, pricing.Usage{
			Input: value.inputTokens - value.longInputTokens, Cached: value.cachedTokens - value.longCachedTokens,
			Output: output - value.longOutputTokens, Breakdown: value.breakdown != 0,
		})
		if value.longInputTokens != 0 || value.longCachedTokens != 0 || value.longOutputTokens != 0 {
			longAmount, longUnpriced := pricing.UsageCost(value.model, at, true, pricing.Usage{
				Input: value.longInputTokens, Cached: value.longCachedTokens,
				Output: value.longOutputTokens, Breakdown: value.breakdown != 0,
			})
			amount += longAmount
			isUnpriced = isUnpriced || longUnpriced
		}
	} else {
		amount, isUnpriced = pricing.UsageCost(value.model, at, false, pricing.Usage{
			Input: value.inputTokens, Cached: value.cachedTokens,
			InputAudio: value.inputAudioTokens, CachedAudio: value.cachedAudioTokens,
			InputMedia: value.inputMediaTokens, CachedMedia: value.cachedMediaTokens,
			Output: output, OutputImage: value.outputImageTokens, OutputVideo: value.outputVideoTokens, OutputAudio: value.outputAudioTokens,
			OutputImageCount: value.outputImageCount, OutputSongCount: value.outputSongCount,
			AudioSeconds: value.audioSeconds, AudioVideoSeconds: value.audioVideoSeconds,
			Breakdown: value.breakdown != 0,
		})
	}
	if isUnpriced {
		target.unpriced[value.model] = true
	}
	target.total += amount
	if target.keys != nil {
		target.keys[value.apiKey] += amount
	}
	if bucket >= 0 {
		target.buckets[bucket] += amount
	}
}

var usageDimensions = append(slices.Clone(api.UsageDimensions), "status")

// Usage 返回时间范围内的汇总、上一周期、估算费用、逐桶趋势、堆叠序列、分项与筛选候选
func (store *Store) Usage(ctx context.Context, query api.UsageQuery) (api.UsageReport, error) {
	now := time.Now()
	from, to := query.From.UnixMilli(), query.To.UnixMilli()
	starts := bucketStarts(query.From, query.To, query.Bucket, query.Location)
	totals := &aggregate{}
	buckets := make([]*aggregate, len(starts))
	for index := range buckets {
		buckets[index] = &aggregate{}
	}
	groups := map[string]map[string]*aggregate{}
	for _, dimension := range usageDimensions {
		groups[dimension] = map[string]*aggregate{}
	}
	stack := map[string][][2]int64{}
	add := func(target map[string]*aggregate, key string, value *entry) {
		if target[key] == nil {
			target[key] = &aggregate{}
		}
		target[key].add(value)
	}
	byModel := groups["model"]
	byAccount := groups["account"]
	byChannel := groups["channel"]
	byProtocol := groups["protocol"]
	byAPIKey := groups["api_key"]
	byState := groups["state"]
	byStatus := groups["status"]
	current := cost{buckets: make([]float64, len(starts)), keys: map[string]float64{}, unpriced: map[string]bool{}, longCtx: map[string]bool{}}
	lastBucketTime := int64(-1)
	lastBucketIdx := -1
	visit := func(value *entry) {
		index := lastBucketIdx
		if value.time != lastBucketTime || index < 0 {
			index = bucketIndex(starts, value.time)
			lastBucketTime, lastBucketIdx = value.time, index
		}
		totals.add(value)
		buckets[index].add(value)
		current.add(value, index)
		add(byModel, value.model, value)
		add(byAccount, value.account, value)
		add(byChannel, value.channel, value)
		add(byProtocol, value.protocol, value)
		add(byAPIKey, value.apiKey, value)
		add(byState, value.state, value)
		add(byStatus, statusText(value.status), value)
		key := value.dimension(query.Stack)
		series := stack[key]
		if series == nil {
			series = make([][2]int64, len(starts))
			stack[key] = series
		}
		series[index][0] += value.requests
		series[index][1] += value.totalTokens
	}
	// 本期、上一周期、当前吞吐与上游调用各自累计，互不共用变量，并行读取
	segments := plan(from, to, starts, priceCuts(from, to))
	previous, recent := &aggregate{}, &aggregate{}
	before := cost{unpriced: map[string]bool{}}
	var attempts []api.UsagePair
	reads, readCtx := errgroup.WithContext(ctx)
	reads.Go(func() error { return store.scanAll(readCtx, segments, query.Filters, visit) })
	reads.Go(func() error {
		return store.scanAll(readCtx, plan(from-(to-from), from, nil, priceCuts(from-(to-from), from)), query.Filters, func(value *entry) {
			previous.add(value)
			before.add(value, -1)
		})
	})
	reads.Go(func() error {
		return store.scan(readCtx, segment{from: now.Add(-recentWindow).UnixMilli(), to: now.UnixMilli() + 1}, query.Filters, recent.add)
	})
	reads.Go(func() (err error) {
		attempts, err = store.usagePairAttempts(readCtx, query)
		return err
	})
	if err := reads.Wait(); err != nil {
		return api.UsageReport{}, err
	}
	upstream := map[string]map[string]*api.UsageUpstream{"account": {}, "model": {}}
	addUpstream := func(dimension, key string, stats api.UsageStats) {
		total := upstream[dimension][key]
		if total == nil {
			total = &api.UsageUpstream{}
			upstream[dimension][key] = total
		}
		total.Calls += stats.Requests
		total.Succeeded += stats.Succeeded
		total.Failed += stats.Failed
		total.Canceled += stats.Canceled
	}
	for _, pair := range attempts {
		addUpstream("account", pair.Account, pair.UsageStats)
		addUpstream("model", pair.Model, pair.UsageStats)
	}
	unpriced := slices.AppendSeq([]string{}, maps.Keys(current.unpriced))
	slices.Sort(unpriced)
	report := api.UsageReport{
		From: query.From.UTC(), To: query.To.UTC(), BucketSeconds: int64(query.Bucket / time.Second), GeneratedAt: now.UTC(),
		Totals: totals.stats(), Previous: previous.stats(), Cost: current.total, PreviousCost: before.total, APIKeyCost: current.keys,
		UnpricedModels: unpriced, StackBy: query.Stack,
		Recent:  api.UsageRecent{Minutes: int(recentWindow / time.Minute), Requests: recent.requests, Tokens: recent.totalTokens},
		Buckets: make([]api.UsageBucket, len(starts)), Groups: map[string][]api.UsageGroup{},
	}
	for index, start := range starts {
		report.Buckets[index] = api.UsageBucket{At: time.UnixMilli(start).UTC(), Cost: current.buckets[index], UsageStats: buckets[index].stats()}
	}
	for _, dimension := range usageDimensions {
		report.Groups[dimension] = rankGroups(groups[dimension])
		if dimension == query.Stack {
			report.Series = stackSeries(report.Groups[dimension], stack, len(starts))
		}
		if calls, ok := upstream[dimension]; ok {
			for index := range report.Groups[dimension] {
				group := &report.Groups[dimension][index]
				group.Upstream = cmp.Or(calls[group.Key], &api.UsageUpstream{})
			}
			for _, key := range slices.Sorted(maps.Keys(calls)) {
				if groups[dimension][key] == nil {
					report.Groups[dimension] = append(report.Groups[dimension], api.UsageGroup{Key: key, Upstream: calls[key]})
				}
			}
		}
	}
	var latest sql.NullInt64
	if err := store.db.QueryRowContext(ctx, `SELECT MAX(time) FROM requests WHERE `+usageRows).Scan(&latest); err != nil {
		return api.UsageReport{}, err
	}
	if latest.Valid {
		at := time.UnixMilli(latest.Int64).UTC()
		report.LatestAt = &at
	}
	if clause, _ := filterSQL(query.Filters); clause != "" {
		options, err := store.options(ctx, segments)
		if err != nil {
			return api.UsageReport{}, err
		}
		report.Options = options
		return report, nil
	}
	report.Options = map[string][]string{}
	for _, dimension := range api.UsageDimensions {
		report.Options[dimension] = optionValues(groups[dimension])
	}
	return report, nil
}

// optionValues 返回维度取值的升序列表，没有取值时为空切片，输出 []
func optionValues[V any](values map[string]V) []string {
	if len(values) == 0 {
		return []string{}
	}
	return slices.Sorted(maps.Keys(values))
}

// UsagePairs 返回时间范围内符合筛选的账户与模型组合汇总，按请求数降序、账户与模型升序排列
//
// query.Attempts 为 true 时改为按实际发往上游的生成尝试汇总，并排除 CountTokens 路径
func (store *Store) UsagePairs(ctx context.Context, query api.UsageQuery) ([]api.UsagePair, error) {
	if query.Attempts {
		return store.usagePairAttempts(ctx, query)
	}
	totals := map[[2]string]*aggregate{}
	visit := func(value *entry) {
		key := [2]string{value.account, value.model}
		if totals[key] == nil {
			totals[key] = &aggregate{}
		}
		totals[key].add(value)
	}
	if err := store.scanAll(ctx, plan(query.From.UnixMilli(), query.To.UnixMilli(), nil, nil), query.Filters, visit); err != nil {
		return nil, err
	}
	return sortUsagePairs(totals), nil
}

// usageRows 选出计入用量的请求，与 isCountTokensPath 取反一致：只计 token 的请求不进入统计、请求记录与导出
const usageRows = `path NOT LIKE '%:countTokens' AND path NOT LIKE '%/count_tokens' AND path NOT LIKE '%/input_tokens'`

// isCountTokensPath 判断请求路径属于只计 token、不消耗生成额度的 CountTokens 入口
func isCountTokensPath(path string) bool {
	return strings.HasSuffix(path, ":countTokens") || strings.HasSuffix(path, "/count_tokens") || strings.HasSuffix(path, "/input_tokens")
}

// finalAttemptRecorded 判断 upstream_calls 为空时，最终归属账户的这次尝试是否已记录在 attempts 中
func finalAttemptRecorded(account, state, rowErr string, firstEventMS int64, attempts []api.RequestAttempt) bool {
	if len(attempts) == 0 || (state != "failed" && state != "cancelled") {
		return false
	}
	if firstEventMS == 0 {
		return true
	}
	last := attempts[len(attempts)-1]
	return last.Account == account && !last.Superseded && last.Error == rowErr
}

// upstreamCallModel 返回上游调用记录自身的成员模型，旧行没有该字段时回退为请求行模型
func upstreamCallModel(call api.UpstreamCall, rowModel string) string {
	if model := strings.TrimSpace(call.Model); model != "" {
		return model
	}
	return rowModel
}

// deriveUpstreamCalls 在 upstream_calls 为空时由 attempts（排除冷却跳过项）与最终归属账户推导实际发往上游的生成调用
func deriveUpstreamCalls(account, channel, state, rowErr string, status int, firstEventMS int64, attempts []api.RequestAttempt) []api.UpstreamCall {
	calls := make([]api.UpstreamCall, 0, len(attempts)+1)
	for _, attempt := range attempts {
		if attempt.Account == "" || strings.Contains(attempt.Error, "账户已进入冷却") {
			continue
		}
		call := api.UpstreamCall{Account: attempt.Account, Model: attempt.Model, Channel: attempt.Channel}
		if attempt.Superseded {
			call.State = "cancelled"
		} else {
			call.State = "failed"
			call.RateLimited = strings.Contains(attempt.Error, "HTTP 429")
		}
		calls = append(calls, call)
	}
	if account != "" && !finalAttemptRecorded(account, state, rowErr, firstEventMS, attempts) {
		callState := "completed"
		if state == "failed" || state == "cancelled" {
			callState = state
		}
		calls = append(calls, api.UpstreamCall{Account: account, Channel: channel, State: callState, RateLimited: status == 429})
	}
	return calls
}

// rowUpstreamCalls 返回单条请求实际发往上游的生成调用列表，CountTokens 路径返回 nil
//
//   - rawUpstreamCalls 非空时直接解析其 JSON
//   - rawUpstreamCalls 为空时由 rawAttempts（排除冷却跳过项）与最终归属账户推导
func rowUpstreamCalls(path, account, channel, state, rowErr string, status int, firstEventMS int64, rawAttempts, rawUpstreamCalls string) ([]api.UpstreamCall, error) {
	if isCountTokensPath(path) {
		return nil, nil
	}
	if rawUpstreamCalls != "" {
		if rawUpstreamCalls == "[]" {
			return nil, nil
		}
		var calls []api.UpstreamCall
		if err := json.Unmarshal([]byte(rawUpstreamCalls), &calls); err != nil {
			return nil, err
		}
		return calls, nil
	}
	var attempts []api.RequestAttempt
	if rawAttempts != "" && rawAttempts != "[]" {
		if err := json.Unmarshal([]byte(rawAttempts), &attempts); err != nil {
			return nil, err
		}
	}
	return deriveUpstreamCalls(account, channel, state, rowErr, status, firstEventMS, attempts), nil
}

// usagePairAttempts 按每次实际发往上游的生成调用汇总账户与模型组合：整日与整小时读取 attempt_days 与 attempt_hours，不足整小时的边缘回落扫描 requests
func (store *Store) usagePairAttempts(ctx context.Context, query api.UsageQuery) ([]api.UsagePair, error) {
	totals := map[[2]string]*aggregate{}
	pairFor := func(account, model string) *aggregate {
		key := [2]string{account, model}
		if totals[key] == nil {
			totals[key] = &aggregate{}
		}
		return totals[key]
	}
	rollupClause, rollupArgs := filterSQL(query.Filters)
	var edgeClause string
	var edgeFilterArgs []any
	edgePrepared := false
	accountFilter := query.Filters["account"]
	channelFilter := query.Filters["channel"]
	match := func(allowed []string, value string) bool {
		return len(allowed) == 0 || slices.Contains(allowed, value)
	}
	for _, part := range plan(query.From.UnixMilli(), query.To.UnixMilli(), nil, nil) {
		if part.source != fromRequests {
			table := "attempt_hours"
			if part.source == fromDays {
				table = "attempt_days"
			}
			args := append([]any{part.from, part.to}, rollupArgs...)
			rows, err := store.db.QueryContext(ctx, `SELECT account, model, SUM(requests), SUM(succeeded), SUM(failed), SUM(canceled), SUM(rate_limited),
 SUM(input_tokens), SUM(cached_tokens), SUM(reasoning_tokens), SUM(reply_tokens), SUM(total_tokens), MAX(last_time)
 FROM `+table+` WHERE start >= ? AND start < ?`+rollupClause+` GROUP BY account, model`, args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var account, model string
				var requests, succeeded, failed, canceled, rateLimited int64
				var inputTokens, cachedTokens, reasoningTokens, replyTokens, totalTokens, lastTime int64
				if err := rows.Scan(&account, &model, &requests, &succeeded, &failed, &canceled, &rateLimited,
					&inputTokens, &cachedTokens, &reasoningTokens, &replyTokens, &totalTokens, &lastTime); err != nil {
					return nil, errors.Join(err, rows.Close())
				}
				total := pairFor(account, model)
				total.requests += requests
				total.succeeded += succeeded
				total.failed += failed
				total.canceled += canceled
				total.rateLimited += rateLimited
				total.inputTokens += inputTokens
				total.cachedTokens += cachedTokens
				total.reasoningTokens += reasoningTokens
				total.replyTokens += replyTokens
				total.totalTokens += totalTokens
				total.lastTime = max(total.lastTime, lastTime)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return nil, err
			}
			continue
		}
		if !edgePrepared {
			sqlFilters := api.UsageFilters{}
			for _, dimension := range api.UsageDimensions {
				if dimension == "account" || dimension == "channel" {
					continue
				}
				if values := query.Filters[dimension]; len(values) > 0 {
					sqlFilters[dimension] = values
				}
			}
			edgeClause, edgeFilterArgs = filterSQL(sqlFilters)
			edgePrepared = true
		}
		args := append([]any{part.from, part.to}, edgeFilterArgs...)
		rows, err := store.db.QueryContext(ctx, `SELECT time, path, model, account, channel, state, status, first_event_ms, error, attempts, upstream_calls,
 input_tokens, cached_tokens, reasoning_tokens, reply_tokens, total_tokens
 FROM requests WHERE time >= ? AND time < ?`+edgeClause, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rowTime, firstEventMS, inputTokens, cachedTokens, reasoningTokens, replyTokens, totalTokens int64
			var path, model, account, channel, state, rowErr, rawAttempts, rawUpstreamCalls string
			var status int
			if err := rows.Scan(&rowTime, &path, &model, &account, &channel, &state, &status, &firstEventMS, &rowErr, &rawAttempts, &rawUpstreamCalls,
				&inputTokens, &cachedTokens, &reasoningTokens, &replyTokens, &totalTokens); err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			if model == "" {
				continue
			}
			calls, err := rowUpstreamCalls(path, account, channel, state, rowErr, status, firstEventMS, rawAttempts, rawUpstreamCalls)
			if err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			if len(calls) == 0 {
				continue
			}
			hasFinalAccount := false
			for _, call := range calls {
				if call.Account == "" || !match(accountFilter, call.Account) || !match(channelFilter, call.Channel) {
					continue
				}
				callModel := upstreamCallModel(call, model)
				if call.Account == account && call.Channel == channel && callModel == model {
					hasFinalAccount = true
				}
				total := pairFor(call.Account, callModel)
				total.requests++
				switch call.State {
				case "failed":
					total.failed++
				case "cancelled":
					total.canceled++
				default:
					total.succeeded++
				}
				if call.RateLimited {
					total.rateLimited++
				}
				total.lastTime = max(total.lastTime, rowTime)
			}
			if !hasFinalAccount || account == "" || !match(accountFilter, account) || !match(channelFilter, channel) {
				continue
			}
			total := pairFor(account, model)
			total.inputTokens += inputTokens
			total.cachedTokens += cachedTokens
			total.reasoningTokens += reasoningTokens
			total.replyTokens += replyTokens
			total.totalTokens += totalTokens
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	return sortUsagePairs(totals), nil
}

func sortUsagePairs(totals map[[2]string]*aggregate) []api.UsagePair {
	pairs := make([]api.UsagePair, 0, len(totals))
	for key, total := range totals {
		pairs = append(pairs, api.UsagePair{Account: key[0], Model: key[1], UsageStats: total.stats()})
	}
	slices.SortFunc(pairs, func(a, b api.UsagePair) int {
		return cmp.Or(cmp.Compare(b.Requests, a.Requests), strings.Compare(a.Account, b.Account), strings.Compare(a.Model, b.Model))
	})
	return pairs
}

func rankGroups(values map[string]*aggregate) []api.UsageGroup {
	groups := make([]api.UsageGroup, 0, len(values))
	for key, total := range values {
		groups = append(groups, api.UsageGroup{Key: key, UsageStats: total.stats()})
	}
	slices.SortFunc(groups, func(a, b api.UsageGroup) int {
		return cmp.Or(cmp.Compare(b.Requests, a.Requests), strings.Compare(a.Key, b.Key))
	})
	return groups
}

func stackSeries(ranked []api.UsageGroup, values map[string][][2]int64, buckets int) []api.UsageSeries {
	series := []api.UsageSeries{}
	for index, group := range ranked {
		if index < stackLimit {
			series = append(series, api.UsageSeries{Key: group.Key, Requests: make([]int64, buckets), Tokens: make([]int64, buckets)})
		} else if index == stackLimit {
			series = append(series, api.UsageSeries{Other: true, Requests: make([]int64, buckets), Tokens: make([]int64, buckets)})
		}
		target := &series[len(series)-1]
		for bucket, value := range values[group.Key] {
			target.Requests[bucket] += value[0]
			target.Tokens[bucket] += value[1]
		}
	}
	return series
}

// options 返回各段内维度出现过的取值，带筛选的查询用它列出不受筛选影响的候选
func (store *Store) options(ctx context.Context, segments []segment) (map[string][]string, error) {
	seen := map[string]map[string]struct{}{}
	for _, dimension := range api.UsageDimensions {
		seen[dimension] = map[string]struct{}{}
	}
	values := make([]string, len(api.UsageDimensions))
	targets := make([]any, len(values))
	for index := range values {
		targets[index] = &values[index]
	}
	for _, part := range segments {
		table, column := part.source.table()
		statement := `SELECT DISTINCT ` + strings.Join(api.UsageDimensions, ", ") + ` FROM ` + table + ` WHERE ` + column + ` >= ? AND ` + column + ` < ?`
		if part.source == fromRequests {
			statement += ` AND ` + usageRows
		}
		rows, err := store.db.QueryContext(ctx, statement, part.from, part.to)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			if err := rows.Scan(targets...); err != nil {
				return nil, errors.Join(err, rows.Close())
			}
			for index, dimension := range api.UsageDimensions {
				seen[dimension][values[index]] = struct{}{}
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
	}
	options := map[string][]string{}
	for dimension, values := range seen {
		options[dimension] = optionValues(values)
	}
	return options, nil
}
