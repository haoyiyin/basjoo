package web

import (
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"io/fs"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
)

func clearAssetEnv(t *testing.T) {
	t.Helper()
	t.Setenv("FRONTEND_DIST_DIR", "")
	t.Setenv("STATIC_DIR", "")
}

func readRepoStatic(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("static", name))
	if err != nil {
		t.Fatalf("read repo static %s: %v", name, err)
	}
	if len(data) == 0 {
		t.Fatalf("read repo static %s: empty file", name)
	}
	return data
}

func requestWithPath(method, rawPath string) *http.Request {
	req := httptest.NewRequest(method, "/", nil)
	req.URL.Path = rawPath
	req.URL.RawPath = ""
	req.RequestURI = rawPath
	return req
}

func TestEmbeddedStaticAssets(t *testing.T) {
	clearAssetEnv(t)
	h := NewHandler(nil, &config.Config{AppName: "Basjoo"})

	t.Run("sdk.js", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sdk.js", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/javascript; charset=utf-8" {
			t.Fatalf("content-type = %q", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("cors = %q", got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "public, max-age=300" {
			t.Fatalf("cache-control = %q", got)
		}
		if !bytes.Equal(rec.Body.Bytes(), readRepoStatic(t, "sdk.js")) {
			t.Fatal("sdk.js body does not match internal/web/static/sdk.js")
		}
	})

	for _, route := range []string{"/basjoo-logo.png", "/logo.png"} {
		t.Run(route, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d", rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != "image/png" {
				t.Fatalf("content-type = %q", got)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
				t.Fatalf("cors = %q", got)
			}
			if got := rec.Header().Get("Cache-Control"); got != "public, max-age=86400" {
				t.Fatalf("cache-control = %q", got)
			}
			if !bytes.Equal(rec.Body.Bytes(), readRepoStatic(t, "basjoo-logo.png")) {
				t.Fatal("logo body does not match internal/web/static/basjoo-logo.png")
			}
		})
	}

	t.Run("widget-demo", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/widget-demo", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
			t.Fatalf("content-type = %q", got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-cache, no-store, must-revalidate" {
			t.Fatalf("cache-control = %q", got)
		}
		if !bytes.Equal(rec.Body.Bytes(), readRepoStatic(t, "widget-demo.html")) {
			t.Fatal("widget-demo body does not match internal/web/static/widget-demo.html")
		}
	})

	t.Run("ReadStaticAsset", func(t *testing.T) {
		for _, name := range []string{"sdk.js", "basjoo-logo.png", "widget-demo.html"} {
			data, _, err := ReadStaticAsset(name, "")
			if err != nil {
				t.Fatalf("ReadStaticAsset(%q) error = %v", name, err)
			}
			if !bytes.Equal(data, readRepoStatic(t, name)) {
				t.Fatalf("ReadStaticAsset(%q) body does not match internal/web/static/%s", name, name)
			}
		}
		if _, _, err := ReadStaticAsset("../embed.go", ""); err == nil {
			t.Fatal("ReadStaticAsset accepted traversal path ../embed.go")
		}
	})
}

func TestDocsAndOpenAPI(t *testing.T) {
	clearAssetEnv(t)
	h := NewHandler(nil, &config.Config{AppName: "CustomBasjoo"})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/docs status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("/docs content-type = %q", ct)
	}
	if body := rec.Body.String(); !strings.Contains(body, "/openapi.json") || !strings.Contains(body, "CustomBasjoo") {
		t.Fatalf("/docs body unexpected: %s", body)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/openapi.json status = %d", rec.Code)
	}
	var doc struct {
		OpenAPI string `json:"openapi"`
		Info    struct {
			Title   string `json:"title"`
			Version string `json:"version"`
		} `json:"info"`
		Paths map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("invalid openapi json: %v", err)
	}
	if doc.OpenAPI != "3.0.3" {
		t.Fatalf("openapi = %q", doc.OpenAPI)
	}
	if doc.Info.Title != "CustomBasjoo" || doc.Info.Version != "1.0.0" {
		t.Fatalf("info = %+v", doc.Info)
	}
	if _, ok := doc.Paths["/health"]; !ok {
		t.Fatalf("missing /health path: %+v", doc.Paths)
	}
}

