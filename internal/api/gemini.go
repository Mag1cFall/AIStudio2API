package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
)

type geminiRequest struct {
	Contents          []geminiContent        `json:"contents"`
	SystemInstruction *geminiContent         `json:"systemInstruction"`
	GenerationConfig  geminiGenerationConfig `json:"generationConfig"`
	Tools             []geminiToolGroup      `json:"tools"`
	ToolConfig        geminiToolConfig       `json:"toolConfig"`
	SafetySettings    []geminiSafetySetting  `json:"safetySettings"`
	CachedContent     string                 `json:"cachedContent"`
	ServiceTier       string                 `json:"serviceTier"`
	Store             *bool                  `json:"store"`
	Labels            map[string]string      `json:"labels"`
	// GenerateContentRequest 为 countTokens 携带的完整生成请求
	GenerateContentRequest *geminiRequest `json:"generateContentRequest"`
}

type geminiSafetySetting struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
}

type geminiContent struct {
	Role  string       `json:"role"`
	Parts []geminiPart `json:"parts"`
}

type geminiBlobPart struct {
	MIMEType    string    `json:"mimeType"`
	Data        jsonSlice `json:"data"`
	DisplayName string    `json:"displayName"`
	// preValidated 为 true 时 Data 直接指向已通过 base64simd.Validate 的裸 Base64 字节（不含外层 JSON 引号）
	preValidated bool
}

type geminiFilePart struct {
	MIMEType    string `json:"mimeType"`
	FileURI     string `json:"fileUri"`
	DisplayName string `json:"displayName"`
}

type geminiPart struct {
	Text             *string         `json:"text"`
	Thought          bool            `json:"thought"`
	ThoughtSignature string          `json:"thoughtSignature"`
	InlineData       *geminiBlobPart `json:"inlineData"`
	FileData         *geminiFilePart `json:"fileData"`
	FunctionCall     *struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
	FunctionResponse *struct {
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Response json.RawMessage `json:"response"`
		Parts    []geminiPart    `json:"parts"`
	} `json:"functionResponse"`
	ExecutableCode      *aistudio.ExecutableCode      `json:"executableCode"`
	CodeExecutionResult *aistudio.CodeExecutionResult `json:"codeExecutionResult"`
	SpeechMetadata      *aistudio.SpeechMetadata      `json:"speechMetadata"`
	ImageMetadata       *geminiImageMetadata          `json:"imageMetadata"`
	VideoMetadata       *geminiVideoMetadata          `json:"videoMetadata"`
	DocumentMetadata    *geminiDocumentMetadata       `json:"documentMetadata"`
	SpreadsheetMetadata *geminiSpreadsheetMetadata    `json:"spreadsheetMetadata"`
	AudioMetadata       *geminiAudioMetadata          `json:"audioMetadata"`
	MediaProcessing     string                        `json:"mediaProcessing"`
	ToolCall            *geminiToolStep               `json:"toolCall"`
	ToolResponse        *geminiToolStep               `json:"toolResponse"`
	MediaResolution     *geminiMediaResolution        `json:"mediaResolution"`
}

type geminiMediaResolution struct {
	Level string `json:"level"`
}

// geminiImageMetadata 为 Part.imageMetadata 的参考图角色标注
type geminiImageMetadata struct {
	ReferenceType string `json:"referenceType"`
}

// geminiVideoMetadata 为 Part.videoMetadata 的截取起止与采样帧率
type geminiVideoMetadata struct {
	StartOffset string   `json:"startOffset"`
	EndOffset   string   `json:"endOffset"`
	FPS         *float64 `json:"fps"`
}

// geminiDocumentMetadata 为 Part.documentMetadata 的页码范围与内容层
type geminiDocumentMetadata struct {
	StartPage     int64    `json:"startPage"`
	EndPage       int64    `json:"endPage"`
	ContentLayers []string `json:"contentLayers"`
}

// geminiSpreadsheetMetadata 为 Part.spreadsheetMetadata 的单元格范围、工作表序号与内容层
type geminiSpreadsheetMetadata struct {
	VisibleCells  string   `json:"visibleCells"`
	SheetIndex    int64    `json:"sheetIndex"`
	ContentLayers []string `json:"contentLayers"`
}

// geminiAudioMetadata 为 Part.audioMetadata 的截取起止
type geminiAudioMetadata struct {
	StartOffset string `json:"startOffset"`
	EndOffset   string `json:"endOffset"`
}

// media 返回带该 Part 媒体设置与思考签名、尚未写入媒体内容的内部 Part
func (p geminiPart) media() aistudio.Part {
	media := aistudio.Part{
		ThoughtSignature: p.ThoughtSignature, MediaProcessing: p.MediaProcessing,
		VideoMetadata: (*aistudio.VideoMetadata)(p.VideoMetadata), DocumentMetadata: (*aistudio.DocumentMetadata)(p.DocumentMetadata),
		SpreadsheetMetadata: (*aistudio.SpreadsheetMetadata)(p.SpreadsheetMetadata), AudioMetadata: (*aistudio.AudioMetadata)(p.AudioMetadata),
	}
	if p.MediaResolution != nil {
		media.MediaResolution = p.MediaResolution.Level
	}
	return media
}

// geminiToolStep 为 Part.toolCall 与 Part.toolResponse 的服务端工具步骤
type geminiToolStep struct {
	ID       string          `json:"id"`
	ToolType string          `json:"toolType"`
	ToolName string          `json:"toolName"`
	Args     json.RawMessage `json:"args"`
	Response json.RawMessage `json:"response"`
}

func (step geminiToolStep) step(payload json.RawMessage) *aistudio.ServerToolStep {
	return &aistudio.ServerToolStep{ID: step.ID, Type: step.ToolType, Name: step.ToolName, Data: payload}
}

func (p geminiPart) speechMetadata() *aistudio.SpeechMetadata {
	metadata := p.SpeechMetadata
	if metadata == nil || strings.TrimSpace(metadata.Speaker) == "" && strings.TrimSpace(metadata.Style) == "" {
		return nil
	}
	return &aistudio.SpeechMetadata{Speaker: strings.TrimSpace(metadata.Speaker), Style: strings.TrimSpace(metadata.Style)}
}

type geminiGenerationConfig struct {
	Temperature         *float64                   `json:"temperature"`
	TopP                *float64                   `json:"topP"`
	TopK                *int                       `json:"topK"`
	CandidateCount      *int64                     `json:"candidateCount"`
	MaxOutputTokens     *int64                     `json:"maxOutputTokens"`
	StopSequences       []string                   `json:"stopSequences"`
	ResponseMIMEType    string                     `json:"responseMimeType"`
	ResponseSchema      json.RawMessage            `json:"responseSchema"`
	ResponseJSONSchema  json.RawMessage            `json:"responseJsonSchema"`
	ResponseFormat      geminiResponseFormats      `json:"responseFormat"`
	ResponseModalities  []string                   `json:"responseModalities"`
	ImageConfig         *geminiImageConfig         `json:"imageConfig"`
	VideoConfig         *geminiVideoConfig         `json:"videoConfig"`
	SpeechConfig        *geminiSpeechConfig        `json:"speechConfig"`
	TranscriptionConfig *geminiTranscriptionConfig `json:"audioTranscriptionConfig"`
	EnhancedCivic       bool                       `json:"enableEnhancedCivicAnswers"`
	Seed                *int64                     `json:"seed"`
	MediaResolution     string                     `json:"mediaResolution"`
	ThinkingConfig      *struct {
		ThinkingBudget  *int64 `json:"thinkingBudget"`
		ThinkingLevel   string `json:"thinkingLevel"`
		IncludeThoughts bool   `json:"includeThoughts"`
	} `json:"thinkingConfig"`
}

type geminiTranscriptionConfig struct {
	LanguageCodes     []string  `json:"languageCodes"`
	CustomVocabulary  []string  `json:"customVocabulary"`
	AdaptationPhrases []string  `json:"adaptationPhrases"`
	WordTimestamp     bool      `json:"wordTimestamp"`
	Diarization       bool      `json:"diarization"`
	LanguageAuto      *struct{} `json:"languageAuto"`
	LanguageHints     *struct {
		LanguageCodes []string `json:"languageCodes"`
	} `json:"languageHints"`
	Mode       string `json:"mode"`
	SourceText string `json:"sourceText"`
}

type geminiImageOutputOptions struct {
	MIMEType           string `json:"mimeType"`
	CompressionQuality *int   `json:"compressionQuality"`
}

type geminiImageConfig struct {
	Task                     string                    `json:"task"`
	AspectRatio              string                    `json:"aspectRatio"`
	ImageSize                string                    `json:"imageSize"`
	Background               string                    `json:"background"`
	OutputMIMEType           string                    `json:"outputMimeType"`
	OutputCompressionQuality *int                      `json:"outputCompressionQuality"`
	ImageOutputOptions       *geminiImageOutputOptions `json:"imageOutputOptions"`
}

type geminiImageResponseFormat struct {
	MIMEType    string `json:"mimeType"`
	AspectRatio string `json:"aspectRatio"`
	ImageSize   string `json:"imageSize"`
	Background  string `json:"background"`
	// Delivery 是 responseFormat.image 的交付方式，URI 时图片上传为文件
	Delivery string `json:"delivery"`
}

// geminiVideoConfig 是 generationConfig.videoConfig 扩展字段，task 沿用 Interactions 的 video_config.task
type geminiVideoConfig struct {
	Task string `json:"task"`
}

type geminiResponseFormat struct {
	Text *struct {
		MIMEType string          `json:"mimeType"`
		Schema   json.RawMessage `json:"schema"`
	} `json:"text"`
	Image *geminiImageResponseFormat `json:"image"`
	Audio *struct {
		MIMEType   string `json:"mimeType"`
		SampleRate int    `json:"sampleRate"`
		BitRate    int    `json:"bitRate"`
		Delivery   string `json:"delivery"`
	} `json:"audio"`
	Video *struct {
		AspectRatio string          `json:"aspectRatio"`
		Duration    json.RawMessage `json:"duration"`
		Resolution  string          `json:"resolution"`
	} `json:"video"`
}

// geminiResponseFormats 为 generationConfig.responseFormat，REST 写法为单个对象，SDK 写法为数组
type geminiResponseFormats []geminiResponseFormat

func (formats *geminiResponseFormats) UnmarshalJSON(data []byte) error {
	if data[0] == '{' {
		var format geminiResponseFormat
		if err := json.Unmarshal(data, &format); err != nil {
			return err
		}
		*formats = geminiResponseFormats{format}
		return nil
	}
	return json.Unmarshal(data, (*[]geminiResponseFormat)(formats))
}

// geminiResponseFormatValues 为 responseFormat 枚举名对应的上游取值
var geminiResponseFormatValues = map[string]string{
	"APPLICATION_JSON":                "application/json",
	"TEXT_PLAIN":                      "text/plain",
	"ASPECT_RATIO_ONE_BY_ONE":         "1:1",
	"ASPECT_RATIO_TWO_BY_THREE":       "2:3",
	"ASPECT_RATIO_THREE_BY_TWO":       "3:2",
	"ASPECT_RATIO_THREE_BY_FOUR":      "3:4",
	"ASPECT_RATIO_FOUR_BY_THREE":      "4:3",
	"ASPECT_RATIO_FOUR_BY_FIVE":       "4:5",
	"ASPECT_RATIO_FIVE_BY_FOUR":       "5:4",
	"ASPECT_RATIO_NINE_BY_SIXTEEN":    "9:16",
	"ASPECT_RATIO_SIXTEEN_BY_NINE":    "16:9",
	"ASPECT_RATIO_TWENTY_ONE_BY_NINE": "21:9",
	"ASPECT_RATIO_ONE_BY_EIGHT":       "1:8",
	"ASPECT_RATIO_EIGHT_BY_ONE":       "8:1",
	"ASPECT_RATIO_ONE_BY_FOUR":        "1:4",
	"ASPECT_RATIO_FOUR_BY_ONE":        "4:1",
	"IMAGE_SIZE_FIVE_TWELVE":          "512",
	"IMAGE_SIZE_ONE_K":                "1K",
	"IMAGE_SIZE_TWO_K":                "2K",
	"IMAGE_SIZE_FOUR_K":               "4K",
	"IMAGE_SIZE_EIGHT_K":              "8K",
}

