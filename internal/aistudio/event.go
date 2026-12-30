package aistudio

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// FrameDecoder 将 GenerateContent 流的 field 1 repeated 帧转换为规范事件
// 非并发安全，每个生成流独占一个实例；帧结构见 docs/protocol.md「增量流、思考、usage、来源与错误」
type FrameDecoder struct {
	usage *Usage
	// observeUsage 仅报告没有事件可携带用量的帧，不向公开流插入事件。
	observeUsage func(*Usage)
	finished     bool
	frames       int
	lastFrame    json.RawMessage
	// continuable 表示请求开启了自动续写
	continuable bool
	// continueAtMaxTokens 表示本轮输出上限低于请求的输出总上限
	continueAtMaxTokens bool
	// latestToken 为已出现的最近一个续写 token
	latestToken string
	// continuation 为本轮结束后下一轮使用的续写 token
	continuation string
	// continuationRequired 表示上游要求续写
	continuationRequired bool
	// safetyRatings 是最近一帧候选的安全评级
	safetyRatings []SafetyRating
	// systemRoleTokens 是请求系统指令的 user 角色计入上游输入用量的 token 数
	systemRoleTokens int64
	// generation 是同一流交错多条生成时保留的第一条生成的标记
	generation string
	// turnTokenRaw、turnToken 与 responseID 是最近一帧的轮次令牌原文及其解码结果，同一流中令牌不变时沿用
	turnTokenRaw []byte
	turnToken    string
	responseID   string
	// 复用切分缓冲以消除每帧临时切片的堆逃逸
	frameFields     [10]json.RawMessage
	candidateFields [10]json.RawMessage
	candidateList   [1]json.RawMessage
	contentFields   [2]json.RawMessage
	partList        [4]json.RawMessage
	partFields      [27]json.RawMessage
}

func NewFrameDecoder() *FrameDecoder {
	return &FrameDecoder{}
}

