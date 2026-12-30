package chromeauth

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestBoundRefreshStatusError 验证 DBSC 刷新非 200 状态码的错误分类：
// 3xx 跳转 /sorry 为 ErrBoundCaptcha，429 与 5xx 包装 aistudio.ErrSignInUnavailable 并保留原始状态错误为首层原因，其余 3xx/4xx 为 ErrBoundSessionRejected
func TestBoundRefreshStatusError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		location    string
		wantTarget  error
		wantReject  bool
		wantContain string
	}{
		{name: "429", status: http.StatusTooManyRequests, wantTarget: aistudio.ErrSignInUnavailable, wantContain: "HTTP 429"},
		{name: "500", status: http.StatusInternalServerError, wantTarget: aistudio.ErrSignInUnavailable, wantContain: "HTTP 500"},
		{name: "503", status: http.StatusServiceUnavailable, wantTarget: aistudio.ErrSignInUnavailable, wantContain: "HTTP 503"},
		{name: "sorry", status: http.StatusFound, location: "https://www.google.com/sorry/index?continue=x", wantTarget: ErrBoundCaptcha, wantContain: "HTTP 302"},
		{name: "401", status: http.StatusUnauthorized, wantTarget: ErrBoundSessionRejected, wantReject: true, wantContain: "HTTP 401"},
		{name: "403", status: http.StatusForbidden, wantTarget: ErrBoundSessionRejected, wantReject: true, wantContain: "HTTP 403"},
		{name: "302-login", status: http.StatusFound, location: "https://accounts.google.com/ServiceLogin", wantTarget: ErrBoundSessionRejected, wantReject: true, wantContain: "HTTP 302"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := boundRefreshStatusError(tc.status, tc.location)
			if !errors.Is(err, tc.wantTarget) {
				t.Fatalf("boundRefreshStatusError(%d, %q) = %v, want %v", tc.status, tc.location, err, tc.wantTarget)
			}
			if got := errors.Is(err, ErrBoundSessionRejected); got != tc.wantReject {
				t.Fatalf("errors.Is(ErrBoundSessionRejected) = %v, want %v", got, tc.wantReject)
			}
			if !strings.Contains(err.Error(), tc.wantContain) {
				t.Fatalf("err.Error() = %q, want substring %q", err.Error(), tc.wantContain)
			}
			if tc.wantTarget == aistudio.ErrSignInUnavailable {
				unwrapped, ok := err.(interface{ Unwrap() []error })
				if !ok || len(unwrapped.Unwrap()) < 2 || !strings.Contains(unwrapped.Unwrap()[0].Error(), tc.wantContain) {
					t.Fatalf("首层原因应保留原始状态文本 %q，实际 err=%v", tc.wantContain, err)
				}
			}
		})
	}
}
