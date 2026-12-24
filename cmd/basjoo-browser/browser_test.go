package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/haoyiyin/basjoo/internal/models"
)

type fakeBrowserRuntime struct {
	renderFn  func(ctx context.Context, rawURL string) (string, string, error)
	onClose   func()
	closeOnce sync.Once
}

func (f *fakeBrowserRuntime) RenderHTML(ctx context.Context, rawURL string) (string, string, error) {
	if f.renderFn != nil {
		return f.renderFn(ctx, rawURL)
	}
	return rawURL, "<html><head><title>OK</title></head><body><article><p>Rendered content with plenty of text for extraction.</p></article></body></html>", nil
}

func (f *fakeBrowserRuntime) Close() {
	f.closeOnce.Do(func() {
		if f.onClose != nil {
			f.onClose()
		}
	})
}

func waitFor(t *testing.T, timeout time.Duration, condition func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", message)
}

func postJSON(t *testing.T, client *http.Client, target string, body any, out any) int {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	resp, err := client.Post(target, "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST %s: %v", target, err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("decode response: %v", err)
		}
	} else {
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	return resp.StatusCode
}

func articleHTML(title, body string) string {
	return "<!doctype html><html><head><title>" + title + "</title></head><body>" +
		"<article><h1>" + title + "</h1><p>" + body + "</p>" +
		"<p>This is a second paragraph with enough text for readability to treat the article as the main content of the page.</p>" +
		"</article><footer>Footer navigation junk</footer></body></html>"
}

func testClientForServer(server *httptest.Server) *http.Client {
	addr := server.Listener.Addr().String()
	client := newSafeHTTPClient(false)
	client.Transport = &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, addr)
		},
	}
	return client
}

func TestBrowserPoolLazyIdleShutdownAndRecreate(t *testing.T) {
	var constructions atomic.Int32
	var closes atomic.Int32
	renderCalls := atomic.Int32{}

	factory := func() (browserRuntime, error) {
		constructions.Add(1)
		return &fakeBrowserRuntime{
			renderFn: func(ctx context.Context, rawURL string) (string, string, error) {
				renderCalls.Add(1)
				return rawURL, "<html><body><p>hi</p></body></html>", nil
			},
			onClose: func() { closes.Add(1) },
		}, nil
	}
	cfg := Config{
		IdleTimeout:     60 * time.Millisecond,
		MaxConcurrency:  2,
		MinContentChars: 10,
	}
	pool := newBrowserPool(cfg, factory)
	defer pool.Close()

	// The browser must not be created just because the process/pool started.
	if constructions.Load() != 0 {
		t.Fatalf("runtime created eagerly: constructions=%d", constructions.Load())
	}
	if pool.Active() {
		t.Fatal("pool should not be active before the first render")
	}

	if _, _, err := pool.RenderHTML(context.Background(), "https://example.com/one"); err != nil {
		t.Fatalf("first render: %v", err)
	}
	if constructions.Load() != 1 {
		t.Fatalf("constructions after first render = %d, want 1", constructions.Load())
	}
	if !pool.Active() {
		t.Fatal("pool should be active after a render")
	}

	waitFor(t, 2*time.Second, func() bool { return closes.Load() == 1 }, "idle runtime shutdown")
	if pool.Active() {
		t.Fatal("pool should be inactive after idle shutdown")
	}

	if _, _, err := pool.RenderHTML(context.Background(), "https://example.com/two"); err != nil {
		t.Fatalf("render after idle shutdown: %v", err)
	}
	if constructions.Load() != 2 {
		t.Fatalf("constructions after re-creation = %d, want 2", constructions.Load())
	}
	if renderCalls.Load() != 2 {
		t.Fatalf("render calls = %d, want 2", renderCalls.Load())
	}
}

