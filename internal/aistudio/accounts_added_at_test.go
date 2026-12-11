package aistudio

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAccountAddedAtCreatePreserveAndFallback(t *testing.T) {
	root := t.TempDir()
	store := NewAccountStore(root)

	before := time.Now().UTC().Add(-time.Second)
	state := StorageState{Cookies: testValidSigningCookies("added")}
	cfg := DefaultAccountConfig("alice@example.com")
	cfg.Locale = "en-US"
	cfg.Timezone = "UTC"
	created, publishLease, err := store.Create(cfg, state)
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if err := publishLease.Release(); err != nil {
		t.Fatalf("publishLease.Release failed: %v", err)
	}
	after := time.Now().UTC().Add(time.Second)
	if created.AddedAt.Before(before) || created.AddedAt.After(after) {
		t.Fatalf("unexpected created AddedAt=%v, want in [%v, %v]", created.AddedAt, before, after)
	}

	pool := NewAccountPool([]*Account{created}, 1)
	lease, err := pool.AcquireAccount(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("AcquireExclusive failed: %v", err)
	}
	updatedCfg := DefaultAccountConfig(created.ID)
	updatedCfg.Locale = "en-US"
	updatedCfg.Timezone = "UTC"
	updatedCfg.Note = "kept"
	if err := lease.SaveConfig(updatedCfg); err != nil {
		t.Fatalf("SaveConfig failed: %v", err)
	}
	if err := lease.Release(); err != nil {
		t.Fatalf("lease.Release failed: %v", err)
	}
	reloaded, err := loadAccount(created.Directory, nil)
	if err != nil {
		t.Fatalf("loadAccount failed: %v", err)
	}
	if !reloaded.Config.AddedAt.Equal(created.AddedAt) || !reloaded.AddedAt.Equal(created.AddedAt) {
		t.Fatalf("SaveConfig lost AddedAt: got cfg=%v account=%v, want %v", reloaded.Config.AddedAt, reloaded.AddedAt, created.AddedAt)
	}

	// 旧账户 account.json 缺少 added_at 时，应以目录创建时间或配置文件修改时间兜底而非零值
	legacyDir := filepath.Join(root, "legacy@example.com")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	rawCfg, err := json.Marshal(map[string]any{
		"label":    "legacy@example.com",
		"enabled":  true,
		"proxy":    "",
		"locale":   "en-US",
		"timezone": "UTC",
	})
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, accountConfigName), rawCfg, 0o600); err != nil {
		t.Fatalf("WriteFile config failed: %v", err)
	}
	if err := WriteStorageState(filepath.Join(legacyDir, StorageStateName), state); err != nil {
		t.Fatalf("WriteStorageState failed: %v", err)
	}
	legacy, err := loadAccount(legacyDir, nil)
	if err != nil {
		t.Fatalf("loadAccount legacy failed: %v", err)
	}
	if legacy.AddedAt.IsZero() {
		t.Fatalf("expected non-zero fallback AddedAt for legacy account")
	}
}
