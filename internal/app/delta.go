package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	// updateManifestAsset 是随发行版本上传的更新清单文件名，列出各目标的高压缩整包与跨版本差分补丁
	updateManifestAsset = "update-manifest.json"
	// binaryDeltaMagic 标识采用 zstd 压缩三流（ctrl/diff/extra）的二进制差分补丁格式
	binaryDeltaMagic = "AISBSD01"
)

// updateManifest 描述单个发行版本可下载的高压缩整包与跨版本差分补丁
type updateManifest struct {
	Tag     string                        `json:"tag"`
	Targets map[string]updateTargetAssets `json:"targets"`
}

// updateTargetAssets 列出同一平台架构目标的高压缩整包与来自历史版本的差分补丁
type updateTargetAssets struct {
	Full   *updateFullAsset   `json:"full,omitempty"`
	Deltas []updateDeltaAsset `json:"deltas,omitempty"`
}

// updateFullAsset 描述单个目标的高压缩整包（.zst）及其解压后可执行文件的 SHA-256 与字节大小
type updateFullAsset struct {
	Asset  string `json:"asset"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// updateDeltaAsset 描述从历史版本 From 重建目标文件的差分补丁
// FromSHA256 为本地基线文件摘要，SHA256 与 Size 为补丁文件本身的摘要与字节数
type updateDeltaAsset struct {
	From       string `json:"from"`
	FromSHA256 string `json:"from_sha256"`
	Asset      string `json:"asset"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
}

