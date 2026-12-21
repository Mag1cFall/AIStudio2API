package camoufoxnative

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/flate"
	"github.com/klauspost/compress/zstd"
)

const camoufoxRelease = "159.0-beta.44-stealth.2"

// camoufoxDownloadBaseURL 是自建 Camoufox 发行包与字体分包的下载基地址
var camoufoxDownloadBaseURL = "https://github.com/Mag1cFall/camoufox/releases/download"

// camoufoxAssetChecksums 是各平台发行包 .tar.zst 的 SHA-256 校验值
var camoufoxAssetChecksums = map[string]string{
	"win.x86_64": "10340f1b199ff719248d5e288bde9fae95c14dc36039e7696d4d5465b3b7320b",
	"lin.x86_64": "5b24efae1f7cfbbc5140b2bed1d8a797d68bed83b0e336eb1f194a033784b63e",
	"lin.arm64":  "e3f6e445f672ad82615c6113d1ee3bd860fdb09635e93c0363cfcd81b3326899",
	"mac.x86_64": "63ec12ab00c8047ec03ccbf5a58fa13f797457908d1868950b6f47f47eb3c27d",
	"mac.arm64":  "d477acdd03f79498d21a9ddc92395191daf2ab080a547ed28735eb7ee6caf7ed",
}

// camoufoxWinFontsRelease 与 camoufoxWinFontsAsset 是 Linux 与 macOS 跨版本复用的 Windows 指纹字体分包
const (
	camoufoxWinFontsRelease = "fonts-win-v1"
	camoufoxWinFontsAsset   = "camoufox-win-fonts-v1.tar.zst"
)

// camoufoxWinFontsSHA256 是 Windows 指纹字体分包的 SHA-256 校验值
var camoufoxWinFontsSHA256 = "b567a72274a91c42ca3f4ea9385797a83a41b529cc56913d2f01a12edcd2a43f"

const downloadStallTimeout = 30 * time.Second

const downloadAttempts = 5

type downloadStatusError int

func (status downloadStatusError) Error() string {
	return fmt.Sprintf("下载 Camoufox: HTTP %d", int(status))
}

var errDownloadStalled = fmt.Errorf("连续 %d 秒没有收到数据", int(downloadStallTimeout/time.Second))

// Download 是正在进行的 Camoufox 下载的已收与总字节，总字节未知时为 0
type Download struct {
	Received int64 `json:"received"`
	Total    int64 `json:"total"`
}

// downloadState 是正在进行的下载：已收与总字节、本次开始时已有的字节与开始时刻；写入时累计已收字节并推迟停滞判定
type downloadState struct {
	received atomic.Int64
	total    int64
	resumed  int64
	started  time.Time
	stall    *time.Timer
}

func (state *downloadState) Write(data []byte) (int, error) {
	state.received.Add(int64(len(data)))
	state.stall.Reset(downloadStallTimeout)
	return len(data), nil
}

// remaining 按本次下载的平均速度估计剩余时间，无法估计时返回 0
func (state *downloadState) remaining() time.Duration {
	received := state.received.Load()
	elapsed := time.Since(state.started)
	if state.total <= 0 || received <= state.resumed || elapsed <= 0 {
		return 0
	}
	return time.Duration(float64(state.total-received) / float64(received-state.resumed) * float64(elapsed))
}

var activeDownload atomic.Pointer[downloadState]

// DownloadProgress 返回正在进行的 Camoufox 下载，没有下载时 ok 为 false
func DownloadProgress() (Download, bool) {
	state := activeDownload.Load()
	if state == nil {
		return Download{}, false
	}
	return Download{Received: state.received.Load(), Total: state.total}, true
}

// Preparation 是 Camoufox 的准备状态：是否就绪、是否正在下载或解压、正在进行的下载、最近一次准备失败的原因、版本与差异提醒
type Preparation struct {
	Ready               bool      `json:"ready"`
	Preparing           bool      `json:"preparing"`
	Download            *Download `json:"download,omitempty"`
	Error               string    `json:"error,omitempty"`
	BuiltinVersion      string    `json:"builtin_version,omitempty"`
	Version             string    `json:"version,omitempty"`
	Warning             string    `json:"warning,omitempty"`
	UnavailableFeatures []string  `json:"unavailable_features,omitempty"`
}

// PreparingError 表示 Camoufox 正在准备，Download 为正在进行的下载，连接与解压期间为 nil；Remaining 为估计的剩余下载时间，无法估计时为 0
type PreparingError struct {
	Download  *Download
	Remaining time.Duration
}

func (err *PreparingError) Error() string {
	if err.Download == nil || err.Download.Total <= 0 {
		return "正在准备 Camoufox"
	}
	return fmt.Sprintf("正在下载 Camoufox %d/%d MB", err.Download.Received/1e6, err.Download.Total/1e6)
}

// preparationRound 是一轮后台准备，gen 为该轮绑定的来源世代，done 关闭后 path 与 err 为结果
type preparationRound struct {
	gen  uint64
	done chan struct{}
	path string
	err  error
}

// preparation 是进程内共用的 Camoufox 准备：已就绪的路径、按来源世代保存的进行中轮次与最近一轮失败的原因
var preparation struct {
	mu      sync.Mutex
	path    string
	rounds  map[uint64]*preparationRound
	failure error
}

