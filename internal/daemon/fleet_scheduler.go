package daemon

import (
	"context"
	"sort"
	"sync"
	"time"
)

const (
	defaultFleetReopenConcurrency   = 2
	defaultFleetDocRetryConcurrency = 2
)

type fleetRepoEntry struct {
	mr      *MountedRepo
	ctx     context.Context
	wg      sync.WaitGroup
	removed bool

	// Git polling state
	gitEnabled       bool
	gitNeedsStartup  bool
	gitFirstPeriodic bool
	gitInFlight      bool
	gitWakeImmediate bool
	gitSchedDirty    bool
	gitWaitStart     time.Time
	gitInterval      time.Duration
	gitJitter        time.Duration
	gitReevalAt      time.Time

	// GitHub polling state
	ghEnabled       bool
	ghFirstPeriodic bool
	ghInFlight      bool
	ghSchedDirty    bool
	ghWaitStart     time.Time
	ghInterval      time.Duration
	ghJitter        time.Duration
	ghReevalAt      time.Time

	// Store reopen recovery state
	reopenInFlight  bool
	reopenWakeDirty bool
	reopenDueAt     time.Time

	// Incomplete PDF / document retry state
	docRetryInFlight     bool
	docRetryDirty        bool
	docRetryScheduledFor time.Time
	docRetryDueAt        time.Time
}

// fleetScheduler consolidates per-repo periodic/sleeping ticker loops
// (git polling, GitHub polling, store reopen recovery, and incomplete PDF
// retry) across all repositories mounted in a MultiDaemon onto a single
// coordinator goroutine plus bounded on-demand worker dispatch.
type fleetScheduler struct {
	ctx    context.Context
	cancel context.CancelFunc

	gitLimit      int
	ghLimit       int
	reopenLimit   int
	docRetryLimit int

	mu             sync.Mutex
	entries        map[*MountedRepo]*fleetRepoEntry
	order          []*MountedRepo
	gitActive      int
	ghActive       int
	reopenActive   int
	docRetryActive int

	wakeCh chan struct{}
	doneCh chan struct{}
}

func newFleetScheduler(parent context.Context, gitPollSem, ghPollSem chan struct{}) *fleetScheduler {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	gitLimit := cap(resolvePollSem(gitPollSem, defaultProcessGitPollSem))
	if gitLimit <= 0 {
		gitLimit = defaultProcessGitPollConcurrency
	}
	ghLimit := cap(resolvePollSem(ghPollSem, defaultProcessGitHubPollSem))
	if ghLimit <= 0 {
		ghLimit = defaultProcessGitHubPollConcurrency
	}
	s := &fleetScheduler{
		ctx:           ctx,
		cancel:        cancel,
		gitLimit:      gitLimit,
		ghLimit:       ghLimit,
		reopenLimit:   defaultFleetReopenConcurrency,
		docRetryLimit: defaultFleetDocRetryConcurrency,
		entries:       make(map[*MountedRepo]*fleetRepoEntry),
		wakeCh:        make(chan struct{}, 1),
		doneCh:        make(chan struct{}),
	}
	go s.runFleetScheduler()
	return s
}

func (s *fleetScheduler) wake() {
	if s == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *fleetScheduler) stop() {
	if s == nil {
		return
	}
	s.cancel()
	s.wake()
}

func (s *fleetScheduler) wait() {
	if s == nil {
		return
	}
	<-s.doneCh
}

