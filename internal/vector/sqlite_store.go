package vector

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

// SQLiteStore is the default built-in vector store. Vectors are stored as
// little-endian IEEE-754 float32 blobs in vector_points and searched with an
// exact cosine scan filtered by collection and kb_id.
type SQLiteStore struct {
	db *sql.DB
}

// NewSQLiteStore wraps an existing SQLite connection.
func NewSQLiteStore(db *sql.DB) *SQLiteStore {
	return &SQLiteStore{db: db}
}

func (s *SQLiteStore) ensureCollection(ctx context.Context, name string, dimension int) (string, error) {
	if s == nil || s.db == nil {
		return "", fmt.Errorf("sqlite vector store has no database")
	}
	if dimension <= 0 {
		return "", fmt.Errorf("collection %s dimension must be positive", name)
	}

	var existing int
	err := s.db.QueryRowContext(ctx,
		`SELECT dimension FROM vector_collections WHERE name = ?`, name,
	).Scan(&existing)
	switch {
	case err == nil:
		if existing != dimension {
			return "", fmt.Errorf(
				"collection %s has dimension %d, expected %d; use reset",
				name, existing, dimension,
			)
		}
		return name, nil
	case err != sql.ErrNoRows:
		return "", err
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO vector_collections(name, dimension) VALUES (?, ?)`,
		name, dimension,
	); err != nil {
		return "", err
	}
	// Re-read in case a concurrent caller inserted the row first.
	if err := s.db.QueryRowContext(ctx,
		`SELECT dimension FROM vector_collections WHERE name = ?`, name,
	).Scan(&existing); err != nil {
		return "", err
	}
	if existing != dimension {
		return "", fmt.Errorf(
			"collection %s has dimension %d, expected %d; use reset",
			name, existing, dimension,
		)
	}
	return name, nil
}

func (s *SQLiteStore) EnsureCollection(ctx context.Context, kbID string, dimension int) (string, error) {
	return s.ensureCollection(ctx, KBCollectionName(kbID), dimension)
}

func (s *SQLiteStore) EnsureQACollection(ctx context.Context, kbID string, dimension int) (string, error) {
	return s.ensureCollection(ctx, QACollectionName(kbID), dimension)
}

func (s *SQLiteStore) deleteCollection(ctx context.Context, name string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("sqlite vector store has no database")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM vector_points WHERE collection = ?`, name); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM vector_collections WHERE name = ?`, name); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) DeleteCollection(ctx context.Context, kbID string) error {
	return s.deleteCollection(ctx, KBCollectionName(kbID))
}

func (s *SQLiteStore) DeleteQACollection(ctx context.Context, kbID string) error {
	return s.deleteCollection(ctx, QACollectionName(kbID))
}

func generatePointID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// Extremely unlikely; fall back to a deterministic-enough zero value.
		return "00000000-0000-0000-0000-000000000000"
	}
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(buf[0:4]),
		hex.EncodeToString(buf[4:6]),
		hex.EncodeToString(buf[6:8]),
		hex.EncodeToString(buf[8:10]),
		hex.EncodeToString(buf[10:16]),
	)
}

func encodeVector(v []float32) []byte {
	out := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(out[i*4:], math.Float32bits(f))
	}
	return out
}

func decodeVector(raw []byte) ([]float32, error) {
	if len(raw)%4 != 0 {
		return nil, fmt.Errorf("invalid vector blob length %d", len(raw))
	}
	out := make([]float32, len(raw)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
	}
	return out, nil
}

func encodePayload(payload map[string]any) string {
	if payload == nil {
		return "{}"
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

func decodePayload(raw string) map[string]any {
	payload := map[string]any{}
	if strings.TrimSpace(raw) == "" {
		return payload
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return map[string]any{}
	}
	if payload == nil {
		payload = map[string]any{}
	}
	return payload
}

func payloadDocID(payload map[string]any) sql.NullString {
	if payload == nil {
		return sql.NullString{}
	}
	value, ok := payload["doc_id"]
	if !ok || value == nil {
		return sql.NullString{}
	}
	switch typed := value.(type) {
	case string:
		if typed == "" {
			return sql.NullString{}
		}
		return sql.NullString{String: typed, Valid: true}
	case fmt.Stringer:
		text := typed.String()
		if text == "" {
			return sql.NullString{}
		}
		return sql.NullString{String: text, Valid: true}
	default:
		text := fmt.Sprint(typed)
		if text == "" {
			return sql.NullString{}
		}
		return sql.NullString{String: text, Valid: true}
	}
}

func (s *SQLiteStore) BatchUpsertPoints(ctx context.Context, kbID string, points []Point, batchSize int) (int, error) {
	if len(points) == 0 {
		return 0, nil
	}
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("sqlite vector store has no database")
	}
	if batchSize <= 0 {
		batchSize = 100
	}
	collection := KBCollectionName(kbID)
	total := 0

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	stmt, err := tx.PrepareContext(ctx,
		`INSERT OR REPLACE INTO vector_points(collection, id, kb_id, doc_id, vector, payload) VALUES (?, ?, ?, ?, ?, ?)`,
	)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	for start := 0; start < len(points); start += batchSize {
		end := start + batchSize
		if end > len(points) {
			end = len(points)
		}
		for _, point := range points[start:end] {
			id := point.ID
			if id == "" {
				id = generatePointID()
			}
			docID := payloadDocID(point.Payload)
			if _, err := stmt.ExecContext(ctx,
				collection,
				id,
				kbID,
				docID,
				encodeVector(point.Vector),
				encodePayload(point.Payload),
			); err != nil {
				return 0, err
			}
			total++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	tx = nil
	return total, nil
}

func (s *SQLiteStore) UpsertQAPoint(ctx context.Context, kbID, qaID string, vector []float32, payload map[string]any) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("sqlite vector store has no database")
	}
	if qaID == "" {
		qaID = generatePointID()
	}
	collection := QACollectionName(kbID)
	docID := payloadDocID(payload)
	_, err := s.db.ExecContext(ctx,
		`INSERT OR REPLACE INTO vector_points(collection, id, kb_id, doc_id, vector, payload) VALUES (?, ?, ?, ?, ?, ?)`,
		collection,
		qaID,
		kbID,
		docID,
		encodeVector(vector),
		encodePayload(payload),
	)
	return err
}

func (s *SQLiteStore) SetQAPayload(ctx context.Context, kbID, qaID string, payload map[string]any) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("sqlite vector store has no database")
	}
	collection := QACollectionName(kbID)
	result, err := s.db.ExecContext(ctx,
		`UPDATE vector_points SET payload = ? WHERE collection = ? AND id = ?`,
		encodePayload(payload), collection, qaID,
	)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (s *SQLiteStore) DeletePointsByDocID(ctx context.Context, kbID, docID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("sqlite vector store has no database")
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM vector_points WHERE collection = ? AND kb_id = ? AND doc_id = ?`,
		KBCollectionName(kbID), kbID, docID,
	)
	return err
}