func TestBrowserPoolConcurrencySemaphore(t *testing.T) {
	var active atomic.Int32
	var maxActive atomic.Int32
	var calls atomic.Int32
	started := make(chan struct{}, 8)
	release := make(chan struct{})

	factory := func() (browserRuntime, error) {
		return &fakeBrowserRuntime{
			renderFn: func(ctx context.Context, rawURL string) (string, string, error) {
				calls.Add(1)
				current := active.Add(1)
				for {
					previous := maxActive.Load()
					if current <= previous || maxActive.CompareAndSwap(previous, current) {
						break
					}
				}
				started <- struct{}{}
				<-release
				active.Add(-1)
				return rawURL, "<html><body>ok</body></html>", nil
			},
		}, nil
	}
	cfg := Config{
		IdleTimeout:     5 * time.Second,
		MaxConcurrency:  2,
		MinContentChars: 10,
	}
	pool := newBrowserPool(cfg, factory)
	defer pool.Close()

	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, err := pool.RenderHTML(context.Background(), fmt.Sprintf("https://example.com/%d", i))
			if err != nil {
				errs <- err
			}
		}(i)
	}

	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d renders started, expected 2", i)
		}
	}
	select {
	case <-started:
		t.Fatal("semaphore allowed more than MaxConcurrency renders")
	case <-time.After(60 * time.Millisecond):
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("render error: %v", err)
	}
	if calls.Load() != workers {
		t.Fatalf("calls = %d, want %d", calls.Load(), workers)
	}
	if maxActive.Load() != 2 {
		t.Fatalf("max concurrent renders = %d, want 2", maxActive.Load())
	}
}

func TestHealthEndpointTracksBrowserState(t *testing.T) {
	pool := newBrowserPool(Config{
		IdleTimeout:     42 * time.Second,
		MaxConcurrency:  1,
		MinContentChars: 10,
	}, func() (browserRuntime, error) {
		return &fakeBrowserRuntime{}, nil
	})
	defer pool.Close()
	app := newAppServer(Config{
		IdleTimeout:     42 * time.Second,
		MinContentChars: 10,
	}, pool)
	ts := httptest.NewServer(app.routes())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	var health healthResponse
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || health.Status != "healthy" {
		t.Fatalf("health = %+v status=%d", health, resp.StatusCode)
	}
	if health.BrowserActive {
		t.Fatal("browser_active should be false before any render")
	}
	if health.IdleTimeoutSeconds != 42 {
		t.Fatalf("idle_timeout_seconds = %d, want 42", health.IdleTimeoutSeconds)
	}

	if _, _, err := pool.RenderHTML(context.Background(), "https://example.com/health"); err != nil {
		t.Fatalf("render: %v", err)
	}
	resp, err = http.Get(ts.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	resp.Body.Close()
	if !health.BrowserActive {
		t.Fatal("browser_active should be true after render")
	}
}

func TestFetchEndpointBrowserSuccessAndUnsafeURL(t *testing.T) {
	pool := newBrowserPool(Config{
		IdleTimeout:     5 * time.Second,
		MaxConcurrency:  1,
		MinContentChars: 100,
	}, func() (browserRuntime, error) {
		return &fakeBrowserRuntime{
			renderFn: func(ctx context.Context, rawURL string) (string, string, error) {
				return "https://example.com/final", articleHTML("Rendered Title", "Rendered readable content from the browser with enough detail to pass the configured minimum character threshold."), nil
			},
		}, nil
	})
	defer pool.Close()
	cfg := Config{IdleTimeout: 5 * time.Second, MinContentChars: 100}
	app := newAppServer(cfg, pool)
	ts := httptest.NewServer(app.routes())
	defer ts.Close()
	client := ts.Client()

	var fetched fetchResponse
	status := postJSON(t, client, ts.URL+"/fetch", map[string]any{
		"url":     "https://example.com/page",
		"timeout": 5,
	}, &fetched)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !fetched.Success {
		t.Fatalf("fetch failed: %+v", fetched)
	}
	if fetched.URL != "https://example.com/page" || fetched.FinalURL != "https://example.com/final" {
		t.Fatalf("urls = %q / %q", fetched.URL, fetched.FinalURL)
	}
	if fetched.Title != "Rendered Title" {
		t.Fatalf("title = %q", fetched.Title)
	}
	if !strings.Contains(fetched.Content, "Rendered readable content") {
		t.Fatalf("content = %q", fetched.Content)
	}
	if fetched.ContentHash != models.ComputeContentHash(fetched.Content) {
		t.Fatalf("content_hash mismatch: %q", fetched.ContentHash)
	}
	if fetched.Error != "" {
		t.Fatalf("unexpected error: %q", fetched.Error)
	}
	if fetched.Metadata["method"] != "chromedp" {
		t.Fatalf("metadata method = %#v", fetched.Metadata["method"])
	}
	if fetched.Metadata["status_code"] != float64(200) {
		t.Fatalf("metadata status_code = %#v", fetched.Metadata["status_code"])
	}

	var unsafeResp fetchResponse
	status = postJSON(t, client, ts.URL+"/fetch", map[string]any{
		"url": "http://127.0.0.1/admin",
	}, &unsafeResp)
	if status != http.StatusBadRequest {
		t.Fatalf("unsafe status = %d, want 400", status)
	}
	if unsafeResp.Success || !strings.Contains(unsafeResp.Error, "Unsafe URL") {
		t.Fatalf("unsafe response = %+v", unsafeResp)
	}
}

func TestFetchEndpointFallsBackToNativeHTTP(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/article", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, articleHTML("Fallback Title", "Fallback content fetched over the safe native HTTP path with enough characters to be returned."))
	})
	origin := httptest.NewServer(mux)
	defer origin.Close()

	pool := newBrowserPool(Config{
		IdleTimeout:     5 * time.Second,
		MaxConcurrency:  1,
		MinContentChars: 100,
	}, func() (browserRuntime, error) {
		return &fakeBrowserRuntime{
			renderFn: func(ctx context.Context, rawURL string) (string, string, error) {
				return "", "", errors.New("chrome unavailable")
			},
		}, nil
	})
	defer pool.Close()
	cfg := Config{IdleTimeout: 5 * time.Second, MinContentChars: 100}
	app := newAppServer(cfg, pool)
	app.httpClient = testClientForServer(origin)
	ts := httptest.NewServer(app.routes())
	defer ts.Close()

	var fetched fetchResponse
	status := postJSON(t, ts.Client(), ts.URL+"/fetch", map[string]any{
		"url":     "http://example.com/article",
		"timeout": 5,
	}, &fetched)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !fetched.Success {
		t.Fatalf("fallback fetch failed: %+v", fetched)
	}
	if fetched.Title != "Fallback Title" {
		t.Fatalf("title = %q", fetched.Title)
	}
	if !strings.Contains(fetched.Content, "Fallback content fetched") {
		t.Fatalf("content = %q", fetched.Content)
	}
	if fetched.Metadata["method"] != "http" {
		t.Fatalf("metadata method = %#v", fetched.Metadata["method"])
	}
	if fetched.FinalURL != "http://example.com/article" {
		t.Fatalf("final_url = %q", fetched.FinalURL)
	}
}

