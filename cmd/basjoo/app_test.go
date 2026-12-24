package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/llm"
	"github.com/haoyiyin/basjoo/internal/web"
)

// ---------- deterministic LLM stub ----------

type appStubLLM struct {
	mu           sync.Mutex
	chatCalls    int
	streamCalls  int
	reply        string
	streamChunks []string
	usage        *llm.Usage
}

func (s *appStubLLM) setReply(reply string) {
	s.mu.Lock()
	s.reply = reply
	s.mu.Unlock()
}

func (s *appStubLLM) setStreamChunks(chunks ...string) {
	s.mu.Lock()
	s.streamChunks = append([]string(nil), chunks...)
	s.mu.Unlock()
}

func (s *appStubLLM) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chatCalls, s.streamCalls
}

func (s *appStubLLM) ChatCompletion(ctx context.Context, opts llm.ChatOptions) (string, *llm.Usage, error) {
	s.mu.Lock()
	s.chatCalls++
	reply := s.reply
	usage := s.usage
	s.mu.Unlock()
	if reply == "" {
		reply = "Hello from the model."
	}
	if usage == nil {
		usage = &llm.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
	}
	return reply, usage, nil
}

func (s *appStubLLM) StreamChatCompletion(ctx context.Context, opts llm.ChatOptions) (<-chan llm.StreamEvent, error) {
	s.mu.Lock()
	s.streamCalls++
	chunks := append([]string(nil), s.streamChunks...)
	usage := s.usage
	s.mu.Unlock()
	if len(chunks) == 0 {
		chunks = []string{"Hello ", "streamed."}
	}
	if usage == nil {
		usage = &llm.Usage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18}
	}
	ch := make(chan llm.StreamEvent, len(chunks)+1)
	go func() {
		defer close(ch)
		for _, chunk := range chunks {
			select {
			case <-ctx.Done():
				return
			case ch <- llm.StreamEvent{Type: "content", Content: chunk}:
			}
		}
		select {
		case <-ctx.Done():
		case ch <- llm.StreamEvent{Type: "done", Usage: usage}:
		}
	}()
	return ch, nil
}

func (s *appStubLLM) TestConnection(ctx context.Context) error { return nil }
func (s *appStubLLM) Model() string                            { return "stub-model" }

// ---------- test harness ----------

type appTestEnv struct {
	t      *testing.T
	cfg    *config.Config
	app    *App
	srv    *httptest.Server
	client *http.Client
	token  string
	stub   *appStubLLM
}

func appTestConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	return &config.Config{
		DatabaseURL:                 filepath.Join(dir, "basjoo.db"),
		VectorBackend:               "sqlite",
		DataDir:                     filepath.Join(dir, "data"),
		UploadsRoot:                 filepath.Join(dir, "uploads"),
		ChatAttachmentsRoot:         filepath.Join(dir, "attachments"),
		SecretKey:                   "test-secret-key-for-basjoo-app",
		SecretKeyFile:               filepath.Join(dir, ".secret_key"),
		EncryptionKey:               "test-encryption-key",
		EncryptionKeyFile:           filepath.Join(dir, ".encryption_key"),
		AppName:                     "Basjoo",
		AppPort:                     8000,
		AccessTokenExpireMinutes:    60,
		RateLimitPerMinute:          10000,
		RateLimitBurstSize:          10000,
		DefaultRateLimit:            10000,
		LoginRateLimitMaxAttempts:   5,
		LoginRateLimitWindowSeconds: 300,
		TrustedProxyIPs:             "",
		BasjooTestMode:              "",
		LocalEmbeddingBaseURL:       "http://127.0.0.1:1/v1",
		LocalEmbeddingModel:         "test-model",
	}
}

func newAppTestEnv(t *testing.T, extras ...AppOption) *appTestEnv {
	t.Helper()
	stub := &appStubLLM{}
	cfg := appTestConfig(t)
	opts := []AppOption{
		WithDisableExampleSeed(true),
		WithDisableSchedulers(true),
		WithProbeEmbedding(func(ctx context.Context, provider, model, baseURL, apiKey string) (int, error) {
			return 4, nil
		}),
		WithRunAsync(func(fn func(context.Context)) {
			fn(context.Background())
		}),
		WithLLMFactory(func(params llm.FactoryParams) (llm.Service, error) {
			return stub, nil
		}),
	}
	opts = append(opts, extras...)
	app, err := BuildApp(context.Background(), cfg, opts...)
	if err != nil {
		t.Fatalf("BuildApp: %v", err)
	}
	srv := httptest.NewServer(app.Handler)
	env := &appTestEnv{
		t:      t,
		cfg:    cfg,
		app:    app,
		srv:    srv,
		client: &http.Client{Timeout: 30 * time.Second},
		stub:   stub,
	}
	t.Cleanup(func() {
		srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := app.Close(ctx); err != nil {
			t.Errorf("App.Close: %v", err)
		}
	})
	return env
}

