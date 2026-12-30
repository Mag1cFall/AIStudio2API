package aistudio

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// spokenTitles 是会由角色说出口的行标题：提醒、日程、数值、消息、人名与含说明用词的句子
var spokenTitles = []string{
	"Monday", "Reminder", "Price", "Speed", "Tomorrow", "Dr. Lee", "Tom", "Narrator", "She said", "I love your style", "Here's the scene", "My tone",
	"Важно", "Понедельник", "Скорость", "Моё настроение", "Importante", "Tu estilo", "Prezzo", "Attention", "Ton père", "Débit",
	"Geschwindigkeit", "Dein Ton", "Prędkość", "Hız", "Tốc độ", "Harga", "월요일", "속도", "तापमान", "गति", "السعر", "مهم", "ราคา",
	"重要", "旁白", "他的语气很冲", "这个场景真美", "明日", "君の口調は変だ",
}

// dialogueTexts 是说话人的台词，有的含冒号与说明用词
var dialogueTexts = []string{
	"Good morning, the train leaves at nine.", "Style: I never had any.", "ok", "Он пришёл в 10:30.", "Настроение: отличное!", "Merci, à demain.",
	"你听这个语气：太冲了。", "場面：ここだ", "안녕하세요", "صباح الخير.", "https://example.com/style?tone=1", "The mood: great, the tone: better.",
}

// decorate 以随机的装饰写出一行“标题: 文字”
func decorate(random *rand.Rand, title, text string) string {
	colon := []string{": ", ":", "：", " : "}[random.IntN(4)]
	switch random.IntN(6) {
	case 0:
		return "**" + title + strings.TrimSpace(colon) + "** " + text
	case 1:
		return "*" + title + "*" + colon + text
	case 2:
		return "- " + title + colon + text
	case 3:
		return "  " + title + colon + text + "  "
	}
	return title + colon + text
}

// splitScript 以两位说话人拆分文字，返回各段
func splitScript(speakers []string, lines ...string) []Part {
	speech := &SpeechConfig{Speakers: []SpeakerVoiceConfig{{Speaker: speakers[0], VoiceName: "Kore"}, {Speaker: speakers[1], VoiceName: "Zephyr"}}}
	contents, _ := SplitSpeakerSegments([]Content{{Role: RoleUser, Parts: []Part{{Text: strings.Join(lines, "\n")}}}}, speech, Model{})
	var parts []Part
	for _, content := range contents {
		parts = append(parts, content.Parts...)
	}
	return parts
}

