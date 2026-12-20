package aistudio

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// AssistantStreamDecoder 按 docs/build.md「任务流」把写代码助手的步骤快照流解码为增量事件
// 单流独占，非并发安全
type AssistantStreamDecoder struct {
	// Legacy 为 true 时解码 StreamCodeAssistantOfflineGeneration（步骤在 msg[2]）；
	// 为 false 时解码 agency StreamRunAgentTask（步骤在 msg[0]）
	Legacy bool
	// Functions 是请求声明的函数名，不为空时正文中的调用代码块解码为函数调用
	Functions []string
	// Reopen 在流分段（hasMore）或回复完成前正常结束时重连同一任务
	Reopen func() (io.ReadCloser, error)
	// OnMeta 在 agency 流收到 trajectory、游标、交互 ID 或首个用户步骤号时通知调用方
	OnMeta        func(trajectory string, cursor int64, interactionID string, cancelStep *int64)
	emitted       map[int64][]string
	usage         map[int64]Usage
	searched      map[int64]bool
	grounding     *GroundingMetadata
	trajectory    string
	cursor        int64
	interactionID string
	hasMore       bool
	cancelStep    *int64
	// pendingErr 暂存不带详情的泛化失败步骤，以便继续读取紧随其后的详因错误步骤
	pendingErr *RPCError
	// searches 是已完成的 search_web 的查询与摘要，供下一轮补回对话历史
	searches []string
	// held 是扣下的正文：可能的代码块围栏开头，或尚未结束的调用候选代码块
	held string
	// block 表示 held 以调用候选代码块开头；other 表示正处在其他代码块内，otherFence 为其开围栏反引号数
	// lineCols 追踪当前正文距最近换行的缩进列数（>3 表示不在行首）
	block      bool
	other      bool
	otherFence int
	lineCols   int
	// called 表示已输出函数调用，malformed 表示 function_calls 代码块无法解码，invalidTool 表示声明了客户端函数时模型调用了被禁止的工作区内置工具
	called      bool
	malformed   bool
	invalidTool bool
	lastStep    int64
	wroteText   bool
	finished    bool
	// answered 仅用于 legacy StreamCodeAssistantOfflineGeneration：表示最近解码的步骤已完成、含正文且无工具动作，即本轮回复结束
	answered bool
	// stopped 表示不再读取本任务后续步骤：函数调用之后模型继续输出正文、上游后续步骤失败，或模型调用了被禁止的工作区工具、交回的提问缺少调用块
	stopped bool
	// failed 表示上游任务以失败步骤结束，不再需要取消
	failed bool
}

// DecodeAssistantStream 解码 StreamRunAgentTask 或 StreamCodeAssistantOfflineGeneration 的响应并把事件交给 emit
// 响应带 hasMore 或消息列表在回复完成前正常结束时经 Reopen 重连任务流继续读取
// 停止读取与以已有内容结束本轮的条件见 docs/build.md「任务流」
func DecodeAssistantStream(source io.Reader, decoder *AssistantStreamDecoder, emit func(Event) error) error {
	err := decodeAssistantMessages(source, decoder, emit)
	for reopened := 0; err == nil && !decoder.stopped && decoder.pendingErr == nil && decoder.Reopen != nil; reopened++ {
		if !decoder.hasMore && (decoder.finished || reopened >= 1) {
			break
		}
		if reopened >= 3 {
			break
		}
		decoder.hasMore = false
		decoder.answered = false
		var next io.ReadCloser
		next, err = decoder.Reopen()
		if err != nil {
			break
		}
		err = errors.Join(decodeAssistantMessages(next, decoder, emit), next.Close())
	}
	if err != nil {
		return err
	}
	events, err := decoder.End()
	if err != nil {
		return err
	}
	for _, event := range events {
		if err := emit(event); err != nil {
			return err
		}
	}
	return nil
}

func (d *AssistantStreamDecoder) streamMethod() string {
	if d.Legacy {
		return assistantLegacyStreamMethod
	}
	return assistantStreamMethod
}

// decodeAssistantMessages 读取一条任务流的消息列表与流尾状态
func decodeAssistantMessages(source io.Reader, decoder *AssistantStreamDecoder, emit func(Event) error) error {
	method := decoder.streamMethod()
	reader := &streamReadRecorder{source: source}
	stream := json.NewDecoder(newSparseJSONReader(reader))
	stream.UseNumber()
	index := 0
	fail := func(path string, detail string) error {
		return reader.failure(method, index, &ProtocolEvidenceError{Method: method, Path: path, Detail: detail})
	}
	if token, err := stream.Token(); err != nil || token != json.Delim('[') {
		return fail("$", "根值不是数组")
	}
	if !stream.More() {
		return fail("$", "根数组缺少消息列表")
	}
	if token, err := stream.Token(); err != nil || token != json.Delim('[') {
		return fail("$[0]", "消息列表不是数组")
	}
	for ; !decoder.answered && !decoder.stopped && stream.More(); index++ {
		var raw json.RawMessage
		if err := stream.Decode(&raw); err != nil {
			return fail(fmt.Sprintf("$[0][%d]", index), err.Error())
		}
		events, err := decoder.Decode(raw, fmt.Sprintf("$[0][%d]", index))
		if err != nil {
			return err
		}
		for _, event := range events {
			if err := emit(event); err != nil {
				return err
			}
		}
	}
	if !decoder.answered && !decoder.stopped {
		if token, err := stream.Token(); err != nil || token != json.Delim(']') {
			return fail("$[0]", "消息列表没有正常结束")
		}
		for stream.More() {
			var raw json.RawMessage
			if err := stream.Decode(&raw); err != nil {
				return fail("$", err.Error())
			}
			if err := trailerError(method, raw); err != nil {
				return err
			}
		}
		_, _ = stream.Token()
		if !decoder.Legacy {
			_, _ = io.Copy(io.Discard, source)
		}
	}
	return reader.failure(method, index, nil)
}

