package okf_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/okf"
)

var fixedValidateNow = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

func TestValidateBundle_AcmeRetailZeroErrorsZeroWarnings(t *testing.T) {
	root := filepath.Join("testdata", "acme_retail")
	summary, err := okf.ValidateBundleFS(root, okf.ValidateOptions{
		Now: fixedValidateNow,
	})
	if err != nil {
		t.Fatalf("ValidateBundleFS(acme_retail): %v", err)
	}

	if !summary.Conformant {
		t.Fatalf("expected Conformant=true, got false (errors=%d findings=%+v)", summary.ErrorCount, summary.Findings)
	}
	if summary.ErrorCount != 0 || summary.WarningCount != 0 || summary.InfoCount != 0 {
		t.Fatalf("expected 0 errors/warnings/info on acme_retail at 2026-11-01, got err=%d warn=%d info=%d findings=%+v",
			summary.ErrorCount, summary.WarningCount, summary.InfoCount, summary.Findings)
	}
	if summary.BrokenLinkCount != 0 || len(summary.BrokenLinks) != 0 {
		t.Fatalf("expected 0 broken links (attesters/sql_equality.py must be recognized as valid asset), got %d: %+v",
			summary.BrokenLinkCount, summary.BrokenLinks)
	}
	if summary.OrphanCount != 0 || len(summary.OrphanConcepts) != 0 {
		t.Fatalf("expected 0 orphan concepts on acme_retail, got %d: %+v", summary.OrphanCount, summary.OrphanConcepts)
	}
	if summary.StaleCount != 0 {
		t.Fatalf("expected 0 stale concepts at 2026-11-01, got %d", summary.StaleCount)
	}
	if summary.OKFVersion != "0.3" {
		t.Fatalf("expected OKFVersion=0.3, got %q", summary.OKFVersion)
	}
	if summary.ConceptCount != 9 {
		t.Fatalf("expected ConceptCount=9, got %d", summary.ConceptCount)
	}

	wantByType := map[string]int{
		"BigQuery Table":       1,
		"Metric":               3,
		"Attested Computation": 2,
		"Policy":               2,
		"Skill":                1,
	}
	if !reflect.DeepEqual(summary.ByType, wantByType) {
		t.Fatalf("ByType mismatch:\n got: %+v\nwant: %+v", summary.ByType, wantByType)
	}

	wantByStatus := map[string]int{
		"stable":     8,
		"deprecated": 1,
	}
	if !reflect.DeepEqual(summary.ByStatus, wantByStatus) {
		t.Fatalf("ByStatus mismatch:\n got: %+v\nwant: %+v", summary.ByStatus, wantByStatus)
	}

	wantSuperseded := []okf.SupersededRedirect{
		{
			Path:         "metrics/gross-margin-legacy.md",
			SupersededBy: "metrics/gross-margin.md",
		},
	}
	if !reflect.DeepEqual(summary.Superseded, wantSuperseded) {
		t.Fatalf("Superseded mismatch:\n got: %+v\nwant: %+v", summary.Superseded, wantSuperseded)
	}

	// IncludeLifecycleInfo emits I203 info without affecting ErrorCount or WarningCount.
	withInfo, err := okf.ValidateBundleFS(root, okf.ValidateOptions{
		Now:                  fixedValidateNow,
		IncludeLifecycleInfo: true,
	})
	if err != nil {
		t.Fatalf("ValidateBundleFS(IncludeLifecycleInfo): %v", err)
	}
	if !withInfo.Conformant || withInfo.ErrorCount != 0 || withInfo.WarningCount != 0 {
		t.Fatalf("lifecycle info must not affect errors/warnings: err=%d warn=%d", withInfo.ErrorCount, withInfo.WarningCount)
	}
	if withInfo.InfoCount != 1 || !hasFinding(withInfo.Findings, okf.LevelInfo, "I203", "metrics/gross-margin-legacy.md") {
		t.Fatalf("expected I203 lifecycle info for gross-margin-legacy.md, got info=%d findings=%+v", withInfo.InfoCount, withInfo.Findings)
	}

	// Advancing wall clock past 2026-12-31 triggers I201 stale info without errors/warnings.
	future, err := okf.ValidateBundleFS(root, okf.ValidateOptions{
		Now: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("ValidateBundleFS(future): %v", err)
	}
	if !future.Conformant || future.ErrorCount != 0 || future.WarningCount != 0 {
		t.Fatalf("stale_after expiry must be info-only: err=%d warn=%d", future.ErrorCount, future.WarningCount)
	}
	if future.StaleCount == 0 || future.InfoCount == 0 {
		t.Fatalf("expected stale concepts and I201 info on 2027-01-01, got stale=%d info=%d", future.StaleCount, future.InfoCount)
	}
}

func TestValidateBundle_AdversarialFindings(t *testing.T) {
	root := filepath.Join("testdata", "adversarial_bundle")
	summary, err := okf.ValidateBundleFS(root, okf.ValidateOptions{
		Now: fixedValidateNow,
	})
	if err != nil {
		t.Fatalf("ValidateBundleFS(adversarial_bundle): %v", err)
	}

	if summary.Conformant {
		t.Fatalf("expected Conformant=false on adversarial_bundle, got true")
	}

	// Required errors: duplicate YAML key (E001), YAML alias bomb (E001), subdir index.md frontmatter (E004).
	if !hasFinding(summary.Findings, okf.LevelError, "E001", "concepts/duplicate-key.md") {
		t.Errorf("expected E001 error on concepts/duplicate-key.md; findings=%+v", summary.Findings)
	}
	if !hasFinding(summary.Findings, okf.LevelError, "E001", "concepts/alias-bomb.md") {
		t.Errorf("expected E001 error on concepts/alias-bomb.md; findings=%+v", summary.Findings)
	}
	if !hasFinding(summary.Findings, okf.LevelError, "E004", "concepts/index.md") {
		t.Errorf("expected E004 error on concepts/index.md; findings=%+v", summary.Findings)
	}

	// Required warnings:
	// - W118 out-of-order log.md dates (must be warning, NOT error!)
	// - W120 non-concept README.md
	// - W105 malformed stale_after & W108 unknown status on team-verified.md
	// - W113 unattested Attested Computation missing computation path/fence
	// - W116 broken link & W117 escaping link on downgraded.md
	if !hasFinding(summary.Findings, okf.LevelWarning, "W118", "log.md") {
		t.Errorf("expected W118 warning on log.md; findings=%+v", summary.Findings)
	}
	if hasFinding(summary.Findings, okf.LevelError, "W118", "log.md") {
		t.Errorf("W118 on log.md must be warning, NOT error")
	}
	if !hasFinding(summary.Findings, okf.LevelWarning, "W120", "README.md") {
		t.Errorf("expected W120 warning on README.md; findings=%+v", summary.Findings)
	}
	if !hasFinding(summary.Findings, okf.LevelWarning, "W105", "concepts/team-verified.md") {
		t.Errorf("expected W105 warning for malformed stale_after on concepts/team-verified.md")
	}
	if !hasFinding(summary.Findings, okf.LevelWarning, "W108", "concepts/team-verified.md") {
		t.Errorf("expected W108 warning for unknown status on concepts/team-verified.md")
	}
	if !hasFinding(summary.Findings, okf.LevelWarning, "W113", "concepts/unattested-comp.md") {
		t.Errorf("expected W113 warning on concepts/unattested-comp.md")
	}
	if !hasFinding(summary.Findings, okf.LevelWarning, "W116", "concepts/downgraded.md") {
		t.Errorf("expected W116 warning for broken link on concepts/downgraded.md")
	}
	if !hasFinding(summary.Findings, okf.LevelWarning, "W117", "concepts/downgraded.md") {
		t.Errorf("expected W117 warning for escaping link on concepts/downgraded.md")
	}

	// Required info findings: expired stale_after (I201) + post-verification generated.at (I202).
	if !hasFinding(summary.Findings, okf.LevelInfo, "I201", "concepts/downgraded.md") {
		t.Errorf("expected I201 info for expired stale_after on concepts/downgraded.md")
	}
	if !hasFinding(summary.Findings, okf.LevelInfo, "I202", "concepts/downgraded.md") {
		t.Errorf("expected I202 info for superseded verification on concepts/downgraded.md")
	}

	// Broken links: only does-not-exist.md (percent-encoded metrics/gross margin.md must resolve!).
	if summary.BrokenLinkCount != 1 || len(summary.BrokenLinks) != 1 {
		t.Fatalf("expected exactly 1 broken link, got count=%d links=%+v", summary.BrokenLinkCount, summary.BrokenLinks)
	}
	if summary.BrokenLinks[0].SourcePath != "concepts/downgraded.md" || summary.BrokenLinks[0].TargetPath != "concepts/does-not-exist.md" {
		t.Fatalf("unexpected broken link entry: %+v", summary.BrokenLinks[0])
	}

	// Orphan concepts: concepts/orphan.md and concepts/unattested-comp.md.
	wantOrphans := []string{"concepts/orphan.md", "concepts/unattested-comp.md"}
	if summary.OrphanCount != len(wantOrphans) || !reflect.DeepEqual(summary.OrphanConcepts, wantOrphans) {
		t.Fatalf("OrphanConcepts mismatch:\n got (%d): %+v\nwant (%d): %+v",
			summary.OrphanCount, summary.OrphanConcepts, len(wantOrphans), wantOrphans)
	}

	// Stale count: downgraded.md (expired) + team-verified.md (malformed stale_after).
	if summary.StaleCount != 2 {
		t.Fatalf("expected StaleCount=2, got %d", summary.StaleCount)
	}

	// Hidden dot-path .hidden/secret.md must be excluded completely.
	for _, f := range summary.Findings {
		if f.Path == ".hidden/secret.md" {
			t.Fatalf("dot-path .hidden/secret.md must be excluded, got finding: %+v", f)
		}
	}

	// Verify deterministic ordering: errors before warnings before info.
	assertFindingsSorted(t, summary.Findings)

	t.Run("LogFrontmatterAndNonISOHeadingErrors", func(t *testing.T) {
		tmp := t.TempDir()
		writeTestFile(t, filepath.Join(tmp, "index.md"), "---\nokf_version: \"0.3\"\ntitle: Log Errors\n---\n\n# Index\n")
		writeTestFile(t, filepath.Join(tmp, "log.md"), "---\ntitle: Forbidden Log FM\n---\n\n# Log\n\n## June 2026\n* Not an ISO date.\n")

		res, err := okf.ValidateBundleFS(tmp, okf.ValidateOptions{Now: fixedValidateNow})
		if err != nil {
			t.Fatalf("ValidateBundleFS(log errors): %v", err)
		}
		if res.Conformant {
			t.Fatalf("expected Conformant=false for log.md E006/E005 errors")
		}
		if !hasFindingAtLine(res.Findings, okf.LevelError, "E006", "log.md", 1) {
			t.Errorf("expected E006 error at line 1 for log.md frontmatter; findings=%+v", res.Findings)
		}
		if !hasFindingAtLine(res.Findings, okf.LevelError, "E005", "log.md", 7) {
			t.Errorf("expected E005 error at physical line 7 for log.md non-ISO heading; findings=%+v", res.Findings)
		}
	})

	t.Run("RejectsOutOfRootSymlink", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks require elevated privileges on windows")
		}
		outer := t.TempDir()
		secretPath := filepath.Join(outer, "secret.md")
		writeTestFile(t, secretPath, "---\ntype: Secret\ntitle: Outside Bundle\n---\n\nMust never be read.\n")

		bundleDir := filepath.Join(outer, "bundle")
		writeTestFile(t, filepath.Join(bundleDir, "index.md"), "---\nokf_version: \"0.3\"\ntitle: Symlink Test\n---\n\n* [Escape](escape.md)\n")
		if err := os.Symlink(secretPath, filepath.Join(bundleDir, "escape.md")); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		res, err := okf.ValidateBundleFS(bundleDir, okf.ValidateOptions{Now: fixedValidateNow})
		if err != nil {
			t.Fatalf("ValidateBundleFS(symlink): %v", err)
		}
		if res.ConceptCount != 0 {
			t.Fatalf("escaping symlink must not be parsed as a concept, got ConceptCount=%d", res.ConceptCount)
		}
		if !hasFinding(res.Findings, okf.LevelWarning, "W117", "escape.md") {
			t.Errorf("expected W117 warning for escaping symlink escape.md; findings=%+v", res.Findings)
		}
		if res.BrokenLinkCount != 1 || !hasFinding(res.Findings, okf.LevelWarning, "W116", "index.md") {
			t.Errorf("expected link to rejected symlink to be reported as W116 broken link; broken=%+v findings=%+v",
				res.BrokenLinks, res.Findings)
		}
	})

	t.Run("MaxItemsTruncatesSlicesButPreservesTotals", func(t *testing.T) {
		capped, err := okf.ValidateBundleFS(root, okf.ValidateOptions{
			Now:      fixedValidateNow,
			MaxItems: 1,
		})
		if err != nil {
			t.Fatalf("ValidateBundleFS(MaxItems=1): %v", err)
		}
		if len(capped.Findings) != 1 {
			t.Fatalf("expected len(Findings)=1 with MaxItems=1, got %d", len(capped.Findings))
		}
		if len(capped.OrphanConcepts) != 1 {
			t.Fatalf("expected len(OrphanConcepts)=1 with MaxItems=1, got %d", len(capped.OrphanConcepts))
		}
		if capped.ErrorCount != summary.ErrorCount ||
			capped.WarningCount != summary.WarningCount ||
			capped.InfoCount != summary.InfoCount ||
			capped.BrokenLinkCount != summary.BrokenLinkCount ||
			capped.OrphanCount != summary.OrphanCount {
			t.Fatalf("MaxItems=1 must preserve exact totals:\n got: err=%d warn=%d info=%d broken=%d orphan=%d\nwant: err=%d warn=%d info=%d broken=%d orphan=%d",
				capped.ErrorCount, capped.WarningCount, capped.InfoCount, capped.BrokenLinkCount, capped.OrphanCount,
				summary.ErrorCount, summary.WarningCount, summary.InfoCount, summary.BrokenLinkCount, summary.OrphanCount)
		}
	})
}

