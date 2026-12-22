package dashboard

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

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

// WebAppConfig configures the optional internal/webapp integration bridge.
// Every field is optional; when nil, existing single-user/loopback dashboard
// behavior is preserved unchanged.
type WebAppConfig struct {
	AuthStore      auth.Store
	AuthMiddleware *auth.Middleware
	PushHub        *push.Hub
	RPCRouter      *rpc.Router
	LoginProviders []auth.LoginProvider
	Version        string
	SSEOptions     *push.SSEOptions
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

	if cfg.PushHub != nil {
		var opts push.SSEOptions
		if cfg.SSEOptions != nil {
			opts = *cfg.SSEOptions
		}
		var streamHandler http.Handler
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
			streamHandler = mw.Authenticate(push.NewSSEHandler(cfg.PushHub, opts))
		} else {
			streamHandler = push.NewSSEHandler(cfg.PushHub, opts)
		}
		mux.Handle("/api/v2/stream", streamHandler)
	}

	if cfg.RPCRouter != nil {
		mux.Handle("/api/v2/rpc/", http.StripPrefix("/api/v2/rpc", cfg.RPCRouter))
	}

	meta := buildWebAppMeta(cfg, mw)
	mux.HandleFunc("GET /api/v2/meta", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(meta)
	})
}

func buildWebAppMeta(cfg WebAppConfig, mw *auth.Middleware) WebAppMeta {
	version := strings.TrimSpace(cfg.Version)
	if version == "" {
		version = DefaultWebAppVersion
	}
	var providers []string
	for _, p := range cfg.LoginProviders {
		if p != nil && strings.TrimSpace(p.Name()) != "" {
			providers = append(providers, strings.TrimSpace(p.Name()))
		}
	}
	var routes []WebAppRouteSummary
	if cfg.RPCRouter != nil {
		for _, r := range cfg.RPCRouter.Routes() {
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
		PushEnabled:    cfg.PushHub != nil,
		RPCEnabled:     cfg.RPCRouter != nil,
		LoginProviders: providers,
		RPCRoutes:      routes,
		CoreAssets:     CoreAppAssetPaths(),
	}
}
