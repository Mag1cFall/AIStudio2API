package api

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// interactionMedia 投影音频容器、采样参数及其他媒体内容
func interactionMedia(media aistudio.Blob, audioFormat string) (map[string]any, error) {
	baseType, parameters, err := mime.ParseMediaType(media.MIME)
	if err != nil {
		return nil, err
	}
	if baseType == "audio/wav" || baseType == "audio/x-wav" {
		media, err = wavPCM(media)
		if err != nil {
			return nil, err
		}
		baseType, parameters, _ = mime.ParseMediaType(media.MIME)
	}
	typeName := interactionContentType(baseType)
	content := map[string]any{"type": typeName, "mime_type": baseType}
	var data []byte
	if typeName == "audio" {
		data, _, err = encodeSpeechResponse(media, audioFormat)
		if err != nil {
			return nil, err
		}
		if audioFormat == "wav" {
			content["mime_type"] = "audio/wav"
		}
		if audioFormat == "mp3" {
			content["data"] = base64.StdEncoding.EncodeToString(data)
			return content, nil
		}
		if rate, parseErr := strconv.Atoi(parameters["rate"]); parseErr == nil {
			content["sample_rate"] = rate
		}
		channels := 1
		if value, parseErr := strconv.Atoi(parameters["channels"]); parseErr == nil {
			channels = value
		}
		content["channels"] = channels
		content["data"] = base64.StdEncoding.EncodeToString(data)
		return content, nil
	}
	if raw := media.RawBase64(); raw != nil {
		content["data"] = aistudio.Base64JSON(&media)
	} else {
		content["data"] = base64.StdEncoding.EncodeToString(media.Bytes())
	}
	return content, nil
}

// interactionContentType 返回 MIME 类型对应的 Interactions 内容类型，音频、视频与图片之外为 document
func interactionContentType(mimeType string) string {
	typeName, _, _ := strings.Cut(mimeType, "/")
	if typeName != "audio" && typeName != "video" && typeName != "image" {
		return "document"
	}
	return typeName
}

// interactionStep 将单个规范事件投影为步骤内容与对应增量
func interactionStep(event aistudio.Event, audio outputAudioFormat) (map[string]any, map[string]any, error) {
	var content map[string]any
	switch event.Kind {
	case aistudio.EventText:
		content = map[string]any{"type": "text", "text": event.Text}
		if words := interactionWordInfos(event.Transcript, event.Text, 0); len(words) > 0 {
			content["annotations"] = words
		}
	case aistudio.EventReasoning:
		content = map[string]any{"type": "text", "text": event.Text}
		if event.InlineData != nil {
			var err error
			if content, err = interactionMedia(*event.InlineData, audio.container(*event.InlineData)); err != nil {
				return nil, nil, err
			}
		}
		step := map[string]any{"type": "thought", "summary": []map[string]any{content}}
		if event.ThoughtSignature != "" {
			step["signature"] = event.ThoughtSignature
		}
		return step, map[string]any{"type": "thought_summary", "content": content}, nil
	case aistudio.EventThoughtSignature:
		return map[string]any{"type": "thought", "signature": event.ThoughtSignature}, map[string]any{"type": "thought_signature", "signature": event.ThoughtSignature}, nil
	case aistudio.EventToolCall:
		call := event.FunctionCall
		return map[string]any{"type": "function_call", "id": call.ID, "name": call.Name, "arguments": call.Arguments}, nil, nil
	case aistudio.EventServerToolCall, aistudio.EventServerToolResponse, aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult:
		step, err := interactionToolStep(event.Part)
		if err != nil || step == nil {
			return nil, nil, err
		}
		delta := maps.Clone(step)
		delete(delta, "id")
		delete(delta, "call_id")
		delete(delta, "search_type")
		if event.ThoughtSignature != "" {
			step["signature"], delta["signature"] = event.ThoughtSignature, event.ThoughtSignature
		}
		return step, delta, nil
	case aistudio.EventMedia:
		if external := event.ExternalMedia; external != nil {
			content = map[string]any{"type": interactionContentType(external.MIME), "mime_type": external.MIME, "uri": external.URL}
			break
		}
		media := *event.InlineData
		var err error
		if strings.HasPrefix(media.MIME, "audio/") {
			if media, err = audio.encode(media); err != nil {
				return nil, nil, err
			}
		}
		content, err = interactionMedia(media, audio.container(media))
		if err != nil {
			return nil, nil, err
		}
	}
	if content == nil {
		return nil, nil, nil
	}
	return map[string]any{"type": "model_output", "content": []map[string]any{content}}, content, nil
}

