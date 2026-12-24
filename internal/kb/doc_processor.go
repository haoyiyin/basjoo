package kb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/docparse"
	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/ops"
	"github.com/haoyiyin/basjoo/internal/vector"
)

// EmbedFunc is the embedding provider seam used by document processing,
// retrieval and Q&A sync.
type EmbedFunc func(ctx context.Context, texts []string, model, baseURL, apiKey string) ([][]float32, error)

// URLDocPrefix matches URL-derived document filenames in SQL LIKE clauses.
const URLDocPrefix = "url\\_%"

// URLDocumentFilename is the one name a URL-derived document gets.
func URLDocumentFilename(urlID int64) string {
	return fmt.Sprintf("url_%d.txt", urlID)
}

// GetEmbeddingAPIKey resolves the decrypted embedding key from the owning KB.
func GetEmbeddingAPIKey(kb *models.KnowledgeBase, enc *crypto.Encryptor) string {
	if kb == nil || kb.EmbeddingAPIKey == nil || *kb.EmbeddingAPIKey == "" {
		return ""
	}
	raw := *kb.EmbeddingAPIKey
	if enc == nil {
		if crypto.IsEncrypted(raw) {
			return ""
		}
		return raw
	}
	decrypted, err := enc.Decrypt(raw)
	if err != nil {
		return ""
	}
	return decrypted
}

// DocumentProcessor saves, parses, chunks, embeds and indexes KB documents.
type DocumentProcessor struct {
	sqlDB      *sql.DB
	vec        vector.Store
	cfg        *config.Config
	enc        *crypto.Encryptor
	Parser     *docparse.Parser
	EmbedFn    EmbedFunc
	UploadRoot string
}

// NewDocumentProcessor builds a DocumentProcessor with production defaults.
func NewDocumentProcessor(sqlDB *sql.DB, vec vector.Store, cfg *config.Config, enc *crypto.Encryptor) *DocumentProcessor {
	root := "/app/data/kb_uploads"
	if cfg != nil && strings.TrimSpace(cfg.UploadsRoot) != "" {
		root = cfg.UploadsRoot
	}
	return &DocumentProcessor{
		sqlDB:      sqlDB,
		vec:        vec,
		cfg:        cfg,
		enc:        enc,
		Parser:     docparse.NewParser(),
		EmbedFn:    docparse.EmbedTexts,
		UploadRoot: root,
	}
}

// CreateDocumentRecord inserts a pending kb_documents row and returns it.
func (p *DocumentProcessor) CreateDocumentRecord(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, workspaceID int64, kbID, filename string, fileSize int64, sourceAgentID *string) (*models.KbDocument, error) {
	if workspaceID == 0 {
		return nil, errors.New("workspace_id required")
	}
	if exec == nil {
		return nil, errors.New("nil executor")
	}
	id := uuid.NewString()
	now := time.Now().UTC()
	var sourceAgent any
	if sourceAgentID != nil {
		sourceAgent = *sourceAgentID
	}
	_, err := exec.ExecContext(ctx,
		`INSERT INTO kb_documents (
			id, kb_id, source_agent_id, filename, file_size, status, created_at
		) VALUES (?, ?, ?, ?, ?, 'pending', ?)`,
		id, kbID, sourceAgent, filename, fileSize, now,
	)
	if err != nil {
		return nil, err
	}
	status := "pending"
	return &models.KbDocument{
		ID:            id,
		KBID:          kbID,
		SourceAgentID: sourceAgentID,
		Filename:      filename,
		FileSize:      &fileSize,
		Status:        &status,
		CreatedAt:     models.FlexTime{Time: now},
	}, nil
}

