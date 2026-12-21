package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

type chatRequest struct {
	Model               string            `json:"model"`
	Messages            []chatMessage     `json:"messages"`
	Stream              bool              `json:"stream"`
	StreamOptions       chatStreamOptions `json:"stream_options"`
	Tools               []openAITool      `json:"tools"`
	ToolChoice          json.RawMessage   `json:"tool_choice"`
	Temperature         *float64          `json:"temperature"`
	TopP                *float64          `json:"top_p"`
	TopK                *int              `json:"top_k"`
	MaxTokens           *int64            `json:"max_tokens"`
	MaxCompletionTokens *int64            `json:"max_completion_tokens"`
	N                   *int64            `json:"n"`
	ParallelToolCalls   *bool             `json:"parallel_tool_calls"`
	Stop                json.RawMessage   `json:"stop"`
	ResponseFormat      json.RawMessage   `json:"response_format"`
	ReasoningEffort     string            `json:"reasoning_effort"`
	Reasoning           json.RawMessage   `json:"reasoning"`
	Seed                *int64            `json:"seed"`
	WebSearchOptions    json.RawMessage   `json:"web_search_options"`
	Functions           []json.RawMessage `json:"functions"`
	FunctionCall        json.RawMessage   `json:"function_call"`
	ExtraBody           chatExtraBody     `json:"extra_body"`
	Modalities          []string          `json:"modalities"`
	Audio               *chatAudioConfig  `json:"audio"`
	ServiceTier         string            `json:"service_tier"`
}

// chatExtraBody 是 Gemini OpenAI 兼容层的 extra_body 扩展
type chatExtraBody struct {
	Google struct {
		ThinkingConfig *struct {
			IncludeThoughts *bool  `json:"include_thoughts"`
			ThinkingLevel   string `json:"thinking_level"`
			ThinkingBudget  *int64 `json:"thinking_budget"`
		} `json:"thinking_config"`
	} `json:"google"`
}

type chatStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role         string           `json:"role"`
	Content      json.RawMessage  `json:"content"`
	Refusal      string           `json:"refusal"`
	Name         string           `json:"name"`
	ToolCallID   string           `json:"tool_call_id"`
	ToolCalls    []openAIToolCall `json:"tool_calls"`
	FunctionCall *struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function_call"`
	Audio *struct {
		ID string `json:"id"`
	} `json:"audio"`
	// audioReply 是 audio.id 引用的已保存音频回复
	audioReply []aistudio.Part
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
	Custom struct {
		Name  string `json:"name"`
		Input string `json:"input"`
	} `json:"custom"`
	ExtraContent struct {
		Google struct {
			ThoughtSignature string `json:"thought_signature"`
		} `json:"google"`
	} `json:"extra_content"`
}

type openAITool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		Strict      *bool           `json:"strict"`
	} `json:"function"`
	Custom struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Format      json.RawMessage `json:"format"`
	} `json:"custom"`
	legacy bool
}

var assistantImagePattern = regexp.MustCompile(`!\[[^\]]*\]\((data:image/[A-Za-z0-9.+-]+;base64,[A-Za-z0-9+/_=\r\n-]+)\)`)

func openAIModelObject(model aistudio.Model) map[string]any {
	item := map[string]any{
		"id": model.ID, "object": "model", "created": 0, "owned_by": "google",
		"name": model.Name, "description": model.Description,
		"supported_generation_methods": model.Methods,
		"input_token_limit":            model.InputTokenLimit, "output_token_limit": model.OutputTokenLimit,
	}
	if len(model.Capabilities) > 0 {
		item["capabilities"] = model.Capabilities
	}
	if len(model.CapabilityOptions) > 0 {
		item["capability_options"] = model.CapabilityOptions
	}
	if len(model.AccessModes) > 0 {
		item["access_modes"] = model.AccessModes
	}
	if len(model.Channels) > 0 {
		item["channels"] = model.Channels
	}
	if len(model.ThinkingLevels) > 0 {
		levels := make([]string, len(model.ThinkingLevels))
		for index, level := range model.ThinkingLevels {
			levels[index] = strings.ToLower(level)
		}
		item["thinking_levels"] = levels
		item["default_thinking_level"] = strings.ToLower(model.DefaultThinkingLevel)
	}
	if model.Paid {
		item["paid"] = true
	}
	return item
}

// LookupPublicModel 按正式 ID 优先于别名解析同一实时目录
func LookupPublicModel(models []aistudio.Model, id string) (aistudio.Model, bool) {
	id = strings.TrimPrefix(strings.TrimSpace(id), "models/")
	if id == "" {
		return aistudio.Model{}, false
	}
	for _, model := range models {
		if model.ID == id {
			return model, true
		}
	}
	for _, model := range models {
		for _, alias := range model.CapabilityOptions["aliases"] {
			if strings.TrimPrefix(strings.TrimSpace(alias), "models/") == id {
				return model, true
			}
		}
	}
	return aistudio.Model{}, false
}

// publicModels 返回按搜索设置投影的实时目录，读取失败时按 Anthropic-Version 写出对应协议的错误
func (s *server) publicModels(w http.ResponseWriter, r *http.Request) ([]aistudio.Model, bool) {
	models, err := s.service.Models(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			if r.Header.Get("Anthropic-Version") != "" {
				writeAnthropicRequestError(w, err)
			} else {
				writeOpenAIRequestError(w, err)
			}
		}
		return nil, false
	}
	return s.searchModels(models), true
}

func (s *server) handleOpenAIModels(w http.ResponseWriter, r *http.Request) {
	models, ok := s.publicModels(w, r)
	if !ok {
		return
	}
	if r.Header.Get("Anthropic-Version") != "" {
		writeAnthropicModels(w, r, models)
		return
	}
	data := make([]map[string]any, 0, len(models))
	for _, model := range models {
		data = append(data, openAIModelObject(model))
	}
	writeJSON(w, http.StatusOK, officialOrder("openai", map[string]any{"object": "list", "data": data}))
}

func (s *server) handleOpenAIModel(w http.ResponseWriter, r *http.Request) {
	models, ok := s.publicModels(w, r)
	if !ok {
		return
	}
	model, ok := LookupPublicModel(models, r.PathValue("model"))
	if !ok {
		message := fmt.Sprintf("model %q is unavailable", r.PathValue("model"))
		if r.Header.Get("Anthropic-Version") != "" {
			writeAnthropicError(w, http.StatusNotFound, "not_found_error", message)
		} else {
			writeOpenAIError(w, http.StatusNotFound, "model_not_found", message)
		}
		return
	}
	if r.Header.Get("Anthropic-Version") != "" {
		writeJSON(w, http.StatusOK, officialOrder("anthropic", anthropicModelObject(model)))
	} else {
		writeJSON(w, http.StatusOK, officialOrder("openai", openAIModelObject(model)))
	}
}

