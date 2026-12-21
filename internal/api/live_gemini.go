package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/resample"
	"github.com/gorilla/websocket"
)

// geminiLiveCloseReasonLimit 是 WebSocket 关闭帧原因的最大字节数，控制帧载荷上限 125 字节减去 2 字节关闭码
const geminiLiveCloseReasonLimit = 123

// geminiInt64 按 proto3 JSON 读取 64 位整数，数字与带引号的数字字符串都接受
type geminiInt64 int64

func (value *geminiInt64) UnmarshalJSON(data []byte) error {
	text := strings.Trim(string(data), `"`)
	if text == "null" {
		return nil
	}
	parsed, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid integer %s", data)
	}
	*value = geminiInt64(parsed)
	return nil
}

// geminiLiveClientMessage 是标准 BidiGenerateContent 的客户端消息，只有一个字段非空
type geminiLiveClientMessage struct {
	Setup         *geminiLiveSetup `json:"setup"`
	ClientContent *struct {
		Turns        []geminiContent `json:"turns"`
		TurnComplete bool            `json:"turnComplete"`
	} `json:"clientContent"`
	RealtimeInput *struct {
		Audio          *geminiBlobPart  `json:"audio"`
		Video          *geminiBlobPart  `json:"video"`
		MediaChunks    []geminiBlobPart `json:"mediaChunks"`
		Text           *string          `json:"text"`
		AudioStreamEnd bool             `json:"audioStreamEnd"`
		ActivityStart  json.RawMessage  `json:"activityStart"`
		ActivityEnd    json.RawMessage  `json:"activityEnd"`
	} `json:"realtimeInput"`
	ToolResponse *struct {
		FunctionResponses []struct {
			ID           string          `json:"id"`
			Name         string          `json:"name"`
			Response     json.RawMessage `json:"response"`
			WillContinue bool            `json:"willContinue"`
		} `json:"functionResponses"`
	} `json:"toolResponse"`
	ContextUpdate *struct {
		SystemInstruction *geminiContent `json:"systemInstruction"`
		Tools             *struct {
			Tools []map[string]json.RawMessage `json:"tools"`
		} `json:"tools"`
	} `json:"contextUpdate"`
}

// geminiLiveSetup 是标准 BidiGenerateContent 的 setup 消息，只含本服务读取的字段
type geminiLiveSetup struct {
	Model            string `json:"model"`
	GenerationConfig struct {
		ResponseModalities []string `json:"responseModalities"`
		MediaResolution    string   `json:"mediaResolution"`
		SpeechConfig       *struct {
			VoiceConfig *struct {
				geminiVoiceConfig
				ReplicatedVoiceConfig json.RawMessage `json:"replicatedVoiceConfig"`
			} `json:"voiceConfig"`
			LanguageCode string `json:"languageCode"`
		} `json:"speechConfig"`
		ThinkingConfig *struct {
			IncludeThoughts bool   `json:"includeThoughts"`
			ThinkingLevel   string `json:"thinkingLevel"`
		} `json:"thinkingConfig"`
		EnableAffectiveDialog bool `json:"enableAffectiveDialog"`
		TranslationConfig     *struct {
			TargetLanguageCode string `json:"targetLanguageCode"`
			EchoTargetLanguage bool   `json:"echoTargetLanguage"`
		} `json:"translationConfig"`
	} `json:"generationConfig"`
	SystemInstruction   *geminiContent               `json:"systemInstruction"`
	Tools               []map[string]json.RawMessage `json:"tools"`
	RealtimeInputConfig *struct {
		TurnCoverage                      string          `json:"turnCoverage"`
		AutomaticActivityDetection        json.RawMessage `json:"automaticActivityDetection"`
		ActivityHandling                  string          `json:"activityHandling"`
		InterimTranscriptTimestampEnabled bool            `json:"interimTranscriptTimestampEnabled"`
	} `json:"realtimeInputConfig"`
	SessionResumption *struct {
		Handle string `json:"handle"`
	} `json:"sessionResumption"`
	ContextWindowCompression *struct {
		TriggerTokens geminiInt64 `json:"triggerTokens"`
		SlidingWindow *struct {
			TargetTokens geminiInt64 `json:"targetTokens"`
		} `json:"slidingWindow"`
	} `json:"contextWindowCompression"`
	InputAudioTranscription  *geminiLiveTranscription `json:"inputAudioTranscription"`
	OutputAudioTranscription *geminiLiveTranscription `json:"outputAudioTranscription"`
	Proactivity              *struct {
		ProactiveAudio bool `json:"proactiveAudio"`
		ProactiveVideo bool `json:"proactiveVideo"`
	} `json:"proactivity"`
}

