// Command basjoo-browser is an optional, lightweight headless browser sidecar
// for the Basjoo crawler. Chromium is launched lazily on the first render
// request and shut down automatically after an idle period, so an unused
// sidecar only costs the Go process itself.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	pathpkg "path"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	readability "codeberg.org/readeck/go-readability/v2"
	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/chromedp/chromedp"
	xhtml "golang.org/x/net/html"

	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/models"
)

const (
	defaultPort             = 8001
	defaultIdleTimeout      = 300 * time.Second
	defaultMaxConcurrency   = 2
	defaultMinContentChars  = 200
	defaultFetchTimeout     = 30
	maxFetchTimeoutSeconds  = 120
	defaultDiscoverPages    = 10
	maxDiscoverPages        = 200
	maxRedirects            = 10
	maxResponseBodyBytes    = 10 * 1024 * 1024
	fallbackMinContentChars = 10
	browserUserAgent        = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
	healthcheckTimeout      = 5 * time.Second
	browserShutdownTimeout  = 10 * time.Second
	browserIdleTickMax      = 15 * time.Second
)

// Config holds the sidecar's environment-driven configuration.
type Config struct {
	Port            int
	SSRFEnabled     bool
	IdleTimeout     time.Duration
	MaxConcurrency  int
	ChromeBin       string
	MinContentChars int
}

func loadConfig() Config {
	port := envInt("PORT", 0)
	if port == 0 {
		port = envInt("BROWSER_PORT", defaultPort)
	}
	if port <= 0 || port > 65535 {
		port = defaultPort
	}

	idleSeconds := envInt("BROWSER_IDLE_TIMEOUT_SECONDS", int(defaultIdleTimeout/time.Second))
	if idleSeconds <= 0 {
		idleSeconds = int(defaultIdleTimeout / time.Second)
	}
	maxConcurrency := envInt("BROWSER_MAX_CONCURRENCY", defaultMaxConcurrency)
	if maxConcurrency <= 0 {
		maxConcurrency = defaultMaxConcurrency
	}
	minChars := envInt("BROWSER_MIN_CONTENT_CHARS", defaultMinContentChars)
	if minChars <= 0 {
		minChars = defaultMinContentChars
	}

	return Config{
		Port:            port,
		SSRFEnabled:     envBool("SSRF_PROTECTION_ENABLED", false),
		IdleTimeout:     time.Duration(idleSeconds) * time.Second,
		MaxConcurrency:  maxConcurrency,
		ChromeBin:       strings.TrimSpace(os.Getenv("CHROME_BIN")),
		MinContentChars: minChars,
	}
}

func envInt(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}

func envBool(name string, fallback bool) bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	if raw == "" {
		return fallback
	}
	switch raw {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

// browserRuntime is the minimal contract BrowserPool needs from a headless
// browser implementation. Tests inject a deterministic fake through it.
type browserRuntime interface {
	RenderHTML(ctx context.Context, rawURL string) (finalURL, htmlContent string, err error)
	Close()
}

type runtimeFactory func() (browserRuntime, error)

// BrowserPool lazily creates one shared browser runtime, limits concurrent
// renders, and tears the runtime down after an idle period.
type BrowserPool struct {
	idleTimeout    time.Duration
	maxConcurrency int
	factory        runtimeFactory

	mu       sync.Mutex
	runtime  browserRuntime
	active   int
	lastUsed time.Time

	sem       chan struct{}
	stopCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// NewBrowserPool builds a pool backed by chromedp's shared browser allocator.
func NewBrowserPool(cfg Config) *BrowserPool {
	return newBrowserPool(cfg, nil)
}

func newBrowserPool(cfg Config, factory runtimeFactory) *BrowserPool {
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultIdleTimeout
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = defaultMaxConcurrency
	}
	if cfg.MinContentChars <= 0 {
		cfg.MinContentChars = defaultMinContentChars
	}
	if factory == nil {
		factory = func() (browserRuntime, error) {
			return newChromeRuntime(cfg.ChromeBin)
		}
	}
	p := &BrowserPool{
		idleTimeout:    cfg.IdleTimeout,
		maxConcurrency: cfg.MaxConcurrency,
		factory:        factory,
		sem:            make(chan struct{}, cfg.MaxConcurrency),
		stopCh:         make(chan struct{}),
	}
	p.wg.Add(1)
	go p.idleLoop()
	return p
}

func (p *BrowserPool) idleInterval() time.Duration {
	interval := p.idleTimeout / 2
	if interval <= 0 {
		interval = time.Millisecond
	}
	if interval > browserIdleTickMax {
		interval = browserIdleTickMax
	}
	return interval
}

func (p *BrowserPool) idleLoop() {
	defer p.wg.Done()
	ticker := time.NewTicker(p.idleInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			p.reapIdle()
		case <-p.stopCh:
			return
		}
	}
}

