package releasepack_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/compress/zstd"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/releasepack"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

func seedCommandWALDurableStore(t *testing.T, headSHA string) (config.Config, string) {
	t.Helper()
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	cfg := config.Config{
		DataDir:           dataDir,
		GitHubRepo:        "snissn/releasepack-fixture",
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileCommandWALDurable,
	}

	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open RW: %v", err)
	}

	docs := []struct {
		id  string
		raw string
	}{
		{
			id:  "pkg/solver.go#0",
			raw: `{"path":"pkg/solver.go","title":"solver.go","heading":"Solver","body":"package pkg\n\nfunc QuantumPhotonicSolver(n int) int {\n\treturn n * 7\n}\n","chunk_parent":"pkg/solver.go","meta":{"top_dir":"pkg","sub_dir":"pkg","ext":".go","lang":"go","updated_at":1700000001}}`,
		},
		{
			id:  "README.md#0",
			raw: `{"path":"README.md","title":"README.md","heading":"Overview","body":"# ReleasePack Fixture\n\nZero-rebuild physical TreeDB index packs stream with zstd.\n","chunk_parent":"README.md","meta":{"top_dir":".","sub_dir":".","ext":".md","lang":"markdown","updated_at":1700000002}}`,
		},
	}
	ids := make([][]byte, 0, len(docs))
	raws := make([][]byte, 0, len(docs))
	for _, d := range docs {
		ids = append(ids, []byte(d.id))
		raws = append(raws, []byte(d.raw))
	}
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, ids, raws); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion:  store.SchemaVersion,
		GitHubRepo:     cfg.GitHubRepo,
		HeadSHA:        headSHA,
		FilesIndexed:   2,
		ChunksIndexed:  2,
		SymbolsIndexed: 1,
		SyncedAt:       time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("PutSyncState: %v", err)
	}

	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close RW: %v", err)
	}

	// Plant extra ephemeral artifacts and a symlink to verify exclusion.
	dbDir := cfg.DBDir()
	if err := os.MkdirAll(filepath.Join(dbDir, "wal"), 0o755); err != nil {
		t.Fatalf("mkdir wal: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "wal", "000001.wal"), []byte("ephemeral-wal"), 0o644); err != nil {
		t.Fatalf("write dummy wal: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "LOCK"), []byte("lock"), 0o644); err != nil {
		t.Fatalf("write dummy LOCK: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "INIT.LOCK"), []byte("init-lock"), 0o644); err != nil {
		t.Fatalf("write dummy INIT.LOCK: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "stale.tmp"), []byte("tmp"), 0o644); err != nil {
		t.Fatalf("write stale.tmp: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "other.lock"), []byte("lock"), 0o644); err != nil {
		t.Fatalf("write other.lock: %v", err)
	}
	if err := os.Symlink(filepath.Join(dbDir, "index.db"), filepath.Join(dbDir, "index-link.db")); err != nil {
		t.Fatalf("plant symlink index-link.db: %v", err)
	}

	return cfg, dataDir
}

func listTarEntries(t *testing.T, archivePath string) []string {
	t.Helper()
	f, err := os.Open(archivePath)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		t.Fatalf("zstd.NewReader: %v", err)
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	var names []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		names = append(names, hdr.Name)
	}
	return names
}

func TestPackPhysicalStoreExcludesWALAndLocks(t *testing.T) {
	ctx := context.Background()
	const headSHA = "0123456789abcdef0123456789abcdef01234567"
	_, dataDir := seedCommandWALDurableStore(t, headSHA)
	outDir := filepath.Join(t.TempDir(), "out")
	fixedTime := time.Date(2026, 4, 2, 10, 30, 0, 0, time.UTC)

	res, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:              dataDir,
		OutDir:               outDir,
		SchemaVersion:        store.SchemaVersion,
		TreeDBRepoMCPVersion: "0.9.0-test",
		Repo:                 "snissn/releasepack-fixture",
		GitRef:               "refs/heads/main",
		Tag:                  "treedb-index-latest",
		IndexedSHA:           headSHA,
		BuiltAt:              fixedTime,
		FilesIndexed:         2,
		ChunksIndexed:        2,
		SymbolsIndexed:       1,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}

	wantArchive := "treedb-index-0123456789ab.tar.zst"
	if res.Manifest.ArchiveName != wantArchive {
		t.Fatalf("ArchiveName = %q, want %q", res.Manifest.ArchiveName, wantArchive)
	}
	if res.Manifest.FormatVersion != releasepack.FormatVersion {
		t.Fatalf("FormatVersion = %d, want %d", res.Manifest.FormatVersion, releasepack.FormatVersion)
	}
	if res.Manifest.PackKind != releasepack.PackKindPhysical {
		t.Fatalf("PackKind = %q, want %q", res.Manifest.PackKind, releasepack.PackKindPhysical)
	}
	if !res.Manifest.WALExcluded {
		t.Fatalf("WALExcluded = false, want true")
	}
	if res.Manifest.DurabilityProfile != config.DurabilityProfileCommandWALDurable {
		t.Fatalf("DurabilityProfile = %q, want %q", res.Manifest.DurabilityProfile, config.DurabilityProfileCommandWALDurable)
	}
	if !res.Manifest.IndexOuterLeavesInVLog {
		t.Fatalf("IndexOuterLeavesInVLog = false, want true")
	}
	if res.Manifest.ArchiveBytes <= 0 || res.Manifest.UnpackedBytes <= 0 {
		t.Fatalf("expected positive archive/unpacked bytes, got archive=%d unpacked=%d", res.Manifest.ArchiveBytes, res.Manifest.UnpackedBytes)
	}
	if len(res.Manifest.Files) == 0 {
		t.Fatalf("expected non-empty manifest files inventory")
	}

	// Verify archive file permissions are 0644 (not 0600 from CreateTemp).
	fi, err := os.Stat(res.ArchivePath)
	if err != nil {
		t.Fatalf("stat archive: %v", err)
	}
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("archive perm = %o, want 0644", fi.Mode().Perm())
	}

	entries := listTarEntries(t, res.ArchivePath)
	foundManifest := false
	foundIndexDB := false
	for _, name := range entries {
		if name == releasepack.ManifestFileName {
			foundManifest = true
		}
		if name == "treedb/index.db" {
			foundIndexDB = true
		}
		lower := strings.ToLower(name)
		if strings.Contains(name, "/wal/") || name == "treedb/wal" || name == "treedb/wal/" ||
			strings.HasSuffix(name, "/LOCK") || strings.HasSuffix(name, "/INIT.LOCK") ||
			strings.HasSuffix(lower, ".tmp") || strings.HasSuffix(lower, ".lock") ||
			strings.Contains(name, "index-link.db") {
			t.Fatalf("forbidden ephemeral/symlink entry found in archive: %q", name)
		}
	}
	if !foundManifest || !foundIndexDB {
		t.Fatalf("missing required archive entries: manifest=%v index.db=%v entries=%v", foundManifest, foundIndexDB, entries)
	}

	// Verify sidecar checksum file matches archive.
	if err := releasepack.VerifyChecksumFile(res.ChecksumPath, res.Manifest.ArchiveName, res.Manifest.ArchiveSHA256); err != nil {
		t.Fatalf("VerifyChecksumFile: %v", err)
	}

	// VerifyPack succeeds and executes a real read-only lexical search.
	vres, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{
		Dir:        outDir,
		SmokeQuery: "QuantumPhotonicSolver",
	})
	if err != nil {
		t.Fatalf("VerifyPack: %v", err)
	}
	if !vres.OK {
		t.Fatalf("VerifyPack OK=false")
	}
	if !vres.ChecksumVerified {
		t.Fatalf("expected ChecksumVerified=true")
	}
	if !vres.SyncStateFound || vres.SyncStateHeadSHA != headSHA {
		t.Fatalf("SyncStateFound=%v HeadSHA=%q, want true / %q", vres.SyncStateFound, vres.SyncStateHeadSHA, headSHA)
	}
	if vres.SmokeHits == 0 {
		t.Fatalf("expected smoke lexical search hits > 0, got 0")
	}
}

