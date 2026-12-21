package releasepack

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"treedb.dev"
	backenddb "treedb.dev/engine/db"
	"treedb.dev/objstore"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func TestPrepareAndPackFragmentedReopenedStore(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbDir := filepath.Join(dataDir, "treedb")

	opts := treedb.OptionsForSemantic(treedb.ProfileNoWALFast, dbDir)
	const writes = 34
	want := make(map[string][]byte, writes)
	for i := 0; i < writes; i++ {
		key := fmt.Sprintf("witness-%02d", i)
		val := bytes.Repeat([]byte{byte('a' + (i % 26))}, 8<<10)
		want[key] = val

		db, err := treedb.Open(opts)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		if err := db.SetSync([]byte(key), val); err != nil {
			_ = db.Close()
			t.Fatalf("SetSync %d: %v", i, err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close %d: %v", i, err)
		}
	}

	const lockBefore = "borrowed-witness-lock\n"
	lockPath := filepath.Join(dbDir, "LOCK")
	if err := os.WriteFile(lockPath, []byte(lockBefore), 0o600); err != nil {
		t.Fatal(err)
	}
	inventory, err := objstore.CaptureSnapshotInventory(ctx, dbDir)
	if err != nil {
		t.Fatalf("CaptureSnapshotInventory: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "out")
	packOpts := PackOptions{
		DBDir:            dbDir,
		OutDir:           outDir,
		Repo:             "acme/witness",
		IndexedSHA:       "0123456789abcdef0123456789abcdef01234567",
		BuiltAt:          time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC),
		EmitRemoteLayout: true,
	}

	// Borrowed verify-only packing must fail closed on a fragmented store
	// without modifying the source DB or LOCK.
	if _, _, err := PrepareAndPackPhysicalStore(ctx, packOpts, &inventory); err == nil {
		t.Fatal("verify-only accepted fragmented borrowed source")
	} else if !strings.Contains(err.Error(), "requires consolidation") {
		t.Fatalf("unexpected verify-only error: %v", err)
	}
	if entries, err := os.ReadDir(outDir); err == nil && len(entries) != 0 {
		t.Fatalf("failed verify-only pack left outputs in outDir: %v", entries)
	}
	gotLock, err := os.ReadFile(lockPath)
	if err != nil || string(gotLock) != lockBefore {
		t.Fatalf("borrowed lock changed from %q to %q: %v", lockBefore, gotLock, err)
	}

	// Owned preparation must consolidate the fragmented store to bounded assets.
	first, prep, err := PrepareAndPackPhysicalStore(ctx, packOpts, nil)
	if err != nil {
		t.Fatalf("first PrepareAndPackPhysicalStore: %v", err)
	}
	if prep.Before.ValueFiles+prep.Before.LeafFiles <= verifyOnlySmallLayoutFiles {
		t.Fatalf("expected fragmented source before preparation, got %+v", prep.Before)
	}
	if !prep.Rewritten {
		t.Fatalf("expected first preparation to rewrite fragmented source, got %+v", prep)
	}
	if prep.After.ValueFiles != 1 || prep.After.LeafFiles != 1 {
		t.Fatalf("expected 1 value log and 1 leaf log after consolidation, got %+v", prep.After)
	}
	if len(first.Manifest.RemoteSegments) != 2 {
		t.Fatalf("expected 2 remote segment assets after consolidation, got %d (%+v)", len(first.Manifest.RemoteSegments), first.Manifest.RemoteSegments)
	}

	// Repeat publication must not rewrite again and must preserve exact hashes.
	secondOutDir := filepath.Join(t.TempDir(), "out-repeat")
	packOpts.OutDir = secondOutDir
	second, repeatPrep, err := PrepareAndPackPhysicalStore(ctx, packOpts, nil)
	if err != nil {
		t.Fatalf("second PrepareAndPackPhysicalStore: %v", err)
	}
	if repeatPrep.Rewritten {
		t.Fatalf("expected repeat preparation to skip rewrite, got %+v", repeatPrep)
	}
	if second.Manifest.ArchiveSHA256 != first.Manifest.ArchiveSHA256 {
		t.Fatalf("repeat archive SHA-256 changed: %s -> %s", first.Manifest.ArchiveSHA256, second.Manifest.ArchiveSHA256)
	}
	if second.Manifest.RemoteIndexArchiveSHA256 != first.Manifest.RemoteIndexArchiveSHA256 {
		t.Fatalf("repeat remote index archive SHA-256 changed: %s -> %s", first.Manifest.RemoteIndexArchiveSHA256, second.Manifest.RemoteIndexArchiveSHA256)
	}

	// Extract the second publication and verify all 34 keys remain readable.
	restoreDir := filepath.Join(t.TempDir(), "restored")
	extracted, err := ExtractVerified(ctx, ExtractOptions{
		ArchivePath:      second.ArchivePath,
		DestDir:          restoreDir,
		ExpectedManifest: &second.Manifest,
		ChecksumPath:     second.ChecksumPath,
	})
	if err != nil {
		t.Fatalf("ExtractVerified: %v", err)
	}
	if err := verifyRemoteLayoutArtifacts(ctx, secondOutDir, second.Manifest, DefaultMaxUnpackedBytes); err != nil {
		t.Fatalf("verifyRemoteLayoutArtifacts: %v", err)
	}
	restoredDBDir := extracted.DBDir
	if err := backenddb.RebindDurableRootSnapshotLayoutWithContextV1(ctx, restoredDBDir, ""); err != nil {
		t.Fatalf("RebindDurableRootSnapshotLayoutWithContextV1: %v", err)
	}
	ro, err := treedb.Open(treedb.Options{
		Dir:                    restoredDBDir,
		ReadOnly:               true,
		DisableBackgroundPrune: true,
	})
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	defer ro.Close()
	for k, wantVal := range want {
		gotVal, err := ro.Get([]byte(k))
		if err != nil {
			t.Fatalf("Get(%q): %v", k, err)
		}
		if !bytes.Equal(gotVal, wantVal) {
			t.Fatalf("Get(%q) mismatch: got len %d, want len %d", k, len(gotVal), len(wantVal))
		}
	}
}

func TestVerifyOnlyLayoutAllowsOnlySmallSparseLayouts(t *testing.T) {
	cases := []struct {
		name    string
		prep    backenddb.SnapshotPreparation
		wantErr bool
	}{
		{
			name: "no_rewrite_needed_many_files",
			prep: backenddb.SnapshotPreparation{
				Before:       backenddb.SnapshotLayout{ValueFiles: 5, LeafFiles: 5},
				NeedsRewrite: false,
			},
			wantErr: false,
		},
		{
			name: "sparse_4_files_allowed",
			prep: backenddb.SnapshotPreparation{
				Before:       backenddb.SnapshotLayout{ValueFiles: 1, LeafFiles: 3},
				NeedsRewrite: true,
			},
			wantErr: false,
		},
		{
			name: "sparse_5_files_rejected",
			prep: backenddb.SnapshotPreparation{
				Before:       backenddb.SnapshotLayout{ValueFiles: 1, LeafFiles: 4},
				NeedsRewrite: true,
			},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkVerifyOnlyLayout(tc.prep)
			if (err != nil) != tc.wantErr {
				t.Fatalf("checkVerifyOnlyLayout(%+v) err=%v, wantErr=%t", tc.prep, err, tc.wantErr)
			}
		})
	}
}

func TestPrepareAndPackRejectsChangedBorrowedMetadataCut(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	cfg := config.Config{
		DataDir:       dataDir,
		DisableGitHub: true,
		DisableWatch:  true,
	}
	st, err := store.OpenForSync(cfg)
	if err != nil {
		t.Fatalf("OpenForSync: %v", err)
	}
	doc := `{"path":"a.go","title":"a.go","heading":"A","body":"func Alpha() {}","chunk_parent":"a.go","meta":{"top_dir":".","sub_dir":".","ext":".go","lang":"go","updated_at":1700000000}}`
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte("a.go#0")}, [][]byte{[]byte(doc)}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	inventory, err := objstore.CaptureSnapshotInventory(ctx, cfg.DBDir())
	if err != nil {
		_ = st.Close()
		t.Fatalf("CaptureSnapshotInventory: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Mutate the borrowed metadata cut so verification fails before promotion.
	inventory.Files[0].SHA256 = strings.Repeat("0", 64)
	outDir := filepath.Join(t.TempDir(), "out")
	_, _, err = PrepareAndPackPhysicalStore(ctx, PackOptions{
		DBDir:      cfg.DBDir(),
		OutDir:     outDir,
		IndexedSHA: "abcdef0123456789abcdef0123456789abcdef01",
		BuiltAt:    time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC),
	}, &inventory)
	if err == nil || !strings.Contains(err.Error(), "borrowed snapshot changed") {
		t.Fatalf("expected borrowed snapshot mismatch before packing, got: %v", err)
	}
	if entries, err := os.ReadDir(outDir); err == nil && len(entries) != 0 {
		t.Fatalf("expected empty outDir on mismatch, got: %v", entries)
	}
}

func TestPrepareAndPackCommandWALUsesVerifyOnly(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	cfg := config.Config{
		DataDir:           dataDir,
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}
	st, err := store.OpenForSync(cfg)
	if err != nil {
		t.Fatalf("OpenForSync: %v", err)
	}
	doc := `{"path":"wal.go","title":"wal.go","heading":"WAL","body":"func CommandWALSymbol() {}","chunk_parent":"wal.go","meta":{"top_dir":".","sub_dir":".","ext":".go","lang":"go","updated_at":1700000000}}`
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte("wal.go#0")}, [][]byte{[]byte(doc)}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	spec := st.TextAnalyzerFor(st.RepoChunks)
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "out")
	res, prep, err := PrepareAndPackPhysicalStore(ctx, PackOptions{
		DataDir:                 dataDir,
		OutDir:                  outDir,
		IndexedSHA:              "fedcba9876543210fedcba9876543210fedcba98",
		TextAnalyzer:            string(spec.Analyzer),
		TextAnalyzerFingerprint: store.TextAnalyzerFingerprintFor(spec.Analyzer, spec.Options),
		EmitRemoteLayout:        true,
	}, nil)
	if err != nil {
		t.Fatalf("PrepareAndPackPhysicalStore(command_wal): %v", err)
	}
	if prep.Rewritten || prep.SkipReason != "verification only" {
		t.Fatalf("expected command WAL store to use verification-only preparation, got %+v", prep)
	}
	vres, err := VerifyPack(ctx, VerifyOptions{
		Dir:        outDir,
		SmokeQuery: "CommandWALSymbol",
	})
	if err != nil {
		t.Fatalf("VerifyPack: %v", err)
	}
	if vres.SmokeHits == 0 {
		t.Fatalf("expected smoke hits > 0 for %s", res.ArchivePath)
	}
}

