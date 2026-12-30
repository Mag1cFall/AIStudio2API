package aistudio

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
)

var errStopSequenceMatched = errors.New("stop sequence matched")

type tokenCountResult struct {
	count TokenCount
	err   error
}

// encodeGenerateContentPrepared 编码 GenerateContent 请求数组，返回正文与 WAA proof（field 5）起始字节偏移
// 含 4 KiB 以上 Base64 附件时正文分段返回，proof 位置为段下标
func encodeGenerateContentPrepared(request GenerateRequest, defaults GenerationDefaults, runtime RequestContext) ([]byte, int, [][]byte, int, *GenerateBodyMeta, error) {
	wire, err := buildGenerateContentWire(request, defaults, runtime)
	if err != nil {
		return nil, 0, nil, -1, nil, err
	}
	if hasLargeRawBase64(request.Contents) {
		parts, proofPart, err := marshalWAAArrayParts(wire, 5)
		if err != nil {
			return nil, 0, nil, -1, nil, err
		}
		return nil, 0, parts, proofPart, buildGenerateBodyMeta(request, wire, nil), nil
	}
	body, proofAt, err := marshalWAAArray(wire, 5)
	if err != nil {
		return nil, 0, nil, -1, nil, err
	}
	var turns []json.RawMessage
	if fields, ok := jsonscan.SplitArray(body); ok {
		turns, _ = jsonscan.SplitArray(fields[1])
	}
	return body, proofAt, nil, -1, buildGenerateBodyMeta(request, wire, turns), nil
}

// buildGenerateContentWire 构造 GenerateContent 请求数组，末尾至少保留到 idx 4（field 5）供填入 WAA proof
// 字段映射：idx 0 模型、1 contents、2 safety、3 generationConfig、4 WAA proof、5 system、6 tools
// idx 10 非续写标志(1)、11 turnToken、13 toolConfig、16 continuationToken
// 依据见 docs/protocol.md「4. ListModels、CountTokens 与 GenerateContent 请求」
func buildGenerateContentWire(request GenerateRequest, defaults GenerationDefaults, runtime RequestContext) ([]any, error) {
	functionNames, _ := buildFunctionNameMap(request.Tools.Functions, request.Contents)
	tools, explicitTools, err := encodeRequestedToolsWithNames(request.Tools, functionNames)
	if err != nil {
		return nil, err
	}
	request.Contents, request.Config.MediaResolution = modelMediaSettings(request.Contents, request.Config.MediaResolution, defaults)
	contents, err := encodeContentsWithNames(request.Contents, functionNames)
	if err != nil {
		return nil, err
	}
	if len(contents) == 0 {
		return nil, fmt.Errorf("GenerateContent contents 不能为空")
	}
	config, err := encodeGenerationConfig(request.Config, defaults)
	if err != nil {
		return nil, err
	}
	if len(config) > 8 && config[8] != nil && responseSchemaBeyondPlayground(request.Config, config[8].([]any)) {
		config[7], config[8] = "application/json", nil
		config = trimWireNil(config)
		request.System = append(slices.Clone(request.System), describedSchema("", request.Config.responseSchema()))
	}
	if defaults.ContinuedOutputTokens > 0 {
		config = continueGenerationConfig(config, request.continuationRound, continuationStep(request, defaults))
	}
	serverSideTools := explicitTools && playgroundServerSteps(request.Tools, defaults.ImageRoute)
	if !explicitTools && defaults.OutputResolution {
		// 可设置分辨率模型的默认扩展工具字段
		tools, explicitTools = []any{[]any{nil, nil, nil, []any{nil, []any{}}}}, true
	}
	var retrieval []any
	if len(tools) > 0 {
		timezone := ""
		if slices.ContainsFunc(tools, groundingTool) {
			timezone = runtime.Timezone
		}
		retrieval = encodeRetrievalConfig(request.Tools.ToolConfig.Retrieval, timezone)
	}
	length := 11
	if request.turnToken != "" {
		length = 12
	}
	if retrieval != nil || serverSideTools {
		length = 14
	}
	if request.continuationToken != "" {
		length = 17
	}
	wire := make([]any, length)
	wire[0] = wireModelName(request.Model)
	wire[1] = contents
	safety, err := resolveSafetySettings(request.SafetySettings, defaults.ImageRoute)
	if err != nil {
		return nil, err
	}
	if len(safety) > 0 {
		wire[2] = encodeSafetySettings(safety)
	}
	wire[3] = config
	if len(request.System) > 0 {
		wire[5] = encodeSystemInstruction(request.systemWithFunctionNames(functionNames))
	}
	if len(tools) > 0 {
		wire[6] = tools
	}
	if defaults.ContinuedOutputTokens == 0 {
		wire[10] = int64(1)
	}
	if request.turnToken != "" {
		wire[11] = request.turnToken
	}
	if retrieval != nil || serverSideTools {
		toolConfig := []any{retrieval}
		if serverSideTools {
			// 客户端要求或内置工具与函数调用同时使用时开启 include_server_side_tool_invocations
			toolConfig = append(toolConfig, nil, true)
		}
		wire[13] = toolConfig
	}
	if request.continuationToken != "" {
		wire[16] = request.continuationToken
	}
	for len(wire) > 5 && wire[len(wire)-1] == nil {
		wire = wire[:len(wire)-1]
	}
	return wire, nil
}

// groundingTool 判断编码后的工具是 Google 搜索或地图检索工具，账户时区只随这两类工具发送
func groundingTool(tool any) bool {
	fields, _ := tool.([]any)
	return len(fields) > 3 && fields[3] != nil || len(fields) > 10 && fields[10] != nil
}

// encodeRetrievalConfig 编码 ToolConfig.retrieval_config：用户坐标、语言代码与时区，都未设置时为 nil
func encodeRetrievalConfig(config *RetrievalConfig, timezone string) []any {
	wire := []any{nil, nil, nil}
	if config != nil && config.Latitude != nil && config.Longitude != nil {
		wire[0] = []any{*config.Latitude, *config.Longitude}
	}
	if config != nil && config.LanguageCode != "" {
		wire[1] = config.LanguageCode
	}
	if timezone != "" {
		wire[2] = timezone
	}
	if wire[0] == nil && wire[1] == nil && wire[2] == nil {
		return nil
	}
	return wire
}

// officialContinuationStep 是官网前端自动续写每轮累加的输出 token 数，依据见 docs/protocol.md「自动续写」
const officialContinuationStep int64 = 32768

// continuationStep 返回自动续写每轮累加的输出 token 数：设置了长输出每轮上限时取设置值，否则按官网
func continuationStep(request GenerateRequest, _ GenerationDefaults) int64 {
	if request.continuationStep > 0 {
		return request.continuationStep
	}
	return officialContinuationStep
}

// continueGenerationConfig 为自动续写模型写入 field 46 续写标志，并将 field 4 换算为第 round 轮累计上限，step 为每轮累加的输出 token 数
func continueGenerationConfig(config []any, round int, step int64) []any {
	for len(config) < 46 {
		config = append(config, nil)
	}
	config[45] = int64(1)
	if total, ok := config[3].(int64); ok {
		config[3] = min(total, int64(round+1)*step)
	}
	return config
}

// responseSchema 返回请求的结构化输出约束，OpenAPI Schema 优先
func (config GenerationConfig) responseSchema() json.RawMessage {
	if len(config.ResponseSchema) > 0 {
		return config.ResponseSchema
	}
	return config.ResponseJSONSchema
}

// generationSettings 是按模型默认值校验并补齐后的有效生成配置，Playground 与 Build 各自由它直接编码
type generationSettings struct {
	maxOutput       *int64
	temperature     *float64
	topP            *float64
	topK            *int
	responseSchema  map[string]any
	modalities      []int64
	speech          []any
	transcription   []any
	mediaResolution any
	image           *ImageConfig
	thinking        *thinkingSettings
}

// thinkingSettings 是有效的思考设置：level 为支持思考档位的模型使用的档位，budget 为思考预算
type thinkingSettings struct {
	level  *int64
	budget *int64
}