func (p *BrowserPool) reapIdle() {
	p.mu.Lock()
	if p.runtime != nil && p.active == 0 && !p.lastUsed.IsZero() &&
		time.Since(p.lastUsed) >= p.idleTimeout {
		rt := p.runtime
		p.runtime = nil
		p.lastUsed = time.Time{}
		p.mu.Unlock()
		rt.Close()
		return
	}
	p.mu.Unlock()
}

func (p *BrowserPool) ensureRuntime() (browserRuntime, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.runtime != nil {
		return p.runtime, nil
	}
	rt, err := p.factory()
	if err != nil {
		return nil, err
	}
	p.runtime = rt
	p.lastUsed = time.Now()
	return rt, nil
}

// RenderHTML renders rawURL using the lazily created shared browser.
func (p *BrowserPool) RenderHTML(ctx context.Context, rawURL string) (string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
	defer func() { <-p.sem }()

	p.mu.Lock()
	p.active++
	p.lastUsed = time.Now()
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.active--
		p.lastUsed = time.Now()
		p.mu.Unlock()
	}()

	rt, err := p.ensureRuntime()
	if err != nil {
		return "", "", err
	}
	return rt.RenderHTML(ctx, rawURL)
}

// Active reports whether a browser runtime currently exists.
func (p *BrowserPool) Active() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.runtime != nil
}

// Close stops the idle watcher and closes any active browser runtime.
func (p *BrowserPool) Close() {
	p.closeOnce.Do(func() {
		close(p.stopCh)
		p.wg.Wait()
		p.mu.Lock()
		rt := p.runtime
		p.runtime = nil
		p.mu.Unlock()
		if rt != nil {
			rt.Close()
		}
	})
}

// chromeRuntime wraps one chromedp ExecAllocator plus its shared browser.
type chromeRuntime struct {
	allocCtx    context.Context
	allocCancel context.CancelFunc

	mu            sync.Mutex
	browserCtx    context.Context
	browserCancel context.CancelFunc
	closed        bool
}

func newChromeRuntime(chromeBin string) (*chromeRuntime, error) {
	opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	opts = append(opts,
		chromedp.Flag("headless", true),
		chromedp.Flag("no-sandbox", true),
		chromedp.Flag("disable-gpu", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("disable-extensions", true),
	)
	if strings.TrimSpace(chromeBin) != "" {
		opts = append(opts, chromedp.ExecPath(strings.TrimSpace(chromeBin)))
	}
	allocCtx, allocCancel := chromedp.NewExecAllocator(context.Background(), opts...)
	return &chromeRuntime{allocCtx: allocCtx, allocCancel: allocCancel}, nil
}

func (r *chromeRuntime) ensureBrowser() (context.Context, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errors.New("browser runtime closed")
	}
	if r.browserCtx != nil {
		return r.browserCtx, nil
	}
	browserCtx, browserCancel := chromedp.NewContext(r.allocCtx)
	// Run once without a timeout to allocate the shared browser and its first
	// target. Later renders create child tabs on this same browser.
	if err := chromedp.Do(browserCtx); err != nil {
		browserCancel()
		return nil, fmt.Errorf("start browser: %w", err)
	}
	r.browserCtx = browserCtx
	r.browserCancel = browserCancel
	return browserCtx, nil
}

func (r *chromeRuntime) RenderHTML(ctx context.Context, rawURL string) (string, string, error) {
	baseCtx, err := r.ensureBrowser()
	if err != nil {
		return "", "", err
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}

	tabCtx, tabCancel := chromedp.NewContext(baseCtx)
	defer tabCancel()

	actionCtx := tabCtx
	cancelAction := func() {}
	if deadline, ok := ctx.Deadline(); ok {
		actionCtx, cancelAction = context.WithDeadline(tabCtx, deadline)
	} else {
		actionCtx, cancelAction = context.WithCancel(tabCtx)
	}
	defer cancelAction()
	stop := context.AfterFunc(ctx, cancelAction)
	defer stop()

	if err := chromedp.Do(actionCtx, chromedp.Navigate(rawURL)); err != nil {
		return "", "", err
	}
	finalURL, err := chromedp.Run(actionCtx, chromedp.Location())
	if err != nil {
		return "", "", err
	}
	htmlContent, err := chromedp.Run(actionCtx, chromedp.OuterHTML(chromedp.CSS("html")))
	if err != nil {
		return finalURL, "", err
	}
	if strings.TrimSpace(finalURL) == "" {
		finalURL = rawURL
	}
	return finalURL, htmlContent, nil
}

