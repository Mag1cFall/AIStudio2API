package aistudio

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func validateTranscriptionConfig(config *TranscriptionConfig, model Model) error {
	if config == nil {
		return nil
	}
	checks := []struct {
		requested  bool
		capability string
		setting    string
	}{
		{config.WordTimestamps, "transcription_word_timestamps", "word timestamps"},
		{config.SpeakerLabels, "transcription_speaker_labels", "speaker labels"},
		{len(config.LanguageCodes) > 0 || len(config.LanguageHints) > 0, "transcription_language_codes", "language codes"},
		{len(config.CustomVocabulary) > 0 || len(config.AdaptationPhrases) > 0, "transcription_custom_vocabulary", "custom vocabulary"},
		{config.SmartTranscription, "transcription_smart", "smart transcription"},
	}
	for _, check := range checks {
		if check.requested && !model.Capabilities[check.capability] {
			return fmt.Errorf("模型 %s 不支持 %s", model.ID, check.setting)
		}
	}
	return nil
}

// buildTranscriptionConfig 返回 Gemini API audioTranscriptionConfig
func buildTranscriptionConfig(config TranscriptionConfig) map[string]any {
	encoded := map[string]any{}
	if config.WordTimestamps {
		encoded["wordTimestamp"] = true
	}
	if config.SpeakerLabels {
		encoded["diarization"] = true
	}
	if len(config.LanguageCodes) > 0 {
		encoded["languageCodes"] = config.LanguageCodes
	}
	if len(config.CustomVocabulary) > 0 {
		encoded["customVocabulary"] = config.CustomVocabulary
	}
	if len(config.AdaptationPhrases) > 0 {
		encoded["adaptationPhrases"] = config.AdaptationPhrases
	}
	if len(config.LanguageHints) > 0 {
		encoded["languageHints"] = map[string]any{"languageCodes": config.LanguageHints}
	}
	if config.LanguageAuto {
		encoded["languageAuto"] = map[string]any{}
	}
	if config.SourceText != "" {
		encoded["sourceText"] = config.SourceText
	}
	if config.SmartTranscription {
		encoded["mode"] = "SMART"
	}
	return encoded
}

// encodeTranscriptionConfig 按 docs/protocol.md「Gemini Transcribe」编码 generation config field 32
// 槽位（field N 对应下标 N-1）：[3]=sourceText，[4]=wordTimestamp(1)，[5]=diarization(1)，
// [6]=customVocabulary，[7]=languageCodes，[8]=mode(SMART=2)；SMART 不可与词级时间戳或说话人区分同开
func encodeTranscriptionConfig(config *TranscriptionConfig) ([]any, error) {
	if config == nil {
		return nil, nil
	}
	if config.SmartTranscription && (config.WordTimestamps || config.SpeakerLabels) {
		return nil, fmt.Errorf("smart transcription 不能同时启用 word timestamps 或 speaker labels")
	}
	var wire []any
	if config.SourceText != "" {
		wire = setWireField(wire, 3, config.SourceText)
	}
	if config.WordTimestamps {
		wire = setWireField(wire, 4, int64(1))
	}
	if config.SpeakerLabels {
		wire = setWireField(wire, 5, int64(1))
	}
	// 仅开启词级时间戳时显式占满 6 槽（[5]=null），与官网数组形态一致
	if config.WordTimestamps && len(wire) < 6 {
		wire = setWireField(wire, 5, nil)
	}
	if vocabulary := mergeUniqueStrings(config.CustomVocabulary, config.AdaptationPhrases); len(vocabulary) > 0 {
		wire = setWireField(wire, 6, vocabulary)
	}
	if languages := mergeUniqueStrings(config.LanguageCodes, config.LanguageHints); len(languages) > 0 {
		wire = setWireField(wire, 7, languages)
	}
	if config.SmartTranscription {
		wire = setWireField(wire, 8, int64(2))
	}
	return wire, nil
}

