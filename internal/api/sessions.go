package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/haoyiyin/basjoo/internal/chat"
	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/ops"
)

func parsePagination(w http.ResponseWriter, s *Server, r *http.Request, defaultLimit int) (int, int, bool) {
	skip := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("skip")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil {
			s.writeQueryFieldError(w, "skip", "Input should be a valid integer")
			return 0, 0, false
		}
		if value < 0 {
			s.writeQueryFieldError(w, "skip", "Input should be greater than or equal to 0")
			return 0, 0, false
		}
		skip = value
	}
	limit := defaultLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil {
			s.writeQueryFieldError(w, "limit", "Input should be a valid integer")
			return 0, 0, false
		}
		if value < 1 {
			s.writeQueryFieldError(w, "limit", "Input should be greater than or equal to 1")
			return 0, 0, false
		}
		if value > 200 {
			s.writeQueryFieldError(w, "limit", "Input should be less than or equal to 200")
			return 0, 0, false
		}
		limit = value
	}
	return skip, limit, true
}

func (s *Server) requireChatOperatorRequest(w http.ResponseWriter, r *http.Request) (*models.AdminUser, bool) {
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return nil, false
	}
	if status, detail := s.RequireChatOperator(admin); status != 0 {
		s.WriteError(w, status, detail)
		return nil, false
	}
	return admin, true
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	skip, limit, ok := parsePagination(w, s, r, 50)
	if !ok {
		return
	}
	query := r.URL.Query()
	agentID := query.Get("agent_id")
	statusFilter := query.Get("status")
	keyword := query.Get("keyword")
	lowConfidence := false
	if raw := query.Get("low_confidence"); raw != "" {
		value, err := parseBoolQuery(raw)
		if err != nil {
			s.writeQueryFieldError(w, "low_confidence", "Input should be a valid boolean")
			return
		}
		lowConfidence = value
	}
	unanswered := false
	if raw := query.Get("unanswered"); raw != "" {
		value, err := parseBoolQuery(raw)
		if err != nil {
			s.writeQueryFieldError(w, "unanswered", "Input should be a valid boolean")
			return
		}
		unanswered = value
	}

	where := []string{}
	args := []any{}
	if agentID != "" {
		if _, status, detail := s.RequireAgentForAdmin(r.Context(), agentID, admin, false, nil); status != 0 {
			s.WriteError(w, status, detail)
			return
		}
		where = append(where, "cs.agent_id = ?")
		args = append(args, agentID)
	} else if admin.Role == "super_admin" {
		workspaceID, status, detail := s.RequireWorkspace(admin)
		if status != 0 {
			s.WriteError(w, status, detail)
			return
		}
		where = append(where, "cs.agent_id IN (SELECT id FROM agents WHERE workspace_id = ?)")
		args = append(args, workspaceID)
	} else {
		where = append(where, "cs.agent_id IN (SELECT agent_id FROM agent_members WHERE admin_user_id = ?)")
		args = append(args, admin.ID)
	}
	if statusFilter != "" {
		where = append(where, "cs.status = ?")
		args = append(args, statusFilter)
	}
	if keyword != "" {
		where = append(where, "cs.visitor_id LIKE ?")
		args = append(args, "%"+keyword+"%")
	}
	if lowConfidence {
		where = append(where, "EXISTS (SELECT 1 FROM chat_messages m WHERE m.session_id = cs.id AND m.role = 'assistant' AND m.confidence IS NOT NULL AND m.confidence < ?)")
		args = append(args, models.LowConfidenceThreshold)
	}
	if unanswered {
		where = append(where, "EXISTS (SELECT 1 FROM chat_messages m2 WHERE m2.session_id = cs.id AND m2.role = 'assistant' AND m2.is_unanswered = 1)")
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}

	var total int
	if err := s.DB.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM chat_sessions cs"+whereSQL, args...).Scan(&total); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	listQuery := "SELECT " + chatSessionColumns + " FROM chat_sessions cs" + whereSQL +
		" ORDER BY CASE WHEN cs.updated_at IS NULL THEN 0 ELSE 1 END ASC, cs.updated_at DESC, cs.id DESC LIMIT ? OFFSET ?"
	listArgs := append(append([]any{}, args...), limit, skip)
	rows, err := s.DB.QueryContext(r.Context(), listQuery, listArgs...)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	sessions := make([]*models.ChatSession, 0)
	for rows.Next() {
		session, err := scanChatSession(rows)
		if err != nil {
			rows.Close()
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	rows.Close()

	items := make([]models.SessionListItem, 0, len(sessions))
	for _, session := range sessions {
		var lastMessage *string
		var content string
		err := s.DB.QueryRowContext(r.Context(), `SELECT content FROM chat_messages WHERE session_id = ? ORDER BY created_at DESC, id DESC LIMIT 1`, session.ID).Scan(&content)
		if err == nil {
			runes := []rune(content)
			if len(runes) > 100 {
				runes = runes[:100]
			}
			value := string(runes)
			lastMessage = &value
		} else if !errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		items = append(items, models.SessionListItem{
			ID:             session.ID,
			SessionID:      session.SessionID,
			VisitorID:      session.VisitorID,
			VisitorCountry: session.VisitorCountry,
			VisitorCity:    session.VisitorCity,
			Status:         session.Status,
			Mode:           chat.SessionMode(session),
			ContactName:    session.ContactName,
			ContactEmail:   session.ContactEmail,
			HumanRepliedAt: session.HumanRepliedAt,
			MessageCount:   session.MessageCount,
			CreatedAt:      session.CreatedAt,
			UpdatedAt:      session.UpdatedAt,
			LastMessage:    lastMessage,
		})
	}
	s.WriteJSON(w, http.StatusOK, &models.SessionListResponse{Items: items, Total: total})
}

func decodeSources(raw *string) []any {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return []any{}
	}
	var values []any
	if err := json.Unmarshal([]byte(*raw), &values); err != nil {
		return []any{}
	}
	if values == nil {
		return []any{}
	}
	return values
}

