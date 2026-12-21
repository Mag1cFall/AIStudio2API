package aistudio

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// BidiMode 区分 Gemini Live 与 Robotics Streaming 的独立会话配置
type BidiMode string

const (
	// BidiModeLive 表示音频输出的 Gemini Live 会话
	BidiModeLive BidiMode = "live"
	// BidiModeRobotics 表示文本输出的 Robotics Streaming 会话
	BidiModeRobotics BidiMode = "robotics"
)

// bidiVariant 表示按模型能力选择的 Live setup 形态
type bidiVariant int

const (
	bidiVariantUnknown bidiVariant = iota
	bidiVariantConversation
	bidiVariantTranslation
	bidiVariantTranscription
)

// BidiTranslationConfig 表示实时翻译模型的目标语言
type BidiTranslationConfig struct {
	TargetLanguageCode string `json:"target_language_code"`
	EchoTargetLanguage bool   `json:"echo_target_language,omitempty"`
}

// BidiTranscriptionConfig 表示实时转录模型的输入转录参数
type BidiTranscriptionConfig struct {
	LanguageCodes    []string `json:"language_codes,omitempty"`
	CustomVocabulary []string `json:"custom_vocabulary,omitempty"`
	Smart            bool     `json:"smart,omitempty"`
	SourceText       string   `json:"source_text,omitempty"`
	WordTimestamps   bool     `json:"word_timestamps,omitempty"`
	SpeakerLabels    bool     `json:"speaker_labels,omitempty"`
}

// BidiAutomaticActivityDetection 表示实时输入的自动语音活动检测参数
// 约束：StartOfSpeechSensitivity 与 EndOfSpeechSensitivity 取 0（默认）、1（高）或 2（低）
// PrefixPaddingMS 与 SilenceDurationMS 单位为毫秒
type BidiAutomaticActivityDetection struct {
	Disabled                 bool   `json:"disabled,omitempty"`
	StartOfSpeechSensitivity int64  `json:"start_of_speech_sensitivity,omitempty"`
	PrefixPaddingMS          *int64 `json:"prefix_padding_ms,omitempty"`
	EndOfSpeechSensitivity   int64  `json:"end_of_speech_sensitivity,omitempty"`
	SilenceDurationMS        *int64 `json:"silence_duration_ms,omitempty"`
}

// BidiContextWindow 表示 Live 会话的滑动上下文窗口，上下文达到 TriggerTokens 时缩减到 TargetTokens
type BidiContextWindow struct {
	TriggerTokens int64 `json:"trigger_tokens"`
	TargetTokens  int64 `json:"target_tokens"`
}

// bidiMediaResolutions 是 Live setup 媒体分辨率的取值与上游编号
var bidiMediaResolutions = map[string]int64{"low": 1, "medium": 2, "high": 3}

// bidiThinkingLevels 是 Live setup 思考档位的取值与上游编号
var bidiThinkingLevels = map[string]int64{"low": 1, "medium": 2, "high": 3, "minimal": 4}

// bidiSpeechConfig 编码 SpeechConfig：[voiceConfig, language?]
// voice_ 与 voicekey_ 开头的自定义音色写 VoiceConfig field 5，其余为预置音色；仅 language 时返回 [null, language]
func bidiSpeechConfig(voice, language string) []any {
	voice = strings.TrimPrefix(voice, "voices/")
	var config []any
	if voice != "" {
		voiceConfig := []any{[]any{voice}}
		if strings.HasPrefix(voice, "voice_") || strings.HasPrefix(voice, "voicekey_") {
			voiceConfig = []any{nil, nil, nil, nil, voice}
		}
		config = []any{voiceConfig}
	}
	if language != "" {
		if config == nil {
			config = []any{nil}
		}
		config = append(config, language)
	}
	return config
}

// BidiRequest 定义一条双向实时会话
// 约束：ActivityHandling 取 0（不发送）、1（开始活动打断）或 2（不打断）
// TurnCoverage 取 0（不发送）、1（只含活动）、2（含全部输入）或 3（含音频活动与全部视频）
type BidiRequest struct {
	Model string
	Mode  BidiMode
	// OutputModality 表示 Live 会话输出 audio 或 text
	OutputModality    string
	Translation       *BidiTranslationConfig
	Transcription     *BidiTranscriptionConfig
	Tools             []FunctionDeclaration
	SystemInstruction string
	Voice             string
	// LanguageCode 是对话模型的语音 BCP-47 语言代码
	LanguageCode                      string
	MediaResolution                   string
	ThinkingLevel                     string
	ContextWindow                     *BidiContextWindow
	AutomaticActivityDetection        *BidiAutomaticActivityDetection
	ActivityHandling                  int64
	InterimTranscriptTimestampEnabled bool
	GoogleSearch                      bool
	ProactiveAudio                    bool
	ProactiveVideo                    bool
	AffectiveDialog                   bool
	TurnCoverage                      int64
	SessionResumption                 bool
	AccountID                         string
	AllowedAccountIDs        []string
	SessionToken             string
	ModelAccessScope         string
	RecoverWAARuntime        func(context.Context, string, error) (bool, error)
	ObserveWAARuntime        func(string, uint64)
	ObserveModelAccessChange func()
	ObserveAccountFailure    func(string, error)
	generationDefaults       GenerationDefaults
	defaultVoice             string
	capabilities             map[string]bool
	variant                  bidiVariant
	method                   string
	// interaction 表示模型的 Live 会话走 createInteractionBidiStream，duplex 表示全双工模型（目录能力码 99）
	interaction bool
	duplex      bool
}

// bidiVariantFor 按模型能力选择 Live setup 形态
func bidiVariantFor(model Model) bidiVariant {
	switch {
	case model.Capabilities["speech_translation"]:
		return bidiVariantTranslation
	case model.Capabilities["transcription_output"]:
		return bidiVariantTranscription
	default:
		return bidiVariantConversation
	}
}

