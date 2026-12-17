package api

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"
)

// keepaliveWriter 在非流式响应写出前按心跳间隔输出换行，首个换行以 200 JSON 提交响应头，后续失败状态记入访问日志
// mu 保护 timer、committed 与 stopped 并串行化心跳与 stop；Header/WriteHeader/Write 均先 stop 再写底层
type keepaliveWriter struct {
	http.ResponseWriter
	ctx       context.Context
	mu        sync.Mutex
	timer     *time.Timer
	committed bool
	stopped   bool
}

func (s *server) responseModes() ResponseModes {
	if s.config.ResponseModes == nil {
		return ResponseModes{}
	}
	return s.config.ResponseModes()
}

// nonstreamKeepalive 在开启非流式保活时返回带保活的 ResponseWriter，以及在处理函数返回前调用的停止函数
func (s *server) nonstreamKeepalive(w http.ResponseWriter, r *http.Request) (http.ResponseWriter, func()) {
	if !s.responseModes().NonstreamKeepalive {
		return w, func() {}
	}
	writer := &keepaliveWriter{ResponseWriter: w, ctx: r.Context()}
	writer.mu.Lock()
	writer.timer = time.AfterFunc(streamHeartbeatInterval, writer.beat)
	writer.mu.Unlock()
	return writer, writer.stop
}

func (writer *keepaliveWriter) beat() {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.stopped {
		return
	}
	if !writer.committed {
		writer.ResponseWriter.Header().Set("Content-Type", "application/json")
		writer.ResponseWriter.Header().Set("X-Accel-Buffering", "no")
		writer.ResponseWriter.WriteHeader(http.StatusOK)
		writer.committed = true
	}
	if _, err := io.WriteString(writer.ResponseWriter, "\n"); err != nil {
		return
	}
	if flushResponse(writer.ResponseWriter) != nil {
		return
	}
	writer.timer.Reset(streamHeartbeatInterval)
}

// stop 停止保活，之后的写入直接到达底层 ResponseWriter
func (writer *keepaliveWriter) stop() {
	writer.mu.Lock()
	writer.stopped = true
	writer.timer.Stop()
	writer.mu.Unlock()
}

// Header 停止保活后返回响应头，处理函数只在写出最终响应前访问它
func (writer *keepaliveWriter) Header() http.Header {
	writer.stop()
	return writer.ResponseWriter.Header()
}

// WriteHeader 在响应头未提交时写出状态码，已提交时把状态码记入访问日志
func (writer *keepaliveWriter) WriteHeader(status int) {
	writer.stop()
	if !writer.committed {
		writer.ResponseWriter.WriteHeader(status)
		return
	}
	setAccessLogFailureStatus(writer.ctx, status)
}

func (writer *keepaliveWriter) Write(data []byte) (int, error) {
	writer.stop()
	return writer.ResponseWriter.Write(data)
}

func (writer *keepaliveWriter) setError(message string) {
	setAccessLogResponseError(writer.ResponseWriter, message)
}

func (writer *keepaliveWriter) Unwrap() http.ResponseWriter {
	return writer.ResponseWriter
}

// 流式响应的心跳帧
// OpenAI 与 Interactions 为 SSE 注释（Responses 写出开场事件后改用 progressFrame）
// Anthropic 为官方 ping 事件，Gemini 为官方 SDK 按 \n\n 切帧后跳过的空帧
const (
	sseHeartbeat       = ": ping\n\n"
	anthropicHeartbeat = "event: ping\ndata: {\"type\":\"ping\"}\n\n"
	geminiHeartbeat    = "\n\n"
)

// streamKeepalive 包装流式响应的 ResponseWriter，静默满心跳间隔时写出心跳帧，响应头由 open 或首个心跳触发写出
// mu 保护 frame、timer、opened 与 stopped，并串行化心跳协程与调用方对底层 ResponseWriter 的写与刷新
type streamKeepalive struct {
	http.ResponseWriter
	frame     func() string
	mu        sync.Mutex
	timer     *time.Timer
	lastWrite time.Time
	opened    bool
	stopped   bool
}

