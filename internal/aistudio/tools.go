package aistudio

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
)

// encodeRequestedToolsWithNames 按 names 把函数声明名换成 Playground 函数名后编码 Tool 数组，names 中没有的名称按 wireFunctionName 改写，见 docs/protocol.md「函数与 Google 工具」
// Tool 槽位（索引 = field-1）：0 codeExecution、1 functionDeclarations、3 googleSearch、
// 5 computerUse、7 urlContext、8 mcpServers、10 googleMaps
func encodeRequestedToolsWithNames(tools Tools, names map[string]string) ([]any, bool, error) {
	switch tools.ToolConfig.Mode {
	case "none":
		return nil, true, nil
	case "", "auto", "required", "validated":
	default:
		return nil, false, fmt.Errorf("未知 tool choice %q", tools.ToolConfig.Mode)
	}
	if len(tools.Functions) == 0 && len(tools.Google) == 0 && tools.GoogleSearch == nil && tools.ComputerUse == nil && len(tools.MCPServers) == 0 {
		return nil, false, nil
	}
	wire := make([]any, 0, len(tools.Google)+2)
	if len(tools.Functions) > 0 {
		declarations := make([]any, 0, len(tools.Functions))
		for index, declaration := range tools.Functions {
			declaration.Name = mapWireFunctionName(names, declaration.Name)
			encoded, err := encodeFunctionDeclaration(declaration)
			if err != nil {
				return nil, false, fmt.Errorf("编码 function declaration %d: %w", index, err)
			}
			declarations = append(declarations, encoded)
		}
		wire = append(wire, []any{nil, declarations})
	}
	search := GoogleSearchOptions{}
	searchRequested := tools.GoogleSearch != nil
	if tools.GoogleSearch != nil {
		search = *tools.GoogleSearch
	}
	for _, name := range tools.Google {
		search.WebSearch = search.WebSearch || name == "google_search"
		search.ImageSearch = search.ImageSearch || name == "image_search"
		searchRequested = searchRequested || name == "google_search" || name == "image_search"
	}
	if searchRequested && !search.WebSearch && !search.ImageSearch {
		search.WebSearch = true
	}
	searchEncoded := false
	for _, name := range tools.Google {
		switch name {
		case "code_execution":
			wire = append(wire, []any{[]any{}})
		case "google_search", "image_search":
			if !searchEncoded {
				wire = append(wire, encodeSearchTool(search))
				searchEncoded = true
			}
		case "url_context":
			tool := make([]any, 8)
			tool[7] = []any{}
			wire = append(wire, tool)
		case "google_maps":
			tool := make([]any, 11)
			tool[10] = []any{}
			if tools.MapsWidget {
				tool[10] = []any{true}
			}
			wire = append(wire, tool)
		default:
			return nil, false, fmt.Errorf("未知 Google tool %q", name)
		}
	}
	if searchRequested && !searchEncoded {
		wire = append(wire, encodeSearchTool(search))
	}
	if computer := tools.ComputerUse; computer != nil {
		environment, ok := computerEnvironments[computer.Environment]
		if !ok {
			return nil, false, fmt.Errorf("computer use environment %q 不受支持", computer.Environment)
		}
		options := []any{nil, nil, environment}
		if len(computer.ExcludedPredefinedFunctions) > 0 {
			options = append(options, nil, computer.ExcludedPredefinedFunctions)
		}
		tool := make([]any, 6)
		tool[5] = options
		wire = append(wire, tool)
	}
	if len(tools.MCPServers) > 0 {
		servers := make([]any, 0, len(tools.MCPServers))
		for _, server := range tools.MCPServers {
			encoded, err := encodeMCPServer(server)
			if err != nil {
				return nil, false, err
			}
			servers = append(servers, encoded)
		}
		tool := make([]any, 9)
		tool[8] = servers
		wire = append(wire, tool)
	}
	return wire, true, nil
}

// computerEnvironments 是 Tool.ComputerUse.Environment 的取值
var computerEnvironments = map[string]int64{"": 1, "ENVIRONMENT_UNSPECIFIED": 1, "ENVIRONMENT_BROWSER": 1}

