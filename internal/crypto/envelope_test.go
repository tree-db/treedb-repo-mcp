package crypto

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustRandomKey(t testing.TB) []byte {
	t.Helper()
	k := make([]byte, KeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return k
}

func makePromptPayload(size int) []byte {
	chunk := []byte("Analyze B+Tree leaf page split invariants, value-log pointer durability, and columnar zone-map pruning across shards. ")
	out := make([]byte, 0, size)
	for len(out) < size {
		rem := size - len(out)
		if rem < len(chunk) {
			out = append(out, chunk[:rem]...)
		} else {
			out = append(out, chunk...)
		}
	}
	return out
}

func TestEnvelopeCipher_RoundTripAndCompressThenEncrypt(t *testing.T) {
	ctx := context.Background()
	kek := mustRandomKey(t)
	prov, err := NewStaticKeyProvider(map[string][]byte{"kek-1": kek})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider: %v", err)
	}
	ks, err := OpenKeyStore(filepath.Join(t.TempDir(), "keystore.json"), prov, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore: %v", err)
	}
	cipher, err := NewEnvelopeCipher(ks, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher: %v", err)
	}

	tCtx := WithTenantID(ctx, "tenant-alpha")
	aad := []byte("tenant-alpha|tr-1|sp-1|input_text")

	// 1. Small payload (< 512 B): stored uncompressed (flag == 0).
	smallPT := []byte("short prompt payload under threshold")
	smallCT1, err := cipher.Encrypt(tCtx, aad, smallPT)
	if err != nil {
		t.Fatalf("Encrypt small: %v", err)
	}
	smallCT2, err := cipher.Encrypt(tCtx, aad, smallPT)
	if err != nil {
		t.Fatalf("Encrypt small 2: %v", err)
	}
	if bytes.Equal(smallCT1, smallCT2) {
		t.Fatalf("expected fresh CSPRNG nonce per Encrypt call")
	}
	if smallCT1[0] != wireVersionV1 || (smallCT1[1]&wireFlagZSTD) != 0 {
		t.Fatalf("expected uncompressed wire header for <512B payload, got ver=%d flags=%#x", smallCT1[0], smallCT1[1])
	}
	gotSmall, err := cipher.Decrypt(ctx, aad, smallCT1)
	if err != nil {
		t.Fatalf("Decrypt small: %v", err)
	}
	if !bytes.Equal(gotSmall, smallPT) {
		t.Fatalf("small round-trip mismatch: got %q want %q", gotSmall, smallPT)
	}

	// 2. Large repetitive payload (>= 512 B): compressed via ZSTD before AES-256-GCM.
	largePT := makePromptPayload(4096)
	largeCT, err := cipher.Encrypt(tCtx, aad, largePT)
	if err != nil {
		t.Fatalf("Encrypt large: %v", err)
	}
	if largeCT[0] != wireVersionV1 || (largeCT[1]&wireFlagZSTD) == 0 {
		t.Fatalf("expected ZSTD flag set for compressible 4 KiB payload, got ver=%d flags=%#x", largeCT[0], largeCT[1])
	}
	if len(largeCT) >= len(largePT)/4 {
		t.Fatalf("expected strong compress-then-encrypt ratio on repetitive 4 KiB payload: ct=%d pt=%d", len(largeCT), len(largePT))
	}
	gotLarge, err := cipher.Decrypt(ctx, aad, largeCT)
	if err != nil {
		t.Fatalf("Decrypt large: %v", err)
	}
	if !bytes.Equal(gotLarge, largePT) {
		t.Fatalf("large round-trip mismatch: len=%d want=%d", len(gotLarge), len(largePT))
	}

	// 3. Large incompressible random payload (>= 512 B): falls back to uncompressed.
	randPT := make([]byte, 2048)
	if _, err := rand.Read(randPT); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	randCT, err := cipher.Encrypt(tCtx, aad, randPT)
	if err != nil {
		t.Fatalf("Encrypt random: %v", err)
	}
	if (randCT[1] & wireFlagZSTD) != 0 {
		t.Fatalf("expected incompressible random payload to skip ZSTD flag, got flags=%#x", randCT[1])
	}
	gotRand, err := cipher.Decrypt(ctx, aad, randCT)
	if err != nil {
		t.Fatalf("Decrypt random: %v", err)
	}
	if !bytes.Equal(gotRand, randPT) {
		t.Fatalf("random round-trip mismatch")
	}
}

