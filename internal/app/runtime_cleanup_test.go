package app

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/gofrs/flock"
)

func TestCleanupLegacyRuntimeArtifacts(t *testing.T) {
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "runtime")
	authRoot := filepath.Join(root, "auth")

	// 旧版遗留目录（webview）应删除，活跃目录（camoufox）应保留
	for _, legacy := range []string{"webview"} {
		dir := filepath.Join(runtimeDir, legacy)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "blob.bin"), make([]byte, 1024), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keepDir := filepath.Join(runtimeDir, "camoufox")
	if err := os.MkdirAll(keepDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keepDir, "marker"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 跨版本复用的完整 Windows 字体目录 fonts-win-v1 与自定义版本目录 camoufox-versions 必须在启动清理中保留
	keepFontsDir := filepath.Join(runtimeDir, "camoufox-win-fonts", "fonts-win-v1")
	keepCustomVerDir := filepath.Join(runtimeDir, "camoufox-versions", "159.0-beta.44-stealth.1")
	if err := os.MkdirAll(keepCustomVerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keepCustomVerDir, "marker"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(keepFontsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keepFontsDir, "groups.json"), []byte(`{"readBy":{"win":["W"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keepFontsDir, "TwemojiMozilla.ttf"), make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}

	// .waa-interpreters 写入 6 个文件：前 4 个最新保留，第 5 个在 24 小时保护期内保留，第 6 个超过保护期应清理
	interpDir := filepath.Join(authRoot, config.WAAInterpreterCacheName)
	if err := os.MkdirAll(interpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ages := []time.Duration{
		1 * time.Hour,
		2 * time.Hour,
		3 * time.Hour,
		4 * time.Hour,
		6 * time.Hour,  // 超出保留份数但在 24h 保护期内 -> 保留
		48 * time.Hour, // 超出保留份数且超出 24h 保护期 -> 删除
	}
	for i, age := range ages {
		p := filepath.Join(interpDir, fmt.Sprintf("interp-%d.js", i))
		if err := os.WriteFile(p, make([]byte, 512), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	// .leases 放入现存账户锁、被占用的孤立锁与已删除账户的空闲孤立锁
	if err := os.MkdirAll(filepath.Join(authRoot, "alive@example.com"), 0o755); err != nil {
		t.Fatal(err)
	}
	leaseDir := filepath.Join(authRoot, ".leases")
	if err := os.MkdirAll(leaseDir, 0o755); err != nil {
		t.Fatal(err)
	}
	aliveLock := filepath.Join(leaseDir, "alive@example.com.lock")
	staleLock := filepath.Join(leaseDir, "deleted@example.com.lock")
	staleRuntimeLock := filepath.Join(leaseDir, "deleted@example.com.runtime.lock")
	busyLockPath := filepath.Join(leaseDir, "busy@example.com.lock")
	for _, p := range []string{aliveLock, staleLock, staleRuntimeLock, busyLockPath} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	held := flock.New(busyLockPath)
	ok, err := held.TryLock()
	if err != nil || !ok {
		t.Fatalf("TryLock busy failed: ok=%v err=%v", ok, err)
	}
	defer held.Unlock()

	result, err := cleanupLegacyRuntimeArtifacts(runtimeDir, []string{authRoot}, now)
	if err != nil {
		t.Fatalf("cleanupLegacyRuntimeArtifacts failed: %v", err)
	}
	if result.LegacyDirs != 1 || result.Interpreters != 1 || result.Leases != 2 {
		t.Fatalf("unexpected cleanup result: %+v, want LegacyDirs=1 Interpreters=1 Leases=2", result)
	}
	if result.FreedBytes < 1024+512 {
		t.Fatalf("unexpected FreedBytes=%d, want >= %d", result.FreedBytes, 1024+512)
	}
	for _, legacy := range []string{"webview"} {
		if _, err := os.Stat(filepath.Join(runtimeDir, legacy)); !os.IsNotExist(err) {
			t.Fatalf("expected legacy dir %s removed", legacy)
		}
	}
	if _, err := os.Stat(filepath.Join(keepFontsDir, "groups.json")); err != nil {
		t.Fatalf("expected active fonts-win-v1 preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(keepFontsDir, "TwemojiMozilla.ttf")); err != nil {
		t.Fatalf("expected active fonts-win-v1 TwemojiMozilla.ttf preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(keepDir, "marker")); err != nil {
		t.Fatalf("expected active runtime/camoufox preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(keepCustomVerDir, "marker")); err != nil {
		t.Fatalf("expected active runtime/camoufox-versions preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(interpDir, "interp-4.js")); err != nil {
		t.Fatalf("expected recent interpreter within 24h preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(interpDir, "interp-5.js")); !os.IsNotExist(err) {
		t.Fatalf("expected expired interpreter removed")
	}
	if _, err := os.Stat(aliveLock); err != nil {
		t.Fatalf("expected alive account lock preserved: %v", err)
	}
	if _, err := os.Stat(busyLockPath); err != nil {
		t.Fatalf("expected held lock preserved: %v", err)
	}
	if _, err := os.Stat(staleLock); !os.IsNotExist(err) {
		t.Fatalf("expected stale lock removed")
	}
	if _, err := os.Stat(staleRuntimeLock); !os.IsNotExist(err) {
		t.Fatalf("expected stale runtime lock removed")
	}
}
