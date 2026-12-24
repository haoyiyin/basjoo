package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/db"
	"github.com/haoyiyin/basjoo/internal/kb"
	"github.com/haoyiyin/basjoo/internal/ops"
	"github.com/haoyiyin/basjoo/internal/vector"
)

func openSchedulerDB(t *testing.T) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "scheduler.db")
	database, err := db.Open(path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	ctx := context.Background()
	if err := db.RunMigrations(ctx, database); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	if _, err := database.Exec(
		`INSERT INTO workspaces (id, name, owner_email, example_seed_state) VALUES (1, 'W', 'w@example.com', 'pending')`,
	); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}
	return database
}

func schedulerEmbed(dim int) kb.EmbedFunc {
	return func(ctx context.Context, texts []string, model, baseURL, apiKey string) ([][]float32, error) {
		out := make([][]float32, len(texts))
		for i := range texts {
			vec := make([]float32, dim)
			vec[0] = 1
			out[i] = vec
		}
		return out, nil
	}
}

func insertSchedulerKB(t *testing.T, database *sql.DB, kbID string, workspaceID int64) {
	t.Helper()
	if _, err := database.Exec(
		`INSERT INTO knowledge_bases
		 (id, workspace_id, name, embedding_provider, embedding_model, embedding_dimension,
		  embedding_batch_size, chunk_size, chunk_overlap, qdrant_collection, status)
		 VALUES (?, ?, ?, 'local', 'test-model', 4, 4, 512, 64, ?, 'active')`,
		kbID, workspaceID, "KB "+kbID, vector.KBCollectionName(kbID),
	); err != nil {
		t.Fatalf("insert kb: %v", err)
	}
}

func insertSchedulerAgent(t *testing.T, database *sql.DB, id string, workspaceID int64, kbID *string, autoFetch, active bool) {
	t.Helper()
	if _, err := database.Exec(
		`INSERT INTO agents (id, workspace_id, name, kb_id, enable_auto_fetch, is_active, url_fetch_interval_days)
		 VALUES (?, ?, ?, ?, ?, ?, 7)`,
		id, workspaceID, "Agent "+id, kbID, autoFetch, active,
	); err != nil {
		t.Fatalf("insert agent %s: %v", id, err)
	}
}

func strPtr(v string) *string { return &v }

