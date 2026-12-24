package kb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"math"

	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/docparse"
	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/vector"
)

// RetrievedChunk is one chunk returned from a KB retrieval query.
type RetrievedChunk struct {
	Text        string  `json:"text"`
	DocID       string  `json:"doc_id"`
	ChunkIndex  int     `json:"chunk_index"`
	Score       float64 `json:"score"`
	Filename    string  `json:"filename"`
	SourceType  string  `json:"source_type"`
	SourceURL   string  `json:"source_url"`
	SourceTitle string  `json:"source_title"`
}

// RetrievalService resolves an agent's bound KB and searches its collection.
type RetrievalService struct {
	sqlDB            *sql.DB
	vec              vector.Store
	enc              *crypto.Encryptor
	EmbedFn          EmbedFunc
	DefaultThreshold float64
}

// NewRetrievalService builds a RetrievalService with the production defaults.
func NewRetrievalService(sqlDB *sql.DB, vec vector.Store, enc *crypto.Encryptor) *RetrievalService {
	return &RetrievalService{
		sqlDB:            sqlDB,
		vec:              vec,
		enc:              enc,
		EmbedFn:          docparse.EmbedTexts,
		DefaultThreshold: 0.6,
	}
}

func payloadString(payload map[string]any, key, fallback string) string {
	if payload == nil {
		return fallback
	}
	value, ok := payload[key]
	if !ok || value == nil {
		return fallback
	}
	switch typed := value.(type) {
	case string:
		return typed
	case []byte:
		return string(typed)
	default:
		return fallback
	}
}

func payloadInt(payload map[string]any, key string, fallback int) int {
	if payload == nil {
		return fallback
	}
	value, ok := payload[key]
	if !ok || value == nil {
		return fallback
	}
	switch typed := value.(type) {
	case int:
		return typed
	case int32:
		return int(typed)
	case int64:
		return int(typed)
	case float32:
		return int(typed)
	case float64:
		return int(typed)
	case json.Number:
		if n, err := typed.Int64(); err == nil {
			return int(n)
		}
	}
	return fallback
}

// Retrieve returns the top-K chunks for an agent's bound KB above the
// effective similarity threshold. Missing agents/KBs and embedding failures
// return an empty slice so chat never fails on retrieval.
func (s *RetrievalService) Retrieve(ctx context.Context, agentID, query string, topK int, threshold *float64) ([]RetrievedChunk, error) {
	empty := []RetrievedChunk{}
	if agentID == "" {
		return empty, nil
	}
	row := s.sqlDB.QueryRowContext(ctx,
		`SELECT a.similarity_threshold, a.kb_id,
		        kb.id, kb.embedding_provider, kb.embedding_model,
		        kb.embedding_base_url, kb.embedding_api_key, kb.embedding_dimension
		 FROM agents a
		 LEFT JOIN knowledge_bases kb ON a.kb_id = kb.id
		 WHERE a.id = ? LIMIT 1`,
		agentID,
	)
	var agentThreshold sql.NullFloat64
	var agentKBID, kbID, provider, model, baseURL, apiKey sql.NullString
	var dimension sql.NullInt64
	err := row.Scan(&agentThreshold, &agentKBID, &kbID, &provider, &model, &baseURL, &apiKey, &dimension)
	if errors.Is(err, sql.ErrNoRows) {
		return empty, nil
	}
	if err != nil {
		return nil, err
	}
	if !agentKBID.Valid || agentKBID.String == "" || !kbID.Valid || kbID.String == "" {
		return empty, nil
	}
	kb := &models.KnowledgeBase{
		ID:                kbID.String,
		EmbeddingProvider: provider.String,
		EmbeddingModel:    model.String,
	}
	if baseURL.Valid {
		v := baseURL.String
		kb.EmbeddingBaseURL = &v
	}
	if apiKey.Valid {
		v := apiKey.String
		kb.EmbeddingAPIKey = &v
	}
	if dimension.Valid {
		v := int(dimension.Int64)
		kb.EmbeddingDimension = &v
	}
	base := ""
	if kb.EmbeddingBaseURL != nil {
		base = *kb.EmbeddingBaseURL
	}
	embedFn := s.EmbedFn
	if embedFn == nil {
		embedFn = docparse.EmbedTexts
	}
	vectors, err := embedFn(ctx, []string{query}, kb.EmbeddingModel, base, GetEmbeddingAPIKey(kb, s.enc))
	if err != nil {
		log.Printf("KB retrieval: query embed failed for agent=%s: %v", agentID, err)
		return empty, nil
	}
	if len(vectors) == 0 || len(vectors[0]) == 0 {
		return empty, nil
	}
	if topK <= 0 {
		return empty, nil
	}
	if s.vec == nil {
		return nil, errors.New("vector store not configured")
	}
	hits, err := s.vec.SearchKB(ctx, kb.ID, vectors[0], topK*2)
	if err != nil {
		return nil, err
	}
	effective := s.DefaultThreshold
	if effective <= 0 {
		effective = 0.6
	}
	if agentThreshold.Valid {
		effective = agentThreshold.Float64
	}
	if threshold != nil {
		effective = *threshold
	}
	results := make([]RetrievedChunk, 0, topK)
	for _, hit := range hits {
		if hit.Score < effective {
			continue
		}
		payload := hit.Payload
		results = append(results, RetrievedChunk{
			Text:        payloadString(payload, "text", ""),
			DocID:       payloadString(payload, "doc_id", ""),
			ChunkIndex:  payloadInt(payload, "chunk_index", 0),
			Score:       math.Round(hit.Score*10000) / 10000,
			Filename:    payloadString(payload, "filename", ""),
			SourceType:  payloadString(payload, "source_type", "file"),
			SourceURL:   payloadString(payload, "source_url", ""),
			SourceTitle: payloadString(payload, "source_title", ""),
		})
		if len(results) >= topK {
			break
		}
	}
	return results, nil
}
