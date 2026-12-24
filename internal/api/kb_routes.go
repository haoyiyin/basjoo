package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/docparse"
	"github.com/haoyiyin/basjoo/internal/i18n"
	"github.com/haoyiyin/basjoo/internal/kb"
	"github.com/haoyiyin/basjoo/internal/models"
)

// KBDeps carries the knowledge-base, document, URL, Q&A and crawler services
// the KB/Q&A route module needs. It is intentionally explicit so the server
// wiring and tests can supply deterministic seams.
type KBDeps struct {
	KB      *kb.KBService
	DocProc *kb.DocumentProcessor
	URLs    *kb.URLService
	QA      *kb.QAService
	Crawler *crawler.Crawler
	// Optional background runner hook for deterministic tests (defaults to
	// `go fn(context.Background())`).
	RunAsync func(fn func(ctx context.Context))
	// Optional probe override for POST /knowledge-bases/test-embedding tests.
	ProbeEmbedding func(ctx context.Context, provider, model, baseURL, apiKey string) (int, error)
}

type kbHandlers struct {
	s    *Server
	deps KBDeps
}

// RegisterKBAndQARoutes mounts all 48 knowledge-base, file, URL, index,
// sources-summary and Q&A routes onto mux (called via
// Hooks.RegisterExtraRoutes).
func RegisterKBAndQARoutes(s *Server, mux *http.ServeMux, deps KBDeps) {
	if deps.RunAsync == nil {
		deps.RunAsync = func(fn func(ctx context.Context)) {
			go fn(context.Background())
		}
	}
	h := &kbHandlers{s: s, deps: deps}
	qh := &qaHandlers{s: s, deps: deps}

	// Knowledge base CRUD & binding (8).
	mux.HandleFunc("GET /api/v1/knowledge-bases", h.kbListKnowledgeBases)
	mux.HandleFunc("POST /api/v1/knowledge-bases", h.kbCreateKnowledgeBase)
	mux.HandleFunc("POST /api/v1/knowledge-bases/test-embedding", h.kbTestEmbedding)
	mux.HandleFunc("GET /api/v1/knowledge-bases/{kb_id}", h.kbGetKnowledgeBase)
	mux.HandleFunc("PATCH /api/v1/knowledge-bases/{kb_id}", h.kbUpdateKnowledgeBase)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/reset", h.kbResetKnowledgeBase)
	mux.HandleFunc("DELETE /api/v1/knowledge-bases/{kb_id}", h.kbDeleteKnowledgeBase)
	mux.HandleFunc("PUT /api/v1/agents/{agent_id}/knowledge-base", h.kbBindAgentKnowledgeBase)

	// KB-scoped URLs, files, index & sources summary (15).
	mux.HandleFunc("GET /api/v1/knowledge-bases/{kb_id}/urls:list", h.kbListURLsEndpoint)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/urls:create", h.kbCreateURLsEndpoint)
	mux.HandleFunc("DELETE /api/v1/knowledge-bases/{kb_id}/urls:delete", h.kbDeleteURLEndpoint)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/urls:clear_all", h.kbClearURLsEndpoint)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/urls:refetch", h.kbRefetchURLsEndpoint)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/urls:cancel", h.kbCancelURLTasksEndpoint)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/urls:crawl_site", h.kbCrawlSiteEndpoint)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/urls:discover", h.kbDiscoverURLsEndpoint)
	mux.HandleFunc("GET /api/v1/knowledge-bases/{kb_id}/files:list", h.kbListFilesEndpoint)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/files:upload", h.kbUploadFilesEndpoint)
	mux.HandleFunc("DELETE /api/v1/knowledge-bases/{kb_id}/files:delete", h.kbDeleteFileEndpoint)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/files:clear_all", h.kbClearFilesEndpoint)
	mux.HandleFunc("POST /api/v1/knowledge-bases/{kb_id}/index:rebuild", h.kbRebuildIndexEndpoint)
	mux.HandleFunc("GET /api/v1/knowledge-bases/{kb_id}/index:status", h.kbIndexStatusEndpoint)
	mux.HandleFunc("GET /api/v1/knowledge-bases/{kb_id}/sources:summary", h.kbSourcesSummaryEndpoint)

	// Legacy agent-scoped aliases (17).
	mux.HandleFunc("GET /api/v1/sources:summary", h.kbLegacySourcesSummary)
	mux.HandleFunc("GET /api/v1/urls:list", h.kbLegacyListURLs)
	mux.HandleFunc("POST /api/v1/urls:create", h.kbLegacyCreateURLs)
	mux.HandleFunc("DELETE /api/v1/urls:delete", h.kbLegacyDeleteURL)
	mux.HandleFunc("POST /api/v1/urls:clear_all", h.kbLegacyClearURLs)
	mux.HandleFunc("GET /api/v1/files:list", h.kbLegacyListFiles)
	mux.HandleFunc("POST /api/v1/files:upload", h.kbLegacyUploadFiles)
	mux.HandleFunc("DELETE /api/v1/files:delete", h.kbLegacyDeleteFile)
	mux.HandleFunc("POST /api/v1/files:clear_all", h.kbLegacyClearFiles)
	mux.HandleFunc("POST /api/v1/urls:refetch", h.kbLegacyRefetchURLs)
	mux.HandleFunc("POST /api/v1/urls:cancel", h.kbLegacyCancelURLTasks)
	mux.HandleFunc("POST /api/v1/urls:repair-indexed-status", h.kbLegacyRepairIndexedStatus)
	mux.HandleFunc("POST /api/v1/urls:crawl_site", h.kbLegacyCrawlSite)
	mux.HandleFunc("POST /api/v1/urls:discover", h.kbLegacyDiscoverURLs)
	mux.HandleFunc("POST /api/v1/index:rebuild", h.kbLegacyRebuildIndex)
	mux.HandleFunc("GET /api/v1/index:status", h.kbLegacyIndexStatus)
	mux.HandleFunc("GET /api/v1/index:info", h.kbLegacyIndexInfo)

	// Curated Q&A & transcript write-back (8).
	qh.register(mux)
}

// ---------- shared helpers ----------

func kbRequireAdmin(s *Server, w http.ResponseWriter, r *http.Request) (*models.AdminUser, bool) {
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return nil, false
	}
	if status, detail := s.RequireAdminOrSuperAdmin(admin); status != 0 {
		s.WriteError(w, status, detail)
		return nil, false
	}
	return admin, true
}

func kbRequireSuperAdmin(s *Server, w http.ResponseWriter, r *http.Request) (*models.AdminUser, int64, bool) {
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return nil, 0, false
	}
	if status, detail := s.RequireSuperAdmin(admin); status != 0 {
		s.WriteError(w, status, detail)
		return nil, 0, false
	}
	workspaceID, status, detail := s.RequireWorkspace(admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return nil, 0, false
	}
	return admin, workspaceID, true
}

func kbRequireWorkspaceAdmin(s *Server, w http.ResponseWriter, r *http.Request) (*models.AdminUser, int64, bool) {
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return nil, 0, false
	}
	if status, detail := s.RequireAdminOrSuperAdmin(admin); status != 0 {
		s.WriteError(w, status, detail)
		return nil, 0, false
	}
	workspaceID, status, detail := s.RequireWorkspace(admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return nil, 0, false
	}
	return admin, workspaceID, true
}

func kbWriteServiceErr(s *Server, w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	var se *kb.StatusError
	if errors.As(err, &se) {
		s.WriteError(w, se.StatusCode, se.Detail)
		return true
	}
	return false
}

func kbWriteErr(s *Server, w http.ResponseWriter, err error) {
	if kbWriteServiceErr(s, w, err) {
		return
	}
	log.Printf("kb route error: %v", err)
	s.WriteError(w, http.StatusInternalServerError, "Internal server error")
}

func kbLocalBaseURL(s *Server) string {
	if s != nil && s.Cfg != nil {
		return s.Cfg.LocalEmbeddingBaseURL
	}
	return ""
}

func kbSSRFEnabled(s *Server) bool {
	return s != nil && s.Cfg != nil && s.Cfg.SSRFProtectionEnabled
}

func kbRunAsync(h *kbHandlers, fn func(ctx context.Context)) {
	if h == nil || fn == nil {
		return
	}
	if h.deps.RunAsync != nil {
		h.deps.RunAsync(fn)
		return
	}
	go fn(context.Background())
}

