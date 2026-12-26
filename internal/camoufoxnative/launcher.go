package camoufoxnative

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/proxydial"
	"github.com/gofrs/flock"
)

var bidiEndpointPattern = regexp.MustCompile(`ws://[^\s]+`)

const browserProcessCloseTimeout = 5 * time.Second

// terminatedExitWait 是进程树被结束后等主进程写完未完成的磁盘读写并退出的时长，到期后转到后台等
const terminatedExitWait = 500 * time.Millisecond

// terminatedCleanupWait 是后台等被结束的主进程退出后再删除其 profile 的上限
const terminatedCleanupWait = 10 * time.Second

type browserProcess struct {
	command *exec.Cmd
	// headed 表示浏览器以可见窗口运行
	headed  bool
	done    chan struct{}
	profile string
	lock    *flock.Flock
	tree    browserTree
	// cacheDirectory 为账户缓存目录，浏览器退出后把 profile 的启动缓存与精简持久状态存回这里
	cacheDirectory string
	// startupVersion 与 startupLocale 标识该进程对应的共享启动缓存版本与语言桶
	startupVersion string
	startupLocale  string
	// cleanShutdown 表示本次退出经由 Worker 正常 shutdown 流程，可安全回写精简持久状态
	cleanShutdown bool
	// startupCacheOnly 为真时退出仅写回启动缓存，不写回站点数据
	startupCacheOnly bool
	// output 是 Camoufox 最近输出的行，drained 在标准输出与标准错误都读完后关闭
	output  *browserOutput
	drained chan struct{}
	// mu 保护 cleanShutdown、stopping、exited 与 closed
	mu sync.Mutex
	// stopping 表示服务已开始关闭这个进程
	stopping bool
	// exited 表示浏览器进程树已确认自行退出或被全部终止
	exited bool
	closed bool
}

// browserExitWait 是 BiDi 连接断开后等待 Camoufox 进程退出的最长时间
const browserExitWait = 5 * time.Second

// browserExited 是 Camoufox 进程退出导致 BiDi 连接断开的错误：code 为退出码，clean 表示退出码为 0，headed 表示浏览器有可见窗口，output 为 Camoufox 最近的输出
type browserExited struct {
	code   string
	clean  bool
	headed bool
	output string
}

func (exited *browserExited) Error() string {
	if exited.clean && exited.headed {
		return errWindowClosed.Error()
	}
	if exited.output == "" {
		return fmt.Sprintf("Camoufox 已退出，退出码 %s", exited.code)
	}
	return fmt.Sprintf("Camoufox 已退出，退出码 %s，最近的输出：\n%s", exited.code, exited.output)
}

// exitFailure 等待进程在 wait 内自行退出并读完输出后返回 browserExited；进程仍在运行或由服务主动关闭时返回 nil
func (process *browserProcess) exitFailure(wait time.Duration) error {
	if process == nil {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-process.done:
	case <-timer.C:
		return nil
	}
	process.mu.Lock()
	stopping := process.stopping
	process.mu.Unlock()
	state := process.command.ProcessState
	if stopping || state == nil {
		return nil
	}
	select {
	case <-process.drained:
	case <-timer.C:
	}
	return &browserExited{code: exitCodeText(state), clean: state.ExitCode() == 0, headed: process.headed, output: process.output.text()}
}

// exitCodeText 返回进程的退出码：Windows 上为十六进制，其他系统为十进制，进程被信号结束时为信号名
func exitCodeText(state *os.ProcessState) string {
	code := state.ExitCode()
	switch {
	case code < 0:
		return state.String()
	case runtime.GOOS == "windows":
		return fmt.Sprintf("0x%08X", uint32(code))
	}
	return strconv.Itoa(code)
}