// validateLiveVariant 核对输出模态、翻译与转录参数是否符合模型形态
func validateLiveVariant(request BidiRequest) error {
	output := strings.ToLower(strings.TrimSpace(request.OutputModality))
	if output != "" && output != "audio" && output != "text" {
		return fmt.Errorf("%w: live output modality %q 不可用", ErrInvalidArgument, request.OutputModality)
	}
	if _, ok := bidiMediaResolutions[request.MediaResolution]; request.MediaResolution != "" && !ok {
		return fmt.Errorf("%w: media_resolution 必须是 low、medium 或 high", ErrInvalidArgument)
	}
	if _, ok := bidiThinkingLevels[request.ThinkingLevel]; request.ThinkingLevel != "" && !ok {
		return fmt.Errorf("%w: thinking_level 必须是 minimal、low、medium 或 high", ErrInvalidArgument)
	}
	if request.variant == bidiVariantUnknown {
		return nil
	}
	if request.variant != bidiVariantTranslation && request.Translation != nil {
		return fmt.Errorf("%w: 模型 %s 不支持 translation", ErrInvalidArgument, request.Model)
	}
	if request.variant != bidiVariantTranscription && request.Transcription != nil {
		return fmt.Errorf("%w: 模型 %s 不支持 transcription", ErrInvalidArgument, request.Model)
	}
	if request.variant != bidiVariantConversation && (len(request.Tools) > 0 || request.GoogleSearch) {
		return fmt.Errorf("%w: 模型 %s 不支持 tools", ErrInvalidArgument, request.Model)
	}
	if request.variant == bidiVariantTranslation && (request.MediaResolution != "" || request.ThinkingLevel != "" || request.ContextWindow != nil ||
		request.ProactiveAudio || request.ProactiveVideo || request.AffectiveDialog || request.TurnCoverage != 0) {
		return fmt.Errorf("%w: 模型 %s 不支持 media_resolution、thinking_level、context_window_compression、proactive_audio、proactive_video、enable_affective_dialog 与 turn_coverage", ErrInvalidArgument, request.Model)
	}
	if request.variant == bidiVariantTranscription && (request.ThinkingLevel != "" ||
		request.ProactiveAudio || request.ProactiveVideo || request.AffectiveDialog || request.TurnCoverage != 0) {
		return fmt.Errorf("%w: 模型 %s 不支持 thinking_level、proactive_audio、proactive_video、enable_affective_dialog 与 turn_coverage", ErrInvalidArgument, request.Model)
	}
	if request.variant == bidiVariantTranscription && request.Voice != "" {
		return fmt.Errorf("%w: 模型 %s 不支持 voice", ErrInvalidArgument, request.Model)
	}
	if request.variant != bidiVariantConversation && strings.TrimSpace(request.LanguageCode) != "" {
		return fmt.Errorf("%w: 模型 %s 不支持 %s", ErrInvalidArgument, request.Model, "language_code")
	}
	if request.variant == bidiVariantConversation && request.capabilities != nil {
		// 官网只在目录带有对应能力码的模型上提供这些设置：39 情感对话、40 主动音频、72 主动视频，46 与 56 都没有时才有轮次覆盖范围
		for _, setting := range []struct {
			enabled   bool
			name      string
			supported bool
		}{
			{request.AffectiveDialog, "enable_affective_dialog", request.capabilities["capability_code_39"]},
			{request.ProactiveAudio, "proactive_audio", request.capabilities["capability_code_40"]},
			{request.ProactiveVideo, "proactive_video", request.capabilities["capability_code_72"]},
			{request.TurnCoverage != 0, "turn_coverage", !request.capabilities["capability_code_46"] && !request.capabilities["capability_code_56"]},
		} {
			if setting.enabled && !setting.supported {
				return fmt.Errorf("%w: 模型 %s 不支持 %s", ErrInvalidArgument, request.Model, setting.name)
			}
		}
	}
	switch request.variant {
	case bidiVariantTranslation:
		if output == "text" {
			return fmt.Errorf("%w: 模型 %s 的 output_modalities 必须是 [audio]", ErrInvalidArgument, request.Model)
		}
		if request.Translation == nil || strings.TrimSpace(request.Translation.TargetLanguageCode) == "" {
			return fmt.Errorf("%w: 模型 %s 需要 translation.target_language_code", ErrInvalidArgument, request.Model)
		}
	case bidiVariantTranscription:
		if output != "" && output != "text" {
			return fmt.Errorf("%w: 模型 %s 的 output_modalities 必须是 [text]", ErrInvalidArgument, request.Model)
		}
	default:
		if output == "text" {
			return fmt.Errorf("%w: 模型 %s 的 output_modalities 必须是 [audio]", ErrInvalidArgument, request.Model)
		}
	}
	return nil
}

// BidiEventKind 表示双向实时协议事件
type BidiEventKind string

const (
	// BidiEventSetupComplete 表示上游已接受会话配置
	BidiEventSetupComplete BidiEventKind = "setup_complete"
	// BidiEventText 表示模型文本增量
	BidiEventText BidiEventKind = "text"
	// BidiEventThought 表示模型思考文本增量
	BidiEventThought BidiEventKind = "thought"
	// BidiEventMedia 表示模型媒体增量
	BidiEventMedia BidiEventKind = "media"
	// BidiEventGrounding 表示搜索来源元数据
	BidiEventGrounding BidiEventKind = "grounding"
	// BidiEventInputTranscription 表示输入转写增量
	BidiEventInputTranscription BidiEventKind = "input_transcription"
	// BidiEventOutputTranscription 表示输出转写增量
	BidiEventOutputTranscription BidiEventKind = "output_transcription"
	// BidiEventInterimInputTranscription 表示实时转录模型当前累计的临时输入转写
	BidiEventInterimInputTranscription BidiEventKind = "interim_input_transcription"
	// BidiEventGenerationComplete 表示当前生成已完成
	BidiEventGenerationComplete BidiEventKind = "generation_complete"
	// BidiEventTurnComplete 表示当前对话轮次已完成
	BidiEventTurnComplete BidiEventKind = "turn_complete"
	// BidiEventInterrupted 表示当前模型输出被打断
	BidiEventInterrupted BidiEventKind = "interrupted"
	// BidiEventToolCall 表示模型发起函数调用
	BidiEventToolCall BidiEventKind = "tool_call"
	// BidiEventToolCallCancellation 表示模型取消尚未完成的函数调用
	BidiEventToolCallCancellation BidiEventKind = "tool_call_cancellation"
	// BidiEventSessionResumption 表示上游更新恢复令牌
	BidiEventSessionResumption BidiEventKind = "session_resumption"
	// BidiEventGoAway 表示上游要求结束当前连接
	BidiEventGoAway BidiEventKind = "go_away"
	// BidiEventUsage 表示上游返回用量字段
	BidiEventUsage BidiEventKind = "usage"
	// BidiEventProvider 表示已保留的未归一化上游字段
	BidiEventProvider BidiEventKind = "provider"
	// BidiEventClosed 表示 WebChannel 已结束
	BidiEventClosed BidiEventKind = "closed"
	// BidiEventError 表示双向实时协议错误
	BidiEventError BidiEventKind = "error"
)

// BidiTranscription 保存实时转写字段，DurationMS 单位为毫秒
type BidiTranscription struct {
	Text         string `json:"text"`
	Finished     bool   `json:"finished,omitempty"`
	DurationMS   int64  `json:"duration_ms,omitempty"`
	LanguageCode string `json:"language_code,omitempty"`
	// SegmentID 是 Interactions Live 转写的片段 ID，同一片段的转写增量 ID 相同
	SegmentID string `json:"-"`
}

