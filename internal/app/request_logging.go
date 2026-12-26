package app

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/requestdb"
)

// requestLogData 投影请求身份、参数与端到端用量；耗时字段统一换算为毫秒（float64）
// AverageTokensPerSecond、SpeedWarning 与 SpeedNote 按 api.ComputeRequestSpeed 统一计算
func requestLogData(entry api.AccessLog) *api.RequestLog {
	data := &api.RequestLog{
		ID: entry.RequestID, Model: entry.Model, Method: entry.Method, Path: entry.Path,
		Status: entry.Status, DurationMS: float64(entry.Latency) / float64(time.Millisecond),
		ToolCalls: entry.ToolCalls, ReplyTool: entry.ReplyTool, FinishReason: entry.FinishReason, Error: entry.Error,
		InputMessages: entry.InputMessages, InputTextChars: entry.InputTextChars,
		InputMedia: entry.InputMedia, InputMediaBytes: entry.InputMediaBytes, InputFiles: entry.InputFiles,
		FirstEventMS: float64(entry.FirstEvent) / float64(time.Millisecond), UpstreamBytes: entry.UpstreamBytes,
		QueueMS: float64(entry.QueueWait) / float64(time.Millisecond), ProofMS: float64(entry.Proof.Total) / float64(time.Millisecond),
		Channel: entry.Channel,
	}
	if entry.Proof.Total > 0 {
		data.ProofPhases = &api.RequestLogProofPhases{ProofPhasesMS: api.ProofPhasesMS{
			LockMS: float64(entry.Proof.Lock) / float64(time.Millisecond), InteractionMS: float64(entry.Proof.Interaction) / float64(time.Millisecond),
			RefreshMS: float64(entry.Proof.Refresh) / float64(time.Millisecond), ComputeMS: float64(entry.Proof.Compute) / float64(time.Millisecond),
		}, SettingsSkipped: entry.Proof.SettingsSkipped}
	}
	if entry.Generation {
		data.Parameters = map[string]string{
			"temperature": entry.Temperature, "top_p": entry.TopP,
			"thinking": strings.ToLower(entry.Thinking), "max_output_tokens": entry.MaxOutputTokens,
		}
	}
	if usage := entry.Usage; usage != nil {
		output := usage.OutputTokens + usage.ReasoningTokens
		data.Usage = &api.RequestLogUsage{
			InputTokens: usage.InputTokens + usage.ToolTokens, CachedTokens: usage.CachedTokens, ReasoningTokens: usage.ReasoningTokens,
			ReplyTokens: usage.OutputTokens, OutputTokens: output, TotalTokens: usage.TotalTokens,
		}
		speed := api.ComputeRequestSpeed(api.RequestSpeedInput{
			DurationMS:        float64(entry.Latency) / float64(time.Millisecond),
			FirstEventMS:      float64(entry.FirstEvent) / float64(time.Millisecond),
			LastOutputMS:      float64(entry.LastOutput) / float64(time.Millisecond),
			AttemptStartMS:    float64(entry.AttemptStart) / float64(time.Millisecond),
			ProofMS:           float64(entry.Proof.Total) / float64(time.Millisecond),
			AttemptCount:      len(entry.Attempts),
			ReasoningTokens:   usage.ReasoningTokens,
			ReplyTokens:       usage.OutputTokens,
			FirstOutputTokens: entry.FirstOutput,
			OutputChunks:      entry.OutputChunks,
			ReasoningChunks:   entry.ReasoningChunks,
			MaxChunkGapMS:     float64(entry.MaxChunkGap) / float64(time.Millisecond),
			ToolCalls:         entry.ToolCalls,
			NonStream:         entry.NonStream,
		})
		data.Usage.AverageTokensPerSecond = speed.TokensPerSecond
		data.Usage.SpeedWarning = speed.Warning
		data.Usage.SpeedNote = speed.Note
	}
	return data
}

// RecordAccessStart 保存可与后续事件关联的请求开始记录
func (admin *runtimeAdmin) RecordAccessStart(entry api.AccessLog) {
	data := requestLogData(entry)
	data.State = "running"
	admin.recordRequestLog(entry.Account, "INFO", "request.started", "请求开始", data)
}