func (r *chromeRuntime) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	browserCancel := r.browserCancel
	allocCancel := r.allocCancel
	r.browserCtx = nil
	r.browserCancel = nil
	r.allocCancel = nil
	r.mu.Unlock()

	if browserCancel != nil {
		browserCancel()
	}
	if allocCancel != nil {
		allocCancel()
	}
}

// ---- HTTP wire types ----

type fetchRequest struct {
	URL     string `json:"url"`
	Timeout int    `json:"timeout"`
}

type fetchResponse struct {
	Success     bool           `json:"success"`
	URL         string         `json:"url"`
	FinalURL    string         `json:"final_url"`
	Title       string         `json:"title"`
	Content     string         `json:"content"`
	ContentHash string         `json:"content_hash"`
	Error       string         `json:"error"`
	Metadata    map[string]any `json:"metadata"`
}

type discoverRequest struct {
	URL      string `json:"url"`
	MaxDepth int    `json:"max_depth"`
	MaxPages int    `json:"max_pages"`
}

type discoveredURL struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	Depth int    `json:"depth"`
}

type discoverResponse struct {
	URLs       []discoveredURL `json:"urls"`
	Discovered int             `json:"discovered"`
	Error      string          `json:"error,omitempty"`
}

type healthResponse struct {
	Status             string `json:"status"`
	BrowserActive      bool   `json:"browser_active"`
	IdleTimeoutSeconds int    `json:"idle_timeout_seconds"`
}

type appServer struct {
	cfg        Config
	pool       *BrowserPool
	httpClient *http.Client
}

func newAppServer(cfg Config, pool *BrowserPool) *appServer {
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultIdleTimeout
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = defaultMaxConcurrency
	}
	if cfg.MinContentChars <= 0 {
		cfg.MinContentChars = defaultMinContentChars
	}
	return &appServer{
		cfg:        cfg,
		pool:       pool,
		httpClient: newSafeHTTPClient(cfg.SSRFEnabled),
	}
}

func newSafeHTTPClient(ssrfEnabled bool) *http.Client {
	transport := &http.Transport{
		DialContext:           crawler.SafeDialContext(ssrfEnabled),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          20,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("stopped after %d redirects", maxRedirects)
			}
			safe, reason := crawler.ValidateURLSafe(req.URL.String(), ssrfEnabled)
			if !safe {
				return fmt.Errorf("unsafe redirect target: %s", reason)
			}
			return nil
		},
	}
}

func (s *appServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/fetch", s.handleFetch)
	mux.HandleFunc("/discover", s.handleDiscover)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *appServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"detail": "Method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, healthResponse{
		Status:             "healthy",
		BrowserActive:      s.pool != nil && s.pool.Active(),
		IdleTimeoutSeconds: int(s.cfg.IdleTimeout / time.Second),
	})
}

func fetchFailure(rawURL, finalURL, message string, metadata map[string]any) fetchResponse {
	if finalURL == "" {
		finalURL = rawURL
	}
	if metadata == nil {
		metadata = map[string]any{"url": rawURL}
	}
	return fetchResponse{
		Success:  false,
		URL:      rawURL,
		FinalURL: finalURL,
		Error:    message,
		Metadata: metadata,
	}
}

func fetchSuccess(rawURL, finalURL, title, content, method string, statusCode, contentLength int, contentType string) fetchResponse {
	if finalURL == "" {
		finalURL = rawURL
	}
	metadata := map[string]any{
		"url":            rawURL,
		"final_url":      finalURL,
		"status_code":    statusCode,
		"content_type":   contentType,
		"content_length": contentLength,
		"method":         method,
		"fetched_at":     time.Now().UTC().Format(time.RFC3339Nano),
	}
	return fetchResponse{
		Success:     true,
		URL:         rawURL,
		FinalURL:    finalURL,
		Title:       title,
		Content:     content,
		ContentHash: models.ComputeContentHash(content),
		Error:       "",
		Metadata:    metadata,
	}
}

