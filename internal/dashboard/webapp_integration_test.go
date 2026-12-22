package dashboard

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/webapp/auth"
	"github.com/tree-db/treedb-repo-mcp/internal/webapp/push"
	"github.com/tree-db/treedb-repo-mcp/internal/webapp/rpc"
)

type stubLoginProvider struct{ name string }

func (p stubLoginProvider) Name() string                       { return p.name }
func (p stubLoginProvider) BeginLogin(string) (string, error)  { return "", nil }
func (p stubLoginProvider) CompleteLogin(context.Context, string, string, string) (auth.LoginIdentity, error) {
	return auth.LoginIdentity{}, nil
}

func TestWebAppCoreAssetsReachable(t *testing.T) {
	if err := VerifyCoreAppAssets(); err != nil {
		t.Fatalf("VerifyCoreAppAssets failed: %v", err)
	}
	h := NewStandalone(nil, nil)
	srv := httptest.NewServer(h)
	defer srv.Close()

	for _, assetPath := range CoreAppAssetPaths() {
		resp, err := http.Get(srv.URL + assetPath)
		if err != nil {
			t.Fatalf("GET %s failed: %v", assetPath, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d want 200", assetPath, resp.StatusCode)
		}
		if len(body) == 0 {
			t.Fatalf("GET %s returned empty body", assetPath)
		}
	}
}

func TestWebAppDisabledPreservesLegacyBehavior(t *testing.T) {
	h := NewStandalone(nil, nil)
	h.SetWebAppConfig(WebAppConfig{})
	srv := httptest.NewServer(h)
	defer srv.Close()

	// Legacy dashboard route still serves 200 HTML.
	resp, err := http.Get(srv.URL + "/dashboard")
	if err != nil {
		t.Fatalf("GET /dashboard failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /dashboard status=%d want 200", resp.StatusCode)
	}

	// New webapp routes are not mounted when config is empty.
	for _, p := range []string{"/api/v2/meta", "/auth/me", "/admin/users", "/api/v2/stream", "/api/v2/rpc/echo"} {
		r, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatalf("GET %s failed: %v", p, err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s status=%d want 404 when disabled", p, r.StatusCode)
		}
	}
}

func TestWebAppIntegrationEndToEnd(t *testing.T) {
	now := time.Now().UTC()
	store := auth.NewMemoryStore()
	mw := auth.NewMiddleware(auth.MiddlewareConfig{
		Store:             store,
		InsecureAllowHTTP: true,
	})

	adminUser, err := store.CreateUser(auth.User{
		Email:          "admin@acme.test",
		DisplayName:    "Admin",
		TenantID:       "acme",
		Provider:       "local",
		ProviderUserID: "admin-1",
		Role:           auth.RoleAdmin,
		CreatedAt:      now,
		UpdatedAt:      now,
	})
	if err != nil {
		t.Fatalf("create admin user: %v", err)
	}
	viewerUser, err := store.CreateUser(auth.User{
		Email:          "viewer@beta.test",
		DisplayName:    "Viewer",
		TenantID:       "beta",
		Provider:       "local",
		ProviderUserID: "viewer-1",
		Role:           auth.RoleViewer,
		CreatedAt:      now,
		UpdatedAt:      now,
	})
	if err != nil {
		t.Fatalf("create viewer user: %v", err)
	}

	makeSessionCookie := func(userID string) *http.Cookie {
		t.Helper()
		rawToken, err := auth.GenerateOpaqueToken(32)
		if err != nil {
			t.Fatalf("generate session token: %v", err)
		}
		csrf, err := auth.GenerateOpaqueToken(16)
		if err != nil {
			t.Fatalf("generate csrf token: %v", err)
		}
		if _, err := store.CreateSession(auth.Session{
			UserID:    userID,
			TokenHash: auth.HashToken(rawToken),
			CSRFToken: csrf,
			CreatedAt: now,
			ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatalf("create session: %v", err)
		}
		return &http.Cookie{
			Name:  auth.DefaultSessionCookieName,
			Value: rawToken,
			Path:  "/",
		}
	}

	adminCookie := makeSessionCookie(adminUser.ID)
	viewerCookie := makeSessionCookie(viewerUser.ID)

	hub := push.NewHub(push.Config{
		Filter:            push.TenantRLSFilter,
		HeartbeatInterval: 10 * time.Second,
		RetryInterval:     time.Second,
	})
	defer hub.Close()

	type echoReq struct {
		Message string `json:"message"`
	}
	type echoResp struct {
		Message string `json:"message"`
		UserID  string `json:"user_id"`
	}
	router := rpc.NewRouter(rpc.RouterOptions{
		AuthFunc: func(r *http.Request, _ rpc.RouteMeta) (context.Context, error) {
			cookie, err := r.Cookie(auth.DefaultSessionCookieName)
			if err != nil || cookie.Value == "" {
				return nil, rpc.ErrUnauthorized("missing session cookie")
			}
			sess, err := store.GetSessionByTokenHash(auth.HashToken(cookie.Value))
			if err != nil || !sess.IsActive(time.Now().UTC()) {
				return nil, rpc.ErrUnauthorized("invalid session")
			}
			u, err := store.GetUser(sess.UserID)
			if err != nil {
				return nil, rpc.ErrUnauthorized("user not found")
			}
			return auth.WithPrincipal(r.Context(), auth.Principal{
				UserID:     u.ID,
				Email:      u.Email,
				Role:       u.Role,
				TenantID:   u.TenantID,
				AuthMethod: auth.AuthMethodSession,
				SessionID:  sess.ID,
			}), nil
		},
	})
	rpc.Handle(router, http.MethodPost, "/echo", func(ctx context.Context, req echoReq) (echoResp, error) {
		p, ok := auth.PrincipalFromContext(ctx)
		if !ok {
			return echoResp{}, rpc.ErrUnauthorized("missing principal")
		}
		return echoResp{Message: req.Message, UserID: p.UserID}, nil
	}, rpc.WithName("echo"), rpc.WithScope("repo:read"))

	h := NewStandalone(nil, nil)
	h.SetWebAppConfig(WebAppConfig{
		AuthStore:              store,
		AuthMiddleware:         mw,
		PushHub:                hub,
		RPCRouter:              router,
		LoginProviders:         []auth.LoginProvider{stubLoginProvider{name: "github"}},
		LoginURL:               "/login",
		Version:                "v1-test",
		StreamPolicy:           StreamPolicyProtected,
		StreamFilterConfigured: true,
		RPCAuthConfigured:      true,
	})

	srv := httptest.NewServer(h)
	defer srv.Close()
	client := srv.Client()

	doReq := func(method, path string, cookie *http.Cookie, body []byte) *http.Response {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequest(method, srv.URL+path, rdr)
		if err != nil {
			t.Fatalf("new request %s %s: %v", method, path, err)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		return resp
	}

	// 1. /auth/me unauthenticated -> 401; authenticated -> 200 with principal.
	unauthMe := doReq(http.MethodGet, "/auth/me", nil, nil)
	unauthMe.Body.Close()
	if unauthMe.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /auth/me status=%d want 401", unauthMe.StatusCode)
	}

	adminMe := doReq(http.MethodGet, "/auth/me", adminCookie, nil)
	var mePayload struct {
		Email string    `json:"email"`
		Role  auth.Role `json:"role"`
	}
	if err := json.NewDecoder(adminMe.Body).Decode(&mePayload); err != nil {
		adminMe.Body.Close()
		t.Fatalf("decode /auth/me: %v", err)
	}
	adminMe.Body.Close()
	if adminMe.StatusCode != http.StatusOK || mePayload.Email != adminUser.Email || mePayload.Role != auth.RoleAdmin {
		t.Fatalf("admin /auth/me status=%d payload=%+v", adminMe.StatusCode, mePayload)
	}

	// 2. /admin/users: admin allowed (200), viewer forbidden (403).
	adminUsers := doReq(http.MethodGet, "/admin/users", adminCookie, nil)
	adminUsers.Body.Close()
	if adminUsers.StatusCode != http.StatusOK {
		t.Fatalf("admin GET /admin/users status=%d want 200", adminUsers.StatusCode)
	}

	viewerUsers := doReq(http.MethodGet, "/admin/users", viewerCookie, nil)
	viewerUsers.Body.Close()
	if viewerUsers.StatusCode != http.StatusForbidden {
		t.Fatalf("viewer GET /admin/users status=%d want 403", viewerUsers.StatusCode)
	}

	// 3. /api/v2/rpc/echo: typed call succeeds, unknown field returns uniform error envelope.
	rpcOK := doReq(http.MethodPost, "/api/v2/rpc/echo", adminCookie, []byte(`{"message":"hello"}`))
	var gotEcho echoResp
	if err := json.NewDecoder(rpcOK.Body).Decode(&gotEcho); err != nil {
		rpcOK.Body.Close()
		t.Fatalf("decode rpc echo: %v", err)
	}
	rpcOK.Body.Close()
	if rpcOK.StatusCode != http.StatusOK || gotEcho.Message != "hello" || gotEcho.UserID != adminUser.ID {
		t.Fatalf("rpc echo status=%d resp=%+v", rpcOK.StatusCode, gotEcho)
	}

	rpcBad := doReq(http.MethodPost, "/api/v2/rpc/echo", adminCookie, []byte(`{"message":"hi","unknown":true}`))
	var env rpc.ErrorEnvelope
	if err := json.NewDecoder(rpcBad.Body).Decode(&env); err != nil {
		rpcBad.Body.Close()
		t.Fatalf("decode rpc error envelope: %v", err)
	}
	rpcBad.Body.Close()
	if rpcBad.StatusCode != http.StatusBadRequest || env.Error.Code != "bad_request" || env.Error.RequestID == "" {
		t.Fatalf("rpc bad request status=%d env=%+v", rpcBad.StatusCode, env)
	}

	rpcUnauth := doReq(http.MethodPost, "/api/v2/rpc/echo", nil, []byte(`{"message":"hi"}`))
	rpcUnauth.Body.Close()
	if rpcUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("rpc unauth status=%d want 401", rpcUnauth.StatusCode)
	}

	// 4. /api/v2/meta exposes routes, version, providers, and core assets.
	metaResp := doReq(http.MethodGet, "/api/v2/meta", nil, nil)
	var meta WebAppMeta
	if err := json.NewDecoder(metaResp.Body).Decode(&meta); err != nil {
		metaResp.Body.Close()
		t.Fatalf("decode /api/v2/meta: %v", err)
	}
	metaResp.Body.Close()
	if metaResp.StatusCode != http.StatusOK || meta.Version != "v1-test" || !meta.AuthEnabled || !meta.PushEnabled || !meta.RPCEnabled {
		t.Fatalf("unexpected meta status=%d meta=%+v", metaResp.StatusCode, meta)
	}
	if len(meta.RPCRoutes) != 1 || meta.RPCRoutes[0].Name != "echo" {
		t.Fatalf("unexpected meta rpc routes: %+v", meta.RPCRoutes)
	}
	if meta.LoginURL != "/login" || len(meta.LoginProviders) != 1 || meta.LoginProviders[0] != "github" {
		t.Fatalf("unexpected meta login info: url=%q providers=%+v", meta.LoginURL, meta.LoginProviders)
	}
	if len(meta.CoreAssets) != len(coreAppAssetFiles) {
		t.Fatalf("unexpected meta core assets: %+v", meta.CoreAssets)
	}

	// 5. /api/v2/stream SSE event filtered by tenant ACL (admin=acme sees acme, not beta).
	sseUnauth := doReq(http.MethodGet, "/api/v2/stream", nil, nil)
	sseUnauth.Body.Close()
	if sseUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth SSE status=%d want 401", sseUnauth.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sseReq, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v2/stream", nil)
	if err != nil {
		t.Fatalf("new SSE request: %v", err)
	}
	sseReq.AddCookie(adminCookie)
	sseReq.Header.Set("Accept-Encoding", "gzip") // ensure gzip is skipped for SSE
	sseResp, err := client.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE connect failed: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status=%d want 200", sseResp.StatusCode)
	}
	if ce := sseResp.Header.Get("Content-Encoding"); ce != "" {
		t.Fatalf("SSE Content-Encoding=%q want empty (no gzip buffering)", ce)
	}

	go func() {
		time.Sleep(50 * time.Millisecond)
		hub.Publish(push.Event{
			Type:   "notice",
			Topic:  "updates",
			Tenant: "beta",
			Data:   []byte(`{"secret":"beta-only"}`),
		})
		hub.Publish(push.Event{
			Type:   "notice",
			Topic:  "updates",
			Tenant: "acme",
			Data:   []byte(`{"msg":"acme-visible"}`),
		})
	}()

	scanner := bufio.NewScanner(sseResp.Body)
	var gotData string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "beta-only") {
			t.Fatalf("RLS leak: admin(acme) received beta event: %q", line)
		}
		if strings.HasPrefix(line, "data:") && strings.Contains(line, "acme-visible") {
			gotData = line
			break
		}
	}
	if gotData == "" {
		t.Fatalf("expected acme-visible SSE event, err=%v", scanner.Err())
	}

	// 6. Legacy dashboard routes remain unaffected.
	for _, p := range []string{"/dashboard", "/favicon.svg", "/dashboard/app/core/shell.js"} {
		legacy := doReq(http.MethodGet, p, nil, nil)
		legacy.Body.Close()
		if legacy.StatusCode != http.StatusOK {
			t.Fatalf("legacy GET %s status=%d want 200", p, legacy.StatusCode)
		}
	}
}

