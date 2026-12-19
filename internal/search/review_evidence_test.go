package search_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func mirrorNativeEdgesToPackedV2ForTest(t testing.TB, st *store.Store, callees []string) {
	t.Helper()
	if st == nil || st.CodeGraphAdj == nil || st.RepoEdges == nil {
		return
	}
	nv, err := st.AcquireNativeGraphSnapshot()
	if err != nil || nv == nil {
		t.Fatalf("AcquireNativeGraphSnapshot: %v", err)
	}
	defer nv.Close()

	type callEntry struct {
		CalleeName          string `json:"n"`
		CalleeQualifiedName string `json:"q,omitempty"`
		Line                int    `json:"l"`
		Snippet             string `json:"s,omitempty"`
	}
	type packedDoc struct {
		CallerName          string                 `json:"cn"`
		CallerLower         string                 `json:"cl"`
		CallerQualifiedName string                 `json:"cq"`
		CallerKind          string                 `json:"ck,omitempty"`
		CallerStartLine     int                    `json:"cs,omitempty"`
		CallerEndLine       int                    `json:"ce,omitempty"`
		Lang                string                 `json:"lg,omitempty"`
		Path                string                 `json:"p"`
		TopDir              string                 `json:"td,omitempty"`
		ChunkParent         string                 `json:"chunk_parent"`
		Callees             []string               `json:"callees"`
		Calls               map[string][]callEntry `json:"m"`
	}
	type groupKey struct {
		path       string
		callerQual string
	}
	type edgeDedup struct {
		path       string
		callerQual string
		calleeLow  string
		line       int
	}
	seenEdge := make(map[edgeDedup]struct{})
	groups := make(map[groupKey]*packedDoc)
	var keys []groupKey
	for _, callee := range callees {
		low := strings.ToLower(callee)
		collect := func(ed store.NativeCodeGraphEdge) bool {
			dk := edgeDedup{path: ed.Path, callerQual: ed.CallerQualifiedName, calleeLow: low, line: ed.Line}
			if _, dup := seenEdge[dk]; dup {
				return true
			}
			seenEdge[dk] = struct{}{}
			gk := groupKey{path: ed.Path, callerQual: ed.CallerQualifiedName}
			doc, ok := groups[gk]
			if !ok {
				doc = &packedDoc{
					CallerName:          ed.CallerName,
					CallerLower:         strings.ToLower(ed.CallerName),
					CallerQualifiedName: ed.CallerQualifiedName,
					CallerKind:          ed.CallerKind,
					CallerStartLine:     ed.CallerStartLine,
					CallerEndLine:       ed.CallerEndLine,
					Lang:                ed.Lang,
					Path:                ed.Path,
					TopDir:              ed.TopDir,
					ChunkParent:         ed.Path,
					Calls:               make(map[string][]callEntry),
				}
				groups[gk] = doc
				keys = append(keys, gk)
			}
			if _, exists := doc.Calls[low]; !exists {
				doc.Callees = append(doc.Callees, low)
			}
			doc.Calls[low] = append(doc.Calls[low], callEntry{
				CalleeName:          ed.CalleeName,
				CalleeQualifiedName: ed.CalleeQualifiedName,
				Line:                ed.Line,
				Snippet:             ed.Snippet,
			})
			return true
		}
		if err := nv.ScanCallers(low, true, nil, collect); err != nil {
			t.Fatalf("ScanCallers(%s): %v", low, err)
		}
		if err := nv.ScanTestCallers(low, nil, collect); err != nil {
			t.Fatalf("ScanTestCallers(%s): %v", low, err)
		}
	}
	for i, gk := range keys {
		doc := groups[gk]
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		docID := []byte(fmt.Sprintf("%s#%d", store.EncodeParentID(doc.Path), i))
		if _, err := doccodec.InsertJSON(st.RepoEdges, docID, raw); err != nil {
			t.Fatalf("InsertJSON packed_v2 doc %s: %v", string(docID), err)
		}
	}
}

