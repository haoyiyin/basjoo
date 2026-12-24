package web

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

// TLSFiles describes the TLS certificate/key pair resolved from an SSL
// directory, mirroring nginx/docker-entrypoint.sh auto-detection.
type TLSFiles struct {
	CertPath string
	KeyPath  string
	Enabled  bool
	Warning  string
}

// ResolveTLSFiles looks for fullchain.pem/cert.pem and key.pem/privkey.pem in
// sslDir, verifies the pair and reports why HTTPS is disabled if it is not
// usable. It never fails HTTP startup.
func ResolveTLSFiles(sslDir string) TLSFiles {
	sslDir = strings.TrimSpace(sslDir)
	if sslDir == "" {
		return TLSFiles{}
	}

	info, err := os.Stat(sslDir)
	if err != nil {
		if os.IsNotExist(err) {
			return TLSFiles{}
		}
		return TLSFiles{Warning: fmt.Sprintf("SSL directory %s is not accessible: %v", sslDir, err)}
	}
	if !info.IsDir() {
		return TLSFiles{Warning: fmt.Sprintf("SSL path %s is not a directory", sslDir)}
	}

	certPath, certExists := pickReadableRegularFile([]string{
		filepath.Join(sslDir, "fullchain.pem"),
		filepath.Join(sslDir, "cert.pem"),
	})
	keyPath, keyExists := pickReadableRegularFile([]string{
		filepath.Join(sslDir, "key.pem"),
		filepath.Join(sslDir, "privkey.pem"),
	})

	if certPath == "" || keyPath == "" {
		if certExists || keyExists {
			return TLSFiles{Warning: fmt.Sprintf("SSL certificate files found in %s but the certificate/key pair is missing or unreadable", sslDir)}
		}
		return TLSFiles{}
	}

	if _, err := tls.LoadX509KeyPair(certPath, keyPath); err != nil {
		return TLSFiles{Warning: fmt.Sprintf("invalid SSL certificate/key pair (%s, %s): %v", certPath, keyPath, err)}
	}

	return TLSFiles{
		CertPath: certPath,
		KeyPath:  keyPath,
		Enabled:  true,
	}
}

func pickReadableRegularFile(candidates []string) (string, bool) {
	anyExists := false
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err != nil {
			continue
		}
		anyExists = true
		if !info.Mode().IsRegular() {
			continue
		}
		file, err := os.Open(candidate)
		if err != nil {
			continue
		}
		_ = file.Close()
		return candidate, true
	}
	return "", anyExists
}

// BuildTLSConfig loads a certificate/key pair and returns a TLS 1.2+ config.
func BuildTLSConfig(certPath, keyPath string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load TLS key pair: %w", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// HTTPSRedirectHandler serves /health directly and redirects every other
// request to HTTPS, enforcing SERVER_DOMAIN when configured.
func HTTPSRedirectHandler(serverDomain string, httpsPort int, healthHandler http.Handler) http.Handler {
	domains := parseAllowedDomains(serverDomain)
	allowed := make(map[string]struct{}, len(domains))
	for _, domain := range domains {
		allowed[domain] = struct{}{}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/health" {
			if healthHandler != nil {
				healthHandler.ServeHTTP(w, r)
				return
			}
			writeJSONResponse(w, r, http.StatusOK, struct {
				Status string `json:"status"`
			}{Status: "healthy"})
			return
		}

		requestHost := normalizeHost(r.Host)
		if len(domains) > 0 {
			if _, ok := allowed[requestHost]; !ok {
				setSecurityHeaders(w.Header())
				w.WriteHeader(http.StatusMisdirectedRequest)
				return
			}
		}

		targetHost := requestHost
		if len(domains) > 0 {
			targetHost = domains[0]
		}
		authority := targetHost
		if httpsPort != 0 && httpsPort != 443 {
			authority = net.JoinHostPort(targetHost, strconv.Itoa(httpsPort))
		}
		target := "https://" + authority + r.URL.RequestURI()
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	})
}

// HostGuardMiddleware restricts requests to SERVER_DOMAIN hosts (ignoring
// ports) while always allowing /health for probes.
func HostGuardMiddleware(serverDomain string) func(http.Handler) http.Handler {
	domains := parseAllowedDomains(serverDomain)
	allowed := make(map[string]struct{}, len(domains))
	for _, domain := range domains {
		allowed[domain] = struct{}{}
	}

	return func(next http.Handler) http.Handler {
		if len(allowed) == 0 {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				next.ServeHTTP(w, r)
				return
			}
			if _, ok := allowed[normalizeHost(r.Host)]; !ok {
				setSecurityHeaders(w.Header())
				w.WriteHeader(http.StatusMisdirectedRequest)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// SecurityHeadersMiddleware adds the baseline security headers and HSTS for
// TLS requests.
func SecurityHeadersMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			header := w.Header()
			setSecurityHeaders(header)
			if r.TLS != nil {
				header.Set("Strict-Transport-Security", "max-age=31536000")
			}
			next.ServeHTTP(w, r)
		})
	}
}

func setSecurityHeaders(header http.Header) {
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("X-Frame-Options", "SAMEORIGIN")
	header.Set("Referrer-Policy", "strict-origin-when-cross-origin")
}

func parseAllowedDomains(serverDomain string) []string {
	fields := strings.FieldsFunc(serverDomain, func(r rune) bool {
		return r == ',' || unicode.IsSpace(r)
	})
	seen := make(map[string]struct{}, len(fields))
	domains := make([]string, 0, len(fields))
	for _, field := range fields {
		host := normalizeHost(field)
		if host == "" {
			continue
		}
		if _, ok := seen[host]; ok {
			continue
		}
		seen[host] = struct{}{}
		domains = append(domains, host)
	}
	return domains
}

func normalizeHost(raw string) string {
	raw = strings.TrimSpace(strings.ToLower(raw))
	if raw == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		return strings.Trim(host, "[]")
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		return raw[1 : len(raw)-1]
	}
	return raw
}

// writeJSONResponse is shared by the web handlers and redirect/TLS helpers.
func writeJSONResponse(w http.ResponseWriter, r *http.Request, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		data = []byte(`{"detail":"Internal Server Error"}`)
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	if r == nil || r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}