func (d *AssistantStreamDecoder) notifyMeta() {
	if d.OnMeta != nil {
		d.OnMeta(d.trajectory, d.cursor, d.interactionID, d.cancelStep)
	}
}

// Decode 解码一条任务流消息：
// agency 模式为 [[步骤...], trajectory ID, 游标字符串, hasMore, [交互 ID, 游标字符串]]；
// legacy 模式为 [null, null, [步骤...], trajectory ID]
func (d *AssistantStreamDecoder) Decode(raw json.RawMessage, path string) ([]Event, error) {
	if d.emitted == nil {
		d.emitted = make(map[int64][]string)
		d.usage = make(map[int64]Usage)
		d.searched = make(map[int64]bool)
	}
	method := d.streamMethod()
	message, err := rawArray(raw, path, raw)
	if err != nil {
		return nil, withMethod(err, method)
	}
	stepsIndex := 0
	if d.Legacy {
		stepsIndex = 2
	} else {
		metaChanged := false
		if trajRaw := rawAt(message, 1); !isJSONNull(trajRaw) {
			traj, err := rawString(trajRaw, path+"[1]", raw)
			if err != nil {
				return nil, withMethod(err, method)
			}
			if traj != "" && traj != d.trajectory {
				d.trajectory = traj
				metaChanged = true
			}
		}
		if cursorRaw := rawAt(message, 2); !isJSONNull(cursorRaw) {
			cursor, err := rawInt64(cursorRaw, path+"[2]", raw)
			if err != nil {
				return nil, withMethod(err, method)
			}
			if cursor > d.cursor {
				d.cursor = cursor
				metaChanged = true
			}
		}
		if moreRaw := rawAt(message, 3); !isJSONNull(moreRaw) {
			more, err := rawBool(moreRaw, path+"[3]", raw)
			if err != nil {
				return nil, withMethod(err, method)
			}
			if more {
				d.hasMore = true
			}
		}
		if pairRaw := rawAt(message, 4); !isJSONNull(pairRaw) {
			pair, err := rawArray(pairRaw, path+"[4]", raw)
			if err != nil {
				return nil, withMethod(err, method)
			}
			if idRaw := rawAt(pair, 0); !isJSONNull(idRaw) {
				id, err := rawString(idRaw, path+"[4][0]", raw)
				if err != nil {
					return nil, withMethod(err, method)
				}
				if id != "" && id != d.interactionID {
					d.interactionID = id
					metaChanged = true
				}
			}
			if pairCursorRaw := rawAt(pair, 1); !isJSONNull(pairCursorRaw) {
				pairCursor, err := rawInt64(pairCursorRaw, path+"[4][1]", raw)
				if err != nil {
					return nil, withMethod(err, method)
				}
				if pairCursor > d.cursor {
					d.cursor = pairCursor
					metaChanged = true
				}
			}
		}
		if metaChanged {
			d.notifyMeta()
		}
	}
	stepsRaw := rawAt(message, stepsIndex)
	if isJSONNull(stepsRaw) {
		return nil, nil
	}
	stepsPath := fmt.Sprintf("%s[%d]", path, stepsIndex)
	steps, err := rawArray(stepsRaw, stepsPath, raw)
	if err != nil {
		return nil, withMethod(err, method)
	}
	var events []Event
	for stepIndex, stepRaw := range steps {
		stepPath := fmt.Sprintf("%s[%d]", stepsPath, stepIndex)
		stepEvents, err := d.decodeStep(stepRaw, stepPath, raw)
		if err != nil {
			return nil, err
		}
		events = append(events, stepEvents...)
		if d.stopped {
			break
		}
	}
	return events, nil
}

