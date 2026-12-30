package aistudio

import (
	"context"
	"io"
	"strings"
)

type streamActivityContextKey struct{}
type streamProgressContextKey struct{}

type streamProgressObserver func(Event)

// ContextWithStreamProgressObserver 注册解码器暂存或隐藏的进度通知，已有回调先执行。
// 回调同步执行，只读用量和结束原因，思考增量不含正文或签名。
func ContextWithStreamProgressObserver(ctx context.Context, observer func(Event)) context.Context {
	if observer == nil {
		return ctx
	}
	if parent := streamProgress(ctx); parent != nil {
		own := observer
		observer = func(event Event) {
			parent(event)
			own(event)
		}
	}
	return context.WithValue(ctx, streamProgressContextKey{}, streamProgressObserver(observer))
}

func streamProgress(ctx context.Context) streamProgressObserver {
	observer, _ := ctx.Value(streamProgressContextKey{}).(streamProgressObserver)
	return observer
}

func (observe streamProgressObserver) reasoning(event Event) {
	if observe == nil || event.Kind != EventReasoning {
		return
	}
	if strings.TrimSpace(event.Text) == "" {
		observe.usage(event.FrameUsage)
		return
	}
	observe(Event{Kind: EventReasoning, Thought: true, FrameUsage: event.FrameUsage})
}

func (observe streamProgressObserver) usage(usage *Usage) {
	if observe != nil && usage != nil {
		observe(Event{Kind: EventUsage, Usage: usage, FrameUsage: usage})
	}
}

type streamActivityReader struct {
	source io.Reader
	notify func(int)
}

// ContextWithStreamActivityObserver 向 ctx 注册上游响应体读取字节数回调
// ctx 已有回调时按先父后子顺序链式触发
func ContextWithStreamActivityObserver(ctx context.Context, observer func(int)) context.Context {
	if parent, _ := ctx.Value(streamActivityContextKey{}).(func(int)); parent != nil {
		own := observer
		observer = func(count int) {
			parent(count)
			own(count)
		}
	}
	return context.WithValue(ctx, streamActivityContextKey{}, observer)
}

func observeStreamActivity(ctx context.Context, source io.Reader) io.Reader {
	observer, _ := ctx.Value(streamActivityContextKey{}).(func(int))
	if observer == nil {
		return source
	}
	return &streamActivityReader{source: source, notify: observer}
}

func (reader *streamActivityReader) Read(buffer []byte) (int, error) {
	count, err := reader.source.Read(buffer)
	if count > 0 {
		reader.notify(count)
	}
	return count, err
}
