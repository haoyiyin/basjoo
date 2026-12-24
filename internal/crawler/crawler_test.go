package crawler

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

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/models"
)

func w1bTestClientForServer(server *httptest.Server) *http.Client {
	addr := server.Listener.Addr().String()
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, "tcp", addr)
			},
		},
	}
}

func w1bTestArticleHTML(title, body string) string {
	return "<!doctype html><html><head><title>" + title + "</title></head><body>" +
		"<article><h1>" + title + "</h1><p>" + body + "</p>" +
		"<p>This is a second paragraph with enough text for readability to treat the article as the main content of the page.</p>" +
		"</article><footer>Footer navigation junk</footer></body></html>"
}

func TestLaneW1BValidateURLSafeAlwaysChecks(t *testing.T) {
	cases := []struct {
		raw  string
		safe bool
		hint string
	}{
		{"", false, "empty"},
		{"   ", false, "empty"},
		{"ftp://example.com/file", false, "Scheme"},
		{"file:///etc/passwd", false, "Scheme"},
		{"http://user:pass@example.com/", false, "credentials"},
		{"http:///nohost", false, "hostname"},
		{"http://localhost:8000/", false, "localhost"},
		{"http://LOCALHOST/", false, "localhost"},
		{"http://127.0.0.1/", false, "IP literal"},
		{"http://[::1]/", false, "IP literal"},
		{"https://example.com/path", true, ""},
	}
	for _, tc := range cases {
		safe, reason := ValidateURLSafe(tc.raw, false)
		if safe != tc.safe {
			t.Errorf("ValidateURLSafe(%q,false) safe=%v reason=%q, want %v", tc.raw, safe, reason, tc.safe)
		}
		if tc.hint != "" && !strings.Contains(strings.ToLower(reason), strings.ToLower(tc.hint)) {
			t.Errorf("ValidateURLSafe(%q) reason=%q missing %q", tc.raw, reason, tc.hint)
		}
	}
}

func TestLaneW1BIsUnsafeIP(t *testing.T) {
	unsafe := []string{
		"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1",
		"169.254.169.254", "0.0.0.0", "224.0.0.1",
		"::1", "fc00::1", "fd12::1", "fe80::1", "ff02::1",
		"::ffff:127.0.0.1", "::ffff:10.0.0.1",
	}
	for _, raw := range unsafe {
		ip := net.ParseIP(raw)
		if ip == nil {
			t.Fatalf("bad test IP %q", raw)
		}
		if !IsUnsafeIP(ip) {
			t.Errorf("expected unsafe: %s", raw)
		}
	}
	safe := []string{"93.184.216.34", "198.18.0.1", "198.19.255.254", "2606:2800:220:1:248:1893:25c8:1946"}
	for _, raw := range safe {
		ip := net.ParseIP(raw)
		if IsUnsafeIP(ip) {
			t.Errorf("expected safe: %s", raw)
		}
	}
	if IsUnsafeIP(nil) {
		t.Error("nil IP should not be unsafe")
	}
}

