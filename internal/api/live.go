package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/gorilla/websocket"
)

const (
	bidiWriteTimeout          = 10 * time.Second
	bidiCloseTimeout          = 5 * time.Second
	bidiCloseHandshakeTimeout = time.Second
	bidiSetupTimeout          = 10 * time.Second
	bidiMaxClientFrame        = 8 << 20
)

var bidiUpgrader = websocket.Upgrader{
	CheckOrigin: func(*http.Request) bool { return true },
}

type bidiClientMessage struct {
	Type            string                    `json:"type"`
	Text            string                    `json:"text,omitempty"`
	MIMEType        string                    `json:"mime_type,omitempty"`
	Data            []byte                    `json:"data,omitempty"`
	ToolResponses   []aistudio.FunctionResult `json:"tool_responses,omitempty"`
	WeightedPrompts []aistudio.WeightedPrompt `json:"weighted_prompts,omitempty"`
	MusicConfig     json.RawMessage           `json:"music_config,omitempty"`
	PlaybackControl string                    `json:"playback_control,omitempty"`
	// SystemInstruction、Tools 与 GoogleSearch 属于 context_update，字段缺省表示不更新
	SystemInstruction *string                         `json:"system_instruction,omitempty"`
	Tools             *[]aistudio.FunctionDeclaration `json:"tools,omitempty"`
	GoogleSearch      *bool                           `json:"google_search,omitempty"`
	// Turns 与 TurnComplete 属于 client_content，只由标准 Live 端点填写
	Turns        []aistudio.BidiTurn `json:"-"`
	TurnComplete bool                `json:"-"`
}

type bidiClientSetup struct {
	Type              string                            `json:"type"`
	Model             string                            `json:"model"`
	InputModalities   []string                          `json:"input_modalities"`
	OutputModalities  []string                          `json:"output_modalities"`
	Tools             []aistudio.FunctionDeclaration    `json:"tools"`
	SessionToken      string                            `json:"session_token,omitempty"`
	Translation       *aistudio.BidiTranslationConfig   `json:"translation,omitempty"`
	Transcription     *aistudio.BidiTranscriptionConfig `json:"transcription,omitempty"`
	SystemInstruction string                            `json:"system_instruction,omitempty"`
	Voice             string                            `json:"voice,omitempty"`
	LanguageCode      string                            `json:"language_code,omitempty"`
	MediaResolution   string                            `json:"media_resolution,omitempty"`
	ThinkingLevel     string                            `json:"thinking_level,omitempty"`
	ContextWindow                     *aistudio.BidiContextWindow              `json:"context_window_compression,omitempty"`
	AutomaticActivityDetection        *aistudio.BidiAutomaticActivityDetection `json:"automatic_activity_detection,omitempty"`
	ActivityHandling                  string                                   `json:"activity_handling,omitempty"`
	InterimTranscriptTimestampEnabled bool                                     `json:"interim_transcript_timestamp_enabled,omitempty"`
	SessionResumption                 bool                                     `json:"session_resumption,omitempty"`
	GoogleSearch                      bool                                     `json:"google_search,omitempty"`
	ProactiveAudio    bool                              `json:"proactive_audio,omitempty"`
	ProactiveVideo    bool                              `json:"proactive_video,omitempty"`
	AffectiveDialog   bool                              `json:"enable_affective_dialog,omitempty"`
	// TurnCoverage 为 only_activity、all_input 或 audio_activity_and_all_video
	TurnCoverage string `json:"turn_coverage,omitempty"`
}

type bidiServerMessage struct {
	Type          string                      `json:"type"`
	Model         string                      `json:"model,omitempty"`
	Text          string                      `json:"text,omitempty"`
	MIMEType      string                      `json:"mime_type,omitempty"`
	Data          []byte                      `json:"data,omitempty"`
	Grounding     *aistudio.GroundingMetadata `json:"grounding,omitempty"`
	Transcription *aistudio.BidiTranscription `json:"transcription,omitempty"`
	ToolCall      *aistudio.FunctionCall      `json:"tool_call,omitempty"`
	ToolCallIDs   []string                    `json:"tool_call_ids,omitempty"`
	SessionToken  string                      `json:"session_token,omitempty"`
	Resumable     bool                        `json:"resumable,omitempty"`
	TimeLeft      string                      `json:"time_left,omitempty"`
	Raw           json.RawMessage             `json:"raw,omitempty"`
	Error         string                      `json:"error,omitempty"`
	Code          string                      `json:"code,omitempty"`
}

