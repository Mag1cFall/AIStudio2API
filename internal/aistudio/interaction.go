package aistudio

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
)

// interactionThinkingLevels 将内部思考档位映射为 Interaction 枚举 1..5
// 映射关系：minimal(4)->1、low(1)->2、medium(2)->3、high(3)->4、extra_high(5)->5
var interactionThinkingLevels = map[int64]int64{4: 1, 1: 2, 2: 3, 3: 4, 5: 5}

// interactionCancelTimeout 是取消后台任务的期限，包含等待账户请求槽位的时间
const interactionCancelTimeout = time.Minute

// 对齐官网 GetInteractionStream 退避重连参数：
// 1s -> 2s -> 4s -> 8s -> 16s -> 30s 上限，75%–100% 抖动；RPC 码 4 与 16 的重连合计最多 3 次，码 16 只在该次取流持续满 1 分钟后失败时重连；
// 建流 403 短竞态单独限制次数避免确定性权限错误长时间空等
var (
	interactionStreamMaxRetries                = 5
	interactionStreamMaxDeadlineAuthRetries    = 3
	interactionStreamUnauthenticatedRetryAfter = time.Minute
	interactionStreamMaxForbiddenRetries       = 3
	interactionStreamRetryBase                 = time.Second
	interactionStreamRetryCap                  = 30 * time.Second
	interactionStreamRetryJitter               = func() float64 { return 0.75 + 0.25*rand.Float64() }
)

// 对齐官网 CancelInteraction 遇 RPC 码 5（NOT_FOUND）时自首次发送起 2 秒内的重试窗口与退避参数
var (
	interactionCancelRetryWindow = 2 * time.Second
	interactionCancelRetryBase   = time.Second
	interactionCancelRetryCap    = 8 * time.Second
)

// interactionTerminalError 标记云端 Interaction 已进入终态（failed / cancelled），
// 避免同任务重连或对已结束的任务再发送 CancelInteraction
type interactionTerminalError struct {
	err *RPCError
}

func (e *interactionTerminalError) Error() string { return e.err.Error() }

func (e *interactionTerminalError) Unwrap() error { return e.err }

func unwrapInteractionTerminalError(err error) (error, bool) {
	var terminal *interactionTerminalError
	if errors.As(err, &terminal) {
		return terminal.err, true
	}
	return err, false
}

// interactionMediaMIME 按 content delta 索引（1 图片、2 音频、3 PDF、4 视频）定义 MIME 枚举与缺省类型
// 依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
var interactionMediaMIME = map[int]interactionMIME{
	1: {codes: map[int64]string{1: "image/png", 2: "image/jpeg", 3: "image/webp", 4: "image/heic", 5: "image/heif", 7: "image/gif", 8: "image/bmp", 9: "image/tiff"}, unlisted: "image/jpeg"},
	2: {codes: map[int64]string{1: "audio/wav", 2: "audio/mp3", 3: "audio/aiff", 4: "audio/aac", 5: "audio/ogg", 6: "audio/flac", 7: "audio/mpeg", 8: "audio/m4a", 9: "audio/l16", 10: "audio/s16le", 11: "audio/opus", 12: "audio/alaw", 13: "audio/mulaw"}, unlisted: "audio/wav"},
	3: {codes: map[int64]string{1: "application/pdf"}, unlisted: "application/pdf"},
	4: {codes: map[int64]string{1: "video/mp4", 2: "video/mpeg", 3: "video/mpg", 4: "video/mov", 5: "video/avi", 6: "video/x-flv", 7: "video/webm", 8: "video/wmv", 9: "video/3gpp"}, unlisted: "video/mp4"},
}

// interactionImageCode 返回内联图片的 MIME 枚举，MIME 不在图片枚举表中时返回 false
func interactionImageCode(mime string) (int64, bool) {
	lower := strings.ToLower(strings.TrimSpace(mime))
	for code, value := range interactionMediaMIME[1].codes {
		if value == lower {
			return code, true
		}
	}
	return 0, false
}

// interactionInline 表示附件经 Interaction 模型路径与官网一样以内联数据发送：图片枚举表中的图片，以及模型轮中回放的音频
func interactionInline(role Role, mime string) bool {
	_, ok := interactionImageCode(mime)
	return ok || role == RoleAssistant && strings.HasPrefix(strings.ToLower(mime), "audio/")
}

// interactionMIME 是一类媒体的 MIME 枚举与枚举缺省或不在表中时的 MIME
type interactionMIME struct {
	codes    map[int64]string
	unlisted string
}

// interactionStatusHTTP 把流尾 google.rpc 状态码换算为 HTTP 状态
var interactionStatusHTTP = map[int64]int{
	3: http.StatusBadRequest, 4: http.StatusGatewayTimeout, 5: http.StatusNotFound, 7: http.StatusForbidden,
	8: http.StatusTooManyRequests, 9: http.StatusBadRequest, 13: http.StatusInternalServerError,
	14: http.StatusServiceUnavailable, 16: http.StatusUnauthorized,
}

// interactionVideoAspectRatios 是 Interaction 视频输出格式的宽高比枚举
var interactionVideoAspectRatios = map[string]int64{"16:9": 1, "9:16": 2}

// interactionVideoResolutions 是 Interaction 视频输出格式的分辨率枚举
var interactionVideoResolutions = map[string]int64{"360p": 1, "720p": 2, "1080p": 3, "4k": 4}

// interactionVideoTasks 是 Interaction 视频任务枚举，名称取 Interactions API video_config.task
var interactionVideoTasks = map[string]int64{"text_to_video": 1, "image_to_video": 2, "reference_to_video": 3, "edit": 4, "extend": 5}

// thinkingLevelCode 把目录中保存的思考档位名称换算回 ListModels 数值码
func thinkingLevelCode(name string) int64 {
	for code, label := range buildThinkingLevels {
		if strings.EqualFold(label, strings.TrimSpace(name)) {
			return code
		}
	}
	return 0
}

// modelGenerationDefaults 从 Model 还原 Interaction 编码所需的生成默认值
func modelGenerationDefaults(model Model) GenerationDefaults {
	defaults := GenerationDefaults{
		MaxOutputTokens:          model.OutputTokenLimit,
		MaxOutputTokensSupported: model.Capabilities["capability_code_64"],
		Temperature:              model.Temperature,
		TopP:                     model.TopP,
		TopK:                     model.TopK,
		Thinking:                 model.Capabilities["thinking"],
		ThinkingBudget:           model.Capabilities["thinking_budget"],
		ThinkingLevel:            model.Capabilities["thinking_level"],
		DefaultThinkingLevel:     2,
		ImageRoute:               model.Capabilities["image_route"],
		OutputResolution:         model.Capabilities["output_resolution"],
		EnhancedCivicAnswers:     model.Capabilities["capability_code_18"],
		InteractionStream:        model.Capabilities["interaction_stream"],
		InteractionTask:          model.Capabilities["interaction_task"],
		InteractionAgent:         model.Capabilities["interaction_agent"],
		InteractionModel:         model.Capabilities["interaction_model"],
		VideoOutput:              model.Capabilities["secondary_capability_code_14"] && model.Capabilities["chat_model"],
	}
	if code := thinkingLevelCode(model.DefaultThinkingLevel); code > 0 {
		defaults.DefaultThinkingLevel = code
	}
	for _, name := range model.ThinkingLevels {
		if code := thinkingLevelCode(name); code > 0 {
			defaults.ThinkingLevels = append(defaults.ThinkingLevels, code)
		}
	}
	if resolutions := model.CapabilityOptions["video_output_resolutions"]; len(resolutions) > 0 {
		defaults.VideoResolution = resolutions[0]
	}
	return defaults
}

// EncodeCreateInteractionStreamRequest 编码 CreateInteractionStream 正文，返回 proof（field 5）偏移与绑定文本
// 见 docs/protocol.md「Omni Interaction」
func EncodeCreateInteractionStreamRequest(request GenerateRequest, defaults GenerationDefaults) ([]byte, int, []Content, error) {
	capabilities := map[string]bool{}
	if defaults.VideoOutput || defaults.VideoResolution != "" {
		capabilities["secondary_capability_code_14"] = true
		capabilities["chat_model"] = true
	}
	if defaults.Thinking {
		capabilities["thinking"] = true
	}
	if defaults.ThinkingLevel {
		capabilities["thinking_level"] = true
	}
	model := Model{
		ID:               strings.TrimPrefix(strings.TrimSpace(request.Model), "models/"),
		OutputTokenLimit: defaults.MaxOutputTokens,
		Temperature:      defaults.Temperature,
		TopP:             defaults.TopP,
		TopK:             defaults.TopK,
		Capabilities:     capabilities,
	}
	route := interactionRouting(model, defaults, ChannelPlayground)
	if !route.IsStream() {
		kind := int64(2)
		if route.IsAgent() {
			kind = 1
		}
		route = ResolveInteractionRouting(kind, false)
	}
	return encodeInteractionRequest(request, model, defaults, route)
}

// EncodeCreateInteractionRequest 编码 CreateInteraction 后台任务请求数组
// 按 ListModels field 79 选路写入模型目标（field 18）或 agent 目标（field 19），返回正文、WAA proof 偏移与绑定内容
func EncodeCreateInteractionRequest(request GenerateRequest, model Model) ([]byte, int, []Content, error) {
	defaults := modelGenerationDefaults(model)
	route := interactionRouting(model, defaults, ChannelPlayground)
	if !route.IsTask() {
		kind := int64(1)
		if route.IsModel() {
			kind = 2
		}
		route = ResolveInteractionRouting(kind, true)
	}
	return encodeInteractionRequest(request, model, defaults, route)
}

// encodeInteractionRequest 统一编码 CreateInteractionStream 与 CreateInteraction 请求
// 按 route.Target 写入模型（field 18）或 agent（field 19），按 route.Method 选择流式或后台任务信封
func encodeInteractionRequest(request GenerateRequest, model Model, defaults GenerationDefaults, route InteractionRouting) ([]byte, int, []Content, error) {
	wire, binding, err := buildInteractionRequestWire(request, model, defaults, route)
	if err != nil {
		return nil, 0, nil, err
	}
	body, proofAt, err := marshalWAAArray(wire, 5)
	return body, proofAt, binding, err
}

func encodeInteractionRequestParts(request GenerateRequest, model Model, defaults GenerationDefaults, route InteractionRouting) ([]byte, int, [][]byte, int, []Content, error) {
	wire, binding, err := buildInteractionRequestWire(request, model, defaults, route)
	if err != nil {
		return nil, 0, nil, -1, nil, err
	}
	if hasLargeRawBase64(request.Contents) {
		parts, proofPart, err := marshalWAAArrayParts(wire, 5)
		return nil, 0, parts, proofPart, binding, err
	}
	body, proofAt, err := marshalWAAArray(wire, 5)
	return body, proofAt, nil, -1, binding, err
}

// buildInteractionRequestWire 构造外层信封 [streamFlag, 1, taskFlag, interaction, waaProof, 1]
// 流式模式 field 1=1 且 field 3=nil，后台任务模式 field 1=nil 且 field 3=1；field 5（idx 4）留空供填入 WAA proof
func buildInteractionRequestWire(request GenerateRequest, model Model, defaults GenerationDefaults, route InteractionRouting) ([]any, []Content, error) {
	streamFlag, taskFlag := any(nil), any(int64(1))
	if route.IsStream() {
		streamFlag, taskFlag = int64(1), nil
	}
	if route.IsAgent() {
		interaction, binding, err := encodeAgentInteraction(request, model)
		if err != nil {
			return nil, nil, err
		}
		return []any{streamFlag, int64(1), taskFlag, interaction, nil, int64(1)}, binding, nil
	}
	interaction, binding, err := encodeModelInteraction(request, model, defaults)
	if err != nil {
		return nil, nil, err
	}
	// 官网音乐页的外层 field 2 为空
	second := any(int64(1))
	if model.Capabilities["music_route"] {
		second = nil
	}
	return []any{streamFlag, second, taskFlag, interaction, nil, int64(1)}, binding, nil
}

