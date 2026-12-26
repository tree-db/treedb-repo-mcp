package autoreview

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func TestGroundEvidenceRefs_StripsInvalidHopsAndClampsLines(t *testing.T) {
	valid, notes := GroundEvidenceRefs([]EvidenceRef{
		{Path: "internal/a.go", StartLine: 2, EndLine: 99, Layer: "api", Role: "clamped"},
		{Path: "./internal/a.go", StartLine: 5, EndLine: 3, Role: "inverted_end"},
		{Path: "../etc/passwd", StartLine: 1, Role: "traversal"},
		{Path: "internal/a.go", StartLine: 0, Role: "zero_line"},
		{Path: "internal/a.go", StartLine: 50, Role: "out_of_bounds"},
		{Path: "internal/ghost.go", StartLine: 3, Role: "nonexistent"},
	}, func(relPath string) (int, bool) {
		if relPath == "internal/a.go" {
			return 20, true
		}
		return 0, false
	})

	if len(valid) != 2 {
		t.Fatalf("expected 2 valid evidence hops, got %d: %+v", len(valid), valid)
	}
	if valid[0].Path != "internal/a.go" || valid[0].StartLine != 2 || valid[0].EndLine != 20 {
		t.Fatalf("expected clamped valid hop (2..20), got %+v", valid[0])
	}
	if valid[1].Path != "internal/a.go" || valid[1].StartLine != 5 || valid[1].EndLine != 5 {
		t.Fatalf("expected inverted end clamped to start (5..5), got %+v", valid[1])
	}
	if len(notes) != 4 {
		t.Fatalf("expected 4 diagnostic notes, got %d: %+v", len(notes), notes)
	}
}

