package daemon

import (
	"context"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	// docRetryMinDelay keeps retries apart even if a time was missed.
	docRetryMinDelay = time.Minute
	// docRetryAgain applies when a retry is overdue after a full sync (file not
	// readable, extractor missing) or the sync failed.
	docRetryAgain = time.Hour
)

// PDFs that could not be read completely carry the time of their next attempt
// (internal/ingest/pdf_retry.go). A folder without git is not polled, so nothing
// else would come back to them: runDocRetryLoop runs a normal sync at the
// earliest of these times.

// noteFullSync replaces the scheduled retry by what a full sync reported.
func (d *Daemon) noteFullSync(stats ingest.RepoSyncStats, err error) {
	now := d.now()
	d.docRetryMu.Lock()
	switch {
	case err != nil && stats.NextRetryAt <= 0:
		if !d.docRetryAt.IsZero() {
			d.docRetryAt = now.Add(docRetryAgain)
		}
	case stats.NextRetryAt <= 0:
		d.docRetryAt = time.Time{}
	default:
		if d.docRetryAt = time.Unix(stats.NextRetryAt, 0); !d.docRetryAt.After(now) {
			d.docRetryAt = now.Add(docRetryAgain)
		}
	}
	d.docRetryMu.Unlock()
	d.wakeDocRetry()
}

// notePartialSync takes over a time that covers only some files, so it may only
// bring the retry forward.
func (d *Daemon) notePartialSync(nextRetryAt int64) {
	if nextRetryAt <= 0 {
		return
	}
	at := time.Unix(nextRetryAt, 0)
	d.docRetryMu.Lock()
	earlier := d.docRetryAt.IsZero() || at.Before(d.docRetryAt)
	if earlier {
		d.docRetryAt = at
	}
	d.docRetryMu.Unlock()
	if earlier {
		d.wakeDocRetry()
	}
}

func (d *Daemon) wakeDocRetry() {
	select {
	case d.docRetryWakeCh <- struct{}{}:
	default:
	}
	if hooks := d.fleetHooks.Load(); hooks != nil && hooks.onDocRetryWake != nil {
		hooks.onDocRetryWake()
	}
}

func (d *Daemon) initDocRetryFromStore() {
	if st := d.Store(); st != nil && d.cfg.EffectiveIndexPDFs() {
		// A restart without a sync must not forget what was scheduled.
		if at, err := ingest.NextPDFRetry(st, time.Time{}); err != nil {
			d.logf("[daemon] read scheduled PDF retries: %v", err)
		} else {
			d.notePartialSync(at)
		}
	}
}

func (d *Daemon) nextDocRetryAt() time.Time {
	d.docRetryMu.Lock()
	at := d.docRetryAt
	d.docRetryMu.Unlock()
	return at
}

func (d *Daemon) runDocRetryLoop(ctx context.Context) {
	d.initDocRetryFromStore()
	for {
		at := d.nextDocRetryAt()

		var fire <-chan time.Time
		var timer *time.Timer
		if !at.IsZero() {
			timer = time.NewTimer(max(at.Sub(d.now()), d.docRetryMinDelay))
			fire = timer.C
		}
		select {
		case <-ctx.Done():
		case <-d.docRetryWakeCh:
		case <-fire:
			d.retryDocs(ctx)
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// retryDocs runs one normal sync. While the embedding backfill is still queued
// it stays lexical, so that the retry does not overtake the queue.
func (d *Daemon) retryDocs(ctx context.Context) {
	d.syncMu.Lock()
	defer d.syncMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	stats, err := d.syncRepoLockedOpts(ctx, func(st *store.Store) ingest.RepoSyncOptions {
		return ingest.RepoSyncOptions{Logf: d.logf, SkipEmbeddings: st.EmbeddingPending("repo")}
	})
	if err != nil {
		// The sync may have failed before it could report a time.
		d.noteFullSync(stats, err)
		d.logf("[daemon] retry of incomplete PDFs: %v", err)
		return
	}
	d.logf("[daemon] retry of incomplete PDFs: %d indexed, %d still waiting", stats.FilesIndexed, stats.FilesDeferred)
}
