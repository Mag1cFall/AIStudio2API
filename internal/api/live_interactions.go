package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/gorilla/websocket"
)

const (
	// liveInteractionLifetime 是 Live Interactions 会话配置的保留时长，官方文档为创建后 24 小时
	liveInteractionLifetime = 24 * time.Hour
	// liveTokenDefaultTTL 与 liveTokenMaxTTL 是临时令牌的默认与最长有效期，官方文档为 30 分钟与 20 小时
	liveTokenDefaultTTL = 30 * time.Minute
	liveTokenMaxTTL     = 20 * time.Hour
)

// liveInteractionStore 保存 Live Interactions 会话配置与临时令牌
// 约束：entries 与 tokens 由 mu 保护；过期项在下一次读写时删除
type liveInteractionStore struct {
	mu      sync.Mutex
	entries map[string]*liveInteraction
	tokens  map[string]liveToken
}

// liveInteraction 是一个 Live Interactions 会话的配置，连接时按它打开上游会话
type liveInteraction struct {
	id        string
	request   aistudio.BidiRequest
	inputMIME string
	created   time.Time
	// turns 是静默历史与此前连接的对话，重新连接时写进新会话的系统指令；turns 与 request 的系统指令和工具由 mu 保护
	mu    sync.Mutex
	turns []liveTurn
}

// settings 返回会话当前的会话请求
func (e *liveInteraction) settings() aistudio.BidiRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.request
}

// liveToken 是绑定一个会话的临时令牌，apiKey 是签发时请求所用的 API key
type liveToken struct {
	interaction string
	apiKey      string
	expires     time.Time
}

// liveTokenContextKey 是以临时令牌鉴权的连接在请求上下文中的会话 ID
type liveTokenContextKey struct{}

// liveNotFoundError 是会话或令牌不存在的 404 错误
type liveNotFoundError string

func (err liveNotFoundError) Error() string { return string(err) }

// HTTPStatus 返回 404
func (err liveNotFoundError) HTTPStatus() int { return http.StatusNotFound }

// liveForbiddenError 是以临时令牌连接的会话不允许的操作的 403 错误
type liveForbiddenError string

func (err liveForbiddenError) Error() string { return string(err) }

// HTTPStatus 返回 403
func (err liveForbiddenError) HTTPStatus() int { return http.StatusForbidden }

func newLiveInteractionStore() *liveInteractionStore {
	return &liveInteractionStore{entries: map[string]*liveInteraction{}, tokens: map[string]liveToken{}}
}

func (store *liveInteractionStore) pruneLocked(now time.Time) {
	for id, entry := range store.entries {
		if now.Sub(entry.created) > liveInteractionLifetime {
			delete(store.entries, id)
		}
	}
	for token, value := range store.tokens {
		if now.After(value.expires) || store.entries[value.interaction] == nil {
			delete(store.tokens, token)
		}
	}
}

func (store *liveInteractionStore) add(entry *liveInteraction) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.pruneLocked(entry.created)
	store.entries[entry.id] = entry
}

func (store *liveInteractionStore) get(id string) *liveInteraction {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.pruneLocked(time.Now())
	return store.entries[id]
}

// mint 为会话签发令牌，返回 auth_tokens/<64 位十六进制> 形式的令牌
func (store *liveInteractionStore) mint(id string, apiKey string, expires time.Time) (string, bool) {
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	token := hex.EncodeToString(raw[:])
	store.mu.Lock()
	defer store.mu.Unlock()
	store.pruneLocked(time.Now())
	if store.entries[id] == nil {
		return "", false
	}
	store.tokens[token] = liveToken{interaction: id, apiKey: apiKey, expires: expires}
	return "auth_tokens/" + token, true
}

func (store *liveInteractionStore) revoke(id string, token string) bool {
	token = strings.TrimPrefix(token, "auth_tokens/")
	store.mu.Lock()
	defer store.mu.Unlock()
	value, ok := store.tokens[token]
	if !ok || value.interaction != id {
		return false
	}
	delete(store.tokens, token)
	return true
}

func (store *liveInteractionStore) lookupToken(token string) (liveToken, bool) {
	token = strings.TrimPrefix(token, "auth_tokens/")
	store.mu.Lock()
	defer store.mu.Unlock()
	store.pruneLocked(time.Now())
	value, ok := store.tokens[token]
	return value, ok
}

