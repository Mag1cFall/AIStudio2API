package aistudio

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	fhttp "github.com/Mag1cFall/fhttp"
)

// hangingReadCloser 模拟收到响应头后响应体长期挂起、直到 Close 才解除阻塞的上游流
type hangingReadCloser struct {
	closed    chan struct{}
	closeOnce sync.Once
}

func newHangingReadCloser() *hangingReadCloser {
	return &hangingReadCloser{closed: make(chan struct{})}
}

func (r *hangingReadCloser) Read([]byte) (int, error) {
	<-r.closed
	return 0, errors.New("http2: response body closed")
}

func (r *hangingReadCloser) Close() error {
	r.closeOnce.Do(func() {
		close(r.closed)
	})
	return nil
}

// TestValidateRPCResponseCancelsHangingErrorBody 验证非 200 响应体挂起时 ctx 取消与超时会中断读取并释放租约
func TestValidateRPCResponseCancelsHangingErrorBody(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		prepare func() (context.Context, func())
		wantErr error
	}{
		{
			name:   "cancel",
			status: http.StatusServiceUnavailable,
			prepare: func() (context.Context, func()) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(20*time.Millisecond, cancel)
				return ctx, cancel
			},
			wantErr: context.Canceled,
		},
		{
			name:   "timeout",
			status: http.StatusTooManyRequests,
			prepare: func() (context.Context, func()) {
				return context.WithTimeout(context.Background(), 20*time.Millisecond)
			},
			wantErr: context.DeadlineExceeded,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.prepare()
			defer cancel()

			released := make(chan struct{})
			body := &leaseResponseBody{
				body: newHangingReadCloser(),
				finish: func() error {
					close(released)
					return nil
				},
			}
			response := &RPCResponse{
				StatusCode: tc.status,
				Header:     http.Header{"Content-Type": []string{JSONProtobufContentType}},
				Body:       body,
			}

			done := make(chan error, 1)
			go func() {
				_, err := validateRPCResponse(ctx, "GenerateContent", response)
				done <- err
			}()

			select {
			case err := <-done:
				var readErr *ResponseReadError
				if !errors.As(err, &readErr) {
					t.Fatalf("期望 *ResponseReadError，实际得到 %T: %v", err, err)
				}
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("期望错误包含 %v，实际得到 %v", tc.wantErr, err)
				}
				if retryableAccountError(err) {
					t.Fatalf("ctx 终止产生的读取错误不应判定为可重试: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("ctx 结束后 validateRPCResponse 仍在阻塞读取非 200 响应体")
			}

			select {
			case <-released:
			case <-time.After(time.Second):
				t.Fatal("响应体未关闭，账户租约未释放")
			}
		})
	}
}

// TestValidateRPCResponseCancelsHangingSuccessBody 验证 200 响应体挂起时 ctx 取消会中断读取并返回取消错误
func TestValidateRPCResponseCancelsHangingSuccessBody(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rawBody := newHangingReadCloser()
	response, err := validateRPCResponse(ctx, "CreateInteraction", &RPCResponse{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{JSONProtobufContentType}},
		Body:       rawBody,
	})
	if err != nil {
		t.Fatalf("validateRPCResponse 返回意外错误: %v", err)
	}
	defer response.Body.Close()

	time.AfterFunc(20*time.Millisecond, cancel)

	done := make(chan error, 1)
	go func() {
		_, readErr := io.ReadAll(response.Body)
		done <- readErr
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("期望 context.Canceled，实际得到 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ctx 取消后 200 响应体读取仍在阻塞")
	}

	select {
	case <-rawBody.closed:
	case <-time.After(time.Second):
		t.Fatal("底层响应体未在 ctx 取消时关闭")
	}
}

// TestBrowserResponseBodyCancelsHangingRead 验证 browserResponseBody 在请求 ctx 取消时中断阻塞读取并关闭底层流
func TestBrowserResponseBodyCancelsHangingRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rawBody := newHangingReadCloser()
	source := &fhttp.Response{
		Body:    rawBody,
		Trailer: fhttp.Header{"Grpc-Status": []string{"0"}},
	}
	trailer := http.Header{}
	body := &browserResponseBody{
		body:    bindResponseBody(ctx, source.Body),
		source:  source,
		trailer: trailer,
	}
	defer body.Close()

	time.AfterFunc(20*time.Millisecond, cancel)

	done := make(chan error, 1)
	go func() {
		_, readErr := io.ReadAll(body)
		done <- readErr
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("期望 context.Canceled，实际得到 %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("ctx 取消后 browserResponseBody 读取仍在阻塞")
	}

	select {
	case <-rawBody.closed:
	case <-time.After(time.Second):
		t.Fatal("底层 fhttp 响应体未在 ctx 取消时关闭")
	}
}
