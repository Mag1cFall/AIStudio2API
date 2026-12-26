package aistudio

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/waa"
)

func TestSyncUserPreferenceFollowsOfficialOverrideAndSavedModel(t *testing.T) {
	// 1. 首次空存储：取默认模型开关 45863024，并写入 50+ 官网默认偏好字段与 _promptModelOverride
	encoded, model := syncUserPreference("", "models/gemini-4-hydrogen")
	if model != "models/gemini-4-hydrogen" {
		t.Fatalf("首次默认模型=%q, want models/gemini-4-hydrogen", model)
	}
	var pref map[string]any
	if err := json.Unmarshal([]byte(encoded), &pref); err != nil {
		t.Fatalf("解析首次偏好失败: %v", err)
	}
	if pref["promptModel"] != "models/gemini-4-hydrogen" || pref["_promptModelOverride"] != "models/gemini-4-hydrogen" {
		t.Fatalf("首次偏好模型字段异常: promptModel=%v _promptModelOverride=%v", pref["promptModel"], pref["_promptModelOverride"])
	}
	if pref["autosaveEnabled"] != false || pref["lastVisitedRouteToRedirectTo"] != "prompts/new_chat" {
		t.Fatalf("临时对话偏好字段异常: autosave=%v route=%v", pref["autosaveEnabled"], pref["lastVisitedRouteToRedirectTo"])
	}

	// 2. 用户在模型选择器选中新模型（All 分类与 Featured 分类）后更新偏好并保留已有自定义项
	pref["theme"] = "dark"
	withTheme, _ := json.Marshal(pref)
	picked := updatePickedModelPreference(string(withTheme), "models/gemini-4-neon", "models/gemini-4-hydrogen", false)
	var pickedPref map[string]any
	if err := json.Unmarshal([]byte(picked), &pickedPref); err != nil {
		t.Fatalf("解析换模型偏好失败: %v", err)
	}
	if pickedPref["promptModel"] != "models/gemini-4-neon" || pickedPref["lastSelectedModelCategory"] != "All" || pickedPref["theme"] != "dark" {
		t.Fatalf("换模型偏好异常: %+v", pickedPref)
	}
	pickedFeatured := updatePickedModelPreference(string(withTheme), "models/gemini-4-hydrogen", "models/gemini-4-hydrogen", true)
	var featuredPref map[string]any
	if err := json.Unmarshal([]byte(pickedFeatured), &featuredPref); err != nil {
		t.Fatalf("解析 featured 换模型偏好失败: %v", err)
	}
	if featuredPref["lastSelectedModelCategory"] != float64(10) {
		t.Fatalf("featured 分类号=%v, want 10", featuredPref["lastSelectedModelCategory"])
	}

	// 3. 回访且 flag 45863024 未变：沿用用户上次所选模型
	reopen, reopenModel := syncUserPreference(picked, "models/gemini-4-hydrogen")
	if reopenModel != "models/gemini-4-neon" {
		t.Fatalf("回访应保留上次所选模型, got %q", reopenModel)
	}

	// 4. 服务端推进 flag 45863024：按官网 dGb 覆写为新默认模型
	_, shiftedModel := syncUserPreference(reopen, "models/gemini-4-argon")
	if shiftedModel != "models/gemini-4-argon" {
		t.Fatalf("默认开关变更后应切换为新默认模型, got %q", shiftedModel)
	}
}

func TestResolveInitialPageModelFallbackOrder(t *testing.T) {
	catalog := []catalogModel{
		{name: "models/imagen-4", chat: false, paid: false},
		{name: "models/gemini-4-neon", chat: true, paid: true},
		{name: "models/gemini-4-hydrogen", chat: true, paid: false},
	}
	// 偏好模型带对话能力时直接采用
	if got := resolveInitialPageModel(catalog, "models/gemini-4-neon", "models/gemini-4-hydrogen"); got != "models/gemini-4-neon" {
		t.Fatalf("存在对话偏好模型时 got=%q, want models/gemini-4-neon", got)
	}
	// 偏好模型不带对话能力时按官网 H() 回退默认开关
	if got := resolveInitialPageModel(catalog, "models/imagen-4", "models/gemini-4-hydrogen"); got != "models/gemini-4-hydrogen" {
		t.Fatalf("非对话偏好模型时 got=%q, want models/gemini-4-hydrogen", got)
	}
	// 偏好模型不在目录时回退默认开关
	if got := resolveInitialPageModel(catalog, "models/nonexistent-model-probe", "models/gemini-4-hydrogen"); got != "models/gemini-4-hydrogen" {
		t.Fatalf("偏好模型失效时 got=%q, want models/gemini-4-hydrogen", got)
	}
	// 偏好与默认开关都失效时取目录首个对话模型（跳过非 chat 的 imagen-4）
	if got := resolveInitialPageModel(catalog, "models/missing", "models/also-missing"); got != "models/gemini-4-neon" {
		t.Fatalf("目录兜底 got=%q, want models/gemini-4-neon", got)
	}
}

