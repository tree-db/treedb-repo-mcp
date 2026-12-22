package dashboard

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/webapp/auth"
	"github.com/tree-db/treedb-repo-mcp/internal/webapp/push"
	"github.com/tree-db/treedb-repo-mcp/internal/webapp/rpc"
)

const (
	// DefaultWebAppVersion is reported by GET /api/v2/meta when WebAppConfig.Version is empty.
	DefaultWebAppVersion = "v1"
	// WebAppCoreAssetPrefix is the HTTP prefix serving embedded internal/dashboard/app/core/ files.
	WebAppCoreAssetPrefix = "/dashboard/app/core/"
)

var coreAppAssetFiles = []string{
	"tokens.css",
	"auth.js",
	"rpc.js",
	"push.js",
	"shell.js",
}

// StreamPolicy declares the explicit authorization policy for /api/v2/stream.
type StreamPolicy string

const (
	// StreamPolicyUnset leaves /api/v2/stream unmounted (fail closed).
	StreamPolicyUnset StreamPolicy = ""
	// StreamPolicyPublic explicitly allows unauthenticated public access to /api/v2/stream.
	StreamPolicyPublic StreamPolicy = "public"
	// StreamPolicyProtected requires authentication middleware or principal extraction
	// and an event authorization filter on PushHub.
	StreamPolicyProtected StreamPolicy = "protected"
)

// WebAppConfig configures the optional internal/webapp integration bridge.
// Every field is optional; when nil, existing single-user/loopback dashboard
// behavior is preserved unchanged.
type WebAppConfig struct {
	AuthStore              auth.Store
	AuthMiddleware         *auth.Middleware
	PushHub                *push.Hub
	RPCRouter              *rpc.Router
	LoginProviders         []auth.LoginProvider
	LoginURL               string
	Version                string
	SSEOptions             *push.SSEOptions
	StreamPolicy           StreamPolicy
	StreamFilterConfigured bool
	RPCAuthConfigured      bool
}

// WebAppRouteSummary describes a single typed RPC route exposed via /api/v2/meta.
type WebAppRouteSummary struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Name   string `json:"name"`
	Public bool   `json:"public"`
	Scope  string `json:"scope,omitempty"`
}

// WebAppMeta describes the active webapp bridge configuration served at GET /api/v2/meta.
type WebAppMeta struct {
	Version        string               `json:"version"`
	AuthEnabled    bool                 `json:"auth_enabled"`
	PushEnabled    bool                 `json:"push_enabled"`
	RPCEnabled     bool                 `json:"rpc_enabled"`
	LoginURL       string               `json:"login_url,omitempty"`
	LoginProviders []string             `json:"login_providers,omitempty"`
	RPCRoutes      []WebAppRouteSummary `json:"rpc_routes,omitempty"`
	CoreAssets     []string             `json:"core_assets"`
}

// CoreAppAssetPaths returns the served HTTP paths for the embedded app/core shell assets.
func CoreAppAssetPaths() []string {
	out := make([]string, len(coreAppAssetFiles))
	for i, name := range coreAppAssetFiles {
		out[i] = WebAppCoreAssetPrefix + name
	}
	return out
}

// VerifyCoreAppAssets confirms all required internal/dashboard/app/core/ assets
// are embedded and readable under app/core/.
func VerifyCoreAppAssets() error {
	for _, name := range coreAppAssetFiles {
		data, err := appFiles.ReadFile("app/core/" + name)
		if err != nil {
			return fmt.Errorf("dashboard: missing embedded core asset %q: %w", name, err)
		}
		if len(data) == 0 {
			return fmt.Errorf("dashboard: embedded core asset %q is empty", name)
		}
	}
	return nil
}

// SetWebAppConfig mounts the optional internal/webapp bridge onto h.
// Calling it with an all-nil WebAppConfig disables the bridge and preserves
// legacy single-user/loopback dashboard behavior.
func (h *Handler) SetWebAppConfig(cfg WebAppConfig) {
	if h == nil {
		return
	}
	if !cfg.hasAnyComponent() {
		h.webAppMux.Store(nil)
		return
	}
	mux := http.NewServeMux()
	MountWebApp(mux, cfg)
	h.webAppMux.Store(mux)
}

func (c WebAppConfig) hasAnyComponent() bool {
	return c.AuthStore != nil || c.AuthMiddleware != nil || c.PushHub != nil || c.RPCRouter != nil || len(c.LoginProviders) > 0
}

