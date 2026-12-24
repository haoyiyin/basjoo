package kb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/vector"
)

// URLService manages URL knowledge sources and their derived documents.
type URLService struct {
	sqlDB *sql.DB
	vec   vector.Store
	proc  *DocumentProcessor
	cr    *crawler.Crawler
	lock  *crawler.TaskLock
	cfg   *config.Config
}

// NewURLService builds a URLService.
func NewURLService(sqlDB *sql.DB, vec vector.Store, proc *DocumentProcessor, cr *crawler.Crawler, lock *crawler.TaskLock, cfg *config.Config) *URLService {
	if lock == nil {
		lock = crawler.DefaultTaskLock
	}
	if cr == nil {
		cr = crawler.NewCrawler(cfg)
	}
	if proc == nil {
		proc = NewDocumentProcessor(sqlDB, vec, cfg, nil)
	}
	return &URLService{sqlDB: sqlDB, vec: vec, proc: proc, cr: cr, lock: lock, cfg: cfg}
}

// URLRefetchParams drives ProcessURLRefetch.
type URLRefetchParams struct {
	KBID          string
	URLIDs        []int64
	Force         bool
	JobID         string
	SourceAgentID *string
	ReleaseLock   bool
	ParentJobID   string
}

// SiteCrawlParams drives ProcessSiteCrawl.
type SiteCrawlParams struct {
	KBID          string
	StartURL      string
	URL           string
	SiteURL       string
	MaxDepth      int
	MaxPages      int
	Depth         int
	Pages         int
	JobID         string
	SourceAgentID *string
}

func (s *URLService) ssrfEnabled() bool {
	return s.cfg != nil && s.cfg.SSRFProtectionEnabled
}

func (s *URLService) isCancelled(ctx context.Context, kbID, jobID, parentJobID string) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if s.lock == nil {
		return false
	}
	if jobID != "" && s.lock.IsCancelled(kbID, jobID) {
		return true
	}
	if parentJobID != "" && s.lock.IsCancelled(kbID, parentJobID) {
		return true
	}
	return false
}

func truncateError(err error, limit int) string {
	if err == nil {
		return ""
	}
	runes := []rune(err.Error())
	if len(runes) > limit {
		runes = runes[:limit]
	}
	return string(runes)
}

func (s *URLService) markURLSourceFailed(ctx context.Context, urlID int64, message string, truncate bool) {
	if truncate {
		runes := []rune(message)
		if len(runes) > 500 {
			message = string(runes[:500])
		}
	}
	_, _ = s.sqlDB.ExecContext(ctx,
		`UPDATE url_sources SET status = 'failed', last_error = ?, is_indexed = 0, updated_at = ?
		 WHERE id = ?`,
		message, time.Now().UTC(), urlID,
	)
}