func (s *fleetScheduler) register(mr *MountedRepo, repoCtx context.Context) func() {
	if s == nil || mr == nil || mr.Daemon == nil {
		return func() {}
	}
	d := mr.Daemon
	gitEnabled := d.gitPollingEligible()
	ghEnabled := d.githubPollingEligible()

	entry := &fleetRepoEntry{
		mr:               mr,
		ctx:              repoCtx,
		gitEnabled:       gitEnabled,
		gitNeedsStartup:  gitEnabled,
		gitFirstPeriodic: true,
		ghEnabled:        ghEnabled,
		ghFirstPeriodic:  true,
		docRetryDirty:    true,
	}
	if ghEnabled {
		interval := d.effectiveGitHubPollInterval()
		if interval <= 0 {
			entry.ghEnabled = false
		} else {
			entry.ghWaitStart = d.now()
			entry.ghInterval = interval
			entry.ghJitter = d.startupJitterForInterval(interval, true)
			entry.ghFirstPeriodic = false
		}
	}

	s.mu.Lock()
	s.entries[mr] = entry
	s.order = append(s.order, mr)
	s.mu.Unlock()

	d.setFleetHooks(&daemonFleetHooks{
		onGitPollWake: func() {
			s.mu.Lock()
			if cur := s.entries[mr]; cur == entry && !cur.removed {
				cur.gitWakeImmediate = true
			}
			s.mu.Unlock()
			s.wake()
		},
		onGitPollSched: func() {
			s.mu.Lock()
			if cur := s.entries[mr]; cur == entry && !cur.removed {
				cur.gitSchedDirty = true
			}
			s.mu.Unlock()
			s.wake()
		},
		onGitHubPollSched: func() {
			s.mu.Lock()
			if cur := s.entries[mr]; cur == entry && !cur.removed {
				cur.ghSchedDirty = true
			}
			s.mu.Unlock()
			s.wake()
		},
		onReopenWake: func() {
			s.mu.Lock()
			if cur := s.entries[mr]; cur == entry && !cur.removed {
				cur.reopenWakeDirty = true
			}
			s.mu.Unlock()
			s.wake()
		},
		onDocRetryWake: func() {
			s.mu.Lock()
			if cur := s.entries[mr]; cur == entry && !cur.removed {
				cur.docRetryDirty = true
			}
			s.mu.Unlock()
			s.wake()
		},
	})
	s.wake()

	var once sync.Once
	return func() {
		once.Do(func() {
			d.setFleetHooks(nil)
			s.mu.Lock()
			entry.removed = true
			if cur := s.entries[mr]; cur == entry {
				delete(s.entries, mr)
				for i, r := range s.order {
					if r == mr {
						s.order = append(s.order[:i], s.order[i+1:]...)
						break
					}
				}
			}
			s.mu.Unlock()
			s.wake()
			entry.wg.Wait()
		})
	}
}

func (s *fleetScheduler) runFleetScheduler() {
	defer close(s.doneCh)

	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	for {
		if s.ctx.Err() != nil {
			return
		}
		nextWake, hasWake := s.step()
		if s.ctx.Err() != nil {
			return
		}

		var timerCh <-chan time.Time
		if hasWake {
			wait := time.Until(nextWake)
			if wait <= 0 {
				continue
			}
			timer.Reset(wait)
			timerCh = timer.C
		}

		select {
		case <-s.ctx.Done():
			if hasWake && !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return
		case <-s.wakeCh:
			if hasWake && !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timerCh:
		}
	}
}

type fleetDueCandidate struct {
	entry *fleetRepoEntry
	dueAt time.Time
	seq   int
}

func sortDueCandidates(cands []fleetDueCandidate) {
	if len(cands) <= 1 {
		return
	}
	sort.Slice(cands, func(i, j int) bool {
		if !cands[i].dueAt.Equal(cands[j].dueAt) {
			return cands[i].dueAt.Before(cands[j].dueAt)
		}
		return cands[i].seq < cands[j].seq
	})
}

