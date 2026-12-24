package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/kb"
	"github.com/haoyiyin/basjoo/internal/ops"
)

// WebhookDeliveryScheduler drains the webhook_deliveries queue in bounded
// batches.
type WebhookDeliveryScheduler struct {
	DB         *sql.DB
	Enc        *crypto.Encryptor
	HTTPClient *http.Client
	Now        func() time.Time
	Interval   time.Duration
	BatchSize  int
}

// NewWebhookDeliveryScheduler builds a WebhookDeliveryScheduler.
func NewWebhookDeliveryScheduler(deps Deps) *WebhookDeliveryScheduler {
	d := deps.normalized()
	return &WebhookDeliveryScheduler{
		DB:         d.DB,
		Enc:        d.Enc,
		HTTPClient: d.HTTPClient,
		Now:        d.Now,
		Interval:   DefaultWebhookInterval,
		BatchSize:  ops.WebhookBatchSize,
	}
}

func (s *WebhookDeliveryScheduler) run(ctx context.Context) {
	runPeriodic(ctx, "webhook_delivery", s.interval(), 0, false, func(ctx context.Context) {
		if _, err := s.DeliverPendingWebhooks(ctx); err != nil {
			log.Printf("[scheduler] webhook_delivery tick failed: %v", err)
		}
	})
}

func (s *WebhookDeliveryScheduler) interval() time.Duration {
	if s != nil && s.Interval > 0 {
		return s.Interval
	}
	return DefaultWebhookInterval
}

func (s *WebhookDeliveryScheduler) now() time.Time {
	if s == nil {
		return nowUTC(nil)
	}
	return nowUTC(s.Now)
}