func reviewEvidenceWriteFile(t testing.TB, repoDir, rel, content string) {
	t.Helper()
	full := filepath.Join(repoDir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func reviewEvidenceRunGit(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func buildEvidenceOptionMigrationRepo(t testing.TB) (repoDir, baseSHA, headSHA string, st *store.Store) {
	t.Helper()
	tmp := t.TempDir()
	repoDir = filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	reviewEvidenceRunGit(t, repoDir, "init", "-b", "main")

	// Base commit: helper without options, two wrappers, two callers (one will migrate,
	// one unchanged in the same file), a forwarding control, a renamed file, and a 4th-hop ancestor.
	reviewEvidenceWriteFile(t, repoDir, "vacuum.go", `package demo

type Config struct {
	prefixComp  bool
	compactRefs bool
}

func topLevelEntry(c *Config, root uint64) (uint64, error) {
	return unchangedSameFileCaller(c, root)
}

func migratedEntry(c *Config, root uint64) (uint64, error) {
	return buildTree(root)
}

func unchangedSameFileCaller(c *Config, root uint64) (uint64, error) {
	return buildTree(root)
}

func forwardingControl(root uint64, prefixComp, compactRefs bool) (uint64, error) {
	return buildTreeWithObserver(root, nil)
}

func buildTree(root uint64) (uint64, error) {
	return buildTreeWithObserver(root, nil)
}

func buildTreeWithObserver(root uint64, obs func(uint64)) (uint64, error) {
	if obs != nil {
		obs(root)
	}
	return root + 1, nil
}
`)
	reviewEvidenceWriteFile(t, repoDir, "untouched.go", `package demo

func UntouchedExternalCaller(root uint64) (uint64, error) {
	return buildTreeWithObserver(root, nil)
}
`)
	reviewEvidenceWriteFile(t, repoDir, "old_caller.go", `package demo

func RenamedFileCaller(c *Config, root uint64) (uint64, error) {
	return buildTree(root)
}
`)
	reviewEvidenceWriteFile(t, repoDir, "vacuum_test.go", `package demo

import "testing"

func TestBuildTree(t *testing.T) {
	if _, err := buildTree(1); err != nil {
		t.Fatal(err)
	}
}
`)

	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "base commit")
	baseSHA = reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	// Index TreeDB at baseSHA.
	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err = store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ingest.SyncRepo(context.Background(), st, ingest.RepoSyncOptions{}); err != nil {
		_ = st.Close()
		t.Fatalf("SyncRepo(base): %v", err)
	}

	// Head commit on feature branch (not indexed yet -> overlay mode).
	reviewEvidenceRunGit(t, repoDir, "checkout", "-b", "feat/options")
	reviewEvidenceWriteFile(t, repoDir, "vacuum.go", `package demo

type Config struct {
	prefixComp  bool
	compactRefs bool
}

func topLevelEntry(c *Config, root uint64) (uint64, error) {
	return unchangedSameFileCaller(c, root)
}

func migratedEntry(c *Config, root uint64) (uint64, error) {
	return buildTreeWithOptions(
		root,
		c.prefixComp,
		c.compactRefs,
		nil,
	)
}

func unchangedSameFileCaller(c *Config, root uint64) (uint64, error) {
	return buildTree(root)
}

func forwardingControl(root uint64, prefixComp, compactRefs bool) (uint64, error) {
	return buildTreeWithOptions(root, prefixComp, compactRefs, nil)
}

func buildTree(root uint64) (uint64, error) {
	return buildTreeWithObserver(root, nil)
}

func buildTreeWithObserver(root uint64, obs func(uint64)) (uint64, error) {
	return buildTreeWithOptions(root, false, false, obs)
}

func buildTreeWithOptions(root uint64, prefixComp, compactRefs bool, obs func(uint64)) (uint64, error) {
	if obs != nil {
		obs(root)
	}
	if prefixComp && compactRefs {
		return root + 2, nil
	}
	return root + 1, nil
}
`)
	// Rename old_caller.go -> renamed_caller.go and keep it calling buildTree.
	reviewEvidenceRunGit(t, repoDir, "mv", "old_caller.go", "renamed_caller.go")
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "add options helper, migrate one caller, leave unchanged same-file caller")
	headSHA = reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	// Switch back to main to prove zero working-tree reliance.
	reviewEvidenceRunGit(t, repoDir, "checkout", "main")
	return repoDir, baseSHA, headSHA, st
}

func findEvidenceCandidate(cands []search.ReviewEvidenceCandidate, caller, callee string) (search.ReviewEvidenceCandidate, bool) {
	for _, c := range cands {
		if (c.CallerName == caller || c.CallerQualifiedName == caller) &&
			(callee == "" || c.CalleeName == callee || c.CalleeQualifiedName == callee) {
			return c, true
		}
	}
	return search.ReviewEvidenceCandidate{}, false
}

func TestReviewEvidence_UnchangedSameFileCallerAndOptionForwarding(t *testing.T) {
	repoDir, baseSHA, headSHA, st := buildEvidenceOptionMigrationRepo(t)
	defer st.Close()

	eng := search.NewEngine(st)
	ctx := context.Background()

	// 1. Guardrail: disabled by default -> Evidence is nil and omitted from JSON,
	// and legacy UntouchedCallers excludes unchangedSameFileCaller (changed file).
	legacyResp, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef: baseSHA,
		Ref:     headSHA,
	})
	if err != nil {
		t.Fatalf("ReviewContext(legacy): %v", err)
	}
	if legacyResp.Evidence != nil {
		t.Fatalf("expected nil Evidence when IncludeEvidence=false, got %+v", legacyResp.Evidence)
	}
	rawLegacy, err := json.Marshal(legacyResp)
	if err != nil {
		t.Fatalf("marshal legacyResp: %v", err)
	}
	if strings.Contains(string(rawLegacy), `"evidence"`) {
		t.Fatalf("expected evidence key omitted from default JSON, got %s", string(rawLegacy))
	}
	for _, hit := range legacyResp.Impact.UntouchedCallers {
		if hit.CallerName == "unchangedSameFileCaller" {
			t.Fatalf("legacy UntouchedCallers must still exclude changed-file caller unchangedSameFileCaller")
		}
	}

	verifyEvidence := func(mode string, resp search.ReviewContextResponse) {
		t.Helper()
		// Existing untouched impact must remain identical when IncludeEvidence=true.
		if resp.Impact.TotalUntouched != legacyResp.Impact.TotalUntouched {
			t.Fatalf("[%s] Impact.TotalUntouched changed: got %d want %d", mode, resp.Impact.TotalUntouched, legacyResp.Impact.TotalUntouched)
		}
		if resp.Evidence == nil {
			t.Fatalf("[%s] expected non-nil Evidence", mode)
		}
		ev := resp.Evidence
		if ev.Work.EdgesInspected == 0 {
			t.Fatalf("[%s] expected EdgesInspected > 0", mode)
		}

		// A. Unchanged same-file caller calling buildTree (former target, 3-hop chain to buildTreeWithOptions).
		unchangedCand, ok := findEvidenceCandidate(ev.Candidates, "unchangedSameFileCaller", "buildTree")
		if !ok {
			t.Fatalf("[%s] missing unchangedSameFileCaller -> buildTree in candidates: %+v", mode, ev.Candidates)
		}
		if unchangedCand.Path != "vacuum.go" || unchangedCand.CallLine != 22 {
			t.Fatalf("[%s] unexpected unchangedSameFileCaller location: %s:%d", mode, unchangedCand.Path, unchangedCand.CallLine)
		}
		if !unchangedCand.FileChanged || unchangedCand.LineChanged {
			t.Fatalf("[%s] expected FileChanged=true, LineChanged=false for unchangedSameFileCaller; got file=%v line=%v",
				mode, unchangedCand.FileChanged, unchangedCand.LineChanged)
		}
		if unchangedCand.Relation != "former_target_caller" {
			t.Fatalf("[%s] expected Relation=former_target_caller, got %q", mode, unchangedCand.Relation)
		}
		if len(unchangedCand.Route) < 3 {
			t.Fatalf("[%s] expected 3-step wrapper route for unchangedSameFileCaller, got %d: %+v", mode, len(unchangedCand.Route), unchangedCand.Route)
		}

		// B. Wrapper passing false, false defaults (buildTreeWithObserver -> buildTreeWithOptions).
		obsCand, ok := findEvidenceCandidate(ev.Candidates, "buildTreeWithObserver", "buildTreeWithOptions")
		if !ok {
			t.Fatalf("[%s] missing buildTreeWithObserver -> buildTreeWithOptions in candidates", mode)
		}
		if obsCand.RouteKind != "default_literal" {
			t.Fatalf("[%s] expected buildTreeWithObserver RouteKind=default_literal, got %q (args=%+v)", mode, obsCand.RouteKind, obsCand.Arguments)
		}
		falseCount := 0
		for _, a := range obsCand.Arguments {
			if a.Expr == "false" && a.IsBoolLit && a.IsZeroLit && a.Location.StartLine == obsCand.CallLine {
				falseCount++
			}
		}
		if falseCount != 2 {
			t.Fatalf("[%s] expected two literal false args with exact locations, got %d (args=%+v)", mode, falseCount, obsCand.Arguments)
		}

		// C. Migrated caller with multiline call forwarding c.prefixComp, c.compactRefs.
		migCand, ok := findEvidenceCandidate(ev.Candidates, "migratedEntry", "buildTreeWithOptions")
		if !ok {
			t.Fatalf("[%s] missing migratedEntry -> buildTreeWithOptions in candidates", mode)
		}
		if migCand.CallSpan == nil || migCand.CallSpan.EndLine <= migCand.CallSpan.StartLine {
			t.Fatalf("[%s] expected multiline CallSpan for migratedEntry, got %+v", mode, migCand.CallSpan)
		}
		foundSelector := 0
		for _, a := range migCand.Arguments {
			if a.Kind == "selector" && (a.Expr == "c.prefixComp" || a.Expr == "c.compactRefs") {
				foundSelector++
			}
		}
		if foundSelector != 2 {
			t.Fatalf("[%s] expected c.prefixComp and c.compactRefs selector args, got %+v", mode, migCand.Arguments)
		}

		// D. Forwarding control: forwards prefixComp, compactRefs verbatim (no false defaults!).
		ctrlCand, ok := findEvidenceCandidate(ev.Candidates, "forwardingControl", "buildTreeWithOptions")
		if !ok {
			t.Fatalf("[%s] missing forwardingControl -> buildTreeWithOptions in candidates", mode)
		}
		if ctrlCand.RouteKind != "forwarded_expr" {
			t.Fatalf("[%s] expected forwardingControl RouteKind=forwarded_expr (no inference), got %q (args=%+v)", mode, ctrlCand.RouteKind, ctrlCand.Arguments)
		}

		// E. Renamed file caller still calling buildTree.
		renCand, ok := findEvidenceCandidate(ev.Candidates, "RenamedFileCaller", "buildTree")
		if !ok {
			t.Fatalf("[%s] missing RenamedFileCaller in renamed_caller.go: %+v", mode, ev.Candidates)
		}
		if renCand.Path != "renamed_caller.go" {
			t.Fatalf("[%s] expected path renamed_caller.go, got %q", mode, renCand.Path)
		}

		// F. Frontier must surface unchangedSameFileCaller at hop 3 (since topLevelEntry is at hop 4 from buildTreeWithOptions).
		foundFrontier := false
		for _, f := range ev.Frontier {
			if f.Symbol == "unchangedSameFileCaller" && f.Reason == "max_hops" {
				foundFrontier = true
				break
			}
		}
		if !foundFrontier {
			t.Fatalf("[%s] expected max_hops frontier entry for unchangedSameFileCaller, got %+v", mode, ev.Frontier)
		}
	}

	// 2. Run in overlay mode (head NOT indexed).
	overlayResp, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         baseSHA,
		Ref:             headSHA,
		IncludeEvidence: true,
	})
	if err != nil {
		t.Fatalf("ReviewContext(overlay evidence): %v", err)
	}
	verifyEvidence("overlay", overlayResp)

	// 3. Repeat with head fully indexed (fast path, no overlay).
	reviewEvidenceRunGit(t, repoDir, "checkout", "feat/options")
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo(head): %v", err)
	}
	indexedResp, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         baseSHA,
		Ref:             headSHA,
		IncludeEvidence: true,
	})
	if err != nil {
		t.Fatalf("ReviewContext(indexed evidence): %v", err)
	}
	verifyEvidence("indexed", indexedResp)

	// 4. Determinism check across repeated runs (no map-order dependence).
	baselineJSON, _ := json.Marshal(indexedResp.Evidence)
	for run := 0; run < 5; run++ {
		again, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
			BaseRef:         baseSHA,
			Ref:             headSHA,
			IncludeEvidence: true,
		})
		if err != nil {
			t.Fatalf("repeat run %d: %v", run, err)
		}
		gotJSON, _ := json.Marshal(again.Evidence)
		if string(gotJSON) != string(baselineJSON) {
			t.Fatalf("non-deterministic evidence output on run %d:\nwant: %s\ngot:  %s", run, string(baselineJSON), string(gotJSON))
		}
	}
}

