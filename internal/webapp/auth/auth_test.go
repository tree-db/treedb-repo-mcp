package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"treedb.dev/collections"
)

type testEnv struct {
	store *MemoryStore
	mw    *Middleware
	api   *AdminAPI
	mux   *http.ServeMux
	now   time.Time
	mu    sync.Mutex
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	env := &testEnv{
		store: NewMemoryStore(),
		now:   time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC),
	}
	cfg := MiddlewareConfig{
		Store: env.store,
		Clock: func() time.Time {
			env.mu.Lock()
			defer env.mu.Unlock()
			return env.now
		},
	}
	env.mw = NewMiddleware(cfg)
	env.api = NewAdminAPI(env.store, env.mw)
	env.mux = http.NewServeMux()
	env.api.RegisterRoutes(env.mux)

	// Sample repo-scoped routes for testing RequireRepoAction & collections.Principal propagation.
	env.mux.Handle("GET /repos/{owner}/{name}/docs", env.mw.Authenticate(
		env.mw.RequireRepoAction(ActionRead, func(r *http.Request) (string, string) {
			return r.PathValue("owner") + "/" + r.PathValue("name"), r.URL.Query().Get("ns")
		}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cp, ok := collections.PrincipalFromContext(r.Context())
			if !ok {
				writeJSONError(w, http.StatusInternalServerError, "missing collections principal")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"subject": cp.SubjectID, "tenant": cp.TenantID, "bypass": cp.AllowBypass})
		})),
	))
	env.mux.Handle("POST /repos/{owner}/{name}/docs", env.mw.Authenticate(
		env.mw.RequireRepoAction(ActionWrite, func(r *http.Request) (string, string) {
			return r.PathValue("owner") + "/" + r.PathValue("name"), r.URL.Query().Get("ns")
		}, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusCreated, map[string]string{"status": "written"})
		})),
	))
	return env
}

func (e *testEnv) advance(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = e.now.Add(d)
}

func (e *testEnv) createUser(t *testing.T, email, tenantID string, role Role) User {
	t.Helper()
	u, err := e.store.CreateUser(User{
		Email:          email,
		DisplayName:    email,
		TenantID:       tenantID,
		Provider:       "github",
		ProviderUserID: email,
		Role:           role,
		CreatedAt:      e.now,
		UpdatedAt:      e.now,
	})
	if err != nil {
		t.Fatalf("CreateUser(%s): %v", email, err)
	}
	return u
}

