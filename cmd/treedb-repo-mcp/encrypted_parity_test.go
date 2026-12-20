package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	treedb "treedb.dev"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
	"github.com/tree-db/treedb-repo-mcp/internal/dashboard"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

func TestEncryptedParity_DBCompactHygieneAndTraceStoreReopen(t *testing.T) {
	ctx := context.Background()

	type parityCase struct {
		name      string
		encrypted bool
		useEnv    bool
	}
	cases := []parityCase{
		{name: "plaintext", encrypted: false},
		{name: "encrypted_key_file", encrypted: true, useEnv: false},
		{name: "encrypted_key_env", encrypted: true, useEnv: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			tracesDir := filepath.Join(tmp, "traces-db")

			var (
				keyRing      treedb.EncryptionKeyRing
				compactFlags []string
				wrongKeyFile string
			)

			if tc.encrypted {
				rawKey := bytes.Repeat([]byte{0x5A}, 32)
				wrongKey := bytes.Repeat([]byte{0xA5}, 32)
				wrongKeyFile = filepath.Join(tmp, "wrong.key")
				if err := os.WriteFile(wrongKeyFile, wrongKey, 0o600); err != nil {
					t.Fatal(err)
				}

				if tc.useEnv {
					const envName = "TEST_PARITY_TIER3_KEY"
					t.Setenv(envName, hex.EncodeToString(rawKey))
					var err error
					keyRing, err = resolveEncryptionKeyRing(true, "", envName)
					if err != nil {
						t.Fatalf("resolveEncryptionKeyRing(env): %v", err)
					}
					compactFlags = []string{"--encrypt-at-rest", "--encrypt-key-env", envName}
				} else {
					keyPath := filepath.Join(tmp, "tier3.key")
					if err := os.WriteFile(keyPath, rawKey, 0o600); err != nil {
						t.Fatal(err)
					}
					var err error
					keyRing, err = resolveEncryptionKeyRing(true, keyPath, "")
					if err != nil {
						t.Fatalf("resolveEncryptionKeyRing(file): %v", err)
					}
					compactFlags = []string{"--encrypt-at-rest", "--encrypt-key-file", keyPath}
				}
			} else {
				// Decoy inherited env vars must never break plaintext `db compact`.
				t.Setenv("TREEDB_ENCRYPT_AT_REST", "1")
				t.Setenv("TREEDB_ENCRYPT_KEY_FILE", filepath.Join(tmp, "nonexistent.key"))
				t.Setenv("TREEDB_ENCRYPT_KEY_ENV", "NONEXISTENT_KEY_ENV")
			}

			ts, err := traces.OpenTraceStore(tracesDir, traces.TraceStoreOptions{
				EncryptionKeyRing: keyRing,
				EnableBM25:        false,
			})
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}

			baseNs := time.Now().UTC().UnixNano()
			const numSpans = 32
			wantSpans := make([]traces.SpanRecord, 0, numSpans)
			for i := 0; i < numSpans; i++ {
				wantSpans = append(wantSpans, traces.SpanRecord{
					TraceID:    fmt.Sprintf("parity-trace-%02d", i/4),
					SpanID:     fmt.Sprintf("parity-span-%04d", i),
					AgentID:    "parity-agent-" + tc.name,
					StartNs:    baseNs + int64(i)*int64(time.Millisecond),
					InputText:  fmt.Sprintf("input-%04d %s", i, strings.Repeat("alpha-beta-gamma ", 24)),
					OutputText: fmt.Sprintf("output-%04d %s", i, strings.Repeat("delta-epsilon-zeta ", 24)),
				})
			}
			if _, err := ts.WriteSpans(ctx, wantSpans); err != nil {
				_ = ts.Close()
				t.Fatalf("WriteSpans: %v", err)
			}

			// 1. InspectStorageHygieneSnapshot parity before offline compaction.
			snap := ts.InspectStorageHygiene(ctx)
			hygiene := telemetry.InspectStorageHygieneSnapshot(ctx, "traces-db", snap)
			if hygiene.TotalBytes <= 0 {
				_ = ts.Close()
				t.Fatalf("expected positive TotalBytes from InspectStorageHygieneSnapshot, got %+v", hygiene)
			}
			if len(hygiene.Errors) != 0 {
				_ = ts.Close()
				t.Fatalf("unexpected hygiene errors: %+v", hygiene.Errors)
			}
			if hygiene.BackgroundCompaction == nil || !hygiene.BackgroundCompaction.Enabled {
				_ = ts.Close()
				t.Fatalf("expected BackgroundCompaction.Enabled=true, got %+v", hygiene.BackgroundCompaction)
			}

			// 2. Online TraceStore CompactIfNeeded succeeds in both plaintext & encrypted modes.
			if _, err := ts.CompactIfNeeded(ctx); err != nil {
				_ = ts.Close()
				t.Fatalf("CompactIfNeeded: %v", err)
			}
			if err := ts.Close(); err != nil {
				t.Fatalf("Close before offline db compact: %v", err)
			}

			// 3. Offline `db compact` (compact-storage mode) succeeds with mode flags.
			var out, errBuf bytes.Buffer
			args := append([]string{"--db", tracesDir, "--json"}, compactFlags...)
			if err := execDBCompact(args, &out, &errBuf); err != nil {
				t.Fatalf("execDBCompact (%s): %v (stderr=%s)", tc.name, err, errBuf.String())
			}
			var sum dbCompactSummary
			if err := json.Unmarshal(out.Bytes(), &sum); err != nil {
				t.Fatalf("unmarshal compact summary: %v (raw=%s)", err, out.String())
			}
			if sum.Mode != "compact-storage" {
				t.Fatalf("compact mode=%q, want compact-storage", sum.Mode)
			}
			if actualAfter := dirSizeBytes(tracesDir); sum.After.TotalBytes <= 0 || sum.After.TotalBytes != actualAfter {
				t.Fatalf("after.total_bytes=%d, want actual=%d", sum.After.TotalBytes, actualAfter)
			}

			// 4. Offline `db compact --maintain` parity.
			out.Reset()
			errBuf.Reset()
			maintArgs := append([]string{"--db", tracesDir, "--maintain", "--json"}, compactFlags...)
			if err := execDBCompact(maintArgs, &out, &errBuf); err != nil {
				t.Fatalf("execDBCompact --maintain (%s): %v (stderr=%s)", tc.name, err, errBuf.String())
			}
			var maintSum dbCompactSummary
			if err := json.Unmarshal(out.Bytes(), &maintSum); err != nil {
				t.Fatalf("unmarshal maintain summary: %v (raw=%s)", err, out.String())
			}
			if maintSum.Mode != "maintain" {
				t.Fatalf("maintain mode=%q, want maintain", maintSum.Mode)
			}

			// 5. Encrypted DBs must fail closed on missing or wrong key.
			if tc.encrypted {
				out.Reset()
				errBuf.Reset()
				if err := execDBCompact([]string{"--db", tracesDir, "--json"}, &out, &errBuf); err == nil {
					t.Fatalf("expected encrypted db compact without --encrypt-at-rest to fail closed")
				}
				out.Reset()
				errBuf.Reset()
				if err := execDBCompact([]string{"--db", tracesDir, "--encrypt-at-rest", "--encrypt-key-file", wrongKeyFile, "--json"}, &out, &errBuf); err == nil {
					t.Fatalf("expected encrypted db compact with wrong key to fail closed")
				}
			}

			// 6. Reopen TraceStore and verify full span integrity + post-compact hygiene.
			reopened, err := traces.OpenTraceStore(tracesDir, traces.TraceStoreOptions{
				EncryptionKeyRing: keyRing,
				EnableBM25:        false,
			})
			if err != nil {
				t.Fatalf("reopen TraceStore after compaction: %v", err)
			}
			defer reopened.Close()

			listed, err := reopened.ListTraces(ctx, traces.ListTracesQuery{Limit: 100})
			if err != nil {
				t.Fatalf("ListTraces after reopen: %v", err)
			}
			if listed.TotalTraces != numSpans/4 {
				t.Fatalf("TotalTraces=%d, want %d", listed.TotalTraces, numSpans/4)
			}
			for _, want := range wantSpans {
				got, found, gErr := reopened.GetSpan(ctx, want.TraceID, want.SpanID)
				if gErr != nil || !found {
					t.Fatalf("GetSpan(%s, %s) found=%v err=%v", want.TraceID, want.SpanID, found, gErr)
				}
				if got.AgentID != want.AgentID || got.InputText != want.InputText || got.OutputText != want.OutputText {
					t.Fatalf("span mismatch after compact+reopen for %s/%s: got=%+v want=%+v", want.TraceID, want.SpanID, got, want)
				}
			}

			afterHygiene := telemetry.InspectStorageHygieneSnapshot(ctx, "traces-db", reopened.InspectStorageHygiene(ctx))
			if afterHygiene.TotalBytes <= 0 || len(afterHygiene.Errors) != 0 {
				t.Fatalf("unexpected post-reopen hygiene: %+v", afterHygiene)
			}
		})
	}
}