func TestLaneW1BValidateURLSafeWithSSRFAndCache(t *testing.T) {
	ResetResolverCache()
	var calls atomic.Int64
	SetResolver(func(ctx context.Context, host string) ([]net.IPAddr, error) {
		calls.Add(1)
		switch host {
		case "public.test":
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		case "benchmark.test":
			return []net.IPAddr{{IP: net.ParseIP("198.18.5.5")}}, nil
		case "private.test", "multi.test":
			return []net.IPAddr{
				{IP: net.ParseIP("93.184.216.34")},
				{IP: net.ParseIP("10.0.0.5")},
			}, nil
		case "loopback.test":
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		case "fail.test":
			return nil, errors.New("nxdomain")
		default:
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}
	})
	t.Cleanup(func() {
		SetResolver(nil)
		ResetResolverCache()
	})

	if safe, reason := ValidateURLSafe("https://public.test/", true); !safe {
		t.Fatalf("public site blocked: %s", reason)
	}
	before := calls.Load()
	if safe, reason := ValidateURLSafe("https://public.test/again", true); !safe {
		t.Fatalf("public site blocked on cache hit: %s", reason)
	}
	if calls.Load() != before {
		t.Fatalf("expected DNS cache hit, calls went %d -> %d", before, calls.Load())
	}

	if safe, _ := ValidateURLSafe("https://benchmark.test/", true); !safe {
		t.Fatal("198.18.0.0/15 must be allowed")
	}
	for _, host := range []string{"private.test", "loopback.test", "multi.test"} {
		if safe, reason := ValidateURLSafe("https://"+host+"/", true); safe {
			t.Errorf("%s should be blocked", host)
		} else if !strings.Contains(reason, "blocked IP") {
			t.Errorf("%s reason = %q", host, reason)
		}
	}
	if safe, reason := ValidateURLSafe("https://fail.test/", true); safe {
		t.Fatal("DNS failure should be unsafe")
	} else if !strings.Contains(reason, "DNS resolution failed") {
		t.Errorf("DNS failure reason = %q", reason)
	}

	// With SSRF disabled, no DNS lookup runs.
	before = calls.Load()
	if safe, reason := ValidateURLSafe("https://private.test/", false); !safe {
		t.Fatalf("ssrf disabled should skip resolution: %s", reason)
	}
	if calls.Load() != before {
		t.Fatal("resolver was called with ssrf disabled")
	}

	// Cache stays bounded.
	for i := 0; i < 600; i++ {
		ValidateURLSafe(fmt.Sprintf("https://host%d.test/", i), true)
	}
	resolverCacheMu.Lock()
	cacheSize := len(resolverCache)
	resolverCacheMu.Unlock()
	if cacheSize > resolverCacheMaxEntries {
		t.Fatalf("cache size %d exceeds %d", cacheSize, resolverCacheMaxEntries)
	}
}

