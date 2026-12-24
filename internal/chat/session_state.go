package chat

import (
	"time"

	"github.com/haoyiyin/basjoo/internal/models"
)

// Session modes.
const (
	AIMode    = "ai"
	HumanMode = "human"
)

// AfterHours is the reason token when the schedule is closed.
const AfterHours = "after_hours"

var noAnswerStatuses = map[string]bool{
	"taken_over": true,
	"resolved":   true,
	"closed":     true,
	"paused":     true,
}

// SessionMode returns the effective mode of a session row.
func SessionMode(s *models.ChatSession) string {
	if s == nil {
		return AIMode
	}
	if s.Mode == AIMode || s.Mode == HumanMode {
		return s.Mode
	}
	return AIMode
}

// ShouldAIAnswer is true only when status == "active" and mode == "ai".
func ShouldAIAnswer(s *models.ChatSession) bool {
	if s == nil || s.Status != "active" {
		return false
	}
	return SessionMode(s) == AIMode
}

// NoAnswerReason returns why the bot stays silent as a stable machine token,
// or an empty string when the bot answers (status/mode axes only).
func NoAnswerReason(s *models.ChatSession) string {
	if s == nil {
		return "missing"
	}
	if noAnswerStatuses[s.Status] {
		return s.Status
	}
	if SessionMode(s) == HumanMode {
		return "human"
	}
	return ""
}

// AnswerGate is the single answer gate: empty means the bot answers, else the
// reason it stays mute.
func AnswerGate(s *models.ChatSession, agent *models.Agent, now time.Time) string {
	if !ShouldAIAnswer(s) {
		reason := NoAnswerReason(s)
		if reason != "" {
			return reason
		}
		if s != nil && s.Status != "" {
			return s.Status
		}
		return "missing"
	}
	if !IsOnline(agent, now) {
		return AfterHours
	}
	return ""
}

// SetMode assigns a validated session mode.
func SetMode(s *models.ChatSession, mode string) error {
	if mode != AIMode && mode != HumanMode {
		return &invalidModeError{mode: mode}
	}
	if s != nil {
		s.Mode = mode
	}
	return nil
}

type invalidModeError struct{ mode string }

func (e *invalidModeError) Error() string { return "invalid session mode: " + e.mode }

// MarkHumanReplied stamps human_replied_at on the first human message only.
func MarkHumanReplied(s *models.ChatSession, now time.Time) bool {
	if s == nil {
		return false
	}
	if s.HumanRepliedAt.Valid && !s.HumanRepliedAt.Time.IsZero() {
		return false
	}
	if s.HumanRepliedAt.Valid {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	s.HumanRepliedAt = models.NullFlexTime{Time: now, Valid: true}
	return true
}