// positiveSetting 返回客户端给出的上限类参数，0 与负数与没有设置相同
func positiveSetting[T int | int64](value *T) *T {
	if value == nil || *value <= 0 {
		return nil
	}
	return value
}

// cappedSetting 返回客户端给出的采样参数，负数与没有设置相同，超过上限时取上限
func cappedSetting(value *float64, limit float64) *float64 {
	if value == nil || *value < 0 {
		return nil
	}
	capped := min(*value, limit)
	return &capped
}

// resolveGenerationSettings 校验生成配置并按模型默认值计算输出上限、采样参数、思考档位与预算和默认图片尺寸
func resolveGenerationSettings(config GenerationConfig, defaults GenerationDefaults) (generationSettings, error) {
	var settings generationSettings
	var err error
	if schema := config.responseSchema(); len(schema) > 0 {
		settings.responseSchema, err = encodeResponseSchema(schema)
		if err != nil {
			return settings, fmt.Errorf("response schema: %w", err)
		}
	}
	thinkingLevel := defaults.DefaultThinkingLevel
	effort := normalizedReasoningEffort(config.ReasoningEffort)
	hasReasoningEffort := effort != ""
	thinkingBudget := config.ThinkingBudget
	if parsed, ok, err := parseReasoningEffortLevel(effort, 5); err != nil {
		return settings, err
	} else if ok {
		thinkingLevel = parsed
		if effort == "none" && !defaults.ThinkingLevel && defaults.ThinkingBudget && thinkingBudget == nil {
			zero := int64(0)
			thinkingBudget = &zero
		}
	}
	if hasReasoningEffort && defaults.ThinkingLevel {
		thinkingLevel = closestSupportedThinkingLevel(thinkingLevel, defaults.ThinkingLevels)
	}
	if !defaults.ThinkingLevel {
		hasReasoningEffort = false
	}
	if thinkingBudget != nil && !defaults.ThinkingBudget {
		if defaults.ThinkingLevel && !hasReasoningEffort {
			thinkingLevel = closestSupportedThinkingLevel(thinkingLevelForBudget(*thinkingBudget), defaults.ThinkingLevels)
		}
		thinkingBudget = nil
	}
	limit := max(defaults.MaxOutputTokens, defaults.ContinuedOutputTokens)
	requested := positiveSetting(config.MaxOutputTokens)
	if speech := config.SpeechConfig != nil; speech && requested != nil || !speech && defaults.MaxOutputTokensSupported {
		if limit <= 0 {
			return settings, fmt.Errorf("模型目录缺少有效 output token limit")
		}
		maxOutput := limit
		if requested != nil {
			maxOutput = min(*requested, limit)
		}
		settings.maxOutput = &maxOutput
	}
	settings.temperature = cmp.Or(cappedSetting(config.Temperature, 2), defaults.Temperature)
	settings.topP = cmp.Or(cappedSetting(config.TopP, 1), defaults.TopP)
	settings.topK = cmp.Or(positiveSetting(config.TopK), defaults.TopK)
	if settings.modalities, err = encodeResponseModalities(config.ResponseModalities); err != nil {
		return settings, err
	}
	var image ImageConfig
	if config.ImageConfig != nil {
		image = ImageConfig{AspectRatio: strings.TrimSpace(config.ImageConfig.AspectRatio), ImageSize: strings.TrimSpace(config.ImageConfig.ImageSize), Task: config.ImageConfig.Task}
		if defaults.ImageBackground {
			image.Background = config.ImageConfig.Background
		}
	}
	switch {
	case strings.EqualFold(image.ImageSize, "auto"):
		image.ImageSize = ""
	case image.ImageSize == "" && defaults.OutputResolution:
		image.ImageSize = cmp.Or(defaults.DefaultImageSize, "1K")
	}
	if image != (ImageConfig{}) {
		settings.image = &image
	}
	if settings.speech, err = encodeSpeechConfig(config.SpeechConfig); err != nil {
		return settings, err
	}
	if settings.transcription, err = encodeTranscriptionConfig(config.TranscriptionConfig); err != nil {
		return settings, err
	}
	if settings.mediaResolution, err = encodeMediaResolution(config.MediaResolution); err != nil {
		return settings, err
	}
	if defaults.Thinking || defaults.ThinkingBudget || defaults.ThinkingLevel || thinkingBudget != nil || hasReasoningEffort {
		settings.thinking = &thinkingSettings{budget: thinkingBudget}
		if defaults.ThinkingLevel {
			settings.thinking.level = &thinkingLevel
		}
	}
	return settings, nil
}

// encodeGenerationConfig 将有效生成配置编码为 Playground GenerationConfig 数组
// 字段映射：idx 1 stopSequences、3 maxOutput、4 temperature、5 topP、6 topK、7 responseMimeType
// idx 8 responseSchema、13 enhancedCivicAnswers、14 modalities、15 speech、16 thinking
// idx 17 mediaResolution、18 seed、26 image、31 transcription
// 依据见 docs/protocol.md「4. ListModels、CountTokens 与 GenerateContent 请求」
func encodeGenerationConfig(config GenerationConfig, defaults GenerationDefaults) ([]any, error) {
	settings, err := resolveGenerationSettings(config, defaults)
	if err != nil {
		return nil, err
	}
	image := encodeImageConfig(settings.image)
	length := 14
	if settings.modalities != nil {
		length = 15
	}
	if settings.speech != nil {
		length = 16
	}
	if settings.thinking != nil {
		length = max(length, 17)
	}
	if settings.mediaResolution != nil {
		length = max(length, 18)
	}
	if config.Seed != nil {
		length = max(length, 19)
	}
	if image != nil {
		length = 27
	}
	if settings.transcription != nil {
		length = 32
	}
	wire := make([]any, length)
	if len(config.StopSequences) > 0 {
		wire[1] = append([]string(nil), config.StopSequences...)
	}
	if settings.maxOutput != nil {
		wire[3] = *settings.maxOutput
	}
	if settings.temperature != nil {
		wire[4] = *settings.temperature
	}
	if settings.topP != nil {
		wire[5] = *settings.topP
	}
	if settings.topK != nil {
		wire[6] = *settings.topK
	}
	if config.ResponseMIMEType != "" {
		wire[7] = config.ResponseMIMEType
	}
	if settings.responseSchema != nil {
		wire[8] = playgroundSchema(settings.responseSchema, true, true)
	}
	if defaults.EnhancedCivicAnswers && !slices.Contains(settings.modalities, int64(3)) {
		wire[13] = int64(1)
	}
	if settings.modalities != nil {
		wire[14] = settings.modalities
	}
	if settings.speech != nil {
		wire[15] = settings.speech
	}
	if thinking := settings.thinking; thinking != nil {
		value := []any{int64(1)}
		if thinking.level != nil {
			value = []any{int64(1), nil, nil, generateThinkingLevel(*thinking.level)}
		}
		if thinking.budget != nil {
			if len(value) < 2 {
				value = append(value, nil)
			}
			value[1] = *thinking.budget
		}
		wire[16] = value
	}
	if settings.mediaResolution != nil {
		wire[17] = settings.mediaResolution
	}
	if config.Seed != nil {
		wire[18] = *config.Seed
	}
	if image != nil {
		wire[26] = image
	}
	if settings.transcription != nil {
		wire[31] = settings.transcription
	}
	return trimWireNil(wire), nil
}

// thinkingLevelsByEffort 按强度升序排列内部思考档位编号（minimal=4、low=1、medium=2、high=3、extra_high=5）
var thinkingLevelsByEffort = []int64{4, 1, 2, 3, 5}

// generateThinkingLevel 将 ListModels 思考档位转为请求编号（仅 Extra High 由 5 映为 6）
// 见 docs/protocol.md「GenerateContent」
func generateThinkingLevel(level int64) int64 {
	if level == 5 {
		return 6
	}
	return level
}

// normalizedReasoningEffort 把各协议的思考强度归一为小写，未设置时为空
func normalizedReasoningEffort(value string) string {
	effort := strings.ToLower(strings.TrimSpace(value))
	if effort == "thinking_level_unspecified" {
		return ""
	}
	return effort
}

