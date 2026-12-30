package aistudio

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
)

type forwardRoundTrip func(*http.Request) (*http.Response, error)

func (send forwardRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return send(request)
}

// forwardSession 返回前向请求由 send 应答的会话
func forwardSession(ctx context.Context, send forwardRoundTrip) *BidiSession {
	ctx, cancel := context.WithCancel(ctx)
	return &BidiSession{ctx: ctx, cancel: cancel, rid: 100, headers: make(http.Header), client: &http.Client{Transport: send}}
}

// TestBidiForwardOrder 前向通道最多 3 个 POST 同时在途，其余消息合并到下一个 POST，消息、RID 与 ofs 保持发送顺序
func TestBidiForwardOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var posts []string
		release := make(chan struct{})
		session := forwardSession(t.Context(), func(request *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(request.Body)
			form, _ := url.ParseQuery(string(body))
			post := request.URL.Query().Get("RID") + " " + form.Get("ofs")
			count, _ := strconv.Atoi(form.Get("count"))
			for index := range count {
				post += " " + form.Get("req"+strconv.Itoa(index)+"___data__")
			}
			posts = append(posts, post)
			request.Context().Value(requestWroteHeadersKey{}).(func())()
			<-release
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("7\n[1,9,7]")), Request: request}, nil
		})
		defer session.cancel()
		for _, message := range []string{"a", "b", "c", "d", "e"} {
			if err := session.enqueueMessage(t.Context(), []byte(message), false, false); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		if want := []string{"100 0 a", "101 1 b", "102 2 c"}; !slices.Equal(posts, want) {
			t.Fatalf("在途的 POST = %q，期望 %q", posts, want)
		}
		close(release)
		synctest.Wait()
		if want := []string{"100 0 a", "101 1 b", "102 2 c", "103 3 d e"}; !slices.Equal(posts, want) {
			t.Fatalf("全部 POST = %q，期望 %q", posts, want)
		}
	})
}

// TestBidiForwardStopsAfterFailure 一个 POST 在写出请求头之前失败后，排在它后面的消息不再发出，等待它的发送返回同一错误
func TestBidiForwardStopsAfterFailure(t *testing.T) {
	failure := errors.New("connection refused")
	// 失败与下一批出队由两个协程并发进行，重复多次覆盖两种先后
	for range 5000 {
		synctest.Test(t, func(t *testing.T) {
			posts := 0
			release := make(chan struct{})
			session := forwardSession(t.Context(), func(*http.Request) (*http.Response, error) {
				posts++
				<-release
				return nil, failure
			})
			defer session.cancel()
			if err := session.enqueueMessage(t.Context(), []byte("a"), false, false); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			sent := make(chan error, 1)
			go func() { sent <- session.enqueueMessage(t.Context(), []byte("b"), false, true) }()
			synctest.Wait()
			close(release)
			if err := <-sent; !errors.Is(err, failure) || posts != 1 {
				t.Fatalf("发出 %d 个 POST，后一条消息的结果 = %v", posts, err)
			}
		})
	}
}