func TestPackDeterministicArchiveBytes(t *testing.T) {
	ctx := context.Background()
	const headSHA = "fedcba9876543210fedcba9876543210fedcba98"
	cfg, dataDir := seedCommandWALDurableStore(t, headSHA)

	t.Run("default_built_at_is_wall_clock_independent", func(t *testing.T) {
		pinnedMtime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
		if err := filepath.WalkDir(cfg.DBDir(), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
				return err
			}
			return os.Chtimes(p, pinnedMtime, pinnedMtime)
		}); err != nil {
			t.Fatalf("chtimes fixture files: %v", err)
		}

		out1 := filepath.Join(t.TempDir(), "out1")
		out2 := filepath.Join(t.TempDir(), "out2")
		baseOpts := releasepack.PackOptions{
			DataDir:              dataDir,
			SchemaVersion:        store.SchemaVersion,
			TreeDBRepoMCPVersion: "0.9.0-test",
			Repo:                 "snissn/releasepack-fixture",
			IndexedSHA:           headSHA,
		}
		opts1 := baseOpts
		opts1.OutDir = out1
		res1, err := releasepack.PackPhysicalStore(ctx, opts1)
		if err != nil {
			t.Fatalf("PackPhysicalStore 1: %v", err)
		}
		opts2 := baseOpts
		opts2.OutDir = out2
		res2, err := releasepack.PackPhysicalStore(ctx, opts2)
		if err != nil {
			t.Fatalf("PackPhysicalStore 2: %v", err)
		}

		if res1.Manifest.BuiltAt != "2025-01-02T03:04:05Z" || res2.Manifest.BuiltAt != "2025-01-02T03:04:05Z" {
			t.Fatalf("default BuiltAt = (%q, %q), want 2025-01-02T03:04:05Z", res1.Manifest.BuiltAt, res2.Manifest.BuiltAt)
		}
		b1, err := os.ReadFile(res1.ArchivePath)
		if err != nil {
			t.Fatalf("read archive 1: %v", err)
		}
		b2, err := os.ReadFile(res2.ArchivePath)
		if err != nil {
			t.Fatalf("read archive 2: %v", err)
		}
		if !bytes.Equal(b1, b2) {
			t.Fatalf("default BuiltAt archive bytes differed: sha1=%s vs sha2=%s", res1.Manifest.ArchiveSHA256, res2.Manifest.ArchiveSHA256)
		}
	})

	t.Run("explicit_built_at_is_deterministic", func(t *testing.T) {
		fixedTime := time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC)
		out1 := filepath.Join(t.TempDir(), "out1")
		out2 := filepath.Join(t.TempDir(), "out2")
		opts := releasepack.PackOptions{
			DataDir:              dataDir,
			SchemaVersion:        store.SchemaVersion,
			TreeDBRepoMCPVersion: "0.9.0-test",
			Repo:                 "snissn/releasepack-fixture",
			IndexedSHA:           headSHA,
			BuiltAt:              fixedTime,
		}
		opts1 := opts
		opts1.OutDir = out1
		res1, err := releasepack.PackPhysicalStore(ctx, opts1)
		if err != nil {
			t.Fatalf("PackPhysicalStore 1: %v", err)
		}
		opts2 := opts
		opts2.OutDir = out2
		res2, err := releasepack.PackPhysicalStore(ctx, opts2)
		if err != nil {
			t.Fatalf("PackPhysicalStore 2: %v", err)
		}
		b1, err := os.ReadFile(res1.ArchivePath)
		if err != nil {
			t.Fatalf("read archive 1: %v", err)
		}
		b2, err := os.ReadFile(res2.ArchivePath)
		if err != nil {
			t.Fatalf("read archive 2: %v", err)
		}
		if !bytes.Equal(b1, b2) || res1.Manifest.ArchiveSHA256 != res2.Manifest.ArchiveSHA256 {
			t.Fatalf("expected deterministic byte-for-byte archive output: sha1=%s (%d B) vs sha2=%s (%d B)",
				res1.Manifest.ArchiveSHA256, len(b1), res2.Manifest.ArchiveSHA256, len(b2))
		}
	})
}

func TestExtractedCommandWALDurablePackReopensReadWrite(t *testing.T) {
	ctx := context.Background()
	const headSHA = "11223344556677889900aabbccddeeff00112233"
	_, dataDir := seedCommandWALDurableStore(t, headSHA)
	outDir := filepath.Join(t.TempDir(), "out")

	packRes, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:    dataDir,
		OutDir:     outDir,
		Repo:       "snissn/releasepack-fixture",
		IndexedSHA: headSHA,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}

	extractDir := filepath.Join(t.TempDir(), "hydrated")
	_, err = releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
		ArchivePath:      packRes.ArchivePath,
		DestDir:          extractDir,
		ExpectedManifest: &packRes.Manifest,
		ChecksumPath:     packRes.ChecksumPath,
	})
	if err != nil {
		t.Fatalf("ExtractVerified: %v", err)
	}

	// Reopen the WAL-excluded command_wal_durable pack READ-WRITE, write an
	// incremental document, re-checkpoint via PreparePortableSnapshot, and close.
	rwCfg := config.Config{
		DataDir:       extractDir,
		GitHubRepo:    "snissn/releasepack-fixture",
		DisableGitHub: true,
		DisableWatch:  true,
	}
	rw, err := store.Open(rwCfg, false)
	if err != nil {
		t.Fatalf("store.Open RW on extracted WAL-excluded pack: %v", err)
	}
	incDoc := `{"path":"pkg/incremental.go","title":"incremental.go","heading":"Incremental","body":"package pkg\n\nfunc IncrementalHydrationProofToken() string { return \"ok\" }\n","chunk_parent":"pkg/incremental.go","meta":{"top_dir":"pkg","sub_dir":"pkg","ext":".go","lang":"go","updated_at":1700000100}}`
	if _, err := doccodec.InsertBatchJSON(rw.RepoChunks, [][]byte{[]byte("pkg/incremental.go#0")}, [][]byte{[]byte(incDoc)}); err != nil {
		_ = rw.Close()
		t.Fatalf("InsertBatchJSON incremental: %v", err)
	}
	if err := rw.PreparePortableSnapshot(ctx); err != nil {
		_ = rw.Close()
		t.Fatalf("PreparePortableSnapshot incremental: %v", err)
	}
	if err := rw.Close(); err != nil {
		t.Fatalf("Close RW: %v", err)
	}

	// Reopen read-only and verify BOTH the original packed document and the
	// newly written incremental document are searchable.
	ro, err := store.Open(rwCfg, true)
	if err != nil {
		t.Fatalf("store.Open RO after incremental RW update: %v", err)
	}
	defer ro.Close()

	eng := search.NewEngine(ro)
	for _, query := range []string{"QuantumPhotonicSolver", "IncrementalHydrationProofToken"} {
		resp, err := eng.SearchCode(ctx, search.CodeOptions{
			Query: query,
			Mode:  "lexical",
			TopK:  5,
		})
		if err != nil {
			t.Fatalf("SearchCode(%q): %v", query, err)
		}
		if len(resp.Hits) == 0 {
			t.Fatalf("expected hit for %q after RW reopen + incremental write, got 0", query)
		}
	}
}

