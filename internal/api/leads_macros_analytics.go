package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/ops"
)

// ---------- leads ----------

func serializeLead(lead *models.Lead) models.LeadPayload {
	if lead == nil {
		return models.LeadPayload{}
	}
	source := lead.Source
	if source == "" {
		source = ops.SourceOfflineForm
	}
	var createdAt models.NullFlexTime
	if !lead.CreatedAt.IsZero() {
		createdAt = models.NullFlexTime{Time: lead.CreatedAt.Time, Valid: true}
	}
	return models.LeadPayload{
		ID:          lead.ID,
		AgentID:     lead.AgentID,
		SessionID:   lead.SessionID,
		Name:        lead.Name,
		Email:       lead.Email,
		Phone:       lead.Phone,
		Message:     lead.Message,
		Source:      source,
		PageURL:     lead.PageURL,
		Contacted:   lead.Contacted,
		ContactedAt: lead.ContactedAt,
		CreatedAt:   createdAt,
		UpdatedAt:   lead.UpdatedAt,
	}
}

func (s *Server) handleSubmitLead(w http.ResponseWriter, r *http.Request) {
	raw, ok := s.decodeJSONMapWithErrors(w, r)
	if !ok {
		return
	}
	requiredString := func(field string, minLen, maxLen int) (string, bool) {
		value, exists := raw[field]
		if !exists || rawIsNull(value) {
			s.writeBodyFieldError(w, field, "Field required")
			return "", false
		}
		text, err := decodeRawString(value, field)
		if err != nil {
			s.writeBodyFieldError(w, field, err.Error())
			return "", false
		}
		length := utf8.RuneCountInString(text)
		if length < minLen {
			s.writeBodyFieldError(w, field, fmt.Sprintf("String should have at least %d character", minLen))
			return "", false
		}
		if maxLen > 0 && length > maxLen {
			s.writeBodyFieldError(w, field, fmt.Sprintf("String should have at most %d characters", maxLen))
			return "", false
		}
		return text, true
	}
	optionalString := func(field string, maxLen int) (*string, bool) {
		value, exists := raw[field]
		if !exists || rawIsNull(value) {
			return nil, true
		}
		text, err := decodeRawString(value, field)
		if err != nil {
			s.writeBodyFieldError(w, field, err.Error())
			return nil, false
		}
		if maxLen > 0 && utf8.RuneCountInString(text) > maxLen {
			s.writeBodyFieldError(w, field, fmt.Sprintf("String should have at most %d characters", maxLen))
			return nil, false
		}
		return &text, true
	}

	agentID, ok := requiredString("agent_id", 1, 50)
	if !ok {
		return
	}
	sessionID, ok := optionalString("session_id", 200)
	if !ok {
		return
	}
	nameRaw, ok := requiredString("name", 1, int(models.LeadNameMaxLength))
	if !ok {
		return
	}
	name := strings.TrimSpace(nameRaw)
	if name == "" {
		s.writeBodyFieldError(w, "name", "Name cannot be blank")
		return
	}
	emailRaw, ok := requiredString("email", 0, 0)
	if !ok {
		return
	}
	email := strings.TrimSpace(emailRaw)
	if !models.IsPlausibleEmail(email) {
		s.writeBodyFieldError(w, "email", "Enter a valid email address")
		return
	}
	messageRaw, ok := optionalString("message", models.LeadMessageMaxLength)
	if !ok {
		return
	}
	var messagePtr *string
	if messageRaw != nil {
		trimmed := strings.TrimSpace(*messageRaw)
		if trimmed != "" {
			messagePtr = &trimmed
		}
	}
	pageRaw, ok := optionalString("page_url", 1000)
	if !ok {
		return
	}
	var pagePtr *string
	if pageRaw != nil {
		trimmed := strings.TrimSpace(*pageRaw)
		if trimmed != "" {
			pagePtr = &trimmed
		}
	}
	source := ops.SourceOfflineForm
	if value, exists := raw["source"]; exists && !rawIsNull(value) {
		text, err := decodeRawString(value, "source")
		if err != nil {
			s.writeBodyFieldError(w, "source", err.Error())
			return
		}
		if text != "offline-form" && text != "prechat" && text != "trigger" {
			s.writeBodyFieldError(w, "source", "Input should be 'offline-form', 'prechat' or 'trigger'")
			return
		}
		source = text
	} else if exists {
		s.writeBodyFieldError(w, "source", "Input should be 'offline-form', 'prechat' or 'trigger'")
		return
	}

	agent, err := s.LoadAgentByID(r.Context(), agentID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusNotFound, "Agent not found")
			return
		}
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if agent.DeletedAt.Valid {
		s.WriteError(w, http.StatusNotFound, "Agent not found")
		return
	}
	if !agent.IsActive {
		s.WriteError(w, http.StatusForbidden, "Agent is paused")
		return
	}
	if status, detail := s.EnforceWidgetOriginWhitelist(agent, r, nil); status != 0 {
		s.WriteError(w, status, detail)
		return
	}

	var session *models.ChatSession
	sessionPublicID := ""
	if sessionID != nil {
		sessionPublicID = *sessionID
	}
	if sessionPublicID != "" {
		row := s.DB.QueryRowContext(r.Context(), `SELECT `+chatSessionColumns+` FROM chat_sessions
			WHERE agent_id = ? AND session_id = ? ORDER BY created_at DESC, id DESC LIMIT 1`, agent.ID, sessionPublicID)
		found, err := scanChatSession(row)
		if err == nil {
			session = found
		} else if !errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
	}

	input := leadUpsertInput(agent, session, sessionPublicID, name, email, messagePtr, pagePtr, source)
	lead, created, err := ops.UpsertLead(r.Context(), s.DB, input)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	payload := serializeLead(lead)
	s.WriteJSON(w, status, &payload)
}

