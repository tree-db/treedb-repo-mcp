package telemetry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	// StorageWarnColumnAssetSegmentFiles is the threshold above which
	// column_assets segment file fragmentation emits a warning.
	StorageWarnColumnAssetSegmentFiles = 96
	// StorageWarnColumnAssetReclaimBytes is the dry-run ColumnAssetGC reclaimable
	// byte floor (>= 64 MiB) that warns about multi-generation HNSW pinning.
	StorageWarnColumnAssetReclaimBytes int64 = 64 << 20
	// StorageWarnCompactDebtBytes is the CompactStoragePlan reclaimable debt
	// threshold (>= 32 MiB) that emits a compaction warning when paired with
	// meaningful bloat (>= StorageWarnCompactDebtMinBloatRatio).
	StorageWarnCompactDebtBytes int64 = 32 << 20
	// StorageWarnCompactDebtMinBloatRatio prevents chatty compact_storage_debt
	// warnings on multi-GB databases that have low proportional bloat (e.g. 1.15x).
	StorageWarnCompactDebtMinBloatRatio = 1.35
	// StorageWarnCompactDebtAbsBytes emits a compaction warning unconditionally
	// when reclaimable debt reaches >= 512 MiB regardless of DB size.
	StorageWarnCompactDebtAbsBytes int64 = 512 << 20
	// StorageWarnCompactBloatRatio is the total/live storage bloat multiplier
	// (> 3x) that emits a compaction warning.
	StorageWarnCompactBloatRatio = 3.0
	// StorageWarnCompactBloatMinDeadBytes avoids noisy ratio warnings on tiny,
	// freshly created databases (< 1 MiB reclaimable).
	StorageWarnCompactBloatMinDeadBytes int64 = 1 << 20
	// StorageWarnTypedStorageLiveParts and StorageWarnTypedStorageMutationParts
	// align with TreeDB's default typed-storage compaction threshold
	// (collections.DefaultTypedStorageCompactPartThreshold) so normal part churn
	// below TreeDB's compaction trigger does not emit noisy warnings.
	StorageWarnTypedStorageLiveParts     = collections.DefaultTypedStorageCompactPartThreshold
	StorageWarnTypedStorageMutationParts = collections.DefaultTypedStorageCompactPartThreshold

	// StorageWarnVMACount and StorageWarnVMARatio alert when Linux
	// /proc/self/maps VMA mappings approach vm.max_map_count.
	StorageWarnVMACount = 15000
	StorageWarnVMARatio = 0.50
	// StorageCritVMACount and StorageCritVMARatio escalate to critical before
	// hitting Linux's vm.max_map_count ceiling (commonly 65,530).
	StorageCritVMACount = 35000
	StorageCritVMARatio = 0.75

	// StorageWarnOpenFDRatio and StorageCritOpenFDRatio alert when open file
	// descriptors approach the process soft RLIMIT_NOFILE ceiling.
	StorageWarnOpenFDRatio = 0.65
	StorageCritOpenFDRatio = 0.85

	// StorageWarnSealedLeafLogFiles and StorageCritSealedLeafLogFiles are the
	// baseline thresholds for leaf_vlog/*.log generation counts on small DBs;
	// EffectiveSealedLeafLogThresholds scales them upward with LeafLogBytes so
	// healthy multi-GiB DBs packed at <= 128 MiB per leaf generation do not
	// emit false-positive warnings.
	StorageWarnSealedLeafLogFiles = 40
	StorageCritSealedLeafLogFiles = 80

	// StorageWarnConsecutivePlanErrors escalates to stale_compaction_plan_streak
	// when CompactStoragePlan fails consecutively across watchdog scans.
	StorageWarnConsecutivePlanErrors = 3
)

// ProcessResourceHealth captures process-level Linux /proc VMA and open FD
// pressure metrics used by the storage hygiene self-check watchdog.
type ProcessResourceHealth struct {
	Supported       bool    `json:"supported"`
	VMAMapCount     int     `json:"vma_map_count,omitempty"`
	VMAMaxMapCount  int     `json:"vma_max_map_count,omitempty"`
	VMAMapRatio     float64 `json:"vma_map_ratio,omitempty"`
	OpenFDCount     int     `json:"open_fd_count,omitempty"`
	SoftFDLimit     uint64  `json:"soft_fd_limit,omitempty"`
	OpenFDRatio     float64 `json:"open_fd_ratio,omitempty"`
	OpenFDExhausted bool    `json:"open_fd_exhausted,omitempty"`
}

var (
	processLimitsMu     sync.RWMutex
	processLimitsReader = ReadProcessResourceLimits
)

// CurrentProcessResourceLimits reads process VMA and open FD limits using the
// configured process limits reader (defaults to ReadProcessResourceLimits).
func CurrentProcessResourceLimits() ProcessResourceHealth {
	processLimitsMu.RLock()
	fn := processLimitsReader
	processLimitsMu.RUnlock()
	if fn == nil {
		return ProcessResourceHealth{Supported: false}
	}
	return fn()
}

// SetProcessLimitsReader replaces the package-level process limits reader and
// returns a restore function. Passing nil resets to ReadProcessResourceLimits.
// Intended for deterministic tests that must not flake on host ulimit or VMA counts.
func SetProcessLimitsReader(fn func() ProcessResourceHealth) func() {
	processLimitsMu.Lock()
	prev := processLimitsReader
	if fn == nil {
		processLimitsReader = ReadProcessResourceLimits
	} else {
		processLimitsReader = fn
	}
	processLimitsMu.Unlock()
	return func() {
		processLimitsMu.Lock()
		processLimitsReader = prev
		processLimitsMu.Unlock()
	}
}

func roundRatio4(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	return math.Round(v*10000) / 10000
}

func countLinesFile(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	var buf [32 * 1024]byte
	lines := 0
	nonEmpty := false
	var lastByte byte
	for {
		n, rErr := f.Read(buf[:])
		if n > 0 {
			chunk := buf[:n]
			lines += bytes.Count(chunk, []byte{'\n'})
			nonEmpty = true
			lastByte = chunk[n-1]
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return lines, rErr
		}
	}
	if nonEmpty && lastByte != '\n' {
		lines++
	}
	return lines, nil
}

func parseProcMaxOpenFilesSoftLimit(data []byte) (uint64, bool) {
	const prefix = "Max open files"
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(line, prefix))
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, false
		}
		if strings.EqualFold(fields[0], "unlimited") {
			return 0, false
		}
		soft, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil || soft == 0 {
			return 0, false
		}
		return soft, true
	}
	return 0, false
}

func isFDExhaustedErr(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE)
}

type procFSReader struct {
	countLines func(path string) (int, error)
	readFile   func(path string) ([]byte, error)
	readDir    func(path string) ([]os.DirEntry, error)
}

var defaultProcFSReader = procFSReader{
	countLines: countLinesFile,
	readFile:   os.ReadFile,
	readDir:    os.ReadDir,
}

func readProcResourceLimits(mapsPath, maxMapCountPath, fdDirPath, limitsPath string, excludeCensusFD bool) ProcessResourceHealth {
	return readProcResourceLimitsWithFS(mapsPath, maxMapCountPath, fdDirPath, limitsPath, excludeCensusFD, defaultProcFSReader)
}