func TestLaneW1BSafeDialContextRevalidatesResolvedIP(t *testing.T) {
	SetResolver(func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if host == "bad.test" {
			return []net.IPAddr{{IP: net.ParseIP("10.0.0.8")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
	})
	t.Cleanup(func() {
		SetResolver(nil)
		ResetResolverCache()
	})
	dial := SafeDialContext(true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := dial(ctx, "tcp", "bad.test:80")
	if err == nil {
		conn.Close()
		t.Fatal("expected unsafe dial to be blocked")
	}
	if !strings.Contains(err.Error(), "blocked unsafe resolved IP") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLaneW1BTaskLockConflictsAndPendingRebuild(t *testing.T) {
	lock := NewTaskLock()
	scope := "kb_1"

	if ok, err := lock.AcquireTask(scope, TaskTypeIndexRebuild, "rebuild_1"); !ok {
		t.Fatalf("acquire rebuild: %s", err)
	}
	if ok, err := lock.AcquireTask(scope, TaskTypeURLFetch, "fetch_1"); ok || !strings.Contains(err, "rebuild_1") {
		t.Fatalf("fetch should be blocked by rebuild: ok=%v err=%q", ok, err)
	}
	if ok, err := lock.AcquireTask(scope, TaskTypeIndexRebuild, "rebuild_2"); ok || !strings.Contains(err, "rebuild_1") {
		t.Fatalf("second rebuild should be blocked: ok=%v err=%q", ok, err)
	}
	if lock.ReleaseTask(scope, "rebuild_1") {
		t.Fatal("release without pending rebuild should return false")
	}
	if lock.HasAnyActiveTask(scope) {
		t.Fatal("task still active after release")
	}

	if ok, err := lock.AcquireTask(scope, TaskTypeURLCrawl, "crawl_1"); !ok {
		t.Fatalf("acquire crawl: %s", err)
	}
	if ok, err := lock.AcquireTask(scope, TaskTypeURLDelete, "delete_1"); !ok {
		t.Fatalf("delete can start while fetch/crawl active: %s", err)
	}
	if ok, err := lock.AcquireTask(scope, TaskTypeURLFetch, "fetch_1"); ok || !strings.Contains(err, "delete_1") {
		t.Fatalf("fetch should be blocked by delete: ok=%v err=%q", ok, err)
	}
	if ok, err := lock.AcquireTask(scope, TaskTypeIndexRebuild, "rebuild_2"); ok || !strings.Contains(err, "crawl_1") {
		t.Fatalf("rebuild should be blocked by crawl/delete: ok=%v err=%q", ok, err)
	}
	if ok, err := lock.AcquireTask(scope, TaskTypeURLDelete, "delete_2"); ok || !strings.Contains(err, "delete_1") {
		t.Fatalf("second delete blocked: ok=%v err=%q", ok, err)
	}

	active := lock.GetActiveTasks(scope)
	if len(active) != 2 {
		t.Fatalf("active tasks = %#v", active)
	}
	if active["crawl_1"].Type != TaskTypeURLCrawl || active["crawl_1"].StartedAt.IsZero() {
		t.Fatalf("bad active task shape: %#v", active["crawl_1"])
	}
	active["crawl_1"] = ActiveTask{Type: TaskTypeKBReset}
	if lock.GetActiveTasks(scope)["crawl_1"].Type != TaskTypeURLCrawl {
		t.Fatal("GetActiveTasks did not return a copy")
	}
	if !lock.IsTaskRunning(scope, TaskTypeURLCrawl) || lock.IsTaskRunning(scope, TaskTypeURLFetch) {
		t.Fatal("IsTaskRunning wrong")
	}
	if !lock.IsTaskRunning(scope, TaskTypeURLDelete) {
		t.Fatal("delete should be running")
	}

	lock.ScheduleRebuildAfterTasks(scope)
	if !lock.HasPendingRebuild(scope) {
		t.Fatal("pending rebuild not recorded")
	}
	if lock.ReleaseTask(scope, "crawl_1") {
		t.Fatal("rebuild triggered while delete still active")
	}
	if !lock.HasPendingRebuild(scope) {
		t.Fatal("pending rebuild should survive while another task is active")
	}
	if !lock.ReleaseTask(scope, "delete_1") {
		t.Fatal("rebuild should trigger when last task releases")
	}
	if lock.HasPendingRebuild(scope) || lock.HasAnyActiveTask(scope) {
		t.Fatal("state should be drained")
	}
	if lock.ReleaseTask(scope, "delete_1") {
		t.Fatal("releasing unknown task should not trigger rebuild")
	}
}

func TestLaneW1BTaskLockCancelAndCleanup(t *testing.T) {
	lock := NewTaskLock()
	scope := "kb_cancel"

	ctx, cancel := context.WithCancel(context.Background())
	lock.RegisterCancel(scope, "crawl_pending", cancel)
	cancelled := lock.CancelTasks(scope, TaskTypeURLCrawl)
	if len(cancelled) != 1 || cancelled[0] != "crawl_pending" {
		t.Fatalf("cancelled = %#v", cancelled)
	}
	select {
	case <-ctx.Done():
	default:
		t.Fatal("registered cancel func was not invoked")
	}
	if !lock.IsCancelled(scope, "crawl_pending") {
		t.Fatal("task should be marked cancelled")
	}
	lock.ReleaseTask(scope, "crawl_pending")
	if lock.IsCancelled(scope, "crawl_pending") {
		t.Fatal("cancel mark should be removed on release")
	}

	if ok, err := lock.AcquireTask(scope, TaskTypeURLFetch, "fetch_1"); !ok {
		t.Fatalf("acquire fetch: %s", err)
	}
	if ok, err := lock.AcquireTask(scope, TaskTypeURLCrawl, "crawl_2"); !ok {
		t.Fatalf("acquire crawl: %s", err)
	}
	if got := lock.CancelTasks(scope, TaskTypeURLCrawl); len(got) != 1 || got[0] != "crawl_2" {
		t.Fatalf("typed cancel got %#v", got)
	}
	if lock.IsCancelled(scope, "fetch_1") || !lock.IsCancelled(scope, "crawl_2") {
		t.Fatal("typed cancel marked wrong task")
	}
	lock.ReleaseTask(scope, "crawl_2")
	if got := lock.CancelTasks(scope); len(got) != 1 || got[0] != "fetch_1" {
		t.Fatalf("cancel all got %#v", got)
	}
	if !lock.IsCancelled(scope, "fetch_1") {
		t.Fatal("fetch should now be cancelled")
	}
	if got := lock.CancelTasks("no_tasks"); len(got) != 0 {
		t.Fatalf("empty scope cancel = %#v", got)
	}
}

func TestLaneW1BTaskLockConcurrentAccess(t *testing.T) {
	lock := NewTaskLock()
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			scope := fmt.Sprintf("scope_%d", i%4)
			id := fmt.Sprintf("crawl_%d_%d", i%4, i)
			if ok, _ := lock.AcquireTask(scope, TaskTypeURLCrawl, id); ok {
				lock.RegisterCancel(scope, id, func() {})
				lock.GetActiveTasks(scope)
				lock.IsTaskRunning(scope, TaskTypeURLCrawl)
				lock.HasAnyActiveTask(scope)
				lock.CancelTasks(scope, TaskTypeURLCrawl)
				lock.IsCancelled(scope, id)
				lock.ReleaseTask(scope, id)
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < 4; i++ {
		if lock.HasAnyActiveTask(fmt.Sprintf("scope_%d", i)) {
			t.Fatal("leaked active task")
		}
	}
}

func TestLaneW1BBrowserClientEndpoints(t *testing.T) {
	var sawTimeout int
	mux := http.NewServeMux()
	mux.HandleFunc("/fetch", func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		if v, ok := payload["timeout"].(float64); ok {
			sawTimeout = int(v)
		}
		url, _ := payload["url"].(string)
		if strings.HasSuffix(url, "/http500") {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success":  true,
			"title":    "Browser Title",
			"content":  "browser content",
			"metadata": map[string]any{"final_url": "http://example.com/final"},
		})
	})
	mux.HandleFunc("/discover", func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"urls": []map[string]any{
				{"url": "http://example.com/a", "depth": 1},
				{"url": "http://example.com/b", "depth": 2},
			},
		})
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	client := NewBrowserClient(server.URL, 3*time.Second)
	if !client.Enabled() {
		t.Fatal("client should be enabled")
	}
	result := client.Fetch(context.Background(), "http://example.com/page")
	if !result.Success || result.Title != "Browser Title" || result.Content != "browser content" {
		t.Fatalf("unexpected fetch result: %#v", result)
	}
	if result.FinalURL != "http://example.com/final" {
		t.Fatalf("final URL = %q", result.FinalURL)
	}
	if result.ContentHash != models.ComputeContentHash("browser content") {
		t.Fatalf("content hash = %q", result.ContentHash)
	}
	if result.Metadata["fetcher"] != "scrapling" || result.Metadata["fetched_at"] == nil {
		t.Fatalf("metadata = %#v", result.Metadata)
	}
	if sawTimeout != 3 {
		t.Fatalf("timeout payload = %d", sawTimeout)
	}
	failed := client.Fetch(context.Background(), "http://example.com/http500")
	if failed.Success || !strings.Contains(failed.Error, "500") {
		t.Fatalf("failed result = %#v", failed)
	}

	discovered := client.Discover(context.Background(), "http://example.com/", 2, 10)
	if len(discovered) != 2 || discovered[0].URL != "http://example.com/a" || discovered[0].Depth != 1 {
		t.Fatalf("discovered = %#v", discovered)
	}
	if !client.Health(context.Background()) {
		t.Fatal("health check should succeed")
	}

	disabled := NewBrowserClient("")
	if disabled.Enabled() {
		t.Fatal("empty browser client should be disabled")
	}
	if res := disabled.Fetch(context.Background(), "http://example.com"); res.Success {
		t.Fatal("disabled fetch should fail")
	}
	if disabled.Health(context.Background()) {
		t.Fatal("disabled health should be false")
	}
}

func TestLaneW1BCrawlerNativeFetchExtraction(t *testing.T) {
	body := "This is a long article paragraph with plenty of useful words to satisfy readability extraction and make the page genuinely readable for tests."
	mux := http.NewServeMux()
	mux.HandleFunc("/article", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("User-Agent"), "Mozilla/5.0") {
			t.Errorf("User-Agent = %q", r.Header.Get("User-Agent"))
		}
		if r.Header.Get("Accept") != "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		if r.Header.Get("Accept-Language") != "zh-CN,zh;q=0.9,en;q=0.8" {
			t.Errorf("Accept-Language = %q", r.Header.Get("Accept-Language"))
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, w1bTestArticleHTML("Readable Title", body))
	})
	mux.HandleFunc("/fallback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<html><head><title>Fallback</title><style>.x{color:red}</style></head>`+
			`<body><nav>Nav junk</nav><div><p>Short visible text.</p></div>`+
			`<script>var secret = "SCRIPT_MUST_NOT_APPEAR";</script></body></html>`)
	})
	mux.HandleFunc("/plain", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "plain content\nsecond line")
	})
	mux.HandleFunc("/markdown", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/markdown")
		_, _ = io.WriteString(w, "# Guide\n\nHello markdown")
	})
	mux.HandleFunc("/binary", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte{0x89, 'P', 'N', 'G', 0, 1, 2})
	})
	mux.HandleFunc("/missing", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/article", http.StatusFound)
	})
	mux.HandleFunc("/badredirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:9/secret", http.StatusFound)
	})
	mux.HandleFunc("/secret", func(w http.ResponseWriter, r *http.Request) {
		t.Error("unsafe redirect target was contacted")
	})
	mux.HandleFunc("/hop/", func(w http.ResponseWriter, r *http.Request) {
		var n int
		_, _ = fmt.Sscanf(r.URL.Path, "/hop/%d", &n)
		http.Redirect(w, r, fmt.Sprintf("http://example.com/hop/%d", n+1), http.StatusFound)
	})
	mux.HandleFunc("/huge", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(bytes.Repeat([]byte("a"), MaxResponseBodyBytes+128))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	cfg := &config.Config{CrawlerMode: "native", ScrapingTimeoutSeconds: 10, SSRFProtectionEnabled: false}
	crawler := NewCrawler(cfg, w1bTestClientForServer(server))

	res := crawler.Fetch(context.Background(), "http://example.com/article", "agent_1", 1)
	if !res.Success {
		t.Fatalf("article fetch failed: %s", res.Error)
	}
	if res.Title != "Readable Title" {
		t.Fatalf("Title = %q", res.Title)
	}
	if !strings.Contains(res.Content, "long article paragraph") {
		t.Fatalf("Content = %q", res.Content)
	}
	if res.ContentHash != models.ComputeContentHash(res.Content) {
		t.Fatal("content hash mismatch")
	}
	if res.Metadata["fetcher"] != "native_go" || res.Metadata["status_code"] != 200 ||
		res.Metadata["final_url"] != "http://example.com/article" ||
		res.Metadata["content_length"] == nil || res.Metadata["fetched_at"] == nil {
		t.Fatalf("metadata = %#v", res.Metadata)
	}

	fb := crawler.Fetch(context.Background(), "http://example.com/fallback", "agent_1", 1)
	if !fb.Success {
		t.Fatalf("fallback fetch failed: %s", fb.Error)
	}
	if strings.Contains(fb.Content, "SCRIPT_MUST_NOT_APPEAR") || strings.Contains(fb.Content, "color:red") {
		t.Fatalf("fallback kept script/style: %q", fb.Content)
	}
	if !strings.Contains(fb.Content, "Short visible text") {
		t.Fatalf("fallback content = %q", fb.Content)
	}

	plain := crawler.Fetch(context.Background(), "http://example.com/plain", "agent_1", 1)
	if !plain.Success || plain.Content != "plain content\nsecond line" {
		t.Fatalf("plain result = %#v", plain)
	}
	md := crawler.Fetch(context.Background(), "http://example.com/markdown", "agent_1", 1)
	if !md.Success || md.Content != "# Guide\n\nHello markdown" || md.Title != "Guide" {
		t.Fatalf("markdown result = %#v", md)
	}

	bin := crawler.Fetch(context.Background(), "http://example.com/binary", "agent_1", 1)
	if bin.Success || !strings.Contains(bin.Error, "Unsupported content type") {
		t.Fatalf("binary result = %#v", bin)
	}
	missing := crawler.Fetch(context.Background(), "http://example.com/missing", "agent_1", 1)
	if missing.Success || !strings.Contains(missing.Error, "HTTP 404") {
		t.Fatalf("missing result = %#v", missing)
	}

	redir := crawler.Fetch(context.Background(), "http://example.com/redirect", "agent_1", 1)
	if !redir.Success || redir.FinalURL != "http://example.com/article" {
		t.Fatalf("redirect result = %#v", redir)
	}
	bad := crawler.Fetch(context.Background(), "http://example.com/badredirect", "agent_1", 1)
	if bad.Success || !strings.Contains(strings.ToLower(bad.Error), "unsafe redirect") {
		t.Fatalf("unsafe redirect result = %#v", bad)
	}
	hops := crawler.Fetch(context.Background(), "http://example.com/hop/0", "agent_1", 1)
	if hops.Success || !strings.Contains(hops.Error, "redirect") {
		t.Fatalf("too many redirects result = %#v", hops)
	}
	huge := crawler.Fetch(context.Background(), "http://example.com/huge", "agent_1", 1)
	if huge.Success || !strings.Contains(huge.Error, "exceeds") {
		t.Fatalf("huge response result = %#v", huge)
	}
}