func TestReviewEvidence_NativeVsPackedParityAndFailure(t *testing.T) {
	repoDir, baseSHA, headSHA, st := buildEvidenceOptionMigrationRepo(t)
	defer st.Close()

	// Index head so both native and packed backends have the full head graph.
	reviewEvidenceRunGit(t, repoDir, "checkout", "feat/options")
	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo(head): %v", err)
	}

	eng := search.NewEngine(st)
	nativeResp, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         baseSHA,
		Ref:             headSHA,
		IncludeEvidence: true,
	})
	if err != nil {
		t.Fatalf("native ReviewContext: %v", err)
	}
	if nativeResp.Evidence == nil || nativeResp.Evidence.Work.Backend != "native" {
		t.Fatalf("expected native backend, got %+v", nativeResp.Evidence)
	}

	// Mirror native edges into RepoEdges packed_v2 so native vs packed_v2 parity is tested on identical data.
	mirrorNativeEdgesToPackedV2ForTest(t, st, []string{
		"buildTree",
		"buildTreeWithObserver",
		"buildTreeWithOptions",
		"obs",
		"topLevelEntry",
		"migratedEntry",
		"unchangedSameFileCaller",
		"forwardingControl",
		"UntouchedExternalCaller",
		"RenamedFileCaller",
	})

	// Disable native adjacency view to exercise packed_v2 RepoEdges path.
	origAdj := st.CodeGraphAdj
	st.CodeGraphAdj = nil
	packedResp, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         baseSHA,
		Ref:             headSHA,
		IncludeEvidence: true,
	})
	st.CodeGraphAdj = origAdj
	if err != nil {
		t.Fatalf("packed ReviewContext: %v", err)
	}
	if packedResp.Evidence == nil || packedResp.Evidence.Work.Backend != "packed_v2" {
		t.Fatalf("expected packed_v2 backend, got %+v", packedResp.Evidence)
	}
	if len(packedResp.Evidence.Candidates) != len(nativeResp.Evidence.Candidates) {
		t.Logf("native (%d):", len(nativeResp.Evidence.Candidates))
		for i, c := range nativeResp.Evidence.Candidates {
			t.Logf("  N[%d] %s:%d %s -> %s (%s)", i, c.Path, c.CallLine, c.CallerQualifiedName, c.CalleeQualifiedName, c.Relation)
		}
		t.Logf("packed (%d):", len(packedResp.Evidence.Candidates))
		for i, c := range packedResp.Evidence.Candidates {
			t.Logf("  P[%d] %s:%d %s -> %s (%s)", i, c.Path, c.CallLine, c.CallerQualifiedName, c.CalleeQualifiedName, c.Relation)
		}
		t.Fatalf("native vs packed candidate count mismatch: native=%d packed=%d",
			len(nativeResp.Evidence.Candidates), len(packedResp.Evidence.Candidates))
	}
	for i := range nativeResp.Evidence.Candidates {
		nc := nativeResp.Evidence.Candidates[i]
		pc := packedResp.Evidence.Candidates[i]
		if nc.Path != pc.Path || nc.CallLine != pc.CallLine || nc.CallerQualifiedName != pc.CallerQualifiedName || nc.Relation != pc.Relation {
			t.Fatalf("native vs packed mismatch at [%d]:\nnative=%+v\npacked=%+v", i, nc, pc)
		}
	}

	// Simulate missing/unavailable index (both CodeGraphAdj and RepoEdges nil) -> explicit unavailable, never clean.
	origEdges := st.RepoEdges
	st.CodeGraphAdj = nil
	st.RepoEdges = nil
	unavailResp, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         baseSHA,
		Ref:             headSHA,
		IncludeEvidence: true,
	})
	st.CodeGraphAdj = origAdj
	st.RepoEdges = origEdges
	if err != nil {
		t.Fatalf("unavailable ReviewContext: %v", err)
	}
	if unavailResp.Evidence == nil || unavailResp.Evidence.Status != search.ReviewEvidenceStatusUnavailable {
		t.Fatalf("expected Status=unavailable when edge indexes are missing, got %+v", unavailResp.Evidence)
	}
}

