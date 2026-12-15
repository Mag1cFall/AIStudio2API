package app

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// hangingAuthBody 模拟 401 响应头到达后响应体挂起的上游流
type hangingAuthBody struct {
	closed    chan struct{}
	closeOnce sync.Once
}

func (b *hangingAuthBody) Read([]byte) (int, error) {
	<-b.closed
	return 0, errors.New("http2: response body closed")
}

func (b *hangingAuthBody) Close() error {
	b.closeOnce.Do(func() {
		close(b.closed)
	})
	return nil
}

// TestReadAuthenticationFailureCancelsHangingBody 验证 401 响应体挂起时 ctx 取消会中断读取并关闭响应体
func TestReadAuthenticationFailureCancelsHangingBody(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	body := &hangingAuthBody{closed: make(chan struct{})}
	response := &aistudio.RPCResponse{
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{"Content-Type": []string{aistudio.JSONProtobufContentType}},
		Body:       body,
	}

	time.AfterFunc(20*time.Millisecond, cancel)

	done := make(chan error, 1)
	go func() {
		_, err := readAuthenticationFailure(ctx, "GenerateContent", response)
		done <- err
	}()

	select {
	case err := <-done:
		var readErr *aistudio.ResponseReadError
		if !errors.As(err, &readErr) {
			t.Fatalf("期望 *aistudio.ResponseReadError，实际得到 %T: %v", err, err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("期望 context.Canceled，实际得到 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ctx 取消后 readAuthenticationFailure 仍在阻塞")
	}

	select {
	case <-body.closed:
	case <-time.After(time.Second):
		t.Fatal("401 响应体未在 ctx 取消时关闭")
	}
}
