// Package kb ports the knowledge-base, document, retrieval, Q&A, URL,
// attachment and example-seed services from the Python backend.
package kb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/db"
	"github.com/haoyiyin/basjoo/internal/docparse"
	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/vector"
)

// StatusError mirrors FastAPI's HTTPException: an error carrying the HTTP
// status code and user-facing detail that a router should return.
type StatusError struct {
	StatusCode int
	Detail     string
}

func (e *StatusError) Error() string {
	if e == nil {
		return ""
	}
	return e.Detail
}

// NewStatusError constructs a StatusError.
func NewStatusError(code int, detail string) *StatusError {
	return &StatusError{StatusCode: code, Detail: detail}
}

// optionalString extracts a string from a string or *string input. The bool is
// false for nil / unsupported values so callers can distinguish "unset".
func optionalString(value any) (string, bool) {
	switch typed := value.(type) {
	case nil:
		return "", false
	case string:
		return typed, true
	case *string:
		if typed == nil {
			return "", false
		}
		return *typed, true
	case **string:
		if typed == nil || *typed == nil {
			return "", false
		}
		return **typed, true
	default:
		return "", false
	}
}

func optionalInt(value any) (int, bool) {
	switch typed := value.(type) {
	case nil:
		return 0, false
	case int:
		return typed, true
	case int32:
		return int(typed), true
	case int64:
		return int(typed), true
	case *int:
		if typed == nil {
			return 0, false
		}
		return *typed, true
	case *int64:
		if typed == nil {
			return 0, false
		}
		return int(*typed), true
	default:
		return 0, false
	}
}

// CreateKBParams is the input to KBService.CreateKnowledgeBase. EmbeddingAPIKey
// must already be encrypted (or nil/empty for the local provider).
type CreateKBParams struct {
	WorkspaceID        int64
	Name               string
	EmbeddingProvider  string
	EmbeddingModel     string
	EmbeddingBaseURL   any // string or *string
	EmbeddingAPIKey    any // string or *string; already encrypted when non-empty
	EmbeddingDimension int
	EmbeddingBatchSize int
	ChunkSize          int
	ChunkOverlap       int
}

// ResetKBParams is the input to KBService.ResetKnowledgeBase.
type ResetKBParams struct {
	EmbeddingProvider  string
	EmbeddingModel     string
	EmbeddingBaseURL   any // string, *string, or nil
	EmbeddingAPIKey    any // string, *string, or nil (nil preserves the stored key)
	EmbeddingDimension int
	EmbeddingBatchSize any // int, *int, or nil (nil preserves the stored size)
}

// ResolveEmbeddingBaseURL resolves the embeddings base URL for a provider.
// `custom` requires an explicit http:// or https:// URL; every other provider
// uses an explicit URL when supplied, otherwise its default.
func ResolveEmbeddingBaseURL(provider, baseURL, localBaseURL string) (string, error) {
	cleaned := strings.TrimSpace(baseURL)
	if strings.EqualFold(strings.TrimSpace(provider), "custom") {
		if !strings.HasPrefix(cleaned, "http://") && !strings.HasPrefix(cleaned, "https://") {
			return "", NewStatusError(400, "Custom embedding provider requires an embedding_base_url starting with http:// or https://")
		}
		return cleaned, nil
	}
	if cleaned != "" {
		return cleaned, nil
	}
	return docparse.DefaultEmbeddingBaseURL(provider, localBaseURL), nil
}

// RequireEmbeddingAPIKey enforces that every provider except `local` has a key.
func RequireEmbeddingAPIKey(provider, apiKey string) error {
	if strings.EqualFold(strings.TrimSpace(provider), "local") {
		return nil
	}
	if strings.TrimSpace(apiKey) == "" {
		return NewStatusError(400, "Embedding API key is required")
	}
	return nil
}

// KBService orchestrates workspace-scoped knowledge bases.
type KBService struct {
	sqlDB      *sql.DB
	vec        vector.Store
	cfg        *config.Config
	enc        *crypto.Encryptor
	lock       *crawler.TaskLock
	UploadRoot string
}

// NewKBService builds a KBService. A nil lock defaults to the process-wide
// crawler.DefaultTaskLock. UploadRoot defaults to cfg.UploadsRoot (or the
// production /app/data/kb_uploads path) and may be overridden by the caller.
func NewKBService(sqlDB *sql.DB, vec vector.Store, cfg *config.Config, enc *crypto.Encryptor, lock *crawler.TaskLock) *KBService {
	if lock == nil {
		lock = crawler.DefaultTaskLock
	}
	root := "/app/data/kb_uploads"
	if cfg != nil && strings.TrimSpace(cfg.UploadsRoot) != "" {
		root = cfg.UploadsRoot
	}
	return &KBService{
		sqlDB:      sqlDB,
		vec:        vec,
		cfg:        cfg,
		enc:        enc,
		lock:       lock,
		UploadRoot: root,
	}
}