// ApplyModelSuffix 把模型名末尾的 (思考设置) 写入生成参数并返回去掉后缀的模型 ID，后缀优先于请求体中的思考参数
func ApplyModelSuffix(model string, config GenerationConfig) (string, GenerationConfig, error) {
	open := strings.LastIndex(model, "(")
	if open < 0 || !strings.HasSuffix(model, ")") {
		return model, config, nil
	}
	value := strings.ToLower(strings.TrimSpace(model[open+1 : len(model)-1]))
	model = strings.TrimSpace(model[:open])
	switch value {
	case "auto", "-1":
		config.ReasoningEffort, config.ThinkingBudget = "", nil
	case "none", "minimal", "low", "medium", "high", "xhigh", "extra_high", "max":
		config.ReasoningEffort, config.ThinkingBudget = value, nil
	default:
		budget, err := strconv.ParseInt(value, 10, 64)
		if err != nil || budget < 0 {
			return model, config, fmt.Errorf("%w: 模型名后缀 (%s) 必须是 none、auto、minimal、low、medium、high、xhigh、extra_high、max 或非负整数思考预算", ErrInvalidArgument, value)
		}
		config.ReasoningEffort, config.ThinkingBudget = "", &budget
	}
	return model, config, nil
}

// thinkingLevelForBudget 按思考预算阈值换算档位：<=0→4(minimal)、<=1024→1(low)、<=8192→2(medium)、其余→3(high)
func thinkingLevelForBudget(budget int64) int64 {
	switch {
	case budget <= 0:
		return 4
	case budget <= 1024:
		return 1
	case budget <= 8192:
		return 2
	default:
		return 3
	}
}

func closestSupportedThinkingLevel(requested int64, supported []int64) int64 {
	requestedRank := slices.Index(thinkingLevelsByEffort, requested)
	if requestedRank < 0 || len(supported) == 0 || slices.Contains(supported, requested) {
		return requested
	}
	for distance := 1; distance < len(thinkingLevelsByEffort); distance++ {
		lower := requestedRank - distance
		if lower >= 0 && slices.Contains(supported, thinkingLevelsByEffort[lower]) {
			return thinkingLevelsByEffort[lower]
		}
		upper := requestedRank + distance
		if upper < len(thinkingLevelsByEffort) && slices.Contains(supported, thinkingLevelsByEffort[upper]) {
			return thinkingLevelsByEffort[upper]
		}
	}
	return requested
}

// encodeResponseModalities 将响应模态编码为 wire 枚举（1=TEXT、2=IMAGE、3=AUDIO），图文同时启用时输出 [2, 1]
func encodeResponseModalities(modalities []ResponseModality) ([]int64, error) {
	if modalities == nil {
		return nil, nil
	}
	hasText := false
	hasImage := false
	hasAudio := false
	for _, modality := range modalities {
		switch modality {
		case ResponseModalityText:
			hasText = true
		case ResponseModalityImage:
			hasImage = true
		case ResponseModalityAudio:
			hasAudio = true
		default:
			return nil, fmt.Errorf("response modality %q 不受支持", modality)
		}
	}
	if hasAudio && (hasText || hasImage) {
		return nil, fmt.Errorf("AUDIO 不能和其他 response modality 同时使用")
	}
	switch {
	case hasAudio:
		return []int64{3}, nil
	case hasImage && hasText:
		return []int64{2, 1}, nil
	case hasImage:
		return []int64{2}, nil
	case hasText:
		return []int64{1}, nil
	default:
		return []int64{}, nil
	}
}

// imageBackgrounds 是 ImageConfig.background 的枚举值
var imageBackgrounds = map[string]int64{"auto": 1, "transparent": 2, "opaque": 3}

// imageTasks 是 ImageConfig.task 的 wire 枚举值
var imageTasks = map[string]int64{"upscale": 1, "svg_layering": 2}

// encodeImageConfig 编码 GenerationConfig field 27 的 ImageConfig：宽高比、分辨率、背景与任务，都为空时为 nil
func encodeImageConfig(config *ImageConfig) []any {
	if config == nil {
		return nil
	}
	wire := []any{emptyNil(config.AspectRatio), emptyNil(config.ImageSize), nil, nil}
	if background, ok := imageBackgrounds[config.Background]; ok {
		wire[2] = background
	}
	if task, ok := imageTasks[config.Task]; ok {
		wire[3] = task
	}
	if wire = trimWireNil(wire); len(wire) == 0 {
		return nil
	}
	return wire
}

func encodeSpeechConfig(config *SpeechConfig) ([]any, error) {
	if config == nil {
		return nil, nil
	}
	voice := encodeVoiceConfig(config.VoiceName, config.Voice)
	var wire []any
	if voice != nil {
		wire = []any{voice}
	}
	if config.LanguageCode != "" {
		wire = setWireField(wire, 1, config.LanguageCode)
	}
	if len(config.Speakers) > 0 {
		speakers := make([]any, 0, len(config.Speakers))
		for _, speaker := range config.Speakers {
			speakers = append(speakers, []any{strings.TrimSpace(speaker.Speaker), encodeVoiceConfig(speaker.VoiceName, speaker.Voice)})
		}
		multi := []any{nil, speakers}
		switch strings.ToUpper(strings.TrimSpace(config.Mode)) {
		case "":
		case "VERBATIM":
			multi = append(multi, int64(1))
		case "CONVERSATIONAL":
			multi = append(multi, int64(2))
		default:
			return nil, fmt.Errorf("speech config mode 必须是 VERBATIM 或 CONVERSATIONAL")
		}
		wire = setWireField(wire, 2, multi)
	} else if strings.TrimSpace(config.Mode) != "" {
		return nil, fmt.Errorf("speech config mode 只能用于 multi-speaker")
	}
	return wire, nil
}

// encodeVoiceConfig 编码 VoiceConfig：预置音色名写入 field 1，说话人标识写入 field 5，都为空时返回 nil
func encodeVoiceConfig(name, voice string) []any {
	if name = strings.TrimSpace(name); name != "" {
		return []any{[]any{name}}
	}
	if voice = strings.TrimSpace(voice); voice != "" {
		return []any{nil, nil, nil, nil, voice}
	}
	return nil
}

// mediaResolutions 为 Gemini API 输入媒体分辨率名与 generation config 字段 18 的编号
var mediaResolutions = map[string]int64{"MEDIA_RESOLUTION_LOW": 1, "MEDIA_RESOLUTION_MEDIUM": 2, "MEDIA_RESOLUTION_HIGH": 3, "MEDIA_RESOLUTION_ULTRA_HIGH": 4}

// encodeMediaResolution 校验输入媒体分辨率并返回 wire 编号，未设置时为 nil
func encodeMediaResolution(value string) (any, error) {
	name := strings.ToUpper(strings.TrimSpace(value))
	if name == "" || name == "MEDIA_RESOLUTION_UNSPECIFIED" {
		return nil, nil
	}
	code, ok := mediaResolutions[name]
	if !ok {
		return nil, fmt.Errorf("mediaResolution %q 不受支持", value)
	}
	return code, nil
}

// partMediaResolution 返回全部媒体 Part 共同指定的分辨率，各 Part 不一致或都未指定时为空
func partMediaResolution(contents []Content) string {
	level := ""
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.MediaResolution == "" {
				continue
			}
			if level != "" && level != part.MediaResolution {
				return ""
			}
			level = part.MediaResolution
		}
	}
	return level
}

// defaultSpeechVoice 是官网单说话人的默认声音
const defaultSpeechVoice = "Zephyr"

// applyModelMediaDefaults 按 EffectiveResponseModalities 设置输出模态，TTS 模型未设置声音时使用模型目录默认声音，目录未给出时回退默认声音
func applyModelMediaDefaults(config GenerationConfig, model Model) GenerationConfig {
	config.ResponseModalities = EffectiveResponseModalities(config.ResponseModalities, model)
	if speech := config.SpeechConfig; model.Capabilities["speech_route"] && (speech == nil || strings.TrimSpace(speech.VoiceName) == "" && strings.TrimSpace(speech.Voice) == "" && len(speech.Speakers) == 0) {
		config.SpeechConfig = &SpeechConfig{VoiceName: cmp.Or(strings.TrimSpace(model.DefaultVoice), defaultSpeechVoice)}
		if speech != nil {
			config.SpeechConfig.LanguageCode = speech.LanguageCode
		}
	}
	return config
}

