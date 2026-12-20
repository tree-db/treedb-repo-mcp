package mcpserver

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/autoreview"
	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

type githubQuotaProvider interface {
	GitHubQuotaGovernor() *autoreview.GitHubQuotaGovernor
}

type prGateParams struct {
	Action       string `json:"action"`
	Repo         string `json:"repo"`
	PR           int    `json:"pr"`
	AgentID      string `json:"agent_id"`
	SessionID    string `json:"session_id"`
	HasSessionID bool   `json:"-"`
	TTLSec       int64  `json:"ttl_sec"`
}

func decodePRGateParams(data []byte, out *prGateParams) error {
	*out = prGateParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "action":
			out.Action, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "pr", "number":
			var n int64
			n, err = jsoncodec.Int64(val, dt)
			if err == nil && (n <= 0 || n > math.MaxInt32) {
				return fmt.Errorf("invalid pr %d (must be in 1..%d)", n, math.MaxInt32)
			}
			out.PR = int(n)
		case "agent_id":
			out.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			out.SessionID, err = jsoncodec.String(val, dt, &scratch)
			out.HasSessionID = true
		case "ttl_sec":
			out.TTLSec, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}

func (s *Server) githubQuotaObserver() coord.GitHubQuotaObserver {
	if s == nil {
		return nil
	}
	if p, ok := s.dynCtrl.(githubQuotaProvider); ok && p != nil {
		if gov := p.GitHubQuotaGovernor(); gov != nil {
			return gov
		}
	}
	if p, ok := s.multiCtrl.(githubQuotaProvider); ok && p != nil {
		if gov := p.GitHubQuotaGovernor(); gov != nil {
			return gov
		}
	}
	if p, ok := s.ctrl.(githubQuotaProvider); ok && p != nil {
		if gov := p.GitHubQuotaGovernor(); gov != nil {
			return gov
		}
	}
	return nil
}

// SetPRGateWatcher injects a custom *coord.PRGateWatcher (primarily for tests
// or custom daemon wiring).
func (s *Server) SetPRGateWatcher(w *coord.PRGateWatcher) {
	if s == nil {
		return
	}
	s.prGateMu.Lock()
	s.prGate = w
	s.prGateMu.Unlock()
}

func (s *Server) activeCoordSafe() (*coord.Service, error) {
	if s == nil {
		return nil, fmt.Errorf("mcpserver: server is nil")
	}
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return s.activeCoord()
}

func (s *Server) resolvePRGateRepo(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || s == nil {
		return trimmed
	}
	if s.dynCtrl != nil {
		// Delegate canonical/alias precedence and ambiguity rejection to
		// MultiDaemon.CanonicalRepoName (locked) without reading mr.Aliases directly.
		canon := s.dynCtrl.CanonicalRepoName(trimmed)
		for _, mr := range s.dynCtrl.Repos() {
			if mr == nil || !strings.EqualFold(mr.Name, canon) {
				continue
			}
			if gh := strings.TrimSpace(mr.ActiveConfig().GitHubRepo); gh != "" {
				return gh
			}
			return mr.Name
		}
		return canon
	}
	if _, entry := canonicalRepoFromEntries(s.loadStaticRepoEntries(), trimmed); entry != nil {
		if gh := strings.TrimSpace(entry.GitHubRepo); gh != "" {
			return gh
		}
		if entry.Name != "" {
			return entry.Name
		}
	}
	return trimmed
}

// prGateWatcherLocked returns the server's active *coord.PRGateWatcher while
// the caller already holds s.runtimeMu.RLock() (e.g. inside dispatchTool),
// avoiding recursive runtimeMu.RLock() acquisition that deadlocks against SwapStore.
func (s *Server) prGateWatcherLocked() (*coord.PRGateWatcher, error) {
	if s == nil {
		return nil, fmt.Errorf("mcpserver: server is nil")
	}
	s.prGateMu.Lock()
	if s.prGate != nil {
		w := s.prGate
		s.prGateMu.Unlock()
		return w, nil
	}
	s.prGateMu.Unlock()

	coordSvc, err := s.activeCoord()
	if err != nil {
		return nil, err
	}
	cfg := coord.PRGateConfig{
		QuotaObserver: s.githubQuotaObserver(),
		CoordProvider: s.activeCoordSafe,
	}
	s.prGateMu.Lock()
	defer s.prGateMu.Unlock()
	if s.prGate == nil {
		s.prGate = coord.NewPRGateWatcher(coordSvc, cfg)
	}
	return s.prGate, nil
}