// geminiLiveTranscription 是 inputAudioTranscription 与 outputAudioTranscription，对象存在即表示请求转写
type geminiLiveTranscription struct {
	LanguageCodes    []string `json:"languageCodes"`
	CustomVocabulary []string `json:"customVocabulary"`
	Mode             string   `json:"mode"`
	SourceText       string   `json:"sourceText"`
	WordTimestamp    bool     `json:"wordTimestamp"`
	Diarization      bool     `json:"diarization"`
}

type geminiLiveAutomaticActivityDetection struct {
	Disabled                 bool         `json:"disabled"`
	StartOfSpeechSensitivity string       `json:"startOfSpeechSensitivity"`
	PrefixPaddingMS          *geminiInt64 `json:"prefixPaddingMs"`
	EndOfSpeechSensitivity   string       `json:"endOfSpeechSensitivity"`
	SilenceDurationMS        *geminiInt64 `json:"silenceDurationMs"`
}

type geminiLiveFunction struct {
	Name                 string          `json:"name"`
	Description          string          `json:"description"`
	Parameters           json.RawMessage `json:"parameters"`
	ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
	Behavior             string          `json:"behavior"`
}

// geminiLiveOutput 是 setup 中请求输出的可选服务端消息
type geminiLiveOutput struct {
	inputTranscription  bool
	outputTranscription bool
	sessionResumption   bool
	includeThoughts     bool
	// contextCompression 表示 setup 带了 contextWindowCompression（含空对象），上游到达时长上限后由服务重建会话
	contextCompression bool
}

// 标准 BidiGenerateContent 枚举名映射：前三张转为 /v1/live setup 字符串，后两张转为上游活动检测敏感度枚举号
var (
	geminiLiveMediaResolutions = map[string]string{"MEDIA_RESOLUTION_UNSPECIFIED": "", "MEDIA_RESOLUTION_LOW": "low", "MEDIA_RESOLUTION_MEDIUM": "medium", "MEDIA_RESOLUTION_HIGH": "high"}
	geminiLiveTurnCoverages    = map[string]string{
		"": "", "TURN_COVERAGE_UNSPECIFIED": "", "TURN_INCLUDES_ONLY_ACTIVITY": "only_activity",
		"TURN_INCLUDES_ALL_INPUT": "all_input", "TURN_INCLUDES_AUDIO_ACTIVITY_AND_ALL_VIDEO": "audio_activity_and_all_video",
	}
	geminiLiveActivityHandlings = map[string]string{
		"": "", "ACTIVITY_HANDLING_UNSPECIFIED": "", "START_OF_ACTIVITY_INTERRUPTS": "start_of_activity_interrupts",
		"NO_INTERRUPTION": "no_interruption",
	}
	geminiLiveStartSensitivities = map[string]int64{
		"": 0, "START_SENSITIVITY_UNSPECIFIED": 0, "START_SENSITIVITY_HIGH": 1, "START_SENSITIVITY_LOW": 2,
	}
	geminiLiveEndSensitivities = map[string]int64{
		"": 0, "END_SENSITIVITY_UNSPECIFIED": 0, "END_SENSITIVITY_HIGH": 1, "END_SENSITIVITY_LOW": 2,
	}
)

