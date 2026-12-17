package aistudio

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// errSchemaForbidsAll 表示 Schema 不接受任何值
var errSchemaForbidsAll = errors.New("禁止所有值")

var schemaTypeCodes = map[string]int64{
	"string":  1,
	"number":  2,
	"integer": 3,
	"boolean": 4,
	"array":   5,
	"object":  6,
}

// schemaTypeNames 是 Gemini Schema 类型编号对应的枚举名
var schemaTypeNames = []string{"TYPE_UNSPECIFIED", "STRING", "NUMBER", "INTEGER", "BOOLEAN", "ARRAY", "OBJECT"}

// playgroundSchemaFields 是 Gemini Schema 字段在 Playground Schema 数组中的位置
var playgroundSchemaFields = map[string]int{
	"type": 0, "format": 1, "description": 2, "nullable": 3, "enum": 4, "items": 5, "properties": 6, "required": 7,
	"minProperties": 8, "maxProperties": 9, "minimum": 10, "maximum": 11, "minLength": 12, "maxLength": 13, "pattern": 14,
	"example": 15, "oneOf": 16, "anyOf": 17, "allOf": 18, "not": 19, "maxItems": 20, "minItems": 21, "propertyOrdering": 22,
}

// encodeJSONSchema 把 JSON Schema 编码为 Playground Schema 数组
func encodeJSONSchema(raw json.RawMessage) ([]any, error) {
	schema, err := geminiSchema(raw)
	if err != nil {
		return nil, err
	}
	return playgroundSchema(schema, true, false), nil
}

// playgroundSchema 把 Gemini Schema 对象编码为 Playground Schema 数组
// 属性先按 propertyOrdering 排列，其余按名称升序排在后面
// emit 控制当前层是否写 propertyOrdering；联合分支内是否写由 branchEmit 决定（官网函数声明的联合分支不写）
func playgroundSchema(schema map[string]any, emit, branchEmit bool) []any {
	var wire []any
	ordering, _ := schema["propertyOrdering"].([]string)
	for name, value := range schema {
		switch name {
		case "type":
			value = int64(slices.Index(schemaTypeNames, value.(string)))
		case "items", "not":
			value = playgroundSchema(value.(map[string]any), emit, branchEmit)
		case "properties":
			properties := value.(map[string]any)
			names := make([]string, 0, len(properties))
			for name := range properties {
				names = append(names, name)
			}
			slices.SortFunc(names, func(left, right string) int {
				leftIndex, rightIndex := slices.Index(ordering, left), slices.Index(ordering, right)
				switch {
				case leftIndex >= 0 && rightIndex >= 0:
					return cmp.Compare(leftIndex, rightIndex)
				case leftIndex >= 0:
					return -1
				case rightIndex >= 0:
					return 1
				}
				return strings.Compare(left, right)
			})
			entries := make([]any, 0, len(names))
			for _, name := range names {
				entries = append(entries, []any{name, playgroundSchema(properties[name].(map[string]any), emit, branchEmit)})
			}
			value = entries
		case "example":
			value = encodeWireValue(value)
		case "oneOf", "anyOf", "allOf":
			variants := make([]any, 0, len(value.([]any)))
			for _, variant := range value.([]any) {
				variants = append(variants, playgroundSchema(variant.(map[string]any), branchEmit, branchEmit))
			}
			value = variants
		case "propertyOrdering":
			if !emit {
				continue
			}
		}
		wire = setWireField(wire, playgroundSchemaFields[name], value)
	}
	return wire
}

// allowedSchemaKeywords 是 Gemini API Schema 允许出现的 JSON Schema 字段名
var allowedSchemaKeywords = map[string]bool{
	"type": true, "format": true, "description": true, "nullable": true,
	"enum": true, "items": true, "properties": true, "required": true,
	"minItems": true, "maxItems": true, "minProperties": true, "maxProperties": true,
	"minimum": true, "maximum": true, "minLength": true, "maxLength": true,
	"pattern": true, "example": true, "oneOf": true, "anyOf": true,
	"allOf": true, "not": true, "propertyOrdering": true,
	"$schema": true, "additionalProperties": true, "default": true, "exclusiveMinimum": true,
	"exclusiveMaximum": true, "uniqueItems": true, "multipleOf": true, "examples": true,
	"deprecated": true, "readOnly": true, "writeOnly": true,
	"propertyNames": true, "prefixItems": true,
}

// schemaNullStrippable 列出取值为 null 时在清洗阶段删除的可选 Schema 字段
var schemaNullStrippable = map[string]bool{
	"type": true, "format": true, "description": true, "nullable": true,
	"enum": true, "items": true, "properties": true, "required": true,
	"minItems": true, "maxItems": true, "minProperties": true, "maxProperties": true,
	"minimum": true, "maximum": true, "exclusiveMinimum": true, "exclusiveMaximum": true,
	"uniqueItems": true, "multipleOf": true, "minLength": true, "maxLength": true,
	"pattern": true, "oneOf": true, "anyOf": true, "allOf": true,
	"not": true, "propertyOrdering": true,
}

var (
	schemaIntegerFields = [...]string{"minItems", "maxItems", "minProperties", "maxProperties", "minLength", "maxLength"}
	schemaBeyondTokens  = [...][]byte{
		[]byte(`"prefixItems"`), []byte(`"propertyNames"`), []byte(`"exclusiveMinimum"`),
		[]byte(`"exclusiveMaximum"`), []byte(`"multipleOf"`), []byte(`"additionalProperties"`), []byte(`"uniqueItems"`),
	}
	schemaPropertiesToken  = []byte(`"properties"`)
	schemaDefsToken        = []byte(`"$defs"`)
	schemaDefinitionsToken = []byte(`"definitions"`)
	schemaEnumToken        = []byte(`"enum"`)
)

