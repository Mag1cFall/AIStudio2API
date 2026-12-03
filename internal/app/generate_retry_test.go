package app

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestRetryableGenerateAccountError 验证上游 503 结束请求，其余暂时失败可以换号
func TestRetryableGenerateAccountError(t *testing.T) {
	cases := map[int]bool{
		http.StatusBadRequest:          false,
		http.StatusUnauthorized:        true,
		http.StatusForbidden:           true,
		http.StatusNotFound:            true,
		http.StatusTooManyRequests:     true,
		http.StatusInternalServerError: true,
		http.StatusBadGateway:          true,
		http.StatusServiceUnavailable:  false,
		http.StatusGatewayTimeout:      true,
	}
	for status, want := range cases {
		err := fmt.Errorf("发送 AI Studio GenerateContent: %w", &aistudio.RPCError{Method: "GenerateContent", StatusCode: status})
		if got := retryableGenerateAccountError(t.Context(), err); got != want {
			t.Errorf("HTTP %d 可换号 %v，应为 %v", status, got, want)
		}
	}
}