func launchBrowser(ctx context.Context, options Options, config map[string]any) (*browserProcess, string, error) {
	if _, err := os.Stat(options.ExecutablePath); err != nil {
		return nil, "", fmt.Errorf("Camoufox 不可用: %w", err)
	}
	config = maps.Clone(config)
	applyLaunchConfig(config, runtime.GOOS)
	prepareAccountLaunchConfig(config, options.Headless)
	if options.StorageStatePath != "" {
		if prof, err := loadAccountProfile(options.StorageStatePath); err == nil {
			applyAccountProfileLaunchConfig(config, prof)
		}
	}
	environment, err := camoufoxEnvironment(config)
	if err != nil {
		return nil, "", err
	}
	profile, profileLock, err := createProfile()
	if err != nil {
		return nil, "", err
	}
	relay, proxyValue, err := browserProxy(options.Proxy)
	if err != nil {
		_ = removeProfile(profile, profileLock)
		return nil, "", err
	}
	display := false
	launched := false
	defer func() {
		if relay != nil && !launched {
			_ = relay.Close()
		}
		if display && !launched {
			releaseVirtualDisplay()
		}
	}()
	prefs, err := firefoxPreferences(proxyValue, options.ProxyBypass)
	if err != nil {
		_ = removeProfile(profile, profileLock)
		return nil, "", err
	}
	applyLaunchPreferences(prefs, config, options, runtime.GOOS)
	if runtime.GOOS == "darwin" {
		if err := addWindowsSubstituteNames(filepath.Join(filepath.Dir(filepath.Dir(options.ExecutablePath)), "Resources", "fonts")); err != nil {
			_ = removeProfile(profile, profileLock)
			return nil, "", err
		}
	}
	if runtime.GOOS == "linux" {
		fontconfig, err := windowsFontconfig(options.ExecutablePath, profile)
		if err != nil {
			_ = removeProfile(profile, profileLock)
			return nil, "", err
		}
		environment = append(environment, "FONTCONFIG_FILE="+fontconfig)
		if options.Headless && os.Getenv("DISPLAY") == "" {
			name, err := acquireVirtualDisplay()
			if err != nil {
				_ = removeProfile(profile, profileLock)
				return nil, "", err
			}
			display = true
			environment = append(environment, "DISPLAY="+name)
		}
	}
	if err := writeUserJS(profile, prefs); err != nil {
		_ = removeProfile(profile, profileLock)
		return nil, "", err
	}
	// 将浏览器临时目录重定向至自身 profile，随 profile 一并清理
	environment = append(environment, "TMP="+profile, "TEMP="+profile, "TMPDIR="+profile)
	if chromeSystemAccess(options) {
		// MOZ_REMOTE_ALLOW_SYSTEM_ACCESS 让 WebDriver BiDi 访问浏览器界面层，Worker 由此写入站点交互权限、切换标签页与停止图层绘制
		environment = append(environment, "MOZ_REMOTE_ALLOW_SYSTEM_ACCESS=1")
	}
	startupVersion := camoufoxVersionKey(options.ExecutablePath)
	startupLocale := requestedLocale(config)
	if options.CacheDirectory != "" {
		restoreStartupCacheFor(options.CacheDirectory, profile, startupVersion, startupLocale)
		restoreAccountProfileState(options.CacheDirectory, profile)
	}
	environment = append(environment, deferStartupCacheWrite(profile)...)

	arguments := []string{"--remote-debugging-port=0"}
	if options.Headless {
		arguments = append(arguments, "-no-remote", "-headless")
	} else {
		arguments = append(arguments, "-no-remote", "-wait-for-browser")
	}
	arguments = append(arguments, "-profile", profile)
	command := exec.Command(options.ExecutablePath, arguments...)
	command.Env = environment
	configureBrowserProcess(command, options.Headless)
	// stdout 与 stderr 读到 Camoufox 及继承它们的子进程都退出为止，Wait 不关闭读端，退出前最后的输出不丢失
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		_ = removeProfile(profile, profileLock)
		return nil, "", err
	}
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		_ = stdout.Close()
		_ = stdoutWriter.Close()
		_ = removeProfile(profile, profileLock)
		return nil, "", err
	}
	command.Stdout, command.Stderr = stdoutWriter, stderrWriter
	err = command.Start()
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()
	if err != nil {
		_ = stdout.Close()
		_ = stderr.Close()
		_ = removeProfile(profile, profileLock)
		return nil, "", fmt.Errorf("启动 Camoufox: %w", err)
	}
	tree, err := attachBrowserProcess(command)
	if err != nil {
		// exited 表示进程在绑定前已经结束，此时 Kill 失败，绑定的错误只是它的结果
		exited := command.Process.Kill() != nil
		_ = command.Wait()
		_ = stdout.Close()
		_ = stderr.Close()
		_ = removeProfile(profile, profileLock)
		if exited {
			return nil, "", (&browserOutput{}).exitError(exitCodeText(command.ProcessState), options.ExecutablePath)
		}
		return nil, "", fmt.Errorf("绑定 Camoufox 进程: %w", err)
	}
	process := &browserProcess{
		command:        command,
		headed:         !options.Headless,
		done:           make(chan struct{}),
		profile:        profile,
		lock:           profileLock,
		tree:           tree,
		cacheDirectory: options.CacheDirectory,
		startupVersion: startupVersion,
		startupLocale:  startupLocale,
		output:         &browserOutput{},
		drained:        make(chan struct{}),
	}
	launched = true
	go func() {
		_ = command.Wait()
		if relay != nil {
			_ = relay.Close()
		}
		if display {
			releaseVirtualDisplay()
		}
		close(process.done)
	}()
	endpoints := make(chan string, 2)
	output := process.output
	var scanned sync.WaitGroup
	for _, reader := range []*os.File{stdout, stderr} {
		scanned.Go(func() {
			scanBrowserOutput(reader, options.Log, endpoints, output)
			_ = reader.Close()
		})
	}
	go func() {
		scanned.Wait()
		close(process.drained)
	}()
	timeout := options.ReadyTimeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case endpoint := <-endpoints:
		return process, normalizeBiDiEndpoint(endpoint), nil
	case <-process.done:
		_ = process.Close()
		select {
		case <-process.drained:
		case <-timer.C:
		case <-ctx.Done():
		}
		return nil, "", output.exitError(exitCodeText(process.command.ProcessState), options.ExecutablePath)
	case <-timer.C:
		_ = process.Close()
		return nil, "", fmt.Errorf("等待 Camoufox BiDi 端点超时: %s", timeout)
	case <-ctx.Done():
		_ = process.Close()
		return nil, "", ctx.Err()
	}
}

