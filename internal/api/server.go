package api

import (
	"context"
	"database/sql"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/haoyiyin/basjoo/internal/config"
	"github.com/haoyiyin/basjoo/internal/crawler"
	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/middleware"
	"github.com/haoyiyin/basjoo/internal/models"
	"github.com/haoyiyin/basjoo/internal/ws"
)

// Hooks carries the extension seams between the W2B core API and the Wave 3B
// surfaces (chat, knowledge bases, Q&A, attachments) plus the optional embedded
// SPA/static assets.
type Hooks struct {
	OnExampleSeed           func(ctx context.Context, workspaceID int64)
	OnDeleteExampleAgent    func(ctx context.Context, tx *sql.Tx, agent *models.Agent) error
	OnRemoveAttachmentFiles func(sessionDBIDs []string) int
	WidgetSDKBytes          func() ([]byte, error)
	StaticAsset             func(name string) ([]byte, string, bool)
	SPAHandler              http.Handler
	RegisterExtraRoutes     func(s *Server, mux *http.ServeMux)
}

// Server is the core HTTP/WebSocket server. Its fields are exported so extra
// route modules can reuse the database, config, encryptor, hub and limiters.
type Server struct {
	DB             *sql.DB
	Cfg            *config.Config
	Enc            *crypto.Encryptor
	Hub            *ws.Hub
	TaskLock       *crawler.TaskLock
	PublicLimiter  *middleware.PublicLimiter
	LoginLimiter   *middleware.LoginRateLimiter
	AgentLimiter   *middleware.AgentChatRateLimiter
	TrustedProxies []*net.IPNet
	Hooks          Hooks

	mux         *http.ServeMux
	bootstrapMu sync.Mutex
	handler     http.Handler
}

// NewServer builds the complete core server, registers every W2B route, invokes
// the optional extra-route hook and wraps the pre-router + mux in the shared
// middleware chain.
func NewServer(sqlDB *sql.DB, cfg *config.Config, enc *crypto.Encryptor, hub *ws.Hub, hooks Hooks) *Server {
	if cfg == nil {
		cfg = &config.Config{
			AccessTokenExpireMinutes: 1440,
			Algorithm:                "HS256",
			RateLimitPerMinute:       100,
			RateLimitBurstSize:       100,
		}
	}
	taskLock := crawler.DefaultTaskLock
	if taskLock == nil {
		taskLock = crawler.NewTaskLock()
	}

	s := &Server{
		DB:             sqlDB,
		Cfg:            cfg,
		Enc:            enc,
		Hub:            hub,
		TaskLock:       taskLock,
		PublicLimiter:  middleware.NewPublicLimiter(),
		LoginLimiter:   middleware.NewLoginRateLimiter(),
		AgentLimiter:   middleware.NewAgentChatRateLimiter(),
		TrustedProxies: middleware.TrustedProxies(cfg.TrustedProxyIPsList()),
		Hooks:          hooks,
		mux:            http.NewServeMux(),
	}

	s.registerRoutes()
	if s.Hooks.RegisterExtraRoutes != nil {
		s.Hooks.RegisterExtraRoutes(s, s.mux)
	}

	var h http.Handler = http.HandlerFunc(s.route)
	h = middleware.LoggingMiddleware()(h)
	h = middleware.BodyLimitMiddleware(cfg, s.TrustedProxies)(h)
	h = middleware.RateLimitMiddleware(cfg, s.TrustedProxies, s.PublicLimiter)(h)
	h = middleware.I18nMiddleware()(h)
	h = middleware.CORSMiddleware(cfg)(h)
	h = middleware.RecoveryMiddleware(cfg)(h)
	s.handler = h
	return s
}

// Handler returns the complete HTTP handler including middleware.
func (s *Server) Handler() http.Handler {
	if s == nil {
		return http.NotFoundHandler()
	}
	if s.handler == nil {
		return s
	}
	return s.handler
}

// ServeHTTP lets *Server be used directly as an http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.Handler().ServeHTTP(w, r)
}

// route is the pre-router mounted inside the middleware chain. It intercepts
// colon-action paths that Go's ServeMux cannot express (a wildcard must occupy
// an entire path segment) before delegating everything else to the mux.
func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		if agentID, ok := matchColonAction(r.URL.Path, "/api/v1/agents/", ":restore"); ok {
			s.handleRestoreAgent(w, r, agentID)
			return
		}
		if agentID, ok := matchColonAction(r.URL.Path, "/api/v1/agents/", ":pause"); ok {
			s.handlePauseAgent(w, r, agentID)
			return
		}
		if agentID, ok := matchColonAction(r.URL.Path, "/api/v1/agents/", ":resume"); ok {
			s.handleResumeAgent(w, r, agentID)
			return
		}
		if messageID, ok := matchColonAction(r.URL.Path, "/api/v1/admin/sessions/unanswered/", ":dismiss"); ok {
			s.handleDismissUnanswered(w, r, messageID)
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

func matchColonAction(path, prefix, suffix string) (string, bool) {
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", false
	}
	rest := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	if rest == "" || strings.Contains(rest, "/") {
		return "", false
	}
	return rest, true
}

