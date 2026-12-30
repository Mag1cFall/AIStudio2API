package requestdb

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// pacificQuotaTZ 是 Google 每日配额重置所用的太平洋时区
const pacificQuotaTZ = "America/Los_Angeles"

// quotaLimitDays 与 quotaLimitAge 是估算每日上限所用的窗口：每个模型最近 14 个有撞限的配额日以内，且不早于 30 天
const (
	quotaLimitDays = 14
	quotaLimitAge  = 30 * 24 * time.Hour
)

// quotaRowsWhere 与 requests_quota 索引共用，读取每日指标、套餐重置和搜索记录。
const quotaRowsWhere = `(instr(attempts, '_per_user') OR instr(error, '_per_user')
 OR instr(attempts, 'resets in ') OR instr(error, 'resets in ') OR instr(upstream_calls, '"search":true'))`

// quotaArchiveKey 标识历史配额日扫描缓存：当前配额日的起点、最早一条记录的时刻，以及起点前一小时的记录数（零点前完成的请求可能在零点后才写入）
type quotaArchiveKey struct {
	quotaStartMS int64
	minTime      int64
	lastHour     int64
}

type quotaModelKey struct {
	qday  string
	model string
}

// quotaAccountBucket 是一个账户在一个模型上一个配额日的成功用量与每日限额观测
type quotaAccountBucket struct {
	ok int64
	in int64
	// tpd 表示当日撞过每日 Token 上限，rpdLimit 是当日最后一次撞每日次数上限的报文写明的次数
	tpd      bool
	rpdLimit int64
	// limitTime 与 limitTier 是当日最后一次撞每日限额的毫秒时间戳与账户当时的权益档位
	limitTime int64
	limitTier string
	// 同一账号在同一配额日多次遇到套餐限额只贡献一个样本。
	planTime int64
	planTier string
}

type quotaDayBucket struct {
	ok    int64
	in    int64
	accts map[string]*quotaAccountBucket
}

func (b *quotaDayBucket) account(id string) *quotaAccountBucket {
	am := b.accts[id]
	if am == nil {
		am = &quotaAccountBucket{}
		b.accts[id] = am
	}
	return am
}

func normalizeQuotaModelID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		s = strings.TrimSpace(s[i+1:])
	}
	return s
}

type account429Hit struct {
	account string
	model   string
	tier    string
	kind    string
	rpdLim  int64
}

// quotaErrorKind 是一段撞限报文的限额类型与写明的次数上限
type quotaErrorKind struct {
	kind  string
	limit int64
}

// classify 返回撞限报文的限额类型与次数上限，同一次扫描中只有重试时长不同的报文只分类一次
func (scan *quotaScan) classify(message string) (string, int64) {
	text, _, _ := strings.Cut(message, "Please retry in")
	known, ok := scan.kinds[text]
	if !ok {
		known.kind, known.limit = aistudio.ClassifyDailyQuotaErrorText(text)
		scan.kinds[text] = known
	}
	return known.kind, known.limit
}

// hits 从 attempts 与终态 error 提取每次撞限对应的账户、当时的权益档位与实际成员模型，attempts 已有该账户与模型的撞限时不取终态 error
// 历史记录的尝试不含 model 字段时回退为请求行记录的模型
func (scan *quotaScan) hits(at int64, rowAccount, rowModel string, status int, attemptsRaw, errorRaw string) []account429Hit {
	classify := func(message string) (string, int64) {
		// 套餐窗口取决于这条记录的时间，不能按相同报文复用分类。
		if aistudio.DailyPlanReset(message, time.UnixMilli(at)) {
			return "plan", 0
		}
		return scan.classify(message)
	}
	var hits []account429Hit
	seen := map[[3]string]int{}
	add := func(acc, mod, tier, kind string, limit int64) {
		acc = strings.TrimSpace(acc)
		mod = normalizeQuotaModelID(mod)
		if acc == "" || mod == "" {
			return
		}
		key := [3]string{acc, mod, kind}
		if idx, ok := seen[key]; ok {
			if limit > hits[idx].rpdLim {
				hits[idx].rpdLim = limit
			}
			return
		}
		seen[key] = len(hits)
		hits = append(hits, account429Hit{account: acc, model: mod, tier: tier, kind: kind, rpdLim: limit})
	}
	if attemptsRaw != "" && (strings.Contains(attemptsRaw, "429") || strings.Contains(attemptsRaw, "resets in ")) {
		var arr []struct {
			Account string `json:"account"`
			Tier    string `json:"tier"`
			Model   string `json:"model"`
			Error   string `json:"error"`
		}
		if json.Unmarshal([]byte(attemptsRaw), &arr) == nil {
			for _, item := range arr {
				if item.Account == "" {
					continue
				}
				if !strings.Contains(item.Error, "HTTP 429") && !strings.Contains(strings.ToLower(item.Error), "quota exceeded") && !strings.Contains(item.Error, "resets in ") {
					continue
				}
				mod := item.Model
				if strings.TrimSpace(mod) == "" {
					mod = rowModel
				}
				kind, limit := classify(item.Error)
				add(item.Account, mod, item.Tier, kind, limit)
			}
		}
	}
	acc := strings.TrimSpace(rowAccount)
	recorded := slices.ContainsFunc(hits, func(hit account429Hit) bool {
		return hit.account == acc && hit.model == normalizeQuotaModelID(rowModel)
	})
	if status == 429 && acc != "" && !recorded {
		if errorRaw != "" {
			kind, limit := classify(errorRaw)
			add(acc, rowModel, "", kind, limit)
		} else if len(hits) == 0 {
			add(acc, rowModel, "", "other", 0)
		}
	}
	return hits
}

