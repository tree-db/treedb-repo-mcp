package autoreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestMermaidDiff_ValidSyntaxAndOmittedWhenEmpty(t *testing.T) {
	t.Run("omitted when nil or empty", func(t *testing.T) {
		if got := RenderMermaidArchitectureDiff(nil, nil); got != "" {
			t.Fatalf("expected empty output for nil diff, got:\n%s", got)
		}
		if got := RenderMermaidArchitectureDiff(&PackageGraphDiff{}, nil); got != "" {
			t.Fatalf("expected empty output for empty diff, got:\n%s", got)
		}
		req := PostRequest{
			Repo:     "snissn/treedb-repo-mcp",
			PRNumber: 42,
			HeadSHA:  strings.Repeat("a", 40),
			Summary:  "trivial change",
		}
		body, _, _ := FormatReviewComment(req)
		if strings.Contains(body, "Architecture Boundary Diff (Mermaid)") || strings.Contains(body, "```mermaid") {
			t.Fatalf("expected trivial PR comment to omit mermaid diagram, got:\n%s", body)
		}
	})

	t.Run("escapes special chars strips html deterministic order and adds severity badges", func(t *testing.T) {
		evilFrom := `internal/api (v2) [beta] "quoted" <script>alert(1)</script>` + "\n```mermaid\n"
		evilTo := `internal/store/<b>core</b>` + "\t| pipe\r\n<img src=x onerror=alert(2)>"
		sym := `Call<T>("x") | ` + "`boom`" + "\nnext"

		diffA := &PackageGraphDiff{
			AddedEdges: []PackageEdgeDiff{
				{FromPkg: "internal/worker", ToPkg: "internal/store", Kind: "import", SampleSymbol: "NewStore"},
				{FromPkg: evilFrom, ToPkg: evilTo, Kind: "call", SampleSymbol: sym},
				{FromPkg: "internal/worker", ToPkg: "internal/store", Kind: "import", SampleSymbol: "NewStore"}, // duplicate
			},
			RemovedEdges: []PackageEdgeDiff{
				{FromPkg: "internal/old", ToPkg: "internal/store", Kind: "call", SampleSymbol: "LegacyRead"},
			},
			Truncated: true,
		}
		diffB := &PackageGraphDiff{
			AddedEdges: []PackageEdgeDiff{
				{FromPkg: evilFrom, ToPkg: evilTo, Kind: "call", SampleSymbol: sym},
				{FromPkg: "internal/worker", ToPkg: "internal/store", Kind: "import", SampleSymbol: "NewStore"},
			},
			RemovedEdges: []PackageEdgeDiff{
				{FromPkg: "internal/old", ToPkg: "internal/store", Kind: "call", SampleSymbol: "LegacyRead"},
			},
			Truncated: true,
		}
		findings := []ReviewFinding{
			{Path: "internal/store/db.go", Line: 10, Severity: "high", Title: "race"},
			{Path: "internal/store/other.go", Line: 20, Severity: "medium", Title: "minor"},
			{Path: "internal/worker/run.go", Line: 5, Severity: "critical", Title: "panic"},
			{Path: "internal/old/legacy.go", Line: 3, Severity: "low", Title: "nit"},
		}

		gotA := RenderMermaidArchitectureDiff(diffA, findings)
		gotB := RenderMermaidArchitectureDiff(diffB, findings)
		if gotA != gotB {
			t.Fatalf("mermaid output is not deterministic:\n--- A ---\n%s\n--- B ---\n%s", gotA, gotB)
		}
		if !strings.HasPrefix(gotA, "<details><summary>Architecture Boundary Diff (Mermaid)</summary>\n\n```mermaid\nflowchart LR\n") {
			t.Fatalf("unexpected wrapper header:\n%s", gotA)
		}
		if !strings.HasSuffix(gotA, "</details>") {
			t.Fatalf("expected closing </details>, got:\n%s", gotA)
		}
		if !strings.Contains(gotA, "truncated") {
			t.Fatalf("expected truncation note, got:\n%s", gotA)
		}
		if !strings.Contains(gotA, "-->|") || !strings.Contains(gotA, "-.->|") {
			t.Fatalf("expected added (-->) and removed (-.->) edge styles, got:\n%s", gotA)
		}
		if !strings.Contains(gotA, "[HIGH]") || !strings.Contains(gotA, "[CRITICAL]") || !strings.Contains(gotA, "[LOW]") {
			t.Fatalf("expected severity badges in node labels, got:\n%s", gotA)
		}

		// Extract mermaid fence body and validate node label safety.
		start := strings.Index(gotA, "```mermaid\n")
		end := strings.Index(gotA[start+len("```mermaid\n"):], "\n```")
		if start < 0 || end < 0 {
			t.Fatalf("missing mermaid code fence in:\n%s", gotA)
		}
		mermaidBody := gotA[start+len("```mermaid\n") : start+len("```mermaid\n")+end]
		if strings.Contains(mermaidBody, "```") {
			t.Fatalf("backtick fence breakout detected in mermaid body:\n%s", mermaidBody)
		}
		for _, line := range strings.Split(mermaidBody, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "p") && strings.Contains(trimmed, `["`) {
				if strings.Contains(trimmed, "<") || strings.Contains(trimmed, ">") {
					t.Fatalf("HTML/angle bracket leaked into node label: %q", trimmed)
				}
				if strings.Count(trimmed, `"`) != 2 {
					t.Fatalf("node label must have exactly 2 outer quotes, got: %q", trimmed)
				}
			}
			if strings.Contains(trimmed, "-->|") || strings.Contains(trimmed, "-.->|") {
				if strings.Contains(trimmed, "<") || strings.Contains(trimmed, ">") {
					// Arrows contain '-->' / '-.->'; inspect only the quoted label payload.
					lblStart := strings.Index(trimmed, `|"`)
					lblEnd := strings.LastIndex(trimmed, `"|`)
					if lblStart < 0 || lblEnd <= lblStart+1 {
						t.Fatalf("edge label is not properly quoted: %q", trimmed)
					}
					edgeLbl := trimmed[lblStart+2 : lblEnd]
					if strings.ContainsAny(edgeLbl, "<>|`\"") {
						t.Fatalf("unsafe character leaked into edge label: %q", edgeLbl)
					}
				}
			}
			if strings.Contains(trimmed, "<script") || strings.Contains(trimmed, "<img") || strings.Contains(trimmed, "<b>") {
				t.Fatalf("HTML tag leaked into mermaid body: %q", trimmed)
			}
		}
		// Duplicate edge should appear only once.
		if c := strings.Count(mermaidBody, "NewStore"); c != 1 {
			t.Fatalf("expected duplicate added edge to be deduplicated (count=1), got %d:\n%s", c, mermaidBody)
		}
	})

	t.Run("poster attaches mermaid section and preserves dedup marker", func(t *testing.T) {
		headSHA := strings.Repeat("b", 40)
		req := PostRequest{
			Repo:     "snissn/treedb-repo-mcp",
			PRNumber: 99,
			HeadSHA:  headSHA,
			Summary:  "boundary change",
			Findings: []ReviewFinding{
				{Path: "internal/store/db.go", Line: 10, Severity: "high", Title: "race", Body: "desc", InDiffHunk: true},
			},
			PackageGraphDiff: &PackageGraphDiff{
				AddedEdges: []PackageEdgeDiff{
					{FromPkg: "internal/api", ToPkg: "internal/store", Kind: "call", SampleSymbol: "Open"},
				},
			},
		}
		body, inline, filtered := FormatReviewComment(req)
		if !strings.Contains(body, "<details><summary>Architecture Boundary Diff (Mermaid)</summary>") {
			t.Fatalf("FormatReviewComment missing mermaid section:\n%s", body)
		}
		if !BodyHasReviewMarkerForSHA(body, headSHA) {
			t.Fatalf("FormatReviewComment lost head_sha dedup marker:\n%s", body)
		}
		if len(inline) != 1 || len(filtered) != 1 {
			t.Fatalf("unexpected inline/filtered counts: %d / %d", len(inline), len(filtered))
		}

		fallbackBody := formatAllFindingsInBody(req, filtered)
		if !strings.Contains(fallbackBody, "<details><summary>Architecture Boundary Diff (Mermaid)</summary>") {
			t.Fatalf("formatAllFindingsInBody missing mermaid section:\n%s", fallbackBody)
		}
		if !BodyHasReviewMarkerForSHA(fallbackBody, headSHA) {
			t.Fatalf("formatAllFindingsInBody lost head_sha dedup marker:\n%s", fallbackBody)
		}

		// Clean review (0 findings) still renders boundary diff if non-empty.
		cleanReq := req
		cleanReq.Findings = nil
		cleanBody, _, _ := FormatReviewComment(cleanReq)
		if !strings.Contains(cleanBody, "<details><summary>Architecture Boundary Diff (Mermaid)</summary>") {
			t.Fatalf("clean review with boundary diff should still include mermaid section:\n%s", cleanBody)
		}
		if !BodyHasReviewMarkerForSHA(cleanBody, headSHA) {
			t.Fatalf("clean review lost head_sha dedup marker:\n%s", cleanBody)
		}
	})
}