// BidiEvent 保存按上游顺序输出的实时事件
type BidiEvent struct {
	Kind          BidiEventKind      `json:"kind"`
	Text          string             `json:"text,omitempty"`
	Media         *Blob              `json:"media,omitempty"`
	Grounding     *GroundingMetadata `json:"grounding,omitempty"`
	Transcription *BidiTranscription `json:"transcription,omitempty"`
	ToolCall      *FunctionCall      `json:"tool_call,omitempty"`
	ToolCallIDs   []string           `json:"tool_call_ids,omitempty"`
	SessionToken  string             `json:"session_token,omitempty"`
	Resumable     bool               `json:"resumable,omitempty"`
	// TimeLeft 是 go_away 通知的剩余连接时长，格式为 protobuf JSON Duration 字符串
	TimeLeft string          `json:"time_left,omitempty"`
	Raw      json.RawMessage `json:"raw,omitempty"`
	Err      error           `json:"-"`
}

// EncodeBidiSetupRequest 编码 Live 或 Robotics 的 setup 帧，见 docs/protocol.md「Live 与 Robotics WebSocket」
// 外层为 [..., proof(field 6), setup(field 7)]；setup 槽位：0 model、1 generationConfig、2 system、
// 3 tools、5 realtimeInputConfig、6 sessionResumption、7 contextWindow、9/10 input/outputTranscription、
// 11 proactivity、15 clientMetadata(timezone)；系统指令按 clientSystemText 改写
func EncodeBidiSetupRequest(request BidiRequest, runtime RequestContext) ([]byte, int, string, error) {
	request.SystemInstruction = clientSystemText(request.SystemInstruction)
	model := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if model == "" {
		return nil, 0, "", fmt.Errorf("%w: bidi model 不能为空", ErrInvalidArgument)
	}
	configuration := make([]any, 18)
	setup := make([]any, 16)
	conversation := true
	switch request.Mode {
	case BidiModeLive:
		if err := validateLiveVariant(request); err != nil {
			return nil, 0, "", err
		}
		switch request.variant {
		case bidiVariantTranslation:
			// 官网实时翻译 setup：无思考与 MediaResolution
			// 选音色时 field 16 为带目标语言的 SpeechConfig，field 31 为 TranslationConfig
			conversation = false
			configuration = make([]any, 31)
			configuration[13] = int64(0)
			configuration[14] = []any{int64(3)}
			echo := int64(0)
			if request.Translation.EchoTargetLanguage {
				echo = 1
			}
			target := strings.TrimSpace(request.Translation.TargetLanguageCode)
			if request.Voice != "" {
				// 官网翻译模型选了音色时，SpeechConfig 同时写入目标语言
				configuration[15] = bidiSpeechConfig(request.Voice, target)
			}
			configuration[30] = []any{echo, target}
		case bidiVariantTranscription:
			// 官网实时转录 setup：只输出 TEXT，setup field 10 为输入转录参数
			conversation = false
			configuration = make([]any, 15)
			configuration[14] = []any{int64(1)}
		default:
			configuration[14] = []any{int64(3)}
			voice := cmp.Or(request.Voice, request.defaultVoice)
			language := strings.TrimSpace(request.LanguageCode)
			if voice != "" || language != "" {
				configuration[15] = bidiSpeechConfig(voice, language)
			}
			if request.ThinkingLevel != "" {
				configuration[16] = []any{int64(1), nil, nil, bidiThinkingLevels[request.ThinkingLevel]}
			} else if request.generationDefaults.ThinkingLevel {
				configuration[16] = []any{int64(1), nil, nil, request.generationDefaults.DefaultThinkingLevel}
			}
		}
	case BidiModeRobotics:
		configuration[14] = []any{int64(1)}
		configuration[16] = []any{int64(1), nil, nil, int64(3)}
	default:
		return nil, 0, "", fmt.Errorf("%w: 未识别的 bidi mode %q", ErrInvalidArgument, request.Mode)
	}
	if conversation {
		configuration[17] = bidiMediaResolutions[cmp.Or(request.MediaResolution, "medium")]
	}
	if request.AffectiveDialog {
		// GenerationConfig field 20 为 enable_affective_dialog
		configuration = append(configuration, nil, int64(1))
	}
	wireModel := wireModelName(model)
	setup[0] = wireModel
	setup[1] = configuration
	bindingParts := []string{wireModel}
	if request.SystemInstruction != "" {
		// BidiGenerateContentSetup field 3 为系统指令 Content
		setup[2] = []any{[]any{[]any{nil, request.SystemInstruction}}}
		bindingParts = append(bindingParts, request.SystemInstruction)
	}
	toWire, _ := buildFunctionNameMap(request.Tools)
	tools, toolParts, err := encodeBidiTools(request.Tools, request.GoogleSearch, toWire)
	if err != nil {
		return nil, 0, "", err
	}
	bindingParts = append(bindingParts, toolParts...)
	if len(tools) > 0 {
		setup[3] = tools
	}
	if sessionToken := strings.TrimSpace(request.SessionToken); sessionToken != "" {
		setup[6] = []any{sessionToken}
	} else if conversation || request.SessionResumption {
		setup[6] = []any{}
	}
	if conversation {
		window := BidiContextWindow{TriggerTokens: 104857, TargetTokens: 52428}
		if custom := request.ContextWindow; custom != nil {
			window.TriggerTokens = cmp.Or(custom.TriggerTokens, window.TriggerTokens)
			window.TargetTokens = cmp.Or(custom.TargetTokens, window.TargetTokens)
		}
		setup[7] = []any{window.TriggerTokens, []any{window.TargetTokens}}
	} else if request.variant == bidiVariantTranscription && request.ContextWindow != nil {
		window := *request.ContextWindow
		if window.TriggerTokens > 0 || window.TargetTokens > 0 {
			var sliding []any
			if window.TargetTokens > 0 {
				sliding = []any{window.TargetTokens}
			}
			setup[7] = []any{window.TriggerTokens, sliding}
		}
	}
	setup[9] = encodeBidiTranscriptionConfig(request.Transcription)
	setup[10] = []any{}
	if request.ProactiveAudio || request.ProactiveVideo {
		// BidiGenerateContentSetup field 12 为 ProactivityConfig
		// field 1 为 Proactive audio，field 2 为 Proactive video
		proactivity := []any{nil, int64(1)}
		if request.ProactiveAudio {
			proactivity[0] = int64(1)
		}
		if !request.ProactiveVideo {
			proactivity = proactivity[:1]
		}
		setup[11] = proactivity
	}
	if realtimeInputConfig := encodeBidiRealtimeInputConfig(request); len(realtimeInputConfig) > 0 {
		// BidiGenerateContentSetup field 6 为 RealtimeInputConfig
		setup[5] = realtimeInputConfig
	}
	if timezone := strings.TrimSpace(runtime.Timezone); timezone != "" {
		setup[15] = []any{nil, nil, nil, nil, []any{timezone}}
	}
	wire := make([]any, 7)
	wire[6] = setup
	body, proofAt, err := marshalWAAArray(wire, bidiProofField)
	if err != nil {
		return nil, 0, "", fmt.Errorf("编码 bidi setup: %w", err)
	}
	return body, proofAt, strings.Join(bindingParts, " "), nil
}

