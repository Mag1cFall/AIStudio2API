package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

var errIncompleteStream = errors.New("upstream stream closed before finish")

const streamHeartbeatInterval = 10 * time.Second

type generationResult struct {
	// streamed 表示正文、思考与内联媒体已逐个写给客户端，结果中不再保留
	streamed      bool
	events        []aistudio.Event
	text          bytes.Buffer
	reasoning     bytes.Buffer
	toolCalls     []aistudio.FunctionCall
	citations     []aistudio.Citation
	grounding     *aistudio.GroundingMetadata
	media         []aistudio.Blob
	usage         *aistudio.Usage
	finishReason  string
	finishMessage string
	stopSequence  string
	providerModel string
	finished      bool
	safetyRatings []aistudio.SafetyRating
	// responseID、turnToken、debugInfo 取上游最新上报值，detailedFinishReason 取终止帧的细分结束原因
	responseID           string
	turnToken            string
	debugInfo            json.RawMessage
	detailedFinishReason json.RawMessage
	// interactionID 与 accountID 是 agent 后台任务的上游 interaction ID 与所属账户
	interactionID string
	accountID     string
	// environmentID 是 agent 交互返回的远程环境 ID
	environmentID string
}

func (result *generationResult) apply(event aistudio.Event) error {
	if event.ProviderModel != "" {
		result.providerModel = event.ProviderModel
	}
	if event.ResponseID != "" {
		result.responseID = event.ResponseID
	}
	if event.TurnToken != "" {
		result.turnToken = event.TurnToken
	}
	if event.InteractionID != "" {
		result.interactionID, result.accountID = event.InteractionID, event.AccountID
	}
	if len(event.DebugInfo) > 0 {
		result.debugInfo = event.DebugInfo
	}
	if event.Usage != nil {
		usage := *event.Usage
		result.usage = &usage
	}
	switch event.Kind {
	case aistudio.EventError:
		return event.Err
	case aistudio.EventText:
		if result.streamed {
			return nil
		}
		result.text.WriteString(event.Text)
	case aistudio.EventReasoning:
		if result.streamed {
			return nil
		}
		result.reasoning.WriteString(event.Text)
	case aistudio.EventToolCall:
		result.toolCalls = append(result.toolCalls, *event.FunctionCall)
	case aistudio.EventGrounding:
		grounding := *event.Grounding
		if result.grounding != nil {
			grounding.URLContext = mergeURLContext(result.grounding.URLContext, grounding.URLContext)
		}
		result.grounding = &grounding
		result.citations = append(result.citations, groundingCitations(grounding)...)
	case aistudio.EventCitation:
		result.citations = append(result.citations, *event.Citation)
	case aistudio.EventMedia:
		if event.ExternalMedia != nil && (event.ExternalMedia.MIME == "" || event.ExternalMedia.URL == "") {
			return fmt.Errorf("upstream media is missing MIME or content")
		}
		if event.InlineData != nil {
			if event.InlineData.MIME == "" || event.InlineData.Empty() {
				return fmt.Errorf("upstream media is missing MIME or content")
			}
			if result.streamed {
				return nil
			}
			if count := len(result.events); count > 0 && result.events[count-1].Kind == aistudio.EventMedia && aistudio.MergePCM(&result.events[count-1].Part, event.Part) {
				result.media[len(result.media)-1].Data = result.events[count-1].InlineData.Data
				return nil
			}
			media := *event.InlineData
			if len(media.Data) > 0 {
				media.Data = media.Data[:len(media.Data):len(media.Data)]
			}
			event.InlineData = &media
			result.media = append(result.media, media)
		}
	case aistudio.EventFinish:
		if !aistudio.ValidFinishReason(event.FinishReason) {
			return errIncompleteStream
		}
		result.finishReason = event.FinishReason
		result.environmentID = event.EnvironmentID
		result.finishMessage = event.FinishMessage
		result.stopSequence = event.StopSequence
		result.safetyRatings = event.SafetyRatings
		result.detailedFinishReason = event.DetailedFinishReason
		result.finished = true
	}
	result.events = append(result.events, event)
	return nil
}

// mergeURLContext 返回 previous 加上 next 中的网址读取结果，同一网址取 next 的结果
func mergeURLContext(previous, next []aistudio.URLMetadata) []aistudio.URLMetadata {
	merged := slices.Clone(previous)
	for _, item := range next {
		if index := slices.IndexFunc(merged, func(old aistudio.URLMetadata) bool { return old.RetrievedURL == item.RetrievedURL }); index >= 0 {
			merged[index] = item
		} else {
			merged = append(merged, item)
		}
	}
	return merged
}

