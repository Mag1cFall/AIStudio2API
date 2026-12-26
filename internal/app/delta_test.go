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
	"slices"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/bindelta"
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
	out.WriteString(bindelta.Magic)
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

func TestResolveUpdatePayloadDeltaAndFallback(t *testing.T) {
	oldBin := bytes.Repeat([]byte("OLD-BINARY-DATA-0123456789abcdef"), 128)
	newBin := append(bytes.Repeat([]byte("NEW-BINARY-DATA-0123456789abcdef"), 128), []byte("EXTRA-TAIL")...)
	patch := makeTestDeltaPatch(t, oldBin, newBin)

	fallbackZip := makeTestZipArchive(t, "aistudio2api-v0.4.0-windows-amd64/aistudio2api.exe", newBin)

	// 验证 bindelta.Apply 逐字节精确重建
	rebuilt, err := bindelta.Apply(oldBin, patch)
	if err != nil || !bytes.Equal(rebuilt, newBin) {
		t.Fatalf("bindelta.Apply failed: err=%v equal=%v", err, bytes.Equal(rebuilt, newBin))
	}

	dir := t.TempDir()
	baseExe := filepath.Join(dir, "aistudio2api.exe")
	if err := os.WriteFile(baseExe, oldBin, 0o755); err != nil {
		t.Fatal(err)
	}

	manifest := func(tag string) []byte {
		encoded, err := json.Marshal(updateManifest{Tag: tag, Targets: map[string]updateTargetAssets{"windows-amd64": {
			Full:   updateFullAsset{SHA256: sha256Hex(newBin)},
			Deltas: []updateDeltaAsset{{From: "v0.3.19", FromSHA256: sha256Hex(oldBin), Asset: "delta.bsz", SHA256: sha256Hex(patch), Size: int64(len(patch))}},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	const manifestPath, deltaPath, packagePath = "/updates/" + updateManifestAsset, "/updates/delta.bsz", "/releases/download/v0.4.0/fallback.zip"
	for name, test := range map[string]struct {
		files map[string][]byte
		want  []string
	}{
		"delta_hit":                        {map[string][]byte{manifestPath: manifest("v0.4.0"), deltaPath: patch}, []string{manifestPath, deltaPath}},
		"corrupt_delta_falls_back_to_zip":  {map[string][]byte{manifestPath: manifest("v0.4.0"), deltaPath: []byte("corrupted-patch"), packagePath: fallbackZip}, []string{manifestPath, deltaPath, packagePath}},
		"other_manifest_falls_back_to_zip": {map[string][]byte{manifestPath: manifest("v0.4.1"), deltaPath: patch, packagePath: fallbackZip}, []string{manifestPath, packagePath}},
		"missing_manifest_falls_back":      {map[string][]byte{packagePath: fallbackZip}, []string{manifestPath, packagePath}},
	} {
		t.Run(name, func(t *testing.T) {
			var fetched []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fetched = append(fetched, r.URL.Path)
				if body, ok := test.files[r.URL.Path]; ok {
					_, _ = w.Write(body)
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()

			u := newSelfUpdater("v0.3.19", baseExe, func() string { return "" }, nil, func() {})
			u.releaseURL, u.deltaURL = srv.URL, srv.URL+"/updates"
			got, err := u.resolveUpdatePayload(context.Background(), &githubRelease{TagName: "v0.4.0"}, "windows-amd64", baseExe, "fallback.zip", "aistudio2api.exe")
			if err != nil || !bytes.Equal(got, newBin) {
				t.Fatalf("err=%v 内容相同=%v", err, bytes.Equal(got, newBin))
			}
			if !slices.Equal(fetched, test.want) {
				t.Fatalf("请求 %v，应为 %v", fetched, test.want)
			}
		})
	}
}