func readProcResourceLimitsWithFS(mapsPath, maxMapCountPath, fdDirPath, limitsPath string, excludeCensusFD bool, fsReader procFSReader) ProcessResourceHealth {
	var h ProcessResourceHealth

	if mapsPath != "" {
		count, err := fsReader.countLines(mapsPath)
		if err == nil {
			h.Supported = true
			h.VMAMapCount = count
		} else if isFDExhaustedErr(err) {
			h.Supported = true
			h.OpenFDExhausted = true
		}
	}
	if maxMapCountPath != "" {
		raw, err := fsReader.readFile(maxMapCountPath)
		if err == nil {
			if maxCount, parseErr := strconv.Atoi(strings.TrimSpace(string(raw))); parseErr == nil && maxCount > 0 {
				h.VMAMaxMapCount = maxCount
			}
		} else if isFDExhaustedErr(err) {
			h.Supported = true
			h.OpenFDExhausted = true
		}
	}
	if h.VMAMapCount > 0 && h.VMAMaxMapCount > 0 {
		h.VMAMapRatio = roundRatio4(float64(h.VMAMapCount) / float64(h.VMAMaxMapCount))
	}

	if fdDirPath != "" {
		entries, err := fsReader.readDir(fdDirPath)
		if err == nil {
			h.Supported = true
			count := len(entries)
			if excludeCensusFD && count > 0 {
				count--
			}
			h.OpenFDCount = count
		} else if isFDExhaustedErr(err) {
			h.Supported = true
			h.OpenFDExhausted = true
		}
	}
	if limitsPath != "" {
		raw, err := fsReader.readFile(limitsPath)
		if err == nil {
			if soft, ok := parseProcMaxOpenFilesSoftLimit(raw); ok {
				h.SoftFDLimit = soft
			}
		} else if isFDExhaustedErr(err) {
			h.Supported = true
			h.OpenFDExhausted = true
		}
	}
	if h.OpenFDCount > 0 && h.SoftFDLimit > 0 {
		h.OpenFDRatio = roundRatio4(float64(h.OpenFDCount) / float64(h.SoftFDLimit))
	}
	if h.OpenFDExhausted && h.OpenFDRatio < 1.0 {
		h.OpenFDRatio = 1.0
	}

	return h
}

// OrphanedDirInfo describes an orphaned legacy or backup directory found under
// a TreeDB root or db/treedb subdirectory.
type OrphanedDirInfo struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	Reason    string `json:"reason"`
	SizeBytes int64  `json:"size_bytes"`
}

// StorageWarning represents one actionable storage hygiene warning across
// control-db or a mounted repository database.
type StorageWarning struct {
	Target     string  `json:"target"`
	Kind       string  `json:"kind"` // orphaned_dir | column_asset_segments | column_asset_gc_reclaimable | compact_storage_debt | compact_plan_error | sealed_leaf_generations | stale_compaction_plan_streak | vma_map_pressure | open_fd_pressure
	Severity   string  `json:"severity"`
	Path       string  `json:"path,omitempty"`
	Bytes      int64   `json:"bytes,omitempty"`
	Count      int     `json:"count,omitempty"`
	Ratio      float64 `json:"ratio,omitempty"`
	ObservedAt string  `json:"observed_at,omitempty"`
	Message    string  `json:"message"`
}

// BackgroundCompactionStats captures TreeDB background storage compaction
// worker telemetry exported via backenddb.DB.Stats().
type BackgroundCompactionStats struct {
	Enabled         bool   `json:"enabled"`
	IntervalMS      int64  `json:"interval_ms"`
	Runs            int64  `json:"runs"`
	Compactions     int64  `json:"compactions"`
	LastRunUnix     int64  `json:"last_run_unix,omitempty"`
	LastCompactUnix int64  `json:"last_compact_unix,omitempty"`
	LastErr         string `json:"last_err,omitempty"`
}

// ParseBackgroundCompactionStats parses treedb.bg_storage_compact.* metrics
// from a TreeDB stats map. It returns nil when treedb.bg_storage_compact.enabled
// is not present.
func ParseBackgroundCompactionStats(stats map[string]string) *BackgroundCompactionStats {
	rawEnabled, ok := stats["treedb.bg_storage_compact.enabled"]
	if !ok {
		return nil
	}
	out := &BackgroundCompactionStats{
		Enabled: strings.EqualFold(strings.TrimSpace(rawEnabled), "true"),
		LastErr: strings.TrimSpace(stats["treedb.bg_storage_compact.last_err"]),
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(stats["treedb.bg_storage_compact.interval_ms"]), 10, 64); err == nil {
		out.IntervalMS = v
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(stats["treedb.bg_storage_compact.runs"]), 10, 64); err == nil {
		out.Runs = v
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(stats["treedb.bg_storage_compact.compactions"]), 10, 64); err == nil {
		out.Compactions = v
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(stats["treedb.bg_storage_compact.last_run_unix"]), 10, 64); err == nil {
		out.LastRunUnix = v
	}
	if v, err := strconv.ParseInt(strings.TrimSpace(stats["treedb.bg_storage_compact.last_compact_unix"]), 10, 64); err == nil {
		out.LastCompactUnix = v
	}
	return out
}

// DBStorageHygiene summarizes on-disk storage breakdown, orphaned directories,
// column-asset segment health, CompactStoragePlan debt, and warnings for one DB.
type DBStorageHygiene struct {
	Target                       string                                             `json:"target"`
	DatabaseID                   string                                             `json:"database_id,omitempty"`
	RootDir                      string                                             `json:"root_dir,omitempty"`
	DBDir                        string                                             `json:"db_dir"`
	TotalBytes                   int64                                              `json:"total_bytes"`
	IndexDBBytes                 int64                                              `json:"index_db_bytes"`
	LeafLogBytes                 int64                                              `json:"leaf_vlog_bytes"`
	ValueLogBytes                int64                                              `json:"value_vlog_bytes"`
	ColumnAssetsBytes            int64                                              `json:"column_assets_bytes"`
	ColumnAssetSegmentFiles      int                                                `json:"column_asset_segment_files"`
	ReclaimableColumnSegments    int                                                `json:"reclaimable_column_segments"`
	ReclaimableColumnBytes       int64                                              `json:"reclaimable_column_bytes"`
	UnknownColumnSegments        int                                                `json:"unknown_column_segments,omitempty"`
	IncompleteColumnReachability int                                                `json:"incomplete_column_reachability,omitempty"`
	IncompleteColumnDetails      []store.IncompleteColumnReachabilityDetail         `json:"incomplete_column_details,omitempty"`
	HasCompactPlan               bool                                               `json:"has_compact_plan,omitempty"`
	CompactPlanMetadataFastPath  bool                                               `json:"compact_plan_metadata_fast_path,omitempty"`
	HasColumnAssetGC             bool                                               `json:"has_column_asset_gc,omitempty"`
	HasLeafVlogCount             bool                                               `json:"has_leaf_vlog_count,omitempty"`
	CompactReclaimableBytes      int64                                              `json:"compact_reclaimable_bytes"`
	CompactBloatRatio            float64                                            `json:"compact_bloat_ratio,omitempty"`
	LeafPackUnsupported          bool                                               `json:"leaf_pack_unsupported,omitempty"`
	SealedLeafLogFiles           int                                                `json:"sealed_leaf_log_files,omitempty"`
	ConsecutivePlanErrors        int                                                `json:"consecutive_plan_errors,omitempty"`
	CompactDebt                  backenddb.CompactStorageDebt                       `json:"compact_debt"`
	TypedStorageDebt             map[string]collections.TypedStorageCompactionStats `json:"typed_storage_debt,omitempty"`
	BackgroundCompaction         *BackgroundCompactionStats                         `json:"background_compaction,omitempty"`
	OrphanedDirs                 []OrphanedDirInfo                                  `json:"orphaned_dirs,omitempty"`
	Warnings                     []StorageWarning                                   `json:"warnings,omitempty"`
	Errors                       []string                                           `json:"errors,omitempty"`

	sealedLeafLogDir string
}

// StorageHygieneReport aggregates storage hygiene across control-db and all
// mounted repository databases.
type StorageHygieneReport struct {
	GeneratedAt        string                 `json:"generated_at"`
	TotalBytes         int64                  `json:"total_bytes"`
	TotalOrphanedBytes int64                  `json:"total_orphaned_bytes"`
	WarningCount       int                    `json:"warning_count"`
	ProcessHealth      *ProcessResourceHealth `json:"process_health,omitempty"`
	Databases          []DBStorageHygiene     `json:"databases"`
	Warnings           []StorageWarning       `json:"warnings"`
}

func matchOrphanedDirName(name string) (string, bool) {
	low := strings.ToLower(strings.TrimSpace(name))
	switch {
	case low == "maindb":
		return "legacy_maindb_dir", true
	case low == "dictdb":
		return "legacy_dictdb_dir", true
	case strings.Contains(low, ".bak"):
		return "backup_dir", true
	case strings.Contains(low, ".old"):
		return "old_dir", true
	case strings.Contains(low, ".tmp"):
		return "temp_dir", true
	default:
		return "", false
	}
}

