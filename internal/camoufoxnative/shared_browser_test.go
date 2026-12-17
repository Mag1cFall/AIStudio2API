package camoufoxnative

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestSharedBrowserHeadedPreferencesAndCacheIsolation 核对有头共用浏览器的准入、首选项拆分、无头/有头独立缓存锁与稳定容器号共用
func TestSharedBrowserHeadedPreferencesAndCacheIsolation(t *testing.T) {
	root := t.TempDir()
	storage := filepath.Join(root, "acct-a", "storage-state.json")

	if !canShareBrowser(Options{SharedBrowser: true, Headless: true, StorageStatePath: storage}) {
		t.Fatal("无头共用模式应允许共享浏览器")
	}
	if !canShareBrowser(Options{SharedBrowser: true, Headless: false, StorageStatePath: storage}) {
		t.Fatal("有头共用模式应允许共享浏览器")
	}
	if canShareBrowser(Options{SharedBrowser: true, Headless: false, liveView: true, StorageStatePath: storage}) {
		t.Fatal("liveView 不得进入共享浏览器")
	}
	if canShareBrowser(Options{SharedBrowser: true, Headless: false}) {
		t.Fatal("缺少 StorageStatePath 时不得进入共享浏览器")
	}

	prefs, err := firefoxPreferences("", "")
	if err != nil {
		t.Fatal(err)
	}
	applyLaunchPreferences(prefs, map[string]any{"locale:language": "en", "locale:region": "US"}, Options{
		Headless:         false,
		SharedBrowser:    true,
		StorageStatePath: storage,
	}, "windows")
	for _, key := range []string{"fission.camoufox.share_user_context_process", "security.hsts.isolate_by_user_context"} {
		if prefs[key] != true {
			t.Fatalf("有头共用缺少必需偏好 %s=%v", key, prefs[key])
		}
	}
	if prefs["dom.ipc.processPrelaunch.enabled"] != false {
		t.Fatalf("有头共用 dom.ipc.processPrelaunch.enabled=%v, want false", prefs["dom.ipc.processPrelaunch.enabled"])
	}
	if prefs["dom.ipc.processCount.webIsolated"] != sharedWebIsolatedProcessCount {
		t.Fatalf("有头共用 dom.ipc.processCount.webIsolated=%v, want %d", prefs["dom.ipc.processCount.webIsolated"], sharedWebIsolatedProcessCount)
	}
	if prefs["widget.windows.window_occlusion_tracking.enabled"] != false {
		t.Fatalf("Windows 有头模式 widget.windows.window_occlusion_tracking.enabled=%v, want false", prefs["widget.windows.window_occlusion_tracking.enabled"])
	}
	for _, forbidden := range []string{"layout.camoufox.skip_paint", "layout.frame_rate", "gfx.webrender.debug.disable-opaque-pass"} {
		if _, exists := prefs[forbidden]; exists {
			t.Fatalf("有头共用不得写入无头跳过绘制偏好 %s=%v", forbidden, prefs[forbidden])
		}
	}

	ctx := context.Background()
	headlessDir, headlessLock, err := acquireSharedHostCacheLock(ctx, root, true)
	if err != nil {
		t.Fatalf("acquire headless shared lock: %v", err)
	}
	defer func() { _ = releaseAccountCache(headlessLock) }()

	headedDir, headedLock, err := acquireSharedHostCacheLock(ctx, root, false)
	if err != nil {
		t.Fatalf("acquire headed shared lock while headless held: %v", err)
	}
	defer func() { _ = releaseAccountCache(headedLock) }()

	if headlessDir == headedDir {
		t.Fatalf("无头与有头共享缓存目录应分离，got %q", headlessDir)
	}

	hostHeadless := &browserHost{key: sharedHostKey{accountsRoot: root, headless: true}, cacheDir: headlessDir}
	hostHeaded := &browserHost{key: sharedHostKey{accountsRoot: root, headless: false}, cacheDir: headedDir}
	acctCache := filepath.Join(root, "acct-a", "camoufox-cache")
	id1, _, err := hostHeadless.allocateStableUserContextID(acctCache)
	if err != nil {
		t.Fatalf("allocate headless ucid: %v", err)
	}
	id2, _, err := hostHeaded.allocateStableUserContextID(acctCache)
	if err != nil {
		t.Fatalf("allocate headed ucid: %v", err)
	}
	if id1 != id2 {
		t.Fatalf("同一账户在无头与有头共享宿主应复用同一稳定容器号: headless=%d headed=%d", id1, id2)
	}
}

