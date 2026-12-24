package middleware

import (
	"net/http"
	"strings"

	"github.com/haoyiyin/basjoo/internal/config"
)

func appendVaryHeader(header http.Header, value string) {
	existing := header.Get("Vary")
	if existing == "" {
		header.Set("Vary", value)
		return
	}

	values := make([]string, 0, 4)
	found := false
	for _, item := range strings.Split(existing, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		values = append(values, item)
		if item == value {
			found = true
		}
	}
	if !found {
		values = append(values, value)
	}
	header.Set("Vary", strings.Join(values, ", "))
}

func corsMethods(cfg *config.Config) string {
	return strings.Join(cfg.CORSMethodsList(), ", ")
}

func corsHeaders(cfg *config.Config) string {
	return strings.Join(cfg.CORSHeadersList(), ", ")
}

func setSimpleCORSHeaders(header http.Header, origin string, cfg *config.Config) {
	header.Set("Access-Control-Allow-Origin", origin)
	header.Set("Access-Control-Allow-Methods", corsMethods(cfg))
	header.Set("Access-Control-Allow-Headers", corsHeaders(cfg))
}

// ApplyCORSHeaders applies the shared early-response CORS policy. It is also
// used by middleware that can answer before the normal CORS middleware runs.
func ApplyCORSHeaders(w http.ResponseWriter, r *http.Request, cfg *config.Config) {
	if cfg == nil || r == nil || w == nil {
		return
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return
	}

	header := w.Header()

	if origin == "null" {
		if cfg.CORSAllowNullOrigin {
			setSimpleCORSHeaders(header, "*", cfg)
		}
		return
	}

	allowedOrigins := cfg.CORSOriginsList()
	for _, allowed := range allowedOrigins {
		if allowed == "*" {
			setSimpleCORSHeaders(header, "*", cfg)
			return
		}
	}
	for _, allowed := range allowedOrigins {
		if origin == allowed {
			setSimpleCORSHeaders(header, origin, cfg)
			appendVaryHeader(header, "Origin")
			return
		}
	}
}

// CORSMiddleware applies CORS headers to responses and answers preflight
// requests when both Origin and Access-Control-Request-Method are present.
func CORSMiddleware(cfg *config.Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodOptions &&
				r.Header.Get("Origin") != "" &&
				r.Header.Get("Access-Control-Request-Method") != "" {
				ApplyCORSHeaders(w, r, cfg)
				w.WriteHeader(http.StatusOK)
				return
			}
			ApplyCORSHeaders(w, r, cfg)
			next.ServeHTTP(w, r)
		})
	}
}