func (s *Server) handleSessionMessages(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	session, err := s.ResolveAdminChatSession(r.Context(), r.PathValue("session_id"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusNotFound, "Session not found")
			return
		}
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if _, status, detail := s.RequireAgentForAdmin(r.Context(), session.AgentID, admin, false, nil); status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT `+chatMessageColumns+` FROM chat_messages WHERE session_id = ? ORDER BY created_at ASC, id ASC`, session.ID)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		message, err := scanChatMessage(rows)
		if err != nil {
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		mode := message.Mode
		if mode == "" {
			mode = "ai"
		}
		rating := 0
		if message.Rating != nil {
			rating = *message.Rating
		}
		items = append(items, map[string]any{
			"id":            message.ID,
			"role":          message.Role,
			"content":       message.Content,
			"sources":       decodeSources(message.Sources),
			"confidence":    message.Confidence,
			"is_unanswered": message.IsUnanswered,
			"mode":          mode,
			"matched_by":    message.MatchedBy,
			"rating":        rating,
			"sender_type":   message.SenderType,
			"created_at":    flexTimeAny(message.CreatedAt),
		})
	}
	if err := rows.Err(); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, items)
}

func serializeAdminSession(session *models.ChatSession) map[string]any {
	if session == nil {
		return map[string]any{}
	}
	return map[string]any{
		"id":               session.ID,
		"session_id":       session.SessionID,
		"visitor_id":       session.VisitorID,
		"status":           session.Status,
		"mode":             chat.SessionMode(session),
		"human_replied_at": nullFlexAny(session.HumanRepliedAt),
		"message_count":    session.MessageCount,
		"created_at":       flexTimeAny(session.CreatedAt),
		"updated_at":       nullFlexAny(session.UpdatedAt),
	}
}

func (s *Server) postHumanMessage(ctx context.Context, session *models.ChatSession, content string, admin *models.AdminUser) (int64, error) {
	now := time.Now().UTC()
	nowText := formatDBTime(now)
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
	result, err := tx.ExecContext(ctx, `INSERT INTO chat_messages (session_id, role, content, sender_type, sender_id, created_at)
		VALUES (?, 'assistant', ?, 'human', ?, ?)`, session.ID, content, strconv.FormatInt(admin.ID, 10), nowText)
	if err != nil {
		return 0, err
	}
	messageID, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	newCount := session.MessageCount + 1
	humanRepliedAt := session.HumanRepliedAt
	if !humanRepliedAt.Valid || humanRepliedAt.Time.IsZero() {
		humanRepliedAt = models.NullFlexTime{Time: now, Valid: true}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chat_sessions SET mode = ?, message_count = ?, human_replied_at = ?, updated_at = ? WHERE id = ?`,
		chat.HumanMode, newCount, formatDBTime(humanRepliedAt.Time), nowText, session.ID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	committed = true
	session.Mode = chat.HumanMode
	session.MessageCount = newCount
	session.HumanRepliedAt = humanRepliedAt
	session.UpdatedAt = models.NullFlexTime{Time: now, Valid: true}
	s.PublishWSMessage(map[string]any{
		"type":            "new_message",
		"sessionId":       session.ID,
		"sessionDbId":     session.ID,
		"sessionPublicId": session.SessionID,
		"role":            "assistant",
		"content":         content,
	})
	return messageID, nil
}

