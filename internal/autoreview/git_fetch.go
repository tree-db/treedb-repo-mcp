package autoreview

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

const (
	// DefaultMaxDiffBytes caps the unified diff embedded into a review prompt.
	DefaultMaxDiffBytes = 64 * 1024

	// DefaultMaxDiffHunkFiles and DefaultMaxDiffHunks bound retained hunk metadata
	// when streaming large zero-context diffs so worker memory stays strictly capped.
	DefaultMaxDiffHunkFiles = 2048
	DefaultMaxDiffHunks     = 16384

	defaultGitCommandTimeout   = 2 * time.Minute
	gitCmdWaitDelay            = 2 * time.Second
	maxGitStderrBytes          = 64 * 1024
	maxHunkHeaderLineBytes     = 8 * 1024
	maxDiffPathHeaderLineBytes = 32 * 1024
)

// ErrHeadSHAMismatch is returned by FetchPRHead when refs/pull/<N>/head
// resolves to a different commit than the expected head_sha (e.g. force-push).
var ErrHeadSHAMismatch = errors.New("autoreview: fetched PR head SHA does not match expected head_sha")

// errHeadSHASuperseded is wrapped alongside ErrHeadSHAMismatch when the
// expected head_sha is already a strict ancestor of refs/pull/<N>/head,
// proving the PR moved forward past head_sha rather than lagging behind it.
var errHeadSHASuperseded = errors.New("autoreview: expected head_sha is strictly behind refs/pull head")

var (
	// fetchPRHeadRetryDelays bounds in-process retries for GitHub
	// refs/pull/<N>/head propagation lag after pull_request webhooks.
	// Overridable in tests so retry paths run without wall-clock sleeps.
	fetchPRHeadRetryDelays = []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
	}
	fetchPRHeadSleepFn = sleepWithContext

	// managedMirrorDeepenSteps bounds how far daemon-managed shallow mirrors
	// are deepened when ResolveUniqueMergeBase hits a shallow boundary.
	managedMirrorDeepenSteps = []int{200, 1000}

	// runGitFetchFn is used by base-commit and shallow-mirror fetch helpers
	// so tests can inject deterministic SHA-want rejections or timeouts.
	runGitFetchFn = runGitCommand
)

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func isMissingRemotePRRefErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "couldn't find remote ref refs/pull/")
}

func isCommitStrictAncestor(ctx context.Context, repoDir, ancestor, descendant string) bool {
	if ancestor == "" || descendant == "" || ancestor == descendant {
		return false
	}
	if _, err := runGitCommand(ctx, repoDir, "cat-file", "-e", ancestor+"^{commit}"); err != nil {
		return false
	}
	if _, err := runGitCommand(ctx, repoDir, "cat-file", "-e", descendant+"^{commit}"); err != nil {
		return false
	}
	_, err := runGitCommand(ctx, repoDir, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

func ensureBaseCommitAvailable(ctx context.Context, repoDir, baseNorm string) error {
	return ensureBaseCommitAvailableWithRef(ctx, repoDir, baseNorm, "")
}

func escapeGitConfigString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

func shouldCopySeedConfigKey(lowerKey string) bool {
	if lowerKey == "core.bare" || lowerKey == "core.worktree" ||
		strings.HasPrefix(lowerKey, "include.") || strings.HasPrefix(lowerKey, "includeif.") {
		return false
	}
	switch lowerKey {
	case "core.sshcommand", "core.askpass", "core.gitproxy", "core.compression":
		return true
	}
	for _, prefix := range []string{
		"remote.origin.",
		"url.",
		"http.",
		"https.",
		"credential.",
		"ssh.",
		"protocol.",
	} {
		if strings.HasPrefix(lowerKey, prefix) {
			return true
		}
	}
	return false
}

// copyGitConfigForBareSeed resolves the mirror's effective transport/auth Git
// configuration (including relative include.path and gitdir-conditional
// includeIf entries evaluated in srcRepoDir's context) and writes a 0600 bare
// config into seedDir without placing any credentials on command-line argv.
func copyGitConfigForBareSeed(ctx context.Context, srcRepoDir, seedDir string) error {
	// Unset GIT_CONFIG because `git config --list` honors it as an alternate
	// config file while `git fetch` ignores it.
	out, err := runGitCommand(withUnsetGitConfigEnv(ctx), srcRepoDir, "config", "--list", "--includes", "--null")
	if err != nil {
		return err
	}
	var buf strings.Builder
	buf.WriteString("[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n")
	for _, entry := range bytes.Split(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		var key, val string
		hasVal := false
		if nl := bytes.IndexByte(entry, '\n'); nl >= 0 {
			key = string(entry[:nl])
			val = string(entry[nl+1:])
			hasVal = true
		} else {
			key = string(entry)
		}
		lowerKey := strings.ToLower(key)
		if !shouldCopySeedConfigKey(lowerKey) {
			continue
		}
		firstDot := strings.IndexByte(key, '.')
		lastDot := strings.LastIndexByte(key, '.')
		if firstDot <= 0 || lastDot >= len(key)-1 {
			continue
		}
		section := key[:firstDot]
		varName := key[lastDot+1:]
		if firstDot == lastDot {
			fmt.Fprintf(&buf, "[%s]\n", section)
		} else {
			sub := key[firstDot+1 : lastDot]
			if strings.ContainsAny(sub, "\r\n") {
				continue
			}
			fmt.Fprintf(&buf, "[%s %s]\n", section, escapeGitConfigString(sub))
		}
		if hasVal {
			fmt.Fprintf(&buf, "\t%s = %s\n", varName, escapeGitConfigString(val))
		} else {
			fmt.Fprintf(&buf, "\t%s\n", varName)
		}
	}
	return os.WriteFile(filepath.Join(seedDir, "config"), []byte(buf.String()), 0o600)
}

type gitIsolatedSeedConfigCtxKey struct{}

type gitIsolatedSeedDirCtxKey struct{}

type gitUnsetConfigEnvCtxKey struct{}

func withIsolatedSeedGitConfig(ctx context.Context, seedDir string) context.Context {
	ctx = context.WithValue(ctx, gitIsolatedSeedConfigCtxKey{}, true)
	if seedDir != "" {
		ctx = context.WithValue(ctx, gitIsolatedSeedDirCtxKey{}, seedDir)
	}
	return ctx
}

func isIsolatedSeedGitConfig(ctx context.Context) bool {
	v, _ := ctx.Value(gitIsolatedSeedConfigCtxKey{}).(bool)
	return v
}

func isolatedSeedGitDir(ctx context.Context) string {
	v, _ := ctx.Value(gitIsolatedSeedDirCtxKey{}).(string)
	return v
}

func withUnsetGitConfigEnv(ctx context.Context) context.Context {
	return context.WithValue(ctx, gitUnsetConfigEnvCtxKey{}, true)
}

func shouldUnsetGitConfigEnv(ctx context.Context) bool {
	v, _ := ctx.Value(gitUnsetConfigEnvCtxKey{}).(bool)
	return v
}

func seedBoundedTargetBranchIntoShallowRepo(ctx context.Context, repoDir, targetRef string, depth int) error {
	return seedBoundedRefsIntoShallowRepo(ctx, repoDir, depth, targetRef)
}

// seedBoundedRefsIntoShallowRepo fetches moving remote refs with an absolute
// --depth=<depth> bound into a fresh bare temp repo using a flattened 0600
// snapshot of repoDir's effective Git config (with system/global/command-scope
// config suppressed so multi-valued auth settings like http.extraHeader and
// credential.helper are applied only once), then imports the fetched objects
// and reconciles shallow boundaries directly via pack-objects | index-pack so
// local import works even when protocol.file.allow=never.
var errSeedImportFailed = errors.New("seed import failed")
var errRepoNoLongerShallow = errors.New("autoreview: destination mirror is no longer shallow")
var errSeedQuotaExceeded = errors.New("autoreview: seed fetch exceeded temporary storage budget")

var (
	// maxSeedTempBytes bounds peak disk usage inside the isolated bare seed repo
	// during bounded --depth=<N> fetches (independent of commit depth).
	maxSeedTempBytes int64 = 512 * 1024 * 1024
	// seedTempQuotaPollInterval controls how frequently seed temp dir size is polled.
	seedTempQuotaPollInterval = 100 * time.Millisecond

	activeSeedImportsMu sync.Mutex
	activeSeedImports   = make(map[string]struct{})
)

type seedImportJournal struct {
	pid          int
	prevExisted  bool
	prevShallow  []string
	preShallow   []string
	startedAtSec int64
}

func seedImportJournalPath(repoShallowPath string) string {
	return filepath.Join(filepath.Dir(repoShallowPath), "treedb-seed-import.state")
}

func writeSeedImportJournal(path string, j seedImportJournal) error {
	var b strings.Builder
	fmt.Fprintf(&b, "pid=%d\n", j.pid)
	if j.prevExisted {
		b.WriteString("prev_existed=1\n")
	} else {
		b.WriteString("prev_existed=0\n")
	}
	fmt.Fprintf(&b, "started_at=%d\n", j.startedAtSec)
	for _, sha := range j.prevShallow {
		b.WriteString("prev=")
		b.WriteString(sha)
		b.WriteByte('\n')
	}
	for _, sha := range j.preShallow {
		b.WriteString("pre=")
		b.WriteString(sha)
		b.WriteByte('\n')
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "treedb-seed-import-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(b.String()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	committed = true
	return nil
}

func readSeedImportJournal(path string) (seedImportJournal, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return seedImportJournal{}, false, nil
		}
		return seedImportJournal{}, false, err
	}
	var j seedImportJournal
	hasPID := false
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return seedImportJournal{}, false, fmt.Errorf("malformed seed import journal line")
		}
		switch k {
		case "pid":
			pid, pErr := strconv.Atoi(v)
			if pErr != nil || pid <= 0 {
				return seedImportJournal{}, false, fmt.Errorf("invalid pid in seed import journal")
			}
			j.pid = pid
			hasPID = true
		case "prev_existed":
			if v == "1" {
				j.prevExisted = true
			} else if v == "0" {
				j.prevExisted = false
			} else {
				return seedImportJournal{}, false, fmt.Errorf("invalid prev_existed in seed import journal")
			}
		case "started_at":
			ts, tErr := strconv.ParseInt(v, 10, 64)
			if tErr != nil {
				return seedImportJournal{}, false, fmt.Errorf("invalid started_at in seed import journal")
			}
			j.startedAtSec = ts
		case "prev":
			if IsValidCommitSHA(v) {
				j.prevShallow = append(j.prevShallow, strings.ToLower(v))
			}
		case "pre":
			if IsValidCommitSHA(v) {
				j.preShallow = append(j.preShallow, strings.ToLower(v))
			}
		}
	}
	if !hasPID {
		return seedImportJournal{}, false, fmt.Errorf("missing pid in seed import journal")
	}
	return j, true, nil
}