// encodeModelInteraction 编码 ListModels field 79 kind == 2 模型目标的 Interaction 正文
// 模型目标写入 field 18（idx 17）并保留多轮历史，响应格式写入 field 54/55，视频聊天模型另写 config field 25（idx 24）
// 依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
func encodeModelInteraction(request GenerateRequest, model Model, defaults GenerationDefaults) ([]any, []Content, error) {
	if request.AgentConfig != nil {
		return nil, nil, fmt.Errorf("模型 %s 不接受 agent_config", request.Model)
	}
	contents := request.Contents
	var priorCallNames map[string]string
	continued := request.PreviousInteractionID != ""
	if continued {
		// 续接上游 interaction 时只发送最后一个模型轮之后的新输入与工具结果，保留前序调用名供结果补齐
		priorCallNames = functionCallNames(request.Contents)
		contents = AgentInput(request.Contents, true)
	}
	functionNames, _ := buildFunctionNameMap(request.Tools.Functions, request.Contents)
	system := request.systemWithFunctionNames(functionNames)
	if model.Capabilities["music_route"] {
		contents, system = promptWithSystem(contents, system), nil
	}
	nativeTools := model.Capabilities["function_declarations"]
	steps, binding, hasModelTurn, err := encodeInteractionStepsWithNames(contents, nativeTools, continued, priorCallNames, functionNames)
	if err != nil {
		return nil, nil, err
	}
	level, err := interactionThinkingLevel(request.Config, defaults)
	if err != nil {
		return nil, nil, err
	}
	if requested := request.Config.MaxOutputTokens; requested != nil && *requested <= 0 {
		return nil, nil, fmt.Errorf("max output tokens %d 超出模型范围 1-%d", *requested, defaults.MaxOutputTokens)
	}
	var maxOutput int64
	if defaults.MaxOutputTokensSupported && (defaults.MaxOutputTokens > 0 || request.Config.MaxOutputTokens != nil) {
		maxOutput = defaults.MaxOutputTokens
		if request.Config.MaxOutputTokens != nil {
			maxOutput = *request.Config.MaxOutputTokens
		}
		if defaults.MaxOutputTokens > 0 && maxOutput > defaults.MaxOutputTokens {
			maxOutput = defaults.MaxOutputTokens
		}
	}
	isVideo := defaults.VideoOutput || defaults.VideoResolution != "" || (model.Capabilities["secondary_capability_code_14"] && model.Capabilities["chat_model"])
	var video []any
	var task int64
	if isVideo {
		video, task, err = interactionVideoFormat(request.Config.VideoConfig, defaults.VideoResolution)
		if err != nil {
			return nil, nil, err
		}
	}
	// GenerationConfig：按能力码写入 idx 0 温度、1 topP、2 seed、5 思考档位、6 思考摘要、7 输出上限、12 图像、24 视频任务
	config := make([]any, 25)
	if model.Capabilities["capability_code_62"] {
		if temperature := cmp.Or(request.Config.Temperature, defaults.Temperature); temperature != nil {
			if *temperature < 0 || *temperature > 2 {
				return nil, nil, fmt.Errorf("temperature 必须在 0 到 2 之间")
			}
			config[0] = *temperature
		}
	}
	if model.Capabilities["capability_code_23"] {
		if topP := cmp.Or(request.Config.TopP, defaults.TopP); topP != nil {
			if *topP < 0 || *topP > 1 {
				return nil, nil, fmt.Errorf("top_p 必须在 0 到 1 之间")
			}
			config[1] = *topP
		}
	}
	if request.Config.Seed != nil {
		config[2] = *request.Config.Seed
	}
	if level != 0 {
		config[5] = level
	}
	if defaults.Thinking || defaults.ThinkingLevel || len(defaults.ThinkingLevels) > 0 {
		config[6] = int64(1)
	}
	if maxOutput > 0 {
		config[7] = maxOutput
	}
	var image ImageConfig
	if request.Config.ImageConfig != nil {
		image = *request.Config.ImageConfig
	}
	aspect := ""
	if model.Capabilities["aspect_ratio"] && !isVideo {
		aspect = strings.TrimSpace(image.AspectRatio)
	}
	resolution := ""
	if model.Capabilities["output_resolution"] {
		switch resolution = strings.TrimSpace(image.ImageSize); {
		case strings.EqualFold(resolution, "auto"):
			resolution = ""
		case resolution == "" && !isVideo:
			resolution = defaults.DefaultImageSize
		}
	}
	// ImageConfig：宽高比、分辨率与任务（upscale=1、svg_layering=2）
	imageConfig := []any{emptyNil(aspect), emptyNil(resolution), nil, nil, nil}
	if taskCode, ok := imageTasks[image.Task]; ok {
		imageConfig[4] = taskCode
	}
	if imageConfig = trimWireNil(imageConfig); len(imageConfig) > 0 {
		config[12] = imageConfig
	}
	if isVideo && (!hasModelTurn || task != 0) {
		config[24] = []any{}
		if task != 0 {
			config[24] = []any{task}
		}
	}
	config = trimWireNil(config)

	responseMIME := strings.TrimSpace(request.Config.ResponseMIMEType)
	var textFormat []any
	if schema := request.Config.responseSchema(); len(schema) > 0 {
		if _, err := encodeResponseSchema(schema); err != nil {
			return nil, nil, fmt.Errorf("response schema: %w", err)
		}
		if responseMIME == "" {
			responseMIME = "application/json"
		}
		schemaRaw := schema
		if len(request.Config.ResponseSchema) > 0 {
			schemaRaw, err = normalizeInteractionSchema(schema)
			if err != nil {
				return nil, nil, fmt.Errorf("response schema: %w", err)
			}
		}
		if strings.EqualFold(responseMIME, "application/json") && bytes.HasPrefix(bytes.TrimSpace(schemaRaw), []byte("{")) {
			schemaStruct, err := encodeWireStructJSON(schemaRaw)
			if err != nil {
				return nil, nil, fmt.Errorf("response schema: %w", err)
			}
			textFormat = []any{int64(1), schemaStruct}
		} else {
			system = append(slices.Clone(system), describedSchema("", schema))
			if mimeCode := interactionTextMIMEType(responseMIME); mimeCode != 0 {
				textFormat = []any{mimeCode}
			}
		}
	} else if mimeCode := interactionTextMIMEType(responseMIME); mimeCode != 0 {
		textFormat = []any{mimeCode}
	}
	var tools []any
	if !isVideo && request.Tools.ToolConfig.Mode != "none" {
		tools, err = interactionToolsWithNames(request.Tools, model, false, functionNames)
		if err != nil {
			return nil, nil, err
		}
	}
	var modalities []int64
	if len(request.Config.ResponseModalities) > 0 || model.Capabilities["music_route"] {
		modalities, err = encodeResponseModalities(EffectiveResponseModalities(request.Config.ResponseModalities, model))
		if err != nil {
			return nil, nil, err
		}
	}

	interaction := make([]any, 55)
	if text := strings.TrimSpace(SystemText(system)); text != "" {
		interaction[6] = text
	}
	if len(tools) > 0 {
		interaction[7] = tools
	}
	if len(modalities) > 0 {
		interaction[13] = modalities
	}
	if request.PreviousInteractionID != "" {
		interaction[16] = request.PreviousInteractionID
	}
	target := []any{wireModelName(request.Model)}
	if len(config) > 0 {
		target = append(target, config)
	}
	interaction[17] = target
	interaction[26] = []any{steps}
	// field 54 (ResponseFormatList)：文本格式写 field 2，视频输出聊天模型非编辑任务写 field 4
	var formats []any
	if len(textFormat) > 0 {
		formats = append(formats, []any{nil, textFormat})
	}
	if isVideo && task != interactionVideoTasks["edit"] && interactionVideoFormatNonEmpty(video) {
		formats = append(formats, []any{nil, nil, nil, video})
	}
	// ImageResponseFormat：field 1 为 MIME（1=JPEG、2=PNG），field 6 为背景枚举
	// 仅有图片格式时置于 field 55（idx 54），另有其他格式时并入 field 54（idx 53）列表
	imageFormat := make([]any, 6)
	switch image.OutputMIME {
	case "image/jpeg":
		imageFormat[0] = int64(1)
	case "image/png":
		imageFormat[0] = int64(2)
	}
	if background, ok := imageBackgrounds[image.Background]; ok && defaults.ImageBackground {
		imageFormat[5] = background
	}
	if imageFormat = trimWireNil(imageFormat); len(imageFormat) > 0 && !isVideo {
		format := []any{nil, nil, imageFormat}
		if len(formats) == 0 {
			interaction[54] = format
		} else {
			formats = append(formats, format)
		}
	}
	if len(formats) > 0 {
		interaction[53] = []any{formats}
	}
	return trimWireNil(interaction), binding, nil
}

// promptWithSystem 把系统指令文本写在第一个用户轮的开头，供不接受系统指令的音乐模型使用
func promptWithSystem(contents []Content, system []string) []Content {
	text := strings.TrimSpace(SystemText(system))
	index := slices.IndexFunc(contents, func(content Content) bool { return content.Role == RoleUser })
	if text == "" || index < 0 {
		return contents
	}
	contents = slices.Clone(contents)
	parts := slices.Clone(contents[index].Parts)
	if first := slices.IndexFunc(parts, func(part Part) bool { return part.Text != "" && !part.Thought }); first >= 0 {
		parts[first].Text = text + "\n\n" + parts[first].Text
	} else {
		parts = append([]Part{{Text: text}}, parts...)
	}
	contents[index].Parts = parts
	return contents
}

// interactionTextMIMEType 将文本响应 MIME 映射为 TextResponseFormat.mimeType 枚举（1 JSON、2 纯文本）
func interactionTextMIMEType(mime string) int64 {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "application/json":
		return 1
	case "text/plain":
		return 2
	default:
		return 0
	}
}

// normalizeInteractionSchema 清理 OpenAPI Schema 空值与整数写法，并复用 validationSchema 转换大写类型名与 nullable
func normalizeInteractionSchema(raw json.RawMessage) (json.RawMessage, error) {
	cleaned, err := cleanSchemaInput(raw, true)
	if err != nil {
		return nil, err
	}
	return json.Marshal(validationSchema(decodeSchemaValue(cleaned)))
}

// encodeAgentInteraction 编码 ListModels field 79 kind == 1 agent 目标的 Interaction 正文（写入 field 19）
// 依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
func encodeAgentInteraction(request GenerateRequest, model Model) ([]any, []Content, error) {
	agent := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	// kind 是该 agent 的 agent_config 类型：带默认模型的 agent 为 antigravity，其余为 deep-research
	kind := "deep-research"
	if model.AgentModel != "" {
		kind = "antigravity"
	}
	if config := request.AgentConfig; config != nil && config.Type != kind {
		return nil, nil, fmt.Errorf("agent_config.type %q 与 agent %s 不匹配，应为 %q", config.Type, agent, kind)
	}
	continued := request.PreviousInteractionID != ""
	steps, binding, _, err := encodeInteractionSteps(AgentInput(request.Contents, continued), false, continued, nil)
	if err != nil {
		return nil, nil, err
	}
	tools, err := interactionTools(request.Tools, model, true)
	if err != nil {
		return nil, nil, err
	}
	interaction := make([]any, 27)
	if system := strings.TrimSpace(SystemText(request.System)); system != "" {
		interaction[6] = system
	}
	if len(tools) > 0 {
		interaction[7] = tools
	}
	// field 17 为续接的上一轮 interaction ID
	if request.PreviousInteractionID != "" {
		interaction[16] = request.PreviousInteractionID
	}
	// field 19 为 agent 目标：field 1 agent 名称，Deep Research 的 field 3 为 agent 配置
	target := []any{agent, nil, deepResearchConfig(request.AgentConfig)}
	if model.AgentModel != "" {
		// Antigravity：field 12 为所选模型与 token 上限
		target = target[:1]
		if config := request.AgentConfig; config != nil && (config.Model != "" || config.MaxTotalTokens > 0) {
			antigravity := make([]any, 7)
			if config.Model != "" {
				antigravity[0] = strings.TrimPrefix(config.Model, "models/")
			}
			if config.MaxTotalTokens > 0 {
				antigravity[6] = config.MaxTotalTokens
			}
			target = append(target, make([]any, 11)...)
			target[11] = antigravity
		}
	}
	if request.Environment != nil || model.AgentModel != "" {
		if err := setInteractionEnvironment(interaction, request.Environment); err != nil {
			return nil, nil, err
		}
	}
	interaction[18] = target
	interaction[26] = []any{steps}
	return interaction, binding, nil
}

func interactionVideoFormatNonEmpty(format []any) bool {
	for _, item := range format {
		if item != nil {
			return true
		}
	}
	return false
}

// interactionVideoFormat 编码 VideoResponseFormat（idx 3 宽高比、4 时长秒数、5 分辨率）并返回任务枚举
// 宽高比与分辨率取最接近的上游枚举，未设置分辨率时取模型默认分辨率
func interactionVideoFormat(config *VideoConfig, resolution string) ([]any, int64, error) {
	format := []any{nil, nil, nil, nil, nil, nil}
	if value, ok := interactionVideoResolutions[resolution]; ok {
		format[5] = value
	}
	if config == nil {
		return format, 0, nil
	}
	if config.AspectRatio != "" {
		ratio, ok := AspectRatioLog(config.AspectRatio)
		if !ok {
			return nil, 0, fmt.Errorf("无法解析视频宽高比 %q", config.AspectRatio)
		}
		format[3] = interactionVideoAspectRatios[NearestOption(ratio, slices.Collect(maps.Keys(interactionVideoAspectRatios)), AspectRatioLog)]
	}
	if config.DurationSeconds < 0 {
		return nil, 0, fmt.Errorf("视频时长不能为负数")
	}
	if config.DurationSeconds > 0 {
		format[4] = []any{config.DurationSeconds}
	}
	if config.Resolution != "" {
		height, ok := videoResolutionHeight(config.Resolution)
		if !ok {
			return nil, 0, fmt.Errorf("无法解析视频分辨率 %q", config.Resolution)
		}
		format[5] = interactionVideoResolutions[NearestOption(height, slices.Collect(maps.Keys(interactionVideoResolutions)), videoResolutionHeight)]
	}
	if config.Task == "" {
		return format, 0, nil
	}
	task, ok := interactionVideoTasks[strings.ToLower(config.Task)]
	if !ok {
		return nil, 0, fmt.Errorf("video task 必须是 text_to_video、image_to_video、reference_to_video、edit 或 extend")
	}
	return format, task, nil
}