// requestOutcome 判定请求结果状态、日志级别与摘要，区分工具调用、限制与失败
func requestOutcome(entry api.AccessLog) (string, string, string) {
	switch {
	case entry.Canceled || entry.Status == 499:
		return "cancelled", "WARN", "请求已取消"
	case entry.Status >= http.StatusBadRequest || entry.Error != "":
		return "failed", "ERROR", "请求失败"
	case entry.FinishReason == "max_tokens":
		return "limited", "WARN", "达到输出上限"
	case entry.FinishReason != "" && entry.FinishReason != "stop" && entry.FinishReason != "stop_sequence":
		return "blocked", "WARN", "上游终止生成"
	case entry.ToolCalls > 0:
		return "tool_calls", "INFO", "工具调用完成"
	}
	return "completed", "INFO", "请求完成"
}

// finishedRequestLog 投影请求结果日志，失败且没有错误信息时记录 HTTP 状态
func finishedRequestLog(entry api.AccessLog) (*api.RequestLog, string, string) {
	data := requestLogData(entry)
	if entry.ReplyTool {
		calls := entry.ReplyToolCalls
		continuations := entry.ReplyToolContinuations
		data.ReplyToolCalls = &calls
		data.ReplyToolContinuations = &continuations
	}
	state, level, message := requestOutcome(entry)
	data.State = state
	if state == "failed" && data.Error == "" {
		data.Error = fmt.Sprintf("HTTP %d", entry.Status)
	}
	return data, level, message
}

func (admin *runtimeAdmin) RecordAccessLog(entry api.AccessLog) {
	data, level, message := finishedRequestLog(entry)
	admin.recordRequestLog(entry.Account, level, "request.finished", message, data)
}

// requestRow 将 POST 请求结果投影为用量账本记录，函数调用之后上游结束生成的错误写入记录的错误详情
func requestRow(entry api.AccessLog, finished time.Time) requestdb.Row {
	data, _, _ := finishedRequestLog(entry)
	calls := entry.UpstreamCalls
	if calls == nil {
		calls = []api.UpstreamCall{}
	}
	row := requestdb.Row{
		ID: entry.RequestID, Time: finished, Protocol: requestProtocol(entry.Path), Path: entry.Path,
		Model: entry.Model, ModelGroup: entry.ModelGroup, Account: entry.Account, Channel: entry.Channel, APIKey: entry.APIKey, Status: entry.Status, State: data.State,
		Duration: entry.Latency, FirstEvent: entry.FirstEvent, LastOutput: entry.LastOutput,
		FirstOutputTokens: entry.FirstOutput, OutputChunks: entry.OutputChunks, ReasoningChunks: entry.ReasoningChunks, MaxChunkGap: entry.MaxChunkGap,
		NonStream: entry.NonStream,
		Queue: entry.QueueWait, Proof: entry.Proof,
		ToolCalls: entry.ToolCalls, ReplyTool: entry.ReplyTool, ReplyToolCalls: entry.ReplyToolCalls, ReplyToolContinuations: entry.ReplyToolContinuations,
		Error:         cmp.Or(data.Error, entry.TrailingError),
		Attempts:      entry.Attempts,
		UpstreamCalls: calls,
		Searched:          entry.Searched,
		OutputImageCount:  int64(entry.OutputImages),
		AudioSeconds:      entry.AudioSeconds,
		AudioVideoSeconds: entry.AudioVideoSeconds,
	}
	if data.State != "failed" && data.State != "cancelled" && data.State != "blocked" {
		row.OutputSongCount = int64(entry.OutputSongs)
	}
	if entry.Usage != nil && entry.Usage.Details != nil {
		row.HasBreakdown = true
	}
	if usage := data.Usage; usage != nil {
		row.InputTokens, row.CachedTokens, row.ReasoningTokens, row.ReplyTokens, row.TotalTokens =
			usage.InputTokens, usage.CachedTokens, usage.ReasoningTokens, usage.ReplyTokens, usage.TotalTokens
	}
	if entry.Usage != nil && entry.Usage.Details != nil {
		details := entry.Usage.Details
		addInputModalities := func(counts []aistudio.ModalityTokenCount) {
			for _, item := range counts {
				switch item.Modality {
				case "AUDIO":
					row.InputAudioTokens += item.TokenCount
				case "IMAGE", "VIDEO", "DOCUMENT":
					row.InputMediaTokens += item.TokenCount
				}
			}
		}
		addInputModalities(details.PromptTokensDetails)
		addInputModalities(details.ToolUsePromptTokensDetails)
		for _, item := range details.CacheTokensDetails {
			switch item.Modality {
			case "AUDIO":
				row.CachedAudioTokens += item.TokenCount
			case "IMAGE", "VIDEO", "DOCUMENT":
				row.CachedMediaTokens += item.TokenCount
			}
		}
		for _, item := range details.CandidatesTokensDetails {
			switch item.Modality {
			case "IMAGE":
				row.OutputImageTokens += item.TokenCount
			case "VIDEO":
				row.OutputVideoTokens += item.TokenCount
			case "AUDIO":
				row.OutputAudioTokens += item.TokenCount
			}
		}
	}
	return row
}