// geminiSchema 把 JSON Schema 规范化为 Gemini API Schema 对象
func geminiSchema(raw json.RawMessage) (map[string]any, error) {
	cleaned, err := cleanSchemaInput(raw, false)
	if err != nil {
		return nil, err
	}
	return geminiSchemaCleaned(cleaned)
}

// geminiSchemaCleaned 规范化已经顶层 cleanSchemaInput 清洗过的 Schema 节点
func geminiSchemaCleaned(raw json.RawMessage) (map[string]any, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		raw = json.RawMessage(`{"type":"object"}`)
	}
	if bytes.Equal(raw, []byte("true")) {
		return openSchema(), nil
	}
	if bytes.Equal(raw, []byte("false")) {
		return nil, fmt.Errorf("schema false %w", errSchemaForbidsAll)
	}
	var schema map[string]json.RawMessage
	if json.Unmarshal(raw, &schema) != nil || schema == nil {
		return nil, fmt.Errorf("schema 必须是 JSON object 或 boolean")
	}
	if err := normalizeConstAndMetadata(schema); err != nil {
		return nil, err
	}
	if err := normalizeNullableVariants(schema); err != nil {
		return nil, err
	}
	if err := normalizeNotSchema(schema); err != nil {
		return nil, err
	}
	if raw, ok := schema["items"]; ok && bytes.Equal(bytes.TrimSpace(raw), []byte("false")) {
		if schema["prefixItems"] != nil {
			return nil, &UnverifiedProtocolError{Feature: "prefixItems 与 items=false 的位置约束"}
		}
		if minimum, ok := schema["minItems"]; ok {
			value, err := schemaInteger(minimum, "minItems")
			if err != nil || value > 0 {
				return nil, fmt.Errorf("schema.items=false 与 minItems 不兼容")
			}
		}
		schema["items"], schema["maxItems"] = json.RawMessage("true"), json.RawMessage("0")
	}
	normalizeImplicitType(schema)
	for name := range schema {
		if !allowedSchemaKeywords[name] {
			return nil, &UnverifiedProtocolError{Feature: "JSON schema 字段 " + name}
		}
	}
	typeName, err := schemaType(schema)
	if err != nil {
		return nil, err
	}
	typeName = strings.ToLower(typeName)
	typeCode, ok := schemaTypeCodes[typeName]
	if !ok && typeName != "" {
		return nil, fmt.Errorf("未知 schema.type %q", typeName)
	}
	encoded := map[string]any{"type": schemaTypeNames[typeCode]}
	if value, ok := schema["format"]; ok {
		format, err := schemaString(value, "format")
		if err != nil {
			return nil, err
		}
		encoded["format"] = format
	}
	if value, ok := schema["description"]; ok {
		description, err := schemaString(value, "description")
		if err != nil {
			return nil, err
		}
		encoded["description"] = description
	}
	if value, ok := schema["nullable"]; ok {
		var nullable bool
		if err := json.Unmarshal(value, &nullable); err != nil {
			return nil, fmt.Errorf("schema.nullable 必须是布尔值")
		}
		encoded["nullable"] = nullable
	}
	if value, ok := schema["enum"]; ok {
		values, err := schemaStrings(value, "enum")
		if err != nil {
			return nil, err
		}
		if values = slices.DeleteFunc(values, func(value string) bool { return value == "" }); len(values) > 0 {
			encoded["enum"] = values
		}
	}
	if value, ok := schema["items"]; ok {
		items, err := geminiSchemaCleaned(value)
		if err != nil {
			return nil, fmt.Errorf("schema.items: %w", err)
		}
		encoded["items"] = items
	}
	for _, name := range schemaIntegerFields {
		if value, ok := schema[name]; ok {
			integer, err := schemaInteger(value, name)
			if err != nil {
				return nil, err
			}
			encoded[name] = integer
		}
	}
	if value, ok := schema["properties"]; ok {
		var properties map[string]json.RawMessage
		_ = json.Unmarshal(value, &properties)
		names := make([]string, 0, len(properties))
		for name := range properties {
			names = append(names, name)
		}
		sort.Strings(names)
		var required []string
		_ = json.Unmarshal(schema["required"], &required)
		encodedProperties := make(map[string]any, len(names))
		for _, name := range names {
			// 可选属性为 false 表示该属性不出现
			if bytes.Equal(bytes.TrimSpace(properties[name]), []byte("false")) && !slices.Contains(required, name) {
				continue
			}
			property, err := geminiSchemaCleaned(properties[name])
			if err != nil {
				return nil, fmt.Errorf("schema.properties.%s: %w", name, err)
			}
			encodedProperties[name] = property
		}
		if len(encodedProperties) > 0 {
			encoded["properties"] = encodedProperties
		}
	}
	if value, ok := schema["required"]; ok {
		required, err := schemaStrings(value, "required")
		if err != nil {
			return nil, err
		}
		encoded["required"] = required
	}
	for _, name := range []string{"minimum", "maximum"} {
		if value, ok := schema[name]; ok {
			number, err := schemaNumber(value, name)
			if err != nil {
				return nil, err
			}
			encoded[name] = number
		}
	}
	if value, ok := schema["pattern"]; ok {
		pattern, err := schemaString(value, "pattern")
		if err != nil {
			return nil, err
		}
		encoded["pattern"] = pattern
	}
	if value, ok := schema["example"]; ok {
		var example any
		_ = json.Unmarshal(value, &example)
		encoded["example"] = example
	}
	for _, name := range []string{"oneOf", "anyOf", "allOf"} {
		if value, ok := schema[name]; ok {
			variants, err := encodeSchemaVariants(value, name)
			if err != nil {
				return nil, err
			}
			if len(variants) > 0 {
				encoded[name] = variants
			}
		}
	}
	if value, ok := schema["not"]; ok {
		notSchema, err := geminiSchemaCleaned(value)
		if err != nil {
			return nil, fmt.Errorf("schema.not: %w", err)
		}
		encoded["not"] = notSchema
	}
	if value, ok := schema["propertyOrdering"]; ok {
		ordering, err := schemaStrings(value, "propertyOrdering")
		if err != nil {
			return nil, err
		}
		// propertyOrdering 只列编码后的属性，没有列出的属性按名称排在后面
		properties, _ := encoded["properties"].(map[string]any)
		ordering = slices.DeleteFunc(ordering, func(name string) bool { return properties[name] == nil })
		var rest []string
		for name := range properties {
			if !slices.Contains(ordering, name) {
				rest = append(rest, name)
			}
		}
		sort.Strings(rest)
		if ordering = append(ordering, rest...); len(ordering) > 0 {
			encoded["propertyOrdering"] = ordering
		}
	}
	if encoded["type"] == schemaTypeNames[0] && encoded["anyOf"] == nil && encoded["oneOf"] == nil && encoded["allOf"] == nil {
		for name, value := range openSchema() {
			if _, ok := encoded[name]; !ok {
				encoded[name] = value
			}
		}
	}
	return encoded, nil
}

