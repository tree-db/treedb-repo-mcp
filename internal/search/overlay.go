package search

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"
	"treedb.dev/collections/chunking"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	ingestcontracts "github.com/tree-db/treedb-repo-mcp/internal/ingest/contracts"
	"github.com/tree-db/treedb-repo-mcp/internal/ingest/symbols"
	"github.com/tree-db/treedb-repo-mcp/internal/okf"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	defaultMaxOverlayFiles      = 500
	defaultMaxOverlayTotalBytes = 32 << 20        // 32 MiB aggregate eligible delta budget
	defaultMaxOverlayCacheBytes = 64 << 20        // 64 MiB estimated retained heap budget across shared process-wide cache
	defaultOverlayCacheCap      = 128             // max distinct overlays across shared process-wide cache (>= 64)
	defaultOverlayCacheTTL      = 2 * time.Minute // idle/age eviction for cached commit overlays
)

type overlayKey struct {
	repoDir     string
	repoScope   string
	baseSHA     string
	targetSHA   string
	chunkConfig string
}

type overlayChunk struct {
	ID           string
	Path         string
	Title        string
	Heading      string
	Ext          string
	Lang         string
	TopDir       string
	SubDir       string
	StartLine    int
	EndLine      int
	ChunkOrdinal int
	ChunkCount   int
	Body         string
}

type overlayFile struct {
	Path              string
	Status            string // "indexed", "excluded", "deleted"
	SkipReason        string
	Detail            string
	Ext               string
	Lang              string
	TopDir            string
	SubDir            string
	OKFIsConcept      bool
	OKFParsed         bool
	OKFBundle         string
	OKFType           string
	OKFTags           []string
	OKFStatus         string
	OKFTrust          string
	OKFStaleAfter     int64
	OKFHasStaleAfter  bool
	OKFStaleMalformed bool
	OKFSupersededBy   string
	OKFAttested       bool
	Chunks            []overlayChunk
	Symbols           []storedSymbolDoc
	Edges             []storedEdgeDoc
	Contracts         []ingestcontracts.HTTPContract
}

type commitOverlay struct {
	BaseSHA      string
	BaseSyncedAt time.Time
	TargetSHA    string
	MaskedPaths  map[string]struct{}
	Files        map[string]*overlayFile // keyed by slash-normalized repo-relative path
}

func (o *commitOverlay) isFastPath() bool {
	return o == nil || len(o.MaskedPaths) == 0
}

// oldTextSkipReason marks a file that hideOldText hides.
const oldTextSkipReason = "extract_deferred"

// hideOldText hides documents whose stored text is older than the indexed commit
// (a changed PDF that could not be read yet), as if they differed from it.
func (o *commitOverlay) hideOldText(paths []string) *commitOverlay {
	if len(paths) == 0 {
		return o
	}
	hidden := *o // o may be cached
	hidden.MaskedPaths = make(map[string]struct{}, len(o.MaskedPaths)+len(paths))
	maps.Copy(hidden.MaskedPaths, o.MaskedPaths)
	hidden.Files = make(map[string]*overlayFile, len(o.Files)+len(paths))
	maps.Copy(hidden.Files, o.Files)
	for _, p := range paths {
		if _, changed := o.MaskedPaths[p]; changed {
			continue
		}
		topDir, subDir := overlayTopAndSubDir(p)
		hidden.MaskedPaths[p] = struct{}{}
		hidden.Files[p] = &overlayFile{
			Path:       p,
			Status:     "excluded",
			SkipReason: oldTextSkipReason,
			Detail:     "the content at this commit could not be read yet; the stored text is older",
			TopDir:     topDir,
			SubDir:     subDir,
		}
	}
	return &hidden
}

// onlyHides reports whether the overlay has no content of its own to search:
// everything it masks is hidden by hideOldText.
func (o *commitOverlay) onlyHides() bool {
	if o == nil {
		return true
	}
	for p := range o.MaskedPaths {
		if f := o.Files[p]; f == nil || f.SkipReason != oldTextSkipReason {
			return false
		}
	}
	return true
}

// firstChangedStructuredDoc returns the first lexicographically sorted PDF or
// rich-document path (.pdf, .docx, .xlsx, .pptx, .epub, plus .html/.htm when
// includeHTML is true) that was added, modified, or renamed-in relative to the
// indexed base commit. Pure deletions and documents hidden by hideOldText are
// excluded because base-result masking already removes them.
func (o *commitOverlay) firstChangedStructuredDoc(includeHTML bool) (string, bool) {
	if o == nil || len(o.MaskedPaths) == 0 {
		return "", false
	}
	var changed string
	for p := range o.MaskedPaths {
		if !isPDFPath(p) && !isRichDocBinaryPath(p) && !(includeHTML && isHTMLDocPath(p)) {
			continue
		}
		if f, ok := o.Files[p]; ok && f != nil && (f.Status == "deleted" || f.SkipReason == oldTextSkipReason) {
			continue
		}
		if changed == "" || p < changed {
			changed = p
		}
	}
	return changed, changed != ""
}

func (o *commitOverlay) stampSnapshot(snap *SnapshotInfo) *SnapshotInfo {
	if snap == nil {
		snap = &SnapshotInfo{}
	}
	if o == nil {
		return snap
	}
	drift := false
	snap.VerifiedCommit = o.TargetSHA
	snap.BaseCommit = o.BaseSHA
	snap.OverlayFiles = len(o.MaskedPaths)
	snap.Drift = &drift
	return snap
}

func (o *commitOverlay) enclosingSpan(path string, line int) (int, int, string, bool) {
	if o == nil || line <= 0 {
		return 0, 0, "", false
	}
	f, ok := o.Files[path]
	if !ok || f == nil || len(f.Symbols) == 0 {
		return 0, 0, "", false
	}
	bestIdx := -1
	bestSpan := int(1<<31 - 1)
	for i, s := range f.Symbols {
		if !s.IsDef || s.StartLine <= 0 || s.EndLine < s.StartLine {
			continue
		}
		if line < s.StartLine || line > s.EndLine {
			continue
		}
		span := s.EndLine - s.StartLine
		if bestIdx < 0 || span < bestSpan {
			bestIdx = i
			bestSpan = span
		}
	}
	if bestIdx < 0 {
		return 0, 0, "", false
	}
	s := f.Symbols[bestIdx]
	return s.StartLine, s.EndLine, s.Name, true
}

// CommitOverlayCache is a bounded thread-safe LRU cache of immutable git-diff
// overlays shared across search.Engine instances by default.
type CommitOverlayCache struct {
	mu        sync.Mutex
	maxCap    int
	maxBytes  int64
	ttl       time.Duration
	bytes     int64
	putSeq    atomic.Uint64
	now       func() time.Time
	reapTimer *time.Timer
	ll        *list.List
	entries   map[overlayKey]*list.Element
}

type commitOverlayCache = CommitOverlayCache

var sharedCommitOverlayCache = NewCommitOverlayCache(
	defaultOverlayCacheCap,
	defaultMaxOverlayCacheBytes,
	defaultOverlayCacheTTL,
)

// SharedCommitOverlayCache returns the process-wide bounded 64 MiB commit overlay cache.
func SharedCommitOverlayCache() *CommitOverlayCache {
	return sharedCommitOverlayCache
}

type overlayCacheItem struct {
	key         overlayKey
	val         *commitOverlay
	approxBytes int64
	storedAt    time.Time
}

func canonicalOverlayPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	if !filepath.IsAbs(cleaned) {
		if abs, err := filepath.Abs(cleaned); err == nil {
			cleaned = filepath.Clean(abs)
		}
	}
	return cleaned
}

func normalizeOverlayExtList(exts []string) string {
	if len(exts) == 0 {
		return ""
	}
	norm := make([]string, 0, len(exts))
	for _, raw := range exts {
		e := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), ".")
		if e != "" {
			norm = append(norm, e)
		}
	}
	if len(norm) == 0 {
		return ""
	}
	sort.Strings(norm)
	out := norm[:1]
	for _, e := range norm[1:] {
		if e != out[len(out)-1] {
			out = append(out, e)
		}
	}
	return strings.Join(out, ",")
}

func buildEngineOverlayScope(cfg config.Config) string {
	var b strings.Builder
	b.Grow(192)
	b.WriteString(canonicalOverlayPath(cfg.RepoDir))
	b.WriteByte(0)
	b.WriteString(canonicalOverlayPath(cfg.DataDir))
	b.WriteByte(0)
	b.WriteString(strings.ToLower(strings.TrimSpace(cfg.GitHubRepo)))
	b.WriteByte(0)
	b.WriteString(strings.ToLower(strings.TrimSpace(cfg.SourceKind)))
	b.WriteByte(0)
	b.WriteString(strconv.FormatInt(cfg.MaxFileBytes, 10))
	b.WriteByte(0)
	if cfg.EffectiveIndexPDFs() {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	if cfg.EffectiveIndexRichDocs() {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	if inc := normalizeOverlayExtList(cfg.IncludeExtensions); inc != "" {
		b.WriteByte(0)
		b.WriteString("inc:")
		b.WriteString(inc)
	}
	if exc := normalizeOverlayExtList(cfg.ExcludeExtensions); exc != "" {
		b.WriteByte(0)
		b.WriteString("exc:")
		b.WriteString(exc)
	}
	return b.String()
}

type prunedOverlayWatermark struct {
	baseSHA string
	putSeq  uint64
}

type engineOverlayView struct {
	cache      *CommitOverlayCache
	store      *store.Store
	repoDir    string
	repoScope  string
	lastPruned atomic.Pointer[prunedOverlayWatermark]
}

func (v *engineOverlayView) effectiveScope(repoDir string) string {
	if v == nil {
		return canonicalOverlayPath(repoDir)
	}
	if v.store != nil {
		cfg := v.store.Config()
		if repoDir != "" {
			cfg.RepoDir = repoDir
		}
		return buildEngineOverlayScope(cfg)
	}
	canonDir := canonicalOverlayPath(repoDir)
	if v.repoScope != "" && (canonDir == "" || canonDir == v.repoDir) {
		return v.repoScope
	}
	if canonDir != "" {
		return canonDir
	}
	return v.repoScope
}

func (v *engineOverlayView) get(k overlayKey) (*commitOverlay, bool) {
	if v == nil || v.cache == nil {
		return nil, false
	}
	k.repoDir = canonicalOverlayPath(k.repoDir)
	k.repoScope = v.effectiveScope(k.repoDir)
	return v.cache.get(k)
}

func (v *engineOverlayView) put(k overlayKey, val *commitOverlay) {
	if v == nil || v.cache == nil {
		return
	}
	k.repoDir = canonicalOverlayPath(k.repoDir)
	k.repoScope = v.effectiveScope(k.repoDir)
	v.cache.put(k, val)
}

func (v *engineOverlayView) pruneStaleBase(repoDir, currentBaseSHA string, currentBaseSyncedAt time.Time) {
	if v == nil || v.cache == nil || currentBaseSHA == "" {
		return
	}
	canonDir := canonicalOverlayPath(repoDir)
	scope := v.effectiveScope(canonDir)
	seq := v.cache.putSeq.Load()
	v.cache.pruneStaleBaseScoped(scope, canonDir, currentBaseSHA, currentBaseSyncedAt)
	v.lastPruned.Store(&prunedOverlayWatermark{baseSHA: currentBaseSHA, putSeq: seq})
}

func (v *engineOverlayView) maybePruneStaleBase(repoDir, currentBaseSHA string, currentBaseSyncedAt time.Time) {
	if v == nil || v.cache == nil || currentBaseSHA == "" {
		return
	}
	seq := v.cache.putSeq.Load()
	if seq == 0 {
		return
	}
	if wm := v.lastPruned.Load(); wm != nil && wm.baseSHA == currentBaseSHA && wm.putSeq == seq {
		return
	}
	v.pruneStaleBase(repoDir, currentBaseSHA, currentBaseSyncedAt)
}

func (e *Engine) maybePruneStaleOverlays(repoDir string, rec store.SyncStateRecord) {
	if e == nil || e.overlays == nil || e.overlays.cache == nil {
		return
	}
	if e.overlays.cache.putSeq.Load() == 0 {
		return
	}
	baseSHA := strings.TrimSpace(rec.HeadSHA)
	if baseSHA == "" {
		return
	}
	e.overlays.maybePruneStaleBase(repoDir, baseSHA, rec.SyncedAt)
}

func (e *Engine) pruneStaleOverlaysIfNeeded() {
	if e == nil || e.store == nil || e.overlays == nil || e.overlays.cache == nil {
		return
	}
	if e.overlays.cache.putSeq.Load() == 0 {
		return
	}
	rec, ok, err := e.store.GetSyncState("repo")
	if err != nil || !ok {
		return
	}
	e.maybePruneStaleOverlays(e.store.Config().RepoDir, rec)
}

// estimateGoMapBytes returns the estimated Go runtime heap footprint (header +
// 8-slot SwissTable groups at <= 7/8 load factor) for a map with entries items.
func estimateGoMapBytes(entries int, keySize, elemSize uintptr) int64 {
	if entries <= 0 {
		return 0
	}
	const (
		mapHeaderBytes = 48
		groupSlots     = 8
		groupCtrlBytes = 8
	)
	groupBytes := int64(groupCtrlBytes) + groupSlots*int64(keySize+elemSize)
	if entries <= groupSlots {
		return mapHeaderBytes + groupBytes
	}
	minGroups := (entries*8 + 6) / 7 // ceil(entries / 7)
	groups := int64(1)
	for groups < int64(minGroups) {
		groups <<= 1
	}
	return mapHeaderBytes + groups*groupBytes
}

func estimateCommitOverlayBytes(ov *commitOverlay) int64 {
	if ov == nil {
		return 0
	}
	const (
		strHdrSize      = unsafe.Sizeof("")
		filePtrSize     = unsafe.Sizeof((*overlayFile)(nil))
		overlaySize     = int64(unsafe.Sizeof(commitOverlay{}))
		fileStructSize  = int64(unsafe.Sizeof(overlayFile{}))
		chunkStructSize = int64(unsafe.Sizeof(overlayChunk{}))
		symStructSize   = int64(unsafe.Sizeof(storedSymbolDoc{}))
		edgeStructSize  = int64(unsafe.Sizeof(storedEdgeDoc{}))
		ctStructSize    = int64(unsafe.Sizeof(ingestcontracts.HTTPContract{}))
	)
	total := overlaySize + int64(len(ov.BaseSHA)+len(ov.TargetSHA))
	total += estimateGoMapBytes(len(ov.MaskedPaths), strHdrSize, 0)
	total += estimateGoMapBytes(len(ov.Files), strHdrSize, filePtrSize)

	for maskedPath := range ov.MaskedPaths {
		if _, inFiles := ov.Files[maskedPath]; !inFiles {
			total += int64(len(maskedPath))
		}
	}

	for path, f := range ov.Files {
		total += int64(len(path))
		if f == nil {
			continue
		}
		total += fileStructSize
		if f.Path != path {
			total += int64(len(f.Path))
		}
		total += int64(len(f.Status) + len(f.SkipReason) + len(f.Detail) + len(f.Ext) + len(f.Lang) + len(f.TopDir) + len(f.SubDir) + len(f.OKFBundle) + len(f.OKFType) + len(f.OKFStatus) + len(f.OKFTrust) + len(f.OKFSupersededBy))

		total += int64(cap(f.OKFTags)) * int64(strHdrSize)
		for _, tag := range f.OKFTags {
			total += int64(len(tag))
		}

		total += int64(cap(f.Chunks)) * chunkStructSize
		var sharedChunkTitle string
		for i, ch := range f.Chunks {
			total += int64(len(ch.Body) + len(ch.Heading) + len(ch.ID))
			if ch.Path != f.Path && ch.Path != path {
				total += int64(len(ch.Path))
			}
			if i == 0 {
				sharedChunkTitle = ch.Title
				total += int64(len(ch.Title))
			} else if ch.Title != sharedChunkTitle {
				total += int64(len(ch.Title))
			}
		}

		total += int64(cap(f.Symbols)) * symStructSize
		for _, sym := range f.Symbols {
			total += int64(len(sym.ID) + len(sym.Name) + len(sym.NameLower) + len(sym.QualifiedName) + len(sym.Kind) + len(sym.Lang) + len(sym.Sig))
			if sym.Path != f.Path && sym.Path != path {
				total += int64(len(sym.Path))
			}
			if sym.TopDir != f.TopDir {
				total += int64(len(sym.TopDir))
			}
		}

		total += int64(cap(f.Edges)) * edgeStructSize
		for _, e := range f.Edges {
			total += int64(len(e.ID) + len(e.CallerName) + len(e.CallerLower) + len(e.CallerQualifiedName) + len(e.CallerKind) + len(e.CalleeName) + len(e.CalleeLower) + len(e.CalleeQualifiedName) + len(e.Kind) + len(e.Lang) + len(e.Snippet))
			if e.Path != f.Path && e.Path != path {
				total += int64(len(e.Path))
			}
			if e.TopDir != f.TopDir {
				total += int64(len(e.TopDir))
			}
		}

		total += int64(cap(f.Contracts)) * ctStructSize
		for _, ct := range f.Contracts {
			total += int64(cap(ct.ParamNames)) * int64(strHdrSize)
			for _, pn := range ct.ParamNames {
				total += int64(len(pn))
			}
			total += int64(len(ct.ContractID) + len(ct.Method) + len(ct.Path) + len(ct.WirePath) + len(ct.RawPath) + len(ct.Framework) + len(ct.Lang) + len(ct.SymbolName) + len(ct.HandlerName))
			if ct.FilePath != f.Path && ct.FilePath != path {
				total += int64(len(ct.FilePath))
			}
		}
	}
	return total
}

// NewCommitOverlayCache constructs an isolated CommitOverlayCache with the
// given entry cap, byte budget, and TTL (values <= 0 use package defaults).
func NewCommitOverlayCache(maxCap int, maxBytes int64, ttl time.Duration) *CommitOverlayCache {
	if maxCap <= 0 {
		maxCap = defaultOverlayCacheCap
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxOverlayCacheBytes
	}
	if ttl <= 0 {
		ttl = defaultOverlayCacheTTL
	}
	return &CommitOverlayCache{
		maxCap:   maxCap,
		maxBytes: maxBytes,
		ttl:      ttl,
		now:      time.Now,
		ll:       list.New(),
		entries:  make(map[overlayKey]*list.Element, maxCap),
	}
}

func newCommitOverlayCache(maxCap int) *commitOverlayCache {
	return NewCommitOverlayCache(maxCap, defaultMaxOverlayCacheBytes, defaultOverlayCacheTTL)
}

// Bytes returns the estimated retained heap bytes currently held in c.
func (c *CommitOverlayCache) Bytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictExpiredLocked(c.now())
	return c.bytes
}

// Len returns the number of live cached commit overlays currently held in c.
func (c *CommitOverlayCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictExpiredLocked(c.now())
	return c.ll.Len()
}

// MaxBytes returns the configured byte budget for c.
func (c *CommitOverlayCache) MaxBytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.maxBytes
}