// encodeBidiTools 编码 Live 的工具列表，返回工具数组与 WAA 绑定串中各工具的文本
func encodeBidiTools(declarations []FunctionDeclaration, googleSearch bool, names map[string]string) ([]any, []string, error) {
	tools := []any{}
	var parts []string
	if len(declarations) > 0 {
		encodedDeclarations := make([]any, 0, len(declarations))
		for _, declaration := range declarations {
			declaration.Name = mapWireFunctionName(names, declaration.Name)
			encoded, err := encodeFunctionDeclaration(declaration)
			if err != nil {
				return nil, nil, fmt.Errorf("编码 bidi function declaration: %w", err)
			}
			encodedDeclarations = append(encodedDeclarations, encoded)
			parts = append(parts, declaration.Name+" "+declaration.Description)
		}
		tool := make([]any, 2)
		tool[1] = encodedDeclarations
		tools = append(tools, tool)
	}
	if googleSearch {
		// Tool field 4 为 GoogleSearch
		tools = append(tools, []any{nil, nil, nil, []any{}})
	}
	return tools, parts, nil
}

// validateBidiText 校验实时文本输入非空
func validateBidiText(text string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("%w: bidi text 不能为空", ErrInvalidArgument)
	}
	return nil
}

// encodeBidiTranscriptionConfig 编码 setup field 10 的 AudioTranscriptionConfig
// field 4..9 依次为 sourceText、wordTimestamp、diarization、customVocabulary、languageCodes、mode
func encodeBidiTranscriptionConfig(config *BidiTranscriptionConfig) []any {
	if config == nil {
		return []any{}
	}
	wire := make([]any, 9)
	if config.SourceText != "" {
		wire[3] = config.SourceText
	}
	if config.WordTimestamps {
		wire[4] = int64(1)
	}
	if config.SpeakerLabels {
		wire[5] = int64(1)
	}
	if len(config.CustomVocabulary) > 0 {
		wire[6] = append([]string(nil), config.CustomVocabulary...)
	}
	if len(config.LanguageCodes) > 0 {
		wire[7] = append([]string(nil), config.LanguageCodes...)
	}
	if config.Smart {
		wire[8] = int64(2)
	}
	for len(wire) > 0 && wire[len(wire)-1] == nil {
		wire = wire[:len(wire)-1]
	}
	if len(wire) == 0 {
		return []any{}
	}
	return wire
}

// encodeBidiRealtimeInputConfig 编码 setup field 6 的 RealtimeInputConfig
// field 1 为 AutomaticActivityDetection（2 disabled、3 起始灵敏度、4 前缀填充毫秒、5 结束灵敏度、6 静音毫秒）
// field 3 activityHandling、4 turnCoverage、5 interimTranscriptTimestampEnabled
func encodeBidiRealtimeInputConfig(request BidiRequest) []any {
	var aad []any
	if config := request.AutomaticActivityDetection; config != nil {
		aad = make([]any, 6)
		if config.Disabled {
			aad[1] = int64(1)
		}
		if config.StartOfSpeechSensitivity != 0 {
			aad[2] = config.StartOfSpeechSensitivity
		}
		if config.PrefixPaddingMS != nil {
			aad[3] = *config.PrefixPaddingMS
		}
		if config.EndOfSpeechSensitivity != 0 {
			aad[4] = config.EndOfSpeechSensitivity
		}
		if config.SilenceDurationMS != nil {
			aad[5] = *config.SilenceDurationMS
		}
		for len(aad) > 0 && aad[len(aad)-1] == nil {
			aad = aad[:len(aad)-1]
		}
	}
	wire := make([]any, 5)
	if len(aad) > 0 {
		wire[0] = aad
	}
	if request.ActivityHandling != 0 {
		wire[2] = request.ActivityHandling
	}
	if request.TurnCoverage != 0 {
		wire[3] = request.TurnCoverage
	}
	if request.InterimTranscriptTimestampEnabled {
		wire[4] = int64(1)
	}
	for len(wire) > 0 && wire[len(wire)-1] == nil {
		wire = wire[:len(wire)-1]
	}
	return wire
}

// validateBidiMedia 校验实时媒体输入非空且为 16 kHz PCM 音频或 JPEG 图像
func validateBidiMedia(mimeType string, data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: bidi media 不能为空", ErrInvalidArgument)
	}
	if mimeType != "audio/pcm" && mimeType != "image/jpeg" {
		return fmt.Errorf("%w: 未识别的 bidi media type %q", ErrInvalidArgument, mimeType)
	}
	return nil
}

// validateBidiToolResponses 校验函数响应列表非空且每条都带调用 ID 与函数名
func validateBidiToolResponses(results []FunctionResult) error {
	if len(results) == 0 {
		return fmt.Errorf("%w: bidi function response 列表为空", ErrInvalidArgument)
	}
	for _, result := range results {
		if strings.TrimSpace(result.ID) == "" {
			return fmt.Errorf("%w: bidi function response 缺少调用 ID", ErrInvalidArgument)
		}
		if strings.TrimSpace(result.Name) == "" {
			return fmt.Errorf("%w: bidi function response 缺少函数名", ErrInvalidArgument)
		}
	}
	return nil
}

// EncodeBidiTextRequest 编码客户端文本输入帧（wire[2] realtimeInput field 5，wire[5] WAA proof）
func EncodeBidiTextRequest(text string) ([]byte, int, string, error) {
	if err := validateBidiText(text); err != nil {
		return nil, 0, "", err
	}
	wire := make([]any, 6)
	wire[2] = []any{nil, nil, nil, nil, text}
	body, proofAt, _ := marshalWAAArray(wire, bidiProofField)
	return body, proofAt, "", nil
}