// quotaScan 是一段时间内请求记录的额度统计：各配额日与模型的用量分桶，以及声明了 Google 搜索的上游调用
type quotaScan struct {
	buckets map[quotaModelKey]*quotaDayBucket
	// searches 是各账户声明了 Google 搜索的上游成功调用次数，searchLimit 是撞限报文给出的每日搜索限额
	searches    map[string]int64
	searchLimit int64
	// kinds 是已分类的撞限报文
	kinds map[string]quotaErrorKind
}

func newQuotaScan() *quotaScan {
	return &quotaScan{buckets: map[quotaModelKey]*quotaDayBucket{}, searches: map[string]int64{}, kinds: map[string]quotaErrorKind{}}
}

// countSearches 累加一行请求中声明了 Google 搜索的上游成功调用与撞限报文给出的搜索限额
func (scan *quotaScan) countSearches(callsRaw, attemptsRaw, errorRaw string) {
	scan.searchLimit = max(scan.searchLimit, aistudio.SearchQuotaLimit(attemptsRaw), aistudio.SearchQuotaLimit(errorRaw))
	if !strings.Contains(callsRaw, `"search":true`) {
		return
	}
	var calls []api.UpstreamCall
	if json.Unmarshal([]byte(callsRaw), &calls) != nil {
		return
	}
	for _, call := range calls {
		if call.Search && call.State == "completed" {
			scan.searches[call.Account]++
		}
	}
}

func (scan *quotaScan) bucket(qday, model string) *quotaDayBucket {
	key := quotaModelKey{qday: qday, model: model}
	b := scan.buckets[key]
	if b == nil {
		b = &quotaDayBucket{accts: map[string]*quotaAccountBucket{}}
		scan.buckets[key] = b
	}
	return b
}

// addUsage 累加一个账户在一个模型上的上游成功调用数与输入 token
func (scan *quotaScan) addUsage(qday, rawModel, rawAccount string, requests, input int64) {
	model, account := normalizeQuotaModelID(rawModel), strings.TrimSpace(rawAccount)
	if model == "" || account == "" {
		return
	}
	day := scan.bucket(qday, model)
	day.ok += requests
	day.in += input
	used := day.account(account)
	used.ok += requests
	used.in += input
}

// addHits 记下一条请求撞到的每日限额，同一账户与模型一天内取最后一次
func (scan *quotaScan) addHits(qday string, at int64, hits []account429Hit) {
	for _, hit := range hits {
		if hit.kind == "other" {
			continue
		}
		used := scan.bucket(qday, hit.model).account(hit.account)
		if hit.kind == "plan" {
			if at >= used.planTime {
				used.planTime, used.planTier = at, hit.tier
			}
			continue
		}
		used.tpd = used.tpd || hit.kind == "tpd"
		if at < used.limitTime {
			continue
		}
		used.limitTime, used.limitTier = at, hit.tier
		if hit.kind == "rpd" {
			used.rpdLimit = hit.rpdLim
		}
	}
}