// eventStream 是上游事件流：hasFirst 为真时先交付 awaitStreamStart 已读出的 first，再交付 ch 中的事件
type eventStream struct {
	first    aistudio.Event
	hasFirst bool
	ch       <-chan aistudio.Event
}

// awaitStreamStart 在写出流式响应头前等待首个事件，返回事件流与首事件所在上游帧的用量
// 首个事件为错误时直接返回该错误；超过心跳间隔仍无事件时返回不含预读事件的事件流以便先发心跳
func awaitStreamStart(ctx context.Context, events <-chan aistudio.Event) (eventStream, *aistudio.Usage, error) {
	timer := time.NewTimer(streamHeartbeatInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return eventStream{}, nil, ctx.Err()
	case <-timer.C:
		return eventStream{ch: events}, nil, nil
	case event, ok := <-events:
		if !ok {
			return eventStream{}, nil, incompleteStreamError(ctx)
		}
		if event.Kind == aistudio.EventError {
			return eventStream{}, nil, event.Err
		}
		return eventStream{first: event, hasFirst: true, ch: events}, event.FrameUsage, nil
	}
}

// waitFirstModelEvent 在模型组流式请求尚未拿到首个事件时等待首事件（期间由响应心跳保持连接），避免先发出的业务事件报出组名
func waitFirstModelEvent(ctx context.Context, stream eventStream) (ready eventStream, err error) {
	if stream.hasFirst || AccessLogModelGroup(ctx) == "" {
		return stream, nil
	}
	// 此时心跳已提交 200，失败时不会再进入 collectStreamEvents。
	defer func() { SetAccessLogError(ctx, err) }()
	select {
	case <-ctx.Done():
		return eventStream{}, ctx.Err()
	case event, ok := <-stream.ch:
		if !ok {
			return eventStream{}, incompleteStreamError(ctx)
		}
		if event.Kind == aistudio.EventError {
			return eventStream{}, event.Err
		}
		return eventStream{first: event, hasFirst: true, ch: stream.ch}, nil
	}
}

// channel 返回依次交付首个事件与其后事件的通道，没有预读事件时直接返回上游通道
func (stream eventStream) channel(ctx context.Context) <-chan aistudio.Event {
	if !stream.hasFirst {
		return stream.ch
	}
	replay := make(chan aistudio.Event)
	go func() {
		defer close(replay)
		for event, ok := stream.first, true; ok; event, ok = <-stream.ch {
			select {
			case replay <- event:
			case <-ctx.Done():
				return
			}
		}
	}()
	return replay
}

func consumeEvents(ctx context.Context, events <-chan aistudio.Event) (generationResult, error) {
	return consumeStreamEvents(ctx, events, nil)
}

func consumeStreamEvents(ctx context.Context, events <-chan aistudio.Event, emit func(aistudio.Event) error) (generationResult, error) {
	return collectStreamEvents(ctx, eventStream{ch: events}, emit, false)
}

// collectStreamEvents 收集事件并逐个交给 emit，streamed 为真时 emit 写出的正文、思考与内联媒体不留在结果中
func collectStreamEvents(ctx context.Context, stream eventStream, emit func(aistudio.Event) error, streamed bool) (result generationResult, resultErr error) {
	result.streamed = streamed
	var firstAt time.Time
	var firstOutput int64
	var frameUsage *aistudio.Usage
	defer func() {
		if resultErr == nil {
			return
		}
		// 失败时可能还没有权威用量，保留最近一帧的累计值供多候选日志汇总。
		if result.usage == nil && frameUsage != nil {
			usage := *frameUsage
			result.usage = &usage
		}
		setAccessLogPartialResult(ctx, firstAt, firstOutput, result.usage, len(result.toolCalls))
		SetAccessLogError(ctx, resultErr)
	}()
	handle := func(event aistudio.Event) error {
		if firstAt.IsZero() && event.HasContent() {
			firstAt = time.Now()
			firstOutput = outputTokens(event.FrameUsage)
		}
		if event.FrameUsage != nil {
			frameUsage = event.FrameUsage
		}
		if err := result.apply(event); err != nil {
			return err
		}
		if emit != nil {
			return emit(event)
		}
		return nil
	}
	if stream.hasFirst {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if err := handle(stream.first); err != nil {
			return result, err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case event, ok := <-stream.ch:
			if !ok {
				if !result.finished {
					return result, incompleteStreamError(ctx)
				}
				return result, nil
			}
			if err := handle(event); err != nil {
				return result, err
			}
		}
	}
}