func seedImportOwnerActive(repoShallowPath string, pid int) bool {
	if pid == os.Getpid() {
		activeSeedImportsMu.Lock()
		_, active := activeSeedImports[repoShallowPath]
		activeSeedImportsMu.Unlock()
		return active
	}
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	// ESRCH means no such process; nil or EPERM means a live process exists.
	return !errors.Is(err, syscall.ESRCH)
}

func markSeedImportActive(repoShallowPath string) func() {
	activeSeedImportsMu.Lock()
	activeSeedImports[repoShallowPath] = struct{}{}
	activeSeedImportsMu.Unlock()
	return func() {
		activeSeedImportsMu.Lock()
		delete(activeSeedImports, repoShallowPath)
		activeSeedImportsMu.Unlock()
	}
}

func sortedShallowKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for sha := range set {
		out = append(out, sha)
	}
	sort.Strings(out)
	return out
}

func writeShallowSnapshotFile(repoShallowPath string, set map[string]struct{}) error {
	if len(set) == 0 {
		if err := os.Remove(repoShallowPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	sorted := sortedShallowKeys(set)
	tmpFile, tErr := os.CreateTemp(filepath.Dir(repoShallowPath), "shallow-*")
	if tErr != nil {
		return tErr
	}
	tmpPath := tmpFile.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, wErr := tmpFile.WriteString(strings.Join(sorted, "\n") + "\n"); wErr != nil {
		_ = tmpFile.Close()
		return wErr
	}
	if sErr := tmpFile.Sync(); sErr != nil {
		_ = tmpFile.Close()
		return sErr
	}
	if cErr := tmpFile.Close(); cErr != nil {
		return cErr
	}
	if rErr := os.Rename(tmpPath, repoShallowPath); rErr != nil {
		return rErr
	}
	committed = true
	return nil
}

func seedImportJournalEqual(a, b seedImportJournal) bool {
	if a.pid != b.pid || a.prevExisted != b.prevExisted || a.startedAtSec != b.startedAtSec {
		return false
	}
	if len(a.prevShallow) != len(b.prevShallow) || len(a.preShallow) != len(b.preShallow) {
		return false
	}
	for i := range a.prevShallow {
		if a.prevShallow[i] != b.prevShallow[i] {
			return false
		}
	}
	for i := range a.preShallow {
		if a.preShallow[i] != b.preShallow[i] {
			return false
		}
	}
	return true
}

// tryRecoverInterruptedSeedImport reconciles shallow metadata and removes a
// stale shallow.lock ONLY when a matching treedb-seed-import.state journal
// proves the lock belonged to a dead seed-import transaction. Recovery is
// serialized with a sidecar lock and re-verifies both journal contents and
// shallow.lock file identity (os.SameFile) before mutating or unlinking.
func tryRecoverInterruptedSeedImport(ctx context.Context, repoDir, repoShallowPath, lockPath string) (bool, error) {
	journalPath := seedImportJournalPath(repoShallowPath)
	recoverLockPath := journalPath + ".recover.lock"
	recoverLock, err := os.OpenFile(recoverLockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return false, nil
		}
		return false, err
	}
	_ = recoverLock.Close()
	defer func() { _ = os.Remove(recoverLockPath) }()

	initialLockInfo, err := os.Stat(lockPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	journal, exists, err := readSeedImportJournal(journalPath)
	if err != nil || !exists {
		return false, nil
	}
	if seedImportOwnerActive(repoShallowPath, journal.pid) {
		return false, nil
	}
	currentShallow, _, err := readShallowSetFile(repoShallowPath)
	if err != nil {
		return false, err
	}
	// Check every marker currently in shallow plus prev_shallow against objects
	// actually installed in repoDir; drop markers for absent commits so a
	// subsequent import never fails trying to inspect a missing commit.
	allMarkers := make([]string, 0, len(currentShallow)+len(journal.prevShallow))
	for sha := range currentShallow {
		allMarkers = append(allMarkers, sha)
	}
	for _, sha := range journal.prevShallow {
		if _, ok := currentShallow[sha]; !ok {
			allMarkers = append(allMarkers, sha)
		}
	}
	var reconciled map[string]struct{}
	if len(allMarkers) > 0 {
		present, bErr := batchCheckCommitsExist(ctx, repoDir, allMarkers)
		if bErr != nil {
			return false, bErr
		}
		reconciled = make(map[string]struct{}, len(currentShallow))
		for sha := range currentShallow {
			if present[sha] {
				reconciled[sha] = struct{}{}
			}
		}
		if journal.prevExisted {
			for _, sha := range journal.prevShallow {
				if present[sha] {
					reconciled[sha] = struct{}{}
				}
			}
		}
	}
	// Re-verify journal and shallow.lock identity immediately before mutating
	// or unlinking so a concurrent live owner can never be clobbered.
	journalNow, existsNow, jErr := readSeedImportJournal(journalPath)
	if jErr != nil || !existsNow || !seedImportJournalEqual(journal, journalNow) || seedImportOwnerActive(repoShallowPath, journalNow.pid) {
		return false, nil
	}
	afterLockInfo, sErr := os.Stat(lockPath)
	if sErr != nil || !os.SameFile(initialLockInfo, afterLockInfo) {
		return false, nil
	}
	if err := writeShallowSnapshotFile(repoShallowPath, reconciled); err != nil {
		return false, err
	}
	_ = os.Remove(journalPath)
	if err := os.Remove(lockPath); err != nil && !os.IsNotExist(err) {
		return false, err
	}
	return true, nil
}

func seedDirSizeBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, iErr := d.Info(); iErr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func computeFullSeedAncestry(seedCommitSet map[string]struct{}, seedParents map[string][]string, existsInRepo map[string]bool) map[string]bool {
	// Start optimistic for commits present in repoDir, then propagate false
	// upward whenever a parent inside seedCommitSet is absent or incomplete.
	full := make(map[string]bool, len(seedCommitSet))
	for sha := range seedCommitSet {
		full[sha] = existsInRepo[sha]
	}
	changed := true
	for changed {
		changed = false
		for sha := range seedCommitSet {
			if !full[sha] {
				continue
			}
			for _, p := range seedParents[sha] {
				if _, inSeed := seedCommitSet[p]; inSeed && !full[p] {
					full[sha] = false
					changed = true
					break
				}
			}
		}
	}
	return full
}

func buildSeedPackInput(seedRefs []string, seedCommitSet map[string]struct{}, seedParents map[string][]string, hasFull map[string]bool) (input string, needPack bool) {
	allPresent := len(seedCommitSet) > 0
	for sha := range seedCommitSet {
		if !hasFull[sha] {
			allPresent = false
			break
		}
	}
	if allPresent {
		return "", false
	}
	// Mark commits with at least one incomplete child in seedCommitSet so we
	// emit only the frontier exclusions rather than every existing ancestor.
	excludeFrontier := make(map[string]struct{})
	for sha := range seedCommitSet {
		if hasFull[sha] {
			continue
		}
		for _, p := range seedParents[sha] {
			if _, inSeed := seedCommitSet[p]; inSeed && hasFull[p] {
				excludeFrontier[p] = struct{}{}
			}
		}
	}
	sortedExcl := sortedShallowKeys(excludeFrontier)
	var b strings.Builder
	for _, ref := range seedRefs {
		b.WriteString(ref)
		b.WriteByte('\n')
	}
	for _, sha := range sortedExcl {
		b.WriteByte('^')
		b.WriteString(sha)
		b.WriteByte('\n')
	}
	return b.String(), true
}

func readShallowSetFile(shallowPath string) (map[string]struct{}, bool, error) {
	set := make(map[string]struct{})
	if shallowPath == "" {
		return set, false, nil
	}
	data, err := os.ReadFile(shallowPath)
	if err != nil {
		if os.IsNotExist(err) {
			return set, false, nil
		}
		return nil, false, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if sha := strings.TrimSpace(line); sha != "" {
			set[sha] = struct{}{}
		}
	}
	return set, true, nil
}

func readCommitParentsRaw(ctx context.Context, repoDir, sha string) ([]string, error) {
	out, err := runGitCommand(ctx, repoDir, "cat-file", "-p", sha)
	if err != nil {
		return nil, err
	}
	var parents []string
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			break
		}
		if p, ok := strings.CutPrefix(line, "parent "); ok {
			p = strings.TrimSpace(p)
			if IsValidCommitSHA(p) {
				parents = append(parents, p)
			}
		}
	}
	return parents, nil
}

func batchCheckCommitsExist(ctx context.Context, repoDir string, shas []string) (map[string]bool, error) {
	exists := make(map[string]bool, len(shas))
	if len(shas) == 0 {
		return exists, nil
	}
	var in strings.Builder
	seen := make(map[string]struct{}, len(shas))
	for _, sha := range shas {
		if _, ok := seen[sha]; ok {
			continue
		}
		seen[sha] = struct{}{}
		in.WriteString(sha)
		in.WriteByte('\n')
	}
	runCtx, cancel := withDefaultTimeout(ctx, defaultGitCommandTimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", "cat-file", "--batch-check")
	cmd.Dir = repoDir
	cmd.Env = gitEnvNonInteractive()
	configureProcessGroup(cmd)
	cmd.Stdin = strings.NewReader(in.String())
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("git cat-file --batch-check: %w: %s", err, strings.TrimSpace(string(out)))
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sha := fields[0]
		exists[sha] = fields[1] == "commit"
	}
	return exists, nil
}

func importSeedObjectsIntoRepo(ctx context.Context, seedDir, repoDir string, seedRefs []string) error {
	return importSeedObjectsIntoRepoOpts(ctx, seedDir, repoDir, seedRefs, false)
}

