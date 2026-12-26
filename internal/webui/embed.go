// Package webui 提供内嵌管理端静态资源
package webui

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

type embeddedAsset struct {
	plainName   string
	zstName     string
	contentType string
	etag        string
	gzipOnce    sync.Once
	gzipData    []byte
	gzipErr     error
}

var (
	zstdDecoderOnce sync.Once
	zstdDecoderInst *zstd.Decoder
)

func sharedZstdDecoder() *zstd.Decoder {
	zstdDecoderOnce.Do(func() {
		dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
		if err != nil {
			panic(err)
		}
		zstdDecoderInst = dec
	})
	return zstdDecoderInst
}

// Handler 返回管理端静态文件处理器，优先透传预压缩的 zstd 产物，仅接受 gzip 时按需压缩并缓存，非哈希资源提供 ETag 条件缓存
func Handler() http.Handler {
	return newHandler(assetFS())
}

func newHandler(root fs.FS) http.Handler {
	index, err := fs.ReadFile(root, "dist/index.html")
	if err != nil {
		panic(err)
	}
	assets := make(map[string]*embeddedAsset)
	err = fs.WalkDir(root, "dist", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		urlPath := "/" + strings.TrimPrefix(name, "dist/")
		isZst := strings.HasSuffix(urlPath, ".zst")
		key := urlPath
		if isZst {
			key = strings.TrimSuffix(urlPath, ".zst")
		}
		asset := assets[key]
		if asset == nil {
			ct, ctErr := assetContentType(root, name, key, isZst)
			if ctErr != nil {
				return ctErr
			}
			asset = &embeddedAsset{contentType: ct}
			assets[key] = asset
		}
		if isZst {
			asset.zstName = name
		} else {
			asset.plainName = name
		}
		return nil
	})
	if err != nil {
		panic(err)
	}
	for key, asset := range assets {
		if strings.HasPrefix(key, "/assets/") {
			continue
		}
		if asset.zstName != "" {
			if data, readErr := fs.ReadFile(root, asset.zstName); readErr == nil {
				asset.etag = WeakETag(data)
			}
		} else if asset.plainName != "" {
			if data, readErr := fs.ReadFile(root, asset.plainName); readErr == nil {
				asset.etag = StrongETag(data)
			}
		}
	}
	delete(assets, "/index.html")
	return &spaHandler{root: root, assets: assets, index: index}
}

// baseTag 是入口页中指向管理端根目录的标签，返回时按页面路径换成相对地址
var baseTag = []byte(`<base href="/" />`)

type spaHandler struct {
	root   fs.FS
	assets map[string]*embeddedAsset
	index  []byte
}

// ServeHTTP 服务静态资源并为普通页面路径返回 SPA 入口
func (handler *spaHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	requestPath := path.Clean(request.URL.Path)
	if reservedPath(requestPath) {
		http.NotFound(writer, request)
		return
	}
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		http.NotFound(writer, request)
		return
	}

	if asset, ok := handler.assets[requestPath]; ok {
		serveAsset(handler.root, writer, request, requestPath, asset)
		return
	}
	if request.Method == http.MethodHead && requestPath != "/" && requestPath != "/index.html" {
		http.NotFound(writer, request)
		return
	}

	page := bytes.Replace(handler.index, baseTag, []byte(`<base href="`+relativeRoot(request.URL.EscapedPath())+`" />`), 1)
	etag := StrongETag(page)
	header := writer.Header()
	header.Set("Cache-Control", cacheControl(requestPath))
	header.Set("ETag", etag)
	header.Set("Content-Type", "text/html; charset=utf-8")
	if ETagMatches(request.Header.Get("If-None-Match"), etag) {
		writer.WriteHeader(http.StatusNotModified)
		return
	}
	writePayload(writer, request.Method, "", page)
}

// relativeRoot 返回从页面路径回到管理端根目录的相对地址，反向代理把管理端放在子目录下时资源、接口与路由仍以该子目录为根
func relativeRoot(page string) string {
	if depth := strings.Count(page, "/") - 1; depth > 0 {
		return strings.Repeat("../", depth)
	}
	return "./"
}

