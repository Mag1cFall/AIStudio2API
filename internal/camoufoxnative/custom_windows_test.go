//go:build windows

package camoufoxnative

import (
	"path/filepath"
	"testing"
)

// TestHostCleanupCoversCamoufoxVersionsWithoutSiblings 验证产品下载的 runtime/camoufox-versions/<ver> 纳入精确清理范围，且排除兄弟前缀目录与自定义不同主版本路径
func TestHostCleanupCoversCamoufoxVersionsWithoutSiblings(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	verDir := filepath.Join(root, "runtime", camoufoxVersionsDirName, "159.0-beta.44-stealth.1")
	siblingDir := filepath.Join(root, "runtime", camoufoxVersionsDirName+"2", "159.0-beta.44-stealth.1")
	customOtherDir := filepath.Join(root, "user-tools", "camoufox-158")
	verExe := writeStubCamoufox(t, verDir, "159.0-beta.44-stealth.1")
	sibExe := writeStubCamoufox(t, siblingDir, "159.0-beta.44-stealth.1")
	otherExe := writeStubCamoufox(t, customOtherDir, "158.0.1-clock.2")
	t.Setenv("CAMOUFOX_PATH", otherExe)

	targets := productCamoufoxTargets()
	if !targets.hasExecutable(verExe) {
		t.Fatalf("expected runtime/camoufox-versions exe in cleanup targets: %q", verExe)
	}
	if targets.hasExecutable(sibExe) {
		t.Fatalf("sibling dir should not be in cleanup targets: %q", sibExe)
	}
	if targets.hasExecutable(otherExe) {
		t.Fatalf("custom non-builtin CAMOUFOX_PATH should not be in cleanup targets: %q", otherExe)
	}
}

// TestHostCleanupIgnoresExternalCamoufoxPath 验证用户将 CAMOUFOX_PATH 指到自己安装的同版本 Camoufox 时，宿主机清理不纳入该目录
func TestHostCleanupIgnoresExternalCamoufoxPath(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	userDir := filepath.Join(root, "user-own-camoufox")
	userExe := writeStubCamoufox(t, userDir, camoufoxRelease)
	t.Setenv("CAMOUFOX_PATH", userExe)

	targets := productCamoufoxTargets()
	if targets.hasExecutable(userExe) {
		t.Fatalf("user external CAMOUFOX_PATH must not be targeted by host cleanup: %q", userExe)
	}
}
