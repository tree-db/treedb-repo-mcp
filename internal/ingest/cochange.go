package ingest

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	// DefaultCoChangeMaxCommits bounds co-change mining per sync to the last 500
	// non-merge commits.
	DefaultCoChangeMaxCommits = 500
	// DefaultCoChangeMaxFiles skips giant sweep commits (format/rename sweeps)
	// touching more than 25 files.
	DefaultCoChangeMaxFiles = 25

	coChangeGitTimeout = 30 * time.Second
)

// CoChangeMineOptions configures incremental evolutionary co-change mining.
type CoChangeMineOptions struct {
	MaxCommits int // defaults to 500; clamped to 500 if > 500
	MaxFiles   int // defaults to 25; skip commits touching > MaxFiles
}

// CoChangeMineStats summarizes one MineCoChanges invocation.
type CoChangeMineStats struct {
	CommitsScanned int
	CommitsSkipped int
	FilesUpdated   int
	PairsUpdated   int
	LastCommitSHA  string
	UpToDate       bool
}

// MineCoChanges incrementally mines non-merge git commit co-change pairs into
// TreeDB's sync_state collection, bounded to at most 500 commits and skipping
// sweep commits touching more than 25 files. It fails open when repoDir has no
// git history or HEAD commit.
func MineCoChanges(ctx context.Context, st *store.Store, repoDir string, opts CoChangeMineOptions) (CoChangeMineStats, error) {
	var stats CoChangeMineStats
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if st == nil || st.ReadOnly() || strings.TrimSpace(repoDir) == "" {
		return stats, nil
	}

	maxCommits := opts.MaxCommits
	if maxCommits <= 0 || maxCommits > DefaultCoChangeMaxCommits {
		maxCommits = DefaultCoChangeMaxCommits
	}
	maxFiles := opts.MaxFiles
	if maxFiles <= 0 {
		maxFiles = DefaultCoChangeMaxFiles
	}

	headSHA, ok := ResolveGitHeadFast(ctx, repoDir)
	if !ok || headSHA == "" {
		return stats, nil
	}
	stats.LastCommitSHA = headSHA

	meta, hasMeta, err := st.GetCoChangeMeta()
	if err != nil {
		return stats, fmt.Errorf("read co-change watermark: %w", err)
	}
	if hasMeta && !meta.InProgressBatch && meta.LastCommitSHA != "" && strings.EqualFold(meta.LastCommitSHA, headSHA) {
		stats.UpToDate = true
		return stats, nil
	}

	revRange := headSHA
	resetBeforeMerge := hasMeta && meta.InProgressBatch
	if !resetBeforeMerge && hasMeta && meta.LastCommitSHA != "" && isHexCommitSHA(meta.LastCommitSHA) {
		if isGitAncestor(ctx, repoDir, meta.LastCommitSHA, headSHA) {
			revRange = meta.LastCommitSHA + ".." + headSHA
		} else {
			// History was rewritten (force-push) or shallow boundary pruned the
			// prior watermark; rebuild cleanly from the latest bounded window.
			resetBeforeMerge = true
		}
	}

	raw, err := runCoChangeGitLog(ctx, repoDir, revRange, maxCommits)
	if err != nil {
		return stats, err
	}

	fileCounts := make(map[string]int)
	pairCounts := make(map[store.CoChangePair]int)
	parseCoChangeGitLog(raw, maxFiles, &stats, fileCounts, pairCounts)

	stats.FilesUpdated = len(fileCounts)
	stats.PairsUpdated = len(pairCounts)

	if resetBeforeMerge {
		if err := st.ResetCoChanges(); err != nil {
			return stats, fmt.Errorf("reset co-change stats after history change: %w", err)
		}
	}
	if err := st.MergeCoChangeDeltas(fileCounts, pairCounts, headSHA, stats.CommitsScanned); err != nil {
		return stats, fmt.Errorf("merge co-change deltas: %w", err)
	}
	return stats, nil
}

func isGitAncestor(ctx context.Context, repoDir, ancestorSHA, descendantSHA string) bool {
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", "-C", repoDir, "merge-base", "--is-ancestor", ancestorSHA, descendantSHA)
	configureGitCommand(cmd)
	return cmd.Run() == nil
}

func runCoChangeGitLog(ctx context.Context, repoDir, revRange string, maxCommits int) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, coChangeGitTimeout)
	defer cancel()
	args := []string{
		"-C", repoDir,
		"-c", "core.quotepath=false",
		"log",
		"--no-merges",
		"--no-renames",
		"--no-ext-diff",
		"--no-textconv",
		"--relative",
		"-n", strconv.Itoa(maxCommits),
		"--name-only",
		"--pretty=format:%x1e%H%x00",
		"-z",
		revRange,
	}
	cmd := exec.CommandContext(runCtx, "git", args...)
	configureGitCommand(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git log co-change (%s): %w: %s", revRange, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func parseCoChangeGitLog(raw []byte, maxFiles int, stats *CoChangeMineStats, fileCounts map[string]int, pairCounts map[store.CoChangePair]int) {
	if len(raw) == 0 {
		return
	}
	records := bytes.Split(raw, []byte{0x1e})
	for _, rec := range records {
		if len(rec) == 0 {
			continue
		}
		parts := bytes.Split(rec, []byte{0x00})
		if len(parts) < 2 {
			stats.CommitsSkipped++
			continue
		}
		seen := make(map[string]struct{}, len(parts)-1)
		files := make([]string, 0, len(parts)-1)
		for i, p := range parts[1:] {
			if i == 0 {
				p = bytes.TrimPrefix(p, []byte{'\n'})
			}
			if len(p) == 0 {
				continue
			}
			norm := store.NormalizeCoChangePath(string(p))
			if norm == "" {
				continue
			}
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			files = append(files, norm)
		}
		if len(files) == 0 || len(files) > maxFiles {
			stats.CommitsSkipped++
			continue
		}
		sort.Strings(files)
		stats.CommitsScanned++
		for _, f := range files {
			fileCounts[f]++
		}
		for i := 0; i < len(files); i++ {
			for j := i + 1; j < len(files); j++ {
				pairCounts[store.CoChangePair{A: files[i], B: files[j]}]++
			}
		}
	}
}
