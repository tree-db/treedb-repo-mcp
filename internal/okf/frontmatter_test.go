package okf_test

import (
	"bytes"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/okf"
)

func loadFixtureTree(t *testing.T, root string) map[string][]byte {
	t.Helper()
	files := make(map[string][]byte)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = raw
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return files
}

func TestAcmeRetailFixtureInventory(t *testing.T) {
	files := loadFixtureTree(t, filepath.Join("testdata", "acme_retail"))
	if len(files) != 18 {
		t.Fatalf("expected 18 files in testdata/acme_retail (viz.html excluded), got %d", len(files))
	}
	if _, hasViz := files["viz.html"]; hasViz {
		t.Fatal("viz.html must not be vendored in testdata/acme_retail")
	}

	var concepts, indexes, logs, assets int
	types := make(map[string]int)
	for rel, raw := range files {
		doc := okf.ParseDocument(rel, "", raw)
		for _, f := range doc.Findings {
			if f.Level == okf.LevelError || f.Level == okf.LevelWarning {
				t.Errorf("unexpected %s finding on acme_retail/%s: [%s] %s", f.Level, rel, f.Code, f.Message)
			}
		}
		switch doc.Role {
		case okf.RoleConcept:
			concepts++
			types[doc.Type]++
		case okf.RoleBundleIndex, okf.RoleSubIndex:
			indexes++
		case okf.RoleLog:
			logs++
		case okf.RoleAsset:
			assets++
		default:
			t.Errorf("unexpected role %q for acme_retail/%s", doc.Role, rel)
		}
	}

	if concepts != 9 || indexes != 7 || logs != 1 || assets != 1 {
		t.Fatalf("unexpected inventory: concepts=%d indexes=%d logs=%d assets=%d", concepts, indexes, logs, assets)
	}
	if types["Metric"] != 3 || types["Attested Computation"] != 2 || types["Policy"] != 2 || types["BigQuery Table"] != 1 || types["Skill"] != 1 {
		t.Fatalf("unexpected type counts: %+v", types)
	}

	// Verify unquoted !!timestamp parsing, trust tier, and attestation on revenue-ytd.md.
	revDoc := okf.ParseDocument("computations/revenue-ytd.md", "", files["computations/revenue-ytd.md"])
	if !revDoc.AttestedDefined {
		t.Fatal("expected revenue-ytd.md AttestedDefined=true")
	}
	if revDoc.TrustTier != okf.TrustHumanReviewed {
		t.Fatalf("expected revenue-ytd.md TrustTier=human_reviewed, got %q", revDoc.TrustTier)
	}
	if !revDoc.HasInlineComputationFence {
		t.Fatal("expected revenue-ytd.md HasInlineComputationFence=true")
	}
	if revDoc.IsStale(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("expected revenue-ytd.md to be fresh on 2026-11-01")
	}
	if !revDoc.IsStale(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("expected revenue-ytd.md to be stale on 2027-01-01")
	}

	// Verify deprecated metric & superseded_by edge.
	legDoc := okf.ParseDocument("metrics/gross-margin-legacy.md", "", files["metrics/gross-margin-legacy.md"])
	if legDoc.Status != "deprecated" || okf.IsCurrentKnowledge(legDoc.Status) {
		t.Fatalf("expected deprecated status, got %q", legDoc.Status)
	}
	edges, ef := okf.BuildBundleEdges(legDoc, string(files["metrics/gross-margin-legacy.md"][legDoc.BodyByteOffset:]), 0, okf.BundleInfo{OKFVersion: "0.3"}, nil)
	if len(ef) != 0 {
		t.Fatalf("unexpected edge findings: %+v", ef)
	}
	hasSuperseded := false
	for _, e := range edges {
		if e.Kind == okf.EdgeKindSupersededBy && e.TargetPath == "metrics/gross-margin.md" {
			hasSuperseded = true
		}
	}
	if !hasSuperseded {
		t.Fatalf("expected okf_superseded_by edge to metrics/gross-margin.md, got %+v", edges)
	}
}

