package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/kb"
	"github.com/haoyiyin/basjoo/internal/models"
)

const defaultURLFetchIntervalDays = 7

// URLFetchScheduler handles the catch-all pending URL pass and periodic
// refetching of stale URL sources for agents with auto-fetch enabled.
type URLFetchScheduler struct {
	DB         *sql.DB
	URLService *kb.URLService
	TaskLock   *crawler.TaskLock
	Now        func() time.Time
	Interval   time.Duration
}

// NewURLFetchScheduler builds a URLFetchScheduler.
func NewURLFetchScheduler(deps Deps) *URLFetchScheduler {
	d := deps.normalized()
	return &URLFetchScheduler{
		DB:         d.DB,
		URLService: d.URLService,
		TaskLock:   d.TaskLock,
		Now:        d.Now,
		Interval:   DefaultURLFetchInterval,
	}
}

func (s *URLFetchScheduler) interval() time.Duration {
	if s != nil && s.Interval > 0 {
		return s.Interval
	}
	return DefaultURLFetchInterval
}

func (s *URLFetchScheduler) now() time.Time {
	if s == nil {
		return nowUTC(nil)
	}
	return nowUTC(s.Now)
}

func (s *URLFetchScheduler) effectiveLock() *crawler.TaskLock {
	if s != nil && s.TaskLock != nil {
		return s.TaskLock
	}
	return crawler.DefaultTaskLock
}

func (s *URLFetchScheduler) run(ctx context.Context) {
	runPeriodic(ctx, "url_fetch", s.interval(), 0, false, func(ctx context.Context) {
		if err := s.CheckAndFetchURLs(ctx); err != nil {
			log.Printf("[scheduler] url_fetch tick failed: %v", err)
		}
	})
}