// PrepareInBackground 在 Camoufox 未就绪且没有进行中的准备时开始一轮后台准备
func PrepareInBackground(proxy string) {
	startPreparation(proxy)
}

// startPreparation 返回当前来源进行中的准备轮次，没有时开始一轮，已就绪时返回 nil
func startPreparation(proxy string) *preparationRound {
	configuredPath, configuredVersion, gen := currentSource()
	preparation.mu.Lock()
	defer preparation.mu.Unlock()
	if preparation.path != "" {
		return nil
	}
	if round := preparation.rounds[gen]; round != nil {
		return round
	}
	if preparation.rounds == nil {
		preparation.rounds = make(map[uint64]*preparationRound)
	}
	round := &preparationRound{gen: gen, done: make(chan struct{})}
	preparation.rounds[gen] = round
	preparation.failure = nil
	go func() {
		round.path, round.err = findExecutableForSource(context.Background(), proxy, runtime.GOOS, configuredPath, configuredVersion)
		if round.err != nil {
			slog.Error("Camoufox 准备失败", "error", round.err)
		}
		preparation.mu.Lock()
		if preparation.rounds[gen] == round {
			delete(preparation.rounds, gen)
		}
		if gen == currentSourceGen() {
			if round.err == nil {
				preparation.path = round.path
				preparation.failure = nil
			} else {
				preparation.failure = round.err
			}
		}
		preparation.mu.Unlock()
		close(round.done)
	}()
	return round
}

