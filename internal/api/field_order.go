package api

import (
	_ "embed"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
)

//go:embed field_order.json
var fieldOrderJSON []byte

// fieldOrder 定义单个公开协议输出对象的官方字段排序规则
// Global 为全协议统一顺序，Kinds 按对象类型或父键给出顺序，TypeFirst 将 type 置首其余按字母序，Opaque 列出不重排其内部字段的父键
type fieldOrder struct {
	Global      []string            `json:"global"`
	Kinds       map[string][]string `json:"kinds"`
	TypeFirst   bool                `json:"typeFirst"`
	Opaque      []string            `json:"opaque"`
	global      map[string]int
	typeKinds   map[string]map[string]int
	objectKinds map[string]map[string]int
	keyKinds    map[string]map[string]int
}

// fieldOrders 是 gemini、chat、openai、responses、anthropic 与 interactions 输出的字段顺序
var fieldOrders = loadFieldOrders()

func loadFieldOrders() map[string]*fieldOrder {
	var orders map[string]*fieldOrder
	if err := json.Unmarshal(fieldOrderJSON, &orders); err != nil {
		panic(err)
	}
	for _, order := range orders {
		order.global = fieldRanks(order.Global)
		order.typeKinds = make(map[string]map[string]int)
		order.objectKinds = make(map[string]map[string]int)
		order.keyKinds = make(map[string]map[string]int)
		for kind, keys := range order.Kinds {
			ranks := fieldRanks(keys)
			switch {
			case strings.HasPrefix(kind, "type:"):
				order.typeKinds[kind[len("type:"):]] = ranks
			case strings.HasPrefix(kind, "object:"):
				order.objectKinds[kind[len("object:"):]] = ranks
			case strings.HasPrefix(kind, "key:"):
				order.keyKinds[kind[len("key:"):]] = ranks
			}
		}
	}
	return orders
}

func fieldRanks(keys []string) map[string]int {
	if len(keys) == 0 {
		return nil
	}
	ranks := make(map[string]int, len(keys))
	for index, key := range keys {
		ranks[key] = index
	}
	return ranks
}

// anthropicStartUsage 按 Anthropic 官方字段顺序定义 message_start 的用量对象
type anthropicStartUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	// CacheCreation、ServerToolUse、ServiceTier 与 InferenceGeo 始终输出，后两者可为 null
	CacheCreation struct {
		Ephemeral5mInputTokens int64 `json:"ephemeral_5m_input_tokens"`
		Ephemeral1hInputTokens int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	OutputTokens  int64   `json:"output_tokens"`
	ServerToolUse any     `json:"server_tool_use"`
	ServiceTier   string  `json:"service_tier"`
	InferenceGeo  *string `json:"inference_geo"`
}

// officialOrder 把响应中的动态对象按 protocol 的官方字段顺序编码
func officialOrder(protocol string, value any) orderedValue {
	return orderedValue{value: value, order: fieldOrders[protocol]}
}

// orderedValue 延迟按官方字段顺序写出任意嵌套 map/slice，不构造中间副本
type orderedValue struct {
	value  any
	order  *fieldOrder
	parent string
}

// orderedBufPool 复用 orderedWriter 的编码缓冲，容量超过 64 KiB 时不放回以防常驻大块内存
var orderedBufPool = sync.Pool{New: func() any {
	buf := make([]byte, 0, 4096)
	return &buf
}}

func getOrderedBuf() *[]byte {
	bp := orderedBufPool.Get().(*[]byte)
	*bp = (*bp)[:0]
	return bp
}

func putOrderedBuf(bp *[]byte) {
	if cap(*bp) <= 65536 {
		*bp = (*bp)[:0]
		orderedBufPool.Put(bp)
	}
}

// WriteJSONTo 按官方字段顺序流式写入 w，大内联媒体零拷贝直写不整体缓冲，结尾补换行与 json.Encoder 一致
func (o orderedValue) WriteJSONTo(w io.Writer) error {
	bp := getOrderedBuf()
	sw := orderedWriter{w: w, buf: *bp}
	err := sw.writeValue(o.order, o.value, o.parent)
	if err == nil {
		sw.buf = append(sw.buf, '\n')
		err = sw.flush()
	}
	*bp = sw.buf
	putOrderedBuf(bp)
	return err
}

// writeSSETo 将 orderedValue 编码为单段 SSE 帧写出
func (o orderedValue) writeSSETo(w http.ResponseWriter, event string) error {
	bp := getOrderedBuf()
	frame, err := o.appendSSE(*bp, event)
	if err == nil {
		err = writeSSEFrame(w, frame)
	}
	*bp = frame
	putOrderedBuf(bp)
	return err
}

// appendSSE 把 orderedValue 按官方字段顺序直接编码为一段 SSE 帧追加到 dst，避免 MarshalJSON 与 json.Marshal 二次拷贝
func (o orderedValue) appendSSE(dst []byte, event string) ([]byte, error) {
	if event != "" {
		dst = append(append(append(dst, "event: "...), event...), '\n')
	}
	sw := orderedWriter{buf: append(dst, "data: "...)}
	err := sw.writeValue(o.order, o.value, o.parent)
	return append(sw.buf, "\n\n"...), err
}

