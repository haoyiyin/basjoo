package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/haoyiyin/basjoo/internal/models"
)

// Procedure constants.
const (
	ActionLink = "link"
	ActionForm = "form"
)

func formatSQLTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.999999")
}

// AvailableChannelActions returns the actions the visitor's channel can perform.
func AvailableChannelActions(agent *models.Agent) map[string]bool {
	actions := map[string]bool{ActionLink: true}
	if agent == nil {
		return actions
	}
	value := strings.ToLower(strings.TrimSpace(agent.PrechatMode))
	if value != "" && value != "off" {
		actions[ActionForm] = true
	}
	return actions
}

func truthyAny(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0
	case float32:
		return v != 0
	case int:
		return v != 0
	case int64:
		return v != 0
	case json.Number:
		f, err := v.Float64()
		return err == nil && f != 0
	default:
		return true
	}
}

func anyToString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		if v {
			return "True"
		}
		return "False"
	case json.Number:
		return v.String()
	case float64:
		if v == float64(int64(v)) {
			return fmt.Sprintf("%d", int64(v))
		}
		return fmt.Sprintf("%v", v)
	default:
		return fmt.Sprint(v)
	}
}

func normalizeStepRaw(raw any) (models.ProcedureStep, bool) {
	switch entry := raw.(type) {
	case string:
		text := strings.TrimSpace(entry)
		if text == "" {
			return models.ProcedureStep{}, false
		}
		return models.ProcedureStep{Text: text}, true
	case models.ProcedureStep:
		text := strings.TrimSpace(entry.Text)
		if text == "" {
			return models.ProcedureStep{}, false
		}
		var action *string
		if entry.RequiresAction != nil && *entry.RequiresAction != "" {
			copied := *entry.RequiresAction
			action = &copied
		}
		return models.ProcedureStep{Text: text, RequiresAction: action}, true
	case *models.ProcedureStep:
		if entry == nil {
			return models.ProcedureStep{}, false
		}
		return normalizeStepRaw(*entry)
	case map[string]any:
		text := strings.TrimSpace(anyToString(entry["text"]))
		if text == "" {
			return models.ProcedureStep{}, false
		}
		var action *string
		if rawAction, ok := entry["requires_action"]; ok && truthyAny(rawAction) {
			actionValue := anyToString(rawAction)
			action = &actionValue
		}
		return models.ProcedureStep{Text: text, RequiresAction: action}, true
	case map[string]string:
		text := strings.TrimSpace(entry["text"])
		if text == "" {
			return models.ProcedureStep{}, false
		}
		var action *string
		if rawAction, ok := entry["requires_action"]; ok && rawAction != "" {
			actionValue := rawAction
			action = &actionValue
		}
		return models.ProcedureStep{Text: text, RequiresAction: action}, true
	default:
		return models.ProcedureStep{}, false
	}
}

// NormaliseSteps coerces the JSON column / value into validated steps.
func NormaliseSteps(raw any) []models.ProcedureStep {
	if raw == nil {
		return []models.ProcedureStep{}
	}
	switch direct := raw.(type) {
	case []models.ProcedureStep:
		out := make([]models.ProcedureStep, 0, len(direct))
		for _, entry := range direct {
			if step, ok := normalizeStepRaw(entry); ok {
				out = append(out, step)
			}
		}
		return out
	case []*models.ProcedureStep:
		out := make([]models.ProcedureStep, 0, len(direct))
		for _, entry := range direct {
			if step, ok := normalizeStepRaw(entry); ok {
				out = append(out, step)
			}
		}
		return out
	case []any:
		out := make([]models.ProcedureStep, 0, len(direct))
		for _, entry := range direct {
			if step, ok := normalizeStepRaw(entry); ok {
				out = append(out, step)
			}
		}
		return out
	case []map[string]any:
		out := make([]models.ProcedureStep, 0, len(direct))
		for _, entry := range direct {
			if step, ok := normalizeStepRaw(entry); ok {
				out = append(out, step)
			}
		}
		return out
	case string:
		trimmed := strings.TrimSpace(direct)
		if trimmed == "" {
			return []models.ProcedureStep{}
		}
		var parsed any
		if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
			return []models.ProcedureStep{}
		}
		return NormaliseSteps(parsed)
	default:
		return []models.ProcedureStep{}
	}
}

