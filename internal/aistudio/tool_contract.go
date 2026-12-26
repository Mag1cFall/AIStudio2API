package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2/v2"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// compiledToolSchemaCache 按参数原文缓存已编译的严格 JSON Schema，current 满时转为 previous
// 内嵌 Mutex 保护 current 与 previous，编译在锁外执行；缓存中的 *jsonschema.Schema 只读且并发安全
var compiledToolSchemaCache = struct {
	sync.Mutex
	current, previous map[string]*jsonschema.Schema
}{current: map[string]*jsonschema.Schema{}}

func lookupCompiledToolSchema(raw json.RawMessage) (*jsonschema.Schema, bool) {
	if len(raw) > toolSchemaCacheMaxBytes {
		return nil, false
	}
	compiledToolSchemaCache.Lock()
	defer compiledToolSchemaCache.Unlock()
	if schema, ok := compiledToolSchemaCache.current[string(raw)]; ok {
		return schema, true
	}
	if schema, ok := compiledToolSchemaCache.previous[string(raw)]; ok {
		rememberCompiledToolSchemaLocked(string(raw), schema)
		return schema, true
	}
	return nil, false
}

func rememberCompiledToolSchemaLocked(key string, schema *jsonschema.Schema) {
	if len(compiledToolSchemaCache.current) >= toolSchemaCacheLimit {
		compiledToolSchemaCache.previous, compiledToolSchemaCache.current = compiledToolSchemaCache.current, make(map[string]*jsonschema.Schema, toolSchemaCacheLimit)
	}
	compiledToolSchemaCache.current[strings.Clone(key)] = schema
}

func storeCompiledToolSchema(raw json.RawMessage, schema *jsonschema.Schema) {
	if len(raw) > toolSchemaCacheMaxBytes {
		return
	}
	compiledToolSchemaCache.Lock()
	rememberCompiledToolSchemaLocked(string(raw), schema)
	compiledToolSchemaCache.Unlock()
}

// toolContract 保存客户端显式要求的调用模式与参数约束
type toolContract struct {
	required      bool
	parallel      *bool
	names         map[string]bool
	schemas       map[string]*jsonschema.Schema
	serverSide    bool
	replyTool     bool
	stopSequences []string
}

// prepareToolRequest 将工具选择与约束转换为共同生成请求，compile 为 true 时编译严格函数的参数 Schema 供校验函数调用参数
func prepareToolRequest(request GenerateRequest, compile bool) (GenerateRequest, *toolContract, error) {
	return prepareToolRequestWithReplyTool(request, compile, false)
}

// requiredToolsLine 返回要求本轮先调用 names 中某个工具的系统指令句
func requiredToolsLine(names []string) string {
	return "\nUse one of these tools in this response: " + strings.Join(names, ", ") + ". Use the tool before answering."
}

// systemWithFunctionNames 按写入位置把服务追加工具提示句中的函数名换成 names 改写后的名字，不改写用户系统指令中的同文内容
func (request GenerateRequest) systemWithFunctionNames(names map[string]string) []string {
	if request.requiredToolsLine == "" || request.requiredToolsIndex < 0 || request.requiredToolsIndex >= len(request.System) {
		return request.System
	}
	entry := request.System[request.requiredToolsIndex]
	start, end := request.requiredToolsOffset, request.requiredToolsOffset+len(request.requiredToolsLine)
	if start < 0 || end > len(entry) || entry[start:end] != request.requiredToolsLine {
		return request.System
	}
	mapped := slices.Clone(request.requiredTools)
	for index := range request.requiredFunctions {
		mapped[index] = mapWireFunctionName(names, mapped[index])
	}
	system := slices.Clone(request.System)
	system[request.requiredToolsIndex] = entry[:start] + requiredToolsLine(mapped) + entry[end:]
	return system
}

