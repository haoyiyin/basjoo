package ops

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/haoyiyin/basjoo/internal/chat"
	"github.com/haoyiyin/basjoo/internal/models"
)

// Outcome classification constants.
const (
	ClassifyQuietMinutes = 30
	TopicMaxChars        = 100
)

var (
	Outcomes             = []string{"resolved", "abandoned", "escalated", "no-answer"}
	ClassifiableStatuses = []string{"closed", "resolved"}
)

// SnapshotMessage is the immutable message view the classifier reads.
type SnapshotMessage struct {
	Role         string
	Content      string
	IsUnanswered bool
	SenderType   any
}

// Aliases keep the value type easy to name from callers/tests.
type SessionMessage = SnapshotMessage
type MessageSnapshot = SnapshotMessage
type Message = SnapshotMessage
type SnapshotMsg = SnapshotMessage

// SessionSnapshot freezes a session and its messages for classification.
type SessionSnapshot struct {
	SessionDBID    string
	AgentID        string
	Status         string
	Mode           string
	HumanRepliedAt any
	MessageCount   int
	ClosedBy       any
	Messages       []SnapshotMessage
}

// Classification is the classifier's verdict.
type Classification struct {
	Outcome   string
	Topic     *string
	Sentiment *string
}

func humanRepliedValue(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case *time.Time:
		return v != nil
	case time.Time:
		return !v.IsZero()
	case models.NullFlexTime:
		return v.Valid
	case *models.NullFlexTime:
		return v != nil && v.Valid
	case *string:
		return v != nil && *v != ""
	case string:
		return v != ""
	case bool:
		return v
	default:
		return true
	}
}

func anyStringValue(value any) string {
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
	case []byte:
		return string(v)
	default:
		return ""
	}
}

// SnapshotFromRows freezes a session row and its messages.
func SnapshotFromRows(row *models.ChatSession, messages []models.ChatMessage) SessionSnapshot {
	snapshot := SessionSnapshot{}
	if row == nil {
		return snapshot
	}
	snapshot.SessionDBID = row.ID
	snapshot.AgentID = row.AgentID
	snapshot.Status = row.Status
	if row.Mode != "" {
		snapshot.Mode = row.Mode
	} else {
		snapshot.Mode = "ai"
	}
	if row.HumanRepliedAt.Valid {
		value := row.HumanRepliedAt.Time
		snapshot.HumanRepliedAt = &value
	}
	snapshot.MessageCount = row.MessageCount
	if row.ClosedBy != nil {
		snapshot.ClosedBy = *row.ClosedBy
	}
	snapshot.Messages = make([]SnapshotMessage, 0, len(messages))
	for _, message := range messages {
		var sender any
		if message.SenderType != nil {
			sender = *message.SenderType
		}
		snapshot.Messages = append(snapshot.Messages, SnapshotMessage{
			Role:         message.Role,
			Content:      message.Content,
			IsUnanswered: message.IsUnanswered,
			SenderType:   sender,
		})
	}
	return snapshot
}

// DeriveTopic returns the first non-blank user message collapsed and truncated.
func DeriveTopic(snap SessionSnapshot) *string {
	for _, message := range snap.Messages {
		if message.Role != "user" {
			continue
		}
		text := strings.Join(strings.Fields(message.Content), " ")
		if text == "" {
			continue
		}
		runes := []rune(text)
		if len(runes) > TopicMaxChars {
			runes = runes[:TopicMaxChars]
		}
		value := string(runes)
		return &value
	}
	return nil
}

// ClassifySnapshot runs the deterministic 5-step outcome classifier.
func ClassifySnapshot(snap SessionSnapshot) *Classification {
	if humanRepliedValue(snap.HumanRepliedAt) || snap.Mode == "human" || snap.Status == "taken_over" {
		return &Classification{Outcome: "escalated", Topic: DeriveTopic(snap)}
	}
	if strings.ToLower(strings.TrimSpace(anyStringValue(snap.ClosedBy))) == "visitor" {
		return &Classification{Outcome: "resolved", Topic: DeriveTopic(snap)}
	}
	var lastAssistant *SnapshotMessage
	for i := range snap.Messages {
		if snap.Messages[i].Role == "assistant" {
			lastAssistant = &snap.Messages[i]
		}
	}
	if lastAssistant != nil && lastAssistant.IsUnanswered && chat.NormalizeText(lastAssistant.Content) != "" {
		return &Classification{Outcome: "no-answer", Topic: DeriveTopic(snap)}
	}
	if lastAssistant == nil {
		return &Classification{Outcome: "abandoned", Topic: DeriveTopic(snap)}
	}
	return &Classification{Outcome: "resolved", Topic: DeriveTopic(snap)}
}

