package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/bindelta"
)

const (
	// deltaReleaseURL 是存放更新清单与差分补丁的地址，只有最新正式版的一份
	deltaReleaseURL = "https://github.com/Mag1cFall/ProtocolLab-public/releases/download/aistudio2api-updates"
	// updateManifestAsset 是更新清单文件名，列出各目标的跨版本差分补丁
	updateManifestAsset = "update-manifest.json"
)

// updateManifest 描述版本 Tag 可下载的跨版本差分补丁
type updateManifest struct {
	Tag     string                        `json:"tag"`
	Targets map[string]updateTargetAssets `json:"targets"`
}

// updateTargetAssets 列出同一平台架构目标的新可执行文件摘要与来自历史版本的差分补丁
type updateTargetAssets struct {
	Full   updateFullAsset    `json:"full"`
	Deltas []updateDeltaAsset `json:"deltas"`
}

// updateFullAsset 是新版本可执行文件的 SHA-256
type updateFullAsset struct {
	SHA256 string `json:"sha256"`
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

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// fetchUpdateManifest 读取更新清单，缺失、解析失败或不属于 release 时返回 nil 以改用完整发行包
func (u *selfUpdater) fetchUpdateManifest(ctx context.Context, release *githubRelease) *updateManifest {
	logWarn := func(msg string, attrs ...any) {
		if ctx.Err() == nil && u.requests != nil {
			u.requests.log("service", "WARN", msg, attrs...)
		}
	}
	logFail := func(attrs ...any) {
		logWarn("读取更新清单失败，改用完整发行包", attrs...)
	}
	transport, err := u.newTransport()
	if err != nil {
		logFail("error", err)
		return nil
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}
	response, err := u.doRequest(ctx, client, http.MethodGet, u.deltaURL+"/"+updateManifestAsset, "application/json")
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
	if manifest.Tag != release.TagName {
		logWarn("更新清单不是这个版本的，改用完整发行包", "manifest", manifest.Tag, "version", release.TagName)
		return nil
	}
	return &manifest
}

// resolveUpdateStream 按更新清单获取目标可执行文件流与未压缩字节数
// 清单中有 targetKey 时先试 .bsz 差分补丁，没有可用的差分时下载完整发行包 fallbackAsset（archiveBinary 非空时解包）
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
			if rebuilt, ok := u.tryDeltaUpdate(ctx, basePath, target); ok {
				return io.NopCloser(bytes.NewReader(rebuilt)), int64(len(rebuilt)), nil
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
// 依次校验本地基线文件（经 EvalSymlinks 解析）、补丁文件与重建结果的 SHA-256，任一步失败返回 false 供上层改用完整发行包
func (u *selfUpdater) tryDeltaUpdate(ctx context.Context, basePath string, target updateTargetAssets) ([]byte, bool) {
	if basePath == "" || target.Full.SHA256 == "" {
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
	patchBytes, err := u.downloadAsset(ctx, u.deltaURL, candidate.Asset)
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
	rebuilt, err := bindelta.Apply(oldData, patchBytes)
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
