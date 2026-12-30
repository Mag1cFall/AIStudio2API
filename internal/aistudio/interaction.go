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
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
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

// interactionOfficeMIME 是上游内联文档接受的 Office 与 OpenDocument 类型
var interactionOfficeMIME = map[string]bool{
	"application/hwp":                                 true,
	"application/hwp+zip":                             true,
	"application/msword":                              true,
	"application/vnd.ms-excel":                        true,
	"application/vnd.ms-powerpoint":                   true,
	"application/vnd.oasis.opendocument.presentation": true,
	"application/vnd.oasis.opendocument.spreadsheet":  true,
	"application/vnd.oasis.opendocument.text":         true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.template":   true,
}

// interactionMediaType 返回附件内联时在 Content 中的数组下标、MIME 枚举，以及没有枚举的文档写出的 MIME
// 枚举表没有的图片、音频与视频写该类缺省枚举，由上游按内容识别；上游只接受部分文本子类型，文本类都写 text/plain；ok 为 false 时上游不接受内联
func interactionMediaType(mime string) (field int, code int64, document string, ok bool) {
	if field, code, ok = interactionMediaCode(mime); ok {
		return field, code, "", true
	}
	base, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(mime)), ";")
	major, _, _ := strings.Cut(base, "/")
	switch {
	case major == "image":
		field = 1
	case major == "audio":
		field = 2
	case major == "video":
		field = 4
	case interactionOfficeMIME[base]:
		return 3, 0, base, true
	case major == "text" || base == "application/json" || base == "application/x-ipynb+json":
		return 3, 0, "text/plain", true
	default:
		return 0, 0, "", false
	}
	_, code, _ = interactionMediaCode(interactionMediaMIME[field].unlisted)
	return field, code, "", true
}

// interactionMedia 把内联附件编码为 Content：图片、音频、文档与视频依次位于 field 2 至 5，值为 MIME 枚举与 Base64 数据，音频另在 field 7、没有枚举的文档另在 field 6 写 MIME
func interactionMedia(blob *Blob) ([]any, error) {
	field, code, document, ok := interactionMediaType(blob.MIME)
	if !ok {
		return nil, fmt.Errorf("不支持的 MIME 类型 %q", blob.MIME)
	}
	media := []any{zeroNil(code), BlobBase64JSON{blob: blob}}
	switch {
	case field == 2:
		media = append(media, nil, nil, nil, nil, blob.MIME)
	case document != "":
		media = append(media, nil, nil, nil, document)
	}
	content := make([]any, field+1)
	content[field] = media
	return content, nil
}

// setInteractionResolution 把输入分辨率写入图片与视频内容块的 field 4，其他内容块没有分辨率
func setInteractionResolution(content []any, value string) error {
	resolution, err := encodeMediaResolution(value)
	field := len(content) - 1
	if err != nil || resolution == nil || field != 1 && field != 4 {
		return err
	}
	content[field] = setWireField(content[field].([]any), 3, resolution)
	return nil
}

