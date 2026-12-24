package api

import (
	"bytes"
	"context"
	"database/sql"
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crypto"
	dbpkg "github.com/haoyiyin/basjoo/internal/db"
	"github.com/haoyiyin/basjoo/internal/docparse"
	"github.com/haoyiyin/basjoo/internal/kb"
	"github.com/haoyiyin/basjoo/internal/llm"
	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/vector"
	"github.com/haoyiyin/basjoo/internal/ws"
)

// ---------- deterministic LLM stub ----------

type chatTestStubLLM struct {
	mu           sync.Mutex
	chatCalls    int
	streamCalls  int
	captured     [][]llm.Message
	reply        string
	usage        *llm.Usage
	streamEvents []llm.StreamEvent
	streamDelay  time.Duration
	chatErr      error
	streamErr    error
}

func (c *chatTestStubLLM) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.chatCalls = 0
	c.streamCalls = 0
	c.captured = nil
}

func (c *chatTestStubLLM) calls() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.chatCalls, c.streamCalls
}

func (c *chatTestStubLLM) lastCaptured() []llm.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.captured) == 0 {
		return nil
	}
	last := c.captured[len(c.captured)-1]
	out := make([]llm.Message, len(last))
	copy(out, last)
	return out
}

func (c *chatTestStubLLM) ChatCompletion(ctx context.Context, opts llm.ChatOptions) (string, *llm.Usage, error) {
	c.mu.Lock()
	c.chatCalls++
	messages := make([]llm.Message, len(opts.Messages))
	copy(messages, opts.Messages)
	c.captured = append(c.captured, messages)
	reply := c.reply
	usage := c.usage
	chatErr := c.chatErr
	c.mu.Unlock()
	if chatErr != nil {
		return "", nil, chatErr
	}
	if reply == "" {
		reply = "Hello from the model."
	}
	return reply, usage, nil
}

func (c *chatTestStubLLM) StreamChatCompletion(ctx context.Context, opts llm.ChatOptions) (<-chan llm.StreamEvent, error) {
	c.mu.Lock()
	c.streamCalls++
	messages := make([]llm.Message, len(opts.Messages))
	copy(messages, opts.Messages)
	c.captured = append(c.captured, messages)
	events := make([]llm.StreamEvent, len(c.streamEvents))
	copy(events, c.streamEvents)
	if len(events) == 0 {
		reply := c.reply
		if reply == "" {
			reply = "Hello streamed."
		}
		events = []llm.StreamEvent{
			{Type: "content", Content: reply},
			{Type: "done", Usage: c.usage},
		}
	}
	delay := c.streamDelay
	streamErr := c.streamErr
	c.mu.Unlock()
	if streamErr != nil {
		return nil, streamErr
	}
	ch := make(chan llm.StreamEvent, len(events)+1)
	go func() {
		defer close(ch)
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		for _, event := range events {
			select {
			case <-ctx.Done():
				return
			case ch <- event:
			}
		}
	}()
	return ch, nil
}

func (c *chatTestStubLLM) TestConnection(ctx context.Context) error { return nil }
func (c *chatTestStubLLM) Model() string                            { return "test-model" }

// ---------- test harness ----------

type chatTestHarness struct {
	deps       ChatDeps
	stub       *chatTestStubLLM
	attRoot    string
	vec        vector.Store
	embedCalls *atomic.Int64
	embedFn    kb.EmbedFunc
}

func chatTestEmbedFn(counter *atomic.Int64) kb.EmbedFunc {
	return func(ctx context.Context, texts []string, model, baseURL, apiKey string) ([][]float32, error) {
		if counter != nil {
			counter.Add(1)
		}
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = []float32{1, 0, 0, 0}
		}
		return out, nil
	}
}

func chatTestNewAPI(t *testing.T, stub *chatTestStubLLM) (*testAPI, *chatTestHarness) {
	t.Helper()
	if stub == nil {
		stub = &chatTestStubLLM{reply: "Hello from the model."}
	}
	sqlDB, err := dbpkg.Open(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := dbpkg.CreateSchema(context.Background(), sqlDB); err != nil {
		t.Fatal(err)
	}
	enc, err := crypto.NewEncryptor("test-encryption-key")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		SecretKey:                   "test-jwt-secret-key",
		AppName:                     "Basjoo",
		AccessTokenExpireMinutes:    60,
		RateLimitPerMinute:          10000,
		RateLimitBurstSize:          10000,
		DefaultRateLimit:            10000,
		LoginRateLimitMaxAttempts:   5,
		LoginRateLimitWindowSeconds: 300,
		TrustedProxyIPs:             "",
		BasjooTestMode:              "",
	}
	vec := vector.NewStore(cfg, sqlDB)
	counter := &atomic.Int64{}
	embedFn := chatTestEmbedFn(counter)
	retrieval := kb.NewRetrievalService(sqlDB, vec, enc)
	retrieval.EmbedFn = embedFn
	qa := kb.NewQAService(sqlDB, vec, enc)
	qa.EmbedFn = embedFn
	attRoot := filepath.Join(t.TempDir(), "chat_attachments")
	attachments := kb.NewAttachmentService(sqlDB, docparse.NewParser(), attRoot)
	deps := ChatDeps{
		Retrieval:   retrieval,
		QA:          qa,
		Attachments: attachments,
		LLMFactory: func(params llm.FactoryParams) (llm.Service, error) {
			return stub, nil
		},
	}
	hooks := Hooks{
		RegisterExtraRoutes: func(s *Server, mux *http.ServeMux) {
			RegisterChatRoutes(s, mux, deps)
		},
	}
	server := NewServer(sqlDB, cfg, enc, ws.NewHub(), hooks)
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		httpServer.Close()
		sqlDB.Close()
	})
	api := &testAPI{server: server, db: sqlDB, cfg: cfg, http: httpServer}
	return api, &chatTestHarness{deps: deps, stub: stub, attRoot: attRoot, vec: vec, embedCalls: counter, embedFn: embedFn}
}

