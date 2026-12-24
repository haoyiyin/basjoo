package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/haoyiyin/basjoo/internal/chat"
	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/i18n"
	"github.com/haoyiyin/basjoo/internal/middleware"
	"github.com/haoyiyin/basjoo/internal/models"
)

type rowScanner interface {
	Scan(dest ...any) error
}

// ---------- JSON / error response helpers ----------

// WriteJSON writes v as JSON with the given status code.
func (s *Server) WriteJSON(w http.ResponseWriter, status int, v any) {
	// Make top-level struct values addressable so pointer-receiver MarshalJSON
	// methods on model fields (e.g. NullFlexTime) are honoured.
	if v != nil {
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Struct {
			ptr := reflect.New(rv.Type())
			ptr.Elem().Set(rv)
			v = ptr.Interface()
		}
	}
	payload, err := json.Marshal(v)
	if err != nil {
		payload = []byte(`{"detail":"Internal server error"}`)
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

// WriteError writes {"detail": detail} with the given status code.
func (s *Server) WriteError(w http.ResponseWriter, status int, detail string) {
	s.WriteJSON(w, status, map[string]any{"detail": detail})
}

// WriteErrorWithHeaders writes an error response after installing headers.
func (s *Server) WriteErrorWithHeaders(w http.ResponseWriter, status int, detail string, headers map[string]string) {
	for key, value := range headers {
		w.Header().Set(key, value)
	}
	s.WriteJSON(w, status, map[string]any{"detail": detail})
}

// WriteFieldValidationError emits a FastAPI-shaped 422 body pointing at one
// request field.
func (s *Server) WriteFieldValidationError(w http.ResponseWriter, location []string, msg string) {
	loc := make([]any, len(location))
	for i, item := range location {
		loc[i] = item
	}
	s.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"detail": []map[string]any{{
			"loc":  loc,
			"msg":  msg,
			"type": "value_error",
		}},
	})
}

func (s *Server) writeBodyFieldError(w http.ResponseWriter, field, msg string) {
	s.WriteFieldValidationError(w, []string{"body", field}, msg)
}

func (s *Server) writeQueryFieldError(w http.ResponseWriter, field, msg string) {
	s.WriteFieldValidationError(w, []string{"query", field}, msg)
}

// DecodeJSON decodes a JSON request body into dst.
func (s *Server) DecodeJSON(r *http.Request, dst any) error {
	if r == nil || r.Body == nil {
		return io.EOF
	}
	decoder := json.NewDecoder(r.Body)
	return decoder.Decode(dst)
}

func (s *Server) decodeJSONMapWithErrors(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, bool) {
	var raw map[string]json.RawMessage
	if err := s.DecodeJSON(r, &raw); err != nil {
		s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return nil, false
	}
	if raw == nil {
		raw = map[string]json.RawMessage{}
	}
	return raw, true
}

// ---------- Auth helpers ----------

func (s *Server) requestLocale(r *http.Request) string {
	if r == nil {
		return i18n.DefaultLocale
	}
	return i18n.LocaleFromRequest(r)
}

func (s *Server) localize(r *http.Request, msgID string) string {
	return i18n.T(msgID, s.requestLocale(r))
}

func bearerToken(r *http.Request) (string, bool) {
	if r == nil {
		return "", false
	}
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if raw == "" {
		return "", false
	}
	parts := strings.Fields(raw)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		return "", false
	}
	if parts[1] == "" {
		return "", false
	}
	return parts[1], true
}

func (s *Server) getCurrentAdminInternal(r *http.Request) (*models.AdminUser, int, string) {
	locale := s.requestLocale(r)
	token, ok := bearerToken(r)
	if !ok {
		return nil, http.StatusUnauthorized, i18n.T("Not logged in", locale)
	}

	adminID, err := crypto.ParseAccessToken(token, s.Cfg.SecretKey)
	if err != nil {
		if errors.Is(err, crypto.ErrTokenExpired) {
			return nil, http.StatusUnauthorized, i18n.T("Session expired, please log in again", locale)
		}
		return nil, http.StatusUnauthorized, i18n.T("Invalid credentials", locale)
	}
	admin, err := s.loadAdminByID(r.Context(), adminID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, http.StatusUnauthorized, i18n.T("User not found", locale)
		}
		return nil, http.StatusInternalServerError, "Internal server error"
	}
	if !admin.IsActive {
		return nil, http.StatusForbidden, i18n.T("Account has been deactivated", locale)
	}
	return admin, 0, ""
}

// GetCurrentAdmin resolves the bearer token to an active admin row. The second
// and third return values are the HTTP status and localized detail on failure.
func (s *Server) GetCurrentAdmin(r *http.Request) (*models.AdminUser, int, string) {
	return s.getCurrentAdminInternal(r)
}