func outputTokens(usage *aistudio.Usage) int64 {
	if usage == nil {
		return 0
	}
	return usage.OutputTokens + usage.ReasoningTokens
}

func inputTokens(usage *aistudio.Usage) int64 {
	if usage == nil {
		return 0
	}
	return usage.InputTokens + usage.ToolTokens
}

func providerFinishReason(reason string) string {
	if strings.HasPrefix(reason, "provider_") {
		return reason
	}
	return ""
}

// addSystemReminder 把对话中途的系统消息包成 system-reminder 追加到上一个 user 轮，否则暂存至 pending
func addSystemReminder(contents []aistudio.Content, pending []aistudio.Part, text string) []aistudio.Part {
	return addSystemReminderParts(contents, pending, []aistudio.Part{{Text: "<system-reminder>\n" + text + "\n</system-reminder>"}})
}

// addSystemReminderParts 把对话中途的系统提醒内容追加到上一个 user 轮，上一轮不是 user 时返回待并入下一个 user 轮的片段
func addSystemReminderParts(contents []aistudio.Content, pending []aistudio.Part, parts []aistudio.Part) []aistudio.Part {
	if len(parts) == 0 {
		return pending
	}
	if last := len(contents) - 1; last >= 0 && contents[last].Role == aistudio.RoleUser {
		contents[last].Parts = append(contents[last].Parts, parts...)
		return pending
	}
	return append(pending, parts...)
}

// appendWithReminders 追加一条消息并安放待并入的 reminder
// 遇到 user 轮时插在函数结果之后；遇到 assistant 轮时先作为独立 user 轮落位以保持对话相对位置
func appendWithReminders(contents []aistudio.Content, content aistudio.Content, reminders []aistudio.Part) ([]aistudio.Content, []aistudio.Part) {
	if len(reminders) > 0 {
		switch content.Role {
		case aistudio.RoleUser:
			results := 0
			for index, part := range content.Parts {
				if part.FunctionResult != nil {
					results = index + 1
				}
			}
			content.Parts = slices.Concat(content.Parts[:results], reminders, content.Parts[results:])
			reminders = nil
		case aistudio.RoleAssistant:
			contents = append(contents, aistudio.Content{Role: aistudio.RoleUser, Parts: reminders})
			reminders = nil
		}
	}
	return append(contents, content), reminders
}

// prependSystemMedia 把系统指令中的媒体放到首个 user 轮开头，没有 user 轮时作为第一轮
func prependSystemMedia(contents []aistudio.Content, media []aistudio.Part) []aistudio.Content {
	if len(media) == 0 {
		return contents
	}
	index := slices.IndexFunc(contents, func(content aistudio.Content) bool { return content.Role == aistudio.RoleUser })
	if index < 0 {
		return append([]aistudio.Content{{Role: aistudio.RoleUser, Parts: media}}, contents...)
	}
	contents[index].Parts = append(slices.Clone(media), contents[index].Parts...)
	return contents
}

// functionResultMediaTypes 是工具结果内容块中按媒体发送的块类型
var functionResultMediaTypes = map[string]bool{
	"image": true, "document": true, "audio": true, "video": true, "file": true,
	"image_url": true, "input_image": true, "input_file": true, "input_audio": true, "video_url": true, "input_video": true,
}

// functionResultMediaPayloads 是媒体块中承载内容的字段，单个对象带其中之一时才按媒体块处理
var functionResultMediaPayloads = []string{"image_url", "file_id", "file_data", "file_url", "input_audio", "video_url", "source", "data", "uri"}

