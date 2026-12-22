package auth

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const maxAdminRequestBodyBytes = 64 << 10 // 64 KiB

// AdminAPI exposes HTTP handlers for caller identity, logout, user/role management,
// ACL grants, scoped API tokens, and the append-only audit log.
type AdminAPI struct {
	store Store
	mw    *Middleware
}

// NewAdminAPI constructs an AdminAPI backed by store and guarded by mw.
func NewAdminAPI(store Store, mw *Middleware) *AdminAPI {
	return &AdminAPI{store: store, mw: mw}
}

// RegisterRoutes mounts all auth and admin routes on mux behind middleware enforcement.
func (a *AdminAPI) RegisterRoutes(mux *http.ServeMux) {
	authed := a.mw.Authenticate
	adminOnly := func(h http.HandlerFunc) http.Handler {
		return authed(a.mw.RequireRole(RoleAdmin, h))
	}

	mux.Handle("GET /auth/me", authed(http.HandlerFunc(a.handleMe)))
	mux.Handle("POST /auth/logout", authed(http.HandlerFunc(a.handleLogout)))

	mux.Handle("GET /admin/users", adminOnly(a.handleListUsers))
	mux.Handle("POST /admin/users", adminOnly(a.handleCreateUser))
	mux.Handle("PATCH /admin/users/{id}", adminOnly(a.handleUpdateUser))

	mux.Handle("GET /admin/grants", adminOnly(a.handleListGrants))
	mux.Handle("POST /admin/grants", adminOnly(a.handleCreateGrant))
	mux.Handle("DELETE /admin/grants/{id}", adminOnly(a.handleDeleteGrant))

	mux.Handle("GET /admin/tokens", authed(http.HandlerFunc(a.handleListTokens)))
	mux.Handle("POST /admin/tokens", authed(http.HandlerFunc(a.handleCreateToken)))
	mux.Handle("DELETE /admin/tokens/{id}", authed(http.HandlerFunc(a.handleDeleteToken)))

	mux.Handle("GET /admin/audit", adminOnly(a.handleListAudit))
}

func (a *AdminAPI) now() time.Time {
	return a.mw.Config().now()
}

func (a *AdminAPI) recordAudit(r *http.Request, actor Principal, action, targetType, targetID, outcome string, details map[string]string) {
	if a.store == nil {
		return
	}
	_ = a.store.AppendAudit(AuditEvent{
		Timestamp:  a.now(),
		ActorID:    actor.UserID,
		ActorEmail: actor.Email,
		Action:     action,
		TargetType: targetType,
		TargetID:   targetID,
		Outcome:    outcome,
		RemoteAddr: r.RemoteAddr,
		Details:    details,
	})
}