func (s *Server) handleTakeoverSession(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	session, err := s.ResolveAdminChatSession(r.Context(), r.PathValue("session_id"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusNotFound, "Session not found")
			return
		}
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if _, status, detail := s.RequireAgentForAdmin(r.Context(), session.AgentID, admin, false, nil); status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	now := time.Now().UTC()
	session.Status = "taken_over"
	session.Mode = chat.HumanMode
	session.UpdatedAt = models.NullFlexTime{Time: now, Valid: true}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE chat_sessions SET status = ?, mode = ?, updated_at = ? WHERE id = ?`,
		session.Status, session.Mode, formatDBTime(now), session.ID); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"session": serializeAdminSession(session),
	})
}

func (s *Server) handleReplyToSession(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	var req struct {
		Message *string `json:"message"`
		Content *string `json:"content"`
	}
	if err := s.DecodeJSON(r, &req); err != nil {
		s.WriteError(w, http.StatusBadRequest, "Missing message")
		return
	}
	content := ""
	if req.Message != nil && *req.Message != "" {
		content = *req.Message
	} else if req.Content != nil {
		content = *req.Content
	}
	content = strings.TrimSpace(content)
	if content == "" {
		s.WriteError(w, http.StatusBadRequest, "Missing message")
		return
	}
	session, status, detail := s.LoadOperableSession(r.Context(), r.PathValue("session_id"), admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	session.Mode = chat.HumanMode
	messageID, err := s.postHumanMessage(r.Context(), session, content, admin)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, map[string]any{
		"message_id": messageID,
		"session":    serializeAdminSession(session),
	})
}

func (s *Server) handleReleaseSession(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	session, status, detail := s.LoadOperableSession(r.Context(), r.PathValue("session_id"), admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	session.Mode = chat.AIMode
	if session.Status == "taken_over" {
		session.Status = "active"
	}
	now := time.Now().UTC()
	session.UpdatedAt = models.NullFlexTime{Time: now, Valid: true}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE chat_sessions SET mode = ?, status = ?, updated_at = ? WHERE id = ?`,
		session.Mode, session.Status, formatDBTime(now), session.ID); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, map[string]any{"session": serializeAdminSession(session)})
}

func (s *Server) handleResolveSession(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	session, status, detail := s.LoadOperableSession(r.Context(), r.PathValue("session_id"), admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	now := time.Now().UTC()
	session.Status = "resolved"
	session.UpdatedAt = models.NullFlexTime{Time: now, Valid: true}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE chat_sessions SET status = ?, updated_at = ? WHERE id = ?`,
		session.Status, formatDBTime(now), session.ID); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, map[string]any{"session": serializeAdminSession(session)})
}

func (s *Server) handleReopenSession(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	session, status, detail := s.LoadOperableSession(r.Context(), r.PathValue("session_id"), admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	now := time.Now().UTC()
	session.Status = "active"
	session.Mode = chat.AIMode
	session.UpdatedAt = models.NullFlexTime{Time: now, Valid: true}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE chat_sessions SET status = ?, mode = ?, updated_at = ? WHERE id = ?`,
		session.Status, session.Mode, formatDBTime(now), session.ID); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, map[string]any{"session": serializeAdminSession(session)})
}