func (process *browserProcess) markCleanShutdown() {
	if process == nil {
		return
	}
	process.mu.Lock()
	process.cleanShutdown = true
	process.mu.Unlock()
}

func (process *browserProcess) terminated() bool {
	if process == nil {
		return true
	}
	process.mu.Lock()
	exited := process.exited
	process.mu.Unlock()
	if exited {
		return true
	}
	select {
	case <-process.done:
		return true
	default:
		return false
	}
}

func (process *browserProcess) Close() error {
	if process == nil {
		return nil
	}
	process.mu.Lock()
	if process.closed {
		process.mu.Unlock()
		return nil
	}
	process.stopping = true
	clean := process.cleanShutdown
	process.mu.Unlock()
	termCtx, cancelTerm := context.WithTimeout(context.Background(), browserProcessCloseTimeout)
	var termErr error
	exitWait := browserProcessCloseTimeout
	select {
	case <-process.done:
		waitTreeCtx, cancelTree := context.WithTimeout(context.Background(), 2*time.Second)
		termErr = waitBrowserTreeExited(waitTreeCtx, process)
		cancelTree()
	default:
		if termErr = terminateBrowserProcess(termCtx, process); termErr == nil {
			exitWait = terminatedExitWait
		}
	}
	cancelTerm()
	exited := termErr == nil
	waitCtx, cancelWait := context.WithTimeout(context.Background(), exitWait)
	var closeErr error
	if termErr != nil {
		closeErr = termErr
	}
	select {
	case <-process.done:
		exited = true
	case <-waitCtx.Done():
		if exited {
			cancelWait()
			process.mu.Lock()
			process.exited, process.closed = true, true
			process.mu.Unlock()
			retiring.Go(process.cleanupTerminated)
			return nil
		}
		closeErr = errors.Join(closeErr, fmt.Errorf("等待 Camoufox 进程退出: %w", waitCtx.Err()))
	}
	cancelWait()
	if exited {
		process.mu.Lock()
		process.exited = true
		process.mu.Unlock()
	}
	if closeErr == nil && process.cacheDirectory != "" && clean {
		saveStartupCacheFor(process.profile, process.cacheDirectory, process.startupVersion, process.startupLocale)
		if !process.startupCacheOnly {
			saveAccountProfileState(process.profile, process.cacheDirectory)
		}
	}
	closeErr = errors.Join(closeErr, removeProfile(process.profile, process.lock))
	if exited {
		process.mu.Lock()
		process.closed = true
		process.mu.Unlock()
		releaseBrowserTree(process.tree)
	}
	return closeErr
}

// cleanupTerminated 等已被结束的主进程退出后删除它的 profile，超过 terminatedCleanupWait 时删除能删的部分
func (process *browserProcess) cleanupTerminated() {
	timer := time.NewTimer(terminatedCleanupWait)
	defer timer.Stop()
	select {
	case <-process.done:
	case <-timer.C:
	}
	if err := removeProfile(process.profile, process.lock); err != nil {
		slog.Warn("Camoufox Worker 后台关闭失败", "error", err)
	}
	releaseBrowserTree(process.tree)
}

// browserOutput 保存 Camoufox 或 Xvfb 最近输出的行，进程在报告 BiDi 端点或显示号前退出、运行中退出时写入错误
type browserOutput struct {
	mu    sync.Mutex
	lines []string
}

const browserOutputLines = 20

// pageScriptMessage 匹配网页脚本的控制台消息行，它们不进入退出错误
var pageScriptMessage = regexp.MustCompile(`^JavaScript (warning|error): https?://`)

var missingLibrary = regexp.MustCompile(`([^\s:]+\.so[^\s:]*): cannot open shared object file`)

func (output *browserOutput) text() string {
	output.mu.Lock()
	defer output.mu.Unlock()
	return strings.Join(output.lines, "\n")
}

func (output *browserOutput) add(line string) {
	if pageScriptMessage.MatchString(line) {
		return
	}
	output.mu.Lock()
	defer output.mu.Unlock()
	output.lines = append(output.lines, line)
	if len(output.lines) > browserOutputLines {
		output.lines = output.lines[1:]
	}
}

