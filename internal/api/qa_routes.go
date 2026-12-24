package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/haoyiyin/basjoo/internal/chat"
	"github.com/haoyiyin/basjoo/internal/kb"
	"github.com/haoyiyin/basjoo/internal/models"
)

type qaHandlers struct {
	s    *Server
	deps KBDeps
}

func (h *qaHandlers) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/knowledge-bases/{kb_id}/qa-items", h.qaListItems)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/qa-items", h.qaCreateItem)
	mux.HandleFunc("PUT /api/v1/knowledge-bases/{kb_id}/qa-items/{qa_id}", h.qaUpdateItem)
	mux.HandleFunc("DELETE /api/v1/knowledge-bases/{kb_id}/qa-items/{qa_id}", h.qaDeleteItem)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/qa-items:match", h.qaMatchItems)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/qa-items:import", h.qaImportItems)
	mux.HandleFunc("POST /api/v1/admin/sessions/{session_id}/revise-answer", h.qaReviseAnswer)
	mux.HandleFunc("POST /api/v1/admin/qa/from-message/{message_id}", h.qaFromMessage)
}

const qaItemSelectColumns = `id, kb_id, question, answer, enabled, hits, last_hit_at,
	keywords, source, source_message_id, embedding_hash, created_at, updated_at`

func qaScanItem(sc rowScanner) (*models.QaItem, error) {
	var item models.QaItem
	var keywords, source, embeddingHash sql.NullString
	var sourceMessageID sql.NullInt64
	err := sc.Scan(
		&item.ID, &item.KBID, &item.Question, &item.Answer, &item.Enabled,
		&item.Hits, &item.LastHitAt, &keywords, &source,
		&sourceMessageID, &embeddingHash, &item.CreatedAt, &item.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if keywords.Valid {
		v := keywords.String
		item.Keywords = &v
	}
	if source.Valid {
		item.Source = source.String
	} else {
		item.Source = "manual"
	}
	if sourceMessageID.Valid {
		v := sourceMessageID.Int64
		item.SourceMessageID = &v
	}
	if embeddingHash.Valid {
		v := embeddingHash.String
		item.EmbeddingHash = &v
	}
	return &item, nil
}

func qaParseKeywords(raw *string) []string {
	if raw == nil {
		return []string{}
	}
	text := strings.TrimSpace(*raw)
	if text == "" || text == "null" {
		return []string{}
	}
	var values []string
	if err := json.Unmarshal([]byte(text), &values); err != nil {
		return []string{}
	}
	if values == nil {
		return []string{}
	}
	return values
}

func qaItemPayload(item *models.QaItem) models.QaItemPayload {
	if item == nil {
		return models.QaItemPayload{Keywords: []string{}}
	}
	payload := models.QaItemPayload{
		ID:              item.ID,
		KBID:            item.KBID,
		Question:        item.Question,
		Answer:          item.Answer,
		Enabled:         item.Enabled,
		Hits:            item.Hits,
		LastHitAt:       item.LastHitAt,
		Source:          item.Source,
		SourceMessageID: item.SourceMessageID,
		Keywords:        qaParseKeywords(item.Keywords),
		UpdatedAt:       item.UpdatedAt,
	}
	if !item.CreatedAt.IsZero() {
		payload.CreatedAt = models.NullFlexTime{Time: item.CreatedAt.Time, Valid: true}
	}
	return payload
}

func qaKeywordsJSONValue(values []string) any {
	if len(values) == 0 {
		return nil
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil
	}
	return string(encoded)
}

func qaLoadItem(ctx context.Context, db *sql.DB, kbID, qaID string) (*models.QaItem, error) {
	row := db.QueryRowContext(ctx,
		`SELECT `+qaItemSelectColumns+` FROM qa_items WHERE id = ? AND kb_id = ?`,
		qaID, kbID,
	)
	return qaScanItem(row)
}

func qaFindByQuestion(ctx context.Context, db *sql.DB, kbID, question string) (*models.QaItem, error) {
	row := db.QueryRowContext(ctx,
		`SELECT `+qaItemSelectColumns+` FROM qa_items WHERE kb_id = ? AND question = ? LIMIT 1`,
		kbID, question,
	)
	return qaScanItem(row)
}

func qaRequireCurrentAdmin(s *Server, w http.ResponseWriter, r *http.Request) (*models.AdminUser, bool) {
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return nil, false
	}
	return admin, true
}