func (s *appServer) handleFetch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"detail": "Method not allowed"})
		return
	}
	var req fetchRequest
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := decoder.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, fetchFailure(req.URL, req.URL, "Invalid request body: "+err.Error(), nil))
		return
	}
	safe, reason := crawler.ValidateURLSafe(req.URL, s.cfg.SSRFEnabled)
	if !safe {
		writeJSON(w, http.StatusBadRequest, fetchFailure(req.URL, req.URL, "Unsafe URL: "+reason, map[string]any{"url": req.URL}))
		return
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultFetchTimeout
	}
	if timeout > maxFetchTimeoutSeconds {
		timeout = maxFetchTimeoutSeconds
	}
	writeJSON(w, http.StatusOK, s.fetchURL(r.Context(), req.URL, timeout))
}

func (s *appServer) handleDiscover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"detail": "Method not allowed"})
		return
	}
	var req discoverRequest
	decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := decoder.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, discoverResponse{
			URLs:  []discoveredURL{},
			Error: "Invalid request body: " + err.Error(),
		})
		return
	}
	safe, reason := crawler.ValidateURLSafe(req.URL, s.cfg.SSRFEnabled)
	if !safe {
		writeJSON(w, http.StatusBadRequest, discoverResponse{
			URLs:  []discoveredURL{},
			Error: "Unsafe URL: " + reason,
		})
		return
	}

	maxDepth := req.MaxDepth
	if maxDepth == 0 {
		maxDepth = 1
	}
	if maxDepth < 1 {
		maxDepth = 1
	}
	if maxDepth > 5 {
		maxDepth = 5
	}
	maxPages := req.MaxPages
	if maxPages == 0 {
		maxPages = defaultDiscoverPages
	}
	if maxPages < 1 {
		maxPages = 1
	}
	if maxPages > maxDiscoverPages {
		maxPages = maxDiscoverPages
	}

	results := s.discover(r.Context(), req.URL, maxDepth, maxPages)
	writeJSON(w, http.StatusOK, discoverResponse{
		URLs:       results,
		Discovered: len(results),
	})
}

// ---- page fetching and extraction ----

type renderedPage struct {
	finalURL    string
	html        string
	contentType string
	statusCode  int
}

type rawHTTPResponse struct {
	body        []byte
	statusCode  int
	finalURL    string
	contentType string
}

func (s *appServer) renderPage(ctx context.Context, rawURL string, timeout time.Duration) (renderedPage, error) {
	if s.pool == nil {
		return renderedPage{}, errors.New("browser pool is not configured")
	}
	renderCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	finalURL, htmlContent, err := s.pool.RenderHTML(renderCtx, rawURL)
	if err != nil {
		return renderedPage{}, err
	}
	if strings.TrimSpace(htmlContent) == "" {
		return renderedPage{}, errors.New("browser returned empty HTML")
	}
	if strings.TrimSpace(finalURL) == "" {
		finalURL = rawURL
	}
	if safe, reason := crawler.ValidateURLSafe(finalURL, s.cfg.SSRFEnabled); !safe {
		return renderedPage{}, fmt.Errorf("Unsafe URL: %s", reason)
	}
	return renderedPage{
		finalURL:    finalURL,
		html:        htmlContent,
		contentType: "text/html",
		statusCode:  http.StatusOK,
	}, nil
}

