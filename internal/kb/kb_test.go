package kb

import (
	"context"
	"database/sql"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/db"
	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/vector"
)

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	database, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := db.CreateSchema(context.Background(), database); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO workspaces (id, name, owner_email, example_seed_state) VALUES (1, 'W', 'w@example.com', 'pending')`); err != nil {
		t.Fatal(err)
	}
	return database
}

func strPtr(v string) *string { return &v }

func testConfig() *config.Config {
	return &config.Config{
		UploadsRoot:           "/tmp/basjoo-kb-test-uploads",
		ChatAttachmentsRoot:   "/tmp/basjoo-kb-test-attachments",
		LocalEmbeddingBaseURL: "http://local-embed:80/v1",
		LocalEmbeddingModel:   "test-model",
	}
}

func fakeEmbed(dim int) EmbedFunc {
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

func insertKB(t *testing.T, database *sql.DB, kbID string, workspaceID int64, name string) {
	t.Helper()
	_, err := database.Exec(`INSERT INTO knowledge_bases
		(id, workspace_id, name, embedding_provider, embedding_model, embedding_dimension,
		 embedding_batch_size, chunk_size, chunk_overlap, qdrant_collection, status)
		VALUES (?, ?, ?, 'local', 'test-model', 4, 4, 512, 64, ?, 'active')`,
		kbID, workspaceID, name, vector.KBCollectionName(kbID))
	if err != nil {
		t.Fatal(err)
	}
}

func insertAgent(t *testing.T, database *sql.DB, agentID string, workspaceID int64, kbID *string) {
	t.Helper()
	_, err := database.Exec(`INSERT INTO agents (id, workspace_id, name, kb_id) VALUES (?, ?, 'Agent', ?)`,
		agentID, workspaceID, kbID)
	if err != nil {
		t.Fatal(err)
	}
}

func TestEmbeddingHelpers(t *testing.T) {
	got, err := ResolveEmbeddingBaseURL("custom", "https://example.com/v1", "")
	if err != nil || got != "https://example.com/v1" {
		t.Fatalf("custom base = %q, %v", got, err)
	}
	if _, err := ResolveEmbeddingBaseURL("custom", "example.com", ""); err == nil {
		t.Fatal("custom without scheme must fail")
	} else if status, ok := err.(*StatusError); !ok || status.StatusCode != 400 {
		t.Fatalf("custom err = %#v", err)
	}
	got, err = ResolveEmbeddingBaseURL("jina", "", "")
	if err != nil || got != "https://api.jina.ai/v1" {
		t.Fatalf("jina default = %q, %v", got, err)
	}
	got, err = ResolveEmbeddingBaseURL("local", "", "http://tei/v1")
	if err != nil || got != "http://tei/v1" {
		t.Fatalf("local default = %q, %v", got, err)
	}
	if err := RequireEmbeddingAPIKey("local", ""); err != nil {
		t.Fatalf("local key required: %v", err)
	}
	if err := RequireEmbeddingAPIKey("jina", "  "); err == nil {
		t.Fatal("jina key must be required")
	}
}

func TestKBServiceCRUDBindAndCounts(t *testing.T) {
	ctx := context.Background()
	database := testDB(t)
	vec := vector.NewSQLiteStore(database)
	cfg := testConfig()
	cfg.UploadsRoot = t.TempDir()
	svc := NewKBService(database, vec, cfg, nil, crawler.NewTaskLock())

	kb, err := svc.CreateKnowledgeBase(ctx, CreateKBParams{
		WorkspaceID: 1, Name: "Docs", EmbeddingProvider: "local",
		EmbeddingModel: "test-model", EmbeddingDimension: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if kb.ID == "" || kb.QdrantCollection != vector.KBCollectionName(kb.ID) || kb.ChunkSize != 512 || kb.ChunkOverlap != 64 {
		t.Fatalf("created kb = %+v", kb)
	}
	list, err := svc.ListKnowledgeBases(ctx, 1)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if other, err := svc.GetKnowledgeBase(ctx, kb.ID, 2); err != nil || other != nil {
		t.Fatalf("foreign kb = %+v, %v", other, err)
	}
	if _, err := svc.BuildKBDetail(ctx, kb.ID, 2); err == nil {
		t.Fatal("foreign detail must 404")
	}

	// Insert a ready doc and chunks so counts and lock rules engage.
	if _, err := database.Exec(`INSERT INTO kb_documents (id, kb_id, filename, status, chunk_count) VALUES ('doc1', ?, 'a.txt', 'ready', 1)`, kb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO kb_chunks (id, kb_id, doc_id, chunk_index) VALUES ('ch1', ?, 'doc1', 0)`, kb.ID); err != nil {
		t.Fatal(err)
	}
	detail, err := svc.BuildKBDetail(ctx, kb.ID, 1)
	if err != nil || detail.DocumentCount != 1 || detail.ReadyDocumentCount != 1 || detail.TotalChunks != 1 {
		t.Fatalf("detail = %+v, %v", detail, err)
	}

	// Error handler / progress.
	proc := NewDocumentProcessor(database, vec, cfg, nil)
	proc.EmbedFn = fakeEmbed(4)
	progress, err := proc.GetDocumentProgress(ctx, "doc1")
	if err != nil || progress["status"] != "ready" || progress["chunk_count"] != 1 {
		t.Fatalf("progress = %#v, %v", progress, err)
	}

	// Bind behavior: paused still owns, deleted does not.
	insertAgent(t, database, "agt_a", 1, nil)
	bound, err := svc.BindAgent(ctx, "agt_a", 1, &kb.ID)
	if err != nil || bound.KBID == nil || *bound.KBID != kb.ID {
		t.Fatalf("bind = %+v, %v", bound, err)
	}
	if _, err := svc.BindAgent(ctx, "agt_a", 1, &kb.ID); err != nil {
		t.Fatalf("idempotent bind: %v", err)
	}
	if _, err := database.Exec(`UPDATE agents SET is_active = 0 WHERE id = 'agt_a'`); err != nil {
		t.Fatal(err)
	}
	agents, err := svc.BoundAgentsByKB(ctx, []string{kb.ID})
	if err != nil || agents[kb.ID].ID != "agt_a" {
		t.Fatalf("paused agent should still be bound: %v, %v", agents, err)
	}
	insertAgent(t, database, "agt_b", 1, nil)
	if _, err := svc.BindAgent(ctx, "agt_b", 1, &kb.ID); err == nil {
		t.Fatal("competing bind must 409")
	} else if se, ok := err.(*StatusError); !ok || se.StatusCode != 409 {
		t.Fatalf("competing bind err = %#v", err)
	}
	if err := svc.DeleteKnowledgeBase(ctx, kb.ID, 1); err == nil {
		t.Fatal("bound KB delete must 409")
	} else if se, ok := err.(*StatusError); !ok || se.StatusCode != 409 {
		t.Fatalf("delete bound err = %#v", err)
	}
	if _, err := database.Exec(`UPDATE agents SET deleted_at = ? WHERE id = 'agt_a'`, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.BindAgent(ctx, "agt_b", 1, &kb.ID); err != nil {
		t.Fatalf("bind after stale deleted agent: %v", err)
	}
	if cleared, err := svc.UnbindKBFromAgents(ctx, kb.ID); err != nil || cleared != 1 {
		t.Fatalf("unbind=%d, %v", cleared, err)
	}
	if err := svc.DeleteKnowledgeBase(ctx, kb.ID, 1); err != nil {
		t.Fatalf("delete unbound KB: %v", err)
	}
}