// functionCallNames 收集对话中带 ID 的函数调用名称，供带 previous_interaction_id 续接时补齐工具结果名称
func functionCallNames(contents []Content) map[string]string {
	names := make(map[string]string)
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.FunctionCall != nil && part.FunctionCall.ID != "" {
				names[part.FunctionCall.ID] = part.FunctionCall.Name
			}
		}
	}
	return names
}

// encodeInteractionSteps 将规范消息编码为 Interaction input steps，并返回参与 WAA 绑定的内容
// field 1 为 user、field 2 为 model，nativeTools 为真时支持 field 4 tool_call 与 field 5 tool_result
func encodeInteractionSteps(contents []Content, nativeTools bool, continued bool, priorCallNames map[string]string) ([]any, []Content, bool, error) {
	return encodeInteractionStepsWithNames(contents, nativeTools, continued, priorCallNames, nil)
}

func encodeInteractionStepsWithNames(contents []Content, nativeTools bool, continued bool, priorCallNames map[string]string, names map[string]string) ([]any, []Content, bool, error) {
	if !nativeTools {
		var err error
		contents, err = transcribeFunctionParts(contents)
		if err != nil {
			return nil, nil, false, fmt.Errorf("Interaction 模型的 %w", err)
		}
	}
	wire := make([]any, 0, len(contents))
	binding := make([]Content, 0, len(contents))
	hasModelTurn := false
	var currentRole bool
	var currentParts []any
	var currentHasStep bool
	flushText := func() {
		if !currentHasStep || len(currentParts) == 0 {
			currentHasStep = false
			currentParts = nil
			return
		}
		if currentRole {
			wire = append(wire, []any{nil, []any{currentParts}})
			hasModelTurn = true
		} else {
			wire = append(wire, []any{[]any{currentParts}})
		}
		currentHasStep = false
		currentParts = nil
	}
	appendTextPart := func(model bool, part any) {
		if currentHasStep && currentRole != model {
			flushText()
		}
		currentRole = model
		currentHasStep = true
		currentParts = append(currentParts, part)
	}
	var carried []any
	var carriedBinding []Part
	// callSeq 为不带 ID 的调用生成序号，pendingCalls 与 pendingCodes 是尚未收到结果的函数调用与代码执行
	callSeq := 0
	type pendingCall struct{ id, name string }
	var pendingCalls []pendingCall
	var pendingCodes []string
	for index, content := range contents {
		if content.Role != RoleUser && content.Role != RoleAssistant && content.Role != RoleTool {
			return nil, nil, false, fmt.Errorf("Interaction 模型不接受 %s 消息", content.Role)
		}
		model := content.Role == RoleAssistant
		if nativeTools && content.Role == RoleUser && !slices.ContainsFunc(content.Parts, func(part Part) bool { return part.FunctionResult != nil }) {
			pendingCalls = nil
		}
		bindingParts := make([]Part, 0, len(content.Parts))
		if !model && len(carried) > 0 {
			for _, item := range carried {
				appendTextPart(false, item)
			}
			bindingParts = append(bindingParts, carriedBinding...)
			carried, carriedBinding = nil, nil
		}
		// signature 是本轮函数调用之前待写出的思考签名，signed 表示本轮已写出签名步骤
		signature, signed := "", false
		for _, part := range content.Parts {
			if part.Text == "" && part.ThoughtSignature != "" && part.InlineData == nil && part.File == nil && part.FunctionCall == nil && part.FunctionResult == nil &&
				part.ExecutableCode == nil && part.CodeExecutionResult == nil && part.ToolCall == nil && part.ToolResponse == nil {
				signature = part.ThoughtSignature
				continue
			}
			if part.Thought {
				if part.ThoughtSignature != "" {
					signature = part.ThoughtSignature
				}
				continue
			}
			switch {
			case part.VideoMetadata != nil || part.MediaProcessing != "":
				return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d] 不接受视频截取、采样、处理方式与处理步骤", index)
			case !nativeTools && (part.ToolCall != nil || part.ToolResponse != nil):
				step := part.ToolCall
				if step == nil {
					step = part.ToolResponse
				}
				return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d] 不接受服务端工具步骤 %s", index, step.Type)
			case nativeTools && part.FunctionCall != nil:
				flushText()
				// 函数调用历史前写出思考步骤签名（step field 3 -> field 1），本轮首个调用无签名时写占位签名
				sig := cmp.Or(part.ThoughtSignature, part.FunctionCall.ThoughtSignature, signature)
				signature = ""
				if sig == "" && !signed {
					sig = "skip_thought_signature_validator"
				}
				if sig != "" {
					wire = append(wire, []any{nil, nil, []any{sig}})
					signed = true
				}
				id := part.FunctionCall.ID
				if id == "" {
					callSeq++
					id = fmt.Sprintf("call_%d", callSeq)
				}
				pendingCalls = append(pendingCalls, pendingCall{id: id, name: part.FunctionCall.Name})
				step, err := encodeInteractionFunctionCall(part.FunctionCall, id, names)
				if err != nil {
					return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d]: %w", index, err)
				}
				wire = append(wire, step)
				hasModelTurn = true
			case nativeTools && part.FunctionResult != nil:
				// 按 ID、唯一待完成调用、函数名依次匹配待完成调用
				// 无匹配时改写为文本转录，续接上游 interaction 且带函数名时保留为工具结果步骤
				id, name := part.FunctionResult.ID, part.FunctionResult.Name
				match := slices.IndexFunc(pendingCalls, func(call pendingCall) bool {
					return id != "" && call.id == id
				})
				if match < 0 && len(pendingCalls) == 1 && (name == "" || name == pendingCalls[0].name) {
					match = 0
				}
				if match < 0 && name != "" {
					match = slices.IndexFunc(pendingCalls, func(call pendingCall) bool {
						return call.name == name
					})
				}
				if match >= 0 {
					id, name = pendingCalls[match].id, cmp.Or(name, pendingCalls[match].name)
					pendingCalls = slices.Delete(pendingCalls, match, match+1)
				} else if continued {
					name = cmp.Or(name, priorCallNames[id])
				}
				if match < 0 && (!continued || name == "") {
					transcript, err := ToolPartTranscript(part)
					if err != nil {
						return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d]: %w", index, err)
					}
					appendTextPart(model, []any{[]any{transcript}})
					bindingParts = append(bindingParts, Part{Text: transcript})
					continue
				}
				flushText()
				if id == "" {
					callSeq++
					id = fmt.Sprintf("call_%d", callSeq)
				}
				step, err := encodeInteractionFunctionResult(part.FunctionResult, id, name, names)
				if err != nil {
					return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d]: %w", index, err)
				}
				wire = append(wire, step)
			case nativeTools && part.ExecutableCode != nil:
				flushText()
				id := part.ExecutableCode.ID
				if id == "" {
					callSeq++
					id = fmt.Sprintf("code_%d", callSeq)
				}
				pendingCodes = append(pendingCodes, id)
				wire = append(wire, encodeInteractionExecutableCode(part.ExecutableCode, id))
				hasModelTurn = true
			case nativeTools && part.CodeExecutionResult != nil:
				flushText()
				id := part.CodeExecutionResult.ID
				if match := slices.Index(pendingCodes, id); match >= 0 {
					pendingCodes = slices.Delete(pendingCodes, match, match+1)
				} else if id == "" && len(pendingCodes) > 0 {
					id, pendingCodes = pendingCodes[0], pendingCodes[1:]
				}
				if id == "" {
					callSeq++
					id = fmt.Sprintf("code_%d", callSeq)
				}
				wire = append(wire, encodeInteractionCodeResult(part.CodeExecutionResult, id))
			case nativeTools && part.ToolCall != nil && part.ToolCall.Type == "GOOGLE_SEARCH_WEB":
				flushText()
				wire = append(wire, encodeInteractionServerToolCall(part.ToolCall))
				hasModelTurn = true
			case nativeTools && part.ToolResponse != nil && part.ToolResponse.Type == "GOOGLE_SEARCH_WEB":
				flushText()
				wire = append(wire, encodeInteractionServerToolResponse(part.ToolResponse))
			case part.ExecutableCode != nil || part.CodeExecutionResult != nil || part.ToolCall != nil || part.ToolResponse != nil:
				// 其余服务端工具步骤与非原生工具模型的代码执行转录为文本
				transcript, err := ToolPartTranscript(part)
				if err != nil {
					return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d]: %w", index, err)
				}
				appendTextPart(model, []any{[]any{transcript}})
				bindingParts = append(bindingParts, Part{Text: transcript})
			case part.Text != "" && part.InlineData == nil && part.File == nil:
				if part.ThoughtSignature != "" {
					signature = part.ThoughtSignature
				}
				appendTextPart(model, []any{[]any{part.Text}})
				bindingParts = append(bindingParts, Part{Text: part.Text})
			case part.File != nil && strings.TrimSpace(part.File.ID) != "" && part.Text == "":
				// Content field 9 为 Drive 文件引用
				file := []any{nil, nil, nil, nil, nil, nil, nil, nil, []any{strings.TrimSpace(part.File.ID)}}
				if model {
					carried = append(carried, file)
				} else {
					appendTextPart(false, file)
				}
			case part.InlineData != nil:
				// 模型轮的 SVG 分层输出附带 PNG 预览图，跳过不编码的 SVG
				if model && strings.EqualFold(part.InlineData.MIME, "image/svg+xml") {
					continue
				}
				code, ok := interactionImageCode(part.InlineData.MIME)
				if !ok && model && strings.HasPrefix(strings.ToLower(part.InlineData.MIME), "audio/") {
					// 模型轮的音频与官网多轮一样先写思考签名步骤，再以 Content field 3 内联回放，值为 MIME 枚举、Base64 数据与 field 7 的 MIME
					flushText()
					if sig := cmp.Or(part.ThoughtSignature, signature); sig != "" {
						wire = append(wire, []any{nil, nil, []any{sig}})
						signature = ""
					}
					_, audioCode, _ := interactionMediaCode(part.InlineData.MIME)
					appendTextPart(true, []any{nil, nil, []any{audioCode, BlobBase64JSON{blob: part.InlineData}, nil, nil, nil, nil, part.InlineData.MIME}})
					bindingParts = append(bindingParts, Part{InlineData: part.InlineData})
					continue
				}
				if !ok {
					return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d] 内联附件只接受图片，收到 %s", index, part.InlineData.MIME)
				}
				// 内联图片位于 Content field 2，值为 MIME 枚举与 Base64 数据，与官网一样以 Base64 参与 binding
				media := []any{nil, []any{code, BlobBase64JSON{blob: part.InlineData}}}
				if model {
					carried = append(carried, media)
					carriedBinding = append(carriedBinding, Part{InlineData: part.InlineData})
				} else {
					appendTextPart(false, media)
					bindingParts = append(bindingParts, Part{InlineData: part.InlineData})
				}
			default:
				return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d] 只接受文本、附件与工具 part", index)
			}
		}
		if len(bindingParts) > 0 {
			binding = append(binding, Content{Role: content.Role, Parts: bindingParts})
		}
	}
	flushText()
	if len(wire) == 0 {
		return nil, nil, false, fmt.Errorf("CreateInteractionStream contents 不能为空")
	}
	return wire, binding, hasModelTurn, nil
}

// encodeInteractionFunctionCall 将函数调用编码为 step field 4（idx 3）-> field 3（idx 2）
func encodeInteractionFunctionCall(call *FunctionCall, id string, names map[string]string) ([]any, error) {
	args := map[string]any{}
	if trimmed := strings.TrimSpace(string(call.Arguments)); trimmed != "" {
		if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
			return nil, fmt.Errorf("function call %q arguments: %w", call.Name, err)
		}
	}
	fn := []any{mapWireFunctionName(names, call.Name), encodeWireStruct(args)}
	return []any{nil, nil, nil, []any{id, nil, fn}}, nil
}

// encodeInteractionFunctionResult 将函数结果编码为 step field 5（idx 4）-> field 3（idx 2）
// 结果体 idx 1 为函数名，JSON 对象写入 idx 9（Struct），其余字符串写入 idx 11
func encodeInteractionFunctionResult(result *FunctionResult, id string, name string, names map[string]string) ([]any, error) {
	if name != "" {
		name = mapWireFunctionName(names, name)
	}
	gw := make([]any, 12)
	if name != "" {
		gw[1] = name
	}
	trimmed := strings.TrimSpace(string(result.Content))
	if trimmed == "" {
		gw[9] = encodeWireStruct(map[string]any{})
	} else {
		var parsed any
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
			switch typed := parsed.(type) {
			case map[string]any:
				gw[9] = encodeWireStruct(typed)
			case string:
				gw[11] = typed
			default:
				gw[11] = trimmed
			}
		} else {
			gw[11] = trimmed
		}
	}
	return []any{nil, nil, nil, nil, []any{id, nil, trimWireNil(gw)}}, nil
}

// encodeInteractionExecutableCode 将代码执行编码为 step field 4（idx 3）-> field 4（idx 3）
func encodeInteractionExecutableCode(code *ExecutableCode, id string) []any {
	lang := int64(0)
	if strings.EqualFold(code.Language, "python") {
		lang = 1
	}
	return []any{nil, nil, nil, []any{id, nil, nil, []any{[]any{lang, code.Code}}}}
}

