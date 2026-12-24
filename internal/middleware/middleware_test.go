package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/i18n"
	"github.com/haoyiyin/basjoo/internal/models"
)

func testConfig() *config.Config {
	return &config.Config{
		AllowedOrigins:            "*",
		AllowedMethods:            "GET,POST,PUT,DELETE,OPTIONS",
		AllowedHeaders:            "Content-Type,Authorization,X-Requested-With,Accept",
		RateLimitPerMinute:        100,
		RateLimitBurstSize:        100,
		CORSAllowNullOrigin:       false,
		TrustedProxyIPs:           "",
		LoginRateLimitMaxAttempts: 5,
	}
}

func TestTrustedProxies(t *testing.T) {
	networks := TrustedProxies([]string{"172.16.0.0/12", "127.0.0.1", "::1", "not-an-ip", ""})
	if len(networks) != 3 {
		t.Fatalf("networks = %d, want 3", len(networks))
	}
	if !isTrustedIP("172.17.0.10", networks) {
		t.Fatal("CIDR should contain 172.17.0.10")
	}
	if !isTrustedIP("127.0.0.1", networks) {
		t.Fatal("bare IPv4 should match /32")
	}
	if !isTrustedIP("::1", networks) {
		t.Fatal("bare IPv6 should match /128")
	}
	if isTrustedIP("8.8.8.8", networks) {
		t.Fatal("unrelated IP should not be trusted")
	}
}

func TestClientIP(t *testing.T) {
	trusted := TrustedProxies([]string{"172.16.0.0/12", "127.0.0.1"})

	t.Run("untrusted peer ignores forwarded headers", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "203.0.113.5:1234"
		r.Header.Set("X-Forwarded-For", "1.2.3.4")
		r.Header.Set("X-Real-IP", "5.6.7.8")
		if got := ClientIP(r, trusted); got != "203.0.113.5" {
			t.Fatalf("ClientIP = %q", got)
		}
	})

	t.Run("trusted peer walks XFF right to left", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "172.16.0.2:4000"
		r.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.7, 172.16.0.3")
		r.Header.Set("X-Real-IP", "5.6.7.8")
		if got := ClientIP(r, trusted); got != "198.51.100.7" {
			t.Fatalf("ClientIP = %q", got)
		}
	})

	t.Run("trusted peer falls back to X-Real-IP", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "172.16.0.2:4000"
		r.Header.Set("X-Forwarded-For", "172.16.0.3")
		r.Header.Set("X-Real-IP", "5.6.7.8")
		if got := ClientIP(r, trusted); got != "5.6.7.8" {
			t.Fatalf("ClientIP = %q", got)
		}
	})

	t.Run("trusted peer with no usable headers returns peer", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "127.0.0.1:9000"
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		if got := ClientIP(r, trusted); got != "127.0.0.1" {
			t.Fatalf("ClientIP = %q", got)
		}
	})

	t.Run("raw remote addr and unknown", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "198.51.100.4"
		if got := ClientIP(r, trusted); got != "198.51.100.4" {
			t.Fatalf("ClientIP = %q", got)
		}
		r.RemoteAddr = ""
		if got := ClientIP(r, trusted); got != "unknown" {
			t.Fatalf("ClientIP = %q", got)
		}
	})
}

func TestCORSHeaders(t *testing.T) {
	cfg := testConfig()
	cfg.AllowedOrigins = "https://a.test, https://b.test"

	r := httptest.NewRequest("GET", "/", nil)
	w := httptest.NewRecorder()
	ApplyCORSHeaders(w, r, cfg)
	if w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("no Origin should produce no CORS header")
	}

	r.Header.Set("Origin", "https://a.test")
	w = httptest.NewRecorder()
	w.Header().Set("Vary", "Accept-Encoding")
	ApplyCORSHeaders(w, r, cfg)
	ApplyCORSHeaders(w, r, cfg)
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://a.test" {
		t.Fatalf("allow-origin = %q", got)
	}
	if got := w.Header().Get("Vary"); got != "Accept-Encoding, Origin" {
		t.Fatalf("Vary = %q", got)
	}
	if got := w.Header().Get("Access-Control-Allow-Methods"); !strings.Contains(got, "POST") {
		t.Fatalf("methods = %q", got)
	}

	r.Header.Set("Origin", "https://evil.test")
	w = httptest.NewRecorder()
	ApplyCORSHeaders(w, r, cfg)
	if w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("unknown origin should not be allowed")
	}

	r.Header.Set("Origin", "null")
	w = httptest.NewRecorder()
	ApplyCORSHeaders(w, r, cfg)
	if w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("null origin should be rejected by default")
	}
	cfg.CORSAllowNullOrigin = true
	w = httptest.NewRecorder()
	ApplyCORSHeaders(w, r, cfg)
	if w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("null origin should be allowed when configured")
	}

	cfg.AllowedOrigins = "*"
	r.Header.Set("Origin", "https://anything.test")
	w = httptest.NewRecorder()
	ApplyCORSHeaders(w, r, cfg)
	if w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("wildcard origins should allow *")
	}
}