func importSeedObjectsIntoRepoOpts(ctx context.Context, seedDir, repoDir string, seedRefs []string, requireShallow bool) error {
	if len(seedRefs) == 0 {
		return nil
	}
	seedShallowPath, err := resolveGitShallowFilePathErr(ctx, seedDir)
	if err != nil {
		return fmt.Errorf("resolve seed shallow path: %w", err)
	}
	repoShallowPath, err := resolveGitShallowFilePathErr(ctx, repoDir)
	if err != nil {
		return fmt.Errorf("resolve destination shallow path: %w", err)
	}
	seedShallowSet, _, err := readShallowSetFile(seedShallowPath)
	if err != nil {
		return err
	}

	// Precompute seed commit graph and shallow boundary parents BEFORE taking
	// shallow.lock or publishing the pack so rev-list/cat-file failures never
	// leave imported commits visible without their boundary metadata.
	revArgs := append([]string{"rev-list", "--parents"}, seedRefs...)
	revsOut, err := runGitCommand(ctx, seedDir, revArgs...)
	if err != nil {
		return err
	}
	seedCommitSet := make(map[string]struct{})
	seedParents := make(map[string][]string)
	for _, line := range strings.Split(strings.TrimSpace(string(revsOut)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		sha := fields[0]
		seedCommitSet[sha] = struct{}{}
		if _, isSeedShallow := seedShallowSet[sha]; isSeedShallow {
			rawParents, pErr := readCommitParentsRaw(ctx, seedDir, sha)
			if pErr != nil {
				return pErr
			}
			seedParents[sha] = rawParents
		} else {
			seedParents[sha] = fields[1:]
		}
	}

	// Acquire Git's shallow.lock before reading, reconciling, and publishing
	// destination shallow metadata so concurrent fetches cannot clobber edits.
	// If a prior seed-import process crashed mid-transaction (leaving both
	// shallow.lock and treedb-seed-import.state), reconcile absent markers and
	// clear the stale lock once before retrying.
	lockPath := repoShallowPath + ".lock"
	journalPath := seedImportJournalPath(repoShallowPath)
	var lockFile *os.File
	for attempt := 0; attempt < 2; attempt++ {
		lockFile, err = os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			break
		}
		if !os.IsExist(err) {
			return err
		}
		if attempt == 0 {
			recovered, rErr := tryRecoverInterruptedSeedImport(ctx, repoDir, repoShallowPath, lockPath)
			if rErr != nil {
				return fmt.Errorf("recover interrupted seed import: %w", rErr)
			}
			if recovered {
				continue
			}
		}
		return fmt.Errorf("fatal: Unable to create '%s': File exists.: %w", lockPath, err)
	}
	releaseActive := markSeedImportActive(repoShallowPath)
	defer releaseActive()
	lockHeld := true
	journalWritten := false
	rollbackOK := true
	defer func() {
		if lockFile != nil {
			_ = lockFile.Close()
		}
		if journalWritten && rollbackOK {
			_ = os.Remove(journalPath)
		}
		if lockHeld && rollbackOK {
			_ = os.Remove(lockPath)
		}
	}()

	repoShallowSet, repoShallowExisted, err := readShallowSetFile(repoShallowPath)
	if err != nil {
		return err
	}
	if requireShallow && !repoShallowExisted {
		return errRepoNoLongerShallow
	}
	needReconcile := repoShallowExisted || len(seedShallowSet) > 0
	var (
		preImportShallow map[string]struct{}
		nextShallow      map[string]struct{}
		preChanged       bool
		postChanged      bool
	)
	shallowSetChanged := func(a, b map[string]struct{}) bool {
		if len(a) != len(b) {
			return true
		}
		for sha := range a {
			if _, ok := b[sha]; !ok {
				return true
			}
		}
		return false
	}
	writeShallowSnapshot := func(set map[string]struct{}) error {
		return writeShallowSnapshotFile(repoShallowPath, set)
	}
	if needReconcile {
		// Check every existing destination shallow marker independently of seed
		// membership so markers whose missing parents arrive via another ref
		// (or when the child itself was a seed boundary) are still cleared.
		repoMarkerParents := make(map[string][]string, len(repoShallowSet))
		var externalParents []string
		for sha := range seedParents {
			if _, isSeedShallow := seedShallowSet[sha]; !isSeedShallow {
				continue
			}
			for _, p := range seedParents[sha] {
				if _, inSeed := seedCommitSet[p]; !inSeed {
					externalParents = append(externalParents, p)
				}
			}
		}
		for sha := range repoShallowSet {
			parents, ok := seedParents[sha]
			if !ok {
				rawParents, rErr := readCommitParentsRaw(ctx, repoDir, sha)
				if rErr != nil {
					return rErr
				}
				parents = rawParents
			}
			repoMarkerParents[sha] = parents
			for _, p := range parents {
				if _, inSeed := seedCommitSet[p]; !inSeed {
					externalParents = append(externalParents, p)
				}
			}
		}
		parentExists, pErr := batchCheckCommitsExist(ctx, repoDir, externalParents)
		if pErr != nil {
			return pErr
		}
		hasParent := func(p string) bool {
			if _, inSeed := seedCommitSet[p]; inSeed {
				return true
			}
			return parentExists[p]
		}
		// Phase 1 shallow set: union of existing markers + any new boundaries
		// required by the incoming pack (never exposes a commit without its boundary).
		preImportShallow = make(map[string]struct{}, len(repoShallowSet)+len(seedShallowSet))
		for sha := range repoShallowSet {
			preImportShallow[sha] = struct{}{}
		}
		for sha, parents := range seedParents {
			if _, isSeedShallow := seedShallowSet[sha]; !isSeedShallow {
				continue
			}
			for _, p := range parents {
				if !hasParent(p) {
					preImportShallow[sha] = struct{}{}
					break
				}
			}
		}
		// Phase 2 shallow set: remove destination markers only when ALL of their
		// raw parents exist locally or are guaranteed to arrive with this pack.
		nextShallow = make(map[string]struct{}, len(preImportShallow))
		for sha := range preImportShallow {
			nextShallow[sha] = struct{}{}
		}
		for sha, parents := range repoMarkerParents {
			allPresent := true
			for _, p := range parents {
				if !hasParent(p) {
					allPresent = false
					break
				}
			}
			if allPresent {
				delete(nextShallow, sha)
			}
		}
		preChanged = shallowSetChanged(repoShallowSet, preImportShallow)
		postChanged = shallowSetChanged(preImportShallow, nextShallow)
		if preChanged || postChanged {
			// Record transaction state before Phase 1 / index-pack so a hard stop
			// anywhere before Phase 2 completion can recover shallow.lock and
			// reconcile markers against installed objects.
			if err := writeSeedImportJournal(journalPath, seedImportJournal{
				pid:          os.Getpid(),
				prevExisted:  repoShallowExisted,
				prevShallow:  sortedShallowKeys(repoShallowSet),
				preShallow:   sortedShallowKeys(preImportShallow),
				startedAtSec: time.Now().Unix(),
			}); err != nil {
				return err
			}
			journalWritten = true
		}
		if preChanged {
			if err := writeShallowSnapshot(preImportShallow); err != nil {
				return err
			}
		}
	}
	if err := lockFile.Close(); err != nil {
		lockFile = nil
		return err
	}
	lockFile = nil

	// Exclude commits whose full seed-visible ancestry is already present in
	// repoDir so successive 50/250/1250 seeds do not store duplicate overlapping
	// packs until repack.
	rollbackShallow := func(cause error) error {
		if preChanged {
			if rbErr := writeShallowSnapshot(repoShallowSet); rbErr != nil {
				rollbackOK = false
				return fmt.Errorf("%w (shallow rollback failed: %v)", cause, rbErr)
			}
		}
		return cause
	}
	allSeedCommits := sortedShallowKeys(seedCommitSet)
	existsInRepo, err := batchCheckCommitsExist(ctx, repoDir, allSeedCommits)
	if err != nil {
		return rollbackShallow(err)
	}
	hasFull := computeFullSeedAncestry(seedCommitSet, seedParents, existsInRepo)
	packInput, needPack := buildSeedPackInput(seedRefs, seedCommitSet, seedParents, hasFull)

	if needPack {
		// Stream objects directly from seedDir into repoDir via pack-objects |
		// index-pack so no Git file:// transport is required. New shallow boundaries
		// (preImportShallow) are already live, and old markers are only removed after
		// index-pack succeeds.
		runCtx, cancel := withDefaultTimeout(ctx, defaultGitCommandTimeout)
		defer cancel()
		packArgs := []string{"-C", seedDir, "pack-objects", "--revs", "--stdout", "-q"}
		packCmd := exec.CommandContext(runCtx, "git", packArgs...)
		packCmd.Env = gitEnvNonInteractive()
		configureProcessGroup(packCmd)
		packCmd.Stdin = strings.NewReader(packInput)
		var packStderr limitedBuffer
		packStderr.limit = maxGitStderrBytes
		packCmd.Stderr = &packStderr
		packStdout, err := packCmd.StdoutPipe()
		if err != nil {
			return rollbackShallow(err)
		}

		idxCmd := exec.CommandContext(runCtx, "git", "-C", repoDir, "index-pack", "--stdin")
		idxCmd.Env = gitEnvNonInteractive()
		configureProcessGroup(idxCmd)
		idxCmd.Stdin = packStdout
		var idxStdout bytes.Buffer
		var idxStderr limitedBuffer
		idxStderr.limit = maxGitStderrBytes
		idxCmd.Stdout = &idxStdout
		idxCmd.Stderr = &idxStderr

		if err := packCmd.Start(); err != nil {
			_ = packStdout.Close()
			return rollbackShallow(err)
		}
		if err := idxCmd.Start(); err != nil {
			_ = packStdout.Close()
			_ = packCmd.Process.Kill()
			_ = packCmd.Wait()
			return rollbackShallow(err)
		}
		// Close the parent's read end so pack-objects receives SIGPIPE instead of
		// blocking on a full pipe if index-pack exits early.
		_ = packStdout.Close()

		idxErr := idxCmd.Wait()
		if idxErr != nil {
			if packCmd.Process != nil {
				_ = packCmd.Process.Kill()
			}
			_ = packCmd.Wait()
			if runCtx.Err() != nil {
				return rollbackShallow(fmt.Errorf("git index-pack: %w: %w: %s", runCtx.Err(), idxErr, strings.TrimSpace(idxStderr.String())))
			}
			return rollbackShallow(fmt.Errorf("git index-pack: %w: %s", idxErr, strings.TrimSpace(idxStderr.String())))
		}
		if packErr := packCmd.Wait(); packErr != nil {
			if runCtx.Err() != nil {
				return rollbackShallow(fmt.Errorf("git pack-objects: %w: %w: %s", runCtx.Err(), packErr, strings.TrimSpace(packStderr.String())))
			}
			return rollbackShallow(fmt.Errorf("git pack-objects: %w: %s", packErr, strings.TrimSpace(packStderr.String())))
		}
	}

	// Phase 2: remove old shallow markers now that their parents are visible.
	if postChanged {
		if err := writeShallowSnapshot(nextShallow); err != nil {
			return err
		}
	}
	if journalWritten {
		_ = os.Remove(journalPath)
		journalWritten = false
	}
	_ = os.Remove(lockPath)
	lockHeld = false
	return nil
}

