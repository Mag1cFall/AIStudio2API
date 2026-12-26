package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestPublicErrorReason 验证公开错误为英文且不含账户邮箱，上游错误给出上游原始消息，5xx 带官方英文开头，请求记录保留完整原因
func TestPublicErrorReason(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		status   int
		contains string
		prefix   string
	}{
		{
			name: "上游错误",
			err: fmt.Errorf("发送 AI Studio GenerateContent: %w", &aistudio.RPCError{
				Method: "GenerateContent", StatusCode: http.StatusForbidden, Code: 7, Message: "The caller does not have permission",
			}),
			status: http.StatusForbidden, contains: "The caller does not have permission",
		},
		{
			name: "账户都不可调度",
			err: &aistudio.AccountsNotReadyError{
				Reasons: []string{"a@example.com 需要重新登录", "b@example.com 需要重新登录", "c@example.com 服务受限"},
				States:  []aistudio.AccountState{aistudio.AccountAuthRequired, aistudio.AccountAuthRequired, aistudio.AccountRestricted},
			},
			status: http.StatusServiceUnavailable, contains: "sign-in required: 2, service restricted: 1", prefix: "Service unavailable: ",
		},
		{
			name: "账户均在冷却",
			err: &aistudio.AllCoolingError{
				ModelID: "gemini-3.8-flash", Until: time.Now().Add(time.Hour),
				Reason: "每日限额: " + (&aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "You've reached your usage limit"}).Error(),
			},
			status: http.StatusTooManyRequests, contains: "gemini-3.8-flash",
		},
		{
			name:   "资源绑定账户",
			err:    fmt.Errorf("读取文件: %w", errors.New("资源 files/abc 已绑定账户 a@example.com")),
			status: http.StatusBadGateway, contains: "files/abc", prefix: "Internal server error: ",
		},
		{
			name: "代理连不上",
			err: fmt.Errorf("发送 AI Studio GenerateContent: %w: %w", aistudio.ErrProtectedTransport, &url.Error{
				Op: "Post", URL: "https://alkalimakersuite-pa.clients6.google.com/GenerateContent",
				Err: &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7890}, Err: errors.New("connection refused")},
			}),
			status: http.StatusBadGateway, contains: "dial tcp 127.0.0.1:7890: connection refused", prefix: "Internal server error: Network error: ",
		},
		{
			name:   "参数无效",
			err:    fmt.Errorf("%w: media_resolution 必须是 low、medium 或 high", aistudio.ErrInvalidArgument),
			status: http.StatusBadRequest, contains: "media_resolution",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			metadata := &accessLogMetadata{}
			writeOpenAIRequestError(&accessLogResponseWriter{ResponseWriter: recorder, metadata: metadata}, test.err)
			var body struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			message := body.Error.Message
			if recorder.Code != test.status || !strings.Contains(message, test.contains) || !strings.HasPrefix(message, test.prefix) {
				t.Fatalf("状态 %d 消息 %q", recorder.Code, message)
			}
			if strings.Contains(message, "@") || strings.Contains(message, "GenerateContent") || strings.ContainsFunc(message, func(r rune) bool { return unicode.Is(unicode.Han, r) }) {
				t.Fatalf("公开错误带邮箱、上游方法或中文: %q", message)
			}
			if metadata.err != test.err.Error() {
				t.Fatalf("请求记录 %q", metadata.err)
			}
		})
	}
}