// encodeMCPServer 编码 Tool.McpServer：名称、Streamable HTTP 连接与允许调用的工具
func encodeMCPServer(server MCPServer) ([]any, error) {
	transport := []any{server.URL, nil, nil, nil, nil}
	if len(server.Headers) > 0 {
		names := make([]string, 0, len(server.Headers))
		for name := range server.Headers {
			names = append(names, name)
		}
		sort.Strings(names)
		headers := make([]any, 0, len(names))
		for _, name := range names {
			headers = append(headers, []any{name, server.Headers[name]})
		}
		transport[1] = headers
	}
	for index, value := range []string{server.Timeout, server.SSEReadTimeout} {
		if value == "" {
			continue
		}
		duration, err := time.ParseDuration(value)
		if err != nil {
			return nil, fmt.Errorf("MCP server %s timeout: %w", server.Name, err)
		}
		transport[2+index] = []any{int64(duration / time.Second), int64(duration % time.Second)}
	}
	if server.TerminateOnClose != nil {
		transport[4] = *server.TerminateOnClose
	}
	encoded := []any{server.Name, transport}
	if len(server.AllowedTools) > 0 {
		encoded = append(encoded, []any{[]any{server.AllowedTools}})
	}
	return encoded, nil
}

// encodeSearchTool 编码 Tool field 4 GoogleSearch：[timeRange, [webSearch, imageSearch]]
func encodeSearchTool(options GoogleSearchOptions) []any {
	length := 1
	if options.ImageSearch {
		length = 2
	}
	searchTypes := make([]any, length)
	if options.WebSearch {
		searchTypes[0] = []any{}
	}
	if options.ImageSearch {
		searchTypes[1] = []any{}
	}
	searchConfig := []any{nil, searchTypes}
	if options.TimeRange != nil {
		searchConfig[0] = encodeGoogleSearchTimeRange(*options.TimeRange)
	}
	return []any{nil, nil, nil, searchConfig}
}

func encodeGoogleSearchTimeRange(value GoogleSearchTimeRange) []any {
	wire := make([]any, 2)
	if !value.StartTime.IsZero() {
		wire[0] = encodeGoogleTimestamp(value.StartTime)
	}
	if !value.EndTime.IsZero() {
		wire[1] = encodeGoogleTimestamp(value.EndTime)
	}
	return wire
}

func encodeGoogleTimestamp(value time.Time) []any {
	return []any{strconv.FormatInt(value.Unix(), 10)}
}

// functionBehaviors 是 FunctionDeclaration field 5 的取值
var functionBehaviors = map[string]int64{"BLOCKING": 1, "NON_BLOCKING": 2}

// functionBehavior 返回函数调用方式的规范名称与 wire 取值，未设置或为 UNSPECIFIED 时返回空名称
func functionBehavior(declaration FunctionDeclaration) (string, int64, error) {
	name := strings.ToUpper(declaration.Behavior)
	if name == "" || name == "UNSPECIFIED" {
		return "", 0, nil
	}
	value, ok := functionBehaviors[name]
	if !ok {
		return "", 0, fmt.Errorf("behavior %q 无效，可用 BLOCKING 或 NON_BLOCKING", declaration.Behavior)
	}
	return name, value, nil
}

// maxWireFunctionNameLength 是 Playground GenerateContent 与 CountTokens 接受的最长函数名
const maxWireFunctionNameLength = 63

// validWireFunctionName 判断函数名是否满足 Playground 接受规则：首字符 [a-zA-Z_]，其余 [a-zA-Z0-9_.-]，长度 1..63
func validWireFunctionName(name string) bool {
	if len(name) == 0 || len(name) > maxWireFunctionNameLength {
		return false
	}
	first := name[0]
	if !(first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z' || first == '_') {
		return false
	}
	for i := 1; i < len(name); i++ {
		if !isWireFunctionChar(name[i]) {
			return false
		}
	}
	return true
}

// isWireFunctionChar 判断字节是否为 Playground 函数名首字符之后允许的字符
func isWireFunctionChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-'
}

// isWireFunctionChars 判断非空名称的每个字节都是 isWireFunctionChar 允许的字符
func isWireFunctionChars(name string) bool {
	if len(name) == 0 {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isWireFunctionChar(name[i]) {
			return false
		}
	}
	return true
}

// wireFunctionName 返回发往 Playground 的合法函数名：空名保持为空交由调用方报错；合法原名不动；仅首字符不合法且加 f_ 后不超长时补 f_；含非法字符或超长时规范化并附原名哈希
func wireFunctionName(name string) string {
	if name == "" || validWireFunctionName(name) {
		return name
	}
	if isWireFunctionChars(name) && len(name)+2 <= maxWireFunctionNameLength {
		return "f_" + name
	}
	return hashedWireFunctionName(name, "")
}