func TestSummarizeIndexedBundleParity(t *testing.T) {
	bundles := []string{
		filepath.Join("testdata", "acme_retail"),
		filepath.Join("testdata", "adversarial_bundle"),
	}

	for _, bundleDir := range bundles {
		t.Run(filepath.Base(bundleDir), func(t *testing.T) {
			fsSummary, err := okf.ValidateBundleFS(bundleDir, okf.ValidateOptions{
				Now: fixedValidateNow,
			})
			if err != nil {
				t.Fatalf("ValidateBundleFS(%s): %v", bundleDir, err)
			}

			// Simulate persisted TreeDB DocOutlineRecord (.md only) + DocEdgeRecord
			// plus a zero-FS asset existence oracle (mirroring TreeDB ColFiles lookup).
			files := loadFixtureTree(t, bundleDir)
			assetSet := make(map[string]struct{})
			mdSet := make(map[string]struct{})
			var mdPaths []string
			for rel := range files {
				if isDotRelPath(rel) {
					continue
				}
				norm := okf.NormalizeRelPath(rel)
				if filepath.Ext(rel) != ".md" {
					assetSet[norm] = struct{}{}
					continue
				}
				mdSet[norm] = struct{}{}
				mdPaths = append(mdPaths, rel)
			}
			slices.Sort(mdPaths)

			existsInMemory := func(relPath string) bool {
				norm := okf.NormalizeRelPath(relPath)
				if _, ok := assetSet[norm]; ok {
					return true
				}
				_, ok := mdSet[norm]
				return ok
			}

			bundleInfo := okf.BundleInfo{Root: ""}
			if rawIdx, ok := files["index.md"]; ok {
				idxDoc := okf.ParseDocument("index.md", "", rawIdx)
				if idxDoc.FrontmatterErr == nil {
					bundleInfo.OKFVersion = idxDoc.OKFSpecVersion
					bundleInfo.Title = idxDoc.Title
					bundleInfo.Description = idxDoc.Description
					bundleInfo.License = idxDoc.License
					bundleInfo.Explicit = idxDoc.OKFSpecVersion != "" || idxDoc.License != ""
				}
			}

			var docs []okf.IndexedDocSummary
			var edges []okf.IndexedEdgeSummary
			for _, rel := range mdPaths {
				raw := files[rel]
				parsed := okf.ParseDocument(rel, "", raw)
				docFindings := append([]okf.Finding(nil), parsed.Findings...)

				body := ""
				bodyStartLine := 0
				if parsed.BodyByteOffset <= len(raw) {
					body = string(raw[parsed.BodyByteOffset:])
					bodyStartLine = bytes.Count(raw[:parsed.BodyByteOffset], []byte("\n"))
				}
				bEdges, edgeFindings := okf.BuildBundleEdges(parsed, body, bodyStartLine, bundleInfo, existsInMemory)
				docFindings = append(docFindings, edgeFindings...)

				docs = append(docs, okf.IndexedDocSummary{
					Path:                parsed.RelPath,
					BundleRoot:          parsed.BundleRoot,
					Role:                parsed.Role,
					Type:                parsed.Type,
					Title:               parsed.EffectiveTitle,
					TrustTier:           parsed.TrustTier,
					Status:              parsed.Status,
					SupersededBy:        parsed.SupersededBy, // intentionally raw frontmatter value to test normalization parity
					StaleAfterRaw:       parsed.StaleAfterRaw,
					StaleAfterUnix:      parsed.StaleAfterUnix,
					HasStaleAfter:       parsed.HasStaleAfter,
					MalformedStaleAfter: parsed.MalformedStaleAfter,
					OKFVersion:          parsed.OKFSpecVersion,
					Findings:            docFindings,
				})

				for _, e := range bEdges {
					// Simulate DocEdgeRecord where non-.md assets and excluded dot-paths
					// (not in DocOutlineRecord) have TargetMissing=true until confirmed by opts.TargetExists.
					_, isMDTarget := mdSet[okf.NormalizeRelPath(e.TargetPath)]
					edges = append(edges, okf.IndexedEdgeSummary{
						SourcePath:    e.SourcePath,
						TargetPath:    e.TargetPath,
						Kind:          e.Kind,
						Line:          e.Line,
						RawTarget:     e.RawTarget,
						TargetMissing: !isMDTarget,
					})
				}
			}

			// Run SummarizeIndexedBundle with zero filesystem access; TargetExists only
			// consults our in-memory assetSet (mirroring TreeDB ColFiles lookup).
			indexedSummary := okf.SummarizeIndexedBundle(docs, edges, okf.ValidateOptions{
				Now: fixedValidateNow,
				TargetExists: func(relPath string) bool {
					_, ok := assetSet[okf.NormalizeRelPath(relPath)]
					return ok
				},
			})

			if !reflect.DeepEqual(indexedSummary, fsSummary) {
				t.Fatalf("SummarizeIndexedBundle diverged from ValidateBundleFS:\nindexed: %+v\n     fs: %+v",
					indexedSummary, fsSummary)
			}
		})
	}
}