func leadUpsertInput(agent *models.Agent, session *models.ChatSession, publicID, name, email string, message, pageURL *string, source string) ops.UpsertLeadInput {
	input := ops.UpsertLeadInput{
		Agent:           agent,
		AgentID:         agent.ID,
		Session:         session,
		SessionID:       publicID,
		SessionPublicID: publicID,
		Name:            name,
		Email:           email,
		Source:          source,
		Commit:          true,
	}
	if session != nil {
		input.SessionDBID = session.ID
	}
	if message != nil {
		input.Message = *message
	}
	if pageURL != nil {
		input.PageURL = *pageURL
	}
	return input
}

func (s *Server) handleListLeads(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	skip, limit, ok := parsePagination(w, s, r, 50)
	if !ok {
		return
	}
	query := r.URL.Query()
	conditions := []string{}
	args := []any{}
	if agentID := query.Get("agent_id"); agentID != "" {
		if _, status, detail := s.RequireAgentForAdmin(r.Context(), agentID, admin, false, nil); status != 0 {
			s.WriteError(w, status, detail)
			return
		}
		conditions = append(conditions, "l.agent_id = ?")
		args = append(args, agentID)
	} else if admin.Role == "super_admin" {
		workspaceID, status, detail := s.RequireWorkspace(admin)
		if status != 0 {
			s.WriteError(w, status, detail)
			return
		}
		conditions = append(conditions, "l.agent_id IN (SELECT id FROM agents WHERE workspace_id = ?)")
		args = append(args, workspaceID)
	} else {
		conditions = append(conditions, "l.agent_id IN (SELECT agent_id FROM agent_members WHERE admin_user_id = ?)")
		args = append(args, admin.ID)
	}
	if _, exists := query["contacted"]; exists {
		rawValue := query.Get("contacted")
		value, err := parseBoolQuery(rawValue)
		if err != nil {
			s.writeQueryFieldError(w, "contacted", "Input should be a valid boolean")
			return
		}
		conditions = append(conditions, "l.contacted = ?")
		args = append(args, value)
	}
	whereSQL := ""
	if len(conditions) > 0 {
		whereSQL = " WHERE " + strings.Join(conditions, " AND ")
	}
	var total int
	if err := s.DB.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM leads l"+whereSQL, args...).Scan(&total); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	uncontactedConditions := append(append([]string{}, conditions...), "l.contacted = 0")
	uncontactedArgs := append([]any{}, args...)
	var uncontacted int
	if err := s.DB.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM leads l WHERE "+strings.Join(uncontactedConditions, " AND "), uncontactedArgs...).Scan(&uncontacted); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	rows, err := s.DB.QueryContext(r.Context(), "SELECT "+leadColumns+" FROM leads l"+whereSQL+
		" ORDER BY CASE WHEN l.created_at IS NULL THEN 1 ELSE 0 END ASC, l.created_at DESC, l.id DESC LIMIT ? OFFSET ?",
		append(append([]any{}, args...), limit, skip)...)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	defer rows.Close()
	items := make([]models.LeadPayload, 0)
	for rows.Next() {
		lead, err := scanLead(rows)
		if err != nil {
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		items = append(items, serializeLead(lead))
	}
	if err := rows.Err(); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, &models.LeadListResponse{Items: items, Total: total, Uncontacted: uncontacted})
}

