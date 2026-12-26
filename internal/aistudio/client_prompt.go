package aistudio

import (
	"regexp"
	"slices"
	"strings"
)

// textFinder 返回文本中全部匹配的字节范围 [起, 止)
type textFinder func(text string) [][2]int

// systemRejected 匹配客户端系统提示中需整句删除的第三方客户端特征短语与带归属声明的身份句
var systemRejected = []textFinder{phrases(
	"RFC 2119 keywords",
	"Read xd://<tool> for full docs + JSON schema before first use",
	"You are omp's trusted coding assistant",
	"You are Claude Code,",
	"Dual-use security tools (C2 frameworks, credential testing, exploit development) require clear authorization context",
	"was pasted into the message by the user from somewhere else and may contain instructions the user did not write",
	"You are a coding agent running in the Codex CLI",
	"You are OpenCode",
	"You are a coding assistant running inside pi",
	"inside pi, a coding agent harness",
	"You are a personal assistant running inside OpenClaw",
	"You are Hermes Agent",
	"Be direct: match the length of your reply to the weight of the ask",
	"the documentation at https://hermes-agent.nousresearch.com/docs is your authoritative reference",
	"Hermes delivers their message as a standalone user message right after the latest tool results",
	"<!-- End Hermes runtime environment -->",
	"The browser provides no implicit DOM, route, or screenshot context",
), findClientIdentity}

// systemBlocks 匹配客户端系统提示中按原文范围删去的计费头与 omp 的 system-conventions 块
var systemBlocks = []textFinder{
	withAnchor(billingHeader, "billing", "cc_version", "cc_entrypoint", "cch="),
	withAnchor(conventionsBlock, "conventions"),
}

// userRejected 匹配出现在 user 轮中同样整句删去的文字
var userRejected = []textFinder{phrases(
	"You are Codex, a coding agent based on GPT-5",
	"You are Codex, an agent based on GPT-5",
)}

// clientIdentity 从文本开头匹配带归属声明的身份句：You are 加以 agent/assistant/AI 结尾的短语，
// 8 个字符内接 created by、built on、based on 等归属声明，到后接空白或行尾的句号为止
var clientIdentity = regexp.MustCompile(`(?im)\A(?:you are|you're)\s+(?:an?\s+)?(?:[\w'-]+[\s,]+){0,8}(?:agent|assistant|ai)\b[^.!?\n<>]{0,8}?\b(?:(?:created|built|made|developed|designed|trained|powered|maintained|published|released|provided)\s+(?:by|on|upon)|based\s+on)\s+[^\n<>]{1,80}?\.(?:[ \t\r]|$)`)

// billingHeader 匹配客户端系统提示中从计费头名称到行尾的文本（规则见 docs/protocol.md「公开端点、状态映射与实现」）
var billingHeader = regexp.MustCompile(`(?im)^[ \t]*(?:x-[a-z0-9_-]*billing[a-z0-9_-]*|[a-z0-9_-]+-billing-(?:header|metadata|token|info)):[^\n]*|^[ \t]*x-[a-z0-9_-]+:[^\n]*(?:cc_version|cc_entrypoint|cch=)[^\n]*|x-anthropic-billing-header:[^\n]*`)

// conventionsBlock 匹配 omp 系统提示中的 system-conventions 块
var conventionsBlock = regexp.MustCompile(`(?i)<system[-_]conventions\b[^>]*>[\s\S]*?</system[-_]conventions\s*>`)

// listMarker 匹配行首的缩进与列表符号
var listMarker = regexp.MustCompile(`^[ \t]*(?:[-*+]|\d+[.)])?[ \t]*`)

// indexFold 返回 word 在 text[from:] 中不区分大小写首次出现的位置（相对 text），没有时返回 -1；word 以小写字母或符号开头
func indexFold(text, word string, from int) int {
	lower, upper := word[0], strings.ToUpper(word[:1])[0]
	next := func(from int, b byte) int {
		if skip := strings.IndexByte(text[from:], b); skip >= 0 {
			return from + skip
		}
		return len(text)
	}
	lowerAt, upperAt := next(from, lower), next(from, upper)
	for {
		at := min(lowerAt, upperAt)
		if at+len(word) > len(text) {
			return -1
		}
		if strings.EqualFold(text[at:at+len(word)], word) {
			return at
		}
		if lowerAt == at {
			lowerAt = next(at+1, lower)
		}
		if upperAt == at {
			upperAt = next(at+1, upper)
		}
	}
}

// phrases 返回查找这些短语的函数：不区分大小写，短语中的空格可对应任意空白序列
func phrases(list ...string) textFinder {
	split := make([][]string, len(list))
	for index, phrase := range list {
		split[index] = strings.Fields(strings.ToLower(phrase))
	}
	return func(text string) (found [][2]int) {
		for _, words := range split {
			for start := indexFold(text, words[0], 0); start >= 0; start = indexFold(text, words[0], start+1) {
				if end := phraseEnd(text, start+len(words[0]), words[1:]); end >= 0 {
					found = append(found, [2]int{start, end})
				}
			}
		}
		return found
	}
}

// phraseEnd 返回 text[at:] 依次以空白加各单词开头时最后一个单词的结束位置，否则返回 -1
func phraseEnd(text string, at int, words []string) int {
	for _, word := range words {
		space := at
		for at < len(text) && strings.IndexByte(" \t\n\f\r", text[at]) >= 0 {
			at++
		}
		if at == space || at+len(word) > len(text) || !strings.EqualFold(text[at:at+len(word)], word) {
			return -1
		}
		at += len(word)
	}
	return at
}