func (s *server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	var request chatRequest
	if err := decodeJSON(r, &request); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if request.Model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "model is required")
		return
	}
	if err := request.mergeLegacyFunctions(); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	requestID := newID("chatcmpl")
	s.resolveChatAudio(request.Messages)
	generateRequest, err := request.toGenerateRequest(requestID)
	request.Messages = nil
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err := s.restoreMediaLinks(generateRequest.Contents); err != nil {
		writeOpenAIRequestError(w, err)
		return
	}
	if err := inlineRemoteMedia(r.Context(), generateRequest.Contents); err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		}
		return
	}
	generateRequest = s.prepareSearch(generateRequest)
	generateRequest.Unary = !request.Stream || s.responseModes().FakeStream
	media := s.mediaOutputFor(r)
	if !request.Stream {
		var stopKeepalive func()
		w, stopKeepalive = s.nonstreamKeepalive(w, r)
		defer stopKeepalive()
	}
	s.thoughtSignatures.Restore(generateRequest.Contents)
	count := 1
	if request.N != nil {
		count = int(*request.N)
	}
	choices := s.startChatChoices(r.Context(), generateRequest, count, request.Stream)
	defer choices.cancel()
	if err := choices.err; err != nil {
		choices.settle(r.Context())
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	}
	created := time.Now().Unix()
	if request.Stream {
		s.streamChatCompletion(w, r, request, requestID, created, choices, media)
		return
	}
	results, err := choices.run(func(_ int, stream eventStream) (generationResult, error) {
		return collectStreamEvents(choices.ctx, stream, nil, false)
	})
	if err != nil {
		choices.settle(r.Context())
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	}
	for index := range results {
		s.thoughtSignatures.Remember(results[index].toolCalls)
	}
	choices.record(r.Context(), results)
	format, _, _ := request.audioOutput()
	audio := make([]map[string]any, len(results))
	for index := range results {
		if format == "" {
			continue
		}
		if audio[index], err = s.takeChatAudio(&results[index], format); err != nil {
			writeOpenAIFailure(w, http.StatusBadGateway, "upstream_error", err)
			return
		}
	}
	for index := range results {
		if err := media.saveEvents(results[index].events); err != nil {
			writeOpenAIRequestError(w, err)
			return
		}
	}
	response := buildChatCompletion(requestID, created, responseModel(r.Context(), request.Model, firstProviderModel(results)), results, request.Tools, media)
	for index, value := range audio {
		if value == nil {
			continue
		}
		message := response["choices"].([]any)[index].(map[string]any)["message"].(map[string]any)
		message["audio"] = value
		message["content"] = nil
	}
	writeJSON(w, http.StatusOK, officialOrder("chat", response))
}

// mergeLegacyFunctions 把旧式 functions 与 function_call 并入 tools 与 tool_choice，旧式函数每轮最多一个调用
func (request *chatRequest) mergeLegacyFunctions() error {
	for _, raw := range request.Functions {
		tool := openAITool{Type: "function", legacy: true}
		if err := json.Unmarshal(raw, &tool.Function); err != nil {
			return fmt.Errorf("functions: %w", err)
		}
		request.Tools = append(request.Tools, tool)
	}
	if len(request.ToolChoice) == 0 && len(request.FunctionCall) > 0 {
		request.ToolChoice = request.FunctionCall
		var call struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(request.FunctionCall, &call) == nil && call.Name != "" {
			request.ToolChoice, _ = json.Marshal(map[string]any{"type": "function", "function": map[string]string{"name": call.Name}})
		}
	}
	if len(request.Functions) > 0 {
		single := false
		request.ParallelToolCalls = &single
	}
	return nil
}

func (request chatRequest) toGenerateRequest(id string) (aistudio.GenerateRequest, error) {
	var system []string
	contents := make([]aistudio.Content, 0, len(request.Messages))
	var reminders []aistudio.Part
	for _, message := range request.Messages {
		if message.Role == "system" || message.Role == "developer" {
			text, err := openAITextContent(message.Content)
			if err != nil {
				return aistudio.GenerateRequest{}, fmt.Errorf("%s message: %w", message.Role, err)
			}
			if message.Name != "" && text != "" {
				text = message.Name + ": " + text
			}
			if text != "" {
				if len(contents) == 0 {
					system = append(system, text)
				} else {
					reminders = addSystemReminder(contents, reminders, text)
				}
			}
			continue
		}
		content, err := chatMessageContent(message)
		if err != nil {
			return aistudio.GenerateRequest{}, err
		}
		if len(content.Parts) == 0 {
			continue
		}
		contents, reminders = appendWithReminders(contents, content, reminders)
	}
	if len(reminders) > 0 {
		contents = append(contents, aistudio.Content{Role: aistudio.RoleUser, Parts: reminders})
	}
	tools, err := mapOpenAITools(request.Tools, request.ToolChoice)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	if rawJSONConfigured(request.WebSearchOptions) {
		var options struct {
			SearchContextSize string          `json:"search_context_size"`
			UserLocation      json.RawMessage `json:"user_location"`
		}
		if err := json.Unmarshal(request.WebSearchOptions, &options); err != nil {
			return aistudio.GenerateRequest{}, fmt.Errorf("web_search_options must be an object")
		}
		tools.GoogleSearch, err = mapSearchOptions(options.SearchContextSize, options.UserLocation, nil)
		if err != nil {
			return aistudio.GenerateRequest{}, err
		}
		tools.Google = appendUnique(tools.Google, "google_search")
	}
	tools.ToolConfig.ParallelCalls = request.ParallelToolCalls
	config, err := request.generationConfig()
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	return aistudio.GenerateRequest{
		ID:          id,
		Model:       request.Model,
		System:      systemSegments(strings.Join(system, "\n")),
		Contents:    contents,
		Config:      config,
		Tools:       tools,
		ServiceTier: openAIServiceTier(request.ServiceTier),
	}, nil
}

func chatMessageContent(message chatMessage) (aistudio.Content, error) {
	role, err := openAIRole(message.Role)
	if err != nil {
		return aistudio.Content{}, err
	}
	if role == aistudio.RoleTool {
		content, media, err := functionResultParts(message.Content, false, openAIContentParts)
		if err != nil {
			return aistudio.Content{}, fmt.Errorf("tool message content: %w", err)
		}
		return aistudio.Content{Role: role, Parts: append([]aistudio.Part{{FunctionResult: &aistudio.FunctionResult{
			ID:      message.ToolCallID,
			Name:    message.Name,
			Content: content,
		}}}, media...)}, nil
	}
	parts, err := openAIContentParts(message.Content)
	if err != nil {
		return aistudio.Content{}, fmt.Errorf("%s message content: %w", message.Role, err)
	}
	if role == aistudio.RoleAssistant {
		parts, err = openAIAssistantContentParts(message.Content, parts)
		if err != nil {
			return aistudio.Content{}, fmt.Errorf("assistant message content: %w", err)
		}
		if message.Refusal != "" {
			parts = append(parts, aistudio.Part{Text: message.Refusal})
		}
		if message.Audio != nil {
			if message.audioReply == nil {
				return aistudio.Content{}, fmt.Errorf("assistant message audio %q was not found", message.Audio.ID)
			}
			parts = append(slices.Clone(message.audioReply), parts...)
		}
	}
	if message.Name != "" {
		if index := slices.IndexFunc(parts, func(part aistudio.Part) bool { return part.Text != "" }); index >= 0 {
			parts[index].Text = message.Name + ": " + parts[index].Text
		}
	}
	for _, call := range message.ToolCalls {
		functionCall := aistudio.FunctionCall{ID: call.ID, ThoughtSignature: call.ExtraContent.Google.ThoughtSignature}
		switch call.Type {
		case "", "function":
			functionCall.Name = call.Function.Name
			functionCall.Arguments = functionCallArguments(call.Function.Arguments)
		case "custom":
			functionCall.Name = call.Custom.Name
			functionCall.Arguments = customToolArguments(call.Custom.Input)
		default:
			return aistudio.Content{}, fmt.Errorf("unsupported tool call type %q", call.Type)
		}
		parts = append(parts, aistudio.Part{FunctionCall: &functionCall})
	}
	if message.FunctionCall != nil {
		parts = append(parts, aistudio.Part{FunctionCall: &aistudio.FunctionCall{
			Name: message.FunctionCall.Name, Arguments: functionCallArguments(message.FunctionCall.Arguments),
		}})
	}
	return aistudio.Content{Role: role, Parts: parts}, nil
}

