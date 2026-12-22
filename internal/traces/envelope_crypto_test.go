package traces

import (
	"context"
	"crypto/rand"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/crypto"
)

type countingPayloadCipher struct {
	inner        *crypto.EnvelopeCipher
	encryptCalls atomic.Int64
	decryptCalls atomic.Int64
}

func (c *countingPayloadCipher) Encrypt(ctx context.Context, aad, plaintext []byte) ([]byte, error) {
	c.encryptCalls.Add(1)
	return c.inner.Encrypt(ctx, aad, plaintext)
}

func (c *countingPayloadCipher) Decrypt(ctx context.Context, aad, ciphertext []byte) ([]byte, error) {
	c.decryptCalls.Add(1)
	return c.inner.Decrypt(ctx, aad, ciphertext)
}

func (c *countingPayloadCipher) Algorithm() string {
	return c.inner.Algorithm()
}

func (c *countingPayloadCipher) ActiveKeyID(ctx context.Context, tenantID string) (string, error) {
	return c.inner.ActiveKeyID(ctx, tenantID)
}

func mustRandKEK(t testing.TB) []byte {
	t.Helper()
	k := make([]byte, crypto.KeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return k
}

func TestTraceStore_EnvelopeCipherRoundTripKEKRotationAndCryptoShredding(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dbDir := filepath.Join(tmp, "traces-db")
	ksPath := filepath.Join(tmp, "keystore.json")

	kekV1 := mustRandKEK(t)
	kekV2 := mustRandKEK(t)
	provBoth, err := crypto.NewStaticKeyProvider(map[string][]byte{
		"kek-v1": kekV1,
		"kek-v2": kekV2,
	})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider: %v", err)
	}
	ks, err := crypto.OpenKeyStore(ksPath, provBoth, "kek-v1")
	if err != nil {
		t.Fatalf("OpenKeyStore: %v", err)
	}
	envCipher, err := crypto.NewEnvelopeCipher(ks, crypto.EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher: %v", err)
	}

	ts, err := OpenTraceStore(dbDir, TraceStoreOptions{
		PayloadCipher: envCipher,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}

	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	longPrompt := strings.Repeat("Confidential tenant-alpha architecture secret prompt payload. ", 20)
	_, err = ts.WriteSpans(ctx, []SpanRecord{
		{
			TraceID:        "tr-alpha",
			SpanID:         "sp-alpha-1",
			TenantID:       "tenant-alpha",
			AgentID:        "agent-1",
			Model:          "claude-sonnet-4-6",
			Status:         "error",
			ErrorType:      "timeout",
			ErrorMessage:   "alpha upstream secret timeout detail",
			StartNs:        base.Add(-10 * time.Minute).UnixNano(),
			DurationMs:     450,
			InputTokens:    1200,
			OutputTokens:   300,
			CostUSD:        0.015,
			InputText:      longPrompt,
			OutputText:     "alpha confidential output response",
			ToolArgsJSON:   `{"secret":"alpha-arg"}`,
			ToolResultText: "alpha tool result",
		},
		{
			TraceID:      "tr-beta",
			SpanID:       "sp-beta-1",
			TenantID:     "tenant-beta",
			AgentID:      "agent-2",
			Model:        "gpt-5",
			Status:       "ok",
			StartNs:      base.Add(-5 * time.Minute).UnixNano(),
			DurationMs:   200,
			InputTokens:  800,
			OutputTokens: 200,
			CostUSD:      0.010,
			InputText:    "beta prompt stays readable",
			OutputText:   "beta response stays readable",
		},
	})
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	if err := ts.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Zero-downtime KEK rotation: kek-v1 -> kek-v2, then reopen with ONLY kek-v2.
	rewrapped, err := ks.RewrapAllDEKs(ctx, "kek-v1", "kek-v2")
	if err != nil || rewrapped != 2 {
		t.Fatalf("RewrapAllDEKs: rewrapped=%d err=%v", rewrapped, err)
	}
	provV2Only, err := crypto.NewStaticKeyProvider(map[string][]byte{"kek-v2": kekV2})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider(v2): %v", err)
	}
	ks2, err := crypto.OpenKeyStore(ksPath, provV2Only, "kek-v2")
	if err != nil {
		t.Fatalf("reopen KeyStore: %v", err)
	}
	envCipher2, err := crypto.NewEnvelopeCipher(ks2, crypto.EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("reopen EnvelopeCipher: %v", err)
	}
	ts2, err := OpenTraceStore(dbDir, TraceStoreOptions{
		PayloadCipher: envCipher2,
	})
	if err != nil {
		t.Fatalf("reopen TraceStore: %v", err)
	}
	defer ts2.Close()

	// Pre-rotation spans must decrypt cleanly and carry auto-populated alg + per-tenant key_id.
	spAlpha, ok, err := ts2.GetSpan(ctx, "tr-alpha", "sp-alpha-1")
	if err != nil || !ok {
		t.Fatalf("GetSpan alpha after KEK rotation: ok=%v err=%v", ok, err)
	}
	if spAlpha.PayloadEncAlg != crypto.AlgorithmAES256GCM || !strings.HasPrefix(spAlpha.PayloadKeyID, "dek_") {
		t.Fatalf("unexpected alpha enc metadata: alg=%q key_id=%q", spAlpha.PayloadEncAlg, spAlpha.PayloadKeyID)
	}
	if spAlpha.InputText != longPrompt || spAlpha.ErrorMessage != "alpha upstream secret timeout detail" {
		t.Fatalf("alpha decrypted payload mismatch")
	}

	spBeta, ok, err := ts2.GetSpan(ctx, "tr-beta", "sp-beta-1")
	if err != nil || !ok {
		t.Fatalf("GetSpan beta after KEK rotation: ok=%v err=%v", ok, err)
	}
	if spBeta.PayloadKeyID == spAlpha.PayloadKeyID {
		t.Fatalf("expected distinct per-tenant DEK key_ids, both=%q", spBeta.PayloadKeyID)
	}
	if spBeta.InputText != "beta prompt stays readable" {
		t.Fatalf("beta decrypted payload mismatch: %q", spBeta.InputText)
	}

	// Crypto-shred tenant-alpha via RevokeTenantDEK.
	revoked, err := ks2.RevokeTenantDEK(ctx, "tenant-alpha")
	if err != nil || revoked != 1 {
		t.Fatalf("RevokeTenantDEK: revoked=%d err=%v", revoked, err)
	}

	// GetSpan, ListByTraceID, and GetTraceTree for tenant-alpha must NOT crash;
	// metadata remains intact while encrypted payloads return "[crypto-shredded]".
	shredSpan, ok, err := ts2.GetSpan(ctx, "tr-alpha", "sp-alpha-1")
	if err != nil || !ok {
		t.Fatalf("GetSpan shredded alpha: ok=%v err=%v", ok, err)
	}
	if shredSpan.InputTokens != 1200 || shredSpan.OutputTokens != 300 {
		t.Fatalf("metadata damaged on shredded span: %+v", shredSpan)
	}
	if shredSpan.InputText != CryptoShreddedPlaceholder ||
		shredSpan.OutputText != CryptoShreddedPlaceholder ||
		shredSpan.ToolArgsJSON != CryptoShreddedPlaceholder ||
		shredSpan.ToolResultText != CryptoShreddedPlaceholder ||
		shredSpan.ErrorMessage != CryptoShreddedPlaceholder {
		t.Fatalf("expected %q on shredded span payloads, got input=%q output=%q err=%q",
			CryptoShreddedPlaceholder, shredSpan.InputText, shredSpan.OutputText, shredSpan.ErrorMessage)
	}

	tree, found, err := ts2.GetTraceTree(ctx, "tr-alpha", nil)
	if err != nil || !found || tree.SpanCount != 1 {
		t.Fatalf("GetTraceTree shredded alpha: found=%v err=%v", found, err)
	}
	if tree.Roots[0].Span.InputText != CryptoShreddedPlaceholder {
		t.Fatalf("GetTraceTree root payload = %q, want %q", tree.Roots[0].Span.InputText, CryptoShreddedPlaceholder)
	}

	// tenant-beta remains completely readable.
	spBetaAfter, ok, err := ts2.GetSpan(ctx, "tr-beta", "sp-beta-1")
	if err != nil || !ok || spBetaAfter.InputText != "beta prompt stays readable" {
		t.Fatalf("tenant-beta impacted by tenant-alpha shred: ok=%v err=%v input=%q", ok, err, spBetaAfter.InputText)
	}

	// OLAP rollups (both row-scan and columnar) remain fully functional without crashing.
	for _, forceCol := range []bool{false, true} {
		roll, err := ts2.ComputeRollups(ctx, RollupQuery{
			SinceNs:       base.Add(-1 * time.Hour).UnixNano(),
			UntilNs:       base.Add(1 * time.Hour).UnixNano(),
			ForceColumnar: forceCol,
		})
		if err != nil {
			t.Fatalf("ComputeRollups(forceCol=%v) after shred: %v", forceCol, err)
		}
		if roll.TotalSpans != 2 || roll.InputTokens != 2000 || roll.ErrorSpans != 1 {
			t.Fatalf("ComputeRollups(forceCol=%v) totals mismatch: %+v", forceCol, roll)
		}
		if len(roll.TopErrors) != 1 || roll.TopErrors[0].SampleMessage != CryptoShreddedPlaceholder {
			t.Fatalf("ComputeRollups(forceCol=%v) TopErrors = %+v, want SampleMessage=%q",
				forceCol, roll.TopErrors, CryptoShreddedPlaceholder)
		}
	}
}

