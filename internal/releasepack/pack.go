package releasepack

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tree-db/compress/zstd"
	backenddb "treedb.dev/engine/db"
	"treedb.dev/objstore"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

// PackOptions configures building a deterministic physical TreeDB release pack.
type PackOptions struct {
	// DataDir is the store data directory containing treedb/ (either DataDir or DBDir must be set).
	DataDir string
	// DBDir is the TreeDB directory directly (defaults to filepath.Join(DataDir, "treedb")).
	DBDir string
	// OutDir is the output directory for the archive, manifest, and checksum files (required).
	OutDir string

	// Metadata recorded in treedb-index-manifest.json.
	SchemaVersion           int
	TreeDBRepoMCPVersion    string
	GoMapModuleVersion      string // auto-detected from runtime/debug.ReadBuildInfo when empty
	Repo                    string
	SourceKind              string
	GitRef                  string
	Tag                     string
	IndexedSHA              string
	ArchiveSuffix           string    // optional generation suffix (e.g. r<run_id>-<attempt>) for immutable same-SHA reruns
	BuiltAt                 time.Time // defaults deterministically to max source file mtime (UTC second) when zero
	FilesIndexed            int
	ChunksIndexed           int
	SymbolsIndexed          int
	EmbedPreset             string
	EmbedProvider           string
	EmbedModel              string
	EmbedDims               int
	EmbedFingerprint        string
	TextAnalyzer            string
	TextAnalyzerFingerprint string
	// EmitRemoteLayout, when true, additionally emits a tiny index-only archive
	// (treedb-index-meta-*.tar.zst, excluding leaf_vlog/*.log and value_vlog/*.log)
	// plus flat per-segment .log assets so clients can open the pack over HTTP
	// Range requests without downloading the full archive.
	EmitRemoteLayout bool
}

// PackResult describes the artifacts emitted by PackPhysicalStore.
type PackResult struct {
	Manifest               Manifest `json:"manifest"`
	ArchivePath            string   `json:"archive_path"`
	ManifestPath           string   `json:"manifest_path"`
	ChecksumPath           string   `json:"checksum_path"`
	RemoteIndexArchivePath string   `json:"remote_index_archive_path,omitempty"`
	RemoteSegmentPaths     []string `json:"remote_segment_paths,omitempty"`
}

func packDBDir(opts PackOptions) (string, error) {
	if dbDir := strings.TrimSpace(opts.DBDir); dbDir != "" {
		return dbDir, nil
	}
	if dataDir := strings.TrimSpace(opts.DataDir); dataDir != "" {
		return filepath.Join(dataDir, "treedb"), nil
	}
	return "", errors.New("releasepack: DataDir or DBDir is required")
}

const verifyOnlySmallLayoutFiles = 4

func checkVerifyOnlyLayout(prep backenddb.SnapshotPreparation) error {
	files := prep.Before.ValueFiles + prep.Before.LeafFiles
	if prep.NeedsRewrite && files > verifyOnlySmallLayoutFiles {
		return fmt.Errorf("releasepack: snapshot requires consolidation (%d value logs and %d leaf logs). Verification-only packing accepts up to %d sparse-layout logs", prep.Before.ValueFiles, prep.Before.LeafFiles, verifyOnlySmallLayoutFiles)
	}
	return nil
}