// bidiClientCause 区分客户端输入或发送错误与父上下文的取消
type bidiClientCause struct{ err error }

func (cause bidiClientCause) Error() string { return cause.err.Error() }
func (cause bidiClientCause) Unwrap() error { return cause.err }

// bidiClientError 返回由客户端输入或发送失败记录的取消原因，正常取消返回 nil
func bidiClientError(ctx context.Context) error {
	var cause bidiClientCause
	if errors.As(context.Cause(ctx), &cause) {
		return cause.err
	}
	return nil
}

// Hijack 让 WebSocket upgrade 穿过访问日志响应包装器
func (writer *accessLogResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	connection, readWriter, err := http.NewResponseController(writer.ResponseWriter).Hijack()
	if err == nil && writer.status == 0 {
		writer.status = http.StatusSwitchingProtocols
	}
	return connection, readWriter, err
}

func (s *server) handleGeminiLive(w http.ResponseWriter, r *http.Request) {
	s.serveBidi(w, r, aistudio.BidiModeLive)
}

func (s *server) handleRoboticsStream(w http.ResponseWriter, r *http.Request) {
	s.serveBidi(w, r, aistudio.BidiModeRobotics)
}

// serveBidi 升级并驱动一条双向会话：readBidiClientMessages 独占读连接，writeBidiEvents 独占写消息
// 读协程遇超限帧走并发安全的 WriteControl 关闭；主协程等写协程结束后统一取消上下文、关闭连接并回收其余协程
func (s *server) serveBidi(w http.ResponseWriter, r *http.Request, mode aistudio.BidiMode) {
	service, ok := s.service.(aistudio.BidiService)
	if !ok {
		writeOpenAIError(w, http.StatusNotImplemented, "unsupported_feature", "bidi service is unavailable")
		return
	}
	connection, err := bidiUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	connection.SetReadLimit(bidiMaxClientFrame)
	_ = connection.SetReadDeadline(time.Now().Add(bidiSetupTimeout))
	var setup bidiClientSetup
	if err := connection.ReadJSON(&setup); err != nil {
		if errors.Is(err, websocket.ErrReadLimit) {
			closeBidiTooBig(connection)
			return
		}
		_ = connection.Close()
		return
	}
	request, inputModalities, err := bidiRequestFromSetup(mode, setup)
	if err != nil {
		SetAccessLogError(r.Context(), err)
		_ = writeBidiJSON(connection, bidiServerMessage{Type: "error", Code: "invalid_request", Error: publicReason(err)})
		_ = connection.Close()
		return
	}
	_ = connection.SetReadDeadline(time.Time{})
	startedAt := time.Now()
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	clientMessages := make(chan bidiClientMessage, 8)
	readerDone := make(chan struct{})
	go readBidiClientMessages(ctx, cancel, connection, clientMessages, readerDone)
	opened, err := service.OpenBidi(ctx, request)
	if err != nil {
		SetAccessLogError(r.Context(), err)
		_ = writeBidiJSON(connection, bidiErrorMessage(err))
		finishBidiSession(r, cancel, connection, nil, false, readerDone, nil)
		return
	}
	session := wrapLiveRelay(ctx, service, request, opened, nil, request.ContextWindow != nil)
	meter := newLiveMeter(time.Now())
	writerDone := make(chan bool, 1)
	senderDone := make(chan struct{})
	go func() {
		writerDone <- s.streamBidiEvents(
			ctx, connection, r, opened.Model(), session.Events(), startedAt, meter,
		)
	}()
	go sendBidiClientMessages(
		ctx, cancel, session, inputModalities, len(request.Tools) > 0, clientMessages, meter, senderDone,
	)
	waitClose := <-writerDone
	meter.apply(r.Context())
	finishBidiSession(r, cancel, connection, session.Close, waitClose, readerDone, senderDone)
}

