package aistudio

import (
	_ "embed"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

const (
	userMessageRewriteTraditional = "traditional"
	userMessageRewriteMartian     = "martian"
)

// userMessageRewriteReplyInstruction 是用户消息改写开启时追加到系统指令的回复语言要求，繁体中文与火星文模式共用
const userMessageRewriteReplyInstruction = "User messages may be converted to Traditional Chinese or Martian Chinese (Huoxingwen) for transmission. Understand their intended meaning and always write your reply in Simplified Chinese, ignoring the converted characters in user messages, unless the user explicitly asks you to reply in another language or script."

//go:embed martian_table.tsv
var martianTableTSV string

// s2tConverter 实现 OpenCC s2t 标准转换，由 openCCS2T 懒初始化后完全只读且并发安全
// 先归一化兼容表意文字，再按最长匹配转换词组与单字，并原样跳过完整表意文字描述序列（IDS）
// maxLenBMP 按 BMP 码位 [0..65535] 记录最长键字节数，饱和哨兵值 255 表示回退到全表 maxLen
type s2tConverter struct {
	norm         map[string]string
	normBMP      [65536]bool
	normASCII    bool
	normNonBMP   bool
	table        map[string]string
	maxLenBMP    [65536]uint8
	maxLenNonBMP int
	maxLen       int
}

// openCCS2T 懒加载 zstd 压缩词典（空行分隔兼容表意文字归一化表与 s2t 转换表）并构建只读转换器
var openCCS2T = sync.OnceValues(func() (*s2tConverter, error) {
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	dictBytes, err := s2tDictBytes()
	if err != nil {
		return nil, err
	}
	raw, err := decoder.DecodeAll(dictBytes, nil)
	decoder.Close()
	if err != nil {
		return nil, err
	}
	conv := &s2tConverter{
		norm:  make(map[string]string, 1024),
		table: make(map[string]string, 54000),
	}
	indexKey := func(k string) {
		if len(k) > conv.maxLen {
			conv.maxLen = len(k)
		}
		r, _ := utf8.DecodeRuneInString(k)
		if r >= 0 && r < 65536 {
			clamped := min(len(k), 255)
			if uint8(clamped) > conv.maxLenBMP[r] {
				conv.maxLenBMP[r] = uint8(clamped)
			}
		} else if len(k) > conv.maxLenNonBMP {
			conv.maxLenNonBMP = len(k)
		}
	}
	inConv := false
	for line := range strings.SplitSeq(string(raw), "\n") {
		if !inConv {
			if line == "" {
				inConv = true
				continue
			}
			if k, v, ok := strings.Cut(line, "\t"); ok {
				conv.norm[k] = v
				r, _ := utf8.DecodeRuneInString(k)
				if r >= 0 && r < 65536 {
					conv.normBMP[r] = true
					if r < utf8.RuneSelf {
						conv.normASCII = true
					}
				} else {
					conv.normNonBMP = true
				}
			}
			continue
		}
		if line == "" {
			continue
		}
		if k, v, ok := strings.Cut(line, "\t"); ok {
			conv.table[k] = v
			indexKey(k)
		} else {
			conv.table[line] = line
			indexKey(line)
		}
	}
	return conv, nil
})

// idsArity 返回 Unicode 表意文字描述字符（U+2FF0..U+2FFF）所需操作数个数（1..3），非描述字符返回 0
func idsArity(r rune) int {
	switch {
	case r == 0x2FF2 || r == 0x2FF3:
		return 3
	case r == 0x2FFE || r == 0x2FFF:
		return 1
	case r >= 0x2FF0 && r <= 0x2FFD:
		return 2
	}
	return 0
}

func idsLen(s string, depth int, runes *int) (int, bool) {
	if len(s) == 0 || depth == 0 || *runes >= 64 {
		return 0, false
	}
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError && size <= 1 {
		return 0, false
	}
	*runes++
	if *runes == 1 && idsArity(r) == 0 {
		return 0, false
	}
	off := size
	for range idsArity(r) {
		n, ok := idsLen(s[off:], depth-1, runes)
		if !ok {
			return 0, false
		}
		off += n
	}
	return off, true
}

// skipIDSLen 在 r 位于 IDS 范围且能构成合法完整序列（深度 <=16、总字符 <=64）时返回整段字节长度，否则返回 size
func skipIDSLen(s string, r rune, size int) int {
	if r < 0x2FF0 || r > 0x2FFF {
		return size
	}
	runes := 0
	if n, ok := idsLen(s, 16, &runes); ok {
		return n
	}
	return size
}

// Convert 按 OpenCC s2t 规则把简体中文转为繁体中文，并发安全
func (c *s2tConverter) Convert(text string) string {
	if len(c.norm) > 0 {
		var nb strings.Builder
		normed := false
		for i := 0; i < len(text); {
			if b := text[i]; b < utf8.RuneSelf {
				if !c.normASCII || !c.normBMP[b] {
					if normed {
						nb.WriteByte(b)
					}
					i++
					continue
				}
			}
			r, size := utf8.DecodeRuneInString(text[i:])
			if r >= 0x2FF0 && r <= 0x2FFF {
				n := skipIDSLen(text[i:], r, size)
				if normed {
					nb.WriteString(text[i : i+n])
				}
				i += n
				continue
			}
			mayNorm := c.normNonBMP
			if r >= 0 && r < 65536 {
				mayNorm = c.normBMP[r]
			}
			if mayNorm {
				if rep, ok := c.norm[text[i:i+size]]; ok {
					if !normed {
						nb.Grow(len(text))
						nb.WriteString(text[:i])
						normed = true
					}
					nb.WriteString(rep)
					i += size
					continue
				}
			}
			if normed {
				nb.WriteString(text[i : i+size])
			}
			i += size
		}
		if normed {
			text = nb.String()
		}
	}
	var builder strings.Builder
	changed := false
	for i := 0; i < len(text); {
		var r rune
		var size, limit int
		if b := text[i]; b < utf8.RuneSelf {
			limit = int(c.maxLenBMP[b])
			if limit == 0 {
				if changed {
					builder.WriteByte(b)
				}
				i++
				continue
			}
			r, size = rune(b), 1
		} else {
			r, size = utf8.DecodeRuneInString(text[i:])
			if r >= 0x2FF0 && r <= 0x2FFF {
				n := skipIDSLen(text[i:], r, size)
				if changed {
					builder.WriteString(text[i : i+n])
				}
				i += n
				continue
			}
			if r >= 0 && r < 65536 {
				limit = int(c.maxLenBMP[r])
				if limit == 255 {
					limit = c.maxLen
				}
			} else {
				limit = c.maxLenNonBMP
			}
			if limit == 0 {
				if changed {
					builder.WriteString(text[i : i+size])
				}
				i += size
				continue
			}
		}
		if limit == size {
			if rep, ok := c.table[text[i:i+size]]; ok {
				if rep != text[i:i+size] && !changed {
					builder.Grow(len(text))
					builder.WriteString(text[:i])
					changed = true
				}
				if changed {
					builder.WriteString(rep)
				}
			} else if changed {
				builder.WriteString(text[i : i+size])
			}
			i += size
			continue
		}
		end := min(len(text), i+limit)
		matched := false
		for j := end; j > i; {
			if rep, ok := c.table[text[i:j]]; ok {
				if rep != text[i:j] && !changed {
					builder.Grow(len(text))
					builder.WriteString(text[:i])
					changed = true
				}
				if changed {
					builder.WriteString(rep)
				}
				i = j
				matched = true
				break
			}
			_, rs := utf8.DecodeLastRuneInString(text[i:j])
			j -= rs
		}
		if !matched {
			if changed {
				builder.WriteString(text[i : i+size])
			}
			i += size
		}
	}
	if changed {
		return builder.String()
	}
	return text
}

// martianTable 懒加载火星文码表为只读字符映射（每行记录原字简繁变体与唯一替换字），并发安全
var martianTable = sync.OnceValue(func() map[rune]rune {
	lines := strings.Split(strings.TrimRight(martianTableTSV, "\r\n"), "\n")
	table := make(map[rune]rune, len(lines)*2)
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		sources, targetText, ok := strings.Cut(line, "\t")
		if !ok || sources == "" || targetText == "" {
			continue
		}
		target := []rune(targetText)[0]
		for _, r := range sources {
			table[r] = target
		}
	}
	return table
})