func TestEnvelopeCipher_TamperedCiphertextAndSwappedAAD(t *testing.T) {
	ctx := context.Background()
	prov, err := NewStaticKeyProvider(map[string][]byte{"kek-1": mustRandomKey(t)})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider: %v", err)
	}
	ks, err := OpenKeyStore(filepath.Join(t.TempDir(), "keystore.json"), prov, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore: %v", err)
	}
	cipher, err := NewEnvelopeCipher(ks, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher: %v", err)
	}

	tCtx := WithTenantID(ctx, "tenant-a")
	aad := []byte("12:tenant-a:4:tr-1:4:sp-1:input_text")
	pt := makePromptPayload(1024)
	ct, err := cipher.Encrypt(tCtx, aad, pt)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	// 1. Swapped AAD (different tenant, trace, span, or field) must fail.
	badAADs := [][]byte{
		[]byte("12:tenant-b:4:tr-1:4:sp-1:input_text"),
		[]byte("12:tenant-a:4:tr-2:4:sp-1:input_text"),
		[]byte("12:tenant-a:4:tr-1:4:sp-2:input_text"),
		[]byte("12:tenant-a:4:tr-1:4:sp-1:output_text"),
		nil,
	}
	for _, bad := range badAADs {
		if _, err := cipher.Decrypt(ctx, bad, ct); err == nil {
			t.Fatalf("expected Decrypt to fail for swapped AAD %q", bad)
		}
	}

	// 2. Tampering ciphertext body / tag must fail.
	tamperedBody := append([]byte(nil), ct...)
	tamperedBody[len(tamperedBody)-1] ^= 0x01
	if _, err := cipher.Decrypt(ctx, aad, tamperedBody); err == nil {
		t.Fatalf("expected Decrypt to fail for tampered tag byte")
	}

	// 3. Tampering header flags byte must fail authentication.
	tamperedFlags := append([]byte(nil), ct...)
	tamperedFlags[1] ^= wireFlagZSTD
	if _, err := cipher.Decrypt(ctx, aad, tamperedFlags); err == nil {
		t.Fatalf("expected Decrypt to fail for tampered header flags")
	}

	// 4. Truncated ciphertext must fail.
	if _, err := cipher.Decrypt(ctx, aad, ct[:4]); err == nil {
		t.Fatalf("expected Decrypt to fail for truncated ciphertext")
	}
}

func TestEnvelopeCipher_KEKRotationRewrapAllDEKs(t *testing.T) {
	ctx := context.Background()
	ksPath := filepath.Join(t.TempDir(), "keystore.json")
	kekV1 := mustRandomKey(t)
	kekV2 := mustRandomKey(t)

	provBoth, err := NewStaticKeyProvider(map[string][]byte{
		"kek-v1": kekV1,
		"kek-v2": kekV2,
	})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider: %v", err)
	}
	ks, err := OpenKeyStore(ksPath, provBoth, "kek-v1")
	if err != nil {
		t.Fatalf("OpenKeyStore: %v", err)
	}
	cipher, err := NewEnvelopeCipher(ks, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher: %v", err)
	}

	aadA := []byte("tenant-a|tr-1|sp-1|input_text")
	aadB := []byte("tenant-b|tr-2|sp-2|output_text")
	ptA := makePromptPayload(1024)
	ptB := []byte("tenant-b secret output")

	ctA, err := cipher.Encrypt(WithTenantID(ctx, "tenant-a"), aadA, ptA)
	if err != nil {
		t.Fatalf("Encrypt tenant-a: %v", err)
	}
	ctB, err := cipher.Encrypt(WithTenantID(ctx, "tenant-b"), aadB, ptB)
	if err != nil {
		t.Fatalf("Encrypt tenant-b: %v", err)
	}

	// Rotate KEK from kek-v1 -> kek-v2 with zero data rewrite.
	rewrapped, err := ks.RewrapAllDEKs(ctx, "kek-v1", "kek-v2")
	if err != nil {
		t.Fatalf("RewrapAllDEKs: %v", err)
	}
	if rewrapped != 2 {
		t.Fatalf("rewrapped = %d, want 2", rewrapped)
	}

	// Reopen KeyStore with ONLY kek-v2 (kek-v1 is completely removed).
	provV2Only, err := NewStaticKeyProvider(map[string][]byte{
		"kek-v2": kekV2,
	})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider(v2): %v", err)
	}
	ks2, err := OpenKeyStore(ksPath, provV2Only, "kek-v2")
	if err != nil {
		t.Fatalf("OpenKeyStore(reopen): %v", err)
	}
	cipher2, err := NewEnvelopeCipher(ks2, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher(reopen): %v", err)
	}

	// Pre-rotation ciphertexts must decrypt cleanly using kek-v2!
	gotA, err := cipher2.Decrypt(ctx, aadA, ctA)
	if err != nil {
		t.Fatalf("Decrypt pre-rotation tenant-a after KEK rotation: %v", err)
	}
	if !bytes.Equal(gotA, ptA) {
		t.Fatalf("pre-rotation tenant-a plaintext mismatch")
	}
	gotB, err := cipher2.Decrypt(ctx, aadB, ctB)
	if err != nil {
		t.Fatalf("Decrypt pre-rotation tenant-b after KEK rotation: %v", err)
	}
	if !bytes.Equal(gotB, ptB) {
		t.Fatalf("pre-rotation tenant-b plaintext mismatch")
	}
}