// MarshalJSON 复用 orderedWriter 按官方字段顺序编码为单段 JSON 字节切片
func (o orderedValue) MarshalJSON() ([]byte, error) {
	sw := orderedWriter{buf: make([]byte, 0, 256)}
	if err := sw.writeValue(o.order, o.value, o.parent); err != nil {
		return nil, err
	}
	return sw.buf, nil
}

// orderedWriter 统一处理流式直写（w != nil）与字节切片编码（w == nil）
type orderedWriter struct {
	w   io.Writer
	buf []byte
}

func (sw *orderedWriter) flush() error {
	if sw.w == nil || len(sw.buf) == 0 {
		return nil
	}
	_, err := sw.w.Write(sw.buf)
	sw.buf = sw.buf[:0]
	return err
}

// orderedStringChunk 是流式直写时每次转义的字符串字节数
const orderedStringChunk = 32 << 10

// writeLongString 分段转义并写出长字符串，在 UTF-8 字符边界切分
func (sw *orderedWriter) writeLongString(text string) error {
	sw.buf = append(sw.buf, '"')
	for len(text) > 0 {
		end := min(orderedStringChunk, len(text))
		for end < len(text) && end > orderedStringChunk-utf8.UTFMax && !utf8.RuneStart(text[end]) {
			end--
		}
		start := len(sw.buf)
		sw.buf = jsonscan.AppendString(sw.buf, text[:end])
		// 去掉这一段自带的首尾引号
		sw.buf = append(sw.buf[:start], sw.buf[start+1:len(sw.buf)-1]...)
		if err := sw.flush(); err != nil {
			return err
		}
		text = text[end:]
	}
	sw.buf = append(sw.buf, '"')
	return nil
}

func (sw *orderedWriter) maybeFlush() error {
	if sw.w != nil && len(sw.buf) >= 3584 {
		return sw.flush()
	}
	return nil
}

func (sw *orderedWriter) writeValue(order *fieldOrder, value any, parent string) error {
	if value == nil {
		sw.buf = append(sw.buf, "null"...)
		return nil
	}
	if order != nil && len(order.Opaque) > 0 && slices.Contains(order.Opaque, parent) {
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		sw.buf = append(sw.buf, encoded...)
		return sw.maybeFlush()
	}
	switch v := value.(type) {
	case orderedValue:
		return sw.writeValue(v.order, v.value, v.parent)
	case string:
		if sw.w != nil && len(v) > orderedStringChunk {
			return sw.writeLongString(v)
		}
		sw.buf = jsonscan.AppendString(sw.buf, v)
		return sw.maybeFlush()
	case int:
		sw.buf = strconv.AppendInt(sw.buf, int64(v), 10)
		return nil
	case int64:
		sw.buf = strconv.AppendInt(sw.buf, v, 10)
		return nil
	case bool:
		sw.buf = strconv.AppendBool(sw.buf, v)
		return nil
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			abs := math.Abs(v)
			fmtByte := byte('f')
			if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
				fmtByte = 'e'
			}
			sw.buf = strconv.AppendFloat(sw.buf, v, fmtByte, -1, 64)
			return nil
		}
	case []string:
		if v == nil {
			sw.buf = append(sw.buf, "null"...)
			return nil
		}
		sw.buf = append(sw.buf, '[')
		for i, item := range v {
			if i > 0 {
				sw.buf = append(sw.buf, ',')
			}
			sw.buf = jsonscan.AppendString(sw.buf, item)
		}
		sw.buf = append(sw.buf, ']')
		return sw.maybeFlush()
	case aistudio.BlobBase64JSON:
		if sw.w != nil {
			if err := sw.flush(); err != nil {
				return err
			}
			return v.WriteJSONStringTo(sw.w)
		}
		sw.buf = v.AppendJSON(sw.buf)
		return nil
	case map[string]any:
		if v == nil {
			sw.buf = append(sw.buf, "null"...)
			return nil
		}
		var stack [16]string
		keys := stack[:0]
		if len(v) > len(stack) {
			keys = make([]string, 0, len(v))
		}
		for k := range v {
			keys = append(keys, k)
		}
		ranks := order.ranksFor(v, parent)
		slices.SortFunc(keys, func(a, b string) int { return order.compare(ranks, a, b) })
		sw.buf = append(sw.buf, '{')
		for i, key := range keys {
			if i > 0 {
				sw.buf = append(sw.buf, ',')
			}
			sw.buf = jsonscan.AppendString(sw.buf, key)
			sw.buf = append(sw.buf, ':')
			if err := sw.writeValue(order, v[key], key); err != nil {
				return err
			}
		}
		sw.buf = append(sw.buf, '}')
		return sw.maybeFlush()
	case map[string]string:
		if v == nil {
			sw.buf = append(sw.buf, "null"...)
			return nil
		}
		var stack [16]string
		keys := stack[:0]
		if len(v) > len(stack) {
			keys = make([]string, 0, len(v))
		}
		for k := range v {
			keys = append(keys, k)
		}
		ranks := order.ranksForStringMap(v, parent)
		slices.SortFunc(keys, func(a, b string) int { return order.compare(ranks, a, b) })
		sw.buf = append(sw.buf, '{')
		for i, key := range keys {
			if i > 0 {
				sw.buf = append(sw.buf, ',')
			}
			sw.buf = jsonscan.AppendString(sw.buf, key)
			sw.buf = append(sw.buf, ':')
			sw.buf = jsonscan.AppendString(sw.buf, v[key])
		}
		sw.buf = append(sw.buf, '}')
		return sw.maybeFlush()
	case map[string]json.RawMessage:
		if v == nil {
			sw.buf = append(sw.buf, "null"...)
			return nil
		}
		var stack [16]string
		keys := stack[:0]
		if len(v) > len(stack) {
			keys = make([]string, 0, len(v))
		}
		for k := range v {
			keys = append(keys, k)
		}
		ranks := order.ranksForRawMap(v, parent)
		slices.SortFunc(keys, func(a, b string) int { return order.compare(ranks, a, b) })
		sw.buf = append(sw.buf, '{')
		for i, key := range keys {
			if i > 0 {
				sw.buf = append(sw.buf, ',')
			}
			sw.buf = jsonscan.AppendString(sw.buf, key)
			sw.buf = append(sw.buf, ':')
			raw := v[key]
			if len(raw) == 0 {
				sw.buf = append(sw.buf, "null"...)
			} else {
				encoded, err := json.Marshal(raw)
				if err != nil {
					return err
				}
				sw.buf = append(sw.buf, encoded...)
			}
		}
		sw.buf = append(sw.buf, '}')
		return sw.maybeFlush()
	case []any:
		if v == nil {
			sw.buf = append(sw.buf, "null"...)
			return nil
		}
		sw.buf = append(sw.buf, '[')
		for i, item := range v {
			if i > 0 {
				sw.buf = append(sw.buf, ',')
			}
			if err := sw.writeValue(order, item, parent); err != nil {
				return err
			}
		}
		sw.buf = append(sw.buf, ']')
		return sw.maybeFlush()
	case []map[string]any:
		if v == nil {
			sw.buf = append(sw.buf, "null"...)
			return nil
		}
		sw.buf = append(sw.buf, '[')
		for i, item := range v {
			if i > 0 {
				sw.buf = append(sw.buf, ',')
			}
			if err := sw.writeValue(order, item, parent); err != nil {
				return err
			}
		}
		sw.buf = append(sw.buf, ']')
		return sw.maybeFlush()
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	sw.buf = append(sw.buf, encoded...)
	return sw.maybeFlush()
}