// decodeStep 按 docs/build.md「任务流」解码单个步骤快照
// 槽位（field N 对应 N-1）：[0]=对话轮、[5]=失败原因、[9]=工具动作、[11]=步骤序号、[12]=状态(1..4)、[15]=用量
// 状态：1 完成、2 进行中、3 出错后继续、4 失败；agency 首个用户步骤记下 number-1 作取消步骤号
func (d *AssistantStreamDecoder) decodeStep(raw json.RawMessage, path string, evidence json.RawMessage) ([]Event, error) {
	method := d.streamMethod()
	d.answered = false
	step, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, method)
	}
	var number int64
	hasNumber := false
	if numberRaw := rawAt(step, 11); !isJSONNull(numberRaw) {
		number, err = rawInt64(numberRaw, path+"[11]", evidence)
		if err != nil {
			return nil, withMethod(err, method)
		}
		hasNumber = true
	} else if d.Legacy {
		return nil, withMethod(&ProtocolEvidenceError{Method: method, Path: path + "[11]", Detail: "缺少步骤序号", Raw: cloneRaw(evidence)}, method)
	}
	status, err := rawInt64(rawAt(step, 12), path+"[12]", evidence)
	if err != nil {
		return nil, withMethod(err, method)
	}
	if failure := rawAt(step, 5); !isJSONNull(failure) {
		failed, hasDetail, err := decodeAssistantFailure(method, failure, path+"[5]", evidence)
		if err != nil {
			return nil, err
		}
		if status == 3 {
			return nil, nil
		}
		d.failed = true
		if d.called {
			d.stopped = true
			return nil, nil
		}
		if hasDetail || d.Legacy {
			d.pendingErr = nil
			return nil, failed
		}
		d.pendingErr = failed
		return nil, nil
	}
	// StreamRunAgentTask 在本轮正常结束时以序号为 null、状态为 1 的空步骤携带最终游标；继续读完流尾 ]] 与 EOF，不提前断流
	if !d.Legacy && !hasNumber && status == 1 && isJSONNull(rawAt(step, 0)) && isJSONNull(rawAt(step, 9)) {
		return nil, nil
	}
	if usageRaw := rawAt(step, 15); !isJSONNull(usageRaw) && status == 1 {
		usage, err := decodeAssistantUsage(method, usageRaw, path+"[15]", evidence)
		if err != nil {
			return nil, err
		}
		d.usage[number] = usage
	}
	var events []Event
	contentsRaw := rawAt(step, 0)
	if !isJSONNull(contentsRaw) {
		contents, err := rawArray(contentsRaw, path+"[0]", evidence)
		if err != nil {
			return nil, withMethod(err, method)
		}
		partOffset := 0
		for contentIndex, contentRaw := range contents {
			contentPath := fmt.Sprintf("%s[0][%d]", path, contentIndex)
			content, err := rawArray(contentRaw, contentPath, evidence)
			if err != nil {
				return nil, withMethod(err, method)
			}
			role, err := rawString(rawAt(content, 1), contentPath+"[1]", evidence)
			if err != nil {
				return nil, withMethod(err, method)
			}
			if role == "user" {
				if !d.Legacy && d.cancelStep == nil && hasNumber && number > 0 {
					stepIndex := number - 1
					d.cancelStep = &stepIndex
					d.notifyMeta()
				}
				continue
			}
			if role != "model" {
				continue
			}
			parts, err := rawArray(rawAt(content, 0), contentPath+"[0]", evidence)
			if err != nil {
				return nil, withMethod(err, method)
			}
			for partIndex, partRaw := range parts {
				partEvents, err := d.decodePart(number, partOffset+partIndex, partRaw, fmt.Sprintf("%s[0][%d]", contentPath, partIndex), evidence)
				if err != nil {
					return nil, err
				}
				events = append(events, partEvents...)
			}
			partOffset += len(parts)
			if status == 1 {
				d.finished = true
				if d.Legacy && d.wroteText && !d.called && !d.malformed && !d.invalidTool && isJSONNull(rawAt(step, 9)) {
					d.answered = true
				}
			}
		}
	}
	invalidAction := false
	missingCallQuestion := false
	if actionRaw := rawAt(step, 9); !isJSONNull(actionRaw) && status == 1 && !d.searched[number] {
		action, err := rawArray(actionRaw, path+"[9]", evidence)
		if err != nil {
			return nil, withMethod(err, method)
		}
		if err := d.decodeSearch(action, path+"[9]", evidence); err != nil {
			return nil, err
		}
		if !d.stopped {
			questionEvents, isQuestion, err := d.decodeQuestion(action, path+"[9]", evidence)
			if err != nil {
				return nil, err
			}
			events = append(events, questionEvents...)
			invalidAction = !isQuestion && isJSONNull(rawAt(action, 18)) && len(questionEvents) == 0
			missingCallQuestion = isQuestion && len(questionEvents) == 0
		}
		d.searched[number] = true
	}
	if invalidAction && len(d.Functions) > 0 && !d.called {
		d.invalidTool = true
		d.stopped = true
	} else if missingCallQuestion && len(d.Functions) > 0 && !d.called && !d.block {
		d.malformed = true
		d.stopped = true
	}
	return events, nil
}