func openAIAssistantContentParts(raw json.RawMessage, fallback []aistudio.Part) ([]aistudio.Part, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return fallback, nil
	}
	var text string
	if len(fallback) == 1 && fallback[0].Text != "" && !fallback[0].Thought && fallback[0].InlineData == nil && fallback[0].File == nil {
		text = fallback[0].Text
	} else if json.Unmarshal(trimmed, &text) != nil {
		return fallback, nil
	}
	if !strings.Contains(text, "data:image/") {
		return fallback, nil
	}
	matches := assistantImagePattern.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return fallback, nil
	}
	parts := make([]aistudio.Part, 0, len(matches)*2+1)
	position := 0
	for _, match := range matches {
		if match[0] > position {
			parts = append(parts, aistudio.Part{Text: text[position:match[0]]})
		}
		part, err := fileOrInlinePart(text[match[2]:match[3]], "")
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
		position = match[1]
	}
	if position < len(text) {
		parts = append(parts, aistudio.Part{Text: text[position:]})
	}
	return parts, nil
}

func openAIRole(role string) (aistudio.Role, error) {
	switch role {
	case "user":
		return aistudio.RoleUser, nil
	case "assistant":
		return aistudio.RoleAssistant, nil
	case "tool", "function":
		return aistudio.RoleTool, nil
	default:
		return "", fmt.Errorf("unsupported message role %q", role)
	}
}

func openAITextContent(raw json.RawMessage) (string, error) {
	parts, err := openAIContentParts(raw)
	if err != nil {
		return "", err
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.Text == "" && (part.InlineData != nil || part.File != nil) {
			return "", fmt.Errorf("system content must be text")
		}
		if part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.Join(texts, "\n"), nil
}

// openAIContentParts 转换文本与媒体并省略空文本占位
func openAIContentParts(raw json.RawMessage) ([]aistudio.Part, error) {
	if !rawJSONConfigured(raw) {
		return nil, nil
	}
	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, err
		}
		if text == "" {
			return nil, nil
		}
		return []aistudio.Part{{Text: text}}, nil
	}
	var blocks []openAIBlock
	if raw[0] != '[' {
		return nil, fmt.Errorf("content must be a string or array")
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, err
	}
	parts := make([]aistudio.Part, 0, len(blocks))
	for index := range blocks {
		part, err := openAIContentPart(blocks[index])
		blocks[index] = openAIBlock{}
		if err != nil {
			return nil, err
		}
		if part == (aistudio.Part{}) {
			continue
		}
		parts = append(parts, part)
	}
	return parts, nil
}

// openAIDetailResolutions 为 OpenAI 图片与文件 detail 对应的 Gemini 媒体分辨率，auto 由上游决定
var openAIDetailResolutions = map[string]string{"low": "MEDIA_RESOLUTION_LOW", "high": "MEDIA_RESOLUTION_HIGH", "original": "MEDIA_RESOLUTION_ULTRA_HIGH"}

// openAIBlock 是 Chat 与 Responses 的内容块，image_url 与 video_url 为字符串或带 url 的对象
type openAIBlock struct {
	Type     string    `json:"type"`
	Text     string    `json:"text"`
	Refusal  string    `json:"refusal"`
	Detail   string    `json:"detail"`
	ImageURL jsonSlice `json:"image_url"`
	VideoURL jsonSlice `json:"video_url"`
	FileID   string    `json:"file_id"`
	Filename string    `json:"filename"`
	FileData jsonSlice `json:"file_data"`
	FileURL  string    `json:"file_url"`
	File     *struct {
		FileID   string    `json:"file_id"`
		Filename string    `json:"filename"`
		FileData jsonSlice `json:"file_data"`
	} `json:"file"`
	InputAudio *struct {
		Data   jsonSlice `json:"data"`
		Format string    `json:"format"`
	} `json:"input_audio"`
	Execution   string    `json:"execution"`
	VideoID     string    `json:"video_id"`
	AudioURL    jsonSlice `json:"audio_url"`
	AudioFormat *struct {
		Type       string `json:"type"`
		SampleRate int    `json:"sample_rate"`
	} `json:"format"`
}

func openAIContentPart(block openAIBlock) (aistudio.Part, error) {
	part, detail, err := openAIContentBlock(block)
	if err != nil {
		return part, err
	}
	if block.Detail == "" {
		block.Detail = detail
	}
	part.MediaResolution = openAIDetailResolutions[block.Detail]
	return part, nil
}

// openAIContentBlock 把 Chat 与 Responses 内容块映射为 Part，并在 image_url 对象含 detail 时返回它
func openAIContentBlock(block openAIBlock) (aistudio.Part, string, error) {
	switch block.Type {
	case "text", "input_text", "output_text":
		return aistudio.Part{Text: block.Text}, "", nil
	case "refusal":
		return aistudio.Part{Text: block.Refusal}, "", nil
	case "image_url", "input_image", "video_url", "input_video":
		field, rawURL := "image_url", block.ImageURL
		if block.Type == "video_url" || block.Type == "input_video" {
			field, rawURL = "video_url", block.VideoURL
		}
		if !rawURL.hasValue() && block.FileID != "" {
			return aistudio.Part{File: &aistudio.FileRef{ID: block.FileID}}, "", nil
		}
		rawValue, detail, err := mediaURLBytes(rawURL, field)
		if err != nil {
			return aistudio.Part{}, "", err
		}
		if field != "image_url" {
			detail = ""
		}
		part, err := fileOrInlineBytes(rawValue, "")
		return part, detail, err
	case "input_video_reference":
		if block.Execution == "client" {
			return aistudio.Part{Text: fmt.Sprintf("[video video_id=%q]", block.VideoID)}, "", nil
		}
		if block.FileID == "" {
			return aistudio.Part{}, "", fmt.Errorf("input_video_reference with execution server requires file_id")
		}
		return aistudio.Part{File: &aistudio.FileRef{ID: block.FileID}}, "", nil
	case "file", "input_file":
		if block.File != nil {
			block.FileID, block.Filename, block.FileData = block.File.FileID, block.File.Filename, block.File.FileData
		}
		if block.FileData.hasString() {
			raw, err := block.FileData.stringBytes()
			if err != nil {
				return aistudio.Part{}, "", fmt.Errorf("file_data: %w", err)
			}
			part, err := fileDataBytes(raw, block.Filename)
			return part, "", err
		}
		if block.FileID == "" {
			block.FileID = block.FileURL
		}
		return aistudio.Part{File: &aistudio.FileRef{ID: block.FileID, Name: block.Filename}}, "", nil
	case "input_audio":
		if block.InputAudio == nil && (block.FileID != "" || block.AudioURL.hasValue()) {
			return responsesAudioPart(block)
		}
		if block.InputAudio == nil {
			return aistudio.Part{}, "", fmt.Errorf("input_audio is required")
		}
		raw, err := block.InputAudio.Data.stringBytes()
		if err != nil {
			return aistudio.Part{}, "", fmt.Errorf("input_audio.data: %w", err)
		}
		data, err := decodeBase64Bytes(raw)
		if err != nil {
			return aistudio.Part{}, "", fmt.Errorf("input_audio.data: %w", err)
		}
		return aistudio.Part{InlineData: aistudio.NewBlob(audioMIME(block.InputAudio.Format), data)}, "", nil
	default:
		return aistudio.Part{}, "", fmt.Errorf("unsupported content type %q", block.Type)
	}
}

