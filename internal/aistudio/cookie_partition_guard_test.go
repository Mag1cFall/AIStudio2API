package aistudio

import (
	"strings"
	"testing"
	"time"
)

// TestPartitionedCookiesExcludedFromFirstPartyAuthAndHeaders 断言带 partitionKey 的 CHIPS/dFPI 分区 Cookie 不混入第一方 Cookie 头、CookieValue、签名计算与 DBSC 绑定有效期
func TestPartitionedCookiesExcludedFromFirstPartyAuthAndHeaders(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	exp1p := float64(now.Add(10 * time.Minute).Unix())
	exp3p := float64(now.Add(24 * time.Hour).Unix())
	state := StorageState{Cookies: []StateCookie{
		{Name: "SAPISID", Value: "real-1p", Domain: ".google.com", Path: "/", Expires: exp1p, Secure: true, SameSite: "Lax"},
		{Name: "SAPISID", Value: "part-3p", Domain: ".google.com", Path: "/", Expires: exp3p, Secure: true, SameSite: "None", PartitionKey: "https://example.org"},
		{Name: "__Secure-1PAPISID", Value: "part-1papisid", Domain: ".google.com", Path: "/", Expires: exp3p, Secure: true, SameSite: "None", PartitionKey: "https://example.org"},
		{Name: "__Secure-1PSIDTS", Value: "bound-1p", Domain: ".google.com", Path: "/", Expires: exp1p, Secure: true, SameSite: "None"},
		{Name: "__Secure-1PSIDTS", Value: "bound-part", Domain: ".google.com", Path: "/", Expires: exp3p, Secure: true, SameSite: "None", PartitionKey: "https://example.org"},
		{Name: "ONLY_PART", Value: "secret-3p", Domain: ".google.com", Path: "/", Expires: exp3p, Secure: true, SameSite: "None", PartitionKey: "https://aistudio.google.com"},
	}}

	header, err := state.CookieHeader("https://aistudio.google.com/prompts/new_chat", now)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(header, "part-3p") || strings.Contains(header, "part-1papisid") || strings.Contains(header, "bound-part") || strings.Contains(header, "ONLY_PART") {
		t.Fatalf("第一方 CookieHeader 不应包含分区 Cookie: %q", header)
	}
	if !strings.Contains(header, "SAPISID=real-1p") || !strings.Contains(header, "__Secure-1PSIDTS=bound-1p") {
		t.Fatalf("第一方 CookieHeader 缺少未分区 Cookie: %q", header)
	}

	if got, ok := state.CookieValue("ONLY_PART", "https://aistudio.google.com/", now); ok || got != "" {
		t.Fatalf("CookieValue 不应返回分区 Cookie: got=%q ok=%v", got, ok)
	}
	if got, ok := state.CookieValue("__Secure-1PAPISID", "https://aistudio.google.com/", now); ok || got != "" {
		t.Fatalf("CookieValue 不应返回分区 __Secure-1PAPISID: got=%q ok=%v", got, ok)
	}
	if got, ok := state.CookieValue("SAPISID", "https://aistudio.google.com/", now); !ok || got != "real-1p" {
		t.Fatalf("CookieValue(SAPISID) = %q (ok=%v)，期望 real-1p", got, ok)
	}

	// BoundCookieLifetime 应只看未分区 __Secure-1PSIDTS（剩余 10 分钟），不被 24 小时的分区副本覆盖
	life := state.BoundCookieLifetime(BoundSession{Credentials: []string{"__Secure-1PSIDTS"}}, now)
	if life != 10*time.Minute {
		t.Fatalf("BoundCookieLifetime = %v，期望 10m（忽略分区 Cookie）", life)
	}

	// HasBoundCookie 应忽略仅存在于第三方分区里的 __Secure-1PSIDRTS
	partRTS := StorageState{Cookies: []StateCookie{
		{Name: "__Secure-1PSIDRTS", Value: "part-rts", Domain: ".google.com", Path: "/", Expires: exp3p, Secure: true, SameSite: "None", PartitionKey: "https://example.org"},
	}}
	if partRTS.HasBoundCookie() {
		t.Fatalf("HasBoundCookie 不应将带 PartitionKey 的 __Secure-1PSIDRTS 判定为第一方设备绑定")
	}
}