func kbRandomSuffix() string {
	raw := strings.ReplaceAll(uuid.NewString(), "-", "")
	if len(raw) >= 8 {
		return raw[:8]
	}
	return raw
}

func kbBoundMessage(detail string) string {
	text := strings.TrimSpace(detail)
	if text == "" {
		text = "Embedding provider rejected the request"
	}
	runes := []rune(text)
	if len(runes) > models.PROBEERRORMAXLENGTH {
		runes = runes[:models.PROBEERRORMAXLENGTH]
	}
	return string(runes)
}

func kbProbeEmbedding(s *Server, deps KBDeps, ctx context.Context, provider, model, baseURL, apiKey string) (int, error) {
	resolved, err := kb.ResolveEmbeddingBaseURL(provider, baseURL, kbLocalBaseURL(s))
	if err != nil {
		return 0, err
	}
	if deps.ProbeEmbedding != nil {
		return deps.ProbeEmbedding(ctx, provider, model, resolved, apiKey)
	}
	return docparse.ProbeEmbedding(ctx, provider, model, resolved, apiKey, kbLocalBaseURL(s))
}

func kbAllowedEmbeddingProvider(provider string) bool {
	switch provider {
	case "jina", "siliconflow", "custom", "local":
		return true
	default:
		return false
	}
}

func kbLoadWorkspaceKB(h *kbHandlers, w http.ResponseWriter, r *http.Request, kbID string, workspaceID int64) (*models.KnowledgeBase, bool) {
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

func kbParseOptionalIntQuery(w http.ResponseWriter, s *Server, r *http.Request, key string, fallback int, min, max *int) (int, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return fallback, true
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		s.writeQueryFieldError(w, key, "Input should be a valid integer")
		return 0, false
	}
	if min != nil && value < *min {
		s.writeQueryFieldError(w, key, fmt.Sprintf("Input should be greater than or equal to %d", *min))
		return 0, false
	}
	if max != nil && value > *max {
		s.writeQueryFieldError(w, key, fmt.Sprintf("Input should be less than or equal to %d", *max))
		return 0, false
	}
	return value, true
}

func kbRequiredQuery(w http.ResponseWriter, s *Server, r *http.Request, key string) (string, bool) {
	value := strings.TrimSpace(r.URL.Query().Get(key))
	if value == "" {
		s.writeQueryFieldError(w, key, "Field required")
		return "", false
	}
	return value, true
}

func kbRequiredIntQuery(w http.ResponseWriter, s *Server, r *http.Request, key string) (int64, bool) {
	raw, ok := kbRequiredQuery(w, s, r, key)
	if !ok {
		return 0, false
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		s.writeQueryFieldError(w, key, "Input should be a valid integer")
		return 0, false
	}
	return value, true
}

// ---------- KB CRUD & binding ----------

func (h *kbHandlers) kbListKnowledgeBases(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireWorkspaceAdmin(h.s, w, r)
	if !ok {
		return
	}
	items, err := h.deps.KB.ListKBDetails(r.Context(), workspaceID)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	resp := models.KbListResponse{KnowledgeBases: items, Total: len(items)}
	h.s.WriteJSON(w, http.StatusOK, &resp)
}

type kbCreateRequest struct {
	Name               string  `json:"name"`
	EmbeddingProvider  string  `json:"embedding_provider"`
	EmbeddingModel     string  `json:"embedding_model"`
	EmbeddingBaseURL   *string `json:"embedding_base_url"`
	EmbeddingAPIKey    string  `json:"embedding_api_key"`
	EmbeddingBatchSize *int    `json:"embedding_batch_size"`
	ChunkSize          *int    `json:"chunk_size"`
	ChunkOverlap       *int    `json:"chunk_overlap"`
}

func (h *kbHandlers) kbCreateKnowledgeBase(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	var req kbCreateRequest
	if err := h.s.DecodeJSON(r, &req); err != nil {
		h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	nameLen := utf8.RuneCountInString(req.Name)
	if nameLen < 1 || nameLen > 100 {
		if nameLen < 1 {
			h.s.writeBodyFieldError(w, "name", "String should have at least 1 character")
		} else {
			h.s.writeBodyFieldError(w, "name", "String should have at most 100 characters")
		}
		return
	}
	provider := req.EmbeddingProvider
	if provider == "" {
		provider = "jina"
	}
	if !kbAllowedEmbeddingProvider(provider) {
		h.s.writeBodyFieldError(w, "embedding_provider", "Input should be 'jina', 'siliconflow', 'custom' or 'local'")
		return
	}
	modelLen := utf8.RuneCountInString(req.EmbeddingModel)
	if modelLen < 1 || modelLen > 100 {
		if modelLen < 1 {
			h.s.writeBodyFieldError(w, "embedding_model", "String should have at least 1 character")
		} else {
			h.s.writeBodyFieldError(w, "embedding_model", "String should have at most 100 characters")
		}
		return
	}
	baseURL := ""
	if req.EmbeddingBaseURL != nil {
		baseURL = *req.EmbeddingBaseURL
	}
	if utf8.RuneCountInString(baseURL) > 500 {
		h.s.writeBodyFieldError(w, "embedding_base_url", "String should have at most 500 characters")
		return
	}
	if utf8.RuneCountInString(req.EmbeddingAPIKey) > 500 {
		h.s.writeBodyFieldError(w, "embedding_api_key", "String should have at most 500 characters")
		return
	}
	batch := 4
	if req.EmbeddingBatchSize != nil {
		batch = *req.EmbeddingBatchSize
	}
	if batch < 1 || batch > 64 {
		h.s.writeBodyFieldError(w, "embedding_batch_size", "Input should be greater than or equal to 1 and less than or equal to 64")
		return
	}
	chunkSize := 512
	if req.ChunkSize != nil {
		chunkSize = *req.ChunkSize
	}
	if chunkSize < 128 || chunkSize > 2048 {
		h.s.writeBodyFieldError(w, "chunk_size", "Input should be greater than or equal to 128 and less than or equal to 2048")
		return
	}
	chunkOverlap := 64
	if req.ChunkOverlap != nil {
		chunkOverlap = *req.ChunkOverlap
	}
	if chunkOverlap < 0 || chunkOverlap > 512 {
		h.s.writeBodyFieldError(w, "chunk_overlap", "Input should be greater than or equal to 0 and less than or equal to 512")
		return
	}
	if chunkOverlap >= chunkSize {
		h.s.writeBodyFieldError(w, "chunk_overlap", "chunk_overlap must be smaller than chunk_size")
		return
	}
	if err := kb.RequireEmbeddingAPIKey(provider, req.EmbeddingAPIKey); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	resolvedBase, err := kb.ResolveEmbeddingBaseURL(provider, baseURL, kbLocalBaseURL(h.s))
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	dimension, err := kbProbeEmbedding(h.s, h.deps, r.Context(), provider, req.EmbeddingModel, baseURL, req.EmbeddingAPIKey)
	if err != nil {
		kbWriteServiceErr(h.s, w, err)
		if _, isStatus := err.(*kb.StatusError); !isStatus {
			h.s.WriteError(w, http.StatusBadRequest, kbBoundMessage(err.Error()))
		}
		return
	}
	if dimension <= 0 {
		h.s.WriteError(w, http.StatusBadRequest, "Embedding provider returned an empty vector")
		return
	}
	var encryptedKey any
	if req.EmbeddingAPIKey != "" {
		encryptedKey = h.s.encryptSecret(req.EmbeddingAPIKey)
	}
	var baseArg any
	if resolvedBase != "" {
		baseArg = resolvedBase
	}
	created, err := h.deps.KB.CreateKnowledgeBase(r.Context(), kb.CreateKBParams{
		WorkspaceID:        workspaceID,
		Name:               req.Name,
		EmbeddingProvider:  provider,
		EmbeddingModel:     req.EmbeddingModel,
		EmbeddingBaseURL:   baseArg,
		EmbeddingAPIKey:    encryptedKey,
		EmbeddingDimension: dimension,
		EmbeddingBatchSize: batch,
		ChunkSize:          chunkSize,
		ChunkOverlap:       chunkOverlap,
	})
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	detail, err := h.deps.KB.BuildKBDetail(r.Context(), created.ID, workspaceID)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusCreated, detail)
}