func (s *server) handleGeminiLiveStandard(w http.ResponseWriter, r *http.Request) {
	service, ok := s.service.(aistudio.BidiService)
	if !ok {
		writeGeminiError(w, http.StatusNotImplemented, "UNIMPLEMENTED", "bidi service is unavailable")
		return
	}
	connection, err := bidiUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	connection.SetReadLimit(bidiMaxClientFrame)
	_ = connection.SetReadDeadline(time.Now().Add(bidiSetupTimeout))
	_, frame, err := connection.ReadMessage()
	if err != nil {
		if errors.Is(err, websocket.ErrReadLimit) {
			closeBidiTooBig(connection)
			return
		}
		_ = connection.Close()
		return
	}
	request, output, err := geminiLiveRequest(frame)
	if err != nil {
		SetAccessLogError(r.Context(), err)
		if closeGeminiLive(connection, err) == nil {
			_ = connection.SetReadDeadline(time.Now().Add(bidiCloseHandshakeTimeout))
			for {
				if _, _, readErr := connection.ReadMessage(); readErr != nil {
					break
				}
			}
		}
		_ = connection.Close()
		return
	}
	_ = connection.SetReadDeadline(time.Time{})
	startedAt := time.Now()
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	clientMessages := make(chan bidiClientMessage, 8)
	readerDone := make(chan struct{})
	go readGeminiLiveMessages(ctx, cancel, connection, clientMessages, readerDone)
	// Interactions Live 模型的会话恢复 handle 是本服务保存的对话，以它重建会话
	var session liveUpstream
	resumed := s.liveInteractions.get(request.SessionToken)
	var opened *aistudio.BidiSession
	autoReconnect := output.contextCompression
	if resumed != nil && resumed.request.Model == request.Model {
		request.SessionToken = ""
		var relay *liveRelay
		if relay, err = newLiveRelay(ctx, openLiveUpstream(service), request, resumed, output.sessionResumption, autoReconnect); err == nil {
			session = relay
		}
	} else {
		opened, err = service.OpenBidi(ctx, request)
	}
	if err != nil {
		if clientErr := bidiClientError(ctx); clientErr != nil {
			err = clientErr
		}
		SetAccessLogError(r.Context(), err)
		waitClose := closeGeminiLive(connection, err) == nil
		finishBidiSession(r, cancel, connection, nil, waitClose, readerDone, nil)
		return
	}
	if opened != nil {
		if opened.IsTranscription() {
			output.inputTranscription = true
		}
		var newSaveTo func() *liveInteraction
		if output.sessionResumption {
			newSaveTo = func() *liveInteraction {
				entry := &liveInteraction{id: newID("live"), request: request, created: time.Now()}
				s.liveInteractions.add(entry)
				return entry
			}
		}
		session = wrapLiveRelay(ctx, service, request, opened, newSaveTo, autoReconnect)
	}
	meter := newLiveMeter(time.Now())
	writerDone := make(chan bool, 1)
	senderDone := make(chan struct{})
	go s.writeGeminiLiveEvents(ctx, connection, r, session.Events(), startedAt, output, meter, writerDone)
	go sendBidiClientMessages(
		ctx, cancel, session, map[string]bool{"text": true, "audio": true, "image": true}, len(request.Tools) > 0, clientMessages, meter, senderDone,
	)
	waitClose := <-writerDone
	meter.apply(r.Context())
	finishBidiSession(r, cancel, connection, session.Close, waitClose, readerDone, senderDone)
}

// geminiLiveRequest 解码首帧 setup，返回会话请求与请求输出的可选消息
func geminiLiveRequest(frame []byte) (aistudio.BidiRequest, geminiLiveOutput, error) {
	var message geminiLiveClientMessage
	if err := geminiLiveDecode(frame, &message); err != nil {
		return aistudio.BidiRequest{}, geminiLiveOutput{}, err
	}
	if message.Setup == nil {
		return aistudio.BidiRequest{}, geminiLiveOutput{}, fmt.Errorf("%w: 首帧必须是 setup 消息", aistudio.ErrInvalidArgument)
	}
	setup, err := geminiLiveBidiSetup(*message.Setup)
	if err != nil {
		return aistudio.BidiRequest{}, geminiLiveOutput{}, err
	}
	request, _, err := bidiRequestFromSetup(aistudio.BidiModeLive, setup)
	output := geminiLiveOutput{
		inputTranscription: message.Setup.InputAudioTranscription != nil, outputTranscription: message.Setup.OutputAudioTranscription != nil,
		sessionResumption: message.Setup.SessionResumption != nil, contextCompression: message.Setup.ContextWindowCompression != nil,
		includeThoughts: message.Setup.GenerationConfig.ThinkingConfig != nil && message.Setup.GenerationConfig.ThinkingConfig.IncludeThoughts,
	}
	return request, output, err
}

// geminiLiveDecode 按 proto3 JSON 规则把客户端帧解码到 target，字段名接受下划线与驼峰两种写法
func geminiLiveDecode(frame []byte, target any) error {
	camel, err := geminiCamelKeys(frame)
	if err == nil {
		err = json.Unmarshal(camel, target)
	}
	if err != nil {
		return fmt.Errorf("%w: 客户端消息无效: %v", aistudio.ErrInvalidArgument, err)
	}
	return nil
}