func TestVerificationModelUsesDefaultThenFirstEligible(t *testing.T) {
	models := []Model{
		{ID: "imagen-4", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "image_route": true}},
		{ID: "gemini-4-neon", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}, AccessModes: []int64{3}},
		{ID: "gemini-4-hydrogen", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
	}
	pool := NewAccountPool([]*Account{{
		ID:          "verify-free",
		BenefitTier: BenefitTierFree,
		Models:      models,
		Config:      AccountConfig{Enabled: true},
	}}, 1)

	// 未设默认开关时选首个符合账户权益的对话模型
	if got, err := pool.VerificationModel("verify-free"); err != nil || got != "gemini-4-hydrogen" {
		t.Fatalf("未设默认开关 got=(%q,%v), want gemini-4-hydrogen", got, err)
	}
	// 默认开关可用时直接选用默认开关模型
	pool.SetDefaultModel("verify-free", "models/gemini-4-hydrogen")
	if got, err := pool.VerificationModel("verify-free"); err != nil || got != "gemini-4-hydrogen" {
		t.Fatalf("默认开关可用时 got=(%q,%v), want gemini-4-hydrogen", got, err)
	}
	// 默认开关不符合免费账户权益时回退首个符合权益的对话模型
	pool.SetDefaultModel("verify-free", "models/gemini-4-neon")
	if got, err := pool.VerificationModel("verify-free"); err != nil || got != "gemini-4-hydrogen" {
		t.Fatalf("默认开关不合权益时 got=(%q,%v), want gemini-4-hydrogen", got, err)
	}
}

func TestPageStorageUpdateAsyncPreservesConcurrentPickedModel(t *testing.T) {
	dir := t.TempDir()
	storage, err := loadPageStorage(filepath.Join(dir, StorageStateName))
	if err != nil {
		t.Fatal(err)
	}
	// 并发标签页写入新偏好模型，另一页面随后在锁内同步启动存储不得覆盖已选模型
	picked := updatePickedModelPreference("", "models/gemini-flash-latest", "models/gemini-4-hydrogen", false)
	storage.updateAsync(func(items map[string]string) bool {
		items[userPreferenceStorageKey] = picked
		return true
	})
	var gotModel string
	storage.updateAsync(func(items map[string]string) bool {
		prefJSON, model := syncUserPreference(items[userPreferenceStorageKey], "models/gemini-4-hydrogen")
		gotModel = model
		items[userPreferenceStorageKey] = prefJSON
		return true
	})
	storage.flush()
	if gotModel != "models/gemini-flash-latest" {
		t.Fatalf("并发合并后偏好模型丢失: got %q, want models/gemini-flash-latest", gotModel)
	}
}

func TestLockupImageFollowsColorScheme(t *testing.T) {
	lightRT := &goWAARuntime{profile: waa.Profile{ColorScheme: "light"}}
	if got := lightRT.lockupImageURL(); got != lockupImage {
		t.Fatalf("light color_scheme got %q, want %q", got, lockupImage)
	}
	darkRT := &goWAARuntime{profile: waa.Profile{ColorScheme: "dark"}}
	if got := darkRT.lockupImageURL(); got != lockupDarkImage {
		t.Fatalf("dark color_scheme got %q, want %q", got, lockupDarkImage)
	}
}

type pageModelRoundTripFunc func(*http.Request) (*http.Response, error)