func scanKB(scanner interface{ Scan(...any) error }) (*models.KnowledgeBase, error) {
	var kb models.KnowledgeBase
	var tenantID, apiKey, baseURL, errMsg sql.NullString
	var dimension sql.NullInt64
	err := scanner.Scan(
		&kb.ID,
		&tenantID,
		&kb.WorkspaceID,
		&kb.Name,
		&kb.EmbeddingProvider,
		&apiKey,
		&kb.EmbeddingBatchSize,
		&dimension,
		&kb.EmbeddingModel,
		&baseURL,
		&kb.VectorBackend,
		&kb.QdrantCollection,
		&kb.IsLocked,
		&kb.ChunkSize,
		&kb.ChunkOverlap,
		&kb.Status,
		&errMsg,
		&kb.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	if tenantID.Valid {
		v := tenantID.String
		kb.TenantID = &v
	}
	if apiKey.Valid {
		v := apiKey.String
		kb.EmbeddingAPIKey = &v
	}
	if baseURL.Valid {
		v := baseURL.String
		kb.EmbeddingBaseURL = &v
	}
	if dimension.Valid {
		v := int(dimension.Int64)
		kb.EmbeddingDimension = &v
	}
	if errMsg.Valid {
		v := errMsg.String
		kb.ErrorMessage = &v
	}
	return &kb, nil
}

const kbColumns = `id, tenant_id, workspace_id, name, embedding_provider,
	embedding_api_key, embedding_batch_size, embedding_dimension,
	embedding_model, embedding_base_url, vector_backend, qdrant_collection,
	is_locked, chunk_size, chunk_overlap, status, error_message, created_at`

// ListKnowledgeBases lists one workspace's KBs ordered by creation time.
func (s *KBService) ListKnowledgeBases(ctx context.Context, workspaceID int64) ([]models.KnowledgeBase, error) {
	rows, err := s.sqlDB.QueryContext(ctx,
		`SELECT `+kbColumns+` FROM knowledge_bases WHERE workspace_id = ? ORDER BY created_at ASC, id ASC`,
		workspaceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]models.KnowledgeBase, 0)
	for rows.Next() {
		kb, err := scanKB(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *kb)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// GetKnowledgeBase returns a KB scoped to workspaceID, or (nil, nil) when it
// does not exist or belongs to another workspace.
func (s *KBService) GetKnowledgeBase(ctx context.Context, kbID string, workspaceID int64) (*models.KnowledgeBase, error) {
	row := s.sqlDB.QueryRowContext(ctx,
		`SELECT `+kbColumns+` FROM knowledge_bases WHERE id = ? AND workspace_id = ?`,
		kbID, workspaceID,
	)
	kb, err := scanKB(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return kb, err
}

// GetKnowledgeBaseByID returns a KB without a workspace filter.
func (s *KBService) GetKnowledgeBaseByID(ctx context.Context, kbID string) (*models.KnowledgeBase, error) {
	row := s.sqlDB.QueryRowContext(ctx,
		`SELECT `+kbColumns+` FROM knowledge_bases WHERE id = ?`,
		kbID,
	)
	kb, err := scanKB(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return kb, err
}

// BoundAgentsByKB returns the owning (non-deleted) agent for each KB in one
// grouped query. Paused agents still own their binding; only deletion ends it.
func (s *KBService) BoundAgentsByKB(ctx context.Context, kbIDs []string) (map[string]models.KbAgentRef, error) {
	result := make(map[string]models.KbAgentRef)
	if len(kbIDs) == 0 {
		return result, nil
	}
	placeholders := make([]string, len(kbIDs))
	args := make([]any, len(kbIDs))
	for i, id := range kbIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	query := `SELECT id, name, kb_id FROM agents WHERE kb_id IN (` + strings.Join(placeholders, ",") + `) AND deleted_at IS NULL`
	rows, err := s.sqlDB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		var kbID sql.NullString
		if err := rows.Scan(&id, &name, &kbID); err != nil {
			return nil, err
		}
		if kbID.Valid && kbID.String != "" {
			result[kbID.String] = models.KbAgentRef{ID: id, Name: name}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *KBService) kbCounts(ctx context.Context, kbID string) (docCount, readyCount, chunkCount int, err error) {
	if err = s.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM kb_documents WHERE kb_id = ?`, kbID,
	).Scan(&docCount); err != nil {
		return
	}
	if err = s.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM kb_documents WHERE kb_id = ? AND status = 'ready'`, kbID,
	).Scan(&readyCount); err != nil {
		return
	}
	if err = s.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM kb_chunks WHERE kb_id = ?`, kbID,
	).Scan(&chunkCount); err != nil {
		return
	}
	return
}

func kbToDetail(kb *models.KnowledgeBase, docCount, readyCount, chunkCount int, bound *models.KbAgentRef) models.KbDetail {
	workspaceID := kb.WorkspaceID
	provider := kb.EmbeddingProvider
	if provider == "" {
		provider = "jina"
	}
	batch := kb.EmbeddingBatchSize
	if batch == 0 {
		batch = 4
	}
	status := kb.Status
	if status == "" {
		status = "active"
	}
	return models.KbDetail{
		ID:                 kb.ID,
		Name:               kb.Name,
		WorkspaceID:        &workspaceID,
		EmbeddingProvider:  provider,
		EmbeddingModel:     kb.EmbeddingModel,
		EmbeddingBaseURL:   kb.EmbeddingBaseURL,
		EmbeddingBatchSize: batch,
		EmbeddingDimension: kb.EmbeddingDimension,
		ChunkSize:          kb.ChunkSize,
		ChunkOverlap:       kb.ChunkOverlap,
		Status:             status,
		IsLocked:           kb.IsLocked,
		ErrorMessage:       kb.ErrorMessage,
		DocumentCount:      docCount,
		ReadyDocumentCount: readyCount,
		TotalChunks:        chunkCount,
		BoundAgent:         bound,
	}
}

// BuildKBDetail returns config, counters and the bound agent for one KB.
func (s *KBService) BuildKBDetail(ctx context.Context, kbID string, workspaceID int64) (*models.KbDetail, error) {
	kb, err := s.GetKnowledgeBase(ctx, kbID, workspaceID)
	if err != nil {
		return nil, err
	}
	if kb == nil {
		return nil, NewStatusError(404, "Knowledge base not found")
	}
	docCount, readyCount, chunkCount, err := s.kbCounts(ctx, kbID)
	if err != nil {
		return nil, err
	}
	agents, err := s.BoundAgentsByKB(ctx, []string{kbID})
	if err != nil {
		return nil, err
	}
	var bound *models.KbAgentRef
	if ref, ok := agents[kbID]; ok {
		copyRef := ref
		bound = &copyRef
	}
	detail := kbToDetail(kb, docCount, readyCount, chunkCount, bound)
	return &detail, nil
}

// ListKBDetails lists every KB in a workspace with its counters and agent.
func (s *KBService) ListKBDetails(ctx context.Context, workspaceID int64) ([]models.KbDetail, error) {
	kbs, err := s.ListKnowledgeBases(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(kbs))
	for _, kb := range kbs {
		ids = append(ids, kb.ID)
	}
	agents, err := s.BoundAgentsByKB(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]models.KbDetail, 0, len(kbs))
	for i := range kbs {
		kb := &kbs[i]
		docCount, readyCount, chunkCount, err := s.kbCounts(ctx, kb.ID)
		if err != nil {
			return nil, err
		}
		var bound *models.KbAgentRef
		if ref, ok := agents[kb.ID]; ok {
			copyRef := ref
			bound = &copyRef
		}
		out = append(out, kbToDetail(kb, docCount, readyCount, chunkCount, bound))
	}
	return out, nil
}

// CreateKnowledgeBase creates a workspace-scoped KB and its vector collection.
func (s *KBService) CreateKnowledgeBase(ctx context.Context, params CreateKBParams) (*models.KnowledgeBase, error) {
	if params.WorkspaceID == 0 {
		return nil, errors.New("workspace_id is required")
	}
	provider := strings.TrimSpace(params.EmbeddingProvider)
	if provider == "" {
		provider = "jina"
	}
	batch := params.EmbeddingBatchSize
	if batch <= 0 {
		batch = 4
	}
	chunkSize := params.ChunkSize
	chunkOverlap := params.ChunkOverlap
	if chunkSize <= 0 {
		chunkSize = 512
		if chunkOverlap == 0 {
			chunkOverlap = 64
		}
	}
	if chunkOverlap < 0 {
		chunkOverlap = 0
	}

	id := uuid.NewString()
	collection := vector.KBCollectionName(id)
	var apiKey any
	if key, ok := optionalString(params.EmbeddingAPIKey); ok && key != "" {
		apiKey = key
	}
	var baseURL any
	if base, ok := optionalString(params.EmbeddingBaseURL); ok && base != "" {
		baseURL = base
	}
	now := time.Now().UTC()
	_, err := s.sqlDB.ExecContext(ctx,
		`INSERT INTO knowledge_bases (
			id, workspace_id, name, embedding_provider, embedding_api_key,
			embedding_batch_size, embedding_dimension, embedding_model,
			embedding_base_url, vector_backend, qdrant_collection, is_locked,
			chunk_size, chunk_overlap, status, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'qdrant', ?, 0, ?, ?, 'active', ?)`,
		id, params.WorkspaceID, params.Name, provider, apiKey,
		batch, params.EmbeddingDimension, params.EmbeddingModel,
		baseURL, collection,
		chunkSize, chunkOverlap, now,
	)
	if err != nil {
		return nil, err
	}
	if s.vec != nil {
		if _, err := s.vec.EnsureCollection(ctx, id, params.EmbeddingDimension); err != nil {
			_, _ = s.sqlDB.ExecContext(ctx, `DELETE FROM knowledge_bases WHERE id = ?`, id)
			return nil, err
		}
	}
	return s.GetKnowledgeBaseByID(ctx, id)
}

func containsEmbeddingField(updates map[string]any) bool {
	for _, field := range []string{"embedding_provider", "embedding_model", "embedding_base_url", "embedding_api_key"} {
		if _, ok := updates[field]; ok {
			return true
		}
	}
	return false
}

func toInt(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int32:
		return int(typed), true
	case int64:
		return int(typed), true
	case float64:
		return int(typed), true
	case float32:
		return int(typed), true
	case json.Number:
		n, err := typed.Int64()
		return int(n), err == nil
	case *int:
		if typed == nil {
			return 0, false
		}
		return *typed, true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(typed))
		return n, err == nil
	default:
		return 0, false
	}
}

func toString(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		return typed, true
	case *string:
		if typed == nil {
			return "", false
		}
		return *typed, true
	default:
		return "", false
	}
}

func normalizeUpdateValue(value any) any {
	switch typed := value.(type) {
	case *string:
		if typed == nil {
			return nil
		}
		return *typed
	case **string:
		if typed == nil || *typed == nil {
			return nil
		}
		return **typed
	default:
		return value
	}
}

// UpdateKBConfig applies allowlisted config updates with the locking rules:
// 423 while resetting, 409 for embedding changes once chunks exist, 409 for a
// model change that alters the vector width, and 422 for bad chunk sizing.
func (s *KBService) UpdateKBConfig(ctx context.Context, kbID string, workspaceID int64, updates map[string]any) (*models.KnowledgeBase, error) {
	kb, err := s.GetKnowledgeBase(ctx, kbID, workspaceID)
	if err != nil {
		return nil, err
	}
	if kb == nil {
		return nil, NewStatusError(404, "Knowledge base not found")
	}
	if kb.Status == "resetting" {
		return nil, NewStatusError(423, "KB is resetting, config changes locked")
	}
	if kb.IsLocked && containsEmbeddingField(updates) {
		return nil, NewStatusError(409, "Embedding config locked (has chunks). Use reset first.")
	}
	if rawModel, ok := updates["embedding_model"]; ok {
		if newModel, ok := toString(rawModel); ok && newModel != "" && newModel != kb.EmbeddingModel {
			currentDim := vector.FallbackEmbeddingDimension(kb.EmbeddingModel)
			if kb.EmbeddingDimension != nil && *kb.EmbeddingDimension > 0 {
				currentDim = *kb.EmbeddingDimension
			}
			if vector.FallbackEmbeddingDimension(newModel) != currentDim {
				var chunkCount int
				if err := s.sqlDB.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM kb_chunks WHERE kb_id = ?`, kbID,
				).Scan(&chunkCount); err != nil {
					return nil, err
				}
				if chunkCount > 0 {
					return nil, NewStatusError(409, "Embedding model changes the vector dimension. Use reset first.")
				}
			}
		}
	}
	effectiveChunkSize := kb.ChunkSize
	if raw, ok := updates["chunk_size"]; ok {
		if v, ok := toInt(raw); ok {
			effectiveChunkSize = v
		}
	}
	effectiveOverlap := kb.ChunkOverlap
	if raw, ok := updates["chunk_overlap"]; ok {
		if v, ok := toInt(raw); ok {
			effectiveOverlap = v
		}
	}
	if effectiveOverlap >= effectiveChunkSize {
		return nil, NewStatusError(422, "chunk_overlap must be smaller than chunk_size")
	}

	allowlist := []string{
		"name",
		"chunk_size",
		"chunk_overlap",
		"embedding_provider",
		"embedding_model",
		"embedding_base_url",
		"embedding_api_key",
	}
	assignments := make([]string, 0, len(updates))
	args := make([]any, 0, len(updates)+1)
	for _, field := range allowlist {
		raw, ok := updates[field]
		if !ok {
			continue
		}
		value := normalizeUpdateValue(raw)
		if field == "embedding_api_key" {
			if str, ok := value.(string); ok && str == "" {
				value = nil
			}
		}
		assignments = append(assignments, field+" = ?")
		args = append(args, value)
	}
	if len(assignments) > 0 {
		args = append(args, kbID)
		_, err = s.sqlDB.ExecContext(ctx,
			`UPDATE knowledge_bases SET `+strings.Join(assignments, ", ")+` WHERE id = ?`,
			args...,
		)
		if err != nil {
			return nil, err
		}
	}
	return s.GetKnowledgeBase(ctx, kbID, workspaceID)
}