// openSchema 返回不限类型节点的 Gemini Schema：标量与标量数组的 anyOf，允许 null
func openSchema() map[string]any {
	scalars := func() []any {
		return []any{map[string]any{"type": "STRING"}, map[string]any{"type": "NUMBER"}, map[string]any{"type": "BOOLEAN"}}
	}
	items := map[string]any{"type": schemaTypeNames[0], "nullable": true, "anyOf": scalars()}
	return map[string]any{"type": schemaTypeNames[0], "nullable": true, "anyOf": append(scalars(), map[string]any{"type": "ARRAY", "items": items})}
}

// normalizeNullableVariants 将 JSON Schema null 联合映射为 AI Studio nullable
func normalizeNullableVariants(schema map[string]json.RawMessage) error {
	if raw, ok := schema["type"]; ok {
		var typeName string
		if err := json.Unmarshal(raw, &typeName); err != nil {
			var typeNames []string
			if arrayErr := json.Unmarshal(raw, &typeNames); arrayErr != nil || len(typeNames) == 0 {
				return fmt.Errorf("schema.type 必须是字符串或字符串数组")
			}
			nonNull := make([]string, 0, len(typeNames))
			nullable := false
			for _, name := range typeNames {
				if strings.EqualFold(name, "null") {
					nullable = true
					continue
				}
				nonNull = append(nonNull, name)
			}
			if len(nonNull) == 0 {
				return fmt.Errorf("schema.type 必须包含非 null 类型")
			}
			schema["type"], _ = json.Marshal(nonNull[0])
			if len(nonNull) > 1 {
				delete(schema, "type")
				variants := make([]map[string]string, 0, len(nonNull))
				for _, name := range nonNull {
					variants = append(variants, map[string]string{"type": name})
				}
				schema["anyOf"], _ = json.Marshal(variants)
			}
			if nullable {
				schema["nullable"] = json.RawMessage("true")
			}
		}
	}
	for _, name := range []string{"anyOf", "oneOf"} {
		raw, ok := schema[name]
		if !ok {
			continue
		}
		var variants []json.RawMessage
		_ = json.Unmarshal(raw, &variants)
		filtered := variants[:0]
		nullable := false
		for _, variant := range variants {
			if bytes.Equal(bytes.TrimSpace(variant), []byte("true")) || bytes.Equal(bytes.TrimSpace(variant), []byte("false")) {
				filtered = append(filtered, variant)
				continue
			}
			var value map[string]json.RawMessage
			_ = json.Unmarshal(variant, &value)
			typeValue, exists := value["type"]
			if exists {
				typeName, err := schemaString(typeValue, "type")
				if err != nil {
					return err
				}
				if strings.EqualFold(typeName, "null") {
					nullable = true
					continue
				}
			}
			filtered = append(filtered, variant)
		}
		if !nullable {
			continue
		}
		if len(filtered) == 0 {
			return fmt.Errorf("schema.%s 必须包含非 null 类型", name)
		}
		schema[name], _ = json.Marshal(filtered)
		schema["nullable"] = json.RawMessage("true")
	}
	return nil
}