func qaRequireWorkspaceUser(s *Server, w http.ResponseWriter, r *http.Request) (*models.AdminUser, int64, bool) {
	admin, ok := qaRequireCurrentAdmin(s, w, r)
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

func qaLoadWorkspaceKB(h *qaHandlers, w http.ResponseWriter, r *http.Request, kbID string, workspaceID int64) (*models.KnowledgeBase, bool) {
	row, err := h.deps.KB.GetKnowledgeBase(r.Context(), kbID, workspaceID)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return nil, false
	}
	if row == nil {
		h.s.WriteError(w, http.StatusNotFound, "Knowledge base not found")
		return nil, false
	}
	return row, true
}

func qaSyncBestEffort(h *qaHandlers, ctx context.Context, item *models.QaItem) {
	if h == nil || h.deps.QA == nil || item == nil {
		return
	}
	if err := h.deps.QA.SyncItem(ctx, item); err != nil {
		log.Printf("Q&A indexing skipped for item %s: %v", item.ID, err)
	}
}

func qaCreateOrUpdatePair(
	h *qaHandlers,
	ctx context.Context,
	kbRow *models.KnowledgeBase,
	question string,
	answer string,
	keywords *[]string,
	source string,
	sourceMessageID *int64,
) (*models.QaItem, bool, error) {
	db := h.s.DB
	existing, err := qaFindByQuestion(ctx, db, kbRow.ID, question)
	if err == nil && existing != nil {
		nowText := formatDBTime(time.Now().UTC())
		sets := []string{"answer = ?", "enabled = 1", "source = ?", "updated_at = ?"}
		args := []any{answer, source, nowText}
		if keywords != nil {
			sets = append(sets, "keywords = ?")
			args = append(args, qaKeywordsJSONValue(*keywords))
		}
		if sourceMessageID != nil {
			sets = append(sets, "source_message_id = ?")
			args = append(args, *sourceMessageID)
		}
		args = append(args, existing.ID)
		if _, err := db.ExecContext(ctx,
			`UPDATE qa_items SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...,
		); err != nil {
			return nil, false, err
		}
		updated, err := qaLoadItem(ctx, db, kbRow.ID, existing.ID)
		if err != nil {
			return nil, false, err
		}
		return updated, true, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	if h.deps.QA != nil {
		reached, err := h.deps.QA.MaxItemsReached(ctx, kbRow.WorkspaceID)
		if err != nil {
			return nil, false, err
		}
		if reached {
			return nil, false, kb.NewStatusError(http.StatusConflict, "Q&A item limit reached")
		}
	}
	id := uuid.NewString()
	nowText := formatDBTime(time.Now().UTC())
	var keywordValue any
	if keywords != nil {
		keywordValue = qaKeywordsJSONValue(*keywords)
	}
	var messageValue any
	if sourceMessageID != nil {
		messageValue = *sourceMessageID
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO qa_items (id, kb_id, question, answer, enabled, hits, keywords, source, source_message_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 1, 0, ?, ?, ?, ?, ?)`,
		id, kbRow.ID, question, answer, keywordValue, source, messageValue, nowText, nowText,
	); err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "UNIQUE") {
			return nil, false, kb.NewStatusError(http.StatusConflict, "Q&A item already exists")
		}
		return nil, false, err
	}
	item, err := qaLoadItem(ctx, db, kbRow.ID, id)
	if err != nil {
		return nil, false, err
	}
	return item, false, nil
}

func qaAgentBoundKB(h *qaHandlers, ctx context.Context, agent *models.Agent) (*models.KnowledgeBase, error) {
	if agent == nil || agent.KBID == nil || strings.TrimSpace(*agent.KBID) == "" {
		return nil, kb.NewStatusError(http.StatusConflict, "Agent has no knowledge base bound. Bind one first.")
	}
	row, err := h.deps.KB.GetKnowledgeBaseByID(ctx, *agent.KBID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, kb.NewStatusError(http.StatusConflict, "Agent has no knowledge base bound. Bind one first.")
	}
	return row, nil
}

func qaValidateNonBlank(s *Server, w http.ResponseWriter, field, raw string) (string, bool) {
	if raw == "" {
		s.writeBodyFieldError(w, field, "String should have at least 1 character")
		return "", false
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		s.writeBodyFieldError(w, field, "must not be blank")
		return "", false
	}
	return trimmed, true
}