func TestValidateBundle_NonPositiveEpochStaleAfter(t *testing.T) {
	cases := []struct {
		name       string
		staleAfter string
		wantUnix   int64
	}{
		{name: "EpochZeroDate", staleAfter: "1970-01-01", wantUnix: 0},
		{name: "PreEpochTimestamp", staleAfter: "1969-12-31T00:00:00Z", wantUnix: -86400},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			indexMD := "---\nokf_version: \"0.3\"\ntitle: Epoch Stale Test\n---\n\n* [Legacy](legacy.md)\n"
			conceptMD := "---\ntype: Metric\ntitle: Legacy Metric\nstale_after: \"" + tc.staleAfter + "\"\n---\n\nOld metric.\n"
			writeTestFile(t, filepath.Join(tmp, "index.md"), indexMD)
			writeTestFile(t, filepath.Join(tmp, "legacy.md"), conceptMD)

			fsSummary, err := okf.ValidateBundleFS(tmp, okf.ValidateOptions{Now: fixedValidateNow})
			if err != nil {
				t.Fatalf("ValidateBundleFS(%s): %v", tc.name, err)
			}
			if !fsSummary.Conformant || fsSummary.ErrorCount != 0 || fsSummary.WarningCount != 0 {
				t.Fatalf("expected conformant with 0 errors/warnings, got err=%d warn=%d findings=%+v",
					fsSummary.ErrorCount, fsSummary.WarningCount, fsSummary.Findings)
			}
			if fsSummary.StaleCount != 1 {
				t.Fatalf("expected StaleCount=1 for stale_after=%q, got %d", tc.staleAfter, fsSummary.StaleCount)
			}
			if fsSummary.InfoCount != 1 || !hasFinding(fsSummary.Findings, okf.LevelInfo, "I201", "legacy.md") {
				t.Fatalf("expected I201 info finding for legacy.md, got info=%d findings=%+v",
					fsSummary.InfoCount, fsSummary.Findings)
			}

			// Verify zero-FS SummarizeIndexedBundle matches ValidateBundleFS 1:1.
			parsedIdx := okf.ParseDocument("index.md", "", []byte(indexMD))
			parsedConcept := okf.ParseDocument("legacy.md", "", []byte(conceptMD))
			if !parsedConcept.HasStaleAfter || parsedConcept.StaleAfterUnix != tc.wantUnix {
				t.Fatalf("unexpected parsed stale_after: has=%v unix=%d want=%d",
					parsedConcept.HasStaleAfter, parsedConcept.StaleAfterUnix, tc.wantUnix)
			}
			docs := []okf.IndexedDocSummary{
				{
					Path:       parsedIdx.RelPath,
					Role:       parsedIdx.Role,
					Title:      parsedIdx.EffectiveTitle,
					OKFVersion: parsedIdx.OKFSpecVersion,
					Findings:   parsedIdx.Findings,
				},
				{
					Path:                parsedConcept.RelPath,
					Role:                parsedConcept.Role,
					Type:                parsedConcept.Type,
					Title:               parsedConcept.EffectiveTitle,
					TrustTier:           parsedConcept.TrustTier,
					Status:              parsedConcept.Status,
					StaleAfterRaw:       parsedConcept.StaleAfterRaw,
					StaleAfterUnix:      parsedConcept.StaleAfterUnix,
					HasStaleAfter:       parsedConcept.HasStaleAfter,
					MalformedStaleAfter: parsedConcept.MalformedStaleAfter,
					Findings:            parsedConcept.Findings,
				},
			}
			edges := []okf.IndexedEdgeSummary{
				{
					SourcePath: "index.md",
					TargetPath: "legacy.md",
					Kind:       okf.EdgeKindIndexLink,
					Line:       6,
					RawTarget:  "legacy.md",
				},
			}

			indexedSummary := okf.SummarizeIndexedBundle(docs, edges, okf.ValidateOptions{Now: fixedValidateNow})
			if !reflect.DeepEqual(indexedSummary, fsSummary) {
				t.Fatalf("SummarizeIndexedBundle diverged from ValidateBundleFS for %s:\nindexed: %+v\n     fs: %+v",
					tc.name, indexedSummary, fsSummary)
			}
		})
	}
}

