package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	maxGitHubRefreshTimeout  = 20 * time.Second
	maxGitHubRefreshCacheCap = 256
	fallbackCacheReadTimeout = 2 * time.Second
)

type ghRefreshCall struct {
	done    chan struct{}
	err     error
	waiters atomic.Int64
}

type githubSyncAllowedProvider interface {
	GitHubSyncAllowed() bool
}

func githubSyncDisabledNote(t RepoTarget) (string, bool) {
	p, ok := t.Ctrl.(githubSyncAllowedProvider)
	if !ok || p.GitHubSyncAllowed() {
		return "", false
	}
	if t.Store != nil && t.Store.Config().DisableGitHub {
		return "github polling/indexing is disabled (disable_github = true)", true
	}
	return "github polling/indexing is disabled", true
}

func decodeListGitHubOpenMeta(data []byte, sel *repoSelector, maxAgeSec *int64) error {
	*sel = repoSelector{}
	*maxAgeSec = 0
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "repo":
			sel.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "repos":
			sel.Repos, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "max_age_sec":
			*maxAgeSec, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}

func canonicalGHRefreshKey(name string) string {
	k := strings.ToLower(strings.TrimSpace(name))
	if k == "" {
		return "__default__"
	}
	return k
}

// isGitHubSyncStale compares cache age against maxAgeSec using integer seconds
// (avoiding int64 -> time.Duration overflow when maxAgeSec is very large).
func isGitHubSyncStale(rec store.SyncStateRecord, ok bool, stErr error, now time.Time, maxAgeSec int64) bool {
	if stErr != nil || !ok || rec.SyncedAt.IsZero() {
		return true
	}
	ageSec := int64(now.Sub(rec.SyncedAt) / time.Second)
	if ageSec < 0 {
		ageSec = 0
	}
	return ageSec > maxAgeSec
}

func (s *Server) inflightGitHubRefreshWaiters(repoName string) int64 {
	key := canonicalGHRefreshKey(repoName)
	s.ghRefreshMu.Lock()
	call := s.ghRefreshInflight[key]
	s.ghRefreshMu.Unlock()
	if call == nil {
		return 0
	}
	return call.waiters.Load()
}

// runSingleFlightGitHubRefresh coalesces concurrent stale-cache GitHub refreshes
// for the same canonical repository into at most 1 TriggerSync(syncCtx, false, true, false)
// call. Must NEVER be called while holding s.runtimeMu.
//
// The underlying TriggerSync runs in a dedicated owner goroutine that holds the
// ghRefreshInflight[key] entry until TriggerSync completes (bounded by a 20s
// timeout independent of an individual caller's cancel), while BOTH the leader
// caller and joined waiters select on <-call.done vs <-waitCtx.Done() (bounded
// by min(caller ctx deadline, 20s)). Thus even if TriggerSync blocks on an
// internal syncMu, callers time out promptly and fail open to cached TreeDB
// items without launching duplicate concurrent syncs.
func (s *Server) runSingleFlightGitHubRefresh(ctx context.Context, repoName string, checkedAt time.Time, ctrl SyncController) error {
	if ctrl == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	key := canonicalGHRefreshKey(repoName)

	waitCtx, waitCancel := context.WithTimeout(ctx, maxGitHubRefreshTimeout)
	defer waitCancel()

	s.ghRefreshMu.Lock()
	if s.ghRefreshInflight == nil {
		s.ghRefreshInflight = make(map[string]*ghRefreshCall)
	}
	call, joined := s.ghRefreshInflight[key]
	if joined {
		call.waiters.Add(1)
		s.ghRefreshMu.Unlock()
	} else {
		if lastOK, ok := s.ghRefreshLastOK[key]; ok && !lastOK.Before(checkedAt) {
			// Another concurrent caller completed a refresh after this caller checked
			// staleness, so we can reuse that fresh state without polling GitHub again.
			s.ghRefreshMu.Unlock()
			return nil
		}
		call = &ghRefreshCall{done: make(chan struct{})}
		s.ghRefreshInflight[key] = call
		s.ghRefreshMu.Unlock()

		// Launch the single-flight owner goroutine completely outside runtimeMu & ghRefreshMu.
		// Use context.WithoutCancel(ctx) with the 20s upper bound so one caller's short deadline
		// or cancel does not abort a shared refresh needed by other waiters.
		ownerBaseCtx := context.WithoutCancel(ctx)
		go func(c *ghRefreshCall) {
			syncCtx, syncCancel := context.WithTimeout(ownerBaseCtx, maxGitHubRefreshTimeout)
			defer syncCancel()

			var syncErr error
			defer func() {
				if r := recover(); r != nil {
					syncErr = fmt.Errorf("github refresh panic: %v", r)
				}
				c.err = syncErr
				s.ghRefreshMu.Lock()
				if syncErr == nil {
					if s.ghRefreshLastOK == nil {
						s.ghRefreshLastOK = make(map[string]time.Time)
					}
					if len(s.ghRefreshLastOK) >= maxGitHubRefreshCacheCap {
						var oldestKey string
						var oldestTime time.Time
						for k, ts := range s.ghRefreshLastOK {
							if oldestKey == "" || ts.Before(oldestTime) {
								oldestKey = k
								oldestTime = ts
							}
						}
						if oldestKey != "" {
							delete(s.ghRefreshLastOK, oldestKey)
						}
					}
					s.ghRefreshLastOK[key] = time.Now()
				}
				delete(s.ghRefreshInflight, key)
				s.ghRefreshMu.Unlock()
				close(c.done)
			}()
			_, syncErr = ctrl.TriggerSync(syncCtx, false, true, false)
		}(call)
	}

	select {
	case <-call.done:
		return call.err
	case <-waitCtx.Done():
		return waitCtx.Err()
	}
}