func qaValidateKeywords(s *Server, w http.ResponseWriter, raw []string) ([]string, bool) {
	normalized, err := chat.NormalizeKeywordList(raw)
	if err != nil {
		s.WriteError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	if normalized == nil {
		normalized = []string{}
	}
	return normalized, true
}

func qaValidateQuestionLength(s *Server, w http.ResponseWriter, question string) bool {
	if utf8.RuneCountInString(question) < models.UnansweredMinQuestionChars {
		s.WriteError(w, http.StatusBadRequest, fmt.Sprintf("Question must be at least %d characters", models.UnansweredMinQuestionChars))
		return false
	}
	return true
}

func (h *qaHandlers) qaListItems(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireWorkspaceAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := qaLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	skip, ok := kbParseOptionalIntQuery(w, h.s, r, "skip", 0, nil, nil)
	if !ok {
		return
	}
	limit, ok := kbParseOptionalIntQuery(w, h.s, r, "limit", 100, nil, nil)
	if !ok {
		return
	}
	if skip < 0 {
		skip = 0
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 500 {
		limit = 500
	}
	var total int
	if err := h.s.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM qa_items WHERE kb_id = ?`, kbID).Scan(&total); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	rows, err := h.s.DB.QueryContext(r.Context(),
		`SELECT `+qaItemSelectColumns+` FROM qa_items WHERE kb_id = ? ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`,
		kbID, limit, skip,
	)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	defer rows.Close()
	items := make([]models.QaItemPayload, 0)
	for rows.Next() {
		item, err := qaScanItem(rows)
		if err != nil {
			kbWriteErr(h.s, w, err)
			return
		}
		items = append(items, qaItemPayload(item))
	}
	if err := rows.Err(); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, &models.QaItemListResponse{Items: items, Total: total})
}

func (h *qaHandlers) qaCreateItem(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := qaRequireWorkspaceUser(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	kbRow, ok := qaLoadWorkspaceKB(h, w, r, kbID, workspaceID)
	if !ok {
		return
	}
	var req models.QaItemCreateRequest
	if err := h.s.DecodeJSON(r, &req); err != nil {
		h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	question, ok := qaValidateNonBlank(h.s, w, "question", req.Question)
	if !ok {
		return
	}
	answer, ok := qaValidateNonBlank(h.s, w, "answer", req.Answer)
	if !ok {
		return
	}
	if !qaValidateQuestionLength(h.s, w, question) {
		return
	}
	keywords, ok := qaValidateKeywords(h.s, w, req.Keywords)
	if !ok {
		return
	}
	if _, err := qaFindByQuestion(r.Context(), h.s.DB, kbRow.ID, question); err == nil {
		h.s.WriteError(w, http.StatusConflict, "Q&A item already exists")
		return
	} else if !errors.Is(err, sql.ErrNoRows) {
		kbWriteErr(h.s, w, err)
		return
	}
	item, _, err := qaCreateOrUpdatePair(h, r.Context(), kbRow, question, answer, &keywords, "manual", nil)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	qaSyncBestEffort(h, r.Context(), item)
	payload := qaItemPayload(item)
	h.s.WriteJSON(w, http.StatusCreated, &payload)
}

type qaUpdateRequest struct {
	Question *string   `json:"question"`
	Answer   *string   `json:"answer"`
	Enabled  *bool     `json:"enabled"`
	Keywords *[]string `json:"keywords"`
}

func (h *qaHandlers) qaUpdateItem(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := qaRequireWorkspaceUser(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	qaID := r.PathValue("qa_id")
	if _, ok := qaLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	item, err := qaLoadItem(r.Context(), h.s.DB, kbID, qaID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.s.WriteError(w, http.StatusNotFound, "Q&A item not found")
			return
		}
		kbWriteErr(h.s, w, err)
		return
	}
	var req qaUpdateRequest
	if err := h.s.DecodeJSON(r, &req); err != nil {
		h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	var newQuestion *string
	if req.Question != nil {
		value, ok := qaValidateNonBlank(h.s, w, "question", *req.Question)
		if !ok {
			return
		}
		var clashID string
		err := h.s.DB.QueryRowContext(r.Context(),
			`SELECT id FROM qa_items WHERE kb_id = ? AND question = ? AND id != ? LIMIT 1`,
			kbID, value, item.ID,
		).Scan(&clashID)
		if err == nil {
			h.s.WriteError(w, http.StatusConflict, "Q&A item already exists")
			return
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			kbWriteErr(h.s, w, err)
			return
		}
		newQuestion = &value
	}
	var newAnswer *string
	if req.Answer != nil {
		value, ok := qaValidateNonBlank(h.s, w, "answer", *req.Answer)
		if !ok {
			return
		}
		newAnswer = &value
	}
	var newKeywords []string
	keywordsProvided := false
	if req.Keywords != nil {
		normalized, ok := qaValidateKeywords(h.s, w, *req.Keywords)
		if !ok {
			return
		}
		newKeywords = normalized
		keywordsProvided = true
	}
	sets := make([]string, 0, 5)
	args := make([]any, 0, 6)
	if newQuestion != nil {
		sets = append(sets, "question = ?")
		args = append(args, *newQuestion)
	}
	if newAnswer != nil {
		sets = append(sets, "answer = ?")
		args = append(args, *newAnswer)
	}
	if req.Enabled != nil {
		sets = append(sets, "enabled = ?")
		args = append(args, *req.Enabled)
	}
	if keywordsProvided {
		sets = append(sets, "keywords = ?")
		args = append(args, qaKeywordsJSONValue(newKeywords))
	}
	if len(sets) > 0 {
		sets = append(sets, "updated_at = ?")
		args = append(args, formatDBTime(time.Now().UTC()))
		args = append(args, item.ID)
		if _, err := h.s.DB.ExecContext(r.Context(),
			`UPDATE qa_items SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...,
		); err != nil {
			kbWriteErr(h.s, w, err)
			return
		}
		item, err = qaLoadItem(r.Context(), h.s.DB, kbID, qaID)
		if err != nil {
			kbWriteErr(h.s, w, err)
			return
		}
	}
	qaSyncBestEffort(h, r.Context(), item)
	payload := qaItemPayload(item)
	h.s.WriteJSON(w, http.StatusOK, &payload)
}

