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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/flate"
	"github.com/klauspost/compress/zstd"
)

const camoufoxRelease = "159.0-beta.44-stealth.1"

// camoufoxDownloadBaseURL 是自建 Camoufox 发行包与字体分包的下载基地址
var camoufoxDownloadBaseURL = "https://github.com/Mag1cFall/camoufox/releases/download"

// camoufoxAssetChecksums 是各平台发行包 .tar.zst 的 SHA-256 校验值
var camoufoxAssetChecksums = map[string]string{
	"win.x86_64": "a56897a42fdd223c321f866824e38379217865e9acfa95fddbcfd1235ebb1787",
	"lin.x86_64": "8314ed33150eeefda351c044f95ba0c894c1e87366569d1c000a11af3e904b0a",
	"lin.arm64":  "000e2425d8dec71382dd484e5f223ced0effdd9553f3efc295b83e3762ede240",
	"mac.x86_64": "4dffb7282100f357412dac9d137b4784a5785c0e8dfbf953290a6181e3710c9f",
	"mac.arm64":  "81306ac0ca41760bb56244b7b474970d781c8f9cdc76afcac7b5b0900d932c47",
}

// camoufoxWinFontsRelease 与 camoufoxWinFontsAsset 是 Linux 与 macOS 跨版本复用的 Windows 指纹字体分包
const (
	camoufoxWinFontsRelease = "fonts-win-v1"
	camoufoxWinFontsAsset   = "camoufox-win-fonts-v1.tar.zst"
)

// camoufoxWinFontsSHA256 是 Windows 指纹字体分包的 SHA-256 校验值
var camoufoxWinFontsSHA256 = "b567a72274a91c42ca3f4ea9385797a83a41b529cc56913d2f01a12edcd2a43f"

// downloadStallTimeout 是下载连续收不到数据即判定中断的时长
const downloadStallTimeout = 30 * time.Second

// downloadAttempts 是 Camoufox 发行包下载最多尝试的次数，连接中断、停滞或服务端 5xx 后从已保存的末尾续传
const downloadAttempts = 5

// downloadStatusError 是发行包下载返回的 HTTP 错误状态
type downloadStatusError int

func (status downloadStatusError) Error() string {
	return fmt.Sprintf("下载 Camoufox: HTTP %d", int(status))
}

// errDownloadStalled 表示下载连续 downloadStallTimeout 没有收到数据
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

// activeDownload 是正在进行的 Camoufox 下载，没有下载时为 nil
var activeDownload atomic.Pointer[downloadState]

// DownloadProgress 返回正在进行的 Camoufox 下载，没有下载时 ok 为 false
func DownloadProgress() (Download, bool) {
	state := activeDownload.Load()
	if state == nil {
		return Download{}, false
	}
	return Download{Received: state.received.Load(), Total: state.total}, true
}

