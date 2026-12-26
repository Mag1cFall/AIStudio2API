// Package i18n 按翻译表把服务生成的简体中文文案换成界面语言
package i18n

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

// Source 是服务文案的原文语言
const Source = "zh-CN"

// Locales 是界面与命令行支持的语言
var Locales = []string{"zh-CN", "zh-TW", "en", "ja", "ko", "fr", "de"}

// separators 是整句没有匹配时依次尝试的列表切分符，各段分别翻译
var separators = []string{"\n", " | ", "; ", "；"}

// wrappers 是错误链的切分符，在第一次出现处拆成外层说明与内层原因
var wrappers = []string{": ", "："}

// halfWidth 是全角切分符在不用全角标点的语言中的写法
var halfWidth = map[string]string{"；": "; ", "：": ": "}

type verbKind uint8

const (
	verbAnyLazy verbKind = iota
	verbAnyGreedy
	verbInt
	verbHex
	verbQuoted
)

// templateEntry 是一条含占位符格式串的字面量切分、动词类型与译文
type templateEntry struct {
	lits   []string
	verbs  []verbKind
	anchor string
	weight int
	text   string
}

// plainEntry 是一条不含占位符的整句文案及其译文，用于前缀回退匹配
type plainEntry struct {
	anchor string
	weight int
	text   string
}

// catalog 是一种语言按具体程度排序的翻译规则
type catalog struct {
	exact     map[string]string
	plains    []plainEntry
	templates []templateEntry
	wide      bool
}

var (
	catalogMu sync.Mutex
	catalogs  = map[string]*catalog{}
)

// Messages 返回 locale 的翻译表原文，键为格式串，值为带编号占位符的译文
func Messages(locale string) ([]byte, bool) {
	data, err := fs.ReadFile(messagesFS(), "messages/"+locale+".json")
	return data, err == nil
}

// messagesGzip 是各语言翻译表的 gzip 内容，首次使用时压缩
var messagesGzip sync.Map

// MessagesGzip 返回 locale 翻译表的 gzip 内容
func MessagesGzip(locale string) ([]byte, bool) {
	if packed, ok := messagesGzip.Load(locale); ok {
		return packed.([]byte), true
	}
	raw, ok := Messages(locale)
	if !ok {
		return nil, false
	}
	var buffer bytes.Buffer
	writer, _ := gzip.NewWriterLevel(&buffer, gzip.BestCompression)
	_, _ = writer.Write(raw)
	_ = writer.Close()
	messagesGzip.Store(locale, buffer.Bytes())
	return buffer.Bytes(), true
}

// Translate 返回 text 在 locale 下的译文，简体中文、不含汉字或没有匹配的文案原样返回
func Translate(locale, text string) string {
	if locale == Source || !hasHan(text) {
		return text
	}
	current := load(locale)
	if current == nil {
		return text
	}
	return current.translate(text)
}

