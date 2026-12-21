package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

type anthropicRequest struct {
	Model         string             `json:"model"`
	Messages      []anthropicMessage `json:"messages"`
	System        json.RawMessage    `json:"system"`
	MaxTokens     *int64             `json:"max_tokens"`
	StopSequences []string           `json:"stop_sequences"`
	Stream        bool               `json:"stream"`
	Temperature   *float64           `json:"temperature"`
	TopP          *float64           `json:"top_p"`
	TopK          *int               `json:"top_k"`
	Tools         []anthropicTool    `json:"tools"`
	ToolChoice    json.RawMessage    `json:"tool_choice"`
	Thinking      *struct {
		Type         string `json:"type"`
		BudgetTokens *int64 `json:"budget_tokens"`
		Display      string `json:"display"`
	} `json:"thinking"`
	OutputConfig *struct {
		Effort string                 `json:"effort"`
		Format *anthropicOutputFormat `json:"format"`
	} `json:"output_config"`
	OutputFormat      *anthropicOutputFormat      `json:"output_format"`
	MCPServers        []anthropicMCPServer        `json:"mcp_servers"`
	ContextManagement *anthropicContextManagement `json:"context_management"`
}

// anthropicMCPServer 是 mcp_servers 中由服务端连接的 MCP 服务器
type anthropicMCPServer struct {
	Type               string `json:"type"`
	URL                string `json:"url"`
	Name               string `json:"name"`
	AuthorizationToken string `json:"authorization_token"`
	ToolConfiguration  *struct {
		Enabled      *bool    `json:"enabled"`
		AllowedTools []string `json:"allowed_tools"`
	} `json:"tool_configuration"`
}

// anthropicOutputFormat 为 output_config.format 与 beta output_format 的结构化输出格式
type anthropicOutputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema"`
}

func (request anthropicRequest) thinkingOmitted() bool {
	return request.Thinking != nil && request.Thinking.Display == "omitted"
}

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	// OutputConfig 是对话中途 system 消息改变的输出设置，effort 作用于之后的轮次
	OutputConfig *struct {
		Effort string `json:"effort"`
	} `json:"output_config"`
}

type anthropicTool struct {
	Type            string          `json:"type"`
	Name            string          `json:"name"`
	Description     string          `json:"description"`
	InputSchema     json.RawMessage `json:"input_schema"`
	UserLocation    json.RawMessage `json:"user_location"`
	AllowedDomains  json.RawMessage `json:"allowed_domains"`
	BlockedDomains  json.RawMessage `json:"blocked_domains"`
	Strict          json.RawMessage `json:"strict"`
	MCPServerName   json.RawMessage `json:"mcp_server_name"`
	DefaultConfig   json.RawMessage `json:"default_config"`
	Configs         json.RawMessage `json:"configs"`
	DisplayWidthPx  json.RawMessage `json:"display_width_px"`
	DisplayHeightPx json.RawMessage `json:"display_height_px"`
	EnableZoom      json.RawMessage `json:"enable_zoom"`
}

type anthropicContentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
}

func (s *server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	var request anthropicRequest
	if err := decodeJSON(r, &request); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if request.Model == "" {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	messageID := newID("msg")
	request.Messages = anthropicCompactedMessages(request.Messages)
	contextResult, err := s.applyAnthropicContextEdits(&request)
	if err == nil {
		err = s.decodeAnthropicSearchHistory(&request)
	}
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	generateRequest, err := request.toGenerateRequest(messageID)
	request.Messages, request.System = nil, nil
	if err == nil {
		generateRequest, err = s.resolveMCPTools(r.Context(), generateRequest)
	}
	if err == nil {
		err = inlineRemoteMedia(r.Context(), generateRequest.Contents)
	}
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	declaredSearch := generateRequest.Tools.GoogleSearch != nil || slices.Contains(generateRequest.Tools.Google, "google_search")
	generateRequest = s.prepareSearch(generateRequest)
	generateRequest.Unary = !request.Stream || s.responseModes().FakeStream
	media := s.mediaOutputFor(r)
	if !request.Stream {
		var stopKeepalive func()
		w, stopKeepalive = s.nonstreamKeepalive(w, r)
		defer stopKeepalive()
	}
	if contextResult.compacting {
		if contextResult.compaction, err = s.compactAnthropic(r.Context(), request, &generateRequest); err != nil {
			if shouldWriteRequestError(r, err) {
				writeAnthropicRequestError(w, err)
			}
			return
		}
	}
	if contextResult.compaction != nil && contextResult.compaction.pause {
		s.writeAnthropicCompactionPause(w, request, messageID, contextResult)
		return
	}
	if request.MaxTokens != nil && *request.MaxTokens == 0 {
		s.writeAnthropicPrefill(w, r, request, messageID, generateRequest, contextResult)
		return
	}
	var estimate <-chan int64
	if request.Stream {
		estimate = aistudio.StartInputTokenEstimate(generateRequest)
	}
	events, err := s.generate(r.Context(), generateRequest)
	var startUsage *aistudio.Usage
	var stream eventStream
	if err == nil && request.Stream {
		stream, startUsage, err = awaitStreamStart(r.Context(), events)
	}
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeAnthropicRequestError(w, err)
		}
		return
	}
	if request.Stream {
		out, err := openStream(w, anthropicHeartbeat)
		defer out.stop()
		if err != nil {
			return
		}
		if !stream.hasFirst && AccessLogModelGroup(r.Context()) != "" {
			var waitErr error
			stream, waitErr = waitFirstModelEvent(r.Context(), stream)
			if waitErr != nil {
				if shouldWriteRequestError(r, waitErr) {
					writer := &anthropicStreamWriter{send: sseSender(out), sseOut: out, id: messageID, model: request.Model}
					_ = writer.error(waitErr)
				}
				return
			}
			if startUsage == nil {
				startUsage = stream.first.FrameUsage
			}
		}
		streamModel := request.Model
		if stream.hasFirst {
			streamModel = responseModel(r.Context(), request.Model, stream.first.ProviderModel)
		}
		writer := &anthropicStreamWriter{
			send: sseSender(out), sseOut: out, id: messageID, model: streamModel,
			inputTokens: <-estimate, startUsage: startUsage,
			searchKey: s.config.APIKeys(), omitted: request.thinkingOmitted(),
			media: media, context: contextResult, search: declaredSearch,
		}
		if err := writer.start(); err != nil {
			return
		}
		s.streamAnthropic(r, writer, stream)
		return
	}
	result, err := consumeEvents(r.Context(), events)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeAnthropicRequestError(w, err)
		}
		return
	}
	if err := media.saveEvents(result.events); err != nil {
		writeAnthropicRequestError(w, err)
		return
	}
	response := buildAnthropicResponse(messageID, responseModel(r.Context(), request.Model, result.providerModel), result, s.config.APIKeys(), request.thinkingOmitted(), media)
	contextResult.response(response, result.usage)
	writeJSON(w, http.StatusOK, officialOrder("anthropic", response))
}

// writeAnthropicCompactionPause 在 pause_after_compaction 时只返回 compaction 块，停止原因为 compaction
func (s *server) writeAnthropicCompactionPause(w http.ResponseWriter, request anthropicRequest, id string, contextResult anthropicContextResult) {
	result := generationResult{finishReason: "compaction", usage: &aistudio.Usage{}}
	if !request.Stream {
		response := buildAnthropicResponse(id, request.Model, result, s.config.APIKeys(), false, mediaOutput{})
		contextResult.response(response, result.usage)
		writeJSON(w, http.StatusOK, officialOrder("anthropic", response))
		return
	}
	if err := streamHeaders(w); err != nil {
		return
	}
	writer := &anthropicStreamWriter{send: sseSender(w), sseOut: w, id: id, model: request.Model, context: contextResult}
	if err := writer.start(); err != nil {
		return
	}
	_ = writer.finish(result)
}

// writeAnthropicPrefill 处理 max_tokens 为 0 的提示缓存预热请求
// 上游以 1 个输出 token 处理提示词，对外响应不含内容块，停止原因为 max_tokens
func (s *server) writeAnthropicPrefill(w http.ResponseWriter, r *http.Request, request anthropicRequest, id string, generateRequest aistudio.GenerateRequest, contextResult anthropicContextResult) {
	one := int64(1)
	generateRequest.Config.MaxOutputTokens = &one
	generateRequest.Unary = true
	events, err := s.generate(r.Context(), generateRequest)
	var generated generationResult
	if err == nil {
		generated, err = consumeEvents(r.Context(), events)
	}
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeAnthropicRequestError(w, err)
		}
		return
	}
	result := generationResult{finishReason: "max_tokens", usage: generated.usage}
	if !request.Stream {
		response := buildAnthropicResponse(id, request.Model, result, s.config.APIKeys(), false, mediaOutput{})
		contextResult.response(response, result.usage)
		writeJSON(w, http.StatusOK, officialOrder("anthropic", response))
		return
	}
	if err := streamHeaders(w); err != nil {
		return
	}
	writer := &anthropicStreamWriter{send: sseSender(w), sseOut: w, id: id, model: request.Model, context: contextResult}
	if result.usage != nil {
		writer.inputTokens = inputTokens(result.usage)
	}
	if err := writer.start(); err != nil {
		return
	}
	_ = writer.finish(result)
}