func decodeJSONBody(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxAdminRequestBodyBytes))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func (a *AdminAPI) handleMe(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	resp := struct {
		Principal
		CSRFToken string `json:"csrf_token,omitempty"`
	}{
		Principal: p,
	}
	if csrf, ok := CSRFTokenFromContext(r.Context()); ok {
		resp.CSRFToken = csrf
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *AdminAPI) handleLogout(w http.ResponseWriter, r *http.Request) {
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if p.SessionID != "" {
		_ = a.store.RevokeSession(p.SessionID, a.now())
	}
	ClearSessionCookie(w, a.mw.Config())
	a.recordAudit(r, p, "auth.logout", "session", p.SessionID, "ok", nil)
	writeJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
}

func (a *AdminAPI) handleListUsers(w http.ResponseWriter, _ *http.Request) {
	users, err := a.store.ListUsers()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to list users")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

func (a *AdminAPI) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	actor, _ := PrincipalFromContext(r.Context())
	var req struct {
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
		TenantID    string `json:"tenant_id"`
		Role        Role   `json:"role"`
		Provider    string `json:"provider"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Role == "" {
		req.Role = RoleViewer
	}
	if !req.Role.Valid() {
		writeJSONError(w, http.StatusBadRequest, "invalid role")
		return
	}
	if req.Provider == "" {
		req.Provider = "invite"
	}
	now := a.now()
	u, err := a.store.CreateUser(User{
		Email:       req.Email,
		DisplayName: req.DisplayName,
		TenantID:    req.TenantID,
		Role:        req.Role,
		Provider:    req.Provider,
		CreatedAt:   now,
		UpdatedAt:   now,
	})
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ErrAlreadyExists) {
			status = http.StatusConflict
		}
		writeJSONError(w, status, err.Error())
		return
	}
	a.recordAudit(r, actor, "user.create", "user", u.ID, "ok", map[string]string{
		"email": u.Email,
		"role":  string(u.Role),
	})
	writeJSON(w, http.StatusCreated, u)
}

func (a *AdminAPI) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	actor, _ := PrincipalFromContext(r.Context())
	userID := r.PathValue("id")
	if userID == "" {
		writeJSONError(w, http.StatusBadRequest, "missing user id")
		return
	}
	var req struct {
		Role     *Role `json:"role"`
		Disabled *bool `json:"disabled"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	var (
		updated User
		err     error
	)
	if req.Role == nil && req.Disabled == nil {
		writeJSONError(w, http.StatusBadRequest, "no updates provided")
		return
	}
	details := make(map[string]string)
	if req.Role != nil {
		if !req.Role.Valid() {
			writeJSONError(w, http.StatusBadRequest, "invalid role")
			return
		}
		updated, err = a.store.UpdateUserRole(userID, *req.Role)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, ErrNotFound) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, err.Error())
			return
		}
		details["role"] = string(*req.Role)
	}
	if req.Disabled != nil {
		updated, err = a.store.SetUserDisabled(userID, *req.Disabled)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, ErrNotFound) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, err.Error())
			return
		}
		if *req.Disabled {
			_ = a.store.RevokeUserSessions(userID, a.now())
		}
		details["disabled"] = strconv.FormatBool(*req.Disabled)
	}
	a.recordAudit(r, actor, "user.update", "user", userID, "ok", details)
	writeJSON(w, http.StatusOK, updated)
}