// scanVerb 匹配 Go 格式串 s[i:] 开头的单个格式动词，返回结束下标、动词末字节与是否命中
func scanVerb(s string, i int) (int, byte, bool) {
	n := len(s)
	if i >= n || s[i] != '%' {
		return 0, 0, false
	}
	j := i + 1
	if j < n && s[j] == '[' {
		k := j + 1
		for k < n && s[k] >= '0' && s[k] <= '9' {
			k++
		}
		if k > j+1 && k < n && s[k] == ']' {
			j = k + 1
		}
	}
	for j < n && (s[j] == '-' || s[j] == '+' || s[j] == '#' || s[j] == ' ' || s[j] == '0') {
		j++
	}
	for j < n && s[j] >= '0' && s[j] <= '9' {
		j++
	}
	if j < n && s[j] == '.' {
		j++
		for j < n && s[j] >= '0' && s[j] <= '9' {
			j++
		}
	}
	if j < n && ((s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z') || s[j] == '%') {
		return j + 1, s[j], true
	}
	return 0, 0, false
}

// parseTemplate 把格式串拆成字面片段与动词序列，返回字面片段、动词类型、最长字面片段与字面字符数
func parseTemplate(template string) ([]string, []verbKind, string, int) {
	var lits []string
	var verbs []verbKind
	var literal strings.Builder
	anchor, weight := "", 0
	flush := func() {
		seg := literal.String()
		rlen := len([]rune(seg))
		if rlen > len([]rune(anchor)) {
			anchor = seg
		}
		weight += rlen
		lits = append(lits, seg)
		literal.Reset()
	}
	for i := 0; i < len(template); {
		if template[i] == '%' {
			if end, ch, ok := scanVerb(template, i); ok {
				if end-i == 2 && ch == '%' {
					literal.WriteByte('%')
					i = end
					continue
				}
				flush()
				switch ch {
				case 'd':
					verbs = append(verbs, verbInt)
				case 'x':
					verbs = append(verbs, verbHex)
				case 'q':
					verbs = append(verbs, verbQuoted)
				default:
					if i == 0 {
						verbs = append(verbs, verbAnyGreedy)
					} else {
						verbs = append(verbs, verbAnyLazy)
					}
				}
				i = end
				continue
			}
		}
		literal.WriteByte(template[i])
		i++
	}
	flush()
	return lits, verbs, anchor, weight
}

func load(locale string) *catalog {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	if current, ok := catalogs[locale]; ok {
		return current
	}
	data, ok := Messages(locale)
	var table map[string]string
	if !ok || json.Unmarshal(data, &table) != nil {
		catalogs[locale] = nil
		return nil
	}
	current := &catalog{
		exact: make(map[string]string, len(table)/2),
		wide:  locale == "zh-TW" || locale == "ja",
	}
	for template, text := range table {
		lits, verbs, anchor, weight := parseTemplate(template)
		if len(verbs) == 0 {
			current.exact[anchor] = text
			current.plains = append(current.plains, plainEntry{anchor: anchor, weight: weight, text: text})
		} else {
			current.templates = append(current.templates, templateEntry{lits: lits, verbs: verbs, anchor: anchor, weight: weight, text: text})
		}
	}
	slices.SortFunc(current.plains, func(a, b plainEntry) int {
		if d := b.weight - a.weight; d != 0 {
			return d
		}
		return cmp.Compare(a.anchor, b.anchor)
	})
	slices.SortFunc(current.templates, func(a, b templateEntry) int {
		if d := b.weight - a.weight; d != 0 {
			return d
		}
		return cmp.Compare(a.anchor, b.anchor)
	})
	catalogs[locale] = current
	return current
}

func matchInt(s string, pos int) (int, bool) {
	i := pos
	if i < len(s) && s[i] == '-' {
		i++
	}
	start := i
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i, i > start
}

func matchHex(s string, pos int) (int, bool) {
	i := pos
	for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || (s[i] >= 'a' && s[i] <= 'f')) {
		i++
	}
	return i, i > pos
}

func matchQuoted(s string, pos int) (int, bool) {
	if pos >= len(s) || s[pos] != '"' {
		return 0, false
	}
	for i := pos + 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			if i >= len(s) || s[i] == '\n' {
				return 0, false
			}
			continue
		}
		if s[i] == '"' {
			return i + 1, true
		}
	}
	return 0, false
}

// matchTemplate 按解析后的字面片段与动词规则匹配整句，并把捕获片段写入 groups
func matchTemplate(text string, item *templateEntry, groups []string) bool {
	if !strings.HasPrefix(text, item.lits[0]) {
		return false
	}
	return matchStep(text, len(item.lits[0]), item, 0, groups)
}

func matchStep(text string, pos int, item *templateEntry, idx int, groups []string) bool {
	kind := item.verbs[idx]
	nextLit := item.lits[idx+1]
	isLast := idx+1 == len(item.verbs)

	switch kind {
	case verbInt, verbHex, verbQuoted:
		var end int
		var ok bool
		if kind == verbInt {
			end, ok = matchInt(text, pos)
		} else if kind == verbHex {
			end, ok = matchHex(text, pos)
		} else {
			end, ok = matchQuoted(text, pos)
		}
		if !ok {
			return false
		}
		if kind == verbQuoted {
			if isLast {
				if text[end:] == nextLit {
					groups[idx] = text[pos:end]
					return true
				}
				return false
			}
			if strings.HasPrefix(text[end:], nextLit) {
				groups[idx] = text[pos:end]
				return matchStep(text, end+len(nextLit), item, idx+1, groups)
			}
			return false
		}
		minEnd := pos + 1
		if kind == verbInt && text[pos] == '-' {
			minEnd = pos + 2
		}
		for e := end; e >= minEnd; e-- {
			if isLast {
				if text[e:] == nextLit {
					groups[idx] = text[pos:e]
					return true
				}
			} else if strings.HasPrefix(text[e:], nextLit) {
				groups[idx] = text[pos:e]
				if matchStep(text, e+len(nextLit), item, idx+1, groups) {
					return true
				}
			}
		}
		return false

	case verbAnyGreedy:
		if isLast {
			if strings.HasSuffix(text[pos:], nextLit) {
				groups[idx] = text[pos : len(text)-len(nextLit)]
				return true
			}
			return false
		}
		if nextLit == "" {
			for e := len(text); e >= pos; e-- {
				groups[idx] = text[pos:e]
				if matchStep(text, e, item, idx+1, groups) {
					return true
				}
			}
			return false
		}
		limit := len(text)
		for limit >= pos {
			off := strings.LastIndex(text[pos:limit], nextLit)
			if off < 0 {
				return false
			}
			e := pos + off
			groups[idx] = text[pos:e]
			if matchStep(text, e+len(nextLit), item, idx+1, groups) {
				return true
			}
			limit = e + len(nextLit) - 1
		}
		return false

	default:
		if isLast {
			if strings.HasSuffix(text[pos:], nextLit) {
				groups[idx] = text[pos : len(text)-len(nextLit)]
				return true
			}
			return false
		}
		if nextLit == "" {
			for e := pos; e <= len(text); e++ {
				groups[idx] = text[pos:e]
				if matchStep(text, e, item, idx+1, groups) {
					return true
				}
			}
			return false
		}
		searchFrom := pos
		for searchFrom <= len(text) {
			off := strings.Index(text[searchFrom:], nextLit)
			if off < 0 {
				return false
			}
			e := searchFrom + off
			groups[idx] = text[pos:e]
			if matchStep(text, e+len(nextLit), item, idx+1, groups) {
				return true
			}
			searchFrom = e + 1
		}
		return false
	}
}

