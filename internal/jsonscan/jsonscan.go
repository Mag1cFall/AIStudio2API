// Package jsonscan 提供面向大媒体帧与流式编码的零拷贝 JSON 扫描、切分与字符串追加函数
package jsonscan

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
)

const hexDigits = "0123456789abcdef"

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func trimSpace(b []byte) []byte {
	start := 0
	for start < len(b) && isSpace(b[start]) {
		start++
	}
	end := len(b)
	for end > start && isSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

// StringEnd 返回从 from 开始的 JSON 字符串内容之后结束引号的位置
// from 为开引号之后的第一个字节；若字符串未闭合返回 false
func StringEnd(body []byte, from int) (int, bool) {
	for pos := from; pos < len(body); {
		rel := bytes.IndexByte(body[pos:], '"')
		if rel < 0 {
			return 0, false
		}
		quote := pos + rel
		slashes := 0
		for back := quote - 1; back >= from && body[back] == '\\'; back-- {
			slashes++
		}
		if slashes&1 == 0 {
			return quote, true
		}
		pos = quote + 1
	}
	return 0, false
}

// SplitArray 零拷贝切分顶层 JSON 数组元素，返回与 raw 共用底层字节、容量截断至元素末尾的切片
func SplitArray(raw []byte) ([]json.RawMessage, bool) {
	return SplitArrayAppend(raw, nil)
}

// SplitArrayAppend 将顶层 JSON 数组的各元素零拷贝追加到 dst 之后返回，raw 非合法数组顶层结构时返回 false
// 每个元素容量截断至自身末尾以防覆盖 raw；嵌套深度超过 64 时回退 json.Unmarshal
func SplitArrayAppend(raw []byte, dst []json.RawMessage) ([]json.RawMessage, bool) {
	trimmed := trimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return nil, false
	}
	var stack [64]byte
	depth := 0
	start := 1
	initial := len(dst)
	values := dst
	n := len(trimmed)
	for pos := 1; pos < n; pos++ {
		switch trimmed[pos] {
		case '"':
			end, ok := StringEnd(trimmed, pos+1)
			if !ok {
				return nil, false
			}
			pos = end
		case '[', '{':
			if depth >= len(stack) {
				var parsed []json.RawMessage
				if json.Unmarshal(trimmed, &parsed) != nil {
					return nil, false
				}
				return append(dst, parsed...), true
			}
			if trimmed[pos] == '[' {
				stack[depth] = ']'
			} else {
				stack[depth] = '}'
			}
			depth++
		case ']', '}':
			if depth > 0 {
				depth--
				if stack[depth] != trimmed[pos] {
					return nil, false
				}
				continue
			}
			if trimmed[pos] != ']' || pos != n-1 {
				return nil, false
			}
			elem := trimSpace(trimmed[start:pos])
			if len(elem) == 0 {
				if len(values) > initial {
					return nil, false
				}
				return values, true
			}
			values = append(values, elem[:len(elem):len(elem)])
			return values, true
		case ',':
			if depth == 0 {
				elem := trimSpace(trimmed[start:pos])
				if len(elem) == 0 {
					return nil, false
				}
				values = append(values, elem[:len(elem):len(elem)])
				start = pos + 1
			}
		}
	}
	return nil, false
}

// FirstString 读取顶层 JSON 数组的第一个字符串元素并反转义；首元素不是字符串或 JSON 无效时返回 false
func FirstString(raw []byte) (string, bool) {
	trimmed := trimSpace(raw)
	if len(trimmed) < 3 || trimmed[0] != '[' {
		return "", false
	}
	rest := trimSpace(trimmed[1:])
	if len(rest) == 0 || rest[0] != '"' {
		return "", false
	}
	end, ok := StringEnd(rest, 1)
	if !ok {
		return "", false
	}
	var value string
	if json.Unmarshal(rest[:end+1], &value) != nil {
		return "", false
	}
	return value, true
}

// onceOptions 与 encoding/json 的默认选项相同，只是解码前不先扫描一遍整份输入核对语法
var onceOptions = jsonv2.JoinOptions(json.DefaultOptionsV1(), json.ReportErrorsWithLegacySemantics(false))

// Unmarshal 一遍扫描解码 raw，成功时结果与 json.Unmarshal 相同
// 失败时 target 可能已写入一部分，需要 json.Unmarshal 的错误时由调用方重新解码
func Unmarshal(raw []byte, target any) error {
	return jsonv2.Unmarshal(raw, target, onceOptions)
}