func TestFetchEndpointFallsBackWhenRenderedContentIsTooShort(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/shell", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, articleHTML("HTTP Title", "The HTTP fallback contains the real article body because the JS shell rendered almost nothing."))
	})
	origin := httptest.NewServer(mux)
	defer origin.Close()

	pool := newBrowserPool(Config{
		IdleTimeout:     5 * time.Second,
		MaxConcurrency:  1,
		MinContentChars: 120,
	}, func() (browserRuntime, error) {
		return &fakeBrowserRuntime{
			renderFn: func(ctx context.Context, rawURL string) (string, string, error) {
				return rawURL, "<html><head><title>Shell</title></head><body><p>tiny</p></body></html>", nil
			},
		}, nil
	})
	defer pool.Close()
	cfg := Config{IdleTimeout: 5 * time.Second, MinContentChars: 120}
	app := newAppServer(cfg, pool)
	app.httpClient = testClientForServer(origin)
	ts := httptest.NewServer(app.routes())
	defer ts.Close()

	var fetched fetchResponse
	status := postJSON(t, ts.Client(), ts.URL+"/fetch", map[string]any{
		"url":     "http://example.com/shell",
		"timeout": 5,
	}, &fetched)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if !fetched.Success {
		t.Fatalf("fallback fetch failed: %+v", fetched)
	}
	if fetched.Title != "HTTP Title" || !strings.Contains(fetched.Content, "real article body") {
		t.Fatalf("did not use HTTP fallback: %+v", fetched)
	}
	if fetched.Metadata["method"] != "http" {
		t.Fatalf("metadata method = %#v", fetched.Metadata["method"])
	}
}