func TestInlineMediaDriveRequiredErrorShapes(t *testing.T) {
	t.Run("oversized", func(t *testing.T) {
		err := &aistudio.InlineMediaDriveRequiredError{
			SizeBytes:   250 << 20,
			InlineLimit: 200 << 20,
		}

		t.Run("openai", func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeOpenAIRequestError(rec, err)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status=%d want 413", rec.Code)
			}
			var body struct {
				Error struct {
					Message string  `json:"message"`
					Type    string  `json:"type"`
					Param   *string `json:"param"`
					Code    string  `json:"code"`
				} `json:"error"`
			}
			if decErr := json.Unmarshal(rec.Body.Bytes(), &body); decErr != nil {
				t.Fatal(decErr)
			}
			if body.Error.Type != "invalid_request_error" || body.Error.Code != "file_too_large" || body.Error.Param != nil {
				t.Fatalf("unexpected openai error: %+v", body.Error)
			}
			if !strings.Contains(body.Error.Message, "250 MiB") || !strings.Contains(body.Error.Message, "200 MiB") || !strings.Contains(body.Error.Message, "Google Drive authorization") {
				t.Fatalf("message missing real reason: %q", body.Error.Message)
			}
		})

		t.Run("anthropic", func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeAnthropicRequestError(rec, err)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status=%d want 413", rec.Code)
			}
			var body struct {
				Type  string `json:"type"`
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if decErr := json.Unmarshal(rec.Body.Bytes(), &body); decErr != nil {
				t.Fatal(decErr)
			}
			if body.Type != "error" || body.Error.Type != "request_too_large" {
				t.Fatalf("unexpected anthropic error: %+v", body)
			}
			if !strings.Contains(body.Error.Message, "250 MiB") || !strings.Contains(body.Error.Message, "200 MiB") {
				t.Fatalf("message missing size/limit: %q", body.Error.Message)
			}
		})

		t.Run("gemini", func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeGeminiRequestError(rec, err)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status=%d want 400", rec.Code)
			}
			var body struct {
				Error struct {
					Code    int    `json:"code"`
					Status  string `json:"status"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if decErr := json.Unmarshal(rec.Body.Bytes(), &body); decErr != nil {
				t.Fatal(decErr)
			}
			if body.Error.Code != http.StatusBadRequest || body.Error.Status != "INVALID_ARGUMENT" {
				t.Fatalf("unexpected gemini error: %+v", body.Error)
			}
			if !strings.Contains(body.Error.Message, "Google Drive authorization") {
				t.Fatalf("message missing Drive auth reason: %q", body.Error.Message)
			}
		})

		t.Run("interactions", func(t *testing.T) {
			event := interactionErrorEvent(err, "1")
			errObj := event["error"].(map[string]any)
			if errObj["code"] != "INVALID_ARGUMENT" || !strings.Contains(errObj["message"].(string), "250 MiB") {
				t.Fatalf("unexpected interaction error event: %+v", event)
			}
		})
	})

	for _, tc := range []struct {
		name          string
		quotaExceeded bool
		wantReason    string
	}{
		{name: "drive_only_type_auth", quotaExceeded: false, wantReason: "Google Drive authorization"},
		{name: "drive_only_type_quota", quotaExceeded: true, wantReason: "Google Drive storage quota is full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &aistudio.InlineMediaDriveRequiredError{
				SizeBytes:     1 << 20,
				InlineLimit:   200 << 20,
				QuotaExceeded: tc.quotaExceeded,
				DriveOnlyMIME: "application/zip",
			}
			if strings.Contains(err.Error(), "exceeds inline limit") {
				t.Fatalf("contradictory oversized message for 1 MiB zip: %q", err.Error())
			}

			t.Run("openai", func(t *testing.T) {
				rec := httptest.NewRecorder()
				writeOpenAIRequestError(rec, err)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("status=%d want 400", rec.Code)
				}
				var body struct {
					Error struct {
						Message string `json:"message"`
						Type    string `json:"type"`
						Code    string `json:"code"`
					} `json:"error"`
				}
				if decErr := json.Unmarshal(rec.Body.Bytes(), &body); decErr != nil {
					t.Fatal(decErr)
				}
				if body.Error.Type != "invalid_request_error" || body.Error.Code != "invalid_request" {
					t.Fatalf("unexpected openai error: %+v", body.Error)
				}
				if !strings.Contains(body.Error.Message, "application/zip") || !strings.Contains(body.Error.Message, tc.wantReason) {
					t.Fatalf("unexpected message: %q", body.Error.Message)
				}
			})

			t.Run("anthropic", func(t *testing.T) {
				rec := httptest.NewRecorder()
				writeAnthropicRequestError(rec, err)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("status=%d want 400", rec.Code)
				}
				var body struct {
					Type  string `json:"type"`
					Error struct {
						Type    string `json:"type"`
						Message string `json:"message"`
					} `json:"error"`
				}
				if decErr := json.Unmarshal(rec.Body.Bytes(), &body); decErr != nil {
					t.Fatal(decErr)
				}
				if body.Type != "error" || body.Error.Type != "invalid_request_error" {
					t.Fatalf("unexpected anthropic error: %+v", body)
				}
			})

			t.Run("gemini", func(t *testing.T) {
				rec := httptest.NewRecorder()
				writeGeminiRequestError(rec, err)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("status=%d want 400", rec.Code)
				}
				var body struct {
					Error struct {
						Code    int    `json:"code"`
						Status  string `json:"status"`
						Message string `json:"message"`
					} `json:"error"`
				}
				if decErr := json.Unmarshal(rec.Body.Bytes(), &body); decErr != nil {
					t.Fatal(decErr)
				}
				if body.Error.Code != http.StatusBadRequest || body.Error.Status != "FAILED_PRECONDITION" {
					t.Fatalf("unexpected gemini error: %+v", body.Error)
				}
			})

			t.Run("interactions", func(t *testing.T) {
				event := interactionErrorEvent(err, "1")
				errObj := event["error"].(map[string]any)
				if errObj["code"] != "FAILED_PRECONDITION" || strings.Contains(errObj["message"].(string), "exceeds inline limit") || !strings.Contains(errObj["message"].(string), tc.wantReason) {
					t.Fatalf("unexpected interaction error event: %+v", event)
				}
			})
		})
	}
}