func seedBoundedRefsIntoShallowRepo(ctx context.Context, repoDir string, depth int, refs ...string) error {
	if depth <= 0 || len(refs) == 0 {
		return nil
	}
	seedDir, err := os.MkdirTemp("", "treedb-base-seed-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(seedDir) }()

	if _, err := runGitCommand(ctx, seedDir, "init", "--bare"); err != nil {
		return err
	}
	if err := copyGitConfigForBareSeed(ctx, repoDir, seedDir); err != nil {
		return err
	}
	depthFlag := fmt.Sprintf("--depth=%d", depth)
	seedRefs := make([]string, 0, len(refs))
	fetchArgs := make([]string, 0, 4+len(refs))
	fetchArgs = append(fetchArgs, "fetch", "--no-tags", depthFlag, "origin")
	for i, ref := range refs {
		seedRef := fmt.Sprintf("refs/heads/seed-%d", i)
		seedRefs = append(seedRefs, seedRef)
		fetchArgs = append(fetchArgs, ref+":"+seedRef)
	}
	// Run the origin fetch with repoDir as working directory while selecting
	// seedDir via --git-dir so relative transport paths (e.g. core.sshCommand
	// referencing ./deploy_key) still resolve against repoDir. Enforce a
	// temp-storage byte budget independently of commit depth.
	seedCtx := withIsolatedSeedGitConfig(ctx, seedDir)
	fetchCtx, fetchCancel := context.WithCancel(seedCtx)
	var quotaExceeded atomic.Bool
	var quotaObserved atomic.Int64
	quotaDone := make(chan struct{})
	budget := maxSeedTempBytes
	pollInterval := seedTempQuotaPollInterval
	if budget > 0 {
		if pollInterval <= 0 {
			pollInterval = 100 * time.Millisecond
		}
		go func() {
			defer close(quotaDone)
			ticker := time.NewTicker(pollInterval)
			defer ticker.Stop()
			for {
				select {
				case <-fetchCtx.Done():
					return
				case <-ticker.C:
					if sz := seedDirSizeBytes(seedDir); sz > budget {
						quotaObserved.Store(sz)
						quotaExceeded.Store(true)
						fetchCancel()
						return
					}
				}
			}
		}()
	} else {
		close(quotaDone)
	}
	_, fetchErr := runGitFetchFn(fetchCtx, repoDir, fetchArgs...)
	fetchCancel()
	<-quotaDone
	if quotaExceeded.Load() {
		return fmt.Errorf("%w: seed temp dir reached %d bytes (limit %d)", errSeedQuotaExceeded, quotaObserved.Load(), budget)
	}
	if budget > 0 {
		if sz := seedDirSizeBytes(seedDir); sz > budget {
			return fmt.Errorf("%w: seed temp dir reached %d bytes (limit %d)", errSeedQuotaExceeded, sz, budget)
		}
	}
	if fetchErr != nil {
		return fetchErr
	}
	if err := importSeedObjectsIntoRepoOpts(ctx, seedDir, repoDir, seedRefs, true); err != nil {
		if errors.Is(err, errRepoNoLongerShallow) {
			return err
		}
		return fmt.Errorf("%w: %w", errSeedImportFailed, err)
	}
	return nil
}

func ensureBaseCommitAvailableWithRef(ctx context.Context, repoDir, baseNorm, baseRef string) error {
	if _, err := runGitCommand(ctx, repoDir, "cat-file", "-e", baseNorm+"^{commit}"); err != nil {
		// Best-effort direct fetch of baseSHA (validated 40-char hex).
		_, fetchErr := runGitFetchFn(ctx, repoDir, "fetch", "--no-tags", "origin", baseNorm)
		if _, vErr := runGitCommand(ctx, repoDir, "cat-file", "-e", baseNorm+"^{commit}"); vErr != nil {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
			// If direct SHA fetch was rejected (not a transient infra/timeout failure)
			// and a validated target branch ref was provided (managed mirrors), fetch
			// that branch into FETCH_HEAD and verify the original pinned baseNorm.
			if fetchErr != nil && !IsRetryableInfraError(fetchErr) {
				if targetRef, ok := normalizeGitBranchRef(baseRef); ok {
					shallowPath, sPathErr := resolveGitShallowFilePathErr(ctx, repoDir)
					if sPathErr != nil {
						return fmt.Errorf("autoreview: base commit %s not available locally: %w (shallow lookup failed: %w)", baseNorm, vErr, sPathErr)
					}
					isShallow := false
					if _, statErr := os.Stat(shallowPath); statErr == nil {
						isShallow = true
					} else if !os.IsNotExist(statErr) {
						return fmt.Errorf("autoreview: base commit %s not available locally: %w (shallow stat failed: %w)", baseNorm, vErr, statErr)
					}
					if !isShallow {
						_, refErr := runGitFetchFn(ctx, repoDir, "fetch", "--no-tags", "origin", targetRef)
						if _, vErr2 := runGitCommand(ctx, repoDir, "cat-file", "-e", baseNorm+"^{commit}"); vErr2 == nil {
							return nil
						} else if refErr != nil && IsRetryableInfraError(refErr) {
							return fmt.Errorf("autoreview: base commit %s not available locally: %w (branch fetch failed: %w)", baseNorm, vErr2, refErr)
						}
					} else {
						// Always fetch moving target refs through an isolated bare seed repo
						// with absolute --depth limits and import via --update-shallow so:
						// (1) neither an unseen branch nor a mid-loop force-push can trigger
						// an unbounded history transfer, and (2) the shared mirror's existing
						// deepened history is never shortened.
						for _, absDepth := range []int{50, 250, 1250} {
							if cErr := ctx.Err(); cErr != nil {
								return cErr
							}
							if seedErr := seedBoundedRefsIntoShallowRepo(ctx, repoDir, absDepth, targetRef); seedErr != nil {
								if cErr := ctx.Err(); cErr != nil {
									return cErr
								}
								if errors.Is(seedErr, errRepoNoLongerShallow) {
									// Mirror became complete concurrently; verify locally or fetch directly.
									if _, vErr2 := runGitCommand(ctx, repoDir, "cat-file", "-e", baseNorm+"^{commit}"); vErr2 == nil {
										return nil
									}
									_, refErr := runGitFetchFn(ctx, repoDir, "fetch", "--no-tags", "origin", targetRef)
									if _, vErr2 := runGitCommand(ctx, repoDir, "cat-file", "-e", baseNorm+"^{commit}"); vErr2 == nil {
										return nil
									} else if refErr != nil && IsRetryableInfraError(refErr) {
										return fmt.Errorf("autoreview: base commit %s not available locally: %w (branch fetch failed: %w)", baseNorm, vErr2, refErr)
									}
									break
								}
								if IsRetryableInfraError(seedErr) || errors.Is(seedErr, errSeedImportFailed) || errors.Is(seedErr, errSeedQuotaExceeded) {
									return fmt.Errorf("autoreview: base commit %s not available locally: %w (branch seed failed: %w)", baseNorm, vErr, seedErr)
								}
								break
							}
							if _, vErr2 := runGitCommand(ctx, repoDir, "cat-file", "-e", baseNorm+"^{commit}"); vErr2 == nil {
								return nil
							}
						}
					}
				}
			}
			if fetchErr != nil {
				return fmt.Errorf("autoreview: base commit %s not available locally: %w (fetch failed: %w)", baseNorm, vErr, fetchErr)
			}
			return fmt.Errorf("autoreview: base commit %s not available locally: %w", baseNorm, vErr)
		}
	}
	return nil
}

// DiffHunk represents one unified diff hunk range on the old (base) and new (head) sides.
type DiffHunk struct {
	OldStart int
	OldCount int
	NewStart int
	NewCount int
}

// ContainsNewLine reports whether 1-based line on the right (head) side falls
// inside an added or modified hunk. Pure-deletion hunks (+start,0, i.e.
// NewCount == 0) are NOT inline-commentable on side="RIGHT" and always return false.
func (h DiffHunk) ContainsNewLine(line int) bool {
	return h.NewCount > 0 && line >= h.NewStart && line < h.NewStart+h.NewCount
}

// IsValidCommitSHA reports whether sha is a strict 40-character hexadecimal git commit SHA.
func IsValidCommitSHA(sha string) bool {
	if len(sha) != 40 {
		return false
	}
	for i := 0; i < len(sha); i++ {
		c := sha[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func normalizeCommitSHA(label, sha string) (string, error) {
	if !IsValidCommitSHA(sha) {
		return "", fmt.Errorf("autoreview: invalid %s %q (expected 40-char hex SHA)", label, sha)
	}
	return strings.ToLower(sha), nil
}

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = gitCmdWaitDelay
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

func withDefaultTimeout(ctx context.Context, fallback time.Duration) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, fallback)
}

var repoLocalGitEnvKeys = map[string]struct{}{
	"GIT_DIR":                          {},
	"GIT_WORK_TREE":                    {},
	"GIT_INDEX_FILE":                   {},
	"GIT_OBJECT_DIRECTORY":             {},
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": {},
	"GIT_COMMON_DIR":                   {},
	"GIT_NAMESPACE":                    {},
	"GIT_SUPER_PREFIX":                 {},
	"GIT_PREFIX":                       {},
	"GIT_SHALLOW_FILE":                 {},
	"GIT_GRAFT_FILE":                   {},
	"GIT_REPLACE_REF_BASE":             {},
	"GIT_NO_REPLACE_OBJECTS":           {},
	"GIT_TERMINAL_PROMPT":              {},
}

func gitEnvNonInteractive() []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		key, _, hasEq := strings.Cut(kv, "=")
		if !hasEq {
			continue
		}
		if _, strip := repoLocalGitEnvKeys[strings.ToUpper(strings.TrimSpace(key))]; strip {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1")
}

func gitEnvForIsolatedSeedConfig() []string {
	base := gitEnvNonInteractive()
	out := make([]string, 0, len(base)+2)
	for _, kv := range base {
		key, _, hasEq := strings.Cut(kv, "=")
		if !hasEq {
			continue
		}
		upper := strings.ToUpper(strings.TrimSpace(key))
		if upper == "GIT_CONFIG" ||
			upper == "GIT_CONFIG_GLOBAL" ||
			upper == "GIT_CONFIG_SYSTEM" ||
			upper == "GIT_CONFIG_NOSYSTEM" ||
			upper == "GIT_CONFIG_PARAMETERS" ||
			upper == "GIT_CONFIG_COUNT" ||
			strings.HasPrefix(upper, "GIT_CONFIG_KEY_") ||
			strings.HasPrefix(upper, "GIT_CONFIG_VALUE_") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
}

func gitEnvWithoutKey(base []string, dropKey string) []string {
	dropUpper := strings.ToUpper(dropKey)
	out := make([]string, 0, len(base))
	for _, kv := range base {
		key, _, hasEq := strings.Cut(kv, "=")
		if !hasEq {
			continue
		}
		if strings.ToUpper(strings.TrimSpace(key)) == dropUpper {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func runGitCommand(ctx context.Context, repoDir string, args ...string) ([]byte, error) {
	runCtx, cancel := withDefaultTimeout(ctx, defaultGitCommandTimeout)
	defer cancel()

	var cmd *exec.Cmd
	if gitDir := isolatedSeedGitDir(ctx); gitDir != "" {
		fullArgs := make([]string, 0, len(args)+1)
		fullArgs = append(fullArgs, "--git-dir="+gitDir)
		fullArgs = append(fullArgs, args...)
		cmd = exec.CommandContext(runCtx, "git", fullArgs...)
		cmd.Dir = repoDir
	} else {
		fullArgs := make([]string, 0, len(args)+2)
		fullArgs = append(fullArgs, "-C", repoDir)
		fullArgs = append(fullArgs, args...)
		cmd = exec.CommandContext(runCtx, "git", fullArgs...)
	}
	if isIsolatedSeedGitConfig(ctx) {
		cmd.Env = gitEnvForIsolatedSeedConfig()
	} else if shouldUnsetGitConfigEnv(ctx) {
		cmd.Env = gitEnvWithoutKey(gitEnvNonInteractive(), "GIT_CONFIG")
	} else {
		cmd.Env = gitEnvNonInteractive()
	}
	configureProcessGroup(cmd)

	var stdout bytes.Buffer
	stderr := &limitedBuffer{limit: maxGitStderrBytes}
	cmd.Stdout = &stdout
	cmd.Stderr = stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if runCtx.Err() != nil {
			if msg != "" {
				return nil, fmt.Errorf("git %s: %w: %w: %s", strings.Join(args, " "), runCtx.Err(), err, msg)
			}
			return nil, fmt.Errorf("git %s: %w: %w", strings.Join(args, " "), runCtx.Err(), err)
		}
		if msg != "" {
			return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

// FetchPRHead safely fetches refs/pull/<prNumber>/head into refs/treedb-pr/<prNumber>
// without touching HEAD or the checked-out working tree, then verifies both
// headSHA and baseSHA exist locally and that refs/treedb-pr/<prNumber> matches headSHA.
func FetchPRHead(ctx context.Context, repoDir string, prNumber int, baseSHA, headSHA string) error {
	return fetchPRHeadWithRetry(ctx, repoDir, prNumber, baseSHA, headSHA, nil, false)
}

func validateFetchPRHeadArgs(repoDir string, prNumber int, baseSHA, headSHA string) (cleanDir, baseNorm, headNorm string, err error) {
	repoDir = strings.TrimSpace(repoDir)
	if repoDir == "" {
		return "", "", "", errors.New("autoreview: repoDir is required")
	}
	if strings.HasPrefix(repoDir, "-") {
		return "", "", "", fmt.Errorf("autoreview: invalid repoDir %q", repoDir)
	}
	if prNumber <= 0 {
		return "", "", "", fmt.Errorf("autoreview: pr_number must be > 0, got %d", prNumber)
	}
	baseNorm, err = normalizeCommitSHA("base_sha", baseSHA)
	if err != nil {
		return "", "", "", err
	}
	headNorm, err = normalizeCommitSHA("head_sha", headSHA)
	if err != nil {
		return "", "", "", err
	}
	return repoDir, baseNorm, headNorm, nil
}

func fetchPRHeadOnce(ctx context.Context, repoDir string, prNumber int, baseRef, baseNorm, headNorm string) (string, error) {
	localRef := fmt.Sprintf("refs/treedb-pr/%d", prNumber)
	refspec := fmt.Sprintf("+refs/pull/%d/head:%s", prNumber, localRef)

	if _, err := runGitCommand(ctx, repoDir, "fetch", "--no-tags", "origin", refspec); err != nil {
		return "", fmt.Errorf("autoreview: fetch PR #%d: %w", prNumber, err)
	}

	resolvedBytes, err := runGitCommand(ctx, repoDir, "rev-parse", "--verify", localRef+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("autoreview: resolve %s: %w", localRef, err)
	}
	resolved := strings.ToLower(strings.TrimSpace(string(resolvedBytes)))
	if resolved != headNorm {
		return resolved, fmt.Errorf("%w: %s resolved to %s, expected %s", ErrHeadSHAMismatch, localRef, resolved, headNorm)
	}

	if _, err := runGitCommand(ctx, repoDir, "cat-file", "-e", headNorm+"^{commit}"); err != nil {
		return resolved, fmt.Errorf("autoreview: verify head commit %s: %w", headNorm, err)
	}

	if err := ensureBaseCommitAvailableWithRef(ctx, repoDir, baseNorm, baseRef); err != nil {
		return resolved, err
	}
	return resolved, nil
}

// fetchPRHeadWithRetry wraps fetchPRHeadOnce with bounded retries for GitHub
// refs/pull/<N>/head propagation lag (both stale SHA on synchronize and missing
// ref on opened). When allowDirectFallback is true and refs/pull/<N>/head still
// resolves to a strict ancestor of headSHA after retries, it fetches the
// validated 40-char commit SHA directly and updates refs/treedb-pr/<N>.
// If headSHA is already a strict ancestor of the fetched PR ref, it returns
// immediately with ErrHeadSHAMismatch wrapping errHeadSHASuperseded.
func fetchPRHeadWithRetry(ctx context.Context, repoDir string, prNumber int, baseSHA, headSHA string, delays []time.Duration, allowDirectFallback bool) error {
	return fetchPRHeadWithRetryAndBaseRef(ctx, repoDir, prNumber, "", baseSHA, headSHA, delays, allowDirectFallback)
}

func fetchPRHeadWithRetryAndBaseRef(ctx context.Context, repoDir string, prNumber int, baseRef, baseSHA, headSHA string, delays []time.Duration, allowDirectFallback bool) error {
	cleanDir, baseNorm, headNorm, err := validateFetchPRHeadArgs(repoDir, prNumber, baseSHA, headSHA)
	if err != nil {
		return err
	}

	localRef := fmt.Sprintf("refs/treedb-pr/%d", prNumber)
	var (
		lastErr      error
		lastResolved string
	)
	for attempt := 0; attempt <= len(delays); attempt++ {
		resolved, fErr := fetchPRHeadOnce(ctx, cleanDir, prNumber, baseRef, baseNorm, headNorm)
		if fErr == nil {
			return nil
		}
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		lastErr = fErr
		lastResolved = resolved

		isMismatch := errors.Is(fErr, ErrHeadSHAMismatch)
		isMissing := isMissingRemotePRRefErr(fErr)
		if !isMismatch && !isMissing {
			return fErr
		}

		if isMismatch && resolved != "" && isCommitStrictAncestor(ctx, cleanDir, headNorm, resolved) {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
			return fmt.Errorf("%w: %w: %s resolved to %s, expected %s", ErrHeadSHAMismatch, errHeadSHASuperseded, localRef, resolved, headNorm)
		}
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}

		if attempt < len(delays) {
			if sErr := fetchPRHeadSleepFn(ctx, delays[attempt]); sErr != nil {
				return sErr
			}
		}
	}

	// After retries, if refs/pull/<N>/head is still lagging strictly behind a
	// fast-forward expected head_sha, fall back to a validated direct SHA fetch.
	if allowDirectFallback && errors.Is(lastErr, ErrHeadSHAMismatch) && lastResolved != "" {
		_, fetchErr := runGitCommand(ctx, cleanDir, "fetch", "--no-tags", "origin", headNorm)
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		if isCommitStrictAncestor(ctx, cleanDir, lastResolved, headNorm) {
			if _, err := runGitCommand(ctx, cleanDir, "update-ref", localRef, headNorm, lastResolved); err != nil {
				if cErr := ctx.Err(); cErr != nil {
					return cErr
				}
				// Concurrent worker may have already moved localRef; re-read instead
				// of overwriting a newer commit backward.
				resolvedBytes, rErr := runGitCommand(ctx, cleanDir, "rev-parse", "--verify", localRef+"^{commit}")
				if rErr != nil {
					return fmt.Errorf("autoreview: update %s to %s: %w", localRef, headNorm, err)
				}
				current := strings.ToLower(strings.TrimSpace(string(resolvedBytes)))
				if current == headNorm {
					return ensureBaseCommitAvailableWithRef(ctx, cleanDir, baseNorm, baseRef)
				}
				if isCommitStrictAncestor(ctx, cleanDir, headNorm, current) {
					if cErr := ctx.Err(); cErr != nil {
						return cErr
					}
					return fmt.Errorf("%w: %w: %s resolved to %s, expected %s", ErrHeadSHAMismatch, errHeadSHASuperseded, localRef, current, headNorm)
				}
				if cErr := ctx.Err(); cErr != nil {
					return cErr
				}
				return fmt.Errorf("%w: %s resolved to %s, expected %s", ErrHeadSHAMismatch, localRef, current, headNorm)
			}
			return ensureBaseCommitAvailableWithRef(ctx, cleanDir, baseNorm, baseRef)
		}
		if cErr := ctx.Err(); cErr != nil {
			return cErr
		}
		if fetchErr != nil && IsRetryableInfraError(fetchErr) {
			return fmt.Errorf("autoreview: fetch head %s directly: %w", headNorm, fetchErr)
		}
	}

	return lastErr
}

func resolveGitShallowFilePathErr(ctx context.Context, repoDir string) (string, error) {
	out, err := runGitCommand(ctx, repoDir, "rev-parse", "--git-path", "shallow")
	if err != nil {
		return "", err
	}
	p := strings.TrimSpace(string(out))
	if p == "" {
		return "", errors.New("git rev-parse --git-path shallow returned empty path")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(repoDir, p)
	}
	return p, nil
}

func resolveGitShallowFilePath(ctx context.Context, repoDir string) string {
	p, err := resolveGitShallowFilePathErr(ctx, repoDir)
	if err != nil {
		return ""
	}
	return p
}

func normalizeGitBranchRef(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "refs/heads/")
	if s == "" || s == "@" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") || strings.HasSuffix(s, ".") || strings.HasSuffix(s, ".lock") {
		return "", false
	}
	if strings.Contains(s, "..") || strings.Contains(s, "@{") || strings.Contains(s, "//") {
		return "", false
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) {
			return "", false
		}
	}
	for _, part := range strings.Split(s, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return "", false
		}
	}
	return "refs/heads/" + s, true
}

func missingRemoteRefFromError(msg string) (string, bool) {
	const marker = "couldn't find remote ref "
	lower := strings.ToLower(msg)
	if idx := strings.LastIndex(lower, marker); idx >= 0 {
		rest := strings.TrimSpace(msg[idx+len(marker):])
		if fields := strings.Fields(rest); len(fields) > 0 {
			ref := strings.Trim(fields[0], "'\"")
			if src, _, ok := strings.Cut(ref, ":"); ok {
				ref = strings.TrimPrefix(src, "+")
			}
			return ref, true
		}
		return "", true
	}
	if strings.Contains(lower, "no such ref was fetched") {
		return "", true
	}
	return "", false
}

// deepenManagedMirrorForMergeBase progressively deepens a daemon-managed shallow
// mirror within a bounded commit budget when ResolveUniqueMergeBase reports
// search.ErrShallowHistoryUncertain, then re-runs strict unique merge-base
// verification on the original pinned SHAs. It never mutates HEAD, the working
// tree, or refs/treedb-pr/<N>, and stays fail-closed if history remains
// ambiguous or shallow after the budget is exhausted.
func deepenManagedMirrorForMergeBase(ctx context.Context, repoDir string, prNumber int, baseRef, baseNorm, headNorm string) (string, error) {
	cleanDir, baseNorm, headNorm, err := validateFetchPRHeadArgs(repoDir, prNumber, baseNorm, headNorm)
	if err != nil {
		return "", err
	}
	targetBranchRef, hasTargetBranchRef := normalizeGitBranchRef(baseRef)
	if !hasTargetBranchRef {
		if symOut, symErr := runGitCommand(ctx, cleanDir, "symbolic-ref", "-q", "HEAD"); symErr == nil {
			targetBranchRef, hasTargetBranchRef = normalizeGitBranchRef(strings.TrimSpace(string(symOut)))
		}
	}
	shallowPath := resolveGitShallowFilePath(ctx, cleanDir)
	var lastErr error
	var deferredMissingPRErr error
	cumulativeDepth := 0
	for _, step := range managedMirrorDeepenSteps {
		if cErr := ctx.Err(); cErr != nil {
			return "", cErr
		}
		if step <= 0 {
			continue
		}
		cumulativeDepth += step
		var (
			beforeShallow []byte
			beforeErr     error
		)
		if shallowPath != "" {
			beforeShallow, beforeErr = os.ReadFile(shallowPath)
			if os.IsNotExist(beforeErr) {
				return search.ResolveUniqueMergeBase(ctx, cleanDir, baseNorm, headNorm)
			}
		}

		deepenFlag := fmt.Sprintf("--deepen=%d", step)
		var retryableFetchErr error
		var seedImportErr error
		usedSeedFallback := false
		if _, fErr := runGitFetchFn(ctx, cleanDir, "fetch", "--no-tags", deepenFlag, "origin", baseNorm, headNorm); fErr != nil {
			if cErr := ctx.Err(); cErr != nil {
				return "", cErr
			}
			if IsRetryableInfraError(fErr) {
				return "", fmt.Errorf("autoreview: deepen managed mirror %s: %w", cleanDir, fErr)
			}
			// Fall back to fetching moving refs with an absolute --depth bound in an
			// isolated bare seed repo (imported via --update-shallow without
			// shortening existing mirror history) so a force-push or diverged tip
			// can never bypass the depth budget when the remote forbids direct SHA wants.
			usedSeedFallback = true
			prRef := fmt.Sprintf("refs/pull/%d/head", prNumber)
			fallbackRefs := []string{prRef}
			if hasTargetBranchRef {
				fallbackRefs = []string{targetBranchRef, prRef}
			}
			if dErr := seedBoundedRefsIntoShallowRepo(ctx, cleanDir, cumulativeDepth, fallbackRefs...); dErr != nil {
				if cErr := ctx.Err(); cErr != nil {
					return "", cErr
				}
				if errors.Is(dErr, errSeedQuotaExceeded) {
					return "", fmt.Errorf("autoreview: deepen managed mirror %s: %w", cleanDir, dErr)
				}
				if errors.Is(dErr, errRepoNoLongerShallow) {
					// Mirror became complete concurrently; jump straight to verification.
					if retryMB, retryErr := search.ResolveUniqueMergeBase(ctx, cleanDir, baseNorm, headNorm); retryErr == nil {
						return retryMB, nil
					} else {
						return "", retryErr
					}
				}
				if errors.Is(dErr, errSeedImportFailed) {
					seedImportErr = dErr
				}
				errMsg := dErr.Error()
				if missingRef, isMissing := missingRemoteRefFromError(errMsg); hasTargetBranchRef && isMissing {
					// One of the combined refs is missing on origin; extract the
					// missing ref from the git diagnostic (not the full wrapped
					// command string) and fetch only the surviving ref within the
					// same absolute depth bound before generic retry classification.
					survivingRef := targetBranchRef
					if missingRef == targetBranchRef {
						survivingRef = prRef
					} else if IsRetryableInfraError(dErr) {
						// Preserve a transient missing refs/pull/<N>/head error across
						// remaining deepen steps so target-only deepening still gets
						// the full depth budget before failing retryably.
						deferredMissingPRErr = dErr
					}
					if sErr := seedBoundedRefsIntoShallowRepo(ctx, cleanDir, cumulativeDepth, survivingRef); sErr != nil {
						if cErr := ctx.Err(); cErr != nil {
							return "", cErr
						}
						if errors.Is(sErr, errSeedQuotaExceeded) {
							return "", fmt.Errorf("autoreview: deepen managed mirror %s: %w", cleanDir, sErr)
						}
						if errors.Is(sErr, errRepoNoLongerShallow) {
							if retryMB, retryErr := search.ResolveUniqueMergeBase(ctx, cleanDir, baseNorm, headNorm); retryErr == nil {
								return retryMB, nil
							} else {
								return "", retryErr
							}
						}
						if errors.Is(sErr, errSeedImportFailed) {
							seedImportErr = sErr
						}
						if missingRef == "" && survivingRef == targetBranchRef {
							if s2Err := seedBoundedRefsIntoShallowRepo(ctx, cleanDir, cumulativeDepth, prRef); s2Err != nil {
								if cErr := ctx.Err(); cErr != nil {
									return "", cErr
								}
								if errors.Is(s2Err, errSeedQuotaExceeded) {
									return "", fmt.Errorf("autoreview: deepen managed mirror %s: %w", cleanDir, s2Err)
								}
								if errors.Is(s2Err, errRepoNoLongerShallow) {
									if retryMB, retryErr := search.ResolveUniqueMergeBase(ctx, cleanDir, baseNorm, headNorm); retryErr == nil {
										return retryMB, nil
									} else {
										return "", retryErr
									}
								}
								if errors.Is(s2Err, errSeedImportFailed) {
									seedImportErr = s2Err
								}
								if IsRetryableInfraError(s2Err) {
									retryableFetchErr = s2Err
								}
							}
						} else if IsRetryableInfraError(sErr) {
							retryableFetchErr = sErr
						}
					}
				} else if IsRetryableInfraError(dErr) {
					retryableFetchErr = dErr
				} else if hasTargetBranchRef {
					// Non-retryable combined failure: try target branch once on its own.
					if tErr := seedBoundedRefsIntoShallowRepo(ctx, cleanDir, cumulativeDepth, targetBranchRef); tErr != nil {
						if cErr := ctx.Err(); cErr != nil {
							return "", cErr
						}
						if errors.Is(tErr, errSeedQuotaExceeded) {
							return "", fmt.Errorf("autoreview: deepen managed mirror %s: %w", cleanDir, tErr)
						}
						if errors.Is(tErr, errRepoNoLongerShallow) {
							if retryMB, retryErr := search.ResolveUniqueMergeBase(ctx, cleanDir, baseNorm, headNorm); retryErr == nil {
								return retryMB, nil
							} else {
								return "", retryErr
							}
						}
						if errors.Is(tErr, errSeedImportFailed) {
							seedImportErr = tErr
						}
						if IsRetryableInfraError(tErr) {
							retryableFetchErr = tErr
						}
					}
				}
			}
		}
		if cErr := ctx.Err(); cErr != nil {
			return "", cErr
		}

		mb, mbErr := search.ResolveUniqueMergeBase(ctx, cleanDir, baseNorm, headNorm)
		if mbErr == nil {
			return mb, nil
		}
		if !errors.Is(mbErr, search.ErrShallowHistoryUncertain) {
			return "", mbErr
		}
		if seedImportErr != nil {
			return "", fmt.Errorf("autoreview: deepen managed mirror %s: %w", cleanDir, seedImportErr)
		}
		lastErr = mbErr

		if shallowPath != "" {
			afterShallow, afterErr := os.ReadFile(shallowPath)
			if os.IsNotExist(afterErr) {
				// Concurrent unshallowing may have completed after the check above;
				// re-verify once before returning.
				if retryMB, retryErr := search.ResolveUniqueMergeBase(ctx, cleanDir, baseNorm, headNorm); retryErr == nil {
					return retryMB, nil
				} else {
					return "", retryErr
				}
			}
			if !usedSeedFallback && beforeErr == nil && afterErr == nil && bytes.Equal(beforeShallow, afterShallow) {
				if retryableFetchErr != nil {
					return "", fmt.Errorf("autoreview: deepen managed mirror %s: %w", cleanDir, retryableFetchErr)
				}
				break
			}
		}
		if retryableFetchErr != nil {
			return "", fmt.Errorf("autoreview: deepen managed mirror %s: %w", cleanDir, retryableFetchErr)
		}
	}
	if deferredMissingPRErr != nil {
		return "", fmt.Errorf("autoreview: deepen managed mirror %s: %w", cleanDir, deferredMissingPRErr)
	}
	if lastErr != nil {
		return "", lastErr
	}
	return search.ResolveUniqueMergeBase(ctx, cleanDir, baseNorm, headNorm)
}

// GetDiffHunks streams unified zero-context diff headers from the merge-base of
// baseSHA and headSHA, retaining only file paths and hunk intervals within
// bounded memory (DefaultMaxDiffHunkFiles / DefaultMaxDiffHunks). If the patch
// exceeds metadata bounds, remaining files are omitted so findings outside the
// retained hunk index fall back safely to body-only placement.
func GetDiffHunks(ctx context.Context, repoDir, baseSHA, headSHA string) (map[string][]DiffHunk, error) {
	return getDiffHunksBounded(ctx, repoDir, baseSHA, headSHA, DefaultMaxDiffHunkFiles, DefaultMaxDiffHunks, true)
}

// GetDirectDiffHunks streams unified zero-context diff headers directly between
// the already-verified commit pair (baseSHA, headSHA) without recomputing merge-base.
func GetDirectDiffHunks(ctx context.Context, repoDir, baseSHA, headSHA string) (map[string][]DiffHunk, error) {
	return getDiffHunksBounded(ctx, repoDir, baseSHA, headSHA, DefaultMaxDiffHunkFiles, DefaultMaxDiffHunks, false)
}

func getDiffHunksBounded(ctx context.Context, repoDir, baseSHA, headSHA string, maxFiles, maxHunks int, useMergeBase bool) (map[string][]DiffHunk, error) {
	repoDir = strings.TrimSpace(repoDir)
	if repoDir == "" || strings.HasPrefix(repoDir, "-") {
		return nil, fmt.Errorf("autoreview: invalid repoDir %q", repoDir)
	}
	baseNorm, err := normalizeCommitSHA("base_sha", baseSHA)
	if err != nil {
		return nil, err
	}
	headNorm, err := normalizeCommitSHA("head_sha", headSHA)
	if err != nil {
		return nil, err
	}

	parentCtx, parentCancel := withDefaultTimeout(ctx, defaultGitCommandTimeout)
	defer parentCancel()
	cmdCtx, cmdCancel := context.WithCancel(parentCtx)
	defer cmdCancel()

	args := []string{"-C", repoDir, "diff"}
	if useMergeBase {
		args = append(args, "--merge-base")
	}
	args = append(args, "-U0", "--no-color", "--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", baseNorm, headNorm, "--")
	cmd := exec.CommandContext(cmdCtx, "git", args...)
	cmd.Env = gitEnvNonInteractive()
	configureProcessGroup(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("autoreview: diff hunks stdout pipe: %w", err)
	}
	stderr := &limitedBuffer{limit: maxGitStderrBytes}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("autoreview: start git diff hunks: %w", err)
	}

	hunks, truncated, readErr := parseDiffHunksReader(stdoutPipe, maxFiles, maxHunks)
	if truncated {
		_ = stdoutPipe.Close()
		cmdCancel()
	}
	waitErr := cmd.Wait()
	if parentCtx.Err() != nil {
		return nil, parentCtx.Err()
	}
	if readErr != nil && !truncated {
		return nil, fmt.Errorf("autoreview: read diff hunks: %w", readErr)
	}
	if waitErr != nil && !truncated {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("autoreview: compute diff hunks: %w: %s", waitErr, msg)
		}
		return nil, fmt.Errorf("autoreview: compute diff hunks: %w", waitErr)
	}
	return hunks, nil
}

// ParseDiffHunks parses unified diff output into a map from normalized file path
// to its right-side DiffHunk intervals. Deleted files (+++ /dev/null) are omitted.
func ParseDiffHunks(diffText string) map[string][]DiffHunk {
	hunks, _, _ := parseDiffHunksReader(strings.NewReader(diffText), DefaultMaxDiffHunkFiles, DefaultMaxDiffHunks)
	return hunks
}

// parseDiffHunksReader incrementally scans unified diff lines from r without
// buffering patch bodies. Long non-header lines (e.g. minified files) are
// discarded in O(1) memory using bufio.Reader.ReadSlice.
func parseDiffHunksReader(r io.Reader, maxFiles, maxHunks int) (map[string][]DiffHunk, bool, error) {
	if maxFiles <= 0 {
		maxFiles = DefaultMaxDiffHunkFiles
	}
	if maxHunks <= 0 {
		maxHunks = DefaultMaxDiffHunks
	}
	br := bufio.NewReaderSize(r, 32*1024)
	hunks := make(map[string][]DiffHunk)
	var (
		currentFile  string
		inFileHeader = true
		totalHunks   int
		lineBuf      []byte
	)

	for {
		lineBuf = lineBuf[:0]
		keepLimit := 0
		lineTruncated := false
		for firstChunk := true; ; firstChunk = false {
			frag, err := br.ReadSlice('\n')
			if firstChunk {
				// Only retain header lines; discard +/- patch bodies immediately.
				// Parse `+++ ` only while in file-header state (before the first `@@ `
				// hunk of a file) so added lines beginning with `++ ` (rendered as
				// `+++ `) never overwrite currentFile.
				switch {
				case bytes.HasPrefix(frag, []byte("diff --git ")):
					keepLimit = maxHunkHeaderLineBytes
				case inFileHeader && bytes.HasPrefix(frag, []byte("+++ ")):
					keepLimit = maxDiffPathHeaderLineBytes
				case bytes.HasPrefix(frag, []byte("@@ ")):
					keepLimit = maxHunkHeaderLineBytes
				}
			}
			if keepLimit > 0 {
				if len(lineBuf) < keepLimit {
					remain := keepLimit - len(lineBuf)
					if len(frag) > remain {
						lineBuf = append(lineBuf, frag[:remain]...)
						lineTruncated = true
					} else {
						lineBuf = append(lineBuf, frag...)
					}
				} else if len(frag) > 0 {
					lineTruncated = true
				}
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return hunks, false, err
			}
			if keepLimit > 0 && len(lineBuf) > 0 {
				line := strings.TrimRight(string(lineBuf), "\r\n")
				switch {
				case strings.HasPrefix(line, "diff --git "):
					currentFile = ""
					inFileHeader = true
				case inFileHeader && strings.HasPrefix(line, "+++ "):
					if lineTruncated {
						// Never index a truncated Git path as a complete filename; omit
						// so findings on this file fall back cleanly to body-only placement.
						currentFile = ""
					} else {
						p := strings.TrimPrefix(line, "+++ ")
						if idx := strings.IndexByte(p, '\t'); idx >= 0 {
							p = p[:idx]
						}
						p = unquoteGitPath(p)
						if p == "" || p == "/dev/null" {
							currentFile = ""
						} else {
							p = strings.TrimPrefix(p, "b/")
							currentFile = normalizeRepoRelPath(p)
						}
					}
				case strings.HasPrefix(line, "@@ "):
					inFileHeader = false
					if currentFile != "" && !lineTruncated {
						if h, ok := parseUnifiedHunkHeader(line); ok {
							if _, exists := hunks[currentFile]; !exists && len(hunks) >= maxFiles {
								return hunks, true, nil
							}
							if totalHunks >= maxHunks {
								return hunks, true, nil
							}
							hunks[currentFile] = append(hunks[currentFile], h)
							totalHunks++
						}
					}
				}
			}
			if errors.Is(err, io.EOF) {
				return hunks, false, nil
			}
			break
		}
	}
}

func parseUnifiedHunkHeader(line string) (DiffHunk, bool) {
	if !strings.HasPrefix(line, "@@ ") {
		return DiffHunk{}, false
	}
	rest := strings.TrimPrefix(line, "@@ ")
	endIdx := strings.Index(rest, " @@")
	if endIdx < 0 {
		return DiffHunk{}, false
	}
	fields := strings.Fields(rest[:endIdx])
	if len(fields) < 2 {
		return DiffHunk{}, false
	}
	oldStart, oldCount, okOld := parseHunkRange(fields[0], '-')
	newStart, newCount, okNew := parseHunkRange(fields[1], '+')
	if !okOld || !okNew {
		return DiffHunk{}, false
	}
	return DiffHunk{
		OldStart: oldStart,
		OldCount: oldCount,
		NewStart: newStart,
		NewCount: newCount,
	}, true
}

func parseHunkRange(spec string, prefix byte) (int, int, bool) {
	if len(spec) < 2 || spec[0] != prefix {
		return 0, 0, false
	}
	body := spec[1:]
	if startStr, countStr, hasComma := strings.Cut(body, ","); hasComma {
		start, err1 := strconv.Atoi(startStr)
		count, err2 := strconv.Atoi(countStr)
		if err1 != nil || err2 != nil || start < 0 || count < 0 {
			return 0, 0, false
		}
		return start, count, true
	}
	start, err := strconv.Atoi(body)
	if err != nil || start < 0 {
		return 0, 0, false
	}
	return start, 1, true
}

func unquoteGitPath(raw string) string {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return raw
	}
	inner := raw[1 : len(raw)-1]
	out := make([]byte, 0, len(inner))
	for i := 0; i < len(inner); i++ {
		if inner[i] != '\\' {
			out = append(out, inner[i])
			continue
		}
		if i+1 >= len(inner) {
			out = append(out, '\\')
			break
		}
		i++
		switch inner[i] {
		case 'a':
			out = append(out, '\a')
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'v':
			out = append(out, '\v')
		case '\\', '"':
			out = append(out, inner[i])
		default:
			if inner[i] >= '0' && inner[i] <= '7' && i+2 < len(inner) &&
				inner[i+1] >= '0' && inner[i+1] <= '7' &&
				inner[i+2] >= '0' && inner[i+2] <= '7' {
				v, err := strconv.ParseUint(inner[i:i+3], 8, 8)
				if err == nil {
					out = append(out, byte(v))
					i += 2
					continue
				}
			}
			out = append(out, inner[i])
		}
	}
	return string(out)
}