// hashedWireFunctionName 返回以原名（salt 非空时加 salt）SHA-256 前 6 字节结尾的合法 Playground 函数名
func hashedWireFunctionName(name string, salt string) string {
	input := name
	if salt != "" {
		input += "\x00" + salt
	}
	digest := sha256.Sum256([]byte(input))
	suffix := "_" + hex.EncodeToString(digest[:6])
	prefixLen := maxWireFunctionNameLength - len(suffix)
	if isWireFunctionChars(name) && (name[0] >= 'a' && name[0] <= 'z' || name[0] >= 'A' && name[0] <= 'Z' || name[0] == '_') {
		return name[:min(len(name), prefixLen)] + suffix
	}
	var cleaned strings.Builder
	prevUnderscore := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if isWireFunctionChar(c) {
			if c == '_' {
				if prevUnderscore {
					continue
				}
				prevUnderscore = true
			} else {
				prevUnderscore = false
			}
			cleaned.WriteByte(c)
		} else if !prevUnderscore {
			cleaned.WriteByte('_')
			prevUnderscore = true
		}
	}
	prefix := strings.Trim(cleaned.String(), "_")
	if prefix == "" {
		prefix = "f"
	} else if first := prefix[0]; !(first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z' || first == '_') {
		prefix = "f_" + prefix
	}
	if len(prefix) > prefixLen {
		prefix = prefix[:prefixLen]
	}
	return prefix + suffix
}

// buildFunctionNameMap 为同一请求里的声明与历史轮次建立无冲突的函数名双向映射
func buildFunctionNameMap(functions []FunctionDeclaration, contents ...[]Content) (map[string]string, map[string]string) {
	seen := make([]string, 0, len(functions))
	added := make(map[string]bool, len(functions))
	add := func(name string) {
		if name == "" || added[name] {
			return
		}
		added[name] = true
		seen = append(seen, name)
	}
	for _, declaration := range functions {
		add(declaration.Name)
	}
	for _, list := range contents {
		for _, content := range list {
			for _, part := range content.Parts {
				if part.FunctionCall != nil {
					add(part.FunctionCall.Name)
				}
				if part.FunctionResult != nil {
					add(part.FunctionResult.Name)
				}
			}
		}
	}
	if len(seen) == 0 {
		return nil, nil
	}
	toWire := make(map[string]string, len(seen))
	toOrig := make(map[string]string)
	used := make(map[string]bool, len(seen))
	for _, name := range seen {
		if validWireFunctionName(name) {
			toWire[name] = name
			used[name] = true
		}
	}
	for _, name := range seen {
		if _, ok := toWire[name]; ok {
			continue
		}
		candidate := wireFunctionName(name)
		for attempt := 0; used[candidate]; attempt++ {
			candidate = hashedWireFunctionName(name, strconv.Itoa(attempt+1))
		}
		toWire[name] = candidate
		toOrig[candidate] = name
		used[candidate] = true
	}
	return toWire, toOrig
}

// mapWireFunctionName 返回 names 中 name 对应的 Playground 函数名，没有时按 wireFunctionName 改写
func mapWireFunctionName(names map[string]string, name string) string {
	if names != nil {
		if mapped, ok := names[name]; ok {
			return mapped
		}
	}
	return wireFunctionName(name)
}

// restoreFunctionNamesMap 在 emit 前按 originals 把函数调用中的 Playground 函数名换回原名
func restoreFunctionNamesMap(originals map[string]string, emit func(Event) error) func(Event) error {
	if len(originals) == 0 {
		return emit
	}
	return func(event Event) error {
		if event.FunctionCall != nil {
			if name, ok := originals[event.FunctionCall.Name]; ok {
				call := *event.FunctionCall
				call.Name = name
				event.FunctionCall = &call
			}
		}
		return emit(event)
	}
}

// toolSchemaCacheLimit 是两代工具参数缓存每代的条目上限，toolSchemaCacheMaxBytes 限制单条缓存键字节数
const (
	toolSchemaCacheLimit    = 1024
	toolSchemaCacheMaxBytes = 65536
)

// encodedToolParameters 保存单个参数 Schema 的只读 Playground 编码结果与附加规则
type encodedToolParameters struct {
	parameters       []any
	raw              string
	alwaysAppendSpec bool
}

