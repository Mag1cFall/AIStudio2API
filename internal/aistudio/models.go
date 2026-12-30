package aistudio

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// modelStages 是 ListModels field 23 的模型阶段码对应的 Gemini API ModelStage 枚举名
var modelStages = []string{"", "UNSTABLE_EXPERIMENTAL", "EXPERIMENTAL", "PREVIEW", "STABLE", "LEGACY", "DEPRECATED", "RETIRED"}

// modelStageName 返回模型阶段码的枚举名，0 为未设置，未知码保留数值
func modelStageName(code int64) string {
	if code >= 0 && code < int64(len(modelStages)) {
		return modelStages[code]
	}
	return strconv.FormatInt(code, 10)
}

// capabilityNames 映射 ListModels field 65（row[64]）主能力码，见 docs/protocol.md「ListModels」
var capabilityNames = map[int64]string{
	1:  "chat_model",
	9:  "code_execution",
	10: "function_declarations",
	12: "google_search",
	13: "browse",
	20: "video_route",
	21: "image_route",
	25: "thinking",
	26: "live_route",
	35: "thinking_budget",
	37: "speech_route",
	43: "media_resolution",
	46: "speech_translation",
	47: "aspect_ratio",
	48: "code_assistant",
	49: "output_resolution",
	52: "thinking_level",
	53: "music_route",
	54: "image_search",
	58: "google_maps",
	59: "thinking_summaries",
	69: "agentic_video",
	74: "transcription_word_timestamps",
	76: "transcription_language_codes",
	77: "transcription_output",
	80: "transcription_speaker_labels",
	81: "transcription_custom_vocabulary",
	84: "transcription_smart",
	85: "speech_metadata",
	91: "output_continuation",
}

var aspectRatios = map[int64]string{
	1: "1:1", 2: "9:16", 3: "16:9", 4: "3:4", 5: "4:3",
	6: "3:2", 7: "2:3", 8: "5:4", 9: "4:5", 10: "21:9",
	11: "9:21", 12: "1:4", 13: "4:1", 14: "1:8", 15: "8:1",
}

var imageResolutions = map[int64]string{1: "1K", 2: "2K", 3: "4K", 4: "512", 5: "8K"}
var videoDurations = map[int64]string{1: "5", 2: "6", 3: "7", 4: "8", 5: "4"}
var videoResolutions = map[int64]string{1: "720p", 2: "1080p", 3: "4k", 4: "368p", 5: "360p"}
var videoFrameRates = map[int64]string{1: "24fps"}
var videoTasks = map[int64]string{1: "text_to_video", 2: "image_to_video", 3: "reference_to_video", 4: "edit", 5: "extend"}

// videoInputs 为视频能力 field 70[7] 中的输入方式编号，4 为起始帧与尾帧，5 为参考图
var videoInputs = map[int64]string{4: "frames", 5: "reference_images"}

// InteractionMethod 表示模型经 ListModels field 79 选定的生成接口
type InteractionMethod string

const (
	// InteractionMethodGenerateContent 表示走普通 GenerateContent 接口
	InteractionMethodGenerateContent InteractionMethod = "GenerateContent"
	// InteractionMethodCreateInteractionStream 表示走非后台 CreateInteractionStream 接口
	InteractionMethodCreateInteractionStream InteractionMethod = "CreateInteractionStream"
	// InteractionMethodCreateInteraction 表示走后台 CreateInteraction 与 GetInteractionStream 接口
	InteractionMethodCreateInteraction InteractionMethod = "CreateInteraction"
)

// InteractionTarget 表示 Interaction 请求中目标写入模型槽位还是 agent 槽位
type InteractionTarget string

const (
	// InteractionTargetNone 表示不走 Interactions API
	InteractionTargetNone InteractionTarget = ""
	// InteractionTargetModel 表示模型目标（field 79 kind == 2，写 interaction field 18）
	InteractionTargetModel InteractionTarget = "model"
	// InteractionTargetAgent 表示 agent 目标（field 79 kind == 1，写 interaction field 19）
	InteractionTargetAgent InteractionTarget = "agent"
)

// InteractionRouting 是由 ListModels field 79 换算出的生成接口与目标位置
type InteractionRouting struct {
	Method InteractionMethod
	Target InteractionTarget
}

// IsInteraction 表示模型经 Interactions API 生成
func (r InteractionRouting) IsInteraction() bool {
	return r.Method == InteractionMethodCreateInteractionStream || r.Method == InteractionMethodCreateInteraction
}

// IsStream 表示模型经 CreateInteractionStream 生成
func (r InteractionRouting) IsStream() bool {
	return r.Method == InteractionMethodCreateInteractionStream
}

// IsTask 表示模型经 CreateInteraction 创建后台任务并经 GetInteractionStream 读取结果
func (r InteractionRouting) IsTask() bool {
	return r.Method == InteractionMethodCreateInteraction
}

// IsAgent 表示目标为 agent（field 79 kind == 1）
func (r InteractionRouting) IsAgent() bool {
	return r.Target == InteractionTargetAgent
}

// IsModel 表示目标为模型（field 79 kind == 2）
func (r InteractionRouting) IsModel() bool {
	return r.Target == InteractionTargetModel
}

// ResolveInteractionRouting 按官网 _.Ol/_.Pl/Rl/_.Sl 谓词换算 ListModels field 79 的 kind 与 background
// kind=1 为 agent、kind=2 为模型，其余走 GenerateContent；见 docs/protocol.md「ListModels」
func ResolveInteractionRouting(kind int64, background bool) InteractionRouting {
	agent := kind == 1
	interaction := agent || kind == 2
	if !interaction {
		return InteractionRouting{Method: InteractionMethodGenerateContent}
	}
	target := InteractionTargetModel
	if agent {
		target = InteractionTargetAgent
	}
	if !background {
		return InteractionRouting{Method: InteractionMethodCreateInteractionStream, Target: target}
	}
	return InteractionRouting{Method: InteractionMethodCreateInteraction, Target: target}
}