// normalizeConstAndMetadata 将字符串常量和说明字段转换为可发送结构
func normalizeConstAndMetadata(schema map[string]json.RawMessage) error {
	delete(schema, "title")
	delete(schema, "$id")
	delete(schema, "$comment")
	if raw, ok := schema["const"]; ok {
		var decoded any
		_ = json.Unmarshal(raw, &decoded)
		value, ok := decoded.(string)
		if !ok {
			return fmt.Errorf("schema.const 只支持字符串")
		}
		if rawType, exists := schema["type"]; exists {
			typeName, err := schemaString(rawType, "type")
			if err != nil || !strings.EqualFold(typeName, "string") {
				return fmt.Errorf("schema.const 只支持 string 类型")
			}
		} else {
			schema["type"] = json.RawMessage(`"string"`)
		}
		schema["enum"], _ = json.Marshal([]string{value})
		delete(schema, "const")
	}
	for _, name := range []string{"anyOf", "oneOf", "allOf"} {
		raw, ok := schema[name]
		if !ok {
			continue
		}
		var variants []json.RawMessage
		_ = json.Unmarshal(raw, &variants)
		for index, variant := range variants {
			if bytes.Equal(bytes.TrimSpace(variant), []byte("true")) || bytes.Equal(bytes.TrimSpace(variant), []byte("false")) {
				continue
			}
			var subSchema map[string]json.RawMessage
			_ = json.Unmarshal(variant, &subSchema)
			if err := normalizeConstAndMetadata(subSchema); err != nil {
				return fmt.Errorf("schema.%s[%d]: %w", name, index, err)
			}
			variants[index], _ = json.Marshal(subSchema)
		}
		schema[name], _ = json.Marshal(variants)
	}
	return nil
}

// cleanSchemaInput 清理可选空值并按工具与输出约束保留组合节点
func cleanSchemaInput(raw json.RawMessage, preserveCombinations bool) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return json.RawMessage(`{"type":"object"}`), nil
	}
	if bytes.Equal(raw, []byte("true")) || bytes.Equal(raw, []byte("false")) {
		return raw, nil
	}
	var schema map[string]json.RawMessage
	if json.Unmarshal(raw, &schema) != nil || schema == nil {
		return nil, fmt.Errorf("schema 必须是 JSON object 或 boolean")
	}
	for name, value := range schema {
		if schemaNullStrippable[name] && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			delete(schema, name)
		}
	}
	if rawType, ok := schema["type"]; ok {
		var typeName string
		if json.Unmarshal(rawType, &typeName) == nil && strings.EqualFold(typeName, "TYPE_UNSPECIFIED") {
			delete(schema, "type")
		}
	}
	for _, name := range schemaIntegerFields {
		if value, ok := schema[name]; ok {
			schema[name] = canonicalSchemaInteger(value)
		}
	}
	for _, name := range []string{"items", "not"} {
		if nested := bytes.TrimSpace(schema[name]); len(nested) > 0 && nested[0] == '{' {
			cleaned, err := cleanSchemaInput(nested, preserveCombinations)
			if err != nil {
				return nil, fmt.Errorf("schema.%s: %w", name, err)
			}
			schema[name] = cleaned
		}
	}
	if value, ok := schema["properties"]; ok {
		var properties map[string]json.RawMessage
		if json.Unmarshal(value, &properties) != nil || properties == nil {
			return nil, fmt.Errorf("schema.properties 必须是 JSON object")
		}
		for name, property := range properties {
			if bytes.Equal(bytes.TrimSpace(property), []byte("null")) {
				property = json.RawMessage("true")
			}
			cleaned, err := cleanSchemaInput(property, preserveCombinations)
			if err != nil {
				return nil, fmt.Errorf("schema.properties.%s: %w", name, err)
			}
			properties[name] = cleaned
		}
		schema["properties"], _ = json.Marshal(properties)
	}
	for _, name := range []string{"anyOf", "oneOf", "allOf", "prefixItems"} {
		if raw, ok := schema[name]; ok {
			var variants []json.RawMessage
			if json.Unmarshal(raw, &variants) != nil {
				return nil, fmt.Errorf("schema.%s 必须是 Schema 数组", name)
			}
			filtered := make([]json.RawMessage, 0, len(variants))
			unrestricted := false
			for index, variant := range variants {
				cleaned, err := cleanSchemaInput(variant, preserveCombinations)
				if err != nil {
					return nil, fmt.Errorf("schema.%s[%d]: %w", name, index, err)
				}
				if preserveCombinations {
					filtered = append(filtered, cleaned)
					continue
				}
				if name == "anyOf" && bytes.Equal(cleaned, []byte("true")) {
					unrestricted = true
					break
				}
				if name == "allOf" && bytes.Equal(cleaned, []byte("false")) {
					return nil, fmt.Errorf("schema.allOf %w", errSchemaForbidsAll)
				}
				if (name == "anyOf" || name == "oneOf") && bytes.Equal(cleaned, []byte("false")) || name == "allOf" && bytes.Equal(cleaned, []byte("true")) {
					continue
				}
				filtered = append(filtered, cleaned)
			}
			if unrestricted || name == "allOf" && len(filtered) == 0 {
				delete(schema, name)
			} else if len(filtered) == 0 && (name == "anyOf" || name == "oneOf") {
				return nil, fmt.Errorf("schema.%s %w", name, errSchemaForbidsAll)
			} else {
				schema[name], _ = json.Marshal(filtered)
			}
		}
	}
	return json.Marshal(schema)
}