// keepStreamAlive 返回静默满心跳间隔时写出 frame 的流式 ResponseWriter，首个事件可能晚于心跳间隔的流式响应用它在等待期间写出响应头与心跳
func keepStreamAlive(w http.ResponseWriter, frame string) *streamKeepalive {
	writer := &streamKeepalive{ResponseWriter: w, frame: func() string { return frame }, lastWrite: time.Now()}
	writer.mu.Lock()
	writer.timer = time.AfterFunc(streamHeartbeatInterval, writer.onTimer)
	writer.mu.Unlock()
	return writer
}

// openStream 写出流式响应头并返回静默满心跳间隔时写出 frame 的 ResponseWriter，响应头写出失败时停止心跳
func openStream(w http.ResponseWriter, frame string) (*streamKeepalive, error) {
	writer := keepStreamAlive(w, frame)
	if err := writer.open(); err != nil {
		writer.stop()
		return writer, err
	}
	return writer, nil
}

func (writer *streamKeepalive) setFrame(frame func() string) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	writer.frame = frame
}

// open 写出流式响应头，已写出时不再写
func (writer *streamKeepalive) open() error {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.openLocked()
}

func (writer *streamKeepalive) openLocked() error {
	if writer.opened {
		return nil
	}
	writer.opened = true
	return streamHeaders(writer.ResponseWriter)
}

func (writer *streamKeepalive) onTimer() {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.stopped {
		return
	}
	if elapsed := time.Since(writer.lastWrite); elapsed < streamHeartbeatInterval {
		writer.timer.Reset(streamHeartbeatInterval - elapsed)
		return
	}
	writer.beatLocked()
}

func (writer *streamKeepalive) beatLocked() {
	if writer.openLocked() != nil {
		return
	}
	if _, err := io.WriteString(writer.ResponseWriter, writer.frame()); err != nil {
		return
	}
	if flushResponse(writer.ResponseWriter) != nil {
		return
	}
	writer.lastWrite = time.Now()
	writer.timer.Reset(streamHeartbeatInterval)
}

// stop 停止心跳，返回响应头是否已写出
func (writer *streamKeepalive) stop() bool {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	writer.stopped = true
	writer.timer.Stop()
	return writer.opened
}

// Write 写出数据并把下一次心跳推迟到心跳间隔之后
func (writer *streamKeepalive) Write(data []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if !writer.stopped {
		writer.lastWrite = time.Now()
	}
	return writer.ResponseWriter.Write(data)
}

// writeFrame 与心跳互斥地调用 build 并写出它返回的帧，把下一次心跳推迟到心跳间隔之后
func (writer *streamKeepalive) writeFrame(build func() ([]byte, error)) error {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	frame, err := build()
	if err != nil {
		return err
	}
	if !writer.stopped {
		writer.lastWrite = time.Now()
	}
	if _, err := writer.ResponseWriter.Write(frame); err != nil {
		return err
	}
	return flushResponse(writer.ResponseWriter)
}

// writeAndFlush 在单次加锁内写出完整帧、推迟下一次心跳并刷新底层 ResponseWriter
func (writer *streamKeepalive) writeAndFlush(frame []byte) error {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if !writer.stopped {
		writer.lastWrite = time.Now()
	}
	if _, err := writer.ResponseWriter.Write(frame); err != nil {
		return err
	}
	return flushResponse(writer.ResponseWriter)
}

// FlushError 与心跳互斥地刷新底层 ResponseWriter
func (writer *streamKeepalive) FlushError() error {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return flushResponse(writer.ResponseWriter)
}

func (writer *streamKeepalive) setError(message string) {
	setAccessLogResponseError(writer.ResponseWriter, message)
}

func (writer *streamKeepalive) Unwrap() http.ResponseWriter {
	return writer.ResponseWriter
}