// DeleteKnowledgeBase deletes an unbound KB and all of its derived data.
func (s *KBService) DeleteKnowledgeBase(ctx context.Context, kbID string, workspaceID int64) error {
	kb, err := s.GetKnowledgeBase(ctx, kbID, workspaceID)
	if err != nil {
		return err
	}
	if kb == nil {
		return NewStatusError(404, "Knowledge base not found")
	}
	var boundAgent string
	err = s.sqlDB.QueryRowContext(ctx,
		`SELECT id FROM agents WHERE kb_id = ? AND deleted_at IS NULL LIMIT 1`, kbID,
	).Scan(&boundAgent)
	if err == nil {
		return NewStatusError(409, "KB is bound to an agent. Unbind it first.")
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if s.vec != nil {
		if err := s.vec.DeleteCollection(ctx, kbID); err != nil {
			return err
		}
		if err := s.vec.DeleteQACollection(ctx, kbID); err != nil {
			return err
		}
	}
	err = db.WithTx(ctx, s.sqlDB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM kb_chunks WHERE kb_id = ?`, kbID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM kb_documents WHERE kb_id = ?`, kbID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM qa_items WHERE kb_id = ?`, kbID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM url_sources WHERE kb_id = ?`, kbID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE agents SET kb_id = NULL WHERE kb_id = ?`, kbID); err != nil {
			return err
		}
		if kb.Name == ExampleKBName {
			if err := MarkExampleSeedDeclined(ctx, tx, workspaceID); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM knowledge_bases WHERE id = ?`, kbID)
		return err
	})
	if err != nil {
		return err
	}
	uploadDir := filepath.Join(s.UploadRoot, strconv.FormatInt(workspaceID, 10), kbID)
	_ = os.RemoveAll(uploadDir)
	return nil
}