// GetCurrentAdminWithHeaders is GetCurrentAdmin plus the auth headers callers
// should attach to its 401 responses.
func (s *Server) GetCurrentAdminWithHeaders(r *http.Request) (*models.AdminUser, int, string, map[string]string) {
	u, status, detail := s.getCurrentAdminInternal(r)
	if status == http.StatusUnauthorized {
		return u, status, detail, map[string]string{"WWW-Authenticate": "Bearer"}
	}
	return u, status, detail, nil
}

// OptionalCurrentAdmin returns the admin when a valid bearer token is present,
// otherwise nil (no error is surfaced).
func (s *Server) OptionalCurrentAdmin(r *http.Request) *models.AdminUser {
	u, status, _ := s.getCurrentAdminInternal(r)
	if status != 0 {
		return nil
	}
	return u
}

// RequireSuperAdmin enforces the super_admin role.
func (s *Server) RequireSuperAdmin(u *models.AdminUser) (int, string) {
	if u == nil {
		return http.StatusUnauthorized, "Not logged in"
	}
	if u.Role != "super_admin" {
		return http.StatusForbidden, "Only super administrators can manage users"
	}
	return 0, ""
}

// RequireAdminOrSuperAdmin allows admin and super_admin.
func (s *Server) RequireAdminOrSuperAdmin(u *models.AdminUser) (int, string) {
	if u == nil {
		return http.StatusUnauthorized, "Not logged in"
	}
	if u.Role != "super_admin" && u.Role != "admin" {
		return http.StatusForbidden, "Insufficient permissions"
	}
	return 0, ""
}

// RequireChatOperator allows every operator role.
func (s *Server) RequireChatOperator(u *models.AdminUser) (int, string) {
	if u == nil {
		return http.StatusUnauthorized, "Not logged in"
	}
	if u.Role != "super_admin" && u.Role != "admin" && u.Role != "support" {
		return http.StatusForbidden, "Insufficient permissions"
	}
	return 0, ""
}

// RequireWorkspace returns the caller's workspace id or a 400.
func (s *Server) RequireWorkspace(u *models.AdminUser) (int64, int, string) {
	if u == nil || u.WorkspaceID == nil {
		return 0, http.StatusBadRequest, "Current admin has no workspace assigned"
	}
	return *u.WorkspaceID, 0, ""
}

