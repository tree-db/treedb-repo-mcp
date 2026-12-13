package traces

import (
	"context"
	"fmt"
	"math/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/crypto"
)

func walkSpanTree(nodes []*SpanNode, fn func(*SpanRecord)) {
	for _, n := range nodes {
		if n == nil {
			continue
		}
		fn(&n.Span)
		walkSpanTree(n.Children, fn)
	}
}

func assertAllPayloadsRedacted(t *testing.T, sp *SpanRecord) {
	t.Helper()
	if sp.InputText != "" ||
		sp.OutputText != "" ||
		sp.ToolArgsJSON != "" ||
		sp.ToolResultText != "" ||
		sp.ErrorMessage != "" ||
		sp.AttributesJSON != "" {
		t.Fatalf("redacted span %s/%s leaked payload: input=%q output=%q toolArgs=%q toolRes=%q err=%q attrs=%q",
			sp.TraceID, sp.SpanID, sp.InputText, sp.OutputText, sp.ToolArgsJSON, sp.ToolResultText, sp.ErrorMessage, sp.AttributesJSON)
	}
}

func TestRLSAdversarial_ZeroCrossTenantLeaks(t *testing.T) {
	type modeSpec struct {
		name      string
		encrypted bool
	}
	modes := []modeSpec{
		{name: "plaintext_bm25_columnar", encrypted: false},
		{name: "encrypted_envelope_columnar", encrypted: true},
	}

	base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	tenants := []string{"tenant-alpha", "tenant-beta", "tenant-gamma", "tenant-shred"}
	repos := []string{"org/shared-repo", "org/alpha-only", "org/beta-only", "org/gamma-only"}
	aclPool := [][]string{
		{"eng", "sec"},
		{"eng"},
		{"fin", "audit"},
		{"sec", "audit"},
	}
	errTypes := []string{"timeout", "rate_limit", "tool_failure"}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			ctx := context.Background()
			tmp := t.TempDir()
			var ks *crypto.KeyStore
			opts := TraceStoreOptions{
				EnableBM25:      true,
				DisableColumnar: false,
			}
			if mode.encrypted {
				prov, err := crypto.NewStaticKeyProvider(map[string][]byte{"kek-rls": mustRandKEK(t)})
				if err != nil {
					t.Fatalf("NewStaticKeyProvider: %v", err)
				}
				ks, err = crypto.OpenKeyStore(filepath.Join(tmp, "keystore.json"), prov, "kek-rls")
				if err != nil {
					t.Fatalf("OpenKeyStore: %v", err)
				}
				ec, err := crypto.NewEnvelopeCipher(ks, crypto.EnvelopeCipherOptions{})
				if err != nil {
					t.Fatalf("NewEnvelopeCipher: %v", err)
				}
				opts.PayloadCipher = ec
			}

			ts, err := OpenTraceStore(filepath.Join(tmp, "traces-db"), opts)
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()

			if !ts.ColumnarEnabled() {
				t.Fatalf("expected typed_column_part columnar sidecars enabled")
			}
			if mode.encrypted && ts.BM25Enabled() {
				t.Fatalf("BM25 must be automatically disabled when PayloadCipher is active")
			}
			if !mode.encrypted && !ts.BM25Enabled() {
				t.Fatalf("expected BM25 enabled in plaintext mode")
			}

			// Deterministic pseudo-random multi-tenant dataset across 1h, 24h, 7d, 30d.
			rng := rand.New(rand.NewSource(20261205))
			offsets := []time.Duration{
				-30 * time.Minute,    // inside 1h
				-12 * time.Hour,      // inside 24h
				-4 * 24 * time.Hour,  // inside 7d
				-20 * 24 * time.Hour, // inside 30d
			}

			var allSpans []SpanRecord
			traceOwner := make(map[string]string)
			canaryByTenant := make(map[string]string)
			for _, ten := range tenants {
				canaryByTenant[ten] = "canary_" + strings.ReplaceAll(ten, "-", "_") + "_secret99"
			}

			spanSeq := 0
			for ti, ten := range tenants {
				for trIdx := 0; trIdx < 12; trIdx++ {
					traceID := fmt.Sprintf("tr-%s-%02d", ten, trIdx)
					traceOwner[traceID] = ten
					repo := repos[(ti+trIdx)%len(repos)]
					acls := aclPool[(ti+trIdx)%len(aclPool)]
					off := offsets[trIdx%len(offsets)]
					startTime := base.Add(off).Add(time.Duration(rng.Intn(600)) * time.Second)
					canary := canaryByTenant[ten]

					// 2 spans per trace: root + child (some errors).
					for child := 0; child < 2; child++ {
						spanSeq++
						spanID := fmt.Sprintf("sp-%05d", spanSeq)
						parentID := ""
						if child == 1 {
							parentID = fmt.Sprintf("sp-%05d", spanSeq-1)
						}
						status := "ok"
						errType := ""
						errMsg := ""
						if (trIdx+child)%3 == 0 {
							status = "error"
							errType = errTypes[(trIdx+ti)%len(errTypes)]
							errMsg = fmt.Sprintf("err_%s_%d %s", ten, spanSeq, canary)
						}
						allSpans = append(allSpans, SpanRecord{
							TraceID:        traceID,
							SpanID:         spanID,
							ParentSpanID:   parentID,
							TenantID:       ten,
							Repo:           repo,
							ACLGroups:      append([]string(nil), acls...),
							AgentID:        fmt.Sprintf("agent-%d", trIdx%4),
							Client:         "agy",
							Model:          "claude-sonnet-4-6",
							Status:         status,
							ErrorType:      errType,
							ErrorMessage:   errMsg,
							StartNs:        startTime.Add(time.Duration(child) * time.Second).UnixNano(),
							DurationMs:     int64(50 + rng.Intn(500)),
							InputTokens:    int64(100 + rng.Intn(400)),
							OutputTokens:   int64(50 + rng.Intn(200)),
							CostUSD:        0.005,
							InputText:      fmt.Sprintf("prompt for %s span=%s %s", ten, spanID, canary),
							OutputText:     fmt.Sprintf("output for %s span=%s %s", ten, spanID, canary),
							ToolArgsJSON:   fmt.Sprintf(`{"secret":"%s"}`, canary),
							ToolResultText: fmt.Sprintf("tool result %s", canary),
							AttributesJSON: fmt.Sprintf(`{"attr_canary":"%s"}`, canary),
						})
					}
				}
			}

			if _, err := ts.WriteSpans(ctx, allSpans); err != nil {
				t.Fatalf("WriteSpans: %v", err)
			}

			// Helper oracle for a given SecurityContext and [sinceNs, untilNs] window.
			oracleMatches := func(sc *SecurityContext, sinceNs, untilNs int64) []SpanRecord {
				cs := compileScope(sc)
				var matched []SpanRecord
				for i := range allSpans {
					sp := &allSpans[i]
					if sinceNs > 0 && sp.StartNs < sinceNs {
						continue
					}
					if untilNs > 0 && sp.StartNs > untilNs {
						continue
					}
					if !cs.allows(sp) {
						continue
					}
					matched = append(matched, *sp)
				}
				return matched
			}

			// Build diverse adversarial SecurityContext probes.
			scopes := []*SecurityContext{
				{TenantID: "tenant-alpha"},
				{TenantID: "tenant-beta", AllowedRepos: []string{"org/shared-repo", "org/beta-only"}},
				{TenantID: "tenant-gamma", ACLGroups: []string{"eng", "audit"}},
				{TenantID: "tenant-alpha", AllowedRepos: []string{"org/shared-repo"}, ACLGroups: []string{"sec"}, RedactPayloads: true},
				{TenantID: "tenant-beta", RedactPayloads: true},
				{TenantID: "tenant-shred", RedactPayloads: false},
				{TenantID: "tenant-shred", RedactPayloads: true},
				{TenantID: "tenant-nonexistent"},
				{AllowedRepos: []string{"org/alpha-only"}, ACLGroups: []string{"fin"}},
			}

			windows := []struct {
				name string
				dur  time.Duration
			}{
				{"1h", 1 * time.Hour},
				{"24h", 24 * time.Hour},
				{"7d", 7 * 24 * time.Hour},
				{"30d", 30 * 24 * time.Hour},
			}

			// 1. Adversarial ComputeRollups across all scopes, all windows, both adaptive and ForceColumnar.
			for si, sc := range scopes {
				for _, win := range windows {
					sinceNs := base.Add(-win.dur).UnixNano()
					untilNs := base.Add(1 * time.Hour).UnixNano()
					expected := oracleMatches(sc, sinceNs, untilNs)
					expTraces := make(map[string]struct{})
					var expInTok, expOutTok int64
					expErrs := 0
					for _, sp := range expected {
						expTraces[sp.TraceID] = struct{}{}
						expInTok += sp.InputTokens
						expOutTok += sp.OutputTokens
						if sp.Status == "error" {
							expErrs++
						}
					}

					for _, forceCol := range []bool{false, true} {
						roll, err := ts.ComputeRollups(ctx, RollupQuery{
							SinceNs:       sinceNs,
							UntilNs:       untilNs,
							Scope:         sc,
							ForceColumnar: forceCol,
						})
						if err != nil {
							t.Fatalf("scope[%d] win=%s forceCol=%v ComputeRollups: %v", si, win.name, forceCol, err)
						}
						if roll.TotalSpans != len(expected) ||
							roll.TotalTraces != len(expTraces) ||
							roll.ErrorSpans != expErrs ||
							roll.InputTokens != expInTok ||
							roll.OutputTokens != expOutTok {
							t.Fatalf("scope[%d] win=%s forceCol=%v (%s) mismatch: got spans=%d traces=%d errs=%d in=%d out=%d; want spans=%d traces=%d errs=%d in=%d out=%d",
								si, win.name, forceCol, roll.ExecutionPath,
								roll.TotalSpans, roll.TotalTraces, roll.ErrorSpans, roll.InputTokens, roll.OutputTokens,
								len(expected), len(expTraces), expErrs, expInTok, expOutTok)
						}
						for _, eg := range roll.TopErrors {
							if sc.TenantID != "" && traceOwner[eg.SampleTraceID] != sc.TenantID {
								t.Fatalf("CROSS-TENANT LEAK in TopErrors: scope tenant=%q got SampleTraceID=%q (owner=%q)",
									sc.TenantID, eg.SampleTraceID, traceOwner[eg.SampleTraceID])
							}
							if sc.RedactPayloads && eg.SampleMessage != "" {
								t.Fatalf("REDACTION LEAK in TopErrors: expected empty SampleMessage, got %q", eg.SampleMessage)
							}
						}
					}
				}
			}

			// 2. Adversarial ListTraces + BM25 q= cross-tenant & redaction probing.
			for si, sc := range scopes {
				// Unfiltered ListTraces under scope.
				expected := oracleMatches(sc, 0, 0)
				expTraces := make(map[string]struct{})
				for _, sp := range expected {
					expTraces[sp.TraceID] = struct{}{}
				}
				listRes, err := ts.ListTraces(ctx, ListTracesQuery{
					Limit: 500,
					Scope: sc,
				})
				if err != nil {
					t.Fatalf("scope[%d] ListTraces: %v", si, err)
				}
				if len(listRes.Traces) != len(expTraces) {
					t.Fatalf("scope[%d] ListTraces count = %d, want %d", si, len(listRes.Traces), len(expTraces))
				}
				for _, tr := range listRes.Traces {
					if _, ok := expTraces[tr.TraceID]; !ok {
						t.Fatalf("CROSS-TENANT/SCOPE LEAK in ListTraces: scope[%d] got unauthorized trace %q", si, tr.TraceID)
					}
				}

				// Probe EVERY tenant's secret canary via q= (BM25 in plaintext mode, scan in encrypted mode).
				for targetTenant, canary := range canaryByTenant {
					qRes, err := ts.ListTraces(ctx, ListTracesQuery{
						Query: canary,
						Limit: 500,
						Scope: sc,
					})
					if err != nil {
						t.Fatalf("scope[%d] ListTraces(q=%s): %v", si, canary, err)
					}
					if sc.RedactPayloads {
						// Under RedactPayloads=true, payload canaries MUST NOT be probable via q=.
						if len(qRes.Traces) != 0 {
							t.Fatalf("REDACTION ORACLE LEAK: scope[%d] RedactPayloads=true matched %d traces for payload canary %q",
								si, len(qRes.Traces), canary)
						}
						continue
					}
					if sc.TenantID != "" && sc.TenantID != targetTenant {
						// Probing another tenant's canary MUST return 0 traces!
						if len(qRes.Traces) != 0 {
							t.Fatalf("CROSS-TENANT BM25/QUERY LEAK: tenant=%q probed %q canary and got %d traces",
								sc.TenantID, targetTenant, len(qRes.Traces))
						}
					}
					for _, tr := range qRes.Traces {
						if _, ok := expTraces[tr.TraceID]; !ok {
							t.Fatalf("CROSS-TENANT/SCOPE LEAK in ListTraces(q=%s): unauthorized trace %q", canary, tr.TraceID)
						}
					}
				}
			}

			// 3. Adversarial GetTraceTree: try fetching EVERY trace under EVERY scope.
			for si, sc := range scopes {
				cs := compileScope(sc)
				for traceID, owner := range traceOwner {
					tree, found, err := ts.GetTraceTree(ctx, traceID, sc)
					if err != nil {
						t.Fatalf("scope[%d] GetTraceTree(%s): %v", si, traceID, err)
					}
					if sc.TenantID != "" && owner != sc.TenantID {
						if found || (tree != nil && tree.SpanCount > 0) {
							t.Fatalf("CROSS-TENANT LEAK in GetTraceTree: scope tenant=%q fetched trace %q owned by %q",
								sc.TenantID, traceID, owner)
						}
						continue
					}
					if found {
						walkSpanTree(tree.Roots, func(sp *SpanRecord) {
							if !cs.allows(sp) {
								t.Fatalf("SCOPE LEAK in GetTraceTree(%s): span %s violates scope %+v", traceID, sp.SpanID, sc)
							}
							if sc.RedactPayloads {
								assertAllPayloadsRedacted(t, sp)
							}
						})
					}
				}
			}

			// 4. In encrypted mode, crypto-shred tenant-shred and verify zero leaks & clean degradation.
			if mode.encrypted {
				revoked, err := ks.RevokeTenantDEK(ctx, "tenant-shred")
				if err != nil || revoked != 1 {
					t.Fatalf("RevokeTenantDEK(tenant-shred): revoked=%d err=%v", revoked, err)
				}
				shredTrace := "tr-tenant-shred-00"
				tree, found, err := ts.GetTraceTree(ctx, shredTrace, &SecurityContext{TenantID: "tenant-shred"})
				if err != nil || !found || tree.SpanCount != 2 {
					t.Fatalf("GetTraceTree shredded tenant: found=%v spans=%d err=%v", found, tree.SpanCount, err)
				}
				walkSpanTree(tree.Roots, func(sp *SpanRecord) {
					if sp.InputText != CryptoShreddedPlaceholder ||
						sp.OutputText != CryptoShreddedPlaceholder ||
						sp.ToolArgsJSON != CryptoShreddedPlaceholder ||
						sp.ToolResultText != CryptoShreddedPlaceholder ||
						sp.AttributesJSON != CryptoShreddedPlaceholder {
						t.Fatalf("shredded span %s did not degrade to %q: input=%q output=%q",
							sp.SpanID, CryptoShreddedPlaceholder, sp.InputText, sp.OutputText)
					}
				})

				// RedactPayloads=true on shredded tenant still returns empty strings (not placeholder).
				treeRedacted, found, err := ts.GetTraceTree(ctx, shredTrace, &SecurityContext{
					TenantID:       "tenant-shred",
					RedactPayloads: true,
				})
				if err != nil || !found {
					t.Fatalf("GetTraceTree shredded+redacted: found=%v err=%v", found, err)
				}
				walkSpanTree(treeRedacted.Roots, func(sp *SpanRecord) {
					assertAllPayloadsRedacted(t, sp)
				})

				// Rollups on shredded tenant remain intact on both row_scan and columnar.
				for _, forceCol := range []bool{false, true} {
					roll, err := ts.ComputeRollups(ctx, RollupQuery{
						SinceNs:       base.Add(-30 * 24 * time.Hour).UnixNano(),
						UntilNs:       base.Add(1 * time.Hour).UnixNano(),
						Scope:         &SecurityContext{TenantID: "tenant-shred"},
						ForceColumnar: forceCol,
					})
					if err != nil {
						t.Fatalf("ComputeRollups shredded forceCol=%v: %v", forceCol, err)
					}
					if roll.TotalSpans != 24 || roll.TotalTraces != 12 {
						t.Fatalf("shredded rollup totals = %+v, want 24 spans / 12 traces", roll)
					}
					for _, eg := range roll.TopErrors {
						if eg.SampleMessage != CryptoShreddedPlaceholder {
							t.Fatalf("shredded rollup TopErrors SampleMessage = %q, want %q", eg.SampleMessage, CryptoShreddedPlaceholder)
						}
					}
				}

				// Other tenants remain completely readable.
				alphaTree, found, err := ts.GetTraceTree(ctx, "tr-tenant-alpha-00", &SecurityContext{TenantID: "tenant-alpha"})
				if err != nil || !found || alphaTree.SpanCount != 2 {
					t.Fatalf("tenant-alpha impacted by tenant-shred revocation: found=%v spans=%d err=%v", found, alphaTree.SpanCount, err)
				}
				if !strings.Contains(alphaTree.Roots[0].Span.InputText, canaryByTenant["tenant-alpha"]) {
					t.Fatalf("tenant-alpha payload damaged after tenant-shred revocation: %q", alphaTree.Roots[0].Span.InputText)
				}
			}
		})
	}
}