func TestEnvelopeCipher_RevokeTenantDEKCryptoShredding(t *testing.T) {
	ctx := context.Background()
	ksPath := filepath.Join(t.TempDir(), "keystore.json")
	prov, err := NewStaticKeyProvider(map[string][]byte{"kek-1": mustRandomKey(t)})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider: %v", err)
	}
	ks, err := OpenKeyStore(ksPath, prov, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore: %v", err)
	}
	cipher, err := NewEnvelopeCipher(ks, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher: %v", err)
	}

	aadA := []byte("tenant-a|tr-1|sp-1|input_text")
	aadB := []byte("tenant-b|tr-2|sp-2|input_text")
	ctA, err := cipher.Encrypt(WithTenantID(ctx, "tenant-a"), aadA, []byte("secret-a"))
	if err != nil {
		t.Fatalf("Encrypt tenant-a: %v", err)
	}
	ctB, err := cipher.Encrypt(WithTenantID(ctx, "tenant-b"), aadB, []byte("secret-b"))
	if err != nil {
		t.Fatalf("Encrypt tenant-b: %v", err)
	}

	// Warm unwrapped DEK cache for both tenants.
	if got, err := cipher.Decrypt(ctx, aadA, ctA); err != nil || string(got) != "secret-a" {
		t.Fatalf("warm decrypt tenant-a: got=%q err=%v", got, err)
	}
	if got, err := cipher.Decrypt(ctx, aadB, ctB); err != nil || string(got) != "secret-b" {
		t.Fatalf("warm decrypt tenant-b: got=%q err=%v", got, err)
	}

	// Revoke tenant-a (crypto-shredding).
	revoked, err := ks.RevokeTenantDEK(ctx, "tenant-a")
	if err != nil {
		t.Fatalf("RevokeTenantDEK: %v", err)
	}
	if revoked != 1 {
		t.Fatalf("revoked = %d, want 1", revoked)
	}

	// Immediate decryption must fail with ErrKeyRevoked (cache evicted).
	if _, err := cipher.Decrypt(ctx, aadA, ctA); !errors.Is(err, ErrKeyRevoked) {
		t.Fatalf("expected ErrKeyRevoked for tenant-a after revoke, got: %v", err)
	}
	// New encryption for revoked tenant must also fail with ErrKeyRevoked.
	if _, err := cipher.Encrypt(WithTenantID(ctx, "tenant-a"), aadA, []byte("new")); !errors.Is(err, ErrKeyRevoked) {
		t.Fatalf("expected ErrKeyRevoked on Encrypt for revoked tenant-a, got: %v", err)
	}
	// Tenant-b remains completely unaffected.
	if got, err := cipher.Decrypt(ctx, aadB, ctB); err != nil || string(got) != "secret-b" {
		t.Fatalf("tenant-b affected by tenant-a revocation: got=%q err=%v", got, err)
	}

	// Reopen from disk and verify wrapped DEK was permanently scrubbed.
	rawKeystore, err := os.ReadFile(ksPath)
	if err != nil {
		t.Fatalf("ReadFile keystore: %v", err)
	}
	if !bytes.Contains(rawKeystore, []byte(`"tenant-a"`)) {
		t.Fatalf("expected revoked tenant-a record in keystore.json")
	}
	// Verify tenant-a's record on disk no longer contains wrapped_dek while tenant-b still does.
	if got := bytes.Count(rawKeystore, []byte(`"wrapped_dek"`)); got != 1 {
		t.Fatalf("expected exactly 1 wrapped_dek on disk (tenant-b only), got %d:\n%s", got, rawKeystore)
	}
	idxA := bytes.Index(rawKeystore, []byte(`"tenant_id": "tenant-a"`))
	idxB := bytes.Index(rawKeystore, []byte(`"tenant_id": "tenant-b"`))
	if idxA < 0 || idxB < 0 || idxA >= idxB {
		t.Fatalf("expected tenant-a before tenant-b in keystore.json:\n%s", rawKeystore)
	}
	if bytes.Contains(rawKeystore[idxA:idxB], []byte(`"wrapped_dek"`)) {
		t.Fatalf("expected wrapped_dek to be omitted on disk for revoked tenant-a:\n%s", rawKeystore)
	}
	if !bytes.Contains(rawKeystore[idxB:], []byte(`"wrapped_dek"`)) {
		t.Fatalf("expected wrapped_dek to remain on disk for active tenant-b:\n%s", rawKeystore)
	}

	ks2, err := OpenKeyStore(ksPath, prov, "kek-1")
	if err != nil {
		t.Fatalf("reopen KeyStore: %v", err)
	}
	cipher2, err := NewEnvelopeCipher(ks2, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("reopen EnvelopeCipher: %v", err)
	}
	if _, err := cipher2.Decrypt(ctx, aadA, ctA); !errors.Is(err, ErrKeyRevoked) {
		t.Fatalf("expected ErrKeyRevoked after reopen, got: %v", err)
	}
}

