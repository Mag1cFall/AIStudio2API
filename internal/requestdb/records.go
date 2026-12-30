package requestdb

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// exportColumns 是请求记录与 CSV 导出共用的明细列
const exportColumns = `r.id, r.time, r.protocol, r.path, r.model, r.model_group, r.account, r.channel, r.api_key, r.status, r.state,
 r.duration_ms, r.first_event_ms, r.queue_ms, r.input_tokens, r.cached_tokens, r.reasoning_tokens, r.reply_tokens, r.total_tokens,
 r.tool_calls, r.reply_tool, r.reply_tool_calls, r.reply_tool_continuations, r.error, r.attempts, r.proof_ms, r.proof_lock_ms, r.proof_interaction_ms, r.proof_refresh_ms, r.proof_compute_ms,
 r.last_output_ms, r.first_output_tokens, r.output_chunks, r.reasoning_chunks, r.max_chunk_gap_ms, r.non_stream`

const recordColumns = exportColumns + `,
 EXISTS(SELECT 1 FROM request_bodies b WHERE b.id = r.id)`

func recordFilter(query api.UsageRecordQuery) (string, []any) {
	return recordWhere(query, nil)
}

func recordWhere(query api.UsageRecordQuery, before *api.UsageCursor) (string, []any) {
	clause, filterArgs := filterSQL(query.Filters)
	fromMS, toMS := query.From.UnixMilli(), query.To.UnixMilli()
	var where string
	var args []any
	if before != nil && before.Time.UnixMilli() < toMS {
		where = ` WHERE r.time >= ? AND (r.time, r.id) < (?, ?)`
		args = append(make([]any, 0, 3+len(filterArgs)+3), fromMS, before.Time.UnixMilli(), before.ID)
	} else {
		where = ` WHERE r.time >= ? AND r.time < ?`
		args = append(make([]any, 0, 2+len(filterArgs)+3), fromMS, toMS)
	}
	where += ` AND ` + usageRows + strings.ReplaceAll(clause, " AND ", " AND r.")
	args = append(args, filterArgs...)
	if query.Status != 0 {
		where += ` AND r.status = ?`
		args = append(args, query.Status)
	}
	if query.Search != "" {
		pattern := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(query.Search) + "%"
		where += ` AND (r.id LIKE ? ESCAPE '\' OR r.error LIKE ? ESCAPE '\' OR r.account LIKE ? ESCAPE '\'
			OR r.model LIKE ? ESCAPE '\' OR r.model_group LIKE ? ESCAPE '\')`
		args = append(args, pattern, pattern, pattern, pattern, pattern)
	}
	return where, args
}

// exportScanTargets 返回与 exportColumns 顺序一致的 36 列扫描目标
//
// 底层预留 1 位容量供 scanRecord 追加额外列，与 ExportRecords 共用同一列顺序
func exportScanTargets(record *api.UsageRecord, at *int64, replyTool *int, attempts *string, nonStream *int) []any {
	return append(make([]any, 0, 37),
		&record.ID, at, &record.Protocol, &record.Path, &record.Model, &record.ModelGroup, &record.Account, &record.Channel, &record.APIKey,
		&record.Status, &record.State, &record.DurationMS, &record.FirstEventMS, &record.QueueMS, &record.InputTokens, &record.CachedTokens,
		&record.ReasoningTokens, &record.ReplyTokens, &record.TotalTokens, &record.ToolCalls, replyTool, &record.ReplyToolCalls, &record.ReplyToolContinuations,
		&record.Error, attempts,
		&record.ProofMS, &record.ProofPhases.LockMS, &record.ProofPhases.InteractionMS, &record.ProofPhases.RefreshMS, &record.ProofPhases.ComputeMS,
		&record.LastOutputMS, &record.FirstOutputTokens, &record.OutputChunks, &record.ReasoningChunks, &record.MaxChunkGapMS, nonStream,
	)
}

func scanRecord(rows *sql.Rows) (api.UsageRecord, error) {
	var record api.UsageRecord
	var at int64
	var replyTool int
	var nonStream int
	var attempts string
	if err := rows.Scan(append(exportScanTargets(&record, &at, &replyTool, &attempts, &nonStream), &record.HasBody)...); err != nil {
		return record, err
	}
	record.ReplyTool = replyTool != 0
	record.NonStream = nonStream != 0
	record.Time = time.UnixMilli(at).UTC()
	if err := json.Unmarshal([]byte(attempts), &record.Attempts); err != nil {
		return record, err
	}
	return record, nil
}

// Records 按完成时间倒序返回一页请求记录
func (store *Store) Records(ctx context.Context, query api.UsageRecordQuery) (api.UsageRecordPage, error) {
	clause, args := recordWhere(query, query.Before)
	rows, err := store.db.QueryContext(ctx, `SELECT `+recordColumns+` FROM requests r`+clause+
		` ORDER BY r.time DESC, r.id DESC LIMIT ?`, append(args, query.Limit+1)...)
	if err != nil {
		return api.UsageRecordPage{}, err
	}
	page := api.UsageRecordPage{Items: []api.UsageRecord{}}
	for rows.Next() {
		record, err := scanRecord(rows)
		if err != nil {
			return api.UsageRecordPage{}, errors.Join(err, rows.Close())
		}
		page.Items = append(page.Items, record)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return api.UsageRecordPage{}, err
	}
	if len(page.Items) > query.Limit {
		page.Items = page.Items[:query.Limit]
		last := page.Items[len(page.Items)-1]
		page.NextCursor = api.EncodeUsageCursor(api.UsageCursor{Time: last.Time, ID: last.ID})
	}
	return page, nil
}