// encodeInteractionCodeResult 将代码执行结果编码为 step field 5（idx 4）-> field 4（idx 3）
func encodeInteractionCodeResult(result *CodeExecutionResult, id string) []any {
	var isError any
	if result.Outcome != "" && result.Outcome != "OUTCOME_OK" {
		isError = true
	}
	return []any{nil, nil, nil, nil, []any{id, nil, nil, trimWireNil([]any{result.Output, isError})}}
}

// encodeInteractionServerToolCall 将 Google Search 服务端工具调用编码为 step field 4 -> field 7
func encodeInteractionServerToolCall(step *ServerToolStep) []any {
	var data struct {
		Queries []string `json:"queries"`
	}
	_ = json.Unmarshal(step.Data, &data)
	queries := make([]any, 0, len(data.Queries))
	for _, query := range data.Queries {
		queries = append(queries, query)
	}
	return []any{nil, nil, nil, []any{step.ID, nil, nil, nil, nil, nil, []any{[]any{queries}}}}
}

// encodeInteractionServerToolResponse 将 Google Search 服务端工具结果编码为 step field 5 -> field 6
func encodeInteractionServerToolResponse(step *ServerToolStep) []any {
	var data struct {
		SearchSuggestions string `json:"search_suggestions"`
		Results           []struct {
			SearchSuggestions string `json:"search_suggestions"`
		} `json:"results"`
	}
	_ = json.Unmarshal(step.Data, &data)
	entries := make([]any, 0, len(data.Results)+1)
	if data.SearchSuggestions != "" {
		entries = append(entries, []any{nil, nil, nil, nil, data.SearchSuggestions})
	}
	for _, item := range data.Results {
		entries = append(entries, []any{nil, nil, nil, nil, item.SearchSuggestions})
	}
	return []any{nil, nil, nil, nil, []any{step.ID, nil, nil, nil, nil, []any{entries}}}
}

// parseReasoningEffortLevel 把规范化后的 reasoning effort 映射到内部档位编码，空值返回 ok=false
func parseReasoningEffortLevel(effort string, xhighLevel int64) (int64, bool, error) {
	switch effort {
	case "":
		return 0, false, nil
	case "minimal", "none":
		return 4, true, nil
	case "low":
		return 1, true, nil
	case "medium":
		return 2, true, nil
	case "high":
		return 3, true, nil
	case "xhigh", "extra_high", "max":
		return xhighLevel, true, nil
	default:
		return 0, false, fmt.Errorf("reasoning effort 必须是 none、minimal、low、medium、high、xhigh、extra_high 或 max")
	}
}

// interactionThinkingLevel 按请求的思考强度或预算选择模型支持的 Interaction thinking level，模型没有思考档位能力时与官网一样不发送并返回 0
func interactionThinkingLevel(config GenerationConfig, defaults GenerationDefaults) (int64, error) {
	level := defaults.DefaultThinkingLevel
	if parsed, ok, err := parseReasoningEffortLevel(normalizedReasoningEffort(config.ReasoningEffort), 5); err != nil {
		return 0, err
	} else if ok {
		level = parsed
	} else if config.ThinkingBudget != nil {
		level = thinkingLevelForBudget(*config.ThinkingBudget)
	}
	if !defaults.ThinkingLevel {
		return 0, nil
	}
	level = closestSupportedThinkingLevel(level, defaults.ThinkingLevels)
	wire, ok := interactionThinkingLevels[level]
	if !ok {
		return 0, fmt.Errorf("未识别的 thinking level %d", level)
	}
	return wire, nil
}

// generateInteraction 经 CreateInteractionStream 生成并映射为规范事件
func (c *Client) generateInteraction(ctx context.Context, request GenerateRequest, entry modelEntry, route InteractionRouting, apiKey string, restoring bool) (<-chan Event, error) {
	reason := ""
	if request.Unary {
		reason = "该模型使用 CreateInteractionStream，收集完成后返回"
	}
	reportUpstreamMode(ctx, "CreateInteractionStream", "stream", 0, reason)
	body, proofAt, bodyParts, proofPart, binding, err := encodeInteractionRequestParts(request, entry.model, entry.defaults, route)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	rpc := newRPCRequest("CreateInteractionStream", request.AccountID, request.ID, body, true)
	rpc.ProofAt = proofAt
	rpc.BodyParts = bodyParts
	rpc.ProofPart = proofPart
	c.applyBenefitTier(rpc.Method, request.AccountID, rpc.Header)
	bindingRequest := request
	bindingRequest.Contents = binding
	response, err := c.protected.DoProtected(ctx, bindingRequest, rpc)
	if err != nil {
		return nil, fmt.Errorf("发送 AI Studio CreateInteractionStream: %w", err)
	}
	response, err = validateRPCResponse("CreateInteractionStream", response)
	if err != nil {
		return nil, err
	}
	return c.interactionEvents(ctx, request, entry, "CreateInteractionStream", response, nil, apiKey, restoring)
}

// interactionTask 是 CreateInteraction 后台任务的上游 interaction ID、所属账户、是否为 agent 目标与取消任务的函数
type interactionTask struct {
	id      string
	account string
	agent   bool
	cancel  func()
}

