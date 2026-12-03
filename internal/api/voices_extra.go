package api

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// voiceImproveInstruction 是改写声音描述的指令，对应官网 Voice Design 的 Improve my prompt
const voiceImproveInstruction = "Rewrite this voice description for a text-to-speech voice design model. Keep the character and the language of the description, and make it more specific: timbre and weight, age, gender, pitch, pacing, accent, tone and delivery quirks. Answer with the rewritten description only, as one paragraph.\n\nVoice description:\n"

// voiceReplicaLine 是复刻声音创建完成后的试听台词，与官网复刻视图相同
const voiceReplicaLine = "Hi there! I am your newly replicated voice ready for text-to-speech."

// newCustomVoiceID 返回一个新的自定义声音 ID
func newCustomVoiceID() string {
	random := make([]byte, 8)
	_, _ = rand.Read(random)
	return "voice_" + hex.EncodeToString(random)
}

// voiceCatalog 返回 TTS 模型目录音色的名称与逐行说明，供文本模型挑选
func voiceCatalog(model aistudio.Model) ([]string, string) {
	names := make([]string, 0, len(model.VoiceDetails))
	var catalog strings.Builder
	for _, voice := range model.VoiceDetails {
		names = append(names, voice.Name)
		fmt.Fprintf(&catalog, "%s | %s | pitch %s | %s | %s | %s\n", voice.Name, voice.Gender, voice.Pitch, voice.Accent, strings.Join(voice.Descriptions, " "), voice.Trait)
	}
	return names, catalog.String()
}

// handleVoiceImprove 把声音描述改写得更具体，文本模型没有返回正文时原样返回描述
func (s *server) handleVoiceImprove(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Input string `json:"input"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", fmt.Sprintf("Invalid JSON payload: %v", err))
		return
	}
	input := strings.TrimSpace(request.Input)
	if input == "" {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "input is required.")
		return
	}
	events, err := s.service.Generate(r.Context(), aistudio.GenerateRequest{
		ID: newID("voice"), Unary: true, Model: voicePickModel,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: voiceImproveInstruction + input}}}},
	})
	if err == nil {
		var result generationResult
		if result, err = consumeEvents(r.Context(), events); err == nil {
			writeJSON(w, http.StatusOK, map[string]string{"input": cmp.Or(strings.TrimSpace(result.text.String()), input)})
			return
		}
	}
	if shouldWriteRequestError(r, err) {
		writeGeminiRequestError(w, err)
	}
}

// remixBase 返回 remix 使用的预置音色与风格：基础是预置音色时风格为新描述，基础是已保存的自定义声音时在它的风格上叠加新描述
func (s *server) remixBase(model aistudio.Model, base, input string) (string, string, error) {
	if storedVoiceID(base) {
		stored, err := s.voices.get(base)
		if err != nil {
			return "", "", fmt.Errorf("voice.base_voice %q was not found", base)
		}
		return stored.BaseVoice, stored.Input + "\n" + input, nil
	}
	if !slices.ContainsFunc(model.VoiceDetails, func(voice aistudio.VoiceDetail) bool { return voice.Name == base }) {
		return "", "", fmt.Errorf("voice.base_voice %q is not a prebuilt voice of model %s", base, model.ID)
	}
	return base, input, nil
}

// replicatedAudio 是复刻声音请求中的一段录音
type replicatedAudio struct {
	Data     []byte `json:"data"`
	MIMEType string `json:"mime_type"`
}

// createReplicatedVoice 按 Gemini API CreateVoice 的 replicated 声音创建声音：文本模型听取样本录音，写出描述并选出最接近的预置音色，之后与 prompted 声音相同
// 约束：确认录音只检查存在
func (s *server) createReplicatedVoice(w http.ResponseWriter, r *http.Request, displayName, requestedModel, language string, raw json.RawMessage) {
	var replicated struct {
		SourceAudio  *replicatedAudio `json:"source_audio"`
		ConsentAudio *replicatedAudio `json:"consent_audio"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &replicated); err != nil {
			writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", fmt.Sprintf("Invalid voice.replicated: %v", err))
			return
		}
	}
	if replicated.SourceAudio == nil || len(replicated.SourceAudio.Data) == 0 {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "voice.replicated.source_audio is required.")
		return
	}
	if replicated.ConsentAudio == nil || len(replicated.ConsentAudio.Data) == 0 {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "voice.replicated.consent_audio is required.")
		return
	}
	models, err := s.service.Models(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	model, err := voiceDesignModel(models, requestedModel)
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	base, description, err := s.describeVoiceSample(r, model, replicated.SourceAudio)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	sample, err := s.voiceSample(r.Context(), model.ID, base, description, voiceReplicaLine, language)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	voice := storedVoice{
		ID: newCustomVoiceID(), Type: "replicated", DisplayName: cmp.Or(strings.TrimSpace(displayName), "Custom Voice"),
		Input: description, BaseVoice: base, Model: model.ID, LanguageCode: strings.TrimSpace(language), CreateTime: time.Now(),
	}
	if err := s.voices.save(voice, sample); err != nil {
		writeGeminiError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, customVoiceObject(voice, sample))
}

// describeVoiceSample 让文本模型听取录音，返回最接近说话人的预置音色与以英文写成的声音描述
func (s *server) describeVoiceSample(r *http.Request, model aistudio.Model, audio *replicatedAudio) (string, string, error) {
	names, catalog := voiceCatalog(model)
	if len(names) == 0 {
		return "", "", fmt.Errorf("model %s has no prebuilt voices", model.ID)
	}
	encoded, _ := json.Marshal(names)
	schema := fmt.Sprintf(`{"type":"object","properties":{"voice":{"type":"string","enum":%s},"description":{"type":"string"}},"required":["voice","description"]}`, encoded)
	prompt := "Listen to the voice sample. Describe the speaker's voice as a text-to-speech voice design prompt in two or three English sentences: gender, approximate age, pitch, timbre and weight, accent, pacing, tone and delivery habits. " +
		"Also choose the prebuilt TTS voice whose gender, age, pitch and timbre are closest to the speaker.\n\nPrebuilt voices (name | gender | pitch | accent | description | trait):\n" + catalog
	events, err := s.service.Generate(r.Context(), aistudio.GenerateRequest{
		ID: newID("voice"), Unary: true, Model: voicePickModel,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{
			{InlineData: &aistudio.Blob{MIME: cmp.Or(audio.MIMEType, "audio/wav"), Data: audio.Data}}, {Text: prompt},
		}}},
		Config: aistudio.GenerationConfig{ResponseMIMEType: "application/json", ResponseSchema: json.RawMessage(schema)},
	})
	if err != nil {
		return "", "", err
	}
	result, err := consumeEvents(r.Context(), events)
	if err != nil {
		return "", "", err
	}
	var output struct {
		Voice       string `json:"voice"`
		Description string `json:"description"`
	}
	if json.Unmarshal(result.text.Bytes(), &output) != nil || !slices.Contains(names, output.Voice) || strings.TrimSpace(output.Description) == "" {
		return "", "", fmt.Errorf("AI Studio could not describe the voice sample: %q", result.text.String())
	}
	return output.Voice, strings.TrimSpace(output.Description), nil
}
