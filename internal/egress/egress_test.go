package egress

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestParseResponseShapes 验证 ipinfo.io 顶层字段与 ipquery.io 的 location 字段都能解析出 IP、国家与时区
func TestParseResponseShapes(t *testing.T) {
	tests := []struct {
		name string
		body string
		want Exit
	}{
		{
			name: "ipinfo",
			body: `{"ip":"203.0.113.10","country":"DE","timezone":"Europe/Berlin"}`,
			want: Exit{IP: "203.0.113.10", Country: "DE", Timezone: "Europe/Berlin", Locale: "de-DE"},
		},
		{
			name: "ipquery",
			body: `{"ip":"203.0.113.20","location":{"country_code":"CN","timezone":"Asia/Shanghai"}}`,
			want: Exit{IP: "203.0.113.20", Country: "CN", Timezone: "Asia/Shanghai", Locale: "zh-CN"},
		},
		{
			name: "ipv6",
			body: `{"ip":"2001:db8::1","country":"US","timezone":"America/Los_Angeles"}`,
			want: Exit{IP: "2001:db8::1", Country: "US", Timezone: "America/Los_Angeles", Locale: "en-US"},
		},
		{
			name: "ipapi",
			body: `{"ip":"203.0.113.30","country_code":"US","timezone":"America/Los_Angeles"}`,
			want: Exit{IP: "203.0.113.30", Country: "US", Timezone: "America/Los_Angeles", Locale: "en-US"},
		},
		{
			name: "ipwho",
			body: `{"ip":"203.0.113.40","country_code":"DE","timezone":{"id":"Europe/Berlin"}}`,
			want: Exit{IP: "203.0.113.40", Country: "DE", Timezone: "Europe/Berlin", Locale: "de-DE"},
		},
		{
			name: "ipsb",
			body: `{"ip":"203.0.113.50","country_code":"JP","timezone":"Asia/Tokyo"}`,
			want: Exit{IP: "203.0.113.50", Country: "JP", Timezone: "Asia/Tokyo", Locale: "ja-JP"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parse([]byte(test.body))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got != test.want {
				t.Fatalf("parse = %+v，期望 %+v", got, test.want)
			}
		})
	}
}

// TestLookupPrefersNonCDN 验证非 CDN 结果晚于 CDN 结果到达时仍优先采用非 CDN 结果
func TestLookupPrefersNonCDN(t *testing.T) {
	original := lookupTargets
	t.Cleanup(func() { lookupTargets = original })
	preferred := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		_, _ = io.WriteString(w, `{"ip":"203.0.113.10","country":"US","timezone":"America/Los_Angeles"}`)
	}))
	defer preferred.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ip":"198.51.100.20","country":"DE","timezone":"Europe/Berlin"}`)
	}))
	defer fallback.Close()
	lookupTargets = []lookupTarget{
		{url: preferred.URL},
		{url: fallback.URL, cdn: true},
	}
	exit, err := Lookup(context.Background(), "")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if exit.IP != "203.0.113.10" {
		t.Fatalf("Lookup IP = %q，期望采用非 CDN 结果 203.0.113.10", exit.IP)
	}
}

// TestLookupFallsBackToCDN 验证所有非 CDN 地址失败后使用 CDN 地址的结果
func TestLookupFallsBackToCDN(t *testing.T) {
	original := lookupTargets
	t.Cleanup(func() { lookupTargets = original })
	preferred := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer preferred.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ip":"198.51.100.20","country":"DE","timezone":"Europe/Berlin"}`)
	}))
	defer fallback.Close()
	lookupTargets = []lookupTarget{
		{url: preferred.URL},
		{url: fallback.URL, cdn: true},
	}
	exit, err := Lookup(context.Background(), "")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if exit.IP != "198.51.100.20" {
		t.Fatalf("Lookup IP = %q，期望回退到 CDN 结果 198.51.100.20", exit.IP)
	}
}

// TestParseRejectsInvalidResponses 验证缺国家、非法时区与非 JSON 响应都会被拒绝
func TestParseRejectsInvalidResponses(t *testing.T) {
	bodies := []string{
		`{"ip":"203.0.113.10","location":{"timezone":"Asia/Shanghai"}}`,
		`{"ip":"203.0.113.10","country":"US","timezone":"Local"}`,
		`not json`,
	}
	for _, body := range bodies {
		if _, err := parse([]byte(body)); err == nil {
			t.Fatalf("parse(%s) 应返回错误", body)
		}
	}
}