// EffectiveResponseModalities 返回对模型实际生效的输出模态：未指定时为媒体模型的默认模态，指定时去掉模型不能生成的模态，与模型能力没有交集时保持原样
func EffectiveResponseModalities(modalities []ResponseModality, model Model) []ResponseModality {
	supported := []ResponseModality{ResponseModalityText}
	switch {
	case model.Capabilities["speech_route"], model.Capabilities["music_route"]:
		supported = []ResponseModality{ResponseModalityAudio}
	case model.Capabilities["image_route"]:
		supported = []ResponseModality{ResponseModalityImage, ResponseModalityText}
	}
	if modalities == nil {
		if !slices.Equal(supported, []ResponseModality{ResponseModalityText}) {
			return supported
		}
		return nil
	}
	kept := make([]ResponseModality, 0, len(modalities))
	matched := false
	for _, modality := range modalities {
		switch name := ResponseModality(strings.ToUpper(strings.TrimSpace(string(modality)))); {
		case slices.Contains(supported, name):
			matched = true
		case name == ResponseModalityText || name == ResponseModalityImage || name == ResponseModalityAudio:
			continue
		}
		kept = append(kept, modality)
	}
	if matched {
		return kept
	}
	return modalities
}

// applySpeechTranscript 按 TTS 模型的要求整理台词与说话人配置
func applySpeechTranscript(contents []Content, model Model, speech *SpeechConfig) ([]Content, *SpeechConfig) {
	if !model.Capabilities["speech_route"] || speech == nil {
		return contents, speech
	}
	if model.Capabilities["speech_metadata"] {
		return SplitSpeakerSegments(contents, speech, model)
	}
	return foldSpeechMetadata(contents, speech), speech
}

// foldSpeechMetadata 按官网把各段文字合成一段，供不支持 speech_metadata 的 TTS 模型使用：说明、## Transcript: 标题与台词依次排列
// 各句的风格与对话中间的说明行写作“说话人: [风格] 台词”，没有说话人的风格归入说明；双人时标题在首句台词之前，已有标题时不再添加
func foldSpeechMetadata(contents []Content, speech *SpeechConfig) []Content {
	result := slices.Clone(contents)
	var styles []string
	// script 指向首段文字
	var script *Part
	for index, content := range result {
		var lines []string
		parts := []Part{{}}
		for _, part := range content.Parts {
			text, metadata := strings.TrimSpace(part.Text), part.SpeechMetadata
			switch {
			case text == "":
				parts = append(parts, part)
				continue
			case metadata == nil:
			case metadata.Speaker != "" && metadata.Style != "":
				text = metadata.Speaker + ": [" + metadata.Style + "] " + text
			case metadata.Speaker != "":
				text = metadata.Speaker + ": " + text
			case metadata.Style != "" && !slices.Contains(styles, metadata.Style):
				styles = append(styles, metadata.Style)
			}
			lines = append(lines, text)
		}
		if len(lines) == 0 {
			continue
		}
		parts[0].Text = strings.Join(lines, "\n")
		if result[index].Parts = parts; script == nil {
			script = &parts[0]
		}
	}
	if script == nil {
		return result
	}
	directions, heading, transcript := cutTranscript(script.Text)
	if strings.TrimSpace(transcript) == "" {
		directions, heading, transcript = "", "", script.Text
	}
	if len(speech.Speakers) > 0 {
		names := newSpeechScript(result, speech.Speakers, 0)
		if heading == "" {
			start := names.transcriptStart(transcript)
			directions, transcript = transcript[:start], transcript[start:]
		}
		transcript = names.inlineDirections(transcript)
	}
	if heading == "" && !strings.Contains(transcript, "## Transcript:") {
		heading = "## Transcript:\n"
	}
	script.Text = directions + heading + transcript
	if len(styles) > 0 {
		script.Text = strings.Join(styles, "\n") + "\n\n" + script.Text
	}
	return result
}

// validateGenerateRequest 用各账户已载入的模型条目校验请求，任一条目接受即通过，目录未载入时交给生成路径
func (c *Client) validateGenerateRequest(request GenerateRequest) error {
	normalized := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	c.catalogMu.RLock()
	defer c.catalogMu.RUnlock()
	var first error
	for _, catalog := range c.catalogs {
		entry, exists := catalog.lookup(normalized)
		if !exists {
			continue
		}
		err := validateGenerateEntry(request, entry)
		if err == nil {
			return nil
		}
		if first == nil {
			first = err
		}
	}
	return first
}

// validateGenerateEntry 按 Generate 的顺序校验工具、转写、生成参数与安全设置
func validateGenerateEntry(request GenerateRequest, entry modelEntry) error {
	if err := validateMediaParts(request.Contents); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if _, err := supportedTools(request.Tools, entry.model); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if err := validateTranscriptionConfig(request.Config.TranscriptionConfig, entry.model); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if interactionRouting(entry.model, entry.defaults, ChannelPlayground).IsInteraction() {
		return nil
	}
	if _, err := encodeGenerationConfig(applyModelMediaDefaults(request.Config, entry.model), entry.defaults); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if _, err := resolveSafetySettings(request.SafetySettings, entry.defaults.ImageRoute); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	return nil
}