// normalizeNotSchema 保留排除值并处理不接受任何值的约束
func normalizeNotSchema(schema map[string]json.RawMessage) error {
	raw, ok := schema["not"]
	if !ok {
		return nil
	}
	raw = bytes.TrimSpace(raw)
	if bytes.Equal(raw, []byte("false")) {
		delete(schema, "not")
		return nil
	}
	if bytes.Equal(raw, []byte("true")) || bytes.Equal(raw, []byte("{}")) {
		return fmt.Errorf("schema.not %w", errSchemaForbidsAll)
	}
	var sub map[string]json.RawMessage
	if json.Unmarshal(raw, &sub) == nil && sub != nil {
		var typeName string
		if len(sub) == 1 && json.Unmarshal(sub["type"], &typeName) == nil && strings.EqualFold(typeName, "null") {
			delete(schema, "not")
			schema["nullable"] = json.RawMessage("false")
		}
		var values []string
		if json.Unmarshal(sub["enum"], &values) == nil && slices.Contains(values, "") {
			subType, _ := schemaType(sub)
			pure := len(sub) == 1 || len(sub) == 2 && strings.EqualFold(subType, "string")
			if values = excludeEmptyString(schema, values, pure); len(values) == 0 {
				delete(schema, "not")
				return nil
			}
			sub["enum"], _ = json.Marshal(values)
			schema["not"], _ = json.Marshal(sub)
		}
		return nil
	}
	var values []string
	if json.Unmarshal(raw, &values) != nil {
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return fmt.Errorf("schema.not 必须是 Schema 或字符串排除值")
		}
		values = []string{value}
	}
	if values = excludeEmptyString(schema, values, true); len(values) == 0 {
		delete(schema, "not")
		return nil
	}
	schema["not"], _ = json.Marshal(map[string]any{"type": "string", "enum": values})
	return nil
}

// excludeEmptyString 去掉排除值中上游拒绝的空串，pure 表示 not 只是纯枚举排除，此时字符串节点改写为 minLength 1；返回其余排除值
func excludeEmptyString(schema map[string]json.RawMessage, values []string, pure bool) []string {
	if !slices.Contains(values, "") {
		return values
	}
	typeName, _ := schemaType(schema)
	var minLength int
	if pure && strings.EqualFold(typeName, "string") && (json.Unmarshal(schema["minLength"], &minLength) != nil || minLength < 1) {
		schema["minLength"] = json.RawMessage("1")
	}
	return slices.DeleteFunc(values, func(value string) bool { return value == "" })
}

// normalizeImplicitType 从节点约束推导类型并保留开放的数组元素
func normalizeImplicitType(schema map[string]json.RawMessage) {
	if _, ok := schema["type"]; !ok {
		var typed map[string]json.RawMessage
		conflictingType, conflictingItems := false, false
		for _, name := range []string{"anyOf", "oneOf", "allOf"} {
			var variants []map[string]json.RawMessage
			if raw, ok := schema[name]; ok && json.Unmarshal(raw, &variants) == nil {
				for _, variant := range variants {
					if value, ok := variant["type"]; ok {
						if typed == nil {
							typed = variant
						} else {
							conflictingType = conflictingType || !bytes.Equal(bytes.TrimSpace(value), bytes.TrimSpace(typed["type"]))
							conflictingItems = conflictingItems || !bytes.Equal(bytes.TrimSpace(variant["items"]), bytes.TrimSpace(typed["items"]))
						}
					}
				}
			}
		}
		switch {
		case schema["properties"] != nil:
			schema["type"] = json.RawMessage(`"object"`)
		case schema["items"] != nil || schema["prefixItems"] != nil:
			schema["type"] = json.RawMessage(`"array"`)
		default:
			if schema["enum"] != nil || schema["pattern"] != nil || schema["format"] != nil || schema["minLength"] != nil || schema["maxLength"] != nil {
				schema["type"] = json.RawMessage(`"string"`)
			}
		}
		if typed != nil && !conflictingType {
			schema["type"] = typed["type"]
			if items, ok := typed["items"]; ok && schema["items"] == nil && !conflictingItems {
				schema["items"] = items
			}
		}
	}
	var typeName string
	if json.Unmarshal(schema["type"], &typeName) != nil || !strings.EqualFold(typeName, "array") || schema["items"] != nil {
		return
	}
	schema["items"] = json.RawMessage(`true`)
	var prefix []map[string]json.RawMessage
	if raw, ok := schema["prefixItems"]; ok && json.Unmarshal(raw, &prefix) == nil {
		typed := make([]map[string]json.RawMessage, 0, len(prefix))
		for _, item := range prefix {
			if _, ok := item["type"]; ok {
				typed = append(typed, item)
			}
		}
		if len(typed) > 0 {
			schema["items"], _ = json.Marshal(map[string]any{"anyOf": typed})
		}
	}
}

func schemaType(schema map[string]json.RawMessage) (string, error) {
	if value, ok := schema["type"]; ok {
		typeName, err := schemaString(value, "type")
		if err != nil || typeName == "" {
			return "", fmt.Errorf("schema.type 必须是字符串")
		}
		return typeName, nil
	}
	return "", nil
}

// canonicalSchemaInteger 把 Gemini Schema 的字符串 int64 与零小数数字改写为整数字面量，其他值保持原样
func canonicalSchemaInteger(raw json.RawMessage) json.RawMessage {
	value := string(bytes.TrimSpace(raw))
	var text string
	if json.Unmarshal(raw, &text) == nil {
		value = text
	}
	if integer, err := strconv.ParseInt(value, 10, 64); err == nil {
		return json.RawMessage(strconv.FormatInt(integer, 10))
	}
	number, err := strconv.ParseFloat(value, 64)
	if err != nil || number != math.Trunc(number) || math.Abs(number) > 1<<53 {
		return raw
	}
	return json.RawMessage(strconv.FormatInt(int64(number), 10))
}

func schemaInteger(raw json.RawMessage, name string) (int64, error) {
	value, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("schema.%s 必须是非负整数", name)
	}
	return value, nil
}

func schemaNumber(raw json.RawMessage, name string) (float64, error) {
	text := string(raw)
	var quoted string
	if json.Unmarshal(raw, &quoted) == nil {
		text = strings.TrimSpace(quoted)
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, fmt.Errorf("schema.%s 必须是数字", name)
	}
	return value, nil
}