// interactionEvents 解码 Interaction 流并映射为规范事件
// 后台 agent 任务在终态附带 interaction ID 与账户；终态前取消或出错时调用 task.cancel
func (c *Client) interactionEvents(ctx context.Context, request GenerateRequest, entry modelEntry, method string, response *RPCResponse, task *interactionTask, apiKey string, restoring bool) (<-chan Event, error) {
	matcher := newStopSequenceMatcher(request.Config.StopSequences)
	var stopTokenCount <-chan tokenCountResult
	cancelTokenCount := context.CancelFunc(func() {})
	if matcher != nil {
		stopTokenCount, cancelTokenCount = c.countStopInput(ctx, request)
	}
	events := make(chan Event, 8)
	ready := make(chan error, 1)
	go func() {
		defer close(events)
		defer cancelTokenCount()
		stopClose := context.AfterFunc(ctx, func() {
			_ = response.Body.Close()
		})
		defer stopClose()
		delivered := false
		var held []Event
		var turn modelTurn
		writeEvent := func(event Event) error {
			if !delivered {
				delivered = true
				ready <- nil
			}
			event.ProviderModel = entry.model.ID
			if event.Kind == EventFinish && task != nil && task.agent {
				event.InteractionID, event.AccountID = task.id, task.account
			}
			select {
			case events <- event:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		releaseHeld := func() error {
			for _, event := range held {
				if err := writeEvent(event); err != nil {
					return err
				}
			}
			held = nil
			return nil
		}
		send := func(event Event) error {
			hiddenTool := serverToolHidden(request, event)
			if hiddenTool {
				if event.ThoughtSignature == "" {
					return nil
				}
				event = Event{Kind: EventThoughtSignature, Part: Part{ThoughtSignature: event.ThoughtSignature}}
			}
			if restoring && event.HasContent() {
				turn.parts = append(turn.parts, clonePart(event.Part))
			}
			if request.Config.HideThinking && event.Kind == EventReasoning {
				if event.ThoughtSignature == "" {
					return nil
				}
				event.Kind, event.Text = EventThoughtSignature, ""
			}
			if !delivered && event.Kind == EventThoughtSignature {
				held = append(held, event)
				return nil
			}
			if len(held) > 0 {
				if err := releaseHeld(); err != nil {
					return err
				}
			}
			return writeEvent(event)
		}
		var output Output
		var usage *Event
		finished := false
		matchedStopSequence := ""
		// forward 暂存用量，在补发 stop sequence 暂存文本后随终态发送
		forward := func(event Event) error {
			switch event.Kind {
			case EventUsage:
				usage = &event
				return nil
			case EventFinish:
				finished = true
				if usage != nil {
					if err := send(*usage); err != nil {
						return err
					}
				}
			default:
				output.Add(event)
			}
			return send(event)
		}
		emit := func(event Event) error {
			if event.Kind == EventFinish {
				finished = true
			}
			return send(event)
		}
		if matcher != nil {
			emit = stopSequenceEmitter(matcher, forward, &matchedStopSequence)
		}
		_, originals := buildFunctionNameMap(request.Tools.Functions, request.Contents)
		emit = restoreFunctionNamesMap(originals, emit)
		var err error
		defer func() {
			_, terminal := unwrapInteractionTerminalError(err)
			if !finished && !terminal && task != nil && (ctx.Err() != nil || err != nil) {
				task.cancel()
			}
		}()
		err = DecodeInteractionStream(method, observeStreamActivity(ctx, response.Body), emit)
		response.finish(err)
		if errors.Is(err, errStopSequenceMatched) {
			_ = response.Body.Close()
			if !finished && task != nil {
				task.cancel()
			}
			if len(held) > 0 {
				_ = releaseHeld()
			}
			finishAtStopSequence(ctx, request, output, stopTokenCount, matchedStopSequence, writeEvent)
			err = ctx.Err()
		} else if closeErr := response.Body.Close(); err == nil && ctx.Err() == nil {
			err = closeErr
		}
		if err == nil && finished && restoring && c.turns != nil {
			c.turns.store(apiKey, request.turnChain.tip, turn)
		}
		if err == nil || ctx.Err() != nil {
			if !delivered {
				ready <- ctx.Err()
			}
			return
		}
		if !delivered {
			ready <- err
			return
		}
		unwrapped, _ := unwrapInteractionTerminalError(err)
		_ = writeEvent(Event{Kind: EventError, Err: unwrapped})
	}()
	select {
	case err := <-ready:
		if err != nil {
			for range events {
			}
			return nil, err
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return events, nil
}

// interactionStepState 保存流式解码中单个步骤的类型与增量缓冲
type interactionStepState struct {
	kind     string
	toolType string
	callID   string
	funcName string
	argsMap  map[string]any
	argsJSON strings.Builder
	codeLang string
	codeText strings.Builder
	queries  []string
	emitted  bool
}

// interactionStreamDecoder 维护 Interaction 流式解码的步骤与签名状态
type interactionStreamDecoder struct {
	method           string
	steps            map[int64]*interactionStepState
	callSteps        map[string]*interactionStepState
	pendingSignature string
}

// flushSignature 把暂存的思考签名作为独立 EventThoughtSignature 发出
func (d *interactionStreamDecoder) flushSignature(emit func(Event) error) error {
	if d.pendingSignature == "" {
		return nil
	}
	sig := d.pendingSignature
	d.pendingSignature = ""
	return emit(Event{Kind: EventThoughtSignature, ThoughtSignature: sig})
}

// step 返回指定索引的步骤状态，不存在时按默认空步骤初始化
func (d *interactionStreamDecoder) step(index int64) *interactionStepState {
	step, ok := d.steps[index]
	if !ok {
		step = &interactionStepState{}
		d.steps[index] = step
	}
	return step
}

// DecodeInteractionStream 按网络顺序解码 CreateInteractionStream 或 GetInteractionStream 的事件与流尾状态
// 事件结构与终态映射依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
func DecodeInteractionStream(method string, source io.Reader, emit func(Event) error) error {
	reader := &streamReadRecorder{source: source}
	decoder := json.NewDecoder(newSparseJSONReader(reader))
	decoder.UseNumber()
	state := &interactionStreamDecoder{
		method:    method,
		steps:     make(map[int64]*interactionStepState),
		callSteps: make(map[string]*interactionStepState),
	}
	index := 0
	fail := func(path string, detail string) error {
		return reader.failure(method, index, &ProtocolEvidenceError{Method: method, Path: path, Detail: detail})
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return fail("$", "根值不是数组")
	}
	if !decoder.More() {
		return fail("$", "根数组缺少事件列表")
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return fail("$[0]", "事件列表不是数组")
	}
	finished := false
	for ; decoder.More(); index++ {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return fail(fmt.Sprintf("$[0][%d]", index), err.Error())
		}
		done, err := state.decodeEvent(raw, emit)
		if err != nil {
			return err
		}
		finished = finished || done
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
		return fail("$[0]", "事件列表没有正常结束")
	}
	trailing := make([]json.RawMessage, 0, 3)
	for decoder.More() {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return fail("$", err.Error())
		}
		trailing = append(trailing, raw)
	}
	if len(trailing) > 0 {
		if err := trailerError(method, trailing[0]); err != nil {
			return interactionContentPolicyError(err)
		}
	}
	if !finished {
		return &ProtocolEvidenceError{Method: method, Path: "$", Detail: "流结束前没有最终 interaction"}
	}
	return nil
}

// interactionContentPolicyError 将流尾以 INVALID_ARGUMENT 返回的内容策略拦截转为 ContentPolicyError
// 上层协议将该错误映射为 5xx，由客户端按策略重试
func interactionContentPolicyError(err error) error {
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.StatusCode != http.StatusBadRequest {
		return err
	}
	lower := strings.ToLower(rpcErr.Message)
	if !strings.Contains(lower, "blocked due to") {
		return err
	}
	reason := "image_prohibited_content"
	switch {
	case strings.Contains(lower, "recitation") || strings.Contains(lower, "copyright"):
		reason = "image_recitation"
	case strings.Contains(lower, "safety"):
		reason = "image_safety"
	}
	return &ContentPolicyError{Reason: reason, Message: rpcErr.Message}
}

// decodeEvent 解码单个流事件（step_start、content_delta、step_end 与最终 interaction），返回是否为最终 interaction
func (d *interactionStreamDecoder) decodeEvent(raw json.RawMessage, emit func(Event) error) (bool, error) {
	event, err := rawArray(raw, "$event", raw)
	if err != nil {
		return false, withMethod(err, d.method)
	}
	if start := rawAt(event, 9); !isJSONNull(start) {
		if err := d.decodeStepStart(start, raw, emit); err != nil {
			return false, err
		}
	}
	if delta := rawAt(event, 10); !isJSONNull(delta) {
		if err := d.decodeDelta(delta, raw, emit); err != nil {
			return false, err
		}
	}
	if end := rawAt(event, 11); !isJSONNull(end) {
		if err := d.decodeStepEnd(end, raw, emit); err != nil {
			return false, err
		}
	}
	final := rawAt(event, 19)
	if isJSONNull(final) {
		final = rawAt(event, 1)
	}
	if isJSONNull(final) {
		return false, nil
	}
	wrapper, err := rawArray(final, "$event[19]", raw)
	if err != nil || len(wrapper) == 0 {
		return false, &ProtocolEvidenceError{Method: d.method, Path: "$event[19]", Detail: "最终 interaction 为空", Raw: cloneRaw(raw)}
	}
	interaction, err := rawArray(wrapper[0], "$event[19][0]", raw)
	if err != nil {
		return false, withMethod(err, d.method)
	}
	status, err := optionalIntField(interaction, 1, "$event[19][0]", raw)
	if err != nil {
		return false, withMethod(err, d.method)
	}
	finishReason := "stop"
	switch status {
	case 2, 3:
	case 6:
		// 状态 6（Incomplete）对应输出上限截断，统一映射为规范终态 max_tokens
		finishReason = "max_tokens"
	case 4:
		message := decodeInteractionErrors(rawAt(interaction, 27))
		if message == "" {
			message = "interaction failed"
		}
		return false, &interactionTerminalError{err: &RPCError{Method: d.method, StatusCode: http.StatusBadGateway, Message: message}}
	case 5:
		return false, &interactionTerminalError{err: &RPCError{Method: d.method, StatusCode: http.StatusBadGateway, Message: "interaction cancelled"}}
	default:
		return false, &ProtocolEvidenceError{Method: d.method, Path: "$event[19][0][1]", Detail: fmt.Sprintf("未识别的最终状态 %d", status), Raw: cloneRaw(raw)}
	}
	if err := d.flushSignature(emit); err != nil {
		return false, err
	}
	if usage := rawAt(interaction, 12); !isJSONNull(usage) {
		decoded, err := decodeInteractionUsage(d.method, usage, raw)
		if err != nil {
			return false, err
		}
		if err := emit(Event{Kind: EventUsage, Usage: decoded}); err != nil {
			return false, err
		}
	}
	environmentID := ""
	if value := rawAt(interaction, 24); !isJSONNull(value) {
		if environmentID, err = rawString(value, "$event[19][0][24]", raw); err != nil {
			return false, withMethod(err, d.method)
		}
	}
	return true, emit(Event{Kind: EventFinish, FinishReason: finishReason, EnvironmentID: environmentID})
}

// decodeInteractionErrors 提取 interaction field 28（idx 27）中的错误码与消息
func decodeInteractionErrors(raw json.RawMessage) string {
	if isJSONNull(raw) {
		return ""
	}
	items, err := rawArray(raw, "$errors", raw)
	if err != nil {
		return ""
	}
	var messages []string
	for _, item := range items {
		fields, err := rawArray(item, "$errors[]", raw)
		if err != nil {
			continue
		}
		code, _ := optionalStringField(fields, 0, "$errors[]", raw)
		msg, _ := optionalStringField(fields, 1, "$errors[]", raw)
		switch {
		case msg != "" && code != "":
			messages = append(messages, code+": "+msg)
		case msg != "":
			messages = append(messages, msg)
		case code != "":
			messages = append(messages, code)
		}
	}
	return strings.Join(messages, "; ")
}

// decodeStepStart 解码 event field 10（idx 9）步骤开始事件，记录步骤类型与工具初始信息
func (d *interactionStreamDecoder) decodeStepStart(raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	fields, err := rawArray(raw, "$step_start", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	stepIndex, err := optionalIntField(fields, 0, "$step_start", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	stepMsg := rawAt(fields, 1)
	if isJSONNull(stepMsg) {
		return nil
	}
	stepWire, err := rawArray(stepMsg, "$step_start[1]", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	state := &interactionStepState{}
	d.steps[stepIndex] = state
	switch {
	case !isJSONNull(rawAt(stepWire, 0)):
		state.kind = "user_input"
	case !isJSONNull(rawAt(stepWire, 1)):
		state.kind = "model_output"
	case !isJSONNull(rawAt(stepWire, 2)):
		state.kind = "thought"
	case !isJSONNull(rawAt(stepWire, 3)):
		state.kind = "tool_call"
		if err := d.decodeToolCallStep(state, rawAt(stepWire, 3), evidence); err != nil {
			return err
		}
		if state.callID != "" {
			d.callSteps[state.callID] = state
		}
	case !isJSONNull(rawAt(stepWire, 4)):
		state.kind = "tool_result"
		if err := d.decodeToolResultStep(state, rawAt(stepWire, 4), evidence, emit); err != nil {
			return err
		}
	}
	return nil
}

// decodeToolCallStep 解析 step_start 中 step field 4（idx 3）的工具调用元信息与初始参数
func (d *interactionStreamDecoder) decodeToolCallStep(state *interactionStepState, raw json.RawMessage, evidence json.RawMessage) error {
	call, err := rawArray(raw, "$tool_call", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	state.callID, err = optionalStringField(call, 0, "$tool_call", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	switch {
	case !isJSONNull(rawAt(call, 2)):
		// field 3：函数调用 [name, Struct(args)]
		state.toolType = "function"
		fn, err := rawArray(call[2], "$tool_call[2]", evidence)
		if err != nil {
			return withMethod(err, d.method)
		}
		state.funcName, err = optionalStringField(fn, 0, "$tool_call[2]", evidence)
		if err != nil {
			return withMethod(err, d.method)
		}
		if argsRaw := rawAt(fn, 1); !isJSONNull(argsRaw) {
			if decoded, err := decodeWireStructObject(argsRaw, "$tool_call[2][1]", evidence); err == nil {
				state.argsMap = decoded
			}
		}
	case !isJSONNull(rawAt(call, 3)):
		// field 4：代码执行 [[lang, code]]
		state.toolType = "code_execution"
		wrapper, err := rawArray(call[3], "$tool_call[3]", evidence)
		if err == nil && !isJSONNull(rawAt(wrapper, 0)) {
			if inner, err := rawArray(wrapper[0], "$tool_call[3][0]", evidence); err == nil {
				langCode, _ := optionalIntField(inner, 0, "$tool_call[3][0]", evidence)
				state.codeLang = interactionCodeLanguage(langCode)
				if code, _ := optionalStringField(inner, 1, "$tool_call[3][0]", evidence); code != "" {
					state.codeText.WriteString(code)
				}
			}
		}
	case !isJSONNull(rawAt(call, 4)):
		state.toolType = "url_context"
	case !isJSONNull(rawAt(call, 5)):
		// field 6：MCP 工具调用 [name, Struct(args)]
		state.toolType = "mcp"
		if mcp, err := rawArray(call[5], "$tool_call[5]", evidence); err == nil {
			state.funcName, _ = optionalStringField(mcp, 0, "$tool_call[5]", evidence)
			if argsRaw := rawAt(mcp, 1); !isJSONNull(argsRaw) {
				if decoded, err := decodeWireStructObject(argsRaw, "$tool_call[5][1]", evidence); err == nil {
					state.argsMap = decoded
				}
			}
		}
	case !isJSONNull(rawAt(call, 6)):
		// field 7：Google 搜索 [[queries], searchType(2=image)]
		state.toolType = "google_search"
		if wrapper, err := rawArray(call[6], "$tool_call[6]", evidence); err == nil {
			if searchType, _ := optionalIntField(wrapper, 1, "$tool_call[6]", evidence); searchType == 2 {
				state.toolType = "image_search"
			}
			if !isJSONNull(rawAt(wrapper, 0)) {
				if inner, err := rawArray(wrapper[0], "$tool_call[6][0]", evidence); err == nil {
					if queries, err := stringSliceField(inner, 0, "$tool_call[6][0]", evidence); err == nil {
						state.queries = append(state.queries, queries...)
					}
				}
			}
		}
	case !isJSONNull(rawAt(call, 7)):
		state.toolType = "file_search"
	case !isJSONNull(rawAt(call, 8)):
		state.toolType = "google_maps"
	}
	return nil
}

// decodeToolResultStep 解析 step_start 中 step field 5（idx 4）的工具结果
func (d *interactionStreamDecoder) decodeToolResultStep(state *interactionStepState, raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	result, err := rawArray(raw, "$tool_result", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	state.callID, err = optionalStringField(result, 0, "$tool_result", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	if linked := d.callSteps[state.callID]; linked != nil {
		state.toolType = linked.toolType
		state.funcName = linked.funcName
	}
	switch {
	case !isJSONNull(rawAt(result, 3)):
		// field 4：代码执行结果 [output, isError]
		return d.emitCodeExecutionResult(state.callID, result[3], evidence, emit)
	case !isJSONNull(rawAt(result, 4)):
		// field 5：URL 上下文结果 [[[url, status]...], isError]
		if fields, err := rawArray(result[4], "$tool_result[4]", evidence); err == nil {
			return d.emitURLContextResult(state.callID, rawAt(fields, 0), evidence, emit)
		}
	case !isJSONNull(rawAt(result, 5)):
		// field 6：Google 搜索结果 [[[..., search_suggestions(idx 4)]...], isError]
		if fields, err := rawArray(result[5], "$tool_result[5]", evidence); err == nil {
			return d.emitSearchResult(state.callID, interactionSearchToolType(state.toolType), rawAt(fields, 0), 4, evidence, emit)
		}
	case !isJSONNull(rawAt(result, 6)):
		// field 7：MCP 结果 [name, nil, struct(idx 2), str(idx 3)]
		if fields, err := rawArray(result[6], "$tool_result[6]", evidence); err == nil {
			name, _ := optionalStringField(fields, 0, "$tool_result[6]", evidence)
			data := decodeToolPayload(rawAt(fields, 2), rawAt(fields, 3), evidence)
			return emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: state.callID, Type: "CUSTOM", Name: name, Data: data}})
		}
	}
	return nil
}

// decodeStepEnd 处理 event field 12（idx 11）步骤结束，提交缓冲的函数或服务端工具调用
func (d *interactionStreamDecoder) decodeStepEnd(raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	fields, err := rawArray(raw, "$step_end", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	stepIndex, err := optionalIntField(fields, 0, "$step_end", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	state, ok := d.steps[stepIndex]
	if !ok || state.emitted || state.kind != "tool_call" {
		return nil
	}
	state.emitted = true
	switch state.toolType {
	case "function":
		args := json.RawMessage(`{}`)
		if rawArgs := strings.TrimSpace(state.argsJSON.String()); rawArgs != "" && json.Valid([]byte(rawArgs)) {
			args = json.RawMessage(rawArgs)
		} else if len(state.argsMap) > 0 {
			if encoded, err := json.Marshal(state.argsMap); err == nil {
				args = encoded
			}
		}
		sig := d.pendingSignature
		d.pendingSignature = ""
		call := &FunctionCall{ID: state.callID, Name: state.funcName, Arguments: args, ThoughtSignature: sig}
		return emit(Event{Kind: EventToolCall, FunctionCall: call, ThoughtSignature: sig})
	case "code_execution":
		if err := d.flushSignature(emit); err != nil {
			return err
		}
		lang := state.codeLang
		if lang == "" {
			lang = "PYTHON"
		}
		return emit(Event{Kind: EventExecutableCode, ExecutableCode: &ExecutableCode{ID: state.callID, Language: lang, Code: state.codeText.String()}})
	case "google_search", "image_search":
		if err := d.flushSignature(emit); err != nil {
			return err
		}
		payload, _ := json.Marshal(map[string]any{"queries": state.queries})
		toolType := interactionSearchToolType(state.toolType)
		if err := emit(Event{Kind: EventServerToolCall, ToolCall: &ServerToolStep{ID: state.callID, Type: toolType, Data: payload}}); err != nil {
			return err
		}
		if len(state.queries) > 0 {
			grounding := &GroundingMetadata{}
			if state.toolType == "image_search" {
				grounding.ImageSearchQueries = slices.Clone(state.queries)
			} else {
				grounding.WebSearchQueries = slices.Clone(state.queries)
			}
			return emit(Event{Kind: EventGrounding, Grounding: grounding})
		}
	case "url_context":
		if err := d.flushSignature(emit); err != nil {
			return err
		}
		return emit(Event{Kind: EventServerToolCall, ToolCall: &ServerToolStep{ID: state.callID, Type: "URL_CONTEXT"}})
	case "google_maps":
		if err := d.flushSignature(emit); err != nil {
			return err
		}
		return emit(Event{Kind: EventServerToolCall, ToolCall: &ServerToolStep{ID: state.callID, Type: "GOOGLE_MAPS"}})
	case "file_search":
		if err := d.flushSignature(emit); err != nil {
			return err
		}
		return emit(Event{Kind: EventServerToolCall, ToolCall: &ServerToolStep{ID: state.callID, Type: "FILE_SEARCH"}})
	case "mcp":
		if err := d.flushSignature(emit); err != nil {
			return err
		}
		var data json.RawMessage
		if len(state.argsMap) > 0 {
			data, _ = json.Marshal(state.argsMap)
		}
		return emit(Event{Kind: EventServerToolCall, ToolCall: &ServerToolStep{ID: state.callID, Type: "CUSTOM", Name: state.funcName, Data: data}})
	}
	return nil
}

// decodeDelta 解码 event field 11（idx 10）的 content delta
// field 1 文本、2-5 媒体、6 思考摘要、7 思考签名、10 引用、11-14 工具增量
func (d *interactionStreamDecoder) decodeDelta(raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	delta, err := rawArray(raw, "$delta", evidence)
	if err != nil || len(delta) < 2 {
		return &ProtocolEvidenceError{Method: d.method, Path: "$delta", Detail: "content delta 字段不足", Raw: cloneRaw(raw)}
	}
	stepIndex, err := optionalIntField(delta, 0, "$delta", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	state := d.step(stepIndex)
	content, err := rawArray(delta[1], "$delta[1]", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	for index, value := range content {
		if isJSONNull(value) {
			continue
		}
		switch index {
		case 0:
			text, err := rawArray(value, "$delta[1][0]", evidence)
			if err != nil || len(text) == 0 {
				return &ProtocolEvidenceError{Method: d.method, Path: "$delta[1][0]", Detail: "文本 delta 无效", Raw: cloneRaw(raw)}
			}
			decoded, err := rawString(text[0], "$delta[1][0][0]", evidence)
			if err != nil {
				return withMethod(err, d.method)
			}
			if state.kind == "thought" {
				if err := emit(Event{Kind: EventReasoning, Text: decoded, Thought: true}); err != nil {
					return err
				}
			} else {
				if err := d.flushSignature(emit); err != nil {
					return err
				}
				if err := emit(Event{Kind: EventText, Text: decoded}); err != nil {
					return err
				}
			}
		case 1, 2, 3, 4:
			if err := d.flushSignature(emit); err != nil {
				return err
			}
			media, err := decodeInteractionMedia(d.method, value, index, evidence)
			if err != nil {
				return err
			}
			mediaStep := int64(0)
			if stepIndex >= 0 {
				mediaStep = stepIndex + 1
			}
			if err := emit(Event{Kind: EventMedia, InlineData: media, MediaStep: mediaStep}); err != nil {
				return err
			}
		case 5:
			text := strings.Join(interactionStrings(value), "")
			if text != "" {
				if err := emit(Event{Kind: EventReasoning, Text: text, Thought: true}); err != nil {
					return err
				}
			}
		case 6:
			// field 7 为思考签名 ["<base64>"]，暂存以便紧随的函数调用附带或在下个非函数事件前发出
			sig := ""
			if items, err := rawArray(value, "$delta[1][6]", evidence); err == nil && len(items) > 0 && !isJSONNull(items[0]) {
				sig, _ = rawString(items[0], "$delta[1][6][0]", evidence)
			}
			if sig != "" {
				if err := d.flushSignature(emit); err != nil {
					return err
				}
				d.pendingSignature = sig
			}
		case 9:
			if err := decodeInteractionCitations(d.method, value, evidence, emit); err != nil {
				return err
			}
		case 10:
			// field 11：函数调用参数 JSON 字符串增量，field 2（idx 1）为片段
			fields, err := rawArray(value, "$delta[1][10]", evidence)
			if err != nil {
				return withMethod(err, d.method)
			}
			if fragment, err := optionalStringField(fields, 1, "$delta[1][10]", evidence); err != nil {
				return withMethod(err, d.method)
			} else if fragment != "" {
				state.argsJSON.WriteString(fragment)
			}
		case 11:
			// field 12：服务端工具调用增量（oneof field 2..8）
			if err := d.decodeServerToolCallDelta(state, value, evidence); err != nil {
				return err
			}
		case 12:
			// field 13：服务端工具结果增量（oneof field 2..8）
			if err := d.decodeServerToolResultDelta(state, value, evidence, emit); err != nil {
				return err
			}
		case 13:
			// field 14：通用工具结果增量 [name(0), isError(1), ..., str(4), struct(5)]
			if err := d.decodeGenericToolResultDelta(state, value, evidence, emit); err != nil {
				return err
			}
		default:
			return &ProtocolEvidenceError{Method: d.method, Path: fmt.Sprintf("$delta[1][%d]", index), Detail: "未识别的 content delta 字段", Raw: cloneRaw(raw)}
		}
	}
	return nil
}

// decodeServerToolCallDelta 解码 content delta field 12（idx 11）的服务端工具调用增量
func (d *interactionStreamDecoder) decodeServerToolCallDelta(state *interactionStepState, raw json.RawMessage, evidence json.RawMessage) error {
	fields, err := rawArray(raw, "$delta[1][11]", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	switch {
	case !isJSONNull(rawAt(fields, 1)):
		// field 2：[[lang(0), code(1)]]
		state.toolType = "code_execution"
		if ox, err := rawArray(fields[1], "$delta[1][11][1]", evidence); err == nil && !isJSONNull(rawAt(ox, 0)) {
			if ia, err := rawArray(ox[0], "$delta[1][11][1][0]", evidence); err == nil {
				if langCode, err := optionalIntField(ia, 0, "$delta[1][11][1][0]", evidence); err == nil && langCode != 0 {
					state.codeLang = interactionCodeLanguage(langCode)
				}
				if fragment, err := optionalStringField(ia, 1, "$delta[1][11][1][0]", evidence); err == nil && fragment != "" {
					state.codeText.WriteString(fragment)
				}
			}
		}
	case !isJSONNull(rawAt(fields, 2)):
		state.toolType = "url_context"
	case !isJSONNull(rawAt(fields, 3)):
		// field 4：[[queries(0)], searchType(2=image)]
		if state.toolType == "" {
			state.toolType = "google_search"
		}
		if rx, err := rawArray(fields[3], "$delta[1][11][3]", evidence); err == nil {
			if searchType, _ := optionalIntField(rx, 1, "$delta[1][11][3]", evidence); searchType == 2 {
				state.toolType = "image_search"
			}
			if !isJSONNull(rawAt(rx, 0)) {
				if na, err := rawArray(rx[0], "$delta[1][11][3][0]", evidence); err == nil {
					if queries, err := stringSliceField(na, 0, "$delta[1][11][3][0]", evidence); err == nil {
						for _, query := range queries {
							if !slices.Contains(state.queries, query) {
								state.queries = append(state.queries, query)
							}
						}
					}
				}
			}
		}
	case !isJSONNull(rawAt(fields, 4)):
		state.toolType = "mcp"
	case !isJSONNull(rawAt(fields, 5)):
		state.toolType = "file_search"
	case !isJSONNull(rawAt(fields, 6)):
		state.toolType = "google_maps"
	}
	return nil
}

// decodeServerToolResultDelta 解码 content delta field 13（idx 12）的服务端工具结果增量
func (d *interactionStreamDecoder) decodeServerToolResultDelta(state *interactionStepState, raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	fields, err := rawArray(raw, "$delta[1][12]", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	switch {
	case !isJSONNull(rawAt(fields, 1)):
		// field 2：代码执行结果 [output(0), isError(1)]
		return d.emitCodeExecutionResult(state.callID, fields[1], evidence, emit)
	case !isJSONNull(rawAt(fields, 2)):
		// field 3：URL 上下文结果 [nil, items(1), isError(2)]
		if j1a, err := rawArray(fields[2], "$delta[1][12][2]", evidence); err == nil {
			return d.emitURLContextResult(state.callID, rawAt(j1a, 1), evidence, emit)
		}
	case !isJSONNull(rawAt(fields, 3)):
		// field 4：Google 搜索结果 [nil, items(1), isError(2)]，search_suggestions 在 idx 3
		if h1a, err := rawArray(fields[3], "$delta[1][12][3]", evidence); err == nil {
			return d.emitSearchResult(state.callID, interactionSearchToolType(state.toolType), rawAt(h1a, 1), 3, evidence, emit)
		}
	case !isJSONNull(rawAt(fields, 4)):
		// field 5：MCP 工具结果 [name(0), isError(1), nil, nil, str(4), struct(5)]
		if i1a, err := rawArray(fields[4], "$delta[1][12][4]", evidence); err == nil {
			name, _ := optionalStringField(i1a, 0, "$delta[1][12][4]", evidence)
			data := decodeToolPayload(rawAt(i1a, 5), rawAt(i1a, 4), evidence)
			return emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: state.callID, Type: "CUSTOM", Name: name, Data: data}})
		}
	}
	return nil
}

// decodeGenericToolResultDelta 解码 content delta field 14（idx 13）的通用工具结果增量
func (d *interactionStreamDecoder) decodeGenericToolResultDelta(state *interactionStepState, raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	fields, err := rawArray(raw, "$delta[1][13]", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	name, _ := optionalStringField(fields, 0, "$delta[1][13]", evidence)
	if name == "" {
		name = state.funcName
	}
	data := decodeToolPayload(rawAt(fields, 5), rawAt(fields, 4), evidence)
	return emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: state.callID, Type: "CUSTOM", Name: name, Data: data}})
}

// emitCodeExecutionResult 把代码执行结果 [output, isError] 发为 EventCodeExecutionResult
func (d *interactionStreamDecoder) emitCodeExecutionResult(callID string, raw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	fields, err := rawArray(raw, "$code_result", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	output, _ := optionalStringField(fields, 0, "$code_result", evidence)
	isErr := false
	if v := rawAt(fields, 1); !isJSONNull(v) {
		isErr, _ = rawBool(v, "$code_result[1]", evidence)
	}
	outcome := "OUTCOME_OK"
	if isErr {
		outcome = "OUTCOME_FAILED"
	}
	return emit(Event{Kind: EventCodeExecutionResult, CodeExecutionResult: &CodeExecutionResult{ID: callID, Outcome: outcome, Output: output}})
}

// emitURLContextResult 把 URL 上下文读取条目发为 EventServerToolResponse 与 EventGrounding
func (d *interactionStreamDecoder) emitURLContextResult(callID string, itemsRaw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	if isJSONNull(itemsRaw) {
		return nil
	}
	items, err := rawArray(itemsRaw, "$url_results", evidence)
	if err != nil {
		return nil
	}
	var urls []URLMetadata
	metadata := make([]map[string]any, 0, len(items))
	for _, item := range items {
		fields, err := rawArray(item, "$url_results[]", evidence)
		if err != nil {
			continue
		}
		url, _ := optionalStringField(fields, 0, "$url_results[]", evidence)
		statusCode, _ := optionalIntField(fields, 1, "$url_results[]", evidence)
		status := interactionURLStatus(statusCode)
		if url != "" {
			urls = append(urls, URLMetadata{RetrievedURL: url, Status: status})
			metadata = append(metadata, map[string]any{"retrieved_url": url, "url_retrieval_status": status})
		}
	}
	data, _ := json.Marshal(map[string]any{"url_metadata": metadata})
	if err := emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: callID, Type: "URL_CONTEXT", Data: data}}); err != nil {
		return err
	}
	if len(urls) > 0 {
		return emit(Event{Kind: EventGrounding, Grounding: &GroundingMetadata{URLContext: urls}})
	}
	return nil
}

func interactionSearchToolType(toolType string) string {
	if toolType == "image_search" {
		return "GOOGLE_SEARCH_IMAGE"
	}
	return "GOOGLE_SEARCH_WEB"
}

// emitSearchResult 发送搜索结果 EventServerToolResponse，含来源或 search_suggestions 时附发 EventGrounding
func (d *interactionStreamDecoder) emitSearchResult(callID string, toolType string, itemsRaw json.RawMessage, suggestionIndex int, evidence json.RawMessage, emit func(Event) error) error {
	if isJSONNull(itemsRaw) {
		return nil
	}
	items, err := rawArray(itemsRaw, "$search_results", evidence)
	if err != nil {
		return nil
	}
	var chunks []GroundingChunk
	var rendered string
	var results []map[string]any
	for _, item := range items {
		fields, err := rawArray(item, "$search_results[]", evidence)
		if err != nil {
			continue
		}
		entry := map[string]any{}
		if url, _ := optionalStringField(fields, 0, "$search_results[]", evidence); url != "" {
			title, _ := optionalStringField(fields, 1, "$search_results[]", evidence)
			chunks = append(chunks, GroundingChunk{Source: "web", URI: url, Title: title})
			entry["url"] = url
			if title != "" {
				entry["title"] = title
			}
		}
		if suggestion, _ := optionalStringField(fields, suggestionIndex, "$search_results[]", evidence); suggestion != "" {
			if rendered == "" {
				rendered = suggestion
			}
			entry["search_suggestions"] = suggestion
		}
		if len(entry) > 0 {
			results = append(results, entry)
		}
	}
	data, _ := json.Marshal(map[string]any{"results": results})
	if err := emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: callID, Type: toolType, Data: data}}); err != nil {
		return err
	}
	if len(chunks) > 0 || rendered != "" {
		grounding := &GroundingMetadata{Chunks: chunks}
		if rendered != "" {
			grounding.SearchEntryPoint = &SearchEntryPoint{RenderedContent: rendered}
		}
		return emit(Event{Kind: EventGrounding, Grounding: grounding})
	}
	return nil
}

// decodeToolPayload 从 Struct 槽位或字符串槽位提取工具结果 JSON
func decodeToolPayload(structRaw json.RawMessage, strRaw json.RawMessage, evidence json.RawMessage) json.RawMessage {
	if !isJSONNull(structRaw) {
		if decoded, err := decodeWireStruct(structRaw, "$tool_payload", evidence); err == nil {
			return decoded
		}
	}
	if !isJSONNull(strRaw) {
		if text, err := rawString(strRaw, "$tool_payload", evidence); err == nil {
			encoded, _ := json.Marshal(map[string]any{"result": text})
			return encoded
		}
	}
	return nil
}

func interactionCodeLanguage(code int64) string {
	switch code {
	case 1:
		return "PYTHON"
	case 2:
		return "BASH"
	default:
		return "LANGUAGE_UNSPECIFIED"
	}
}

func interactionURLStatus(code int64) string {
	switch code {
	case 1:
		return "URL_RETRIEVAL_STATUS_SUCCESS"
	case 2:
		return "URL_RETRIEVAL_STATUS_ERROR"
	default:
		return "URL_RETRIEVAL_STATUS_UNSPECIFIED"
	}
}

// interactionStrings 按顺序收集嵌套数组中的全部字符串
func interactionStrings(raw json.RawMessage) []string {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	var values []string
	var walk func(any)
	walk = func(item any) {
		switch typed := item.(type) {
		case string:
			values = append(values, typed)
		case []any:
			for _, child := range typed {
				walk(child)
			}
		}
	}
	walk(value)
	return values
}

// decodeInteractionUsage 解码 Usage：输入、输出、思考与总 token 位于索引 0、4、8、9，输入、缓存、输出与工具的按模态明细位于索引 1、3、5、7
func decodeInteractionUsage(method string, raw json.RawMessage, evidence json.RawMessage) (*Usage, error) {
	values, err := rawArray(raw, "$usage", evidence)
	if err != nil {
		return nil, withMethod(err, method)
	}
	usage := &Usage{}
	for _, field := range []struct {
		index  int
		target *int64
	}{{0, &usage.InputTokens}, {4, &usage.OutputTokens}, {8, &usage.ReasoningTokens}, {9, &usage.TotalTokens}} {
		value, err := optionalIntField(values, field.index, "$usage", evidence)
		if err != nil {
			return nil, withMethod(err, method)
		}
		*field.target = value
	}
	if usage.TotalTokens == 0 {
		return nil, errors.New(method + " usage 缺少 total tokens")
	}
	details := &UsageDetails{}
	for _, field := range []struct {
		index  int
		target *[]ModalityTokenCount
	}{{1, &details.PromptTokensDetails}, {3, &details.CacheTokensDetails}, {5, &details.CandidatesTokensDetails}, {7, &details.ToolUsePromptTokensDetails}} {
		counts, err := decodeModalityTokenCounts(rawAt(values, field.index), fmt.Sprintf("$usage[%d]", field.index), evidence, interactionModalityNames)
		if err != nil {
			return nil, withMethod(err, method)
		}
		if *field.target = counts; counts != nil {
			usage.Details = details
		}
	}
	return usage, nil
}

// interactionTools 依次编码 Interaction field 8 的代码执行、函数声明、Google 搜索与 URL 上下文工具
// applyDefaults 为真且未显式传 tools 时补入目录 field 82 默认开启的 agent 工具
// 依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
func interactionTools(tools Tools, model Model, applyDefaults bool) ([]any, error) {
	return interactionToolsWithNames(tools, model, applyDefaults, nil)
}

func interactionToolsWithNames(tools Tools, model Model, applyDefaults bool, names map[string]string) ([]any, error) {
	subject := "Interaction 模型"
	if applyDefaults {
		subject = "agent"
	}
	switch {
	case len(tools.MCPServers) > 0:
		return nil, fmt.Errorf("%s 不接受 %s 工具", subject, "mcp_server")
	case len(tools.FileSearch) > 0:
		return nil, fmt.Errorf("%s 不接受 %s 工具", subject, "file_search")
	case tools.ComputerUse != nil:
		return nil, fmt.Errorf("%s 不接受 %s 工具", subject, "computer_use")
	}
	code := false
	webSearch := tools.GoogleSearch != nil && tools.GoogleSearch.WebSearch
	imageSearch := tools.GoogleSearch != nil && tools.GoogleSearch.ImageSearch
	fetch := false
	for _, name := range tools.Google {
		switch name {
		case "code_execution":
			code = true
		case "google_search":
			webSearch = true
		case "image_search":
			imageSearch = true
		case "url_context":
			fetch = true
		default:
			return nil, fmt.Errorf("%s 不接受 %s 工具", subject, name)
		}
	}
	if applyDefaults && !tools.Explicit {
		code = code || model.Capabilities["default_capability_code_9"]
		webSearch = webSearch || model.Capabilities["default_capability_code_12"]
		fetch = fetch || model.Capabilities["default_capability_code_13"]
	}
	var list []any
	if code {
		list = append(list, []any{nil, []any{}})
	}
	for _, function := range tools.Functions {
		// Tool field 1 为函数声明：field 1 名称、field 2 说明、field 3 以 Value 表示的参数
		name := function.Name
		if !applyDefaults {
			name = mapWireFunctionName(names, name)
		}
		declaration := []any{name, nil, nil}
		if function.Description != "" {
			declaration[1] = function.Description
		}
		if len(function.Parameters) > 0 {
			var parameters any
			if err := json.Unmarshal(function.Parameters, &parameters); err != nil {
				return nil, fmt.Errorf("function %q parameters: %w", function.Name, err)
			}
			declaration[2] = encodeWireValue(parameters)
		}
		list = append(list, []any{declaration})
	}
	if webSearch || imageSearch {
		// Tool field 6：仅网页搜索发空数组，启用图片搜索时在 field 1 写类型列表（1=web、2=image）
		searchConfig := []any{}
		switch {
		case webSearch && imageSearch:
			searchConfig = []any{[]int64{1, 2}}
		case imageSearch:
			searchConfig = []any{[]int64{2}}
		}
		list = append(list, []any{nil, nil, nil, nil, nil, searchConfig})
	}
	if fetch {
		list = append(list, []any{nil, nil, []any{}})
	}
	return list, nil
}

// AgentInput 按官网选取 agent 后台任务实际发送的输入内容：续接上游 interaction 时只取最后一个模型轮之后的内容，否则只取用户内容
func AgentInput(contents []Content, continued bool) []Content {
	if continued {
		for index := len(contents) - 1; index >= 0; index-- {
			if contents[index].Role == RoleAssistant {
				return contents[index+1:]
			}
		}
		return contents
	}
	return slices.DeleteFunc(slices.Clone(contents), func(content Content) bool { return content.Role != RoleUser })
}

// deepResearchConfig 编码 Deep Research 的 agent 配置，未设置时默认为 [1, 2]
// field 1 思考摘要（1=auto、2=none），field 2 可视化（2=auto、1=off），field 3 协作规划（开启时为 true）
func deepResearchConfig(config *AgentConfig) []any {
	value := []any{int64(1), int64(2)}
	if config == nil {
		return value
	}
	if config.ThinkingSummaries == "none" {
		value[0] = int64(2)
	}
	if config.Visualization == "off" {
		value[1] = int64(1)
	}
	if config.CollaborativePlanning {
		value = append(value, true)
	}
	return value
}

// environmentSourceTypes 是环境源类型在官网请求中的枚举值
var environmentSourceTypes = map[string]int64{"gcs": 2, "inline": 3, "repository": 4}

// setInteractionEnvironment 按官网运行设置写入 agent 远程环境配置，未设置时默认为禁止出站的新环境
// 仅引用已有环境时写入 field 24（idx 23），否则写入 field 23（idx 22）：field 1 源、2 出站白名单、3 禁止出站、4 已有环境 ID
func setInteractionEnvironment(interaction []any, environment *AgentEnvironment) error {
	if environment == nil {
		environment = &AgentEnvironment{}
	}
	if environment.ID != "" && len(environment.Sources) == 0 && len(environment.Allowlist) == 0 && !environment.NetworkDisabled {
		interaction[23] = environment.ID
		return nil
	}
	config := make([]any, 4)
	if len(environment.Sources) > 0 {
		sources := make([]any, 0, len(environment.Sources))
		for index, source := range environment.Sources {
			kind, ok := environmentSourceTypes[source.Type]
			if !ok {
				return fmt.Errorf("environment.sources[%d].type %q 应为 gcs、inline 或 repository", index, source.Type)
			}
			sources = append(sources, trimWireNil([]any{kind, emptyNil(source.Source), emptyNil(source.Target), emptyNil(source.Content), emptyNil(source.Encoding)}))
		}
		config[0] = sources
	}
	switch {
	case len(environment.Allowlist) > 0:
		rules := make([]any, 0, len(environment.Allowlist))
		for _, rule := range environment.Allowlist {
			// 与官网一致，设置凭据时只发送凭据，否则发送请求头
			wire := []any{rule.Domain, nil, nil}
			if rule.Credential != "" {
				wire[2] = rule.Credential
			} else if len(rule.Headers) > 0 {
				headers := make([]any, 0, len(rule.Headers))
				for _, name := range slices.Sorted(maps.Keys(rule.Headers)) {
					headers = append(headers, []any{name, rule.Headers[name]})
				}
				wire[1] = headers
			}
			rules = append(rules, trimWireNil(wire))
		}
		config[1] = []any{rules}
	case environment.NetworkDisabled || environment.ID == "":
		config[2] = int64(1)
	}
	if environment.ID != "" {
		config[3] = environment.ID
	}
	interaction[22] = trimWireNil(config)
	return nil
}

// emptyNil 把空字符串换为 nil，使未设置的字段不出现在请求中
func emptyNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// trimWireNil 去掉数组末尾的 nil，与官网 JSPB 序列化一致
func trimWireNil(values []any) []any {
	for len(values) > 0 && values[len(values)-1] == nil {
		values = values[:len(values)-1]
	}
	return values
}

// EncodeGetInteractionStreamRequest 编码 GetInteractionStream 请求，返回正文与 WAA proof（field 5）偏移
func EncodeGetInteractionStreamRequest(id string, model string) ([]byte, int, error) {
	return encodeGetInteractionStreamRequest(id, model, false)
}

// encodeGetInteractionStreamRequest 编码 GetInteractionStream 请求，usedHostedProject 为真时在 field 8 回传 1
func encodeGetInteractionStreamRequest(id string, model string, usedHostedProject bool) ([]byte, int, error) {
	req := []any{id, int64(1), nil, nil, nil, int64(1), wireModelName(model)}
	if usedHostedProject {
		req = append(req, int64(1))
	}
	return marshalWAAArray(req, 5)
}

// decodeCreateInteractionResponse 读取 CreateInteraction 返回的 interaction ID（field 1）与 used_hosted_project（field 30）
func decodeCreateInteractionResponse(raw []byte) (string, bool, error) {
	value, err := decodeJSONValue(raw)
	if err != nil {
		return "", false, withMethod(err, "CreateInteraction")
	}
	values, err := rawArray(value, "$", raw)
	if err != nil || len(values) == 0 {
		return "", false, &ProtocolEvidenceError{Method: "CreateInteraction", Path: "$", Detail: "响应不是 interaction", Raw: cloneRaw(raw)}
	}
	id, err := rawString(values[0], "$[0]", raw)
	if err != nil || strings.TrimSpace(id) == "" {
		return "", false, &ProtocolEvidenceError{Method: "CreateInteraction", Path: "$[0]", Detail: "缺少 interaction ID", Raw: cloneRaw(raw)}
	}
	usedHostedProject := false
	if field := rawAt(values, 29); !isJSONNull(field) {
		usedHostedProject, err = rawBool(field, "$[29]", raw)
		if err != nil {
			return "", false, withMethod(err, "CreateInteraction")
		}
	}
	return id, usedHostedProject, nil
}

// interactionStreamBackoff 计算第 attempt 次重连（从 1 开始）的退避时长：min(base * 2^(attempt-1), cap) * jitter
func interactionStreamBackoff(attempt int) time.Duration {
	shift := max(attempt-1, 0)
	base := interactionStreamRetryBase
	for range shift {
		if base >= interactionStreamRetryCap/2 {
			base = interactionStreamRetryCap
			break
		}
		base *= 2
	}
	base = min(base, interactionStreamRetryCap)
	jitter := 1.0
	if interactionStreamRetryJitter != nil {
		jitter = interactionStreamRetryJitter()
	}
	return max(time.Duration(float64(base)*jitter), 0)
}

// interactionStreamRetries 累计同一后台任务取流的分类重连次数
type interactionStreamRetries struct {
	// deadlineAuth 为 RPC 码 4 与 16 的重连次数
	deadlineAuth int
	// forbidden 为建流阶段 403 短竞态的重连次数
	forbidden int
}

// isInteractionStreamForbidden 判断建流阶段的 403 是否为任务刚创建尚未可见的短竞态，写明拒绝原因的确定性 accessDenial 除外
func isInteractionStreamForbidden(err error) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.StatusCode == http.StatusForbidden && rpcErr.accessDenial() == nil
}

// shouldRetryInteractionStream 判断 GetInteractionStream 在收到任务数据前的第 attempt 次失败是否以同一 interaction ID 重连
// 与官网前端相同重连 RPC 码 14（UNAVAILABLE）与 4（DEADLINE_EXCEEDED），码 16（UNAUTHENTICATED）只在该次取流已持续 elapsed 满 interactionStreamUnauthenticatedRetryAfter 时重连，码 4 与 16 合计受次数上限约束；
// 建流阶段（connectPhase）非 accessDenial 的 403 按任务刚创建尚未可见的短竞态重连，单独受次数上限约束
func shouldRetryInteractionStream(ctx context.Context, err error, attempt int, elapsed time.Duration, connectPhase bool, retries *interactionStreamRetries) bool {
	if ctx.Err() != nil || attempt >= interactionStreamMaxRetries {
		return false
	}
	if connectPhase && isInteractionStreamForbidden(err) {
		if retries.forbidden >= interactionStreamMaxForbiddenRetries {
			return false
		}
		retries.forbidden++
		return true
	}
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		return false
	}
	switch {
	case rpcErr.Code == 14:
		return true
	case rpcErr.Code == 4, rpcErr.Code == 16 && elapsed >= interactionStreamUnauthenticatedRetryAfter:
		if retries.deadlineAuth >= interactionStreamMaxDeadlineAuthRetries {
			return false
		}
		retries.deadlineAuth++
		return true
	}
	return false
}