// EncodeBidiMediaRequest 编码客户端实时媒体帧（audio/pcm 写 realtimeInput[1]，image/jpeg 写 [3]）
func EncodeBidiMediaRequest(mimeType string, data []byte) ([]byte, int, string, error) {
	mimeType = strings.TrimSpace(mimeType)
	if err := validateBidiMedia(mimeType, data); err != nil {
		return nil, 0, "", err
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	var realtimeInput []any
	if mimeType == "audio/pcm" {
		realtimeInput = make([]any, 2)
		realtimeInput[1] = []any{mimeType, encoded}
	} else {
		realtimeInput = make([]any, 4)
		realtimeInput[3] = []any{mimeType, encoded}
	}
	wire := make([]any, 6)
	wire[2] = realtimeInput
	body, proofAt, _ := marshalWAAArray(wire, bidiProofField)
	return body, proofAt, "", nil
}

// EncodeBidiMediaEndRequest 编码客户端实时媒体结束帧（realtimeInput field 3 = 1）
func EncodeBidiMediaEndRequest() ([]byte, int, string, error) {
	wire := make([]any, 6)
	wire[2] = []any{nil, nil, int64(1)}
	body, proofAt, _ := marshalWAAArray(wire, bidiProofField)
	return body, proofAt, "", nil
}

// EncodeBidiActivityStartRequest 编码官网实时手动活动开始帧（realtimeInput field 6）
func EncodeBidiActivityStartRequest() ([]byte, int, string, error) {
	wire := make([]any, 6)
	wire[2] = []any{nil, nil, nil, nil, nil, []any{}}
	body, proofAt, _ := marshalWAAArray(wire, bidiProofField)
	return body, proofAt, "", nil
}

// EncodeBidiActivityEndRequest 编码官网实时手动活动结束帧（realtimeInput field 7）
func EncodeBidiActivityEndRequest() ([]byte, int, string, error) {
	wire := make([]any, 6)
	wire[2] = []any{nil, nil, nil, nil, nil, nil, []any{}}
	body, proofAt, _ := marshalWAAArray(wire, bidiProofField)
	return body, proofAt, "", nil
}

// EncodeBidiToolResponseRequest 编码客户端函数响应帧（wire[3] toolResponse field 2）
func EncodeBidiToolResponseRequest(results []FunctionResult) ([]byte, int, string, error) {
	return encodeBidiToolResponseRequestWithNames(results, nil)
}

func encodeBidiToolResponseRequestWithNames(results []FunctionResult, names map[string]string) ([]byte, int, string, error) {
	if err := validateBidiToolResponses(results); err != nil {
		return nil, 0, "", err
	}
	functionResponses := make([]any, 0, len(results))
	for _, result := range results {
		response, err := encodeWireStructJSON(result.Content)
		if err != nil {
			return nil, 0, "", fmt.Errorf("%w: bidi function response content %v", ErrInvalidArgument, err)
		}
		entry := []any{mapWireFunctionName(names, result.Name), response, result.ID}
		if result.WillContinue {
			// FunctionResponse field 4 为 willContinue，官网写为 1
			entry = append(entry, int64(1))
		}
		functionResponses = append(functionResponses, entry)
	}
	responses := make([]any, 2)
	responses[1] = functionResponses
	wire := make([]any, 6)
	wire[3] = responses
	body, proofAt, err := marshalWAAArray(wire, bidiProofField)
	if err != nil {
		return nil, 0, "", fmt.Errorf("编码 bidi function response: %w", err)
	}
	return body, proofAt, results[0].ID, nil
}

// BidiTurn 是 clientContent 的一个对话轮，Parts 为其文本或内联媒体片段
type BidiTurn struct {
	Role  string
	Parts []Part
}

// BidiContextUpdate 是会话进行中对系统指令与工具的更新
// 约束：SystemInstruction 为 nil 时系统指令不变；UpdateTools 为 true 时 Tools 与 GoogleSearch 整体替换工具，两者都空即清空工具
type BidiContextUpdate struct {
	SystemInstruction *string
	UpdateTools       bool
	Tools             []FunctionDeclaration
	GoogleSearch      bool
}

// EncodeBidiClientContentRequest 编码 clientContent 帧（wire[1]：field 1 turns、field 2 turn_complete）
func EncodeBidiClientContentRequest(turns []BidiTurn, turnComplete bool) ([]byte, int, string, error) {
	if len(turns) == 0 && !turnComplete {
		return nil, 0, "", fmt.Errorf("%w: bidi client_content 不能为空", ErrInvalidArgument)
	}
	contents := make([]any, 0, len(turns))
	var bindingParts []string
	for _, turn := range turns {
		parts := make([]any, 0, len(turn.Parts))
		for _, part := range turn.Parts {
			if part.InlineData != nil {
				if strings.TrimSpace(part.InlineData.MIME) == "" || part.InlineData.Empty() {
					return nil, 0, "", fmt.Errorf("%w: inline data 缺少 MIME 或数据", ErrInvalidArgument)
				}
				var encoded string
				if raw := part.InlineData.RawBase64(); raw != nil {
					encoded = string(raw)
				} else {
					encoded = base64.StdEncoding.EncodeToString(part.InlineData.Bytes())
				}
				parts = append(parts, []any{nil, nil, []any{strings.TrimSpace(part.InlineData.MIME), encoded}})
				bindingParts = append(bindingParts, encoded)
				continue
			}
			parts = append(parts, []any{nil, part.Text})
			bindingParts = append(bindingParts, part.Text)
		}
		content := []any{parts}
		if turn.Role != "" {
			content = append(content, turn.Role)
		}
		contents = append(contents, content)
	}
	clientContent := []any{contents}
	if turnComplete {
		clientContent = append(clientContent, int64(1))
	}
	wire := make([]any, 6)
	wire[1] = clientContent
	body, proofAt, err := marshalWAAArray(wire, bidiProofField)
	if err != nil {
		return nil, 0, "", fmt.Errorf("编码 bidi client_content: %w", err)
	}
	return body, proofAt, strings.Join(bindingParts, " "), nil
}

// EncodeBidiContextUpdateRequest 编码 contextUpdate 帧（wire[8]：field 1 工具包装、field 3 系统指令）
func EncodeBidiContextUpdateRequest(update BidiContextUpdate) ([]byte, int, string, error) {
	if update.SystemInstruction == nil && !update.UpdateTools {
		return nil, 0, "", fmt.Errorf("%w: bidi context_update 不能为空", ErrInvalidArgument)
	}
	message := make([]any, 3)
	var bindingParts []string
	if update.SystemInstruction != nil {
		text := clientSystemText(*update.SystemInstruction)
		message[2] = []any{[]any{[]any{nil, text}}}
		if text != "" {
			bindingParts = append(bindingParts, text)
		}
	}
	if update.UpdateTools {
		toWire, _ := buildFunctionNameMap(update.Tools)
		tools, toolParts, err := encodeBidiTools(update.Tools, update.GoogleSearch, toWire)
		if err != nil {
			return nil, 0, "", err
		}
		// 工具包装带有存在位：空包装表示清空，缺省表示不更新
		wrapper := []any{}
		if len(tools) > 0 {
			wrapper = []any{tools}
		}
		message[0] = wrapper
		bindingParts = append(bindingParts, toolParts...)
	}
	wire := make([]any, 9)
	wire[8] = message
	body, proofAt, err := marshalWAAArray(wire, bidiProofField)
	if err != nil {
		return nil, 0, "", fmt.Errorf("编码 bidi context_update: %w", err)
	}
	return body, proofAt, strings.Join(bindingParts, " "), nil
}

// ParseBidiServerPayload 解码一条 WebChannel 业务 payload
func ParseBidiServerPayload(raw json.RawMessage) ([]BidiEvent, error) {
	return parseWebChannelPayload(raw, func(message []json.RawMessage, messageRaw json.RawMessage, _ string) ([]BidiEvent, error) {
		return parseBidiServerMessage(message, messageRaw)
	})
}

// parseWebChannelPayload 解码 WebChannel 业务 payload 的状态帧与 noop、close、stop 标记，其余按外层数组逐条交给 decode
func parseWebChannelPayload(raw json.RawMessage, decode func(message []json.RawMessage, messageRaw json.RawMessage, path string) ([]BidiEvent, error)) ([]BidiEvent, error) {
	if event, matched, err := parseBidiStatusPayload(raw); matched {
		if err != nil {
			return nil, err
		}
		return []BidiEvent{event}, nil
	}
	messages, err := rawArray(raw, "$payload", raw)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	if len(messages) == 1 {
		if marker, markerErr := rawString(messages[0], "$payload[0]", raw); markerErr == nil {
			switch marker {
			case "noop":
				return nil, nil
			case "close":
				return []BidiEvent{{Kind: BidiEventClosed}}, nil
			case "stop":
				return []BidiEvent{{Kind: BidiEventError, Err: fmt.Errorf("bidi WebChannel server sent stop")}}, nil
			}
		}
	}
	events := make([]BidiEvent, 0, len(messages))
	for index, messageRaw := range messages {
		path := fmt.Sprintf("$payload[%d]", index)
		message, err := rawArray(messageRaw, path, raw)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		decoded, err := decode(message, messageRaw, path)
		if err != nil {
			return nil, err
		}
		events = append(events, decoded...)
	}
	return events, nil
}

// bidiStatusHTTP 是 WebChannel 状态帧中 google.rpc.Code 0 至 16 对应的 HTTP 状态
var bidiStatusHTTP = map[int64]int{
	0: http.StatusOK, 1: 499,
	2: http.StatusInternalServerError, 3: http.StatusBadRequest, 4: http.StatusGatewayTimeout, 5: http.StatusNotFound,
	6: http.StatusConflict, 7: http.StatusForbidden, 8: http.StatusTooManyRequests, 9: http.StatusBadRequest,
	10: http.StatusConflict, 11: http.StatusBadRequest, 12: http.StatusNotImplemented, 13: http.StatusInternalServerError,
	14: http.StatusServiceUnavailable, 15: http.StatusInternalServerError, 16: http.StatusUnauthorized,
}

func parseBidiStatusPayload(raw json.RawMessage) (BidiEvent, bool, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return BidiEvent{}, false, nil
	}
	smRaw, matched := root["__sm__"]
	if !matched {
		return BidiEvent{}, false, nil
	}
	var sm map[string]json.RawMessage
	if err := json.Unmarshal(smRaw, &sm); err != nil {
		return BidiEvent{}, true, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$.__sm__", Detail: "期望对象", Raw: cloneRaw(raw),
		}
	}
	statusRaw, exists := sm["status"]
	if !exists {
		return BidiEvent{}, true, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$.__sm__.status", Detail: "缺少状态", Raw: cloneRaw(raw),
		}
	}
	outer, err := rawArray(statusRaw, "$.__sm__.status", raw)
	if err != nil || len(outer) != 1 {
		return BidiEvent{}, true, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$.__sm__.status", Detail: "状态 envelope 无效", Raw: cloneRaw(raw),
		}
	}
	middle, err := rawArray(outer[0], "$.__sm__.status[0]", raw)
	if err != nil || len(middle) != 1 {
		return BidiEvent{}, true, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$.__sm__.status[0]", Detail: "状态 envelope 无效", Raw: cloneRaw(raw),
		}
	}
	status, err := rawArray(middle[0], "$.__sm__.status[0][0]", raw)
	if err != nil || len(status) < 2 {
		return BidiEvent{}, true, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$.__sm__.status[0][0]", Detail: "状态字段不足", Raw: cloneRaw(raw),
		}
	}
	code, err := rawInt64(status[0], "$.__sm__.status[0][0][0]", raw)
	if err != nil {
		return BidiEvent{}, true, withBidiMethod(err)
	}
	_, err = rawString(status[1], "$.__sm__.status[0][0][1]", raw)
	if err != nil {
		return BidiEvent{}, true, withBidiMethod(err)
	}
	statusCode, known := bidiStatusHTTP[code]
	if !known {
		return BidiEvent{}, true, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$.__sm__.status[0][0][0]",
			Detail: fmt.Sprintf("未识别的状态码 %d", code), Raw: cloneRaw(raw),
		}
	}
	if code == 0 {
		return BidiEvent{Kind: BidiEventClosed, Raw: cloneRaw(raw)}, true, nil
	}
	if code == 1 {
		return BidiEvent{Kind: BidiEventGoAway, TimeLeft: "0s", Raw: cloneRaw(raw)}, true, nil
	}
	return BidiEvent{
		Kind: BidiEventError,
		Err:  DecodeRPCError("BidiGenerateContent", statusCode, middle[0]),
		Raw:  cloneRaw(raw),
	}, true, nil
}