// exitError 构造 Camoufox 在报告 BiDi 端点前退出的错误并附最近输出
// 若输出提示缺少共享库，改用 ldd 汇总 executable 缺失的全部系统库，Debian 系另附安装命令
func (output *browserOutput) exitError(code string, executable string) error {
	text := output.text()
	if text == "" {
		return fmt.Errorf("Camoufox 在报告 BiDi 端点前退出，退出码 %s", code)
	}
	reported := missingLibrary.FindAllStringSubmatch(text, -1)
	if len(reported) == 0 {
		return fmt.Errorf("Camoufox 在报告 BiDi 端点前退出，退出码 %s，最近的输出：\n%s", code, text)
	}
	libraries := missingLibraries(executable)
	for _, match := range reported {
		if !slices.Contains(libraries, match[1]) {
			libraries = append(libraries, match[1])
		}
	}
	if command := runtimeInstallCommand(); command != "" {
		return fmt.Errorf("Camoufox 缺少系统运行库 %s，执行 %s 后重试（退出码 %s）", strings.Join(libraries, ", "), command, code)
	}
	return fmt.Errorf("Camoufox 缺少系统运行库 %s，安装提供这些库的系统包后重试（退出码 %s）", strings.Join(libraries, ", "), code)
}

var lddMissing = regexp.MustCompile(`(?m)^\s*(\S+) => not found`)

// missingLibraries 以 ldd 检查 Camoufox 主程序与 dependentlibs.list 列出的随包库，随包库从 Camoufox 目录解析，返回系统缺少的全部共享库
func missingLibraries(executable string) []string {
	directory := filepath.Dir(executable)
	targets := []string{executable}
	if list, err := os.ReadFile(filepath.Join(directory, "dependentlibs.list")); err == nil {
		for _, name := range strings.Fields(string(list)) {
			targets = append(targets, filepath.Join(directory, name))
		}
	}
	command := exec.Command("ldd", targets...)
	command.Env = append(os.Environ(), "LD_LIBRARY_PATH="+directory)
	report, _ := command.Output()
	var libraries []string
	for _, match := range lddMissing.FindAllStringSubmatch(string(report), -1) {
		if !slices.Contains(libraries, match[1]) {
			libraries = append(libraries, match[1])
		}
	}
	slices.Sort(libraries)
	return libraries
}

// aptRuntimePackages 是 Debian/Ubuntu 安装 Camoufox 运行库与 Xvfb 的依赖表达式
// 自 Ubuntu 24.04 与 Debian 13 起 ALSA 库由 libasound2t64 提供
const aptRuntimePackages = "libgtk-3-0, libasound2t64 | libasound2, libx11-xcb1, xvfb"

var debianRelease = regexp.MustCompile(`(?m)^ID(_LIKE)?=.*\b(debian|ubuntu)\b`)

func runtimeInstallCommand() string {
	release, err := os.ReadFile("/etc/os-release")
	if err != nil || !debianRelease.Match(release) {
		return ""
	}
	sudo := "sudo "
	if os.Geteuid() == 0 {
		sudo = ""
	}
	return sudo + "apt-get update && " + sudo + `apt-get satisfy -y "` + aptRuntimePackages + `"`
}

func scanBrowserOutput(reader io.Reader, mirror io.Writer, endpoints chan<- string, output *browserOutput) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		output.add(line)
		if mirror != nil {
			_, _ = fmt.Fprintln(mirror, line)
		}
		if endpoint := bidiEndpointPattern.FindString(line); endpoint != "" {
			select {
			case endpoints <- endpoint:
			default:
			}
		}
	}
}

func normalizeBiDiEndpoint(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err == nil && (parsed.Path == "" || parsed.Path == "/") {
		parsed.Path = "/session"
		return parsed.String()
	}
	return endpoint
}

// windowsScrollbarStyle 为 Firefox 非原生主题中 Windows 10 滚动条样式的取值
const windowsScrollbarStyle = 4

const windowsAudioChannels = 2

const windowsAudioSampleRate = 48000

// windowsChromeHeight 为 Windows 版 Camoufox 顶部浏览器界面的 CSS 像素高度
const windowsChromeHeight = 85

// windowsBehaviourPrefs 是 Firefox Windows 与 Linux 构建默认不同且可被页面或输入观测的 9 项行为偏好
var windowsBehaviourPrefs = map[string]any{
	"layout.word_select.eat_space_to_next_word":              true,
	"general.autoScroll":                                     true,
	"middlemouse.paste":                                      false,
	"middlemouse.scrollbarPosition":                          false,
	"full-screen-api.transition-duration.enter":              "200 200",
	"full-screen-api.transition-duration.leave":              "200 200",
	"ui.scrollToClick":                                       0,
	"slider.snapMultiplier":                                  6,
	"layout.scrollbars.click_and_hold_track.continue_to_end": false,
}

// hostChromeHeight 为 macOS 与 Linux 版 Camoufox 窗口中浏览器界面占用的高度
var hostChromeHeight = map[string]int{"darwin": 85, "linux": 86}[runtime.GOOS]

// windowsWindowPosition 为 Windows 版按 browser.xhtml 的 screenX、screenY 放置主窗口的坐标
const windowsWindowPosition = 4