func (h *qaHandlers) qaDeleteItem(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := qaRequireWorkspaceUser(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	qaID := r.PathValue("qa_id")
	if _, ok := qaLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	item, err := qaLoadItem(r.Context(), h.s.DB, kbID, qaID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.s.WriteError(w, http.StatusNotFound, "Q&A item not found")
			return
		}
		kbWriteErr(h.s, w, err)
		return
	}
	if h.deps.QA != nil {
		_ = h.deps.QA.DeleteItem(r.Context(), item)
	}
	if _, err := h.s.DB.ExecContext(r.Context(), `DELETE FROM qa_items WHERE id = ? AND kb_id = ?`, item.ID, kbID); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": item.ID})
}

func (h *qaHandlers) qaMatchItems(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireWorkspaceAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := qaLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	var req models.QaMatchRequest
	if err := h.s.DecodeJSON(r, &req); err != nil {
		h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	if req.Message == "" {
		h.s.writeBodyFieldError(w, "message", "String should have at least 1 character")
		return
	}
	hit, err := chat.MatchForKB(r.Context(), h.s.DB, kbID, req.Message)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	if hit == nil {
		h.s.WriteJSON(w, http.StatusOK, &models.QaMatchResponse{
			Matched:         nil,
			Score:           nil,
			MatchedKeywords: []string{},
		})
		return
	}
	item, err := qaLoadItem(r.Context(), h.s.DB, kbID, hit.QaID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.s.WriteJSON(w, http.StatusOK, &models.QaMatchResponse{
				Matched:         nil,
				Score:           nil,
				MatchedKeywords: []string{},
			})
			return
		}
		kbWriteErr(h.s, w, err)
		return
	}
	payload := qaItemPayload(item)
	score := hit.Score
	matchedKeywords := hit.Matched
	if matchedKeywords == nil {
		matchedKeywords = []string{}
	}
	h.s.WriteJSON(w, http.StatusOK, &models.QaMatchResponse{
		Matched:         &payload,
		Score:           &score,
		MatchedKeywords: matchedKeywords,
	})
}

