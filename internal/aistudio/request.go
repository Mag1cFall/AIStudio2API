package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
)

// UnverifiedProtocolError 表示请求使用了尚未验证的协议能力
type UnverifiedProtocolError struct {
	Feature string
}

func (e *UnverifiedProtocolError) Error() string {
	return "AI Studio 协议能力尚无成功现场证据: " + e.Feature
}

// EncodeCountTokensRequest 编码 CountTokens 请求，见 docs/protocol.md「CountTokens」
// 纯文本对话编码为 [model, contents]；含系统指令、工具、分辨率或非纯文本 Part 时
// 改用内嵌 GenerateContent 形态 [model, null, [model, contents, nil, config, nil, system, tools]]
func EncodeCountTokensRequest(request TokenCountRequest) ([]byte, error) {
	functionNames, _ := buildFunctionNameMap(request.Tools.Functions, request.Contents)
	tools, explicitTools, err := encodeRequestedToolsWithNames(request.Tools, functionNames)
	if err != nil {
		return nil, err
	}
	contents, err := encodeContentsWithNames(request.Contents, functionNames)
	if err != nil {
		return nil, err
	}
	if len(contents) == 0 && len(request.System) == 0 {
		return nil, fmt.Errorf("CountTokens contents 不能为空")
	}
	resolution, err := encodeMediaResolution(request.MediaResolution)
	if err != nil {
		return nil, err
	}
	if len(request.System) > 0 || explicitTools || resolution != nil || countTokensNeedsGenerateRequest(request.Contents) {
		length := 2
		if resolution != nil {
			length = 4
		}
		if len(request.System) > 0 {
			length = 6
		}
		if explicitTools {
			length = 7
		}
		generate := make([]any, length)
		generate[0] = wireModelName(request.Model)
		if len(contents) > 0 {
			generate[1] = contents
		}
		if resolution != nil {
			config := make([]any, 18)
			config[17] = resolution
			generate[3] = config
		}
		if len(request.System) > 0 {
			generate[5] = encodeSystemInstruction(request.System)
		}
		if explicitTools {
			generate[6] = tools
		}
		return json.Marshal([]any{wireModelName(request.Model), nil, generate})
	}
	return json.Marshal([]any{wireModelName(request.Model), contents})
}

// ParseTokenCount 解码 CountTokens 响应，见 docs/protocol.md「CountTokens」
// field 1 为总数，2/3/4 为 system/contents/tools 明细，6 为模态细分
// 上游将 system 按 user 角色计入总数与 TEXT 模态，此处扣除 system.RoleTokens
func ParseTokenCount(source io.Reader) (TokenCount, error) {
	raw, err := io.ReadAll(newSparseJSONReader(source))
	if err != nil {
		return TokenCount{}, fmt.Errorf("读取 CountTokens: %w", err)
	}
	root, err := rawArray(raw, "$", raw)
	if err != nil {
		return TokenCount{}, withMethod(err, "CountTokens")
	}
	if len(root) == 0 || isJSONNull(root[0]) {
		return TokenCount{}, &ProtocolEvidenceError{Method: "CountTokens", Path: "$[0]", Detail: "缺少权威 token 总数", Raw: raw}
	}
	count, err := rawInt64(root[0], "$[0]", raw)
	if err != nil {
		return TokenCount{}, withMethod(err, "CountTokens")
	}
	details, err := decodeModalityTokenCounts(rawAt(root, 5), "$[5]", raw, modalityNames)
	if err != nil {
		return TokenCount{}, withMethod(err, "CountTokens")
	}
	result := TokenCount{InputTokens: count, PromptTokensDetails: details}
	if field := rawAt(root, 1); !isJSONNull(field) {
		system, err := decodeContentTokens(field, "$[1]", raw)
		if err != nil {
			return TokenCount{}, err
		}
		result.InputTokens -= system.RoleTokens
		result.PromptTokensDetails = subtractTextTokens(details, system.RoleTokens)
		result.System = &ContentTokens{PartTokens: system.PartTokens}
	}
	contents, err := rawItems(rawAt(root, 2), "$[2]", raw)
	if err != nil {
		return TokenCount{}, err
	}
	for index, item := range contents {
		content, err := decodeContentTokens(item, fmt.Sprintf("$[2][%d]", index), raw)
		if err != nil {
			return TokenCount{}, err
		}
		result.Contents = append(result.Contents, content)
	}
	tools, err := rawItems(rawAt(root, 3), "$[3]", raw)
	if err != nil {
		return TokenCount{}, err
	}
	for index, item := range tools {
		fields, err := rawArray(item, fmt.Sprintf("$[3][%d]", index), raw)
		if err != nil {
			return TokenCount{}, withMethod(err, "CountTokens")
		}
		declarations, err := intSliceField(fields, 0, fmt.Sprintf("$[3][%d]", index), raw)
		if err != nil {
			return TokenCount{}, withMethod(err, "CountTokens")
		}
		result.Tools = append(result.Tools, ToolTokens{FunctionDeclarationTokens: declarations})
	}
	return result, nil
}