// decodeAssistantFailure 按 docs/build.md「写代码助手错误处理」解码错误步骤 field 6
// field 1 为错误文字，field 2 详情依次为消息/调试/内部详情/通用额度/每用户额度/原因码/键值元数据
// 验证门控映射为 HTTP 403(code 7)，额度错误为 429(code 8)，内容策略拦截为 400(code 3)，其余为 502；第二返回值表示是否含详情
func decodeAssistantFailure(method string, raw json.RawMessage, path string, evidence json.RawMessage) (*RPCError, bool, error) {
	values, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, false, withMethod(err, method)
	}
	message, err := rawString(rawAt(values, 0), path+"[0]", evidence)
	if err != nil {
		return nil, false, withMethod(err, method)
	}
	failure := &RPCError{Method: method, StatusCode: http.StatusBadGateway, Message: "生成步骤失败: " + message}
	denied := camoufoxnative.DenialForMessage(message) != nil
	if denied {
		failure.StatusCode, failure.Code, failure.Message = http.StatusForbidden, 7, message
	} else if assistantQuotaMessage(message) {
		failure.StatusCode, failure.Code = http.StatusTooManyRequests, 8
	} else if assistantContentPolicyMessage(message) {
		failure.StatusCode, failure.Code = http.StatusBadRequest, 3
	}
	detailRaw := rawAt(values, 1)
	if isJSONNull(detailRaw) {
		return failure, false, nil
	}
	detail, err := rawArray(detailRaw, path+"[1]", evidence)
	if err != nil {
		return nil, false, withMethod(err, method)
	}
	for index := range 3 {
		if text := rawAt(detail, index); !isJSONNull(text) {
			value, err := rawString(text, fmt.Sprintf("%s[1][%d]", path, index), evidence)
			if err != nil {
				return nil, false, withMethod(err, method)
			}
			if value != "" && value != message && !denied {
				failure.Message += "；" + value
			}
		}
	}
	for _, index := range []int{3, 4} {
		if flag := rawAt(detail, index); !isJSONNull(flag) {
			quota, err := rawBool(flag, fmt.Sprintf("%s[1][%d]", path, index), evidence)
			if err != nil {
				return nil, false, withMethod(err, method)
			}
			if quota {
				failure.StatusCode, failure.Code = http.StatusTooManyRequests, 8
				if index == 4 {
					failure.PerUserQuota = true
				}
			}
		}
	}
	if reasonRaw := rawAt(detail, 5); !isJSONNull(reasonRaw) {
		reason, err := rawString(reasonRaw, path+"[1][5]", evidence)
		if err != nil {
			return nil, false, withMethod(err, method)
		}
		if reason == "ACCOUNT_VERIFICATION_REQUIRED" {
			failure.StatusCode, failure.Code = http.StatusForbidden, 7
			if camoufoxnative.DenialForMessage(message) != nil {
				failure.Message = message
			} else if message != "" {
				failure.Message = "Your account must be verified before it can continue using the Gemini API. " + message
			} else {
				failure.Message = "Your account must be verified before it can continue using the Gemini API."
			}
		} else if failure.StatusCode == http.StatusBadGateway && assistantContentPolicyReason(reason) {
			failure.StatusCode, failure.Code = http.StatusBadRequest, 3
		}
	}
	if failure.StatusCode == http.StatusBadGateway && assistantContentPolicyMessage(failure.Message) {
		failure.StatusCode, failure.Code = http.StatusBadRequest, 3
	}
	if metaRaw := rawAt(detail, 6); !isJSONNull(metaRaw) {
		if entries, err := rawArray(metaRaw, path+"[1][6]", evidence); err == nil {
			for idx, entryRaw := range entries {
				entry, err := rawArray(entryRaw, fmt.Sprintf("%s[1][6][%d]", path, idx), evidence)
				if err != nil {
					continue
				}
				k, kErr := rawString(rawAt(entry, 0), fmt.Sprintf("%s[1][6][%d][0]", path, idx), evidence)
				v, vErr := rawString(rawAt(entry, 1), fmt.Sprintf("%s[1][6][%d][1]", path, idx), evidence)
				if kErr == nil && vErr == nil && k != "" {
					if failure.Metadata == nil {
						failure.Metadata = map[string]string{}
					}
					failure.Metadata[k] = v
				}
			}
		}
	}
	return failure, true, nil
}

// assistantQuotaMessage 判断写代码助手步骤失败消息是否包含额度超限提示文案
func assistantQuotaMessage(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "quota exceeded") ||
		strings.Contains(lower, "generate_content_tokens_per_model_per_user") ||
		strings.Contains(lower, "https://one.google.com/ai")
}

// assistantContentPolicyMessage 判断写代码助手步骤失败消息是否属于内容策略 / 敏感词拦截
func assistantContentPolicyMessage(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "prompt contains sensitive words") ||
		strings.Contains(lower, "the prompt could not be submitted") ||
		strings.Contains(lower, "the model output could not be generated") ||
		strings.Contains(lower, "prohibited_content") ||
		strings.Contains(lower, "prohibited content") ||
		strings.Contains(lower, "blocked by safety") ||
		strings.Contains(lower, "safety filters") ||
		strings.Contains(lower, "violates our content policy")
}

// assistantContentPolicyReason 判断写代码助手步骤失败原因码是否属于内容策略拦截
func assistantContentPolicyReason(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "PROHIBITED_CONTENT", "SAFETY", "BLOCKLIST", "IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "RECITATION", "SPII":
		return true
	default:
		return false
	}
}