func TestAPIPassthroughAndRedirect(t *testing.T) {
	clearAssetEnv(t)
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-API-Handler", "yes")
		_, _ = io.WriteString(w, "api:"+r.URL.Path)
	})
	h := NewHandler(api, &config.Config{AppName: "Basjoo"}, WithSPAFS(fstest.MapFS{
		"index.html": {Data: []byte("<html>SPA INDEX</html>")},
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api?foo=bar", nil))
	if rec.Code != http.StatusPermanentRedirect {
		t.Fatalf("/api status = %d", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "/api/?foo=bar" {
		t.Fatalf("/api location = %q", got)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("/api body = %q", rec.Body.String())
	}

	for _, route := range []string{"/api/v1/test", "/health"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", route, rec.Code)
		}
		if rec.Header().Get("X-API-Handler") != "yes" {
			t.Fatalf("%s did not reach api handler", route)
		}
		if strings.Contains(rec.Body.String(), "SPA INDEX") {
			t.Fatalf("%s fell through to SPA index", route)
		}
	}

	// A nil API handler must still answer API paths with 404 JSON, never SPA.
	noAPI := NewHandler(nil, &config.Config{}, WithSPAFS(fstest.MapFS{
		"index.html": {Data: []byte("<html>SPA INDEX</html>")},
	}))
	rec = httptest.NewRecorder()
	noAPI.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/missing", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("nil api status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "SPA INDEX") {
		t.Fatal("nil api handler fell through to SPA")
	}
	var errBody struct {
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil || errBody.Detail != "Not Found" {
		t.Fatalf("nil api body = %q (%v)", rec.Body.String(), err)
	}
}

func TestSPARoutingViaFS(t *testing.T) {
	clearAssetEnv(t)
	spa := fstest.MapFS{
		"index.html":          {Data: []byte("<html>SPA INDEX</html>")},
		"assets/app.js":       {Data: []byte("console.log('app');")},
		"assets/style.css":    {Data: []byte("body { color: red; }")},
		"favicon.ico":         {Data: []byte("ico-bytes")},
		"secret":              {Data: []byte("TOP SECRET")},
		".gitkeep":            {Data: nil},
		"assets/nested/a.txt": {Data: []byte("nested")},
	}
	h := NewHandler(nil, &config.Config{AppName: "Basjoo"}, WithSPAFS(spa))

	for _, route := range []string{"/", "/admin/agents/123", "/index.html"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", route, rec.Code)
		}
		if got := rec.Body.String(); got != "<html>SPA INDEX</html>" {
			t.Fatalf("%s body = %q", route, got)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Fatalf("%s content-type = %q", route, ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache, no-store, must-revalidate" {
			t.Fatalf("%s cache-control = %q", route, cc)
		}
		if rec.Header().Get("Pragma") != "no-cache" {
			t.Fatalf("%s pragma = %q", route, rec.Header().Get("Pragma"))
		}
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/assets/app.js status = %d", rec.Code)
	}
	if got := rec.Body.String(); got != "console.log('app');" {
		t.Fatalf("/assets/app.js body = %q", got)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Fatalf("/assets/app.js cache-control = %q", cc)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/javascript; charset=utf-8" {
		t.Fatalf("/assets/app.js content-type = %q", ct)
	}

	// Static root files are served directly, but .gitkeep is never exposed.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "ico-bytes" {
		t.Fatalf("/favicon.ico = %d %q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.gitkeep", nil))
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "TOP SECRET") {
		// In SPA mode unknown paths fall back to index.html, never .gitkeep.
		if rec.Body.String() != "<html>SPA INDEX</html>" {
			t.Fatalf("/.gitkeep = %d %q", rec.Code, rec.Body.String())
		}
	}

	// Missing assets are 404, never index.html.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/missing.js", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("/assets/missing.js status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "SPA INDEX") {
		t.Fatal("missing asset served index.html")
	}

	// Traversal attempts are rejected and never expose secret.
	for _, rawPath := range []string{"/assets/../secret", "/assets/nested/../../secret", "/../secret"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, requestWithPath(http.MethodGet, rawPath))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d", rawPath, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "TOP SECRET") {
			t.Fatalf("%s leaked secret", rawPath)
		}
	}

	// Non-GET/HEAD to an unknown non-API route is 404 JSON.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/agents/123", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST unknown status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("POST unknown content-type = %q", ct)
	}
}

