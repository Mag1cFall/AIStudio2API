package aistudio

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// speechDirection 匹配描述演绎方式与场景的行标题，这类行不朗读，作为其后各句的风格
var speechDirection = regexp.MustCompile(`(?i)\b(?:style|pace|pacing|tempo|accent|tone|mood|emotion|scene|director['’]?s)\b|风格|風格|语速|語速|语气|語氣|语调|語調|口音|情绪|情緒|情感|氛围|氛圍|场景|場景|スタイル|口調|シーン`)

// speechRemark 匹配标题与备注类的行标题，首个说话人之前的作为风格，之后的连同标题一起朗读
var speechRemark = regexp.MustCompile(`(?i)\b(?:title|chapter|part|step|section|episode|notes?|important|reminder|warning|tips?|setting|location|background|context|profile|directions?|instructions?)\b|标题|標題|第.+[章节節幕集]|步骤|步驟|注意|备注|備註|提示|说明|說明|背景|地点|地點|要求`)

// transcriptHeading 匹配引出台词的小节标题，这一行既不朗读也不是风格
var transcriptHeading = regexp.MustCompile(`(?i)^#*\s*transcript\s*[:：]?$`)

// speechLine 是双人文字中的一行：label 为冒号前的名字，style 为名字后括号里的语气，text 为冒号后的内容，没有名字时都为空
// clock 表示首个冒号两侧都是数字，例如时间与比分
type speechLine struct {
	raw   string
	label string
	style string
	text  string
	clock bool
}

// parseSpeechLine 解析一行双人文字，冒号可为全角，名字可带列表符号与 Markdown 加粗或斜体
func parseSpeechLine(raw string) speechLine {
	line := speechLine{raw: strings.TrimSpace(raw)}
	if transcriptHeading.MatchString(line.raw) {
		return speechLine{}
	}
	at := strings.IndexAny(line.raw, ":：")
	if at <= 0 {
		return line
	}
	_, width := utf8.DecodeRuneInString(line.raw[at:])
	head, text := strings.TrimSpace(line.raw[:at]), line.raw[at+width:]
	left, _ := utf8.DecodeLastRuneInString(line.raw[:at])
	right, _ := utf8.DecodeRuneInString(text)
	if line.clock = unicode.IsDigit(left) && unicode.IsDigit(right); line.clock || strings.HasPrefix(text, "//") {
		return line
	}
	for _, bullet := range []string{"- ", "* ", "• "} {
		head = strings.TrimPrefix(head, bullet)
	}
	label := strings.TrimLeft(head, "*")
	if label != head && !strings.Contains(label, "*") {
		text = strings.TrimLeft(text, "*")
	}
	line.label, line.text = strings.TrimSpace(strings.ReplaceAll(label, "*", "")), strings.TrimSpace(text)
	return line
}

// cutStyle 把“名字 (语气)”或“名字 [语气]”拆成名字与语气
func cutStyle(label string) (string, string) {
	open := strings.IndexAny(label, "([（【")
	last, _ := utf8.DecodeLastRuneInString(label)
	if open <= 0 || !strings.ContainsRune(")]）】", last) {
		return label, ""
	}
	return strings.TrimSpace(label[:open]), strings.Trim(label[open:], "()[]（）【】 ")
}

// speakerNameLike 判断行标题像不像说话人名字：不是说明与备注，以字母开头，不含句中标点，至多三个词，多个词时各词都不以小写字母开头
func speakerNameLike(name string) bool {
	words := strings.Fields(name)
	if len(words) == 0 || len(words) > 3 || strings.ContainsAny(name, ",，。！？!?;；\"“”") || speechDirection.MatchString(name) || speechRemark.MatchString(name) {
		return false
	}
	first, _ := utf8.DecodeRuneInString(words[0])
	return unicode.IsLetter(first) && (len(words) == 1 || !slices.ContainsFunc(words, func(word string) bool {
		initial, _ := utf8.DecodeRuneInString(word)
		return unicode.IsLower(initial)
	}))
}