func (s *server) handleAnthropicCountTokens(w http.ResponseWriter, r *http.Request) {
	var request anthropicRequest
	if err := decodeJSON(r, &request); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if request.Model == "" {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	request.Messages = anthropicCompactedMessages(request.Messages)
	original := request
	contextResult, err := s.applyAnthropicContextEdits(&request)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	count, err := s.countAnthropicTokens(w, r, request)
	if err != nil {
		return
	}
	response := map[string]any{"input_tokens": count}
	if contextResult.requested {
		originalCount, err := s.countAnthropicTokens(w, r, original)
		if err != nil {
			return
		}
		response["context_management"] = map[string]int64{"original_input_tokens": originalCount}
	}
	writeJSON(w, http.StatusOK, officialOrder("anthropic", response))
}

// countAnthropicTokens 以上游 countTokens 计数请求的输入 token，失败时写出错误响应
func (s *server) countAnthropicTokens(w http.ResponseWriter, r *http.Request, request anthropicRequest) (int64, error) {
	request.Messages = slices.Clone(request.Messages)
	err := s.decodeAnthropicSearchHistory(&request)
	var generateRequest aistudio.GenerateRequest
	if err == nil {
		generateRequest, err = request.toGenerateRequest(newID("count"))
		request.Messages, request.System = nil, nil
	}
	if err == nil {
		generateRequest, err = s.resolveMCPTools(r.Context(), generateRequest)
	}
	if err == nil {
		err = inlineRemoteMedia(r.Context(), generateRequest.Contents)
	}
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return 0, err
	}
	generateRequest = s.prepareSearch(generateRequest)
	count, err := s.service.CountTokens(r.Context(), aistudio.TokenCountRequest{
		Model: generateRequest.Model, System: generateRequest.System, Contents: generateRequest.Contents,
		Tools: generateRequest.Tools,
	})
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeAnthropicRequestError(w, err)
		}
		return 0, err
	}
	return count.InputTokens, nil
}

func (request anthropicRequest) toGenerateRequest(id string) (aistudio.GenerateRequest, error) {
	if request.Thinking != nil {
		switch request.Thinking.Type {
		case "enabled":
			if request.Thinking.BudgetTokens == nil {
				return aistudio.GenerateRequest{}, fmt.Errorf("thinking.budget_tokens is required when thinking.type is enabled")
			}
		case "adaptive":
		case "disabled":
		default:
			return aistudio.GenerateRequest{}, fmt.Errorf("thinking.type must be enabled, adaptive or disabled")
		}
	}
	system, err := anthropicSystemText(request.System)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	contents := make([]aistudio.Content, 0, len(request.Messages))
	var reminders []aistudio.Part
	declared := request.Tools
	var known map[string]anthropicTool
	messageEffort := ""
	for _, message := range request.Messages {
		if hasJSONTokenHint(message.Content, []byte("tool_addition"), []byte("tool_removal")) {
			if known == nil {
				known = make(map[string]anthropicTool, len(request.Tools))
				for _, tool := range request.Tools {
					known[tool.Name] = tool
				}
			}
			message.Content, declared, err = anthropicToolChanges(message.Content, declared, known)
			if err != nil {
				return aistudio.GenerateRequest{}, fmt.Errorf("%s message: %w", message.Role, err)
			}
		}
		if message.Role == "system" {
			if message.OutputConfig != nil && message.OutputConfig.Effort != "" {
				messageEffort = message.OutputConfig.Effort
			}
			var text string
			text, err = anthropicSystemText(message.Content)
			if err != nil {
				return aistudio.GenerateRequest{}, fmt.Errorf("system message: %w", err)
			}
			if strings.TrimSpace(text) != "" {
				if len(contents) == 0 {
					if system != "" {
						system += "\n"
					}
					system += text
				} else {
					reminders = addSystemReminder(contents, reminders, text)
				}
			}
			continue
		}
		role, err := anthropicRole(message.Role)
		if err != nil {
			return aistudio.GenerateRequest{}, err
		}
		parts, err := anthropicParts(message.Content)
		if err != nil {
			return aistudio.GenerateRequest{}, fmt.Errorf("%s message: %w", message.Role, err)
		}
		if len(parts) == 0 {
			continue
		}
		contents, reminders = appendWithReminders(contents, aistudio.Content{Role: role, Parts: parts}, reminders)
	}
	if len(reminders) > 0 {
		contents = append(contents, aistudio.Content{Role: aistudio.RoleUser, Parts: reminders})
	}
	tools, err := mapAnthropicTools(declared, request.ToolChoice)
	if err != nil {
		return aistudio.GenerateRequest{}, err
	}
	if tools.MCPServers, err = anthropicMCPServers(request.MCPServers, declared); err != nil {
		return aistudio.GenerateRequest{}, err
	}
	tools.ToolConfig.ServerSideInvocations = len(tools.MCPServers) > 0 || slices.Contains(tools.Google, "google_search")
	config := aistudio.GenerationConfig{
		Temperature:     request.Temperature,
		TopP:            request.TopP,
		TopK:            request.TopK,
		MaxOutputTokens: request.MaxTokens,
		StopSequences:   normalizeStopSequences(request.StopSequences),
	}
	if request.Thinking != nil && request.Thinking.Type == "enabled" {
		config.ThinkingBudget = request.Thinking.BudgetTokens
	}
	if request.Thinking == nil || request.Thinking.Type == "disabled" {
		config.HideThinking = true
	}
	if request.Thinking != nil && request.Thinking.Type == "disabled" {
		config.ReasoningEffort = "none"
	}
	format := request.OutputFormat
	if request.OutputConfig != nil {
		if request.OutputConfig.Effort != "" && config.ReasoningEffort != "none" {
			config.ReasoningEffort = request.OutputConfig.Effort
		}
		if request.OutputConfig.Format != nil {
			format = request.OutputConfig.Format
		}
	}
	if messageEffort != "" && config.ReasoningEffort != "none" {
		config.ReasoningEffort = messageEffort
	}
	if format != nil {
		if format.Type != "json_schema" {
			return aistudio.GenerateRequest{}, fmt.Errorf("unsupported output format type %q", format.Type)
		}
		config.ResponseMIMEType, config.ResponseJSONSchema = "application/json", format.Schema
	}
	return aistudio.GenerateRequest{
		ID: id, Model: request.Model, System: systemSegments(system), Contents: contents, Config: config, Tools: tools,
	}, nil
}

func anthropicSystemText(raw json.RawMessage) (string, error) {
	if !rawJSONConfigured(raw) {
		return "", nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text, nil
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return "", fmt.Errorf("system must be a string or text block array")
	}
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type != "text" {
			return "", fmt.Errorf("unsupported system block type %q", block.Type)
		}
		if block.Text != "" {
			texts = append(texts, block.Text)
		}
	}
	return strings.Join(texts, "\n"), nil
}

// anthropicToolChange 表示 tool_addition 或 tool_removal 块中的单个工具项
// tool_definition 携带完整定义，tool_reference 与移除仅携带名称
type anthropicToolChange struct {
	Type       string        `json:"type"`
	Name       string        `json:"name"`
	Definition anthropicTool `json:"definition"`
}

// anthropicToolChanges 按消息中的 tool_addition 与 tool_removal 块更新工具列表并返回剩余内容块
// 块可通过 tool 指定单个工具或通过 tools 指定多个；tool_definition 记入 known，tool_reference 从 known 恢复，已声明工具不重复加入
func anthropicToolChanges(raw json.RawMessage, tools []anthropicTool, known map[string]anthropicTool) (json.RawMessage, []anthropicTool, error) {
	if !hasJSONTokenHint(raw, []byte("tool_addition"), []byte("tool_removal")) {
		return raw, tools, nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return raw, tools, nil
	}
	kept := make([]json.RawMessage, 0, len(blocks))
	for _, rawBlock := range blocks {
		var block struct {
			Type  string                `json:"type"`
			Tool  *anthropicToolChange  `json:"tool"`
			Tools []anthropicToolChange `json:"tools"`
		}
		if err := json.Unmarshal(rawBlock, &block); err != nil {
			return nil, nil, err
		}
		if block.Type != "tool_addition" && block.Type != "tool_removal" {
			kept = append(kept, rawBlock)
			continue
		}
		changes := block.Tools
		if block.Tool != nil {
			changes = append(changes, *block.Tool)
		}
		for _, change := range changes {
			if block.Type == "tool_removal" {
				tools = slices.DeleteFunc(slices.Clone(tools), func(tool anthropicTool) bool { return tool.Name == change.Name })
				continue
			}
			tool, ok := change.Definition, change.Type == "tool_definition"
			if ok {
				known[tool.Name] = tool
			} else if change.Type == "tool_reference" {
				tool, ok = known[change.Name]
			}
			if ok && !slices.ContainsFunc(tools, func(declared anthropicTool) bool { return declared.Name == tool.Name }) {
				tools = append(slices.Clip(tools), tool)
			}
		}
	}
	if len(kept) == len(blocks) {
		return raw, tools, nil
	}
	content, err := json.Marshal(kept)
	return content, tools, err
}