// functionResultParts 将工具结果拆分为函数结果 JSON 与紧随其后的媒体 part，isError 为真时写入 error 键否则写入 result 键
// 块数组中的文本块以换行拼接；单个 JSON 对象仅在 type 与负载字段均命中媒体块规则时按单元素块数组解析，非错误普通对象原样透传
func functionResultParts(raw json.RawMessage, isError bool, parse func(json.RawMessage) ([]aistudio.Part, error)) (json.RawMessage, []aistudio.Part, error) {
	key := "result"
	if isError {
		key = "error"
	}
	trimmed := bytes.TrimSpace(raw)
	var blocks []json.RawMessage
	var single struct {
		Type string `json:"type"`
	}
	var fields map[string]json.RawMessage
	if bytes.HasPrefix(trimmed, []byte("{")) && json.Unmarshal(raw, &single) == nil && functionResultMediaTypes[single.Type] && json.Unmarshal(raw, &fields) == nil &&
		slices.ContainsFunc(functionResultMediaPayloads, func(name string) bool { return fields[name] != nil }) {
		blocks = []json.RawMessage{raw}
	}
	if len(blocks) > 0 || bytes.HasPrefix(trimmed, []byte("[")) && json.Unmarshal(raw, &blocks) == nil && len(blocks) > 0 {
		var texts []string
		var media []aistudio.Part
		contentBlocks := true
		for _, block := range blocks {
			var head struct {
				Type string  `json:"type"`
				Text *string `json:"text"`
			}
			if json.Unmarshal(block, &head) != nil || head.Type == "" {
				contentBlocks = false
				break
			}
			switch {
			case head.Text != nil:
				texts = append(texts, *head.Text)
			case functionResultMediaTypes[head.Type]:
				parts, err := parse(json.RawMessage("[" + string(block) + "]"))
				if err != nil {
					return nil, nil, err
				}
				media = append(media, parts...)
			default:
				texts = append(texts, string(block))
			}
		}
		if contentBlocks {
			content, _ := json.Marshal(map[string]string{key: strings.Join(texts, "\n")})
			return content, media, nil
		}
	}
	if len(raw) == 0 {
		raw, trimmed = json.RawMessage("null"), []byte("null")
	}
	if !isError && bytes.HasPrefix(trimmed, []byte("{")) {
		return raw, nil, nil
	}
	content := make(json.RawMessage, 0, len(key)+len(trimmed)+5)
	content = append(append(append(append(content, `{"`...), key...), `":`...), trimmed...)
	return append(content, '}'), nil, nil
}

func groundingCitations(metadata aistudio.GroundingMetadata) []aistudio.Citation {
	citations := make([]aistudio.Citation, 0)
	if len(metadata.Supports) == 0 {
		for _, chunk := range metadata.Chunks {
			if chunk.URI != "" {
				citations = append(citations, aistudio.Citation{URL: chunk.URI, Title: chunk.Title})
			}
		}
		return citations
	}
	for _, support := range metadata.Supports {
		for _, index := range support.ChunkIndices {
			if index < 0 || index >= len(metadata.Chunks) {
				continue
			}
			chunk := metadata.Chunks[index]
			if chunk.URI == "" {
				continue
			}
			citations = append(citations, aistudio.Citation{
				URL: chunk.URI, Title: chunk.Title,
				Start: support.Segment.TextOffset + support.Segment.StartIndex, End: support.Segment.TextOffset + support.Segment.EndIndex,
			})
		}
	}
	return citations
}

// textSpan 表示上游正文中一段连续文字在输出文本中的位置：source 与 output 分别为它在上游全文与输出文本中的字节偏移
type textSpan struct {
	source int
	output int
	length int
}

// spanCitation 把上游按全文字节计的引用区间换算为 output 文本中的字符下标，区间不在任何一段文字内时返回 false
func spanCitation(output string, spans []textSpan, citation aistudio.Citation) (int, int, bool) {
	for _, span := range spans {
		start, end := citation.Start-span.source, citation.End-span.source
		if start >= 0 && start <= end && end <= span.length {
			return utf8.RuneCountInString(output[:span.output+start]), utf8.RuneCountInString(output[:span.output+end]), true
		}
	}
	return 0, 0, false
}

func renderCodeExecution(event aistudio.Event) string {
	switch event.Kind {
	case aistudio.EventExecutableCode:
		language := strings.ToLower(event.ExecutableCode.Language)
		if language == "language_unspecified" {
			language = "text"
		}
		return "```" + language + "\n" + strings.TrimSuffix(event.ExecutableCode.Code, "\n") + "\n```"
	case aistudio.EventCodeExecutionResult:
		value := event.CodeExecutionResult.Output
		if value == "" {
			return ""
		}
		return "```text\n" + strings.TrimSuffix(value, "\n") + "\n```"
	default:
		return ""
	}
}

func renderCitationsMarkdown(citations []aistudio.Citation) string {
	if len(citations) == 0 {
		return ""
	}
	var output strings.Builder
	output.WriteString("Sources:\n")
	for _, citation := range citations {
		label := citation.Title
		if label == "" {
			label = citation.URL
		}
		fmt.Fprintf(&output, "- [%s](%s)\n", label, citation.URL)
	}
	return strings.TrimSuffix(output.String(), "\n")
}