func dirSizeBytesContext(ctx context.Context, dir string) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var total int64
	walkErr := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil || d.IsDir() {
			return nil
		}
		if info, infoErr := d.Info(); infoErr == nil {
			total += info.Size()
		}
		return nil
	})
	if walkErr != nil && ctx.Err() != nil {
		return total, ctx.Err()
	}
	return total, nil
}

func scanOrphanedDirsForDB(ctx context.Context, rootDir, dbDir string) ([]OrphanedDirInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nestedMainDB := store.IsLiveNestedMainDBLayout(dbDir)
	cleanDBDir := filepath.Clean(strings.TrimSpace(dbDir))
	liveProtected := make(map[string]struct{}, 2)
	scanDirs := []string{rootDir, dbDir}
	if nestedMainDB && cleanDBDir != "" && cleanDBDir != "." {
		liveMain := filepath.Clean(filepath.Join(cleanDBDir, "maindb"))
		liveDict := filepath.Clean(filepath.Join(cleanDBDir, "dictdb"))
		liveProtected[liveMain] = struct{}{}
		liveProtected[liveDict] = struct{}{}
		// Also inspect inside live maindb/ for orphaned backup/temp subdirectories.
		scanDirs = append(scanDirs, liveMain)
	}

	seenRoots := make(map[string]struct{}, len(scanDirs))
	seenPaths := make(map[string]struct{})
	var out []OrphanedDirInfo

	for _, rawDir := range scanDirs {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		cleanDir := filepath.Clean(strings.TrimSpace(rawDir))
		if cleanDir == "" || cleanDir == "." {
			continue
		}
		if _, dup := seenRoots[cleanDir]; dup {
			continue
		}
		seenRoots[cleanDir] = struct{}{}

		entries, err := os.ReadDir(cleanDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return out, err
			}
			if !entry.IsDir() {
				continue
			}
			reason, ok := matchOrphanedDirName(entry.Name())
			if !ok {
				continue
			}
			fullPath := filepath.Clean(filepath.Join(cleanDir, entry.Name()))
			if _, live := liveProtected[fullPath]; live {
				continue
			}
			if _, dup := seenPaths[fullPath]; dup {
				continue
			}
			seenPaths[fullPath] = struct{}{}
			sz, szErr := dirSizeBytesContext(ctx, fullPath)
			if szErr != nil {
				return out, szErr
			}
			out = append(out, OrphanedDirInfo{
				Path:      fullPath,
				Name:      entry.Name(),
				Reason:    reason,
				SizeBytes: sz,
			})
		}
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path
	})
	return out, nil
}

func pathWithinDir(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func resolveLeafVlogDir(dbDir string) (string, bool, error) {
	cleanDir := filepath.Clean(strings.TrimSpace(dbDir))
	if cleanDir == "" || cleanDir == "." {
		return "", false, nil
	}
	var candidates []string
	if store.IsLiveNestedMainDBLayout(cleanDir) {
		candidates = []string{filepath.Join(cleanDir, "maindb", "leaf_vlog")}
	} else {
		candidates = []string{
			filepath.Join(cleanDir, "leaf_vlog"),
			filepath.Join(cleanDir, "treedb", "leaf_vlog"),
		}
	}
	var firstStatErr error
	var firstErrPath string
	for _, cand := range candidates {
		info, err := os.Stat(cand)
		if err == nil {
			if info.IsDir() {
				return cand, true, nil
			}
			if firstStatErr == nil {
				firstStatErr = fmt.Errorf("%s is not a directory", cand)
				firstErrPath = cand
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) && firstStatErr == nil {
			firstStatErr = err
			firstErrPath = cand
		}
	}
	if firstStatErr != nil {
		return firstErrPath, false, firstStatErr
	}
	return filepath.Join(cleanDir, "leaf_vlog"), false, nil
}

func countSealedLeafLogFiles(dbDir string) (int, string, error) {
	leafDir, exists, statErr := resolveLeafVlogDir(dbDir)
	if statErr != nil {
		return 0, leafDir, statErr
	}
	if leafDir == "" || !exists {
		return 0, leafDir, nil
	}
	entries, err := os.ReadDir(leafDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, leafDir, nil
		}
		return 0, leafDir, err
	}
	count := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(strings.ToLower(e.Name()), ".log") {
			count++
		}
	}
	return count, leafDir, nil
}

func formatBytesMiB(n int64) string {
	mib := float64(n) / (1024.0 * 1024.0)
	if mib >= 10.0 {
		return fmt.Sprintf("%.1f MiB", mib)
	}
	if n >= 1024 {
		return fmt.Sprintf("%.2f MiB", mib)
	}
	return fmt.Sprintf("%d B", n)
}

func formatIncompleteColumnDetails(details []store.IncompleteColumnReachabilityDetail) string {
	if len(details) == 0 {
		return ""
	}
	sorted := make([]store.IncompleteColumnReachabilityDetail, len(details))
	copy(sorted, details)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Collection < sorted[j].Collection
	})

	const maxShownSegs = 8
	parts := make([]string, 0, len(sorted))
	for _, d := range sorted {
		col := strings.TrimSpace(d.Collection)
		if col == "" {
			col = "<unknown>"
		}
		if len(d.Segments) == 0 {
			if d.UnknownSegments > 0 {
				parts = append(parts, fmt.Sprintf("%s (%d unknown)", col, d.UnknownSegments))
			} else {
				parts = append(parts, col)
			}
			continue
		}
		labels := make([]string, 0, len(d.Segments))
		for _, seg := range d.Segments {
			switch {
			case strings.TrimSpace(seg.Path) != "":
				labels = append(labels, seg.Path)
			case seg.FileID > 0:
				labels = append(labels, fmt.Sprintf("id=%d", seg.FileID))
			}
		}
		if len(labels) == 0 {
			if d.UnknownSegments > 0 {
				parts = append(parts, fmt.Sprintf("%s (%d unknown)", col, d.UnknownSegments))
			} else {
				parts = append(parts, col)
			}
			continue
		}
		sort.Strings(labels)
		totalCount := len(labels)
		if d.UnknownSegments > totalCount {
			totalCount = d.UnknownSegments
		}
		if len(labels) > maxShownSegs {
			rem := totalCount - maxShownSegs
			labels = append(labels[:maxShownSegs], fmt.Sprintf("+%d more", rem))
		} else if totalCount > len(labels) {
			labels = append(labels, fmt.Sprintf("+%d more", totalCount-len(labels)))
		}
		parts = append(parts, fmt.Sprintf("%s: %s", col, strings.Join(labels, ", ")))
	}
	if len(parts) == 0 {
		return ""
	}
	return " [" + strings.Join(parts, "; ") + "]"
}

// EffectiveSealedLeafLogThresholds returns byte-aware (warning, critical)
// thresholds for sealed leaf_vlog/*.log file counts. With TreeDB's <= 128 MiB
// packed leaf generation cap, a healthy multi-GiB DB naturally holds ~1 file
// per 128 MiB of LeafLogBytes; scaling by LeafLogBytes prevents false-positive
// warnings on clean large DBs while still flagging small-file fragmentation
// and preserving the exact static 40/80 floor for small or unknown-size DBs.
func EffectiveSealedLeafLogThresholds(leafLogBytes int64) (warnThresh, critThresh int) {
	warnThresh = StorageWarnSealedLeafLogFiles
	critThresh = StorageCritSealedLeafLogFiles
	if leafLogBytes <= 0 {
		return warnThresh, critThresh
	}
	if scaledWarn := leafLogBytes/(96<<20) + 16; scaledWarn > int64(warnThresh) {
		if scaledWarn > math.MaxInt {
			warnThresh = math.MaxInt
		} else {
			warnThresh = int(scaledWarn)
		}
	}
	if scaledCrit := leafLogBytes/(64<<20) + 32; scaledCrit > int64(critThresh) {
		if scaledCrit > math.MaxInt {
			critThresh = math.MaxInt
		} else {
			critThresh = int(scaledCrit)
		}
	}
	if critThresh < warnThresh {
		critThresh = warnThresh
	}
	return warnThresh, critThresh
}