// MaxCap returns the configured entry capacity for c.
func (c *CommitOverlayCache) MaxCap() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.maxCap
}

// TTL returns the configured time-to-live duration for c.
func (c *CommitOverlayCache) TTL() time.Duration {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ttl
}

// Clear evicts all cached commit overlays from c and stops any background reap timer.
func (c *CommitOverlayCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reapTimer != nil {
		c.reapTimer.Stop()
		c.reapTimer = nil
	}
	c.ll.Init()
	clear(c.entries)
	c.bytes = 0
}

func (c *commitOverlayCache) removeLocked(el *list.Element) {
	if el == nil {
		return
	}
	item := el.Value.(*overlayCacheItem)
	c.bytes -= item.approxBytes
	if c.bytes < 0 {
		c.bytes = 0
	}
	c.ll.Remove(el)
	delete(c.entries, item.key)
	if c.ll.Len() == 0 && c.reapTimer != nil {
		c.reapTimer.Stop()
		c.reapTimer = nil
	}
}

func (c *commitOverlayCache) scheduleReapLocked(now time.Time) {
	if c.ttl <= 0 || c.ll.Len() == 0 {
		if c.reapTimer != nil {
			c.reapTimer.Stop()
			c.reapTimer = nil
		}
		return
	}
	var earliest time.Time
	for el := c.ll.Back(); el != nil; el = el.Prev() {
		exp := el.Value.(*overlayCacheItem).storedAt.Add(c.ttl)
		if earliest.IsZero() || exp.Before(earliest) {
			earliest = exp
		}
	}
	delay := earliest.Sub(now)
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	if c.reapTimer != nil {
		c.reapTimer.Stop()
	}
	c.reapTimer = time.AfterFunc(delay, c.reapExpired)
}

func (c *commitOverlayCache) reapExpired() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.evictExpiredLocked(now)
	c.scheduleReapLocked(now)
}

func (c *commitOverlayCache) evictExpiredLocked(now time.Time) {
	if c.ttl <= 0 {
		return
	}
	for el := c.ll.Back(); el != nil; {
		prev := el.Prev()
		item := el.Value.(*overlayCacheItem)
		if now.Sub(item.storedAt) >= c.ttl {
			c.removeLocked(el)
		}
		el = prev
	}
}

func (c *commitOverlayCache) pruneStaleBase(repoDir, currentBaseSHA string, currentBaseSyncedAt time.Time) {
	c.pruneStaleBaseScoped("", canonicalOverlayPath(repoDir), currentBaseSHA, currentBaseSyncedAt)
}

func (c *commitOverlayCache) pruneStaleBaseScoped(repoScope, canonRepoDir, currentBaseSHA string, currentBaseSyncedAt time.Time) {
	if c == nil || currentBaseSHA == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for el := c.ll.Back(); el != nil; {
		prev := el.Prev()
		item := el.Value.(*overlayCacheItem)
		sameRepo := false
		switch {
		case repoScope != "" && item.key.repoScope != "":
			sameRepo = item.key.repoScope == repoScope
		case canonRepoDir != "":
			sameRepo = item.key.repoDir == canonRepoDir
		}
		if sameRepo && item.key.baseSHA != currentBaseSHA {
			// Guard against an older-base request evicting a newer-base overlay
			// cached concurrently after a sync advanced HEAD.
			if !currentBaseSyncedAt.IsZero() && item.val != nil && !item.val.BaseSyncedAt.IsZero() && item.val.BaseSyncedAt.After(currentBaseSyncedAt) {
				el = prev
				continue
			}
			c.removeLocked(el)
		}
		el = prev
	}
}

func normalizeDirectOverlayKey(k overlayKey) overlayKey {
	k.repoDir = canonicalOverlayPath(k.repoDir)
	if k.repoScope == "" {
		k.repoScope = k.repoDir
	}
	return k
}

func (c *commitOverlayCache) get(k overlayKey) (*commitOverlay, bool) {
	if c == nil {
		return nil, false
	}
	k = normalizeDirectOverlayKey(k)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.evictExpiredLocked(now)
	if el, ok := c.entries[k]; ok {
		item := el.Value.(*overlayCacheItem)
		c.ll.MoveToFront(el)
		return item.val, true
	}
	return nil, false
}

func (c *commitOverlayCache) put(k overlayKey, val *commitOverlay) {
	if c == nil {
		return
	}
	k = normalizeDirectOverlayKey(k)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.evictExpiredLocked(now)
	approx := estimateCommitOverlayBytes(val)
	if c.maxBytes > 0 && approx > c.maxBytes {
		if el, ok := c.entries[k]; ok {
			c.removeLocked(el)
		}
		return
	}
	c.putSeq.Add(1)
	if el, ok := c.entries[k]; ok {
		item := el.Value.(*overlayCacheItem)
		c.bytes -= item.approxBytes
		if c.bytes < 0 {
			c.bytes = 0
		}
		item.val = val
		item.approxBytes = approx
		item.storedAt = now
		c.bytes += approx
		c.ll.MoveToFront(el)
	} else {
		el := c.ll.PushFront(&overlayCacheItem{key: k, val: val, approxBytes: approx, storedAt: now})
		c.entries[k] = el
		c.bytes += approx
	}
	for c.ll.Len() > c.maxCap || (c.maxBytes > 0 && c.bytes > c.maxBytes && c.ll.Len() > 1) {
		tail := c.ll.Back()
		if tail == nil {
			break
		}
		c.removeLocked(tail)
	}
	c.scheduleReapLocked(now)
}

func validateCommitRefArg(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", nil
	}
	if strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("invalid git ref %q: must not start with '-'", ref)
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return "", fmt.Errorf("invalid git ref %q: must not contain whitespace or control characters", ref)
		}
	}
	return ref, nil
}

func gitRunStdout(ctx context.Context, repoDir string, stdin io.Reader, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", append([]string{"--no-replace-objects", "-C", repoDir}, args...)...)
	cmd.Env = scrubbedGitEnv()
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

func gitResolveCommitSHA(ctx context.Context, repoDir, ref string) (string, error) {
	out, err := gitRunStdout(ctx, repoDir, nil, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve git ref %q: %w", ref, err)
	}
	sha := strings.TrimSpace(string(out))
	if sha == "" {
		return "", fmt.Errorf("resolve git ref %q: empty commit SHA", ref)
	}
	return sha, nil
}

// gitHashCommitBlobBounded streams `git cat-file blob <targetSHA>:<treePath>`
// through SHA-256 while bounding reads to maxBytes so large/hostile blobs never
// buffer into memory.
func gitHashCommitBlobBounded(ctx context.Context, repoDir, targetSHA, lookupPath string, maxBytes int64) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxBytes <= 0 {
		maxBytes = config.DefaultMaxDocBytes
	}
	prefix, err := gitRepoSubdirPrefix(ctx, repoDir)
	if err != nil {
		return "", err
	}
	treePath := lookupPath
	if prefix != "" {
		treePath = prefix + lookupPath
	}
	runCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "git", "--no-replace-objects", "-C", repoDir, "cat-file", "blob", targetSHA+":"+treePath)
	cmd.Env = scrubbedGitEnv()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", err
	}

	readDone := make(chan struct{})
	cancelDone := make(chan struct{})
	go func() {
		defer close(cancelDone)
		select {
		case <-runCtx.Done():
			_ = stdout.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
		case <-readDone:
		}
	}()

	h := sha256.New()
	n, copyErr := io.Copy(h, io.LimitReader(stdout, maxBytes+1))
	close(readDone)
	<-cancelDone

	tooLarge := n > maxBytes
	if tooLarge && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if runCtx.Err() != nil {
		return "", runCtx.Err()
	}
	if tooLarge {
		return "", fmt.Errorf("git blob %s:%s exceeds max_doc_bytes (%d)", targetSHA[:min(12, len(targetSHA))], treePath, maxBytes)
	}
	if copyErr != nil {
		return "", copyErr
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%w: %s", waitErr, msg)
		}
		return "", waitErr
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (e *Engine) lookupIndexedRepoFileSHA256(normPath string) string {
	if e == nil || e.store == nil || e.store.RepoFilesMeta == nil || strings.TrimSpace(normPath) == "" {
		return ""
	}
	raw, err := doccodec.GetJSON(e.store.RepoFilesMeta, []byte(store.EncodeParentID(normPath)))
	if err != nil || len(raw) == 0 {
		return ""
	}
	sha, err := jsonparser.GetString(raw, "sha256")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(sha)
}

// verifyIndexedPDFMatchesCommit verifies that the indexed PDF revision recorded
// in repo_files_meta matches the exact git blob at targetSHA before stamping a
// commit-pinned PDF response. This prevents a retained PDF from an earlier
// commit (e.g. preserved during extractor unavailability) from being stamped with
// a newer commit SHA.
func (e *Engine) verifyIndexedPDFMatchesCommit(ctx context.Context, refLabel, targetSHA, normPath string) error {
	if e == nil || e.store == nil {
		return fmt.Errorf("commit-pinned ref %q failed closed: store unavailable", refLabel)
	}
	indexedSHA := e.lookupIndexedRepoFileSHA256(normPath)
	if indexedSHA == "" {
		return fmt.Errorf("commit-pinned ref %q failed closed: indexed PDF %q has no recorded SHA-256 in repo_files_meta", refLabel, normPath)
	}
	cfg := e.store.Config()
	repoDir := strings.TrimSpace(cfg.RepoDir)
	if repoDir == "" {
		return fmt.Errorf("commit-pinned ref %q failed closed: repository directory unavailable for PDF verification", refLabel)
	}
	blobSHA, err := gitHashCommitBlobBounded(ctx, repoDir, targetSHA, normPath, cfg.EffectiveMaxDocBytes())
	if err != nil {
		return fmt.Errorf("commit-pinned ref %q failed closed: verify git blob for %q at %s: %w", refLabel, normPath, targetSHA[:min(12, len(targetSHA))], err)
	}
	if !strings.EqualFold(indexedSHA, blobSHA) {
		return fmt.Errorf(
			"commit-pinned ref %q failed closed: indexed PDF %q (sha256=%s) does not match commit %s blob (sha256=%s); re-sync required",
			refLabel, normPath, indexedSHA[:min(12, len(indexedSHA))], targetSHA[:min(12, len(targetSHA))], blobSHA[:min(12, len(blobSHA))],
		)
	}
	return nil
}

