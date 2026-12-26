package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/i18n"
	"github.com/Mag1cFall/AIStudio2API/internal/promptdb"
	"github.com/Mag1cFall/AIStudio2API/internal/requestdb"
	"github.com/Mag1cFall/AIStudio2API/internal/setup"
	"github.com/Mag1cFall/AIStudio2API/internal/statedb"
	"github.com/Mag1cFall/AIStudio2API/internal/webui"
	"github.com/klauspost/compress/gzhttp"
	kpgzip "github.com/klauspost/compress/gzip"
)

// commandOptions 保存只影响本次启动的命令行选项
type commandOptions struct {
	openUI    bool
	overrides dataConfigOverrides
}

// Run 执行程序入口并返回退出码；初始化日志输出、运行命令并在在线更新完成后重启进程
func Run(args []string) int {
	if err := prepareShell(args); err != nil {
		fmt.Fprintln(i18n.Stderr, "AIStudio2API 启动失败:", err)
		return 1
	}
	logs := &logOutput{dir: filepath.Join("runtime", "logs")}
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	executable, executableErr := os.Executable()
	restart, err := runCommand(args, logs, executable)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		slog.Error("AIStudio2API 启动失败", "error", err)
		return 1
	}
	if restart {
		if err := errors.Join(executableErr, relaunch(executable, args)); err != nil {
			slog.Error("AIStudio2API 重新启动失败", "error", err)
			return 1
		}
	}
	return 0
}

// runCommand 分派首次配置与默认服务，返回值 restart 表示在线更新后需要重新启动
func runCommand(args []string, logs *logOutput, executable string) (restart bool, err error) {
	cfg, err := config.Load(".env")
	if err != nil {
		return false, err
	}
	if err := logs.set(cfg.LogFile, cfg.LogMaxTotalMB); err != nil {
		return false, err
	}
	defer logs.set(false, 0)
	for _, invalid := range cfg.Invalid {
		slog.Warn("配置项取值无效，按默认值启动", "key", invalid.Key, "value", invalid.Value, "reason", invalid.Reason)
	}
	signals, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(signals)
	defer cancel()

	if len(args) != 0 && args[0] == "setup" {
		return false, setup.Run(ctx, cfg, args[1:], systemProxy)
	}
	options, err := parseFlags(args, &cfg)
	if err != nil {
		return false, err
	}
	var serviceErr error
	stopped := make(chan struct{})
	var urgentShutdown atomic.Bool
	serviceCtx := context.WithValue(ctx, urgentShutdownKey{}, &urgentShutdown)
	// stopService 结束生成服务并等待它退出；urgent 为 true 时用于系统关机/注销，限制总等待约 2 秒
	stopService := func(urgent bool) {
		if urgent {
			urgentShutdown.Store(true)
		}
		cancel()
		if urgent {
			select {
			case <-stopped:
			case <-time.After(urgentShutdownBudget):
			}
			return
		}
		<-stopped
	}
	shell := newShell(options.openUI, cfg.HideDockIcon, stopService)
	ready := make(chan serviceReady, 1)
	shellCtx, stopShell := context.WithCancel(ctx)
	defer stopShell()
	var restarting atomic.Bool
	go func() {
		started, err := runService(serviceCtx, cancel, cfg, options, logs, executable, &restarting, ready, shell.pickPath())
		serviceErr = err
		close(stopped)
		if started {
			stopShell()
		}
	}()
	shellErr := shell.run(shellCtx, func() (serviceReady, error) {
		select {
		case service := <-ready:
			return service, service.err
		case <-shellCtx.Done():
			return serviceReady{}, shellCtx.Err()
		}
	})
	stopService(false)
	if errors.Is(serviceErr, context.Canceled) {
		serviceErr = nil
	}
	return restarting.Load(), errors.Join(serviceErr, shellErr)
}

// serviceReady 为管理服务的启动结果：管理页面地址与服务日志，或启动失败的原因
type serviceReady struct {
	url string
	log func(level, message string, attrs ...any)
	err error
}