func (s *fleetScheduler) step() (time.Time, bool) {
	wallNow := time.Now()

	var (
		earliest    time.Time
		hasEarliest bool
	)
	considerWake := func(at time.Time) {
		if !hasEarliest || at.Before(earliest) {
			earliest = at
			hasEarliest = true
		}
	}

	var (
		dueGit      []fleetDueCandidate
		dueGH       []fleetDueCandidate
		dueReopen   []fleetDueCandidate
		dueDocRetry []fleetDueCandidate
	)

	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return time.Time{}, false
	}
	for seq, mr := range s.order {
		entry := s.entries[mr]
		if entry == nil || entry.removed || entry.ctx.Err() != nil {
			continue
		}
		d := entry.mr.Daemon
		if d == nil {
			continue
		}

		// 1. Git polling lane.
		if entry.gitEnabled && !entry.gitInFlight {
			switch {
			case entry.gitNeedsStartup:
				dueGit = append(dueGit, fleetDueCandidate{entry: entry, seq: seq})
			case entry.gitWakeImmediate:
				dueGit = append(dueGit, fleetDueCandidate{entry: entry, dueAt: wallNow, seq: seq})
			default:
				if entry.gitSchedDirty || (!entry.gitReevalAt.IsZero() && !wallNow.Before(entry.gitReevalAt)) {
					interval := d.effectiveGitPollInterval()
					if interval <= 0 {
						entry.gitEnabled = false
					} else {
						entry.gitInterval = interval
						if entry.gitJitter > 0 {
							entry.gitJitter = d.startupJitterForInterval(interval, true)
						}
					}
					entry.gitSchedDirty = false
					entry.gitReevalAt = time.Time{}
				}
				if entry.gitEnabled {
					targetWait := entry.gitInterval + entry.gitJitter
					remaining := targetWait - d.now().Sub(entry.gitWaitStart)
					if remaining <= 0 {
						dueGit = append(dueGit, fleetDueCandidate{entry: entry, dueAt: wallNow.Add(remaining), seq: seq})
					} else {
						if d.cfg.GitPollInterval > 0 && remaining > d.cfg.GitPollInterval {
							cand := wallNow.Add(d.cfg.GitPollInterval)
							if entry.gitReevalAt.IsZero() || cand.Before(entry.gitReevalAt) {
								entry.gitReevalAt = cand
							}
							considerWake(entry.gitReevalAt)
						} else {
							entry.gitReevalAt = time.Time{}
							considerWake(wallNow.Add(remaining))
						}
					}
				}
			}
		}

		// 2. GitHub polling lane.
		if entry.ghEnabled && !entry.ghInFlight {
			if entry.ghSchedDirty || (!entry.ghReevalAt.IsZero() && !wallNow.Before(entry.ghReevalAt)) {
				interval := d.effectiveGitHubPollInterval()
				if interval <= 0 {
					entry.ghEnabled = false
				} else {
					entry.ghInterval = interval
					if entry.ghJitter > 0 {
						entry.ghJitter = d.startupJitterForInterval(interval, true)
					}
				}
				entry.ghSchedDirty = false
				entry.ghReevalAt = time.Time{}
			}
			if entry.ghEnabled {
				targetWait := entry.ghInterval + entry.ghJitter
				remaining := targetWait - d.now().Sub(entry.ghWaitStart)
				if remaining <= 0 {
					dueGH = append(dueGH, fleetDueCandidate{entry: entry, dueAt: wallNow.Add(remaining), seq: seq})
				} else {
					if d.cfg.GitHubPollInterval > 0 && remaining > d.cfg.GitHubPollInterval {
						cand := wallNow.Add(d.cfg.GitHubPollInterval)
						if entry.ghReevalAt.IsZero() || cand.Before(entry.ghReevalAt) {
							entry.ghReevalAt = cand
						}
						considerWake(entry.ghReevalAt)
					} else {
						entry.ghReevalAt = time.Time{}
						considerWake(wallNow.Add(remaining))
					}
				}
			}
		}

		// 3. Store reopen recovery lane.
		if !entry.reopenInFlight {
			if !d.storeNeedsReopen.Load() || d.IsClosed() {
				entry.reopenDueAt = time.Time{}
				entry.reopenWakeDirty = false
			} else {
				if entry.reopenWakeDirty || entry.reopenDueAt.IsZero() {
					wait := d.nextReopenLoopWait()
					entry.reopenDueAt = wallNow.Add(wait)
					entry.reopenWakeDirty = false
				}
				if !wallNow.Before(entry.reopenDueAt) {
					dueReopen = append(dueReopen, fleetDueCandidate{entry: entry, dueAt: entry.reopenDueAt, seq: seq})
				} else {
					considerWake(entry.reopenDueAt)
				}
			}
		}

		// 4. Incomplete PDF / document retry lane.
		if !entry.docRetryInFlight {
			at := d.nextDocRetryAt()
			if at.IsZero() {
				entry.docRetryScheduledFor = time.Time{}
				entry.docRetryDueAt = time.Time{}
				entry.docRetryDirty = false
			} else {
				if entry.docRetryDirty || !at.Equal(entry.docRetryScheduledFor) || entry.docRetryDueAt.IsZero() {
					delay := max(at.Sub(d.now()), d.docRetryMinDelay)
					entry.docRetryScheduledFor = at
					entry.docRetryDueAt = wallNow.Add(delay)
					entry.docRetryDirty = false
				}
				if !wallNow.Before(entry.docRetryDueAt) {
					dueDocRetry = append(dueDocRetry, fleetDueCandidate{entry: entry, dueAt: entry.docRetryDueAt, seq: seq})
				} else {
					considerWake(entry.docRetryDueAt)
				}
			}
		}
	}

	// Dispatch due git polls up to gitLimit.
	if len(dueGit) > 0 && s.gitActive < s.gitLimit {
		sortDueCandidates(dueGit)
		avail := s.gitLimit - s.gitActive
		for i := 0; i < len(dueGit) && i < avail; i++ {
			e := dueGit[i].entry
			e.gitInFlight = true
			e.gitNeedsStartup = false
			e.gitWakeImmediate = false
			e.gitSchedDirty = false
			e.gitReevalAt = time.Time{}
			s.gitActive++
			e.wg.Add(1)
			go s.execGitPoll(e)
		}
	}

	// Dispatch due GitHub polls up to ghLimit.
	if len(dueGH) > 0 && s.ghActive < s.ghLimit {
		sortDueCandidates(dueGH)
		avail := s.ghLimit - s.ghActive
		for i := 0; i < len(dueGH) && i < avail; i++ {
			e := dueGH[i].entry
			e.ghInFlight = true
			e.ghSchedDirty = false
			e.ghReevalAt = time.Time{}
			s.ghActive++
			e.wg.Add(1)
			go s.execGitHubPoll(e)
		}
	}

	// Dispatch due store reopens up to reopenLimit.
	if len(dueReopen) > 0 && s.reopenActive < s.reopenLimit {
		sortDueCandidates(dueReopen)
		avail := s.reopenLimit - s.reopenActive
		for i := 0; i < len(dueReopen) && i < avail; i++ {
			e := dueReopen[i].entry
			e.reopenInFlight = true
			e.reopenDueAt = time.Time{}
			e.reopenWakeDirty = false
			s.reopenActive++
			e.wg.Add(1)
			go s.execStoreReopen(e)
		}
	}

	// Dispatch due doc retries up to docRetryLimit.
	if len(dueDocRetry) > 0 && s.docRetryActive < s.docRetryLimit {
		sortDueCandidates(dueDocRetry)
		avail := s.docRetryLimit - s.docRetryActive
		for i := 0; i < len(dueDocRetry) && i < avail; i++ {
			e := dueDocRetry[i].entry
			e.docRetryInFlight = true
			e.docRetryDirty = true
			s.docRetryActive++
			e.wg.Add(1)
			go s.execDocRetry(e)
		}
	}
	s.mu.Unlock()

	return earliest, hasEarliest
}