// toolParameterCache 按参数原文缓存函数声明的 Playground 编码结果，current 满时转为 previous
// 内嵌 Mutex 保护 current 与 previous，编码与投影在锁外执行；缓存中的 parameters 只读共享
var toolParameterCache = struct {
	sync.Mutex
	current, previous map[string]encodedToolParameters
}{current: map[string]encodedToolParameters{}}

func lookupEncodedToolParameters(raw json.RawMessage) (encodedToolParameters, bool) {
	if len(raw) > toolSchemaCacheMaxBytes {
		return encodedToolParameters{}, false
	}
	toolParameterCache.Lock()
	defer toolParameterCache.Unlock()
	if entry, ok := toolParameterCache.current[string(raw)]; ok {
		return entry, true
	}
	if entry, ok := toolParameterCache.previous[string(raw)]; ok {
		rememberEncodedToolParametersLocked(string(raw), entry)
		return entry, true
	}
	return encodedToolParameters{}, false
}

func rememberEncodedToolParametersLocked(key string, entry encodedToolParameters) {
	if len(toolParameterCache.current) >= toolSchemaCacheLimit {
		toolParameterCache.previous, toolParameterCache.current = toolParameterCache.current, make(map[string]encodedToolParameters, toolSchemaCacheLimit)
	}
	toolParameterCache.current[strings.Clone(key)] = entry
}

func storeEncodedToolParameters(raw json.RawMessage, entry encodedToolParameters) {
	if len(raw) > toolSchemaCacheMaxBytes {
		return
	}
	toolParameterCache.Lock()
	rememberEncodedToolParametersLocked(string(raw), entry)
	toolParameterCache.Unlock()
}

// encodeFunctionDeclaration 编码函数声明数组 [name, description, parameters, nil, behavior?]
// 含 Playground 不支持的 Schema 约束或 strict 模式时，将完整 JSON Schema 附入 description
func encodeFunctionDeclaration(declaration FunctionDeclaration) ([]any, error) {
	if declaration.Name == "" {
		return nil, fmt.Errorf("function declaration 缺少名称")
	}
	behavior, behaviorValue, err := functionBehavior(declaration)
	if err != nil {
		return nil, err
	}
	entry, cached := lookupEncodedToolParameters(declaration.Parameters)
	if !cached {
		raw, err := normalizeFunctionParameters(declaration.Parameters)
		if err != nil {
			return nil, fmt.Errorf("parameters: %w", err)
		}
		ordered := raw
		if bytes.Contains(declaration.Parameters, schemaPropertiesToken) {
			ordered, err = normalizeFunctionParameters(schemaWithPropertyOrdering(declaration.Parameters))
			if err != nil {
				return nil, fmt.Errorf("parameters: %w", err)
			}
		}
		inlined := inlineSchemaRefs(ordered)
		parameters, encodingError := encodeJSONSchema(inlined)
		if encodingError != nil {
			var schema any
			_ = json.Unmarshal(inlined, &schema)
			shape, _ := json.Marshal(toolSchemaShape(schema))
			parameters, err = encodeJSONSchema(shape)
			if err != nil {
				return nil, fmt.Errorf("parameters: %w", err)
			}
		}
		rawString := string(raw)
		alwaysAppend := encodingError != nil || schemaWireNeedsBuild(parameters) || jsonSchemaBeyondPlayground(inlined) || strings.Contains(rawString, `"additionalProperties"`) || strings.Contains(rawString, `"$ref"`) || schemaHasEmptyEnum(raw)
		projectToolSchema(parameters)
		entry = encodedToolParameters{
			parameters:       parameters,
			raw:              rawString,
			alwaysAppendSpec: alwaysAppend,
		}
		storeEncodedToolParameters(declaration.Parameters, entry)
	}
	description := declaration.Description
	if entry.alwaysAppendSpec || declaration.Strict {
		description += "\nArguments must follow this JSON Schema: " + entry.raw
	}
	if behavior != "" {
		return []any{declaration.Name, description, entry.parameters, nil, behaviorValue}, nil
	}
	return []any{declaration.Name, description, entry.parameters}, nil
}