// handleListGitHubOpen executes list_github_open without holding s.runtimeMu.RLock()
// across TriggerSync (preventing AB-BA deadlocks with Server.SwapStore).
func (s *Server) handleListGitHubOpen(ctx context.Context, args jsoncodec.RawMessage) toolCallResult {
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()

	var sel repoSelector
	var maxAgeSec int64
	if err := decodeListGitHubOpenMeta(args, &sel, &maxAgeSec); err != nil {
		return errToolResult("invalid arguments for list_github_open: " + err.Error())
	}
	var opts search.GitHubOpenOptions
	if err := search.DecodeGitHubOpenOptions(args, &opts); err != nil {
		return errToolResult("invalid arguments for list_github_open: " + err.Error())
	}
	if err := search.ValidateGitHubOpenOptions(opts); err != nil {
		return errToolResult(err.Error())
	}

	type staleTarget struct {
		name string
		ctrl SyncController
	}

	// Step 1: Briefly hold runtimeMu.RLock() to resolve targets and inspect staleness.
	checkedAt := time.Now()
	s.runtimeMu.RLock()
	initialTargets, err := s.resolveSearchTargets(sel)
	if err != nil {
		s.runtimeMu.RUnlock()
		return errToolResult(err.Error())
	}
	multiTarget := len(initialTargets) > 1
	var staleTargets []staleTarget
	var refreshNotes []string
	notedRepos := make(map[string]struct{})
	for _, t := range initialTargets {
		if note, disabled := githubSyncDisabledNote(t); disabled {
			if multiTarget && t.Name != "" {
				note = fmt.Sprintf("[%s] %s", t.Name, note)
			}
			refreshNotes = append(refreshNotes, note)
			notedRepos[canonicalGHRefreshKey(t.Name)] = struct{}{}
		}
	}
	if maxAgeSec > 0 {
		for _, t := range initialTargets {
			if t.Store == nil {
				continue
			}
			if _, disabled := notedRepos[canonicalGHRefreshKey(t.Name)]; disabled {
				continue
			}
			rec, ok, stErr := t.Store.GetSyncState("github")
			if !isGitHubSyncStale(rec, ok, stErr, checkedAt, maxAgeSec) {
				continue
			}
			if t.Ctrl == nil {
				note := "stale cache served: refresh unavailable (no sync controller)"
				if multiTarget && t.Name != "" {
					note = fmt.Sprintf("[%s] %s", t.Name, note)
				}
				refreshNotes = append(refreshNotes, note)
				notedRepos[canonicalGHRefreshKey(t.Name)] = struct{}{}
				continue
			}
			staleTargets = append(staleTargets, staleTarget{
				name: t.Name,
				ctrl: t.Ctrl,
			})
		}
	}
	// Fast path: no refresh needed — run ListGitHubOpen directly under the current RLock.
	if len(staleTargets) == 0 {
		res, qErr := s.runFanOutGitHubOpen(ctx, initialTargets, opts, false, refreshNotes, start)
		s.runtimeMu.RUnlock()
		if qErr != nil {
			return errToolResult(qErr.Error())
		}
		return jsonToolResult(res)
	}
	s.runtimeMu.RUnlock()

	// Step 2: Execute per-repo single-flight refreshes OUTSIDE runtimeMu.RLock().
	type refreshOutcome struct {
		name string
		err  error
	}
	outcomes := make([]refreshOutcome, len(staleTargets))
	if len(staleTargets) == 1 {
		outcomes[0] = refreshOutcome{
			name: staleTargets[0].name,
			err:  s.runSingleFlightGitHubRefresh(ctx, staleTargets[0].name, checkedAt, staleTargets[0].ctrl),
		}
	} else {
		var wg sync.WaitGroup
		for i, st := range staleTargets {
			wg.Add(1)
			go func(idx int, tgt staleTarget) {
				defer wg.Done()
				outcomes[idx] = refreshOutcome{
					name: tgt.name,
					err:  s.runSingleFlightGitHubRefresh(ctx, tgt.name, checkedAt, tgt.ctrl),
				}
			}(i, st)
		}
		wg.Wait()
	}

	refreshedAny := false
	for _, o := range outcomes {
		if o.err != nil {
			if multiTarget && o.name != "" {
				refreshNotes = append(refreshNotes, fmt.Sprintf("[%s] stale cache served: github refresh failed: %v", o.name, o.err))
			} else {
				refreshNotes = append(refreshNotes, fmt.Sprintf("stale cache served: github refresh failed: %v", o.err))
			}
			notedRepos[canonicalGHRefreshKey(o.name)] = struct{}{}
		} else {
			refreshedAny = true
		}
	}

	// If caller ctx expired while waiting on a blocked/slow refresh, fail open
	// cleanly with a short bounded local-read context so cached TreeDB items
	// are still served promptly alongside the stale-cache note.
	readCtx := ctx
	var readCancel context.CancelFunc
	if len(refreshNotes) > 0 && readCtx.Err() != nil {
		readCtx, readCancel = context.WithTimeout(context.WithoutCancel(ctx), fallbackCacheReadTimeout)
		defer readCancel()
	}

	// Step 3: Re-acquire runtimeMu.RLock(), re-resolve active RepoTarget handles
	// (picking up any reopened Store/Engine after SwapStore), check final staleness,
	// and read cached TreeDB items.
	s.runtimeMu.RLock()
	targets, err := s.resolveSearchTargets(sel)
	if err != nil {
		s.runtimeMu.RUnlock()
		return errToolResult(err.Error())
	}
	if maxAgeSec > 0 {
		readNow := time.Now()
		multiFinal := len(targets) > 1
		for _, t := range targets {
			if t.Store == nil {
				continue
			}
			key := canonicalGHRefreshKey(t.Name)
			if _, alreadyNoted := notedRepos[key]; alreadyNoted {
				continue
			}
			if note, disabled := githubSyncDisabledNote(t); disabled {
				if multiFinal && t.Name != "" {
					note = fmt.Sprintf("[%s] %s", t.Name, note)
				}
				refreshNotes = append(refreshNotes, note)
				notedRepos[key] = struct{}{}
				continue
			}
			rec, ok, stErr := t.Store.GetSyncState("github")
			if !isGitHubSyncStale(rec, ok, stErr, readNow, maxAgeSec) {
				continue
			}
			var note string
			if stErr != nil || !ok || rec.SyncedAt.IsZero() {
				note = "stale cache served: github cache still unsynced"
			} else {
				ageSec := int64(readNow.Sub(rec.SyncedAt) / time.Second)
				if ageSec < 0 {
					ageSec = 0
				}
				note = fmt.Sprintf("stale cache served: github cache age %ds exceeds max_age_sec=%d", ageSec, maxAgeSec)
			}
			if multiFinal && t.Name != "" {
				note = fmt.Sprintf("[%s] %s", t.Name, note)
			}
			refreshNotes = append(refreshNotes, note)
			notedRepos[key] = struct{}{}
		}
	}
	res, qErr := s.runFanOutGitHubOpen(readCtx, targets, opts, refreshedAny, refreshNotes, start)
	s.runtimeMu.RUnlock()
	if qErr != nil {
		return errToolResult(qErr.Error())
	}
	return jsonToolResult(res)
}