// Preparation 是 Camoufox 的准备状态：是否就绪、是否正在下载或解压、正在进行的下载与最近一次准备失败的原因
type Preparation struct {
	Ready     bool      `json:"ready"`
	Preparing bool      `json:"preparing"`
	Download  *Download `json:"download,omitempty"`
	Error     string    `json:"error,omitempty"`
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

// preparationRound 是一轮后台准备，done 关闭后 path 与 err 为结果
type preparationRound struct {
	done chan struct{}
	path string
	err  error
}

// preparation 是进程内共用的 Camoufox 准备：已就绪的路径、进行中的一轮与最近一轮失败的原因
var preparation struct {
	mu      sync.Mutex
	path    string
	round   *preparationRound
	failure error
}

// PrepareInBackground 在 Camoufox 未就绪且没有进行中的准备时开始一轮后台准备，本机没有同版本 Camoufox 时经 proxy 下载
func PrepareInBackground(proxy string) {
	startPreparation(proxy)
}

// startPreparation 返回进行中的一轮准备，没有时开始一轮，已就绪时返回 nil
func startPreparation(proxy string) *preparationRound {
	preparation.mu.Lock()
	defer preparation.mu.Unlock()
	if preparation.path != "" || preparation.round != nil {
		return preparation.round
	}
	round := &preparationRound{done: make(chan struct{})}
	preparation.round, preparation.failure = round, nil
	go func() {
		round.path, round.err = FindExecutable(context.Background(), proxy)
		if round.err != nil {
			slog.Error("Camoufox 准备失败", "error", round.err)
		}
		preparation.mu.Lock()
		preparation.round, preparation.path, preparation.failure = nil, round.path, round.err
		preparation.mu.Unlock()
		close(round.done)
	}()
	return round
}

// Prepare 返回同版本 Camoufox 的路径，未就绪时开始或加入进程内共用的后台准备并等到这一轮结束；ctx 结束只停止等待，不中止准备
func Prepare(ctx context.Context, proxy string) (string, error) {
	round := startPreparation(proxy)
	if round == nil {
		preparation.mu.Lock()
		defer preparation.mu.Unlock()
		return preparation.path, nil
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
	preparation.mu.Lock()
	defer preparation.mu.Unlock()
	if preparation.path != "" {
		return preparation.path, nil
	}
	if preparation.round == nil && preparation.failure != nil {
		return "", preparation.failure
	}
	err := &PreparingError{}
	if state := activeDownload.Load(); state != nil {
		err.Download = &Download{Received: state.received.Load(), Total: state.total}
		err.Remaining = state.remaining()
	}
	return "", err
}

// PreparationState 返回 Camoufox 的准备状态，没有准备过时按本机是否已有同版本 Camoufox 报告就绪
func PreparationState() Preparation {
	preparation.mu.Lock()
	state := Preparation{Ready: preparation.path != "", Preparing: preparation.round != nil}
	if preparation.failure != nil {
		state.Error = preparation.failure.Error()
	}
	preparation.mu.Unlock()
	if !state.Ready && !state.Preparing {
		state.Ready = Installed()
	}
	if download, ok := DownloadProgress(); ok {
		state.Download = &download
	}
	return state
}

// installCamoufox 经出口代理下载当前协议传输已对齐的 Camoufox 版本，解压后将 omni.ja 本地重压为 DEFLATE，并在 Linux 与 macOS 上按需准备复用的 Windows 字体分包
func installCamoufox(ctx context.Context, executableName string, proxy string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	target, err := camoufoxTarget()
	if err != nil {
		return "", err
	}
	asset := fmt.Sprintf("camoufox-%s-%s.tar.zst", camoufoxRelease, target)
	root, err := camoufoxInstallRoot()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(root), 0o755); err != nil {
		return "", fmt.Errorf("创建 Camoufox 目录: %w", err)
	}
	archivePath := filepath.Join(filepath.Dir(root), asset+".part")
	address := fmt.Sprintf("%s/v%s/%s", camoufoxDownloadBaseURL, camoufoxRelease, asset)
	if err := downloadCamoufoxArchive(ctx, address, archivePath, proxy); err != nil {
		if ctx.Err() != nil {
			return "", err
		}
		return "", manualDownloadHint(err, address, root, runtime.GOOS)
	}
	expected := camoufoxAssetChecksums[target]
	if expected == "" {
		if ctx.Err() == nil {
			os.Remove(archivePath)
		}
		return "", fmt.Errorf("校验 Camoufox 压缩包: 缺少 %s 校验值", target)
	}
	if err := verifyCamoufoxArchive(ctx, archivePath, expected); err != nil {
		if ctx.Err() == nil {
			os.Remove(archivePath)
		}
		return "", err
	}
	staging, err := os.MkdirTemp(filepath.Dir(root), ".camoufox-stage-*")
	if err != nil {
		return "", fmt.Errorf("创建 Camoufox 临时目录: %w", err)
	}
	defer os.RemoveAll(staging)
	if err := extractCamoufoxArchiveWithOmniDeflate(ctx, archivePath, staging, true); err != nil {
		if ctx.Err() == nil {
			os.Remove(archivePath)
		}
		return "", err
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		fontsRoot, err := ensureWindowsFonts(ctx, filepath.Dir(root), proxy)
		if err != nil {
			return "", err
		}
		if err := linkWindowsFonts(fontsRoot, staging, runtime.GOOS); err != nil {
			return "", err
		}
	}
	stagedExecutable := filepath.Join(staging, executableName)
	if runtime.GOOS != "windows" {
		if err := os.Chmod(stagedExecutable, 0o755); err != nil {
			return "", fmt.Errorf("设置 Camoufox 执行权限: %w", err)
		}
	}
	if _, err := validateCamoufoxExecutable(stagedExecutable); err != nil {
		return "", fmt.Errorf("校验 Camoufox 临时目录: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.RemoveAll(root); err != nil {
		return "", fmt.Errorf("清理旧 Camoufox 目录: %w", err)
	}
	if err := os.Rename(staging, root); err != nil {
		return "", fmt.Errorf("发布 Camoufox 目录: %w", err)
	}
	os.Remove(archivePath)
	executable := filepath.Join(root, executableName)
	slog.Info("Camoufox 已就绪", "path", executable)
	return executable, nil
}

// downloadCamoufoxArchive 经出口代理把发行包写入 archivePath，文件已有部分内容时从末尾续传；连接中断、停滞或服务端 5xx 时依次等 1、2、4、8 秒后续传，最多尝试 downloadAttempts 次
func downloadCamoufoxArchive(ctx context.Context, address string, archivePath string, proxy string) error {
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
	slog.Info("正在下载 Camoufox", "asset", strings.TrimSuffix(filepath.Base(archivePath), ".part"), "version", camoufoxRelease, "platform", runtime.GOOS+"/"+runtime.GOARCH, "egress", egress)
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

// stallCause 在下载因连续收不到数据而中止时返回 errDownloadStalled，其余情况原样返回 err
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

// verifyCamoufoxArchive 校验压缩包的 SHA-256 与 expected 一致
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

// isCamoufoxOmniPath 判断压缩包条目路径是否为需要本地 DEFLATE 重压的 omni.ja 或 browser/omni.ja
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

// writeParallelDeflateZipToFile 直接把内存中的 omni.ja 并行压缩为 ZIP_DEFLATED 写入目标文件，不落盘未压缩中间副本
func writeParallelDeflateZipToFile(ctx context.Context, raw []byte, target string, mode os.FileMode) error {
	out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return fmt.Errorf("写入 %s: %w", filepath.Base(target), err)
	}
	writeErr := writeParallelDeflateZip(ctx, raw, out, filepath.Base(target))
	closeErr := out.Close()
	if err := firstError(writeErr, closeErr); err != nil {
		_ = os.Remove(target)
		return err
	}
	return nil
}

// deflateZipEntry 保存单个并行压缩后的 ZIP 条目头与数据块
type deflateZipEntry struct {
	header zip.FileHeader
	data   []byte
	err    error
}

// writeParallelDeflateZip 使用 klauspost/compress/flate 按多核并行预压缩 ZIP 条目并通过 CreateRaw 顺序写出
func writeParallelDeflateZip(ctx context.Context, rawZip []byte, dst io.Writer, label string) error {
	reader, err := zip.NewReader(bytes.NewReader(rawZip), int64(len(rawZip)))
	if err != nil {
		return fmt.Errorf("打开 %s: %w", label, err)
	}
	count := len(reader.File)
	entries := make([]deflateZipEntry, count)
	workers := min(max(runtime.GOMAXPROCS(0), 1), 8, max(count, 1))
	jobs := make(chan int, count)
	for i := range count {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			compressor, compErr := flate.NewWriter(io.Discard, omniDeflateLevel)
			for idx := range jobs {
				if err := ctx.Err(); err != nil {
					entries[idx] = deflateZipEntry{err: err}
					continue
				}
				if compErr != nil {
					entries[idx] = deflateZipEntry{err: fmt.Errorf("初始化压缩器 %s: %w", label, compErr)}
					continue
				}
				entry := reader.File[idx]
				header := entry.FileHeader
				header.Flags &^= 0x8
				if entry.FileInfo().IsDir() || entry.UncompressedSize64 == 0 {
					header.Method = zip.Store
					header.CRC32 = 0
					header.CompressedSize64 = 0
					header.UncompressedSize64 = 0
					entries[idx] = deflateZipEntry{header: header}
					continue
				}
				src, err := entry.Open()
				if err != nil {
					entries[idx] = deflateZipEntry{err: fmt.Errorf("读取 %s/%s: %w", label, entry.Name, err)}
					continue
				}
				plain, readErr := io.ReadAll(contextReader{ctx: ctx, reader: src})
				closeErr := src.Close()
				if err := firstError(readErr, closeErr); err != nil {
					if ctx.Err() != nil {
						entries[idx] = deflateZipEntry{err: ctx.Err()}
					} else {
						entries[idx] = deflateZipEntry{err: fmt.Errorf("读取 %s/%s: %w", label, entry.Name, err)}
					}
					continue
				}
				var buf bytes.Buffer
				buf.Grow(len(plain)/2 + 64)
				compressor.Reset(&buf)
				if _, err := compressor.Write(plain); err != nil {
					entries[idx] = deflateZipEntry{err: fmt.Errorf("重压 %s/%s: %w", label, entry.Name, err)}
					continue
				}
				if err := compressor.Close(); err != nil {
					entries[idx] = deflateZipEntry{err: fmt.Errorf("重压 %s/%s: %w", label, entry.Name, err)}
					continue
				}
				compressed := buf.Bytes()
				sum := crc32.ChecksumIEEE(plain)
				if len(compressed) < len(plain) {
					header.Method = zip.Deflate
					if header.ReaderVersion < 20 {
						header.ReaderVersion = 20
					}
					header.CRC32 = sum
					header.CompressedSize64 = uint64(len(compressed))
					header.UncompressedSize64 = uint64(len(plain))
					entries[idx] = deflateZipEntry{header: header, data: compressed}
				} else {
					header.Method = zip.Store
					header.CRC32 = sum
					header.CompressedSize64 = uint64(len(plain))
					header.UncompressedSize64 = uint64(len(plain))
					entries[idx] = deflateZipEntry{header: header, data: plain}
				}
			}
		})
	}
	wg.Wait()

	buffered := bufio.NewWriterSize(dst, 256*1024)
	writer := zip.NewWriter(buffered)
	for i := range entries {
		if err := entries[i].err; err != nil {
			_ = writer.Close()
			return err
		}
		if err := ctx.Err(); err != nil {
			_ = writer.Close()
			return err
		}
		header := entries[i].header
		entryWriter, err := writer.CreateRaw(&header)
		if err != nil {
			_ = writer.Close()
			return fmt.Errorf("写入 %s/%s: %w", label, header.Name, err)
		}
		if len(entries[i].data) > 0 {
			if _, err := entryWriter.Write(entries[i].data); err != nil {
				_ = writer.Close()
				return fmt.Errorf("写入 %s/%s: %w", label, header.Name, err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("写入 %s: %w", label, err)
	}
	if err := buffered.Flush(); err != nil {
		return fmt.Errorf("写入 %s: %w", label, err)
	}
	return nil
}

// camoufoxBrowserDownloadURL 返回当前平台浏览器发行包的下载地址
func camoufoxBrowserDownloadURL(target string) string {
	return fmt.Sprintf("%s/v%s/camoufox-%s-%s.tar.zst", camoufoxDownloadBaseURL, camoufoxRelease, camoufoxRelease, target)
}

// camoufoxWinFontsDownloadURL 返回独立 Windows 指纹字体分包的下载地址
func camoufoxWinFontsDownloadURL() string {
	return fmt.Sprintf("%s/%s/%s", camoufoxDownloadBaseURL, camoufoxWinFontsRelease, camoufoxWinFontsAsset)
}

// manualDownloadHint 构造下载失败后的手动下载指引：Windows 提示主包，Linux 与 macOS 同时提示浏览器主包与 Windows 字体分包的地址与解压目录
func manualDownloadHint(err error, browserAddress string, browserRoot string, hostOS string) error {
	if hostOS == "linux" || hostOS == "darwin" {
		fontsRoot := filepath.Join(filepath.Dir(browserRoot), "camoufox-win-fonts", camoufoxWinFontsRelease)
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

// ensureExecutableWindowsFonts 在 Linux 与 macOS 定位到已有浏览器时检查并按需补齐 Windows 指纹字体，已齐时只做存在性检查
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
	fontsRoot := filepath.Join(runtimeDir, "camoufox-win-fonts", camoufoxWinFontsRelease)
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

// linkWindowsFonts 将共享 Windows 字体分包硬链接（不支持硬链接时回退复制）到浏览器目录：Linux 保留分组目录与 groups.json，macOS 扁平放入 Resources/fonts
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

// linkOrCopyFile 优先以硬链接把 src 映射到 dst，失败时回退为普通文件复制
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

// extractCamoufoxArchive 把 .tar.zst 发行包流式解压到 destination
func extractCamoufoxArchive(ctx context.Context, archivePath string, destination string) error {
	return extractCamoufoxArchiveWithOmniDeflate(ctx, archivePath, destination, false)
}

// extractCamoufoxArchiveWithOmniDeflate 流式解压 .tar.zst，recompressOmni 为真时在内存中直接拦截 omni.ja 并与后续解压重叠并行重压为 ZIP_DEFLATED
func extractCamoufoxArchiveWithOmniDeflate(ctx context.Context, archivePath string, destination string, recompressOmni bool) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("打开 Camoufox 压缩包: %w", err)
	}
	defer file.Close()
	decoder, err := zstd.NewReader(contextReader{ctx: ctx, reader: file})
	if err != nil {
		return fmt.Errorf("打开 Camoufox 压缩包: %w", err)
	}
	defer decoder.Close()
	reader := tar.NewReader(decoder)
	buffer := make([]byte, 256*1024)
	omniCtx, cancelOmni := context.WithCancel(ctx)
	var omniGroup sync.WaitGroup
	defer func() {
		cancelOmni()
		omniGroup.Wait()
	}()
	var omniMu sync.Mutex
	var omniErr error
	recordOmniErr := func(err error) {
		if err == nil {
			return
		}
		omniMu.Lock()
		if omniErr == nil {
			omniErr = err
		}
		omniMu.Unlock()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			omniGroup.Wait()
			return firstError(ctx.Err(), omniErr)
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("打开 Camoufox 压缩包: %w", err)
		}
		target, isRoot, err := safeArchiveTarget(destination, header.Name)
		if err != nil {
			return err
		}
		switch header.Typeflag {
		case tar.TypeDir:
			mode := header.FileInfo().Mode().Perm()
			if mode == 0 {
				mode = 0o755
			}
			if err := os.MkdirAll(target, mode|0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if isRoot {
				return fmt.Errorf("Camoufox 压缩包包含无效路径 %q", header.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := header.FileInfo().Mode().Perm()
			if mode == 0 {
				mode = 0o644
			}
			if recompressOmni && isCamoufoxOmniPath(header.Name) {
				raw, err := io.ReadAll(contextReader{ctx: ctx, reader: reader})
				if err != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					return fmt.Errorf("解压 Camoufox %s: %w", header.Name, err)
				}
				omniGroup.Go(func() {
					recordOmniErr(writeParallelDeflateZipToFile(omniCtx, raw, target, mode))
				})
				continue
			}
			if err := extractCamoufoxFile(ctx, reader, header.Name, target, mode, buffer); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if isRoot || !safeSymlinkTarget(destination, target, header.Linkname) {
				return fmt.Errorf("Camoufox 压缩包包含无效路径 %q", header.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(header.Linkname, target); err != nil {
				return fmt.Errorf("解压 Camoufox %s: %w", header.Name, err)
			}
		case tar.TypeLink:
			linkTarget, linkIsRoot, err := safeArchiveTarget(destination, header.Linkname)
			if isRoot || err != nil || linkIsRoot {
				return fmt.Errorf("Camoufox 压缩包包含无效路径 %q", header.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Link(linkTarget, target); err != nil {
				return fmt.Errorf("解压 Camoufox %s: %w", header.Name, err)
			}
		default:
			return fmt.Errorf("Camoufox 压缩包包含无效路径 %q", header.Name)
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

// extractCamoufoxFile 把压缩包中的一个普通文件写到 target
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

// contextReader 在复制过程中传播装配取消
type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

// Read 在每个数据块前检查装配取消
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