func chatTestCreateKeyedAgent(t *testing.T, a *testAPI, name, prompt string) string {
	t.Helper()
	created := a.createAgent(t, name)
	agentID := created["id"].(string)
	resp, payload := a.requestJSON(t, http.MethodPut, "/api/v1/agent?agent_id="+agentID, map[string]any{
		"api_key":       "sk-test-chat-key",
		"system_prompt": prompt,
	}, a.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("configure keyed agent: %d %v", resp.StatusCode, payload)
	}
	return agentID
}

func chatTestCreateKeylessAgent(t *testing.T, a *testAPI, name string) string {
	t.Helper()
	created := a.createAgent(t, name)
	return created["id"].(string)
}

func (a *testAPI) chatTestUpdateAgentFields(t *testing.T, agentID string, fields map[string]any) {
	t.Helper()
	resp, payload := a.requestJSON(t, http.MethodPut, "/api/v1/agent?agent_id="+agentID, fields, a.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update agent fields: %d %v", resp.StatusCode, payload)
	}
}

func chatTestWorkspaceID(t *testing.T, db *sql.DB, agentID string) int64 {
	t.Helper()
	var workspaceID int64
	if err := db.QueryRow(`SELECT workspace_id FROM agents WHERE id = ?`, agentID).Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	return workspaceID
}

func chatTestCreateKB(t *testing.T, db *sql.DB, workspaceID int64, kbID, name string) {
	t.Helper()
	now := formatDBTime(time.Now().UTC())
	_, err := db.Exec(`INSERT INTO knowledge_bases
		(id, workspace_id, name, embedding_provider, embedding_model, embedding_dimension,
		 qdrant_collection, vector_backend, chunk_size, chunk_overlap, status, created_at)
		VALUES (?, ?, ?, 'jina', 'jina-embeddings-v3', 4, ?, 'sqlite', 512, 64, 'active', ?)`,
		kbID, workspaceID, name, "col_"+kbID, now)
	if err != nil {
		t.Fatal(err)
	}
}

func (a *testAPI) chatTestUpload(t *testing.T, agentID, visitorID, sessionID, filename string, content []byte) (*http.Response, map[string]any) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	query := url.Values{}
	query.Set("agent_id", agentID)
	if visitorID != "" {
		query.Set("visitor_id", visitorID)
	}
	if sessionID != "" {
		query.Set("session_id", sessionID)
	}
	req, err := http.NewRequest(http.MethodPost, a.http.URL+"/api/v1/chat/attachments?"+query.Encode(), &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	_ = json.Unmarshal(raw, &payload)
	return resp, payload
}

type chatTestSSEEvent struct {
	Name string
	Data map[string]any
}

func chatTestParseSSE(t *testing.T, body string) []chatTestSSEEvent {
	t.Helper()
	events := make([]chatTestSSEEvent, 0)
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
			t.Fatalf("bad SSE data %q: %v", rawEvent, err)
		}
		events = append(events, chatTestSSEEvent{Name: name, Data: payload})
	}
	return events
}

func chatTestEventNames(events []chatTestSSEEvent) []string {
	names := make([]string, len(events))
	for i, event := range events {
		names[i] = event.Name
	}
	return names
}

