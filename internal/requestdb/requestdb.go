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

const usageRetention = 90 * 24 * time.Hour

const bodyRetention = 1000

const batchLimit = 256

// batchWindow 是收到首条记录后等待后续并发记录并入同一事务的最长时间
const batchWindow = 10 * time.Millisecond

// queueLimit 是等待写入的最大记录数，队列已满时丢弃新记录
const queueLimit = 4096

// statementCache 是账本每个连接缓存的预编译语句数，容纳写入记录、正文、小时、日与上游调用汇总的全部语句
const statementCache = 24

const hourMS = int64(time.Hour / time.Millisecond)

// rollupColumns 是小时与本地日汇总表的列，start 是分段起点
const rollupColumns = `
 -- usageRows
 start INTEGER NOT NULL, model TEXT NOT NULL, account TEXT NOT NULL, channel TEXT NOT NULL, protocol TEXT NOT NULL,
 api_key TEXT NOT NULL, state TEXT NOT NULL, status INTEGER NOT NULL, requests INTEGER NOT NULL,
 input_tokens INTEGER NOT NULL, cached_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL, reply_tokens INTEGER NOT NULL,
 total_tokens INTEGER NOT NULL, long_input_tokens INTEGER NOT NULL, long_cached_tokens INTEGER NOT NULL, long_output_tokens INTEGER NOT NULL,
 duration_ms INTEGER NOT NULL, first_event_ms INTEGER NOT NULL, first_events INTEGER NOT NULL,
 queue_ms INTEGER NOT NULL, duration_hist BLOB NOT NULL, first_event_hist BLOB NOT NULL, last_time INTEGER NOT NULL,
 searches INTEGER NOT NULL,
 breakdown INTEGER NOT NULL,
 input_audio_tokens INTEGER NOT NULL, input_media_tokens INTEGER NOT NULL,
 cached_audio_tokens INTEGER NOT NULL, cached_media_tokens INTEGER NOT NULL,
 output_image_tokens INTEGER NOT NULL, output_video_tokens INTEGER NOT NULL, output_audio_tokens INTEGER NOT NULL,
 output_image_count INTEGER NOT NULL, output_song_count INTEGER NOT NULL,
 audio_seconds INTEGER NOT NULL, audio_video_seconds INTEGER NOT NULL,
 PRIMARY KEY (start, model, account, channel, protocol, api_key, state, status, breakdown)`

// attemptRollupColumns 是上游调用小时与本地日汇总表的列，start 是分段起点
const attemptRollupColumns = `
 start INTEGER NOT NULL, model TEXT NOT NULL, account TEXT NOT NULL, channel TEXT NOT NULL, protocol TEXT NOT NULL,
 api_key TEXT NOT NULL, state TEXT NOT NULL, status INTEGER NOT NULL,
 requests INTEGER NOT NULL, succeeded INTEGER NOT NULL, failed INTEGER NOT NULL, canceled INTEGER NOT NULL, rate_limited INTEGER NOT NULL,
 input_tokens INTEGER NOT NULL, cached_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL, reply_tokens INTEGER NOT NULL,
 total_tokens INTEGER NOT NULL, last_time INTEGER NOT NULL,
 PRIMARY KEY (start, model, account, channel, protocol, api_key, state, status)`

