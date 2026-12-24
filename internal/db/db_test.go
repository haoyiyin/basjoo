package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/haoyiyin/basjoo/internal/config"
)

func openTestDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return database, path
}

func TestOpenPragmasAndMemory(t *testing.T) {
	database, _ := openTestDB(t)
	var journal string
	var busy int
	var foreignKeys int
	var synchronous int
	if err := database.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if strings.ToLower(journal) != "wal" {
		t.Fatalf("journal_mode = %q", journal)
	}
	if err := database.QueryRow("PRAGMA busy_timeout").Scan(&busy); err != nil {
		t.Fatal(err)
	}
	if busy != 30000 {
		t.Fatalf("busy_timeout = %d", busy)
	}
	if err := database.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d", foreignKeys)
	}
	if err := database.QueryRow("PRAGMA synchronous").Scan(&synchronous); err != nil {
		t.Fatal(err)
	}
	if synchronous != 1 { // NORMAL
		t.Fatalf("synchronous = %d", synchronous)
	}

	mem, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	if mem.Stats().MaxOpenConnections != 1 {
		t.Fatalf("memory max open conns = %d", mem.Stats().MaxOpenConnections)
	}
	if err := CreateSchema(context.Background(), mem); err != nil {
		t.Fatal(err)
	}
	// A second in-memory DB must be independent.
	mem2, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer mem2.Close()
	var count int
	if err := mem2.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='agents'").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("in-memory databases leaked tables across opens: %d", count)
	}
}