func (e *appTestEnv) request(t *testing.T, method, path string, body any, token string, headerSets ...map[string]string) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, headers := range headerSets {
		for key, value := range headers {
			req.Header.Set(key, value)
		}
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, path, err)
	}
	return resp, raw
}

func (e *appTestEnv) requestJSON(t *testing.T, method, path string, body any, token string) (*http.Response, map[string]any) {
	t.Helper()
	resp, raw := e.request(t, method, path, body, token, nil)
	var decoded map[string]any
	_ = json.Unmarshal(raw, &decoded)
	if decoded == nil {
		decoded = map[string]any{}
	}
	return resp, decoded
}

func (e *appTestEnv) register(t *testing.T) map[string]any {
	t.Helper()
	resp, payload := e.requestJSON(t, http.MethodPost, "/api/admin/register", map[string]any{
		"email": "admin@example.com", "password": "testpassword123", "name": "Admin",
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register status=%d payload=%v", resp.StatusCode, payload)
	}
	token, _ := payload["access_token"].(string)
	if token == "" {
		t.Fatalf("register missing token: %v", payload)
	}
	admin, _ := payload["admin"].(map[string]any)
	if admin["role"] != "super_admin" {
		t.Fatalf("first registered admin role = %v, want super_admin", admin["role"])
	}
	e.token = token
	return payload
}

func (e *appTestEnv) createAgent(t *testing.T, name string) string {
	t.Helper()
	resp, payload := e.requestJSON(t, http.MethodPost, "/api/v1/agents", map[string]any{"name": name}, e.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create agent status=%d payload=%v", resp.StatusCode, payload)
	}
	id, _ := payload["id"].(string)
	if id == "" {
		t.Fatalf("create agent missing id: %v", payload)
	}
	return id
}

func (e *appTestEnv) updateAgent(t *testing.T, agentID string, fields map[string]any) map[string]any {
	t.Helper()
	resp, payload := e.requestJSON(t, http.MethodPut, "/api/v1/agent?agent_id="+url.QueryEscape(agentID), fields, e.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update agent status=%d payload=%v", resp.StatusCode, payload)
	}
	return payload
}

func (e *appTestEnv) uploadAttachment(t *testing.T, agentID, visitorID, filename string, content []byte) (*http.Response, []byte, map[string]any) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	query := url.Values{}
	query.Set("agent_id", agentID)
	query.Set("visitor_id", visitorID)
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/api/v1/chat/attachments?"+query.Encode(), &body)
	if err != nil {
		t.Fatalf("new upload request: %v", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("upload attachment: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read upload response: %v", err)
	}
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	if payload == nil {
		payload = map[string]any{}
	}
	return resp, raw, payload
}

type appSSEEvent struct {
	Name string
	Data map[string]any
}

func parseAppSSE(t *testing.T, body string) []appSSEEvent {
	t.Helper()
	events := make([]appSSEEvent, 0)
	for _, rawEvent := range strings.Split(body, "\n\n") {
		if strings.TrimSpace(rawEvent) == "" {
			continue
		}
		name := ""
		dataLines := make([]string, 0)
		for _, line := range strings.Split(rawEvent, "\n") {
			if strings.HasPrefix(line, ":") {
				continue
			}
			if strings.HasPrefix(line, "event:") {
				name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			}
		}
		if name == "" || len(dataLines) == 0 {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(strings.Join(dataLines, "\n")), &payload); err != nil {
			t.Fatalf("bad SSE payload %q: %v", rawEvent, err)
		}
		events = append(events, appSSEEvent{Name: name, Data: payload})
	}
	return events
}

func appSSEContent(events []appSSEEvent) string {
	var builder strings.Builder
	for _, event := range events {
		if event.Name == "content" {
			if value, ok := event.Data["content"].(string); ok {
				builder.WriteString(value)
			}
		}
	}
	return builder.String()
}

func appSSEDone(t *testing.T, events []appSSEEvent) map[string]any {
	t.Helper()
	var done map[string]any
	for _, event := range events {
		if event.Name == "done" {
			done = event.Data
		}
	}
	if done == nil {
		t.Fatalf("no done event in %+v", events)
	}
	return done
}

func appSSEHas(events []appSSEEvent, name string) bool {
	for _, event := range events {
		if event.Name == name {
			return true
		}
	}
	return false
}

// ---------- tests ----------

func TestAppCoreWebStaticAndSPA(t *testing.T) {
	spa := fstest.MapFS{
		"index.html":    {Data: []byte("<html>SPA INDEX</html>")},
		"assets/app.js": {Data: []byte("console.log('app');")},
	}
	env := newAppTestEnv(t, WithSPAFS(spa))

	resp, raw := env.request(t, http.MethodGet, "/health", nil, "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"healthy"`) {
		t.Fatalf("/health: %d %s", resp.StatusCode, raw)
	}

	sdkData, _, err := web.ReadStaticAsset("sdk.js", "")
	if err != nil {
		t.Fatalf("read embedded sdk: %v", err)
	}
	resp, raw = env.request(t, http.MethodGet, "/sdk.js", nil, "", nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(raw, sdkData) {
		t.Fatalf("/sdk.js: %d len=%d want %d", resp.StatusCode, len(raw), len(sdkData))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/javascript") {
		t.Fatalf("/sdk.js content-type = %q", ct)
	}

	logoData, _, err := web.ReadStaticAsset("basjoo-logo.png", "")
	if err != nil {
		t.Fatalf("read embedded logo: %v", err)
	}
	resp, raw = env.request(t, http.MethodGet, "/basjoo-logo.png", nil, "", nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(raw, logoData) {
		t.Fatalf("/basjoo-logo.png: %d len=%d want %d", resp.StatusCode, len(raw), len(logoData))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("logo content-type = %q", ct)
	}

	resp, raw = env.request(t, http.MethodGet, "/widget-demo", nil, "", nil)
	if resp.StatusCode != http.StatusOK || len(raw) == 0 {
		t.Fatalf("/widget-demo: %d len=%d", resp.StatusCode, len(raw))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("/widget-demo content-type = %q", ct)
	}

	resp, raw = env.request(t, http.MethodGet, "/docs", nil, "", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "/openapi.json") {
		t.Fatalf("/docs: %d %s", resp.StatusCode, raw)
	}

	resp, raw = env.request(t, http.MethodGet, "/openapi.json", nil, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/openapi.json status=%d", resp.StatusCode)
	}
	var openapi map[string]any
	if err := json.Unmarshal(raw, &openapi); err != nil || openapi["openapi"] != "3.0.3" {
		t.Fatalf("/openapi.json decoded=%v err=%v", openapi, err)
	}

	resp, raw = env.request(t, http.MethodGet, "/some/client/route", nil, "", nil)
	if resp.StatusCode != http.StatusOK || string(raw) != "<html>SPA INDEX</html>" {
		t.Fatalf("SPA fallback: %d %q", resp.StatusCode, raw)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache, no-store, must-revalidate" {
		t.Fatalf("SPA fallback cache-control = %q", cc)
	}

	resp, raw = env.request(t, http.MethodGet, "/assets/app.js", nil, "", nil)
	if resp.StatusCode != http.StatusOK || string(raw) != "console.log('app');" {
		t.Fatalf("SPA asset: %d %q", resp.StatusCode, raw)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
		t.Fatalf("SPA asset cache-control = %q", cc)
	}
}

func TestAppAuthAgentAndEmbed(t *testing.T) {
	env := newAppTestEnv(t)
	env.register(t)

	resp, login := env.requestJSON(t, http.MethodPost, "/api/admin/login", map[string]any{
		"email": "admin@example.com", "password": "testpassword123",
	}, "")
	if resp.StatusCode != http.StatusOK || login["access_token"] == nil {
		t.Fatalf("login: %d %v", resp.StatusCode, login)
	}
	env.token = login["access_token"].(string)

	resp, me := env.requestJSON(t, http.MethodGet, "/api/admin/me", nil, env.token)
	if resp.StatusCode != http.StatusOK || me["email"] != "admin@example.com" {
		t.Fatalf("me: %d %v", resp.StatusCode, me)
	}

	agentID := env.createAgent(t, "Embed Bot")

	resp, cfg := env.requestJSON(t, http.MethodGet, "/api/v1/config:public?agent_id="+url.QueryEscape(agentID), nil, "")
	if resp.StatusCode != http.StatusOK || cfg["default_agent_id"] != agentID {
		t.Fatalf("public config: %d %v", resp.StatusCode, cfg)
	}

	sdkData, _, err := web.ReadStaticAsset("sdk.js", "")
	if err != nil {
		t.Fatalf("read embedded sdk: %v", err)
	}
	resp, raw := env.request(t, http.MethodGet, "/api/v1/agents/"+agentID+"/embed.js", nil, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("embed.js status=%d body=%s", resp.StatusCode, raw)
	}
	if !strings.HasPrefix(string(raw), "window.__BASJOO_CONFIG__ = ") {
		t.Fatalf("embed.js prefix: %s", raw[:minInt(len(raw), 120)])
	}
	if !strings.Contains(string(raw), `"agent_id":"`+agentID+`"`) {
		t.Fatal("embed.js config does not reference the agent")
	}
	if !bytes.Contains(raw, sdkData) || !bytes.Contains(raw, []byte("BasjooWidget")) {
		t.Fatal("embed.js does not contain the embedded widget SDK")
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestAppKBQAScriptedAndStreamingChat(t *testing.T) {
	env := newAppTestEnv(t)
	env.register(t)
	agentID := env.createAgent(t, "FAQ Bot")

	// KB creation uses the stubbed probe so no provider is contacted.
	resp, kbDetail := env.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases", map[string]any{
		"name":                 "FAQ KB",
		"embedding_provider":   "local",
		"embedding_model":      "test-model",
		"embedding_batch_size": 4,
		"chunk_size":           512,
		"chunk_overlap":        64,
	}, env.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create KB: %d %v", resp.StatusCode, kbDetail)
	}
	kbID, _ := kbDetail["id"].(string)
	if kbID == "" {
		t.Fatalf("create KB missing id: %v", kbDetail)
	}

	resp, bound := env.requestJSON(t, http.MethodPut, "/api/v1/agents/"+agentID+"/knowledge-base", map[string]any{
		"kb_id": kbID,
	}, env.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bind KB: %d %v", resp.StatusCode, bound)
	}

	env.updateAgent(t, agentID, map[string]any{"fallback_mode": "keyword"})

	const answer = "自收到商品起 7 天内可申请退款。"
	resp, qa := env.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases/"+kbID+"/qa-items", map[string]any{
		"question": "请问退款窗口是多久？自收到商品起几天内可以申请退款？",
		"answer":   answer,
		"keywords": []string{"退款", "退款窗口"},
	}, env.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create QA: %d %v", resp.StatusCode, qa)
	}

	// Blocking chat on a keyless agent serves the keyword pair without a provider call.
	resp, chat := env.requestJSON(t, http.MethodPost, "/api/v1/chat", map[string]any{
		"agent_id":   agentID,
		"message":    "我想申请退款，请问退款窗口是多久？",
		"visitor_id": "visitor-scripted",
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("blocking scripted chat: %d %v", resp.StatusCode, chat)
	}
	if chat["reply"] != answer || chat["mode"] != "scripted" || chat["matched_by"] != "keyword" {
		t.Fatalf("blocking scripted chat payload: %v", chat)
	}
	sessionID, _ := chat["session_id"].(string)
	messageID, _ := chat["message_id"].(float64)
	if sessionID == "" || messageID == 0 {
		t.Fatalf("blocking scripted chat missing ids: %v", chat)
	}
	var persistedMode string
	var persistedMatchedBy string
	if err := env.app.DB.QueryRow(`SELECT mode, matched_by FROM chat_messages WHERE id = ?`, int64(messageID)).
		Scan(&persistedMode, &persistedMatchedBy); err != nil {
		t.Fatalf("load persisted scripted message: %v", err)
	}
	if persistedMode != "scripted" || persistedMatchedBy != "keyword" {
		t.Fatalf("persisted mode=%q matched_by=%q", persistedMode, persistedMatchedBy)
	}

	resp, raw := env.request(t, http.MethodGet,
		"/api/v1/chat/messages?session_id="+url.QueryEscape(sessionID)+"&visitor_id=visitor-scripted", nil, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat history: %d %s", resp.StatusCode, raw)
	}
	var history []map[string]any
	if err := json.Unmarshal(raw, &history); err != nil || len(history) != 2 {
		t.Fatalf("chat history: %v err=%v", history, err)
	}
	if history[0]["role"] != "user" || history[1]["role"] != "assistant" || history[1]["mode"] != "scripted" {
		t.Fatalf("chat history rows: %v", history)
	}

	// Streaming chat on the same keyless agent cancels nothing and marks the turn.
	resp, raw = env.request(t, http.MethodPost, "/api/v1/chat/stream", map[string]any{
		"agent_id":   agentID,
		"message":    "退款窗口多久？",
		"visitor_id": "visitor-scripted-sse",
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scripted stream status=%d body=%s", resp.StatusCode, raw)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("scripted stream content-type = %q", ct)
	}
	events := parseAppSSE(t, string(raw))
	if !appSSEHas(events, "sources") || !appSSEHas(events, "content") || !appSSEHas(events, "done") {
		t.Fatalf("scripted stream events: %+v", events)
	}
	if got := appSSEContent(events); got != answer {
		t.Fatalf("scripted stream content = %q", got)
	}
	done := appSSEDone(t, events)
	if done["mode"] != "scripted" || done["matched_by"] != "keyword" || done["message_id"] == nil {
		t.Fatalf("scripted stream done: %v", done)
	}

	// A keyed agent streams provider tokens and finishes in ai mode.
	keyedID := env.createAgent(t, "Keyed Bot")
	env.updateAgent(t, keyedID, map[string]any{
		"api_key":       "sk-test-key",
		"system_prompt": "You are a helpful test assistant.",
	})
	env.stub.setStreamChunks("Hello ", "world!")
	resp, raw = env.request(t, http.MethodPost, "/api/v1/chat/stream", map[string]any{
		"agent_id":   keyedID,
		"message":    "Hi there",
		"visitor_id": "visitor-ai",
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("keyed stream status=%d body=%s", resp.StatusCode, raw)
	}
	events = parseAppSSE(t, string(raw))
	if got := appSSEContent(events); got != "Hello world!" {
		t.Fatalf("keyed stream content = %q", got)
	}
	done = appSSEDone(t, events)
	if done["mode"] != "ai" || done["message_id"] == nil {
		t.Fatalf("keyed stream done: %v", done)
	}
	if _, streamCalls := env.stub.counts(); streamCalls == 0 {
		t.Fatal("stub LLM was not called for the keyed stream")
	}
}

func TestAppAttachmentsAndSessionEnd(t *testing.T) {
	env := newAppTestEnv(t)
	env.register(t)
	agentID := env.createAgent(t, "Attach Bot")

	secretText := "Invoice number 12345"
	resp, raw, uploaded := env.uploadAttachment(t, agentID, "visitor-att", "notes.txt", []byte(secretText))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload attachment: %d %s", resp.StatusCode, raw)
	}
	if _, exposed := uploaded["text_content"]; exposed {
		t.Fatalf("upload response exposed text_content: %v", uploaded)
	}
	if strings.Contains(string(raw), secretText) {
		t.Fatalf("upload response leaked attachment text: %s", raw)
	}
	if uploaded["kind"] != "document" || uploaded["status"] != "parsed" || uploaded["filename"] != "notes.txt" {
		t.Fatalf("uploaded attachment payload: %v", uploaded)
	}
	attachmentID, _ := uploaded["id"].(string)
	sessionID, _ := uploaded["session_id"].(string)
	if attachmentID == "" || sessionID == "" {
		t.Fatalf("uploaded attachment missing ids: %v", uploaded)
	}

	resp, raw = env.request(t, http.MethodGet,
		"/api/v1/chat/attachments/"+attachmentID+"?visitor_id=visitor-att", nil, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get attachment: %d %s", resp.StatusCode, raw)
	}
	var fetched map[string]any
	if err := json.Unmarshal(raw, &fetched); err != nil {
		t.Fatalf("decode fetched attachment: %v", err)
	}
	if _, exposed := fetched["text_content"]; exposed {
		t.Fatalf("get attachment exposed text_content: %v", fetched)
	}
	if strings.Contains(string(raw), secretText) {
		t.Fatalf("get attachment leaked text: %s", raw)
	}
	if fetched["id"] != attachmentID || fetched["session_id"] != sessionID {
		t.Fatalf("fetched attachment mismatch: %v", fetched)
	}

	resp, ended := env.requestJSON(t, http.MethodPost, "/api/v1/chat/session:end", map[string]any{
		"agent_id":   agentID,
		"session_id": sessionID,
		"visitor_id": "visitor-att",
	}, "")
	if resp.StatusCode != http.StatusOK || ended["success"] != true || ended["status"] != "closed" || ended["closed_by"] != "visitor" {
		t.Fatalf("session:end: %d %v", resp.StatusCode, ended)
	}
	var status, closedBy string
	if err := env.app.DB.QueryRow(`SELECT status, closed_by FROM chat_sessions WHERE session_id = ?`, sessionID).
		Scan(&status, &closedBy); err != nil {
		t.Fatalf("load closed session: %v", err)
	}
	if status != "closed" || closedBy != "visitor" {
		t.Fatalf("closed session row: status=%q closed_by=%q", status, closedBy)
	}
}

func TestAppAdminWebSocketThroughFullHandler(t *testing.T) {
	env := newAppTestEnv(t)
	env.register(t)
	agentID := env.createAgent(t, "WS Bot")
	env.updateAgent(t, agentID, map[string]any{
		"api_key":       "sk-ws-test-key",
		"system_prompt": "You are a websocket test assistant.",
	})
	env.stub.setReply("WS reply")

	wsURL := "ws" + strings.TrimPrefix(env.srv.URL, "http") +
		"/api/v1/ws/admin?token=" + url.QueryEscape(env.token)
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial admin websocket: %v", err)
	}
	defer conn.CloseNow()

	deadline := time.Now().Add(3 * time.Second)
	for env.app.Hub.Count() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if env.app.Hub.Count() == 0 {
		t.Fatal("admin websocket was not registered")
	}

	resp, chat := env.requestJSON(t, http.MethodPost, "/api/v1/chat", map[string]any{
		"agent_id":   agentID,
		"message":    "Hello over websocket",
		"visitor_id": "visitor-ws",
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat for WS: %d %v", resp.StatusCode, chat)
	}
	sessionID, _ := chat["session_id"].(string)
	if sessionID == "" {
		t.Fatalf("chat missing session id: %v", chat)
	}

	readCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	found := false
	for !found {
		_, data, err := conn.Read(readCtx)
		if err != nil {
			t.Fatalf("read admin websocket: %v", err)
		}
		var message map[string]any
		if err := json.Unmarshal(data, &message); err != nil {
			t.Fatalf("decode websocket message: %v", err)
		}
		if message["type"] == "new_message" &&
			message["sessionPublicId"] == sessionID &&
			message["role"] == "assistant" &&
			message["content"] == "WS reply" {
			found = true
		}
	}
}

func TestAppLeadsMacrosAnalyticsAndCSV(t *testing.T) {
	env := newAppTestEnv(t)
	env.register(t)
	agentID := env.createAgent(t, "Ops Bot")
	env.updateAgent(t, agentID, map[string]any{
		"api_key":       "sk-ops-test-key",
		"system_prompt": "You are an ops test assistant.",
	})
	env.stub.setReply("Answer for analytics")

	// Seed one real chat turn for the analytics/CSV surfaces.
	resp, chat := env.requestJSON(t, http.MethodPost, "/api/v1/chat", map[string]any{
		"agent_id":   agentID,
		"message":    "How does this work?",
		"visitor_id": "visitor-ops",
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seed chat: %d %v", resp.StatusCode, chat)
	}

	resp, payload := env.requestJSON(t, http.MethodPost, "/api/v1/leads", map[string]any{
		"agent_id": agentID, "name": "Dana", "email": "not-an-email",
	}, "")
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("bad lead email: %d %v", resp.StatusCode, payload)
	}
	resp, lead := env.requestJSON(t, http.MethodPost, "/api/v1/leads", map[string]any{
		"agent_id": agentID, "name": "Dana", "email": "dana@example.com", "message": "Call me",
	}, "")
	if resp.StatusCode != http.StatusCreated || lead["email"] != "dana@example.com" {
		t.Fatalf("create lead: %d %v", resp.StatusCode, lead)
	}
	leadID, _ := lead["id"].(string)
	if leadID == "" {
		t.Fatalf("lead missing id: %v", lead)
	}

	resp, leads := env.requestJSON(t, http.MethodGet, "/api/v1/admin/leads?contacted=false", nil, env.token)
	if resp.StatusCode != http.StatusOK || leads["total"].(float64) < 1 || leads["uncontacted"].(float64) < 1 {
		t.Fatalf("list leads: %d %v", resp.StatusCode, leads)
	}
	resp, patchedLead := env.requestJSON(t, http.MethodPatch, "/api/v1/admin/leads/"+leadID, map[string]any{
		"contacted": true,
	}, env.token)
	if resp.StatusCode != http.StatusOK || patchedLead["contacted"] != true || patchedLead["contacted_at"] == nil {
		t.Fatalf("patch lead: %d %v", resp.StatusCode, patchedLead)
	}

	resp, macro := env.requestJSON(t, http.MethodPost, "/api/v1/admin/macros", map[string]any{
		"name": "Refund", "body": "We refund within 30 days.",
	}, env.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create macro: %d %v", resp.StatusCode, macro)
	}
	macroID, _ := macro["id"].(string)
	if macroID == "" {
		t.Fatalf("macro missing id: %v", macro)
	}
	resp, macros := env.requestJSON(t, http.MethodGet, "/api/v1/admin/macros", nil, env.token)
	if resp.StatusCode != http.StatusOK || macros["total"].(float64) != 1 {
		t.Fatalf("list macros: %d %v", resp.StatusCode, macros)
	}
	resp, macro = env.requestJSON(t, http.MethodPatch, "/api/v1/admin/macros/"+macroID, map[string]any{
		"body": "Updated",
	}, env.token)
	if resp.StatusCode != http.StatusOK || macro["body"] != "Updated" || macro["name"] != "Refund" {
		t.Fatalf("patch macro: %d %v", resp.StatusCode, macro)
	}
	resp, deleted := env.requestJSON(t, http.MethodDelete, "/api/v1/admin/macros/"+macroID, nil, env.token)
	if resp.StatusCode != http.StatusOK || deleted["success"] != true {
		t.Fatalf("delete macro: %d %v", resp.StatusCode, deleted)
	}

	resp, analytics := env.requestJSON(t, http.MethodGet,
		"/api/v1/admin/analytics?range=7d&agent_id="+url.QueryEscape(agentID), nil, env.token)
	if resp.StatusCode != http.StatusOK || analytics["metrics"] == nil || analytics["funnel"] == nil {
		t.Fatalf("analytics: %d %v", resp.StatusCode, analytics)
	}
	resp, overview := env.requestJSON(t, http.MethodGet,
		"/api/v1/admin/stats/overview?range=7d&agent_id="+url.QueryEscape(agentID), nil, env.token)
	if resp.StatusCode != http.StatusOK || overview["window"] == nil || overview["tiles"] == nil {
		t.Fatalf("stats overview: %d %v", resp.StatusCode, overview)
	}
	resp, raw := env.request(t, http.MethodGet,
		"/api/v1/admin/stats/export.csv?range=7d&agent_id="+url.QueryEscape(agentID), nil, env.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export csv: %d %s", resp.StatusCode, raw)
	}
	if got := resp.Header.Get("X-Analytics-Window-Days"); got != "7" {
		t.Fatalf("csv window days header = %q", got)
	}
	if !bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")) {
		t.Fatalf("csv missing UTF-8 BOM: %q", raw[:minInt(len(raw), 16)])
	}
	reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
	records, err := reader.ReadAll()
	if err != nil || len(records) < 1 || len(records[0]) != 8 {
		t.Fatalf("csv records: %v err=%v", records, err)
	}
}

func TestHTTPSRedirectPortResolution(t *testing.T) {
	cases := []struct {
		name            string
		httpsPort       int
		publicHTTPSPort int
		wantLocation    string
	}{
		{
			name:            "public port overrides container bind port",
			httpsPort:       8443,
			publicHTTPSPort: 443,
			wantLocation:    "https://example.com/hello",
		},
		{
			name:            "unset public port falls back to bind port",
			httpsPort:       8443,
			publicHTTPSPort: 0,
			wantLocation:    "https://example.com:8443/hello",
		},
		{
			name:            "custom public port is included",
			httpsPort:       8443,
			publicHTTPSPort: 9443,
			wantLocation:    "https://example.com:9443/hello",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{
				HTTPSPort:       tc.httpsPort,
				PublicHTTPSPort: tc.publicHTTPSPort,
			}
			handler := web.HTTPSRedirectHandler("example.com", resolveHTTPSRedirectPort(cfg), nil)
			req := httptest.NewRequest(http.MethodGet, "http://example.com/hello", nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusMovedPermanently {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusMovedPermanently)
			}
			if got := rec.Header().Get("Location"); got != tc.wantLocation {
				t.Fatalf("Location = %q, want %q", got, tc.wantLocation)
			}
		})
	}
}

func TestAppCLISubcommands(t *testing.T) {
	t.Run("version", func(t *testing.T) {
		for _, arg := range []string{"version", "--version", "-v"} {
			var out, errOut bytes.Buffer
			if code := run([]string{arg}, &out, &errOut); code != 0 {
				t.Fatalf("%s exit=%d stderr=%s", arg, code, errOut.String())
			}
			want := fmt.Sprintf("basjoo %s\n", Version)
			if out.String() != want {
				t.Fatalf("%s output=%q want %q", arg, out.String(), want)
			}
		}
	})

	t.Run("unknown command", func(t *testing.T) {
		var out, errOut bytes.Buffer
		if code := run([]string{"nope"}, &out, &errOut); code != 2 {
			t.Fatalf("unknown exit=%d", code)
		}
		if !strings.Contains(errOut.String(), "Usage: basjoo") {
			t.Fatalf("unknown stderr=%q", errOut.String())
		}
	})

	t.Run("bootstrap-env", func(t *testing.T) {
		root := t.TempDir()
		var out, errOut bytes.Buffer
		if code := run([]string{"bootstrap-env", "--root", root}, &out, &errOut); code != 0 {
			t.Fatalf("bootstrap-env exit=%d stderr=%s", code, errOut.String())
		}
		envPath := filepath.Join(root, ".env")
		if !strings.Contains(out.String(), "Prepared "+envPath) {
			t.Fatalf("bootstrap-env stdout=%q", out.String())
		}
		data, err := os.ReadFile(envPath)
		if err != nil {
			t.Fatalf("read .env: %v", err)
		}
		text := string(data)
		if !strings.Contains(text, "SECRET_KEY=") || !strings.Contains(text, "ENCRYPTION_KEY=") {
			t.Fatalf(".env missing generated keys:\n%s", text)
		}
	})

	t.Run("migrate", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "migrate.db")
		t.Setenv("DATABASE_URL", "sqlite:///"+dbPath)
		t.Setenv("DATA_DIR", filepath.Join(dir, "data"))
		t.Setenv("SECRET_KEY", "test-secret-key-for-migrate")
		t.Setenv("SECRET_KEY_FILE", filepath.Join(dir, ".secret_key"))
		t.Setenv("ENCRYPTION_KEY", "test-encryption-key-for-migrate")
		t.Setenv("ENCRYPTION_KEY_FILE", filepath.Join(dir, ".encryption_key"))
		t.Setenv("AGENT_ID_FILE", filepath.Join(dir, ".agent_id"))
		t.Setenv("CREATE_DEFAULT_AGENT_ON_BOOTSTRAP", "false")

		var out, errOut bytes.Buffer
		if code := run([]string{"migrate"}, &out, &errOut); code != 0 {
			t.Fatalf("migrate exit=%d stderr=%s", code, errOut.String())
		}
		if !strings.Contains(out.String(), "SQLite migration check completed") {
			t.Fatalf("migrate stdout=%q", out.String())
		}
		if _, err := os.Stat(dbPath); err != nil {
			t.Fatalf("migrate database missing: %v", err)
		}
		// A second run must be idempotent.
		out.Reset()
		errOut.Reset()
		if code := run([]string{"migrate"}, &out, &errOut); code != 0 {
			t.Fatalf("second migrate exit=%d stderr=%s", code, errOut.String())
		}
	})

	t.Run("healthcheck", func(t *testing.T) {
		healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"healthy"}`)
		}))
		defer healthy.Close()
		degraded := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"degraded"}`)
		}))
		defer degraded.Close()
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"status":"unhealthy"}`)
		}))
		defer failing.Close()

		var out, errOut bytes.Buffer
		if code := run([]string{"healthcheck", "--url", healthy.URL + "/health"}, &out, &errOut); code != 0 {
			t.Fatalf("healthy healthcheck exit=%d stderr=%s", code, errOut.String())
		}
		for _, target := range []string{degraded.URL + "/health", failing.URL + "/health", "http://127.0.0.1:1/health"} {
			out.Reset()
			errOut.Reset()
			if code := run([]string{"healthcheck", "--url", target}, &out, &errOut); code != 1 {
				t.Fatalf("unhealthy %s exit=%d stderr=%s", target, code, errOut.String())
			}
			if strings.TrimSpace(errOut.String()) == "" {
				t.Fatalf("unhealthy %s wrote no diagnostic", target)
			}
		}
	})
}