func TestEncryptedParity_MultiDaemonHealthWatchdogNonBlocking(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo-alpha")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package alpha\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	keyPath := filepath.Join(tmp, "traces.key")
	if err := os.WriteFile(keyPath, bytes.Repeat([]byte{0x33}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	keyRing, err := resolveEncryptionKeyRing(true, keyPath, "")
	if err != nil {
		t.Fatalf("resolveEncryptionKeyRing: %v", err)
	}

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:  "org/alpha",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		HTTPAddr:     "127.0.0.1:0",
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/alpha",
			Path:    repoDir,
			DataDir: filepath.Join(tmp, "data", "alpha-db"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, _, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}

	var currentHealth atomic.Pointer[telemetry.ProcessResourceHealth]
	currentHealth.Store(&telemetry.ProcessResourceHealth{
		Supported:      true,
		VMAMapCount:    512,
		VMAMaxMapCount: 65530,
		VMAMapRatio:    0.0078,
		OpenFDCount:    64,
		SoftFDLimit:    4096,
		OpenFDRatio:    0.0156,
	})
	restoreLimits := telemetry.SetProcessLimitsReader(func() telemetry.ProcessResourceHealth {
		return *currentHealth.Load()
	})
	defer restoreLimits()

	md, err := daemon.NewMultiWithRegistryOTLP(regPath, reg, resolved, "", httpAddr, daemon.Options{}, daemon.OTLPConfig{
		Enabled:                 true,
		Explicit:                true,
		TracesEncryptionKeyRing: keyRing,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistryOTLP: %v", err)
	}
	defer md.Close()

	serveCtx, cancelServe := context.WithCancel(context.Background())
	readyCh := make(chan struct{})
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- md.ServeWithReady(serveCtx, http.NotFoundHandler(), func() {
			close(readyCh)
		})
	}()
	defer func() {
		cancelServe()
		select {
		case <-serveErrCh:
		case <-time.After(5 * time.Second):
		}
	}()

	select {
	case <-readyCh:
	case err := <-serveErrCh:
		t.Fatalf("ServeWithReady failed early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for MultiDaemon HTTP listener")
	}

	addr := md.BoundHTTPAddr()
	if addr == "" {
		t.Fatalf("expected non-empty BoundHTTPAddr")
	}

	type healthResp struct {
		OK                      bool                            `json:"ok"`
		ProcessHealth           telemetry.ProcessResourceHealth `json:"process_health"`
		StorageWatchdog         daemon.StorageWatchdogSummary   `json:"storage_watchdog"`
		StorageWatchdogWarnings []telemetry.StorageWarning      `json:"storage_watchdog_warnings"`
	}
	fetchHealth := func() healthResp {
		t.Helper()
		resp, err := http.Get("http://" + addr + "/health")
		if err != nil {
			t.Fatalf("GET /health: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /health status=%d, want 200", resp.StatusCode)
		}
		var out healthResp
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode /health: %v", err)
		}
		return out
	}

	// 1. Before any fleet hygiene scan, /health is non-blocking (last_scan_at == "")
	//    and reports clean process health.
	h1 := fetchHealth()
	if !h1.OK || !h1.ProcessHealth.Supported || h1.ProcessHealth.VMAMapCount != 512 {
		t.Fatalf("unexpected initial /health: %+v", h1)
	}
	if h1.StorageWatchdog.LastScanAt != "" {
		t.Fatalf("expected /health not to trigger synchronous hygiene scan, got last_scan_at=%q", h1.StorageWatchdog.LastScanAt)
	}
	if h1.StorageWatchdog.WarningCount != 0 || len(h1.StorageWatchdogWarnings) != 0 {
		t.Fatalf("expected 0 warnings on healthy process, got %+v", h1)
	}

	// 2. Raise process VMA (critical) & FD (warning) pressure: /health surfaces
	//    them immediately without running CompactStoragePlan.
	currentHealth.Store(&telemetry.ProcessResourceHealth{
		Supported:      true,
		VMAMapCount:    40000,
		VMAMaxMapCount: 65530,
		VMAMapRatio:    0.6104,
		OpenFDCount:    700,
		SoftFDLimit:    1000,
		OpenFDRatio:    0.70,
	})
	h2 := fetchHealth()
	if h2.StorageWatchdog.LastScanAt != "" {
		t.Fatalf("expected /health to remain strictly non-blocking (no sync scan), got last_scan_at=%q", h2.StorageWatchdog.LastScanAt)
	}
	if h2.StorageWatchdog.WarningCount != 2 || h2.StorageWatchdog.CriticalCount != 1 {
		t.Fatalf("expected 2 warnings (1 critical) on /health, got %+v", h2.StorageWatchdog)
	}
	if len(h2.StorageWatchdogWarnings) != 2 {
		t.Fatalf("expected 2 storage_watchdog_warnings on /health, got %+v", h2.StorageWatchdogWarnings)
	}

	// 3. Explicit CollectFleetStorageHygiene scans encrypted traces-db + fleet,
	//    attaches ProcessHealth, and populates cached watchdog summary for /health.
	rep, err := md.CollectFleetStorageHygiene(context.Background())
	if err != nil {
		t.Fatalf("CollectFleetStorageHygiene: %v", err)
	}
	if rep.ProcessHealth == nil || rep.ProcessHealth.VMAMapCount != 40000 {
		t.Fatalf("expected ProcessHealth populated on StorageHygieneReport, got %+v", rep.ProcessHealth)
	}
	var sawTracesDB bool
	for _, db := range rep.Databases {
		if db.Target == "traces-db" {
			sawTracesDB = true
			if len(db.Errors) != 0 {
				t.Fatalf("unexpected errors scanning encrypted traces-db: %+v", db.Errors)
			}
		}
	}
	if !sawTracesDB {
		t.Fatalf("expected traces-db in fleet storage hygiene report: %+v", rep.Databases)
	}

	h3 := fetchHealth()
	if h3.StorageWatchdog.LastScanAt == "" {
		t.Fatalf("expected cached last_scan_at populated after CollectFleetStorageHygiene")
	}
}

func TestEncryptedParity_PartialFleetScanTimeoutEscalatesAndPreservesUnobserved(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo-alpha")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package alpha\nfunc Hello() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	noGH := true
	noWatch := true
	regPath := filepath.Join(tmp, "repos.toml")
	reg := config.RegistryConfig{
		DefaultRepo:  "org/alpha",
		ControlDBDir: filepath.Join(tmp, "control-db"),
		HTTPAddr:     "127.0.0.1:0",
		Defaults:     config.RepoSettings{DisableGitHub: &noGH, DisableWatch: &noWatch},
		Repos: []config.RepoEntry{{
			Name:    "org/alpha",
			Path:    repoDir,
			DataDir: filepath.Join(tmp, "data", "alpha-db"),
			Pinned:  true,
		}},
	}
	if err := config.SaveRegistry(regPath, reg); err != nil {
		t.Fatal(err)
	}
	resolved, _, httpAddr, err := config.ResolveRepoConfigs(reg, regPath)
	if err != nil {
		t.Fatal(err)
	}

	restoreLimits := telemetry.SetProcessLimitsReader(func() telemetry.ProcessResourceHealth {
		return telemetry.ProcessResourceHealth{
			Supported:      true,
			VMAMapCount:    500,
			VMAMaxMapCount: 65530,
			OpenFDCount:    50,
			SoftFDLimit:    4096,
		}
	})
	defer restoreLimits()

	md, err := daemon.NewMultiWithRegistry(regPath, reg, resolved, "", httpAddr, daemon.Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	serveCtx, cancelServe := context.WithCancel(context.Background())
	readyCh := make(chan struct{})
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- md.ServeWithReady(serveCtx, http.NotFoundHandler(), func() {
			close(readyCh)
		})
	}()
	defer func() {
		cancelServe()
		select {
		case <-serveErrCh:
		case <-time.After(5 * time.Second):
		}
	}()

	select {
	case <-readyCh:
	case err := <-serveErrCh:
		t.Fatalf("ServeWithReady failed early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for MultiDaemon HTTP listener")
	}

	addr := md.BoundHTTPAddr()
	type healthResp struct {
		StorageWatchdog         daemon.StorageWatchdogSummary `json:"storage_watchdog"`
		StorageWatchdogWarnings []telemetry.StorageWarning    `json:"storage_watchdog_warnings"`
	}
	fetchHealth := func() healthResp {
		t.Helper()
		resp, err := http.Get("http://" + addr + "/health")
		if err != nil {
			t.Fatalf("GET /health: %v", err)
		}
		defer resp.Body.Close()
		var out healthResp
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode /health: %v", err)
		}
		return out
	}

	// 1. Seed a target ("org/unobserved") with streak=2 and an orphaned_dir warning
	//    carrying a raw host path to verify /health redacts filesystem paths.
	secretBackupPath := filepath.Join(tmp, "unobserved-secret.bak")
	unobservedDB := telemetry.DBStorageHygiene{
		Target:     "org/unobserved",
		DatabaseID: "repo:org/unobserved",
		DBDir:      filepath.Join(tmp, "unobserved"),
		TotalBytes: 100 << 20,
		Errors:     []string{"compact_storage_plan: context deadline exceeded"},
		Warnings: []telemetry.StorageWarning{{
			Target:   "org/unobserved",
			Kind:     "orphaned_dir",
			Severity: "warning",
			Path:     secretBackupPath,
			Bytes:    4096,
			Message:  "org/unobserved: orphaned backup dir at " + secretBackupPath,
		}},
	}
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{unobservedDB}, true)
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{unobservedDB}, true)

	// 2. Simulate 3 consecutive partial fleet scans (timeout before reaching org/unobserved)
	//    where traces-db exhausts its per-DB plan budget each time.
	const tracesBytes int64 = 250 << 30
	failingTraces := telemetry.DBStorageHygiene{
		Target:     "traces-db",
		DatabaseID: "aux:traces-db",
		DBDir:      filepath.Join(tmp, "traces-db"),
		TotalBytes: tracesBytes,
		Errors:     []string{"compact_storage_plan: context deadline exceeded"},
		Warnings: []telemetry.StorageWarning{{
			Target:   "traces-db",
			Kind:     "compact_plan_error",
			Severity: "warning",
			Path:     filepath.Join(tmp, "traces-db"),
			Bytes:    tracesBytes,
			Message:  "traces-db: CompactStoragePlan timed out at " + filepath.Join(tmp, "traces-db"),
		}},
	}
	for cycle := 1; cycle <= telemetry.StorageWarnConsecutivePlanErrors; cycle++ {
		rep := md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{failingTraces}, false)
		if rep == nil {
			t.Fatalf("cycle %d: expected non-nil partial report", cycle)
		}
		h := fetchHealth()
		if h.StorageWatchdog.StalePlanStreaks["aux:traces-db"] != cycle {
			t.Fatalf("cycle %d: aux:traces-db streak = %d, want %d (streaks=%+v)", cycle, h.StorageWatchdog.StalePlanStreaks["aux:traces-db"], cycle, h.StorageWatchdog.StalePlanStreaks)
		}
		if h.StorageWatchdog.StalePlanStreaks["repo:org/unobserved"] != 2 {
			t.Fatalf("cycle %d: expected unobserved target streak preserved at 2, got %d", cycle, h.StorageWatchdog.StalePlanStreaks["repo:org/unobserved"])
		}
		var sawUnobservedOrphan, sawTracesStreak bool
		for _, w := range h.StorageWatchdogWarnings {
			// Verify unauthenticated /health NEVER leaks raw filesystem paths.
			if w.Path != "" || strings.Contains(w.Message, tmp) {
				t.Fatalf("cycle %d: /health leaked raw path in warning: %+v", cycle, w)
			}
			if w.Target == "org/unobserved" && w.Kind == "orphaned_dir" {
				sawUnobservedOrphan = true
			}
			if w.Target == "traces-db" && w.Kind == "stale_compaction_plan_streak" && w.Count == cycle && w.Bytes == tracesBytes {
				sawTracesStreak = true
			}
		}
		if !sawUnobservedOrphan {
			t.Fatalf("cycle %d: expected unobserved target orphaned_dir warning preserved on /health, got %+v", cycle, h.StorageWatchdogWarnings)
		}
		if cycle < telemetry.StorageWarnConsecutivePlanErrors && sawTracesStreak {
			t.Fatalf("cycle %d: unexpected premature stale_compaction_plan_streak", cycle)
		}
		if cycle == telemetry.StorageWarnConsecutivePlanErrors && !sawTracesStreak {
			t.Fatalf("cycle %d: expected stale_compaction_plan_streak for traces-db on /health after repeated partial timeouts, got %+v", cycle, h.StorageWatchdogWarnings)
		}
	}

	// 2b. Verify skipped plan (HasCompactPlan=false, no plan error) preserves streak.
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{{
		Target:         "traces-db",
		DatabaseID:     "aux:traces-db",
		DBDir:          filepath.Join(tmp, "traces-db"),
		TotalBytes:     tracesBytes,
		HasCompactPlan: false,
	}}, false)
	if hSkipped := fetchHealth(); hSkipped.StorageWatchdog.StalePlanStreaks["aux:traces-db"] != telemetry.StorageWarnConsecutivePlanErrors {
		t.Fatalf("expected skipped plan (HasCompactPlan=false) to preserve streak=%d, got %+v",
			telemetry.StorageWarnConsecutivePlanErrors, hSkipped.StorageWatchdog.StalePlanStreaks)
	}

	// 2c. Verify dashboard /api/schema-health?refresh=1 attaches process_health and
	//     cached plan-error streak warnings without mutating streaks.
	alphaStreakDB := telemetry.DBStorageHygiene{
		Target:     "org/alpha",
		DatabaseID: "repo:org/alpha",
		DBDir:      filepath.Join(tmp, "data", "alpha-db", "treedb"),
		TotalBytes: 64 << 20,
		Errors:     []string{"compact_storage_plan: context deadline exceeded"},
	}
	for i := 0; i < telemetry.StorageWarnConsecutivePlanErrors; i++ {
		md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{alphaStreakDB}, false)
	}
	dashHandler := dashboard.New(md)
	dashRec := httptest.NewRecorder()
	dashHandler.ServeHTTP(dashRec, httptest.NewRequest(http.MethodGet, "/api/schema-health?refresh=1", nil))
	if dashRec.Code != http.StatusOK {
		t.Fatalf("GET /api/schema-health?refresh=1 code=%d body=%s", dashRec.Code, dashRec.Body.String())
	}
	var sh telemetry.SchemaHealthReport
	if err := json.Unmarshal(dashRec.Body.Bytes(), &sh); err != nil {
		t.Fatalf("decode /api/schema-health: %v", err)
	}
	if sh.StorageHygiene == nil || sh.StorageHygiene.ProcessHealth == nil || !sh.StorageHygiene.ProcessHealth.Supported {
		t.Fatalf("expected dashboard StorageHygiene.ProcessHealth populated, got %+v", sh.StorageHygiene)
	}
	var sawDashStreak bool
	for _, w := range sh.StorageHygiene.Warnings {
		if w.Target == "org/alpha" && w.Kind == "stale_compaction_plan_streak" && w.Count == telemetry.StorageWarnConsecutivePlanErrors {
			sawDashStreak = true
		}
	}
	if !sawDashStreak {
		t.Fatalf("expected dashboard StorageHygiene to include cached stale_compaction_plan_streak for org/alpha, got %+v", sh.StorageHygiene.Warnings)
	}

	// 3. An already-canceled CollectFleetStorageHygiene returns an error without
	//    clobbering existing cached streaks or warnings.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := md.CollectFleetStorageHygiene(canceledCtx); err == nil {
		t.Fatalf("expected error from CollectFleetStorageHygiene on canceled ctx")
	}
	hAfterCancel := fetchHealth()
	if hAfterCancel.StorageWatchdog.StalePlanStreaks["aux:traces-db"] != telemetry.StorageWarnConsecutivePlanErrors ||
		hAfterCancel.StorageWatchdog.StalePlanStreaks["repo:org/unobserved"] != 2 {
		t.Fatalf("canceled fleet scan clobbered streaks: %+v", hAfterCancel.StorageWatchdog.StalePlanStreaks)
	}

	// 3b. Deduplicate orphan_dir warnings across repeated partial orphan_scan
	//     timeouts and preserve sealed_leaf_generations when HasLeafVlogCount=false.
	orphanPathB := filepath.Join(tmp, "unobserved-other.bak")
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{{
		Target:           "org/unobserved",
		DatabaseID:       "repo:org/unobserved",
		DBDir:            filepath.Join(tmp, "unobserved"),
		TotalBytes:       100 << 20,
		HasLeafVlogCount: true,
		Warnings: []telemetry.StorageWarning{
			{Target: "org/unobserved", Kind: "orphaned_dir", Severity: "warning", Path: secretBackupPath, Bytes: 4096},
			{Target: "org/unobserved", Kind: "orphaned_dir", Severity: "warning", Path: orphanPathB, Bytes: 2048},
		},
	}}, false)
	for i := 0; i < 2; i++ {
		md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{{
			Target:     "org/unobserved",
			DatabaseID: "repo:org/unobserved",
			DBDir:      filepath.Join(tmp, "unobserved"),
			TotalBytes: 100 << 20,
			Errors:     []string{"orphan_scan: context deadline exceeded"},
			Warnings: []telemetry.StorageWarning{
				{Target: "org/unobserved", Kind: "orphaned_dir", Severity: "warning", Path: secretBackupPath, Bytes: 4096},
			},
		}}, false)
	}
	hDedup := fetchHealth()
	orphanCount := 0
	for _, w := range hDedup.StorageWatchdogWarnings {
		if w.Target == "org/unobserved" && w.Kind == "orphaned_dir" {
			orphanCount++
		}
	}
	if orphanCount != 2 {
		t.Fatalf("expected deduplicated orphan_dir count=2 across repeated orphan_scan timeouts, got %d (%+v)", orphanCount, hDedup.StorageWatchdogWarnings)
	}

	// Seed critical sealed_leaf_generations (2 consecutive scans to confirm past
	// debounce) + compact_storage_debt + typed-storage debt warnings for
	// traces-db, then skip leaf scan and compaction plan (HasLeafVlogCount=false,
	// HasCompactPlan=false): all plan-derived and leaf alerts must remain visible
	// until fresh observations confirm recovery.
	tracesObs := []telemetry.DBStorageHygiene{{
		Target:             "traces-db",
		DatabaseID:         "aux:traces-db",
		DBDir:              filepath.Join(tmp, "traces-db"),
		TotalBytes:         tracesBytes,
		HasCompactPlan:     true,
		HasLeafVlogCount:   true,
		SealedLeafLogFiles: 85,
		Warnings: []telemetry.StorageWarning{
			{
				Target:   "traces-db",
				Kind:     "sealed_leaf_generations",
				Severity: "critical",
				Count:    85,
				Bytes:    90 << 30,
			},
			{
				Target:   "traces-db",
				Kind:     "compact_storage_debt",
				Severity: "warning",
				Bytes:    60 << 30,
				Ratio:    3.5,
			},
			{
				Target:   "traces-db",
				Kind:     "typed_storage_part_fragmentation",
				Severity: "warning",
				Path:     filepath.Join(tmp, "traces-db", "column_assets", "spans"),
				Count:    12,
			},
			{
				Target:   "traces-db",
				Kind:     "column_asset_rewrite_reclaimable",
				Severity: "warning",
				Path:     filepath.Join(tmp, "traces-db", "column_assets", "spans"),
				Count:    5,
				Bytes:    128 << 20,
			},
		},
	}}
	md.RecordWatchdogObservations(tracesObs, false)
	md.RecordWatchdogObservations(tracesObs, false)
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{{
		Target:           "traces-db",
		DatabaseID:       "aux:traces-db",
		DBDir:            filepath.Join(tmp, "traces-db"),
		TotalBytes:       tracesBytes,
		HasCompactPlan:   false,
		HasLeafVlogCount: false,
		Errors:           []string{"compact_storage_plan: context deadline exceeded"},
	}}, false)
	hPreserved := fetchHealth()
	var sawPreservedLeaf, sawPreservedDebt, sawPreservedPartFrag, sawPreservedRewrite bool
	for _, w := range hPreserved.StorageWatchdogWarnings {
		if w.Target != "traces-db" {
			continue
		}
		if w.Path != "" || strings.Contains(w.Message, tmp) {
			t.Fatalf("/health leaked raw path in preserved warning: %+v", w)
		}
		switch w.Kind {
		case "sealed_leaf_generations":
			if w.Severity == "critical" && w.Count == 85 {
				sawPreservedLeaf = true
			}
		case "compact_storage_debt":
			if w.Bytes == 60<<30 {
				sawPreservedDebt = true
			}
		case "typed_storage_part_fragmentation":
			if w.Count == 12 {
				sawPreservedPartFrag = true
			}
		case "column_asset_rewrite_reclaimable":
			if w.Count == 5 && w.Bytes == 128<<20 {
				sawPreservedRewrite = true
			}
		}
	}
	if !sawPreservedLeaf || !sawPreservedDebt || !sawPreservedPartFrag || !sawPreservedRewrite {
		t.Fatalf("expected preserved warnings when skipped (leaf=%v debt=%v partFrag=%v rewrite=%v), got %+v",
			sawPreservedLeaf, sawPreservedDebt, sawPreservedPartFrag, sawPreservedRewrite, hPreserved.StorageWatchdogWarnings)
	}

	// 3c. Publish independently completed leaf census even when dir_scan timed out
	//     without a compact_storage_plan error (confirmed across 2 scans).
	dirScanLeafObs := []telemetry.DBStorageHygiene{{
		Target:             "org/dirscan-timeout",
		DatabaseID:         "repo:org/dirscan-timeout",
		DBDir:              filepath.Join(tmp, "dirscan-timeout"),
		HasLeafVlogCount:   true,
		SealedLeafLogFiles: 92,
		Errors:             []string{"dir_scan: context deadline exceeded"},
		Warnings: []telemetry.StorageWarning{{
			Target:   "org/dirscan-timeout",
			Kind:     "sealed_leaf_generations",
			Severity: "critical",
			Count:    92,
		}},
	}}
	md.RecordWatchdogObservations(dirScanLeafObs, false)
	md.RecordWatchdogObservations(dirScanLeafObs, false)
	hDirScanLeaf := fetchHealth()
	var sawDirScanLeaf bool
	for _, w := range hDirScanLeaf.StorageWatchdogWarnings {
		if w.Target == "org/dirscan-timeout" && w.Kind == "sealed_leaf_generations" && w.Severity == "critical" && w.Count == 92 {
			sawDirScanLeaf = true
		}
	}
	if !sawDirScanLeaf {
		t.Fatalf("expected fresh leaf census alert published despite dir_scan error, got %+v", hDirScanLeaf.StorageWatchdogWarnings)
	}

	// 3d. Preserve live-store column GC warnings and single-cycle compact_plan_error
	//     across a filesystem-only / skipped scan (HasColumnAssetGC=false, HasCompactPlan=false),
	//     and clear them once a fresh completed scan confirms recovery.
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{{
		Target:           "org/gc-and-plan",
		DatabaseID:       "repo:org/gc-and-plan",
		DBDir:            filepath.Join(tmp, "gc-and-plan"),
		TotalBytes:       256 << 20,
		HasCompactPlan:   false,
		HasColumnAssetGC: true,
		HasLeafVlogCount: true,
		Errors:           []string{"compact_storage_plan: context deadline exceeded"},
		Warnings: []telemetry.StorageWarning{
			{Target: "org/gc-and-plan", Kind: "column_reachability_incomplete", Severity: "critical", Count: 2},
			{Target: "org/gc-and-plan", Kind: "column_asset_gc_reclaimable", Severity: "warning", Count: 4, Bytes: 96 << 20},
			{Target: "org/gc-and-plan", Kind: "compact_plan_error", Severity: "warning", Bytes: 256 << 20},
		},
	}}, false)
	// Subsequent filesystem-only scan (ActiveStore nil -> HasColumnAssetGC=false, HasCompactPlan=false).
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{{
		Target:           "org/gc-and-plan",
		DatabaseID:       "repo:org/gc-and-plan",
		DBDir:            filepath.Join(tmp, "gc-and-plan"),
		TotalBytes:       256 << 20,
		HasCompactPlan:   false,
		HasColumnAssetGC: false,
		HasLeafVlogCount: true,
	}}, false)
	hSkippedGC := fetchHealth()
	var sawGCReach, sawGCReclaim, sawPlanErr bool
	for _, w := range hSkippedGC.StorageWatchdogWarnings {
		if w.Target != "org/gc-and-plan" {
			continue
		}
		switch w.Kind {
		case "column_reachability_incomplete":
			sawGCReach = true
		case "column_asset_gc_reclaimable":
			sawGCReclaim = true
		case "compact_plan_error":
			sawPlanErr = true
		}
	}
	if !sawGCReach || !sawGCReclaim || !sawPlanErr {
		t.Fatalf("expected column GC and compact_plan_error preserved across skipped scan (reach=%v reclaim=%v planErr=%v), got %+v",
			sawGCReach, sawGCReclaim, sawPlanErr, hSkippedGC.StorageWatchdogWarnings)
	}
	// Clean completed scan confirms recovery and clears all three warnings.
	md.RecordWatchdogObservations([]telemetry.DBStorageHygiene{{
		Target:           "org/gc-and-plan",
		DatabaseID:       "repo:org/gc-and-plan",
		DBDir:            filepath.Join(tmp, "gc-and-plan"),
		TotalBytes:       256 << 20,
		HasCompactPlan:   true,
		HasColumnAssetGC: true,
		HasLeafVlogCount: true,
	}}, false)
	hRecoveredGC := fetchHealth()
	for _, w := range hRecoveredGC.StorageWatchdogWarnings {
		if w.Target == "org/gc-and-plan" {
			t.Fatalf("expected org/gc-and-plan warnings cleared after clean completed scan, got %+v", w)
		}
	}

	// 4. Stale overlapping scan sequence (seqA < seqB) must NOT overwrite newer
	//    clean scan results published under seqB.
	seqA := md.BeginWatchdogScan()
	seqB := md.BeginWatchdogScan()
	md.RecordWatchdogObservationsWithSeq([]telemetry.DBStorageHygiene{{
		Target:           "traces-db",
		DatabaseID:       "aux:traces-db",
		DBDir:            filepath.Join(tmp, "traces-db"),
		TotalBytes:       tracesBytes,
		HasCompactPlan:   true,
		HasColumnAssetGC: true,
		HasLeafVlogCount: true,
	}}, true, seqB)
	hClean := fetchHealth()
	if len(hClean.StorageWatchdog.StalePlanStreaks) != 0 || hClean.StorageWatchdog.WarningCount != 0 {
		t.Fatalf("expected streaks and warnings cleared after complete clean scan, got %+v", hClean.StorageWatchdog)
	}

	// Now publish the older seqA failure: it must be rejected so clean state stays intact.
	md.RecordWatchdogObservationsWithSeq([]telemetry.DBStorageHygiene{failingTraces}, false, seqA)
	hAfterStale := fetchHealth()
	if len(hAfterStale.StorageWatchdog.StalePlanStreaks) != 0 || hAfterStale.StorageWatchdog.WarningCount != 0 {
		t.Fatalf("stale overlapping scan seqA overwrote newer seqB state: %+v", hAfterStale.StorageWatchdog)
	}
}