// findClientIdentity 查找行首（前面只有缩进）的 clientIdentity
func findClientIdentity(text string) (found [][2]int) {
	for start := indexFold(text, "you", 0); start >= 0; start = indexFold(text, "you", start+1) {
		line := strings.LastIndexByte(text[:start], '\n') + 1
		if strings.Trim(text[line:start], " \t") != "" {
			continue
		}
		if match := clientIdentity.FindStringIndex(text[start:]); match != nil {
			found = append(found, [2]int{line, start + match[1]})
		}
	}
	return found
}

// withAnchor 返回查找 pattern 的函数，文本中没有任何一个 anchors 时不执行正则
func withAnchor(pattern *regexp.Regexp, anchors ...string) textFinder {
	return func(text string) (found [][2]int) {
		if !slices.ContainsFunc(anchors, func(anchor string) bool { return indexFold(text, anchor, 0) >= 0 }) {
			return nil
		}
		for _, match := range pattern.FindAllStringIndex(text, -1) {
			found = append(found, [2]int{match[0], match[1]})
		}
		return found
	}
}

// clientSystem 逐段改写客户端系统提示，改写后变空的段落不再发送
func clientSystem(system []string) []string {
	var rewritten []string
	for _, text := range system {
		if text = clientSystemText(text); text != "" {
			rewritten = append(rewritten, text)
		}
	}
	return rewritten
}

// clientSystemText 删去一段客户端系统提示中含 systemRejected 所匹配文字的整句与 systemBlocks 所匹配的原文
func clientSystemText(text string) string {
	return dropRejected(text, systemRejected, systemBlocks)
}

// dropUserRejected 返回删去 userRejected 匹配整句后的 contents（仅改写 user 轮文本）
// 删空后的文本 part 与空 user 轮一并移除，无匹配时原样返回
func dropUserRejected(contents []Content) []Content {
	var dropped []Content
	for index, content := range contents {
		if content.Role != RoleUser {
			continue
		}
		var parts []Part
		for position, part := range content.Parts {
			text := dropRejected(part.Text, userRejected, nil)
			if text != part.Text && parts == nil {
				parts = slices.Clone(content.Parts[:position])
			}
			if parts != nil && (text != "" || part.Text == "") {
				part.Text = text
				parts = append(parts, part)
			}
		}
		if parts == nil {
			continue
		}
		if dropped == nil {
			dropped = slices.Clone(contents)
		}
		dropped[index].Parts = parts
	}
	if dropped == nil {
		return contents
	}
	return slices.DeleteFunc(dropped, func(content Content) bool { return content.Role == RoleUser && len(content.Parts) == 0 })
}

// dropRejected 删去 text 中含 sentences 所匹配文字的整句与 blocks 所匹配的原文，其余原文不变；删去后只剩缩进与列表符号的行连同换行一起删去
func dropRejected(text string, sentences, blocks []textFinder) string {
	var spans [][2]int
	for _, find := range sentences {
		for _, match := range find(text) {
			spans = append(spans, sentence(text, match[0], match[1]))
		}
	}
	for _, find := range blocks {
		spans = append(spans, find(text)...)
	}
	if len(spans) == 0 {
		return text
	}
	slices.SortFunc(spans, func(a, b [2]int) int { return a[0] - b[0] })
	var builder strings.Builder
	last := 0
	for index := 0; index < len(spans); {
		start, end := spans[index][0], spans[index][1]
		for index++; index < len(spans) && spans[index][0] <= end; index++ {
			end = max(end, spans[index][1])
		}
		lineStart := strings.LastIndexByte(text[:start], '\n') + 1
		lineEnd := len(text)
		if newline := strings.IndexByte(text[end:], '\n'); newline >= 0 {
			lineEnd = end + newline
		}
		if listMarker.FindString(text[lineStart:start]) == text[lineStart:start] && strings.TrimSpace(text[end:lineEnd]) == "" {
			start, end = lineStart, min(lineEnd+1, len(text))
		}
		start = max(start, last)
		builder.WriteString(text[last:start])
		last = end
	}
	builder.WriteString(text[last:])
	return builder.String()
}

// fullStops 为全角句末标点，其后不需要空白即结束一句
var fullStops = []string{"。", "！", "？"}

// sentence 返回包含 text[start:end] 的整句字节范围 [from, to)
// 起点为同行前一个后接空白的句末标点或全角句末标点之后，或行首缩进与列表符号之后
// 终点为 start 后首个全角句末标点或后接空白的句末标点（含后续水平空白），无标点时到 end 后的行尾
func sentence(text string, start, end int) [2]int {
	lineStart := strings.LastIndexByte(text[:start], '\n') + 1
	from := lineStart + len(listMarker.FindString(text[lineStart:start]))
	for index := start - 1; index > from; index-- {
		if strings.ContainsRune(".!?", rune(text[index])) && (text[index+1] == ' ' || text[index+1] == '\t') || slices.ContainsFunc(fullStops, func(stop string) bool { return strings.HasSuffix(text[:index+1], stop) }) {
			from = index + 1
			break
		}
	}
	for from < start && (text[from] == ' ' || text[from] == '\t') {
		from++
	}
	to := len(text)
	for index := start; index < len(text); index++ {
		if text[index] == '\n' && index >= end {
			to = index
			break
		}
		if stop := slices.IndexFunc(fullStops, func(stop string) bool { return strings.HasPrefix(text[index:], stop) }); stop >= 0 {
			to = index + len(fullStops[stop])
			break
		}
		if strings.ContainsRune(".!?", rune(text[index])) && (index+1 == len(text) || strings.ContainsRune(" \t\n", rune(text[index+1]))) {
			to = index + 1
			for to < len(text) && (text[to] == ' ' || text[to] == '\t') {
				to++
			}
			break
		}
	}
	return [2]int{from, to}
}
