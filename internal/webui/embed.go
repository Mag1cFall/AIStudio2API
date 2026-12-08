// Package webui 提供内嵌管理端静态资源
package webui

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
)

type embeddedAsset struct {
	plainName   string
	gzName      string
	contentType string
}

// Handler 返回管理端静态文件处理器，gzip 构建产物直接返回给接受 gzip 的客户端，其余客户端收到解压后的内容
func Handler() http.Handler {
	root := assetFS()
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
		isGz := strings.HasSuffix(urlPath, ".gz")
		key := strings.TrimSuffix(urlPath, ".gz")
		asset := assets[key]
		if asset == nil {
			ct, ctErr := assetContentType(root, name, key, isGz)
			if ctErr != nil {
				return ctErr
			}
			asset = &embeddedAsset{contentType: ct}
			assets[key] = asset
		}
		if isGz {
			asset.gzName = name
		} else {
			asset.plainName = name
		}
		return nil
	})
	if err != nil {
		panic(err)
	}
	return &spaHandler{
		root:   root,
		assets: assets,
		index:  index,
	}
}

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

	lookup := requestPath
	if lookup == "/" {
		lookup = "/index.html"
	}
	if asset, ok := handler.assets[lookup]; ok {
		serveAsset(handler.root, writer, request, requestPath, asset)
		return
	}
	if request.Method == http.MethodHead {
		http.NotFound(writer, request)
		return
	}

	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(handler.index)
}

func serveAsset(root fs.FS, writer http.ResponseWriter, request *http.Request, requestPath string, asset *embeddedAsset) {
	header := writer.Header()
	header.Set("Cache-Control", cacheControl(requestPath))
	header.Set("Content-Type", asset.contentType)

	if asset.gzName != "" {
		header.Add("Vary", "Accept-Encoding")
		gzData, err := fs.ReadFile(root, asset.gzName)
		if err != nil {
			http.Error(writer, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		if AcceptsGzip(request.Header.Get("Accept-Encoding")) {
			header.Set("Content-Encoding", "gzip")
			header.Set("Content-Length", strconv.Itoa(len(gzData)))
			writer.WriteHeader(http.StatusOK)
			if request.Method != http.MethodHead {
				_, _ = writer.Write(gzData)
			}
			return
		}
		var plain []byte
		if asset.plainName != "" {
			plain, err = fs.ReadFile(root, asset.plainName)
		} else {
			var reader *gzip.Reader
			reader, err = gzip.NewReader(bytes.NewReader(gzData))
			if err == nil {
				plain, err = io.ReadAll(reader)
				_ = reader.Close()
			}
		}
		if err != nil {
			http.Error(writer, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		header.Set("Content-Length", strconv.Itoa(len(plain)))
		writer.WriteHeader(http.StatusOK)
		if request.Method != http.MethodHead {
			_, _ = writer.Write(plain)
		}
		return
	}

	plain, err := fs.ReadFile(root, asset.plainName)
	if err != nil {
		http.Error(writer, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	header.Set("Content-Length", strconv.Itoa(len(plain)))
	writer.WriteHeader(http.StatusOK)
	if request.Method != http.MethodHead {
		_, _ = writer.Write(plain)
	}
}

// AcceptsGzip 判断 Accept-Encoding 是否允许返回 gzip（显式 q=0 时拒绝）
func AcceptsGzip(header string) bool {
	for part := range strings.SplitSeq(header, ",") {
		coding, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(coding), "gzip") {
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
func assetContentType(root fs.FS, name, urlPath string, isGz bool) (string, error) {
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
	if !isGz {
		data, err := fs.ReadFile(root, name)
		if err != nil {
			return "", err
		}
		return http.DetectContentType(data), nil
	}
	return "application/octet-stream", nil
}

// cacheControl 返回静态文件的缓存策略：assets 下文件名带内容哈希，长期缓存且不重新验证，其余文件不进入缓存
func cacheControl(requestPath string) string {
	if strings.HasPrefix(requestPath, "/assets/") {
		return "public, max-age=31536000, immutable"
	}
	return "no-store"
}

// reservedPath 判断路径是否属于服务 API
func reservedPath(requestPath string) bool {
	for _, prefix := range []string{"/api", "/v1", "/v1beta", "/ws", "/health"} {
		if requestPath == prefix || strings.HasPrefix(requestPath, prefix+"/") {
			return true
		}
	}
	return false
}
