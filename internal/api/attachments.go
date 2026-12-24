package api

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"mime"
	"net/http"
	"sort"
	"strings"

	"github.com/haoyiyin/basjoo/internal/kb"
	"github.com/haoyiyin/basjoo/internal/models"
)

const (
	attTooManyFilesDetail = "At most 5 files per conversation"
	attFileTooLargeDetail = "Each file must be 5MB or smaller"
	attEmptyFileDetail    = "Empty file"
	attSessionNotFound    = "Session not found"
	attAttachmentNotFound = "Attachment not found"
)

var attUnsupportedTypeDetail = func() string {
	extensions := make([]string, 0, len(models.AllowedAttachmentExtensions))
	for extension := range models.AllowedAttachmentExtensions {
		extensions = append(extensions, extension)
	}
	sort.Strings(extensions)
	return "Unsupported file type (allowed: " + strings.Join(extensions, ", ") + ")"
}()

const attColumns = `id, session_id, message_id, kind, filename, mime, size_bytes, status, text_content, created_at`

func attScanRow(scanner interface{ Scan(...any) error }) (*models.ChatAttachment, error) {
	var attachment models.ChatAttachment
	var messageID sql.NullInt64
	var mime, textContent sql.NullString
	err := scanner.Scan(
		&attachment.ID, &attachment.SessionID, &messageID, &attachment.Kind, &attachment.Filename,
		&mime, &attachment.SizeBytes, &attachment.Status, &textContent, &attachment.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	if messageID.Valid {
		value := messageID.Int64
		attachment.MessageID = &value
	}
	if mime.Valid {
		value := mime.String
		attachment.Mime = &value
	}
	if textContent.Valid {
		value := textContent.String
		attachment.TextContent = &value
	}
	return &attachment, nil
}

func attPayload(attachment *models.ChatAttachment, publicSessionID string) *models.ChatAttachmentPayload {
	if attachment == nil {
		return nil
	}
	sessionID := publicSessionID
	var createdAt models.NullFlexTime
	if !attachment.CreatedAt.IsZero() {
		createdAt = models.NullFlexTime{Time: attachment.CreatedAt.Time, Valid: true}
	}
	return &models.ChatAttachmentPayload{
		ID:        attachment.ID,
		SessionID: &sessionID,
		MessageID: attachment.MessageID,
		Kind:      attachment.Kind,
		Filename:  attachment.Filename,
		Mime:      attachment.Mime,
		SizeBytes: attachment.SizeBytes,
		Status:    attachment.Status,
		CreatedAt: createdAt,
	}
}

func attFormOrQuery(r *http.Request, key string) (string, bool) {
	query := r.URL.Query()
	if values, ok := query[key]; ok {
		value := ""
		if len(values) > 0 {
			value = values[0]
		}
		return strings.TrimSpace(value), true
	}
	if r.MultipartForm != nil {
		if values, ok := r.MultipartForm.Value[key]; ok {
			value := ""
			if len(values) > 0 {
				value = values[0]
			}
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

func (s *Server) attLoadLiveAgent(ctx context.Context, agentID string) (*models.Agent, int, string) {
	if agentID == "" {
		return nil, http.StatusNotFound, "Agent not found"
	}
	agent, err := s.LoadAgentByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, http.StatusNotFound, "Agent not found"
		}
		return nil, http.StatusInternalServerError, "Internal server error"
	}
	if agent.DeletedAt.Valid {
		return nil, http.StatusNotFound, "Agent not found"
	}
	if !agent.IsActive {
		return nil, http.StatusForbidden, "Agent is paused"
	}
	return agent, 0, ""
}

func (s *Server) chatHandleAttachmentUpload(w http.ResponseWriter, r *http.Request, deps ChatDeps) {
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type"))), "multipart/form-data") {
		chatWriteValidation(w, []string{"body", "file"}, "Field required", "missing")
		return
	}
	if err := r.ParseMultipartForm(int64(models.AttachmentMaxFileBytes + 6*1024*1024)); err != nil {
		s.WriteError(w, http.StatusBadRequest, "Invalid multipart form")
		return
	}
	agentID, agentPresent := attFormOrQuery(r, "agent_id")
	if !agentPresent {
		chatWriteValidation(w, []string{"query", "agent_id"}, "Field required", "missing")
		return
	}
	visitorID, _ := attFormOrQuery(r, "visitor_id")
	sessionID, _ := attFormOrQuery(r, "session_id")

	file, header, err := r.FormFile("file")
	if err != nil {
		chatWriteValidation(w, []string{"body", "file"}, "Field required", "missing")
		return
	}
	defer file.Close()

	rawFilename := header.Filename
	if _, params, err := mime.ParseMediaType(header.Header.Get("Content-Disposition")); err == nil {
		if value := params["filename"]; value != "" {
			rawFilename = value
		}
	}
	filename := strings.TrimSpace(rawFilename)

	agent, status, detail := s.attLoadLiveAgent(r.Context(), agentID)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	if status, detail := s.EnforceSignedVisitorIdentity(agent, visitorID); status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	extension := kb.AttachmentExtension(filename)
	if filename == "" || !models.AllowedAttachmentExtensions[extension] {
		s.WriteError(w, http.StatusBadRequest, attUnsupportedTypeDetail)
		return
	}

	var session *models.ChatSession
	if sessionID != "" {
		found, err := s.ResolvePublicChatSession(r.Context(), sessionID)
		if err != nil || found == nil || found.AgentID != agent.ID ||
			(found.VisitorID != nil && *found.VisitorID != "" && *found.VisitorID != visitorID) {
			s.WriteError(w, http.StatusNotFound, attSessionNotFound)
			return
		}
		session = found
	}
	if session == nil {
		chatReq := &models.ChatRequest{
			AgentID: agent.ID,
			Message: "attachment",
		}
		if visitorID != "" {
			value := visitorID
			chatReq.VisitorID = &value
		}
		created, err := s.chatGetOrCreateSession(r.Context(), agent, chatReq, r)
		if err != nil {
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		session = created
	}

	if status, detail := s.EnforceWidgetOriginWhitelist(agent, r, nil); status != 0 {
		s.WriteError(w, status, detail)
		return
	}

	content, err := io.ReadAll(io.LimitReader(file, int64(models.AttachmentMaxFileBytes)+1))
	if err != nil {
		s.WriteError(w, http.StatusBadRequest, "Could not read uploaded file")
		return
	}
	if len(content) == 0 {
		s.WriteError(w, http.StatusBadRequest, attEmptyFileDetail)
		return
	}
	if len(content) > models.AttachmentMaxFileBytes {
		s.WriteError(w, http.StatusRequestEntityTooLarge, attFileTooLargeDetail)
		return
	}

	var alreadyStored int
	if err := s.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM chat_attachments WHERE session_id = ?`, session.ID).Scan(&alreadyStored); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if alreadyStored >= models.AttachmentMaxFiles {
		s.WriteError(w, http.StatusBadRequest, attTooManyFilesDetail)
		return
	}
	if deps.Attachments == nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	mime := header.Header.Get("Content-Type")
	stored, err := deps.Attachments.Store(r.Context(), session.ID, filename, mime, content)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, attPayload(stored, session.SessionID))
}

func (s *Server) chatHandleAttachmentGet(w http.ResponseWriter, r *http.Request) {
	attachmentID := r.PathValue("attachment_id")
	attachment, err := attScanRow(s.DB.QueryRowContext(r.Context(), `SELECT `+attColumns+`
		FROM chat_attachments WHERE id = ?`, attachmentID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusNotFound, attAttachmentNotFound)
			return
		}
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	session, err := s.ResolveAdminChatSession(r.Context(), attachment.SessionID)
	if err != nil || session == nil {
		s.WriteError(w, http.StatusNotFound, attAttachmentNotFound)
		return
	}
	agent, err := s.LoadAgentByID(r.Context(), session.AgentID)
	if err != nil || agent == nil {
		s.WriteError(w, http.StatusNotFound, attAttachmentNotFound)
		return
	}
	visitorID := strings.TrimSpace(r.URL.Query().Get("visitor_id"))
	if status, detail := s.EnforceSignedVisitorIdentity(agent, visitorID); status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	if session.VisitorID != nil && *session.VisitorID != "" && *session.VisitorID != visitorID {
		s.WriteError(w, http.StatusNotFound, attAttachmentNotFound)
		return
	}
	if status, detail := s.EnforceWidgetOriginWhitelist(agent, r, nil); status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	s.WriteJSON(w, http.StatusOK, attPayload(attachment, session.SessionID))
}