func serveAsset(root fs.FS, writer http.ResponseWriter, request *http.Request, requestPath string, asset *embeddedAsset) {
	header := writer.Header()
	header.Set("Cache-Control", cacheControl(requestPath))
	header.Set("Content-Type", asset.contentType)
	if asset.zstName != "" {
		header.Add("Vary", "Accept-Encoding")
	}
	if asset.etag != "" {
		header.Set("ETag", asset.etag)
		if ETagMatches(request.Header.Get("If-None-Match"), asset.etag) {
			writer.WriteHeader(http.StatusNotModified)
			return
		}
	}

	if asset.zstName != "" {
		zstData, err := fs.ReadFile(root, asset.zstName)
		if err != nil {
			http.Error(writer, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		acceptEncoding := request.Header.Get("Accept-Encoding")
		if AcceptsEncoding(acceptEncoding, "zstd") {
			writePayload(writer, request.Method, "zstd", zstData)
			return
		}
		if AcceptsEncoding(acceptEncoding, "gzip") {
			gzData, err := asset.gzipPayload(root, zstData)
			if err != nil {
				http.Error(writer, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				return
			}
			writePayload(writer, request.Method, "gzip", gzData)
			return
		}
		plain, err := decodeAssetPlain(root, asset, zstData)
		if err != nil {
			http.Error(writer, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		writePayload(writer, request.Method, "", plain)
		return
	}

	plain, err := fs.ReadFile(root, asset.plainName)
	if err != nil {
		http.Error(writer, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	writePayload(writer, request.Method, "", plain)
}

func decodeAssetPlain(root fs.FS, asset *embeddedAsset, zstData []byte) ([]byte, error) {
	if asset.plainName != "" {
		return fs.ReadFile(root, asset.plainName)
	}
	return sharedZstdDecoder().DecodeAll(zstData, nil)
}

// gzipPayload 首次请求时将解开的原文压缩为 gzip 并缓存在内存中，供只接受 gzip 的客户端复用
func (asset *embeddedAsset) gzipPayload(root fs.FS, zstData []byte) ([]byte, error) {
	asset.gzipOnce.Do(func() {
		plain, err := decodeAssetPlain(root, asset, zstData)
		if err != nil {
			asset.gzipErr = err
			return
		}
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		if _, err := zw.Write(plain); err != nil {
			_ = zw.Close()
			asset.gzipErr = err
			return
		}
		if err := zw.Close(); err != nil {
			asset.gzipErr = err
			return
		}
		asset.gzipData = buf.Bytes()
	})
	return asset.gzipData, asset.gzipErr
}

func writePayload(writer http.ResponseWriter, method, encoding string, data []byte) {
	header := writer.Header()
	if encoding != "" {
		header.Set("Content-Encoding", encoding)
	}
	header.Set("Content-Length", strconv.Itoa(len(data)))
	writer.WriteHeader(http.StatusOK)
	if method != http.MethodHead {
		_, _ = writer.Write(data)
	}
}

// StrongETag 根据字节内容生成强 ETag（带双引号的 16 位十六进制 SHA-256 前缀）
func StrongETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

// WeakETag 根据字节内容生成弱 ETag（W/"..."），用于随 Content-Encoding 变化但语义等价的响应
func WeakETag(data []byte) string {
	return "W/" + StrongETag(data)
}

// ETagMatches 按 RFC 9110 弱比较规则判断 If-None-Match 是否命中目标 ETag
func ETagMatches(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	target := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	for item := range strings.SplitSeq(ifNoneMatch, ",") {
		candidate := strings.TrimSpace(item)
		if candidate == "*" {
			return true
		}
		if strings.TrimPrefix(candidate, "W/") == target {
			return true
		}
	}
	return false
}

// AcceptsEncoding 判断 Accept-Encoding 是否允许返回指定编码（显式 q=0 时拒绝）
func AcceptsEncoding(header, target string) bool {
	for part := range strings.SplitSeq(header, ",") {
		coding, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(coding), target) {
			continue
		}
		for param := range strings.SplitSeq(params, ";") {
			key, val, ok := strings.Cut(strings.TrimSpace(param), "=")
			if ok && strings.EqualFold(strings.TrimSpace(key), "q") {
				q, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
				if err == nil && q == 0 {
					return false
				}
			}
		}
		return true
	}
	return false
}

// assetContentType 根据未压缩扩展名返回 MIME 类型，避免系统注册表缺少 .mjs/.woff2 等映射
func assetContentType(root fs.FS, name, urlPath string, compressed bool) (string, error) {
	switch strings.ToLower(path.Ext(urlPath)) {
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8", nil
	case ".css":
		return "text/css; charset=utf-8", nil
	case ".html":
		return "text/html; charset=utf-8", nil
	case ".svg":
		return "image/svg+xml", nil
	case ".json":
		return "application/json; charset=utf-8", nil
	case ".woff2":
		return "font/woff2", nil
	case ".wasm":
		return "application/wasm", nil
	case ".png":
		return "image/png", nil
	case ".ico":
		return "image/x-icon", nil
	}
	if ct := mime.TypeByExtension(path.Ext(urlPath)); ct != "" {
		return ct, nil
	}
	if !compressed {
		data, err := fs.ReadFile(root, name)
		if err != nil {
			return "", err
		}
		return http.DetectContentType(data), nil
	}
	return "application/octet-stream", nil
}

// cacheControl 返回静态文件的缓存策略：assets 下文件名带内容哈希，长期缓存且不重新验证，其余文件经 ETag 条件缓存
func cacheControl(requestPath string) string {
	if strings.HasPrefix(requestPath, "/assets/") {
		return "public, max-age=31536000, immutable"
	}
	return "no-cache"
}

func reservedPath(requestPath string) bool {
	for _, prefix := range []string{"/api", "/v1", "/v1beta", "/ws", "/health"} {
		if requestPath == prefix || strings.HasPrefix(requestPath, prefix+"/") {
			return true
		}
	}
	return false
}