var csvHeader = []string{
	"time", "id", "protocol", "path", "model", "model_group", "account", "channel", "api_key", "status", "state", "duration_ms", "first_event_ms",
	"queue_ms", "input_tokens", "cached_tokens", "reasoning_tokens", "reply_tokens", "total_tokens", "tool_calls", "reply_tool", "reply_tool_calls", "reply_tool_continuations", "error", "attempts",
	"proof_ms", "proof_lock_ms", "proof_interaction_ms", "proof_refresh_ms", "proof_compute_ms",
	"last_output_ms", "first_output_tokens", "output_chunks", "reasoning_chunks", "max_chunk_gap_ms", "non_stream",
}

func milliseconds(value float64) string {
	return strconv.FormatFloat(value, 'f', 0, 64)
}

// csvText 为可能被电子表格当作公式的文本加单引号前缀
func csvText(value string) string {
	if value != "" && strings.ContainsRune("=+-@\t\r", rune(value[0])) {
		return "'" + value
	}
	return value
}

// ExportRecords 以带 BOM 的 UTF-8 CSV 按完成时间倒序写出范围内全部符合条件的请求记录
func (store *Store) ExportRecords(ctx context.Context, query api.UsageRecordQuery, output io.Writer) error {
	clause, args := recordFilter(query)
	rows, err := store.db.QueryContext(ctx, `SELECT `+exportColumns+` FROM requests r`+clause+` ORDER BY r.time DESC, r.id DESC`, args...)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(output, "\xef\xbb\xbf"); err != nil {
		return errors.Join(err, rows.Close())
	}
	writer := csv.NewWriter(output)
	if err := writer.Write(csvHeader); err != nil {
		return errors.Join(err, rows.Close())
	}
	line := make([]string, len(csvHeader))
	var record api.UsageRecord
	var at int64
	var replyTool int
	var nonStream int
	var attempts string
	dest := exportScanTargets(&record, &at, &replyTool, &attempts, &nonStream)
	for rows.Next() {
		record, at, replyTool, nonStream, attempts = api.UsageRecord{}, 0, 0, 0, ""
		if err := rows.Scan(dest...); err != nil {
			return errors.Join(err, rows.Close())
		}
		if attempts == "" {
			attempts = "[]"
		}
		line[0] = time.UnixMilli(at).UTC().Format(time.RFC3339Nano)
		line[1] = record.ID
		line[2] = record.Protocol
		line[3] = csvText(record.Path)
		line[4] = csvText(record.Model)
		line[5] = csvText(record.ModelGroup)
		line[6] = csvText(record.Account)
		line[7] = record.Channel
		line[8] = record.APIKey
		line[9] = strconv.Itoa(record.Status)
		line[10] = record.State
		line[11] = strconv.FormatInt(record.DurationMS, 10)
		line[12] = strconv.FormatInt(record.FirstEventMS, 10)
		line[13] = strconv.FormatInt(record.QueueMS, 10)
		line[14] = strconv.FormatInt(record.InputTokens, 10)
		line[15] = strconv.FormatInt(record.CachedTokens, 10)
		line[16] = strconv.FormatInt(record.ReasoningTokens, 10)
		line[17] = strconv.FormatInt(record.ReplyTokens, 10)
		line[18] = strconv.FormatInt(record.TotalTokens, 10)
		line[19] = strconv.Itoa(record.ToolCalls)
		line[20] = strconv.FormatBool(replyTool != 0)
		line[21] = strconv.Itoa(record.ReplyToolCalls)
		line[22] = strconv.Itoa(record.ReplyToolContinuations)
		line[23] = csvText(record.Error)
		line[24] = attempts
		line[25] = strconv.FormatInt(record.ProofMS, 10)
		line[26] = milliseconds(record.ProofPhases.LockMS)
		line[27] = milliseconds(record.ProofPhases.InteractionMS)
		line[28] = milliseconds(record.ProofPhases.RefreshMS)
		line[29] = milliseconds(record.ProofPhases.ComputeMS)
		line[30] = strconv.FormatInt(record.LastOutputMS, 10)
		line[31] = strconv.FormatInt(record.FirstOutputTokens, 10)
		line[32] = strconv.Itoa(record.OutputChunks)
		line[33] = strconv.Itoa(record.ReasoningChunks)
		line[34] = strconv.FormatInt(record.MaxChunkGapMS, 10)
		line[35] = strconv.FormatBool(nonStream != 0)
		if err := writer.Write(line); err != nil {
			return errors.Join(err, rows.Close())
		}
	}
	writer.Flush()
	return errors.Join(rows.Err(), rows.Close(), writer.Error())
}