// renderPlaceholders 把译文中的编号占位符 {n} 替换为递归翻译后的捕获片段
func renderPlaceholders(tmpl string, groups []string, translate func(string) string) string {
	if !strings.ContainsRune(tmpl, '{') {
		return tmpl
	}
	var out strings.Builder
	out.Grow(len(tmpl))
	for i := 0; i < len(tmpl); {
		if tmpl[i] == '{' {
			j := i + 1
			for j < len(tmpl) && tmpl[j] >= '0' && tmpl[j] <= '9' {
				j++
			}
			if j > i+1 && j < len(tmpl) && tmpl[j] == '}' {
				idx, _ := strconv.Atoi(tmpl[i+1 : j])
				if idx < len(groups) {
					out.WriteString(translate(groups[idx]))
					i = j + 1
					continue
				}
			}
		}
		out.WriteByte(tmpl[i])
		i++
	}
	return out.String()
}

// translate 按整句匹配格式串翻译，没有匹配时拆分后逐段翻译
func (current *catalog) translate(text string) string {
	if !hasHan(text) {
		return text
	}
	if translated, ok := current.exact[text]; ok {
		return translated
	}
	var groupBuf [8]string
	for i := range current.templates {
		item := &current.templates[i]
		if item.anchor != "" && !strings.Contains(text, item.anchor) {
			continue
		}
		groups := groupBuf[:len(item.verbs)]
		if len(item.verbs) > len(groupBuf) {
			groups = make([]string, len(item.verbs))
		}
		if !matchTemplate(text, item, groups) {
			continue
		}
		return renderPlaceholders(item.text, groups, current.translate)
	}
	if trimmed := strings.TrimSpace(text); trimmed != text {
		start := strings.Index(text, trimmed)
		return text[:start] + current.translate(trimmed) + text[start+len(trimmed):]
	}
	for _, separator := range separators {
		if parts := strings.Split(text, separator); len(parts) > 1 {
			for index, part := range parts {
				parts[index] = current.translate(part)
			}
			return strings.Join(parts, current.punctuation(separator))
		}
	}
	for _, wrapper := range wrappers {
		if outer, inner, ok := strings.Cut(text, wrapper); ok {
			return current.translate(outer) + current.punctuation(wrapper) + current.translate(inner)
		}
	}
	for _, item := range current.plains {
		if strings.HasPrefix(text, item.anchor+" ") {
			return item.text + " " + current.translate(text[len(item.anchor)+1:])
		}
	}
	return text
}

func (current *catalog) punctuation(separator string) string {
	if half, ok := halfWidth[separator]; ok && !current.wide {
		return half
	}
	return separator
}

func hasHan(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return unicode.Is(unicode.Han, r) })
}

// Match 返回与语言标签最接近的支持语言，简体中文变体为 zh-CN，繁体中文变体为 zh-TW，其余按语言主标签选择，都不支持时返回空字符串
func Match(tag string) string {
	tag = strings.ReplaceAll(strings.TrimSpace(strings.SplitN(tag, ".", 2)[0]), "_", "-")
	lower := strings.ToLower(tag)
	switch {
	case lower == "zh-tw" || lower == "zh-hk" || lower == "zh-mo" || strings.HasPrefix(lower, "zh-hant"):
		return "zh-TW"
	case lower == "zh" || strings.HasPrefix(lower, "zh-"):
		return "zh-CN"
	}
	primary, _, _ := strings.Cut(lower, "-")
	if slices.Contains(Locales, primary) {
		return primary
	}
	return ""
}