// scanQuotas 统计整点 fromMS 至 toMS 之前的额度用量：成功用量取自上游调用的小时汇总，撞限与搜索逐条读取 quotaRowsWhere 选出的请求
func (store *Store) scanQuotas(ctx context.Context, fromMS, toMS int64, loc *time.Location) (*quotaScan, error) {
	scan := newQuotaScan()
	hours := map[int64]string{}
	qday := func(at int64) string {
		hour := floorDiv(at, hourMS)
		if hours[hour] == "" {
			hours[hour] = time.UnixMilli(at).In(loc).Format(time.DateOnly)
		}
		return hours[hour]
	}
	rows, err := store.db.QueryContext(ctx, `SELECT start, model, account, SUM(succeeded), SUM(input_tokens)
 FROM attempt_hours WHERE start >= ? AND start < ? GROUP BY start, model, account`, fromMS, toMS)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var start, requests, input int64
		var model, account string
		if err := rows.Scan(&start, &model, &account, &requests, &input); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		scan.addUsage(qday(start), model, account, requests, input)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	rows, err = store.db.QueryContext(ctx, `SELECT time, path, model, account, status, attempts, error, upstream_calls
 FROM requests WHERE time >= ? AND time < ? AND `+quotaRowsWhere, fromMS, toMS)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var at int64
		var path, model, account, attempts, message, calls string
		var status int
		if err := rows.Scan(&at, &path, &model, &account, &status, &attempts, &message, &calls); err != nil {
			return nil, errors.Join(err, rows.Close())
		}
		if isCountTokensPath(path) {
			continue
		}
		scan.countSearches(calls, attempts, message)
		scan.addHits(qday(at), at, scan.hits(at, account, model, status, attempts, message))
	}
	return scan, errors.Join(rows.Err(), rows.Close())
}