func anthropicRole(role string) (aistudio.Role, error) {
	switch role {
	case "user":
		return aistudio.RoleUser, nil
	case "assistant":
		return aistudio.RoleAssistant, nil
	default:
		return "", fmt.Errorf("unsupported message role %q", role)
	}
}

type anthropicPartBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Data      string          `json:"data"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Signature string          `json:"signature"`
	Source    jsonSlice       `json:"source"`
	Title     string          `json:"title"`
	Context   string          `json:"context"`
	FileID    string          `json:"file_id"`
}

// anthropicParts 转换消息块并保留工具调用的思考签名；块解码失败时先转换其前的块，再返回该块的解码错误
func anthropicParts(raw json.RawMessage) ([]aistudio.Part, error) {
	var text string
	if len(raw) == 0 || raw[0] != '[' {
		if err := json.Unmarshal(raw, &text); err == nil {
			if text == "" {
				return nil, nil
			}
			return []aistudio.Part{{Text: text}}, nil
		}
	}
	var blocks []anthropicPartBlock
	decodeErr := json.Unmarshal(raw, &blocks)
	if decodeErr != nil {
		var rawBlocks []json.RawMessage
		if err := json.Unmarshal(raw, &rawBlocks); err != nil {
			return nil, fmt.Errorf("content must be a string or block array")
		}
		blocks = make([]anthropicPartBlock, 0, len(rawBlocks))
		for _, rawBlock := range rawBlocks {
			var block anthropicPartBlock
			if decodeErr = json.Unmarshal(rawBlock, &block); decodeErr != nil {
				break
			}
			blocks = append(blocks, block)
		}
	}
	parts := make([]aistudio.Part, 0, len(blocks))
	pendingSignature := ""
	flushPendingSignature := func() {
		if pendingSignature == "" {
			return
		}
		parts = append(parts, aistudio.Part{ThoughtSignature: pendingSignature})
		pendingSignature = ""
	}
	for index := range blocks {
		block := blocks[index]
		blocks[index] = anthropicPartBlock{}
		switch block.Type {
		case "text":
			if block.Text == "" {
				continue
			}
			flushPendingSignature()
			parts = append(parts, aistudio.Part{Text: block.Text})
		case "thinking":
			flushPendingSignature()
			pendingSignature = block.Signature
		case "redacted_thinking":
			flushPendingSignature()
			if block.Data == "" {
				return nil, fmt.Errorf("redacted_thinking data is required")
			}
			pendingSignature = block.Data
		case "image", "document":
			flushPendingSignature()
			if !rawJSONConfigured(json.RawMessage(block.Source)) {
				return nil, fmt.Errorf("%s source is required", block.Type)
			}
			var source struct {
				Type      string          `json:"type"`
				MediaType string          `json:"media_type"`
				Data      jsonSlice       `json:"data"`
				URL       string          `json:"url"`
				FileID    string          `json:"file_id"`
				Content   json.RawMessage `json:"content"`
			}
			if err := json.Unmarshal(block.Source, &source); err != nil {
				return nil, fmt.Errorf("%s source: %w", block.Type, err)
			}
			block.Source = nil
			if block.Context != "" {
				parts = append(parts, aistudio.Part{Text: block.Context})
			}
			switch source.Type {
			case "base64":
				rawData, err := source.Data.stringBytes()
				source.Data = nil
				if err != nil {
					return nil, fmt.Errorf("%s source data: %w", block.Type, err)
				}
				data, err := decodeBase64Bytes(rawData)
				if err != nil {
					return nil, fmt.Errorf("%s source data: %w", block.Type, err)
				}
				if len(data) == 0 {
					return nil, fmt.Errorf("%s source data must not be empty", block.Type)
				}
				mediaType, data := normalizeImagePayload(attachmentMIME(source.MediaType, block.Title, data), data)
				parts = append(parts, aistudio.Part{InlineData: aistudio.NewBlob(mediaType, data), DisplayName: block.Title})
			case "url":
				if media, ok := aistudio.ExternalMediaForURL(source.URL); ok {
					parts = append(parts, aistudio.Part{ExternalMedia: media, DisplayName: block.Title})
				} else {
					if strings.TrimSpace(source.URL) == "" {
						return nil, fmt.Errorf("%s source URL is required", block.Type)
					}
					parts = append(parts, aistudio.Part{File: &aistudio.FileRef{ID: strings.TrimSpace(source.URL), MIME: source.MediaType}})
				}
			case "text":
				if source.Data.hasString() {
					var text string
					if err := json.Unmarshal(source.Data, &text); err != nil {
						return nil, fmt.Errorf("%s source: %w", block.Type, err)
					}
					if text != "" {
						parts = append(parts, aistudio.Part{Text: text})
					}
				}
			case "content":
				nested, err := anthropicParts(source.Content)
				if err != nil {
					return nil, fmt.Errorf("%s source content: %w", block.Type, err)
				}
				parts = append(parts, nested...)
			case "file":
				parts = append(parts, aistudio.Part{File: &aistudio.FileRef{ID: source.FileID}})
			default:
				return nil, fmt.Errorf("unsupported source type %q", source.Type)
			}
		case "tool_use":
			input := block.Input
			if len(input) == 0 {
				input = json.RawMessage(`{}`)
			}
			parts = append(parts, aistudio.Part{FunctionCall: &aistudio.FunctionCall{
				ID: block.ID, Name: block.Name, Arguments: input, ThoughtSignature: pendingSignature,
			}})
			pendingSignature = ""
		case "tool_result":
			flushPendingSignature()
			content, media, err := functionResultParts(block.Content, block.IsError, anthropicParts)
			if err != nil {
				return nil, fmt.Errorf("tool_result: %w", err)
			}
			parts = append(parts, aistudio.Part{FunctionResult: &aistudio.FunctionResult{
				ID: block.ToolUseID, Content: content,
			}})
			parts = append(parts, media...)
		case "search_result":
			flushPendingSignature()
			var source string
			_ = json.Unmarshal(block.Source, &source)
			nested, err := anthropicParts(block.Content)
			if err != nil {
				return nil, fmt.Errorf("search_result content: %w", err)
			}
			parts = append(parts, aistudio.Part{Text: "Search result: " + block.Title + "\n" + source})
			parts = append(parts, nested...)
		case "server_tool_use", "mcp_tool_use":
			if block.Type == "server_tool_use" && block.Name == "code_execution" {
				var input struct {
					Code string `json:"code"`
				}
				if err := json.Unmarshal(block.Input, &input); err != nil {
					return nil, fmt.Errorf("server_tool_use input: %w", err)
				}
				parts = append(parts, aistudio.Part{ExecutableCode: &aistudio.ExecutableCode{
					ID: strings.TrimPrefix(block.ID, "srvtoolu_"), Language: "PYTHON", Code: input.Code,
				}, ThoughtSignature: pendingSignature})
				pendingSignature = ""
				continue
			}
			flushPendingSignature()
			parts = append(parts, aistudio.Part{Text: "Server tool call " + block.Name + ": " + string(block.Input)})
		case "web_fetch_tool_result":
			flushPendingSignature()
			var result struct {
				URL       string          `json:"url"`
				ErrorCode string          `json:"error_code"`
				Content   json.RawMessage `json:"content"`
			}
			if err := json.Unmarshal(block.Content, &result); err != nil {
				return nil, fmt.Errorf("web_fetch_tool_result content: %w", err)
			}
			if result.ErrorCode != "" {
				parts = append(parts, aistudio.Part{Text: "Web fetch failed: " + result.ErrorCode})
			} else {
				document, err := anthropicParts(json.RawMessage("[" + string(result.Content) + "]"))
				if err != nil {
					return nil, fmt.Errorf("web_fetch_tool_result content: %w", err)
				}
				parts = append(parts, aistudio.Part{Text: "Web fetch: " + result.URL})
				parts = append(parts, document...)
			}
		case "code_execution_tool_result":
			var content struct {
				Type       string `json:"type"`
				Stdout     string `json:"stdout"`
				Stderr     string `json:"stderr"`
				ReturnCode int    `json:"return_code"`
				ErrorCode  string `json:"error_code"`
			}
			if err := json.Unmarshal(block.Content, &content); err != nil {
				return nil, fmt.Errorf("code_execution_tool_result content: %w", err)
			}
			result := &aistudio.CodeExecutionResult{ID: strings.TrimPrefix(block.ToolUseID, "srvtoolu_"), Outcome: "OUTCOME_OK", Output: content.Stdout}
			switch {
			case content.Type == "code_execution_tool_result_error" && content.ErrorCode == "execution_time_exceeded":
				result.Outcome, result.Output = "OUTCOME_DEADLINE_EXCEEDED", ""
			case content.Type == "code_execution_tool_result_error":
				result.Outcome, result.Output = "OUTCOME_FAILED", content.ErrorCode
			case content.ReturnCode != 0:
				result.Outcome, result.Output = "OUTCOME_FAILED", content.Stderr+content.Stdout
			}
			parts = append(parts, aistudio.Part{CodeExecutionResult: result, ThoughtSignature: pendingSignature})
			pendingSignature = ""
		case "bash_code_execution_tool_result", "text_editor_code_execution_tool_result", "tool_search_tool_result", "advisor_tool_result", "mcp_tool_result":
			flushPendingSignature()
			parts = append(parts, aistudio.Part{Text: "Server tool result " + block.Type + ": " + string(block.Content)})
		case "container_upload":
			flushPendingSignature()
			parts = append(parts, aistudio.Part{File: &aistudio.FileRef{ID: block.FileID}})
		default:
			return nil, fmt.Errorf("unsupported content block type %q", block.Type)
		}
	}
	if decodeErr != nil {
		return nil, decodeErr
	}
	flushPendingSignature()
	return parts, nil
}

func mapAnthropicTools(tools []anthropicTool, choice json.RawMessage) (aistudio.Tools, error) {
	config, err := anthropicToolChoice(choice)
	if err != nil {
		return aistudio.Tools{}, err
	}
	var mapped aistudio.Tools
	// chosen 是 tool_choice 指定的 server tool 对应的 Google 工具
	chosen := ""
	server := func(tool anthropicTool, google string) {
		mapped.Google = appendUnique(mapped.Google, google)
		if len(config.AllowedFunctionNames) == 1 && config.AllowedFunctionNames[0] == tool.Name {
			chosen = google
		}
	}
	for _, tool := range tools {
		typeName := strings.ToLower(tool.Type)
		switch {
		case strings.HasPrefix(typeName, "web_search_"):
			if err := validateAnthropicServerTool(tool, "web_search"); err != nil {
				return aistudio.Tools{}, err
			}
			search, err := mapSearchOptions("", tool.UserLocation, nil)
			if err != nil {
				return aistudio.Tools{}, err
			}
			if search.AllowedDomains, err = anthropicDomains(tool.AllowedDomains); err != nil {
				return aistudio.Tools{}, fmt.Errorf("web_search allowed_domains: %w", err)
			}
			if search.BlockedDomains, err = anthropicDomains(tool.BlockedDomains); err != nil {
				return aistudio.Tools{}, fmt.Errorf("web_search blocked_domains: %w", err)
			}
			mapped.GoogleSearch = search
			server(tool, "google_search")
		case typeName == "image_search":
			if err := validateAnthropicServerTool(tool, "image_search"); err != nil {
				return aistudio.Tools{}, err
			}
			server(tool, "image_search")
		case strings.HasPrefix(typeName, "web_fetch_"):
			if err := validateAnthropicServerTool(tool, "web_fetch"); err != nil {
				return aistudio.Tools{}, err
			}
			var fetch aistudio.URLContextOptions
			var err error
			if fetch.AllowedDomains, err = anthropicDomains(tool.AllowedDomains); err != nil {
				return aistudio.Tools{}, fmt.Errorf("web_fetch allowed_domains: %w", err)
			}
			if fetch.BlockedDomains, err = anthropicDomains(tool.BlockedDomains); err != nil {
				return aistudio.Tools{}, fmt.Errorf("web_fetch blocked_domains: %w", err)
			}
			if len(fetch.AllowedDomains) > 0 || len(fetch.BlockedDomains) > 0 {
				mapped.URLContext = &fetch
			}
			server(tool, "url_context")
		case strings.HasPrefix(typeName, "code_execution_"):
			if err := validateAnthropicServerTool(tool, "code_execution"); err != nil {
				return aistudio.Tools{}, err
			}
			server(tool, "code_execution")
		case strings.HasPrefix(typeName, "tool_search_tool_"), strings.HasPrefix(typeName, "advisor_"), strings.Contains(typeName, "toolset"):
		case strings.HasPrefix(typeName, "bash_"), strings.HasPrefix(typeName, "text_editor_"), strings.HasPrefix(typeName, "memory_"), strings.HasPrefix(typeName, "computer_"):
			declaration, err := anthropicClientTool(tool, typeName)
			if err != nil {
				return aistudio.Tools{}, err
			}
			mapped.Functions = append(mapped.Functions, declaration)
		case typeName == "url_context":
			if err := validateAnthropicServerTool(tool, "url_context"); err != nil {
				return aistudio.Tools{}, err
			}
			server(tool, "url_context")
		case typeName == "google_maps":
			if err := validateAnthropicServerTool(tool, "google_maps"); err != nil {
				return aistudio.Tools{}, err
			}
			server(tool, "google_maps")
		case typeName == "", typeName == "custom":
			if tool.Name == "" {
				return aistudio.Tools{}, fmt.Errorf("tool name is required")
			}
			var strict bool
			if raw := tool.Strict; rawJSONConfigured(raw) {
				if err := json.Unmarshal(raw, &strict); err != nil {
					return aistudio.Tools{}, fmt.Errorf("tool strict must be a boolean")
				}
			}
			parameters := tool.InputSchema
			if len(parameters) == 0 {
				parameters = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			mapped.Functions = append(mapped.Functions, aistudio.FunctionDeclaration{
				Name: tool.Name, Description: tool.Description, Parameters: parameters, Strict: strict,
			})
		default:
			return aistudio.Tools{}, fmt.Errorf("unsupported tool type %q", tool.Type)
		}
	}
	if chosen != "" {
		config.AllowedFunctionNames, mapped.Functions, mapped.Google = nil, nil, []string{chosen}
		if chosen != "google_search" {
			mapped.GoogleSearch = nil
		}
		if chosen != "url_context" {
			mapped.URLContext = nil
		}
	}
	mapped.ToolConfig = config
	return mapped, nil
}

// anthropicMCPServers 将 mcp_servers 映射为上游直连的 MCP 服务器列表
// authorization_token 写为 Bearer 授权头
// 被 mcp_toolset 引用的服务器按 default_config 与 configs 过滤工具，其余按 tool_configuration 处理
func anthropicMCPServers(servers []anthropicMCPServer, tools []anthropicTool) ([]aistudio.MCPServer, error) {
	type toolConfig struct {
		Enabled *bool `json:"enabled"`
	}
	var toolsets map[string]anthropicTool
	for _, tool := range tools {
		if tool.Type != "mcp_toolset" {
			continue
		}
		var name string
		if err := json.Unmarshal(tool.MCPServerName, &name); err != nil || name == "" {
			return nil, fmt.Errorf("mcp_toolset requires mcp_server_name")
		}
		if !slices.ContainsFunc(servers, func(server anthropicMCPServer) bool { return server.Name == name }) {
			return nil, fmt.Errorf("mcp_toolset references unknown MCP server %q", name)
		}
		if toolsets == nil {
			toolsets = make(map[string]anthropicTool)
		}
		toolsets[name] = tool
	}
	if len(servers) == 0 {
		return nil, nil
	}
	mapped := make([]aistudio.MCPServer, 0, len(servers))
	for _, server := range servers {
		if server.Type != "url" || server.Name == "" || server.URL == "" {
			return nil, fmt.Errorf("mcp_servers entries require type url, name and url")
		}
		entry := aistudio.MCPServer{Name: server.Name, URL: server.URL}
		if server.AuthorizationToken != "" {
			entry.Headers = map[string]string{"Authorization": "Bearer " + server.AuthorizationToken}
		}
		if toolset, ok := toolsets[server.Name]; ok {
			var defaults toolConfig
			var configs map[string]toolConfig
			if rawJSONConfigured(toolset.DefaultConfig) {
				if err := json.Unmarshal(toolset.DefaultConfig, &defaults); err != nil {
					return nil, fmt.Errorf("mcp_toolset default_config: %w", err)
				}
			}
			if rawJSONConfigured(toolset.Configs) {
				if err := json.Unmarshal(toolset.Configs, &configs); err != nil {
					return nil, fmt.Errorf("mcp_toolset configs: %w", err)
				}
			}
			enabled := defaults.Enabled == nil || *defaults.Enabled
			for name, config := range configs {
				switch {
				case config.Enabled == nil || *config.Enabled == enabled:
				case enabled:
					entry.DisabledTools = append(entry.DisabledTools, name)
				default:
					entry.AllowedTools = append(entry.AllowedTools, name)
				}
			}
			if !enabled && len(entry.AllowedTools) == 0 {
				continue
			}
			slices.Sort(entry.AllowedTools)
		} else if config := server.ToolConfiguration; config != nil {
			if config.Enabled != nil && !*config.Enabled {
				continue
			}
			entry.AllowedTools = config.AllowedTools
		}
		mapped = append(mapped, entry)
	}
	return mapped, nil
}

func validateAnthropicServerTool(tool anthropicTool, name string) error {
	if tool.Name != name {
		return fmt.Errorf("tool type %q requires name %q", tool.Type, name)
	}
	if tool.Description != "" || rawJSONConfigured(tool.InputSchema) {
		return fmt.Errorf("tool type %q does not accept description or input_schema", tool.Type)
	}
	return nil
}

func anthropicDomains(raw json.RawMessage) ([]string, error) {
	if !rawJSONConfigured(raw) {
		return nil, nil
	}
	var domains []string
	if err := json.Unmarshal(raw, &domains); err != nil {
		return nil, fmt.Errorf("must be an array of strings")
	}
	return domains, nil
}

// anthropicClientTool 将 Anthropic 定义的客户端工具映射为固定参数的函数声明
func anthropicClientTool(tool anthropicTool, typeName string) (aistudio.FunctionDeclaration, error) {
	if tool.Name == "" {
		return aistudio.FunctionDeclaration{}, fmt.Errorf("tool name is required")
	}
	declaration := aistudio.FunctionDeclaration{Name: tool.Name}
	switch {
	case strings.HasPrefix(typeName, "bash_"):
		declaration.Description = "Run a shell command in a persistent bash session. Set restart to true to restart the session."
		declaration.Parameters = json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"},"restart":{"type":"boolean"}}}`)
	case strings.HasPrefix(typeName, "text_editor_"):
		commands := `"view","create","str_replace","insert"`
		if typeName == "text_editor_20241022" || typeName == "text_editor_20250124" {
			commands += `,"undo_edit"`
		}
		declaration.Description = "View, create and edit text files. view reads a file or lists a directory, create writes file_text, str_replace replaces old_str with new_str, insert adds insert_text after insert_line."
		declaration.Parameters = json.RawMessage(`{"type":"object","properties":{"command":{"type":"string","enum":[` + commands + `]},"path":{"type":"string"},"file_text":{"type":"string"},"old_str":{"type":"string"},"new_str":{"type":"string"},"insert_line":{"type":"integer"},"insert_text":{"type":"string"},"view_range":{"type":"array","items":{"type":"integer"}}},"required":["command","path"]}`)
	case strings.HasPrefix(typeName, "computer_"):
		var width, height int64
		if json.Unmarshal(tool.DisplayWidthPx, &width) != nil || json.Unmarshal(tool.DisplayHeightPx, &height) != nil {
			return aistudio.FunctionDeclaration{}, fmt.Errorf("tool type %q requires integer display_width_px and display_height_px", tool.Type)
		}
		var zoom bool
		_ = json.Unmarshal(tool.EnableZoom, &zoom)
		declaration.Description, declaration.Parameters = anthropicComputerTool(typeName, width, height, zoom)
	default:
		declaration.Description = "Read and write persistent memory files in the /memories directory. view reads a file or lists a directory, create writes file_text, str_replace replaces old_str with new_str, insert adds insert_text after insert_line, delete removes path, rename moves old_path to new_path."
		declaration.Parameters = json.RawMessage(`{"type":"object","properties":{"command":{"type":"string","enum":["view","create","str_replace","insert","delete","rename"]},"path":{"type":"string"},"file_text":{"type":"string"},"old_str":{"type":"string"},"new_str":{"type":"string"},"insert_line":{"type":"integer"},"insert_text":{"type":"string"},"view_range":{"type":"array","items":{"type":"integer"}},"old_path":{"type":"string"},"new_path":{"type":"string"}},"required":["command"]}`)
	}
	return declaration, nil
}

