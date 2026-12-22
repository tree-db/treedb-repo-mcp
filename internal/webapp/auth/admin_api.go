package auth

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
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
	tokenMgmt := func(h http.HandlerFunc) http.Handler {
		return authed(a.mw.RequireSessionOrAdminToken(h))
	}

	mux.Handle("GET /auth/me", authed(http.HandlerFunc(a.handleMe)))
	mux.Handle("POST /auth/logout", authed(http.HandlerFunc(a.handleLogout)))

	mux.Handle("GET /admin/users", adminOnly(a.handleListUsers))
	mux.Handle("POST /admin/users", adminOnly(a.handleCreateUser))
	mux.Handle("PATCH /admin/users/{id}", adminOnly(a.handleUpdateUser))

	mux.Handle("GET /admin/grants", adminOnly(a.handleListGrants))
	mux.Handle("POST /admin/grants", adminOnly(a.handleCreateGrant))
	mux.Handle("DELETE /admin/grants/{id}", adminOnly(a.handleDeleteGrant))

	mux.Handle("GET /admin/tokens", tokenMgmt(a.handleListTokens))
	mux.Handle("POST /admin/tokens", tokenMgmt(a.handleCreateToken))
	mux.Handle("DELETE /admin/tokens/{id}", tokenMgmt(a.handleDeleteToken))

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