// PRGateWatcher returns the server's active *coord.PRGateWatcher, lazily
// initializing it against activeCoord and any shared GitHubQuotaGovernor.
func (s *Server) PRGateWatcher() (*coord.PRGateWatcher, error) {
	if s == nil {
		return nil, fmt.Errorf("mcpserver: server is nil")
	}
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	return s.prGateWatcherLocked()
}

// StartPRGatePoller configures and runs the coalesced batched-GraphQL PR-gate
// background poller against this server's active coord.Service until ctx is
// cancelled. Returns a wait function that blocks until the poller exits.
func (s *Server) StartPRGatePoller(ctx context.Context, cfg coord.PRGateConfig) func() {
	if s == nil {
		return func() {}
	}
	if cfg.QuotaObserver == nil {
		cfg.QuotaObserver = s.githubQuotaObserver()
	}
	if cfg.CoordProvider == nil {
		cfg.CoordProvider = s.activeCoordSafe
	}
	s.prGateMu.Lock()
	if s.prGate == nil {
		// Initialize independently of immediate coord availability so the poller,
		// quota governor, and TokenFn stay active across transient startup failures.
		s.prGate = coord.NewPRGateWatcher(nil, cfg)
	} else {
		s.prGate.Configure(cfg)
	}
	w := s.prGate
	s.prGateMu.Unlock()
	return w.Start(ctx)
}

func (s *Server) handlePRGateTool(ctx context.Context, args []byte) toolCallResult {
	var params prGateParams
	if err := decodePRGateParams(args, &params); err != nil {
		return errToolResult("invalid arguments for pr_gate: " + err.Error())
	}
	// dispatchTool already holds s.runtimeMu.RLock(); call the locked helpers
	// directly so a concurrent SwapStore waiting for Lock() can never deadlock.
	w, err := s.prGateWatcherLocked()
	if err != nil {
		return errToolResult(err.Error())
	}
	coordSvc, _ := s.activeCoord()
	meta := agentMetaFromContext(ctx)
	repo := strings.TrimSpace(params.Repo)
	if repo != "" {
		repo = s.resolvePRGateRepo(repo)
	}
	aid := strings.TrimSpace(params.AgentID)
	if aid == "" {
		aid = meta.AgentID
	}
	if aid == "" {
		if mcpSess := mcpSessionIDFromContext(ctx); mcpSess != "" {
			aid = strings.TrimSpace(s.lookupSessionAgent(mcpSess).AgentID)
		}
	}
	action := strings.ToLower(strings.TrimSpace(params.Action))
	if action == "" {
		action = "status"
	}
	sid, fromTransport := s.resolveEffectiveSessionIDSource(ctx, params.SessionID)
	// Respect explicit session_id: "" on both watch and unwatch so callers
	// target a sessionless watch consistently even after a canonical session is
	// bound. Otherwise strip only implicit ephemeral mcp_ transport session IDs.
	if (action == "watch" || action == "unwatch") && params.HasSessionID && strings.TrimSpace(params.SessionID) == "" {
		sid = ""
		fromTransport = false
	} else if fromTransport && strings.HasPrefix(strings.ToLower(sid), "mcp_") {
		sid = ""
	}

	switch action {
	case "watch":
		if (coordSvc != nil && coordSvc.ReadOnly()) || (coordSvc == nil && s.activeStore() != nil && s.activeStore().ReadOnly()) {
			return errToolResult("pr_gate watch requires daemon mode with a writable store (read-only stdio servers do not run the PR-gate poller or persist notifications)")
		}
		res, err := w.Watch(ctx, coord.PRGateWatchInput{
			Repo:      repo,
			PR:        params.PR,
			AgentID:   aid,
			SessionID: sid,
			TTLSec:    params.TTLSec,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		out := jsonToolResult(res)
		if coordSvc != nil {
			appendPRGateWatcherOfflineNudgeIfNeeded(&out, coordSvc, s.resolveRequestHarness(ctx, aid), aid, sid, repo, res.WatchAfterID, !fromTransport)
		}
		return out
	case "status":
		res, err := w.Status(repo, params.PR)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)
	case "unwatch":
		res, err := w.Unwatch(ctx, coord.PRGateUnwatchInput{
			Repo:      repo,
			PR:        params.PR,
			AgentID:   aid,
			SessionID: sid,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)
	case "list":
		res := w.List(strings.TrimSpace(params.AgentID))
		return jsonToolResult(res)
	default:
		return errToolResult(fmt.Sprintf("unknown pr_gate action %q (want watch, status, unwatch, or list)", params.Action))
	}
}