// interactionCallStream 返回函数调用步骤的 step.start 内容与 arguments_delta 增量，start 带空参数对象，增量以 JSON 字符串携带完整参数
func interactionCallStream[V any](step map[string]V) (map[string]any, map[string]any) {
	start := make(map[string]any, len(step))
	for key, value := range step {
		start[key] = value
	}
	start["arguments"] = map[string]any{}
	arguments, _ := json.Marshal(step["arguments"])
	return start, map[string]any{"type": "arguments_delta", "arguments": string(arguments)}
}

// interactionWordInfos 把转录逐词时间或分段说话人投影为 word_info 注释，下标为内容在 text 中的字节位置加 offset
func interactionWordInfos(transcript *aistudio.TranscriptMetadata, text string, offset int) []map[string]any {
	if transcript == nil {
		return nil
	}
	if len(transcript.Words) == 0 {
		if transcript.Speaker == "" {
			return nil
		}
		return []map[string]any{{"type": "word_info", "text": text, "start_index": offset, "end_index": offset + len(text), "speaker": transcript.Speaker}}
	}
	annotations := make([]map[string]any, 0, len(transcript.Words))
	cursor := 0
	for _, word := range transcript.Words {
		annotation := map[string]any{"type": "word_info", "text": word.Word, "start_offset": geminiDuration(word.Start), "end_offset": geminiDuration(word.End)}
		if transcript.Speaker != "" {
			annotation["speaker"] = transcript.Speaker
		}
		if position := strings.Index(text[cursor:], word.Word); word.Word != "" && position >= 0 {
			cursor += position
			annotation["start_index"], annotation["end_index"] = offset+cursor, offset+cursor+len(word.Word)
			cursor += len(word.Word)
		}
		annotations = append(annotations, annotation)
	}
	return annotations
}

func shiftWordInfos(annotations []map[string]any, offset int) []map[string]any {
	shifted := make([]map[string]any, 0, len(annotations))
	for _, annotation := range annotations {
		annotation = maps.Clone(annotation)
		for _, key := range []string{"start_index", "end_index"} {
			if index, ok := annotation[key].(int); ok {
				annotation[key] = index + offset
			}
		}
		shifted = append(shifted, annotation)
	}
	return shifted
}

// interactionText 表示一段 text 内容及其文字在上游全文中的位置
type interactionText struct {
	content map[string]any
	spans   []textSpan
	spacing aistudio.TranscriptSpacing
}

func interactionCitations(event aistudio.Event) []aistudio.Citation {
	switch event.Kind {
	case aistudio.EventCitation:
		return []aistudio.Citation{*event.Citation}
	case aistudio.EventGrounding:
		return groundingCitations(*event.Grounding)
	}
	return nil
}

// interactionAnnotation 返回 url_citation 注释：有区间的引用把上游全文字节区间换算为该段文本中的字节下标，区间不在该段文本内时返回 false
func interactionAnnotation(citation aistudio.Citation, spans []textSpan) (map[string]any, bool) {
	annotation := map[string]any{"type": "url_citation", "url": citation.URL}
	if citation.Title != "" {
		annotation["title"] = citation.Title
	}
	if citation.End == 0 {
		return annotation, true
	}
	for _, span := range spans {
		start, end := citation.Start-span.source, citation.End-span.source
		if start >= 0 && start <= end && end <= span.length {
			annotation["start_index"], annotation["end_index"] = span.output+start, span.output+end
			return annotation, true
		}
	}
	return nil, false
}

