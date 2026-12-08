// Package requestdb 在本地 SQLite 中保存请求用量、小时与本地日汇总及可选的 gzip 压缩截断正文
package requestdb

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/sqlitedb"
	"github.com/klauspost/compress/gzip"
)

// usageRetention 是用量记录与汇总的保留时长
const usageRetention = 90 * 24 * time.Hour

// bodyRetention 是保留的最近正文条数
const bodyRetention = 1000

// batchLimit 是单个写事务合并的最大记录数
const batchLimit = 256

// queueLimit 是等待写入的最大记录数，队列已满时丢弃新记录
const queueLimit = 4096

// statementCache 是账本每个连接缓存的预编译语句数，容纳写入记录、正文、小时与日汇总的全部语句
const statementCache = 16

// hourMS 是一小时的毫秒数
const hourMS = int64(time.Hour / time.Millisecond)

// rollupColumns 是小时与本地日汇总表的列，start 是分段起点
const rollupColumns = `
 start INTEGER NOT NULL, model TEXT NOT NULL, account TEXT NOT NULL, channel TEXT NOT NULL, protocol TEXT NOT NULL,
 api_key TEXT NOT NULL, state TEXT NOT NULL, status INTEGER NOT NULL, requests INTEGER NOT NULL,
 input_tokens INTEGER NOT NULL, cached_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL, reply_tokens INTEGER NOT NULL,
 total_tokens INTEGER NOT NULL, long_input_tokens INTEGER NOT NULL, long_cached_tokens INTEGER NOT NULL, long_output_tokens INTEGER NOT NULL,
 duration_ms INTEGER NOT NULL, first_event_ms INTEGER NOT NULL, first_events INTEGER NOT NULL,
 queue_ms INTEGER NOT NULL, duration_hist BLOB NOT NULL, first_event_hist BLOB NOT NULL, last_time INTEGER NOT NULL,
 PRIMARY KEY (start, model, account, channel, protocol, api_key, state, status)`

// rollupTables 是可由 requests 重建的汇总表
var rollupTables = []string{"hours", "days"}

const schema = `
CREATE TABLE IF NOT EXISTS requests (
 id TEXT PRIMARY KEY, time INTEGER NOT NULL, protocol TEXT NOT NULL, path TEXT NOT NULL,
 model TEXT NOT NULL, account TEXT NOT NULL, channel TEXT NOT NULL, status INTEGER NOT NULL, state TEXT NOT NULL,
 duration_ms INTEGER NOT NULL, first_event_ms INTEGER NOT NULL, queue_ms INTEGER NOT NULL,
 input_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL, reply_tokens INTEGER NOT NULL,
 total_tokens INTEGER NOT NULL, tool_calls INTEGER NOT NULL, error TEXT NOT NULL, attempts TEXT NOT NULL,
 cached_tokens INTEGER NOT NULL DEFAULT 0, proof_ms INTEGER NOT NULL DEFAULT 0, proof_lock_ms INTEGER NOT NULL DEFAULT 0,
 proof_interaction_ms INTEGER NOT NULL DEFAULT 0, proof_refresh_ms INTEGER NOT NULL DEFAULT 0, proof_compute_ms INTEGER NOT NULL DEFAULT 0,
 reply_tool INTEGER NOT NULL DEFAULT 0, reply_tool_calls INTEGER NOT NULL DEFAULT 0, reply_tool_continuations INTEGER NOT NULL DEFAULT 0,
 api_key TEXT NOT NULL DEFAULT '', upstream_calls TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS requests_time ON requests(time);
CREATE INDEX IF NOT EXISTS requests_model_time ON requests(model, time);
CREATE INDEX IF NOT EXISTS requests_account_time ON requests(account, time);
CREATE INDEX IF NOT EXISTS requests_state_time ON requests(state, time);
CREATE TABLE IF NOT EXISTS hours (` + rollupColumns + `) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS days (` + rollupColumns + `) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS request_bodies (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, time INTEGER NOT NULL,
 request BLOB NOT NULL, request_size INTEGER NOT NULL, response BLOB NOT NULL, response_size INTEGER NOT NULL);`