// decodePart 返回模型 part 文本相对上一次快照新增的部分
func (d *AssistantStreamDecoder) decodePart(step int64, index int, raw json.RawMessage, path string, evidence json.RawMessage) ([]Event, error) {
	method := d.streamMethod()
	part, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, method)
	}
	textRaw := rawAt(part, 1)
	if isJSONNull(textRaw) {
		return nil, nil
	}
	text, err := rawString(textRaw, path+"[1]", evidence)
	if err != nil {
		return nil, withMethod(err, method)
	}
	thought := false
	if thoughtRaw := rawAt(part, 12); !isJSONNull(thoughtRaw) {
		thought, err = rawBool(thoughtRaw, path+"[12]", evidence)
		if err != nil {
			return nil, withMethod(err, method)
		}
	}
	emitted := d.emitted[step]
	for len(emitted) <= index {
		emitted = append(emitted, "")
	}
	previous := emitted[index]
	if !strings.HasPrefix(text, previous) {
		return nil, &ProtocolEvidenceError{Method: method, Path: path + "[1]", Detail: "步骤正文不是上一次快照的延续", Raw: cloneRaw(raw)}
	}
	emitted[index] = text
	d.emitted[step] = emitted
	delta := text[len(previous):]
	if delta == "" {
		return nil, nil
	}
	if thought {
		return []Event{{Kind: EventReasoning, Text: delta, Thought: true}}, nil
	}
	if d.wroteText && previous == "" && step != d.lastStep {
		delta = "\n\n" + delta
	}
	d.wroteText = true
	d.lastStep = step
	return d.text(delta), nil
}

// noteLine 按已消耗正文更新行首缩进列数：换行清零，行首空格累加，遇到非空格或超过 3 列记为 4
func (d *AssistantStreamDecoder) noteLine(s string) {
	if nl := strings.LastIndexByte(s, '\n'); nl >= 0 {
		d.lineCols = 0
		s = s[nl+1:]
	}
	for i := 0; i < len(s) && d.lineCols <= 3; i++ {
		if s[i] == ' ' {
			d.lineCols++
		} else {
			d.lineCols = 4
		}
	}
}

// closingFenceLine 判断不含末尾换行符的一行是否为至少 minTicks 个反引号且不带 info string 的合法闭合围栏
func closingFenceLine(line string, minTicks int) bool {
	spaces := 0
	for spaces < len(line) && spaces < 3 && line[spaces] == ' ' {
		spaces++
	}
	rest := line[spaces:]
	ticks := 0
	for ticks < len(rest) && rest[ticks] == '`' {
		ticks++
	}
	return ticks >= minTicks && strings.TrimSpace(rest[ticks:]) == ""
}

// text 处理正文增量；声明函数时扣下调用候选代码块并在闭合后解码，紧随其后仅隔空白的续写调用块一并解码
// 调用之后出现其他非空白正文或模型自写 function_results 时丢弃并立即截断
func (d *AssistantStreamDecoder) text(delta string) []Event {
	if len(d.Functions) == 0 {
		return []Event{{Kind: EventText, Text: delta}}
	}
	if d.stopped {
		return nil
	}
	if d.called {
		return d.postCallText(delta)
	}
	d.held += delta
	var events []Event
	emit := func(text string) {
		if text != "" {
			events = append(events, Event{Kind: EventText, Text: text})
		}
	}
	consume := func(n int) {
		text := d.held[:n]
		d.held = d.held[n:]
		emit(text)
		d.noteLine(text)
	}
	for !d.called {
		switch {
		case d.other:
			if d.lineCols > 3 {
				nl := strings.IndexByte(d.held, '\n')
				if nl < 0 {
					consume(len(d.held))
					return events
				}
				consume(nl + 1)
				continue
			}
			nl := strings.IndexByte(d.held, '\n')
			if nl < 0 {
				trimmed := strings.TrimLeft(d.held, " ")
				if len(d.held)-len(trimmed) > 3 || strings.Trim(trimmed, "` \t\r") != "" {
					consume(len(d.held))
				}
				return events
			}
			line := d.held[:nl]
			if closingFenceLine(line, d.otherFence) {
				consume(nl + 1)
				d.other = false
				d.otherFence = 0
				continue
			}
			consume(nl + 1)
		case d.block:
			opening := strings.IndexByte(d.held, '\n')
			end := strings.Index(d.held[opening:], "\n"+assistantFence)
			if end < 0 {
				return events
			}
			end += opening + 1 + len(assistantFence)
			block := d.held[:end]
			d.held = d.held[end:]
			d.block = false
			d.noteLine(block)
			events = append(events, d.callBlock(block)...)
		default:
			start := strings.Index(d.held, assistantFence)
			if start < 0 {
				keep := len(d.held) - len(strings.TrimRight(d.held, "`"))
				prefix := d.held[:len(d.held)-keep]
				if d.malformed && strings.TrimSpace(prefix) == "" {
					return events
				}
				emit(prefix)
				d.noteLine(prefix)
				d.held = d.held[len(d.held)-keep:]
				return events
			}
			prefix := d.held[:start]
			if !d.malformed || strings.TrimSpace(prefix) != "" {
				emit(prefix)
			}
			d.noteLine(prefix)
			d.held = d.held[start:]
			newline := strings.IndexByte(d.held, '\n')
			if newline < 0 {
				return events
			}
			ticks := 0
			for ticks < newline && d.held[ticks] == '`' {
				ticks++
			}
			info := strings.TrimSpace(d.held[ticks:newline])
			if ticks == len(assistantFence) && assistantCallFences[info] {
				d.block = true
				continue
			}
			if d.lineCols <= 3 && !strings.ContainsRune(d.held[ticks:newline], '`') {
				consume(newline + 1)
				d.other = true
				d.otherFence = ticks
				continue
			}
			consume(ticks)
		}
	}
	return append(events, d.postCallText("")...)
}

