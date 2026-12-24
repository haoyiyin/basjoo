// Package web serves Basjoo's embedded web assets, optional built SPA and the
// pure-Go replacement for the legacy nginx static/edge tiers.
package web

import (
	"embed"
	"encoding/json"
	"fmt"
	"html"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/haoyiyin/basjoo/internal/config"
)

//go:embed all:spa
var embeddedSPA embed.FS

//go:embed static/*
var embeddedStatic embed.FS

// Option configures asset resolution for NewHandler.
type Option func(*options)

type options struct {
	frontendDir string
	staticDir   string
	spaFS       fs.FS
	staticFS    fs.FS
}

// WithFrontendDir overrides the SPA directory on disk.
func WithFrontendDir(dir string) Option {
	return func(o *options) {
		o.frontendDir = dir
	}
}

// WithStaticDir overrides the directory containing sdk.js, widget-demo.html
// and basjoo-logo.png on disk.
func WithStaticDir(dir string) Option {
	return func(o *options) {
		o.staticDir = dir
	}
}

// WithSPAFS supplies a custom SPA filesystem (already rooted at the SPA
// directory, e.g. containing index.html and assets/).
func WithSPAFS(fsys fs.FS) Option {
	return func(o *options) {
		o.spaFS = fsys
	}
}

// WithStaticFS supplies a custom static filesystem (already rooted at the
// directory containing sdk.js, widget-demo.html and basjoo-logo.png).
func WithStaticFS(fsys fs.FS) Option {
	return func(o *options) {
		o.staticFS = fsys
	}
}

type emptyFS struct{}

func (emptyFS) Open(string) (fs.File, error) { return nil, fs.ErrNotExist }

type webHandler struct {
	api       http.Handler
	appName   string
	spaFS     fs.FS
	staticFS  fs.FS
	staticDir string
}

// NewHandler composes the HTTP serving layer: API passthrough, embedded static
// assets, docs/OpenAPI, SPA fallback with immutable assets, and the gzip,
// security-header and host-guard middleware stack.
func NewHandler(apiHandler http.Handler, cfg *config.Config, opts ...Option) http.Handler {
	appName := "Basjoo"
	serverDomain := ""
	if cfg != nil {
		if strings.TrimSpace(cfg.AppName) != "" {
			appName = cfg.AppName
		}
		serverDomain = cfg.ServerDomain
	}

	o := options{
		frontendDir: os.Getenv("FRONTEND_DIST_DIR"),
		staticDir:   os.Getenv("STATIC_DIR"),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	spaFS := o.spaFS
	if spaFS == nil {
		spaFS = subFS(embeddedSPA, "spa")
	} else {
		spaFS = rootOrNested(spaFS, "spa", "index.html")
	}
	if o.frontendDir != "" {
		if info, err := os.Stat(o.frontendDir); err == nil && info.IsDir() {
			spaFS = os.DirFS(o.frontendDir)
		}
	}

	staticFS := o.staticFS
	if staticFS == nil {
		staticFS = subFS(embeddedStatic, "static")
	} else {
		staticFS = rootOrNested(staticFS, "static", "sdk.js")
	}

	handler := &webHandler{
		api:       apiHandler,
		appName:   appName,
		spaFS:     spaFS,
		staticFS:  staticFS,
		staticDir: o.staticDir,
	}

	var h http.Handler = handler
	h = GzipMiddleware()(h)
	h = SecurityHeadersMiddleware()(h)
	h = HostGuardMiddleware(serverDomain)(h)
	return h
}

func subFS(root fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(root, dir)
	if err != nil {
		return emptyFS{}
	}
	return sub
}

// rootOrNested accepts custom test filesystems rooted at the asset directory
// or, for convenience, containing the embedded-style nested directory.
func rootOrNested(custom fs.FS, nestedDir, marker string) fs.FS {
	if custom == nil {
		return emptyFS{}
	}
	if _, err := fs.Stat(custom, marker); err == nil {
		return custom
	}
	if _, err := fs.Stat(custom, path.Join(nestedDir, marker)); err == nil {
		return subFS(custom, nestedDir)
	}
	return custom
}

func (h *webHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	urlPath := r.URL.Path

	if urlPath == "/api" {
		target := "/api/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		w.Header().Set("Location", target)
		w.WriteHeader(http.StatusPermanentRedirect)
		return
	}

	if strings.HasPrefix(urlPath, "/api/") || urlPath == "/health" {
		if h.api == nil {
			writeJSONResponse(w, r, http.StatusNotFound, struct {
				Detail string `json:"detail"`
			}{Detail: "Not Found"})
			return
		}
		h.api.ServeHTTP(w, r)
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeNotFound(w, r)
		return
	}

	switch urlPath {
	case "/sdk.js":
		h.serveStatic(w, r, "sdk.js", "application/javascript; charset=utf-8", "public, max-age=300", true)
		return
	case "/basjoo-logo.png", "/logo.png":
		h.serveStatic(w, r, "basjoo-logo.png", "image/png", "public, max-age=86400", true)
		return
	case "/widget-demo":
		h.serveStatic(w, r, "widget-demo.html", "text/html; charset=utf-8", "no-cache, no-store, must-revalidate", false)
		return
	case "/docs":
		h.serveDocs(w, r)
		return
	case "/openapi.json":
		h.serveOpenAPI(w, r)
		return
	}

	if strings.HasPrefix(urlPath, "/assets/") {
		h.serveAsset(w, r, urlPath)
		return
	}

	h.serveSPA(w, r, urlPath)
}

// ReadStaticAsset reads one bare static-asset filename, preferring
// staticDir on disk when supplied and otherwise the embedded static assets.
// Names containing a path separator or traversal segment are rejected.
func ReadStaticAsset(name, staticDir string) ([]byte, string, error) {
	if strings.TrimSpace(name) == "" || name == "." || name == ".." ||
		strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return nil, "", fmt.Errorf("invalid static asset name: %q", name)
	}
	if staticDir != "" {
		if data, err := os.ReadFile(filepath.Join(staticDir, name)); err == nil {
			return data, contentTypeForPath(name), nil
		}
	}
	data, err := fs.ReadFile(subFS(embeddedStatic, "static"), name)
	if err != nil {
		return nil, "", err
	}
	return data, contentTypeForPath(name), nil
}

