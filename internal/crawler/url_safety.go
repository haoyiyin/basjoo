package crawler

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	resolverCacheMaxEntries = 512
	resolverCacheTTL        = 5 * time.Minute
	resolverLookupTimeout   = 5 * time.Second
)

// ResolverFunc resolves a hostname to IP addresses. It is a variable so unit
// tests (and specialised deployments) can substitute a deterministic resolver
// without touching the network.
type ResolverFunc func(ctx context.Context, host string) ([]net.IPAddr, error)

// LookupIPAddr is the resolver used by ValidateURLSafe and SafeDialContext.
// Tests may replace it directly or through SetResolver.
var LookupIPAddr ResolverFunc = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

type dnsCacheEntry struct {
	safe    bool
	reason  string
	expires time.Time
}

var (
	resolverCacheMu sync.Mutex
	resolverCache   = make(map[string]dnsCacheEntry)
)

// SetResolver replaces the DNS resolver used by the SSRF checks and clears
// the DNS safety cache. Passing nil restores net.DefaultResolver.
func SetResolver(fn ResolverFunc) {
	resolverCacheMu.Lock()
	defer resolverCacheMu.Unlock()
	if fn == nil {
		LookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return net.DefaultResolver.LookupIPAddr(ctx, host)
		}
	} else {
		LookupIPAddr = fn
	}
	resolverCache = make(map[string]dnsCacheEntry)
}

// ResetResolverCache clears the DNS safety cache.
func ResetResolverCache() {
	resolverCacheMu.Lock()
	resolverCache = make(map[string]dnsCacheEntry)
	resolverCacheMu.Unlock()
}

func getResolver() ResolverFunc {
	resolverCacheMu.Lock()
	fn := LookupIPAddr
	resolverCacheMu.Unlock()
	if fn == nil {
		return func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return net.DefaultResolver.LookupIPAddr(ctx, host)
		}
	}
	return fn
}

// IsUnsafeIP reports whether ip belongs to a range the crawler must not reach
// when SSRF protection is enabled. 198.18.0.0/15 (the IANA benchmarking range)
// is deliberately allowed because some hosting providers hand real sites out
// from that range, matching backend/services/url_safety.py.
func IsUnsafeIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
		// 198.18.0.0/15 is the IANA benchmarking range.
		if ip[0] == 198 && (ip[1]&0xfe) == 18 {
			return false
		}
	}
	if ip.IsLoopback() || ip.IsPrivate() {
		return true
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	return false
}

// resolveHostSafe resolves hostname (through the bounded cache) and checks
// every returned address.
func resolveHostSafe(hostname string) (bool, string) {
	key := strings.ToLower(hostname)
	now := time.Now()

	resolverCacheMu.Lock()
	if entry, ok := resolverCache[key]; ok {
		if now.Before(entry.expires) {
			resolverCacheMu.Unlock()
			return entry.safe, entry.reason
		}
		delete(resolverCache, key)
	}
	resolver := LookupIPAddr
	resolverCacheMu.Unlock()
	if resolver == nil {
		resolver = func(ctx context.Context, host string) ([]net.IPAddr, error) {
			return net.DefaultResolver.LookupIPAddr(ctx, host)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), resolverLookupTimeout)
	defer cancel()
	addrs, err := resolver(ctx, key)
	if err != nil {
		reason := fmt.Sprintf("DNS resolution failed: %v", err)
		storeResolverCache(key, false, reason, now)
		return false, reason
	}
	if len(addrs) == 0 {
		reason := "DNS resolution failed: no addresses returned"
		storeResolverCache(key, false, reason, now)
		return false, reason
	}
	for _, addr := range addrs {
		if addr.IP == nil {
			continue
		}
		if IsUnsafeIP(addr.IP) {
			reason := fmt.Sprintf("Resolved to blocked IP %s", addr.IP.String())
			storeResolverCache(key, false, reason, now)
			return false, reason
		}
	}
	storeResolverCache(key, true, "", now)
	return true, ""
}