// Prepare 返回 Camoufox 路径，未就绪时开始或加入当前来源的后台准备并等到完成；ctx 结束只停止等待，不中止准备
func Prepare(ctx context.Context, proxy string) (string, error) {
	round := startPreparation(proxy)
	if round == nil {
		preparation.mu.Lock()
		path := preparation.path
		preparation.mu.Unlock()
		return path, nil
	}
	select {
	case <-round.done:
		return round.path, round.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// ReadyPath 返回已就绪的 Camoufox 路径，正在准备时返回 *PreparingError，最近一轮准备失败时返回失败原因
func ReadyPath() (string, error) {
	gen := currentSourceGen()
	preparation.mu.Lock()
	defer preparation.mu.Unlock()
	if preparation.path != "" {
		return preparation.path, nil
	}
	if preparation.rounds[gen] == nil && preparation.failure != nil {
		return "", preparation.failure
	}
	err := &PreparingError{}
	if state := activeDownload.Load(); state != nil {
		err.Download = &Download{Received: state.received.Load(), Total: state.total}
		err.Remaining = state.remaining()
	}
	return "", err
}

// PreparationState 返回 Camoufox 的准备状态
func PreparationState() Preparation {
	gen := currentSourceGen()
	preparation.mu.Lock()
	state := Preparation{
		Ready:          preparation.path != "",
		Preparing:      preparation.rounds[gen] != nil,
		BuiltinVersion: camoufoxRelease,
	}
	if preparation.failure != nil && !state.Ready {
		state.Error = preparation.failure.Error()
	}
	preparation.mu.Unlock()
	if !state.Ready && !state.Preparing {
		state.Ready = Installed()
	}
	if build, ok := ResolveBuildNotice(); ok {
		state.Version = build.Version
		state.Warning = build.Warning
		state.UnavailableFeatures = build.UnavailableFeatures
	}
	if download, ok := DownloadProgress(); ok {
		state.Download = &download
	}
	return state
}

// installSpec 描述一次 Camoufox 发行包的下载、校验、解压与发布参数
type installSpec struct {
	version         string
	executableName  string
	root            string
	assetName       string
	address         string
	checksum        string
	checksumURL     string
	requireChecksum bool
	proxy           string
	isZip           bool
	builtinExact    bool
}

// installCamoufox 下载并校验 camoufoxRelease，解压时将 omni.ja 重压为 DEFLATE，Linux/macOS 同时链接 Windows 字体分包
func installCamoufox(ctx context.Context, executableName string, proxy string) (string, error) {
	target, err := camoufoxTarget()
	if err != nil {
		return "", err
	}
	root, err := camoufoxInstallRoot()
	if err != nil {
		return "", err
	}
	return installCamoufoxSpec(ctx, installSpec{
		version:         camoufoxRelease,
		executableName:  executableName,
		root:            root,
		assetName:       fmt.Sprintf("camoufox-%s-%s.tar.zst", camoufoxRelease, target),
		address:         camoufoxBrowserDownloadURL(target),
		checksum:        camoufoxAssetChecksums[target],
		requireChecksum: true,
		proxy:           proxy,
		builtinExact:    true,
	})
}

// installCamoufoxSpec 执行统一的 Camoufox 下载、校验、解压、字体补齐、可执行文件校验与原子发布流程
func installCamoufoxSpec(ctx context.Context, spec installSpec) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	parentDir := filepath.Dir(spec.root)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return "", fmt.Errorf("创建 Camoufox 目录: %w", err)
	}
	archivePath := filepath.Join(parentDir, spec.assetName+".part")
	if err := downloadCamoufoxArchiveVersion(ctx, spec.address, archivePath, spec.proxy, spec.version); err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return "", manualDownloadHint(err, spec.address, spec.root, runtime.GOOS)
	}
	expected := spec.checksum
	if expected == "" && spec.checksumURL != "" {
		var err error
		expected, err = fetchReleaseChecksum(ctx, spec.checksumURL, spec.assetName, spec.proxy)
		if err != nil {
			if ctx.Err() == nil {
				os.Remove(archivePath)
			}
			return "", err
		}
	}
	switch {
	case expected != "":
		if err := verifyCamoufoxArchive(ctx, archivePath, expected); err != nil {
			if ctx.Err() == nil {
				os.Remove(archivePath)
			}
			return "", err
		}
	case spec.requireChecksum:
		target, _ := camoufoxTarget()
		if ctx.Err() == nil {
			os.Remove(archivePath)
		}
		return "", fmt.Errorf("校验 Camoufox 压缩包: 缺少 %s 校验值", target)
	default:
		slog.Warn("该 Camoufox Release 未提供校验文件，跳过 SHA-256 校验照常使用", "version", spec.version, "asset", spec.assetName)
	}
	staging, err := os.MkdirTemp(parentDir, ".camoufox-stage-*")
	if err != nil {
		return "", fmt.Errorf("创建 Camoufox 临时目录: %w", err)
	}
	defer os.RemoveAll(staging)
	if spec.isZip {
		err = extractCamoufoxZip(ctx, archivePath, staging)
	} else {
		err = extractCamoufoxArchiveWithOmniDeflate(ctx, archivePath, staging, true)
	}
	if err != nil {
		if ctx.Err() == nil {
			os.Remove(archivePath)
		}
		return "", err
	}
	stagedExecutable := filepath.Join(staging, spec.executableName)
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if spec.builtinExact {
			fontsRoot, fontErr := ensureWindowsFonts(ctx, parentDir, spec.proxy)
			if fontErr != nil {
				return "", fontErr
			}
			if fontErr := linkWindowsFonts(fontsRoot, staging, runtime.GOOS); fontErr != nil {
				return "", fontErr
			}
		} else if fontErr := ensureExecutableWindowsFonts(ctx, stagedExecutable, spec.proxy, runtime.GOOS); fontErr != nil {
			return "", fontErr
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(stagedExecutable, 0o755); err != nil {
			return "", fmt.Errorf("设置 Camoufox 执行权限: %w", err)
		}
	}
	var build CamoufoxBuildInfo
	if spec.builtinExact {
		if _, err := validateCamoufoxExecutable(stagedExecutable); err != nil {
			return "", fmt.Errorf("校验 Camoufox 临时目录: %w", err)
		}
	} else {
		build, err = inspectBuild(stagedExecutable, runtime.GOOS)
		if err != nil {
			return "", fmt.Errorf("校验 Camoufox 临时目录: %w", err)
		}
		if build.Version != spec.version {
			return "", fmt.Errorf("校验 Camoufox 临时目录: 实际版本 %s 与指定的 %s 不一致", build.Version, spec.version)
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.RemoveAll(spec.root); err != nil {
		return "", fmt.Errorf("清理旧 Camoufox 目录: %w", err)
	}
	if err := os.Rename(staging, spec.root); err != nil {
		return "", fmt.Errorf("发布 Camoufox 目录: %w", err)
	}
	os.Remove(archivePath)
	executable := filepath.Join(spec.root, spec.executableName)
	if !spec.builtinExact {
		build.Path = executable
		logBuildNotice(build)
		slog.Info("Camoufox 已就绪", "path", executable, "version", build.Version)
	} else {
		slog.Info("Camoufox 已就绪", "path", executable)
	}
	return executable, nil
}

// downloadCamoufoxArchive 经 proxy 将发行包下载并续传至 archivePath
// 遇连接中断、停滞或 5xx 时以 1s 起指数退避重试，最多 downloadAttempts 次
func downloadCamoufoxArchive(ctx context.Context, address string, archivePath string, proxy string) error {
	return downloadCamoufoxArchiveVersion(ctx, address, archivePath, proxy, camoufoxRelease)
}

func downloadCamoufoxArchiveVersion(ctx context.Context, address string, archivePath string, proxy string, version string) error {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	egress := "直连"
	if proxy != "" {
		proxyURL, err := url.Parse(proxy)
		if err != nil {
			return fmt.Errorf("解析 Camoufox 下载代理: %w", err)
		}
		transport.Proxy = http.ProxyURL(proxyURL)
		egress = proxyURL.Redacted()
	}
	slog.Info("正在下载 Camoufox", "asset", strings.TrimSuffix(filepath.Base(archivePath), ".part"), "version", version, "platform", runtime.GOOS+"/"+runtime.GOARCH, "egress", egress)
	client := &http.Client{Transport: transport}
	for attempt := 1; ; attempt++ {
		err := fetchCamoufoxArchive(ctx, client, address, archivePath)
		var status downloadStatusError
		if err == nil || ctx.Err() != nil || errors.As(err, &status) && status < 500 || attempt == downloadAttempts {
			return err
		}
		slog.Warn("Camoufox 下载中断，稍后续传", "attempt", attempt, "error", err)
		select {
		case <-time.After(time.Second << (attempt - 1)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// fetchCamoufoxArchive 以一次请求把发行包从 archivePath 已有内容的末尾续写到结束
func fetchCamoufoxArchive(ctx context.Context, client *http.Client, address string, archivePath string) error {
	var offset int64
	if info, err := os.Stat(archivePath); err == nil {
		offset = info.Size()
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := time.AfterFunc(downloadStallTimeout, func() { cancel(errDownloadStalled) })
	defer stall.Stop()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", "AIStudio2API")
	if offset > 0 {
		request.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("下载 Camoufox: %w", stallCause(ctx, err))
	}
	defer response.Body.Close()
	flags := os.O_CREATE | os.O_WRONLY
	switch response.StatusCode {
	case http.StatusOK:
		offset = 0
		flags |= os.O_TRUNC
	case http.StatusPartialContent:
		flags |= os.O_APPEND
	case http.StatusRequestedRangeNotSatisfiable:
		return nil
	default:
		return downloadStatusError(response.StatusCode)
	}
	state := &downloadState{resumed: offset, started: time.Now(), stall: stall}
	state.received.Store(offset)
	if response.ContentLength > 0 {
		state.total = offset + response.ContentLength
		slog.Info("Camoufox 下载已开始", "size_mib", state.total/(1024*1024), "resume_mib", offset/(1024*1024))
	}
	archive, err := os.OpenFile(archivePath, flags, 0o644)
	if err != nil {
		return fmt.Errorf("创建 Camoufox 下载文件: %w", err)
	}
	activeDownload.Store(state)
	defer activeDownload.Store(nil)
	_, copyErr := io.Copy(io.MultiWriter(archive, state), contextReader{ctx: ctx, reader: response.Body})
	if closeErr := archive.Close(); copyErr != nil || closeErr != nil {
		return fmt.Errorf("保存 Camoufox: %w", firstError(stallCause(ctx, copyErr), closeErr))
	}
	return nil
}

func stallCause(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), errDownloadStalled) {
		return errDownloadStalled
	}
	return err
}

func camoufoxInstallRoot() (string, error) {
	root, err := filepath.Abs(filepath.Join("runtime", "camoufox"))
	if err != nil {
		return "", fmt.Errorf("定位 Camoufox 目录: %w", err)
	}
	return root, nil
}

func camoufoxTarget() (string, error) {
	platform := map[string]string{"windows": "win", "linux": "lin", "darwin": "mac"}[runtime.GOOS]
	architecture := map[string]string{"amd64": "x86_64", "386": "i686", "arm64": "arm64"}[runtime.GOARCH]
	if platform == "" || architecture == "" || runtime.GOOS == "darwin" && runtime.GOARCH == "386" {
		return "", fmt.Errorf("Camoufox 没有 %s/%s 发行包", runtime.GOOS, runtime.GOARCH)
	}
	return platform + "." + architecture, nil
}

func verifyCamoufoxArchive(ctx context.Context, archivePath string, expected string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("校验 Camoufox 压缩包: %w", err)
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, contextReader{ctx: ctx, reader: file}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("校验 Camoufox 压缩包: %w", err)
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	want := strings.ToLower(strings.TrimSpace(expected))
	if actual != want {
		return fmt.Errorf("校验 Camoufox 压缩包: 期望 %s，实际 %s", want, actual)
	}
	return nil
}

// omniDeflateLevel 是本地重压 omni.ja 的 klauspost/compress/flate 压缩级别，兼顾落盘体积与解压/启动速度
const omniDeflateLevel = 6

func isCamoufoxOmniPath(name string) bool {
	cleaned := strings.TrimPrefix(strings.ReplaceAll(name, "\\", "/"), "./")
	switch cleaned {
	case "omni.ja", "browser/omni.ja",
		"Camoufox.app/Contents/Resources/omni.ja",
		"Camoufox.app/Contents/Resources/browser/omni.ja":
		return true
	default:
		return false
	}
}

// writeParallelDeflateZipFile 将临时文件 rawPath 中的 omni.ja 以有界并行流水线重压为 ZIP_DEFLATED 写入 target
func writeParallelDeflateZipFile(ctx context.Context, rawPath string, target string, mode os.FileMode) error {
	zr, err := zip.OpenReader(rawPath)
	if err != nil {
		return fmt.Errorf("打开 %s: %w", filepath.Base(target), err)
	}
	defer zr.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return fmt.Errorf("写入 %s: %w", filepath.Base(target), err)
	}
	writeErr := writeParallelDeflateZip(ctx, &zr.Reader, out, filepath.Base(target))
	closeErr := out.Close()
	if err := firstError(writeErr, closeErr); err != nil {
		_ = os.Remove(target)
		return err
	}
	return nil
}

type deflateZipEntry struct {
	header zip.FileHeader
	data   []byte
	err    error
}

type deflateZipJob struct {
	idx   int
	reply chan deflateZipEntry
}

// writeParallelDeflateZip 以有界并发窗口并行压缩 ZIP 条目并按原序流式写出，避免将整份 omni.ja 驻留内存
func writeParallelDeflateZip(ctx context.Context, reader *zip.Reader, dst io.Writer, label string) error {
	count := len(reader.File)
	workers := min(max(runtime.GOMAXPROCS(0), 1), 2, max(count, 1))
	window := max(workers*2, 1)

	pipeCtx, cancelPipe := context.WithCancel(ctx)
	defer cancelPipe()

	jobs := make(chan deflateZipJob, workers)
	inFlight := make(chan chan deflateZipEntry, window)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			compressor, compErr := flate.NewWriter(io.Discard, omniDeflateLevel)
			var plainBuf, compBuf bytes.Buffer
			for job := range jobs {
				job.reply <- compressOmniEntry(pipeCtx, reader.File[job.idx], compressor, compErr, &plainBuf, &compBuf, label)
			}
		})
	}

	var feederWG sync.WaitGroup
	feederWG.Go(func() {
		defer close(jobs)
		defer close(inFlight)
		for idx := range count {
			reply := make(chan deflateZipEntry, 1)
			select {
			case inFlight <- reply:
			case <-pipeCtx.Done():
				return
			}
			select {
			case jobs <- deflateZipJob{idx: idx, reply: reply}:
			case <-pipeCtx.Done():
				reply <- deflateZipEntry{err: pipeCtx.Err()}
				return
			}
		}
	})

	buffered := bufio.NewWriterSize(dst, 256*1024)
	writer := zip.NewWriter(buffered)
	var writeErr error
	for reply := range inFlight {
		entry := <-reply
		if writeErr != nil {
			continue
		}
		if entry.err != nil {
			writeErr = entry.err
			cancelPipe()
			continue
		}
		if err := ctx.Err(); err != nil {
			writeErr = err
			cancelPipe()
			continue
		}
		header := entry.header
		entryWriter, err := writer.CreateRaw(&header)
		if err != nil {
			writeErr = fmt.Errorf("写入 %s/%s: %w", label, header.Name, err)
			cancelPipe()
			continue
		}
		if len(entry.data) > 0 {
			if _, err := entryWriter.Write(entry.data); err != nil {
				writeErr = fmt.Errorf("写入 %s/%s: %w", label, header.Name, err)
				cancelPipe()
				continue
			}
		}
	}
	feederWG.Wait()
	wg.Wait()
	if writeErr != nil {
		_ = writer.Close()
		return writeErr
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("写入 %s: %w", label, err)
	}
	if err := buffered.Flush(); err != nil {
		return fmt.Errorf("写入 %s: %w", label, err)
	}
	return nil
}