// toolSchemaShape 提取工具参数的层级与类型供 Playground 编码
func toolSchemaShape(value any) map[string]any {
	result := map[string]any{}
	object, ok := value.(map[string]any)
	if !ok {
		return result
	}
	for _, key := range []string{"type", "format", "nullable", "description", "required", "minimum", "maximum", "minLength", "maxLength", "pattern", "minItems", "maxItems", "minProperties", "maxProperties", "propertyOrdering"} {
		if item, exists := object[key]; exists {
			result[key] = item
		}
	}
	if constant, exists := object["const"]; exists && constant != nil {
		encoded, _ := json.Marshal(constant)
		description, _ := result["description"].(string)
		result["description"] = description + "\nThe value must be: " + string(encoded)
		switch value := constant.(type) {
		case float64:
			result["type"] = "number"
			if math.Trunc(value) == value {
				result["type"] = "integer"
			}
			result["minimum"], result["maximum"] = value, value
		case bool:
			result["type"] = "boolean"
		case string:
			result["type"], result["enum"] = "string", []any{value}
		case []any:
			result["type"] = "array"
		case map[string]any:
			result["type"] = "object"
		}
	}
	if values, ok := object["enum"].([]any); ok && len(values) > 0 {
		stringsOnly := true
		for _, value := range values {
			_, isString := value.(string)
			stringsOnly = stringsOnly && isString
		}
		if stringsOnly {
			result["enum"] = values
		}
	}
	if typeName, ok := result["type"].(string); ok && strings.EqualFold(typeName, "null") {
		result["type"], result["nullable"] = "string", true
		result["description"] = "The value must be JSON null"
	}
	if types, ok := result["type"].([]any); ok {
		if len(types) == 0 {
			delete(result, "type")
		} else {
			nonNull := make([]string, 0, len(types))
			hasNull := false
			allValid := true
			for _, name := range types {
				text, isString := name.(string)
				if !isString {
					allValid = false
					break
				}
				if strings.EqualFold(text, "null") {
					hasNull = true
					continue
				}
				nonNull = append(nonNull, text)
			}
			if !allValid {
				delete(result, "type")
			} else if len(nonNull) == 0 {
				result["type"], result["nullable"] = "string", true
				result["description"] = "The value must be JSON null"
			} else if len(nonNull) == 1 {
				result["type"] = nonNull[0]
				if hasNull {
					result["nullable"] = true
				}
			} else {
				delete(result, "type")
				if hasNull {
					result["nullable"] = true
				}
				if _, hasAnyOf := object["anyOf"]; !hasAnyOf {
					variants := make([]any, 0, len(nonNull))
					for _, tName := range nonNull {
						variants = append(variants, map[string]any{"type": tName})
					}
					result["anyOf"] = variants
				}
			}
		}
	} else if _, hasType := result["type"]; hasType {
		if _, isString := result["type"].(string); !isString {
			delete(result, "type")
		}
	}
	if constant, exists := object["const"]; exists && constant == nil {
		result["type"], result["nullable"] = "string", true
		result["description"] = "The value must be JSON null"
	}
	if properties, ok := object["properties"].(map[string]any); ok {
		children := map[string]any{}
		for key, child := range properties {
			children[key] = toolSchemaShape(child)
		}
		result["properties"] = children
	}
	if child, exists := object["items"]; exists {
		if tupleItems, isTuple := child.([]any); isTuple {
			branches := make([]any, 0, len(tupleItems))
			for _, elem := range tupleItems {
				branches = append(branches, toolSchemaShape(elem))
			}
			if len(branches) == 1 {
				result["items"] = branches[0]
			} else if len(branches) > 1 {
				result["items"] = map[string]any{"anyOf": branches}
			}
		} else {
			result["items"] = toolSchemaShape(child)
		}
	}
	for _, key := range []string{"anyOf", "oneOf", "allOf"} {
		if branches, ok := object[key].([]any); ok {
			children := make([]any, len(branches))
			for index, branch := range branches {
				children[index] = toolSchemaShape(branch)
			}
			result[key] = children
		}
	}
	return result
}