func (c *Client) Generate(ctx context.Context, request GenerateRequest) (<-chan Event, error) {
	lease, leased := AccountLeaseFromContext(ctx)
	build := leased && lease.Channel() == ChannelBuild
	var entry modelEntry
	var err error
	if build {
		entry, err = c.buildModelEntry(ctx, request, lease)
	} else {
		entry, err = c.modelEntry(ctx, request.AccountID, request.Model)
	}
	if err != nil {
		return nil, err
	}
	channel := ChannelPlayground
	if build {
		channel = ChannelBuild
	}
	route := interactionRouting(entry.model, entry.defaults, channel)
	if leased {
		route = lease.routeFor(route)
		entry.defaults.InteractionStream, entry.defaults.InteractionTask = route.IsStream(), route.IsTask()
		entry.defaults.InteractionAgent, entry.defaults.InteractionModel = route.IsAgent(), route.IsModel()
	}
	apiKey, _ := ctx.Value(apiKeyContextKey{}).(string)
	assistant := entry.model.Capabilities["assistant_route"]
	if assistant && leased {
		request.System, request.Contents = lease.resolveAssistantSystemTurn(apiKey, request.System, request.Contents)
		request.assistantSystemResolved = true
	}
	if chineseRewriteEligible(request, entry) {
		request, err = applyChineseRewrite(request)
		if err != nil {
			return nil, err
		}
	}
	if thinkingGuardEligible(request, entry) {
		request = applyThinkingGuard(request, entry)
	}
	restoring := request.restoreModelTurns && !build && !assistant && !route.IsAgent()
	if restoring && c.turns != nil {
		var tip turnLink
		request.Contents, request.turnToken, tip = c.turns.restore(apiKey, request.Contents)
		if route.IsInteraction() {
			request.turnToken = ""
		}
		request.turnChain = turnChain{contents: request.Contents, tip: tip}
	}
	if err := validateMediaParts(request.Contents); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if !build && strings.EqualFold(strings.TrimSpace(request.Config.ResponseMIMEType), "text/x.enum") {
		request.Config.ResponseMIMEType, request.enumText = "application/json", true
	}
	request.Tools, err = supportedTools(request.Tools, entry.model)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if !entry.model.Capabilities["function_declarations"] {
		request.Contents, err = transcribeFunctionParts(request.Contents)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
		}
	}
	if route.IsStream() && entry.defaults.VideoOutput {
		request.Tools = Tools{}
	}
	if !build {
		request.Tools = declaredComputerActions(request.Tools)
	}
	useReplyTool := !route.IsInteraction() && replyToolEligible(request, entry, build, assistant)
	request, contract, err := prepareToolRequestWithReplyTool(request, true, useReplyTool)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	reportReplyToolActive(ctx, useReplyTool)
	if useReplyTool {
		request = applyReplyTool(request)
		if contract == nil {
			contract = &toolContract{}
		}
		contract.replyTool = true
		contract.stopSequences = request.Config.StopSequences
	}
	if err := validateTranscriptionConfig(request.Config.TranscriptionConfig, entry.model); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if request.Truncate && entry.model.InputTokenLimit > 0 {
		request, err = c.truncateRequest(ctx, request, entry.model.InputTokenLimit)
		if err != nil {
			return nil, err
		}
	}
	if route.IsStream() {
		events, err := c.generateInteraction(ctx, request, entry, route, apiKey, restoring)
		if err != nil {
			return nil, err
		}
		return contract.forward(ctx, events), nil
	}
	if route.IsTask() {
		events, err := c.generateInteractionTask(ctx, request, entry, route, apiKey, restoring)
		if err != nil {
			return nil, err
		}
		return contract.forward(ctx, events), nil
	}
	request.Config = applyModelMediaDefaults(request.Config, entry.model)
	request.ImageRoute = entry.defaults.ImageRoute
	request.Contents, request.Config.SpeechConfig = applySpeechTranscript(request.Contents, entry.model, request.Config.SpeechConfig)
	request.Contents = alignTurnImages(request.Contents, entry.model)
	wireRequest := request
	wireRequest.Config.StopSequences = nil
	state := generationState(ctx)
	ctx = ContextWithGenerationState(ctx, state, request.Tools)
	// accountCtx 是发送请求所用的上下文，续写轮换账户后为新账户的上下文
	accountCtx := ctx
	switched := func(next context.Context, accountID string) {
		accountCtx, request.AccountID, wireRequest.AccountID = next, accountID, accountID
	}
	sendRequest := func() (generationStream, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var response *RPCResponse
		var decode func(io.Reader, func(Event) error) error
		var err error
		switch {
		case assistant:
			response, decode, err = c.sendAssistant(accountCtx, wireRequest, entry)
		case build:
			response, decode, err = c.sendBuild(accountCtx, wireRequest, entry)
		default:
			return c.sendPlayground(accountCtx, wireRequest, entry, switched)
		}
		if err != nil {
			return nil, err
		}
		return func(emit func(Event) error) error {
			return response.readStream(ctx, decode, emit)
		}, nil
	}
	decodeStream, err := sendRequest()
	if err != nil {
		return nil, err
	}
	matcher := newStopSequenceMatcher(request.Config.StopSequences)
	var stopTokenCount <-chan tokenCountResult
	cancelTokenCount := context.CancelFunc(func() {})
	if matcher != nil {
		stopTokenCount, cancelTokenCount = c.countStopInput(ctx, request)
	}
	events := make(chan Event, 8)
	go func() {
		defer close(events)
		defer cancelTokenCount()
		progress := streamProgress(ctx)
		providerModel := entry.model.ID
		// sentOutput 表示下游已收到本次生成的事件
		sentOutput := false
		contractState := contract.newState(ctx)
		writeEvent := func(event Event) bool {
			select {
			case events <- event:
				sentOutput = true
				return true
			case <-ctx.Done():
				return false
			}
		}
		defer func() {
			if ctx.Err() == nil {
				contractState.close(writeEvent)
			}
		}()
		send := func(event Event) error {
			providerModel = cmp.Or(event.ProviderModel, providerModel)
			event.ProviderModel = providerModel
			if !contractState.push(event, writeEvent) {
				return ctx.Err()
			}
			return nil
		}
		var usage *Usage
		var finish *Event
		var output Output
		// turn 是按上游顺序未合并的本轮 Part 与轮次令牌，生成完整结束后保存供下一轮补回
		var turn modelTurn
		// committed 表示本次生成已有不能随重新生成丢弃的输出：客户端收到的正文、函数调用与媒体，或重新执行有外部副作用的服务端工具调用
		committed := false
		// held 暂存 committed 之前收到的网页来源、引用与思考签名，非流式请求另暂存思考内容，重新生成时丢弃
		var held []Event
		releaseHeld := func() error {
			for _, event := range held {
				if err := send(event); err != nil {
					return err
				}
			}
			held = nil
			return nil
		}
		// roundParts 记录当前上游回合收到的未合并 Part，用于回复工具在 more=true 提前收尾时自动构造续接轮
		var roundParts []Part
		matchedStopSequence := ""
		emitEvent := func(event Event) error {
			turn.turnToken = cmp.Or(event.TurnToken, turn.turnToken)
			switch event.Kind {
			case EventUsage:
				value := *event.Usage
				usage = &value
				progress.usage(event.Usage)
				return nil
			case EventFinish:
				if !ValidFinishReason(event.FinishReason) {
					return nil
				}
				value := event
				finish = &value
				if progress != nil {
					progress(Event{Kind: EventFinish, FinishReason: event.FinishReason, FrameUsage: event.FrameUsage})
				}
				return nil
			default:
				reportUpstreamEvent(ctx, event, false)
				if request.Config.HideThinking || request.Unary && !committed {
					progress.reasoning(event)
				}
				if event.Kind == EventGrounding {
					output.locateSegments(event.Grounding)
				}
				hiddenTool := serverToolHidden(request, event)
				if hiddenTool && !serverSideInvocations(request.Tools, entry.defaults.ImageRoute) {
					// 只由服务开启而返回的工具步骤与不开启时一样不输出，签名属于工具步骤，回传时上游不接受
					return nil
				}
				if !hiddenTool || !serverToolReplayable(event) {
					output.Add(event)
					if event.HasContent() {
						if restoring {
							turn.parts = append(turn.parts, clonePart(event.Part))
						}
						if useReplyTool {
							roundParts = append(roundParts, clonePart(event.Part))
						}
					}
					committed = committed || !event.Thought && event.payload()
				}
				if committed {
					if err := releaseHeld(); err != nil {
						return err
					}
				} else if event.Kind == EventGrounding || event.Kind == EventCitation {
					held = append(held, event)
					return nil
				}
				if request.Config.HideThinking && event.Kind == EventReasoning || hiddenTool {
					if event.ThoughtSignature == "" {
						return nil
					}
					event = Event{
						Kind: EventThoughtSignature, Part: Part{ThoughtSignature: event.ThoughtSignature},
						TurnToken: event.TurnToken, DebugInfo: event.DebugInfo, ResponseID: event.ResponseID, FrameUsage: event.FrameUsage, FinishFrame: event.FinishFrame,
					}
				}
				if !committed && (event.Kind == EventThoughtSignature || request.Unary && event.Thought) {
					held = append(held, event)
					return nil
				}
				return send(event)
			}
		}
		// roundUsage 是本次尝试最近一帧的上游用量，流中断时没有用量事件
		var roundUsage *Usage
		roundEmit := func() func(Event) error {
			emit := stopSequenceEmitter(matcher, emitEvent, &matchedStopSequence)
			if request.enumText {
				emit = enumEmitter(emit)
			}
			return func(event Event) error {
				roundUsage = cmp.Or(event.FrameUsage, roundUsage)
				return emit(event)
			}
		}
		err := decodeStream(roundEmit())
		retry := regeneration{switchable: !build && !assistant, state: state}
		// 写代码助手的调用块错误已在 trajectory 内重答，这里只重新生成发送与读取失败。
		// sendRequest 仅在收到响应头后返回解码器，readStream 负责每轮的结算与关闭。
		for ctx.Err() == nil && !committed && (err != nil || !assistant) {
			next, endErr := retry.next(accountCtx, err, finish, decodeStream != nil, sentOutput)
			if next == nil {
				err = endErr
				break
			}
			usage, finish, held, turn, roundUsage, output, roundParts = nil, nil, nil, modelTurn{}, nil, Output{}, nil
			contractState = contract.newState(ctx)
			matcher = newStopSequenceMatcher(request.Config.StopSequences)
			if next != accountCtx {
				lease, _ := AccountLeaseFromContext(next)
				switched(next, lease.Account().ID)
			}
			if decodeStream, err = sendRequest(); err != nil {
				continue
			}
			err = decodeStream(roundEmit())
		}
		// 受控超时禁止重新生成，但已有终态仍可驱动回复工具续接。
		if errors.Is(err, errStreamTailTimeout) {
			err = nil
		}
		// 回复工具开启且模型发 final(more=true) 提前收尾时，自动回传 functionResponse 续接（上限 maxReplyToolContinuationRounds 轮）
		replyContinued := false
		for replyRound := 0; useReplyTool && !build && !assistant && replyRound < maxReplyToolContinuationRounds && ctx.Err() == nil && err == nil && finish != nil && finish.FinishReason == "stop" && !contractState.stopped(); replyRound++ {
			results, ok := replyToolContinuationResults(roundParts)
			if !ok {
				break
			}
			replyContinued = true
			reportReplyToolContinuation(ctx)
			prevUsage := cmp.Or(usage, roundUsage)
			wireRequest.Contents = append(slices.Clip(wireRequest.Contents),
				Content{Role: RoleAssistant, Parts: roundParts},
				Content{Role: RoleUser, Parts: results},
			)
			wireRequest.continuationProof = ""
			wireRequest.continuationToken = ""
			wireRequest.continuationRound = 0
			wireRequest.turnToken = ""
			usage, finish, roundUsage, roundParts = nil, nil, nil, nil
			decodeStream, err = sendRequest()
			for replayed := false; err != nil; {
				next, endErr := resendAccount(accountCtx, err, &replayed)
				if next == nil {
					err = endErr
					break
				}
				if next != accountCtx {
					lease, _ := AccountLeaseFromContext(next)
					switched(next, lease.Account().ID)
				}
				decodeStream, err = sendRequest()
			}
			if err != nil {
				usage = prevUsage
				break
			}
			err = decodeStream(roundEmit())
			if errors.Is(err, errStreamTailTimeout) {
				err = nil
			}
			if prevUsage != nil {
				if current := cmp.Or(usage, roundUsage); current != nil {
					merged := mergeContinuedUsage(*prevUsage, *current)
					usage = &merged
				} else {
					usage = prevUsage
				}
			}
		}
		if errors.Is(err, errStopSequenceMatched) {
			if releaseHeld() != nil {
				return
			}
			finishAtStopSequence(ctx, request, output, stopTokenCount, matchedStopSequence, send)
			return
		}
		if ctx.Err() == nil && matcher != nil {
			if pending := matcher.flush(); pending != "" {
				if flushErr := emitEvent(Event{Kind: EventText, Text: pending}); err == nil {
					err = flushErr
				}
			}
		}
		// feedback 是上游拦截帧，按输入本身拦截时保持输入拒绝，其余拦截作为内容策略错误由客户端重试
		var feedback *PromptFeedbackError
		if errors.As(err, &feedback) && !feedback.InputBlocked() {
			err = &ContentPolicyError{Reason: feedback.Reason, Message: feedback.Message}
			usage = cmp.Or(usage, feedback.Usage)
		}
		// trailing 记录首轮已输出函数调用后出现的尾部错误或内容策略终态，此时按正常完成结束
		// 回复工具自动续接轮中的错误与内容策略终态走下方流中错误路径返回
		var trailing error
		switch {
		case ctx.Err() != nil:
		case err != nil && !replyContinued && calledFunction(output):
			trailing, err = err, nil
			finish = &Event{Kind: EventFinish, FinishReason: "stop"}
			if usage == nil {
				usage = roundUsage
			}
		case finish != nil && !replyContinued && contentPolicyFinish(finish.FinishReason) && calledFunction(output):
			trailing = &ContentPolicyError{Reason: finish.FinishReason, Message: finish.FinishMessage}
			finish.FinishReason, finish.FinishMessage = "stop", ""
		}
		var policy *ContentPolicyError
		switch {
		case errors.As(err, &policy):
		case err != nil:
			if ctx.Err() == nil {
				_ = send(Event{Kind: EventError, Err: err})
			}
			return
		case finish != nil && contentPolicyFinish(finish.FinishReason):
			policy = &ContentPolicyError{Reason: finish.FinishReason, Message: finish.FinishMessage}
		case finish != nil && abnormalGenerationFinish(finish.FinishReason) && len(output.Visible()) == 0 && (request.Config.HideThinking || len(output.Parts) == 0) && !request.KeepAbnormalFinish:
			if ctx.Err() == nil {
				_ = send(Event{Kind: EventError, Err: &AbnormalFinishError{Reason: finish.FinishReason, Message: finish.FinishMessage, Usage: usage}})
			}
			return
		}
		if policy != nil {
			if !sentOutput {
				policy.Usage = usage
			} else if usage != nil && send(Event{Kind: EventUsage, Usage: usage}) != nil {
				return
			}
			if ctx.Err() == nil {
				_ = send(Event{Kind: EventError, Err: policy})
			}
			return
		}
		if releaseHeld() != nil {
			return
		}
		if usage == nil {
			usage = localCompleteUsage(request, output)
		} else if usage.OutputTokensMissing {
			outputTokens := usage.TotalTokens - usage.InputTokens - usage.ToolTokens - usage.ReasoningTokens
			if outputTokens < 0 {
				outputTokens = localPartsTokens(output.Visible())
			}
			// 流中断时 usage 可能就是已交给下游的 FrameUsage，只补全副本。
			completed := *usage
			completed.OutputTokens = outputTokens
			completed.OutputTokensMissing = false
			usage = &completed
		}
		if err := send(Event{Kind: EventUsage, Usage: usage}); err != nil {
			return
		}
		if finish != nil {
			if restoring && trailing == nil && !(contract != nil && contract.replyTool && calledReplyTool(output)) {
				c.turns.store(apiKey, request.turnChain.tip, turn)
			}
			finish.TrailingError = trailing
			_ = send(*finish)
		}
	}()
	return events, nil
}