// inheritMediaResolution 把请求级输入分辨率写到没有单独设置的附件上，用于没有请求级字段的 Interaction 模型
func inheritMediaResolution(contents []Content, resolution string) []Content {
	if resolution == "" {
		return contents
	}
	contents = slices.Clone(contents)
	for index := range contents {
		contents[index].Parts = slices.Clone(contents[index].Parts)
		for number := range contents[index].Parts {
			if part := &contents[index].Parts[number]; part.InlineData != nil {
				part.MediaResolution = cmp.Or(part.MediaResolution, resolution)
			}
		}
	}
	return contents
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

// encodeInteractionRequestParts 编码 CreateInteractionStream 与 CreateInteraction 请求，返回正文、WAA proof 偏移与绑定内容
// 按 route.Target 写入模型（field 18）或 agent（field 19），按 route.Method 选择流式或后台任务信封；含 4 KiB 以上 Base64 附件时正文分段返回，proof 位置为段下标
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
	contents, inputResolution := modelMediaSettings(contents, request.Config.MediaResolution, defaults)
	if defaults.PartMediaResolution {
		contents = inheritMediaResolution(contents, inputResolution)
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
	requested := positiveSetting(request.Config.MaxOutputTokens)
	var maxOutput int64
	if defaults.MaxOutputTokensSupported && (defaults.MaxOutputTokens > 0 || requested != nil) {
		maxOutput = defaults.MaxOutputTokens
		if requested != nil {
			maxOutput = *requested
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
	// GenerationConfig：按能力码写入 idx 0 温度、1 topP、2 seed、5 思考档位、6 思考摘要、7 输出上限、12 图像、22 转写、24 视频任务
	config := make([]any, 25)
	if model.Capabilities["capability_code_62"] {
		if temperature := cmp.Or(cappedSetting(request.Config.Temperature, 2), defaults.Temperature); temperature != nil {
			config[0] = *temperature
		}
	}
	if model.Capabilities["capability_code_23"] {
		if topP := cmp.Or(cappedSetting(request.Config.TopP, 1), defaults.TopP); topP != nil {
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
	transcription, err := encodeInteractionTranscription(request.Config.TranscriptionConfig)
	if err != nil {
		return nil, nil, err
	}
	if len(transcription) > 0 {
		config[22] = transcription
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

// interactionVideoFormat 编码 VideoResponseFormat（idx 3 宽高比、4 时长的秒数与纳秒余数、5 分辨率）并返回任务枚举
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
	if nanos := int64(math.Round(config.DurationSeconds * 1e9)); nanos%1e9 != 0 {
		format[4] = []any{nanos / 1e9, nanos % 1e9}
	} else if nanos > 0 {
		format[4] = []any{nanos / 1e9}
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
	contents, err := attachmentNotes(contents)
	if err != nil {
		return nil, nil, false, err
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
				media, err := interactionMedia(part.InlineData)
				if err != nil {
					return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d]: %w", index, err)
				}
				if err := setInteractionResolution(media, part.MediaResolution); err != nil {
					return nil, nil, false, fmt.Errorf("Interaction 模型的 contents[%d]: %w", index, err)
				}
				if model && strings.HasPrefix(strings.ToLower(part.InlineData.MIME), "audio/") {
					// 模型轮的音频与官网多轮一样先写思考签名步骤，再内联回放
					flushText()
					if sig := cmp.Or(part.ThoughtSignature, signature); sig != "" {
						wire = append(wire, []any{nil, nil, []any{sig}})
						signature = ""
					}
					appendTextPart(true, media)
					bindingParts = append(bindingParts, Part{InlineData: part.InlineData})
					continue
				}
				// 内联附件与官网一样以 Base64 参与 binding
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
	state := generationState(ctx)
	ctx = ContextWithGenerationState(ctx, state, request.Tools)
	reportUpstreamMode(ctx, "CreateInteractionStream", "stream", 0, reason)
	response, err := c.sendInteraction(ctx, request, entry, route, "CreateInteractionStream", true)
	if err != nil {
		return nil, err
	}
	accountCtx, retry := ctx, regeneration{switchable: true, state: state}
	// again 选定重新生成所用的账户并重新发送，不重新生成时返回结束这次生成的错误
	again := func(err error, delivered bool) (bool, error) {
		next, endErr := retry.next(accountCtx, err, nil, response != nil, delivered)
		if next == nil {
			return false, endErr
		}
		if next != accountCtx {
			lease, _ := AccountLeaseFromContext(next)
			accountCtx, request.AccountID = next, lease.Account().ID
		}
		reportUpstreamMode(accountCtx, "CreateInteractionStream", "stream", 0, reason)
		response, err = c.sendInteraction(accountCtx, request, entry, route, "CreateInteractionStream", true)
		return true, err
	}
	return c.interactionEvents(ctx, request, entry, func(emit func(Event) error) error {
		return newInteractionStreamDecoder("CreateInteractionStream").read(ctx, response, emit)
	}, again, nil, apiKey, restoring)
}

// sendInteraction 编码请求并以 method 发往上游，返回状态已核对的响应
func (c *Client) sendInteraction(ctx context.Context, request GenerateRequest, entry modelEntry, route InteractionRouting, method string, streaming bool) (*RPCResponse, error) {
	body, proofAt, bodyParts, proofPart, binding, err := encodeInteractionRequestParts(request, entry.model, entry.defaults, route)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	rpc := newRPCRequest(method, request.AccountID, request.ID, body, streaming)
	rpc.ProofAt = proofAt
	rpc.BodyParts = bodyParts
	rpc.ProofPart = proofPart
	c.applyBenefitTier(rpc.Method, request.AccountID, rpc.Header)
	bindingRequest := request
	bindingRequest.Contents = binding
	response, err := c.protected.DoProtected(ctx, bindingRequest, rpc)
	if err != nil {
		return nil, fmt.Errorf("发送 AI Studio %s: %w", method, err)
	}
	return validateRPCResponse(method, response)
}

// interactionTask 是 CreateInteraction 后台任务的上游 interaction ID、所属账户、是否为 agent 目标与取消任务的函数
type interactionTask struct {
	id      string
	account string
	agent   bool
	cancel  func()
}

// interactionEvents 把 read 从 Interaction 流解码出的事件映射为规范事件
// again 不为 nil 时，还没有正文、函数调用与媒体就失败的流经它重新发送后再次 read；delivered 表示调用方已收到事件，第一个返回值为 false 时以第二个返回值结束
// 后台 agent 任务在终态附带 interaction ID 与账户；终态前取消或出错时调用 task.cancel
func (c *Client) interactionEvents(ctx context.Context, request GenerateRequest, entry modelEntry, read func(emit func(Event) error) error, again func(err error, delivered bool) (bool, error), task *interactionTask, apiKey string, restoring bool) (<-chan Event, error) {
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
		progress := streamProgress(ctx)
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
		// committed 表示已有不能随重新生成丢弃的输出
		committed := false
		send := func(event Event) error {
			hiddenTool := serverToolHidden(request, event)
			committed = committed || !event.Thought && event.payload() && (!hiddenTool || !serverToolReplayable(event))
			if hiddenTool {
				if event.ThoughtSignature == "" {
					return nil
				}
				event = Event{Kind: EventThoughtSignature, Part: Part{ThoughtSignature: event.ThoughtSignature}}
			}
			if restoring && event.HasContent() {
				turn.parts = append(turn.parts, clonePart(event.Part))
			}
			if request.Config.HideThinking || again != nil && request.Unary && !committed {
				progress.reasoning(event)
			}
			if request.Config.HideThinking && event.Kind == EventReasoning {
				if event.ThoughtSignature == "" {
					return nil
				}
				event.Kind, event.Text = EventThoughtSignature, ""
			}
			// 可以重新生成时，网页来源、引用、思考签名与非流式请求的思考等到不会重新生成后再交付
			discardable := again != nil && !committed && (event.Kind == EventGrounding || event.Kind == EventCitation || event.Kind == EventThoughtSignature || request.Unary && event.Thought)
			if discardable || !delivered && event.Kind == EventThoughtSignature {
				held = append(held, event)
				return nil
			}
			if again == nil || committed || event.Kind == EventUsage || event.Kind == EventFinish {
				if err := releaseHeld(); err != nil {
					return err
				}
			}
			return writeEvent(event)
		}
		var output Output
		var usage *Event
		var finish *Event
		matchedStopSequence := ""
		// 可以重新生成时，先暂存用量，避免错误流尾让本轮用量与签名提前交付。
		// 有停止序列时还要先补发暂存文本。终态等流尾校验和轮次保存后交付。
		forward := func(event Event) error {
			reportUpstreamEvent(ctx, event, task != nil && task.agent)
			switch event.Kind {
			case EventUsage:
				if matcher != nil || again != nil && !committed {
					usage = &event
					progress.usage(event.Usage)
					return nil
				}
			case EventFinish:
				finish = &event
				if progress != nil {
					progress(Event{Kind: EventFinish, FinishReason: event.FinishReason, FrameUsage: event.FrameUsage})
				}
				if usage != nil {
					if again != nil && !committed {
						held = append(held, *usage)
						return nil
					}
					return send(*usage)
				}
				return nil
			default:
				if matcher != nil {
					output.Add(event)
				}
			}
			return send(event)
		}
		_, originals := buildFunctionNameMap(request.Tools.Functions, request.Contents)
		// pipeline 返回一次读取所用的事件处理链，其中的状态不跨重新生成
		pipeline := func() func(Event) error {
			emit := stopSequenceEmitter(matcher, forward, &matchedStopSequence)
			emit = restoreFunctionNamesMap(originals, emit)
			if request.enumText {
				emit = enumEmitter(emit)
			}
			if entry.model.Capabilities["transcription_output"] {
				emit = transcriptEmitter(emit)
			} else if task == nil || !task.agent {
				emit = groundingEmitter(emit)
			}
			return emit
		}
		var err error
		defer func() {
			_, terminal := unwrapInteractionTerminalError(err)
			if finish == nil && !terminal && task != nil && (ctx.Err() != nil || err != nil) {
				task.cancel()
			}
		}()
		err = read(pipeline())
		for again != nil && err != nil && ctx.Err() == nil && !committed && !errors.Is(err, errStopSequenceMatched) {
			var resent bool
			if resent, err = again(err, delivered); !resent {
				break
			}
			if err == nil {
				held, turn, output, usage, finish = nil, modelTurn{}, Output{}, nil, nil
				matcher = newStopSequenceMatcher(request.Config.StopSequences)
				err = read(pipeline())
			}
		}
		if errors.Is(err, errStopSequenceMatched) {
			if finish == nil && task != nil {
				task.cancel()
			}
			if len(held) > 0 {
				_ = releaseHeld()
			}
			finishAtStopSequence(ctx, request, output, stopTokenCount, matchedStopSequence, writeEvent)
			err = ctx.Err()
		}
		if err == nil && finish != nil && ctx.Err() == nil {
			if restoring && c.turns != nil {
				c.turns.store(apiKey, request.turnChain.tip, turn)
			}
			err = send(*finish)
		}
		if err == nil || ctx.Err() != nil {
			if !delivered {
				ready <- ctx.Err()
			}
			return
		}
		unwrapped, _ := unwrapInteractionTerminalError(err)
		if !delivered {
			ready <- unwrapped
			return
		}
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
	// textStart 是步骤第一段文字在全部正文中的起始字节位置，texted 为真时有效
	textStart int
	texted    bool
}

// interactionStreamDecoder 维护 Interaction 流式解码的步骤与签名状态
type interactionStreamDecoder struct {
	method           string
	steps            map[int64]*interactionStepState
	callSteps        map[string]*interactionStepState
	pendingSignature string
	// textLength 是已发出正文的字节数
	textLength int
	// stepIndex 是正在解码的步骤序号
	stepIndex int64
	// received 是已收到的事件数，与官网一致不计 field 1、19 与 100 的事件
	received int
	// finished 为真表示已收到最终 interaction
	finished bool
}

func newInteractionStreamDecoder(method string) *interactionStreamDecoder {
	return &interactionStreamDecoder{
		method:    method,
		steps:     make(map[int64]*interactionStepState),
		callSteps: make(map[string]*interactionStepState),
	}
}

// read 解码一次取流的响应并关闭正文，ctx 结束时停止读取
func (d *interactionStreamDecoder) read(ctx context.Context, response *RPCResponse, emit func(Event) error) error {
	if err := response.readStream(ctx, d.decode, emit); !errors.Is(err, errStreamTailTimeout) {
		return err
	}
	return nil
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
	return newInteractionStreamDecoder(method).decode(source, emit)
}

// interactionStreamEndedError 表示取流的正文在给出最终 interaction 之前结束
type interactionStreamEndedError struct {
	err error
}

func (e *interactionStreamEndedError) Error() string { return e.err.Error() }

func (e *interactionStreamEndedError) Unwrap() error { return e.err }

// jsonInputEnded 判断解码错误是否为输入提前结束
func jsonInputEnded(err error) bool {
	var syntax *json.SyntaxError
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &syntax) && syntax.Error() == "unexpected end of JSON input"
}

// decode 按网络顺序解码一条流，正文在最终 interaction 之前结束时返回 interactionStreamEndedError
func (d *interactionStreamDecoder) decode(source io.Reader, emit func(Event) error) error {
	method := d.method
	reader := &streamReadRecorder{source: source}
	decoder := json.NewDecoder(newSparseJSONReader(reader))
	decoder.UseNumber()
	index := 0
	fail := func(path string, detail string, cause error) error {
		err := reader.failure(method, index, &ProtocolEvidenceError{Method: method, Path: path, Detail: detail})
		if jsonInputEnded(cause) {
			err = &interactionStreamEndedError{err: err}
		}
		return err
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return fail("$", "根值不是数组", err)
	}
	if !decoder.More() {
		return fail("$", "根数组缺少事件列表", io.ErrUnexpectedEOF)
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return fail("$[0]", "事件列表不是数组", err)
	}
	for ; decoder.More(); index++ {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return fail(fmt.Sprintf("$[0][%d]", index), err.Error(), err)
		}
		done, err := d.decodeEvent(raw, emit)
		if err != nil {
			return err
		}
		d.finished = d.finished || done
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
		return fail("$[0]", "事件列表没有正常结束", err)
	}
	for field := 1; decoder.More(); field++ {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return fail("$", err.Error(), err)
		}
		// 一旦收到错误状态就返回，避免后续字段阻塞时误按受控超时结算。
		if field == 1 {
			if err := trailerError(method, raw); err != nil {
				return interactionContentPolicyError(err)
			}
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
		return fail("$", "根数组没有正常结束", err)
	}
	if !d.finished {
		return &interactionStreamEndedError{err: &StreamInterruptedError{Method: method, Frames: index, Err: errMissingFinishFrame}}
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
	if isJSONNull(rawAt(event, 0)) && isJSONNull(rawAt(event, 18)) && isJSONNull(rawAt(event, 99)) {
		d.received++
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
	return true, d.finish(interaction, "$event[19][0]", raw, emit)
}

// finish 把最终 interaction 的状态、用量与环境 ID 转为规范事件，path 是它在 raw 中的位置
func (d *interactionStreamDecoder) finish(interaction []json.RawMessage, path string, raw json.RawMessage, emit func(Event) error) error {
	status, err := optionalIntField(interaction, 1, path, raw)
	if err != nil {
		return withMethod(err, d.method)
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
		return &interactionTerminalError{err: &RPCError{Method: d.method, StatusCode: http.StatusBadGateway, Message: message}}
	case 5:
		return &interactionTerminalError{err: &RPCError{Method: d.method, StatusCode: http.StatusBadGateway, Message: "interaction cancelled"}}
	default:
		return &ProtocolEvidenceError{Method: d.method, Path: path + "[1]", Detail: fmt.Sprintf("未识别的最终状态 %d", status), Raw: cloneRaw(raw)}
	}
	if err := d.flushSignature(emit); err != nil {
		return err
	}
	if usage := rawAt(interaction, 12); !isJSONNull(usage) {
		decoded, err := decodeInteractionUsage(d.method, usage, raw)
		if err != nil {
			return err
		}
		if err := emit(Event{Kind: EventUsage, Usage: decoded}); err != nil {
			return err
		}
	}
	environmentID := ""
	if value := rawAt(interaction, 24); !isJSONNull(value) {
		if environmentID, err = rawString(value, path+"[24]", raw); err != nil {
			return withMethod(err, d.method)
		}
	}
	return emit(Event{Kind: EventFinish, FinishReason: finishReason, EnvironmentID: environmentID})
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
	d.stepIndex = stepIndex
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
		// field 4：代码执行结果 [output, isError]，流式步骤开始时为空数组，结果在其后的增量中
		if fields, err := rawArray(result[3], "$tool_result[3]", evidence); err == nil && len(fields) == 0 {
			return nil
		}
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
	d.stepIndex = stepIndex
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
		payload, _ := json.Marshal(map[string]any{"queries": state.queries})
		if err := emit(Event{Kind: EventServerToolCall, ToolCall: &ServerToolStep{ID: state.callID, Type: "GOOGLE_MAPS", Data: payload}}); err != nil {
			return err
		}
		return emit(Event{Kind: EventGrounding, Grounding: &GroundingMetadata{WebSearchQueries: slices.Clone(state.queries)}})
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
	d.stepIndex = stepIndex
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
				if !state.texted {
					state.texted, state.textStart = true, d.textLength
				}
				d.textLength += len(decoded)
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
			if err := decodeInteractionAnnotations(d.method, value, state.textStart, evidence, emit); err != nil {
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
			state.addQueries(rawAt(rx, 0), "$delta[1][11][3][0]", evidence)
		}
	case !isJSONNull(rawAt(fields, 4)):
		// field 5：[工具名(0), 服务器名(1), nil, Struct(args)(3)]
		state.toolType = "mcp"
		if mcp, err := rawArray(fields[4], "$delta[1][11][4]", evidence); err == nil {
			if name, _ := optionalStringField(mcp, 0, "$delta[1][11][4]", evidence); name != "" {
				state.funcName = name
			}
			if arguments := rawAt(mcp, 3); !isJSONNull(arguments) {
				if decoded, err := decodeWireStructObject(arguments, "$delta[1][11][4][3]", evidence); err == nil {
					state.argsMap = decoded
				}
			}
		}
	case !isJSONNull(rawAt(fields, 5)):
		state.toolType = "file_search"
	case !isJSONNull(rawAt(fields, 6)):
		// field 7：[[queries(0)]]
		state.toolType = "google_maps"
		if maps, err := rawArray(fields[6], "$delta[1][11][6]", evidence); err == nil {
			state.addQueries(rawAt(maps, 0), "$delta[1][11][6][0]", evidence)
		}
	}
	return nil
}

// addQueries 追加搜索或地图调用参数 [queries] 中未记录的检索词
func (s *interactionStepState) addQueries(raw json.RawMessage, path string, evidence json.RawMessage) {
	if isJSONNull(raw) {
		return
	}
	arguments, err := rawArray(raw, path, evidence)
	if err != nil {
		return
	}
	queries, _ := stringSliceField(arguments, 0, path, evidence)
	for _, query := range queries {
		if !slices.Contains(s.queries, query) {
			s.queries = append(s.queries, query)
		}
	}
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
		// field 5：MCP 工具结果 [工具名(0), 服务器名(1), nil, nil, str(4), struct(5)]
		if i1a, err := rawArray(fields[4], "$delta[1][12][4]", evidence); err == nil {
			name, _ := optionalStringField(i1a, 0, "$delta[1][12][4]", evidence)
			data := decodeToolPayload(rawAt(i1a, 5), rawAt(i1a, 4), evidence)
			return emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: state.callID, Type: "CUSTOM", Name: name, Data: data}})
		}
	case !isJSONNull(rawAt(fields, 6)):
		// field 7：Google 地图结果 [items(0)]，每项为 [places, 地图小组件 token]
		if maps, err := rawArray(fields[6], "$delta[1][12][6]", evidence); err == nil {
			return d.emitMapsResult(state.callID, rawAt(maps, 0), evidence, emit)
		}
	}
	return nil
}

// emitMapsResult 把地图检索结果发为 EventServerToolResponse，含小组件 token 时附发 EventGrounding
func (d *interactionStreamDecoder) emitMapsResult(callID string, itemsRaw json.RawMessage, evidence json.RawMessage, emit func(Event) error) error {
	items, err := rawArray(itemsRaw, "$maps_results", evidence)
	if err != nil {
		return nil
	}
	places := make([]map[string]any, 0)
	token := ""
	for _, item := range items {
		fields, err := rawArray(item, "$maps_results[]", evidence)
		if err != nil {
			continue
		}
		if value, _ := optionalStringField(fields, 1, "$maps_results[]", evidence); value != "" {
			token = value
		}
		entries, _ := rawArray(rawAt(fields, 0), "$maps_results[][0]", evidence)
		for _, entry := range entries {
			if place := interactionPlace(entry, evidence); place.URI != "" {
				places = append(places, map[string]any{"place_id": place.PlaceID, "title": place.Title, "uri": place.URI})
			}
		}
	}
	payload := map[string]any{"places": places}
	if token != "" {
		payload["widget_context_token"] = token
	}
	data, _ := json.Marshal(payload)
	if err := emit(Event{Kind: EventServerToolResponse, ToolResponse: &ServerToolStep{ID: callID, Type: "GOOGLE_MAPS", Data: data}}); err != nil || token == "" {
		return err
	}
	return emit(Event{Kind: EventGrounding, Grounding: &GroundingMetadata{MapsWidgetContextToken: token}})
}

// interactionPlace 解码地点 [place_id, 名称, 网址]，缺少网址时 URI 为空
func interactionPlace(raw json.RawMessage, evidence json.RawMessage) GroundingChunk {
	place := GroundingChunk{Source: "maps"}
	if fields, err := rawArray(raw, "$place", evidence); err == nil {
		place.PlaceID, _ = optionalStringField(fields, 0, "$place", evidence)
		place.Title, _ = optionalStringField(fields, 1, "$place", evidence)
		place.URI, _ = optionalStringField(fields, 2, "$place", evidence)
	}
	return place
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
		if suggestion, _ := optionalStringField(fields, suggestionIndex, "$search_results[]", evidence); rendered == "" {
			rendered = suggestion
		}
		if len(entry) > 0 {
			results = append(results, entry)
		}
	}
	payload := map[string]any{}
	if rendered != "" {
		payload["search_suggestions"] = rendered
	}
	if len(results) > 0 {
		payload["results"] = results
	}
	data, _ := json.Marshal(payload)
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
	case len(tools.MCPServers) > 0 && applyDefaults:
		return nil, fmt.Errorf("%s 不接受 %s 工具", subject, "mcp_server")
	case len(tools.FileSearch) > 0:
		return nil, fmt.Errorf("%s 不接受 %s 工具", subject, "file_search")
	case tools.ComputerUse != nil && applyDefaults:
		return nil, fmt.Errorf("%s 不接受 %s 工具", subject, "computer_use")
	}
	code := false
	webSearch := tools.GoogleSearch != nil && tools.GoogleSearch.WebSearch
	imageSearch := tools.GoogleSearch != nil && tools.GoogleSearch.ImageSearch
	fetch, googleMaps := false, false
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
		case "google_maps":
			if applyDefaults {
				return nil, fmt.Errorf("%s 不接受 %s 工具", subject, name)
			}
			googleMaps = true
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
	if computer := tools.ComputerUse; computer != nil {
		// Tool field 4：field 1 为运行环境，field 2 为不使用的预置函数
		environment, ok := computerEnvironments[computer.Environment]
		if !ok {
			return nil, fmt.Errorf("computer use environment %q 不受支持", computer.Environment)
		}
		config := []any{environment}
		if len(computer.ExcludedPredefinedFunctions) > 0 {
			config = append(config, computer.ExcludedPredefinedFunctions)
		}
		list = append(list, []any{nil, nil, nil, config})
	}
	for _, server := range tools.MCPServers {
		// Tool field 5：名称、网址、请求头与允许调用的工具 [[模式?, 名称...]]
		config := []any{server.Name, server.URL}
		if len(server.Headers) > 0 {
			headers := make([]any, 0, len(server.Headers))
			for _, name := range slices.Sorted(maps.Keys(server.Headers)) {
				headers = append(headers, []any{name, server.Headers[name]})
			}
			config = setWireField(config, 2, headers)
		}
		if len(server.AllowedTools) > 0 {
			config = setWireField(config, 3, []any{[]any{nil, server.AllowedTools}})
		}
		list = append(list, []any{nil, nil, nil, nil, config})
	}
	if googleMaps {
		// Tool field 8：field 1 要求返回地图小组件 token，field 2 与 3 为用户所在纬度与经度
		config := []any{}
		if tools.MapsWidget {
			config = append(config, true)
		}
		if place := tools.ToolConfig.Retrieval; place != nil && place.Latitude != nil && place.Longitude != nil {
			config = setWireField(setWireField(config, 1, *place.Latitude), 2, *place.Longitude)
		}
		list = append(list, []any{nil, nil, nil, nil, nil, nil, nil, config})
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

// encodeGetInteractionRequest 编码 GetInteractionStream 与 GetInteraction 请求，streaming 为真时 field 2 为 1，usedHostedProject 为真时在 field 8 回传 1
func encodeGetInteractionRequest(id string, model string, usedHostedProject bool, streaming bool) ([]byte, int, error) {
	req := []any{id, nil, nil, nil, nil, int64(1), wireModelName(model)}
	if streaming {
		req[1] = int64(1)
	}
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
	usedHostedProject, err := optionalField(values, 29, "$", raw, rawBool)
	if err != nil {
		return "", false, withMethod(err, "CreateInteraction")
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

// interactionStreamRetries 累计同一后台任务连续没有新进展的取流失败次数
type interactionStreamRetries struct {
	// attempts 为全部失败次数，deadlineAuth 为其中 RPC 码 4 与 16 的次数，forbidden 为其中建流 403 短竞态的次数
	attempts, deadlineAuth, forbidden int
	// received 是以往单次取流收到的最多事件数
	received int
}

// isInteractionStreamForbidden 判断建流阶段的 403 是否为任务刚创建尚未可见的短竞态，写明拒绝原因的确定性 accessDenial 除外
func isInteractionStreamForbidden(err error) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.StatusCode == http.StatusForbidden && rpcErr.accessDenial() == nil
}

// interactionStreamDisconnected 判断取流是否因连接断开或正文在最终 interaction 之前结束而失败
func interactionStreamDisconnected(err error) bool {
	var ended *interactionStreamEndedError
	var interrupted *StreamInterruptedError
	var transport *url.Error
	return errors.As(err, &ended) || errors.As(err, &interrupted) || errors.As(err, &transport)
}

// retry 记录一次取流失败，返回是否以同一 interaction ID 重接；received 为这次取流收到的事件数，elapsed 为持续时间，connecting 表示失败发生在建流阶段
// 与官网前端相同重接 RPC 码 14（UNAVAILABLE）、4（DEADLINE_EXCEEDED）、连接断开与没有最终 interaction 就结束的流，码 16（UNAUTHENTICATED）只在取流持续满 interactionStreamUnauthenticatedRetryAfter 时重接；收到的事件多于以往时次数重新计算
// 建流阶段非 accessDenial 的 403 按任务刚创建尚未可见的短竞态重接，单独受次数上限约束
func (r *interactionStreamRetries) retry(ctx context.Context, err error, received int, elapsed time.Duration, connecting bool) bool {
	if ctx.Err() != nil {
		return false
	}
	deadlineAuth, forbidden := 0, 0
	var rpcErr *RPCError
	switch {
	case connecting && isInteractionStreamForbidden(err):
		forbidden = 1
	case errors.As(err, &rpcErr):
		switch {
		case rpcErr.Code == 14:
		case rpcErr.Code == 4, rpcErr.Code == 16 && elapsed >= interactionStreamUnauthenticatedRetryAfter:
			deadlineAuth = 1
		default:
			return false
		}
	case !interactionStreamDisconnected(err):
		return false
	}
	if received > r.received {
		*r = interactionStreamRetries{attempts: 1, received: received}
		return true
	}
	r.attempts++
	r.deadlineAuth += deadlineAuth
	r.forbidden += forbidden
	return r.attempts <= interactionStreamMaxRetries && r.deadlineAuth <= interactionStreamMaxDeadlineAuthRetries && r.forbidden <= interactionStreamMaxForbiddenRetries
}

// exhausted 表示连接断开、码 14、4 与 16 的重接次数已用完，只有建流 403 用完次数时为假
func (r *interactionStreamRetries) exhausted() bool {
	return r.attempts > interactionStreamMaxRetries || r.deadlineAuth > interactionStreamMaxDeadlineAuthRetries
}

// errInteractionReplayMismatch 表示重接后重放的内容与已交付的不同，调用方收到的是断开时的错误
var errInteractionReplayMismatch = errors.New("interaction replay mismatch")

// interactionReplay 按步骤与类型记录后台任务已交付的内容；重接后的流从头重放，只放行没有交付过的部分，归读取该任务的协程使用
type interactionReplay struct {
	delivered map[interactionReplayKey]*interactionDelivered
	// lastStep 是已交付内容的最大步骤序号，replayedTo 是本次取流开始时的 lastStep，首次取流为 0
	lastStep, replayedTo int64
}

// interactionReplayKey 是一个步骤中的一类内容
type interactionReplayKey struct {
	step int64
	kind EventKind
}

// interactionDelivered 是已交付的文字与其余事件的摘要，textAt 与 itemAt 为本次取流已核对到的位置
type interactionDelivered struct {
	text           strings.Builder
	items          []string
	textAt, itemAt int
}

// restart 在重接前把核对位置移回开头
func (r *interactionReplay) restart() {
	r.replayedTo = r.lastStep
	for _, seen := range r.delivered {
		seen.textAt, seen.itemAt = 0, 0
	}
}

// next 核对 step 步骤的 event 并返回其中没有交付过的部分，全部交付过时 fresh 为假；用量与结束事件原样放行
func (r *interactionReplay) next(step int64, event Event) (rest Event, fresh bool, err error) {
	if event.Kind == EventUsage || event.Kind == EventFinish {
		return event, true, nil
	}
	key := interactionReplayKey{step: step, kind: event.Kind}
	seen := r.delivered[key]
	if seen == nil {
		// 步骤按顺序生成，重放中出现在已交付步骤之前的新内容说明步骤对不上
		if step < r.replayedTo {
			return event, false, errInteractionReplayMismatch
		}
		if r.delivered == nil {
			r.delivered = make(map[interactionReplayKey]*interactionDelivered)
		}
		seen = &interactionDelivered{}
		r.delivered[key] = seen
	}
	r.lastStep = max(r.lastStep, step)
	if event.Text != "" {
		delivered := seen.text.String()[seen.textAt:]
		same := min(len(delivered), len(event.Text))
		if event.Text[:same] != delivered[:same] {
			return event, false, errInteractionReplayMismatch
		}
		event.Text = event.Text[same:]
		seen.text.WriteString(event.Text)
		seen.textAt += same + len(event.Text)
		return event, event.Text != "", nil
	}
	digest := interactionEventDigest(event)
	seen.itemAt++
	if seen.itemAt <= len(seen.items) {
		if seen.items[seen.itemAt-1] != digest {
			err = errInteractionReplayMismatch
		}
		return event, false, err
	}
	seen.items = append(seen.items, digest)
	return event, true, nil
}

// interactionEventDigest 返回文字以外的事件用于核对重放的摘要，媒体取类型与 SHA-256，思考签名不参与核对
func interactionEventDigest(event Event) string {
	if event.Kind == EventThoughtSignature {
		return ""
	}
	if event.InlineData != nil {
		sum := event.InlineData.SHA256()
		return event.InlineData.MIME + string(sum[:])
	}
	event.ThoughtSignature = ""
	if event.FunctionCall != nil {
		call := *event.FunctionCall
		call.ThoughtSignature = ""
		event.FunctionCall = &call
	}
	encoded, _ := json.Marshal(event)
	return string(encoded)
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

// runInteractionTaskStream 读取后台任务的 GetInteractionStream 并映射为规范事件，取流断开时以同一 interaction ID 重接，不重复创建任务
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
	task := &interactionTask{
		id: id, account: accountID, agent: route.IsAgent(),
		cancel: c.newInteractionCancel(accountID, id, request.Model, usedHostedProject),
	}
	body, proofAt, err := encodeGetInteractionRequest(id, request.Model, usedHostedProject, true)
	if err != nil {
		task.cancel()
		return nil, err
	}
	poll := interactionPoll{}
	if poll.body, poll.proofAt, err = encodeGetInteractionRequest(id, request.Model, usedHostedProject, false); err != nil {
		task.cancel()
		return nil, err
	}
	return c.interactionEvents(ctx, request, entry, func(emit func(Event) error) error {
		return c.readInteractionTask(ctx, request, id, body, proofAt, poll, emit)
	}, nil, task, apiKey, restoring)
}

// readInteractionTask 按官网的条件与退避连接并读取同一后台任务，直到最终 interaction 或不能重接的错误，重接次数用完后改以 poll 查询；每次连接重签 WAA proof
// 重接后的流从头重放，emit 只收到没有交付过的内容；重放与已交付的内容不同时返回断开时的错误
func (c *Client) readInteractionTask(ctx context.Context, request GenerateRequest, id string, body []byte, proofAt int, poll interactionPoll, emit func(Event) error) error {
	// GetInteractionStream 的 WAA 绑定输入是 interaction ID，清零 continuationProof 确保每次重签
	proofRequest := request
	proofRequest.continuationProof = ""
	proofRequest.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: id}}}}
	var retries interactionStreamRetries
	var replay interactionReplay
	var interrupted error
	for {
		stream := newRPCRequest("GetInteractionStream", request.AccountID, request.ID, bytes.Clone(body), true)
		stream.ProofAt = proofAt
		c.applyBenefitTier(stream.Method, request.AccountID, stream.Header)
		startedAt := time.Now()
		decoder := newInteractionStreamDecoder("GetInteractionStream")
		response, err := c.protected.DoProtected(ctx, proofRequest, stream)
		if err != nil {
			err = fmt.Errorf("发送 AI Studio GetInteractionStream: %w", err)
		} else {
			response, err = validateRPCResponse("GetInteractionStream", response)
		}
		connecting := err != nil
		if !connecting {
			err = decoder.read(ctx, response, func(event Event) error {
				rest, fresh, err := replay.next(decoder.stepIndex, event)
				if err != nil || !fresh {
					return err
				}
				return emit(rest)
			})
		}
		if errors.Is(err, errInteractionReplayMismatch) {
			return interrupted
		}
		if err == nil || decoder.finished {
			return err
		}
		if !retries.retry(ctx, err, decoder.received, time.Since(startedAt), connecting) {
			if ctx.Err() == nil && retries.exhausted() {
				return poll.run(ctx, c, proofRequest, &replay, err, emit)
			}
			return err
		}
		interrupted = err
		replay.restart()
		if err := waitInteractionBackoff(ctx, retries.attempts); err != nil {
			return err
		}
	}
}