func (s *fleetScheduler) execGitPoll(e *fleetRepoEntry) {
	d := e.mr.Daemon
	ok := d.runGitPollTickGated(e.ctx)

	s.mu.Lock()
	s.gitActive--
	e.gitInFlight = false
	if ok && !e.removed && e.ctx.Err() == nil {
		interval := d.effectiveGitPollInterval()
		if interval <= 0 {
			e.gitEnabled = false
		} else {
			e.gitWaitStart = d.now()
			e.gitInterval = interval
			e.gitJitter = d.startupJitterForInterval(interval, e.gitFirstPeriodic)
			e.gitFirstPeriodic = false
			e.gitReevalAt = time.Time{}
		}
	}
	s.mu.Unlock()
	e.wg.Done()
	s.wake()
}

func (s *fleetScheduler) execGitHubPoll(e *fleetRepoEntry) {
	d := e.mr.Daemon
	ok := d.runGitHubPollTickGated(e.ctx)

	s.mu.Lock()
	s.ghActive--
	e.ghInFlight = false
	if ok && !e.removed && e.ctx.Err() == nil {
		interval := d.effectiveGitHubPollInterval()
		if interval <= 0 {
			e.ghEnabled = false
		} else {
			e.ghWaitStart = d.now()
			e.ghInterval = interval
			e.ghJitter = d.startupJitterForInterval(interval, e.ghFirstPeriodic)
			e.ghFirstPeriodic = false
			e.ghReevalAt = time.Time{}
		}
	}
	s.mu.Unlock()
	e.wg.Done()
	s.wake()
}

func (s *fleetScheduler) execStoreReopen(e *fleetRepoEntry) {
	d := e.mr.Daemon
	d.recoverPendingStoreReopen(e.ctx)

	s.mu.Lock()
	s.reopenActive--
	e.reopenInFlight = false
	e.reopenDueAt = time.Time{}
	s.mu.Unlock()
	e.wg.Done()
	s.wake()
}

func (s *fleetScheduler) execDocRetry(e *fleetRepoEntry) {
	d := e.mr.Daemon
	d.retryDocs(e.ctx)

	s.mu.Lock()
	s.docRetryActive--
	e.docRetryInFlight = false
	e.docRetryDirty = true
	s.mu.Unlock()
	e.wg.Done()
	s.wake()
}
