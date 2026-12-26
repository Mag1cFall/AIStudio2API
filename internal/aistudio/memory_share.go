package aistudio

import (
	"bytes"
	"crypto/sha256"
	"maps"
	"slices"
	"sync"
	"unsafe"
	"weak"
)

const (
	maxSharedModelCatalogs = 32
	maxSharedInterpreters  = 8
	maxSharedPageNotes     = 128
	maxSharedSessionCerts  = 256
)

// sharedCatalog 保存可供多个账户共享的只读模型目录核心数据，不包含 ListModels 原始响应字节
type sharedCatalog struct {
	models  []Model
	entries map[string]modelEntry
}

// internCache 按键在进程内并发安全地共享只读值，items 由 mu 保护，条目数达到 limit 时整体清空
type internCache[K comparable, V any] struct {
	mu    sync.RWMutex
	limit int
	items map[K]V
}

func newInternCache[K comparable, V any](limit int) internCache[K, V] {
	return internCache[K, V]{limit: limit, items: make(map[K]V)}
}

func (c *internCache[K, V]) get(key K) (V, bool) {
	c.mu.RLock()
	v, ok := c.items[key]
	c.mu.RUnlock()
	return v, ok
}

func (c *internCache[K, V]) intern(key K, build func() V) V {
	if cached, ok := c.get(key); ok {
		return cached
	}
	val := build()
	c.mu.Lock()
	if cached, ok := c.items[key]; ok {
		c.mu.Unlock()
		return cached
	}
	if len(c.items) >= c.limit {
		clear(c.items)
	}
	c.items[key] = val
	c.mu.Unlock()
	return val
}

func (c *internCache[K, V]) internMatch(key K, val V, match func(a, b V) bool) V {
	if cached, ok := c.get(key); ok && match(cached, val) {
		return cached
	}
	c.mu.Lock()
	if cached, ok := c.items[key]; ok && match(cached, val) {
		c.mu.Unlock()
		return cached
	}
	if len(c.items) >= c.limit {
		clear(c.items)
	}
	c.items[key] = val
	c.mu.Unlock()
	return val
}

// weakBytesEntry 以弱引用跟踪已紧缩的只读字节切片，经 unsafe.Slice 还原供只读复用，无强引用后随 GC 回收
type weakBytesEntry struct {
	ptr    weak.Pointer[byte]
	length int
}

type pageNotesKey struct {
	target       string
	etag         string
	lastModified string
}

var (
	// sharedModelCatalogsMu 与 sharedModelBytesMu 彼此独立，分别保护对应的进程级弱引用缓存表
	sharedModelCatalogsMu sync.RWMutex
	sharedModelCatalogs   = make(map[[32]byte]weak.Pointer[sharedCatalog])

	sharedModelBytesMu sync.RWMutex
	sharedModelBytes   = make(map[[32]byte]weakBytesEntry)

	sharedInterpreters = newInternCache[string, string](maxSharedInterpreters)
	sharedPageNotes    = newInternCache[pageNotesKey, pageCacheNotes](maxSharedPageNotes)
	sharedSessionCerts = newInternCache[[32]byte, string](maxSharedSessionCerts)
)

// lookupSharedModelCatalog 返回与规范化 ListModels 摘要相同的只读模型目录共享核心
func lookupSharedModelCatalog(key [32]byte) (*sharedCatalog, bool) {
	sharedModelCatalogsMu.RLock()
	wp, ok := sharedModelCatalogs[key]
	sharedModelCatalogsMu.RUnlock()
	if !ok {
		return nil, false
	}
	val := wp.Value()
	return val, val != nil
}

// isSharedModelSlice 判断 models 是否指向进程内共享的只读目录切片，命中时调用方可安全复用而无需深拷贝
func isSharedModelSlice(models []Model) bool {
	if len(models) == 0 {
		return false
	}
	head := &models[0]
	n := len(models)
	sharedModelCatalogsMu.RLock()
	defer sharedModelCatalogsMu.RUnlock()
	for _, wp := range sharedModelCatalogs {
		cached := wp.Value()
		if cached != nil && len(cached.models) == n && &cached.models[0] == head {
			return true
		}
	}
	return false
}

// storeSharedModelCatalog 以弱引用登记只读模型目录，供相同 ListModels 响应的账户共享底层切片与映射，旧目录被替换后自动回收
func storeSharedModelCatalog(key [32]byte, shared *sharedCatalog) *sharedCatalog {
	if shared == nil {
		return nil
	}
	sharedModelCatalogsMu.Lock()
	defer sharedModelCatalogsMu.Unlock()
	if wp, ok := sharedModelCatalogs[key]; ok {
		if existing := wp.Value(); existing != nil {
			return existing
		}
	}
	for k, wp := range sharedModelCatalogs {
		if wp.Value() == nil {
			delete(sharedModelCatalogs, k)
		}
	}
	if len(sharedModelCatalogs) >= maxSharedModelCatalogs {
		clear(sharedModelCatalogs)
	}
	sharedModelCatalogs[key] = weak.Make(shared)
	return shared
}