func TestManifestRoundTripAndStrictDecode(t *testing.T) {
	orig := releasepack.Manifest{
		FormatVersion:          releasepack.FormatVersion,
		PackKind:               releasepack.PackKindPhysical,
		SchemaVersion:          store.SchemaVersion,
		TreeDBRepoMCPVersion:   "0.9.1",
		GoMapModuleVersion:     "v0.6.2-test",
		Repo:                   "snissn/treedb-repo-mcp",
		GitRef:                 "refs/heads/main",
		Tag:                    "treedb-index-latest",
		IndexedSHA:             "0123456789abcdef0123456789abcdef01234567",
		BuiltAt:                "2026-04-02T12:00:00Z",
		DurabilityProfile:      config.DurabilityProfileCommandWALDurable,
		WALExcluded:            true,
		IndexOuterLeavesInVLog: true,
		FilesIndexed:           42,
		ChunksIndexed:          120,
		SymbolsIndexed:         310,
		EmbedPreset:            "lexical",
		EmbedProvider:          "",
		EmbedModel:             "",
		EmbedDims:              0,
		EmbedFingerprint:       "",
		ArchiveName:            "treedb-index-0123456789ab.tar.zst",
		ArchiveSHA256:          strings.Repeat("a", 64),
		ArchiveBytes:           12345,
		UnpackedBytes:          67890,
		Files: []releasepack.FileEntry{
			{Path: "treedb/format.json", Bytes: 120, SHA256: strings.Repeat("b", 64)},
			{Path: "treedb/index.db", Bytes: 67770, SHA256: strings.Repeat("c", 64)},
		},
	}

	raw, err := releasepack.EncodeManifestJSON(orig)
	if err != nil {
		t.Fatalf("EncodeManifestJSON: %v", err)
	}

	// Verify stdlib encoding/json test oracle agrees with our encoded output.
	var oracle releasepack.Manifest
	if err := json.Unmarshal(raw, &oracle); err != nil {
		t.Fatalf("stdlib json.Unmarshal oracle: %v", err)
	}

	parsed, err := releasepack.ParseManifestJSON(raw)
	if err != nil {
		t.Fatalf("ParseManifestJSON: %v", err)
	}
	if parsed.FormatVersion != orig.FormatVersion ||
		parsed.PackKind != orig.PackKind ||
		parsed.Repo != orig.Repo ||
		parsed.IndexedSHA != orig.IndexedSHA ||
		parsed.WALExcluded != orig.WALExcluded ||
		parsed.IndexOuterLeavesInVLog != orig.IndexOuterLeavesInVLog ||
		parsed.ArchiveName != orig.ArchiveName ||
		parsed.ArchiveSHA256 != orig.ArchiveSHA256 ||
		parsed.ArchiveBytes != orig.ArchiveBytes ||
		parsed.UnpackedBytes != orig.UnpackedBytes ||
		len(parsed.Files) != len(orig.Files) ||
		parsed.Files[1] != orig.Files[1] {
		t.Fatalf("manifest round-trip mismatch:\ngot:  %+v\nwant: %+v", parsed, orig)
	}

	// Strict decode rejects malformed JSON and wrong types.
	badInputs := []string{
		``,
		`null`,
		`[]`,
		`{"format_version": 1,}`,
		`{"format_version": "one"}`,
		`{"files": "not-an-array"}`,
		`{"files": [123]}`,
		`{"format_version": 1} trailing`,
		`not json at all`,
	}
	for _, bad := range badInputs {
		if _, err := releasepack.ParseManifestJSON([]byte(bad)); err == nil {
			t.Fatalf("ParseManifestJSON(%q) succeeded, want error", bad)
		}
	}
}

func TestParseChecksumFilePreservesSpaces(t *testing.T) {
	sum := strings.Repeat("a", 64)
	name := "treedb index snapshot.tar.zst"
	line := releasepack.FormatChecksumLine(sum, name)
	gotSHA, gotName, err := releasepack.ParseChecksumFile([]byte(line))
	if err != nil {
		t.Fatalf("ParseChecksumFile(%q): %v", line, err)
	}
	if gotSHA != sum || gotName != name {
		t.Fatalf("got (%q, %q), want (%q, %q)", gotSHA, gotName, sum, name)
	}

	// Leading/trailing whitespace in archive name is still rejected.
	if _, _, err := releasepack.ParseChecksumFile([]byte(sum + "   leading.tar.zst\n")); err == nil {
		t.Fatalf("expected leading whitespace in checksum archive name to fail")
	}
}

func writeCustomZstdTar(t *testing.T, archivePath string, writeFn func(tw *tar.Writer) error) (string, int64) {
	t.Helper()
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("create custom archive: %v", err)
	}
	h := sha256.New()
	cw := &struct {
		io.Writer
	}{Writer: io.MultiWriter(f, h)}
	zw, err := zstd.NewWriter(cw, zstd.WithEncoderConcurrency(1))
	if err != nil {
		_ = f.Close()
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	tw := tar.NewWriter(zw)
	if err := writeFn(tw); err != nil {
		_ = tw.Close()
		_ = zw.Close()
		_ = f.Close()
		t.Fatalf("write custom tar: %v", err)
	}
	if err := tw.Close(); err != nil {
		_ = zw.Close()
		_ = f.Close()
		t.Fatalf("close tar: %v", err)
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		t.Fatalf("close zstd: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close file: %v", err)
	}
	fi, err := os.Stat(archivePath)
	if err != nil {
		t.Fatalf("stat custom archive: %v", err)
	}
	return hex.EncodeToString(h.Sum(nil)), fi.Size()
}