// runService 并行装配运行时与三个本地库后启动管理监听
// 就绪或启动失败时向 ready 发送一次结果，started 表示服务曾经就绪
func runService(ctx context.Context, cancel func(), cfg config.Config, options commandOptions, logs *logOutput, executable string, restarting *atomic.Bool, ready chan<- serviceReady, pickPath func(start string) (string, error)) (started bool, err error) {
	defer func() {
		if !started && err != nil {
			ready <- serviceReady{err: err}
		}
	}()
	var (
		manager    *runtimeManager
		managerErr error
		managerPtr atomic.Pointer[runtimeManager]
		ledger     *requestdb.Store
		prompts    *promptdb.Store
		states     *statedb.Store
		ledgerErr  error
		promptErr  error
		stateErr   error
		initGroup  sync.WaitGroup
	)
	earlyLog := func(level, message string, attrs ...any) {
		if m := managerPtr.Load(); m != nil {
			m.requests.log("service", level, message, attrs...)
			return
		}
		slog.Warn(message, attrs...)
	}
	initGroup.Go(func() {
		manager, managerErr = newRuntimeManager(ctx, ".env", cfg, options.overrides)
		if manager != nil {
			managerPtr.Store(manager)
		}
	})
	initGroup.Go(func() {
		ledger, ledgerErr = requestdb.Open(filepath.Join("runtime", "requests.db"), earlyLog)
	})
	initGroup.Go(func() {
		prompts, promptErr = promptdb.Open(filepath.Join("runtime", "prompts.db"))
	})
	initGroup.Go(func() {
		states, stateErr = statedb.Open(filepath.Join("runtime", "states.db"), earlyLog)
	})
	initGroup.Wait()
	closeDBs := func() error {
		var errs []error
		if ledger != nil {
			errs = append(errs, ledger.Close())
		}
		if prompts != nil {
			errs = append(errs, prompts.Close())
		}
		if states != nil {
			errs = append(errs, states.Close())
		}
		return errors.Join(errs...)
	}
	if managerErr != nil {
		return false, errors.Join(managerErr, closeDBs())
	}
	defer manager.requests.close()
	logService := func(level, message string, attrs ...any) {
		manager.requests.log("service", level, message, attrs...)
	}
	if ledgerErr != nil {
		return false, errors.Join(fmt.Errorf("打开请求账本: %w", ledgerErr), manager.Close(), closeDBs())
	}
	if promptErr != nil {
		return false, errors.Join(fmt.Errorf("打开对话库: %w", promptErr), manager.Close(), closeDBs())
	}
	if stateErr != nil {
		return false, errors.Join(fmt.Errorf("打开续接状态库: %w", stateErr), manager.Close(), closeDBs())
	}
	ledger.SetBodyCapture(cfg.RequestBodyLog)
	manager.ledger = ledger
	manager.seedAccountUsage(ctx, manager.current)
	manager.prompts = prompts
	manager.states = states
	manager.logs = logs
	updater := newSelfUpdater(buildVersion(), executable, manager.egressProxy, manager.requests, updateRestart(cancel, restarting, logService))
	manager.pickPath = pickPath
	started, err = runServer(ctx, cfg, manager, updater, func(address string) {
		ready <- serviceReady{url: address, log: logService}
		go func() {
			if err := removeReplacedExecutables(executable); err != nil {
				logService("WARN", "删除在线更新留下的旧版本失败", "error", err)
			}
		}()
		removeLegacyRuntimeArtifactsAsync("runtime", cfg.AuthStates, logService)
		go func() {
			if err := manager.seedFirstEvents(ctx); err != nil && ctx.Err() == nil {
				logService("WARN", "读取近期首事件样本失败", "error", err)
			}
		}()
		go reclaimFreePages(ctx, logService, prompts, states)
	})
	if started {
		cancel()
	}
	if isUrgentShutdown(ctx) {
		// 系统关机/注销时先刷新并关闭三个本地库，再在剩余短时限内关闭 Worker 与浏览器
		dbErr := errors.Join(ledger.Close(), prompts.Close(), states.Close())
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- manager.Close()
		}()
		select {
		case closeErr := <-closeDone:
			return started, errors.Join(err, dbErr, closeErr)
		case <-time.After(urgentCloseWorkersBudget):
			return started, errors.Join(err, dbErr)
		}
	}
	return started, errors.Join(err, manager.Close(), ledger.Close(), prompts.Close(), states.Close())
}