// geminiLiveBidiSetup 把标准 setup 换成 /v1/live 的 setup，AI Studio 的 Live 不提供的设置返回参数错误
func geminiLiveBidiSetup(setup geminiLiveSetup) (bidiClientSetup, error) {
	config := setup.GenerationConfig
	converted := bidiClientSetup{
		Type: "setup", Model: strings.TrimPrefix(setup.Model, "models/"), InputModalities: []string{"text", "audio", "image"},
		AffectiveDialog: config.EnableAffectiveDialog,
	}
	if len(config.ResponseModalities) > 0 {
		for _, modality := range config.ResponseModalities {
			converted.OutputModalities = append(converted.OutputModalities, strings.ToLower(modality))
		}
	}
	converted.MediaResolution = geminiLiveEnum(geminiLiveMediaResolutions, config.MediaResolution)
	if config.ThinkingConfig != nil && config.ThinkingConfig.ThinkingLevel != "THINKING_LEVEL_UNSPECIFIED" {
		converted.ThinkingLevel = strings.ToLower(config.ThinkingConfig.ThinkingLevel)
	}
	if translation := config.TranslationConfig; translation != nil {
		converted.Translation = &aistudio.BidiTranslationConfig{TargetLanguageCode: translation.TargetLanguageCode, EchoTargetLanguage: translation.EchoTargetLanguage}
	}
	if speech := config.SpeechConfig; speech != nil {
		if config.TranslationConfig == nil {
			converted.LanguageCode = speech.LanguageCode
		}
		if voice := speech.VoiceConfig; voice != nil {
			if rawJSONConfigured(voice.ReplicatedVoiceConfig) {
				return bidiClientSetup{}, fmt.Errorf("%w: Live 不支持 %s（%s）", aistudio.ErrInvalidArgument, "speechConfig.voiceConfig.replicatedVoiceConfig", "只有预置音色")
			}
			name, custom := voice.voices()
			converted.Voice = cmp.Or(name, custom)
		}
	}
	var err error
	if converted.SystemInstruction, err = geminiLiveText(setup.SystemInstruction); err != nil {
		return bidiClientSetup{}, err
	}
	if converted.Tools, converted.GoogleSearch, err = geminiLiveTools(setup.Tools); err != nil {
		return bidiClientSetup{}, err
	}
	if input := setup.RealtimeInputConfig; input != nil {
		if rawJSONConfigured(input.AutomaticActivityDetection) {
			aad, err := geminiLiveAAD(input.AutomaticActivityDetection)
			if err != nil {
				return bidiClientSetup{}, err
			}
			converted.AutomaticActivityDetection = aad
		}
		if input.ActivityHandling != "" && input.ActivityHandling != "ACTIVITY_HANDLING_UNSPECIFIED" {
			converted.ActivityHandling = geminiLiveEnum(geminiLiveActivityHandlings, input.ActivityHandling)
		}
		converted.TurnCoverage = geminiLiveEnum(geminiLiveTurnCoverages, input.TurnCoverage)
		converted.InterimTranscriptTimestampEnabled = input.InterimTranscriptTimestampEnabled
	}
	if setup.SessionResumption != nil {
		converted.SessionResumption = true
		converted.SessionToken = setup.SessionResumption.Handle
	}
	if compression := setup.ContextWindowCompression; compression != nil {
		window := aistudio.BidiContextWindow{TriggerTokens: int64(compression.TriggerTokens)}
		if compression.SlidingWindow != nil {
			window.TargetTokens = int64(compression.SlidingWindow.TargetTokens)
		}
		if window != (aistudio.BidiContextWindow{}) {
			converted.ContextWindow = &window
		}
	}
	if transcription := setup.InputAudioTranscription; transcription != nil {
		smart := strings.EqualFold(transcription.Mode, "SMART")
		if len(transcription.LanguageCodes) > 0 || len(transcription.CustomVocabulary) > 0 || smart ||
			transcription.SourceText != "" || transcription.WordTimestamp || transcription.Diarization {
			converted.Transcription = &aistudio.BidiTranscriptionConfig{
				LanguageCodes: transcription.LanguageCodes, CustomVocabulary: transcription.CustomVocabulary,
				Smart: smart, SourceText: transcription.SourceText,
				WordTimestamps: transcription.WordTimestamp, SpeakerLabels: transcription.Diarization,
			}
		}
	}
	if proactivity := setup.Proactivity; proactivity != nil {
		converted.ProactiveAudio, converted.ProactiveVideo = proactivity.ProactiveAudio, proactivity.ProactiveVideo
	}
	return converted, nil
}

// geminiLiveAAD 解码标准 setup 的 automaticActivityDetection，枚举名不认识时返回参数错误
func geminiLiveAAD(raw json.RawMessage) (*aistudio.BidiAutomaticActivityDetection, error) {
	var parsed geminiLiveAutomaticActivityDetection
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%w: automaticActivityDetection 无效: %v", aistudio.ErrInvalidArgument, err)
	}
	startSens, ok := geminiLiveStartSensitivities[parsed.StartOfSpeechSensitivity]
	if !ok {
		return nil, fmt.Errorf("%w: startOfSpeechSensitivity %q 无效", aistudio.ErrInvalidArgument, parsed.StartOfSpeechSensitivity)
	}
	endSens, ok := geminiLiveEndSensitivities[parsed.EndOfSpeechSensitivity]
	if !ok {
		return nil, fmt.Errorf("%w: endOfSpeechSensitivity %q 无效", aistudio.ErrInvalidArgument, parsed.EndOfSpeechSensitivity)
	}
	aad := &aistudio.BidiAutomaticActivityDetection{
		Disabled:                 parsed.Disabled,
		StartOfSpeechSensitivity: startSens,
		EndOfSpeechSensitivity:   endSens,
	}
	if parsed.PrefixPaddingMS != nil {
		value := int64(*parsed.PrefixPaddingMS)
		aad.PrefixPaddingMS = &value
	}
	if parsed.SilenceDurationMS != nil {
		value := int64(*parsed.SilenceDurationMS)
		aad.SilenceDurationMS = &value
	}
	return aad, nil
}