// anthropicComputerTool 返回 computer 工具的函数说明与参数 Schema
// computer_20241022 仅含十个基础动作，后续版本追加点击坐标与修饰键、滚动、按住与等待；enable_zoom 为真时追加 zoom
func anthropicComputerTool(typeName string, width, height int64, zoom bool) (string, json.RawMessage) {
	actions := []string{"key", "type", "mouse_move", "left_click", "left_click_drag", "right_click", "middle_click", "double_click", "screenshot", "cursor_position"}
	point := map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "minItems": 2, "maxItems": 2}
	properties := map[string]any{"coordinate": point, "start_coordinate": point, "text": map[string]any{"type": "string"}}
	description := fmt.Sprintf("Use a mouse and keyboard to interact with a computer and take screenshots. The screen is %dx%d pixels; coordinate and start_coordinate are [x, y] pixel positions from the top-left corner. screenshot captures the screen, cursor_position reports the cursor position, mouse_move moves the cursor to coordinate, left_click_drag drags from start_coordinate to coordinate, type types text, key presses the key or key combination in text such as Return or ctrl+s.", width, height)
	if typeName == "computer_20241022" {
		description += " left_click, right_click, middle_click and double_click click at the current cursor position."
	} else {
		actions = append(actions, "triple_click", "left_mouse_down", "left_mouse_up", "scroll", "hold_key", "wait")
		properties["scroll_direction"] = map[string]any{"type": "string", "enum": []string{"up", "down", "left", "right"}}
		properties["scroll_amount"] = map[string]any{"type": "integer"}
		properties["duration"] = map[string]any{"type": "number"}
		properties["key"] = map[string]any{"type": "string"}
		description += " left_click, right_click, middle_click, double_click and triple_click click at coordinate or at the current cursor position while holding the modifier keys in key, left_mouse_down and left_mouse_up press and release the left button at the cursor, scroll turns the wheel scroll_amount clicks in scroll_direction at coordinate while holding the modifier keys in text, hold_key holds the key in text for duration seconds, wait pauses for duration seconds."
	}
	if zoom {
		actions = append(actions, "zoom")
		properties["region"] = map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "minItems": 4, "maxItems": 4}
		description += " zoom shows region [x0, y0, x1, y1] of the screen at full resolution."
	}
	properties["action"] = map[string]any{"type": "string", "enum": actions}
	parameters, _ := json.Marshal(map[string]any{"type": "object", "properties": properties, "required": []string{"action"}})
	return description, parameters
}