type urgentShutdownKey struct{}

// 系统关机/注销时的退出时限分配：总预算 2s 内优先完成 HTTP 收尾（400ms）与本地库落盘，
// 剩余 1400ms 用于关闭 Worker 与浏览器进程
const (
	urgentShutdownBudget     = 2 * time.Second
	urgentHTTPDrainBudget    = 400 * time.Millisecond
	urgentCloseWorkersBudget = 1400 * time.Millisecond
)

func isUrgentShutdown(ctx context.Context) bool {
	flag, _ := ctx.Value(urgentShutdownKey{}).(*atomic.Bool)
	return flag != nil && flag.Load()
}

// reclaimFreePages 在服务就绪后把各本地库的空闲页交还文件系统
func reclaimFreePages(ctx context.Context, log func(level, message string, attrs ...any), stores ...interface{ Reclaim(context.Context) error }) {
	for _, store := range stores {
		if err := store.Reclaim(ctx); err != nil && ctx.Err() == nil {
			log("WARN", "交还本地库空闲页失败", "error", err)
		}
	}
}

// parseFlags 使用命令行参数覆盖本次启动配置
func parseFlags(args []string, cfg *config.Config) (commandOptions, error) {
	flags := flag.NewFlagSet("aistudio2api", flag.ContinueOnError)
	var usageTranslated bool
	flags.Usage = func() {
		if !usageTranslated {
			usageTranslated = true
			flags.VisitAll(func(item *flag.Flag) { item.Usage = i18n.Translate(i18n.Console, item.Usage) })
		}
		fmt.Fprintln(flags.Output(), "首次配置: aistudio2api setup")
		fmt.Fprintln(flags.Output(), "日常启动: aistudio2api [参数]")
		flags.PrintDefaults()
	}
	authStates := flags.String("auth", cfg.AuthStates, "账户状态文件、目录或逗号分隔的多个路径")
	listenAddr := flags.String("listen", cfg.ListenAddr, "服务监听地址")
	proxy := flags.String("proxy", cfg.Proxy, "本次启动使用的 HTTP、HTTPS 或 SOCKS5 代理")
	openUI := flags.Bool("open-ui", len(args) == 0, "启动后打开管理界面")
	flags.SetOutput(i18n.Stderr)
	if err := flags.Parse(args); err != nil {
		return commandOptions{}, err
	}
	if flags.NArg() != 0 {
		return commandOptions{}, fmt.Errorf("未知参数 %q", flags.Arg(0))
	}

	cfg.AuthStates = strings.TrimSpace(*authStates)
	cfg.ListenAddr = strings.TrimSpace(*listenAddr)
	cfg.Proxy = strings.TrimSpace(*proxy)
	if err := cfg.Validate(); err != nil {
		return commandOptions{}, err
	}
	options := commandOptions{openUI: *openUI}
	flags.Visit(func(value *flag.Flag) {
		switch value.Name {
		case "auth":
			override := cfg.AuthStates
			options.overrides.authStates = &override
		case "proxy":
			override := cfg.Proxy
			options.overrides.proxy = &override
		}
	})
	return options, nil
}

// mediaLimit 是 runtime/media 目录的总字节上限（1 GiB）
const mediaLimit = 1 << 30