func storeResolverCache(key string, safe bool, reason string, now time.Time) {
	expires := now.Add(resolverCacheTTL)
	resolverCacheMu.Lock()
	defer resolverCacheMu.Unlock()
	if len(resolverCache) >= resolverCacheMaxEntries {
		var oldestKey string
		var oldestExpiry time.Time
		for k, entry := range resolverCache {
			if now.After(entry.expires) {
				delete(resolverCache, k)
				continue
			}
			if oldestKey == "" || entry.expires.Before(oldestExpiry) {
				oldestKey = k
				oldestExpiry = entry.expires
			}
		}
		if len(resolverCache) >= resolverCacheMaxEntries && oldestKey != "" {
			delete(resolverCache, oldestKey)
		}
	}
	resolverCache[key] = dnsCacheEntry{safe: safe, reason: reason, expires: expires}
}

// ValidateURLSafe checks that rawURL is safe to fetch.
//
// Input hygiene (scheme, embedded credentials, empty host, localhost and
// direct IP literals) always runs. The resolved-IP check only runs when
// ssrfEnabled is true, mirroring backend/services/url_safety.py.
func ValidateURLSafe(rawURL string, ssrfEnabled bool) (bool, string) {
	if strings.TrimSpace(rawURL) == "" {
		return false, "URL is empty"
	}

	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false, fmt.Sprintf("Invalid URL: %v", err)
	}

	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return false, fmt.Sprintf("Scheme '%s' is not allowed", scheme)
	}

	if parsed.User != nil {
		return false, "URLs with embedded credentials are not allowed"
	}

	hostname := parsed.Hostname()
	if hostname == "" {
		return false, "URL has no hostname"
	}

	hostnameLower := strings.ToLower(hostname)
	if hostnameLower == "localhost" {
		return false, "localhost is not allowed"
	}

	if net.ParseIP(hostnameLower) != nil {
		return false, "Direct IP literals are not allowed"
	}

	if !ssrfEnabled {
		return true, ""
	}

	return resolveHostSafe(hostnameLower)
}

// SafeDialer returns a net.Dialer that enforces the same IP safety rules at
// connect time when ssrfEnabled is true. Control validates the literal remote
// address, so DNS-rebinding between validation and connect cannot bypass it.
func SafeDialer(ssrfEnabled bool) *net.Dialer {
	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if ssrfEnabled {
		dialer.Control = func(network, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				host = address
			}
			ip := net.ParseIP(host)
			if ip != nil && IsUnsafeIP(ip) {
				return fmt.Errorf("blocked unsafe IP %s", ip.String())
			}
			return nil
		}
	}
	return dialer
}

// SafeDialContext returns a context-aware dial function suitable for
// http.Transport.DialContext. When ssrfEnabled is true it resolves the host,
// rejects the connection if any resolved address is unsafe, and dials one of
// the validated literal addresses instead of resolving the hostname again.
func SafeDialContext(ssrfEnabled bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	base := SafeDialer(ssrfEnabled)
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !ssrfEnabled {
			return base.DialContext(ctx, network, addr)
		}

		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if ip := net.ParseIP(host); ip != nil {
			if IsUnsafeIP(ip) {
				return nil, fmt.Errorf("blocked unsafe IP %s", ip.String())
			}
			return base.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}

		resolver := getResolver()
		addrs, err := resolver(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("DNS resolution failed: %w", err)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("DNS resolution failed: no addresses returned")
		}
		for _, resolved := range addrs {
			if resolved.IP == nil || IsUnsafeIP(resolved.IP) {
				ipText := "<nil>"
				if resolved.IP != nil {
					ipText = resolved.IP.String()
				}
				return nil, fmt.Errorf("blocked unsafe resolved IP %s", ipText)
			}
		}

		var lastErr error
		for _, resolved := range addrs {
			if resolved.IP == nil {
				continue
			}
			conn, dialErr := base.DialContext(ctx, network, net.JoinHostPort(resolved.IP.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
			if ctx.Err() != nil {
				break
			}
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("no usable resolved addresses for %s", host)
		}
		return nil, lastErr
	}
}