// encodeInteractionTranscription 按 docs/protocol.md「Gemini Transcribe」编码 Interaction 模型设置 field 23 的转写参数
// 槽位（field N 对应下标 N-1）：[2]=语言，[3]=智能模式的原文，[4]=词表，[5]=2 为智能模式，[8]=[[["word"],"speaker"]] 为逐字模式的词级时间戳与说话人
func encodeInteractionTranscription(config *TranscriptionConfig) ([]any, error) {
	if config == nil {
		return nil, nil
	}
	if config.SmartTranscription && (config.WordTimestamps || config.SpeakerLabels) {
		return nil, fmt.Errorf("smart transcription 不能同时启用 word timestamps 或 speaker labels")
	}
	wire := make([]any, 9)
	if languages := mergeUniqueStrings(config.LanguageCodes, config.LanguageHints); len(languages) > 0 {
		wire[2] = languages
	}
	if vocabulary := mergeUniqueStrings(config.CustomVocabulary, config.AdaptationPhrases); len(vocabulary) > 0 {
		wire[4] = vocabulary
	}
	if config.SourceText != "" {
		wire[3] = config.SourceText
	}
	if config.SmartTranscription {
		wire[5] = int64(2)
	}
	if config.WordTimestamps || config.SpeakerLabels {
		verbatim := []any{nil, nil}
		if config.WordTimestamps {
			verbatim[0] = []string{"word"}
		}
		if config.SpeakerLabels {
			verbatim[1] = "speaker"
		}
		wire[8] = []any{trimWireNil(verbatim)}
	}
	return trimWireNil(wire), nil
}

func mergeUniqueStrings(primary, fallback []string) []string {
	var merged []string
	for _, item := range slices.Concat(primary, fallback) {
		if !slices.Contains(merged, item) {
			merged = append(merged, item)
		}
	}
	return merged
}

// TranscriptSpacing 跟踪相邻转录正文片段并在拉丁/数字等非 CJK 片段间补空格；单流私有，非并发安全
type TranscriptSpacing struct {
	lastText       string
	lastTranscript bool
}

// Separator 返回下一段正文前应补的空格并更新状态
func (s *TranscriptSpacing) Separator(next string, transcript bool) string {
	sep := ""
	if transcript && s.lastTranscript && needsTranscriptSpace(s.lastText, next) {
		sep = " "
	}
	if next != "" {
		s.lastText = next
		s.lastTranscript = transcript
	}
	return sep
}

func needsTranscriptSpace(prev, next string) bool {
	if prev == "" || next == "" {
		return false
	}
	left, _ := utf8.DecodeLastRuneInString(prev)
	right, _ := utf8.DecodeRuneInString(next)
	if unicode.IsSpace(left) || unicode.IsSpace(right) {
		return false
	}
	if strings.ContainsRune(",.;:!?)]}，。；：！？、》）】」』", right) {
		return false
	}
	if strings.ContainsRune("([{《（【「『", left) {
		return false
	}
	if isTranscriptCJK(left) && isTranscriptCJK(right) {
		return false
	}
	return true
}

func isTranscriptCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

// decodeTranscriptMetadata 按 docs/protocol.md「Gemini Transcribe」解码 Part field 23
// 槽位：[0]=text，[1]=speaker，[2]=repeated WordInfo
func decodeTranscriptMetadata(raw json.RawMessage, path string, evidence json.RawMessage) (TranscriptMetadata, error) {
	values, err := rawArray(raw, path, evidence)
	if err != nil {
		return TranscriptMetadata{}, withMethod(err, "GenerateContent")
	}
	metadata := TranscriptMetadata{}
	if metadata.Text, err = optionalStringField(values, 0, path, evidence); err != nil {
		return TranscriptMetadata{}, withMethod(err, "GenerateContent")
	}
	if metadata.Speaker, err = optionalStringField(values, 1, path, evidence); err != nil {
		return TranscriptMetadata{}, withMethod(err, "GenerateContent")
	}
	if wordsRaw := rawAt(values, 2); !isJSONNull(wordsRaw) {
		words, err := rawArray(wordsRaw, path+"[2]", evidence)
		if err != nil {
			return TranscriptMetadata{}, withMethod(err, "GenerateContent")
		}
		metadata.Words = make([]TranscriptWord, 0, len(words))
		for index, wordRaw := range words {
			word, err := decodeTranscriptWord(wordRaw, fmt.Sprintf("%s[2][%d]", path, index), evidence)
			if err != nil {
				return TranscriptMetadata{}, err
			}
			metadata.Words = append(metadata.Words, word)
		}
	}
	return metadata, nil
}

// decodeInteractionWordInfo 解码 Interaction 注解的 WordInfo：[0]=文字，[1]=起点，[2]=终点，[3]=说话人，没有时间时整段文字只写 Text
func decodeInteractionWordInfo(method string, raw json.RawMessage, path string, evidence json.RawMessage) (TranscriptMetadata, error) {
	values, err := rawArray(raw, path, evidence)
	if err != nil {
		return TranscriptMetadata{}, withMethod(err, method)
	}
	word, err := decodeTranscriptWord(raw, path, evidence)
	if err != nil {
		return TranscriptMetadata{}, withMethod(err, method)
	}
	metadata := TranscriptMetadata{Text: word.Word}
	if !isJSONNull(rawAt(values, 1)) || !isJSONNull(rawAt(values, 2)) {
		metadata.Words = []TranscriptWord{word}
	}
	if metadata.Speaker, err = optionalStringField(values, 3, path, evidence); err != nil {
		return TranscriptMetadata{}, withMethod(err, method)
	}
	return metadata, nil
}

