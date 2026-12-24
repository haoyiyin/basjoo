package kb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log"
	"math"
	"strings"
	"time"

	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/docparse"
	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/vector"
)

const (
	// QASimilarityThreshold is the product default for curated pairs.
	QASimilarityThreshold = 0.75
	// QASearchLimit bounds how many curated hits can enter a prompt.
	QASearchLimit = 3
)

// QAEmbeddingHash is the SHA-256 hex digest of the text sent to the provider.
func QAEmbeddingHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// QAHit is one curated Q&A match.
type QAHit struct {
	QAID     string  `json:"qa_id"`
	Question string  `json:"question"`
	Answer   string  `json:"answer"`
	Score    float64 `json:"score"`
}

// QAService manages a KB's curated Q&A index.
type QAService struct {
	sqlDB   *sql.DB
	vec     vector.Store
	enc     *crypto.Encryptor
	EmbedFn EmbedFunc
}

// NewQAService builds a QAService with the production defaults.
func NewQAService(sqlDB *sql.DB, vec vector.Store, enc *crypto.Encryptor) *QAService {
	return &QAService{
		sqlDB:   sqlDB,
		vec:     vec,
		enc:     enc,
		EmbedFn: docparse.EmbedTexts,
	}
}

func qaPayload(item *models.QaItem) map[string]any {
	return map[string]any{
		"qa_id":    item.ID,
		"kb_id":    item.KBID,
		"question": item.Question,
		"answer":   item.Answer,
	}
}