// compressOmniEntry 压缩单个 omni.ja 条目，复用调用方缓冲区
func compressOmniEntry(ctx context.Context, entry *zip.File, compressor *flate.Writer, compErr error, plainBuf *bytes.Buffer, compBuf *bytes.Buffer, label string) deflateZipEntry {
	if err := ctx.Err(); err != nil {
		return deflateZipEntry{err: err}
	}
	if compErr != nil {
		return deflateZipEntry{err: fmt.Errorf("初始化压缩器 %s: %w", label, compErr)}
	}
	header := entry.FileHeader
	// 清除 data descriptor 位（bit 3），改由本地头直接写入已知 CRC 与尺寸
	header.Flags &^= 0x8
	if entry.FileInfo().IsDir() || entry.UncompressedSize64 == 0 {
		header.Method = zip.Store
		header.CRC32 = 0
		header.CompressedSize64 = 0
		header.UncompressedSize64 = 0
		return deflateZipEntry{header: header}
	}
	src, err := entry.Open()
	if err != nil {
		return deflateZipEntry{err: fmt.Errorf("读取 %s/%s: %w", label, entry.Name, err)}
	}
	plainBuf.Reset()
	if entry.UncompressedSize64 > 0 && entry.UncompressedSize64 < 64<<20 {
		plainBuf.Grow(int(entry.UncompressedSize64))
	}
	_, readErr := io.Copy(plainBuf, contextReader{ctx: ctx, reader: src})
	closeErr := src.Close()
	if err := firstError(readErr, closeErr); err != nil {
		if ctx.Err() != nil {
			return deflateZipEntry{err: ctx.Err()}
		}
		return deflateZipEntry{err: fmt.Errorf("读取 %s/%s: %w", label, entry.Name, err)}
	}
	plain := plainBuf.Bytes()
	compBuf.Reset()
	compBuf.Grow(len(plain)/2 + 64)
	compressor.Reset(compBuf)
	if _, err := compressor.Write(plain); err != nil {
		return deflateZipEntry{err: fmt.Errorf("重压 %s/%s: %w", label, entry.Name, err)}
	}
	if err := compressor.Close(); err != nil {
		return deflateZipEntry{err: fmt.Errorf("重压 %s/%s: %w", label, entry.Name, err)}
	}
	compressed := compBuf.Bytes()
	sum := crc32.ChecksumIEEE(plain)
	if len(compressed) < len(plain) {
		header.Method = zip.Deflate
		if header.ReaderVersion < 20 {
			header.ReaderVersion = 20
		}
		header.CRC32 = sum
		header.CompressedSize64 = uint64(len(compressed))
		header.UncompressedSize64 = uint64(len(plain))
		// 拷贝为独立切片，防止下一条目复用 compBuf 覆盖数据并去掉多余容量
		out := append([]byte(nil), compressed...)
		return deflateZipEntry{header: header, data: out}
	}
	header.Method = zip.Store
	header.CRC32 = sum
	header.CompressedSize64 = uint64(len(plain))
	header.UncompressedSize64 = uint64(len(plain))
	out := append([]byte(nil), plain...)
	return deflateZipEntry{header: header, data: out}
}