func TestVerifyPackRejectsTamperedArchiveAndTraversal(t *testing.T) {
	ctx := context.Background()
	const headSHA = "aabbccddeeff00112233445566778899aabbccdd"
	_, dataDir := seedCommandWALDurableStore(t, headSHA)
	baseOut := filepath.Join(t.TempDir(), "valid-out")

	packRes, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:    dataDir,
		OutDir:     baseOut,
		Repo:       "snissn/releasepack-fixture",
		IndexedSHA: headSHA,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}

	copyPackDir := func(t *testing.T) string {
		t.Helper()
		dst := t.TempDir()
		entries, err := os.ReadDir(baseOut)
		if err != nil {
			t.Fatalf("readdir baseOut: %v", err)
		}
		for _, e := range entries {
			b, err := os.ReadFile(filepath.Join(baseOut, e.Name()))
			if err != nil {
				t.Fatalf("read %s: %v", e.Name(), err)
			}
			if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o644); err != nil {
				t.Fatalf("write %s: %v", e.Name(), err)
			}
		}
		return dst
	}

	t.Run("tampered_archive_byte", func(t *testing.T) {
		dir := copyPackDir(t)
		archPath := filepath.Join(dir, packRes.Manifest.ArchiveName)
		b, err := os.ReadFile(archPath)
		if err != nil {
			t.Fatalf("read archive: %v", err)
		}
		b[len(b)/2] ^= 0xff
		if err := os.WriteFile(archPath, b, 0o644); err != nil {
			t.Fatalf("write tampered archive: %v", err)
		}
		_, err = releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: dir})
		if err == nil {
			t.Fatalf("VerifyPack accepted tampered archive byte")
		}
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "sha256") && !strings.Contains(msg, "read tar") && !strings.Contains(msg, "extract") && !strings.Contains(msg, "corrupt") && !strings.Contains(msg, "invalid") {
			t.Fatalf("unexpected error for tampered archive byte: %v", err)
		}
	})

	t.Run("mismatched_sha256_file", func(t *testing.T) {
		dir := copyPackDir(t)
		badLine := strings.Repeat("0", 64) + "  " + packRes.Manifest.ArchiveName + "\n"
		if err := os.WriteFile(filepath.Join(dir, releasepack.ChecksumFileName), []byte(badLine), 0o644); err != nil {
			t.Fatalf("write bad checksum: %v", err)
		}
		_, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: dir})
		if err == nil || !strings.Contains(err.Error(), "checksum sha256 mismatch") {
			t.Fatalf("VerifyPack err = %v, want checksum sha256 mismatch", err)
		}
	})

	t.Run("malicious_archive_name", func(t *testing.T) {
		for _, badName := range []string{"", "../evil.tar.zst", "sub/evil.tar.zst", `a\b.tar.zst`, "evil\x00.tar.zst", ".."} {
			if err := releasepack.ValidateArchiveBaseName(badName); err == nil {
				t.Fatalf("ValidateArchiveBaseName(%q) succeeded, want error", badName)
			}
		}
		dir := copyPackDir(t)
		m := packRes.Manifest
		m.ArchiveName = "../evil.tar.zst"
		raw, err := releasepack.EncodeManifestJSON(m)
		if err != nil {
			t.Fatalf("encode manifest: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, releasepack.ManifestFileName), raw, 0o644); err != nil {
			t.Fatalf("write manifest: %v", err)
		}
		_, err = releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: dir})
		if err == nil || !strings.Contains(err.Error(), "unsafe archive name") {
			t.Fatalf("VerifyPack err = %v, want unsafe archive name", err)
		}
	})

	t.Run("zip_slip_tar_entry", func(t *testing.T) {
		archPath := filepath.Join(t.TempDir(), "zipslip.tar.zst")
		sum, size := writeCustomZstdTar(t, archPath, func(tw *tar.Writer) error {
			payload := []byte("escape")
			if err := tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeReg,
				Name:     "../escape.txt",
				Size:     int64(len(payload)),
				Mode:     0o644,
			}); err != nil {
				return err
			}
			_, err := tw.Write(payload)
			return err
		})
		parent := t.TempDir()
		dest := filepath.Join(parent, "dest")
		_, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
			ArchivePath:    archPath,
			DestDir:        dest,
			ExpectedSHA256: sum,
			ExpectedBytes:  size,
		})
		if err == nil || !strings.Contains(err.Error(), "unsafe tar entry path") {
			t.Fatalf("ExtractVerified err = %v, want unsafe tar entry path", err)
		}
		if _, statErr := os.Lstat(filepath.Join(parent, "escape.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("escape.txt was created outside destination (statErr=%v)", statErr)
		}
		if _, statErr := os.Lstat(dest); !os.IsNotExist(statErr) {
			t.Fatalf("dest should not exist after failed extraction (statErr=%v)", statErr)
		}
	})

	t.Run("symlink_tar_entry", func(t *testing.T) {
		archPath := filepath.Join(t.TempDir(), "symlink.tar.zst")
		sum, size := writeCustomZstdTar(t, archPath, func(tw *tar.Writer) error {
			return tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeSymlink,
				Name:     "treedb/evil-link",
				Linkname: "/etc/passwd",
				Mode:     0o777,
			})
		})
		dest := filepath.Join(t.TempDir(), "dest")
		_, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
			ArchivePath:    archPath,
			DestDir:        dest,
			ExpectedSHA256: sum,
			ExpectedBytes:  size,
		})
		if err == nil || !strings.Contains(err.Error(), "forbidden link entry") {
			t.Fatalf("ExtractVerified err = %v, want forbidden link entry", err)
		}
		if _, statErr := os.Lstat(dest); !os.IsNotExist(statErr) {
			t.Fatalf("dest should not exist after symlink rejection")
		}
	})

	t.Run("hardlink_tar_entry", func(t *testing.T) {
		archPath := filepath.Join(t.TempDir(), "hardlink.tar.zst")
		sum, size := writeCustomZstdTar(t, archPath, func(tw *tar.Writer) error {
			return tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeLink,
				Name:     "treedb/evil-hardlink",
				Linkname: "treedb/index.db",
				Mode:     0o644,
			})
		})
		dest := filepath.Join(t.TempDir(), "dest")
		_, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
			ArchivePath:    archPath,
			DestDir:        dest,
			ExpectedSHA256: sum,
			ExpectedBytes:  size,
		})
		if err == nil || !strings.Contains(err.Error(), "forbidden link entry") {
			t.Fatalf("ExtractVerified err = %v, want forbidden link entry", err)
		}
		if _, statErr := os.Lstat(dest); !os.IsNotExist(statErr) {
			t.Fatalf("dest should not exist after hardlink rejection")
		}
	})

	t.Run("zip_bomb_exceeds_max_unpacked_bytes", func(t *testing.T) {
		archPath := filepath.Join(t.TempDir(), "bomb.tar.zst")
		payload := bytes.Repeat([]byte("A"), 256<<10) // 256 KiB compresses tiny
		sum, size := writeCustomZstdTar(t, archPath, func(tw *tar.Writer) error {
			if err := tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeReg,
				Name:     "treedb/index.db",
				Size:     int64(len(payload)),
				Mode:     0o644,
			}); err != nil {
				return err
			}
			_, err := tw.Write(payload)
			return err
		})
		dest := filepath.Join(t.TempDir(), "dest")
		_, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
			ArchivePath:      archPath,
			DestDir:          dest,
			ExpectedSHA256:   sum,
			ExpectedBytes:    size,
			MaxUnpackedBytes: 16 << 10, // 16 KiB limit
		})
		if err == nil || !strings.Contains(err.Error(), "exceeds max") {
			t.Fatalf("ExtractVerified err = %v, want exceeds max limit", err)
		}
		if _, statErr := os.Lstat(dest); !os.IsNotExist(statErr) {
			t.Fatalf("dest should not exist after zip-bomb rejection")
		}
	})

	t.Run("zstd_stream_spam_exceeds_decoded_limit", func(t *testing.T) {
		// Create a compressed zstd stream of >17 MiB of zero-filled tar blocks
		// with no file payloads to prove the bounded reader before tar.Reader
		// rejects unbounded decoded zstd streams.
		archPath := filepath.Join(t.TempDir(), "spam.tar.zst")
		f, err := os.Create(archPath)
		if err != nil {
			t.Fatalf("create spam archive: %v", err)
		}
		h := sha256.New()
		zw, err := zstd.NewWriter(io.MultiWriter(f, h), zstd.WithEncoderConcurrency(1))
		if err != nil {
			_ = f.Close()
			t.Fatalf("zstd.NewWriter: %v", err)
		}
		tw := tar.NewWriter(zw)
		// Emit ~18 MiB of tiny zero-byte directory headers so tar.Reader keeps
		// reading headers until the bounded zstd decoder cap (16 MiB + maxBytes) fires.
		for i := 0; i < 36000; i++ {
			if err := tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeDir,
				Name:     "treedb/",
				Mode:     0o755,
			}); err != nil {
				t.Fatalf("write spam header %d: %v", i, err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("close tar: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("close zstd: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close file: %v", err)
		}
		fi, err := os.Stat(archPath)
		if err != nil {
			t.Fatalf("stat spam archive: %v", err)
		}
		dest := filepath.Join(t.TempDir(), "dest")
		_, err = releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
			ArchivePath:      archPath,
			DestDir:          dest,
			ExpectedSHA256:   hex.EncodeToString(h.Sum(nil)),
			ExpectedBytes:    fi.Size(),
			MaxUnpackedBytes: 64 << 10, // 64 KiB payload limit -> decoded stream cap ~16 MiB
		})
		if err == nil || !strings.Contains(err.Error(), "decompressed stream exceeds max unpacked limit") {
			t.Fatalf("ExtractVerified err = %v, want decompressed stream exceeds max unpacked limit", err)
		}
		if _, statErr := os.Lstat(dest); !os.IsNotExist(statErr) {
			t.Fatalf("dest should not exist after zstd stream spam rejection")
		}
	})

	t.Run("zstd_trailing_compressed_payload_past_tar_eof_exceeds_decoded_limit", func(t *testing.T) {
		// Append a valid second zstd frame containing 18 MiB of zeros after a
		// valid physical pack archive so tar.Reader hits EOF before the trailer.
		origRaw, err := os.ReadFile(packRes.ArchivePath)
		if err != nil {
			t.Fatalf("read original archive: %v", err)
		}
		archPath := filepath.Join(t.TempDir(), "trailing-bomb.tar.zst")
		f, err := os.Create(archPath)
		if err != nil {
			t.Fatalf("create archive: %v", err)
		}
		h := sha256.New()
		mw := io.MultiWriter(f, h)
		if _, err := mw.Write(origRaw); err != nil {
			t.Fatalf("write original frame: %v", err)
		}
		zw, err := zstd.NewWriter(mw, zstd.WithEncoderConcurrency(1))
		if err != nil {
			t.Fatalf("zstd.NewWriter trailer: %v", err)
		}
		zeros := make([]byte, 1<<20)
		for i := 0; i < 18; i++ {
			if _, err := zw.Write(zeros); err != nil {
				t.Fatalf("write trailer chunk %d: %v", i, err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("close trailer zstd: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("close archive: %v", err)
		}
		fi, err := os.Stat(archPath)
		if err != nil {
			t.Fatalf("stat archive: %v", err)
		}
		dest := filepath.Join(t.TempDir(), "dest")
		_, err = releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
			ArchivePath:      archPath,
			DestDir:          dest,
			ExpectedSHA256:   hex.EncodeToString(h.Sum(nil)),
			ExpectedBytes:    fi.Size(),
			MaxUnpackedBytes: packRes.Manifest.UnpackedBytes + (64 << 10),
		})
		if err == nil || !strings.Contains(err.Error(), "decompressed stream exceeds max unpacked limit") {
			t.Fatalf("ExtractVerified err = %v, want decompressed stream exceeds max unpacked limit", err)
		}
		if _, statErr := os.Lstat(dest); !os.IsNotExist(statErr) {
			t.Fatalf("dest should not exist after trailing zstd bomb rejection")
		}
	})

	t.Run("outer_manifest_parity_mismatch", func(t *testing.T) {
		dir := copyPackDir(t)
		m := packRes.Manifest
		m.Repo = "evil/spoofed-repo"
		raw, err := releasepack.EncodeManifestJSON(m)
		if err != nil {
			t.Fatalf("encode manifest: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, releasepack.ManifestFileName), raw, 0o644); err != nil {
			t.Fatalf("write spoofed outer manifest: %v", err)
		}
		_, err = releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: dir})
		if err == nil || !strings.Contains(err.Error(), "manifest repo mismatch") {
			t.Fatalf("VerifyPack err = %v, want manifest repo mismatch", err)
		}
	})

	t.Run("forbidden_wal_entry_in_archive", func(t *testing.T) {
		archPath := filepath.Join(t.TempDir(), "wal-sneak.tar.zst")
		payload := []byte("wal-bytes")
		sum, size := writeCustomZstdTar(t, archPath, func(tw *tar.Writer) error {
			if err := tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeReg,
				Name:     "treedb/wal/000001.wal",
				Size:     int64(len(payload)),
				Mode:     0o644,
			}); err != nil {
				return err
			}
			_, err := tw.Write(payload)
			return err
		})
		dest := filepath.Join(t.TempDir(), "dest")
		_, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
			ArchivePath:    archPath,
			DestDir:        dest,
			ExpectedSHA256: sum,
			ExpectedBytes:  size,
		})
		if err == nil || !strings.Contains(err.Error(), "forbidden ephemeral entry") {
			t.Fatalf("ExtractVerified err = %v, want forbidden ephemeral entry", err)
		}
		if _, statErr := os.Lstat(dest); !os.IsNotExist(statErr) {
			t.Fatalf("dest should not exist after forbidden WAL entry rejection")
		}
	})
}

