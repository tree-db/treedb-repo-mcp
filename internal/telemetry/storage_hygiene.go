package telemetry

import (
	"context"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	// StorageWarnColumnAssetSegmentFiles is the threshold above which
	// column_assets segment file fragmentation emits a warning.
	StorageWarnColumnAssetSegmentFiles = 64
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
	// avoid noisy part-fragmentation warnings from normal 2-4 part churn between
	// 5-minute maintenance ticks while still alerting when compaction stalls.
	StorageWarnTypedStorageLiveParts     = 6
	StorageWarnTypedStorageMutationParts = 4
)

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
	Kind       string  `json:"kind"` // orphaned_dir | column_asset_segments | column_asset_gc_reclaimable | compact_storage_debt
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
	CompactReclaimableBytes      int64                                              `json:"compact_reclaimable_bytes"`
	CompactBloatRatio            float64                                            `json:"compact_bloat_ratio,omitempty"`
	LeafPackUnsupported          bool                                               `json:"leaf_pack_unsupported,omitempty"`
	CompactDebt                  backenddb.CompactStorageDebt                       `json:"compact_debt"`
	TypedStorageDebt             map[string]collections.TypedStorageCompactionStats `json:"typed_storage_debt,omitempty"`
	BackgroundCompaction         *BackgroundCompactionStats                         `json:"background_compaction,omitempty"`
	OrphanedDirs                 []OrphanedDirInfo                                  `json:"orphaned_dirs,omitempty"`
	Warnings                     []StorageWarning                                   `json:"warnings,omitempty"`
	Errors                       []string                                           `json:"errors,omitempty"`
}

// StorageHygieneReport aggregates storage hygiene across control-db and all
// mounted repository databases.
type StorageHygieneReport struct {
	GeneratedAt        string             `json:"generated_at"`
	TotalBytes         int64              `json:"total_bytes"`
	TotalOrphanedBytes int64              `json:"total_orphaned_bytes"`
	WarningCount       int                `json:"warning_count"`
	Databases          []DBStorageHygiene `json:"databases"`
	Warnings           []StorageWarning   `json:"warnings"`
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

	if db.UnknownColumnSegments > 0 || db.IncompleteColumnReachability > 0 {
		count := db.UnknownColumnSegments
		var msg string
		if db.UnknownColumnSegments > 0 {
			msg = fmt.Sprintf("%s: column_assets reachability incomplete across %d collection(s) (%d unknown segment(s)); ColumnAssetGC is fail-closed until evacuated", db.Target, db.IncompleteColumnReachability, db.UnknownColumnSegments)
		} else {
			count = db.IncompleteColumnReachability
			msg = fmt.Sprintf("%s: column_assets reachability incomplete across %d collection(s) (missing/uncertain/out-of-bounds refs or unconvertible pins); ColumnAssetGC is fail-closed", db.Target, db.IncompleteColumnReachability)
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
				(ts.LivePartsBefore >= StorageWarnTypedStorageLiveParts || ts.MutationPartsBefore >= StorageWarnTypedStorageMutationParts) {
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

	out := DBStorageHygiene{
		Target:                  "control-db",
		RootDir:                 rootDir,
		DBDir:                   dbDir,
		TotalBytes:              totalBytes,
		IndexDBBytes:            usage.IndexDBBytes,
		LeafLogBytes:            usage.LeafLogBytes,
		ValueLogBytes:           usage.ValueLogBytes,
		ColumnAssetsBytes:       usage.ColumnAssetsBytes,
		ColumnAssetSegmentFiles: usage.ColumnAssetSegmentFiles,
		OrphanedDirs:            orphans,
	}
	if orphErr != nil {
		out.Errors = append(out.Errors, "orphan_scan: "+orphErr.Error())
	}

	c.mu.RLock()
	if !c.closed && c.backend != nil && ctx.Err() == nil {
		out.BackgroundCompaction = ParseBackgroundCompactionStats(c.backend.Stats())
	}
	if !c.closed && c.manager != nil && ctx.Err() == nil {
		plan, err := c.manager.CompactStoragePlan(ctx, collections.CompactStorageOptions{
			Mode:                    backenddb.CompactStorageExhaustive,
			AllowStaleAuditSnapshot: true,
		})
		if err != nil {
			out.Errors = append(out.Errors, "compact_storage_plan: "+err.Error())
		} else {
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
		CompactReclaimableBytes:      snap.CompactReclaimableBytes,
		LeafPackUnsupported:          snap.LeafPackUnsupported,
		CompactDebt:                  snap.CompactDebt,
		TypedStorageDebt:             snap.TypedStorageDebt,
		BackgroundCompaction:         ParseBackgroundCompactionStats(snap.BGCompactStats),
		OrphanedDirs:                 orphans,
	}
	if snap.ScanError != "" {
		out.Errors = append(out.Errors, "dir_scan: "+snap.ScanError)
	}
	if orphErr != nil {
		out.Errors = append(out.Errors, "orphan_scan: "+orphErr.Error())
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
		OrphanedDirs:            orphans,
	}
	if orphErr != nil {
		out.Errors = append(out.Errors, "orphan_scan: "+orphErr.Error())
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
		rep.Databases = append(rep.Databases, db)
	}
	sort.Slice(rep.Databases, func(i, j int) bool {
		if rep.Databases[i].Target == "control-db" && rep.Databases[j].Target != "control-db" {
			return true
		}
		if rep.Databases[j].Target == "control-db" && rep.Databases[i].Target != "control-db" {
			return false
		}
		return rep.Databases[i].Target < rep.Databases[j].Target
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