// appendTextSpan 追加正文区间，与上一区间在原文与输出中都相接时合并为一段
func appendTextSpan(spans []textSpan, span textSpan) []textSpan {
	if last := len(spans) - 1; last >= 0 && spans[last].source+spans[last].length == span.source && spans[last].output+spans[last].length == span.output {
		spans[last].length += span.length
		return spans
	}
	return append(spans, span)
}

// annotateInteractionTexts 把引用写入所在 text 内容的 annotations，没有区间的引用写入最后一段 text 内容
func annotateInteractionTexts(texts []*interactionText, citations []aistudio.Citation) {
	if len(texts) == 0 {
		return
	}
	for _, citation := range citations {
		targets := texts
		if citation.End == 0 {
			targets = texts[len(texts)-1:]
		}
		for _, text := range targets {
			if annotation, ok := interactionAnnotation(citation, text.spans); ok {
				annotations, _ := text.content["annotations"].([]map[string]any)
				text.content["annotations"] = append(annotations, annotation)
				break
			}
		}
	}
}

// interactionSteps 汇总整轮事件为步骤列表，合并全部音频分块为一段音频并将引用写入对应 text 块
func interactionSteps(result generationResult, audio outputAudioFormat, summaries bool) ([]map[string]any, error) {
	steps := make([]map[string]any, 0)
	audioWritten := false
	texts := make([]*interactionText, 0)
	var current *interactionText
	var codeIDs codeExecutionIDs
	source := 0
	type pendingText struct {
		stepIdx int
		field   string
		itemIdx int
		item    map[string]any
		buf     strings.Builder
	}
	var active pendingText
	active.stepIdx = -1
	flushActive := func() {
		if active.stepIdx >= 0 {
			active.item["text"] = active.buf.String()
			active.buf.Reset()
			active.item = nil
			active.stepIdx = -1
		}
	}
	startActive := func(stepIdx int, field string, itemIdx int, item map[string]any) {
		flushActive()
		active.stepIdx = stepIdx
		active.field = field
		active.itemIdx = itemIdx
		active.item = item
		active.buf.Reset()
		if text, ok := item["text"].(string); ok {
			active.buf.WriteString(text)
		}
	}
	for _, event := range result.events {
		event.Part = codeIDs.assign(event.Part)
		if signature := interactionOutputSignature(event); signature != "" {
			flushActive()
			steps = append(steps, map[string]any{"type": "thought", "signature": signature})
		}
		if event.Kind == aistudio.EventReasoning && !summaries {
			if event.ThoughtSignature == "" {
				continue
			}
			event.Kind = aistudio.EventThoughtSignature
		}
		if event.Kind == aistudio.EventMedia && event.InlineData != nil && strings.HasPrefix(event.InlineData.MIME, "audio/") {
			if audioWritten {
				continue
			}
			audio, err := joinedAudio(result.media)
			if err != nil {
				return nil, err
			}
			event.InlineData = &audio
			audioWritten = true
		}
		step, _, err := interactionStep(event, audio)
		if err != nil {
			return nil, err
		}
		if step == nil {
			continue
		}
		if len(steps) > 0 && step["type"] == steps[len(steps)-1]["type"] && (step["type"] == "model_output" || step["type"] == "thought") {
			stepIdx := len(steps) - 1
			previous := steps[stepIdx]
			field := "content"
			if step["type"] == "thought" {
				field = "summary"
			}
			items, _ := step[field].([]map[string]any)
			prior, _ := previous[field].([]map[string]any)
			for _, item := range items {
				if len(prior) > 0 && item["type"] == "text" && prior[len(prior)-1]["type"] == "text" {
					itemIdx := len(prior) - 1
					last := prior[itemIdx]
					if active.stepIdx != stepIdx || active.field != field || active.itemIdx != itemIdx {
						startActive(stepIdx, field, itemIdx, last)
					}
					nextText := item["text"].(string)
					sep := ""
					if event.Kind == aistudio.EventText && current != nil {
						sep = current.spacing.Separator(nextText, event.Transcript != nil)
					}
					if words, _ := item["annotations"].([]map[string]any); len(words) > 0 {
						annotations, _ := last["annotations"].([]map[string]any)
						last["annotations"] = append(annotations, shiftWordInfos(words, active.buf.Len()+len(sep))...)
					}
					active.buf.WriteString(sep)
					active.buf.WriteString(nextText)
				} else {
					flushActive()
					prior = append(prior, item)
					current = nil
					if item["type"] == "text" {
						startActive(stepIdx, field, len(prior)-1, item)
					}
					if field == "content" && item["type"] == "text" {
						current = &interactionText{content: item}
						if event.Kind == aistudio.EventText {
							current.spacing.Separator(event.Text, event.Transcript != nil)
						}
						texts = append(texts, current)
					}
				}
			}
			if len(prior) > 0 {
				previous[field] = prior
			}
			if signature, ok := step["signature"]; ok {
				previous["signature"] = signature
			}
		} else {
			flushActive()
			steps = append(steps, step)
			stepIdx := len(steps) - 1
			current = nil
			if content, _ := step["content"].([]map[string]any); step["type"] == "model_output" && len(content) == 1 && content[0]["type"] == "text" {
				startActive(stepIdx, "content", 0, content[0])
				current = &interactionText{content: content[0]}
				if event.Kind == aistudio.EventText {
					current.spacing.Separator(event.Text, event.Transcript != nil)
				}
				texts = append(texts, current)
			} else if summary, _ := step["summary"].([]map[string]any); step["type"] == "thought" && len(summary) == 1 && summary[0]["type"] == "text" {
				startActive(stepIdx, "summary", 0, summary[0])
			}
		}
		if event.Kind == aistudio.EventText && current != nil {
			textLen := 0
			if active.stepIdx >= 0 && active.field == "content" {
				textLen = active.buf.Len()
			} else if text, ok := current.content["text"].(string); ok {
				textLen = len(text)
			}
			current.spans = appendTextSpan(current.spans, textSpan{source: source, output: textLen - len(event.Text), length: len(event.Text)})
			source += len(event.Text)
		}
	}
	flushActive()
	annotateInteractionTexts(texts, result.citations)
	return steps, nil
}