// isAssistantCallFencePrefix 判断 info 是否为除 function_results 之外的调用代码块语言标记前缀
func isAssistantCallFencePrefix(info string) bool {
	if info == "" {
		return true
	}
	for fence := range assistantCallFences {
		if fence != "function_results" && strings.HasPrefix(fence, info) {
			return true
		}
	}
	return false
}

// postCallText 在已经解码出函数调用后继续处理增量：允许紧随其后的连续调用代码块，遇到其他非空白正文或 function_results 时立即停止读取
func (d *AssistantStreamDecoder) postCallText(delta string) []Event {
	d.held += delta
	var events []Event
	for !d.stopped {
		if d.block {
			opening := strings.IndexByte(d.held, '\n')
			end := strings.Index(d.held[opening:], "\n"+assistantFence)
			if end < 0 {
				return events
			}
			end += opening + 1 + len(assistantFence)
			block := d.held[:end]
			d.held = d.held[end:]
			d.block = false
			info := strings.TrimSpace(block[len(assistantFence):opening])
			body := block[opening+1 : len(block)-len(assistantFence)]
			if calls, ok := assistantCalls(body, info == "function_calls", d.Functions); ok {
				events = append(events, calls...)
				continue
			}
			d.stopped = true
			d.held = ""
			return events
		}
		d.held = strings.TrimLeft(d.held, " \t\r\n")
		if d.held == "" {
			return events
		}
		if len(d.held) < len(assistantFence) {
			if strings.HasPrefix(assistantFence, d.held) {
				return events
			}
			d.stopped = true
			d.held = ""
			return events
		}
		if !strings.HasPrefix(d.held, assistantFence) {
			d.stopped = true
			d.held = ""
			return events
		}
		newline := strings.IndexByte(d.held, '\n')
		if newline < 0 {
			if !isAssistantCallFencePrefix(strings.TrimSpace(d.held[len(assistantFence):])) {
				d.stopped = true
				d.held = ""
			}
			return events
		}
		info := strings.TrimSpace(d.held[len(assistantFence):newline])
		if info == "function_results" || !assistantCallFences[info] {
			d.stopped = true
			d.held = ""
			return events
		}
		d.block = true
	}
	return events
}

// callBlock 解码单个调用候选代码块：合法调用转为函数调用，function_results 丢弃，
// 无法解码的 function_calls 记为 malformed_function_call，其余按正文输出
func (d *AssistantStreamDecoder) callBlock(block string) []Event {
	opening := strings.IndexByte(block, '\n')
	info := strings.TrimSpace(block[len(assistantFence):opening])
	body := block[opening+1 : len(block)-len(assistantFence)]
	if info == "function_results" {
		return nil
	}
	if calls, ok := assistantCalls(body, info == "function_calls", d.Functions); ok {
		d.called = true
		return calls
	}
	if info == "function_calls" {
		d.malformed = true
		return nil
	}
	return []Event{{Kind: EventText, Text: block}}
}

// assistantCalls 把代码块中首个 JSON 值解码为函数调用（先原样解析，失败后经 repairJSONStrings 修复再试）
// 接受调用数组或单个对象；anyName 为 false 时函数须已声明，非合法调用返回 false
func assistantCalls(body string, anyName bool, functions []string) ([]Event, bool) {
	var value json.RawMessage
	if json.NewDecoder(strings.NewReader(body)).Decode(&value) != nil && json.NewDecoder(strings.NewReader(repairJSONStrings(body))).Decode(&value) != nil {
		return nil, false
	}
	var calls []assistantCall
	if json.Unmarshal(value, &calls) != nil {
		var call assistantCall
		if json.Unmarshal(value, &call) != nil {
			return nil, false
		}
		calls = []assistantCall{call}
	}
	if len(calls) == 0 {
		return nil, false
	}
	events := make([]Event, 0, len(calls))
	for _, call := range calls {
		if call.Name == "" || !anyName && !slices.Contains(functions, call.Name) {
			return nil, false
		}
		arguments, ok := normalizeAssistantArguments(call.Arguments)
		if !ok {
			return nil, false
		}
		events = append(events, Event{Kind: EventToolCall, FunctionCall: &FunctionCall{ID: newUUIDv4(), Name: call.Name, Arguments: arguments}})
	}
	return events, true
}

