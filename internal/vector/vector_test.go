package vector

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/db"
)

func newTestSQLiteStore(t *testing.T) *SQLiteStore {
	t.Helper()
	conn, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := db.CreateSchema(context.Background(), conn); err != nil {
		t.Fatalf("CreateSchema: %v", err)
	}
	return NewSQLiteStore(conn)
}

func TestCollectionNamingAndDimensions(t *testing.T) {
	if got := ShortCollectionSuffix("abc-def-1234567890"); got != "abcdef123456" {
		t.Fatalf("suffix = %q", got)
	}
	if got := ShortCollectionSuffix("abcdef1234567890"); got != "abcdef123456" {
		t.Fatalf("hyphen-free suffix = %q", got)
	}
	if got := KBCollectionName("kb-1234-5678-9012"); got != "kb_kb1234567890" {
		// first 12 hyphen-free chars are "kb1234567890"
		t.Fatalf("kb collection = %q", got)
	}
	if got := QACollectionName("abc-def-1234567890"); got != "qa_abcdef123456" {
		t.Fatalf("qa collection = %q", got)
	}
	cases := map[string]int{
		"jina-embeddings-v2-base-en": 768,
		"text-embedding-3-large":     3072,
		"text-embedding-3-small":     1536,
		"text-embedding-ada-002":     1536,
		"BAAI/bge-m3":                1024,
		"bge_m3":                     1024,
		"granite-embedding-97m":      384,
		"jina-embeddings-v3":         1024,
		"unknown":                    1024,
	}
	for model, want := range cases {
		if got := FallbackEmbeddingDimension(model); got != want {
			t.Errorf("FallbackEmbeddingDimension(%q) = %d, want %d", model, got, want)
		}
	}
}

func TestSQLiteStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := newTestSQLiteStore(t)

	name, err := store.EnsureCollection(ctx, "kb-one", 3)
	if err != nil {
		t.Fatalf("EnsureCollection: %v", err)
	}
	if name != "kb_kbone" {
		t.Fatalf("collection name = %q", name)
	}
	if _, err := store.EnsureCollection(ctx, "kb-one", 3); err != nil {
		t.Fatalf("idempotent EnsureCollection: %v", err)
	}
	if _, err := store.EnsureCollection(ctx, "kb-one", 4); err == nil ||
		!strings.Contains(err.Error(), "has dimension") ||
		!strings.Contains(err.Error(), "use reset") {
		t.Fatalf("dimension mismatch err = %v", err)
	}

	points := []Point{
		{ID: "p1", Vector: []float32{1, 0, 0}, Payload: map[string]any{"doc_id": "d1", "text": "one"}},
		{ID: "p2", Vector: []float32{0.8, 0.2, 0}, Payload: map[string]any{"doc_id": "d1", "text": "two"}},
		{ID: "p3", Vector: []float32{0, 1, 0}, Payload: map[string]any{"doc_id": "d2", "text": "three"}},
	}
	count, err := store.BatchUpsertPoints(ctx, "kb-one", points, 2)
	if err != nil {
		t.Fatalf("BatchUpsertPoints: %v", err)
	}
	if count != 3 {
		t.Fatalf("upsert count = %d", count)
	}

	hits, err := store.SearchKB(ctx, "kb-one", []float32{1, 0, 0}, 2)
	if err != nil {
		t.Fatalf("SearchKB: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("hits len = %d", len(hits))
	}
	if hits[0].ID != "p1" || hits[1].ID != "p2" {
		t.Fatalf("unexpected ordering: %+v", hits)
	}
	if hits[0].Score < 0.999 {
		t.Fatalf("p1 score = %v", hits[0].Score)
	}
	if hits[0].Payload["text"] != "one" {
		t.Fatalf("payload = %v", hits[0].Payload)
	}

	// Missing collection is empty, not an error.
	empty, err := store.SearchKB(ctx, "missing", []float32{1, 0, 0}, 5)
	if err != nil || len(empty) != 0 {
		t.Fatalf("missing search = %v, %v", empty, err)
	}

	if err := store.DeletePointsByDocID(ctx, "kb-one", "d1"); err != nil {
		t.Fatalf("DeletePointsByDocID: %v", err)
	}
	hits, err = store.SearchKB(ctx, "kb-one", []float32{1, 0, 0}, 10)
	if err != nil {
		t.Fatalf("SearchKB after delete: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != "p3" {
		t.Fatalf("hits after doc delete = %+v", hits)
	}

	// QA collection lifecycle.
	if _, err := store.EnsureQACollection(ctx, "kb-one", 3); err != nil {
		t.Fatalf("EnsureQACollection: %v", err)
	}
	if err := store.UpsertQAPoint(ctx, "kb-one", "qa1", []float32{0, 0, 1}, map[string]any{"question": "q"}); err != nil {
		t.Fatalf("UpsertQAPoint: %v", err)
	}
	qaHits, err := store.SearchQA(ctx, "kb-one", []float32{0, 0, 1}, 1)
	if err != nil || len(qaHits) != 1 || qaHits[0].ID != "qa1" {
		t.Fatalf("SearchQA = %+v, %v", qaHits, err)
	}
	updated, err := store.SetQAPayload(ctx, "kb-one", "qa1", map[string]any{"question": "q2"})
	if err != nil || !updated {
		t.Fatalf("SetQAPayload = %v, %v", updated, err)
	}
	updated, err = store.SetQAPayload(ctx, "kb-one", "missing", map[string]any{"question": "x"})
	if err != nil || updated {
		t.Fatalf("SetQAPayload missing = %v, %v", updated, err)
	}
	qaHits, _ = store.SearchQA(ctx, "kb-one", []float32{0, 0, 1}, 1)
	if qaHits[0].Payload["question"] != "q2" {
		t.Fatalf("updated payload = %v", qaHits[0].Payload)
	}
	if err := store.DeleteQAPoint(ctx, "kb-one", "qa1"); err != nil {
		t.Fatalf("DeleteQAPoint: %v", err)
	}
	if err := store.DeleteQAPoint(ctx, "kb-one", "qa1"); err != nil {
		t.Fatalf("idempotent DeleteQAPoint: %v", err)
	}
	if err := store.DeleteCollection(ctx, "kb-one"); err != nil {
		t.Fatalf("DeleteCollection: %v", err)
	}
	if err := store.DeleteCollection(ctx, "kb-one"); err != nil {
		t.Fatalf("idempotent DeleteCollection: %v", err)
	}
	if err := store.DeleteQACollection(ctx, "kb-one"); err != nil {
		t.Fatalf("DeleteQACollection: %v", err)
	}
	if err := store.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}
}