// ResetKnowledgeBase rebuilds a KB's collections at a new width and marks every
// document pending for re-indexing.
func (s *KBService) ResetKnowledgeBase(ctx context.Context, kbID string, workspaceID int64, params ResetKBParams, qaSvc *QAService) ([]string, error) {
	kb, err := s.GetKnowledgeBase(ctx, kbID, workspaceID)
	if err != nil {
		return nil, err
	}
	if kb == nil {
		return nil, NewStatusError(404, "Knowledge base not found")
	}
	if kb.Status == "resetting" {
		return nil, NewStatusError(423, "Reset already in progress")
	}
	if _, err := s.sqlDB.ExecContext(ctx,
		`UPDATE knowledge_bases SET status = 'resetting', error_message = NULL WHERE id = ?`, kbID,
	); err != nil {
		return nil, err
	}
	taskID := "reset_" + kbID
	acquired, lockErr := s.lock.AcquireTask(kbID, crawler.TaskTypeKBReset, taskID)
	if !acquired {
		message := "Lock failed: " + lockErr
		if runes := []rune(message); len(runes) > 500 {
			message = string(runes[:500])
		}
		_, _ = s.sqlDB.ExecContext(ctx,
			`UPDATE knowledge_bases SET status = 'error', error_message = ? WHERE id = ?`,
			message, kbID,
		)
		return nil, NewStatusError(423, "Reset lock failed: "+lockErr)
	}
	defer s.lock.ReleaseTask(kbID, taskID)

	var docIDs []string
	err = func() error {
		if s.vec != nil {
			if err := s.vec.DeleteCollection(ctx, kbID); err != nil {
				return err
			}
			if _, err := s.vec.EnsureCollection(ctx, kbID, params.EmbeddingDimension); err != nil {
				return err
			}
			if err := s.vec.DeleteQACollection(ctx, kbID); err != nil {
				return err
			}
		}
		provider := params.EmbeddingProvider
		if provider == "" {
			provider = kb.EmbeddingProvider
			if provider == "" {
				provider = "jina"
			}
		}
		model := params.EmbeddingModel
		if model == "" {
			model = kb.EmbeddingModel
		}
		var apiKey any
		if key, ok := optionalString(params.EmbeddingAPIKey); ok {
			apiKey = key
		}
		var batch any
		if size, ok := optionalInt(params.EmbeddingBatchSize); ok && size > 0 {
			batch = size
		}
		var baseURL any
		if base, ok := optionalString(params.EmbeddingBaseURL); ok && base != "" {
			baseURL = base
		}
		err := db.WithTx(ctx, s.sqlDB, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM kb_chunks WHERE kb_id = ?`, kbID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE kb_documents SET status = 'pending', chunk_count = 0, error_message = NULL WHERE kb_id = ?`,
				kbID,
			); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE knowledge_bases
				 SET embedding_provider = ?, embedding_model = ?, embedding_base_url = ?,
				     embedding_dimension = ?,
				     embedding_api_key = COALESCE(?, embedding_api_key),
				     embedding_batch_size = COALESCE(?, embedding_batch_size),
				     is_locked = 0, status = 'active', error_message = NULL
				 WHERE id = ?`,
				provider, model, baseURL, params.EmbeddingDimension,
				apiKey, batch, kbID,
			); err != nil {
				return err
			}
			rows, err := tx.QueryContext(ctx, `SELECT id FROM kb_documents WHERE kb_id = ?`, kbID)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				docIDs = append(docIDs, id)
			}
			return rows.Err()
		})
		return err
	}()
	if err != nil {
		message := []rune(err.Error())
		if len(message) > 500 {
			message = message[:500]
		}
		_, _ = s.sqlDB.ExecContext(ctx,
			`UPDATE knowledge_bases SET status = 'error', error_message = ?, is_locked = 0 WHERE id = ?`,
			string(message), kbID,
		)
		return nil, err
	}
	if docIDs == nil {
		docIDs = []string{}
	}
	if qaSvc != nil {
		_, _ = s.sqlDB.ExecContext(ctx,
			`UPDATE qa_items SET embedding_hash = NULL WHERE kb_id = ? AND enabled = 1`, kbID,
		)
		rows, qerr := s.sqlDB.QueryContext(ctx,
			`SELECT `+qaItemColumns+` FROM qa_items WHERE kb_id = ? AND enabled = 1`, kbID,
		)
		if qerr == nil {
			items := make([]models.QaItem, 0)
			for rows.Next() {
				item, err := scanQAItem(rows)
				if err != nil {
					break
				}
				item.EmbeddingHash = nil
				items = append(items, *item)
			}
			rows.Close()
			for i := range items {
				_ = qaSvc.SyncItem(ctx, &items[i])
			}
		}
	}
	return docIDs, nil
}

// BindAgent binds, rebinds or unbinds an agent's KB.
func (s *KBService) BindAgent(ctx context.Context, agentID string, workspaceID int64, kbID *string) (*models.Agent, error) {
	agent, err := s.loadAgentCore(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if agent == nil {
		return nil, NewStatusError(404, fmt.Sprintf("Agent %s not found", agentID))
	}
	if kbID == nil {
		if _, err := s.sqlDB.ExecContext(ctx,
			`UPDATE agents SET kb_id = NULL WHERE id = ?`, agentID,
		); err != nil {
			return nil, err
		}
		agent.KBID = nil
		return agent, nil
	}
	target := *kbID
	kb, err := s.GetKnowledgeBase(ctx, target, workspaceID)
	if err != nil {
		return nil, err
	}
	if kb == nil {
		return nil, NewStatusError(404, "Knowledge base not found")
	}
	if kb.Status != "active" {
		return nil, NewStatusError(400, "KB is not active")
	}
	if agent.KBID != nil && *agent.KBID == target {
		return agent, nil
	}
	err = db.WithTx(ctx, s.sqlDB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE agents SET kb_id = NULL WHERE kb_id = ? AND id != ? AND deleted_at IS NOT NULL`,
			target, agentID,
		); err != nil {
			return err
		}
		var otherID string
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM agents WHERE kb_id = ? AND id != ? AND deleted_at IS NULL LIMIT 1`,
			target, agentID,
		).Scan(&otherID)
		if err == nil {
			return NewStatusError(409, "KB is already bound to another agent")
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE agents SET kb_id = ? WHERE id = ?`, target, agentID,
		)
		if err != nil {
			if strings.Contains(strings.ToUpper(err.Error()), "UNIQUE") {
				return NewStatusError(409, "KB is already bound to another agent")
			}
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	agent.KBID = &target
	return agent, nil
}