func insertAttachmentFile(t *testing.T, root, sessionID string) string {
	t.Helper()
	dir := filepath.Join(root, sessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "att_"+sessionID+".txt")
	if err := os.WriteFile(path, []byte("attachment"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestManagerStartStopIdempotent(t *testing.T) {
	database := openSchedulerDB(t)
	cfg := &config.Config{ChatAttachmentsRoot: t.TempDir(), UploadsRoot: t.TempDir()}
	manager := NewManager(Deps{
		DB:       database,
		Cfg:      cfg,
		TaskLock: crawler.NewTaskLock(),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	manager.Start(ctx)
	manager.Start(ctx)
	if !manager.running {
		t.Fatal("manager should be marked running")
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	manager.Stop(stopCtx)
	if manager.running {
		t.Fatal("manager should not be running after Stop")
	}
	// A second stop is idempotent.
	manager.Stop(stopCtx)
}

func TestURLFetchScheduler(t *testing.T) {
	database := openSchedulerDB(t)
	cfg := &config.Config{
		CrawlerMode:           "native",
		SSRFProtectionEnabled: false,
		ScrapingTimeoutSeconds: 5,
		UploadsRoot:           t.TempDir(),
		ChatAttachmentsRoot:   t.TempDir(),
	}

	var mu sync.Mutex
	counts := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		counts[r.URL.Path]++
		mu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><head><title>Scheduler Page</title></head><body><article>
			<h1>Scheduler Page</h1>
			<p>This page exists so the URL fetch scheduler can fetch and index real content into the knowledge base.</p>
			<p>It contains a second substantial paragraph so the readability extraction treats it as an article.</p>
		</article></body></html>`)
	}))
	defer server.Close()

	addr := server.Listener.Addr().String()
	httpClient := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "tcp", addr)
		},
	}}
	crawlerClient := crawler.NewCrawler(cfg, httpClient)
	vec := vector.NewSQLiteStore(database)
	proc := kb.NewDocumentProcessor(database, vec, cfg, nil)
	proc.EmbedFn = schedulerEmbed(4)
	lock := crawler.NewTaskLock()
	urlService := kb.NewURLService(database, vec, proc, crawlerClient, lock, cfg)

	now := time.Now().UTC()
	fixedNow := func() time.Time { return now }
	s := NewURLFetchScheduler(Deps{
		DB:         database,
		Cfg:        cfg,
		URLService: urlService,
		TaskLock:   lock,
		Now:        fixedNow,
	})

	insertSchedulerKB(t, database, "kb1", 1)
	insertSchedulerAgent(t, database, "agt_active", 1, strPtr("kb1"), true, true)
	insertSchedulerKB(t, database, "kb2", 1)
	insertSchedulerAgent(t, database, "agt_paused", 1, strPtr("kb2"), true, false)
	insertSchedulerKB(t, database, "kb3", 1)
	insertSchedulerAgent(t, database, "agt_deleted", 1, strPtr("kb3"), true, true)
	if _, err := database.Exec(`UPDATE agents SET deleted_at = ?, purge_after = ? WHERE id = 'agt_deleted'`,
		formatSQLTime(now.Add(-24*time.Hour)), formatSQLTime(now.Add(6*24*time.Hour))); err != nil {
		t.Fatal(err)
	}

	insertURL := func(kbID, path, status string, lastFetch any) int64 {
		t.Helper()
		raw := "http://example.com" + path
		result, err := database.Exec(
			`INSERT INTO url_sources (kb_id, url, normalized_url, status, last_fetch_at, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			kbID, raw, raw, status, lastFetch, formatSQLTime(now), formatSQLTime(now))
		if err != nil {
			t.Fatalf("insert url: %v", err)
		}
		id, _ := result.LastInsertId()
		return id
	}

	// Catch-all: pending URL with NULL last_fetch_at is fetched even though the
	// bound agent's auto-fetch is irrelevant to this path.
	pendingID := insertURL("kb1", "/pending", "pending", nil)
	if err := s.FetchNeverFetchedURLs(context.Background()); err != nil {
		t.Fatalf("FetchNeverFetchedURLs: %v", err)
	}
	mu.Lock()
	pendingHits := counts["/pending"]
	mu.Unlock()
	if pendingHits == 0 {
		t.Fatal("catch-all did not fetch the pending URL")
	}
	var status string
	var lastFetch sql.NullString
	if err := database.QueryRow(`SELECT status, last_fetch_at FROM url_sources WHERE id = ?`, pendingID).Scan(&status, &lastFetch); err != nil {
		t.Fatal(err)
	}
	if status != "success" || !lastFetch.Valid {
		t.Fatalf("pending url after catch-all: status=%q last_fetch=%v", status, lastFetch)
	}
	var docStatus string
	if err := database.QueryRow(`SELECT status FROM kb_documents WHERE kb_id = 'kb1' AND filename = ?`, kb.URLDocumentFilename(pendingID)).Scan(&docStatus); err != nil {
		t.Fatal(err)
	}
	if docStatus != "ready" {
		t.Fatalf("pending url document status = %q, want ready", docStatus)
	}
	if lock.HasAnyActiveTask("kb1") {
		t.Fatal("catch-all leaked the task lock")
	}

	// Periodic path: old success row in the agent KB is refetched, recent row
	// is not, and paused/deleted agents are skipped.
	oldID := insertURL("kb1", "/old", "success", formatSQLTime(now.Add(-8*24*time.Hour)))
	recentID := insertURL("kb1", "/recent", "success", formatSQLTime(now.Add(-1*time.Hour)))
	insertURL("kb2", "/paused", "success", formatSQLTime(now.Add(-8*24*time.Hour)))
	insertURL("kb3", "/deleted", "success", formatSQLTime(now.Add(-8*24*time.Hour)))
	insertURL("kb1", "/failed", "failed", formatSQLTime(now.Add(-8*24*time.Hour)))

	mu.Lock()
	counts = map[string]int{}
	mu.Unlock()
	if err := s.CheckAndFetchURLs(context.Background()); err != nil {
		t.Fatalf("CheckAndFetchURLs: %v", err)
	}

	mu.Lock()
	gotCounts := map[string]int{}
	for k, v := range counts {
		gotCounts[k] = v
	}
	mu.Unlock()
	if gotCounts["/old"] != 1 {
		t.Fatalf("/old hits = %d, want 1 (all=%v)", gotCounts["/old"], gotCounts)
	}
	for _, skipped := range []string{"/recent", "/paused", "/deleted", "/failed"} {
		if gotCounts[skipped] != 0 {
			t.Fatalf("%s hits = %d, want 0 (all=%v)", skipped, gotCounts[skipped], gotCounts)
		}
	}
	// Recent row stays untouched; old row's last_fetch_at moved forward.
	var recentLast modelsNullFlex
	if err := database.QueryRow(`SELECT last_fetch_at FROM url_sources WHERE id = ?`, recentID).Scan(&recentLast); err != nil {
		t.Fatal(err)
	}
	if !recentLast.Valid || !recentLast.Time.Equal(now.Add(-1*time.Hour).Truncate(time.Microsecond)) {
		t.Fatalf("recent last_fetch_at changed: %+v", recentLast)
	}
	var oldLast modelsNullFlex
	if err := database.QueryRow(`SELECT last_fetch_at FROM url_sources WHERE id = ?`, oldID).Scan(&oldLast); err != nil {
		t.Fatal(err)
	}
	if !oldLast.Valid || !oldLast.Time.After(now.Add(-7*24*time.Hour)) {
		t.Fatalf("old last_fetch_at was not refreshed: %+v", oldLast)
	}
}

// modelsNullFlex is a tiny scan helper for tests without importing models in
// every assertion.
type modelsNullFlex struct {
	Time  time.Time
	Valid bool
}

func (n *modelsNullFlex) Scan(src any) error {
	var raw sql.NullString
	if err := raw.Scan(src); err != nil {
		return err
	}
	if !raw.Valid || raw.String == "" {
		n.Valid = false
		return nil
	}
	var parsed time.Time
	var err error
	for _, layout := range []string{
		time.RFC3339Nano, time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
	} {
		parsed, err = time.Parse(layout, raw.String)
		if err == nil {
			break
		}
	}
	if err != nil {
		return err
	}
	n.Time = parsed
	n.Valid = true
	return nil
}

func TestHistoryCleanupScheduler(t *testing.T) {
	database := openSchedulerDB(t)
	root := t.TempDir()
	now := time.Now().UTC()
	insertSchedulerAgent(t, database, "agt1", 1, nil, false, true)
	if _, err := database.Exec(`UPDATE agents SET history_days = 30 WHERE id = 'agt1'`); err != nil {
		t.Fatal(err)
	}

	insertSession := func(id string, updated time.Time) {
		t.Helper()
		if _, err := database.Exec(
			`INSERT INTO chat_sessions (id, agent_id, session_id, status, created_at, updated_at)
			 VALUES (?, 'agt1', ?, 'closed', ?, ?)`,
			id, "pub_"+id, formatSQLTime(updated), formatSQLTime(updated)); err != nil {
			t.Fatalf("insert session %s: %v", id, err)
		}
	}
	insertSession("s_old", now.Add(-40*24*time.Hour))
	insertSession("s_recent", now.Add(-2*24*time.Hour))
	for _, id := range []string{"s_old", "s_recent"} {
		if _, err := database.Exec(
			`INSERT INTO chat_messages (session_id, role, content, created_at) VALUES (?, 'user', 'hi', ?)`,
			id, formatSQLTime(now)); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Exec(
			`INSERT INTO chat_attachments (id, session_id, kind, filename, size_bytes, status, created_at)
			 VALUES (?, ?, 'document', 'a.txt', 5, 'parsed', ?)`,
			"att_"+id, id, formatSQLTime(now)); err != nil {
			t.Fatal(err)
		}
	}
	oldFile := insertAttachmentFile(t, root, "s_old")
	recentFile := insertAttachmentFile(t, root, "s_recent")

	s := NewHistoryCleanupScheduler(Deps{
		DB:         database,
		UploadRoot: root,
		Now:        func() time.Time { return now },
	})
	deleted, err := s.CleanupExpiredSessions(context.Background())
	if err != nil {
		t.Fatalf("CleanupExpiredSessions: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted = %d, want 1", deleted)
	}
	var sessions, messages, attachments int
	_ = database.QueryRow(`SELECT COUNT(*) FROM chat_sessions WHERE id = 's_old'`).Scan(&sessions)
	_ = database.QueryRow(`SELECT COUNT(*) FROM chat_messages WHERE session_id = 's_old'`).Scan(&messages)
	_ = database.QueryRow(`SELECT COUNT(*) FROM chat_attachments WHERE session_id = 's_old'`).Scan(&attachments)
	if sessions != 0 || messages != 0 || attachments != 0 {
		t.Fatalf("expired rows remain: sessions=%d messages=%d attachments=%d", sessions, messages, attachments)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expired attachment file still exists: %v", err)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM chat_sessions WHERE id = 's_recent'`).Scan(&sessions); err != nil || sessions != 1 {
		t.Fatalf("recent session count = %d, err=%v", sessions, err)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM chat_messages WHERE session_id = 's_recent'`).Scan(&messages); err != nil || messages != 1 {
		t.Fatalf("recent message count = %d, err=%v", messages, err)
	}
	if _, err := os.Stat(recentFile); err != nil {
		t.Fatalf("recent attachment file missing: %v", err)
	}
}

func TestSessionAutoCloseScheduler(t *testing.T) {
	database := openSchedulerDB(t)
	now := time.Now().UTC()
	insertSchedulerAgent(t, database, "agt1", 1, nil, false, true)
	if _, err := database.Exec(`UPDATE agents SET webhook_url = 'https://example.com/hook' WHERE id = 'agt1'`); err != nil {
		t.Fatal(err)
	}

	insertSession := func(id, status string, created time.Time) {
		t.Helper()
		if _, err := database.Exec(
			`INSERT INTO chat_sessions (id, agent_id, session_id, status, created_at, updated_at)
			 VALUES (?, 'agt1', ?, ?, ?, ?)`,
			id, "pub_"+id, status, formatSQLTime(created), formatSQLTime(created)); err != nil {
			t.Fatalf("insert session %s: %v", id, err)
		}
	}
	insertSession("s_old", "active", now.Add(-2*time.Hour))
	insertSession("s_recent", "active", now.Add(-5*time.Minute))
	insertSession("s_no_msg", "taken_over", now.Add(-2*time.Hour))
	insertSession("s_closed", "closed", now.Add(-5*time.Hour))
	if _, err := database.Exec(
		`INSERT INTO chat_messages (session_id, role, content, created_at) VALUES ('s_old', 'user', 'old', ?)`,
		formatSQLTime(now.Add(-2*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(
		`INSERT INTO chat_messages (session_id, role, content, created_at) VALUES ('s_recent', 'user', 'new', ?)`,
		formatSQLTime(now.Add(-5*time.Minute))); err != nil {
		t.Fatal(err)
	}

	s := NewSessionAutoCloseScheduler(Deps{DB: database, Now: func() time.Time { return now }})
	closed, err := s.CloseInactiveSessions(context.Background())
	if err != nil {
		t.Fatalf("CloseInactiveSessions: %v", err)
	}
	if closed != 2 {
		t.Fatalf("closed = %d, want 2", closed)
	}
	for id, want := range map[string]string{
		"s_old": "closed", "s_recent": "active", "s_no_msg": "closed", "s_closed": "closed",
	} {
		var status string
		if err := database.QueryRow(`SELECT status FROM chat_sessions WHERE id = ?`, id).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != want {
			t.Fatalf("%s status = %q, want %q", id, status, want)
		}
	}
	var webhookCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM webhook_deliveries WHERE event = 'session.closed'`).Scan(&webhookCount); err != nil {
		t.Fatal(err)
	}
	if webhookCount != 2 {
		t.Fatalf("session.closed webhook count = %d, want 2", webhookCount)
	}
	var payload string
	if err := database.QueryRow(`SELECT payload FROM webhook_deliveries LIMIT 1`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload, "inactivity_timeout") {
		t.Fatalf("webhook payload missing reason: %s", payload)
	}
}

func TestAgentPurgeScheduler(t *testing.T) {
	database := openSchedulerDB(t)
	root := t.TempDir()
	now := time.Now().UTC()
	insertSchedulerKB(t, database, "kb1", 1)
	insertSchedulerAgent(t, database, "agt_active", 1, strPtr("kb1"), false, true)
	insertSchedulerAgent(t, database, "agt_recent", 1, nil, false, false)
	insertSchedulerAgent(t, database, "agt_expired", 1, nil, false, false)
	if _, err := database.Exec(`INSERT INTO url_sources (kb_id, url, normalized_url, status) VALUES ('kb1', 'https://example.com', 'https://example.com', 'success')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(
		`UPDATE agents SET deleted_at = ?, purge_after = ? WHERE id = 'agt_recent'`,
		formatSQLTime(now.Add(-24*time.Hour)), formatSQLTime(now.Add(6*24*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(
		`UPDATE agents SET deleted_at = ?, purge_after = ? WHERE id = 'agt_expired'`,
		formatSQLTime(now.Add(-8*24*time.Hour)), formatSQLTime(now.Add(-1*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(
		`INSERT INTO admin_users (id, email, hashed_password, name, role, workspace_id) VALUES (1, 'a@example.com', 'x', 'A', 'admin', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO reply_macros (id, workspace_id, name, body) VALUES ('macro1', 1, 'Hi', 'Hello')`); err != nil {
		t.Fatal(err)
	}

	for _, agentID := range []string{"agt_active", "agt_recent", "agt_expired"} {
		sessionID := "sess_" + agentID
		if _, err := database.Exec(
			`INSERT INTO chat_sessions (id, agent_id, session_id, status) VALUES (?, ?, ?, 'active')`,
			sessionID, agentID, "pub_"+agentID); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Exec(
			`INSERT INTO chat_messages (session_id, role, content) VALUES (?, 'user', 'hi')`, sessionID); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Exec(
			`INSERT INTO chat_attachments (id, session_id, kind, filename, size_bytes, status)
			 VALUES (?, ?, 'document', 'a.txt', 1, 'parsed')`, "att_"+agentID, sessionID); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Exec(
			`INSERT INTO leads (id, agent_id, email, source) VALUES (?, ?, 'l@example.com', 'prechat')`,
			"lead_"+agentID, agentID); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Exec(
			`INSERT INTO procedures (id, agent_id, name, steps) VALUES (?, ?, 'P', '[]')`,
			"proc_"+agentID, agentID); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Exec(
			`INSERT INTO agent_members (agent_id, admin_user_id, role) VALUES (?, 1, 'admin')`, agentID); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Exec(
			`INSERT INTO webhooks (id, agent_id, url, events) VALUES (?, ?, 'https://example.com/hook', '[]')`,
			"wh_"+agentID, agentID); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Exec(
			`INSERT INTO webhook_deliveries (id, agent_id, event, payload, status)
			 VALUES (?, ?, 'message.created', '{}', 'pending')`, "wd_"+agentID, agentID); err != nil {
			t.Fatal(err)
		}
	}
	expiredFile := insertAttachmentFile(t, root, "sess_agt_expired")
	activeFile := insertAttachmentFile(t, root, "sess_agt_active")

	s := NewAgentPurgeScheduler(Deps{
		DB:         database,
		UploadRoot: root,
		Now:        func() time.Time { return now },
	})
	purged, err := s.PurgeExpiredAgents(context.Background())
	if err != nil {
		t.Fatalf("PurgeExpiredAgents: %v", err)
	}
	if purged != 1 {
		t.Fatalf("purged = %d, want 1", purged)
	}
	var agentCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM agents WHERE id = 'agt_expired'`).Scan(&agentCount); err != nil || agentCount != 0 {
		t.Fatalf("expired agent remains count=%d err=%v", agentCount, err)
	}
	for _, query := range []string{
		`SELECT COUNT(*) FROM chat_sessions WHERE agent_id = 'agt_expired'`,
		`SELECT COUNT(*) FROM chat_messages WHERE session_id = 'sess_agt_expired'`,
		`SELECT COUNT(*) FROM chat_attachments WHERE session_id = 'sess_agt_expired'`,
		`SELECT COUNT(*) FROM leads WHERE agent_id = 'agt_expired'`,
		`SELECT COUNT(*) FROM procedures WHERE agent_id = 'agt_expired'`,
		`SELECT COUNT(*) FROM agent_members WHERE agent_id = 'agt_expired'`,
		`SELECT COUNT(*) FROM webhooks WHERE agent_id = 'agt_expired'`,
		`SELECT COUNT(*) FROM webhook_deliveries WHERE agent_id = 'agt_expired'`,
	} {
		var count int
		if err := database.QueryRow(query).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("expired child row remains (%s): %d", query, count)
		}
	}
	if _, err := os.Stat(expiredFile); !os.IsNotExist(err) {
		t.Fatalf("expired attachment file still exists: %v", err)
	}

	// Everything belonging to the other agents, the shared KB and the workspace
	// macro must stay intact.
	var count int
	for _, id := range []string{"agt_active", "agt_recent"} {
		if err := database.QueryRow(`SELECT COUNT(*) FROM agents WHERE id = ?`, id).Scan(&agentCount); err != nil || agentCount != 1 {
			t.Fatalf("agent %s count=%d err=%v", id, agentCount, err)
		}
		if err := database.QueryRow(`SELECT COUNT(*) FROM leads WHERE agent_id = ?`, id).Scan(&count); err != nil || count != 1 {
			t.Fatalf("agent %s leads=%d err=%v", id, count, err)
		}
		if err := database.QueryRow(`SELECT COUNT(*) FROM procedures WHERE agent_id = ?`, id).Scan(&count); err != nil || count != 1 {
			t.Fatalf("agent %s procedures=%d err=%v", id, count, err)
		}
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM knowledge_bases WHERE id = 'kb1'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("shared KB count=%d err=%v", count, err)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM url_sources WHERE kb_id = 'kb1'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("shared KB url count=%d err=%v", count, err)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM reply_macros WHERE id = 'macro1'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("workspace macro count=%d err=%v", count, err)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM chat_sessions WHERE id = 'sess_agt_active'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("active session count=%d err=%v", count, err)
	}
	if _, err := os.Stat(activeFile); err != nil {
		t.Fatalf("active attachment file missing: %v", err)
	}
}

func TestWebhookDeliveryScheduler(t *testing.T) {
	database := openSchedulerDB(t)
	received := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		select {
		case received <- payload:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	insertSchedulerAgent(t, database, "agt1", 1, nil, false, true)
	if _, err := database.Exec(`UPDATE agents SET webhook_url = ? WHERE id = 'agt1'`, server.URL); err != nil {
		t.Fatal(err)
	}
	if err := ops.EnqueueWebhookForAgentID(context.Background(), database, "agt1", "message.created", map[string]any{
		"session_id": "sess_1", "message_id": 42,
	}); err != nil {
		t.Fatal(err)
	}

	s := NewWebhookDeliveryScheduler(Deps{
		DB:         database,
		HTTPClient: server.Client(),
		Now:        func() time.Time { return time.Now().UTC() },
	})
	stats, err := s.DeliverPendingWebhooks(context.Background())
	if err != nil {
		t.Fatalf("DeliverPendingWebhooks: %v", err)
	}
	if stats.Delivered != 1 {
		t.Fatalf("stats = %+v, want delivered=1", stats)
	}
	select {
	case payload := <-received:
		if payload["event"] != "message.created" {
			t.Fatalf("payload event = %v", payload["event"])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("webhook server did not receive the delivery")
	}
	var status string
	var deliveredAt sql.NullString
	if err := database.QueryRow(`SELECT status, delivered_at FROM webhook_deliveries WHERE agent_id = 'agt1'`).Scan(&status, &deliveredAt); err != nil {
		t.Fatal(err)
	}
	if status != "delivered" || !deliveredAt.Valid {
		t.Fatalf("delivery status=%q delivered_at=%v", status, deliveredAt)
	}
}

func TestDocumentProcessingScheduler(t *testing.T) {
	database := openSchedulerDB(t)
	cfg := &config.Config{UploadsRoot: t.TempDir(), ChatAttachmentsRoot: t.TempDir()}
	insertSchedulerKB(t, database, "kb1", 1)
	vec := vector.NewSQLiteStore(database)
	proc := kb.NewDocumentProcessor(database, vec, cfg, nil)
	proc.EmbedFn = schedulerEmbed(4)

	dir := t.TempDir()
	path := filepath.Join(dir, "notes.txt")
	text := strings.Repeat("Scheduler document processing content with enough words to create a chunk. ", 5)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(
		`INSERT INTO kb_documents
		 (id, kb_id, filename, file_type, status, processing_stage, file_size, storage_path, created_at)
		 VALUES ('doc1', 'kb1', 'notes.txt', 'txt', 'pending', 'uploaded', ?, ?, ?)`,
		len(text), path, formatSQLTime(time.Now().UTC())); err != nil {
		t.Fatal(err)
	}

	s := NewDocumentProcessingScheduler(Deps{DB: database, Cfg: cfg, DocProc: proc})
	processed, err := s.ProcessPendingDocuments(context.Background())
	if err != nil {
		t.Fatalf("ProcessPendingDocuments: %v", err)
	}
	if processed != 1 {
		t.Fatalf("processed = %d, want 1", processed)
	}
	var status, stage string
	var chunkCount int
	if err := database.QueryRow(`SELECT status, processing_stage, chunk_count FROM kb_documents WHERE id = 'doc1'`).Scan(&status, &stage, &chunkCount); err != nil {
		t.Fatal(err)
	}
	if status != "ready" || stage != "done" || chunkCount < 1 {
		t.Fatalf("doc after tick: status=%q stage=%q chunks=%d", status, stage, chunkCount)
	}
	var storedChunks int
	if err := database.QueryRow(`SELECT COUNT(*) FROM kb_chunks WHERE doc_id = 'doc1'`).Scan(&storedChunks); err != nil {
		t.Fatal(err)
	}
	if storedChunks != chunkCount {
		t.Fatalf("stored chunks=%d want %d", storedChunks, chunkCount)
	}
}

func TestOutcomeClassifierScheduler(t *testing.T) {
	database := openSchedulerDB(t)
	now := time.Now().UTC()
	insertSchedulerAgent(t, database, "agt1", 1, nil, false, true)
	old := formatSQLTime(now.Add(-2 * time.Hour))
	if _, err := database.Exec(
		`INSERT INTO chat_sessions (id, agent_id, session_id, status, mode, updated_at, created_at)
		 VALUES ('s1', 'agt1', 'pub1', 'closed', 'ai', ?, ?)`, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(
		`INSERT INTO chat_sessions (id, agent_id, session_id, status, mode, updated_at, created_at)
		 VALUES ('s2', 'agt1', 'pub2', 'active', 'ai', ?, ?)`, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(
		`INSERT INTO chat_messages (session_id, role, content, is_unanswered, created_at)
		 VALUES ('s1', 'user', 'How do I reset my password?', 0, ?)`, old); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(
		`INSERT INTO chat_messages (session_id, role, content, is_unanswered, created_at)
		 VALUES ('s1', 'assistant', 'Use the reset form.', 0, ?)`, old); err != nil {
		t.Fatal(err)
	}

	s := NewOutcomeClassifierScheduler(Deps{DB: database, Now: func() time.Time { return now }})
	classified, err := s.ClassifyPendingSessions(context.Background())
	if err != nil {
		t.Fatalf("ClassifyPendingSessions: %v", err)
	}
	if classified != 1 {
		t.Fatalf("classified = %d, want 1", classified)
	}
	var outcome, topic sql.NullString
	if err := database.QueryRow(`SELECT outcome, topic FROM chat_sessions WHERE id = 's1'`).Scan(&outcome, &topic); err != nil {
		t.Fatal(err)
	}
	if !outcome.Valid || outcome.String != "resolved" {
		t.Fatalf("outcome = %v, want resolved", outcome)
	}
	if !topic.Valid || topic.String != "How do I reset my password?" {
		t.Fatalf("topic = %v", topic)
	}
	var activeOutcome sql.NullString
	if err := database.QueryRow(`SELECT outcome FROM chat_sessions WHERE id = 's2'`).Scan(&activeOutcome); err != nil {
		t.Fatal(err)
	}
	if activeOutcome.Valid {
		t.Fatalf("active session should not be classified: %v", activeOutcome)
	}
}

var _ = atomic.Int32{}