// interactionRouting 返回模型在指定通道上的 Interaction 选路，全部选路判断统一经由 ResolveInteractionRouting
func interactionRouting(model Model, defaults GenerationDefaults, channel Channel) InteractionRouting {
	if channel == ChannelBuild {
		return ResolveInteractionRouting(0, false)
	}
	var kind int64
	switch {
	case model.Capabilities["interaction_agent"] || defaults.InteractionAgent:
		kind = 1
	case model.Capabilities["interaction_model"] || defaults.InteractionModel:
		kind = 2
	case model.Capabilities["interaction_stream"] || defaults.InteractionStream:
		kind = 2
	case model.Capabilities["interaction_task"] || defaults.InteractionTask:
		kind = 1
	}
	background := model.Capabilities["interaction_task"] || defaults.InteractionTask
	// 语音模型通过 GenerateContent 发送音色与朗读风格，并取得带采样率的 PCM，与官网语音页一致，见 docs/protocol.md「ListModels」
	if kind == 2 && !background && model.Capabilities["speech_route"] && slices.Contains(model.Methods, "generateContent") {
		return ResolveInteractionRouting(0, false)
	}
	return ResolveInteractionRouting(kind, background)
}

// decodeInteractionField79 解析 ListModels field 79（2 background、3 kind、5 agentModel）
// 经 ResolveInteractionRouting 换算接口与目标位置
func decodeInteractionField79(config json.RawMessage, path string, evidence json.RawMessage) (InteractionRouting, string, error) {
	if isJSONNull(config) {
		return ResolveInteractionRouting(0, false), "", nil
	}
	interaction, err := rawArray(config, path, evidence)
	if err != nil {
		return InteractionRouting{}, "", withMethod(err, "ListModels")
	}
	background, err := optionalField(interaction, 2, path, evidence, rawBool)
	if err != nil {
		return InteractionRouting{}, "", withMethod(err, "ListModels")
	}
	kind, err := optionalIntField(interaction, 3, path, evidence)
	if err != nil {
		return InteractionRouting{}, "", err
	}
	agentModel := ""
	if value := rawAt(interaction, 5); !isJSONNull(value) {
		rawModel, err := rawString(value, path+"[5]", evidence)
		if err != nil {
			return InteractionRouting{}, "", withMethod(err, "ListModels")
		}
		agentModel = strings.TrimPrefix(rawModel, "models/")
	}
	return ResolveInteractionRouting(kind, background), agentModel, nil
}

// GenerationDefaults 保存 ListModels 返回的生成默认值
type GenerationDefaults struct {
	MaxOutputTokens int64
	// MaxOutputTokensSupported 表示 ListModels 能力码含 64（请求可发送 maxOutputTokens）
	MaxOutputTokensSupported bool
	Temperature              *float64
	TopP                     *float64
	TopK                     *int
	Thinking                 bool
	ThinkingBudget           bool
	ThinkingLevel            bool
	DefaultThinkingLevel     int64
	ThinkingLevels           []int64
	// ImageRoute 表示图像生成模型（官网 GenerateContent 走扩展约束）
	ImageRoute bool
	// OutputResolution 表示支持输出分辨率（官网会带 imageConfig 与扩展槽位）
	OutputResolution bool
	// DefaultImageSize 是官网未改动分辨率时为该模型发送的分辨率（ListModels field 91），目录没有给出时为空
	DefaultImageSize string
	// ImageBackground 表示支持指定图片背景（能力码 102）
	ImageBackground bool
	// PartMediaResolution 表示可按附件设置输入分辨率（能力码 108）
	PartMediaResolution bool
	// AutoMediaProcessing 表示视频处理方式可取 AUTO（能力码 107）
	AutoMediaProcessing bool
	// AgenticVideo 表示视频处理方式可取 AGENTIC（能力码 69）
	AgenticVideo bool
	// DefaultMediaProcessing 是官网未改动视频设置时发送的视频处理方式，官网不发送时为空
	DefaultMediaProcessing string
	// EnhancedCivicAnswers 表示 ListModels 能力码含 18（官网 GenerateContent 在非音频模态下写 config[13]=1）
	EnhancedCivicAnswers bool
	// InteractionStream 表示官网经 CreateInteractionStream 生成的模型
	InteractionStream bool
	// InteractionTask 表示官网经 CreateInteraction 创建后台任务、经 GetInteractionStream 读取结果的模型
	InteractionTask bool
	// InteractionAgent 表示 field 79 kind == 1 的 agent 目标
	InteractionAgent bool
	// InteractionModel 表示 field 79 kind == 2 的模型目标
	InteractionModel bool
	// VideoOutput 表示具备次能力码 14 与 chat_model 的视频输出聊天模型（官网 _.rl）
	VideoOutput bool
	// VideoResolution 为视频输出分辨率选项中的第一项，Interaction 视频输出格式的默认分辨率
	VideoResolution string
	// ContinuedOutputTokens 表示自动续写模型的输出总上限，其他模型为 0
	ContinuedOutputTokens int64
}

type modelEntry struct {
	model    Model
	defaults GenerationDefaults
}

type modelCatalog struct {
	models  []Model
	entries map[string]modelEntry
	// shared 保持弱引用共享核心存活，直到该目录不再被任何账户持有
	shared *sharedCatalog
	// source 是解析出该目录的 ListModels 响应 JSON，仅在落盘到 catalog.json 之前暂存
	source json.RawMessage
	// bundle 是载入该目录的官网页面的前端主程序地址
	bundle string
	// defaultModel 是页面默认模型开关 45863024 的短模型名（不含 models/ 前缀）
	defaultModel string
}