// applyBinaryDelta 将 AISBSD01 差分补丁应用到 oldData，逐字节重建目标二进制
// 格式：40 字节头（"AISBSD01" + 小端 uint64 的 newSize/ctrlLen/diffLen/extraLen）后接三段 zstd 流
// ctrl 每条 24 字节（小端 int64：addLen/copyLen/seek）；add 阶段越界基准字节视为 0 且按字节模 256 累加
// 结束时要求 newPos、diffPos、extraPos 全部恰好耗尽
func applyBinaryDelta(oldData, patch []byte) ([]byte, error) {
	if len(patch) < 40 || string(patch[:8]) != binaryDeltaMagic {
		return nil, errors.New("差分补丁头部无效")
	}
	newSize := binary.LittleEndian.Uint64(patch[8:16])
	ctrlLen := binary.LittleEndian.Uint64(patch[16:24])
	diffLen := binary.LittleEndian.Uint64(patch[24:32])
	extraLen := binary.LittleEndian.Uint64(patch[32:40])
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()

	off := uint64(40)
	ctrl, err := decoder.DecodeAll(patch[off:off+ctrlLen], nil)
	if err != nil {
		return nil, fmt.Errorf("解压差分控制流: %w", err)
	}
	off += ctrlLen
	diff, err := decoder.DecodeAll(patch[off:off+diffLen], nil)
	if err != nil {
		return nil, fmt.Errorf("解压差分差值流: %w", err)
	}
	off += diffLen
	extra, err := decoder.DecodeAll(patch[off:off+extraLen], nil)
	if err != nil {
		return nil, fmt.Errorf("解压差分增量流: %w", err)
	}
	if len(ctrl)%24 != 0 {
		return nil, errors.New("差分控制流长度无效")
	}

	out := make([]byte, int(newSize))
	oldPos, newPos, diffPos, extraPos := 0, 0, 0, 0
	for cursor := 0; cursor < len(ctrl); cursor += 24 {
		addLen := int(int64(binary.LittleEndian.Uint64(ctrl[cursor : cursor+8])))
		copyLen := int(int64(binary.LittleEndian.Uint64(ctrl[cursor+8 : cursor+16])))
		seek := int(int64(binary.LittleEndian.Uint64(ctrl[cursor+16 : cursor+24])))
		if addLen < 0 || copyLen < 0 || newPos+addLen > len(out) || diffPos+addLen > len(diff) {
			return nil, errors.New("差分补丁控制记录越界")
		}
		for i := 0; i < addLen; i++ {
			var base byte
			if idx := oldPos + i; idx >= 0 && idx < len(oldData) {
				base = oldData[idx]
			}
			out[newPos+i] = base + diff[diffPos+i]
		}
		oldPos += addLen
		newPos += addLen
		diffPos += addLen

		if newPos+copyLen > len(out) || extraPos+copyLen > len(extra) {
			return nil, errors.New("差分补丁增量记录越界")
		}
		copy(out[newPos:newPos+copyLen], extra[extraPos:extraPos+copyLen])
		newPos += copyLen
		extraPos += copyLen
		oldPos += seek
	}
	if newPos != len(out) || diffPos != len(diff) || extraPos != len(extra) {
		return nil, errors.New("差分补丁未完整覆盖目标文件")
	}
	return out, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func decodeZstdBytes(compressed []byte) ([]byte, error) {
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	return decoder.DecodeAll(compressed, nil)
}

// fetchUpdateManifest 读取 release 的更新清单，缺失、解析失败或无目标条目时返回 nil 以改用传统发行包
func (u *selfUpdater) fetchUpdateManifest(ctx context.Context, release *githubRelease) *updateManifest {
	logWarn := func(msg string, attrs ...any) {
		if ctx.Err() == nil && u.requests != nil {
			u.requests.log("service", "WARN", msg, attrs...)
		}
	}
	logFail := func(attrs ...any) {
		logWarn("读取更新清单失败，改用传统发行包", attrs...)
	}
	transport, err := u.newTransport()
	if err != nil {
		logFail("error", err)
		return nil
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	assetURL := fmt.Sprintf("%s/releases/download/%s/%s", u.repoURL(), url.PathEscape(release.TagName), url.PathEscape(updateManifestAsset))
	response, err := u.doRequest(ctx, client, http.MethodGet, assetURL, "application/json")
	if err != nil {
		logFail("error", err)
		return nil
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		logFail("status", response.StatusCode)
		return nil
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		logFail("error", err)
		return nil
	}
	var manifest updateManifest
	if err := json.Unmarshal(body, &manifest); err != nil {
		logFail("error", err)
		return nil
	}
	if len(manifest.Targets) == 0 {
		logWarn("更新清单缺少目标条目，改用传统发行包")
		return nil
	}
	return &manifest
}

// resolveUpdateStream 按更新清单获取目标可执行文件流与未压缩字节数
// 命中 targetKey 时先试 .bsz 差分补丁，未命中或校验失败改用同目标 .zst 整包；.zst 失败或 ctx 取消直接报错
// 清单缺失、未含 targetKey 或缺少 .zst 条目时下载 fallbackAsset（archiveBinary 非空时解包）
func (u *selfUpdater) resolveUpdateStream(
	ctx context.Context,
	release *githubRelease,
	targetKey string,
	basePath string,
	fallbackAsset string,
	archiveBinary string,
) (io.ReadCloser, int64, error) {
	if manifest := u.fetchUpdateManifest(ctx, release); manifest != nil {
		if target, ok := manifest.Targets[targetKey]; ok {
			if rebuilt, ok := u.tryDeltaUpdate(ctx, release, basePath, target); ok {
				return io.NopCloser(bytes.NewReader(rebuilt)), int64(len(rebuilt)), nil
			}
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			if target.Full != nil && target.Full.Asset != "" && target.Full.SHA256 != "" && strings.HasSuffix(target.Full.Asset, ".zst") {
				full, err := u.downloadCompressedFullUpdate(ctx, release, target.Full)
				if err != nil {
					return nil, 0, err
				}
				return io.NopCloser(bytes.NewReader(full)), int64(len(full)), nil
			}
		}
	}
	archive, err := u.download(ctx, release, fallbackAsset)
	if err != nil {
		return nil, 0, err
	}
	if archiveBinary == "" {
		return io.NopCloser(bytes.NewReader(archive)), int64(len(archive)), nil
	}
	return openArchiveExecutable(archive, fallbackAsset, archiveBinary)
}

// tryDeltaUpdate 按当前版本 u.version 匹配差分补丁并重建目标二进制
// 依次校验本地基线文件（经 EvalSymlinks 解析）、补丁文件与重建结果的 SHA-256，任一步失败返回 false 供上层回落整包
func (u *selfUpdater) tryDeltaUpdate(ctx context.Context, release *githubRelease, basePath string, target updateTargetAssets) ([]byte, bool) {
	if basePath == "" || len(target.Deltas) == 0 || target.Full == nil || target.Full.SHA256 == "" {
		return nil, false
	}
	var candidate *updateDeltaAsset
	for i := range target.Deltas {
		if target.Deltas[i].From == u.version {
			candidate = &target.Deltas[i]
			break
		}
	}
	if candidate == nil || candidate.Asset == "" || candidate.FromSHA256 == "" || candidate.SHA256 == "" {
		return nil, false
	}
	resolvedPath := basePath
	if evaluated, err := filepath.EvalSymlinks(basePath); err == nil {
		resolvedPath = evaluated
	}
	oldData, err := os.ReadFile(resolvedPath)
	if err != nil {
		return nil, false
	}
	if !strings.EqualFold(sha256Hex(oldData), candidate.FromSHA256) {
		return nil, false
	}
	patchBytes, err := u.download(ctx, release, candidate.Asset)
	if err != nil {
		if ctx.Err() == nil && u.requests != nil {
			u.requests.log("service", "WARN", "差分补丁不可用，改用完整发行包", "error", err)
		}
		return nil, false
	}
	if !strings.EqualFold(sha256Hex(patchBytes), candidate.SHA256) {
		if u.requests != nil {
			u.requests.log("service", "WARN", "差分补丁校验失败，改用完整发行包")
		}
		return nil, false
	}
	rebuilt, err := applyBinaryDelta(oldData, patchBytes)
	if err != nil {
		if u.requests != nil {
			u.requests.log("service", "WARN", "应用差分补丁失败，改用完整发行包", "error", err)
		}
		return nil, false
	}
	if !strings.EqualFold(sha256Hex(rebuilt), target.Full.SHA256) {
		if u.requests != nil {
			u.requests.log("service", "WARN", "差分重建结果校验失败，改用完整发行包")
		}
		return nil, false
	}
	return rebuilt, true
}

// downloadCompressedFullUpdate 下载并解压 .zst 整包，按 full.SHA256 校验解压后二进制完整性
func (u *selfUpdater) downloadCompressedFullUpdate(ctx context.Context, release *githubRelease, full *updateFullAsset) ([]byte, error) {
	compressed, err := u.download(ctx, release, full.Asset)
	if err != nil {
		return nil, err
	}
	plain, err := decodeZstdBytes(compressed)
	if err != nil {
		return nil, fmt.Errorf("解压高压缩整包: %w", err)
	}
	if !strings.EqualFold(sha256Hex(plain), full.SHA256) {
		return nil, fmt.Errorf("校验高压缩整包失败: 摘要不匹配")
	}
	return plain, nil
}