func (s *Server) handleSendSessionMessage(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	var req struct {
		SessionID string  `json:"session_id"`
		Content   *string `json:"content"`
		Message   *string `json:"message"`
	}
	if err := s.DecodeJSON(r, &req); err != nil {
		s.WriteError(w, http.StatusBadRequest, "Missing session_id or content")
		return
	}
	content := ""
	if req.Content != nil && *req.Content != "" {
		content = *req.Content
	} else if req.Message != nil {
		content = *req.Message
	}
	content = strings.TrimSpace(content)
	if req.SessionID == "" || content == "" {
		s.WriteError(w, http.StatusBadRequest, "Missing session_id or content")
		return
	}
	session, status, detail := s.LoadOperableSession(r.Context(), req.SessionID, admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	session.Mode = chat.HumanMode
	messageID, err := s.postHumanMessage(r.Context(), session, content, admin)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "message_id": messageID})
}

func transcriptResponse(sent, alreadySent bool, recipient *string, sentAt models.NullFlexTime, message string) *models.TranscriptEmailResponse {
	msg := message
	return &models.TranscriptEmailResponse{
		Success:     true,
		Sent:        sent,
		AlreadySent: alreadySent,
		Recipient:   recipient,
		SentAt:      sentAt,
		Message:     &msg,
	}
}

