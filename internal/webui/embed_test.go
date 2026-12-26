package webui

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/klauspost/compress/zstd"
)

func TestHandlerZstdFallbackAndETag(t *testing.T) {
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	jsPlain := []byte("console.log('aistudio2api');")
	jsZst := enc.EncodeAll(jsPlain, nil)
	svgPlain := []byte("<svg xmlns='http://www.w3.org/2000/svg'/>")
	svgZst := enc.EncodeAll(svgPlain, nil)
	enc.Close()

	root := fstest.MapFS{
		"dist/index.html":            {Data: []byte("<!doctype html><html></html>")},
		"dist/favicon.svg.zst":       {Data: svgZst},
		"dist/assets/app-123.js.zst": {Data: jsZst},
	}
	handler := newHandler(root)

	// 1. 接受 zstd 时零解压直接返回 .zst 且带 immutable 缓存头
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/assets/app-123.js", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "zstd" {
		t.Fatalf("zstd status=%d enc=%q", rec.Code, rec.Header().Get("Content-Encoding"))
	}
	if !bytes.Equal(rec.Body.Bytes(), jsZst) {
		t.Fatalf("zstd body mismatch")
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Fatalf("unexpected cache-control: %q", cc)
	}

	// 2. 只接受 gzip 而不接受 zstd 时返回按需压出并缓存的 gzip，解开后与原文一致
	var firstGzip []byte
	for _, ae := range []string{"gzip, deflate", "zstd;q=0, gzip"} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, "/assets/app-123.js", nil)
		req.Header.Set("Accept-Encoding", ae)
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" || !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
			t.Fatalf("gzip fallback (ae=%q) status=%d enc=%q vary=%q", ae, rec.Code, rec.Header().Get("Content-Encoding"), rec.Header().Get("Vary"))
		}
		zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("gzip reader (ae=%q): %v", ae, err)
		}
		got, err := io.ReadAll(zr)
		_ = zr.Close()
		if err != nil || !bytes.Equal(got, jsPlain) {
			t.Fatalf("gzip decoded (ae=%q) err=%v body=%q want=%q", ae, err, got, jsPlain)
		}
		if firstGzip == nil {
			firstGzip = append([]byte(nil), rec.Body.Bytes()...)
		} else if !bytes.Equal(rec.Body.Bytes(), firstGzip) {
			t.Fatalf("gzip cache mismatch on repeat request")
		}
	}

	// 3. 既不接受 zstd 也不接受 gzip 时返回解压后的原文
	for _, ae := range []string{"", "gzip;q=0"} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, "/assets/app-123.js", nil)
		if ae != "" {
			req.Header.Set("Accept-Encoding", ae)
		}
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), jsPlain) {
			t.Fatalf("plain fallback (ae=%q) status=%d enc=%q body=%q", ae, rec.Code, rec.Header().Get("Content-Encoding"), rec.Body.Bytes())
		}
	}

	// 4. 随编码变化的非 /assets/ 资源带弱 ETag（W/"..."），If-None-Match 命中返回 304 空正文
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/favicon.svg", nil)
	req.Header.Set("Accept-Encoding", "zstd")
	handler.ServeHTTP(rec, req)
	etag := rec.Header().Get("ETag")
	if rec.Code != http.StatusOK || !strings.HasPrefix(etag, `W/"`) || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("favicon status=%d etag=%q cc=%q", rec.Code, etag, rec.Header().Get("Cache-Control"))
	}
	for _, ae := range []string{"zstd", "gzip"} {
		rec304 := httptest.NewRecorder()
		req304 := httptest.NewRequest(http.MethodGet, "/favicon.svg", nil)
		req304.Header.Set("Accept-Encoding", ae)
		req304.Header.Set("If-None-Match", etag)
		handler.ServeHTTP(rec304, req304)
		if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 {
			t.Fatalf("favicon 304 (ae=%q) status=%d len=%d", ae, rec304.Code, rec304.Body.Len())
		}
	}

	// 5. SPA 入口页仅返回原文，带强 ETag 且支持 304
	recIdx := httptest.NewRecorder()
	handler.ServeHTTP(recIdx, httptest.NewRequest(http.MethodGet, "/accounts", nil))
	idxETag := recIdx.Header().Get("ETag")
	if recIdx.Code != http.StatusOK || !strings.HasPrefix(idxETag, `"`) {
		t.Fatalf("spa index status=%d etag=%q", recIdx.Code, idxETag)
	}
	recIdx304 := httptest.NewRecorder()
	reqIdx304 := httptest.NewRequest(http.MethodGet, "/accounts", nil)
	reqIdx304.Header.Set("If-None-Match", idxETag)
	handler.ServeHTTP(recIdx304, reqIdx304)
	if recIdx304.Code != http.StatusNotModified || recIdx304.Body.Len() != 0 {
		t.Fatalf("spa index 304 status=%d len=%d", recIdx304.Code, recIdx304.Body.Len())
	}
}

// TestHandlerBaseHref 验证任意页面路径返回的 <base> 都指向管理端根目录，经反向代理放在子目录下时指向该子目录
func TestHandlerBaseHref(t *testing.T) {
	handler := newHandler(fstest.MapFS{"dist/index.html": {Data: []byte(`<!doctype html><base href="/" /><script src="./assets/app.js"></script>`)}})
	href := regexp.MustCompile(`<base href="([^"]*)" />`)
	for _, page := range []string{"/", "/index.html", "/login", "/prompts/new_chat", "/prompts/a%2Fb", "/library/images"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, page, nil))
		match := href.FindStringSubmatch(rec.Body.String())
		if rec.Code != http.StatusOK || match == nil {
			t.Fatalf("%s status=%d body=%q", page, rec.Code, rec.Body)
		}
		for _, prefix := range []string{"", "/ais", "/a/b"} {
			document, err := url.Parse("https://example.com" + prefix + page + "?tab=usage")
			if err != nil {
				t.Fatal(err)
			}
			root, err := document.Parse(match[1])
			if err != nil || root.String() != "https://example.com"+prefix+"/" {
				t.Errorf("%s%s 的根目录为 %v, %v", prefix, page, root, err)
			}
		}
	}
}
