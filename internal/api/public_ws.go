package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/haoyiyin/basjoo/internal/chat"
	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/models"
)

func nonEmptyTrimmedPtr(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func (s *Server) handlePublicConfig(w http.ResponseWriter, r *http.Request) {
	apiBase := s.ResolvePublicOrigin(r)
	rest := apiBase
	if idx := strings.Index(apiBase, "://"); idx >= 0 {
		rest = apiBase[idx+3:]
	}
	wsScheme := "ws://"
	if strings.HasPrefix(apiBase, "https://") {
		wsScheme = "wss://"
	}
	wsBase := wsScheme + rest

	var agent *models.Agent
	agentID := r.URL.Query().Get("agent_id")
	var row *sql.Row
	if agentID != "" {
		row = s.DB.QueryRowContext(r.Context(), `SELECT `+agentColumns+` FROM agents WHERE id = ? AND is_active = 1 AND deleted_at IS NULL LIMIT 1`, agentID)
	} else {
		row = s.DB.QueryRowContext(r.Context(), `SELECT `+agentColumns+` FROM agents WHERE is_active = 1 AND deleted_at IS NULL ORDER BY created_at ASC LIMIT 1`)
	}
	found, err := scanAgent(row)
	if err == nil {
		agent = found
	} else if !errors.Is(err, sql.ErrNoRows) {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}

	var defaultAgentID any
	var widgetTitle any
	var widgetColor any
	var welcomeMessage any
	var businessHours any
	var awayMessage any
	var aiDisclosure any
	online := true
	prechatMode := "off"
	identityRequired := false
	if agent != nil {
		defaultAgentID = agent.ID
		if agent.WidgetTitle != nil {
			widgetTitle = *agent.WidgetTitle
		}
		if agent.WidgetColor != nil {
			widgetColor = *agent.WidgetColor
		}
		if agent.WelcomeMessage != nil {
			welcomeMessage = *agent.WelcomeMessage
		}
		online = chat.IsOnline(agent, time.Now())
		if payload := chat.ConfigPayload(agent); payload != nil {
			businessHours = payload
		}
		if away := chat.AwayMessage(agent); away != nil {
			awayMessage = *away
		}
		if disclosure := nonEmptyTrimmedPtr(agent.AIDisclosure); disclosure != nil {
			aiDisclosure = *disclosure
		}
		if strings.TrimSpace(agent.PrechatMode) != "" {
			prechatMode = agent.PrechatMode
		}
		identityRequired = chat.IdentityRequired(agent, s.Enc)
	}

	s.WriteJSON(w, http.StatusOK, map[string]any{
		"api_base":          apiBase,
		"ws_base":           wsBase,
		"default_agent_id":  defaultAgentID,
		"widget_title":      widgetTitle,
		"widget_color":      widgetColor,
		"welcome_message":   welcomeMessage,
		"online":            online,
		"business_hours":    businessHours,
		"away_message":      awayMessage,
		"ai_disclosure":     aiDisclosure,
		"prechat_mode":      prechatMode,
		"identity_required": identityRequired,
	})
}

func buildEmbedConfig(agent *models.Agent, apiBase string) map[string]any {
	allowedDomains := make([]string, 0)
	for _, origin := range parseStringSliceColumn(agent.AllowedWidgetOrigins) {
		if strings.TrimSpace(origin) != "" {
			allowedDomains = append(allowedDomains, origin)
		}
	}
	excludedPaths := make([]string, 0)
	for _, path := range parseStringSliceColumn(agent.ExcludedPaths) {
		if strings.TrimSpace(path) != "" {
			excludedPaths = append(excludedPaths, path)
		}
	}
	starters := make([]map[string]any, 0)
	for _, starter := range parseMapSliceColumn(agent.Starters) {
		if len(starter) > 0 {
			starters = append(starters, starter)
		}
	}
	cards := make([]map[string]any, 0)
	for _, card := range parseMapSliceColumn(agent.WidgetCards) {
		if len(card) > 0 {
			cards = append(cards, card)
		}
	}
	displayMode := agent.DisplayMode
	if displayMode != "bubble" && displayMode != "inline" && displayMode != "iframe" {
		displayMode = "bubble"
	}
	traffic := agent.TrafficPercentage
	if traffic < 0 {
		traffic = 0
	}
	if traffic > 100 {
		traffic = 100
	}
	var inlineContainer any
	if agent.InlineContainer != nil && *agent.InlineContainer != "" {
		inlineContainer = *agent.InlineContainer
	}
	return map[string]any{
		"agent_id":           agent.ID,
		"api_base":           apiBase,
		"allowed_domains":    allowedDomains,
		"excluded_paths":     excludedPaths,
		"display_mode":       displayMode,
		"starters":           starters,
		"cards":              cards,
		"traffic_percentage": traffic,
		"inline_container":   inlineContainer,
	}
}

func marshalJSONNoEscape(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buffer.Bytes(), "\n"), nil
}

const missingWidgetBundleScript = "// Basjoo: the widget bundle is missing on the server, so the chat did not start.\n" +
	"console.error('Basjoo: the widget bundle could not be loaded from the server. Rebuild it with `npm run sync-widget` in the Basjoo repository, then reload this page.');\n"

func (s *Server) handleEmbedJS(w http.ResponseWriter, r *http.Request) {
	agent, err := s.LoadAgentByID(r.Context(), r.PathValue("agent_id"))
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
	config := buildEmbedConfig(agent, s.ResolvePublicOrigin(r))
	configBytes, err := marshalJSONNoEscape(config)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	bundle, bundleErr := s.widgetSDKBytes()
	if bundleErr != nil || len(bundle) == 0 {
		bundle = []byte(missingWidgetBundleScript)
	}
	body := make([]byte, 0, len(configBytes)+len(bundle)+64)
	body = append(body, []byte("window.__BASJOO_CONFIG__ = ")...)
	body = append(body, configBytes...)
	body = append(body, []byte(";\n")...)
	body = append(body, bundle...)
	w.Header().Set("Content-Type", "application/javascript")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Server) closeWSAccept(w http.ResponseWriter, r *http.Request, code websocket.StatusCode, reason string) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	_ = conn.Close(code, reason)
}

func (s *Server) handleAdminWS(w http.ResponseWriter, r *http.Request) {
	if s.Hub == nil {
		s.WriteError(w, http.StatusServiceUnavailable, "WebSocket unavailable")
		return
	}
	token := r.URL.Query().Get("token")
	if token == "" {
		s.closeWSAccept(w, r, websocket.StatusCode(4001), "Missing token")
		return
	}
	adminID, err := crypto.ParseAccessToken(token, s.Cfg.SecretKey)
	if err != nil {
		s.closeWSAccept(w, r, websocket.StatusCode(4003), "Invalid token")
		return
	}
	admin, err := s.loadAdminByID(r.Context(), adminID)
	if err != nil || admin == nil || !admin.IsActive {
		s.closeWSAccept(w, r, websocket.StatusCode(4003), "Invalid token")
		return
	}
	if admin.Role != "super_admin" && admin.Role != "admin" && admin.Role != "support" {
		s.closeWSAccept(w, r, websocket.StatusCode(4003), "Insufficient permissions")
		return
	}
	client, err := s.Hub.Accept(w, r)
	if err != nil {
		return
	}
	s.Hub.RunClient(r.Context(), client)
}