func TestParseDocument_AcmeRetailAndAdversarial(t *testing.T) {
	files := loadFixtureTree(t, filepath.Join("testdata", "adversarial_bundle"))
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	// 1. Trust downgrade: verified before generated.at -> unverified + I202; scalar tags NOT comma-split; stale_after date-only.
	dg := okf.ParseDocument("concepts/downgraded.md", "", files["concepts/downgraded.md"])
	if dg.Role != okf.RoleConcept {
		t.Fatalf("downgraded role=%q, want concept", dg.Role)
	}
	if dg.TrustTier != okf.TrustUnverified || !dg.SupersededVerification {
		t.Fatalf("expected downgraded trust=unverified with supersededVerification=true, got tier=%q sup=%v", dg.TrustTier, dg.SupersededVerification)
	}
	if !slices.Equal(dg.Tags, []string{"a, b"}) {
		t.Fatalf("scalar tags must not comma-split (§11.2), got %#v", dg.Tags)
	}
	if !dg.IsStale(now) {
		t.Fatal("expected downgraded.md stale on 2026-11-01 (stale_after=2026-01-01)")
	}

	// 2. team: actor -> machine_confirmed; malformed stale_after -> IsStale(now) == true; unknown status -> not current.
	tv := okf.ParseDocument("concepts/team-verified.md", "", files["concepts/team-verified.md"])
	if tv.TrustTier != okf.TrustMachineConfirmed {
		t.Fatalf("team: actor must yield machine_confirmed, got %q", tv.TrustTier)
	}
	if !tv.MalformedStaleAfter || !tv.IsStale(now) {
		t.Fatalf("malformed stale_after must never be fresh: malformed=%v stale=%v", tv.MalformedStaleAfter, tv.IsStale(now))
	}
	if tv.Status != "experimental" || okf.IsCurrentKnowledge(tv.Status) {
		t.Fatalf("unknown status must be preserved raw and excluded from current knowledge, got %q", tv.Status)
	}

	// 3. Unattested computation -> AttestedDefined=false + W113; bare parameter mapping coerced to 1-element list.
	uc := okf.ParseDocument("concepts/unattested-comp.md", "", files["concepts/unattested-comp.md"])
	if uc.AttestedDefined {
		t.Fatal("expected unattested-comp AttestedDefined=false")
	}
	if len(uc.Parameters) != 1 || uc.Parameters[0].Name != "dt" {
		t.Fatalf("expected single-mapping parameters coerced to 1-item list, got %+v", uc.Parameters)
	}

	// 4. Duplicate key & YAML alias bomb rejected as E001.
	for _, bad := range []string{"concepts/duplicate-key.md", "concepts/alias-bomb.md"} {
		d := okf.ParseDocument(bad, "", files[bad])
		if d.Role != okf.RoleMalformedFM || d.FrontmatterErr == nil {
			t.Fatalf("%s: expected RoleMalformedFM with error, got role=%q err=%v", bad, d.Role, d.FrontmatterErr)
		}
	}

	// 5. Reserved files & dot-paths.
	subIdx := okf.ParseDocument("concepts/index.md", "", files["concepts/index.md"])
	if subIdx.Role != okf.RoleSubIndex {
		t.Fatalf("subdir index.md must never be a concept, got %q", subIdx.Role)
	}
	hasE004 := false
	for _, f := range subIdx.Findings {
		if f.Level == okf.LevelError && f.Code == "E004" {
			hasE004 = true
		}
	}
	if !hasE004 {
		t.Fatalf("expected E004 on subdir index.md with frontmatter, got %+v", subIdx.Findings)
	}

	logDoc := okf.ParseDocument("log.md", "", files["log.md"])
	if logDoc.Role != okf.RoleLog {
		t.Fatalf("expected RoleLog, got %q", logDoc.Role)
	}
	hasW118 := false
	for _, f := range logDoc.Findings {
		if f.Level == okf.LevelError {
			t.Fatalf("out-of-order log.md dates must be W118 warning (not error), got %+v", f)
		}
		if f.Level == okf.LevelWarning && f.Code == "W118" {
			hasW118 = true
		}
	}
	if !hasW118 {
		t.Fatalf("expected W118 warning on out-of-order log.md, got %+v", logDoc.Findings)
	}

	if r := okf.ParseDocument("README.md", "", files["README.md"]).Role; r != okf.RoleNonConceptMarkdown {
		t.Fatalf("README.md role=%q, want non_concept_md", r)
	}
	if r := okf.ParseDocument(".hidden/secret.md", "", files[".hidden/secret.md"]).Role; r != okf.RoleExcluded {
		t.Fatalf(".hidden/secret.md role=%q, want excluded", r)
	}

	// 6. BOM + CRLF BodyByteOffset exactness.
	bomCRLF := append([]byte{0xEF, 0xBB, 0xBF}, []byte("---\r\ntype: Concept\r\n---\r\nLine4\r\n")...)
	docBOM := okf.ParseDocument("bom.md", "", bomCRLF)
	if docBOM.Role != okf.RoleConcept {
		t.Fatalf("BOM+CRLF doc role=%q", docBOM.Role)
	}
	if got := string(bomCRLF[docBOM.BodyByteOffset:]); got != "Line4\r\n" {
		t.Fatalf("BodyByteOffset sliced %q, want %q", got, "Line4\r\n")
	}
	// Verify 1-based line number of BodyByteOffset equals line 4.
	lineNum := bytes.Count(bomCRLF[:docBOM.BodyByteOffset], []byte{'\n'}) + 1
	if lineNum != 4 {
		t.Fatalf("expected body to start on physical line 4, got %d", lineNum)
	}
}

