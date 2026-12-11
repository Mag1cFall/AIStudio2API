package camoufoxnative

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
)

// TestClassicHeadlessPreferencesMatchV0319PlusSkipPaint 锁住默认经典无头路径（SharedBrowser=false, Headless=true）的启动首选项集合：
// 期望值全部按字面值取自 git show v0.3.19:internal/camoufoxnative/launcher.go、worker.go 与 windows_fonts.json，
// 不引用当前代码中的变量表，仅允许额外包含 0.4.0 有意新增的 layout.camoufox.skip_paint=true
func TestClassicHeadlessPreferencesMatchV0319PlusSkipPaint(t *testing.T) {
	// v0.3.19 windows_fonts.json 中 prefs 字段按 key 排序序列化后的规范 JSON 项数与 SHA-256
	// 核对命令：git show v0.3.19:internal/camoufoxnative/windows_fonts.json
	const (
		v0319WindowsFontPrefsCount  = 125
		v0319WindowsFontPrefsSHA256 = "591b50e400dd53a7f0e822f38a978f6bb793c35e06cea625ad6b9da42b587caa"
	)

	// 基准首选项字面值取自 git show v0.3.19:internal/camoufoxnative/launcher.go 与 worker.go
	v0319NonFontBase := func(hostOS string) map[string]any {
		want := map[string]any{
			"remote.active-protocols":                                   1,
			"remote.prefs.recommended":                                  false,
			"browser.tabs.remote.unloadDelayMs":                         0,
			"devtools.chrome.enabled":                                   false,
			"devtools.debugger.remote-enabled":                          false,
			"browser.shell.checkDefaultBrowser":                         false,
			"browser.startup.page":                                      0,
			"browser.startup.homepage":                                  "about:blank",
			"webgl.force-enabled":                                       true,
			"gfx.blacklist.webgpu":                                      4,
			"fission.webContentIsolationStrategy":                       1,
			"browser.sessionhistory.max_total_viewers":                  -1,
			"fission.bfcacheInParent":                                   true,
			"browser.cache.memory.enable":                               false,
			"browser.dom.window.dump.enabled":                           false,
			"focusmanager.testmode":                                     false,
			"geo.provider.testing":                                      false,
			"dom.max_script_run_time":                                   10,
			"dom.input_events.security.minNumTicks":                     3,
			"dom.input_events.security.minTimeElapsedInMS":              100,
			"extensions.webextensions.remote":                           false,
			"network.process.enabled":                                   false,
			"network.http.http2.ping-threshold":                         58,
			"media.utility-process.enabled":                             false,
			"javascript.options.mem.nursery.max_kb":                     4096,
			"gfx.webrender.max-shared-surface-size":                     512,
			"media.sanity-test.disabled":                                true,
			"browser.opaqueResponseBlocking.javascriptValidator":        false,
			"media.gmp-manager.updateEnabled":                           false,
			"browser.tabs.unloadOnLowMemory":                            false,
			"browser.privateWindowSeparation.enabled":                   false,
			"browser.shell.customIcon.enabled":                          false,
			"browser.taskbar.lists.enabled":                             false,
			"browser.startup.preXulSkeletonUI":                          false,
			"alerts.useSystemBackend.windows.notificationserver.enabled": false,
			"network.manage-offline-status":                             false,
			// applyLaunchPreferences (v0.3.19)
			"intl.locale.requested":                                     "en-US",
			"layout.css.devPixelsPerPx":                                 "1.25",
			"layout.frame_rate":                                         60,
			"gfx.webrender.enable-subpixel-aa":                          false,
			"gfx.webrender.debug.small-screen":                          true,
			"gfx.webrender.debug.disable-opaque-pass":                   true,
			"gfx.webrender.debug.disable-alpha-pass":                    true,
			"gfx.webrender.debug.disable-text-prims":                    true,
			"gfx.webrender.debug.disable-gradient-prims":                true,
			"gfx.webrender.debug.disable-clip-masks":                    true,
			"gfx.webrender.svg-filter-effects":                          false,
			"gfx.webrender.svg-filter-effects.also-convert-css-filters": false,
			"gfx.webrender.max-filter-ops-per-chain":                    0,
			"gfx.webrender.dithering":                                   false,
		}
		if hostOS == "windows" {
			want["timer.maximum_firing_delay_tolerance_ms"] = "0"
		}
		if hostOS != "windows" {
			want["javascript.options.use_ucrt_math"] = true
			want["widget.non-native-theme.scrollbar.style"] = 4
			want["ui.prefersReducedMotion"] = 0
			// 9 项行为偏好字面值取自 v0.3.19 launcher.go windowsBehaviourPrefs
			want["layout.word_select.eat_space_to_next_word"] = true
			want["general.autoScroll"] = true
			want["middlemouse.paste"] = false
			want["middlemouse.scrollbarPosition"] = false
			want["full-screen-api.transition-duration.enter"] = "200 200"
			want["full-screen-api.transition-duration.leave"] = "200 200"
			want["ui.scrollToClick"] = 0
			want["slider.snapMultiplier"] = 6
			want["layout.scrollbars.click_and_hold_track.continue_to_end"] = false
		}
		if hostOS == "darwin" {
			want["gfx.font_loader.delay"] = 0
			want["ui.key.accelKey"] = 17
		}
		// 0.4.0 唯一有意加入经典无头路径的首选项
		want["layout.camoufox.skip_paint"] = true
		return want
	}

	cfg := map[string]any{
		"locale:language":         "en",
		"locale:region":           "US",
		"window.devicePixelRatio": 1.25,
	}
	opts := Options{
		Headless:         true,
		SharedBrowser:    false,
		StorageStatePath: filepath.Join(t.TempDir(), "nonexistent-storage-state.json"),
	}
	for _, hostOS := range []string{"windows", "linux", "darwin"} {
		t.Run(hostOS, func(t *testing.T) {
			got, err := firefoxPreferences("", "")
			if err != nil {
				t.Fatalf("firefoxPreferences: %v", err)
			}
			applyLaunchPreferences(got, cfg, opts, hostOS)
			want := v0319NonFontBase(hostOS)
			for k, wv := range want {
				gv, ok := got[k]
				if !ok {
					t.Errorf("缺少 v0.3.19 首选项 %s=%v", k, wv)
				} else if !reflect.DeepEqual(gv, wv) {
					t.Errorf("首选项 %s 值变化: got=%v (%T), want=%v (%T)", k, gv, gv, wv, wv)
				}
			}
			extra := make(map[string]any)
			for k, gv := range got {
				if _, ok := want[k]; !ok {
					extra[k] = gv
				}
			}
			if hostOS == "windows" {
				for k, gv := range extra {
					t.Errorf("默认经典无头路径混入多余首选项 %s=%v", k, gv)
				}
				return
			}
			if len(extra) != v0319WindowsFontPrefsCount {
				t.Fatalf("非 Windows 字体首选项数 = %d，期望 v0.3.19 基准 %d", len(extra), v0319WindowsFontPrefsCount)
			}
			encoded, err := json.Marshal(extra)
			if err != nil {
				t.Fatalf("序列化字体首选项: %v", err)
			}
			sum := sha256.Sum256(encoded)
			if gotHash := hex.EncodeToString(sum[:]); gotHash != v0319WindowsFontPrefsSHA256 {
				t.Fatalf("非 Windows 字体首选项哈希 = %s，期望 v0.3.19 基准 %s", gotHash, v0319WindowsFontPrefsSHA256)
			}
		})
	}
}