func (s *Server) handleEmailTranscript(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	session, status, detail := s.LoadOperableSession(r.Context(), r.PathValue("session_id"), admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	if session.TranscriptSentAt.Valid && !session.TranscriptSentAt.Time.IsZero() {
		s.WriteJSON(w, http.StatusOK, transcriptResponse(false, true, session.ContactEmail, session.TranscriptSentAt, s.localize(r, "Transcript was already sent")))
		return
	}
	recipient := ""
	if session.ContactEmail != nil {
		recipient = strings.TrimSpace(*session.ContactEmail)
	}
	if recipient == "" {
		s.WriteError(w, http.StatusConflict, s.localize(r, "This session has no contact email"))
		return
	}
	if !ops.SMTPIsConfigured(s.Cfg) {
		s.WriteError(w, http.StatusServiceUnavailable, s.localize(r, "SMTP is not configured"))
		return
	}

	rows, err := s.DB.QueryContext(r.Context(), `SELECT `+chatMessageColumns+` FROM chat_messages WHERE session_id = ? ORDER BY created_at ASC, id ASC`, session.ID)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	messages := make([]models.ChatMessage, 0)
	for rows.Next() {
		message, err := scanChatMessage(rows)
		if err != nil {
			rows.Close()
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		messages = append(messages, *message)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	rows.Close()

	claimed, sentAtPtr, err := ops.TouchTranscriptSent(r.Context(), s.DB, session.ID)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if !claimed {
		sentAt := session.TranscriptSentAt
		if sentAtPtr != nil {
			sentAt = models.NullFlexTime{Time: *sentAtPtr, Valid: true}
		}
		recipientCopy := recipient
		s.WriteJSON(w, http.StatusOK, transcriptResponse(false, true, &recipientCopy, sentAt, s.localize(r, "Transcript was already sent")))
		return
	}
	sentAt := models.NullFlexTime{}
	if sentAtPtr != nil {
		sentAt = models.NullFlexTime{Time: *sentAtPtr, Valid: true}
	}

	agentName := ""
	var name string
	if err := s.DB.QueryRowContext(r.Context(), `SELECT name FROM agents WHERE id = ?`, session.AgentID).Scan(&name); err == nil {
		agentName = name
	}
	var createdAt *time.Time
	if !session.CreatedAt.IsZero() {
		t := session.CreatedAt.Time
		createdAt = &t
	}
	contactName := ""
	if session.ContactName != nil {
		contactName = *session.ContactName
	}
	body := ops.RenderTranscript(agentName, session.SessionID, messages, createdAt, contactName)
	title := strings.TrimSpace(agentName)
	if title == "" {
		title = "Basjoo"
	}
	subject := fmt.Sprintf("%s — conversation transcript (%s)", title, session.SessionID)
	if err := ops.SendTranscriptEmail(r.Context(), s.Cfg, recipient, subject, body); err != nil {
		_ = ops.ReleaseTranscriptClaim(r.Context(), s.DB, session.ID)
		if errors.Is(err, ops.ErrSMTPNotConfigured) {
			s.WriteError(w, http.StatusServiceUnavailable, s.localize(r, "SMTP is not configured"))
			return
		}
		s.WriteError(w, http.StatusBadGateway, s.localize(r, "Could not send the transcript email"))
		return
	}
	recipientCopy := recipient
	s.WriteJSON(w, http.StatusOK, transcriptResponse(true, false, &recipientCopy, sentAt, s.localize(r, "Transcript sent")))
}

// ---------- unanswered triage ----------

var unencodedOffsetPattern = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?) (\d{2}:?\d{2})$`)

func parseSince(raw string) (time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return time.Now().UTC().Add(-30 * 24 * time.Hour), nil
	}
	text := strings.TrimSpace(raw)
	if strings.HasSuffix(text, "Z") {
		text = text[:len(text)-1] + "+00:00"
	}
	if match := unencodedOffsetPattern.FindStringSubmatch(text); match != nil {
		text = match[1] + "+" + match[2]
	}
	parsed, err := models.ParseFlexTime(text)
	if err != nil {
		return time.Time{}, err
	}
	return parsed, nil
}

func normalizeQuestionKey(value string) string {
	text := strings.ToLower(strings.Trim(value, " "))
	text = strings.ReplaceAll(text, "\t", " ")
	text = strings.ReplaceAll(text, "\n", " ")
	text = strings.ReplaceAll(text, "\r", " ")
	for i := 0; i < 8; i++ {
		text = strings.ReplaceAll(text, "  ", " ")
	}
	return strings.Trim(text, " ")
}

func (s *Server) handleListUnanswered(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	skip, limit, ok := parsePagination(w, s, r, 50)
	if !ok {
		return
	}
	agentID := r.URL.Query().Get("agent_id")
	where := []string{"m.role = 'assistant'", "m.is_unanswered = 1"}
	args := []any{}
	if agentID != "" {
		if _, status, detail := s.RequireAgentForAdmin(r.Context(), agentID, admin, false, nil); status != 0 {
			s.WriteError(w, status, detail)
			return
		}
		where = append(where, "cs.agent_id = ?")
		args = append(args, agentID)
	} else if admin.Role == "super_admin" {
		workspaceID, status, detail := s.RequireWorkspace(admin)
		if status != 0 {
			s.WriteError(w, status, detail)
			return
		}
		where = append(where, "cs.agent_id IN (SELECT id FROM agents WHERE workspace_id = ?)")
		args = append(args, workspaceID)
	} else {
		where = append(where, "cs.agent_id IN (SELECT agent_id FROM agent_members WHERE admin_user_id = ?)")
		args = append(args, admin.ID)
	}
	cutoff, err := parseSince(r.URL.Query().Get("since"))
	if err != nil {
		s.WriteError(w, http.StatusBadRequest, "`since` must be an ISO-8601 timestamp")
		return
	}

	query := `SELECT m.id, cs.session_id, cs.agent_id,
		(SELECT content FROM chat_messages q WHERE q.session_id = m.session_id AND q.role = 'user' AND q.id < m.id ORDER BY q.id DESC LIMIT 1),
		m.content, m.confidence, m.created_at
		FROM chat_messages m JOIN chat_sessions cs ON cs.id = m.session_id
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY m.created_at DESC, m.id DESC`
	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	type unansweredRow struct {
		messageID   int64
		sessionID   string
		agentID     string
		question    string
		answer      string
		confidence  *float64
		createdAt   models.FlexTime
		questionKey string
	}
	allRows := make([]unansweredRow, 0)
	counts := map[string]int{}
	for rows.Next() {
		var messageID int64
		var sessionID, agentID, answer string
		var question sql.NullString
		var confidence sql.NullFloat64
		var createdAt models.FlexTime
		if err := rows.Scan(&messageID, &sessionID, &agentID, &question, &answer, &confidence, &createdAt); err != nil {
			rows.Close()
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		if createdAt.IsZero() || createdAt.Time.Before(cutoff) {
			continue
		}
		displayQuestion := ""
		if question.Valid {
			displayQuestion = strings.TrimSpace(question.String)
		}
		key := agentID + "\x00" + normalizeQuestionKey(displayQuestion)
		counts[key]++
		var confidencePtr *float64
		if confidence.Valid {
			value := confidence.Float64
			confidencePtr = &value
		}
		allRows = append(allRows, unansweredRow{
			messageID:   messageID,
			sessionID:   sessionID,
			agentID:     agentID,
			question:    displayQuestion,
			answer:      answer,
			confidence:  confidencePtr,
			createdAt:   createdAt,
			questionKey: key,
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	rows.Close()

	total := len(allRows)
	start := skip
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	items := make([]models.UnansweredItem, 0, end-start)
	for _, row := range allRows[start:end] {
		var createdAt models.NullFlexTime
		if !row.createdAt.IsZero() {
			createdAt = models.NullFlexTime{Time: row.createdAt.Time, Valid: true}
		}
		items = append(items, models.UnansweredItem{
			MessageID:   row.messageID,
			SessionID:   row.sessionID,
			Question:    row.question,
			Answer:      row.answer,
			Confidence:  row.confidence,
			CreatedAt:   createdAt,
			Occurrences: counts[row.questionKey],
		})
	}
	s.WriteJSON(w, http.StatusOK, &models.UnansweredListResponse{Items: items, Total: total})
}

func (s *Server) handleDismissUnanswered(w http.ResponseWriter, r *http.Request, messageIDRaw string) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	messageID, err := strconv.ParseInt(messageIDRaw, 10, 64)
	if err != nil {
		s.WriteFieldValidationError(w, []string{"path", "message_id"}, "Input should be a valid integer")
		return
	}
	message, err := scanChatMessage(s.DB.QueryRowContext(r.Context(), `SELECT `+chatMessageColumns+` FROM chat_messages WHERE id = ?`, messageID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusNotFound, "Message not found")
			return
		}
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if message.Role != "assistant" {
		s.WriteError(w, http.StatusNotFound, "Message not found")
		return
	}
	session, err := s.ResolveAdminChatSession(r.Context(), message.SessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusNotFound, "Message not found")
			return
		}
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if _, status, detail := s.RequireAgentForAdmin(r.Context(), session.AgentID, admin, false, nil); status != 0 {
		if status == http.StatusForbidden || status == http.StatusGone {
			s.WriteError(w, http.StatusNotFound, "Message not found")
			return
		}
		s.WriteError(w, status, detail)
		return
	}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE chat_messages SET is_unanswered = 0 WHERE id = ?`, message.ID); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, map[string]any{"dismissed": true})
}