func (s *Server) registerRoutes() {
	mux := s.mux

	// Core & static.
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /sdk.js", s.handleSDKJS)
	mux.HandleFunc("GET /basjoo-logo.png", s.handleLogo)
	mux.HandleFunc("GET /widget-demo", s.handleWidgetDemo)
	mux.HandleFunc("/", s.handleRootFallback)

	// Auth & admin users.
	mux.HandleFunc("POST /api/admin/register", s.handleRegister)
	mux.HandleFunc("POST /api/admin/login", s.handleLogin)
	mux.HandleFunc("GET /api/admin/me", s.handleMe)
	mux.HandleFunc("POST /api/admin/me/password", s.handleChangeOwnPassword)
	mux.HandleFunc("GET /api/admin/registration-settings", s.handleGetRegistrationSettings)
	mux.HandleFunc("PATCH /api/admin/registration-settings", s.handlePatchRegistrationSettings)
	mux.HandleFunc("GET /api/admin/users", s.handleListAdminUsers)
	mux.HandleFunc("POST /api/admin/users", s.handleCreateAdminUser)
	mux.HandleFunc("PATCH /api/admin/users/{admin_id}", s.handleUpdateAdminUser)
	mux.HandleFunc("DELETE /api/admin/users/{admin_id}", s.handleDeleteAdminUser)

	// Agents, members, procedures, fixed facts, quota, models, tasks.
	mux.HandleFunc("GET /api/v1/agents", s.handleListAgents)
	mux.HandleFunc("POST /api/v1/agents", s.handleCreateAgent)
	mux.HandleFunc("GET /api/v1/agent", s.handleGetAgent)
	mux.HandleFunc("PUT /api/v1/agent", s.handleUpdateAgent)
	mux.HandleFunc("GET /api/v1/agents/{agent_id}", s.handleGetAgent)
	mux.HandleFunc("DELETE /api/v1/agents/{agent_id}", s.handleDeleteAgent)
	mux.HandleFunc("GET /api/v1/agent:default", s.handleDefaultAgent)
	mux.HandleFunc("GET /api/v1/agent:kb-status", s.handleAgentKBStatus)
	mux.HandleFunc("POST /api/v1/agent:test-ai-api", s.handleTestAIAPI)
	mux.HandleFunc("GET /api/v1/agents/{agent_id}/members", s.handleListAgentMembers)
	mux.HandleFunc("POST /api/v1/agents/{agent_id}/members", s.handleCreateAgentMember)
	mux.HandleFunc("DELETE /api/v1/agents/{agent_id}/members/{admin_id}", s.handleDeleteAgentMember)
	mux.HandleFunc("GET /api/v1/agents/{agent_id}/procedures", s.handleListProcedures)
	mux.HandleFunc("POST /api/v1/agents/{agent_id}/procedures", s.handleCreateProcedure)
	mux.HandleFunc("PUT /api/v1/agents/{agent_id}/procedures/{proc_id}", s.handleUpdateProcedure)
	mux.HandleFunc("DELETE /api/v1/agents/{agent_id}/procedures/{proc_id}", s.handleDeleteProcedure)
	mux.HandleFunc("PUT /api/v1/agents/{agent_id}/fixed-facts", s.handleUpdateFixedFacts)
	mux.HandleFunc("GET /api/v1/quota", s.handleGetQuota)
	mux.HandleFunc("POST /api/v1/models:list", s.handleListModels)
	mux.HandleFunc("GET /api/v1/tasks:status", s.handleTasksStatus)

	// Admin sessions, unanswered triage, visitor deletion, transcript email.
	mux.HandleFunc("GET /api/v1/admin/sessions", s.handleListSessions)
	mux.HandleFunc("GET /api/v1/admin/sessions/unanswered", s.handleListUnanswered)
	mux.HandleFunc("POST /api/v1/admin/sessions/send", s.handleSendSessionMessage)
	mux.HandleFunc("GET /api/v1/admin/sessions/{session_id}/messages", s.handleSessionMessages)
	mux.HandleFunc("POST /api/v1/admin/sessions/{session_id}/takeover", s.handleTakeoverSession)
	mux.HandleFunc("POST /api/v1/admin/sessions/{session_id}/reply", s.handleReplyToSession)
	mux.HandleFunc("POST /api/v1/admin/sessions/{session_id}/release", s.handleReleaseSession)
	mux.HandleFunc("POST /api/v1/admin/sessions/{session_id}/resolve", s.handleResolveSession)
	mux.HandleFunc("POST /api/v1/admin/sessions/{session_id}/reopen", s.handleReopenSession)
	mux.HandleFunc("POST /api/v1/admin/sessions/{session_id}/email-transcript", s.handleEmailTranscript)
	mux.HandleFunc("DELETE /api/v1/admin/visitors/{visitor_id}", s.handleDeleteVisitor)

	// Public config, embed loader, admin WebSocket.
	mux.HandleFunc("GET /api/v1/config:public", s.handlePublicConfig)
	mux.HandleFunc("GET /api/v1/agents/{agent_id}/embed.js", s.handleEmbedJS)
	mux.HandleFunc("GET /api/v1/ws/admin", s.handleAdminWS)

	// Leads, reply macros, analytics/stats/CSV.
	mux.HandleFunc("POST /api/v1/leads", s.handleSubmitLead)
	mux.HandleFunc("GET /api/v1/admin/leads", s.handleListLeads)
	mux.HandleFunc("GET /api/v1/admin/leads/{lead_id}", s.handleGetLead)
	mux.HandleFunc("PATCH /api/v1/admin/leads/{lead_id}", s.handlePatchLead)
	mux.HandleFunc("GET /api/v1/admin/macros", s.handleListMacros)
	mux.HandleFunc("POST /api/v1/admin/macros", s.handleCreateMacro)
	mux.HandleFunc("PATCH /api/v1/admin/macros/{macro_id}", s.handleUpdateMacro)
	mux.HandleFunc("DELETE /api/v1/admin/macros/{macro_id}", s.handleDeleteMacro)
	mux.HandleFunc("GET /api/v1/admin/analytics", s.handleAnalytics)
	mux.HandleFunc("GET /api/v1/admin/stats/overview", s.handleStatsOverview)
	mux.HandleFunc("GET /api/v1/admin/stats/export.csv", s.handleStatsExportCSV)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.WriteJSON(w, http.StatusOK, map[string]any{"status": "healthy"})
}