// verifyOverlayBaseStable confirms the base index sync_state has not shifted
// concurrently during a commit-pinned query.
func (e *Engine) verifyOverlayBaseStable(ov *commitOverlay) bool {
	if ov == nil || e == nil || e.store == nil {
		return true
	}
	rec, ok, err := e.store.GetSyncState("repo")
	if err != nil || !ok {
		return false
	}
	if strings.TrimSpace(rec.HeadSHA) != ov.BaseSHA {
		return false
	}
	if !rec.SyncedAt.Equal(ov.BaseSyncedAt) {
		return false
	}
	return !rec.BaseInvalidated && rec.WorkingTreeClean != nil && *rec.WorkingTreeClean
}

func validateOverlayBaseClean(rec store.SyncStateRecord, baseSHA string) error {
	short := baseSHA[:min(12, len(baseSHA))]
	if rec.BaseInvalidated {
		return fmt.Errorf("commit-pinned ref failed closed: base index at %s is invalidated by an in-progress or interrupted sync (wait for sync to finish or run sync again)", short)
	}
	if rec.WorkingTreeClean == nil || !*rec.WorkingTreeClean {
		return fmt.Errorf("commit-pinned ref failed closed: base index at %s was not synced from a clean git working tree (commit or stash changes and run sync first)", short)
	}
	return nil
}

// resolveCommitOverlay verifies ref against the repository and returns either
// nil (when ref is empty), a fast-path overlay (targetSHA == indexedHeadSHA),
// or a cached git-diff delta overlay between indexedHeadSHA and targetSHA.
// Fails closed on dirty/unverified base index, missing base SHA, invalid ref,
// non-git repo, oversized file count, or oversized byte delta.
func (e *Engine) resolveCommitOverlay(ctx context.Context, ref string) (*commitOverlay, error) {
	ref, err := validateCommitRefArg(ref)
	if err != nil {
		return nil, err
	}
	if ref == "" {
		e.pruneStaleOverlaysIfNeeded()
		return nil, nil
	}
	if e == nil || e.store == nil {
		return nil, errors.New("commit-pinned search requires an open store")
	}
	cfg := e.store.Config()
	repoDir := strings.TrimSpace(cfg.RepoDir)
	if repoDir == "" {
		return nil, errors.New("commit-pinned ref requires a configured repository directory")
	}
	rec, ok, err := e.store.GetSyncState("repo")
	if err != nil {
		return nil, fmt.Errorf("read repo sync state: %w", err)
	}
	baseSHA := strings.TrimSpace(rec.HeadSHA)
	if !ok || baseSHA == "" {
		return nil, errors.New("commit-pinned ref failed closed: repository has no indexed git head_sha (run sync first)")
	}
	if err := validateOverlayBaseClean(rec, baseSHA); err != nil {
		return nil, err
	}
	targetSHA, err := gitResolveCommitSHA(ctx, repoDir, ref)
	if err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: %w", err)
	}
	if targetSHA == baseSHA {
		if e.overlays != nil {
			e.overlays.pruneStaleBase(repoDir, baseSHA, rec.SyncedAt)
		}
		ov := &commitOverlay{
			BaseSHA:      baseSHA,
			BaseSyncedAt: rec.SyncedAt,
			TargetSHA:    targetSHA,
		}
		return ov.hideOldText(rec.OldTextDocs), nil
	}
	if _, err := gitResolveCommitSHA(ctx, repoDir, baseSHA); err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: indexed base commit %s is unavailable in git (%w); run sync first", baseSHA, err)
	}

	key := overlayKey{
		repoDir:     repoDir,
		baseSHA:     baseSHA,
		targetSHA:   targetSHA,
		chunkConfig: cfg.ChunkConfigFingerprint(),
	}
	if e.overlays != nil {
		e.overlays.pruneStaleBase(repoDir, baseSHA, rec.SyncedAt)
		if cached, found := e.overlays.get(key); found {
			// Copy struct with current BaseSyncedAt for stability check without mutating cached pointer.
			cp := *cached
			cp.BaseSyncedAt = rec.SyncedAt
			return cp.hideOldText(rec.OldTextDocs), nil
		}
	}

	ov, err := e.buildCommitOverlay(ctx, cfg, repoDir, baseSHA, targetSHA, rec.SyncedAt)
	if err != nil {
		return nil, err
	}
	if e.overlays != nil {
		e.overlays.put(key, ov)
	}
	return ov.hideOldText(rec.OldTextDocs), nil
}

type rawDiffEntry struct {
	srcMode string
	dstMode string
	dstOID  string
	status  byte
	oldPath string
	newPath string
}

func gitRepoSubdirPrefix(ctx context.Context, repoDir string) (string, error) {
	out, err := gitRunStdout(ctx, repoDir, nil, "rev-parse", "--show-prefix")
	if err != nil {
		return "", err
	}
	p := filepath.ToSlash(strings.TrimSuffix(string(out), "\n"))
	if p == "." || p == "./" {
		return "", nil
	}
	if p != "" && !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p, nil
}

