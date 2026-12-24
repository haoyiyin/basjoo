package crawler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/models"
)

const (
	defaultBrowserTimeout   = 60 * time.Second
	browserHealthTimeout    = 5 * time.Second
	browserResponseMaxBytes = 20 * 1024 * 1024
)

// BrowserClient talks to an optional browser sidecar. It is wire-compatible
// with both the legacy scrapling-service endpoints (/fetch, /discover,
// /health) and the Go basjoo-browser sidecar.
type BrowserClient struct {
	BaseURL    string
	Timeout    time.Duration
	HTTPClient *http.Client
}

// NewBrowserClient creates a browser sidecar client. Optional arguments may
// be a time.Duration / int timeout (int seconds), or an *http.Client.
func NewBrowserClient(baseURL string, opts ...any) *BrowserClient {
	client := &BrowserClient{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Timeout: defaultBrowserTimeout,
	}
	for _, opt := range opts {
		switch value := opt.(type) {
		case time.Duration:
			if value > 0 {
				client.Timeout = value
			}
		case int:
			if value > 0 {
				client.Timeout = time.Duration(value) * time.Second
			}
		case *http.Client:
			if value != nil {
				client.HTTPClient = value
			}
		}
	}
	return client
}

// NewBrowserClientFromConfig builds a browser client from Config.
func NewBrowserClientFromConfig(cfg *config.Config) *BrowserClient {
	if cfg == nil {
		return NewBrowserClient("")
	}
	timeout := defaultBrowserTimeout
	if cfg.ScrapingTimeoutSeconds > 0 {
		timeout = time.Duration(cfg.ScrapingTimeoutSeconds) * time.Second
	}
	return NewBrowserClient(cfg.ScraplingServiceURL, timeout)
}

// Enabled reports whether a sidecar base URL is configured.
func (c *BrowserClient) Enabled() bool {
	return c != nil && strings.TrimSpace(c.BaseURL) != ""
}

func (c *BrowserClient) baseURL() string {
	if c == nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
}

func (c *BrowserClient) timeout() time.Duration {
	if c == nil || c.Timeout <= 0 {
		return defaultBrowserTimeout
	}
	return c.Timeout
}

func (c *BrowserClient) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{}
}

func (c *BrowserClient) postJSON(ctx context.Context, path string, payload any, timeout time.Duration) ([]byte, int, error) {
	base := c.baseURL()
	if base == "" {
		return nil, 0, fmt.Errorf("browser service URL is not configured")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, err
	}
	if timeout <= 0 {
		timeout = c.timeout()
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, browserResponseMaxBytes+1))
	if readErr != nil {
		return nil, resp.StatusCode, readErr
	}
	if len(data) > browserResponseMaxBytes {
		return nil, resp.StatusCode, fmt.Errorf("browser service response too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return data, resp.StatusCode, fmt.Errorf("browser service returned HTTP %d", resp.StatusCode)
	}
	return data, resp.StatusCode, nil
}

type browserFetchResponse struct {
	Success     bool           `json:"success"`
	URL         string         `json:"url"`
	FinalURL    string         `json:"final_url"`
	Title       string         `json:"title"`
	Content     string         `json:"content"`
	ContentHash string         `json:"content_hash"`
	Error       string         `json:"error"`
	Metadata    map[string]any `json:"metadata"`
}

func browserErrorResult(rawURL string, err error) FetchResult {
	message := err.Error()
	if errors.Is(err, context.DeadlineExceeded) {
		message = "Timeout fetching via browser service"
	}
	return FetchResult{
		Success:  false,
		URL:      rawURL,
		FinalURL: rawURL,
		Error:    message,
		Metadata: map[string]any{
			"url":     rawURL,
			"fetcher": "scrapling",
		},
	}
}