func (h *qaHandlers) qaImportItems(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := qaRequireWorkspaceUser(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	kbRow, ok := qaLoadWorkspaceKB(h, w, r, kbID, workspaceID)
	if !ok {
		return
	}
	var req models.QaImportRequest
	if err := h.s.DecodeJSON(r, &req); err != nil {
		h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	created := 0
	skipped := 0
	for _, pair := range req.Items {
		question := strings.TrimSpace(pair.Question)
		answer := strings.TrimSpace(pair.Answer)
		if question == "" || answer == "" {
			skipped++
			continue
		}
		item, replaced, err := qaCreateOrUpdatePair(h, r.Context(), kbRow, question, answer, nil, "manual", nil)
		if err != nil {
			var statusErr *kb.StatusError
			if errors.As(err, &statusErr) {
				// Quota reached or a unique race on this row: skip it and keep
				// the rows already written.
				skipped++
				continue
			}
			kbWriteErr(h.s, w, err)
			return
		}
		if replaced {
			skipped++
		} else {
			created++
		}
		qaSyncBestEffort(h, r.Context(), item)
	}
	h.s.WriteJSON(w, http.StatusOK, &models.QaImportResponse{Created: created, Skipped: skipped})
}

func (h *qaHandlers) qaReviseAnswer(w http.ResponseWriter, r *http.Request) {
	admin, ok := qaRequireCurrentAdmin(h.s, w, r)
	if !ok {
		return
	}
	sessionID := r.PathValue("session_id")
	var req models.ReviseAnswerRequest
	if err := h.s.DecodeJSON(r, &req); err != nil {
		h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	answer, ok := qaValidateNonBlank(h.s, w, "answer", req.Answer)
	if !ok {
		return
	}
	session, status, detail := h.s.LoadOperableSession(r.Context(), sessionID, admin)
	if status != 0 {
		h.s.WriteError(w, status, detail)
		return
	}
	agent, err := h.s.LoadAgentByID(r.Context(), session.AgentID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.s.WriteError(w, http.StatusNotFound, "Session not found")
			return
		}
		kbWriteErr(h.s, w, err)
		return
	}
	kbRow, err := qaAgentBoundKB(h, r.Context(), agent)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	lastUser, err := scanChatMessage(h.s.DB.QueryRowContext(r.Context(),
		`SELECT `+chatMessageColumns+` FROM chat_messages
		 WHERE session_id = ? AND role = 'user'
		 ORDER BY created_at DESC, id DESC LIMIT 1`, session.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.s.WriteError(w, http.StatusBadRequest, "Session has no user message to revise")
			return
		}
		kbWriteErr(h.s, w, err)
		return
	}
	question := strings.TrimSpace(lastUser.Content)
	if !qaValidateQuestionLength(h.s, w, question) {
		return
	}
	messageID := lastUser.ID
	item, replaced, err := qaCreateOrUpdatePair(h, r.Context(), kbRow, question, answer, nil, "revise", &messageID)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	qaSyncBestEffort(h, r.Context(), item)
	h.s.WriteJSON(w, http.StatusOK, &models.ReviseAnswerResponse{
		QAItem:   qaItemPayload(item),
		Replaced: replaced,
	})
}

func (h *qaHandlers) qaFromMessage(w http.ResponseWriter, r *http.Request) {
	admin, ok := qaRequireCurrentAdmin(h.s, w, r)
	if !ok {
		return
	}
	rawMessageID := r.PathValue("message_id")
	messageID, err := strconv.ParseInt(rawMessageID, 10, 64)
	if err != nil {
		h.s.WriteFieldValidationError(w, []string{"path", "message_id"}, "Input should be a valid integer")
		return
	}
	message, err := scanChatMessage(h.s.DB.QueryRowContext(r.Context(),
		`SELECT `+chatMessageColumns+` FROM chat_messages WHERE id = ?`, messageID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.s.WriteError(w, http.StatusNotFound, "Message not found")
			return
		}
		kbWriteErr(h.s, w, err)
		return
	}
	if message.Role != "assistant" {
		h.s.WriteError(w, http.StatusBadRequest, "Only an assistant message can be added to the Q&A index")
		return
	}
	session, status, detail := h.s.LoadOperableSession(r.Context(), message.SessionID, admin)
	if status != 0 {
		h.s.WriteError(w, status, detail)
		return
	}
	agent, err := h.s.LoadAgentByID(r.Context(), session.AgentID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.s.WriteError(w, http.StatusNotFound, "Session not found")
			return
		}
		kbWriteErr(h.s, w, err)
		return
	}
	kbRow, err := qaAgentBoundKB(h, r.Context(), agent)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	questionRow, err := scanChatMessage(h.s.DB.QueryRowContext(r.Context(),
		`SELECT `+chatMessageColumns+` FROM chat_messages
		 WHERE session_id = ? AND role = 'user' AND id < ?
		 ORDER BY id DESC LIMIT 1`, message.SessionID, message.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.s.WriteError(w, http.StatusBadRequest, "No preceding user message found")
			return
		}
		kbWriteErr(h.s, w, err)
		return
	}
	question := strings.TrimSpace(questionRow.Content)
	if !qaValidateQuestionLength(h.s, w, question) {
		return
	}
	answer := strings.TrimSpace(message.Content)
	if answer == "" {
		h.s.WriteError(w, http.StatusBadRequest, "Message has no answer text")
		return
	}
	sourceMessageID := message.ID
	item, _, err := qaCreateOrUpdatePair(h, r.Context(), kbRow, question, answer, nil, "unanswered", &sourceMessageID)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	qaSyncBestEffort(h, r.Context(), item)
	h.s.WriteJSON(w, http.StatusOK, &models.QaFromMessageResponse{QAItem: qaItemPayload(item)})
}