func geminiResponseFormatValue(value string) string {
	if mapped, ok := geminiResponseFormatValues[value]; ok {
		return mapped
	}
	return value
}

type geminiVoiceConfig struct {
	PrebuiltVoiceConfig *struct {
		VoiceName string `json:"voiceName"`
	} `json:"prebuiltVoiceConfig"`
	Voice string `json:"voice"`
}

// voices 依次返回 prebuiltVoiceConfig.voiceName 与自定义 voice
func (config geminiVoiceConfig) voices() (string, string) {
	name := ""
	if config.PrebuiltVoiceConfig != nil {
		name = strings.TrimSpace(config.PrebuiltVoiceConfig.VoiceName)
	}
	return name, strings.TrimSpace(config.Voice)
}

type geminiSpeakerVoiceConfig struct {
	Speaker     string            `json:"speaker"`
	VoiceConfig geminiVoiceConfig `json:"voiceConfig"`
}

type geminiSpeechConfig struct {
	VoiceConfig             *geminiVoiceConfig `json:"voiceConfig"`
	LanguageCode            string             `json:"languageCode"`
	MultiSpeakerVoiceConfig *struct {
		Mode                string                     `json:"mode"`
		SpeakerVoiceConfigs []geminiSpeakerVoiceConfig `json:"speakerVoiceConfigs"`
	} `json:"multiSpeakerVoiceConfig"`
}

type geminiToolGroup struct {
	FunctionDeclarations []struct {
		Name                 string          `json:"name"`
		Description          string          `json:"description"`
		Parameters           json.RawMessage `json:"parameters"`
		ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
		Response             json.RawMessage `json:"response"`
		ResponseJSONSchema   json.RawMessage `json:"responseJsonSchema"`
	} `json:"functionDeclarations"`
	GoogleSearch          json.RawMessage `json:"googleSearch"`
	GoogleSearchRetrieval json.RawMessage `json:"googleSearchRetrieval"`
	URLContext            json.RawMessage `json:"urlContext"`
	CodeExecution         json.RawMessage `json:"codeExecution"`
	GoogleMaps            json.RawMessage `json:"googleMaps"`
	ImageSearch           json.RawMessage `json:"imageSearch"`
	ComputerUse           *struct {
		Environment                    string   `json:"environment"`
		ExcludedPredefinedFunctions    []string `json:"excludedPredefinedFunctions"`
		DisabledSafetyPolicies         []string `json:"disabledSafetyPolicies"`
		EnablePromptInjectionDetection bool     `json:"enablePromptInjectionDetection"`
	} `json:"computerUse"`
	MCPServers []struct {
		Name      string `json:"name"`
		Transport struct {
			URL              string            `json:"url"`
			Headers          map[string]string `json:"headers"`
			Timeout          string            `json:"timeout"`
			SSEReadTimeout   string            `json:"sseReadTimeout"`
			TerminateOnClose *bool             `json:"terminateOnClose"`
		} `json:"streamableHttpTransport"`
	} `json:"mcpServers"`
	FileSearch json.RawMessage `json:"fileSearch"`
}

type geminiToolConfig struct {
	FunctionCallingConfig struct {
		Mode                 string   `json:"mode"`
		AllowedFunctionNames []string `json:"allowedFunctionNames"`
	} `json:"functionCallingConfig"`
	IncludeServerSideToolInvocations bool `json:"includeServerSideToolInvocations"`
	RetrievalConfig                  *struct {
		LatLng *struct {
			Latitude  *float64 `json:"latitude"`
			Longitude *float64 `json:"longitude"`
		} `json:"latLng"`
		LanguageCode string `json:"languageCode"`
	} `json:"retrievalConfig"`
}

func (s *server) handleGeminiModels(w http.ResponseWriter, r *http.Request) {
	models, err := s.service.Models(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	models = s.searchModels(models)
	page, next, err := geminiPage(r.URL.Query(), models, 50, 1000)
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	data := make([]map[string]any, 0, len(page))
	for _, model := range page {
		data = append(data, geminiModelObject(model))
	}
	response := map[string]any{"models": data}
	if next != "" {
		response["nextPageToken"] = next
	}
	writeJSON(w, http.StatusOK, officialOrder("gemini", response))
}

// geminiPage 按 pageSize 与 pageToken 分页切片，返回当前页与下一页起始偏移令牌
// pageSize 为 0 时取 defaultSize、上限为 maxSize
func geminiPage[T any](query url.Values, items []T, defaultSize int, maxSize int) ([]T, string, error) {
	size, offset := defaultSize, 0
	if value := firstQueryValue(query, "pageSize", "page_size"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 0 {
			return nil, "", fmt.Errorf("invalid pageSize %q", value)
		}
		if parsed > 0 {
			size = min(parsed, maxSize)
		}
	}
	if token := firstQueryValue(query, "pageToken", "page_token"); token != "" {
		parsed, err := strconv.Atoi(token)
		if err != nil || parsed < 0 || parsed > len(items) {
			return nil, "", fmt.Errorf("invalid pageToken %q", token)
		}
		offset = parsed
	}
	end := min(offset+size, len(items))
	if end < len(items) {
		return items[offset:end], strconv.Itoa(end), nil
	}
	return items[offset:end], "", nil
}

func (s *server) handleGeminiModel(w http.ResponseWriter, r *http.Request) {
	modelID := r.PathValue("model")
	if _, operation, ok := strings.Cut(modelID, "/operations/"); ok {
		r.SetPathValue("operation", operation)
		s.handleGeminiVideoOperation(w, r)
		return
	}
	models, err := s.service.Models(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	if model, ok := LookupPublicModel(s.searchModels(models), modelID); ok {
		writeJSON(w, http.StatusOK, officialOrder("gemini", geminiModelObject(model)))
		return
	}
	writeGeminiError(w, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("model %q is unavailable", modelID))
}

// geminiServedMethods 是本服务以 Gemini API 形式提供的模型方法
var geminiServedMethods = []string{"generateContent", "countTokens", "createCachedContent", "embedContent", "batchEmbedContents", "predict", "predictLongRunning", "createDecision", "bidiGenerateContent"}

func geminiModelObject(model aistudio.Model) map[string]any {
	methods := make([]string, 0, len(model.Methods))
	for _, method := range model.Methods {
		if slices.Contains(geminiServedMethods, method) {
			methods = append(methods, method)
		}
	}
	item := map[string]any{
		"name":                       "models/" + model.ID,
		"baseModelId":                model.ID,
		"displayName":                model.Name,
		"description":                model.Description,
		"supportedGenerationMethods": methods,
		"inputTokenLimit":            model.InputTokenLimit,
		"outputTokenLimit":           model.OutputTokenLimit,
	}
	if model.Version != "" {
		item["version"] = model.Version
	}
	if model.Stage != "" {
		item["modelStage"] = model.Stage
	}
	if model.Temperature != nil {
		item["temperature"] = *model.Temperature
	}
	if model.MaxTemperature != nil {
		item["maxTemperature"] = *model.MaxTemperature
	}
	if model.TopP != nil {
		item["topP"] = *model.TopP
	}
	if model.TopK != nil {
		item["topK"] = *model.TopK
	}
	if model.Capabilities["thinking"] {
		item["thinking"] = true
	}
	if len(model.ThinkingLevels) > 0 {
		item["thinkingLevels"] = model.ThinkingLevels
		item["defaultThinkingLevel"] = model.DefaultThinkingLevel
	}
	if len(model.Capabilities) > 0 {
		item["capabilities"] = model.Capabilities
	}
	if len(model.CapabilityOptions) > 0 {
		item["capabilityOptions"] = model.CapabilityOptions
	}
	if len(model.AccessModes) > 0 {
		item["accessModes"] = model.AccessModes
	}
	if len(model.Channels) > 0 {
		item["channels"] = model.Channels
	}
	if model.Paid {
		item["paid"] = true
	}
	return item
}

func (s *server) handleGeminiAction(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	separator := strings.LastIndex(action, ":")
	if separator < 1 {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "expected models/{model}:{method}")
		return
	}
	model := strings.TrimPrefix(action[:separator], "models/")
	method := action[separator+1:]
	switch method {
	case "predictLongRunning":
		s.handleGeminiVideoCreate(w, r, model)
		return
	case "predict":
		s.handleGeminiPredict(w, r, model)
		return
	case "embedContent", "batchEmbedContents":
		s.handleGeminiEmbed(w, r, model, method == "batchEmbedContents")
		return
	}
	var request geminiRequest
	if err := decodeGeminiJSON(r, &request); err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	if method == "countTokens" && request.GenerateContentRequest != nil {
		request = *request.GenerateContentRequest
	}
	imageFormat, err := request.GenerationConfig.imageFormat()
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	generateRequest, err := request.toGenerateRequestWithImage(newID("resp"), model, imageFormat)
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	request.Contents, request.SystemInstruction = nil, nil
	cache, ok := s.applyGeminiCache(w, request.CachedContent, &generateRequest)
	if !ok {
		return
	}
	if err := resolveGeminiFileNames(r.Context(), s.service, generateRequest.Contents); err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	switch method {
	case "countTokens", "generateContent", "streamGenerateContent":
	default:
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "unknown method: "+method)
		return
	}
	if err := inlineRemoteMedia(r.Context(), generateRequest.Contents); err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		}
		return
	}
	if method == "countTokens" {
		s.handleGeminiCountTokens(w, r, generateRequest, cache)
		return
	}
	audio, err := request.GenerationConfig.audioFormat()
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	s.handleGeminiGenerate(w, r, generateRequest, method == "streamGenerateContent", request.GenerationConfig.candidates(), geminiOutputOptions{
		cache: cache, audio: audio, image: imageFormat, delivery: request.GenerationConfig.delivery(),
	})
}

// decodeGeminiJSON 读取请求体并按 proto3 JSON 规则规范化字段名后解码到 target
// target 为 *geminiRequest 且请求体不小于 128 KiB 时，先经 jsonscan 摘出大 Base64 载荷再反序列化
func decodeGeminiJSON(r *http.Request, target any) error {
	body, err := readRequestBody(r, 8<<20)
	if err != nil {
		return err
	}
	if req, ok := target.(*geminiRequest); ok && len(body) >= 128<<10 {
		if stripped, blobs, extracted := jsonscan.ExtractLargeBase64Field(body, "data", lazyBlobThreshold+1, largeBase64MarkerPrefix); extracted {
			if normalized, normErr := geminiCamelKeys(stripped); normErr == nil {
				var local geminiRequest
				if jsonscan.Unmarshal(normalized, &local) == nil {
					if restoreGeminiBlobs(&local, blobs) {
						*req = local
						return nil
					}
				}
			}
		}
	}
	if geminiKeysCamel(body) && jsonscan.Unmarshal(body, target) == nil {
		return nil
	}
	body, err = geminiCamelKeys(body)
	if err == nil {
		err = json.Unmarshal(body, target)
	}
	return err
}

const largeBase64MarkerPrefix = `"__aisb64_`