func evaluateDBStorageWarnings(db *DBStorageHygiene) {
	if db == nil {
		return
	}
	db.Warnings = nil

	for _, orph := range db.OrphanedDirs {
		db.Warnings = append(db.Warnings, StorageWarning{
			Target:   db.Target,
			Kind:     "orphaned_dir",
			Severity: "warning",
			Path:     orph.Path,
			Bytes:    orph.SizeBytes,
			Message:  fmt.Sprintf("%s: orphaned %s %q (%s) at %s", db.Target, orph.Reason, orph.Name, formatBytesMiB(orph.SizeBytes), orph.Path),
		})
	}

	if db.ColumnAssetSegmentFiles > StorageWarnColumnAssetSegmentFiles {
		db.Warnings = append(db.Warnings, StorageWarning{
			Target:   db.Target,
			Kind:     "column_asset_segments",
			Severity: "warning",
			Path:     filepath.Join(db.DBDir, "column_assets"),
			Bytes:    db.ColumnAssetsBytes,
			Count:    db.ColumnAssetSegmentFiles,
			Message:  fmt.Sprintf("%s: column_assets has %d segment files (> %d threshold, %s)", db.Target, db.ColumnAssetSegmentFiles, StorageWarnColumnAssetSegmentFiles, formatBytesMiB(db.ColumnAssetsBytes)),
		})
	}

	leafPath := db.sealedLeafLogDir
	if leafPath == "" {
		leafPath, _, _ = resolveLeafVlogDir(db.DBDir)
	}
	warnLeafThresh, critLeafThresh := EffectiveSealedLeafLogThresholds(db.LeafLogBytes)
	if db.SealedLeafLogFiles >= warnLeafThresh {
		severity := "warning"
		threshold := warnLeafThresh
		if db.SealedLeafLogFiles >= critLeafThresh {
			severity = "critical"
			threshold = critLeafThresh
		}
		db.Warnings = append(db.Warnings, StorageWarning{
			Target:   db.Target,
			Kind:     "sealed_leaf_generations",
			Severity: severity,
			Path:     leafPath,
			Bytes:    db.LeafLogBytes,
			Count:    db.SealedLeafLogFiles,
			Message:  fmt.Sprintf("%s: leaf_vlog has %d .log generation files (>= %d %s threshold, %s)", db.Target, db.SealedLeafLogFiles, threshold, severity, formatBytesMiB(db.LeafLogBytes)),
		})
	}
	for _, errMsg := range db.Errors {
		if strings.HasPrefix(errMsg, "leaf_vlog_scan:") {
			db.Warnings = append(db.Warnings, StorageWarning{
				Target:   db.Target,
				Kind:     "leaf_vlog_scan_error",
				Severity: "warning",
				Path:     leafPath,
				Message:  fmt.Sprintf("%s: failed to inspect leaf_vlog directory (%s)", db.Target, errMsg),
			})
			break
		}
	}

	if db.UnknownColumnSegments > 0 || db.IncompleteColumnReachability > 0 {
		count := db.UnknownColumnSegments
		detailSuffix := formatIncompleteColumnDetails(db.IncompleteColumnDetails)
		var msg string
		if db.UnknownColumnSegments > 0 {
			msg = fmt.Sprintf("%s: column_assets reachability incomplete across %d collection(s) (%d unknown segment(s))%s; ColumnAssetGC is fail-closed until evacuated", db.Target, db.IncompleteColumnReachability, db.UnknownColumnSegments, detailSuffix)
		} else {
			count = db.IncompleteColumnReachability
			msg = fmt.Sprintf("%s: column_assets reachability incomplete across %d collection(s) (missing/uncertain/out-of-bounds refs or unconvertible pins)%s; ColumnAssetGC is fail-closed", db.Target, db.IncompleteColumnReachability, detailSuffix)
		}
		db.Warnings = append(db.Warnings, StorageWarning{
			Target:   db.Target,
			Kind:     "column_reachability_incomplete",
			Severity: "critical",
			Path:     filepath.Join(db.DBDir, "column_assets"),
			Count:    count,
			Message:  msg,
		})
	}

	if db.ReclaimableColumnSegments > 0 && db.ReclaimableColumnBytes >= StorageWarnColumnAssetReclaimBytes {
		db.Warnings = append(db.Warnings, StorageWarning{
			Target:   db.Target,
			Kind:     "column_asset_gc_reclaimable",
			Severity: "warning",
			Path:     filepath.Join(db.DBDir, "column_assets"),
			Bytes:    db.ReclaimableColumnBytes,
			Count:    db.ReclaimableColumnSegments,
			Message:  fmt.Sprintf("%s: ColumnAssetGC dry-run found %d reclaimable segment(s) (%s, possible multi-generation HNSW pinning)", db.Target, db.ReclaimableColumnSegments, formatBytesMiB(db.ReclaimableColumnBytes)),
		})
	}

	if len(db.TypedStorageDebt) > 0 {
		colNames := make([]string, 0, len(db.TypedStorageDebt))
		for name := range db.TypedStorageDebt {
			colNames = append(colNames, name)
		}
		sort.Strings(colNames)
		for _, colName := range colNames {
			ts := db.TypedStorageDebt[colName]
			if !ts.Enabled {
				continue
			}
			if ts.RemainingPartCompactionDebt &&
				(ts.LivePartsBefore > StorageWarnTypedStorageLiveParts || ts.MutationPartsBefore > StorageWarnTypedStorageMutationParts) {
				db.Warnings = append(db.Warnings, StorageWarning{
					Target:   db.Target,
					Kind:     "typed_storage_part_fragmentation",
					Severity: "warning",
					Path:     filepath.Join(db.DBDir, "column_assets", colName),
					Count:    ts.LivePartsBefore,
					Message:  fmt.Sprintf("%s: typed-storage collection %q has %d live parts (%d mutation parts) exceeding compaction threshold", db.Target, colName, ts.LivePartsBefore, ts.MutationPartsBefore),
				})
			}
			if ts.RemainingRewriteSegments > 0 && ts.RemainingRewriteBytes >= StorageWarnColumnAssetReclaimBytes {
				db.Warnings = append(db.Warnings, StorageWarning{
					Target:   db.Target,
					Kind:     "column_asset_rewrite_reclaimable",
					Severity: "warning",
					Path:     filepath.Join(db.DBDir, "column_assets", colName),
					Bytes:    ts.RemainingRewriteBytes,
					Count:    ts.RemainingRewriteSegments,
					Message:  fmt.Sprintf("%s: typed-storage collection %q has %d mixed segment(s) with %s rewrite-reclaimable bytes", db.Target, colName, ts.RemainingRewriteSegments, formatBytesMiB(ts.RemainingRewriteBytes)),
				})
			}
		}
	}

	coreBytes := db.IndexDBBytes + db.LeafLogBytes + db.ValueLogBytes
	if coreBytes <= 0 {
		coreBytes = db.TotalBytes - db.ColumnAssetsBytes
	}
	var bloatRatio float64
	if db.CompactReclaimableBytes > 0 && coreBytes > 0 {
		liveBytes := coreBytes - db.CompactReclaimableBytes
		if liveBytes <= 0 {
			bloatRatio = 999.0
		} else {
			bloatRatio = math.Round((float64(coreBytes)/float64(liveBytes))*100) / 100
			if bloatRatio > 999.0 {
				bloatRatio = 999.0
			}
		}
	}
	db.CompactBloatRatio = bloatRatio

	if (db.CompactReclaimableBytes >= StorageWarnCompactDebtBytes && bloatRatio >= StorageWarnCompactDebtMinBloatRatio) ||
		db.CompactReclaimableBytes >= StorageWarnCompactDebtAbsBytes ||
		(db.CompactReclaimableBytes >= StorageWarnCompactBloatMinDeadBytes && bloatRatio > StorageWarnCompactBloatRatio) {
		db.Warnings = append(db.Warnings, StorageWarning{
			Target:   db.Target,
			Kind:     "compact_storage_debt",
			Severity: "warning",
			Path:     db.DBDir,
			Bytes:    db.CompactReclaimableBytes,
			Ratio:    bloatRatio,
			Message:  fmt.Sprintf("%s: CompactStoragePlan reports %s reclaimable debt (%.2fx bloat ratio)", db.Target, formatBytesMiB(db.CompactReclaimableBytes), bloatRatio),
		})
	} else if db.TotalBytes >= 128<<20 {
		for _, errMsg := range db.Errors {
			if strings.HasPrefix(errMsg, "compact_storage_plan:") {
				db.Warnings = append(db.Warnings, StorageWarning{
					Target:   db.Target,
					Kind:     "compact_plan_error",
					Severity: "warning",
					Path:     db.DBDir,
					Bytes:    db.TotalBytes,
					Message:  fmt.Sprintf("%s: on-disk size is %s and CompactStoragePlan failed (%s)", db.Target, formatBytesMiB(db.TotalBytes), errMsg),
				})
				break
			}
		}
	}
	if len(db.Warnings) > 0 {
		obs := time.Now().UTC().Format(time.RFC3339)
		for i := range db.Warnings {
			if db.Warnings[i].ObservedAt == "" {
				db.Warnings[i].ObservedAt = obs
			}
		}
	}
}

