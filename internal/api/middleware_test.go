package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func TestAuthMiddlewarePriorityAndMatching(t *testing.T) {
	requiredKey := "secret-123"
	handler := authMiddleware(func() (string, map[string][]string) { return requiredKey, nil }, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	tests := []struct {
		name       string
		url        string
		headers    map[string]string
		wantStatus int
	}{
		{
			name:       "query key matches",
			url:        "/v1beta/models/gemini?key=secret-123",
			headers:    nil,
			wantStatus: http.StatusOK,
		},
		{
			name:       "x-goog-api-key matches while query has bogus token (SillyTavern + New API)",
			url:        "/v1beta/models/gemini?key=sk-user-bogus-token&alt=sse",
			headers:    map[string]string{"X-Goog-API-Key": "secret-123"},
			wantStatus: http.StatusOK,
		},
		{
			name:       "bearer token matches while query has bogus token",
			url:        "/v1beta/models/gemini?key=sk-user-bogus-token",
			headers:    map[string]string{"Authorization": "Bearer secret-123"},
			wantStatus: http.StatusOK,
		},
		{
			name:       "x-api-key matches",
			url:        "/v1/messages",
			headers:    map[string]string{"X-API-Key": "secret-123"},
			wantStatus: http.StatusOK,
		},
		{
			name:       "all mismatched",
			url:        "/v1beta/models/gemini?key=wrong-key",
			headers:    map[string]string{"X-Goog-API-Key": "wrong-header"},
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tt.url, nil)
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
		})
	}
}

// TestDynamicAPIKeyHotReload 验证 PROXY_API_KEY 与 API_KEY_ACCOUNTS 热替换后对下一次请求立即生效，切换无密钥跨源拦截，且在途请求沿用准入时的账户范围快照
func TestDynamicAPIKeyHotReload(t *testing.T) {
	currentKey := ""
	keySource := func() string { return currentKey }
	currentAccounts := map[string][]string{"key-b": {"acct-b"}, "key-c": {"acct-c"}}
	keyState := func() (string, map[string][]string) { return currentKey, currentAccounts }
	pool := aistudio.NewAccountPool([]*aistudio.Account{
		{ID: "acct-b", State: aistudio.AccountReady, Config: aistudio.AccountConfig{Enabled: true}},
		{ID: "acct-c", State: aistudio.AccountReady, Config: aistudio.AccountConfig{Enabled: true}},
	}, 1)
	pool.SetAPIKeyAccounts(currentAccounts)
	var allowed []string
	var onAdmitted func()
	handler := browserOriginMiddleware(keySource, authMiddleware(keyState, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onAdmitted != nil {
			onAdmitted()
		}
		allowed = pool.ScopedSelection(r.Context(), aistudio.AccountSelection{}).AllowedAccountIDs
		w.WriteHeader(http.StatusOK)
	})))

	send := func(headers map[string]string) int {
		allowed = nil
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	// 1. 初始无密钥：免密放行，跨源浏览器请求被拒 401
	if code := send(nil); code != http.StatusOK || len(allowed) != 0 {
		t.Fatalf("empty key no-auth: code=%d allowed=%v", code, allowed)
	}
	if code := send(map[string]string{"Origin": "https://evil.example"}); code != http.StatusUnauthorized {
		t.Fatalf("empty key cross-origin: code=%d want 401", code)
	}

	// 2. 热切为多密钥：无密钥 401，匹配 key-b 放行且上下文按 key-b 限定账户，跨源 Origin 放行
	currentKey = "key-a, key-b"
	if code := send(nil); code != http.StatusUnauthorized {
		t.Fatalf("configured key without auth: code=%d want 401", code)
	}
	if code := send(map[string]string{"Authorization": "Bearer key-b", "Origin": "https://app.example"}); code != http.StatusOK || len(allowed) != 1 || allowed[0] != "acct-b" {
		t.Fatalf("configured key-b: code=%d allowed=%v", code, allowed)
	}

	// 3. 在途请求期间轮换掉 key-b 及其账户绑定：已准入请求仍沿用 acct-b 快照，不放宽到全号池
	onAdmitted = func() {
		currentKey = "key-c"
		currentAccounts = map[string][]string{"key-c": {"acct-c"}}
		pool.SetAPIKeyAccounts(currentAccounts)
	}
	if code := send(map[string]string{"Authorization": "Bearer key-b"}); code != http.StatusOK || len(allowed) != 1 || allowed[0] != "acct-b" {
		t.Fatalf("in-flight key-b after rotation: code=%d allowed=%v want [acct-b]", code, allowed)
	}
	onAdmitted = nil

	// 4. 轮换后新请求：旧 key-b 立即失效 401，新 key-c 立即放行并绑定 acct-c
	if code := send(map[string]string{"Authorization": "Bearer key-b"}); code != http.StatusUnauthorized {
		t.Fatalf("rotated old key-b: code=%d want 401", code)
	}
	if code := send(map[string]string{"Authorization": "Bearer key-c"}); code != http.StatusOK || len(allowed) != 1 || allowed[0] != "acct-c" {
		t.Fatalf("rotated new key-c: code=%d allowed=%v", code, allowed)
	}

	// 5. 热切回空密钥：免密恢复，跨源保护恢复
	currentKey = ""
	currentAccounts = nil
	pool.SetAPIKeyAccounts(nil)
	if code := send(nil); code != http.StatusOK || len(allowed) != 0 {
		t.Fatalf("cleared key: code=%d allowed=%v", code, allowed)
	}
	if code := send(map[string]string{"Origin": "https://evil.example"}); code != http.StatusUnauthorized {
		t.Fatalf("cleared key cross-origin: code=%d want 401", code)
	}
}