func camoufoxReleaseTag() string {
	return "v" + camoufoxRelease
}

func camoufoxBrowserDownloadURL(target string) string {
	return fmt.Sprintf("%s/%s/camoufox-%s-%s.tar.zst", camoufoxDownloadBaseURL, camoufoxReleaseTag(), camoufoxRelease, target)
}

// camoufoxWinFontsDownloadURL 返回独立 Windows 指纹字体分包的下载地址
func camoufoxWinFontsDownloadURL() string {
	return fmt.Sprintf("%s/%s/%s", camoufoxDownloadBaseURL, camoufoxWinFontsRelease, camoufoxWinFontsAsset)
}

func camoufoxWinFontsDir(runtimeDir string) string {
	return filepath.Join(runtimeDir, "camoufox-win-fonts", camoufoxWinFontsRelease)
}

// manualDownloadHint 构造下载失败后的手动下载指引：Windows 提示主包，Linux 与 macOS 同时提示浏览器主包与 Windows 字体分包的地址与解压目录
func manualDownloadHint(err error, browserAddress string, browserRoot string, hostOS string) error {
	if hostOS == "linux" || hostOS == "darwin" {
		fontsRoot := camoufoxWinFontsDir(filepath.Dir(browserRoot))
		return fmt.Errorf("%w；在 .env 的 PROXY 设置能访问 GitHub 的代理后重试，或手动下载 %s 解压到 %s，并下载 %s 解压到 %s", err, browserAddress, browserRoot, camoufoxWinFontsDownloadURL(), fontsRoot)
	}
	return fmt.Errorf("%w；在 .env 的 PROXY 设置能访问 GitHub 的代理后重试，或手动下载 %s 解压到 %s", err, browserAddress, browserRoot)
}