// interactionTextDelta 直接拼装纯文本 step.delta 的 SSE 帧，字节与 officialOrder 编码一致
// eventID 为空时省略 event_id；其余事件返回 false
func interactionTextDelta(kind string, value map[string]any, eventID string) ([]byte, bool) {
	delta, _ := value["delta"].(map[string]any)
	index, indexed := value["index"].(int)
	text, texted := delta["text"].(string)
	if kind != "step.delta" || len(value) != 2 || len(delta) != 2 || delta["type"] != "text" || !indexed || !texted {
		return nil, false
	}
	frame := append(appendJSONString(append(sseFrameStart(kind, 96+len(text)), `{"delta":{"type":"text","text":`...), text), '}')
	if eventID != "" {
		frame = append(append(append(frame, `,"event_id":"`...), eventID...), '"')
	}
	frame = strconv.AppendInt(append(frame, `,"event_type":"step.delta","index":`...), int64(index), 10)
	return append(frame, "}\n\n"...), true
}

// streamInteraction 输出创建、步骤增量、步骤结束与交互终态，返回生成失败的错误；客户端流的响应头由调用方写出
func (s *server) streamInteraction(w http.ResponseWriter, r *http.Request, request interactionRequest, generate aistudio.GenerateRequest, audioExpected bool, previous responseHistory, current []aistudio.Content, created string, events <-chan aistudio.Event) error {
	return s.streamInteractionEvents(w, r, request, generate, audioExpected, previous, current, created, eventStream{ch: events})
}