func (s *Server) loadAdminByID(ctx context.Context, id int64) (*models.AdminUser, error) {
	var admin models.AdminUser
	err := s.DB.QueryRowContext(ctx, `SELECT id, email, hashed_password, name, is_active, role, workspace_id, created_at FROM admin_users WHERE id = ?`, id).
		Scan(&admin.ID, &admin.Email, &admin.HashedPassword, &admin.Name, &admin.IsActive, &admin.Role, &admin.WorkspaceID, &admin.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &admin, nil
}

// ---------- Agent / session / entity loaders ----------

const agentColumns = `id, workspace_id, name, description, avatar, system_prompt, model, temperature, max_tokens,
	api_key, api_base, jina_api_key, siliconflow_api_key, provider_type, azure_endpoint, azure_deployment_name,
	azure_api_version, anthropic_version, google_project_id, google_region, provider_config, embedding_provider,
	embedding_api_base, embedding_model, embedding_batch_size, kb_setup_completed, crawl_max_depth, crawl_max_pages,
	url_fetch_interval_days, enable_auto_fetch, top_k, similarity_threshold, enable_context, rate_limit_per_minute,
	restricted_reply, last_error_code, last_error_message, last_error_at, allowed_widget_origins, persona_type,
	widget_title, widget_color, welcome_message, history_days, excluded_paths, display_mode, inline_container,
	starters, widget_cards, traffic_percentage, business_hours, away_message, ai_disclosure, prechat_mode,
	fixed_facts, fallback_mode, identity_secret, webhook_url, webhook_secret, is_active, deleted_at, purge_after,
	created_at, updated_at, kb_id`

func scanAgent(sc rowScanner) (*models.Agent, error) {
	var a models.Agent
	err := sc.Scan(
		&a.ID, &a.WorkspaceID, &a.Name, &a.Description, &a.Avatar, &a.SystemPrompt, &a.Model, &a.Temperature, &a.MaxTokens,
		&a.APIKey, &a.APIBase, &a.JinaAPIKey, &a.SiliconFlowAPIKey, &a.ProviderType, &a.AzureEndpoint, &a.AzureDeploymentName,
		&a.AzureAPIVersion, &a.AnthropicVersion, &a.GoogleProjectID, &a.GoogleRegion, &a.ProviderConfig, &a.EmbeddingProvider,
		&a.EmbeddingAPIBase, &a.EmbeddingModel, &a.EmbeddingBatchSize, &a.KBSetupCompleted, &a.CrawlMaxDepth, &a.CrawlMaxPages,
		&a.URLFetchIntervalDays, &a.EnableAutoFetch, &a.TopK, &a.SimilarityThreshold, &a.EnableContext, &a.RateLimitPerMinute,
		&a.RestrictedReply, &a.LastErrorCode, &a.LastErrorMessage, &a.LastErrorAt, &a.AllowedWidgetOrigins, &a.PersonaType,
		&a.WidgetTitle, &a.WidgetColor, &a.WelcomeMessage, &a.HistoryDays, &a.ExcludedPaths, &a.DisplayMode, &a.InlineContainer,
		&a.Starters, &a.WidgetCards, &a.TrafficPercentage, &a.BusinessHours, &a.AwayMessage, &a.AIDisclosure, &a.PrechatMode,
		&a.FixedFacts, &a.FallbackMode, &a.IdentitySecret, &a.WebhookURL, &a.WebhookSecret, &a.IsActive, &a.DeletedAt, &a.PurgeAfter,
		&a.CreatedAt, &a.UpdatedAt, &a.KBID,
	)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// LoadAgentByID loads one agent row or returns sql.ErrNoRows.
func (s *Server) LoadAgentByID(ctx context.Context, agentID string) (*models.Agent, error) {
	row := s.DB.QueryRowContext(ctx, `SELECT `+agentColumns+` FROM agents WHERE id = ?`, agentID)
	return scanAgent(row)
}

func (s *Server) loadAgentTx(ctx context.Context, tx *sql.Tx, agentID string) (*models.Agent, error) {
	row := tx.QueryRowContext(ctx, `SELECT `+agentColumns+` FROM agents WHERE id = ?`, agentID)
	return scanAgent(row)
}

// RequireAgentForAdmin enforces workspace/membership access to one agent.
func (s *Server) RequireAgentForAdmin(ctx context.Context, agentID string, u *models.AdminUser, includeDeleted bool, allowedMemberRoles []string) (*models.Agent, int, string) {
	agent, err := s.LoadAgentByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, http.StatusNotFound, fmt.Sprintf("Agent %s not found", agentID)
		}
		return nil, http.StatusInternalServerError, "Internal server error"
	}
	if !includeDeleted && agent.DeletedAt.Valid {
		return nil, http.StatusGone, "Agent is deleted"
	}
	if u == nil {
		return nil, http.StatusUnauthorized, "Not logged in"
	}
	if u.Role == "super_admin" {
		if u.WorkspaceID == nil {
			return nil, http.StatusBadRequest, "Current admin has no workspace assigned"
		}
		if *u.WorkspaceID != agent.WorkspaceID {
			return nil, http.StatusForbidden, "Agent not in your workspace"
		}
		return agent, 0, ""
	}

	var memberRole string
	err = s.DB.QueryRowContext(ctx, `SELECT role FROM agent_members WHERE agent_id = ? AND admin_user_id = ?`, agent.ID, u.ID).Scan(&memberRole)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, http.StatusForbidden, "Agent access denied"
		}
		return nil, http.StatusInternalServerError, "Internal server error"
	}
	if len(allowedMemberRoles) > 0 {
		allowed := false
		for _, role := range allowedMemberRoles {
			if role == memberRole {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, http.StatusForbidden, "Insufficient role for this agent"
		}
	}
	return agent, 0, ""
}

// RequireAgentAdmin requires an agent-admin membership (or workspace super_admin).
func (s *Server) RequireAgentAdmin(ctx context.Context, agentID string, u *models.AdminUser, includeDeleted ...bool) (*models.Agent, int, string) {
	include := len(includeDeleted) > 0 && includeDeleted[0]
	return s.RequireAgentForAdmin(ctx, agentID, u, include, []string{"admin"})
}

// RequireAgentOperator requires an admin/support membership (or workspace super_admin).
func (s *Server) RequireAgentOperator(ctx context.Context, agentID string, u *models.AdminUser, includeDeleted ...bool) (*models.Agent, int, string) {
	include := len(includeDeleted) > 0 && includeDeleted[0]
	return s.RequireAgentForAdmin(ctx, agentID, u, include, []string{"admin", "support"})
}

