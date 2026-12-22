package dashboard

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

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

	if cfg.AuthStore != nil && mw != nil {
		adminAPI := auth.NewAdminAPI(cfg.AuthStore, mw)
		adminAPI.RegisterRoutes(mux)
	}

	pushEnabled := false
	if cfg.PushHub != nil {
		if streamHandler, ok := buildStreamHandler(cfg, mw); ok {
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

func buildStreamHandler(cfg WebAppConfig, mw *auth.Middleware) (http.Handler, bool) {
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
					Subject: p.UserID,
					Tenant:  p.TenantID,
					Roles:   []string{string(p.Role)},
					Attrs: map[string]string{
						"email": p.Email,
						"role":  string(p.Role),
					},
				}, nil
			}
		}
		streamHandler := http.Handler(push.NewSSEHandler(cfg.PushHub, opts))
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

	// No AuthFunc declared on RPCRouter: preserve anonymous access only for
	// explicitly public routes, and guard non-public routes with AuthMiddleware
	// when available (otherwise fail closed and omit non-public routes).
	guardedMux := http.NewServeMux()
	var mounted []rpc.RouteMeta
	for _, r := range allRoutes {
		pattern := r.Method + " " + r.Path
		if r.Public {
			guardedMux.Handle(pattern, cfg.RPCRouter)
			mounted = append(mounted, r)
		} else if mw != nil {
			guardedMux.Handle(pattern, mw.Authenticate(cfg.RPCRouter))
			mounted = append(mounted, r)
		}
	}
	if mw != nil {
		guardedMux.Handle("/", mw.Authenticate(cfg.RPCRouter))
		return guardedMux, mounted, true
	}
	if len(mounted) == 0 {
		return nil, nil, false
	}
	return guardedMux, mounted, true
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