// speechLabel 统计一个不在配置中的名字：count 为出现的行数，first 为首次出现的行号，spoken 表示同一行有台词
type speechLabel struct {
	name   string
	count  int
	first  int
	spoken bool
}

// speechScript 是一次双人语音的文字：names 为配置的说话人，voices 为文字中的名字（小写）对应的说话人，labels 为不在配置中的名字，dialogue 表示至少有一句标出了说话人
type speechScript struct {
	names    []string
	voices   map[string]string
	labels   map[string]*speechLabel
	dialogue bool
}

// speaker 返回名字对应的说话人，先按配置的原样再不分大小写匹配，没有时为空
func (script *speechScript) speaker(name string) string {
	if slices.Contains(script.names, name) {
		return name
	}
	return script.voices[strings.ToLower(name)]
}

// resolve 返回一行的说话人，名字后的括号不属于配置的名字时移到 line.style
func (script *speechScript) resolve(line *speechLine) string {
	if name := script.speaker(line.label); name != "" || line.label == "" {
		return name
	}
	line.label, line.style = cutStyle(line.label)
	return script.speaker(line.label)
}

// newSpeechScript 通读文字，把不在配置中的名字分给没有台词的说话人，spare 为配置之外还能增加的说话人数
// 名字多于空位时，出现次数多的优先，其次是离首个已配置说话人最近的；其余名字的台词由上一位说话人朗读
func newSpeechScript(contents []Content, speakers []SpeakerVoiceConfig, spare int) *speechScript {
	script := &speechScript{voices: make(map[string]string), labels: make(map[string]*speechLabel)}
	for _, speaker := range speakers {
		name := strings.TrimSpace(speaker.Speaker)
		script.names = append(script.names, name)
		if key := strings.ToLower(name); script.voices[key] == "" {
			script.voices[key] = name
		}
	}
	spoken, row, turn := make(map[string]bool), 0, -1
	observe := func(line speechLine) {
		row++
		if name := script.resolve(&line); name != "" {
			spoken[name] = true
			if turn < 0 {
				turn = row
			}
		} else if speakerNameLike(line.label) {
			key := strings.ToLower(line.label)
			if script.labels[key] == nil {
				script.labels[key] = &speechLabel{name: line.label, first: row}
			}
			script.labels[key].count++
			script.labels[key].spoken = script.labels[key].spoken || line.text != ""
		}
	}
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.SpeechMetadata != nil && part.SpeechMetadata.Speaker != "" {
				observe(speechLine{label: strings.TrimSpace(part.SpeechMetadata.Speaker), text: part.Text})
				continue
			}
			for raw := range strings.SplitSeq(part.Text, "\n") {
				observe(parseSpeechLine(raw))
			}
		}
	}
	var found []*speechLabel
	for _, label := range script.labels {
		if label.spoken || label.count > 1 {
			found = append(found, label)
		}
	}
	distance := func(label *speechLabel) int {
		if turn < 0 {
			return 0
		}
		return max(label.first-turn, turn-label.first)
	}
	slices.SortFunc(found, func(a, b *speechLabel) int {
		return cmp.Or(cmp.Compare(b.count, a.count), cmp.Compare(distance(a), distance(b)), cmp.Compare(a.first, b.first))
	})
	silent := slices.DeleteFunc(slices.Clone(script.names), func(name string) bool { return spoken[name] })
	found = found[:min(len(found), len(silent)+spare)]
	slices.SortFunc(found, func(a, b *speechLabel) int { return cmp.Compare(a.first, b.first) })
	script.dialogue = turn >= 0 || len(found) > 0
	for index, label := range found {
		name := label.name
		if index < len(silent) {
			name = silent[index]
		} else {
			script.names = append(script.names, name)
		}
		script.voices[strings.ToLower(label.name)] = name
	}
	return script
}

