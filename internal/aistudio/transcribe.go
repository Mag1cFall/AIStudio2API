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
	if textRaw := rawAt(values, 0); !isJSONNull(textRaw) {
		metadata.Text, err = rawString(textRaw, path+"[0]", evidence)
		if err != nil {
			return TranscriptMetadata{}, withMethod(err, "GenerateContent")
		}
	}
	if speakerRaw := rawAt(values, 1); !isJSONNull(speakerRaw) {
		metadata.Speaker, err = rawString(speakerRaw, path+"[1]", evidence)
		if err != nil {
			return TranscriptMetadata{}, withMethod(err, "GenerateContent")
		}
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
	if secondsRaw := rawAt(values, 0); !isJSONNull(secondsRaw) {
		duration.Seconds, err = rawInt64(secondsRaw, path+"[0]", evidence)
		if err != nil {
			return TranscriptDuration{}, withMethod(err, "GenerateContent")
		}
	}
	if nanosRaw := rawAt(values, 1); !isJSONNull(nanosRaw) {
		duration.Nanos, err = rawInt64(nanosRaw, path+"[1]", evidence)
		if err != nil {
			return TranscriptDuration{}, withMethod(err, "GenerateContent")
		}
	}
	return duration, nil
}
