package app

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// makeTestDeltaPatch 构造测试用最小 AISBSD01 补丁（整段差值叠加+末尾增量）
func makeTestDeltaPatch(t *testing.T, oldData, newData []byte) []byte {
	t.Helper()
	common := min(len(oldData), len(newData))
	diff := make([]byte, common)
	for i := range common {
		diff[i] = newData[i] - oldData[i]
	}
	extra := newData[common:]
	var ctrl [24]byte
	binary.LittleEndian.PutUint64(ctrl[0:8], uint64(common))
	binary.LittleEndian.PutUint64(ctrl[8:16], uint64(len(extra)))
	binary.LittleEndian.PutUint64(ctrl[16:24], 0)

	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	ctrlZ := enc.EncodeAll(ctrl[:], nil)
	diffZ := enc.EncodeAll(diff, nil)
	extraZ := enc.EncodeAll(extra, nil)

	var out bytes.Buffer
	out.WriteString(binaryDeltaMagic)
	var hdr [32]byte
	binary.LittleEndian.PutUint64(hdr[0:8], uint64(len(newData)))
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(len(ctrlZ)))
	binary.LittleEndian.PutUint64(hdr[16:24], uint64(len(diffZ)))
	binary.LittleEndian.PutUint64(hdr[24:32], uint64(len(extraZ)))
	out.Write(hdr[:])
	out.Write(ctrlZ)
	out.Write(diffZ)
	out.Write(extraZ)
	return out.Bytes()
}