func (e *Engine) buildCommitOverlay(ctx context.Context, cfg config.Config, repoDir, baseSHA, targetSHA string, baseSyncedAt time.Time) (*commitOverlay, error) {
	subdirPrefix, err := gitRepoSubdirPrefix(ctx, repoDir)
	if err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: git rev-parse --show-prefix: %w", err)
	}
	// Plumbing diff-tree avoids porcelain diff.* config (e.g. diff.relative) and
	// exposes exact git file modes and destination blob OIDs.
	diffArgs := []string{"diff-tree", "-r", "--no-commit-id", "--raw", "-z", "-M", baseSHA, targetSHA}
	if subdirPrefix != "" {
		diffArgs = append(diffArgs, "--", ".")
	}
	diffOut, err := gitRunStdout(ctx, repoDir, nil, diffArgs...)
	if err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: git diff-tree %s..%s: %w", baseSHA, targetSHA, err)
	}
	entries, err := parseGitDiffTreeRawZ(diffOut)
	if err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: parse git diff-tree: %w", err)
	}
	if subdirPrefix != "" {
		scoped := make([]rawDiffEntry, 0, len(entries))
		for _, ent := range entries {
			inOld := ent.oldPath != "" && strings.HasPrefix(ent.oldPath, subdirPrefix)
			inNew := ent.newPath != "" && strings.HasPrefix(ent.newPath, subdirPrefix)
			switch ent.status {
			case 'R':
				switch {
				case inOld && inNew:
					ent.oldPath = strings.TrimPrefix(ent.oldPath, subdirPrefix)
					ent.newPath = strings.TrimPrefix(ent.newPath, subdirPrefix)
					scoped = append(scoped, ent)
				case inOld && !inNew:
					ent.status = 'D'
					ent.oldPath = strings.TrimPrefix(ent.oldPath, subdirPrefix)
					ent.newPath = ""
					scoped = append(scoped, ent)
				case !inOld && inNew:
					ent.status = 'A'
					ent.newPath = strings.TrimPrefix(ent.newPath, subdirPrefix)
					ent.oldPath = ent.newPath
					scoped = append(scoped, ent)
				}
			case 'D':
				if inOld {
					ent.oldPath = strings.TrimPrefix(ent.oldPath, subdirPrefix)
					scoped = append(scoped, ent)
				}
			default:
				if inNew {
					ent.newPath = strings.TrimPrefix(ent.newPath, subdirPrefix)
					ent.oldPath = ent.newPath
					scoped = append(scoped, ent)
				}
			}
		}
		entries = scoped
	}

	masked := make(map[string]struct{}, len(entries)*2)
	type candidateBlob struct {
		path string
		oid  string
		ext  string
		lang string
	}
	var candidates []candidateBlob

	ov := &commitOverlay{
		BaseSHA:      baseSHA,
		BaseSyncedAt: baseSyncedAt,
		TargetSHA:    targetSHA,
		MaskedPaths:  masked,
		Files:        make(map[string]*overlayFile, len(entries)*2),
	}

	for _, ent := range entries {
		switch ent.status {
		case 'D':
			masked[ent.oldPath] = struct{}{}
			ov.Files[ent.oldPath] = &overlayFile{
				Path:       ent.oldPath,
				Status:     "deleted",
				SkipReason: "not_found",
				Detail:     fmt.Sprintf("file does not exist at commit %s", targetSHA[:min(12, len(targetSHA))]),
			}
		case 'R':
			masked[ent.oldPath] = struct{}{}
			ov.Files[ent.oldPath] = &overlayFile{
				Path:       ent.oldPath,
				Status:     "deleted",
				SkipReason: "not_found",
				Detail:     fmt.Sprintf("file was renamed to %s at commit %s", ent.newPath, targetSHA[:min(12, len(targetSHA))]),
			}
			masked[ent.newPath] = struct{}{}
		default: // A, M, T, C, U
			masked[ent.newPath] = struct{}{}
		}
		if ent.status == 'D' {
			continue
		}
		// Only index regular files (100644, 100755); exclude symlinks (120000) and submodules (160000).
		if !isRegularGitMode(ent.dstMode) {
			topDir, subDir := overlayTopAndSubDir(ent.newPath)
			ov.Files[ent.newPath] = &overlayFile{
				Path:       ent.newPath,
				Status:     "excluded",
				SkipReason: "non_regular_file",
				Detail:     fmt.Sprintf("git mode %s is not a regular file", ent.dstMode),
				TopDir:     topDir,
				SubDir:     subDir,
			}
			continue
		}
		// Pre-filter extensions BEFORE asking git for object sizes or blob payloads.
		ext, lang, include, reason := cfg.ClassifyRepoFile(ent.newPath)
		if !include {
			topDir, subDir := overlayTopAndSubDir(ent.newPath)
			ov.Files[ent.newPath] = &overlayFile{
				Path:       ent.newPath,
				Status:     "excluded",
				SkipReason: "excluded_extension",
				Detail:     reason,
				Ext:        ext,
				Lang:       lang,
				TopDir:     topDir,
				SubDir:     subDir,
			}
			continue
		}
		candidates = append(candidates, candidateBlob{
			path: ent.newPath,
			oid:  ent.dstOID,
			ext:  ext,
			lang: lang,
		})
	}

	if len(masked) > defaultMaxOverlayFiles {
		return nil, fmt.Errorf("commit-pinned ref %q differs from indexed base %s by %d files (exceeds overlay limit %d); run sync first",
			targetSHA, baseSHA[:min(10, len(baseSHA))], len(masked), defaultMaxOverlayFiles)
	}

	// If any index.md was added, deleted, or changed its bundle-discovery header
	// (isIndex / explicit okf_version / license), unchanged descendant .md concepts
	// under the affected subtree(s) may have changed OKFBundle / role / superseded_by
	// resolution. Body-only edits to index.md do NOT expand descendants.
	candidateOIDByPath := make(map[string]string, len(candidates))
	for _, c := range candidates {
		candidateOIDByPath[c.path] = c.oid
	}
	overlayIndexHeaders := make(map[string][]byte)
	if affectedDirs := e.collectBundleAffectingIndexDirs(ctx, repoDir, targetSHA, masked, candidateOIDByPath, ov.Files, overlayIndexHeaders); len(affectedDirs) > 0 && e.store != nil && e.store.DocOutlines != nil {
		var descendantPaths []string
		err := doccodec.ForEachJSON(e.store.DocOutlines, 4096, func(_, raw []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var rec storedDocOutline
			if decodeStoredDocOutline(raw, &rec) != nil || rec.Path == "" {
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(rec.Path), ".md") {
				return nil
			}
			if _, alreadyMasked := masked[rec.Path]; alreadyMasked {
				return nil
			}
			if !pathUnderAnyDir(rec.Path, affectedDirs) {
				return nil
			}
			descendantPaths = append(descendantPaths, rec.Path)
			if len(masked)+len(descendantPaths) > defaultMaxOverlayFiles {
				return fmt.Errorf("commit-pinned ref %q bundle-index change affects more than %d files (exceeds overlay limit %d); run sync first",
					targetSHA, defaultMaxOverlayFiles, defaultMaxOverlayFiles)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(descendantPaths) > 0 {
			descOIDs, err := gitBatchListBlobOIDsAtCommit(ctx, repoDir, subdirPrefix, targetSHA, descendantPaths)
			if err != nil {
				return nil, fmt.Errorf("commit-pinned ref failed closed: list affected OKF descendants at %s: %w", targetSHA, err)
			}
			for _, p := range descendantPaths {
				oid, ok := descOIDs[p]
				if !ok || oid == "" {
					continue
				}
				ext, lang, include, _ := cfg.ClassifyRepoFile(p)
				if !include || lang != "markdown" {
					continue
				}
				masked[p] = struct{}{}
				candidates = append(candidates, candidateBlob{
					path: p,
					oid:  oid,
					ext:  ext,
					lang: lang,
				})
			}
		}
	}

	if len(candidates) == 0 {
		return ov, nil
	}

	// Inspect sizes by blob OID before reading any payload (immune to newlines in paths and prevents OOM).
	oids := make([]string, len(candidates))
	for i, c := range candidates {
		oids[i] = c.oid
	}
	sizes, err := gitBatchCheckBlobSizes(ctx, repoDir, oids)
	if err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: check blob sizes at %s: %w", targetSHA, err)
	}

	var toRead []candidateBlob
	var totalBytes int64
	for _, c := range candidates {
		sz, ok := sizes[c.oid]
		if !ok {
			return nil, fmt.Errorf("commit-pinned ref failed closed: expected blob %s for %q is missing at %s", c.oid, c.path, targetSHA)
		}
		topDir, subDir := overlayTopAndSubDir(c.path)
		if sz == 0 {
			ov.Files[c.path] = &overlayFile{
				Path:       c.path,
				Status:     "excluded",
				SkipReason: "empty_or_binary",
				Detail:     "file is empty",
				Ext:        c.ext,
				Lang:       c.lang,
				TopDir:     topDir,
				SubDir:     subDir,
			}
			continue
		}
		if cfg.MaxFileBytes > 0 && sz > cfg.MaxFileBytes {
			ov.Files[c.path] = &overlayFile{
				Path:       c.path,
				Status:     "excluded",
				SkipReason: "too_large",
				Detail:     fmt.Sprintf("file size %d exceeds max_file_bytes %d", sz, cfg.MaxFileBytes),
				Ext:        c.ext,
				Lang:       c.lang,
				TopDir:     topDir,
				SubDir:     subDir,
			}
			// Preserve bounded frontmatter header for oversized changed index.md
			// so okf.DiscoverBundleRoots still sees its bundle root metadata.
			if c.path == "index.md" || strings.HasSuffix(c.path, "/index.md") {
				if _, cached := overlayIndexHeaders[c.path]; !cached {
					if hdr, hErr := gitReadBlobPrefixByOID(ctx, repoDir, c.oid, okf.MaxFrontmatterBytes+64); hErr == nil && len(hdr) > 0 {
						overlayIndexHeaders[c.path] = hdr
					}
				}
			}
			continue
		}
		totalBytes += sz
		if totalBytes > defaultMaxOverlayTotalBytes {
			return nil, fmt.Errorf("commit-pinned ref %q eligible overlay delta exceeds %d MiB budget; run sync first",
				targetSHA[:min(12, len(targetSHA))], defaultMaxOverlayTotalBytes>>20)
		}
		toRead = append(toRead, c)
	}
	if len(toRead) == 0 {
		return ov, nil
	}

	readOIDs := make([]string, len(toRead))
	for i, c := range toRead {
		readOIDs[i] = c.oid
	}
	blobsByOID, err := gitBatchReadBlobsByOID(ctx, repoDir, readOIDs)
	if err != nil {
		return nil, fmt.Errorf("commit-pinned ref failed closed: read blobs at %s: %w", targetSHA, err)
	}

	spec := e.store.TextAnalyzerFor(e.store.RepoChunks)
	overlayBlobsByPath := make(map[string][]byte, len(toRead))
	var mdPaths []string
	for _, c := range toRead {
		if blob, exists := blobsByOID[c.oid]; exists {
			overlayBlobsByPath[c.path] = blob
			if c.lang == "markdown" {
				mdPaths = append(mdPaths, c.path)
			}
		}
	}

	var overlayBundleReg *okf.BundleRegistry
	if len(mdPaths) > 0 {
		overlayBundleReg = okf.DiscoverBundleRoots(mdPaths, cfg.IsCorpus(), func(idxPath string) ([]byte, bool) {
			return e.readOverlayBundleIndexHeader(ctx, repoDir, subdirPrefix, targetSHA, idxPath, ov.MaskedPaths, overlayBlobsByPath, overlayIndexHeaders)
		})
	}

	existsCache := make(map[string]bool)
	existsInTargetTree := func(repoRelPath string) bool {
		norm := okf.NormalizeRelPath(repoRelPath)
		if norm == "" {
			return false
		}
		if _, inOverlay := overlayBlobsByPath[norm]; inOverlay {
			return true
		}
		if _, masked := ov.MaskedPaths[norm]; masked {
			return false
		}
		if cached, ok := existsCache[norm]; ok {
			return cached
		}
		exists := false
		parentID := []byte(store.EncodeParentID(norm))
		if e != nil && e.store != nil {
			if e.store.RepoFilesMeta != nil {
				if raw, gErr := e.store.RepoFilesMeta.Get(parentID); gErr == nil && len(raw) > 0 {
					exists = true
				}
			}
			if !exists && e.store.DocOutlines != nil {
				if raw, gErr := doccodec.GetJSON(e.store.DocOutlines, parentID); gErr == nil && len(raw) > 0 {
					exists = true
				}
			}
		}
		if !exists && repoDir != "" && targetSHA != "" {
			treePath := norm
			if subdirPrefix != "" {
				treePath = subdirPrefix + norm
			}
			if out, gErr := gitRunStdout(ctx, repoDir, nil, "--literal-pathspecs", "ls-tree", "--full-tree", "-z", targetSHA, "--", treePath); gErr == nil && len(out) > 0 {
				for _, tok := range bytes.Split(out, []byte{0}) {
					if len(tok) == 0 {
						continue
					}
					entry := string(tok)
					tabIdx := strings.IndexByte(entry, '\t')
					if tabIdx < 0 {
						continue
					}
					fields := strings.Fields(entry[:tabIdx])
					if len(fields) < 3 {
						continue
					}
					mode, objType := fields[0], fields[1]
					gotPath := filepath.ToSlash(entry[tabIdx+1:])
					if objType == "blob" && isRegularGitMode(mode) && gotPath == treePath {
						exists = true
						break
					}
				}
			}
		}
		existsCache[norm] = exists
		return exists
	}

	for _, c := range toRead {
		blob, exists := blobsByOID[c.oid]
		if !exists {
			return nil, fmt.Errorf("commit-pinned ref failed closed: expected blob %s for %q could not be read at %s", c.oid, c.path, targetSHA)
		}
		var bInfo okf.BundleInfo
		var inBundle bool
		if c.lang == "markdown" && overlayBundleReg != nil {
			inBundle, bInfo = overlayBundleReg.BundleForPath(c.path)
		}
		ov.Files[c.path] = buildOverlayFileWithOKF(cfg, spec, c.path, blob, bInfo, inBundle, existsInTargetTree)
	}
	return ov, nil
}

func (e *Engine) readOverlayBundleIndexHeader(
	ctx context.Context,
	repoDir, subdirPrefix, targetSHA, idxPath string,
	maskedPaths map[string]struct{},
	overlayBlobsByPath map[string][]byte,
	overlayIndexHeaders map[string][]byte,
) ([]byte, bool) {
	// 1. Check overlay additions/modifications first (including bounded 16 KiB headers for oversized index.md).
	if blob, inOverlay := overlayBlobsByPath[idxPath]; inOverlay {
		return blob, true
	}
	if hdr, inHeaders := overlayIndexHeaders[idxPath]; inHeaders {
		return hdr, true
	}
	// 2. Honor overlay deletions/exclusions (do not fall back to base index).
	if _, masked := maskedPaths[idxPath]; masked {
		return nil, false
	}
	// 3. Check base TreeDB ColDocOutlines for unchanged index.md (avoiding git subprocesses).
	if e != nil && e.store != nil && e.store.DocOutlines != nil {
		if rawOutline, err := doccodec.GetJSON(e.store.DocOutlines, []byte(store.EncodeParentID(idxPath))); err == nil && len(rawOutline) > 0 {
			var rec storedDocOutline
			if decodeStoredDocOutline(rawOutline, &rec) == nil {
				if rec.OKFRole == string(okf.RoleBundleIndex) && (rec.OKFSpecVersion != "" || rec.OKFLicense != "") {
					var hdr strings.Builder
					hdr.WriteString("---\n")
					if rec.OKFSpecVersion != "" {
						fmt.Fprintf(&hdr, "okf_version: %q\n", rec.OKFSpecVersion)
					}
					if rec.OKFLicense != "" {
						fmt.Fprintf(&hdr, "license: %q\n", rec.OKFLicense)
					}
					if rec.DocTitle != "" {
						fmt.Fprintf(&hdr, "title: %q\n", rec.DocTitle)
					}
					if rec.OKFDescription != "" {
						fmt.Fprintf(&hdr, "description: %q\n", rec.OKFDescription)
					}
					hdr.WriteString("---\n")
					return []byte(hdr.String()), true
				}
				if rec.OKFRole == string(okf.RoleSubIndex) || rec.OKFRole == string(okf.RoleBundleIndex) {
					return []byte("# index\n"), true
				}
			}
		}
	}
	// 4. Fallback: read bounded frontmatter prefix of git tree blob at targetSHA
	// for unchanged index.md not in DocOutlines.
	if repoDir != "" && targetSHA != "" {
		treePath := idxPath
		if subdirPrefix != "" {
			treePath = subdirPrefix + idxPath
		}
		if blob, err := gitReadBlobPrefixByOID(ctx, repoDir, targetSHA+":"+treePath, okf.MaxFrontmatterBytes+64); err == nil && len(blob) > 0 {
			return blob, true
		}
	}
	return nil, false
}

func (e *Engine) collectBundleAffectingIndexDirs(
	ctx context.Context,
	repoDir, targetSHA string,
	masked map[string]struct{},
	candidateOIDByPath map[string]string,
	overlayFiles map[string]*overlayFile,
	overlayIndexHeaders map[string][]byte,
) []string {
	var dirs []string
	seen := make(map[string]struct{})
	addDir := func(dir string) {
		if _, dup := seen[dir]; !dup {
			seen[dir] = struct{}{}
			dirs = append(dirs, dir)
		}
	}

	for p := range masked {
		if p != "index.md" && !strings.HasSuffix(p, "/index.md") {
			continue
		}
		dir := ""
		if p != "index.md" {
			dir = strings.TrimSuffix(p, "/index.md")
		}
		// Deletion or non-regular replacement always affects bundle discovery.
		if f, exists := overlayFiles[p]; exists && f != nil && f.Status == "deleted" {
			addDir(dir)
			continue
		}
		oid, hasOID := candidateOIDByPath[p]
		if !hasOID || oid == "" {
			addDir(dir)
			continue
		}

		// Compare base ColDocOutlines bundle-discovery inputs against the target
		// commit's bounded 16 KiB frontmatter header; skip body-only edits.
		var baseExists, baseIsIndex, baseExplicit bool
		var baseVer, baseLic string
		if e != nil && e.store != nil && e.store.DocOutlines != nil {
			if rawOutline, err := doccodec.GetJSON(e.store.DocOutlines, []byte(store.EncodeParentID(p))); err == nil && len(rawOutline) > 0 {
				var rec storedDocOutline
				if decodeStoredDocOutline(rawOutline, &rec) == nil {
					baseExists = true
					baseIsIndex = rec.OKFRole == string(okf.RoleBundleIndex) || rec.OKFRole == string(okf.RoleSubIndex)
					baseVer = rec.OKFSpecVersion
					baseLic = rec.OKFLicense
					baseExplicit = rec.OKFRole == string(okf.RoleBundleIndex) && (baseVer != "" || baseLic != "")
				}
			}
		}
		if !baseExists {
			// Newly added index.md (or previously unindexed) always affects bundle discovery.
			addDir(dir)
			continue
		}

		hdr, err := gitReadBlobPrefixByOID(ctx, repoDir, oid, okf.MaxFrontmatterBytes+64)
		if err != nil {
			// Fail safe: if header cannot be inspected, treat as bundle-affecting.
			addDir(dir)
			continue
		}
		if len(hdr) > 0 {
			overlayIndexHeaders[p] = hdr
		}
		doc := okf.ParseDocument(p, dir, hdr)
		newVer := ""
		newLic := ""
		newExplicit := false
		if doc.FrontmatterErr == nil {
			newVer = doc.OKFSpecVersion
			newLic = doc.License
			newExplicit = newVer != "" || newLic != ""
		}
		if !baseIsIndex || baseExplicit != newExplicit || baseVer != newVer || baseLic != newLic {
			addDir(dir)
		}
	}
	return dirs
}

func gitReadBlobPrefixByOID(ctx context.Context, repoDir, oid string, maxBytes int64) ([]byte, error) {
	if repoDir == "" || oid == "" || maxBytes <= 0 {
		return nil, nil
	}
	cmd := exec.CommandContext(ctx, "git", "--no-replace-objects", "-C", repoDir, "cat-file", "blob", oid)
	cmd.Env = scrubbedGitEnv()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	buf, readErr := io.ReadAll(io.LimitReader(stdout, maxBytes))
	_ = stdout.Close()
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if len(buf) == 0 && waitErr != nil {
		return nil, waitErr
	}
	return buf, nil
}

func pathUnderAnyDir(relPath string, dirs []string) bool {
	for _, dir := range dirs {
		if dir == "" {
			return true
		}
		if strings.HasPrefix(relPath, dir+"/") {
			return true
		}
	}
	return false
}

func gitBatchListBlobOIDsAtCommit(ctx context.Context, repoDir, subdirPrefix, targetSHA string, relPaths []string) (map[string]string, error) {
	if len(relPaths) == 0 {
		return nil, nil
	}
	args := make([]string, 0, len(relPaths)+6)
	args = append(args, "--literal-pathspecs", "ls-tree", "--full-tree", "-z", targetSHA, "--")
	for _, p := range relPaths {
		if subdirPrefix != "" {
			args = append(args, subdirPrefix+p)
		} else {
			args = append(args, p)
		}
	}
	rawOut, err := gitRunStdout(ctx, repoDir, nil, args...)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(relPaths))
	for _, tok := range bytes.Split(rawOut, []byte{0}) {
		if len(tok) == 0 {
			continue
		}
		entry := string(tok)
		tabIdx := strings.IndexByte(entry, '\t')
		if tabIdx < 0 {
			continue
		}
		fields := strings.Fields(entry[:tabIdx])
		if len(fields) < 3 {
			continue
		}
		mode, objType, oid := fields[0], fields[1], fields[2]
		if objType != "blob" || !isRegularGitMode(mode) {
			continue
		}
		p := filepath.ToSlash(entry[tabIdx+1:])
		if subdirPrefix != "" {
			if !strings.HasPrefix(p, subdirPrefix) {
				continue
			}
			p = strings.TrimPrefix(p, subdirPrefix)
		}
		out[p] = oid
	}
	return out, nil
}

func isRegularGitMode(mode string) bool {
	return mode == "100644" || mode == "100755"
}

// parseGitDiffTreeRawZ parses `git diff-tree -r --no-commit-id --raw -z -M` output.
// Each record has: ":<srcMode> <dstMode> <srcOID> <dstOID> <status>\0<path>\0"
// (or two NUL-terminated paths for R/C).
func parseGitDiffTreeRawZ(raw []byte) ([]rawDiffEntry, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	tokens := bytes.Split(raw, []byte{0})
	if len(tokens) > 0 && len(tokens[len(tokens)-1]) == 0 {
		tokens = tokens[:len(tokens)-1]
	}
	var out []rawDiffEntry
	for i := 0; i < len(tokens); {
		meta := string(tokens[i])
		i++
		if meta == "" {
			continue
		}
		if !strings.HasPrefix(meta, ":") {
			return nil, fmt.Errorf("unexpected diff-tree meta token %q", meta)
		}
		fields := strings.Fields(meta[1:])
		if len(fields) < 5 {
			return nil, fmt.Errorf("malformed diff-tree meta %q", meta)
		}
		status := fields[4][0]
		ent := rawDiffEntry{
			srcMode: fields[0],
			dstMode: fields[1],
			dstOID:  fields[3],
			status:  status,
		}
		switch status {
		case 'R', 'C':
			if i+1 >= len(tokens) {
				return nil, fmt.Errorf("truncated rename/copy entry for %q", meta)
			}
			ent.oldPath = filepath.ToSlash(string(tokens[i]))
			ent.newPath = filepath.ToSlash(string(tokens[i+1]))
			i += 2
		case 'D':
			if i >= len(tokens) {
				return nil, fmt.Errorf("truncated delete entry for %q", meta)
			}
			ent.oldPath = filepath.ToSlash(string(tokens[i]))
			i++
		default:
			if i >= len(tokens) {
				return nil, fmt.Errorf("truncated entry for %q", meta)
			}
			p := filepath.ToSlash(string(tokens[i]))
			ent.oldPath = p
			ent.newPath = p
			i++
		}
		out = append(out, ent)
	}
	return out, nil
}