func TestKeyStore_ReviewHardening(t *testing.T) {
	ctx := context.Background()

	// 1. Duplicate normalized KEK IDs rejected in StaticKeyProvider & MultiKeyProvider.
	k1 := mustRandomKey(t)
	k2 := mustRandomKey(t)
	if _, err := NewStaticKeyProvider(map[string][]byte{"kek-1": k1, " kek-1 ": k2}); err == nil {
		t.Fatalf("expected NewStaticKeyProvider to reject duplicate normalized KEK IDs")
	}
	p1, err := NewStaticKeyProvider(map[string][]byte{"kek-1": k1})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider: %v", err)
	}
	if _, err := NewMultiKeyProvider(map[string]KeyProvider{"kek-1": p1, " kek-1 ": p1}); err == nil {
		t.Fatalf("expected NewMultiKeyProvider to reject duplicate normalized KEK IDs")
	}

	// 2. RewrapAllDEKs validates destination KEK even when keystore has 0 DEKs.
	ksPath := filepath.Join(t.TempDir(), "keystore-empty.json")
	ks, err := OpenKeyStore(ksPath, p1, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore: %v", err)
	}
	if _, err := ks.RewrapAllDEKs(ctx, "kek-1", "kek-missing"); err == nil {
		t.Fatalf("expected RewrapAllDEKs to fail on unknown destination KEK even with 0 DEKs")
	}

	// 3. Stale keystore handle cannot resurrect a revoked DEK on disk.
	ksA, err := OpenKeyStore(ksPath, p1, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore A: %v", err)
	}
	cipherA, err := NewEnvelopeCipher(ksA, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher A: %v", err)
	}
	aad := []byte("tenant-x|tr|sp|input_text")
	ct, err := cipherA.Encrypt(WithTenantID(ctx, "tenant-x"), aad, []byte("secret-x"))
	if err != nil {
		t.Fatalf("Encrypt tenant-x: %v", err)
	}
	ksB, err := OpenKeyStore(ksPath, p1, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore B: %v", err)
	}
	if _, err := ksB.RevokeTenantDEK(ctx, "tenant-x"); err != nil {
		t.Fatalf("RevokeTenantDEK B: %v", err)
	}
	// Stale handle ksA creates a DEK for tenant-y and persists; must NOT resurrect tenant-x.
	if _, err := cipherA.Encrypt(WithTenantID(ctx, "tenant-y"), []byte("tenant-y|tr|sp|input_text"), []byte("secret-y")); err != nil {
		t.Fatalf("Encrypt tenant-y on stale handle: %v", err)
	}
	ksCheck, err := OpenKeyStore(ksPath, p1, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore check: %v", err)
	}
	cipherCheck, err := NewEnvelopeCipher(ksCheck, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher check: %v", err)
	}
	if _, err := cipherCheck.Decrypt(ctx, aad, ct); !errors.Is(err, ErrKeyRevoked) {
		t.Fatalf("expected tenant-x to remain revoked after stale handle persist, got: %v", err)
	}

	// 4. Two open handles preserve each other's live DEKs across restart AND
	// propagate revocations immediately to other open handles with warm caches.
	ksPath2 := filepath.Join(t.TempDir(), "keystore-multi-handle.json")
	hA, err := OpenKeyStore(ksPath2, p1, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore hA: %v", err)
	}
	hB, err := OpenKeyStore(ksPath2, p1, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore hB: %v", err)
	}
	cA, err := NewEnvelopeCipher(hA, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher cA: %v", err)
	}
	cB, err := NewEnvelopeCipher(hB, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher cB: %v", err)
	}
	aadLiveA := []byte("tenant-live-a|tr|sp|input_text")
	aadLiveB := []byte("tenant-live-b|tr|sp|input_text")
	ctLiveA, err := cA.Encrypt(WithTenantID(ctx, "tenant-live-a"), aadLiveA, []byte("live-secret-a"))
	if err != nil {
		t.Fatalf("cA Encrypt: %v", err)
	}
	// Warm cA's in-memory cache for tenant-live-a.
	if got, err := cA.Decrypt(ctx, aadLiveA, ctLiveA); err != nil || string(got) != "live-secret-a" {
		t.Fatalf("cA warm Decrypt: got=%q err=%v", got, err)
	}
	// Handle B creates a different live DEK; must NOT clobber tenant-live-a on disk.
	ctLiveB, err := cB.Encrypt(WithTenantID(ctx, "tenant-live-b"), aadLiveB, []byte("live-secret-b"))
	if err != nil {
		t.Fatalf("cB Encrypt: %v", err)
	}
	// Reopen from disk and verify BOTH live DEKs survived.
	hReopen, err := OpenKeyStore(ksPath2, p1, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore reopen: %v", err)
	}
	cReopen, err := NewEnvelopeCipher(hReopen, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher reopen: %v", err)
	}
	if got, err := cReopen.Decrypt(ctx, aadLiveA, ctLiveA); err != nil || string(got) != "live-secret-a" {
		t.Fatalf("reopen Decrypt tenant-live-a: got=%q err=%v", got, err)
	}
	if got, err := cReopen.Decrypt(ctx, aadLiveB, ctLiveB); err != nil || string(got) != "live-secret-b" {
		t.Fatalf("reopen Decrypt tenant-live-b: got=%q err=%v", got, err)
	}
	// Handle B revokes tenant-live-a -> Handle A (with warm cache) must immediately fail closed!
	if _, err := hB.RevokeTenantDEK(ctx, "tenant-live-a"); err != nil {
		t.Fatalf("hB RevokeTenantDEK: %v", err)
	}
	if _, err := cA.Decrypt(ctx, aadLiveA, ctLiveA); !errors.Is(err, ErrKeyRevoked) {
		t.Fatalf("expected cA warm cache to fail with ErrKeyRevoked after hB revoked tenant-live-a, got: %v", err)
	}
	if _, err := cA.Encrypt(WithTenantID(ctx, "tenant-live-a"), aadLiveA, []byte("blocked")); !errors.Is(err, ErrKeyRevoked) {
		t.Fatalf("expected cA Encrypt to fail with ErrKeyRevoked after hB revoked tenant-live-a, got: %v", err)
	}

	// 5. Cross-handle KEK rotation is preserved when another handle creates a new DEK.
	ksPath3 := filepath.Join(t.TempDir(), "keystore-cross-rewrap.json")
	kekV1 := mustRandomKey(t)
	kekV2 := mustRandomKey(t)
	pBoth, err := NewStaticKeyProvider(map[string][]byte{"kek-v1": kekV1, "kek-v2": kekV2})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider(both): %v", err)
	}
	rA, err := OpenKeyStore(ksPath3, pBoth, "kek-v1")
	if err != nil {
		t.Fatalf("OpenKeyStore rA: %v", err)
	}
	rC, err := NewEnvelopeCipher(rA, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher rC: %v", err)
	}
	aadRot := []byte("tenant-rot|tr|sp|input_text")
	ctRot, err := rC.Encrypt(WithTenantID(ctx, "tenant-rot"), aadRot, []byte("rotated-secret"))
	if err != nil {
		t.Fatalf("Encrypt tenant-rot: %v", err)
	}
	rB, err := OpenKeyStore(ksPath3, pBoth, "kek-v1")
	if err != nil {
		t.Fatalf("OpenKeyStore rB: %v", err)
	}
	if n, err := rB.RewrapAllDEKs(ctx, "kek-v1", "kek-v2"); err != nil || n != 1 {
		t.Fatalf("rB RewrapAllDEKs: n=%d err=%v", n, err)
	}
	// Handle rA creates an unrelated DEK; must NOT revert tenant-rot back to kek-v1.
	if _, err := rA.CreateDEK(ctx, "tenant-other"); err != nil {
		t.Fatalf("rA CreateDEK: %v", err)
	}
	pV2Only, err := NewStaticKeyProvider(map[string][]byte{"kek-v2": kekV2})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider(v2): %v", err)
	}
	rVerify, err := OpenKeyStore(ksPath3, pV2Only, "kek-v2")
	if err != nil {
		t.Fatalf("OpenKeyStore verify: %v", err)
	}
	cVerify, err := NewEnvelopeCipher(rVerify, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher verify: %v", err)
	}
	if got, err := cVerify.Decrypt(ctx, aadRot, ctRot); err != nil || string(got) != "rotated-secret" {
		t.Fatalf("Decrypt after cross-handle KEK rotation + CreateDEK: got=%q err=%v", got, err)
	}

	// 6. Cross-handle active DEK rotation is propagated to other handles and preserved on disk.
	rStale, err := OpenKeyStore(ksPath3, pBoth, "kek-v2")
	if err != nil {
		t.Fatalf("OpenKeyStore rStale: %v", err)
	}
	cStale, err := NewEnvelopeCipher(rStale, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher cStale: %v", err)
	}
	recNew, err := rB.CreateDEK(ctx, "tenant-rot")
	if err != nil {
		t.Fatalf("rB CreateDEK(tenant-rot): %v", err)
	}
	gotActive, err := rA.GetActiveDEK(ctx, "tenant-rot")
	if err != nil {
		t.Fatalf("rA GetActiveDEK(tenant-rot): %v", err)
	}
	if gotActive.KeyID != recNew.KeyID {
		t.Fatalf("rA active key_id = %s, want rotated %s", gotActive.KeyID, recNew.KeyID)
	}
	cipherActiveID, err := cStale.ActiveKeyID(ctx, "tenant-rot")
	if err != nil {
		t.Fatalf("cStale ActiveKeyID(tenant-rot): %v", err)
	}
	if cipherActiveID != recNew.KeyID {
		t.Fatalf("cStale ActiveKeyID = %s, want rotated %s", cipherActiveID, recNew.KeyID)
	}
}