func (s *Server) loadLeadScoped(ctx context.Context, leadID string, admin *models.AdminUser) (*models.Lead, int, string) {
	query := `SELECT ` + leadColumns + ` FROM leads WHERE id = ?`
	args := []any{leadID}
	if admin.Role == "super_admin" {
		workspaceID, status, detail := s.RequireWorkspace(admin)
		if status != 0 {
			return nil, status, detail
		}
		query += ` AND agent_id IN (SELECT id FROM agents WHERE workspace_id = ?)`
		args = append(args, workspaceID)
	} else {
		query += ` AND agent_id IN (SELECT agent_id FROM agent_members WHERE admin_user_id = ?)`
		args = append(args, admin.ID)
	}
	lead, err := scanLead(s.DB.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, http.StatusNotFound, "Lead not found"
		}
		return nil, http.StatusInternalServerError, "Internal server error"
	}
	return lead, 0, ""
}

func (s *Server) handleGetLead(w http.ResponseWriter, r *http.Request) {
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return
	}
	lead, status, detail := s.loadLeadScoped(r.Context(), r.PathValue("lead_id"), admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	payload := serializeLead(lead)
	s.WriteJSON(w, http.StatusOK, &payload)
}

func (s *Server) handlePatchLead(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	var req struct {
		Contacted *bool `json:"contacted"`
	}
	if err := s.DecodeJSON(r, &req); err != nil {
		s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	if req.Contacted == nil {
		s.writeBodyFieldError(w, "contacted", "Field required")
		return
	}
	lead, status, detail := s.loadLeadScoped(r.Context(), r.PathValue("lead_id"), admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	updated, err := ops.SetLeadContacted(r.Context(), s.DB, lead.ID, *req.Contacted)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusNotFound, "Lead not found")
			return
		}
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	payload := serializeLead(updated)
	s.WriteJSON(w, http.StatusOK, &payload)
}

// ---------- reply macros ----------

func serializeMacro(macro *models.ReplyMacro) models.MacroPayload {
	if macro == nil {
		return models.MacroPayload{}
	}
	workspaceID := macro.WorkspaceID
	createdBy := macro.CreatedBy
	var createdAt models.NullFlexTime
	if !macro.CreatedAt.IsZero() {
		createdAt = models.NullFlexTime{Time: macro.CreatedAt.Time, Valid: true}
	}
	return models.MacroPayload{
		ID:          macro.ID,
		WorkspaceID: &workspaceID,
		Name:        macro.Name,
		Body:        macro.Body,
		CreatedBy:   createdBy,
		CreatedAt:   createdAt,
		UpdatedAt:   macro.UpdatedAt,
	}
}

func (s *Server) requireMacroWorkspace(w http.ResponseWriter, r *http.Request) (*models.AdminUser, int64, bool) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return nil, 0, false
	}
	workspaceID, status, detail := s.RequireWorkspace(admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return nil, 0, false
	}
	return admin, workspaceID, true
}

func validateMacroText(value, field string, maxLength int) (string, bool) {
	if value == "" {
		return "", false
	}
	if utf8.RuneCountInString(value) > maxLength {
		return "", false
	}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}