// SaveUploadedFile writes document bytes to the workspace/KB/document tree.
func (p *DocumentProcessor) SaveUploadedFile(workspaceID int64, kbID, docID, filename string, content []byte) (string, error) {
	root := p.UploadRoot
	if strings.TrimSpace(root) == "" {
		root = "/app/data/kb_uploads"
	}
	dir := filepath.Join(root, strconv.FormatInt(workspaceID, 10), kbID, docID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	safeName := docparse.SanitiseUploadFilename(filename)
	if safeName == "" {
		safeName = "unnamed"
	}
	path := filepath.Join(dir, safeName)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

func (p *DocumentProcessor) updateDocStage(ctx context.Context, docID string, status, stage string) error {
	_, err := p.sqlDB.ExecContext(ctx,
		`UPDATE kb_documents SET status = ?, processing_stage = ? WHERE id = ?`,
		status, stage, docID,
	)
	return err
}

func formatProcessingErrorMessage(err error) string {
	raw := ""
	if err != nil {
		raw = err.Error()
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if err != nil {
			raw = fmt.Sprintf("%T", err)
		}
	}
	var builder strings.Builder
	for _, r := range raw {
		if unicode.IsPrint(r) {
			builder.WriteRune(r)
		} else {
			builder.WriteRune(' ')
		}
	}
	safe := strings.Join(strings.Fields(builder.String()), " ")
	if safe == "" {
		safe = "DOCUMENT_PROCESSING_FAILED"
	}
	runes := []rune(safe)
	if len(runes) > models.ProcessingErrorMessageMaxLength {
		runes = runes[:models.ProcessingErrorMessageMaxLength]
	}
	return string(runes)
}

func (p *DocumentProcessor) markDocumentError(ctx context.Context, docID string, processErr error) {
	message := formatProcessingErrorMessage(processErr)
	_, _ = p.sqlDB.ExecContext(ctx,
		`UPDATE kb_documents
		 SET status = 'error', processing_stage = 'failed', error_message = ?
		 WHERE id = ?`,
		message, docID,
	)
}

func metadataString(metadata map[string]any, key, fallback string) string {
	if metadata == nil {
		return fallback
	}
	value, ok := metadata[key]
	if !ok || value == nil {
		return fallback
	}
	if text, ok := value.(string); ok {
		return text
	}
	return fmt.Sprint(value)
}

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}

func (p *DocumentProcessor) processLoadedDocument(ctx context.Context, doc *models.KbDocument) error {
	kb, err := p.getKnowledgeBaseByID(ctx, doc.KBID)
	if err != nil {
		return err
	}
	if kb == nil {
		return errors.New("KB not found")
	}

	storagePath := ""
	if doc.StoragePath != nil {
		storagePath = *doc.StoragePath
	}
	fileType := ""
	if doc.FileType != nil {
		fileType = *doc.FileType
	}
	parser := p.Parser
	if parser == nil {
		parser = docparse.NewParser()
	}
	text, err := parser.ParseWithRetry(storagePath, fileType)
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" {
		return errors.New(docparse.InvalidTextEmptyMessage)
	}

	if err := p.updateDocStage(ctx, doc.ID, "processing", "chunking"); err != nil {
		return err
	}
	chunkSize := kb.ChunkSize
	if chunkSize <= 0 {
		chunkSize = 512
	}
	chunkOverlap := kb.ChunkOverlap
	chunks := docparse.ChunkText(text, chunkSize, chunkOverlap)
	if len(chunks) == 0 {
		return errors.New("No chunks generated")
	}

	if err := p.updateDocStage(ctx, doc.ID, "processing", "embedding"); err != nil {
		return err
	}
	model := kb.EmbeddingModel
	baseURL := ""
	if kb.EmbeddingBaseURL != nil {
		baseURL = *kb.EmbeddingBaseURL
	}
	apiKey := GetEmbeddingAPIKey(kb, p.enc)
	embedFn := p.EmbedFn
	if embedFn == nil {
		embedFn = docparse.EmbedTexts
	}
	embeddings, err := embedFn(ctx, chunks, model, baseURL, apiKey)
	if err != nil {
		return err
	}
	if len(embeddings) != len(chunks) {
		return errors.New("Embedding count mismatch")
	}
	measuredDimension := 0
	if len(embeddings) > 0 {
		measuredDimension = len(embeddings[0])
	}
	if measuredDimension > 0 && (kb.EmbeddingDimension == nil || *kb.EmbeddingDimension != measuredDimension) {
		if _, err := p.sqlDB.ExecContext(ctx,
			`UPDATE knowledge_bases SET embedding_dimension = ? WHERE id = ?`,
			measuredDimension, kb.ID,
		); err != nil {
			return err
		}
		dim := measuredDimension
		kb.EmbeddingDimension = &dim
	}

	metadata := map[string]any{}
	if doc.MetadataJSON != nil && strings.TrimSpace(*doc.MetadataJSON) != "" {
		_ = json.Unmarshal([]byte(*doc.MetadataJSON), &metadata)
	}
	sourceType := metadataString(metadata, "source_type", "file")
	sourceURL := metadataString(metadata, "source_url", "")
	sourceTitle := metadataString(metadata, "source_title", "")
	var payloadAgent any
	if doc.SourceAgentID != nil && *doc.SourceAgentID != "" {
		payloadAgent = *doc.SourceAgentID
	}

	points := make([]vector.Point, 0, len(chunks))
	chunkRecords := make([]models.KbChunk, 0, len(chunks))
	for idx, chunk := range chunks {
		pointID := uuid.NewString()
		payload := map[string]any{
			"kb_id":           doc.KBID,
			"doc_id":          doc.ID,
			"chunk_index":     idx,
			"text":            truncateRunes(chunk, 2000),
			"filename":        doc.Filename,
			"source_type":     sourceType,
			"source_url":      sourceURL,
			"source_title":    sourceTitle,
			"source_agent_id": payloadAgent,
		}
		points = append(points, vector.Point{ID: pointID, Vector: embeddings[idx], Payload: payload})
		chunkRecords = append(chunkRecords, models.KbChunk{
			ID:         uuid.NewString(),
			KBID:       doc.KBID,
			DocID:      doc.ID,
			VectorID:   &pointID,
			ChunkIndex: idx,
		})
	}

	if err := p.updateDocStage(ctx, doc.ID, "processing", "indexing"); err != nil {
		return err
	}
	dimension := measuredDimension
	if dimension <= 0 {
		if kb.EmbeddingDimension != nil {
			dimension = *kb.EmbeddingDimension
		}
		if dimension <= 0 {
			dimension = vector.FallbackEmbeddingDimension(model)
		}
	}
	if p.vec == nil {
		return errors.New("vector store not configured")
	}
	if _, err := p.vec.EnsureCollection(ctx, doc.KBID, dimension); err != nil {
		return err
	}
	if _, err := p.vec.BatchUpsertPoints(ctx, doc.KBID, points, 100); err != nil {
		return err
	}
	for i := range chunkRecords {
		rec := &chunkRecords[i]
		if _, err := p.sqlDB.ExecContext(ctx,
			`INSERT INTO kb_chunks (id, kb_id, doc_id, vector_id, chunk_index, created_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			rec.ID, rec.KBID, rec.DocID, *rec.VectorID, rec.ChunkIndex, time.Now().UTC(),
		); err != nil {
			return err
		}
	}
	if _, err := p.sqlDB.ExecContext(ctx,
		`UPDATE kb_documents
		 SET status = 'ready', processing_stage = 'done', chunk_count = ?, error_message = NULL
		 WHERE id = ?`,
		len(chunks), doc.ID,
	); err != nil {
		return err
	}
	if _, err := p.sqlDB.ExecContext(ctx,
		`UPDATE knowledge_bases SET is_locked = 1 WHERE id = ?`, doc.KBID,
	); err != nil {
		return err
	}
	if doc.SourceAgentID != nil && *doc.SourceAgentID != "" {
		if err := ops.EnqueueWebhookForAgentID(ctx, p.sqlDB, *doc.SourceAgentID, "document.indexed", map[string]any{
			"document_id": doc.ID,
			"filename":    doc.Filename,
			"chunk_count": len(chunks),
		}); err != nil {
			return err
		}
	}
	return nil
}

func (p *DocumentProcessor) getKnowledgeBaseByID(ctx context.Context, kbID string) (*models.KnowledgeBase, error) {
	row := p.sqlDB.QueryRowContext(ctx, `SELECT `+kbColumns+` FROM knowledge_bases WHERE id = ?`, kbID)
	kb, err := scanKB(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return kb, err
}

// ProcessDocument runs parse → chunk → embed → index for one pending document.
// Processing failures are persisted on the row; the row never remains stuck in
// processing. A missing or already-finished row is a no-op.
func (p *DocumentProcessor) ProcessDocument(ctx context.Context, docID, kbID string) error {
	row := p.sqlDB.QueryRowContext(ctx,
		`SELECT `+kbDocumentColumns+` FROM kb_documents WHERE id = ? AND kb_id = ?`,
		docID, kbID,
	)
	doc, err := scanKbDocument(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if doc.Status == nil || (*doc.Status != "pending" && *doc.Status != "processing") {
		return nil
	}
	if err := p.updateDocStage(ctx, doc.ID, "processing", "parsing"); err != nil {
		return err
	}
	if err := p.processLoadedDocument(ctx, doc); err != nil {
		p.markDocumentError(ctx, docID, err)
		return nil
	}
	return nil
}

// GetDocumentProgress returns the persisted processing state for a document.
func (p *DocumentProcessor) GetDocumentProgress(ctx context.Context, docID string) (map[string]any, error) {
	var status, errorMessage, stage sql.NullString
	var chunkCount sql.NullInt64
	err := p.sqlDB.QueryRowContext(ctx,
		`SELECT status, chunk_count, error_message, processing_stage
		 FROM kb_documents WHERE id = ?`, docID,
	).Scan(&status, &chunkCount, &errorMessage, &stage)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]any{"status": "not_found"}, nil
	}
	if err != nil {
		return nil, err
	}
	result := map[string]any{}
	if status.Valid {
		result["status"] = status.String
	} else {
		result["status"] = nil
	}
	if chunkCount.Valid {
		result["chunk_count"] = int(chunkCount.Int64)
	} else {
		result["chunk_count"] = 0
	}
	if errorMessage.Valid {
		result["error_message"] = errorMessage.String
	} else {
		result["error_message"] = nil
	}
	if stage.Valid {
		result["processing_stage"] = stage.String
	} else {
		result["processing_stage"] = nil
	}
	return result, nil
}

// DeleteDocument removes a document's vectors, chunks, file and row.
func (p *DocumentProcessor) DeleteDocument(ctx context.Context, kbID, docID string) error {
	if p.vec != nil {
		_ = p.vec.DeletePointsByDocID(ctx, kbID, docID)
	}
	if _, err := p.sqlDB.ExecContext(ctx, `DELETE FROM kb_chunks WHERE doc_id = ?`, docID); err != nil {
		return err
	}
	var storagePath sql.NullString
	err := p.sqlDB.QueryRowContext(ctx,
		`SELECT storage_path FROM kb_documents WHERE id = ? AND kb_id = ?`, docID, kbID,
	).Scan(&storagePath)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if storagePath.Valid && storagePath.String != "" {
		_ = os.Remove(storagePath.String)
	}
	_, err = p.sqlDB.ExecContext(ctx,
		`DELETE FROM kb_documents WHERE id = ? AND kb_id = ?`, docID, kbID,
	)
	return err
}