func decodeJSONObjectStrict(r *http.Request, fn func(key string, value []byte, dt jsonparser.ValueType) error) error {
	defer r.Body.Close()
	body, err := jsoncodec.ReadAllAndTrim(http.MaxBytesReader(nil, r.Body, maxAdminRequestBodyBytes), 0)
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return jsoncodec.ErrInvalidJSON
	}
	return jsoncodec.DecodeObjectStrict(body, func(key, value []byte, dt jsonparser.ValueType) error {
		return fn(string(key), value, dt)
	})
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
		if err := a.store.RevokeSession(p.SessionID, a.now()); err != nil && !errors.Is(err, ErrNotFound) {
			a.recordAudit(r, p, "auth.logout", "session", p.SessionID, "error", nil)
			writeJSONError(w, http.StatusInternalServerError, "failed to revoke session")
			return
		}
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
		Email       string
		DisplayName string
		TenantID    string
		Role        Role
		Provider    string
	}
	var scratch []byte
	if err := decodeJSONObjectStrict(r, func(key string, value []byte, dt jsonparser.ValueType) error {
		switch key {
		case "email":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Email = s
		case "display_name":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.DisplayName = s
		case "tenant_id":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.TenantID = s
		case "role":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Role = Role(s)
		case "provider":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Provider = s
		default:
			return fmt.Errorf("unknown field %q", key)
		}
		return nil
	}); err != nil {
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
		Role     *Role
		Disabled *bool
	}
	var scratch []byte
	if err := decodeJSONObjectStrict(r, func(key string, value []byte, dt jsonparser.ValueType) error {
		switch key {
		case "role":
			if dt == jsonparser.Null {
				req.Role = nil
				return nil
			}
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			role := Role(s)
			req.Role = &role
		case "disabled":
			b, err := jsoncodec.BoolPtr(value, dt)
			if err != nil {
				return err
			}
			req.Disabled = b
		default:
			return fmt.Errorf("unknown field %q", key)
		}
		return nil
	}); err != nil {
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
		UserID    string
		Repo      string
		Namespace string
		Action    Action
		ExpiresAt *time.Time
	}
	var scratch []byte
	if err := decodeJSONObjectStrict(r, func(key string, value []byte, dt jsonparser.ValueType) error {
		switch key {
		case "user_id":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.UserID = s
		case "repo":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Repo = s
		case "namespace":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Namespace = s
		case "action":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Action = Action(s)
		case "expires_at":
			t, err := jsoncodec.DecodeTimePtr(value, dt)
			if err != nil {
				return err
			}
			req.ExpiresAt = t
		default:
			return fmt.Errorf("unknown field %q", key)
		}
		return nil
	}); err != nil {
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

func repoPatternCoveredByAllowlist(allowlist []string, requested string) bool {
	req := strings.TrimSpace(requested)
	if req == "" {
		return false
	}
	for _, raw := range allowlist {
		pat := strings.TrimSpace(raw)
		if pat == "*" || pat == req {
			return true
		}
		if strings.HasSuffix(pat, "/*") {
			prefix := strings.TrimSuffix(pat, "*")
			if strings.HasPrefix(req, prefix) {
				return true
			}
		}
	}
	return false
}

func scopeRequiredAction(scope string) (Action, bool) {
	switch strings.ToLower(strings.TrimSpace(scope)) {
	case "admin", "*":
		return ActionAdmin, true
	case "write", "repo:write":
		return ActionWrite, true
	case "read", "repo:read":
		return ActionRead, true
	default:
		return "", false
	}
}

func (a *AdminAPI) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	actor, _ := PrincipalFromContext(r.Context())
	var req struct {
		UserID    string
		Name      string
		Scopes    []string
		Repos     []string
		ExpiresAt *time.Time
	}
	var scratch []byte
	if err := decodeJSONObjectStrict(r, func(key string, value []byte, dt jsonparser.ValueType) error {
		switch key {
		case "user_id":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.UserID = s
		case "name":
			s, err := jsoncodec.String(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Name = s
		case "scopes":
			ss, err := jsoncodec.StringSlice(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Scopes = ss
		case "repos":
			rs, err := jsoncodec.StringSlice(value, dt, &scratch)
			if err != nil {
				return err
			}
			req.Repos = rs
		case "expires_at":
			t, err := jsoncodec.DecodeTimePtr(value, dt)
			if err != nil {
				return err
			}
			req.ExpiresAt = t
		default:
			return fmt.Errorf("unknown field %q", key)
		}
		return nil
	}); err != nil {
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
	if len(req.Scopes) == 0 {
		req.Scopes = []string{"repo:read"}
	}
	// When authenticated with a bearer token, require explicit admin scope and
	// ensure the minted token cannot exceed the caller's own scopes or repo restrictions.
	if actor.AuthMethod == AuthMethodToken {
		if !tokenScopesAllow(actor.TokenScopes, ActionAdmin) {
			a.recordAudit(r, actor, "token.escalate_denied", "user", targetUserID, "deny", map[string]string{"reason": "token lacks admin scope"})
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		for _, sc := range req.Scopes {
			needed, ok := scopeRequiredAction(sc)
			if !ok || !tokenScopesAllow(actor.TokenScopes, needed) {
				a.recordAudit(r, actor, "token.escalate_denied", "user", targetUserID, "deny", map[string]string{"scope": sc})
				writeJSONError(w, http.StatusForbidden, "cannot mint token with scope exceeding caller token")
				return
			}
		}
		if len(actor.TokenRepos) > 0 {
			if len(req.Repos) == 0 {
				a.recordAudit(r, actor, "token.escalate_denied", "user", targetUserID, "deny", map[string]string{"reason": "repo-restricted token cannot mint unrestricted token"})
				writeJSONError(w, http.StatusForbidden, "cannot mint token without repo restrictions")
				return
			}
			for _, repo := range req.Repos {
				if !repoPatternCoveredByAllowlist(actor.TokenRepos, repo) {
					a.recordAudit(r, actor, "token.escalate_denied", "user", targetUserID, "deny", map[string]string{"repo": repo})
					writeJSONError(w, http.StatusForbidden, "cannot mint token for repo outside caller token allowlist")
					return
				}
			}
		}
	}
	// Prevent non-admins from minting tokens with scopes exceeding their role.
	if !actor.HasRole(RoleAdmin) {
		for _, sc := range req.Scopes {
			needed, ok := scopeRequiredAction(sc)
			if !ok || !actor.Role.AllowsAction(needed) {
				a.recordAudit(r, actor, "token.escalate_denied", "user", targetUserID, "deny", map[string]string{"scope": sc})
				writeJSONError(w, http.StatusForbidden, "cannot mint token with scope exceeding caller role")
				return
			}
		}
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