// UnsupportedAction returns the first requires_action this channel cannot perform.
func UnsupportedAction(proc *models.Procedure, actions map[string]bool) string {
	if proc == nil {
		return ""
	}
	for _, step := range NormaliseSteps(proc.Steps) {
		if step.RequiresAction != nil && *step.RequiresAction != "" {
			if !actions[*step.RequiresAction] {
				return *step.RequiresAction
			}
		}
	}
	return ""
}

// SelectProcedure returns the agent's oldest enabled procedure.
func SelectProcedure(ctx context.Context, sqlDB *sql.DB, agentID string) (*models.Procedure, error) {
	if sqlDB == nil {
		return nil, nil
	}
	row := sqlDB.QueryRowContext(ctx, `
		SELECT id, agent_id, name, steps, enabled, created_at, updated_at
		FROM procedures
		WHERE agent_id = ? AND enabled = 1
		ORDER BY created_at ASC, id ASC
		LIMIT 1`, agentID)
	var proc models.Procedure
	var steps sql.NullString
	err := row.Scan(&proc.ID, &proc.AgentID, &proc.Name, &steps, &proc.Enabled, &proc.CreatedAt, &proc.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	proc.Steps = steps.String
	return &proc, nil
}

// BuildProcedureBlock renders the numbered step list plus the one-step rule.
func BuildProcedureBlock(proc *models.Procedure, stepIndex int) string {
	if proc == nil {
		return ""
	}
	steps := NormaliseSteps(proc.Steps)
	lines := make([]string, 0, len(steps)+1)
	lines = append(lines, fmt.Sprintf("当前流程「%s」共 %d 步，本轮只执行第 %d 步并等待用户回应：", proc.Name, len(steps), stepIndex+1))
	for index, step := range steps {
		lines = append(lines, fmt.Sprintf("%d. %s", index+1, step.Text))
	}
	return strings.Join(lines, "\n")
}

func clearSessionProcedure(ctx context.Context, sqlDB *sql.DB, s *models.ChatSession) error {
	if s != nil {
		s.ActiveProcedureID = nil
		s.ProcedureStep = 0
	}
	if sqlDB != nil && s != nil {
		_, err := sqlDB.ExecContext(ctx, `UPDATE chat_sessions SET active_procedure_id = NULL, procedure_step = 0 WHERE id = ?`, s.ID)
		return err
	}
	return nil
}

// ResolveActiveProcedure returns the block to inject this turn, advancing the
// session's active procedure pointer in the database.
func ResolveActiveProcedure(ctx context.Context, sqlDB *sql.DB, s *models.ChatSession, agent *models.Agent) (string, error) {
	if s == nil || agent == nil || agent.ID == "" {
		return "", nil
	}
	proc, err := SelectProcedure(ctx, sqlDB, agent.ID)
	if err != nil {
		return "", err
	}
	if proc == nil {
		if s.ActiveProcedureID != nil && *s.ActiveProcedureID != "" {
			if err := clearSessionProcedure(ctx, sqlDB, s); err != nil {
				return "", err
			}
		}
		return "", nil
	}

	steps := NormaliseSteps(proc.Steps)
	if len(steps) == 0 {
		return "", nil
	}

	if missing := UnsupportedAction(proc, AvailableChannelActions(agent)); missing != "" {
		if s.ActiveProcedureID != nil && *s.ActiveProcedureID == proc.ID {
			if err := clearSessionProcedure(ctx, sqlDB, s); err != nil {
				return "", err
			}
		}
		return "", nil
	}

	attachedTo := ""
	if s.ActiveProcedureID != nil {
		attachedTo = *s.ActiveProcedureID
	}
	stepIndex := s.ProcedureStep
	if attachedTo != proc.ID {
		stepIndex = 0
	}

	if stepIndex < 0 {
		stepIndex = 0
	}
	if stepIndex >= len(steps) {
		if err := clearSessionProcedure(ctx, sqlDB, s); err != nil {
			return "", err
		}
		return "", nil
	}

	block := BuildProcedureBlock(proc, stepIndex)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if sqlDB != nil {
		if _, err := sqlDB.ExecContext(ctx, `UPDATE chat_sessions SET active_procedure_id = ?, procedure_step = ?, updated_at = ? WHERE id = ?`,
			proc.ID, stepIndex+1, formatSQLTime(now), s.ID); err != nil {
			return "", err
		}
	}
	id := proc.ID
	s.ActiveProcedureID = &id
	s.ProcedureStep = stepIndex + 1
	s.UpdatedAt = models.NullFlexTime{Time: now, Valid: true}
	return block, nil
}