// rawItems 读取可为空的 CountTokens 重复字段
func rawItems(raw json.RawMessage, path string, evidence json.RawMessage) ([]json.RawMessage, error) {
	if isJSONNull(raw) {
		return nil, nil
	}
	items, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "CountTokens")
	}
	return items, nil
}

// decodeContentTokens 解码 CountTokens 的 [逐 Part token 数, 角色 token 数]
func decodeContentTokens(raw json.RawMessage, path string, evidence json.RawMessage) (ContentTokens, error) {
	fields, err := rawArray(raw, path, evidence)
	if err != nil {
		return ContentTokens{}, withMethod(err, "CountTokens")
	}
	parts, err := intSliceField(fields, 0, path, evidence)
	if err != nil {
		return ContentTokens{}, withMethod(err, "CountTokens")
	}
	role, err := optionalIntField(fields, 1, path, evidence)
	if err != nil {
		return ContentTokens{}, withMethod(err, "CountTokens")
	}
	return ContentTokens{PartTokens: parts, RoleTokens: role}, nil
}

// subtractTextTokens 返回 TEXT 模态减去 tokens 后的模态细分
func subtractTextTokens(details []ModalityTokenCount, tokens int64) []ModalityTokenCount {
	result := slices.Clone(details)
	for index := range result {
		if result[index].Modality == "TEXT" {
			result[index].TokenCount -= tokens
		}
	}
	return result
}