// RequireWorkspaceSuperForAgent requires the workspace's super_admin.
func (s *Server) RequireWorkspaceSuperForAgent(ctx context.Context, agentID string, u *models.AdminUser, includeDeleted ...bool) (*models.Agent, int, string) {
	include := len(includeDeleted) > 0 && includeDeleted[0]
	agent, err := s.LoadAgentByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, http.StatusNotFound, fmt.Sprintf("Agent %s not found", agentID)
		}
		return nil, http.StatusInternalServerError, "Internal server error"
	}
	if !include && agent.DeletedAt.Valid {
		return nil, http.StatusGone, "Agent is deleted"
	}
	if u == nil {
		return nil, http.StatusUnauthorized, "Not logged in"
	}
	if u.Role != "super_admin" {
		return nil, http.StatusForbidden, "Only workspace super admin can manage agents"
	}
	if u.WorkspaceID == nil || *u.WorkspaceID != agent.WorkspaceID {
		return nil, http.StatusForbidden, "Agent not in your workspace"
	}
	return agent, 0, ""
}

const chatSessionColumns = `id, agent_id, session_id, locale, visitor_id, visitor_ip, visitor_user_agent,
	visitor_country, visitor_region, visitor_city, status, closed_by, mode, human_replied_at,
	contact_email, contact_name, transcript_sent_at, active_procedure_id, procedure_step, topic,
	sentiment, outcome, ai_turn_count, message_count, total_tokens, created_at, updated_at`

func scanChatSession(sc rowScanner) (*models.ChatSession, error) {
	var cs models.ChatSession
	err := sc.Scan(
		&cs.ID, &cs.AgentID, &cs.SessionID, &cs.Locale, &cs.VisitorID, &cs.VisitorIP, &cs.VisitorUserAgent,
		&cs.VisitorCountry, &cs.VisitorRegion, &cs.VisitorCity, &cs.Status, &cs.ClosedBy, &cs.Mode, &cs.HumanRepliedAt,
		&cs.ContactEmail, &cs.ContactName, &cs.TranscriptSentAt, &cs.ActiveProcedureID, &cs.ProcedureStep, &cs.Topic,
		&cs.Sentiment, &cs.Outcome, &cs.AITurnCount, &cs.MessageCount, &cs.TotalTokens, &cs.CreatedAt, &cs.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &cs, nil
}

// ResolvePublicChatSession resolves the current public-facing session by its
// business session id.
func (s *Server) ResolvePublicChatSession(ctx context.Context, publicSessionID string) (*models.ChatSession, error) {
	row := s.DB.QueryRowContext(ctx, `SELECT `+chatSessionColumns+` FROM chat_sessions WHERE session_id = ?
		ORDER BY CASE WHEN status = 'closed' THEN 1 ELSE 0 END ASC, created_at DESC, id DESC LIMIT 1`, publicSessionID)
	return scanChatSession(row)
}

// ResolveAdminChatSession resolves a session by its database primary key.
func (s *Server) ResolveAdminChatSession(ctx context.Context, dbSessionID string) (*models.ChatSession, error) {
	row := s.DB.QueryRowContext(ctx, `SELECT `+chatSessionColumns+` FROM chat_sessions WHERE id = ?`, dbSessionID)
	return scanChatSession(row)
}

// LoadOperableSession resolves a session and checks the caller may act on it.
// A foreign session is hidden behind the same 404 as an unknown id.
func (s *Server) LoadOperableSession(ctx context.Context, sessionID string, u *models.AdminUser) (*models.ChatSession, int, string) {
	session, err := s.ResolveAdminChatSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, http.StatusNotFound, "Session not found"
		}
		return nil, http.StatusInternalServerError, "Internal server error"
	}
	if _, status, detail := s.RequireAgentForAdmin(ctx, session.AgentID, u, false, nil); status != 0 {
		if status == http.StatusForbidden || status == http.StatusNotFound || status == http.StatusGone {
			return nil, http.StatusNotFound, "Session not found"
		}
		return nil, status, detail
	}
	return session, 0, ""
}

const chatMessageColumns = `id, session_id, role, content, sender_type, sender_id, confidence,
	is_unanswered, rating, mode, matched_by, sources, prompt_tokens, completion_tokens, created_at`

