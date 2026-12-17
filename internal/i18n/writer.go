package i18n

import (
	"encoding/json"
	"io"
	"os"
	"strings"
)

// Console 是命令行与控制台日志使用的语言，取自系统语言
var Console = SystemLocale()

// Stdout 与 Stderr 是按 Console 翻译的标准输出与标准错误
var (
	Stdout = Writer(os.Stdout, Console)
	Stderr = Writer(os.Stderr, Console)
)

type writer struct {
	out    io.Writer
	locale string
}

// Writer 返回按 locale 翻译写入内容的写入器：JSON 日志行只翻译含汉字的字符串值，其余文字逐行翻译
func Writer(out io.Writer, locale string) io.Writer {
	if locale == Source {
		return out
	}
	return writer{out: out, locale: locale}
}

// Write 翻译 data 后写出，返回值按原始长度计数
func (current writer) Write(data []byte) (int, error) {
	if !hasNonASCIIBytes(data) {
		return current.out.Write(data)
	}
	text := string(data)
	if !hasHan(text) {
		return current.out.Write(data)
	}
	var out strings.Builder
	out.Grow(len(text) + 32)
	remaining := text
	for {
		line, rest, hasNL := strings.Cut(remaining, "\n")
		if len(line) > 0 && line[0] == '{' && json.Valid([]byte(line)) {
			current.writeTranslatedJSONLine(&out, line)
		} else {
			out.WriteString(Translate(current.locale, line))
		}
		if !hasNL {
			break
		}
		out.WriteByte('\n')
		remaining = rest
	}
	if _, err := io.WriteString(current.out, out.String()); err != nil {
		return 0, err
	}
	return len(data), nil
}

func hasNonASCIIBytes(data []byte) bool {
	for _, b := range data {
		if b >= 0x80 {
			return true
		}
	}
	return false
}

// writeTranslatedJSONLine 扫描已验证合法的 JSON 行，仅对含非 ASCII 或转义的字符串字面量解码并翻译汉字值
func (current writer) writeTranslatedJSONLine(out *strings.Builder, line string) {
	n := len(line)
	last := 0
	for i := 0; i < n; i++ {
		if line[i] != '"' {
			continue
		}
		start := i
		hasNonASCII := false
		hasEscape := false
		i++
		for i < n {
			c := line[i]
			if c == '"' {
				break
			}
			if c == '\\' {
				hasEscape = true
				i += 2
				continue
			}
			if c >= 0x80 {
				hasNonASCII = true
			}
			i++
		}
		if !hasNonASCII && !hasEscape {
			continue
		}
		literal := line[start : i+1]
		var value string
		if hasEscape {
			if json.Unmarshal([]byte(literal), &value) != nil {
				continue
			}
		} else {
			value = line[start+1 : i]
		}
		if !hasHan(value) {
			continue
		}
		out.WriteString(line[last:start])
		writeJSONString(out, Translate(current.locale, value))
		last = i + 1
	}
	out.WriteString(line[last:])
}

// writeJSONString 将 s 编码为不转义 HTML 字符的 JSON 字符串字面量写入 out
func writeJSONString(out *strings.Builder, s string) {
	const hexDigits = "0123456789abcdef"
	out.WriteByte('"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		if start < i {
			out.WriteString(s[start:i])
		}
		switch c {
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			out.WriteString(`\u00`)
			out.WriteByte(hexDigits[c>>4])
			out.WriteByte(hexDigits[c&0xf])
		}
		start = i + 1
	}
	if start < len(s) {
		out.WriteString(s[start:])
	}
	out.WriteByte('"')
}