// PrepareAndPackPhysicalStore stages every artifact from one verified cut.
// For an owned closed store, pass nil and resolve metadata before closing it.
// For a borrowed store, pass the inventory from the caller's shared read lock.
// The borrowed source is verified again without writing and must still match.
func PrepareAndPackPhysicalStore(ctx context.Context, opts PackOptions, borrowedInventory *objstore.SnapshotInventory) (PackResult, backenddb.SnapshotPreparation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var staged PackResult
	var prep backenddb.SnapshotPreparation
	dbDir, err := packDBDir(opts)
	if err != nil {
		return staged, prep, err
	}
	outDir := strings.TrimSpace(opts.OutDir)
	if outDir == "" {
		return staged, prep, errors.New("releasepack: OutDir is required")
	}
	if err := rejectOutDirInsideDBDir(dbDir, outDir); err != nil {
		return staged, prep, err
	}
	commandWAL, err := backenddb.CommandWALRequiredFeatureEnabled(dbDir)
	if err != nil {
		return staged, prep, fmt.Errorf("releasepack: read snapshot format: %w", err)
	}
	verifyOnly := borrowedInventory != nil || commandWAL
	policy := backenddb.SnapshotPolicy{
		VerifyOnly:     verifyOnly,
		ReadOnlySource: borrowedInventory != nil,
		Stage: func(ctx context.Context, prep backenddb.SnapshotPreparation) error {
			if verifyOnly {
				if err := checkVerifyOnlyLayout(prep); err != nil {
					return err
				}
			}
			inventory, err := objstore.CaptureSnapshotInventory(ctx, dbDir)
			if err != nil {
				return fmt.Errorf("releasepack: capture prepared inventory: %w", err)
			}
			if borrowedInventory != nil && (inventory.SchemaVersion != borrowedInventory.SchemaVersion || !slices.Equal(inventory.Files, borrowedInventory.Files)) {
				return errors.New("releasepack: borrowed snapshot changed after reading metadata; stop its writer and retry")
			}
			staged, err = packPhysicalStore(ctx, opts, &inventory)
			return err
		},
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return staged, prep, fmt.Errorf("releasepack: create out dir %q: %w", outDir, err)
	}
	stageDir, err := os.MkdirTemp(outDir, ".treedb-pack-stage-*")
	if err != nil {
		return staged, prep, fmt.Errorf("releasepack: create private stage: %w", err)
	}
	defer os.RemoveAll(stageDir)
	opts.OutDir = stageDir
	prep, err = backenddb.PrepareSnapshot(ctx, dbDir, policy)
	if err != nil {
		return PackResult{}, prep, fmt.Errorf("releasepack: prepare snapshot: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return PackResult{}, prep, err
	}
	return promotePreparedPack(outDir, staged, prep)
}

func promotePreparedPack(outDir string, staged PackResult, prep backenddb.SnapshotPreparation) (PackResult, backenddb.SnapshotPreparation, error) {
	commits := make([]stagedCommit, 0, 4+len(staged.RemoteSegmentPaths))
	move := func(p *string) {
		dst := filepath.Join(outDir, filepath.Base(*p))
		commits = append(commits, stagedCommit{tmpPath: *p, dstPath: dst})
		*p = dst
	}
	move(&staged.ArchivePath)
	for i := range staged.RemoteSegmentPaths {
		move(&staged.RemoteSegmentPaths[i])
	}
	if staged.RemoteIndexArchivePath != "" {
		move(&staged.RemoteIndexArchivePath)
	}
	move(&staged.ChecksumPath)
	move(&staged.ManifestPath)
	if err := commitStagedFiles(outDir, commits); err != nil {
		return PackResult{}, prep, err
	}
	return staged, prep, nil
}

// CloneBorrowedPhysicalStore captures a borrowed database under a non-writing
// shared lock and rebinds the byte-checked, unpublished copy for local use.
// The returned cleanup must run after the caller closes and stages the copy.
func CloneBorrowedPhysicalStore(ctx context.Context, dataDir, outDir string) (string, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	dbDir := filepath.Join(dataDir, "treedb")
	if err := rejectOutDirInsideDBDir(dbDir, outDir); err != nil {
		return "", nil, err
	}
	if err := RequireBorrowedSourceLock(dataDir); err != nil {
		return "", nil, err
	}
	tmpDataDir, err := os.MkdirTemp("", "treedb-pack-source-*")
	if err != nil {
		return "", nil, fmt.Errorf("releasepack: create private snapshot copy: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDataDir) }
	tmpDBDir := filepath.Join(tmpDataDir, "treedb")
	_, err = backenddb.PrepareSnapshot(ctx, dbDir, backenddb.SnapshotPolicy{
		VerifyOnly:     true,
		ReadOnlySource: true,
		Stage: func(ctx context.Context, _ backenddb.SnapshotPreparation) error {
			inventory, err := objstore.CaptureSnapshotInventory(ctx, dbDir)
			if err != nil {
				return err
			}
			source, err := os.OpenRoot(dbDir)
			if err != nil {
				return err
			}
			defer source.Close()
			buf := make([]byte, 256<<10)
			for _, file := range inventory.Files {
				if err := copySnapshotFile(ctx, source, tmpDBDir, file, buf); err != nil {
					return fmt.Errorf("copy snapshot file %q: %w", file.Path, err)
				}
			}
			return nil
		},
	})
	if err == nil {
		err = backenddb.RebindDurableRootSnapshotLayoutWithContextV1(ctx, tmpDBDir, "")
	}
	if err != nil {
		cleanup()
		return "", nil, fmt.Errorf("releasepack: prepare borrowed snapshot copy: %w", err)
	}
	return tmpDataDir, cleanup, nil
}

// RequireBorrowedSourceLock checks that this source has the lock file needed
// for a portable read under shared custody.
func RequireBorrowedSourceLock(dataDir string) error {
	lockPath := filepath.Join(dataDir, "treedb", "LOCK")
	if lock, err := os.Lstat(lockPath); err != nil || !lock.Mode().IsRegular() {
		return fmt.Errorf("releasepack: borrowed database requires an existing regular LOCK file at %q; open and close the store before borrowing it", lockPath)
	}
	return nil
}

type packFileReader struct {
	ctx context.Context
	r   io.Reader
}

func (r packFileReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func copySnapshotFile(ctx context.Context, source *os.Root, dstDir string, spec objstore.SnapshotFile, buf []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rel := filepath.FromSlash(spec.Path)
	in, err := source.Open(rel)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != spec.Bytes {
		return errors.New("snapshot source changed type or size after inventory")
	}
	dst := filepath.Join(dstDir, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	size, copyErr := io.CopyBuffer(io.MultiWriter(out, hash), packFileReader{ctx: ctx, r: in}, buf)
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return err
	}
	if size != spec.Bytes || hex.EncodeToString(hash.Sum(nil)) != spec.SHA256 {
		return errors.New("snapshot source bytes changed after inventory")
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

// PackPhysicalStore packages a closed, checkpointed physical TreeDB directory
// (<data-dir>/treedb/) into a deterministic streaming zstd tar archive
// (treedb-index-<shortsha>.tar.zst) alongside treedb-index-manifest.json and
// treedb-index.sha256. Ephemeral files (wal/, LOCK, INIT.LOCK, *.tmp, *.lock)
// and symlinks/non-regular files are excluded.
func PackPhysicalStore(ctx context.Context, opts PackOptions) (PackResult, error) {
	return packPhysicalStore(ctx, opts, nil)
}

func packPhysicalStore(ctx context.Context, opts PackOptions, inventory *objstore.SnapshotInventory) (PackResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return PackResult{}, err
	}

	dbDir, err := packDBDir(opts)
	if err != nil {
		return PackResult{}, err
	}
	outDir := strings.TrimSpace(opts.OutDir)
	if outDir == "" {
		return PackResult{}, errors.New("releasepack: OutDir is required")
	}

	if err := rejectOutDirInsideDBDir(dbDir, outDir); err != nil {
		return PackResult{}, err
	}

	indexPath := filepath.Join(dbDir, "index.db")
	indexInfo, err := os.Lstat(indexPath)
	if err != nil {
		return PackResult{}, fmt.Errorf("releasepack: missing durable TreeDB index %q: %w", indexPath, err)
	}
	if indexInfo.Mode()&os.ModeSymlink != 0 || !indexInfo.Mode().IsRegular() {
		return PackResult{}, fmt.Errorf("releasepack: TreeDB index %q must be a regular file (not a symlink)", indexPath)
	}

	archiveName, err := ArchiveNameForSHAWithSuffix(opts.IndexedSHA, opts.ArchiveSuffix)
	if err != nil {
		return PackResult{}, err
	}

	persistedProfile, hasProfile, err := backenddb.LoadPersistedDurabilityProfile(dbDir)
	if err != nil {
		return PackResult{}, fmt.Errorf("releasepack: load persisted durability profile %q: %w", dbDir, err)
	}
	durabilityProfile := ""
	if hasProfile {
		durabilityProfile = string(persistedProfile)
	}

	fmtCfg, hasFmt, err := backenddb.LoadFormatConfig(dbDir)
	if err != nil {
		return PackResult{}, fmt.Errorf("releasepack: load format config %q: %w", dbDir, err)
	}
	indexOuterLeavesInVLog := false
	if hasFmt {
		indexOuterLeavesInVLog = fmtCfg.IndexOuterLeavesInValueLog
		if durabilityProfile == "" && fmtCfg.DurabilityProfile != "" {
			durabilityProfile = string(fmtCfg.DurabilityProfile)
		}
	}

	type sourceFile struct {
		absPath     string
		archivePath string
		entry       FileEntry
	}

	var sources []sourceFile
	dirSet := map[string]struct{}{
		"treedb": {},
	}
	copyBuf := make([]byte, 64<<10)
	var unpackedBytes int64
	var maxSourceModTime time.Time
	hasIndexDB := false

	addSource := func(absPath, relSlash string, modTime time.Time, size int64, sumHex string) {
		if mt := modTime.UTC().Truncate(time.Second); mt.After(maxSourceModTime) {
			maxSourceModTime = mt
		}
		archPath := "treedb/" + relSlash
		if archPath == "treedb/index.db" {
			hasIndexDB = true
		}
		sources = append(sources, sourceFile{
			absPath:     absPath,
			archivePath: archPath,
			entry: FileEntry{
				Path:   archPath,
				Bytes:  size,
				SHA256: sumHex,
			},
		})
		unpackedBytes += size
		for dir := path.Dir(archPath); dir != "." && dir != "/" && dir != ""; dir = path.Dir(dir) {
			dirSet[dir] = struct{}{}
			if dir == "treedb" {
				break
			}
		}
	}

	if inventory == nil {
		walkErr := filepath.WalkDir(dbDir, func(p string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			rel, err := filepath.Rel(dbDir, p)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			if relSlash == "." || relSlash == "" {
				return nil
			}
			// Never follow symlinks or pack non-regular special files.
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if d.IsDir() {
				if isExcludedDBPath(relSlash, true) {
					return filepath.SkipDir
				}
				return nil
			}
			if isExcludedDBPath(relSlash, false) {
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}

			fi, err := d.Info()
			if err != nil {
				return fmt.Errorf("stat %s: %w", relSlash, err)
			}
			if !fi.Mode().IsRegular() {
				return nil
			}

			size, sumHex, err := hashRegularFile(p, copyBuf)
			if err != nil {
				return fmt.Errorf("hash %s: %w", relSlash, err)
			}
			addSource(p, relSlash, fi.ModTime(), size, sumHex)
			return nil
		})
		if walkErr != nil {
			return PackResult{}, fmt.Errorf("releasepack: scan db dir %q: %w", dbDir, walkErr)
		}
	} else {
		if err := inventory.CheckLimits(0, 0); err != nil {
			return PackResult{}, fmt.Errorf("releasepack: invalid snapshot inventory: %w", err)
		}
		for _, file := range inventory.Files {
			if err := ctx.Err(); err != nil {
				return PackResult{}, err
			}
			if isExcludedDBPath(file.Path, false) {
				return PackResult{}, fmt.Errorf("releasepack: inventory includes forbidden snapshot path %q", file.Path)
			}
			p := filepath.Join(dbDir, filepath.FromSlash(file.Path))
			fi, err := os.Lstat(p)
			if err != nil {
				return PackResult{}, fmt.Errorf("releasepack: stat snapshot file %q: %w", file.Path, err)
			}
			if !fi.Mode().IsRegular() || fi.Size() != file.Bytes {
				return PackResult{}, fmt.Errorf("releasepack: snapshot file %q changed type or size after inventory", file.Path)
			}
			addSource(p, file.Path, fi.ModTime(), file.Bytes, file.SHA256)
		}
	}
	if len(sources) == 0 {
		return PackResult{}, fmt.Errorf("releasepack: no durable files found under %q", dbDir)
	}
	if !hasIndexDB {
		return PackResult{}, fmt.Errorf("releasepack: durable treedb/index.db missing from scanned files under %q", dbDir)
	}

	sort.Slice(sources, func(i, j int) bool {
		return sources[i].archivePath < sources[j].archivePath
	})

	sortedDirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		sortedDirs = append(sortedDirs, d)
	}
	sort.Strings(sortedDirs)

	files := make([]FileEntry, len(sources))
	for i, s := range sources {
		files[i] = s.entry
	}

	schemaVer := opts.SchemaVersion
	if schemaVer == 0 {
		schemaVer = store.SchemaVersion
	}
	gomapVer := strings.TrimSpace(opts.GoMapModuleVersion)
	if gomapVer == "" {
		gomapVer = detectGoMapModuleVersion()
	}
	builtAt := opts.BuiltAt
	if builtAt.IsZero() {
		// Derive deterministic built_at from the source DB files so packing
		// the exact same prepared directory twice with default options is
		// byte-for-byte reproducible across wall-clock seconds.
		if !maxSourceModTime.IsZero() {
			builtAt = maxSourceModTime
		} else {
			builtAt = time.Unix(0, 0).UTC()
		}
	} else {
		builtAt = builtAt.UTC()
	}

	textAnalyzer := strings.TrimSpace(opts.TextAnalyzer)
	textAnalyzerFingerprint := strings.TrimSpace(opts.TextAnalyzerFingerprint)
	if textAnalyzer == "" && inventory == nil && strings.TrimSpace(opts.DataDir) != "" {
		if st, err := store.Open(config.Config{
			DataDir:       strings.TrimSpace(opts.DataDir),
			DisableGitHub: true,
			DisableWatch:  true,
		}, true); err == nil {
			spec := st.TextAnalyzerFor(st.RepoChunks)
			_ = st.Close()
			textAnalyzer = string(spec.Analyzer)
			if textAnalyzerFingerprint == "" {
				textAnalyzerFingerprint = store.TextAnalyzerFingerprintFor(spec.Analyzer, spec.Options)
			}
		}
	} else if textAnalyzerFingerprint == "" && textAnalyzer == string(store.TextAnalyzer) {
		textAnalyzerFingerprint = store.TextAnalyzerFingerprint()
	}

	manifest := Manifest{
		FormatVersion:           FormatVersion,
		PackKind:                PackKindPhysical,
		SchemaVersion:           schemaVer,
		TreeDBRepoMCPVersion:    strings.TrimSpace(opts.TreeDBRepoMCPVersion),
		GoMapModuleVersion:      gomapVer,
		Repo:                    strings.TrimSpace(opts.Repo),
		SourceKind:              strings.TrimSpace(opts.SourceKind),
		GitRef:                  strings.TrimSpace(opts.GitRef),
		Tag:                     strings.TrimSpace(opts.Tag),
		IndexedSHA:              strings.TrimSpace(opts.IndexedSHA),
		BuiltAt:                 builtAt.Format(time.RFC3339),
		DurabilityProfile:       durabilityProfile,
		WALExcluded:             true,
		IndexOuterLeavesInVLog:  indexOuterLeavesInVLog,
		FilesIndexed:            opts.FilesIndexed,
		ChunksIndexed:           opts.ChunksIndexed,
		SymbolsIndexed:          opts.SymbolsIndexed,
		EmbedPreset:             strings.TrimSpace(opts.EmbedPreset),
		EmbedProvider:           strings.TrimSpace(opts.EmbedProvider),
		EmbedModel:              strings.TrimSpace(opts.EmbedModel),
		EmbedDims:               opts.EmbedDims,
		EmbedFingerprint:        strings.TrimSpace(opts.EmbedFingerprint),
		TextAnalyzer:            textAnalyzer,
		TextAnalyzerFingerprint: textAnalyzerFingerprint,
		ArchiveName:             archiveName,
		UnpackedBytes:           unpackedBytes,
		Files:                   files,
	}

	// Embedded manifest omits archive_sha256 and archive_bytes to avoid self-hashing.
	embeddedManifestBytes, err := EncodeManifestJSON(manifest)
	if err != nil {
		return PackResult{}, err
	}

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return PackResult{}, fmt.Errorf("releasepack: create out dir %q: %w", outDir, err)
	}

	tmpArchiveFile, err := os.CreateTemp(outDir, ".treedb-pack-archive-*.tmp")
	if err != nil {
		return PackResult{}, fmt.Errorf("releasepack: create temp archive: %w", err)
	}
	tmpArchivePath := tmpArchiveFile.Name()
	cleanupArchiveTmp := true
	defer func() {
		if cleanupArchiveTmp {
			_ = os.Remove(tmpArchivePath)
		}
	}()

	bw := bufio.NewWriterSize(tmpArchiveFile, 256<<10)
	archiveHasher := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(bw, archiveHasher)}
	zw, err := zstd.NewWriter(cw, zstd.WithEncoderConcurrency(1))
	if err != nil {
		_ = tmpArchiveFile.Close()
		return PackResult{}, fmt.Errorf("releasepack: init zstd encoder: %w", err)
	}
	tw := tar.NewWriter(zw)

	fixedEpoch := time.Unix(0, 0).UTC()

	// 1. Embedded manifest at archive root.
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     ManifestFileName,
		Size:     int64(len(embeddedManifestBytes)),
		Mode:     0o644,
		Uid:      0,
		Gid:      0,
		Uname:    "",
		Gname:    "",
		ModTime:  fixedEpoch,
		Format:   tar.FormatPAX,
	}); err != nil {
		_ = tw.Close()
		_ = zw.Close()
		_ = tmpArchiveFile.Close()
		return PackResult{}, fmt.Errorf("releasepack: write embedded manifest header: %w", err)
	}
	if _, err := tw.Write(embeddedManifestBytes); err != nil {
		_ = tw.Close()
		_ = zw.Close()
		_ = tmpArchiveFile.Close()
		return PackResult{}, fmt.Errorf("releasepack: write embedded manifest body: %w", err)
	}

	// 2. Deterministic directory headers.
	for _, dir := range sortedDirs {
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeDir,
			Name:     dir + "/",
			Mode:     0o755,
			Uid:      0,
			Gid:      0,
			Uname:    "",
			Gname:    "",
			ModTime:  fixedEpoch,
			Format:   tar.FormatPAX,
		}); err != nil {
			_ = tw.Close()
			_ = zw.Close()
			_ = tmpArchiveFile.Close()
			return PackResult{}, fmt.Errorf("releasepack: write dir header %q: %w", dir, err)
		}
	}

	// 3. Deterministic sorted durable files, re-verifying size & SHA-256 while streaming.
	fileHasher := sha256.New()
	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			_ = tw.Close()
			_ = zw.Close()
			_ = tmpArchiveFile.Close()
			return PackResult{}, err
		}
		if err := writeSourceFileToTar(tw, src.absPath, src.archivePath, src.entry, fixedEpoch, copyBuf, fileHasher); err != nil {
			_ = tw.Close()
			_ = zw.Close()
			_ = tmpArchiveFile.Close()
			return PackResult{}, err
		}
	}

	if err := tw.Close(); err != nil {
		_ = zw.Close()
		_ = tmpArchiveFile.Close()
		return PackResult{}, fmt.Errorf("releasepack: close tar writer: %w", err)
	}
	if err := zw.Close(); err != nil {
		_ = tmpArchiveFile.Close()
		return PackResult{}, fmt.Errorf("releasepack: close zstd writer: %w", err)
	}
	if err := bw.Flush(); err != nil {
		_ = tmpArchiveFile.Close()
		return PackResult{}, fmt.Errorf("releasepack: flush archive buffer: %w", err)
	}
	if err := tmpArchiveFile.Chmod(0o644); err != nil {
		_ = tmpArchiveFile.Close()
		return PackResult{}, fmt.Errorf("releasepack: chmod archive file: %w", err)
	}
	if err := tmpArchiveFile.Close(); err != nil {
		return PackResult{}, fmt.Errorf("releasepack: close archive file: %w", err)
	}

	manifest.ArchiveSHA256 = hex.EncodeToString(archiveHasher.Sum(nil))
	manifest.ArchiveBytes = cw.n

	var extraTmpPaths []string
	cleanupExtraTmps := true
	defer func() {
		if cleanupExtraTmps {
			for _, p := range extraTmpPaths {
				_ = os.Remove(p)
			}
		}
	}()

	var extraCommits []stagedCommit
	var remoteIndexArchivePath string
	var remoteSegmentPaths []string

	if opts.EmitRemoteLayout {
		stem := strings.TrimSuffix(strings.TrimPrefix(archiveName, "treedb-index-"), ".tar.zst")
		metaArchiveName := "treedb-index-meta-" + stem + ".tar.zst"
		if err := ValidateArchiveBaseName(metaArchiveName); err != nil {
			return PackResult{}, err
		}

		// Stage tiny index-only archive (all non-remote-segment files).
		tmpMetaFile, err := os.CreateTemp(outDir, ".treedb-pack-meta-*.tmp")
		if err != nil {
			return PackResult{}, fmt.Errorf("releasepack: create temp remote index archive: %w", err)
		}
		tmpMetaPath := tmpMetaFile.Name()
		extraTmpPaths = append(extraTmpPaths, tmpMetaPath)

		metaBW := bufio.NewWriterSize(tmpMetaFile, 256<<10)
		metaHasher := sha256.New()
		metaCW := &countingWriter{w: io.MultiWriter(metaBW, metaHasher)}
		metaZW, err := zstd.NewWriter(metaCW, zstd.WithEncoderConcurrency(1))
		if err != nil {
			_ = tmpMetaFile.Close()
			return PackResult{}, fmt.Errorf("releasepack: init remote index zstd encoder: %w", err)
		}
		metaTW := tar.NewWriter(metaZW)

		for _, dir := range sortedDirs {
			if err := metaTW.WriteHeader(&tar.Header{
				Typeflag: tar.TypeDir,
				Name:     dir + "/",
				Mode:     0o755,
				ModTime:  fixedEpoch,
				Format:   tar.FormatPAX,
			}); err != nil {
				_ = metaTW.Close()
				_ = metaZW.Close()
				_ = tmpMetaFile.Close()
				return PackResult{}, fmt.Errorf("releasepack: write remote index dir header %q: %w", dir, err)
			}
		}

		var remoteSegs []RemoteSegmentEntry
		for _, src := range sources {
			if err := ctx.Err(); err != nil {
				_ = metaTW.Close()
				_ = metaZW.Close()
				_ = tmpMetaFile.Close()
				return PackResult{}, err
			}
			if IsRemoteRangePath(src.archivePath) {
				relNoPrefix := strings.TrimPrefix(src.archivePath, "treedb/")
				assetName := "treedb-seg-" + stem + "-" + strings.ReplaceAll(relNoPrefix, "/", "-")
				if err := ValidateArchiveBaseName(assetName); err != nil {
					_ = metaTW.Close()
					_ = metaZW.Close()
					_ = tmpMetaFile.Close()
					return PackResult{}, err
				}
				tmpSegPath, copyErr := stageCopiedFile(outDir, ".treedb-pack-seg-*.tmp", src.absPath, src.entry.Bytes, copyBuf)
				if copyErr != nil {
					_ = metaTW.Close()
					_ = metaZW.Close()
					_ = tmpMetaFile.Close()
					return PackResult{}, fmt.Errorf("releasepack: stage remote segment %q: %w", src.archivePath, copyErr)
				}
				extraTmpPaths = append(extraTmpPaths, tmpSegPath)
				dstSegPath := filepath.Join(outDir, assetName)
				extraCommits = append(extraCommits, stagedCommit{tmpPath: tmpSegPath, dstPath: dstSegPath})
				remoteSegmentPaths = append(remoteSegmentPaths, dstSegPath)
				remoteSegs = append(remoteSegs, RemoteSegmentEntry{
					Path:      src.archivePath,
					AssetName: assetName,
					Bytes:     src.entry.Bytes,
					SHA256:    src.entry.SHA256,
				})
				continue
			}
			if err := writeSourceFileToTar(metaTW, src.absPath, src.archivePath, src.entry, fixedEpoch, copyBuf, fileHasher); err != nil {
				_ = metaTW.Close()
				_ = metaZW.Close()
				_ = tmpMetaFile.Close()
				return PackResult{}, err
			}
		}

		if err := metaTW.Close(); err != nil {
			_ = metaZW.Close()
			_ = tmpMetaFile.Close()
			return PackResult{}, fmt.Errorf("releasepack: close remote index tar writer: %w", err)
		}
		if err := metaZW.Close(); err != nil {
			_ = tmpMetaFile.Close()
			return PackResult{}, fmt.Errorf("releasepack: close remote index zstd writer: %w", err)
		}
		if err := metaBW.Flush(); err != nil {
			_ = tmpMetaFile.Close()
			return PackResult{}, fmt.Errorf("releasepack: flush remote index archive: %w", err)
		}
		if err := tmpMetaFile.Chmod(0o644); err != nil {
			_ = tmpMetaFile.Close()
			return PackResult{}, fmt.Errorf("releasepack: chmod remote index archive: %w", err)
		}
		if err := tmpMetaFile.Close(); err != nil {
			return PackResult{}, fmt.Errorf("releasepack: close remote index archive: %w", err)
		}

		manifest.RemoteIndexArchiveName = metaArchiveName
		manifest.RemoteIndexArchiveSHA256 = hex.EncodeToString(metaHasher.Sum(nil))
		manifest.RemoteIndexArchiveBytes = metaCW.n
		manifest.RemoteSegments = remoteSegs

		remoteIndexArchivePath = filepath.Join(outDir, metaArchiveName)
		extraCommits = append(extraCommits, stagedCommit{tmpPath: tmpMetaPath, dstPath: remoteIndexArchivePath})
	}

	outerManifestBytes, err := EncodeManifestJSON(manifest)
	if err != nil {
		return PackResult{}, err
	}
	checksumBytes := []byte(FormatChecksumLine(manifest.ArchiveSHA256, manifest.ArchiveName))

	// Stage manifest and checksum temp files BEFORE committing any rename so a
	// disk-full or write failure never leaves a half-published pack or clobbers
	// an existing release pack in outDir.
	tmpManifestPath, err := stageTempFile(outDir, ".treedb-pack-manifest-*.tmp", outerManifestBytes, 0o644)
	if err != nil {
		return PackResult{}, fmt.Errorf("releasepack: stage outer manifest: %w", err)
	}
	cleanupManifestTmp := true
	defer func() {
		if cleanupManifestTmp {
			_ = os.Remove(tmpManifestPath)
		}
	}()

	tmpChecksumPath, err := stageTempFile(outDir, ".treedb-pack-checksum-*.tmp", checksumBytes, 0o644)
	if err != nil {
		return PackResult{}, fmt.Errorf("releasepack: stage checksum file: %w", err)
	}
	cleanupChecksumTmp := true
	defer func() {
		if cleanupChecksumTmp {
			_ = os.Remove(tmpChecksumPath)
		}
	}()

	archivePath := filepath.Join(outDir, archiveName)
	manifestPath := filepath.Join(outDir, ManifestFileName)
	checksumPath := filepath.Join(outDir, ChecksumFileName)

	// Commit archive + optional remote assets -> checksum -> manifest with
	// backup-and-rollback so any mid-commit rename failure restores previously
	// published files intact.
	commits := make([]stagedCommit, 0, 3+len(extraCommits))
	commits = append(commits, stagedCommit{tmpPath: tmpArchivePath, dstPath: archivePath})
	commits = append(commits, extraCommits...)
	commits = append(commits,
		stagedCommit{tmpPath: tmpChecksumPath, dstPath: checksumPath},
		stagedCommit{tmpPath: tmpManifestPath, dstPath: manifestPath},
	)
	if err := commitStagedFiles(outDir, commits); err != nil {
		return PackResult{}, err
	}
	cleanupArchiveTmp = false
	cleanupExtraTmps = false
	cleanupChecksumTmp = false
	cleanupManifestTmp = false

	return PackResult{
		Manifest:               manifest,
		ArchivePath:            archivePath,
		ManifestPath:           manifestPath,
		ChecksumPath:           checksumPath,
		RemoteIndexArchivePath: remoteIndexArchivePath,
		RemoteSegmentPaths:     remoteSegmentPaths,
	}, nil
}