func TestDiscoverBundleRootsSingleFileAndMultiBundle(t *testing.T) {
	acmeFiles := loadFixtureTree(t, filepath.Join("testdata", "acme_retail"))
	repoIndex := make(map[string][]byte)
	for rel, raw := range acmeFiles {
		if path.Base(rel) == "index.md" {
			repoIndex["bundles/acme_retail/"+rel] = raw
		}
	}
	// Simulate SyncRepoPaths passing ONLY one changed file inside a nested bundle!
	reg := okf.DiscoverBundleRoots(
		[]string{"bundles/acme_retail/metrics/revenue.md"},
		false,
		func(relIndexPath string) ([]byte, bool) {
			raw, ok := repoIndex[relIndexPath]
			return raw, ok
		},
	)
	inBundle, info := reg.BundleForPath("bundles/acme_retail/metrics/revenue.md")
	if !inBundle || info.Root != "bundles/acme_retail" || info.OKFVersion != "0.3" {
		t.Fatalf("single-file SyncRepoPaths discovery failed: inBundle=%v info=%+v", inBundle, info)
	}
	if inOther, _ := reg.BundleForPath("skills/okf-consume/SKILL.md"); inOther {
		t.Fatal("unrelated path outside bundles/acme_retail must not match explicit bundle")
	}
}

func TestResolveInBundleTargetAndEdges(t *testing.T) {
	files := loadFixtureTree(t, filepath.Join("testdata", "adversarial_bundle"))
	raw := files["concepts/downgraded.md"]
	doc := okf.ParseDocument("bundles/adv/concepts/downgraded.md", "bundles/adv", raw)
	body := string(raw[doc.BodyByteOffset:])
	edges, findings := okf.BuildBundleEdges(doc, body, bytes.Count(raw[:doc.BodyByteOffset], []byte{'\n'}), okf.BundleInfo{Root: "bundles/adv", OKFVersion: "0.3"}, nil)

	targets := make([]string, 0, len(edges))
	for _, e := range edges {
		targets = append(targets, e.TargetPath)
	}
	// Expect percent-decoded /metrics/gross%20margin.md#schema (deduped with [mref]) and broken does-not-exist.md.
	// Must NOT include obsidian-wikilink, fake.md (inline code), not-a-link.md (fenced code), or ../../../etc/passwd!
	want := []string{"bundles/adv/metrics/gross margin.md", "bundles/adv/concepts/does-not-exist.md"}
	slices.Sort(targets)
	slices.Sort(want)
	if !slices.Equal(targets, want) {
		t.Fatalf("unexpected resolved edges: got=%v want=%v (findings=%+v)", targets, want, findings)
	}
	hasEscapeWarn := false
	for _, f := range findings {
		if f.Code == "W117" && strings.Contains(f.Message, "escapes") {
			hasEscapeWarn = true
		}
	}
	if !hasEscapeWarn {
		t.Fatalf("expected W117 escape warning for ../../../etc/passwd, got %+v", findings)
	}

	// Verify v0.2 bare root-relative fallback for §6.2 path fields.
	v02Res := okf.ResolveInBundleTarget(
		"bundles/legacy",
		"bundles/legacy/metrics/rev.md",
		"tables/orders.md",
		true,
		func(p string) bool { return p == "bundles/legacy/tables/orders.md" },
	)
	if v02Res.Kind != okf.TargetInBundle || v02Res.RepoRelPath != "bundles/legacy/tables/orders.md" {
		t.Fatalf("expected v0.2 root fallback to resolve bundles/legacy/tables/orders.md, got %+v", v02Res)
	}

	// Verify angle-bracketed space-containing CommonMark link destination resolves in-bundle,
	// while unbracketed §5.1 scope descriptors with spaces remain TargetExternal.
	spacedDoc := okf.ParseDocument("bundles/adv/concepts/spaced.md", "bundles/adv", []byte("---\ntype: Concept\nsources:\n  - resource: all queries in BigQuery project X\n---\nSee [margin](<../metrics/gross margin.md>).\n"))
	spacedEdges, _ := okf.BuildBundleEdges(spacedDoc, "See [margin](<../metrics/gross margin.md>).\n", 5, okf.BundleInfo{Root: "bundles/adv", OKFVersion: "0.3"}, nil)
	if len(spacedEdges) != 1 || spacedEdges[0].TargetPath != "bundles/adv/metrics/gross margin.md" {
		t.Fatalf("expected angle-bracketed spaced link to resolve in-bundle and scope descriptor to stay external, got %+v", spacedEdges)
	}
}