// encodeCancelInteractionPayload 按官网 3 字段格式编码 CancelInteraction：
// field 1 为 "interactions/<id>"，field 2 为 used_hosted_project，field 3 为模型名
func encodeCancelInteractionPayload(id string, model string, usedHostedProject bool) []byte {
	var hosted any
	if usedHostedProject {
		hosted = int64(1)
	}
	var wireModel any
	if trimmed := strings.TrimSpace(model); trimmed != "" {
		wireModel = wireModelName(trimmed)
	}
	body, _ := json.Marshal(trimWireNil([]any{"interactions/" + id, hosted, wireModel}))
	return body
}

// interactionCancelParams 捕获一次取消任务的重试参数快照，避免后台 goroutine 竞态读取包级变量
type interactionCancelParams struct {
	window time.Duration
	base   time.Duration
	cap    time.Duration
}

func currentInteractionCancelParams() interactionCancelParams {
	return interactionCancelParams{
		window: interactionCancelRetryWindow,
		base:   interactionCancelRetryBase,
		cap:    interactionCancelRetryCap,
	}
}

// cancelInteraction 发送 CancelInteraction，RPC 码 5 的失败发生在首次发送后 params.window 内时按 base、2·base…（上限 cap）退避重试，与官网前端相同
func (c *Client) cancelInteraction(ctx context.Context, accountID, id, model string, usedHostedProject bool, params interactionCancelParams) {
	body := encodeCancelInteractionPayload(id, model, usedHostedProject)
	startedAt := time.Now()
	delay := params.base
	for {
		response, err := c.do(ctx, "CancelInteraction", accountID, "", body, false)
		if err == nil {
			err = response.Body.Close()
		}
		if err == nil {
			return
		}
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == 5 && time.Since(startedAt) < params.window {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				slog.Warn("Deep Research 任务取消失败", "account", accountID, "interaction", id, "model", model, "error", ctx.Err())
				return
			case <-timer.C:
			}
			delay = min(delay*2, params.cap)
			continue
		}
		slog.Warn("Deep Research 任务取消失败", "account", accountID, "interaction", id, "model", model, "error", err)
		return
	}
}