func normalizeRepoRelPath(p string) string {
	if p == "" {
		return ""
	}
	p = filepath.ToSlash(p)
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	if p == "" || p == "." {
		return ""
	}
	return p
}

func validateCitedPath(raw string) (string, bool) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", false
	}
	p := normalizeRepoRelPath(raw)
	if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "-") {
		return "", false
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".." || seg == "" {
			return "", false
		}
	}
	return cleaned, true
}

// IsLineInDiffHunk reports whether (filePath, line) falls inside an added or
// modified hunk (NewCount > 0) on the head side.
func IsLineInDiffHunk(hunks map[string][]DiffHunk, filePath string, line int) bool {
	if len(hunks) == 0 || line <= 0 {
		return false
	}
	norm := normalizeRepoRelPath(filePath)
	if norm == "" {
		return false
	}
	for _, h := range hunks[norm] {
		if h.ContainsNewLine(line) {
			return true
		}
	}
	return false
}

// GetBoundedDiff returns the unified diff between the merge-base of baseSHA
// and headSHA capped to maxBytes (default 64 KiB). When truncated, a concise
// note directs the reviewer to use review_context or get_file_context at head_sha.
func GetBoundedDiff(ctx context.Context, repoDir, baseSHA, headSHA string, maxBytes int) (string, bool, error) {
	return getBoundedDiff(ctx, repoDir, baseSHA, headSHA, maxBytes, true)
}