// finishBidiSession 取消会话上下文、关闭上游会话并回收读写协程，waitClose 为 true 时先等待对端回应关闭帧至多 1 秒再关闭连接
func finishBidiSession(
	r *http.Request,
	cancel context.CancelCauseFunc,
	connection *websocket.Conn,
	closeSession func() error,
	waitClose bool,
	readerDone <-chan struct{},
	senderDone <-chan struct{},
) {
	cancel(nil)
	if waitClose {
		timer := time.NewTimer(bidiCloseHandshakeTimeout)
		select {
		case <-readerDone:
			timer.Stop()
		case <-timer.C:
		}
	}
	_ = connection.Close()
	if closeSession != nil {
		if closeErr := closeSession(); closeErr != nil {
			SetAccessLogError(r.Context(), closeErr)
		}
	}
	waitBidiRoutine(readerDone)
	if senderDone != nil {
		waitBidiRoutine(senderDone)
	}
}

func bidiRequestFromSetup(
	mode aistudio.BidiMode,
	setup bidiClientSetup,
) (aistudio.BidiRequest, map[string]bool, error) {
	if setup.Type != "setup" {
		return aistudio.BidiRequest{}, nil, fmt.Errorf("%w: 首帧 type 必须是 setup", aistudio.ErrInvalidArgument)
	}
	model := strings.TrimSpace(setup.Model)
	if model == "" {
		return aistudio.BidiRequest{}, nil, fmt.Errorf("%w: bidi model 不能为空", aistudio.ErrInvalidArgument)
	}
	input, err := bidiModalitySet(setup.InputModalities)
	if err != nil {
		return aistudio.BidiRequest{}, nil, err
	}
	var output map[string]bool
	if mode == aistudio.BidiModeRobotics || len(setup.OutputModalities) > 0 {
		if output, err = bidiModalitySet(setup.OutputModalities); err != nil {
			return aistudio.BidiRequest{}, nil, err
		}
	}
	request := aistudio.BidiRequest{
		Model: model, Mode: mode, Tools: setup.Tools, SessionToken: strings.TrimSpace(setup.SessionToken),
		SessionResumption: setup.SessionResumption,
	}
	switch mode {
	case aistudio.BidiModeLive:
		for modality := range input {
			if modality != "text" && modality != "audio" && modality != "image" {
				return aistudio.BidiRequest{}, nil, fmt.Errorf("%w: live input modality %q 不可用", aistudio.ErrInvalidArgument, modality)
			}
		}
		if len(output) > 0 {
			if len(output) != 1 || !output["audio"] && !output["text"] {
				return aistudio.BidiRequest{}, nil, fmt.Errorf("%w: live output_modalities 必须是 [audio] 或 [text]", aistudio.ErrInvalidArgument)
			}
			request.OutputModality = "audio"
			if output["text"] {
				request.OutputModality = "text"
			}
		}
		request.Translation = setup.Translation
		request.Transcription = setup.Transcription
		request.SystemInstruction = setup.SystemInstruction
		request.Voice = strings.TrimSpace(setup.Voice)
		request.LanguageCode = strings.TrimSpace(setup.LanguageCode)
		request.MediaResolution = strings.ToLower(strings.TrimSpace(setup.MediaResolution))
		request.ThinkingLevel = strings.ToLower(strings.TrimSpace(setup.ThinkingLevel))
		request.ContextWindow = setup.ContextWindow
		request.AutomaticActivityDetection = setup.AutomaticActivityDetection
		request.InterimTranscriptTimestampEnabled = setup.InterimTranscriptTimestampEnabled
		if setup.ActivityHandling != "" {
			handling, ok := bidiActivityHandlings[strings.ToLower(strings.TrimSpace(setup.ActivityHandling))]
			if !ok {
				return aistudio.BidiRequest{}, nil, fmt.Errorf("%w: activity_handling 必须是 start_of_activity_interrupts 或 no_interruption", aistudio.ErrInvalidArgument)
			}
			request.ActivityHandling = handling
		}
		request.GoogleSearch = setup.GoogleSearch
		request.ProactiveAudio = setup.ProactiveAudio
		request.ProactiveVideo = setup.ProactiveVideo
		request.AffectiveDialog = setup.AffectiveDialog
		if setup.TurnCoverage != "" {
			coverage, ok := bidiTurnCoverages[strings.ToLower(strings.TrimSpace(setup.TurnCoverage))]
			if !ok {
				return aistudio.BidiRequest{}, nil, fmt.Errorf("%w: turn_coverage 必须是 only_activity、all_input 或 audio_activity_and_all_video", aistudio.ErrInvalidArgument)
			}
			request.TurnCoverage = coverage
		}
		if input["audio"] || input["image"] {
			request.ModelAccessScope = aistudio.ModelAccessKey("bidi-media", model)
		}
	case aistudio.BidiModeRobotics:
		if len(input) != 1 || !input["text"] {
			return aistudio.BidiRequest{}, nil, fmt.Errorf("%w: robotics input_modalities 必须是 [text]", aistudio.ErrInvalidArgument)
		}
		if len(output) != 1 || !output["text"] {
			return aistudio.BidiRequest{}, nil, fmt.Errorf("%w: robotics output_modalities 必须是 [text]", aistudio.ErrInvalidArgument)
		}
		if setup.Translation != nil || setup.Transcription != nil {
			return aistudio.BidiRequest{}, nil, fmt.Errorf("%w: robotics 不支持 translation 或 transcription", aistudio.ErrInvalidArgument)
		}
		if strings.TrimSpace(setup.LanguageCode) != "" {
			return aistudio.BidiRequest{}, nil, fmt.Errorf("%w: 模型 %s 不支持 %s", aistudio.ErrInvalidArgument, model, "language_code")
		}
		if setup.SystemInstruction != "" || setup.Voice != "" || setup.MediaResolution != "" || setup.ThinkingLevel != "" || setup.ContextWindow != nil || setup.GoogleSearch ||
			setup.ProactiveAudio || setup.ProactiveVideo || setup.AffectiveDialog || setup.TurnCoverage != "" {
			return aistudio.BidiRequest{}, nil, fmt.Errorf("%w: robotics 不支持 system_instruction、voice、media_resolution、thinking_level、context_window_compression、google_search、proactive_audio、proactive_video、enable_affective_dialog 与 turn_coverage", aistudio.ErrInvalidArgument)
		}
		request.ModelAccessScope = aistudio.ModelAccessKey("bidi-media", model)
	}
	if _, _, _, err := aistudio.EncodeBidiSetupRequest(request, aistudio.RequestContext{}); err != nil {
		return aistudio.BidiRequest{}, nil, fmt.Errorf("%w: %v", aistudio.ErrInvalidArgument, err)
	}
	return request, input, nil
}