// TestSpeechScriptSpeaksEveryLine 核对任意排列的双人文字中，已配置说话人的台词都由本人念出，标题不是说明的行都由上一位念出，次数与顺序不变，再次拆分结果不变
// 第二位说话人没有台词时，出现次数最多、其次最先出现的未配置名字由第二位念出
func TestSpeechScriptSpeaksEveryLine(t *testing.T) {
	random := rand.New(rand.NewPCG(453, 1))
	pairs := [][]string{{"Joe", "Jane"}, {"Speaker 1", "Speaker 2"}, {"Варенька", "Митя"}, {"小明", "小红"}, {"Scene", "Стиль"}, {"Tone", "말투"}}
	names, phrases := []string{"Tom", "Narrator", "Dr. Lee", "旁白"}, []string{"She said", "他的语气很冲"}
	type turn struct{ title, text string }
	assigned := 0
	for range 20000 {
		speakers := pairs[random.IntN(len(pairs))]
		speech := &SpeechConfig{Speakers: []SpeakerVoiceConfig{{Speaker: speakers[0], VoiceName: "Kore"}, {Speaker: speakers[1], VoiceName: "Zephyr"}}}
		turns, titles := []turn{{speakers[0], "Start."}}, slices.Concat(names, phrases)
		if random.IntN(2) == 0 {
			turns, titles = append(turns, turn{speakers[1], "Go."}), spokenTitles
		}
		for range 1 + random.IntN(6) {
			title := titles[random.IntN(len(titles))]
			if speaker := random.IntN(5); speaker < 2 {
				title = speakers[speaker]
			}
			turns = append(turns, turn{title, dialogueTexts[random.IntN(len(dialogueTexts))]})
		}
		// guest 为由第二位说话人念出的未配置名字
		guest, most := "", 0
		if !slices.ContainsFunc(turns, func(line turn) bool { return line.title == speakers[1] }) {
			for _, line := range turns {
				count := len(slices.DeleteFunc(slices.Clone(turns), func(other turn) bool { return other.title != line.title }))
				if slices.Contains(names, line.title) && count > most {
					guest, most = line.title, count
				}
			}
		}
		if guest != "" {
			assigned++
		}
		var lines, want []string
		current := ""
		for _, line := range turns {
			switch line.title {
			case speakers[0], speakers[1]:
				current = line.title
			case guest:
				current = speakers[1]
			}
			lines, want = append(lines, decorate(random, line.title, line.text)), append(want, current+": "+line.text)
		}
		contents, _ := SplitSpeakerSegments([]Content{{Role: RoleUser, Parts: []Part{{Text: strings.Join(lines, "\n")}}}}, speech, Model{})
		var got []string
		for _, part := range contents[0].Parts {
			for line := range strings.SplitSeq(part.Text, "\n") {
				got = append(got, part.SpeechMetadata.Speaker+": "+line)
			}
		}
		same := len(got) == len(want)
		for index := 0; same && index < len(got); index++ {
			// 说话人与未配置的名字不念，标题读起来是一句话的行连同标题念出
			speaker, text, _ := strings.Cut(want[index], ": ")
			title := turns[index].title
			same = got[index] == want[index] || !slices.Contains(speakers, title) && !slices.Contains(names, title) && strings.HasPrefix(got[index], speaker+": ") && strings.HasSuffix(got[index], text)
		}
		if !same {
			t.Fatalf("%s\n得到 %q\n应为 %q", strings.Join(lines, "\n"), got, want)
		}
		if again, _ := SplitSpeakerSegments(contents, speech, Model{}); !reflect.DeepEqual(again, contents) {
			t.Fatalf("%s\n再次拆分得到 %+v", strings.Join(lines, "\n"), again)
		}
	}
	if assigned < 1000 {
		t.Errorf("未配置的名字由第二位念出的脚本只有 %d 个", assigned)
	}
}

// TestSpeechDirectionTitlesBecomeStyle 核对词表中每个标题的行都作为下一句的风格，不进入台词；与说话人同名的标题不当作说明，会由角色说出口的标题不在词表中
func TestSpeechDirectionTitlesBecomeStyle(t *testing.T) {
	random := rand.New(rand.NewPCG(453, 2))
	titles := []string{"Style", "Overall Tone", "Tone & Pace", "Scene 2", "Jane's tone", "语气要求", "风格/语速", "シーン転換", "Director's Notes"}
	for title := range directionTitles() {
		titles = append(titles, title)
	}
	for _, title := range spokenTitles {
		if _, known := directionTitles()[foldTitle(title)]; known {
			t.Errorf("词表中的标题 %q 会由角色说出口", title)
		}
	}
	for _, title := range titles {
		for _, name := range []string{title, strings.ToUpper(title), title + " 2"} {
			line := decorate(random, name, "Slow.")
			parts := splitScript([]string{"Joe", "Jane"}, "Joe: Hi.", line, "Jane: Hello.")
			if len(parts) != 2 || parts[0].Text != "Hi." || parts[1].Text != "Hello." || parts[1].SpeechMetadata.Style != strings.TrimSpace(line) {
				t.Errorf("%q：得到 %+v", line, parts)
			}
		}
		parts := splitScript([]string{"Joe", title}, "Joe: Hi.", title+": Slow.")
		if len(parts) != 2 || parts[1].Text != "Slow." || parts[1].SpeechMetadata.Speaker != title {
			t.Errorf("说话人名为 %q：得到 %+v", title, parts)
		}
	}
}