// geminiLiveEnum 返回标准枚举名对应的 /v1/live 取值，没有对应时返回小写的原名，由 setup 校验报告
func geminiLiveEnum(values map[string]string, name string) string {
	if value, ok := values[name]; ok {
		return value
	}
	return strings.ToLower(name)
}

// geminiLiveText 把指令 Content 中的文本 part 以换行连接，遇到非文本 part 返回参数错误
func geminiLiveText(content *geminiContent) (string, error) {
	if content == nil {
		return "", nil
	}
	texts := make([]string, 0, len(content.Parts))
	for _, part := range content.Parts {
		if part.Text == nil || geminiLiveHasOtherPart(part) || part.InlineData != nil {
			return "", fmt.Errorf("%w: Live 的指令只支持文本 part", aistudio.ErrInvalidArgument)
		}
		texts = append(texts, *part.Text)
	}
	return strings.Join(texts, "\n"), nil
}

// geminiLiveTurnParts 取出 clientContent 对话轮中的文本与 inlineData part，其余 part 返回参数错误
func geminiLiveTurnParts(content geminiContent) ([]aistudio.Part, error) {
	parts := make([]aistudio.Part, 0, len(content.Parts))
	for _, part := range content.Parts {
		if geminiLiveHasOtherPart(part) || (part.Text == nil) == (part.InlineData == nil) {
			return nil, fmt.Errorf("%w: Live 的对话轮只支持文本与 inlineData part", aistudio.ErrInvalidArgument)
		}
		if part.Text != nil {
			parts = append(parts, aistudio.Part{Text: *part.Text})
			continue
		}
		mimeType := strings.TrimSpace(part.InlineData.MIMEType)
		_, _, mimeErr := mime.ParseMediaType(mimeType)
		rawBytes, rawErr := part.InlineData.Data.stringBytes()
		var data []byte
		var decodeErr error
		if rawErr != nil {
			decodeErr = rawErr
		} else {
			data, decodeErr = decodeBase64Bytes(rawBytes)
		}
		if mimeErr != nil || decodeErr != nil || len(data) == 0 {
			return nil, fmt.Errorf("%w: inline data 缺少 MIME 或数据", aistudio.ErrInvalidArgument)
		}
		parts = append(parts, aistudio.Part{InlineData: &aistudio.Blob{MIME: mimeType, Data: data}})
	}
	return parts, nil
}

func geminiLiveHasOtherPart(part geminiPart) bool {
	return part.FileData != nil || part.FunctionCall != nil || part.FunctionResponse != nil ||
		part.ExecutableCode != nil || part.CodeExecutionResult != nil || part.ToolCall != nil || part.ToolResponse != nil
}

// geminiLiveTools 取出标准 tools 中的函数声明与 googleSearch，其余工具返回参数错误，函数声明为空时返回空切片
func geminiLiveTools(tools []map[string]json.RawMessage) ([]aistudio.FunctionDeclaration, bool, error) {
	functions := []aistudio.FunctionDeclaration{}
	search := false
	for _, tool := range tools {
		for name, raw := range tool {
			if !rawJSONConfigured(raw) {
				continue
			}
			switch name {
			case "functionDeclarations":
				var declarations []geminiLiveFunction
				if err := json.Unmarshal(raw, &declarations); err != nil {
					return nil, false, fmt.Errorf("%w: functionDeclarations 无效: %v", aistudio.ErrInvalidArgument, err)
				}
				for _, declaration := range declarations {
					var parameters json.RawMessage
					if rawJSONConfigured(declaration.ParametersJSONSchema) {
						parameters = declaration.ParametersJSONSchema
					} else if rawJSONConfigured(declaration.Parameters) {
						parameters = declaration.Parameters
					}
					functions = append(functions, aistudio.FunctionDeclaration{
						Name: declaration.Name, Description: declaration.Description, Parameters: parameters, Behavior: declaration.Behavior,
					})
				}
			case "googleSearch":
				search = true
			default:
				return nil, false, fmt.Errorf("%w: Live 只支持 functionDeclarations 与 googleSearch 工具，不支持 %s", aistudio.ErrInvalidArgument, name)
			}
		}
	}
	return functions, search, nil
}

