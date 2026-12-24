package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"

	"github.com/haoyiyin/basjoo/internal/kb"
	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/ops"
	"github.com/haoyiyin/basjoo/internal/ws"
)

// HistoryCleanupScheduler deletes chat sessions older than each agent's
// history_days retention window.
type HistoryCleanupScheduler struct {
	DB         *sql.DB
	UploadRoot string
	Now        func() time.Time
	Interval   time.Duration
}

// NewHistoryCleanupScheduler builds a HistoryCleanupScheduler.
func NewHistoryCleanupScheduler(deps Deps) *HistoryCleanupScheduler {
	d := deps.normalized()
	return &HistoryCleanupScheduler{
		DB:         d.DB,
		UploadRoot: attachmentRoot(d.Cfg, d.UploadRoot),
		Now:        d.Now,
		Interval:   DefaultHistoryCleanupInterval,
	}
}

func (s *HistoryCleanupScheduler) interval() time.Duration {
	if s != nil && s.Interval > 0 {
		return s.Interval
	}
	return DefaultHistoryCleanupInterval
}

func (s *HistoryCleanupScheduler) now() time.Time {
	if s == nil {
		return nowUTC(nil)
	}
	return nowUTC(s.Now)
}

func (s *HistoryCleanupScheduler) run(ctx context.Context) {
	runPeriodic(ctx, "history_cleanup", s.interval(), 0, false, func(ctx context.Context) {
		if _, err := s.CleanupExpiredSessions(ctx); err != nil {
			log.Printf("[scheduler] history_cleanup tick failed: %v", err)
		}
	})
}