func scanChatMessage(sc rowScanner) (*models.ChatMessage, error) {
	var m models.ChatMessage
	err := sc.Scan(
		&m.ID, &m.SessionID, &m.Role, &m.Content, &m.SenderType, &m.SenderID, &m.Confidence,
		&m.IsUnanswered, &m.Rating, &m.Mode, &m.MatchedBy, &m.Sources, &m.PromptTokens, &m.CompletionTokens, &m.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

const leadColumns = `id, agent_id, workspace_id, session_id, name, email, phone, message, source, page_url, contacted, contacted_at, updated_at, created_at`

func scanLead(sc rowScanner) (*models.Lead, error) {
	var l models.Lead
	err := sc.Scan(
		&l.ID, &l.AgentID, &l.WorkspaceID, &l.SessionID, &l.Name, &l.Email, &l.Phone, &l.Message,
		&l.Source, &l.PageURL, &l.Contacted, &l.ContactedAt, &l.UpdatedAt, &l.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &l, nil
}

const macroColumns = `id, workspace_id, name, body, created_by, created_at, updated_at`

func scanMacro(sc rowScanner) (*models.ReplyMacro, error) {
	var m models.ReplyMacro
	err := sc.Scan(&m.ID, &m.WorkspaceID, &m.Name, &m.Body, &m.CreatedBy, &m.CreatedAt, &m.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

const kbColumns = `id, tenant_id, workspace_id, name, embedding_provider, embedding_api_key,
	embedding_batch_size, embedding_dimension, embedding_model, embedding_base_url, vector_backend,
	qdrant_collection, is_locked, chunk_size, chunk_overlap, status, error_message, created_at`

func scanKB(sc rowScanner) (*models.KnowledgeBase, error) {
	var kb models.KnowledgeBase
	err := sc.Scan(
		&kb.ID, &kb.TenantID, &kb.WorkspaceID, &kb.Name, &kb.EmbeddingProvider, &kb.EmbeddingAPIKey,
		&kb.EmbeddingBatchSize, &kb.EmbeddingDimension, &kb.EmbeddingModel, &kb.EmbeddingBaseURL, &kb.VectorBackend,
		&kb.QdrantCollection, &kb.IsLocked, &kb.ChunkSize, &kb.ChunkOverlap, &kb.Status, &kb.ErrorMessage, &kb.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &kb, nil
}

const procedureColumns = `id, agent_id, name, steps, enabled, created_at, updated_at`

func scanProcedure(sc rowScanner) (*models.Procedure, error) {
	var p models.Procedure
	err := sc.Scan(&p.ID, &p.AgentID, &p.Name, &p.Steps, &p.Enabled, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

const quotaColumns = `id, workspace_id, max_agents, max_urls, max_qa_items, max_total_text_mb, used_urls, used_qa_items, used_total_text_mb, created_at, updated_at`

func scanQuota(sc rowScanner) (*models.WorkspaceQuota, error) {
	var q models.WorkspaceQuota
	err := sc.Scan(&q.ID, &q.WorkspaceID, &q.MaxAgents, &q.MaxURLs, &q.MaxQAItems, &q.MaxTotalTextMB,
		&q.UsedURLs, &q.UsedQAItems, &q.UsedTotalTextMB, &q.CreatedAt, &q.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &q, nil
}

func (s *Server) loadQuota(ctx context.Context, workspaceID int64) (*models.WorkspaceQuota, error) {
	row := s.DB.QueryRowContext(ctx, `SELECT `+quotaColumns+` FROM workspace_quotas WHERE workspace_id = ?`, workspaceID)
	quota, err := scanQuota(row)
	if err == nil {
		return quota, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	now := formatDBTime(time.Now().UTC())
	_, err = s.DB.ExecContext(ctx, `INSERT INTO workspace_quotas (workspace_id, created_at) VALUES (?, ?)`, workspaceID, now)
	if err != nil {
		return nil, err
	}
	row = s.DB.QueryRowContext(ctx, `SELECT `+quotaColumns+` FROM workspace_quotas WHERE workspace_id = ?`, workspaceID)
	return scanQuota(row)
}

// VisibleAgentIDs returns the agents a chat operator can act on. With
// activeOnly only live, non-deleted agents are returned.
func (s *Server) VisibleAgentIDs(ctx context.Context, u *models.AdminUser, activeOnly bool) ([]string, int, string) {
	if u == nil {
		return nil, http.StatusUnauthorized, "Not logged in"
	}
	if u.Role == "super_admin" {
		workspaceID, status, detail := s.RequireWorkspace(u)
		if status != 0 {
			return nil, status, detail
		}
		query := `SELECT id FROM agents WHERE workspace_id = ?`
		if activeOnly {
			query += ` AND is_active = 1 AND deleted_at IS NULL`
		}
		rows, err := s.DB.QueryContext(ctx, query, workspaceID)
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

	query := `SELECT DISTINCT am.agent_id FROM agent_members am`
	args := []any{u.ID}
	if activeOnly {
		query += ` JOIN agents a ON a.id = am.agent_id WHERE am.admin_user_id = ? AND a.is_active = 1 AND a.deleted_at IS NULL`
	} else {
		query += ` WHERE am.admin_user_id = ?`
	}
	rows, err := s.DB.QueryContext(ctx, query, args...)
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

// ---------- Agent config building ----------

func (s *Server) GetAgentPlaintextAPIKey(agent *models.Agent) string {
	if agent == nil {
		return ""
	}
	if agent.APIKey != nil {
		value := s.decryptStored(*agent.APIKey)
		if value != "" {
			return value
		}
	}
	if s.Cfg != nil && agent.ID == s.Cfg.DefaultAgentID {
		return s.Cfg.DeepSeekAPIKey
	}
	return ""
}

func (s *Server) decryptStored(stored string) string {
	if stored == "" {
		return ""
	}
	if s.Enc == nil {
		if crypto.IsEncrypted(stored) {
			return strings.TrimPrefix(stored, crypto.EncryptionMarker)
		}
		return stored
	}
	value, err := s.Enc.Decrypt(stored)
	if err != nil {
		return ""
	}
	return value
}

func (s *Server) encryptSecret(plain string) string {
	if plain == "" {
		return plain
	}
	if s.Enc == nil {
		return plain
	}
	return s.Enc.Encrypt(plain)
}

func parseStringSliceColumn(raw *string) []string {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return []string{}
	}
	var values []string
	if err := json.Unmarshal([]byte(*raw), &values); err != nil {
		return []string{}
	}
	if values == nil {
		return []string{}
	}
	return values
}

func parseMapColumn(raw *string) map[string]any {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil
	}
	var values map[string]any
	if err := json.Unmarshal([]byte(*raw), &values); err != nil {
		return nil
	}
	return values
}

func parseMapSliceColumn(raw *string) []map[string]any {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return []map[string]any{}
	}
	var values []map[string]any
	if err := json.Unmarshal([]byte(*raw), &values); err != nil {
		return []map[string]any{}
	}
	if values == nil {
		return []map[string]any{}
	}
	return values
}

func normalizeFallbackMode(value string) string {
	candidate := strings.ToLower(strings.TrimSpace(value))
	if candidate == "keyword" {
		return "keyword"
	}
	return "off"
}

func pointerOrNil(value string) *string {
	if value == "" {
		return nil
	}
	v := value
	return &v
}

// BuildAgentConfig serialises an agent row into the wire AgentConfig shape.
func (s *Server) BuildAgentConfig(agent *models.Agent, kbName, kbStatus *string) models.AgentConfig {
	if agent == nil {
		return models.AgentConfig{}
	}
	plainKey := s.GetAgentPlaintextAPIKey(agent)
	masked := ""
	if plainKey != "" {
		masked = crypto.MaskAPIKey(plainKey)
	}
	var apiKeyMasked *string
	if masked != "" {
		v := masked
		apiKeyMasked = &v
	}

	workspaceID := agent.WorkspaceID
	persona := agent.PersonaType
	var personaPtr *string
	if persona != "" {
		p := persona
		personaPtr = &p
	}

	prechat := agent.PrechatMode
	if prechat == "" {
		prechat = "off"
	}
	displayMode := agent.DisplayMode
	if displayMode == "" {
		displayMode = "bubble"
	}
	fallback := normalizeFallbackMode(agent.FallbackMode)
	fallbackPtr := &fallback

	deleted := agent.DeletedAt.Valid
	effectiveActive := agent.IsActive && !deleted
	status := "inactive"
	if deleted {
		status = "deleted"
	} else if agent.IsActive {
		status = "active"
	}

	var lastErrorAt *string
	if agent.LastErrorAt.Valid && !agent.LastErrorAt.Time.IsZero() {
		v := agent.LastErrorAt.Time.UTC().Format(time.RFC3339Nano)
		lastErrorAt = &v
	}

	webhookSecretSet := agent.WebhookSecret != nil && s.decryptStored(*agent.WebhookSecret) != ""

	cfg := models.AgentConfig{
		ID:                   agent.ID,
		WorkspaceID:          &workspaceID,
		Name:                 agent.Name,
		Description:          agent.Description,
		Avatar:               agent.Avatar,
		SystemPrompt:         agent.SystemPrompt,
		Model:                agent.Model,
		Temperature:          agent.Temperature,
		MaxTokens:            models.DefaultAgentMaxTokens,
		APIKeySet:            plainKey != "",
		APIKeyMasked:         apiKeyMasked,
		APIBase:              agent.APIBase,
		ProviderType:         agent.ProviderType,
		AzureEndpoint:        agent.AzureEndpoint,
		AzureDeploymentName:  agent.AzureDeploymentName,
		AzureAPIVersion:      agent.AzureAPIVersion,
		AnthropicVersion:     agent.AnthropicVersion,
		GoogleProjectID:      agent.GoogleProjectID,
		GoogleRegion:         agent.GoogleRegion,
		ProviderConfig:       parseMapColumn(agent.ProviderConfig),
		ConfigurationError:   nil,
		CrawlMaxDepth:        agent.CrawlMaxDepth,
		CrawlMaxPages:        agent.CrawlMaxPages,
		TopK:                 agent.TopK,
		SimilarityThreshold:  agent.SimilarityThreshold,
		EnableContext:        agent.EnableContext,
		EnableAutoFetch:      agent.EnableAutoFetch,
		URLFetchIntervalDays: agent.URLFetchIntervalDays,
		RateLimitPerMinute:   agent.RateLimitPerMinute,
		RestrictedReply:      agent.RestrictedReply,
		LastErrorCode:        agent.LastErrorCode,
		LastErrorMessage:     agent.LastErrorMessage,
		LastErrorAt:          lastErrorAt,
		PersonaType:          personaPtr,
		WidgetTitle:          agent.WidgetTitle,
		WidgetColor:          agent.WidgetColor,
		AllowedWidgetOrigins: parseStringSliceColumn(agent.AllowedWidgetOrigins),
		WelcomeMessage:       agent.WelcomeMessage,
		HistoryDays:          agent.HistoryDays,
		IsActive:             effectiveActive,
		DeletedAt:            agent.DeletedAt,
		PurgeAfter:           agent.PurgeAfter,
		Status:               &status,
		CreatedAt:            agent.CreatedAt,
		UpdatedAt:            agent.UpdatedAt,
		KBID:                 agent.KBID,
		KBName:               kbName,
		KBStatus:             kbStatus,
		FixedFacts:           agent.FixedFacts,
		BusinessHours:        chat.ConfigPayload(agent),
		AwayMessage:          chat.AwayMessage(agent),
		AIDisclosure:         agent.AIDisclosure,
		PrechatMode:          prechat,
		FallbackMode:         fallbackPtr,
		ExcludedPaths:        parseStringSliceColumn(agent.ExcludedPaths),
		DisplayMode:          displayMode,
		InlineContainer:      agent.InlineContainer,
		Starters:             parseMapSliceColumn(agent.Starters),
		WidgetCards:          parseMapSliceColumn(agent.WidgetCards),
		TrafficPercentage:    agent.TrafficPercentage,
		WebhookURL:           agent.WebhookURL,
		WebhookSecretSet:     webhookSecretSet,
		IdentitySecretSet:    chat.IdentityRequired(agent, s.Enc),
	}
	return cfg
}

// BuildAgentConfigWithStats adds live counters and bound-KB details.
func (s *Server) BuildAgentConfigWithStats(ctx context.Context, agent *models.Agent) (models.AgentConfig, error) {
	if agent == nil {
		return models.AgentConfig{}, errors.New("nil agent")
	}
	var kbName, kbStatus *string
	if agent.KBID != nil && *agent.KBID != "" {
		var name, status string
		err := s.DB.QueryRowContext(ctx, `SELECT name, status FROM knowledge_bases WHERE id = ?`, *agent.KBID).Scan(&name, &status)
		if err == nil {
			kbName = &name
			kbStatus = &status
		} else if !errors.Is(err, sql.ErrNoRows) {
			return models.AgentConfig{}, err
		}
	}
	cfg := s.BuildAgentConfig(agent, kbName, kbStatus)

	urlCount := 0
	fileCount := 0
	if agent.KBID != nil && *agent.KBID != "" {
		_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM url_sources WHERE kb_id = ?`, *agent.KBID).Scan(&urlCount)
		_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM kb_documents WHERE kb_id = ? AND filename NOT LIKE 'url\_%' ESCAPE '\'`, *agent.KBID).Scan(&fileCount)
	}
	activeSessions := 0
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_sessions WHERE agent_id = ? AND status != 'closed'`, agent.ID).Scan(&activeSessions)
	visitorCount := 0
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(DISTINCT visitor_id) FROM chat_sessions WHERE agent_id = ? AND visitor_id IS NOT NULL AND visitor_id != ''`, agent.ID).Scan(&visitorCount)
	cfg.URLCount = urlCount
	cfg.FileCount = fileCount
	cfg.ActiveSessionCount = activeSessions
	cfg.VisitorCount = visitorCount
	return cfg, nil
}

// ---------- Origin / signed identity enforcement ----------

func normalizeOrigin(raw string) (string, bool) {
	value, err := models.NormalizeWidgetOrigin(raw)
	if err != nil {
		return "", false
	}
	return value, true
}

func requestOrigin(r *http.Request) (string, bool) {
	if r == nil {
		return "", false
	}
	if origin := r.Header.Get("Origin"); strings.TrimSpace(origin) != "" {
		if normalized, ok := normalizeOrigin(origin); ok {
			return normalized, true
		}
	}
	if referer := r.Header.Get("Referer"); strings.TrimSpace(referer) != "" {
		if normalized, ok := normalizeOrigin(referer); ok {
			return normalized, true
		}
	}
	return "", false
}

// EnforceWidgetOriginWhitelist checks the request origin against the agent's
// configured whitelist. Admin/super_admin actors bypass the check.
func (s *Server) EnforceWidgetOriginWhitelist(agent *models.Agent, r *http.Request, admin *models.AdminUser) (int, string) {
	if admin != nil && (admin.Role == "super_admin" || admin.Role == "admin") {
		return 0, ""
	}
	configured := []string{}
	if agent != nil {
		configured = parseStringSliceColumn(agent.AllowedWidgetOrigins)
	}
	allowed := map[string]bool{}
	for _, origin := range configured {
		if strings.TrimSpace(origin) != "" {
			allowed[origin] = true
		}
	}
	if len(allowed) == 0 {
		return 0, ""
	}
	if origin, ok := requestOrigin(r); ok && allowed[origin] {
		return 0, ""
	}
	return http.StatusForbidden, "Widget origin not allowed"
}

// EnforceSignedVisitorIdentity rejects a visitor id that does not match the
// agent's configured HMAC secret.
func (s *Server) EnforceSignedVisitorIdentity(agent *models.Agent, visitorID string) (int, string) {
	if chat.VerifyVisitorIdentity(agent, s.Enc, visitorID) {
		return 0, ""
	}
	return http.StatusForbidden, chat.IdentityMismatch
}

// ResolvePublicOrigin derives the public base URL using the single shared rule.
func (s *Server) ResolvePublicOrigin(r *http.Request) string {
	explicit := ""
	if s.Cfg != nil {
		explicit = strings.TrimSpace(s.Cfg.PublicBaseURL)
	}
	explicit = strings.TrimRight(explicit, "/")
	if explicit != "" {
		if !strings.Contains(explicit, "://") {
			explicit = "https://" + explicit
		}
		return explicit
	}
	host := ""
	if r != nil {
		host = strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
		if host == "" {
			host = strings.TrimSpace(r.Header.Get("Host"))
		}
	}
	if host == "" {
		host = "localhost:8000"
	}
	scheme := ""
	if r != nil {
		scheme = strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
		if scheme == "" {
			if r.TLS != nil {
				scheme = "https"
			} else {
				scheme = "http"
			}
		}
	} else {
		scheme = "http"
	}
	return scheme + "://" + host
}

// PublishWSMessage fan-outs one WebSocket message unless running in test mode.
func (s *Server) PublishWSMessage(payload map[string]any) {
	if s == nil || s.Hub == nil || (s.Cfg != nil && s.Cfg.IsTestMode()) {
		return
	}
	s.Hub.Publish(payload)
}

// ClientIP returns the trusted-proxy-aware client address.
func (s *Server) ClientIP(r *http.Request) string {
	if s == nil {
		return middleware.ClientIP(r, nil)
	}
	return middleware.ClientIP(r, s.TrustedProxies)
}

// ---------- small shared utilities ----------

func formatDBTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04:05.999999")
}

func timeArg(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return formatDBTime(t)
}

func nullTimeArg(nt models.NullFlexTime) any {
	if !nt.Valid || nt.Time.IsZero() {
		return nil
	}
	return formatDBTime(nt.Time)
}

func flexTimeAny(ft models.FlexTime) any {
	if ft.IsZero() {
		return nil
	}
	return ft.Time.UTC()
}

func nullFlexAny(nt models.NullFlexTime) any {
	if !nt.Valid || nt.Time.IsZero() {
		return nil
	}
	return nt.Time.UTC()
}

func nullableStringArg(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableInt64Arg(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableFloatArg(value *float64) any {
	if value == nil {
		return nil
	}
	return *value
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func parseBoolQuery(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "yes", "on":
		return true, nil
	case "false", "0", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", raw)
	}
}

func parseQueryInt(r *http.Request, key string, fallback int, min, max *int) (int, int, string) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return fallback, 0, ""
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, http.StatusUnprocessableEntity, fmt.Sprintf("Input should be a valid integer for %s", key)
	}
	if min != nil && value < *min {
		return 0, http.StatusUnprocessableEntity, fmt.Sprintf("Input should be greater than or equal to %d for %s", *min, key)
	}
	if max != nil && value > *max {
		return 0, http.StatusUnprocessableEntity, fmt.Sprintf("Input should be less than or equal to %d for %s", *max, key)
	}
	return value, 0, ""
}

func (s *Server) callExampleSeed(ctx context.Context, workspaceID *int64) {
	if s.Hooks.OnExampleSeed == nil || workspaceID == nil {
		return
	}
	func() {
		defer func() { _ = recover() }()
		s.Hooks.OnExampleSeed(ctx, *workspaceID)
	}()
}