// readGeminiLiveMessages 读取 setup 之后的标准客户端帧并转为 /v1/live 消息发给发送协程
// 解码失败时以 bidiClientCause 取消会话；失败或会话取消后持续读空连接直到完成关闭握手
func readGeminiLiveMessages(
	ctx context.Context,
	cancel context.CancelCauseFunc,
	connection *websocket.Conn,
	messages chan<- bidiClientMessage,
	done chan<- struct{},
) {
	defer close(done)
	defer close(messages)
	defer cancel(nil)
	for {
		_, frame, err := connection.ReadMessage()
		if err != nil {
			if errors.Is(err, websocket.ErrReadLimit) {
				closeBidiTooBig(connection)
			}
			return
		}
		converted, err := geminiLiveMessages(frame)
		if err != nil {
			cancel(bidiClientCause{err: err})
			for {
				if _, _, readErr := connection.ReadMessage(); readErr != nil {
					return
				}
			}
		}
		for _, message := range converted {
			select {
			case messages <- message:
			case <-ctx.Done():
				for {
					if _, _, readErr := connection.ReadMessage(); readErr != nil {
						return
					}
				}
			}
		}
	}
}

// geminiLiveMessages 把一条标准客户端消息换成按顺序发送的 /v1/live 消息
func geminiLiveMessages(frame []byte) ([]bidiClientMessage, error) {
	var message geminiLiveClientMessage
	if err := geminiLiveDecode(frame, &message); err != nil {
		return nil, err
	}
	switch {
	case message.Setup != nil:
		return nil, fmt.Errorf("%w: setup 只能是首帧", aistudio.ErrInvalidArgument)
	case message.ClientContent != nil:
		turns := make([]aistudio.BidiTurn, 0, len(message.ClientContent.Turns))
		for _, turn := range message.ClientContent.Turns {
			parts, err := geminiLiveTurnParts(turn)
			if err != nil {
				return nil, err
			}
			turns = append(turns, aistudio.BidiTurn{Role: turn.Role, Parts: parts})
		}
		return []bidiClientMessage{{Type: "client_content", Turns: turns, TurnComplete: message.ClientContent.TurnComplete}}, nil
	case message.RealtimeInput != nil:
		input := message.RealtimeInput
		var converted []bidiClientMessage
		if rawJSONConfigured(input.ActivityStart) {
			converted = append(converted, bidiClientMessage{Type: "activity_start"})
		}
		blobs := append([]geminiBlobPart(nil), input.MediaChunks...)
		for _, blob := range []*geminiBlobPart{input.Audio, input.Video} {
			if blob != nil {
				blobs = append(blobs, *blob)
			}
		}
		for _, blob := range blobs {
			media, err := geminiLiveMedia(blob)
			if err != nil {
				return nil, err
			}
			converted = append(converted, media)
		}
		if input.Text != nil {
			converted = append(converted, bidiClientMessage{Type: "text", Text: *input.Text})
		}
		if input.AudioStreamEnd {
			converted = append(converted, bidiClientMessage{Type: "media_end"})
		}
		if rawJSONConfigured(input.ActivityEnd) {
			converted = append(converted, bidiClientMessage{Type: "activity_end"})
		}
		return converted, nil
	case message.ToolResponse != nil:
		results := make([]aistudio.FunctionResult, 0, len(message.ToolResponse.FunctionResponses))
		for _, response := range message.ToolResponse.FunctionResponses {
			content := response.Response
			if len(content) == 0 {
				content = json.RawMessage("{}")
			}
			results = append(results, aistudio.FunctionResult{ID: response.ID, Name: response.Name, Content: content, WillContinue: response.WillContinue})
		}
		return []bidiClientMessage{{Type: "tool_response", ToolResponses: results}}, nil
	case message.ContextUpdate != nil:
		update := bidiClientMessage{Type: "context_update"}
		if message.ContextUpdate.SystemInstruction != nil {
			text, err := geminiLiveText(message.ContextUpdate.SystemInstruction)
			if err != nil {
				return nil, err
			}
			update.SystemInstruction = &text
		}
		if message.ContextUpdate.Tools != nil {
			functions, search, err := geminiLiveTools(message.ContextUpdate.Tools.Tools)
			if err != nil {
				return nil, err
			}
			update.Tools, update.GoogleSearch = &functions, &search
		}
		return []bidiClientMessage{update}, nil
	}
	return nil, fmt.Errorf("%w: 客户端消息需要含 setup、clientContent、realtimeInput、toolResponse 或 contextUpdate", aistudio.ErrInvalidArgument)
}

// geminiLiveAudioRate 是 /v1/live 输入音频的目标采样率（Hz）
const geminiLiveAudioRate = 16000