// liveTokenMiddleware 让带临时令牌的 Live Interactions WebSocket 连接以签发令牌时的 API key 通过鉴权，并把令牌绑定的会话 ID 写入请求上下文
// 令牌来自 auth_token 查询参数或以 auth_tokens/ 开头的 x-goog-api-key
func liveTokenMiddleware(store *liveInteractionStore, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/interactions/live") {
			token := r.URL.Query().Get("auth_token")
			if key := r.Header.Get("X-Goog-Api-Key"); strings.HasPrefix(key, "auth_tokens/") {
				token = key
			}
			if token != "" {
				value, ok := store.lookupToken(token)
				if !ok {
					writeGeminiError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "auth_token is invalid or expired")
					return
				}
				r = r.WithContext(context.WithValue(r.Context(), liveTokenContextKey{}, value.interaction))
				r.Header.Del("Authorization")
				r.Header.Set("X-Goog-Api-Key", value.apiKey)
			}
		}
		next.ServeHTTP(w, r)
	})
}

// liveInteractionCreate 是 POST /interactions 与 interaction.create 中 Live 会话的配置
type liveInteractionCreate struct {
	Model             string                     `json:"model"`
	Store             *bool                      `json:"store"`
	SystemInstruction string                     `json:"system_instruction"`
	Tools             []json.RawMessage          `json:"tools"`
	Input             json.RawMessage            `json:"input"`
	InputMode         string                     `json:"input_mode"`
	PreviousID        string                     `json:"previous_interaction_id"`
	Generation        map[string]json.RawMessage `json:"generation_config"`
}

// liveSpeechConfig 是 generation_config.speech_config 的一项
type liveSpeechConfig struct {
	Voice    string `json:"voice"`
	Language string `json:"language"`
	Speaker  string `json:"speaker"`
}

// liveAudioConfig 是 generation_config.audio_config
type liveAudioConfig struct {
	InputStream              json.RawMessage `json:"input_stream"`
	VADMode                  string          `json:"vad_mode"`
	StartOfSpeechSensitivity string          `json:"start_of_speech_sensitivity"`
	EndOfSpeechSensitivity   string          `json:"end_of_speech_sensitivity"`
	PrefixPaddingMS          *int64          `json:"prefix_padding_ms"`
	SilenceDurationMS        *int64          `json:"silence_duration_ms"`
	ActivityHandling         string          `json:"activity_handling"`
}

// liveInteractionModel 返回账户目录中走 Interactions Live 会话的模型
func (s *server) liveInteractionModel(ctx context.Context, model string) (aistudio.Model, bool) {
	models, err := s.service.Models(ctx)
	if err != nil {
		return aistudio.Model{}, false
	}
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	index := slices.IndexFunc(models, func(entry aistudio.Model) bool {
		return entry.ID == model && aistudio.LiveInteractionModel(entry)
	})
	if index < 0 {
		return aistudio.Model{}, false
	}
	return models[index], true
}