// String 返回 JSON 字符串 raw 的值，与 json.Unmarshal 到 string 相同；raw 不是字符串时返回 false
// raw 须是已通过语法校验、首尾没有空白的单个 JSON 值
func String(raw []byte) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' {
		return "", false
	}
	body := raw[1 : len(raw)-1]
	if !utf8.Valid(body) {
		var value string
		return value, json.Unmarshal(raw, &value) == nil
	}
	escape := bytes.IndexByte(body, '\\')
	if escape < 0 {
		return string(body), true
	}
	value := make([]byte, 0, len(body))
	for ; escape >= 0; escape = bytes.IndexByte(body, '\\') {
		value = append(value, body[:escape]...)
		char := body[escape+1]
		body = body[escape+2:]
		switch char {
		case 'b':
			char = '\b'
		case 'f':
			char = '\f'
		case 'n':
			char = '\n'
		case 'r':
			char = '\r'
		case 't':
			char = '\t'
		case 'u':
			r := hexRune(body)
			body = body[4:]
			if utf16.IsSurrogate(r) {
				pair := rune(utf8.RuneError)
				if len(body) >= 6 && body[0] == '\\' && body[1] == 'u' {
					pair = utf16.DecodeRune(r, hexRune(body[2:]))
				}
				if r = pair; r != utf8.RuneError {
					body = body[6:]
				}
			}
			value = utf8.AppendRune(value, r)
			continue
		}
		value = append(value, char)
	}
	value = append(value, body...)
	return unsafe.String(unsafe.SliceData(value), len(value)), true
}

// hexRune 返回 digits 开头 4 位十六进制数字表示的 UTF-16 码元
func hexRune(digits []byte) rune {
	value, _ := strconv.ParseUint(string(digits[:4]), 16, 16)
	return rune(value)
}

// ValidArray 校验 JSON 字节合法性，与 json.Valid 等价
// 长度 >= 4096 且以 '[' 开头的纯数组帧走 SIMD 字符串扫描，遇对象、\u 转义、浮点或深度 >= 64 时回退 json.Valid
func ValidArray(raw []byte) bool {
	n := len(raw)
	if n < 4096 {
		return json.Valid(raw)
	}
	i := 0
	for i < n && isSpace(raw[i]) {
		i++
	}
	if i >= n || raw[i] != '[' {
		return json.Valid(raw)
	}
	const maxDepth = 64
	depth := 1
	i++
	expectValue := true
	allowEmptyArray := true
	for i < n {
		for i < n && isSpace(raw[i]) {
			i++
		}
		if i >= n {
			return false
		}
		c := raw[i]
		if expectValue {
			if c == ']' {
				if !allowEmptyArray {
					return false
				}
				depth--
				i++
				if depth == 0 {
					goto done
				}
				expectValue = false
				allowEmptyArray = false
				continue
			}
			allowEmptyArray = false
			switch c {
			case '[':
				if depth >= maxDepth {
					return json.Valid(raw)
				}
				depth++
				i++
				expectValue = true
				allowEmptyArray = true
			case '"':
				i++
				for {
					if i >= n {
						return false
					}
					if skip := base64simd.ScanJSONSafeASCIIBytes(raw[i:]); skip > 0 {
						i += skip
						if i >= n {
							return false
						}
					}
					switch raw[i] {
					case '"':
						i++
						goto stringDone
					case '\\':
						if i+1 >= n {
							return false
						}
						switch raw[i+1] {
						case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
							i += 2
						default:
							return json.Valid(raw)
						}
					default:
						if raw[i] < 0x20 {
							return false
						}
						// ScanJSONSafeASCIIBytes 也会在 < > & 和 >=0x80 处停下，这些字节在 JSON 字符串中合法，推进下标避免死循环
						i++
						for i < n && (raw[i] >= 0x80 || raw[i] == '<' || raw[i] == '>' || raw[i] == '&') {
							i++
						}
					}
				}
			stringDone:
				expectValue = false
			case 'n':
				if i+4 <= n && raw[i+1] == 'u' && raw[i+2] == 'l' && raw[i+3] == 'l' {
					i += 4
					expectValue = false
				} else {
					return json.Valid(raw)
				}
			case 't':
				if i+4 <= n && raw[i+1] == 'r' && raw[i+2] == 'u' && raw[i+3] == 'e' {
					i += 4
					expectValue = false
				} else {
					return json.Valid(raw)
				}
			case 'f':
				if i+5 <= n && raw[i+1] == 'a' && raw[i+2] == 'l' && raw[i+3] == 's' && raw[i+4] == 'e' {
					i += 5
					expectValue = false
				} else {
					return json.Valid(raw)
				}
			case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
				if c == '-' {
					i++
					if i >= n || raw[i] < '0' || raw[i] > '9' {
						return false
					}
				}
				if raw[i] == '0' {
					i++
				} else {
					for i < n && raw[i] >= '0' && raw[i] <= '9' {
						i++
					}
				}
				if i < n && (raw[i] == '.' || raw[i] == 'e' || raw[i] == 'E') {
					return json.Valid(raw)
				}
				expectValue = false
			default:
				return json.Valid(raw)
			}
		} else {
			switch c {
			case ',':
				i++
				expectValue = true
				allowEmptyArray = false
			case ']':
				depth--
				i++
				if depth == 0 {
					goto done
				}
			default:
				return false
			}
		}
	}
done:
	if depth != 0 {
		return false
	}
	for i < n && isSpace(raw[i]) {
		i++
	}
	return i == n
}