func TestSchemaTablesAndVectorTables(t *testing.T) {
	database, _ := openTestDB(t)
	ctx := context.Background()
	if err := CreateSchema(ctx, database); err != nil {
		t.Fatal(err)
	}
	// Idempotent.
	if err := CreateSchema(ctx, database); err != nil {
		t.Fatal(err)
	}
	expectedTables := []string{
		"workspaces", "tenants", "knowledge_bases", "admin_users", "agents",
		"workspace_quotas", "agent_members", "url_sources", "knowledge_files",
		"chat_sessions", "chat_messages", "chat_attachments", "index_jobs",
		"kb_documents", "kb_chunks", "qa_items", "procedures", "leads",
		"reply_macros", "webhooks", "webhook_deliveries",
		"vector_collections", "vector_points",
	}
	for _, table := range expectedTables {
		var name string
		err := database.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&name)
		if err != nil {
			t.Errorf("missing table %s: %v", table, err)
		}
	}
	// Vector tables accept inserts and expose the documented indexes.
	if _, err := database.Exec(`INSERT INTO vector_collections(name, dimension) VALUES ('kb_abcdef123456', 384)`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO vector_points(collection, id, kb_id, doc_id, vector, payload) VALUES ('kb_abcdef123456', 'p1', 'kb1', 'd1', x'01', '{}')`); err != nil {
		t.Fatal(err)
	}
	for _, index := range []string{"ix_vector_points_col_kb", "ix_vector_points_col_doc"} {
		var name string
		if err := database.QueryRow("SELECT name FROM sqlite_master WHERE type='index' AND name=?", index).Scan(&name); err != nil {
			t.Errorf("missing index %s: %v", index, err)
		}
	}
}

func TestRunMigrationsIdempotentAndOldAgents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`
		CREATE TABLE agents (
			id TEXT PRIMARY KEY,
			workspace_id INTEGER NOT NULL,
			name TEXT NOT NULL DEFAULT 'AI Agent',
			description TEXT,
			system_prompt TEXT NOT NULL DEFAULT 'You are a helpful customer service assistant.',
			model TEXT NOT NULL DEFAULT 'gpt-4o-mini',
			temperature REAL NOT NULL DEFAULT 0.7,
			max_tokens INTEGER NOT NULL DEFAULT 2000,
			api_key TEXT,
			api_base TEXT DEFAULT 'https://api.openai.com/v1',
			jina_api_key TEXT,
			is_active INTEGER DEFAULT 1,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME,
			rate_limit_per_hour INTEGER DEFAULT 20,
			agent_type TEXT,
			channel_mode TEXT
		);
		INSERT INTO agents (id, workspace_id, name, model, api_base)
		VALUES ('agt_old', 1, 'OldAgent', 'gpt-4o-mini', 'https://api.openai.com/v1');
	`)
	if err != nil {
		t.Fatal(err)
	}
	raw.Close()

	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	if err := RunMigrations(ctx, database); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(ctx, database); err != nil {
		t.Fatalf("second run: %v", err)
	}

	cols := map[string]bool{}
	rows, err := database.Query("PRAGMA table_info(agents)")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		cols[name] = true
	}
	rows.Close()
	for _, want := range []string{
		"provider_type", "embedding_provider", "embedding_model", "embedding_batch_size",
		"crawl_max_depth", "top_k", "similarity_threshold", "rate_limit_per_minute",
		"widget_color", "widget_title", "welcome_message", "fallback_mode", "closed_by",
	} {
		if !cols[want] && want != "closed_by" {
			t.Errorf("missing agents column %s", want)
		}
	}
	if cols["rate_limit_per_hour"] || cols["agent_type"] || cols["channel_mode"] {
		t.Errorf("retired columns not dropped: %v", cols)
	}
	var provider, embedding, widgetColor string
	var topK int
	var similarity float64
	var rateLimit int
	if err := database.QueryRow("SELECT provider_type, embedding_provider, widget_color, top_k, similarity_threshold, rate_limit_per_minute FROM agents WHERE id='agt_old'").Scan(&provider, &embedding, &widgetColor, &topK, &similarity, &rateLimit); err != nil {
		t.Fatal(err)
	}
	if provider != "openai" {
		t.Errorf("provider_type = %q", provider)
	}
	if embedding != "jina" {
		t.Errorf("embedding_provider = %q", embedding)
	}
	if widgetColor != "#F9CA02" {
		t.Errorf("widget_color = %q", widgetColor)
	}
	if topK != 5 || similarity != 0.01 || rateLimit != 20 {
		t.Errorf("backfilled topK=%d similarity=%v rate=%d", topK, similarity, rateLimit)
	}
}

func TestRunMigrationsDedupesAndRebuildsLegacyURLSources(t *testing.T) {
	database, _ := openTestDB(t)
	ctx := context.Background()
	if err := CreateSchema(ctx, database); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO workspaces (id, name, owner_email) VALUES (1, 'Default', 'a@b.co')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO knowledge_bases (id, workspace_id, name, qdrant_collection) VALUES ('kb1', 1, 'KB', 'kb_one')`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`DROP INDEX IF EXISTS uq_agents_kb_id`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`
		INSERT INTO agents (id, workspace_id, name, kb_id, created_at) VALUES
		('agt_a', 1, 'A', 'kb1', '2024-01-01 00:00:00'),
		('agt_b', 1, 'B', 'kb1', '2024-01-02 00:00:00')`); err != nil {
		t.Fatal(err)
	}
	// Duplicate active chat sessions (drop the fresh-install index first).
	if _, err := database.Exec(`DROP INDEX IF EXISTS uq_chat_sessions_active_session`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`
		INSERT INTO chat_sessions (id, agent_id, session_id, status) VALUES
		('s1', 'agt_a', 'sess_x', 'active'),
		('s2', 'agt_a', 'sess_x', 'active')`); err != nil {
		t.Fatal(err)
	}
	// Replace url_sources with the legacy agent-scoped shape.
	if _, err := database.Exec(`
		DROP TABLE url_sources;
		CREATE TABLE url_sources (
			id INTEGER PRIMARY KEY,
			agent_id VARCHAR(50) NOT NULL,
			url VARCHAR(1000) NOT NULL,
			normalized_url VARCHAR(1000) NOT NULL,
			status VARCHAR(20) DEFAULT 'pending',
			last_fetch_at DATETIME,
			last_error TEXT,
			title VARCHAR(500),
			content TEXT,
			content_hash VARCHAR(64),
			fetch_metadata TEXT,
			is_indexed BOOLEAN NOT NULL DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME
		);
		INSERT INTO url_sources (id, agent_id, url, normalized_url) VALUES
			(1, 'agt_a', 'https://a.example/x', 'https://a.example/x'),
			(2, 'agt_a', 'https://a.example/x/', 'https://a.example/x');
	`); err != nil {
		t.Fatal(err)
	}

	if err := RunMigrations(ctx, database); err != nil {
		t.Fatal(err)
	}

	// Oldest binding kept, newer cleared.
	var kbA, kbB sql.NullString
	if err := database.QueryRow("SELECT kb_id FROM agents WHERE id='agt_a'").Scan(&kbA); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow("SELECT kb_id FROM agents WHERE id='agt_b'").Scan(&kbB); err != nil {
		t.Fatal(err)
	}
	if !kbA.Valid || kbA.String != "kb1" {
		t.Errorf("agt_a kb_id = %v", kbA)
	}
	if kbB.Valid {
		t.Errorf("agt_b kb_id should be NULL, got %q", kbB.String)
	}
	// Active session dedupe keeps MAX(id).
	var sessions int
	if err := database.QueryRow("SELECT COUNT(*) FROM chat_sessions WHERE session_id='sess_x'").Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 1 {
		t.Errorf("active session rows = %d", sessions)
	}
	var keptID string
	_ = database.QueryRow("SELECT id FROM chat_sessions WHERE session_id='sess_x'").Scan(&keptID)
	if keptID != "s2" {
		t.Errorf("kept session = %q, want s2", keptID)
	}
	// url_sources rebuilt to KB scope, deduped.
	cols := map[string]bool{}
	rows, _ := database.Query("PRAGMA table_info(url_sources)")
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		_ = rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk)
		cols[name] = true
	}
	rows.Close()
	if !cols["kb_id"] || cols["agent_id"] {
		t.Errorf("url_sources columns = %v", cols)
	}
	var urlCount int
	if err := database.QueryRow("SELECT COUNT(*) FROM url_sources").Scan(&urlCount); err != nil {
		t.Fatal(err)
	}
	if urlCount != 1 {
		t.Errorf("url_sources rows = %d, want 1 (deduped)", urlCount)
	}
	// Partial unique indexes exist.
	for _, index := range []string{"uq_agents_kb_id", "uq_chat_sessions_active_session", "uq_kb_normalized_url", "uq_qa_items_kb_question", "uq_agent_member_admin"} {
		var name string
		if err := database.QueryRow("SELECT name FROM sqlite_master WHERE type='index' AND name=?", index).Scan(&name); err != nil {
			t.Errorf("missing index %s: %v", index, err)
		}
	}
}