func TestUpdateKBConfigRulesAndReset(t *testing.T) {
	ctx := context.Background()
	database := testDB(t)
	vec := vector.NewSQLiteStore(database)
	cfg := testConfig()
	svc := NewKBService(database, vec, cfg, nil, crawler.NewTaskLock())
	kb, err := svc.CreateKnowledgeBase(ctx, CreateKBParams{
		WorkspaceID: 1, Name: "K", EmbeddingProvider: "local",
		EmbeddingModel: "BAAI/bge-m3", EmbeddingDimension: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := svc.UpdateKBConfig(ctx, kb.ID, 1, map[string]any{
		"name": "Renamed", "chunk_size": 100, "chunk_overlap": 10,
	})
	if err != nil || updated.Name != "Renamed" || updated.ChunkSize != 100 || updated.ChunkOverlap != 10 {
		t.Fatalf("update = %+v, %v", updated, err)
	}
	if _, err := svc.UpdateKBConfig(ctx, kb.ID, 1, map[string]any{"chunk_size": 10, "chunk_overlap": 10}); err == nil {
		t.Fatal("overlap >= size must 422")
	} else if se, ok := err.(*StatusError); !ok || se.StatusCode != 422 {
		t.Fatalf("overlap err = %#v", err)
	}
	// Lock after chunks exist.
	if _, err := database.Exec(`INSERT INTO kb_documents (id, kb_id, filename, status) VALUES ('d', ?, 'a.txt', 'ready')`, kb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO kb_chunks (id, kb_id, doc_id, chunk_index) VALUES ('c', ?, 'd', 0)`, kb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE knowledge_bases SET is_locked = 1 WHERE id = ?`, kb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateKBConfig(ctx, kb.ID, 1, map[string]any{"embedding_model": "jina-embeddings-v2-base-en"}); err == nil {
		t.Fatal("locked embedding update must 409")
	}
	if _, err := database.Exec(`UPDATE knowledge_bases SET is_locked = 0 WHERE id = ?`, kb.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateKBConfig(ctx, kb.ID, 1, map[string]any{"embedding_model": "jina-embeddings-v2-base-en"}); err == nil {
		t.Fatal("dimension-changing update with chunks must 409")
	}
	// Reset clears chunks, queues docs, re-creates collection.
	qa := NewQAService(database, vec, nil)
	qa.EmbedFn = fakeEmbed(4)
	docIDs, err := svc.ResetKnowledgeBase(ctx, kb.ID, 1, ResetKBParams{
		EmbeddingProvider: "local", EmbeddingModel: "new-model", EmbeddingDimension: 4,
	}, qa)
	if err != nil || len(docIDs) != 1 || docIDs[0] != "d" {
		t.Fatalf("reset docIDs=%v err=%v", docIDs, err)
	}
	row := database.QueryRow(`SELECT status, chunk_count FROM kb_documents WHERE id = 'd'`)
	var status string
	var chunks int
	if err := row.Scan(&status, &chunks); err != nil || status != "pending" || chunks != 0 {
		t.Fatalf("doc after reset status=%q chunks=%d err=%v", status, chunks, err)
	}
	if _, err := svc.UpdateKBConfig(ctx, kb.ID, 1, map[string]any{"name": "ok"}); err != nil {
		t.Fatalf("update after reset: %v", err)
	}
}

func TestDocumentProcessorLifecycle(t *testing.T) {
	ctx := context.Background()
	database := testDB(t)
	vec := vector.NewSQLiteStore(database)
	cfg := testConfig()
	cfg.UploadsRoot = t.TempDir()
	proc := NewDocumentProcessor(database, vec, cfg, nil)
	proc.EmbedFn = fakeEmbed(4)
	insertKB(t, database, "kb1", 1, "K")

	doc, err := proc.CreateDocumentRecord(ctx, database, 1, "kb1", "hello.txt", 11, nil)
	if err != nil {
		t.Fatal(err)
	}
	path, err := proc.SaveUploadedFile(1, "kb1", doc.ID, "hello.txt", []byte("hello world"))
	if err != nil || !strings.HasSuffix(path, "hello.txt") {
		t.Fatalf("save = %q, %v", path, err)
	}
	if _, err := database.Exec(`UPDATE kb_documents SET storage_path = ?, file_type = 'txt' WHERE id = ?`, path, doc.ID); err != nil {
		t.Fatal(err)
	}
	if err := proc.ProcessDocument(ctx, doc.ID, "kb1"); err != nil {
		t.Fatalf("process: %v", err)
	}
	progress, _ := proc.GetDocumentProgress(ctx, doc.ID)
	if progress["status"] != "ready" || progress["chunk_count"] != 1 {
		t.Fatalf("progress = %#v", progress)
	}
	var locked bool
	if err := database.QueryRow(`SELECT is_locked FROM knowledge_bases WHERE id = 'kb1'`).Scan(&locked); err != nil || !locked {
		t.Fatalf("kb locked=%v err=%v", locked, err)
	}
	rs := NewRetrievalService(database, vec, nil)
	rs.EmbedFn = fakeEmbed(4)
	insertAgent(t, database, "agent1", 1, strPtr("kb1"))
	if _, err := database.Exec(`UPDATE agents SET similarity_threshold = 0.5 WHERE id = 'agent1'`); err != nil {
		t.Fatal(err)
	}
	results, err := rs.Retrieve(ctx, "agent1", "hello", 5, nil)
	if err != nil || len(results) != 1 || results[0].Text != "hello world" || results[0].DocID != doc.ID {
		t.Fatalf("retrieve = %+v, %v", results, err)
	}
	if err := proc.DeleteDocument(ctx, "kb1", doc.ID); err != nil {
		t.Fatal(err)
	}
	progress, _ = proc.GetDocumentProgress(ctx, doc.ID)
	if progress["status"] != "not_found" {
		t.Fatalf("deleted progress = %#v", progress)
	}

	// Empty text becomes an error status, never stuck processing.
	bad, err := proc.CreateDocumentRecord(ctx, database, 1, "kb1", "empty.txt", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	badPath, err := proc.SaveUploadedFile(1, "kb1", bad.ID, "empty.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE kb_documents SET storage_path = ?, file_type = 'txt' WHERE id = ?`, badPath, bad.ID); err != nil {
		t.Fatal(err)
	}
	if err := proc.ProcessDocument(ctx, bad.ID, "kb1"); err != nil {
		t.Fatalf("empty process returned err: %v", err)
	}
	progress, _ = proc.GetDocumentProgress(ctx, bad.ID)
	if progress["status"] != "error" || progress["processing_stage"] != "failed" {
		t.Fatalf("bad progress = %#v", progress)
	}
}

func TestQAServiceHashSkipAndQuota(t *testing.T) {
	ctx := context.Background()
	database := testDB(t)
	vec := vector.NewSQLiteStore(database)
	insertKB(t, database, "kb1", 1, "K")
	calls := 0
	qa := NewQAService(database, vec, nil)
	qa.EmbedFn = func(ctx context.Context, texts []string, model, baseURL, apiKey string) ([][]float32, error) {
		calls++
		return fakeEmbed(4)(ctx, texts, model, baseURL, apiKey)
	}
	item := &models.QaItem{ID: "qa1", KBID: "kb1", Question: "How?", Answer: "Like this", Enabled: true}
	if _, err := database.Exec(`INSERT INTO qa_items (id, kb_id, question, answer, enabled, source) VALUES (?, ?, ?, ?, 1, 'manual')`,
		item.ID, item.KBID, item.Question, item.Answer); err != nil {
		t.Fatal(err)
	}
	if err := qa.SyncItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || item.EmbeddingHash == nil || *item.EmbeddingHash != QAEmbeddingHash("How?") {
		t.Fatalf("first sync calls=%d hash=%v", calls, item.EmbeddingHash)
	}
	var storedHash string
	if err := database.QueryRow(`SELECT embedding_hash FROM qa_items WHERE id = 'qa1'`).Scan(&storedHash); err != nil || storedHash != QAEmbeddingHash("How?") {
		t.Fatalf("stored hash = %q err=%v", storedHash, err)
	}
	// Answer-only edit: hash matches, zero encoding calls, payload updated.
	item.Answer = "Updated"
	if err := qa.SyncItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("answer edit re-embedded: calls=%d", calls)
	}
	hits := qa.Search(ctx, "kb1", "How?", 0.75, 3)
	if len(hits) != 1 || hits[0].Answer != "Updated" {
		t.Fatalf("hits = %+v", hits)
	}
	if err := qa.RecordHit(ctx, "qa1"); err != nil {
		t.Fatal(err)
	}
	var hitCount int
	if err := database.QueryRow(`SELECT hits FROM qa_items WHERE id = 'qa1'`).Scan(&hitCount); err != nil || hitCount != 1 {
		t.Fatalf("hits=%d err=%v", hitCount, err)
	}
	if _, err := database.Exec(`INSERT INTO workspace_quotas (workspace_id, max_qa_items) VALUES (1, 1)`); err != nil {
		t.Fatal(err)
	}
	reached, err := qa.MaxItemsReached(ctx, 1)
	if err != nil || !reached {
		t.Fatalf("quota reached=%v err=%v", reached, err)
	}
	// Disable deletes point.
	item.Enabled = false
	if err := qa.SyncItem(ctx, item); err != nil {
		t.Fatal(err)
	}
}

func TestAttachmentsStoreLoadBindAndBlock(t *testing.T) {
	ctx := context.Background()
	database := testDB(t)
	insertAgent(t, database, "agt", 1, nil)
	if _, err := database.Exec(`INSERT INTO chat_sessions (id, agent_id, session_id, status) VALUES ('s1', 'agt', 'pub', 'active')`); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	svc := NewAttachmentService(database, nil, root)
	att, err := svc.Store(ctx, "s1", "../note.txt", "", []byte("hello attachment"))
	if err != nil {
		t.Fatal(err)
	}
	if att.Filename != ".._note.txt" || att.Kind != "document" || att.Status != "parsed" || att.TextContent == nil || *att.TextContent != "hello attachment" {
		t.Fatalf("attachment = %+v", att)
	}
	if AttachmentExtension("A.PDF") != "pdf" || AttachmentKind("x.png") != "image" || AttachmentMime("x.pdf") != "application/pdf" {
		t.Fatal("attachment helpers")
	}
	loaded, err := svc.LoadTurnAttachments(ctx, "s1", []string{"missing", att.ID})
	if err != nil || len(loaded) != 1 || loaded[0].ID != att.ID {
		t.Fatalf("loaded = %+v, %v", loaded, err)
	}
	if other, err := svc.LoadTurnAttachments(ctx, "s2", []string{att.ID}); err != nil || len(other) != 0 {
		t.Fatalf("foreign load = %+v, %v", other, err)
	}
	bound, err := svc.BindTurnAttachments(ctx, "s1", []string{att.ID}, 42)
	if err != nil || bound != 1 {
		t.Fatalf("bind=%d err=%v", bound, err)
	}
	bound, err = svc.BindTurnAttachments(ctx, "s1", []string{att.ID}, 43)
	if err != nil || bound != 0 {
		t.Fatalf("rebind=%d err=%v", bound, err)
	}
	img, err := svc.Store(ctx, "s1", "pic.png", "", []byte{1, 2, 3})
	if err != nil || img.Kind != "image" || img.Status != "uploaded" || img.TextContent != nil {
		t.Fatalf("image = %+v, %v", img, err)
	}
	removed := RemoveAttachmentFiles(root, []string{"s1"})
	if removed != 2 {
		t.Fatalf("removed = %d", removed)
	}
	// Block cap is rune-based and mentions omission.
	long := strings.Repeat("中", MaxAttachmentPromptChars+10)
	block := BuildAttachmentBlock([]models.ChatAttachment{{Filename: "long.txt", TextContent: &long}})
	if !strings.Contains(block, AttachmentBlockHeader) || !strings.Contains(block, AttachmentOmittedNote) {
		t.Fatalf("block missing header/omission note")
	}
	if len([]rune(block)) > MaxAttachmentPromptChars+len([]rune(AttachmentBlockHeader))+len([]rune(AttachmentOmittedNote))+20 {
		t.Fatalf("block too long: %d", len([]rune(block)))
	}
}

func TestURLRefetchDiffAndDelete(t *testing.T) {
	ctx := context.Background()
	database := testDB(t)
	vec := vector.NewSQLiteStore(database)
	cfg := testConfig()
	cfg.UploadsRoot = t.TempDir()
	cfg.SSRFProtectionEnabled = false
	insertKB(t, database, "kb1", 1, "K")

	var mu sync.Mutex
	body := "Diff refetch page. This paragraph exists so the parser produces at least one chunk and the page text is long enough."
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<!doctype html><html><head><title>Test Page</title></head><body><article><h1>Test Page</h1><p>" + body + "</p></article></body></html>"))
	}))
	defer server.Close()
	addr := server.Listener.Addr().String()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}}}
	cr := crawler.NewCrawler(cfg, client)
	proc := NewDocumentProcessor(database, vec, cfg, nil)
	embedCalls := 0
	proc.EmbedFn = func(ctx context.Context, texts []string, model, baseURL, apiKey string) ([][]float32, error) {
		embedCalls++
		return fakeEmbed(4)(ctx, texts, model, baseURL, apiKey)
	}
	lock := crawler.NewTaskLock()
	urlSvc := NewURLService(database, vec, proc, cr, lock, cfg)
	res, err := database.Exec(`INSERT INTO url_sources (kb_id, url, normalized_url, status) VALUES ('kb1', 'http://example.test/page', 'http://example.test/page', 'pending')`)
	if err != nil {
		t.Fatal(err)
	}
	urlID, _ := res.LastInsertId()

	if err := urlSvc.ProcessURLRefetch(ctx, URLRefetchParams{KBID: "kb1", URLIDs: []int64{urlID}, JobID: "job1"}); err != nil {
		t.Fatal(err)
	}
	firstCalls := embedCalls
	if firstCalls == 0 {
		t.Fatal("first refetch must embed")
	}
	var isIndexed bool
	var content string
	if err := database.QueryRow(`SELECT is_indexed, content FROM url_sources WHERE id = ?`, urlID).Scan(&isIndexed, &content); err != nil || !isIndexed || content == "" {
		t.Fatalf("url after first refetch indexed=%v err=%v", isIndexed, err)
	}
	if unchanged, err := urlSvc.ReportUnchangedURLs(ctx, "kb1"); err != nil || len(unchanged) != 1 || unchanged[0] != urlID {
		t.Fatalf("unchanged=%v err=%v", unchanged, err)
	}
	// Second pass unchanged -> no embed.
	if err := urlSvc.ProcessURLRefetch(ctx, URLRefetchParams{KBID: "kb1", URLIDs: []int64{urlID}, JobID: "job2"}); err != nil {
		t.Fatal(err)
	}
	if embedCalls != firstCalls {
		t.Fatalf("unchanged refetch re-embedded: %d -> %d", firstCalls, embedCalls)
	}
	// Force -> embed again.
	if err := urlSvc.ProcessURLRefetch(ctx, URLRefetchParams{KBID: "kb1", URLIDs: []int64{urlID}, Force: true, JobID: "job3"}); err != nil {
		t.Fatal(err)
	}
	if embedCalls <= firstCalls {
		t.Fatal("forced refetch must re-embed")
	}
	if repaired, err := urlSvc.RepairURLIndexedStatus(ctx, "kb1"); err != nil || repaired["already_correct"] != 1 {
		t.Fatalf("repair = %v, %v", repaired, err)
	}
	counters, err := urlSvc.DeleteURLDocuments(ctx, "kb1", nil, []int64{urlID})
	if err != nil || counters["docs"] < 1 || counters["chunks"] < 1 || counters["qdrant"] < 1 {
		t.Fatalf("delete counters = %v, %v", counters, err)
	}
	// URL row survives the document cascade.
	var remaining int
	if err := database.QueryRow(`SELECT COUNT(*) FROM url_sources WHERE id = ?`, urlID).Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("url row remaining=%d err=%v", remaining, err)
	}
}