// DeliverPendingWebhooks delivers one bounded batch of pending webhooks.
func (s *WebhookDeliveryScheduler) DeliverPendingWebhooks(ctx context.Context) (ops.DrainStats, error) {
	if s == nil || s.DB == nil {
		return ops.DrainStats{}, errors.New("scheduler database not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	limit := s.BatchSize
	if limit <= 0 {
		limit = ops.WebhookBatchSize
	}
	stats, err := ops.DrainPendingWebhooks(ctx, s.DB, s.Enc, s.HTTPClient, limit, s.now())
	if err == nil && (stats.Delivered > 0 || stats.Retrying > 0 || stats.Failed > 0 || stats.Skipped > 0) {
		log.Printf("[scheduler] webhook tick: %+v", stats)
	}
	return stats, err
}

// DocumentProcessingScheduler drains queued uploaded kb_documents rows.
type DocumentProcessingScheduler struct {
	DB        *sql.DB
	DocProc   *kb.DocumentProcessor
	Now       func() time.Time
	Interval  time.Duration
	BatchSize int
}

// NewDocumentProcessingScheduler builds a DocumentProcessingScheduler.
func NewDocumentProcessingScheduler(deps Deps) *DocumentProcessingScheduler {
	d := deps.normalized()
	return &DocumentProcessingScheduler{
		DB:        d.DB,
		DocProc:   d.DocProc,
		Now:       d.Now,
		Interval:  DefaultDocumentProcessing,
		BatchSize: DefaultDocumentBatchSize,
	}
}

func (s *DocumentProcessingScheduler) interval() time.Duration {
	if s != nil && s.Interval > 0 {
		return s.Interval
	}
	return DefaultDocumentProcessing
}

func (s *DocumentProcessingScheduler) run(ctx context.Context) {
	runPeriodic(ctx, "document_processing", s.interval(), 0, false, func(ctx context.Context) {
		if _, err := s.ProcessPendingDocuments(ctx); err != nil {
			log.Printf("[scheduler] document_processing tick failed: %v", err)
		}
	})
}

// ProcessPendingDocuments processes at most BatchSize queued documents and
// returns how many ran. Per-document failures are logged and processing
// continues with the rest of the batch.
func (s *DocumentProcessingScheduler) ProcessPendingDocuments(ctx context.Context) (int, error) {
	if s == nil || s.DB == nil {
		return 0, errors.New("scheduler database not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if s.DocProc == nil {
		return 0, errors.New("document processor not configured")
	}
	limit := s.BatchSize
	if limit <= 0 {
		limit = DefaultDocumentBatchSize
	}

	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, kb_id
		 FROM kb_documents
		 WHERE status IN ('pending', 'processing')
		   AND storage_path IS NOT NULL AND storage_path != ''
		   AND (processing_stage = 'uploaded'
		        OR (status = 'pending' AND (processing_stage IS NULL OR processing_stage = '')))
		 ORDER BY created_at ASC, id ASC
		 LIMIT ?`, limit)
	if err != nil {
		return 0, err
	}
	type queuedDoc struct {
		id   string
		kbID string
	}
	queued := make([]queuedDoc, 0)
	for rows.Next() {
		var item queuedDoc
		if err := rows.Scan(&item.id, &item.kbID); err != nil {
			rows.Close()
			return 0, err
		}
		queued = append(queued, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	processed := 0
	for _, item := range queued {
		if err := ctx.Err(); err != nil {
			return processed, err
		}
		if err := s.DocProc.ProcessDocument(ctx, item.id, item.kbID); err != nil {
			log.Printf("[scheduler] background ingest failed for doc %s: %v", item.id, err)
			continue
		}
		processed++
	}
	if processed > 0 {
		log.Printf("[scheduler] processed %d queued KB document(s)", processed)
	}
	return processed, nil
}

// OutcomeClassifierScheduler classifies quiet finished chat sessions.
type OutcomeClassifierScheduler struct {
	DB           *sql.DB
	Now          func() time.Time
	Interval     time.Duration
	BatchSize    int
	QuietMinutes int
}

// NewOutcomeClassifierScheduler builds an OutcomeClassifierScheduler.
func NewOutcomeClassifierScheduler(deps Deps) *OutcomeClassifierScheduler {
	d := deps.normalized()
	return &OutcomeClassifierScheduler{
		DB:           d.DB,
		Now:          d.Now,
		Interval:     DefaultOutcomeClassifier,
		BatchSize:    DefaultOutcomeBatchSize,
		QuietMinutes: ops.ClassifyQuietMinutes,
	}
}

func (s *OutcomeClassifierScheduler) interval() time.Duration {
	if s != nil && s.Interval > 0 {
		return s.Interval
	}
	return DefaultOutcomeClassifier
}

func (s *OutcomeClassifierScheduler) now() time.Time {
	if s == nil {
		return nowUTC(nil)
	}
	return nowUTC(s.Now)
}

func (s *OutcomeClassifierScheduler) run(ctx context.Context) {
	runPeriodic(ctx, "outcome_classifier", s.interval(), 0, false, func(ctx context.Context) {
		if _, err := s.ClassifyPendingSessions(ctx); err != nil {
			log.Printf("[scheduler] outcome_classifier tick failed: %v", err)
		}
	})
}

// ClassifyPendingSessions runs one deterministic classification batch over
// finished, quiet sessions with a NULL outcome.
func (s *OutcomeClassifierScheduler) ClassifyPendingSessions(ctx context.Context) (int, error) {
	if s == nil || s.DB == nil {
		return 0, errors.New("scheduler database not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	quiet := s.QuietMinutes
	if quiet <= 0 {
		quiet = ops.ClassifyQuietMinutes
	}
	limit := s.BatchSize
	if limit <= 0 {
		limit = DefaultOutcomeBatchSize
	}
	classified, err := ops.ClassifyQuietSessionsBatch(ctx, s.DB, quiet, limit, s.now())
	if err != nil {
		return 0, err
	}
	if classified > 0 {
		log.Printf("[scheduler] classified %d finished session(s)", classified)
	}
	return classified, nil
}