// liveInteractionFromCreate 把 Live 会话配置换成会话请求；上游网页通道没有对应设置的字段返回参数错误
func liveInteractionFromCreate(create liveInteractionCreate, model aistudio.Model) (*liveInteraction, error) {
	entry := &liveInteraction{inputMIME: "audio/pcm;rate=16000", created: time.Now()}
	if create.Store == nil || *create.Store {
		return nil, fmt.Errorf("%w: live interactions require store=false", aistudio.ErrInvalidArgument)
	}
	if create.PreviousID != "" {
		return nil, fmt.Errorf("%w: live interactions do not support previous_interaction_id", aistudio.ErrInvalidArgument)
	}
	if rawJSONConfigured(create.Input) || create.InputMode != "" {
		if create.InputMode != "silent" {
			return nil, fmt.Errorf("%w: live interactions take create-time input only with input_mode \"silent\"", aistudio.ErrInvalidArgument)
		}
		turns, err := liveInteractionHistory(create.Input)
		if err != nil {
			return nil, err
		}
		entry.turns = turns
	}
	request := aistudio.BidiRequest{
		Model: strings.TrimPrefix(strings.TrimSpace(create.Model), "models/"), Mode: aistudio.BidiModeLive,
		SystemInstruction: create.SystemInstruction, OutputModality: "audio",
	}
	functions, search, err := liveInteractionTools(create.Tools)
	if err != nil {
		return nil, err
	}
	request.Tools, request.GoogleSearch = functions, search
	var toolChoice string
	for name, raw := range create.Generation {
		if !rawJSONConfigured(raw) {
			continue
		}
		var err error
		switch name {
		case "temperature", "top_p", "seed", "max_output_tokens", "stop_sequences", "thinking_summaries", "stream_function_call_arguments":
			// 上游网页通道的 Live setup 没有采样与输出控制，标准 Live 入口同样接受后不发送；函数调用整条下发
		case "tool_choice":
			if json.Unmarshal(raw, &toolChoice) != nil || toolChoice != "auto" && toolChoice != "none" {
				err = errors.New("the AI Studio web channel lets the model decide when to call the declared tools; only \"auto\" and \"none\" (no tools) are available")
			}
		case "video_config", "image_config":
			err = errors.New("live models stream video frames as input and do not generate images, so neither video_config nor image_config applies")
		case "transcription_config":
			var transcription struct {
				LanguageCodes     []string        `json:"language_codes"`
				LanguageHints     []string        `json:"language_hints"`
				CustomVocabulary  []string        `json:"custom_vocabulary"`
				AdaptationPhrases []string        `json:"adaptation_phrases"`
				Mode              json.RawMessage `json:"mode"`
				DiarizationMode   string          `json:"diarization_mode"`
				Timestamps        []string        `json:"timestamp_granularities"`
			}
			if err = json.Unmarshal(raw, &transcription); err == nil {
				request.Transcription = &aistudio.BidiTranscriptionConfig{
					LanguageCodes:    append(transcription.LanguageCodes, transcription.LanguageHints...),
					CustomVocabulary: append(transcription.CustomVocabulary, transcription.AdaptationPhrases...),
					Smart:            rawJSONConfigured(transcription.Mode), SpeakerLabels: transcription.DiarizationMode != "", WordTimestamps: len(transcription.Timestamps) > 0,
				}
			}
		case "thinking_level":
			err = json.Unmarshal(raw, &request.ThinkingLevel)
			request.ThinkingLevel = strings.ToLower(request.ThinkingLevel)
		case "speech_config":
			var configs []liveSpeechConfig
			var speakers struct {
				Speakers []liveSpeechConfig `json:"speakers"`
			}
			switch {
			case bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")):
				err = json.Unmarshal(raw, &configs)
			case json.Unmarshal(raw, &speakers) == nil && speakers.Speakers != nil:
				configs = speakers.Speakers
			default:
				configs = make([]liveSpeechConfig, 1)
				err = json.Unmarshal(raw, &configs[0])
			}
			if err == nil && len(configs) > 1 {
				err = errors.New("live interactions accept one speech_config entry")
			}
			if err == nil && len(configs) == 1 {
				request.Voice, request.LanguageCode = configs[0].Voice, configs[0].Language
			}
		case "audio_config":
			var audio liveAudioConfig
			if err = json.Unmarshal(raw, &audio); err == nil {
				err = applyLiveAudioConfig(entry, &request, audio)
			}
		case "proactivity_config":
			var proactivity struct {
				ProactiveAudio bool `json:"proactive_audio"`
				ProactiveVideo bool `json:"proactive_video"`
			}
			if err = json.Unmarshal(raw, &proactivity); err == nil {
				request.ProactiveAudio, request.ProactiveVideo = proactivity.ProactiveAudio, proactivity.ProactiveVideo
			}
		default:
			return nil, fmt.Errorf("%w: generation_config.%s is not available for live interactions on the AI Studio web channel", aistudio.ErrInvalidArgument, name)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: generation_config.%s: %v", aistudio.ErrInvalidArgument, name, err)
		}
	}
	if toolChoice == "none" {
		request.Tools, request.GoogleSearch = nil, false
	}
	if err := aistudio.ValidateLiveInteraction(model, request); err != nil {
		return nil, err
	}
	request.ModelAccessScope = aistudio.ModelAccessKey("bidi-media", request.Model)
	entry.request = request
	return entry, nil
}

// liveInteractionTools 读取创建与 interaction.update 的 tools：函数声明与 google_search
func liveInteractionTools(raws []json.RawMessage) ([]aistudio.FunctionDeclaration, bool, error) {
	var functions []aistudio.FunctionDeclaration
	search := false
	for _, raw := range raws {
		var tool struct {
			Type        string          `json:"type"`
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			return nil, false, fmt.Errorf("%w: tools: %v", aistudio.ErrInvalidArgument, err)
		}
		switch tool.Type {
		case "function":
			functions = append(functions, aistudio.FunctionDeclaration{Name: tool.Name, Description: tool.Description, Parameters: tool.Parameters})
		case "google_search":
			search = true
		default:
			return nil, false, fmt.Errorf("%w: live interactions accept function and google_search tools, not %s", aistudio.ErrInvalidArgument, tool.Type)
		}
	}
	return functions, search, nil
}

// liveSpeechSensitivities 把 audio_config 的语音检测灵敏度换成会话请求的取值：1 高、2 低
var liveSpeechSensitivities = map[string]int64{"high": 1, "low": 2}