func TestReviewEvidence_BudgetBoundsHighFanoutAndCancellation(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	reviewEvidenceRunGit(t, repoDir, "init", "-b", "main")

	// Build a high-fanout graph: 150 production callers + 60 test callers of hotHelper.
	reviewEvidenceWriteFile(t, repoDir, "hot.go", `package demo

func hotHelper(x int) int {
	return x + 1
}
`)
	var prodBuf strings.Builder
	prodBuf.WriteString("package demo\n\n")
	for i := 0; i < 150; i++ {
		fmt.Fprintf(&prodBuf, "func callerProd%03d(x int) int { return hotHelper(x) }\n", i)
	}
	reviewEvidenceWriteFile(t, repoDir, "fanout_prod.go", prodBuf.String())

	var testBuf strings.Builder
	testBuf.WriteString("package demo\n\nimport \"testing\"\n\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&testBuf, "func TestCaller%03d(t *testing.T) { _ = hotHelper(%d) }\n", i, i)
	}
	reviewEvidenceWriteFile(t, repoDir, "fanout_test.go", testBuf.String())

	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "base high fanout")
	baseSHA := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	// Modify hotHelper signature.
	reviewEvidenceWriteFile(t, repoDir, "hot.go", `package demo

func hotHelper(x int, flag bool) int {
	if flag {
		return x + 2
	}
	return x + 1
}
`)
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "change hotHelper signature")
	headSHA := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)

	// Enforce tight edge & doc budgets BEFORE materialization.
	var memBefore, memAfter runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&memBefore)

	res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         baseSHA,
		Ref:             headSHA,
		IncludeEvidence: true,
		Evidence: &search.ReviewEvidenceOptions{
			MaxInspectedEdges: 20,
			MaxFetchedDocs:    12,
			PageSize:          8,
		},
	})
	runtime.ReadMemStats(&memAfter)
	if err != nil {
		t.Fatalf("ReviewContext(bounded): %v", err)
	}
	ev := res.Evidence
	if ev == nil {
		t.Fatalf("expected non-nil Evidence")
	}
	if ev.Work.EdgesInspected > 20 {
		t.Fatalf("pre-materialization edge bound violated: EdgesInspected=%d > 20", ev.Work.EdgesInspected)
	}
	if !ev.Truncated || ev.Status != search.ReviewEvidenceStatusPartial {
		t.Fatalf("expected Truncated=true and Status=partial, got truncated=%v status=%s", ev.Truncated, ev.Status)
	}
	if len(ev.Frontier) == 0 {
		t.Fatalf("expected non-empty Frontier on budget exhaustion")
	}
	if len(ev.Candidates) > 8 {
		t.Fatalf("expected PageSize <= 8, got %d", len(ev.Candidates))
	}
	// Sanity-check bounded allocation growth (< 32 MiB for a 20-edge bounded query).
	if memAfter.TotalAlloc > memBefore.TotalAlloc && (memAfter.TotalAlloc-memBefore.TotalAlloc) > 32<<20 {
		t.Fatalf("unexpectedly high allocations for bounded 20-edge query: %d bytes", memAfter.TotalAlloc-memBefore.TotalAlloc)
	}

	// Also verify packed_v2 doc fetch/decode caps before materialization.
	origAdj := st.CodeGraphAdj
	st.CodeGraphAdj = nil
	packedRes, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         baseSHA,
		Ref:             headSHA,
		IncludeEvidence: true,
		Evidence: &search.ReviewEvidenceOptions{
			MaxInspectedEdges: 20,
			MaxFetchedDocs:    10,
			PageSize:          8,
		},
	})
	st.CodeGraphAdj = origAdj
	if err != nil {
		t.Fatalf("packed bounded ReviewContext: %v", err)
	}
	if packedRes.Evidence.Work.DocsFetched > 10 {
		t.Fatalf("packed DocsFetched bound violated: %d > 10", packedRes.Evidence.Work.DocsFetched)
	}
	if packedRes.Evidence.Work.EdgesInspected > 20 {
		t.Fatalf("packed EdgesInspected bound violated: %d > 20", packedRes.Evidence.Work.EdgesInspected)
	}

	// Interrupted scan via cancelled context.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := eng.ReviewContext(cctx, search.ReviewContextOptions{
		BaseRef:         baseSHA,
		Ref:             headSHA,
		IncludeEvidence: true,
	}); err == nil {
		t.Fatalf("expected error on cancelled context")
	}
}