func TestFileKeyProvider_FailClosedPermissions(t *testing.T) {
	dir := t.TempDir()
	keyBytes := mustRandomKey(t)

	// 0644 (world-readable) must be rejected.
	badPath644 := filepath.Join(dir, "kek_644.key")
	if err := os.WriteFile(badPath644, keyBytes, 0o644); err != nil {
		t.Fatalf("WriteFile 0644: %v", err)
	}
	if err := os.Chmod(badPath644, 0o644); err != nil {
		t.Fatalf("Chmod 0644: %v", err)
	}
	if _, err := NewFileKeyProvider(badPath644); err == nil {
		t.Fatalf("expected NewFileKeyProvider to reject 0644 keyfile")
	}

	// 0640 (group-readable) must be rejected.
	badPath640 := filepath.Join(dir, "kek_640.key")
	if err := os.WriteFile(badPath640, keyBytes, 0o640); err != nil {
		t.Fatalf("WriteFile 0640: %v", err)
	}
	if err := os.Chmod(badPath640, 0o640); err != nil {
		t.Fatalf("Chmod 0640: %v", err)
	}
	if _, err := NewFileKeyProvider(badPath640); err == nil {
		t.Fatalf("expected NewFileKeyProvider to reject 0640 keyfile")
	}

	// 0600 (owner-only) with raw, hex, and base64 encodings must succeed.
	cases := []struct {
		name string
		data []byte
	}{
		{name: "raw", data: keyBytes},
		{name: "hex", data: []byte(hex.EncodeToString(keyBytes) + "\n")},
		{name: "base64", data: []byte(base64.StdEncoding.EncodeToString(keyBytes) + "\n")},
	}
	ctx := context.Background()
	dek := mustRandomKey(t)
	for _, tc := range cases {
		p := filepath.Join(dir, "kek_"+tc.name+".key")
		if err := os.WriteFile(p, tc.data, 0o600); err != nil {
			t.Fatalf("WriteFile %s: %v", tc.name, err)
		}
		if err := os.Chmod(p, 0o600); err != nil {
			t.Fatalf("Chmod %s: %v", tc.name, err)
		}
		prov, err := NewFileKeyProvider(p)
		if err != nil {
			t.Fatalf("NewFileKeyProvider(%s): %v", tc.name, err)
		}
		wrapped, err := prov.WrapDEK(ctx, "kek-file", dek)
		if err != nil {
			t.Fatalf("WrapDEK(%s): %v", tc.name, err)
		}
		unwrapped, err := prov.UnwrapDEK(ctx, "kek-file", wrapped)
		if err != nil {
			t.Fatalf("UnwrapDEK(%s): %v", tc.name, err)
		}
		if !bytes.Equal(unwrapped, dek) {
			t.Fatalf("FileKeyProvider(%s) round-trip mismatch", tc.name)
		}
	}

	// Wrong length keyfile with 0600 must be rejected.
	shortPath := filepath.Join(dir, "kek_short.key")
	if err := os.WriteFile(shortPath, []byte("too-short"), 0o600); err != nil {
		t.Fatalf("WriteFile short: %v", err)
	}
	if _, err := NewFileKeyProvider(shortPath); err == nil {
		t.Fatalf("expected NewFileKeyProvider to reject short keyfile")
	}
}