func hasFinding(findings []okf.Finding, level, code, path string) bool {
	for _, f := range findings {
		if f.Level == level && f.Code == code && f.Path == path {
			return true
		}
	}
	return false
}

func hasFindingAtLine(findings []okf.Finding, level, code, path string, line int) bool {
	for _, f := range findings {
		if f.Level == level && f.Code == code && f.Path == path && f.Line == line {
			return true
		}
	}
	return false
}

func TestValidateBundle_SkipsNonRegularFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mkfifo not available on windows")
	}
	if _, err := exec.LookPath("mkfifo"); err != nil {
		t.Skip("mkfifo command unavailable")
	}

	tmp := t.TempDir()
	writeTestFile(t, filepath.Join(tmp, "index.md"), "---\nokf_version: \"0.3\"\ntitle: FIFO Test\n---\n\n# Index\n")
	pipePath := filepath.Join(tmp, "hang.md")
	if out, err := exec.Command("mkfifo", pipePath).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo %s: %v (%s)", pipePath, err, string(out))
	}

	summary, err := okf.ValidateBundleFS(tmp, okf.ValidateOptions{Now: fixedValidateNow})
	if err != nil {
		t.Fatalf("ValidateBundleFS(FIFO): %v", err)
	}
	if !summary.Conformant || summary.ErrorCount != 0 || summary.WarningCount != 0 {
		t.Fatalf("expected FIFO to be ignored cleanly, got err=%d warn=%d findings=%+v",
			summary.ErrorCount, summary.WarningCount, summary.Findings)
	}
}