// runServer 管理 HTTP 监听，就绪后以管理页面地址调用 onReady，运行到 ctx 结束或监听出错；started 表示监听曾经就绪
func runServer(ctx context.Context, cfg config.Config, manager *runtimeManager, updater api.UpdateService, onReady func(address string)) (started bool, err error) {
	startedAt := time.Now()
	stage := api.LogStage{Name: "管理服务启动", Step: 1, Steps: 2}
	manager.requests.logStage("service", "INFO", stage, "管理监听启动", "addr", cfg.ListenAddr)
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if errors.Is(err, portReserved) {
		var address string
		listener, address, err = listenAfter(cfg.ListenAddr)
		if err == nil {
			manager.reservedListenAddr, manager.activeManagement.ListenAddr = cfg.ListenAddr, address
			manager.requests.logStage("service", "WARN", api.LogStage{Name: stage.Name}, "监听端口被 Windows 保留，改用其后第一个可用端口", "configured_addr", cfg.ListenAddr, "addr", address)
		}
	}
	if err != nil {
		return false, fmt.Errorf("监听 %s: %w", cfg.ListenAddr, err)
	}
	stage.Step = 2
	manager.requests.logStage("service", "INFO", stage, "预览监听启动", "addr", cfg.PreviewListenAddr)
	previewListener, err := net.Listen("tcp", cfg.PreviewListenAddr)
	if err != nil {
		host, _, _ := net.SplitHostPort(cfg.PreviewListenAddr)
		previewListener, err = net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			listener.Close()
			return false, fmt.Errorf("监听 %s: %w", cfg.PreviewListenAddr, err)
		}
		manager.requests.logStage("service", "WARN", api.LogStage{Name: stage.Name}, "预览端口不可用，改用空闲端口", "configured_addr", cfg.PreviewListenAddr, "addr", previewListener.Addr())
	}
	manager.previewAddress = previewListener.Addr().String()
	manager.settings.Store(requestSettingsOf(manager.currentConfig()))
	apiHandler := api.NewHandler(manager, api.Config{
		APIKeys: manager.currentAPIKey, APIKeyState: manager.currentAPIKeyState, Admin: manager, Ledger: manager.ledger, Prompts: manager.prompts, Updates: updater,
		AdminAuthEnabled: cfg.AdminAuthEnabled, AdminUsername: cfg.AdminUsername, AdminPassword: cfg.AdminPassword,
		AdminSessionPath: filepath.Join("runtime", "admin-sessions.json"),
		MediaDir:         filepath.Join("runtime", "media"), MediaLimit: mediaLimit, MediaLinks: manager.mediaLinks,
		ResponseModes: manager.responseModes, WaitLaunch: manager.WaitLaunch,
		SearchSettings: manager.searchSettings, FileSharing: manager.fileSharing, EgressProxy: manager.egressProxy, States: manager.states,
		PickPath: manager.pickPath, VoicesDir: filepath.Join("runtime", "voices"),
	})
	reqCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	baseContext := func(net.Listener) context.Context { return reqCtx }
	server := &http.Server{
		Handler:           rootHandler(apiHandler),
		BaseContext:       baseContext,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	previewServer := &http.Server{
		Handler:           webui.PreviewHandler(),
		BaseContext:       baseContext,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	serveError := make(chan error, 2)
	go func() {
		serveError <- server.Serve(listener)
	}()
	go func() {
		serveError <- previewServer.Serve(previewListener)
	}()

	address := "http://" + browserAddress(listener.Addr().String())
	manager.requests.logStage("service", "INFO", api.LogStage{Name: stage.Name, State: "completed"}, "管理服务就绪", "addr", address, "duration", time.Since(startedAt))
	onReady(address)
	if cfg.AutoStart {
		go autoStartService(ctx, manager)
	}

	var serveErr error
	received := 0
	select {
	case serveErr = <-serveError:
		received++
	case <-ctx.Done():
	}
	shutdownTimeout := 10 * time.Second
	if isUrgentShutdown(ctx) {
		cancelRequests()
		shutdownTimeout = urgentHTTPDrainBudget
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	for _, current := range []*http.Server{server, previewServer} {
		if err := current.Shutdown(shutdownCtx); err != nil {
			current.Close()
			slog.Warn("监听关闭超时，断开剩余连接", "error", err)
		}
	}
	for ; received < cap(serveError); received++ {
		if err := <-serveError; serveErr == nil || errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = err
		}
	}
	if serveErr == nil || errors.Is(serveErr, http.ErrServerClosed) {
		return true, nil
	}
	return true, serveErr
}

// portReserved 是 Windows 拒绝监听系统保留端口（Hyper-V、WSL2、Docker 的 WinNAT 保留端口段）时返回的 WSAEACCES
const portReserved = syscall.Errno(10013)

// listenAfter 从 address 的下一个端口起依次监听，跳过同样被保留或被占用的端口，返回第一个监听成功的地址
func listenAfter(address string) (net.Listener, string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, "", err
	}
	first, err := strconv.Atoi(port)
	if err != nil {
		return nil, "", err
	}
	for next := first + 1; next <= 65535; next++ {
		candidate := net.JoinHostPort(host, strconv.Itoa(next))
		if listener, err := net.Listen("tcp", candidate); err == nil {
			return listener, candidate, nil
		}
	}
	return nil, "", fmt.Errorf("%s 之后没有可监听的端口", address)
}