// decodeValid 解码已确认合法的 JSON 流帧，见 docs/protocol.md「增量流、思考、usage、来源与错误」
// 帧槽位：0 candidates、1 promptFeedback、2 usage、4 generation 标识、7 turnToken
// 候选槽位：0 content、1 finishReason、3 finishMessage、4 safetyRatings、
// 6 citations、7 grounding、8 continuationToken
func (d *FrameDecoder) decodeValid(raw json.RawMessage) ([]Event, error) {
	d.frames++
	frame, err := splitArray(raw, "$[0][]", raw, d.frameFields[:0])
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	if len(frame) == 0 {
		return nil, d.protocolError("$[0][]", "空流帧", raw)
	}
	if isJSONNull(frame[0]) {
		if feedbackRaw := rawAt(frame, 1); !isJSONNull(feedbackRaw) {
			feedback, err := decodePromptFeedback(feedbackRaw, raw)
			if err != nil {
				return nil, err
			}
			if usageRaw := rawAt(frame, 2); !isJSONNull(usageRaw) {
				usage, complete, err := decodeUsage(usageRaw, raw)
				if err != nil {
					return nil, err
				}
				if complete {
					usage = excludeSystemRole(usage, d.systemRoleTokens)
					feedback.Usage = &usage
				}
			}
			return nil, feedback
		}
		// 无候选的单独用量帧只供内部观察，不改变公开流的最终用量。
		if usageRaw := rawAt(frame, 2); d.observeUsage != nil && !isJSONNull(usageRaw) {
			if usage, complete, err := decodeUsage(usageRaw, raw); err == nil && complete {
				usage = excludeSystemRole(usage, d.systemRoleTokens)
				d.observeUsage(&usage)
			}
		}
		return nil, nil
	}
	if generationRaw := rawAt(frame, 4); !isJSONNull(generationRaw) {
		var generation []json.RawMessage
		if json.Unmarshal(generationRaw, &generation) == nil && len(generation) > 0 {
			if d.generation == "" {
				d.generation = string(generation[0])
			} else if string(generation[0]) != d.generation {
				return nil, nil
			}
		}
	}
	candidates, err := splitArray(frame[0], "$[0][][0]", raw, d.candidateList[:0])
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	if len(candidates) != 1 {
		return nil, d.protocolError("$[0][][0]", "候选数量不是现场确认的 1", raw)
	}
	candidate, err := splitArray(candidates[0], "$[0][][0][0]", raw, d.candidateFields[:0])
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	finishRaw := rawAt(candidate, 1)
	var turnToken, responseID string
	if tokenRaw := rawAt(frame, 7); !isJSONNull(tokenRaw) {
		if !bytes.Equal(tokenRaw, d.turnTokenRaw) {
			d.turnTokenRaw = append(d.turnTokenRaw[:0], tokenRaw...)
			d.turnToken, d.responseID = "", ""
			if token, err := rawString(tokenRaw, "", nil); err == nil {
				d.turnToken, d.responseID = token, turnResponseID(token)
			}
		}
		turnToken, responseID = d.turnToken, d.responseID
	}
	frameToken := ""
	if d.continuable {
		_ = json.Unmarshal(rawAt(candidate, 8), &frameToken)
		if frameToken != "" {
			d.latestToken = frameToken
		}
	}
	events := make([]Event, 0, 1)
	if len(candidate) > 0 && !isJSONNull(candidate[0]) {
		if events, err = d.decodeContent(events, candidate[0], raw); err != nil {
			return nil, err
		}
	}
	if citationsRaw := rawAt(candidate, 6); !isJSONNull(citationsRaw) {
		citations, err := decodeCitations(citationsRaw, raw)
		if err != nil {
			return nil, err
		}
		for index := range citations {
			citation := citations[index]
			events = append(events, Event{Kind: EventCitation, Citation: &citation})
		}
	}
	if groundingRaw := rawAt(candidate, 7); !isJSONNull(groundingRaw) {
		grounding, err := decodeGroundingMetadata(groundingRaw, "$[0][][0][0][7]", raw)
		if err != nil {
			return nil, err
		}
		events = append(events, Event{Kind: EventGrounding, Grounding: &grounding})
	}
	if ratingsRaw := rawAt(candidate, 4); !isJSONNull(ratingsRaw) {
		if d.safetyRatings, err = decodeSafetyRatings(ratingsRaw, "$[0][][0][0][4]", raw); err != nil {
			return nil, err
		}
	}
	var frameUsage *Usage
	if usageRaw := rawAt(frame, 2); !isJSONNull(usageRaw) {
		usage, complete, err := decodeUsage(usageRaw, raw)
		if err != nil {
			return nil, err
		}
		if complete {
			usage = excludeSystemRole(usage, d.systemRoleTokens)
			d.usage = &usage
			frameUsage = &usage
		}
	}
	if !isJSONNull(finishRaw) {
		finishCode, err := rawInt64(finishRaw, "$[0][][0][0][1]", raw)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		if d.continuable && (finishCode == 22 || finishCode == 2 && frameToken != "" && d.continueAtMaxTokens) {
			d.continuationRequired = true
			d.continuation = d.latestToken
			if d.continuation == "" {
				d.lastFrame = append(json.RawMessage(nil), raw...)
			}
			d.finished = true
			return d.withFrame(events, turnToken, responseID, frameUsage), nil
		}
		finishReason := decodeFinishReason(finishCode)
		var finishMessage string
		if messageRaw := rawAt(candidate, 3); !isJSONNull(messageRaw) {
			_ = json.Unmarshal(messageRaw, &finishMessage)
		}
		if !d.finished && ValidFinishReason(finishReason) {
			for index := range events {
				events[index].FinishFrame = true
			}
			if d.usage != nil {
				usage := *d.usage
				events = append(events, Event{Kind: EventUsage, Usage: &usage})
			}
			events = append(events, Event{Kind: EventFinish, FinishReason: finishReason, FinishMessage: finishMessage, SafetyRatings: d.safetyRatings})
			d.finished = true
		}
	}
	return d.withFrame(events, turnToken, responseID, frameUsage), nil
}

// withFrame 把流帧 field 8 的轮次令牌、令牌中的 responseId 与该帧用量写入该帧的全部事件
func (d *FrameDecoder) withFrame(events []Event, token string, responseID string, usage *Usage) []Event {
	if len(events) == 0 && usage != nil && d.observeUsage != nil {
		d.observeUsage(usage)
	}
	for index := range events {
		events[index].TurnToken = token
		events[index].ResponseID = responseID
		events[index].FrameUsage = usage
	}
	return events
}