func gitBatchCheckBlobSizes(ctx context.Context, repoDir string, oids []string) (map[string]int64, error) {
	seen := make(map[string]struct{}, len(oids))
	unique := make([]string, 0, len(oids))
	var in bytes.Buffer
	for _, oid := range oids {
		if _, dup := seen[oid]; dup {
			continue
		}
		seen[oid] = struct{}{}
		unique = append(unique, oid)
		in.WriteString(oid)
		in.WriteByte('\n')
	}
	rawOut, err := gitRunStdout(ctx, repoDir, &in, "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(rawOut), "\n"), "\n")
	if len(lines) != len(unique) {
		return nil, fmt.Errorf("cat-file --batch-check returned %d lines for %d OIDs", len(lines), len(unique))
	}
	out := make(map[string]int64, len(unique))
	for i, line := range lines {
		if strings.HasSuffix(line, " missing") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			return nil, fmt.Errorf("unexpected cat-file --batch-check line %q", line)
		}
		if fields[1] != "blob" {
			continue
		}
		sz, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || sz < 0 {
			return nil, fmt.Errorf("invalid blob size in %q", line)
		}
		out[unique[i]] = sz
	}
	return out, nil
}

func gitBatchReadBlobsByOID(ctx context.Context, repoDir string, oids []string) (map[string][]byte, error) {
	seen := make(map[string]struct{}, len(oids))
	unique := make([]string, 0, len(oids))
	var in bytes.Buffer
	for _, oid := range oids {
		if _, dup := seen[oid]; dup {
			continue
		}
		seen[oid] = struct{}{}
		unique = append(unique, oid)
		in.WriteString(oid)
		in.WriteByte('\n')
	}
	rawOut, err := gitRunStdout(ctx, repoDir, &in, "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	reader := bufio.NewReader(bytes.NewReader(rawOut))
	out := make(map[string][]byte, len(unique))
	for _, oid := range unique {
		hdr, err := reader.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("cat-file header for %q: %w", oid, err)
		}
		hdr = strings.TrimSuffix(hdr, "\n")
		if strings.HasSuffix(hdr, " missing") {
			continue
		}
		fields := strings.Fields(hdr)
		if len(fields) < 3 {
			return nil, fmt.Errorf("unexpected cat-file header %q for %q", hdr, oid)
		}
		objType := fields[1]
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return nil, fmt.Errorf("invalid cat-file size in %q for %q", hdr, oid)
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(reader, buf); err != nil {
			return nil, fmt.Errorf("cat-file read body for %q: %w", oid, err)
		}
		if b, err := reader.ReadByte(); err != nil || b != '\n' {
			if err != nil {
				return nil, fmt.Errorf("cat-file read trailing newline for %q: %w", oid, err)
			}
			return nil, fmt.Errorf("cat-file expected LF after %q, got %q", oid, b)
		}
		if objType == "blob" {
			out[oid] = buf
		}
	}
	return out, nil
}

// classifyCommitPath inspects path strictly inside git commit targetSHA (never
// touching the live working tree) for GetFileContextAtRef when no base chunks exist.
func classifyCommitPath(ctx context.Context, cfg config.Config, repoDir, targetSHA, lookupPath string) (status, skipReason, detail string) {
	prefix, _ := gitRepoSubdirPrefix(ctx, repoDir)
	return classifyCommitPathWithPrefix(ctx, cfg, repoDir, prefix, targetSHA, lookupPath)
}

func classifyCommitPathWithPrefix(ctx context.Context, cfg config.Config, repoDir, subdirPrefix, targetSHA, lookupPath string) (status, skipReason, detail string) {
	if strings.TrimSpace(lookupPath) == "" {
		return "not_found", "not_found", "empty path"
	}
	treePath := lookupPath
	if subdirPrefix != "" {
		treePath = subdirPrefix + lookupPath
	}
	out, err := gitRunStdout(ctx, repoDir, nil, "--literal-pathspecs", "ls-tree", "--full-tree", "-z", targetSHA, "--", treePath)
	if err != nil || len(out) == 0 {
		return "not_found", "not_found", fmt.Sprintf("file does not exist at commit %s", targetSHA[:min(12, len(targetSHA))])
	}
	// Format: "<mode> <type> <oid>\t<path>\0"
	entry := strings.TrimSuffix(string(bytes.Split(out, []byte{0})[0]), "\n")
	tabIdx := strings.IndexByte(entry, '\t')
	if tabIdx < 0 {
		return "not_found", "not_found", fmt.Sprintf("file does not exist at commit %s", targetSHA[:min(12, len(targetSHA))])
	}
	fields := strings.Fields(entry[:tabIdx])
	if len(fields) < 3 {
		return "not_found", "not_found", fmt.Sprintf("file does not exist at commit %s", targetSHA[:min(12, len(targetSHA))])
	}
	mode, objType, oid := fields[0], fields[1], fields[2]
	if objType != "blob" || !isRegularGitMode(mode) {
		return "excluded", "non_regular_file", fmt.Sprintf("git entry at commit %s has mode %s (%s)", targetSHA[:min(12, len(targetSHA))], mode, objType)
	}
	_, _, include, reason := cfg.ClassifyRepoFile(lookupPath)
	if !include {
		return "excluded", "excluded_extension", reason
	}
	sizes, err := gitBatchCheckBlobSizes(ctx, repoDir, []string{oid})
	if err == nil {
		if sz, ok := sizes[oid]; ok {
			if sz == 0 {
				return "excluded", "empty_or_binary", "file is empty at commit"
			}
			if cfg.MaxFileBytes > 0 && sz > cfg.MaxFileBytes {
				return "excluded", "too_large", fmt.Sprintf("file size %d exceeds max_file_bytes %d", sz, cfg.MaxFileBytes)
			}
		}
	}
	return "excluded", "empty_or_binary", "file has no indexed text chunks at commit"
}

func buildOverlayFile(cfg config.Config, spec store.TextAnalyzerSpec, normPath string, raw []byte) *overlayFile {
	return buildOverlayFileWithOKF(cfg, spec, normPath, raw, okf.BundleInfo{}, false, nil)
}

func buildOverlayFileReviewOnly(cfg config.Config, spec store.TextAnalyzerSpec, normPath string, raw []byte) *overlayFile {
	return buildOverlayFileWithOKFAndChunks(cfg, spec, normPath, raw, okf.BundleInfo{}, false, nil, false)
}

func buildOverlayFileWithOKF(cfg config.Config, spec store.TextAnalyzerSpec, normPath string, raw []byte, bundleInfo okf.BundleInfo, inBundle bool, existsInRepo func(string) bool) *overlayFile {
	return buildOverlayFileWithOKFAndChunks(cfg, spec, normPath, raw, bundleInfo, inBundle, existsInRepo, true)
}

func buildOverlayFileWithOKFAndChunks(cfg config.Config, spec store.TextAnalyzerSpec, normPath string, raw []byte, bundleInfo okf.BundleInfo, inBundle bool, existsInRepo func(string) bool, includeChunks bool) *overlayFile {
	ext, lang, include, reason := cfg.ClassifyRepoFile(normPath)
	topDir, subDir := overlayTopAndSubDir(normPath)
	f := &overlayFile{
		Path:   normPath,
		Ext:    ext,
		Lang:   lang,
		TopDir: topDir,
		SubDir: subDir,
	}
	if !include {
		f.Status = "excluded"
		f.SkipReason = "excluded_extension"
		f.Detail = reason
		return f
	}
	if cfg.MaxFileBytes > 0 && int64(len(raw)) > cfg.MaxFileBytes {
		f.Status = "excluded"
		f.SkipReason = "too_large"
		f.Detail = fmt.Sprintf("file size %d exceeds max_file_bytes %d", len(raw), cfg.MaxFileBytes)
		return f
	}
	if len(raw) == 0 || bytes.IndexByte(raw[:min(len(raw), 8192)], 0) >= 0 {
		f.Status = "excluded"
		f.SkipReason = "empty_or_binary"
		f.Detail = "file is empty or contains NUL bytes"
		return f
	}

	needsOKF := lang == "markdown" && (inBundle || okf.HasLeadingFrontmatterDelimiter(raw))
	chunkTitle := filepath.Base(normPath)
	var chunks []simpleOverlayChunk
	if includeChunks || needsOKF {
		text := sanitizeOverlayUTF8(string(raw))
		var parsedOKF *okf.ParsedDocument
		if needsOKF {
			parsedOKF = okf.ParseDocument(normPath, bundleInfo.Root, []byte(text))
		}

		chunkText := text
		bodyLineOffset := 0
		if parsedOKF != nil && parsedOKF.HasFrontmatter && parsedOKF.FrontmatterErr == nil {
			off := parsedOKF.BodyByteOffset
			if off > len(text) {
				off = len(text)
			}
			bodyLineOffset = strings.Count(text[:off], "\n")
			chunkText = text[off:]
		}

		if includeChunks {
			if parsedOKF != nil && parsedOKF.HasFrontmatter && parsedOKF.FrontmatterErr == nil &&
				(parsedOKF.Role == okf.RoleConcept || parsedOKF.Role == okf.RoleBundleIndex) &&
				strings.TrimSpace(chunkText) == "" {
				line := max(1, bodyLineOffset)
				chunks = []simpleOverlayChunk{{
					text:      "",
					startLine: line,
					endLine:   line,
				}}
			} else {
				chunks = chunkOverlayText(cfg, lang, chunkText)
				if bodyLineOffset > 0 {
					for i := range chunks {
						chunks[i].startLine += bodyLineOffset
						chunks[i].endLine += bodyLineOffset
					}
				}
			}
			if len(chunks) == 0 {
				f.Status = "excluded"
				f.SkipReason = "empty_or_binary"
				return f
			}
		}

		if parsedOKF != nil {
			f.OKFParsed = true
			if inBundle || parsedOKF.Role == okf.RoleConcept {
				f.OKFBundle = bundleInfo.CanonicalBundleKey()
			}
			if parsedOKF.Role == okf.RoleConcept {
				f.OKFIsConcept = true
				f.OKFType = parsedOKF.Type
				f.OKFTags = parsedOKF.Tags
				f.OKFStatus = parsedOKF.Status
				f.OKFTrust = string(parsedOKF.TrustTier)
				f.OKFStaleAfter = parsedOKF.StaleAfterUnix
				f.OKFHasStaleAfter = parsedOKF.HasStaleAfter
				f.OKFStaleMalformed = parsedOKF.MalformedStaleAfter
				f.OKFAttested = parsedOKF.AttestedDefined
				if parsedOKF.SupersededBy != "" {
					f.OKFSupersededBy = parsedOKF.SupersededBy
					res := okf.ResolveInBundleTarget(bundleInfo.Root, normPath, parsedOKF.SupersededBy, bundleInfo.AllowV02RootFallback(), existsInRepo)
					if res.Kind == okf.TargetInBundle && res.RepoRelPath != "" {
						f.OKFSupersededBy = res.RepoRelPath
					}
				}
				if parsedOKF.EffectiveTitle != "" {
					chunkTitle = sanitizeOverlayUTF8(parsedOKF.EffectiveTitle)
				}
			} else if parsedOKF.Role == okf.RoleBundleIndex && parsedOKF.EffectiveTitle != "" {
				chunkTitle = sanitizeOverlayUTF8(parsedOKF.EffectiveTitle)
			}
		}
	}

	parentID := store.EncodeParentID(normPath)
	f.Status = "indexed"
	if includeChunks {
		f.Chunks = make([]overlayChunk, 0, len(chunks))
		for i, ch := range chunks {
			f.Chunks = append(f.Chunks, overlayChunk{
				ID:           chunking.ChildDocumentID(parentID, i),
				Path:         normPath,
				Title:        chunkTitle,
				Heading:      ch.heading,
				Ext:          ext,
				Lang:         lang,
				TopDir:       topDir,
				SubDir:       subDir,
				StartLine:    ch.startLine,
				EndLine:      ch.endLine,
				ChunkOrdinal: i,
				ChunkCount:   len(chunks),
				Body:         ch.text,
			})
		}
	}

	extracted, extractedEdges, _ := symbols.ExtractWithEdges(lang, normPath, raw)
	f.Contracts = ingestcontracts.ExtractHTTP(lang, normPath, raw, extracted)
	if len(extracted) > 0 {
		f.Symbols = make([]storedSymbolDoc, 0, len(extracted))
		for i, sym := range extracted {
			f.Symbols = append(f.Symbols, storedSymbolDoc{
				ID:            chunking.ChildDocumentID(parentID, i),
				Name:          sanitizeOverlayUTF8(sym.Name),
				NameLower:     strings.ToLower(sanitizeOverlayUTF8(sym.Name)),
				QualifiedName: sanitizeOverlayUTF8(sym.QualifiedName),
				Kind:          sym.Kind,
				Lang:          sym.Lang,
				Path:          normPath,
				TopDir:        topDir,
				StartLine:     sym.StartLine,
				EndLine:       sym.EndLine,
				Sig:           sanitizeOverlayUTF8(sym.Sig),
				IsDef:         sym.IsDef,
				IsExported:    sym.IsExported,
			})
		}
	}
	if len(extractedEdges) > 0 {
		f.Edges = make([]storedEdgeDoc, 0, len(extractedEdges))
		for i, edge := range extractedEdges {
			cName := sanitizeOverlayUTF8(edge.CallerName)
			tName := sanitizeOverlayUTF8(edge.CalleeName)
			f.Edges = append(f.Edges, storedEdgeDoc{
				ID:                  chunking.ChildDocumentID(parentID, i),
				CallerName:          cName,
				CallerLower:         strings.ToLower(cName),
				CallerQualifiedName: sanitizeOverlayUTF8(edge.CallerQualifiedName),
				CallerKind:          edge.CallerKind,
				CallerStartLine:     edge.CallerStartLine,
				CallerEndLine:       edge.CallerEndLine,
				CalleeName:          tName,
				CalleeLower:         strings.ToLower(tName),
				CalleeQualifiedName: sanitizeOverlayUTF8(edge.CalleeQualifiedName),
				Kind:                edge.Kind,
				Lang:                edge.Lang,
				Path:                normPath,
				TopDir:              topDir,
				Line:                edge.Line,
				Snippet:             sanitizeOverlayUTF8(edge.Snippet),
			})
		}
	}
	return f
}

type simpleOverlayChunk struct {
	text      string
	heading   string
	startLine int
	endLine   int
}

// utf8LineCursor is a 24-byte stack cursor tracking simultaneous UTF-8 byte
// offset, rune index, and 1-based line number while scanning monotonically forward.
type utf8LineCursor struct {
	bytePos int
	runeIdx int
	line    int
}