func TestValidateBundle_DirectoryLinkWithoutIndexParity(t *testing.T) {
	tmp := t.TempDir()
	indexMD := "---\nokf_version: \"0.3\"\ntitle: Dir Link Test\n---\n\n* [Guides](guides/)\n* [Intro](guides/intro.md)\n"
	introMD := "---\ntype: Guide\ntitle: Intro\n---\n\nWelcome.\n"
	writeTestFile(t, filepath.Join(tmp, "index.md"), indexMD)
	writeTestFile(t, filepath.Join(tmp, "guides", "intro.md"), introMD)

	fsSummary, err := okf.ValidateBundleFS(tmp, okf.ValidateOptions{Now: fixedValidateNow})
	if err != nil {
		t.Fatalf("ValidateBundleFS(dir link): %v", err)
	}
	if !fsSummary.Conformant || fsSummary.ErrorCount != 0 || fsSummary.WarningCount != 0 || fsSummary.BrokenLinkCount != 0 {
		t.Fatalf("expected directory link guides/ without guides/index.md to have 0 W116 warnings, got err=%d warn=%d broken=%d findings=%+v",
			fsSummary.ErrorCount, fsSummary.WarningCount, fsSummary.BrokenLinkCount, fsSummary.Findings)
	}

	parsedIdx := okf.ParseDocument("index.md", "", []byte(indexMD))
	parsedIntro := okf.ParseDocument("guides/intro.md", "", []byte(introMD))
	docs := []okf.IndexedDocSummary{
		{
			Path:       parsedIdx.RelPath,
			Role:       parsedIdx.Role,
			Title:      parsedIdx.EffectiveTitle,
			OKFVersion: parsedIdx.OKFSpecVersion,
			Findings:   parsedIdx.Findings,
		},
		{
			Path:      parsedIntro.RelPath,
			Role:      parsedIntro.Role,
			Type:      parsedIntro.Type,
			Title:     parsedIntro.EffectiveTitle,
			TrustTier: parsedIntro.TrustTier,
			Status:    parsedIntro.Status,
			Findings:  parsedIntro.Findings,
		},
	}
	edges := []okf.IndexedEdgeSummary{
		{
			SourcePath:    "index.md",
			TargetPath:    "guides/index.md",
			Kind:          okf.EdgeKindIndexLink,
			Line:          6,
			RawTarget:     "guides/",
			TargetMissing: true, // guides/index.md does not exist in DocOutlineRecord
		},
		{
			SourcePath:    "index.md",
			TargetPath:    "guides/intro.md",
			Kind:          okf.EdgeKindIndexLink,
			Line:          7,
			RawTarget:     "guides/intro.md",
			TargetMissing: false,
		},
	}

	indexedSummary := okf.SummarizeIndexedBundle(docs, edges, okf.ValidateOptions{Now: fixedValidateNow})
	if !reflect.DeepEqual(indexedSummary, fsSummary) {
		t.Fatalf("SummarizeIndexedBundle diverged from ValidateBundleFS for directory link:\nindexed: %+v\n     fs: %+v",
			indexedSummary, fsSummary)
	}
}

