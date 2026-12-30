package aistudio

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// interactionTurnSilence 是 Interactions Live 会话里模型输出后判定一轮结束的下行静默时长
// 上游不下发一轮结束的状态消息；取值高于同一轮内相邻两条模型下行消息的最大间隔，见 docs/protocol.md「Interactions Live 会话」
var interactionTurnSilence = 4 * time.Second

// interactionTurnTimer 返回 d 后触发的通道与停止函数
var interactionTurnTimer = func(d time.Duration) (<-chan time.Time, func() bool) {
	timer := time.NewTimer(d)
	return timer.C, timer.Stop
}

// InteractionAnswer 判断事件是否为 Interactions Live 模型的回答：模型转写、思考文本或搜索来源；音频不算，全双工模型不说话时也持续下发音频
func (kind BidiEventKind) InteractionAnswer() bool {
	return kind == BidiEventOutputTranscription || kind == BidiEventThought || kind == BidiEventGrounding
}

// forwardInteractionEvents 转发 Interactions Live 会话事件：一轮由模型转写、思考文本或搜索来源开始，此后这三类消息与非全双工模型含非零样本的音频重置计时，模型输出停止 interactionTurnSilence 后补发 generationComplete 与 turnComplete
// 全双工模型不说话时持续下发全零或低电平音频，它的音频不计时；上游的状态消息、函数调用与打断结束本轮计时
func (s *BidiSession) forwardInteractionEvents() {
	var due <-chan time.Time
	stop := func() bool { return false }
	defer func() { stop() }()
	speaking := false
	for {
		select {
		case event, ok := <-s.wireEvents:
			if !ok || !s.forwardEvent(event) {
				return
			}
			switch kind := event.Kind; {
			case kind == BidiEventMedia:
				if s.duplex || !speaking || event.Media == nil || !slices.ContainsFunc(event.Media.Data, func(b byte) bool { return b != 0 }) {
					break
				}
				stop()
				due, stop = interactionTurnTimer(interactionTurnSilence)
			case kind.InteractionAnswer():
				speaking = true
				s.modelSpeaking.Store(true)
				stop()
				due, stop = interactionTurnTimer(interactionTurnSilence)
			case kind == BidiEventToolCall || kind == BidiEventInterrupted || kind == BidiEventTurnComplete:
				speaking = false
				s.modelSpeaking.Store(false)
				s.releaseHeldAudio()
				stop()
				due = nil
			}
		case <-due:
			due = nil
			speaking = false
			s.modelSpeaking.Store(false)
			s.releaseHeldAudio()
			if !s.forwardEvent(BidiEvent{Kind: BidiEventGenerationComplete}) || !s.forwardEvent(BidiEvent{Kind: BidiEventTurnComplete}) {
				return
			}
		}
	}
}

// interactionBidiWebChannelURL 是官网 Live 页对 Interactions Live 模型使用的 WebChannel 地址
const interactionBidiWebChannelURL = "https://webchannel-alkalimakersuite-pa.clients6.google.com/v1/createInteractionBidiStream"

// interactionBidiProofField 是 createInteractionBidiStream 客户端消息中 WAA proof 的字段号，只有 setup 消息带 proof
const interactionBidiProofField = 4

// LiveInteractionModel 判断模型的 Live 会话走 createInteractionBidiStream：目录带 Live 路由且 Interactions 路由为流式
func LiveInteractionModel(model Model) bool {
	return model.Capabilities["live_route"] && model.Capabilities["interaction_stream"]
}

// ValidateLiveInteraction 按目录中的模型核对 Interactions Live 会话的设置，全双工模型（能力码 99）按全双工核对
func ValidateLiveInteraction(model Model, request BidiRequest) error {
	request.interaction, request.duplex = true, model.Capabilities["capability_code_99"]
	_, _, _, err := EncodeInteractionBidiSetupRequest(request)
	return err
}

// interactionManualSilence 是手动语音检测下 activity_end 后补发的 16 kHz 16-bit 单声道静音，上游的语音检测据此判定说完并开始回答
// 长度取官方文档自动语音检测示例在语音后补的 2 秒
const interactionManualSilence = 16000 * 2 * 2

