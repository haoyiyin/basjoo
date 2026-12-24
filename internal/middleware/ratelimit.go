package middleware

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
)

var publicRateLimitPathPrefixes = []string{
	"/api/v1/chat",
	"/api/v1/contexts",
	"/api/v1/config:public",
}

// SlidingWindowLimiter is a mutex-protected, bounded-memory in-memory sliding
// window limiter.
type SlidingWindowLimiter struct {
	mu      sync.Mutex
	buckets map[string][]time.Time
}

// NewSlidingWindowLimiter returns an empty limiter. The zero value is also
// ready for use.
func NewSlidingWindowLimiter() *SlidingWindowLimiter {
	return &SlidingWindowLimiter{buckets: make(map[string][]time.Time)}
}

func (l *SlidingWindowLimiter) ensureBucketsLocked() {
	if l.buckets == nil {
		l.buckets = make(map[string][]time.Time)
	}
}

func pruneTimestamps(timestamps []time.Time, now time.Time, window time.Duration) []time.Time {
	cutoff := now.Add(-window)
	idx := 0
	for idx < len(timestamps) && !timestamps[idx].After(cutoff) {
		idx++
	}
	if idx == 0 {
		return timestamps
	}
	if idx >= len(timestamps) {
		return nil
	}
	return append(timestamps[:0], timestamps[idx:]...)
}

func retryAfterSeconds(now time.Time, oldest time.Time, window time.Duration) int {
	remaining := window - now.Sub(oldest)
	if remaining <= 0 {
		return 0
	}
	seconds := int(math.Ceil(remaining.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	return seconds
}

// Allow checks the key's sliding window and records an event atomically when
// under budget.
func (l *SlidingWindowLimiter) Allow(key string, maxRequests int, window time.Duration) (bool, int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureBucketsLocked()

	now := time.Now()
	timestamps := pruneTimestamps(l.buckets[key], now, window)
	if len(timestamps) == 0 {
		delete(l.buckets, key)
		timestamps = nil
	}

	if maxRequests <= 0 {
		l.buckets[key] = timestamps
		return true, 0, 0
	}

	if len(timestamps) >= maxRequests {
		l.buckets[key] = timestamps
		retry := retryAfterSeconds(now, timestamps[0], window)
		if retry < 1 {
			retry = 1
		}
		return false, 0, retry
	}

	timestamps = append(timestamps, now)
	l.buckets[key] = timestamps
	remaining := maxRequests - len(timestamps)
	if remaining < 0 {
		remaining = 0
	}
	return true, remaining, 0
}

// Count returns the number of events currently inside the window without
// recording a new event.
func (l *SlidingWindowLimiter) Count(key string, window time.Duration) (int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		return 0, 0
	}

	now := time.Now()
	timestamps := pruneTimestamps(l.buckets[key], now, window)
	if len(timestamps) == 0 {
		delete(l.buckets, key)
		return 0, 0
	}
	l.buckets[key] = timestamps

	return len(timestamps), retryAfterSeconds(now, timestamps[0], window)
}

// Record records one event timestamp for key.
func (l *SlidingWindowLimiter) Record(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ensureBucketsLocked()
	l.buckets[key] = append(l.buckets[key], time.Now())
}

// Cleanup removes keys whose newest event is older than maxAge so memory does
// not grow without bound.
func (l *SlidingWindowLimiter) Cleanup(maxAge time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buckets) == 0 {
		return
	}

	now := time.Now()
	cutoff := now.Add(-maxAge)
	for key, timestamps := range l.buckets {
		kept := timestamps[:0]
		for _, timestamp := range timestamps {
			if maxAge > 0 && timestamp.After(cutoff) {
				kept = append(kept, timestamp)
			}
		}
		if len(kept) == 0 {
			delete(l.buckets, key)
			continue
		}
		l.buckets[key] = kept
	}
}

// Reset clears all buckets.
func (l *SlidingWindowLimiter) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buckets = make(map[string][]time.Time)
}

// PublicLimiter enforces the public API per-second burst and per-minute sliding
// window limits.
type PublicLimiter struct {
	mu     sync.Mutex
	minute SlidingWindowLimiter
	burst  SlidingWindowLimiter
}

// NewPublicLimiter returns a ready-to-use public limiter. The zero value is
// also usable.
func NewPublicLimiter() *PublicLimiter {
	return &PublicLimiter{}
}

// Allow atomically checks both windows and records an event when allowed.
func (l *PublicLimiter) Allow(key string, perMinute, burst int) (bool, int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if burst > 0 {
		count, retry := l.burst.Count(key, time.Second)
		if count >= burst {
			return false, 0, retry
		}
	}
	minuteCount := 0
	if perMinute > 0 {
		var retry int
		minuteCount, retry = l.minute.Count(key, time.Minute)
		if minuteCount >= perMinute {
			return false, 0, retry
		}
	}

	if burst > 0 {
		l.burst.Record(key)
	}
	if perMinute > 0 {
		l.minute.Record(key)
		minuteCount++
		remaining := perMinute - minuteCount
		if remaining < 0 {
			remaining = 0
		}
		return true, remaining, 0
	}
	return true, 0, 0
}