func TestStore_ReviewFindingV2RoundTrip(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	headSHA := strings.Repeat("a", 40)
	claim, err := store.TryClaim("tree-db/treedb-repo-mcp", 542, headSHA, ClaimOptions{
		Mode:   config.AutoReviewModeShadow,
		Runner: "codex",
		Model:  "test-model",
		Now:    now,
	})
	if err != nil || !claim.Claimed {
		t.Fatalf("TryClaim: claimed=%v err=%v", claim.Claimed, err)
	}

	v2Findings := []ReviewFinding{
		{
			Path:        "internal/autoreview/schema_v2.go",
			Line:        12,
			EndLine:     20,
			Severity:    config.AutoReviewSeverityHigh,
			Category:    "durability",
			Title:       "Missing evidence hop validation",
			Body:        "Validate line bounds before posting.",
			InDiffHunk:  true,
			FindingKind: FindingKindMissingTestPredictedFail,
			Epistemic:   EpistemicVerifiedStatic,
			BlastRadius: BlastRadiusSubsystem,
			Evidence: []EvidenceRef{
				{Path: "internal/autoreview/schema_v2.go", StartLine: 12, EndLine: 20, Layer: "schema", Role: "parser"},
				{Path: "internal/autoreview/poster.go", StartLine: 254, EndLine: 280, Layer: "poster", Role: "renderer"},
			},
			TestSpec: &MissingTestSpec{
				TargetFile:           "internal/autoreview/schema_v2_test.go",
				TestName:             "TestParseReviewOutputV2_BackwardsCompatAndEvidence",
				SetupFault:           "Supply out-of-range evidence line.",
				PredictedFailureMode: "Invalid permalink emitted to GitHub.",
				Assertion:            "Invalid hop stripped with diagnostic note.",
			},
		},
	}

	if _, err := store.MarkResult(claim.Record.ID, ResultUpdate{
		Status:        StatusShadow,
		FindingsCount: len(v2Findings),
		InlineCount:   1,
		Findings:      v2Findings,
		Summary:       "Schema v2 round-trip",
		Now:           now.Add(time.Second),
	}); err != nil {
		t.Fatalf("MarkResult v2: %v", err)
	}

	// Also persist a legacy v1-shaped record directly into TreeDB to verify backwards-compat decoding.
	v1ID := ReviewRecordID("tree-db/treedb-repo-mcp", 541, strings.Repeat("b", 40))
	v1Payload, err := jsoncodec.Marshal(map[string]any{
		"id":             v1ID,
		"repo":           "tree-db/treedb-repo-mcp",
		"pr_number":      541,
		"head_sha":       strings.Repeat("b", 40),
		"status":         StatusCompleted,
		"findings_count": 1,
		"findings": []map[string]any{
			{
				"path":     "internal/old.go",
				"line":     7,
				"severity": "medium",
				"title":    "Legacy v1 finding",
				"body":     "No v2 fields present.",
			},
		},
		"created_at":     now.Unix(),
		"created_at_iso": now.Format(time.RFC3339Nano),
		"updated_at":     now.Unix(),
		"updated_at_iso": now.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("marshal v1 record: %v", err)
	}
	if err := upsertJSONWithRetry(store.reviewsCol, []byte(v1ID), v1Payload); err != nil {
		t.Fatalf("upsert v1 record: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen from disk and verify durable round-trip.
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	gotV2, ok, err := reopened.Get(claim.Record.ID)
	if err != nil || !ok {
		t.Fatalf("Get v2: ok=%v err=%v", ok, err)
	}
	if len(gotV2.Findings) != 1 {
		t.Fatalf("expected 1 v2 finding, got %d", len(gotV2.Findings))
	}
	gf := gotV2.Findings[0]
	if gf.FindingKind != FindingKindMissingTestPredictedFail {
		t.Fatalf("FindingKind = %q", gf.FindingKind)
	}
	if gf.Epistemic != EpistemicVerifiedStatic {
		t.Fatalf("Epistemic = %q", gf.Epistemic)
	}
	if gf.BlastRadius != BlastRadiusSubsystem {
		t.Fatalf("BlastRadius = %q", gf.BlastRadius)
	}
	if len(gf.Evidence) != 2 || gf.Evidence[0].Layer != "schema" || gf.Evidence[1].EndLine != 280 {
		t.Fatalf("Evidence mismatch: %+v", gf.Evidence)
	}
	if gf.TestSpec == nil || gf.TestSpec.TestName != "TestParseReviewOutputV2_BackwardsCompatAndEvidence" || gf.TestSpec.Assertion == "" {
		t.Fatalf("TestSpec mismatch: %+v", gf.TestSpec)
	}

	gotV1, ok, err := reopened.Get(v1ID)
	if err != nil || !ok {
		t.Fatalf("Get v1: ok=%v err=%v", ok, err)
	}
	if len(gotV1.Findings) != 1 || gotV1.Findings[0].Title != "Legacy v1 finding" {
		t.Fatalf("v1 finding decode failed: %+v", gotV1.Findings)
	}
	if gotV1.Findings[0].Evidence != nil || gotV1.Findings[0].TestSpec != nil {
		t.Fatalf("expected empty v2 slices/ptrs on legacy v1 record: %+v", gotV1.Findings[0])
	}
}

func TestPoster_SchemaV2SummaryAndMissingTestSpec(t *testing.T) {
	headSHA := strings.Repeat("c", 40)

	t.Run("renders v2 summary sections, evidence chains, test_spec, language notice, and caps missing_boundary_test at 2", func(t *testing.T) {
		report := &ReviewReportV2{
			SchemaVersion:             2,
			Summary:                   "Two durability gaps and three missing boundary tests detected.",
			WhyItMatters:              "Unchecked boundary transitions can corrupt persisted frames.",
			OperationalRecoveryImpact: "Manual recovery is needed after restart.",
			ClaimAudit: []ClaimAuditItem{
				{
					Claim:  "Header checksum rejects torn writes",
					Status: "broken",
					Detail: "Checksum is only checked on reopen, not during streaming reads.",
					Evidence: []EvidenceRef{
						{Path: "src/reader.cpp", StartLine: 40, EndLine: 52, Layer: "io", Role: "unchecked_read"},
					},
				},
			},
			PRCIBlindSpots:    []string{"No ASan/TSan run configured in PR CI."},
			CheckedBoundaries: []string{"Zero-length input returns early without allocation."},
		}

		findings := []ReviewFinding{
			{
				Path:        "src/reader.cpp",
				Line:        42,
				EndLine:     48,
				Severity:    config.AutoReviewSeverityHigh,
				Category:    "safety",
				Title:       "Missing checksum check in stream read",
				Body:        "Corrupt frame header passes silently.",
				InDiffHunk:  true,
				FindingKind: FindingKindDefect,
				Epistemic:   EpistemicVerifiedStatic,
				BlastRadius: BlastRadiusDatabaseWide,
				Evidence: []EvidenceRef{
					{Path: "src/reader.cpp", StartLine: 42, EndLine: 48, Layer: "io", Role: "read_header"},
					{Path: "src/parser.cpp", StartLine: 15, EndLine: 22, Layer: "parse", Role: "trusts_header"},
				},
			},
			{
				Path:        "src/recovery.cpp",
				Line:        80,
				Severity:    config.AutoReviewSeverityHigh,
				Title:       "Missing truncated frame test",
				Body:        "Partial frame triggers UB.",
				InDiffHunk:  false,
				FindingKind: FindingKindMissingTestPredictedFail,
				Epistemic:   EpistemicInferred,
				BlastRadius: BlastRadiusSubsystem,
				TestSpec: &MissingTestSpec{
					TargetFile:           "tests/recovery_test.cpp",
					TestName:             "TruncatedFrameRejected",
					SetupFault:           "Truncate last frame by 4 bytes.",
					PredictedFailureMode: "Out-of-bounds read in header decoder.",
					Assertion:            "Decoder returns error without reading past buffer.",
				},
			},
			// Four missing_boundary_test findings -> poster must cap to <= 2 (keeping highest severity).
			{
				Path:        "src/b1.cpp",
				Line:        10,
				Severity:    config.AutoReviewSeverityMedium,
				Title:       "Boundary test 1 (medium)",
				Body:        "Check empty input.",
				InDiffHunk:  false,
				FindingKind: FindingKindMissingBoundaryTest,
			},
			{
				Path:        "src/b2.cpp",
				Line:        20,
				Severity:    config.AutoReviewSeverityHigh,
				Title:       "Boundary test 2 (high)",
				Body:        "Check max length.",
				InDiffHunk:  false,
				FindingKind: FindingKindMissingBoundaryTest,
			},
			{
				Path:        "src/b3.cpp",
				Line:        30,
				Severity:    config.AutoReviewSeverityMedium,
				Title:       "Boundary test 3 (medium)",
				Body:        "Check duplicate key.",
				InDiffHunk:  false,
				FindingKind: FindingKindMissingBoundaryTest,
			},
			{
				Path:        "src/b4.cpp",
				Line:        40,
				Severity:    config.AutoReviewSeverityHigh,
				Title:       "Boundary test 4 (high)",
				Body:        "Check wraparound.",
				InDiffHunk:  false,
				FindingKind: FindingKindMissingBoundaryTest,
			},
		}

		body, inline, filtered := FormatReviewComment(PostRequest{
			Repo:            "tree-db/treedb-repo-mcp",
			PRNumber:        542,
			HeadSHA:         headSHA,
			MinSeverity:     config.AutoReviewSeverityMedium,
			Runner:          "codex",
			Model:           "test-model",
			Findings:        findings,
			ReportV2:        report,
			PrimaryLanguage: "cpp",
		})

		// Verify cap: 1 defect + 1 missing_test_predicted_fail + 2 missing_boundary_test = 4 total.
		if len(filtered) != 4 {
			t.Fatalf("len(filtered) = %d, want 4 (2 boundary tests capped)", len(filtered))
		}
		boundaryCount := 0
		for _, f := range filtered {
			if f.FindingKind == FindingKindMissingBoundaryTest {
				boundaryCount++
				if f.Severity != config.AutoReviewSeverityHigh {
					t.Fatalf("expected highest-severity boundary tests retained, got %+v", f)
				}
			}
		}
		if boundaryCount != MaxMissingBoundaryTestFindings {
			t.Fatalf("boundaryCount = %d, want %d", boundaryCount, MaxMissingBoundaryTestFindings)
		}

		// Verify inline thread carries evidence chain + v2 metadata.
		if len(inline) != 1 {
			t.Fatalf("len(inline) = %d, want 1", len(inline))
		}
		for _, want := range []string{"verified_static", "database_wide", "Evidence Chain", "src/reader.cpp:42-48", "src/parser.cpp:15-22"} {
			if !strings.Contains(inline[0].Body, want) {
				t.Errorf("inline body missing %q:\n%s", want, inline[0].Body)
			}
		}

		// Verify structured summary sections, Developer Preview notice, test_spec, and dedup marker.
		for _, want := range []string{
			"TreeDB Code Review — Developer Preview",
			"cpp",
			"### Why It Matters",
			"### Operational / Recovery Impact",
			"### Broken/Conditional PR Claims",
			"Header checksum rejects torn writes",
			"### PR-CI Blind Spots",
			"No ASan/TSan run configured in PR CI.",
			"### Checked Boundaries",
			"Zero-length input returns early without allocation.",
			"missing_test_predicted_fail",
			"tests/recovery_test.cpp",
			"TruncatedFrameRejected",
			"Truncate last frame by 4 bytes.",
			"Out-of-bounds read in header decoder.",
			"Decoder returns error without reading past buffer.",
			"Boundary test 2 (high)",
			"Boundary test 4 (high)",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("review body missing %q:\n%s", want, body)
			}
		}
		for _, unwanted := range []string{"Boundary test 1 (medium)", "Boundary test 3 (medium)"} {
			if strings.Contains(body, unwanted) {
				t.Errorf("capped finding %q should not appear in body:\n%s", unwanted, body)
			}
		}
		if !BodyHasReviewMarkerForSHA(body, headSHA) {
			t.Fatalf("review body missing exact head_sha dedup marker:\n%s", body)
		}
	})

	t.Run("clean PR with Go language omits preview notice and posts 0 inline threads", func(t *testing.T) {
		body, inline, filtered := FormatReviewComment(PostRequest{
			Repo:            "tree-db/treedb-repo-mcp",
			PRNumber:        542,
			HeadSHA:         headSHA,
			PrimaryLanguage: "go",
			ReportV2: &ReviewReportV2{
				SchemaVersion:     2,
				Summary:           "Clean change.",
				CheckedBoundaries: []string{"Nil receiver guarded."},
			},
		})
		if len(inline) != 0 || len(filtered) != 0 {
			t.Fatalf("expected 0 inline and 0 filtered, got inline=%d filtered=%d", len(inline), len(filtered))
		}
		if strings.Contains(body, "Developer Preview") {
			t.Fatalf("Go PR must not include Developer Preview notice:\n%s", body)
		}
		if !strings.Contains(body, "### Checked Boundaries") || !strings.Contains(body, "Nil receiver guarded.") {
			t.Fatalf("clean PR should still render Checked Boundaries:\n%s", body)
		}
		if !BodyHasReviewMarkerForSHA(body, headSHA) {
			t.Fatalf("clean PR missing exact head_sha dedup marker:\n%s", body)
		}
	})

	t.Run("formatAllFindingsInBody preserves v2 summary and test_spec on 422 fallback", func(t *testing.T) {
		req := PostRequest{
			Repo:            "tree-db/treedb-repo-mcp",
			PRNumber:        542,
			HeadSHA:         headSHA,
			PrimaryLanguage: "rust",
			ReportV2: &ReviewReportV2{
				SchemaVersion: 2,
				Summary:       "Fallback body check.",
				WhyItMatters:  "Matters on fallback.",
			},
		}
		filtered := []ReviewFinding{
			{
				Path:        "src/lib.rs",
				Line:        10,
				Severity:    config.AutoReviewSeverityHigh,
				Title:       "Missing boundary test",
				Body:        "Details.",
				FindingKind: FindingKindMissingBoundaryTest,
				TestSpec: &MissingTestSpec{
					TargetFile: "tests/lib_test.rs",
					TestName:   "test_empty",
				},
			},
		}
		fb := formatAllFindingsInBody(req, filtered)
		for _, want := range []string{"Developer Preview", "rust", "### Why It Matters", "Matters on fallback.", "tests/lib_test.rs", "test_empty"} {
			if !strings.Contains(fb, want) {
				t.Errorf("422 fallback body missing %q:\n%s", want, fb)
			}
		}
		if !BodyHasReviewMarkerForSHA(fb, headSHA) {
			t.Fatalf("422 fallback missing exact head_sha marker")
		}
	})

	t.Run("shadow PostReview returns zero inline on clean PR with no HTTP calls", func(t *testing.T) {
		poster := &GitHubPoster{}
		res, err := poster.PostReview(context.Background(), PostRequest{
			Repo:     "tree-db/treedb-repo-mcp",
			PRNumber: 542,
			HeadSHA:  headSHA,
			Mode:     config.AutoReviewModeShadow,
			ReportV2: &ReviewReportV2{
				SchemaVersion: 2,
				Summary:       "All good.",
			},
		})
		if err != nil {
			t.Fatalf("PostReview shadow error: %v", err)
		}
		if !res.ShadowOrDryRun || res.InlineCount != 0 || res.FindingsCount != 0 {
			t.Fatalf("unexpected PostResult: %+v", res)
		}
	})
}

func TestVerifyFindingCitations_GroundsEvidenceHops(t *testing.T) {
	ctx := context.Background()
	fx := newTestGitFixture(t, 542)
	if err := FetchPRHead(ctx, fx.MirrorDir, 542, fx.BaseSHA, fx.HeadSHA); err != nil {
		t.Fatalf("FetchPRHead error: %v", err)
	}

	probe, dropped, err := VerifyFindingCitations(ctx, fx.MirrorDir, fx.HeadSHA, []ReviewFinding{
		{
			Path:     "added.go",
			Line:     1,
			Severity: config.AutoReviewSeverityHigh,
			Title:    "Evidence grounding test",
			Evidence: []EvidenceRef{
				{Path: "added.go", StartLine: 1, EndLine: 9999, Layer: "impl", Role: "valid_clamped"},
				{Path: "missing.go", StartLine: 5, Layer: "io", Role: "missing_file"},
				{Path: "added.go", StartLine: 9999, Layer: "impl", Role: "out_of_range"},
				{Path: "../escape.go", StartLine: 1, Layer: "impl", Role: "traversal"},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("VerifyFindingCitations error: %v", err)
	}
	if dropped != 0 || len(probe) != 1 {
		t.Fatalf("expected 1 retained finding, got len=%d dropped=%d", len(probe), dropped)
	}
	if len(probe[0].Evidence) != 1 {
		t.Fatalf("expected 1 grounded evidence hop, got %+v", probe[0].Evidence)
	}
	if probe[0].Evidence[0].Path != "added.go" || probe[0].Evidence[0].StartLine != 1 || probe[0].Evidence[0].EndLine <= 0 || probe[0].Evidence[0].EndLine >= 9999 {
		t.Fatalf("expected clamped EndLine on valid hop, got %+v", probe[0].Evidence[0])
	}

	verified, dropped2, notes, err := VerifyFindingCitationsWithNotes(ctx, fx.MirrorDir, fx.HeadSHA, []ReviewFinding{
		{
			Path:     "added.go",
			Line:     1,
			Severity: config.AutoReviewSeverityHigh,
			Title:    "Evidence grounding notes test",
			Evidence: []EvidenceRef{
				{Path: "missing.go", StartLine: 5, Role: "missing_file"},
				{Path: "added.go", StartLine: 9999, Role: "out_of_range"},
				{Path: "../escape.go", StartLine: 1, Role: "traversal"},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("VerifyFindingCitationsWithNotes error: %v", err)
	}
	if dropped2 != 0 || len(verified) != 1 || len(verified[0].Evidence) != 0 {
		t.Fatalf("expected all invalid hops stripped, got %+v", verified)
	}
	if len(notes) != 3 {
		t.Fatalf("expected 3 diagnostic notes, got %d: %v", len(notes), notes)
	}
}
