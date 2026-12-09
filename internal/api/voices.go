package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// voicePickModel 是按声音描述挑选预置音色与试听台词的文本模型
const voicePickModel = "gemini-flash-lite-latest"

// voiceSampleText 是挑选试听台词失败时使用的官网语音页试听台词
const voiceSampleText = "Hello! I'm ready to bring your story to life."

// errVoiceNotFound 表示自定义声音不存在
var errVoiceNotFound = errors.New("voice not found")

// storedVoice 是本地保存的一个自定义声音：描述作为风格提示，在 BaseVoice 预置音色上生成语音
// 约束：Type 为空表示 prompted，复刻声音为 replicated，两者的描述都是生成时的风格；RemixBase 为 Remix 请求在 prompted.base_voice 指定的基础声音
type storedVoice struct {
	ID           string    `json:"id"`
	Type         string    `json:"type,omitempty"`
	DisplayName  string    `json:"display_name"`
	Description  string    `json:"description,omitempty"`
	Input        string    `json:"input"`
	BaseVoice    string    `json:"base_voice"`
	RemixBase    string    `json:"remix_base,omitempty"`
	Model        string    `json:"model"`
	LanguageCode string    `json:"language_code,omitempty"`
	RegionCode   string    `json:"region_code,omitempty"`
	Accent       string    `json:"accent,omitempty"`
	Gender       string    `json:"gender,omitempty"`
	Pitch        string    `json:"pitch,omitempty"`
	Persona      string    `json:"persona,omitempty"`
	Context      string    `json:"context,omitempty"`
	CreateTime   time.Time `json:"create_time"`
}

// voiceMetadata 是 CreateVoice 请求中可选的发现元数据字段
type voiceMetadata struct {
	DisplayName  string `json:"display_name"`
	Description  string `json:"description"`
	Model        string `json:"model"`
	LanguageCode string `json:"language_code"`
	RegionCode   string `json:"region_code"`
	Accent       string `json:"accent"`
	Gender       string `json:"gender"`
	Pitch        string `json:"pitch"`
	Persona      string `json:"persona"`
	Context      string `json:"context"`
}

// newStoredVoice 构造待保存的自定义声音记录
func newStoredVoice(voiceType, input, base, remixBase, modelID string, meta voiceMetadata) storedVoice {
	return storedVoice{
		ID: newCustomVoiceID(), Type: voiceType, DisplayName: cmp.Or(strings.TrimSpace(meta.DisplayName), "Custom Voice"),
		Description: strings.TrimSpace(meta.Description), Input: input, BaseVoice: base, RemixBase: remixBase, Model: modelID,
		LanguageCode: strings.TrimSpace(meta.LanguageCode), RegionCode: strings.TrimSpace(meta.RegionCode),
		Accent: strings.TrimSpace(meta.Accent), Gender: strings.TrimSpace(meta.Gender), Pitch: strings.TrimSpace(meta.Pitch),
		Persona: strings.TrimSpace(meta.Persona), Context: strings.TrimSpace(meta.Context), CreateTime: time.Now(),
	}
}

// voiceRanking 是一个声音描述的预置音色排名与试听台词
// 约束：ready 关闭后 voices、line 与 err 只读；next 由 voiceRankings.mu 保护
type voiceRanking struct {
	ready  chan struct{}
	voices []string
	line   string
	err    error
	next   int
}

// voiceRankings 按“TTS 模型 + 描述”记住预置音色排名，同一描述的创建请求依次取排名中的下一个音色
// 约束：mu 保护 entries 与各项的 next
type voiceRankings struct {
	mu      sync.Mutex
	entries map[string]*voiceRanking
}

// voiceID 去掉声音资源名的 voices/ 前缀
func voiceID(name string) string {
	return strings.TrimPrefix(strings.TrimSpace(name), "voices/")
}

// storedVoiceID 表示声音 ID 是 Gemini API 已存声音或声音复刻密钥的格式
func storedVoiceID(id string) bool {
	return strings.HasPrefix(id, "voice_") || strings.HasPrefix(id, "voicekey_")
}

// generate 把语音请求中的自定义声音改写为预置音色加风格提示后交给生成服务
func (s *server) generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	if request.Config.SpeechConfig != nil {
		resolved, err := s.resolveVoices(ctx, request)
		if err != nil {
			return nil, err
		}
		request = resolved
	}
	return s.service.Generate(ctx, request)
}