// GetBoundedDirectDiff returns the direct two-tree unified diff between the
// already-verified commit pair (baseSHA, headSHA) capped to maxBytes without
// recomputing merge-base.
func GetBoundedDirectDiff(ctx context.Context, repoDir, baseSHA, headSHA string, maxBytes int) (string, bool, error) {
	return getBoundedDiff(ctx, repoDir, baseSHA, headSHA, maxBytes, false)
}

func getBoundedDiff(ctx context.Context, repoDir, baseSHA, headSHA string, maxBytes int, useMergeBase bool) (string, bool, error) {
	repoDir = strings.TrimSpace(repoDir)
	if repoDir == "" || strings.HasPrefix(repoDir, "-") {
		return "", false, fmt.Errorf("autoreview: invalid repoDir %q", repoDir)
	}
	baseNorm, err := normalizeCommitSHA("base_sha", baseSHA)
	if err != nil {
		return "", false, err
	}
	headNorm, err := normalizeCommitSHA("head_sha", headSHA)
	if err != nil {
		return "", false, err
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDiffBytes
	}

	parentCtx, parentCancel := withDefaultTimeout(ctx, defaultGitCommandTimeout)
	defer parentCancel()
	cmdCtx, cmdCancel := context.WithCancel(parentCtx)
	defer cmdCancel()

	args := []string{"-C", repoDir, "diff"}
	if useMergeBase {
		args = append(args, "--merge-base")
	}
	args = append(args, "--no-color", "--no-ext-diff", "--no-textconv", baseNorm, headNorm, "--")
	cmd := exec.CommandContext(cmdCtx, "git", args...)
	cmd.Env = gitEnvNonInteractive()
	configureProcessGroup(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", false, fmt.Errorf("autoreview: diff stdout pipe: %w", err)
	}
	stderr := &limitedBuffer{limit: maxGitStderrBytes}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return "", false, fmt.Errorf("autoreview: start git diff: %w", err)
	}

	buf, readErr := io.ReadAll(io.LimitReader(stdoutPipe, int64(maxBytes)+1))
	truncated := len(buf) > maxBytes
	if truncated {
		// Stop git cleanly once we know output exceeds maxBytes.
		_ = stdoutPipe.Close()
		cmdCancel()
	}
	waitErr := cmd.Wait()
	if readErr != nil && !truncated {
		return "", false, fmt.Errorf("autoreview: read git diff: %w", readErr)
	}
	if waitErr != nil && !truncated {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", false, fmt.Errorf("autoreview: git diff failed: %w: %s", waitErr, msg)
		}
		return "", false, fmt.Errorf("autoreview: git diff failed: %w", waitErr)
	}
	if !truncated {
		return string(buf), false, nil
	}

	note := fmt.Sprintf("\n\n[diff truncated at %d bytes; use review_context or get_file_context at head_sha for remaining files]", maxBytes)
	cut := maxBytes
	if maxBytes > len(note) {
		cut = maxBytes - len(note)
	} else {
		note = ""
	}
	if cut > len(buf) {
		cut = len(buf)
	}
	prefix := truncateUTF8(buf[:cut])
	if nl := bytes.LastIndexByte(prefix, '\n'); nl > len(prefix)/2 {
		prefix = prefix[:nl]
	}
	return string(prefix) + note, true, nil
}

