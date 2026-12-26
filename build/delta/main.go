// Command delta 为一个平台目标生成来自历史版本的 AISBSD01 差分补丁与更新清单片段
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/bindelta"
	"golang.org/x/sync/errgroup"
)

type updateManifest struct {
	Tag     string                        `json:"tag"`
	Targets map[string]updateTargetAssets `json:"targets"`
}

type updateTargetAssets struct {
	Full   updateFullAsset    `json:"full"`
	Deltas []updateDeltaAsset `json:"deltas,omitempty"`
}

type updateFullAsset struct {
	SHA256 string `json:"sha256"`
}

type updateDeltaAsset struct {
	From       string `json:"from"`
	FromSHA256 string `json:"from_sha256"`
	Asset      string `json:"asset"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
}

func main() {
	tag := flag.String("tag", "", "发行版本标签")
	target := flag.String("target", "", "平台目标，例如 windows-amd64")
	newPath := flag.String("new", "", "新版本可执行文件")
	dist := flag.String("dist", "", "输出补丁与更新清单片段的目录")
	flag.Parse()
	if err := run(*tag, *target, *newPath, *dist, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// run 并行生成各历史版本的补丁并还原核对，olds 每项为 <版本>=<可执行文件>
func run(tag, target, newPath, dist string, olds []string) error {
	newData, err := os.ReadFile(newPath)
	if err != nil {
		return err
	}
	image := newNewImage(newData)
	assets := updateTargetAssets{Full: updateFullAsset{SHA256: sha256Hex(newData)}, Deltas: make([]updateDeltaAsset, len(olds))}
	var group errgroup.Group
	for i, spec := range olds {
		group.Go(func() error {
			from, oldPath, _ := strings.Cut(spec, "=")
			oldData, err := os.ReadFile(oldPath)
			if err != nil {
				return err
			}
			patch, err := createBinaryDelta(oldData, image)
			if err != nil {
				return err
			}
			name := fmt.Sprintf("aistudio2api-%s-to-%s-%s.bsz", from, tag, target)
			rebuilt, err := bindelta.Apply(oldData, patch)
			if err != nil {
				return fmt.Errorf("还原 %s: %w", name, err)
			}
			if !bytes.Equal(rebuilt, newData) {
				return fmt.Errorf("%s 还原后与新程序不同", name)
			}
			assets.Deltas[i] = updateDeltaAsset{From: from, FromSHA256: sha256Hex(oldData), Asset: name, SHA256: sha256Hex(patch), Size: int64(len(patch))}
			fmt.Printf("%s: %d -> %d B (%.1f%%)\n", name, len(newData), len(patch), float64(len(patch))*100/float64(len(newData)))
			return os.WriteFile(filepath.Join(dist, name), patch, 0o644)
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(updateManifest{Tag: tag, Targets: map[string]updateTargetAssets{target: assets}}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dist, "update-"+target+".json"), append(encoded, '\n'), 0o644)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// createBinaryDelta 生成 AISBSD01 补丁：40 字节头后接 ctrl、diff、extra 三段 zstd 流
func createBinaryDelta(oldData []byte, image *newImage) ([]byte, error) {
	newData := image.data
	records := matchRecords(oldData, image)
	var ctrl, diff, extra []byte
	for i, r := range records {
		next := r.oldPos + r.addLen
		if i+1 < len(records) {
			next = records[i+1].oldPos
		}
		ctrl = binary.LittleEndian.AppendUint64(ctrl, uint64(r.addLen))
		ctrl = binary.LittleEndian.AppendUint64(ctrl, uint64(r.extraLen))
		ctrl = binary.LittleEndian.AppendUint64(ctrl, uint64(next-r.oldPos-r.addLen))
		for j := range r.addLen {
			diff = append(diff, newData[r.newPos+j]-oldData[r.oldPos+j])
		}
		extra = append(extra, newData[r.newPos+r.addLen:r.newPos+r.addLen+r.extraLen]...)
	}
	streams := [3][]byte{ctrl, diff, extra}
	var group errgroup.Group
	for i := range streams {
		group.Go(func() (err error) {
			streams[i], err = compressZstd(streams[i])
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	out := []byte(bindelta.Magic)
	out = binary.LittleEndian.AppendUint64(out, uint64(len(newData)))
	for _, stream := range streams {
		out = binary.LittleEndian.AppendUint64(out, uint64(len(stream)))
	}
	return append(out, bytes.Join(streams[:], nil)...), nil
}

// compressZstd 以系统 zstd 的全部核心压缩
func compressZstd(data []byte) ([]byte, error) {
	cmd := exec.Command("zstd", "-19", "-T0", "-q", "-c")
	cmd.Stdin = bytes.NewReader(data)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("zstd: %w (%s)", err, bytes.TrimSpace(errBuf.Bytes()))
	}
	return out.Bytes(), nil
}
