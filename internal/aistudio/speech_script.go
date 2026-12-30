package aistudio

import (
	"cmp"
	_ "embed" // 读入 speech_directions.txt
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// speechDirections 是各语言中描述演绎方式与场景的行标题，每行为“语言: 标题|标题”，均为小写
// ? 表示它也可能由角色说出口，后面是带句末标点的一句话时照常朗读；?? 表示它另有人名或日常含义，只在后面至多三个词时当作说明；常用来报出数值与消息的词不在其中
//
//go:embed speech_directions.txt
var speechDirections string

// directionTitles 返回 speechDirections 中的全部标题，值为其后 ? 的个数
var directionTitles = sync.OnceValue(func() map[string]int {
	result := make(map[string]int)
	for line := range strings.Lines(speechDirections) {
		_, titles, _ := strings.Cut(strings.TrimSpace(line), ": ")
		for title := range strings.SplitSeq(titles, "|") {
			name := strings.TrimRight(title, "?")
			result[foldTitle(name)] = len(title) - len(name)
		}
	}
	return result
})

// titleFold 统一小写后仍不同的字母：土耳其语与阿塞拜疆语的 ı、希腊语词尾的 ς
var titleFold = strings.NewReplacer("ı", "i", "\u0307", "", "ς", "σ")

// foldTitle 返回不分大小写比较用的标题
func foldTitle(title string) string {
	return titleFold.Replace(strings.ToLower(title))
}

// directionWord 匹配含有英文、中文或日文说明用词的行标题，例如 Overall Tone、情绪变化要求、シーン転換
var directionWord = regexp.MustCompile(`(?:^|[^\p{L}\p{N}_]|[\p{Han}\p{Hiragana}\p{Katakana}])(?:style|pace|pacing|tempo|accent|tone|mood|emotion|scene|director['’]?s)(?:$|[^\p{L}\p{N}_]|[\p{Han}\p{Hiragana}\p{Katakana}])|风格|風格|语速|語速|语气|語氣|语调|語調|口音|情绪|情緒|情感|氛围|氛圍|场景|場景|スタイル|口調|シーン`)

// spokenPhrase 匹配读起来是一句话而不是标题的文字：英文的代词、冠词、系动词与介词，中文的代词、副词、助词与动词，日文的代词、指示词与说明用词后的助词，以及引号与代码符号
var spokenPhrase = regexp.MustCompile(`(?:^|[^\p{L}])(?:i|me|my|you|your|he|his|him|she|her|we|our|us|they|their|them|it|its|the|a|an|this|that|these|those|what|which|who|how|here|there|when|is|are|was|were|be|been|am|has|have|had|do|does|did|don|not|no|can|could|will|would|should|must|let|with|without|by|from|at|in|into|about|like|so|too|very|such|more|another|up|down|during|before|after)(?:$|[^\p{L}])` +
	`|[我你您他她它們们这這那哪谁誰着吗嗎呢吧啊太很真不没沒别別请請被让讓给給是在有就都又还還再听聽看瞧用从從里裡随隨时時了]|之[间間]|一[种種下点點样樣]|[说說提谈談]到` +
	`|(?:スタイル|口調|シーン)\s*(?:[はがをにもだ]|って|から|じゃ|なの|で[はも])|[こそあど]の|んな|いつ|さっき|次の|最後の|[君僕私俺彼]|["“”「」{}=<>]`)

// titleCompound 匹配含有 spokenPhrase 中的字、但也用在标题里的词，例如 都市、酒吧、内在、健太の、Ramp-up
var titleCompound = regexp.MustCompile(`\p{L}+-\p{L}+|\bus accent|太[のさ郎]|着き|[ぁ-んァ-ヶー][別時]|都[市会會]|[酒网網]吧|[还還]原|真[实實空挚摯]|[内內]在|[特固]有|[视視][听聽]|用[词詞语語户戶]|[专專通]用|シーン用|私[密人]|不[安満满滿気]|[别別][れ扭]|[终終]了|[时時][间間代机機空]|[即瞬实實小][时時]|[时時]的`)

// spokenEnding 匹配以“的”修饰说明用词结尾的标题，可能是说明（老陈的语气），也可能是一句话（奇怪的口音）
var spokenEnding = regexp.MustCompile(`的[^\s]{0,8}(?:风格|風格|语速|語速|语气|語氣|语调|語調|口音|情绪|情緒|情感|氛围|氛圍|场景|場景)$`)

// directionJoint 匹配行标题中并列几项之间的连接，例如 Tone & Pace、风格/语速
var directionJoint = regexp.MustCompile(`\s*[/&+,，、|]\s*|\s+(?:and|und|et|y|e|и|і|en|og|och|ve|dan|và)\s+|[和与與]`)

// speechRemark 匹配标题与备注类的行标题，首个说话人之前的作为风格，之后的连同标题一起朗读
var speechRemark = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:title|chapter|part|step|section|episode|notes?|important|reminder|warning|tips?|setting|location|background|context|profile|directions?|instructions?)(?:$|[^\p{L}\p{N}_])|标题|標題|第.+[章节節幕集]|步骤|步驟|注意|备注|備註|提示|说明|說明|背景|地点|地點|要求`)

// transcriptHeading 匹配引出台词的小节标题，这一行既不朗读也不是风格
var transcriptHeading = regexp.MustCompile(`(?i)^[#*\s]*transcript[*\s]*[:：]?[*\s]*$`)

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

// speakerNameLike 判断行标题像不像说话人名字：不含说明用词与备注，以字母开头，不含句中标点，至多三个词，多个词时各词都不以小写字母开头
func speakerNameLike(name string) bool {
	words := strings.Fields(name)
	if len(words) == 0 || len(words) > 3 || strings.ContainsAny(name, ",，。！？!?;；\"“”") || directionWord.MatchString(strings.ToLower(name)) || speechRemark.MatchString(name) {
		return false
	}
	first, _ := utf8.DecodeRuneInString(words[0])
	return unicode.IsLetter(first) && (len(words) == 1 || !slices.ContainsFunc(words, func(word string) bool {
		initial, _ := utf8.DecodeRuneInString(word)
		return unicode.IsLower(initial)
	}))
}

// speechLabel 统计一个不在配置中的名字：count 为出现的行数，first 为首次出现的行号，spoken 表示同一行有台词，toned 表示名字后或台词开头有括号写的语气
type speechLabel struct {
	name   string
	count  int
	first  int
	spoken bool
	toned  bool
}

// speechScript 是一次双人语音的文字：names 为配置的说话人，voices 为文字中的名字（小写）对应的说话人，labels 为不在配置中的名字，dialogue 表示至少有一句标出了说话人，prose 表示有标题不含说明用词的文字
type speechScript struct {
	names    []string
	voices   map[string]string
	labels   map[string]*speechLabel
	dialogue bool
	prose    bool
	// punctuated 表示已配置说话人的台词都有句末标点
	punctuated bool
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

// directs 判断一行是否为描述演绎方式与场景的说明：标题含说明用词而不是一句话（编号与符号之外至多五个词），或并列的每一项都在词表中；标题可带编号、括号与说话人的名字（Jane's tone、小红的语气）
func (script *speechScript) directs(line speechLine) bool {
	label, remark := cutStyle(foldTitle(strings.TrimLeft(line.label, "([（【>#_ \t")))
	for _, name := range script.names {
		for _, mark := range []string{"'s ", "’s ", "的", "の"} {
			label = strings.TrimPrefix(label, foldTitle(name)+mark)
		}
	}
	words := slices.DeleteFunc(strings.Fields(label), func(word string) bool { return !strings.ContainsFunc(word, unicode.IsLetter) })
	if directionWord.MatchString(label) && len(words) <= 5 && !spokenPhrase.MatchString(titleCompound.ReplaceAllString(label, " ")) && (remark+line.style != "" || !spokenEnding.MatchString(label) || script.describes(line.text, 1)) {
		return true
	}
	titled := func(title string) bool {
		doubt, known := directionTitles()[strings.TrimSpace(strings.TrimRightFunc(title, func(letter rune) bool { return unicode.IsDigit(letter) || unicode.IsSpace(letter) || letter == '#' }))]
		return known && script.describes(line.text, doubt)
	}
	return titled(label) || !slices.ContainsFunc(directionJoint.Split(label, -1), func(title string) bool { return !titled(title) })
}

// unspaced 是不以空格分词的文字
var unspaced = []*unicode.RangeTable{unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar, unicode.Tibetan}

// closing 返回文字结尾的标点，忽略其后的引号与括号，没有标点时为 0
func closing(text string) rune {
	last, _ := utf8.DecodeLastRuneInString(strings.TrimRight(text, "\"'”’»」』)）]*_ "))
	if unicode.IsPunct(last) {
		return last
	}
	return 0
}

// describes 判断词表中的标题之后的文字是描述而不是数值或一句话，doubt 为标题后 ? 的个数：没有时只排除数字开头的数值；其余不以感叹号或问号结尾，且至多三个词（不以空格分词的文字为十个字），一个 ? 时还包括台词都有句末标点而它没有
func (script *speechScript) describes(text string, doubt int) bool {
	if first, _ := utf8.DecodeRuneInString(text); unicode.IsDigit(first) {
		return false
	}
	mark, words := closing(text), len(strings.Fields(text))
	if strings.ContainsFunc(text, func(letter rune) bool { return unicode.In(letter, unspaced...) }) {
		words = (utf8.RuneCountInString(text) + 2) / 3
	}
	return doubt == 0 || !strings.ContainsRune("!?！？؟", mark) && (words <= 3 || doubt == 1 && mark == 0 && script.punctuated)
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
	// plain 为首行没有标题的文字的行号
	spoken, row, turn, plain := make(map[string]bool), 0, -1, 0
	observe := func(line speechLine) {
		row++
		if plain == 0 && line.label == "" && line.raw != "" {
			plain = row
		}
		script.prose = script.prose || line.raw != "" && !directionWord.MatchString(strings.ToLower(line.label))
		if name := script.resolve(&line); name != "" {
			spoken[name] = true
			if turn < 0 {
				turn = row
			}
		} else if !script.directs(line) && speakerNameLike(line.label) {
			key := strings.ToLower(line.label)
			if script.labels[key] == nil {
				script.labels[key] = &speechLabel{name: line.label, first: row}
			}
			script.labels[key].count++
			script.labels[key].spoken = script.labels[key].spoken || line.text != ""
			script.labels[key].toned = script.labels[key].toned || line.style != "" || strings.IndexAny(line.text, "([（【") == 0
		}
	}
	var lines []speechLine
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.SpeechMetadata != nil && part.SpeechMetadata.Speaker != "" {
				lines = append(lines, speechLine{label: strings.TrimSpace(part.SpeechMetadata.Speaker), text: part.Text})
				continue
			}
			for raw := range strings.SplitSeq(part.Text, "\n") {
				lines = append(lines, parseSpeechLine(raw))
			}
		}
	}
	turns := slices.DeleteFunc(slices.Clone(lines), func(line speechLine) bool { return script.resolve(&line) == "" || line.text == "" })
	script.punctuated = len(turns) > 0 && !slices.ContainsFunc(turns, func(line speechLine) bool { return closing(line.text) == 0 })
	for _, line := range lines {
		observe(line)
	}
	var found []*speechLabel
	for _, label := range script.labels {
		if label.spoken || label.count > 1 {
			found = append(found, label)
		}
	}
	// 没有一句标出已配置的说话人时，句子之后唯一一行带标题、又没有写语气的文字与前面是一段话，标题不是名字，连同标题朗读
	if turn < 0 && len(found) == 1 && found[0].count == 1 && !found[0].toned && plain > 0 && plain < found[0].first {
		found = nil
		clear(script.labels)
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

// inlineDirections 把对话中间的说明行移到下一句台词之前的方括号里，单独成行时 3.1 会漏念或重复其后的台词
func (script *speechScript) inlineDirections(transcript string) string {
	var lines, directions []string
	for raw := range strings.SplitSeq(transcript, "\n") {
		line := parseSpeechLine(raw)
		switch speaker := script.resolve(&line); {
		case speaker == "" && script.directs(line):
			directions = append(directions, line.raw)
			continue
		case speaker != "" && line.text != "" && len(directions) > 0:
			at := strings.LastIndex(raw, line.text)
			raw = raw[:at] + "[" + strings.Join(directions, ". ") + "] " + raw[at:]
			directions = nil
		}
		lines = append(lines, raw)
	}
	return strings.Join(append(lines, directions...), "\n")
}

// transcriptStart 返回首句台词在文字中的位置，没有标出说话人时为 0
func (script *speechScript) transcriptStart(text string) int {
	at := 0
	for raw := range strings.SplitAfterSeq(text, "\n") {
		line := parseSpeechLine(raw)
		speaker := script.resolve(&line)
		if label := script.labels[strings.ToLower(line.label)]; speaker != "" || label != nil && line.text != "" {
			return at
		}
		at += len(raw)
	}
	return 0
}

// cutTranscript 把文字分成引出台词的小节标题之前、标题与其后的台词，没有标题时 heading 为空、全部文字为 transcript
func cutTranscript(text string) (directions, heading, transcript string) {
	at := 0
	for raw := range strings.SplitAfterSeq(text, "\n") {
		if transcriptHeading.MatchString(strings.TrimSpace(raw)) {
			return text[:at], raw, text[at+len(raw):]
		}
		at += len(raw)
	}
	return "", "", text
}

// liftDirections 把台词标题之前的说明移到各段的风格，文字只留台词
func liftDirections(contents []Content) []Content {
	// last 为最后一段有台词的文字的序号，其后的标题没有引出台词，按原文朗读
	last, position := 0, 0
	for _, content := range contents {
		for _, part := range content.Parts {
			position++
			if _, _, transcript := cutTranscript(part.Text); strings.TrimSpace(transcript) != "" {
				last = position
			}
		}
	}
	style, position := "", 0
	result := slices.Clone(contents)
	for index, content := range result {
		var parts []Part
		for _, part := range content.Parts {
			position++
			directions, heading, transcript := cutTranscript(part.Text)
			if heading != "" && position <= last {
				style, part.Text = joinLines(style, strings.TrimSpace(directions)), strings.TrimSpace(transcript)
				if part.Text == "" {
					continue
				}
			}
			if part.Text != "" && style != "" {
				metadata := SpeechMetadata{}
				if part.SpeechMetadata != nil {
					metadata = *part.SpeechMetadata
				}
				metadata.Style = joinLines(metadata.Style, style)
				part.SpeechMetadata = &metadata
			}
			parts = append(parts, part)
		}
		result[index].Parts = parts
	}
	return slices.DeleteFunc(result, func(content Content) bool { return len(content.Parts) == 0 })
}

// SplitSpeakerSegments 把双人文字拆成带 SpeechMetadata 的分段，并把只有一个的说话人配置补成两个
// 支持 speech_metadata 的模型要求恰好两个说话人、每段文字都标出其中一个，文字按原样朗读；因此每句都归到一个说话人，名字与说明不留在文字里
func SplitSpeakerSegments(contents []Content, speech *SpeechConfig, model Model) ([]Content, *SpeechConfig) {
	if speech == nil {
		return contents, speech
	}
	if len(speech.Speakers) == 0 {
		return liftDirections(contents), speech
	}
	spare := max(0, 2-len(speech.Speakers))
	script := newSpeechScript(contents, speech.Speakers, spare)
	if !script.dialogue {
		contents = liftDirections(contents)
	}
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
	if script.dialogue || script.prose {
		if result := script.split(contents); len(result) > 0 {
			return result, speech
		}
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
				case script.directs(line):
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