type kbEmbeddingTestRequest struct {
	EmbeddingProvider string  `json:"embedding_provider"`
	EmbeddingModel    string  `json:"embedding_model"`
	EmbeddingBaseURL  *string `json:"embedding_base_url"`
	EmbeddingAPIKey   string  `json:"embedding_api_key"`
	KBID              *string `json:"kb_id"`
}

func (h *kbHandlers) kbTestEmbedding(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	var req kbEmbeddingTestRequest
	if err := h.s.DecodeJSON(r, &req); err != nil {
		h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	provider := req.EmbeddingProvider
	if provider == "" {
		provider = "jina"
	}
	if !kbAllowedEmbeddingProvider(provider) {
		h.s.writeBodyFieldError(w, "embedding_provider", "Input should be 'jina', 'siliconflow', 'custom' or 'local'")
		return
	}
	modelLen := utf8.RuneCountInString(req.EmbeddingModel)
	if modelLen < 1 || modelLen > 100 {
		if modelLen < 1 {
			h.s.writeBodyFieldError(w, "embedding_model", "String should have at least 1 character")
		} else {
			h.s.writeBodyFieldError(w, "embedding_model", "String should have at most 100 characters")
		}
		return
	}
	baseURL := ""
	if req.EmbeddingBaseURL != nil {
		baseURL = *req.EmbeddingBaseURL
	}
	apiKey := req.EmbeddingAPIKey
	if req.KBID != nil && strings.TrimSpace(*req.KBID) != "" {
		row, ok := kbLoadWorkspaceKB(h, w, r, *req.KBID, workspaceID)
		if !ok {
			return
		}
		if apiKey == "" && row.EmbeddingAPIKey != nil {
			apiKey = h.s.decryptStored(*row.EmbeddingAPIKey)
		}
		if baseURL == "" && row.EmbeddingBaseURL != nil {
			baseURL = *row.EmbeddingBaseURL
		}
	}
	if utf8.RuneCountInString(baseURL) > 500 {
		h.s.writeBodyFieldError(w, "embedding_base_url", "String should have at most 500 characters")
		return
	}
	if utf8.RuneCountInString(apiKey) > 500 {
		h.s.writeBodyFieldError(w, "embedding_api_key", "String should have at most 500 characters")
		return
	}
	if err := kb.RequireEmbeddingAPIKey(provider, apiKey); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	if _, err := kb.ResolveEmbeddingBaseURL(provider, baseURL, kbLocalBaseURL(h.s)); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	dimension, err := kbProbeEmbedding(h.s, h.deps, r.Context(), provider, req.EmbeddingModel, baseURL, apiKey)
	if err != nil {
		kbWriteServiceErr(h.s, w, err)
		if _, isStatus := err.(*kb.StatusError); !isStatus {
			h.s.WriteError(w, http.StatusBadRequest, kbBoundMessage(err.Error()))
		}
		return
	}
	if dimension <= 0 {
		h.s.WriteError(w, http.StatusBadRequest, "Embedding provider returned an empty vector")
		return
	}
	dim := dimension
	h.s.WriteJSON(w, http.StatusOK, &models.KbEmbeddingTestResponse{
		Success:   true,
		Dimension: &dim,
		Message:   fmt.Sprintf("Embedding provider reachable (%d dimensions)", dimension),
	})
}

func (h *kbHandlers) kbGetKnowledgeBase(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireWorkspaceAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	detail, err := h.deps.KB.BuildKBDetail(r.Context(), kbID, workspaceID)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, detail)
}

func (h *kbHandlers) kbUpdateKnowledgeBase(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	raw, ok := h.s.decodeJSONMapWithErrors(w, r)
	if !ok {
		return
	}
	updates := make(map[string]any)
	for key, value := range raw {
		switch key {
		case "name":
			if rawIsNull(value) {
				h.s.writeBodyFieldError(w, "name", "Input should be a valid string")
				return
			}
			text, err := decodeRawString(value, "name")
			if err != nil {
				h.s.writeBodyFieldError(w, "name", err.Error())
				return
			}
			length := utf8.RuneCountInString(text)
			if length < 1 || length > 100 {
				h.s.writeBodyFieldError(w, "name", "String should have between 1 and 100 characters")
				return
			}
			updates["name"] = text
		case "chunk_size":
			if rawIsNull(value) {
				h.s.writeBodyFieldError(w, "chunk_size", "Input should be a valid integer")
				return
			}
			number, err := decodeRawInt(value, "chunk_size")
			if err != nil {
				h.s.writeBodyFieldError(w, "chunk_size", err.Error())
				return
			}
			if number < 128 || number > 2048 {
				h.s.writeBodyFieldError(w, "chunk_size", "Input should be greater than or equal to 128 and less than or equal to 2048")
				return
			}
			updates["chunk_size"] = number
		case "chunk_overlap":
			if rawIsNull(value) {
				h.s.writeBodyFieldError(w, "chunk_overlap", "Input should be a valid integer")
				return
			}
			number, err := decodeRawInt(value, "chunk_overlap")
			if err != nil {
				h.s.writeBodyFieldError(w, "chunk_overlap", err.Error())
				return
			}
			if number < 0 || number > 512 {
				h.s.writeBodyFieldError(w, "chunk_overlap", "Input should be greater than or equal to 0 and less than or equal to 512")
				return
			}
			updates["chunk_overlap"] = number
		case "embedding_provider":
			if rawIsNull(value) {
				h.s.writeBodyFieldError(w, "embedding_provider", "Input should be 'jina', 'siliconflow', 'custom' or 'local'")
				return
			}
			text, err := decodeRawString(value, "embedding_provider")
			if err != nil {
				h.s.writeBodyFieldError(w, "embedding_provider", err.Error())
				return
			}
			if !kbAllowedEmbeddingProvider(text) {
				h.s.writeBodyFieldError(w, "embedding_provider", "Input should be 'jina', 'siliconflow', 'custom' or 'local'")
				return
			}
			updates["embedding_provider"] = text
		case "embedding_model":
			if rawIsNull(value) {
				h.s.writeBodyFieldError(w, "embedding_model", "Input should be a valid string")
				return
			}
			text, err := decodeRawString(value, "embedding_model")
			if err != nil {
				h.s.writeBodyFieldError(w, "embedding_model", err.Error())
				return
			}
			length := utf8.RuneCountInString(text)
			if length < 1 || length > 100 {
				h.s.writeBodyFieldError(w, "embedding_model", "String should have between 1 and 100 characters")
				return
			}
			updates["embedding_model"] = text
		case "embedding_base_url":
			if rawIsNull(value) {
				updates["embedding_base_url"] = nil
				continue
			}
			text, err := decodeRawString(value, "embedding_base_url")
			if err != nil {
				h.s.writeBodyFieldError(w, "embedding_base_url", err.Error())
				return
			}
			if utf8.RuneCountInString(text) > 500 {
				h.s.writeBodyFieldError(w, "embedding_base_url", "String should have at most 500 characters")
				return
			}
			updates["embedding_base_url"] = text
		case "embedding_api_key":
			if rawIsNull(value) {
				updates["embedding_api_key"] = nil
				continue
			}
			text, err := decodeRawString(value, "embedding_api_key")
			if err != nil {
				h.s.writeBodyFieldError(w, "embedding_api_key", err.Error())
				return
			}
			if utf8.RuneCountInString(text) < 1 {
				h.s.writeBodyFieldError(w, "embedding_api_key", "String should have at least 1 character")
				return
			}
			updates["embedding_api_key"] = h.s.encryptSecret(text)
		}
	}
	if baseURLRaw, hasBase := updates["embedding_base_url"]; hasBase {
		providerValue := "custom"
		if rawProvider, ok := updates["embedding_provider"]; ok {
			if text, ok := rawProvider.(string); ok && text != "" {
				providerValue = text
			}
		}
		if providerValue == "custom" {
			baseText := ""
			if text, ok := baseURLRaw.(string); ok {
				baseText = text
			}
			if _, err := kb.ResolveEmbeddingBaseURL("custom", baseText, kbLocalBaseURL(h.s)); err != nil {
				kbWriteErr(h.s, w, err)
				return
			}
		}
	}
	if len(updates) > 0 {
		if _, err := h.deps.KB.UpdateKBConfig(r.Context(), kbID, workspaceID, updates); err != nil {
			kbWriteErr(h.s, w, err)
			return
		}
	}
	detail, err := h.deps.KB.BuildKBDetail(r.Context(), kbID, workspaceID)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, detail)
}

