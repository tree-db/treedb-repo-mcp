package daemon

import (
	"context"
	"hash/fnv"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultProcessGitPollConcurrency    = 2
	defaultProcessGitHubPollConcurrency = 2
	maxPollStartupJitter                = 30 * time.Second

	// Tiered minimum git poll intervals for unpinned repos without an explicit
	// per-repo git_poll_interval override. Pinned repos and explicitly
	// overridden repos keep their configured git_poll_interval.
	defaultUnpinnedGitPollActiveMinInterval = 2 * time.Minute
	defaultUnpinnedGitPollWarmMinInterval   = 10 * time.Minute
	defaultUnpinnedGitPollColdMinInterval   = 30 * time.Minute
	defaultGitPollWarmIdleThreshold         = 1 * time.Hour
	defaultGitPollColdIdleThreshold         = 24 * time.Hour
)

var (
	defaultProcessGitPollSem    = make(chan struct{}, defaultProcessGitPollConcurrency)
	defaultProcessGitHubPollSem = make(chan struct{}, defaultProcessGitHubPollConcurrency)
)

func resolvePollSem(custom, fallback chan struct{}) chan struct{} {
	if custom != nil {
		return custom
	}
	return fallback
}

func acquirePollSlot(ctx context.Context, sem chan struct{}) (func(), bool) {
	if sem == nil {
		return func() {}, true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return nil, false
	}
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, true
	case <-ctx.Done():
		return nil, false
	}
}

// pollStartupJitter returns deterministic FNV-1a 64-bit startup jitter in
// [0, min(interval, 30s)) for repoKey. Returns 0 when interval <= 0.
func pollStartupJitter(repoKey string, interval time.Duration) time.Duration {
	if interval <= 0 {
		return 0
	}
	capDur := min(interval, maxPollStartupJitter)
	if capDur <= 1 {
		return 0
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.TrimSpace(repoKey)))
	return time.Duration(h.Sum64() % uint64(capDur))
}

// computeAdaptiveGitPollInterval computes the adaptive git poll cadence:
//   - Pinned repos or repos with an explicit per-repo git_poll_interval keep base.
//   - Unpinned repos back off by idle age since last use:
//   - < 1h:    max(base, 2m)
//   - 1h..24h: max(base, 10m)
//   - >= 24h:  max(base, 30m)
func computeAdaptiveGitPollInterval(base time.Duration, pinned, explicit bool, lastActivity, now time.Time) time.Duration {
	if base <= 0 {
		return 0
	}
	if explicit || pinned {
		return base
	}
	minInterval := defaultUnpinnedGitPollColdMinInterval
	if !lastActivity.IsZero() {
		idleAge := now.Sub(lastActivity)
		switch {
		case idleAge < defaultGitPollWarmIdleThreshold:
			minInterval = defaultUnpinnedGitPollActiveMinInterval
		case idleAge < defaultGitPollColdIdleThreshold:
			minInterval = defaultUnpinnedGitPollWarmMinInterval
		default:
			minInterval = defaultUnpinnedGitPollColdMinInterval
		}
	}
	if base >= minInterval {
		return base
	}
	return minInterval
}

func (d *Daemon) effectiveGitPollSem() chan struct{} {
	if d == nil {
		return defaultProcessGitPollSem
	}
	return resolvePollSem(d.gitPollSem, defaultProcessGitPollSem)
}

func (d *Daemon) effectiveGitHubPollSem() chan struct{} {
	if d == nil {
		return defaultProcessGitHubPollSem
	}
	return resolvePollSem(d.ghPollSem, defaultProcessGitHubPollSem)
}

func (d *Daemon) pollRepoKey() string {
	if d == nil {
		return ""
	}
	gh := strings.ToLower(strings.TrimSpace(d.cfg.GitHubRepo))
	dir := strings.TrimSpace(d.cfg.RepoDir)
	if dir != "" {
		dir = filepath.Clean(dir)
	}
	switch {
	case gh != "" && dir != "":
		return gh + "|" + dir
	case gh != "":
		return gh
	default:
		return dir
	}
}

func (d *Daemon) startupJitterForInterval(interval time.Duration, enabled bool) time.Duration {
	if d == nil || !enabled || d.disablePollStartupJitter || interval <= 0 {
		return 0
	}
	return pollStartupJitter(d.pollRepoKey(), interval)
}

func (d *Daemon) runGitPollTickGated(ctx context.Context) bool {
	release, ok := acquirePollSlot(ctx, d.effectiveGitPollSem())
	if !ok {
		return false
	}
	defer d.runPostBackgroundWork(ctx)
	defer release()
	if d.pollGitFn != nil {
		_, _, _, _ = d.pollGitFn(ctx, false)
	} else {
		_, _, _, _ = d.pollGitAndSync(ctx, false)
	}
	return ctx.Err() == nil
}

func (d *Daemon) runGitHubPollTickGated(ctx context.Context) bool {
	release, ok := acquirePollSlot(ctx, d.effectiveGitHubPollSem())
	if !ok {
		return false
	}
	defer d.runPostBackgroundWork(ctx)
	defer release()
	d.runGitHubPollTick(ctx)
	return ctx.Err() == nil
}
