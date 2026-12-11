package requestdb

import (
	"context"
	"errors"
	"strings"
	"time"
)

// AccountUsageEntry 表示单个账户在指定模型与通道上的最近使用时刻
type AccountUsageEntry struct {
	Account  string
	Model    string
	Channel  string
	LastUsed time.Time
}

// AccountUsageSeed 保存启动时从请求账本读回的账户最近使用记录与当前配额日请求数
type AccountUsageSeed struct {
	Entries          []AccountUsageEntry
	QuotaDayStart    time.Time
	QuotaDayRequests map[string]int64
}

// AccountUsageSeed 读取各账户按模型与通道聚合的最近使用时刻及当前配额日请求数
//
// quotaDayStart 非零时扫描该时刻至今的原始记录，按与 UsagePairs(Attempts:true) 一致的口径
// 统计各账户实际发往上游的生成尝试次数，并同步刷新最近使用时刻
func (store *Store) AccountUsageSeed(ctx context.Context, quotaDayStart time.Time) (AccountUsageSeed, error) {
	seed := AccountUsageSeed{
		QuotaDayStart:    quotaDayStart,
		QuotaDayRequests: map[string]int64{},
	}
	lastUsed := map[[3]string]int64{}
	recordLast := func(account, model, channel string, at int64) {
		account = strings.TrimSpace(account)
		if account == "" || at <= 0 {
			return
		}
		key := [3]string{account, strings.TrimPrefix(strings.TrimSpace(model), "models/"), strings.TrimSpace(channel)}
		if at > lastUsed[key] {
			lastUsed[key] = at
		}
	}
	rows, err := store.db.QueryContext(ctx, `SELECT account, model, channel, MAX(last_time) FROM days WHERE account != '' GROUP BY account, model, channel`)
	if err != nil {
		return AccountUsageSeed{}, err
	}
	for rows.Next() {
		var account, model, channel string
		var lastTime int64
		if err := rows.Scan(&account, &model, &channel, &lastTime); err != nil {
			return AccountUsageSeed{}, errors.Join(err, rows.Close())
		}
		recordLast(account, model, channel, lastTime)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return AccountUsageSeed{}, err
	}

	if !quotaDayStart.IsZero() {
		from, to := quotaDayStart.UnixMilli(), time.Now().UnixMilli()+1
		if from < to {
			for _, part := range plan(from, to, nil, nil) {
				if part.source != fromRequests {
					table := "attempt_hours"
					if part.source == fromDays {
						table = "attempt_days"
					}
					aggRows, err := store.db.QueryContext(ctx, `SELECT account, model, channel, SUM(requests), MAX(last_time)
 FROM `+table+` WHERE start >= ? AND start < ? GROUP BY account, model, channel`, part.from, part.to)
					if err != nil {
						return AccountUsageSeed{}, err
					}
					for aggRows.Next() {
						var account, model, channel string
						var count, lastTime int64
						if err := aggRows.Scan(&account, &model, &channel, &count, &lastTime); err != nil {
							return AccountUsageSeed{}, errors.Join(err, aggRows.Close())
						}
						if acc := strings.TrimSpace(account); acc != "" {
							seed.QuotaDayRequests[acc] += count
							recordLast(acc, model, channel, lastTime)
						}
					}
					if err := errors.Join(aggRows.Err(), aggRows.Close()); err != nil {
						return AccountUsageSeed{}, err
					}
					continue
				}
				dayRows, err := store.db.QueryContext(ctx, `SELECT time, path, model, account, channel, state, status, first_event_ms, error, attempts, upstream_calls
 FROM requests WHERE time >= ? AND time < ?`, part.from, part.to)
				if err != nil {
					return AccountUsageSeed{}, err
				}
				for dayRows.Next() {
					var rowTime, firstEventMS int64
					var path, model, account, channel, state, rowErr, rawAttempts, rawUpstreamCalls string
					var status int
					if err := dayRows.Scan(&rowTime, &path, &model, &account, &channel, &state, &status, &firstEventMS, &rowErr, &rawAttempts, &rawUpstreamCalls); err != nil {
						return AccountUsageSeed{}, errors.Join(err, dayRows.Close())
					}
					if model == "" {
						continue
					}
					calls, err := rowUpstreamCalls(path, account, channel, state, rowErr, status, firstEventMS, rawAttempts, rawUpstreamCalls)
					if err != nil {
						return AccountUsageSeed{}, errors.Join(err, dayRows.Close())
					}
					for _, call := range calls {
						if acc := strings.TrimSpace(call.Account); acc != "" {
							seed.QuotaDayRequests[acc]++
							recordLast(acc, model, call.Channel, rowTime)
						}
					}
				}
				if err := errors.Join(dayRows.Err(), dayRows.Close()); err != nil {
					return AccountUsageSeed{}, err
				}
			}
		}
	}

	seed.Entries = make([]AccountUsageEntry, 0, len(lastUsed))
	for key, lastTime := range lastUsed {
		seed.Entries = append(seed.Entries, AccountUsageEntry{
			Account:  key[0],
			Model:    key[1],
			Channel:  key[2],
			LastUsed: time.UnixMilli(lastTime).UTC(),
		})
	}
	return seed, nil
}