type kbResetRequest struct {
	EmbeddingProvider  string  `json:"embedding_provider"`
	EmbeddingModel     string  `json:"embedding_model"`
	EmbeddingBaseURL   *string `json:"embedding_base_url"`
	EmbeddingAPIKey    *string `json:"embedding_api_key"`
	EmbeddingBatchSize *int    `json:"embedding_batch_size"`
}

func (h *kbHandlers) kbResetKnowledgeBase(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	var req kbResetRequest
	if err := h.s.DecodeJSON(r, &req); err != nil {
		h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	provider := req.EmbeddingProvider
	if provider == "" {
		provider = "jina"
	}
	if !kbAllowedEmbeddingProvider(provider) {
		h.s.writeBodyFieldError(w, "embedding_provider", "Input should be 'jina', 'siliconflow', 'custom' or 'local'")
		return
	}
	modelLen := utf8.RuneCountInString(req.EmbeddingModel)
	if modelLen < 1 || modelLen > 100 {
		if modelLen < 1 {
			h.s.writeBodyFieldError(w, "embedding_model", "String should have at least 1 character")
		} else {
			h.s.writeBodyFieldError(w, "embedding_model", "String should have at most 100 characters")
		}
		return
	}
	baseURL := ""
	if req.EmbeddingBaseURL != nil {
		baseURL = *req.EmbeddingBaseURL
	}
	if utf8.RuneCountInString(baseURL) > 500 {
		h.s.writeBodyFieldError(w, "embedding_base_url", "String should have at most 500 characters")
		return
	}
	if req.EmbeddingAPIKey != nil && utf8.RuneCountInString(*req.EmbeddingAPIKey) < 1 {
		h.s.writeBodyFieldError(w, "embedding_api_key", "String should have at least 1 character")
		return
	}
	batch := 0
	if req.EmbeddingBatchSize != nil {
		batch = *req.EmbeddingBatchSize
		if batch < 1 || batch > 64 {
			h.s.writeBodyFieldError(w, "embedding_batch_size", "Input should be greater than or equal to 1 and less than or equal to 64")
			return
		}
	}
	row, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID)
	if !ok {
		return
	}
	apiKey := ""
	if req.EmbeddingAPIKey != nil && *req.EmbeddingAPIKey != "" {
		apiKey = *req.EmbeddingAPIKey
	} else if row.EmbeddingAPIKey != nil {
		apiKey = h.s.decryptStored(*row.EmbeddingAPIKey)
	}
	if err := kb.RequireEmbeddingAPIKey(provider, apiKey); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	resolvedBase, err := kb.ResolveEmbeddingBaseURL(provider, baseURL, kbLocalBaseURL(h.s))
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	dimension, err := kbProbeEmbedding(h.s, h.deps, r.Context(), provider, req.EmbeddingModel, baseURL, apiKey)
	if err != nil {
		kbWriteServiceErr(h.s, w, err)
		if _, isStatus := err.(*kb.StatusError); !isStatus {
			h.s.WriteError(w, http.StatusBadRequest, kbBoundMessage(err.Error()))
		}
		return
	}
	if dimension <= 0 {
		h.s.WriteError(w, http.StatusBadRequest, "Embedding provider returned an empty vector")
		return
	}
	var keyArg any
	if apiKey != "" {
		keyArg = h.s.encryptSecret(apiKey)
	}
	var baseArg any
	if resolvedBase != "" {
		baseArg = resolvedBase
	}
	var batchArg any
	if batch > 0 {
		batchArg = batch
	}
	docIDs, err := h.deps.KB.ResetKnowledgeBase(r.Context(), kbID, workspaceID, kb.ResetKBParams{
		EmbeddingProvider:  provider,
		EmbeddingModel:     req.EmbeddingModel,
		EmbeddingBaseURL:   baseArg,
		EmbeddingAPIKey:    keyArg,
		EmbeddingDimension: dimension,
		EmbeddingBatchSize: batchArg,
	}, h.deps.QA)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	if h.deps.DocProc != nil {
		for _, docID := range docIDs {
			id := docID
			kbRunAsync(h, func(ctx context.Context) {
				_ = h.deps.DocProc.ProcessDocument(ctx, id, kbID)
			})
		}
	}
	if docIDs == nil {
		docIDs = []string{}
	}
	resp := models.KbResetResponse{
		Status:            "active",
		KBID:              kbID,
		RequeuedDocuments: len(docIDs),
		DocIDs:            docIDs,
	}
	h.s.WriteJSON(w, http.StatusOK, &resp)
}

func (h *kbHandlers) kbDeleteKnowledgeBase(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	if h.s.TaskLock != nil && h.s.TaskLock.HasAnyActiveTask(kbID) {
		h.s.WriteError(w, http.StatusConflict, "KB has active tasks. Wait for them to finish.")
		return
	}
	if err := h.deps.KB.DeleteKnowledgeBase(r.Context(), kbID, workspaceID); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, &models.KbDeleteResponse{Deleted: true})
}

func (h *kbHandlers) kbBindAgentKnowledgeBase(w http.ResponseWriter, r *http.Request) {
	admin, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	agentID := r.PathValue("agent_id")
	if _, status, detail := h.s.RequireWorkspaceSuperForAgent(r.Context(), agentID, admin); status != 0 {
		h.s.WriteError(w, status, detail)
		return
	}
	var req struct {
		KBID *string `json:"kb_id"`
	}
	if err := h.s.DecodeJSON(r, &req); err != nil {
		h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	var target *string
	if req.KBID != nil && *req.KBID != "" {
		value := *req.KBID
		target = &value
	}
	if _, err := h.deps.KB.BindAgent(r.Context(), agentID, workspaceID, target); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	agent, err := h.s.LoadAgentByID(r.Context(), agentID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.s.WriteError(w, http.StatusNotFound, fmt.Sprintf("Agent %s not found", agentID))
			return
		}
		kbWriteErr(h.s, w, err)
		return
	}
	cfg, err := h.s.BuildAgentConfigWithStats(r.Context(), agent)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	var detail *models.KbDetail
	if agent.KBID != nil && *agent.KBID != "" {
		detail, err = h.deps.KB.BuildKBDetail(r.Context(), *agent.KBID, workspaceID)
		if err != nil {
			kbWriteErr(h.s, w, err)
			return
		}
	}
	h.s.WriteJSON(w, http.StatusOK, &models.KbBindResponse{Agent: cfg, KnowledgeBase: detail})
}

// ---------- KB-scoped URL endpoints ----------

func (h *kbHandlers) kbListURLsEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireWorkspaceAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbListURLsCommon(w, r, kbID, nil)
}

func (h *kbHandlers) kbListURLsCommon(w http.ResponseWriter, r *http.Request, kbID string, sourceAgentID *string) {
	skip, ok := kbParseOptionalIntQuery(w, h.s, r, "skip", 0, nil, nil)
	if !ok {
		return
	}
	limit, ok := kbParseOptionalIntQuery(w, h.s, r, "limit", 100, nil, nil)
	if !ok {
		return
	}
	listing, err := h.deps.KB.BuildURLList(r.Context(), kbID, skip, limit)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	_ = sourceAgentID
	h.s.WriteJSON(w, http.StatusOK, listing)
}

func (h *kbHandlers) kbCreateURLsEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbCreateURLsCommon(w, r, kbID, nil)
}