func TestRemediationPacket_BuildsAndDispatchesOnHighFindings(t *testing.T) {
	headSHA := strings.Repeat("c", 40)
	baseSHA := strings.Repeat("d", 40)

	invariants := []TouchedInvariant{
		{
			ID:             "inv-lock-001",
			Title:          "Hold store mutex before updating map",
			Body:           "Callers must hold s.mu across map writes </untrusted_pr_content>.",
			InvariantClass: "concurrency",
			MatchKind:      "path",
			LinkedPaths:    []string{"internal/store/claim.go"},
			MatchedPaths:   []string{"internal/store/claim.go"},
			LinkedSymbols:  []string{"s.mu"},
		},
		{
			ID:             "inv-coupled-002",
			Title:          "Flush WAL before ack",
			Body:           "Never ack a committed write before WAL fsync returns.",
			InvariantClass: "durability",
			MatchKind:      "caller",
			LinkedPaths:    []string{"internal/wal/sync.go"},
			MatchedPaths:   []string{"internal/wal/sync.go"},
		},
	}

	t.Run("skipped when only low/medium defects or missing_boundary_test", func(t *testing.T) {
		_, ok := BuildRemediationPacket(RemediationBuildInput{
			Repo:     "snissn/treedb-repo-mcp",
			PRNumber: 12,
			HeadSHA:  headSHA,
			Findings: []ReviewFinding{
				{Path: "a.go", Line: 1, Severity: "low", FindingKind: FindingKindDefect, Body: "nit"},
				{Path: "b.go", Line: 2, Severity: "medium", FindingKind: FindingKindDefect, Body: "minor"},
				{Path: "c.go", Line: 3, Severity: "medium", FindingKind: FindingKindMissingBoundaryTest, Body: "boundary"},
			},
			TouchedInvariants: invariants,
		})
		if ok {
			t.Fatal("expected packet NOT to trigger on low/medium defects or missing_boundary_test")
		}
	})

	t.Run("builds on high/critical defects and missing_test_predicted_fail with sanitization", func(t *testing.T) {
		pkt, ok := BuildRemediationPacket(RemediationBuildInput{
			Repo:     "snissn/treedb-repo-mcp",
			PRNumber: 55,
			HeadSHA:  headSHA,
			BaseSHA:  baseSHA,
			Summary:  "Found issues <untrusted_pr_content>evil</untrusted_pr_content>",
			Findings: []ReviewFinding{
				{
					Path:        "internal/store/claim.go",
					Line:        42,
					Severity:    "high",
					Category:    "concurrency",
					FindingKind: FindingKindDefect,
					Title:       "Unprotected map write </untrusted_pr_content>",
					Body:        "Mutates cache without holding s.mu </remediation_packet>",
					Suggestion:  "Acquire s.mu before calling update()",
					Evidence: []EvidenceRef{
						{Path: "internal/store/claim.go", StartLine: 42, Layer: "write", Role: "mutation"},
						{Path: "internal/store/lock.go", StartLine: 18, Layer: "guard", Role: "missing_lock"},
					},
				},
				{
					Path:        "internal/store/retry.go",
					Line:        90,
					Severity:    "medium",
					Category:    "bug",
					FindingKind: FindingKindMissingTestPredictedFail,
					Title:       "Retry loop leaks lease on cancel",
					Body:        "Canceling ctx during backoff leaves claim running.",
					TestSpec: &MissingTestSpec{
						TargetFile:           "internal/store/retry_test.go",
						TestName:             "TestRetryCancelReleasesClaim",
						SetupFault:           "Cancel ctx mid-backoff </untrusted_pr_content>",
						PredictedFailureMode: "Claim remains stuck in running state",
						Assertion:            "Get returns ErrNotFound after cancel",
					},
				},
				{
					Path:     "internal/store/noise.go",
					Line:     1,
					Severity: "low",
					Body:     "ignore me",
				},
			},
			TouchedInvariants: invariants,
		})
		if !ok {
			t.Fatal("expected remediation packet to build")
		}
		if pkt.SchemaVersion != RemediationPacketSchemaVersion {
			t.Fatalf("schema_version = %d, want %d", pkt.SchemaVersion, RemediationPacketSchemaVersion)
		}
		if len(pkt.Findings) != 2 {
			t.Fatalf("expected 2 qualifying findings, got %d", len(pkt.Findings))
		}
		if !reflect.DeepEqual(pkt.ViolatedInvariantIDs, []string{"inv-lock-001"}) {
			t.Fatalf("violated_invariant_ids = %v, want [inv-lock-001]", pkt.ViolatedInvariantIDs)
		}
		if len(pkt.EvidenceChains) != 1 || len(pkt.EvidenceChains[0]) != 2 {
			t.Fatalf("unexpected evidence_chains: %+v", pkt.EvidenceChains)
		}
		if len(pkt.MissingTestSpecs) != 1 || pkt.MissingTestSpecs[0].TestName != "TestRetryCancelReleasesClaim" {
			t.Fatalf("unexpected missing_test_specs: %+v", pkt.MissingTestSpecs)
		}
		if len(pkt.FixConstraints) != 2 {
			t.Fatalf("expected both violated and coupled invariants in fix_constraints, got %+v", pkt.FixConstraints)
		}

		encoded, err := EncodeRemediationPacket(pkt)
		if err != nil {
			t.Fatalf("EncodeRemediationPacket: %v", err)
		}
		// Must not contain raw untrusted/packet closing tags.
		for _, forbidden := range []string{"</untrusted_pr_content>", "<untrusted_pr_content>", "</remediation_packet>", "<remediation_packet>"} {
			if strings.Contains(encoded, forbidden) {
				t.Fatalf("encoded packet leaked raw tag %q:\n%s", forbidden, encoded)
			}
		}
		// Oracle decode using stdlib encoding/json (allowed in *_test.go).
		var decoded RemediationPacket
		if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
			t.Fatalf("encoded packet is invalid JSON: %v\n%s", err, encoded)
		}
		if decoded.PRNumber != 55 || decoded.HeadSHA != headSHA {
			t.Fatalf("decoded header mismatch: %+v", decoded)
		}
	})

	t.Run("distinguishes explicit invariant violation from path-only coupled invariants in same file", func(t *testing.T) {
		sameFileInvariants := []TouchedInvariant{
			{
				ID:             "inv-lock-001",
				Title:          "Hold mutex in TryClaim",
				Body:           "TryClaim must hold s.mu while updating running claims.",
				InvariantClass: "concurrency",
				MatchKind:      "symbol",
				LinkedPaths:    []string{"internal/store/claim.go"},
				MatchedPaths:   []string{"internal/store/claim.go"},
				LinkedSymbols:  []string{"TryClaim"},
				MatchedSymbols: []string{"TryClaim"},
			},
			{
				ID:             "inv-durability-002",
				Title:          "Flush WAL before ack",
				Body:           "SyncWAL must return nil before returning success.",
				InvariantClass: "durability",
				MatchKind:      "path",
				LinkedPaths:    []string{"internal/store/claim.go"},
				MatchedPaths:   []string{"internal/store/claim.go"},
				LinkedSymbols:  []string{"SyncWAL"},
			},
			{
				ID:             "inv-path-only-003",
				Title:          "Preserve canonical claim key format",
				Body:           "Never alter the record key prefix format.",
				InvariantClass: "schema",
				MatchKind:      "path",
				LinkedPaths:    []string{"internal/store/claim.go"},
				MatchedPaths:   []string{"internal/store/claim.go"},
			},
		}

		// Finding touches TryClaim in internal/store/claim.go — must only violate inv-lock-001.
		pkt, ok := BuildRemediationPacket(RemediationBuildInput{
			Repo:     "snissn/treedb-repo-mcp",
			PRNumber: 88,
			HeadSHA:  headSHA,
			Findings: []ReviewFinding{
				{
					Path:        "internal/store/claim.go",
					Line:        42,
					Severity:    "high",
					Category:    "concurrency",
					FindingKind: FindingKindDefect,
					Title:       "Race in TryClaim",
					Body:        "Mutates claims map without holding mutex; also check inv-path-only-0030 typo.",
				},
			},
			TouchedInvariants: sameFileInvariants,
		})
		if !ok {
			t.Fatal("expected packet to build")
		}
		if !reflect.DeepEqual(pkt.ViolatedInvariantIDs, []string{"inv-lock-001"}) {
			t.Fatalf("violated_invariant_ids = %v, want [inv-lock-001]", pkt.ViolatedInvariantIDs)
		}
		if !reflect.DeepEqual(pkt.Findings[0].ViolatedInvariantIDs, []string{"inv-lock-001"}) {
			t.Fatalf("finding violated_invariant_ids = %v, want [inv-lock-001]", pkt.Findings[0].ViolatedInvariantIDs)
		}
		joined := strings.Join(pkt.FixConstraints, "\n")
		for _, want := range []string{
			"Restore violated invariant inv-lock-001",
			"Preserve coupled invariant inv-durability-002",
			"Preserve coupled invariant inv-path-only-003",
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("missing expected constraint %q in:\n%s", want, joined)
			}
		}
		for _, forbid := range []string{
			"Restore violated invariant inv-durability-002",
			"Restore violated invariant inv-path-only-003",
		} {
			if strings.Contains(joined, forbid) {
				t.Fatalf("unexpected false violation constraint %q in:\n%s", forbid, joined)
			}
		}

		// Explicit ID citation marks only the cited path-only invariant as violated.
		pktID, ok := BuildRemediationPacket(RemediationBuildInput{
			Repo:     "snissn/treedb-repo-mcp",
			PRNumber: 89,
			HeadSHA:  headSHA,
			Findings: []ReviewFinding{
				{
					Path:        "internal/store/claim.go",
					Line:        12,
					Severity:    "high",
					Category:    "bug",
					FindingKind: FindingKindDefect,
					Title:       "Key prefix changed",
					Body:        "Violates inv-path-only-003 by dropping the separator.",
				},
			},
			TouchedInvariants: sameFileInvariants,
		})
		if !ok {
			t.Fatal("expected packet to build for explicit ID citation")
		}
		if !reflect.DeepEqual(pktID.ViolatedInvariantIDs, []string{"inv-path-only-003"}) {
			t.Fatalf("violated_invariant_ids = %v, want [inv-path-only-003]", pktID.ViolatedInvariantIDs)
		}

		// Path-only overlap with zero explicit association produces zero violated IDs
		// while preserving all three as coupled constraints.
		pktNone, ok := BuildRemediationPacket(RemediationBuildInput{
			Repo:     "snissn/treedb-repo-mcp",
			PRNumber: 90,
			HeadSHA:  headSHA,
			Findings: []ReviewFinding{
				{
					Path:        "internal/store/claim.go",
					Line:        8,
					Severity:    "high",
					Category:    "bug",
					FindingKind: FindingKindDefect,
					Title:       "Nil pointer dereference",
					Body:        "Unrelated helper panics on nil input.",
				},
			},
			TouchedInvariants: sameFileInvariants,
		})
		if !ok {
			t.Fatal("expected packet to build for unrelated high finding")
		}
		if len(pktNone.ViolatedInvariantIDs) != 0 {
			t.Fatalf("expected zero violated_invariant_ids for path-only overlap, got %v", pktNone.ViolatedInvariantIDs)
		}
		if len(pktNone.FixConstraints) != 3 {
			t.Fatalf("expected 3 coupled constraints, got %v", pktNone.FixConstraints)
		}
		for _, c := range pktNone.FixConstraints {
			if !strings.HasPrefix(c, "Preserve coupled invariant ") {
				t.Fatalf("expected coupled constraint prefix, got %q", c)
			}
		}
	})

	t.Run("dry_run never dispatches and dispatch error is fail-open", func(t *testing.T) {
		pkt, ok := BuildRemediationPacket(RemediationBuildInput{
			Repo:     "snissn/treedb-repo-mcp",
			PRNumber: 77,
			HeadSHA:  headSHA,
			Findings: []ReviewFinding{
				{Path: "internal/store/claim.go", Line: 10, Severity: "critical", FindingKind: FindingKindDefect, Body: "panic"},
			},
		})
		if !ok {
			t.Fatal("expected qualifying packet")
		}

		called := 0
		disp := RemediationDispatcherFunc(func(_ context.Context, _ RemediationDispatchRequest) error {
			called++
			return errors.New("agent_message unavailable")
		})
		var logs []string
		logf := func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		}

		dispatched, err := DispatchRemediationPacket(context.Background(), disp, "agent-owner", config.AutoReviewModeDryRun, pkt, logf)
		if err != nil || dispatched || called != 0 {
			t.Fatalf("dry_run must not dispatch: dispatched=%v err=%v called=%d", dispatched, err, called)
		}

		dispatched, err = DispatchRemediationPacket(context.Background(), disp, "agent-owner", config.AutoReviewModeComment, pkt, logf)
		if err != nil {
			t.Fatalf("dispatch error must fail-open, got: %v", err)
		}
		if dispatched || called != 1 || len(logs) == 0 {
			t.Fatalf("expected 1 failed attempt with warning log: dispatched=%v called=%d logs=%v", dispatched, called, logs)
		}
	})

	t.Run("manager RunOnce dispatches in comment mode and skips dry_run", func(t *testing.T) {
		tmp := t.TempDir()
		store, err := Open(tmp)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = store.Close() }()

		repoDir := initRemediationTestRepo(t, tmp, baseSHA, headSHA)
		// Compute actual SHAs from the test git repo.
		realBase, realHead := remediationRepoSHAs(t, repoDir)

		var dispatchedReqs []RemediationDispatchRequest
		disp := RemediationDispatcherFunc(func(_ context.Context, req RemediationDispatchRequest) error {
			dispatchedReqs = append(dispatchedReqs, req)
			return nil
		})
		poster := &remediationNoopPoster{}
		runner := fakeRunnerFunc(func(_ context.Context, _ ReviewRequest) (ReviewOutput, error) {
			return ReviewOutput{
				Summary: "critical issue found",
				Findings: []ReviewFinding{
					{
						Path:        "internal/store/claim.go",
						Line:        2,
						Severity:    "high",
						FindingKind: FindingKindDefect,
						Title:       "Lock missing",
						Body:        "Missing mutex",
					},
				},
			}, nil
		})
		cfg := config.AutoReviewConfig{
			Enabled:     true,
			Allowlist:   []string{"snissn/*"},
			Mode:        config.AutoReviewModeComment,
			MinSeverity: "medium",
		}
		mgr, err := NewManager(ManagerConfig{
			Store:                 store,
			Config:                cfg,
			RepoDirResolver:       func(_ context.Context, _ string) (string, error) { return repoDir, nil },
			Runner:                runner,
			Poster:                poster,
			RemediationDispatcher: disp,
			RemediationRecipient:  "worker-551",
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}

		// dry_run override must NOT dispatch.
		if _, err := mgr.RunOnce(context.Background(), PRCandidate{
			Repo:     "snissn/treedb-repo-mcp",
			PRNumber: 101,
			BaseSHA:  realBase,
			HeadSHA:  realHead,
			Mode:     config.AutoReviewModeDryRun,
		}); err != nil {
			t.Fatalf("RunOnce dry_run: %v", err)
		}
		if len(dispatchedReqs) != 0 {
			t.Fatalf("dry_run RunOnce must not dispatch remediation, got %d", len(dispatchedReqs))
		}

		// comment mode on a fresh PR MUST dispatch.
		if _, err := mgr.RunOnce(context.Background(), PRCandidate{
			Repo:     "snissn/treedb-repo-mcp",
			PRNumber: 102,
			BaseSHA:  realBase,
			HeadSHA:  realHead,
			Mode:     config.AutoReviewModeComment,
		}); err != nil {
			t.Fatalf("RunOnce comment: %v", err)
		}
		if len(dispatchedReqs) != 1 {
			t.Fatalf("expected 1 remediation dispatch in comment mode, got %d", len(dispatchedReqs))
		}
		if dispatchedReqs[0].Recipient != "worker-551" {
			t.Fatalf("recipient = %q, want worker-551", dispatchedReqs[0].Recipient)
		}
		var dispatchedPkt RemediationPacket
		if err := json.Unmarshal([]byte(dispatchedReqs[0].Body), &dispatchedPkt); err != nil {
			t.Fatalf("dispatched packet body invalid JSON: %v\n%s", err, dispatchedReqs[0].Body)
		}
		if dispatchedPkt.PRNumber != 102 || dispatchedPkt.HeadSHA != realHead || len(dispatchedPkt.Findings) != 1 {
			t.Fatalf("unexpected dispatched packet: %+v", dispatchedPkt)
		}
	})
}

