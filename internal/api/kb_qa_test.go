package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/db"
	"github.com/haoyiyin/basjoo/internal/kb"
	"github.com/haoyiyin/basjoo/internal/vector"
	"github.com/haoyiyin/basjoo/internal/ws"
)

type kbTestUploadFile struct {
	name    string
	content []byte
}

func kbNewRouteTestAPI(t *testing.T) *testAPI {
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
		UploadsRoot:                 t.TempDir(),
		ChatAttachmentsRoot:         t.TempDir(),
		LocalEmbeddingBaseURL:       "http://local-embed:80/v1",
		LocalEmbeddingModel:         "test-model",
	}
	vec := vector.NewSQLiteStore(database)
	embedFn := func(ctx context.Context, texts []string, model, baseURL, apiKey string) ([][]float32, error) {
		out := make([][]float32, len(texts))
		for i := range texts {
			item := make([]float32, 4)
			item[0] = 1
			out[i] = item
		}
		return out, nil
	}
	hooks := Hooks{
		RegisterExtraRoutes: func(s *Server, mux *http.ServeMux) {
			kbSvc := kb.NewKBService(database, vec, cfg, enc, s.TaskLock)
			docProc := kb.NewDocumentProcessor(database, vec, cfg, enc)
			docProc.EmbedFn = embedFn
			cr := crawler.NewCrawler(cfg)
			urlSvc := kb.NewURLService(database, vec, docProc, cr, s.TaskLock, cfg)
			qaSvc := kb.NewQAService(database, vec, enc)
			qaSvc.EmbedFn = embedFn
			RegisterKBAndQARoutes(s, mux, KBDeps{
				KB:      kbSvc,
				DocProc: docProc,
				URLs:    urlSvc,
				QA:      qaSvc,
				Crawler: cr,
				RunAsync: func(fn func(ctx context.Context)) {
					fn(context.Background())
				},
				ProbeEmbedding: func(ctx context.Context, provider, model, baseURL, apiKey string) (int, error) {
					return 4, nil
				},
			})
		},
	}
	server := NewServer(database, cfg, enc, ws.NewHub(), hooks)
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		httpServer.Close()
		database.Close()
	})
	return &testAPI{server: server, db: database, cfg: cfg, http: httpServer}
}

func kbTestCreateKB(t *testing.T, a *testAPI, name string) string {
	t.Helper()
	resp, payload := a.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases", map[string]any{
		"name":                 name,
		"embedding_provider":   "jina",
		"embedding_model":      "jina-embeddings-v3",
		"embedding_base_url":   "https://api.jina.ai/v1",
		"embedding_api_key":    "test-jina-key",
		"embedding_batch_size": 4,
		"chunk_size":           512,
		"chunk_overlap":        64,
	}, a.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create KB status=%d payload=%v", resp.StatusCode, payload)
	}
	id, _ := payload["id"].(string)
	if id == "" {
		t.Fatalf("create KB missing id: %v", payload)
	}
	return id
}