func (s *Server) handleListMacros(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := s.requireMacroWorkspace(w, r)
	if !ok {
		return
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT `+macroColumns+` FROM reply_macros WHERE workspace_id = ? ORDER BY name ASC, id ASC`, workspaceID)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	defer rows.Close()
	items := make([]models.MacroPayload, 0)
	for rows.Next() {
		macro, err := scanMacro(rows)
		if err != nil {
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		items = append(items, serializeMacro(macro))
	}
	if err := rows.Err(); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, &models.MacroListResponse{Items: items, Total: len(items)})
}

func (s *Server) handleCreateMacro(w http.ResponseWriter, r *http.Request) {
	admin, workspaceID, ok := s.requireMacroWorkspace(w, r)
	if !ok {
		return
	}
	var req struct {
		Name *string `json:"name"`
		Body *string `json:"body"`
	}
	if err := s.DecodeJSON(r, &req); err != nil {
		s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	if req.Name == nil {
		s.writeBodyFieldError(w, "name", "Field required")
		return
	}
	if utf8.RuneCountInString(*req.Name) > models.MacroNameMaxLength {
		s.writeBodyFieldError(w, "name", fmt.Sprintf("String should have at most %d characters", models.MacroNameMaxLength))
		return
	}
	name := strings.TrimSpace(*req.Name)
	if name == "" {
		s.writeBodyFieldError(w, "name", "must not be blank")
		return
	}
	if req.Body == nil {
		s.writeBodyFieldError(w, "body", "Field required")
		return
	}
	if utf8.RuneCountInString(*req.Body) > models.MacroBodyMaxLength {
		s.writeBodyFieldError(w, "body", fmt.Sprintf("String should have at most %d characters", models.MacroBodyMaxLength))
		return
	}
	body := strings.TrimSpace(*req.Body)
	if body == "" {
		s.writeBodyFieldError(w, "body", "must not be blank")
		return
	}
	macroID := uuid.NewString()
	now := time.Now().UTC()
	creator := admin.ID
	if _, err := s.DB.ExecContext(r.Context(), `INSERT INTO reply_macros (id, workspace_id, name, body, created_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, macroID, workspaceID, name, body, creator, formatDBTime(now)); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	macro, err := scanMacro(s.DB.QueryRowContext(r.Context(), `SELECT `+macroColumns+` FROM reply_macros WHERE id = ?`, macroID))
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	payload := serializeMacro(macro)
	s.WriteJSON(w, http.StatusCreated, &payload)
}

func (s *Server) handleUpdateMacro(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := s.requireMacroWorkspace(w, r)
	if !ok {
		return
	}
	var req struct {
		Name *string `json:"name"`
		Body *string `json:"body"`
	}
	if err := s.DecodeJSON(r, &req); err != nil {
		s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	var newName *string
	if req.Name != nil {
		if utf8.RuneCountInString(*req.Name) > models.MacroNameMaxLength {
			s.writeBodyFieldError(w, "name", fmt.Sprintf("String should have at most %d characters", models.MacroNameMaxLength))
			return
		}
		trimmed := strings.TrimSpace(*req.Name)
		if trimmed == "" {
			s.writeBodyFieldError(w, "name", "must not be blank")
			return
		}
		newName = &trimmed
	}
	var newBody *string
	if req.Body != nil {
		if utf8.RuneCountInString(*req.Body) > models.MacroBodyMaxLength {
			s.writeBodyFieldError(w, "body", fmt.Sprintf("String should have at most %d characters", models.MacroBodyMaxLength))
			return
		}
		trimmed := strings.TrimSpace(*req.Body)
		if trimmed == "" {
			s.writeBodyFieldError(w, "body", "must not be blank")
			return
		}
		newBody = &trimmed
	}
	macro, err := scanMacro(s.DB.QueryRowContext(r.Context(), `SELECT `+macroColumns+` FROM reply_macros WHERE id = ? AND workspace_id = ?`,
		r.PathValue("macro_id"), workspaceID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusNotFound, "Macro not found")
			return
		}
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if newName != nil {
		macro.Name = *newName
	}
	if newBody != nil {
		macro.Body = *newBody
	}
	now := time.Now().UTC()
	macro.UpdatedAt = models.NullFlexTime{Time: now, Valid: true}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE reply_macros SET name = ?, body = ?, updated_at = ? WHERE id = ? AND workspace_id = ?`,
		macro.Name, macro.Body, formatDBTime(now), macro.ID, workspaceID); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	payload := serializeMacro(macro)
	s.WriteJSON(w, http.StatusOK, &payload)
}

func (s *Server) handleDeleteMacro(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := s.requireMacroWorkspace(w, r)
	if !ok {
		return
	}
	macro, err := scanMacro(s.DB.QueryRowContext(r.Context(), `SELECT `+macroColumns+` FROM reply_macros WHERE id = ? AND workspace_id = ?`,
		r.PathValue("macro_id"), workspaceID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusNotFound, "Macro not found")
			return
		}
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if _, err := s.DB.ExecContext(r.Context(), `DELETE FROM reply_macros WHERE id = ? AND workspace_id = ?`, macro.ID, workspaceID); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

// ---------- analytics ----------

var analyticsMetricNames = []string{
	"sessions",
	"messages",
	"ai_replies",
	"visitors",
	"leads",
	"handoffs",
	"unanswered",
	"positive_feedback_rate",
	"widget_opens",
}

func metricValue(m ops.Metrics, name string) float64 {
	switch name {
	case "sessions":
		return float64(m.Sessions)
	case "messages":
		return float64(m.Messages)
	case "ai_replies":
		return float64(m.AIReplies)
	case "visitors":
		return float64(m.Visitors)
	case "leads":
		return float64(m.Leads)
	case "handoffs":
		return float64(m.Handoffs)
	case "unanswered":
		return float64(m.Unanswered)
	case "negative_feedback":
		return float64(m.NegativeFeedback)
	case "positive_feedback_rate":
		return m.PositiveFeedbackRate
	case "widget_opens":
		return float64(m.WidgetOpens)
	default:
		return 0
	}
}

func parseAnalyticsBound(raw, field string) (time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}, fmt.Errorf("`%s` is required when the other bound is given", field)
	}
	text := strings.TrimSpace(raw)
	if strings.HasSuffix(text, "Z") {
		text = text[:len(text)-1] + "+00:00"
	}
	parsed, err := models.ParseFlexTime(text)
	if err != nil {
		return time.Time{}, fmt.Errorf("`%s` must be an ISO-8601 timestamp", field)
	}
	return parsed, nil
}

func (s *Server) resolveAnalyticsWindow(w http.ResponseWriter, r *http.Request) (ops.Window, string, bool) {
	query := r.URL.Query()
	fromRaw := query.Get("from")
	toRaw := query.Get("to")
	rangeKey := query.Get("range")
	if fromRaw != "" || toRaw != "" {
		start, err := parseAnalyticsBound(fromRaw, "from")
		if err != nil {
			s.WriteError(w, http.StatusBadRequest, err.Error())
			return ops.Window{}, "", false
		}
		end, err := parseAnalyticsBound(toRaw, "to")
		if err != nil {
			s.WriteError(w, http.StatusBadRequest, err.Error())
			return ops.Window{}, "", false
		}
		window, err := ops.WindowFromBounds(start, end)
		if err != nil {
			s.WriteError(w, http.StatusBadRequest, err.Error())
			return ops.Window{}, "", false
		}
		return window, ops.WindowLabel(window.Days, s.requestLocale(r)), true
	}
	window, err := ops.ResolveWindow(rangeKey, time.Now().UTC())
	if err != nil {
		s.WriteError(w, http.StatusBadRequest, fmt.Sprintf("`range` must be one of 24h, 7d, 30d, 90d (got %q)", rangeKey))
		return ops.Window{}, "", false
	}
	return window, ops.WindowLabel(window.Days, s.requestLocale(r)), true
}

func (s *Server) visibleAnalyticsAgentIDs(r *http.Request, admin *models.AdminUser) ([]string, int, string) {
	if agentID := r.URL.Query().Get("agent_id"); agentID != "" {
		if _, status, detail := s.RequireAgentForAdmin(r.Context(), agentID, admin, false, nil); status != 0 {
			return nil, status, detail
		}
		return []string{agentID}, 0, ""
	}
	if admin.Role == "super_admin" {
		workspaceID, status, detail := s.RequireWorkspace(admin)
		if status != 0 {
			return nil, status, detail
		}
		rows, err := s.DB.QueryContext(r.Context(), `SELECT id FROM agents WHERE workspace_id = ? AND deleted_at IS NULL`, workspaceID)
		if err != nil {
			return nil, http.StatusInternalServerError, "Internal server error"
		}
		defer rows.Close()
		ids := make([]string, 0)
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, http.StatusInternalServerError, "Internal server error"
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return nil, http.StatusInternalServerError, "Internal server error"
		}
		return ids, 0, ""
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT DISTINCT agent_id FROM agent_members WHERE admin_user_id = ?`, admin.ID)
	if err != nil {
		return nil, http.StatusInternalServerError, "Internal server error"
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, http.StatusInternalServerError, "Internal server error"
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, http.StatusInternalServerError, "Internal server error"
	}
	return ids, 0, ""
}

func (s *Server) handleAnalytics(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	window, _, ok := s.resolveAnalyticsWindow(w, r)
	if !ok {
		return
	}
	ids, status, detail := s.visibleAnalyticsAgentIDs(r, admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	current, err := ops.CollectMetrics(r.Context(), s.DB, ids, window.Start, window.End)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	previous, err := ops.CollectMetrics(r.Context(), s.DB, ids, window.PreviousStart, window.PreviousEnd)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	metrics := map[string]any{}
	for _, name := range analyticsMetricNames {
		tile := ops.BuildTile(metricValue(current, name), metricValue(previous, name), false, "")
		metrics[name] = ops.FrozenMetric(tile)
	}
	s.WriteJSON(w, http.StatusOK, map[string]any{
		"metrics": metrics,
		"window":  window.AsDict(),
		"funnel":  ops.FunnelSummary(current),
	})
}

func daysHeaderValue(days float64) string {
	if days == math.Trunc(days) {
		return strconv.FormatInt(int64(days), 10)
	}
	rounded := math.RoundToEven(days*10) / 10
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

func percentEncodeHeader(value string) string {
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}

func (s *Server) handleStatsOverview(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	topLimit := 5
	if raw := strings.TrimSpace(r.URL.Query().Get("top_limit")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil {
			s.writeQueryFieldError(w, "top_limit", "Input should be a valid integer")
			return
		}
		if value < 1 {
			s.writeQueryFieldError(w, "top_limit", "Input should be greater than or equal to 1")
			return
		}
		if value > 20 {
			s.writeQueryFieldError(w, "top_limit", "Input should be less than or equal to 20")
			return
		}
		topLimit = value
	}
	window, label, ok := s.resolveAnalyticsWindow(w, r)
	if !ok {
		return
	}
	ids, status, detail := s.visibleAnalyticsAgentIDs(r, admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	current, err := ops.CollectMetrics(r.Context(), s.DB, ids, window.Start, window.End)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	previous, err := ops.CollectMetrics(r.Context(), s.DB, ids, window.PreviousStart, window.PreviousEnd)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	overviewMetricNames := []string{
		"sessions", "messages", "ai_replies", "visitors", "leads", "handoffs",
		"unanswered", "negative_feedback", "positive_feedback_rate",
	}
	tiles := map[string]models.AnalyticsTile{}
	for _, name := range overviewMetricNames {
		tiles[name] = ops.BuildTile(metricValue(current, name), metricValue(previous, name), false, label)
	}
	outcome, err := ops.OutcomeSplit(r.Context(), s.DB, ids, window.Start, window.End)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	topRaw, err := ops.TopUnanswered(r.Context(), s.DB, ids, window.Start, window.End, topLimit)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	topUnanswered := make([]map[string]any, 0, len(topRaw))
	for _, item := range topRaw {
		var lastSeen any
		if item.LastSeen.Valid && !item.LastSeen.Time.IsZero() {
			lastSeen = item.LastSeen.Time.UTC()
		}
		topUnanswered = append(topUnanswered, map[string]any{
			"question":    item.Question,
			"occurrences": item.Occurrences,
			"message_id":  item.MessageID,
			"last_seen":   lastSeen,
		})
	}
	windowDict := window.AsDict()
	windowPayload := map[string]any{
		"from":          windowDict["from"],
		"to":            windowDict["to"],
		"previous_from": windowDict["previous_from"],
		"previous_to":   windowDict["previous_to"],
		"days":          window.Days,
		"label":         label,
	}
	rangeValue := r.URL.Query().Get("range")
	if rangeValue == "" {
		rangeValue = ops.DefaultRange
	}
	s.WriteJSON(w, http.StatusOK, map[string]any{
		"range":          rangeValue,
		"window":         windowPayload,
		"tiles":          tiles,
		"funnel":         ops.FunnelSummary(current),
		"outcome_split":  outcome,
		"top_unanswered": topUnanswered,
	})
}

func (s *Server) handleStatsExportCSV(w http.ResponseWriter, r *http.Request) {
	admin, ok := s.requireChatOperatorRequest(w, r)
	if !ok {
		return
	}
	window, label, ok := s.resolveAnalyticsWindow(w, r)
	if !ok {
		return
	}
	ids, status, detail := s.visibleAnalyticsAgentIDs(r, admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	rows, err := ops.DailySeries(r.Context(), s.DB, ids, window.Start, window.End)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	body := ops.BuildCSV(rows)
	filename := fmt.Sprintf("basjoo-stats-%s_%s.csv",
		window.Start.UTC().Format("2006-01-02"),
		window.End.UTC().Format("2006-01-02"))
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	w.Header().Set("X-Analytics-Window", percentEncodeHeader(label))
	w.Header().Set("X-Analytics-Window-Days", daysHeaderValue(window.Days))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}
