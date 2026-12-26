package aistudio

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// interactionDelta 返回步骤 step 的一个 content delta 事件，field 为 content 字段的 0 起始下标
func interactionDelta(step, field int, value any) []any {
	content := make([]any, field+1)
	content[field] = value
	return []any{nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{step, content}}
}

// interactionStepStart 返回步骤 step 的开始事件，field 为步骤类型字段的 0 起始下标
func interactionStepStart(step, field int, value any) []any {
	start := make([]any, field+1)
	start[field] = value
	return []any{nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{step, start}}
}

// decodeInteractionEvents 解码由 frames 组成并正常完成的 Interaction 流，wrap 包装事件输出
func decodeInteractionEvents(t *testing.T, wrap func(func(Event) error) func(Event) error, frames ...[]any) []Event {
	t.Helper()
	final := make([]any, 20)
	final[19] = []any{[]any{"v1_test", 3}}
	list := make([]any, 0, len(frames)+1)
	for _, frame := range frames {
		list = append(list, frame)
	}
	raw, err := json.Marshal([]any{append(list, final)})
	if err != nil {
		t.Fatal(err)
	}
	var events []Event
	emit := func(event Event) error {
		events = append(events, event)
		return nil
	}
	if wrap != nil {
		emit = wrap(emit)
	}
	if err := DecodeInteractionStream("CreateInteractionStream", strings.NewReader(string(raw)), emit); err != nil {
		t.Fatal(err)
	}
	return events
}