func TestReviewEvidence_CyclesAndPartialitySignals(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	reviewEvidenceRunGit(t, repoDir, "init", "-b", "main")

	reviewEvidenceWriteFile(t, repoDir, "cycle.go", `package demo

func cycleA(n int) int {
	if n <= 0 {
		return 0
	}
	return cycleB(n - 1)
}

func cycleB(n int) int {
	return cycleA(n - 1)
}
`)
	reviewEvidenceWriteFile(t, repoDir, "script.py", `def run(x):
    return x + 1
`)
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "base cycle + py")
	baseSHA := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	reviewEvidenceWriteFile(t, repoDir, "cycle.go", `package demo

func cycleA(n int) int {
	if n <= 0 {
		return 1
	}
	return cycleB(n - 1)
}

func cycleB(n int) int {
	return cycleA(n - 1)
}
`)
	reviewEvidenceWriteFile(t, repoDir, "script.py", `def run(x, flag=False):
    return x + 2
`)
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "modify cycleA and script.py")
	headSHA := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)
	res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         baseSHA,
		Ref:             headSHA,
		IncludeEvidence: true,
		Evidence: &search.ReviewEvidenceOptions{
			MaxParseBytes: 32, // intentionally tiny to trigger parse_byte_limit partiality
		},
	})
	if err != nil {
		t.Fatalf("ReviewContext(cycles): %v", err)
	}
	ev := res.Evidence
	if ev == nil {
		t.Fatalf("expected non-nil Evidence")
	}
	if ev.Status != search.ReviewEvidenceStatusPartial {
		t.Fatalf("expected Status=partial when parse_byte_limit is hit, got %s", ev.Status)
	}
	hasParseLimit := false
	for _, pr := range ev.PartialReasons {
		if pr.Code == "parse_byte_limit" {
			hasParseLimit = true
		}
	}
	if !hasParseLimit {
		t.Fatalf("expected parse_byte_limit in PartialReasons, got %+v", ev.PartialReasons)
	}
}