// interactionIgnoredSettings 返回接受但上游没有对应、不发送的设置：语音语言、转写的语言与词表提示、自动语音检测参数与媒体分辨率
// 这些设置只调节程度，不改变会话在做什么
func interactionIgnoredSettings(request BidiRequest) []string {
	var ignored []string
	if strings.TrimSpace(request.LanguageCode) != "" {
		ignored = append(ignored, "speech_config.language_code")
	}
	if config := request.Transcription; config != nil && len(config.LanguageCodes) > 0 {
		ignored = append(ignored, "transcription.language_codes")
	}
	if config := request.Transcription; config != nil && len(config.CustomVocabulary) > 0 {
		ignored = append(ignored, "transcription.custom_vocabulary")
	}
	if config := request.AutomaticActivityDetection; config != nil && !config.Disabled && interactionDetectionTuned(config) {
		ignored = append(ignored, "automatic_activity_detection")
	}
	if request.MediaResolution != "" {
		ignored = append(ignored, "media_resolution")
	}
	return ignored
}

// interactionDetectionTuned 判断语音检测设置是否带灵敏度或时长参数
func interactionDetectionTuned(config *BidiAutomaticActivityDetection) bool {
	return config.StartOfSpeechSensitivity != 0 || config.EndOfSpeechSensitivity != 0 || config.PrefixPaddingMS != nil || config.SilenceDurationMS != nil
}

// releaseHeldAudio 在模型回答结束时按顺序发送回答期间暂存的用户音频
func (s *BidiSession) releaseHeldAudio() {
	if !s.holdAudio {
		return
	}
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	for _, message := range s.heldAudio {
		_ = s.enqueueMessage(s.ctx, message, s.modelAccessScope != "", false)
	}
	s.heldAudio = nil
}

// interactionActivityMessages 返回实时音频、音频流结束与 activity 事件现在要发送的消息，kind 为 audio、stream_end、activity_start 或 activity_end
// activity_handling 为不打断时，模型回答期间的音频与结束静音按序暂存，由 releaseHeldAudio 或回答结束后的下一条消息之前补发；上游没有不打断的设置，用户音频在模型回答期间不到达上游，回答不被打断；调用方持有 heldMu
func (s *BidiSession) interactionActivityMessages(kind string, mimeType string, data []byte) ([][]byte, error) {
	messages, err := s.interactionInputMessages(kind, mimeType, data)
	if err != nil || !s.holdAudio || len(messages) == 0 {
		return messages, err
	}
	if s.modelSpeaking.Load() {
		s.heldAudio = append(s.heldAudio, messages...)
		return nil, nil
	}
	messages = append(s.heldAudio, messages...)
	s.heldAudio = nil
	return messages, nil
}

// interactionInputMessages 按语音检测方式换算实时音频、音频流结束与 activity 事件，kind 同 interactionActivityMessages
// 上游没有 activity 与音频流结束消息：手动检测时只发送两个 activity 事件之间的音频，activity_end 后补发 interactionManualSilence 字节静音；
// 自动检测时音频流结束同样补发静音，让上游的语音检测处理已发送的音频，activity 事件报错
func (s *BidiSession) interactionInputMessages(kind string, mimeType string, data []byte) ([][]byte, error) {
	switch {
	case kind == "stream_end" && s.manualActivity:
		return nil, nil
	case kind == "activity_start" || kind == "activity_end":
		if !s.manualActivity {
			return nil, errInteractionBidiUnsupported(s.model, kind)
		}
	}
	switch {
	case kind == "activity_start":
		s.activityOpen = true
		return nil, nil
	case kind == "activity_end" || kind == "stream_end":
		if kind == "activity_end" && !s.activityOpen {
			return nil, nil
		}
		s.activityOpen = false
		var messages [][]byte
		silence := make([]byte, 3200)
		for sent := 0; sent < interactionManualSilence; sent += len(silence) {
			message, err := encodeInteractionBidiMedia("audio/pcm", silence)
			if err != nil {
				return nil, err
			}
			messages = append(messages, message)
		}
		return messages, nil
	case s.manualActivity && !s.activityOpen:
		return nil, nil
	}
	message, err := encodeInteractionBidiMedia(mimeType, data)
	if err != nil {
		return nil, err
	}
	return [][]byte{message}, nil
}

// interactionTranscriptReason 与 interactionDuplexReason 是转写设置与全双工模型语音检测设置不被支持的原因
const (
	interactionTranscriptReason = "上游转写只有文本"
	interactionDuplexReason     = "全双工模型没有语音检测设置"
)