// windowsFontsDirForExecutable 返回可执行文件所在浏览器包应存放 Windows 字体的目录
func windowsFontsDirForExecutable(executable string, hostOS string) string {
	switch hostOS {
	case "linux":
		return filepath.Join(filepath.Dir(executable), "fonts")
	case "darwin":
		return filepath.Join(filepath.Dir(filepath.Dir(executable)), "Resources", "fonts")
	default:
		return ""
	}
}

// hasWindowsFontsInDir 检查指定浏览器字体目录是否已备齐 Windows 指纹字体；非 Linux/macOS 直接返回 true
func hasWindowsFontsInDir(fontsDir string, hostOS string) bool {
	switch hostOS {
	case "linux":
		data, err := os.ReadFile(filepath.Join(fontsDir, "groups.json"))
		if err != nil {
			return false
		}
		var groups struct {
			ReadBy map[string][]string `json:"readBy"`
		}
		if err := json.Unmarshal(data, &groups); err != nil || len(groups.ReadBy["win"]) == 0 {
			return false
		}
		for _, group := range groups.ReadBy["win"] {
			entries, err := os.ReadDir(filepath.Join(fontsDir, group))
			if err != nil || len(entries) == 0 {
				return false
			}
		}
		return true
	case "darwin":
		if _, err := os.Stat(filepath.Join(fontsDir, "TwemojiMozilla.ttf")); err != nil {
			return false
		}
		entries, err := os.ReadDir(fontsDir)
		return err == nil && len(entries) >= 2
	default:
		return true
	}
}

// ensureExecutableWindowsFonts 在 Linux 与 macOS 上按需补齐已有浏览器缺失的 Windows 指纹字体
func ensureExecutableWindowsFonts(ctx context.Context, executable string, proxy string, hostOS string) error {
	if hostOS != "linux" && hostOS != "darwin" {
		return nil
	}
	dstFonts := windowsFontsDirForExecutable(executable, hostOS)
	if hasWindowsFontsInDir(dstFonts, hostOS) {
		return nil
	}
	root, err := camoufoxInstallRoot()
	if err != nil {
		return err
	}
	fontsRoot, err := ensureWindowsFonts(ctx, filepath.Dir(root), proxy)
	if err != nil {
		return err
	}
	return linkWindowsFontsToDir(fontsRoot, dstFonts, hostOS)
}

// ensureWindowsFonts 定位或下载并解压 Linux 与 macOS 跨版本复用的 Windows 指纹字体分包
func ensureWindowsFonts(ctx context.Context, runtimeDir string, proxy string) (string, error) {
	fontsRoot := camoufoxWinFontsDir(runtimeDir)
	if _, err := os.Stat(filepath.Join(fontsRoot, "groups.json")); err == nil {
		if _, err := os.Stat(filepath.Join(fontsRoot, "TwemojiMozilla.ttf")); err == nil {
			return fontsRoot, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(fontsRoot), 0o755); err != nil {
		return "", fmt.Errorf("创建 Camoufox 字体目录: %w", err)
	}
	partPath := filepath.Join(runtimeDir, camoufoxWinFontsAsset+".part")
	address := camoufoxWinFontsDownloadURL()
	if err := downloadCamoufoxArchive(ctx, address, partPath, proxy); err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		if target, targetErr := camoufoxTarget(); targetErr == nil {
			return "", manualDownloadHint(err, camoufoxBrowserDownloadURL(target), filepath.Join(runtimeDir, "camoufox"), "linux")
		}
		return "", fmt.Errorf("%w；在 .env 的 PROXY 设置能访问 GitHub 的代理后重试，或手动下载 %s 解压到 %s", err, address, fontsRoot)
	}
	if camoufoxWinFontsSHA256 == "" {
		if ctx.Err() == nil {
			os.Remove(partPath)
		}
		return "", fmt.Errorf("校验 Camoufox 压缩包: 缺少字体分包校验值")
	}
	if err := verifyCamoufoxArchive(ctx, partPath, camoufoxWinFontsSHA256); err != nil {
		if ctx.Err() == nil {
			os.Remove(partPath)
		}
		return "", err
	}
	staging, err := os.MkdirTemp(filepath.Dir(fontsRoot), ".fonts-stage-*")
	if err != nil {
		return "", fmt.Errorf("创建 Camoufox 字体临时目录: %w", err)
	}
	defer os.RemoveAll(staging)
	if err := extractCamoufoxArchive(ctx, partPath, staging); err != nil {
		if ctx.Err() == nil {
			os.Remove(partPath)
		}
		return "", err
	}
	if _, err := os.Stat(filepath.Join(staging, "groups.json")); err != nil {
		return "", fmt.Errorf("Camoufox 字体分包缺少 groups.json: %w", err)
	}
	if _, err := os.Stat(filepath.Join(staging, "TwemojiMozilla.ttf")); err != nil {
		return "", fmt.Errorf("Camoufox 字体分包缺少 TwemojiMozilla.ttf: %w", err)
	}
	if err := os.RemoveAll(fontsRoot); err != nil {
		return "", fmt.Errorf("清理旧 Camoufox 字体目录: %w", err)
	}
	if err := os.Rename(staging, fontsRoot); err != nil {
		return "", fmt.Errorf("发布 Camoufox 字体目录: %w", err)
	}
	os.Remove(partPath)
	return fontsRoot, nil
}