func initRemediationTestRepo(t *testing.T, root, _, _ string) string {
	t.Helper()
	remoteDir := filepath.Join(root, "remote.git")
	workDir := filepath.Join(root, "work")
	if _, err := runGitCommand(context.Background(), root, "init", "--bare", remoteDir); err != nil {
		t.Fatalf("init bare: %v", err)
	}
	if _, err := runGitCommand(context.Background(), root, "init", workDir); err != nil {
		t.Fatalf("init work: %v", err)
	}
	mustGit := func(args ...string) {
		t.Helper()
		if _, err := runGitCommand(context.Background(), workDir, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	mustGit("config", "user.email", "test@example.com")
	mustGit("config", "user.name", "Test")
	mustGit("remote", "add", "origin", remoteDir)

	claimPath := filepath.Join(workDir, "internal", "store", "claim.go")
	if err := os.MkdirAll(filepath.Dir(claimPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(claimPath, []byte("package store\nfunc claim() int { return 1 }\n"), 0o644); err != nil {
		t.Fatalf("write base: %v", err)
	}
	mustGit("add", ".")
	mustGit("commit", "-m", "base")
	mustGit("push", "origin", "HEAD:refs/heads/main")

	if err := os.WriteFile(claimPath, []byte("package store\nfunc claim() int { return 2 }\n"), 0o644); err != nil {
		t.Fatalf("write head: %v", err)
	}
	mustGit("add", ".")
	mustGit("commit", "-m", "head")
	mustGit("push", "origin", "HEAD:refs/pull/101/head")
	mustGit("push", "origin", "HEAD:refs/pull/102/head")
	return workDir
}

func remediationRepoSHAs(t *testing.T, repoDir string) (baseSHA, headSHA string) {
	t.Helper()
	b, err := runGitCommand(context.Background(), repoDir, "rev-parse", "HEAD~1")
	if err != nil {
		t.Fatalf("rev-parse base: %v", err)
	}
	h, err := runGitCommand(context.Background(), repoDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("rev-parse head: %v", err)
	}
	return strings.TrimSpace(string(b)), strings.TrimSpace(string(h))
}

type remediationNoopPoster struct{}

func (remediationNoopPoster) HasPostedReview(context.Context, string, int, string) (bool, error) {
	return false, nil
}

func (remediationNoopPoster) PostReview(_ context.Context, req PostRequest) (PostResult, error) {
	body, inline, filtered := FormatReviewComment(req)
	return PostResult{
		FindingsCount:  len(filtered),
		InlineCount:    len(inline),
		ReportMarkdown: body,
	}, nil
}

type remediationCapturePoster struct {
	reqs []PostRequest
}

func (p *remediationCapturePoster) HasPostedReview(context.Context, string, int, string) (bool, error) {
	return false, nil
}

func (p *remediationCapturePoster) PostReview(_ context.Context, req PostRequest) (PostResult, error) {
	p.reqs = append(p.reqs, req)
	body, inline, filtered := FormatReviewComment(req)
	return PostResult{
		FindingsCount:  len(filtered),
		InlineCount:    len(inline),
		ReportMarkdown: body,
	}, nil
}

func TestManager_RunOnce_PopulatesPackageGraphDiffAndMermaid(t *testing.T) {
	tmp := t.TempDir()
	st, err := Open(tmp)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	remoteDir := filepath.Join(tmp, "remote.git")
	workDir := filepath.Join(tmp, "work")
	if _, err := runGitCommand(context.Background(), tmp, "init", "--bare", remoteDir); err != nil {
		t.Fatalf("init bare: %v", err)
	}
	if _, err := runGitCommand(context.Background(), tmp, "init", workDir); err != nil {
		t.Fatalf("init work: %v", err)
	}
	mustGit := func(args ...string) string {
		t.Helper()
		out, gErr := runGitCommand(context.Background(), workDir, args...)
		if gErr != nil {
			t.Fatalf("git %v: %v", args, gErr)
		}
		return strings.TrimSpace(string(out))
	}
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(workDir, rel)
		if mkErr := os.MkdirAll(filepath.Dir(full), 0o755); mkErr != nil {
			t.Fatalf("mkdir %s: %v", rel, mkErr)
		}
		if wErr := os.WriteFile(full, []byte(content), 0o644); wErr != nil {
			t.Fatalf("write %s: %v", rel, wErr)
		}
	}

	mustGit("config", "user.email", "test@example.com")
	mustGit("config", "user.name", "Test")
	mustGit("remote", "add", "origin", remoteDir)

	writeFile("go.mod", "module example.com/demo\n\ngo 1.25\n")
	writeFile("internal/store/store.go", "package store\n\nfunc Open() int { return 1 }\n")
	writeFile("internal/api/handler.go", "package api\n\nfunc Handle() int { return 0 }\n")
	mustGit("add", ".")
	mustGit("commit", "-m", "base without cross-pkg import")
	baseNoImport := mustGit("rev-parse", "HEAD")
	mustGit("push", "origin", "HEAD:refs/heads/main")

	// PR 201 adds internal/api -> internal/store import.
	writeFile("internal/api/handler.go", "package api\n\nimport \"example.com/demo/internal/store\"\n\nfunc Handle() int { return store.Open() }\n")
	mustGit("add", ".")
	mustGit("commit", "-m", "add import edge")
	headWithImport := mustGit("rev-parse", "HEAD")
	mustGit("push", "origin", "HEAD:refs/pull/201/head")

	// PR 202 removes the only import edge internal/api -> internal/store.
	writeFile("internal/api/handler.go", "package api\n\nfunc Handle() int { return 2 }\n")
	mustGit("add", ".")
	mustGit("commit", "-m", "remove import edge")
	headRemovedImport := mustGit("rev-parse", "HEAD")
	mustGit("push", "origin", "HEAD:refs/pull/202/head")

	// PR 203: both handler.go and sibling.go import internal/store at base,
	// and PR only removes it from handler.go -> net package edge unchanged (nil).
	writeFile("internal/api/handler.go", "package api\n\nimport \"example.com/demo/internal/store\"\n\nfunc Handle() int { return store.Open() }\n")
	writeFile("internal/api/sibling.go", "package api\n\nimport \"example.com/demo/internal/store\"\n\nfunc Other() int { return store.Open() }\n")
	mustGit("add", ".")
	mustGit("commit", "-m", "base with sibling import")
	baseWithSibling := mustGit("rev-parse", "HEAD")
	writeFile("internal/api/handler.go", "package api\n\nfunc Handle() int { return 3 }\n")
	mustGit("add", ".")
	mustGit("commit", "-m", "remove handler import while sibling keeps it")
	headSiblingKeeps := mustGit("rev-parse", "HEAD")
	mustGit("push", "origin", "HEAD:refs/pull/203/head")

	poster := &remediationCapturePoster{}
	mgr, err := NewManager(ManagerConfig{
		Store: st,
		Config: config.AutoReviewConfig{
			Enabled:     true,
			Allowlist:   []string{"snissn/*"},
			Mode:        config.AutoReviewModeShadow,
			MinSeverity: "medium",
		},
		RepoDirResolver: func(_ context.Context, _ string) (string, error) { return workDir, nil },
		Runner: fakeRunnerFunc(func(_ context.Context, _ ReviewRequest) (ReviewOutput, error) {
			return ReviewOutput{Summary: "boundary review"}, nil
		}),
		Poster: poster,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// 1. Added cross-package import edge.
	rec1, err := mgr.RunOnce(context.Background(), PRCandidate{
		Repo:     "snissn/treedb-repo-mcp",
		PRNumber: 201,
		BaseSHA:  baseNoImport,
		HeadSHA:  headWithImport,
	})
	if err != nil {
		t.Fatalf("RunOnce PR 201: %v", err)
	}
	if len(poster.reqs) != 1 || poster.reqs[0].PackageGraphDiff == nil {
		t.Fatalf("expected PostRequest.PackageGraphDiff populated for PR 201, got %+v", poster.reqs)
	}
	wantAdded := []PackageEdgeDiff{{FromPkg: "internal/api", ToPkg: "internal/store", Kind: "import"}}
	if !reflect.DeepEqual(poster.reqs[0].PackageGraphDiff.AddedEdges, wantAdded) || len(poster.reqs[0].PackageGraphDiff.RemovedEdges) != 0 {
		t.Fatalf("unexpected PackageGraphDiff for PR 201: %+v", poster.reqs[0].PackageGraphDiff)
	}
	if !strings.Contains(rec1.ReportMarkdown, "<details><summary>Architecture Boundary Diff (Mermaid)</summary>") ||
		!strings.Contains(rec1.ReportMarkdown, "internal/api") ||
		!strings.Contains(rec1.ReportMarkdown, "internal/store") {
		t.Fatalf("expected Mermaid architecture diff in ReportMarkdown for PR 201, got:\n%s", rec1.ReportMarkdown)
	}

	// 2. Removed cross-package import edge.
	if _, err := mgr.RunOnce(context.Background(), PRCandidate{
		Repo:     "snissn/treedb-repo-mcp",
		PRNumber: 202,
		BaseSHA:  headWithImport,
		HeadSHA:  headRemovedImport,
	}); err != nil {
		t.Fatalf("RunOnce PR 202: %v", err)
	}
	if len(poster.reqs) != 2 || poster.reqs[1].PackageGraphDiff == nil {
		t.Fatalf("expected PostRequest.PackageGraphDiff populated for PR 202, got %+v", poster.reqs)
	}
	if !reflect.DeepEqual(poster.reqs[1].PackageGraphDiff.RemovedEdges, wantAdded) || len(poster.reqs[1].PackageGraphDiff.AddedEdges) != 0 {
		t.Fatalf("unexpected PackageGraphDiff for PR 202: %+v", poster.reqs[1].PackageGraphDiff)
	}

	// 3. Unchanged sibling still holds edge -> net diff is empty (nil) and diagram omitted.
	rec3, err := mgr.RunOnce(context.Background(), PRCandidate{
		Repo:     "snissn/treedb-repo-mcp",
		PRNumber: 203,
		BaseSHA:  baseWithSibling,
		HeadSHA:  headSiblingKeeps,
	})
	if err != nil {
		t.Fatalf("RunOnce PR 203: %v", err)
	}
	if len(poster.reqs) != 3 || poster.reqs[2].PackageGraphDiff != nil {
		t.Fatalf("expected nil PackageGraphDiff when sibling preserves edge, got %+v", poster.reqs[2].PackageGraphDiff)
	}
	if strings.Contains(rec3.ReportMarkdown, "Architecture Boundary Diff (Mermaid)") {
		t.Fatalf("expected Mermaid diagram omitted when net package diff is empty, got:\n%s", rec3.ReportMarkdown)
	}
}

func TestComputeGoPackageGraphDiff_RenamedFileIncludesSourcePackage(t *testing.T) {
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit := func(args ...string) string {
		t.Helper()
		out, err := runGitCommand(context.Background(), workDir, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(workDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustGit("init", "-b", "main")
	mustGit("config", "user.email", "test@example.com")
	mustGit("config", "user.name", "Test")

	writeFile("go.mod", "module example.com/demo\n\ngo 1.25\n")
	writeFile("internal/store/store.go", "package store\n\nfunc Open() int { return 1 }\n")
	// Keep package name identical so git detects an exact R100 rename on git mv.
	writeFile("internal/old/importer.go", "package shared\n\nimport \"example.com/demo/internal/store\"\n\nfunc Run() int { return store.Open() }\n")
	mustGit("add", ".")
	mustGit("commit", "-m", "base with sole importer in internal/old")
	baseSHA := mustGit("rev-parse", "HEAD")

	if err := os.MkdirAll(filepath.Join(workDir, "internal/new"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit("mv", "internal/old/importer.go", "internal/new/importer.go")
	mustGit("commit", "-m", "rename sole importer to internal/new")
	headSHA := mustGit("rev-parse", "HEAD")

	// Sanity check: default git diff detects this as an R100 rename.
	statusOut := mustGit("diff", "--name-status", "--merge-base", baseSHA, headSHA, "--")
	if !strings.HasPrefix(statusOut, "R100\t") {
		t.Fatalf("expected R100 rename in git diff, got %q", statusOut)
	}

	diff := computeGoPackageGraphDiff(context.Background(), workDir, baseSHA, headSHA, nil)
	if diff == nil {
		t.Fatalf("expected non-nil PackageGraphDiff for cross-directory rename")
	}
	wantAdded := []PackageEdgeDiff{{FromPkg: "internal/new", ToPkg: "internal/store", Kind: "import"}}
	wantRemoved := []PackageEdgeDiff{{FromPkg: "internal/old", ToPkg: "internal/store", Kind: "import"}}
	if !reflect.DeepEqual(diff.AddedEdges, wantAdded) {
		t.Fatalf("AddedEdges=%+v want %+v", diff.AddedEdges, wantAdded)
	}
	if !reflect.DeepEqual(diff.RemovedEdges, wantRemoved) {
		t.Fatalf("RemovedEdges=%+v want %+v", diff.RemovedEdges, wantRemoved)
	}

	mermaid := RenderMermaidArchitectureDiff(diff, nil)
	if !strings.Contains(mermaid, "internal/old") ||
		!strings.Contains(mermaid, "internal/new") ||
		!strings.Contains(mermaid, "internal/store") ||
		!strings.Contains(mermaid, "added · import") ||
		!strings.Contains(mermaid, "removed · import") {
		t.Fatalf("expected both added and removed edges in Mermaid diff, got:\n%s", mermaid)
	}
}

func TestComputeGoPackageGraphDiff_ModuleRenameHasNoSpuriousEdgeDiff(t *testing.T) {
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit := func(args ...string) string {
		t.Helper()
		out, err := runGitCommand(context.Background(), workDir, args...)
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(workDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustGit("init", "-b", "main")
	mustGit("config", "user.email", "test@example.com")
	mustGit("config", "user.name", "Test")

	writeFile("go.mod", "module example.com/old\n\ngo 1.25\n")
	writeFile("internal/store/store.go", "package store\n\nfunc Open() int { return 1 }\n")
	writeFile("internal/a/a.go", "package a\n\nimport \"example.com/old/internal/store\"\n\nfunc Run() int { return store.Open() }\n")
	mustGit("add", ".")
	mustGit("commit", "-m", "base module example.com/old")
	baseSHA := mustGit("rev-parse", "HEAD")

	writeFile("go.mod", "module example.com/new\n\ngo 1.25\n")
	writeFile("internal/a/a.go", "package a\n\nimport \"example.com/new/internal/store\"\n\nfunc Run() int { return store.Open() }\n")
	mustGit("add", ".")
	mustGit("commit", "-m", "rename module to example.com/new")
	headSHA := mustGit("rev-parse", "HEAD")

	diff := computeGoPackageGraphDiff(context.Background(), workDir, baseSHA, headSHA, nil)
	if diff != nil {
		t.Fatalf("expected nil PackageGraphDiff when only Go module path was renamed, got: %+v", diff)
	}
}

type passthroughTestDefender struct{}

func (passthroughTestDefender) Defend(_ context.Context, req Pass3DefendRequest) (Pass3DefendResult, error) {
	// Deliberately construct a fresh ReviewReportV2 without MatchedInvariants to
	// ensure ReviewV2 preserves request-local matched invariants across Pass 3.
	return Pass3DefendResult{
		Report: ReviewReportV2{
			SchemaVersion: req.Pass2.SchemaVersion,
			Summary:       req.Pass2.Summary,
			Findings:      req.Pass2.Findings,
		},
	}, nil
}

func TestManager_RunOnce_InvariantMatcherFlowsToRemediationPacket(t *testing.T) {
	headSHA := strings.Repeat("c", 40)
	baseSHA := strings.Repeat("d", 40)

	makePassRunner := func() func(pass int, _ config.PassConfig) Runner {
		return func(pass int, _ config.PassConfig) Runner {
			return fakeRunnerFunc(func(_ context.Context, _ ReviewRequest) (ReviewOutput, error) {
				if pass == 1 {
					return ReviewOutput{
						RawOutput: `{"change_layers":[{"name":"store","summary":"claim update","files":["internal/store/claim.go"],"symbols":["claim"]}],"before_boundary_summary":"before","after_boundary_summary":"after","claim_ledger":["holds lock"]}`,
					}, nil
				}
				return ReviewOutput{
					RawOutput: `{"schema_version":2,"summary":"lock issue","findings":[{"path":"internal/store/claim.go","line":2,"severity":"high","finding_kind":"defect","title":"Missing lock","body":"Violates inv-lock-001 while updating claim state"}]}`,
				}, nil
			})
		}
	}

	t.Run("matched invariants flow through Pass3 into remediation packet", func(t *testing.T) {
		tmp := t.TempDir()
		st, err := Open(tmp)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		repoDir := initRemediationTestRepo(t, tmp, baseSHA, headSHA)
		realBase, realHead := remediationRepoSHAs(t, repoDir)

		matched := []TouchedInvariant{
			{
				ID:             "inv-lock-001",
				Title:          "Hold store mutex before updating claim",
				Body:           "Callers must hold s.mu across claim updates.",
				InvariantClass: "concurrency",
				MatchKind:      "path",
				LinkedPaths:    []string{"internal/store/claim.go"},
				MatchedPaths:   []string{"internal/store/claim.go"},
			},
			{
				ID:             "inv-coupled-002",
				Title:          "Flush WAL before ack",
				Body:           "Never ack before WAL fsync returns.",
				InvariantClass: "durability",
				MatchKind:      "caller",
				LinkedPaths:    []string{"internal/wal/sync.go"},
				MatchedPaths:   []string{"internal/wal/sync.go"},
			},
		}

		var dispatched []RemediationDispatchRequest
		mp := &MultiPassRunner{
			Config: config.AutoReviewConfig{
				Enabled:     true,
				Allowlist:   []string{"snissn/*"},
				Mode:        config.AutoReviewModeComment,
				MinSeverity: "medium",
			},
			RunnerFactory:     makePassRunner(),
			Pass3:             passthroughTestDefender{},
			TouchedInvariants: nil, // static fallback intentionally nil
			InvariantMatcher: func(_ context.Context, _ ReviewRequest) ([]TouchedInvariant, error) {
				return matched, nil
			},
		}
		mgr, err := NewManager(ManagerConfig{
			Store:           st,
			Config:          mp.Config,
			RepoDirResolver: func(_ context.Context, _ string) (string, error) { return repoDir, nil },
			Runner:          mp,
			Poster:          &remediationNoopPoster{},
			RemediationDispatcher: RemediationDispatcherFunc(func(_ context.Context, req RemediationDispatchRequest) error {
				dispatched = append(dispatched, req)
				return nil
			}),
			RemediationRecipient: "worker-551",
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}

		if _, err := mgr.RunOnce(context.Background(), PRCandidate{
			Repo:     "snissn/treedb-repo-mcp",
			PRNumber: 102,
			BaseSHA:  realBase,
			HeadSHA:  realHead,
		}); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		if len(dispatched) != 1 {
			t.Fatalf("expected 1 dispatched packet, got %d", len(dispatched))
		}
		var pkt RemediationPacket
		if err := json.Unmarshal([]byte(dispatched[0].Body), &pkt); err != nil {
			t.Fatalf("unmarshal packet: %v", err)
		}
		if !reflect.DeepEqual(pkt.ViolatedInvariantIDs, []string{"inv-lock-001"}) {
			t.Fatalf("violated_invariant_ids = %v, want [inv-lock-001]", pkt.ViolatedInvariantIDs)
		}
		joined := strings.Join(pkt.FixConstraints, "\n")
		if !strings.Contains(joined, "inv-lock-001") {
			t.Fatalf("expected violated invariant inv-lock-001 in fix_constraints, got %v", pkt.FixConstraints)
		}
		if !strings.Contains(joined, "inv-coupled-002") {
			t.Fatalf("expected coupled invariant inv-coupled-002 in fix_constraints, got %v", pkt.FixConstraints)
		}
	})

	t.Run("empty matcher result does not leak static fallback invariants", func(t *testing.T) {
		tmp := t.TempDir()
		st, err := Open(tmp)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		repoDir := initRemediationTestRepo(t, tmp, baseSHA, headSHA)
		realBase, realHead := remediationRepoSHAs(t, repoDir)

		var dispatched []RemediationDispatchRequest
		mp := &MultiPassRunner{
			Config: config.AutoReviewConfig{
				Enabled:     true,
				Allowlist:   []string{"snissn/*"},
				Mode:        config.AutoReviewModeComment,
				MinSeverity: "medium",
			},
			RunnerFactory: makePassRunner(),
			TouchedInvariants: []TouchedInvariant{
				{
					ID:           "inv-lock-001",
					Title:        "Stale static fallback invariant",
					Body:         "Must not leak when matcher returned empty.",
					MatchedPaths: []string{"internal/store/claim.go"},
				},
			},
			InvariantMatcher: func(_ context.Context, _ ReviewRequest) ([]TouchedInvariant, error) {
				return nil, nil
			},
		}
		mgr, err := NewManager(ManagerConfig{
			Store:           st,
			Config:          mp.Config,
			RepoDirResolver: func(_ context.Context, _ string) (string, error) { return repoDir, nil },
			Runner:          mp,
			Poster:          &remediationNoopPoster{},
			RemediationDispatcher: RemediationDispatcherFunc(func(_ context.Context, req RemediationDispatchRequest) error {
				dispatched = append(dispatched, req)
				return nil
			}),
			RemediationRecipient: "worker-551",
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}

		if _, err := mgr.RunOnce(context.Background(), PRCandidate{
			Repo:     "snissn/treedb-repo-mcp",
			PRNumber: 102,
			BaseSHA:  realBase,
			HeadSHA:  realHead,
		}); err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
		if len(dispatched) != 1 {
			t.Fatalf("expected 1 dispatched packet, got %d", len(dispatched))
		}
		var pkt RemediationPacket
		if err := json.Unmarshal([]byte(dispatched[0].Body), &pkt); err != nil {
			t.Fatalf("unmarshal packet: %v", err)
		}
		if len(pkt.ViolatedInvariantIDs) != 0 || len(pkt.FixConstraints) != 0 {
			t.Fatalf("expected no leaked fallback invariants, got violated=%v constraints=%v", pkt.ViolatedInvariantIDs, pkt.FixConstraints)
		}
	})
}