// newInteractionCancel 返回幂等的后台任务取消回调（sync.Once 保护，最多执行一次）
// 透传 used_hosted_project 与模型名，任务刚创建尚未可见返回 RPC 码 5 时按 cancelInteraction 的窗口重试
func (c *Client) newInteractionCancel(accountID, id, model string, usedHostedProject bool) func() {
	params := currentInteractionCancelParams()
	var once sync.Once
	return func() {
		once.Do(func() {
			go func() {
				cancelCtx, stop := context.WithTimeout(context.Background(), interactionCancelTimeout)
				defer stop()
				c.cancelInteraction(cancelCtx, accountID, id, model, usedHostedProject, params)
			}()
		})
	}
}

// runInteractionTaskStream 按官网退避策略连接并消费同一后台任务的 GetInteractionStream
// 覆盖建连与流内首包前的瞬态错误，每次重连复用同一 interaction ID 并重签 WAA proof，避免重复创建后台任务
func (c *Client) runInteractionTaskStream(
	ctx context.Context,
	request GenerateRequest,
	entry modelEntry,
	route InteractionRouting,
	accountID string,
	id string,
	usedHostedProject bool,
	apiKey string,
	restoring bool,
) (<-chan Event, error) {
	cancel := c.newInteractionCancel(accountID, id, request.Model, usedHostedProject)
	streamBody, streamProofAt, err := encodeGetInteractionStreamRequest(id, request.Model, usedHostedProject)
	if err != nil {
		cancel()
		return nil, err
	}

	var retries interactionStreamRetries
	var lastErr error
	for attempt := 0; attempt <= interactionStreamMaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			cancel()
			return nil, err
		}
		if attempt > 0 {
			timer := time.NewTimer(interactionStreamBackoff(attempt))
			select {
			case <-ctx.Done():
				timer.Stop()
				cancel()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		if err := ctx.Err(); err != nil {
			cancel()
			return nil, err
		}

		stream := newRPCRequest("GetInteractionStream", request.AccountID, request.ID, bytes.Clone(streamBody), true)
		stream.ProofAt = streamProofAt
		c.applyBenefitTier(stream.Method, request.AccountID, stream.Header)
		// GetInteractionStream 的 WAA 绑定输入是 interaction ID，清零 continuationProof 确保每次重签
		streamRequest := request
		streamRequest.continuationProof = ""
		streamRequest.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: id}}}}

		startedAt := time.Now()
		response, sendErr := c.protected.DoProtected(ctx, streamRequest, stream)
		if sendErr != nil {
			lastErr = fmt.Errorf("发送 AI Studio GetInteractionStream: %w", sendErr)
			if !shouldRetryInteractionStream(ctx, sendErr, attempt, time.Since(startedAt), true, &retries) {
				cancel()
				return nil, lastErr
			}
			continue
		}
		response, valErr := validateRPCResponse("GetInteractionStream", response)
		if valErr != nil {
			lastErr = valErr
			if !shouldRetryInteractionStream(ctx, valErr, attempt, time.Since(startedAt), true, &retries) {
				cancel()
				return nil, lastErr
			}
			continue
		}

		// 双状态取消锁：interactionEvents 向调用方交付首个事件、本循环接管本次尝试（accepted=true）后才允许其内部触发 cancel
		// 交付首个事件前失败先交回本循环决定同任务重连还是最终 cancel，避免重试途中误取消仍在执行的云端任务
		var mu sync.Mutex
		accepted := false
		cancelPending := false
		attemptTask := &interactionTask{
			id:      id,
			account: accountID,
			agent:   route.IsAgent(),
			cancel: func() {
				mu.Lock()
				if accepted {
					mu.Unlock()
					cancel()
					return
				}
				cancelPending = true
				mu.Unlock()
			},
		}
		events, streamErr := c.interactionEvents(ctx, request, entry, "GetInteractionStream", response, attemptTask, apiKey, restoring)
		if streamErr == nil {
			mu.Lock()
			accepted = true
			needCancel := cancelPending
			mu.Unlock()
			if needCancel {
				cancel()
			}
			return events, nil
		}
		if unwrapped, terminal := unwrapInteractionTerminalError(streamErr); terminal {
			return nil, unwrapped
		}
		lastErr = streamErr
		if !shouldRetryInteractionStream(ctx, streamErr, attempt, time.Since(startedAt), false, &retries) {
			cancel()
			return nil, lastErr
		}
	}
	cancel()
	return nil, lastErr
}