// TestClassicModeDenialStopsAllTabs 验证经典单账户模式下任意标签页命中拒绝页即令所有标签页停止且关闭该标签页后拒绝态保留；
// 共用多容器模式则按 contextID 隔离并在关闭标签页时清理该标签页拒绝态
func TestClassicModeDenialStopsAllTabs(t *testing.T) {
	denial := &AccessDenial{URL: "https://accounts.google.com/v3/signin"}
	classic := &bidiClient{
		multiContext: false,
		denials:      map[string]*AccessDenial{"tab-1": denial},
	}
	if got := classic.denialForLocked("tab-2"); got != denial {
		t.Fatalf("经典模式其他标签页应立即收到拒绝原因: got=%v, want=%v", got, denial)
	}
	if got := classic.denialForLocked(""); got != denial {
		t.Fatalf("经典模式浏览器级命令应立即收到拒绝原因: got=%v, want=%v", got, denial)
	}
	classic.clearContextState("tab-1")
	if got := classic.denialForLocked("tab-2"); got != denial {
		t.Fatalf("经典模式关闭拒绝标签页后其余标签页仍应收到拒绝原因: got=%v, want=%v", got, denial)
	}
	if got := classic.denialForLocked(""); got != denial {
		t.Fatalf("经典模式关闭拒绝标签页后浏览器级命令仍应收到拒绝原因: got=%v, want=%v", got, denial)
	}

	shared := &bidiClient{
		multiContext: true,
		denials:      map[string]*AccessDenial{"tab-1": denial},
	}
	if got := shared.denialForLocked("tab-1"); got != denial {
		t.Fatalf("共用模式命中标签页应收到拒绝原因: got=%v", got)
	}
	if got := shared.denialForLocked("tab-2"); got != nil {
		t.Fatalf("共用模式其他账户标签页不应受影响: got=%v", got)
	}
	shared.clearContextState("tab-1")
	if got := shared.denialForLocked("tab-1"); got != nil {
		t.Fatalf("共用模式关闭标签页后应清理其拒绝态: got=%v", got)
	}
}
