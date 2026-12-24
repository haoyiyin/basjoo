package crawler

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	pathpkg "path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"codeberg.org/readeck/go-readability/v2"
	"github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	xhtml "golang.org/x/net/html"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/models"
)

const (
	// MaxRedirects is the maximum number of redirect hops followed for one
	// fetch. Every hop is re-validated with ValidateURLSafe.
	MaxRedirects = 10
	// MaxResponseBodyBytes bounds the bytes read from any remote response.
	MaxResponseBodyBytes = 10 * 1024 * 1024

	nativeReadabilityMinChars   = 80
	autoBrowserMinChars         = 200
	sitemapTimeout              = 5 * time.Second
	defaultScrapingTimeout      = 60 * time.Second
	defaultAgentConcurrency     = 2
	defaultWorkspaceConcurrency = 6

	browserUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
)

// FetchResult is the outcome of fetching and extracting one page.
type FetchResult struct {
	Success     bool           `json:"success"`
	URL         string         `json:"url"`
	FinalURL    string         `json:"final_url"`
	Title       string         `json:"title"`
	Content     string         `json:"content"`
	ContentHash string         `json:"content_hash"`
	Error       string         `json:"error,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// DiscoveredURL is one page URL discovered during BFS / sitemap discovery.
type DiscoveredURL struct {
	URL   string `json:"url"`
	Depth int    `json:"depth"`
}

// CrawlPageResult is the outcome of crawling one page of a site.
type CrawlPageResult struct {
	URL         string         `json:"url"`
	Title       string         `json:"title"`
	Content     string         `json:"content"`
	ContentHash string         `json:"content_hash"`
	Depth       int            `json:"depth"`
	Success     bool           `json:"success"`
	Error       string         `json:"error,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`
}

// CrawlerOption configures a Crawler at construction time.
type CrawlerOption func(*Crawler)

// WithHTTPClient injects a custom HTTP client (for tests / custom transports).
func WithHTTPClient(client *http.Client) CrawlerOption {
	return func(c *Crawler) {
		if client != nil {
			c.HTTPClient = client
		}
	}
}

// WithBrowserClient injects a browser fallback client.
func WithBrowserClient(client *BrowserClient) CrawlerOption {
	return func(c *Crawler) {
		if client != nil {
			c.BrowserClient = client
		}
	}
}

// Crawler implements the native Go HTTP + Readability crawler with optional
// browser sidecar fallback and cloud scraping provider.
type Crawler struct {
	Config        *config.Config
	HTTPClient    *http.Client
	Client        *http.Client // optional alias for HTTPClient
	BrowserClient *BrowserClient

	semMu         sync.Mutex
	agentSems     map[string]chan struct{}
	workspaceSems map[int64]chan struct{}
}

// NewCrawler builds a Crawler from Config. Optional arguments may be
// CrawlerOption values, an *http.Client and/or a *BrowserClient.
func NewCrawler(cfg *config.Config, opts ...any) *Crawler {
	c := &Crawler{
		Config:        cfg,
		agentSems:     make(map[string]chan struct{}),
		workspaceSems: make(map[int64]chan struct{}),
	}
	for _, opt := range opts {
		switch value := opt.(type) {
		case CrawlerOption:
			if value != nil {
				value(c)
			}
		case func(*Crawler):
			if value != nil {
				value(c)
			}
		case *http.Client:
			if value != nil {
				c.HTTPClient = value
			}
		case *BrowserClient:
			if value != nil {
				c.BrowserClient = value
			}
		}
	}
	return c
}

func (c *Crawler) mode() string {
	if c != nil && c.Config != nil {
		if value := strings.ToLower(strings.TrimSpace(c.Config.CrawlerMode)); value != "" {
			return value
		}
	}
	return "auto"
}

func (c *Crawler) ssrfEnabled() bool {
	return c != nil && c.Config != nil && c.Config.SSRFProtectionEnabled
}

func (c *Crawler) timeout() time.Duration {
	if c != nil && c.Config != nil && c.Config.ScrapingTimeoutSeconds > 0 {
		return time.Duration(c.Config.ScrapingTimeoutSeconds) * time.Second
	}
	return defaultScrapingTimeout
}

func (c *Crawler) agentConcurrency() int {
	if c != nil && c.Config != nil && c.Config.ScrapingAgentConcurrency > 0 {
		return c.Config.ScrapingAgentConcurrency
	}
	return defaultAgentConcurrency
}

func (c *Crawler) workspaceConcurrency() int {
	if c != nil && c.Config != nil && c.Config.ScrapingWorkspaceConcurrency > 0 {
		return c.Config.ScrapingWorkspaceConcurrency
	}
	return defaultWorkspaceConcurrency
}

