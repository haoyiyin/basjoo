package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/haoyiyin/basjoo/internal/crypto"
	"github.com/haoyiyin/basjoo/internal/i18n"
	"github.com/haoyiyin/basjoo/internal/models"
)

func (s *Server) loadAdminByEmail(ctx context.Context, email string) (*models.AdminUser, error) {
	var admin models.AdminUser
	err := s.DB.QueryRowContext(ctx, `SELECT id, email, hashed_password, name, is_active, role, workspace_id, created_at FROM admin_users WHERE email = ?`, email).
		Scan(&admin.ID, &admin.Email, &admin.HashedPassword, &admin.Name, &admin.IsActive, &admin.Role, &admin.WorkspaceID, &admin.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &admin, nil
}

func (s *Server) adminCount(ctx context.Context) (int, error) {
	var count int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM admin_users`).Scan(&count)
	return count, err
}

func (s *Server) issueToken(adminID int64) (string, error) {
	expire := 1440
	if s.Cfg != nil && s.Cfg.AccessTokenExpireMinutes > 0 {
		expire = s.Cfg.AccessTokenExpireMinutes
	}
	secret := ""
	if s.Cfg != nil {
		secret = s.Cfg.SecretKey
	}
	return crypto.CreateAccessToken(adminID, secret, expire)
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	locale := s.requestLocale(r)
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Name     string `json:"name"`
	}
	if err := s.DecodeJSON(r, &req); err != nil {
		s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}

	s.bootstrapMu.Lock()
	adminCount, err := s.adminCount(r.Context())
	if err != nil {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if adminCount > 0 {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusForbidden, i18n.T("System already has an administrator", locale))
		return
	}

	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var existingID int64
	err = tx.QueryRowContext(r.Context(), `SELECT id FROM admin_users WHERE email = ?`, req.Email).Scan(&existingID)
	if err == nil {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusBadRequest, i18n.T("Email already registered", locale))
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if len([]rune(req.Password)) < 8 {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusBadRequest, i18n.T("Password too short", locale))
		return
	}

	now := time.Now().UTC()
	nowText := formatDBTime(now)
	wsResult, err := tx.ExecContext(r.Context(), `INSERT INTO workspaces (name, owner_email, created_at, example_seed_state) VALUES (?, ?, ?, 'pending')`,
		"Default Workspace", req.Email, nowText)
	if err != nil {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusBadRequest, i18n.T("Email already registered", locale))
		return
	}
	workspaceID, err := wsResult.LastInsertId()
	if err != nil {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if _, err := tx.ExecContext(r.Context(), `INSERT INTO workspace_quotas (workspace_id, created_at) VALUES (?, ?)`, workspaceID, nowText); err != nil {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	hashed, err := crypto.HashPassword(req.Password)
	if err != nil {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	adminResult, err := tx.ExecContext(r.Context(), `INSERT INTO admin_users (email, hashed_password, name, is_active, role, workspace_id, created_at) VALUES (?, ?, ?, 1, 'super_admin', ?, ?)`,
		req.Email, hashed, req.Name, workspaceID, nowText)
	if err != nil {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusBadRequest, i18n.T("Email already registered", locale))
		return
	}
	adminID, err := adminResult.LastInsertId()
	if err != nil {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if err := tx.Commit(); err != nil {
		s.bootstrapMu.Unlock()
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	committed = true
	s.bootstrapMu.Unlock()

	s.callExampleSeed(r.Context(), &workspaceID)

	token, err := s.issueToken(adminID)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, map[string]any{
		"access_token": token,
		"token_type":   "bearer",
		"admin": map[string]any{
			"id":    adminID,
			"email": req.Email,
			"name":  req.Name,
			"role":  "super_admin",
		},
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	locale := s.requestLocale(r)
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := s.DecodeJSON(r, &req); err != nil {
		s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}

	ip := s.ClientIP(r)
	maxAttempts := 5
	windowSeconds := 300
	if s.Cfg != nil {
		maxAttempts = s.Cfg.LoginRateLimitMaxAttempts
		windowSeconds = s.Cfg.LoginRateLimitWindowSeconds
	}
	if allowed, retry := s.LoginLimiter.Check(ip, req.Email, maxAttempts, windowSeconds); !allowed {
		if retry < 1 {
			retry = 1
		}
		s.WriteErrorWithHeaders(w, http.StatusTooManyRequests,
			i18n.T("Too many login attempts. Please try again later.", locale),
			map[string]string{"Retry-After": strconv.Itoa(retry)})
		return
	}

	admin, err := s.loadAdminByEmail(r.Context(), req.Email)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.LoginLimiter.RecordFailure(ip, req.Email)
			s.WriteErrorWithHeaders(w, http.StatusUnauthorized,
				i18n.T("Invalid email or password", locale),
				map[string]string{"WWW-Authenticate": "Bearer"})
			return
		}
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if !crypto.VerifyPassword(req.Password, admin.HashedPassword) {
		s.LoginLimiter.RecordFailure(ip, req.Email)
		s.WriteErrorWithHeaders(w, http.StatusUnauthorized,
			i18n.T("Invalid email or password", locale),
			map[string]string{"WWW-Authenticate": "Bearer"})
		return
	}
	if !admin.IsActive {
		s.WriteError(w, http.StatusForbidden, i18n.T("Account has been deactivated", locale))
		return
	}

	token, err := s.issueToken(admin.ID)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.callExampleSeed(r.Context(), admin.WorkspaceID)
	s.WriteJSON(w, http.StatusOK, map[string]any{
		"access_token": token,
		"token_type":   "bearer",
		"admin": map[string]any{
			"id":    admin.ID,
			"email": admin.Email,
			"name":  admin.Name,
			"role":  admin.Role,
		},
	})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return
	}
	s.WriteJSON(w, http.StatusOK, map[string]any{
		"id":    admin.ID,
		"email": admin.Email,
		"name":  admin.Name,
		"role":  admin.Role,
	})
}

func (s *Server) handleChangeOwnPassword(w http.ResponseWriter, r *http.Request) {
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return
	}
	var req struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := s.DecodeJSON(r, &req); err != nil {
		s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}

	declaredLocale := r.URL.Query().Get("locale") != "" || r.Header.Get("Accept-Language") != ""
	translated := func(msgID string) string {
		if declaredLocale {
			return i18n.T(msgID, i18n.LocaleFromRequest(r))
		}
		return msgID
	}

	if !crypto.VerifyPassword(req.CurrentPassword, admin.HashedPassword) {
		s.WriteError(w, http.StatusBadRequest, translated("Current password is incorrect"))
		return
	}
	if len([]rune(req.NewPassword)) < 8 {
		s.WriteError(w, http.StatusBadRequest, translated("Password too short"))
		return
	}
	hashed, err := crypto.HashPassword(req.NewPassword)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if _, err := s.DB.ExecContext(r.Context(), `UPDATE admin_users SET hashed_password = ? WHERE id = ?`, hashed, admin.ID); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) registrationSettings(ctx context.Context) (map[string]any, error) {
	count, err := s.adminCount(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"public_registration_enabled": false,
		"bootstrap_required":          count == 0,
	}, nil
}

func (s *Server) handleGetRegistrationSettings(w http.ResponseWriter, r *http.Request) {
	payload, err := s.registrationSettings(r.Context())
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, payload)
}

func (s *Server) handlePatchRegistrationSettings(w http.ResponseWriter, r *http.Request) {
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return
	}
	if status, detail := s.RequireSuperAdmin(admin); status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	var req struct {
		PublicRegistrationEnabled *bool `json:"public_registration_enabled"`
	}
	if err := s.DecodeJSON(r, &req); err != nil || req.PublicRegistrationEnabled == nil {
		s.writeBodyFieldError(w, "public_registration_enabled", "Field required")
		return
	}
	payload, err := s.registrationSettings(r.Context())
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, payload)
}

func (s *Server) handleListAdminUsers(w http.ResponseWriter, r *http.Request) {
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return
	}
	if status, detail := s.RequireSuperAdmin(admin); status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	workspaceID, status, detail := s.RequireWorkspace(admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id, email, hashed_password, name, is_active, role, workspace_id, created_at
		FROM admin_users WHERE workspace_id = ? ORDER BY id ASC`, workspaceID)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var user models.AdminUser
		if err := rows.Scan(&user.ID, &user.Email, &user.HashedPassword, &user.Name, &user.IsActive, &user.Role, &user.WorkspaceID, &user.CreatedAt); err != nil {
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		items = append(items, map[string]any{
			"id":        user.ID,
			"email":     user.Email,
			"name":      user.Name,
			"is_active": user.IsActive,
			"role":      user.Role,
		})
	}
	if err := rows.Err(); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	s.WriteJSON(w, http.StatusOK, items)
}