func TestEnvKeyProvider_FailClosed(t *testing.T) {
	const envVar = "TREEDB_TEST_ENVELOPE_KEK"
	t.Setenv(envVar, "")
	if _, err := NewEnvKeyProvider(envVar); err == nil {
		t.Fatalf("expected error for unset env var")
	}

	t.Setenv(envVar, "not-a-valid-32-byte-key")
	if _, err := NewEnvKeyProvider(envVar); err == nil {
		t.Fatalf("expected error for invalid env key")
	}

	keyBytes := mustRandomKey(t)
	ctx := context.Background()
	dek := mustRandomKey(t)
	for name, val := range map[string]string{
		"hex":    hex.EncodeToString(keyBytes),
		"base64": base64.StdEncoding.EncodeToString(keyBytes),
	} {
		t.Setenv(envVar, val)
		prov, err := NewEnvKeyProvider(envVar)
		if err != nil {
			t.Fatalf("NewEnvKeyProvider(%s): %v", name, err)
		}
		wrapped, err := prov.WrapDEK(ctx, "kek-env", dek)
		if err != nil {
			t.Fatalf("WrapDEK(%s): %v", name, err)
		}
		unwrapped, err := prov.UnwrapDEK(ctx, "kek-env", wrapped)
		if err != nil {
			t.Fatalf("UnwrapDEK(%s): %v", name, err)
		}
		if !bytes.Equal(unwrapped, dek) {
			t.Fatalf("EnvKeyProvider(%s) round-trip mismatch", name)
		}
	}
}