// normalizeAssistantArguments 把函数调用参数规范为 JSON 对象：null 或空串转为 {}，JSON 字符串形式的对象解包，非对象返回 false
func normalizeAssistantArguments(raw json.RawMessage) (json.RawMessage, bool) {
	if isJSONNull(raw) {
		return json.RawMessage(`{}`), true
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{}`), true
	}
	if trimmed[0] == '{' && json.Valid(trimmed) {
		return raw, true
	}
	if trimmed[0] == '"' {
		var text string
		if json.Unmarshal(trimmed, &text) != nil {
			return nil, false
		}
		inner := strings.TrimSpace(text)
		if inner == "" {
			return json.RawMessage(`{}`), true
		}
		if strings.HasPrefix(inner, "{") {
			if json.Valid([]byte(inner)) {
				return json.RawMessage(inner), true
			}
			if repaired := repairJSONStrings(inner); json.Valid([]byte(repaired)) {
				return json.RawMessage(repaired), true
			}
		}
	}
	return nil, false
}

// repairJSONStrings 修复模型写出 JSON 字符串中的非法转义与原始控制字符，并移除 } 或 ] 前的尾随逗号
// 非法转义（如 \x27、非 4 位十六进制的 \u 路径）改为字面反斜杠，控制字符转为 \u00xx
func repairJSONStrings(body string) string {
	var repaired strings.Builder
	quoted := false
	for index := 0; index < len(body); index++ {
		char := body[index]
		switch {
		case quoted && char == '\\' && validJSONEscape(body[index+1:]):
			repaired.WriteString(body[index : index+2])
			index++
		case quoted && char == '\\':
			repaired.WriteString(`\\`)
		case quoted && char < 0x20:
			fmt.Fprintf(&repaired, `\u%04x`, char)
		case !quoted && char == ',' && nextNonSpaceCloses(body[index+1:]):
			continue
		default:
			if char == '"' {
				quoted = !quoted
			}
			repaired.WriteByte(char)
		}
	}
	return repaired.String()
}

// nextNonSpaceCloses 表示 rest 在跳过空白后紧跟 } 或 ]
func nextNonSpaceCloses(rest string) bool {
	for index := 0; index < len(rest); index++ {
		switch rest[index] {
		case ' ', '\t', '\n', '\r':
			continue
		case '}', ']':
			return true
		default:
			return false
		}
	}
	return false
}

// validJSONEscape 表示反斜杠之后的 rest 以 JSON 合法转义开头，\u 之后须为 4 位十六进制
func validJSONEscape(rest string) bool {
	if strings.HasPrefix(rest, "u") {
		return len(rest) >= 5 && strings.Trim(rest[1:5], "0123456789abcdefABCDEF") == ""
	}
	return rest != "" && strings.IndexByte(`"\/bfnrt`, rest[0]) >= 0
}

// decodeQuestion 解码 ask_question 工具动作 field 22 [标题, null, 说明, [[参数名, 值]...]]
// 尚未输出函数调用时把问题与选项输出为正文；用于交回函数调用的固定提问不输出
func (d *AssistantStreamDecoder) decodeQuestion(action []json.RawMessage, path string, evidence json.RawMessage) ([]Event, bool, error) {
	toolRaw := rawAt(action, 21)
	if isJSONNull(toolRaw) || d.called {
		return nil, false, nil
	}
	tool, err := rawArray(toolRaw, path+"[21]", evidence)
	if err != nil {
		return nil, false, withMethod(err, d.streamMethod())
	}
	pairs, err := rawArray(rawAt(tool, 3), path+"[21][3]", evidence)
	if err != nil {
		return nil, false, withMethod(err, d.streamMethod())
	}
	arguments := map[string]string{}
	for index, pairRaw := range pairs {
		pairPath := fmt.Sprintf("%s[21][3][%d]", path, index)
		pair, err := rawArray(pairRaw, pairPath, evidence)
		if err != nil {
			return nil, false, withMethod(err, d.streamMethod())
		}
		name, err := rawString(rawAt(pair, 0), pairPath+"[0]", evidence)
		if err != nil {
			return nil, false, withMethod(err, d.streamMethod())
		}
		if arguments[name], err = rawString(rawAt(pair, 1), pairPath+"[1]", evidence); err != nil {
			return nil, false, withMethod(err, d.streamMethod())
		}
	}
	if arguments["tag"] != assistantQuestionTool {
		return nil, false, nil
	}
	var questions []struct {
		Question string   `json:"question"`
		Options  []string `json:"options"`
	}
	if err := json.Unmarshal([]byte(arguments["questions"]), &questions); err != nil {
		return nil, true, &ProtocolEvidenceError{Method: d.streamMethod(), Path: path + "[21][3]", Detail: "ask_question 的 questions 不是问题列表: " + err.Error(), Raw: cloneRaw(evidence)}
	}
	var text strings.Builder
	for _, question := range questions {
		if question.Question == assistantCallQuestion {
			continue
		}
		if d.wroteText || text.Len() > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(question.Question)
		for _, option := range question.Options {
			text.WriteString("\n- " + option)
		}
	}
	if text.Len() == 0 {
		return nil, true, nil
	}
	d.wroteText = true
	return []Event{{Kind: EventText, Text: text.String()}}, true, nil
}

// decodeSearch 把完成的 search_web 工具动作（field 19：查询、域名、摘要、[标题, 链接] 列表）并入搜索来源，查询与摘要记入 searches
func (d *AssistantStreamDecoder) decodeSearch(action []json.RawMessage, path string, evidence json.RawMessage) error {
	searchRaw := rawAt(action, 18)
	if isJSONNull(searchRaw) {
		return nil
	}
	search, err := rawArray(searchRaw, path+"[18]", evidence)
	if err != nil {
		return withMethod(err, d.streamMethod())
	}
	query, err := rawString(rawAt(search, 0), path+"[18][0]", evidence)
	if err != nil {
		return withMethod(err, d.streamMethod())
	}
	if d.grounding == nil {
		d.grounding = &GroundingMetadata{}
	}
	d.grounding.WebSearchQueries = append(d.grounding.WebSearchQueries, query)
	if summaryRaw := rawAt(search, 2); !isJSONNull(summaryRaw) {
		summary, err := rawString(summaryRaw, path+"[18][2]", evidence)
		if err != nil {
			return withMethod(err, d.streamMethod())
		}
		d.searches = append(d.searches, fmt.Sprintf(assistantSearchTranscript, query, summary))
	}
	if resultsRaw := rawAt(search, 3); !isJSONNull(resultsRaw) {
		results, err := rawArray(resultsRaw, path+"[18][3]", evidence)
		if err != nil {
			return withMethod(err, d.streamMethod())
		}
		for index, resultRaw := range results {
			resultPath := fmt.Sprintf("%s[18][3][%d]", path, index)
			result, err := rawArray(resultRaw, resultPath, evidence)
			if err != nil {
				return withMethod(err, d.streamMethod())
			}
			title, err := rawString(rawAt(result, 0), resultPath+"[0]", evidence)
			if err != nil {
				return withMethod(err, d.streamMethod())
			}
			uri, err := rawString(rawAt(result, 1), resultPath+"[1]", evidence)
			if err != nil {
				return withMethod(err, d.streamMethod())
			}
			d.grounding.Chunks = append(d.grounding.Chunks, GroundingChunk{Source: "web", URI: uri, Title: title})
		}
	}
	return nil
}

// recorded 返回记录的搜索来源与各步骤用量之和
func (d *AssistantStreamDecoder) recorded() []Event {
	var events []Event
	if d.grounding != nil {
		events = append(events, Event{Kind: EventGrounding, Grounding: d.grounding})
	}
	if len(d.usage) > 0 {
		var total Usage
		for _, usage := range d.usage {
			total.InputTokens += usage.InputTokens
			total.CachedTokens += usage.CachedTokens
			total.OutputTokens += usage.OutputTokens
			total.TotalTokens += usage.TotalTokens
		}
		events = append(events, Event{Kind: EventUsage, Usage: &total})
	}
	return events
}

// End 在本轮回复结束、函数调用之后模型继续输出正文或流结束时返回扣下的正文或函数调用、搜索来源、各步骤用量之和与完成事件
func (d *AssistantStreamDecoder) End() ([]Event, error) {
	if d.pendingErr != nil {
		return nil, d.pendingErr
	}
	if !d.finished && !d.stopped && !d.called && !d.wroteText {
		return nil, &ProtocolEvidenceError{Method: d.streamMethod(), Path: "$", Detail: "流结束前没有完成的模型回复"}
	}
	var events []Event
	switch {
	case d.block && d.called:
		opening := strings.IndexByte(d.held, '\n')
		info := strings.TrimSpace(d.held[len(assistantFence):opening])
		if calls, ok := assistantCalls(d.held[opening+1:], info == "function_calls", d.Functions); ok {
			events = calls
		} else {
			d.stopped = true
		}
	case d.block:
		events = d.callBlock(d.held + "\n" + assistantFence)
	case !d.called && d.held != "" && (!(d.malformed || d.invalidTool) || strings.TrimSpace(d.held) != ""):
		events = []Event{{Kind: EventText, Text: d.held}}
	}
	events = append(events, d.recorded()...)
	// 1 为 stop，10 为 malformed_function_call
	finish := decodeFinishReason(1)
	if !d.called && (d.malformed || d.invalidTool) {
		finish = decodeFinishReason(10)
	}
	return append(events, Event{Kind: EventFinish, FinishReason: finish}), nil
}

// decodeAssistantUsage 解码步骤用量 [未命中缓存的输入, 输出, 缓存命中]
func decodeAssistantUsage(method string, raw json.RawMessage, path string, evidence json.RawMessage) (Usage, error) {
	values, err := rawArray(raw, path, evidence)
	if err != nil {
		return Usage{}, withMethod(err, method)
	}
	numbers := make([]int64, 3)
	for index := range numbers {
		if value := rawAt(values, index); !isJSONNull(value) {
			numbers[index], err = rawInt64(value, fmt.Sprintf("%s[%d]", path, index), evidence)
			if err != nil {
				return Usage{}, withMethod(err, method)
			}
		}
	}
	input := numbers[0] + numbers[2]
	return Usage{InputTokens: input, CachedTokens: numbers[2], OutputTokens: numbers[1], TotalTokens: input + numbers[1]}, nil
}