func TestValidateBundle_SelfSupersededConceptHasEmptyReplacement(t *testing.T) {
	tmp := t.TempDir()
	indexMD := "---\nokf_version: \"0.3\"\ntitle: Self Superseded\n---\n\n* [Self](metrics/self.md)\n"
	selfMD := "---\ntype: Metric\ntitle: Self Metric\nstatus: deprecated\nsuperseded_by: /metrics/self.md\n---\n\nRetired.\n"
	writeTestFile(t, filepath.Join(tmp, "index.md"), indexMD)
	writeTestFile(t, filepath.Join(tmp, "metrics", "self.md"), selfMD)

	fsSummary, err := okf.ValidateBundleFS(tmp, okf.ValidateOptions{
		Now:                  fixedValidateNow,
		IncludeLifecycleInfo: true,
	})
	if err != nil {
		t.Fatalf("ValidateBundleFS(self-superseded): %v", err)
	}
	wantSuperseded := []okf.SupersededRedirect{{Path: "metrics/self.md", SupersededBy: ""}}
	if !reflect.DeepEqual(fsSummary.Superseded, wantSuperseded) {
		t.Fatalf("Superseded mismatch:\n got: %+v\nwant: %+v", fsSummary.Superseded, wantSuperseded)
	}

	parsedIdx := okf.ParseDocument("index.md", "", []byte(indexMD))
	parsedSelf := okf.ParseDocument("metrics/self.md", "", []byte(selfMD))
	docs := []okf.IndexedDocSummary{
		{
			Path:       parsedIdx.RelPath,
			Role:       parsedIdx.Role,
			Title:      parsedIdx.EffectiveTitle,
			OKFVersion: parsedIdx.OKFSpecVersion,
		},
		{
			Path:         parsedSelf.RelPath,
			Role:         parsedSelf.Role,
			Type:         parsedSelf.Type,
			Title:        parsedSelf.EffectiveTitle,
			TrustTier:    parsedSelf.TrustTier,
			Status:       parsedSelf.Status,
			SupersededBy: parsedSelf.SupersededBy,
		},
	}
	edges := []okf.IndexedEdgeSummary{
		{
			SourcePath: "index.md",
			TargetPath: "metrics/self.md",
			Kind:       okf.EdgeKindIndexLink,
			Line:       6,
			RawTarget:  "metrics/self.md",
		},
	}
	indexedSummary := okf.SummarizeIndexedBundle(docs, edges, okf.ValidateOptions{
		Now:                  fixedValidateNow,
		IncludeLifecycleInfo: true,
	})
	if !reflect.DeepEqual(indexedSummary, fsSummary) {
		t.Fatalf("SummarizeIndexedBundle diverged from ValidateBundleFS for self-superseded:\nindexed: %+v\n     fs: %+v",
			indexedSummary, fsSummary)
	}
}