func isWebAppPath(p string) bool {
	return p == "/auth" ||
		strings.HasPrefix(p, "/auth/") ||
		p == "/admin" ||
		strings.HasPrefix(p, "/admin/") ||
		p == "/api/v2/stream" ||
		p == "/api/v2/meta" ||
		p == "/api/v2/rpc" ||
		strings.HasPrefix(p, "/api/v2/rpc/")
}

// StreamSubjectForPrincipal returns a deterministic PushHub subject key for p
// that distinguishes individual API tokens and sessions when present.
func StreamSubjectForPrincipal(p auth.Principal) string {
	userID := strings.TrimSpace(p.UserID)
	if tokID := strings.TrimSpace(p.TokenID); tokID != "" {
		if userID != "" {
			return userID + ":token:" + tokID
		}
		return "token:" + tokID
	}
	if sessID := strings.TrimSpace(p.SessionID); sessID != "" {
		if userID != "" {
			return userID + ":session:" + sessID
		}
		return "session:" + sessID
	}
	return userID
}

type streamSubjectRegistry struct {
	mu     sync.Mutex
	byUser map[string]map[string]int
}

func newStreamSubjectRegistry() *streamSubjectRegistry {
	return &streamSubjectRegistry{
		byUser: make(map[string]map[string]int),
	}
}

func (r *streamSubjectRegistry) add(userID, subject string) {
	if r == nil || userID == "" || subject == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.byUser[userID]
	if m == nil {
		m = make(map[string]int, 1)
		r.byUser[userID] = m
	}
	m[subject]++
}

func (r *streamSubjectRegistry) remove(userID, subject string) {
	if r == nil || userID == "" || subject == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.byUser[userID]
	if m == nil {
		return
	}
	if count := m[subject] - 1; count <= 0 {
		delete(m, subject)
		if len(m) == 0 {
			delete(r.byUser, userID)
		}
	} else {
		m[subject] = count
	}
}

func (r *streamSubjectRegistry) disconnectUser(hub *push.Hub, userID string) int {
	if hub == nil {
		return 0
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return 0
	}
	var subjects []string
	if r != nil {
		r.mu.Lock()
		for subj := range r.byUser[userID] {
			subjects = append(subjects, subj)
		}
		r.mu.Unlock()
	}
	total := hub.DisconnectSubject(userID)
	for _, subj := range subjects {
		if subj != userID {
			total += hub.DisconnectSubject(subj)
		}
	}
	return total
}

type revokingAuthStore struct {
	auth.Store
	hub      *push.Hub
	registry *streamSubjectRegistry
}

// WrapStoreWithStreamRevocation wraps store so session/token/grant revocations
// and user role/disabled updates disconnect matching open streams on hub.
func WrapStoreWithStreamRevocation(store auth.Store, hub *push.Hub) auth.Store {
	if store == nil || hub == nil {
		return store
	}
	return &revokingAuthStore{Store: store, hub: hub}
}

func (s *revokingAuthStore) RevokeSession(id string, now time.Time) error {
	var userID string
	if sess, err := s.Store.GetSession(id); err == nil {
		userID = sess.UserID
	}
	if err := s.Store.RevokeSession(id, now); err != nil {
		return err
	}
	s.disconnectSession(userID, id)
	return nil
}

func (s *revokingAuthStore) RevokeUserSessions(userID string, now time.Time) error {
	if err := s.Store.RevokeUserSessions(userID, now); err != nil {
		return err
	}
	s.registry.disconnectUser(s.hub, userID)
	return nil
}

func (s *revokingAuthStore) RevokeAPIToken(id string, now time.Time) error {
	var userID string
	if tok, err := s.Store.GetAPIToken(id); err == nil {
		userID = tok.UserID
	}
	if err := s.Store.RevokeAPIToken(id, now); err != nil {
		return err
	}
	s.disconnectToken(userID, id)
	return nil
}

func (s *revokingAuthStore) SetUserDisabled(id string, disabled bool) (auth.User, error) {
	u, err := s.Store.SetUserDisabled(id, disabled)
	if err != nil {
		return u, err
	}
	if disabled {
		s.registry.disconnectUser(s.hub, id)
	}
	return u, nil
}

func (s *revokingAuthStore) UpdateUserRole(id string, role auth.Role) (auth.User, error) {
	u, err := s.Store.UpdateUserRole(id, role)
	if err != nil {
		return u, err
	}
	s.registry.disconnectUser(s.hub, id)
	return u, nil
}