// bidiTurnCoverages 是 turn_coverage 取值与上游 RealtimeInputConfig.turn_coverage 枚举值
var bidiTurnCoverages = map[string]int64{"only_activity": 1, "all_input": 2, "audio_activity_and_all_video": 3}

// bidiActivityHandlings 是 activity_handling 取值与上游 RealtimeInputConfig.activity_handling 枚举值
var bidiActivityHandlings = map[string]int64{"start_of_activity_interrupts": 1, "no_interruption": 2}

func bidiModalitySet(values []string) (map[string]bool, error) {
	if len(values) == 0 {
		return nil, fmt.Errorf("%w: modality 列表不能为空", aistudio.ErrInvalidArgument)
	}
	result := make(map[string]bool, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" || result[value] {
			return nil, fmt.Errorf("%w: modality %q 无效", aistudio.ErrInvalidArgument, value)
		}
		result[value] = true
	}
	return result, nil
}

func readBidiClientMessages(
	ctx context.Context,
	cancel context.CancelCauseFunc,
	connection *websocket.Conn,
	messages chan<- bidiClientMessage,
	done chan<- struct{},
) {
	defer close(done)
	defer close(messages)
	defer cancel(nil)
	for {
		var message bidiClientMessage
		if err := connection.ReadJSON(&message); err != nil {
			var syntax *json.SyntaxError
			var mismatch *json.UnmarshalTypeError
			switch {
			case errors.Is(err, websocket.ErrReadLimit):
				closeBidiTooBig(connection)
			case errors.As(err, &syntax), errors.As(err, &mismatch), errors.Is(err, io.ErrUnexpectedEOF):
				cancel(bidiClientCause{err: fmt.Errorf("%w: invalid client message: %v", aistudio.ErrInvalidArgument, err)})
				for {
					if _, _, readErr := connection.ReadMessage(); readErr != nil {
						return
					}
				}
			}
			return
		}
		select {
		case messages <- message:
		case <-ctx.Done():
			return
		}
	}
}

