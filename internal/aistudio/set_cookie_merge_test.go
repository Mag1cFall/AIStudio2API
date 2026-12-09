package aistudio

import (
	"testing"
	"time"
)

// TestMergeSetCookieHeadersRFC6265 验证域前导点归一化、Max-Age 优先于 Expires 以及非法头不半写状态
func TestMergeSetCookieHeadersRFC6265(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	state := StorageState{
		Cookies: []StateCookie{
			{Name: "__Secure-1PSIDTS", Value: "old-ts", Domain: ".google.com", Path: "/", Expires: float64(now.Add(time.Hour).Unix()), HTTPOnly: true, Secure: true},
			{Name: "SIDCC", Value: "old-cc", Domain: ".google.com", Path: "/", Expires: float64(now.Add(time.Hour).Unix()), Secure: true},
		},
	}

	// Domain=google.com（无前导点）应更新原 .google.com 条目，而不是追加重复项导致 CookieValue 返回旧值
	headers := []string{
		"__Secure-1PSIDTS=new-ts; Domain=google.com; Path=/; Max-Age=3600; Expires=Thu, 01 Jan 1970 00:00:00 GMT; Secure; HttpOnly",
	}
	if err := state.MergeSetCookieHeaders(headers, "https://accounts.google.com/RotateCookies", now); err != nil {
		t.Fatalf("MergeSetCookieHeaders: %v", err)
	}
	tsCount := 0
	for _, c := range state.Cookies {
		if c.Name == "__Secure-1PSIDTS" {
			tsCount++
		}
	}
	if tsCount != 1 {
		t.Fatalf("__Secure-1PSIDTS 条目数 = %d，期望 1", tsCount)
	}
	got, ok := state.CookieValue("__Secure-1PSIDTS", "https://aistudio.google.com/", now)
	if !ok || got != "new-ts" {
		t.Fatalf("CookieValue(__Secure-1PSIDTS) = %q (%v)，期望 new-ts（Max-Age 应优先于过期 Expires 且不留重复旧值）", got, ok)
	}

	// 非法头不得让前面已解析的头半写入状态
	bad := []string{
		"SIDCC=mutated; Domain=.google.com; Path=/; Max-Age=3600; Secure",
		"not-a-valid-cookie",
	}
	if err := state.MergeSetCookieHeaders(bad, "https://accounts.google.com/RotateCookies", now); err == nil {
		t.Fatalf("非法 Set-Cookie 应返回错误")
	}
	cc, _ := state.CookieValue("SIDCC", "https://aistudio.google.com/", now)
	if cc != "old-cc" {
		t.Fatalf("合并失败后 SIDCC 被半改写为 %q", cc)
	}
}