// normalizeLiveAudioPCM 把单声道 audio/pcm 按可选 rate 参数重采样到 16 kHz，供标准 Live 与 /v1/live 共用
func normalizeLiveAudioPCM(mimeType string, data []byte) ([]byte, error) {
	mediaType, parameters, err := mime.ParseMediaType(mimeType)
	if err != nil || mediaType != "audio/pcm" {
		return nil, fmt.Errorf("%w: realtimeInput 的媒体需要 mimeType 与 base64 data", aistudio.ErrInvalidArgument)
	}
	rate := geminiLiveAudioRate
	if value := parameters["rate"]; value != "" {
		rate, err = strconv.Atoi(value)
	}
	if err != nil || rate < minAudioSampleRate || rate > maxAudioSampleRate {
		return nil, fmt.Errorf("%w: audio/pcm sample rate must be between %d and %d", aistudio.ErrInvalidArgument, minAudioSampleRate, maxAudioSampleRate)
	}
	if rate != geminiLiveAudioRate {
		data = resample.PCM(data, 1, rate, geminiLiveAudioRate)
	}
	return data, nil
}

// geminiLiveMedia 把标准 realtimeInput 的媒体换成 /v1/live 的音频或图像消息，PNG 与 WebP 图片转成 JPEG
func geminiLiveMedia(blob geminiBlobPart) (bidiClientMessage, error) {
	mediaType, _, err := mime.ParseMediaType(blob.MIMEType)
	rawBytes, rawErr := blob.Data.stringBytes()
	var data []byte
	var decodeErr error
	if rawErr != nil {
		decodeErr = rawErr
	} else {
		data, decodeErr = decodeBase64Bytes(rawBytes)
	}
	if err != nil || decodeErr != nil || len(data) == 0 {
		return bidiClientMessage{}, fmt.Errorf("%w: realtimeInput 的媒体需要 mimeType 与 base64 data", aistudio.ErrInvalidArgument)
	}
	switch mediaType {
	case "audio/pcm":
		return bidiClientMessage{Type: "audio", MIMEType: blob.MIMEType, Data: data}, nil
	case "image/jpeg":
		return bidiClientMessage{Type: "image", MIMEType: mediaType, Data: data}, nil
	case "image/png", "image/webp":
		if decoded, err := decodeImage(data); err == nil {
			var encoded bytes.Buffer
			if err := jpeg.Encode(&encoded, decoded, &jpeg.Options{Quality: 92}); err == nil {
				return bidiClientMessage{Type: "image", MIMEType: "image/jpeg", Data: encoded.Bytes()}, nil
			}
		}
	}
	return bidiClientMessage{}, fmt.Errorf("%w: realtimeInput 的媒体必须是 audio/pcm 或 JPEG、PNG、WebP 图片", aistudio.ErrInvalidArgument)
}

func (s *server) writeGeminiLiveEvents(
	ctx context.Context,
	connection *websocket.Conn,
	r *http.Request,
	events <-chan aistudio.BidiEvent,
	startedAt time.Time,
	output geminiLiveOutput,
	meter *liveMeter,
	done chan<- bool,
) {
	waitClose := false
	defer func() { done <- waitClose }()
	closeWith := func(err error) {
		if err != nil {
			SetAccessLogError(r.Context(), err)
		}
		waitClose = closeGeminiLive(connection, err) == nil
	}
	first := true
	for {
		select {
		case event, ok := <-events:
			if err := bidiClientError(ctx); err != nil {
				closeWith(err)
				return
			}
			if !ok {
				if ctx.Err() == nil {
					closeWith(nil)
				}
				return
			}
			if first {
				SetAccessLogFirstEvent(r.Context(), time.Since(startedAt), 0)
				first = false
			}
			if event.Err != nil {
				closeWith(event.Err)
				return
			}
			if event.Kind == aistudio.BidiEventClosed {
				closeWith(nil)
				return
			}
			switch event.Kind {
			case aistudio.BidiEventUsage:
				meter.recordUsage(event.Raw)
				continue
			case aistudio.BidiEventTurnComplete:
				meter.endTurn()
			}
			message, ok := geminiLiveEventMessage(event, output)
			if !ok {
				continue
			}
			payload, err := json.Marshal(officialOrder("gemini", message))
			if err == nil {
				err = connection.SetWriteDeadline(time.Now().Add(bidiWriteTimeout))
			}
			if err == nil {
				err = connection.WriteMessage(websocket.BinaryMessage, payload)
			}
			if err != nil {
				return
			}
			if event.Kind == aistudio.BidiEventGoAway && event.TimeLeft == "0s" {
				closeWith(nil)
				return
			}
		case <-ctx.Done():
			if err := bidiClientError(ctx); err != nil {
				closeWith(err)
			}
			return
		}
	}
}