func TestSPARoutingViaFrontendDir(t *testing.T) {
	clearAssetEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>DISK SPA</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "main.css"), []byte("h1{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(nil, &config.Config{}, WithFrontendDir(dir))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/some/client/route", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "<html>DISK SPA</html>" {
		t.Fatalf("disk SPA fallback = %d %q", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/main.css", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "h1{}" {
		t.Fatalf("disk asset = %d %q", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Fatalf("disk asset cache-control = %q", cc)
	}
}

func TestAPIOnlyFallbackMode(t *testing.T) {
	clearAssetEnv(t)
	h := NewHandler(nil, &config.Config{AppName: "Basjoo"}, WithSPAFS(fstest.MapFS{}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/ status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("/ content-type = %q", ct)
	}
	var welcome struct {
		Message string `json:"message"`
		Version string `json:"version"`
		Docs    string `json:"docs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &welcome); err != nil {
		t.Fatalf("welcome json: %v", err)
	}
	if welcome.Message != "Welcome to Basjoo API" || welcome.Version != "1.0.0" || welcome.Docs != "/docs" {
		t.Fatalf("welcome = %+v", welcome)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/unknown", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("/unknown status = %d", rec.Code)
	}
	var detail struct {
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || detail.Detail != "Not Found" {
		t.Fatalf("/unknown body = %q (%v)", rec.Body.String(), err)
	}

	// A .gitkeep-only SPA must behave like an API-only build.
	gitkeepOnly := NewHandler(nil, &config.Config{AppName: "Basjoo"}, WithSPAFS(fstest.MapFS{".gitkeep": {Data: nil}}))
	rec = httptest.NewRecorder()
	gitkeepOnly.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Welcome to Basjoo API") {
		t.Fatalf(".gitkeep-only root = %d %q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	gitkeepOnly.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.gitkeep", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("/.gitkeep status = %d, want 404", rec.Code)
	}

	// The default embedded SPA may contain built assets or only .gitkeep.
	defaults := NewHandler(nil, &config.Config{AppName: "Basjoo"})
	_, indexErr := fs.Stat(subFS(embeddedSPA, "spa"), "index.html")
	rec = httptest.NewRecorder()
	defaults.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if indexErr == nil {
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") {
			t.Fatalf("default embedded root = %d content-type %q, want 200 text/html", rec.Code, rec.Header().Get("Content-Type"))
		}
	} else if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Welcome to Basjoo API") {
		t.Fatalf("default embedded root = %d %q", rec.Code, rec.Body.String())
	}
}

func TestStaticOverrideOptions(t *testing.T) {
	clearAssetEnv(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sdk.js"), []byte("/* disk sdk */"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(nil, &config.Config{}, WithStaticDir(dir))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sdk.js", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "/* disk sdk */" {
		t.Fatalf("disk sdk override = %d %q", rec.Code, rec.Body.String())
	}

	h2 := NewHandler(nil, &config.Config{}, WithStaticFS(fstest.MapFS{
		"sdk.js": {Data: []byte("/* fs sdk */")},
	}))
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sdk.js", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "/* fs sdk */" {
		t.Fatalf("fs sdk override = %d %q", rec.Code, rec.Body.String())
	}
}

func gzipTestHandler(next http.Handler) http.Handler {
	return GzipMiddleware()(next)
}

func TestGzipMiddleware(t *testing.T) {
	t.Run("compresses large compressible responses", func(t *testing.T) {
		payload := strings.Repeat("abcdefghij", 200)
		for _, contentType := range []string{
			"application/javascript; charset=utf-8",
			"application/json",
			"text/html; charset=utf-8",
			"application/xml",
			"image/svg+xml",
			"font/woff2",
		} {
			h := gzipTestHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", contentType)
				w.Header().Set("Content-Length", "2000")
				_, _ = io.WriteString(w, payload)
			}))
			req := httptest.NewRequest(http.MethodGet, "/large", nil)
			req.Header.Set("Accept-Encoding", "gzip, deflate")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("%s content-encoding = %q", contentType, got)
			}
			if vary := rec.Header().Get("Vary"); !strings.Contains(vary, "Accept-Encoding") {
				t.Fatalf("%s vary = %q", contentType, vary)
			}
			if cl := rec.Header().Get("Content-Length"); cl != "" {
				t.Fatalf("%s content-length not deleted: %q", contentType, cl)
			}
			zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
			if err != nil {
				t.Fatalf("%s gzip reader: %v", contentType, err)
			}
			decoded, err := io.ReadAll(zr)
			_ = zr.Close()
			if err != nil {
				t.Fatalf("%s decode: %v", contentType, err)
			}
			if string(decoded) != payload {
				t.Fatalf("%s decoded body mismatch", contentType)
			}
		}
	})

	t.Run("leaves small responses uncompressed", func(t *testing.T) {
		h := gzipTestHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "tiny body")
		}))
		req := httptest.NewRequest(http.MethodGet, "/small", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("small content-encoding = %q", got)
		}
		if rec.Body.String() != "tiny body" {
			t.Fatalf("small body = %q", rec.Body.String())
		}
	})

	t.Run("leaves PNG uncompressed", func(t *testing.T) {
		payload := bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 500)
		h := gzipTestHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(payload)
		}))
		req := httptest.NewRequest(http.MethodGet, "/img.png", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("png content-encoding = %q", got)
		}
		if !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatal("png body changed")
		}
	})

	t.Run("does not double encode", func(t *testing.T) {
		payload := strings.Repeat("already-encoded-", 100)
		h := gzipTestHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "br")
			_, _ = io.WriteString(w, payload)
		}))
		req := httptest.NewRequest(http.MethodGet, "/encoded", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "br" {
			t.Fatalf("content-encoding = %q", got)
		}
		if rec.Body.String() != payload {
			t.Fatal("already-encoded body changed")
		}
	})

	t.Run("bypasses SSE path and preserves flush", func(t *testing.T) {
		payload := strings.Repeat("data: hello\n\n", 100)
		flushed := false
		h := gzipTestHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			_, _ = io.WriteString(w, payload)
			w.(http.Flusher).Flush()
			flushed = true
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/stream", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if !flushed {
			t.Fatal("handler did not flush")
		}
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("SSE content-encoding = %q", got)
		}
		if rec.Body.String() != payload {
			t.Fatal("SSE body changed")
		}
		if !rec.Flushed {
			t.Fatal("underlying writer was not flushed")
		}
	})

	t.Run("bypasses Accept event-stream", func(t *testing.T) {
		payload := strings.Repeat("event-data", 100)
		h := gzipTestHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, payload)
		}))
		req := httptest.NewRequest(http.MethodGet, "/stream", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		req.Header.Set("Accept", "text/event-stream")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("accept SSE content-encoding = %q", got)
		}
		if rec.Body.String() != payload {
			t.Fatal("accept SSE body changed")
		}
	})

	t.Run("flushes event-stream before threshold", func(t *testing.T) {
		payload := "data: one\n\n"
		h := gzipTestHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w, payload)
			flusher.Flush()
		}))
		req := httptest.NewRequest(http.MethodGet, "/events", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("flushed SSE content-encoding = %q", got)
		}
		if rec.Body.String() != payload {
			t.Fatalf("flushed SSE body = %q", rec.Body.String())
		}
		if !rec.Flushed {
			t.Fatal("flushed SSE not marked flushed")
		}
	})

	t.Run("bypasses websocket upgrade", func(t *testing.T) {
		payload := strings.Repeat("ws-frame", 200)
		h := gzipTestHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, payload)
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/ws/admin", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		req.Header.Set("Upgrade", "websocket")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("upgrade content-encoding = %q", got)
		}
		if rec.Body.String() != payload {
			t.Fatal("upgrade body changed")
		}
	})

	t.Run("bypasses when gzip q=0", func(t *testing.T) {
		payload := strings.Repeat("a", 1000)
		h := gzipTestHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, payload)
		}))
		req := httptest.NewRequest(http.MethodGet, "/no-gzip", nil)
		req.Header.Set("Accept-Encoding", "gzip;q=0, deflate")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("q=0 content-encoding = %q", got)
		}
		if rec.Body.String() != payload {
			t.Fatal("q=0 body changed")
		}
	})

	t.Run("bypasses HEAD", func(t *testing.T) {
		h := gzipTestHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, strings.Repeat("a", 1000))
		}))
		req := httptest.NewRequest(http.MethodHead, "/head", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("HEAD content-encoding = %q", got)
		}
	})

	t.Run("no Accept-Encoding passthrough", func(t *testing.T) {
		payload := strings.Repeat("a", 1000)
		h := gzipTestHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, payload)
		}))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/plain", nil))
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("no accept content-encoding = %q", got)
		}
		if rec.Body.String() != payload {
			t.Fatal("no accept body changed")
		}
	})
}

func TestHostGuardMiddleware(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})

	h := HostGuardMiddleware(" Example.COM , www.example.com:8443\nfoo.example.com ")(okHandler)

	cases := []struct {
		name string
		host string
		path string
		want int
	}{
		{"exact", "example.com", "/", http.StatusOK},
		{"case and port", "EXAMPLE.COM:8080", "/", http.StatusOK},
		{"second domain with port", "www.example.com:8443", "/", http.StatusOK},
		{"newline separated", "foo.example.com", "/", http.StatusOK},
		{"mismatch", "evil.example.com", "/", http.StatusMisdirectedRequest},
		{"empty host", "", "/", http.StatusMisdirectedRequest},
		{"health always allowed", "evil.example.com", "/health", http.StatusOK},
		{"health with port", "evil.example.com:9999", "/health", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Host = tc.host
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if tc.want == http.StatusMisdirectedRequest && rec.Body.Len() != 0 {
				t.Fatalf("421 body = %q, want empty", rec.Body.String())
			}
			if tc.want == http.StatusOK && rec.Body.String() != "ok" {
				t.Fatalf("body = %q", rec.Body.String())
			}
		})
	}

	// Empty server domain is a passthrough.
	open := HostGuardMiddleware("")(okHandler)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "anything.invalid"
	rec := httptest.NewRecorder()
	open.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty server domain status = %d", rec.Code)
	}
}

func TestSecurityHeadersMiddleware(t *testing.T) {
	h := SecurityHeadersMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))

	t.Run("http", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com/", nil))
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q", got)
		}
		if got := rec.Header().Get("X-Frame-Options"); got != "SAMEORIGIN" {
			t.Fatalf("X-Frame-Options = %q", got)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != "strict-origin-when-cross-origin" {
			t.Fatalf("Referrer-Policy = %q", got)
		}
		if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
			t.Fatalf("HSTS over HTTP = %q", got)
		}
	})

	t.Run("https", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://example.com/", nil)
		req.TLS = &tls.ConnectionState{}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Strict-Transport-Security"); got != "max-age=31536000" {
			t.Fatalf("HSTS = %q", got)
		}
		for _, name := range []string{"X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy"} {
			if rec.Header().Get(name) == "" {
				t.Fatalf("missing %s", name)
			}
		}
	})
}

func generateSelfSignedCert(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"localhost"},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func TestResolveTLSFiles(t *testing.T) {
	t.Run("missing dir and empty dir", func(t *testing.T) {
		if got := ResolveTLSFiles(filepath.Join(t.TempDir(), "missing")); got.Enabled || got.Warning != "" {
			t.Fatalf("missing dir = %+v", got)
		}
		if got := ResolveTLSFiles(t.TempDir()); got.Enabled || got.Warning != "" {
			t.Fatalf("empty dir = %+v", got)
		}
		if got := ResolveTLSFiles(""); got.Enabled || got.Warning != "" {
			t.Fatalf("empty path = %+v", got)
		}
	})

	t.Run("fullchain and key", func(t *testing.T) {
		dir := t.TempDir()
		cert, key := generateSelfSignedCert(t)
		certPath := filepath.Join(dir, "fullchain.pem")
		keyPath := filepath.Join(dir, "key.pem")
		if err := os.WriteFile(certPath, cert, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyPath, key, 0o600); err != nil {
			t.Fatal(err)
		}
		got := ResolveTLSFiles(dir)
		if !got.Enabled || got.Warning != "" {
			t.Fatalf("resolved = %+v", got)
		}
		if got.CertPath != certPath || got.KeyPath != keyPath {
			t.Fatalf("paths = %+v", got)
		}
	})

	t.Run("cert and privkey fallback", func(t *testing.T) {
		dir := t.TempDir()
		cert, key := generateSelfSignedCert(t)
		certPath := filepath.Join(dir, "cert.pem")
		keyPath := filepath.Join(dir, "privkey.pem")
		if err := os.WriteFile(certPath, cert, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyPath, key, 0o600); err != nil {
			t.Fatal(err)
		}
		got := ResolveTLSFiles(dir)
		if !got.Enabled || got.Warning != "" {
			t.Fatalf("resolved = %+v", got)
		}
		if got.CertPath != certPath || got.KeyPath != keyPath {
			t.Fatalf("paths = %+v", got)
		}
	})

	t.Run("fullchain preferred when both exist", func(t *testing.T) {
		dir := t.TempDir()
		cert, key := generateSelfSignedCert(t)
		certPath := filepath.Join(dir, "fullchain.pem")
		if err := os.WriteFile(certPath, cert, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cert.pem"), []byte("not a cert"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "key.pem"), key, 0o600); err != nil {
			t.Fatal(err)
		}
		got := ResolveTLSFiles(dir)
		if !got.Enabled || got.CertPath != certPath {
			t.Fatalf("resolved = %+v", got)
		}
	})

	t.Run("partial and corrupt files warn", func(t *testing.T) {
		partial := t.TempDir()
		cert, _ := generateSelfSignedCert(t)
		if err := os.WriteFile(filepath.Join(partial, "cert.pem"), cert, 0o644); err != nil {
			t.Fatal(err)
		}
		got := ResolveTLSFiles(partial)
		if got.Enabled || got.Warning == "" {
			t.Fatalf("partial = %+v", got)
		}

		corrupt := t.TempDir()
		if err := os.WriteFile(filepath.Join(corrupt, "fullchain.pem"), []byte("corrupt cert"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(corrupt, "key.pem"), []byte("corrupt key"), 0o600); err != nil {
			t.Fatal(err)
		}
		got = ResolveTLSFiles(corrupt)
		if got.Enabled || got.Warning == "" {
			t.Fatalf("corrupt = %+v", got)
		}

		mismatch := t.TempDir()
		cert2, _ := generateSelfSignedCert(t)
		_, key2 := generateSelfSignedCert(t)
		if err := os.WriteFile(filepath.Join(mismatch, "fullchain.pem"), cert2, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mismatch, "key.pem"), key2, 0o600); err != nil {
			t.Fatal(err)
		}
		got = ResolveTLSFiles(mismatch)
		if got.Enabled || got.Warning == "" {
			t.Fatalf("mismatch = %+v", got)
		}
	})
}

func TestBuildTLSConfig(t *testing.T) {
	dir := t.TempDir()
	cert, key := generateSelfSignedCert(t)
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, cert, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, key, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := BuildTLSConfig(certPath, keyPath)
	if err != nil {
		t.Fatalf("BuildTLSConfig: %v", err)
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("MinVersion = %x", cfg.MinVersion)
	}
	if len(cfg.Certificates) != 1 {
		t.Fatalf("Certificates = %d", len(cfg.Certificates))
	}
	if _, err := BuildTLSConfig(certPath, filepath.Join(dir, "missing.pem")); err == nil {
		t.Fatal("expected error for missing key")
	}
}

func TestHTTPSRedirectHandler(t *testing.T) {
	t.Run("health bypasses redirect", func(t *testing.T) {
		h := HTTPSRedirectHandler("example.com", 8443, nil)
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.Host = "evil.example.net"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("/health status = %d", rec.Code)
		}
		var body struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Status != "healthy" {
			t.Fatalf("/health body = %q (%v)", rec.Body.String(), err)
		}

		customHealth := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "custom-health")
		})
		h = HTTPSRedirectHandler("", 443, customHealth)
		req = httptest.NewRequest(http.MethodGet, "/health", nil)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "custom-health" {
			t.Fatalf("custom health = %d %q", rec.Code, rec.Body.String())
		}
	})

	t.Run("redirects default port", func(t *testing.T) {
		for _, port := range []int{0, 443} {
			h := HTTPSRedirectHandler("", port, nil)
			req := httptest.NewRequest(http.MethodGet, "/foo/bar?x=1", nil)
			req.Host = "Example.COM:8080"
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusMovedPermanently {
				t.Fatalf("port %d status = %d", port, rec.Code)
			}
			if got := rec.Header().Get("Location"); got != "https://example.com/foo/bar?x=1" {
				t.Fatalf("port %d location = %q", port, got)
			}
		}
	})

	t.Run("redirects custom port", func(t *testing.T) {
		h := HTTPSRedirectHandler("", 8443, nil)
		req := httptest.NewRequest(http.MethodGet, "/path?q=a%20b", nil)
		req.Host = "example.com:8080"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMovedPermanently {
			t.Fatalf("status = %d", rec.Code)
		}
		if got := rec.Header().Get("Location"); got != "https://example.com:8443/path?q=a%20b" {
			t.Fatalf("location = %q", got)
		}
	})

	t.Run("server domain allowlist and first domain target", func(t *testing.T) {
		h := HTTPSRedirectHandler("Example.com, www.example.com", 8443, nil)

		req := httptest.NewRequest(http.MethodGet, "/console?tab=1", nil)
		req.Host = "WWW.EXAMPLE.COM:9000"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMovedPermanently {
			t.Fatalf("allowed status = %d", rec.Code)
		}
		if got := rec.Header().Get("Location"); got != "https://example.com:8443/console?tab=1" {
			t.Fatalf("allowed location = %q", got)
		}

		req = httptest.NewRequest(http.MethodGet, "/console", nil)
		req.Host = "evil.example.net"
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMisdirectedRequest {
			t.Fatalf("disallowed status = %d", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("disallowed body = %q", rec.Body.String())
		}
	})

	t.Run("health only for GET and HEAD", func(t *testing.T) {
		h := HTTPSRedirectHandler("", 443, nil)
		req := httptest.NewRequest(http.MethodHead, "/health", nil)
		req.Host = "example.com"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD /health status = %d", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("HEAD /health body = %q", rec.Body.String())
		}
	})
}