func kbTestUploadMultipart(t *testing.T, a *testAPI, path string, files []kbTestUploadFile) (*http.Response, map[string]any) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, file := range files {
		part, err := writer.CreateFormFile("files", file.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(file.content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, a.http.URL+path, &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+a.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	_ = json.Unmarshal(data, &decoded)
	return resp, decoded
}

func TestKBCRUDTestEmbeddingBindAndReset(t *testing.T) {
	a := kbNewRouteTestAPI(t)
	a.register(t)

	resp, probe := a.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases/test-embedding", map[string]any{
		"embedding_provider": "jina",
		"embedding_model":    "jina-embeddings-v3",
		"embedding_base_url": "https://api.jina.ai/v1",
		"embedding_api_key":  "test-jina-key",
	}, a.token)
	if resp.StatusCode != http.StatusOK || probe["success"] != true || probe["dimension"].(float64) != 4 {
		t.Fatalf("test-embedding: %d %v", resp.StatusCode, probe)
	}

	kbID := kbTestCreateKB(t, a, "Primary KB")
	resp, detail := a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID, nil, a.token)
	if resp.StatusCode != http.StatusOK || detail["embedding_dimension"].(float64) != 4 || detail["bound_agent"] != nil {
		t.Fatalf("get KB: %d %v", resp.StatusCode, detail)
	}
	var storedKey string
	if err := a.db.QueryRow(`SELECT embedding_api_key FROM knowledge_bases WHERE id = ?`, kbID).Scan(&storedKey); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(storedKey, "enc:") {
		t.Fatalf("embedding key not encrypted at rest: %q", storedKey)
	}

	resp, list := a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases", nil, a.token)
	if resp.StatusCode != http.StatusOK || list["total"].(float64) < 1 {
		t.Fatalf("list KB: %d %v", resp.StatusCode, list)
	}

	resp, updated := a.requestJSON(t, http.MethodPatch, "/api/v1/knowledge-bases/"+kbID, map[string]any{
		"name": "Renamed KB", "chunk_size": 1024, "chunk_overlap": 128,
	}, a.token)
	if resp.StatusCode != http.StatusOK || updated["name"] != "Renamed KB" || updated["chunk_size"].(float64) != 1024 {
		t.Fatalf("patch KB: %d %v", resp.StatusCode, updated)
	}
	resp, _ = a.requestJSON(t, http.MethodPatch, "/api/v1/knowledge-bases/"+kbID, map[string]any{
		"chunk_size": 128, "chunk_overlap": 256,
	}, a.token)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("invalid overlap status=%d", resp.StatusCode)
	}

	agent := a.createAgent(t, "KB Bot")
	agentID := agent["id"].(string)
	resp, bind := a.requestJSON(t, http.MethodPut, "/api/v1/agents/"+agentID+"/knowledge-base", map[string]any{"kb_id": kbID}, a.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bind KB: %d %v", resp.StatusCode, bind)
	}
	boundAgent := bind["agent"].(map[string]any)
	boundKB := bind["knowledge_base"].(map[string]any)
	if boundAgent["kb_id"] != kbID || boundKB["id"] != kbID {
		t.Fatalf("bind payload: %v", bind)
	}
	boundRef := boundKB["bound_agent"].(map[string]any)
	if boundRef["id"] != agentID {
		t.Fatalf("bound_agent: %v", boundKB)
	}
	resp, _ = a.requestJSON(t, http.MethodDelete, "/api/v1/knowledge-bases/"+kbID, nil, a.token)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete bound KB status=%d", resp.StatusCode)
	}
	resp, unbind := a.requestJSON(t, http.MethodPut, "/api/v1/agents/"+agentID+"/knowledge-base", map[string]any{"kb_id": nil}, a.token)
	if resp.StatusCode != http.StatusOK || unbind["knowledge_base"] != nil {
		t.Fatalf("unbind: %d %v", resp.StatusCode, unbind)
	}
	if unbind["agent"].(map[string]any)["kb_id"] != nil {
		t.Fatalf("unbind agent payload: %v", unbind)
	}

	resp, reset := a.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases/"+kbID+"/reset", map[string]any{
		"embedding_provider": "jina",
		"embedding_model":    "jina-embeddings-v2-base-en",
		"embedding_base_url": "https://api.jina.ai/v1",
		"embedding_api_key":  "rotated-key",
	}, a.token)
	if resp.StatusCode != http.StatusOK || reset["status"] != "active" || reset["kb_id"] != kbID {
		t.Fatalf("reset KB: %d %v", resp.StatusCode, reset)
	}
	if reset["requeued_documents"].(float64) != 0 {
		t.Fatalf("reset requeued docs: %v", reset)
	}
	resp, detail = a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID, nil, a.token)
	if resp.StatusCode != http.StatusOK || detail["embedding_model"] != "jina-embeddings-v2-base-en" || detail["embedding_dimension"].(float64) != 4 {
		t.Fatalf("KB after reset: %d %v", resp.StatusCode, detail)
	}

	resp, deleted := a.requestJSON(t, http.MethodDelete, "/api/v1/knowledge-bases/"+kbID, nil, a.token)
	if resp.StatusCode != http.StatusOK || deleted["deleted"] != true {
		t.Fatalf("delete KB: %d %v", resp.StatusCode, deleted)
	}
	resp, _ = a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID, nil, a.token)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted KB status=%d", resp.StatusCode)
	}
}