// windowsFontconfig 在 profile 中生成仅加载 fonts/groups.json readBy.win 分组与 Windows 字体替换表的 fontconfig 配置
// 返回生成的 fonts.conf 路径供 FONTCONFIG_FILE 使用
func windowsFontconfig(executablePath string, profile string) (string, error) {
	directory := filepath.Dir(executablePath)
	data, err := os.ReadFile(filepath.Join(directory, "fontconfig", "windows", "fonts.conf"))
	if err != nil {
		return "", fmt.Errorf("读取 Camoufox Windows 字体配置: %w", err)
	}
	groupData, err := os.ReadFile(filepath.Join(directory, "fonts", "groups.json"))
	if err != nil {
		return "", fmt.Errorf("读取 Camoufox 字体分组: %w", err)
	}
	var groups struct {
		ReadBy map[string][]string `json:"readBy"`
	}
	if err := json.Unmarshal(groupData, &groups); err != nil {
		return "", fmt.Errorf("解析 Camoufox 字体分组: %w", err)
	}
	var dirs strings.Builder
	for _, group := range groups.ReadBy["win"] {
		dirs.WriteString("<dir>" + filepath.Join(directory, "fonts", group) + "</dir>")
	}
	content := strings.ReplaceAll(string(data), `<dir prefix="cwd">fonts</dir>`, dirs.String())
	content = strings.ReplaceAll(content, "<const>hintfull</const>", "<const>hintslight</const>")
	var substitutes strings.Builder
	// fantasy 族取 Windows 版 Firefox 的平台默认字体 Arial
	substitutes.WriteString("\t<alias binding=\"same\"><family>fantasy</family><prefer><family>Arial</family></prefer></alias>\n")
	substitutesMap := windowsFontData().Substitutes
	for _, alias := range slices.Sorted(maps.Keys(substitutesMap)) {
		fmt.Fprintf(&substitutes, `	<match target="pattern"><test qual="any" name="family"><string>%s</string></test><edit name="family" mode="assign" binding="same"><string>%s</string></edit></match>`+"\n", alias, substitutesMap[alias])
	}
	content = strings.Replace(content, "</fontconfig>", substitutes.String()+"</fontconfig>", 1)
	path := filepath.Join(profile, "fonts.conf")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return "", fmt.Errorf("写入 Camoufox 字体配置: %w", err)
	}
	return path, nil
}

// xvfbArguments 为 Camoufox 官方启动器虚拟显示的 Xvfb 参数
var xvfbArguments = []string{
	"-displayfd", "3", "-screen", "0", "1x1x24", "-ac", "-nolisten", "tcp",
	"-extension", "RENDER", "+extension", "GLX", "-extension", "COMPOSITE", "-extension", "XVideo",
	"-extension", "XVideo-MotionCompensation", "-extension", "XINERAMA", "-fp", "built-ins", "-nocursor", "-br",
}

// virtualDisplay 是本进程全部无头 Camoufox 共用的 Xvfb 与使用中的浏览器数
var virtualDisplay struct {
	sync.Mutex
	command *exec.Cmd
	name    string
	users   int
}

func acquireVirtualDisplay() (string, error) {
	virtualDisplay.Lock()
	defer virtualDisplay.Unlock()
	if virtualDisplay.users == 0 {
		command, name, err := startVirtualDisplay()
		if err != nil {
			return "", err
		}
		virtualDisplay.command, virtualDisplay.name = command, name
	}
	virtualDisplay.users++
	return virtualDisplay.name, nil
}

func releaseVirtualDisplay() {
	virtualDisplay.Lock()
	defer virtualDisplay.Unlock()
	virtualDisplay.users--
	if virtualDisplay.users == 0 {
		stopVirtualDisplay(virtualDisplay.command)
	}
}

// startVirtualDisplay 启动供无头 Camoufox 使用 GLX 的 Xvfb，返回进程与显示名
func startVirtualDisplay() (*exec.Cmd, string, error) {
	path, err := exec.LookPath("Xvfb")
	if err != nil {
		if command := runtimeInstallCommand(); command != "" {
			return nil, "", fmt.Errorf("没有 DISPLAY 时 Camoufox 需要 Xvfb，执行 %s 后重试: %w", command, err)
		}
		return nil, "", fmt.Errorf("没有 DISPLAY 时 Camoufox 需要 Xvfb: %w", err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, "", err
	}
	defer reader.Close()
	command := exec.Command(path, xvfbArguments...)
	command.ExtraFiles = []*os.File{writer}
	command.Env = append(os.Environ(), "__GLX_VENDOR_LIBRARY_NAME=mesa", "LIBGL_ALWAYS_SOFTWARE=1")
	stderr, err := command.StderrPipe()
	if err != nil {
		_ = writer.Close()
		return nil, "", err
	}
	err = command.Start()
	_ = writer.Close()
	if err != nil {
		return nil, "", fmt.Errorf("启动 Xvfb: %w", err)
	}
	output := &browserOutput{}
	drained := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			output.add(scanner.Text())
		}
		close(drained)
	}()
	number, err := bufio.NewReader(reader).ReadString('\n')
	if err != nil {
		<-drained
		stopVirtualDisplay(command)
		return nil, "", fmt.Errorf("Xvfb 在报告显示号前退出：%s", strings.Join(output.lines, "\n"))
	}
	return command, ":" + strings.TrimSpace(number), nil
}