// applyLiveAudioConfig 读取输入音频格式与语音检测设置；语音检测设置写入会话请求，由会话校验按上游没有的设置报错
func applyLiveAudioConfig(entry *liveInteraction, request *aistudio.BidiRequest, audio liveAudioConfig) error {
	if rawJSONConfigured(audio.InputStream) {
		var stream string
		if err := json.Unmarshal(audio.InputStream, &stream); err != nil {
			var streams []string
			if err := json.Unmarshal(audio.InputStream, &streams); err != nil || len(streams) != 1 {
				return errors.New("input_stream must be one audio/pcm stream")
			}
			stream = streams[0]
		}
		if _, err := normalizeLiveAudioPCM(stream, nil); err != nil {
			return err
		}
		entry.inputMIME = stream
	}
	if audio.VADMode != "" && audio.VADMode != "auto" || audio.StartOfSpeechSensitivity != "" || audio.EndOfSpeechSensitivity != "" ||
		audio.PrefixPaddingMS != nil || audio.SilenceDurationMS != nil {
		request.AutomaticActivityDetection = &aistudio.BidiAutomaticActivityDetection{
			Disabled: audio.VADMode == "manual", StartOfSpeechSensitivity: liveSpeechSensitivities[audio.StartOfSpeechSensitivity],
			EndOfSpeechSensitivity: liveSpeechSensitivities[audio.EndOfSpeechSensitivity], PrefixPaddingMS: audio.PrefixPaddingMS, SilenceDurationMS: audio.SilenceDurationMS,
		}
	}
	if audio.ActivityHandling != "" {
		request.ActivityHandling = bidiActivityHandlings[audio.ActivityHandling]
	}
	return nil
}