func TestExtractVerifiedRejectsSymlinkAndNonEmptyDestDir(t *testing.T) {
	ctx := context.Background()
	const headSHA = "223344556677889900aabbccddeeff0011223344"
	_, dataDir := seedCommandWALDurableStore(t, headSHA)
	outDir := filepath.Join(t.TempDir(), "out")

	packRes, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:    dataDir,
		OutDir:     outDir,
		Repo:       "snissn/releasepack-fixture",
		IndexedSHA: headSHA,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}

	t.Run("preexisting_symlink_treedb_inside_dest_fails_closed", func(t *testing.T) {
		outside := t.TempDir()
		dest := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(dest, "treedb")); err != nil {
			t.Fatalf("symlink treedb -> outside: %v", err)
		}
		_, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
			ArchivePath:      packRes.ArchivePath,
			DestDir:          dest,
			ExpectedManifest: &packRes.Manifest,
			ChecksumPath:     packRes.ChecksumPath,
		})
		if err == nil || !strings.Contains(err.Error(), "is not empty") {
			t.Fatalf("ExtractVerified err = %v, want destination is not empty", err)
		}
		entries, err := os.ReadDir(outside)
		if err != nil {
			t.Fatalf("readdir outside: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("writes leaked outside DestDir via symlink: %v", entries)
		}
	})

	t.Run("dest_dir_itself_is_symlink_fails_closed", func(t *testing.T) {
		outside := t.TempDir()
		linkDest := filepath.Join(t.TempDir(), "link-dest")
		if err := os.Symlink(outside, linkDest); err != nil {
			t.Fatalf("symlink linkDest -> outside: %v", err)
		}
		_, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
			ArchivePath:      packRes.ArchivePath,
			DestDir:          linkDest,
			ExpectedManifest: &packRes.Manifest,
			ChecksumPath:     packRes.ChecksumPath,
		})
		if err == nil || !strings.Contains(err.Error(), "must not be a symlink") {
			t.Fatalf("ExtractVerified err = %v, want must not be a symlink", err)
		}
		entries, err := os.ReadDir(outside)
		if err != nil {
			t.Fatalf("readdir outside: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("writes leaked into symlink target: %v", entries)
		}
	})

	t.Run("non_empty_dest_dir_fails_closed_untouched", func(t *testing.T) {
		dest := t.TempDir()
		sentinel := filepath.Join(dest, "keep.txt")
		if err := os.WriteFile(sentinel, []byte("precious"), 0o644); err != nil {
			t.Fatalf("write sentinel: %v", err)
		}
		_, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
			ArchivePath:      packRes.ArchivePath,
			DestDir:          dest,
			ExpectedManifest: &packRes.Manifest,
			ChecksumPath:     packRes.ChecksumPath,
		})
		if err == nil || !strings.Contains(err.Error(), "is not empty") {
			t.Fatalf("ExtractVerified err = %v, want destination is not empty", err)
		}
		got, err := os.ReadFile(sentinel)
		if err != nil || string(got) != "precious" {
			t.Fatalf("existing file modified: got %q err=%v", string(got), err)
		}
	})

	t.Run("sha256_mismatch_leaves_dest_completely_clean", func(t *testing.T) {
		dest := t.TempDir() // pre-existing empty dir
		_, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
			ArchivePath:    packRes.ArchivePath,
			DestDir:        dest,
			ExpectedSHA256: strings.Repeat("0", 64),
		})
		if err == nil || !strings.Contains(err.Error(), "archive sha256 mismatch") {
			t.Fatalf("ExtractVerified err = %v, want archive sha256 mismatch", err)
		}
		entries, err := os.ReadDir(dest)
		if err != nil {
			t.Fatalf("readdir dest: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected empty dest after sha256 mismatch, got entries: %v", entries)
		}
	})

	t.Run("preexisting_empty_dest_dir_succeeds", func(t *testing.T) {
		dest := t.TempDir()
		res, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
			ArchivePath:      packRes.ArchivePath,
			DestDir:          dest,
			ExpectedManifest: &packRes.Manifest,
			ChecksumPath:     packRes.ChecksumPath,
		})
		if err != nil {
			t.Fatalf("ExtractVerified into empty existing dir: %v", err)
		}
		if res.ExtractedFiles == 0 {
			t.Fatalf("expected ExtractedFiles > 0")
		}
	})
}