// restoreGeminiBlobs 将占位符还原到 InlineData.Data 并标记 preValidated（含 FunctionResponse.Parts）
// 存在未匹配占位符时返回 false，由调用方回退到常规 JSON 解码
func restoreGeminiBlobs(req *geminiRequest, blobs [][]byte) bool {
	if req == nil {
		return true
	}
	used := 0
	var restoreParts func(parts []geminiPart) bool
	restoreParts = func(parts []geminiPart) bool {
		for pi := range parts {
			if inline := parts[pi].InlineData; inline != nil && bytes.HasPrefix(inline.Data, []byte(largeBase64MarkerPrefix)) && bytes.HasSuffix(inline.Data, []byte(`__"`)) {
				idxBytes := inline.Data[len(largeBase64MarkerPrefix) : len(inline.Data)-3]
				idx, err := strconv.Atoi(string(idxBytes))
				if err != nil || idx < 0 || idx >= len(blobs) {
					return false
				}
				inline.Data = blobs[idx]
				inline.preValidated = true
				used++
			}
			if resp := parts[pi].FunctionResponse; resp != nil && len(resp.Parts) > 0 {
				if !restoreParts(resp.Parts) {
					return false
				}
			}
		}
		return true
	}
	var restoreRequest func(r *geminiRequest) bool
	restoreRequest = func(r *geminiRequest) bool {
		if r == nil {
			return true
		}
		for ci := range r.Contents {
			if !restoreParts(r.Contents[ci].Parts) {
				return false
			}
		}
		if r.SystemInstruction != nil && !restoreParts(r.SystemInstruction.Parts) {
			return false
		}
		if r.GenerateContentRequest != nil && !restoreRequest(r.GenerateContentRequest) {
			return false
		}
		return true
	}
	return restoreRequest(req) && used == len(blobs)
}

// geminiFilesAPIURI 返回 URI 是否指向 Gemini Files API 的文件资源
func geminiFilesAPIURI(raw string) bool {
	parsed, err := url.Parse(raw)
	return err == nil && strings.EqualFold(parsed.Hostname(), "generativelanguage.googleapis.com") && strings.Contains(parsed.Path, "/files/")
}

// geminiOpaqueFields 为取值是自由 JSON 的字段，其中的键名属于用户数据
var geminiOpaqueFields = map[string]bool{
	"args": true, "response": true, "parameters": true, "parametersJsonSchema": true,
	"responseSchema": true, "responseJsonSchema": true, "partMetadata": true, "schema": true, "labels": true, "headers": true,
}