// ---------- visitor deletion ----------

func (s *Server) handleDeleteVisitor(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	visitorKey := strings.TrimSpace(r.PathValue("visitor_id"))
	if visitorKey == "" {
		s.WriteError(w, http.StatusNotFound, "Visitor not found")
		return
	}
	agentIDs, status, detail := s.VisibleAgentIDs(r.Context(), admin, false)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	if len(agentIDs) == 0 {
		s.WriteError(w, http.StatusNotFound, "Visitor not found")
		return
	}
	verifiedEmail := ""
	for _, agentID := range agentIDs {
		agent, err := s.LoadAgentByID(r.Context(), agentID)
		if err != nil {
			continue
		}
		if email := chat.VerifiedIdentityEmail(agent, s.Enc, visitorKey); email != "" {
			verifiedEmail = email
			break
		}
	}

	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	stats, err := chat.DeleteVisitorData(r.Context(), tx, visitorKey, agentIDs, verifiedEmail)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if stats == nil || (stats.Sessions == 0 && stats.Leads == 0) {
		_ = tx.Rollback()
		committed = true
		s.WriteError(w, http.StatusNotFound, "Visitor not found")
		return
	}
	if err := tx.Commit(); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	committed = true

	attachmentFiles := 0
	if len(stats.AttachmentSessionIDs) > 0 && s.Hooks.OnRemoveAttachmentFiles != nil {
		attachmentFiles = s.Hooks.OnRemoveAttachmentFiles(stats.AttachmentSessionIDs)
	}
	deletedCounts := map[string]any{
		"sessions":    stats.Sessions,
		"messages":    stats.Messages,
		"leads":       stats.Leads,
		"feedback":    stats.Feedback,
		"attachments": stats.Attachments,
	}
	total := stats.Sessions + stats.Messages + stats.Leads + stats.Feedback + stats.Attachments
	s.WriteJSON(w, http.StatusOK, map[string]any{
		"success":          true,
		"visitor_id":       visitorKey,
		"deleted":          deletedCounts,
		"attachment_files": attachmentFiles,
		"total":            total,
	})
}