func TestExtractVerifiedMaxInt64LimitAndConflictingExpectations(t *testing.T) {
	ctx := context.Background()
	const headSHA = "3344556677889900aabbccddeeff001122334455"
	_, dataDir := seedCommandWALDurableStore(t, headSHA)
	outDir := filepath.Join(t.TempDir(), "out")

	packRes, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:    dataDir,
		OutDir:     outDir,
		Repo:       "snissn/releasepack-fixture",
		IndexedSHA: headSHA,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}

	// MaxUnpackedBytes == math.MaxInt64 must not overflow int64.
	dest := filepath.Join(t.TempDir(), "maxint64")
	if _, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
		ArchivePath:      packRes.ArchivePath,
		DestDir:          dest,
		ExpectedManifest: &packRes.Manifest,
		ChecksumPath:     packRes.ChecksumPath,
		MaxUnpackedBytes: math.MaxInt64,
	}); err != nil {
		t.Fatalf("ExtractVerified with MaxUnpackedBytes=math.MaxInt64 failed: %v", err)
	}

	// Conflicting ExpectedSHA256 vs ExpectedManifest fails closed.
	if _, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
		ArchivePath:      packRes.ArchivePath,
		DestDir:          filepath.Join(t.TempDir(), "conflict-sha"),
		ExpectedManifest: &packRes.Manifest,
		ExpectedSHA256:   strings.Repeat("f", 64),
	}); err == nil || !strings.Contains(err.Error(), "conflicting expected sha256") {
		t.Fatalf("expected conflicting expected sha256 error, got: %v", err)
	}

	// Conflicting ExpectedBytes vs ExpectedManifest fails closed.
	if _, err := releasepack.ExtractVerified(ctx, releasepack.ExtractOptions{
		ArchivePath:      packRes.ArchivePath,
		DestDir:          filepath.Join(t.TempDir(), "conflict-bytes"),
		ExpectedManifest: &packRes.Manifest,
		ExpectedBytes:    packRes.Manifest.ArchiveBytes + 1,
	}); err == nil || !strings.Contains(err.Error(), "conflicting expected bytes") {
		t.Fatalf("expected conflicting expected bytes error, got: %v", err)
	}
}

func TestVerifyPackExplicitSmokeQueryRequiresHits(t *testing.T) {
	ctx := context.Background()
	const headSHA = "44556677889900aabbccddeeff00112233445566"
	_, dataDir := seedCommandWALDurableStore(t, headSHA)
	outDir := filepath.Join(t.TempDir(), "out")

	if _, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:    dataDir,
		OutDir:     outDir,
		Repo:       "snissn/releasepack-fixture",
		IndexedSHA: headSHA,
	}); err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}

	_, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{
		Dir:        outDir,
		SmokeQuery: "NonExistentSmokeSentinelToken99999",
	})
	if err == nil || !strings.Contains(err.Error(), "returned 0 hits") {
		t.Fatalf("VerifyPack explicit missing smoke query err = %v, want returned 0 hits", err)
	}
}