// mediaURLBytes 读取 image_url 或 video_url 的字符串值或对象 url 字段，对象含 detail 时一并返回
func mediaURLBytes(raw jsonSlice, field string) ([]byte, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, "", fmt.Errorf("%s must contain url", field)
	}
	if trimmed[0] == '"' {
		value, err := jsonSlice(trimmed).stringBytes()
		if err != nil || len(value) == 0 {
			return nil, "", fmt.Errorf("%s must contain url", field)
		}
		return value, "", nil
	}
	if trimmed[0] == '{' {
		var object struct {
			URL    jsonSlice `json:"url"`
			Detail string    `json:"detail"`
		}
		if json.Unmarshal(trimmed, &object) == nil {
			if value, err := object.URL.stringBytes(); err == nil && len(value) > 0 {
				return value, object.Detail, nil
			}
		}
	}
	return nil, "", fmt.Errorf("%s must contain url", field)
}

// fileOrInlineBytes 解析 data URL、外部媒体链接或普通文件引用
func fileOrInlineBytes(raw []byte, name string) (aistudio.Part, error) {
	if !bytes.HasPrefix(raw, []byte("data:")) {
		value := string(raw)
		if media, ok := aistudio.ExternalMediaForURL(value); ok {
			return aistudio.Part{ExternalMedia: media, DisplayName: name}, nil
		}
		return aistudio.Part{File: &aistudio.FileRef{ID: value, Name: name}}, nil
	}
	metadata, encoded, ok := bytes.Cut(raw[len("data:"):], []byte(","))
	if !ok {
		return aistudio.Part{}, fmt.Errorf("data URL must contain a comma")
	}
	var data []byte
	if mediaType, isBase64 := bytes.CutSuffix(metadata, []byte(";base64")); isBase64 {
		decoded, err := decodeBase64Bytes(encoded)
		if err != nil {
			return aistudio.Part{}, fmt.Errorf("data URL: %w", err)
		}
		metadata, data = mediaType, decoded
	} else if bytes.EqualFold(bytes.TrimSpace(metadata), []byte("base64")) {
		decoded, err := decodeBase64Bytes(encoded)
		if err != nil {
			return aistudio.Part{}, fmt.Errorf("data URL: %w", err)
		}
		metadata, data = nil, decoded
	} else {
		decoded, err := url.PathUnescape(string(encoded))
		if err != nil {
			return aistudio.Part{}, fmt.Errorf("data URL: %w", err)
		}
		data = []byte(decoded)
	}
	if len(data) == 0 {
		return aistudio.Part{}, fmt.Errorf("data URL must not be empty")
	}
	mediaType, _, _ := mime.ParseMediaType(string(metadata))
	mimeType, data := normalizeImagePayload(attachmentMIME(mediaType, name, data), data)
	return aistudio.Part{InlineData: aistudio.NewBlob(mimeType, data), DisplayName: name}, nil
}

func fileDataBytes(raw []byte, name string) (aistudio.Part, error) {
	if bytes.HasPrefix(raw, []byte("data:")) {
		return fileOrInlineBytes(raw, name)
	}
	data, err := decodeBase64Bytes(raw)
	if err != nil {
		return aistudio.Part{}, fmt.Errorf("file_data: %w", err)
	}
	if len(data) == 0 {
		return aistudio.Part{}, fmt.Errorf("file_data must not be empty")
	}
	mimeType, data := normalizeImagePayload(attachmentMIME("", name, data), data)
	return aistudio.Part{InlineData: aistudio.NewBlob(mimeType, data), DisplayName: name}, nil
}

func fileOrInlinePart(value string, name string) (aistudio.Part, error) {
	return fileOrInlineBytes([]byte(value), name)
}

// detectMediaType 返回不带参数的 MIME：先查图片魔数与 http.DetectContentType
// 仍为 application/octet-stream 时再依次按 FLAC 头、MPEG 音频帧头与扩展名判断
func detectMediaType(name string, data []byte) string {
	if imageMIME := detectBinaryImageMIME(data, "", name); imageMIME != "" {
		return imageMIME
	}
	detected, _, _ := mime.ParseMediaType(http.DetectContentType(data))
	switch {
	case detected == "application/ogg":
		return "audio/ogg"
	case detected == "audio/wave":
		return "audio/wav"
	case detected != "application/octet-stream":
		return canonicalImageMIME(detected)
	case bytes.HasPrefix(data, []byte("fLaC")):
		return "audio/flac"
	case len(data) >= 2 && data[0] == 0xff && data[1]&0xe0 == 0xe0 && data[1]&0x06 != 0:
		return "audio/mpeg"
	}
	extension := strings.ToLower(path.Ext(name))
	if mediaType := imageExtensionTypes[extension]; mediaType != "" {
		return mediaType
	}
	if mediaType := audioExtensionTypes[extension]; mediaType != "" {
		return mediaType
	}
	if mediaType, _, err := mime.ParseMediaType(mime.TypeByExtension(extension)); err == nil {
		return canonicalImageMIME(mediaType)
	}
	return detected
}

// responsesAudioPart 把 Responses 以 audio_url（base64 data URL）或 file_id 给出的音频输入映射为 Part，format 为 audio/pcm 时按 sample_rate 写成单声道 L16
func responsesAudioPart(block openAIBlock) (aistudio.Part, string, error) {
	var mime string
	if format := block.AudioFormat; format != nil {
		mime = format.Type
		if mime == "audio/pcm" {
			if format.SampleRate == 0 {
				return aistudio.Part{}, "", fmt.Errorf("format.sample_rate is required for audio/pcm")
			}
			mime = fmt.Sprintf("audio/l16;rate=%d;channels=1", format.SampleRate)
		}
	}
	if block.FileID != "" {
		return aistudio.Part{File: &aistudio.FileRef{ID: block.FileID, MIME: mime}}, "", nil
	}
	raw, err := block.AudioURL.stringBytes()
	if err != nil {
		return aistudio.Part{}, "", fmt.Errorf("audio_url: %w", err)
	}
	part, err := fileOrInlineBytes(raw, "")
	if err != nil {
		return aistudio.Part{}, "", fmt.Errorf("audio_url: %w", err)
	}
	switch {
	case mime == "":
	case part.InlineData != nil:
		part.InlineData = aistudio.NewBlob(mime, part.InlineData.Data)
	case part.File != nil:
		part.File.MIME = mime
	}
	return part, "", nil
}

func audioMIME(format string) string {
	switch strings.ToLower(format) {
	case "mp3", "mpeg":
		return "audio/mpeg"
	case "wav":
		return "audio/wav"
	case "m4a":
		return "audio/mp4"
	case "aif":
		return "audio/aiff"
	case "oga":
		return "audio/ogg"
	case "pcm", "pcm16", "l16":
		return "audio/l16"
	default:
		return "audio/" + strings.ToLower(format)
	}
}