// linkWindowsFonts 将共享 Windows 字体分包硬链接（失败时回退复制）到浏览器目录
// Linux 保留分组目录与 groups.json，macOS 扁平放入 Resources/fonts
func linkWindowsFonts(fontsRoot string, browserDir string, hostOS string) error {
	switch hostOS {
	case "linux":
		return linkWindowsFontsToDir(fontsRoot, filepath.Join(browserDir, "fonts"), hostOS)
	case "darwin":
		return linkWindowsFontsToDir(fontsRoot, filepath.Join(browserDir, "Camoufox.app", "Contents", "Resources", "fonts"), hostOS)
	default:
		return nil
	}
}

// linkWindowsFontsToDir 将共享 Windows 字体分包硬链接（不支持硬链接时回退复制）到目标字体目录，最后写入完整性标记文件
func linkWindowsFontsToDir(fontsRoot string, dstFonts string, hostOS string) error {
	switch hostOS {
	case "linux":
		var groupsSrc string
		err := filepath.WalkDir(fontsRoot, func(src string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(fontsRoot, src)
			if err != nil || rel == "." {
				return err
			}
			if rel == "groups.json" {
				groupsSrc = src
				return nil
			}
			dst := filepath.Join(dstFonts, rel)
			if entry.IsDir() {
				return os.MkdirAll(dst, 0o755)
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			if rel == "TwemojiMozilla.ttf" {
				if _, err := os.Stat(dst); err == nil {
					return nil
				}
			}
			_ = os.Remove(dst)
			return linkOrCopyFile(src, dst)
		})
		if err != nil {
			return err
		}
		if groupsSrc != "" {
			if err := os.MkdirAll(dstFonts, 0o755); err != nil {
				return err
			}
			dst := filepath.Join(dstFonts, "groups.json")
			_ = os.Remove(dst)
			return linkOrCopyFile(groupsSrc, dst)
		}
		return nil
	case "darwin":
		if err := os.MkdirAll(dstFonts, 0o755); err != nil {
			return err
		}
		var twemojiSrc string
		err := filepath.WalkDir(fontsRoot, func(src string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() || !entry.Type().IsRegular() {
				return walkErr
			}
			name := entry.Name()
			if name == "groups.json" {
				return nil
			}
			if name == "TwemojiMozilla.ttf" {
				twemojiSrc = src
				return nil
			}
			dst := filepath.Join(dstFonts, name)
			_ = os.Remove(dst)
			return linkOrCopyFile(src, dst)
		})
		if err != nil {
			return err
		}
		if twemojiSrc != "" {
			dst := filepath.Join(dstFonts, "TwemojiMozilla.ttf")
			_ = os.Remove(dst)
			return linkOrCopyFile(twemojiSrc, dst)
		}
		return nil
	default:
		return nil
	}
}

func linkOrCopyFile(src string, dst string) error {
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("读取字体 %s: %w", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("写入字体 %s: %w", dst, err)
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if err := firstError(copyErr, closeErr); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("复制字体 %s: %w", dst, err)
	}
	return nil
}

func extractCamoufoxArchive(ctx context.Context, archivePath string, destination string) error {
	return extractCamoufoxArchiveWithOmniDeflate(ctx, archivePath, destination, false)
}

// extractCamoufoxArchiveWithOmniDeflate 流式解压 .tar.zst
// recompressOmni 为真时先将 omni.ja 落盘至临时文件再以有界并行流水线重压为 ZIP_DEFLATED，并在解码器离开栈帧后立即归还系统内存
func extractCamoufoxArchiveWithOmniDeflate(ctx context.Context, archivePath string, destination string, recompressOmni bool) error {
	pending, err := extractCamoufoxArchiveBody(ctx, archivePath, destination, recompressOmni)
	if recompressOmni {
		// 先释放 zstd 滑动窗口与 tar 解压缓冲，再执行 omni.ja 重压，避免两者内存峰值叠加
		debug.FreeOSMemory()
	}
	if err != nil {
		for _, item := range pending {
			_ = os.Remove(item.rawPath)
		}
		return err
	}
	if len(pending) > 0 {
		for idx, item := range pending {
			repackErr := writeParallelDeflateZipFile(ctx, item.rawPath, item.target, item.mode)
			_ = os.Remove(item.rawPath)
			if repackErr != nil {
				for _, rest := range pending[idx+1:] {
					_ = os.Remove(rest.rawPath)
				}
				debug.FreeOSMemory()
				return repackErr
			}
		}
		debug.FreeOSMemory()
	}
	return nil
}

type pendingOmniRepack struct {
	rawPath string
	target  string
	mode    os.FileMode
}

func extractCamoufoxArchiveBody(ctx context.Context, archivePath string, destination string, recompressOmni bool) ([]pendingOmniRepack, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("打开 Camoufox 压缩包: %w", err)
	}
	defer file.Close()
	decoder, err := zstd.NewReader(
		contextReader{ctx: ctx, reader: file},
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderLowmem(true),
	)
	if err != nil {
		return nil, fmt.Errorf("打开 Camoufox 压缩包: %w", err)
	}
	defer decoder.Close()
	reader := tar.NewReader(decoder)
	buffer := make([]byte, 256*1024)
	var pending []pendingOmniRepack
	for {
		if err := ctx.Err(); err != nil {
			return pending, err
		}
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return pending, ctx.Err()
		}
		if err != nil {
			if ctx.Err() != nil {
				return pending, ctx.Err()
			}
			return pending, fmt.Errorf("打开 Camoufox 压缩包: %w", err)
		}
		target, isRoot, err := safeArchiveTarget(destination, header.Name)
		if err != nil {
			return pending, err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			mode := header.FileInfo().Mode().Perm()
			if mode == 0 {
				mode = 0o755
			}
			if err := os.MkdirAll(target, mode|0o700); err != nil {
				return pending, err
			}
		case tar.TypeReg:
			if isRoot {
				return pending, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", header.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return pending, err
			}
			mode := header.FileInfo().Mode().Perm()
			if mode == 0 {
				mode = 0o644
			}
			if recompressOmni && isCamoufoxOmniPath(header.Name) {
				rawPath := target + ".raw.tmp"
				if err := extractCamoufoxFile(ctx, reader, header.Name, rawPath, 0o600, buffer); err != nil {
					_ = os.Remove(rawPath)
					return pending, err
				}
				pending = append(pending, pendingOmniRepack{rawPath: rawPath, target: target, mode: mode})
				continue
			}
			if err := extractCamoufoxFile(ctx, reader, header.Name, target, mode, buffer); err != nil {
				return pending, err
			}
		case tar.TypeSymlink:
			if isRoot || !safeSymlinkTarget(destination, target, header.Linkname) {
				return pending, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", header.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return pending, err
			}
			_ = os.Remove(target)
			if err := os.Symlink(header.Linkname, target); err != nil {
				return pending, fmt.Errorf("解压 Camoufox %s: %w", header.Name, err)
			}
		case tar.TypeLink:
			linkTarget, linkIsRoot, err := safeArchiveTarget(destination, header.Linkname)
			if isRoot || err != nil || linkIsRoot {
				return pending, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", header.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return pending, err
			}
			_ = os.Remove(target)
			if err := os.Link(linkTarget, target); err != nil {
				return pending, fmt.Errorf("解压 Camoufox %s: %w", header.Name, err)
			}
		default:
			return pending, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", header.Name)
		}
	}
}