// DefaultClassifier is the deterministic classifier the scheduler runs.
var DefaultClassifier = ClassifySnapshot

// ProviderConfigured reports whether the agent could reach a model.
func ProviderConfigured(agent *models.Agent) bool {
	if agent == nil {
		return false
	}
	if agent.APIKey == nil || *agent.APIKey == "" {
		return false
	}
	return agent.Model != ""
}

type candidateSession struct {
	row       *models.ChatSession
	updatedAt models.NullFlexTime
	createdAt models.FlexTime
}

// ClassifyQuietSessionsBatch classifies finished, quiet, unclassified sessions
// and writes outcome/topic in a single transaction.
func ClassifyQuietSessionsBatch(ctx context.Context, sqlDB *sql.DB, quietMinutes int, limit int, now time.Time) (int, error) {
	if sqlDB == nil {
		return 0, errors.New("nil database")
	}
	if limit <= 0 {
		limit = 50
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := now.Add(-time.Duration(quietMinutes) * time.Minute)

	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	rows, err := tx.QueryContext(ctx, `
		SELECT id, agent_id, status, mode, human_replied_at, message_count, closed_by, updated_at, created_at
		FROM chat_sessions
		WHERE status IN ('closed', 'resolved') AND outcome IS NULL
		ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return 0, err
	}
	candidates := make([]candidateSession, 0)
	for rows.Next() {
		row := &models.ChatSession{}
		var updatedAt models.NullFlexTime
		var createdAt models.FlexTime
		var closedBy sql.NullString
		if err := rows.Scan(&row.ID, &row.AgentID, &row.Status, &row.Mode, &row.HumanRepliedAt, &row.MessageCount, &closedBy, &updatedAt, &createdAt); err != nil {
			rows.Close()
			return 0, err
		}
		if closedBy.Valid {
			value := closedBy.String
			row.ClosedBy = &value
		}
		row.UpdatedAt = updatedAt
		row.CreatedAt = createdAt
		candidates = append(candidates, candidateSession{row: row, updatedAt: updatedAt, createdAt: createdAt})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	quiet := make([]candidateSession, 0, limit)
	for _, candidate := range candidates {
		isQuiet := false
		if candidate.updatedAt.Valid {
			isQuiet = !candidate.updatedAt.Time.After(cutoff)
		} else if !candidate.createdAt.IsZero() {
			isQuiet = !candidate.createdAt.Time.After(cutoff)
		}
		if !isQuiet {
			continue
		}
		quiet = append(quiet, candidate)
		if len(quiet) >= limit {
			break
		}
	}

	classified := 0
	for _, candidate := range quiet {
		messageRows, err := tx.QueryContext(ctx, `SELECT role, content, is_unanswered, sender_type FROM chat_messages WHERE session_id = ? ORDER BY id ASC`, candidate.row.ID)
		if err != nil {
			return 0, err
		}
		messages := make([]models.ChatMessage, 0)
		for messageRows.Next() {
			var message models.ChatMessage
			var sender sql.NullString
			if err := messageRows.Scan(&message.Role, &message.Content, &message.IsUnanswered, &sender); err != nil {
				messageRows.Close()
				return 0, err
			}
			if sender.Valid {
				value := sender.String
				message.SenderType = &value
			}
			messages = append(messages, message)
		}
		if err := messageRows.Err(); err != nil {
			messageRows.Close()
			return 0, err
		}
		messageRows.Close()

		snapshot := SnapshotFromRows(candidate.row, messages)
		verdict := ClassifySnapshot(snapshot)
		if verdict == nil {
			continue
		}
		validOutcome := false
		for _, outcome := range Outcomes {
			if outcome == verdict.Outcome {
				validOutcome = true
				break
			}
		}
		if !validOutcome {
			continue
		}
		if verdict.Topic != nil && *verdict.Topic != "" {
			topic := *verdict.Topic
			if utf8.RuneCountInString(topic) > TopicMaxChars {
				topic = string([]rune(topic)[:TopicMaxChars])
			}
			if _, err := tx.ExecContext(ctx, `UPDATE chat_sessions SET outcome = ?, topic = ? WHERE id = ?`, verdict.Outcome, topic, candidate.row.ID); err != nil {
				return 0, err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE chat_sessions SET outcome = ? WHERE id = ?`, verdict.Outcome, candidate.row.ID); err != nil {
				return 0, err
			}
		}
		classified++
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true
	return classified, nil
}