func TestReviewEvidence_HistoricalReplay556(t *testing.T) {
	const mirrorDir = "/mnt/fast4tb/treedb-mcp/mirrors/tree-db__treedb"
	const baseCommit = "86fb69bec0fb5393068efe9327bf6a7c29257c73"
	const headCommit = "86c803e74f98e39a941084f95e8c2d9a117833d3"

	if _, err := os.Stat(filepath.Join(mirrorDir, ".git")); err != nil {
		t.Skipf("local mirror %s unavailable: %v", mirrorDir, err)
	}
	checkCmd := exec.Command("git", "-C", mirrorDir, "cat-file", "-e", baseCommit+"^{commit}")
	if err := checkCmd.Run(); err != nil {
		t.Skipf("historical base commit %s not in local mirror: %v", baseCommit, err)
	}
	checkCmd2 := exec.Command("git", "-C", mirrorDir, "cat-file", "-e", headCommit+"^{commit}")
	if err := checkCmd2.Run(); err != nil {
		t.Skipf("historical head commit %s not in local mirror: %v", headCommit, err)
	}

	// Build a fast isolated git repo containing the exact historical files from baseCommit and headCommit.
	files := []string{
		"engine/db/vacuum_online.go",
		"engine/db/vacuum_offline.go",
		"engine/db/vacuum_collection_roots.go",
		"engine/db/leaf_generation_pack_rewrite.go",
	}
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "treedb-replay")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	reviewEvidenceRunGit(t, repoDir, "init", "-b", "main")

	gitShow := func(commit, path string) string {
		t.Helper()
		cmd := exec.Command("git", "-C", mirrorDir, "show", commit+":"+path)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git show %s:%s: %v", commit, path, err)
		}
		return string(out)
	}

	for _, f := range files {
		reviewEvidenceWriteFile(t, repoDir, f, gitShow(baseCommit, f))
	}
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "historical base "+baseCommit[:12])
	replayBase := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	cfg, err := config.DefaultConfig(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(tmp, "data")
	cfg.DisableGitHub = true
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo(replay base): %v", err)
	}

	reviewEvidenceRunGit(t, repoDir, "checkout", "-b", "pr-490")
	for _, f := range files {
		reviewEvidenceWriteFile(t, repoDir, f, gitShow(headCommit, f))
	}
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "historical head "+headCommit[:12])
	replayHead := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")
	reviewEvidenceRunGit(t, repoDir, "checkout", "main")

	eng := search.NewEngine(st)
	res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         replayBase,
		Ref:             replayHead,
		IncludeEvidence: true,
		Evidence: &search.ReviewEvidenceOptions{
			PageSize: 32,
		},
	})
	if err != nil {
		t.Fatalf("ReviewContext(replay 556): %v", err)
	}
	ev := res.Evidence
	if ev == nil {
		t.Fatalf("expected non-nil Evidence")
	}

	hasSite := func(path string, line int) (search.ReviewEvidenceCandidate, bool) {
		for _, c := range ev.Candidates {
			if c.Path == path && c.CallLine == line {
				return c, true
			}
		}
		return search.ReviewEvidenceCandidate{}, false
	}

	// Required sites from #556 / #566:
	// - vacuum_online.go:2554 (unchanged line inside changed file)
	// - vacuum_online.go:3408 (wrapper calling WithObserver)
	// - vacuum_online.go:3414 (wrapper passing false, false to WithOptionsAndObserver)
	// - migrated active calls: vacuum_online.go:1106 and vacuum_offline.go:274
	c2554, ok := hasSite("engine/db/vacuum_online.go", 2554)
	if !ok {
		t.Fatalf("missing engine/db/vacuum_online.go:2554 in candidates (got %d candidates)", len(ev.Candidates))
	}
	if !c2554.FileChanged || c2554.LineChanged {
		t.Fatalf("expected 2554 FileChanged=true, LineChanged=false; got file=%v line=%v", c2554.FileChanged, c2554.LineChanged)
	}
	if _, ok := hasSite("engine/db/vacuum_online.go", 3408); !ok {
		t.Fatalf("missing engine/db/vacuum_online.go:3408 in candidates")
	}
	c3414, ok := hasSite("engine/db/vacuum_online.go", 3414)
	if !ok {
		t.Fatalf("missing engine/db/vacuum_online.go:3414 in candidates")
	}
	if c3414.RouteKind != "default_literal" {
		t.Fatalf("expected 3414 RouteKind=default_literal, got %q (args=%+v)", c3414.RouteKind, c3414.Arguments)
	}
	_, ok1106 := hasSite("engine/db/vacuum_online.go", 1106)
	_, ok274 := hasSite("engine/db/vacuum_offline.go", 274)
	if !ok1106 && !ok274 {
		t.Fatalf("expected migrated active calls (vacuum_online.go:1106 or vacuum_offline.go:274) in candidates")
	}
	if len(ev.Frontier) == 0 {
		t.Fatalf("expected Frontier entries showing additional ancestor lookups beyond hop bound")
	}
}

func BenchmarkReviewEvidence(b *testing.B) {
	repoDir, baseSHA, headSHA, st := buildEvidenceOptionMigrationRepo(b)
	defer st.Close()
	eng := search.NewEngine(st)
	ctx := context.Background()

	b.Run("LegacyDisabled", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
				BaseRef:         baseSHA,
				Ref:             headSHA,
				IncludeEvidence: false,
			})
			if err != nil {
				b.Fatalf("ReviewContext(disabled): %v", err)
			}
			if res.Evidence != nil {
				b.Fatalf("expected nil Evidence when disabled")
			}
		}
	})

	b.Run("EvidenceEnabled_Overlay", func(b *testing.B) {
		var totalEdges, totalCands int64
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
				BaseRef:         baseSHA,
				Ref:             headSHA,
				IncludeEvidence: true,
			})
			if err != nil {
				b.Fatalf("ReviewContext(overlay): %v", err)
			}
			if res.Evidence == nil || len(res.Evidence.Candidates) == 0 {
				b.Fatalf("expected active evidence candidates")
			}
			totalEdges += int64(res.Evidence.Work.EdgesInspected)
			totalCands += int64(len(res.Evidence.Candidates))
		}
		b.StopTimer()
		b.ReportMetric(float64(totalEdges)/float64(b.N), "edges_inspected/op")
		b.ReportMetric(float64(totalCands)/float64(b.N), "candidates/op")
	})

	reviewEvidenceRunGit(b, repoDir, "checkout", "feat/options")
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		b.Fatalf("SyncRepo(head): %v", err)
	}

	b.Run("EvidenceEnabled_Indexed", func(b *testing.B) {
		var totalEdges, totalCands int64
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
				BaseRef:         baseSHA,
				Ref:             headSHA,
				IncludeEvidence: true,
			})
			if err != nil {
				b.Fatalf("ReviewContext(indexed): %v", err)
			}
			if res.Evidence == nil || len(res.Evidence.Candidates) == 0 {
				b.Fatalf("expected active evidence candidates")
			}
			totalEdges += int64(res.Evidence.Work.EdgesInspected)
			totalCands += int64(len(res.Evidence.Candidates))
		}
		b.StopTimer()
		b.ReportMetric(float64(totalEdges)/float64(b.N), "edges_inspected/op")
		b.ReportMetric(float64(totalCands)/float64(b.N), "candidates/op")
	})
}