func (e *testEnv) createSession(t *testing.T, userID string, ttl time.Duration) (rawToken string, sess Session) {
	t.Helper()
	var err error
	rawToken, err = GenerateOpaqueToken(32)
	if err != nil {
		t.Fatalf("GenerateOpaqueToken: %v", err)
	}
	csrf, err := GenerateOpaqueToken(24)
	if err != nil {
		t.Fatalf("GenerateOpaqueToken csrf: %v", err)
	}
	sess, err = e.store.CreateSession(Session{
		UserID:    userID,
		TokenHash: HashToken(rawToken),
		CSRFToken: csrf,
		CreatedAt: e.now,
		ExpiresAt: e.now.Add(ttl),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return rawToken, sess
}

func (e *testEnv) createToken(t *testing.T, userID, name string, scopes, repos []string, expiresAt *time.Time) (rawToken string, tok APIToken) {
	t.Helper()
	raw, err := GenerateOpaqueToken(32)
	if err != nil {
		t.Fatalf("GenerateOpaqueToken: %v", err)
	}
	rawToken = "tdb_" + raw
	tok, err = e.store.CreateAPIToken(APIToken{
		UserID:    userID,
		Name:      name,
		TokenHash: HashToken(rawToken),
		Prefix:    rawToken[:10],
		Scopes:    scopes,
		Repos:     repos,
		CreatedAt: e.now,
		ExpiresAt: expiresAt,
	})
	if err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	return rawToken, tok
}

func doReq(handler http.Handler, method, target string, body any, cookie *http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, target, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestUnauthenticatedRejected(t *testing.T) {
	env := newTestEnv(t)

	paths := []struct{ method, path string }{
		{http.MethodGet, "/auth/me"},
		{http.MethodPost, "/auth/logout"},
		{http.MethodGet, "/admin/users"},
		{http.MethodGet, "/admin/grants"},
		{http.MethodGet, "/admin/tokens"},
		{http.MethodGet, "/admin/audit"},
		{http.MethodGet, "/repos/acme/alpha/docs"},
		{http.MethodPost, "/repos/acme/alpha/docs"},
	}
	for _, tc := range paths {
		rec := doReq(env.mux, tc.method, tc.path, nil, nil, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s: got %d, want 401", tc.method, tc.path, rec.Code)
		}
	}
}

func TestSessionCookieSecurityAttributes(t *testing.T) {
	rec := httptest.NewRecorder()
	exp := time.Now().Add(time.Hour)
	SetSessionCookie(rec, MiddlewareConfig{}, "secret-tok", exp)
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 cookie, got %d", len(cookies))
	}
	c := cookies[0]
	if !c.HttpOnly {
		t.Error("expected HttpOnly=true")
	}
	if !c.Secure {
		t.Error("expected Secure=true by default")
	}
	if c.SameSite != http.SameSiteLaxMode {
		t.Errorf("expected SameSite=Lax, got %v", c.SameSite)
	}
	if c.Path != "/" {
		t.Errorf("expected Path='/', got %q", c.Path)
	}
}

func TestCSRFProtectionOnCookieMutations(t *testing.T) {
	env := newTestEnv(t)
	user := env.createUser(t, "member@acme.dev", "tenant-a", RoleMember)
	if _, err := env.store.CreateGrant(ACLGrant{UserID: user.ID, Repo: "acme/alpha", Action: ActionWrite, CreatedAt: env.now}); err != nil {
		t.Fatal(err)
	}
	raw, sess := env.createSession(t, user.ID, time.Hour)
	cookie := &http.Cookie{Name: DefaultSessionCookieName, Value: raw}

	// GET works without CSRF header.
	if rec := doReq(env.mux, http.MethodGet, "/repos/acme/alpha/docs", nil, cookie, nil); rec.Code != http.StatusOK {
		t.Fatalf("GET with session cookie: got %d, want 200", rec.Code)
	}

	// POST without CSRF header -> 403.
	if rec := doReq(env.mux, http.MethodPost, "/repos/acme/alpha/docs", nil, cookie, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("POST without CSRF header: got %d, want 403", rec.Code)
	}

	// POST with wrong CSRF header -> 403.
	if rec := doReq(env.mux, http.MethodPost, "/repos/acme/alpha/docs", nil, cookie, map[string]string{
		DefaultCSRFHeaderName: "wrong-token",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("POST with wrong CSRF header: got %d, want 403", rec.Code)
	}

	// POST with valid CSRF header -> 201.
	if rec := doReq(env.mux, http.MethodPost, "/repos/acme/alpha/docs", nil, cookie, map[string]string{
		DefaultCSRFHeaderName: sess.CSRFToken,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("POST with valid CSRF header: got %d, want 201", rec.Code)
	}
}

func TestExpiredRevokedAndDisabledRejected(t *testing.T) {
	env := newTestEnv(t)
	user := env.createUser(t, "u@acme.dev", "t1", RoleViewer)

	// Expired session.
	rawExp, _ := env.createSession(t, user.ID, 5*time.Minute)
	env.advance(10 * time.Minute)
	if rec := doReq(env.mux, http.MethodGet, "/auth/me", nil, &http.Cookie{Name: DefaultSessionCookieName, Value: rawExp}, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired session: got %d, want 401", rec.Code)
	}

	// Revoked session.
	rawRev, sessRev := env.createSession(t, user.ID, time.Hour)
	if err := env.store.RevokeSession(sessRev.ID, env.now); err != nil {
		t.Fatal(err)
	}
	if rec := doReq(env.mux, http.MethodGet, "/auth/me", nil, &http.Cookie{Name: DefaultSessionCookieName, Value: rawRev}, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked session: got %d, want 401", rec.Code)
	}

	// Expired API token.
	expTime := env.now.Add(5 * time.Minute)
	rawTokExp, _ := env.createToken(t, user.ID, "short", []string{"repo:read"}, nil, &expTime)
	env.advance(10 * time.Minute)
	if rec := doReq(env.mux, http.MethodGet, "/auth/me", nil, nil, map[string]string{"Authorization": "Bearer " + rawTokExp}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token: got %d, want 401", rec.Code)
	}

	// Revoked API token.
	rawTokRev, tokRev := env.createToken(t, user.ID, "rev", []string{"repo:read"}, nil, nil)
	if err := env.store.RevokeAPIToken(tokRev.ID, env.now); err != nil {
		t.Fatal(err)
	}
	if rec := doReq(env.mux, http.MethodGet, "/auth/me", nil, nil, map[string]string{"Authorization": "Bearer " + rawTokRev}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token: got %d, want 401", rec.Code)
	}

	// Disabled user's otherwise valid session & token are rejected.
	rawValid, _ := env.createSession(t, user.ID, time.Hour)
	rawTokValid, _ := env.createToken(t, user.ID, "ok", []string{"repo:read"}, nil, nil)
	if _, err := env.store.SetUserDisabled(user.ID, true); err != nil {
		t.Fatal(err)
	}
	if rec := doReq(env.mux, http.MethodGet, "/auth/me", nil, &http.Cookie{Name: DefaultSessionCookieName, Value: rawValid}, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled user session: got %d, want 401", rec.Code)
	}
	if rec := doReq(env.mux, http.MethodGet, "/auth/me", nil, nil, map[string]string{"Authorization": "Bearer " + rawTokValid}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled user token: got %d, want 401", rec.Code)
	}
}

func TestCrossRepoAndPrivilegeEscalationDenied(t *testing.T) {
	env := newTestEnv(t)
	viewer := env.createUser(t, "viewer@acme.dev", "tenant-a", RoleViewer)
	member := env.createUser(t, "member@acme.dev", "tenant-a", RoleMember)

	// Viewer has read on acme/alpha only (even if someone creates a write grant, RoleViewer caps writes!).
	if _, err := env.store.CreateGrant(ACLGrant{UserID: viewer.ID, Repo: "acme/alpha", Action: ActionWrite, CreatedAt: env.now}); err != nil {
		t.Fatal(err)
	}
	// Member has write on acme/alpha namespace "docs" only.
	if _, err := env.store.CreateGrant(ACLGrant{UserID: member.ID, Repo: "acme/alpha", Namespace: "docs", Action: ActionWrite, CreatedAt: env.now}); err != nil {
		t.Fatal(err)
	}

	vRaw, vSess := env.createSession(t, viewer.ID, time.Hour)
	vCookie := &http.Cookie{Name: DefaultSessionCookieName, Value: vRaw}
	vCSRF := map[string]string{DefaultCSRFHeaderName: vSess.CSRFToken}

	mRaw, mSess := env.createSession(t, member.ID, time.Hour)
	mCookie := &http.Cookie{Name: DefaultSessionCookieName, Value: mRaw}
	mCSRF := map[string]string{DefaultCSRFHeaderName: mSess.CSRFToken}

	// Viewer can read acme/alpha, cannot write acme/alpha, cannot read acme/secret.
	if rec := doReq(env.mux, http.MethodGet, "/repos/acme/alpha/docs", nil, vCookie, nil); rec.Code != http.StatusOK {
		t.Fatalf("viewer read acme/alpha: got %d, want 200", rec.Code)
	}
	if rec := doReq(env.mux, http.MethodPost, "/repos/acme/alpha/docs", nil, vCookie, vCSRF); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer write acme/alpha (role cap): got %d, want 403", rec.Code)
	}
	if rec := doReq(env.mux, http.MethodGet, "/repos/acme/secret/docs", nil, vCookie, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer read acme/secret: got %d, want 403", rec.Code)
	}

	// Member can write acme/alpha?ns=docs, denied on ?ns=secrets and acme/other.
	if rec := doReq(env.mux, http.MethodPost, "/repos/acme/alpha/docs?ns=docs", nil, mCookie, mCSRF); rec.Code != http.StatusCreated {
		t.Fatalf("member write acme/alpha ns=docs: got %d, want 201", rec.Code)
	}
	if rec := doReq(env.mux, http.MethodPost, "/repos/acme/alpha/docs?ns=secrets", nil, mCookie, mCSRF); rec.Code != http.StatusForbidden {
		t.Fatalf("member write acme/alpha ns=secrets: got %d, want 403", rec.Code)
	}
	if rec := doReq(env.mux, http.MethodGet, "/repos/acme/other/docs", nil, mCookie, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("member read acme/other: got %d, want 403", rec.Code)
	}

	// Privilege escalation attempts: viewer/member hitting admin routes -> 403.
	if rec := doReq(env.mux, http.MethodGet, "/admin/users", nil, vCookie, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer GET /admin/users: got %d, want 403", rec.Code)
	}
	if rec := doReq(env.mux, http.MethodPatch, "/admin/users/"+member.ID, map[string]string{"role": "admin"}, mCookie, mCSRF); rec.Code != http.StatusForbidden {
		t.Fatalf("member self-escalate role: got %d, want 403", rec.Code)
	}
	if rec := doReq(env.mux, http.MethodPost, "/admin/grants", map[string]string{"user_id": member.ID, "repo": "*", "action": "admin"}, mCookie, mCSRF); rec.Code != http.StatusForbidden {
		t.Fatalf("member create wildcard admin grant: got %d, want 403", rec.Code)
	}
	// Member attempting to mint an admin-scoped API token -> 403.
	if rec := doReq(env.mux, http.MethodPost, "/admin/tokens", map[string]any{"name": "esc", "scopes": []string{"admin"}}, mCookie, mCSRF); rec.Code != http.StatusForbidden {
		t.Fatalf("member mint admin token: got %d, want 403", rec.Code)
	}
	// Viewer attempting to mint a write-scoped API token -> 403.
	if rec := doReq(env.mux, http.MethodPost, "/admin/tokens", map[string]any{"name": "esc", "scopes": []string{"repo:write"}}, vCookie, vCSRF); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer mint write token: got %d, want 403", rec.Code)
	}
	// Scoped member token with repo:read + repos=["acme/alpha"] cannot write even with write grant.
	tokRaw, tokObj := env.createToken(t, member.ID, "ro-tok", []string{"repo:read"}, []string{"acme/alpha"}, nil)
	if rec := doReq(env.mux, http.MethodGet, "/repos/acme/alpha/docs?ns=docs", nil, nil, map[string]string{"Authorization": "Bearer " + tokRaw}); rec.Code != http.StatusOK {
		t.Fatalf("ro token GET acme/alpha: got %d, want 200", rec.Code)
	}
	if rec := doReq(env.mux, http.MethodPost, "/repos/acme/alpha/docs?ns=docs", nil, nil, map[string]string{"Authorization": "Bearer " + tokRaw}); rec.Code != http.StatusForbidden {
		t.Fatalf("ro token POST acme/alpha: got %d, want 403", rec.Code)
	}
	// Viewer attempting to revoke member's token -> 403.
	if rec := doReq(env.mux, http.MethodDelete, "/admin/tokens/"+tokObj.ID, nil, vCookie, vCSRF); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer revoke member token: got %d, want 403", rec.Code)
	}
}

func TestAdminAPILifecycleAndAudit(t *testing.T) {
	env := newTestEnv(t)
	admin := env.createUser(t, "admin@acme.dev", "tenant-a", RoleAdmin)
	raw, sess := env.createSession(t, admin.ID, time.Hour)
	cookie := &http.Cookie{Name: DefaultSessionCookieName, Value: raw}
	csrf := map[string]string{DefaultCSRFHeaderName: sess.CSRFToken}

	// /auth/me returns principal and CSRF token.
	rec := doReq(env.mux, http.MethodGet, "/auth/me", nil, cookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /auth/me: got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), sess.CSRFToken) {
		t.Error("expected csrf_token in /auth/me response for session auth")
	}

	// Create user.
	rec = doReq(env.mux, http.MethodPost, "/admin/users", map[string]string{
		"email":        "bob@acme.dev",
		"display_name": "Bob",
		"tenant_id":    "tenant-a",
		"role":         "viewer",
	}, cookie, csrf)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /admin/users: got %d body=%s", rec.Code, rec.Body.String())
	}
	var bob User
	if err := json.Unmarshal(rec.Body.Bytes(), &bob); err != nil {
		t.Fatal(err)
	}

	// Update role to member.
	rec = doReq(env.mux, http.MethodPatch, "/admin/users/"+bob.ID, map[string]string{"role": "member"}, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /admin/users: got %d", rec.Code)
	}

	// Create ACL grant and revoke it.
	rec = doReq(env.mux, http.MethodPost, "/admin/grants", map[string]string{
		"user_id": bob.ID,
		"repo":    "acme/docs",
		"action":  "write",
	}, cookie, csrf)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /admin/grants: got %d", rec.Code)
	}
	var grant ACLGrant
	_ = json.Unmarshal(rec.Body.Bytes(), &grant)

	rec = doReq(env.mux, http.MethodDelete, "/admin/grants/"+grant.ID, nil, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /admin/grants: got %d", rec.Code)
	}

	// Create API token: raw token returned once, only SHA-256 hash stored.
	rec = doReq(env.mux, http.MethodPost, "/admin/tokens", map[string]any{
		"user_id": bob.ID,
		"name":    "ci",
		"scopes":  []string{"repo:read"},
		"repos":   []string{"acme/docs"},
	}, cookie, csrf)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /admin/tokens: got %d body=%s", rec.Code, rec.Body.String())
	}
	var tokResp struct {
		Token    APIToken `json:"token"`
		RawToken string   `json:"raw_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tokResp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tokResp.RawToken, "tdb_") {
		t.Fatalf("expected raw token with tdb_ prefix, got %q", tokResp.RawToken)
	}
	storedTok, err := env.store.GetAPIToken(tokResp.Token.ID)
	if err != nil {
		t.Fatal(err)
	}
	if storedTok.TokenHash != HashToken(tokResp.RawToken) {
		t.Fatalf("stored token hash mismatch")
	}

	// Audit log contains entries.
	rec = doReq(env.mux, http.MethodGet, "/admin/audit?limit=10", nil, cookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/audit: got %d", rec.Code)
	}
	var auditResp struct {
		Events []AuditEvent `json:"events"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &auditResp)
	if len(auditResp.Events) < 4 {
		t.Fatalf("expected at least 4 audit events, got %d", len(auditResp.Events))
	}

	// Logout revokes session.
	rec = doReq(env.mux, http.MethodPost, "/auth/logout", nil, cookie, csrf)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /auth/logout: got %d", rec.Code)
	}
	if rec := doReq(env.mux, http.MethodGet, "/auth/me", nil, cookie, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /auth/me after logout: got %d, want 401", rec.Code)
	}
}