// generateInteractionTask 经 CreateInteraction 创建后台任务，再经 GetInteractionStream 读取增量与终态
// 调用方终态前取消或建流失败时，在后台发送 CancelInteraction；依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
func (c *Client) generateInteractionTask(ctx context.Context, request GenerateRequest, entry modelEntry, route InteractionRouting, apiKey string, restoring bool) (<-chan Event, error) {
	reason := ""
	if request.Unary {
		reason = "该模型使用 CreateInteraction 后台任务，收集完成后返回"
	}
	reportUpstreamMode(ctx, "GetInteractionStream", "stream", 0, reason)
	response, err := c.sendInteraction(ctx, request, entry, route, "CreateInteraction", false)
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

// decodeInteractionAnnotations 解码 content field 10 的注解：每项 field 1 与 2 为步骤文字中的起止字节位置，field 4 为来源网址与标题，field 6 为地点，field 7 为转写的 WordInfo
// 发出的位置加上 offset，即步骤文字在全部正文中的起始字节位置
// WordInfo 以 Text 为空的 EventText 发出，Citation 为其在正文中的位置；地点以一个来源与一个支撑片段的 EventGrounding 发出；其余种类的注解没有对应的规范事件，不发出
func decodeInteractionAnnotations(method string, value json.RawMessage, offset int, raw json.RawMessage, emit func(Event) error) error {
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
			citation := &Citation{Start: offset + int(start), End: offset + int(end)}
			if word := rawAt(fields, 6); !isJSONNull(word) {
				metadata, err := decodeInteractionWordInfo(method, word, "$delta[1][9][][6]", raw)
				if err != nil {
					return err
				}
				if err := emit(Event{Kind: EventText, Part: Part{Transcript: &metadata}, Citation: citation}); err != nil {
					return err
				}
				continue
			}
			if place := interactionPlace(rawAt(fields, 5), raw); place.URI != "" {
				grounding := &GroundingMetadata{Chunks: []GroundingChunk{place}, Supports: []GroundingSupport{{
					Segment: GroundingSegment{StartIndex: citation.Start, EndIndex: citation.End}, ChunkIndices: []int{0},
				}}}
				if err := emit(Event{Kind: EventGrounding, Grounding: grounding}); err != nil {
					return err
				}
				continue
			}
			source := interactionStrings(fields[3])
			if len(source) == 0 {
				continue
			}
			citation.URL = source[0]
			if len(source) > 1 {
				citation.Title = source[1]
			}
			if err := emit(Event{Kind: EventCitation, Citation: citation}); err != nil {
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
		if mimeType == "audio/l16" {
			// PCM 的采样率（Hz）与声道数写在 field 4 与 5
			for index, name := range []string{"rate", "channels"} {
				value, err := optionalIntField(media, index+3, path, raw)
				if err != nil {
					return nil, withMethod(err, method)
				}
				if value > 0 {
					mimeType += fmt.Sprintf("; %s=%d", name, value)
				}
			}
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