func (s *SQLiteStore) DeleteQAPoint(ctx context.Context, kbID, qaID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("sqlite vector store has no database")
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM vector_points WHERE collection = ? AND id = ?`,
		QACollectionName(kbID), qaID,
	)
	return err
}

func cosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(b) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		av := float64(a[i])
		bv := float64(b[i])
		dot += av * bv
		normA += av * av
		normB += bv * bv
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

func (s *SQLiteStore) search(ctx context.Context, collection, kbID string, queryVector []float32, topK int) ([]SearchHit, error) {
	hits := make([]SearchHit, 0)
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("sqlite vector store has no database")
	}
	if topK <= 0 {
		return hits, nil
	}

	var dimension int
	err := s.db.QueryRowContext(ctx,
		`SELECT dimension FROM vector_collections WHERE name = ?`, collection,
	).Scan(&dimension)
	if err == sql.ErrNoRows {
		return hits, nil
	}
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT id, vector, payload FROM vector_points WHERE collection = ? AND kb_id = ?`,
		collection, kbID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var id, payloadJSON string
		var rawVector []byte
		if err := rows.Scan(&id, &rawVector, &payloadJSON); err != nil {
			return nil, err
		}
		vector, err := decodeVector(rawVector)
		if err != nil {
			continue
		}
		if len(queryVector) > 0 && len(vector) > 0 && len(vector) != len(queryVector) {
			continue
		}
		hit := SearchHit{
			ID:      id,
			Score:   cosineSimilarity(queryVector, vector),
			Payload: decodePayload(payloadJSON),
		}
		hits = append(hits, hit)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score == hits[j].Score {
			return hits[i].ID < hits[j].ID
		}
		return hits[i].Score > hits[j].Score
	})
	if len(hits) > topK {
		hits = hits[:topK]
	}
	return hits, nil
}

func (s *SQLiteStore) SearchKB(ctx context.Context, kbID string, queryVector []float32, topK int) ([]SearchHit, error) {
	return s.search(ctx, KBCollectionName(kbID), kbID, queryVector, topK)
}

func (s *SQLiteStore) SearchQA(ctx context.Context, kbID string, queryVector []float32, topK int) ([]SearchHit, error) {
	return s.search(ctx, QACollectionName(kbID), kbID, queryVector, topK)
}

func (s *SQLiteStore) HealthCheck(ctx context.Context) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("sqlite vector store has no database")
	}
	var one int
	return s.db.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
}
