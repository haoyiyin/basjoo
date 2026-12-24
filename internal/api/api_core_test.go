package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/db"
	"github.com/haoyiyin/basjoo/internal/ws"
)

type testAPI struct {
	server *Server
	db     *sql.DB
	cfg    *config.Config
	http   *httptest.Server
	token  string
}

func newTestAPI(t *testing.T, hooks Hooks) *testAPI {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "api.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSchema(context.Background(), database); err != nil {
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
		BasjooTestMode:              "1",
	}
	server := NewServer(database, cfg, enc, ws.NewHub(), hooks)
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		httpServer.Close()
		database.Close()
	})
	return &testAPI{server: server, db: database, cfg: cfg, http: httpServer}
}

func (a *testAPI) request(t *testing.T, method, path string, body any, bearer string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, a.http.URL+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func (a *testAPI) requestJSON(t *testing.T, method, path string, body any, bearer string) (*http.Response, map[string]any) {
	t.Helper()
	resp, data := a.request(t, method, path, body, bearer, nil)
	var decoded map[string]any
	_ = json.Unmarshal(data, &decoded)
	return resp, decoded
}

func (a *testAPI) register(t *testing.T) map[string]any {
	t.Helper()
	resp, payload := a.requestJSON(t, http.MethodPost, "/api/admin/register", map[string]any{
		"email": "admin@example.com", "password": "testpassword123", "name": "Admin",
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register status=%d payload=%v", resp.StatusCode, payload)
	}
	a.token = payload["access_token"].(string)
	return payload
}

func (a *testAPI) createAgent(t *testing.T, name string) map[string]any {
	t.Helper()
	resp, payload := a.requestJSON(t, http.MethodPost, "/api/v1/agents", map[string]any{"name": name}, a.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create agent status=%d payload=%v", resp.StatusCode, payload)
	}
	return payload
}

func TestAuthFlowUsersAndPasswordChange(t *testing.T) {
	a := newTestAPI(t, Hooks{})
	// Registration settings before bootstrap.
	resp, payload := a.requestJSON(t, http.MethodGet, "/api/admin/registration-settings", nil, "")
	if resp.StatusCode != 200 || payload["bootstrap_required"] != true || payload["public_registration_enabled"] != false {
		t.Fatalf("settings before bootstrap: %d %v", resp.StatusCode, payload)
	}
	reg := a.register(t)
	admin := reg["admin"].(map[string]any)
	if admin["role"] != "super_admin" || reg["token_type"] != "bearer" {
		t.Fatalf("register payload: %v", reg)
	}
	// Second bootstrap is refused.
	resp, _ = a.requestJSON(t, http.MethodPost, "/api/admin/register", map[string]any{
		"email": "second@example.com", "password": "testpassword123", "name": "Second",
	}, "")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("second register status=%d", resp.StatusCode)
	}
	// Missing auth on protected routes.
	resp, _ = a.requestJSON(t, http.MethodGet, "/api/admin/me", nil, "")
	if resp.StatusCode != 401 {
		t.Fatalf("me without auth status=%d", resp.StatusCode)
	}
	resp, payload = a.requestJSON(t, http.MethodGet, "/api/admin/me", nil, a.token)
	if resp.StatusCode != 200 || payload["email"] != "admin@example.com" {
		t.Fatalf("me: %d %v", resp.StatusCode, payload)
	}
	// Wrong password is generic 401 and localized with Accept-Language.
	resp, raw := a.request(t, http.MethodPost, "/api/admin/login", map[string]any{
		"email": "admin@example.com", "password": "wrong-password",
	}, "", map[string]string{"Accept-Language": "en-US"})
	if resp.StatusCode != 401 || !strings.Contains(string(raw), "Invalid email or password") {
		t.Fatalf("wrong login: %d %s", resp.StatusCode, raw)
	}
	// Users: create support, list, update, delete.
	resp, payload = a.requestJSON(t, http.MethodPost, "/api/admin/users", map[string]any{
		"email": "support@example.com", "password": "testpassword123", "name": "Support", "role": "support",
	}, a.token)
	if resp.StatusCode != 200 || payload["role"] != "support" {
		t.Fatalf("create support: %d %v", resp.StatusCode, payload)
	}
	supportID := int64(payload["id"].(float64))
	resp, raw = a.request(t, http.MethodGet, "/api/admin/users", nil, a.token, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("list users status=%d %s", resp.StatusCode, raw)
	}
	var users []map[string]any
	if err := json.Unmarshal(raw, &users); err != nil || len(users) != 2 {
		t.Fatalf("users list: %v err=%v", users, err)
	}
	// Invalid role rejected.
	resp, _ = a.requestJSON(t, http.MethodPatch, "/api/admin/users/"+itoa(supportID), map[string]any{"role": "readonly"}, a.token)
	if resp.StatusCode != 400 {
		t.Fatalf("invalid role status=%d", resp.StatusCode)
	}
	// Password change without locale keeps English msgid; wrong current is 400.
	resp, payload = a.requestJSON(t, http.MethodPost, "/api/admin/me/password", map[string]any{
		"current_password": "wrong", "new_password": "brandnew-password",
	}, a.token)
	if resp.StatusCode != 400 || payload["detail"] != "Current password is incorrect" {
		t.Fatalf("wrong current password: %d %v", resp.StatusCode, payload)
	}
	resp, raw = a.request(t, http.MethodPost, "/api/admin/me/password", map[string]any{
		"current_password": "testpassword123", "new_password": "brandnew-password",
	}, a.token, nil)
	if resp.StatusCode != 204 || len(raw) != 0 {
		t.Fatalf("password change: %d %q", resp.StatusCode, raw)
	}
	// Old password fails, new succeeds.
	resp, _ = a.requestJSON(t, http.MethodPost, "/api/admin/login", map[string]any{"email": "admin@example.com", "password": "testpassword123"}, "")
	if resp.StatusCode != 401 {
		t.Fatalf("old password login status=%d", resp.StatusCode)
	}
	resp, payload = a.requestJSON(t, http.MethodPost, "/api/admin/login", map[string]any{"email": "admin@example.com", "password": "brandnew-password"}, "")
	if resp.StatusCode != 200 || payload["access_token"] == nil {
		t.Fatalf("new password login: %d %v", resp.StatusCode, payload)
	}
	// Delete support user.
	resp, payload = a.requestJSON(t, http.MethodDelete, "/api/admin/users/"+itoa(supportID), nil, a.token)
	if resp.StatusCode != 200 || payload["ok"] != true {
		t.Fatalf("delete user: %d %v", resp.StatusCode, payload)
	}
}

func itoa(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestAgentLifecycleMembersAndConfig(t *testing.T) {
	a := newTestAPI(t, Hooks{})
	a.register(t)
	created := a.createAgent(t, "Support Bot")
	agentID := created["id"].(string)
	if created["model"] != "deepseek-v4-flash" || created["max_tokens"].(float64) != 1024 || created["status"] != "active" {
		t.Fatalf("created agent: %v", created)
	}
	if created["temperature"].(float64) != 0.7 || created["similarity_threshold"].(float64) != 0.01 {
		t.Fatalf("defaults: %v", created)
	}
	// Update with partial payload and encryption.
	resp, updated := a.requestJSON(t, http.MethodPut, "/api/v1/agent?agent_id="+agentID, map[string]any{
		"allowed_widget_origins": []string{"https://shop.example.com/page"},
		"display_mode":           "inline",
		"prechat_mode":           "required",
		"fallback_mode":          "keyword",
		"traffic_percentage":     40,
		"api_key":                "sk-secret-key-12345678",
		"stripe_unrelated":       true,
	}, a.token)
	if resp.StatusCode != 200 {
		t.Fatalf("update agent: %d %v", resp.StatusCode, updated)
	}
	if updated["display_mode"] != "inline" || updated["prechat_mode"] != "required" || updated["fallback_mode"] != "keyword" {
		t.Fatalf("updated fields: %v", updated)
	}
	origins := updated["allowed_widget_origins"].([]any)
	if len(origins) != 1 || origins[0] != "https://shop.example.com" {
		t.Fatalf("origins: %v", origins)
	}
	if updated["api_key_set"] != true || updated["api_key_masked"] == nil || strings.Contains(updated["api_key_masked"].(string), "secret-key") {
		t.Fatalf("api key masking: %v", updated)
	}
	var storedKey string
	if err := a.db.QueryRow(`SELECT api_key FROM agents WHERE id = ?`, agentID).Scan(&storedKey); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(storedKey, "enc:") || storedKey == "sk-secret-key-12345678" {
		t.Fatalf("api key not encrypted at rest: %q", storedKey)
	}
	// Invalid update fields.
	for _, body := range []map[string]any{
		{"traffic_percentage": 150},
		{"display_mode": "sideways"},
		{"prechat_mode": "bogus"},
		{"fallback_mode": "llm"},
		{"name": "客服助手一二三"},
	} {
		resp, _ = a.requestJSON(t, http.MethodPut, "/api/v1/agent?agent_id="+agentID, body, a.token)
		if resp.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 for %v got %d", body, resp.StatusCode)
		}
	}
	// Empty secret clears it.
	resp, updated = a.requestJSON(t, http.MethodPut, "/api/v1/agent?agent_id="+agentID, map[string]any{"api_key": "   "}, a.token)
	if resp.StatusCode != 200 || updated["api_key_set"] != false {
		t.Fatalf("clear api key: %d %v", resp.StatusCode, updated)
	}

	// KB status and stats after manual binding.
	kbID := "kb-test-1"
	now := formatDBTime(time.Now().UTC())
	if _, err := a.db.Exec(`INSERT INTO knowledge_bases (id, workspace_id, name, embedding_provider, embedding_model, qdrant_collection, status, created_at) VALUES (?, 1, 'Bound KB', 'jina', 'jina-embeddings-v3', ?, 'active', ?)`, kbID, "kb_"+kbID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`UPDATE agents SET kb_id = ? WHERE id = ?`, kbID, agentID); err != nil {
		t.Fatal(err)
	}
	resp, kbStatus := a.requestJSON(t, http.MethodGet, "/api/v1/agent:kb-status?agent_id="+agentID, nil, a.token)
	if resp.StatusCode != 200 || kbStatus["kb_setup_completed"] != true {
		t.Fatalf("kb-status: %d %v", resp.StatusCode, kbStatus)
	}
	resp, agentPayload := a.requestJSON(t, http.MethodGet, "/api/v1/agent?agent_id="+agentID, nil, a.token)
	if resp.StatusCode != 200 || agentPayload["kb_name"] != "Bound KB" || agentPayload["kb_status"] != "active" {
		t.Fatalf("agent with kb: %d %v", resp.StatusCode, agentPayload)
	}

	// Quota.
	resp, quota := a.requestJSON(t, http.MethodGet, "/api/v1/quota?agent_id="+agentID, nil, a.token)
	if resp.StatusCode != 200 || quota["max_agents"] == nil || quota["used_agents"].(float64) < 1 {
		t.Fatalf("quota: %d %v", resp.StatusCode, quota)
	}

	// Members: create member user and list/remove.
	resp, member := a.requestJSON(t, http.MethodPost, "/api/v1/agents/"+agentID+"/members", map[string]any{
		"email": "member@example.com", "name": "Member", "password": "testpassword123", "role": "admin",
	}, a.token)
	if resp.StatusCode != 201 || member["member_role"] != "admin" {
		t.Fatalf("create member: %d %v", resp.StatusCode, member)
	}
	resp, members := a.requestJSON(t, http.MethodGet, "/api/v1/agents/"+agentID+"/members", nil, a.token)
	if resp.StatusCode != 200 || members["total"].(float64) != 1 {
		t.Fatalf("list members: %d %v", resp.StatusCode, members)
	}
	memberID := int64(member["id"].(float64))
	resp, _ = a.requestJSON(t, http.MethodDelete, "/api/v1/agents/"+agentID+"/members/"+itoa(memberID), nil, a.token)
	if resp.StatusCode != 200 {
		t.Fatalf("delete member status=%d", resp.StatusCode)
	}

	// Pause / resume / delete / restore lifecycle.
	resp, paused := a.requestJSON(t, http.MethodPost, "/api/v1/agents/"+agentID+":pause", nil, a.token)
	if resp.StatusCode != 200 || paused["is_active"] != false || paused["status"] != "inactive" || paused["kb_id"] != kbID {
		t.Fatalf("pause: %d %v", resp.StatusCode, paused)
	}
	resp, resumed := a.requestJSON(t, http.MethodPost, "/api/v1/agents/"+agentID+":resume", nil, a.token)
	if resp.StatusCode != 200 || resumed["is_active"] != true || resumed["status"] != "active" {
		t.Fatalf("resume: %d %v", resp.StatusCode, resumed)
	}
	resp, deleted := a.requestJSON(t, http.MethodDelete, "/api/v1/agents/"+agentID, nil, a.token)
	if resp.StatusCode != 200 || deleted["success"] != true || deleted["purge_after"] == nil {
		t.Fatalf("delete agent: %d %v", resp.StatusCode, deleted)
	}
	resp, _ = a.requestJSON(t, http.MethodPost, "/api/v1/agents/"+agentID+":pause", nil, a.token)
	if resp.StatusCode != 410 {
		t.Fatalf("pause deleted status=%d", resp.StatusCode)
	}
	resp, _ = a.requestJSON(t, http.MethodGet, "/api/v1/agent?agent_id="+agentID, nil, a.token)
	if resp.StatusCode != 410 {
		t.Fatalf("get deleted status=%d", resp.StatusCode)
	}
	resp, restored := a.requestJSON(t, http.MethodPost, "/api/v1/agents/"+agentID+":restore", nil, a.token)
	if resp.StatusCode != 200 || restored["is_active"] != true {
		t.Fatalf("restore: %d %v", resp.StatusCode, restored)
	}
	// Default agent exists and requires auth.
	resp, _ = a.requestJSON(t, http.MethodGet, "/api/v1/agent:default", nil, "")
	if resp.StatusCode != 401 {
		t.Fatalf("default no auth status=%d", resp.StatusCode)
	}
	resp, def := a.requestJSON(t, http.MethodGet, "/api/v1/agent:default", nil, a.token)
	if resp.StatusCode != 200 || def["id"] == nil {
		t.Fatalf("default: %d %v", resp.StatusCode, def)
	}
}

func TestProceduresFixedFactsAndTasks(t *testing.T) {
	a := newTestAPI(t, Hooks{})
	a.register(t)
	agentID := a.createAgent(t, "Proc Bot")["id"].(string)
	resp, proc := a.requestJSON(t, http.MethodPost, "/api/v1/agents/"+agentID+"/procedures", map[string]any{
		"name": "Refund",
		"steps": []map[string]any{
			{"text": "Ask for order id", "requires_action": nil},
			{"text": "Confirm refund", "requires_action": "link"},
		},
	}, a.token)
	if resp.StatusCode != 201 {
		t.Fatalf("create procedure: %d %v", resp.StatusCode, proc)
	}
	procID := proc["id"].(string)
	steps := proc["steps"].([]any)
	if len(steps) != 2 || proc["enabled"] != true {
		t.Fatalf("procedure payload: %v", proc)
	}
	resp, updated := a.requestJSON(t, http.MethodPut, "/api/v1/agents/"+agentID+"/procedures/"+procID, map[string]any{
		"name": "Refund v2", "enabled": false,
	}, a.token)
	if resp.StatusCode != 200 || updated["name"] != "Refund v2" || updated["enabled"] != false {
		t.Fatalf("update procedure: %d %v", resp.StatusCode, updated)
	}
	resp, listing := a.requestJSON(t, http.MethodGet, "/api/v1/agents/"+agentID+"/procedures", nil, a.token)
	if resp.StatusCode != 200 || listing["total"].(float64) != 1 {
		t.Fatalf("list procedures: %d %v", resp.StatusCode, listing)
	}
	resp, deleted := a.requestJSON(t, http.MethodDelete, "/api/v1/agents/"+agentID+"/procedures/"+procID, nil, a.token)
	if resp.StatusCode != 200 || deleted["deleted"] != true || deleted["id"] != procID {
		t.Fatalf("delete procedure: %d %v", resp.StatusCode, deleted)
	}
	resp, facts := a.requestJSON(t, http.MethodPut, "/api/v1/agents/"+agentID+"/fixed-facts", map[string]any{"fixed_facts": "  Open 9-5  "}, a.token)
	if resp.StatusCode != 200 || facts["fixed_facts"] != "Open 9-5" {
		t.Fatalf("fixed facts: %d %v", resp.StatusCode, facts)
	}
	resp, facts = a.requestJSON(t, http.MethodPut, "/api/v1/agents/"+agentID+"/fixed-facts", map[string]any{"fixed_facts": "   "}, a.token)
	if resp.StatusCode != 200 || facts["fixed_facts"] != nil {
		t.Fatalf("clear fixed facts: %d %v", resp.StatusCode, facts)
	}
	// Task status reflects the shared lock.
	if ok, _ := a.server.TaskLock.AcquireTask(agentID, crawler.TaskTypeIndexRebuild, "rebuild_test"); !ok {
		t.Fatal("could not acquire task")
	}
	t.Cleanup(func() { a.server.TaskLock.ReleaseTask(agentID, "rebuild_test") })
	resp, tasks := a.requestJSON(t, http.MethodGet, "/api/v1/tasks:status?agent_id="+agentID, nil, a.token)
	if resp.StatusCode != 200 || tasks["is_rebuilding"] != true || tasks["can_modify_index"] != false {
		t.Fatalf("tasks status: %d %v", resp.StatusCode, tasks)
	}
}

func TestSessionsTriageVisitorDeletionAndTranscript(t *testing.T) {
	a := newTestAPI(t, Hooks{})
	a.register(t)
	agentID := a.createAgent(t, "Chat Bot")["id"].(string)
	now := time.Now().UTC()
	if _, err := a.db.Exec(`INSERT INTO chat_sessions (id, agent_id, session_id, visitor_id, status, mode, contact_name, contact_email, message_count, created_at, updated_at)
		VALUES ('sess1', ?, 'pub_sess_1', 'visitor-a', 'active', 'ai', 'Ada', 'ada@example.com', 2, ?, ?)`,
		agentID, formatDBTime(now), formatDBTime(now)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`INSERT INTO chat_messages (session_id, role, content, sender_type, confidence, is_unanswered, mode, created_at)
		VALUES ('sess1', 'user', 'How do I get a refund please?', NULL, NULL, 0, 'ai', ?)`, formatDBTime(now)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`INSERT INTO chat_messages (session_id, role, content, sender_type, confidence, is_unanswered, mode, sources, rating, created_at)
		VALUES ('sess1', 'assistant', 'Sorry, I cannot answer.', 'agent', 0.2, 1, 'scripted', '[]', NULL, ?)`, formatDBTime(now.Add(time.Second))); err != nil {
		t.Fatal(err)
	}

	resp, listing := a.requestJSON(t, http.MethodGet, "/api/v1/admin/sessions?agent_id="+agentID+"&low_confidence=true&unanswered=true", nil, a.token)
	if resp.StatusCode != 200 || listing["total"].(float64) != 1 {
		t.Fatalf("session list: %d %v", resp.StatusCode, listing)
	}
	item := listing["items"].([]any)[0].(map[string]any)
	if item["mode"] != "ai" || item["contact_name"] != "Ada" {
		t.Fatalf("session item: %v", item)
	}
	resp, payload := a.requestJSON(t, http.MethodGet, "/api/v1/admin/sessions?skip=-1", nil, a.token)
	if resp.StatusCode != 422 {
		t.Fatalf("bad skip status=%d", resp.StatusCode)
	}
	resp, _ = a.requestJSON(t, http.MethodGet, "/api/v1/admin/sessions?limit=201", nil, a.token)
	if resp.StatusCode != 422 {
		t.Fatalf("bad limit status=%d", resp.StatusCode)
	}

	resp, raw := a.request(t, http.MethodGet, "/api/v1/admin/sessions/sess1/messages", nil, a.token, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("messages status=%d %s", resp.StatusCode, raw)
	}
	var messages []map[string]any
	if err := json.Unmarshal(raw, &messages); err != nil || len(messages) != 2 {
		t.Fatalf("messages: %v err=%v", messages, err)
	}
	assistant := messages[1]
	if assistant["mode"] != "scripted" || assistant["is_unanswered"] != true || assistant["rating"].(float64) != 0 {
		t.Fatalf("assistant message: %v", assistant)
	}
	if _, ok := assistant["sources"].([]any); !ok {
		t.Fatalf("sources must be array: %v", assistant["sources"])
	}

	// Takeover and reply.
	resp, takeover := a.requestJSON(t, http.MethodPost, "/api/v1/admin/sessions/sess1/takeover", nil, a.token)
	if resp.StatusCode != 200 || takeover["session"].(map[string]any)["status"] != "taken_over" {
		t.Fatalf("takeover: %d %v", resp.StatusCode, takeover)
	}
	resp, reply := a.requestJSON(t, http.MethodPost, "/api/v1/admin/sessions/sess1/reply", map[string]any{"message": "Human here"}, a.token)
	if resp.StatusCode != 200 || reply["message_id"] == nil {
		t.Fatalf("reply: %d %v", resp.StatusCode, reply)
	}
	if reply["session"].(map[string]any)["mode"] != "human" || reply["session"].(map[string]any)["human_replied_at"] == nil {
		t.Fatalf("reply session: %v", reply["session"])
	}
	resp, sent := a.requestJSON(t, http.MethodPost, "/api/v1/admin/sessions/send", map[string]any{"session_id": "sess1", "content": "Sent"}, a.token)
	if resp.StatusCode != 200 || sent["success"] != true {
		t.Fatalf("send: %d %v", resp.StatusCode, sent)
	}
	resp, released := a.requestJSON(t, http.MethodPost, "/api/v1/admin/sessions/sess1/release", nil, a.token)
	if resp.StatusCode != 200 || released["session"].(map[string]any)["status"] != "active" || released["session"].(map[string]any)["mode"] != "ai" {
		t.Fatalf("release: %d %v", resp.StatusCode, released)
	}
	resp, resolved := a.requestJSON(t, http.MethodPost, "/api/v1/admin/sessions/sess1/resolve", nil, a.token)
	if resp.StatusCode != 200 || resolved["session"].(map[string]any)["status"] != "resolved" {
		t.Fatalf("resolve: %d %v", resp.StatusCode, resolved)
	}
	resp, reopened := a.requestJSON(t, http.MethodPost, "/api/v1/admin/sessions/sess1/reopen", nil, a.token)
	if resp.StatusCode != 200 || reopened["session"].(map[string]any)["status"] != "active" {
		t.Fatalf("reopen: %d %v", resp.StatusCode, reopened)
	}

	// Email transcript: unconfigured SMTP is 503 (contact present).
	resp, payload = a.requestJSON(t, http.MethodPost, "/api/v1/admin/sessions/sess1/email-transcript", nil, a.token)
	if resp.StatusCode != 503 {
		t.Fatalf("transcript smtp unconfigured: %d %v", resp.StatusCode, payload)
	}
	// Remove contact email -> 409.
	if _, err := a.db.Exec(`UPDATE chat_sessions SET contact_email = NULL WHERE id = 'sess1'`); err != nil {
		t.Fatal(err)
	}
	resp, payload = a.requestJSON(t, http.MethodPost, "/api/v1/admin/sessions/sess1/email-transcript", nil, a.token)
	if resp.StatusCode != 409 {
		t.Fatalf("transcript no email: %d %v", resp.StatusCode, payload)
	}

	// Unanswered queue and dismiss.
	// Session is resolved; add another unanswered row to avoid interference.
	if _, err := a.db.Exec(`INSERT INTO chat_sessions (id, agent_id, session_id, visitor_id, status, mode, created_at, updated_at)
		VALUES ('sess2', ?, 'pub_sess_2', 'visitor-b', 'active', 'ai', ?, ?)`, agentID, formatDBTime(now), formatDBTime(now)); err != nil {
		t.Fatal(err)
	}
	qres, err := a.db.Exec(`INSERT INTO chat_messages (session_id, role, content, created_at) VALUES ('sess2', 'user', '  Can I get an invoice please?  ', ?)`, formatDBTime(now))
	if err != nil {
		t.Fatal(err)
	}
	_ = qres
	ares, err := a.db.Exec(`INSERT INTO chat_messages (session_id, role, content, is_unanswered, created_at) VALUES ('sess2', 'assistant', 'I do not know.', 1, ?)`, formatDBTime(now.Add(time.Second)))
	if err != nil {
		t.Fatal(err)
	}
	unansweredID, _ := ares.LastInsertId()
	resp, unanswered := a.requestJSON(t, http.MethodGet, "/api/v1/admin/sessions/unanswered", nil, a.token)
	if resp.StatusCode != 200 || unanswered["total"].(float64) < 1 {
		t.Fatalf("unanswered list: %d %v", resp.StatusCode, unanswered)
	}
	resp, _ = a.requestJSON(t, http.MethodGet, "/api/v1/admin/sessions/unanswered?since=not-a-date", nil, a.token)
	if resp.StatusCode != 400 {
		t.Fatalf("bad since status=%d", resp.StatusCode)
	}
	resp, dismissed := a.requestJSON(t, http.MethodPost, "/api/v1/admin/sessions/unanswered/"+itoa(unansweredID)+":dismiss", nil, a.token)
	if resp.StatusCode != 200 || dismissed["dismissed"] != true {
		t.Fatalf("dismiss: %d %v", resp.StatusCode, dismissed)
	}

	// Visitor deletion removes visitor-a's session/messages; visitor-b survives.
	resp, deletion := a.requestJSON(t, http.MethodDelete, "/api/v1/admin/visitors/visitor-a", nil, a.token)
	if resp.StatusCode != 200 || deletion["success"] != true {
		t.Fatalf("delete visitor: %d %v", resp.StatusCode, deletion)
	}
	deletedCounts := deletion["deleted"].(map[string]any)
	if deletedCounts["sessions"].(float64) != 1 || deletedCounts["messages"].(float64) != 4 || deletedCounts["attachments"].(float64) != 0 {
		t.Fatalf("deletion counts: %v", deletion)
	}
	resp, _ = a.requestJSON(t, http.MethodDelete, "/api/v1/admin/visitors/visitor-a", nil, a.token)
	if resp.StatusCode != 404 {
		t.Fatalf("second deletion status=%d", resp.StatusCode)
	}
}

func TestPublicConfigEmbedWSLeadsMacrosAnalytics(t *testing.T) {
	var sdkCalls int
	hooks := Hooks{
		WidgetSDKBytes: func() ([]byte, error) {
			sdkCalls++
			return []byte("console.log('widget');\n"), nil
		},
		StaticAsset: func(name string) ([]byte, string, bool) {
			if name == "widget-demo.html" {
				return []byte("<html>demo</html>"), "text/html; charset=utf-8", true
			}
			return nil, "", false
		},
	}
	a := newTestAPI(t, hooks)
	a.register(t)
	agentID := a.createAgent(t, "Public Bot")["id"].(string)
	loc, _ := time.LoadLocation("Asia/Shanghai")
	localNow := time.Now().In(loc)
	startMinute := 0
	endMinute := 1
	if localNow.Hour() == 0 && localNow.Minute() < 2 {
		startMinute = 600
		endMinute = 601
	}
	pyDay := (int(localNow.Weekday()) + 6) % 7
	_, _ = a.requestJSON(t, http.MethodPut, "/api/v1/agent?agent_id="+agentID, map[string]any{
		"business_hours": map[string]any{
			"timezone": "Asia/Shanghai",
			"schedule": []any{map[string]any{"day": pyDay, "start": startMinute, "end": endMinute}},
		},
		"away_message":  "We are away",
		"ai_disclosure": "  AI disclosure  ",
		"prechat_mode":  "optional",
	}, a.token)

	resp, cfg := a.requestJSON(t, http.MethodGet, "/api/v1/config:public?agent_id="+agentID, nil, "")
	if resp.StatusCode != 200 || cfg["default_agent_id"] != agentID || cfg["online"] != false || cfg["away_message"] != "We are away" {
		t.Fatalf("public config: %d %v", resp.StatusCode, cfg)
	}
	if cfg["ai_disclosure"] != "AI disclosure" || cfg["prechat_mode"] != "optional" {
		t.Fatalf("public disclosure: %v", cfg)
	}

	resp, raw := a.request(t, http.MethodGet, "/api/v1/agents/"+agentID+"/embed.js", nil, "", map[string]string{
		"X-Forwarded-Host": "shop.example.com", "X-Forwarded-Proto": "https",
	})
	if resp.StatusCode != 200 || !strings.HasPrefix(string(raw), "window.__BASJOO_CONFIG__ = ") {
		t.Fatalf("embed: %d %s", resp.StatusCode, raw)
	}
	if resp.Header.Get("Cache-Control") != "public, max-age=300" || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/javascript") {
		t.Fatalf("embed headers: %v", resp.Header)
	}
	if !strings.Contains(string(raw), `"api_base":"https://shop.example.com"`) || !strings.HasSuffix(string(raw), "console.log('widget');\n") {
		t.Fatalf("embed body: %s", raw)
	}
	if sdkCalls != 1 {
		t.Fatalf("sdk calls=%d", sdkCalls)
	}
	resp, raw = a.request(t, http.MethodGet, "/api/v1/agents/does-not-exist/embed.js", nil, "", nil)
	if resp.StatusCode != 404 {
		t.Fatalf("missing agent embed status=%d %s", resp.StatusCode, raw)
	}

	// Static routes.
	resp, raw = a.request(t, http.MethodGet, "/health", nil, "", nil)
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"healthy"`) {
		t.Fatalf("health: %d %s", resp.StatusCode, raw)
	}
	resp, raw = a.request(t, http.MethodGet, "/widget-demo", nil, "", nil)
	if resp.StatusCode != 200 || string(raw) != "<html>demo</html>" {
		t.Fatalf("widget demo: %d %s", resp.StatusCode, raw)
	}

	// WebSocket missing token closes with 4001 after handshake.
	wsURL := "ws" + strings.TrimPrefix(a.http.URL, "http") + "/api/v1/ws/admin"
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial without token: %v", err)
	}
	_, _, readErr := conn.Read(context.Background())
	closeStatus := websocket.CloseStatus(readErr)
	if closeStatus != websocket.StatusCode(4001) {
		t.Fatalf("ws close status=%v err=%v", closeStatus, readErr)
	}
	conn.CloseNow()

	// Lead validation + creation + admin list/patch.
	resp, payload := a.requestJSON(t, http.MethodPost, "/api/v1/leads", map[string]any{
		"agent_id": agentID, "name": "Dana", "email": "not-an-email",
	}, "")
	if resp.StatusCode != 422 {
		t.Fatalf("bad lead email: %d %v", resp.StatusCode, payload)
	}
	resp, lead := a.requestJSON(t, http.MethodPost, "/api/v1/leads", map[string]any{
		"agent_id": agentID, "name": "Dana", "email": "dana@example.com", "message": "Call me",
	}, "")
	if resp.StatusCode != 201 || lead["email"] != "dana@example.com" {
		t.Fatalf("create lead: %d %v", resp.StatusCode, lead)
	}
	leadID := lead["id"].(string)
	resp, leads := a.requestJSON(t, http.MethodGet, "/api/v1/admin/leads?contacted=false", nil, a.token)
	if resp.StatusCode != 200 || leads["total"].(float64) != 1 || leads["uncontacted"].(float64) != 1 {
		t.Fatalf("list leads: %d %v", resp.StatusCode, leads)
	}
	resp, patchedLead := a.requestJSON(t, http.MethodPatch, "/api/v1/admin/leads/"+leadID, map[string]any{"contacted": true}, a.token)
	if resp.StatusCode != 200 || patchedLead["contacted"] != true || patchedLead["contacted_at"] == nil {
		t.Fatalf("patch lead: %d %v", resp.StatusCode, patchedLead)
	}
	resp, payload = a.requestJSON(t, http.MethodGet, "/api/v1/admin/leads/does-not-exist", nil, a.token)
	if resp.StatusCode != 404 || payload["detail"] != "Lead not found" {
		t.Fatalf("missing lead: %d %v", resp.StatusCode, payload)
	}

	// Reply macros CRUD and caps.
	resp, payload = a.requestJSON(t, http.MethodPost, "/api/v1/admin/macros", map[string]any{
		"name": strings.Repeat("n", 201), "body": "hello",
	}, a.token)
	if resp.StatusCode != 422 {
		t.Fatalf("macro name cap: %d %v", resp.StatusCode, payload)
	}
	resp, macro := a.requestJSON(t, http.MethodPost, "/api/v1/admin/macros", map[string]any{
		"name": "Refund", "body": "We refund within 30 days.",
	}, a.token)
	if resp.StatusCode != 201 || macro["name"] != "Refund" {
		t.Fatalf("create macro: %d %v", resp.StatusCode, macro)
	}
	macroID := macro["id"].(string)
	resp, macros := a.requestJSON(t, http.MethodGet, "/api/v1/admin/macros", nil, a.token)
	if resp.StatusCode != 200 || macros["total"].(float64) != 1 {
		t.Fatalf("list macros: %d %v", resp.StatusCode, macros)
	}
	resp, macro = a.requestJSON(t, http.MethodPatch, "/api/v1/admin/macros/"+macroID, map[string]any{"body": "Updated"}, a.token)
	if resp.StatusCode != 200 || macro["body"] != "Updated" || macro["name"] != "Refund" {
		t.Fatalf("patch macro: %d %v", resp.StatusCode, macro)
	}
	resp, deletedMacro := a.requestJSON(t, http.MethodDelete, "/api/v1/admin/macros/"+macroID, nil, a.token)
	if resp.StatusCode != 200 || deletedMacro["success"] != true {
		t.Fatalf("delete macro: %d %v", resp.StatusCode, deletedMacro)
	}
	resp, _ = a.requestJSON(t, http.MethodDelete, "/api/v1/admin/macros/"+macroID, nil, a.token)
	if resp.StatusCode != 404 {
		t.Fatalf("missing macro delete status=%d", resp.StatusCode)
	}

	// Analytics/overview/CSV with seeded activity.
	now := time.Now().UTC()
	if _, err := a.db.Exec(`INSERT INTO chat_sessions (id, agent_id, session_id, visitor_id, status, mode, created_at, updated_at)
		VALUES ('ana1', ?, 'ana_pub', 'v1', 'resolved', 'ai', ?, ?)`, agentID, formatDBTime(now.Add(-time.Hour)), formatDBTime(now.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`INSERT INTO chat_messages (session_id, role, content, confidence, is_unanswered, created_at)
		VALUES ('ana1', 'assistant', 'Answer', 0.8, 0, ?)`, formatDBTime(now.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	resp, analytics := a.requestJSON(t, http.MethodGet, "/api/v1/admin/analytics?range=7d&agent_id="+agentID, nil, a.token)
	if resp.StatusCode != 200 || analytics["metrics"] == nil || analytics["funnel"] == nil {
		t.Fatalf("analytics: %d %v", resp.StatusCode, analytics)
	}
	if len(analytics["metrics"].(map[string]any)) != 9 || len(analytics["window"].(map[string]any)) != 4 {
		t.Fatalf("analytics shape: %v", analytics)
	}
	resp, overview := a.requestJSON(t, http.MethodGet, "/api/v1/admin/stats/overview?range=7d&agent_id="+agentID, nil, a.token)
	if resp.StatusCode != 200 || overview["window"].(map[string]any)["label"] != "vs 前 7 天" {
		t.Fatalf("overview: %d %v", resp.StatusCode, overview)
	}
	tiles := overview["tiles"].(map[string]any)
	if len(tiles) != 9 {
		t.Fatalf("tile count: %v", tiles)
	}
	if _, ok := tiles["negative_feedback"]; !ok {
		t.Fatalf("missing negative_feedback tile: %v", tiles)
	}
	if _, ok := tiles["widget_opens"]; ok {
		t.Fatalf("overview should not carry widget_opens: %v", tiles)
	}
	resp, raw = a.request(t, http.MethodGet, "/api/v1/admin/stats/export.csv?range=7d&agent_id="+agentID, nil, a.token, nil)
	if resp.StatusCode != 200 || !bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")) {
		t.Fatalf("csv: %d %s", resp.StatusCode, raw)
	}
	if resp.Header.Get("X-Analytics-Window-Days") != "7" {
		t.Fatalf("csv headers: %v", resp.Header)
	}
	reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
	records, err := reader.ReadAll()
	if err != nil || len(records) != 8 || len(records[0]) != 8 {
		t.Fatalf("csv records: %v err=%v", records, err)
	}
}