// resolveVoices 把单人与多人语音配置中的自定义声音换成它的预置音色，多人的“说话人: 台词”文本在支持分段风格的模型上先拆成分段，再把声音描述写入对应台词的风格；其余 voice_ 与 voicekey_ 标识照官网写入 VoiceConfig.voice
func (s *server) resolveVoices(ctx context.Context, request aistudio.GenerateRequest) (aistudio.GenerateRequest, error) {
	speech := *request.Config.SpeechConfig
	speech.Speakers = slices.Clone(speech.Speakers)
	personas := map[string]string{}
	resolve := func(name, voice *string, speaker string) error {
		id := voiceID(cmp.Or(*name, *voice))
		if !storedVoiceID(id) {
			return nil
		}
		stored, err := s.voices.get(id)
		if errors.Is(err, errVoiceNotFound) {
			*name, *voice = "", id
			return nil
		}
		if err != nil {
			return err
		}
		*name, *voice = stored.BaseVoice, ""
		personas[speaker] = stored.Input
		return nil
	}
	if err := resolve(&speech.VoiceName, &speech.Voice, ""); err != nil {
		return request, err
	}
	for index := range speech.Speakers {
		if err := resolve(&speech.Speakers[index].VoiceName, &speech.Speakers[index].Voice, speech.Speakers[index].Speaker); err != nil {
			return request, err
		}
	}
	request.Config.SpeechConfig = &speech
	if len(personas) == 0 {
		return request, nil
	}
	segmented := request.Contents
	if len(speech.Speakers) > 0 {
		models, err := s.service.Models(ctx)
		if err != nil {
			return request, err
		}
		if model, _ := LookupPublicModel(s.searchModels(models), request.Model); model.Capabilities["speech_metadata"] {
			segmented = aistudio.SplitSpeakerSegments(request.Contents, speech.Speakers)
		}
	}
	contents := make([]aistudio.Content, len(segmented))
	for index, content := range segmented {
		content.Parts = slices.Clone(content.Parts)
		for partIndex, part := range content.Parts {
			if part.Text == "" || content.Role == aistudio.RoleAssistant {
				continue
			}
			speaker := ""
			if part.SpeechMetadata != nil {
				speaker = part.SpeechMetadata.Speaker
			}
			persona, ok := personas[speaker]
			if !ok && len(speech.Speakers) == 0 {
				persona, ok = personas[""]
			}
			if !ok {
				continue
			}
			metadata := aistudio.SpeechMetadata{}
			if part.SpeechMetadata != nil {
				metadata = *part.SpeechMetadata
			}
			metadata.Style = strings.TrimSpace(persona + "\n" + metadata.Style)
			part.SpeechMetadata = &metadata
			content.Parts[partIndex] = part
		}
		contents[index] = content
	}
	request.Contents = contents
	return request, nil
}

// voiceObject 是 Gemini API Voice 资源，base_voice 是生成时使用的预置音色
type voiceObject struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	DisplayName  string          `json:"display_name,omitempty"`
	Description  string          `json:"description,omitempty"`
	Model        string          `json:"model,omitempty"`
	LanguageCode string          `json:"language_code,omitempty"`
	RegionCode   string          `json:"region_code,omitempty"`
	Accent       string          `json:"accent,omitempty"`
	Gender       string          `json:"gender,omitempty"`
	Pitch        string          `json:"pitch,omitempty"`
	Persona      string          `json:"persona,omitempty"`
	Context      string          `json:"context,omitempty"`
	Prompted     *promptedVoice  `json:"prompted,omitempty"`
	SampleAudio  *voiceAudioData `json:"sample_audio,omitempty"`
	BaseVoice    string          `json:"base_voice,omitempty"`
	CreateTime   string          `json:"create_time,omitempty"`
}

// promptedVoice 是 Voice Design 与 Voice Remix 的自然语言描述与可选基础声音
type promptedVoice struct {
	Input     string `json:"input"`
	BaseVoice string `json:"base_voice,omitempty"`
}

// voiceAudioData 是 Gemini API AudioData
type voiceAudioData struct {
	Data     []byte `json:"data"`
	MIMEType string `json:"mime_type"`
}