func (c *utf8LineCursor) advanceToRune(text string, targetRune int) {
	for c.runeIdx < targetRune && c.bytePos < len(text) {
		b := text[c.bytePos]
		if b < utf8.RuneSelf {
			if b == '\n' {
				c.line++
			}
			c.bytePos++
			c.runeIdx++
			continue
		}
		_, sz := utf8.DecodeRuneInString(text[c.bytePos:])
		c.bytePos += sz
		c.runeIdx++
	}
}

type overlaySepSpec struct {
	raw                   string
	runeLen               int
	splitBeforeStructural bool
	keepLeadingNewline    bool
}

var (
	overlaySepOnce      sync.Once
	overlayMarkdownSeps []overlaySepSpec
	overlayCodeSeps     []overlaySepSpec
	overlayLaTeXSeps    []overlaySepSpec
)

func isOverlayDelimiterOnlySep(runes []rune) bool {
	if len(runes) == 0 {
		return false
	}
	for _, r := range runes {
		if unicode.IsSpace(r) {
			continue
		}
		switch r {
		case '.', '!', '?', ';', ',':
			continue
		default:
			return false
		}
	}
	return true
}

func compileOverlaySepSpecs(rawSeps []string) []overlaySepSpec {
	out := make([]overlaySepSpec, len(rawSeps))
	for i, sep := range rawSeps {
		if sep == "" {
			out[i] = overlaySepSpec{}
			continue
		}
		rs := []rune(sep)
		structural := !isOverlayDelimiterOnlySep(rs)
		out[i] = overlaySepSpec{
			raw:                   sep,
			runeLen:               len(rs),
			splitBeforeStructural: structural,
			keepLeadingNewline:    structural && len(rs) > 1 && rs[0] == '\n',
		}
	}
	return out
}

func getOverlaySepSpecs(lang string) ([]overlaySepSpec, func() []string) {
	overlaySepOnce.Do(func() {
		overlayMarkdownSeps = compileOverlaySepSpecs(chunking.MarkdownSeparators())
		overlayCodeSeps = compileOverlaySepSpecs(chunking.CodeSeparators())
		overlayLaTeXSeps = compileOverlaySepSpecs(chunking.LaTeXSeparators())
	})
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "go", "python", "lean", "coq", "rust", "typescript", "ts", "javascript", "js",
		"c", "cpp", "java", "kotlin", "ruby", "php", "shell", "sql":
		return overlayCodeSeps, chunking.CodeSeparators
	case "tex", "latex":
		return overlayLaTeXSeps, chunking.LaTeXSeparators
	default:
		return overlayMarkdownSeps, chunking.MarkdownSeparators
	}
}

// recursiveOverlayChunkEnd finds the recursive split end rune in [startCur, capCur]
// directly over valid UTF-8 text without allocating []rune or []int tables.
func recursiveOverlayChunkEnd(text string, startCur, capCur utf8LineCursor, overlap int, seps []overlaySepSpec) int {
	window := text[startCur.bytePos:capCur.bytePos]
	windowRunes := capCur.runeIdx - startCur.runeIdx
	asciiWindow := len(window) == windowRunes
	minCandidate := startCur.runeIdx + overlap

	for _, sep := range seps {
		if sep.raw == "" {
			return capCur.runeIdx
		}
		sepByteLen := len(sep.raw)
		if windowRunes < sep.runeLen || len(window) < sepByteLen {
			continue
		}
		last := 0
		pos := 0
		bPos := 0
		rOff := 0
		for pos <= len(window)-sepByteLen {
			rel := strings.Index(window[pos:], sep.raw)
			if rel < 0 {
				break
			}
			matchByte := pos + rel
			var matchRune int
			if asciiWindow {
				matchRune = startCur.runeIdx + matchByte
			} else {
				rOff += utf8.RuneCountInString(window[bPos:matchByte])
				bPos = matchByte
				matchRune = startCur.runeIdx + rOff
			}
			var cand int
			if sep.splitBeforeStructural {
				if sep.keepLeadingNewline {
					cand = matchRune + 1
				} else {
					cand = matchRune
				}
			} else {
				cand = matchRune + sep.runeLen
			}
			if cand > minCandidate {
				last = cand
			}
			pos = matchByte + sepByteLen
			if !asciiWindow {
				bPos = pos
				rOff += sep.runeLen
			}
		}
		if last != 0 {
			return last
		}
	}
	return capCur.runeIdx
}

// snapOverlayOverlapStart advances startCur from prevStart to the snapped next
// chunk start cursor in [end-overlap, end), matching chunking.snapOverlapStart.
func snapOverlayOverlapStart(text string, startCur, endCur utf8LineCursor, overlap int) utf8LineCursor {
	end := endCur.runeIdx
	if overlap <= 0 {
		startCur.advanceToRune(text, end)
		return startCur
	}
	rawStart := end - overlap
	var prevRune rune
	rawCur := startCur
	if rawStart > 0 {
		rawCur.advanceToRune(text, rawStart-1)
		b := text[rawCur.bytePos]
		if b < utf8.RuneSelf {
			prevRune = rune(b)
			if b == '\n' {
				rawCur.line++
			}
			rawCur.bytePos++
			rawCur.runeIdx++
		} else {
			r, sz := utf8.DecodeRuneInString(text[rawCur.bytePos:])
			prevRune = r
			rawCur.bytePos += sz
			rawCur.runeIdx++
		}
		if prevRune == '\n' {
			return rawCur
		}
	} else {
		rawCur.advanceToRune(text, 0)
	}

	cur := rawCur
	var firstSpaceCur utf8LineCursor
	hasFirstSpace := false
	for cur.runeIdx+1 < end && cur.bytePos < endCur.bytePos {
		b := text[cur.bytePos]
		var r rune
		if b < utf8.RuneSelf {
			r = rune(b)
			if b == '\n' {
				cur.line++
			}
			cur.bytePos++
			cur.runeIdx++
		} else {
			var sz int
			r, sz = utf8.DecodeRuneInString(text[cur.bytePos:])
			cur.bytePos += sz
			cur.runeIdx++
		}
		if r == '\n' {
			return cur
		}
		if !hasFirstSpace && unicode.IsSpace(r) {
			firstSpaceCur = cur
			hasFirstSpace = true
		}
	}
	if rawStart > 0 && unicode.IsSpace(prevRune) {
		return rawCur
	}
	if hasFirstSpace {
		return firstSpaceCur
	}
	return rawCur
}

// mapRawChunksWithCursors maps precomputed rune-offset chunks to 1-based line
// bounds using two independent monotonic 24-byte stack cursors (startCur and
// endCur) because overlapping chunks have rc[i].StartOffset < rc[i-1].EndOffset.
func mapRawChunksWithCursors(text string, rawChunks []chunking.Chunk) []simpleOverlayChunk {
	startCur := utf8LineCursor{line: 1}
	endCur := utf8LineCursor{line: 1}
	out := make([]simpleOverlayChunk, 0, len(rawChunks))
	for _, rc := range rawChunks {
		sIdx := rc.StartOffset
		if sIdx < 0 {
			sIdx = 0
		}
		if sIdx < startCur.runeIdx {
			startCur = utf8LineCursor{line: 1}
		}
		startCur.advanceToRune(text, sIdx)

		eIdx := rc.EndOffset
		if eIdx < startCur.runeIdx {
			eIdx = startCur.runeIdx
		}
		if eIdx < endCur.runeIdx {
			endCur = startCur
		}
		endCur.advanceToRune(text, eIdx)

		startLine := startCur.line
		endLine := endCur.line
		if endCur.bytePos > startCur.bytePos && text[endCur.bytePos-1] == '\n' {
			endLine--
		}
		if endLine < startLine {
			endLine = startLine
		}
		out = append(out, simpleOverlayChunk{
			text:      rc.Text,
			startLine: startLine,
			endLine:   endLine,
		})
	}
	return out
}

func chunkOverlayText(cfg config.Config, lang, text string) []simpleOverlayChunk {
	size := cfg.ChunkSizeRunes
	if size <= 0 {
		size = 3000
	}
	overlap := cfg.ChunkOverlapRunes
	if overlap < 0 || overlap >= size {
		overlap = size / 10
	}
	if text == "" {
		return []simpleOverlayChunk{{text: "", startLine: 1, endLine: 1}}
	}
	seps, rawSepsFn := getOverlaySepSpecs(lang)
	if !utf8.ValidString(text) {
		rawChunks, err := chunking.SplitChunks("overlay", text, chunking.Config{
			Strategy:              chunking.StrategyRecursive,
			SizeUnit:              chunking.SizeUnitRunes,
			Size:                  size,
			Overlap:               overlap,
			Separators:            rawSepsFn(),
			SeparatorPlacement:    chunking.SeparatorPlacementStart,
			SnapOverlapToBoundary: true,
		})
		if err != nil || len(rawChunks) == 0 {
			lines := strings.Count(text, "\n") + 1
			return []simpleOverlayChunk{{text: text, startLine: 1, endLine: lines}}
		}
		return mapRawChunksWithCursors(text, rawChunks)
	}

	step := max(1, (size-overlap)*2/3)
	estChunks := max(1, len(text)/step+2)
	out := make([]simpleOverlayChunk, 0, estChunks)

	// Maintain independent monotonic 24-byte stack cursors: chunk overlap means
	// next startCur.runeIdx < prev endCur.runeIdx, while startCur and endCur each
	// advance strictly forward across chunks in O(N) with zero heap allocations.
	startCur := utf8LineCursor{line: 1}
	endCur := utf8LineCursor{line: 1}
	capCur := utf8LineCursor{line: 1}

	for startCur.bytePos < len(text) {
		capCur.advanceToRune(text, startCur.runeIdx+size)
		endRune := recursiveOverlayChunkEnd(text, startCur, capCur, overlap, seps)
		endCur.advanceToRune(text, endRune)

		startLine := startCur.line
		endLine := endCur.line
		if endCur.bytePos > startCur.bytePos && text[endCur.bytePos-1] == '\n' {
			endLine--
		}
		if endLine < startLine {
			endLine = startLine
		}
		out = append(out, simpleOverlayChunk{
			text:      text[startCur.bytePos:endCur.bytePos],
			startLine: startLine,
			endLine:   endLine,
		})
		if endCur.bytePos >= len(text) {
			break
		}
		startCur = snapOverlayOverlapStart(text, startCur, endCur, overlap)
	}
	return out
}

func overlayTopAndSubDir(normPath string) (string, string) {
	parts := strings.Split(normPath, "/")
	if len(parts) <= 1 {
		return "(root)", "(root)"
	}
	if len(parts) == 2 {
		return parts[0], parts[0]
	}
	return parts[0], parts[0] + "/" + parts[1]
}

func sanitizeOverlayUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "?")
}

func fillTermFreqs(spec store.TextAnalyzerSpec, text string, dst map[string]int) int {
	if strings.TrimSpace(text) == "" {
		return 0
	}
	total := 0
	if err := collections.AnalyzeTextToSinkWithOptions(spec.Analyzer, spec.Options, text, collections.TextTokenSinkFunc(func(tok collections.TextToken) error {
		if tok.Term != "" {
			dst[tok.Term]++
			total++
		}
		return nil
	})); err != nil {
		return 0
	}
	return total
}

type overlayFuzzyTermSpec struct {
	firstRune rune
	byteLen   int
}

func isRelevantOverlayToken(term string, exactTerms map[string]struct{}, fuzzySpecs []overlayFuzzyTermSpec) bool {
	if _, ok := exactTerms[term]; ok {
		return true
	}
	if len(fuzzySpecs) == 0 || term == "" {
		return false
	}
	var firstRune rune
	if term[0] < utf8.RuneSelf {
		firstRune = rune(term[0])
	} else {
		firstRune, _ = utf8.DecodeRuneInString(term)
	}
	tLen := len(term)
	for _, fs := range fuzzySpecs {
		if fs.firstRune != firstRune {
			continue
		}
		diff := tLen - fs.byteLen
		if diff >= -4 && diff <= 4 {
			return true
		}
	}
	return false
}

func fillQueryTermFreqs(
	spec store.TextAnalyzerSpec,
	text string,
	exactTerms map[string]struct{},
	fuzzySpecs []overlayFuzzyTermSpec,
	dst map[string]int,
) int {
	if strings.TrimSpace(text) == "" {
		return 0
	}
	total := 0
	if err := collections.AnalyzeTextToSinkWithOptions(spec.Analyzer, spec.Options, text, collections.TextTokenSinkFunc(func(tok collections.TextToken) error {
		if tok.Term != "" {
			total++
			if isRelevantOverlayToken(tok.Term, exactTerms, fuzzySpecs) {
				dst[tok.Term]++
			}
		}
		return nil
	})); err != nil {
		return 0
	}
	return total
}

type overlayPhraseClause struct {
	tokens []collections.TextToken
}