func stopVirtualDisplay(command *exec.Cmd) {
	_ = command.Process.Kill()
	_ = command.Wait()
}

// browserProxy 为带账号密码的代理启动本机 SOCKS5 中转，返回浏览器使用的代理 URL
func browserProxy(value string) (*proxydial.Relay, string, error) {
	value = strings.TrimSpace(value)
	parsed, err := url.Parse(value)
	if value == "" || err != nil || parsed.User == nil {
		return nil, value, nil
	}
	relay, err := proxydial.StartRelay(parsed)
	if err != nil {
		return nil, "", err
	}
	return relay, "socks5://" + relay.Addr().String(), nil
}

func requestedLocale(config map[string]any) string {
	language, _ := config["locale:language"].(string)
	if region, _ := config["locale:region"].(string); region != "" {
		return language + "-" + region
	}
	return language
}

// chromeSystemAccess 判断该进程是否启用 WebDriver BiDi 浏览器界面层访问
// 登录窗口与 liveView 不启用；无头或带账户认证文件的 Worker 始终启用
func chromeSystemAccess(options Options) bool {
	return !options.liveView && (options.Headless || options.StorageStatePath != "")
}

// applyLaunchConfig 写入启动期附加到 CAMOU_CONFIG 的宿主对齐字段
func applyLaunchConfig(config map[string]any, hostOS string) {
	// voices:blockIfNotDefined 为 true 时语音列表只含指纹中的语音，不加入主机语音
	config["voices:blockIfNotDefined"] = true
	// 指纹未显式指定触控点数时固定为 0，避免有头模式下透传 Windows 触屏设备的真实 maxTouchPoints
	if _, ok := config["navigator.maxTouchPoints"]; !ok {
		config["navigator.maxTouchPoints"] = 0
	}
	if hostOS != "windows" {
		config["input:windowsKeyboard"] = true
		config["AudioContext:maxChannelCount"] = windowsAudioChannels
		config["AudioContext:sampleRate"] = windowsAudioSampleRate
		fonts := fontList(config["fonts"])
		config["fonts"] = slices.Concat(fonts, windowsFontAliases(fonts))
		if outer, ok := integer(config, "window.outerHeight"); ok && config["window.innerHeight"] == nil {
			config["window.innerHeight"] = outer - windowsChromeHeight
		}
	}
}

// sharedWebIsolatedProcessCount 是共用浏览器模式下同站 webIsolated 内容进程数上限，取值 4
const sharedWebIsolatedProcessCount = 4