func anthropicToolChoice(raw json.RawMessage) (aistudio.ToolConfig, error) {
	if !rawJSONConfigured(raw) {
		return aistudio.ToolConfig{Mode: "auto"}, nil
	}
	var choice struct {
		Type            string `json:"type"`
		Name            string `json:"name"`
		DisableParallel *bool  `json:"disable_parallel_tool_use"`
	}
	if err := json.Unmarshal(raw, &choice); err != nil {
		return aistudio.ToolConfig{}, fmt.Errorf("invalid tool_choice: %w", err)
	}
	config := aistudio.ToolConfig{}
	if choice.DisableParallel != nil {
		parallel := !*choice.DisableParallel
		config.ParallelCalls = &parallel
	}
	switch choice.Type {
	case "auto":
		config.Mode = "auto"
	case "none":
		config.Mode = "none"
	case "any":
		config.Mode = "required"
	case "tool":
		if choice.Name == "" {
			return aistudio.ToolConfig{}, fmt.Errorf("tool_choice name is required")
		}
		config.Mode, config.AllowedFunctionNames = "required", []string{choice.Name}
	default:
		return aistudio.ToolConfig{}, fmt.Errorf("unsupported tool_choice type %q", choice.Type)
	}
	return config, nil
}

// messageStartUsage 返回 message_start 的用量：首个上游帧带输入 token 时取上游值，否则取本地估算
func (writer *anthropicStreamWriter) messageStartUsage() anthropicStartUsage {
	usage := anthropicStartUsage{InputTokens: writer.inputTokens, ServiceTier: "standard"}
	if start := writer.startUsage; start != nil && start.InputTokens > 0 {
		usage.InputTokens, usage.CacheReadInputTokens = inputTokens(start)-start.CachedTokens, start.CachedTokens
		usage.ServiceTier = anthropicServiceTier(start)
	}
	return usage
}

// anthropicServiceTier 返回 Usage.service_tier：上游用量报告 priority 时为 priority，其余为 standard
func anthropicServiceTier(usage *aistudio.Usage) string {
	if usage != nil && usage.Details != nil && strings.EqualFold(usage.Details.ServiceTier, "priority") {
		return "priority"
	}
	return "standard"
}

// buildAnthropicResponse 构造非流式 Message，内容块由流式状态机生成，omitted 时思考块不带正文
func buildAnthropicResponse(id string, model string, result generationResult, searchKey string, omitted bool, media mediaOutput) map[string]any {
	stopReason, stopSequence := anthropicStop(result.finishReason, len(result.toolCalls) > 0, result.stopSequence)
	blocks, searchCount, fetchCount := anthropicBlocks(result, omitted, media, searchKey)
	response := map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       blocks,
		"stop_reason":   stopReason,
		"stop_sequence": stopSequence,
		"stop_details":  nil,
		"container":     nil,
	}
	if result.providerModel != "" {
		response["provider_model"] = result.providerModel
	}
	if providerReason := providerFinishReason(result.finishReason); providerReason != "" {
		response["provider_finish_reason"] = providerReason
	}
	usage := anthropicUsage(&aistudio.Usage{})
	if result.usage != nil {
		usage = anthropicUsage(result.usage)
	}
	usage["cache_creation"] = map[string]any{"ephemeral_1h_input_tokens": 0, "ephemeral_5m_input_tokens": 0}
	usage["inference_geo"], usage["server_tool_use"], usage["service_tier"] = nil, nil, anthropicServiceTier(result.usage)
	if searchCount > 0 || fetchCount > 0 {
		usage["server_tool_use"] = map[string]int{"web_search_requests": searchCount, "web_fetch_requests": fetchCount}
	}
	response["usage"] = usage
	return response
}

// anthropicBlocks 用流式状态机生成非流式 Message 的内容块，返回内容块、搜索次数与网址读取次数
func anthropicBlocks(result generationResult, omitted bool, media mediaOutput, searchKey string) ([]map[string]any, int, int) {
	collected := anthropicBlockCollector{blocks: []map[string]any{}}
	writer := &anthropicStreamWriter{send: collected.collect, collector: &collected, searchKey: searchKey, omitted: omitted, media: media, search: true}
	for _, event := range result.events {
		_ = writer.live(event)
	}
	searchCount, _ := writer.finishContent(&result)
	return collected.blocks, searchCount, len(writer.fetched)
}