// autoStartService 在管理服务就绪后按配置自动启动生成服务
// 账户或配置类错误（adminOperationError）立即停止，其余失败以 5s 起倍增至 prewarmRetryLimit 重试，直到手动启停
func autoStartService(ctx context.Context, manager *runtimeManager) {
	ctx = manager.autoStartContext(ctx)
	manager.requests.log("service", "INFO", "自动启动生成服务")
	for delay := 5 * time.Second; ; delay = min(2*delay, prewarmRetryLimit) {
		_, err := manager.startService(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		var operation *adminOperationError
		if errors.As(err, &operation) {
			manager.requests.log("service", "ERROR", "自动启动生成服务失败", "error", err)
			return
		}
		manager.requests.log("service", "ERROR", "自动启动生成服务失败", "retry_in", delay, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// rootHandler 将公开 API 与内嵌管理端挂载到同一服务
func rootHandler(apiHandler http.Handler) http.Handler {
	root := http.NewServeMux()
	root.Handle("/health", apiHandler)
	root.Handle("/api/", compressAdmin(apiHandler))
	root.Handle("/v1/", apiHandler)
	root.Handle("/v1beta/", apiHandler)
	root.Handle("/ws/", apiHandler)
	root.Handle("/upload/", apiHandler)
	root.Handle("/media/", apiHandler)
	root.Handle("/", webui.Handler())
	return securityHeaders(cleanLivePath(root))
}

// cleanLivePath 去除 //ws/ 路径开头的双斜杠（见 docs/protocol.md「标准 Live 端点」）
// 官方 SDK 以带尾斜杠的基础地址拼接会产生此路径，ServeMux 重定向会导致 WebSocket 客户端握手失败
func cleanLivePath(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "//ws/") {
			r.URL.Path, r.URL.RawPath = r.URL.Path[1:], ""
		}
		next.ServeHTTP(w, r)
	})
}

// compressAdmin 以无状态 gzip 压缩管理接口发给接受 gzip 的客户端的 JSON、CSV 与事件流响应，媒体流原样输出以支持 Range
func compressAdmin(next http.Handler) http.Handler {
	wrap, err := gzhttp.NewWrapper(
		gzhttp.ContentTypes([]string{"application/json", "text/csv", "text/event-stream"}),
		gzhttp.CompressionLevel(kpgzip.StatelessCompression),
		gzhttp.EnableZstd(false),
	)
	if err != nil {
		panic(err)
	}
	compressed := wrap(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/prompts/media/") {
			next.ServeHTTP(w, r)
			return
		}
		compressed.ServeHTTP(w, r)
	})
}

// securityHeaders 禁止页面被其他站点嵌入并关闭 MIME 嗅探与 Referer
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("X-Frame-Options", "DENY")
		header.Set("Content-Security-Policy", "frame-ancestors 'none'")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// browserAddress 将通配监听地址转换为本机可访问地址
func browserAddress(address string) string {
	host, port, _ := net.SplitHostPort(address)
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}
