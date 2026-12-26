package camoufoxnative

import (
	"archive/tar"
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func writeStubCamoufox(t *testing.T, dir string, version string) string {
	t.Helper()
	name, err := camoufoxExecutablePath()
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("stub-camoufox"), 0o755); err != nil {
		t.Fatal(err)
	}
	iniDir := filepath.Dir(exe)
	if runtime.GOOS == "darwin" {
		iniDir = filepath.Join(filepath.Dir(iniDir), "Resources")
		if err := os.MkdirAll(iniDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if version != "" {
		ini := "[App]\nVendor=Camoufox\nName=Camoufox\nVersion=" + version + "\nBuildID=20261211095726\n"
		if err := os.WriteFile(filepath.Join(iniDir, "application.ini"), []byte(ini), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.GOOS == "darwin" {
		fontsDir := filepath.Join(iniDir, "fonts")
		_ = os.MkdirAll(fontsDir, 0o755)
		_ = os.WriteFile(filepath.Join(fontsDir, "TwemojiMozilla.ttf"), []byte("f"), 0o644)
		_ = os.WriteFile(filepath.Join(fontsDir, "a.ttf"), []byte("f"), 0o644)
	} else if runtime.GOOS == "linux" {
		fontsDir := filepath.Join(filepath.Dir(exe), "fonts")
		_ = os.MkdirAll(filepath.Join(fontsDir, "W"), 0o755)
		_ = os.WriteFile(filepath.Join(fontsDir, "groups.json"), []byte(`{"readBy":{"win":["W"]}}`), 0o644)
		_ = os.WriteFile(filepath.Join(fontsDir, "W", "a.ttf"), []byte("f"), 0o644)
	}
	return exe
}

func writeCustomTarZst(t *testing.T, path string, files map[string][]byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := zstd.NewWriter(f)
	if err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	tw := tar.NewWriter(enc)
	for name, body := range files {
		mode := int64(0o644)
		if IsCamoufoxExecutableName(filepath.Base(name)) {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeCustomZip(t *testing.T, path string, files map[string][]byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestCamoufoxDefaultParityWithBaseline 验证两项留空时解析路径、跳过旧版本与下载地址与 v0.4.1 一致
func TestCamoufoxDefaultParityWithBaseline(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	ConfigureSource("", "")
	t.Cleanup(func() { ConfigureSource("", "") })

	target, err := camoufoxTarget()
	if err != nil {
		t.Fatal(err)
	}
	wantURL := fmt.Sprintf("%s/v%s/camoufox-%s-%s.tar.zst", camoufoxDownloadBaseURL, camoufoxRelease, camoufoxRelease, target)
	if got := camoufoxBrowserDownloadURL(target); got != wantURL {
		t.Fatalf("download URL = %q, want %q", got, wantURL)
	}

	// 空目录时应判定未安装
	if Installed() {
		t.Fatal("empty runtime/camoufox should not be Installed")
	}
	// runtime/camoufox 放旧版本时默认路径跳过它
	writeStubCamoufox(t, filepath.Join(work, "runtime", "camoufox"), "158.0.1-clock.2")
	name, err := camoufoxExecutablePath()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := installedExecutable(context.Background(), name); ok {
		t.Fatal("default lookup should skip mismatched version in runtime/camoufox")
	}
	// runtime/camoufox 放内置版本时精确命中
	want := writeStubCamoufox(t, filepath.Join(work, "runtime", "camoufox"), camoufoxRelease)
	got, err := FindExecutable(context.Background(), "")
	if err != nil || got != want {
		t.Fatalf("FindExecutable = %q, %v; want %q", got, err, want)
	}
	if gotBuild, ok := ResolveBuildNotice(); !ok || gotBuild.Warning != "" || !gotBuild.Builtin || len(gotBuild.UnavailableFeatures) != 0 {
		t.Fatalf("builtin ResolveBuildNotice = %+v, ok=%v", gotBuild, ok)
	}
}

// TestCamoufoxCustomPathFileDirAndWarnings 验证 CAMOUFOX_PATH 支持文件与安装目录、允许不同主版本并给出提醒、拒绝缺失路径与非 Camoufox，且优先于 CAMOUFOX_VERSION
func TestCamoufoxCustomPathFileDirAndWarnings(t *testing.T) {
	root := t.TempDir()
	t.Cleanup(func() { ConfigureSource("", "") })

	dir158 := filepath.Join(root, "cf-158")
	exe158 := writeStubCamoufox(t, dir158, "158.0.1-clock.2")
	notCF := filepath.Join(root, "not-cf")
	_ = os.MkdirAll(notCF, 0o755)
	_ = os.WriteFile(filepath.Join(notCF, "readme.txt"), []byte("x"), 0o644)
	noIni := writeStubCamoufox(t, filepath.Join(root, "no-ini"), "")

	// 1. 不同主版本目录：允许使用并给出不一致提醒与不可用功能
	ConfigureSource(dir158, "v999.0-missing")
	got, err := FindExecutable(context.Background(), "")
	if err != nil || got != exe158 {
		t.Fatalf("CAMOUFOX_PATH dir(158) = %q, %v; want %q", got, err, exe158)
	}
	if build, ok := ResolveBuildNotice(); !ok || build.SameMajor || build.Builtin || !strings.Contains(build.Warning, "158.0.1-clock.2") || !strings.Contains(build.Warning, camoufoxRelease) || !strings.Contains(build.Warning, "不建议") {
		t.Fatalf("158 build notice = %+v, ok=%v", build, ok)
	}
	if err := checkSharedBrowserSupported(exe158); err == nil || !strings.Contains(err.Error(), camoufoxMinSharedBrowserLabel) {
		t.Fatalf("158 shared browser guard = %v", err)
	}

	// 2. 文件本体直接可用
	if resolved, build, err := ValidateExecutablePath(exe158); err != nil || resolved != exe158 || build.Version != "158.0.1-clock.2" {
		t.Fatalf("ValidateExecutablePath(file) = %q, %+v, %v", resolved, build, err)
	}

	// 3. 路径不存在、无可执行文件的目录、缺少 application.ini 均报错
	if _, _, err := ValidateExecutablePath(filepath.Join(root, "missing-dir")); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("missing path err = %v", err)
	}
	if _, _, err := ValidateExecutablePath(notCF); err == nil || !strings.Contains(err.Error(), "没有找到") {
		t.Fatalf("non-camoufox dir err = %v", err)
	}
	if _, _, err := ValidateExecutablePath(noIni); err == nil || !strings.Contains(err.Error(), "application.ini") {
		t.Fatalf("missing application.ini err = %v", err)
	}
}

// TestCamoufoxVersionsAndCustomDownload 验证版本列表返回全部浏览器版本（含不同主版本、排除字体包）、独立目录下载、校验文件与无校验文件回退、缺失标签报错及 .zip 兼容
func TestCamoufoxVersionsAndCustomDownload(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	t.Cleanup(func() { ConfigureSource("", "") })

	target, err := camoufoxTarget()
	if err != nil {
		t.Fatal(err)
	}
	exeName, err := camoufoxExecutablePath()
	if err != nil {
		t.Fatal(err)
	}
	ver159Old := "159.0-beta.44-stealth.1"
	ver158 := "158.0.1-clock.2"
	asset159 := fmt.Sprintf("camoufox-%s-%s.tar.zst", ver159Old, target)
	asset158 := fmt.Sprintf("camoufox-%s-%s.zip", ver158, target)

	stubReleaseFiles := func(version string) map[string][]byte {
		iniPath := "application.ini"
		files := map[string][]byte{
			exeName: []byte("bin-" + version),
		}
		if runtime.GOOS == "darwin" {
			iniPath = "Camoufox.app/Contents/Resources/application.ini"
			files["Camoufox.app/Contents/Resources/fonts/TwemojiMozilla.ttf"] = []byte("f")
			files["Camoufox.app/Contents/Resources/fonts/a.ttf"] = []byte("f")
		} else if runtime.GOOS == "linux" {
			files["fonts/groups.json"] = []byte(`{"readBy":{"win":["W"]}}`)
			files["fonts/W/a.ttf"] = []byte("f")
		}
		files[iniPath] = []byte("[App]\nVersion=" + version + "\n")
		return files
	}

	tmpAssets := t.TempDir()
	tar159Path := filepath.Join(tmpAssets, asset159)
	writeCustomTarZst(t, tar159Path, stubReleaseFiles(ver159Old))
	tar159Bytes, _ := os.ReadFile(tar159Path)
	sum159 := sha256.Sum256(tar159Bytes)
	sum159Hex := hex.EncodeToString(sum159[:])

	zip158Path := filepath.Join(tmpAssets, asset158)
	writeCustomZip(t, zip158Path, stubReleaseFiles(ver158))
	zip158Bytes, _ := os.ReadFile(zip158Path)

	var srv *httptest.Server
	serveBadChecksum := false
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases":
			_ = json.NewEncoder(w).Encode([]githubRelease{
				{
					TagName: "v" + camoufoxRelease,
					Assets:  []githubReleaseAsset{{Name: fmt.Sprintf("camoufox-%s-%s.tar.zst", camoufoxRelease, target), Size: 100}},
				},
				{
					TagName: "v" + ver159Old,
					Assets: []githubReleaseAsset{
						{Name: asset159, Size: int64(len(tar159Bytes)), BrowserDownloadURL: srv.URL + "/dl/" + asset159},
						{Name: "SHA256SUMS", BrowserDownloadURL: srv.URL + "/dl/SHA256SUMS"},
					},
				},
				{
					TagName: "fonts-win-v1",
					Assets:  []githubReleaseAsset{{Name: "camoufox-win-fonts-v1.tar.zst", Size: 50}},
				},
				{
					TagName: "v" + ver158,
					Assets:  []githubReleaseAsset{{Name: asset158, Size: int64(len(zip158Bytes)), BrowserDownloadURL: srv.URL + "/dl/" + asset158}},
				},
			})
		case "/dl/" + asset159:
			_, _ = w.Write(tar159Bytes)
		case "/dl/SHA256SUMS":
			if serveBadChecksum {
				_, _ = fmt.Fprintf(w, "%s  %s\n", strings.Repeat("0", 64), asset159)
				return
			}
			_, _ = fmt.Fprintf(w, "%s  %s\n", sum159Hex, asset159)
		case "/dl/" + asset158:
			_, _ = w.Write(zip158Bytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldAPI := camoufoxReleasesAPIURL
	camoufoxReleasesAPIURL = srv.URL + "/releases"
	t.Cleanup(func() { camoufoxReleasesAPIURL = oldAPI })

	catalog, err := ListAvailableVersions(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Versions) != 3 {
		t.Fatalf("expected 3 browser versions (excluding fonts-win-v1), got %+v", catalog.Versions)
	}
	if !catalog.Versions[0].Builtin || !catalog.Versions[0].SameMajor || catalog.Versions[2].SameMajor {
		t.Fatalf("unexpected same_major/builtin flags: %+v", catalog.Versions)
	}

	// 校验摘要不匹配时拒绝安装且不残留 .part 或目标目录
	serveBadChecksum = true
	ConfigureSource("", ver159Old)
	if _, err := FindExecutable(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "校验 Camoufox 压缩包") {
		t.Fatalf("bad checksum should fail, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(work, "runtime", camoufoxVersionsDirName, asset159+".part")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("bad checksum left .part file: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(work, "runtime", camoufoxVersionsDirName, ver159Old)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("bad checksum created target dir: %v", statErr)
	}
	serveBadChecksum = false

	// 下载带校验文件的 159 旧版
	ConfigureSource("", ver159Old)
	got159, err := FindExecutable(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got159, filepath.Join("runtime", camoufoxVersionsDirName, ver159Old)) {
		t.Fatalf("159 old installed at %q, expected camoufox-versions dir", got159)
	}

	// 下载无校验文件的 158 .zip 版本（不拒绝，写入独立目录）
	ConfigureSource("", ver158)
	got158, err := FindExecutable(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got158, filepath.Join("runtime", camoufoxVersionsDirName, ver158)) {
		t.Fatalf("158 installed at %q, expected camoufox-versions dir", got158)
	}

	// 不存在的标签应列出可用标签
	ConfigureSource("", "159.0-beta.99-nonexistent")
	_, err = FindExecutable(context.Background(), "")
	if err == nil || !strings.Contains(err.Error(), "v"+ver159Old) || !strings.Contains(err.Error(), "v"+ver158) {
		t.Fatalf("missing tag err = %v", err)
	}
}

// TestDetectLocalInstallations 验证自动识别扫描托管目录、环境变量、Python/Playwright 缓存与去重
func TestDetectLocalInstallations(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)

	builtinExe := writeStubCamoufox(t, filepath.Join(work, "runtime", "camoufox"), camoufoxRelease)
	managedOldExe := writeStubCamoufox(t, filepath.Join(work, "runtime", camoufoxVersionsDirName, "159.0-beta.44-stealth.1"), "159.0-beta.44-stealth.1")
	envDir := filepath.Join(root, "custom-env")
	envExe := writeStubCamoufox(t, envDir, "158.0.1-clock.2")
	pwDir := filepath.Join(root, "pw")
	pwExe := writeStubCamoufox(t, filepath.Join(pwDir, "camoufox-159"), "159.0-beta.43")
	invalidDir := filepath.Join(root, "invalid")
	_ = os.MkdirAll(invalidDir, 0o755)

	t.Setenv("CAMOUFOX_INSTALL_DIR", envDir)
	t.Setenv("PLAYWRIGHT_BROWSERS_PATH", pwDir)
	t.Setenv("LOCALAPPDATA", filepath.Join(root, "empty-local"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "empty-xdg"))
	t.Setenv("PATH", invalidDir)

	catalog := DetectLocalInstallations()
	found := map[string]LocalInstallation{}
	for _, item := range catalog.Installations {
		found[item.Path] = item
	}
	for _, want := range []string{builtinExe, managedOldExe, envExe, pwExe} {
		if _, ok := found[want]; !ok {
			t.Fatalf("missing detected installation %q in %+v", want, catalog.Installations)
		}
	}
	if !found[builtinExe].Builtin || found[envExe].SameMajor || found[envExe].Warning == "" {
		t.Fatalf("unexpected detection metadata: builtin=%+v env=%+v", found[builtinExe], found[envExe])
	}
}

// TestCamoucatPackagesAreLocated 验证各平台以 camoucat 命名的发行包选文件夹即可定位，并照常提示版本与内置版本不同
func TestCamoucatPackagesAreLocated(t *testing.T) {
	for _, layout := range []struct{ hostOS, executable, ini string }{
		{"windows", "camoucat.exe", "application.ini"},
		{"linux", "camoucat-bin", "application.ini"},
		{"darwin", "Camoucat.app/Contents/MacOS/camoucat", "Camoucat.app/Contents/Resources/application.ini"},
	} {
		t.Run(layout.hostOS, func(t *testing.T) {
			dir := t.TempDir()
			want := filepath.Join(dir, filepath.FromSlash(layout.executable))
			for path, body := range map[string]string{
				want: "stub-camoucat",
				filepath.Join(dir, filepath.FromSlash(layout.ini)): "[App]\nVendor=Camoucat\nName=Camoucat\nVersion=159.0-beta.52\nBuildID=20261221082641\n",
			} {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			got, build, err := validateExecutablePathForOS(dir, layout.hostOS)
			if err != nil || got != want {
				t.Fatalf("选文件夹得到 %q（%v），期望 %q", got, err, want)
			}
			if build.Version != "159.0-beta.52" || build.Builtin || build.Warning == "" {
				t.Fatalf("版本信息 = %+v，期望 159.0-beta.52 且带版本提醒", build)
			}
			if !IsCamoufoxExecutableName(filepath.Base(want)) {
				t.Fatalf("文件选择器不列出 %s", filepath.Base(want))
			}
		})
	}
}

// TestPrepareSwitchesSourceWhileDownloadInFlight 验证版本 A 下载未结束时切换来源到 B，新调用立即取得 B 且不受 A 结束影响
func TestPrepareSwitchesSourceWhileDownloadInFlight(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	t.Cleanup(func() { ConfigureSource("", "") })

	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-enteredA:
		default:
			close(enteredA)
		}
		<-releaseA
		http.Error(w, "slow-a-failed", http.StatusInternalServerError)
	}))
	defer srv.Close()

	oldAPI := camoufoxReleasesAPIURL
	camoufoxReleasesAPIURL = srv.URL + "/releases"
	t.Cleanup(func() { camoufoxReleasesAPIURL = oldAPI })

	exeB := writeStubCamoufox(t, filepath.Join(work, "local-b"), "159.0-beta.44-stealth.1")

	ConfigureSource("", "159.0-beta.44-stealth.1")
	doneA := make(chan error, 1)
	go func() {
		_, err := Prepare(context.Background(), "")
		doneA <- err
	}()
	select {
	case <-enteredA:
	case <-time.After(3 * time.Second):
		t.Fatal("download A did not start")
	}

	ConfigureSource(exeB, "")
	ctxB, cancelB := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelB()
	gotB, errB := Prepare(ctxB, "")
	close(releaseA)
	<-doneA

	if errB != nil || gotB != exeB {
		t.Fatalf("Prepare(B) while A downloading = %q, %v; want %q", gotB, errB, exeB)
	}
	ready, readyErr := ReadyPath()
	if readyErr != nil || ready != exeB {
		t.Fatalf("ReadyPath() after A finished = %q, %v; want %q", ready, readyErr, exeB)
	}
}

// TestMissingExecutableNotTreatedAsInstalled 验证版本目录仅剩 application.ini 而可执行文件被删除时，不再判为已安装
func TestMissingExecutableNotTreatedAsInstalled(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	t.Cleanup(func() { ConfigureSource("", "") })

	ver := "159.0-beta.44-stealth.1"
	dir := filepath.Join(work, "runtime", camoufoxVersionsDirName, ver)
	exe := writeStubCamoufox(t, dir, ver)
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	name, err := camoufoxExecutablePath()
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := installedExecutableForVersion(context.Background(), name, ver); ok {
		t.Fatalf("missing executable treated as installed: %q", got)
	}
	if installedVersionSet()[ver] {
		t.Fatalf("installedVersionSet reported %s despite missing executable", ver)
	}
	if _, err := inspectBuild(exe, runtime.GOOS); err == nil {
		t.Fatal("inspectBuild should fail when executable does not exist")
	}
}

// TestCamoufoxVersionSpacedEquals 验证默认路径与自定义路径共用同一份 application.ini 解析（支持等号两侧空格）
func TestCamoufoxVersionSpacedEquals(t *testing.T) {
	dir := t.TempDir()
	exe := writeStubCamoufox(t, dir, "")
	iniDir := filepath.Dir(exe)
	if runtime.GOOS == "darwin" {
		iniDir = filepath.Join(filepath.Dir(iniDir), "Resources")
	}
	ini := "[App]\nVendor = Camoufox\nVersion = " + camoufoxRelease + "\nBuildID = 20261211095726\n"
	if err := os.WriteFile(filepath.Join(iniDir, "application.ini"), []byte(ini), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := camoufoxVersion(exe)
	if err != nil || got != camoufoxRelease {
		t.Fatalf("camoufoxVersion = %q, %v; want %q", got, err, camoufoxRelease)
	}
}

// TestEmptySourceSkipsBuildProbe 验证两项留空时 ResolveBuildNotice 不读取库文件与 omni.ja
func TestEmptySourceSkipsBuildProbe(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)
	ConfigureSource("", "")
	t.Cleanup(func() { ConfigureSource("", "") })

	capabilityScanCache.mu.Lock()
	capabilityScanCache.items = nil
	capabilityScanCache.mu.Unlock()

	build, ok := ResolveBuildNotice()
	if !ok || !build.Builtin || build.Version != camoufoxRelease || build.Warning != "" {
		t.Fatalf("ResolveBuildNotice() = %+v, ok=%v", build, ok)
	}
	capabilityScanCache.mu.Lock()
	cachedCount := len(capabilityScanCache.items)
	capabilityScanCache.mu.Unlock()
	if cachedCount != 0 {
		t.Fatalf("expected 0 disk scans when empty source, got %d", cachedCount)
	}
}

type failingReader struct {
	sent bool
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, "layout.camoufox.skip_paint"), nil
	}
	return 0, r.err
}

// TestScanReaderDoesNotCacheReadError 验证流式扫描区分 io.EOF 与读取错误，错误时不返回成功
func TestScanReaderDoesNotCacheReadError(t *testing.T) {
	needles := [][]byte{[]byte("layout.camoufox.skip_paint"), []byte("raf_div_")}
	if _, ok := scanReaderNeedles(&failingReader{err: errors.New("disk io error")}, needles); ok {
		t.Fatal("scanReaderNeedles must return ok=false on read error")
	}
	found, ok := scanReaderNeedles(strings.NewReader("layout.camoufox.skip_paint"), needles)
	if !ok || !found[0] || found[1] {
		t.Fatalf("scanReaderNeedles EOF = %v, ok=%v; want [true false], true", found, ok)
	}
}