// CheckAndFetchURLs runs one full URL-fetch tick.
func (s *URLFetchScheduler) CheckAndFetchURLs(ctx context.Context) error {
	if s == nil || s.DB == nil {
		return errors.New("scheduler database not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var firstErr error
	if err := s.FetchNeverFetchedURLs(ctx); err != nil {
		firstErr = err
		log.Printf("[scheduler] url_fetch catch-all failed: %v", err)
	}

	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, kb_id, url_fetch_interval_days
		 FROM agents
		 WHERE enable_auto_fetch = 1
		   AND deleted_at IS NULL
		   AND is_active = 1
		   AND kb_id IS NOT NULL AND kb_id != ''
		 ORDER BY id ASC`)
	if err != nil {
		if firstErr == nil {
			firstErr = err
		}
		return firstErr
	}
	agents := make([]*models.Agent, 0)
	for rows.Next() {
		agent := &models.Agent{IsActive: true, EnableAutoFetch: true}
		var kbID sql.NullString
		var intervalDays sql.NullInt64
		if err := rows.Scan(&agent.ID, &kbID, &intervalDays); err != nil {
			rows.Close()
			if firstErr == nil {
				firstErr = err
			}
			return firstErr
		}
		if kbID.Valid && kbID.String != "" {
			value := kbID.String
			agent.KBID = &value
		}
		if intervalDays.Valid {
			agent.URLFetchIntervalDays = int(intervalDays.Int64)
		}
		agents = append(agents, agent)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		if firstErr == nil {
			firstErr = err
		}
		return firstErr
	}
	rows.Close()

	for _, agent := range agents {
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		if err := s.FetchAgentURLs(ctx, agent); err != nil {
			log.Printf("[scheduler] url_fetch agent %s failed: %v", agent.ID, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// FetchNeverFetchedURLs fetches every URL row that has never been fetched and
// is still pending (or has a NULL status), independent of enable_auto_fetch.
func (s *URLFetchScheduler) FetchNeverFetchedURLs(ctx context.Context) error {
	if s == nil || s.DB == nil {
		return errors.New("scheduler database not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, kb_id
		 FROM url_sources
		 WHERE last_fetch_at IS NULL
		   AND (status IS NULL OR status = 'pending')
		 ORDER BY id ASC`)
	if err != nil {
		return err
	}
	groups := make(map[string][]int64)
	for rows.Next() {
		var id int64
		var kbID sql.NullString
		if err := rows.Scan(&id, &kbID); err != nil {
			rows.Close()
			return err
		}
		if kbID.Valid && kbID.String != "" {
			groups[kbID.String] = append(groups[kbID.String], id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	if len(groups) == 0 {
		return nil
	}
	log.Printf("[scheduler] catch-all: fetching %d never-fetched pending URL group(s)", len(groups))

	kbIDs := make([]string, 0, len(groups))
	for kbID := range groups {
		kbIDs = append(kbIDs, kbID)
	}
	sort.Strings(kbIDs)

	var firstErr error
	for _, kbID := range kbIDs {
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		if err := s.refetchKB(ctx, kbID, groups[kbID], nil, "catch-all"); err != nil {
			log.Printf("[scheduler] catch-all KB %s failed: %v", kbID, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// FetchAgentURLs refetches stale successful URLs in the agent's bound KB.
func (s *URLFetchScheduler) FetchAgentURLs(ctx context.Context, agent *models.Agent) error {
	if s == nil || s.DB == nil {
		return errors.New("scheduler database not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if agent == nil {
		return nil
	}

	// When the agent row exists, use the database as the authority for
	// paused/deleted state and binding. This keeps direct callers honest while
	// still allowing a synthetic agent in a unit test.
	kbID := ""
	if agent.KBID != nil {
		kbID = strings.TrimSpace(*agent.KBID)
	}
	intervalDays := agent.URLFetchIntervalDays
	var isActive sql.NullBool
	var deletedAt models.NullFlexTime
	var dbKBID sql.NullString
	var dbInterval sql.NullInt64
	err := s.DB.QueryRowContext(ctx,
		`SELECT is_active, deleted_at, kb_id, url_fetch_interval_days
		 FROM agents WHERE id = ? LIMIT 1`, agent.ID,
	).Scan(&isActive, &deletedAt, &dbKBID, &dbInterval)
	switch {
	case err == nil:
		if deletedAt.Valid {
			return nil
		}
		if isActive.Valid && !isActive.Bool {
			return nil
		}
		if kbID == "" && dbKBID.Valid {
			kbID = strings.TrimSpace(dbKBID.String)
		}
		if intervalDays <= 0 && dbInterval.Valid {
			intervalDays = int(dbInterval.Int64)
		}
	case errors.Is(err, sql.ErrNoRows):
		if agent.DeletedAt.Valid {
			return nil
		}
	default:
		return err
	}

	if kbID == "" {
		return nil
	}
	if intervalDays <= 0 {
		intervalDays = defaultURLFetchIntervalDays
	}
	threshold := s.now().Add(-time.Duration(intervalDays) * 24 * time.Hour)

	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, last_fetch_at
		 FROM url_sources
		 WHERE kb_id = ? AND status = 'success'
		 ORDER BY id ASC`, kbID)
	if err != nil {
		return err
	}
	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		var lastFetch models.NullFlexTime
		if err := rows.Scan(&id, &lastFetch); err != nil {
			rows.Close()
			return err
		}
		if !lastFetch.Valid || lastFetch.Time.Before(threshold) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(ids) == 0 {
		return nil
	}

	sourceAgentID := agent.ID
	log.Printf("[scheduler] found %d URL(s) to refetch for KB %s (interval: %d days)",
		len(ids), kbID, intervalDays)
	return s.refetchKB(ctx, kbID, ids, &sourceAgentID, fmt.Sprintf("agent %s", agent.ID))
}

func (s *URLFetchScheduler) refetchKB(
	ctx context.Context,
	kbID string,
	ids []int64,
	sourceAgentID *string,
	label string,
) error {
	if len(ids) == 0 {
		return nil
	}
	if s.URLService == nil {
		return errors.New("url service not configured")
	}
	lock := s.effectiveLock()
	jobID := "sched_refetch_" + kbID + "_" + shortHex()
	if lock != nil {
		acquired, reason := lock.AcquireTask(kbID, crawler.TaskTypeURLRefetch, jobID)
		if !acquired {
			log.Printf("[scheduler] %s: lock held for KB %s (%s), skipping this cycle", label, kbID, reason)
			return nil
		}
		defer lock.ReleaseTask(kbID, jobID)
	}

	if err := s.URLService.ProcessURLRefetch(ctx, kb.URLRefetchParams{
		KBID:          kbID,
		URLIDs:        ids,
		Force:         false,
		JobID:         jobID,
		SourceAgentID: sourceAgentID,
		ReleaseLock:   true,
	}); err != nil {
		return err
	}
	unchanged, err := s.URLService.ReportUnchangedURLs(ctx, kbID)
	if err != nil {
		return err
	}
	if len(unchanged) > 0 {
		log.Printf("[scheduler] %s: %d of %d URL(s) unchanged, no re-embed",
			label, len(unchanged), len(ids))
	}
	return nil
}

// ReportUnchangedURLs delegates to URLService.ReportUnchangedURLs.
func (s *URLFetchScheduler) ReportUnchangedURLs(ctx context.Context, kbID string) ([]int64, error) {
	if s == nil || s.URLService == nil {
		return nil, errors.New("url service not configured")
	}
	return s.URLService.ReportUnchangedURLs(ctx, kbID)
}

func shortHex() string {
	return strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
}
