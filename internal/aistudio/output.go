package aistudio

import (
	"cmp"
	"encoding/json"
	"strings"
	"unsafe"
)

// Output 按上游顺序累积一次生成的内容 Part，同一 Part 的流式正文与 PCM 音频分块合并
type Output struct {
	Parts []Part
	// tail 是最后一个 Part.Text 经 unsafe.String 共享的底层字节缓冲，连续文本块原地追加
	tail []byte
}

// Add 并入一个内容事件
func (output *Output) Add(event Event) {
	if !event.HasContent() {
		return
	}
	part := clonePart(event.Part)
	if count := len(output.Parts); count > 0 {
		last := &output.Parts[count-1]
		switch {
		case continuesText(*last, part):
			if len(output.tail) != len(last.Text) || len(last.Text) > 0 && unsafe.StringData(last.Text) != &output.tail[0] {
				output.tail = append(output.tail[:0:0], last.Text...)
			}
			output.tail = append(output.tail, part.Text...)
			last.Text = unsafe.String(&output.tail[0], len(output.tail))
			return
		case MergePCM(last, part):
			return
		}
	}
	output.Parts = append(output.Parts, part)
	output.tail = nil
}

// locateSegments 按片段文字找出每个支撑片段所属的正文 Part，写入 TextOffset；上游不标出片段属于哪个 Part
func (output *Output) locateSegments(grounding *GroundingMetadata) {
	for index := range grounding.Supports {
		segment, offset := &grounding.Supports[index].Segment, 0
		for _, part := range output.Parts {
			if part.Text == "" || part.Thought {
				continue
			}
			if segment.EndIndex <= len(part.Text) && segment.StartIndex <= segment.EndIndex && part.Text[segment.StartIndex:segment.EndIndex] == segment.Text {
				segment.TextOffset = offset
				break
			}
			offset += len(part.Text)
		}
	}
}

// enumEmitter 把 text/x.enum 请求按 JSON 字符串生成的正文还原为枚举值，正文在下一个非正文事件之前一次发出
func enumEmitter(emit func(Event) error) func(Event) error {
	var text *Event
	return func(event Event) error {
		if event.Kind == EventText {
			if text == nil {
				text = &event
				return nil
			}
			text.Text += event.Text
			text.ThoughtSignature = cmp.Or(event.ThoughtSignature, text.ThoughtSignature)
			return nil
		}
		if text != nil {
			value := *text
			text = nil
			// 正文不是 JSON 字符串时原样输出
			_ = json.Unmarshal([]byte(value.Text), &value.Text)
			if err := emit(value); err != nil {
				return err
			}
		}
		return emit(event)
	}
}

// Visible 返回非思考 Part
func (output Output) Visible() []Part {
	parts := make([]Part, 0, len(output.Parts))
	for _, part := range output.Parts {
		if !part.Thought {
			parts = append(parts, part)
		}
	}
	return parts
}

// Reasoning 返回思考 Part
func (output Output) Reasoning() []Part {
	parts := make([]Part, 0)
	for _, part := range output.Parts {
		if part.Thought {
			parts = append(parts, part)
		}
	}
	return parts
}

// History 返回续接历史中的模型轮次：思考 Part 只保留签名
func (output Output) History() Content {
	content := Content{Role: RoleAssistant}
	for _, part := range output.Parts {
		if part.Thought {
			if part.ThoughtSignature != "" {
				content.Parts = append(content.Parts, Part{ThoughtSignature: part.ThoughtSignature})
			}
			continue
		}
		content.Parts = append(content.Parts, part)
	}
	return content
}

// mediaEvent 返回媒体 Part 的事件：思考过程中的草图属于思考内容
func mediaEvent(part Part) Event {
	if part.Thought {
		return Event{Kind: EventReasoning, Part: part}
	}
	return Event{Kind: EventMedia, Part: part}
}

// HasContent 表示事件携带内容或独立签名
func (event Event) HasContent() bool {
	return event.Kind.content() && !event.Part.empty()
}

// SignatureOnly 表示 Part 只携带思考签名
func (part Part) SignatureOnly() bool {
	return part.ThoughtSignature != "" && !part.payload()
}

func (kind EventKind) content() bool {
	switch kind {
	case EventText, EventReasoning, EventToolCall, EventServerToolCall, EventServerToolResponse,
		EventExecutableCode, EventCodeExecutionResult, EventMedia, EventThoughtSignature:
		return true
	}
	return false
}

func (part Part) empty() bool {
	return part.ThoughtSignature == "" && !part.payload()
}

func (part Part) payload() bool {
	return part.Text != "" || part.InlineData != nil || part.ExternalMedia != nil || part.File != nil || part.Upload != nil ||
		part.FunctionCall != nil || part.FunctionResult != nil || part.ExecutableCode != nil || part.CodeExecutionResult != nil ||
		part.ToolCall != nil || part.ToolResponse != nil || part.Transcript != nil
}

// textOnly 表示 Part 除文本外无其他内容载荷（允许附带 Thought 与 ThoughtSignature）
func (part Part) textOnly() bool {
	text := part.Text
	part.Text, part.Thought, part.ThoughtSignature = "", false, ""
	return text != "" && !part.payload()
}

func continuesText(last Part, next Part) bool {
	return last.textOnly() && next.textOnly() && last.Thought == next.Thought && last.ThoughtSignature == next.ThoughtSignature
}

// MergePCM 将思考标记、签名与格式都相同的 PCM 数据追加到 last，返回是否合并
func MergePCM(last *Part, next Part) bool {
	if last.InlineData == nil || next.InlineData == nil || last.Thought != next.Thought || last.ThoughtSignature != next.ThoughtSignature ||
		last.InlineData.MIME != next.InlineData.MIME || !strings.HasPrefix(strings.ToLower(next.InlineData.MIME), "audio/l16") {
		return false
	}
	last.InlineData.Data = append(last.InlineData.Bytes(), next.InlineData.Bytes()...)
	return true
}

func clonePart(part Part) Part {
	if part.InlineData != nil {
		blob := *part.InlineData
		// 限制切片容量避免 MergePCM 的 append 覆盖上游原始数据，大媒体无需立即整块拷贝
		if len(blob.Data) > 0 {
			blob.Data = blob.Data[:len(blob.Data):len(blob.Data)]
		}
		part.InlineData = &blob
	}
	if part.FunctionCall != nil {
		call := *part.FunctionCall
		call.Arguments = append(json.RawMessage(nil), call.Arguments...)
		part.FunctionCall = &call
	}
	part.ToolCall, part.ToolResponse = cloneServerToolStep(part.ToolCall), cloneServerToolStep(part.ToolResponse)
	return part
}

func cloneServerToolStep(step *ServerToolStep) *ServerToolStep {
	if step == nil {
		return nil
	}
	cloned := *step
	cloned.Data = append(json.RawMessage(nil), step.Data...)
	return &cloned
}