func stageCopiedFile(outDir, pattern, srcPath string, expectedBytes int64, buf []byte) (string, error) {
	in, err := os.Open(srcPath)
	if err != nil {
		return "", err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(outDir, pattern)
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	n, copyErr := io.CopyBuffer(tmp, in, buf)
	chmodErr := tmp.Chmod(0o644)
	closeErr := tmp.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return "", copyErr
	}
	if chmodErr != nil {
		_ = os.Remove(tmpPath)
		return "", chmodErr
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return "", closeErr
	}
	if expectedBytes >= 0 && n != expectedBytes {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("size changed while copying %q: copied %d, expected %d", srcPath, n, expectedBytes)
	}
	return tmpPath, nil
}

type stagedCommit struct {
	tmpPath string
	dstPath string
	bakPath string
	hadPrev bool
}

func stageTempFile(dir, pattern string, data []byte, perm os.FileMode) (string, error) {
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	cleanup = false
	return tmpPath, nil
}

func commitStagedFiles(outDir string, commits []stagedCommit) error {
	// Capture hardlink backups of any pre-existing targets before modifying any of them.
	cleanupBackups := func() {
		for i := range commits {
			if commits[i].bakPath != "" {
				_ = os.Remove(commits[i].bakPath)
			}
		}
	}
	for i := range commits {
		if _, err := os.Lstat(commits[i].dstPath); err == nil {
			bakFile, bErr := os.CreateTemp(outDir, ".treedb-pack-bak-*")
			if bErr != nil {
				cleanupBackups()
				return fmt.Errorf("releasepack: prepare backup for %q: %w", commits[i].dstPath, bErr)
			}
			bakPath := bakFile.Name()
			_ = bakFile.Close()
			_ = os.Remove(bakPath)
			if lErr := os.Link(commits[i].dstPath, bakPath); lErr != nil {
				// Fall back to copying bytes when hardlinks are unsupported on the filesystem.
				raw, rErr := os.ReadFile(commits[i].dstPath)
				if rErr != nil {
					cleanupBackups()
					return fmt.Errorf("releasepack: read existing %q for backup: %w", commits[i].dstPath, rErr)
				}
				if wErr := os.WriteFile(bakPath, raw, 0o644); wErr != nil {
					cleanupBackups()
					return fmt.Errorf("releasepack: write backup for %q: %w", commits[i].dstPath, wErr)
				}
			}
			commits[i].bakPath = bakPath
			commits[i].hadPrev = true
		} else if !os.IsNotExist(err) {
			cleanupBackups()
			return fmt.Errorf("releasepack: stat target %q: %w", commits[i].dstPath, err)
		}
	}

	committed := 0
	for i := range commits {
		if err := os.Rename(commits[i].tmpPath, commits[i].dstPath); err != nil {
			// Roll back previously committed files so outDir stays consistent.
			for j := committed - 1; j >= 0; j-- {
				if commits[j].hadPrev && commits[j].bakPath != "" {
					_ = os.Rename(commits[j].bakPath, commits[j].dstPath)
					commits[j].bakPath = ""
				} else {
					_ = os.Remove(commits[j].dstPath)
				}
			}
			cleanupBackups()
			return fmt.Errorf("releasepack: commit %q: %w", commits[i].dstPath, err)
		}
		committed++
	}

	cleanupBackups()
	return nil
}