func (s *QAService) loadKB(ctx context.Context, kbID string) (*models.KnowledgeBase, error) {
	row := s.sqlDB.QueryRowContext(ctx,
		`SELECT `+kbColumns+` FROM knowledge_bases WHERE id = ?`, kbID,
	)
	kb, err := scanKB(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return kb, err
}

// SyncItem embeds one pair and upserts its point. Disabled pairs delete their
// point. An unchanged question reuses the existing vector and only refreshes
// the payload, so answer-only edits cost no provider call.
func (s *QAService) SyncItem(ctx context.Context, item *models.QaItem) error {
	if item == nil {
		return errors.New("nil qa item")
	}
	if !item.Enabled {
		if s.vec != nil {
			_ = s.vec.DeleteQAPoint(ctx, item.KBID, item.ID)
		}
		return nil
	}
	newHash := QAEmbeddingHash(item.Question)
	if item.EmbeddingHash != nil && *item.EmbeddingHash == newHash {
		if s.vec != nil {
			if updated, err := s.vec.SetQAPayload(ctx, item.KBID, item.ID, qaPayload(item)); err == nil && updated {
				return nil
			}
		}
	}
	kb, err := s.loadKB(ctx, item.KBID)
	if err != nil {
		return err
	}
	if kb == nil {
		log.Printf("Q&A sync skipped: KB %s not found", item.KBID)
		return nil
	}
	model := kb.EmbeddingModel
	base := ""
	if kb.EmbeddingBaseURL != nil {
		base = *kb.EmbeddingBaseURL
	}
	embedFn := s.EmbedFn
	if embedFn == nil {
		embedFn = docparse.EmbedTexts
	}
	vectors, err := embedFn(ctx, []string{item.Question}, model, base, GetEmbeddingAPIKey(kb, s.enc))
	if err != nil {
		return err
	}
	if len(vectors) == 0 || len(vectors[0]) == 0 {
		log.Printf("Q&A sync skipped: embedding returned nothing for pair %s", item.ID)
		return nil
	}
	if s.vec == nil {
		return errors.New("vector store not configured")
	}
	dimension := len(vectors[0])
	if kb.EmbeddingDimension != nil && *kb.EmbeddingDimension > 0 {
		dimension = *kb.EmbeddingDimension
	}
	if _, err := s.vec.EnsureQACollection(ctx, item.KBID, dimension); err != nil {
		return err
	}
	if err := s.vec.UpsertQAPoint(ctx, item.KBID, item.ID, vectors[0], qaPayload(item)); err != nil {
		return err
	}
	if _, err := s.sqlDB.ExecContext(ctx,
		`UPDATE qa_items SET embedding_hash = ? WHERE id = ?`, newHash, item.ID,
	); err != nil {
		return err
	}
	hash := newHash
	item.EmbeddingHash = &hash
	return nil
}

// DeleteItem removes one pair's point, best-effort.
func (s *QAService) DeleteItem(ctx context.Context, item *models.QaItem) error {
	if item == nil || s.vec == nil {
		return nil
	}
	_ = s.vec.DeleteQAPoint(ctx, item.KBID, item.ID)
	return nil
}

// Search queries a KB's curated index. Provider/vector errors are swallowed as
// no hits so the chat path can never fail on Q&A availability.
func (s *QAService) Search(ctx context.Context, kbID, query string, threshold float64, limit int) []QAHit {
	empty := []QAHit{}
	if kbID == "" || strings.TrimSpace(query) == "" {
		return empty
	}
	if threshold <= 0 {
		threshold = QASimilarityThreshold
	}
	if limit <= 0 {
		limit = QASearchLimit
	}
	kb, err := s.loadKB(ctx, kbID)
	if err != nil {
		log.Printf("Q&A search failed to load KB %s: %v", kbID, err)
		return empty
	}
	if kb == nil {
		return empty
	}
	model := kb.EmbeddingModel
	base := ""
	if kb.EmbeddingBaseURL != nil {
		base = *kb.EmbeddingBaseURL
	}
	embedFn := s.EmbedFn
	if embedFn == nil {
		embedFn = docparse.EmbedTexts
	}
	vectors, err := embedFn(ctx, []string{query}, model, base, GetEmbeddingAPIKey(kb, s.enc))
	if err != nil {
		log.Printf("Q&A search embed failed for kb=%s: %v", kbID, err)
		return empty
	}
	if len(vectors) == 0 || len(vectors[0]) == 0 {
		return empty
	}
	if s.vec == nil {
		return empty
	}
	hits, err := s.vec.SearchQA(ctx, kbID, vectors[0], limit)
	if err != nil {
		log.Printf("Q&A search failed for kb=%s: %v", kbID, err)
		return empty
	}
	results := make([]QAHit, 0, limit)
	for _, hit := range hits {
		if hit.Score < threshold {
			continue
		}
		payload := hit.Payload
		qaID := payloadString(payload, "qa_id", hit.ID)
		if qaID == "" {
			qaID = hit.ID
		}
		results = append(results, QAHit{
			QAID:     qaID,
			Question: payloadString(payload, "question", ""),
			Answer:   payloadString(payload, "answer", ""),
			Score:    math.Round(hit.Score*10000) / 10000,
		})
		if len(results) >= limit {
			break
		}
	}
	return results
}

// RecordHit increments a pair's hit count and stamps last_hit_at.
func (s *QAService) RecordHit(ctx context.Context, qaID string) error {
	if qaID == "" {
		return nil
	}
	_, err := s.sqlDB.ExecContext(ctx,
		`UPDATE qa_items SET hits = COALESCE(hits, 0) + 1, last_hit_at = ? WHERE id = ?`,
		time.Now().UTC(), qaID,
	)
	return err
}

// MaxItemsReached reports whether a workspace has reached its curated Q&A cap,
// counted from the real rows rather than a counter column.
func (s *QAService) MaxItemsReached(ctx context.Context, workspaceID int64) (bool, error) {
	var maxItems sql.NullInt64
	err := s.sqlDB.QueryRowContext(ctx,
		`SELECT max_qa_items FROM workspace_quotas WHERE workspace_id = ?`, workspaceID,
	).Scan(&maxItems)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !maxItems.Valid {
		return false, nil
	}
	var used int
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(qa_items.id)
		 FROM qa_items
		 JOIN knowledge_bases ON knowledge_bases.id = qa_items.kb_id
		 WHERE knowledge_bases.workspace_id = ?`, workspaceID,
	).Scan(&used); err != nil {
		return false, err
	}
	return int64(used) >= maxItems.Int64, nil
}