// Row 是一次完成请求的用量记录
type Row struct {
	ID                     string
	Time                   time.Time
	Protocol               string
	Path                   string
	Model                  string
	Account                string
	Channel                string
	APIKey                 string
	Status                 int
	State                  string
	Duration               time.Duration
	FirstEvent             time.Duration
	Queue                  time.Duration
	Proof                  api.ProofTiming
	InputTokens            int64
	CachedTokens           int64
	ReasoningTokens        int64
	ReplyTokens            int64
	TotalTokens            int64
	ToolCalls              int
	ReplyTool              bool
	ReplyToolCalls         int
	ReplyToolContinuations int
	Error                  string
	Attempts               []api.RequestAttempt
	UpstreamCalls          []api.UpstreamCall
}

// write 是写入协程处理的一条用量或正文
type write struct {
	row  *Row
	body *api.RequestBody
}

// Logger 输出账本写入失败与丢弃记录的运行日志，attrs 依次为字段的英文标识与取值
type Logger func(level, message string, attrs ...any)

// Store 串行批量写入请求账本与汇总，并提供聚合与明细查询
type Store struct {
	db      *sql.DB
	writes  chan write
	done    chan struct{}
	log     Logger
	capture atomic.Bool
	dropped atomic.Int64
	mu      sync.RWMutex
	closed  bool
}

// Open 打开或创建账本数据库并启动写入协程
func Open(path string, log Logger) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, stale, err := sqlitedb.Open(path, schema, statementCache, rollupTables...)
	if err != nil {
		return nil, fmt.Errorf("初始化请求账本: %w", err)
	}
	db.SetMaxOpenConns(4)
	store := &Store{db: db, writes: make(chan write, queueLimit), done: make(chan struct{}), log: log}
	misaligned, err := store.daysMisaligned()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("读取本地日汇总: %w", err), db.Close())
	}
	if misaligned {
		stale = append(stale, "days")
	}
	empty, err := store.emptyRollups()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("重建汇总: %w", err), db.Close())
	}
	for _, table := range empty {
		if !slices.Contains(stale, table) {
			stale = append(stale, table)
		}
	}
	if len(stale) > 0 {
		if err := store.rebuildRollups(stale); err != nil {
			return nil, errors.Join(fmt.Errorf("重建汇总: %w", err), db.Close())
		}
	}
	go store.run()
	return store, nil
}

// Close 写完已排队的记录后关闭数据库
func (store *Store) Close() error {
	store.mu.Lock()
	if store.closed {
		store.mu.Unlock()
		return nil
	}
	store.closed = true
	close(store.writes)
	store.mu.Unlock()
	<-store.done
	return store.db.Close()
}

// SetBodyCapture 设置是否保存请求与响应正文
func (store *Store) SetBodyCapture(enabled bool) {
	if store != nil {
		store.capture.Store(enabled)
	}
}

// BodyCapture 返回是否保存请求与响应正文
func (store *Store) BodyCapture() bool {
	return store != nil && store.capture.Load()
}

// Record 排队写入一条用量记录，不等待落盘
func (store *Store) Record(row Row) {
	store.enqueue(write{row: &row})
}

// SaveBody 排队写入一条截断正文，不等待落盘
func (store *Store) SaveBody(body api.RequestBody) {
	if body.ID != "" {
		store.enqueue(write{body: &body})
	}
}