func (s *appServer) fetchHTTP(ctx context.Context, rawURL string, timeout time.Duration) (*rawHTTPResponse, error) {
	safe, reason := crawler.ValidateURLSafe(rawURL, s.cfg.SSRFEnabled)
	if !safe {
		return nil, fmt.Errorf("Unsafe URL: %s", reason)
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9,zh-CN;q=0.8,zh;q=0.7")

	client := s.httpClient
	if client == nil {
		client = newSafeHTTPClient(s.cfg.SSRFEnabled)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxResponseBodyBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxResponseBodyBytes {
		return nil, fmt.Errorf("response body exceeds %d bytes", maxResponseBodyBytes)
	}
	finalURL := rawURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	return &rawHTTPResponse{
		body:        body,
		statusCode:  resp.StatusCode,
		finalURL:    finalURL,
		contentType: resp.Header.Get("Content-Type"),
	}, nil
}

func (s *appServer) fetchURL(ctx context.Context, rawURL string, timeout int) fetchResponse {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = defaultFetchTimeout
	}
	duration := time.Duration(timeout) * time.Second
	minChars := s.cfg.MinContentChars
	if minChars <= 0 {
		minChars = defaultMinContentChars
	}

	// First try the headless browser. A missing browser, timeout, or an empty
	// JS shell falls back to the safe native HTTP path below.
	page, browserErr := s.renderPage(ctx, rawURL, duration)
	if browserErr == nil {
		pageURL, _ := url.Parse(page.finalURL)
		if pageURL == nil {
			pageURL, _ = url.Parse(rawURL)
		}
		title, content := extractHTMLContent([]byte(page.html), pageURL)
		if utf8.RuneCountInString(strings.TrimSpace(content)) >= minChars {
			return fetchSuccess(rawURL, page.finalURL, title, content, "chromedp", page.statusCode, len(page.html), page.contentType)
		}
		browserErr = errors.New("Rendered page produced no readable content")
	}

	raw, err := s.fetchHTTP(ctx, rawURL, duration)
	if err != nil {
		errText := err.Error()
		if browserErr != nil && !strings.Contains(errText, "Unsafe URL") {
			errText = fmt.Sprintf("Browser render failed: %v; HTTP fallback failed: %v", browserErr, err)
		}
		return fetchFailure(rawURL, rawURL, errText, nil)
	}
	if raw.statusCode >= 400 {
		return fetchFailure(rawURL, raw.finalURL, fmt.Sprintf("HTTP %d", raw.statusCode), map[string]any{
			"url":            rawURL,
			"final_url":      raw.finalURL,
			"status_code":    raw.statusCode,
			"content_type":   raw.contentType,
			"content_length": len(raw.body),
			"method":         "http",
		})
	}

	mediaType := mediaTypeOf(raw.contentType, raw.body)
	var title, content string
	switch {
	case isHTMLMediaType(mediaType):
		pageURL, _ := url.Parse(raw.finalURL)
		if pageURL == nil {
			pageURL, _ = url.Parse(rawURL)
		}
		title, content = extractHTMLContent(raw.body, pageURL)
	case isTextMediaType(mediaType):
		content = strings.TrimSpace(string(raw.body))
		pageURL, _ := url.Parse(raw.finalURL)
		title = resolveTitle("", content, pageURL)
	default:
		shown := strings.TrimSpace(raw.contentType)
		if shown == "" {
			shown = mediaType
		}
		return fetchFailure(rawURL, raw.finalURL, "Unsupported content type: "+shown, map[string]any{
			"url":            rawURL,
			"final_url":      raw.finalURL,
			"status_code":    raw.statusCode,
			"content_type":   raw.contentType,
			"content_length": len(raw.body),
			"method":         "http",
		})
	}

	if utf8.RuneCountInString(strings.TrimSpace(content)) < fallbackMinContentChars {
		return fetchFailure(rawURL, raw.finalURL, "Extracted content is too short or empty", map[string]any{
			"url":            rawURL,
			"final_url":      raw.finalURL,
			"status_code":    raw.statusCode,
			"content_type":   raw.contentType,
			"content_length": len(raw.body),
			"method":         "http",
		})
	}
	return fetchSuccess(rawURL, raw.finalURL, title, content, "http", raw.statusCode, len(raw.body), raw.contentType)
}

func (s *appServer) fetchHTMLPage(ctx context.Context, rawURL string, timeout time.Duration) (finalURL, htmlContent, title string, err error) {
	page, browserErr := s.renderPage(ctx, rawURL, timeout)
	if browserErr == nil {
		parsed, _ := url.Parse(page.finalURL)
		return page.finalURL, page.html, documentTitle([]byte(page.html), parsed), nil
	}

	raw, err := s.fetchHTTP(ctx, rawURL, timeout)
	if err != nil {
		return "", "", "", err
	}
	if raw.statusCode >= 400 {
		return raw.finalURL, "", "", fmt.Errorf("HTTP %d", raw.statusCode)
	}
	mediaType := mediaTypeOf(raw.contentType, raw.body)
	if !isHTMLMediaType(mediaType) && !isTextMediaType(mediaType) {
		return raw.finalURL, "", "", fmt.Errorf("Unsupported content type: %s", raw.contentType)
	}
	parsed, _ := url.Parse(raw.finalURL)
	body := string(raw.body)
	if isTextMediaType(mediaType) {
		return raw.finalURL, body, resolveTitle("", body, parsed), nil
	}
	return raw.finalURL, body, documentTitle(raw.body, parsed), nil
}

func mediaTypeOf(contentType string, body []byte) string {
	raw := strings.TrimSpace(contentType)
	if raw != "" {
		if parsed, _, err := mime.ParseMediaType(raw); err == nil {
			return strings.ToLower(parsed)
		}
		parts := strings.SplitN(raw, ";", 2)
		return strings.ToLower(strings.TrimSpace(parts[0]))
	}
	if len(body) > 0 {
		detected := http.DetectContentType(body)
		if parsed, _, err := mime.ParseMediaType(detected); err == nil {
			return strings.ToLower(parsed)
		}
	}
	return ""
}

func isHTMLMediaType(mediaType string) bool {
	return mediaType == "text/html" || mediaType == "application/xhtml+xml"
}

func isTextMediaType(mediaType string) bool {
	return mediaType == "text/plain" || mediaType == "text/markdown" || mediaType == "text/x-markdown"
}

// ---- discovery ----

type discoverQueueItem struct {
	url         string
	depth       int
	resultIndex int
}

func normalizeSeedURL(rawURL string) (string, *url.URL, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", nil, err
	}
	parsed.Fragment = ""
	parsed.RawFragment = ""
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	if parsed.Path == "" {
		parsed.Path = "/"
	} else if parsed.Path != "/" {
		parsed.Path = strings.TrimRight(parsed.Path, "/")
	}
	return parsed.String(), parsed, nil
}