func TestReviewEvidence_AmbiguousRemovedCallDoesNotStarveSamePackageSeed(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	reviewEvidenceRunGit(t, repoDir, "init", "-b", "main")
	reviewEvidenceRunGit(t, repoDir, "config", "user.email", "test@example.com")
	reviewEvidenceRunGit(t, repoDir, "config", "user.name", "Test")

	reviewEvidenceWriteFile(t, repoDir, "go.mod", "module example.com/seedprio\n\ngo 1.22\n")
	// Unrelated earlier-alphabetical packages defining generic Get() methods with many callers.
	var noisyA strings.Builder
	noisyA.WriteString("package aa\n\ntype BoxA struct{}\nfunc (BoxA) Get(k string) int { return len(k) }\n")
	for i := 0; i < 6; i++ {
		fmt.Fprintf(&noisyA, "func CallA%d(b BoxA) int { return b.Get(\"x\") }\n", i)
	}
	reviewEvidenceWriteFile(t, repoDir, "aa/box.go", noisyA.String())
	reviewEvidenceWriteFile(t, repoDir, "ab/box.go", "package ab\n\ntype BoxB struct{}\nfunc (BoxB) Get(k string) int { return len(k) }\nfunc CallB0(b BoxB) int { return b.Get(\"y\") }\n")

	// Target package later alphabetically than aa/ and ab/.
	baseEngine := `package zz

type Source interface{ Get(string) int }

func buildWithOpts(n int, compress bool) int {
	if compress {
		return n + 1
	}
	return n
}

func buildShort(n int) int {
	return buildWithOpts(n, false)
}

func legacyEntry(n int) int {
	return buildShort(n)
}

func activeEntry(src Source, n int) int {
	_ = src.Get("k")
	return buildShort(n)
}
`
	reviewEvidenceWriteFile(t, repoDir, "zz/engine.go", baseEngine)
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "base")
	baseSHA := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	headEngine := `package zz

type Source interface{ Get(string) int }

func buildWithOpts(n int, compress bool) int {
	if compress {
		return n + 1
	}
	return n
}

func buildShort(n int) int {
	return buildWithOpts(n, false)
}

func legacyEntry(n int) int {
	return buildShort(n)
}

func activeEntry(src Source, n int) int {
	return buildWithOpts(n, true)
}
`
	reviewEvidenceWriteFile(t, repoDir, "zz/engine.go", headEngine)
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "migrate activeEntry")
	headSHA := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	st, err := store.Open(config.Config{
		RepoDir:       repoDir,
		DataDir:       t.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)
	res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         baseSHA,
		Ref:             headSHA,
		IncludeEvidence: true,
		Evidence: &search.ReviewEvidenceOptions{
			MaxInspectedEdges: 6,
			MaxHops:           2,
			MaxSeeds:          8,
		},
	})
	if err != nil {
		t.Fatalf("ReviewContext: %v", err)
	}
	if res.Evidence == nil {
		t.Fatalf("expected non-nil Evidence")
	}
	foundLegacy := false
	for _, cand := range res.Evidence.Candidates {
		if cand.Path == "zz/engine.go" && cand.CallerName == "legacyEntry" {
			foundLegacy = true
			break
		}
	}
	if !foundLegacy {
		t.Fatalf("expected zz/engine.go legacyEntry caller to survive tight edge budget ahead of overloaded src.Get; seeds=%+v candidates=%+v", res.Evidence.Seeds, res.Evidence.Candidates)
	}
	if len(res.Evidence.Candidates) > 0 && res.Evidence.Candidates[0].AmbiguousMatches > 1 {
		t.Fatalf("expected unambiguous candidates to rank ahead of overloaded generic matches; got first=%+v", res.Evidence.Candidates[0])
	}
}

func TestPhraseSearchPunctuationOnlyReturnsEmptyWithNote(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	reviewEvidenceRunGit(t, repoDir, "init", "-b", "main")
	reviewEvidenceRunGit(t, repoDir, "config", "user.email", "test@example.com")
	reviewEvidenceRunGit(t, repoDir, "config", "user.name", "Test")
	reviewEvidenceWriteFile(t, repoDir, "main.go", "package main\nfunc f() { x := 1; _ = x }\n")
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "init")
	headSHA := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	st, err := store.Open(config.Config{
		RepoDir:       repoDir,
		DataDir:       t.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}
	eng := search.NewEngine(st)
	resp, err := eng.PhraseSearch(ctx, search.PhraseOptions{
		Phrase: ":=",
		Ref:    headSHA,
		TopK:   5,
	})
	if err != nil {
		t.Fatalf("expected non-error empty response for punctuation-only phrase, got err=%v", err)
	}
	if len(resp.Hits) != 0 {
		t.Fatalf("expected 0 hits, got %d", len(resp.Hits))
	}
	if resp.Snapshot == nil || resp.Snapshot.VerifiedCommit != headSHA {
		t.Fatalf("expected verified snapshot %s, got %+v", headSHA, resp.Snapshot)
	}
	if len(resp.Notes) == 0 {
		t.Fatalf("expected actionable note for punctuation-only phrase_search")
	}
}