func applyLaunchPreferences(prefs map[string]any, config map[string]any, options Options, hostOS string) {
	// intl.locale.requested 选用 Camoufox 内置语言包，界面语言与 Intl 默认区域随指纹语言
	prefs["intl.locale.requested"] = requestedLocale(config)
	// layout.css.devPixelsPerPx 同步 window.devicePixelRatio，保证 CSS matchMedia(resolution) 与 DPR 一致
	if dpr, ok := number(config["window.devicePixelRatio"]); ok && dpr > 0 {
		prefs["layout.css.devPixelsPerPx"] = strconv.FormatFloat(dpr, 'f', -1, 64)
	}
	if canShareBrowser(options) {
		// 保留 Firefox 默认跨站隔离（fission.webContentIsolationStrategy=1），同站按容器共享最多 sharedWebIsolatedProcessCount 个内容进程并按容器隔离 HSTS
		prefs["dom.ipc.processPrelaunch.enabled"] = false
		prefs["dom.ipc.processCount.webIsolated"] = sharedWebIsolatedProcessCount
		prefs["fission.camoufox.share_user_context_process"] = true
		prefs["security.hsts.isolate_by_user_context"] = true
	}
	if options.Headless && !options.liveView {
		prefs["layout.frame_rate"] = interactiveFrameRate
		// 禁用亚像素抗锯齿，WebRender 仅分配单通道字形图集而非 RGBA 图集
		prefs["gfx.webrender.enable-subpixel-aa"] = false
		// FCP 与 LCP 收口后跳过无头不可见帧缓冲的绘制，保留实时 rAF、布局、动画、Canvas2D 与 WebGL
		prefs["layout.camoufox.skip_paint"] = true
		// 跳过不可见帧缓冲的 WebRender 软件像素光栅化与滤镜着色，保留布局、命中检测、动画帧、Canvas2D 与 WebGL
		prefs["gfx.webrender.debug.small-screen"] = true
		prefs["gfx.webrender.debug.disable-opaque-pass"] = true
		prefs["gfx.webrender.debug.disable-alpha-pass"] = true
		prefs["gfx.webrender.debug.disable-text-prims"] = true
		prefs["gfx.webrender.debug.disable-gradient-prims"] = true
		prefs["gfx.webrender.debug.disable-clip-masks"] = true
		prefs["gfx.webrender.svg-filter-effects"] = false
		prefs["gfx.webrender.svg-filter-effects.also-convert-css-filters"] = false
		prefs["gfx.webrender.max-filter-ops-per-chain"] = 0
		prefs["gfx.webrender.dithering"] = false
		if hostOS == "windows" {
			// timer.maximum_firing_delay_tolerance_ms 为 0 时 Windows 定时器线程在最早的定时器到期时唤醒，界面操作中的短定时器按期触发
			prefs["timer.maximum_firing_delay_tolerance_ms"] = "0"
		}
	}
	if options.CacheDirectory != "" {
		for key, value := range cachePreferences(options.CacheDirectory) {
			prefs[key] = value
		}
	}
	if options.StorageStatePath != "" {
		if prof, err := loadAccountProfile(options.StorageStatePath); err == nil {
			applyAccountProfilePreferences(prefs, prof, options)
		}
	}
	if hostOS != "windows" {
		prefs["javascript.options.use_ucrt_math"] = true
		prefs["widget.non-native-theme.scrollbar.style"] = windowsScrollbarStyle
		prefs["ui.prefersReducedMotion"] = 0
		maps.Copy(prefs, windowsBehaviourPrefs)
		maps.Copy(prefs, windowsFontData().Prefs)
	}
	if !options.Headless {
		// webgl.allow-in-parent 为 true 时即使有头模式 GPU 进程回退（远程桌面/隔离桌面/无硬件加速）仍保留 WebGL 上下文与伪造显卡参数
		prefs["webgl.allow-in-parent"] = true
		if !options.liveView && hostOS == "windows" {
			// 禁用 Windows 窗口遮挡追踪对后台窗口刷新驱动的降频
			prefs["widget.windows.window_occlusion_tracking.enabled"] = false
		}
	}
	if hostOS == "darwin" {
		// gfx.font_loader.delay 为 0 时 Firefox 同步加载本地化与带字重的字体族名
		prefs["gfx.font_loader.delay"] = 0
		// ui.key.accelKey 为 17 时快捷键修饰键与 Windows 指纹一致为 Control
		prefs["ui.key.accelKey"] = 17
		if !options.Headless {
			// layers.gpu-process.enabled 为 false 时由注册了随包字体的主进程绘制窗口
			prefs["layers.gpu-process.enabled"] = false
		}
	}
}