func (s *appServer) discover(ctx context.Context, rawURL string, maxDepth, maxPages int) []discoveredURL {
	if ctx == nil {
		ctx = context.Background()
	}
	seedURL, parsedSeed, err := normalizeSeedURL(rawURL)
	if err != nil || parsedSeed == nil {
		return []discoveredURL{}
	}
	baseDomain := domainKey(parsedSeed.Hostname())
	results := make([]discoveredURL, 0, maxPages)
	results = append(results, discoveredURL{URL: seedURL, Depth: 0})
	if maxPages <= 1 || maxDepth <= 0 {
		return results
	}

	seen := map[string]bool{models.NormalizeURL(seedURL): true}
	queue := []discoverQueueItem{{url: seedURL, depth: 0, resultIndex: 0}}
	pageTimeout := 30 * time.Second

	for len(queue) > 0 && len(results) < maxPages {
		if ctx.Err() != nil {
			break
		}
		current := queue[0]
		queue = queue[1:]
		if current.depth >= maxDepth {
			continue
		}

		finalURL, htmlContent, title, err := s.fetchHTMLPage(ctx, current.url, pageTimeout)
		if err != nil {
			continue
		}
		if title != "" && results[current.resultIndex].Title == "" {
			results[current.resultIndex].Title = title
		}
		baseURL, parseErr := url.Parse(finalURL)
		if parseErr != nil || baseURL == nil {
			baseURL, parseErr = url.Parse(current.url)
			if parseErr != nil || baseURL == nil {
				continue
			}
		}
		links := extractLinks([]byte(htmlContent), baseURL, baseDomain)
		for _, link := range links {
			if ctx.Err() != nil {
				return results
			}
			key := models.NormalizeURL(link)
			if seen[key] {
				continue
			}
			seen[key] = true
			nextDepth := current.depth + 1
			results = append(results, discoveredURL{URL: link, Depth: nextDepth})
			index := len(results) - 1
			if nextDepth < maxDepth && len(results) < maxPages {
				queue = append(queue, discoverQueueItem{url: link, depth: nextDepth, resultIndex: index})
			}
			if len(results) >= maxPages {
				break
			}
		}
	}
	return results
}

func domainKey(host string) string {
	normalized := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	normalized = strings.TrimPrefix(normalized, "www.")
	return normalized
}

var staticAssetExtensions = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true,
	".ico": true, ".webp": true, ".bmp": true, ".css": true, ".js": true,
	".mjs": true, ".json": true, ".xml": true, ".woff": true, ".woff2": true,
	".ttf": true, ".eot": true, ".otf": true, ".pdf": true, ".zip": true,
	".tar": true, ".gz": true, ".rar": true, ".7z": true, ".mp3": true,
	".mp4": true, ".m4a": true, ".wav": true, ".avi": true, ".mov": true,
	".webm": true, ".doc": true, ".docx": true, ".xls": true, ".xlsx": true,
	".ppt": true, ".pptx": true,
}