func mapOpenAITools(tools []openAITool, choice json.RawMessage) (aistudio.Tools, error) {
	var mapped aistudio.Tools
	for _, tool := range tools {
		switch tool.Type {
		case "function":
			if tool.Function.Name == "" {
				return aistudio.Tools{}, fmt.Errorf("function tool name is required")
			}
			parameters := tool.Function.Parameters
			if len(parameters) == 0 {
				parameters = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			mapped.Functions = append(mapped.Functions, aistudio.FunctionDeclaration{
				Name:        tool.Function.Name,
				Description: tool.Function.Description,
				Parameters:  parameters,
				Strict:      tool.Function.Strict != nil && *tool.Function.Strict,
			})
		case "custom":
			if tool.Custom.Name == "" {
				return aistudio.Tools{}, fmt.Errorf("custom tool name is required")
			}
			mapped.Functions = append(mapped.Functions, customToolDeclaration(tool.Custom.Name, tool.Custom.Description, tool.Custom.Format))
		case "web_search", "web_search_preview":
			mapped.Google = appendUnique(mapped.Google, "google_search")
		case "code_interpreter":
			mapped.Google = appendUnique(mapped.Google, "code_execution")
		case "url_context":
			mapped.Google = appendUnique(mapped.Google, "url_context")
		case "google_maps":
			mapped.Google = appendUnique(mapped.Google, "google_maps")
		case "image_search":
			mapped.Google = appendUnique(mapped.Google, "image_search")
		default:
			return aistudio.Tools{}, fmt.Errorf("unsupported tool type %q", tool.Type)
		}
	}
	config, allowed, err := openAIToolChoice(choice)
	if err != nil {
		return aistudio.Tools{}, err
	}
	if allowed != nil {
		mapped = restrictAllowedTools(mapped, allowed)
	}
	mapped.ToolConfig = config
	return mapped, nil
}

// openAIToolChoice 转换 tool_choice，allowed_tools、托管工具与 MCP 另外返回允许的工具引用
func openAIToolChoice(raw json.RawMessage) (aistudio.ToolConfig, []toolReference, error) {
	if !rawJSONConfigured(raw) {
		return aistudio.ToolConfig{Mode: "auto"}, nil, nil
	}
	var mode string
	if err := json.Unmarshal(raw, &mode); err == nil {
		switch mode {
		case "auto", "none", "required":
			return aistudio.ToolConfig{Mode: mode}, nil, nil
		default:
			return aistudio.ToolConfig{}, nil, fmt.Errorf("unsupported tool_choice %q", mode)
		}
	}
	var object struct {
		toolReference
		Mode         string          `json:"mode"`
		Tools        []toolReference `json:"tools"`
		AllowedTools *struct {
			Mode  string          `json:"mode"`
			Tools []toolReference `json:"tools"`
		} `json:"allowed_tools"`
	}
	if err := json.Unmarshal(raw, &object); err != nil {
		return aistudio.ToolConfig{}, nil, fmt.Errorf("invalid tool_choice: %w", err)
	}
	switch object.Type {
	case "allowed_tools":
		if object.AllowedTools != nil {
			object.Mode, object.Tools = object.AllowedTools.Mode, object.AllowedTools.Tools
		}
		if object.Mode != "auto" && object.Mode != "required" {
			return aistudio.ToolConfig{}, nil, fmt.Errorf("allowed_tools mode must be auto or required")
		}
		config := aistudio.ToolConfig{Mode: object.Mode}
		for _, tool := range object.Tools {
			config.AllowedFunctionNames = append(config.AllowedFunctionNames, tool.functionNames()...)
		}
		return config, append([]toolReference{}, object.Tools...), nil
	case "mcp":
		return aistudio.ToolConfig{Mode: "required"}, []toolReference{object.toolReference}, nil
	case "file_search", "image_generation", "programmatic_tool_calling", "tool_search":
		return aistudio.ToolConfig{Mode: "auto"}, nil, nil
	}
	if hostedGoogleTools[object.Type] != "" {
		return aistudio.ToolConfig{Mode: "required"}, []toolReference{object.toolReference}, nil
	}
	if name := object.functionName(); name != "" {
		return aistudio.ToolConfig{Mode: "required", AllowedFunctionNames: []string{name}}, nil, nil
	}
	if object.Type == "function" || object.Type == "custom" {
		return aistudio.ToolConfig{}, nil, fmt.Errorf("named tool_choice requires a name")
	}
	return aistudio.ToolConfig{}, nil, fmt.Errorf("unsupported tool_choice type %q", object.Type)
}

var hostedGoogleTools = map[string]string{
	"web_search": "google_search", "web_search_2025_08_26": "google_search", "web_search_preview": "google_search",
	"web_search_preview_2025_03_11": "google_search", "code_interpreter": "code_execution", "url_context": "url_context",
	"google_maps": "google_maps", "image_search": "image_search",
}

// restrictAllowedTools 只保留 allowed 引用的函数、托管 Google 工具与 MCP 服务器
// 同一 MCP 服务器仅出现带工具名的引用时，只允许这些工具
func restrictAllowedTools(tools aistudio.Tools, allowed []toolReference) aistudio.Tools {
	names, google := make(map[string]bool), make(map[string]bool)
	for _, reference := range allowed {
		if functions := reference.functionNames(); len(functions) > 0 {
			for _, name := range functions {
				names[name] = true
			}
		} else if tool := hostedGoogleTools[reference.Type]; tool != "" {
			google[tool] = true
		}
	}
	tools.Functions = slices.DeleteFunc(tools.Functions, func(declaration aistudio.FunctionDeclaration) bool { return !names[declaration.Name] })
	tools.Google = slices.DeleteFunc(tools.Google, func(tool string) bool { return !google[tool] })
	if !google["google_search"] {
		tools.GoogleSearch = nil
	}
	servers := allowedMCPServers(allowed)
	kept := make([]aistudio.MCPServer, 0, len(tools.MCPServers))
	for _, server := range tools.MCPServers {
		if server, ok := restrictMCPServer(server, servers); ok {
			kept = append(kept, server)
		}
	}
	tools.MCPServers = kept
	return tools
}

// restrictMCPServer 按 tool_choice 限定的 MCP 服务器与工具名裁剪 server
// 与 server.AllowedTools 取交集；服务器不被允许或交集为空时返回 false
func restrictMCPServer(server aistudio.MCPServer, restricted map[string][]string) (aistudio.MCPServer, bool) {
	names, ok := restricted[server.Name]
	if !ok {
		return server, false
	}
	if names != nil {
		if server.AllowedTools == nil {
			server.AllowedTools = names
		} else {
			var common []string
			for _, name := range server.AllowedTools {
				if slices.Contains(names, name) {
					common = appendUnique(common, name)
				}
			}
			if len(common) == 0 {
				return server, false
			}
			server.AllowedTools = common
		}
	}
	if server.AllowedTools != nil && len(server.AllowedTools) == 0 {
		return server, false
	}
	return server, true
}

// allowedMCPServers 返回引用中限定的 MCP 服务器标签与工具名，工具名为 nil 表示该服务器的全部工具
func allowedMCPServers(allowed []toolReference) map[string][]string {
	servers := make(map[string][]string)
	for _, reference := range allowed {
		if reference.Type != "mcp" {
			continue
		}
		if names, seen := servers[reference.ServerLabel]; reference.Name == "" {
			servers[reference.ServerLabel] = nil
		} else if !seen || names != nil {
			servers[reference.ServerLabel] = appendUnique(names, reference.Name)
		}
	}
	return servers
}

// toolReference 是 tool_choice 与 allowed_tools 中对单个工具的引用
type toolReference struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	Namespace   string `json:"namespace"`
	ServerLabel string `json:"server_label"`
	Function    *struct {
		Name string `json:"name"`
	} `json:"function"`
	Custom *struct {
		Name string `json:"name"`
	} `json:"custom"`
}

// functionName 返回引用对应的声明函数名，客户端执行工具使用固定函数名，托管工具返回空串
func (reference toolReference) functionName() string {
	switch reference.Type {
	case "function", "custom":
		name := reference.Name
		if reference.Function != nil {
			name = reference.Function.Name
		}
		if reference.Custom != nil {
			name = reference.Custom.Name
		}
		if name != "" {
			name = namespacedName(reference.Namespace, name)
		}
		return name
	case "local_shell", "shell", "apply_patch", "video_read":
		return reference.Type
	case "computer", "computer_use", "computer_use_preview":
		return "computer"
	}
	return ""
}