func (h *webHandler) serveStatic(w http.ResponseWriter, r *http.Request, name, contentType, cacheControl string, cors bool) {
	data, err := h.readStatic(name)
	if err != nil {
		writeNotFound(w, r)
		return
	}
	serveBytes(w, r, data, contentType, cacheControl, cors)
}

func (h *webHandler) readStatic(name string) ([]byte, error) {
	if h.staticDir != "" {
		if data, err := os.ReadFile(filepath.Join(h.staticDir, name)); err == nil {
			return data, nil
		}
	}
	if h.staticFS == nil {
		return nil, fs.ErrNotExist
	}
	return fs.ReadFile(h.staticFS, name)
}

func (h *webHandler) serveDocs(w http.ResponseWriter, r *http.Request) {
	title := html.EscapeString(h.appName)
	page := fmt.Sprintf(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>%s API Docs</title>
</head>
<body>
<h1>%s API</h1>
<p>Basjoo API documentation and machine-readable specification.</p>
<ul>
<li><a href="/openapi.json">OpenAPI specification (/openapi.json)</a></li>
<li><a href="/health">Health check (/health)</a></li>
<li>REST API under <code>/api/v1</code></li>
<li><a href="/sdk.js">Widget SDK (/sdk.js)</a></li>
</ul>
</body>
</html>
`, title, title)
	serveBytes(w, r, []byte(page), "text/html; charset=utf-8", "no-cache, no-store, must-revalidate", false)
}

func (h *webHandler) serveOpenAPI(w http.ResponseWriter, r *http.Request) {
	doc := map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":   h.appName,
			"version": "1.0.0",
		},
		"paths": map[string]any{
			"/health": map[string]any{
				"get": map[string]any{
					"summary": "Health check",
					"responses": map[string]any{
						"200": map[string]any{
							"description": "OK",
							"content": map[string]any{
								"application/json": map[string]any{
									"schema": map[string]any{
										"type": "object",
										"properties": map[string]any{
											"status": map[string]any{"type": "string"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		writeNotFound(w, r)
		return
	}
	serveBytes(w, r, data, "application/json", "no-cache", false)
}

func (h *webHandler) serveAsset(w http.ResponseWriter, r *http.Request, urlPath string) {
	raw := strings.TrimPrefix(urlPath, "/assets/")
	if raw == "" {
		writeNotFound(w, r)
		return
	}
	for _, segment := range strings.Split(raw, "/") {
		if segment == ".." {
			writeNotFound(w, r)
			return
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." ||
		strings.HasPrefix(cleaned, "../") ||
		strings.HasPrefix(cleaned, "/") ||
		strings.Contains(cleaned, "\\") {
		writeNotFound(w, r)
		return
	}
	rel := "assets/" + cleaned
	data, ok := h.readSPAFile(rel)
	if !ok {
		writeNotFound(w, r)
		return
	}
	serveBytes(w, r, data, contentTypeForPath(rel), "public, max-age=31536000, immutable", false)
}

func (h *webHandler) serveSPA(w http.ResponseWriter, r *http.Request, urlPath string) {
	rel, valid := safeRelativePath(urlPath)
	if !valid {
		writeNotFound(w, r)
		return
	}
	if rel != "" {
		if data, ok := h.readSPAFile(rel); ok {
			cacheControl := "public, max-age=300"
			if strings.EqualFold(path.Ext(rel), ".html") {
				cacheControl = "no-cache, no-store, must-revalidate"
				w.Header().Set("Pragma", "no-cache")
			}
			serveBytes(w, r, data, contentTypeForPath(rel), cacheControl, false)
			return
		}
	}

	if index, ok := h.readSPAFile("index.html"); ok {
		w.Header().Set("Pragma", "no-cache")
		serveBytes(w, r, index, "text/html; charset=utf-8", "no-cache, no-store, must-revalidate", false)
		return
	}

	if urlPath == "/" {
		writeJSONResponse(w, r, http.StatusOK, struct {
			Message string `json:"message"`
			Version string `json:"version"`
			Docs    string `json:"docs"`
		}{
			Message: fmt.Sprintf("Welcome to %s API", h.appName),
			Version: "1.0.0",
			Docs:    "/docs",
		})
		return
	}
	writeNotFound(w, r)
}

func safeRelativePath(urlPath string) (string, bool) {
	if urlPath == "" || urlPath == "/" {
		return "", true
	}
	if !strings.HasPrefix(urlPath, "/") {
		return "", false
	}
	raw := strings.TrimPrefix(urlPath, "/")
	for _, segment := range strings.Split(raw, "/") {
		if segment == ".." {
			return "", false
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." {
		return "", true
	}
	if cleaned == ".." ||
		strings.HasPrefix(cleaned, "../") ||
		strings.HasPrefix(cleaned, "/") ||
		strings.Contains(cleaned, "\\") {
		return "", false
	}
	return cleaned, true
}

func (h *webHandler) readSPAFile(name string) ([]byte, bool) {
	if h.spaFS == nil || name == "" || !fs.ValidPath(name) {
		return nil, false
	}
	if path.Base(name) == ".gitkeep" {
		return nil, false
	}
	info, err := fs.Stat(h.spaFS, name)
	if err != nil || info.IsDir() {
		return nil, false
	}
	data, err := fs.ReadFile(h.spaFS, name)
	if err != nil {
		return nil, false
	}
	return data, true
}

func serveBytes(w http.ResponseWriter, r *http.Request, data []byte, contentType, cacheControl string, cors bool) {
	header := w.Header()
	header.Set("Content-Type", contentType)
	if cacheControl != "" {
		header.Set("Cache-Control", cacheControl)
	}
	if cors {
		header.Set("Access-Control-Allow-Origin", "*")
	}
	header.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func writeNotFound(w http.ResponseWriter, r *http.Request) {
	writeJSONResponse(w, r, http.StatusNotFound, struct {
		Detail string `json:"detail"`
	}{Detail: "Not Found"})
}

func contentTypeForPath(name string) string {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json", ".map":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".xml":
		return "application/xml"
	case ".txt":
		return "text/plain; charset=utf-8"
	}
	if contentType := mime.TypeByExtension(ext); contentType != "" {
		return contentType
	}
	return "application/octet-stream"
}

func appendVaryHeader(header http.Header, value string) {
	existing := header.Get("Vary")
	if existing == "" {
		header.Set("Vary", value)
		return
	}
	for _, item := range strings.Split(existing, ",") {
		if strings.EqualFold(strings.TrimSpace(item), value) {
			return
		}
	}
	header.Set("Vary", existing+", "+value)
}