// BenchmarkTracesRLSSelectivitySweep measures ComputeRollups (30d columnar vs
// row_scan) across tenant shares 0.1%, 1%, 10%, and 50% on 20,000 spans,
// reporting latency (ms/op), allocations (B/op, allocs/op), and DocFetches.
func BenchmarkTracesRLSSelectivitySweep(b *testing.B) {
	const totalSpans = 20000
	base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	type shareCase struct {
		label    string
		tenantID string
		count    int
	}
	cases := []shareCase{
		{label: "0.1pct", tenantID: "tenant-0p1", count: 20},
		{label: "1pct", tenantID: "tenant-1p0", count: 200},
		{label: "10pct", tenantID: "tenant-10p0", count: 2000},
		{label: "50pct", tenantID: "tenant-50p0", count: 10000},
	}

	// Precompute tenant assignment spread uniformly across the 20k timeline so
	// timestamps are realistic across the full 30-day window.
	tenantAssign := make([]string, totalSpans)
	for i := range tenantAssign {
		tenantAssign[i] = "tenant-bg"
	}
	// Assign disjoint strided slots for each target share.
	assignStrided := func(tenantID string, target int, offset int) {
		step := totalSpans / target
		for slot := 0; slot < target; slot++ {
			pos := (offset + slot*step) % totalSpans
			for tenantAssign[pos] != "tenant-bg" {
				pos = (pos + 1) % totalSpans
			}
			tenantAssign[pos] = tenantID
		}
	}
	assignStrided("tenant-0p1", 20, 0)
	assignStrided("tenant-1p0", 200, 1)
	assignStrided("tenant-10p0", 2000, 3)
	assignStrided("tenant-50p0", 10000, 0)

	populateSelectivityStore := func(disableColumnar bool) *TraceStore {
		dir := filepath.Join(b.TempDir(), fmt.Sprintf("rls-sel-col-%v", !disableColumnar))
		ts, err := OpenTraceStore(dir, TraceStoreOptions{
			DisableColumnar: disableColumnar,
		})
		if err != nil {
			b.Fatalf("OpenTraceStore: %v", err)
		}
		ctx := context.Background()
		for off := 0; off < totalSpans; off += wedgeBenchBatchSize {
			n := min(wedgeBenchBatchSize, totalSpans-off)
			batch := generateWedgeSpanBatch(base, off, n, totalSpans)
			for i := range batch {
				batch[i].TenantID = tenantAssign[off+i]
			}
			if _, err := ts.WriteSpans(ctx, batch); err != nil {
				_ = ts.Close()
				b.Fatalf("WriteSpans: %v", err)
			}
		}
		if err := ts.SyncDurable(); err != nil {
			_ = ts.Close()
			b.Fatalf("SyncDurable: %v", err)
		}
		return ts
	}

	colStore := populateSelectivityStore(false)
	defer colStore.Close()
	rowStore := populateSelectivityStore(true)
	defer rowStore.Close()

	sinceNs := base.Add(-30 * 24 * time.Hour).UnixNano()
	untilNs := base.Add(1 * time.Hour).UnixNano()
	ctx := context.Background()

	for _, sc := range cases {
		for _, mode := range []struct {
			name  string
			store *TraceStore
		}{
			{"columnar", colStore},
			{"row_scan", rowStore},
		} {
			b.Run(fmt.Sprintf("share=%s/mode=%s", sc.label, mode.name), func(b *testing.B) {
				q := RollupQuery{
					SinceNs: sinceNs,
					UntilNs: untilNs,
					Scope:   &SecurityContext{TenantID: sc.tenantID},
				}
				var last TraceRollups
				var err error
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					last, err = mode.store.ComputeRollups(ctx, q)
					if err != nil {
						b.Fatalf("ComputeRollups: %v", err)
					}
				}
				b.StopTimer()
				if last.TotalSpans != sc.count {
					b.Fatalf("share=%s mode=%s TotalSpans=%d, want %d", sc.label, mode.name, last.TotalSpans, sc.count)
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/1e6, "ms/op")
				b.ReportMetric(float64(last.DocFetches), "doc_fetches/op")
				b.ReportMetric(float64(last.TotalSpans), "matched_spans")
			})
		}
	}
}