func encodeSchemaVariants(raw json.RawMessage, name string) ([]any, error) {
	var variants []json.RawMessage
	_ = json.Unmarshal(raw, &variants)
	encoded := make([]any, 0, len(variants))
	for index, variant := range variants {
		schema, err := geminiSchemaCleaned(variant)
		if err != nil {
			return nil, fmt.Errorf("schema.%s[%d]: %w", name, index, err)
		}
		encoded = append(encoded, schema)
	}
	return encoded, nil
}

func schemaString(raw json.RawMessage, name string) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("schema.%s 必须是字符串", name)
	}
	return value, nil
}

func schemaStrings(raw json.RawMessage, name string) ([]string, error) {
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("schema.%s 必须是字符串数组", name)
	}
	return values, nil
}

func setWireField(wire []any, index int, value any) []any {
	for len(wire) <= index {
		wire = append(wire, nil)
	}
	wire[index] = value
	return wire
}

// normalizeFunctionParameters 将零参数定义归一化为对象，并为 required 中未定义的属性补充不限类型的定义
func normalizeFunctionParameters(raw json.RawMessage) (json.RawMessage, error) {
	cleaned, err := cleanSchemaInput(raw, true)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(cleaned, []byte("{}")) || bytes.Equal(cleaned, []byte("true")) {
		return json.RawMessage(`{"type":"object"}`), nil
	}
	schema := decodeSchemaValue(cleaned)
	if !defineRequiredProperties(schema) {
		return cleaned, nil
	}
	return json.Marshal(schema)
}

// schemaWithPropertyOrdering 为 Schema 及子 Schema 中含 properties 且无 propertyOrdering 的对象补全该字段
// 属性顺序按官网页面 JSON.parse 后的键顺序排列
func schemaWithPropertyOrdering(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, schemaPropertiesToken) {
		return raw
	}
	var schema map[string]json.RawMessage
	if json.Unmarshal(raw, &schema) != nil || schema == nil {
		return raw
	}
	if value, ok := schema["properties"]; ok {
		var properties map[string]json.RawMessage
		if json.Unmarshal(value, &properties) == nil && len(properties) > 0 {
			for name, property := range properties {
				properties[name] = schemaWithPropertyOrdering(property)
			}
			schema["properties"], _ = json.Marshal(properties)
			if _, ok := schema["propertyOrdering"]; !ok {
				schema["propertyOrdering"], _ = json.Marshal(objectKeys(value))
			}
		}
	}
	for _, name := range []string{"items", "not", "additionalProperties"} {
		if value, ok := schema[name]; ok {
			schema[name] = schemaWithPropertyOrdering(value)
		}
	}
	for _, name := range []string{"anyOf", "oneOf", "allOf", "prefixItems"} {
		var variants []json.RawMessage
		if json.Unmarshal(schema[name], &variants) == nil && len(variants) > 0 {
			for index, variant := range variants {
				variants[index] = schemaWithPropertyOrdering(variant)
			}
			schema[name], _ = json.Marshal(variants)
		}
	}
	for _, name := range []string{"$defs", "definitions"} {
		var definitions map[string]json.RawMessage
		if json.Unmarshal(schema[name], &definitions) == nil && len(definitions) > 0 {
			for key, definition := range definitions {
				definitions[key] = schemaWithPropertyOrdering(definition)
			}
			schema[name], _ = json.Marshal(definitions)
		}
	}
	encoded, _ := json.Marshal(schema)
	return encoded
}

// decodeSchemaValue 解码 Schema 并保留数值原文
func decodeSchemaValue(raw json.RawMessage) any {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	_ = decoder.Decode(&value)
	return value
}

// defineRequiredProperties 为 required 列出而 properties 未定义的属性补充不限类型的定义，返回是否修改
func defineRequiredProperties(value any) bool {
	schema, ok := value.(map[string]any)
	if !ok {
		return false
	}
	changed := false
	if required, ok := schema["required"].([]any); ok {
		properties, _ := schema["properties"].(map[string]any)
		for _, item := range required {
			name, ok := item.(string)
			if !ok {
				continue
			}
			if _, defined := properties[name]; defined {
				continue
			}
			if properties == nil {
				properties = map[string]any{}
				schema["properties"] = properties
			}
			properties[name] = map[string]any{}
			changed = true
		}
	}
	for key, child := range schema {
		switch key {
		case "properties", "$defs", "definitions":
			if children, ok := child.(map[string]any); ok {
				for _, nested := range children {
					changed = defineRequiredProperties(nested) || changed
				}
			}
		case "items", "additionalProperties", "not":
			changed = defineRequiredProperties(child) || changed
		case "anyOf", "oneOf", "allOf", "prefixItems":
			if children, ok := child.([]any); ok {
				for _, nested := range children {
					changed = defineRequiredProperties(nested) || changed
				}
			}
		}
	}
	return changed
}

// maxSchemaRefExpansions 为一个 Schema 中展开本地 $ref 的总次数上限
const maxSchemaRefExpansions = 500

// inlineSchemaRefs 把指向根 $defs 或 definitions 的本地 $ref 替换为目标定义
// 循环引用与超过 maxSchemaRefExpansions 之后的引用保留原节点
func inlineSchemaRefs(raw json.RawMessage) json.RawMessage {
	if !bytes.Contains(raw, schemaDefsToken) && !bytes.Contains(raw, schemaDefinitionsToken) {
		return raw
	}
	root, ok := decodeSchemaValue(raw).(map[string]any)
	if !ok {
		return raw
	}
	definitions := map[string]any{}
	hasDefs := false
	for _, key := range []string{"$defs", "definitions"} {
		if entries, ok := root[key].(map[string]any); ok {
			hasDefs = true
			for name, definition := range entries {
				definitions["#/"+key+"/"+name] = definition
			}
		}
	}
	if !hasDefs {
		return raw
	}
	delete(root, "$defs")
	delete(root, "definitions")
	if len(definitions) == 0 {
		encoded, _ := json.Marshal(root)
		return encoded
	}
	budget := maxSchemaRefExpansions
	encoded, _ := json.Marshal(resolveSchemaRefs(root, definitions, nil, &budget))
	return encoded
}