func TestValidateBundle_LinkToHiddenFileBrokenParity(t *testing.T) {
	tmp := t.TempDir()
	indexMD := "---\nokf_version: \"0.3\"\ntitle: Hidden Link\n---\n\n* [Secret](.hidden/secret.md)\n"
	secretMD := "---\ntype: Secret\ntitle: Hidden\n---\n\nExcluded.\n"
	writeTestFile(t, filepath.Join(tmp, "index.md"), indexMD)
	writeTestFile(t, filepath.Join(tmp, ".hidden", "secret.md"), secretMD)

	fsSummary, err := okf.ValidateBundleFS(tmp, okf.ValidateOptions{Now: fixedValidateNow})
	if err != nil {
		t.Fatalf("ValidateBundleFS(hidden link): %v", err)
	}
	if fsSummary.BrokenLinkCount != 1 || !hasFinding(fsSummary.Findings, okf.LevelWarning, "W116", "index.md") {
		t.Fatalf("expected W116 broken link for .hidden/secret.md, got broken=%d findings=%+v",
			fsSummary.BrokenLinkCount, fsSummary.Findings)
	}

	parsedIdx := okf.ParseDocument("index.md", "", []byte(indexMD))
	docs := []okf.IndexedDocSummary{
		{
			Path:       parsedIdx.RelPath,
			Role:       parsedIdx.Role,
			Title:      parsedIdx.EffectiveTitle,
			OKFVersion: parsedIdx.OKFSpecVersion,
		},
	}
	edges := []okf.IndexedEdgeSummary{
		{
			SourcePath:    "index.md",
			TargetPath:    ".hidden/secret.md",
			Kind:          okf.EdgeKindIndexLink,
			Line:          6,
			RawTarget:     ".hidden/secret.md",
			TargetMissing: true,
		},
	}
	indexedSummary := okf.SummarizeIndexedBundle(docs, edges, okf.ValidateOptions{Now: fixedValidateNow})
	if !reflect.DeepEqual(indexedSummary, fsSummary) {
		t.Fatalf("SummarizeIndexedBundle diverged from ValidateBundleFS for hidden link:\nindexed: %+v\n     fs: %+v",
			indexedSummary, fsSummary)
	}
}