// functionNames 返回引用对应的全部声明函数名，客户端 video_read 工具声明为 video_metadata 与 video_read 两个函数
func (reference toolReference) functionNames() []string {
	switch name := reference.functionName(); {
	case name == "":
		return nil
	case name == "video_read":
		return []string{"video_metadata", "video_read"}
	default:
		return []string{name}
	}
}

// openAIServiceTier 把 OpenAI service_tier 转为 Gemini 服务等级，auto、default 与 scale 使用上游默认等级
func openAIServiceTier(tier string) string {
	if tier == "flex" || tier == "priority" {
		return tier
	}
	return ""
}

// openAIResponseServiceTier 返回响应的 service_tier：上游用量报告 flex 或 priority 时取该等级，其余为 default
func openAIResponseServiceTier(usage *aistudio.Usage) string {
	if usage != nil && usage.Details != nil {
		if tier := strings.ToLower(usage.Details.ServiceTier); tier == "flex" || tier == "priority" {
			return tier
		}
	}
	return "default"
}

func appendUnique(values []string, value string) []string {
	for _, current := range values {
		if current == value {
			return values
		}
	}
	return append(values, value)
}

func (request chatRequest) generationConfig() (aistudio.GenerationConfig, error) {
	if request.N != nil && (*request.N < 1 || *request.N > maxChatChoices) {
		return aistudio.GenerationConfig{}, fmt.Errorf("n must be between 1 and %d", maxChatChoices)
	}
	config := aistudio.GenerationConfig{
		Temperature:     request.Temperature,
		TopP:            request.TopP,
		TopK:            request.TopK,
		ReasoningEffort: request.ReasoningEffort,
		Seed:            request.Seed,
	}
	if request.MaxCompletionTokens != nil {
		config.MaxOutputTokens = request.MaxCompletionTokens
	} else {
		config.MaxOutputTokens = request.MaxTokens
	}
	format, voice, err := request.audioOutput()
	if err != nil {
		return config, err
	}
	if format != "" {
		config.ResponseModalities = []aistudio.ResponseModality{aistudio.ResponseModalityAudio}
		if voice != "" {
			config.SpeechConfig = &aistudio.SpeechConfig{VoiceName: voice}
		}
	}
	stop, err := decodeStopSequences(request.Stop)
	if err != nil {
		return config, err
	}
	config.StopSequences = stop
	if rawJSONConfigured(request.Reasoning) {
		var reasoning struct {
			Effort string `json:"effort"`
		}
		if err := json.Unmarshal(request.Reasoning, &reasoning); err != nil {
			return config, fmt.Errorf("invalid reasoning: %w", err)
		}
		if reasoning.Effort != "" {
			config.ReasoningEffort = reasoning.Effort
		}
	}
	if thinking := request.ExtraBody.Google.ThinkingConfig; thinking != nil {
		if thinking.ThinkingLevel != "" {
			config.ReasoningEffort = thinking.ThinkingLevel
		}
		// thinking_budget -1 为动态思考，使用模型默认思考设置
		if thinking.ThinkingBudget != nil && *thinking.ThinkingBudget != -1 {
			config.ThinkingBudget = thinking.ThinkingBudget
		}
		if thinking.IncludeThoughts != nil {
			config.HideThinking = !*thinking.IncludeThoughts
		}
	}
	if rawJSONConfigured(request.ResponseFormat) {
		var format struct {
			Type       string `json:"type"`
			JSONSchema struct {
				Description string          `json:"description"`
				Schema      json.RawMessage `json:"schema"`
			} `json:"json_schema"`
		}
		if err := json.Unmarshal(request.ResponseFormat, &format); err != nil {
			return config, fmt.Errorf("invalid response_format: %w", err)
		}
		switch format.Type {
		case "json_object":
			config.ResponseMIMEType = "application/json"
		case "json_schema":
			config.ResponseMIMEType = "application/json"
			schema, err := describedSchema(format.JSONSchema.Schema, format.JSONSchema.Description)
			if err != nil {
				return config, fmt.Errorf("invalid response_format json_schema: %w", err)
			}
			config.ResponseJSONSchema = schema
		case "", "text":
		default:
			return config, fmt.Errorf("unsupported response_format type %q", format.Type)
		}
	}
	return config, nil
}

func decodeStopSequences(raw json.RawMessage) ([]string, error) {
	if !rawJSONConfigured(raw) {
		return nil, nil
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return normalizeStopSequences([]string{single}), nil
	}
	var multiple []string
	if err := json.Unmarshal(raw, &multiple); err != nil {
		return nil, fmt.Errorf("stop must be a string or string array")
	}
	return normalizeStopSequences(multiple), nil
}

// describedSchema 把结构化输出格式的 description 写入 JSON Schema 顶层 description
// Schema 自带 description 时空行接在其后，未提供 Schema 时只含 description
func describedSchema(schema json.RawMessage, description string) (json.RawMessage, error) {
	if description == "" {
		return schema, nil
	}
	object := map[string]json.RawMessage{}
	if rawJSONConfigured(schema) {
		if err := json.Unmarshal(schema, &object); err != nil {
			return nil, err
		}
	}
	var own string
	if raw, ok := object["description"]; ok && json.Unmarshal(raw, &own) == nil && own != "" {
		description += "\n\n" + own
	}
	object["description"], _ = json.Marshal(description)
	return json.Marshal(object)
}

func systemSegments(text string) []string {
	if text == "" {
		return nil
	}
	return []string{text}
}

func normalizeStopSequences(values []string) []string {
	var normalized []string
	for _, value := range values {
		if value != "" {
			normalized = append(normalized, value)
		}
	}
	return normalized
}

func firstProviderModel(results []generationResult) string {
	for _, result := range results {
		if result.providerModel != "" {
			return result.providerModel
		}
	}
	return ""
}

func buildChatCompletion(id string, created int64, model string, results []generationResult, tools []openAITool, media mediaOutput) map[string]any {
	choices := make([]any, 0, len(results))
	response := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   model,
	}
	for index := range results {
		choices = append(choices, chatCompletionChoice(index, results[index], tools, media))
		if results[index].providerModel != "" && response["provider_model"] == nil {
			response["provider_model"] = results[index].providerModel
		}
	}
	response["choices"] = choices
	usage := choicesUsage(results)
	if usage != nil {
		response["usage"] = openAIUsage(usage)
	}
	response["service_tier"] = openAIResponseServiceTier(usage)
	return response
}

func chatCompletionChoice(index int, result generationResult, tools []openAITool, media mediaOutput) map[string]any {
	rendered, spans := renderedContent(result.events, media)
	content := any(rendered)
	if rendered == "" && len(result.toolCalls) > 0 {
		content = nil
	}
	message := map[string]any{"role": "assistant", "content": content}
	if result.reasoning.Len() > 0 {
		message["reasoning_content"] = result.reasoning.String()
	}
	if len(result.toolCalls) > 0 && legacyFunctionTools(tools) {
		message["function_call"] = legacyFunctionCall(result.toolCalls[0])
	} else if len(result.toolCalls) > 0 {
		calls := make([]map[string]any, 0, len(result.toolCalls))
		for _, call := range result.toolCalls {
			calls = append(calls, openAIToolCallItem(call, tools))
		}
		message["tool_calls"] = calls
	}
	if len(result.citations) > 0 {
		message["annotations"] = openAICitations(result.citations, rendered, spans)
	}
	choice := map[string]any{
		"index":         index,
		"message":       message,
		"logprobs":      nil,
		"finish_reason": chatFinishReason(result, tools),
	}
	if providerReason := providerFinishReason(result.finishReason); providerReason != "" {
		choice["provider_finish_reason"] = providerReason
	}
	return choice
}