func truncateUTF8(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	// Back up at most 3 bytes if we split a multi-byte UTF-8 rune.
	n := len(b)
	for i := 1; i <= 4 && n-i >= 0; i++ {
		if utf8.RuneStart(b[n-i]) {
			r, size := utf8.DecodeRune(b[n-i:])
			if r == utf8.RuneError && size == 1 {
				return b[:n-i]
			}
			if n-i+size == n {
				return b
			}
			return b[:n-i]
		}
	}
	return b
}

// VerifyFindingCitations verifies every finding's (path, line) and any
// Schema v2 evidence[] hops against actual blob files at headSHA via
// `git cat-file blob <headSHA>:<path>`.
// Findings referencing non-existent/non-blob paths or out-of-range lines are dropped.
// Invalid evidence[] hops on retained findings are stripped.
// When hunks is non-nil, InDiffHunk is populated from hunks.
func VerifyFindingCitations(ctx context.Context, repoDir, headSHA string, findings []ReviewFinding, hunks map[string][]DiffHunk) ([]ReviewFinding, int, error) {
	verified, dropped, _, err := VerifyFindingCitationsWithNotes(ctx, repoDir, headSHA, findings, hunks)
	return verified, dropped, err
}

// VerifyFindingCitationsWithNotes verifies every finding's primary citation
// and Schema v2 evidence[] hops against headSHA, returning retained findings,
// dropped finding count, and diagnostic notes for stripped evidence hops.
func VerifyFindingCitationsWithNotes(ctx context.Context, repoDir, headSHA string, findings []ReviewFinding, hunks map[string][]DiffHunk) ([]ReviewFinding, int, []string, error) {
	repoDir = strings.TrimSpace(repoDir)
	if repoDir == "" || strings.HasPrefix(repoDir, "-") {
		return nil, 0, nil, fmt.Errorf("autoreview: invalid repoDir %q", repoDir)
	}
	headNorm, err := normalizeCommitSHA("head_sha", headSHA)
	if err != nil {
		return nil, 0, nil, err
	}
	if len(findings) == 0 {
		return nil, 0, nil, nil
	}

	lineCounts := make(map[string]int, len(findings))
	var lookupErr error
	lookupLineCount := func(cleanPath string) (int, bool) {
		if lookupErr != nil {
			return 0, false
		}
		lines, cached := lineCounts[cleanPath]
		if !cached {
			lc, exists, lcErr := gitBlobLineCount(ctx, repoDir, headNorm, cleanPath)
			if lcErr != nil {
				lookupErr = lcErr
				return 0, false
			}
			if !exists {
				lines = -1
			} else {
				lines = lc
			}
			lineCounts[cleanPath] = lines
		}
		if lines <= 0 {
			return 0, false
		}
		return lines, true
	}

	verified := make([]ReviewFinding, 0, len(findings))
	var notes []string
	dropped := 0

	for _, f := range findings {
		cleanPath, ok := validateCitedPath(f.Path)
		if !ok || f.Line <= 0 {
			dropped++
			continue
		}
		lines, exists := lookupLineCount(cleanPath)
		if lookupErr != nil {
			return nil, dropped, notes, lookupErr
		}
		if !exists || f.Line > lines {
			dropped++
			continue
		}
		f.Path = cleanPath
		f.Title = strings.TrimSpace(f.Title)
		f.Body = strings.TrimSpace(f.Body)
		f.Category = strings.TrimSpace(f.Category)
		f.Suggestion = strings.TrimSpace(f.Suggestion)
		f.Severity = normalizeFindingSeverity(f.Severity)
		if f.EndLine > 0 {
			if f.EndLine < f.Line {
				f.EndLine = f.Line
			}
			if f.EndLine > lines {
				f.EndLine = lines
			}
		}
		if len(f.Evidence) > 0 {
			grounded, evNotes := GroundEvidenceRefs(f.Evidence, lookupLineCount)
			if lookupErr != nil {
				return nil, dropped, notes, lookupErr
			}
			f.Evidence = grounded
			notes = append(notes, evNotes...)
		}
		if hunks != nil {
			f.InDiffHunk = IsLineInDiffHunk(hunks, f.Path, f.Line)
		}
		verified = append(verified, f)
	}
	return verified, dropped, notes, nil
}