// prepareToolRequestWithReplyTool 将工具选择与约束转换为共同生成请求，replyTool 为 true 时单次工具调用提示不约束内部 final 工具
func prepareToolRequestWithReplyTool(request GenerateRequest, compile bool, replyTool bool) (GenerateRequest, *toolContract, error) {
	config := request.Tools.ToolConfig
	if config.Mode == "none" {
		return request, nil, nil
	}
	if search := request.Tools.GoogleSearch; search != nil {
		if search.ContextSize != "" {
			request.System = appendSystem(request.System, "\nUse "+search.ContextSize+" search context depth.")
		}
		if len(search.UserLocation) > 0 {
			request.System = appendSystem(request.System, "\nApproximate search user location: "+string(search.UserLocation))
		}
		if len(search.AllowedDomains) > 0 {
			request.System = appendSystem(request.System, "\nRestrict web searches to these domains using site: queries: "+strings.Join(search.AllowedDomains, ", "))
		}
		if len(search.BlockedDomains) > 0 {
			request.System = appendSystem(request.System, "\nExclude these domains from web searches using -site: queries: "+strings.Join(search.BlockedDomains, ", "))
		}
	}
	if fetch := request.Tools.URLContext; fetch != nil {
		if len(fetch.AllowedDomains) > 0 {
			request.System = appendSystem(request.System, "\nRead URLs only on these domains and their subdomains: "+strings.Join(fetch.AllowedDomains, ", "))
		}
		if len(fetch.BlockedDomains) > 0 {
			request.System = appendSystem(request.System, "\nNever read URLs on these domains or their subdomains: "+strings.Join(fetch.BlockedDomains, ", "))
		}
	}
	declarations, err := distinctFunctions(request.Tools.Functions)
	if err != nil {
		return request, nil, err
	}
	request.Tools.Functions = declarations
	contract := &toolContract{required: config.Mode == "required", parallel: config.ParallelCalls, names: map[string]bool{}, schemas: map[string]*jsonschema.Schema{}}
	if contract.parallel != nil && *contract.parallel || len(request.Tools.Functions) == 0 {
		contract.parallel = nil
	}
	functions := make([]FunctionDeclaration, 0, len(request.Tools.Functions))
	for _, declaration := range request.Tools.Functions {
		if len(config.AllowedFunctionNames) > 0 && !slices.Contains(config.AllowedFunctionNames, declaration.Name) {
			continue
		}
		if config.Mode == "validated" {
			declaration.Strict = true
		}
		contract.names[declaration.Name] = true
		functions = append(functions, declaration)
		if !declaration.Strict && config.Mode != "validated" {
			continue
		}
		if schema, ok := lookupCompiledToolSchema(declaration.Parameters); ok {
			if compile && schema != nil {
				contract.schemas[declaration.Name] = schema
			}
			continue
		}
		raw, err := normalizeFunctionParameters(declaration.Parameters)
		if err != nil {
			return request, nil, err
		}
		document, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return request, nil, err
		}
		if !compile {
			continue
		}
		document = validationSchema(document)
		compiler := jsonschema.NewCompiler()
		compiler.UseLoader(toolSchemaLoader{})
		compiler.UseRegexpEngine(compileToolPattern)
		const resource = "https://tools.invalid/parameters.json"
		if err := compiler.AddResource(resource, document); err != nil {
			return request, nil, err
		}
		schema, err := compiler.Compile(resource)
		if err == nil {
			contract.schemas[declaration.Name] = schema
		} else {
			schema = nil
		}
		storeCompiledToolSchema(declaration.Parameters, schema)
	}
	if names := config.AllowedFunctionNames; len(names) > 0 {
		config.AllowedFunctionNames = slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !contract.names[name] })
		if len(config.AllowedFunctionNames) == 0 {
			return request, nil, fmt.Errorf("tool choice 引用了未声明函数 %q", names[0])
		}
		request.Tools.ToolConfig.AllowedFunctionNames = config.AllowedFunctionNames
	}
	contract.serverSide = len(config.AllowedFunctionNames) == 0 && (len(request.Tools.Google) > 0 || request.Tools.GoogleSearch != nil || len(request.Tools.MCPServers) > 0 && config.ServerSideInvocations)
	if contract.required && len(functions) == 0 && !contract.serverSide {
		// 没有工具可调用时按普通回答处理
		contract.required, request.Tools.ToolConfig.Mode = false, "auto"
	}
	if len(config.AllowedFunctionNames) > 0 || config.Mode == "validated" {
		request.Tools.Functions = functions
	}
	if contract.required {
		names := make([]string, 0, len(functions))
		for _, declaration := range functions {
			names = append(names, declaration.Name)
		}
		request.requiredFunctions = len(names)
		if contract.serverSide {
			names = append(names, request.Tools.Google...)
			if request.Tools.GoogleSearch != nil && !slices.Contains(names, "google_search") {
				names = append(names, "google_search")
			}
			if config.ServerSideInvocations {
				for _, server := range request.Tools.MCPServers {
					names = append(names, "the "+server.Name+" MCP server")
				}
			}
		}
		request.requiredTools, request.requiredToolsLine = names, requiredToolsLine(names)
		if len(request.System) == 0 {
			request.requiredToolsIndex, request.requiredToolsOffset = 0, 0
		} else {
			request.requiredToolsIndex = len(request.System) - 1
			request.requiredToolsOffset = len(request.System[request.requiredToolsIndex])
		}
		request.System = appendSystem(request.System, request.requiredToolsLine)
	}
	if contract.parallel != nil {
		if replyTool {
			request.System = appendSystem(request.System, "\nCall at most one non-final tool in this response (this limit does not apply to `final`).")
		} else {
			request.System = appendSystem(request.System, "\nCall at most one function in this response.")
		}
	}
	if !replyTool && !contract.required && len(config.AllowedFunctionNames) == 0 && len(contract.schemas) == 0 && contract.parallel == nil {
		contract = nil
	}
	return request, contract, nil
}