func (h *kbHandlers) kbCreateURLsCommon(w http.ResponseWriter, r *http.Request, kbID string, sourceAgentID *string) {
	var req models.URLCreateRequest
	if err := h.s.DecodeJSON(r, &req); err != nil {
		h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	if len(req.URLs) < 1 || len(req.URLs) > 10 {
		if len(req.URLs) < 1 {
			h.s.writeBodyFieldError(w, "urls", "List should have at least 1 item after validation")
		} else {
			h.s.writeBodyFieldError(w, "urls", "List should have at most 10 items after validation")
		}
		return
	}
	validated := make([]string, 0, len(req.URLs))
	for _, raw := range req.URLs {
		trimmed := strings.TrimSpace(raw)
		if len([]rune(trimmed)) > 2048 {
			h.s.writeBodyFieldError(w, "urls", "URL exceeds maximum length")
			return
		}
		if safe, _ := crawler.ValidateURLSafe(trimmed, kbSSRFEnabled(h.s)); !safe {
			h.s.writeBodyFieldError(w, "urls", fmt.Sprintf("Invalid URL: %s", trimmed))
			return
		}
		validated = append(validated, trimmed)
	}
	tx, err := h.s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	now := time.Now().UTC()
	nowText := formatDBTime(now)
	newIDs := make([]int64, 0)
	for _, urlStr := range validated {
		normalized := models.NormalizeURL(urlStr)
		var existingID int64
		err := tx.QueryRowContext(r.Context(),
			`SELECT id FROM url_sources WHERE kb_id = ? AND normalized_url = ? LIMIT 1`,
			kbID, normalized,
		).Scan(&existingID)
		if err == nil {
			continue
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			kbWriteErr(h.s, w, err)
			return
		}
		result, err := tx.ExecContext(r.Context(),
			`INSERT OR IGNORE INTO url_sources (kb_id, url, normalized_url, status, created_at, updated_at)
			 VALUES (?, ?, ?, 'pending', ?, ?)`,
			kbID, urlStr, normalized, nowText, nowText,
		)
		if err != nil {
			kbWriteErr(h.s, w, err)
			return
		}
		if affected, err := result.RowsAffected(); err == nil && affected > 0 {
			if id, idErr := result.LastInsertId(); idErr == nil {
				newIDs = append(newIDs, id)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	committed = true

	listing, err := h.deps.KB.BuildURLList(r.Context(), kbID, 0, 100)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	var jobIDPtr *string
	autoFetchQueued := false
	if len(newIDs) > 0 && h.s.TaskLock != nil {
		jobID := "refetch_" + kbID + "_" + kbRandomSuffix()
		acquired, _ := h.s.TaskLock.AcquireTask(kbID, crawler.TaskTypeURLRefetch, jobID)
		if acquired {
			autoFetchQueued = true
			jobCopy := jobID
			jobIDPtr = &jobCopy
			params := kb.URLRefetchParams{
				KBID:          kbID,
				URLIDs:        newIDs,
				Force:         false,
				JobID:         jobID,
				SourceAgentID: sourceAgentID,
				ReleaseLock:   true,
			}
			kbRunAsync(h, func(ctx context.Context) {
				if h.deps.URLs != nil {
					_ = h.deps.URLs.ProcessURLRefetch(ctx, params)
				} else if h.s.TaskLock != nil {
					h.s.TaskLock.ReleaseTask(kbID, jobID)
				}
			})
		}
	}
	listing.JobID = jobIDPtr
	listing.AutoFetchQueued = autoFetchQueued
	h.s.WriteJSON(w, http.StatusOK, listing)
}

func (h *kbHandlers) kbDeleteURLEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbDeleteURLCommon(w, r, kbID)
}

func (h *kbHandlers) kbDeleteURLCommon(w http.ResponseWriter, r *http.Request, kbID string) {
	urlID, ok := kbRequiredIntQuery(w, h.s, r, "url_id")
	if !ok {
		return
	}
	var rowKBID string
	err := h.s.DB.QueryRowContext(r.Context(), `SELECT kb_id FROM url_sources WHERE id = ?`, urlID).Scan(&rowKBID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.s.WriteError(w, http.StatusNotFound, "URL not found")
			return
		}
		kbWriteErr(h.s, w, err)
		return
	}
	if rowKBID != kbID {
		h.s.WriteError(w, http.StatusNotFound, "URL not found")
		return
	}
	if h.deps.URLs != nil {
		if _, err := h.deps.URLs.DeleteURLDocuments(r.Context(), kbID, nil, []int64{urlID}); err != nil {
			kbWriteErr(h.s, w, err)
			return
		}
	}
	if _, err := h.s.DB.ExecContext(r.Context(), `DELETE FROM url_sources WHERE id = ? AND kb_id = ?`, urlID, kbID); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (h *kbHandlers) kbClearURLsEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbClearURLsCommon(w, r, kbID, nil)
}

func (h *kbHandlers) kbClearURLsCommon(w http.ResponseWriter, r *http.Request, kbID string, sourceAgentID *string) {
	var deletedURLCount int
	if err := h.s.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM url_sources WHERE kb_id = ?`, kbID).Scan(&deletedURLCount); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	counters := map[string]int{"docs": 0, "chunks": 0, "qdrant": 0, "files": 0}
	if h.deps.URLs != nil {
		result, err := h.deps.URLs.DeleteURLDocuments(r.Context(), kbID, sourceAgentID, nil)
		if err != nil {
			kbWriteErr(h.s, w, err)
			return
		}
		if result != nil {
			counters = result
		}
	}
	if _, err := h.s.DB.ExecContext(r.Context(), `DELETE FROM url_sources WHERE kb_id = ?`, kbID); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, map[string]any{
		"success":              true,
		"message":              "All URLs and their knowledge base data cleared successfully",
		"deleted_count":        deletedURLCount,
		"deleted_url_count":    deletedURLCount,
		"deleted_doc_count":    counters["docs"],
		"deleted_chunk_count":  counters["chunks"],
		"deleted_qdrant_count": counters["qdrant"],
		"deleted_files_count":  counters["files"],
	})
}

func (h *kbHandlers) kbRefetchURLsEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbRefetchURLsCommon(w, r, kbID, nil)
}

func (h *kbHandlers) kbRefetchURLsCommon(w http.ResponseWriter, r *http.Request, kbID string, sourceAgentID *string) {
	var req models.URLRefetchRequest
	if r.Body != nil {
		if err := h.s.DecodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
			h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
			return
		}
	}
	if len(req.URLIDs) > 500 {
		h.s.writeBodyFieldError(w, "url_ids", "List should have at most 500 items after validation")
		return
	}
	if h.s.TaskLock == nil {
		h.s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	jobID := "refetch_" + kbID + "_" + kbRandomSuffix()
	acquired, lockErr := h.s.TaskLock.AcquireTask(kbID, crawler.TaskTypeURLRefetch, jobID)
	if !acquired {
		h.s.WriteError(w, http.StatusLocked, fmt.Sprintf("Refetch already in progress: %s", lockErr))
		return
	}
	params := kb.URLRefetchParams{
		KBID:          kbID,
		URLIDs:        req.URLIDs,
		Force:         req.Force,
		JobID:         jobID,
		SourceAgentID: sourceAgentID,
		ReleaseLock:   true,
	}
	kbRunAsync(h, func(ctx context.Context) {
		if h.deps.URLs != nil {
			_ = h.deps.URLs.ProcessURLRefetch(ctx, params)
		} else if h.s.TaskLock != nil {
			h.s.TaskLock.ReleaseTask(kbID, jobID)
		}
	})
	h.s.WriteJSON(w, http.StatusOK, &models.URLRefetchResponse{
		JobID:   jobID,
		Status:  "queued",
		Message: "URL refetch queued",
	})
}

func (h *kbHandlers) kbCancelURLTasksEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbCancelURLTasksCommon(w, kbID)
}

func (h *kbHandlers) kbCancelURLTasksCommon(w http.ResponseWriter, kbID string) {
	ids := []string{}
	if h.s.TaskLock != nil {
		ids = h.s.TaskLock.CancelTasks(kbID, crawler.TaskTypeURLCrawl, crawler.TaskTypeURLRefetch)
	}
	if ids == nil {
		ids = []string{}
	}
	message := "No active tasks"
	if len(ids) > 0 {
		message = fmt.Sprintf("Cancelled %d task(s)", len(ids))
	}
	h.s.WriteJSON(w, http.StatusOK, &models.URLCancelResponse{
		Cancelled: len(ids),
		TaskIDs:   ids,
		Message:   message,
	})
}

func (h *kbHandlers) kbCrawlSiteEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbCrawlSiteCommon(w, r, kbID, nil)
}

func (h *kbHandlers) kbCrawlSiteCommon(w http.ResponseWriter, r *http.Request, kbID string, sourceAgentID *string) {
	var req models.SiteCrawlRequest
	if err := h.s.DecodeJSON(r, &req); err != nil {
		h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	trimmed := strings.TrimSpace(req.URL)
	if trimmed == "" {
		h.s.writeBodyFieldError(w, "url", "String should have at least 1 character")
		return
	}
	if len([]rune(trimmed)) > 2048 {
		h.s.writeBodyFieldError(w, "url", "URL exceeds maximum length")
		return
	}
	if safe, _ := crawler.ValidateURLSafe(trimmed, kbSSRFEnabled(h.s)); !safe {
		h.s.writeBodyFieldError(w, "url", fmt.Sprintf("Invalid URL: %s", trimmed))
		return
	}
	maxDepth := req.MaxDepth
	if maxDepth == 0 {
		maxDepth = 2
	}
	if maxDepth < 1 || maxDepth > 5 {
		h.s.writeBodyFieldError(w, "max_depth", "Input should be greater than or equal to 1 and less than or equal to 5")
		return
	}
	maxPages := req.MaxPages
	if maxPages == 0 {
		maxPages = 20
	}
	if maxPages < 1 || maxPages > 500 {
		h.s.writeBodyFieldError(w, "max_pages", "Input should be greater than or equal to 1 and less than or equal to 500")
		return
	}
	jobID := "crawl_" + kbID + "_" + kbRandomSuffix()
	if h.s.TaskLock == nil {
		h.s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	acquired, lockErr := h.s.TaskLock.AcquireTask(kbID, crawler.TaskTypeURLCrawl, jobID)
	if !acquired {
		h.s.WriteError(w, http.StatusLocked, fmt.Sprintf("Crawl already in progress: %s", lockErr))
		return
	}
	params := kb.SiteCrawlParams{
		KBID:          kbID,
		StartURL:      trimmed,
		URL:           trimmed,
		MaxDepth:      maxDepth,
		MaxPages:      maxPages,
		JobID:         jobID,
		SourceAgentID: sourceAgentID,
	}
	kbRunAsync(h, func(ctx context.Context) {
		if h.deps.URLs != nil {
			_ = h.deps.URLs.ProcessSiteCrawl(ctx, params)
		} else if h.s.TaskLock != nil {
			h.s.TaskLock.ReleaseTask(kbID, jobID)
		}
	})
	h.s.WriteJSON(w, http.StatusOK, &models.SiteCrawlResponse{
		JobID:      jobID,
		Status:     "queued",
		Discovered: 0,
		Created:    0,
		Message:    "Site crawl queued",
	})
}

func (h *kbHandlers) kbDiscoverURLsEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbDiscoverURLsCommon(w, r, workspaceID)
}

func (h *kbHandlers) kbDiscoverURLsCommon(w http.ResponseWriter, r *http.Request, workspaceID int64) {
	rawURL, ok := kbRequiredQuery(w, h.s, r, "url")
	if !ok {
		return
	}
	maxDepth, ok := kbParseOptionalIntQuery(w, h.s, r, "max_depth", 1, nil, nil)
	if !ok {
		return
	}
	maxPages, ok := kbParseOptionalIntQuery(w, h.s, r, "max_pages", 10, nil, nil)
	if !ok {
		return
	}
	if safe, reason := crawler.ValidateURLSafe(rawURL, kbSSRFEnabled(h.s)); !safe {
		h.s.WriteError(w, http.StatusBadRequest, "Unsafe URL: "+reason)
		return
	}
	cr := h.deps.Crawler
	if cr == nil {
		cr = crawler.NewCrawler(h.s.Cfg)
	}
	results, err := cr.DiscoverSubpages(r.Context(), rawURL, maxDepth, maxPages, "", workspaceID)
	if err != nil {
		if strings.Contains(err.Error(), "Unsafe URL:") {
			h.s.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		kbWriteErr(h.s, w, err)
		return
	}
	urls := make([]string, 0, len(results))
	for _, item := range results {
		if strings.TrimSpace(item.URL) != "" {
			urls = append(urls, item.URL)
		}
	}
	h.s.WriteJSON(w, http.StatusOK, map[string]any{
		"discovered": len(results),
		"urls":       urls,
		"message":    fmt.Sprintf("Discovered %d URLs", len(urls)),
	})
}

// ---------- KB-scoped file endpoints ----------

const kbDocumentSelectColumns = `id, kb_id, tenant_id, source_agent_id, filename, file_type,
	status, chunk_count, error_message, item_hash, processing_stage,
	file_size, storage_path, metadata_json, created_at`

func kbScanDocument(sc rowScanner) (*models.KbDocument, error) {
	var doc models.KbDocument
	var tenantID, sourceAgentID, fileType, status, errorMessage, itemHash, stage, storagePath, metadataJSON sql.NullString
	var chunkCount, fileSize sql.NullInt64
	err := sc.Scan(
		&doc.ID, &doc.KBID, &tenantID, &sourceAgentID, &doc.Filename,
		&fileType, &status, &chunkCount, &errorMessage, &itemHash,
		&stage, &fileSize, &storagePath, &metadataJSON, &doc.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	if tenantID.Valid {
		v := tenantID.String
		doc.TenantID = &v
	}
	if sourceAgentID.Valid {
		v := sourceAgentID.String
		doc.SourceAgentID = &v
	}
	if fileType.Valid {
		v := fileType.String
		doc.FileType = &v
	}
	if status.Valid {
		v := status.String
		doc.Status = &v
	}
	if chunkCount.Valid {
		v := int(chunkCount.Int64)
		doc.ChunkCount = &v
	}
	if errorMessage.Valid {
		v := errorMessage.String
		doc.ErrorMessage = &v
	}
	if itemHash.Valid {
		v := itemHash.String
		doc.ItemHash = &v
	}
	if stage.Valid {
		v := stage.String
		doc.ProcessingStage = &v
	}
	if fileSize.Valid {
		v := fileSize.Int64
		doc.FileSize = &v
	}
	if storagePath.Valid {
		v := storagePath.String
		doc.StoragePath = &v
	}
	if metadataJSON.Valid {
		v := metadataJSON.String
		doc.MetadataJSON = &v
	}
	return &doc, nil
}

func (h *kbHandlers) kbListFilesEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireWorkspaceAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbListFilesCommon(w, r, kbID, nil)
}

func (h *kbHandlers) kbListFilesCommon(w http.ResponseWriter, r *http.Request, kbID string, sourceAgentID *string) {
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
	if limit <= 0 {
		limit = 100
	}
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	if source == "" {
		source = "all"
	}
	if source != "all" && source != "own" {
		h.s.writeQueryFieldError(w, "source", "Input should be 'all' or 'own'")
		return
	}
	where := []string{"kb_id = ?", `filename NOT LIKE ? ESCAPE '\'`}
	args := []any{kbID, kb.URLDocPrefix}
	if source == "own" && sourceAgentID != nil {
		where = append(where, "(source_agent_id = ? OR source_agent_id IS NULL)")
		args = append(args, *sourceAgentID)
	}
	whereSQL := " WHERE " + strings.Join(where, " AND ")
	var total int
	if err := h.s.DB.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM kb_documents`+whereSQL, args...).Scan(&total); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	query := `SELECT ` + kbDocumentSelectColumns + ` FROM kb_documents` + whereSQL +
		` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	listArgs := append(append([]any{}, args...), limit, skip)
	rows, err := h.s.DB.QueryContext(r.Context(), query, listArgs...)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	defer rows.Close()
	items := make([]models.FileItem, 0)
	for rows.Next() {
		doc, err := kbScanDocument(rows)
		if err != nil {
			kbWriteErr(h.s, w, err)
			return
		}
		status := ""
		if doc.Status != nil {
			status = *doc.Status
		}
		var errorMessage *string
		var errorDetail *string
		if status == "error" {
			status = "failed"
			if doc.ErrorMessage != nil && *doc.ErrorMessage != "" {
				value := *doc.ErrorMessage
				errorDetail = &value
			}
			rawDetail := ""
			if errorDetail != nil {
				rawDetail = *errorDetail
			}
			localized := i18n.LocalizeDocumentProcessingError(rawDetail, h.s.requestLocale(r))
			errorMessage = &localized
		}
		fileSize := int64(0)
		if doc.FileSize != nil {
			fileSize = *doc.FileSize
		}
		fileType := ""
		if doc.FileType != nil {
			fileType = *doc.FileType
		}
		items = append(items, models.FileItem{
			ID:              doc.ID,
			Filename:        doc.Filename,
			FileSize:        &fileSize,
			FileType:        &fileType,
			Status:          status,
			ErrorMessage:    errorMessage,
			ErrorDetail:     errorDetail,
			ProcessingStage: doc.ProcessingStage,
			CreatedAt:       doc.CreatedAt,
		})
	}
	if err := rows.Err(); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, &models.FileListResponse{
		Files: items,
		Total: total,
		Quota: map[string]int{"used": total, "max": 500},
	})
}

func (h *kbHandlers) kbUploadFilesEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	row, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID)
	if !ok {
		return
	}
	h.kbUploadFilesCommon(w, r, row, nil)
}