func TestDiscoverEndpointBFSFiltersAndNormalizes(t *testing.T) {
	pages := map[string]struct {
		finalURL string
		html     string
	}{
		"http://example.com/start": {
			finalURL: "http://example.com/start",
			html: `<html><head><title>Start Page</title></head><body>
				<a href="/a">A</a>
				<a href="/a#fragment">A duplicate</a>
				<a href="http://www.example.com/b/">B</a>
				<a href="/image.png">Image</a>
				<a href="/doc.pdf">PDF</a>
				<a href="https://external.com/out">External</a>
				<a href="mailto:test@example.com">Mail</a>
				<a href="javascript:void(0)">JS</a>
			</body></html>`,
		},
		"http://example.com/a": {
			finalURL: "http://example.com/a",
			html:     `<html><head><title>Page A</title></head><body><a href="/deep">Deep</a><a href="/start">Start</a></body></html>`,
		},
		"http://www.example.com/b": {
			finalURL: "http://www.example.com/b",
			html:     `<html><head><title>Page B</title></head><body>No links</body></html>`,
		},
		"http://example.com/deep": {
			finalURL: "http://example.com/deep",
			html:     `<html><head><title>Deep Page</title></head><body>Deep</body></html>`,
		},
	}

	pool := newBrowserPool(Config{
		IdleTimeout:     5 * time.Second,
		MaxConcurrency:  2,
		MinContentChars: 10,
	}, func() (browserRuntime, error) {
		return &fakeBrowserRuntime{
			renderFn: func(ctx context.Context, rawURL string) (string, string, error) {
				page, ok := pages[rawURL]
				if !ok {
					return rawURL, "", fmt.Errorf("missing fake page %s", rawURL)
				}
				return page.finalURL, page.html, nil
			},
		}, nil
	})
	defer pool.Close()
	app := newAppServer(Config{IdleTimeout: 5 * time.Second, MinContentChars: 10}, pool)
	ts := httptest.NewServer(app.routes())
	defer ts.Close()

	var discovered discoverResponse
	status := postJSON(t, ts.Client(), ts.URL+"/discover", map[string]any{
		"url":       "http://example.com/start",
		"max_depth": 2,
		"max_pages": 10,
	}, &discovered)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if discovered.Discovered != len(discovered.URLs) {
		t.Fatalf("discovered = %d, len(urls)=%d", discovered.Discovered, len(discovered.URLs))
	}
	if len(discovered.URLs) == 0 || discovered.URLs[0].URL != "http://example.com/start" || discovered.URLs[0].Depth != 0 || discovered.URLs[0].Title != "Start Page" {
		t.Fatalf("seed result wrong: %#v", discovered.URLs)
	}
	byURL := map[string]discoveredURL{}
	for _, item := range discovered.URLs {
		byURL[item.URL] = item
	}
	wantDepth := map[string]int{
		"http://example.com/a":     1,
		"http://www.example.com/b": 1,
		"http://example.com/deep":  2,
	}
	for url, depth := range wantDepth {
		item, ok := byURL[url]
		if !ok {
			t.Errorf("missing discovered URL %s in %#v", url, discovered.URLs)
			continue
		}
		if item.Depth != depth {
			t.Errorf("%s depth = %d, want %d", url, item.Depth, depth)
		}
	}
	if byURL["http://example.com/a"].Title != "Page A" {
		t.Errorf("title for /a = %q, want Page A", byURL["http://example.com/a"].Title)
	}
	if byURL["http://www.example.com/b"].Title != "Page B" {
		t.Errorf("title for /b = %q, want Page B", byURL["http://www.example.com/b"].Title)
	}
	for _, unwanted := range []string{
		"http://example.com/image.png",
		"http://example.com/doc.pdf",
		"https://external.com/out",
		"mailto:test@example.com",
		"javascript:void(0)",
		"http://example.com/a#fragment",
	} {
		if _, ok := byURL[unwanted]; ok {
			t.Errorf("unexpected discovered URL %s", unwanted)
		}
	}

	var limited discoverResponse
	status = postJSON(t, ts.Client(), ts.URL+"/discover", map[string]any{
		"url":       "http://example.com/start",
		"max_depth": 99,
		"max_pages": 2,
	}, &limited)
	if status != http.StatusOK || len(limited.URLs) != 2 {
		t.Fatalf("max_pages clamp failed: status=%d urls=%#v", status, limited.URLs)
	}

	var unsafeResp discoverResponse
	status = postJSON(t, ts.Client(), ts.URL+"/discover", map[string]any{
		"url": "http://localhost/start",
	}, &unsafeResp)
	if status != http.StatusBadRequest || !strings.Contains(unsafeResp.Error, "Unsafe URL") {
		t.Fatalf("unsafe discover response: status=%d %+v", status, unsafeResp)
	}
}