// equalJSON 报告两段 JSON 的内容是否相同，不计空白与键的顺序
func equalJSON(left, right json.RawMessage) bool {
	if bytes.Equal(left, right) {
		return true
	}
	var a, b any
	return json.Unmarshal(left, &a) == nil && json.Unmarshal(right, &b) == nil && reflect.DeepEqual(a, b)
}

// distinctFunctions 去掉内容相同的重复声明，同名但说明、参数或约束不同时返回错误
func distinctFunctions(declarations []FunctionDeclaration) ([]FunctionDeclaration, error) {
	first := make(map[string]int, len(declarations))
	for index, declaration := range declarations {
		earlier, ok := first[declaration.Name]
		if !ok {
			first[declaration.Name] = index
			continue
		}
		previous := declarations[earlier]
		same := equalJSON(previous.Parameters, declaration.Parameters) && equalJSON(previous.Response, declaration.Response)
		previous.Parameters, previous.Response = declaration.Parameters, declaration.Response
		if !same || !reflect.DeepEqual(previous, declaration) {
			return nil, fmt.Errorf("function %q 有两个不同的声明", declaration.Name)
		}
	}
	if len(first) == len(declarations) {
		return declarations, nil
	}
	distinct := make([]FunctionDeclaration, 0, len(first))
	for index, declaration := range declarations {
		if first[declaration.Name] == index {
			distinct = append(distinct, declaration)
		}
	}
	return distinct, nil
}

// toolPattern 使用 ECMA 正则核对 JSON Schema 字符串
type toolPattern struct {
	*regexp2.Regexp
}

// MatchString 返回字符串是否满足参数模式
func (pattern toolPattern) MatchString(value string) bool {
	matched, err := pattern.Regexp.MatchString(value)
	return err == nil && matched
}

// compileToolPattern 编译 JSON Schema 的 ECMA 模式并设单次匹配超时 1 秒以防回溯阻塞
func compileToolPattern(value string) (jsonschema.Regexp, error) {
	pattern, err := regexp2.Compile(value, regexp2.ECMAScript)
	if err != nil {
		return nil, err
	}
	pattern.MatchTimeout = time.Second
	return toolPattern{pattern}, nil
}

// toolSchemaLoader 将引用解析限定为请求携带的 Schema 资源
type toolSchemaLoader struct{}

// Load 返回未随请求提供的外部 Schema 引用错误
func (toolSchemaLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("Schema 引用 %q 未包含在工具声明中", url)
}

// validationSchema 将 Gemini 类型名称与 nullable 转换为 JSON Schema 校验结构
func validationSchema(value any) any {
	schema, ok := value.(map[string]any)
	if !ok {
		return value
	}
	if name, ok := schema["type"].(string); ok {
		schema["type"] = strings.ToLower(name)
	}
	if names, ok := schema["type"].([]any); ok {
		for index, name := range names {
			if name, ok := name.(string); ok {
				names[index] = strings.ToLower(name)
			}
		}
	}
	for _, key := range []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"} {
		if entries, ok := schema[key].(map[string]any); ok {
			for name, child := range entries {
				entries[name] = validationSchema(child)
			}
		}
	}
	for _, key := range []string{"items", "not", "additionalProperties", "contains", "if", "then", "else", "unevaluatedProperties", "unevaluatedItems"} {
		if child, ok := schema[key]; ok {
			schema[key] = validationSchema(child)
		}
	}
	for _, key := range []string{"anyOf", "oneOf", "allOf", "prefixItems"} {
		if entries, ok := schema[key].([]any); ok {
			for index, child := range entries {
				entries[index] = validationSchema(child)
			}
		}
	}
	if schema["nullable"] == true {
		delete(schema, "nullable")
		return map[string]any{"anyOf": []any{schema, map[string]any{"type": "null"}}}
	}
	return schema
}