// customVoiceObject 返回自定义声音的 Voice 资源，sample 非空时带试听音频
func customVoiceObject(voice storedVoice, sample []byte) voiceObject {
	object := voiceObject{
		ID: voice.ID, Type: cmp.Or(voice.Type, "prompted"), DisplayName: voice.DisplayName, Description: voice.Description,
		Model: "models/" + voice.Model, LanguageCode: voice.LanguageCode, RegionCode: voice.RegionCode,
		Accent: voice.Accent, Gender: voice.Gender, Pitch: voice.Pitch, Persona: voice.Persona, Context: voice.Context,
		Prompted: &promptedVoice{Input: voice.Input, BaseVoice: voice.RemixBase}, BaseVoice: voice.BaseVoice,
		CreateTime: voice.CreateTime.UTC().Format(time.RFC3339),
	}
	if len(sample) > 0 {
		object.SampleAudio = &voiceAudioData{Data: sample, MIMEType: "audio/wav"}
	}
	return object
}

// voicePitches 把目录音高归入 Gemini API 的 low、medium、high
var voicePitches = map[string]string{
	"deep": "low", "lower": "low", "low": "low", "lower middle": "low", "medium-low": "low",
	"middle": "medium", "medium": "medium",
	"medium-high": "high", "high": "high", "higher": "high", "very high": "high",
}

// prebuiltVoiceObject 返回目录音色的 Voice 资源
func prebuiltVoiceObject(voice aistudio.VoiceDetail) voiceObject {
	gender := strings.ToLower(voice.Gender)
	switch gender {
	case "masculine":
		gender = "male"
	case "feminine":
		gender = "female"
	}
	_, region, _ := strings.Cut(voice.Locale, "-")
	return voiceObject{
		ID: voice.Name, Type: "prebuilt", DisplayName: voice.Name, Description: strings.Join(voice.Descriptions, " "),
		LanguageCode: voice.Locale, RegionCode: region, Accent: voice.Accent, Gender: gender,
		Pitch: voicePitches[strings.ToLower(voice.Pitch)], Persona: voice.Trait, Context: voice.UseCase,
	}
}

// voiceDesignModel 返回 Voice Design 使用的 TTS 模型：请求指定的模型，未指定时为目录中第一个支持分段风格的语音模型
func voiceDesignModel(models []aistudio.Model, requested string) (aistudio.Model, error) {
	requested = strings.TrimPrefix(strings.TrimSpace(requested), "models/")
	for _, model := range models {
		if requested != "" && (model.ID == requested || model.Name == "models/"+requested) {
			if !model.Capabilities["speech_route"] {
				return aistudio.Model{}, fmt.Errorf("model %q does not generate speech", requested)
			}
			return model, nil
		}
		if requested == "" && model.Capabilities["speech_metadata"] && model.Capabilities["speech_route"] {
			return model, nil
		}
	}
	if requested != "" {
		return aistudio.Model{}, fmt.Errorf("model %q is not in the model catalog", requested)
	}
	return aistudio.Model{}, fmt.Errorf("the model catalog has no TTS model that supports voice design")
}