func TestCodexRegression_MalformedStatusAndPreEpochStaleAfter(t *testing.T) {
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	// 1. Non-scalar status must NOT be treated as current knowledge.
	badStatus := okf.ParseDocument("bad.md", "", []byte("---\ntype: Concept\nstatus: [deprecated]\n---\nBody\n"))
	if okf.IsCurrentKnowledge(badStatus.Status) {
		t.Fatalf("non-scalar status must not be treated as current knowledge, got status=%q", badStatus.Status)
	}

	// 2. Pre-epoch (< 1970) and epoch-zero (1970-01-01) stale_after must evaluate stale, not absent.
	for _, ts := range []string{"1969-12-31", "1970-01-01"} {
		d := okf.ParseDocument("old.md", "", []byte("---\ntype: Concept\nstale_after: \""+ts+"\"\n---\nBody\n"))
		if !d.HasStaleAfter || !d.IsStale(now) {
			t.Fatalf("stale_after=%s must be detected as present and stale: has=%v unix=%d stale=%v", ts, d.HasStaleAfter, d.StaleAfterUnix, d.IsStale(now))
		}
	}

	// 3. Fractional-second ordering: verified 0.100Z before generated 0.900Z -> unverified.
	subsec := okf.ParseDocument("subsec.md", "", []byte("---\ntype: Concept\ngenerated: { by: agent/1.0, at: \"2026-12-09T12:00:00.900Z\" }\nverified:\n  - { by: \"human:alice\", at: \"2026-12-09T12:00:00.100Z\" }\n---\nBody\n"))
	if subsec.TrustTier != okf.TrustUnverified || !subsec.SupersededVerification {
		t.Fatalf("expected subsecond-earlier verification to downgrade to unverified, got tier=%q sup=%v", subsec.TrustTier, subsec.SupersededVerification)
	}

	// 4. Non-scalar generated.at must fail closed to unverified (never treated as absent).
	badGenAt := okf.ParseDocument("badgen.md", "", []byte("---\ntype: Concept\ngenerated: { by: agent/1.0, at: [2026-12-09] }\nverified:\n  - { by: \"human:alice\", at: \"2026-01-01T00:00:00Z\" }\n---\nBody\n"))
	if badGenAt.TrustTier != okf.TrustUnverified {
		t.Fatalf("non-scalar generated.at must fail closed to unverified, got %q", badGenAt.TrustTier)
	}

	// 5. CommonMark backslash-escaped punctuation, single-pass semicolon-terminated HTML entities
	// (not bare &copy, unknown &copycat;, or double-decoded &amp;#46; / &amp;#38; / &amp;amp;),
	// indented code blocks, HTML comments, inline-code-wrapped ref defs, and spaced angle-bracketed ref defs.
	escBody := "See [report](report\\(final\\).md), [sales](sales&amp;costs.md), [once1](report&amp;#46;md), [once2](sales&amp;#38;costs.md), [once3](a&amp;amp;b.md), [lit](a&copy.md), [unk](sales&copycat;.md), [ref][r], [margin][m], and [fake][codeRef].\n\n<!-- [commented](not-a-link-comment.md) -->\n\n`start\n[codeRef]: fake-code-ref.md\n`\n\n    [indented-code](not-a-link-indented.md)\n\n* List item\n    [list-link](in-list.md)\n\n`multiline\n[ignored](not-a-link.md)\n` and [after](real.md).\n\n[r]: q1&#40;rev&#41;.md\n[m]: <../metrics/gross margin.md>\n"
	bodyLinks := okf.ExtractBodyLinks(escBody, 3)
	gotTargets := make([]string, 0, len(bodyLinks))
	for _, bl := range bodyLinks {
		gotTargets = append(gotTargets, bl.Target)
	}
	wantTargets := []string{
		"<../metrics/gross margin.md>",
		"a&amp;b.md",
		"a&copy.md",
		"in-list.md",
		"q1(rev).md",
		"real.md",
		"report&#46;md",
		"report(final).md",
		"sales&#38;costs.md",
		"sales&costs.md",
		"sales&copycat;.md",
	}
	slices.Sort(gotTargets)
	slices.Sort(wantTargets)
	if !slices.Equal(gotTargets, wantTargets) {
		t.Fatalf("expected single-pass CommonMark link decoding, got=%v want=%v", gotTargets, wantTargets)
	}
	escDoc := okf.ParseDocument("bundles/adv/concepts/esc.md", "bundles/adv", []byte("---\ntype: Concept\n---\n"+escBody))
	escEdges, _ := okf.BuildBundleEdges(escDoc, escBody, 3, okf.BundleInfo{Root: "bundles/adv", OKFVersion: "0.3"}, nil)
	gotEsc := make([]string, 0, len(escEdges))
	for _, e := range escEdges {
		gotEsc = append(gotEsc, e.TargetPath)
	}
	wantEsc := []string{
		"bundles/adv/concepts/a&amp;b.md",
		"bundles/adv/concepts/a&copy.md",
		"bundles/adv/concepts/in-list.md",
		"bundles/adv/concepts/q1(rev).md",
		"bundles/adv/concepts/real.md",
		"bundles/adv/concepts/report&",
		"bundles/adv/concepts/report(final).md",
		"bundles/adv/concepts/sales&",
		"bundles/adv/concepts/sales&costs.md",
		"bundles/adv/concepts/sales&copycat;.md",
		"bundles/adv/metrics/gross margin.md",
	}
	slices.Sort(gotEsc)
	slices.Sort(wantEsc)
	if !slices.Equal(gotEsc, wantEsc) {
		t.Fatalf("expected CommonMark escape/entity/indented-code/spaced-ref handling, got=%v want=%v", gotEsc, wantEsc)
	}

	// 6. Far-future year 2300 (overflows time.UnixNano) must still order cleanly after 2026.
	farFuture := okf.ParseDocument("future.md", "", []byte("---\ntype: Concept\ngenerated: { by: agent/1.0, at: \"2300-01-01T00:00:00Z\" }\nverified:\n  - { by: \"human:alice\", at: \"2026-12-09T00:00:00Z\" }\n---\nBody\n"))
	if farFuture.TrustTier != okf.TrustUnverified || !farFuture.SupersededVerification {
		t.Fatalf("far-future 2300 generated.at must downgrade 2026 verification without UnixNano overflow, got tier=%q sup=%v", farFuture.TrustTier, farFuture.SupersededVerification)
	}

	// 7. generated.at must remain effective when generated.by is missing; malformed verified.by ("human: Alice") must not confer trust.
	noGenBy := okf.ParseDocument("nogenby.md", "", []byte("---\ntype: Concept\ngenerated: { at: \"2026-12-09\" }\nverified:\n  - { by: \"human:alice\", at: \"2026-01-01\" }\n---\nBody\n"))
	if noGenBy.TrustTier != okf.TrustUnverified {
		t.Fatalf("generated.at without generated.by must still downgrade older verification, got %q", noGenBy.TrustTier)
	}
	badActor := okf.ParseDocument("badactor.md", "", []byte("---\ntype: Concept\nverified:\n  - { by: \"human: Alice\", at: \"2026-12-09\" }\n---\nBody\n"))
	if badActor.TrustTier != okf.TrustUnverified {
		t.Fatalf("malformed actor 'human: Alice' must not confer trust, got %q", badActor.TrustTier)
	}

	// 8. v0.2 directory target `tables/` checks `tables/index.md` before falling back to bundle root.
	v02Dir := okf.ResolveInBundleTarget(
		"bundles/legacy",
		"bundles/legacy/computations/rev.md",
		"tables/",
		true,
		func(p string) bool { return p == "bundles/legacy/tables/index.md" },
	)
	if v02Dir.Kind != okf.TargetInBundle || v02Dir.RepoRelPath != "bundles/legacy/tables/index.md" {
		t.Fatalf("expected v0.2 directory fallback to resolve bundles/legacy/tables/index.md, got %+v", v02Dir)
	}
}

func BenchmarkParseFrontmatter(b *testing.B) {
	plainGo := []byte("package main\n\nfunc main() {}\n")
	b.Run("NonFrontmatterEarlyExit", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if okf.HasLeadingFrontmatterDelimiter(plainGo) {
				b.Fatal("unexpected delimiter")
			}
		}
	})

	raw, err := os.ReadFile(filepath.Join("testdata", "acme_retail", "computations", "revenue-ytd.md"))
	if err != nil {
		b.Fatalf("read fixture: %v", err)
	}
	b.Run("AcmeRetailAttestedComputation", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			doc := okf.ParseDocument("computations/revenue-ytd.md", "", raw)
			if doc.Role != okf.RoleConcept {
				b.Fatalf("unexpected role %q", doc.Role)
			}
		}
	})
}
