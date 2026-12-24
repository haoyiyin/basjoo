package ops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/haoyiyin/basjoo/internal/models"
)

// Lead source constants.
const (
	SourceOfflineForm = "offline-form"
	SourcePrechat     = "prechat"
	SourceTrigger     = "trigger"
	SourceManual      = "manual"
)

var LeadSources = map[string]bool{
	SourceOfflineForm: true,
	SourcePrechat:     true,
	SourceTrigger:     true,
	SourceManual:      true,
}

func formatSQLTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.999999")
}

// NormalizeLeadSource coerces anything unrecognised to the offline form.
func NormalizeLeadSource(s string) string {
	candidate := strings.TrimSpace(s)
	if LeadSources[candidate] {
		return candidate
	}
	return SourceOfflineForm
}

// UpsertLeadInput carries the fields needed to create or update a lead.
type UpsertLeadInput struct {
	Agent           *models.Agent
	Session         *models.ChatSession
	AgentID         string
	SessionDBID     string
	SessionID       any
	SessionPublicID any
	Name            any
	Email           any
	Message         any
	PageURL         any
	Source          any
	Commit          bool
}

func inputString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case *string:
		if v == nil {
			return ""
		}
		return *v
	default:
		return fmt.Sprint(v)
	}
}

func cleanedString(value string) *string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func stringValue(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func timeValue(value *time.Time) any {
	if value == nil {
		return nil
	}
	return formatSQLTime(*value)
}

func scanLead(scanner interface{ Scan(dest ...any) error }) (*models.Lead, error) {
	var lead models.Lead
	var workspaceID sql.NullInt64
	var sessionID, name, email, phone, message, pageURL sql.NullString
	var contactedAt, updatedAt models.NullFlexTime
	err := scanner.Scan(
		&lead.ID,
		&lead.AgentID,
		&workspaceID,
		&sessionID,
		&name,
		&email,
		&phone,
		&message,
		&lead.Source,
		&pageURL,
		&lead.Contacted,
		&contactedAt,
		&updatedAt,
		&lead.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	if workspaceID.Valid {
		value := workspaceID.Int64
		lead.WorkspaceID = &value
	}
	if sessionID.Valid {
		value := sessionID.String
		lead.SessionID = &value
	}
	if name.Valid {
		value := name.String
		lead.Name = &value
	}
	if email.Valid {
		value := email.String
		lead.Email = &value
	}
	if phone.Valid {
		value := phone.String
		lead.Phone = &value
	}
	if message.Valid {
		value := message.String
		lead.Message = &value
	}
	if pageURL.Valid {
		value := pageURL.String
		lead.PageURL = &value
	}
	lead.ContactedAt = contactedAt
	lead.UpdatedAt = updatedAt
	return &lead, nil
}

const leadSelectColumns = `id, agent_id, workspace_id, session_id, name, email, phone, message, source, page_url, contacted, contacted_at, updated_at, created_at`

// UpsertLead creates or updates this session's lead and mirrors contact details
// onto the chat session row.
func UpsertLead(ctx context.Context, sqlDB *sql.DB, input UpsertLeadInput) (*models.Lead, bool, error) {
	if sqlDB == nil {
		return nil, false, errors.New("nil database")
	}
	agentID := input.AgentID
	workspaceID := int64(0)
	if input.Agent != nil {
		agentID = input.Agent.ID
		workspaceID = input.Agent.WorkspaceID
	}
	if agentID == "" {
		return nil, false, errors.New("nil agent")
	}
	cleanedName := cleanedString(inputString(input.Name))
	cleanedEmail := cleanedString(inputString(input.Email))
	cleanedMessage := cleanedString(inputString(input.Message))
	cleanedPage := cleanedString(inputString(input.PageURL))
	publicID := inputString(input.SessionPublicID)
	if publicID == "" {
		publicID = inputString(input.SessionID)
	}
	cleanedPublicID := cleanedString(publicID)
	resolvedSource := NormalizeLeadSource(inputString(input.Source))
	now := time.Now().UTC().Truncate(time.Microsecond)
	nowText := formatSQLTime(now)

	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var existing *models.Lead
	if cleanedPublicID != nil {
		row := tx.QueryRowContext(ctx, `SELECT `+leadSelectColumns+` FROM leads WHERE agent_id = ? AND session_id = ? ORDER BY CASE WHEN created_at IS NULL THEN 1 ELSE 0 END, created_at ASC, id ASC LIMIT 1`,
			agentID, *cleanedPublicID)
		existing, err = scanLead(row)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
		if errors.Is(err, sql.ErrNoRows) {
			existing = nil
		}
	}

	created := existing == nil
	var lead *models.Lead
	if existing != nil {
		lead = existing
		if cleanedName != nil {
			lead.Name = cleanedName
		}
		if cleanedEmail != nil {
			lead.Email = cleanedEmail
		}
		if cleanedMessage != nil {
			lead.Message = cleanedMessage
		}
		if cleanedPage != nil {
			lead.PageURL = cleanedPage
		}
		if resolvedSource == SourceOfflineForm || resolvedSource == SourceTrigger {
			lead.Source = resolvedSource
		}
		lead.UpdatedAt = models.NullFlexTime{Time: now, Valid: true}
		if _, err := tx.ExecContext(ctx, `UPDATE leads SET name = ?, email = ?, message = ?, page_url = ?, source = ?, updated_at = ? WHERE id = ?`,
			stringValue(lead.Name), stringValue(lead.Email), stringValue(lead.Message), stringValue(lead.PageURL), lead.Source, nowText, lead.ID); err != nil {
			return nil, false, err
		}
	} else {
		id := uuid.NewString()
		var workspaceValue any
		if workspaceID != 0 {
			value := workspaceID
			workspaceValue = value
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO leads (id, agent_id, workspace_id, session_id, name, email, message, page_url, source, contacted, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
			id, agentID, workspaceValue, stringValue(cleanedPublicID), stringValue(cleanedName), stringValue(cleanedEmail), stringValue(cleanedMessage), stringValue(cleanedPage), resolvedSource, nowText, nowText); err != nil {
			return nil, false, err
		}
		lead = &models.Lead{
			ID:        id,
			AgentID:   agentID,
			SessionID: cleanedPublicID,
			Name:      cleanedName,
			Email:     cleanedEmail,
			Message:   cleanedMessage,
			PageURL:   cleanedPage,
			Source:    resolvedSource,
			Contacted: false,
			CreatedAt: models.FlexTime{Time: now},
			UpdatedAt: models.NullFlexTime{Time: now, Valid: true},
		}
		if workspaceValue != nil {
			value := workspaceID
			lead.WorkspaceID = &value
		}
	}

	if input.Session != nil {
		if cleanedEmail != nil {
			value := *cleanedEmail
			input.Session.ContactEmail = &value
			if _, err := tx.ExecContext(ctx, `UPDATE chat_sessions SET contact_email = ?, updated_at = ? WHERE id = ?`, value, nowText, input.Session.ID); err != nil {
				return nil, false, err
			}
		}
		if cleanedName != nil {
			value := *cleanedName
			input.Session.ContactName = &value
			if _, err := tx.ExecContext(ctx, `UPDATE chat_sessions SET contact_name = ?, updated_at = ? WHERE id = ?`, value, nowText, input.Session.ID); err != nil {
				return nil, false, err
			}
		}
		if cleanedEmail != nil || cleanedName != nil {
			input.Session.UpdatedAt = models.NullFlexTime{Time: now, Valid: true}
		}
	} else if (cleanedEmail != nil || cleanedName != nil) && (input.SessionDBID != "" || cleanedPublicID != nil) {
		// Mirror onto the session row even when the caller supplied only its id.
		if input.SessionDBID != "" {
			if cleanedEmail != nil {
				if _, err := tx.ExecContext(ctx, `UPDATE chat_sessions SET contact_email = ?, updated_at = ? WHERE id = ?`, *cleanedEmail, nowText, input.SessionDBID); err != nil {
					return nil, false, err
				}
			}
			if cleanedName != nil {
				if _, err := tx.ExecContext(ctx, `UPDATE chat_sessions SET contact_name = ?, updated_at = ? WHERE id = ?`, *cleanedName, nowText, input.SessionDBID); err != nil {
					return nil, false, err
				}
			}
		} else {
			if cleanedEmail != nil {
				if _, err := tx.ExecContext(ctx, `UPDATE chat_sessions SET contact_email = ?, updated_at = ? WHERE agent_id = ? AND session_id = ?`, *cleanedEmail, nowText, agentID, *cleanedPublicID); err != nil {
					return nil, false, err
				}
			}
			if cleanedName != nil {
				if _, err := tx.ExecContext(ctx, `UPDATE chat_sessions SET contact_name = ?, updated_at = ? WHERE agent_id = ? AND session_id = ?`, *cleanedName, nowText, agentID, *cleanedPublicID); err != nil {
					return nil, false, err
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit lead upsert: %w", err)
	}
	committed = true
	return lead, created, nil
}

// SetLeadContacted flips the operator's contacted mark.
func SetLeadContacted(ctx context.Context, sqlDB *sql.DB, leadID string, contacted bool) (*models.Lead, error) {
	if sqlDB == nil {
		return nil, errors.New("nil database")
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	var contactedAt any
	if contacted {
		contactedAt = formatSQLTime(now)
	}
	if _, err := sqlDB.ExecContext(ctx, `UPDATE leads SET contacted = ?, contacted_at = ? WHERE id = ?`, contacted, contactedAt, leadID); err != nil {
		return nil, err
	}
	row := sqlDB.QueryRowContext(ctx, `SELECT `+leadSelectColumns+` FROM leads WHERE id = ?`, leadID)
	lead, err := scanLead(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	return lead, nil
}

// TouchTranscriptSent atomically claims the transcript send for a session row.
func TouchTranscriptSent(ctx context.Context, sqlDB *sql.DB, sessionDBID string) (bool, *time.Time, error) {
	if sqlDB == nil {
		return false, nil, errors.New("nil database")
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	result, err := sqlDB.ExecContext(ctx, `UPDATE chat_sessions SET transcript_sent_at = ? WHERE id = ? AND transcript_sent_at IS NULL`,
		formatSQLTime(now), sessionDBID)
	if err != nil {
		return false, nil, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, nil, err
	}
	if affected == 1 {
		return true, &now, nil
	}
	var stamped models.NullFlexTime
	err = sqlDB.QueryRowContext(ctx, `SELECT transcript_sent_at FROM chat_sessions WHERE id = ?`, sessionDBID).Scan(&stamped)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	if !stamped.Valid || stamped.Time.IsZero() {
		return false, nil, nil
	}
	value := stamped.Time
	return false, &value, nil
}

// ReleaseTranscriptClaim undoes a claim after a failed send.
func ReleaseTranscriptClaim(ctx context.Context, sqlDB *sql.DB, sessionDBID string) error {
	if sqlDB == nil {
		return errors.New("nil database")
	}
	_, err := sqlDB.ExecContext(ctx, `UPDATE chat_sessions SET transcript_sent_at = NULL WHERE id = ?`, sessionDBID)
	return err
}