// lookupSchemaRef 在本地定义表中查找 $ref，支持 JSON Pointer 的 ~1 与 ~0 转义
func lookupSchemaRef(ref string, definitions map[string]any) (any, bool) {
	if definition, ok := definitions[ref]; ok {
		return definition, true
	}
	if strings.Contains(ref, "~") {
		for _, prefix := range []string{"#/$defs/", "#/definitions/"} {
			if name, ok := strings.CutPrefix(ref, prefix); ok {
				unescaped := strings.NewReplacer("~1", "/", "~0", "~").Replace(name)
				if definition, ok := definitions[prefix+unescaped]; ok {
					return definition, true
				}
			}
		}
	}
	return nil, false
}

// schemaMapKeywords、schemaNodeKeywords 与 schemaArrayKeywords 列出值为子 Schema 的关键字
// 分别对应映射、单节点与数组形态，遍历 Schema 时仅在这些位置递归
var (
	schemaMapKeywords   = []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"}
	schemaNodeKeywords  = []string{"items", "not", "additionalProperties", "contains", "if", "then", "else", "propertyNames", "unevaluatedProperties", "unevaluatedItems"}
	schemaArrayKeywords = []string{"anyOf", "oneOf", "allOf", "prefixItems"}
)

// resolveSchemaRefs 递归替换本地 $ref，节点自身的其他字段优先于被引用定义的同名字段，budget 为剩余的展开次数
func resolveSchemaRefs(value any, definitions map[string]any, active []string, budget *int) any {
	node, ok := value.(map[string]any)
	if !ok {
		return value
	}
	if ref, ok := node["$ref"].(string); ok {
		if definition, ok := lookupSchemaRef(ref, definitions); ok && !slices.Contains(active, ref) && *budget > 0 {
			*budget--
			merged := map[string]any{}
			if target, ok := resolveSchemaRefs(definition, definitions, append(slices.Clip(active), ref), budget).(map[string]any); ok {
				for key, item := range target {
					merged[key] = item
				}
			}
			for key, item := range resolveSchemaChildren(node, "$ref", definitions, active, budget) {
				merged[key] = item
			}
			return merged
		}
	}
	return resolveSchemaChildren(node, "", definitions, active, budget)
}

// resolveSchemaChildren 复制 Schema 节点并只在子 Schema 位置递归展开 $ref，skip 非空时跳过该键
func resolveSchemaChildren(node map[string]any, skip string, definitions map[string]any, active []string, budget *int) map[string]any {
	result := make(map[string]any, len(node))
	for key, item := range node {
		if key == skip {
			continue
		}
		switch {
		case slices.Contains(schemaMapKeywords, key):
			if entries, ok := item.(map[string]any); ok {
				copied := make(map[string]any, len(entries))
				for name, child := range entries {
					copied[name] = resolveSchemaRefs(child, definitions, active, budget)
				}
				result[key] = copied
				continue
			}
		case slices.Contains(schemaNodeKeywords, key):
			result[key] = resolveSchemaRefs(item, definitions, active, budget)
			continue
		case slices.Contains(schemaArrayKeywords, key):
			if entries, ok := item.([]any); ok {
				copied := make([]any, len(entries))
				for index, child := range entries {
					copied[index] = resolveSchemaRefs(child, definitions, active, budget)
				}
				result[key] = copied
				continue
			}
		}
		result[key] = item
	}
	return result
}

// responseSchemaNote 为附加在结构化输出根说明或系统指令中的完整 Schema 前缀
const responseSchemaNote = "The response must follow this JSON Schema: "

// encodeResponseSchema 编码结构化输出 Schema；无法直接表达的 Schema 按层级与类型编码并在根说明附完整 Schema
func encodeResponseSchema(raw json.RawMessage) (map[string]any, error) {
	inlined := inlineSchemaRefs(raw)
	encoded, err := geminiSchema(inlined)
	if err == nil {
		if schemaHasEmptyEnum(inlined) {
			description, _ := encoded["description"].(string)
			encoded["description"] = describedSchema(description, raw)
		}
		return encoded, nil
	}
	if errors.Is(err, errSchemaForbidsAll) {
		return nil, err
	}
	var schema any
	if json.Unmarshal(inlined, &schema) != nil {
		return nil, err
	}
	if _, ok := schema.(map[string]any); !ok {
		return nil, err
	}
	shape, _ := json.Marshal(toolSchemaShape(schema))
	encoded, shapeErr := geminiSchema(shape)
	if shapeErr != nil {
		return nil, err
	}
	description, _ := encoded["description"].(string)
	encoded["description"] = describedSchema(description, raw)
	return encoded, nil
}

// schemaHasEmptyEnum 判断 Schema 的 enum 含上游拒绝的空串，编码时去掉空串并在说明附完整 Schema
func schemaHasEmptyEnum(raw json.RawMessage) bool {
	if !bytes.Contains(raw, schemaEnumToken) {
		return false
	}
	return slices.ContainsFunc(schemaEnums(decodeSchemaValue(raw)), func(values []any) bool { return slices.Contains(values, any("")) })
}