func TestKBFilesURLsIndexAndLegacyAliases(t *testing.T) {
	a := kbNewRouteTestAPI(t)
	a.register(t)
	agent := a.createAgent(t, "Source Bot")
	agentID := agent["id"].(string)
	kbID := kbTestCreateKB(t, a, "Sources KB")
	resp, _ := a.requestJSON(t, http.MethodPut, "/api/v1/agents/"+agentID+"/knowledge-base", map[string]any{"kb_id": kbID}, a.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bind status=%d", resp.StatusCode)
	}

	resp, upload := kbTestUploadMultipart(t, a, "/api/v1/knowledge-bases/"+kbID+"/files:upload", []kbTestUploadFile{{
		name:    "CON.txt",
		content: []byte("This document has enough readable text for the parser to produce at least one chunk."),
	}})
	if resp.StatusCode != http.StatusOK || upload["uploaded"].(float64) != 1 || upload["failed"].(float64) != 0 {
		t.Fatalf("upload: %d %v", resp.StatusCode, upload)
	}
	uploadedFile := upload["files"].([]any)[0].(map[string]any)
	fileID := uploadedFile["id"].(string)
	if uploadedFile["status"] != "processing" || uploadedFile["processing_stage"] != "uploaded" {
		t.Fatalf("upload response item: %v", uploadedFile)
	}
	if uploadedFile["filename"] != "_CON.txt" {
		t.Fatalf("sanitised filename: %v", uploadedFile)
	}

	resp, files := a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/files:list", nil, a.token)
	if resp.StatusCode != http.StatusOK || files["total"].(float64) != 1 {
		t.Fatalf("files:list: %d %v", resp.StatusCode, files)
	}
	listedFile := files["files"].([]any)[0].(map[string]any)
	if listedFile["filename"] != "_CON.txt" {
		t.Fatalf("listed file: %v", listedFile)
	}

	resp, summary := a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/sources:summary", nil, a.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sources summary: %d %v", resp.StatusCode, summary)
	}
	if summary["files"].(map[string]any)["total"].(float64) != 1 {
		t.Fatalf("summary files: %v", summary)
	}

	resp, deleteResp := a.requestJSON(t, http.MethodDelete, "/api/v1/knowledge-bases/"+kbID+"/files:delete?file_id="+fileID, nil, a.token)
	if resp.StatusCode != http.StatusOK || deleteResp["success"] != true {
		t.Fatalf("files:delete: %d %v", resp.StatusCode, deleteResp)
	}
	resp, files = a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/files:list", nil, a.token)
	if resp.StatusCode != http.StatusOK || files["total"].(float64) != 0 {
		t.Fatalf("files after delete: %d %v", resp.StatusCode, files)
	}
	resp, upload = kbTestUploadMultipart(t, a, "/api/v1/knowledge-bases/"+kbID+"/files:upload", []kbTestUploadFile{{
		name: "again.txt", content: []byte("Second upload text that is long enough."),
	}})
	if resp.StatusCode != http.StatusOK || upload["uploaded"].(float64) != 1 {
		t.Fatalf("second upload: %d %v", resp.StatusCode, upload)
	}
	resp, clearedFiles := a.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases/"+kbID+"/files:clear_all", nil, a.token)
	if resp.StatusCode != http.StatusOK || clearedFiles["deleted_count"].(float64) != 1 {
		t.Fatalf("files:clear_all: %d %v", resp.StatusCode, clearedFiles)
	}
	resp, files = a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/files:list", nil, a.token)
	if resp.StatusCode != http.StatusOK || files["total"].(float64) != 0 {
		t.Fatalf("files after clear: %d %v", resp.StatusCode, files)
	}

	// Hold a rebuild lock so urls:create does not queue a real network fetch.
	acquired, reason := a.server.TaskLock.AcquireTask(kbID, crawler.TaskTypeIndexRebuild, "rebuild_guard")
	if !acquired {
		t.Fatalf("guard lock: %s", reason)
	}
	resp, createdURL := a.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases/"+kbID+"/urls:create", map[string]any{
		"urls": []string{"https://example.com/page"},
	}, a.token)
	a.server.TaskLock.ReleaseTask(kbID, "rebuild_guard")
	if resp.StatusCode != http.StatusOK || createdURL["total"].(float64) != 1 {
		t.Fatalf("urls:create: %d %v", resp.StatusCode, createdURL)
	}
	createdItem := createdURL["urls"].([]any)[0].(map[string]any)
	if createdItem["status"] != "pending" || createdItem["url"] != "https://example.com/page" {
		t.Fatalf("created url row: %v", createdItem)
	}
	if createdURL["job_id"] != nil || createdURL["auto_fetch_queued"] != false {
		t.Fatalf("urls:create should not queue while lock held: %v", createdURL)
	}
	urlID := int64(createdItem["id"].(float64))

	resp, urls := a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/urls:list", nil, a.token)
	if resp.StatusCode != http.StatusOK || urls["total"].(float64) != 1 {
		t.Fatalf("urls:list: %d %v", resp.StatusCode, urls)
	}
	resp, cancel := a.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases/"+kbID+"/urls:cancel", nil, a.token)
	if resp.StatusCode != http.StatusOK || cancel["cancelled"].(float64) != 0 {
		t.Fatalf("urls:cancel: %d %v", resp.StatusCode, cancel)
	}
	resp, deletedURL := a.requestJSON(t, http.MethodDelete, "/api/v1/knowledge-bases/"+kbID+"/urls:delete?url_id="+itoa(urlID), nil, a.token)
	if resp.StatusCode != http.StatusOK || deletedURL["success"] != true {
		t.Fatalf("urls:delete: %d %v", resp.StatusCode, deletedURL)
	}
	resp, urls = a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/urls:list", nil, a.token)
	if resp.StatusCode != http.StatusOK || urls["total"].(float64) != 0 {
		t.Fatalf("urls after delete: %d %v", resp.StatusCode, urls)
	}

	acquired, reason = a.server.TaskLock.AcquireTask(kbID, crawler.TaskTypeIndexRebuild, "rebuild_guard")
	if !acquired {
		t.Fatalf("guard lock 2: %s", reason)
	}
	resp, createdURL = a.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases/"+kbID+"/urls:create", map[string]any{
		"urls": []string{"https://example.com/clear-me"},
	}, a.token)
	a.server.TaskLock.ReleaseTask(kbID, "rebuild_guard")
	if resp.StatusCode != http.StatusOK || createdURL["total"].(float64) != 1 {
		t.Fatalf("urls:create 2: %d %v", resp.StatusCode, createdURL)
	}
	resp, clearedURLs := a.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases/"+kbID+"/urls:clear_all", nil, a.token)
	if resp.StatusCode != http.StatusOK || clearedURLs["deleted_count"].(float64) != 1 || clearedURLs["deleted_url_count"].(float64) != 1 {
		t.Fatalf("urls:clear_all: %d %v", resp.StatusCode, clearedURLs)
	}
	resp, urls = a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/urls:list", nil, a.token)
	if resp.StatusCode != http.StatusOK || urls["total"].(float64) != 0 {
		t.Fatalf("urls after clear: %d %v", resp.StatusCode, urls)
	}

	resp, status := a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/index:status", nil, a.token)
	if resp.StatusCode != http.StatusOK || status["kb_id"] != kbID || status["status"] != "idle" {
		t.Fatalf("index:status: %d %v", resp.StatusCode, status)
	}
	resp, rebuild := a.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases/"+kbID+"/index:rebuild", map[string]any{"force": false}, a.token)
	if resp.StatusCode != http.StatusOK || rebuild["status"] != "queued" || rebuild["job_id"] == "" {
		t.Fatalf("index:rebuild: %d %v", resp.StatusCode, rebuild)
	}
	// RunAsync is synchronous, so the rebuild has already released the lock.
	resp, status = a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/index:status", nil, a.token)
	if resp.StatusCode != http.StatusOK || status["status"] != "idle" {
		t.Fatalf("index:status after rebuild: %d %v", resp.StatusCode, status)
	}

	resp, legacySummary := a.requestJSON(t, http.MethodGet, "/api/v1/sources:summary?agent_id="+agentID, nil, a.token)
	if resp.StatusCode != http.StatusOK || legacySummary["files"].(map[string]any)["total"].(float64) != 0 {
		t.Fatalf("legacy sources summary: %d %v", resp.StatusCode, legacySummary)
	}
	resp, legacyURLs := a.requestJSON(t, http.MethodGet, "/api/v1/urls:list?agent_id="+agentID, nil, a.token)
	if resp.StatusCode != http.StatusOK || legacyURLs["total"].(float64) != 0 {
		t.Fatalf("legacy urls list: %d %v", resp.StatusCode, legacyURLs)
	}
	resp, legacyFiles := a.requestJSON(t, http.MethodGet, "/api/v1/files:list?agent_id="+agentID, nil, a.token)
	if resp.StatusCode != http.StatusOK || legacyFiles["total"].(float64) != 0 {
		t.Fatalf("legacy files list: %d %v", resp.StatusCode, legacyFiles)
	}
	resp, legacyStatus := a.requestJSON(t, http.MethodGet, "/api/v1/index:status?agent_id="+agentID, nil, a.token)
	if resp.StatusCode != http.StatusOK || legacyStatus["agent_id"] != agentID || legacyStatus["status"] != "idle" {
		t.Fatalf("legacy index status: %d %v", resp.StatusCode, legacyStatus)
	}
	resp, legacyInfo := a.requestJSON(t, http.MethodGet, "/api/v1/index:info?agent_id="+agentID, nil, a.token)
	if resp.StatusCode != http.StatusOK || legacyInfo["agent_id"] != agentID || legacyInfo["index_exists"] != true {
		t.Fatalf("legacy index info: %d %v", resp.StatusCode, legacyInfo)
	}

	unbound := a.createAgent(t, "Unbound Bot")
	unboundID := unbound["id"].(string)
	resp, unboundPayload := a.requestJSON(t, http.MethodGet, "/api/v1/files:list?agent_id="+unboundID, nil, a.token)
	if resp.StatusCode != http.StatusConflict || !strings.Contains(strings.ToLower(unboundPayload["detail"].(string)), "knowledge base") {
		t.Fatalf("unbound legacy alias: %d %v", resp.StatusCode, unboundPayload)
	}
}