// rollupTables 是可由 requests 重建的汇总表
var rollupTables = []string{"hours", "days", "attempt_hours", "attempt_days"}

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
 api_key TEXT NOT NULL DEFAULT '', upstream_calls TEXT NOT NULL DEFAULT '',
 last_output_ms INTEGER NOT NULL DEFAULT 0, first_output_tokens INTEGER NOT NULL DEFAULT 0,
 output_chunks INTEGER NOT NULL DEFAULT 0, reasoning_chunks INTEGER NOT NULL DEFAULT 0, max_chunk_gap_ms INTEGER NOT NULL DEFAULT 0,
 non_stream INTEGER NOT NULL DEFAULT 0, search INTEGER NOT NULL DEFAULT 0, model_group TEXT NOT NULL DEFAULT '',
 breakdown INTEGER NOT NULL DEFAULT 0,
 input_audio_tokens INTEGER NOT NULL DEFAULT 0, input_media_tokens INTEGER NOT NULL DEFAULT 0,
 cached_audio_tokens INTEGER NOT NULL DEFAULT 0, cached_media_tokens INTEGER NOT NULL DEFAULT 0,
 output_image_tokens INTEGER NOT NULL DEFAULT 0, output_video_tokens INTEGER NOT NULL DEFAULT 0, output_audio_tokens INTEGER NOT NULL DEFAULT 0,
 output_image_count INTEGER NOT NULL DEFAULT 0, output_song_count INTEGER NOT NULL DEFAULT 0,
 audio_seconds INTEGER NOT NULL DEFAULT 0, audio_video_seconds INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS requests_time ON requests(time, id);
CREATE INDEX IF NOT EXISTS requests_model_time ON requests(model, time, id);
CREATE INDEX IF NOT EXISTS requests_account_time ON requests(account, time, id);
CREATE INDEX IF NOT EXISTS requests_state_time ON requests(state, time, id);
CREATE INDEX IF NOT EXISTS requests_quota ON requests(time) WHERE ` + quotaRowsWhere + `;
CREATE TABLE IF NOT EXISTS hours (` + rollupColumns + `) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS days (` + rollupColumns + `) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS attempt_hours (` + attemptRollupColumns + `) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS attempt_days (` + attemptRollupColumns + `) WITHOUT ROWID;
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
	ModelGroup             string
	Account                string
	Channel                string
	APIKey                 string
	Status                 int
	State                  string
	Duration               time.Duration
	FirstEvent             time.Duration
	LastOutput             time.Duration
	FirstOutputTokens      int64
	OutputChunks           int
	ReasoningChunks        int
	MaxChunkGap            time.Duration
	NonStream              bool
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
	// Searched 表示上游响应带有 Google 搜索依据
	Searched          bool
	HasBreakdown      bool
	InputAudioTokens  int64
	InputMediaTokens  int64
	CachedAudioTokens int64
	CachedMediaTokens int64
	OutputImageTokens int64
	OutputVideoTokens int64
	OutputAudioTokens int64
	OutputImageCount  int64
	OutputSongCount   int64
	AudioSeconds      int64
	AudioVideoSeconds int64
}

type write struct {
	row  *Row
	body *api.RequestBody
}

// Logger 输出账本写入失败与丢弃记录的运行日志，attrs 依次为字段的英文标识与取值
type Logger func(level, message string, attrs ...any)

// Store 串行批量写入请求账本与汇总，并提供聚合与明细查询
//
// mu 保护 closed 与 writes 的关闭时序：入队持读锁发送，Close 持写锁置 closed 并关闭 writes
type Store struct {
	db            *sql.DB
	writes        chan write
	done          chan struct{}
	log           Logger
	capture       atomic.Bool
	dropped       atomic.Int64
	mu            sync.RWMutex
	closed        bool
	quotaCacheMu  sync.Mutex
	quotaCacheKey quotaArchiveKey
	quotaCache    *quotaScan
}

// Open 打开或创建账本数据库，必要时重建过期或跨时区错位的汇总表，再启动后台写入协程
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
		for _, table := range []string{"days", "attempt_days"} {
			if !slices.Contains(stale, table) {
				stale = append(stale, table)
			}
		}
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

