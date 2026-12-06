package main

import (
	"encoding/hex"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOTLPFlagsAndEnvPrecedence(t *testing.T) {
	// 1. Default off
	t.Setenv("TREEDB_OTLP_HTTP", "")
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if cf.otlpHTTP {
		t.Fatalf("expected otlpHTTP default false")
	}
	if cf.otlpQueueSize != 4096 {
		t.Fatalf("otlpQueueSize = %d, want 4096", cf.otlpQueueSize)
	}
	rawTTL, err := parseDurationWithDays(cf.tracesRawTTL)
	if err != nil || rawTTL != 14*24*time.Hour {
		t.Fatalf("tracesRawTTL = (%v, %v), want 14d", rawTTL, err)
	}
	metaTTL, err := parseDurationWithDays(cf.tracesMetaTTL)
	if err != nil || metaTTL != 90*24*time.Hour {
		t.Fatalf("tracesMetaTTL = (%v, %v), want 90d", metaTTL, err)
	}

	// 2. TREEDB_OTLP_HTTP=1 enables by default, CLI --otlp-http=false overrides env
	t.Setenv("TREEDB_OTLP_HTTP", "1")
	fs2 := flag.NewFlagSet("test2", flag.ContinueOnError)
	var cf2 commonFlags
	bindCommonFlags(fs2, &cf2)
	if err := fs2.Parse(nil); err != nil {
		t.Fatalf("parse2: %v", err)
	}
	if !cf2.otlpHTTP {
		t.Fatalf("expected TREEDB_OTLP_HTTP=1 to enable otlpHTTP")
	}

	fs3 := flag.NewFlagSet("test3", flag.ContinueOnError)
	var cf3 commonFlags
	bindCommonFlags(fs3, &cf3)
	if err := fs3.Parse([]string{"--otlp-http=false", "--otlp-queue-size=2048", "--traces-raw-ttl=7d", "--traces-meta-ttl=30d"}); err != nil {
		t.Fatalf("parse3: %v", err)
	}
	if cf3.otlpHTTP {
		t.Fatalf("expected --otlp-http=false to override TREEDB_OTLP_HTTP=1")
	}
	if cf3.otlpQueueSize != 2048 {
		t.Fatalf("otlpQueueSize = %d, want 2048", cf3.otlpQueueSize)
	}
	if d, err := parseDurationWithDays(cf3.tracesRawTTL); err != nil || d != 7*24*time.Hour {
		t.Fatalf("tracesRawTTL = (%v, %v), want 7d", d, err)
	}
	if d, err := parseDurationWithDays(cf3.tracesMetaTTL); err != nil || d != 30*24*time.Hour {
		t.Fatalf("tracesMetaTTL = (%v, %v), want 30d", d, err)
	}
}

func TestEncryptAtRestAndEngineRLSFlags(t *testing.T) {
	t.Setenv("TREEDB_ENCRYPT_AT_REST", "")
	t.Setenv("TREEDB_ENCRYPT_KEY_FILE", "")
	t.Setenv("TREEDB_ENCRYPT_KEY_ENV", "")
	t.Setenv("TREEDB_TRACES_ENGINE_RLS", "")

	// Default disabled returns nil keyring cleanly.
	ring, err := resolveEncryptionKeyRing(false, "", "")
	if err != nil || ring != nil {
		t.Fatalf("resolveEncryptionKeyRing(disabled) = (%v, %v), want (nil, nil)", ring, err)
	}

	// Fail closed when --encrypt-at-rest is enabled without key source.
	if _, err := resolveEncryptionKeyRing(true, "", ""); err == nil || !strings.Contains(err.Error(), "requires") {
		t.Fatalf("expected missing key source error, got %v", err)
	}

	// Fail closed when key source is set without --encrypt-at-rest.
	if _, err := resolveEncryptionKeyRing(false, "/tmp/k", ""); err == nil {
		t.Fatalf("expected error for keyfile without --encrypt-at-rest")
	}

	// Fail closed when both key sources are set.
	if _, err := resolveEncryptionKeyRing(true, "/tmp/k", "MY_KEY"); err == nil {
		t.Fatalf("expected error when both keyfile and keyenv are set")
	}

	// Valid 0600 keyfile loads cleanly.
	keyHex := hex.EncodeToString(make([]byte, 32))
	keyPath := filepath.Join(t.TempDir(), "tier3.key")
	if err := os.WriteFile(keyPath, []byte(keyHex+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	ring, err = resolveEncryptionKeyRing(true, keyPath, "")
	if err != nil || ring == nil {
		t.Fatalf("resolveEncryptionKeyRing(keyfile) = (%v, %v), want non-nil ring", ring, err)
	}

	// Valid env var loads cleanly.
	t.Setenv("TEST_TIER3_KEY", keyHex)
	ring, err = resolveEncryptionKeyRing(true, "", "TEST_TIER3_KEY")
	if err != nil || ring == nil {
		t.Fatalf("resolveEncryptionKeyRing(keyenv) = (%v, %v), want non-nil ring", ring, err)
	}

	// Flag & env binding for --traces-engine-rls and --encrypt-at-rest (daemon-only flags).
	t.Setenv("TREEDB_TRACES_ENGINE_RLS", "1")
	t.Setenv("TREEDB_ENCRYPT_AT_REST", "1")
	t.Setenv("TREEDB_ENCRYPT_KEY_FILE", keyPath)
	fs := flag.NewFlagSet("sec", flag.ContinueOnError)
	var sf tracesSecurityFlags
	bindTracesSecurityFlags(fs, &sf)
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !sf.tracesEngineRLS || !sf.encryptAtRest || sf.encryptKeyFile != keyPath {
		t.Fatalf("unexpected bound flags: rls=%v enc=%v file=%q", sf.tracesEngineRLS, sf.encryptAtRest, sf.encryptKeyFile)
	}
}