func chatTestContent(events []chatTestSSEEvent) string {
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

func chatTestLastDone(t *testing.T, events []chatTestSSEEvent) map[string]any {
	t.Helper()
	var done map[string]any
	for _, event := range events {
		if event.Name == "done" {
			done = event.Data
		}
	}
	if done == nil {
		t.Fatalf("no done event in %v", chatTestEventNames(events))
	}
	return done
}

// ---------- tests ----------

func TestChatAndVisitorSessionLifecycle(t *testing.T) {
	stub := &chatTestStubLLM{
		reply: "You can reset your password from the account settings page.",
		usage: &llm.Usage{PromptTokens: 21, CompletionTokens: 9, TotalTokens: 30},
	}
	a, _ := chatTestNewAPI(t, stub)
	a.register(t)
	agentID := chatTestCreateKeyedAgent(t, a, "Lifecycle", "You are a helpful test assistant.")

	wsURL := "ws" + strings.TrimPrefix(a.http.URL, "http") + "/api/v1/ws/admin?token=" + url.QueryEscape(a.token)
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	defer conn.CloseNow()
	deadline := time.Now().Add(2 * time.Second)
	for a.server.Hub.Count() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if a.server.Hub.Count() == 0 {
		t.Fatal("admin websocket did not connect")
	}

	visitorID := "visitor-lifecycle"
	resp, chat := a.requestJSON(t, http.MethodPost, "/api/v1/chat", map[string]any{
		"agent_id":   agentID,
		"message":    "How do I reset my password?",
		"visitor_id": visitorID,
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat status=%d body=%v", resp.StatusCode, chat)
	}
	if chat["reply"] != stub.reply || chat["mode"] != "ai" || chat["session_id"] == nil || chat["message_id"] == nil {
		t.Fatalf("chat payload: %v", chat)
	}
	if chat["no_answer_reason"] != nil || chat["taken_over"] != false {
		t.Fatalf("unexpected answer flags: %v", chat)
	}
	sessionPublicID := chat["session_id"].(string)
	messageID := int64(chat["message_id"].(float64))
	sources, ok := chat["sources"].([]any)
	if !ok || len(sources) != 0 {
		t.Fatalf("unexpected sources: %v", chat["sources"])
	}

	// Persisted session + message rows.
	var internalID, sessionVisitor, sessionStatus, sessionMode string
	if err := a.db.QueryRow(`SELECT id, visitor_id, status, mode FROM chat_sessions WHERE session_id = ?`, sessionPublicID).
		Scan(&internalID, &sessionVisitor, &sessionStatus, &sessionMode); err != nil {
		t.Fatal(err)
	}
	if sessionVisitor != visitorID || sessionStatus != "active" || sessionMode != "ai" {
		t.Fatalf("session row: visitor=%q status=%q mode=%q", sessionVisitor, sessionStatus, sessionMode)
	}
	var role, content, senderType, msgMode string
	var assistantID int64
	if err := a.db.QueryRow(`SELECT id, role, content, sender_type, mode FROM chat_messages WHERE session_id = ? AND role = 'assistant' ORDER BY id DESC LIMIT 1`, internalID).
		Scan(&assistantID, &role, &content, &senderType, &msgMode); err != nil {
		t.Fatal(err)
	}
	if assistantID != messageID || role != "assistant" || content != stub.reply || senderType != "agent" || msgMode != "ai" {
		t.Fatalf("assistant row: id=%d role=%q content=%q sender=%q mode=%q", assistantID, role, content, senderType, msgMode)
	}
	var totalMessages int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM chat_messages WHERE session_id = ?`, internalID).Scan(&totalMessages); err != nil {
		t.Fatal(err)
	}
	if totalMessages != 2 {
		t.Fatalf("expected user+assistant rows, got %d", totalMessages)
	}

	// WebSocket broadcasts: one user event and one assistant event.
	readCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var wsRoles []string
	for i := 0; i < 2; i++ {
		_, data, readErr := conn.Read(readCtx)
		if readErr != nil {
			t.Fatalf("ws read %d: %v", i, readErr)
		}
		var message map[string]any
		if err := json.Unmarshal(data, &message); err != nil {
			t.Fatal(err)
		}
		if message["type"] != "new_message" || message["sessionPublicId"] != sessionPublicID {
			t.Fatalf("ws payload: %v", message)
		}
		wsRoles = append(wsRoles, fmt.Sprint(message["role"]))
	}
	if strings.Join(wsRoles, ",") != "user,assistant" {
		t.Fatalf("ws roles = %v", wsRoles)
	}

	// Session current + message history.
	resp, current := a.requestJSON(t, http.MethodGet, "/api/v1/chat/session:current?agent_id="+url.QueryEscape(agentID)+"&visitor_id="+url.QueryEscape(visitorID), nil, "")
	if resp.StatusCode != http.StatusOK || current["session_id"] != sessionPublicID || current["status"] != "active" || current["mode"] != "ai" {
		t.Fatalf("session:current: %d %v", resp.StatusCode, current)
	}
	resp, raw := a.request(t, http.MethodGet, "/api/v1/chat/messages?session_id="+url.QueryEscape(sessionPublicID)+"&visitor_id="+url.QueryEscape(visitorID), nil, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("messages status=%d body=%s", resp.StatusCode, raw)
	}
	var messages []map[string]any
	if err := json.Unmarshal(raw, &messages); err != nil || len(messages) != 2 {
		t.Fatalf("messages: %v err=%v body=%s", messages, err, raw)
	}
	if messages[0]["role"] != "user" || messages[1]["role"] != "assistant" || messages[1]["mode"] != "ai" {
		t.Fatalf("message shapes: %v", messages)
	}
	if _, ok := messages[1]["sources"].([]any); !ok {
		t.Fatalf("sources not array: %v", messages[1]["sources"])
	}
	resp, _ = a.requestJSON(t, http.MethodGet, "/api/v1/chat/messages?session_id="+url.QueryEscape(sessionPublicID)+"&visitor_id=someone-else", nil, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign messages status=%d", resp.StatusCode)
	}

	// Thumbs feedback persists on the visitor turn.
	resp, feedback := a.requestJSON(t, http.MethodPost,
		"/api/v1/chat/feedback?session_id="+url.QueryEscape(sessionPublicID)+"&message_id="+fmt.Sprint(messageID)+"&visitor_id="+url.QueryEscape(visitorID),
		map[string]any{"value": 1}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("feedback status=%d body=%v", resp.StatusCode, feedback)
	}
	if feedback["rating"].(float64) != 1 || feedback["cleared"] != false || int64(feedback["assistant_message_id"].(float64)) != messageID {
		t.Fatalf("feedback payload: %v", feedback)
	}
	var storedRating int
	if err := a.db.QueryRow(`SELECT rating FROM chat_messages WHERE session_id = ? AND role = 'user' ORDER BY id ASC LIMIT 1`, internalID).Scan(&storedRating); err != nil {
		t.Fatal(err)
	}
	if storedRating != 1 {
		t.Fatalf("stored rating=%d want 1", storedRating)
	}

	// Escalate: switches to human, adds a system trace, bot answers nothing.
	callsBefore, _ := stub.calls()
	resp, escalated := a.requestJSON(t, http.MethodPost, "/api/v1/chat/escalate", map[string]any{
		"agent_id":   agentID,
		"session_id": sessionPublicID,
		"visitor_id": visitorID,
		"reason":     "billing issue",
	}, "")
	if resp.StatusCode != http.StatusOK || escalated["mode"] != "human" || escalated["status"] != "active" || escalated["success"] != true {
		t.Fatalf("escalate: %d %v", resp.StatusCode, escalated)
	}
	if err := a.db.QueryRow(`SELECT mode FROM chat_sessions WHERE id = ?`, internalID).Scan(&sessionMode); err != nil {
		t.Fatal(err)
	}
	if sessionMode != "human" {
		t.Fatalf("mode after escalate = %q", sessionMode)
	}
	var systemContent string
	if err := a.db.QueryRow(`SELECT content FROM chat_messages WHERE session_id = ? AND role = 'system' ORDER BY id DESC LIMIT 1`, internalID).Scan(&systemContent); err != nil {
		t.Fatal(err)
	}
	if systemContent != "escalated: billing issue" {
		t.Fatalf("system message = %q", systemContent)
	}

	resp, blocked := a.requestJSON(t, http.MethodPost, "/api/v1/chat", map[string]any{
		"agent_id":   agentID,
		"message":    "Are you still there?",
		"session_id": sessionPublicID,
		"visitor_id": visitorID,
	}, "")
	if resp.StatusCode != http.StatusOK || blocked["reply"] != "" || blocked["taken_over"] != true || blocked["mode"] != "human" || blocked["no_answer_reason"] != "human" {
		t.Fatalf("human-mode chat: %d %v", resp.StatusCode, blocked)
	}
	callsAfter, _ := stub.calls()
	if callsAfter != callsBefore {
		t.Fatalf("LLM called in human mode: before=%d after=%d", callsBefore, callsAfter)
	}

	// Release: back to AI, next turn calls the model again.
	resp, released := a.requestJSON(t, http.MethodPost, "/api/v1/chat/release", map[string]any{
		"agent_id":   agentID,
		"session_id": sessionPublicID,
		"visitor_id": visitorID,
	}, "")
	if resp.StatusCode != http.StatusOK || released["mode"] != "ai" || released["success"] != true {
		t.Fatalf("release: %d %v", resp.StatusCode, released)
	}
	resp, answered := a.requestJSON(t, http.MethodPost, "/api/v1/chat", map[string]any{
		"agent_id":   agentID,
		"message":    "Can I ask the bot again?",
		"session_id": sessionPublicID,
		"visitor_id": visitorID,
	}, "")
	if resp.StatusCode != http.StatusOK || answered["mode"] != "ai" || answered["reply"] == "" {
		t.Fatalf("post-release chat: %d %v", resp.StatusCode, answered)
	}
	callsAfterRelease, _ := stub.calls()
	if callsAfterRelease != callsAfter+1 {
		t.Fatalf("post-release LLM calls = %d want %d", callsAfterRelease, callsAfter+1)
	}

	// End chat: closed + closed_by=visitor, idempotent receipt.
	resp, ended := a.requestJSON(t, http.MethodPost, "/api/v1/chat/session:end", map[string]any{
		"agent_id":   agentID,
		"session_id": sessionPublicID,
		"visitor_id": visitorID,
	}, "")
	if resp.StatusCode != http.StatusOK || ended["success"] != true || ended["status"] != "closed" || ended["closed_by"] != "visitor" || ended["session_id"] != sessionPublicID {
		t.Fatalf("session:end: %d %v", resp.StatusCode, ended)
	}
	var closedBy sql.NullString
	if err := a.db.QueryRow(`SELECT status, closed_by FROM chat_sessions WHERE id = ?`, internalID).Scan(&sessionStatus, &closedBy); err != nil {
		t.Fatal(err)
	}
	if sessionStatus != "closed" || !closedBy.Valid || closedBy.String != "visitor" {
		t.Fatalf("closed row: status=%q closed_by=%v", sessionStatus, closedBy)
	}
	resp, endedAgain := a.requestJSON(t, http.MethodPost, "/api/v1/chat/session:end", map[string]any{
		"agent_id":   agentID,
		"session_id": sessionPublicID,
		"visitor_id": visitorID,
	}, "")
	if resp.StatusCode != http.StatusOK || endedAgain["status"] != "closed" || endedAgain["closed_by"] != "visitor" {
		t.Fatalf("session:end twice: %d %v", resp.StatusCode, endedAgain)
	}
	resp, foreignEnd := a.requestJSON(t, http.MethodPost, "/api/v1/chat/session:end", map[string]any{
		"agent_id":   agentID,
		"session_id": sessionPublicID,
		"visitor_id": "someone-else",
	}, "")
	if resp.StatusCode != http.StatusNotFound || foreignEnd["detail"] != "Session not found" {
		t.Fatalf("foreign session:end: %d %v", resp.StatusCode, foreignEnd)
	}
}

func TestChatStreamSSE(t *testing.T) {
	// Keep watchdog tests fast.
	oldFirstToken := chatStreamFirstTokenTimeout
	chatStreamFirstTokenTimeout = 30 * time.Millisecond
	defer func() { chatStreamFirstTokenTimeout = oldFirstToken }()

	usage := &llm.Usage{PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18}
	stub := &chatTestStubLLM{
		streamDelay: 75 * time.Millisecond,
		streamEvents: []llm.StreamEvent{
			{Type: "content", Content: "Hello "},
			{Type: "content", Content: "streamed."},
			{Type: "done", Usage: usage},
		},
	}
	a, harness := chatTestNewAPI(t, stub)
	a.register(t)
	agentID := chatTestCreateKeyedAgent(t, a, "StreamBot", "You are a streaming test assistant.")

	resp, raw := a.request(t, http.MethodPost, "/api/v1/chat/stream", map[string]any{
		"agent_id":   agentID,
		"message":    "Please stream a greeting for me.",
		"visitor_id": "stream-visitor",
	}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status=%d body=%s", resp.StatusCode, raw)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("content-type = %q", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Cache-Control") != "no-cache" || resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("SSE headers: %v", resp.Header)
	}
	body := string(raw)
	if !strings.Contains(body, ": keepalive") {
		t.Fatalf("slow first token did not emit keepalive: %s", body)
	}
	events := chatTestParseSSE(t, body)
	if len(events) == 0 || events[0].Name != "sources" {
		t.Fatalf("SSE events: %v", chatTestEventNames(events))
	}
	sources, ok := events[0].Data["sources"].([]any)
	if !ok || len(sources) != 0 {
		t.Fatalf("sources payload: %v", events[0].Data)
	}
	sawThinking, sawThinkingDone := false, false
	for _, event := range events {
		if event.Name == "thinking" {
			sawThinking = true
			if _, ok := event.Data["elapsed"].(float64); !ok {
				t.Fatalf("thinking payload lacks elapsed: %v", event.Data)
			}
		}
		if event.Name == "thinking_done" {
			sawThinkingDone = true
		}
	}
	if !sawThinking || !sawThinkingDone {
		t.Fatalf("missing thinking events: %v", chatTestEventNames(events))
	}
	if got := chatTestContent(events); got != "Hello streamed." {
		t.Fatalf("content = %q want %q", got, "Hello streamed.")
	}
	done := chatTestLastDone(t, events)
	if done["session_id"] == "" || done["message_id"] == nil || done["mode"] != "ai" || done["taken_over"] != false {
		t.Fatalf("done payload: %v", done)
	}
	doneUsage, ok := done["usage"].(map[string]any)
	if !ok || doneUsage["total_tokens"].(float64) != 18 {
		t.Fatalf("done usage: %v", done["usage"])
	}
	assistantID := int64(done["message_id"].(float64))
	sessionPublicID := done["session_id"].(string)
	var internalID, content, mode string
	var promptTokens, completionTokens int
	if err := a.db.QueryRow(`SELECT cs.id, cm.content, cm.mode, cm.prompt_tokens, cm.completion_tokens
		FROM chat_messages cm JOIN chat_sessions cs ON cs.id = cm.session_id
		WHERE cm.id = ?`, assistantID).Scan(&internalID, &content, &mode, &promptTokens, &completionTokens); err != nil {
		t.Fatal(err)
	}
	if content != "Hello streamed." || mode != "ai" || promptTokens != 11 || completionTokens != 7 {
		t.Fatalf("persisted stream row: content=%q mode=%q tokens=%d/%d", content, mode, promptTokens, completionTokens)
	}

	// Paused agent rejects both transports.
	if _, err := a.db.Exec(`UPDATE agents SET is_active = 0 WHERE id = ?`, agentID); err != nil {
		t.Fatal(err)
	}
	resp, payload := a.requestJSON(t, http.MethodPost, "/api/v1/chat", map[string]any{
		"agent_id": agentID, "message": "Are you paused?",
	}, "")
	if resp.StatusCode != http.StatusForbidden || payload["detail"] != "Agent is paused" {
		t.Fatalf("paused blocking chat: %d %v", resp.StatusCode, payload)
	}
	resp, raw = a.request(t, http.MethodPost, "/api/v1/chat/stream", map[string]any{
		"agent_id": agentID, "message": "Are you paused?",
	}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("paused stream status=%d body=%s", resp.StatusCode, raw)
	}
	events = chatTestParseSSE(t, string(raw))
	if len(events) != 1 || events[0].Name != "error" || events[0].Data["code"] != "AGENT_PAUSED" || events[0].Data["error"] != "This assistant is paused" {
		t.Fatalf("paused stream events: %v", events)
	}
	if _, err := a.db.Exec(`UPDATE agents SET is_active = 1 WHERE id = ?`, agentID); err != nil {
		t.Fatal(err)
	}

	// Deleted companion row is 410 / AGENT_DELETED.
	if _, err := a.db.Exec(`UPDATE agents SET deleted_at = ?, purge_after = ? WHERE id = ?`,
		formatDBTime(time.Now().UTC()), formatDBTime(time.Now().UTC().Add(7*24*time.Hour)), agentID); err != nil {
		t.Fatal(err)
	}
	resp, payload = a.requestJSON(t, http.MethodPost, "/api/v1/chat", map[string]any{
		"agent_id": agentID, "message": "Are you deleted?",
	}, "")
	if resp.StatusCode != http.StatusGone || payload["detail"] != "Agent is deleted" {
		t.Fatalf("deleted blocking chat: %d %v", resp.StatusCode, payload)
	}
	resp, raw = a.request(t, http.MethodPost, "/api/v1/chat/stream", map[string]any{
		"agent_id": agentID, "message": "Are you deleted?",
	}, "", nil)
	events = chatTestParseSSE(t, string(raw))
	if len(events) != 1 || events[0].Name != "error" || events[0].Data["code"] != "AGENT_DELETED" || events[0].Data["error"] != "This assistant is no longer available" {
		t.Fatalf("deleted stream events: %v", events)
	}
	if _, err := a.db.Exec(`UPDATE agents SET deleted_at = NULL, purge_after = NULL WHERE id = ?`, agentID); err != nil {
		t.Fatal(err)
	}

	// Keyless agent + fallback off: hard 400 / API_KEY_MISSING, no mock output.
	keylessID := chatTestCreateKeylessAgent(t, a, "KeylessOff")
	resp, payload = a.requestJSON(t, http.MethodPost, "/api/v1/chat", map[string]any{
		"agent_id": keylessID, "message": "Hello without a key?",
	}, "")
	if resp.StatusCode != http.StatusBadRequest || payload["detail"] != "Agent has no LLM API key configured" {
		t.Fatalf("keyless blocking: %d %v", resp.StatusCode, payload)
	}
	resp, raw = a.request(t, http.MethodPost, "/api/v1/chat/stream", map[string]any{
		"agent_id": keylessID, "message": "Hello without a key?",
	}, "", nil)
	events = chatTestParseSSE(t, string(raw))
	if len(events) != 1 || events[0].Name != "error" || events[0].Data["code"] != "API_KEY_MISSING" || events[0].Data["error"] != "Configure an LLM API key before chatting" {
		t.Fatalf("keyless stream events: %v", events)
	}
	if strings.Contains(string(raw), "Mock") || strings.Contains(string(raw), "event: done") {
		t.Fatalf("keyless stream leaked mock/done: %s", raw)
	}

	// Keyless + keyword fallback: curated pair answers without any provider or embed call.
	scriptedID := chatTestCreateKeylessAgent(t, a, "KeylessFAQ")
	a.chatTestUpdateAgentFields(t, scriptedID, map[string]any{
		"fallback_mode":    "keyword",
		"restricted_reply": "请联系人工同事。",
	})
	workspaceID := chatTestWorkspaceID(t, a.db, scriptedID)
	kbID := "kb_keyword_test"
	chatTestCreateKB(t, a.db, workspaceID, kbID, "Keyword KB")
	if _, err := a.db.Exec(`UPDATE agents SET kb_id = ? WHERE id = ?`, kbID, scriptedID); err != nil {
		t.Fatal(err)
	}
	nowText := formatDBTime(time.Now().UTC())
	pairAnswer := "PAIR_ANSWER：收货后 30 天内可退款。"
	if _, err := a.db.Exec(`INSERT INTO qa_items (id, kb_id, question, answer, enabled, hits, keywords, source, created_at)
		VALUES (?, ?, ?, ?, 1, 0, ?, 'manual', ?)`,
		"qa_keyword_1", kbID, "退款窗口是多久？", pairAnswer, `["退款","退款窗口"]`, nowText); err != nil {
		t.Fatal(err)
	}
	stub.reset()
	embedsBefore := harness.embedCalls.Load()
	resp, raw = a.request(t, http.MethodPost, "/api/v1/chat/stream", map[string]any{
		"agent_id": scriptedID, "message": "请问我要退款，退款窗口是多长时间呢？",
	}, "", nil)
	events = chatTestParseSSE(t, string(raw))
	if got, want := strings.Join(chatTestEventNames(events), ","), "sources,content,done"; got != want {
		t.Fatalf("scripted events = %s want %s", got, want)
	}
	if chatTestContent(events) != pairAnswer {
		t.Fatalf("scripted content = %q", chatTestContent(events))
	}
	done = chatTestLastDone(t, events)
	if done["mode"] != "scripted" || done["matched_by"] != "keyword" || done["message_id"] == nil {
		t.Fatalf("scripted done: %v", done)
	}
	var hits int
	if err := a.db.QueryRow(`SELECT hits FROM qa_items WHERE id = 'qa_keyword_1'`).Scan(&hits); err != nil {
		t.Fatal(err)
	}
	if hits != 1 {
		t.Fatalf("keyword hit count=%d want 1", hits)
	}
	var persistedMode string
	var matchedBy sql.NullString
	if err := a.db.QueryRow(`SELECT mode, matched_by FROM chat_messages WHERE session_id = (SELECT id FROM chat_sessions WHERE session_id = ?) AND role = 'assistant' ORDER BY id DESC LIMIT 1`,
		done["session_id"].(string)).Scan(&persistedMode, &matchedBy); err != nil {
		t.Fatal(err)
	}
	if persistedMode != "scripted" || !matchedBy.Valid || matchedBy.String != "keyword" {
		t.Fatalf("scripted persisted mode=%q matched_by=%v", persistedMode, matchedBy)
	}
	chatCalls, streamCalls := stub.calls()
	if chatCalls != 0 || streamCalls != 0 {
		t.Fatalf("scripted path called LLM: chat=%d stream=%d", chatCalls, streamCalls)
	}
	if harness.embedCalls.Load() != embedsBefore {
		t.Fatalf("scripted path embedded the query: %d -> %d", embedsBefore, harness.embedCalls.Load())
	}

	// A miss is still a normal scripted turn carrying restricted_reply and no matched_by.
	resp, raw = a.request(t, http.MethodPost, "/api/v1/chat/stream", map[string]any{
		"agent_id": scriptedID, "message": "你们周六上班吗？我想预约一个演示。",
	}, "", nil)
	events = chatTestParseSSE(t, string(raw))
	done = chatTestLastDone(t, events)
	if chatTestContent(events) != "请联系人工同事。" || done["mode"] != "scripted" || done["matched_by"] != nil {
		t.Fatalf("scripted miss: content=%q done=%v", chatTestContent(events), done)
	}
	if err := a.db.QueryRow(`SELECT hits FROM qa_items WHERE id = 'qa_keyword_1'`).Scan(&hits); err != nil {
		t.Fatal(err)
	}
	if hits != 1 {
		t.Fatalf("scripted miss inflated hits to %d", hits)
	}

	// After-hours away message is a visible content event, never an assistant row.
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	local := time.Now().In(shanghai)
	goWeekday := int(local.Weekday())
	pyDay := (goWeekday + 6) % 7
	closedDay := (pyDay + 1) % 7
	businessHours := fmt.Sprintf(`{"timezone":"Asia/Shanghai","schedule":[{"day":%d,"start":0,"end":60}]}`, closedDay)
	awayCopy := "当前非服务时间，请留言。"
	if _, err := a.db.Exec(`UPDATE agents SET business_hours = ?, away_message = ? WHERE id = ?`, businessHours, awayCopy, agentID); err != nil {
		t.Fatal(err)
	}
	var assistantCountBefore int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM chat_messages WHERE session_id = ? AND role = 'assistant'`, internalID).Scan(&assistantCountBefore); err != nil {
		t.Fatal(err)
	}
	resp, raw = a.request(t, http.MethodPost, "/api/v1/chat/stream", map[string]any{
		"agent_id":   agentID,
		"message":    "非工作时间还能提问吗？",
		"session_id": sessionPublicID,
		"visitor_id": "stream-visitor",
	}, "", nil)
	events = chatTestParseSSE(t, string(raw))
	if chatTestContent(events) != awayCopy {
		t.Fatalf("after-hours content=%q", chatTestContent(events))
	}
	done = chatTestLastDone(t, events)
	if done["no_answer_reason"] != "after_hours" || done["mode"] != "ai" || done["taken_over"] != false || done["message_id"] != nil {
		t.Fatalf("after-hours done: %v", done)
	}
	var assistantCountAfter int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM chat_messages WHERE session_id = ? AND role = 'assistant'`, internalID).Scan(&assistantCountAfter); err != nil {
		t.Fatal(err)
	}
	if assistantCountAfter != assistantCountBefore {
		t.Fatalf("away message persisted as assistant row: %d -> %d", assistantCountBefore, assistantCountAfter)
	}
	var awayStored int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM chat_messages WHERE session_id = ? AND content = ?`, internalID, awayCopy).Scan(&awayStored); err != nil {
		t.Fatal(err)
	}
	if awayStored != 0 {
		t.Fatal("away copy must not be stored in chat_messages")
	}
	if _, err := a.db.Exec(`UPDATE agents SET business_hours = NULL, away_message = NULL WHERE id = ?`, agentID); err != nil {
		t.Fatal(err)
	}

	// Per-minute rate limit: second turn is a 200 refusal with mode=rate_limited.
	a.chatTestUpdateAgentFields(t, agentID, map[string]any{
		"rate_limit_per_minute": 1,
		"restricted_reply":      "Limited — try again shortly.",
	})
	stub.streamDelay = 0
	resp, raw = a.request(t, http.MethodPost, "/api/v1/chat/stream", map[string]any{
		"agent_id": agentID, "message": "Rate limit fresh visitor one.", "visitor_id": "rate-visitor",
	}, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rate warmup status=%d body=%s", resp.StatusCode, raw)
	}
	resp, raw = a.request(t, http.MethodPost, "/api/v1/chat/stream", map[string]any{
		"agent_id": agentID, "message": "Rate limit fresh visitor two.", "visitor_id": "rate-visitor",
	}, "", nil)
	events = chatTestParseSSE(t, string(raw))
	done = chatTestLastDone(t, events)
	if chatTestContent(events) != "Limited — try again shortly." || done["mode"] != "rate_limited" || done["message_id"] != nil {
		t.Fatalf("rate limited stream: content=%q done=%v", chatTestContent(events), done)
	}
}