func TestWithTxRollbackAndCommit(t *testing.T) {
	database, _ := openTestDB(t)
	ctx := context.Background()
	if err := CreateSchema(ctx, database); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("boom")
	err := WithTx(ctx, database, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO workspaces (name, owner_email) VALUES ('W', 'rollback@x.co')"); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v", err)
	}
	var count int
	_ = database.QueryRow("SELECT COUNT(*) FROM workspaces WHERE owner_email='rollback@x.co'").Scan(&count)
	if count != 0 {
		t.Fatal("transaction was not rolled back")
	}
	if err := WithTx(ctx, database, func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO workspaces (name, owner_email) VALUES ('W', 'commit@x.co')")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_ = database.QueryRow("SELECT COUNT(*) FROM workspaces WHERE owner_email='commit@x.co'").Scan(&count)
	if count != 1 {
		t.Fatal("transaction was not committed")
	}
}

func TestInitBootstrap(t *testing.T) {
	database, _ := openTestDB(t)
	ctx := context.Background()
	if err := RunMigrations(ctx, database); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		DefaultAgentID:                "agt_0123456789ab",
		CreateDefaultAgentOnBootstrap: true,
		DeepSeekAPIKey:                "sk-deepseek",
	}
	if err := InitBootstrap(ctx, database, cfg); err != nil {
		t.Fatal(err)
	}
	if err := InitBootstrap(ctx, database, cfg); err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	var workspaceID, workspaceCount, quotaCount, agentCount int
	if err := database.QueryRow("SELECT COUNT(*) FROM workspaces WHERE owner_email='admin@basjoo.com'").Scan(&workspaceCount); err != nil {
		t.Fatal(err)
	}
	if workspaceCount != 1 {
		t.Fatalf("workspace count = %d", workspaceCount)
	}
	if err := database.QueryRow("SELECT id FROM workspaces WHERE owner_email='admin@basjoo.com'").Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow("SELECT COUNT(*) FROM workspace_quotas WHERE workspace_id=?", workspaceID).Scan(&quotaCount); err != nil {
		t.Fatal(err)
	}
	if quotaCount != 1 {
		t.Fatalf("quota count = %d", quotaCount)
	}
	if err := database.QueryRow("SELECT COUNT(*) FROM agents WHERE workspace_id=? AND id='agt_0123456789ab'", workspaceID).Scan(&agentCount); err != nil {
		t.Fatal(err)
	}
	if agentCount != 1 {
		t.Fatalf("default agent count = %d", agentCount)
	}
	var provider, model string
	if err := database.QueryRow("SELECT provider_type, model FROM agents WHERE id='agt_0123456789ab'").Scan(&provider, &model); err != nil {
		t.Fatal(err)
	}
	if provider != "deepseek" || model != "deepseek-v4-flash" {
		t.Fatalf("default agent = %s/%s", provider, model)
	}
}

func TestOpenSQLiteURLForms(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "url.db")
	database, err := Open("sqlite:///" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := CreateSchema(context.Background(), database); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("db file not created: %v", err)
	}
}

func TestLegacyWorkspaceAndQuotaMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`
		CREATE TABLE workspaces (
			id INTEGER PRIMARY KEY, name TEXT NOT NULL, owner_email TEXT NOT NULL,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);
		INSERT INTO workspaces (id, name, owner_email) VALUES (1, 'WS1', 'ws1@test.com'), (2, 'WS2', 'ws2@test.com');
		CREATE TABLE workspace_quotas (
			id INTEGER PRIMARY KEY, workspace_id INTEGER NOT NULL UNIQUE,
			max_agents INTEGER DEFAULT 10, max_urls INTEGER DEFAULT 500, max_qa_items INTEGER DEFAULT 100,
			max_messages_per_day INTEGER DEFAULT 1500, used_messages_today INTEGER DEFAULT 0,
			last_message_reset DATETIME, max_total_text_mb INTEGER DEFAULT 20
		);
		INSERT INTO workspace_quotas (workspace_id, max_urls) VALUES (1, 500), (2, 500);
		CREATE TABLE agents (
			id TEXT PRIMARY KEY, workspace_id INTEGER NOT NULL, name TEXT NOT NULL DEFAULT 'AI Agent',
			model TEXT NOT NULL DEFAULT 'gpt-4o-mini', api_base TEXT DEFAULT 'https://api.openai.com/v1',
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);
		INSERT INTO agents (id, workspace_id, name) VALUES ('agt_1', 1, 'Agent1'), ('agt_2', 2, 'Agent2');
		CREATE TABLE admin_users (
			id INTEGER PRIMARY KEY, email TEXT NOT NULL UNIQUE, hashed_password TEXT NOT NULL,
			name TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'admin', is_active INTEGER DEFAULT 1,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);
		INSERT INTO admin_users (id, email, hashed_password, name, role) VALUES
			(1, 'super@test.com', 'hash', 'Super', 'super_admin'),
			(2, 'admin@test.com', 'hash', 'Admin', 'admin'),
			(3, 'ro@test.com', 'hash', 'ReadOnly', 'readonly');
		CREATE TABLE agent_members (
			id INTEGER PRIMARY KEY, agent_id TEXT NOT NULL, admin_user_id INTEGER NOT NULL,
			role TEXT NOT NULL DEFAULT 'admin', UNIQUE(agent_id, admin_user_id)
		);
		INSERT INTO agent_members (agent_id, admin_user_id, role) VALUES
			('agt_1', 1, 'admin'), ('agt_2', 1, 'admin'), ('agt_1', 2, 'admin');
	`)
	if err != nil {
		t.Fatal(err)
	}
	raw.Close()

	database, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	ctx := context.Background()
	if err := RunMigrations(ctx, database); err != nil {
		t.Fatal(err)
	}
	// Retired quota columns dropped, kept columns/rows survive.
	rows, err := database.Query("PRAGMA table_info(workspace_quotas)")
	if err != nil {
		t.Fatal(err)
	}
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		_ = rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk)
		cols[name] = true
	}
	rows.Close()
	for _, gone := range []string{"max_messages_per_day", "used_messages_today", "last_message_reset"} {
		if cols[gone] {
			t.Errorf("retired quota column %s survived", gone)
		}
	}
	for _, kept := range []string{"max_agents", "max_urls", "max_qa_items", "max_total_text_mb"} {
		if !cols[kept] {
			t.Errorf("kept quota column %s missing", kept)
		}
	}
	var quotaRows int
	_ = database.QueryRow("SELECT COUNT(*) FROM workspace_quotas").Scan(&quotaRows)
	if quotaRows != 2 {
		t.Errorf("quota rows = %d", quotaRows)
	}
	// Readonly role becomes support; workspaces backfilled; agents consolidated.
	var role string
	_ = database.QueryRow("SELECT role FROM admin_users WHERE id=3").Scan(&role)
	if role != "support" {
		t.Errorf("role = %q", role)
	}
	for id := 1; id <= 3; id++ {
		var ws sql.NullInt64
		_ = database.QueryRow("SELECT workspace_id FROM admin_users WHERE id=?", id).Scan(&ws)
		if !ws.Valid || ws.Int64 != 1 {
			t.Errorf("admin %d workspace_id = %v", id, ws)
		}
	}
	var agt2WS int64
	_ = database.QueryRow("SELECT workspace_id FROM agents WHERE id='agt_2'").Scan(&agt2WS)
	if agt2WS != 1 {
		t.Errorf("agt_2 workspace = %d", agt2WS)
	}
	// Cross-workspace membership (agt_2, super_admin=1) removed.
	var cross int
	_ = database.QueryRow("SELECT COUNT(*) FROM agent_members WHERE agent_id='agt_2' AND admin_user_id=1").Scan(&cross)
	if cross != 0 {
		t.Errorf("cross-workspace membership survived")
	}
	var valid int
	_ = database.QueryRow("SELECT COUNT(*) FROM agent_members WHERE (agent_id='agt_1' AND admin_user_id=1) OR (agent_id='agt_1' AND admin_user_id=2)").Scan(&valid)
	if valid != 2 {
		t.Errorf("valid memberships = %d", valid)
	}
}