// validateInteractionBidiRequest 核对 Interactions Live 会话的设置，上游 setup 只有模型、系统指令、音色、工具与思考档位
// 上下文压缩由上游自动完成，sessionResumption 不带 handle 时没有需要发送的内容，两者与 interactionIgnoredSettings 列出的设置接受后不发送；手动语音检测由 interactionActivityMessages 实现
func validateInteractionBidiRequest(request BidiRequest) error {
	output := strings.ToLower(strings.TrimSpace(request.OutputModality))
	if output != "" && output != "audio" {
		return fmt.Errorf("%w: 模型 %s 的 output_modalities 必须是 [audio]", ErrInvalidArgument, request.Model)
	}
	if _, ok := bidiThinkingLevels[request.ThinkingLevel]; request.ThinkingLevel != "" && !ok {
		return fmt.Errorf("%w: thinking_level 必须是 minimal、low、medium 或 high", ErrInvalidArgument)
	}
	transcription := request.Transcription
	detection := request.AutomaticActivityDetection
	for _, setting := range []struct {
		set    bool
		name   string
		reason string
	}{
		{request.Translation != nil, "translation", "需要专用的翻译模型"},
		{transcription != nil && (transcription.Smart || transcription.SourceText != "" || transcription.WordTimestamps || transcription.SpeakerLabels), "transcription", interactionTranscriptReason},
		{request.InterimTranscriptTimestampEnabled, "interim_transcript_timestamp_enabled", interactionTranscriptReason},
		{detection != nil && request.duplex, "automatic_activity_detection", interactionDuplexReason},
		{request.ActivityHandling > 1 && request.duplex, "activity_handling", interactionDuplexReason},
		{detection != nil && detection.Disabled && interactionDetectionTuned(detection), "automatic_activity_detection", "手动检测不带检测参数"},
		{request.TurnCoverage != 0 && request.TurnCoverage != 3, "turn_coverage", "一轮的内容由上游决定"},
		{request.ProactiveVideo, "proactivity.proactive_video", "模型只回应用户的语音与文本"},
		{request.AffectiveDialog, "enable_affective_dialog", "官方 API 同样不支持"},
		{strings.TrimSpace(request.SessionToken) != "", "session_resumption.handle", "handle 未知或已过期"},
	} {
		if setting.set {
			return fmt.Errorf("%w: Live 不支持 %s（%s）", ErrInvalidArgument, setting.name, setting.reason)
		}
	}
	return nil
}

// EncodeInteractionBidiSetupRequest 编码 createInteractionBidiStream 的 setup 消息，见 docs/protocol.md「Interactions Live 会话」
// 外层 field 1 为 setup（1 模型、2 系统指令、3 音色、4 工具、5 思考档位），field 4 为 WAA proof；proof 绑定模型、系统指令与音色以空格拼接
func EncodeInteractionBidiSetupRequest(request BidiRequest) ([]byte, int, string, error) {
	if err := validateInteractionBidiRequest(request); err != nil {
		return nil, 0, "", err
	}
	model := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if model == "" {
		return nil, 0, "", fmt.Errorf("%w: bidi model 不能为空", ErrInvalidArgument)
	}
	system := clientSystemText(request.SystemInstruction)
	voice := strings.TrimPrefix(cmp.Or(strings.TrimSpace(request.Voice), request.defaultVoice), "voices/")
	setup := make([]any, 5)
	setup[0] = wireModelName(model)
	binding := []string{wireModelName(model)}
	if system != "" {
		setup[1] = system
		binding = append(binding, system)
	}
	if voice != "" {
		setup[2] = voice
		binding = append(binding, voice)
	}
	toWire, _ := buildFunctionNameMap(request.Tools)
	tools, err := encodeInteractionBidiTools(request.Tools, request.GoogleSearch, toWire)
	if err != nil {
		return nil, 0, "", err
	}
	if len(tools) > 0 {
		setup[3] = tools
	}
	if request.ThinkingLevel != "" {
		setup[4] = interactionThinkingLevels[closestSupportedThinkingLevel(bidiThinkingLevels[request.ThinkingLevel], request.generationDefaults.ThinkingLevels)]
	} else if request.generationDefaults.ThinkingLevel {
		setup[4] = interactionThinkingLevels[request.generationDefaults.DefaultThinkingLevel]
	}
	for len(setup) > 1 && setup[len(setup)-1] == nil {
		setup = setup[:len(setup)-1]
	}
	wire := make([]any, interactionBidiProofField)
	wire[0] = setup
	body, proofAt, err := marshalWAAArray(wire, interactionBidiProofField)
	if err != nil {
		return nil, 0, "", fmt.Errorf("编码 interaction bidi setup: %w", err)
	}
	return body, proofAt, strings.Join(binding, " "), nil
}