func (f pageModelRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// TestPageCacheFillsMissingModules 验证没有模块列表的旧缓存条目在官网脚本未变时只重新下载一次，之后启动直接使用缓存，两次启动都由入门卡片触发画廊请求
func TestPageCacheFillsMissingModules(t *testing.T) {
	const (
		etag    = `"same-etag"`
		lastMod = "Fri, 18 Dec 2026 01:25:14 GMT"
		control = "public, immutable, max-age=31536000"
		series  = `var mList=["models/gemini-4-hydrogen"];var S=[{id:"gemini-4-series",type:"chat",match:a=>mList.includes(a.getName()),prompts:[{title:"Prompt 1"}],examples:_.gSa("gemini-4-carousel-tag"),layout:"carousel"}];`
	)
	for name, test := range map[string]struct {
		script string
		want   []string
	}{
		"模块载入函数为 dq": {series + `a=()=>[(0,_.dq)("ZgM5id").then(()=>_.Xr)];b=()=>[(0,_.dq)("QrZRi").then(()=>_.Wr)];`, []string{"QrZRi", "ZgM5id"}},
		"模块载入函数为 $o": {series + `a=()=>[(0,_.$o)("ZgM5id").then(()=>_.Xr)];`, []string{"ZgM5id"}},
		"没有模块载入调用":   {series, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			prefix := "https://www.gstatic.com/_/mss/boq-makersuite/_/js/k=" + strings.ReplaceAll(t.Name(), "/", "-")
			dependency, target := prefix+"/exm=_b/m="+starterDependency, prefix+"/exm=XVDWwe,_b/m="+starterModule
			storage := filepath.Join(t.TempDir(), StorageStateName)
			old, err := json.Marshal(map[string]any{target: map[string]any{
				"received": time.Now(), "cacheControl": control, "etag": etag, "lastModified": lastMod,
				"starters": []map[string]any{{"id": "gemini-4-series", "models": []string{"models/gemini-4-hydrogen"}, "cards": []map[string]any{{"title": "Prompt 1"}}, "gallery_tag": "gemini-4-carousel-tag", "carousel": true}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(filepath.Dir(storage), pageCacheFile), old, 0o600); err != nil {
				t.Fatal(err)
			}
			var downloads atomic.Int32
			client := &http.Client{Transport: pageModelRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				downloads.Add(1)
				header, body := http.Header{"Cache-Control": {control}, "Etag": {etag}, "Last-Modified": {lastMod}}, ""
				if strings.HasSuffix(req.URL.Path, "/m="+starterModule) {
					body = test.script
				}
				return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			for start := 1; start <= 2; start++ {
				cache, err := loadPageCache(storage)
				if err != nil {
					t.Fatal(err)
				}
				elements := newPageElements(func(clearcutShape, []byte) {}, "en-US", time.UTC, nil, "window", "en-US", "models/gemini-4-hydrogen")
				gallery := make(chan struct{}, 1)
				elements.needGallery = func() { gallery <- struct{}{} }
				elements.mainShown = true
				runtime := &goWAARuntime{client: client, session: &sessionCookies{}, pageCache: cache, elements: elements}
				if !runtime.loadStarters(t.Context(), dependency, target) || !elements.galleryRequested {
					t.Fatalf("第 %d 次启动没有载入入门卡片并触发画廊请求", start)
				}
				<-gallery
				elements.close()
				if modules := cache.notes(target).Modules; downloads.Load() != 2 || modules == nil || !slices.Equal(modules, test.want) {
					t.Fatalf("第 %d 次启动后共下载 %d 次、模块列表 %#v，应为两个模块各 1 次、%#v", start, downloads.Load(), modules, test.want)
				}
			}
		})
	}
}

// TestPageCacheNotesMatchComparesEveryField 验证内容不同的缓存解析结果不会被判为相同
func TestPageCacheNotesMatchComparesEveryField(t *testing.T) {
	base := pageCacheNotes{
		Loader:   &sourcePosition{Line: 10, Column: 20},
		Starters: []starterSeries{{ID: "s1", Models: []string{"m1"}, Cards: []starterCard{{Title: "t1"}}, GalleryTag: "tag1", Carousel: true}},
		Modules:  []string{"m1"},
		Fonts:    map[string]string{"Inter": "https://fonts.gstatic.com/a.woff2"},
		Tags:     &tagScript{Build: "b1", Version: "v1", Experiments: []string{"1"}, Studies: []tagStudy{{ID: 1, Probability: 0.5}}},
	}
	if !pageCacheNotesMatch(base, base) {
		t.Fatal("相同 pageCacheNotes 应判为匹配")
	}
	diffModules := base
	diffModules.Modules = []string{"m2"}
	if pageCacheNotesMatch(base, diffModules) {
		t.Fatal("Modules 不同时不得判为匹配")
	}
	diffTag := base
	diffTag.Starters = []starterSeries{{ID: "s1", Models: []string{"m1"}, Cards: []starterCard{{Title: "t1"}}, GalleryTag: "tag2", Carousel: true}}
	if pageCacheNotesMatch(base, diffTag) {
		t.Fatal("Starters.GalleryTag 不同时不得判为匹配")
	}
	diffFont := base
	diffFont.Fonts = map[string]string{"Inter": "https://fonts.gstatic.com/b.woff2"}
	if pageCacheNotesMatch(base, diffFont) {
		t.Fatal("Fonts 映射值不同时不得判为匹配")
	}
	diffLoader := base
	diffLoader.Loader = &sourcePosition{Line: 10, Column: 21}
	if pageCacheNotesMatch(base, diffLoader) {
		t.Fatal("Loader 位置不同时不得判为匹配")
	}
	diffTags := base
	diffTags.Tags = &tagScript{Build: "b2", Version: "v1", Experiments: []string{"1"}, Studies: []tagStudy{{ID: 1, Probability: 0.5}}}
	if pageCacheNotesMatch(base, diffTags) {
		t.Fatal("Tags 内容不同时不得判为匹配")
	}
}