// safeArchiveTarget 校验压缩包条目路径位于 destination 之内，拒绝绝对路径与越界父目录
func safeArchiveTarget(destination string, name string) (string, bool, error) {
	if name == "" || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
		return "", false, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", name)
	}
	local := filepath.FromSlash(name)
	if filepath.IsAbs(local) || filepath.VolumeName(local) != "" {
		return "", false, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", name)
	}
	target := filepath.Join(destination, local)
	relative, err := filepath.Rel(destination, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", false, fmt.Errorf("Camoufox 压缩包包含无效路径 %q", name)
	}
	return target, relative == ".", nil
}

// safeSymlinkTarget 校验符号链接为相对路径且解析后不越出 destination
func safeSymlinkTarget(destination string, linkPath string, linkName string) bool {
	if linkName == "" || strings.HasPrefix(linkName, "/") || strings.HasPrefix(linkName, "\\") {
		return false
	}
	local := filepath.FromSlash(linkName)
	if filepath.IsAbs(local) || filepath.VolumeName(local) != "" {
		return false
	}
	resolved := filepath.Join(filepath.Dir(linkPath), local)
	relative, err := filepath.Rel(destination, resolved)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func extractCamoufoxFile(ctx context.Context, source io.Reader, name string, target string, mode os.FileMode, buffer []byte) error {
	targetFile, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.CopyBuffer(targetFile, contextReader{ctx: ctx, reader: source}, buffer)
	closeErr := targetFile.Close()
	if copyErr != nil || closeErr != nil {
		return fmt.Errorf("解压 Camoufox %s: %w", name, firstError(copyErr, closeErr))
	}
	return nil
}

// contextReader 在每次 Read 前检查 ctx 取消
type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (reader contextReader) Read(buffer []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.reader.Read(buffer)
}

func firstError(values ...error) error {
	for _, err := range values {
		if err != nil {
			return err
		}
	}
	return nil
}
