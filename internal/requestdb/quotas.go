package requestdb

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// pacificQuotaTZ 是 Google 每日配额重置所用的太平洋时区
const pacificQuotaTZ = "America/Los_Angeles"

// quotaArchiveKey 标识可复用的历史配额日扫描缓存
type quotaArchiveKey struct {
	quotaStartMS int64
	count        int64
	maxTime      int64
}

type quotaModelKey struct {
	qday  string
	model string
}

type quotaAccountBucket struct {
	ok      int64
	in      int64
	cached  int64
	out     int64
	tpdRL   int64
	rpdRL   int64
	otherRL int64
	rpdLim  int64
}

type quotaDayBucket struct {
	reqs           int64
	ok             int64
	okTok          int64
	inTokens       int64
	uncachedTokens int64
	cachedTokens   int64
	outTokens      int64
	accts          map[string]*quotaAccountBucket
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
	kind    string
	rpdLim  int64
}

// extract429AttemptHits 从 attempts 与终态 error 提取每次撞限对应的账户与实际成员模型
// 历史记录的尝试不含 model 字段时回退为请求行记录的模型
func extract429AttemptHits(rowAccount, rowModel string, status int, attemptsRaw, errorRaw string) []account429Hit {
	var hits []account429Hit
	seen := map[[3]string]int{}
	add := func(acc, mod, kind string, limit int64) {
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
		hits = append(hits, account429Hit{account: acc, model: mod, kind: kind, rpdLim: limit})
	}
	if attemptsRaw != "" && strings.Contains(attemptsRaw, "429") {
		var arr []struct {
			Account string `json:"account"`
			Model   string `json:"model"`
			Error   string `json:"error"`
		}
		if json.Unmarshal([]byte(attemptsRaw), &arr) == nil {
			for _, item := range arr {
				if item.Account == "" {
					continue
				}
				if !strings.Contains(item.Error, "HTTP 429") && !strings.Contains(strings.ToLower(item.Error), "quota exceeded") {
					continue
				}
				mod := item.Model
				if strings.TrimSpace(mod) == "" {
					mod = rowModel
				}
				kind, limit := aistudio.ClassifyDailyQuotaErrorText(item.Error)
				add(item.Account, mod, kind, limit)
			}
		}
	}
	acc := strings.TrimSpace(rowAccount)
	if status == 429 && acc != "" {
		if errorRaw != "" && (strings.Contains(errorRaw, "429") || strings.Contains(strings.ToLower(errorRaw), "quota")) {
			kind, limit := aistudio.ClassifyDailyQuotaErrorText(errorRaw)
			add(acc, rowModel, kind, limit)
		} else if len(hits) == 0 {
			add(acc, rowModel, "other", 0)
		}
	}
	return hits
}

func quotaBucketFor(buckets map[quotaModelKey]*quotaDayBucket, qday, model string) *quotaDayBucket {
	key := quotaModelKey{qday: qday, model: model}
	b := buckets[key]
	if b == nil {
		b = &quotaDayBucket{accts: map[string]*quotaAccountBucket{}}
		buckets[key] = b
	}
	return b
}