func TestTraceStore_RollupsZeroDecryptCalls(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	prov, err := crypto.NewStaticKeyProvider(map[string][]byte{"kek-1": mustRandKEK(t)})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider: %v", err)
	}
	ks, err := crypto.OpenKeyStore(filepath.Join(tmp, "keystore.json"), prov, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore: %v", err)
	}
	inner, err := crypto.NewEnvelopeCipher(ks, crypto.EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher: %v", err)
	}
	counting := &countingPayloadCipher{inner: inner}

	ts, err := OpenTraceStore(filepath.Join(tmp, "traces-db"), TraceStoreOptions{
		PayloadCipher: counting,
	})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	_, err = ts.WriteSpans(ctx, []SpanRecord{
		{
			TraceID:      "tr-ok",
			SpanID:       "sp-ok",
			TenantID:     "tenant-a",
			Repo:         "snissn/gomap",
			Status:       "ok",
			StartNs:      base.Add(-20 * time.Minute).UnixNano(),
			DurationMs:   100,
			InputTokens:  500,
			OutputTokens: 100,
			InputText:    strings.Repeat("ok prompt ", 80),
			OutputText:   strings.Repeat("ok response ", 80),
		},
		{
			TraceID:      "tr-err",
			SpanID:       "sp-err",
			TenantID:     "tenant-a",
			Repo:         "snissn/treedb-repo-mcp",
			Status:       "error",
			ErrorType:    "rate_limit",
			ErrorMessage: "429 too many requests",
			StartNs:      base.Add(-10 * time.Minute).UnixNano(),
			DurationMs:   250,
			InputTokens:  700,
			OutputTokens: 50,
			InputText:    strings.Repeat("error prompt ", 80),
		},
	})
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	if counting.encryptCalls.Load() == 0 {
		t.Fatalf("expected Encrypt calls during WriteSpans")
	}

	// 1. ComputeRollups with Scope.RedactPayloads=true must invoke 0 Decrypt calls
	//    on BOTH row-scan and columnar paths, even when error spans exist.
	counting.decryptCalls.Store(0)
	for _, forceCol := range []bool{false, true} {
		roll, err := ts.ComputeRollups(ctx, RollupQuery{
			SinceNs:       base.Add(-1 * time.Hour).UnixNano(),
			UntilNs:       base.Add(1 * time.Hour).UnixNano(),
			ForceColumnar: forceCol,
			Scope:         &SecurityContext{RedactPayloads: true},
		})
		if err != nil {
			t.Fatalf("ComputeRollups(RedactPayloads=true, forceCol=%v): %v", forceCol, err)
		}
		if roll.TotalSpans != 2 || roll.ErrorSpans != 1 {
			t.Fatalf("unexpected rollup totals: %+v", roll)
		}
	}
	if got := counting.decryptCalls.Load(); got != 0 {
		t.Fatalf("expected 0 Decrypt calls for RedactPayloads=true rollups, got %d", got)
	}

	// 2. Normal metadata-only rollups without error spans must invoke 0 Decrypt calls
	//    even with Scope == nil.
	counting.decryptCalls.Store(0)
	for _, forceCol := range []bool{false, true} {
		roll, err := ts.ComputeRollups(ctx, RollupQuery{
			SinceNs:       base.Add(-1 * time.Hour).UnixNano(),
			UntilNs:       base.Add(1 * time.Hour).UnixNano(),
			Repo:          "snissn/gomap",
			ForceColumnar: forceCol,
		})
		if err != nil {
			t.Fatalf("ComputeRollups(ok-only, forceCol=%v): %v", forceCol, err)
		}
		if roll.TotalSpans != 1 || roll.ErrorSpans != 0 {
			t.Fatalf("unexpected ok-only rollup totals: %+v", roll)
		}
	}
	if got := counting.decryptCalls.Load(); got != 0 {
		t.Fatalf("expected 0 Decrypt calls for metadata-only rollups without errors, got %d", got)
	}
}