func (e *Engine) searchOverlayCode(
	ov *commitOverlay,
	opts CodeOptions,
	okfQ okfQueryFilter,
	df decodeFormat,
	spec store.TextAnalyzerSpec,
	maxPerFile int,
) []Hit {
	if ov == nil || len(ov.Files) == 0 {
		return nil
	}
	if strings.TrimSpace(opts.Author) != "" || opts.PageMin > 0 || opts.PageMax > 0 {
		return nil
	}
	residualQuery := okfQ.ResidualQuery
	qMode := normalizeQueryMode(opts.QueryMode)
	var mustTerms, shouldTerms, notTerms []string
	var mustPhrases, shouldPhrases, notPhrases []overlayPhraseClause
	if qMode == collections.TextSearchQueryModeBoolean {
		mustTerms, shouldTerms, notTerms, mustPhrases, shouldPhrases, notPhrases = parseOverlayBooleanQuery(residualQuery, spec)
	}
	if len(mustTerms) == 0 && len(shouldTerms) == 0 && len(mustPhrases) == 0 && len(shouldPhrases) == 0 {
		qToks, err := collections.AnalyzeTextWithOptions(spec.Analyzer, spec.Options, residualQuery)
		if err != nil || len(qToks) == 0 {
			return nil
		}
		seen := make(map[string]struct{}, len(qToks))
		for _, t := range qToks {
			if t.Term == "" {
				continue
			}
			if _, dup := seen[t.Term]; dup {
				continue
			}
			seen[t.Term] = struct{}{}
			shouldTerms = append(shouldTerms, t.Term)
		}
	}
	uniqueTerms := make([]string, 0, len(mustTerms)+len(shouldTerms)+len(mustPhrases)*2)
	seenAll := make(map[string]struct{})
	addUnique := func(t string) {
		if t == "" {
			return
		}
		if _, dup := seenAll[t]; dup {
			return
		}
		seenAll[t] = struct{}{}
		uniqueTerms = append(uniqueTerms, t)
	}
	for _, t := range mustTerms {
		addUnique(t)
	}
	for _, t := range shouldTerms {
		addUnique(t)
	}
	for _, p := range mustPhrases {
		for _, tok := range p.tokens {
			addUnique(tok.Term)
		}
	}
	for _, p := range shouldPhrases {
		for _, tok := range p.tokens {
			addUnique(tok.Term)
		}
	}
	if len(uniqueTerms) == 0 {
		return nil
	}
	requireAll := effectiveOperator(opts.Operator, residualQuery, qMode, spec) == collections.TextSearchOperatorAND
	fuzzyMode := strings.ToLower(strings.TrimSpace(opts.Fuzzy))
	if fuzzyMode == "" {
		fuzzyMode = "auto"
	}

	topDirFilter := normalizeTopDirFilter(opts.TopDir)
	subDirFilter := normalizeTopDirFilter(opts.SubDir)
	extFilter := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(opts.Ext), "."))
	langFilter := strings.ToLower(strings.TrimSpace(opts.Lang))
	exactPath := strings.TrimSpace(opts.Path)
	pathPrefix := strings.TrimSpace(opts.PathPrefix)
	if norm, ok := normalizeSafeRelPath(exactPath); ok && exactPath != "" {
		exactPath = norm
	}

	ovDF := df
	ovDF.enclosing = ov.enclosingSpan

	phraseMatchesChunk := func(ch overlayChunk, pc overlayPhraseClause) bool {
		if _, _, ok := findTokenizedPhraseSpan(ch.Body, pc.tokens, 0, spec.Analyzer, spec.Options); ok {
			return true
		}
		if _, _, ok := findTokenizedPhraseSpan(ch.Title, pc.tokens, 0, spec.Analyzer, spec.Options); ok {
			return true
		}
		if _, _, ok := findTokenizedPhraseSpan(ch.Path, pc.tokens, 0, spec.Analyzer, spec.Options); ok {
			return true
		}
		return false
	}

	nowUnix := time.Now().UTC().Unix()
	exactQueryTerms := make(map[string]struct{}, len(uniqueTerms)+len(notTerms)+len(mustTerms)+len(shouldTerms))
	for _, t := range uniqueTerms {
		exactQueryTerms[t] = struct{}{}
	}
	for _, t := range notTerms {
		exactQueryTerms[t] = struct{}{}
	}
	for _, t := range mustTerms {
		exactQueryTerms[t] = struct{}{}
	}
	for _, t := range shouldTerms {
		exactQueryTerms[t] = struct{}{}
	}
	var fuzzySpecs []overlayFuzzyTermSpec
	if fuzzyMode != "off" {
		for _, term := range uniqueTerms {
			if len(term) < 5 {
				continue
			}
			firstR, _ := utf8.DecodeRuneInString(term)
			fuzzySpecs = append(fuzzySpecs, overlayFuzzyTermSpec{
				firstRune: firstR,
				byteLen:   len(term),
			})
		}
	}
	termMapCap := max(8, len(exactQueryTerms)*2)
	const maxRetainedTermBuckets = 64
	bodyTerms := make(map[string]int, termMapCap)
	pathTerms := make(map[string]int, termMapCap)
	var rawHits []Hit
	for _, f := range ov.Files {
		if f == nil || f.Status != "indexed" || len(f.Chunks) == 0 {
			continue
		}
		if okfQ.HasQualifiers && !okfQ.matchesMetadata(
			f.OKFIsConcept,
			f.OKFBundle,
			f.OKFType,
			f.OKFTags,
			f.OKFTrust,
			f.OKFStatus,
			f.OKFStaleAfter,
			f.OKFHasStaleAfter,
			f.OKFStaleMalformed,
			nowUnix,
		) {
			continue
		}
		if topDirFilter != "" && f.TopDir != topDirFilter {
			continue
		}
		if subDirFilter != "" && f.SubDir != subDirFilter {
			continue
		}
		if extFilter != "" && strings.ToLower(f.Ext) != extFilter {
			continue
		}
		if langFilter != "" && strings.ToLower(f.Lang) != langFilter {
			continue
		}
		if exactPath != "" && f.Path != exactPath {
			continue
		}
		if pathPrefix != "" && !strings.HasPrefix(f.Path, pathPrefix) {
			continue
		}
		if v := strings.TrimSpace(opts.PathGlob); v != "" && !matchPathGlob(f.Path, v) {
			continue
		}
		if opts.ExcludeTests && isTestSourcePath(f.Path) {
			continue
		}

		var fileHits []Hit
		for _, ch := range f.Chunks {
			if len(bodyTerms) > maxRetainedTermBuckets {
				bodyTerms = make(map[string]int, termMapCap)
			} else {
				clear(bodyTerms)
			}
			if len(pathTerms) > maxRetainedTermBuckets {
				pathTerms = make(map[string]int, termMapCap)
			} else {
				clear(pathTerms)
			}
			totalTerms := fillQueryTermFreqs(spec, ch.Body, exactQueryTerms, fuzzySpecs, bodyTerms)
			fillQueryTermFreqs(spec, ch.Path, exactQueryTerms, fuzzySpecs, pathTerms)
			if f.OKFParsed && ch.Title != "" {
				fillQueryTermFreqs(spec, ch.Title, exactQueryTerms, fuzzySpecs, pathTerms)
			}
			excluded := false
			for _, nt := range notTerms {
				if bodyTerms[nt] > 0 || pathTerms[nt] > 0 {
					excluded = true
					break
				}
			}
			if !excluded {
				for _, np := range notPhrases {
					if phraseMatchesChunk(ch, np) {
						excluded = true
						break
					}
				}
			}
			if excluded {
				continue
			}

			missingMust := false
			for _, mt := range mustTerms {
				if bodyTerms[mt] == 0 && pathTerms[mt] == 0 {
					missingMust = true
					break
				}
			}
			if !missingMust {
				for _, mp := range mustPhrases {
					if !phraseMatchesChunk(ch, mp) {
						missingMust = true
						break
					}
				}
			}
			if missingMust {
				continue
			}

			// When boolean query has shouldPhrases alongside or without shouldTerms,
			// ensure chunks without any must-clauses match at least one shouldPhrase or shouldTerm.
			if len(shouldPhrases) > 0 && len(mustTerms) == 0 && len(mustPhrases) == 0 {
				anyClause := false
				for _, sp := range shouldPhrases {
					if phraseMatchesChunk(ch, sp) {
						anyClause = true
						break
					}
				}
				if !anyClause {
					for _, stTerm := range shouldTerms {
						if bodyTerms[stTerm] > 0 || pathTerms[stTerm] > 0 {
							anyClause = true
							break
						}
					}
				}
				if !anyClause {
					continue
				}
			}

			matched := make([]string, 0, len(uniqueTerms))
			score := 0.0
			dl := float64(max(totalTerms, 1))
			const avgDL = 250.0
			const k1 = 1.2
			const b = 0.75
			for _, term := range uniqueTerms {
				tfBody := bodyTerms[term]
				tfPath := pathTerms[term]
				fuzzyHit := false
				if tfBody == 0 && tfPath == 0 && fuzzyMode != "off" && len(term) >= 5 {
					tfBody, tfPath = fuzzyOverlayTermFreq(bodyTerms, pathTerms, term)
					fuzzyHit = tfBody > 0 || tfPath > 0
				}
				if tfBody == 0 && tfPath == 0 {
					continue
				}
				matched = append(matched, term)
				weight := 1.0
				if fuzzyHit {
					weight = 0.75
				}
				if tfBody > 0 {
					tf := float64(tfBody)
					score += weight * 4.0 * (tf * (k1 + 1.0)) / (tf + k1*(1.0-b+b*(dl/avgDL)))
				}
				if tfPath > 0 {
					score += weight * 3.0 * (1.0 + math.Log(float64(tfPath)))
				}
			}
			if len(matched) == 0 {
				continue
			}
			if requireAll && len(matched) < len(uniqueTerms) {
				continue
			}
			if len(uniqueTerms) > 1 && len(matched) == len(uniqueTerms) {
				score *= 1.35
			}
			if len(uniqueTerms) == 1 {
				qTrim := strings.TrimSpace(residualQuery)
				for _, sym := range f.Symbols {
					if sym.IsDef && sym.StartLine >= ch.StartLine && sym.StartLine <= ch.EndLine &&
						(sym.Name == qTrim || strings.EqualFold(sym.Name, qTrim)) {
						score += 12.0
						break
					}
				}
			}

			ord := ch.ChunkOrdinal
			h := Hit{
				ID:           ch.ID,
				Source:       "repo",
				Score:        score,
				ScoreKind:    "overlay_bm25",
				Title:        ch.Title,
				Path:         ch.Path,
				Ext:          ch.Ext,
				Lang:         ch.Lang,
				Heading:      ch.Heading,
				StartLine:    ch.StartLine,
				EndLine:      ch.EndLine,
				ChunkOrdinal: &ord,
				ChunkCount:   ch.ChunkCount,
				MatchedTerms: matched,
			}
			if strings.TrimSpace(ch.Body) != "" {
				h.contentHash = contentBodyHash(ch.Body)
			}
			populateHitOKFFields(
				&h,
				f.OKFIsConcept,
				f.OKFBundle,
				f.OKFType,
				f.OKFTags,
				f.OKFTrust,
				f.OKFStatus,
				f.OKFStaleAfter,
				f.OKFHasStaleAfter,
				f.OKFStaleMalformed,
				f.OKFSupersededBy,
				nowUnix,
			)
			applyHitBodyFormat(&h, ch.Body, ch.StartLine, ch.Path, residualQuery, spec, ovDF)
			fileHits = append(fileHits, h)
		}
		sort.SliceStable(fileHits, func(i, j int) bool {
			if fileHits[i].Score != fileHits[j].Score {
				return fileHits[i].Score > fileHits[j].Score
			}
			return fileHits[i].StartLine < fileHits[j].StartLine
		})
		if maxPerFile > 0 && len(fileHits) > maxPerFile {
			fileHits = fileHits[:maxPerFile]
		}
		rawHits = append(rawHits, fileHits...)
	}
	return rawHits
}

func (e *Engine) searchOverlayPhrase(
	ov *commitOverlay,
	opts PhraseOptions,
	df decodeFormat,
	spec store.TextAnalyzerSpec,
	maxPerParent int,
	trackMatchedChunks bool,
) ([]Hit, int, map[string]map[string]struct{}) {
	if ov == nil || len(ov.Files) == 0 {
		return nil, 0, nil
	}
	ovDF := df
	ovDF.enclosing = ov.enclosingSpan
	phrase := strings.TrimSpace(opts.Phrase)
	qToks, err := collections.AnalyzeTextWithOptions(spec.Analyzer, spec.Options, phrase)
	if err != nil || len(qToks) == 0 {
		return nil, 0, nil
	}
	topDirFilter := normalizeTopDirFilter(opts.TopDir)
	extFilter := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(opts.Ext), "."))

	var out []Hit
	omittedCap := 0
	var matchedByParent map[string]map[string]struct{}
	for _, f := range ov.Files {
		if f == nil || f.Status != "indexed" || len(f.Chunks) == 0 {
			continue
		}
		if topDirFilter != "" && f.TopDir != topDirFilter {
			continue
		}
		if extFilter != "" && strings.ToLower(f.Ext) != extFilter {
			continue
		}
		if opts.ExcludeTests && isTestSourcePath(f.Path) {
			continue
		}
		var fileHits []Hit
		for _, ch := range f.Chunks {
			var startB, endB int
			var matched, exactMatch bool
			matchField := "body"
			startB, endB, exactMatch = findExactSingleLineLiteral(ch.Body, phrase)
			matched = exactMatch
			if !matched && !opts.BodyOnly {
				if sb, eb, ok := findExactSingleLineLiteral(ch.Path, phrase); ok {
					startB, endB, matched, exactMatch = sb, eb, true, true
					matchField = "path"
				}
			}
			if !matched && !opts.ExactLiteral {
				startB, endB, matched = findTokenizedPhraseSpan(ch.Body, qToks, opts.Slop, spec.Analyzer, spec.Options)
				if !matched && !opts.BodyOnly {
					if sb, eb, ok := findTokenizedPhraseSpan(ch.Path, qToks, opts.Slop, spec.Analyzer, spec.Options); ok {
						startB, endB, matched = sb, eb, true
						matchField = "path"
					}
				}
			}
			if !matched {
				continue
			}
			if trackMatchedChunks {
				if matchedByParent == nil {
					matchedByParent = make(map[string]map[string]struct{})
				}
				parentID := store.EncodeParentID(f.Path)
				set := matchedByParent[parentID]
				if set == nil {
					set = make(map[string]struct{})
					matchedByParent[parentID] = set
				}
				set[ch.ID] = struct{}{}
			}
			snip, matchedTerms := extractSnippet(ch.Body, phrase, spec.Analyzer, spec.Options)
			ord := ch.ChunkOrdinal
			h := Hit{
				ID:                ch.ID,
				chunkKey:          ch.ID,
				Source:            "repo",
				Score:             10.0 + float64(len(qToks)),
				ScoreKind:         "overlay_phrase",
				Title:             ch.Title,
				Path:              ch.Path,
				Ext:               ch.Ext,
				Lang:              ch.Lang,
				Heading:           ch.Heading,
				StartLine:         ch.StartLine,
				EndLine:           ch.EndLine,
				ChunkOrdinal:      &ord,
				ChunkCount:        ch.ChunkCount,
				MatchFields:       []string{matchField},
				MatchedTerms:      matchedTerms,
				Snippet:           snip,
				contentHash:       contentBodyHash(ch.Body),
				exactLiteralMatch: exactMatch,
			}
			if matchField == "body" {
				exBudget := 240
				if ovDF.mode == ResponseModeLocations {
					exBudget = locationsMaxExcerptRune
				}
				ml, me, ex := lineSpanAndExcerpt(ch.Body, ch.StartLine, startB, endB, exBudget)
				h.MatchLine = ml
				h.MatchEndLine = me
				h.MatchExcerpt = ex
				var cnt int
				var lines []int
				if exactMatch {
					cnt, lines = countExactSingleLineLiterals(ch.Body, phrase, ch.StartLine, maxPhraseMatchLines)
				} else {
					cnt, lines = countTokenizedPhraseMatches(ch.Body, qToks, opts.Slop, spec.Analyzer, spec.Options, ch.StartLine, maxPhraseMatchLines)
				}
				if cnt > 1 {
					h.MatchCount = cnt
					h.MatchLines = lines
				}
			}
			applyHitBodyFormat(&h, ch.Body, ch.StartLine, ch.Path, phrase, spec, ovDF)
			fileHits = append(fileHits, h)
		}
		if len(fileHits) > 1 {
			sort.SliceStable(fileHits, func(i, j int) bool {
				return fileHits[i].exactLiteralMatch && !fileHits[j].exactLiteralMatch
			})
		}
		if maxPerParent > 0 && len(fileHits) > maxPerParent {
			omitted := len(fileHits) - maxPerParent
			omittedCap += omitted
			fileHits = fileHits[:maxPerParent]
			for i := range fileHits {
				fileHits[i].MoreChunksInFile = omitted
			}
		}
		out = append(out, fileHits...)
	}
	return out, omittedCap, matchedByParent
}