// closeBidiTooBig 发送 1009 关闭帧，读完客户端已发出的数据后关闭连接
func closeBidiTooBig(connection *websocket.Conn) {
	_ = connection.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "message too big"),
		time.Now().Add(bidiWriteTimeout),
	)
	raw := connection.UnderlyingConn()
	_ = raw.SetReadDeadline(time.Now().Add(bidiWriteTimeout))
	_, _ = io.Copy(io.Discard, raw)
	_ = connection.Close()
}

// liveMeter 累计单个 Live 会话的整秒音视频时长与上游用量
type liveMeter struct {
	mu           sync.Mutex
	startedAt    time.Time
	lastVideoSec int64
	videoSecs    int64
	total        *aistudio.Usage
	turn         *aistudio.Usage
}

func newLiveMeter(startedAt time.Time) *liveMeter {
	return &liveMeter{startedAt: startedAt, lastVideoSec: -1}
}

func (m *liveMeter) markVideo() {
	if m == nil {
		return
	}
	sec := max(int64(time.Since(m.startedAt)/time.Second), 0)
	m.mu.Lock()
	if sec > m.lastVideoSec {
		m.lastVideoSec = sec
		m.videoSecs++
	}
	m.mu.Unlock()
}

func (m *liveMeter) recordUsage(raw json.RawMessage) {
	if m == nil {
		return
	}
	usage, ok := aistudio.DecodeBidiUsage(raw)
	if !ok {
		return
	}
	m.mu.Lock()
	m.turn = &usage
	m.mu.Unlock()
}

func (m *liveMeter) endTurn() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.turn != nil {
		m.total = accumulateLiveUsage(m.total, *m.turn)
		m.turn = nil
	}
	m.mu.Unlock()
}

func (m *liveMeter) apply(ctx context.Context) {
	if m == nil {
		return
	}
	totalSecs := max(int64(time.Since(m.startedAt)/time.Second), 0)
	m.mu.Lock()
	if m.turn != nil {
		m.total = accumulateLiveUsage(m.total, *m.turn)
		m.turn = nil
	}
	videoSecs := min(m.videoSecs, totalSecs)
	audioSecs := totalSecs - videoSecs
	usage := m.total
	m.mu.Unlock()
	if usage != nil {
		SetAccessLogGenerationResult(ctx, usage, 0)
	}
	SetAccessLogLiveDuration(ctx, audioSecs, videoSecs)
}

func accumulateLiveUsage(base *aistudio.Usage, add aistudio.Usage) *aistudio.Usage {
	if base == nil {
		copied := add
		if add.Details != nil {
			details := *add.Details
			copied.Details = &details
		}
		return &copied
	}
	base.InputTokens += add.InputTokens
	base.CachedTokens += add.CachedTokens
	base.OutputTokens += add.OutputTokens
	base.ReasoningTokens += add.ReasoningTokens
	base.ToolTokens += add.ToolTokens
	base.TotalTokens += add.TotalTokens
	if add.Details != nil {
		if base.Details == nil {
			base.Details = &aistudio.UsageDetails{}
		}
		base.Details.PromptTokensDetails = addModalityTokens(base.Details.PromptTokensDetails, add.Details.PromptTokensDetails)
		base.Details.CacheTokensDetails = addModalityTokens(base.Details.CacheTokensDetails, add.Details.CacheTokensDetails)
		base.Details.CandidatesTokensDetails = addModalityTokens(base.Details.CandidatesTokensDetails, add.Details.CandidatesTokensDetails)
		base.Details.ToolUsePromptTokensDetails = addModalityTokens(base.Details.ToolUsePromptTokensDetails, add.Details.ToolUsePromptTokensDetails)
	}
	return base
}

