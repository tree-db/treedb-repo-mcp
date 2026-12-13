package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/crypto"
)

func randHexKEK(t *testing.T) (string, []byte) {
	t.Helper()
	b := make([]byte, crypto.KeySize)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return hex.EncodeToString(b), b
}

func TestKeyCmd_StatusRotateKEKAndShredTenant(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	ksPath := filepath.Join(tmp, "keystore.json")

	oldHex, oldRaw := randHexKEK(t)
	newHex, newRaw := randHexKEK(t)

	// Seed keystore with two tenants under kek-v1.
	provV1, err := crypto.NewStaticKeyProvider(map[string][]byte{"kek-v1": oldRaw})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider: %v", err)
	}
	ks, err := crypto.OpenKeyStore(ksPath, provV1, "kek-v1")
	if err != nil {
		t.Fatalf("OpenKeyStore: %v", err)
	}
	ec1, err := crypto.NewEnvelopeCipher(ks, crypto.EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher: %v", err)
	}
	aadAlpha := []byte("tenant-alpha:tr1:sp1:input_text")
	aadBeta := []byte("tenant-beta:tr2:sp2:input_text")
	ctAlpha, err := ec1.Encrypt(crypto.WithTenantID(ctx, "tenant-alpha"), aadAlpha, []byte("alpha-secret"))
	if err != nil {
		t.Fatalf("Encrypt alpha: %v", err)
	}
	ctBeta, err := ec1.Encrypt(crypto.WithTenantID(ctx, "tenant-beta"), aadBeta, []byte("beta-secret"))
	if err != nil {
		t.Fatalf("Encrypt beta: %v", err)
	}

	// 1. `key status --keystore <path> --json`
	var out bytes.Buffer
	if err := runKeyCommandTo(&out, []string{"status", "--keystore", ksPath, "--json"}); err != nil {
		t.Fatalf("key status: %v", err)
	}
	var st crypto.KeyStoreStatus
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatalf("unmarshal key status: %v\nraw=%s", err, out.String())
	}
	if st.DefaultKEKID != "kek-v1" || st.TotalDEKs != 2 || st.ActiveDEKs != 2 || st.RevokedDEKs != 0 {
		t.Fatalf("unexpected initial status: %+v", st)
	}

	// 2. `key rotate-kek` using env vars (kek-v1 -> kek-v2)
	t.Setenv("TEST_OLD_KEK", oldHex)
	t.Setenv("TEST_NEW_KEK", newHex)
	out.Reset()
	if err := runKeyCommandTo(&out, []string{
		"rotate-kek",
		"--keystore", ksPath,
		"--old-kek-id", "kek-v1",
		"--new-kek-id", "kek-v2",
		"--old-kek-env", "TEST_OLD_KEK",
		"--new-kek-env", "TEST_NEW_KEK",
		"--json",
	}); err != nil {
		t.Fatalf("key rotate-kek (env): %v", err)
	}
	if !strings.Contains(out.String(), `"rewrapped": 2`) && !strings.Contains(out.String(), `"rewrapped":2`) {
		t.Fatalf("expected rewrapped=2 in output: %s", out.String())
	}

	// Verify keystore now opens with ONLY kek-v2 and decrypts pre-rotation ciphertexts.
	provV2, err := crypto.NewStaticKeyProvider(map[string][]byte{"kek-v2": newRaw})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider(v2): %v", err)
	}
	ksV2, err := crypto.OpenKeyStore(ksPath, provV2, "kek-v2")
	if err != nil {
		t.Fatalf("OpenKeyStore(v2): %v", err)
	}
	ec2, err := crypto.NewEnvelopeCipher(ksV2, crypto.EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher(v2): %v", err)
	}
	if pt, err := ec2.Decrypt(ctx, aadAlpha, ctAlpha); err != nil || string(pt) != "alpha-secret" {
		t.Fatalf("decrypt alpha after env rotate: pt=%q err=%v", string(pt), err)
	}

	// 3. `key rotate-kek` using 0600 key files (kek-v2 -> kek-v3)
	v3Hex, v3Raw := randHexKEK(t)
	v2File := filepath.Join(tmp, "kek-v2.key")
	v3File := filepath.Join(tmp, "kek-v3.key")
	if err := os.WriteFile(v2File, []byte(newHex+"\n"), 0o600); err != nil {
		t.Fatalf("write v2 file: %v", err)
	}
	if err := os.WriteFile(v3File, []byte(v3Hex+"\n"), 0o600); err != nil {
		t.Fatalf("write v3 file: %v", err)
	}
	out.Reset()
	if err := runKeyCommandTo(&out, []string{
		"rotate-kek",
		"--keystore", ksPath,
		"--new-kek-id", "kek-v3",
		"--old-kek-file", v2File,
		"--new-kek-file", v3File,
	}); err != nil {
		t.Fatalf("key rotate-kek (file): %v", err)
	}

	// 4. `key shred-tenant` MUST fail closed without --confirm.
	out.Reset()
	if err := runKeyCommandTo(&out, []string{
		"shred-tenant",
		"--keystore", ksPath,
		"--tenant", "tenant-alpha",
	}); err == nil {
		t.Fatalf("expected shred-tenant without --confirm to fail closed")
	}

	// 5. `key shred-tenant --confirm` succeeds and permanently revokes tenant-alpha.
	out.Reset()
	if err := runKeyCommandTo(&out, []string{
		"shred-tenant",
		"--keystore", ksPath,
		"--tenant", "tenant-alpha",
		"--confirm",
		"--json",
	}); err != nil {
		t.Fatalf("key shred-tenant --confirm: %v", err)
	}

	// Reopen with kek-v3: tenant-alpha fails with ErrKeyRevoked, tenant-beta still decrypts.
	provV3, err := crypto.NewStaticKeyProvider(map[string][]byte{"kek-v3": v3Raw})
	if err != nil {
		t.Fatalf("NewStaticKeyProvider(v3): %v", err)
	}
	ksV3, err := crypto.OpenKeyStore(ksPath, provV3, "kek-v3")
	if err != nil {
		t.Fatalf("OpenKeyStore(v3): %v", err)
	}
	ec3, err := crypto.NewEnvelopeCipher(ksV3, crypto.EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher(v3): %v", err)
	}
	if _, err := ec3.Decrypt(ctx, aadAlpha, ctAlpha); !errors.Is(err, crypto.ErrKeyRevoked) {
		t.Fatalf("expected ErrKeyRevoked for shredded tenant-alpha, got %v", err)
	}
	if pt, err := ec3.Decrypt(ctx, aadBeta, ctBeta); err != nil || string(pt) != "beta-secret" {
		t.Fatalf("tenant-beta impacted by tenant-alpha shred: pt=%q err=%v", string(pt), err)
	}

	// Verify status reflects 1 active, 1 revoked, default_kek_id=kek-v3.
	out.Reset()
	if err := runKeyCommandTo(&out, []string{"status", "--keystore", ksPath, "--json"}); err != nil {
		t.Fatalf("key status after shred: %v", err)
	}
	var stAfter crypto.KeyStoreStatus
	if err := json.Unmarshal(out.Bytes(), &stAfter); err != nil {
		t.Fatalf("unmarshal status after shred: %v", err)
	}
	if stAfter.DefaultKEKID != "kek-v3" || stAfter.ActiveDEKs != 1 || stAfter.RevokedDEKs != 1 {
		t.Fatalf("unexpected post-shred status: %+v", stAfter)
	}
}