func TestReviewEvidence_LevelByLevelBFSProtectsSecondSeedDirectCaller(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	reviewEvidenceRunGit(t, repoDir, "init", "-b", "main")
	reviewEvidenceRunGit(t, repoDir, "config", "user.email", "test@example.com")
	reviewEvidenceRunGit(t, repoDir, "config", "user.name", "Test")
	reviewEvidenceWriteFile(t, repoDir, "go.mod", "module example.com/lvlbfs\n\ngo 1.22\n")

	var fanout strings.Builder
	fanout.WriteString("package p\n\nfunc MidA() int { return SeedA(1) }\n")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&fanout, "func TopA%d() int { return MidA() }\n", i)
	}
	fanout.WriteString("func DirectB() int { return SeedB(2) }\n")
	reviewEvidenceWriteFile(t, repoDir, "p/callers.go", fanout.String())

	reviewEvidenceWriteFile(t, repoDir, "p/seeds.go", "package p\n\nfunc SeedA(x int) int { return x }\nfunc SeedB(x int) int { return x }\n")
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "base")
	baseSHA := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	reviewEvidenceWriteFile(t, repoDir, "p/seeds.go", "package p\n\nfunc SeedA(x int) int { return x + 1 }\nfunc SeedB(x int) int { return x + 2 }\n")
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "head")
	headSHA := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	st, err := store.Open(config.Config{
		RepoDir:       repoDir,
		DataDir:       t.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)
	// Edge budget of 4 is enough for SeedA hop-1 (1 edge) + SeedB hop-1 (1 edge),
	// but NOT enough for SeedA hop-2 (8 edges). Level-by-level BFS must discover
	// DirectB before MidA's hop-2 fanout exhausts the edge budget.
	res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         baseSHA,
		Ref:             headSHA,
		IncludeEvidence: true,
		Evidence: &search.ReviewEvidenceOptions{
			MaxInspectedEdges: 4,
			MaxHops:           2,
			MaxSeeds:          8,
		},
	})
	if err != nil {
		t.Fatalf("ReviewContext: %v", err)
	}
	if res.Evidence == nil {
		t.Fatalf("expected non-nil Evidence")
	}
	var sawMidA, sawDirectB bool
	for _, c := range res.Evidence.Candidates {
		if c.CallerName == "MidA" {
			sawMidA = true
		}
		if c.CallerName == "DirectB" {
			sawDirectB = true
		}
	}
	if !sawMidA || !sawDirectB {
		t.Fatalf("expected both hop-1 callers (MidA=%v, DirectB=%v) to survive tight edge budget; candidates=%+v", sawMidA, sawDirectB, res.Evidence.Candidates)
	}
	if res.Evidence.Status != search.ReviewEvidenceStatusPartial {
		t.Fatalf("expected partial status when hop-2 exhausts edge budget, got %s", res.Evidence.Status)
	}
}

func TestReviewEvidence_PerSeedCapProtectsSecondSeedFirstHopCaller(t *testing.T) {
	ctx := context.Background()
	repoDir := t.TempDir()
	reviewEvidenceRunGit(t, repoDir, "init", "-b", "main")
	reviewEvidenceRunGit(t, repoDir, "config", "user.email", "test@example.com")
	reviewEvidenceRunGit(t, repoDir, "config", "user.name", "Test")
	reviewEvidenceWriteFile(t, repoDir, "go.mod", "module example.com/perseed\n\ngo 1.22\n")

	var fanout strings.Builder
	fanout.WriteString("package p\n\n")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&fanout, "func DirectA%d() int { return SeedA(%d) }\n", i, i)
	}
	fanout.WriteString("func DirectB() int { return SeedB(99) }\n")
	reviewEvidenceWriteFile(t, repoDir, "p/callers.go", fanout.String())

	reviewEvidenceWriteFile(t, repoDir, "p/seeds.go", "package p\n\nfunc SeedA(x int) int { return x }\nfunc SeedB(x int) int { return x }\n")
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "base")
	baseSHA := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	reviewEvidenceWriteFile(t, repoDir, "p/seeds.go", "package p\n\nfunc SeedA(x int) int { return x + 1 }\nfunc SeedB(x int) int { return x + 2 }\n")
	reviewEvidenceRunGit(t, repoDir, "add", ".")
	reviewEvidenceRunGit(t, repoDir, "commit", "-m", "head")
	headSHA := reviewEvidenceRunGit(t, repoDir, "rev-parse", "HEAD")

	st, err := store.Open(config.Config{
		RepoDir:       repoDir,
		DataDir:       t.TempDir(),
		DisableGitHub: true,
		DisableWatch:  true,
	}, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if _, err := ingest.SyncRepo(ctx, st, ingest.RepoSyncOptions{}); err != nil {
		t.Fatalf("SyncRepo: %v", err)
	}

	eng := search.NewEngine(st)
	// SeedA has 8 hop-1 callers, exceeding the global budget of 6. With the per-seed
	// cap (3), SeedA cannot exhaust the global budget and SeedB's DirectB survives.
	res, err := eng.ReviewContext(ctx, search.ReviewContextOptions{
		BaseRef:         baseSHA,
		Ref:             headSHA,
		IncludeEvidence: true,
		Evidence: &search.ReviewEvidenceOptions{
			MaxInspectedEdges: 6,
			MaxHops:           1,
			MaxSeeds:          8,
		},
	})
	if err != nil {
		t.Fatalf("ReviewContext: %v", err)
	}
	sawDirectB := false
	for _, c := range res.Evidence.Candidates {
		if c.CallerName == "DirectB" {
			sawDirectB = true
			break
		}
	}
	if !sawDirectB {
		t.Fatalf("expected DirectB hop-1 caller to survive high-fan-in SeedA under per-seed cap; candidates=%+v", res.Evidence.Candidates)
	}
}