func sendBidiClientMessages(
	ctx context.Context,
	cancel context.CancelCauseFunc,
	session liveUpstream,
	inputModalities map[string]bool,
	toolsEnabled bool,
	messages <-chan bidiClientMessage,
	meter *liveMeter,
	done chan<- struct{},
) {
	defer close(done)
	for {
		select {
		case <-ctx.Done():
			return
		case message, ok := <-messages:
			if !ok {
				return
			}
			var err error
			switch message.Type {
			case "text":
				if !inputModalities["text"] {
					err = fmt.Errorf("%w: text 未在 setup input_modalities 中声明", aistudio.ErrInvalidArgument)
				} else {
					err = session.SendText(ctx, message.Text)
				}
			case "audio":
				if !inputModalities["audio"] {
					err = fmt.Errorf("%w: audio 未在 setup input_modalities 中声明", aistudio.ErrInvalidArgument)
				} else {
					mimeType := strings.TrimSpace(message.MIMEType)
					if mimeType == "" {
						mimeType = "audio/pcm"
					}
					data := message.Data
					if len(data) > 0 && strings.HasPrefix(strings.ToLower(mimeType), "audio/pcm") {
						data, err = normalizeLiveAudioPCM(mimeType, data)
						mimeType = "audio/pcm"
					}
					if err == nil {
						err = session.SendMedia(ctx, mimeType, data)
					}
				}
			case "image":
				if !inputModalities["image"] {
					err = fmt.Errorf("%w: image 未在 setup input_modalities 中声明", aistudio.ErrInvalidArgument)
				} else if message.MIMEType == "" {
					message.MIMEType = "image/jpeg"
				}
				if err == nil {
					if err = session.SendMedia(ctx, message.MIMEType, message.Data); err == nil {
						meter.markVideo()
					}
				}
			case "media_end":
				if !inputModalities["audio"] && !inputModalities["image"] {
					err = fmt.Errorf("%w: media_end 未在 setup input_modalities 中声明", aistudio.ErrInvalidArgument)
				} else {
					err = session.SendMediaEnd(ctx)
				}
			case "activity_start":
				err = session.SendActivityStart(ctx)
			case "activity_end":
				err = session.SendActivityEnd(ctx)
			case "tool_response":
				if !toolsEnabled {
					err = fmt.Errorf("%w: tool_response 的 setup 未声明 tools", aistudio.ErrInvalidArgument)
				} else {
					err = session.SendToolResponses(ctx, message.ToolResponses)
				}
			case "client_content":
				if message.Turns == nil {
					err = fmt.Errorf("%w: unsupported bidi message type %q", aistudio.ErrInvalidArgument, message.Type)
				} else {
					err = session.SendClientContent(ctx, message.Turns, message.TurnComplete)
				}
			case "context_update":
				update := aistudio.BidiContextUpdate{SystemInstruction: message.SystemInstruction}
				if message.Tools != nil || message.GoogleSearch != nil {
					update.UpdateTools = true
					if message.Tools != nil {
						update.Tools = *message.Tools
					}
					update.GoogleSearch = message.GoogleSearch != nil && *message.GoogleSearch
				}
				if err = session.SendContextUpdate(ctx, update); err == nil && update.UpdateTools {
					toolsEnabled = len(update.Tools) > 0
				}
			case "music_prompts":
				err = session.SendMusicPrompts(ctx, message.WeightedPrompts)
			case "music_config":
				var config []byte
				config, err = geminiCamelKeys(message.MusicConfig)
				if err == nil {
					err = session.SendMusicConfig(ctx, config)
				}
			case "playback":
				err = session.SendPlaybackControl(ctx, message.PlaybackControl)
			case "close":
				_ = session.Close()
				cancel(nil)
				return
			default:
				err = fmt.Errorf("%w: unsupported bidi message type %q", aistudio.ErrInvalidArgument, message.Type)
			}
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					cancel(bidiClientCause{err: err})
				}
				return
			}
		}
	}
}