func sseSender(w http.ResponseWriter) func(string, any) error {
	return func(eventType string, payload any) error {
		if frame, ok := anthropicDelta(eventType, payload); ok {
			return writeSSEFrame(w, frame)
		}
		return writeSSE(w, eventType, officialOrder("anthropic", payload))
	}
}

// appendAnthropicDeltaFrame 将 text_delta 或 thinking_delta 拼装为 content_block_delta SSE 帧追加到 dst
func appendAnthropicDeltaFrame(dst []byte, index int, kind, field, value string) []byte {
	dst = append(dst, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":"...)
	dst = strconv.AppendInt(dst, int64(index), 10)
	dst = append(dst, `,"delta":{"type":"`...)
	dst = append(dst, kind...)
	dst = append(dst, `","`...)
	dst = append(dst, field...)
	dst = append(dst, `":`...)
	dst = appendJSONString(dst, value)
	return append(dst, "}}\n\n"...)
}

// anthropicDelta 为正文 text_delta 或思考 thinking_delta 直接拼装 content_block_delta SSE 帧
// 输出字节与按官方字段顺序编码的同一事件逐字节等价；其他事件返回 false
func anthropicDelta(eventType string, payload any) ([]byte, bool) {
	event, _ := payload.(map[string]any)
	delta, _ := event["delta"].(map[string]any)
	index, indexed := event["index"].(int)
	kind, _ := delta["type"].(string)
	field := ""
	switch kind {
	case "text_delta":
		field = "text"
	case "thinking_delta":
		field = "thinking"
	}
	value, valued := delta[field].(string)
	if eventType != "content_block_delta" || field == "" || len(event) != 3 || len(delta) != 2 || !indexed || !valued {
		return nil, false
	}
	return appendAnthropicDeltaFrame(make([]byte, 0, 128+len(value)), index, kind, field, value), true
}

// anthropicBlockCollector 把流式内容块事件累积为非流式 Message 的内容块
type anthropicBlockCollector struct {
	blocks    []map[string]any
	texts     map[int]*strings.Builder
	thinkings map[int]*strings.Builder
	inputBufs map[int]*strings.Builder
}

// cloneAnthropicBlock 深拷贝内容块；map[string]any 直接递归克隆，其余类型经 JSON 编解码转为动态映射
func cloneAnthropicBlock(value any) (map[string]any, error) {
	source, ok := value.(map[string]any)
	if !ok {
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		var block map[string]any
		if err := json.Unmarshal(encoded, &block); err != nil {
			return nil, err
		}
		return block, nil
	}
	return cloneBlockMap(source), nil
}

func cloneBlockMap(source map[string]any) map[string]any {
	if source == nil {
		return nil
	}
	out := make(map[string]any, len(source))
	for k, v := range source {
		out[k] = cloneBlockItem(v)
	}
	return out
}

func cloneBlockItem(value any) any {
	switch v := value.(type) {
	case map[string]any:
		return cloneBlockMap(v)
	case []any:
		if v == nil {
			return v
		}
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneBlockItem(item)
		}
		return out
	case []map[string]any:
		if v == nil {
			return v
		}
		out := make([]map[string]any, len(v))
		for i, item := range v {
			out[i] = cloneBlockMap(item)
		}
		return out
	default:
		return value
	}
}

func (collector *anthropicBlockCollector) appendDelta(index int, kind, text string) {
	switch kind {
	case "text_delta":
		if collector.texts == nil {
			collector.texts = make(map[int]*strings.Builder)
		}
		b := collector.texts[index]
		if b == nil {
			b = &strings.Builder{}
			if init, _ := collector.blocks[index]["text"].(string); init != "" {
				b.WriteString(init)
			}
			collector.texts[index] = b
		}
		b.WriteString(text)
	case "thinking_delta":
		if collector.thinkings == nil {
			collector.thinkings = make(map[int]*strings.Builder)
		}
		b := collector.thinkings[index]
		if b == nil {
			b = &strings.Builder{}
			if init, _ := collector.blocks[index]["thinking"].(string); init != "" {
				b.WriteString(init)
			}
			collector.thinkings[index] = b
		}
		b.WriteString(text)
	case "input_json_delta":
		if collector.inputBufs == nil {
			collector.inputBufs = make(map[int]*strings.Builder)
		}
		b := collector.inputBufs[index]
		if b == nil {
			b = &strings.Builder{}
			collector.inputBufs[index] = b
		}
		b.WriteString(text)
	}
}

func (collector *anthropicBlockCollector) collect(eventType string, payload any) error {
	event := payload.(map[string]any)
	index := event["index"].(int)
	switch eventType {
	case "content_block_start":
		block, err := cloneAnthropicBlock(event["content_block"])
		if err != nil {
			return err
		}
		collector.blocks = append(collector.blocks, block)
	case "content_block_delta":
		block := collector.blocks[index]
		delta := event["delta"].(map[string]any)
		switch delta["type"] {
		case "text_delta":
			collector.appendDelta(index, "text_delta", delta["text"].(string))
		case "thinking_delta":
			collector.appendDelta(index, "thinking_delta", delta["thinking"].(string))
		case "signature_delta":
			block["signature"] = delta["signature"]
		case "input_json_delta":
			collector.appendDelta(index, "input_json_delta", delta["partial_json"].(string))
		case "citations_delta":
			citations, _ := block["citations"].([]any)
			block["citations"] = append(citations, delta["citation"])
		}
	case "content_block_stop":
		if b := collector.texts[index]; b != nil {
			collector.blocks[index]["text"] = b.String()
			delete(collector.texts, index)
		}
		if b := collector.thinkings[index]; b != nil {
			collector.blocks[index]["thinking"] = b.String()
			delete(collector.thinkings, index)
		}
		if b := collector.inputBufs[index]; b != nil {
			if input := b.String(); input != "" {
				collector.blocks[index]["input"] = json.RawMessage(input)
			}
			delete(collector.inputBufs, index)
		}
	}
	return nil
}

func anthropicStop(reason string, hasTools bool, stopSequence string) (string, *string) {
	switch reason {
	case "max_tokens", "continuation":
		return "max_tokens", nil
	case "stop_sequence":
		return "stop_sequence", &stopSequence
	case "compaction":
		return "compaction", nil
	default:
		if contentFilterFinishReason(reason) {
			return "refusal", nil
		}
		if hasTools {
			return "tool_use", nil
		}
		return "end_turn", nil
	}
}

func anthropicUsage(usage *aistudio.Usage) map[string]any {
	return map[string]any{
		"input_tokens":                inputTokens(usage) - usage.CachedTokens,
		"cache_creation_input_tokens": 0,
		"cache_read_input_tokens":     usage.CachedTokens,
		"output_tokens":               outputTokens(usage),
		"output_tokens_details":       map[string]any{"thinking_tokens": usage.ReasoningTokens},
	}
}

// writeAnthropicModels 按 Anthropic Models API 的生命周期、游标与条数参数返回一页模型，limit 默认 20
func writeAnthropicModels(w http.ResponseWriter, r *http.Request, models []aistudio.Model) {
	query := r.URL.Query()
	if lifecycles := append(query["lifecycle"], query["lifecycle[]"]...); len(lifecycles) > 0 && !slices.Contains(strings.Split(strings.Join(lifecycles, ","), ","), "active") {
		models = nil
	}
	page, hasMore, err := anthropicListPage(query, models, func(model aistudio.Model) string { return model.ID }, listLimits{fallback: 20, min: 1, max: 1000})
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	data := make([]map[string]any, 0, len(page))
	for _, model := range page {
		data = append(data, anthropicModelObject(model))
	}
	response := map[string]any{"data": data, "has_more": hasMore, "first_id": nil, "last_id": nil}
	if len(page) > 0 {
		response["first_id"] = page[0].ID
		response["last_id"] = page[len(page)-1].ID
	}
	writeJSON(w, http.StatusOK, officialOrder("anthropic", response))
}

// anthropicModelObject 投影列表与单模型共用的 Anthropic ModelInfo 字段，输入与输出上限取实时目录
func anthropicModelObject(model aistudio.Model) map[string]any {
	return map[string]any{
		"type": "model", "id": model.ID, "display_name": model.Name, "created_at": "1970-01-01T00:00:00Z",
		"max_input_tokens": anthropicTokenLimit(model.InputTokenLimit), "max_tokens": anthropicTokenLimit(model.OutputTokenLimit),
		"capabilities": anthropicCapabilities(model), "lifecycle": "active", "line": nil, "deprecated_at": nil, "retires_at": nil,
	}
}