func TestDiscoverEndpointFallsBackToHTTP(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<html><head><title>HTTP Start</title></head><body><a href="/p">P</a></body></html>`)
	})
	mux.HandleFunc("/p", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<html><head><title>HTTP P</title></head><body>leaf</body></html>`)
	})
	origin := httptest.NewServer(mux)
	defer origin.Close()

	pool := newBrowserPool(Config{
		IdleTimeout:     5 * time.Second,
		MaxConcurrency:  1,
		MinContentChars: 10,
	}, func() (browserRuntime, error) {
		return &fakeBrowserRuntime{
			renderFn: func(ctx context.Context, rawURL string) (string, string, error) {
				return "", "", errors.New("browser down")
			},
		}, nil
	})
	defer pool.Close()
	app := newAppServer(Config{IdleTimeout: 5 * time.Second, MinContentChars: 10}, pool)
	app.httpClient = testClientForServer(origin)
	ts := httptest.NewServer(app.routes())
	defer ts.Close()

	var discovered discoverResponse
	status := postJSON(t, ts.Client(), ts.URL+"/discover", map[string]any{
		"url":       "http://example.com/start",
		"max_depth": 1,
		"max_pages": 5,
	}, &discovered)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	if len(discovered.URLs) != 2 {
		t.Fatalf("discovered = %#v", discovered.URLs)
	}
	if discovered.URLs[0].URL != "http://example.com/start" || discovered.URLs[0].Title != "HTTP Start" {
		t.Fatalf("seed = %#v", discovered.URLs[0])
	}
	if discovered.URLs[1].URL != "http://example.com/p" || discovered.URLs[1].Depth != 1 {
		t.Fatalf("child = %#v", discovered.URLs[1])
	}
}

func TestHealthcheckCommand(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"healthy"}`)
	}))
	defer healthy.Close()
	port := healthy.Listener.Addr().(*net.TCPAddr).Port
	if code := runHealthcheck(port); code != 0 {
		t.Fatalf("healthy healthcheck = %d, want 0", code)
	}

	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unhealthy.Close()
	badPort := unhealthy.Listener.Addr().(*net.TCPAddr).Port
	if code := runHealthcheck(badPort); code != 1 {
		t.Fatalf("unhealthy healthcheck = %d, want 1", code)
	}
}

func TestLoadConfig(t *testing.T) {
	t.Setenv("PORT", "")
	t.Setenv("BROWSER_PORT", "9100")
	t.Setenv("SSRF_PROTECTION_ENABLED", "true")
	t.Setenv("BROWSER_IDLE_TIMEOUT_SECONDS", "7")
	t.Setenv("BROWSER_MAX_CONCURRENCY", "3")
	t.Setenv("BROWSER_MIN_CONTENT_CHARS", "50")
	t.Setenv("CHROME_BIN", "/usr/bin/chromium")
	cfg := loadConfig()
	if cfg.Port != 9100 || !cfg.SSRFEnabled || cfg.IdleTimeout != 7*time.Second ||
		cfg.MaxConcurrency != 3 || cfg.MinContentChars != 50 || cfg.ChromeBin != "/usr/bin/chromium" {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	t.Setenv("PORT", "9200")
	t.Setenv("BROWSER_PORT", "")
	t.Setenv("SSRF_PROTECTION_ENABLED", "off")
	t.Setenv("BROWSER_IDLE_TIMEOUT_SECONDS", "")
	t.Setenv("BROWSER_MAX_CONCURRENCY", "")
	t.Setenv("BROWSER_MIN_CONTENT_CHARS", "")
	t.Setenv("CHROME_BIN", "")
	cfg = loadConfig()
	if cfg.Port != 9200 || cfg.SSRFEnabled || cfg.IdleTimeout != defaultIdleTimeout ||
		cfg.MaxConcurrency != defaultMaxConcurrency || cfg.MinContentChars != defaultMinContentChars || cfg.ChromeBin != "" {
		t.Fatalf("unexpected default config: %+v", cfg)
	}
}