func (s *Server) runFanOutGitHubOpen(
	ctx context.Context,
	targets []RepoTarget,
	opts search.GitHubOpenOptions,
	refreshed bool,
	refreshNotes []string,
	start time.Time,
) (search.GitHubOpenResponse, error) {
	if len(targets) == 0 {
		return search.GitHubOpenResponse{}, errors.New("no repository targets available")
	}
	if len(targets) == 1 {
		if targets[0].Engine == nil {
			return search.GitHubOpenResponse{}, errors.New("repository search engine is temporarily unavailable (reopen pending)")
		}
		res, err := targets[0].Engine.ListGitHubOpen(ctx, opts)
		if err != nil {
			return search.GitHubOpenResponse{}, err
		}
		res.Refreshed = refreshed
		if len(refreshNotes) > 0 {
			res.Notes = append(res.Notes, refreshNotes...)
		}
		if s.multiMode {
			if targets[0].Name != "" {
				res.Repo = targets[0].Name
			}
			for i := range res.Items {
				if res.Items[i].Repo == "" {
					res.Items[i].Repo = targets[0].Name
				}
			}
		} else if res.Repo == "" && targets[0].Name != "" {
			res.Repo = targets[0].Name
		}
		res.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
		return res, nil
	}

	type partResult struct {
		name string
		res  search.GitHubOpenResponse
		err  error
	}
	parts := make([]partResult, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, tgt RepoTarget) {
			defer wg.Done()
			if tgt.Engine == nil {
				parts[idx] = partResult{name: tgt.Name, err: errors.New("repository search engine is temporarily unavailable (reopen pending)")}
				return
			}
			r, err := tgt.Engine.ListGitHubOpen(ctx, opts)
			parts[idx] = partResult{name: tgt.Name, res: r, err: err}
		}(i, t)
	}
	wg.Wait()

	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	merged := search.GitHubOpenResponse{
		Refreshed: refreshed,
		Items:     []search.GitHubOpenItem{},
	}
	if len(refreshNotes) > 0 {
		merged.Notes = append(merged.Notes, refreshNotes...)
	}

	var allItems []search.GitHubOpenItem
	var errs []string
	anyChildTruncated := false
	hasSyncedMeta := false
	var worstAgeSec int64
	var oldestSyncedAt string

	for _, p := range parts {
		if p.err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", p.name, p.err))
			continue
		}
		if merged.State == "" {
			merged.State = p.res.State
		}
		if merged.Scope == "" {
			merged.Scope = p.res.Scope
		}
		merged.TotalMatching += p.res.TotalMatching
		if p.res.Truncated {
			anyChildTruncated = true
		}
		if p.res.GitHubSyncedAt != "" {
			if !hasSyncedMeta || p.res.CacheAgeSec > worstAgeSec || (p.res.CacheAgeSec == worstAgeSec && p.res.GitHubSyncedAt < oldestSyncedAt) {
				hasSyncedMeta = true
				worstAgeSec = p.res.CacheAgeSec
				oldestSyncedAt = p.res.GitHubSyncedAt
			}
		}
		for _, it := range p.res.Items {
			it.Repo = p.name
			allItems = append(allItems, it)
		}
		for _, note := range p.res.Notes {
			merged.Notes = append(merged.Notes, fmt.Sprintf("[%s] %s", p.name, note))
		}
	}
	if len(errs) == len(targets) {
		return search.GitHubOpenResponse{}, errors.New(strings.Join(errs, "; "))
	}
	if len(errs) > 0 {
		merged.Notes = append(merged.Notes, "partial repo errors: "+strings.Join(errs, "; "))
	}

	search.SortGitHubOpenItems(allItems)
	truncated := anyChildTruncated || len(allItems) > limit
	if len(allItems) > limit {
		allItems = allItems[:limit]
	}
	if allItems == nil {
		allItems = []search.GitHubOpenItem{}
	}

	merged.Items = allItems
	merged.Truncated = truncated
	if hasSyncedMeta {
		merged.GitHubSyncedAt = oldestSyncedAt
		merged.CacheAgeSec = worstAgeSec
	}
	merged.ElapsedMs = float64(time.Since(start).Microseconds()) / 1000.0
	return merged, nil
}