// run 合并连续与短窗口内到达的记录为单个事务，并每天清理过期用量
func (store *Store) run() {
	defer close(store.done)
	store.prune()
	prune := time.NewTicker(24 * time.Hour)
	defer prune.Stop()
	window := time.NewTimer(batchWindow)
	if !window.Stop() {
		<-window.C
	}
	defer window.Stop()
	batch := make([]write, 0, batchLimit)
	for {
		select {
		case item, ok := <-store.writes:
			if !ok {
				return
			}
			batch = append(batch[:0], item)
		drain:
			for len(batch) < batchLimit {
				select {
				case next, ok := <-store.writes:
					if !ok {
						store.commit(batch)
						return
					}
					batch = append(batch, next)
				default:
					break drain
				}
			}
			if len(batch) < batchLimit {
				window.Reset(batchWindow)
			wait:
				for len(batch) < batchLimit {
					select {
					case next, ok := <-store.writes:
						if !ok {
							if !window.Stop() {
								select {
								case <-window.C:
								default:
								}
							}
							store.commit(batch)
							return
						}
						batch = append(batch, next)
					case <-window.C:
						break wait
					}
				}
				if !window.Stop() {
					select {
					case <-window.C:
					default:
					}
				}
			}
			store.commit(batch)
			clear(batch)
		case <-prune.C:
			store.prune()
		}
	}
}

func (store *Store) commit(batch []write) {
	if err := store.write(batch); err != nil {
		store.log("ERROR", "请求账本写入失败", "records", len(batch), "error", err)
	}
	if dropped := store.dropped.Swap(0); dropped > 0 {
		store.log("WARN", "请求账本写入队列已满", "dropped", dropped)
	}
}

type rollupKey struct {
	start     int64
	model     string
	account   string
	channel   string
	protocol  string
	apiKey    string
	state     string
	status    int
	breakdown int
}