// TestInteractionTranscriptSegments 核对 Interaction 转写的正文与逐词注解合成的分段与 GenerateContent 相同：说话人改变或时间断开处分段，注解位置按 UTF-8 字节计
func TestInteractionTranscriptSegments(t *testing.T) {
	at := func(seconds string, nanos int) []any { return []any{seconds, nanos} }
	word := func(start, end int, text string, from, to []any, speaker string) []any {
		return []any{start, end, nil, nil, nil, nil, []any{text, from, to, speaker}}
	}
	events := decodeInteractionEvents(t, transcriptEmitter,
		interactionDelta(0, 0, []any{"你好 世界 再见 Bye"}),
		interactionDelta(0, 9, []any{[]any{
			word(0, 6, "你好", at("0", 100000000), at("1", 0), "spk:0"),
			word(7, 13, "世界", at("1", 0), at("2", 0), "spk:0"),
			word(14, 20, "再见", at("3", 0), at("4", 0), "spk:0"),
			word(21, 24, "Bye", at("4", 0), at("5", 0), "spk:1"),
		}}),
	)
	type segment struct{ text, speaker, words string }
	var got []segment
	for _, event := range events {
		if event.Transcript == nil {
			continue
		}
		words := make([]string, 0, len(event.Transcript.Words))
		for _, item := range event.Transcript.Words {
			words = append(words, item.Word)
		}
		if event.Text != event.Transcript.Text {
			t.Errorf("text=%q transcript=%q", event.Text, event.Transcript.Text)
		}
		got = append(got, segment{event.Text, event.Transcript.Speaker, strings.Join(words, "|")})
	}
	want := []segment{{"你好 世界", "spk:0", "你好|世界"}, {"再见", "spk:0", "再见"}, {"Bye", "spk:1", "Bye"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got=%+v want=%+v", got, want)
	}

	// 没有注解的正文保持为一个文字事件
	plain := decodeInteractionEvents(t, transcriptEmitter, interactionDelta(0, 0, []any{"plain text"}))
	if len(plain) != 2 || plain[0].Text != "plain text" || plain[0].Transcript != nil {
		t.Fatalf("plain=%+v", plain)
	}
}

// TestInteractionTranscriptionSettings 核对转写设置写入 Interaction 生成配置 field 23 的位置
func TestInteractionTranscriptionSettings(t *testing.T) {
	for want, config := range map[string]TranscriptionConfig{
		`[null,null,["en-US"],null,["SpiderMonkey"],null,null,null,[[["word"],"speaker"]]]`: {WordTimestamps: true, SpeakerLabels: true, LanguageCodes: []string{"en-US"}, CustomVocabulary: []string{"SpiderMonkey"}},
		`[null,null,null,"Leave at nine.",null,2]`:                                          {SmartTranscription: true, SourceText: "Leave at nine."},
	} {
		got, err := encodeInteractionTranscription(&config)
		if err != nil {
			t.Fatal(err)
		}
		if encoded := wireJSON(t, got); encoded != want {
			t.Errorf("got=%s want=%s", encoded, want)
		}
	}
}

// TestInteractionGroundingMerged 核对 Interaction 的检索词、网页与地点引用合成一份来源信息，片段位置相对所属文字，换算到全部正文时加上之前步骤的文字长度
func TestInteractionGroundingMerged(t *testing.T) {
	events := decodeInteractionEvents(t, groundingEmitter,
		interactionDelta(0, 0, []any{"正在查询。"}),
		interactionStepStart(1, 3, []any{"call_1", nil, nil, nil, nil, nil, []any{nil, 1}}),
		interactionDelta(1, 11, []any{nil, nil, nil, []any{[]any{[]any{"capital"}}}}),
		[]any{nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{1}},
		interactionDelta(2, 0, []any{"Canberra is the capital."}),
		interactionDelta(2, 9, []any{[]any{
			[]any{0, 23, nil, []any{"https://a.example", "a.example"}},
			[]any{0, 23, nil, []any{"https://b.example", "b.example"}},
			[]any{0, 8, nil, nil, nil, []any{"place-1", "Canberra", "https://maps.example"}},
		}}),
	)
	var grounding []*GroundingMetadata
	for _, event := range events {
		if event.Grounding != nil {
			grounding = append(grounding, event.Grounding)
		}
		if event.Kind == EventCitation {
			t.Fatalf("citation=%+v", event.Citation)
		}
	}
	offset := len("正在查询。")
	want := &GroundingMetadata{
		WebSearchQueries: []string{"capital"},
		Chunks: []GroundingChunk{
			{Source: "web", URI: "https://a.example", Title: "a.example"},
			{Source: "web", URI: "https://b.example", Title: "b.example"},
			{Source: "maps", URI: "https://maps.example", Title: "Canberra", PlaceID: "place-1"},
		},
		Supports: []GroundingSupport{
			{Segment: GroundingSegment{EndIndex: 23, Text: "Canberra is the capital", TextOffset: offset}, ChunkIndices: []int{0, 1}},
			{Segment: GroundingSegment{EndIndex: 8, Text: "Canberra", TextOffset: offset}, ChunkIndices: []int{2}},
		},
	}
	if len(grounding) != 1 || !reflect.DeepEqual(grounding[0], want) {
		got, _ := json.Marshal(grounding)
		t.Fatalf("grounding=%s", got)
	}
}

// TestGroundingSegmentsFollowTextPart 核对 GenerateContent 的支撑片段按文字归到所属 Part，工具步骤之后的片段加上之前正文的长度
func TestGroundingSegmentsFollowTextPart(t *testing.T) {
	output := Output{Parts: []Part{
		{Text: "First."}, {ExecutableCode: &ExecutableCode{Code: "1"}}, {Text: "Second answer."},
	}}
	grounding := &GroundingMetadata{Supports: []GroundingSupport{
		{Segment: GroundingSegment{EndIndex: 6, Text: "First."}},
		{Segment: GroundingSegment{EndIndex: 13, Text: "Second answer"}},
	}}
	output.locateSegments(grounding)
	if got := []int{grounding.Supports[0].Segment.TextOffset, grounding.Supports[1].Segment.TextOffset}; !reflect.DeepEqual(got, []int{0, 6}) {
		t.Fatalf("offsets=%v", got)
	}
}

// TestEnumEmitter 核对 text/x.enum 的正文去掉 JSON 引号后一次输出，思考内容不受影响
func TestEnumEmitter(t *testing.T) {
	var got []Event
	emit := enumEmitter(func(event Event) error {
		got = append(got, event)
		return nil
	})
	for _, event := range []Event{
		{Kind: EventReasoning, Part: Part{Text: "\"think\"", Thought: true}},
		{Kind: EventText, Part: Part{Text: "\"fru"}},
		{Kind: EventText, Part: Part{Text: "it\"", ThoughtSignature: "sig"}},
		{Kind: EventFinish, FinishReason: "stop"},
	} {
		if err := emit(event); err != nil {
			t.Fatal(err)
		}
	}
	want := []Event{
		{Kind: EventReasoning, Part: Part{Text: "\"think\"", Thought: true}},
		{Kind: EventText, Part: Part{Text: "fruit", ThoughtSignature: "sig"}},
		{Kind: EventFinish, FinishReason: "stop"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got=%+v", got)
	}
}

// TestInteractionCodeResultOnce 核对步骤开始时的空结果不输出，没有打印内容的代码仍有一个结果
func TestInteractionCodeResultOnce(t *testing.T) {
	end := []any{nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{2}}
	start := interactionStepStart(2, 4, []any{"call_1", nil, nil, []any{}})
	for name, item := range map[string]struct {
		frames [][]any
		want   string
	}{
		"output": {[][]any{start, interactionDelta(2, 12, []any{nil, []any{"42\n"}}), end}, "42\n"},
		"silent": {[][]any{start, interactionDelta(2, 12, []any{nil, []any{}}), end}, ""},
	} {
		var results []string
		for _, event := range decodeInteractionEvents(t, nil, item.frames...) {
			if event.CodeExecutionResult != nil {
				results = append(results, event.CodeExecutionResult.Output)
			}
		}
		if !reflect.DeepEqual(results, []string{item.want}) {
			t.Errorf("%s: results=%q", name, results)
		}
	}
}

// TestInteractionPCMRate 核对 Interaction 音频按内容块给出的采样率与声道数写入 PCM 的 MIME
func TestInteractionPCMRate(t *testing.T) {
	for _, event := range decodeInteractionEvents(t, nil, interactionDelta(0, 2, []any{9, "AAA=", nil, 24000, 1})) {
		if event.InlineData != nil {
			if event.InlineData.MIME != "audio/l16; rate=24000; channels=1" {
				t.Fatalf("MIME=%q", event.InlineData.MIME)
			}
			return
		}
	}
	t.Fatal("没有音频事件")
}

// TestInteractionMediaResolution 核对能按附件设置分辨率（能力码 108）的模型把请求级与逐附件分辨率写入 Interaction 图片内容块的 field 4，其他模型不写；音频内容块的同一字段是采样率，不写分辨率
func TestInteractionMediaResolution(t *testing.T) {
	low, _ := encodeMediaResolution("MEDIA_RESOLUTION_LOW")
	high, _ := encodeMediaResolution("MEDIA_RESOLUTION_HIGH")
	for id, want := range map[string][]any{"gemini-4-hydrogen": {low, high}, "gemma-4": {nil, nil}} {
		contents := interactionAttachments(t, id)
		for index, value := range want {
			if image := contents[index].([]any)[1].([]any); value == nil && len(image) != 2 || value != nil && wireJSON(t, image[3]) != wireJSON(t, value) {
				t.Errorf("%s image %d=%v want=%v", id, index, image, value)
			}
		}
		if audio := contents[2].([]any)[2].([]any); audio[3] != nil {
			t.Errorf("%s audio=%v", id, audio)
		}
	}
}

// interactionAttachments 返回请求级分辨率为 LOW 的三个附件（图片、单独设为 HIGH 的图片、音频）在 Interaction 正文中的内容块，gemini-4-hydrogen 带能力码 108
func interactionAttachments(t *testing.T, id string) []any {
	t.Helper()
	raw, err := json.Marshal([]any{[]any{
		listModelRowWithField79("gemini-4-hydrogen", []any{nil, nil, nil, 2}, 108), listModelRowWithField79("gemma-4", []any{nil, nil, nil, 2}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := parseModelCatalog(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	entry := catalog.entries[id]
	body, _, _, _, _, err := encodeInteractionRequestParts(GenerateRequest{
		Model:  id,
		Config: GenerationConfig{MediaResolution: "MEDIA_RESOLUTION_LOW"},
		Contents: []Content{{Role: RoleUser, Parts: []Part{
			{InlineData: NewBlob("image/png", []byte("png"))},
			{InlineData: NewBlob("image/png", []byte("png")), MediaResolution: "MEDIA_RESOLUTION_HIGH"},
			{InlineData: NewBlob("audio/wav", []byte("wav"))},
		}}},
	}, entry.model, entry.defaults, interactionRouting(entry.model, entry.defaults, ChannelPlayground))
	if err != nil {
		t.Fatal(err)
	}
	var wire []any
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	contents := wire[3].([]any)[26].([]any)[0].([]any)[0].([]any)[0].([]any)[0].([]any)
	if len(contents) != 3 {
		t.Fatalf("contents=%v", contents)
	}
	return contents
}

func wireJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// TestRouteDecisionsUseActualRoute 核对目录标为流式模型目标的语音模型在附件与 Build 判断中按 GenerateContent 处理，对话模型按 Interaction 处理
func TestRouteDecisionsUseActualRoute(t *testing.T) {
	stream := []any{nil, nil, nil, 2}
	raw, err := json.Marshal([]any{[]any{
		listModelRowWithField79("gemini-3.8-flash-tts", stream, 37), listModelRowWithField79("gemini-4-hydrogen", stream),
	}})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := parseModelCatalog(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	account := &Account{ID: "a@example.com", Config: AccountConfig{Enabled: true}}
	for id, want := range map[string]bool{"gemini-3.8-flash-tts": false, "gemini-4-hydrogen": true} {
		model := catalog.entries[id].model
		account.Models = []Model{model}
		pool := NewAccountPool([]*Account{account}, 1)
		if got := pool.InteractionModel(id); got != want {
			t.Errorf("InteractionModel(%s)=%t", id, got)
		}
		if got := buildExcludedPlaygroundModel(model); got != want {
			t.Errorf("buildExcludedPlaygroundModel(%s)=%t", id, got)
		}
	}
}