func firefoxPreferences(proxyValue, bypass string) (map[string]any, error) {
	prefs := map[string]any{
		"remote.active-protocols": 1,
		// remote.prefs.recommended 为 false 时禁止 WebDriver BiDi 自动注入测试偏好
		"remote.prefs.recommended": false,
		// 切换标签页后立即完成 AsyncTabSwitcher 状态收尾，避免已关闭的 renderLayers 被异步翻回 true
		"browser.tabs.remote.unloadDelayMs": 0,
		"devtools.chrome.enabled":           false,
		"devtools.debugger.remote-enabled":  false,
		"browser.shell.checkDefaultBrowser": false,
		// Camoufox 159 默认打开 about:home（特权进程），WebDriver BiDi script.addPreloadScript 拒绝特权上下文
		"browser.startup.page":     0,
		"browser.startup.homepage": "about:blank",
		"webgl.force-enabled":      true,
		// gfx.blacklist.webgpu 为 4 时阻止 WebGPU 暴露宿主真实 GPU，避免与伪造 WebGL 显卡冲突
		"gfx.blacklist.webgpu": 4,
		// 恢复真实 Firefox 默认的跨站隔离、BFCache 与输入/脚本安全门限，关闭 Juggler 遗留的测试开关与 window.dump
		"fission.webContentIsolationStrategy":      1,
		"browser.sessionhistory.max_total_viewers": -1,
		"fission.bfcacheInParent":                  true,
		// 关闭内存缓存以降低常驻占用，由账户磁盘缓存与 BFCache 承接
		"browser.cache.memory.enable":                  false,
		"browser.dom.window.dump.enabled":              false,
		"focusmanager.testmode":                        false,
		"geo.provider.testing":                         false,
		"dom.max_script_run_time":                      10,
		"dom.input_events.security.minNumTicks":        3,
		"dom.input_events.security.minTimeElapsedInMS": 100,
		// extensions.webextensions.remote 为 false 时内置扩展在主进程运行，不单独启动扩展进程
		"extensions.webextensions.remote": false,
		// network.process.enabled 为 false 时网络在主进程运行，不单独启动 socket 进程
		"network.process.enabled": false,
		// network.http.http2.ping-threshold 对齐真实 Firefox 默认 58 秒
		"network.http.http2.ping-threshold": 58,
		// media.utility-process.enabled 为 false 时不单独启动媒体 utility 进程
		"media.utility-process.enabled": false,
		// 限制 SpiderMonkey 新生代上限（KB）
		"javascript.options.mem.nursery.max_kb": 4096,
		// gfx.webrender.max-shared-surface-size 为 WebRender 共享渲染目标的边长上限
		"gfx.webrender.max-shared-surface-size": 512,
		// media.sanity-test.disabled 为 true 时全新 profile 启动跳过图形自检窗口
		"media.sanity-test.disabled": true,
		// browser.opaqueResponseBlocking.javascriptValidator 为 false 时不单独启动校验不透明响应的 JS 校验 utility 进程
		"browser.opaqueResponseBlocking.javascriptValidator": false,
		// media.gmp-manager.updateEnabled 为 false 时关闭 GMP 插件自动更新，避免后台请求 aus5 并重复下载 OpenH264 与 Widevine 插件
		"media.gmp-manager.updateEnabled": false,
		// 禁止 TabUnloader 在低内存下卸载多标签页 Worker 中的后台 AI Studio 标签页
		"browser.tabs.unloadOnLowMemory": false,
		// browser.privateWindowSeparation.enabled 为 false 时禁止无头临时 profile 在 Windows 开始菜单写入各语言隐私浏览快捷方式
		"browser.privateWindowSeparation.enabled": false,
		// browser.shell.customIcon.enabled 为 false 时禁止 CustomIconManager 在 Windows 开始菜单生成用户级快捷方式
		"browser.shell.customIcon.enabled": false,
		// browser.taskbar.lists.enabled 为 false 时禁止无头 Worker 向 Windows CustomDestinations 写入跳转列表与图标缓存
		"browser.taskbar.lists.enabled": false,
		// browser.startup.preXulSkeletonUI 为 false 时禁止向宿主注册表与 LocalAppData 写入骨架屏状态与锁文件
		"browser.startup.preXulSkeletonUI": false,
		// 禁止向 HKCU\Software\Classes 注册 CamoufoxPortableToast 与 COM 激活器
		"alerts.useSystemBackend.windows.notificationserver.enabled": false,
		// 禁止随宿主机网卡或 VPN 抖动把浏览器切入离线模式
		"network.manage-offline-status": false,
	}
	proxyValue = strings.TrimSpace(proxyValue)
	if proxyValue == "" {
		return prefs, nil
	}
	parsed, err := url.Parse(proxyValue)
	if err != nil || parsed.Hostname() == "" {
		return nil, fmt.Errorf("Camoufox 代理 URL 无效")
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("Camoufox 原生代理暂不接受账号密码")
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil || port <= 0 {
		return nil, fmt.Errorf("Camoufox 代理缺少有效端口")
	}
	prefs["network.proxy.type"] = 1
	prefs["network.proxy.no_proxies_on"] = bypass
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
		prefs["network.proxy.http"] = parsed.Hostname()
		prefs["network.proxy.http_port"] = port
		prefs["network.proxy.ssl"] = parsed.Hostname()
		prefs["network.proxy.ssl_port"] = port
		prefs["network.proxy.share_proxy_settings"] = true
	case "socks4", "socks5":
		prefs["network.proxy.socks"] = parsed.Hostname()
		prefs["network.proxy.socks_port"] = port
		if strings.EqualFold(parsed.Scheme, "socks5") {
			prefs["network.proxy.socks_version"] = 5
			prefs["network.proxy.socks_remote_dns"] = true
		} else {
			prefs["network.proxy.socks_version"] = 4
		}
	default:
		return nil, fmt.Errorf("Camoufox 代理协议必须是 http、https、socks4 或 socks5")
	}
	return prefs, nil
}

func writeUserJS(profile string, prefs map[string]any) error {
	keys := make([]string, 0, len(prefs))
	for key := range prefs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var builder strings.Builder
	for _, key := range keys {
		value, err := firefoxPrefLiteral(prefs[key])
		if err != nil {
			return fmt.Errorf("Firefox pref %s: %w", key, err)
		}
		builder.WriteString("user_pref(")
		builder.WriteString(strconv.Quote(key))
		builder.WriteString(", ")
		builder.WriteString(value)
		builder.WriteString(");\n")
	}
	if err := os.WriteFile(filepath.Join(profile, "user.js"), []byte(builder.String()), 0o600); err != nil {
		return fmt.Errorf("写入 Camoufox profile: %w", err)
	}
	return nil
}

func firefoxPrefLiteral(value any) (string, error) {
	switch typed := value.(type) {
	case string:
		return strconv.Quote(typed), nil
	case bool:
		return strconv.FormatBool(typed), nil
	case int:
		return strconv.Itoa(typed), nil
	default:
		return "", fmt.Errorf("不支持 %T", value)
	}
}