func keyOf(start int64, value *entry) rollupKey {
	return rollupKey{
		start: start, model: value.model, account: value.account, channel: value.channel,
		protocol: value.protocol, apiKey: value.apiKey, state: value.state, status: value.status,
		breakdown: value.breakdown,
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

type preparedWrite struct {
	row           *Row
	attemptsJSON  string
	upstreamCalls string
	body          *api.RequestBody
	reqCompressed []byte
	resCompressed []byte
}

// write 在单事务内写入记录、汇总与正文；重复 ID 被忽略且不重复累加汇总
// 序列化与正文压缩在开启写事务之前完成，缩短写锁持有时间
func (store *Store) write(batch []write) (err error) {
	prepared := make([]preparedWrite, len(batch))
	for index, item := range batch {
		entry := preparedWrite{row: item.row, body: item.body}
		if row := item.row; row != nil {
			if len(row.Attempts) == 0 {
				entry.attemptsJSON = "[]"
			} else {
				encoded, marshalErr := json.Marshal(row.Attempts)
				if marshalErr != nil {
					return marshalErr
				}
				entry.attemptsJSON = string(encoded)
			}
			if row.UpstreamCalls != nil {
				if len(row.UpstreamCalls) == 0 {
					entry.upstreamCalls = "[]"
				} else {
					encodedCalls, marshalErr := json.Marshal(row.UpstreamCalls)
					if marshalErr != nil {
						return marshalErr
					}
					entry.upstreamCalls = string(encodedCalls)
				}
			}
		}
		if body := item.body; body != nil {
			reqCompressed, compErr := compress(body.Request)
			if compErr != nil {
				return compErr
			}
			resCompressed, compErr := compress(body.Response)
			if compErr != nil {
				return compErr
			}
			entry.reqCompressed, entry.resCompressed = reqCompressed, resCompressed
		}
		prepared[index] = entry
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
	hours, days := map[rollupKey]*entry{}, map[rollupKey]*entry{}
	attemptHours, attemptDays := map[rollupKey]*attemptRollup{}, map[rollupKey]*attemptRollup{}
	bodies := false
	for _, item := range prepared {
		if row := item.row; row != nil {
			replyTool := 0
			if row.ReplyTool {
				replyTool = 1
			}
			nonStream := 0
			if row.NonStream {
				nonStream = 1
			}
			searched := 0
			if row.Searched {
				searched = 1
			}
			breakdown := 0
			if row.HasBreakdown {
				breakdown = 1
			}
			result, err := tx.Exec(`INSERT OR IGNORE INTO requests (id, time, protocol, path, model, account, channel, status, state,
 duration_ms, first_event_ms, queue_ms, input_tokens, reasoning_tokens, reply_tokens, total_tokens, tool_calls, error, attempts,
 cached_tokens, proof_ms, proof_lock_ms, proof_interaction_ms, proof_refresh_ms, proof_compute_ms, reply_tool, reply_tool_calls,
 reply_tool_continuations, api_key, upstream_calls, last_output_ms, first_output_tokens, output_chunks, reasoning_chunks,
 max_chunk_gap_ms, non_stream, search, model_group,
 breakdown, input_audio_tokens, input_media_tokens, cached_audio_tokens, cached_media_tokens,
 output_image_tokens, output_video_tokens, output_audio_tokens, output_image_count, output_song_count,
 audio_seconds, audio_video_seconds) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				row.ID, row.Time.UnixMilli(), row.Protocol, row.Path, row.Model, row.Account, row.Channel, row.Status, row.State,
				row.Duration.Milliseconds(), row.FirstEvent.Milliseconds(), row.Queue.Milliseconds(),
				row.InputTokens, row.ReasoningTokens, row.ReplyTokens, row.TotalTokens, row.ToolCalls, row.Error, item.attemptsJSON,
				row.CachedTokens, row.Proof.Total.Milliseconds(), row.Proof.Lock.Milliseconds(), row.Proof.Interaction.Milliseconds(),
				row.Proof.Refresh.Milliseconds(), row.Proof.Compute.Milliseconds(), replyTool, row.ReplyToolCalls, row.ReplyToolContinuations, row.APIKey, item.upstreamCalls,
				row.LastOutput.Milliseconds(), row.FirstOutputTokens, row.OutputChunks, row.ReasoningChunks, row.MaxChunkGap.Milliseconds(), nonStream, searched, row.ModelGroup,
				breakdown, row.InputAudioTokens, row.InputMediaTokens, row.CachedAudioTokens, row.CachedMediaTokens,
				row.OutputImageTokens, row.OutputVideoTokens, row.OutputAudioTokens, row.OutputImageCount, row.OutputSongCount,
				row.AudioSeconds, row.AudioVideoSeconds)
			if err != nil {
				return err
			}
			if inserted, err := result.RowsAffected(); err != nil {
				return err
			} else if inserted == 1 && !isCountTokensPath(row.Path) {
				value := rowEntry(row)
				day, _ := localDay(value.time)
				hour := floorDiv(value.time, hourMS) * hourMS
				collect(hours, keyOf(hour, value), value)
				collect(days, keyOf(day, value), value)
				if row.Model != "" {
					var calls []api.UpstreamCall
					if row.UpstreamCalls != nil {
						calls = row.UpstreamCalls
					} else {
						calls = deriveUpstreamCalls(row.Account, row.Channel, row.State, row.Error, row.Status, row.FirstEvent.Milliseconds(), row.Attempts)
					}
					collectAttempts(attemptHours, attemptDays, hour, day, value.time,
						row.Model, row.Account, row.Channel, row.Protocol, row.APIKey, row.State, row.Status,
						row.InputTokens, row.CachedTokens, row.ReasoningTokens, row.ReplyTokens, row.TotalTokens, calls)
				}
			}
		}
		if body := item.body; body != nil {
			bodies = true
			if _, err := tx.Exec(`INSERT OR REPLACE INTO request_bodies (id,time,request,request_size,response,response_size) VALUES (?,?,?,?,?,?)`,
				body.ID, body.Time.UnixMilli(), item.reqCompressed, body.RequestSize, item.resCompressed, body.ResponseSize); err != nil {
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
	for key, value := range attemptHours {
		if err := mergeAttemptRollup(tx, "attempt_hours", key, value); err != nil {
			return err
		}
	}
	for key, value := range attemptDays {
		if err := mergeAttemptRollup(tx, "attempt_days", key, value); err != nil {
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

func mergeRollup(tx *sql.Tx, table string, key rollupKey, value *entry) error {
	existing := &entry{}
	var durations, firstEvents []byte
	err := tx.QueryRow(`SELECT requests, input_tokens, cached_tokens, reasoning_tokens, reply_tokens, total_tokens,
 long_input_tokens, long_cached_tokens, long_output_tokens, duration_ms,
 first_event_ms, first_events, queue_ms, duration_hist, first_event_hist, last_time, searches,
 input_audio_tokens, input_media_tokens, cached_audio_tokens, cached_media_tokens,
 output_image_tokens, output_video_tokens, output_audio_tokens, output_image_count, output_song_count,
 audio_seconds, audio_video_seconds FROM `+table+`
 WHERE start=? AND model=? AND account=? AND channel=? AND protocol=? AND api_key=? AND state=? AND status=? AND breakdown=?`,
		key.start, key.model, key.account, key.channel, key.protocol, key.apiKey, key.state, key.status, key.breakdown).Scan(
		&existing.requests, &existing.inputTokens, &existing.cachedTokens, &existing.reasoningTokens, &existing.replyTokens,
		&existing.totalTokens, &existing.longInputTokens, &existing.longCachedTokens, &existing.longOutputTokens,
		&existing.durationMS, &existing.firstEventMS, &existing.firstEvents, &existing.queueMS, &durations,
		&firstEvents, &existing.lastTime, &existing.searches,
		&existing.inputAudioTokens, &existing.inputMediaTokens, &existing.cachedAudioTokens, &existing.cachedMediaTokens,
		&existing.outputImageTokens, &existing.outputVideoTokens, &existing.outputAudioTokens, &existing.outputImageCount, &existing.outputSongCount,
		&existing.audioSeconds, &existing.audioVideoSeconds)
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
	_, err = tx.Exec(`INSERT OR REPLACE INTO `+table+` VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		key.start, key.model, key.account, key.channel, key.protocol, key.apiKey, key.state, key.status, value.requests,
		value.inputTokens, value.cachedTokens, value.reasoningTokens, value.replyTokens, value.totalTokens,
		value.longInputTokens, value.longCachedTokens, value.longOutputTokens, value.durationMS, value.firstEventMS, value.firstEvents, value.queueMS,
		value.duration.encode(), value.firstEvent.encode(), value.lastTime, value.searches, key.breakdown,
		value.inputAudioTokens, value.inputMediaTokens, value.cachedAudioTokens, value.cachedMediaTokens,
		value.outputImageTokens, value.outputVideoTokens, value.outputAudioTokens, value.outputImageCount, value.outputSongCount,
		value.audioSeconds, value.audioVideoSeconds)
	return err
}

// attemptRollup 是上游调用汇总表的一条累加值
type attemptRollup struct {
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
	lastTime        int64
}

func addAttemptCall(target map[rollupKey]*attemptRollup, key rollupKey, call api.UpstreamCall, rowTime int64) {
	if target == nil {
		return
	}
	acc := target[key]
	if acc == nil {
		acc = &attemptRollup{}
		target[key] = acc
	}
	acc.requests++
	switch call.State {
	case "failed":
		acc.failed++
	case "cancelled":
		acc.canceled++
	default:
		acc.succeeded++
	}
	if call.RateLimited {
		acc.rateLimited++
	}
	if rowTime > acc.lastTime {
		acc.lastTime = rowTime
	}
}

func addAttemptTokens(target map[rollupKey]*attemptRollup, key rollupKey, inputTokens, cachedTokens, reasoningTokens, replyTokens, totalTokens int64) {
	if target == nil {
		return
	}
	acc := target[key]
	if acc == nil {
		acc = &attemptRollup{}
		target[key] = acc
	}
	acc.inputTokens += inputTokens
	acc.cachedTokens += cachedTokens
	acc.reasoningTokens += reasoningTokens
	acc.replyTokens += replyTokens
	acc.totalTokens += totalTokens
}

func collectAttempts(
	hours, days map[rollupKey]*attemptRollup,
	hourStart, dayStart, rowTime int64,
	model, account, channel, protocol, apiKey, state string, status int,
	inputTokens, cachedTokens, reasoningTokens, replyTokens, totalTokens int64,
	calls []api.UpstreamCall,
) {
	if len(calls) == 0 {
		return
	}
	hasFinalAccount := false
	for _, call := range calls {
		if call.Account == "" {
			continue
		}
		callModel := upstreamCallModel(call, model)
		if call.Account == account && call.Channel == channel && callModel == model {
			hasFinalAccount = true
		}
		base := rollupKey{
			model: callModel, account: call.Account, channel: call.Channel,
			protocol: protocol, apiKey: apiKey, state: state, status: status,
		}
		base.start = hourStart
		addAttemptCall(hours, base, call, rowTime)
		base.start = dayStart
		addAttemptCall(days, base, call, rowTime)
	}
	if !hasFinalAccount || account == "" {
		return
	}
	finalKey := rollupKey{
		model: model, account: account, channel: channel,
		protocol: protocol, apiKey: apiKey, state: state, status: status,
	}
	finalKey.start = hourStart
	addAttemptTokens(hours, finalKey, inputTokens, cachedTokens, reasoningTokens, replyTokens, totalTokens)
	finalKey.start = dayStart
	addAttemptTokens(days, finalKey, inputTokens, cachedTokens, reasoningTokens, replyTokens, totalTokens)
}

func mergeAttemptRollup(tx *sql.Tx, table string, key rollupKey, value *attemptRollup) error {
	_, err := tx.Exec(`INSERT INTO `+table+` VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(start, model, account, channel, protocol, api_key, state, status) DO UPDATE SET
 requests=requests+excluded.requests, succeeded=succeeded+excluded.succeeded,
 failed=failed+excluded.failed, canceled=canceled+excluded.canceled, rate_limited=rate_limited+excluded.rate_limited,
 input_tokens=input_tokens+excluded.input_tokens, cached_tokens=cached_tokens+excluded.cached_tokens,
 reasoning_tokens=reasoning_tokens+excluded.reasoning_tokens, reply_tokens=reply_tokens+excluded.reply_tokens,
 total_tokens=total_tokens+excluded.total_tokens, last_time=MAX(last_time, excluded.last_time)`,
		key.start, key.model, key.account, key.channel, key.protocol, key.apiKey, key.state, key.status,
		value.requests, value.succeeded, value.failed, value.canceled, value.rateLimited,
		value.inputTokens, value.cachedTokens, value.reasoningTokens, value.replyTokens, value.totalTokens, value.lastTime)
	return err
}

// prune 删除超过保留期的数据，记录与汇总都从截止时间所在本地日的起点开始保留
func (store *Store) prune() {
	day, _ := localDay(time.Now().Add(-usageRetention).UnixMilli())
	hour := floorDiv(day, hourMS) * hourMS
	_, requestsErr := store.db.Exec(`DELETE FROM requests WHERE time < ?`, hour)
	_, hoursErr := store.db.Exec(`DELETE FROM hours WHERE start < ?`, hour)
	_, daysErr := store.db.Exec(`DELETE FROM days WHERE start < ?`, day)
	_, attemptHoursErr := store.db.Exec(`DELETE FROM attempt_hours WHERE start < ?`, hour)
	_, attemptDaysErr := store.db.Exec(`DELETE FROM attempt_days WHERE start < ?`, day)
	reclaimErr := sqlitedb.Reclaim(context.Background(), store.db)
	if err := errors.Join(requestsErr, hoursErr, daysErr, attemptHoursErr, attemptDaysErr, reclaimErr); err != nil {
		store.log("ERROR", "请求账本清理失败", "error", err)
	}
}

// daysMisaligned 判断本地日汇总中有起点不是当前服务器时区零点的分段
// 按主键首列 start 跳跃读取不同的本地日起点，避免全表扫描日汇总表
func (store *Store) daysMisaligned() (misaligned bool, err error) {
	for _, table := range []string{"days", "attempt_days"} {
		rows, err := store.db.Query(`WITH RECURSIVE distinct_starts(start) AS (
 SELECT MIN(start) FROM ` + table + `
 UNION ALL
 SELECT (SELECT MIN(start) FROM ` + table + ` WHERE start > distinct_starts.start)
 FROM distinct_starts WHERE distinct_starts.start IS NOT NULL
)
SELECT start FROM distinct_starts WHERE start IS NOT NULL`)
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
				break
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return false, err
		}
		if misaligned {
			return true, nil
		}
	}
	return false, nil
}

func (store *Store) emptyRollups() ([]string, error) {
	var requests bool
	if err := store.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM requests WHERE ` + usageRows + `)`).Scan(&requests); err != nil || !requests {
		return nil, err
	}
	var empty []string
	var hasAttemptRows *bool
	for _, table := range rollupTables {
		var rows bool
		if err := store.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM ` + table + `)`).Scan(&rows); err != nil {
			return nil, err
		}
		if rows {
			continue
		}
		if table == "attempt_hours" || table == "attempt_days" {
			if hasAttemptRows == nil {
				var ok bool
				if err := store.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM requests WHERE ` + usageRows + ` AND model != '' AND (account != '' OR (upstream_calls != '' AND upstream_calls != '[]') OR (attempts != '' AND attempts != '[]')))`).Scan(&ok); err != nil {
					return nil, err
				}
				hasAttemptRows = &ok
			}
			if !*hasAttemptRows {
				continue
			}
		}
		empty = append(empty, table)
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
	attemptHoursFlag, attemptDaysFlag := slices.Contains(tables, "attempt_hours"), slices.Contains(tables, "attempt_days")
	rebuilt := 0
	for start, end := localDay(earliest.Int64); earliest.Valid && start <= latest.Int64; start, end = localDay(end) {
		if hours || days {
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
		}
		if attemptHoursFlag || attemptDaysFlag {
			var aHours, aDays map[rollupKey]*attemptRollup
			if attemptHoursFlag {
				aHours = map[rollupKey]*attemptRollup{}
			}
			if attemptDaysFlag {
				aDays = map[rollupKey]*attemptRollup{}
			}
			rows, err := store.db.Query(`SELECT time, path, model, account, channel, protocol, api_key, state, status, first_event_ms, error, attempts, upstream_calls,
 input_tokens, cached_tokens, reasoning_tokens, reply_tokens, total_tokens FROM requests WHERE time >= ? AND time < ?`, start, end)
			if err != nil {
				return err
			}
			for rows.Next() {
				var rowTime, firstEventMS, inputTokens, cachedTokens, reasoningTokens, replyTokens, totalTokens int64
				var path, model, account, channel, protocol, apiKey, state, rowErr, rawAttempts, rawUpstreamCalls string
				var status int
				if err := rows.Scan(&rowTime, &path, &model, &account, &channel, &protocol, &apiKey, &state, &status, &firstEventMS, &rowErr, &rawAttempts, &rawUpstreamCalls,
					&inputTokens, &cachedTokens, &reasoningTokens, &replyTokens, &totalTokens); err != nil {
					return errors.Join(err, rows.Close())
				}
				if model == "" {
					continue
				}
				calls, err := rowUpstreamCalls(path, account, channel, state, rowErr, status, firstEventMS, rawAttempts, rawUpstreamCalls)
				if err != nil {
					return errors.Join(err, rows.Close())
				}
				collectAttempts(aHours, aDays, floorDiv(rowTime, hourMS)*hourMS, start, rowTime,
					model, account, channel, protocol, apiKey, state, status,
					inputTokens, cachedTokens, reasoningTokens, replyTokens, totalTokens, calls)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			for key, value := range aHours {
				if err := mergeAttemptRollup(tx, "attempt_hours", key, value); err != nil {
					return err
				}
			}
			for key, value := range aDays {
				if err := mergeAttemptRollup(tx, "attempt_days", key, value); err != nil {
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

// RequestBody 返回请求保存的截断正文，未保存时返回 api.ErrRequestBodyNotFound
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