// anthropicCapabilities 按实时目录投影 Anthropic ModelCapabilities，effort 只列出模型实际执行的档位
func anthropicCapabilities(model aistudio.Model) map[string]any {
	support := func(supported bool) map[string]bool { return map[string]bool{"supported": supported} }
	chat := model.Capabilities["chat_model"]
	thinking := model.Capabilities["thinking"]
	return map[string]any{
		"batch":          support(false),
		"citations":      support(false),
		"code_execution": support(model.Capabilities["code_execution"]),
		"context_management": map[string]any{
			"supported": true, "clear_thinking_20251015": support(true), "clear_tool_uses_20250919": support(true), "compact_20260112": support(true),
		},
		"effort": map[string]any{
			"supported": len(model.ThinkingLevels) > 0,
			"low":       support(slices.Contains(model.ThinkingLevels, "LOW")),
			"medium":    support(slices.Contains(model.ThinkingLevels, "MEDIUM")),
			"high":      support(slices.Contains(model.ThinkingLevels, "HIGH")),
			"xhigh":     support(slices.Contains(model.ThinkingLevels, "EXTRA_HIGH")),
			"max":       support(false),
		},
		"image_input":        support(chat),
		"pdf_input":          support(chat),
		"structured_outputs": support(model.Capabilities["capability_code_6"]),
		"thinking": map[string]any{
			"supported": thinking,
			"types":     map[string]any{"enabled": support(thinking), "adaptive": support(thinking)},
		},
	}
}

func anthropicTokenLimit(limit int64) any {
	if limit <= 0 {
		return nil
	}
	return limit
}

type anthropicStreamWriter struct {
	send        func(eventType string, payload any) error
	sseOut      http.ResponseWriter
	sseScratch  []byte
	collector   *anthropicBlockCollector
	id          string
	model       string
	inputTokens int64
	// startUsage 是首个上游帧给出的用量，带输入 token 时 message_start 取它而不取本地估算
	startUsage        *aistudio.Usage
	blockIndex        int
	currentBlock      string
	thinkingSignature string
	searchKey         string
	omitted           bool
	media             mediaOutput
	codeIDs           codeExecutionIDs
	context           anthropicContextResult
	// search 为 true 时将思考之后的事件暂存至 deferred，待搜索块就绪后再按序写出
	// 流式请求仅在客户端声明 web_search 时置为 true；全局搜索与搜索型号的正文实时写出，搜索块附在其后
	search bool
	// deferred 是等待搜索块写出的事件
	deferred []aistudio.Event
	// fetched 是已写出 web_fetch 块的网址
	fetched []string
	// citations 是搜索回答正文中尚未写到的被来源支撑区间，cited 是正在写出的区间，source 是已写出的上游正文字节数
	citations []anthropicCitationGroup
	cited     *anthropicCitationGroup
	source    int
}

func (s *server) streamAnthropic(r *http.Request, writer *anthropicStreamWriter, events eventStream) {
	result, err := collectStreamEvents(r.Context(), events, writer.live, !writer.search)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			_ = writer.error(err)
		}
		return
	}
	_ = writer.finish(result)
}

// start 写出 message_start，本次请求压缩了上下文时接着写出 compaction 块
func (writer *anthropicStreamWriter) start() error {
	if err := writer.send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": writer.id, "type": "message", "role": "assistant", "model": writer.model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil, "stop_details": nil, "container": nil,
			"usage": writer.messageStartUsage(),
		},
	}); err != nil || writer.context.compaction == nil {
		return err
	}
	block := writer.context.compaction.block()
	block["content"] = nil
	if err := writer.send("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": block}); err != nil {
		return err
	}
	if err := writer.send("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": 0,
		"delta": map[string]any{"type": "compaction_delta", "content": writer.context.compaction.summary, "encrypted_content": nil},
	}); err != nil {
		return err
	}
	writer.blockIndex = 1
	return writer.send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
}

// sendDelta 复用 sseScratch 写出 text_delta 或 thinking_delta 的 SSE 帧，非流式收集直接写入 builder
func (writer *anthropicStreamWriter) sendDelta(kind, field, text string) error {
	if writer.sseOut != nil {
		writer.sseScratch = appendAnthropicDeltaFrame(writer.sseScratch[:0], writer.blockIndex, kind, field, text)
		return writeSSEFrame(writer.sseOut, writer.sseScratch)
	}
	if writer.collector != nil {
		writer.collector.appendDelta(writer.blockIndex, kind, text)
		return nil
	}
	return writer.send("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": writer.blockIndex,
		"delta": map[string]any{"type": kind, field: text},
	})
}

func (writer *anthropicStreamWriter) live(event aistudio.Event) error {
	if writer.search && (len(writer.deferred) > 0 || event.Kind != aistudio.EventReasoning) {
		writer.deferred = append(writer.deferred, event)
		return nil
	}
	switch event.Kind {
	case aistudio.EventText:
		if len(writer.citations) > 0 || writer.cited != nil {
			return writer.citedText(event.Text)
		}
		if err := writer.ensureBlock("text"); err != nil {
			return err
		}
		return writer.sendDelta("text_delta", "text", event.Text)
	case aistudio.EventReasoning:
		if err := writer.ensureBlock("thinking"); err != nil {
			return err
		}
		if event.ThoughtSignature != "" {
			writer.thinkingSignature = event.ThoughtSignature
		}
		if writer.omitted || event.Text == "" {
			return nil
		}
		return writer.sendDelta("thinking_delta", "thinking", event.Text)
	case aistudio.EventThoughtSignature:
		if writer.currentBlock == "text" || writer.currentBlock == anthropicCitedBlock {
			return nil
		}
		return writer.signatureThinking(event.ThoughtSignature)
	case aistudio.EventToolCall:
		call := event.FunctionCall
		if call.ThoughtSignature != "" {
			if writer.currentBlock == "thinking" {
				writer.thinkingSignature = call.ThoughtSignature
			} else if err := writer.signatureThinking(call.ThoughtSignature); err != nil {
				return err
			}
		}
		if err := writer.closeBlock(); err != nil {
			return err
		}
		if err := writer.send("content_block_start", map[string]any{
			"type": "content_block_start", "index": writer.blockIndex,
			"content_block": map[string]any{"type": "tool_use", "id": call.ID, "name": call.Name, "input": map[string]any{}},
		}); err != nil {
			return err
		}
		writer.currentBlock = "tool_use"
		if err := writer.send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": writer.blockIndex,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": string(call.Arguments)},
		}); err != nil {
			return err
		}
		return writer.closeBlock()
	case aistudio.EventMedia:
		rendered := writer.media.markdown(event.Part)
		if rendered == "" {
			return nil
		}
		if event.InlineData != nil {
			if err := writer.media.save(*event.InlineData); err != nil {
				return err
			}
		}
		if err := writer.closeBlock(); err != nil {
			return err
		}
		if err := writer.ensureBlock("text"); err != nil {
			return err
		}
		return writer.send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": writer.blockIndex,
			"delta": map[string]any{"type": "text_delta", "text": rendered},
		})
	case aistudio.EventGrounding:
		for _, page := range event.Grounding.URLContext {
			if slices.Contains(writer.fetched, page.RetrievedURL) {
				continue
			}
			writer.fetched = append(writer.fetched, page.RetrievedURL)
			id := newID("srvtoolu")
			input, _ := json.Marshal(map[string]string{"url": page.RetrievedURL})
			if err := writer.toolBlock(map[string]any{"type": "server_tool_use", "id": id, "name": "web_fetch", "input": map[string]any{}}, string(input)); err != nil {
				return err
			}
			if err := writer.toolBlock(map[string]any{"type": "web_fetch_tool_result", "tool_use_id": id, "content": anthropicFetchContent(page)}, ""); err != nil {
				return err
			}
		}
		return nil
	case aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult, aistudio.EventServerToolCall, aistudio.EventServerToolResponse:
		if step := event.ToolCall; step != nil && step.Type != mcpToolType || event.ToolResponse != nil && event.ToolResponse.Type != "" && event.ToolResponse.Type != mcpToolType {
			return nil
		}
		if event.ThoughtSignature != "" {
			if writer.currentBlock == "thinking" {
				writer.thinkingSignature = event.ThoughtSignature
			} else if err := writer.signatureThinking(event.ThoughtSignature); err != nil {
				return err
			}
		}
		if step := event.ToolCall; step != nil {
			server, name := mcpToolName(step.Name)
			input := "{}"
			if len(step.Data) > 0 {
				input = string(step.Data)
			}
			return writer.toolBlock(map[string]any{"type": "mcp_tool_use", "id": "mcptoolu_" + step.ID, "name": name, "server_name": server, "input": map[string]any{}}, input)
		}
		if step := event.ToolResponse; step != nil {
			return writer.toolBlock(anthropicMCPToolResult(step), "")
		}
		part := writer.codeIDs.assign(event.Part)
		if code := part.ExecutableCode; code != nil {
			input, err := json.Marshal(map[string]string{"code": code.Code})
			if err != nil {
				return err
			}
			return writer.toolBlock(map[string]any{"type": "server_tool_use", "id": "srvtoolu_" + code.ID, "name": "code_execution", "input": map[string]any{}}, string(input))
		}
		result := part.CodeExecutionResult
		return writer.toolBlock(map[string]any{"type": "code_execution_tool_result", "tool_use_id": "srvtoolu_" + result.ID, "content": anthropicCodeExecutionContent(*result)}, "")
	}
	return nil
}