// encodeInteractionBidiTools 编码 Interactions 工具列表：函数声明写 Tool field 1（名称、说明、以 Value 表示的参数），Google 搜索写 Tool field 6
func encodeInteractionBidiTools(declarations []FunctionDeclaration, googleSearch bool, names map[string]string) ([]any, error) {
	var tools []any
	for _, declaration := range declarations {
		if strings.TrimSpace(declaration.Name) == "" {
			return nil, fmt.Errorf("%w: function declaration 缺少名称", ErrInvalidArgument)
		}
		entry := []any{mapWireFunctionName(names, declaration.Name), nil, nil}
		if declaration.Description != "" {
			entry[1] = declaration.Description
		}
		if len(declaration.Parameters) > 0 && !isJSONNull(declaration.Parameters) {
			var parameters any
			if err := json.Unmarshal(declaration.Parameters, &parameters); err != nil {
				return nil, fmt.Errorf("%w: function %q parameters: %v", ErrInvalidArgument, declaration.Name, err)
			}
			entry[2] = encodeWireValue(parameters)
		}
		for len(entry) > 1 && entry[len(entry)-1] == nil {
			entry = entry[:len(entry)-1]
		}
		tools = append(tools, []any{entry})
	}
	if googleSearch {
		tools = append(tools, []any{nil, nil, nil, nil, nil, []any{}})
	}
	return tools, nil
}

// encodeInteractionBidiText 编码实时文本输入（field 3）
func encodeInteractionBidiText(text string) ([]byte, error) {
	if err := validateBidiText(text); err != nil {
		return nil, err
	}
	return json.Marshal([]any{nil, nil, text})
}

// encodeInteractionBidiMedia 编码实时音频或图像输入（field 2 为 Blob）；官网音频的 MIME 为 audio/pcm
func encodeInteractionBidiMedia(mimeType string, data []byte) ([]byte, error) {
	mimeType = strings.TrimSpace(mimeType)
	if err := validateBidiMedia(mimeType, data); err != nil {
		return nil, err
	}
	return json.Marshal([]any{nil, []any{mimeType, base64.StdEncoding.EncodeToString(data)}})
}

// encodeInteractionBidiToolResponsesWithNames 按官网逐条编码函数响应，函数名按 names 换成上游函数名（field 5 为 FunctionResponse：1 名称、2 响应 Struct、3 调用 ID）
func encodeInteractionBidiToolResponsesWithNames(results []FunctionResult, names map[string]string) ([][]byte, error) {
	if err := validateBidiToolResponses(results); err != nil {
		return nil, err
	}
	messages := make([][]byte, 0, len(results))
	for _, result := range results {
		response, err := encodeWireStructJSON(result.Content)
		if err != nil {
			return nil, fmt.Errorf("%w: bidi function response content %v", ErrInvalidArgument, err)
		}
		body, err := json.Marshal([]any{nil, nil, nil, nil, []any{mapWireFunctionName(names, result.Name), response, result.ID}})
		if err != nil {
			return nil, err
		}
		messages = append(messages, body)
	}
	return messages, nil
}