// SplitSpeakerSegments 把双人文字拆成带 SpeechMetadata 的分段，并把只有一个的说话人配置补成两个
// 支持 speech_metadata 的模型要求恰好两个说话人、每段文字都标出其中一个，文字按原样朗读；因此每句都归到一个说话人，名字与说明不留在文字里
func SplitSpeakerSegments(contents []Content, speech *SpeechConfig, model Model) ([]Content, *SpeechConfig) {
	if speech == nil || len(speech.Speakers) == 0 {
		return contents, speech
	}
	spare := max(0, 2-len(speech.Speakers))
	script := newSpeechScript(contents, speech.Speakers, spare)
	if spare > 0 {
		if len(script.names) == len(speech.Speakers) {
			script.names = append(script.names, "Speaker 2")
			if strings.EqualFold(script.names[0], "Speaker 2") {
				script.names[1] = "Speaker 1"
			}
		}
		voice := cmp.Or(strings.TrimSpace(model.DefaultVoice), defaultSpeechVoice)
		if strings.EqualFold(voice, strings.TrimSpace(speech.Speakers[0].VoiceName)) {
			voice = defaultSpeechVoice
		}
		padded := *speech
		padded.Speakers = append(slices.Clone(speech.Speakers), SpeakerVoiceConfig{Speaker: script.names[1], VoiceName: voice})
		speech = &padded
	}
	if result := script.split(contents); len(result) > 0 {
		return result, speech
	}
	return script.whole(contents), speech
}

// split 返回按说话人拆开的内容，没有可朗读的文字时为空
func (script *speechScript) split(contents []Content) []Content {
	// current 为正在说话的人，style 为已读到的说明
	current, style := "", ""
	var result []Content
	for _, content := range contents {
		var parts []Part
		for _, part := range content.Parts {
			metadata := part.SpeechMetadata
			if part.Text == "" {
				parts = append(parts, part)
				continue
			}
			if metadata != nil && metadata.Speaker != "" {
				current = cmp.Or(script.speaker(strings.TrimSpace(metadata.Speaker)), current, script.names[0])
				part.SpeechMetadata = &SpeechMetadata{Speaker: current, Style: metadata.Style}
				parts = append(parts, part)
				continue
			}
			own := ""
			if metadata != nil {
				own = metadata.Style
			}
			start := len(parts)
			say := func(speaker, tone, text string) {
				current = speaker
				parts = append(parts, Part{Text: text, SpeechMetadata: &SpeechMetadata{Speaker: speaker, Style: joinLines(own, style, tone)}})
			}
			follow := func(text string) {
				if len(parts) == start {
					say(cmp.Or(current, script.names[0]), "", text)
					return
				}
				parts[len(parts)-1].Text += "\n" + text
			}
			for raw := range strings.SplitSeq(part.Text, "\n") {
				line := parseSpeechLine(raw)
				speaker := script.resolve(&line)
				label := script.labels[strings.ToLower(line.label)]
				switch leading := script.dialogue && current == ""; {
				case speaker != "":
					say(speaker, line.style, line.text)
				case speechDirection.MatchString(line.label):
					style = joinLines(style, line.raw)
				case label != nil && (label.count > 1 || line.text != "" && (leading || !strings.ContainsFunc(line.label, unicode.IsDigit))):
					follow(line.text)
				case leading && (!line.clock || style != ""):
					style = joinLines(style, line.raw)
				default:
					follow(line.raw)
				}
			}
			for index := start; index < len(parts); index++ {
				parts[index].Text = strings.TrimSpace(parts[index].Text)
			}
		}
		parts = slices.DeleteFunc(parts, func(part Part) bool {
			return part.SpeechMetadata != nil && part.Text == ""
		})
		if len(parts) > 0 {
			content.Parts = parts
			result = append(result, content)
		}
	}
	return result
}

// whole 返回全部文字由第一位说话人朗读的内容
func (script *speechScript) whole(contents []Content) []Content {
	result := slices.Clone(contents)
	for index := range result {
		result[index].Parts = slices.Clone(result[index].Parts)
		for position, part := range result[index].Parts {
			if part.Text != "" {
				result[index].Parts[position].SpeechMetadata = &SpeechMetadata{Speaker: script.names[0]}
			}
		}
	}
	return result
}

// joinLines 以换行连接非空的文字
func joinLines(values ...string) string {
	return strings.Join(slices.DeleteFunc(values, func(value string) bool { return value == "" }), "\n")
}