func (s *URLService) kbWorkspaceID(ctx context.Context, kbID string) (int64, bool, error) {
	var workspaceID int64
	err := s.sqlDB.QueryRowContext(ctx,
		`SELECT workspace_id FROM knowledge_bases WHERE id = ?`, kbID,
	).Scan(&workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return workspaceID, true, nil
}

func (s *URLService) latestURLDocument(ctx context.Context, kbID string, urlID int64) (*models.KbDocument, error) {
	row := s.sqlDB.QueryRowContext(ctx,
		`SELECT `+kbDocumentColumns+` FROM kb_documents
		 WHERE kb_id = ? AND filename = ?
		 ORDER BY created_at DESC, id DESC LIMIT 1`,
		kbID, URLDocumentFilename(urlID),
	)
	doc, err := scanKbDocument(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return doc, err
}

func (s *URLService) dropStaleURLDocuments(ctx context.Context, kbID string, urlID int64, keepDocID string) int {
	rows, err := s.sqlDB.QueryContext(ctx,
		`SELECT id FROM kb_documents
		 WHERE kb_id = ? AND filename = ? AND id != ?`,
		kbID, URLDocumentFilename(urlID), keepDocID,
	)
	if err != nil {
		return 0
	}
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			break
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		if s.vec != nil {
			if err := s.vec.DeletePointsByDocID(ctx, kbID, id); err != nil {
				log.Printf("[URL Refetch] Could not delete vectors for stale doc %s: %v", id, err)
			}
		}
		_, _ = s.sqlDB.ExecContext(ctx, `DELETE FROM kb_chunks WHERE doc_id = ?`, id)
		_, _ = s.sqlDB.ExecContext(ctx, `DELETE FROM kb_documents WHERE id = ?`, id)
	}
	return len(ids)
}

func (s *URLService) processOneURL(ctx context.Context, kbID string, workspaceID int64, source models.URLSource, params URLRefetchParams) error {
	url := source.URL
	urlID := source.ID
	if safe, reason := crawler.ValidateURLSafe(url, s.ssrfEnabled()); !safe {
		message := "URL safety check failed: " + reason
		_, _ = s.sqlDB.ExecContext(ctx,
			`UPDATE url_sources SET status = 'failed', last_error = ?, updated_at = ? WHERE id = ?`,
			message, time.Now().UTC(), urlID,
		)
		return nil
	}
	now := time.Now().UTC()
	if _, err := s.sqlDB.ExecContext(ctx,
		`UPDATE url_sources SET status = 'fetching', last_fetch_at = ?, updated_at = ? WHERE id = ?`,
		now, now, urlID,
	); err != nil {
		return err
	}
	agentID := ""
	if params.SourceAgentID != nil {
		agentID = *params.SourceAgentID
	}
	result := s.cr.Fetch(ctx, url, agentID, workspaceID)
	if !result.Success || result.Error != "" {
		errMsg := result.Error
		if errMsg == "" {
			errMsg = "Fetch failed"
		}
		_, _ = s.sqlDB.ExecContext(ctx,
			`UPDATE url_sources SET status = 'failed', last_error = ?, is_indexed = 0, updated_at = ? WHERE id = ?`,
			errMsg, time.Now().UTC(), urlID,
		)
		return nil
	}
	content := result.Content
	contentHash := models.ComputeContentHash(content)
	itemHash := models.ComputeItemHash(content)
	previousDoc, err := s.latestURLDocument(ctx, kbID, urlID)
	if err != nil {
		return err
	}
	if !params.Force && previousDoc != nil && previousDoc.Status != nil &&
		*previousDoc.Status == "ready" && previousDoc.ItemHash != nil && *previousDoc.ItemHash == itemHash {
		now = time.Now().UTC()
		_, err := s.sqlDB.ExecContext(ctx,
			`UPDATE url_sources
			 SET status = 'success', last_fetch_at = ?, is_indexed = 1,
			     last_error = NULL, updated_at = ?
			 WHERE id = ?`,
			now, now, urlID,
		)
		return err
	}

	title := result.Title
	var titleValue any
	if title != "" {
		titleValue = title
	}
	finalURL := result.FinalURL
	if finalURL == "" {
		finalURL = result.URL
	}
	if finalURL == "" {
		finalURL = url
	}
	fetchMeta := map[string]any{
		"status_code": nil,
		"final_url":   finalURL,
	}
	if result.Metadata != nil {
		if statusCode, ok := result.Metadata["status_code"]; ok {
			fetchMeta["status_code"] = statusCode
		}
	}
	fetchMetaJSON, err := json.Marshal(fetchMeta)
	if err != nil {
		return err
	}
	now = time.Now().UTC()
	if _, err := s.sqlDB.ExecContext(ctx,
		`UPDATE url_sources
		 SET title = ?, content = ?, content_hash = ?, status = 'success',
		     fetch_metadata = ?, updated_at = ?
		 WHERE id = ?`,
		titleValue, content, contentHash, string(fetchMetaJSON), now, urlID,
	); err != nil {
		return err
	}
	if s.isCancelled(ctx, kbID, params.JobID, params.ParentJobID) {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return nil
	}

	doc, err := s.proc.CreateDocumentRecord(ctx, s.sqlDB, workspaceID, kbID,
		URLDocumentFilename(urlID), int64(len(content)), params.SourceAgentID)
	if err != nil {
		return err
	}
	path, err := s.proc.SaveUploadedFile(workspaceID, kbID, doc.ID, URLDocumentFilename(urlID), []byte(content))
	if err != nil {
		return err
	}
	metadataJSON, err := json.Marshal(map[string]any{
		"source_type":  "url",
		"source_url":   url,
		"source_title": title,
	})
	if err != nil {
		return err
	}
	if _, err := s.sqlDB.ExecContext(ctx,
		`UPDATE kb_documents
		 SET storage_path = ?, file_type = 'txt', metadata_json = ?, item_hash = ?
		 WHERE id = ?`,
		path, string(metadataJSON), itemHash, doc.ID,
	); err != nil {
		return err
	}
	if err := s.proc.ProcessDocument(ctx, doc.ID, kbID); err != nil {
		return err
	}
	var docStatus sql.NullString
	err = s.sqlDB.QueryRowContext(ctx,
		`SELECT status FROM kb_documents WHERE id = ? AND kb_id = ?`, doc.ID, kbID,
	).Scan(&docStatus)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	indexed := docStatus.Valid && docStatus.String == "ready"
	if indexed {
		s.dropStaleURLDocuments(ctx, kbID, urlID, doc.ID)
	}
	_, err = s.sqlDB.ExecContext(ctx,
		`UPDATE url_sources SET is_indexed = ?, updated_at = ? WHERE id = ?`,
		indexed, time.Now().UTC(), urlID,
	)
	return err
}

// ProcessURLRefetch fetches the selected (or all) URL rows and indexes them
// into the KB. Unchanged pages skip parse/chunk/embed entirely.
func (s *URLService) ProcessURLRefetch(ctx context.Context, params URLRefetchParams) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if params.ReleaseLock && s.lock != nil {
		defer s.lock.ReleaseTask(params.KBID, params.JobID)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.isCancelled(ctx, params.KBID, params.JobID, params.ParentJobID) {
		return nil
	}
	workspaceID, found, err := s.kbWorkspaceID(ctx, params.KBID)
	if err != nil {
		return err
	}
	if !found {
		log.Printf("[URL Refetch] KB %s not found", params.KBID)
		return nil
	}
	query := `SELECT ` + urlSourceColumns + ` FROM url_sources
		WHERE kb_id = ? AND status IN ('pending', 'success', 'failed')`
	args := []any{params.KBID}
	if len(params.URLIDs) > 0 {
		idPlaceholders := make([]string, len(params.URLIDs))
		for i, id := range params.URLIDs {
			idPlaceholders[i] = "?"
			args = append(args, id)
		}
		query += " AND id IN (" + strings.Join(idPlaceholders, ",") + ")"
	}
	query += " ORDER BY id ASC"
	rows, err := s.sqlDB.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	urls := make([]models.URLSource, 0)
	for rows.Next() {
		u, err := scanURLSource(rows)
		if err != nil {
			rows.Close()
			return err
		}
		urls = append(urls, *u)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for _, source := range urls {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.isCancelled(ctx, params.KBID, params.JobID, params.ParentJobID) {
			return nil
		}
		if err := s.processOneURL(ctx, params.KBID, workspaceID, source, params); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.markURLSourceFailed(ctx, source.ID, err.Error(), true)
		}
	}
	return nil
}

func (s *URLService) storeCrawlError(ctx context.Context, kbID, startURL, errorMsg string) error {
	normalized := models.NormalizeURL(startURL)
	var id int64
	err := s.sqlDB.QueryRowContext(ctx,
		`SELECT id FROM url_sources WHERE kb_id = ? AND normalized_url = ? LIMIT 1`,
		kbID, normalized,
	).Scan(&id)
	now := time.Now().UTC()
	if err == nil {
		_, err = s.sqlDB.ExecContext(ctx,
			`UPDATE url_sources SET status = 'failed', last_error = ?, updated_at = ? WHERE id = ?`,
			errorMsg, now, id,
		)
		return err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = s.sqlDB.ExecContext(ctx,
		`INSERT INTO url_sources (kb_id, url, normalized_url, status, last_error, created_at, updated_at)
		 VALUES (?, ?, ?, 'failed', ?, ?, ?)`,
		kbID, startURL, normalized, errorMsg, now, now,
	)
	return err
}

// ProcessSiteCrawl crawls a site into URL rows and then indexes them.
func (s *URLService) ProcessSiteCrawl(ctx context.Context, params SiteCrawlParams) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.lock != nil && params.KBID != "" {
		defer s.lock.ReleaseTask(params.KBID, params.JobID)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.isCancelled(ctx, params.KBID, params.JobID, "") {
		return nil
	}
	startURL := strings.TrimSpace(params.StartURL)
	if startURL == "" {
		startURL = strings.TrimSpace(params.URL)
	}
	if startURL == "" {
		startURL = strings.TrimSpace(params.SiteURL)
	}
	if safe, reason := crawler.ValidateURLSafe(startURL, s.ssrfEnabled()); !safe {
		_ = s.storeCrawlError(ctx, params.KBID, startURL, "URL safety check failed: "+reason)
		return nil
	}
	if s.isCancelled(ctx, params.KBID, params.JobID, "") {
		return nil
	}
	workspaceID, found, err := s.kbWorkspaceID(ctx, params.KBID)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	maxDepth := params.MaxDepth
	if maxDepth <= 0 {
		maxDepth = params.Depth
	}
	if maxDepth <= 0 {
		maxDepth = 2
	}
	maxPages := params.MaxPages
	if maxPages <= 0 {
		maxPages = params.Pages
	}
	if maxPages <= 0 {
		maxPages = 20
	}
	agentID := ""
	if params.SourceAgentID != nil {
		agentID = *params.SourceAgentID
	}
	shouldCancel := func() bool {
		return ctx.Err() != nil || (s.lock != nil && s.lock.IsCancelled(params.KBID, params.JobID))
	}
	results := s.cr.CrawlSite(ctx, startURL, maxDepth, maxPages, agentID, workspaceID, shouldCancel)
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.isCancelled(ctx, params.KBID, params.JobID, "") {
		return nil
	}
	validPages := make([]crawler.CrawlPageResult, 0, len(results))
	seenNorms := make(map[string]bool)
	for _, page := range results {
		if page.Error != "" || page.URL == "" {
			continue
		}
		norm := models.NormalizeURL(page.URL)
		if seenNorms[norm] {
			continue
		}
		seenNorms[norm] = true
		validPages = append(validPages, page)
	}
	createdCount := 0
	for _, page := range validPages {
		if s.isCancelled(ctx, params.KBID, params.JobID, "") {
			return nil
		}
		normalized := models.NormalizeURL(page.URL)
		var existingID int64
		err := s.sqlDB.QueryRowContext(ctx,
			`SELECT id FROM url_sources WHERE kb_id = ? AND normalized_url = ? LIMIT 1`,
			params.KBID, normalized,
		).Scan(&existingID)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var titleValue any
		if page.Title != "" {
			titleValue = page.Title
		}
		now := time.Now().UTC()
		result, err := s.sqlDB.ExecContext(ctx,
			`INSERT OR IGNORE INTO url_sources
			 (kb_id, url, normalized_url, status, title, created_at, updated_at)
			 VALUES (?, ?, ?, 'pending', ?, ?, ?)`,
			params.KBID, page.URL, normalized, titleValue, now, now,
		)
		if err != nil {
			return err
		}
		if affected, err := result.RowsAffected(); err == nil && affected > 0 {
			createdCount++
		}
	}
	if createdCount == 0 {
		msg := fmt.Sprintf(
			"No pages discovered from %s. Crawl returned %d results (%d valid). "+
				"The site may have no sub-links or the start page may be unreachable.",
			startURL, len(results), len(validPages),
		)
		_ = s.storeCrawlError(ctx, params.KBID, startURL, msg)
	}
	if s.isCancelled(ctx, params.KBID, params.JobID, "") {
		return nil
	}
	if len(validPages) > 0 {
		refetchParams := URLRefetchParams{
			KBID:          params.KBID,
			URLIDs:        nil,
			Force:         false,
			JobID:         params.JobID + "_refetch",
			SourceAgentID: params.SourceAgentID,
			ReleaseLock:   false,
			ParentJobID:   params.JobID,
		}
		if err := s.ProcessURLRefetch(ctx, refetchParams); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			_ = s.storeCrawlError(ctx, params.KBID, startURL, "Site crawl failed: "+truncateError(err, 500))
		}
	}
	return nil
}

// ProcessIndexRebuild clears the KB's index (when forced), marks URL rows
// unindexed and refetches every URL with force=true.
func (s *URLService) ProcessIndexRebuild(ctx context.Context, kbID string, force bool, jobID string, sourceAgentID *string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.lock != nil {
		defer s.lock.ReleaseTask(kbID, jobID)
	}
	row := s.sqlDB.QueryRowContext(ctx, `SELECT `+kbColumns+` FROM knowledge_bases WHERE id = ?`, kbID)
	kb, err := scanKB(row)
	if errors.Is(err, sql.ErrNoRows) {
		log.Printf("[Index Rebuild] KB %s not found", kbID)
		return nil
	}
	if err != nil {
		return err
	}
	if force && s.vec != nil {
		dimension := vector.FallbackEmbeddingDimension(kb.EmbeddingModel)
		if kb.EmbeddingDimension != nil && *kb.EmbeddingDimension > 0 {
			dimension = *kb.EmbeddingDimension
		}
		if err := s.vec.DeleteCollection(ctx, kbID); err != nil {
			return err
		}
		if _, err := s.vec.EnsureCollection(ctx, kbID, dimension); err != nil {
			return err
		}
	}
	if _, err := s.sqlDB.ExecContext(ctx,
		`UPDATE url_sources SET is_indexed = 0, updated_at = ? WHERE kb_id = ?`,
		time.Now().UTC(), kbID,
	); err != nil {
		return err
	}
	err = s.ProcessURLRefetch(ctx, URLRefetchParams{
		KBID:          kbID,
		URLIDs:        nil,
		Force:         true,
		JobID:         jobID + "_refetch",
		SourceAgentID: sourceAgentID,
		ReleaseLock:   false,
		ParentJobID:   jobID,
	})
	return err
}

// RepairURLIndexedStatus reconciles success URL rows against their document.
func (s *URLService) RepairURLIndexedStatus(ctx context.Context, kbID string) (map[string]int, error) {
	rows, err := s.sqlDB.QueryContext(ctx,
		`SELECT id FROM url_sources
		 WHERE kb_id = ? AND status = 'success' AND is_indexed = 0
		 ORDER BY id ASC`, kbID,
	)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	fixed, repairErrors := 0, 0
	for _, urlID := range ids {
		doc, err := s.latestURLDocument(ctx, kbID, urlID)
		if err != nil {
			repairErrors++
			continue
		}
		if doc != nil && doc.Status != nil && *doc.Status == "ready" {
			if _, err := s.sqlDB.ExecContext(ctx,
				`UPDATE url_sources SET is_indexed = 1 WHERE id = ?`, urlID,
			); err != nil {
				repairErrors++
			} else {
				fixed++
			}
		} else if doc == nil || (doc.Status != nil && *doc.Status == "error") {
			repairErrors++
		}
	}
	var alreadyCorrect int
	if err := s.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM url_sources
		 WHERE kb_id = ? AND status = 'success' AND is_indexed = 1`, kbID,
	).Scan(&alreadyCorrect); err != nil {
		return nil, err
	}
	return map[string]int{
		"fixed":           fixed,
		"already_correct": alreadyCorrect,
		"errors":          repairErrors,
	}, nil
}

// DeleteURLDocuments deletes the URL-derived documents (vectors, chunks, files
// and rows) matching the optional agent/URL filters. URLSource rows are kept.
func (s *URLService) DeleteURLDocuments(ctx context.Context, kbID string, sourceAgentID *string, urlIDs []int64) (map[string]int, error) {
	counters := map[string]int{"docs": 0, "chunks": 0, "qdrant": 0, "files": 0}
	filters := []string{"kb_id = ?", "filename LIKE ? ESCAPE '\\'"}
	args := []any{kbID, URLDocPrefix}
	if sourceAgentID != nil {
		filters = append(filters, "source_agent_id = ?")
		args = append(args, *sourceAgentID)
	}
	if urlIDs != nil {
		if len(urlIDs) == 0 {
			return counters, nil
		}
		placeholders := make([]string, len(urlIDs))
		for i, id := range urlIDs {
			placeholders[i] = "?"
			args = append(args, URLDocumentFilename(id))
		}
		filters = append(filters, "filename IN ("+strings.Join(placeholders, ",")+")")
	}
	rows, err := s.sqlDB.QueryContext(ctx,
		`SELECT id, storage_path FROM kb_documents WHERE `+strings.Join(filters, " AND "),
		args...,
	)
	if err != nil {
		return nil, err
	}
	type urlDoc struct {
		id          string
		storagePath string
	}
	docs := make([]urlDoc, 0)
	for rows.Next() {
		var id string
		var storagePath sql.NullString
		if err := rows.Scan(&id, &storagePath); err != nil {
			rows.Close()
			return nil, err
		}
		item := urlDoc{id: id}
		if storagePath.Valid {
			item.storagePath = storagePath.String
		}
		docs = append(docs, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(docs) == 0 {
		return counters, nil
	}
	for _, doc := range docs {
		if s.vec != nil {
			if err := s.vec.DeletePointsByDocID(ctx, kbID, doc.id); err != nil {
				log.Printf("Failed to delete vector points for doc %s: %v", doc.id, err)
			} else {
				counters["qdrant"]++
			}
		}
	}
	docIDs := make([]string, len(docs))
	placeholders := make([]string, len(docs))
	chunkArgs := make([]any, len(docs))
	for i, doc := range docs {
		docIDs[i] = doc.id
		placeholders[i] = "?"
		chunkArgs[i] = doc.id
	}
	chunkResult, err := s.sqlDB.ExecContext(ctx,
		`DELETE FROM kb_chunks WHERE doc_id IN (`+strings.Join(placeholders, ",")+`)`,
		chunkArgs...,
	)
	if err != nil {
		return nil, err
	}
	if affected, err := chunkResult.RowsAffected(); err == nil {
		counters["chunks"] = int(affected)
	}
	for _, doc := range docs {
		if doc.storagePath == "" {
			continue
		}
		if _, err := os.Stat(doc.storagePath); err != nil {
			continue
		}
		dir := filepath.Dir(doc.storagePath)
		if _, err := os.Stat(dir); err == nil {
			if err := os.RemoveAll(dir); err != nil {
				log.Printf("Failed to delete file for doc %s: %v", doc.id, err)
			} else {
				counters["files"]++
			}
		}
	}
	if _, err := s.sqlDB.ExecContext(ctx,
		`DELETE FROM kb_documents WHERE id IN (`+strings.Join(placeholders, ",")+`)`,
		chunkArgs...,
	); err != nil {
		return nil, err
	}
	counters["docs"] = len(docs)
	return counters, nil
}

// ReportUnchangedURLs returns URL row IDs whose stored document is ready and
// whose item hash still matches the stored content after normalisation.
func (s *URLService) ReportUnchangedURLs(ctx context.Context, kbID string) ([]int64, error) {
	rows, err := s.sqlDB.QueryContext(ctx,
		`SELECT `+urlSourceColumns+` FROM url_sources
		 WHERE kb_id = ? AND status = 'success' AND is_indexed = 1
		 ORDER BY id ASC`, kbID,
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
	unchanged := make([]int64, 0)
	for _, source := range sources {
		doc, err := s.latestURLDocument(ctx, kbID, source.ID)
		if err != nil {
			return nil, err
		}
		if doc == nil || doc.Status == nil || *doc.Status != "ready" {
			continue
		}
		if doc.ItemHash == nil {
			continue
		}
		content := ""
		if source.Content != nil {
			content = *source.Content
		}
		if *doc.ItemHash == models.ComputeItemHash(content) {
			unchanged = append(unchanged, source.ID)
		}
	}
	return unchanged, nil
}