// encodeInteractionBidiTurns 按官网编码 clientContent 的各轮：各轮的文本与内联媒体按顺序合成一条 field 8 内容消息（片段 field 1 文本、field 2 Blob），模型只回答一次
// 全双工模型与官网一样逐个片段发送实时输入：媒体写 field 2、文本写 field 3
func encodeInteractionBidiTurns(turns []BidiTurn, duplex bool) ([][]byte, error) {
	var messages [][]byte
	var parts []any
	for _, turn := range turns {
		if turn.Role != "" && turn.Role != "user" {
			return nil, fmt.Errorf("%w: 这个模型的 client_content 只接受 user 轮", ErrInvalidArgument)
		}
		for _, part := range turn.Parts {
			var entry []any
			switch {
			case part.InlineData != nil:
				if strings.TrimSpace(part.InlineData.MIME) == "" || part.InlineData.Empty() {
					return nil, fmt.Errorf("%w: inline data 缺少 MIME 或数据", ErrInvalidArgument)
				}
				encoded := string(part.InlineData.RawBase64())
				if encoded == "" {
					encoded = base64.StdEncoding.EncodeToString(part.InlineData.Bytes())
				}
				entry = []any{nil, []any{strings.TrimSpace(part.InlineData.MIME), encoded}}
			case strings.TrimSpace(part.Text) != "":
				entry = []any{part.Text}
			default:
				continue
			}
			if duplex {
				message := []any{nil, nil, part.Text}
				if part.InlineData != nil {
					message = []any{nil, entry[1]}
				}
				body, err := json.Marshal(message)
				if err != nil {
					return nil, err
				}
				messages = append(messages, body)
				continue
			}
			parts = append(parts, entry)
		}
	}
	if len(parts) > 0 {
		body, err := json.Marshal([]any{nil, nil, nil, nil, nil, nil, nil, []any{parts}})
		if err != nil {
			return nil, err
		}
		messages = append(messages, body)
	}
	if len(messages) == 0 {
		return nil, fmt.Errorf("%w: bidi client_content 不能为空", ErrInvalidArgument)
	}
	return messages, nil
}

// interactionTranscriptSegment 是同一来源上一段最终转写的片段 ID 与文本
type interactionTranscriptSegment struct {
	id   string
	text string
}

var (
	// interactionTranscriptPunctuation 匹配不需要在前面补空格的转写开头
	interactionTranscriptPunctuation = regexp.MustCompile(`^[\s,.;:!?'"\x{2019}\x{201d})\]]`)
	// interactionTranscriptTrailingSpace 匹配以空白结尾的上一段转写
	interactionTranscriptTrailingSpace = regexp.MustCompile(`\s$`)
)

// parseInteractionBidiPayload 解码 createInteractionBidiStream 的下行消息，映射与官网前端把它转成 BidiGenerateContent serverContent 的做法相同
// 槽位：1 setup 完成（interaction ID）、2 音频 Blob、3 转写、4 思考文本、5 结束状态、6 函数调用、7 搜索来源
// segments 按转写来源保存上一段最终转写，只由读取下行的协程使用
func parseInteractionBidiPayload(raw json.RawMessage, segments map[int64]interactionTranscriptSegment) ([]BidiEvent, error) {
	return parseWebChannelPayload(raw, func(message []json.RawMessage, messageRaw json.RawMessage, path string) ([]BidiEvent, error) {
		return parseInteractionBidiMessage(message, messageRaw, path, segments)
	})
}