// internModelBytes 以弱引用共享只读 ListModels 原始响应，冗余容量超 4 KiB 时克隆紧缩，无引用后随 GC 回收
func internModelBytes(raw []byte) []byte {
	if len(raw) == 0 {
		return raw
	}
	key := sha256.Sum256(raw)
	sharedModelBytesMu.RLock()
	entry, ok := sharedModelBytes[key]
	sharedModelBytesMu.RUnlock()
	if ok {
		if p := entry.ptr.Value(); p != nil && entry.length == len(raw) {
			return unsafe.Slice(p, entry.length)
		}
	}
	if cap(raw) > len(raw)+4096 {
		raw = bytes.Clone(raw)
	}
	sharedModelBytesMu.Lock()
	defer sharedModelBytesMu.Unlock()
	if entry, ok := sharedModelBytes[key]; ok {
		if p := entry.ptr.Value(); p != nil && entry.length == len(raw) {
			return unsafe.Slice(p, entry.length)
		}
	}
	for k, e := range sharedModelBytes {
		if e.ptr.Value() == nil {
			delete(sharedModelBytes, k)
		}
	}
	if len(sharedModelBytes) >= maxSharedModelCatalogs {
		clear(sharedModelBytes)
	}
	sharedModelBytes[key] = weakBytesEntry{ptr: weak.Make(&raw[0]), length: len(raw)}
	return raw
}

// cachedInterpreter 返回进程内已按 hash 共享的 BotGuard 解释器源码
func cachedInterpreter(hash string) (string, bool) {
	if hash == "" {
		return "", false
	}
	return sharedInterpreters.get(hash)
}

// internInterpreter 按摘要缓存并返回共享的 BotGuard 解释器源码字符串
func internInterpreter(hash string, text string) string {
	if hash == "" || text == "" {
		return text
	}
	return sharedInterpreters.intern(hash, func() string { return text })
}

// pageCacheNotesMatch 判断两份缓存解析结果的全部字段是否一致，避免旧版或内容变更的条目互相复用
func pageCacheNotesMatch(a, b pageCacheNotes) bool {
	return sourcePositionEqual(a.Loader, b.Loader) &&
		a.LoaderMissing == b.LoaderMissing &&
		(a.Modules == nil) == (b.Modules == nil) &&
		slices.Equal(a.Modules, b.Modules) &&
		starterSeriesListEqual(a.Starters, b.Starters) &&
		maps.Equal(a.Fonts, b.Fonts) &&
		a.AuditKey == b.AuditKey &&
		a.Consent == b.Consent &&
		a.ConsentOptional == b.ConsentOptional &&
		a.Gapi == b.Gapi &&
		a.GapiProxy == b.GapiProxy &&
		tagScriptEqual(a.Tags, b.Tags)
}

func sourcePositionEqual(a, b *sourcePosition) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func starterSeriesListEqual(a, b []starterSeries) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID ||
			a[i].GalleryTag != b[i].GalleryTag ||
			a[i].Carousel != b[i].Carousel ||
			!slices.Equal(a[i].Models, b[i].Models) ||
			!slices.Equal(a[i].Cards, b[i].Cards) {
			return false
		}
	}
	return true
}

func tagScriptEqual(a, b *tagScript) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Build == b.Build &&
		a.Container == b.Container &&
		a.EEA == b.EEA &&
		a.HostSuffix == b.HostSuffix &&
		a.Version == b.Version &&
		a.Diagnostics == b.Diagnostics &&
		a.Release == b.Release &&
		maps.EqualFunc(a.Params, b.Params, func(x, y tagParams) bool {
			return slices.Equal(x.Config, y.Config) && slices.Equal(x.Event, y.Event)
		}) &&
		slices.Equal(a.Experiments, b.Experiments) &&
		slices.Equal(a.Studies, b.Studies)
}

// internPageCacheNotes 按资源地址与验证头共享只读的页面子资源解析结果（如入门卡片、字体映射、标签脚本）
func internPageCacheNotes(target, etag, lastModified string, notes pageCacheNotes) pageCacheNotes {
	if (etag == "" && lastModified == "") || notes.empty() {
		return notes
	}
	key := pageNotesKey{target: target, etag: etag, lastModified: lastModified}
	return sharedPageNotes.internMatch(key, notes, pageCacheNotesMatch)
}

// internSessionCerts 按 SHA-256 共享 TLS 1.3 会话票据中的证书链字节段，避免多账户与多张票据重复持有同一份 Google 证书链
func internSessionCerts(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	return sharedSessionCerts.intern(sha256.Sum256(raw), func() string { return string(raw) })
}