func TestEnvelopeCipher_BoundedDEKCacheAndTTL(t *testing.T) {
	ctx := context.Background()
	prov, err := NewStaticKeyProvider(map[string][]byte{"kek-1": mustRandomKey(t)})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider: %v", err)
	}
	ks, err := OpenKeyStore(filepath.Join(t.TempDir(), "keystore.json"), prov, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore: %v", err)
	}

	var nowMu sync.Mutex
	curTime := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curTime
	}

	// 1. Small explicit cap (16) enforced across 32 tenants.
	cipher, err := NewEnvelopeCipher(ks, EnvelopeCipherOptions{
		MaxCachedDEKs: 16,
		CacheTTL:      5 * time.Minute,
		Now:           nowFn,
	})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher: %v", err)
	}
	for i := 0; i < 32; i++ {
		tid := fmt.Sprintf("tenant-%03d", i)
		aad := []byte(tid + "|tr|sp|input_text")
		ct, err := cipher.Encrypt(WithTenantID(ctx, tid), aad, []byte("hello"))
		if err != nil {
			t.Fatalf("Encrypt %s: %v", tid, err)
		}
		if _, err := cipher.Decrypt(ctx, aad, ct); err != nil {
			t.Fatalf("Decrypt %s: %v", tid, err)
		}
		if n := cipher.CachedDEKCount(); n > 16 {
			t.Fatalf("cache exceeded cap 16: got %d", n)
		}
	}

	// 2. TTL expiration: advance clock past 5m -> cached entries expire cleanly.
	nowMu.Lock()
	curTime = curTime.Add(6 * time.Minute)
	nowMu.Unlock()
	evicted := cipher.PruneExpired()
	if evicted == 0 {
		t.Fatalf("expected PruneExpired to evict expired entries")
	}
	if n := cipher.CachedDEKCount(); n != 0 {
		t.Fatalf("expected 0 cached DEKs after TTL expiry, got %d", n)
	}

	// 3. Default cap (512) enforced across 530 tenants.
	ksDefault, err := OpenKeyStore(filepath.Join(t.TempDir(), "keystore-512.json"), prov, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore default: %v", err)
	}
	cipherDefault, err := NewEnvelopeCipher(ksDefault, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher default: %v", err)
	}
	for i := 0; i < 530; i++ {
		tid := fmt.Sprintf("t-%04d", i)
		aad := []byte(tid + "|tr|sp|f")
		if _, err := cipherDefault.Encrypt(WithTenantID(ctx, tid), aad, []byte("x")); err != nil {
			t.Fatalf("Encrypt %s: %v", tid, err)
		}
		if n := cipherDefault.CachedDEKCount(); n > DefaultMaxCachedDEKs {
			t.Fatalf("default cache exceeded %d: got %d", DefaultMaxCachedDEKs, n)
		}
	}
}