func TestWebAppStreamPolicyFailClosedAndMiddlewarePreserved(t *testing.T) {
	hub := push.NewHub(push.Config{
		Filter:            push.TenantRLSFilter,
		HeartbeatInterval: 10 * time.Second,
		RetryInterval:     time.Second,
	})
	defer hub.Close()

	// 1. Unset StreamPolicy fails closed.
	unsetMux := http.NewServeMux()
	MountWebApp(unsetMux, WebAppConfig{PushHub: hub})
	unsetSrv := httptest.NewServer(unsetMux)
	defer unsetSrv.Close()

	resp, err := http.Get(unsetSrv.URL + "/api/v2/stream")
	if err != nil {
		t.Fatalf("GET unset stream: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unset stream policy status=%d want 404", resp.StatusCode)
	}
	var unsetMeta WebAppMeta
	metaResp, err := http.Get(unsetSrv.URL + "/api/v2/meta")
	if err != nil {
		t.Fatalf("GET unset meta: %v", err)
	}
	_ = json.NewDecoder(metaResp.Body).Decode(&unsetMeta)
	metaResp.Body.Close()
	if unsetMeta.PushEnabled {
		t.Fatalf("expected PushEnabled=false when StreamPolicy unset")
	}

	// 2. Protected stream without StreamFilterConfigured fails closed.
	store := auth.NewMemoryStore()
	mw := auth.NewMiddleware(auth.MiddlewareConfig{Store: store, InsecureAllowHTTP: true})
	noFilterMux := http.NewServeMux()
	MountWebApp(noFilterMux, WebAppConfig{
		AuthStore:      store,
		AuthMiddleware: mw,
		PushHub:        hub,
		StreamPolicy:   StreamPolicyProtected,
	})
	noFilterSrv := httptest.NewServer(noFilterMux)
	defer noFilterSrv.Close()

	resp, err = http.Get(noFilterSrv.URL + "/api/v2/stream")
	if err != nil {
		t.Fatalf("GET no-filter stream: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("protected stream without filter status=%d want 404", resp.StatusCode)
	}

	// 3. Protected stream with custom ExtractPrincipal still preserves AuthMiddleware.
	customExtractorCalled := false
	mwMux := http.NewServeMux()
	MountWebApp(mwMux, WebAppConfig{
		AuthStore:              store,
		AuthMiddleware:         mw,
		PushHub:                hub,
		StreamPolicy:           StreamPolicyProtected,
		StreamFilterConfigured: true,
		SSEOptions: &push.SSEOptions{
			ExtractPrincipal: func(_ *http.Request) (push.Principal, error) {
				customExtractorCalled = true
				return push.Principal{Subject: "custom", Tenant: "acme"}, nil
			},
		},
	})
	mwSrv := httptest.NewServer(mwMux)
	defer mwSrv.Close()

	resp, err = http.Get(mwSrv.URL + "/api/v2/stream")
	if err != nil {
		t.Fatalf("GET protected custom-extractor stream: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated protected stream status=%d want 401", resp.StatusCode)
	}
	if customExtractorCalled {
		t.Fatalf("AuthMiddleware should reject unauthenticated request before custom ExtractPrincipal")
	}

	// 4. Explicit public stream policy allows unauthenticated access.
	pubMux := http.NewServeMux()
	MountWebApp(pubMux, WebAppConfig{
		PushHub:      hub,
		StreamPolicy: StreamPolicyPublic,
	})
	pubSrv := httptest.NewServer(pubMux)
	defer pubSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, pubSrv.URL+"/api/v2/stream", nil)
	resp, err = pubSrv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET public stream: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("public stream status=%d want 200", resp.StatusCode)
	}
}