func cleanDiscoveredURL(baseURL *url.URL, rawHref string, baseDomain string) (string, bool) {
	href := strings.TrimSpace(rawHref)
	if href == "" || strings.HasPrefix(href, "#") {
		return "", false
	}
	lowerHref := strings.ToLower(href)
	for _, prefix := range []string{"mailto:", "tel:", "javascript:", "data:", "blob:", "about:"} {
		if strings.HasPrefix(lowerHref, prefix) {
			return "", false
		}
	}
	ref, err := url.Parse(href)
	if err != nil {
		return "", false
	}
	if ref.Scheme != "" {
		scheme := strings.ToLower(ref.Scheme)
		if scheme != "http" && scheme != "https" {
			return "", false
		}
	}
	if baseURL == nil {
		return "", false
	}
	resolved := baseURL.ResolveReference(ref)
	resolved.Scheme = strings.ToLower(resolved.Scheme)
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return "", false
	}
	if resolved.User != nil {
		return "", false
	}
	host := resolved.Hostname()
	if host == "" || domainKey(host) != baseDomain {
		return "", false
	}
	resolved.Fragment = ""
	resolved.RawFragment = ""
	if ext := strings.ToLower(pathpkg.Ext(resolved.Path)); ext != "" && staticAssetExtensions[ext] {
		return "", false
	}
	if resolved.Path == "" {
		resolved.Path = "/"
	} else if resolved.Path != "/" && strings.HasSuffix(resolved.Path, "/") {
		resolved.Path = strings.TrimRight(resolved.Path, "/")
	}
	return resolved.String(), true
}