// parseBidiServerMessage 解码服务端消息数组，见 docs/protocol.md「Live 与 Robotics WebSocket」
// 槽位：1 setupComplete、2 serverContent、3 toolCall、4 toolCallCancellation、
// 5 usage、6 goAway、7 sessionResumption
func parseBidiServerMessage(message []json.RawMessage, evidence json.RawMessage) ([]BidiEvent, error) {
	events := make([]BidiEvent, 0, 4)
	if setup := rawAt(message, 1); !isJSONNull(setup) {
		if _, err := rawArray(setup, "$message[1]", evidence); err != nil {
			return nil, withBidiMethod(err)
		}
		events = append(events, BidiEvent{Kind: BidiEventSetupComplete})
	}
	if serverContent := rawAt(message, 2); !isJSONNull(serverContent) {
		decoded, err := parseBidiServerContent(serverContent, evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, decoded...)
	}
	if toolCall := rawAt(message, 3); !isJSONNull(toolCall) {
		decoded, err := parseBidiToolCalls(toolCall, evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, decoded...)
	}
	if toolCancellation := rawAt(message, 4); !isJSONNull(toolCancellation) {
		event, err := parseBidiToolCallCancellation(toolCancellation, evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if usage := rawAt(message, 5); !isJSONNull(usage) {
		events = append(events, BidiEvent{Kind: BidiEventUsage, Raw: cloneRaw(usage)})
	}
	if goAway := rawAt(message, 6); !isJSONNull(goAway) {
		event, err := parseBidiGoAway(goAway, evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if resumption := rawAt(message, 7); !isJSONNull(resumption) {
		event, err := parseBidiSessionResumption(resumption, evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if len(events) == 0 && len(message) > 0 {
		events = append(events, BidiEvent{Kind: BidiEventProvider, Raw: cloneRaw(evidence)})
	}
	return events, nil
}

func parseBidiToolCalls(raw json.RawMessage, evidence json.RawMessage) ([]BidiEvent, error) {
	values, err := rawArray(raw, "$message[3]", evidence)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	callsRaw := rawAt(values, 1)
	if isJSONNull(callsRaw) {
		return nil, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$message[3][1]", Detail: "tool call 列表为空", Raw: cloneRaw(raw),
		}
	}
	calls, err := rawArray(callsRaw, "$message[3][1]", evidence)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	if len(calls) == 0 {
		return nil, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$message[3][1]", Detail: "tool call 列表为空", Raw: cloneRaw(callsRaw),
		}
	}
	events := make([]BidiEvent, 0, len(calls))
	for index, callRaw := range calls {
		path := fmt.Sprintf("$message[3][1][%d]", index)
		call, err := decodeFunctionCall(callRaw, path, evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		if strings.TrimSpace(call.ID) == "" {
			return nil, &ProtocolEvidenceError{
				Method: "BidiGenerateContent", Path: path + "[2]", Detail: "tool call 缺少调用 ID", Raw: cloneRaw(callRaw),
			}
		}
		events = append(events, BidiEvent{Kind: BidiEventToolCall, ToolCall: &call})
	}
	return events, nil
}

func parseBidiToolCallCancellation(raw json.RawMessage, evidence json.RawMessage) (BidiEvent, error) {
	values, err := rawArray(raw, "$message[4]", evidence)
	if err != nil {
		return BidiEvent{}, withBidiMethod(err)
	}
	idsRaw := rawAt(values, 0)
	if isJSONNull(idsRaw) {
		return BidiEvent{}, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$message[4][0]", Detail: "tool call cancellation 列表为空", Raw: cloneRaw(raw),
		}
	}
	encodedIDs, err := rawArray(idsRaw, "$message[4][0]", evidence)
	if err != nil {
		return BidiEvent{}, withBidiMethod(err)
	}
	if len(encodedIDs) == 0 {
		return BidiEvent{}, &ProtocolEvidenceError{
			Method: "BidiGenerateContent", Path: "$message[4][0]", Detail: "tool call cancellation 列表为空", Raw: cloneRaw(idsRaw),
		}
	}
	ids := make([]string, 0, len(encodedIDs))
	for index, encoded := range encodedIDs {
		id, err := rawString(encoded, fmt.Sprintf("$message[4][0][%d]", index), evidence)
		if err != nil {
			return BidiEvent{}, withBidiMethod(err)
		}
		if id == "" {
			return BidiEvent{}, &ProtocolEvidenceError{
				Method: "BidiGenerateContent", Path: fmt.Sprintf("$message[4][0][%d]", index),
				Detail: "tool call cancellation ID 为空", Raw: cloneRaw(encoded),
			}
		}
		ids = append(ids, id)
	}
	return BidiEvent{Kind: BidiEventToolCallCancellation, ToolCallIDs: ids}, nil
}

// parseBidiServerContent 解码 serverContent（message[2]）：0 modelTurn、1 turnComplete、
// 2 interrupted、3 grounding、4 generationComplete、5/6/10 input/output/interimTranscription
func parseBidiServerContent(raw json.RawMessage, evidence json.RawMessage) ([]BidiEvent, error) {
	content, err := rawArray(raw, "$message[2]", evidence)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	events := make([]BidiEvent, 0, 6)
	if modelContent := rawAt(content, 0); !isJSONNull(modelContent) {
		decoded, err := parseBidiContent(modelContent, evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, decoded...)
	}
	if groundingRaw := rawAt(content, 3); !isJSONNull(groundingRaw) {
		grounding, err := decodeGroundingMetadata(groundingRaw, "$message[2][3]", evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		if hasGroundingMetadata(grounding) {
			events = append(events, BidiEvent{Kind: BidiEventGrounding, Grounding: &grounding})
		}
	}
	for _, field := range []struct {
		index int
		kind  BidiEventKind
	}{
		{index: 5, kind: BidiEventInputTranscription},
		{index: 6, kind: BidiEventOutputTranscription},
		{index: 10, kind: BidiEventInterimInputTranscription},
	} {
		transcriptionRaw := rawAt(content, field.index)
		if isJSONNull(transcriptionRaw) {
			continue
		}
		transcription, err := parseBidiTranscription(transcriptionRaw, evidence)
		if err != nil {
			return nil, err
		}
		if transcription == (BidiTranscription{}) {
			continue
		}
		events = append(events, BidiEvent{
			Kind: field.kind, Text: transcription.Text, Transcription: &transcription,
		})
	}
	for _, field := range []struct {
		index int
		kind  BidiEventKind
	}{
		{index: 2, kind: BidiEventInterrupted},
		{index: 4, kind: BidiEventGenerationComplete},
		{index: 1, kind: BidiEventTurnComplete},
	} {
		valueRaw := rawAt(content, field.index)
		if isJSONNull(valueRaw) {
			continue
		}
		value, err := rawBool(valueRaw, fmt.Sprintf("$message[2][%d]", field.index), evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		if value {
			events = append(events, BidiEvent{Kind: field.kind})
		}
	}
	if len(events) == 0 {
		events = append(events, BidiEvent{Kind: BidiEventProvider, Raw: cloneRaw(raw)})
	}
	return events, nil
}

func parseBidiContent(raw json.RawMessage, evidence json.RawMessage) ([]BidiEvent, error) {
	content, err := rawArray(raw, "$message[2][0]", evidence)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	partsRaw := rawAt(content, 0)
	if isJSONNull(partsRaw) {
		return nil, nil
	}
	parts, err := rawArray(partsRaw, "$message[2][0][0]", evidence)
	if err != nil {
		return nil, withBidiMethod(err)
	}
	decoder := NewFrameDecoder()
	events := make([]BidiEvent, 0, len(parts))
	for index, partRaw := range parts {
		decoded, err := decoder.decodePart(nil, partRaw, fmt.Sprintf("$message[2][0][0][%d]", index), evidence)
		if err != nil {
			return nil, withBidiMethod(err)
		}
		for _, event := range decoded {
			switch event.Kind {
			case EventText:
				events = append(events, BidiEvent{Kind: BidiEventText, Text: event.Text})
			case EventReasoning:
				if event.InlineData == nil {
					events = append(events, BidiEvent{Kind: BidiEventThought, Text: event.Text})
					continue
				}
				encoded, marshalErr := json.Marshal(event)
				if marshalErr != nil {
					return nil, fmt.Errorf("编码 bidi provider event: %w", marshalErr)
				}
				events = append(events, BidiEvent{Kind: BidiEventProvider, Raw: encoded})
			case EventMedia:
				events = append(events, BidiEvent{Kind: BidiEventMedia, Media: event.InlineData})
			case EventToolCall:
				events = append(events, BidiEvent{Kind: BidiEventToolCall, ToolCall: event.FunctionCall})
			default:
				encoded, marshalErr := json.Marshal(event)
				if marshalErr != nil {
					return nil, fmt.Errorf("编码 bidi provider event: %w", marshalErr)
				}
				events = append(events, BidiEvent{Kind: BidiEventProvider, Raw: encoded})
			}
		}
	}
	return events, nil
}

func parseBidiTranscription(raw json.RawMessage, evidence json.RawMessage) (BidiTranscription, error) {
	values, err := rawArray(raw, "$transcription", evidence)
	if err != nil {
		return BidiTranscription{}, withBidiMethod(err)
	}
	transcription := BidiTranscription{}
	if text := rawAt(values, 0); !isJSONNull(text) {
		transcription.Text, err = rawString(text, "$transcription[0]", evidence)
		if err != nil {
			return BidiTranscription{}, withBidiMethod(err)
		}
	}
	if finished := rawAt(values, 1); !isJSONNull(finished) {
		transcription.Finished, err = rawBool(finished, "$transcription[1]", evidence)
		if err != nil {
			return BidiTranscription{}, withBidiMethod(err)
		}
	}
	if duration := rawAt(values, 2); !isJSONNull(duration) {
		transcription.DurationMS, err = rawInt64(duration, "$transcription[2]", evidence)
		if err != nil {
			return BidiTranscription{}, withBidiMethod(err)
		}
	}
	if language := rawAt(values, 3); !isJSONNull(language) {
		transcription.LanguageCode, err = rawString(language, "$transcription[3]", evidence)
		if err != nil {
			return BidiTranscription{}, withBidiMethod(err)
		}
	}
	return transcription, nil
}

func parseBidiGoAway(raw json.RawMessage, evidence json.RawMessage) (BidiEvent, error) {
	values, err := rawArray(raw, "$message[6]", evidence)
	if err != nil {
		return BidiEvent{}, withBidiMethod(err)
	}
	event := BidiEvent{Kind: BidiEventGoAway, Raw: cloneRaw(raw)}
	if timeLeftRaw := rawAt(values, 0); !isJSONNull(timeLeftRaw) {
		duration, err := decodeTranscriptDuration(timeLeftRaw, "$message[6][0]", evidence)
		if err != nil {
			return BidiEvent{}, withBidiMethod(err)
		}
		event.TimeLeft = formatBidiDuration(duration)
	}
	return event, nil
}

// formatBidiDuration 按 protobuf JSON 规则把 Duration 写成如 "30s"、"0.500s" 的字符串
func formatBidiDuration(duration TranscriptDuration) string {
	sign := ""
	seconds, nanos := duration.Seconds, duration.Nanos
	if seconds < 0 || nanos < 0 {
		sign = "-"
		if seconds < 0 {
			seconds = -seconds
		}
		if nanos < 0 {
			nanos = -nanos
		}
	}
	switch {
	case nanos == 0:
		return fmt.Sprintf("%s%ds", sign, seconds)
	case nanos%1_000_000 == 0:
		return fmt.Sprintf("%s%d.%03ds", sign, seconds, nanos/1_000_000)
	case nanos%1_000 == 0:
		return fmt.Sprintf("%s%d.%06ds", sign, seconds, nanos/1_000)
	}
	return fmt.Sprintf("%s%d.%09ds", sign, seconds, nanos)
}

func hasGroundingMetadata(metadata GroundingMetadata) bool {
	return metadata.SearchEntryPoint != nil || len(metadata.Chunks) > 0 || len(metadata.Supports) > 0 ||
		metadata.DynamicRetrievalScore != nil || len(metadata.WebSearchQueries) > 0 || len(metadata.ImageSearchQueries) > 0 ||
		metadata.MapsWidgetContextToken != "" || len(metadata.URLContext) > 0
}

func parseBidiSessionResumption(raw json.RawMessage, evidence json.RawMessage) (BidiEvent, error) {
	values, err := rawArray(raw, "$message[7]", evidence)
	if err != nil {
		return BidiEvent{}, withBidiMethod(err)
	}
	event := BidiEvent{Kind: BidiEventSessionResumption}
	if token := rawAt(values, 0); !isJSONNull(token) {
		event.SessionToken, err = rawString(token, "$message[7][0]", evidence)
		if err != nil {
			return BidiEvent{}, withBidiMethod(err)
		}
	}
	if resumable := rawAt(values, 1); !isJSONNull(resumable) {
		event.Resumable, err = rawBool(resumable, "$message[7][1]", evidence)
		if err != nil {
			return BidiEvent{}, withBidiMethod(err)
		}
	}
	return event, nil
}

func withBidiMethod(err error) error {
	return withMethod(err, "BidiGenerateContent")
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	return append(json.RawMessage(nil), raw...)
}

// DecodeBidiUsage 解码 Live 上行事件 BidiEventUsage.Raw，兼容 MakerSuite 数组与 Gemini JSON 对象两种格式
func DecodeBidiUsage(raw json.RawMessage) (Usage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Usage{}, false
	}
	if trimmed[0] == '[' {
		usage, ok, err := decodeUsage(trimmed, trimmed)
		return usage, ok && err == nil
	}
	if trimmed[0] != '{' {
		return Usage{}, false
	}
	var metadata struct {
		PromptTokenCount        int64  `json:"promptTokenCount"`
		CandidatesTokenCount    *int64 `json:"candidatesTokenCount"`
		TotalTokenCount         int64  `json:"totalTokenCount"`
		CachedContentTokenCount int64  `json:"cachedContentTokenCount"`
		ThoughtsTokenCount      int64  `json:"thoughtsTokenCount"`
		ToolUsePromptTokenCount int64  `json:"toolUsePromptTokenCount"`
		UsageDetails
	}
	if err := json.Unmarshal(trimmed, &metadata); err != nil {
		return Usage{}, false
	}
	if metadata.PromptTokenCount == 0 && metadata.TotalTokenCount == 0 {
		return Usage{}, false
	}
	usage := Usage{
		InputTokens: metadata.PromptTokenCount, CachedTokens: metadata.CachedContentTokenCount,
		ReasoningTokens: metadata.ThoughtsTokenCount, ToolTokens: metadata.ToolUsePromptTokenCount,
		TotalTokens: metadata.TotalTokenCount,
	}
	if metadata.CandidatesTokenCount != nil {
		usage.OutputTokens = *metadata.CandidatesTokenCount
	} else if usage.TotalTokens > 0 {
		usage.OutputTokens = max(0, usage.TotalTokens-usage.InputTokens-usage.ReasoningTokens-usage.ToolTokens)
	}
	if details := metadata.UsageDetails; details.present() {
		usage.Details = &details
	}
	return usage, true
}