func TestCloneBorrowedPhysicalStorePreservesSourceAndRebinds(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	cfg := config.Config{
		DataDir:       dataDir,
		DisableGitHub: true,
		DisableWatch:  true,
	}
	st, err := store.OpenForSync(cfg)
	if err != nil {
		t.Fatalf("OpenForSync: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	const lockContents = "source-lock-untouched\n"
	lockPath := filepath.Join(cfg.DBDir(), "LOCK")
	if err := os.WriteFile(lockPath, []byte(lockContents), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := objstore.CaptureSnapshotInventory(ctx, cfg.DBDir())
	if err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(t.TempDir(), "out")
	privateDir, cleanup, err := CloneBorrowedPhysicalStore(ctx, dataDir, outDir)
	if err != nil {
		t.Fatalf("CloneBorrowedPhysicalStore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(privateDir, "treedb", "index.db")); err != nil {
		cleanup()
		t.Fatalf("private copy missing index.db: %v", err)
	}
	cleanup()
	if _, err := os.Stat(privateDir); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not delete private copy %q: err=%v", privateDir, err)
	}

	gotLock, err := os.ReadFile(lockPath)
	if err != nil || string(gotLock) != lockContents {
		t.Fatalf("source LOCK modified: %q (%v)", gotLock, err)
	}
	after, err := objstore.CaptureSnapshotInventory(ctx, cfg.DBDir())
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("source files modified after clone: err=%v", err)
	}
}