func (s *Server) handleRootFallback(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if s.Hooks.SPAHandler != nil && !strings.HasPrefix(path, "/api/") {
		s.Hooks.SPAHandler.ServeHTTP(w, r)
		return
	}
	if path == "/" && r.Method == http.MethodGet {
		appName := "Basjoo"
		if s.Cfg != nil && strings.TrimSpace(s.Cfg.AppName) != "" {
			appName = s.Cfg.AppName
		}
		s.WriteJSON(w, http.StatusOK, map[string]any{
			"message": "Welcome to " + appName + " API",
			"version": "1.0.0",
			"docs":    "/docs",
		})
		return
	}
	s.WriteError(w, http.StatusNotFound, "Not Found")
}

func (s *Server) staticAsset(name string) ([]byte, string, bool) {
	if s.Hooks.StaticAsset != nil {
		data, contentType, ok := s.Hooks.StaticAsset(name)
		if ok {
			return data, contentType, true
		}
	}
	return nil, "", false
}

func (s *Server) widgetSDKBytes() ([]byte, error) {
	if data, _, ok := s.staticAsset("sdk.js"); ok {
		return data, nil
	}
	if s.Hooks.WidgetSDKBytes != nil {
		return s.Hooks.WidgetSDKBytes()
	}
	return nil, sql.ErrNoRows
}

func (s *Server) handleSDKJS(w http.ResponseWriter, r *http.Request) {
	data, contentType, ok := s.staticAsset("sdk.js")
	if !ok && s.Hooks.WidgetSDKBytes != nil {
		if bundle, err := s.Hooks.WidgetSDKBytes(); err == nil {
			data, ok = bundle, true
		}
	}
	if !ok {
		s.WriteJSON(w, http.StatusOK, map[string]any{"error": "SDK not found"})
		return
	}
	if contentType == "" {
		contentType = "application/javascript"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleLogo(w http.ResponseWriter, r *http.Request) {
	data, contentType, ok := s.staticAsset("basjoo-logo.png")
	if !ok {
		s.WriteJSON(w, http.StatusOK, map[string]any{"error": "Logo not found"})
		return
	}
	if contentType == "" {
		contentType = "image/png"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleWidgetDemo(w http.ResponseWriter, r *http.Request) {
	data, contentType, ok := s.staticAsset("widget-demo.html")
	if !ok {
		data = []byte("<h1>Error: Demo page not found</h1>")
	}
	if contentType == "" {
		contentType = "text/html; charset=utf-8"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// Keep time imported for generated timestamps used by sibling files.
var _ = time.Now