// CleanupExpiredSessions deletes expired sessions, their messages/attachments
// and their on-disk attachment files. It returns the number of deleted sessions.
func (s *HistoryCleanupScheduler) CleanupExpiredSessions(ctx context.Context) (int, error) {
	if s == nil || s.DB == nil {
		return 0, errors.New("scheduler database not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := s.now()

	agents := make([]struct {
		id          string
		historyDays int
	}, 0)
	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, history_days FROM agents WHERE history_days > 0 ORDER BY id ASC`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var item struct {
			id          string
			historyDays int
		}
		if err := rows.Scan(&item.id, &item.historyDays); err != nil {
			rows.Close()
			return 0, err
		}
		if item.historyDays > 0 {
			agents = append(agents, item)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	expiredIDs := make([]string, 0)
	for _, agent := range agents {
		cutoff := now.Add(-time.Duration(agent.historyDays) * 24 * time.Hour)
		sessionRows, err := s.DB.QueryContext(ctx,
			`SELECT id, updated_at, created_at FROM chat_sessions WHERE agent_id = ? ORDER BY id ASC`,
			agent.id)
		if err != nil {
			return 0, err
		}
		for sessionRows.Next() {
			var id string
			var updatedAt models.NullFlexTime
			var createdAt models.FlexTime
			if err := sessionRows.Scan(&id, &updatedAt, &createdAt); err != nil {
				sessionRows.Close()
				return 0, err
			}
			expired := false
			if updatedAt.Valid {
				expired = updatedAt.Time.Before(cutoff)
			} else if !createdAt.IsZero() {
				expired = createdAt.Time.Before(cutoff)
			}
			if expired {
				expiredIDs = append(expiredIDs, id)
			}
		}
		if err := sessionRows.Err(); err != nil {
			sessionRows.Close()
			return 0, err
		}
		sessionRows.Close()
	}

	if len(expiredIDs) == 0 {
		return 0, nil
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	deleted := 0
	for _, id := range expiredIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM chat_messages WHERE session_id = ?`, id); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM chat_attachments WHERE session_id = ?`, id); err != nil {
			return 0, err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM chat_sessions WHERE id = ?`, id)
		if err != nil {
			return 0, err
		}
		if affected, err := result.RowsAffected(); err == nil && affected > 0 {
			deleted++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true

	// Disk cleanup happens only after the delete committed.
	if len(expiredIDs) > 0 {
		kb.RemoveAttachmentFiles(s.UploadRoot, expiredIDs)
	}
	log.Printf("[scheduler] cleanup completed: deleted %d expired session(s)", deleted)
	return deleted, nil
}

// SessionAutoCloseScheduler closes active/taken-over sessions that have been
// idle longer than the inactivity timeout.
type SessionAutoCloseScheduler struct {
	DB                       *sql.DB
	Hub                      *ws.Hub
	Now                      func() time.Time
	Interval                 time.Duration
	InactivityTimeout        time.Duration
	InactivityTimeoutMinutes int
}

// NewSessionAutoCloseScheduler builds a SessionAutoCloseScheduler.
func NewSessionAutoCloseScheduler(deps Deps) *SessionAutoCloseScheduler {
	d := deps.normalized()
	return &SessionAutoCloseScheduler{
		DB:                d.DB,
		Hub:               d.Hub,
		Now:               d.Now,
		Interval:          DefaultSessionAutoCloseInterval,
		InactivityTimeout: DefaultInactivityTimeout,
	}
}

func (s *SessionAutoCloseScheduler) interval() time.Duration {
	if s != nil && s.Interval > 0 {
		return s.Interval
	}
	return DefaultSessionAutoCloseInterval
}

func (s *SessionAutoCloseScheduler) timeout() time.Duration {
	if s != nil {
		if s.InactivityTimeout > 0 {
			return s.InactivityTimeout
		}
		if s.InactivityTimeoutMinutes > 0 {
			return time.Duration(s.InactivityTimeoutMinutes) * time.Minute
		}
	}
	return DefaultInactivityTimeout
}

func (s *SessionAutoCloseScheduler) now() time.Time {
	if s == nil {
		return nowUTC(nil)
	}
	return nowUTC(s.Now)
}

func (s *SessionAutoCloseScheduler) run(ctx context.Context) {
	runPeriodic(ctx, "session_auto_close", s.interval(), 0, false, func(ctx context.Context) {
		if _, err := s.CloseInactiveSessions(ctx); err != nil {
			log.Printf("[scheduler] session_auto_close tick failed: %v", err)
		}
	})
}

type closeCandidate struct {
	id        string
	agentID   string
	sessionID string
	createdAt time.Time
}

// CloseInactiveSessions closes active/taken-over sessions with no activity
// older than the inactivity timeout and queues session.closed webhooks.
func (s *SessionAutoCloseScheduler) CloseInactiveSessions(ctx context.Context) (int, error) {
	if s == nil || s.DB == nil {
		return 0, errors.New("scheduler database not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := s.now()
	cutoff := now.Add(-s.timeout())

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	rows, err := tx.QueryContext(ctx,
		`SELECT id, agent_id, session_id, created_at
		 FROM chat_sessions
		 WHERE status IN ('active', 'taken_over')
		 ORDER BY id ASC`)
	if err != nil {
		return 0, err
	}
	candidates := make([]closeCandidate, 0)
	for rows.Next() {
		var cand closeCandidate
		var createdAt models.FlexTime
		if err := rows.Scan(&cand.id, &cand.agentID, &cand.sessionID, &createdAt); err != nil {
			rows.Close()
			return 0, err
		}
		cand.createdAt = createdAt.Time
		candidates = append(candidates, cand)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	closed := 0
	for _, cand := range candidates {
		var lastTime models.NullFlexTime
		err := tx.QueryRowContext(ctx,
			`SELECT created_at FROM chat_messages
			 WHERE session_id = ?
			 ORDER BY created_at DESC, id DESC LIMIT 1`, cand.id,
		).Scan(&lastTime)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		shouldClose := false
		if err == nil && lastTime.Valid && !lastTime.Time.IsZero() {
			shouldClose = lastTime.Time.Before(cutoff)
		} else if !cand.createdAt.IsZero() {
			shouldClose = cand.createdAt.Before(cutoff)
		} else {
			shouldClose = true
		}
		if !shouldClose {
			continue
		}

		if _, err := tx.ExecContext(ctx,
			`UPDATE chat_sessions SET status = 'closed', updated_at = ? WHERE id = ?`,
			formatSQLTime(now), cand.id,
		); err != nil {
			return 0, err
		}
		closed++

		var webhookURL sql.NullString
		agentErr := tx.QueryRowContext(ctx,
			`SELECT webhook_url FROM agents WHERE id = ? LIMIT 1`, cand.agentID,
		).Scan(&webhookURL)
		if agentErr != nil && !errors.Is(agentErr, sql.ErrNoRows) {
			return 0, agentErr
		}
		if agentErr == nil && webhookURL.Valid && webhookURL.String != "" {
			value := webhookURL.String
			agent := &models.Agent{ID: cand.agentID, WebhookURL: &value}
			if err := ops.EnqueueWebhook(ctx, tx, agent, "session.closed", map[string]any{
				"session_id": cand.sessionID,
				"reason":     "inactivity_timeout",
			}); err != nil {
				return 0, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true
	if closed > 0 {
		log.Printf("[scheduler] auto-closed %d inactive session(s)", closed)
	}
	return closed, nil
}

// AgentPurgeScheduler permanently deletes soft-deleted agents whose purge_after
// timestamp has elapsed.
type AgentPurgeScheduler struct {
	DB          *sql.DB
	KBService   *kb.KBService
	UploadRoot  string
	Now         func() time.Time
	Interval    time.Duration
	GracePeriod time.Duration
}

// NewAgentPurgeScheduler builds an AgentPurgeScheduler.
func NewAgentPurgeScheduler(deps Deps) *AgentPurgeScheduler {
	d := deps.normalized()
	return &AgentPurgeScheduler{
		DB:          d.DB,
		KBService:   d.KBService,
		UploadRoot:  attachmentRoot(d.Cfg, d.UploadRoot),
		Now:         d.Now,
		Interval:    DefaultAgentPurgeInterval,
		GracePeriod: DefaultPurgeGracePeriod,
	}
}

func (s *AgentPurgeScheduler) interval() time.Duration {
	if s != nil && s.Interval > 0 {
		return s.Interval
	}
	return DefaultAgentPurgeInterval
}

func (s *AgentPurgeScheduler) gracePeriod() time.Duration {
	if s != nil && s.GracePeriod > 0 {
		return s.GracePeriod
	}
	return DefaultPurgeGracePeriod
}

func (s *AgentPurgeScheduler) now() time.Time {
	if s == nil {
		return nowUTC(nil)
	}
	return nowUTC(s.Now)
}

func (s *AgentPurgeScheduler) run(ctx context.Context) {
	runPeriodic(ctx, "agent_purge", s.interval(), 0, false, func(ctx context.Context) {
		if _, err := s.PurgeExpiredAgents(ctx); err != nil {
			log.Printf("[scheduler] agent_purge tick failed: %v", err)
		}
	})
}

type purgeTarget struct {
	id          string
	workspaceID int64
}

// PurgeExpiredAgents hard-deletes expired agents and their agent-scoped rows.
// Shared KBs, URL sources, workspaces with other agents and workspace-scoped
// macros belonging to a live workspace are left intact.
func (s *AgentPurgeScheduler) PurgeExpiredAgents(ctx context.Context) (int, error) {
	if s == nil || s.DB == nil {
		return 0, errors.New("scheduler database not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := s.now()

	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, workspace_id, deleted_at, purge_after
		 FROM agents
		 WHERE purge_after IS NOT NULL OR deleted_at IS NOT NULL
		 ORDER BY id ASC`)
	if err != nil {
		return 0, err
	}
	targets := make([]purgeTarget, 0)
	for rows.Next() {
		var id string
		var workspaceID int64
		var deletedAt, purgeAfter models.NullFlexTime
		if err := rows.Scan(&id, &workspaceID, &deletedAt, &purgeAfter); err != nil {
			rows.Close()
			return 0, err
		}
		expired := false
		if purgeAfter.Valid && !purgeAfter.Time.IsZero() {
			expired = !purgeAfter.Time.After(now)
		} else if deletedAt.Valid && !deletedAt.Time.IsZero() {
			expired = !deletedAt.Time.Add(s.gracePeriod()).After(now)
		}
		if expired {
			targets = append(targets, purgeTarget{id: id, workspaceID: workspaceID})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	if len(targets) == 0 {
		return 0, nil
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	sessionIDs := make([]string, 0)
	purged := 0
	workspaces := make(map[int64]struct{})

	for _, target := range targets {
		ids, err := sessionIDsForAgent(ctx, tx, target.id)
		if err != nil {
			return 0, err
		}
		sessionIDs = append(sessionIDs, ids...)

		statements := []string{
			`DELETE FROM chat_messages WHERE session_id IN (SELECT id FROM chat_sessions WHERE agent_id = ?)`,
			`DELETE FROM chat_attachments WHERE session_id IN (SELECT id FROM chat_sessions WHERE agent_id = ?)`,
			`DELETE FROM chat_sessions WHERE agent_id = ?`,
			`DELETE FROM knowledge_files WHERE agent_id = ?`,
			`DELETE FROM agent_members WHERE agent_id = ?`,
			`DELETE FROM procedures WHERE agent_id = ?`,
			`DELETE FROM leads WHERE agent_id = ?`,
			`DELETE FROM webhooks WHERE agent_id = ?`,
			`DELETE FROM webhook_deliveries WHERE agent_id = ?`,
			`DELETE FROM index_jobs WHERE agent_id = ?`,
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement, target.id); err != nil {
				return 0, err
			}
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM agents WHERE id = ?`, target.id)
		if err != nil {
			return 0, err
		}
		if affected, err := result.RowsAffected(); err == nil && affected > 0 {
			purged++
			if target.workspaceID != 0 {
				workspaces[target.workspaceID] = struct{}{}
			}
		}
	}

	// Match Python's workspace cleanup for agents that owned their workspace,
	// but never remove a workspace that still has agents or shared resources.
	for workspaceID := range workspaces {
		var remaining int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM agents WHERE workspace_id = ?`, workspaceID,
		).Scan(&remaining); err != nil {
			return 0, err
		}
		if remaining > 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM workspace_quotas WHERE workspace_id = ?`, workspaceID); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM reply_macros WHERE workspace_id = ?`, workspaceID); err != nil {
			return 0, err
		}
		referenced := false
		for _, query := range []string{
			`SELECT COUNT(*) FROM knowledge_bases WHERE workspace_id = ?`,
			`SELECT COUNT(*) FROM admin_users WHERE workspace_id = ?`,
			`SELECT COUNT(*) FROM leads WHERE workspace_id = ?`,
		} {
			var count int
			if err := tx.QueryRowContext(ctx, query, workspaceID).Scan(&count); err != nil {
				return 0, err
			}
			if count > 0 {
				referenced = true
				break
			}
		}
		if !referenced {
			if _, err := tx.ExecContext(ctx, `DELETE FROM workspaces WHERE id = ?`, workspaceID); err != nil {
				return 0, err
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true

	if len(sessionIDs) > 0 {
		kb.RemoveAttachmentFiles(s.UploadRoot, sessionIDs)
	}
	if purged > 0 {
		log.Printf("[scheduler] purged %d expired agent(s)", purged)
	}
	return purged, nil
}

func sessionIDsForAgent(ctx context.Context, tx *sql.Tx, agentID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM chat_sessions WHERE agent_id = ? ORDER BY id ASC`, agentID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0)
	for rows.Next() {
		var id string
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
	return ids, nil
}
