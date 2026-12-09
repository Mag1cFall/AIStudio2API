package camoufoxnative

import (
	"os"
	"path/filepath"
	"testing"
)

// TestCleanStaleProfileStagingRecoversInterruptedSwap 断言 profile-state 替换中途崩溃留下 .old 备份与 .new 暂存时，下次恢复能复原原有状态并清理暂存目录
func TestCleanStaleProfileStagingRecoversInterruptedSwap(t *testing.T) {
	cacheDir := t.TempDir()
	oldDir := filepath.Join(cacheDir, profileStateDirectoryName+".old")
	newDir := filepath.Join(cacheDir, profileStateDirectoryName+".new")
	if err := os.MkdirAll(oldDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "permissions.sqlite"), []byte("good-backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newDir, "permissions.sqlite"), []byte("partial-new"), 0o600); err != nil {
		t.Fatal(err)
	}

	profileDir := t.TempDir()
	restoreAccountProfileState(cacheDir, profileDir)

	got, err := os.ReadFile(filepath.Join(profileDir, "permissions.sqlite"))
	if err != nil {
		t.Fatalf("未能从 .old 备份恢复 permissions.sqlite: %v", err)
	}
	if string(got) != "good-backup" {
		t.Fatalf("恢复内容 = %q，期望 %q", string(got), "good-backup")
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("恢复后不应残留 .old 目录: err=%v", err)
	}
	if _, err := os.Stat(newDir); !os.IsNotExist(err) {
		t.Fatalf("恢复后不应残留 .new 目录: err=%v", err)
	}
}

// TestSaveAccountProfileStateLeavesNoBackupAndKeepsStateOnEmptyProfile 断言 saveAccountProfileState 替换成功后不残留 .old 备份与 .new 暂存，空 profile 替换失败时退回原有状态
func TestSaveAccountProfileStateLeavesNoBackupAndKeepsStateOnEmptyProfile(t *testing.T) {
	cacheDir := t.TempDir()
	p1 := t.TempDir()
	if err := os.WriteFile(filepath.Join(p1, "permissions.sqlite"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	saveAccountProfileState(p1, cacheDir)

	p2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(p2, "permissions.sqlite"), []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	saveAccountProfileState(p2, cacheDir)

	target := filepath.Join(cacheDir, profileStateDirectoryName)
	got, err := os.ReadFile(filepath.Join(target, "permissions.sqlite"))
	if err != nil || string(got) != "v2" {
		t.Fatalf("替换后内容 = %q (err=%v)，期望 v2", string(got), err)
	}
	for _, suffix := range []string{".new", ".old"} {
		if _, err := os.Stat(target + suffix); !os.IsNotExist(err) {
			t.Fatalf("替换后不应残留 %s 目录: err=%v", suffix, err)
		}
	}

	// 空 profile 不应覆盖或删除已有状态
	saveAccountProfileState(t.TempDir(), cacheDir)
	got, err = os.ReadFile(filepath.Join(target, "permissions.sqlite"))
	if err != nil || string(got) != "v2" {
		t.Fatalf("空 profile 不应覆盖已有状态: got=%q err=%v", string(got), err)
	}
}