// CountTokensForAccount 使用指定账户调用权威 token 计数，Build 租约经 Build 代理计数
func (c *Client) CountTokensForAccount(ctx context.Context, accountID string, request TokenCountRequest) (TokenCount, error) {
	if lease, ok := AccountLeaseFromContext(ctx); ok && lease.Channel() == ChannelBuild {
		return c.buildCountTokens(ctx, accountID, request)
	}
	c.catalogMu.RLock()
	entry, listed := c.catalogs[accountID].lookup(strings.TrimPrefix(request.Model, "models/"))
	c.catalogMu.RUnlock()
	if listed && entry.model.Capabilities["assistant_route"] {
		request.Model = assistantBaseModelID(request.Model)
	}
	request.Contents, request.MediaResolution = modelMediaSettings(request.Contents, request.MediaResolution, entry.defaults)
	body, err := EncodeCountTokensRequest(request)
	if err != nil {
		return TokenCount{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	response, err := c.do(ctx, "CountTokens", accountID, "", body, false)
	if err != nil {
		return TokenCount{}, err
	}
	defer response.Body.Close()
	return ParseTokenCount(response.Body)
}

func encodeContents(contents []Content) ([]any, error) {
	return encodeContentsWithNames(contents, nil)
}

func encodeContentsWithNames(contents []Content, names map[string]string) ([]any, error) {
	linked, err := linkedContents(contents)
	if err != nil {
		return nil, err
	}
	wire := make([]any, 0, len(linked))
	mediaIndex := 0
	for index, content := range linked {
		if len(content.Parts) == 0 {
			continue
		}
		encoded, err := encodeContentWithNames(content, &mediaIndex, names)
		if err != nil {
			return nil, fmt.Errorf("编码 content %d: %w", index, err)
		}
		wire = append(wire, encoded)
	}
	return wire, nil
}

// linkedContents 克隆 contents 并按轮次经 linkFunctionResults 关联函数调用与结果
func linkedContents(contents []Content) ([]Content, error) {
	linked := slices.Clone(contents)
	var pendingCalls []FunctionCall
	for index, content := range linked {
		if len(content.Parts) == 0 {
			continue
		}
		content, err := linkFunctionResults(content, &pendingCalls)
		if err != nil {
			return nil, fmt.Errorf("content %d: %w", index, err)
		}
		linked[index] = content
	}
	return linked, nil
}

// linkFunctionResults 维护待返回函数调用队列，按 ID、唯一待返回或同名依次关联结果并补齐名称
// 无法匹配到前序调用的结果改写为文本转录；遇到不含结果的 user 轮时清空待返回队列
func linkFunctionResults(content Content, pendingCalls *[]FunctionCall) (Content, error) {
	if content.Role == RoleUser && !slices.ContainsFunc(content.Parts, func(part Part) bool { return part.FunctionResult != nil }) {
		*pendingCalls = nil
	}
	cloned := false
	replace := func(index int, part Part) {
		if !cloned {
			content.Parts = slices.Clone(content.Parts)
			cloned = true
		}
		content.Parts[index] = part
	}
	for index, part := range content.Parts {
		if part.FunctionCall != nil {
			*pendingCalls = append(*pendingCalls, *part.FunctionCall)
		}
		result := part.FunctionResult
		if result == nil {
			continue
		}
		matched := slices.IndexFunc(*pendingCalls, func(call FunctionCall) bool { return result.ID != "" && call.ID == result.ID })
		if matched < 0 && len(*pendingCalls) == 1 && (result.Name == "" || result.Name == (*pendingCalls)[0].Name) {
			matched = 0
		}
		if matched < 0 && result.Name != "" {
			matched = slices.IndexFunc(*pendingCalls, func(call FunctionCall) bool { return call.Name == result.Name })
		}
		if matched < 0 {
			transcript, err := ToolPartTranscript(part)
			if err != nil {
				return Content{}, fmt.Errorf("part %d: %w", index, err)
			}
			replace(index, Part{Text: transcript})
			continue
		}
		if result.Name == "" {
			named := *result
			named.Name = (*pendingCalls)[matched].Name
			part.FunctionResult = &named
			replace(index, part)
		}
		*pendingCalls = slices.Delete(*pendingCalls, matched, matched+1)
	}
	return content, nil
}

// encodeContentWithNames 编码一条对话轮，mediaIndex 是请求内各轮内联附件的累计序号，函数名按 names 换成 Playground 函数名
func encodeContentWithNames(content Content, mediaIndex *int, names map[string]string) ([]any, error) {
	role := ""
	switch content.Role {
	case RoleUser:
		role = "user"
	case RoleAssistant:
		role = "model"
	case RoleTool:
		role = "user"
	default:
		return nil, fmt.Errorf("未知 content role %q", content.Role)
	}
	parts := make([]any, 0, len(content.Parts))
	for index, part := range content.Parts {
		if part.InlineData != nil {
			*mediaIndex++
			if content.Role == RoleUser && part.DisplayName == "" {
				part.DisplayName = fmt.Sprintf("inline-media-%d", *mediaIndex)
			}
		}
		encoded, err := encodePartWithNames(part, names)
		if err != nil {
			return nil, fmt.Errorf("编码 part %d: %w", index, err)
		}
		parts = append(parts, encoded)
	}
	return []any{parts, role}, nil
}

// encodePartWithNames 按 JSON+protobuf 数组编码单个 Part，函数名按 names 换成 Playground 函数名，见 docs/protocol.md「Content、Part 与 system」
// 主要槽位（索引 = field-1）：1 text、2 inlineData、6 externalMedia、7 executableCode、
// 8 codeExecutionResult、10 functionCall、11 functionResponse、12 thought、14 thoughtSignature、
// 17 upload、25/26 serverToolCall/Response、40 speechMetadata
func encodePartWithNames(part Part, names map[string]string) ([]any, error) {
	variants := 0
	if part.Text != "" {
		variants++
	}
	if part.InlineData != nil {
		variants++
	}
	if part.ExternalMedia != nil {
		variants++
	}
	if part.File != nil {
		variants++
	}
	if part.Upload != nil {
		variants++
	}
	if part.FunctionCall != nil {
		variants++
	}
	if part.FunctionResult != nil {
		variants++
	}
	if part.ExecutableCode != nil {
		variants++
	}
	if part.CodeExecutionResult != nil {
		variants++
	}
	if part.ToolCall != nil || part.ToolResponse != nil {
		variants++
	}
	if variants == 0 && part.ThoughtSignature != "" {
		return setPartThoughtSignature([]any{nil, ""}, part.ThoughtSignature), nil
	}
	if variants != 1 {
		return nil, fmt.Errorf("part 必须且只能设置一种内容")
	}
	if part.Text != "" {
		wire := []any{nil, part.Text}
		if part.Thought {
			wire = setWireField(wire, 12, int64(1))
		}
		if metadata := part.SpeechMetadata; metadata != nil && (metadata.Speaker != "" || metadata.Style != "") {
			// Part field 41 SpeechMetadata：speaker、style
			encoded := []any{nil}
			if metadata.Speaker != "" {
				encoded[0] = metadata.Speaker
			}
			if metadata.Style != "" {
				encoded = append(encoded, metadata.Style)
			}
			wire = setWireField(wire, 40, encoded)
		}
		return setPartThoughtSignature(wire, part.ThoughtSignature), nil
	}
	if part.InlineData != nil {
		if part.InlineData.MIME == "" || part.InlineData.Empty() {
			return nil, fmt.Errorf("inline data 缺少 MIME 或数据")
		}
		blob := []any{part.InlineData.MIME, BlobBase64JSON{blob: part.InlineData}}
		if part.DisplayName != "" {
			// Blob field 6 为文件显示名，与官网内联附件的 CountTokens / GenerateContent 一致
			blob = append(blob, nil, nil, nil, part.DisplayName)
		}
		wire := []any{nil, nil, blob}
		return encodeMediaPart(wire, part)
	}
	if part.ExternalMedia != nil {
		if part.ExternalMedia.MIME == "" || part.ExternalMedia.URL == "" {
			return nil, fmt.Errorf("外部媒体缺少 MIME 或 URL")
		}
		wire := make([]any, 7)
		wire[6] = []any{part.ExternalMedia.MIME, part.ExternalMedia.URL}
		if part.DisplayName != "" {
			// FileData field 6 为文件显示名
			wire[6] = []any{part.ExternalMedia.MIME, part.ExternalMedia.URL, nil, nil, nil, part.DisplayName}
		}
		return encodeMediaPart(wire, part)
	}
	if part.File != nil {
		wire, err := encodeFilePart(part.File)
		if err != nil {
			return nil, err
		}
		return encodeMediaPart(wire, part)
	}
	if upload := part.Upload; upload != nil {
		// Part field 18 上传附件：MIME、上传路径、文件名、字节数
		wire := make([]any, 18)
		wire[17] = []any{upload.MIME, upload.Path, upload.Name, upload.Size}
		return encodeMediaPart(wire, part)
	}
	if part.FunctionCall != nil {
		if err := validateFunctionCall(part.FunctionCall); err != nil {
			return nil, err
		}
		arguments, err := encodeWireStructJSON(part.FunctionCall.Arguments)
		if err != nil {
			return nil, fmt.Errorf("function call arguments: %w", err)
		}
		call := []any{mapWireFunctionName(names, part.FunctionCall.Name), arguments}
		if part.FunctionCall.ID != "" {
			call = append(call, part.FunctionCall.ID)
		}
		wire := make([]any, 11)
		wire[10] = call
		signature := part.ThoughtSignature
		if signature == "" {
			signature = part.FunctionCall.ThoughtSignature
		}
		if signature == "" {
			// 上游校验历史函数调用的思考签名，缺失时写入官网约定跳过校验的占位串
			signature = "skip_thought_signature_validator"
		}
		return setPartThoughtSignature(wire, signature), nil
	}
	if part.FunctionResult != nil {
		response, err := encodeWireStructJSON(part.FunctionResult.Content)
		if err != nil {
			return nil, fmt.Errorf("function result content: %w", err)
		}
		result := []any{mapWireFunctionName(names, part.FunctionResult.Name), response}
		if part.FunctionResult.ID != "" {
			result = append(result, part.FunctionResult.ID)
		}
		wire := make([]any, 12)
		wire[11] = result
		return setPartThoughtSignature(wire, part.ThoughtSignature), nil
	}
	if part.ToolCall != nil || part.ToolResponse != nil {
		step, index := part.ToolCall, 25
		if step == nil {
			step, index = part.ToolResponse, 26
		}
		value, err := encodeServerToolStep(step)
		if err != nil {
			return nil, err
		}
		wire := make([]any, index+1)
		wire[index] = value
		return setPartThoughtSignature(wire, part.ThoughtSignature), nil
	}
	if part.ExecutableCode != nil {
		language, ok := map[string]int64{"LANGUAGE_UNSPECIFIED": 0, "PYTHON": 1}[part.ExecutableCode.Language]
		if !ok {
			return nil, fmt.Errorf("未识别的 executable code language %q", part.ExecutableCode.Language)
		}
		wire := make([]any, 8)
		wire[7] = []any{language, part.ExecutableCode.Code}
		return setPartThoughtSignature(wire, part.ThoughtSignature), nil
	}
	outcome, ok := map[string]int64{
		"OUTCOME_UNSPECIFIED":       0,
		"OUTCOME_OK":                1,
		"OUTCOME_FAILED":            2,
		"OUTCOME_DEADLINE_EXCEEDED": 3,
	}[part.CodeExecutionResult.Outcome]
	if !ok {
		return nil, fmt.Errorf("未识别的 code execution outcome %q", part.CodeExecutionResult.Outcome)
	}
	result := []any{outcome}
	if part.CodeExecutionResult.Output != "" {
		result = append(result, part.CodeExecutionResult.Output)
	}
	wire := make([]any, 9)
	wire[8] = result
	return setPartThoughtSignature(wire, part.ThoughtSignature), nil
}

func encodeSystemInstruction(system []string) []any {
	parts := make([]any, 0, len(system))
	for _, text := range system {
		parts = append(parts, []any{nil, text})
	}
	return []any{parts, "user"}
}

func wireModelName(model string) string {
	if strings.HasPrefix(model, "models/") {
		return model
	}
	return "models/" + model
}

func countTokensNeedsGenerateRequest(contents []Content) bool {
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.InlineData != nil || part.ExternalMedia != nil || part.File != nil || part.FunctionCall != nil || part.FunctionResult != nil ||
				part.ExecutableCode != nil || part.CodeExecutionResult != nil || part.ToolCall != nil || part.ToolResponse != nil {
				return true
			}
		}
	}
	return false
}

func setPartThoughtSignature(wire []any, signature string) []any {
	if signature == "" {
		return wire
	}
	return setWireField(wire, 14, signature)
}

// stripThoughtSignatures 移除对话中的思考签名：仅含签名的 Part 丢弃，其余清空签名
// 清除后的函数调用在 encodePart 时自动补写 skip_thought_signature_validator
func stripThoughtSignatures(contents []Content) []Content {
	stripped := make([]Content, 0, len(contents))
	for _, content := range contents {
		parts := make([]Part, 0, len(content.Parts))
		for _, part := range content.Parts {
			if !part.payload() {
				continue
			}
			part.ThoughtSignature = ""
			if part.FunctionCall != nil {
				call := *part.FunctionCall
				call.ThoughtSignature = ""
				part.FunctionCall = &call
			}
			parts = append(parts, part)
		}
		if len(parts) > 0 {
			content.Parts = parts
			stripped = append(stripped, content)
		}
	}
	return stripped
}