func (s *Server) handleCreateAdminUser(w http.ResponseWriter, r *http.Request) {
	locale := s.requestLocale(r)
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return
	}
	if status, detail := s.RequireSuperAdmin(admin); status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Name     string `json:"name"`
		Role     string `json:"role"`
	}
	if err := s.DecodeJSON(r, &req); err != nil {
		s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	if req.Role == "" {
		req.Role = "admin"
	}
	if !models.ValidAdminRoles[req.Role] {
		s.WriteError(w, http.StatusBadRequest, "Invalid role")
		return
	}
	workspaceID, status, detail := s.RequireWorkspace(admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	var existingID int64
	err := s.DB.QueryRowContext(r.Context(), `SELECT id FROM admin_users WHERE email = ?`, req.Email).Scan(&existingID)
	if err == nil {
		s.WriteError(w, http.StatusBadRequest, i18n.T("Email already registered", locale))
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if len([]rune(req.Password)) < 8 {
		s.WriteError(w, http.StatusBadRequest, i18n.T("Password too short", locale))
		return
	}
	hashed, err := crypto.HashPassword(req.Password)
	if err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	nowText := formatDBTime(time.Now().UTC())
	result, err := s.DB.ExecContext(r.Context(), `INSERT INTO admin_users (email, hashed_password, name, is_active, role, workspace_id, created_at)
		VALUES (?, ?, ?, 1, ?, ?, ?)`, req.Email, hashed, req.Name, req.Role, workspaceID, nowText)
	if err != nil {
		s.WriteError(w, http.StatusBadRequest, i18n.T("Email already registered", locale))
		return
	}
	newID, _ := result.LastInsertId()
	s.WriteJSON(w, http.StatusOK, map[string]any{
		"id":    newID,
		"email": req.Email,
		"name":  req.Name,
		"role":  req.Role,
	})
}

func (s *Server) handleUpdateAdminUser(w http.ResponseWriter, r *http.Request) {
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return
	}
	if status, detail := s.RequireSuperAdmin(admin); status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	workspaceID, status, detail := s.RequireWorkspace(admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	targetID, err := strconv.ParseInt(r.PathValue("admin_id"), 10, 64)
	if err != nil {
		s.WriteFieldValidationError(w, []string{"path", "admin_id"}, "Input should be a valid integer")
		return
	}
	var req struct {
		Email    *string `json:"email"`
		Name     *string `json:"name"`
		Password *string `json:"password"`
		IsActive *bool   `json:"is_active"`
		Role     *string `json:"role"`
	}
	if err := s.DecodeJSON(r, &req); err != nil {
		s.WriteFieldValidationError(w, []string{"body"}, "Invalid JSON body")
		return
	}
	user, err := s.loadAdminByID(r.Context(), targetID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusNotFound, "Admin user not found in your workspace")
			return
		}
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if user.WorkspaceID == nil || *user.WorkspaceID != workspaceID {
		s.WriteError(w, http.StatusNotFound, "Admin user not found in your workspace")
		return
	}

	if req.Email != nil && *req.Email != "" && *req.Email != user.Email {
		var existingID int64
		err := s.DB.QueryRowContext(r.Context(), `SELECT id FROM admin_users WHERE email = ?`, *req.Email).Scan(&existingID)
		if err == nil {
			s.WriteError(w, http.StatusBadRequest, "Email already registered")
			return
		}
		if !errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		user.Email = *req.Email
	}
	if req.Name != nil {
		user.Name = *req.Name
	}
	if req.Password != nil && *req.Password != "" {
		if len([]rune(*req.Password)) < 8 {
			s.WriteError(w, http.StatusBadRequest, "Password too short")
			return
		}
		hashed, err := crypto.HashPassword(*req.Password)
		if err != nil {
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
		user.HashedPassword = hashed
	}
	demoteFromSuper := false
	if req.Role != nil {
		if !models.ValidAdminRoles[*req.Role] {
			s.WriteError(w, http.StatusBadRequest, "Invalid role")
			return
		}
		if user.ID == admin.ID && *req.Role != "super_admin" {
			s.WriteError(w, http.StatusBadRequest, "You cannot remove your own super admin role")
			return
		}
		if user.Role == "super_admin" && *req.Role != "super_admin" {
			demoteFromSuper = true
		}
		user.Role = *req.Role
	}
	if req.IsActive != nil {
		if user.ID == admin.ID && !*req.IsActive {
			s.WriteError(w, http.StatusBadRequest, "You cannot disable yourself")
			return
		}
		user.IsActive = *req.IsActive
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
	if demoteFromSuper {
		if _, err := tx.ExecContext(r.Context(), `DELETE FROM agent_members WHERE admin_user_id = ?`, user.ID); err != nil {
			s.WriteError(w, http.StatusInternalServerError, "Internal server error")
			return
		}
	}
	if _, err := tx.ExecContext(r.Context(), `UPDATE admin_users SET email = ?, name = ?, hashed_password = ?, is_active = ?, role = ? WHERE id = ?`,
		user.Email, user.Name, user.HashedPassword, user.IsActive, user.Role, user.ID); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if err := tx.Commit(); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	committed = true
	s.WriteJSON(w, http.StatusOK, map[string]any{
		"id":        user.ID,
		"email":     user.Email,
		"name":      user.Name,
		"is_active": user.IsActive,
		"role":      user.Role,
	})
}

func (s *Server) handleDeleteAdminUser(w http.ResponseWriter, r *http.Request) {
	admin, status, detail, headers := s.GetCurrentAdminWithHeaders(r)
	if status != 0 {
		s.WriteErrorWithHeaders(w, status, detail, headers)
		return
	}
	if status, detail := s.RequireSuperAdmin(admin); status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	targetID, err := strconv.ParseInt(r.PathValue("admin_id"), 10, 64)
	if err != nil {
		s.WriteFieldValidationError(w, []string{"path", "admin_id"}, "Input should be a valid integer")
		return
	}
	if targetID == admin.ID {
		s.WriteError(w, http.StatusBadRequest, "You cannot delete yourself")
		return
	}
	workspaceID, status, detail := s.RequireWorkspace(admin)
	if status != 0 {
		s.WriteError(w, status, detail)
		return
	}
	user, err := s.loadAdminByID(r.Context(), targetID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.WriteError(w, http.StatusNotFound, "Admin user not found in your workspace")
			return
		}
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if user.WorkspaceID == nil || *user.WorkspaceID != workspaceID {
		s.WriteError(w, http.StatusNotFound, "Admin user not found in your workspace")
		return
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
	if _, err := tx.ExecContext(r.Context(), `DELETE FROM agent_members WHERE admin_user_id = ?`, user.ID); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if _, err := tx.ExecContext(r.Context(), `UPDATE reply_macros SET created_by = NULL WHERE created_by = ?`, user.ID); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if _, err := tx.ExecContext(r.Context(), `DELETE FROM admin_users WHERE id = ?`, user.ID); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	if err := tx.Commit(); err != nil {
		s.WriteError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	committed = true
	s.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}