func (c *Crawler) provider() string {
	if c != nil && c.Config != nil {
		if value := strings.TrimSpace(c.Config.ScrapingProvider); value != "" {
			return value
		}
	}
	return "local_scrapling"
}

func (c *Crawler) agentSemaphore(agentID string) chan struct{} {
	c.semMu.Lock()
	defer c.semMu.Unlock()
	if c.agentSems == nil {
		c.agentSems = make(map[string]chan struct{})
	}
	sem := c.agentSems[agentID]
	if sem == nil {
		sem = make(chan struct{}, c.agentConcurrency())
		c.agentSems[agentID] = sem
	}
	return sem
}

func (c *Crawler) workspaceSemaphore(workspaceID int64) chan struct{} {
	c.semMu.Lock()
	defer c.semMu.Unlock()
	if c.workspaceSems == nil {
		c.workspaceSems = make(map[int64]chan struct{})
	}
	sem := c.workspaceSems[workspaceID]
	if sem == nil {
		sem = make(chan struct{}, c.workspaceConcurrency())
		c.workspaceSems[workspaceID] = sem
	}
	return sem
}

func acquireSemaphore(ctx context.Context, sem chan struct{}) error {
	select {
	case sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func releaseSemaphore(sem chan struct{}) {
	<-sem
}

func (c *Crawler) browser() *BrowserClient {
	if c == nil {
		return nil
	}
	if c.BrowserClient != nil && c.BrowserClient.Enabled() {
		return c.BrowserClient
	}
	if c.Config != nil && strings.TrimSpace(c.Config.ScraplingServiceURL) != "" {
		timeout := c.timeout()
		return NewBrowserClient(c.Config.ScraplingServiceURL, timeout)
	}
	if c.BrowserClient != nil {
		return c.BrowserClient
	}
	return nil
}

// effectiveHTTPClient returns a copy of the injected/default client whose
// redirect policy re-validates every redirect target.
func (c *Crawler) effectiveHTTPClient() *http.Client {
	var base *http.Client
	if c != nil {
		if c.HTTPClient != nil {
			base = c.HTTPClient
		} else if c.Client != nil {
			base = c.Client
		}
	}
	if base == nil {
		transport := &http.Transport{
			DialContext:           SafeDialContext(c.ssrfEnabled()),
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          20,
			IdleConnTimeout:       30 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
		base = &http.Client{Timeout: c.timeout(), Transport: transport}
	}
	effective := *base
	originalCheck := base.CheckRedirect
	ssrfEnabled := c.ssrfEnabled()
	effective.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > MaxRedirects {
			return fmt.Errorf("stopped after %d redirects", MaxRedirects)
		}
		safe, reason := ValidateURLSafe(req.URL.String(), ssrfEnabled)
		if !safe {
			return fmt.Errorf("unsafe redirect target: %s", reason)
		}
		if originalCheck != nil {
			return originalCheck(req, via)
		}
		return nil
	}
	return &effective
}

// Fetch fetches and extracts one URL using the configured crawler mode and
// scraping provider, guarded by workspace and agent concurrency limits.
func (c *Crawler) Fetch(ctx context.Context, rawURL, agentID string, workspaceID int64) FetchResult {
	if ctx == nil {
		ctx = context.Background()
	}
	safe, reason := ValidateURLSafe(rawURL, c.ssrfEnabled())
	if !safe {
		return FetchResult{
			Success:  false,
			URL:      rawURL,
			FinalURL: rawURL,
			Error:    "Unsafe URL: " + reason,
			Metadata: map[string]any{"url": rawURL},
		}
	}
	if err := ctx.Err(); err != nil {
		return FetchResult{Success: false, URL: rawURL, FinalURL: rawURL, Error: err.Error()}
	}

	workspaceSem := c.workspaceSemaphore(workspaceID)
	if err := acquireSemaphore(ctx, workspaceSem); err != nil {
		return FetchResult{Success: false, URL: rawURL, FinalURL: rawURL, Error: err.Error()}
	}
	defer releaseSemaphore(workspaceSem)

	agentSem := c.agentSemaphore(agentID)
	if err := acquireSemaphore(ctx, agentSem); err != nil {
		return FetchResult{Success: false, URL: rawURL, FinalURL: rawURL, Error: err.Error()}
	}
	defer releaseSemaphore(agentSem)

	result := c.fetchWithProvider(ctx, rawURL)
	if result.URL == "" {
		result.URL = rawURL
	}
	if result.FinalURL == "" {
		result.FinalURL = result.URL
	}
	return result
}

func (c *Crawler) fetchWithProvider(ctx context.Context, rawURL string) FetchResult {
	if c.provider() == "cloud_api" {
		return c.cloudFetch(ctx, rawURL)
	}
	result := c.fetchByMode(ctx, rawURL)
	if !result.Success && c != nil && c.Config != nil &&
		c.Config.ScrapingFallbackToCloud && strings.TrimSpace(c.Config.CloudScrapingAPIURL) != "" {
		cloudResult := c.cloudFetch(ctx, rawURL)
		if cloudResult.Success {
			return cloudResult
		}
	}
	return result
}

func (c *Crawler) fetchByMode(ctx context.Context, rawURL string) FetchResult {
	switch c.mode() {
	case "native":
		return c.fetchNative(ctx, rawURL)
	case "browser":
		browser := c.browser()
		if browser == nil || !browser.Enabled() {
			return FetchResult{
				Success:  false,
				URL:      rawURL,
				FinalURL: rawURL,
				Error:    "Browser service URL is not configured",
				Metadata: map[string]any{"url": rawURL},
			}
		}
		return normalizeFetchResult(browser.Fetch(ctx, rawURL), rawURL)
	default: // "auto" (and any unrecognised value behaves as auto)
		native := normalizeFetchResult(c.fetchNative(ctx, rawURL), rawURL)
		nativeText := strings.TrimSpace(native.Content)
		nativeRich := native.Success && utf8.RuneCountInString(nativeText) >= autoBrowserMinChars
		browser := c.browser()
		browserAvailable := browser != nil && browser.Enabled()

		if nativeRich || !browserAvailable {
			return native
		}

		browserResult := normalizeFetchResult(browser.Fetch(ctx, rawURL), rawURL)
		if !native.Success {
			if browserResult.Success {
				return browserResult
			}
			if native.Error != "" {
				return native
			}
			return browserResult
		}
		if browserResult.Success &&
			utf8.RuneCountInString(strings.TrimSpace(browserResult.Content)) >
				utf8.RuneCountInString(nativeText) {
			return browserResult
		}
		return native
	}
}

func normalizeFetchResult(result FetchResult, rawURL string) FetchResult {
	if result.URL == "" {
		result.URL = rawURL
	}
	if result.FinalURL == "" {
		result.FinalURL = result.URL
	}
	return result
}

type rawHTTPResponse struct {
	body        []byte
	statusCode  int
	finalURL    string
	contentType string
}

func (c *Crawler) doGet(ctx context.Context, rawURL string, timeout time.Duration) (*rawHTTPResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	safe, reason := ValidateURLSafe(rawURL, c.ssrfEnabled())
	if !safe {
		return nil, fmt.Errorf("Unsafe URL: %s", reason)
	}
	if timeout <= 0 {
		timeout = c.timeout()
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", browserUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")

	resp, err := c.effectiveHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	limited := io.LimitReader(resp.Body, int64(MaxResponseBodyBytes)+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if len(body) > MaxResponseBodyBytes {
		return nil, fmt.Errorf("response body exceeds %d bytes", MaxResponseBodyBytes)
	}
	finalURL := rawURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	return &rawHTTPResponse{
		body:        body,
		statusCode:  resp.StatusCode,
		finalURL:    finalURL,
		contentType: resp.Header.Get("Content-Type"),
	}, nil
}

func mediaTypeOf(contentType string, body []byte) string {
	raw := strings.TrimSpace(contentType)
	if raw != "" {
		if parsed, _, err := mime.ParseMediaType(raw); err == nil {
			return strings.ToLower(parsed)
		}
		parts := strings.SplitN(raw, ";", 2)
		return strings.ToLower(strings.TrimSpace(parts[0]))
	}
	if len(body) > 0 {
		detected := http.DetectContentType(body)
		if parsed, _, err := mime.ParseMediaType(detected); err == nil {
			return strings.ToLower(parsed)
		}
	}
	return ""
}

func isHTMLMediaType(mediaType string) bool {
	return mediaType == "text/html" || mediaType == "application/xhtml+xml"
}

func isTextMediaType(mediaType string) bool {
	return mediaType == "text/plain" || mediaType == "text/markdown" || mediaType == "text/x-markdown"
}

func (c *Crawler) fetchNative(ctx context.Context, rawURL string) FetchResult {
	raw, err := c.doGet(ctx, rawURL, c.timeout())
	if err != nil {
		return FetchResult{
			Success:  false,
			URL:      rawURL,
			FinalURL: rawURL,
			Error:    err.Error(),
			Metadata: map[string]any{"url": rawURL, "fetcher": "native_go"},
		}
	}

	baseMeta := map[string]any{
		"url":         rawURL,
		"final_url":   raw.finalURL,
		"status_code": raw.statusCode,
		"fetcher":     "native_go",
	}
	if raw.statusCode >= 400 {
		return FetchResult{
			Success:  false,
			URL:      rawURL,
			FinalURL: raw.finalURL,
			Error:    fmt.Sprintf("HTTP %d", raw.statusCode),
			Metadata: baseMeta,
		}
	}

	mediaType := mediaTypeOf(raw.contentType, raw.body)
	parsedURL, _ := url.Parse(raw.finalURL)
	if parsedURL == nil {
		parsedURL, _ = url.Parse(rawURL)
	}

	var title, content string
	switch {
	case isHTMLMediaType(mediaType):
		title, content = extractHTMLContent(raw.body, parsedURL)
	case isTextMediaType(mediaType):
		content = string(raw.body)
		if strings.TrimSpace(content) == "" {
			baseMeta["content_type"] = raw.contentType
			return FetchResult{
				Success:  false,
				URL:      rawURL,
				FinalURL: raw.finalURL,
				Error:    "Extracted content is too short or empty",
				Metadata: baseMeta,
			}
		}
		title = resolveTitle("", content, parsedURL)
	default:
		baseMeta["content_type"] = raw.contentType
		shown := raw.contentType
		if strings.TrimSpace(shown) == "" {
			shown = mediaType
		}
		return FetchResult{
			Success:  false,
			URL:      rawURL,
			FinalURL: raw.finalURL,
			Error:    "Unsupported content type: " + shown,
			Metadata: baseMeta,
		}
	}

	if strings.TrimSpace(content) == "" {
		baseMeta["content_type"] = raw.contentType
		return FetchResult{
			Success:  false,
			URL:      rawURL,
			FinalURL: raw.finalURL,
			Error:    "Extracted content is too short or empty",
			Metadata: baseMeta,
		}
	}

	metadata := map[string]any{
		"url":            rawURL,
		"final_url":      raw.finalURL,
		"status_code":    raw.statusCode,
		"content_type":   raw.contentType,
		"content_length": len(raw.body),
		"fetched_at":     time.Now().UTC().Format(time.RFC3339Nano),
		"fetcher":        "native_go",
	}
	return FetchResult{
		Success:     true,
		URL:         rawURL,
		FinalURL:    raw.finalURL,
		Title:       title,
		Content:     content,
		ContentHash: models.ComputeContentHash(content),
		Metadata:    metadata,
	}
}

func extractHTMLContent(body []byte, pageURL *url.URL) (string, string) {
	title, content := extractWithReadability(body, pageURL)
	trimmed := strings.TrimSpace(content)
	needFallback := trimmed == "" ||
		utf8.RuneCountInString(trimmed) < nativeReadabilityMinChars ||
		strings.TrimSpace(title) == "" ||
		strings.TrimSpace(title) == "[no-title]"
	if needFallback {
		fallbackTitle, fallbackContent := extractWithFallback(body, pageURL)
		if strings.TrimSpace(title) == "" || strings.TrimSpace(title) == "[no-title]" {
			title = fallbackTitle
		}
		if utf8.RuneCountInString(trimmed) < nativeReadabilityMinChars &&
			strings.TrimSpace(fallbackContent) != "" {
			content = fallbackContent
		}
	}
	title = resolveTitle(title, content, pageURL)
	return title, strings.TrimSpace(content)
}

func extractWithReadability(body []byte, pageURL *url.URL) (title, content string) {
	defer func() {
		if recover() != nil {
			title, content = "", ""
		}
	}()
	article, err := readability.FromReader(bytes.NewReader(body), pageURL)
	if err != nil || article.Node == nil {
		return "", ""
	}
	title = strings.TrimSpace(article.Title())
	var htmlBuf bytes.Buffer
	if err := article.RenderHTML(&htmlBuf); err != nil {
		return title, ""
	}
	options := []converter.ConvertOptionFunc{}
	if pageURL != nil && pageURL.Scheme != "" && pageURL.Host != "" {
		options = append(options, converter.WithDomain(pageURL.Scheme+"://"+pageURL.Host))
	}
	markdown, err := htmltomarkdown.ConvertString(htmlBuf.String(), options...)
	if err != nil {
		return title, ""
	}
	return title, strings.TrimSpace(markdown)
}

var stripTagNames = map[string]bool{
	"script":   true,
	"style":    true,
	"nav":      true,
	"footer":   true,
	"header":   true,
	"noscript": true,
}

func extractWithFallback(body []byte, pageURL *url.URL) (title, content string) {
	doc, err := xhtml.Parse(bytes.NewReader(body))
	if err != nil {
		return "", ""
	}
	title = firstElementText(doc, "title")
	h1 := firstElementText(doc, "h1")
	if title == "" {
		title = h1
	}
	pruneElements(doc, stripTagNames)
	node := findFirstElement(doc, "body")
	if node == nil {
		node = doc
	}
	options := []converter.ConvertOptionFunc{}
	if pageURL != nil && pageURL.Scheme != "" && pageURL.Host != "" {
		options = append(options, converter.WithDomain(pageURL.Scheme+"://"+pageURL.Host))
	}
	markdown, err := htmltomarkdown.ConvertNode(node, options...)
	if err == nil {
		content = strings.TrimSpace(string(markdown))
	}
	if content == "" {
		content = strings.TrimSpace(extractNodeText(node))
	}
	return title, content
}

func pruneElements(node *xhtml.Node, names map[string]bool) {
	for child := node.FirstChild; child != nil; {
		next := child.NextSibling
		if child.Type == xhtml.ElementNode && names[strings.ToLower(child.Data)] {
			node.RemoveChild(child)
		} else {
			pruneElements(child, names)
		}
		child = next
	}
}

func findFirstElement(node *xhtml.Node, name string) *xhtml.Node {
	if node == nil {
		return nil
	}
	if node.Type == xhtml.ElementNode && strings.EqualFold(node.Data, name) {
		return node
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if found := findFirstElement(child, name); found != nil {
			return found
		}
	}
	return nil
}

func nodeText(node *xhtml.Node) string {
	if node == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.TextNode {
			b.WriteString(n.Data)
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return b.String()
}

func firstElementText(doc *xhtml.Node, name string) string {
	node := findFirstElement(doc, name)
	if node == nil {
		return ""
	}
	return strings.Join(strings.Fields(nodeText(node)), " ")
}

var blockTextTags = map[string]bool{
	"p": true, "div": true, "br": true, "li": true, "ul": true, "ol": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"tr": true, "td": true, "th": true, "table": true, "article": true,
	"section": true, "main": true, "blockquote": true, "pre": true,
}

func extractNodeText(node *xhtml.Node) string {
	if node == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		switch n.Type {
		case xhtml.TextNode:
			b.WriteString(n.Data)
		case xhtml.ElementNode:
			if blockTextTags[strings.ToLower(n.Data)] {
				b.WriteByte('\n')
			}
			for child := n.FirstChild; child != nil; child = child.NextSibling {
				walk(child)
			}
			if blockTextTags[strings.ToLower(n.Data)] {
				b.WriteByte('\n')
			}
			return
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	text := b.String()
	lines := strings.Split(text, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.Join(strings.Fields(line), " ")
		if line != "" {
			cleaned = append(cleaned, line)
		}
	}
	return strings.Join(cleaned, "\n")
}

func resolveTitle(title, content string, pageURL *url.URL) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(title)), " ")
	if clean != "" && clean != "[no-title]" {
		return clean
	}
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			if heading := strings.TrimSpace(strings.TrimPrefix(trimmed, "# ")); heading != "" {
				return heading
			}
		}
	}
	if pageURL != nil {
		path := strings.Trim(pageURL.Path, "/")
		if path != "" {
			parts := strings.Split(path, "/")
			if len(parts) > 0 && parts[len(parts)-1] != "" {
				return parts[len(parts)-1]
			}
		}
	}
	return ""
}

