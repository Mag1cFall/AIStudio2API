package aistudio

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func TestLockupImageAndStarterFollowupURL(t *testing.T) {
	lightRT := &goWAARuntime{profile: waa.Profile{ColorScheme: "light"}}
	if got := lightRT.lockupImageURL(); got != lockupImage {
		t.Fatalf("light color_scheme got %q, want %q", got, lockupImage)
	}
	darkRT := &goWAARuntime{profile: waa.Profile{ColorScheme: "dark"}}
	if got := darkRT.lockupImageURL(); got != lockupDarkImage {
		t.Fatalf("dark color_scheme got %q, want %q", got, lockupDarkImage)
	}
	const module = "https://www.gstatic.com/_/mss/boq-makersuite/_/js/k=boq-makersuite.MakerSuite.en_US.-Akah-oyIF8.2018.O/ck=boq-makersuite.MakerSuite.vq6hWqnsFA8.L.F4.O/am=CViuwAEa8BE/d=1/exm=XVDWwe,_b/excm=_b/ed=1/br=1/wt=2/ujg=1/rs=AMOXD2-v2kJQWg4WaYqcHvo6Ha2uJPUBwA/dti=1/m=AgQvWc"
	const want = "https://www.gstatic.com/_/mss/boq-makersuite/_/js/k=boq-makersuite.MakerSuite.en_US.-Akah-oyIF8.2018.O/ck=boq-makersuite.MakerSuite.vq6hWqnsFA8.L.F4.O/am=CViuwAEa8BE/d=1/exm=AgQvWc,XVDWwe,_b/excm=_b/ed=1/br=1/wt=2/ujg=1/rs=AMOXD2-v2kJQWg4WaYqcHvo6Ha2uJPUBwA/dti=1/m=QrZRi"
	if got := starterFollowupURL(module); got != want {
		t.Fatalf("starterFollowupURL got %q, want %q", got, want)
	}
}

type pageModelRoundTripFunc func(*http.Request) (*http.Response, error)

func (f pageModelRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// TestPageCacheStartersGalleryRefreshUpdatesCacheAndTriggersGallery 验证缺少画廊标记的同 ETag 入门卡片缓存首次载入即更新并触发画廊，后续命中缓存不再重下
func TestPageCacheStartersGalleryRefreshUpdatesCacheAndTriggersGallery(t *testing.T) {
	const (
		depURL    = "https://www.gstatic.com/_/mss/boq-makersuite/_/js/k=test/exm=_b/m=XVDWwe"
		moduleURL = "https://www.gstatic.com/_/mss/boq-makersuite/_/js/k=test/exm=XVDWwe,_b/m=AgQvWc"
		etag      = `"ag-same-etag"`
		lastMod   = "Mon, 01 Dec 2026 00:00:00 GMT"
	)
	dir := t.TempDir()
	storagePath := filepath.Join(dir, StorageStateName)
	cachePath := filepath.Join(dir, pageCacheFile)
	now := time.Now().UTC()
	legacyCache := map[string]any{
		depURL: map[string]any{
			"received":     now.Format(time.RFC3339Nano),
			"cacheControl": "public, immutable, max-age=31536000",
			"etag":         `"dep-etag"`,
		},
		moduleURL: map[string]any{
			"received":     now.Format(time.RFC3339Nano),
			"cacheControl": "public, immutable, max-age=31536000",
			"etag":         etag,
			"lastModified": lastMod,
			"starters": []map[string]any{
				{
					"id":     "gemini-4-series",
					"models": []string{"models/gemini-4-hydrogen"},
					"cards":  []map[string]any{{"title": "Prompt 1"}},
				},
			},
		},
	}
	rawCache, err := json.Marshal(legacyCache)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, rawCache, 0o600); err != nil {
		t.Fatal(err)
	}

	const agScript = `var mList=["models/gemini-4-hydrogen"];var S=[{id:"gemini-4-series",type:"chat",match:a=>mList.includes(a.getName()),prompts:[{title:"Prompt 1"}],examples:_.gSa("gemini-4-carousel-tag"),layout:"carousel"}];`
	var agDownloads atomic.Int32
	client := &http.Client{Transport: pageModelRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hdr := http.Header{
			"Cache-Control": []string{"public, immutable, max-age=31536000"},
			"Date":          []string{time.Now().UTC().Format(http.TimeFormat)},
		}
		body := ""
		if req.URL.String() == moduleURL {
			agDownloads.Add(1)
			hdr.Set("ETag", etag)
			hdr.Set("Last-Modified", lastMod)
			body = agScript
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     hdr,
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}

	runStartup := func() int32 {
		cache, err := loadPageCache(storagePath)
		if err != nil {
			t.Fatal(err)
		}
		var galleryCalls atomic.Int32
		galleryCalled := make(chan struct{})
		var galleryOnce sync.Once
		elems := newPageElements(func(clearcutShape, []byte) {}, "en-US", time.UTC, nil, "win-1", "en-US", "models/gemini-4-hydrogen")
		elems.needGallery = func() {
			galleryCalls.Add(1)
			galleryOnce.Do(func() { close(galleryCalled) })
		}
		elems.mu.Lock()
		elems.mainShown = true
		elems.mu.Unlock()
		defer elems.close()

		rt := &goWAARuntime{
			client:    client,
			session:   &sessionCookies{},
			pageCache: cache,
			elements:  elems,
		}
		rt.loadStarters(t.Context(), depURL, moduleURL)
		elems.mu.Lock()
		requested := elems.galleryRequested
		elems.mu.Unlock()
		if requested {
			select {
			case <-galleryCalled:
			case <-t.Context().Done():
			}
		}
		return galleryCalls.Load()
	}

	firstGallery := runStartup()
	firstDownloads := agDownloads.Load()
	secondGallery := runStartup()
	secondDownloads := agDownloads.Load()
	if firstGallery != 1 || firstDownloads != 1 || secondGallery != 1 || secondDownloads != 1 {
		t.Fatalf("入门卡片缓存更新失败: startup1=(downloads=%d gallery=%d) startup2=(downloads=%d gallery=%d), want startup1=(1,1) startup2=(1,1)",
			firstDownloads, firstGallery, secondDownloads, secondGallery)
	}

	// 顺带验证 pageCacheNotesMatch 覆盖所有结构字段，不会将不同内容误判为相同
	base := pageCacheNotes{
		Loader:          &sourcePosition{Line: 10, Column: 20},
		Starters:        []starterSeries{{ID: "s1", Models: []string{"m1"}, Cards: []starterCard{{Title: "t1"}}, GalleryTag: "tag1", Carousel: true}},
		StartersGallery: true,
		Fonts:           map[string]string{"Inter": "https://fonts.gstatic.com/a.woff2"},
		Tags:            &tagScript{Build: "b1", Version: "v1", Experiments: []string{"1"}, Studies: []tagStudy{{ID: 1, Probability: 0.5}}},
	}
	if !pageCacheNotesMatch(base, base) {
		t.Fatal("相同 pageCacheNotes 应判为匹配")
	}
	diffGallery := base
	diffGallery.StartersGallery = false
	if pageCacheNotesMatch(base, diffGallery) {
		t.Fatal("StartersGallery 不同时不得判为匹配")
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