// TestSameOriginRequests 验证管理接口只放行同源页面与非浏览器请求，反向代理改写 Host 时以浏览器写明的来源为准
func TestSameOriginRequests(t *testing.T) {
	handler := sameOriginMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	for _, item := range []struct {
		name, host, origin, site string
		want                     int
	}{
		{"直接访问", "127.0.0.1:2048", "http://127.0.0.1:2048", "same-origin", http.StatusNoContent},
		{"没有来源头", "127.0.0.1:2048", "", "", http.StatusNoContent},
		{"代理改写 Host", "127.0.0.1:2048", "https://example.com", "same-origin", http.StatusNoContent},
		{"代理保留 Host", "example.com", "https://example.com", "", http.StatusNoContent},
		{"其他站点", "example.com", "https://attacker.example", "cross-site", http.StatusForbidden},
		{"同一主域名的其他站点", "a.example.com", "https://b.example.com", "same-site", http.StatusForbidden},
		{"旧浏览器中的其他站点", "example.com", "https://attacker.example", "", http.StatusForbidden},
	} {
		request := httptest.NewRequest(http.MethodPost, "http://"+item.host+"/api/config", nil)
		if item.origin != "" {
			request.Header.Set("Origin", item.origin)
		}
		if item.site != "" {
			request.Header.Set("Sec-Fetch-Site", item.site)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != item.want {
			t.Errorf("%s 返回 %d，应为 %d", item.name, recorder.Code, item.want)
		}
	}
}

// TestRequestOrigin 验证返回给客户端的绝对地址带上反向代理声明的协议与子目录
func TestRequestOrigin(t *testing.T) {
	for _, item := range [][3]string{
		{"", "", "http://example.com"},
		{"https", "", "https://example.com"},
		{"https", "/ais", "https://example.com/ais"},
		{"https", "/ais/", "https://example.com/ais"},
		{"https", "/", "https://example.com"},
		{"https", "/outer, /inner", "https://example.com/outer"},
	} {
		request := httptest.NewRequest(http.MethodGet, "http://example.com/v1beta/files", nil)
		if item[0] != "" {
			request.Header.Set("X-Forwarded-Proto", item[0])
		}
		if item[1] != "" {
			request.Header.Set("X-Forwarded-Prefix", item[1])
		}
		if got := requestOrigin(request); got != item[2] {
			t.Errorf("X-Forwarded-Proto %q、X-Forwarded-Prefix %q 得到 %s，应为 %s", item[0], item[1], got, item[2])
		}
	}
}