// projectToolSchema 为 Playground 补齐无类型节点（type=0 兜底为 1=STRING 或首个联合分支类型）
// 递归遍历 5(items)、6(properties)、16..18(oneOf/anyOf/allOf)、19(not) 槽位
func projectToolSchema(wire []any) {
	if len(wire) == 0 {
		return
	}
	for _, index := range []int{5, 19} {
		if len(wire) > index && wire[index] != nil {
			if sub, ok := wire[index].([]any); ok {
				projectToolSchema(sub)
			}
		}
	}
	if len(wire) > 6 && wire[6] != nil {
		if props, ok := wire[6].([]any); ok {
			for _, property := range props {
				if entry, ok := property.([]any); ok && len(entry) > 1 {
					if propWire, ok := entry[1].([]any); ok {
						projectToolSchema(propWire)
					}
				}
			}
		}
	}
	for _, index := range []int{16, 17, 18} {
		if len(wire) <= index || wire[index] == nil {
			continue
		}
		variants, ok := wire[index].([]any)
		if !ok || len(variants) == 0 {
			continue
		}
		for _, variant := range variants {
			if vWire, ok := variant.([]any); ok {
				projectToolSchema(vWire)
			}
		}
		if wire[0] == int64(0) {
			if first, ok := variants[0].([]any); ok && len(first) > 0 {
				wire[0] = first[0]
				if first[0] == int64(5) && len(first) > 5 {
					wire = setWireField(wire, 5, first[5])
				}
			}
		}
	}
	if wire[0] == int64(0) {
		wire[0] = int64(1)
	}
}

func hasMethod(model Model, method string) bool {
	for _, candidate := range model.Methods {
		if candidate == method {
			return true
		}
	}
	return false
}

func validateFunctionCall(call *FunctionCall) error {
	if call.Name == "" {
		return fmt.Errorf("function call 缺少名称")
	}
	return nil
}

func decodeFunctionCall(raw json.RawMessage, path string, evidence json.RawMessage) (FunctionCall, error) {
	values, err := rawArray(raw, path, evidence)
	if err != nil {
		return FunctionCall{}, withMethod(err, "GenerateContent")
	}
	if len(values) == 0 {
		return FunctionCall{}, &ProtocolEvidenceError{Method: "GenerateContent", Path: path, Detail: "function call 缺少名称", Raw: raw}
	}
	name, err := rawString(values[0], path+"[0]", raw)
	if err != nil {
		return FunctionCall{}, withMethod(err, "GenerateContent")
	}
	arguments := json.RawMessage(`{}`)
	if argumentsRaw := rawAt(values, 1); !isJSONNull(argumentsRaw) {
		arguments, err = decodeWireStruct(argumentsRaw, path+"[1]", evidence)
		if err != nil {
			return FunctionCall{}, err
		}
	}
	id := ""
	if idRaw := rawAt(values, 2); !isJSONNull(idRaw) {
		id, err = rawString(idRaw, path+"[2]", raw)
		if err != nil {
			return FunctionCall{}, withMethod(err, "GenerateContent")
		}
	}
	call := FunctionCall{ID: id, Name: name, Arguments: arguments}
	if err := validateFunctionCall(&call); err != nil {
		return FunctionCall{}, &ProtocolEvidenceError{Method: "GenerateContent", Path: path, Detail: err.Error(), Raw: raw}
	}
	return call, nil
}

// encodeWireStructJSON 把 JSON 值编码为 Struct，对象成员按官网页面 JSON.parse 后的键顺序排列，非对象值放在 result 字段
func encodeWireStructJSON(raw json.RawMessage) ([]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []any{}, nil
	}
	value, err := parseOrderedJSON(trimmed)
	if err != nil {
		return nil, fmt.Errorf("必须是 JSON: %w", err)
	}
	object, ok := value.(orderedObject)
	if !ok {
		object = orderedObject{{key: "result", value: value}}
	}
	return encodeOrderedStruct(object), nil
}

// orderedMember 是 JSON 对象的一个成员
type orderedMember struct {
	key   string
	value any
}

// orderedObject 是按 JavaScript 对象键顺序排列成员的 JSON 对象：数组下标形式的键按数值升序在前，其余键按首次出现的顺序，重复的键取最后一个值
type orderedObject []orderedMember