func (h *kbHandlers) kbUploadFilesCommon(w http.ResponseWriter, r *http.Request, kbRow *models.KnowledgeBase, sourceAgentID *string) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		h.s.WriteFieldValidationError(w, []string{"body", "files"}, "Field required")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	headers := r.MultipartForm.File["files"]
	if len(headers) == 0 {
		headers = r.MultipartForm.File["file"]
	}
	if len(headers) == 0 {
		h.s.WriteFieldValidationError(w, []string{"body", "files"}, "Field required")
		return
	}
	if len(headers) > models.MaxFilesPerUpload {
		h.s.WriteError(w, http.StatusBadRequest, fmt.Sprintf("Max %d files per upload", models.MaxFilesPerUpload))
		return
	}
	workspaceID := kbRow.WorkspaceID
	kbID := kbRow.ID
	items := make([]models.FileItem, 0)
	errorsList := make([]string, 0)
	acceptedIDs := make([]string, 0)
	uploaded := 0
	failed := 0
	for _, header := range headers {
		rawName := header.Filename
		if rawName == "" {
			rawName = "unnamed"
		}
		filename := docparse.SanitiseUploadFilename(rawName)
		if filename == "" {
			failed++
			errorsList = append(errorsList, fmt.Sprintf("%q: unusable filename", rawName))
			continue
		}
		ext := ""
		if idx := strings.LastIndex(filename, "."); idx >= 0 {
			ext = strings.ToLower(filename[idx+1:])
		}
		if !models.AllowedExtensions[ext] {
			failed++
			errorsList = append(errorsList, fmt.Sprintf("%s: unsupported .%s", filename, ext))
			continue
		}
		file, err := header.Open()
		if err != nil {
			failed++
			errorsList = append(errorsList, fmt.Sprintf("%s: %s", filename, err.Error()))
			continue
		}
		content, readErr := io.ReadAll(io.LimitReader(file, models.MaxFileSize+1))
		_ = file.Close()
		if readErr != nil {
			failed++
			errorsList = append(errorsList, fmt.Sprintf("%s: %s", filename, readErr.Error()))
			continue
		}
		if len(content) > models.MaxFileSize {
			failed++
			errorsList = append(errorsList, fmt.Sprintf("%s: exceeds 20MB limit", filename))
			continue
		}
		if len(content) == 0 {
			failed++
			errorsList = append(errorsList, fmt.Sprintf("Empty file: %s (0 bytes)", filename))
			continue
		}
		doc, err := h.deps.DocProc.CreateDocumentRecord(r.Context(), h.s.DB, workspaceID, kbID, filename, int64(len(content)), sourceAgentID)
		if err != nil {
			failed++
			errorsList = append(errorsList, fmt.Sprintf("%s: %s", filename, err.Error()))
			continue
		}
		storagePath, err := h.deps.DocProc.SaveUploadedFile(workspaceID, kbID, doc.ID, filename, content)
		if err != nil {
			failed++
			errorsList = append(errorsList, fmt.Sprintf("%s: %s", filename, err.Error()))
			_, _ = h.s.DB.ExecContext(r.Context(), `DELETE FROM kb_documents WHERE id = ?`, doc.ID)
			continue
		}
		if _, err := h.s.DB.ExecContext(r.Context(),
			`UPDATE kb_documents SET storage_path = ?, file_type = ?, status = 'processing', processing_stage = 'uploaded' WHERE id = ?`,
			storagePath, ext, doc.ID,
		); err != nil {
			failed++
			errorsList = append(errorsList, fmt.Sprintf("%s: %s", filename, err.Error()))
			continue
		}
		mime := models.ExtToMime[ext]
		if mime == "" {
			mime = ext
		}
		fileSize := int64(len(content))
		stage := "uploaded"
		items = append(items, models.FileItem{
			ID:              doc.ID,
			Filename:        filename,
			FileSize:        &fileSize,
			FileType:        &mime,
			Status:          "processing",
			ProcessingStage: &stage,
			CreatedAt:       doc.CreatedAt,
		})
		uploaded++
		acceptedIDs = append(acceptedIDs, doc.ID)
	}
	if h.deps.DocProc != nil {
		for _, docID := range acceptedIDs {
			id := docID
			kbRunAsync(h, func(ctx context.Context) {
				_ = h.deps.DocProc.ProcessDocument(ctx, id, kbID)
			})
		}
	}
	h.s.WriteJSON(w, http.StatusOK, &models.FileUploadResponse{
		Uploaded: uploaded,
		Failed:   failed,
		Files:    items,
		Errors:   errorsList,
	})
}