func makeTestZipArchive(t *testing.T, entryName string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(entryName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (u *selfUpdater) resolveUpdatePayload(
	ctx context.Context,
	release *githubRelease,
	targetKey string,
	basePath string,
	fallbackAsset string,
	archiveBinary string,
) ([]byte, error) {
	stream, size, err := u.resolveUpdateStream(ctx, release, targetKey, basePath, fallbackAsset, archiveBinary)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	var buf bytes.Buffer
	if size > 0 {
		buf.Grow(int(size))
	}
	if _, err := io.Copy(&buf, stream); err != nil {
		return nil, fmt.Errorf("读取发行包: %w", err)
	}
	return buf.Bytes(), nil
}

func TestResolveUpdatePayloadDeltaFullAndFallback(t *testing.T) {
	oldBin := bytes.Repeat([]byte("OLD-BINARY-DATA-0123456789abcdef"), 128)
	newBin := append(bytes.Repeat([]byte("NEW-BINARY-DATA-0123456789abcdef"), 128), []byte("EXTRA-TAIL")...)
	patch := makeTestDeltaPatch(t, oldBin, newBin)

	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	fullZst := enc.EncodeAll(newBin, nil)
	enc.Close()
	fallbackZip := makeTestZipArchive(t, "aistudio2api-v0.4.0-windows-amd64/aistudio2api.exe", newBin)

	// 验证 applyBinaryDelta 逐字节精确重建
	rebuilt, err := applyBinaryDelta(oldBin, patch)
	if err != nil || !bytes.Equal(rebuilt, newBin) {
		t.Fatalf("applyBinaryDelta failed: err=%v equal=%v", err, bytes.Equal(rebuilt, newBin))
	}

	dir := t.TempDir()
	baseExe := filepath.Join(dir, "aistudio2api.exe")
	if err := os.WriteFile(baseExe, oldBin, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("delta_hit", func(t *testing.T) {
		manifest := updateManifest{
			Tag: "v0.4.0",
			Targets: map[string]updateTargetAssets{
				"windows-amd64": {
					Full: &updateFullAsset{Asset: "full.exe.zst", SHA256: sha256Hex(newBin), Size: int64(len(fullZst))},
					Deltas: []updateDeltaAsset{{
						From:       "v0.3.19",
						FromSHA256: sha256Hex(oldBin),
						Asset:      "delta.bsz",
						SHA256:     sha256Hex(patch),
						Size:       int64(len(patch)),
					}},
				},
			},
		}
		var fetched []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fetched = append(fetched, filepath.Base(r.URL.Path))
			switch filepath.Base(r.URL.Path) {
			case updateManifestAsset:
				_ = json.NewEncoder(w).Encode(manifest)
			case "delta.bsz":
				_, _ = w.Write(patch)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		u := newSelfUpdater("v0.3.19", baseExe, func() string { return "" }, nil, func() {})
		u.releaseURL = srv.URL
		got, err := u.resolveUpdatePayload(context.Background(), &githubRelease{TagName: "v0.4.0"}, "windows-amd64", baseExe, "fallback.zip", "aistudio2api.exe")
		if err != nil {
			t.Fatalf("delta resolve failed: %v", err)
		}
		if !bytes.Equal(got, newBin) {
			t.Fatalf("rebuilt bytes mismatch")
		}
		if len(fetched) != 2 || fetched[1] != "delta.bsz" {
			t.Fatalf("expected only manifest + delta.bsz, got %v", fetched)
		}
	})

	t.Run("corrupt_delta_falls_back_to_zst", func(t *testing.T) {
		manifest := updateManifest{
			Tag: "v0.4.0",
			Targets: map[string]updateTargetAssets{
				"windows-amd64": {
					Full: &updateFullAsset{Asset: "full.exe.zst", SHA256: sha256Hex(newBin), Size: int64(len(fullZst))},
					Deltas: []updateDeltaAsset{{
						From:       "v0.3.19",
						FromSHA256: sha256Hex(oldBin),
						Asset:      "delta.bsz",
						SHA256:     sha256Hex(patch),
						Size:       int64(len(patch)),
					}},
				},
			},
		}
		var fetched []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fetched = append(fetched, filepath.Base(r.URL.Path))
			switch filepath.Base(r.URL.Path) {
			case updateManifestAsset:
				_ = json.NewEncoder(w).Encode(manifest)
			case "delta.bsz":
				_, _ = w.Write([]byte("corrupted-patch"))
			case "full.exe.zst":
				_, _ = w.Write(fullZst)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		u := newSelfUpdater("v0.3.19", baseExe, func() string { return "" }, nil, func() {})
		u.releaseURL = srv.URL
		got, err := u.resolveUpdatePayload(context.Background(), &githubRelease{TagName: "v0.4.0"}, "windows-amd64", baseExe, "fallback.zip", "aistudio2api.exe")
		if err != nil {
			t.Fatalf("zst fallback failed: %v", err)
		}
		if !bytes.Equal(got, newBin) {
			t.Fatalf("zst fallback bytes mismatch")
		}
		if len(fetched) != 3 || fetched[2] != "full.exe.zst" {
			t.Fatalf("expected fallback to full.exe.zst, got %v", fetched)
		}
	})

	t.Run("corrupt_zst_returns_error", func(t *testing.T) {
		manifest := updateManifest{
			Tag: "v0.4.0",
			Targets: map[string]updateTargetAssets{
				"windows-amd64": {
					Full: &updateFullAsset{Asset: "full.exe.zst", SHA256: sha256Hex(newBin), Size: int64(len(fullZst))},
				},
			},
		}
		var fetched []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fetched = append(fetched, filepath.Base(r.URL.Path))
			switch filepath.Base(r.URL.Path) {
			case updateManifestAsset:
				_ = json.NewEncoder(w).Encode(manifest)
			case "full.exe.zst":
				_, _ = w.Write([]byte("corrupted-zst"))
			case "fallback.zip":
				_, _ = w.Write(fallbackZip)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		u := newSelfUpdater("v0.3.19", baseExe, func() string { return "" }, newRequestRegistry(), func() {})
		u.releaseURL = srv.URL
		if _, err := u.resolveUpdatePayload(context.Background(), &githubRelease{TagName: "v0.4.0"}, "windows-amd64", baseExe, "fallback.zip", "aistudio2api.exe"); err == nil {
			t.Fatal("损坏的 .zst 应直接返回错误，不应回落传统发行包")
		}
		for _, f := range fetched {
			if f == "fallback.zip" {
				t.Fatalf("损坏的 .zst 不应继续下载 fallback.zip: fetched=%v", fetched)
			}
		}
	})

	t.Run("missing_manifest_falls_back_to_zip", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if filepath.Base(r.URL.Path) == "fallback.zip" {
				_, _ = w.Write(fallbackZip)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		u := newSelfUpdater("v0.3.19", baseExe, func() string { return "" }, nil, func() {})
		u.releaseURL = srv.URL
		got, err := u.resolveUpdatePayload(context.Background(), &githubRelease{TagName: "v0.4.0"}, "windows-amd64", baseExe, "fallback.zip", "aistudio2api.exe")
		if err != nil {
			t.Fatalf("zip fallback failed: %v", err)
		}
		if !bytes.Equal(got, newBin) {
			t.Fatalf("zip fallback bytes mismatch")
		}
	})
}