func (s *revokingAuthStore) CreateGrant(g auth.ACLGrant) (auth.ACLGrant, error) {
	created, err := s.Store.CreateGrant(g)
	if err != nil {
		return created, err
	}
	s.registry.disconnectUser(s.hub, created.UserID)
	return created, nil
}

func (s *revokingAuthStore) RevokeGrant(id string) error {
	var userID string
	if g, err := s.Store.GetGrant(id); err == nil {
		userID = g.UserID
	}
	if err := s.Store.RevokeGrant(id); err != nil {
		return err
	}
	s.registry.disconnectUser(s.hub, userID)
	return nil
}

func (s *revokingAuthStore) disconnectSession(userID, sessionID string) {
	if s.hub == nil {
		return
	}
	userID = strings.TrimSpace(userID)
	sessionID = strings.TrimSpace(sessionID)
	if sessionID != "" {
		if userID != "" {
			s.hub.DisconnectSubject(userID + ":session:" + sessionID)
		}
		s.hub.DisconnectSubject("session:" + sessionID)
	}
}

func (s *revokingAuthStore) disconnectToken(userID, tokenID string) {
	if s.hub == nil {
		return
	}
	userID = strings.TrimSpace(userID)
	tokenID = strings.TrimSpace(tokenID)
	if tokenID != "" {
		if userID != "" {
			s.hub.DisconnectSubject(userID + ":token:" + tokenID)
		}
		s.hub.DisconnectSubject("token:" + tokenID)
	}
}

// MountWebApp registers the configured internal/webapp handlers onto mux:
//   - /auth/* and /admin/* from internal/webapp/auth when AuthStore is configured
//   - /api/v2/stream (RLS-filtered SSE) from internal/webapp/push when PushHub is configured
//   - /api/v2/rpc/* (typed RPC router with uniform error envelope) when RPCRouter is configured
//   - GET /api/v2/meta exposing registered routes, providers, core asset paths, and version
//
// When cfg has no components set, MountWebApp is a no-op so legacy routes remain unaffected.
func MountWebApp(mux *http.ServeMux, cfg WebAppConfig) {
	if mux == nil || !cfg.hasAnyComponent() {
		return
	}

	mw := cfg.AuthMiddleware
	if mw == nil && cfg.AuthStore != nil {
		mw = auth.NewMiddleware(auth.MiddlewareConfig{Store: cfg.AuthStore})
	}

	var registry *streamSubjectRegistry
	if cfg.PushHub != nil {
		registry = newStreamSubjectRegistry()
	}

	if cfg.AuthStore != nil && mw != nil {
		adminStore := cfg.AuthStore
		if cfg.PushHub != nil {
			adminStore = &revokingAuthStore{
				Store:    cfg.AuthStore,
				hub:      cfg.PushHub,
				registry: registry,
			}
		}
		adminAPI := auth.NewAdminAPI(adminStore, mw)
		adminAPI.RegisterRoutes(mux)
	}

	pushEnabled := false
	if cfg.PushHub != nil {
		if streamHandler, ok := buildStreamHandler(cfg, mw, registry); ok {
			mux.Handle("/api/v2/stream", streamHandler)
			pushEnabled = true
		}
	}

	var mountedRoutes []rpc.RouteMeta
	rpcEnabled := false
	if cfg.RPCRouter != nil {
		if rpcHandler, routes, ok := buildRPCHandler(cfg, mw); ok {
			mux.Handle("/api/v2/rpc/", http.StripPrefix("/api/v2/rpc", rpcHandler))
			mountedRoutes = routes
			rpcEnabled = true
		}
	}

	meta := buildWebAppMeta(cfg, mw, pushEnabled, rpcEnabled, mountedRoutes)
	mux.HandleFunc("GET /api/v2/meta", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = jsoncodec.NewEncoder(w).Encode(meta)
	})
}