// AppendString 追加与 encoding/json.Marshal（默认 HTML 转义）逐字节相同的 JSON 字符串
// 转义引号、反斜杠、控制字符、HTML 字符（< > &）与 U+2028 / U+2029，无效 UTF-8 替换为 U+FFFD
func AppendString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&' {
				if len(s)-i >= 32 {
					i += base64simd.ScanJSONSafeASCII(s[i:])
				} else {
					i++
				}
				continue
			}
			dst = append(dst, s[start:i]...)
			switch b {
			case '"', '\\':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, "\ufffd"...)
			i += size
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			dst = append(dst, s[start:i]...)
			dst = append(dst, `\u202`...)
			dst = append(dst, hexDigits[r&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// ExtractLargeBase64Field 摘出指定字段下长度不小于 minLen 且通过标准 Base64 校验的大字符串值
// 摘出值替换为 markerPrefix + 序号 + __"（markerPrefix 须自带开引号），返回新 JSON 与零拷贝 Base64 切片
// 原文出现 markerPrefix 冲突或无匹配项时返回 false
func ExtractLargeBase64Field(body []byte, fieldName string, minLen int, markerPrefix string) ([]byte, [][]byte, bool) {
	fieldBytes := []byte(fieldName)
	markerBytes := []byte(markerPrefix)
	var blobs [][]byte
	var out []byte
	lastCopy := 0
	pos := 0
	n := len(body)
	for pos < n {
		rel := bytes.IndexByte(body[pos:], '"')
		if rel < 0 {
			break
		}
		strStart := pos + rel
		strEnd, ok := StringEnd(body, strStart+1)
		if !ok {
			return nil, nil, false
		}
		pos = strEnd + 1
		if !bytes.Equal(body[strStart+1:strEnd], fieldBytes) {
			continue
		}
		cur := pos
		for cur < n && isSpace(body[cur]) {
			cur++
		}
		if cur >= n || body[cur] != ':' {
			continue
		}
		cur++
		for cur < n && isSpace(body[cur]) {
			cur++
		}
		if cur >= n || body[cur] != '"' {
			continue
		}
		valStart := cur
		valEnd, ok := StringEnd(body, valStart+1)
		if !ok {
			return nil, nil, false
		}
		pos = valEnd + 1
		inner := body[valStart+1 : valEnd]
		if len(inner) < minLen || !base64simd.Validate(inner) {
			continue
		}
		if out == nil {
			out = make([]byte, 0, 4096)
		}
		chunk := body[lastCopy:valStart]
		if bytes.Contains(chunk, markerBytes) {
			return nil, nil, false
		}
		out = append(out, chunk...)
		out = append(out, markerBytes...)
		out = strconv.AppendInt(out, int64(len(blobs)), 10)
		out = append(out, `__"`...)
		blobs = append(blobs, inner)
		lastCopy = valEnd + 1
	}
	if len(blobs) == 0 {
		return nil, nil, false
	}
	tail := body[lastCopy:]
	if bytes.Contains(tail, markerBytes) {
		return nil, nil, false
	}
	out = append(out, tail...)
	return out, blobs, true
}