func TestCORSMiddlewarePreflight(t *testing.T) {
	cfg := testConfig()
	cfg.AllowedOrigins = "https://a.test"
	nextCalled := false
	handler := CORSMiddleware(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest("OPTIONS", "/api/v1/agent", nil)
	req.Header.Set("Origin", "https://a.test")
	req.Header.Set("Access-Control-Request-Method", "POST")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("preflight status = %d", w.Code)
	}
	if nextCalled {
		t.Fatal("preflight must not call next")
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "https://a.test" {
		t.Fatal("preflight missing CORS headers")
	}

	req2 := httptest.NewRequest("OPTIONS", "/api/v1/agent", nil)
	req2.Header.Set("Origin", "https://a.test")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req2)
	if !nextCalled {
		t.Fatal("non-preflight OPTIONS should pass through")
	}

	req3 := httptest.NewRequest("GET", "/api/v1/agent", nil)
	req3.Header.Set("Origin", "https://a.test")
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, req3)
	if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "https://a.test" {
		t.Fatal("normal response should carry CORS headers")
	}
}

func TestSlidingWindowLimiterAllowAndCount(t *testing.T) {
	var limiter SlidingWindowLimiter
	allowed, remaining, retry := limiter.Allow("k", 2, time.Minute)
	if !allowed || remaining != 1 || retry != 0 {
		t.Fatalf("first Allow = %v,%d,%d", allowed, remaining, retry)
	}
	allowed, remaining, _ = limiter.Allow("k", 2, time.Minute)
	if !allowed || remaining != 0 {
		t.Fatalf("second Allow = %v,%d", allowed, remaining)
	}
	allowed, remaining, retry = limiter.Allow("k", 2, time.Minute)
	if allowed || remaining != 0 || retry <= 0 {
		t.Fatalf("third Allow = %v,%d,%d", allowed, remaining, retry)
	}

	count, _ := limiter.Count("k", time.Minute)
	if count != 2 {
		t.Fatalf("Count = %d, want 2", count)
	}
	count, _ = limiter.Count("k", time.Minute)
	if count != 2 {
		t.Fatal("Count must not record events")
	}
	limiter.Record("other")
	if count, _ := limiter.Count("other", time.Minute); count != 1 {
		t.Fatalf("Record count = %d", count)
	}

	limiter.Reset()
	if count, _ := limiter.Count("k", time.Minute); count != 0 {
		t.Fatalf("after Reset count = %d", count)
	}
}

func TestSlidingWindowLimiterWindowExpiry(t *testing.T) {
	var limiter SlidingWindowLimiter
	limiter.Allow("k", 1, 40*time.Millisecond)
	if allowed, _, _ := limiter.Allow("k", 1, 40*time.Millisecond); allowed {
		t.Fatal("should be limited inside window")
	}
	time.Sleep(60 * time.Millisecond)
	if allowed, _, _ := limiter.Allow("k", 1, 40*time.Millisecond); !allowed {
		t.Fatal("should be allowed after window expiry")
	}
}

func TestSlidingWindowLimiterCleanup(t *testing.T) {
	var limiter SlidingWindowLimiter
	limiter.Record("old")
	time.Sleep(25 * time.Millisecond)
	limiter.Record("fresh")
	limiter.Cleanup(10 * time.Millisecond)

	if count, _ := limiter.Count("old", time.Hour); count != 0 {
		t.Fatalf("old should be evicted, count = %d", count)
	}
	if count, _ := limiter.Count("fresh", time.Hour); count != 1 {
		t.Fatalf("fresh should remain, count = %d", count)
	}
}