func (h *kbHandlers) kbDeleteFileEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbDeleteFileCommon(w, r, kbID)
}

func (h *kbHandlers) kbDeleteFileCommon(w http.ResponseWriter, r *http.Request, kbID string) {
	fileID, ok := kbRequiredQuery(w, h.s, r, "file_id")
	if !ok {
		return
	}
	var existing string
	err := h.s.DB.QueryRowContext(r.Context(), `SELECT id FROM kb_documents WHERE id = ? AND kb_id = ?`, fileID, kbID).Scan(&existing)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			h.s.WriteError(w, http.StatusNotFound, "File not found")
			return
		}
		kbWriteErr(h.s, w, err)
		return
	}
	if err := h.deps.DocProc.DeleteDocument(r.Context(), kbID, fileID); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (h *kbHandlers) kbClearFilesEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbClearFilesCommon(w, r, kbID)
}

func (h *kbHandlers) kbClearFilesCommon(w http.ResponseWriter, r *http.Request, kbID string) {
	rows, err := h.s.DB.QueryContext(r.Context(),
		`SELECT id FROM kb_documents WHERE kb_id = ? AND filename NOT LIKE ? ESCAPE '\'`, kbID, kb.URLDocPrefix)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			kbWriteErr(h.s, w, err)
			return
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		kbWriteErr(h.s, w, err)
		return
	}
	rows.Close()
	for _, id := range ids {
		if h.deps.DocProc != nil {
			if err := h.deps.DocProc.DeleteDocument(r.Context(), kbID, id); err != nil {
				log.Printf("Failed to delete document %s: %v", id, err)
			}
		}
	}
	h.s.WriteJSON(w, http.StatusOK, map[string]any{
		"success":       true,
		"message":       "All files cleared successfully",
		"deleted_count": len(ids),
	})
}

// ---------- index & sources summary ----------

func (h *kbHandlers) kbRebuildIndexEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireSuperAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbRebuildIndexCommon(w, r, kbID, nil)
}