// gitBlobLineCount streams `git cat-file blob <headSHA>:<path>` and counts lines.
// Returns (lineCount, true, nil) when the blob exists, or (0, false, nil) when missing or non-blob.
func gitBlobLineCount(ctx context.Context, repoDir, headNorm, relPath string) (int, bool, error) {
	runCtx, cancel := withDefaultTimeout(ctx, defaultGitCommandTimeout)
	defer cancel()

	spec := headNorm + ":" + relPath
	cmd := exec.CommandContext(runCtx, "git", "-C", repoDir, "cat-file", "blob", spec)
	cmd.Env = gitEnvNonInteractive()
	configureProcessGroup(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, false, fmt.Errorf("autoreview: cat-file pipe: %w", err)
	}
	stderr := &limitedBuffer{limit: 4096}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return 0, false, fmt.Errorf("autoreview: start git cat-file: %w", err)
	}

	var (
		buf        = make([]byte, 32*1024)
		newlines   int
		totalBytes int64
		lastByte   byte
		readErr    error
	)
	for {
		n, rErr := stdout.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			newlines += bytes.Count(chunk, []byte{'\n'})
			totalBytes += int64(n)
			lastByte = chunk[n-1]
		}
		if rErr != nil {
			if !errors.Is(rErr, io.EOF) {
				readErr = rErr
			}
			break
		}
	}
	waitErr := cmd.Wait()
	if runCtx.Err() != nil {
		return 0, false, runCtx.Err()
	}
	if readErr != nil {
		return 0, false, readErr
	}
	if waitErr != nil {
		if isGitMissingOrNonBlobErr(waitErr, stderr.String()) {
			return 0, false, nil
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return 0, false, fmt.Errorf("autoreview: git cat-file blob %s failed: %w: %s", spec, waitErr, msg)
		}
		return 0, false, fmt.Errorf("autoreview: git cat-file blob %s failed: %w", spec, waitErr)
	}
	if totalBytes == 0 {
		return 0, true, nil
	}
	if lastByte != '\n' {
		return newlines + 1, true, nil
	}
	return newlines, true, nil
}

// isGitMissingOrNonBlobErr returns true ONLY when git cat-file exited normally
// with exit code 128 and reported a confirmed missing path or non-blob object.
// Signal kills (exit code -1) or unexpected git/repo errors return false so
// citation verification fails closed instead of silently dropping findings.
func isGitMissingOrNonBlobErr(waitErr error, stderrText string) bool {
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != 128 {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(stderrText))
	if msg == "" {
		return false
	}
	return strings.Contains(msg, "not a valid object name") ||
		strings.Contains(msg, "does not exist in") ||
		strings.Contains(msg, "exists on disk, but not in") ||
		strings.Contains(msg, "expected blob, got") ||
		strings.Contains(msg, "bad file")
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.limit <= 0 {
		l.truncated = true
		return len(p), nil
	}
	remaining := l.limit - l.buf.Len()
	if remaining <= 0 {
		l.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		l.truncated = true
		_, _ = l.buf.Write(p[:remaining])
		return len(p), nil
	}
	_, _ = l.buf.Write(p)
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	return l.buf.String()
}