// anthropicFetchContent 构造 web_fetch_tool_result 的 content 字段
// 上游仅返回网址与读取状态，成功时返回正文为空的 web_fetch_result，失败时映射为对应 error_code
func anthropicFetchContent(page aistudio.URLMetadata) map[string]any {
	code := "unavailable"
	switch page.Status {
	case "URL_RETRIEVAL_STATUS_SUCCESS":
		return map[string]any{
			"type": "web_fetch_result", "url": page.RetrievedURL, "retrieved_at": nil,
			"content": map[string]any{"type": "document", "source": map[string]any{"type": "text", "media_type": "text/plain", "data": ""}},
		}
	case "URL_RETRIEVAL_STATUS_UNSAFE":
		code = "url_not_allowed"
	case "URL_RETRIEVAL_STATUS_ERROR", "URL_RETRIEVAL_STATUS_PAYWALL":
		code = "url_not_accessible"
	}
	return map[string]any{"type": "web_fetch_tool_result_error", "error_code": code}
}

// toolBlock 写出一个完整的工具块，input 非空时以 input_json_delta 写出参数
func (writer *anthropicStreamWriter) toolBlock(block map[string]any, input string) error {
	if err := writer.closeBlock(); err != nil {
		return err
	}
	if err := writer.send("content_block_start", map[string]any{
		"type": "content_block_start", "index": writer.blockIndex, "content_block": block,
	}); err != nil {
		return err
	}
	writer.currentBlock = block["type"].(string)
	if input != "" {
		if err := writer.send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": writer.blockIndex,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": input},
		}); err != nil {
			return err
		}
	}
	return writer.closeBlock()
}

// anthropicMCPToolResult 将上游 MCP 工具结果投影为 mcp_tool_result 块
// is_error 取自 call_tool_result_json 的 isError；content 仅保留 text 项，为空或无法解析时保留结果原文
func anthropicMCPToolResult(step *aistudio.ServerToolStep) map[string]any {
	block := map[string]any{"type": "mcp_tool_result", "tool_use_id": "mcptoolu_" + step.ID, "is_error": false, "content": string(step.Data)}
	var response struct {
		Result string `json:"call_tool_result_json"`
	}
	if json.Unmarshal(step.Data, &response) != nil || response.Result == "" {
		return block
	}
	block["content"] = response.Result
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if json.Unmarshal([]byte(response.Result), &result) != nil {
		return block
	}
	block["is_error"] = result.IsError
	if len(result.Content) == 0 {
		return block
	}
	content := []map[string]any{}
	for _, item := range result.Content {
		if item.Type == "text" {
			content = append(content, map[string]any{"type": "text", "text": item.Text})
		}
	}
	block["content"] = content
	return block
}

// anthropicCodeExecutionContent 把代码执行结果投影为 code_execution_tool_result 的内容，失败输出写入 stderr，超时为执行超时错误
func anthropicCodeExecutionContent(result aistudio.CodeExecutionResult) map[string]any {
	switch result.Outcome {
	case "OUTCOME_OK":
		return map[string]any{"type": "code_execution_result", "stdout": result.Output, "stderr": "", "return_code": 0, "content": []any{}}
	case "OUTCOME_DEADLINE_EXCEEDED":
		return map[string]any{"type": "code_execution_tool_result_error", "error_code": "execution_time_exceeded"}
	}
	return map[string]any{"type": "code_execution_result", "stdout": "", "stderr": result.Output, "return_code": 1, "content": []any{}}
}

func (writer *anthropicStreamWriter) ensureBlock(blockType string) error {
	if writer.currentBlock == blockType {
		return nil
	}
	if err := writer.closeBlock(); err != nil {
		return err
	}
	block := map[string]any{"type": blockType}
	if blockType == "thinking" {
		block["thinking"] = ""
		block["signature"] = ""
	} else {
		block["text"] = ""
		block["citations"] = nil
	}
	if err := writer.send("content_block_start", map[string]any{
		"type": "content_block_start", "index": writer.blockIndex, "content_block": block,
	}); err != nil {
		return err
	}
	writer.currentBlock = blockType
	return nil
}

// signatureThinking 把没有思考正文的思考签名输出为正文为空的 thinking 块，与官方不显示思考时的输出同形
func (writer *anthropicStreamWriter) signatureThinking(signature string) error {
	if err := writer.closeBlock(); err != nil {
		return err
	}
	if err := writer.ensureBlock("thinking"); err != nil {
		return err
	}
	writer.thinkingSignature = signature
	return writer.closeBlock()
}

func (writer *anthropicStreamWriter) closeBlock() error {
	if writer.currentBlock == "" {
		return nil
	}
	if writer.currentBlock == "thinking" && writer.thinkingSignature != "" {
		if err := writer.send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": writer.blockIndex,
			"delta": map[string]any{"type": "signature_delta", "signature": writer.thinkingSignature},
		}); err != nil {
			return err
		}
	}
	if err := writer.send("content_block_stop", map[string]any{
		"type": "content_block_stop", "index": writer.blockIndex,
	}); err != nil {
		return err
	}
	writer.blockIndex++
	writer.currentBlock = ""
	writer.thinkingSignature = ""
	return nil
}

// finishContent 排空 deferred 事件并关闭最后一个内容块，返回搜索次数
// 无对应调用步骤的搜索块先于正文写出，其余紧跟各自搜索调用步骤之后；命中来源区间的正文写成带 citations 的 text 块，末尾追加其余来源
func (writer *anthropicStreamWriter) finishContent(result *generationResult) (int, error) {
	queries, searches := anthropicSearchBlocks(result.events, writer.searchKey)
	if len(queries) > 0 {
		writer.citations = anthropicCitationGroups(result.events, writer.searchKey)
		result.citations = nil
	}
	writeSearch := func(query string) error {
		for _, block := range searches[query] {
			if err := writer.closeBlock(); err != nil {
				return err
			}
			if err := writer.send("content_block_start", map[string]any{
				"type": "content_block_start", "index": writer.blockIndex, "content_block": block,
			}); err != nil {
				return err
			}
			writer.currentBlock = block.Type
		}
		delete(searches, query)
		return nil
	}
	called := make(map[string]bool)
	for _, event := range writer.deferred {
		if step := event.ToolCall; step != nil && groundingToolTypes[step.Type] == "google_search" {
			for _, query := range searchStepQueries(*step) {
				called[query] = true
			}
		}
	}
	for _, query := range queries {
		if !called[query] {
			if err := writeSearch(query); err != nil {
				return 0, err
			}
		}
	}
	writer.search = false
	for _, event := range writer.deferred {
		if err := writer.live(event); err != nil {
			return 0, err
		}
		if step := event.ToolCall; step != nil && groundingToolTypes[step.Type] == "google_search" {
			for _, query := range searchStepQueries(*step) {
				if err := writeSearch(query); err != nil {
					return 0, err
				}
			}
		}
	}
	if sources := renderCitationsMarkdown(result.citations); sources != "" {
		prefix := ""
		if writer.currentBlock == "text" {
			prefix = "\n\n"
		}
		if err := writer.ensureBlock("text"); err != nil {
			return 0, err
		}
		if err := writer.send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": writer.blockIndex,
			"delta": map[string]any{"type": "text_delta", "text": prefix + sources},
		}); err != nil {
			return 0, err
		}
	}
	if err := writer.closeBlock(); err != nil {
		return 0, err
	}
	return len(queries), nil
}

func (writer *anthropicStreamWriter) finish(result generationResult) error {
	searchCount, err := writer.finishContent(&result)
	if err != nil {
		return err
	}
	usage := map[string]any{"output_tokens": 0}
	if result.usage != nil {
		usage = anthropicUsage(result.usage)
	}
	if searchCount > 0 || len(writer.fetched) > 0 {
		usage["server_tool_use"] = map[string]int{"web_search_requests": searchCount, "web_fetch_requests": len(writer.fetched)}
	}
	stopReason, stopSequence := anthropicStop(result.finishReason, len(result.toolCalls) > 0, result.stopSequence)
	delta := map[string]any{
		"stop_reason": stopReason, "stop_sequence": stopSequence,
	}
	if providerReason := providerFinishReason(result.finishReason); providerReason != "" {
		delta["provider_finish_reason"] = providerReason
	}
	event := map[string]any{
		"type":  "message_delta",
		"delta": delta,
		"usage": writer.context.usage(usage, result.usage),
	}
	if writer.context.requested {
		event["context_management"] = map[string]any{"applied_edits": writer.context.applied}
	}
	if err := writer.send("message_delta", event); err != nil {
		return err
	}
	return writer.send("message_stop", map[string]string{"type": "message_stop"})
}

// error 写出流内错误事件，5xx 原因的错误类型为 Claude Code 流内会重试的 overloaded_error
func (writer *anthropicStreamWriter) error(err error) error {
	kind, status := anthropicErrorType(err), statusFromError(err)
	if status >= http.StatusInternalServerError {
		kind = "overloaded_error"
	}
	return writer.send("error", map[string]any{
		"type":  "error",
		"error": map[string]string{"type": kind, "message": retryMessage(publicErrorMessage(status, anthropicErrorMessage(err)), retryAfterSeconds(err))},
	})
}