// Fetch asks the browser sidecar to render and extract one URL.
func (c *BrowserClient) Fetch(ctx context.Context, rawURL string) FetchResult {
	timeout := c.timeout()
	if !c.Enabled() {
		return FetchResult{
			Success:  false,
			URL:      rawURL,
			FinalURL: rawURL,
			Error:    "Browser service URL is not configured",
			Metadata: map[string]any{"url": rawURL, "fetcher": "scrapling"},
		}
	}
	timeoutSeconds := int(timeout / time.Second)
	if timeoutSeconds < 1 {
		timeoutSeconds = 1
	}
	data, _, err := c.postJSON(ctx, "/fetch", map[string]any{
		"url":     rawURL,
		"timeout": timeoutSeconds,
	}, timeout)
	if err != nil {
		return browserErrorResult(rawURL, err)
	}
	var decoded browserFetchResponse
	if err := json.Unmarshal(data, &decoded); err != nil {
		return browserErrorResult(rawURL, fmt.Errorf("invalid browser service response: %w", err))
	}
	metadata := decoded.Metadata
	if metadata == nil {
		metadata = make(map[string]any)
	}
	finalURL := decoded.FinalURL
	if finalURL == "" && metadata != nil {
		if value, ok := metadata["final_url"].(string); ok {
			finalURL = value
		}
	}
	if finalURL == "" {
		finalURL = decoded.URL
	}
	if finalURL == "" {
		finalURL = rawURL
	}
	requestURL := decoded.URL
	if requestURL == "" {
		if value, ok := metadata["url"].(string); ok && value != "" {
			requestURL = value
		}
	}
	if requestURL == "" {
		requestURL = rawURL
	}
	contentHash := decoded.ContentHash
	if decoded.Success && contentHash == "" && decoded.Content != "" {
		contentHash = models.ComputeContentHash(decoded.Content)
	}
	if decoded.Success {
		metadata["fetched_at"] = time.Now().UTC().Format(time.RFC3339Nano)
		metadata["fetcher"] = "scrapling"
		if _, ok := metadata["final_url"]; !ok {
			metadata["final_url"] = finalURL
		}
	}
	return FetchResult{
		Success:     decoded.Success,
		URL:         requestURL,
		FinalURL:    finalURL,
		Title:       decoded.Title,
		Content:     decoded.Content,
		ContentHash: contentHash,
		Error:       decoded.Error,
		Metadata:    metadata,
	}
}

// Discover asks the browser sidecar to run its browser-assisted BFS discovery.
func (c *BrowserClient) Discover(ctx context.Context, rawURL string, maxDepth, maxPages int) []DiscoveredURL {
	if !c.Enabled() {
		return nil
	}
	if maxDepth < 1 {
		maxDepth = 1
	}
	if maxPages < 1 {
		maxPages = 1
	}
	timeout := c.timeout()
	discoverTimeout := time.Duration(30+maxPages*30) * time.Second
	if timeout > discoverTimeout {
		discoverTimeout = timeout
	}
	data, _, err := c.postJSON(ctx, "/discover", map[string]any{
		"url":       rawURL,
		"max_depth": maxDepth,
		"max_pages": maxPages,
	}, discoverTimeout)
	if err != nil {
		return nil
	}
	// Accept both {"urls": [...]} (legacy sidecar) and a bare array.
	var wrapped struct {
		URLs []DiscoveredURL `json:"urls"`
	}
	if err := json.Unmarshal(data, &wrapped); err == nil && wrapped.URLs != nil {
		return wrapped.URLs
	}
	var bare []DiscoveredURL
	if err := json.Unmarshal(data, &bare); err == nil {
		return bare
	}
	// Some sidecars may return {"url": ..., "depth": ...} objects with an
	// alternate key layout; try a permissive decode.
	var permissive struct {
		URLs []struct {
			URL   string `json:"url"`
			Depth int    `json:"depth"`
		} `json:"urls"`
	}
	if err := json.Unmarshal(data, &permissive); err == nil {
		out := make([]DiscoveredURL, 0, len(permissive.URLs))
		for _, item := range permissive.URLs {
			out = append(out, DiscoveredURL{URL: item.URL, Depth: item.Depth})
		}
		return out
	}
	return nil
}

// DiscoverSubpages is an alias for Discover matching the Python client name.
func (c *BrowserClient) DiscoverSubpages(ctx context.Context, rawURL string, maxDepth, maxPages int) []DiscoveredURL {
	return c.Discover(ctx, rawURL, maxDepth, maxPages)
}

// Health checks GET /health on the sidecar.
func (c *BrowserClient) Health(ctx context.Context) bool {
	if !c.Enabled() {
		return false
	}
	timeout := browserHealthTimeout
	if c.timeout() < timeout {
		timeout = c.timeout()
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.baseURL()+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// HealthCheck is an alias for Health matching the Python client name.
func (c *BrowserClient) HealthCheck(ctx context.Context) bool {
	return c.Health(ctx)
}