// calledFunction 表示本次生成已输出函数调用，上游的函数调用 Part 总是完整到达
func calledFunction(output Output) bool {
	return slices.ContainsFunc(output.Parts, func(part Part) bool { return part.FunctionCall != nil })
}

// contentPolicyFinish 判断结束原因是否属于内容策略拦截（按 5xx 返回供客户端重试）
// 依据见 docs/protocol.md「5. 增量流、思考、usage、来源与错误」
func contentPolicyFinish(reason string) bool {
	switch reason {
	case "safety", "recitation", "blocklist", "prohibited_content", "spii", "image_safety", "image_prohibited_content", "image_recitation":
		return true
	}
	return false
}

// abnormalGenerationFinish 判断结束原因是否属于可重新生成的异常工具调用或格式错误
func abnormalGenerationFinish(reason string) bool {
	switch reason {
	case "malformed_function_call", "unexpected_tool_call", "malformed_response":
		return true
	}
	return false
}

// regeneration 决定没有完成的生成能否重新发送，次数记在请求共用的 state 中，switchable 表示可以换到其他账户
type regeneration struct {
	switchable bool
	state      *GenerationState
}

// next 返回没有完成的生成重新发送所用的上下文，不重新发送时返回 nil 与结束这次生成的错误
// streamed 表示已收到响应头，delivered 表示调用方已收到事件，还没有收到时被账户拒绝的失败由调用方换号
func (r *regeneration) next(ctx context.Context, err error, finish *Event, streamed bool, delivered bool) (context.Context, error) {
	if ctx.Err() != nil || errors.Is(err, errStreamTailTimeout) {
		return nil, err
	}
	failed := regenerable(err, finish, streamed) || (delivered || r.state.regenerated.Load() > 0) && generationNotFound(err)
	rejected := r.switchable && delivered && accountRejected(err, streamed)
	if (failed || rejected) && !Resendable(ctx, err) {
		return nil, NotResent(ctx, err)
	}
	if failed {
		if number := r.state.claim(); number > 0 {
			next, reason := ctx, ""
			if err == nil {
				reason = fmt.Sprintf("结束原因 %s", finish.FinishReason)
			} else {
				reason = err.Error()
				if r.switchable && !errors.Is(err, errMissingFinishFrame) {
					if next = regenerationAccount(ctx, err, delivered); next == nil {
						return nil, err
					}
				}
			}
			reportRegeneration(ctx, int(number), reason)
			return next, nil
		}
	}
	if rejected {
		return continuationAccount(ctx, err)
	}
	return nil, err
}