// enqueue 把记录交给写入协程，队列已满时计入丢弃数而不阻塞请求
func (store *Store) enqueue(item write) {
	if store == nil {
		return
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	if store.closed {
		return
	}
	select {
	case store.writes <- item:
	default:
		store.dropped.Add(1)
	}
}

// run 合并连续到达的记录为单个事务，并每天清理过期用量
func (store *Store) run() {
	defer close(store.done)
	store.prune()
	prune := time.NewTicker(24 * time.Hour)
	defer prune.Stop()
	for {
		select {
		case item, ok := <-store.writes:
			if !ok {
				return
			}
			batch := []write{item}
			for len(batch) < batchLimit {
				select {
				case next, ok := <-store.writes:
					if !ok {
						store.commit(batch)
						return
					}
					batch = append(batch, next)
					continue
				default:
				}
				break
			}
			store.commit(batch)
		case <-prune.C:
			store.prune()
		}
	}
}

// commit 写入一批记录，记录写入失败与队列丢弃
func (store *Store) commit(batch []write) {
	if err := store.write(batch); err != nil {
		store.log("ERROR", "请求账本写入失败", "records", len(batch), "error", err)
	}
	if dropped := store.dropped.Swap(0); dropped > 0 {
		store.log("WARN", "请求账本写入队列已满", "dropped", dropped)
	}
}

// rollupKey 是汇总表的主键
type rollupKey struct {
	start    int64
	model    string
	account  string
	channel  string
	protocol string
	apiKey   string
	state    string
	status   int
}

// keyOf 返回条目在指定分段起点下的汇总键
func keyOf(start int64, value *entry) rollupKey {
	return rollupKey{
		start: start, model: value.model, account: value.account, channel: value.channel,
		protocol: value.protocol, apiKey: value.apiKey, state: value.state, status: value.status,
	}
}

// collect 把条目累加到同键汇总，首次出现时保存副本
func collect(target map[rollupKey]*entry, key rollupKey, value *entry) {
	if current := target[key]; current != nil {
		current.combine(value)
		return
	}
	copied := value.clone()
	copied.time = key.start
	target[key] = copied
}

// write 在一个事务内写入记录、累加小时与本地日汇总并裁剪正文条数
func (store *Store) write(batch []write) (err error) {
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	hours, days := map[rollupKey]*entry{}, map[rollupKey]*entry{}
	bodies := false
	for _, item := range batch {
		if row := item.row; row != nil {
			attempts := row.Attempts
			if attempts == nil {
				attempts = []api.RequestAttempt{}
			}
			encoded, err := json.Marshal(attempts)
			if err != nil {
				return err
			}
			upstreamCalls := ""
			if row.UpstreamCalls != nil {
				encodedCalls, err := json.Marshal(row.UpstreamCalls)
				if err != nil {
					return err
				}
				upstreamCalls = string(encodedCalls)
			}
			replyTool := 0
			if row.ReplyTool {
				replyTool = 1
			}
			result, err := tx.Exec(`INSERT OR IGNORE INTO requests VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				row.ID, row.Time.UnixMilli(), row.Protocol, row.Path, row.Model, row.Account, row.Channel, row.Status, row.State,
				row.Duration.Milliseconds(), row.FirstEvent.Milliseconds(), row.Queue.Milliseconds(),
				row.InputTokens, row.ReasoningTokens, row.ReplyTokens, row.TotalTokens, row.ToolCalls, row.Error, string(encoded),
				row.CachedTokens, row.Proof.Total.Milliseconds(), row.Proof.Lock.Milliseconds(), row.Proof.Interaction.Milliseconds(),
				row.Proof.Refresh.Milliseconds(), row.Proof.Compute.Milliseconds(), replyTool, row.ReplyToolCalls, row.ReplyToolContinuations, row.APIKey, upstreamCalls)
			if err != nil {
				return err
			}
			if inserted, err := result.RowsAffected(); err != nil {
				return err
			} else if inserted == 1 {
				value := rowEntry(row)
				day, _ := localDay(value.time)
				collect(hours, keyOf(floorDiv(value.time, hourMS)*hourMS, value), value)
				collect(days, keyOf(day, value), value)
			}
		}
		if body := item.body; body != nil {
			bodies = true
			request, err := compress(body.Request)
			if err != nil {
				return err
			}
			response, err := compress(body.Response)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT OR REPLACE INTO request_bodies (id,time,request,request_size,response,response_size) VALUES (?,?,?,?,?,?)`,
				body.ID, body.Time.UnixMilli(), request, body.RequestSize, response, body.ResponseSize); err != nil {
				return err
			}
		}
	}
	for key, value := range hours {
		if err := mergeRollup(tx, "hours", key, value); err != nil {
			return err
		}
	}
	for key, value := range days {
		if err := mergeRollup(tx, "days", key, value); err != nil {
			return err
		}
	}
	if bodies {
		if _, err := tx.Exec(`DELETE FROM request_bodies WHERE seq <= (SELECT MAX(seq) FROM request_bodies) - ?`, bodyRetention); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// mergeRollup 把本批记录累加到汇总表中已有的同键汇总
func mergeRollup(tx *sql.Tx, table string, key rollupKey, value *entry) error {
	existing := &entry{}
	var durations, firstEvents []byte
	err := tx.QueryRow(`SELECT requests, input_tokens, cached_tokens, reasoning_tokens, reply_tokens, total_tokens,
 long_input_tokens, long_cached_tokens, long_output_tokens, duration_ms,
 first_event_ms, first_events, queue_ms, duration_hist, first_event_hist, last_time FROM `+table+`
 WHERE start=? AND model=? AND account=? AND channel=? AND protocol=? AND api_key=? AND state=? AND status=?`,
		key.start, key.model, key.account, key.channel, key.protocol, key.apiKey, key.state, key.status).Scan(
		&existing.requests, &existing.inputTokens, &existing.cachedTokens, &existing.reasoningTokens, &existing.replyTokens,
		&existing.totalTokens, &existing.longInputTokens, &existing.longCachedTokens, &existing.longOutputTokens,
		&existing.durationMS, &existing.firstEventMS, &existing.firstEvents, &existing.queueMS, &durations,
		&firstEvents, &existing.lastTime)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	default:
		if existing.duration, err = decodeCounts(durations); err != nil {
			return err
		}
		if existing.firstEvent, err = decodeCounts(firstEvents); err != nil {
			return err
		}
		value.combine(existing)
	}
	_, err = tx.Exec(`INSERT OR REPLACE INTO `+table+` VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		key.start, key.model, key.account, key.channel, key.protocol, key.apiKey, key.state, key.status, value.requests,
		value.inputTokens, value.cachedTokens, value.reasoningTokens, value.replyTokens, value.totalTokens,
		value.longInputTokens, value.longCachedTokens, value.longOutputTokens, value.durationMS, value.firstEventMS, value.firstEvents, value.queueMS,
		value.duration.encode(), value.firstEvent.encode(), value.lastTime)
	return err
}

// prune 删除超过保留期的数据，记录与汇总都从截止时间所在本地日的起点开始保留
func (store *Store) prune() {
	day, _ := localDay(time.Now().Add(-usageRetention).UnixMilli())
	hour := floorDiv(day, hourMS) * hourMS
	_, requestsErr := store.db.Exec(`DELETE FROM requests WHERE time < ?`, hour)
	_, hoursErr := store.db.Exec(`DELETE FROM hours WHERE start < ?`, hour)
	_, daysErr := store.db.Exec(`DELETE FROM days WHERE start < ?`, day)
	reclaimErr := sqlitedb.Reclaim(context.Background(), store.db)
	if err := errors.Join(requestsErr, hoursErr, daysErr, reclaimErr); err != nil {
		store.log("ERROR", "请求账本清理失败", "error", err)
	}
}

// daysMisaligned 判断本地日汇总中有起点不是当前服务器时区零点的分段
func (store *Store) daysMisaligned() (misaligned bool, err error) {
	rows, err := store.db.Query(`SELECT start FROM days GROUP BY start`)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var start int64
		if err := rows.Scan(&start); err != nil {
			return false, errors.Join(err, rows.Close())
		}
		if day, _ := localDay(start); day != start {
			misaligned = true
		}
	}
	return misaligned, errors.Join(rows.Err(), rows.Close())
}

// emptyRollups 返回原始记录不为空而自身为空的汇总表
func (store *Store) emptyRollups() ([]string, error) {
	var requests bool
	if err := store.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM requests)`).Scan(&requests); err != nil || !requests {
		return nil, err
	}
	var empty []string
	for _, table := range rollupTables {
		var rows bool
		if err := store.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM ` + table + `)`).Scan(&rows); err != nil {
			return nil, err
		}
		if !rows {
			empty = append(empty, table)
		}
	}
	return empty, nil
}

// rebuildRollups 在一个事务内清空指定的汇总表，再按服务器本地日逐日从原始记录重新累加
func (store *Store) rebuildRollups(tables []string) (err error) {
	began := time.Now()
	var earliest, latest sql.NullInt64
	if err := store.db.QueryRow(`SELECT MIN(time), MAX(time) FROM requests`).Scan(&earliest, &latest); err != nil {
		return err
	}
	tx, err := store.db.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, tx.Rollback())
		}
	}()
	for _, table := range tables {
		if _, err := tx.Exec(`DELETE FROM ` + table); err != nil {
			return err
		}
	}
	hours, days := slices.Contains(tables, "hours"), slices.Contains(tables, "days")
	rebuilt := 0
	for start, end := localDay(earliest.Int64); earliest.Valid && start <= latest.Int64; start, end = localDay(end) {
		rollups := map[string]map[rollupKey]*entry{"hours": {}, "days": {}}
		if err := store.scan(context.Background(), segment{from: start, to: end}, nil, func(value *entry) {
			if hours {
				collect(rollups["hours"], keyOf(floorDiv(value.time, hourMS)*hourMS, value), value)
			}
			if days {
				collect(rollups["days"], keyOf(start, value), value)
			}
		}); err != nil {
			return err
		}
		for table, values := range rollups {
			for key, value := range values {
				if err := mergeRollup(tx, table, key, value); err != nil {
					return err
				}
			}
		}
		rebuilt++
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	store.log("INFO", "请求账本已从请求记录重建汇总", "tables", tables, "days", rebuilt, "elapsed", time.Since(began).Round(time.Millisecond))
	return nil
}

// RequestBody 返回请求保存的截断正文
func (store *Store) RequestBody(ctx context.Context, id string) (api.RequestBody, error) {
	body := api.RequestBody{ID: id}
	var at int64
	var request, response []byte
	err := store.db.QueryRowContext(ctx, `SELECT time,request,request_size,response,response_size FROM request_bodies WHERE id=?`, id).
		Scan(&at, &request, &body.RequestSize, &response, &body.ResponseSize)
	if errors.Is(err, sql.ErrNoRows) {
		return api.RequestBody{}, api.ErrRequestBodyNotFound
	}
	if err != nil {
		return api.RequestBody{}, err
	}
	if body.Request, err = decompress(request); err != nil {
		return api.RequestBody{}, err
	}
	if body.Response, err = decompress(response); err != nil {
		return api.RequestBody{}, err
	}
	body.Time = time.UnixMilli(at).UTC()
	return body, nil
}

// gzipWriters 复用正文的无状态 gzip 压缩器，避免每个池化写入器常驻 740 KiB 滑动窗口
var gzipWriters = sync.Pool{New: func() any {
	writer, _ := gzip.NewWriterLevel(nil, gzip.StatelessCompression)
	return writer
}}

// compress 以 gzip 压缩一段正文
func compress(text string) ([]byte, error) {
	var buffer bytes.Buffer
	writer := gzipWriters.Get().(*gzip.Writer)
	defer gzipWriters.Put(writer)
	writer.Reset(&buffer)
	if _, err := io.WriteString(writer, text); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// decompress 还原 gzip 压缩的正文
func decompress(data []byte) (string, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	text, err := io.ReadAll(reader)
	return string(text), err
}

// floorDiv 返回向负无穷取整的整数除法结果
func floorDiv(value, divisor int64) int64 {
	quotient := value / divisor
	if value%divisor != 0 && (value < 0) != (divisor < 0) {
		quotient--
	}
	return quotient
}