func rejectOutDirInsideDBDir(dbDir, outDir string) error {
	canonDB, err := canonicalPathForCheck(dbDir)
	if err != nil {
		return fmt.Errorf("releasepack: resolve db dir %q: %w", dbDir, err)
	}
	canonOut, err := canonicalPathForCheck(outDir)
	if err != nil {
		return fmt.Errorf("releasepack: resolve out dir %q: %w", outDir, err)
	}
	rel, err := filepath.Rel(canonDB, canonOut)
	if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
		return fmt.Errorf("releasepack: OutDir %q must not be equal to or inside DBDir %q", outDir, dbDir)
	}
	return nil
}

func canonicalPathForCheck(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	// Walk up to the deepest existing ancestor so symlinks (e.g. /var -> /private/var)
	// are still resolved for not-yet-created directories.
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, filepath.Clean(resolved))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...), nil
		}
	}
}

func writeSourceFileToTar(
	tw *tar.Writer,
	absPath string,
	archivePath string,
	entry FileEntry,
	modTime time.Time,
	copyBuf []byte,
	fileHasher hashResetWriter,
) error {
	f, err := os.Open(absPath)
	if err != nil {
		return fmt.Errorf("releasepack: open %q: %w", archivePath, err)
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("releasepack: stat %q: %w", archivePath, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("releasepack: %q is no longer a regular file", archivePath)
	}
	if fi.Size() != entry.Bytes {
		return fmt.Errorf("releasepack: source file %q changed size during pack (%d -> %d)", archivePath, entry.Bytes, fi.Size())
	}

	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     archivePath,
		Size:     entry.Bytes,
		Mode:     0o644,
		Uid:      0,
		Gid:      0,
		Uname:    "",
		Gname:    "",
		ModTime:  modTime,
		Format:   tar.FormatPAX,
	}); err != nil {
		return fmt.Errorf("releasepack: write tar header %q: %w", archivePath, err)
	}

	fileHasher.Reset()
	n, err := io.CopyBuffer(io.MultiWriter(tw, fileHasher), io.LimitReader(f, entry.Bytes), copyBuf)
	if err != nil {
		return fmt.Errorf("releasepack: stream %q into tar: %w", archivePath, err)
	}
	if n != entry.Bytes {
		return fmt.Errorf("releasepack: short read on %q: copied %d of %d bytes", archivePath, n, entry.Bytes)
	}
	if got := hex.EncodeToString(fileHasher.Sum(nil)); got != entry.SHA256 {
		return fmt.Errorf("releasepack: source file %q modified during pack (sha256 %s -> %s)", archivePath, entry.SHA256, got)
	}
	return nil
}

type hashResetWriter interface {
	io.Writer
	Reset()
	Sum(b []byte) []byte
}

func hashRegularFile(filePath string, buf []byte) (int64, string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.CopyBuffer(h, f, buf)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func detectGoMapModuleVersion() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok || bi == nil {
		return ""
	}
	for _, dep := range bi.Deps {
		if dep == nil {
			continue
		}
		if dep.Path == "treedb.dev" || dep.Path == "github.com/snissn/gomap" {
			if dep.Replace != nil && dep.Replace.Version != "" {
				return dep.Replace.Version
			}
			return dep.Version
		}
	}
	return ""
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