// toolContractState 保存单个生成流的工具约束校验、回复工具 final 解包与停止序列状态（单协程拥有，非并发安全）
// 启用回复工具时，非 final 客户端工具调用先暂存在 pendingCalls，待正文收尾再统一发出，命中停止序列时丢弃
type toolContractState struct {
	ctx                   context.Context
	contract              *toolContract
	calls                 int
	serverSideUsed        bool
	failed                bool
	usedReplyTool         bool
	hasFinalText          bool
	lastFinalEndedNewline bool
	sawPlainText          bool
	bypassReported        bool
	matchedStop           string
	pendingCalls          []Event
	lastTextEvent         Event
	matcher               *stopSequenceMatcher
}

// newState 为单次生成流构造校验与回复工具解包状态，contract 为 nil 时返回 nil
func (contract *toolContract) newState(ctx context.Context) *toolContractState {
	if contract == nil {
		return nil
	}
	state := &toolContractState{ctx: ctx, contract: contract}
	if contract.replyTool && len(contract.stopSequences) > 0 {
		state.matcher = newStopSequenceMatcher(contract.stopSequences)
	}
	return state
}

// stopped 表示该流已因约束失败或命中停止序列停止接收后续正文与续接
func (state *toolContractState) stopped() bool {
	return state != nil && (state.failed || state.matchedStop != "")
}

func (state *toolContractState) flushTextTail(send func(Event) bool) bool {
	if state.matcher == nil || state.matchedStop != "" {
		return true
	}
	pending := state.matcher.flush()
	if pending == "" {
		return true
	}
	textEvent := Event{
		Kind:          EventText,
		Part:          Part{Text: pending},
		ProviderModel: state.lastTextEvent.ProviderModel,
		TurnToken:     state.lastTextEvent.TurnToken,
		DebugInfo:     state.lastTextEvent.DebugInfo,
		ResponseID:    state.lastTextEvent.ResponseID,
		FrameUsage:    state.lastTextEvent.FrameUsage,
		FinishFrame:   state.lastTextEvent.FinishFrame,
	}
	return send(textEvent)
}

func (state *toolContractState) flushPendingCalls(send func(Event) bool) bool {
	if !state.flushTextTail(send) {
		return false
	}
	if state.matchedStop != "" {
		state.pendingCalls = nil
		return true
	}
	for _, pending := range state.pendingCalls {
		if !send(pending) {
			return false
		}
	}
	state.pendingCalls = nil
	return true
}

func (state *toolContractState) reportBypass() {
	if state.contract.replyTool && !state.usedReplyTool && state.sawPlainText && !state.bypassReported {
		state.bypassReported = true
		reportReplyToolBypassed(state.ctx)
	}
}