func (h *kbHandlers) kbRebuildIndexCommon(w http.ResponseWriter, r *http.Request, kbID string, sourceAgentID *string) {
	var req models.IndexRebuildRequest
	if r.Body != nil {
		if err := h.s.DecodeJSON(r, &req); err != nil && !errors.Is(err, io.EOF) {
			h.s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
			return
		}
	}
	if h.s.TaskLock == nil {
		h.s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	jobID := "rebuild_" + kbID + "_" + kbRandomSuffix()
	acquired, lockErr := h.s.TaskLock.AcquireTask(kbID, crawler.TaskTypeIndexRebuild, jobID)
	if !acquired {
		h.s.WriteError(w, http.StatusLocked, fmt.Sprintf("Index rebuild already in progress: %s", lockErr))
		return
	}
	force := req.Force
	kbRunAsync(h, func(ctx context.Context) {
		if h.deps.URLs != nil {
			_ = h.deps.URLs.ProcessIndexRebuild(ctx, kbID, force, jobID, sourceAgentID)
		} else if h.s.TaskLock != nil {
			h.s.TaskLock.ReleaseTask(kbID, jobID)
		}
	})
	h.s.WriteJSON(w, http.StatusOK, &models.IndexRebuildResponse{
		JobID:   jobID,
		Status:  "queued",
		Message: "Index rebuild queued",
	})
}

func kbTaskStatus(lock *crawler.TaskLock, kbID string) (string, *string) {
	state := "idle"
	if lock == nil {
		return state, nil
	}
	isRebuilding := lock.IsTaskRunning(kbID, crawler.TaskTypeIndexRebuild)
	isCrawling := lock.IsTaskRunning(kbID, crawler.TaskTypeURLCrawl)
	isRefetching := lock.IsTaskRunning(kbID, crawler.TaskTypeURLRefetch)
	if isRebuilding {
		state = "rebuilding"
	} else if isCrawling || isRefetching {
		state = "indexing"
	}
	active := lock.GetActiveTasks(kbID)
	ids := sortedKeys(active)
	priority := map[crawler.TaskType]int{
		crawler.TaskTypeIndexRebuild: 0,
		crawler.TaskTypeURLCrawl:     1,
		crawler.TaskTypeURLRefetch:   2,
	}
	bestID := ""
	bestPriority := 99
	for _, id := range ids {
		task := active[id]
		if value, ok := priority[task.Type]; ok && value < bestPriority {
			bestPriority = value
			bestID = id
		}
	}
	if bestID == "" {
		return state, nil
	}
	value := bestID
	return state, &value
}

func (h *kbHandlers) kbIndexStatusEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireWorkspaceAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	state, jobID := kbTaskStatus(h.s.TaskLock, kbID)
	h.s.WriteJSON(w, http.StatusOK, &models.KbIndexStatusResponse{
		KBID:   kbID,
		JobID:  jobID,
		Status: state,
		Result: nil,
	})
}

func (h *kbHandlers) kbSourcesSummaryEndpoint(w http.ResponseWriter, r *http.Request) {
	_, workspaceID, ok := kbRequireWorkspaceAdmin(h.s, w, r)
	if !ok {
		return
	}
	kbID := r.PathValue("kb_id")
	if _, ok := kbLoadWorkspaceKB(h, w, r, kbID, workspaceID); !ok {
		return
	}
	h.kbSourcesSummaryCommon(w, r, kbID)
}

func (h *kbHandlers) kbSourcesSummaryCommon(w http.ResponseWriter, r *http.Request, kbID string) {
	summary, err := h.deps.KB.BuildSourcesSummary(r.Context(), kbID)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, summary)
}

// ---------- legacy agent-scoped aliases ----------

func (h *kbHandlers) kbLegacyContext(w http.ResponseWriter, r *http.Request) (*models.Agent, string, bool) {
	agentID, ok := kbRequiredQuery(w, h.s, r, "agent_id")
	if !ok {
		return nil, "", false
	}
	admin, status, detail, headers := h.s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		h.s.WriteErrorWithHeaders(w, status, detail, headers)
		return nil, "", false
	}
	agent, status, detail := h.s.RequireAgentAdmin(r.Context(), agentID, admin)
	if status != 0 {
		h.s.WriteError(w, status, detail)
		return nil, "", false
	}
	if agent.KBID == nil || *agent.KBID == "" {
		h.s.WriteError(w, http.StatusConflict, "Agent has no knowledge base bound. Bind one first.")
		return nil, "", false
	}
	return agent, *agent.KBID, true
}

func (h *kbHandlers) kbLegacySourcesSummary(w http.ResponseWriter, r *http.Request) {
	if _, ok := kbRequireAdmin(h.s, w, r); !ok {
		return
	}
	_, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	h.kbSourcesSummaryCommon(w, r, kbID)
}

func (h *kbHandlers) kbLegacyListURLs(w http.ResponseWriter, r *http.Request) {
	_, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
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
	listing, err := h.deps.KB.BuildURLList(r.Context(), kbID, skip, limit)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, listing)
}

func (h *kbHandlers) kbLegacyCreateURLs(w http.ResponseWriter, r *http.Request) {
	agent, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	agentID := agent.ID
	h.kbCreateURLsCommon(w, r, kbID, &agentID)
}

func (h *kbHandlers) kbLegacyDeleteURL(w http.ResponseWriter, r *http.Request) {
	_, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	h.kbDeleteURLCommon(w, r, kbID)
}

func (h *kbHandlers) kbLegacyClearURLs(w http.ResponseWriter, r *http.Request) {
	agent, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	agentID := agent.ID
	h.kbClearURLsCommon(w, r, kbID, &agentID)
}

func (h *kbHandlers) kbLegacyListFiles(w http.ResponseWriter, r *http.Request) {
	agent, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	agentID := agent.ID
	h.kbListFilesCommon(w, r, kbID, &agentID)
}

func (h *kbHandlers) kbLegacyUploadFiles(w http.ResponseWriter, r *http.Request) {
	agent, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	row, err := h.deps.KB.GetKnowledgeBaseByID(r.Context(), kbID)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	if row == nil {
		h.s.WriteError(w, http.StatusNotFound, "Knowledge base not found")
		return
	}
	agentID := agent.ID
	h.kbUploadFilesCommon(w, r, row, &agentID)
}

func (h *kbHandlers) kbLegacyDeleteFile(w http.ResponseWriter, r *http.Request) {
	_, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	h.kbDeleteFileCommon(w, r, kbID)
}

func (h *kbHandlers) kbLegacyClearFiles(w http.ResponseWriter, r *http.Request) {
	_, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	h.kbClearFilesCommon(w, r, kbID)
}

func (h *kbHandlers) kbLegacyRefetchURLs(w http.ResponseWriter, r *http.Request) {
	agent, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	agentID := agent.ID
	h.kbRefetchURLsCommon(w, r, kbID, &agentID)
}

func (h *kbHandlers) kbLegacyCancelURLTasks(w http.ResponseWriter, r *http.Request) {
	_, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	h.kbCancelURLTasksCommon(w, kbID)
}

func (h *kbHandlers) kbLegacyRepairIndexedStatus(w http.ResponseWriter, r *http.Request) {
	_, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	result, err := h.deps.URLs.RepairURLIndexedStatus(r.Context(), kbID)
	if err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, result)
}

func (h *kbHandlers) kbLegacyCrawlSite(w http.ResponseWriter, r *http.Request) {
	agent, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	agentID := agent.ID
	h.kbCrawlSiteCommon(w, r, kbID, &agentID)
}

func (h *kbHandlers) kbLegacyDiscoverURLs(w http.ResponseWriter, r *http.Request) {
	agent, _, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	h.kbDiscoverURLsCommon(w, r, agent.WorkspaceID)
}

func (h *kbHandlers) kbLegacyRebuildIndex(w http.ResponseWriter, r *http.Request) {
	agent, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	agentID := agent.ID
	h.kbRebuildIndexCommon(w, r, kbID, &agentID)
}

func (h *kbHandlers) kbLegacyIndexStatus(w http.ResponseWriter, r *http.Request) {
	agent, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	state, jobID := kbTaskStatus(h.s.TaskLock, kbID)
	h.s.WriteJSON(w, http.StatusOK, &models.IndexStatusResponse{
		AgentID: agent.ID,
		JobID:   jobID,
		Status:  state,
		Result:  nil,
	})
}

func (h *kbHandlers) kbLegacyIndexInfo(w http.ResponseWriter, r *http.Request) {
	agent, kbID, ok := h.kbLegacyContext(w, r)
	if !ok {
		return
	}
	var urlsIndexed, filesIndexed int
	if err := h.s.DB.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM url_sources WHERE kb_id = ? AND is_indexed = 1`, kbID,
	).Scan(&urlsIndexed); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	if err := h.s.DB.QueryRowContext(r.Context(),
		`SELECT COUNT(*) FROM kb_documents WHERE kb_id = ? AND status = 'ready'`, kbID,
	).Scan(&filesIndexed); err != nil {
		kbWriteErr(h.s, w, err)
		return
	}
	h.s.WriteJSON(w, http.StatusOK, &models.IndexInfoResponse{
		AgentID:      agent.ID,
		URLsIndexed:  urlsIndexed,
		FilesIndexed: filesIndexed,
		IndexExists:  true,
		Status:       "ready",
	})
}