// geminiLiveEventMessage 把会话事件换成标准服务端消息，没有对应消息或客户端没有请求时返回 false
func geminiLiveEventMessage(event aistudio.BidiEvent, output geminiLiveOutput) (map[string]any, bool) {
	content := func(fields map[string]any) (map[string]any, bool) {
		return map[string]any{"serverContent": fields}, true
	}
	transcript := func() map[string]any {
		fields := map[string]any{"text": event.Text}
		if transcription := event.Transcription; transcription != nil {
			if transcription.Finished {
				fields["finished"] = true
			}
			if transcription.LanguageCode != "" {
				fields["languageCode"] = transcription.LanguageCode
			}
		}
		return fields
	}
	modelTurn := func(part map[string]any) (map[string]any, bool) {
		return content(map[string]any{"modelTurn": map[string]any{"parts": []any{part}}})
	}
	switch event.Kind {
	case aistudio.BidiEventSetupComplete:
		return map[string]any{"setupComplete": map[string]any{}}, true
	case aistudio.BidiEventText:
		return modelTurn(map[string]any{"text": event.Text})
	case aistudio.BidiEventThought:
		if output.includeThoughts {
			return modelTurn(map[string]any{"text": event.Text, "thought": true})
		}
	case aistudio.BidiEventMedia:
		return modelTurn(map[string]any{"inlineData": map[string]any{"mimeType": event.Media.MIME, "data": event.Media.Data}})
	case aistudio.BidiEventGrounding:
		if event.Grounding != nil {
			if grounding := geminiGroundingMetadata(*event.Grounding); len(grounding) > 0 {
				return content(map[string]any{"groundingMetadata": grounding})
			}
		}
	case aistudio.BidiEventInputTranscription:
		if output.inputTranscription {
			return content(map[string]any{"inputTranscription": transcript()})
		}
	case aistudio.BidiEventInterimInputTranscription:
		if output.inputTranscription {
			return content(map[string]any{"interimInputTranscription": transcript()})
		}
	case aistudio.BidiEventOutputTranscription:
		if output.outputTranscription {
			return content(map[string]any{"outputTranscription": transcript()})
		}
	case aistudio.BidiEventGenerationComplete:
		return content(map[string]any{"generationComplete": true})
	case aistudio.BidiEventTurnComplete:
		return content(map[string]any{"turnComplete": true})
	case aistudio.BidiEventInterrupted:
		return content(map[string]any{"interrupted": true})
	case aistudio.BidiEventToolCall:
		call := event.ToolCall
		return map[string]any{"toolCall": map[string]any{"functionCalls": []any{map[string]any{"id": call.ID, "name": call.Name, "args": call.Arguments}}}}, true
	case aistudio.BidiEventToolCallCancellation:
		return map[string]any{"toolCallCancellation": map[string]any{"ids": event.ToolCallIDs}}, true
	case aistudio.BidiEventGoAway:
		fields := map[string]any{}
		if event.TimeLeft != "" {
			fields["timeLeft"] = event.TimeLeft
		}
		return map[string]any{"goAway": fields}, true
	case aistudio.BidiEventSessionResumption:
		if output.sessionResumption {
			return map[string]any{"sessionResumptionUpdate": map[string]any{"newHandle": event.SessionToken, "resumable": event.Resumable}}, true
		}
	}
	return nil, false
}

// closeGeminiLive 发送官方 Live API 的关闭控制帧：err 为空时正常关闭，否则按错误状态选关闭码并附英文原因
// 约束：关闭帧原因不超过 geminiLiveCloseReasonLimit 字节；不等待对端回应关闭帧，也不修改连接读期限
func closeGeminiLive(connection *websocket.Conn, err error) error {
	code, reason := websocket.CloseNormalClosure, ""
	if err != nil {
		code = websocket.CloseInternalServerErr
		switch statusFromError(err) {
		case http.StatusBadRequest:
			code = websocket.CloseInvalidFramePayloadData
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			code = websocket.ClosePolicyViolation
		}
		reason = geminiLiveCloseReason(publicReason(err))
	}
	return connection.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(bidiWriteTimeout))
}

// geminiLiveCloseReason 把原因缩到关闭帧上限以内：保留放得下的完整句子，没有句末时按字符截断
func geminiLiveCloseReason(reason string) string {
	if len(reason) <= geminiLiveCloseReasonLimit {
		return reason
	}
	head := reason[:geminiLiveCloseReasonLimit]
	if end := strings.LastIndex(head, ". "); end >= 0 {
		return head[:end+1]
	}
	for !utf8.ValidString(head) {
		head = head[:len(head)-1]
	}
	return head
}