// Quotas 按太平洋配额日统计各模型全部历史与当日的用量、滚动近一小时用量，以及每日限额观测
// 当前配额日之前的统计按 quotaArchiveKey 缓存，刷新只重读当日与滚动近一小时
func (store *Store) Quotas(ctx context.Context, now time.Time) (api.QuotaReport, error) {
	loc, err := time.LoadLocation(pacificQuotaTZ)
	if err != nil {
		return api.QuotaReport{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	local := now.In(loc)
	quotaStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	nextReset := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, loc)
	quotaStartMS := quotaStart.UnixMilli()
	todayQDay := quotaStart.Format(time.DateOnly)

	key := quotaArchiveKey{quotaStartMS: quotaStartMS}
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(time), 0), (SELECT COUNT(*) FROM requests WHERE time >= ? AND time < ?) FROM requests`, quotaStartMS-hourMS, quotaStartMS).
		Scan(&key.minTime, &key.lastHour); err != nil {
		return api.QuotaReport{}, err
	}
	store.quotaCacheMu.Lock()
	archive := store.quotaCache
	if store.quotaCacheKey != key {
		archive = nil
	}
	store.quotaCacheMu.Unlock()
	if archive == nil {
		if archive, err = store.scanQuotas(ctx, floorDiv(key.minTime, hourMS)*hourMS, quotaStartMS, loc); err != nil {
			return api.QuotaReport{}, err
		}
		store.quotaCacheMu.Lock()
		store.quotaCacheKey, store.quotaCache = key, archive
		store.quotaCacheMu.Unlock()
	}
	today, err := store.scanQuotas(ctx, quotaStartMS, nextReset.UnixMilli(), loc)
	if err != nil {
		return api.QuotaReport{}, err
	}
	pairs, err := store.usagePairAttempts(ctx, api.UsageQuery{From: now.Add(-time.Hour), To: now})
	if err != nil {
		return api.QuotaReport{}, err
	}
	recent := newQuotaScan()
	for _, pair := range pairs {
		recent.addUsage("", pair.Model, pair.Account, pair.Succeeded, pair.InputTokens)
	}

	days := map[string]map[string]*quotaDayBucket{}
	for _, scan := range []*quotaScan{archive, today} {
		for key, bucket := range scan.buckets {
			if days[key.model] == nil {
				days[key.model] = map[string]*quotaDayBucket{}
			}
			days[key.model][key.qday] = bucket
		}
	}
	models := make([]api.QuotaModelSummary, 0, len(days))
	limits := []api.QuotaLimit{}
	var samples []api.QuotaPlanSample
	firstDay := quotaStart.AddDate(0, 0, 1-quotaLimitDays).Format(time.DateOnly)
	for _, model := range slices.Sorted(maps.Keys(days)) {
		for day, bucket := range days[model] {
			if day < firstDay || day > todayQDay {
				continue
			}
			for id, account := range bucket.accts {
				if account.planTime > 0 && account.ok > 0 && !account.tpd && account.rpdLimit == 0 {
					samples = append(samples, api.QuotaPlanSample{Account: id, Model: model, Tier: account.planTier, QDay: day, Requests: account.ok})
				}
			}
		}
		limits = append(limits, quotaLimits(model, days[model], now)...)
		if summary := quotaSummary(model, days[model], todayQDay); summary.TotalOK > 0 {
			hour := recent.bucket("", model)
			summary.RecentHourOK, summary.RecentHourIn = hour.ok, hour.in
			models = append(models, summary)
		}
	}

	searches := make([]api.QuotaSearchUsage, 0, len(today.searches))
	searchLimit := max(archive.searchLimit, today.searchLimit)
	for account, requests := range today.searches {
		searches = append(searches, api.QuotaSearchUsage{Account: account, Requests: requests, Limit: searchLimit})
	}
	slices.SortFunc(searches, func(a, b api.QuotaSearchUsage) int { return strings.Compare(a.Account, b.Account) })

	slices.SortFunc(samples, func(a, b api.QuotaPlanSample) int {
		return cmp.Or(strings.Compare(a.Model, b.Model), strings.Compare(a.QDay, b.QDay), strings.Compare(a.Account, b.Account))
	})
	return api.QuotaReport{
		PlanSamples: samples,
		Searches:    searches,
		TodayQDay:   todayQDay,
		QuotaStart:  quotaStart.UTC(),
		NextReset:   nextReset.UTC(),
		Models:      models,
		Limits:      limits,
	}, nil
}

// quotaSummary 汇总一个模型各配额日的成功用量，日均取当日之前最近 7 个有成功请求的配额日
func quotaSummary(model string, days map[string]*quotaDayBucket, todayQDay string) api.QuotaModelSummary {
	summary := api.QuotaModelSummary{ID: model}
	var past []*quotaDayBucket
	for _, qday := range slices.Sorted(maps.Keys(days)) {
		day := days[qday]
		summary.TotalOK += day.ok
		summary.TotalInTokens += day.in
		for _, account := range day.accts {
			if account.tpd && account.in > 0 {
				summary.TPDDays++
				break
			}
		}
		if day.ok == 0 {
			continue
		}
		summary.ActiveDays++
		if qday == todayQDay {
			summary.TodayOK, summary.TodayInTokens = day.ok, day.in
		} else {
			past = append(past, day)
		}
	}
	if len(past) > 7 {
		past = past[len(past)-7:]
	}
	if len(past) > 0 {
		var ok, in int64
		for _, day := range past {
			ok += day.ok
			in += day.in
		}
		summary.AvgDayOK = int64(math.RoundToEven(float64(ok) / float64(len(past))))
		summary.AvgDayInTokens = in / int64(len(past))
	}
	return summary
}

// quotaLimits 返回一个模型在估算窗口内的全部每日限额观测，以及窗口外各账户自己最近一次的次数上限与 Token 上限，按撞限时刻先后排列
func quotaLimits(model string, days map[string]*quotaDayBucket, now time.Time) []api.QuotaLimit {
	var limits []api.QuotaLimit
	requestsSeen, tokensSeen := map[string]bool{}, map[string]bool{}
	hitDays := 0
	for _, qday := range slices.Backward(slices.Sorted(maps.Keys(days))) {
		hit := false
		for id, account := range days[qday].accts {
			limit := api.QuotaLimit{Account: id, Model: model, Time: time.UnixMilli(account.limitTime).UTC(), Tier: account.limitTier, Requests: account.rpdLimit}
			if account.tpd {
				limit.InputTokens = account.in
			}
			if limit.Requests == 0 && limit.InputTokens == 0 {
				continue
			}
			hit = true
			if limit.Old = hitDays >= quotaLimitDays || now.Sub(limit.Time) > quotaLimitAge; limit.Old {
				if requestsSeen[id] {
					limit.Requests = 0
				}
				if tokensSeen[id] {
					limit.InputTokens = 0
				}
			}
			requestsSeen[id] = requestsSeen[id] || limit.Requests > 0
			tokensSeen[id] = tokensSeen[id] || limit.InputTokens > 0
			if limit.Requests > 0 || limit.InputTokens > 0 {
				limits = append(limits, limit)
			}
		}
		if hit {
			hitDays++
		}
	}
	slices.SortFunc(limits, func(a, b api.QuotaLimit) int {
		return cmp.Or(a.Time.Compare(b.Time), strings.Compare(a.Account, b.Account))
	})
	return limits
}