func TestLaneW1BCrawlerAutoModeBrowserFallback(t *testing.T) {
	nativeMux := http.NewServeMux()
	nativeMux.HandleFunc("/spa", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<html><head><title>App</title></head><body><div id="root"></div><script>window.app=1</script></body></html>`)
	})
	nativeMux.HandleFunc("/rich", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, w1bTestArticleHTML("Native Rich", "This native page has plenty of readable content so the browser fallback should never be needed for it."))
	})
	nativeServer := httptest.NewServer(nativeMux)
	defer nativeServer.Close()

	var browserCalls atomic.Int64
	browser := NewBrowserClient("")
	browserMux := http.NewServeMux()
	browserMux.HandleFunc("/fetch", func(w http.ResponseWriter, r *http.Request) {
		browserCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"title":   "Rendered",
			"content": strings.Repeat("rendered browser content ", 20),
			"metadata": map[string]any{
				"final_url": "http://example.com/spa",
			},
		})
	})
	browserServer := httptest.NewServer(browserMux)
	defer browserServer.Close()
	browser.BaseURL = browserServer.URL

	cfg := &config.Config{
		CrawlerMode:              "auto",
		ScrapingTimeoutSeconds:   5,
		ScraplingServiceURL:      browserServer.URL,
		ScrapingAgentConcurrency: 1,
	}
	crawler := NewCrawler(cfg, w1bTestClientForServer(nativeServer), browser)

	spa := crawler.Fetch(context.Background(), "http://example.com/spa", "a", 1)
	if !spa.Success || !strings.Contains(spa.Content, "rendered browser content") {
		t.Fatalf("auto fallback result = %#v", spa)
	}
	if spa.Metadata["fetcher"] != "scrapling" {
		t.Fatalf("browser metadata = %#v", spa.Metadata)
	}
	if browserCalls.Load() != 1 {
		t.Fatalf("browser calls = %d", browserCalls.Load())
	}

	rich := crawler.Fetch(context.Background(), "http://example.com/rich", "a", 1)
	if !rich.Success || rich.Title != "Native Rich" || !strings.Contains(rich.Content, "plenty of readable content") {
		t.Fatalf("native rich result = %#v", rich)
	}
	if browserCalls.Load() != 1 {
		t.Fatalf("browser should not be called for rich native page, calls=%d", browserCalls.Load())
	}

	// Browser mode without a configured sidecar fails cleanly.
	browserOnly := NewCrawler(&config.Config{CrawlerMode: "browser", ScrapingTimeoutSeconds: 5}, w1bTestClientForServer(nativeServer))
	res := browserOnly.Fetch(context.Background(), "http://example.com/spa", "a", 1)
	if res.Success || !strings.Contains(res.Error, "not configured") {
		t.Fatalf("browser mode without service result = %#v", res)
	}
}

func TestLaneW1BCrawlerCloudProvider(t *testing.T) {
	var postTimeout any
	cloudMux := http.NewServeMux()
	cloudMux.HandleFunc("/scrape", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer secret-key" {
			http.Error(w, "bad auth", http.StatusUnauthorized)
			return
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		postTimeout = payload["timeout"]
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"title":   "Cloud Title",
			"content": "cloud rendered content",
		})
	})
	cloudServer := httptest.NewServer(cloudMux)
	defer cloudServer.Close()

	cfg := &config.Config{
		CrawlerMode:            "native",
		ScrapingProvider:       "cloud_api",
		CloudScrapingAPIURL:    cloudServer.URL + "/scrape",
		CloudScrapingAPIKey:    "secret-key",
		ScrapingTimeoutSeconds: 7,
		ScraplingServiceURL:    "",
	}
	crawler := NewCrawler(cfg)
	res := crawler.Fetch(context.Background(), "http://example.com/page", "a", 1)
	if !res.Success || res.Title != "Cloud Title" || res.Content != "cloud rendered content" {
		t.Fatalf("cloud fetch result = %#v", res)
	}
	if res.Metadata["fetcher"] != "cloud_api" || res.ContentHash != models.ComputeContentHash("cloud rendered content") {
		t.Fatalf("cloud metadata = %#v hash=%q", res.Metadata, res.ContentHash)
	}
	if postTimeout != float64(7) {
		t.Fatalf("cloud timeout payload = %#v", postTimeout)
	}
}

func TestLaneW1BDiscoverSubpagesBFSAndSitemap(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<html><body>
			<a href="/page2#section">Page 2</a>
			<a href="/page2">Duplicate</a>
			<a href="http://www.example.com/page3/">Page 3</a>
			<a href="/logo.png">Image</a>
			<a href="/doc.pdf">PDF</a>
			<a href="mailto:test@example.com">Mail</a>
			<a href="tel:123">Phone</a>
			<a href="javascript:void(0)">JS</a>
			<a href="https://external.com/out">External</a>
		</body></html>`)
	})
	mux.HandleFunc("/page2", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<html><body><a href="/deep">Deep</a></body></html>`)
	})
	mux.HandleFunc("/deep", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<html><body>Deep page</body></html>`)
	})
	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>
			<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
				<url><loc>http://example.com/from-sitemap</loc></url>
				<url><loc>http://example.com/map.pdf</loc></url>
				<url><loc>http://external.org/x</loc></url>
			</urlset>`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	cfg := &config.Config{CrawlerMode: "native", ScrapingTimeoutSeconds: 5}
	crawler := NewCrawler(cfg, w1bTestClientForServer(server))

	discovered, err := crawler.DiscoverSubpages(context.Background(), "http://example.com/start", 2, 20, "a", 1)
	if err != nil {
		t.Fatalf("discover error: %v", err)
	}
	byURL := map[string]int{}
	for _, item := range discovered {
		byURL[item.URL] = item.Depth
	}
	if len(discovered) == 0 || discovered[0].URL != "http://example.com/start" || discovered[0].Depth != 0 {
		t.Fatalf("seed missing/wrong: %#v", discovered)
	}
	want := map[string]int{
		"http://example.com/page2":        1,
		"http://www.example.com/page3":    1,
		"http://example.com/deep":         2,
		"http://example.com/from-sitemap": 1,
	}
	for link, depth := range want {
		got, ok := byURL[link]
		if !ok {
			t.Errorf("missing discovered URL %s in %#v", link, discovered)
			continue
		}
		if got != depth {
			t.Errorf("%s depth = %d, want %d", link, got, depth)
		}
	}
	for _, unwanted := range []string{
		"http://example.com/logo.png", "http://example.com/doc.pdf",
		"http://example.com/map.pdf", "https://external.com/out",
		"http://external.org/x",
	} {
		if _, ok := byURL[unwanted]; ok {
			t.Errorf("unexpected discovered URL %s", unwanted)
		}
	}

	limited, err := crawler.DiscoverSubpages(context.Background(), "http://example.com/start", 2, 2, "a", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 2 {
		t.Fatalf("maxPages not honored: %#v", limited)
	}

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := crawler.DiscoverSubpages(cancelledCtx, "http://example.com/start", 2, 20, "a", 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled discover error = %v", err)
	}
}

func TestLaneW1BDiscoverSubpagesSitemapIndex(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<html><body>no links</body></html>`)
	})
	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
			<sitemap><loc>http://example.com/sitemap-docs.xml</loc></sitemap>
		</sitemapindex>`)
	})
	mux.HandleFunc("/sitemap-docs.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
			<url><loc>http://example.com/doc1</loc></url>
			<url><loc>http://example.com/doc2</loc></url>
		</urlset>`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	crawler := NewCrawler(&config.Config{CrawlerMode: "native", ScrapingTimeoutSeconds: 5}, w1bTestClientForServer(server))
	discovered, err := crawler.DiscoverSubpages(context.Background(), "http://example.com/start", 1, 10, "a", 1)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, item := range discovered {
		got[item.URL] = true
	}
	for _, want := range []string{"http://example.com/start", "http://example.com/doc1", "http://example.com/doc2"} {
		if !got[want] {
			t.Errorf("missing %s in %#v", want, discovered)
		}
	}
}