func extractLinks(body []byte, baseURL *url.URL, baseDomain string) []string {
	doc, err := xhtml.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	links := make([]string, 0)
	var walk func(*xhtml.Node)
	walk = func(node *xhtml.Node) {
		if node.Type == xhtml.ElementNode && strings.EqualFold(node.Data, "a") {
			for _, attr := range node.Attr {
				if strings.EqualFold(attr.Key, "href") {
					if cleaned, ok := cleanDiscoveredURL(baseURL, attr.Val, baseDomain); ok {
						links = append(links, cleaned)
					}
					break
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)
	return links
}

// ---- title and content extraction ----

func documentTitle(body []byte, pageURL *url.URL) string {
	doc, err := xhtml.Parse(bytes.NewReader(body))
	if err != nil {
		return resolveTitle("", "", pageURL)
	}
	title := firstElementText(doc, "title")
	if strings.TrimSpace(title) == "" || strings.TrimSpace(title) == "[no-title]" {
		title = firstElementText(doc, "h1")
	}
	return resolveTitle(title, "", pageURL)
}

func extractHTMLContent(body []byte, pageURL *url.URL) (string, string) {
	title, content := extractWithReadability(body, pageURL)
	trimmed := strings.TrimSpace(content)
	needFallback := trimmed == "" ||
		utf8.RuneCountInString(trimmed) < 80 ||
		strings.TrimSpace(title) == "" ||
		strings.TrimSpace(title) == "[no-title]"
	if needFallback {
		fallbackTitle, fallbackContent := extractWithFallback(body, pageURL)
		if strings.TrimSpace(title) == "" || strings.TrimSpace(title) == "[no-title]" {
			title = fallbackTitle
		}
		if utf8.RuneCountInString(trimmed) < 80 && strings.TrimSpace(fallbackContent) != "" {
			content = fallbackContent
		}
	}
	title = resolveTitle(title, content, pageURL)
	return title, strings.TrimSpace(content)
}

func extractWithReadability(body []byte, pageURL *url.URL) (title, content string) {
	defer func() {
		if recover() != nil {
			title, content = "", ""
		}
	}()
	article, err := readability.FromReader(bytes.NewReader(body), pageURL)
	if err != nil || article.Node == nil {
		return "", ""
	}
	title = strings.TrimSpace(article.Title())
	var htmlBuf bytes.Buffer
	if err := article.RenderHTML(&htmlBuf); err != nil {
		return title, ""
	}
	options := convertOptions(pageURL)
	markdown, err := htmltomarkdown.ConvertString(htmlBuf.String(), options...)
	if err != nil {
		return title, ""
	}
	return title, strings.TrimSpace(markdown)
}

func convertOptions(pageURL *url.URL) []converter.ConvertOptionFunc {
	options := []converter.ConvertOptionFunc{}
	if pageURL != nil && pageURL.Scheme != "" && pageURL.Host != "" {
		options = append(options, converter.WithDomain(pageURL.Scheme+"://"+pageURL.Host))
	}
	return options
}

var stripTagNames = map[string]bool{
	"script":   true,
	"style":    true,
	"nav":      true,
	"footer":   true,
	"header":   true,
	"noscript": true,
	"iframe":   true,
	"form":     true,
	"button":   true,
}

func extractWithFallback(body []byte, pageURL *url.URL) (title, content string) {
	doc, err := xhtml.Parse(bytes.NewReader(body))
	if err != nil {
		return "", ""
	}
	title = firstElementText(doc, "title")
	h1 := firstElementText(doc, "h1")
	if title == "" {
		title = h1
	}
	pruneElements(doc, stripTagNames)
	node := findFirstElement(doc, "body")
	if node == nil {
		node = doc
	}
	markdown, err := htmltomarkdown.ConvertNode(node, convertOptions(pageURL)...)
	if err == nil {
		content = strings.TrimSpace(string(markdown))
	}
	if content == "" {
		content = strings.TrimSpace(extractNodeText(node))
	}
	return title, content
}

func pruneElements(node *xhtml.Node, names map[string]bool) {
	for child := node.FirstChild; child != nil; {
		next := child.NextSibling
		if child.Type == xhtml.ElementNode && names[strings.ToLower(child.Data)] {
			node.RemoveChild(child)
		} else {
			pruneElements(child, names)
		}
		child = next
	}
}

func findFirstElement(node *xhtml.Node, name string) *xhtml.Node {
	if node == nil {
		return nil
	}
	if node.Type == xhtml.ElementNode && strings.EqualFold(node.Data, name) {
		return node
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if found := findFirstElement(child, name); found != nil {
			return found
		}
	}
	return nil
}

func nodeText(node *xhtml.Node) string {
	if node == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.TextNode {
			b.WriteString(n.Data)
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return b.String()
}

func firstElementText(doc *xhtml.Node, name string) string {
	node := findFirstElement(doc, name)
	if node == nil {
		return ""
	}
	return strings.Join(strings.Fields(nodeText(node)), " ")
}

var blockTextTags = map[string]bool{
	"p": true, "div": true, "br": true, "li": true, "ul": true, "ol": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"tr": true, "td": true, "th": true, "table": true, "article": true,
	"section": true, "main": true, "blockquote": true, "pre": true,
}

func extractNodeText(node *xhtml.Node) string {
	if node == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		switch n.Type {
		case xhtml.TextNode:
			b.WriteString(n.Data)
		case xhtml.ElementNode:
			if blockTextTags[strings.ToLower(n.Data)] {
				b.WriteByte('\n')
			}
			for child := n.FirstChild; child != nil; child = child.NextSibling {
				walk(child)
			}
			if blockTextTags[strings.ToLower(n.Data)] {
				b.WriteByte('\n')
			}
			return
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	text := b.String()
	lines := strings.Split(text, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.Join(strings.Fields(line), " ")
		if line != "" {
			cleaned = append(cleaned, line)
		}
	}
	return strings.Join(cleaned, "\n")
}

func resolveTitle(title, content string, pageURL *url.URL) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(title)), " ")
	if clean != "" && clean != "[no-title]" {
		return clean
	}
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			if heading := strings.TrimSpace(strings.TrimPrefix(trimmed, "# ")); heading != "" {
				return heading
			}
		}
	}
	if pageURL != nil {
		path := strings.Trim(pageURL.Path, "/")
		if path != "" {
			parts := strings.Split(path, "/")
			if len(parts) > 0 && parts[len(parts)-1] != "" {
				return parts[len(parts)-1]
			}
		}
	}
	return ""
}

// ---- CLI / lifecycle ----

func runHealthcheck(port int) int {
	client := &http.Client{Timeout: healthcheckTimeout}
	target := fmt.Sprintf("http://127.0.0.1:%d/health", port)
	resp, err := client.Get(target)
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusOK {
		return 0
	}
	return 1
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(runHealthcheck(loadConfig().Port))
	}

	cfg := loadConfig()
	pool := NewBrowserPool(cfg)
	app := newAppServer(cfg, pool)
	server := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		err := server.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		errCh <- err
	}()

	log.Printf("basjoo-browser listening on :%d (idle=%s, concurrency=%d, ssrf=%v)",
		cfg.Port, cfg.IdleTimeout, cfg.MaxConcurrency, cfg.SSRFEnabled)

	select {
	case <-sigCtx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), browserShutdownTimeout)
		_ = server.Shutdown(shutdownCtx)
		cancel()
		pool.Close()
	case err := <-errCh:
		pool.Close()
		if err != nil {
			log.Printf("basjoo-browser server error: %v", err)
			os.Exit(1)
		}
	}
}
