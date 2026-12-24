package web

import (
	"bufio"
	"compress/gzip"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const gzipThreshold = 256

var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

// GzipMiddleware compresses safe, compressible responses with gzip. It skips
// SSE, WebSocket upgrades, HEAD requests, already-encoded payloads and small
// responses below gzipThreshold bytes.
func GzipMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if shouldBypassGzip(r) {
				next.ServeHTTP(w, r)
				return
			}

			gw := &gzipResponseWriter{
				ResponseWriter: w,
			}
			next.ServeHTTP(gw, r)
			gw.finish()
		})
	}
}

func shouldBypassGzip(r *http.Request) bool {
	if r.Method == http.MethodHead {
		return true
	}
	if !acceptsGzip(strings.Join(r.Header.Values("Accept-Encoding"), ",")) {
		return true
	}
	if strings.TrimSpace(r.Header.Get("Upgrade")) != "" {
		return true
	}
	if r.URL != nil && r.URL.Path == "/api/v1/chat/stream" {
		return true
	}
	accept := strings.ToLower(strings.Join(r.Header.Values("Accept"), ","))
	if strings.Contains(accept, "text/event-stream") {
		return true
	}
	return false
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields := strings.Split(part, ";")
		token := strings.ToLower(strings.TrimSpace(fields[0]))
		if token != "gzip" && token != "x-gzip" {
			continue
		}
		rejected := false
		for _, param := range fields[1:] {
			param = strings.TrimSpace(param)
			key, value, found := strings.Cut(param, "=")
			if !found {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(key), "q") {
				if q, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && q <= 0 {
					rejected = true
				}
			}
		}
		if !rejected {
			return true
		}
	}
	return false
}

func isCompressibleContentType(contentType string) bool {
	if contentType == "" {
		return false
	}
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if mediaType == "" || mediaType == "text/event-stream" {
		return false
	}
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/javascript",
		"text/javascript",
		"application/json",
		"application/xml",
		"image/svg+xml",
		"font/woff",
		"font/woff2":
		return true
	}
	return false
}

type gzipResponseWriter struct {
	http.ResponseWriter
	buf       []byte
	status    int
	gotHeader bool
	decided   bool
	compress  bool
	committed bool
	gz        *gzip.Writer
}

func (w *gzipResponseWriter) Header() http.Header {
	return w.ResponseWriter.Header()
}

func (w *gzipResponseWriter) WriteHeader(statusCode int) {
	if w.gotHeader {
		return
	}
	w.gotHeader = true
	w.status = statusCode

	contentType := strings.ToLower(w.Header().Get("Content-Type"))
	if statusCode == http.StatusNoContent ||
		statusCode == http.StatusNotModified ||
		contentType == "text/event-stream" ||
		strings.Contains(contentType, "text/event-stream") ||
		w.Header().Get("Content-Encoding") != "" {
		_ = w.decide(true)
	}
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if !w.gotHeader {
		w.WriteHeader(http.StatusOK)
	}

	if w.decided {
		if w.compress && w.gz != nil {
			return w.gz.Write(p)
		}
		return w.ResponseWriter.Write(p)
	}

	w.buf = append(w.buf, p...)
	if len(w.buf) >= gzipThreshold {
		if err := w.decide(false); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// decide commits the response headers and flushes buffered bytes. forceRaw
// disables compression for this response (used for Flush and small bodies).
func (w *gzipResponseWriter) decide(forceRaw bool) error {
	if w.decided {
		return nil
	}
	if !w.gotHeader {
		w.gotHeader = true
		w.status = http.StatusOK
	}
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}

	header := w.Header()
	contentType := header.Get("Content-Type")
	if contentType == "" && len(w.buf) > 0 {
		contentType = http.DetectContentType(w.buf)
		header.Set("Content-Type", contentType)
	}

	compress := !forceRaw &&
		len(w.buf) >= gzipThreshold &&
		status != http.StatusNoContent &&
		status != http.StatusNotModified &&
		header.Get("Content-Encoding") == "" &&
		isCompressibleContentType(contentType)

	w.decided = true
	w.compress = compress

	// A response can be committed without a body (e.g. 204/304 or HEAD).
	if !w.committed {
		w.committed = true
		if compress {
			header.Set("Content-Encoding", "gzip")
			appendVaryHeader(header, "Accept-Encoding")
			header.Del("Content-Length")
		}
		w.ResponseWriter.WriteHeader(status)
	}

	if w.compress {
		gz := gzipWriterPool.Get().(*gzip.Writer)
		gz.Reset(w.ResponseWriter)
		w.gz = gz
		if len(w.buf) > 0 {
			if _, err := gz.Write(w.buf); err != nil {
				w.buf = nil
				return err
			}
			w.buf = nil
		}
		return nil
	}

	if len(w.buf) > 0 {
		if _, err := w.ResponseWriter.Write(w.buf); err != nil {
			w.buf = nil
			return err
		}
		w.buf = nil
	}
	return nil
}

func (w *gzipResponseWriter) Flush() {
	if !w.decided {
		// Flushing before the threshold means the handler is streaming;
		// pass bytes through uncompressed and immediately.
		_ = w.decide(true)
	} else if w.compress && w.gz != nil {
		_ = w.gz.Flush()
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *gzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("web: underlying ResponseWriter does not implement http.Hijacker")
	}
	return hijacker.Hijack()
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *gzipResponseWriter) finish() {
	if w.gz != nil {
		_ = w.gz.Close()
		w.gz.Reset(io.Discard)
		gzipWriterPool.Put(w.gz)
		w.gz = nil
	}
	if !w.decided && (w.gotHeader || len(w.buf) > 0) {
		_ = w.decide(true)
	}
}