func TestSlidingWindowLimiterConcurrent(t *testing.T) {
	limiter := NewSlidingWindowLimiter()
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowedCount := 0
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if allowed, _, _ := limiter.Allow("hot", 10, time.Minute); allowed {
				mu.Lock()
				allowedCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowedCount != 10 {
		t.Fatalf("allowed = %d, want 10", allowedCount)
	}
}

func TestRateLimitMiddleware(t *testing.T) {
	cfg := testConfig()
	cfg.RateLimitPerMinute = 2
	cfg.RateLimitBurstSize = 10
	limiter := NewPublicLimiter()
	handler := RateLimitMiddleware(cfg, nil, limiter)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	newReq := func(path, origin string) *http.Request {
		req := httptest.NewRequest("POST", path, nil)
		req.RemoteAddr = "198.51.100.10:1234"
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		return req
	}

	w := httptest.NewRecorder()
	handler.ServeHTTP(w, newReq("/api/v1/chat/stream", "https://a.test"))
	if w.Code != http.StatusOK {
		t.Fatalf("first status = %d", w.Code)
	}
	if w.Header().Get("X-RateLimit-Limit") != "2" || w.Header().Get("X-RateLimit-Remaining") != "1" {
		t.Fatalf("headers = %q/%q", w.Header().Get("X-RateLimit-Limit"), w.Header().Get("X-RateLimit-Remaining"))
	}

	w = httptest.NewRecorder()
	handler.ServeHTTP(w, newReq("/api/v1/chat/stream", "https://a.test"))
	if w.Header().Get("X-RateLimit-Remaining") != "0" {
		t.Fatalf("second remaining = %q", w.Header().Get("X-RateLimit-Remaining"))
	}

	w = httptest.NewRecorder()
	handler.ServeHTTP(w, newReq("/api/v1/chat/stream", "https://a.test"))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("third status = %d", w.Code)
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("429 must carry CORS headers")
	}
	if w.Header().Get("X-RateLimit-Limit") != "2" || w.Header().Get("X-RateLimit-Remaining") != "0" {
		t.Fatal("429 missing rate limit headers")
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("429 body not JSON: %v", err)
	}
	if body["detail"] != "请求过于频繁，请稍后再试" || body["error"] != "rate_limit_exceeded" {
		t.Fatalf("429 body = %#v", body)
	}

	// Non-public paths and OPTIONS bypass the limiter entirely.
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, newReq("/api/v1/agent", ""))
	if w.Code != http.StatusOK || w.Header().Get("X-RateLimit-Limit") != "" {
		t.Fatalf("non-public should bypass: code=%d header=%q", w.Code, w.Header().Get("X-RateLimit-Limit"))
	}
	opt := newReq("/api/v1/chat/stream", "")
	opt.Method = http.MethodOptions
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, opt)
	if w.Code != http.StatusOK || w.Header().Get("X-RateLimit-Limit") != "" {
		t.Fatal("OPTIONS should bypass")
	}
}

func TestRateLimitMiddlewareBurst(t *testing.T) {
	cfg := testConfig()
	cfg.RateLimitPerMinute = 100
	cfg.RateLimitBurstSize = 2
	handler := RateLimitMiddleware(cfg, nil, NewPublicLimiter())(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest("GET", "/api/v1/config:public", nil)
		req.RemoteAddr = "198.51.100.11:1234"
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("request %d status = %d", i, w.Code)
		}
	}
	req := httptest.NewRequest("GET", "/api/v1/config:public", nil)
	req.RemoteAddr = "198.51.100.11:1234"
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("burst request status = %d", w.Code)
	}
}

func TestLoginRateLimiter(t *testing.T) {
	var limiter LoginRateLimiter
	for i := 0; i < 5; i++ {
		if allowed, _ := limiter.Check("1.2.3.4", "user@example.com", 2, 60); !allowed {
			t.Fatalf("read-only Check should stay allowed at attempt %d", i)
		}
	}

	limiter.RecordFailure("1.2.3.4", " User@Example.COM ")
	limiter.RecordFailure("1.2.3.4", "user@example.com")

	allowed, retry := limiter.Check("1.2.3.4", "user@example.com", 2, 60)
	if allowed || retry <= 0 {
		t.Fatalf("Check after 2 failures = %v,%d", allowed, retry)
	}

	// Account key works across IPs and is case/trim-insensitive.
	limiter.Reset()
	limiter.RecordFailure("1.1.1.1", "acct@example.com")
	limiter.RecordFailure("1.1.1.1", "acct@example.com")
	if allowed, _ := limiter.Check("9.9.9.9", " ACCT@example.com ", 2, 60); allowed {
		t.Fatal("account counter should block a different IP")
	}

	// IP key works across different accounts.
	limiter.Reset()
	limiter.RecordFailure("2.2.2.2", "a@example.com")
	limiter.RecordFailure("2.2.2.2", "b@example.com")
	if allowed, _ := limiter.Check("2.2.2.2", "c@example.com", 2, 60); allowed {
		t.Fatal("IP counter should block a different account")
	}
}