// InspectStorageHygiene inspects control-db's on-disk footprint, orphaned
// legacy/backup directories, column_assets segment count, and CompactStoragePlan
// debt without mutating storage or acquiring c.mu.Lock().
func (c *ControlStore) InspectStorageHygiene(ctx context.Context) DBStorageHygiene {
	if c == nil {
		return DBStorageHygiene{Target: "control-db"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rootDir := filepath.Clean(c.dir)
	dbDir := filepath.Join(rootDir, "db")
	usage, usageErr := store.ScanDBDirStorageUsageContext(ctx, dbDir)
	if usageErr != nil {
		return DBStorageHygiene{Target: "control-db", RootDir: rootDir, DBDir: dbDir, Errors: []string{"dir_scan: " + usageErr.Error()}}
	}
	orphans, orphErr := scanOrphanedDirsForDB(ctx, rootDir, dbDir)

	totalBytes := usage.TotalBytes
	for _, o := range orphans {
		if !pathWithinDir(o.Path, dbDir) {
			totalBytes += o.SizeBytes
		}
	}

	sealedLeafLogs, sealedLeafDir, leafErr := countSealedLeafLogFiles(dbDir)

	out := DBStorageHygiene{
		Target:                  "control-db",
		DatabaseID:              "aux:control-db",
		RootDir:                 rootDir,
		DBDir:                   dbDir,
		TotalBytes:              totalBytes,
		IndexDBBytes:            usage.IndexDBBytes,
		LeafLogBytes:            usage.LeafLogBytes,
		ValueLogBytes:           usage.ValueLogBytes,
		ColumnAssetsBytes:       usage.ColumnAssetsBytes,
		ColumnAssetSegmentFiles: usage.ColumnAssetSegmentFiles,
		HasLeafVlogCount:        leafErr == nil,
		SealedLeafLogFiles:      sealedLeafLogs,
		OrphanedDirs:            orphans,
		sealedLeafLogDir:        sealedLeafDir,
	}
	if orphErr != nil {
		out.Errors = append(out.Errors, "orphan_scan: "+orphErr.Error())
	}
	if leafErr != nil {
		out.Errors = append(out.Errors, "leaf_vlog_scan: "+leafErr.Error())
	}

	c.mu.RLock()
	if !c.closed && c.backend != nil && ctx.Err() == nil {
		out.BackgroundCompaction = ParseBackgroundCompactionStats(c.backend.Stats())
	}
	if !c.closed && c.manager != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if orphErr == nil {
				out.Errors = append(out.Errors, ctxErr.Error())
			}
		} else {
			plan, err := c.manager.CompactStoragePlan(ctx, store.CompactStoragePlanOptionsForHygiene(usage.TotalBytes))
			if err != nil {
				out.Errors = append(out.Errors, "compact_storage_plan: "+err.Error())
			} else {
				out.HasCompactPlan = true
				out.CompactPlanMetadataFastPath = plan.Storage.Audit.MetadataFastPath
				out.LeafPackUnsupported = c.leafPackUnsupported.Load()
				out.CompactDebt = plan.Storage.RemainingDebt
				reclaimable := store.CompactStorageDebtBytes(plan.Storage.RemainingDebt)
				if out.LeafPackUnsupported && plan.Storage.RemainingDebt.LeafPackBytes > 0 {
					reclaimable -= plan.Storage.RemainingDebt.LeafPackBytes
					if reclaimable < 0 {
						reclaimable = 0
					}
				}
				out.CompactReclaimableBytes = reclaimable
			}
		}
	}
	c.mu.RUnlock()

	evaluateDBStorageWarnings(&out)
	return out
}