// TestSharedBoostFramesDoesNotHoldGlobalLockDuringIPC 验证共享宿主提帧与降帧不在持 host.frameMu 期间执行 BiDi IPC，
// 一个账户降帧 IPC 阻塞时另一账户提帧不受阻且序号单调递增
func TestSharedBoostFramesDoesNotHoldGlobalLockDuringIPC(t *testing.T) {
	upgrader := websocket.Upgrader{}
	unboostStarted := make(chan struct{}, 1)
	releaseUnboost := make(chan struct{})
	var mu sync.Mutex
	var evalExprs []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		var writeMu sync.Mutex
		sendOK := func(id any) {
			writeMu.Lock()
			defer writeMu.Unlock()
			_ = conn.WriteJSON(map[string]any{"id": id, "type": "success", "result": map[string]any{"result": map[string]any{"type": "undefined"}}})
		}
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID     any            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(raw, &req) != nil {
				continue
			}
			expr, _ := req.Params["expression"].(string)
			mu.Lock()
			evalExprs = append(evalExprs, expr)
			mu.Unlock()
			if strings.Contains(expr, `raf_div_10", "60"`) {
				go func(id any) {
					select {
					case unboostStarted <- struct{}{}:
					default:
					}
					<-releaseUnboost
					sendOK(id)
				}(req.ID)
				continue
			}
			sendOK(req.ID)
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial mock bidi: %v", err)
	}
	defer func() { _ = conn.Close() }()

	client := newBiDiClient(conn, nil)
	host := &browserHost{
		client:      client,
		chromeCtxID: "chrome-host",
		idleDivisor: 60,
	}
	workerA := &Worker{
		host:          host,
		client:        client,
		options:       Options{Headless: true, SharedBrowser: true},
		profile:       AccountProfile{FrameRate: 60},
		userContextID: 10,
		contextID:     "ctx-a",
		chromeCtxID:   "chrome-a",
	}
	workerB := &Worker{
		host:          host,
		client:        client,
		options:       Options{Headless: true, SharedBrowser: true},
		profile:       AccountProfile{FrameRate: 60},
		userContextID: 11,
		contextID:     "ctx-b",
		chromeCtxID:   "chrome-b",
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	unboostA, err := workerA.boostFrames(ctx)
	if err != nil {
		t.Fatalf("workerA boostFrames: %v", err)
	}

	unboostDone := make(chan struct{})
	go func() {
		defer close(unboostDone)
		unboostA()
	}()

	select {
	case <-unboostStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("workerA unboost IPC 未发出")
	}

	// workerA 降帧 IPC 阻塞期间，host.frameMu 必须已释放，workerB 提帧立即完成
	if !host.frameMu.TryLock() {
		t.Fatal("workerA 降帧 IPC 期间仍持有全局 host.frameMu")
	}
	host.frameMu.Unlock()

	boostBDone := make(chan error, 1)
	var unboostB func()
	go func() {
		var bErr error
		unboostB, bErr = workerB.boostFrames(ctx)
		boostBDone <- bErr
	}()

	select {
	case bErr := <-boostBDone:
		if bErr != nil {
			t.Fatalf("workerB boostFrames 失败: %v", bErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("workerB boostFrames 被 workerA 降帧 IPC 阻塞")
	}

	close(releaseUnboost)
	<-unboostDone
	unboostB()

	mu.Lock()
	defer mu.Unlock()
	if len(evalExprs) < 4 {
		t.Fatalf("预期至少 4 次帧率状态 IPC，实际 %d", len(evalExprs))
	}
	// 验证 workerA 降帧使用 globalSeq=2，workerB 随后提帧使用 globalSeq=3
	if !strings.Contains(evalExprs[1], "if (2 > st.globalSeq)") {
		t.Fatalf("workerA 降帧缺少单调 globalSeq=2 保护: %s", evalExprs[1])
	}
	if !strings.Contains(evalExprs[2], "if (3 > st.globalSeq)") {
		t.Fatalf("workerB 提帧缺少单调 globalSeq=3 保护: %s", evalExprs[2])
	}
}

// TestSharedBoostFramesMonotonicSeqAcrossWorkerReplacement 验证同一容器回收并新建 Worker 后，
// 帧率与图层切换序号沿宿主按容器单调递增，不被浏览器主进程缓存的旧高序号当成过期丢弃
func TestSharedBoostFramesMonotonicSeqAcrossWorkerReplacement(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var mu sync.Mutex
	var evalExprs []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req struct {
				ID     any            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(raw, &req) != nil {
				continue
			}
			if expr, _ := req.Params["expression"].(string); expr != "" {
				mu.Lock()
				evalExprs = append(evalExprs, expr)
				mu.Unlock()
			}
			_ = conn.WriteJSON(map[string]any{"id": req.ID, "type": "success", "result": map[string]any{"result": map[string]any{"type": "undefined"}}})
		}
	}))
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial mock bidi: %v", err)
	}
	defer func() { _ = conn.Close() }()

	client := newBiDiClient(conn, nil)
	host := &browserHost{
		client:      client,
		chromeCtxID: "chrome-host",
		idleDivisor: 60,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 旧 Worker 在容器 ucid=10 执行两轮提帧与降帧（序号推进至 4）
	workerOld := &Worker{
		host:          host,
		client:        client,
		options:       Options{Headless: true, SharedBrowser: true},
		profile:       AccountProfile{FrameRate: 60},
		userContextID: 10,
		contextID:     "ctx-old",
		chromeCtxID:   "chrome-old",
	}
	for range 2 {
		unboost, err := workerOld.boostFrames(ctx)
		if err != nil {
			t.Fatalf("workerOld boostFrames: %v", err)
		}
		unboost()
	}

	// 同容器 ucid=10 回收后在同一宿主新建 Worker，首轮提帧与降帧序号必须严格大于旧 Worker 的最高序号 4
	workerNew := &Worker{
		host:          host,
		client:        client,
		options:       Options{Headless: true, SharedBrowser: true},
		profile:       AccountProfile{FrameRate: 60},
		userContextID: 10,
		contextID:     "ctx-new",
		chromeCtxID:   "chrome-new",
	}
	unboostNew, err := workerNew.boostFrames(ctx)
	if err != nil {
		t.Fatalf("workerNew boostFrames: %v", err)
	}
	unboostNew()

	mu.Lock()
	defer mu.Unlock()
	if len(evalExprs) != 6 {
		t.Fatalf("预期 6 次帧率状态 IPC，实际 %d", len(evalExprs))
	}
	if !strings.Contains(evalExprs[4], "if (5 > (st.workers.get(10) || 0))") {
		t.Fatalf("新 Worker 首轮提帧序号未延续宿主容器序号（应为 5）: %s", evalExprs[4])
	}
	if !strings.Contains(evalExprs[5], "if (6 > (st.workers.get(10) || 0))") {
		t.Fatalf("新 Worker 首轮降帧序号未延续宿主容器序号（应为 6）: %s", evalExprs[5])
	}
}