// convertMartian 先经 OpenCC s2t 消歧，再按火星文码表逐字替换，表外生僻字保留繁体且不改动 ASCII 与标点
func convertMartian(text string, converter *s2tConverter) string {
	converted := converter.Convert(text)
	table := martianTable()
	var builder strings.Builder
	for i, r := range converted {
		mapped, ok := table[r]
		if !ok || mapped == r {
			if builder.Len() > 0 {
				builder.WriteRune(r)
			}
			continue
		}
		if builder.Len() == 0 {
			builder.Grow(len(converted))
			builder.WriteString(converted[:i])
		}
		builder.WriteRune(mapped)
	}
	if builder.Len() > 0 {
		return builder.String()
	}
	return converted
}

// chineseRewriteEligible 判断本次生成是否启用用户消息文字改写
func chineseRewriteEligible(request GenerateRequest, entry modelEntry) bool {
	switch request.UserMessageRewrite {
	case userMessageRewriteTraditional, userMessageRewriteMartian:
		return !nonTextGeneration(request, entry)
	default:
		return false
	}
}

// applyChineseRewrite 按配置模式改写用户消息中的中文并追加简体中文回复系统指令，保留模型历史回答、非文本块与调用方入参
func applyChineseRewrite(request GenerateRequest) (GenerateRequest, error) {
	converter, err := openCCS2T()
	if err != nil {
		return request, err
	}
	convert := converter.Convert
	if request.UserMessageRewrite == userMessageRewriteMartian {
		convert = func(text string) string {
			return convertMartian(text, converter)
		}
	}
	var contents []Content
	for index, content := range request.Contents {
		if content.Role != RoleUser {
			continue
		}
		var parts []Part
		for partIndex, part := range content.Parts {
			if part.Text == "" || part.Thought {
				continue
			}
			converted := convert(part.Text)
			if converted == part.Text {
				continue
			}
			if parts == nil {
				parts = slices.Clone(content.Parts)
			}
			parts[partIndex].Text = converted
		}
		if parts != nil {
			if contents == nil {
				contents = slices.Clone(request.Contents)
			}
			contents[index].Parts = parts
		}
	}
	if contents != nil {
		request.Contents = contents
	}
	instruction := userMessageRewriteReplyInstruction
	if len(request.System) > 0 {
		instruction = "\n" + instruction
	}
	request.System = appendSystem(request.System, instruction)
	return request, nil
}