// Cleanup evicts stale buckets from both internal windows.
func (l *PublicLimiter) Cleanup(maxAge time.Duration) {
	l.minute.Cleanup(maxAge)
	l.burst.Cleanup(maxAge)
}

// Reset clears both internal windows.
func (l *PublicLimiter) Reset() {
	l.minute.Reset()
	l.burst.Reset()
}

func shouldApplyPublicRateLimit(r *http.Request) bool {
	if r.Method == http.MethodOptions {
		return false
	}
	path := r.URL.Path
	for _, prefix := range publicRateLimitPathPrefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func writeJSONError(w http.ResponseWriter, status int, body any) {
	payload, err := json.Marshal(body)
	if err != nil {
		payload = []byte(`{"detail":"Internal server error"}`)
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

// RateLimitMiddleware applies public API rate limits keyed by client IP. Early
// 429 responses carry the same CORS policy as normal responses.
func RateLimitMiddleware(cfg *config.Config, trusted []*net.IPNet, limiter *PublicLimiter) func(http.Handler) http.Handler {
	if cfg == nil {
		cfg = &config.Config{RateLimitPerMinute: 100, RateLimitBurstSize: 100}
	}
	if limiter == nil {
		limiter = NewPublicLimiter()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !shouldApplyPublicRateLimit(r) {
				next.ServeHTTP(w, r)
				return
			}

			clientIP := ClientIP(r, trusted)
			allowed, remaining, _ := limiter.Allow(clientIP, cfg.RateLimitPerMinute, cfg.RateLimitBurstSize)
			limitHeader := strconv.Itoa(cfg.RateLimitPerMinute)
			if !allowed {
				log.Printf("Rate limit exceeded for IP %s", clientIP)
				ApplyCORSHeaders(w, r, cfg)
				w.Header().Set("X-RateLimit-Limit", limitHeader)
				w.Header().Set("X-RateLimit-Remaining", "0")
				writeJSONError(w, http.StatusTooManyRequests, struct {
					Detail string `json:"detail"`
					Error  string `json:"error"`
				}{
					Detail: "请求过于频繁，请稍后再试",
					Error:  "rate_limit_exceeded",
				})
				return
			}

			w.Header().Set("X-RateLimit-Limit", limitHeader)
			w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
			next.ServeHTTP(w, r)
		})
	}
}

// LoginRateLimiter tracks failed login attempts against both the client IP and
// a hashed account identifier. Checks are read-only; callers record only
// failures.
type LoginRateLimiter struct {
	limiter SlidingWindowLimiter
}

// NewLoginRateLimiter returns an empty login limiter. The zero value is also
// ready for use.
func NewLoginRateLimiter() *LoginRateLimiter {
	return &LoginRateLimiter{}
}

func loginIPKey(ip string) string {
	return "login:ip:" + ip
}

func loginAccountKey(email string) string {
	normalized := strings.ToLower(strings.TrimSpace(email))
	digest := sha256.Sum256([]byte(normalized))
	return "login:acct:" + hex.EncodeToString(digest[:])
}

// Check returns whether both the IP and account counters are under budget. It
// never records an attempt.
func (l *LoginRateLimiter) Check(ip, email string, maxAttempts, windowSeconds int) (bool, int) {
	if maxAttempts <= 0 {
		return true, 0
	}
	window := time.Duration(windowSeconds) * time.Second

	ipCount, ipRetry := l.limiter.Count(loginIPKey(ip), window)
	if ipCount >= maxAttempts {
		return false, ipRetry
	}
	accountCount, accountRetry := l.limiter.Count(loginAccountKey(email), window)
	if accountCount >= maxAttempts {
		return false, accountRetry
	}
	return true, 0
}

// RecordFailure charges one failed login attempt against both keys.
func (l *LoginRateLimiter) RecordFailure(ip, email string) {
	l.limiter.Record(loginIPKey(ip))
	l.limiter.Record(loginAccountKey(email))
}

// Cleanup evicts stale login buckets.
func (l *LoginRateLimiter) Cleanup(maxAge time.Duration) {
	l.limiter.Cleanup(maxAge)
}

// Reset clears all login buckets.
func (l *LoginRateLimiter) Reset() {
	l.limiter.Reset()
}

// AgentChatRateLimiter enforces per-agent, per-visitor/client limits.
type AgentChatRateLimiter struct {
	limiter SlidingWindowLimiter
}

// NewAgentChatRateLimiter returns an empty agent limiter. The zero value is
// also ready for use.
func NewAgentChatRateLimiter() *AgentChatRateLimiter {
	return &AgentChatRateLimiter{}
}

// Allow reports whether the agent/client pair may send another message this
// minute. maxPerMinute <= 0 means unlimited and records nothing.
func (l *AgentChatRateLimiter) Allow(agentID, clientKey string, maxPerMinute int) bool {
	if maxPerMinute <= 0 {
		return true
	}
	key := "agent:" + agentID + ":" + clientKey
	allowed, _, _ := l.limiter.Allow(key, maxPerMinute, time.Minute)
	return allowed
}

// Cleanup evicts stale agent buckets.
func (l *AgentChatRateLimiter) Cleanup(maxAge time.Duration) {
	l.limiter.Cleanup(maxAge)
}

// Reset clears all agent buckets.
func (l *AgentChatRateLimiter) Reset() {
	l.limiter.Reset()
}