// catalogInterner 在单次 parseModelCatalog 内复用重复字符串、音色列表与语言列表，解析结束后即释放
type catalogInterner struct {
	strs      map[string]string
	voices    map[string][]VoiceDetail
	languages map[string][]Language
	names     map[string][]string
}

func newCatalogInterner() *catalogInterner {
	return &catalogInterner{
		strs:      make(map[string]string, 256),
		voices:    make(map[string][]VoiceDetail, 8),
		languages: make(map[string][]Language, 8),
		names:     make(map[string][]string, 16),
	}
}

func (in *catalogInterner) str(s string) string {
	if s == "" || in == nil {
		return s
	}
	if cached, ok := in.strs[s]; ok {
		return cached
	}
	in.strs[s] = s
	return s
}

func concatSlices[T any](a, b []T) []T {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := make([]T, len(a)+len(b))
	copy(out, a)
	copy(out[len(a):], b)
	return out
}

// ParseModels 解码 ListModels 的数组协议
func ParseModels(source io.Reader) ([]Model, error) {
	catalog, err := parseModelCatalog(source)
	if err != nil {
		return nil, err
	}
	return cloneModels(catalog.models), nil
}

func parseModelCatalog(source io.Reader) (modelCatalog, error) {
	raw, err := io.ReadAll(newSparseJSONReader(source))
	if err != nil {
		return modelCatalog{}, fmt.Errorf("读取 ListModels: %w", err)
	}
	return parseModelCatalogBytes(raw, true)
}

// parseModelCatalogBytes 解析已规范化的 ListModels JSON 字节；keepSource 为真时暂留 source 供落盘
func parseModelCatalogBytes(raw []byte, keepSource bool) (modelCatalog, error) {
	key := sha256.Sum256(raw)
	if shared, ok := lookupSharedModelCatalog(key); ok {
		catalog := modelCatalog{models: shared.models, entries: shared.entries, shared: shared}
		if keepSource {
			catalog.source = raw
		}
		return catalog, nil
	}
	root, err := rawArray(raw, "$", raw)
	if err != nil {
		return modelCatalog{}, withMethod(err, "ListModels")
	}
	if len(root) == 0 || isJSONNull(root[0]) {
		return modelCatalog{}, &ProtocolEvidenceError{Method: "ListModels", Path: "$[0]", Detail: "缺少模型列表", Raw: raw}
	}
	rows, err := rawArray(root[0], "$[0]", raw)
	if err != nil {
		return modelCatalog{}, withMethod(err, "ListModels")
	}
	intern := newCatalogInterner()
	shared := &sharedCatalog{
		models:  make([]Model, 0, len(rows)),
		entries: make(map[string]modelEntry, len(rows)),
	}
	for index, rowRaw := range rows {
		entry, err := decodeModelRow(rowRaw, index, intern)
		if err != nil {
			return modelCatalog{}, err
		}
		if _, exists := shared.entries[entry.model.ID]; exists {
			return modelCatalog{}, &ProtocolEvidenceError{Method: "ListModels", Path: fmt.Sprintf("$[0][%d][0]", index), Detail: "模型 ID 重复", Raw: rowRaw}
		}
		shared.models = append(shared.models, entry.model)
		shared.entries[entry.model.ID] = entry
	}
	for _, base := range shared.models {
		if !base.Capabilities["code_assistant"] {
			continue
		}
		entry := assistantModelEntry(shared.entries[base.ID])
		if _, exists := shared.entries[entry.model.ID]; exists {
			continue
		}
		shared.models = append(shared.models, entry.model)
		shared.entries[entry.model.ID] = entry
	}
	shared = storeSharedModelCatalog(key, shared)
	catalog := modelCatalog{models: shared.models, entries: shared.entries, shared: shared}
	if keepSource {
		catalog.source = raw
	}
	return catalog, nil
}