func TestExampleSeedLifecycle(t *testing.T) {
	ctx := context.Background()
	database := testDB(t)
	vec := vector.NewSQLiteStore(database)
	cfg := testConfig()
	cfg.UploadsRoot = t.TempDir()
	cfg.BasjooTestMode = "true"
	svc := NewKBService(database, vec, cfg, nil, crawler.NewTaskLock())
	seeder := NewExampleSeeder(database, svc, nil, cfg, crawler.NewTaskLock())
	probeCalls := 0
	seeder.ProbeFn = func(ctx context.Context) (int, error) {
		probeCalls++
		return 4, nil
	}
	seeder.EnsureExampleAgent(ctx, 1)
	if probeCalls != 1 {
		t.Fatalf("probe calls = %d", probeCalls)
	}
	var state string
	if err := database.QueryRow(`SELECT example_seed_state FROM workspaces WHERE id = 1`).Scan(&state); err != nil || state != SeedSeeded {
		t.Fatalf("seed state = %q err=%v", state, err)
	}
	var agentName, kbID, prompt string
	if err := database.QueryRow(`SELECT name, kb_id, system_prompt FROM agents WHERE workspace_id = 1`).Scan(&agentName, &kbID, &prompt); err != nil {
		t.Fatal(err)
	}
	if agentName != ExampleAgentName || prompt != ExampleSystemPrompt || !strings.Contains(prompt, ExampleURL) {
		t.Fatalf("agent name=%q kb=%q", agentName, kbID)
	}
	var urlCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM url_sources WHERE kb_id = ? AND url = ? AND status = 'pending'`, kbID, ExampleURL).Scan(&urlCount); err != nil || urlCount != 1 {
		t.Fatalf("urlCount=%d err=%v", urlCount, err)
	}
	agent := &models.Agent{ID: "x", Name: "Other", KBID: strPtr(kbID)}
	if !IsExampleAgent(ctx, database, agent) {
		t.Fatal("IsExampleAgent by KB")
	}
	// Idempotent second call.
	seeder.EnsureExampleAgent(ctx, 1)
	if probeCalls != 1 {
		t.Fatalf("seeded workspace retried probe: %d", probeCalls)
	}
	// Delete example KB marks state declined once unbound.
	if _, err := database.Exec(`UPDATE agents SET kb_id = NULL WHERE kb_id = ?`, kbID); err != nil {
		t.Fatal(err)
	}
	var workspaceID int64
	if err := database.QueryRow(`SELECT workspace_id FROM knowledge_bases WHERE id = ?`, kbID).Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteKnowledgeBase(ctx, kbID, workspaceID); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`SELECT example_seed_state FROM workspaces WHERE id = 1`).Scan(&state); err != nil || state != SeedDeclined {
		t.Fatalf("state after delete = %q err=%v", state, err)
	}
}

func TestExampleSeedUnavailableStaysPending(t *testing.T) {
	ctx := context.Background()
	database := testDB(t)
	cfg := testConfig()
	cfg.BasjooTestMode = "true"
	svc := NewKBService(database, vector.NewSQLiteStore(database), cfg, nil, crawler.NewTaskLock())
	seeder := NewExampleSeeder(database, svc, nil, cfg, crawler.NewTaskLock())
	seeder.ProbeFn = func(ctx context.Context) (int, error) { return 0, os.ErrDeadlineExceeded }
	seeder.EnsureExampleAgent(ctx, 1)
	var state string
	if err := database.QueryRow(`SELECT example_seed_state FROM workspaces WHERE id = 1`).Scan(&state); err != nil || state != SeedPending {
		t.Fatalf("state = %q err=%v", state, err)
	}
	var count int
	if err := database.QueryRow(`SELECT COUNT(*) FROM knowledge_bases`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("kb count=%d", count)
	}
}

func TestEncryptedKeyAndTempUploads(t *testing.T) {
	ctx := context.Background()
	database := testDB(t)
	enc, err := crypto.NewEncryptor("test-encryption-key-0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	cfg.UploadsRoot = filepath.Join(t.TempDir(), "kb")
	insertKB(t, database, "kb1", 1, "K")
	encKey := enc.Encrypt("plain-key")
	if _, err := database.Exec(`UPDATE knowledge_bases SET embedding_api_key = ? WHERE id = 'kb1'`, encKey); err != nil {
		t.Fatal(err)
	}
	kb, err := NewKBService(database, vector.NewSQLiteStore(database), cfg, enc, nil).GetKnowledgeBaseByID(ctx, "kb1")
	if err != nil {
		t.Fatal(err)
	}
	if got := GetEmbeddingAPIKey(kb, enc); got != "plain-key" {
		t.Fatalf("decrypted key = %q", got)
	}
}

func TestSourcesSummaryAndURLListDiagnostics(t *testing.T) {
	ctx := context.Background()
	database := testDB(t)
	vec := vector.NewSQLiteStore(database)
	cfg := testConfig()
	svc := NewKBService(database, vec, cfg, nil, crawler.NewTaskLock())
	insertKB(t, database, "kb1", 1, "K")
	now := time.Now().UTC()
	if _, err := database.Exec(`INSERT INTO url_sources (id, kb_id, url, normalized_url, status, content, is_indexed, last_error, created_at) VALUES
		(1, 'kb1', 'https://a.test', 'https://a.test', 'success', 'abcdef', 1, NULL, ?),
		(2, 'kb1', 'https://b.test', 'https://b.test', 'failed', NULL, 0, 'boom', ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO kb_documents (id, kb_id, filename, status, file_size, error_message) VALUES
		('d1', 'kb1', 'file.txt', 'ready', 1024, NULL),
		('d2', 'kb1', 'wait.txt', 'pending', 512, NULL),
		('d3', 'kb1', 'url_1.txt', 'error', 100, 'index fail'),
		('d4', 'kb1', 'url_2.txt', 'ready', 200, NULL)`); err != nil {
		t.Fatal(err)
	}
	summary, err := svc.BuildSourcesSummary(ctx, "kb1")
	if err != nil {
		t.Fatal(err)
	}
	if summary.URLs.Total != 2 || summary.URLs.Indexed != 1 || summary.URLs.Pending != 1 {
		t.Fatalf("url summary = %+v", summary.URLs)
	}
	if summary.Files.Total != 2 || summary.Files.Ready != 1 || summary.Files.Processing != 1 {
		t.Fatalf("file summary = %+v", summary.Files)
	}
	if summary.Files.TotalSizeKB != 1.5 || !summary.HasPending {
		t.Fatalf("summary = %+v", summary)
	}
	listing, err := svc.BuildURLList(ctx, "kb1", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if listing.Total != 2 || len(listing.URLs) != 2 || listing.Quota["max"] != 500 {
		t.Fatalf("listing = %+v", listing)
	}
	byID := map[int64]models.URLItem{}
	for _, item := range listing.URLs {
		byID[item.ID] = item
	}
	if byID[1].IndexingStatus == nil || *byID[1].IndexingStatus != "error" || byID[1].IndexingError == nil || *byID[1].IndexingError != "index fail" {
		t.Fatalf("url1 = %+v", byID[1])
	}
	if byID[2].IndexingStatus == nil || *byID[2].IndexingStatus != "ready" || byID[2].LastError == nil {
		t.Fatalf("url2 = %+v", byID[2])
	}
}

func TestSiteCrawlStoresDiscoveredURLs(t *testing.T) {
	ctx := context.Background()
	database := testDB(t)
	vec := vector.NewSQLiteStore(database)
	cfg := testConfig()
	cfg.UploadsRoot = t.TempDir()
	insertKB(t, database, "kb1", 1, "K")
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		body := "Crawl page content. This paragraph exists so the parser produces at least one chunk and the page text is long enough."
		link := ""
		if r.URL.Path == "/" {
			link = `<a href="/second">second</a>`
		}
		_, _ = w.Write([]byte("<!doctype html><html><head><title>Crawl</title></head><body><article><p>" + body + "</p>" + link + "</article></body></html>"))
	}))
	defer server.Close()
	addr := server.Listener.Addr().String()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}}}
	cr := crawler.NewCrawler(cfg, client)
	proc := NewDocumentProcessor(database, vec, cfg, nil)
	proc.EmbedFn = fakeEmbed(4)
	lock := crawler.NewTaskLock()
	jobID := "crawl_kb1_test"
	acquired, reason := lock.AcquireTask("kb1", crawler.TaskTypeURLCrawl, jobID)
	if !acquired {
		t.Fatal(reason)
	}
	urlSvc := NewURLService(database, vec, proc, cr, lock, cfg)
	if err := urlSvc.ProcessSiteCrawl(ctx, SiteCrawlParams{
		KBID: "kb1", StartURL: "http://example.test/", MaxDepth: 1, MaxPages: 2, JobID: jobID,
	}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := database.QueryRow(`SELECT COUNT(*) FROM url_sources WHERE kb_id = 'kb1'`).Scan(&count); err != nil || count < 1 {
		t.Fatalf("discovered url count = %d err=%v", count, err)
	}
	if lock.IsTaskRunning("kb1", crawler.TaskTypeURLCrawl) {
		t.Fatal("crawl lock was not released")
	}
}