// schemaEnums 返回 Schema 各层节点的 enum 取值
func schemaEnums(value any) [][]any {
	node, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	var enums [][]any
	if values, ok := node["enum"].([]any); ok {
		enums = append(enums, values)
	}
	for _, key := range schemaMapKeywords {
		if entries, ok := node[key].(map[string]any); ok {
			for _, child := range entries {
				enums = append(enums, schemaEnums(child)...)
			}
		}
	}
	for _, key := range schemaNodeKeywords {
		if child, ok := node[key]; ok {
			enums = append(enums, schemaEnums(child)...)
		}
	}
	for _, key := range schemaArrayKeywords {
		if entries, ok := node[key].([]any); ok {
			for _, child := range entries {
				enums = append(enums, schemaEnums(child)...)
			}
		}
	}
	return enums
}

// describedSchema 返回附加完整 JSON Schema 后的说明，已附加时原样返回
func describedSchema(description string, raw json.RawMessage) string {
	if strings.Contains(description, responseSchemaNote) {
		return description
	}
	var compact bytes.Buffer
	_ = json.Compact(&compact, raw)
	return strings.TrimSpace(description + "\n" + responseSchemaNote + compact.String())
}

// responseSchemaBeyondPlayground 判断结构化输出 Schema 是否含 Playground 无法表达的开放值或约束
// wire 为该 Schema 的 Playground 数组编码
func responseSchemaBeyondPlayground(config GenerationConfig, wire []any) bool {
	return schemaWireNeedsBuild(wire) || jsonSchemaBeyondPlayground(inlineSchemaRefs(config.responseSchema()))
}

// RequestNeedsBuild 判断请求是否含 Playground 无法完整表达的设置
func RequestNeedsBuild(request GenerateRequest) bool {
	if computer := request.Tools.ComputerUse; computer != nil {
		if _, ok := computerEnvironments[computer.Environment]; !ok || len(computer.DisabledSafetyPolicies) > 0 || computer.EnablePromptInjectionDetection {
			return true
		}
	}
	if schema := request.Config.responseSchema(); len(schema) > 0 {
		inlined := inlineSchemaRefs(schema)
		wire, err := encodeJSONSchema(inlined)
		// Build 仅对 ResponseJSONSchema 原样发送 responseFormat.text.schema；
		// ResponseSchema 经 Build 会丢弃 JSON Schema 约束，留在 Playground 退回 JSON 模式并在系统指令保留完整约束
		if err != nil || schemaWireNeedsBuild(wire) || len(request.Config.ResponseJSONSchema) > 0 && jsonSchemaBeyondPlayground(inlined) {
			return true
		}
	}
	return mixedMediaResolution(request.Config.MediaResolution, request.Contents) || len(request.Tools.FileSearch) > 0 ||
		request.ServiceTier != "" || request.Store != nil && !*request.Store ||
		slices.ContainsFunc(request.SafetySettings, func(setting SafetySetting) bool {
			return strings.EqualFold(strings.TrimSpace(setting.Category), buildHarmCategory)
		})
}

// RequestBuildOnly 判断请求含 Playground 没有对应形式的设置：指定存储的 File Search
func RequestBuildOnly(request GenerateRequest) bool {
	return len(request.Tools.FileSearch) > 0
}

// jsonSchemaBeyondPlayground 查找 Playground Schema 没有对应字段的 JSON Schema 约束
func jsonSchemaBeyondPlayground(raw json.RawMessage) bool {
	found := false
	for _, token := range schemaBeyondTokens {
		if bytes.Contains(raw, token) {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	var node any
	_ = json.Unmarshal(raw, &node)
	var walk func(any) bool
	walk = func(value any) bool {
		typed, ok := value.(map[string]any)
		if !ok {
			return false
		}
		for _, key := range []string{"prefixItems", "propertyNames", "exclusiveMinimum", "exclusiveMaximum", "multipleOf"} {
			if item, exists := typed[key]; exists && item != nil {
				return true
			}
		}
		for _, key := range []string{"additionalProperties", "uniqueItems"} {
			if item, exists := typed[key]; exists && item != nil && item != false {
				return true
			}
		}
		for _, key := range schemaMapKeywords {
			if entries, ok := typed[key].(map[string]any); ok {
				for _, child := range entries {
					if walk(child) {
						return true
					}
				}
			}
		}
		for _, key := range schemaNodeKeywords {
			if child, ok := typed[key]; ok && walk(child) {
				return true
			}
		}
		for _, key := range schemaArrayKeywords {
			if entries, ok := typed[key].([]any); ok {
				for _, child := range entries {
					if walk(child) {
						return true
					}
				}
			}
		}
		return false
	}
	return walk(node)
}

// schemaWireNeedsBuild 查找 Playground 不接受的无类型节点
func schemaWireNeedsBuild(wire []any) bool {
	if len(wire) > 0 && wire[0] == int64(0) {
		return true
	}
	for _, index := range []int{5, 19} {
		if len(wire) > index && wire[index] != nil && schemaWireNeedsBuild(wire[index].([]any)) {
			return true
		}
	}
	if len(wire) > 6 && wire[6] != nil {
		for _, entry := range wire[6].([]any) {
			if schemaWireNeedsBuild(entry.([]any)[1].([]any)) {
				return true
			}
		}
	}
	for _, index := range []int{16, 17, 18} {
		if len(wire) > index && wire[index] != nil {
			for _, variant := range wire[index].([]any) {
				if schemaWireNeedsBuild(variant.([]any)) {
					return true
				}
			}
		}
	}
	return false
}