func truncateUTF8Runes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx]
		}
		count++
	}
	return s
}

func lineSpanAndExcerpt(body string, chunkStartLine, startByte, endByte, maxRunes int) (int, int, string) {
	if maxRunes <= 0 {
		maxRunes = 240
	}
	if startByte < 0 || startByte > len(body) {
		return chunkStartLine, chunkStartLine, ""
	}
	if endByte < startByte || endByte > len(body) {
		endByte = startByte
	}
	baseLine := chunkStartLine
	if baseLine <= 0 {
		baseLine = 1
	}
	startLine := baseLine + strings.Count(body[:startByte], "\n")
	endLine := baseLine + strings.Count(body[:endByte], "\n")
	lineStart := strings.LastIndexByte(body[:startByte], '\n') + 1
	lineEndRel := strings.IndexByte(body[endByte:], '\n')
	lineEnd := len(body)
	if lineEndRel >= 0 {
		lineEnd = endByte + lineEndRel
	}
	rawLine := body[lineStart:lineEnd]
	trimmedLeft := strings.TrimLeft(rawLine, " \t\r\n")
	leadBytes := len(rawLine) - len(trimmedLeft)
	exRaw := strings.TrimRight(trimmedLeft, " \t\r\n")
	relByte := startByte - lineStart - leadBytes
	if relByte < 0 {
		relByte = 0
	}
	if relByte > len(exRaw) {
		relByte = len(exRaw)
	}
	anchorRune := utf8.RuneCountInString(exRaw[:relByte])
	matchLen := max(1, utf8.RuneCountInString(body[startByte:endByte]))
	excerpt := cropRunesAroundAnchor(exRaw, anchorRune, matchLen, maxRunes)
	return startLine, endLine, excerpt
}

// searchOverlaySymbols matches overlay AST symbols using the same 3-tier strategy
// as base SearchSymbols (exact/qualified -> exact_ci -> substring lexical).
func (e *Engine) searchOverlaySymbols(ov *commitOverlay, opts SymbolOptions) []SymbolHit {
	if ov == nil || len(ov.Files) == 0 {
		return nil
	}
	query := strings.TrimSpace(opts.Name)
	lowerQ := strings.ToLower(query)
	kindFilter := strings.ToLower(strings.TrimSpace(opts.Kind))
	langFilter := strings.ToLower(strings.TrimSpace(opts.Lang))
	topDirFilter := normalizeTopDirFilter(opts.TopDir)
	pathPrefixFilter := strings.TrimPrefix(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(opts.PathPrefix)), "./"), "/")
	var exactPathSet map[string]struct{}
	if normPaths := normalizeSymbolOutlinePaths(opts); len(normPaths) > 0 {
		exactPathSet = make(map[string]struct{}, len(normPaths))
		for _, p := range normPaths {
			exactPathSet[p] = struct{}{}
		}
	}

	var symSpec store.TextAnalyzerSpec
	if e != nil && e.store != nil {
		symSpec = e.store.TextAnalyzerFor(e.store.RepoSymbols)
	}
	var qAnalyzedTerms []string
	if symSpec.Analyzer != "" {
		if qToks, err := collections.AnalyzeTextWithOptions(symSpec.Analyzer, symSpec.Options, query); err == nil {
			seen := make(map[string]struct{}, len(qToks))
			for _, tok := range qToks {
				if tok.Term == "" {
					continue
				}
				if _, dup := seen[tok.Term]; dup {
					continue
				}
				seen[tok.Term] = struct{}{}
				qAnalyzedTerms = append(qAnalyzedTerms, tok.Term)
			}
		}
	}

	var errOverlaySymAllMatched = errors.New("all symbol terms matched")
	var symScratchTerms map[string]int
	analyzedSymbolMatch := func(doc storedSymbolDoc) bool {
		if len(qAnalyzedTerms) == 0 || symSpec.Analyzer == "" {
			return false
		}
		if len(qAnalyzedTerms) <= 64 {
			var wantMask uint64
			if len(qAnalyzedTerms) == 64 {
				wantMask = ^uint64(0)
			} else {
				wantMask = (uint64(1) << len(qAnalyzedTerms)) - 1
			}
			var gotMask uint64
			sink := collections.TextTokenSinkFunc(func(tok collections.TextToken) error {
				if tok.Term == "" {
					return nil
				}
				for i, qt := range qAnalyzedTerms {
					if tok.Term == qt {
						gotMask |= uint64(1) << i
						if gotMask == wantMask {
							return errOverlaySymAllMatched
						}
						break
					}
				}
				return nil
			})
			if doc.Name != "" {
				if err := collections.AnalyzeTextToSinkWithOptions(symSpec.Analyzer, symSpec.Options, doc.Name, sink); err != nil && !errors.Is(err, errOverlaySymAllMatched) {
					return false
				}
			}
			if gotMask != wantMask && doc.QualifiedName != "" && doc.QualifiedName != doc.Name {
				if err := collections.AnalyzeTextToSinkWithOptions(symSpec.Analyzer, symSpec.Options, doc.QualifiedName, sink); err != nil && !errors.Is(err, errOverlaySymAllMatched) {
					return false
				}
			}
			return gotMask == wantMask
		}
		if symScratchTerms == nil {
			symScratchTerms = make(map[string]int, len(qAnalyzedTerms)*2)
		} else {
			clear(symScratchTerms)
		}
		fillTermFreqs(symSpec, doc.Name, symScratchTerms)
		if doc.QualifiedName != "" && doc.QualifiedName != doc.Name {
			fillTermFreqs(symSpec, doc.QualifiedName, symScratchTerms)
		}
		for _, qt := range qAnalyzedTerms {
			if symScratchTerms[qt] == 0 {
				return false
			}
		}
		return true
	}

	var tier1, tier2, tier3 []SymbolHit
	for _, f := range ov.Files {
		if f == nil || f.Status != "indexed" || len(f.Symbols) == 0 {
			continue
		}
		if len(exactPathSet) > 0 {
			if _, ok := exactPathSet[f.Path]; !ok {
				continue
			}
		}
		if pathPrefixFilter != "" && !strings.HasPrefix(f.Path, pathPrefixFilter) {
			continue
		}
		for _, doc := range f.Symbols {
			if kindFilter != "" && strings.ToLower(doc.Kind) != kindFilter {
				continue
			}
			if langFilter != "" && strings.ToLower(doc.Lang) != langFilter {
				continue
			}
			if topDirFilter != "" && doc.TopDir != topDirFilter {
				continue
			}
			if opts.DefsOnly && !doc.IsDef {
				continue
			}
			mkHit := func(matchKind string, baseScore float64) SymbolHit {
				return SymbolHit{
					Score:         scoreSymbolCandidate(doc, baseScore),
					MatchKind:     matchKind,
					Name:          doc.Name,
					QualifiedName: doc.QualifiedName,
					Kind:          doc.Kind,
					Lang:          doc.Lang,
					Path:          doc.Path,
					TopDir:        doc.TopDir,
					StartLine:     doc.StartLine,
					EndLine:       doc.EndLine,
					Sig:           doc.Sig,
					IsDef:         doc.IsDef,
					IsExported:    doc.IsExported,
				}
			}
			switch {
			case doc.QualifiedName == query && (strings.Contains(query, ".") || strings.Contains(query, "::")):
				tier1 = append(tier1, mkHit("qualified", 105.0))
			case doc.Name == query:
				tier1 = append(tier1, mkHit("exact", 100.0))
			case strings.EqualFold(doc.Name, query) || strings.EqualFold(doc.QualifiedName, query):
				tier2 = append(tier2, mkHit("exact_ci", 80.0))
			case strings.Contains(strings.ToLower(doc.Name), lowerQ) || strings.Contains(strings.ToLower(doc.QualifiedName), lowerQ) || analyzedSymbolMatch(doc):
				tier3 = append(tier3, mkHit("lexical", 40.0))
			}
		}
	}
	if len(tier1) > 0 {
		return tier1
	}
	if len(tier2) > 0 {
		return tier2
	}
	return tier3
}

type boolOperand struct {
	text     string
	isPhrase bool
	negated  bool
}

func fuzzyOverlayTermFreq(bodyTerms, pathTerms map[string]int, queryTerm string) (int, int) {
	bestBody, bestPath := 0, 0
	for tok, tf := range bodyTerms {
		if withinEditDistance1(tok, queryTerm) && tf > bestBody {
			bestBody = tf
		}
	}
	for tok, tf := range pathTerms {
		if withinEditDistance1(tok, queryTerm) && tf > bestPath {
			bestPath = tf
		}
	}
	return bestBody, bestPath
}

func withinEditDistance1(a, b string) bool {
	if a == b {
		return true
	}
	ra := []rune(a)
	rb := []rune(b)
	la, lb := len(ra), len(rb)
	diff := la - lb
	if diff < -1 || diff > 1 {
		return false
	}
	if la == 0 || lb == 0 {
		return true
	}
	// Require same first rune for bounded prefix-style fuzzy match matching TreeDB lexicon behavior.
	if ra[0] != rb[0] {
		return false
	}
	i, j, edits := 0, 0, 0
	for i < la && j < lb {
		if ra[i] == rb[j] {
			i++
			j++
			continue
		}
		edits++
		if edits > 1 {
			return false
		}
		if la > lb {
			i++
		} else if lb > la {
			j++
		} else {
			i++
			j++
		}
	}
	if i < la || j < lb {
		edits++
	}
	return edits <= 1
}

func tokenizeBooleanOperands(raw string) []boolOperand {
	var out []boolOperand
	i := 0
	n := len(raw)
	for i < n {
		for i < n {
			r, sz := utf8.DecodeRuneInString(raw[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += sz
		}
		if i >= n {
			break
		}
		neg := false
		if raw[i] == '-' && i+1 < n {
			nextR, _ := utf8.DecodeRuneInString(raw[i+1:])
			if !unicode.IsSpace(nextR) {
				neg = true
				i++
			}
		}
		if raw[i] == '"' {
			i++
			start := i
			for i < n && raw[i] != '"' {
				i++
			}
			phrase := strings.TrimSpace(raw[start:i])
			if i < n && raw[i] == '"' {
				i++
			}
			if phrase != "" {
				out = append(out, boolOperand{text: phrase, isPhrase: true, negated: neg})
			}
			continue
		}
		start := i
		for i < n {
			r, sz := utf8.DecodeRuneInString(raw[i:])
			if unicode.IsSpace(r) {
				break
			}
			i += sz
		}
		tok := raw[start:i]
		if tok != "" {
			out = append(out, boolOperand{text: tok, negated: neg})
		}
	}
	return out
}

func parseOverlayBooleanQuery(raw string, spec store.TextAnalyzerSpec) (
	mustTerms, shouldTerms, notTerms []string,
	mustPhrases, shouldPhrases, notPhrases []overlayPhraseClause,
) {
	ops := tokenizeBooleanOperands(raw)
	nextNot := false
	nextAnd := false
	prevShouldTermsStart := -1
	prevShouldPhraseIdx := -1

	analyzeTerms := func(tok string) []string {
		ts, err := collections.AnalyzeTextWithOptions(spec.Analyzer, spec.Options, tok)
		if err != nil {
			return nil
		}
		res := make([]string, 0, len(ts))
		for _, t := range ts {
			if t.Term != "" {
				res = append(res, t.Term)
			}
		}
		return res
	}
	analyzePhrase := func(tok string) (overlayPhraseClause, bool) {
		ts, err := collections.AnalyzeTextWithOptions(spec.Analyzer, spec.Options, tok)
		if err != nil || len(ts) == 0 {
			return overlayPhraseClause{}, false
		}
		return overlayPhraseClause{tokens: ts}, true
	}

	for _, op := range ops {
		if !op.isPhrase && !op.negated {
			switch strings.ToUpper(op.text) {
			case "AND":
				if prevShouldPhraseIdx >= 0 && prevShouldPhraseIdx < len(shouldPhrases) {
					mustPhrases = append(mustPhrases, shouldPhrases[prevShouldPhraseIdx])
					shouldPhrases = append(shouldPhrases[:prevShouldPhraseIdx], shouldPhrases[prevShouldPhraseIdx+1:]...)
					prevShouldPhraseIdx = -1
				} else if prevShouldTermsStart >= 0 && prevShouldTermsStart < len(shouldTerms) {
					mustTerms = append(mustTerms, shouldTerms[prevShouldTermsStart:]...)
					shouldTerms = shouldTerms[:prevShouldTermsStart]
					prevShouldTermsStart = -1
				}
				nextAnd = true
				continue
			case "OR":
				nextAnd = false
				prevShouldTermsStart = -1
				prevShouldPhraseIdx = -1
				continue
			case "NOT":
				nextNot = true
				continue
			}
		}
		isNeg := op.negated || nextNot
		nextNot = false
		if op.isPhrase {
			pc, ok := analyzePhrase(op.text)
			if !ok {
				nextAnd = false
				continue
			}
			switch {
			case isNeg:
				notPhrases = append(notPhrases, pc)
				prevShouldTermsStart = -1
				prevShouldPhraseIdx = -1
			case nextAnd:
				mustPhrases = append(mustPhrases, pc)
				nextAnd = false
				prevShouldTermsStart = -1
				prevShouldPhraseIdx = -1
			default:
				prevShouldPhraseIdx = len(shouldPhrases)
				prevShouldTermsStart = -1
				shouldPhrases = append(shouldPhrases, pc)
			}
			continue
		}
		terms := analyzeTerms(op.text)
		if len(terms) == 0 {
			nextAnd = false
			continue
		}
		switch {
		case isNeg:
			notTerms = append(notTerms, terms...)
			prevShouldTermsStart = -1
			prevShouldPhraseIdx = -1
		case nextAnd:
			mustTerms = append(mustTerms, terms...)
			nextAnd = false
			prevShouldTermsStart = -1
			prevShouldPhraseIdx = -1
		default:
			prevShouldTermsStart = len(shouldTerms)
			prevShouldPhraseIdx = -1
			shouldTerms = append(shouldTerms, terms...)
		}
	}
	return
}