// UnbindKBFromAgents clears every binding that points at kbID, including
// soft-deleted agents (which still hold the UNIQUE value).
func (s *KBService) UnbindKBFromAgents(ctx context.Context, kbID string) (int64, error) {
	result, err := s.sqlDB.ExecContext(ctx,
		`UPDATE agents SET kb_id = NULL WHERE kb_id = ?`, kbID,
	)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *KBService) loadAgentCore(ctx context.Context, agentID string) (*models.Agent, error) {
	var agent models.Agent
	var description, apiKey, apiBase, providerType, kbID sql.NullString
	var deletedAt models.NullFlexTime
	var updatedAt models.NullFlexTime
	err := s.sqlDB.QueryRowContext(ctx,
		`SELECT id, workspace_id, name, description, system_prompt, model,
		        provider_type, api_key, api_base, kb_id, is_active, deleted_at,
		        created_at, updated_at
		 FROM agents WHERE id = ?`, agentID,
	).Scan(
		&agent.ID, &agent.WorkspaceID, &agent.Name, &description,
		&agent.SystemPrompt, &agent.Model, &providerType, &apiKey, &apiBase,
		&kbID, &agent.IsActive, &deletedAt, &agent.CreatedAt, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if description.Valid {
		v := description.String
		agent.Description = &v
	}
	if apiKey.Valid {
		v := apiKey.String
		agent.APIKey = &v
	}
	if apiBase.Valid {
		v := apiBase.String
		agent.APIBase = &v
	}
	if providerType.Valid {
		v := providerType.String
		agent.ProviderType = &v
	}
	if kbID.Valid {
		v := kbID.String
		agent.KBID = &v
	}
	agent.DeletedAt = deletedAt
	agent.UpdatedAt = updatedAt
	return &agent, nil
}

// BuildSourcesSummary returns URL and uploaded-file counters for one KB.
func (s *KBService) BuildSourcesSummary(ctx context.Context, kbID string) (*models.SourcesSummaryResponse, error) {
	var urlTotal, urlIndexed int
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM url_sources WHERE kb_id = ?`, kbID,
	).Scan(&urlTotal); err != nil {
		return nil, err
	}
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM url_sources WHERE kb_id = ? AND is_indexed = 1`, kbID,
	).Scan(&urlIndexed); err != nil {
		return nil, err
	}
	var urlSizeBytes float64
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(LENGTH(content)), 0) FROM url_sources WHERE kb_id = ? AND status = 'success'`, kbID,
	).Scan(&urlSizeBytes); err != nil {
		return nil, err
	}

	var fileTotal, fileReady, fileProcessing int
	var fileSizeBytes float64
	ownFiles := `kb_id = ? AND filename NOT LIKE 'url\_%' ESCAPE '\'`
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM kb_documents WHERE `+ownFiles, kbID,
	).Scan(&fileTotal); err != nil {
		return nil, err
	}
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM kb_documents WHERE `+ownFiles+` AND status = 'ready'`, kbID,
	).Scan(&fileReady); err != nil {
		return nil, err
	}
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM kb_documents WHERE `+ownFiles+` AND status IN ('pending', 'processing')`, kbID,
	).Scan(&fileProcessing); err != nil {
		return nil, err
	}
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(file_size), 0) FROM kb_documents WHERE `+ownFiles, kbID,
	).Scan(&fileSizeBytes); err != nil {
		return nil, err
	}

	round2 := func(value float64) float64 {
		return math.Round(value*100) / 100
	}
	urlPending := urlTotal - urlIndexed
	return &models.SourcesSummaryResponse{
		URLs: models.SourcesURLSummary{
			Total:       urlTotal,
			Indexed:     urlIndexed,
			Pending:     urlPending,
			TotalSizeKB: round2(urlSizeBytes / 1024),
		},
		Files: models.SourcesFileSummary{
			Total:       fileTotal,
			Ready:       fileReady,
			Processing:  fileProcessing,
			TotalSizeKB: round2(fileSizeBytes / 1024),
		},
		HasPending: urlPending > 0 || fileProcessing > 0,
	}, nil
}

