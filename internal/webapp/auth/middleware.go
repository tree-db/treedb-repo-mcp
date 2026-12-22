package auth

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"treedb.dev/collections"
)

const (
	// DefaultSessionCookieName is the default HTTP cookie name for session tokens.
	DefaultSessionCookieName = "treedb_session"
	// DefaultCSRFHeaderName is the default HTTP header carrying the CSRF token on mutations.
	DefaultCSRFHeaderName = "X-CSRF-Token"
	// DefaultSessionTTL is the default session lifetime.
	DefaultSessionTTL = 24 * time.Hour
)

type ctxKey int

const (
	principalCtxKey ctxKey = iota
	csrfCtxKey
)

// WithPrincipal attaches both the auth.Principal and the derived
// treedb.dev/collections.Principal to ctx.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	ctx = context.WithValue(ctx, principalCtxKey, p)
	return collections.WithPrincipal(ctx, p.ToCollectionsPrincipal())
}

// PrincipalFromContext extracts the authenticated Principal from ctx, if present.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	if ctx == nil {
		return Principal{}, false
	}
	p, ok := ctx.Value(principalCtxKey).(Principal)
	return p, ok
}

// CSRFTokenFromContext extracts the active session's CSRF token from ctx, if present.
func CSRFTokenFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	tok, ok := ctx.Value(csrfCtxKey).(string)
	return tok, ok
}

// MiddlewareConfig configures Middleware and session cookie attributes.
type MiddlewareConfig struct {
	Store             Store
	CookieName        string
	CSRFHeaderName    string
	InsecureAllowHTTP bool // must remain false in production; zero-value sets Secure=true
	Clock             func() time.Time
}

func (c MiddlewareConfig) cookieName() string {
	if c.CookieName == "" {
		return DefaultSessionCookieName
	}
	return c.CookieName
}

func (c MiddlewareConfig) csrfHeaderName() string {
	if c.CSRFHeaderName == "" {
		return DefaultCSRFHeaderName
	}
	return c.CSRFHeaderName
}

func (c MiddlewareConfig) secureCookie() bool {
	return !c.InsecureAllowHTTP
}

func (c MiddlewareConfig) now() time.Time {
	if c.Clock != nil {
		return c.Clock().UTC()
	}
	return time.Now().UTC()
}

// SetSessionCookie writes a session cookie with HttpOnly, SameSite=Lax, and
// Secure (true unless InsecureAllowHTTP is explicitly opted into).
func SetSessionCookie(w http.ResponseWriter, cfg MiddlewareConfig, rawToken string, expiresAt time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     cfg.cookieName(),
		Value:    rawToken,
		Path:     "/",
		Expires:  expiresAt.UTC(),
		MaxAge:   int(time.Until(expiresAt).Seconds()),
		HttpOnly: true,
		Secure:   cfg.secureCookie(),
		SameSite: http.SameSiteLaxMode,
	})
}

// ClearSessionCookie expires the session cookie on the client.
func ClearSessionCookie(w http.ResponseWriter, cfg MiddlewareConfig) {
	http.SetCookie(w, &http.Cookie{
		Name:     cfg.cookieName(),
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0).UTC(),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   cfg.secureCookie(),
		SameSite: http.SameSiteLaxMode,
	})
}

// Middleware enforces authentication, CSRF protection, RBAC, and repo/namespace ACLs.
type Middleware struct {
	cfg MiddlewareConfig
}

// NewMiddleware constructs a Middleware using cfg.
func NewMiddleware(cfg MiddlewareConfig) *Middleware {
	return &Middleware{cfg: cfg}
}

// Config returns the Middleware's configuration.
func (m *Middleware) Config() MiddlewareConfig { return m.cfg }