// InspectStoreStorageHygiene inspects one mounted repository (or global-memory)
// Store for orphaned legacy/backup dirs, column_assets fragmentation, dry-run
// ColumnAssetGC reclaimable bytes, and CompactStoragePlan debt.
func InspectStoreStorageHygiene(ctx context.Context, target string, st *store.Store) DBStorageHygiene {
	if st == nil {
		return DBStorageHygiene{Target: target}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return InspectStorageHygieneSnapshot(ctx, target, st.InspectStorageHygiene(ctx))
}

// InspectStorageHygieneSnapshot converts a store.StorageHygieneSnapshot (from a
// repo Store, global-memory Store, or dedicated TraceStore) into a full
// DBStorageHygiene report including orphaned-dir scans and warning evaluation.
func InspectStorageHygieneSnapshot(ctx context.Context, target string, snap store.StorageHygieneSnapshot) DBStorageHygiene {
	if ctx == nil {
		ctx = context.Background()
	}
	var orphans []OrphanedDirInfo
	var orphErr error
	if ctx.Err() != nil {
		orphErr = ctx.Err()
	} else {
		orphans, orphErr = scanOrphanedDirsForDB(ctx, snap.DataDir, snap.DBDir)
	}

	totalBytes := snap.TotalBytes
	for _, o := range orphans {
		if !pathWithinDir(o.Path, snap.DBDir) {
			totalBytes += o.SizeBytes
		}
	}

	var (
		sealedLeafLogs int
		sealedLeafDir  string
		leafErr        error
		hasLeafVlogCnt bool
	)
	if ctx.Err() == nil {
		leafBase := strings.TrimSpace(snap.DBDir)
		if leafBase == "" {
			leafBase = strings.TrimSpace(snap.DataDir)
		}
		sealedLeafLogs, sealedLeafDir, leafErr = countSealedLeafLogFiles(leafBase)
		hasLeafVlogCnt = leafErr == nil
	}

	out := DBStorageHygiene{
		Target:                       target,
		RootDir:                      filepath.Clean(snap.DataDir),
		DBDir:                        filepath.Clean(snap.DBDir),
		TotalBytes:                   totalBytes,
		IndexDBBytes:                 snap.IndexDBBytes,
		LeafLogBytes:                 snap.LeafLogBytes,
		ValueLogBytes:                snap.ValueLogBytes,
		ColumnAssetsBytes:            snap.ColumnAssetsBytes,
		ColumnAssetSegmentFiles:      snap.ColumnAssetSegmentFiles,
		ReclaimableColumnSegments:    snap.ReclaimableColumnSegments,
		ReclaimableColumnBytes:       snap.ReclaimableColumnBytes,
		UnknownColumnSegments:        snap.UnknownColumnSegments,
		IncompleteColumnReachability: snap.IncompleteColumnReachability,
		IncompleteColumnDetails:      snap.IncompleteColumnDetails,
		HasCompactPlan:               snap.HasCompactPlan && snap.CompactPlanError == "",
		CompactPlanMetadataFastPath:  snap.CompactPlanMetadataFastPath,
		HasColumnAssetGC:             snap.ScanError == "" && snap.ColumnAssetGCError == "" && (snap.HasCompactPlan || snap.CompactPlanError != ""),
		HasLeafVlogCount:             hasLeafVlogCnt,
		CompactReclaimableBytes:      snap.CompactReclaimableBytes,
		LeafPackUnsupported:          snap.LeafPackUnsupported,
		SealedLeafLogFiles:           sealedLeafLogs,
		CompactDebt:                  snap.CompactDebt,
		TypedStorageDebt:             snap.TypedStorageDebt,
		BackgroundCompaction:         ParseBackgroundCompactionStats(snap.BGCompactStats),
		OrphanedDirs:                 orphans,
		sealedLeafLogDir:             sealedLeafDir,
	}
	if snap.ScanError != "" {
		out.Errors = append(out.Errors, "dir_scan: "+snap.ScanError)
	}
	if orphErr != nil {
		out.Errors = append(out.Errors, "orphan_scan: "+orphErr.Error())
	}
	if leafErr != nil {
		out.Errors = append(out.Errors, "leaf_vlog_scan: "+leafErr.Error())
	}
	if snap.ColumnAssetGCError != "" {
		out.Errors = append(out.Errors, "column_asset_gc: "+snap.ColumnAssetGCError)
	}
	if snap.CompactPlanError != "" {
		out.Errors = append(out.Errors, "compact_storage_plan: "+snap.CompactPlanError)
	} else if ctx.Err() != nil {
		out.Errors = append(out.Errors, ctx.Err().Error())
	}
	evaluateDBStorageWarnings(&out)
	return out
}

// InspectDirStorageHygiene performs a filesystem-only hygiene inspection when a
// repository's Store handle is temporarily unavailable (e.g., during startup).
func InspectDirStorageHygiene(target, rootDir, dbDir string) DBStorageHygiene {
	return InspectDirStorageHygieneContext(context.Background(), target, rootDir, dbDir)
}

// InspectDirStorageHygieneContext performs a context-aware filesystem-only
// hygiene inspection when a repository's Store handle is temporarily unavailable.
func InspectDirStorageHygieneContext(ctx context.Context, target, rootDir, dbDir string) DBStorageHygiene {
	if ctx == nil {
		ctx = context.Background()
	}
	usage, usageErr := store.ScanDBDirStorageUsageContext(ctx, dbDir)
	if usageErr != nil {
		return DBStorageHygiene{
			Target:  target,
			RootDir: filepath.Clean(rootDir),
			DBDir:   filepath.Clean(dbDir),
			Errors:  []string{"dir_scan: " + usageErr.Error()},
		}
	}
	orphans, orphErr := scanOrphanedDirsForDB(ctx, rootDir, dbDir)
	totalBytes := usage.TotalBytes
	for _, o := range orphans {
		if !pathWithinDir(o.Path, dbDir) {
			totalBytes += o.SizeBytes
		}
	}
	sealedLeafLogs, sealedLeafDir, leafErr := countSealedLeafLogFiles(dbDir)
	out := DBStorageHygiene{
		Target:                  target,
		RootDir:                 filepath.Clean(rootDir),
		DBDir:                   filepath.Clean(dbDir),
		TotalBytes:              totalBytes,
		IndexDBBytes:            usage.IndexDBBytes,
		LeafLogBytes:            usage.LeafLogBytes,
		ValueLogBytes:           usage.ValueLogBytes,
		ColumnAssetsBytes:       usage.ColumnAssetsBytes,
		ColumnAssetSegmentFiles: usage.ColumnAssetSegmentFiles,
		HasLeafVlogCount:        leafErr == nil,
		SealedLeafLogFiles:      sealedLeafLogs,
		OrphanedDirs:            orphans,
		sealedLeafLogDir:        sealedLeafDir,
	}
	if orphErr != nil {
		out.Errors = append(out.Errors, "orphan_scan: "+orphErr.Error())
	}
	if leafErr != nil {
		out.Errors = append(out.Errors, "leaf_vlog_scan: "+leafErr.Error())
	}
	evaluateDBStorageWarnings(&out)
	return out
}

// AggregateStorageHygiene merges individual database hygiene reports into a
// deterministic fleet-wide StorageHygieneReport.
func AggregateStorageHygiene(dbs ...DBStorageHygiene) *StorageHygieneReport {
	rep := &StorageHygieneReport{
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Databases:   make([]DBStorageHygiene, 0, len(dbs)),
		Warnings:    make([]StorageWarning, 0),
	}
	for _, db := range dbs {
		if db.Target == "" && db.DBDir == "" {
			continue
		}
		if len(db.Warnings) > 0 {
			db.Warnings = append([]StorageWarning(nil), db.Warnings...)
		}
		rep.Databases = append(rep.Databases, db)
	}
	sort.Slice(rep.Databases, func(i, j int) bool {
		if rep.Databases[i].Target == "control-db" && rep.Databases[j].Target != "control-db" {
			return true
		}
		if rep.Databases[j].Target == "control-db" && rep.Databases[i].Target != "control-db" {
			return false
		}
		if rep.Databases[i].Target != rep.Databases[j].Target {
			return rep.Databases[i].Target < rep.Databases[j].Target
		}
		if rep.Databases[i].DatabaseID != rep.Databases[j].DatabaseID {
			return rep.Databases[i].DatabaseID < rep.Databases[j].DatabaseID
		}
		return rep.Databases[i].DBDir < rep.Databases[j].DBDir
	})
	for _, db := range rep.Databases {
		rep.TotalBytes += db.TotalBytes
		for _, o := range db.OrphanedDirs {
			rep.TotalOrphanedBytes += o.SizeBytes
		}
		rep.Warnings = append(rep.Warnings, db.Warnings...)
	}
	rep.WarningCount = len(rep.Warnings)
	return rep
}

// EvaluateProcessResourceWarnings evaluates Linux VMA and open FD resource
// pressure thresholds against h and returns any actionable StorageWarnings.
func EvaluateProcessResourceWarnings(h ProcessResourceHealth, observedAt string) []StorageWarning {
	if !h.Supported {
		return nil
	}
	obs := strings.TrimSpace(observedAt)
	if obs == "" {
		obs = time.Now().UTC().Format(time.RFC3339)
	}

	var warnings []StorageWarning

	vmaRatio := h.VMAMapRatio
	if h.VMAMapCount > 0 && h.VMAMaxMapCount > 0 {
		vmaRatio = float64(h.VMAMapCount) / float64(h.VMAMaxMapCount)
	}
	var vmaSeverity string
	switch {
	case h.VMAMapCount >= StorageCritVMACount || vmaRatio >= StorageCritVMARatio:
		vmaSeverity = "critical"
	case h.VMAMapCount >= StorageWarnVMACount || vmaRatio >= StorageWarnVMARatio:
		vmaSeverity = "warning"
	}
	if vmaSeverity != "" {
		msg := fmt.Sprintf("process: /proc/self/maps has %d VMAs (%.1f%% of vm.max_map_count=%d)", h.VMAMapCount, vmaRatio*100, h.VMAMaxMapCount)
		if h.VMAMaxMapCount <= 0 {
			msg = fmt.Sprintf("process: /proc/self/maps has %d VMAs (ratio=%.2f)", h.VMAMapCount, vmaRatio)
		}
		warnings = append(warnings, StorageWarning{
			Target:     "process",
			Kind:       "vma_map_pressure",
			Severity:   vmaSeverity,
			Path:       "/proc/self/maps",
			Count:      h.VMAMapCount,
			Ratio:      roundRatio4(vmaRatio),
			ObservedAt: obs,
			Message:    msg,
		})
	}

	fdRatio := h.OpenFDRatio
	if h.OpenFDCount > 0 && h.SoftFDLimit > 0 {
		fdRatio = float64(h.OpenFDCount) / float64(h.SoftFDLimit)
	}
	if h.OpenFDExhausted && fdRatio < 1.0 {
		fdRatio = 1.0
	}
	var fdSeverity string
	switch {
	case h.OpenFDExhausted || fdRatio >= StorageCritOpenFDRatio:
		fdSeverity = "critical"
	case fdRatio >= StorageWarnOpenFDRatio:
		fdSeverity = "warning"
	}
	if fdSeverity != "" {
		var msg string
		switch {
		case h.OpenFDExhausted && h.SoftFDLimit > 0:
			msg = fmt.Sprintf("process: open FD limit exhausted (EMFILE/ENFILE reading /proc/self; soft RLIMIT_NOFILE=%d)", h.SoftFDLimit)
		case h.OpenFDExhausted:
			msg = "process: open FD limit exhausted (EMFILE/ENFILE reading /proc/self)"
		case h.SoftFDLimit > 0:
			msg = fmt.Sprintf("process: /proc/self/fd has %d open FDs (%.1f%% of soft RLIMIT_NOFILE=%d)", h.OpenFDCount, fdRatio*100, h.SoftFDLimit)
		default:
			msg = fmt.Sprintf("process: /proc/self/fd open FD ratio=%.2f (count=%d)", fdRatio, h.OpenFDCount)
		}
		warnings = append(warnings, StorageWarning{
			Target:     "process",
			Kind:       "open_fd_pressure",
			Severity:   fdSeverity,
			Path:       "/proc/self/fd",
			Count:      h.OpenFDCount,
			Ratio:      roundRatio4(fdRatio),
			ObservedAt: obs,
			Message:    msg,
		})
	}

	return warnings
}

// ApplyProcessResourceHealth attaches health to report and updates process-level
// VMA/FD pressure warnings idempotently.
func ApplyProcessResourceHealth(report *StorageHygieneReport, health ProcessResourceHealth, observedAt string) {
	if report == nil {
		return
	}
	hCopy := health
	report.ProcessHealth = &hCopy

	filtered := make([]StorageWarning, 0, len(report.Warnings))
	for _, w := range report.Warnings {
		if w.Target == "process" && (w.Kind == "vma_map_pressure" || w.Kind == "open_fd_pressure") {
			continue
		}
		filtered = append(filtered, w)
	}
	report.Warnings = filtered

	obs := strings.TrimSpace(observedAt)
	if obs == "" {
		obs = report.GeneratedAt
	}
	if obs == "" {
		obs = time.Now().UTC().Format(time.RFC3339)
	}
	if procWarnings := EvaluateProcessResourceWarnings(hCopy, obs); len(procWarnings) > 0 {
		report.Warnings = append(report.Warnings, procWarnings...)
	}
	report.WarningCount = len(report.Warnings)
}

// HasCompactPlanError reports whether db recorded a CompactStoragePlan failure
// during its hygiene inspection.
func HasCompactPlanError(db DBStorageHygiene) bool {
	for _, errMsg := range db.Errors {
		if strings.HasPrefix(errMsg, "compact_storage_plan:") {
			return true
		}
	}
	return false
}

// HasDirScanError reports whether db recorded a dir_scan error before storage
// inspection could complete.
func HasDirScanError(db DBStorageHygiene) bool {
	for _, errMsg := range db.Errors {
		if strings.HasPrefix(errMsg, "dir_scan:") {
			return true
		}
	}
	return false
}

// HasOrphanScanError reports whether db recorded an orphan_scan error during
// hygiene inspection.
func HasOrphanScanError(db DBStorageHygiene) bool {
	for _, errMsg := range db.Errors {
		if strings.HasPrefix(errMsg, "orphan_scan:") {
			return true
		}
	}
	return false
}

// StorageHygieneStreakKey returns a collision-free identity key for per-DB
// watchdog streak tracking. When DBStorageHygiene.DatabaseID is populated
// (e.g. "aux:traces-db" vs "repo:traces-db"), it is used directly; otherwise a
// cleaned DBDir disambiguates distinct databases sharing a Target display name.
func StorageHygieneStreakKey(db DBStorageHygiene) string {
	if id := strings.TrimSpace(db.DatabaseID); id != "" {
		return id
	}
	target := strings.TrimSpace(db.Target)
	cleanDir := filepath.Clean(strings.TrimSpace(db.DBDir))
	if cleanDir != "" && cleanDir != "." {
		if target == "" {
			return cleanDir
		}
		return target + "\x00" + cleanDir
	}
	return target
}

func lookupPlanErrorStreak(streaks map[string]int, db DBStorageHygiene) int {
	if len(streaks) == 0 {
		return 0
	}
	key := StorageHygieneStreakKey(db)
	if v, ok := streaks[key]; ok {
		return v
	}
	if strings.TrimSpace(db.DatabaseID) == "" && db.Target != "" {
		return streaks[db.Target]
	}
	return 0
}

// UpdateConsecutivePlanErrorStreaks computes updated per-database consecutive
// compact_storage_plan error counts from a completed fleet hygiene scan.
// Targets increment on compact_storage_plan errors, reset to 0 ONLY when a
// compaction plan actually succeeded (HasCompactPlan == true), preserve prior
// streaks when planning was skipped (e.g. ColumnAssetGC budget exhaustion or
// dir_scan abort), and prune targets removed from the fleet.
func UpdateConsecutivePlanErrorStreaks(prev map[string]int, dbs []DBStorageHygiene) map[string]int {
	next := make(map[string]int, len(dbs))
	for _, db := range dbs {
		key := StorageHygieneStreakKey(db)
		if key == "" {
			continue
		}
		if HasCompactPlanError(db) {
			next[key] = prev[key] + 1
			continue
		}
		if db.HasCompactPlan {
			continue
		}
		if prev[key] > 0 {
			next[key] = prev[key]
		}
	}
	return next
}

// UpdateConsecutivePlanErrorStreaksPartial updates per-database consecutive
// compact_storage_plan error counts from a partial fleet scan (e.g. when a
// fleet timeout interrupts scanning before all targets are visited). Observed
// targets increment on compact_storage_plan errors and reset ONLY when a
// compaction plan actually succeeded (HasCompactPlan == true); unobserved
// targets and targets where planning was skipped preserve their prior streaks.
func UpdateConsecutivePlanErrorStreaksPartial(prev map[string]int, observed []DBStorageHygiene) map[string]int {
	next := make(map[string]int, len(prev)+len(observed))
	for k, v := range prev {
		if v > 0 {
			next[k] = v
		}
	}
	for _, db := range observed {
		key := StorageHygieneStreakKey(db)
		if key == "" {
			continue
		}
		if HasCompactPlanError(db) {
			next[key] = prev[key] + 1
			continue
		}
		if db.HasCompactPlan {
			delete(next, key)
		}
	}
	return next
}

// ApplyConsecutivePlanErrorWarnings records per-DB ConsecutivePlanErrors from
// streaks and emits stale_compaction_plan_streak warnings when any target reaches
// StorageWarnConsecutivePlanErrors. It is idempotent if called repeatedly.
func ApplyConsecutivePlanErrorWarnings(report *StorageHygieneReport, streaks map[string]int, observedAt string) {
	if report == nil {
		return
	}
	obs := strings.TrimSpace(observedAt)
	if obs == "" {
		obs = report.GeneratedAt
	}
	if obs == "" {
		obs = time.Now().UTC().Format(time.RFC3339)
	}

	filtered := make([]StorageWarning, 0, len(report.Warnings))
	for _, w := range report.Warnings {
		if w.Kind == "stale_compaction_plan_streak" {
			continue
		}
		filtered = append(filtered, w)
	}
	report.Warnings = filtered

	for i := range report.Databases {
		db := &report.Databases[i]
		dbFiltered := make([]StorageWarning, 0, len(db.Warnings))
		for _, w := range db.Warnings {
			if w.Kind == "stale_compaction_plan_streak" {
				continue
			}
			dbFiltered = append(dbFiltered, w)
		}
		db.Warnings = dbFiltered

		streak := lookupPlanErrorStreak(streaks, *db)
		db.ConsecutivePlanErrors = streak
		if streak >= StorageWarnConsecutivePlanErrors {
			severity := "warning"
			if streak >= StorageWarnConsecutivePlanErrors*2 {
				severity = "critical"
			}
			w := StorageWarning{
				Target:     db.Target,
				Kind:       "stale_compaction_plan_streak",
				Severity:   severity,
				Path:       db.DBDir,
				Bytes:      db.TotalBytes,
				Count:      streak,
				ObservedAt: obs,
				Message:    fmt.Sprintf("%s: CompactStoragePlan failed %d consecutive times (>= %d threshold, on-disk=%s)", db.Target, streak, StorageWarnConsecutivePlanErrors, formatBytesMiB(db.TotalBytes)),
			}
			db.Warnings = append(db.Warnings, w)
			report.Warnings = append(report.Warnings, w)
		}
	}
	report.WarningCount = len(report.Warnings)
}

const (
	// DefaultStorageHygieneMinForceRefreshAge is the default minimum age of a
	// cached StorageHygieneReport before a force-refresh (refresh=1) triggers a
	// new fleet scan when the generation counter has not advanced.
	DefaultStorageHygieneMinForceRefreshAge = 10 * time.Second
	defaultCoalescedHygieneScanTimeout      = 15 * time.Second
)

// CoalescedHygieneResult holds the report produced by a singleflight hygiene
// collection pass along with the TTL for which it should remain cached.
type CoalescedHygieneResult struct {
	Report *StorageHygieneReport
	TTL    time.Duration
	// SkipForceRefreshCooldown leaves the cached snapshot's computedAt unset so
	// passive (ForceRefresh=false) callers still honor TTL/retryBackoff while
	// explicit ForceRefresh=true callers can retry immediately without being
	// locked out for MinForceRefreshAge after a timed-out scan.
	SkipForceRefreshCooldown bool
}

// CoalescedHygieneRequest parameterizes a CoalescedHygieneRunner.Do call.
type CoalescedHygieneRequest struct {
	// ForceRefresh requests a fresh scan (refresh=1), subject to
	// MinForceRefreshAge cooldown unless Generation has advanced past the
	// cached snapshot's generation.
	ForceRefresh bool
	// Generation is the caller's current mutation generation (e.g. repo
	// add/remove/compact counter). Advancing Generation immediately bypasses
	// both normal TTL caching and MinForceRefreshAge cooldown.
	Generation uint64
	// CurrentGeneration optionally returns the latest live generation when a
	// scan completes so a scan superseded mid-flight never overwrites the cache.
	CurrentGeneration func() uint64
	// ScanTimeout bounds the detached singleflight collection context. Defaults
	// to 15s when <= 0.
	ScanTimeout time.Duration
	// MinForceRefreshAge suppresses repeated ForceRefresh scans when a cached
	// snapshot for the same Generation is younger than this duration (and not
	// yet past its TTL). Pass < 0 to explicitly disable cooldown (or 0 on a
	// zero-value runner).
	MinForceRefreshAge time.Duration
	// OnStore is invoked under the runner's lock whenever a completed scan
	// publishes a new cached snapshot (before waking concurrent waiters).
	OnStore func(report *StorageHygieneReport, gen uint64, computedAt, expiresAt time.Time)
}

type coalescedHygieneEntry struct {
	report     *StorageHygieneReport
	gen        uint64
	computedAt time.Time
	expiresAt  time.Time
}

type coalescedHygieneFlight struct {
	gen    uint64
	done   chan struct{}
	report *StorageHygieneReport
}

// CoalescedHygieneRunner deduplicates concurrent storage hygiene fleet scans
// onto a single detached scan per generation and enforces a configurable
// force-refresh cooldown (bypassed immediately whenever Generation advances).
type CoalescedHygieneRunner struct {
	mu                        sync.Mutex
	entry                     *coalescedHygieneEntry
	inflight                  map[uint64]*coalescedHygieneFlight
	minValidGen               uint64
	defaultMinForceRefreshAge time.Duration
	nowFn                     func() time.Time
}

// NewCoalescedHygieneRunner returns a CoalescedHygieneRunner configured with
// DefaultStorageHygieneMinForceRefreshAge (10s). A zero-value
// CoalescedHygieneRunner is also valid and ready for use, but has
// defaultMinForceRefreshAge == 0 (no default force-refresh cooldown unless
// CoalescedHygieneRequest.MinForceRefreshAge > 0 is supplied per call).
func NewCoalescedHygieneRunner() *CoalescedHygieneRunner {
	return &CoalescedHygieneRunner{
		defaultMinForceRefreshAge: DefaultStorageHygieneMinForceRefreshAge,
	}
}

func (r *CoalescedHygieneRunner) now() time.Time {
	if r != nil && r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

func (r *CoalescedHygieneRunner) effectiveMinForceRefreshAge(reqAge time.Duration) time.Duration {
	if reqAge < 0 {
		return 0
	}
	if reqAge > 0 {
		return reqAge
	}
	if r != nil && r.defaultMinForceRefreshAge > 0 {
		return r.defaultMinForceRefreshAge
	}
	return 0
}

// Invalidate clears any cached snapshot on the runner. Prefer InvalidateBefore
// when pairing with a monotonic generation counter so stale in-flight scans
// cannot repopulate the cache after invalidation.
func (r *CoalescedHygieneRunner) Invalidate() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.entry = nil
	r.mu.Unlock()
}

// InvalidateBefore advances the minimum valid generation fence to at least
// minValidGen, evicts any cached snapshot with gen < minValidGen, and invokes
// onInvalidate while holding the runner mutex so external mirror caches can
// atomically evict stale (< minValidGen) entries without racing OnStore.
func (r *CoalescedHygieneRunner) InvalidateBefore(minValidGen uint64, onInvalidate func()) {
	if r == nil {
		if onInvalidate != nil {
			onInvalidate()
		}
		return
	}
	r.mu.Lock()
	if minValidGen > r.minValidGen {
		r.minValidGen = minValidGen
	}
	if r.entry != nil && r.entry.gen < r.minValidGen {
		r.entry = nil
	}
	if onInvalidate != nil {
		onInvalidate()
	}
	r.mu.Unlock()
}

// Do returns a cached StorageHygieneReport when valid (including within
// MinForceRefreshAge for ForceRefresh at the same Generation), or coalesces
// concurrent callers for the same Generation onto a single detached collection
// running under context.WithTimeout(context.Background(), ScanTimeout).
//
// If ctx is canceled while waiting, Do unblocks immediately and returns the
// previous cached report (if any) alongside ctx.Err() without canceling the
// shared in-flight scan for other waiters.
func (r *CoalescedHygieneRunner) Do(
	ctx context.Context,
	req CoalescedHygieneRequest,
	collect func(scanCtx context.Context) CoalescedHygieneResult,
) (*StorageHygieneReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.Lock()
	now := r.now()
	minAge := r.effectiveMinForceRefreshAge(req.MinForceRefreshAge)
	if e := r.entry; e != nil && e.report != nil && e.gen >= r.minValidGen && e.gen == req.Generation && now.Before(e.expiresAt) {
		if !req.ForceRefresh {
			rep := e.report
			r.mu.Unlock()
			return rep, nil
		}
		if minAge > 0 && !e.computedAt.IsZero() && now.Sub(e.computedAt) < minAge {
			rep := e.report
			r.mu.Unlock()
			return rep, nil
		}
	}

	var prevReport *StorageHygieneReport
	if r.entry != nil {
		prevReport = r.entry.report
	}
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return prevReport, err
	}

	if r.inflight == nil {
		r.inflight = make(map[uint64]*coalescedHygieneFlight)
	}
	flight, joined := r.inflight[req.Generation]
	if !joined {
		flight = &coalescedHygieneFlight{
			gen:  req.Generation,
			done: make(chan struct{}),
		}
		r.inflight[req.Generation] = flight

		scanTimeout := req.ScanTimeout
		if scanTimeout <= 0 {
			scanTimeout = defaultCoalescedHygieneScanTimeout
		}
		gen := req.Generation
		currentGenFn := req.CurrentGeneration
		onStore := req.OnStore

		go func() {
			scanCtx, cancel := context.WithTimeout(context.Background(), scanTimeout)
			defer cancel()

			var res CoalescedHygieneResult
			defer func() {
				finishedAt := r.now()
				r.mu.Lock()
				if r.inflight[gen] == flight {
					delete(r.inflight, gen)
				}
				liveGen := gen
				if currentGenFn != nil {
					liveGen = currentGenFn()
				}
				if res.Report != nil && gen >= r.minValidGen && liveGen == gen && (r.entry == nil || gen >= r.entry.gen) {
					var expiresAt time.Time
					if res.TTL > 0 {
						expiresAt = finishedAt.Add(res.TTL)
					}
					var computedAt time.Time
					if !res.SkipForceRefreshCooldown {
						computedAt = finishedAt
					}
					r.entry = &coalescedHygieneEntry{
						report:     res.Report,
						gen:        gen,
						computedAt: computedAt,
						expiresAt:  expiresAt,
					}
					if onStore != nil {
						onStore(res.Report, gen, computedAt, expiresAt)
					}
				}
				flight.report = res.Report
				close(flight.done)
				r.mu.Unlock()
			}()

			if collect != nil {
				res = collect(scanCtx)
			}
		}()
	}
	r.mu.Unlock()

	select {
	case <-flight.done:
		return flight.report, nil
	case <-ctx.Done():
		return prevReport, ctx.Err()
	}
}