func parseInteractionBidiMessage(message []json.RawMessage, evidence json.RawMessage, path string, segments map[int64]interactionTranscriptSegment) ([]BidiEvent, error) {
	if setup := rawAt(message, 0); !isJSONNull(setup) {
		values, err := rawArray(setup, path+"[0]", evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		event := BidiEvent{Kind: BidiEventSetupComplete}
		if id := rawAt(values, 0); !isJSONNull(id) {
			if event.SessionToken, err = rawString(id, path+"[0][0]", evidence); err != nil {
				return nil, withBidiMethod(err)
			}
		}
		return []BidiEvent{event}, nil
	}
	if blob := rawAt(message, 1); !isJSONNull(blob) {
		values, err := rawArray(blob, path+"[1]", evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		mimeType, err := rawString(rawAt(values, 0), path+"[1][0]", evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		encoded, err := rawString(rawAt(values, 1), path+"[1][1]", evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, &ProtocolEvidenceError{Method: "BidiGenerateContent", Path: path + "[1][1]", Detail: "音频不是有效 Base64", Raw: cloneRaw(evidence)}
		}
		return []BidiEvent{{Kind: BidiEventMedia, Media: NewBlob(mimeType, data)}}, nil
	}
	if transcriptRaw := rawAt(message, 2); !isJSONNull(transcriptRaw) {
		return parseInteractionTranscript(transcriptRaw, evidence, path+"[2]", segments)
	}
	if thought := rawAt(message, 3); !isJSONNull(thought) {
		text, err := rawString(thought, path+"[3]", evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		return []BidiEvent{{Kind: BidiEventThought, Text: text}}, nil
	}
	if statusRaw := rawAt(message, 4); !isJSONNull(statusRaw) {
		values, err := rawArray(statusRaw, path+"[4]", evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		if status := rawAt(values, 0); !isJSONNull(status) {
			fields, err := rawArray(status, path+"[4][0]", evidence)
			if err != nil {
				return nil, withBidiMethod(err)
			}
			code := int64(0)
			if codeRaw := rawAt(fields, 0); !isJSONNull(codeRaw) {
				if code, err = rawInt64(codeRaw, path+"[4][0][0]", evidence); err != nil {
					return nil, withBidiMethod(err)
				}
			}
			if code != 0 {
				statusCode, known := bidiStatusHTTP[code]
				if !known {
					statusCode = 500
				}
				return []BidiEvent{{Kind: BidiEventError, Err: DecodeRPCError("BidiGenerateContent", statusCode, status), Raw: cloneRaw(evidence)}}, nil
			}
		}
		return []BidiEvent{{Kind: BidiEventGenerationComplete}, {Kind: BidiEventTurnComplete}}, nil
	}
	if callRaw := rawAt(message, 5); !isJSONNull(callRaw) {
		call, err := decodeFunctionCall(callRaw, path+"[5]", evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		return []BidiEvent{{Kind: BidiEventToolCall, ToolCall: &call}}, nil
	}
	if groundingRaw := rawAt(message, 6); !isJSONNull(groundingRaw) {
		grounding, err := decodeGroundingMetadata(groundingRaw, path+"[6]", evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		if hasGroundingMetadata(grounding) {
			return []BidiEvent{{Kind: BidiEventGrounding, Grounding: &grounding}}, nil
		}
		return nil, nil
	}
	if len(message) == 0 {
		return nil, nil
	}
	return []BidiEvent{{Kind: BidiEventProvider, Raw: cloneRaw(evidence)}}, nil
}

// parseInteractionTranscript 解码转写（1 文本、2 是否最终、3 来源 1 用户 2 模型、5 片段 ID）
// 与官网前端相同：最终转写换了片段 ID 且前一段不以空白结尾、本段不以空白或标点开头时补一个空格；用户的非最终转写为临时转写
func parseInteractionTranscript(raw json.RawMessage, evidence json.RawMessage, path string, segments map[int64]interactionTranscriptSegment) ([]BidiEvent, error) {
	values, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	var text, id string
	var final bool
	var source int64
	if value := rawAt(values, 0); !isJSONNull(value) {
		if text, err = rawString(value, path+"[0]", evidence); err != nil {
			return nil, withBidiMethod(err)
		}
	}
	if value := rawAt(values, 1); !isJSONNull(value) {
		if final, err = rawBool(value, path+"[1]", evidence); err != nil {
			return nil, withBidiMethod(err)
		}
	}
	if value := rawAt(values, 2); !isJSONNull(value) {
		if source, err = rawInt64(value, path+"[2]", evidence); err != nil {
			return nil, withBidiMethod(err)
		}
	}
	if value := rawAt(values, 4); !isJSONNull(value) {
		if id, err = rawString(value, path+"[4]", evidence); err != nil {
			return nil, withBidiMethod(err)
		}
	}
	if text != "" && final {
		previous, seen := segments[source]
		segments[source] = interactionTranscriptSegment{id: id, text: text}
		if id != "" && seen && previous.id != "" && previous.id != id &&
			!interactionTranscriptTrailingSpace.MatchString(previous.text) && !interactionTranscriptPunctuation.MatchString(text) {
			text = " " + text
		}
	}
	transcription := BidiTranscription{Text: text, Finished: final, SegmentID: id}
	switch {
	case source == 2:
		return []BidiEvent{{Kind: BidiEventOutputTranscription, Text: text, Transcription: &transcription}}, nil
	case source == 1 && final:
		return []BidiEvent{{Kind: BidiEventInputTranscription, Text: text, Transcription: &transcription}}, nil
	case source == 1:
		return []BidiEvent{{Kind: BidiEventInterimInputTranscription, Text: text, Transcription: &transcription}}, nil
	}
	return nil, nil
}

// errInteractionBidiUnsupported 返回网页通道 Interactions Live 会话没有对应上游消息的客户端消息错误
func errInteractionBidiUnsupported(model string, message string) error {
	return fmt.Errorf("%w: 模型 %s 在 AI Studio 网页通道上的 Live 会话没有 %s 消息", ErrInvalidArgument, model, message)
}