func (s *server) streamChatCompletion(w http.ResponseWriter, r *http.Request, request chatRequest, id string, created int64, choices *chatChoices, media mediaOutput) {
	stream, err := openStream(w, sseHeartbeat)
	defer stream.stop()
	if err != nil {
		return
	}
	w = stream
	provider := choices.firstModel
	if provider == "" && len(choices.streams) > 0 && choices.streams[0].hasFirst {
		provider = choices.streams[0].first.ProviderModel
	}
	if provider == "" && AccessLogModelGroup(r.Context()) != "" && len(choices.streams) > 0 {
		waited, waitErr := waitFirstModelEvent(r.Context(), choices.streams[0])
		if waitErr != nil {
			choices.fail(waitErr)
			choices.settle(r.Context())
			if shouldWriteRequestError(r, waitErr) {
				writeOpenAISSEError(w, waitErr)
			}
			return
		}
		choices.streams[0] = waited
		provider = waited.first.ProviderModel
	}
	streamModel := responseModel(r.Context(), request.Model, provider)
	writer := newChatStreamWriter(w, id, created, streamModel, request.StreamOptions.IncludeUsage)
	for index := range choices.streams {
		if err := writer.write(index, map[string]any{"role": "assistant", "content": ""}, nil); err != nil {
			return
		}
	}
	format, _, _ := request.audioOutput()
	streamed := format == ""
	results, err := choices.run(func(index int, stream eventStream) (generationResult, error) {
		audioID := ""
		if format != "" {
			audioID = newID("audio")
		}
		choice := &chatStreamChoice{server: s, tools: request.Tools, index: index, writer: writer, media: media, audioFormat: format, audioID: audioID}
		result, err := collectStreamEvents(choices.ctx, stream, choice.emit, streamed)
		if err == nil {
			err = choice.finishAudio(result)
		}
		if err != nil {
			return result, err
		}
		if len(result.citations) > 0 {
			var rendered string
			var spans []textSpan
			if streamed {
				rendered, spans = choice.rendered.text.String(), choice.rendered.spans
			} else {
				rendered, spans = renderedContent(result.events, media)
			}
			_ = writer.write(index, map[string]any{"annotations": openAICitations(result.citations, rendered, spans)}, nil)
		}
		finish := chatFinishReason(result, request.Tools)
		finalDelta := map[string]any{}
		if providerReason := providerFinishReason(result.finishReason); providerReason != "" {
			finalDelta["provider_finish_reason"] = providerReason
		}
		return result, writer.write(index, finalDelta, &finish)
	})
	if err != nil {
		choices.settle(r.Context())
		if shouldWriteRequestError(r, err) {
			writeOpenAISSEError(w, err)
		}
		return
	}
	choices.record(r.Context(), results)
	if usage := choicesUsage(results); request.StreamOptions.IncludeUsage && usage != nil {
		chunk := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   streamModel,
			"choices": []any{},
			"usage":   openAIUsage(usage),
		}
		if err := writeSSE(w, "", officialOrder("chat", chunk)); err != nil {
			return
		}
	}
	_ = writeSSEText(w, "[DONE]")
}

// chatStreamWriter 预编码 Chat SSE 帧不变前后缀并复用帧缓冲，供多 choice 并发写出增量帧
// 约束：mu 串行化对 w 的写出并保护 scratch 复用；prefix、suffix 与其余字段初始化后只读
type chatStreamWriter struct {
	mu           sync.Mutex
	w            http.ResponseWriter
	id           string
	created      int64
	model        string
	includeUsage bool
	prefix       []byte
	suffix       []byte
	scratch      []byte
}

func newChatStreamWriter(w http.ResponseWriter, id string, created int64, model string, includeUsage bool) *chatStreamWriter {
	prefix := make([]byte, 0, 128+len(id)+len(model))
	prefix = append(prefix, `data: {"id":`...)
	prefix = appendJSONString(prefix, id)
	prefix = strconv.AppendInt(append(prefix, `,"object":"chat.completion.chunk","created":`...), created, 10)
	prefix = appendJSONString(append(prefix, `,"model":`...), model)
	prefix = append(prefix, `,"choices":[{"index":`...)
	suffix := []byte("},\"finish_reason\":null}]}\n\n")
	if includeUsage {
		suffix = []byte("},\"finish_reason\":null}],\"usage\":null}\n\n")
	}
	return &chatStreamWriter{
		w: w, id: id, created: created, model: model, includeUsage: includeUsage,
		prefix: prefix, suffix: suffix, scratch: make([]byte, 0, 512),
	}
}

func (cw *chatStreamWriter) writeDelta(index int, field, value string) error {
	cw.mu.Lock()
	defer cw.mu.Unlock()
	buf := append(cw.scratch[:0], cw.prefix...)
	buf = strconv.AppendInt(buf, int64(index), 10)
	buf = append(buf, `,"delta":{"`...)
	buf = append(buf, field...)
	buf = append(buf, `":`...)
	buf = appendJSONString(buf, value)
	buf = append(buf, cw.suffix...)
	cw.scratch = buf
	return writeSSEFrame(cw.w, buf)
}

func (cw *chatStreamWriter) write(index int, delta map[string]any, finish *string) error {
	cw.mu.Lock()
	defer cw.mu.Unlock()
	return writeChatChunk(cw.w, cw.id, cw.created, cw.model, index, delta, finish, cw.includeUsage)
}

type chatStreamChoice struct {
	server     *server
	tools      []openAITool
	index      int
	writer     *chatStreamWriter
	toolIndex  int
	hasOutput  bool
	endsWithNL bool
	media      mediaOutput
	// audioFormat 是音频输出的编码格式，pcm 逐块输出，其他格式在结束时整段输出，正文作为 transcript 输出
	audioFormat string
	audioID     string
	audio       []aistudio.Blob
	rendered    chatContent
}

// finishAudio 输出缓存的整段音频，或在逐块输出的 PCM 之后补充过期时间
func (choice *chatStreamChoice) finishAudio(result generationResult) error {
	if choice.audioFormat == "" || len(result.media) == 0 {
		return nil
	}
	if err := choice.server.rememberChatAudio(choice.audioID, result.media, result.text.String()); err != nil {
		return err
	}
	audio := map[string]any{"id": choice.audioID, "expires_at": time.Now().Add(chatAudioTTL).Unix()}
	if len(choice.audio) > 0 {
		message, err := chatAudioMessage(choice.audioID, choice.audio, choice.audioFormat, "")
		if err != nil {
			return err
		}
		delete(message, "transcript")
		audio = message
	}
	return choice.writer.write(choice.index, map[string]any{"audio": audio}, nil)
}