func TestQACRUDMatchImportReviseAndFromMessage(t *testing.T) {
	a := kbNewRouteTestAPI(t)
	a.register(t)
	agent := a.createAgent(t, "QA Bot")
	agentID := agent["id"].(string)
	kbID := kbTestCreateKB(t, a, "QA KB")
	resp, _ := a.requestJSON(t, http.MethodPut, "/api/v1/agents/"+agentID+"/knowledge-base", map[string]any{"kb_id": kbID}, a.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bind status=%d", resp.StatusCode)
	}

	question := "请问你们的退款窗口是多长时间呢？需要注意什么？"
	answer := "收货后 30 天内可无理由退款。"
	resp, created := a.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases/"+kbID+"/qa-items", map[string]any{
		"question": question,
		"answer":   answer,
		"keywords": []string{"退款", "Refund"},
	}, a.token)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create QA: %d %v", resp.StatusCode, created)
	}
	qaID := created["id"].(string)
	if created["question"] != question || created["enabled"] != true || created["hits"].(float64) != 0 || created["source"] != "manual" {
		t.Fatalf("created QA payload: %v", created)
	}
	keywords := created["keywords"].([]any)
	if len(keywords) != 2 || keywords[0] != "退款" || keywords[1] != "refund" {
		t.Fatalf("created QA keywords: %v", created["keywords"])
	}

	resp, listed := a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/qa-items", nil, a.token)
	if resp.StatusCode != http.StatusOK || listed["total"].(float64) != 1 {
		t.Fatalf("list QA: %d %v", resp.StatusCode, listed)
	}

	resp, matched := a.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases/"+kbID+"/qa-items:match", map[string]any{
		"message": "我要申请退款，怎么操作？",
	}, a.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("match QA: %d %v", resp.StatusCode, matched)
	}
	matchedItem, _ := matched["matched"].(map[string]any)
	if matchedItem == nil || matchedItem["id"] != qaID {
		t.Fatalf("match payload: %v", matched)
	}
	matchedKeywords := matched["matched_keywords"].([]any)
	if len(matchedKeywords) != 1 || matchedKeywords[0] != "退款" {
		t.Fatalf("matched keywords: %v", matched)
	}

	resp, updated := a.requestJSON(t, http.MethodPut, "/api/v1/knowledge-bases/"+kbID+"/qa-items/"+qaID, map[string]any{
		"answer": "退款窗口为 15 天。", "keywords": []string{"退货"},
	}, a.token)
	if resp.StatusCode != http.StatusOK || updated["answer"] != "退款窗口为 15 天。" {
		t.Fatalf("update QA: %d %v", resp.StatusCode, updated)
	}
	resp, updated = a.requestJSON(t, http.MethodPut, "/api/v1/knowledge-bases/"+kbID+"/qa-items/"+qaID, map[string]any{
		"answer": "退款窗口为 7 天。",
	}, a.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("answer-only update: %d %v", resp.StatusCode, updated)
	}
	updatedKeywords := updated["keywords"].([]any)
	if len(updatedKeywords) != 1 || updatedKeywords[0] != "退货" {
		t.Fatalf("keywords must survive answer-only edit: %v", updated)
	}

	resp, imported := a.requestJSON(t, http.MethodPost, "/api/v1/knowledge-bases/"+kbID+"/qa-items:import", map[string]any{
		"items": []map[string]any{
			{"question": question, "answer": "修正后的退款答案。"},
			{"question": "你们支持哪些付款方式呢？请逐一说明。", "answer": "微信和支付宝。"},
			{"question": "   ", "answer": "没有问题的回答"},
		},
	}, a.token)
	if resp.StatusCode != http.StatusOK || imported["created"].(float64) != 1 || imported["skipped"].(float64) != 2 {
		t.Fatalf("import QA: %d %v", resp.StatusCode, imported)
	}
	resp, listed = a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/qa-items", nil, a.token)
	if resp.StatusCode != http.StatusOK || listed["total"].(float64) != 2 {
		t.Fatalf("list after import: %d %v", resp.StatusCode, listed)
	}

	resp, deleted := a.requestJSON(t, http.MethodDelete, "/api/v1/knowledge-bases/"+kbID+"/qa-items/"+qaID, nil, a.token)
	if resp.StatusCode != http.StatusOK || deleted["deleted"] != true || deleted["id"] != qaID {
		t.Fatalf("delete QA: %d %v", resp.StatusCode, deleted)
	}
	resp, listed = a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/qa-items", nil, a.token)
	if resp.StatusCode != http.StatusOK || listed["total"].(float64) != 1 {
		t.Fatalf("list after delete: %d %v", resp.StatusCode, listed)
	}

	nowText := formatDBTime(time.Now().UTC())
	if _, err := a.db.Exec(`INSERT INTO chat_sessions (id, agent_id, session_id, status, mode, message_count, created_at, updated_at)
		VALUES ('sess_qa_revise', ?, 'pub_revise', 'active', 'ai', 1, ?, ?)`, agentID, nowText, nowText); err != nil {
		t.Fatal(err)
	}
	reviseQuestion := "请问你们的退货流程是怎样的呢？请详细说明。"
	result, err := a.db.Exec(`INSERT INTO chat_messages (session_id, role, content, mode, created_at)
		VALUES ('sess_qa_revise', 'user', ?, 'ai', ?)`, reviseQuestion, nowText)
	if err != nil {
		t.Fatal(err)
	}
	userMessageID, _ := result.LastInsertId()
	resp, revised := a.requestJSON(t, http.MethodPost, "/api/v1/admin/sessions/sess_qa_revise/revise-answer", map[string]any{
		"answer": "修订后的退货答案。",
	}, a.token)
	if resp.StatusCode != http.StatusOK || revised["replaced"] != false {
		t.Fatalf("revise-answer: %d %v", resp.StatusCode, revised)
	}
	revisedItem := revised["qa_item"].(map[string]any)
	if revisedItem["question"] != reviseQuestion || revisedItem["source"] != "revise" || revisedItem["source_message_id"].(float64) != float64(userMessageID) {
		t.Fatalf("revised item: %v", revisedItem)
	}
	revisedID := revisedItem["id"].(string)
	resp, revisedAgain := a.requestJSON(t, http.MethodPost, "/api/v1/admin/sessions/sess_qa_revise/revise-answer", map[string]any{
		"answer": "第二次修订的退货答案。",
	}, a.token)
	if resp.StatusCode != http.StatusOK || revisedAgain["replaced"] != true {
		t.Fatalf("revise-answer again: %d %v", resp.StatusCode, revisedAgain)
	}
	revisedAgainItem := revisedAgain["qa_item"].(map[string]any)
	if revisedAgainItem["id"] != revisedID || revisedAgainItem["answer"] != "第二次修订的退货答案。" {
		t.Fatalf("revised again item: %v", revisedAgainItem)
	}

	if _, err := a.db.Exec(`INSERT INTO chat_sessions (id, agent_id, session_id, status, mode, message_count, created_at, updated_at)
		VALUES ('sess_qa_msg', ?, 'pub_msg', 'active', 'ai', 2, ?, ?)`, agentID, nowText, nowText); err != nil {
		t.Fatal(err)
	}
	fromQuestion := "你们支持哪些支付方式呢？请列举一下。"
	if _, err := a.db.Exec(`INSERT INTO chat_messages (session_id, role, content, mode, created_at)
		VALUES ('sess_qa_msg', 'user', ?, 'ai', ?)`, fromQuestion, nowText); err != nil {
		t.Fatal(err)
	}
	result, err = a.db.Exec(`INSERT INTO chat_messages (session_id, role, content, mode, created_at)
		VALUES ('sess_qa_msg', 'assistant', ?, 'ai', ?)`, "助手原话：支持微信和支付宝。", nowText)
	if err != nil {
		t.Fatal(err)
	}
	assistantMessageID, _ := result.LastInsertId()
	resp, fromMessage := a.requestJSON(t, http.MethodPost, "/api/v1/admin/qa/from-message/"+itoa(assistantMessageID), nil, a.token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("from-message: %d %v", resp.StatusCode, fromMessage)
	}
	fromItem := fromMessage["qa_item"].(map[string]any)
	if fromItem["question"] != fromQuestion || fromItem["answer"] != "助手原话：支持微信和支付宝。" ||
		fromItem["source"] != "unanswered" || fromItem["source_message_id"].(float64) != float64(assistantMessageID) {
		t.Fatalf("from-message item: %v", fromItem)
	}
	resp, nonAssistant := a.requestJSON(t, http.MethodPost, "/api/v1/admin/qa/from-message/"+itoa(userMessageID), nil, a.token)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("from-message non-assistant: %d %v", resp.StatusCode, nonAssistant)
	}
	resp, _ = a.requestJSON(t, http.MethodPost, "/api/v1/admin/qa/from-message/999999", nil, a.token)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("from-message unknown status=%d", resp.StatusCode)
	}
	resp, listed = a.requestJSON(t, http.MethodGet, "/api/v1/knowledge-bases/"+kbID+"/qa-items", nil, a.token)
	if resp.StatusCode != http.StatusOK || listed["total"].(float64) != 3 {
		t.Fatalf("final QA list: %d %v", resp.StatusCode, listed)
	}

}