// turnResponseID 返回轮次令牌 v1_ 之后 Base64 protobuf 的 field 2，即该响应的 responseId
func turnResponseID(token string) string {
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, "v1_"))
	if err != nil {
		return ""
	}
	for len(data) > 0 {
		tag, n := binary.Uvarint(data)
		if n <= 0 || tag&7 != 2 {
			return ""
		}
		size, m := binary.Uvarint(data[n:])
		if m <= 0 || size > uint64(len(data)-n-m) {
			return ""
		}
		value := data[n+m : n+m+int(size)]
		if tag>>3 == 2 {
			return string(value)
		}
		data = data[n+m+int(size):]
	}
	return ""
}

// excludeSystemRole 从上游用量的输入、总量与 TEXT 输入模态中减去系统指令的角色 token
func excludeSystemRole(usage Usage, tokens int64) Usage {
	usage.InputTokens -= tokens
	usage.TotalTokens -= tokens
	if usage.Details != nil {
		details := *usage.Details
		details.PromptTokensDetails = subtractTextTokens(details.PromptTokensDetails, tokens)
		usage.Details = &details
	}
	return usage
}

func decodePromptFeedback(raw json.RawMessage, evidence json.RawMessage) (*PromptFeedbackError, error) {
	feedback, err := splitArray(raw, "$[0][][1]", evidence, nil)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	reason, err := rawInt64(rawAt(feedback, 0), "$[0][][1][0]", evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	var message string
	_ = json.Unmarshal(rawAt(feedback, 2), &message)
	var ratings []SafetyRating
	if ratingsRaw := rawAt(feedback, 1); !isJSONNull(ratingsRaw) {
		if ratings, err = decodeSafetyRatings(ratingsRaw, "$[0][][1][1]", evidence); err != nil {
			return nil, err
		}
	}
	return &PromptFeedbackError{Reason: decodePromptBlockReason(reason), Message: message, SafetyRatings: ratings, Raw: append(json.RawMessage(nil), raw...)}, nil
}

var promptBlockReasons = []string{"unspecified", "safety", "other", "blocklist", "prohibited_content", "image_safety"}

func decodePromptBlockReason(reason int64) string {
	if reason >= 0 && int(reason) < len(promptBlockReasons) {
		return promptBlockReasons[reason]
	}
	return fmt.Sprintf("provider_%d", reason)
}

// finishReasons 映射 GenerateContent candidate[1] 完成码到规范结束原因（22 为自动续写）
var finishReasons = map[int64]string{
	0: "unspecified", 1: "stop", 2: "max_tokens", 3: "safety", 4: "recitation",
	5: "other", 6: "language", 7: "blocklist", 8: "prohibited_content", 9: "spii",
	10: "malformed_function_call", 11: "image_safety", 12: "unexpected_tool_call",
	13: "too_many_tool_calls", 14: "image_prohibited_content", 15: "image_other",
	16: "no_image", 17: "image_recitation", 18: "missing_thought_signature",
	19: "malformed_response", 22: "continuation",
}

// ValidFinishReason 判断结束原因是否表示已完成，保留上游将来新增的非空枚举。
func ValidFinishReason(reason string) bool {
	name := strings.ToLower(strings.TrimSpace(reason))
	name = strings.TrimPrefix(name, "finish_reason_")
	name = strings.TrimSpace(strings.TrimPrefix(name, "provider_"))
	return name != "" && name != "0" && name != "unspecified"
}

func decodeFinishReason(code int64) string {
	if name, ok := finishReasons[code]; ok {
		return name
	}
	return fmt.Sprintf("provider_%d", code)
}

// End 校验流已经出现正常完成帧
func (d *FrameDecoder) End() error {
	if d.continuationRequired && d.continuation == "" {
		return d.protocolError("$[0][][0][0][8]", "上游要求续写但响应没有续写 token", d.lastFrame)
	}
	if d.finished {
		return nil
	}
	return &StreamInterruptedError{Method: "GenerateContent", Frames: d.frames, Err: errMissingFinishFrame}
}

// decodeContent 把候选内容各 part 的事件追加到 events
func (d *FrameDecoder) decodeContent(events []Event, raw json.RawMessage, evidence json.RawMessage) ([]Event, error) {
	content, err := splitArray(raw, "$[0][][0][0][0]", evidence, d.contentFields[:0])
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	if len(content) == 0 {
		return events, nil
	}
	roleRaw := rawAt(content, 1)
	if !bytes.Equal(bytes.TrimSpace(roleRaw), []byte(`"model"`)) {
		role, err := rawString(roleRaw, "$[0][][0][0][0][1]", evidence)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		if role != "model" {
			return nil, d.protocolError("$[0][][0][0][0][1]", "响应角色不是 model", roleRaw)
		}
	}
	partsRaw := rawAt(content, 0)
	if isJSONNull(partsRaw) {
		return events, nil
	}
	parts, err := splitArray(partsRaw, "$[0][][0][0][0][0]", evidence, d.partList[:0])
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	for index, partRaw := range parts {
		if events, err = d.decodePartAt(events, partRaw, "", index, evidence); err != nil {
			return nil, err
		}
	}
	return events, nil
}

func partPath(path string, index int) string {
	if path != "" {
		return path
	}
	if index == 0 {
		return "$[0][][0][0][0][0][0]"
	}
	return fmt.Sprintf("$[0][][0][0][0][0][%d]", index)
}

// decodePart 把一个 part 的事件追加到 events
func (d *FrameDecoder) decodePart(events []Event, raw json.RawMessage, path string, evidence json.RawMessage) ([]Event, error) {
	return d.decodePartAt(events, raw, path, 0, evidence)
}

// decodePartAt 解码响应 Part 数组：1 text、2 inlineMedia、7 executableCode、8 codeExecutionResult、
// 10 functionCall、12 thought、14 thoughtSignature、22 transcript、25/26 serverToolCall/Response
func (d *FrameDecoder) decodePartAt(events []Event, raw json.RawMessage, path string, index int, evidence json.RawMessage) ([]Event, error) {
	part, err := splitArray(raw, "$[0][][0][0][0][0][0]", evidence, d.partFields[:0])
	if err != nil {
		if pe, ok := err.(*ProtocolEvidenceError); ok && (path != "" || index != 0) {
			pe.Path = partPath(path, index)
		}
		return nil, withMethod(err, "GenerateContent")
	}
	thought := false
	if thoughtRaw := rawAt(part, 12); !isJSONNull(thoughtRaw) {
		thought, err = rawBool(thoughtRaw, "", raw)
		if err != nil {
			if pe, ok := err.(*ProtocolEvidenceError); ok {
				pe.Path = partPath(path, index) + "[12]"
			}
			return nil, withMethod(err, "GenerateContent")
		}
	}
	signature := ""
	if signatureRaw := rawAt(part, 14); !isJSONNull(signatureRaw) {
		signature, err = rawString(signatureRaw, "", raw)
		if err != nil {
			if pe, ok := err.(*ProtocolEvidenceError); ok {
				pe.Path = partPath(path, index) + "[14]"
			}
			return nil, withMethod(err, "GenerateContent")
		}
	}
	start := len(events)
	textEvent := -1
	if textRaw := rawAt(part, 1); !isJSONNull(textRaw) {
		text, err := rawString(textRaw, "", raw)
		if err != nil {
			if pe, ok := err.(*ProtocolEvidenceError); ok {
				pe.Path = partPath(path, index) + "[1]"
			}
			return nil, withMethod(err, "GenerateContent")
		}
		if text != "" {
			kind := EventText
			if thought {
				kind = EventReasoning
			}
			events = append(events, Event{Kind: kind, Text: text, Thought: thought, ThoughtSignature: signature})
			if kind == EventText {
				textEvent = len(events) - 1
			}
		}
	}
	if inlineRaw := rawAt(part, 2); !isJSONNull(inlineRaw) {
		media, err := decodeInlineMedia(inlineRaw, partPath(path, index)+"[2]", raw)
		if err != nil {
			return nil, err
		}
		events = append(events, mediaEvent(Part{InlineData: &media, Thought: thought, ThoughtSignature: signature}))
	}
	if codeRaw := rawAt(part, 7); !isJSONNull(codeRaw) {
		code, err := decodeExecutableCode(codeRaw, partPath(path, index)+"[7]", raw)
		if err != nil {
			return nil, err
		}
		events = append(events, Event{Kind: EventExecutableCode, ExecutableCode: &code, ThoughtSignature: signature})
	}
	if resultRaw := rawAt(part, 8); !isJSONNull(resultRaw) {
		result, err := decodeCodeExecutionResult(resultRaw, partPath(path, index)+"[8]", raw)
		if err != nil {
			return nil, err
		}
		events = append(events, Event{Kind: EventCodeExecutionResult, CodeExecutionResult: &result, ThoughtSignature: signature})
	}
	if callRaw := rawAt(part, 10); !isJSONNull(callRaw) {
		call, err := decodeFunctionCall(callRaw, partPath(path, index)+"[10]", raw)
		if err != nil {
			return nil, err
		}
		call.ThoughtSignature = signature
		events = append(events, Event{Kind: EventToolCall, FunctionCall: &call, ThoughtSignature: signature})
	}
	if transcriptRaw := rawAt(part, 22); !isJSONNull(transcriptRaw) {
		transcript, err := decodeTranscriptMetadata(transcriptRaw, partPath(path, index)+"[22]", raw)
		if err != nil {
			return nil, err
		}
		if textEvent >= 0 && events[textEvent].Text == transcript.Text {
			events[textEvent].Transcript = &transcript
		} else {
			events = append(events, Event{
				Kind: EventText, Text: transcript.Text, Transcript: &transcript, ThoughtSignature: signature,
			})
		}
	}
	if len(part) > 25 {
		p := partPath(path, index)
		for _, field := range [2]struct {
			index int
			kind  EventKind
		}{{25, EventServerToolCall}, {26, EventServerToolResponse}} {
			if value := rawAt(part, field.index); !isJSONNull(value) {
				step, err := decodeServerToolStep(value, fmt.Sprintf("%s[%d]", p, field.index), raw)
				if err != nil {
					return nil, err
				}
				event := Event{Kind: field.kind, ThoughtSignature: signature}
				if field.kind == EventServerToolCall {
					event.ToolCall = step
				} else {
					event.ToolResponse = step
				}
				events = append(events, event)
				if field.kind == EventServerToolResponse && step.Type == "URL_CONTEXT" {
					grounding, err := urlContextGrounding(step, fmt.Sprintf("%s[%d]", path, field.index), raw)
					if err != nil {
						return nil, err
					}
					events = append(events, Event{Kind: EventGrounding, Grounding: grounding})
				}
			}
		}
	}
	if len(events) == start && signature != "" {
		events = append(events, Event{Kind: EventThoughtSignature, ThoughtSignature: signature})
	}
	return events, nil
}

func decodeCitations(raw json.RawMessage, evidence json.RawMessage) ([]Citation, error) {
	metadata, err := splitArray(raw, "$[0][][0][0][6]", evidence, nil)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	entriesRaw := rawAt(metadata, 0)
	if isJSONNull(entriesRaw) {
		return nil, nil
	}
	entries, err := splitArray(entriesRaw, "$[0][][0][0][6][0]", evidence, nil)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	citations := make([]Citation, 0, len(entries))
	for index, entryRaw := range entries {
		path := fmt.Sprintf("$[0][][0][0][6][0][%d]", index)
		entry, err := splitArray(entryRaw, path, evidence, nil)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		url, err := rawString(rawAt(entry, 2), path+"[2]", evidence)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		title, err := optionalStringField(entry, 3, path, evidence)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		citations = append(citations, Citation{URL: url, Title: title})
	}
	return citations, nil
}

// decodeUsage 解码 frame[2] 用量数组：0 input、1 output、2 total、3 cached、7 tool、9 reasoning
// 索引 4/5/6/8 为各模态细分；缺少 input 或 total 时返回 complete=false，见 docs/protocol.md「Usage」
func decodeUsage(raw json.RawMessage, evidence json.RawMessage) (Usage, bool, error) {
	var fields [10]json.RawMessage
	values, err := splitArray(raw, "$[0][][2]", evidence, fields[:0])
	if err != nil {
		return Usage{}, false, withMethod(err, "GenerateContent")
	}
	if isJSONNull(rawAt(values, 0)) || isJSONNull(rawAt(values, 2)) {
		return Usage{}, false, nil
	}
	input, err := rawInt64(values[0], "$[0][][2][0]", raw)
	if err != nil {
		return Usage{}, false, withMethod(err, "GenerateContent")
	}
	output := int64(0)
	outputMissing := isJSONNull(values[1])
	if !outputMissing {
		output, err = rawInt64(values[1], "$[0][][2][1]", raw)
		if err != nil {
			return Usage{}, false, withMethod(err, "GenerateContent")
		}
	}
	total, err := rawInt64(values[2], "$[0][][2][2]", raw)
	if err != nil {
		return Usage{}, false, withMethod(err, "GenerateContent")
	}
	cached, err := optionalIntField(values, 3, "$[0][][2]", raw)
	if err != nil {
		return Usage{}, false, withMethod(err, "GenerateContent")
	}
	reasoning := int64(0)
	toolTokens, err := optionalIntField(values, 7, "$[0][][2]", raw)
	if err != nil {
		return Usage{}, false, withMethod(err, "GenerateContent")
	}
	if reasoning, err = optionalIntField(values, 9, "$[0][][2]", raw); err != nil {
		return Usage{}, false, withMethod(err, "GenerateContent")
	}
	usage := Usage{
		InputTokens: input, CachedTokens: cached, OutputTokens: output, ReasoningTokens: reasoning,
		ToolTokens: toolTokens, TotalTokens: total, OutputTokensMissing: outputMissing,
	}
	var details UsageDetails
	for index, target := range []*[]ModalityTokenCount{&details.PromptTokensDetails, &details.CacheTokensDetails, &details.CandidatesTokensDetails, nil, &details.ToolUsePromptTokensDetails} {
		if target == nil {
			continue
		}
		if *target, err = decodeModalityTokenCounts(rawAt(values, index+4), usageDetailPaths[index], raw, modalityNames); err != nil {
			return Usage{}, false, withMethod(err, "GenerateContent")
		}
	}
	if details.present() {
		usage.Details = &details
	}
	return usage, true, nil
}

// usageDetailPaths 是 usageMetadata 中各模态明细字段的位置
var usageDetailPaths = [...]string{"$[0][][2][4]", "$[0][][2][5]", "$[0][][2][6]", "$[0][][2][7]", "$[0][][2][8]"}

// evidenceAt 把 err 中协议证据错误的位置设为 path 后返回 err
func evidenceAt(err error, path string) error {
	var evidence *ProtocolEvidenceError
	if errors.As(err, &evidence) {
		evidence.Path = path
	}
	return err
}

// modalityNames 是 GenerateContent 与 CountTokens 用量中 ModalityTokenCount.modality 的枚举名
var modalityNames = map[int64]string{0: "MODALITY_UNSPECIFIED", 1: "TEXT", 2: "IMAGE", 3: "VIDEO", 4: "AUDIO", 5: "DOCUMENT"}

// interactionModalityNames 是 Interaction 用量按模态明细的枚举名，音频与视频的编号与 modalityNames 相反
var interactionModalityNames = map[int64]string{0: "MODALITY_UNSPECIFIED", 1: "TEXT", 2: "IMAGE", 3: "AUDIO", 4: "VIDEO", 5: "DOCUMENT"}

// decodeModalityTokenCounts 按 names 解码 repeated ModalityTokenCount 的 [modality, token_count] 数组，字段为空时返回 nil
func decodeModalityTokenCounts(raw json.RawMessage, path string, evidence json.RawMessage, names map[int64]string) ([]ModalityTokenCount, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	var list [4]json.RawMessage
	items, err := splitArray(raw, path, evidence, list[:0])
	if err != nil {
		return nil, err
	}
	counts := make([]ModalityTokenCount, 0, len(items))
	for index, item := range items {
		var pair [2]json.RawMessage
		fields, err := splitArray(item, "", evidence, pair[:0])
		if err != nil {
			return nil, evidenceAt(err, fmt.Sprintf("%s[%d]", path, index))
		}
		var code, count int64
		if value := rawAt(fields, 0); !isJSONNull(value) {
			if code, err = rawInt64(value, "", evidence); err != nil {
				return nil, evidenceAt(err, fmt.Sprintf("%s[%d][0]", path, index))
			}
		}
		if value := rawAt(fields, 1); !isJSONNull(value) {
			if count, err = rawInt64(value, "", evidence); err != nil {
				return nil, evidenceAt(err, fmt.Sprintf("%s[%d][1]", path, index))
			}
		}
		name, ok := names[code]
		if !ok {
			return nil, &ProtocolEvidenceError{Path: fmt.Sprintf("%s[%d][0]", path, index), Detail: fmt.Sprintf("未识别的 modality %d", code), Raw: evidence}
		}
		counts = append(counts, ModalityTokenCount{Modality: name, TokenCount: count})
	}
	return counts, nil
}

func (d *FrameDecoder) protocolError(path string, detail string, raw json.RawMessage) error {
	return &ProtocolEvidenceError{Method: "GenerateContent", Path: path, Detail: detail, Raw: append(json.RawMessage(nil), raw...)}
}