func TestGitHubOAuthProvider(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if r.Method != http.MethodPost {
				t.Errorf("expected POST /token, got %s", r.Method)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "gho_test_token"})
		case "/user":
			if r.Header.Get("Authorization") != "Bearer gho_test_token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "login": "octocat", "name": "The Octocat"})
		case "/user/emails":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"email": "old@example.com", "primary": false, "verified": true},
				{"email": "Octo@Example.com", "primary": true, "verified": true},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p, err := NewGitHubOAuthProvider(GitHubOAuthConfig{
		ClientID:         "cid",
		ClientSecret:     "csecret",
		RedirectURL:      "https://app.example.com/auth/callback",
		AuthURL:          srv.URL + "/authorize",
		TokenURL:         srv.URL + "/token",
		UserAPIURL:       srv.URL + "/user",
		UserEmailsAPIURL: srv.URL + "/user/emails",
		HTTPClient:       srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	authURL, err := p.BeginLogin("state-123")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(authURL, "state=state-123") || !strings.Contains(authURL, "client_id=cid") {
		t.Fatalf("unexpected authURL: %s", authURL)
	}

	// State mismatch rejected.
	if _, err := p.CompleteLogin(context.Background(), "code-abc", "wrong", "state-123"); !errors.Is(err, ErrCSRFInvalid) {
		t.Fatalf("expected ErrCSRFInvalid on state mismatch, got %v", err)
	}
	// Empty expected state rejected.
	if _, err := p.CompleteLogin(context.Background(), "code-abc", "state-123", ""); !errors.Is(err, ErrCSRFInvalid) {
		t.Fatalf("expected ErrCSRFInvalid on empty expected state, got %v", err)
	}

	// Happy path fetches user and primary verified email.
	id, err := p.CompleteLogin(context.Background(), "code-abc", "state-123", "state-123")
	if err != nil {
		t.Fatal(err)
	}
	if id.Provider != "github" || id.ProviderUserID != "42" || id.Email != "octo@example.com" || id.DisplayName != "The Octocat" {
		t.Fatalf("unexpected identity: %+v", id)
	}
}

func TestLocalDevProviderOptInAndLoopbackRestriction(t *testing.T) {
	// Zero-value / disabled rejected.
	if _, err := NewLocalDevProvider(LocalDevConfig{}); err == nil {
		t.Fatal("expected error when LocalDevConfig.Enabled is false")
	}

	p, err := NewLocalDevProvider(LocalDevConfig{Enabled: true, DefaultEmail: "dev@local"})
	if err != nil {
		t.Fatal(err)
	}

	// Loopback addresses allowed.
	for _, addr := range []string{"127.0.0.1:54321", "[::1]:54321", "localhost:8080"} {
		req := httptest.NewRequest(http.MethodGet, "/auth/callback", nil)
		req.RemoteAddr = addr
		if _, err := p.CompleteLoginForRequest(req, "st", "st"); err != nil {
			t.Errorf("loopback %s should be allowed, got %v", addr, err)
		}
	}

	// Non-loopback addresses rejected even with spoofed X-Forwarded-For.
	for _, addr := range []string{"10.0.0.5:1234", "203.0.113.10:443", ""} {
		req := httptest.NewRequest(http.MethodGet, "/auth/callback", nil)
		req.RemoteAddr = addr
		req.Header.Set("X-Forwarded-For", "127.0.0.1")
		if _, err := p.CompleteLoginForRequest(req, "st", "st"); !errors.Is(err, ErrForbidden) {
			t.Errorf("non-loopback %q should be rejected with ErrForbidden, got %v", addr, err)
		}
	}
}

func TestRLSScopeAndCollectionsPolicy(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	expired := now.Add(-time.Minute)

	member := Principal{
		UserID:     "u1",
		Role:       RoleMember,
		TenantID:   "tenant-a",
		AuthMethod: AuthMethodSession,
		Grants: []ACLGrant{
			{ID: "g1", UserID: "u1", Repo: "acme/alpha", Action: ActionWrite, CreatedAt: now},
			{ID: "g2", UserID: "u1", Repo: "acme/old", Action: ActionRead, CreatedAt: now, ExpiresAt: &expired},
		},
	}
	scope := NewRLSScope(member, now)
	policy := scope.ToCollectionsPolicy()
	cp := scope.ToCollectionsPrincipal()

	if !policy.Enabled || !policy.FailClosed || policy.EffectiveTenantField() != collections.DefaultRLSTenantField {
		t.Fatalf("unexpected policy config: %+v", policy)
	}

	// Allowed read & write in tenant-a + acme/alpha.
	docOK := []byte(`{"tenant_id":"tenant-a","repo":"acme/alpha"}`)
	if ok, err := policy.ReadPredicate(context.Background(), cp, docOK); err != nil || !ok {
		t.Fatalf("expected allowed read, got ok=%v err=%v", ok, err)
	}
	if err := policy.WriteCheck(context.Background(), cp, docOK); err != nil {
		t.Fatalf("expected allowed write, got %v", err)
	}

	// Cross-tenant denied even for same repo.
	docOtherTenant := []byte(`{"tenant_id":"tenant-b","repo":"acme/alpha"}`)
	if ok, err := policy.ReadPredicate(context.Background(), cp, docOtherTenant); err != nil || ok {
		t.Fatalf("expected cross-tenant read denied, got ok=%v err=%v", ok, err)
	}
	if err := policy.WriteCheck(context.Background(), cp, docOtherTenant); !errors.Is(err, collections.ErrRLSDenied) {
		t.Fatalf("expected ErrRLSDenied on cross-tenant write, got %v", err)
	}

	// Cross-repo and expired grant denied.
	for _, doc := range [][]byte{
		[]byte(`{"tenant_id":"tenant-a","repo":"acme/beta"}`),
		[]byte(`{"tenant_id":"tenant-a","repo":"acme/old"}`),
		[]byte(`{malformed json`),
	} {
		if ok, _ := policy.ReadPredicate(context.Background(), cp, doc); ok {
			t.Errorf("expected read denied for %s", string(doc))
		}
		if err := policy.WriteCheck(context.Background(), cp, doc); !errors.Is(err, collections.ErrRLSDenied) {
			t.Errorf("expected ErrRLSDenied for %s, got %v", string(doc), err)
		}
	}

	// Missing principal fails closed.
	if ok, err := policy.ReadPredicate(context.Background(), collections.Principal{}, docOK); ok || !errors.Is(err, collections.ErrRLSMissingPrincipal) {
		t.Fatalf("expected fail-closed ErrRLSMissingPrincipal on read, got ok=%v err=%v", ok, err)
	}
	if err := policy.WriteCheck(context.Background(), collections.Principal{}, docOK); !errors.Is(err, collections.ErrRLSMissingPrincipal) {
		t.Fatalf("expected fail-closed ErrRLSMissingPrincipal on write, got %v", err)
	}

	// FilterRepos keeps only granted non-expired repos.
	filtered := scope.FilterRepos([]string{"acme/alpha", "acme/beta", "acme/old"}, ActionRead)
	if len(filtered) != 1 || filtered[0] != "acme/alpha" {
		t.Fatalf("unexpected FilterRepos result: %v", filtered)
	}

	// Admin session bypasses RLS.
	admin := Principal{UserID: "adm", Role: RoleAdmin, TenantID: "tenant-a", AuthMethod: AuthMethodSession}
	adminScope := NewRLSScope(admin, now)
	adminCP := adminScope.ToCollectionsPrincipal()
	if !adminCP.AllowBypass {
		t.Fatal("expected admin session to have AllowBypass=true")
	}
	if ok, err := policy.ReadPredicate(context.Background(), adminCP, docOtherTenant); err != nil || !ok {
		t.Fatalf("expected admin bypass read allowed, got ok=%v err=%v", ok, err)
	}
	if err := policy.WriteCheck(context.Background(), adminCP, docOtherTenant); err != nil {
		t.Fatalf("expected admin bypass write allowed, got %v", err)
	}
}

func TestBearerScopesOnAdminAndTokenRoutes(t *testing.T) {
	env := newTestEnv(t)
	admin := env.createUser(t, "admin@acme.dev", "tenant-a", RoleAdmin)
	member := env.createUser(t, "member@acme.dev", "tenant-a", RoleMember)

	// Admin bearer tokens with insufficient scopes must be denied on admin & token routes.
	adminReadRaw, _ := env.createToken(t, admin.ID, "adm-ro", []string{"repo:read"}, nil, nil)
	adminReadHdr := map[string]string{"Authorization": "Bearer " + adminReadRaw}

	adminWriteRaw, _ := env.createToken(t, admin.ID, "adm-rw", []string{"repo:write"}, nil, nil)
	adminWriteHdr := map[string]string{"Authorization": "Bearer " + adminWriteRaw}

	adminScopeRaw, _ := env.createToken(t, admin.ID, "adm-full", []string{"admin"}, nil, nil)
	adminScopeHdr := map[string]string{"Authorization": "Bearer " + adminScopeRaw}

	adminRepoRaw, _ := env.createToken(t, admin.ID, "adm-repo", []string{"admin"}, []string{"acme/alpha"}, nil)
	adminRepoHdr := map[string]string{"Authorization": "Bearer " + adminRepoRaw}

	memberWriteRaw, memberTok := env.createToken(t, member.ID, "mem-rw", []string{"repo:write"}, nil, nil)
	memberWriteHdr := map[string]string{"Authorization": "Bearer " + memberWriteRaw}

	// Non-admin and under-scoped admin tokens rejected on adminOnly routes.
	for _, hdr := range []map[string]string{adminReadHdr, adminWriteHdr, memberWriteHdr} {
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/admin/users"},
			{http.MethodGet, "/admin/grants"},
			{http.MethodGet, "/admin/audit"},
			{http.MethodGet, "/admin/tokens"},
			{http.MethodPost, "/admin/tokens"},
			{http.MethodDelete, "/admin/tokens/" + memberTok.ID},
		} {
			if rec := doReq(env.mux, tc.method, tc.path, map[string]any{"name": "x"}, nil, hdr); rec.Code != http.StatusForbidden {
				t.Errorf("%s %s with under-scoped token: got %d, want 403", tc.method, tc.path, rec.Code)
			}
		}
	}

	// Admin-scoped bearer token allowed on admin routes and token management.
	if rec := doReq(env.mux, http.MethodGet, "/admin/users", nil, nil, adminScopeHdr); rec.Code != http.StatusOK {
		t.Fatalf("admin-scoped token GET /admin/users: got %d, want 200", rec.Code)
	}
	if rec := doReq(env.mux, http.MethodGet, "/admin/tokens", nil, nil, adminScopeHdr); rec.Code != http.StatusOK {
		t.Fatalf("admin-scoped token GET /admin/tokens: got %d, want 200", rec.Code)
	}
	if rec := doReq(env.mux, http.MethodPost, "/admin/tokens", map[string]any{
		"name":   "sub-ro",
		"scopes": []string{"repo:read"},
	}, nil, adminScopeHdr); rec.Code != http.StatusCreated {
		t.Fatalf("admin-scoped token POST /admin/tokens: got %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}

	// Repo-restricted admin token cannot mint unrestricted or out-of-allowlist tokens.
	for _, body := range []map[string]any{
		{"name": "unrestricted", "scopes": []string{"repo:read"}},
		{"name": "other-repo", "scopes": []string{"repo:read"}, "repos": []string{"acme/beta"}},
		{"name": "wildcard", "scopes": []string{"repo:read"}, "repos": []string{"*"}},
	} {
		if rec := doReq(env.mux, http.MethodPost, "/admin/tokens", body, nil, adminRepoHdr); rec.Code != http.StatusForbidden {
			t.Errorf("repo-restricted admin token mint %v: got %d, want 403", body, rec.Code)
		}
	}
	// Repo-restricted admin token CAN mint a token within its repo allowlist.
	if rec := doReq(env.mux, http.MethodPost, "/admin/tokens", map[string]any{
		"name":   "subset",
		"scopes": []string{"repo:read"},
		"repos":  []string{"acme/alpha"},
	}, nil, adminRepoHdr); rec.Code != http.StatusCreated {
		t.Fatalf("repo-restricted admin token mint subset: got %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}

	// Strict JSON decoding rejects unknown fields.
	if rec := doReq(env.mux, http.MethodPost, "/admin/users", map[string]any{
		"email":   "extra@acme.dev",
		"unknown": "field",
	}, nil, adminScopeHdr); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field in POST /admin/users: got %d, want 400", rec.Code)
	}

	// Member session cannot mint unknown/escalated scope strings.
	mRaw, mSess := env.createSession(t, member.ID, time.Hour)
	mCookie := &http.Cookie{Name: DefaultSessionCookieName, Value: mRaw}
	mCSRF := map[string]string{DefaultCSRFHeaderName: mSess.CSRFToken}
	if rec := doReq(env.mux, http.MethodPost, "/admin/tokens", map[string]any{
		"name":   "bad-scope",
		"scopes": []string{"repo:admin"},
	}, mCookie, mCSRF); rec.Code != http.StatusForbidden {
		t.Fatalf("member session mint repo:admin: got %d, want 403", rec.Code)
	}
}

func TestRLSTenantOnlyTokenScopesAndRepoRestrictions(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	docNoRepo := []byte(`{"tenant_id":"tenant-a","title":"global-note"}`)
	docOtherTenant := []byte(`{"tenant_id":"tenant-b","title":"global-note"}`)

	cases := []struct {
		name      string
		principal Principal
		doc       []byte
		wantRead  bool
		wantWrite bool
	}{
		{
			name: "read-only token allowed read, denied write on repo-less doc",
			principal: Principal{
				UserID: "u1", Role: RoleMember, TenantID: "tenant-a",
				AuthMethod: AuthMethodToken, TokenScopes: []string{"repo:read"},
			},
			doc: docNoRepo, wantRead: true, wantWrite: false,
		},
		{
			name: "empty-scope token denied read and write on repo-less doc",
			principal: Principal{
				UserID: "u1", Role: RoleMember, TenantID: "tenant-a",
				AuthMethod: AuthMethodToken, TokenScopes: nil,
			},
			doc: docNoRepo, wantRead: false, wantWrite: false,
		},
		{
			name: "repo-constrained token denied on repo-less doc even with admin scope",
			principal: Principal{
				UserID: "u1", Role: RoleAdmin, TenantID: "tenant-a",
				AuthMethod: AuthMethodToken, TokenScopes: []string{"admin"}, TokenRepos: []string{"acme/alpha"},
			},
			doc: docNoRepo, wantRead: false, wantWrite: false,
		},
		{
			name: "wildcard repo write token allowed on repo-less doc in same tenant",
			principal: Principal{
				UserID: "u1", Role: RoleMember, TenantID: "tenant-a",
				AuthMethod: AuthMethodToken, TokenScopes: []string{"repo:write"}, TokenRepos: []string{"*"},
			},
			doc: docNoRepo, wantRead: true, wantWrite: true,
		},
		{
			name: "unrestricted admin token allowed on repo-less doc in same tenant",
			principal: Principal{
				UserID: "u1", Role: RoleAdmin, TenantID: "tenant-a",
				AuthMethod: AuthMethodToken, TokenScopes: []string{"admin"},
			},
			doc: docNoRepo, wantRead: true, wantWrite: true,
		},
		{
			name: "unrestricted admin token denied on repo-less doc in other tenant",
			principal: Principal{
				UserID: "u1", Role: RoleAdmin, TenantID: "tenant-a",
				AuthMethod: AuthMethodToken, TokenScopes: []string{"admin"},
			},
			doc: docOtherTenant, wantRead: false, wantWrite: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scope := NewRLSScope(tc.principal, now)
			gotRead, err := scope.CanReadDoc(tc.doc)
			if err != nil {
				t.Fatalf("CanReadDoc unexpected err: %v", err)
			}
			if gotRead != tc.wantRead {
				t.Errorf("CanReadDoc: got %v, want %v", gotRead, tc.wantRead)
			}
			wErr := scope.CanWriteDoc(tc.doc)
			if tc.wantWrite && wErr != nil {
				t.Errorf("CanWriteDoc: unexpected err %v", wErr)
			}
			if !tc.wantWrite && !errors.Is(wErr, collections.ErrRLSDenied) {
				t.Errorf("CanWriteDoc: got err=%v, want ErrRLSDenied", wErr)
			}
		})
	}
}

func TestBearerAuthPrincipalNoRLSBypass(t *testing.T) {
	env := newTestEnv(t)
	admin := env.createUser(t, "admin-bearer@acme.dev", "tenant-a", RoleAdmin)
	rawTok, _ := env.createToken(t, admin.ID, "scoped-ro", []string{"repo:read"}, []string{"acme/alpha"}, nil)

	var attached Principal
	var gotAttached bool
	handler := env.mw.Authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attached, gotAttached = PrincipalFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/check", nil)
	req.Header.Set("Authorization", "Bearer "+rawTok)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bearer auth status = %d, want 200", rec.Code)
	}
	if !gotAttached {
		t.Fatal("expected principal attached by bearer authentication")
	}

	cp := attached.ToCollectionsPrincipal()
	if cp.AllowBypass {
		t.Fatal("expected scoped admin bearer token Principal.ToCollectionsPrincipal().AllowBypass=false")
	}

	policy := NewRLSScope(attached, env.now).ToCollectionsPolicy()
	docAllowed := []byte(`{"tenant_id":"tenant-a","repo":"acme/alpha"}`)
	docOtherRepo := []byte(`{"tenant_id":"tenant-a","repo":"acme/beta"}`)
	docOtherTenant := []byte(`{"tenant_id":"tenant-b","repo":"acme/alpha"}`)

	if ok, err := policy.ReadPredicate(context.Background(), cp, docAllowed); err != nil || !ok {
		t.Fatalf("expected allowed read for acme/alpha, got ok=%v err=%v", ok, err)
	}
	if ok, err := policy.ReadPredicate(context.Background(), cp, docOtherRepo); err != nil || ok {
		t.Fatalf("expected denied read for acme/beta, got ok=%v err=%v", ok, err)
	}
	if ok, err := policy.ReadPredicate(context.Background(), cp, docOtherTenant); err != nil || ok {
		t.Fatalf("expected denied read for other tenant, got ok=%v err=%v", ok, err)
	}
	if err := policy.WriteCheck(context.Background(), cp, docAllowed); !errors.Is(err, collections.ErrRLSDenied) {
		t.Fatalf("expected ErrRLSDenied for write with read-only bearer token, got %v", err)
	}
	if err := policy.WriteCheck(context.Background(), cp, docOtherTenant); !errors.Is(err, collections.ErrRLSDenied) {
		t.Fatalf("expected ErrRLSDenied for cross-tenant write, got %v", err)
	}

	// Token metadata alone (even without AuthMethodToken) must also disable bypass.
	for _, tc := range []struct {
		name string
		p    Principal
	}{
		{"token_id", Principal{UserID: "a", Role: RoleAdmin, TokenID: "tok-1"}},
		{"token_scopes", Principal{UserID: "a", Role: RoleAdmin, TokenScopes: []string{"repo:read"}}},
		{"token_repos", Principal{UserID: "a", Role: RoleAdmin, TokenRepos: []string{"acme/alpha"}}},
	} {
		if tc.p.ToCollectionsPrincipal().AllowBypass {
			t.Errorf("%s: expected AllowBypass=false", tc.name)
		}
	}
}

type failingRevokeStore struct {
	Store
	err error
}

func (s *failingRevokeStore) RevokeSession(string, time.Time) error {
	return s.err
}

func TestLogoutHandlesRevokeSessionError(t *testing.T) {
	setup := func(t *testing.T, revokeErr error) (*http.ServeMux, *http.Cookie, map[string]string) {
		t.Helper()
		mem := NewMemoryStore()
		now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
		store := &failingRevokeStore{Store: mem, err: revokeErr}
		mw := NewMiddleware(MiddlewareConfig{
			Store: store,
			Clock: func() time.Time { return now },
		})
		api := NewAdminAPI(store, mw)
		mux := http.NewServeMux()
		api.RegisterRoutes(mux)

		u, err := mem.CreateUser(User{
			Email: "u@acme.dev", TenantID: "tenant-a", Role: RoleMember,
			Provider: "invite", CreatedAt: now, UpdatedAt: now,
		})
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		rawSess, err := GenerateOpaqueToken(32)
		if err != nil {
			t.Fatalf("GenerateOpaqueToken: %v", err)
		}
		csrf, err := GenerateOpaqueToken(24)
		if err != nil {
			t.Fatalf("GenerateOpaqueToken CSRF: %v", err)
		}
		if _, err := mem.CreateSession(Session{
			UserID: u.ID, TokenHash: HashToken(rawSess), CSRFToken: csrf,
			CreatedAt: now, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		return mux, &http.Cookie{Name: DefaultSessionCookieName, Value: rawSess}, map[string]string{DefaultCSRFHeaderName: csrf}
	}

	t.Run("store error returns 500 and keeps session cookie", func(t *testing.T) {
		mux, cookie, csrfHdr := setup(t, errors.New("disk full"))
		rec := doReq(mux, http.MethodPost, "/auth/logout", nil, cookie, csrfHdr)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("POST /auth/logout status = %d, want 500 (body=%s)", rec.Code, rec.Body.String())
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == DefaultSessionCookieName && c.MaxAge < 0 {
				t.Fatalf("expected session cookie NOT to be cleared on revoke failure, got %+v", c)
			}
		}
	})

	t.Run("ErrNotFound is idempotent 200 and clears cookie", func(t *testing.T) {
		mux, cookie, csrfHdr := setup(t, ErrNotFound)
		rec := doReq(mux, http.MethodPost, "/auth/logout", nil, cookie, csrfHdr)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /auth/logout status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var cleared bool
		for _, c := range rec.Result().Cookies() {
			if c.Name == DefaultSessionCookieName && c.MaxAge < 0 {
				cleared = true
			}
		}
		if !cleared {
			t.Fatal("expected session cookie to be cleared on ErrNotFound idempotent logout")
		}
	})
}

func TestRLSRejectsNonStringFields(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	member := Principal{
		UserID:     "u1",
		Role:       RoleMember,
		TenantID:   "tenant-a",
		AuthMethod: AuthMethodSession,
		Grants: []ACLGrant{
			{ID: "g1", UserID: "u1", Repo: "acme/alpha", Action: ActionWrite, CreatedAt: now},
		},
	}
	scope := NewRLSScope(member, now)

	malformed := []struct {
		name  string
		field string
		doc   []byte
	}{
		{"tenant_id number", "tenant_id", []byte(`{"tenant_id":123,"repo":"acme/alpha"}`)},
		{"tenant_id null", "tenant_id", []byte(`{"tenant_id":null,"repo":"acme/alpha"}`)},
		{"repo number", "repo", []byte(`{"tenant_id":"tenant-a","repo":42}`)},
		{"repo bool", "repo", []byte(`{"tenant_id":"tenant-a","repo":true}`)},
		{"repo null", "repo", []byte(`{"tenant_id":"tenant-a","repo":null}`)},
		{"repo array", "repo", []byte(`{"tenant_id":"tenant-a","repo":["acme/alpha"]}`)},
		{"repo object", "repo", []byte(`{"tenant_id":"tenant-a","repo":{"name":"acme/alpha"}}`)},
		{"namespace number", "namespace", []byte(`{"tenant_id":"tenant-a","repo":"acme/alpha","namespace":7}`)},
		{"namespace null", "namespace", []byte(`{"tenant_id":"tenant-a","repo":"acme/alpha","namespace":null}`)},
	}
	for _, tc := range malformed {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseDocRLSFields(tc.doc, collections.DefaultRLSTenantField, DefaultRepoField, DefaultNamespaceField); err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("parseDocRLSFields(%s): got err=%v, want error mentioning %q", tc.doc, err, tc.field)
			}
			if ok, err := scope.CanReadDoc(tc.doc); err != nil || ok {
				t.Errorf("CanReadDoc(%s): got ok=%v err=%v, want false, nil", tc.doc, ok, err)
			}
			if err := scope.CanWriteDoc(tc.doc); !errors.Is(err, collections.ErrRLSDenied) {
				t.Errorf("CanWriteDoc(%s): got err=%v, want ErrRLSDenied", tc.doc, err)
			}
		})
	}

	// Omitting repo still falls back to tenant-level access, and non-RLS fields may be non-strings.
	docNoRepo := []byte(`{"tenant_id":"tenant-a","count":42,"tags":["a"],"meta":{"ok":true}}`)
	if ok, err := scope.CanReadDoc(docNoRepo); err != nil || !ok {
		t.Fatalf("CanReadDoc(docNoRepo): got ok=%v err=%v, want true, nil", ok, err)
	}
	if err := scope.CanWriteDoc(docNoRepo); err != nil {
		t.Fatalf("CanWriteDoc(docNoRepo): unexpected err=%v", err)
	}
}