// handleVoiceList 返回自定义声音（最新的在前）与 Voice Design 模型的目录音色，按 Gemini API ListVoices 的条件筛选与分页
// 目录音色来自生成服务的模型目录，生成服务未启动时只列出自定义声音
func (s *server) handleVoiceList(w http.ResponseWriter, r *http.Request) {
	custom, err := s.voices.list()
	if err != nil {
		writeGeminiError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	voices := make([]voiceObject, 0, len(custom))
	for _, voice := range custom {
		voices = append(voices, customVoiceObject(voice, nil))
	}
	if models, err := s.service.Models(r.Context()); err == nil {
		if model, err := voiceDesignModel(models, ""); err == nil {
			for _, voice := range model.VoiceDetails {
				voices = append(voices, prebuiltVoiceObject(voice))
			}
		}
	}
	query := r.URL.Query()
	matches := func(values []string, value string) bool {
		return len(values) == 0 || slices.ContainsFunc(values, func(item string) bool { return strings.EqualFold(item, value) })
	}
	search := strings.ToLower(strings.TrimSpace(query.Get("search")))
	filtered := voices[:0]
	for _, voice := range voices {
		description := voice.Description
		if voice.Prompted != nil && voice.Prompted.Input != "" {
			description += "\n" + voice.Prompted.Input
		}
		if matches(query["language_code"], voice.LanguageCode) && matches(query["region_code"], voice.RegionCode) &&
			matches(query["accent"], voice.Accent) && matches(query["gender"], voice.Gender) && matches(query["pitch"], voice.Pitch) &&
			matches(query["persona"], voice.Persona) && matches(query["context"], voice.Context) && matches(query["type"], voice.Type) &&
			(search == "" || strings.Contains(strings.ToLower(voice.DisplayName), search) || strings.Contains(strings.ToLower(description), search)) {
			filtered = append(filtered, voice)
		}
	}
	page, next, err := geminiPage(query, filtered, 50, 1000)
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	response := map[string]any{"voices": page}
	if next != "" {
		response["next_page_token"] = next
	}
	writeJSON(w, http.StatusOK, response)
}

// handleVoiceGet 返回一个自定义声音与它的试听音频
func (s *server) handleVoiceGet(w http.ResponseWriter, r *http.Request) {
	id := voiceID(r.PathValue("voice"))
	voice, sample, err := s.voices.getWithSample(id)
	if err != nil {
		writeVoiceError(w, id, err)
		return
	}
	writeJSON(w, http.StatusOK, customVoiceObject(voice, sample))
}

// handleVoiceDelete 删除一个自定义声音
func (s *server) handleVoiceDelete(w http.ResponseWriter, r *http.Request) {
	id := voiceID(r.PathValue("voice"))
	if err := s.voices.remove(id); err != nil {
		writeVoiceError(w, id, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// writeVoiceError 写入声音查询与删除的错误，声音不存在时返回 404
func writeVoiceError(w http.ResponseWriter, id string, err error) {
	if errors.Is(err, errVoiceNotFound) {
		writeGeminiError(w, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("Voice voices/%s was not found.", id))
		return
	}
	writeGeminiError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
}

// handleVoiceCreate 按 Gemini API CreateVoice 创建 prompted 或 replicated 声音：prompted 挑选最贴近描述的预置音色，以描述为风格生成试听音频后保存；指定 voice.prompted.base_voice 时在该基础声音上改编
func (s *server) handleVoiceCreate(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Store *bool `json:"store"`
		Voice struct {
			Type string `json:"type"`
			voiceMetadata
			Prompted   *promptedVoice  `json:"prompted"`
			Replicated json.RawMessage `json:"replicated"`
			// BaseVoice 与 prompted.base_voice 等价，两处都给出时取 prompted.base_voice
			BaseVoice string `json:"base_voice"`
		} `json:"voice"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", fmt.Sprintf("Invalid JSON payload: %v", err))
		return
	}
	if request.Store != nil && !*request.Store {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "store must be true.")
		return
	}
	switch strings.ToLower(strings.TrimSpace(request.Voice.Type)) {
	case "prompted":
	case "replicated":
		s.createReplicatedVoice(w, r, request.Voice.voiceMetadata, request.Voice.Replicated)
		return
	default:
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", `voice.type must be "prompted" or "replicated".`)
		return
	}
	input, remix := "", voiceID(request.Voice.BaseVoice)
	if request.Voice.Prompted != nil {
		input = strings.TrimSpace(request.Voice.Prompted.Input)
		remix = voiceID(cmp.Or(request.Voice.Prompted.BaseVoice, request.Voice.BaseVoice))
	}
	if input == "" {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "voice.prompted.input is required.")
		return
	}
	models, err := s.service.Models(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	model, err := voiceDesignModel(models, request.Voice.Model)
	if err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	remixed := ""
	if remix != "" {
		if remixed, input, err = s.remixBase(model, remix, input); err != nil {
			writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
			return
		}
	}
	base, line, err := s.pickVoice(r.Context(), model, input)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	base = cmp.Or(remixed, base)
	sample, err := s.voiceSample(r.Context(), model.ID, base, input, line, request.Voice.LanguageCode)
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeGeminiRequestError(w, err)
		}
		return
	}
	voice := newStoredVoice("", input, base, remix, model.ID, request.Voice.voiceMetadata)
	if err := s.voices.save(voice, sample); err != nil {
		writeGeminiError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, customVoiceObject(voice, sample))
}

// pickVoice 返回这次创建使用的预置音色与试听台词：同一描述首次创建时排名，之后的创建依次取排名中的下一个音色
// 约束：排名不随发起它的请求取消；请求取消时立即返回，不占用排名中的音色
func (s *server) pickVoice(ctx context.Context, model aistudio.Model, input string) (string, string, error) {
	key := model.ID + "\n" + input
	rankings := &s.voiceRankings
	rankings.mu.Lock()
	ranking, found := rankings.entries[key]
	if !found {
		ranking = &voiceRanking{ready: make(chan struct{})}
		if rankings.entries == nil {
			rankings.entries = map[string]*voiceRanking{}
		}
		rankings.entries[key] = ranking
	}
	rankings.mu.Unlock()
	if !found {
		detached := context.WithoutCancel(ctx)
		go func() {
			ranking.voices, ranking.line, ranking.err = s.rankVoices(detached, model, input)
			if ranking.err != nil {
				rankings.mu.Lock()
				delete(rankings.entries, key)
				rankings.mu.Unlock()
			}
			close(ranking.ready)
		}()
	}
	select {
	case <-ranking.ready:
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
	if ranking.err != nil {
		return "", "", ranking.err
	}
	rankings.mu.Lock()
	defer rankings.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	voice := ranking.voices[ranking.next%len(ranking.voices)]
	ranking.next++
	return voice, ranking.line, nil
}

// rankVoices 让文本模型从 TTS 模型的目录音色中选出最贴近描述的三个互不相同的预置音色，并写一句符合人设、与描述同语言的试听台词
// 约束：模型给出的不同音色不足三个时，依次补入与第一个音色同性别、再其余的目录音色
func (s *server) rankVoices(ctx context.Context, model aistudio.Model, input string) ([]string, string, error) {
	names, catalog := voiceCatalog(model)
	if len(names) == 0 {
		return nil, "", fmt.Errorf("model %s has no prebuilt voices", model.ID)
	}
	encoded, _ := json.Marshal(names)
	count := min(3, len(names))
	schema := fmt.Sprintf(`{"type":"object","properties":{"voices":{"type":"array","items":{"type":"string","enum":%s},"minItems":%d,"maxItems":%d},"sample":{"type":"string"}},"required":["voices","sample"]}`, encoded, count, count)
	prompt := fmt.Sprintf("Choose the %d different prebuilt TTS voices whose gender, age, pitch and timbre best match the voice description, best match first. ", count) +
		"Also write one or two short sentences this character would say to introduce themselves, in the same language as the description.\n\n" +
		"Voice description:\n" + input + "\n\nPrebuilt voices (name | gender | pitch | accent | description | trait):\n" + catalog
	events, err := s.service.Generate(ctx, aistudio.GenerateRequest{
		ID: newID("voice"), Unary: true, Model: voicePickModel,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: prompt}}}},
		Config:   aistudio.GenerationConfig{ResponseMIMEType: "application/json", ResponseSchema: json.RawMessage(schema)},
	})
	if err != nil {
		return nil, "", err
	}
	result, err := consumeEvents(ctx, events)
	if err != nil {
		return nil, "", err
	}
	var output struct {
		Voices []string `json:"voices"`
		Sample string   `json:"sample"`
	}
	_ = json.Unmarshal(result.text.Bytes(), &output)
	ranked := make([]string, 0, count)
	for _, name := range output.Voices {
		if slices.Contains(names, name) && !slices.Contains(ranked, name) {
			ranked = append(ranked, name)
		}
	}
	if len(ranked) == 0 {
		return nil, "", fmt.Errorf("AI Studio returned no prebuilt voice for the description: %q", result.text.String())
	}
	gender := model.VoiceDetails[slices.Index(names, ranked[0])].Gender
	for _, sameGender := range []bool{true, false} {
		for _, voice := range model.VoiceDetails {
			if len(ranked) < count && (voice.Gender == gender) == sameGender && !slices.Contains(ranked, voice.Name) {
				ranked = append(ranked, voice.Name)
			}
		}
	}
	return ranked, cmp.Or(strings.TrimSpace(output.Sample), voiceSampleText), nil
}

// voiceSample 以描述为风格、在预置音色上生成试听台词，返回 WAV 音频
func (s *server) voiceSample(ctx context.Context, model, base, input, line, language string) ([]byte, error) {
	events, err := s.service.Generate(ctx, aistudio.GenerateRequest{
		ID: newID("voice"), Unary: true, Model: model,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: line, SpeechMetadata: &aistudio.SpeechMetadata{Style: input}}}}},
		Config: aistudio.GenerationConfig{
			ResponseModalities: []aistudio.ResponseModality{aistudio.ResponseModalityAudio},
			SpeechConfig:       &aistudio.SpeechConfig{VoiceName: base, LanguageCode: language},
		},
	})
	if err != nil {
		return nil, err
	}
	result, err := consumeEvents(ctx, events)
	if err != nil {
		return nil, err
	}
	media, err := joinedAudio(result.media)
	if err != nil {
		return nil, err
	}
	data, _, err := encodeSpeechResponse(media, "wav")
	return data, err
}