func assertFindingsSorted(t *testing.T, findings []okf.Finding) {
	t.Helper()
	rank := func(lvl string) int {
		switch lvl {
		case okf.LevelError:
			return 0
		case okf.LevelWarning:
			return 1
		case okf.LevelInfo:
			return 2
		default:
			return 3
		}
	}
	for i := 1; i < len(findings); i++ {
		prev, cur := findings[i-1], findings[i]
		rp, rc := rank(prev.Level), rank(cur.Level)
		if rp > rc {
			t.Fatalf("findings not sorted by severity at %d: %+v before %+v", i, prev, cur)
		}
		if rp == rc && prev.Path > cur.Path {
			t.Fatalf("findings not sorted by path at %d: %+v before %+v", i, prev, cur)
		}
		if rp == rc && prev.Path == cur.Path && prev.Line > cur.Line {
			t.Fatalf("findings not sorted by line at %d: %+v before %+v", i, prev, cur)
		}
		if rp == rc && prev.Path == cur.Path && prev.Line == cur.Line && prev.Code > cur.Code {
			t.Fatalf("findings not sorted by code at %d: %+v before %+v", i, prev, cur)
		}
	}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func isDotRelPath(rel string) bool {
	for _, part := range strings.Split(rel, "/") {
		if len(part) > 0 && part[0] == '.' {
			return true
		}
	}
	return false
}