// regenerable 表示上游以函数调用格式错误、意外的工具调用或响应格式异常结束、流在完成帧之前结束、连接断开，或流尾为 5xx 错误；streamed 表示已收到响应头
func regenerable(err error, finish *Event, streamed bool) bool {
	if err == nil {
		return finish != nil && abnormalGenerationFinish(finish.FinishReason)
	}
	return errors.Is(err, errMissingFinishFrame) || connectionLost(err) || streamed && upstreamFailed(err)
}

// accountRejected 表示换到其他账户后可以重新生成的失败；流尾 5xx 由 regenerable 处理，streamed 表示已收到响应头
func accountRejected(err error, streamed bool) bool {
	return err != nil && retryableAccountError(err) && !(streamed && upstreamFailed(err))
}

// generationNotFound 表示上游以 404、协议错误码 5 拒绝生成请求；同一请求中模型已经开始回答时，这一错误来自账户的页面会话或目录，不表示模型不存在
func generationNotFound(err error) bool {
	var rpcError *RPCError
	return errors.As(err, &rpcError) && rpcError.StatusCode == http.StatusNotFound && rpcError.Code == 5
}

// upstreamFailed 表示上游返回 5xx
func upstreamFailed(err error) bool {
	var rpcError *RPCError
	return errors.As(err, &rpcError) && rpcError.StatusCode >= http.StatusInternalServerError
}

// countStopInput 并发计数请求输入，供本地命中 stop sequence 后补全用量
func (c *Client) countStopInput(ctx context.Context, request GenerateRequest) (<-chan tokenCountResult, context.CancelFunc) {
	countContext, cancel := context.WithCancel(ctx)
	results := make(chan tokenCountResult, 1)
	countRequest := TokenCountRequest{
		Model: request.Model, System: request.System, Contents: request.Contents, Tools: request.Tools,
	}
	go func() {
		count, err := c.CountTokensForAccount(countContext, request.AccountID, countRequest)
		results <- tokenCountResult{count: count, err: err}
		close(results)
	}()
	return results, cancel
}

// stopSequenceEmitter 在 stop sequence 处截断正文，非正文事件前补发暂存文本，命中时记录序列并返回 errStopSequenceMatched
func stopSequenceEmitter(matcher *stopSequenceMatcher, forward func(Event) error, matched *string) func(Event) error {
	return func(event Event) error {
		if matcher == nil {
			return forward(event)
		}
		if pending := matcher.boundary(event.Kind); pending != "" {
			if err := forward(Event{Kind: EventText, ProviderModel: event.ProviderModel, Text: pending}); err != nil {
				return err
			}
		}
		if event.Kind != EventText {
			return forward(event)
		}
		text, sequence := matcher.write(event.Text)
		if text != "" {
			event.Text = text
			if err := forward(event); err != nil {
				return err
			}
		}
		if sequence != "" {
			*matched = sequence
			return errStopSequenceMatched
		}
		return nil
	}
}

// finishAtStopSequence 以权威输入计数补发用量，再发送 stop_sequence 终态；计数失败时只发送终态
func finishAtStopSequence(ctx context.Context, request GenerateRequest, output Output, counts <-chan tokenCountResult, sequence string, send func(Event) error) {
	select {
	case result := <-counts:
		if result.err == nil {
			if err := send(Event{Kind: EventUsage, Usage: countedCompleteUsage(request, output, result.count)}); err != nil {
				return
			}
		}
	case <-ctx.Done():
		return
	}
	_ = send(Event{Kind: EventFinish, FinishReason: "stop_sequence", StopSequence: sequence})
}

// truncateRequest 按权威计数删除最早的完整对话轮次，倍增定位后二分查找最少的删除轮数
func (c *Client) truncateRequest(ctx context.Context, request GenerateRequest, limit int64) (GenerateRequest, error) {
	starts := []int{0}
	for start := 0; ; {
		next := nextConversationTurn(request.Contents[start:])
		if next < 0 {
			break
		}
		start += next
		starts = append(starts, start)
	}
	fits := func(index int) (bool, error) {
		count, err := c.CountTokensForAccount(ctx, request.AccountID, TokenCountRequest{
			Model: request.Model, System: request.System, Contents: request.Contents[starts[index]:], Tools: request.Tools,
		})
		return err == nil && count.InputTokens <= limit, err
	}
	if ok, err := fits(0); err != nil || ok {
		return request, err
	}
	failed, fitted := 0, 1
	for {
		fitted = min(fitted, len(starts)-1)
		if fitted == failed {
			return request, fmt.Errorf("%w: 最新对话轮次超过模型上下文窗口 %d", ErrInvalidArgument, limit)
		}
		ok, err := fits(fitted)
		if err != nil {
			return request, err
		}
		if ok {
			break
		}
		failed, fitted = fitted, fitted*2
	}
	for fitted-failed > 1 {
		middle := (failed + fitted) / 2
		ok, err := fits(middle)
		if err != nil {
			return request, err
		}
		if ok {
			fitted = middle
		} else {
			failed = middle
		}
	}
	request.Contents = request.Contents[starts[fitted]:]
	return request, nil
}

// nextConversationTurn 查找保留工具调用与结果配对的下一轮用户消息
func nextConversationTurn(contents []Content) int {
	for index := 1; index < len(contents); index++ {
		if contents[index].Role == RoleUser && !slices.ContainsFunc(contents[index].Parts, func(part Part) bool { return part.FunctionResult != nil }) {
			return index
		}
	}
	return -1
}

type generationStream func(emit func(Event) error) error

// sendPlayground 编码并发送 Playground GenerateContent，返回含完成帧校验与响应体清理的流解码函数
func (c *Client) sendPlayground(ctx context.Context, request GenerateRequest, entry modelEntry, switched func(context.Context, string)) (generationStream, error) {
	reason := ""
	if request.Unary {
		reason = "Playground GenerateContent 使用服务端流，收集完成后返回"
	}
	reportUpstreamMode(ctx, "GenerateContent", "stream", 0, reason)
	runtime := RequestContext{}
	if c.contextProvider != nil {
		var err error
		runtime, err = c.contextProvider.RequestContext(ctx, request.AccountID)
		if err != nil {
			return nil, fmt.Errorf("读取 AI Studio 请求上下文: %w", err)
		}
	}
	body, proofAt, bodyParts, proofPart, meta, err := encodeGenerateContentPrepared(request, entry.defaults, runtime)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	response, err := c.doProtectedParts(ctx, request, body, proofAt, bodyParts, proofPart, meta)
	if err != nil {
		return nil, err
	}
	request.continuationProof = response.Proof
	_, originals := buildFunctionNameMap(request.Tools.Functions, request.Contents)
	return func(emit func(Event) error) error {
		return c.decodePlaygroundRounds(ctx, request, entry.defaults, runtime, response, restoreFunctionNamesMap(originals, emit), switched)
	}, nil
}

type continuationAccountsKey struct{}

// ContinuationAccounts 在续写轮或重新生成以可换账户的错误失败后返回改由其他账户发送的上下文，没有时返回 ErrNoEligibleAccount
type ContinuationAccounts func(context.Context, error) (context.Context, error)

// ContextWithContinuationAccounts 返回续写轮与重新生成可经 accounts 换账户发送的上下文
func ContextWithContinuationAccounts(ctx context.Context, accounts ContinuationAccounts) context.Context {
	return context.WithValue(ctx, continuationAccountsKey{}, accounts)
}

type regenerationAccountsKey struct{}

// RegenerationAccounts 在连接断开、上游 5xx 或 404 后返回改由能立即使用的其他账户发送的上下文，没有时返回 ErrNoEligibleAccount，原账户仍可使用
// delivered 为 false 表示调用方还没有收到事件，有其他账户时返回 err，由调用方换号
type RegenerationAccounts func(ctx context.Context, err error, delivered bool) (context.Context, error)