// ranksFor 返回对象适用的字段优先级表：Global 优先，TypeFirst 返回 nil，其余依次按 type、object 或父字段名查 Kinds
func (order *fieldOrder) ranksFor(object map[string]any, parent string) map[string]int {
	if order.global != nil {
		return order.global
	}
	if order.TypeFirst {
		return nil
	}
	if name := mapString(object, "type"); name != "" {
		return order.typeKinds[name]
	}
	if name := mapString(object, "object"); name != "" {
		return order.objectKinds[name]
	}
	return order.keyKinds[parent]
}

func (order *fieldOrder) ranksForStringMap(object map[string]string, parent string) map[string]int {
	if order.global != nil {
		return order.global
	}
	if order.TypeFirst {
		return nil
	}
	if name := object["type"]; name != "" {
		return order.typeKinds[name]
	}
	if name := object["object"]; name != "" {
		return order.objectKinds[name]
	}
	return order.keyKinds[parent]
}

func (order *fieldOrder) ranksForRawMap(object map[string]json.RawMessage, parent string) map[string]int {
	if order.global != nil {
		return order.global
	}
	if order.TypeFirst {
		return nil
	}
	if raw := object["type"]; len(raw) > 0 {
		var name string
		if json.Unmarshal(raw, &name) == nil && name != "" {
			return order.typeKinds[name]
		}
	}
	if raw := object["object"]; len(raw) > 0 {
		var name string
		if json.Unmarshal(raw, &name) == nil && name != "" {
			return order.objectKinds[name]
		}
	}
	return order.keyKinds[parent]
}

// compare 比较同一对象中的两个字段：TypeFirst 时 type 置首，表内字段按表序在前，其余按字母序
func (order *fieldOrder) compare(ranks map[string]int, a, b string) int {
	if order.TypeFirst && (a == "type") != (b == "type") {
		if a == "type" {
			return -1
		}
		return 1
	}
	left, leftKnown := ranks[a]
	right, rightKnown := ranks[b]
	switch {
	case leftKnown && rightKnown:
		return left - right
	case leftKnown:
		return -1
	case rightKnown:
		return 1
	}
	return strings.Compare(a, b)
}

// mapString 读取对象中字符串字段的值，原始 JSON 字段按 JSON 字符串解析
func mapString(object map[string]any, field string) string {
	switch value := object[field].(type) {
	case string:
		return value
	case json.RawMessage:
		var name string
		_ = json.Unmarshal(value, &name)
		return name
	}
	return ""
}