func buildStreamHandler(cfg WebAppConfig, mw *auth.Middleware, registry *streamSubjectRegistry) (http.Handler, bool) {
	var opts push.SSEOptions
	if cfg.SSEOptions != nil {
		opts = *cfg.SSEOptions
	}

	switch cfg.StreamPolicy {
	case StreamPolicyPublic:
		return push.NewSSEHandler(cfg.PushHub, opts), true
	case StreamPolicyProtected:
		if !cfg.StreamFilterConfigured {
			return nil, false
		}
		if opts.ExtractPrincipal == nil && mw == nil {
			return nil, false
		}
		if opts.ExtractPrincipal == nil && mw != nil {
			opts.ExtractPrincipal = func(r *http.Request) (push.Principal, error) {
				p, ok := auth.PrincipalFromContext(r.Context())
				if !ok {
					return push.Principal{}, errors.New("unauthorized")
				}
				return push.Principal{
					Subject: StreamSubjectForPrincipal(p),
					Tenant:  p.TenantID,
					Roles:   []string{string(p.Role)},
					Attrs: map[string]string{
						"email":      p.Email,
						"role":       string(p.Role),
						"user_id":    p.UserID,
						"session_id": p.SessionID,
						"token_id":   p.TokenID,
					},
				}, nil
			}
		} else if opts.ExtractPrincipal != nil && registry != nil {
			inner := opts.ExtractPrincipal
			opts.ExtractPrincipal = func(r *http.Request) (push.Principal, error) {
				pp, err := inner(r)
				if err != nil {
					return pp, err
				}
				if p, ok := auth.PrincipalFromContext(r.Context()); ok && pp.Subject == "" {
					pp.Subject = StreamSubjectForPrincipal(p)
				}
				return pp, nil
			}
		}
		sseHandler := push.NewSSEHandler(cfg.PushHub, opts)
		streamHandler := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if p, ok := auth.PrincipalFromContext(r.Context()); ok && registry != nil {
				subj := StreamSubjectForPrincipal(p)
				registry.add(p.UserID, subj)
				defer registry.remove(p.UserID, subj)
			}
			sseHandler.ServeHTTP(w, r)
		}))
		if mw != nil {
			streamHandler = mw.Authenticate(streamHandler)
		}
		return streamHandler, true
	default:
		// Fail closed when no explicit public or protected stream policy is set.
		return nil, false
	}
}

func buildRPCHandler(cfg WebAppConfig, mw *auth.Middleware) (http.Handler, []rpc.RouteMeta, bool) {
	allRoutes := cfg.RPCRouter.Routes()
	hasNonPublic := false
	for _, r := range allRoutes {
		if !r.Public {
			hasNonPublic = true
			break
		}
	}

	if !hasNonPublic || cfg.RPCAuthConfigured {
		return cfg.RPCRouter, allRoutes, true
	}

	// No AuthFunc declared on RPCRouter: register EVERY route pattern from
	// RPCRouter in the policy dispatch mux so an overlapping public wildcard
	// can never shadow a more specific non-public route and forward it to
	// RPCRouter unauthenticated. Non-public routes without AuthMiddleware fail
	// closed with 404.
	policyMux := http.NewServeMux()
	var mounted []rpc.RouteMeta
	for _, r := range allRoutes {
		pattern := r.Method + " " + r.Path
		switch {
		case r.Public:
			policyMux.Handle(pattern, cfg.RPCRouter)
			mounted = append(mounted, r)
		case mw != nil:
			policyMux.Handle(pattern, mw.Authenticate(cfg.RPCRouter))
			mounted = append(mounted, r)
		default:
			policyMux.Handle(pattern, http.NotFoundHandler())
		}
	}
	if mw != nil {
		policyMux.Handle("/", mw.Authenticate(cfg.RPCRouter))
		return policyMux, mounted, true
	}
	if len(mounted) == 0 {
		return nil, nil, false
	}
	policyMux.Handle("/", http.NotFoundHandler())
	return policyMux, mounted, true
}

func buildWebAppMeta(cfg WebAppConfig, mw *auth.Middleware, pushEnabled, rpcEnabled bool, mountedRoutes []rpc.RouteMeta) WebAppMeta {
	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = DefaultWebAppVersion
	}
	loginURL := strings.TrimSpace(cfg.LoginURL)
	var providers []string
	if loginURL != "" {
		for _, p := range cfg.LoginProviders {
			if p != nil && strings.TrimSpace(p.Name()) != "" {
				providers = append(providers, strings.TrimSpace(p.Name()))
			}
		}
	}
	var routes []WebAppRouteSummary
	if rpcEnabled {
		for _, r := range mountedRoutes {
			routes = append(routes, WebAppRouteSummary{
				Method: r.Method,
				Path:   r.Path,
				Name:   r.Name,
				Public: r.Public,
				Scope:  r.Scope,
			})
		}
	}
	return WebAppMeta{
		Version:        version,
		AuthEnabled:    cfg.AuthStore != nil && mw != nil,
		PushEnabled:    pushEnabled,
		RPCEnabled:     rpcEnabled,
		LoginURL:       loginURL,
		LoginProviders: providers,
		RPCRoutes:      routes,
		CoreAssets:     CoreAppAssetPaths(),
	}
}