// A span the caller may not see must look missing, even when it cannot be decrypted.
func TestGetSpanScoped_ChecksScopeBeforeDecrypting(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ts, err := OpenTraceStore(dir, TraceStoreOptions{PayloadCipher: &reversePayloadCipher{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ts.WriteSpans(ctx, []SpanRecord{{TraceID: "t", SpanID: "s", TenantID: "tenant-a", OpName: "chat", Status: "ok", StartNs: 1, InputText: "hello"}}); err != nil {
		t.Fatal(err)
	}
	if rec, found, err := ts.GetSpanScoped(ctx, "t", "s", &SecurityContext{TenantID: "tenant-a"}); err != nil || !found || rec.InputText != "hello" {
		t.Fatalf("with the key: %+v found=%v err=%v", rec, found, err)
	}
	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}
	if ts, err = OpenTraceStore(dir, TraceStoreOptions{}); err != nil {
		t.Fatal(err)
	}
	defer ts.Close()
	if _, found, err := ts.GetSpanScoped(ctx, "t", "s", &SecurityContext{TenantID: "tenant-b"}); err != nil || found {
		t.Fatalf("another tenant: found=%v err=%v, want not found and no error", found, err)
	}
	if _, _, err := ts.GetSpanScoped(ctx, "t", "s", &SecurityContext{TenantID: "tenant-a"}); err == nil {
		t.Fatal("the owner must still see the decryption error")
	}
	if rec, found, err := ts.GetSpanScoped(ctx, "t", "s", &SecurityContext{TenantID: "tenant-a", RedactPayloads: true}); err != nil || !found || rec.InputText != "" {
		t.Fatalf("a redacted caller needs no key: %+v found=%v err=%v", rec, found, err)
	}
}

type reversePayloadCipher struct{}

func (reversePayloadCipher) Encrypt(_ context.Context, _, text []byte) ([]byte, error) {
	out := slices.Clone(text)
	slices.Reverse(out)
	return out, nil
}

func (c reversePayloadCipher) Decrypt(ctx context.Context, aad, text []byte) ([]byte, error) {
	return c.Encrypt(ctx, aad, text)
}
func (reversePayloadCipher) Algorithm() string                                   { return "test" }
func (reversePayloadCipher) ActiveKeyID(context.Context, string) (string, error) { return "k", nil }