// createLiveInteraction 处理模型为 Interactions Live 模型的 POST /interactions：保存会话配置并返回会话 ID，连接后才打开上游会话
func (s *server) createLiveInteraction(w http.ResponseWriter, body []byte, model aistudio.Model) {
	var create liveInteractionCreate
	if err := json.Unmarshal(body, &create); err != nil {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	entry, err := liveInteractionFromCreate(create, model)
	if err != nil {
		writeGeminiRequestError(w, err)
		return
	}
	entry.id = newID("live")
	s.liveInteractions.add(entry)
	writeJSON(w, http.StatusOK, liveInteractionObject(entry))
}

func liveInteractionObject(entry *liveInteraction) map[string]any {
	return map[string]any{
		"id": entry.id, "object": "interaction", "model": entry.request.Model, "status": "in_progress",
		"created": entry.created.UTC().Format(time.RFC3339),
	}
}

// handleLiveInteractionToken 签发 POST /interactions/{id}/auth_tokens 的临时令牌，正文可带 RFC 3339 的 expire_time
func (s *server) handleLiveInteractionToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ExpireTime string `json:"expire_time"`
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	now := time.Now()
	expires := now.Add(liveTokenDefaultTTL)
	if body.ExpireTime != "" {
		parsed, err := time.Parse(time.RFC3339, body.ExpireTime)
		if err != nil || !parsed.After(now) || parsed.Sub(now) > liveTokenMaxTTL {
			writeGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "expire_time must be an RFC 3339 time within 20 hours from now")
			return
		}
		expires = parsed
	}
	token, ok := s.liveInteractions.mint(r.PathValue("id"), aistudio.APIKeyFromContext(r.Context()), expires)
	if !ok {
		writeGeminiError(w, http.StatusNotFound, "NOT_FOUND", "interaction was not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"auth_token": token, "expires_at": expires.UTC().Format(time.RFC3339)})
}

// handleLiveInteractionTokenDelete 撤销 DELETE /interactions/{id}/auth_tokens/{token} 指定的临时令牌
func (s *server) handleLiveInteractionTokenDelete(w http.ResponseWriter, r *http.Request) {
	if !s.liveInteractions.revoke(r.PathValue("id"), r.PathValue("token")) {
		writeGeminiError(w, http.StatusNotFound, "NOT_FOUND", "auth token was not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// handleLiveInteractionWebRTC 回应 POST /interactions/{id}:webrtc：本服务经 AI Studio 网页的 WebChannel 访问模型，没有 RTP 媒体通道
func handleLiveInteractionWebRTC(w http.ResponseWriter) {
	writeGeminiError(w, http.StatusNotImplemented, "UNIMPLEMENTED", "WebRTC is not available on the AI Studio web channel; connect over WebSocket at /v1beta/interactions/live")
}

// liveInteractionEvent 是 Live Interactions WebSocket 的客户端事件，按 event_type 只读取对应字段
type liveInteractionEvent struct {
	liveInteractionCreate
	EventType string          `json:"event_type"`
	ID        string          `json:"id"`
	Data      string          `json:"data"`
	MIMEType  string          `json:"mime_type"`
	Content   json.RawMessage `json:"content"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	IsError   bool            `json:"is_error"`
	Result    json.RawMessage `json:"result"`
}

// handleLiveInteractions 处理 GET /interactions/live：首个事件为 interaction.connect 或 interaction.create，随后把客户端事件换成会话消息、把会话事件换成服务端事件
func (s *server) handleLiveInteractions(w http.ResponseWriter, r *http.Request) {
	service, ok := s.service.(aistudio.BidiService)
	if !ok {
		writeGeminiError(w, http.StatusNotImplemented, "UNIMPLEMENTED", "bidi service is unavailable")
		return
	}
	connection, err := bidiUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	connection.SetReadLimit(bidiMaxClientFrame)
	_ = connection.SetReadDeadline(time.Now().Add(bidiSetupTimeout))
	var first liveInteractionEvent
	_, frame, err := connection.ReadMessage()
	if err == nil {
		err = json.Unmarshal(frame, &first)
	}
	if err != nil {
		_ = connection.Close()
		return
	}
	_ = connection.SetReadDeadline(time.Time{})
	entry, created, err := s.liveInteractionForConnect(r, first)
	if err != nil {
		SetAccessLogError(r.Context(), err)
		writeLiveInteractionError(connection, err)
		_ = connection.Close()
		return
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	clientMessages := make(chan bidiClientMessage, 8)
	readerDone := make(chan struct{})
	ending := make(chan string, 1)
	notices := make(chan error, 4)
	scoped, _ := r.Context().Value(liveTokenContextKey{}).(string)
	go readLiveInteractionEvents(ctx, cancel, connection, entry.inputMIME, scoped != "", clientMessages, ending, notices, readerDone)
	request := entry.settings()
	session, err := newLiveRelay(ctx, openLiveUpstream(service), request, entry, false, false)
	if err != nil {
		if clientErr := bidiClientError(ctx); clientErr != nil {
			err = clientErr
		}
		SetAccessLogError(r.Context(), err)
		writeLiveInteractionError(connection, err)
		finishBidiSession(r, cancel, connection, nil, false, readerDone, nil)
		return
	}
	meter := newLiveMeter(time.Now())
	writerDone := make(chan bool, 1)
	senderDone := make(chan struct{})
	go func() {
		writerDone <- s.streamLiveInteractionEvents(ctx, connection, r, entry, created, session.Events(), ending, notices, meter)
	}()
	go sendBidiClientMessages(ctx, cancel, session, map[string]bool{"text": true, "audio": true, "image": true}, len(request.Tools) > 0, clientMessages, meter, senderDone)
	waitClose := <-writerDone
	meter.apply(r.Context())
	finishBidiSession(r, cancel, connection, session.Close, waitClose, readerDone, senderDone)
}

// liveInteractionForConnect 按首个事件取出已创建的会话或创建新会话；以临时令牌连接时只能连接令牌绑定的会话
func (s *server) liveInteractionForConnect(r *http.Request, first liveInteractionEvent) (*liveInteraction, bool, error) {
	scoped, _ := r.Context().Value(liveTokenContextKey{}).(string)
	switch first.EventType {
	case "interaction.connect":
		entry := s.liveInteractions.get(first.ID)
		if entry == nil || scoped != "" && scoped != first.ID {
			return nil, false, liveNotFoundError("interaction " + first.ID + " was not found")
		}
		return entry, false, nil
	case "interaction.create":
		if scoped != "" {
			return nil, false, liveNotFoundError("auth tokens only connect to the interaction they were minted for")
		}
		model, live := s.liveInteractionModel(r.Context(), first.Model)
		if !live {
			return nil, false, fmt.Errorf("%w: model %s does not support live interactions", aistudio.ErrInvalidArgument, first.Model)
		}
		entry, err := liveInteractionFromCreate(first.liveInteractionCreate, model)
		if err != nil {
			return nil, false, err
		}
		entry.id = newID("live")
		s.liveInteractions.add(entry)
		return entry, true, nil
	}
	return nil, false, fmt.Errorf("%w: the first event must be interaction.connect or interaction.create", aistudio.ErrInvalidArgument)
}

// readLiveInteractionEvents 读取客户端事件换成会话消息；interaction.complete、cancel 与 disconnect 写入 ending 后结束读取，不结束连接的错误写入 notices
func readLiveInteractionEvents(
	ctx context.Context,
	cancel context.CancelCauseFunc,
	connection *websocket.Conn,
	inputMIME string,
	scoped bool,
	messages chan<- bidiClientMessage,
	ending chan<- string,
	notices chan<- error,
	done chan<- struct{},
) {
	defer close(done)
	defer close(messages)
	for {
		_, frame, err := connection.ReadMessage()
		if err != nil {
			if errors.Is(err, websocket.ErrReadLimit) {
				closeBidiTooBig(connection)
			}
			cancel(nil)
			return
		}
		var event liveInteractionEvent
		converted, end, err := liveInteractionMessages(frame, &event, inputMIME, scoped)
		var notice liveInteractionNotice
		if errors.As(err, &notice) {
			select {
			case notices <- notice.error:
			case <-ctx.Done():
				return
			}
			continue
		}
		if err != nil {
			cancel(bidiClientCause{err: err})
			return
		}
		for _, message := range converted {
			select {
			case messages <- message:
			case <-ctx.Done():
				return
			}
		}
		if end != "" {
			ending <- end
			return
		}
	}
}

// liveInteractionMessages 把一个客户端事件换成会话消息，结束类事件返回事件名
func liveInteractionMessages(frame []byte, event *liveInteractionEvent, inputMIME string, scoped bool) ([]bidiClientMessage, string, error) {
	if err := json.Unmarshal(frame, event); err != nil {
		return nil, "", fmt.Errorf("%w: invalid client event: %v", aistudio.ErrInvalidArgument, err)
	}
	switch event.EventType {
	case "input.audio.append":
		data, err := base64.StdEncoding.DecodeString(event.Data)
		if err == nil {
			data, err = normalizeLiveAudioPCM(inputMIME, data)
		}
		if err != nil || len(data) == 0 {
			return nil, "", fmt.Errorf("%w: input.audio.append needs base64 PCM data", aistudio.ErrInvalidArgument)
		}
		return []bidiClientMessage{{Type: "audio", MIMEType: "audio/pcm", Data: data}}, "", nil
	case "input.video.append":
		media, err := geminiLiveMedia(geminiBlobPart{MIMEType: cmp.Or(event.MIMEType, "image/jpeg"), Data: jsonSlice(strconv.Quote(event.Data))})
		if err != nil {
			return nil, "", err
		}
		return []bidiClientMessage{media}, "", nil
	case "input.audio.stop":
		// 官方语义为暂停收音且不触发回答，上游在没有新音频时同样不回答，不发送消息
		return nil, "", nil
	case "input.audio.activity_start":
		return []bidiClientMessage{{Type: "activity_start"}}, "", nil
	case "input.audio.activity_end":
		return []bidiClientMessage{{Type: "activity_end"}}, "", nil
	case "input":
		parts, err := liveInteractionInputParts(event.Content)
		if err != nil {
			return nil, "", err
		}
		return []bidiClientMessage{{Type: "client_content", Turns: []aistudio.BidiTurn{{Role: "user", Parts: parts}}, TurnComplete: true}}, "", nil
	case "function_result":
		result := event.Result
		if !rawJSONConfigured(result) {
			result = json.RawMessage("{}")
		}
		if event.IsError {
			result, _ = json.Marshal(map[string]json.RawMessage{"error": result})
		}
		return []bidiClientMessage{{Type: "tool_response", ToolResponses: []aistudio.FunctionResult{{ID: event.CallID, Name: event.Name, Content: result}}}}, "", nil
	case "interaction.update":
		if scoped {
			return nil, "", liveInteractionNotice{liveForbiddenError("interaction.update is not allowed on auth_tokens sessions; send configuration updates from a session connected with an API key")}
		}
		var present struct {
			SystemInstruction *string `json:"system_instruction"`
		}
		_ = json.Unmarshal(frame, &present)
		update := bidiClientMessage{Type: "context_update", SystemInstruction: present.SystemInstruction}
		if event.Tools != nil {
			functions, search, err := liveInteractionTools(event.Tools)
			if err != nil {
				return nil, "", liveInteractionNotice{err}
			}
			update.Tools, update.GoogleSearch = &functions, &search
		}
		return []bidiClientMessage{update}, "", nil
	case "interaction.complete", "interaction.cancel", "interaction.disconnect":
		return nil, event.EventType, nil
	}
	return nil, "", fmt.Errorf("%w: unsupported live interaction event %q", aistudio.ErrInvalidArgument, event.EventType)
}

// liveInteractionHistory 把创建时 input_mode 为 silent 的 input 读成对话：上游没有不触发回答的历史消息，对话由会话中转写进系统指令
// input 为字符串、内容数组或 {role, content} 轮次数组，只接受文本
func liveInteractionHistory(raw json.RawMessage) ([]liveTurn, error) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return []liveTurn{{speaker: "User", text: text}}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("%w: input must be a string, content list or turn list: %v", aistudio.ErrInvalidArgument, err)
	}
	var turns []liveTurn
	var userContent []json.RawMessage
	flushUser := func() error {
		if len(userContent) == 0 {
			return nil
		}
		content, err := json.Marshal(userContent)
		if err != nil {
			return err
		}
		turn, err := liveInteractionHistoryTurn("user", content)
		userContent = nil
		turns = append(turns, turn)
		return err
	}
	for _, item := range items {
		var entry struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(item, &entry); err != nil {
			return nil, fmt.Errorf("%w: input: %v", aistudio.ErrInvalidArgument, err)
		}
		if entry.Role == "" {
			userContent = append(userContent, item)
			continue
		}
		if err := flushUser(); err != nil {
			return nil, err
		}
		turn, err := liveInteractionHistoryTurn(entry.Role, entry.Content)
		if err != nil {
			return nil, err
		}
		turns = append(turns, turn)
	}
	if err := flushUser(); err != nil {
		return nil, err
	}
	return turns, nil
}

// liveInteractionHistoryTurn 读取一轮的说话方与文本
func liveInteractionHistoryTurn(role string, content json.RawMessage) (liveTurn, error) {
	speaker := "User"
	if role == "model" || role == "assistant" {
		speaker = "Model"
	}
	var text string
	if json.Unmarshal(content, &text) == nil {
		return liveTurn{speaker: speaker, text: text}, nil
	}
	parts, err := liveInteractionInputParts(content)
	if err != nil {
		return liveTurn{}, err
	}
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.InlineData != nil {
			return liveTurn{}, fmt.Errorf("%w: silent input on the AI Studio web channel takes text only", aistudio.ErrInvalidArgument)
		}
		texts = append(texts, part.Text)
	}
	return liveTurn{speaker: speaker, text: strings.Join(texts, " ")}, nil
}

// liveInteractionInputParts 读取 input 事件与静默历史的内容：文本与内联 Base64 媒体
func liveInteractionInputParts(raw json.RawMessage) ([]aistudio.Part, error) {
	var contents []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		Data     string `json:"data"`
		MIMEType string `json:"mime_type"`
	}
	if err := json.Unmarshal(raw, &contents); err != nil || len(contents) == 0 {
		return nil, fmt.Errorf("%w: input needs content", aistudio.ErrInvalidArgument)
	}
	parts := make([]aistudio.Part, 0, len(contents))
	for _, content := range contents {
		if content.Type == "text" {
			parts = append(parts, aistudio.Part{Text: content.Text})
			continue
		}
		data, err := base64.StdEncoding.DecodeString(content.Data)
		if err != nil || content.MIMEType == "" || len(data) == 0 {
			return nil, fmt.Errorf("%w: input content %s needs mime_type and inline base64 data", aistudio.ErrInvalidArgument, content.Type)
		}
		parts = append(parts, aistudio.Part{InlineData: aistudio.NewBlob(content.MIMEType, data)})
	}
	return parts, nil
}

// writeLiveInteractionEvents 把会话事件写成 Live Interactions 服务端事件：音频为 output.audio.*，转写为 output.transcript.*，函数调用为 function_call
func (s *server) writeLiveInteractionEvents(
	ctx context.Context,
	connection *websocket.Conn,
	r *http.Request,
	entry *liveInteraction,
	created bool,
	events <-chan aistudio.BidiEvent,
	ending <-chan string,
	notices <-chan error,
	meter *liveMeter,
	done chan<- struct{},
) {
	defer close(done)
	s.streamLiveInteractionEvents(ctx, connection, r, entry, created, events, ending, notices, meter)
}

// streamLiveInteractionEvents 将会话事件写成 Live Interactions 服务端事件，正常关闭发送 1000 控制帧并返回 true
func (s *server) streamLiveInteractionEvents(
	ctx context.Context,
	connection *websocket.Conn,
	r *http.Request,
	entry *liveInteraction,
	created bool,
	events <-chan aistudio.BidiEvent,
	ending <-chan string,
	notices <-chan error,
	meter *liveMeter,
) bool {
	send := func(event map[string]any) bool {
		return writeBidiJSON(connection, event) == nil
	}
	audioStream := ""
	streams := 0
	transcripts := map[string]string{}
	stopAudio := func() bool {
		if audioStream == "" {
			return true
		}
		stream := audioStream
		audioStream = ""
		return send(map[string]any{"event_type": "output.audio.stop", "stream_id": stream})
	}
	stopTranscripts := func() bool {
		written := true
		for _, source := range []string{"user", "model"} {
			if id := transcripts[source]; id != "" {
				delete(transcripts, source)
				written = written && send(map[string]any{"event_type": "output.transcript.stop", "transcript_id": id})
			}
		}
		return written
	}
	finish := func(eventType string) bool {
		stopAudio()
		stopTranscripts()
		switch eventType {
		case "interaction.complete":
			send(map[string]any{"event_type": "interaction.completed", "interaction": map[string]any{"id": entry.id, "object": "interaction", "model": entry.request.Model, "status": "completed"}})
		case "interaction.cancel":
			send(map[string]any{"event_type": "interaction.cancelled"})
		}
		return closeGeminiLive(connection, nil) == nil
	}
	for {
		select {
		case eventType := <-ending:
			return finish(eventType)
		case notice := <-notices:
			if !send(liveInteractionErrorEvent(notice)) {
				return false
			}
		case event, ok := <-events:
			if err := bidiClientError(ctx); err != nil {
				SetAccessLogError(r.Context(), err)
				writeLiveInteractionError(connection, err)
				return false
			}
			if !ok || event.Kind == aistudio.BidiEventClosed {
				return finish("interaction.complete")
			}
			if event.Err != nil {
				SetAccessLogError(r.Context(), event.Err)
				writeLiveInteractionError(connection, event.Err)
				return false
			}
			var written = true
			switch event.Kind {
			case aistudio.BidiEventSetupComplete:
				if created {
					written = send(map[string]any{"event_type": "interaction.created", "interaction": liveInteractionObject(entry)})
				} else {
					written = send(map[string]any{"event_type": "interaction.connected"})
				}
			case aistudio.BidiEventMedia:
				if audioStream == "" {
					streams++
					audioStream = fmt.Sprintf("out_%d", streams)
					written = send(map[string]any{"event_type": "output.audio.start", "mime_type": event.Media.MIME, "stream_id": audioStream})
				}
				written = written && send(map[string]any{"event_type": "output.audio.append", "stream_id": audioStream, "data": event.Media.Data})
			case aistudio.BidiEventInputTranscription, aistudio.BidiEventInterimInputTranscription, aistudio.BidiEventOutputTranscription:
				source := "model"
				if event.Kind != aistudio.BidiEventOutputTranscription {
					source = "user"
				}
				id := event.Transcription.SegmentID
				if previous := transcripts[source]; previous != id {
					if previous != "" {
						written = send(map[string]any{"event_type": "output.transcript.stop", "transcript_id": previous})
					}
					transcripts[source] = id
					written = written && send(map[string]any{"event_type": "output.transcript.start", "transcript_id": id, "source": source})
				}
				kind := "final"
				if event.Kind == aistudio.BidiEventInterimInputTranscription {
					kind = "interim"
				}
				written = written && send(map[string]any{"event_type": "output.transcript.delta", "transcript_id": id, "text": event.Text, "transcription_type": kind})
			case aistudio.BidiEventToolCall:
				written = stopAudio() && send(map[string]any{"event_type": "function_call", "call_id": event.ToolCall.ID, "name": event.ToolCall.Name, "arguments": event.ToolCall.Arguments})
			case aistudio.BidiEventInterrupted:
				written = stopAudio() && send(map[string]any{"event_type": "output.interrupted"})
			case aistudio.BidiEventGoAway:
				written = stopAudio() && stopTranscripts() && send(map[string]any{"event_type": "interaction.requires_reconnection"})
				if written && event.TimeLeft == "0s" {
					return finish("")
				}
			case aistudio.BidiEventUsage:
				meter.recordUsage(event.Raw)
			case aistudio.BidiEventTurnComplete:
				meter.endTurn()
				written = stopAudio() && stopTranscripts() && send(map[string]any{"event_type": "interaction.status_update", "interaction_id": entry.id, "status": "idle"})
			}
			if !written {
				return false
			}
		case <-ctx.Done():
			if err := bidiClientError(ctx); err != nil {
				SetAccessLogError(r.Context(), err)
				writeLiveInteractionError(connection, err)
			}
			return false
		}
	}
}

// liveInteractionNotice 是不结束连接的客户端事件错误，以 error 事件返回
type liveInteractionNotice struct{ error }

// liveInteractionErrorEvent 是 error 服务端事件
func liveInteractionErrorEvent(err error) map[string]any {
	return map[string]any{"event_type": "error", "error": map[string]any{"code": geminiErrorStatus(err), "message": publicReason(err)}}
}

// writeLiveInteractionError 发送 error 事件后以对应关闭码关闭连接
func writeLiveInteractionError(connection *websocket.Conn, err error) {
	_ = writeBidiJSON(connection, liveInteractionErrorEvent(err))
	_ = closeGeminiLive(connection, err)
}

// handleInteractionAction 处理 POST /interactions/{id}:webrtc，其余路径返回 404
func (s *server) handleInteractionAction(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.PathValue("action"), ":webrtc") {
		handleLiveInteractionWebRTC(w)
		return
	}
	writeRouteNotFound(w, r)
}