func TestWebAppRPCAuthPolicyFailClosed(t *testing.T) {
	type msgResp struct {
		OK bool `json:"ok"`
	}
	router := rpc.NewRouter(rpc.RouterOptions{})
	rpc.Handle(router, http.MethodGet, "/public", func(context.Context, rpc.Empty) (msgResp, error) {
		return msgResp{OK: true}, nil
	}, rpc.WithPublic(), rpc.WithName("public"))
	rpc.Handle(router, http.MethodGet, "/private", func(context.Context, rpc.Empty) (msgResp, error) {
		return msgResp{OK: true}, nil
	}, rpc.WithName("private"))

	// Without AuthMiddleware or RPCAuthConfigured: only public route is mounted.
	anonMux := http.NewServeMux()
	MountWebApp(anonMux, WebAppConfig{RPCRouter: router})
	anonSrv := httptest.NewServer(anonMux)
	defer anonSrv.Close()

	pubResp, err := http.Get(anonSrv.URL + "/api/v2/rpc/public")
	if err != nil {
		t.Fatalf("GET public rpc: %v", err)
	}
	pubResp.Body.Close()
	if pubResp.StatusCode != http.StatusOK {
		t.Fatalf("public rpc status=%d want 200", pubResp.StatusCode)
	}

	privResp, err := http.Get(anonSrv.URL + "/api/v2/rpc/private")
	if err != nil {
		t.Fatalf("GET private rpc: %v", err)
	}
	privResp.Body.Close()
	if privResp.StatusCode != http.StatusNotFound {
		t.Fatalf("private rpc without auth status=%d want 404", privResp.StatusCode)
	}

	var anonMeta WebAppMeta
	metaResp, err := http.Get(anonSrv.URL + "/api/v2/meta")
	if err != nil {
		t.Fatalf("GET meta: %v", err)
	}
	_ = json.NewDecoder(metaResp.Body).Decode(&anonMeta)
	metaResp.Body.Close()
	if len(anonMeta.RPCRoutes) != 1 || anonMeta.RPCRoutes[0].Name != "public" {
		t.Fatalf("expected only public route in meta, got %+v", anonMeta.RPCRoutes)
	}

	// With AuthMiddleware and no RPCAuthConfigured: public is anonymous, private requires auth (401).
	store := auth.NewMemoryStore()
	mw := auth.NewMiddleware(auth.MiddlewareConfig{Store: store, InsecureAllowHTTP: true})
	guardedMux := http.NewServeMux()
	MountWebApp(guardedMux, WebAppConfig{
		AuthStore:      store,
		AuthMiddleware: mw,
		RPCRouter:      router,
	})
	guardedSrv := httptest.NewServer(guardedMux)
	defer guardedSrv.Close()

	pubResp, err = http.Get(guardedSrv.URL + "/api/v2/rpc/public")
	if err != nil {
		t.Fatalf("GET guarded public rpc: %v", err)
	}
	pubResp.Body.Close()
	if pubResp.StatusCode != http.StatusOK {
		t.Fatalf("guarded public rpc status=%d want 200", pubResp.StatusCode)
	}

	privResp, err = http.Get(guardedSrv.URL + "/api/v2/rpc/private")
	if err != nil {
		t.Fatalf("GET guarded private rpc: %v", err)
	}
	privResp.Body.Close()
	if privResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("guarded private rpc status=%d want 401", privResp.StatusCode)
	}
}