func TestPackRejectsSymlinkIndexDBAndNestedOutDir(t *testing.T) {
	ctx := context.Background()
	const headSHA = "556677889900aabbccddeeff0011223344556677"
	cfg, dataDir := seedCommandWALDurableStore(t, headSHA)

	t.Run("out_dir_equal_to_db_dir", func(t *testing.T) {
		_, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
			DataDir:    dataDir,
			OutDir:     cfg.DBDir(),
			IndexedSHA: headSHA,
		})
		if err == nil || !strings.Contains(err.Error(), "must not be equal to or inside DBDir") {
			t.Fatalf("expected OutDir inside DBDir error, got: %v", err)
		}
	})

	t.Run("out_dir_nested_inside_db_dir", func(t *testing.T) {
		_, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
			DataDir:    dataDir,
			OutDir:     filepath.Join(cfg.DBDir(), "nested", "release-out"),
			IndexedSHA: headSHA,
		})
		if err == nil || !strings.Contains(err.Error(), "must not be equal to or inside DBDir") {
			t.Fatalf("expected nested OutDir inside DBDir error, got: %v", err)
		}
	})

	t.Run("symlink_index_db_rejected", func(t *testing.T) {
		fakeDB := filepath.Join(t.TempDir(), "fake-treedb")
		if err := os.MkdirAll(fakeDB, 0o755); err != nil {
			t.Fatalf("mkdir fakeDB: %v", err)
		}
		if err := os.Symlink(filepath.Join(cfg.DBDir(), "index.db"), filepath.Join(fakeDB, "index.db")); err != nil {
			t.Fatalf("symlink index.db: %v", err)
		}
		_, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
			DBDir:      fakeDB,
			OutDir:     filepath.Join(t.TempDir(), "out"),
			IndexedSHA: headSHA,
		})
		if err == nil || !strings.Contains(err.Error(), "not a symlink") {
			t.Fatalf("expected symlink index.db rejection, got: %v", err)
		}
	})
}

func TestArchiveNameForSHA(t *testing.T) {
	got, err := releasepack.ArchiveNameForSHA("ABCDEF0123456789ABCDEF0123456789ABCDEF01")
	if err != nil || got != "treedb-index-abcdef012345.tar.zst" {
		t.Fatalf("ArchiveNameForSHA uppercase = (%q, %v), want treedb-index-abcdef012345.tar.zst", got, err)
	}
	got, err = releasepack.ArchiveNameForSHA("")
	if err != nil || got != "treedb-index-snapshot.tar.zst" {
		t.Fatalf("ArchiveNameForSHA empty = (%q, %v), want treedb-index-snapshot.tar.zst", got, err)
	}
	for _, bad := range []string{"../evil", "not-a-hex-sha", "refs/heads/main"} {
		if _, err := releasepack.ArchiveNameForSHA(bad); err == nil {
			t.Fatalf("ArchiveNameForSHA(%q) succeeded, want error", bad)
		}
	}
}

func TestPackNoWALFastStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "nowal-data")
	cfg := config.Config{
		DataDir:           dataDir,
		GitHubRepo:        "snissn/nowal-fixture",
		DisableGitHub:     true,
		DisableWatch:      true,
		DurabilityProfile: config.DurabilityProfileNoWALFast,
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	doc := `{"path":"pkg/fast.go","title":"fast.go","heading":"Fast","body":"func NoWALFastPackSentinel() {}","chunk_parent":"pkg/fast.go","meta":{"top_dir":"pkg","sub_dir":"pkg","ext":".go","lang":"go","updated_at":1700000000}}`
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte("pkg/fast.go#0")}, [][]byte{[]byte(doc)}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		GitHubRepo:    cfg.GitHubRepo,
		HeadSHA:       "deadbeef00112233445566778899aabbccddeeff",
		FilesIndexed:  1,
		ChunksIndexed: 1,
	}); err != nil {
		_ = st.Close()
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "out")
	res, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:    dataDir,
		OutDir:     outDir,
		Repo:       cfg.GitHubRepo,
		IndexedSHA: "deadbeef00112233445566778899aabbccddeeff",
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}
	if res.Manifest.DurabilityProfile != config.DurabilityProfileNoWALFast {
		t.Fatalf("DurabilityProfile = %q, want %q", res.Manifest.DurabilityProfile, config.DurabilityProfileNoWALFast)
	}

	vres, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{
		Dir:        outDir,
		SmokeQuery: "NoWALFastPackSentinel",
	})
	if err != nil {
		t.Fatalf("VerifyPack: %v", err)
	}
	if !vres.OK || vres.SmokeHits == 0 {
		t.Fatalf("unexpected verify result: %+v", vres)
	}
}