func TestEnvelopeCipher_ConcurrentRace(t *testing.T) {
	ctx := context.Background()
	prov, err := NewStaticKeyProvider(map[string][]byte{"kek-1": mustRandomKey(t)})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider: %v", err)
	}
	ks, err := OpenKeyStore(filepath.Join(t.TempDir(), "keystore-race.json"), prov, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore: %v", err)
	}
	cipher, err := NewEnvelopeCipher(ks, EnvelopeCipherOptions{MaxCachedDEKs: 8})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher: %v", err)
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tid := fmt.Sprintf("tenant-%d", id%4)
			tCtx := WithTenantID(ctx, tid)
			pt := makePromptPayload(768)
			for i := 0; i < 25; i++ {
				aad := []byte(fmt.Sprintf("%s|tr-%d|sp-%d|input_text", tid, id, i))
				ct, err := cipher.Encrypt(tCtx, aad, pt)
				if err != nil {
					t.Errorf("Encrypt: %v", err)
					return
				}
				got, err := cipher.Decrypt(ctx, aad, ct)
				if err != nil {
					t.Errorf("Decrypt: %v", err)
					return
				}
				if !bytes.Equal(got, pt) {
					t.Errorf("round-trip mismatch")
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestKeyStore_RefreshIfStale_ConcurrentFirstPersistAndPostCommitDelete(t *testing.T) {
	ctx := context.Background()
	prov, err := NewStaticKeyProvider(map[string][]byte{"kek-1": mustRandomKey(t)})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider: %v", err)
	}

	// Part 1: Hammer the 0->1 first-persist TOCTOU window across 50 fresh empty
	// keystores with 16 goroutines released simultaneously via a barrier.
	for iter := 0; iter < 50; iter++ {
		ksPath := filepath.Join(t.TempDir(), fmt.Sprintf("keystore-first-persist-%d.json", iter))
		ks, err := OpenKeyStore(ksPath, prov, "kek-1")
		if err != nil {
			t.Fatalf("iter %d OpenKeyStore: %v", iter, err)
		}
		cipher, err := NewEnvelopeCipher(ks, EnvelopeCipherOptions{MaxCachedDEKs: 8})
		if err != nil {
			t.Fatalf("iter %d NewEnvelopeCipher: %v", iter, err)
		}

		startCh := make(chan struct{})
		var wg sync.WaitGroup
		for g := 0; g < 16; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-startCh
				tid := fmt.Sprintf("tenant-%d", id%4)
				tCtx := WithTenantID(ctx, tid)
				aad := []byte(fmt.Sprintf("%s|iter-%d|g-%d", tid, iter, id))
				pt := []byte(fmt.Sprintf("payload-%d-%d", iter, id))
				ct, err := cipher.Encrypt(tCtx, aad, pt)
				if err != nil {
					t.Errorf("iter %d g=%d Encrypt: %v", iter, id, err)
					return
				}
				got, err := cipher.Decrypt(ctx, aad, ct)
				if err != nil {
					t.Errorf("iter %d g=%d Decrypt: %v", iter, id, err)
					return
				}
				if !bytes.Equal(got, pt) {
					t.Errorf("iter %d g=%d round-trip mismatch", iter, id)
					return
				}
				rec, err := ks.GetOrCreateActiveDEK(ctx, tid)
				if err != nil {
					t.Errorf("iter %d g=%d GetOrCreateActiveDEK: %v", iter, id, err)
					return
				}
				if ks.IsKeyRevoked(rec.KeyID) {
					t.Errorf("iter %d g=%d active key %q unexpectedly reported revoked", iter, id, rec.KeyID)
				}
			}(g)
		}
		close(startCh)
		wg.Wait()
		if t.Failed() {
			return
		}
	}

	// Part 2: Fail-closed negative control — deleting a committed keystore on disk
	// MUST still fail closed on Encrypt, Decrypt, and IsKeyRevoked.
	ksPath := filepath.Join(t.TempDir(), "keystore-deleted-after-commit.json")
	ks, err := OpenKeyStore(ksPath, prov, "kek-1")
	if err != nil {
		t.Fatalf("OpenKeyStore(delete test): %v", err)
	}
	cipher, err := NewEnvelopeCipher(ks, EnvelopeCipherOptions{MaxCachedDEKs: 8})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher(delete test): %v", err)
	}
	tCtx := WithTenantID(ctx, "tenant-a")
	aad := []byte("tenant-a|tr-1|sp-1")
	ct, err := cipher.Encrypt(tCtx, aad, []byte("secret"))
	if err != nil {
		t.Fatalf("initial Encrypt: %v", err)
	}
	rec, err := ks.GetActiveDEK(ctx, "tenant-a")
	if err != nil {
		t.Fatalf("GetActiveDEK: %v", err)
	}
	if err := os.Remove(ksPath); err != nil {
		t.Fatalf("os.Remove(%s): %v", ksPath, err)
	}
	if _, err := cipher.Encrypt(tCtx, aad, []byte("after-delete")); err == nil {
		t.Fatalf("expected Encrypt to fail closed after keystore deletion, got nil")
	}
	if _, err := cipher.Decrypt(ctx, aad, ct); err == nil {
		t.Fatalf("expected Decrypt to fail closed after keystore deletion, got nil")
	}
	if !ks.IsKeyRevoked(rec.KeyID) {
		t.Fatalf("expected IsKeyRevoked(%q) to fail closed (true) after keystore deletion", rec.KeyID)
	}
}

func BenchmarkEnvelopeCipherEncryptDecrypt(b *testing.B) {
	ctx := context.Background()
	prov, err := NewStaticKeyProvider(map[string][]byte{"kek-1": mustRandomKey(b)})
	if err != nil {
		b.Fatalf("NewStaticKeyProvider: %v", err)
	}
	ks, err := OpenKeyStore(filepath.Join(b.TempDir(), "keystore-bench.json"), prov, "kek-1")
	if err != nil {
		b.Fatalf("OpenKeyStore: %v", err)
	}
	cipher, err := NewEnvelopeCipher(ks, EnvelopeCipherOptions{})
	if err != nil {
		b.Fatalf("NewEnvelopeCipher: %v", err)
	}

	tCtx := WithTenantID(ctx, "tenant-bench")
	aad := []byte("12:tenant-bench:10:tr-0000001:10:sp-0000001:input_text")

	for _, sz := range []struct {
		name  string
		bytes int
	}{
		{name: "4KiB", bytes: 4 << 10},
		{name: "64KiB", bytes: 64 << 10},
	} {
		pt := []byte(strings.Repeat("Analyze B+Tree leaf page split invariants, value-log pointer durability, and columnar zone-map pruning across shards. ", sz.bytes/118+1)[:sz.bytes])
		ct, err := cipher.Encrypt(tCtx, aad, pt)
		if err != nil {
			b.Fatalf("warmup Encrypt(%s): %v", sz.name, err)
		}

		b.Run("Encrypt_"+sz.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(pt)))
			b.ResetTimer()
			var lastLen int
			for i := 0; i < b.N; i++ {
				out, err := cipher.Encrypt(tCtx, aad, pt)
				if err != nil {
					b.Fatalf("Encrypt: %v", err)
				}
				lastLen = len(out)
			}
			b.StopTimer()
			b.ReportMetric(float64(lastLen)/float64(len(pt)), "ct_ratio")
		})

		b.Run("Decrypt_"+sz.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(pt)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, err := cipher.Decrypt(ctx, aad, ct)
				if err != nil {
					b.Fatalf("Decrypt: %v", err)
				}
				if len(out) != len(pt) {
					b.Fatalf("unexpected len %d", len(out))
				}
			}
		})
	}
}