func (a *AdminAPI) handleListGrants(w http.ResponseWriter, r *http.Request) {
	userID := strings.TrimSpace(r.URL.Query().Get("user_id"))
	var (
		grants []ACLGrant
		err    error
	)
	if userID != "" {
		grants, err = a.store.ListGrantsForUser(userID)
	} else {
		grants, err = a.store.ListAllGrants()
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to list grants")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"grants": grants})
}

func (a *AdminAPI) handleCreateGrant(w http.ResponseWriter, r *http.Request) {
	actor, _ := PrincipalFromContext(r.Context())
	var req struct {
		UserID    string     `json:"user_id"`
		Repo      string     `json:"repo"`
		Namespace string     `json:"namespace"`
		Action    Action     `json:"action"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	g, err := a.store.CreateGrant(ACLGrant{
		UserID:    req.UserID,
		Repo:      req.Repo,
		Namespace: req.Namespace,
		Action:    req.Action,
		CreatedBy: actor.UserID,
		CreatedAt: a.now(),
		ExpiresAt: req.ExpiresAt,
	})
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ErrNotFound) {
			status = http.StatusNotFound
		} else if errors.Is(err, ErrAlreadyExists) {
			status = http.StatusConflict
		}
		writeJSONError(w, status, err.Error())
		return
	}
	a.recordAudit(r, actor, "grant.create", "grant", g.ID, "ok", map[string]string{
		"user_id":   g.UserID,
		"repo":      g.Repo,
		"namespace": g.Namespace,
		"action":    string(g.Action),
	})
	writeJSON(w, http.StatusCreated, g)
}

func (a *AdminAPI) handleDeleteGrant(w http.ResponseWriter, r *http.Request) {
	actor, _ := PrincipalFromContext(r.Context())
	grantID := r.PathValue("id")
	if grantID == "" {
		writeJSONError(w, http.StatusBadRequest, "missing grant id")
		return
	}
	if err := a.store.RevokeGrant(grantID); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSONError(w, status, err.Error())
		return
	}
	a.recordAudit(r, actor, "grant.revoke", "grant", grantID, "ok", nil)
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked", "id": grantID})
}

func (a *AdminAPI) handleListTokens(w http.ResponseWriter, r *http.Request) {
	actor, _ := PrincipalFromContext(r.Context())
	userID := actor.UserID
	if q := strings.TrimSpace(r.URL.Query().Get("user_id")); q != "" {
		if q != actor.UserID && !actor.HasRole(RoleAdmin) {
			a.recordAudit(r, actor, "token.list_denied", "user", q, "deny", nil)
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		userID = q
	} else if actor.HasRole(RoleAdmin) && r.URL.Query().Get("all") == "true" {
		userID = ""
	}
	tokens, err := a.store.ListAPITokens(userID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to list tokens")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
}

func (a *AdminAPI) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	actor, _ := PrincipalFromContext(r.Context())
	var req struct {
		UserID    string     `json:"user_id"`
		Name      string     `json:"name"`
		Scopes    []string   `json:"scopes"`
		Repos     []string   `json:"repos"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	targetUserID := actor.UserID
	if strings.TrimSpace(req.UserID) != "" && req.UserID != actor.UserID {
		if !actor.HasRole(RoleAdmin) {
			a.recordAudit(r, actor, "token.create_denied", "user", req.UserID, "deny", nil)
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		targetUserID = req.UserID
	}
	// Prevent non-admins from minting tokens with scopes exceeding their role.
	if !actor.HasRole(RoleAdmin) {
		for _, sc := range req.Scopes {
			s := strings.ToLower(strings.TrimSpace(sc))
			if s == "admin" || s == "*" {
				a.recordAudit(r, actor, "token.escalate_denied", "user", targetUserID, "deny", map[string]string{"scope": sc})
				writeJSONError(w, http.StatusForbidden, "cannot mint token with admin scope")
				return
			}
			if (s == "write" || s == "repo:write") && !actor.Role.AllowsAction(ActionWrite) {
				a.recordAudit(r, actor, "token.escalate_denied", "user", targetUserID, "deny", map[string]string{"scope": sc})
				writeJSONError(w, http.StatusForbidden, "cannot mint token with write scope")
				return
			}
		}
	}
	if len(req.Scopes) == 0 {
		req.Scopes = []string{"repo:read"}
	}

	raw, err := GenerateOpaqueToken(32)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to generate token")
		return
	}
	rawToken := "tdb_" + raw
	prefix := rawToken
	if len(prefix) > 10 {
		prefix = prefix[:10]
	}

	tok, err := a.store.CreateAPIToken(APIToken{
		UserID:    targetUserID,
		Name:      req.Name,
		TokenHash: HashToken(rawToken),
		Prefix:    prefix,
		Scopes:    req.Scopes,
		Repos:     req.Repos,
		CreatedAt: a.now(),
		ExpiresAt: req.ExpiresAt,
	})
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSONError(w, status, err.Error())
		return
	}
	a.recordAudit(r, actor, "token.create", "token", tok.ID, "ok", map[string]string{
		"user_id": tok.UserID,
		"name":    tok.Name,
		"prefix":  tok.Prefix,
	})
	writeJSON(w, http.StatusCreated, struct {
		Token    APIToken `json:"token"`
		RawToken string   `json:"raw_token"`
	}{
		Token:    tok,
		RawToken: rawToken,
	})
}

func (a *AdminAPI) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	actor, _ := PrincipalFromContext(r.Context())
	tokenID := r.PathValue("id")
	if tokenID == "" {
		writeJSONError(w, http.StatusBadRequest, "missing token id")
		return
	}
	tok, err := a.store.GetAPIToken(tokenID)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSONError(w, status, err.Error())
		return
	}
	if tok.UserID != actor.UserID && !actor.HasRole(RoleAdmin) {
		a.recordAudit(r, actor, "token.revoke_denied", "token", tokenID, "deny", nil)
		writeJSONError(w, http.StatusForbidden, "forbidden")
		return
	}
	if err := a.store.RevokeAPIToken(tokenID, a.now()); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.recordAudit(r, actor, "token.revoke", "token", tokenID, "ok", nil)
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked", "id": tokenID})
}

func (a *AdminAPI) handleListAudit(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid limit")
			return
		}
		if n > 0 {
			limit = n
		}
	}
	events, err := a.store.ListAudit(limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to list audit events")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}