// parseOrderedJSON 解析单个 JSON 值：对象转为 orderedObject，数字转为 float64
// 输入不合法或含尾随内容时返回 json.Unmarshal 的错误
func parseOrderedJSON(raw []byte) (any, error) {
	decoder := jsontext.NewDecoder(bytes.NewBuffer(raw), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	value, err := decodeOrderedJSON(decoder)
	if _, end := decoder.ReadToken(); err != nil || end != io.EOF {
		if !json.Valid(raw) {
			var value any
			return nil, json.Unmarshal(raw, &value)
		}
		return nil, err
	}
	return value, nil
}

// decodeOrderedJSON 从 decoder 读取一个 JSON 值，对象转为 orderedObject，数字转为 float64
// 超出 float64 范围的数字返回 json.Unmarshal 的错误
func decodeOrderedJSON(decoder *jsontext.Decoder) (any, error) {
	if decoder.PeekKind() == '"' {
		raw, err := decoder.ReadValue()
		if err != nil {
			return nil, err
		}
		value, _ := jsonscan.String(raw)
		return value, nil
	}
	token, err := decoder.ReadToken()
	if err != nil {
		return nil, err
	}
	switch token.Kind() {
	case '[':
		values := []any{}
		for decoder.PeekKind() != ']' {
			value, err := decodeOrderedJSON(decoder)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		_, err := decoder.ReadToken()
		return values, err
	case '{':
		object := orderedObject{}
		positions := map[string]int{}
		for decoder.PeekKind() != '}' {
			keyToken, err := decoder.ReadToken()
			if err != nil {
				return nil, err
			}
			key := keyToken.String()
			value, err := decodeOrderedJSON(decoder)
			if err != nil {
				return nil, err
			}
			if position, ok := positions[key]; ok {
				object[position].value = value
				continue
			}
			positions[key] = len(object)
			object = append(object, orderedMember{key: key, value: value})
		}
		if _, err := decoder.ReadToken(); err != nil {
			return nil, err
		}
		slices.SortStableFunc(object, func(left, right orderedMember) int { return compareObjectKeys(left.key, right.key) })
		return object, nil
	case '0':
		number, err := token.Float()
		if err != nil {
			return nil, json.Unmarshal([]byte(token.String()), new(float64))
		}
		return number, nil
	case 't':
		return true, nil
	case 'f':
		return false, nil
	}
	return nil, nil
}

// objectKeys 返回 JSON 对象 raw 的键名，按官网页面 JSON.parse 后的键顺序排列，成员值不解码
func objectKeys(raw []byte) []string {
	decoder := jsontext.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	keys := []string{}
	seen := map[string]bool{}
	_, _ = decoder.ReadToken()
	for decoder.PeekKind() == '"' {
		token, _ := decoder.ReadToken()
		if key := token.String(); !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
		_ = decoder.SkipValue()
	}
	slices.SortStableFunc(keys, compareObjectKeys)
	return keys
}

// compareObjectKeys 按 JavaScript 对象键顺序比较两个键：数组下标形式的键按数值升序排在其余键之前，其余键保持原顺序
func compareObjectKeys(left, right string) int {
	leftIndex, leftOK := arrayIndexKey(left)
	rightIndex, rightOK := arrayIndexKey(right)
	switch {
	case leftOK && rightOK:
		return cmp.Compare(leftIndex, rightIndex)
	case leftOK:
		return -1
	case rightOK:
		return 1
	}
	return 0
}

// arrayIndexKey 返回 JavaScript 视为数组下标的对象键的数值
func arrayIndexKey(key string) (uint64, bool) {
	if key == "" || len(key) > 1 && key[0] == '0' {
		return 0, false
	}
	index, err := strconv.ParseUint(key, 10, 32)
	return index, err == nil && index < math.MaxUint32
}

// encodeOrderedStruct 按成员顺序把 orderedObject 编码为 Struct
func encodeOrderedStruct(object orderedObject) []any {
	if len(object) == 0 {
		return []any{}
	}
	entries := make([]any, 0, len(object))
	for _, member := range object {
		entries = append(entries, []any{member.key, encodeWireValue(member.value)})
	}
	return []any{entries}
}

func encodeWireStruct(object map[string]any) []any {
	if len(object) == 0 {
		return []any{}
	}
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	entries := make([]any, 0, len(keys))
	for _, key := range keys {
		entries = append(entries, []any{key, encodeWireValue(object[key])})
	}
	return []any{entries}
}

// encodeWireValue 编码 google.protobuf.Value oneof：0 null、1 number、2 string、3 bool、4 struct、5 list
func encodeWireValue(value any) []any {
	switch typed := value.(type) {
	case nil:
		return []any{int64(0)}
	case float64:
		return []any{nil, typed}
	case string:
		return []any{nil, nil, typed}
	case bool:
		return []any{nil, nil, nil, typed}
	case map[string]any:
		return []any{nil, nil, nil, nil, encodeWireStruct(typed)}
	case orderedObject:
		return []any{nil, nil, nil, nil, encodeOrderedStruct(typed)}
	case []any:
		values := make([]any, 0, len(typed))
		for _, item := range typed {
			values = append(values, encodeWireValue(item))
		}
		return []any{nil, nil, nil, nil, nil, []any{values}}
	default:
		panic(fmt.Sprintf("json.Unmarshal 返回未识别类型 %T", value))
	}
}

// wireArray 返回本服务编码的 GenerateContent 正文中数组 raw 的各元素，与 raw 共用字节，raw 不是数组时返回 false
func wireArray(raw []byte) ([]json.RawMessage, bool) {
	values, err := splitArray(raw, "$", nil, nil)
	return values, err == nil
}

func decodeWireStruct(raw json.RawMessage, path string, evidence json.RawMessage) (json.RawMessage, error) {
	object, err := decodeWireStructObject(raw, path, evidence)
	if err != nil {
		return nil, err
	}
	encoded, _ := json.Marshal(object)
	return encoded, nil
}

func decodeWireStructObject(raw json.RawMessage, path string, evidence json.RawMessage) (map[string]any, error) {
	fields, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	object := make(map[string]any)
	entriesRaw := rawAt(fields, 0)
	if isJSONNull(entriesRaw) {
		return object, nil
	}
	entries, err := rawArray(entriesRaw, path+"[0]", evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	for index, entryRaw := range entries {
		entryPath := fmt.Sprintf("%s[0][%d]", path, index)
		entry, err := rawArray(entryRaw, entryPath, evidence)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		if len(entry) != 2 {
			return nil, &ProtocolEvidenceError{Method: "GenerateContent", Path: entryPath, Detail: "Struct map entry 字段数量错误", Raw: evidence}
		}
		key, err := rawString(entry[0], entryPath+"[0]", evidence)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		value, err := decodeWireValue(entry[1], entryPath+"[1]", evidence)
		if err != nil {
			return nil, err
		}
		object[key] = value
	}
	return object, nil
}

// decodeWireValue 解码 google.protobuf.Value oneof（槽位 0..5 互斥且必须恰好设置一项）
func decodeWireValue(raw json.RawMessage, path string, evidence json.RawMessage) (any, error) {
	fields, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	variant := -1
	for index := 0; index < 6; index++ {
		if !isJSONNull(rawAt(fields, index)) {
			if variant >= 0 {
				return nil, &ProtocolEvidenceError{Method: "GenerateContent", Path: path, Detail: "Value 同时设置多个 oneof 字段", Raw: evidence}
			}
			variant = index
		}
	}
	switch variant {
	case 0:
		code, err := rawInt64(fields[0], path+"[0]", evidence)
		if err != nil || code != 0 {
			return nil, &ProtocolEvidenceError{Method: "GenerateContent", Path: path + "[0]", Detail: "null Value 枚举无效", Raw: evidence}
		}
		return nil, nil
	case 1:
		var number float64
		if err := json.Unmarshal(fields[1], &number); err != nil {
			return nil, &ProtocolEvidenceError{Method: "GenerateContent", Path: path + "[1]", Detail: "number Value 无效", Raw: evidence}
		}
		return number, nil
	case 2:
		value, err := rawString(fields[2], path+"[2]", evidence)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		return value, nil
	case 3:
		value, err := rawBool(fields[3], path+"[3]", evidence)
		if err != nil {
			return nil, withMethod(err, "GenerateContent")
		}
		return value, nil
	case 4:
		return decodeWireStructObject(fields[4], path+"[4]", evidence)
	case 5:
		return decodeWireList(fields[5], path+"[5]", evidence)
	default:
		return nil, &ProtocolEvidenceError{Method: "GenerateContent", Path: path, Detail: "Value 缺少 oneof 字段", Raw: evidence}
	}
}

func decodeWireList(raw json.RawMessage, path string, evidence json.RawMessage) ([]any, error) {
	fields, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	itemsRaw := rawAt(fields, 0)
	if isJSONNull(itemsRaw) {
		return []any{}, nil
	}
	items, err := rawArray(itemsRaw, path+"[0]", evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	values := make([]any, 0, len(items))
	for index, item := range items {
		value, err := decodeWireValue(item, fmt.Sprintf("%s[0][%d]", path, index), evidence)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, nil
}