func TestLaneW1BCrawlSite(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<html><body><a href="/a">A</a><a href="/b">B</a></body></html>`)
	})
	mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, w1bTestArticleHTML("Page A", "Page A has enough readable content to be extracted as a full article with useful information for the crawl result."))
	})
	mux.HandleFunc("/b", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, w1bTestArticleHTML("Page B", "Page B also has enough readable text content that readability can extract it cleanly for the crawler test suite."))
	})
	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	server := httptest.NewServer(mux)
	defer server.Close()

	cfg := &config.Config{CrawlerMode: "native", ScrapingTimeoutSeconds: 5}
	crawler := NewCrawler(cfg, w1bTestClientForServer(server))

	results := crawler.CrawlSite(context.Background(), "http://example.com/", 1, 10, "a", 1, func() bool { return false })
	if len(results) != 3 {
		t.Fatalf("got %d results: %#v", len(results), results)
	}
	depths := map[string]int{}
	for _, result := range results {
		if !result.Success {
			t.Errorf("page %s failed: %s", result.URL, result.Error)
		}
		if result.Content == "" || result.ContentHash == "" {
			t.Errorf("page %s missing content/hash", result.URL)
		}
		if result.Metadata["depth"] != result.Depth {
			t.Errorf("metadata depth mismatch for %s", result.URL)
		}
		depths[result.URL] = result.Depth
	}
	if depths["http://example.com/"] != 0 || depths["http://example.com/a"] != 1 || depths["http://example.com/b"] != 1 {
		t.Fatalf("depths = %#v", depths)
	}

	if got := crawler.CrawlSite(context.Background(), "http://example.com/", 1, 10, "a", 1, func() bool { return true }); len(got) != 0 {
		t.Fatalf("cancelled crawl returned %#v", got)
	}
}

func TestLaneW1BCrawlerConcurrencyLimit(t *testing.T) {
	var active atomic.Int64
	var maxActive atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		current := active.Add(1)
		for {
			prev := maxActive.Load()
			if current <= prev || maxActive.CompareAndSwap(prev, current) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		active.Add(-1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "slow response")
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	cfg := &config.Config{
		CrawlerMode:                  "native",
		ScrapingTimeoutSeconds:       5,
		ScrapingAgentConcurrency:     1,
		ScrapingWorkspaceConcurrency: 4,
	}
	crawler := NewCrawler(cfg, w1bTestClientForServer(server))
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := crawler.Fetch(context.Background(), "http://example.com/slow", "same-agent", 1)
			if !res.Success {
				t.Errorf("fetch failed: %s", res.Error)
			}
		}()
	}
	wg.Wait()
	if maxActive.Load() > 1 {
		t.Fatalf("agent concurrency limit violated: max active = %d", maxActive.Load())
	}
}