// push 校验并转发单个事件，将回复工具 final 分段拼接为正文并应用停止序列，下游停止接收时返回 false
func (state *toolContractState) push(event Event, send func(Event) bool) bool {
	if state == nil {
		return send(event)
	}
	if state.failed {
		return true
	}
	if state.matchedStop != "" {
		state.pendingCalls = nil
		switch event.Kind {
		case EventUsage:
			return send(event)
		case EventFinish:
			state.reportBypass()
			event.FinishReason = "stop_sequence"
			event.StopSequence = state.matchedStop
			return send(event)
		}
		return true
	}
	if state.contract.replyTool && event.Kind == EventToolCall && event.FunctionCall != nil && isReplyToolName(event.FunctionCall.Name) {
		text, ok := replyToolText(event.FunctionCall.Arguments)
		if !ok {
			state.failed = true
			state.reportBypass()
			return send(Event{Kind: EventError, Err: fmt.Errorf("上游 function %q 参数违反 strict Schema: %w", replyToolName, errors.New("reply tool final arguments must include string content"))})
		}
		state.usedReplyTool = true
		reportReplyToolCall(state.ctx)
		state.lastTextEvent = event
		rawText := text
		if rawText != "" {
			if state.hasFinalText && !state.lastFinalEndedNewline && !strings.HasPrefix(rawText, "\n") && !strings.HasPrefix(rawText, "\r") {
				text = "\n\n" + rawText
			}
			state.hasFinalText = true
			state.lastFinalEndedNewline = strings.HasSuffix(rawText, "\n") || strings.HasSuffix(rawText, "\r")
		}
		if state.matcher != nil {
			var sequence string
			text, sequence = state.matcher.write(text)
			if sequence != "" {
				state.matchedStop = sequence
			}
		}
		if text != "" {
			textEvent := Event{
				Kind:          EventText,
				Part:          Part{Text: text},
				ProviderModel: event.ProviderModel,
				TurnToken:     event.TurnToken,
				DebugInfo:     event.DebugInfo,
				ResponseID:    event.ResponseID,
				FrameUsage:    event.FrameUsage,
				FinishFrame:   event.FinishFrame,
			}
			return send(textEvent)
		}
		return true
	}
	if state.contract.replyTool && event.Kind == EventText && event.Text != "" {
		state.sawPlainText = true
		state.lastTextEvent = event
		if state.matcher != nil {
			text, sequence := state.matcher.write(event.Text)
			if sequence != "" {
				state.matchedStop = sequence
			}
			if text == "" {
				return true
			}
			event.Text = text
		}
	}
	var err error
	if event.Kind == EventGrounding || event.Kind == EventExecutableCode || event.Kind == EventCodeExecutionResult || event.Kind == EventServerToolCall {
		state.serverSideUsed = true
	}
	if event.Kind == EventToolCall && event.FunctionCall != nil {
		state.calls++
		call := event.FunctionCall
		switch {
		case state.contract.names != nil && !state.contract.names[call.Name]:
			err = fmt.Errorf("上游返回了未选择的函数 %q", call.Name)
		case state.contract.parallel != nil && !*state.contract.parallel && state.calls > 1:
			err = fmt.Errorf("上游违反单次工具调用约束")
		default:
			if schema := state.contract.schemas[call.Name]; schema != nil {
				value, decodeErr := jsonschema.UnmarshalJSON(bytes.NewReader(call.Arguments))
				if decodeErr != nil {
					err = decodeErr
				} else {
					err = schema.Validate(value)
				}
				if err != nil {
					err = fmt.Errorf("上游 function %q 参数违反 strict Schema: %w", call.Name, err)
				}
			}
		}
	}
	if event.Kind == EventFinish && state.contract.required && state.calls == 0 && !(state.contract.serverSide && state.serverSideUsed) {
		err = fmt.Errorf("上游未返回 required tool call")
	}
	if err != nil {
		event = Event{Kind: EventError, Err: err}
		state.failed = true
	}
	if state.contract.replyTool && !state.failed && event.Kind == EventToolCall && event.FunctionCall != nil {
		state.pendingCalls = append(state.pendingCalls, event)
		return true
	}
	if state.contract.replyTool && (event.Kind == EventUsage || event.Kind == EventFinish) {
		if !state.flushPendingCalls(send) {
			return false
		}
	} else if state.contract.replyTool && !state.failed && event.Kind != EventText && event.Kind != EventError {
		if !state.flushTextTail(send) {
			return false
		}
	}
	if state.contract.replyTool && (event.Kind == EventFinish || event.Kind == EventError) {
		state.reportBypass()
	}
	return send(event)
}

// close 在事件流结束时补发暂存文本与挂起的客户端工具调用并报告绕过
func (state *toolContractState) close(send func(Event) bool) bool {
	if state == nil || state.failed {
		return true
	}
	if !state.flushPendingCalls(send) {
		return false
	}
	state.reportBypass()
	return true
}

// forward 在完整工具事件发送给客户端前核对显式约束并转换回复工具输出
func (contract *toolContract) forward(ctx context.Context, source <-chan Event) <-chan Event {
	if contract == nil {
		return source
	}
	destination := make(chan Event, 8)
	go func() {
		defer close(destination)
		state := contract.newState(ctx)
		send := func(event Event) bool {
			select {
			case destination <- event:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for event := range source {
			if !state.push(event, send) {
				return
			}
		}
		state.close(send)
	}()
	return destination
}