func TestWebAppLoginProvidersHiddenWithoutLoginURL(t *testing.T) {
	mux := http.NewServeMux()
	MountWebApp(mux, WebAppConfig{
		LoginProviders: []auth.LoginProvider{stubLoginProvider{name: "github"}},
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v2/meta")
	if err != nil {
		t.Fatalf("GET meta: %v", err)
	}
	var meta WebAppMeta
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		resp.Body.Close()
		t.Fatalf("decode meta: %v", err)
	}
	resp.Body.Close()
	if meta.LoginURL != "" || len(meta.LoginProviders) != 0 {
		t.Fatalf("expected login_url and login_providers omitted without configured LoginURL, got %+v", meta)
	}
}

func TestWebAppRPCOverlappingWildcardAndPrivateRoute(t *testing.T) {
	type msgResp struct {
		Route string `json:"route"`
	}
	router := rpc.NewRouter(rpc.RouterOptions{})
	rpc.Handle(router, http.MethodGet, "/items/", func(context.Context, rpc.Empty) (msgResp, error) {
		return msgResp{Route: "public-wildcard"}, nil
	}, rpc.WithPublic(), rpc.WithName("items_public"))
	rpc.Handle(router, http.MethodGet, "/items/secret", func(context.Context, rpc.Empty) (msgResp, error) {
		return msgResp{Route: "private-secret"}, nil
	}, rpc.WithName("items_secret"))
	rpc.Handle(router, http.MethodGet, "/docs/{id}", func(context.Context, rpc.Empty) (msgResp, error) {
		return msgResp{Route: "public-param"}, nil
	}, rpc.WithPublic(), rpc.WithName("docs_public"))
	rpc.Handle(router, http.MethodGet, "/docs/internal", func(context.Context, rpc.Empty) (msgResp, error) {
		return msgResp{Route: "private-internal"}, nil
	}, rpc.WithName("docs_internal"))

	// Without AuthMiddleware: public wildcards work, overlapping non-public routes fail closed (404).
	anonMux := http.NewServeMux()
	MountWebApp(anonMux, WebAppConfig{RPCRouter: router})
	anonSrv := httptest.NewServer(anonMux)
	defer anonSrv.Close()

	for _, tc := range []struct {
		path string
		want int
	}{
		{"/api/v2/rpc/items/hello", http.StatusOK},
		{"/api/v2/rpc/items/secret", http.StatusNotFound},
		{"/api/v2/rpc/docs/readme", http.StatusOK},
		{"/api/v2/rpc/docs/internal", http.StatusNotFound},
	} {
		resp, err := http.Get(anonSrv.URL + tc.path)
		if err != nil {
			t.Fatalf("anon GET %s: %v", tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("anon GET %s status=%d want %d", tc.path, resp.StatusCode, tc.want)
		}
	}

	// With AuthMiddleware: public wildcards work, overlapping non-public routes require auth (401).
	store := auth.NewMemoryStore()
	mw := auth.NewMiddleware(auth.MiddlewareConfig{Store: store, InsecureAllowHTTP: true})
	guardedMux := http.NewServeMux()
	MountWebApp(guardedMux, WebAppConfig{
		AuthStore:      store,
		AuthMiddleware: mw,
		RPCRouter:      router,
	})
	guardedSrv := httptest.NewServer(guardedMux)
	defer guardedSrv.Close()

	for _, tc := range []struct {
		path string
		want int
	}{
		{"/api/v2/rpc/items/hello", http.StatusOK},
		{"/api/v2/rpc/items/secret", http.StatusUnauthorized},
		{"/api/v2/rpc/docs/readme", http.StatusOK},
		{"/api/v2/rpc/docs/internal", http.StatusUnauthorized},
	} {
		resp, err := http.Get(guardedSrv.URL + tc.path)
		if err != nil {
			t.Fatalf("guarded GET %s: %v", tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("guarded GET %s status=%d want %d", tc.path, resp.StatusCode, tc.want)
		}
	}
}

func TestWebAppStreamRevocationDisconnectsOpenStream(t *testing.T) {
	now := time.Now().UTC()
	store := auth.NewMemoryStore()
	mw := auth.NewMiddleware(auth.MiddlewareConfig{
		Store:             store,
		InsecureAllowHTTP: true,
	})
	hub := push.NewHub(push.Config{
		Filter:            push.TenantRLSFilter,
		HeartbeatInterval: 10 * time.Second,
		RetryInterval:     time.Second,
	})
	defer hub.Close()

	adminUser, err := store.CreateUser(auth.User{
		Email:          "admin@acme.test",
		DisplayName:    "Admin",
		TenantID:       "acme",
		Provider:       "local",
		ProviderUserID: "admin-1",
		Role:           auth.RoleAdmin,
		CreatedAt:      now,
		UpdatedAt:      now,
	})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	alice, err := store.CreateUser(auth.User{
		Email:          "alice@acme.test",
		DisplayName:    "Alice",
		TenantID:       "acme",
		Provider:       "local",
		ProviderUserID: "alice-1",
		Role:           auth.RoleViewer,
		CreatedAt:      now,
		UpdatedAt:      now,
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}

	makeSession := func(userID string) (*http.Cookie, string) {
		raw, err := auth.GenerateOpaqueToken(32)
		if err != nil {
			t.Fatalf("gen session token: %v", err)
		}
		csrf, err := auth.GenerateOpaqueToken(16)
		if err != nil {
			t.Fatalf("gen csrf: %v", err)
		}
		if _, err := store.CreateSession(auth.Session{
			UserID:    userID,
			TokenHash: auth.HashToken(raw),
			CSRFToken: csrf,
			CreatedAt: now,
			ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatalf("create session: %v", err)
		}
		return &http.Cookie{Name: auth.DefaultSessionCookieName, Value: raw, Path: "/"}, csrf
	}

	adminCookie, adminCSRF := makeSession(adminUser.ID)
	aliceCookie, aliceCSRF := makeSession(alice.ID)

	rawAPITok, err := auth.GenerateOpaqueToken(32)
	if err != nil {
		t.Fatalf("gen api token: %v", err)
	}
	tokExp := now.Add(time.Hour)
	apiTok, err := store.CreateAPIToken(auth.APIToken{
		UserID:    alice.ID,
		Name:      "stream-tok",
		TokenHash: auth.HashToken(rawAPITok),
		Prefix:    rawAPITok[:8],
		CreatedAt: now,
		ExpiresAt: &tokExp,
	})
	if err != nil {
		t.Fatalf("create api token: %v", err)
	}

	mux := http.NewServeMux()
	MountWebApp(mux, WebAppConfig{
		AuthStore:              store,
		AuthMiddleware:         mw,
		PushHub:                hub,
		StreamPolicy:           StreamPolicyProtected,
		StreamFilterConfigured: true,
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	openStream := func(cookie *http.Cookie, bearer string) (*http.Response, chan struct{}, context.CancelFunc) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v2/stream", nil)
		if err != nil {
			t.Fatalf("new sse req: %v", err)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("open sse: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("open sse status=%d want 200", resp.StatusCode)
		}
		eofCh := make(chan struct{})
		go func() {
			defer close(eofCh)
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, resp.Body)
		}()
		return resp, eofCh, cancel
	}

	waitClosed := func(name string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("expected %s SSE stream to disconnect after revocation", name)
		}
	}

	// 1. Session logout disconnects that session's open stream.
	_, sessionEOF, sessionCancel := openStream(aliceCookie, "")
	defer sessionCancel()
	logoutReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/auth/logout", nil)
	logoutReq.AddCookie(aliceCookie)
	logoutReq.Header.Set(auth.DefaultCSRFHeaderName, aliceCSRF)
	logoutResp, err := srv.Client().Do(logoutReq)
	if err != nil {
		t.Fatalf("logout req: %v", err)
	}
	logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusOK {
		t.Fatalf("logout status=%d want 200", logoutResp.StatusCode)
	}
	waitClosed("alice session", sessionEOF)

	// 2. Token revocation via admin API disconnects that token's open stream.
	_, tokEOF, tokCancel := openStream(nil, rawAPITok)
	defer tokCancel()
	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/admin/tokens/"+apiTok.ID, nil)
	delReq.AddCookie(adminCookie)
	delReq.Header.Set(auth.DefaultCSRFHeaderName, adminCSRF)
	delResp, err := srv.Client().Do(delReq)
	if err != nil {
		t.Fatalf("delete token req: %v", err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("delete token status=%d want 200", delResp.StatusCode)
	}
	waitClosed("alice token", tokEOF)

	// 3. Disabling a user via admin API disconnects their open stream.
	aliceCookie2, _ := makeSession(alice.ID)
	_, disableEOF, disableCancel := openStream(aliceCookie2, "")
	defer disableCancel()
	patchReq, _ := http.NewRequest(http.MethodPatch, srv.URL+"/admin/users/"+alice.ID, strings.NewReader(`{"disabled":true}`))
	patchReq.AddCookie(adminCookie)
	patchReq.Header.Set(auth.DefaultCSRFHeaderName, adminCSRF)
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := srv.Client().Do(patchReq)
	if err != nil {
		t.Fatalf("disable user req: %v", err)
	}
	patchResp.Body.Close()
	if patchResp.StatusCode != http.StatusOK {
		t.Fatalf("disable user status=%d want 200", patchResp.StatusCode)
	}
	waitClosed("disabled alice", disableEOF)
}

func TestWebAppRPCLatePrivateRouteAndFalseAuthFlag(t *testing.T) {
	type msgResp struct {
		OK bool `json:"ok"`
	}

	// 1. Register a private route AFTER MountWebApp on a router that initially had only public routes.
	router := rpc.NewRouter(rpc.RouterOptions{})
	rpc.Handle(router, http.MethodGet, "/public", func(context.Context, rpc.Empty) (msgResp, error) {
		return msgResp{OK: true}, nil
	}, rpc.WithPublic(), rpc.WithName("public"))

	store := auth.NewMemoryStore()
	mw := auth.NewMiddleware(auth.MiddlewareConfig{Store: store, InsecureAllowHTTP: true})
	mux := http.NewServeMux()
	MountWebApp(mux, WebAppConfig{
		AuthStore:      store,
		AuthMiddleware: mw,
		RPCRouter:      router,
	})

	rpc.Handle(router, http.MethodGet, "/late-private", func(context.Context, rpc.Empty) (msgResp, error) {
		return msgResp{OK: true}, nil
	}, rpc.WithName("late_private"))

	srv := httptest.NewServer(mux)
	defer srv.Close()

	pubResp, err := http.Get(srv.URL + "/api/v2/rpc/public")
	if err != nil {
		t.Fatalf("GET public: %v", err)
	}
	pubResp.Body.Close()
	if pubResp.StatusCode != http.StatusOK {
		t.Fatalf("public status=%d want 200", pubResp.StatusCode)
	}

	lateResp, err := http.Get(srv.URL + "/api/v2/rpc/late-private")
	if err != nil {
		t.Fatalf("GET late-private: %v", err)
	}
	lateResp.Body.Close()
	if lateResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("late-private status=%d want 401", lateResp.StatusCode)
	}

	// 2. RPCAuthConfigured=true without an actual AuthFunc on RPCRouter must NOT skip the fallback guard.
	noAuthRouter := rpc.NewRouter(rpc.RouterOptions{})
	rpc.Handle(noAuthRouter, http.MethodGet, "/private", func(context.Context, rpc.Empty) (msgResp, error) {
		return msgResp{OK: true}, nil
	}, rpc.WithName("private"))

	guardedMux := http.NewServeMux()
	MountWebApp(guardedMux, WebAppConfig{
		AuthStore:         store,
		AuthMiddleware:    mw,
		RPCRouter:         noAuthRouter,
		RPCAuthConfigured: true,
	})
	guardedSrv := httptest.NewServer(guardedMux)
	defer guardedSrv.Close()

	resp, err := http.Get(guardedSrv.URL + "/api/v2/rpc/private")
	if err != nil {
		t.Fatalf("GET private (false RPCAuthConfigured): %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("private status=%d want 401 when RPCRouter has no AuthFunc", resp.StatusCode)
	}
}

func TestWebAppStreamCustomSubjectUsesCanonicalRevocationKey(t *testing.T) {
	now := time.Now().UTC()
	store := auth.NewMemoryStore()
	mw := auth.NewMiddleware(auth.MiddlewareConfig{
		Store:             store,
		InsecureAllowHTTP: true,
	})

	alice, err := store.CreateUser(auth.User{
		Email:          "alice@acme.test",
		DisplayName:    "Alice",
		TenantID:       "acme",
		Provider:       "local",
		ProviderUserID: "alice-1",
		Role:           auth.RoleViewer,
		CreatedAt:      now,
		UpdatedAt:      now,
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	raw, err := auth.GenerateOpaqueToken(32)
	if err != nil {
		t.Fatalf("gen token: %v", err)
	}
	csrf, err := auth.GenerateOpaqueToken(16)
	if err != nil {
		t.Fatalf("gen csrf: %v", err)
	}
	if _, err := store.CreateSession(auth.Session{
		UserID:    alice.ID,
		TokenHash: auth.HashToken(raw),
		CSRFToken: csrf,
		CreatedAt: now,
		ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	cookie := &http.Cookie{Name: auth.DefaultSessionCookieName, Value: raw, Path: "/"}

	var gotFilterSubject string
	var gotCanonicalSubject string
	hub := push.NewHub(push.Config{
		Filter: func(p push.Principal, ev push.Event) bool {
			gotCanonicalSubject = p.Subject
			gotFilterSubject = p.Attrs["filter_subject"]
			return push.TenantRLSFilter(p, ev)
		},
		HeartbeatInterval: 10 * time.Second,
		RetryInterval:     time.Second,
	})
	defer hub.Close()

	mux := http.NewServeMux()
	MountWebApp(mux, WebAppConfig{
		AuthStore:              store,
		AuthMiddleware:         mw,
		PushHub:                hub,
		StreamPolicy:           StreamPolicyProtected,
		StreamFilterConfigured: true,
		SSEOptions: &push.SSEOptions{
			ExtractPrincipal: func(r *http.Request) (push.Principal, error) {
				p, _ := auth.PrincipalFromContext(r.Context())
				return push.Principal{
					Subject: "custom-alias-subject",
					Tenant:  p.TenantID,
				}, nil
			},
		},
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v2/stream", nil)
	req.AddCookie(cookie)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("stream status=%d want 200", resp.StatusCode)
	}
	eofCh := make(chan struct{})
	go func() {
		defer close(eofCh)
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
	}()

	hub.Publish(push.Event{Type: "ping", Tenant: "acme", Data: []byte(`{"ok":true}`)})

	// Logout must disconnect the stream even though ExtractPrincipal returned a custom subject.
	logoutReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/auth/logout", nil)
	logoutReq.AddCookie(cookie)
	logoutReq.Header.Set(auth.DefaultCSRFHeaderName, csrf)
	logoutResp, err := srv.Client().Do(logoutReq)
	if err != nil {
		t.Fatalf("logout: %v", err)
	}
	logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusOK {
		t.Fatalf("logout status=%d want 200", logoutResp.StatusCode)
	}
	select {
	case <-eofCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected custom-subject stream to disconnect on canonical session revocation")
	}

	if gotFilterSubject != "custom-alias-subject" {
		t.Fatalf("expected filter_subject=custom-alias-subject, got %q", gotFilterSubject)
	}
	if !strings.Contains(gotCanonicalSubject, alice.ID+":session:") {
		t.Fatalf("expected canonical subject containing %s:session:, got %q", alice.ID, gotCanonicalSubject)
	}
}

func TestWebAppStreamRevocationRaceBetweenAuthAndSubscribe(t *testing.T) {
	now := time.Now().UTC()
	store := auth.NewMemoryStore()
	mw := auth.NewMiddleware(auth.MiddlewareConfig{
		Store:             store,
		InsecureAllowHTTP: true,
	})
	hub := push.NewHub(push.Config{
		Filter:            push.TenantRLSFilter,
		HeartbeatInterval: 10 * time.Second,
		RetryInterval:     time.Second,
	})
	defer hub.Close()

	adminUser, err := store.CreateUser(auth.User{
		Email:          "admin@acme.test",
		DisplayName:    "Admin",
		TenantID:       "acme",
		Provider:       "local",
		ProviderUserID: "admin-1",
		Role:           auth.RoleAdmin,
		CreatedAt:      now,
		UpdatedAt:      now,
	})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	raw, err := auth.GenerateOpaqueToken(32)
	if err != nil {
		t.Fatalf("gen token: %v", err)
	}
	csrf, err := auth.GenerateOpaqueToken(16)
	if err != nil {
		t.Fatalf("gen csrf: %v", err)
	}
	if _, err := store.CreateSession(auth.Session{
		UserID:    adminUser.ID,
		TokenHash: auth.HashToken(raw),
		CSRFToken: csrf,
		CreatedAt: now,
		ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}
	cookie := &http.Cookie{Name: auth.DefaultSessionCookieName, Value: raw, Path: "/"}

	var srvURL string
	mux := http.NewServeMux()
	MountWebApp(mux, WebAppConfig{
		AuthStore:              store,
		AuthMiddleware:         mw,
		PushHub:                hub,
		StreamPolicy:           StreamPolicyProtected,
		StreamFilterConfigured: true,
		SSEOptions: &push.SSEOptions{
			ExtractPrincipal: func(r *http.Request) (push.Principal, error) {
				p, _ := auth.PrincipalFromContext(r.Context())
				// Simulate revocation occurring after auth succeeded and before subscribing.
				logoutReq, _ := http.NewRequest(http.MethodPost, srvURL+"/auth/logout", nil)
				logoutReq.AddCookie(cookie)
				logoutReq.Header.Set(auth.DefaultCSRFHeaderName, csrf)
				resp, err := http.DefaultClient.Do(logoutReq)
				if err != nil {
					return push.Principal{}, err
				}
				resp.Body.Close()
				return push.Principal{
					Subject: StreamSubjectForPrincipal(p),
					Tenant:  p.TenantID,
				}, nil
			},
		},
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v2/stream", nil)
	req.AddCookie(cookie)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("stream revoked between auth and subscribe status=%d want 401", resp.StatusCode)
	}
	if active := hub.Stats().ActiveSubscribers; active != 0 {
		t.Fatalf("expected 0 active subscribers after rejected race, got %d", active)
	}
}
