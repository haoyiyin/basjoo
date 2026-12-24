package middleware

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/models"
)

func bodyLimitForPath(path string) int64 {
	if strings.HasPrefix(path, "/api/v1/files:upload") || strings.HasSuffix(path, "/files:upload") {
		return int64(models.FileUploadBodyLimit)
	}
	return int64(models.DefaultBodySizeLimit)
}

func declaredContentLength(r *http.Request) int64 {
	length := r.ContentLength
	if raw := strings.TrimSpace(r.Header.Get("Content-Length")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > length {
			length = parsed
		}
	}
	return length
}

// BodyLimitMiddleware rejects oversized requests up front and bounds the body
// stream with http.MaxBytesReader for chunked or missing-length requests.
func BodyLimitMiddleware(cfg *config.Config, trusted []*net.IPNet) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			maxSize := bodyLimitForPath(r.URL.Path)
			if declaredContentLength(r) > maxSize {
				clientIP := ClientIP(r, trusted)
				log.Printf("Request too large: %d bytes from %s", declaredContentLength(r), clientIP)
				ApplyCORSHeaders(w, r, cfg)
				writeJSONError(w, http.StatusRequestEntityTooLarge, struct {
					Detail string `json:"detail"`
				}{
					Detail: fmt.Sprintf("请求体过大，最大允许 %dMB", maxSize/(1024*1024)),
				})
				return
			}

			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, maxSize)
			}
			next.ServeHTTP(w, r)
		})
	}
}