// requestProtocol 按公开 API 路径归类请求协议
func requestProtocol(path string) string {
	switch {
	case path == "/v1/chat/completions":
		return "openai-chat"
	case strings.HasPrefix(path, "/v1/responses"):
		return "openai-responses"
	case strings.HasPrefix(path, "/v1/messages"):
		return "anthropic"
	case strings.Contains(path, "/interactions"):
		return "interactions"
	case strings.Contains(path, "/files"):
		return "files"
	case strings.HasPrefix(path, "/v1beta/"), strings.HasPrefix(path, "/ws/"), strings.HasPrefix(path, "/v1/models/") && strings.Contains(path, ":"), strings.HasPrefix(path, "/v1/cachedContents"):
		return "gemini"
	case strings.HasPrefix(path, "/v1/images/"):
		return "images"
	case strings.HasPrefix(path, "/v1/audio/"):
		return "audio"
	case strings.HasPrefix(path, "/v1/videos"):
		return "videos"
	}
	return "other"
}

// recordRequestLog 写入请求关联日志，source 为空时默认记为 "request"
func (admin *runtimeAdmin) recordRequestLog(source, level, event, message string, data *api.RequestLog) {
	if source == "" {
		source = "request"
	}
	admin.requests.recordLog(api.AdminLog{Source: source, Level: level, Event: event, Message: message, Request: data})
}

// logRequestProgress 将等待与恢复事件关联到所属请求，attrs 须成对传入 string 字段标识与取值
func (registry *requestRegistry) logRequestProgress(id, source, level, message string, attrs ...any) {
	registry.mu.Lock()
	request := registry.active[id].request
	registry.mu.Unlock()
	registry.recordLog(api.AdminLog{Source: source, Level: level, Event: "request.progress", Message: message, Fields: logFields(attrs),
		Request: &api.RequestLog{ID: id, State: "running", StartedAt: request.StartedAt, Model: request.Model}})
}

// attemptFields 返回一次上游尝试失败的日志字段：模型、错误链中上游 RPC 错误的 HTTP 状态与协议错误码、Google 拒绝账户时的失败类型与原因
func attemptFields(model string, err error) []any {
	fields := []any{"model", model}
	var rpc *aistudio.RPCError
	if errors.As(err, &rpc) {
		fields = append(fields, "status", rpc.StatusCode)
		if rpc.Code != 0 {
			fields = append(fields, "code", rpc.Code)
		}
	}
	var denial *camoufoxnative.AccessDenial
	switch {
	case errors.Is(err, camoufoxnative.ErrAccountVerification):
		fields = append(fields, "cause", "verification")
	case errors.As(err, &denial):
		fields = append(fields, "cause", "restricted")
	}
	return append(fields, "reason", err)
}