// decodeModelRow 解析 ListModels 单行模型（索引 = field-1），见 docs/protocol.md「ListModels」
// 主要槽位：0 ID、2 version、3 displayName、4 description、5/6 token 上限、7 methods、22 stage、
// 27 maxTemperature、38 details、47 toolCompatibility、64/74/81 能力码、65..68 音色与语言、
// 71 thinking、77 paid、78 interactionConfig、82 accessModes、88 defaultVoice、90 defaultImageSize
func decodeModelRow(raw json.RawMessage, rowIndex int, intern *catalogInterner) (modelEntry, error) {
	path := fmt.Sprintf("$[0][%d]", rowIndex)
	row, err := rawArray(raw, path, raw)
	if err != nil {
		return modelEntry{}, withMethod(err, "ListModels")
	}
	wireName, err := requiredStringField(row, 0, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	displayName, err := requiredStringField(row, 3, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	version, err := optionalStringField(row, 2, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	description, err := optionalStringField(row, 4, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	inputLimit, err := optionalIntField(row, 5, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	outputLimit, err := optionalIntField(row, 6, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	methods, err := stringSliceField(row, 7, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	for i := range methods {
		methods[i] = intern.str(methods[i])
	}
	methods = unionOrdered(nil, methods)
	capabilityCodes, err := intSliceField(row, 64, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	secondaryCodes, err := intSliceField(row, 74, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	capabilities := make(map[string]bool)
	for _, code := range capabilityCodes {
		name, known := capabilityNames[code]
		if known {
			capabilities[name] = true
		}
		capabilities[intern.str("capability_code_"+strconv.FormatInt(code, 10))] = true
	}
	for _, code := range secondaryCodes {
		capabilities[intern.str("secondary_capability_code_"+strconv.FormatInt(code, 10))] = true
	}
	// field 82 是官网新建对话时默认开启的设置与工具的能力码
	defaultCodes, err := intSliceField(row, 81, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	for _, code := range defaultCodes {
		capabilities[intern.str("default_capability_code_"+strconv.FormatInt(code, 10))] = true
	}
	accessModes, err := intSliceField(row, 82, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	paidCode, err := optionalIntField(row, 77, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	stageCode, err := optionalIntField(row, 22, path, raw)
	if err != nil {
		return modelEntry{}, err
	}
	options, err := decodeCapabilityOptions(row, path, raw, intern)
	if err != nil {
		return modelEntry{}, err
	}
	voices, err := decodeVoiceDetails(rawAt(row, 66), path+"[66]", raw, intern)
	if err != nil {
		return modelEntry{}, err
	}
	liveVoices, err := decodeVoiceDetails(rawAt(row, 65), path+"[65]", raw, intern)
	if err != nil {
		return modelEntry{}, err
	}
	languages, err := decodeLanguages(rawAt(row, 67), path+"[67]", raw, intern)
	if err != nil {
		return modelEntry{}, err
	}
	transcribeLanguages, err := decodeLanguages(rawAt(row, 68), path+"[68]", raw, intern)
	if err != nil {
		return modelEntry{}, err
	}
	languages = concatSlices(languages, transcribeLanguages)
	defaultVoice, err := decodeDefaultVoice(rawAt(row, 88), path+"[88]", raw, liveVoices, capabilities["speech_translation"], capabilities["speech_route"])
	if err != nil {
		return modelEntry{}, err
	}
	defaultVoice = intern.str(defaultVoice)
	id := strings.TrimPrefix(wireName, "models/")
	if id == "" {
		return modelEntry{}, &ProtocolEvidenceError{Method: "ListModels", Path: path + "[0]", Detail: "模型 ID 为空", Raw: raw}
	}
	model := Model{
		ID:                id,
		Name:              displayName,
		Description:       intern.str(description),
		Version:           intern.str(version),
		Stage:             modelStageName(stageCode),
		Methods:           methods,
		InputTokenLimit:   inputLimit,
		OutputTokenLimit:  outputLimit,
		Capabilities:      capabilities,
		CapabilityOptions: options,
		VoiceDetails:      concatSlices(voices, liveVoices),
		DefaultVoice:      defaultVoice,
		Languages:         languages,
		AccessModes:       accessModes,
		Paid:              paidCode == 2,
	}
	routing, agentModel, err := decodeInteractionField79(rawAt(row, 78), path+"[78]", raw)
	if err != nil {
		return modelEntry{}, err
	}
	if routing.IsInteraction() {
		capabilities["interactions_api"] = true
	}
	if routing.IsStream() {
		capabilities["interaction_stream"] = true
	}
	if routing.IsTask() {
		capabilities["interaction_task"] = true
	}
	if routing.IsAgent() {
		capabilities["interaction_agent"] = true
		model.AgentModel = agentModel
	}
	if routing.IsModel() {
		capabilities["interaction_model"] = true
	}
	if LiveInteractionModel(model) && !slices.Contains(model.Methods, "bidiGenerateContent") {
		// 官网 Live 页经 createInteractionBidiStream 提供这类模型，目录不列方法；服务以标准 Live 端点提供
		model.Methods = append(slices.Clip(model.Methods), "bidiGenerateContent")
	}
	defaults, err := decodeGenerationDefaults(row, path, raw, capabilities, routing)
	if err != nil {
		return modelEntry{}, err
	}
	if capabilities["output_continuation"] {
		defaults.ContinuedOutputTokens = inputLimit
	}
	model.Temperature, model.TopP, model.TopK = defaults.Temperature, defaults.TopP, defaults.TopK
	if field := rawAt(row, 27); !isJSONNull(field) {
		value, err := rawFloat64(field, path+"[27]", raw)
		if err != nil {
			return modelEntry{}, withMethod(err, "ListModels")
		}
		model.MaxTemperature = &value
	}
	compatibility, err := decodeToolCompatibility(rawAt(row, 47), path+"[47]", raw)
	if err != nil {
		return modelEntry{}, err
	}
	model.ToolCompatibility = compatibility
	if model.Details, err = decodeModelDetails(rawAt(row, 38), path+"[38]", raw); err != nil {
		return modelEntry{}, err
	}
	if defaults.ThinkingLevel {
		for _, level := range defaults.ThinkingLevels {
			if name, ok := buildThinkingLevels[level]; ok {
				model.ThinkingLevels = append(model.ThinkingLevels, name)
			}
		}
		model.DefaultThinkingLevel = buildThinkingLevels[defaults.DefaultThinkingLevel]
	}
	if defaults.ThinkingBudget {
		if model.ThinkingBudget, err = decodeThinkingBudget(rawAt(row, 71), path+"[71]", raw); err != nil {
			return modelEntry{}, err
		}
	}
	return modelEntry{model: model, defaults: defaults}, nil
}

// decodeThinkingBudget 解析 field 72 的思考预算：field 1 默认值、2 上限、3 下限、4 能否关闭思考
func decodeThinkingBudget(value json.RawMessage, path string, evidence json.RawMessage) (*ThinkingBudget, error) {
	if isJSONNull(value) {
		return nil, nil
	}
	message, err := rawArray(value, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	budget := &ThinkingBudget{}
	for index, target := range []**int64{&budget.Default, &budget.Max, &budget.Min} {
		if field := rawAt(message, index); !isJSONNull(field) {
			number, err := rawInt64(field, fmt.Sprintf("%s[%d]", path, index), evidence)
			if err != nil {
				return nil, withMethod(err, "ListModels")
			}
			*target = &number
		}
	}
	if field := rawAt(message, 3); !isJSONNull(field) {
		flag, err := rawInt64(field, path+"[3]", evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		disable := flag != 0
		budget.CanDisable = &disable
	}
	return budget, nil
}

// toolNames 是 ListModels field 48 工具兼容对中的工具编号
var toolNames = map[int64]string{
	1: "code_execution", 2: "function_declarations", 3: "structured_output", 5: "google_search",
	6: "url_context", 7: "image_search", 8: "google_maps",
}

// decodeToolCompatibility 解析 field 48 的工具兼容对，未知编号写为 tool_<N>
func decodeToolCompatibility(value json.RawMessage, path string, evidence json.RawMessage) ([][2]string, error) {
	if isJSONNull(value) {
		return nil, nil
	}
	message, err := rawArray(value, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	if isJSONNull(rawAt(message, 0)) {
		return nil, nil
	}
	pairs, err := rawArray(rawAt(message, 0), path+"[0]", evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	name := func(code int64) string {
		if known, ok := toolNames[code]; ok {
			return known
		}
		return "tool_" + strconv.FormatInt(code, 10)
	}
	result := make([][2]string, 0, len(pairs))
	for index, pair := range pairs {
		pairPath := fmt.Sprintf("%s[0][%d]", path, index)
		fields, err := rawArray(pair, pairPath, evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		first, err := optionalIntField(fields, 0, pairPath, evidence)
		if err != nil {
			return nil, err
		}
		second, err := optionalIntField(fields, 1, pairPath, evidence)
		if err != nil {
			return nil, err
		}
		result = append(result, [2]string{name(first), name(second)})
	}
	return result, nil
}

func decodeCapabilityOptions(row []json.RawMessage, path string, evidence json.RawMessage, intern *catalogInterner) (map[string][]string, error) {
	options := make(map[string][]string)
	aliases, err := decodeAliases(rawAt(row, 56), path+"[56]", evidence)
	if err != nil {
		return nil, err
	}
	appendOption(options, "aliases", aliases)
	voices, err := decodeFirstStrings(rawAt(row, 66), path+"[66]", evidence, intern)
	if err != nil {
		return nil, err
	}
	liveVoices, err := decodeFirstStrings(rawAt(row, 65), path+"[65]", evidence, intern)
	if err != nil {
		return nil, err
	}
	appendOption(options, "voices", concatSlices(voices, liveVoices))
	languages, err := decodeFirstStrings(rawAt(row, 67), path+"[67]", evidence, intern)
	if err != nil {
		return nil, err
	}
	transcribeLanguages, err := decodeFirstStrings(rawAt(row, 68), path+"[68]", evidence, intern)
	if err != nil {
		return nil, err
	}
	appendOption(options, "languages", concatSlices(languages, transcribeLanguages))
	imageRatios, err := decodeMappedCodes(rawAt(row, 75), path+"[75]", evidence, aspectRatios)
	if err != nil {
		return nil, err
	}
	appendOption(options, "image_aspect_ratios", imageRatios)
	imageSizes, err := decodeMappedCodes(rawAt(row, 76), path+"[76]", evidence, imageResolutions)
	if err != nil {
		return nil, err
	}
	appendOption(options, "image_output_resolutions", imageSizes)
	videoRaw := rawAt(row, 70)
	if !isJSONNull(videoRaw) {
		video, err := rawArray(videoRaw, path+"[70]", evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		ratios, err := decodeMappedCodes(rawAt(video, 4), path+"[70][4]", evidence, aspectRatios)
		if err != nil {
			return nil, err
		}
		appendOption(options, "video_aspect_ratios", ratios)
		durations, err := decodeMappedCodes(rawAt(video, 5), path+"[70][5]", evidence, videoDurations)
		if err != nil {
			return nil, err
		}
		appendOption(options, "video_durations_seconds", durations)
		resolutions, err := decodeMappedCodes(rawAt(video, 9), path+"[70][9]", evidence, videoResolutions)
		if err != nil {
			return nil, err
		}
		selectable, err := decodeMappedCodes(rawAt(video, 7), path+"[70][7]", evidence, map[int64]string{3: "resolution"})
		if err != nil {
			return nil, err
		}
		if len(resolutions) == 0 && len(selectable) > 0 {
			// 视频能力含编号 3 而未列出分辨率时，官网提供 720p、1080p、4k
			resolutions = []string{"720p", "1080p", "4k"}
		}
		appendOption(options, "video_output_resolutions", resolutions)
		inputs, err := decodeMappedCodes(rawAt(video, 7), path+"[70][7]", evidence, videoInputs)
		if err != nil {
			return nil, err
		}
		appendOption(options, "video_inputs", inputs)
		// field 70[10] 为时长滑块的下限、上限、步长与默认值，记为 名称=秒数
		durationRange, err := decodeMappedCodes(rawAt(video, 10), path+"[70][10]", evidence, nil)
		if err != nil {
			return nil, err
		}
		for index, name := range []string{"min", "max", "step", "default"} {
			if index < len(durationRange) {
				durationRange[index] = name + "=" + durationRange[index]
			}
		}
		appendOption(options, "video_duration_range", durationRange)
		frameRates, err := decodeMappedCodes(rawAt(video, 11), path+"[70][11]", evidence, videoFrameRates)
		if err != nil {
			return nil, err
		}
		appendOption(options, "video_frame_rates", frameRates)
	}
	tasks, err := decodeMappedCodes(rawAt(row, 84), path+"[84]", evidence, videoTasks)
	if err != nil {
		return nil, err
	}
	appendOption(options, "video_tasks", tasks)
	if len(options) == 0 {
		return nil, nil
	}
	return options, nil
}

// defaultMediaProcessing 按官网取视频的默认处理方式：默认开启的能力码含 107 为 AUTO，含 69 为 AGENTIC，两种都支持而都不默认开启时为 STATIC，其余模型不发送
func defaultMediaProcessing(capabilities map[string]bool) string {
	auto, agentic := capabilities["capability_code_107"], capabilities["agentic_video"]
	switch {
	case auto && capabilities["default_capability_code_107"]:
		return "AUTO"
	case agentic && capabilities["default_capability_code_69"]:
		return "AGENTIC"
	case auto && agentic:
		return "STATIC"
	}
	return ""
}

// decodeGenerationDefaults 从 ListModels 行提取生成默认值：6 maxOutput、8..10 temp/topP/topK、
// 70[9] 默认视频分辨率、71[5..6] 默认与可选思考档位、90 默认图片分辨率
func decodeGenerationDefaults(row []json.RawMessage, path string, evidence json.RawMessage, capabilities map[string]bool, routing InteractionRouting) (GenerationDefaults, error) {
	defaults := GenerationDefaults{
		Thinking: capabilities["thinking"], ThinkingBudget: capabilities["thinking_budget"],
		ThinkingLevel: capabilities["thinking_level"], DefaultThinkingLevel: 2,
		ImageRoute: capabilities["image_route"], OutputResolution: capabilities["output_resolution"], ImageBackground: capabilities["capability_code_102"],
		PartMediaResolution: capabilities["capability_code_108"], AutoMediaProcessing: capabilities["capability_code_107"],
		AgenticVideo: capabilities["agentic_video"], DefaultMediaProcessing: defaultMediaProcessing(capabilities),
		EnhancedCivicAnswers: capabilities["capability_code_18"], MaxOutputTokensSupported: capabilities["capability_code_64"],
		InteractionStream: routing.IsStream(), InteractionTask: routing.IsTask(),
		InteractionAgent: routing.IsAgent(), InteractionModel: routing.IsModel(),
		VideoOutput: capabilities["secondary_capability_code_14"] && capabilities["chat_model"],
	}
	maxOutput, err := optionalIntField(row, 6, path, evidence)
	if err != nil {
		return GenerationDefaults{}, err
	}
	defaults.MaxOutputTokens = maxOutput
	imageSize, err := optionalIntField(row, 90, path, evidence)
	if err != nil {
		return GenerationDefaults{}, err
	}
	defaults.DefaultImageSize = imageResolutions[imageSize]
	if raw := rawAt(row, 8); !isJSONNull(raw) {
		value, err := rawFloat64(raw, path+"[8]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		defaults.Temperature = &value
	}
	if raw := rawAt(row, 9); !isJSONNull(raw) {
		value, err := rawFloat64(raw, path+"[9]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		defaults.TopP = &value
	}
	if raw := rawAt(row, 10); !isJSONNull(raw) {
		value, err := rawInt64(raw, path+"[10]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		converted := int(value)
		defaults.TopK = &converted
	}
	if video := rawAt(row, 70); !isJSONNull(video) {
		items, err := rawArray(video, path+"[70]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		resolutions, err := decodeMappedCodes(rawAt(items, 9), path+"[70][9]", evidence, videoResolutions)
		if err != nil {
			return GenerationDefaults{}, err
		}
		if len(resolutions) > 0 {
			defaults.VideoResolution = resolutions[0]
		}
	}
	if raw := rawAt(row, 71); !isJSONNull(raw) {
		thinking, err := rawArray(raw, path+"[71]", evidence)
		if err != nil {
			return GenerationDefaults{}, withMethod(err, "ListModels")
		}
		level, err := optionalIntField(thinking, 5, path+"[71]", evidence)
		if err != nil {
			return GenerationDefaults{}, err
		}
		if level > 0 {
			defaults.DefaultThinkingLevel = level
		}
		levels, err := intSliceField(thinking, 6, path+"[71]", evidence)
		if err != nil {
			return GenerationDefaults{}, err
		}
		defaults.ThinkingLevels = levels
	}
	return defaults, nil
}

// loadModels 以账户会话页面最近一次载入时的 ListModels 响应载入账户目录
func (c *Client) loadModels(ctx context.Context, accountID string) (modelCatalog, error) {
	if _, _, err := c.loadPageCatalog(ctx, accountID, false); err != nil {
		return modelCatalog{}, err
	}
	c.catalogMu.RLock()
	defer c.catalogMu.RUnlock()
	return c.catalogs[accountID], nil
}

// setModelCatalog 采用账户目录缓存恢复的 ListModels 目录
func (c *Client) setModelCatalog(accountID string, catalog modelCatalog) {
	c.catalogMu.Lock()
	c.catalogs[accountID] = catalog
	c.catalogMu.Unlock()
}

// accountModels 返回账户当前目录中的模型
func (c *Client) accountModels(accountID string) []Model {
	c.catalogMu.RLock()
	defer c.catalogMu.RUnlock()
	return cloneModels(c.catalogs[accountID].models)
}

// modelCatalogSource 返回账户最近一次 ListModels 的响应 JSON
func (c *Client) modelCatalogSource(accountID string) json.RawMessage {
	c.catalogMu.RLock()
	defer c.catalogMu.RUnlock()
	return c.catalogs[accountID].source
}

// clearModelCatalogSource 清除已落盘账户目录的原始 ListModels 响应字节，避免闲置常驻内存
func (c *Client) clearModelCatalogSource(accountID string) {
	c.catalogMu.Lock()
	if catalog, ok := c.catalogs[accountID]; ok && len(catalog.source) > 0 {
		catalog.source = nil
		c.catalogs[accountID] = catalog
	}
	c.catalogMu.Unlock()
}

// modelCatalogDefaultModel 返回账户最近一次页面载入下发的默认对话模型短名（不含 models/ 前缀）
func (c *Client) modelCatalogDefaultModel(accountID string) string {
	c.catalogMu.RLock()
	defer c.catalogMu.RUnlock()
	return c.catalogs[accountID].defaultModel
}

func (c *Client) modelEntry(ctx context.Context, accountID string, modelID string) (modelEntry, error) {
	normalized := strings.TrimPrefix(modelID, "models/")
	c.catalogMu.RLock()
	catalog, found := c.catalogs[accountID]
	entry, exists := catalog.lookup(normalized)
	c.catalogMu.RUnlock()
	if found && exists {
		return entry, nil
	}
	catalog, err := c.loadModels(ctx, accountID)
	if err != nil {
		return modelEntry{}, err
	}
	entry, exists = catalog.lookup(normalized)
	if !exists {
		return modelEntry{}, fmt.Errorf("%w: %s", ErrModelNotFound, normalized)
	}
	return entry, nil
}

func (catalog modelCatalog) lookup(modelID string) (modelEntry, bool) {
	if entry, exists := catalog.entries[modelID]; exists {
		return entry, true
	}
	for _, model := range catalog.models {
		if modelMatchesID(model, modelID) {
			return catalog.entries[model.ID], true
		}
	}
	return modelEntry{}, false
}

func requiredStringField(row []json.RawMessage, index int, path string, evidence json.RawMessage) (string, error) {
	value, err := optionalStringField(row, index, path, evidence)
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", &ProtocolEvidenceError{Method: "ListModels", Path: fmt.Sprintf("%s[%d]", path, index), Detail: "必需字符串为空", Raw: evidence}
	}
	return value, nil
}

// optionalField 用 read 解码 row 中下标为 index 的字段，字段缺失或为 null 时返回零值，path 为 row 的路径
func optionalField[T any](row []json.RawMessage, index int, path string, evidence json.RawMessage, read func(json.RawMessage, string, json.RawMessage) (T, error)) (T, error) {
	raw := rawAt(row, index)
	if isJSONNull(raw) {
		var zero T
		return zero, nil
	}
	return read(raw, path+"["+strconv.Itoa(index)+"]", evidence)
}

func optionalStringField(row []json.RawMessage, index int, path string, evidence json.RawMessage) (string, error) {
	value, err := optionalField(row, index, path, evidence, rawString)
	return value, withMethod(err, "ListModels")
}

func optionalIntField(row []json.RawMessage, index int, path string, evidence json.RawMessage) (int64, error) {
	value, err := optionalField(row, index, path, evidence, rawInt64)
	return value, withMethod(err, "ListModels")
}

// sliceField 用 read 逐项解码 row 中下标为 index 的数组字段，字段缺失或为 null 时返回 nil
func sliceField[T any](row []json.RawMessage, index int, path string, evidence json.RawMessage, read func(json.RawMessage, string, json.RawMessage) (T, error)) ([]T, error) {
	items, err := optionalField(row, index, path, evidence, rawArray)
	if err != nil || items == nil {
		return nil, withMethod(err, "ListModels")
	}
	values := make([]T, 0, len(items))
	for itemIndex, item := range items {
		value, err := read(item, fmt.Sprintf("%s[%d][%d]", path, index, itemIndex), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		values = append(values, value)
	}
	return values, nil
}

func stringSliceField(row []json.RawMessage, index int, path string, evidence json.RawMessage) ([]string, error) {
	return sliceField(row, index, path, evidence, rawString)
}

func intSliceField(row []json.RawMessage, index int, path string, evidence json.RawMessage) ([]int64, error) {
	return sliceField(row, index, path, evidence, rawInt64)
}

func decodeAliases(raw json.RawMessage, path string, evidence json.RawMessage) ([]string, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	if len(items) > 0 && len(items[0]) > 0 && items[0][0] == '"' {
		name, err := rawString(items[0], path+"[0]", evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		return []string{strings.TrimPrefix(name, "models/")}, nil
	}
	aliases := make([]string, 0, len(items))
	for index, item := range items {
		pair, err := rawArray(item, fmt.Sprintf("%s[%d]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		if len(pair) == 0 {
			continue
		}
		name, err := rawString(pair[0], fmt.Sprintf("%s[%d][0]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		aliases = append(aliases, strings.TrimPrefix(name, "models/"))
	}
	return aliases, nil
}

// decodeVoiceDetails 读取 field 67（TTS）或 field 66（Live）的音色介绍：名称、试听地址、音高、描述列表、语言、口音、性别、特质与用途
func decodeVoiceDetails(raw json.RawMessage, path string, evidence json.RawMessage, intern *catalogInterner) ([]VoiceDetail, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	if intern != nil {
		if cached, ok := intern.voices[string(raw)]; ok {
			return cached, nil
		}
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	voices := make([]VoiceDetail, 0, len(items))
	for index, item := range items {
		itemPath := fmt.Sprintf("%s[%d]", path, index)
		row, err := rawArray(item, itemPath, evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		text := func(field int) (string, error) {
			value := rawAt(row, field)
			if isJSONNull(value) {
				return "", nil
			}
			result, err := rawString(value, fmt.Sprintf("%s[%d]", itemPath, field), evidence)
			return intern.str(result), withMethod(err, "ListModels")
		}
		var voice VoiceDetail
		if voice.Name, err = text(0); err != nil {
			return nil, err
		}
		if voice.SampleURL, err = text(1); err != nil {
			return nil, err
		}
		if voice.Pitch, err = text(2); err != nil {
			return nil, err
		}
		if voice.Name == "" {
			continue
		}
		if descriptions := rawAt(row, 3); !isJSONNull(descriptions) {
			list, err := rawArray(descriptions, itemPath+"[3]", evidence)
			if err != nil {
				return nil, withMethod(err, "ListModels")
			}
			voice.Descriptions = make([]string, 0, len(list))
			for position, entry := range list {
				description, err := rawString(entry, fmt.Sprintf("%s[3][%d]", itemPath, position), evidence)
				if err != nil {
					return nil, withMethod(err, "ListModels")
				}
				voice.Descriptions = append(voice.Descriptions, intern.str(description))
			}
		}
		if voice.Locale, err = text(4); err != nil {
			return nil, err
		}
		if voice.Accent, err = text(5); err != nil {
			return nil, err
		}
		if voice.Gender, err = text(6); err != nil {
			return nil, err
		}
		if voice.Trait, err = text(7); err != nil {
			return nil, err
		}
		if voice.UseCase, err = text(8); err != nil {
			return nil, err
		}
		voices = append(voices, voice)
	}
	if intern != nil {
		intern.voices[string(raw)] = voices
	}
	return voices, nil
}

// decodeDefaultVoice 返回 Live 或 TTS 模型的默认音色（ListModels field 89）
// Live 取第一项（缺失时对话模型取 Live 音色首项，翻译模型返回空），TTS 取第二项（缺失返回空）
func decodeDefaultVoice(raw json.RawMessage, path string, evidence json.RawMessage, liveVoices []VoiceDetail, translation, speech bool) (string, error) {
	if len(liveVoices) == 0 && !speech {
		return "", nil
	}
	if !isJSONNull(raw) {
		defaults, err := rawArray(raw, path, evidence)
		if err != nil {
			return "", withMethod(err, "ListModels")
		}
		index := 0
		if len(liveVoices) == 0 {
			index = 1
		}
		if name := rawAt(defaults, index); !isJSONNull(name) {
			value, err := rawString(name, fmt.Sprintf("%s[%d]", path, index), evidence)
			return value, withMethod(err, "ListModels")
		}
	}
	if len(liveVoices) == 0 || translation {
		return "", nil
	}
	return liveVoices[0].Name, nil
}

// decodeLanguages 解析 ListModels field 68 的 [语言代码, 显示名] 列表
func decodeLanguages(raw json.RawMessage, path string, evidence json.RawMessage, intern *catalogInterner) ([]Language, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	if intern != nil {
		if cached, ok := intern.languages[string(raw)]; ok {
			return cached, nil
		}
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	languages := make([]Language, 0, len(items))
	for index, item := range items {
		itemPath := fmt.Sprintf("%s[%d]", path, index)
		row, err := rawArray(item, itemPath, evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		var language Language
		if value := rawAt(row, 0); !isJSONNull(value) {
			if language.Code, err = rawString(value, itemPath+"[0]", evidence); err != nil {
				return nil, withMethod(err, "ListModels")
			}
			language.Code = intern.str(language.Code)
		}
		if value := rawAt(row, 1); !isJSONNull(value) {
			if language.Name, err = rawString(value, itemPath+"[1]", evidence); err != nil {
				return nil, withMethod(err, "ListModels")
			}
			language.Name = intern.str(language.Name)
		}
		if language.Code != "" {
			languages = append(languages, language)
		}
	}
	if intern != nil {
		intern.languages[string(raw)] = languages
	}
	return languages, nil
}

func decodeFirstStrings(raw json.RawMessage, path string, evidence json.RawMessage, intern *catalogInterner) ([]string, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	if intern != nil {
		if cached, ok := intern.names[string(raw)]; ok {
			return cached, nil
		}
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	values := make([]string, 0, len(items))
	for index, item := range items {
		row, err := rawArray(item, fmt.Sprintf("%s[%d]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		if len(row) == 0 || isJSONNull(row[0]) {
			continue
		}
		value, err := rawString(row[0], fmt.Sprintf("%s[%d][0]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		values = append(values, intern.str(value))
	}
	if intern != nil {
		intern.names[string(raw)] = values
	}
	return values, nil
}

// decodeMappedCodes 把枚举数组按 mapping 换成名称，mapping 为 nil 时保留数值
func decodeMappedCodes(raw json.RawMessage, path string, evidence json.RawMessage, mapping map[int64]string) ([]string, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "ListModels")
	}
	values := make([]string, 0, len(items))
	for index, item := range items {
		code, err := rawInt64(item, fmt.Sprintf("%s[%d]", path, index), evidence)
		if err != nil {
			return nil, withMethod(err, "ListModels")
		}
		if mapping == nil {
			values = append(values, strconv.FormatInt(code, 10))
		} else if value, exists := mapping[code]; exists {
			values = append(values, value)
		}
	}
	return values, nil
}

func appendOption(options map[string][]string, key string, values []string) {
	if len(values) > 0 {
		options[key] = values
	}
}

// cloneModel 返回与 model 不共享方法、能力与选项切片和映射的副本
func cloneModel(model Model) Model {
	result := model
	result.Methods = append([]string{}, model.Methods...)
	result.AccessModes = append([]int64(nil), model.AccessModes...)
	result.ThinkingLevels = append([]string(nil), model.ThinkingLevels...)
	result.ToolCompatibility = append([][2]string(nil), model.ToolCompatibility...)
	result.Capabilities = maps.Clone(model.Capabilities)
	if model.CapabilityOptions != nil {
		result.CapabilityOptions = make(map[string][]string, len(model.CapabilityOptions))
		for key, value := range model.CapabilityOptions {
			result.CapabilityOptions[key] = append([]string(nil), value...)
		}
	}
	return result
}

func cloneModels(models []Model) []Model {
	result := make([]Model, len(models))
	for index, model := range models {
		result[index] = cloneModel(model)
	}
	return result
}

func withMethod(err error, method string) error {
	if evidence, ok := err.(*ProtocolEvidenceError); ok {
		copy := *evidence
		copy.Method = method
		return &copy
	}
	return err
}
