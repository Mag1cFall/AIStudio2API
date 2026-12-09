package aistudio

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func testValidSigningCookies(prefix string) []StateCookie {
	return []StateCookie{
		{Name: "SAPISID", Value: prefix + "-sapisid", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "Lax"},
		{Name: "__Secure-1PAPISID", Value: prefix + "-1papisid", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "Lax"},
		{Name: "__Secure-3PAPISID", Value: prefix + "-3papisid", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None"},
		{Name: "SIDCC", Value: prefix + "-sidcc", Domain: ".google.com", Path: "/", Expires: -1, SameSite: "Lax"},
	}
}

// TestReplaceCookiesPreservesValidSigningCookies 验证磁盘已有有效签名 Cookie 时，缺少签名 Cookie 的浏览器快照不会覆写磁盘认证；包含有效签名 Cookie 时正常写盘
func TestReplaceCookiesPreservesValidSigningCookies(t *testing.T) {
	storagePath := filepath.Join(t.TempDir(), "storage-state.json")
	initial := testValidSigningCookies("orig")
	if err := WriteStorageState(storagePath, StorageState{Cookies: initial}); err != nil {
		t.Fatal(err)
	}
	pool := NewAccountPool([]*Account{{
		ID: "u@example.com", Config: AccountConfig{Label: "u@example.com", Enabled: true},
		State: AccountReady, StoragePath: storagePath, StorageState: StorageState{Cookies: initial},
	}}, 1)
	lease, err := pool.AcquireAccount(context.Background(), "u@example.com")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	// 模拟 Firefox 清理后仅剩匿名 NID（非空但缺少 SAPISID），不得覆写磁盘有效状态
	purged := []StateCookie{{Name: "NID", Value: "anon", Domain: ".google.com", Path: "/", Expires: -1, HTTPOnly: true, Secure: true, SameSite: "None"}}
	if err := lease.ReplaceCookies(purged); err != nil {
		t.Fatalf("ReplaceCookies(purged): %v", err)
	}
	afterPurged, err := LoadStorageState(storagePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewSigner().Authorization(afterPurged); err != nil {
		t.Fatalf("磁盘有效签名 Cookie 被缺少 SAPISID 的列表覆写: %v, cookies=%+v", err, afterPurged.Cookies)
	}
	if len(afterPurged.Cookies) != len(initial) {
		t.Fatalf("磁盘 Cookie 数量变为 %d，期望保留原有 %d 条", len(afterPurged.Cookies), len(initial))
	}

	// 包含完整有效签名 Cookie 的更新正常写盘
	rotated := testValidSigningCookies("next")
	if err := lease.ReplaceCookies(rotated); err != nil {
		t.Fatalf("ReplaceCookies(rotated): %v", err)
	}
	afterRotated, err := LoadStorageState(storagePath)
	if err != nil {
		t.Fatal(err)
	}
	if afterRotated.Cookies[0].Value != "next-sapisid" {
		t.Fatalf("有效签名 Cookie 未写回磁盘: got=%q want=next-sapisid", afterRotated.Cookies[0].Value)
	}
}

// TestReplaceCookiesSkipsStaleAuthGeneration 验证并发认证续签或重登递增 authGeneration 后，旧租约滞后写回的浏览器 Cookie 快照不会覆盖磁盘上的新认证
func TestReplaceCookiesSkipsStaleAuthGeneration(t *testing.T) {
	storagePath := filepath.Join(t.TempDir(), "storage-state.json")
	initial := testValidSigningCookies("orig")
	if err := WriteStorageState(storagePath, StorageState{Cookies: initial}); err != nil {
		t.Fatal(err)
	}
	pool := NewAccountPool([]*Account{{
		ID: "u@example.com", Config: AccountConfig{Label: "u@example.com", Enabled: true},
		State: AccountReady, StoragePath: storagePath, StorageState: StorageState{Cookies: initial},
	}}, 2)
	lease1, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: "u@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer lease1.Release()
	lease2, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: "u@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer lease2.Release()

	// lease2 完成认证刷新并写入 fresh Cookie，递增 authGeneration
	fresh := testValidSigningCookies("fresh")
	if err := lease2.RefreshStorageState(lease2.AuthGeneration(), func(state *StorageState) error {
		state.Cookies = fresh
		return nil
	}, func() error { return nil }); err != nil {
		t.Fatalf("RefreshStorageState: %v", err)
	}

	// lease1 仍持有旧代次（0）的浏览器快照，调用 ReplaceCookies 不得把磁盘覆盖回旧值
	if err := lease1.ReplaceCookies(testValidSigningCookies("stale")); err != nil {
		t.Fatalf("stale ReplaceCookies: %v", err)
	}
	disk, err := LoadStorageState(storagePath)
	if err != nil {
		t.Fatal(err)
	}
	if disk.Cookies[0].Value != "fresh-sapisid" {
		t.Fatalf("旧代次 ReplaceCookies 覆盖了刷新后的新认证: got=%q want=fresh-sapisid", disk.Cookies[0].Value)
	}
}

// TestMergeSetCookieHeadersSkipsStaleAuthGeneration 验证并发认证刷新递增 authGeneration 后，旧租约滞后到达的响应 Set-Cookie 不会覆盖刷新后的新认证
func TestMergeSetCookieHeadersSkipsStaleAuthGeneration(t *testing.T) {
	storagePath := filepath.Join(t.TempDir(), "storage-state.json")
	initial := testValidSigningCookies("orig")
	if err := WriteStorageState(storagePath, StorageState{Cookies: initial}); err != nil {
		t.Fatal(err)
	}
	pool := NewAccountPool([]*Account{{
		ID: "u@example.com", Config: AccountConfig{Label: "u@example.com", Enabled: true},
		State: AccountReady, StoragePath: storagePath, StorageState: StorageState{Cookies: initial},
	}}, 2)
	lease1, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: "u@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer lease1.Release()
	lease2, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: "u@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	defer lease2.Release()

	fresh := testValidSigningCookies("fresh")
	if err := lease2.RefreshStorageState(lease2.AuthGeneration(), func(state *StorageState) error {
		state.Cookies = fresh
		return nil
	}, func() error { return nil }); err != nil {
		t.Fatalf("RefreshStorageState: %v", err)
	}

	now := time.Now()
	if err := lease1.MergeSetCookieHeaders(
		[]string{"SAPISID=stale-sapisid; Domain=.google.com; Path=/; Max-Age=31536000; Secure"},
		"https://alkalimakersuite-pa.clients6.google.com/$rpc/GenerateContent",
		now,
	); err != nil {
		t.Fatalf("stale MergeSetCookieHeaders: %v", err)
	}
	disk, err := LoadStorageState(storagePath)
	if err != nil {
		t.Fatal(err)
	}
	if disk.Cookies[0].Value != "fresh-sapisid" {
		t.Fatalf("旧代次 MergeSetCookieHeaders 覆盖了刷新后的新认证: got=%q want=fresh-sapisid", disk.Cookies[0].Value)
	}
	if snap := lease2.StorageState(); snap.Cookies[0].Value != "fresh-sapisid" {
		t.Fatalf("旧代次 MergeSetCookieHeaders 污染了内存缓存: got=%q want=fresh-sapisid", snap.Cookies[0].Value)
	}
}