func TestSQLiteStoreZeroVectorSafe(t *testing.T) {
	ctx := context.Background()
	store := newTestSQLiteStore(t)
	if _, err := store.EnsureCollection(ctx, "kb-zero", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BatchUpsertPoints(ctx, "kb-zero", []Point{
		{ID: "z", Vector: []float32{0, 0}},
	}, 0); err != nil {
		t.Fatal(err)
	}
	hits, err := store.SearchKB(ctx, "kb-zero", []float32{1, 0}, 5)
	if err != nil || len(hits) != 1 || hits[0].Score != 0 {
		t.Fatalf("zero vector search = %+v, %v", hits, err)
	}
}

func TestQdrantStoreREST(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	requests := make([]string, 0)
	exists := map[string]bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		mu.Unlock()
		if r.Header.Get("api-key") != "secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			_, _ = io.WriteString(w, "ok")
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/collections/"):
			name := strings.TrimPrefix(r.URL.Path, "/collections/")
			if !exists[name] {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"status":{"error":"not found"}}`)
				return
			}
			body, _ := json.Marshal(map[string]any{
				"result": map[string]any{
					"config": map[string]any{
						"params": map[string]any{
							"vectors": map[string]any{"size": 3, "distance": "Cosine"},
						},
					},
				},
			})
			_, _ = w.Write(body)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/collections/") && !strings.HasSuffix(r.URL.Path, "/points"):
			name := strings.TrimPrefix(r.URL.Path, "/collections/")
			exists[name] = true
			_, _ = io.WriteString(w, `{"result":true,"status":"ok"}`)
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/points"):
			_, _ = io.WriteString(w, `{"result":{"status":"completed"},"status":"ok"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/points/query"):
			_, _ = io.WriteString(w, `{"result":{"points":[`+
				`{"id":"p2","score":0.5,"payload":{"doc_id":"d2"}},`+
				`{"id":"p1","score":0.9,"payload":{"doc_id":"d1"}}]}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/points/payload"):
			_, _ = io.WriteString(w, `{"result":{"status":"completed"}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/points/delete"):
			_, _ = io.WriteString(w, `{"result":{"status":"completed"}}`)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/collections/"):
			name := strings.TrimPrefix(r.URL.Path, "/collections/")
			if !exists[name] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(exists, name)
			_, _ = io.WriteString(w, `{"result":true}`)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
		}
	}))
	defer server.Close()

	cfg := &config.Config{QdrantURL: server.URL, QdrantAPIKey: "secret", QdrantTimeout: 5}
	store := NewQdrantStore(cfg)

	if err := store.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}
	name, err := store.EnsureCollection(ctx, "abc-def-1234567890", 3)
	if err != nil {
		t.Fatalf("EnsureCollection create: %v", err)
	}
	if name != "kb_abcdef123456" {
		t.Fatalf("name = %q", name)
	}
	if _, err := store.EnsureCollection(ctx, "abc-def-1234567890", 3); err != nil {
		t.Fatalf("EnsureCollection existing: %v", err)
	}
	if _, err := store.EnsureCollection(ctx, "abc-def-1234567890", 4); err == nil ||
		!strings.Contains(err.Error(), "has dimension") {
		t.Fatalf("dimension mismatch err = %v", err)
	}

	count, err := store.BatchUpsertPoints(ctx, "abc-def-1234567890", []Point{
		{ID: "p1", Vector: []float32{1, 0, 0}, Payload: map[string]any{"doc_id": "d1"}},
		{ID: "p2", Vector: []float32{0, 1, 0}, Payload: map[string]any{"doc_id": "d2"}},
	}, 1)
	if err != nil || count != 2 {
		t.Fatalf("BatchUpsertPoints = %d, %v", count, err)
	}
	if err := store.UpsertQAPoint(ctx, "abc-def-1234567890", "qa1", []float32{0, 0, 1}, map[string]any{"q": "a"}); err != nil {
		t.Fatalf("UpsertQAPoint: %v", err)
	}
	ok, err := store.SetQAPayload(ctx, "abc-def-1234567890", "qa1", map[string]any{"q": "b"})
	if err != nil || !ok {
		t.Fatalf("SetQAPayload = %v, %v", ok, err)
	}
	if err := store.DeletePointsByDocID(ctx, "abc-def-1234567890", "d1"); err != nil {
		t.Fatalf("DeletePointsByDocID: %v", err)
	}
	if err := store.DeleteQAPoint(ctx, "abc-def-1234567890", "qa1"); err != nil {
		t.Fatalf("DeleteQAPoint: %v", err)
	}

	hits, err := store.SearchKB(ctx, "abc-def-1234567890", []float32{1, 0, 0}, 1)
	if err != nil {
		t.Fatalf("SearchKB: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != "p1" || hits[0].Score != 0.9 {
		t.Fatalf("hits = %+v", hits)
	}
	if _, err := store.SearchQA(ctx, "abc-def-1234567890", []float32{1, 0, 0}, 3); err != nil {
		t.Fatalf("SearchQA: %v", err)
	}
	if err := store.DeleteCollection(ctx, "abc-def-1234567890"); err != nil {
		t.Fatalf("DeleteCollection: %v", err)
	}
	if err := store.DeleteCollection(ctx, "abc-def-1234567890"); err != nil {
		t.Fatalf("idempotent DeleteCollection: %v", err)
	}
	if err := store.DeleteQACollection(ctx, "abc-def-1234567890"); err != nil {
		t.Fatalf("DeleteQACollection: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(requests, " | ")
	for _, want := range []string{
		"GET /healthz",
		"PUT /collections/kb_abcdef123456?",
		"PUT /collections/kb_abcdef123456/points?wait=true",
		"POST /collections/kb_abcdef123456/points/query",
		"POST /collections/qa_abcdef123456/points/payload?wait=true",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("requests missing %q in %s", want, joined)
		}
	}
}

func TestQdrantStoreSetPayloadMissingReturnsFalse(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	store := NewQdrantStore(&config.Config{QdrantURL: server.URL})
	ok, err := store.SetQAPayload(ctx, "kb", "qa", map[string]any{"a": 1})
	if err != nil || ok {
		t.Fatalf("SetQAPayload missing = %v, %v", ok, err)
	}
	hits, err := store.SearchKB(ctx, "kb", []float32{1}, 3)
	if err != nil || len(hits) != 0 {
		t.Fatalf("SearchKB missing = %+v, %v", hits, err)
	}
}

func TestNewStoreFactory(t *testing.T) {
	store := NewStore(&config.Config{VectorBackend: "sqlite"}, nil)
	if _, ok := store.(*SQLiteStore); !ok {
		t.Fatalf("sqlite factory returned %T", store)
	}
	store = NewStore(&config.Config{VectorBackend: "QDRANT", QdrantURL: "http://example"}, nil)
	if _, ok := store.(*QdrantStore); !ok {
		t.Fatalf("qdrant factory returned %T", store)
	}
	if _, ok := NewStore(nil, nil).(*SQLiteStore); !ok {
		t.Fatalf("nil config did not default to sqlite")
	}
}