func (choice *chatStreamChoice) emit(event aistudio.Event) error {
	switch event.Kind {
	case aistudio.EventText:
		if choice.audioFormat != "" {
			return choice.writer.write(choice.index, map[string]any{"audio": map[string]any{"id": choice.audioID, "transcript": event.Text}}, nil)
		}
		choice.rendered.add(event, choice.media)
		if len(event.Text) > 0 {
			choice.hasOutput = true
			choice.endsWithNL = event.Text[len(event.Text)-1] == '\n'
		}
		return choice.writer.writeDelta(choice.index, "content", event.Text)
	case aistudio.EventReasoning:
		if event.Text == "" {
			return nil
		}
		return choice.writer.writeDelta(choice.index, "reasoning_content", event.Text)
	case aistudio.EventToolCall:
		call := event.FunctionCall
		choice.server.thoughtSignatures.Remember([]aistudio.FunctionCall{*call})
		if legacyFunctionTools(choice.tools) {
			return choice.writer.write(choice.index, map[string]any{"function_call": legacyFunctionCall(*call)}, nil)
		}
		toolCall := openAIToolCallItem(*call, choice.tools)
		toolCall["index"] = choice.toolIndex
		choice.toolIndex++
		return choice.writer.write(choice.index, map[string]any{"tool_calls": []any{toolCall}}, nil)
	case aistudio.EventMedia, aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult:
		if choice.audioFormat != "" && audioEvent(event) {
			if choice.audioFormat != "pcm" {
				choice.audio = append(choice.audio, *event.InlineData)
				return nil
			}
			data, _, err := encodeSpeechResponse(*event.InlineData, "pcm")
			if err != nil {
				return err
			}
			return choice.writer.write(choice.index, map[string]any{"audio": map[string]any{"id": choice.audioID, "data": base64.StdEncoding.EncodeToString(data)}}, nil)
		}
		var piece string
		if choice.audioFormat == "" {
			piece = choice.rendered.add(event, choice.media)
		} else {
			switch event.Kind {
			case aistudio.EventMedia:
				piece = choice.media.markdown(event.Part)
			case aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult:
				if piece = renderCodeExecution(event); piece != "" {
					piece += "\n"
				}
			}
			if piece != "" && choice.hasOutput && !choice.endsWithNL {
				piece = "\n" + piece
			}
		}
		if piece == "" {
			return nil
		}
		choice.hasOutput = true
		choice.endsWithNL = piece[len(piece)-1] == '\n'
		if event.InlineData != nil {
			if err := choice.media.save(*event.InlineData); err != nil {
				return err
			}
		}
		return choice.writer.writeDelta(choice.index, "content", piece)
	}
	return nil
}

func writeChatChunk(w http.ResponseWriter, id string, created int64, model string, index int, delta map[string]any, finish *string, includeUsage bool) error {
	choice := map[string]any{
		"index":         index,
		"delta":         delta,
		"finish_reason": finish,
	}
	if providerReason, ok := delta["provider_finish_reason"]; ok {
		delete(delta, "provider_finish_reason")
		choice["provider_finish_reason"] = providerReason
	}
	chunk := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{choice},
	}
	if includeUsage {
		chunk["usage"] = nil
	}
	return writeSSE(w, "", officialOrder("chat", chunk))
}

func openAIFinishReason(reason string, hasTools bool) string {
	switch reason {
	case "max_tokens", "continuation":
		return "length"
	case "stop_sequence":
		return "stop"
	default:
		if contentFilterFinishReason(reason) {
			return "content_filter"
		}
		if hasTools {
			return "tool_calls"
		}
		return "stop"
	}
}

// chatFinishReason 返回 choice 的 finish_reason，旧式函数调用为 function_call
func chatFinishReason(result generationResult, tools []openAITool) string {
	finish := openAIFinishReason(result.finishReason, len(result.toolCalls) > 0)
	if finish == "tool_calls" && legacyFunctionTools(tools) {
		return "function_call"
	}
	return finish
}

func legacyFunctionTools(tools []openAITool) bool {
	return slices.ContainsFunc(tools, func(tool openAITool) bool { return tool.legacy })
}

func legacyFunctionCall(call aistudio.FunctionCall) map[string]any {
	return map[string]any{"name": call.Name, "arguments": string(call.Arguments)}
}

// contentFilterFinishReason 判断结束原因是否带有 provider_ 前缀（涵盖 Playground 未知数字编号与 Build 通道未入表命名原因）
// 这类上游未识别结束原因在 OpenAI 协议中按 content_filter 映射
func contentFilterFinishReason(reason string) bool {
	return strings.HasPrefix(reason, "provider_")
}

// openAIToolCallItem 把函数调用投影为 Chat tool_calls 项，custom 工具使用 custom 形状
func openAIToolCallItem(call aistudio.FunctionCall, tools []openAITool) map[string]any {
	item := map[string]any{"id": call.ID, "type": "function"}
	if chatCustomTool(tools, call.Name) {
		item["type"] = "custom"
		item["custom"] = map[string]any{"name": call.Name, "input": customToolInput(call.Arguments)}
	} else {
		item["function"] = map[string]any{"name": call.Name, "arguments": string(call.Arguments)}
	}
	if call.ThoughtSignature != "" {
		item["extra_content"] = map[string]any{"google": map[string]string{"thought_signature": call.ThoughtSignature}}
	}
	return item
}

// openAICitations 返回 Chat 消息的 url_citation 注释，下标为渲染后 content 中的字符位置
func openAICitations(citations []aistudio.Citation, content string, spans []textSpan) []map[string]any {
	output := make([]map[string]any, 0, len(citations))
	for _, citation := range citations {
		start, end, ok := 0, 0, citation.End == 0
		if citation.End > 0 {
			start, end, ok = spanCitation(content, spans, citation)
		}
		if !ok {
			continue
		}
		output = append(output, map[string]any{
			"type": "url_citation",
			"url_citation": map[string]any{
				"start_index": start,
				"end_index":   end,
				"title":       citation.Title,
				"url":         citation.URL,
			},
		})
	}
	return output
}

func openAIUsage(usage *aistudio.Usage) map[string]any {
	var details aistudio.UsageDetails
	if usage.Details != nil {
		details = *usage.Details
	}
	return map[string]any{
		"prompt_tokens":     inputTokens(usage),
		"completion_tokens": outputTokens(usage),
		"total_tokens":      usage.TotalTokens,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": usage.CachedTokens, "audio_tokens": modalityTokens(details.PromptTokensDetails, "AUDIO"),
		},
		"completion_tokens_details": map[string]any{
			"reasoning_tokens": usage.ReasoningTokens, "audio_tokens": modalityTokens(details.CandidatesTokensDetails, "AUDIO"),
			"accepted_prediction_tokens": 0, "rejected_prediction_tokens": 0,
		},
	}
}

func modalityTokens(counts []aistudio.ModalityTokenCount, modality string) int64 {
	var total int64
	for _, count := range counts {
		if count.Modality == modality {
			total += count.TokenCount
		}
	}
	return total
}

// renderedContent 返回 Chat 消息正文与其中各段连续正文的位置：正文原样拼接，媒体与代码执行渲染为 Markdown
func renderedContent(events []aistudio.Event, media mediaOutput) (string, []textSpan) {
	var content chatContent
	for _, event := range events {
		content.add(event, media)
	}
	return content.text.String(), content.spans
}

// chatContent 累积 Chat 正文与正文片段的来源位置，媒体与代码执行结果另起一行
type chatContent struct {
	text   strings.Builder
	spans  []textSpan
	source int
	joined bool
}

func (content *chatContent) add(event aistudio.Event, media mediaOutput) string {
	var piece string
	switch event.Kind {
	case aistudio.EventText:
		if content.joined {
			content.spans[len(content.spans)-1].length += len(event.Text)
		} else {
			content.spans = append(content.spans, textSpan{source: content.source, output: content.text.Len(), length: len(event.Text)})
			content.joined = true
		}
		content.source += len(event.Text)
		content.text.WriteString(event.Text)
		return event.Text
	case aistudio.EventMedia:
		piece = media.markdown(event.Part)
	case aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult:
		if piece = renderCodeExecution(event); piece != "" {
			piece += "\n"
		}
	}
	if piece == "" {
		return ""
	}
	content.joined = false
	if content.text.Len() > 0 && !strings.HasSuffix(content.text.String(), "\n") {
		piece = "\n" + piece
	}
	content.text.WriteString(piece)
	return piece
}