func TestVerifyPackRemoteLayoutAndTampering(t *testing.T) {
	ctx := context.Background()
	const headSHA = "ccddeeff00112233445566778899aabbccddeeff"
	_, dataDir := seedCommandWALDurableStore(t, headSHA)
	baseOut := filepath.Join(t.TempDir(), "remote-out")

	packRes, err := releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:          dataDir,
		OutDir:           baseOut,
		Repo:             "snissn/releasepack-fixture",
		SourceKind:       config.SourceKindGitRepo,
		IndexedSHA:       headSHA,
		FilesIndexed:     2,
		ChunksIndexed:    2,
		SymbolsIndexed:   1,
		EmitRemoteLayout: true,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore(EmitRemoteLayout): %v", err)
	}
	if packRes.Manifest.SourceKind != config.SourceKindGitRepo {
		t.Fatalf("SourceKind = %q, want %q", packRes.Manifest.SourceKind, config.SourceKindGitRepo)
	}
	if packRes.Manifest.RemoteIndexArchiveName == "" || len(packRes.Manifest.RemoteSegments) == 0 {
		t.Fatalf("expected remote layout artifacts, got meta=%q segs=%d",
			packRes.Manifest.RemoteIndexArchiveName, len(packRes.Manifest.RemoteSegments))
	}

	// Valid remote layout passes VerifyPack with RemoteLayoutVerified=true.
	vres, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{
		Dir:        baseOut,
		SmokeQuery: "QuantumPhotonicSolver",
	})
	if err != nil {
		t.Fatalf("VerifyPack valid remote layout: %v", err)
	}
	if !vres.OK || !vres.RemoteLayoutVerified {
		t.Fatalf("expected OK=true RemoteLayoutVerified=true, got %+v", vres)
	}

	copyDir := func(t *testing.T) string {
		t.Helper()
		dst := t.TempDir()
		entries, err := os.ReadDir(baseOut)
		if err != nil {
			t.Fatalf("readdir: %v", err)
		}
		for _, e := range entries {
			raw, err := os.ReadFile(filepath.Join(baseOut, e.Name()))
			if err != nil {
				t.Fatalf("read %s: %v", e.Name(), err)
			}
			if err := os.WriteFile(filepath.Join(dst, e.Name()), raw, 0o644); err != nil {
				t.Fatalf("write %s: %v", e.Name(), err)
			}
		}
		return dst
	}

	t.Run("tampered_meta_archive", func(t *testing.T) {
		dir := copyDir(t)
		metaPath := filepath.Join(dir, packRes.Manifest.RemoteIndexArchiveName)
		b, err := os.ReadFile(metaPath)
		if err != nil {
			t.Fatalf("read meta: %v", err)
		}
		b[len(b)/2] ^= 0xff
		if err := os.WriteFile(metaPath, b, 0o644); err != nil {
			t.Fatalf("write tampered meta: %v", err)
		}
		_, err = releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: dir})
		if err == nil {
			t.Fatal("VerifyPack accepted tampered remote index archive")
		}
	})

	t.Run("missing_remote_segment_asset", func(t *testing.T) {
		dir := copyDir(t)
		if err := os.Remove(filepath.Join(dir, packRes.Manifest.RemoteSegments[0].AssetName)); err != nil {
			t.Fatalf("remove segment: %v", err)
		}
		_, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: dir})
		if err == nil || !strings.Contains(err.Error(), "missing remote segment asset") {
			t.Fatalf("VerifyPack err = %v, want missing remote segment asset", err)
		}
	})

	t.Run("tampered_remote_segment_byte", func(t *testing.T) {
		dir := copyDir(t)
		segPath := filepath.Join(dir, packRes.Manifest.RemoteSegments[0].AssetName)
		b, err := os.ReadFile(segPath)
		if err != nil {
			t.Fatalf("read segment: %v", err)
		}
		b[0] ^= 0xff
		if err := os.WriteFile(segPath, b, 0o644); err != nil {
			t.Fatalf("write tampered segment: %v", err)
		}
		_, err = releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: dir})
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "sha256") {
			t.Fatalf("VerifyPack err = %v, want sha256 mismatch on remote segment", err)
		}
	})

	t.Run("incomplete_remote_segments_union_coverage", func(t *testing.T) {
		dir := copyDir(t)
		m := packRes.Manifest
		m.RemoteSegments = m.RemoteSegments[1:]
		raw, err := releasepack.EncodeManifestJSON(m)
		if err != nil {
			t.Fatalf("EncodeManifestJSON: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, releasepack.ManifestFileName), raw, 0o644); err != nil {
			t.Fatalf("write manifest: %v", err)
		}
		_, err = releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: dir})
		if err == nil || !strings.Contains(err.Error(), "coverage mismatch") {
			t.Fatalf("VerifyPack err = %v, want remote layout file coverage mismatch", err)
		}
	})

	t.Run("source_kind_parity_mismatch", func(t *testing.T) {
		dir := copyDir(t)
		m := packRes.Manifest
		m.SourceKind = config.SourceKindCorpus
		raw, err := releasepack.EncodeManifestJSON(m)
		if err != nil {
			t.Fatalf("EncodeManifestJSON: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, releasepack.ManifestFileName), raw, 0o644); err != nil {
			t.Fatalf("write manifest: %v", err)
		}
		_, err = releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: dir})
		if err == nil || !strings.Contains(err.Error(), "source_kind mismatch") {
			t.Fatalf("VerifyPack err = %v, want source_kind mismatch", err)
		}
	})
}

func TestVerifyPackCorpusSmokeProbeAndFilesIndexedCheck(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "corpus-data")
	cfg := config.Config{
		DataDir:       dataDir,
		SourceKind:    config.SourceKindCorpus,
		DisableGitHub: true,
		DisableWatch:  true,
	}
	st, err := store.Open(cfg, false)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	// Domain-specific corpus text intentionally containing neither "func" nor standalone "a".
	doc := `{"path":"specs/rfc9999.pdf","title":"rfc9999.pdf","heading":"Protocol","body":"QUIC transport multiplexing frames control flow congestion window.","chunk_parent":"specs/rfc9999.pdf","meta":{"top_dir":"specs","sub_dir":"specs","ext":".pdf","lang":"pdf","updated_at":1700000000}}`
	if _, err := doccodec.InsertBatchJSON(st.RepoChunks, [][]byte{[]byte("specs/rfc9999.pdf#0")}, [][]byte{[]byte(doc)}); err != nil {
		_ = st.Close()
		t.Fatalf("InsertBatchJSON: %v", err)
	}
	if err := st.PutSyncState("repo", store.SyncStateRecord{
		SchemaVersion: store.SchemaVersion,
		SourceKind:    config.SourceKindCorpus,
		FilesIndexed:  1,
		ChunksIndexed: 1,
	}); err != nil {
		_ = st.Close()
		t.Fatalf("PutSyncState: %v", err)
	}
	if err := st.PreparePortableSnapshot(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("PreparePortableSnapshot: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	outDir := filepath.Join(t.TempDir(), "out")
	_, err = releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:          dataDir,
		OutDir:           outDir,
		SourceKind:       config.SourceKindCorpus,
		FilesIndexed:     1,
		ChunksIndexed:    1,
		EmitRemoteLayout: true,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore: %v", err)
	}

	// Default corpus smoke check accepts 0 hits when store opens cleanly and FilesIndexed matches.
	vres, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: outDir})
	if err != nil {
		t.Fatalf("VerifyPack(corpus default smoke): %v", err)
	}
	if !vres.OK || !vres.RemoteLayoutVerified || vres.SmokeHits != 0 || vres.SmokeQuery != "a" {
		t.Fatalf("unexpected corpus verify result: %+v", vres)
	}

	// Explicit --smoke-query still fails closed if 0 hits.
	if _, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{
		Dir:        outDir,
		SmokeQuery: "nonexistenttermxyz",
	}); err == nil || !strings.Contains(err.Error(), "returned 0 hits") {
		t.Fatalf("expected explicit smoke query 0-hit failure, got: %v", err)
	}

	// Mismatched FilesIndexed between manifest and sync_state fails closed for corpus packs.
	badOutDir := filepath.Join(t.TempDir(), "bad-files-indexed")
	_, err = releasepack.PackPhysicalStore(ctx, releasepack.PackOptions{
		DataDir:       dataDir,
		OutDir:        badOutDir,
		SourceKind:    config.SourceKindCorpus,
		FilesIndexed:  99,
		ChunksIndexed: 1,
	})
	if err != nil {
		t.Fatalf("PackPhysicalStore(bad count): %v", err)
	}
	if _, err := releasepack.VerifyPack(ctx, releasepack.VerifyOptions{Dir: badOutDir}); err == nil || !strings.Contains(err.Error(), "files_indexed mismatch") {
		t.Fatalf("expected corpus files_indexed mismatch error, got: %v", err)
	}
}