func (store *Store) scanQuotaBuckets(ctx context.Context, whereSQL string, args []any, loc *time.Location) (map[quotaModelKey]*quotaDayBucket, error) {
	rows, err := store.db.QueryContext(ctx, `
		SELECT time, path, model, account, status,
		       input_tokens, cached_tokens, reasoning_tokens, reply_tokens,
		       attempts, error
		FROM requests
		WHERE `+whereSQL, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	buckets := map[quotaModelKey]*quotaDayBucket{}
	for rows.Next() {
		var ts int64
		var pathRaw, modRaw, accRaw, attRaw, errRaw string
		var status int
		var inT, cachedT, reasonT, replyT sql.NullInt64
		if err := rows.Scan(&ts, &pathRaw, &modRaw, &accRaw, &status, &inT, &cachedT, &reasonT, &replyT, &attRaw, &errRaw); err != nil {
			return nil, err
		}
		if ts <= 0 || isCountTokensPath(pathRaw) {
			continue
		}
		mid := normalizeQuotaModelID(modRaw)
		if mid == "" {
			continue
		}
		acc := strings.TrimSpace(accRaw)
		qd := time.UnixMilli(ts).In(loc).Format("2006-01-02")
		b := quotaBucketFor(buckets, qd, mid)
		b.reqs++
		if status == 200 && acc != "" {
			inV := max(int64(0), inT.Int64)
			cV := max(int64(0), cachedT.Int64)
			uncV := max(int64(0), inV-cV)
			outV := max(int64(0), reasonT.Int64) + max(int64(0), replyT.Int64)
			b.ok++
			if inV > 0 {
				b.okTok++
			}
			b.inTokens += inV
			b.uncachedTokens += uncV
			b.cachedTokens += cV
			b.outTokens += outV
			am := b.accts[acc]
			if am == nil {
				am = &quotaAccountBucket{}
				b.accts[acc] = am
			}
			am.ok++
			am.in += inV
			am.cached += cV
			am.out += outV
		}
		if status == 429 || (attRaw != "" && strings.Contains(attRaw, "429")) {
			for _, hit := range extract429AttemptHits(acc, mid, status, attRaw, errRaw) {
				target := quotaBucketFor(buckets, qd, hit.model)
				am := target.accts[hit.account]
				if am == nil {
					am = &quotaAccountBucket{}
					target.accts[hit.account] = am
				}
				switch hit.kind {
				case "tpd":
					am.tpdRL++
				case "rpd":
					am.rpdRL++
					if hit.rpdLim > am.rpdLim {
						am.rpdLim = hit.rpdLim
					}
				default:
					am.otherRL++
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return buckets, nil
}

// scanRecentHour 按独立滚动区间 [fromMS, toMS] 统计各模型近一小时成功生成次数与输入 token，允许跨太平洋配额日
func (store *Store) scanRecentHour(ctx context.Context, fromMS, toMS int64) (map[string]int64, map[string]int64, error) {
	rows, err := store.db.QueryContext(ctx, `
		SELECT path, model, account, input_tokens
		FROM requests
		WHERE time >= ? AND time <= ? AND status = 200 AND account != ''`, fromMS, toMS)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	okCounts := map[string]int64{}
	inTotals := map[string]int64{}
	for rows.Next() {
		var pathRaw, modRaw, accRaw string
		var inT sql.NullInt64
		if err := rows.Scan(&pathRaw, &modRaw, &accRaw, &inT); err != nil {
			return nil, nil, err
		}
		if isCountTokensPath(pathRaw) || strings.TrimSpace(accRaw) == "" {
			continue
		}
		mid := normalizeQuotaModelID(modRaw)
		if mid == "" {
			continue
		}
		okCounts[mid]++
		inTotals[mid] += max(int64(0), inT.Int64)
	}
	return okCounts, inTotals, rows.Err()
}

func roundOneDecimal(value float64) float64 {
	return math.RoundToEven(value*10) / 10
}

// medianSorted 返回已升序排列切片的中位数，偶数个样本取中间两数的四舍五入均值（半数向偶数舍入）
func medianSorted(sorted []int64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[mid]
	}
	return int64(math.RoundToEven(float64(sorted[mid-1]+sorted[mid]) / 2))
}

func medianInt64(values []int64) int64 {
	slices.Sort(values)
	return medianSorted(values)
}

// Quotas 按太平洋配额日统计全部历史与当日的用量、撞限基线、14 日波动、单账号历史观测上限与滚动近一小时速率
// 历史配额日（time < quotaStart）作为只读桶按行数与最大时间戳缓存，实时刷新只重扫当日请求与滚动近一小时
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
	nowMS := now.UnixMilli()
	todayQDay := quotaStart.Format("2006-01-02")

	var archCount, archMax int64
	if err := store.db.QueryRowContext(ctx, `SELECT count(*), coalesce(max(time), 0) FROM requests WHERE time < ?`, quotaStartMS).Scan(&archCount, &archMax); err != nil {
		return api.QuotaReport{}, err
	}
	key := quotaArchiveKey{quotaStartMS: quotaStartMS, count: archCount, maxTime: archMax}
	store.quotaCacheMu.Lock()
	var archBuckets map[quotaModelKey]*quotaDayBucket
	if store.quotaCacheKey == key && store.quotaCacheBuckets != nil {
		archBuckets = store.quotaCacheBuckets
	} else {
		store.quotaCacheMu.Unlock()
		scanned, err := store.scanQuotaBuckets(ctx, "time < ?", []any{quotaStartMS}, loc)
		if err != nil {
			return api.QuotaReport{}, err
		}
		store.quotaCacheMu.Lock()
		store.quotaCacheKey = key
		store.quotaCacheBuckets = scanned
		archBuckets = scanned
	}
	store.quotaCacheMu.Unlock()

	todayBuckets, err := store.scanQuotaBuckets(ctx, "time >= ? AND time <= ?", []any{quotaStartMS, nowMS}, loc)
	if err != nil {
		return api.QuotaReport{}, err
	}
	recentHourOK, recentHourIn, err := store.scanRecentHour(ctx, nowMS-3600_000, nowMS)
	if err != nil {
		return api.QuotaReport{}, err
	}

	byModelDays := map[string][]api.QuotaDailyModel{}
	seenModels := map[string]struct{}{}
	observedRPD := map[string]int64{}
	type accModelKey struct{ acc, model string }
	accTPDSamples := map[accModelKey][]int64{}
	accRPDMax := map[accModelKey]int64{}
	accountsToday := make([]api.QuotaAccountUsage, 0)

	consumeBucket := func(k quotaModelKey, b *quotaDayBucket) {
		if len(b.accts) == 0 && b.ok == 0 && b.reqs == 0 {
			return
		}
		seenModels[k.model] = struct{}{}
		var tpdIn, tpdOK []int64
		tpdCount, rpdOnlyCount, usedCount := 0, 0, 0
		for acc, v := range b.accts {
			amKey := accModelKey{acc: acc, model: k.model}
			if v.rpdLim > observedRPD[k.model] {
				observedRPD[k.model] = v.rpdLim
			}
			if v.rpdLim > accRPDMax[amKey] {
				accRPDMax[amKey] = v.rpdLim
			}
			if v.tpdRL > 0 && v.in > 0 {
				tpdCount++
				tpdIn = append(tpdIn, v.in)
				tpdOK = append(tpdOK, v.ok)
				accTPDSamples[amKey] = append(accTPDSamples[amKey], v.in)
			} else if v.rpdRL > 0 && v.tpdRL == 0 && v.ok > 0 {
				rpdOnlyCount++
			}
			if k.qday == todayQDay {
				accountsToday = append(accountsToday, api.QuotaAccountUsage{
					Account:      acc,
					Model:        k.model,
					Requests:     v.ok,
					InputTokens:  v.in,
					CachedTokens: v.cached,
					OutputTokens: v.out,
					TPDHits:      v.tpdRL,
					RPDHits:      v.rpdRL,
					RPDLimit:     v.rpdLim,
				})
			}
			if v.ok > 0 {
				usedCount++
			}
		}
		slices.Sort(tpdIn)
		slices.Sort(tpdOK)
		day := api.QuotaDailyModel{
			QDay:           k.qday,
			Model:          k.model,
			OK:             b.ok,
			Reqs:           b.reqs,
			ZeroTokOK:      max(int64(0), b.ok-b.okTok),
			InTokens:       b.inTokens,
			UncachedTokens: b.uncachedTokens,
			CachedTokens:   b.cachedTokens,
			OutTokens:      b.outTokens,
			AcctsUsed:      usedCount,
			TPDAccts:       tpdCount,
			RPDAccts:       rpdOnlyCount,
			TPDMedIn:       medianSorted(tpdIn),
			TPDMedOK:       medianSorted(tpdOK),
			StatusFlag:     "none",
		}
		if len(tpdIn) > 0 {
			day.TPDMinIn, day.TPDMaxIn = tpdIn[0], tpdIn[len(tpdIn)-1]
		}
		if len(tpdOK) > 0 {
			day.TPDMinOK, day.TPDMaxOK = tpdOK[0], tpdOK[len(tpdOK)-1]
		}
		byModelDays[k.model] = append(byModelDays[k.model], day)
	}
	for k, b := range archBuckets {
		consumeBucket(k, b)
	}
	for k, b := range todayBuckets {
		consumeBucket(k, b)
	}

	// 将每个账户自身的历史观测上限写回今日明细，并补齐今日尚无请求但有历史观测上限的账户模型行
	seenToday := make(map[accModelKey]struct{}, len(accountsToday))
	for i := range accountsToday {
		amKey := accModelKey{acc: accountsToday[i].Account, model: accountsToday[i].Model}
		seenToday[amKey] = struct{}{}
		if lim := accRPDMax[amKey]; lim > accountsToday[i].RPDLimit {
			accountsToday[i].RPDLimit = lim
		}
		if samples := accTPDSamples[amKey]; len(samples) > 0 {
			accountsToday[i].ObservedTPDIn = medianInt64(samples)
		}
	}
	histKeys := map[accModelKey]struct{}{}
	for k, lim := range accRPDMax {
		if lim > 0 {
			histKeys[k] = struct{}{}
		}
	}
	for k, samples := range accTPDSamples {
		if len(samples) > 0 {
			histKeys[k] = struct{}{}
		}
	}
	for amKey := range histKeys {
		if _, exists := seenToday[amKey]; exists {
			continue
		}
		row := api.QuotaAccountUsage{
			Account:  amKey.acc,
			Model:    amKey.model,
			RPDLimit: accRPDMax[amKey],
		}
		if samples := accTPDSamples[amKey]; len(samples) > 0 {
			row.ObservedTPDIn = medianInt64(samples)
		}
		accountsToday = append(accountsToday, row)
	}
	sort.Slice(accountsToday, func(i, j int) bool {
		if accountsToday[i].Account != accountsToday[j].Account {
			return accountsToday[i].Account < accountsToday[j].Account
		}
		return accountsToday[i].Model < accountsToday[j].Model
	})

	orderedModels := make([]string, 0, len(seenModels))
	for mid := range seenModels {
		orderedModels = append(orderedModels, mid)
	}
	sort.Strings(orderedModels)

	models := make([]api.QuotaModelSummary, 0, len(orderedModels))
	for _, mid := range orderedModels {
		daysList := byModelDays[mid]
		sort.Slice(daysList, func(i, j int) bool { return daysList[i].QDay < daysList[j].QDay })
		var qualMulti, qualSingle []api.QuotaDailyModel
		for _, d := range daysList {
			if d.QDay != todayQDay && d.TPDAccts >= 2 {
				qualMulti = append(qualMulti, d)
			}
			if d.QDay != todayQDay && d.TPDAccts >= 1 {
				qualSingle = append(qualSingle, d)
			}
		}
		qualDays := qualMulti
		if len(qualDays) == 0 {
			qualDays = qualSingle
		}
		baseWin := qualDays
		if len(baseWin) > 14 {
			baseWin = baseWin[len(baseWin)-14:]
		}
		var baseInVals, baseOKVals []int64
		for _, d := range baseWin {
			baseInVals = append(baseInVals, d.TPDMedIn)
			baseOKVals = append(baseOKVals, d.TPDMedOK)
		}
		baseTPDIn := medianInt64(baseInVals)
		baseOKMed := medianInt64(baseOKVals)

		var todayD *api.QuotaDailyModel
		var totalOK, totalIn int64
		activeDays, tpdDays := 0, 0
		for i := range daysList {
			d := &daysList[i]
			if d.TPDAccts >= 1 && baseTPDIn > 0 {
				pct := roundOneDecimal(float64(d.TPDMedIn-baseTPDIn) / float64(baseTPDIn) * 100)
				d.VsBasePct = &pct
				switch {
				case d.TPDAccts >= 2 && pct <= -12:
					d.StatusFlag = "drop"
				case d.TPDAccts >= 2 && pct >= 12:
					d.StatusFlag = "up"
				default:
					d.StatusFlag = "stable"
				}
			} else if d.RPDAccts >= 1 {
				d.StatusFlag = "rpd"
			}
			if d.QDay == todayQDay {
				todayD = d
			}
			if d.OK > 0 {
				activeDays++
			}
			if d.TPDAccts > 0 {
				tpdDays++
			}
			totalOK += d.OK
			totalIn += d.InTokens
		}

		var probe *api.QuotaDailyModel
		switch {
		case todayD != nil && todayD.TPDAccts >= 2:
			probe = todayD
		case len(qualDays) > 0:
			probe = &qualDays[len(qualDays)-1]
		case todayD != nil && todayD.TPDAccts >= 1:
			probe = todayD
		}

		var deltaPct *float64
		verdict := "new"
		if probe != nil {
			var prior []api.QuotaDailyModel
			for _, d := range qualDays {
				if d.QDay < probe.QDay {
					prior = append(prior, d)
				}
			}
			if len(prior) > 14 {
				prior = prior[len(prior)-14:]
			}
			if len(prior) >= 2 {
				pIns := make([]int64, 0, len(prior))
				for _, d := range prior {
					pIns = append(pIns, d.TPDMedIn)
				}
				priorBase := medianInt64(pIns)
				if priorBase > 0 {
					pct := roundOneDecimal(float64(probe.TPDMedIn-priorBase) / float64(priorBase) * 100)
					deltaPct = &pct
					switch {
					case pct <= -12:
						verdict = "drop"
					case pct >= 12:
						verdict = "up"
					default:
						verdict = "stable"
					}
				}
			} else if len(qualDays) >= 1 {
				verdict = "baseline"
			}
		}

		var histNonToday []api.QuotaDailyModel
		for _, d := range daysList {
			if d.QDay != todayQDay && d.OK > 0 {
				histNonToday = append(histNonToday, d)
			}
		}
		if len(histNonToday) > 7 {
			histNonToday = histNonToday[len(histNonToday)-7:]
		}
		var avgDayOK, avgDayIn int64
		if len(histNonToday) > 0 {
			var sumOK, sumIn int64
			for _, d := range histNonToday {
				sumOK += d.OK
				sumIn += d.InTokens
			}
			avgDayOK = int64(math.RoundToEven(float64(sumOK) / float64(len(histNonToday))))
			avgDayIn = sumIn / int64(len(histNonToday))
		}

		if totalOK == 0 {
			continue
		}
		summary := api.QuotaModelSummary{
			ID:               mid,
			ActiveDays:       activeDays,
			TPDDays:          tpdDays,
			TotalOK:          totalOK,
			TotalInTokens:    totalIn,
			AvgDayOK:         avgDayOK,
			AvgDayInTokens:   avgDayIn,
			BaselineTPDIn:    baseTPDIn,
			BaselineOKMed:    baseOKMed,
			ObservedRPDLimit: observedRPD[mid],
			DeltaPct:         deltaPct,
			Verdict:          verdict,
			RecentHourOK:     recentHourOK[mid],
			RecentHourIn:     recentHourIn[mid],
			Today: api.QuotaDailyModel{
				QDay:       todayQDay,
				Model:      mid,
				StatusFlag: "none",
			},
		}
		if todayD != nil {
			summary.Today = *todayD
		}
		if probe != nil {
			summary.LatestTPDIn = probe.TPDMedIn
			summary.LatestTPDQDay = probe.QDay
			summary.LatestTPDAccts = probe.TPDAccts
			summary.LatestTPDMedOK = probe.TPDMedOK
			summary.LatestTPDMinOK = probe.TPDMinOK
			summary.LatestTPDMaxOK = probe.TPDMaxOK
		}
		models = append(models, summary)
	}

	return api.QuotaReport{
		TodayQDay:  todayQDay,
		QuotaStart: quotaStart.UTC(),
		NextReset:  nextReset.UTC(),
		Models:     models,
		Accounts:   accountsToday,
	}, nil
}