// geminiCamelKeys 按 proto3 JSON 规则把各层消息字段名转为 lowerCamelCase，同层两种写法并存时保留驼峰字段，自由 JSON 字段的取值原样保留
func geminiCamelKeys(raw []byte) ([]byte, error) {
	value := bytes.TrimSpace(raw)
	if len(value) == 0 || value[0] != '{' && value[0] != '[' {
		return raw, nil
	}
	if geminiKeysCamel(value) && json.Valid(value) {
		return raw, nil
	}
	decoder := jsontext.NewDecoder(bytes.NewBuffer(value), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	output, err := writeGeminiCamelKeys(make([]byte, 0, len(value)), decoder, false)
	if _, end := decoder.ReadToken(); err != nil || end != io.EOF {
		return nil, cmp.Or(geminiSyntaxError(value), err)
	}
	return output, nil
}

// geminiSyntaxError 按根值的成员名与各成员值逐个读取 value，返回其中的语法错误或根值之后的多余内容，都没有时返回 nil
func geminiSyntaxError(value []byte) error {
	decoder := jsontext.NewDecoder(bytes.NewBuffer(value), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	open, err := decoder.ReadToken()
	closing := jsontext.Kind(']')
	if open.Kind() == '{' {
		closing = '}'
	}
	for err == nil && decoder.PeekKind() != closing {
		if open.Kind() == '{' {
			_, err = decoder.ReadToken()
		}
		if err == nil {
			_, err = decoder.ReadValue()
		}
	}
	if err == nil {
		_, err = decoder.ReadToken()
	}
	if err == nil {
		if _, end := decoder.ReadToken(); end != io.EOF {
			err = cmp.Or(end, errors.New("unexpected data after top-level value"))
		}
	}
	return err
}

// writeGeminiCamelKeys 从 decoder 读取下一个 JSON 值并追加到 output，opaque 为真或非容器值按原字节写出
// 对象与数组内各层消息键名转为 lowerCamelCase，同层同时存在驼峰与下划线写法时丢弃改名后的字段
func writeGeminiCamelKeys(output []byte, decoder *jsontext.Decoder, opaque bool) ([]byte, error) {
	kind := decoder.PeekKind()
	if opaque || kind != '{' && kind != '[' {
		value, err := decoder.ReadValue()
		return append(output, value...), err
	}
	if _, err := decoder.ReadToken(); err != nil {
		return output, err
	}
	if kind == '[' {
		output = append(output, '[')
		for index := 0; decoder.PeekKind() != ']'; index++ {
			if index > 0 {
				output = append(output, ',')
			}
			var err error
			if output, err = writeGeminiCamelKeys(output, decoder, false); err != nil {
				return output, err
			}
		}
		_, err := decoder.ReadToken()
		return append(output, ']'), err
	}
	// member 是已写出的字段：name 为转换后的字段名，renamed 表示原名不同，start 与 end 为它在 output 中连同前导逗号的位置
	type member struct {
		name       string
		renamed    bool
		start, end int
	}
	var buffer [8]member
	members := buffer[:0]
	open := len(output)
	output = append(output, '{')
	for decoder.PeekKind() != '}' {
		token, err := decoder.ReadToken()
		if err != nil {
			return output, err
		}
		key := token.String()
		name := geminiJSONName(key)
		start := len(output)
		if len(members) > 0 {
			output = append(output, ',')
		}
		if output, err = jsontext.AppendQuote(output, name); err != nil {
			return output, err
		}
		if output, err = writeGeminiCamelKeys(append(output, ':'), decoder, geminiOpaqueFields[name]); err != nil {
			return output, err
		}
		members = append(members, member{name: name, renamed: name != key, start: start, end: len(output)})
	}
	if _, err := decoder.ReadToken(); err != nil {
		return output, err
	}
	for index := len(members) - 1; index >= 0; index-- {
		if field := members[index]; field.renamed && slices.ContainsFunc(members, func(other member) bool { return !other.renamed && other.name == field.name }) {
			output = slices.Delete(output, field.start, field.end)
		}
	}
	if len(output) > open+1 && output[open+1] == ',' {
		output = slices.Delete(output, open+1, open+2)
	}
	return append(output, '}'), nil
}

// geminiKeysCamel 判断各层消息字段名是否都已是 lowerCamelCase，不看自由 JSON 字段的取值
// 名字带转义时按不是处理；raw 不是合法 JSON 时结果没有意义
func geminiKeysCamel(raw []byte) bool {
	// opaque 是自由 JSON 取值内尚未闭合的括号数，pending 表示接下来是自由 JSON 字段的取值
	opaque, pending := 0, false
	for pos := 0; pos < len(raw); pos++ {
		switch raw[pos] {
		case '{', '[':
			if pending || opaque > 0 {
				opaque, pending = opaque+1, false
			}
		case '}', ']':
			opaque, pending = max(opaque-1, 0), false
		case ',':
			pending = false
		case '"':
			end, ok := jsonscan.StringEnd(raw, pos+1)
			if !ok {
				return false
			}
			name := raw[pos+1 : end]
			pos = end
			if pending || opaque > 0 {
				continue
			}
			for end++; end < len(raw) && raw[end] <= ' '; end++ {
			}
			if end == len(raw) || raw[end] != ':' {
				continue
			}
			if bytes.ContainsAny(name, `_\`) {
				return false
			}
			pending = geminiOpaqueFields[string(name)]
		}
	}
	return true
}

// geminiJSONName 返回 proto 字段名对应的 JSON 名
func geminiJSONName(name string) string {
	if !strings.Contains(name, "_") {
		return name
	}
	var builder strings.Builder
	upper := false
	for _, char := range name {
		if char == '_' {
			upper = true
			continue
		}
		if upper {
			char, upper = unicode.ToUpper(char), false
		}
		builder.WriteRune(char)
	}
	return builder.String()
}

// geminiSystemParts 把系统指令中的 part 分为指令文本与移到首个 user 轮开头的媒体，函数调用与结果转录为文本
func geminiSystemParts(parts []aistudio.Part) ([]string, []aistudio.Part, error) {
	var texts []string
	var media []aistudio.Part
	for _, part := range parts {
		switch {
		case part.FunctionCall != nil || part.FunctionResult != nil:
			transcript, err := aistudio.ToolPartTranscript(part)
			if err != nil {
				return nil, nil, err
			}
			texts = append(texts, transcript)
		case part.Text != "":
			texts = append(texts, part.Text)
		case part.InlineData != nil || part.File != nil || part.ExternalMedia != nil:
			media = append(media, part)
		}
	}
	return texts, media, nil
}

func (request geminiRequest) toGenerateRequest(id string, model string) (aistudio.GenerateRequest, error) {
	imageOutput, err := request.GenerationConfig.imageFormat()
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	return request.toGenerateRequestWithImage(id, model, imageOutput)
}

func (request geminiRequest) toGenerateRequestWithImage(id string, model string, imageOutput *outputImageFormat) (aistudio.GenerateRequest, error) {
	if err := request.GenerationConfig.validate(); err != nil {
		return aistudio.GenerateRequest{}, err
	}
	var system []string
	var systemMedia []aistudio.Part
	if request.SystemInstruction != nil {
		parts, _, err := mapGeminiParts(request.SystemInstruction.Parts)
		if err != nil {
			return aistudio.GenerateRequest{}, fmt.Errorf("systemInstruction: %w", err)
		}
		texts, media, err := geminiSystemParts(parts)
		if err != nil {
			return aistudio.GenerateRequest{}, fmt.Errorf("systemInstruction: %w", err)
		}
		system, systemMedia = texts, media
	}
	contents := make([]aistudio.Content, 0, len(request.Contents))
	var reminders []aistudio.Part
	for _, content := range request.Contents {
		parts, hasResult, err := mapGeminiParts(content.Parts)
		if err != nil {
			return aistudio.GenerateRequest{}, err
		}
		if len(parts) == 0 {
			continue
		}
		if content.Role == "system" || content.Role == "developer" {
			texts, media, err := geminiSystemParts(parts)
			if err != nil {
				return aistudio.GenerateRequest{}, fmt.Errorf("%s content: %w", content.Role, err)
			}
			systemMedia = append(systemMedia, media...)
			if len(contents) == 0 {
				if len(texts) > 0 {
					joined := strings.Join(texts, "\n")
					if len(system) > 0 {
						joined = "\n" + joined
					}
					system = append(system, joined)
				}
			} else if len(texts) > 0 {
				reminders = addSystemReminder(contents, reminders, strings.Join(texts, "\n"))
			}
			continue
		}
		role, err := geminiRole(content.Role)
		if err != nil {
			return aistudio.GenerateRequest{}, err
		}
		if hasResult {
			role = aistudio.RoleTool
		}
		contents, reminders = appendWithReminders(contents, aistudio.Content{Role: role, Parts: parts}, reminders)
	}
	if len(reminders) > 0 {
		contents = append(contents, aistudio.Content{Role: aistudio.RoleUser, Parts: reminders})
	}
	contents = prependSystemMedia(contents, systemMedia)
	tools, err := mapGeminiTools(request.Tools, request.ToolConfig)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	config := aistudio.GenerationConfig{
		Temperature:          request.GenerationConfig.Temperature,
		TopP:                 request.GenerationConfig.TopP,
		TopK:                 request.GenerationConfig.TopK,
		MaxOutputTokens:      request.GenerationConfig.MaxOutputTokens,
		StopSequences:        normalizeStopSequences(request.GenerationConfig.StopSequences),
		ResponseMIMEType:     request.GenerationConfig.ResponseMIMEType,
		ResponseSchema:       request.GenerationConfig.ResponseSchema,
		ResponseJSONSchema:   request.GenerationConfig.ResponseJSONSchema,
		Seed:                 request.GenerationConfig.Seed,
		MediaResolution:      request.GenerationConfig.MediaResolution,
		EnhancedCivicAnswers: request.GenerationConfig.EnhancedCivic,
	}
	config.ResponseModalities, err = mapGeminiResponseModalities(request.GenerationConfig.ResponseModalities)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	if image := request.GenerationConfig.ImageConfig; image != nil {
		task, err := normalizeImageTask(image.Task)
		if err != nil {
			return aistudio.GenerateRequest{}, fmt.Errorf("generationConfig.imageConfig: %w", err)
		}
		config.ImageConfig = &aistudio.ImageConfig{AspectRatio: image.AspectRatio, ImageSize: image.ImageSize, Task: task}
		if config.ImageConfig.Background, err = imageBackground(image.Background); err != nil {
			return aistudio.GenerateRequest{}, fmt.Errorf("generationConfig.imageConfig: %w", err)
		}
	}
	if imageOutput != nil && (imageOutput.MIME == "image/png" || imageOutput.MIME == "image/jpeg") {
		if config.ImageConfig == nil {
			config.ImageConfig = &aistudio.ImageConfig{}
		}
		config.ImageConfig.OutputMIME = imageOutput.MIME
	}
	config.SpeechConfig, err = mapGeminiSpeechConfig(request.GenerationConfig.SpeechConfig)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	config.TranscriptionConfig = mapGeminiTranscriptionConfig(request.GenerationConfig.TranscriptionConfig)
	for _, format := range request.GenerationConfig.ResponseFormat {
		if text := format.Text; text != nil {
			if text.MIMEType != "" {
				config.ResponseMIMEType = geminiResponseFormatValue(text.MIMEType)
			}
			if len(text.Schema) > 0 {
				config.ResponseJSONSchema = text.Schema
			}
		}
		if image := format.Image; image != nil {
			if config.ImageConfig == nil {
				config.ImageConfig = &aistudio.ImageConfig{}
			}
			if value := geminiResponseFormatValue(image.AspectRatio); value != "" {
				config.ImageConfig.AspectRatio = value
			}
			if value := geminiResponseFormatValue(image.ImageSize); value != "" {
				config.ImageConfig.ImageSize = value
			}
			background, err := imageBackground(image.Background)
			if err != nil {
				return aistudio.GenerateRequest{}, fmt.Errorf("generationConfig.responseFormat.image: %w", err)
			}
			if background != "" {
				config.ImageConfig.Background = background
			}
		}
		if video := format.Video; video != nil {
			seconds, err := videoDuration(video.Duration, "generationConfig.responseFormat.video")
			if err != nil {
				return aistudio.GenerateRequest{}, err
			}
			config.VideoConfig = &aistudio.VideoConfig{AspectRatio: geminiResponseFormatValue(video.AspectRatio), DurationSeconds: seconds, Resolution: video.Resolution}
		}
	}
	for _, name := range request.GenerationConfig.ResponseModalities {
		if strings.EqualFold(strings.TrimSpace(name), "VIDEO") && config.VideoConfig == nil {
			config.VideoConfig = &aistudio.VideoConfig{}
		}
	}
	if video := request.GenerationConfig.VideoConfig; video != nil && video.Task != "" {
		if config.VideoConfig == nil {
			config.VideoConfig = &aistudio.VideoConfig{}
		}
		config.VideoConfig.Task = video.Task
	}
	config.HideThinking = true
	if request.GenerationConfig.ThinkingConfig != nil {
		// thinkingBudget -1 为动态思考，使用模型默认思考设置
		if budget := request.GenerationConfig.ThinkingConfig.ThinkingBudget; budget == nil || *budget != -1 {
			config.ThinkingBudget = budget
		}
		config.ReasoningEffort = request.GenerationConfig.ThinkingConfig.ThinkingLevel
		config.HideThinking = !request.GenerationConfig.ThinkingConfig.IncludeThoughts
	}
	safety := make([]aistudio.SafetySetting, 0, len(request.SafetySettings))
	for _, setting := range request.SafetySettings {
		safety = append(safety, aistudio.SafetySetting{Category: setting.Category, Threshold: setting.Threshold})
	}
	return aistudio.GenerateRequest{
		ID: id, Model: model, System: system, Contents: contents, Config: config, Tools: tools,
		SafetySettings: safety, ServiceTier: request.ServiceTier, Store: request.Store, Labels: request.Labels,
		KeepAbnormalFinish: true,
	}, nil
}

// geminiAudioMIMETypes 为 responseFormat.audio.mimeType 枚举名对应的输出 MIME
var geminiAudioMIMETypes = map[string]string{
	"AUDIO_MP3": "audio/mp3", "AUDIO_OGG_OPUS": "audio/ogg_opus", "AUDIO_L16": "audio/l16",
	"AUDIO_WAV": "audio/wav", "AUDIO_ALAW": "audio/alaw", "AUDIO_MULAW": "audio/mulaw",
}

// audioFormat 返回 responseFormat.audio 指定的音频输出格式，未指定 MIME 时为 WAV，没有音频格式时为 nil
func (config geminiGenerationConfig) audioFormat() (*outputAudioFormat, error) {
	for _, format := range config.ResponseFormat {
		if audio := format.Audio; audio != nil {
			mimeType := "audio/wav"
			if name := strings.ToUpper(strings.TrimSpace(audio.MIMEType)); name != "" && name != "MIME_TYPE_UNSPECIFIED" {
				var ok bool
				if mimeType, ok = geminiAudioMIMETypes[name]; !ok {
					return nil, fmt.Errorf("generationConfig.responseFormat.audio.mimeType %q is not supported", audio.MIMEType)
				}
			}
			if err := validateAudioFormat(audio.SampleRate, audio.BitRate); err != nil {
				return nil, fmt.Errorf("generationConfig.responseFormat.audio %w", err)
			}
			return &outputAudioFormat{MIME: mimeType, SampleRate: audio.SampleRate, BitRate: audio.BitRate}, nil
		}
	}
	return nil, nil
}

// geminiDelivery 记录 responseFormat 中以文件 URI 交付的输出媒体
type geminiDelivery struct {
	image, audio bool
}

func (config geminiGenerationConfig) delivery() geminiDelivery {
	var delivery geminiDelivery
	for _, format := range config.ResponseFormat {
		delivery.image = delivery.image || format.Image != nil && strings.EqualFold(format.Image.Delivery, "URI")
		delivery.audio = delivery.audio || format.Audio != nil && strings.EqualFold(format.Audio.Delivery, "URI")
	}
	return delivery
}

func (delivery geminiDelivery) uri(mime string) bool {
	return delivery.image && strings.HasPrefix(mime, "image/") || delivery.audio && strings.HasPrefix(mime, "audio/")
}

// parseGeminiImageOutputMIME 解析图片输出 MIME 枚举或标准类型名
func parseGeminiImageOutputMIME(raw string, field string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "mime_type_unspecified":
		return "", nil
	case "image_png", "image/png":
		return "image/png", nil
	case "image_jpeg", "image/jpeg":
		return "image/jpeg", nil
	case "image_webp", "image/webp":
		return "image/webp", nil
	}
	return "", fmt.Errorf("%s %q is not supported", field, raw)
}

// imageFormat 合并 imageConfig、imageOutputOptions 与 responseFormat.image 的图片格式与压缩率，后者覆盖前者
func (config geminiGenerationConfig) imageFormat() (*outputImageFormat, error) {
	var out outputImageFormat
	applyOption := func(mimeRaw string, quality *int, mimeField, qualityField string) error {
		if mimeRaw != "" {
			mimeType, err := parseGeminiImageOutputMIME(mimeRaw, mimeField)
			if err != nil {
				return err
			}
			out.MIME = mimeType
		}
		if quality != nil {
			if *quality < 0 || *quality > 100 {
				return fmt.Errorf("%s must be between 0 and 100", qualityField)
			}
			value := *quality
			out.Compression = &value
		}
		return nil
	}
	if image := config.ImageConfig; image != nil {
		if err := applyOption(image.OutputMIMEType, image.OutputCompressionQuality,
			"generationConfig.imageConfig.outputMimeType", "generationConfig.imageConfig.outputCompressionQuality"); err != nil {
			return nil, err
		}
		if opts := image.ImageOutputOptions; opts != nil {
			if err := applyOption(opts.MIMEType, opts.CompressionQuality,
				"generationConfig.imageConfig.imageOutputOptions.mimeType", "generationConfig.imageConfig.imageOutputOptions.compressionQuality"); err != nil {
				return nil, err
			}
		}
	}
	for _, format := range config.ResponseFormat {
		if format.Image == nil || format.Image.MIMEType == "" {
			continue
		}
		mimeType, err := parseGeminiImageOutputMIME(format.Image.MIMEType, "generationConfig.responseFormat.image.mimeType")
		if err != nil {
			return nil, err
		}
		if mimeType != "" {
			out.MIME = mimeType
		}
	}
	if out.MIME == "" && out.Compression == nil {
		return nil, nil
	}
	return &out, nil
}

// geminiOutputOptions 是生成响应的输出选项：引用的显式缓存、音频与图片输出格式，以及以文件 URI 交付的媒体
type geminiOutputOptions struct {
	cache    *geminiCache
	audio    *outputAudioFormat
	image    *outputImageFormat
	delivery geminiDelivery
}

// deliverMedia 把以文件 URI 交付的输出媒体上传为文件，事件改为指向该文件的 fileData
func (s *server) deliverMedia(ctx context.Context, delivery geminiDelivery, event aistudio.Event) (aistudio.Event, error) {
	media := event.InlineData
	if event.Kind != aistudio.EventMedia || media == nil || !delivery.uri(media.MIME) {
		return event, nil
	}
	service, ok := s.service.(aistudio.FileService)
	if !ok {
		return event, errors.New("file upload is unavailable")
	}
	share := false
	metadata, err := uploadGeminiFile(ctx, service, "", event.ResponseID, media.MIME, bytes.NewReader(media.Bytes()), &share)
	if err != nil {
		return event, err
	}
	event.InlineData = nil
	event.ExternalMedia = &aistudio.ExternalMedia{MIME: metadata.MIME, URL: geminiFilesURIPrefix + geminiPublicFileID(metadata)}
	return event, nil
}

const geminiMaxCandidates = 8

func (config geminiGenerationConfig) validate() error {
	if config.CandidateCount != nil && (*config.CandidateCount < 0 || *config.CandidateCount > geminiMaxCandidates) {
		return fmt.Errorf("generationConfig.candidateCount must be between 1 and %d", geminiMaxCandidates)
	}
	return nil
}

// candidates 返回请求的候选数，省略或为 0 时为 1
func (config geminiGenerationConfig) candidates() int {
	if config.CandidateCount == nil || *config.CandidateCount == 0 {
		return 1
	}
	return int(*config.CandidateCount)
}

func mapGeminiTranscriptionConfig(input *geminiTranscriptionConfig) *aistudio.TranscriptionConfig {
	if input == nil {
		return nil
	}
	config := &aistudio.TranscriptionConfig{
		WordTimestamps: input.WordTimestamp, SpeakerLabels: input.Diarization, LanguageCodes: input.LanguageCodes,
		CustomVocabulary: input.CustomVocabulary, AdaptationPhrases: input.AdaptationPhrases,
		LanguageAuto: input.LanguageAuto != nil, SmartTranscription: strings.EqualFold(input.Mode, "SMART"),
		SourceText: input.SourceText,
	}
	if input.LanguageHints != nil {
		config.LanguageHints = input.LanguageHints.LanguageCodes
	}
	return config
}

func mapGeminiResponseModalities(input []string) ([]aistudio.ResponseModality, error) {
	if input == nil {
		return nil, nil
	}
	modalities := make([]aistudio.ResponseModality, 0, len(input))
	for _, raw := range input {
		modality := aistudio.ResponseModality(strings.ToUpper(strings.TrimSpace(raw)))
		switch modality {
		case aistudio.ResponseModalityText, aistudio.ResponseModalityImage, aistudio.ResponseModalityAudio:
			modalities = append(modalities, modality)
		case "MODALITY_UNSPECIFIED", "VIDEO":
		default:
			return nil, fmt.Errorf("unsupported response modality %q", raw)
		}
	}
	if len(modalities) == 0 && len(input) > 0 {
		return nil, nil
	}
	return modalities, nil
}

func mapGeminiSpeechConfig(input *geminiSpeechConfig) (*aistudio.SpeechConfig, error) {
	if input == nil {
		return nil, nil
	}
	if input.VoiceConfig != nil && input.MultiSpeakerVoiceConfig != nil {
		return nil, fmt.Errorf("speechConfig cannot contain both voiceConfig and multiSpeakerVoiceConfig")
	}
	config := &aistudio.SpeechConfig{LanguageCode: strings.TrimSpace(input.LanguageCode)}
	if input.VoiceConfig != nil {
		config.VoiceName, config.Voice = input.VoiceConfig.voices()
	}
	if input.MultiSpeakerVoiceConfig != nil {
		config.Mode = input.MultiSpeakerVoiceConfig.Mode
		for index, speaker := range input.MultiSpeakerVoiceConfig.SpeakerVoiceConfigs {
			name, voice := speaker.VoiceConfig.voices()
			if strings.TrimSpace(speaker.Speaker) == "" || name == "" && voice == "" {
				return nil, fmt.Errorf("speechConfig.multiSpeakerVoiceConfig.speakerVoiceConfigs[%d] requires speaker and voiceName or voice", index)
			}
			config.Speakers = append(config.Speakers, aistudio.SpeakerVoiceConfig{Speaker: speaker.Speaker, VoiceName: name, Voice: voice})
		}
	}
	return config, nil
}

func geminiRole(role string) (aistudio.Role, error) {
	switch role {
	case "", "user":
		return aistudio.RoleUser, nil
	case "model", "assistant":
		return aistudio.RoleAssistant, nil
	case "function", "tool":
		return aistudio.RoleTool, nil
	default:
		return "", fmt.Errorf("unsupported content role %q", role)
	}
}

func mapGeminiParts(input []geminiPart) ([]aistudio.Part, bool, error) {
	parts := make([]aistudio.Part, 0, len(input))
	hasResult := false
	for index, part := range input {
		variants := 0
		if part.Text != nil {
			variants++
		}
		inline := part.InlineData
		if inline != nil {
			variants++
		}
		file := part.FileData
		if file != nil {
			variants++
		}
		if part.FunctionCall != nil {
			variants++
		}
		if part.FunctionResponse != nil {
			variants++
		}
		if part.ExecutableCode != nil {
			variants++
		}
		if part.CodeExecutionResult != nil {
			variants++
		}
		if part.ToolCall != nil {
			variants++
		}
		if part.ToolResponse != nil {
			variants++
		}
		media := part.media()
		roleNote := ""
		if part.ImageMetadata != nil {
			var err error
			if roleNote, err = imageRoleInstruction(part.ImageMetadata.ReferenceType); err != nil {
				return nil, false, fmt.Errorf("parts[%d].imageMetadata: %w", index, err)
			}
		}
		if variants == 0 {
			if part.ThoughtSignature != "" {
				parts = append(parts, aistudio.Part{ThoughtSignature: part.ThoughtSignature})
			}
			continue
		}
		if variants > 1 {
			return nil, false, fmt.Errorf("parts[%d] must contain exactly one data field", index)
		}
		switch {
		case inline != nil:
			mime := inline.MIMEType
			if mime == "" || (!inline.preValidated && !inline.Data.hasString()) {
				return nil, false, fmt.Errorf("inlineData requires mimeType and data")
			}
			var raw []byte
			if inline.preValidated {
				raw = inline.Data
			} else {
				var err error
				raw, err = inline.Data.stringBytes()
				if err != nil {
					return nil, false, fmt.Errorf("inlineData.data: %w", err)
				}
			}
			if len(raw) == 0 {
				return nil, false, fmt.Errorf("inlineData requires mimeType and data")
			}
			var blob *aistudio.Blob
			var err error
			if inline.preValidated {
				blob, err = decodePreValidatedBlob(mime, inline.DisplayName, raw)
			} else {
				blob, err = decodeInlineBlob(mime, inline.DisplayName, raw)
			}
			if err != nil {
				return nil, false, fmt.Errorf("inlineData.data: %w", err)
			}
			inline.Data = nil
			media.InlineData, media.DisplayName = blob, inline.DisplayName
			parts = append(parts, media)
			if roleNote != "" {
				parts = append(parts, aistudio.Part{Text: roleNote})
			}
		case file != nil:
			uri := file.FileURI
			if uri == "" {
				return nil, false, fmt.Errorf("fileData requires fileUri")
			}
			if driveID, ok := geminiUploadedFileID(uri); ok {
				uri = driveID
			}
			if external, ok := aistudio.ExternalMediaForURL(uri); ok {
				media.ExternalMedia, media.DisplayName = external, file.DisplayName
			} else {
				media.File = &aistudio.FileRef{ID: uri, Name: file.DisplayName, MIME: file.MIMEType}
			}
			parts = append(parts, media)
			if roleNote != "" {
				parts = append(parts, aistudio.Part{Text: roleNote})
			}
		case part.FunctionCall != nil:
			if part.FunctionCall.Name == "" {
				return nil, false, fmt.Errorf("functionCall requires name")
			}
			arguments, err := geminiJSONObject(part.FunctionCall.Args, "functionCall.args")
			if err != nil {
				return nil, false, err
			}
			parts = append(parts, aistudio.Part{
				FunctionCall: &aistudio.FunctionCall{
					ID: part.FunctionCall.ID, Name: part.FunctionCall.Name, Arguments: arguments, ThoughtSignature: part.ThoughtSignature,
				},
				ThoughtSignature: part.ThoughtSignature,
			})
		case part.FunctionResponse != nil:
			response, err := geminiJSONObject(part.FunctionResponse.Response, "functionResponse.response")
			if err != nil {
				return nil, false, err
			}
			media, _, err := mapGeminiParts(part.FunctionResponse.Parts)
			if err != nil {
				return nil, false, fmt.Errorf("functionResponse.parts: %w", err)
			}
			parts = append(parts, aistudio.Part{
				FunctionResult: &aistudio.FunctionResult{
					ID: part.FunctionResponse.ID, Name: part.FunctionResponse.Name, Content: response,
				},
				ThoughtSignature: part.ThoughtSignature,
			})
			parts = append(parts, media...)
			hasResult = true
		case part.ToolCall != nil:
			parts = append(parts, aistudio.Part{ToolCall: part.ToolCall.step(part.ToolCall.Args), ThoughtSignature: part.ThoughtSignature})
		case part.ToolResponse != nil:
			parts = append(parts, aistudio.Part{ToolResponse: part.ToolResponse.step(part.ToolResponse.Response), ThoughtSignature: part.ThoughtSignature})
		case part.ExecutableCode != nil:
			parts = append(parts, aistudio.Part{ExecutableCode: part.ExecutableCode, ThoughtSignature: part.ThoughtSignature})
		case part.CodeExecutionResult != nil:
			parts = append(parts, aistudio.Part{CodeExecutionResult: part.CodeExecutionResult, ThoughtSignature: part.ThoughtSignature})
		default:
			if part.Thought || *part.Text == "" {
				if part.ThoughtSignature != "" {
					parts = append(parts, aistudio.Part{ThoughtSignature: part.ThoughtSignature})
				}
				continue
			}
			parts = append(parts, aistudio.Part{Text: *part.Text, ThoughtSignature: part.ThoughtSignature, SpeechMetadata: part.speechMetadata()})
		}
	}
	return parts, hasResult, nil
}

func geminiJSONObject(raw json.RawMessage, field string) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if value := bytes.TrimSpace(raw); len(value) == 0 || value[0] != '{' {
		return nil, fmt.Errorf("%s must be an object", field)
	}
	return raw, nil
}

func mapGeminiGoogleSearch(raw json.RawMessage) (*aistudio.GoogleSearchOptions, error) {
	if !rawJSONConfigured(raw) {
		return nil, nil
	}
	var config struct {
		SearchTypes *struct {
			WebSearch   json.RawMessage `json:"webSearch"`
			ImageSearch json.RawMessage `json:"imageSearch"`
		} `json:"searchTypes"`
		TimeRangeFilter *struct {
			StartTime string `json:"startTime"`
			EndTime   string `json:"endTime"`
		} `json:"timeRangeFilter"`
	}
	if err := json.Unmarshal(raw, &config); err != nil {
		return nil, fmt.Errorf("googleSearch must be an object")
	}
	options := &aistudio.GoogleSearchOptions{}
	if config.SearchTypes == nil {
		options.WebSearch = true
	} else {
		options.WebSearch = rawJSONConfigured(config.SearchTypes.WebSearch)
		options.ImageSearch = rawJSONConfigured(config.SearchTypes.ImageSearch)
		if !options.WebSearch && !options.ImageSearch {
			options.WebSearch = true
		}
	}
	if config.TimeRangeFilter != nil {
		timeRange := &aistudio.GoogleSearchTimeRange{}
		if config.TimeRangeFilter.StartTime != "" {
			value, err := time.Parse(time.RFC3339Nano, config.TimeRangeFilter.StartTime)
			if err != nil {
				return nil, fmt.Errorf("googleSearch.timeRangeFilter.startTime: %w", err)
			}
			timeRange.StartTime = value
		}
		if config.TimeRangeFilter.EndTime != "" {
			value, err := time.Parse(time.RFC3339Nano, config.TimeRangeFilter.EndTime)
			if err != nil {
				return nil, fmt.Errorf("googleSearch.timeRangeFilter.endTime: %w", err)
			}
			timeRange.EndTime = value
		}
		options.TimeRange = timeRange
	}
	return options, nil
}

func mapGeminiTools(groups []geminiToolGroup, config geminiToolConfig) (aistudio.Tools, error) {
	var mapped aistudio.Tools
	for _, group := range groups {
		for _, declaration := range group.FunctionDeclarations {
			if declaration.Name == "" {
				return aistudio.Tools{}, fmt.Errorf("function declaration name is required")
			}
			parameters := declaration.Parameters
			if len(declaration.ParametersJSONSchema) > 0 {
				parameters = declaration.ParametersJSONSchema
			}
			if len(parameters) == 0 {
				parameters = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			response := declaration.Response
			if len(declaration.ResponseJSONSchema) > 0 {
				response = declaration.ResponseJSONSchema
			}
			mapped.Functions = append(mapped.Functions, aistudio.FunctionDeclaration{
				Name: declaration.Name, Description: declaration.Description, Parameters: parameters, Response: response,
			})
		}
		search, err := mapGeminiGoogleSearch(group.GoogleSearch)
		if err != nil {
			return aistudio.Tools{}, err
		}
		if search != nil {
			if search.WebSearch {
				mapped.Google = appendUnique(mapped.Google, "google_search")
			}
			if search.ImageSearch {
				mapped.Google = appendUnique(mapped.Google, "image_search")
			}
			if mapped.GoogleSearch == nil {
				mapped.GoogleSearch = search
			} else {
				mapped.GoogleSearch.WebSearch = mapped.GoogleSearch.WebSearch || search.WebSearch
				mapped.GoogleSearch.ImageSearch = mapped.GoogleSearch.ImageSearch || search.ImageSearch
				if search.TimeRange != nil {
					mapped.GoogleSearch.TimeRange = search.TimeRange
				}
			}
		}
		if rawJSONConfigured(group.GoogleSearchRetrieval) {
			mapped.Google = appendUnique(mapped.Google, "google_search")
		}
		if rawJSONConfigured(group.URLContext) {
			mapped.Google = appendUnique(mapped.Google, "url_context")
		}
		if rawJSONConfigured(group.CodeExecution) {
			mapped.Google = appendUnique(mapped.Google, "code_execution")
		}
		if rawJSONConfigured(group.GoogleMaps) {
			mapped.Google = appendUnique(mapped.Google, "google_maps")
			var maps struct {
				EnableWidget bool `json:"enableWidget"`
			}
			if err := json.Unmarshal(group.GoogleMaps, &maps); err != nil {
				return aistudio.Tools{}, fmt.Errorf("googleMaps: %w", err)
			}
			mapped.MapsWidget = mapped.MapsWidget || maps.EnableWidget
		}
		if rawJSONConfigured(group.ImageSearch) {
			mapped.Google = appendUnique(mapped.Google, "image_search")
		}
		if computer := group.ComputerUse; computer != nil {
			mapped.ComputerUse = &aistudio.ComputerUse{
				Environment: computer.Environment, ExcludedPredefinedFunctions: computer.ExcludedPredefinedFunctions,
				DisabledSafetyPolicies: computer.DisabledSafetyPolicies, EnablePromptInjectionDetection: computer.EnablePromptInjectionDetection,
			}
		}
		for _, server := range group.MCPServers {
			mapped.MCPServers = append(mapped.MCPServers, aistudio.MCPServer{
				Name: server.Name, URL: server.Transport.URL, Headers: server.Transport.Headers, Timeout: server.Transport.Timeout,
				SSEReadTimeout: server.Transport.SSEReadTimeout, TerminateOnClose: server.Transport.TerminateOnClose,
			})
		}
		if rawJSONConfigured(group.FileSearch) {
			mapped.FileSearch = group.FileSearch
		}
	}
	var toolConfig aistudio.ToolConfig
	toolConfig.AllowedFunctionNames = config.FunctionCallingConfig.AllowedFunctionNames
	toolConfig.ServerSideInvocations = config.IncludeServerSideToolInvocations
	if retrieval := config.RetrievalConfig; retrieval != nil {
		toolConfig.Retrieval = &aistudio.RetrievalConfig{LanguageCode: retrieval.LanguageCode}
		if retrieval.LatLng != nil {
			toolConfig.Retrieval.Latitude, toolConfig.Retrieval.Longitude = retrieval.LatLng.Latitude, retrieval.LatLng.Longitude
		}
	}
	switch strings.ToUpper(config.FunctionCallingConfig.Mode) {
	case "", "AUTO", "MODE_UNSPECIFIED":
		toolConfig.Mode = "auto"
	case "ANY":
		toolConfig.Mode = "required"
	case "VALIDATED":
		toolConfig.Mode = "validated"
	case "NONE":
		mapped.Functions, mapped.ComputerUse = nil, nil
		if len(mapped.Google) == 0 && mapped.GoogleSearch == nil && len(mapped.MCPServers) == 0 && len(mapped.FileSearch) == 0 {
			toolConfig.Mode = "none"
		} else {
			toolConfig.Mode = "auto"
		}
	default:
		return aistudio.Tools{}, fmt.Errorf("unsupported functionCallingConfig mode %q", config.FunctionCallingConfig.Mode)
	}
	mapped.ToolConfig = toolConfig
	return mapped, nil
}

// handleGeminiCountTokens 统计请求的输入 token 数，引用显式缓存时另给出缓存部分的 token 数
func (s *server) handleGeminiCountTokens(w http.ResponseWriter, r *http.Request, request aistudio.GenerateRequest, cache *geminiCache) {
	request = s.prepareSearch(request)
	count, err := s.service.CountTokens(r.Context(), aistudio.TokenCountRequest{
		Model: request.Model, System: request.System, Contents: request.Contents, Tools: request.Tools,
		MediaResolution: request.Config.MediaResolution,
	})
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	if cache != nil {
		count = cache.requestTokens(count)
	}
	response := map[string]any{}
	if count.InputTokens != 0 {
		response["totalTokens"] = count.InputTokens
	}
	if count.System != nil {
		response["systemInstructionsTokens"] = count.System
	}
	if len(count.Contents) > 0 {
		response["contentTokens"] = count.Contents
	}
	if len(count.Tools) > 0 {
		response["toolTokens"] = count.Tools
	}
	if len(count.PromptTokensDetails) > 0 {
		response["promptTokensDetails"] = count.PromptTokensDetails
	}
	if cache != nil {
		response["cachedContentTokenCount"] = cache.tokens
		if len(cache.details) > 0 {
			response["cacheTokensDetails"] = cache.details
		}
	}
	writeJSON(w, http.StatusOK, officialOrder("gemini", response))
}

// handleGeminiGenerate 并发启动 count 个候选生成，任一失败即以首个错误终止，并按 output 转换音图与处理 URI 交付
func (s *server) handleGeminiGenerate(w http.ResponseWriter, r *http.Request, request aistudio.GenerateRequest, stream bool, count int, output geminiOutputOptions) {
	request = s.prepareSearch(request)
	request.Unary = !stream || s.responseModes().FakeStream
	if !stream {
		var stopKeepalive func()
		w, stopKeepalive = s.nonstreamKeepalive(w, r)
		defer stopKeepalive()
	}
	candidates := s.startChatChoices(r.Context(), request, count, stream)
	defer candidates.cancel()
	if err := candidates.err; err != nil {
		candidates.settle(r.Context())
		writeGeminiFailure(w, r, request, err, stream)
		return
	}
	if stream {
		s.streamGemini(w, r, request, candidates, output)
		return
	}
	results, err := candidates.run(func(_ int, stream eventStream) (generationResult, error) {
		result, err := collectStreamEvents(candidates.ctx, stream, nil, false)
		if err == nil && output.audio != nil {
			err = result.convertAudio(*output.audio)
		}
		for index := 0; err == nil && index < len(result.events); index++ {
			if output.image != nil {
				result.events[index], err = convertImageEvent(result.events[index], *output.image)
			}
			if err == nil {
				result.events[index], err = s.deliverMedia(candidates.ctx, output.delivery, result.events[index])
			}
		}
		return result, err
	})
	if err != nil {
		candidates.settle(r.Context())
		writeGeminiFailure(w, r, request, err, false)
		return
	}
	candidates.record(r.Context(), results)
	writeJSON(w, http.StatusOK, officialOrder("gemini", buildGeminiResponse(request, output.cache, results)))
}

// writeGeminiFailure 写出响应头之前的生成失败，上游按输入拦截时按 Gemini API 返回 200 与 promptFeedback
func writeGeminiFailure(w http.ResponseWriter, r *http.Request, request aistudio.GenerateRequest, err error, stream bool) {
	if !shouldWriteRequestError(r, err) {
		return
	}
	response, ok := geminiPromptFeedback(request, err)
	switch {
	case !ok:
		writeGeminiRequestError(w, err)
	case stream:
		if output, err := openGeminiStream(w, r); err == nil {
			_ = output.write(response)
			output.close()
		}
	default:
		writeJSON(w, http.StatusOK, officialOrder("gemini", response))
	}
}

// geminiPromptFeedback 把上游输入拦截投影为不含候选的 Gemini 响应，用量为拦截帧中上游计入的输入
func geminiPromptFeedback(request aistudio.GenerateRequest, err error) (map[string]any, bool) {
	var feedback *aistudio.PromptFeedbackError
	if !errors.As(err, &feedback) {
		return nil, false
	}
	block := map[string]any{"blockReason": strings.ToUpper(feedback.Reason)}
	if feedback.Message != "" {
		block["blockReasonMessage"] = feedback.Message
	}
	if len(feedback.SafetyRatings) > 0 {
		block["safetyRatings"] = feedback.SafetyRatings
	}
	response := map[string]any{"promptFeedback": block, "modelVersion": request.Model, "responseId": request.ID}
	if feedback.Usage != nil {
		response["usageMetadata"] = geminiUsage(feedback.Usage)
	}
	return response, true
}

// buildGeminiResponse 按候选序号输出各候选内容与终止原因，用量为全部候选之和，cache 非空时计入缓存部分
func buildGeminiResponse(request aistudio.GenerateRequest, cache *geminiCache, results []generationResult) map[string]any {
	candidates := make([]any, 0, len(results))
	for index, result := range results {
		candidate := map[string]any{"index": index}
		if parts := geminiOutputParts(result); len(parts) > 0 {
			candidate["content"] = map[string]any{"role": "model", "parts": parts}
		}
		setGeminiCandidateEnd(candidate, result)
		candidates = append(candidates, candidate)
	}
	response := map[string]any{
		"candidates":   candidates,
		"modelVersion": cmp.Or(results[0].providerModel, request.Model),
		"responseId":   cmp.Or(results[0].responseID, request.ID),
	}
	if results[0].turnToken != "" {
		response["turnToken"] = results[0].turnToken
	}
	if len(results[0].debugInfo) > 0 {
		response["debugInfo"] = results[0].debugInfo
	}
	if usage := choicesUsage(results); usage != nil {
		response["usageMetadata"] = geminiUsage(cache.usage(usage))
	}
	return response
}

// geminiOutputParts 把一次生成累积的 Part 投影为非流式响应 Part，独立签名并入前一个没有签名的 Part
func geminiOutputParts(result generationResult) []map[string]any {
	var output aistudio.Output
	for _, event := range result.events {
		output.Add(event)
	}
	parts := make([]map[string]any, 0, len(output.Parts))
	for _, part := range output.Parts {
		if part.SignatureOnly() && len(parts) > 0 && parts[len(parts)-1]["thoughtSignature"] == nil {
			parts[len(parts)-1]["thoughtSignature"] = part.ThoughtSignature
			continue
		}
		parts = append(parts, geminiOutputPart(part))
	}
	return parts
}

func geminiOutputPart(part aistudio.Part) map[string]any {
	var value map[string]any
	switch {
	case part.FunctionCall != nil:
		value = map[string]any{"functionCall": map[string]any{
			"id": part.FunctionCall.ID, "name": part.FunctionCall.Name, "args": part.FunctionCall.Arguments,
		}}
	case part.ToolCall != nil, part.ToolResponse != nil:
		value = geminiServerToolPart(part)
	case part.ExecutableCode != nil:
		value = map[string]any{"executableCode": part.ExecutableCode}
	case part.CodeExecutionResult != nil:
		value = map[string]any{"codeExecutionResult": part.CodeExecutionResult}
	case part.InlineData != nil:
		value = map[string]any{"inlineData": map[string]any{"mimeType": part.InlineData.MIME, "data": aistudio.Base64JSON(part.InlineData)}}
	case part.ExternalMedia != nil:
		value = map[string]any{"fileData": map[string]any{"mimeType": part.ExternalMedia.MIME, "fileUri": part.ExternalMedia.URL}}
	default:
		value = map[string]any{"text": part.Text}
		if part.Transcript != nil {
			value["audioTranscription"] = geminiAudioTranscription(*part.Transcript)
		}
	}
	if part.Thought {
		value["thought"] = true
	}
	signature := part.ThoughtSignature
	if part.FunctionCall != nil {
		signature = cmp.Or(signature, part.FunctionCall.ThoughtSignature)
	}
	if signature != "" {
		value["thoughtSignature"] = signature
	}
	return value
}

func geminiServerToolPart(part aistudio.Part) map[string]any {
	step, key, payload := part.ToolResponse, "toolResponse", "response"
	if part.ToolCall != nil {
		step, key, payload = part.ToolCall, "toolCall", "args"
	}
	value := map[string]any{"id": step.ID}
	if step.Type != "" {
		value["toolType"] = step.Type
	}
	if key == "toolCall" && step.Name != "" {
		value["toolName"] = step.Name
	}
	if len(step.Data) != 0 {
		value[payload] = step.Data
	}
	return map[string]any{key: value}
}

func geminiAudioTranscription(transcript aistudio.TranscriptMetadata) map[string]any {
	value := map[string]any{"text": transcript.Text}
	if transcript.Speaker != "" {
		value["speakerLabel"] = transcript.Speaker
	}
	if len(transcript.Words) > 0 {
		words := make([]map[string]any, 0, len(transcript.Words))
		for _, word := range transcript.Words {
			words = append(words, map[string]any{"word": word.Word, "startOffset": geminiDuration(word.Start), "endOffset": geminiDuration(word.End)})
		}
		value["words"] = words
	}
	return value
}

// geminiDuration 按 protobuf JSON 规则把转录时间写成 Duration 字符串，如 "0.800s"、"2s"
func geminiDuration(duration aistudio.TranscriptDuration) string {
	switch {
	case duration.Nanos == 0:
		return fmt.Sprintf("%ds", duration.Seconds)
	case duration.Nanos%1_000_000 == 0:
		return fmt.Sprintf("%d.%03ds", duration.Seconds, duration.Nanos/1_000_000)
	case duration.Nanos%1_000 == 0:
		return fmt.Sprintf("%d.%06ds", duration.Seconds, duration.Nanos/1_000)
	}
	return fmt.Sprintf("%d.%09ds", duration.Seconds, duration.Nanos)
}

func geminiCitationMetadata(citations []aistudio.Citation) map[string]any {
	sources := make([]map[string]any, 0, len(citations))
	for _, citation := range citations {
		source := map[string]any{
			"uri": citation.URL, "title": citation.Title, "startIndex": citation.Start, "endIndex": citation.End,
		}
		if citation.License != "" {
			source["license"] = citation.License
		}
		sources = append(sources, source)
	}
	return map[string]any{"citationSources": sources}
}

func geminiGroundingMetadata(metadata aistudio.GroundingMetadata) map[string]any {
	output := map[string]any{}
	if metadata.SearchEntryPoint != nil {
		entry := map[string]any{}
		if metadata.SearchEntryPoint.RenderedContent != "" {
			entry["renderedContent"] = metadata.SearchEntryPoint.RenderedContent
		}
		if metadata.SearchEntryPoint.SDKBlob != "" {
			entry["sdkBlob"] = metadata.SearchEntryPoint.SDKBlob
		}
		output["searchEntryPoint"] = entry
	}
	if len(metadata.Chunks) > 0 {
		chunks := make([]map[string]any, 0, len(metadata.Chunks))
		for _, chunk := range metadata.Chunks {
			value := map[string]any{"uri": chunk.URI, "title": chunk.Title}
			var entry map[string]any
			switch chunk.Source {
			case "web":
				for key, field := range map[string]string{"domain": chunk.Domain, "siteName": chunk.SiteName} {
					if field != "" {
						value[key] = field
					}
				}
				if len(chunk.SearchResultMapping) > 0 {
					value["searchResultMapping"] = chunk.SearchResultMapping
				}
				entry = map[string]any{"web": value}
			case "image":
				image := map[string]any{"sourceUri": chunk.URI}
				for key, field := range map[string]string{"imageUri": chunk.ImageURI, "title": chunk.Title, "domain": chunk.Domain} {
					if field != "" {
						image[key] = field
					}
				}
				entry = map[string]any{"image": image}
			case "retrieved_context":
				value["text"] = chunk.Text
				entry = map[string]any{"retrievedContext": value}
			case "maps":
				value["text"] = chunk.Text
				value["placeId"] = chunk.PlaceID
				if len(chunk.PlaceAnswerSources) > 0 {
					value["placeAnswerSources"] = chunk.PlaceAnswerSources
				}
				entry = map[string]any{"maps": value}
			default:
				continue
			}
			for key, field := range map[string]string{"origin": chunk.Origin, "referenceId": chunk.ReferenceID} {
				if field != "" {
					entry[key] = field
				}
			}
			chunks = append(chunks, entry)
		}
		output["groundingChunks"] = chunks
	}
	if len(metadata.Supports) > 0 {
		supports := make([]map[string]any, 0, len(metadata.Supports))
		for _, support := range metadata.Supports {
			segment := map[string]any{}
			for name, value := range map[string]int{"partIndex": support.Segment.PartIndex, "startIndex": support.Segment.StartIndex, "endIndex": support.Segment.EndIndex} {
				if value != 0 {
					segment[name] = value
				}
			}
			if support.Segment.Text != "" {
				segment["text"] = support.Segment.Text
			}
			value := map[string]any{"segment": segment}
			if len(support.ChunkIndices) > 0 {
				value["groundingChunkIndices"] = support.ChunkIndices
			}
			if support.Origin != "" {
				value["origin"] = support.Origin
			}
			if len(support.ConfidenceScores) > 0 {
				value["confidenceScores"] = support.ConfidenceScores
			}
			if len(support.RenderedParts) > 0 {
				value["renderedParts"] = support.RenderedParts
			}
			supports = append(supports, value)
		}
		output["groundingSupports"] = supports
	}
	if metadata.DynamicRetrievalScore != nil {
		output["retrievalMetadata"] = map[string]any{
			"googleSearchDynamicRetrievalScore": *metadata.DynamicRetrievalScore,
		}
	}
	if len(metadata.WebSearchQueries) > 0 {
		output["webSearchQueries"] = metadata.WebSearchQueries
	}
	if len(metadata.ImageSearchQueries) > 0 {
		output["imageSearchQueries"] = metadata.ImageSearchQueries
	}
	if metadata.MapsWidgetContextToken != "" {
		output["googleMapsWidgetContextToken"] = metadata.MapsWidgetContextToken
	}
	return output
}

var geminiUpperReasons = map[string]bool{
	"max_tokens": true, "language": true, "other": true, "malformed_function_call": true,
	"unexpected_tool_call": true, "too_many_tool_calls": true, "image_other": true,
	"no_image": true, "missing_thought_signature": true, "malformed_response": true, "continuation": true,
}

func geminiFinishReason(reason string) string {
	switch {
	case reason == "", reason == "stop", reason == "stop_sequence":
		return "STOP"
	case reason == "unspecified":
		return "FINISH_REASON_UNSPECIFIED"
	case geminiUpperReasons[reason]:
		return strings.ToUpper(reason)
	}
	if name, ok := strings.CutPrefix(reason, "provider_"); ok && strings.Trim(name, "abcdefghijklmnopqrstuvwxyz_") == "" {
		return strings.ToUpper(name)
	}
	return "OTHER"
}

// setGeminiCandidateEnd 写入候选的终止原因、搜索来源与上游引用
func setGeminiCandidateEnd(candidate map[string]any, result generationResult) {
	setGeminiFinish(candidate, result.finishReason, result.finishMessage)
	if len(result.safetyRatings) > 0 {
		candidate["safetyRatings"] = result.safetyRatings
	}
	if len(result.detailedFinishReason) > 0 {
		candidate["detailedFinishReason"] = result.detailedFinishReason
	}
	if result.grounding != nil {
		if grounding := geminiGroundingMetadata(*result.grounding); len(grounding) > 0 {
			candidate["groundingMetadata"] = grounding
		}
		if len(result.grounding.URLContext) > 0 {
			urls := make([]map[string]any, 0, len(result.grounding.URLContext))
			for _, item := range result.grounding.URLContext {
				urls = append(urls, map[string]any{"retrievedUrl": item.RetrievedURL, "urlRetrievalStatus": item.Status})
			}
			candidate["urlContextMetadata"] = map[string]any{"urlMetadata": urls}
		}
	}
	citations := make([]aistudio.Citation, 0)
	for _, event := range result.events {
		if event.Kind == aistudio.EventCitation {
			citations = append(citations, *event.Citation)
		}
	}
	if len(citations) > 0 {
		candidate["citationMetadata"] = geminiCitationMetadata(citations)
	}
}

func setGeminiFinish(candidate map[string]any, reason, message string) {
	candidate["finishReason"] = geminiFinishReason(reason)
	if message != "" {
		candidate["finishMessage"] = message
	} else if strings.HasPrefix(reason, "provider_") && candidate["finishReason"] == "OTHER" {
		candidate["finishMessage"] = "AI Studio finish reason " + strings.TrimPrefix(reason, "provider_")
	}
}

// geminiUsageMetadata 是 Gemini API 的 usageMetadata，字段按官方顺序，值为 0 的计数与上游没有的字段省略
type geminiUsageMetadata struct {
	PromptTokenCount                       int64                         `json:"promptTokenCount,omitempty"`
	CandidatesTokenCount                   int64                         `json:"candidatesTokenCount,omitempty"`
	TotalTokenCount                        int64                         `json:"totalTokenCount,omitempty"`
	CachedContentTokenCount                int64                         `json:"cachedContentTokenCount,omitempty"`
	PromptTokensDetails                    []aistudio.ModalityTokenCount `json:"promptTokensDetails,omitempty"`
	CacheTokensDetails                     []aistudio.ModalityTokenCount `json:"cacheTokensDetails,omitempty"`
	CandidatesTokensDetails                []aistudio.ModalityTokenCount `json:"candidatesTokensDetails,omitempty"`
	ToolUsePromptTokenCount                int64                         `json:"toolUsePromptTokenCount,omitempty"`
	ToolUsePromptTokensDetails             []aistudio.ModalityTokenCount `json:"toolUsePromptTokensDetails,omitempty"`
	ThoughtsTokenCount                     int64                         `json:"thoughtsTokenCount,omitempty"`
	BilledToolCalls                        json.RawMessage               `json:"billedToolCalls,omitempty"`
	ToolCallStats                          json.RawMessage               `json:"toolCallStats,omitempty"`
	ServiceTier                            string                        `json:"serviceTier,omitempty"`
	ModelInvocationTokenCounts             json.RawMessage               `json:"modelInvocationTokenCounts,omitempty"`
	RawPromptTokenCount                    int64                         `json:"rawPromptTokenCount,omitempty"`
	NonGroundingModelInvocationTokenCounts json.RawMessage               `json:"nonGroundingModelInvocationTokenCounts,omitempty"`
}

func geminiUsage(usage *aistudio.Usage) geminiUsageMetadata {
	metadata := geminiUsageMetadata{
		PromptTokenCount: usage.InputTokens, CandidatesTokenCount: usage.OutputTokens, TotalTokenCount: usage.TotalTokens,
		CachedContentTokenCount: usage.CachedTokens, ToolUsePromptTokenCount: usage.ToolTokens, ThoughtsTokenCount: usage.ReasoningTokens,
	}
	if details := usage.Details; details != nil {
		metadata.PromptTokensDetails, metadata.CacheTokensDetails = details.PromptTokensDetails, details.CacheTokensDetails
		metadata.CandidatesTokensDetails, metadata.ToolUsePromptTokensDetails = details.CandidatesTokensDetails, details.ToolUsePromptTokensDetails
		metadata.BilledToolCalls, metadata.ToolCallStats, metadata.ServiceTier = details.BilledToolCalls, details.ToolCallStats, details.ServiceTier
		metadata.ModelInvocationTokenCounts, metadata.RawPromptTokenCount = details.ModelInvocationTokenCounts, details.RawPromptTokenCount
		metadata.NonGroundingModelInvocationTokenCounts = details.NonGroundingModelInvocationTokenCounts
	}
	return metadata
}

// geminiStream 串行写出 streamGenerateContent 响应块：alt=sse 时为带心跳的 SSE，否则为流式 JSON 数组
// w、keepalive 与 bareError 创建后只读；mu 保护并发候选写出及 written、scratch 状态
type geminiStream struct {
	w         http.ResponseWriter
	keepalive *streamKeepalive
	bareError bool
	mu        sync.Mutex
	written   bool
	scratch   []byte
}

// openGeminiStream 按 alt 参数写出流式响应头
func openGeminiStream(w http.ResponseWriter, r *http.Request) (*geminiStream, error) {
	if r.URL.Query().Get("alt") == "sse" {
		keepalive, err := openStream(w, geminiHeartbeat)
		return &geminiStream{w: keepalive, keepalive: keepalive, bareError: geminiBareStreamError(r)}, err
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	return &geminiStream{w: w}, http.NewResponseController(w).Flush()
}

// geminiBareStreamError 判断客户端是否为仅识别裸 JSON 流内错误的 Node @google/genai（< 3.2）
func geminiBareStreamError(r *http.Request) bool {
	if r == nil {
		return false
	}
	client := strings.Join(r.Header.Values("X-Goog-Api-Client"), " ")
	if !strings.Contains(client, "google-genai-sdk/") {
		client = r.Header.Get("User-Agent")
	}
	if !strings.Contains(client, "gl-node/") {
		return false
	}
	_, rest, ok := strings.Cut(client, "google-genai-sdk/")
	if !ok {
		return false
	}
	version, _, _ := strings.Cut(rest, " ")
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	return err1 == nil && err2 == nil && (major < 3 || (major == 3 && minor < 2))
}

func (stream *geminiStream) write(value map[string]any) error {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	ordered := officialOrder("gemini", value)
	if stream.keepalive != nil {
		return ordered.writeSSETo(stream.w, "")
	}
	prefix := "["
	if stream.written {
		prefix = "\r\n,\r\n"
	}
	sw := orderedWriter{buf: []byte(prefix)}
	if err := sw.writeValue(ordered.order, ordered.value, ordered.parent); err != nil {
		return err
	}
	stream.written = true
	if _, err := stream.w.Write(sw.buf); err != nil {
		return err
	}
	return http.NewResponseController(stream.w).Flush()
}

func appendModalityTokenCounts(dst []byte, counts []aistudio.ModalityTokenCount) []byte {
	dst = append(dst, '[')
	for i, item := range counts {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, `{"modality":`...)
		dst = appendJSONString(dst, item.Modality)
		if item.TokenCount != 0 {
			dst = append(dst, `,"tokenCount":`...)
			dst = strconv.AppendInt(dst, item.TokenCount, 10)
		}
		dst = append(dst, '}')
	}
	return append(dst, ']')
}

// appendGeminiUsage 按 geminiUsageMetadata 字段顺序零分配写出 usageMetadata，含罕见原始 JSON 扩展字段时返回 false 回退 json.Marshal
func appendGeminiUsage(dst []byte, usage *aistudio.Usage) ([]byte, bool) {
	details := usage.Details
	if details != nil && (len(details.BilledToolCalls) > 0 || len(details.ToolCallStats) > 0 || len(details.ModelInvocationTokenCounts) > 0 || len(details.NonGroundingModelInvocationTokenCounts) > 0) {
		return dst, false
	}
	dst = append(dst, '{')
	needComma := false
	addInt := func(name string, val int64) {
		if val == 0 {
			return
		}
		if needComma {
			dst = append(dst, ',')
		}
		needComma = true
		dst = append(dst, '"')
		dst = append(dst, name...)
		dst = append(dst, `":`...)
		dst = strconv.AppendInt(dst, val, 10)
	}
	addCounts := func(name string, counts []aistudio.ModalityTokenCount) {
		if len(counts) == 0 {
			return
		}
		if needComma {
			dst = append(dst, ',')
		}
		needComma = true
		dst = append(dst, '"')
		dst = append(dst, name...)
		dst = append(dst, `":`...)
		dst = appendModalityTokenCounts(dst, counts)
	}
	addInt("promptTokenCount", usage.InputTokens)
	addInt("candidatesTokenCount", usage.OutputTokens)
	addInt("totalTokenCount", usage.TotalTokens)
	addInt("cachedContentTokenCount", usage.CachedTokens)
	if details != nil {
		addCounts("promptTokensDetails", details.PromptTokensDetails)
		addCounts("cacheTokensDetails", details.CacheTokensDetails)
		addCounts("candidatesTokensDetails", details.CandidatesTokensDetails)
	}
	addInt("toolUsePromptTokenCount", usage.ToolTokens)
	if details != nil {
		addCounts("toolUsePromptTokensDetails", details.ToolUsePromptTokensDetails)
	}
	addInt("thoughtsTokenCount", usage.ReasoningTokens)
	if details != nil {
		if details.ServiceTier != "" {
			if needComma {
				dst = append(dst, ',')
			}
			needComma = true
			dst = append(dst, `"serviceTier":`...)
			dst = appendJSONString(dst, details.ServiceTier)
		}
		addInt("rawPromptTokenCount", details.RawPromptTokenCount)
	}
	return append(dst, '}'), true
}

// writeTextPart 复用 stream.scratch 零分配写出单文本/思考 Part 的流式响应块，字节与 officialOrder 编码完全一致
func (stream *geminiStream) writeTextPart(index int, text string, thought bool, signature, model, responseID, turnToken string, usage *aistudio.Usage) error {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	buf := stream.scratch[:0]
	if stream.keepalive != nil {
		buf = append(buf, "data: "...)
	} else {
		if stream.written {
			buf = append(buf, "\r\n,\r\n"...)
		} else {
			buf = append(buf, '[')
		}
		stream.written = true
	}
	buf = append(buf, `{"candidates":[{"content":{"parts":[{"text":`...)
	buf = appendJSONString(buf, text)
	if thought {
		buf = append(buf, `,"thought":true`...)
	}
	if signature != "" {
		buf = appendJSONString(append(buf, `,"thoughtSignature":`...), signature)
	}
	buf = append(strconv.AppendInt(append(buf, `}],"role":"model"},"index":`...), int64(index), 10), "}]"...)
	if usage != nil {
		buf = append(buf, `,"usageMetadata":`...)
		var ok bool
		if buf, ok = appendGeminiUsage(buf, usage); !ok {
			metadata, err := json.Marshal(geminiUsage(usage))
			if err != nil {
				return err
			}
			buf = append(buf, metadata...)
		}
	}
	buf = appendJSONString(append(buf, `,"modelVersion":`...), model)
	buf = appendJSONString(append(buf, `,"responseId":`...), responseID)
	if turnToken != "" {
		buf = appendJSONString(append(buf, `,"turnToken":`...), turnToken)
	}
	buf = append(buf, '}')
	if stream.keepalive != nil {
		buf = append(buf, "\n\n"...)
		stream.scratch = buf
		return stream.keepalive.writeAndFlush(buf)
	}
	stream.scratch = buf
	if _, err := stream.w.Write(buf); err != nil {
		return err
	}
	return flushResponse(stream.w)
}

// fail 写出流内错误：JSON 数组模式下写为数组元素，SSE 模式下默认写为标准 data: 帧
// Node @google/genai < 3.2 不解析 data: 帧内的 error 字段，bareError 为真时直接写出裸 JSON 行
func (stream *geminiStream) fail(value map[string]any) error {
	if stream.keepalive == nil || !stream.bareError {
		return stream.write(value)
	}
	data, err := officialOrder("gemini", value).MarshalJSON()
	if err != nil {
		return err
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if _, err := stream.w.Write(append(data, '\n')); err != nil {
		return err
	}
	return http.NewResponseController(stream.w).Flush()
}

// close 停止 SSE 心跳，或结束 JSON 数组
func (stream *geminiStream) close() {
	if stream.keepalive != nil {
		stream.keepalive.stop()
		return
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	tail := "\r\n]"
	if !stream.written {
		tail = "[]"
	}
	_, _ = io.WriteString(stream.w, tail)
}

// streamGemini 按到达顺序输出各候选的增量块，带结束原因的上游帧中的内容与全部候选的终止原因、来源和用量之和放在最后一块
// 有候选失败时最后一块只列出已完成的候选，其后写出首个错误
func (s *server) streamGemini(w http.ResponseWriter, r *http.Request, request aistudio.GenerateRequest, candidates *chatChoices, output geminiOutputOptions) {
	stream, err := openGeminiStream(w, r)
	if err != nil {
		return
	}
	defer stream.close()
	write := stream.write
	finalParts := make([][]any, len(candidates.streams))
	results, err := candidates.run(func(index int, source eventStream) (generationResult, error) {
		send := func(event aistudio.Event) error {
			if !event.HasContent() {
				return nil
			}
			event, err := s.deliverMedia(candidates.ctx, output.delivery, event)
			if err != nil {
				return err
			}
			if !event.FinishFrame &&
				event.Part.FunctionCall == nil && event.Part.ToolCall == nil && event.Part.ToolResponse == nil &&
				event.Part.ExecutableCode == nil && event.Part.CodeExecutionResult == nil &&
				event.Part.InlineData == nil && event.Part.ExternalMedia == nil && event.Part.Transcript == nil {
				var usage *aistudio.Usage
				if event.FrameUsage != nil {
					usage = output.cache.usage(event.FrameUsage)
				}
				return stream.writeTextPart(index, event.Part.Text, event.Part.Thought, event.Part.ThoughtSignature,
					cmp.Or(event.ProviderModel, request.Model), cmp.Or(event.ResponseID, request.ID), event.TurnToken, usage)
			}
			part := geminiOutputPart(event.Part)
			if event.FinishFrame {
				finalParts[index] = append(finalParts[index], part)
				return nil
			}
			var usage *aistudio.Usage
			if event.FrameUsage != nil {
				usage = output.cache.usage(event.FrameUsage)
			}
			candidate := map[string]any{"index": index, "content": map[string]any{"role": "model", "parts": []any{part}}}
			frame := map[string]any{"responseId": cmp.Or(event.ResponseID, request.ID), "modelVersion": cmp.Or(event.ProviderModel, request.Model), "candidates": []any{candidate}}
			if event.TurnToken != "" {
				frame["turnToken"] = event.TurnToken
			}
			if usage != nil {
				frame["usageMetadata"] = geminiUsage(usage)
			}
			return write(frame)
		}
		buffered := false
		result, err := collectStreamEvents(candidates.ctx, source, func(event aistudio.Event) error {
			if audio := output.audio; audio != nil && audioEvent(event) {
				if output.delivery.audio || !audio.streams(*event.InlineData) {
					buffered = true
					return nil
				}
				converted, err := audio.encode(*event.InlineData)
				if err != nil {
					return err
				}
				event.InlineData = &converted
			}
			if output.image != nil {
				var err error
				if event, err = convertImageEvent(event, *output.image); err != nil {
					return err
				}
			}
			return send(event)
		}, output.audio == nil)
		if err != nil || !buffered {
			return result, err
		}
		joined, err := joinedAudio(result.media)
		if err == nil {
			joined, err = output.audio.output(joined)
		}
		if err == nil {
			err = send(aistudio.Event{Kind: aistudio.EventMedia, Part: aistudio.Part{InlineData: &joined}, ProviderModel: result.providerModel, TurnToken: result.turnToken})
		}
		return result, err
	})
	if err != nil {
		candidates.settle(r.Context())
	}
	candidates.record(r.Context(), results)
	if err != nil {
		if !shouldWriteRequestError(r, err) {
			return
		}
		if response, ok := geminiPromptFeedback(request, err); ok {
			_ = write(response)
			return
		}
	}
	finished := make([]any, 0, len(results))
	var first *generationResult
	for index := range results {
		result := &results[index]
		if !result.finished {
			continue
		}
		if first == nil {
			first = result
		}
		candidate := map[string]any{"index": index, "content": map[string]any{"role": "model", "parts": append([]any{}, finalParts[index]...)}}
		setGeminiCandidateEnd(candidate, *result)
		finished = append(finished, candidate)
	}
	if first != nil {
		final := map[string]any{
			"responseId": cmp.Or(first.responseID, request.ID), "modelVersion": cmp.Or(first.providerModel, request.Model),
			"candidates": finished,
		}
		if first.turnToken != "" {
			final["turnToken"] = first.turnToken
		}
		if usage := choicesUsage(results); usage != nil {
			final["usageMetadata"] = geminiUsage(output.cache.usage(usage))
		}
		_ = write(final)
	}
	if err != nil {
		_ = stream.fail(map[string]any{"error": geminiErrorPayload(err, retryAfterSeconds(err))})
	}
}

// convertAudio 把结果中的音频合并为一段并转换为请求的输出格式，放在第一个音频事件的位置
func (result *generationResult) convertAudio(audio outputAudioFormat) error {
	events := make([]aistudio.Event, 0, len(result.events))
	var media []aistudio.Blob
	position := -1
	for _, event := range result.events {
		if !audioEvent(event) {
			events = append(events, event)
			continue
		}
		if position < 0 {
			position = len(events)
			events = append(events, event)
		}
		media = append(media, *event.InlineData)
	}
	if position < 0 {
		return nil
	}
	joined, err := joinedAudio(media)
	if err == nil {
		joined, err = audio.output(joined)
	}
	if err != nil {
		return err
	}
	events[position].InlineData = &joined
	result.events = events
	return nil
}