func TestChatAttachmentsAndContexts(t *testing.T) {
	stub := &chatTestStubLLM{
		reply: "I found the answer for you.",
		usage: &llm.Usage{PromptTokens: 50, CompletionTokens: 6, TotalTokens: 56},
	}
	a, harness := chatTestNewAPI(t, stub)
	a.register(t)
	agentID := chatTestCreateKeyedAgent(t, a, "AttachBot", "You are the attachments test assistant.")
	workspaceID := chatTestWorkspaceID(t, a.db, agentID)
	kbID := "kb_att_test"
	chatTestCreateKB(t, a.db, workspaceID, kbID, "Attachments KB")
	if _, err := a.db.Exec(`UPDATE agents SET kb_id = ? WHERE id = ?`, kbID, agentID); err != nil {
		t.Fatal(err)
	}
	kbChunkText := "KB_CHUNK_MARKER: refunds are accepted within 30 days."
	ctx := context.Background()
	if _, err := harness.vec.EnsureCollection(ctx, kbID, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.vec.BatchUpsertPoints(ctx, kbID, []vector.Point{{
		ID:     "point_1",
		Vector: []float32{1, 0, 0, 0},
		Payload: map[string]any{
			"text":         kbChunkText,
			"doc_id":       "doc_1",
			"chunk_index":  0,
			"filename":     "refund.txt",
			"source_type":  "file",
			"source_title": "refund.txt",
			"source_url":   "",
		},
	}}, 10); err != nil {
		t.Fatal(err)
	}

	// /api/v1/contexts returns the retrieved chunk.
	resp, contextsPayload := a.requestJSON(t, http.MethodPost, "/api/v1/contexts", map[string]any{
		"agent_id": agentID,
		"query":    "What is the refund policy?",
		"top_k":    3,
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("contexts status=%d body=%v", resp.StatusCode, contextsPayload)
	}
	contexts, ok := contextsPayload["contexts"].([]any)
	if !ok || len(contexts) != 1 {
		t.Fatalf("contexts payload: %v", contextsPayload)
	}
	firstContext := contexts[0].(map[string]any)
	if firstContext["type"] != "file" || firstContext["filename"] != "refund.txt" || firstContext["score"].(float64) < 0.99 {
		t.Fatalf("context item: %v", firstContext)
	}

	// Upload a parsed text document; it mints a session when none exists.
	attContent := "ATTACHMENT_SECRET_BODY: the invoice number is INV-90210."
	resp, uploaded := a.chatTestUpload(t, agentID, "visitor-att", "", "notes.txt", []byte(attContent))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload status=%d body=%v", resp.StatusCode, uploaded)
	}
	if uploaded["status"] != "parsed" || uploaded["kind"] != "document" || uploaded["filename"] != "notes.txt" {
		t.Fatalf("upload payload: %v", uploaded)
	}
	if _, exists := uploaded["text_content"]; exists {
		t.Fatal("attachment payload must not expose text_content")
	}
	attachmentID := uploaded["id"].(string)
	attachmentSessionID := uploaded["session_id"].(string)
	if attachmentID == "" || attachmentSessionID == "" || uploaded["message_id"] != nil {
		t.Fatalf("upload ids/message_id: %v", uploaded)
	}

	// Read-back is visitor scoped; missing and foreign answer the same 404.
	resp, fetched := a.requestJSON(t, http.MethodGet, "/api/v1/chat/attachments/"+attachmentID+"?visitor_id=visitor-att", nil, "")
	if resp.StatusCode != http.StatusOK || fetched["id"] != attachmentID || fetched["session_id"] != attachmentSessionID {
		t.Fatalf("get attachment: %d %v", resp.StatusCode, fetched)
	}
	resp, foreign := a.requestJSON(t, http.MethodGet, "/api/v1/chat/attachments/"+attachmentID+"?visitor_id=wrong-visitor", nil, "")
	respMissing, missing := a.requestJSON(t, http.MethodGet, "/api/v1/chat/attachments/does-not-exist?visitor_id=visitor-att", nil, "")
	if resp.StatusCode != http.StatusNotFound || respMissing.StatusCode != http.StatusNotFound || foreign["detail"] != missing["detail"] {
		t.Fatalf("attachment 404 scope: foreign=%d/%v missing=%d/%v", resp.StatusCode, foreign, respMissing.StatusCode, missing)
	}

	// Image is stored only; 5-file ceiling rejects the sixth readably.
	resp, imageUpload := a.chatTestUpload(t, agentID, "visitor-att", attachmentSessionID, "photo.png", []byte("\x89PNG\r\n\x1a\nfakepng"))
	if resp.StatusCode != http.StatusOK || imageUpload["kind"] != "image" || imageUpload["status"] != "uploaded" {
		t.Fatalf("image upload: %d %v", resp.StatusCode, imageUpload)
	}
	for i := 0; i < 3; i++ {
		resp, payload := a.chatTestUpload(t, agentID, "visitor-att", attachmentSessionID, fmt.Sprintf("extra%d.txt", i), []byte(fmt.Sprintf("extra body %d", i)))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("extra upload %d: %d %v", i, resp.StatusCode, payload)
		}
	}
	resp, sixth := a.chatTestUpload(t, agentID, "visitor-att", attachmentSessionID, "sixth.txt", []byte("sixth"))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(sixth["detail"]), "5 files") {
		t.Fatalf("sixth upload: %d %v", resp.StatusCode, sixth)
	}
	resp, badType := a.chatTestUpload(t, agentID, "visitor-att", attachmentSessionID, "payload.exe", []byte("MZ"))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(badType["detail"]), "Unsupported file type") {
		t.Fatalf("bad extension: %d %v", resp.StatusCode, badType)
	}

	// Path traversal filename is neutralised and stays under the attachments root.
	resp, traversal := a.chatTestUpload(t, agentID, "visitor-trav", "", "../../../../escaped.txt", []byte("pwned"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("traversal upload: %d %v", resp.StatusCode, traversal)
	}
	if traversal["filename"] != ".._.._.._.._escaped.txt" {
		t.Fatalf("sanitised traversal filename = %v", traversal["filename"])
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(harness.attRoot), "escaped.txt")); err == nil {
		t.Fatal("traversal wrote outside attachments root")
	}

	// Oversized file: 413 with a readable sentence.
	huge := bytes.Repeat([]byte("x"), models.AttachmentMaxFileBytes+1)
	resp, tooBig := a.chatTestUpload(t, agentID, "visitor-big", "", "huge.txt", huge)
	if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(fmt.Sprint(tooBig["detail"]), "5MB") {
		t.Fatalf("oversized upload: %d %v", resp.StatusCode, tooBig)
	}

	// Chat turn with attachment_ids: both KB chunk and attachment text reach the prompt,
	// with the attachment below the retrieved chunk and above the raw user message.
	var kbDocsBefore, kbChunksBefore int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM kb_documents`).Scan(&kbDocsBefore); err != nil {
		t.Fatal(err)
	}
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM kb_chunks`).Scan(&kbChunksBefore); err != nil {
		t.Fatal(err)
	}
	stub.reset()
	resp, chatPayload := a.requestJSON(t, http.MethodPost, "/api/v1/chat", map[string]any{
		"agent_id":       agentID,
		"message":        "What is my invoice number?",
		"visitor_id":     "visitor-att",
		"session_id":     attachmentSessionID,
		"attachment_ids": []string{attachmentID},
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("chat with attachment: %d %v", resp.StatusCode, chatPayload)
	}
	if chatPayload["reply"] != stub.reply || chatPayload["mode"] != "ai" {
		t.Fatalf("attachment chat payload: %v", chatPayload)
	}
	sourceList, _ := chatPayload["sources"].([]any)
	foundKBFile := false
	for _, rawSource := range sourceList {
		source := rawSource.(map[string]any)
		if source["type"] == "file" && source["filename"] == "refund.txt" {
			foundKBFile = true
		}
	}
	if !foundKBFile {
		t.Fatalf("KB source missing from chat response: %v", sourceList)
	}
	messages := stub.lastCaptured()
	if len(messages) < 2 || messages[0].Role != "system" {
		t.Fatalf("captured messages: %v", messages)
	}
	systemContent := messages[0].Content
	if !strings.Contains(systemContent, kbChunkText) || !strings.Contains(systemContent, attContent) {
		t.Fatalf("prompt missing KB or attachment text: %s", systemContent)
	}
	if strings.Index(systemContent, kbChunkText) >= strings.Index(systemContent, attContent) {
		t.Fatalf("attachment text must sit below retrieved KB chunk")
	}
	if !strings.Contains(systemContent, "[附件: notes.txt]") {
		t.Fatalf("attachment wrapper/filename missing: %s", systemContent)
	}
	lastMessage := messages[len(messages)-1]
	if lastMessage.Role != "user" || lastMessage.Content != "What is my invoice number?" {
		t.Fatalf("raw user message must remain its own entry: %v", lastMessage)
	}
	var attachmentMessageID sql.NullInt64
	if err := a.db.QueryRow(`SELECT message_id FROM chat_attachments WHERE id = ?`, attachmentID).Scan(&attachmentMessageID); err != nil {
		t.Fatal(err)
	}
	var userMessageID int64
	if err := a.db.QueryRow(`SELECT id FROM chat_messages WHERE session_id = (SELECT id FROM chat_sessions WHERE session_id = ?) AND role = 'user' ORDER BY id DESC LIMIT 1`, attachmentSessionID).Scan(&userMessageID); err != nil {
		t.Fatal(err)
	}
	if !attachmentMessageID.Valid || attachmentMessageID.Int64 != userMessageID {
		t.Fatalf("attachment message binding: stored=%v userMsg=%d", attachmentMessageID, userMessageID)
	}
	var kbDocsAfter, kbChunksAfter int
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM kb_documents`).Scan(&kbDocsAfter); err != nil {
		t.Fatal(err)
	}
	if err := a.db.QueryRow(`SELECT COUNT(*) FROM kb_chunks`).Scan(&kbChunksAfter); err != nil {
		t.Fatal(err)
	}
	if kbDocsAfter != kbDocsBefore || kbChunksAfter != kbChunksBefore {
		t.Fatalf("attachment polluted KB tables: docs %d->%d chunks %d->%d", kbDocsBefore, kbDocsAfter, kbChunksBefore, kbChunksAfter)
	}

	// Semantic curated Q&A hit: injected as high-priority context, source type=qa, hit recorded.
	qaAnswer := "QA_ANSWER: refunds are processed within 30 days."
	nowText := formatDBTime(time.Now().UTC())
	if _, err := a.db.Exec(`INSERT INTO qa_items (id, kb_id, question, answer, enabled, hits, source, created_at)
		VALUES ('qa_sem_1', ?, 'What is the refund window?', ?, 1, 0, 'manual', ?)`,
		kbID, qaAnswer, nowText); err != nil {
		t.Fatal(err)
	}
	if _, err := harness.vec.EnsureQACollection(ctx, kbID, 4); err != nil {
		t.Fatal(err)
	}
	if err := harness.vec.UpsertQAPoint(ctx, kbID, "qa_sem_1", []float32{1, 0, 0, 0}, map[string]any{
		"qa_id":    "qa_sem_1",
		"kb_id":    kbID,
		"question": "What is the refund window?",
		"answer":   qaAnswer,
	}); err != nil {
		t.Fatal(err)
	}
	stub.reset()
	resp, qaChat := a.requestJSON(t, http.MethodPost, "/api/v1/chat", map[string]any{
		"agent_id":   agentID,
		"message":    "What is the refund window?",
		"visitor_id": "visitor-qa",
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("qa chat status=%d body=%v", resp.StatusCode, qaChat)
	}
	qaSources, _ := qaChat["sources"].([]any)
	foundQASource := false
	for _, rawSource := range qaSources {
		source := rawSource.(map[string]any)
		if source["type"] == "qa" && source["title"] == "What is the refund window?" {
			foundQASource = true
		}
	}
	if !foundQASource {
		t.Fatalf("qa source missing: %v", qaSources)
	}
	qaMessages := stub.lastCaptured()
	if len(qaMessages) == 0 || !strings.Contains(qaMessages[0].Content, qaAnswer) || !strings.Contains(qaMessages[0].Content, "以下问答对与用户问题高度相关") {
		t.Fatalf("qa answer missing from prompt: %v", qaMessages)
	}
	var qaHits int
	if err := a.db.QueryRow(`SELECT hits FROM qa_items WHERE id = 'qa_sem_1'`).Scan(&qaHits); err != nil {
		t.Fatal(err)
	}
	if qaHits != 1 {
		t.Fatalf("semantic QA hits=%d want 1", qaHits)
	}
}