func TestAgentChatRateLimiter(t *testing.T) {
	var limiter AgentChatRateLimiter
	if !limiter.Allow("agt_a", "visitor1", 2) || !limiter.Allow("agt_a", "visitor1", 2) {
		t.Fatal("first two turns should be allowed")
	}
	if limiter.Allow("agt_a", "visitor1", 2) {
		t.Fatal("third turn should be denied")
	}
	if !limiter.Allow("agt_b", "visitor1", 2) {
		t.Fatal("different agent should have its own window")
	}
	if !limiter.Allow("agt_a", "visitor2", 2) {
		t.Fatal("different visitor should have its own window")
	}
	for i := 0; i < 100; i++ {
		if !limiter.Allow("agt_a", "unlimited", 0) {
			t.Fatal("maxPerMinute 0 must be unlimited")
		}
	}
}

func TestBodyLimitMiddleware(t *testing.T) {
	cfg := testConfig()
	handler := BodyLimitMiddleware(cfg, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("POST", "/api/v1/agent", nil)
	req.ContentLength = int64(models.DefaultBodySizeLimit + 1)
	req.Header.Set("Origin", "https://a.test")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d", w.Code)
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("413 must carry CORS headers")
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("413 body: %v", err)
	}
	if body["detail"] != "请求体过大，最大允许 10MB" {
		t.Fatalf("detail = %q", body["detail"])
	}

	uploadReq := httptest.NewRequest("POST", "/api/v1/knowledge-bases/kb123/files:upload", nil)
	uploadReq.ContentLength = int64(models.DefaultBodySizeLimit + 1)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, uploadReq)
	if w.Code != http.StatusOK {
		t.Fatalf("upload path should allow larger body, status = %d", w.Code)
	}

	legacyUpload := httptest.NewRequest("POST", "/api/v1/files:upload", nil)
	legacyUpload.ContentLength = int64(models.FileUploadBodyLimit + 1)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, legacyUpload)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("upload over 105MB status = %d", w.Code)
	}
}

func TestBodyLimitChunkedBody(t *testing.T) {
	cfg := testConfig()
	var readErr error
	handler := BodyLimitMiddleware(cfg, nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, readErr = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest("POST", "/api/v1/agent", bytes.NewReader(make([]byte, models.DefaultBodySizeLimit+1)))
	req.ContentLength = -1
	req.Header.Del("Content-Length")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if readErr == nil {
		t.Fatal("reading an oversized chunked body should fail")
	}
}

func TestRecoveryMiddleware(t *testing.T) {
	cfg := testConfig()
	oldWriter := log.Writer()
	oldFlags := log.Flags()
	log.SetOutput(io.Discard)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})

	handler := RecoveryMiddleware(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	}))
	req := httptest.NewRequest("GET", "/boom", nil)
	req.Header.Set("Origin", "https://a.test")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", w.Code)
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal("500 must carry CORS headers")
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["detail"] != "Internal server error" {
		t.Fatalf("body = %q err=%v", w.Body.String(), err)
	}

	// A panic after headers were written must not overwrite the response.
	partial := RecoveryMiddleware(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("partial"))
		panic("late")
	}))
	w = httptest.NewRecorder()
	partial.ServeHTTP(w, httptest.NewRequest("GET", "/late", nil))
	if w.Code != http.StatusAccepted || w.Body.String() != "partial" {
		t.Fatalf("partial response changed: code=%d body=%q", w.Code, w.Body.String())
	}
}

func TestLoggingMiddlewarePreservesInterfaces(t *testing.T) {
	oldWriter := log.Writer()
	oldFlags := log.Flags()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})

	var flusherOK, hijackerOK bool
	handler := LoggingMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, flusherOK = w.(http.Flusher)
		_, hijackerOK = w.(http.Hijacker)
		w.WriteHeader(http.StatusNoContent)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/stream", nil))
	if !flusherOK || !hijackerOK {
		t.Fatalf("interfaces: flusher=%v hijacker=%v", flusherOK, hijackerOK)
	}
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d", w.Code)
	}
	logged := buf.String()
	if !strings.Contains(logged, "REQUEST: GET /stream") || !strings.Contains(logged, "RESPONSE: 204 GET /stream") {
		t.Fatalf("log output = %q", logged)
	}
}

func TestI18nMiddleware(t *testing.T) {
	var got string
	handler := I18nMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = LocaleFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/v1/agent?locale=en-US", nil)
	req.Header.Set("Accept-Language", "zh-CN")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got != "en-US" {
		t.Fatalf("query locale = %q", got)
	}

	req = httptest.NewRequest("GET", "/api/v1/agent", nil)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got != "en-US" {
		t.Fatalf("header locale = %q", got)
	}

	req = httptest.NewRequest("GET", "/api/v1/agent", nil)
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got != i18n.DefaultLocale {
		t.Fatalf("default locale = %q", got)
	}
	if LocaleFromContext(context.Background()) != i18n.DefaultLocale {
		t.Fatal("missing context should default")
	}
}