const urlSourceColumns = `id, kb_id, url, normalized_url, status, last_fetch_at,
	last_error, title, content, content_hash, fetch_metadata, is_indexed,
	created_at, updated_at`

func scanURLSource(scanner interface{ Scan(...any) error }) (*models.URLSource, error) {
	var u models.URLSource
	var lastError, title, content, contentHash, fetchMeta sql.NullString
	err := scanner.Scan(
		&u.ID, &u.KBID, &u.URL, &u.NormalizedURL, &u.Status, &u.LastFetchAt,
		&lastError, &title, &content, &contentHash, &fetchMeta, &u.IsIndexed,
		&u.CreatedAt, &u.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if lastError.Valid {
		v := lastError.String
		u.LastError = &v
	}
	if title.Valid {
		v := title.String
		u.Title = &v
	}
	if content.Valid {
		v := content.String
		u.Content = &v
	}
	if contentHash.Valid {
		v := contentHash.String
		u.ContentHash = &v
	}
	if fetchMeta.Valid {
		v := fetchMeta.String
		u.FetchMetadata = &v
	}
	return &u, nil
}

func (s *KBService) urlDocumentsByURLID(ctx context.Context, kbID string, urlIDs []int64) (map[int64]models.KbDocument, error) {
	docsByURL := make(map[int64]models.KbDocument)
	if len(urlIDs) == 0 {
		return docsByURL, nil
	}
	rows, err := s.sqlDB.QueryContext(ctx,
		`SELECT id, kb_id, tenant_id, source_agent_id, filename, file_type,
		        status, chunk_count, error_message, item_hash, processing_stage,
		        file_size, storage_path, metadata_json, created_at
		 FROM kb_documents
		 WHERE kb_id = ? AND filename LIKE 'url%'
		 ORDER BY created_at ASC, id ASC`,
		kbID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	requested := make(map[int64]bool, len(urlIDs))
	for _, id := range urlIDs {
		requested[id] = true
	}
	for rows.Next() {
		doc, err := scanKbDocument(rows)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(doc.Filename, "url_") || !strings.HasSuffix(doc.Filename, ".txt") {
			continue
		}
		numText := doc.Filename[4 : len(doc.Filename)-4]
		urlID, convErr := strconv.ParseInt(numText, 10, 64)
		if convErr != nil {
			for _, candidate := range urlIDs {
				if _, exists := docsByURL[candidate]; !exists {
					docsByURL[candidate] = *doc
					break
				}
			}
			continue
		}
		if requested[int64(urlID)] {
			docsByURL[int64(urlID)] = *doc
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return docsByURL, nil
}

// BuildURLList lists a KB's URL sources with indexing diagnostics.
func (s *KBService) BuildURLList(ctx context.Context, kbID string, skip, limit int) (*models.URLListResponse, error) {
	if skip < 0 {
		skip = 0
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.sqlDB.QueryContext(ctx,
		`SELECT `+urlSourceColumns+` FROM url_sources
		 WHERE kb_id = ? ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`,
		kbID, limit, skip,
	)
	if err != nil {
		return nil, err
	}
	sources := make([]models.URLSource, 0)
	for rows.Next() {
		u, err := scanURLSource(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		sources = append(sources, *u)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	var total int
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM url_sources WHERE kb_id = ?`, kbID,
	).Scan(&total); err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(sources))
	for _, u := range sources {
		ids = append(ids, u.ID)
	}
	docsByURL, err := s.urlDocumentsByURLID(ctx, kbID, ids)
	if err != nil {
		return nil, err
	}
	items := make([]models.URLItem, 0, len(sources))
	for _, u := range sources {
		item := models.URLItem{
			ID:            u.ID,
			URL:           u.URL,
			NormalizedURL: u.NormalizedURL,
			Status:        u.Status,
			Title:         u.Title,
			LastFetchAt:   u.LastFetchAt,
			IsIndexed:     u.IsIndexed,
			CreatedAt:     u.CreatedAt,
			UpdatedAt:     u.UpdatedAt,
			LastError:     u.LastError,
		}
		if doc, ok := docsByURL[u.ID]; ok {
			if doc.Status != nil {
				status := *doc.Status
				item.IndexingStatus = &status
				if status == "error" {
					item.IndexingError = doc.ErrorMessage
				}
			} else {
				item.IndexingStatus = nil
			}
		} else if u.IsIndexed {
			status := "ready"
			item.IndexingStatus = &status
		} else {
			status := "pending"
			item.IndexingStatus = &status
		}
		items = append(items, item)
	}
	return &models.URLListResponse{
		URLs:  items,
		Total: total,
		Quota: map[string]int{"used": total, "max": 500},
	}, nil
}

// scanKbDocument scans the canonical kb_documents column list.
func scanKbDocument(scanner interface{ Scan(...any) error }) (*models.KbDocument, error) {
	var doc models.KbDocument
	var tenantID, sourceAgentID, fileType, status, errorMessage, itemHash, stage, storagePath, metadataJSON sql.NullString
	var chunkCount, fileSize sql.NullInt64
	err := scanner.Scan(
		&doc.ID, &doc.KBID, &tenantID, &sourceAgentID, &doc.Filename,
		&fileType, &status, &chunkCount, &errorMessage, &itemHash,
		&stage, &fileSize, &storagePath, &metadataJSON, &doc.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	if tenantID.Valid {
		v := tenantID.String
		doc.TenantID = &v
	}
	if sourceAgentID.Valid {
		v := sourceAgentID.String
		doc.SourceAgentID = &v
	}
	if fileType.Valid {
		v := fileType.String
		doc.FileType = &v
	}
	if status.Valid {
		v := status.String
		doc.Status = &v
	}
	if chunkCount.Valid {
		v := int(chunkCount.Int64)
		doc.ChunkCount = &v
	}
	if errorMessage.Valid {
		v := errorMessage.String
		doc.ErrorMessage = &v
	}
	if itemHash.Valid {
		v := itemHash.String
		doc.ItemHash = &v
	}
	if stage.Valid {
		v := stage.String
		doc.ProcessingStage = &v
	}
	if fileSize.Valid {
		v := fileSize.Int64
		doc.FileSize = &v
	}
	if storagePath.Valid {
		v := storagePath.String
		doc.StoragePath = &v
	}
	if metadataJSON.Valid {
		v := metadataJSON.String
		doc.MetadataJSON = &v
	}
	return &doc, nil
}

const kbDocumentColumns = `id, kb_id, tenant_id, source_agent_id, filename, file_type,
	status, chunk_count, error_message, item_hash, processing_stage,
	file_size, storage_path, metadata_json, created_at`

const qaItemColumns = `id, kb_id, question, answer, enabled, hits, last_hit_at,
	keywords, source, source_message_id, embedding_hash, created_at, updated_at`

func scanQAItem(scanner interface{ Scan(...any) error }) (*models.QaItem, error) {
	var item models.QaItem
	var keywords, embeddingHash sql.NullString
	var sourceMessageID sql.NullInt64
	err := scanner.Scan(
		&item.ID, &item.KBID, &item.Question, &item.Answer, &item.Enabled,
		&item.Hits, &item.LastHitAt, &keywords, &item.Source,
		&sourceMessageID, &embeddingHash, &item.CreatedAt, &item.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if keywords.Valid {
		v := keywords.String
		item.Keywords = &v
	}
	if sourceMessageID.Valid {
		v := sourceMessageID.Int64
		item.SourceMessageID = &v
	}
	if embeddingHash.Valid {
		v := embeddingHash.String
		item.EmbeddingHash = &v
	}
	return &item, nil
}