// transcriptEmitter 把 Interaction 转写模型先到的正文与后到的 WordInfo 合成与 GenerateContent 相同的分段事件
// 同一说话人首尾相接的带时间单词合为一段，时间断开处另起一段，其余 WordInfo 各为一段；没有注解的正文在其后第一个其他事件之前原样发出
func transcriptEmitter(emit func(Event) error) func(Event) error {
	text, sent := "", 0
	var marks []Event
	flush := func() error {
		pending := marks
		marks = nil
		for start := 0; start < len(pending); {
			first, end := pending[start].Transcript, start+1
			segment := TranscriptMetadata{Speaker: first.Speaker, Words: slices.Clone(first.Words)}
			for ; end < len(pending) && len(first.Words) > 0; end++ {
				next := pending[end].Transcript
				if len(next.Words) == 0 || next.Speaker != first.Speaker || next.Words[0].Start != segment.Words[len(segment.Words)-1].End {
					break
				}
				segment.Words = append(segment.Words, next.Words...)
			}
			sent = min(max(pending[end-1].Citation.End, sent), len(text))
			segment.Text = text[min(pending[start].Citation.Start, sent):sent]
			if err := emit(Event{Kind: EventText, Part: Part{Text: segment.Text, Transcript: &segment}}); err != nil {
				return err
			}
			start = end
		}
		rest := text[sent:]
		sent = len(text)
		if strings.TrimSpace(rest) == "" {
			return nil
		}
		return emit(Event{Kind: EventText, Part: Part{Text: rest}})
	}
	return func(event Event) error {
		switch {
		case event.Kind != EventText:
			if err := flush(); err != nil {
				return err
			}
			return emit(event)
		case event.Transcript != nil:
			marks = append(marks, event)
		default:
			text += event.Text
		}
		return nil
	}
}

// decodeTranscriptWord 解码 WordInfo：[0]=word，[1]=start_offset，[2]=end_offset（均为 [seconds, nanos]）
func decodeTranscriptWord(raw json.RawMessage, path string, evidence json.RawMessage) (TranscriptWord, error) {
	values, err := rawArray(raw, path, evidence)
	if err != nil {
		return TranscriptWord{}, withMethod(err, "GenerateContent")
	}
	word := TranscriptWord{}
	if textRaw := rawAt(values, 0); !isJSONNull(textRaw) {
		if word.Word, err = rawString(textRaw, path+"[0]", evidence); err != nil {
			return TranscriptWord{}, withMethod(err, "GenerateContent")
		}
	}
	if startRaw := rawAt(values, 1); !isJSONNull(startRaw) {
		word.Start, err = decodeTranscriptDuration(startRaw, path+"[1]", evidence)
		if err != nil {
			return TranscriptWord{}, err
		}
	}
	if endRaw := rawAt(values, 2); !isJSONNull(endRaw) {
		word.End, err = decodeTranscriptDuration(endRaw, path+"[2]", evidence)
		if err != nil {
			return TranscriptWord{}, err
		}
	}
	return word, nil
}

// parseTranscriptDuration 解析 Gemini API Duration 字符串，如 "0.800s"
func parseTranscriptDuration(value string) TranscriptDuration {
	duration, err := time.ParseDuration(value)
	if err != nil {
		return TranscriptDuration{}
	}
	return TranscriptDuration{Seconds: int64(duration / time.Second), Nanos: int64(duration % time.Second)}
}

// decodeTranscriptDuration 解码 [seconds, nanos]（单位分别为秒与纳秒）
func decodeTranscriptDuration(raw json.RawMessage, path string, evidence json.RawMessage) (TranscriptDuration, error) {
	values, err := rawArray(raw, path, evidence)
	if err != nil {
		return TranscriptDuration{}, withMethod(err, "GenerateContent")
	}
	duration := TranscriptDuration{}
	if duration.Seconds, err = optionalIntField(values, 0, path, evidence); err != nil {
		return TranscriptDuration{}, withMethod(err, "GenerateContent")
	}
	if duration.Nanos, err = optionalIntField(values, 1, path, evidence); err != nil {
		return TranscriptDuration{}, withMethod(err, "GenerateContent")
	}
	return duration, nil
}
