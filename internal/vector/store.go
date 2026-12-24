// Package vector provides per-knowledge-base vector storage with a built-in
// SQLite backend and an optional Qdrant REST backend.
package vector

import (
	"context"
	"strings"
)

// Point is a stored vector with its payload.
type Point struct {
	ID      string
	Vector  []float32
	Payload map[string]any
}

// SearchHit is one search result ordered by descending Score.
type SearchHit struct {
	ID      string
	Score   float64
	Payload map[string]any
}

// Store is the vector backend contract shared by SQLiteStore and QdrantStore.
type Store interface {
	EnsureCollection(ctx context.Context, kbID string, dimension int) (string, error)
	EnsureQACollection(ctx context.Context, kbID string, dimension int) (string, error)
	DeleteCollection(ctx context.Context, kbID string) error
	DeleteQACollection(ctx context.Context, kbID string) error
	BatchUpsertPoints(ctx context.Context, kbID string, points []Point, batchSize int) (int, error)
	UpsertQAPoint(ctx context.Context, kbID, qaID string, vector []float32, payload map[string]any) error
	SetQAPayload(ctx context.Context, kbID, qaID string, payload map[string]any) (bool, error)
	DeletePointsByDocID(ctx context.Context, kbID, docID string) error
	DeleteQAPoint(ctx context.Context, kbID, qaID string) error
	SearchKB(ctx context.Context, kbID string, queryVector []float32, topK int) ([]SearchHit, error)
	SearchQA(ctx context.Context, kbID string, queryVector []float32, topK int) ([]SearchHit, error)
	HealthCheck(ctx context.Context) error
}

// ShortCollectionSuffix mirrors Python's _short_collection_suffix: remove
// hyphens when the id contains one, then keep the first 12 characters.
func ShortCollectionSuffix(kbID string) string {
	value := kbID
	if strings.Contains(value, "-") {
		value = strings.ReplaceAll(value, "-", "")
	}
	if len(value) > 12 {
		value = value[:12]
	}
	return value
}

// KBCollectionName returns the collection name for a KB's document chunks.
func KBCollectionName(kbID string) string {
	return "kb_" + ShortCollectionSuffix(kbID)
}

// QACollectionName returns the collection name for a KB's curated Q&A index.
func QACollectionName(kbID string) string {
	return "qa_" + ShortCollectionSuffix(kbID)
}

// FallbackEmbeddingDimension mirrors get_embedding_dimension. It is only a
// migration/fallback mapping; live paths pass the measured vector width.
func FallbackEmbeddingDimension(model string) int {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "jina-embeddings-v2-base-en"):
		return 768
	case strings.Contains(m, "text-embedding-3-large"):
		return 3072
	case strings.Contains(m, "text-embedding-3-small") || strings.Contains(m, "ada"):
		return 1536
	case strings.Contains(m, "bge-m3") || strings.Contains(m, "bge_m3"):
		return 1024
	case strings.Contains(m, "granite-embedding-97m"):
		return 384
	case strings.Contains(m, "jina"):
		return 1024
	default:
		return 1024
	}
}