func (c *Crawler) cloudFetch(ctx context.Context, rawURL string) FetchResult {
	cloudURL := ""
	apiKey := ""
	if c != nil && c.Config != nil {
		cloudURL = strings.TrimSpace(c.Config.CloudScrapingAPIURL)
		apiKey = strings.TrimSpace(c.Config.CloudScrapingAPIKey)
	}
	if cloudURL == "" {
		return FetchResult{
			Success:  false,
			URL:      rawURL,
			FinalURL: rawURL,
			Error:    "Cloud scraping API URL is not configured",
			Metadata: map[string]any{"url": rawURL, "fetcher": "cloud_api"},
		}
	}
	timeout := c.timeout()
	timeoutSeconds := int(timeout / time.Second)
	if timeoutSeconds < 1 {
		timeoutSeconds = 1
	}
	payload, err := json.Marshal(map[string]any{
		"url":     rawURL,
		"timeout": timeoutSeconds,
	})
	if err != nil {
		return FetchResult{Success: false, URL: rawURL, FinalURL: rawURL, Error: err.Error()}
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, cloudURL, bytes.NewReader(payload))
	if err != nil {
		return FetchResult{Success: false, URL: rawURL, FinalURL: rawURL, Error: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := c.effectiveHTTPClient().Do(req)
	if err != nil {
		return FetchResult{
			Success:  false,
			URL:      rawURL,
			FinalURL: rawURL,
			Error:    err.Error(),
			Metadata: map[string]any{"url": rawURL, "fetcher": "cloud_api"},
		}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, browserResponseMaxBytes+1))
	if err != nil {
		return FetchResult{Success: false, URL: rawURL, FinalURL: rawURL, Error: err.Error()}
	}
	if len(data) > browserResponseMaxBytes {
		return FetchResult{Success: false, URL: rawURL, FinalURL: rawURL, Error: "cloud scraping response too large"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return FetchResult{
			Success:  false,
			URL:      rawURL,
			FinalURL: rawURL,
			Error:    fmt.Sprintf("HTTP %d", resp.StatusCode),
			Metadata: map[string]any{"url": rawURL, "fetcher": "cloud_api"},
		}
	}
	var decoded browserFetchResponse
	if err := json.Unmarshal(data, &decoded); err != nil {
		return FetchResult{Success: false, URL: rawURL, FinalURL: rawURL, Error: err.Error()}
	}
	metadata := decoded.Metadata
	if metadata == nil {
		metadata = make(map[string]any)
	}
	finalURL := decoded.FinalURL
	if finalURL == "" {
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
	contentHash := decoded.ContentHash
	if decoded.Success && contentHash == "" && decoded.Content != "" {
		contentHash = models.ComputeContentHash(decoded.Content)
	}
	if decoded.Success {
		metadata["fetched_at"] = time.Now().UTC().Format(time.RFC3339Nano)
		metadata["fetcher"] = "cloud_api"
		if _, ok := metadata["final_url"]; !ok {
			metadata["final_url"] = finalURL
		}
	}
	return FetchResult{
		Success:     decoded.Success,
		URL:         rawURL,
		FinalURL:    finalURL,
		Title:       decoded.Title,
		Content:     decoded.Content,
		ContentHash: contentHash,
		Error:       decoded.Error,
		Metadata:    metadata,
	}
}

type crawlCandidate struct {
	url   string
	depth int
}

func domainKey(host string) string {
	normalized := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	normalized = strings.TrimPrefix(normalized, "www.")
	return normalized
}

var staticAssetExtensions = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true,
	".ico": true, ".css": true, ".js": true, ".woff": true, ".woff2": true,
	".ttf": true, ".pdf": true, ".zip": true, ".mp4": true, ".mp3": true,
}

func cleanDiscoveredURL(baseURL *url.URL, rawHref string, baseDomain string) (string, bool) {
	href := strings.TrimSpace(rawHref)
	if href == "" || strings.HasPrefix(href, "#") {
		return "", false
	}
	lowerHref := strings.ToLower(href)
	for _, prefix := range []string{"mailto:", "tel:", "javascript:", "data:", "blob:", "about:"} {
		if strings.HasPrefix(lowerHref, prefix) {
			return "", false
		}
	}
	ref, err := url.Parse(href)
	if err != nil {
		return "", false
	}
	if ref.Scheme != "" {
		scheme := strings.ToLower(ref.Scheme)
		if scheme != "http" && scheme != "https" {
			return "", false
		}
	}
	if baseURL == nil {
		return "", false
	}
	resolved := baseURL.ResolveReference(ref)
	resolved.Scheme = strings.ToLower(resolved.Scheme)
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return "", false
	}
	if resolved.User != nil {
		return "", false
	}
	host := resolved.Hostname()
	if host == "" || domainKey(host) != baseDomain {
		return "", false
	}
	resolved.Fragment = ""
	resolved.RawFragment = ""
	if ext := strings.ToLower(pathpkg.Ext(resolved.Path)); ext != "" && staticAssetExtensions[ext] {
		return "", false
	}
	if resolved.Path == "" {
		resolved.Path = "/"
	} else if resolved.Path != "/" && strings.HasSuffix(resolved.Path, "/") {
		resolved.Path = strings.TrimRight(resolved.Path, "/")
	}
	return resolved.String(), true
}

func extractLinks(body []byte, baseURL *url.URL, baseDomain string) []string {
	doc, err := xhtml.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	links := make([]string, 0)
	var walk func(*xhtml.Node)
	walk = func(node *xhtml.Node) {
		if node.Type == xhtml.ElementNode && strings.EqualFold(node.Data, "a") {
			for _, attr := range node.Attr {
				if strings.EqualFold(attr.Key, "href") {
					if cleaned, ok := cleanDiscoveredURL(baseURL, attr.Val, baseDomain); ok {
						links = append(links, cleaned)
					}
					break
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(doc)
	return links
}

type sitemapRoot struct {
	XMLName  xml.Name
	URLs     []sitemapLoc `xml:"url"`
	Sitemaps []sitemapLoc `xml:"sitemap"`
}

type sitemapLoc struct {
	Loc string `xml:"loc"`
}

func parseSitemap(data []byte) (kind string, locations []string) {
	var root sitemapRoot
	if err := xml.Unmarshal(data, &root); err != nil {
		return "", nil
	}
	switch strings.ToLower(root.XMLName.Local) {
	case "urlset":
		for _, item := range root.URLs {
			if loc := strings.TrimSpace(item.Loc); loc != "" {
				locations = append(locations, loc)
			}
		}
		return "urlset", locations
	case "sitemapindex":
		for _, item := range root.Sitemaps {
			if loc := strings.TrimSpace(item.Loc); loc != "" {
				locations = append(locations, loc)
			}
		}
		return "sitemapindex", locations
	default:
		return "", nil
	}
}

func (c *Crawler) fetchSitemapURLs(ctx context.Context, seed *url.URL, limit int) []string {
	if seed == nil || limit <= 0 {
		return nil
	}
	sitemapURL := &url.URL{Scheme: seed.Scheme, Host: seed.Host, Path: "/sitemap.xml"}
	timeout := c.timeout()
	if timeout > sitemapTimeout {
		timeout = sitemapTimeout
	}
	seedDomain := domainKey(seed.Hostname())

	collect := func(kind string, rawLocs []string, base *url.URL, allowIndex bool) []string {
		var out []string
		if kind == "urlset" {
			for _, loc := range rawLocs {
				if ctx.Err() != nil {
					break
				}
				cleaned, ok := cleanDiscoveredURL(base, loc, seedDomain)
				if !ok || strings.EqualFold(cleaned, sitemapURL.String()) {
					continue
				}
				out = append(out, cleaned)
				if len(out) >= limit {
					break
				}
			}
		} else if kind == "sitemapindex" && allowIndex {
			for _, child := range rawLocs {
				if ctx.Err() != nil || len(out) >= limit {
					break
				}
				childURL, ok := cleanDiscoveredURL(base, child, seedDomain)
				if !ok {
					continue
				}
				childParsed, err := url.Parse(childURL)
				if err != nil {
					continue
				}
				raw, err := c.doGet(ctx, childURL, timeout)
				if err != nil || raw.statusCode >= 400 {
					continue
				}
				childKind, childLocs := parseSitemap(raw.body)
				if childKind != "urlset" {
					continue
				}
				childBase := childParsed
				if parsedFinal, err := url.Parse(raw.finalURL); err == nil {
					childBase = parsedFinal
				}
				for _, loc := range childLocs {
					cleaned, ok := cleanDiscoveredURL(childBase, loc, seedDomain)
					if !ok || strings.EqualFold(cleaned, sitemapURL.String()) {
						continue
					}
					out = append(out, cleaned)
					if len(out) >= limit {
						break
					}
				}
			}
		}
		return out
	}

	raw, err := c.doGet(ctx, sitemapURL.String(), timeout)
	if err != nil || raw.statusCode >= 400 {
		return nil
	}
	kind, locs := parseSitemap(raw.body)
	if kind == "" {
		return nil
	}
	base := sitemapURL
	if parsedFinal, err := url.Parse(raw.finalURL); err == nil {
		base = parsedFinal
	}
	return collect(kind, locs, base, true)
}

// DiscoverSubpages discovers same-domain pages from startURL using native
// link BFS and (best effort) /sitemap.xml, capped by maxDepth and maxPages.
func (c *Crawler) DiscoverSubpages(ctx context.Context, startURL string, maxDepth, maxPages int, agentID string, workspaceID int64) ([]DiscoveredURL, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	safe, reason := ValidateURLSafe(startURL, c.ssrfEnabled())
	if !safe {
		return nil, fmt.Errorf("Unsafe URL: %s", reason)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxPages <= 0 {
		return []DiscoveredURL{}, nil
	}
	if maxDepth < 0 {
		maxDepth = 0
	}

	workspaceSem := c.workspaceSemaphore(workspaceID)
	if err := acquireSemaphore(ctx, workspaceSem); err != nil {
		return nil, err
	}
	defer releaseSemaphore(workspaceSem)
	agentSem := c.agentSemaphore(agentID)
	if err := acquireSemaphore(ctx, agentSem); err != nil {
		return nil, err
	}
	defer releaseSemaphore(agentSem)

	if c.mode() == "browser" {
		if browser := c.browser(); browser != nil && browser.Enabled() {
			discovered := browser.Discover(ctx, startURL, maxDepth, maxPages)
			if len(discovered) > 0 {
				if ctx.Err() != nil {
					return discovered, ctx.Err()
				}
				return discovered, nil
			}
		}
	}

	seedURL, err := url.Parse(startURL)
	if err != nil {
		return nil, fmt.Errorf("Invalid URL: %w", err)
	}
	seedURL.Fragment = ""
	seedURL.RawFragment = ""
	seedString := seedURL.String()
	seedDomain := domainKey(seedURL.Hostname())

	seen := map[string]bool{models.NormalizeURL(seedString): true}
	results := []DiscoveredURL{{URL: seedString, Depth: 0}}
	if maxPages == 1 || maxDepth == 0 {
		return results, nil
	}

	queue := []crawlCandidate{{url: seedString, depth: 0}}

	if sitemapLinks := c.fetchSitemapURLs(ctx, seedURL, maxPages-len(results)); len(sitemapLinks) > 0 {
		for _, link := range sitemapLinks {
			if ctx.Err() != nil {
				return results, ctx.Err()
			}
			key := models.NormalizeURL(link)
			if seen[key] {
				continue
			}
			seen[key] = true
			results = append(results, DiscoveredURL{URL: link, Depth: 1})
			if maxDepth > 1 {
				queue = append(queue, crawlCandidate{url: link, depth: 1})
			}
			if len(results) >= maxPages {
				return results, nil
			}
		}
	}

	for len(queue) > 0 && len(results) < maxPages {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		current := queue[0]
		queue = queue[1:]
		if current.depth >= maxDepth {
			continue
		}
		raw, err := c.doGet(ctx, current.url, c.timeout())
		if err != nil {
			if ctx.Err() != nil {
				return results, ctx.Err()
			}
			continue
		}
		if raw.statusCode >= 400 {
			continue
		}
		mediaType := mediaTypeOf(raw.contentType, raw.body)
		if !isHTMLMediaType(mediaType) {
			continue
		}
		baseURL, err := url.Parse(raw.finalURL)
		if err != nil || baseURL == nil {
			baseURL = seedURL
		}
		links := extractLinks(raw.body, baseURL, seedDomain)
		for _, link := range links {
			if err := ctx.Err(); err != nil {
				return results, err
			}
			key := models.NormalizeURL(link)
			if seen[key] {
				continue
			}
			seen[key] = true
			nextDepth := current.depth + 1
			results = append(results, DiscoveredURL{URL: link, Depth: nextDepth})
			if nextDepth < maxDepth && len(results) < maxPages {
				queue = append(queue, crawlCandidate{url: link, depth: nextDepth})
			}
			if len(results) >= maxPages {
				break
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return results, err
	}
	return results, nil
}

// CrawlSite crawls startURL and discovered same-domain pages, returning up to
// maxPages page results. shouldCancel is polled before each page.
func (c *Crawler) CrawlSite(ctx context.Context, startURL string, maxDepth, maxPages int, agentID string, workspaceID int64, shouldCancel func() bool) []CrawlPageResult {
	if ctx == nil {
		ctx = context.Background()
	}
	cancelled := func() bool {
		if ctx.Err() != nil {
			return true
		}
		return shouldCancel != nil && shouldCancel()
	}
	if cancelled() || maxPages <= 0 {
		return []CrawlPageResult{}
	}

	candidates := []crawlCandidate{{url: startURL, depth: 0}}
	if maxDepth > 0 && maxPages > 1 && !cancelled() {
		discovered, _ := c.DiscoverSubpages(ctx, startURL, maxDepth, maxPages, agentID, workspaceID)
		existing := map[string]bool{models.NormalizeURL(startURL): true}
		for _, item := range discovered {
			if cancelled() {
				break
			}
			if strings.TrimSpace(item.URL) == "" {
				continue
			}
			key := models.NormalizeURL(item.URL)
			if existing[key] {
				continue
			}
			existing[key] = true
			candidates = append(candidates, crawlCandidate{url: item.URL, depth: item.Depth})
			if len(candidates) >= maxPages {
				break
			}
		}
	}
	if len(candidates) > maxPages {
		candidates = candidates[:maxPages]
	}

	results := make([]CrawlPageResult, 0, len(candidates))
	for _, candidate := range candidates {
		if cancelled() {
			break
		}
		fetched := c.Fetch(ctx, candidate.url, agentID, workspaceID)
		metadata := make(map[string]any, len(fetched.Metadata)+1)
		for key, value := range fetched.Metadata {
			metadata[key] = value
		}
		metadata["depth"] = candidate.depth
		finalURL := fetched.FinalURL
		if finalURL == "" {
			if value, ok := metadata["final_url"].(string); ok && value != "" {
				finalURL = value
			}
		}
		if finalURL == "" {
			finalURL = candidate.url
		}
		results = append(results, CrawlPageResult{
			URL:         finalURL,
			Title:       fetched.Title,
			Content:     fetched.Content,
			ContentHash: fetched.ContentHash,
			Depth:       candidate.depth,
			Success:     fetched.Success,
			Error:       fetched.Error,
			Metadata:    metadata,
		})
	}
	return results
}
