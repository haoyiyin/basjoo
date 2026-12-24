package middleware

import (
	"log"
	"net"
	"net/http"
	"strings"
)

// TrustedProxies parses configured proxy entries into IP networks. Bare IPv4
// addresses become /32 and bare IPv6 addresses become /128; CIDR entries are
// used as-is. Invalid entries are ignored with a warning.
func TrustedProxies(entries []string) []*net.IPNet {
	networks := make([]*net.IPNet, 0, len(entries))
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}

		if ip := net.ParseIP(entry); ip != nil {
			var network *net.IPNet
			if ip4 := ip.To4(); ip4 != nil {
				network = &net.IPNet{IP: ip4, Mask: net.CIDRMask(32, 32)}
			} else {
				network = &net.IPNet{IP: ip.To16(), Mask: net.CIDRMask(128, 128)}
			}
			networks = append(networks, network)
			continue
		}

		_, network, err := net.ParseCIDR(entry)
		if err != nil {
			log.Printf("Ignoring invalid TRUSTED_PROXY_IPS entry %q: %v", entry, err)
			continue
		}
		networks = append(networks, network)
	}
	return networks
}

// isTrustedIP reports whether candidate parses as an IP inside one of the
// trusted networks.
func isTrustedIP(candidate string, trusted []*net.IPNet) bool {
	ip := net.ParseIP(strings.TrimSpace(candidate))
	if ip == nil {
		return false
	}
	for _, network := range trusted {
		if network != nil && network.Contains(ip) {
			return true
		}
	}
	return false
}

// ClientIP returns the originating client IP, believing forwarded headers only
// when the immediate socket peer is a trusted proxy. X-Forwarded-For is walked
// from right to left because only the rightmost hops were appended by our own
// infrastructure.
func ClientIP(r *http.Request, trusted []*net.IPNet) string {
	if r == nil {
		return "unknown"
	}

	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	peer = strings.TrimSpace(peer)
	peer = strings.Trim(peer, "[]")

	if peer == "" {
		return "unknown"
	}
	if !isTrustedIP(peer, trusted) {
		return peer
	}

	forwarded := r.Header.Get("X-Forwarded-For")
	if forwarded != "" {
		parts := strings.Split(forwarded, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			candidate := strings.TrimSpace(parts[i])
			if candidate == "" {
				continue
			}
			if !isTrustedIP(candidate, trusted) {
				return candidate
			}
		}
	}

	if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" {
		if !isTrustedIP(realIP, trusted) {
			return realIP
		}
	}

	return peer
}