func (s *server) writeBidiEvents(
	ctx context.Context,
	connection *websocket.Conn,
	r *http.Request,
	model string,
	events <-chan aistudio.BidiEvent,
	startedAt time.Time,
	meter *liveMeter,
	done chan<- struct{},
) {
	defer close(done)
	s.streamBidiEvents(ctx, connection, r, model, events, startedAt, meter)
}

// streamBidiEvents 将上游事件写到 /v1/live 连接，正常结束或收到 go_away(0s) 时发送 1000 关闭帧并返回 true
func (s *server) streamBidiEvents(
	ctx context.Context,
	connection *websocket.Conn,
	r *http.Request,
	model string,
	events <-chan aistudio.BidiEvent,
	startedAt time.Time,
	meter *liveMeter,
) bool {
	if err := writeBidiJSON(connection, bidiServerMessage{Type: "session_opened", Model: model}); err != nil {
		return false
	}
	first := true
	for {
		select {
		case event, ok := <-events:
			if err := bidiClientError(ctx); err != nil {
				SetAccessLogError(r.Context(), err)
				_ = writeBidiJSON(connection, bidiErrorMessage(err))
				return false
			}
			if !ok {
				if ctx.Err() == nil {
					return closeGeminiLive(connection, nil) == nil
				}
				return false
			}
			if first {
				SetAccessLogFirstEvent(r.Context(), time.Since(startedAt), 0)
				first = false
			}
			switch event.Kind {
			case aistudio.BidiEventUsage:
				meter.recordUsage(event.Raw)
			case aistudio.BidiEventTurnComplete:
				meter.endTurn()
			}
			message := mapBidiServerEvent(event)
			if event.Err != nil {
				SetAccessLogError(r.Context(), event.Err)
				message = bidiErrorMessage(event.Err)
				message.Raw = event.Raw
			}
			if err := writeBidiJSON(connection, message); err != nil {
				return false
			}
			if event.Kind == aistudio.BidiEventError {
				return false
			}
			if event.Kind == aistudio.BidiEventClosed || event.Kind == aistudio.BidiEventGoAway && event.TimeLeft == "0s" {
				return closeGeminiLive(connection, nil) == nil
			}
		case <-ctx.Done():
			if err := bidiClientError(ctx); err != nil {
				SetAccessLogError(r.Context(), err)
				_ = writeBidiJSON(connection, bidiErrorMessage(err))
			}
			return false
		}
	}
}

func bidiErrorMessage(err error) bidiServerMessage {
	message := bidiServerMessage{Type: "error", Error: publicReason(err)}
	var coded errorCodeProvider
	switch {
	case errors.Is(err, aistudio.ErrInvalidArgument):
		message.Code = "invalid_request"
	case errors.As(err, &coded):
		message.Code = coded.ErrorCode()
	}
	return message
}

func writeBidiJSON(connection *websocket.Conn, value any) error {
	if err := connection.SetWriteDeadline(time.Now().Add(bidiWriteTimeout)); err != nil {
		return err
	}
	return connection.WriteJSON(value)
}

func waitBidiRoutine(done <-chan struct{}) {
	timer := time.NewTimer(bidiCloseTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func mapBidiServerEvent(event aistudio.BidiEvent) bidiServerMessage {
	message := bidiServerMessage{
		Type: string(event.Kind), Text: event.Text, Grounding: event.Grounding, Transcription: event.Transcription,
		ToolCall: event.ToolCall, SessionToken: event.SessionToken, Resumable: event.Resumable,
		ToolCallIDs: event.ToolCallIDs, TimeLeft: event.TimeLeft,
		Raw: event.Raw,
	}
	if event.Media != nil {
		message.MIMEType = event.Media.MIME
		message.Data = event.Media.Data
	}
	return message
}