// ContextWithRegenerationAccounts 返回连接断开、上游 5xx 或 404 后可经 accounts 换账户发送的上下文
func ContextWithRegenerationAccounts(ctx context.Context, accounts RegenerationAccounts) context.Context {
	return context.WithValue(ctx, regenerationAccountsKey{}, accounts)
}

// continuationAccount 返回以可换账户的错误失败后改由其他账户发送的上下文，换不了时返回 nil 与结束生成的错误
func continuationAccount(ctx context.Context, err error) (context.Context, error) {
	accounts, ok := ctx.Value(continuationAccountsKey{}).(ContinuationAccounts)
	if !ok {
		return nil, err
	}
	next, switchErr := accounts(ctx, err)
	if switchErr == nil {
		return next, nil
	}
	if !errors.Is(switchErr, ErrNoEligibleAccount) {
		err = errors.Join(err, switchErr)
	}
	return nil, err
}

// regenerationAccount 返回连接断开、上游 5xx 或 404 后重新发送所用的上下文，没有能立即使用的其他账户时为 ctx，由调用方换号时为 nil
func regenerationAccount(ctx context.Context, err error, delivered bool) context.Context {
	accounts, ok := ctx.Value(regenerationAccountsKey{}).(RegenerationAccounts)
	if !ok {
		return ctx
	}
	next, switchErr := accounts(ctx, err, delivered)
	switch {
	case switchErr == nil:
		return next
	case errors.Is(switchErr, ErrNoEligibleAccount):
		return ctx
	}
	return nil
}

// resendAccount 返回续写轮发送失败后重发所用的上下文，不能重发时返回 nil 与结束生成的错误
// 连接断开或上游返回 404、协议错误码 5 且没有能立即使用的其他账户时在原账户重发一次，replayed 记下已重发
func resendAccount(ctx context.Context, err error, replayed *bool) (context.Context, error) {
	if !generationState(ctx).resendable(err) {
		return nil, NotResent(ctx, err)
	}
	if retryableAccountError(err) {
		return continuationAccount(ctx, err)
	}
	if ctx.Err() != nil || !connectionLost(err) && !generationNotFound(err) {
		return nil, err
	}
	next := regenerationAccount(ctx, err, true)
	if next == nil || next == ctx && *replayed {
		return nil, err
	}
	*replayed = *replayed || next == ctx
	return next, nil
}

// decodePlaygroundRounds 解码 GenerateContent 响应流并按上游 continuation token 自动续写
// 续写轮发送失败时经 resendAccount 换号或在原账户重发，换号后回调 switched，不能重发时返回上游错误
// 续写协议与用量合并依据见 docs/protocol.md「5. 增量流、思考、usage、来源与错误」
func (c *Client) decodePlaygroundRounds(ctx context.Context, request GenerateRequest, defaults GenerationDefaults, runtime RequestContext, response *RPCResponse, emit func(Event) error, switched func(context.Context, string)) error {
	total := int64(0)
	if defaults.ContinuedOutputTokens > 0 {
		config, err := encodeGenerationConfig(request.Config, defaults)
		if err != nil {
			response.finish(err)
			_ = response.Body.Close()
			return err
		}
		if len(config) > 3 {
			total, _ = config[3].(int64)
		}
	}
	var previous *Usage
	for {
		decoder := NewFrameDecoder()
		decoder.continuable = defaults.ContinuedOutputTokens > 0
		if len(request.System) > 0 {
			decoder.systemRoleTokens = 1
		}
		decoder.continueAtMaxTokens = int64(request.continuationRound+1)*continuationStep(request, defaults) < total
		stepLimited := request.continuationRound > 0
		forward := emit
		if previous != nil || stepLimited {
			forward = func(event Event) error {
				if previous != nil && event.Kind == EventUsage {
					merged := mergeContinuedUsage(*previous, *event.Usage)
					event.Usage = &merged
				}
				if previous != nil && event.FrameUsage != nil {
					merged := mergeContinuedUsage(*previous, *event.FrameUsage)
					event.FrameUsage = &merged
				}
				event.OutputStepLimited = stepLimited && event.Kind == EventFinish && event.FinishReason == "max_tokens"
				return emit(event)
			}
		}
		if observe := streamProgress(ctx); observe != nil {
			decoder.observeUsage = func(usage *Usage) {
				if previous != nil {
					merged := mergeContinuedUsage(*previous, *usage)
					usage = &merged
				}
				observe.usage(usage)
			}
		}
		decode := func(source io.Reader, emit func(Event) error) error {
			if err := DecodeGenerateStream(source, decoder, emit); err != nil {
				return err
			}
			return decoder.End()
		}
		if err := response.readStream(ctx, decode, forward); err != nil {
			return err
		}
		if decoder.continuation == "" {
			return nil
		}
		if decoder.usage != nil {
			merged := *decoder.usage
			if previous != nil {
				merged = mergeContinuedUsage(*previous, merged)
			}
			previous = &merged
		}
		request.continuationRound++
		request.continuationToken = decoder.continuation
		reportUpstreamMode(ctx, "GenerateContent", "stream", request.continuationRound, "")
		body, proofAt, bodyParts, proofPart, meta, err := encodeGenerateContentPrepared(request, defaults, runtime)
		if err != nil {
			return err
		}
		response, err = c.doProtectedParts(ctx, request, body, proofAt, bodyParts, proofPart, meta)
		for replayed := false; err != nil; {
			next, endErr := resendAccount(ctx, err, &replayed)
			if next == nil {
				err = endErr
				break
			}
			if next != ctx {
				ctx = next
				lease, _ := AccountLeaseFromContext(ctx)
				request.AccountID, request.continuationProof = lease.Account().ID, ""
				switched(ctx, request.AccountID)
				if c.contextProvider != nil {
					if runtime, err = c.contextProvider.RequestContext(ctx, request.AccountID); err != nil {
						return fmt.Errorf("读取 AI Studio 请求上下文: %w", err)
					}
				}
			}
			if body, proofAt, bodyParts, proofPart, meta, err = encodeGenerateContentPrepared(request, defaults, runtime); err != nil {
				return err
			}
			reportUpstreamMode(ctx, "GenerateContent", "stream", request.continuationRound, "")
			response, err = c.doProtectedParts(ctx, request, body, proofAt, bodyParts, proofPart, meta)
		}
		if err != nil {
			return err
		}
		request.continuationProof = response.Proof
	}
}

// mergeContinuedUsage 合并续写前后两轮用量，以新一轮为基础累加输出、思考与工具用量，总量为新一轮总量加上之前各轮的这三项
func mergeContinuedUsage(previous Usage, next Usage) Usage {
	if next.OutputTokensMissing {
		next.OutputTokens = max(0, next.TotalTokens-next.InputTokens-next.ToolTokens-next.ReasoningTokens)
	}
	if previous.OutputTokensMissing {
		previous.OutputTokens = max(0, previous.TotalTokens-previous.InputTokens-previous.ToolTokens-previous.ReasoningTokens)
	}
	return Usage{
		InputTokens:     next.InputTokens,
		CachedTokens:    next.CachedTokens,
		OutputTokens:    previous.OutputTokens + next.OutputTokens,
		ReasoningTokens: previous.ReasoningTokens + next.ReasoningTokens,
		ToolTokens:      previous.ToolTokens + next.ToolTokens,
		TotalTokens:     next.TotalTokens + previous.OutputTokens + previous.ReasoningTokens + previous.ToolTokens,
	}
}

// DecodeGenerateStream 按网络到达顺序解码 GenerateContent repeated 帧
func DecodeGenerateStream(source io.Reader, decoder *FrameDecoder, emit func(Event) error) error {
	return decodeGenerateItems(source, func(raw json.RawMessage) error {
		events, err := decoder.decodeValid(raw)
		if err != nil {
			return err
		}
		for _, event := range events {
			if err := emit(event); err != nil {
				return err
			}
		}
		return nil
	})
}