func (s *server) streamInteractionEvents(w http.ResponseWriter, r *http.Request, request interactionRequest, generate aistudio.GenerateRequest, audioExpected bool, previous responseHistory, current []aistudio.Content, created string, events eventStream) error {
	sequence := 0
	send := func(kind string, value map[string]any) error {
		eventID := ""
		if request.stream != nil {
			sequence++
			eventID = strconv.Itoa(sequence)
		}
		if frame, ok := interactionTextDelta(kind, value, eventID); ok {
			return writeSSEFrame(w, frame)
		}
		value["event_type"] = kind
		if eventID != "" {
			value["event_id"] = eventID
		}
		return writeSSE(w, kind, officialOrder("interactions", value))
	}
	if !events.hasFirst && AccessLogModelGroup(r.Context()) != "" {
		var waitErr error
		events, waitErr = waitFirstModelEvent(r.Context(), events)
		if waitErr != nil {
			SetAccessLogError(r.Context(), waitErr)
			if shouldWriteRequestError(r, waitErr) {
				_ = send("error", interactionErrorEvent(waitErr, ""))
			}
			return waitErr
		}
	}
	if events.hasFirst {
		generate.Model = responseModel(r.Context(), generate.Model, events.first.ProviderModel)
	}
	if err := send("interaction.created", map[string]any{"interaction": interactionObject(generate, request.PreviousID, created, "in_progress", nil)}); err != nil {
		return nil
	}
	audio := request.audioFormat()
	index := -1
	active := ""
	var text *interactionText
	textLength, source := 0, 0
	pendingSignature := ""
	var codeIDs codeExecutionIDs
	closeStep := func() error {
		if active == "" {
			return nil
		}
		active = ""
		return send("step.stop", map[string]any{"index": index})
	}
	var emit func(aistudio.Event) error
	// flushSignature 输出正文步骤打开期间暂存的独立思考签名
	flushSignature := func() error {
		if pendingSignature == "" {
			return nil
		}
		signature := pendingSignature
		pendingSignature, text = "", nil
		return emit(aistudio.Event{Kind: aistudio.EventThoughtSignature, ThoughtSignature: signature})
	}
	emit = func(event aistudio.Event) error {
		if event.Kind == aistudio.EventReasoning && request.Generation.ThinkingSummaries == "none" {
			if event.ThoughtSignature == "" {
				return nil
			}
			event.Kind = aistudio.EventThoughtSignature
		}
		citations := interactionCitations(event)
		if signature := interactionOutputSignature(event); signature != "" {
			if err := emit(aistudio.Event{Kind: aistudio.EventThoughtSignature, ThoughtSignature: signature}); err != nil {
				return err
			}
		}
		if len(citations) > 0 {
			if text == nil {
				return nil
			}
			annotations := make([]map[string]any, 0, len(citations))
			for _, citation := range citations {
				if annotation, ok := interactionAnnotation(citation, text.spans); ok {
					annotations = append(annotations, annotation)
				}
			}
			if len(annotations) == 0 {
				return nil
			}
			return send("step.delta", map[string]any{"index": index, "delta": map[string]any{"type": "text_annotation_delta", "annotations": annotations}})
		}
		event.Part = codeIDs.assign(event.Part)
		step, delta, err := interactionStep(event, audio)
		if err != nil || step == nil {
			return err
		}
		kind := step["type"].(string)
		if delta == nil || delta["type"] != "text" || kind != "model_output" {
			text = nil
		} else if text == nil {
			text, textLength = &interactionText{}, 0
		}
		if text != nil {
			rawText := delta["text"].(string)
			sep := ""
			if event.Kind == aistudio.EventText {
				sep = text.spacing.Separator(rawText, event.Transcript != nil)
				if sep != "" {
					delta["text"] = sep + rawText
					if words, _ := delta["annotations"].([]map[string]any); len(words) > 0 {
						delta["annotations"] = shiftWordInfos(words, len(sep))
					}
				}
				text.spans = appendTextSpan(text.spans, textSpan{source: source, output: textLength + len(sep), length: len(rawText)})
				source += len(rawText)
			}
			textLength += len(sep) + len(rawText)
		}
		standalone := kind == "function_call" || interactionToolStepKind(kind)
		if active != kind || standalone {
			if err := closeStep(); err != nil {
				return err
			}
			index++
			active = kind
			start := map[string]any{"type": kind}
			if kind == "model_output" {
				start["content"] = []any{}
			}
			if kind == "thought" {
				start["summary"] = []any{}
			}
			switch {
			case kind == "function_call":
				start, delta = interactionCallStream(step)
			case standalone:
				start = maps.Clone(step)
				delete(start, "signature")
			}
			if err := send("step.start", map[string]any{"index": index, "step": start}); err != nil {
				return err
			}
		}
		if delta == nil {
			return nil
		}
		words, _ := delta["annotations"].([]map[string]any)
		if len(words) > 0 {
			delta = map[string]any{"type": "text", "text": delta["text"]}
		}
		if err := send("step.delta", map[string]any{"index": index, "delta": delta}); err != nil || len(words) == 0 {
			return err
		}
		return send("step.delta", map[string]any{"index": index, "delta": map[string]any{"type": "text_annotation_delta", "annotations": shiftWordInfos(words, textLength-len(delta["text"].(string)))}})
	}
	result, err := collectStreamEvents(r.Context(), events, func(event aistudio.Event) error {
		if event.Kind == aistudio.EventMedia && event.InlineData != nil && strings.HasPrefix(event.InlineData.MIME, "audio/") && !audio.streams(*event.InlineData) {
			return nil
		}
		if len(interactionCitations(event)) == 0 {
			if err := flushSignature(); err != nil {
				return err
			}
		}
		if text != nil && (event.Kind == aistudio.EventThoughtSignature || event.Kind == aistudio.EventText && event.Text == "" && event.ThoughtSignature != "") {
			pendingSignature = event.ThoughtSignature
			return nil
		}
		return emit(event)
	}, false)
	if err == nil {
		for _, media := range result.media {
			if !strings.HasPrefix(media.MIME, "audio/") || audio.streams(media) {
				continue
			}
			var audio aistudio.Blob
			audio, err = joinedAudio(result.media)
			if err == nil {
				err = emit(aistudio.Event{Kind: aistudio.EventMedia, InlineData: &audio})
			}
			break
		}
	}
	if err == nil {
		err = validateInteractionResult(audioExpected, result)
	}
	if err != nil {
		SetAccessLogError(r.Context(), err)
		if shouldWriteRequestError(r, err) {
			_ = send("error", interactionErrorEvent(err, ""))
		}
		return err
	}
	if err := closeStep(); err != nil {
		return nil
	}
	result.usage = request.cache.usage(result.usage)
	generate.Model = responseModel(r.Context(), generate.Model, result.providerModel)
	completed := interactionObject(generate, request.PreviousID, created, interactionStatus(result), &result)
	if request.Store == nil || *request.Store {
		s.storeInteraction(request, previous, current, result, completed)
	}
	if err := send("interaction.completed", map[string]any{"interaction": completed}); err != nil {
		SetAccessLogError(r.Context(), fmt.Errorf("interaction completion: %w", err))
	}
	return nil
}

func interactionErrorEvent(err error, eventID string) map[string]any {
	event := map[string]any{"event_type": "error", "error": map[string]any{"code": geminiErrorStatus(err), "message": publicReason(err)}}
	if eventID != "" {
		event["event_id"] = eventID
	}
	return event
}

// interactionOutputSignature 提取函数调用、正文与媒体携带的可回传思考签名，输出为其前的 thought 步骤
func interactionOutputSignature(event aistudio.Event) string {
	switch event.Kind {
	case aistudio.EventToolCall:
		return cmp.Or(event.FunctionCall.ThoughtSignature, event.ThoughtSignature)
	case aistudio.EventText, aistudio.EventMedia:
		return event.ThoughtSignature
	}
	return ""
}