// Authenticate verifies either a Bearer API token or a session cookie, enforces
// CSRF header validation on cookie-authenticated mutations, and attaches the
// resolved Principal (and collections.Principal) to the request context.
func (m *Middleware) Authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := m.cfg.now()

		// 1. Check Authorization: Bearer <token> first (non-cookie auth skips CSRF).
		if rawBearer, hasBearer := extractBearerToken(r); hasBearer {
			p, err := m.authenticateToken(rawBearer, now)
			if err != nil {
				m.auditDeny(r, Principal{}, "auth.token_rejected", "", err.Error())
				writeJSONError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			ctx := WithPrincipal(r.Context(), p)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		// 2. Check session cookie.
		cookie, err := r.Cookie(m.cfg.cookieName())
		if err != nil || strings.TrimSpace(cookie.Value) == "" {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}

		p, sess, err := m.authenticateSession(cookie.Value, now)
		if err != nil {
			m.auditDeny(r, Principal{}, "auth.session_rejected", "", err.Error())
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}

		// 3. Enforce CSRF header on cookie-authenticated mutating requests.
		if isMutatingMethod(r.Method) {
			provided := strings.TrimSpace(r.Header.Get(m.cfg.csrfHeaderName()))
			if !ConstantTimeEqualHash(provided, sess.CSRFToken) {
				m.auditDeny(r, p, "auth.csrf_denied", sess.ID, "missing or invalid CSRF token")
				writeJSONError(w, http.StatusForbidden, "csrf token invalid or missing")
				return
			}
		}

		ctx := WithPrincipal(r.Context(), p)
		ctx = context.WithValue(ctx, csrfCtxKey, sess.CSRFToken)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (m *Middleware) authenticateToken(rawToken string, now time.Time) (Principal, error) {
	if m.cfg.Store == nil || strings.TrimSpace(rawToken) == "" {
		return Principal{}, ErrUnauthorized
	}
	tok, err := m.cfg.Store.GetAPITokenByHash(HashToken(rawToken))
	if err != nil {
		return Principal{}, ErrUnauthorized
	}
	if tok.RevokedAt != nil {
		return Principal{}, ErrRevoked
	}
	if !tok.IsActive(now) {
		return Principal{}, ErrExpired
	}
	user, err := m.cfg.Store.GetUser(tok.UserID)
	if err != nil || user.Disabled {
		return Principal{}, ErrUnauthorized
	}
	grants, err := m.cfg.Store.ListGrantsForUser(user.ID)
	if err != nil {
		return Principal{}, err
	}
	_ = m.cfg.Store.TouchAPIToken(tok.ID, now)

	return Principal{
		UserID:      user.ID,
		Email:       user.Email,
		DisplayName: user.DisplayName,
		Role:        user.Role,
		TenantID:    user.TenantID,
		Grants:      grants,
		AuthMethod:  AuthMethodToken,
		TokenID:     tok.ID,
		TokenScopes: cloneStrings(tok.Scopes),
		TokenRepos:  cloneStrings(tok.Repos),
	}, nil
}

func (m *Middleware) authenticateSession(rawToken string, now time.Time) (Principal, Session, error) {
	if m.cfg.Store == nil || strings.TrimSpace(rawToken) == "" {
		return Principal{}, Session{}, ErrUnauthorized
	}
	sess, err := m.cfg.Store.GetSessionByTokenHash(HashToken(rawToken))
	if err != nil {
		return Principal{}, Session{}, ErrUnauthorized
	}
	if sess.RevokedAt != nil {
		return Principal{}, Session{}, ErrRevoked
	}
	if !sess.IsActive(now) {
		return Principal{}, Session{}, ErrExpired
	}
	user, err := m.cfg.Store.GetUser(sess.UserID)
	if err != nil || user.Disabled {
		return Principal{}, Session{}, ErrUnauthorized
	}
	grants, err := m.cfg.Store.ListGrantsForUser(user.ID)
	if err != nil {
		return Principal{}, Session{}, err
	}

	return Principal{
		UserID:      user.ID,
		Email:       user.Email,
		DisplayName: user.DisplayName,
		Role:        user.Role,
		TenantID:    user.TenantID,
		Grants:      grants,
		AuthMethod:  AuthMethodSession,
		SessionID:   sess.ID,
	}, sess, nil
}

// RequireRole ensures the authenticated caller meets or exceeds min Role.
// For admin-role routes accessed via bearer API tokens, the token must also
// carry an explicit admin scope ("admin" or "*").
func (m *Middleware) RequireRole(min Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := PrincipalFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if !p.HasRole(min) {
			m.auditDeny(r, p, "auth.role_denied", string(min), "insufficient role")
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		if min == RoleAdmin && p.AuthMethod == AuthMethodToken && !tokenScopesAllow(p.TokenScopes, ActionAdmin) {
			m.auditDeny(r, p, "auth.scope_denied", string(min), "token lacks admin scope")
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireSessionOrAdminToken restricts credential-management routes to
// interactive session callers or bearer tokens carrying an explicit admin
// scope ("admin" or "*").
func (m *Middleware) RequireSessionOrAdminToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := PrincipalFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if p.AuthMethod == AuthMethodToken && !tokenScopesAllow(p.TokenScopes, ActionAdmin) {
			m.auditDeny(r, p, "auth.scope_denied", "admin", "token management requires session or admin-scoped token")
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireRepoAction ensures the authenticated caller may perform action on the
// repository/namespace extracted by repoFn.
func (m *Middleware) RequireRepoAction(action Action, repoFn func(*http.Request) (repo, namespace string), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := PrincipalFromContext(r.Context())
		if !ok {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		repo, ns := "", ""
		if repoFn != nil {
			repo, ns = repoFn(r)
		}
		scope := NewRLSScope(p, m.cfg.now())
		if !scope.CanAccess(repo, ns, action) {
			m.auditDeny(r, p, "auth.acl_denied", repo, string(action))
			writeJSONError(w, http.StatusForbidden, "forbidden")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (m *Middleware) auditDeny(r *http.Request, p Principal, action, targetID, reason string) {
	if m.cfg.Store == nil {
		return
	}
	_ = m.cfg.Store.AppendAudit(AuditEvent{
		Timestamp:  m.cfg.now(),
		ActorID:    p.UserID,
		ActorEmail: p.Email,
		Action:     action,
		TargetID:   targetID,
		Outcome:    "deny",
		RemoteAddr: r.RemoteAddr,
		Details: map[string]string{
			"method": r.Method,
			"path":   r.URL.Path,
			"reason": reason,
		},
	})
}

func extractBearerToken(r *http.Request) (string, bool) {
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if authz == "" {
		return "", false
	}
	parts := strings.SplitN(authz, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	tok := strings.TrimSpace(parts[1])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = jsoncodec.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