// generateInteractionTask 经 CreateInteraction 创建后台任务，再经 GetInteractionStream 读取增量与终态
// 调用方终态前取消或建流失败时，在后台发送 CancelInteraction；依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
func (c *Client) generateInteractionTask(ctx context.Context, request GenerateRequest, entry modelEntry, route InteractionRouting, apiKey string, restoring bool) (<-chan Event, error) {
	reason := ""
	if request.Unary {
		reason = "该模型使用 CreateInteraction 后台任务，收集完成后返回"
	}
	reportUpstreamMode(ctx, "GetInteractionStream", "stream", 0, reason)
	body, proofAt, bodyParts, proofPart, binding, err := encodeInteractionRequestParts(request, entry.model, entry.defaults, route)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	rpc := newRPCRequest("CreateInteraction", request.AccountID, request.ID, body, false)
	rpc.ProofAt = proofAt
	rpc.BodyParts = bodyParts
	rpc.ProofPart = proofPart
	c.applyBenefitTier(rpc.Method, request.AccountID, rpc.Header)
	bindingRequest := request
	bindingRequest.Contents = binding
	response, err := c.protected.DoProtected(ctx, bindingRequest, rpc)
	if err != nil {
		return nil, fmt.Errorf("发送 AI Studio CreateInteraction: %w", err)
	}
	response, err = validateRPCResponse("CreateInteraction", response)
	if err != nil {
		return nil, err
	}
	created, err := io.ReadAll(response.Body)
	if err != nil {
		response.finish(err)
		_ = response.Body.Close()
		return nil, fmt.Errorf("读取 AI Studio CreateInteraction: %w", err)
	}
	id, usedHostedProject, err := decodeCreateInteractionResponse(created)
	if err != nil {
		response.finish(err)
		_ = response.Body.Close()
		return nil, err
	}
	if closeErr := response.Body.Close(); closeErr != nil {
		return nil, fmt.Errorf("读取 AI Studio CreateInteraction: %w", closeErr)
	}
	accountID := request.AccountID
	if lease, ok := AccountLeaseFromContext(ctx); ok {
		accountID = lease.Account().ID
	}
	return c.runInteractionTaskStream(ctx, request, entry, route, accountID, id, usedHostedProject, apiKey, restoring)
}

// decodeInteractionCitations 解码 content field 10 的引用：每项为正文中引用标记的起止字符位置与来源网址
func decodeInteractionCitations(method string, value json.RawMessage, raw json.RawMessage, emit func(Event) error) error {
	groups, err := rawArray(value, "$delta[1][9]", raw)
	if err != nil {
		return withMethod(err, method)
	}
	for _, group := range groups {
		items, err := rawArray(group, "$delta[1][9][]", raw)
		if err != nil {
			return withMethod(err, method)
		}
		for _, item := range items {
			fields, err := rawArray(item, "$delta[1][9][][]", raw)
			if err != nil || len(fields) < 4 {
				return &ProtocolEvidenceError{Method: method, Path: "$delta[1][9][][]", Detail: "引用字段不足", Raw: cloneRaw(raw)}
			}
			start, err := optionalIntField(fields, 0, "$delta[1][9][][]", raw)
			if err != nil {
				return withMethod(err, method)
			}
			end, err := optionalIntField(fields, 1, "$delta[1][9][][]", raw)
			if err != nil {
				return withMethod(err, method)
			}
			urls := interactionStrings(fields[3])
			if len(urls) == 0 {
				return &ProtocolEvidenceError{Method: method, Path: "$delta[1][9][][3]", Detail: "引用缺少网址", Raw: cloneRaw(raw)}
			}
			if err := emit(Event{Kind: EventCitation, Citation: &Citation{URL: urls[0], Start: int(start), End: int(end)}}); err != nil {
				return err
			}
		}
	}
	return nil
}

// decodeInteractionMedia 解码媒体 content delta
// 优先读取 field 5 的 MIME 字符串（如 image/svg+xml），缺省时按 field 1 枚举与该类默认 MIME 回退
func decodeInteractionMedia(method string, value json.RawMessage, index int, raw json.RawMessage) (*Blob, error) {
	path := fmt.Sprintf("$delta[1][%d]", index)
	var fields [8]json.RawMessage
	media, err := splitArray(value, path, raw, fields[:0])
	if err != nil || len(media) < 2 {
		return nil, &ProtocolEvidenceError{Method: method, Path: path, Detail: "媒体 delta 无效", Raw: cloneRaw(raw)}
	}
	mimeType, _ := optionalStringField(media, 4, path, raw)
	if mimeType == "" {
		var code int64
		if !isJSONNull(media[0]) {
			if code, err = rawInt64(media[0], path+"[0]", raw); err != nil {
				return nil, withMethod(err, method)
			}
		}
		kind := interactionMediaMIME[index]
		var ok bool
		if mimeType, ok = kind.codes[code]; !ok {
			mimeType = kind.unlisted
		}
	}
	b64Raw := bytes.TrimSpace(media[1])
	var src []byte
	if len(b64Raw) >= 2 && b64Raw[0] == '"' && b64Raw[len(b64Raw)-1] == '"' {
		inner := b64Raw[1 : len(b64Raw)-1]
		if base64simd.ScanJSONSafeASCIIBytes(inner) == len(inner) {
			src = inner
		}
	}
	if src == nil {
		encoded, err := rawString(media[1], path+"[1]", raw)
		if err != nil {
			return nil, withMethod(err, method)
		}
		src = []byte(encoded)
	}
	dst := make([]byte, base64simd.DecodedLen(len(src)))
	n, err := base64simd.Decode(dst, src)
	if err != nil {
		return nil, &ProtocolEvidenceError{Method: method, Path: path + "[1]", Detail: "媒体数据不是 Base64", Raw: cloneRaw(raw)}
	}
	return &Blob{MIME: mimeType, Data: dst[:n]}, nil
}