// TestSpeechAmbiguousTitles 核对也是人名或有日常含义的标题按其后的文字判断，数值与一句话照常念出
func TestSpeechAmbiguousTitles(t *testing.T) {
	for _, test := range []struct{ line, spoken string }{
		{"Ton: ja.", "ja."},
		{"Stimmung: angespannt", ""},
		{"Stimmung: Zwölf dafür und drei dagegen.", "Zwölf dafür und drei dagegen."},
		{"Настроение: тревожное", ""},
		{"Настроение: отличное!", "отличное!"},
		{"Темп: 120 ударов в минуту", "120 ударов в минуту"},
		{"[Стиль: шёпотом и медленно]", ""},
		{"СТИЛЬ (Joe): шёпотом", ""},
		{"穏やかな口調で：ゆっくり話す。", ""},
		{"語りスタイル：静かに。", ""},
		{"健太の口調：静かに。", ""},
		{"最後のシーンが：最高だった。", "最後のシーンが：最高だった。"},
		{"老陈的语气（沧桑疲惫）：沙哑。", ""},
		{"現代都會風格：霓虹燈與雨聲。", ""},
		{"小李的嘲讽语气：阴阳怪气", ""},
		{"王经理说话Style：慢条斯理。", ""},
		{"奇怪的口音：你是哪里人？", "奇怪的口音：你是哪里人？"},
		{"Scene 5 Tone & Pace Notes: quiet, slow.", ""},
	} {
		parts := splitScript([]string{"Joe", "Jane"}, "Joe: Hi.", test.line, "Jane: Hello.")
		if got := strings.TrimPrefix(strings.TrimPrefix(parts[0].Text, "Hi."), "\n"); len(parts) != 2 || got != test.spoken || (parts[1].SpeechMetadata.Style == "") == (test.spoken == "") {
			t.Errorf("%q：得到 %+v", test.line, parts)
		}
	}
}

// TestSpeechPassageKeepsTitle 核对没有标出说话人的短文整段朗读：句子之后的一行标题不当作名字，标题与它前面的句子都念出，旧模型的台词小节标题写在全文之前
func TestSpeechPassageKeepsTitle(t *testing.T) {
	speech := &SpeechConfig{Speakers: []SpeakerVoiceConfig{{Speaker: "Joe", VoiceName: "Kore"}, {Speaker: "Jane", VoiceName: "Zephyr"}}}
	for _, line := range []string{"Price: 100 dollars.", "Monday: gym", "Важно: возьми паспорт.", "价格：一百元。", "One thing: bring your passport."} {
		for _, passage := range []string{
			"Hello.\n" + line,
			"Hello.\nGood morning.\n" + line,
			"Hello.\n" + line + "\nSee you.",
		} {
			if parts := splitScript([]string{"Joe", "Jane"}, passage); len(parts) != 1 || parts[0].Text != passage || parts[0].SpeechMetadata.Speaker != "Joe" || parts[0].SpeechMetadata.Style != "" {
				t.Errorf("%q：得到 %+v", passage, parts)
			}
			folded := foldSpeechMetadata([]Content{{Role: RoleUser, Parts: []Part{{Text: passage}}}}, speech)
			if got := folded[0].Parts[0].Text; got != "## Transcript:\n"+passage {
				t.Errorf("旧模型 %q：得到 %q", passage, got)
			}
		}
	}
}

// TestSpeechNamedLineKeepsSpeaker 核对只有一行标出名字的文字：名字在首行，或名字后、台词开头用括号写了语气时按说话人处理，名字不念，名字后的语气作为风格，后面的句子由同一人念出
func TestSpeechNamedLineKeepsSpeaker(t *testing.T) {
	for _, test := range []struct{ line, text, style string }{
		{"Tom: Hi.", "Hi.", ""},
		{"Price: 100 dollars.", "100 dollars.", ""},
		{"Style: calm\nTom: Hi.", "Hi.", "Style: calm"},
		{"Tom (laughing): Hi.", "Hi.", "laughing"},
		{"Tom [calm]: Hi.", "Hi.", "calm"},
		{"**旁白（低声）：** 天黑了。", "天黑了。", "低声"},
		{"Tom: [laughs] Hi.", "[laughs] Hi.", ""},
		{"Tom: (laughing) Hi.", "(laughing) Hi.", ""},
		{"Hello.\nTom (laughing): Hi.", "Hi.", "Hello.\nlaughing"},
	} {
		parts := splitScript([]string{"Joe", "Jane"}, test.line, "See you.", "Take care.")
		if len(parts) != 1 || parts[0].Text != test.text+"\nSee you.\nTake care." || *parts[0].SpeechMetadata != (SpeechMetadata{Speaker: "Joe", Style: test.style}) {
			t.Errorf("%q：得到 %+v", test.line, parts)
		}
	}
}
