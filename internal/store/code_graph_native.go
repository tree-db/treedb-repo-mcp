package store

import (
	"bytes"
	"container/list"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
	"unsafe"

	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"
)

// Attribution: The precomputed depth-1/2/3 incoming reachability tier design
// (reach_d1/d2/d3, bounded hub truncation marker, and atomic readiness
// publication) is inspired by zzet/gortex/internal/reach (Apache-2.0).

const (
	nativeCGVersion          byte = 2
	nativeCGFlagIsTest       byte = 1 << 0
	nativeCGSep              byte = 0x1f // ASCII unit separator (strictly < 0x20 printable UTF-8)
	nativeCGSepPrev          byte = 0x1e // Immediate lexicographic predecessor of nativeCGSep
	nativeCGReachVersion     byte = 1
	nativeCGReachFlagTrunc   byte = 1 << 0
	nativeCGReachEntryIsTest byte = 1 << 0

	// DefaultCodeGraphReachCap caps total precomputed incoming reach entries
	// across depths 1..3 per symbol so high-fan-in hubs never blow up build
	// time or storage.
	DefaultCodeGraphReachCap      = 512
	defaultReachFrontierCap       = 40
	reachBuildBatchSize           = 1024
	reachBuildFlushBytes          = 4 << 20
	reachEdgeCacheMaxBytes        = 32 << 20
	reachEdgeCacheMaxEntries      = 16384
	reachEdgeCacheMaxEdgesPerPart = 4096
	reachScanBudgetCachedWeight   = 8
	reachIncrementalMaxSeeds      = 2048
	reachIncrementalMaxAffected   = 8192
)

// reachNoOpCheckMaxItems, reachIncrementalMaxStagedBytes,
// reachIncrementalFlushBytes, reachIncrementalMaxScannedEdges,
// reachIncrementalRLockYieldItems, and reachIncrementalRLockYieldEdges bound
// no-op prechecks, transient RAM, batch flush sizes, and chunked RLock scan
// work during incremental reach updates before falling back cleanly to the
// bounded full-rebuild path. Vars for test overrides.
var (
	reachNoOpCheckMaxItems          = 2048
	reachIncrementalMaxStagedBytes  = 64 << 20
	reachIncrementalFlushBytes      = reachBuildFlushBytes
	reachIncrementalMaxScannedEdges = 8 << 20
	reachIncrementalRLockYieldItems = 64
	reachIncrementalRLockYieldEdges = 16384
	reachIncrementalRLockYieldHook  atomic.Pointer[func()]
	reachIncrementalFlushHook       atomic.Pointer[func(batchIndex int, batchBytes int, publishMeta bool)]
)

const nativeCGReachMetaFlagIncrementalSafe byte = 0x01

// reachTransientGraphBudget caps the transient pointer-free arena used during
// a single RebuildCodeGraphReachIndex call (discarded on return). Repos
// exceeding this budget fall back seamlessly to the streaming bounded-LRU
// builder.
var reachTransientGraphBudget int64 = 192 << 20

var (
	reachRebuildSemMu sync.Mutex
	reachRebuildSem   chan struct{}
)

// reachRebuildConcurrencyLimit bounds concurrent full reachability rebuilds
// across mounted repositories to at most min(4, max(1, runtime.NumCPU()/2))
// so multi-repo syncs never saturate all host CPU cores.
func reachRebuildConcurrencyLimit() int {
	return min(4, max(1, runtime.NumCPU()/2))
}

func currentReachRebuildSem() chan struct{} {
	reachRebuildSemMu.Lock()
	defer reachRebuildSemMu.Unlock()
	if reachRebuildSem == nil {
		reachRebuildSem = make(chan struct{}, reachRebuildConcurrencyLimit())
	}
	return reachRebuildSem
}

func acquireReachRebuildSlot(ctx context.Context) (func(), error) {
	sem := currentReachRebuildSem()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-sem })
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

var (
	nativeCGMetaDocID      = []byte{'m', nativeCGSep, 'r', 'e', 'a', 'd', 'y'}
	nativeCGReachMetaDocID = []byte{'m', nativeCGSep, 'r', 'e', 'a', 'c', 'h'}
)

// NativeCodeGraphEdge is a compact, zero-JSON AST call-graph edge stored
// natively in TreeDB's index-free BSON collection `code_graph_adj`.
type NativeCodeGraphEdge struct {
	CallerName          string
	CallerLower         string
	CallerQualifiedName string
	CallerKind          string
	CallerStartLine     int
	CallerEndLine       int
	CalleeName          string
	CalleeLower         string
	CalleeQualifiedName string
	Lang                string
	Path                string
	TopDir              string
	ParentID            string
	Line                int
	IsTest              bool
	Snippet             string
}

// NativeGraphView wraps TreeDB's index-free `code_graph_adj` collection for
// zero-sidecar B+Tree prefix scans over grouped binary adjacency records.
type NativeGraphView struct {
	col *collections.Collection
	mu  *sync.RWMutex
}

// HasNativeData reports whether the readiness marker exists in code_graph_adj.
func (v *NativeGraphView) HasNativeData() bool {
	if v == nil || v.col == nil {
		return false
	}
	_, found, err := getIntoWithRetry(v.col, nativeCGMetaDocID)
	return err == nil && found
}

// Close releases any resources associated with the view.
func (v *NativeGraphView) Close() error {
	if v == nil {
		return nil
	}
	if v.mu != nil {
		v.mu.RUnlock()
		v.mu = nil
	}
	v.col = nil
	return nil
}

// IsTestSourcePath reports whether a repo-relative source path is a test file.
func IsTestSourcePath(path string) bool {
	normPath := filepath.ToSlash(path)
	origBase := filepath.Base(normPath)
	base := strings.ToLower(origBase)
	if strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, "_test.c") ||
		strings.HasSuffix(base, "_test.cc") ||
		strings.HasSuffix(base, "_test.cpp") ||
		strings.HasSuffix(base, "_test.rs") ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasPrefix(base, "test_") ||
		base == "conftest.py" ||
		strings.HasSuffix(origBase, "Test.java") ||
		strings.HasSuffix(origBase, "Tests.java") ||
		strings.HasSuffix(origBase, "TestCase.java") ||
		(len(origBase) > len("Tests.cs") && strings.HasSuffix(origBase, "Tests.cs")) ||
		(len(origBase) > len("Test.cs") && strings.HasSuffix(origBase, "Test.cs")) ||
		(len(origBase) > len("Test.kt") && strings.HasSuffix(origBase, "Test.kt")) ||
		(len(origBase) > len("Tests.kt") && strings.HasSuffix(origBase, "Tests.kt")) ||
		(len(origBase) > len("Test.swift") && strings.HasSuffix(origBase, "Test.swift")) ||
		(len(origBase) > len("Tests.swift") && strings.HasSuffix(origBase, "Tests.swift")) ||
		strings.HasSuffix(base, "_spec.rb") ||
		strings.HasSuffix(base, "_test.rb") ||
		(len(origBase) > len("Test.php") && strings.HasSuffix(origBase, "Test.php")) ||
		(len(origBase) > len("Test.scala") && strings.HasSuffix(origBase, "Test.scala")) ||
		(len(origBase) > len("Tests.scala") && strings.HasSuffix(origBase, "Tests.scala")) ||
		(len(origBase) > len("Spec.scala") && strings.HasSuffix(origBase, "Spec.scala")) ||
		(len(origBase) > len("Suite.scala") && strings.HasSuffix(origBase, "Suite.scala")) ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") {
		return true
	}
	isRuby := strings.HasSuffix(base, ".rb") || strings.HasSuffix(base, ".rake") || strings.HasSuffix(base, ".gemspec")
	isKotlinOrJava := strings.HasSuffix(base, ".kt") || strings.HasSuffix(base, ".kts") || strings.HasSuffix(base, ".java")
	for _, seg := range strings.Split(strings.ToLower(normPath), "/") {
		switch seg {
		case "test", "tests", "__tests__":
			return true
		case "spec":
			if isRuby {
				return true
			}
		case "androidtest", "commontest", "jvmtest", "iostest":
			if isKotlinOrJava {
				return true
			}
		}
	}
	return false
}

// HasNativeCodeGraph reports whether this TreeDB store has the native
// `code_graph_adj` adjacency collection populated and marked ready.
func (s *Store) HasNativeCodeGraph() bool {
	if s == nil || s.CodeGraphAdj == nil {
		return false
	}
	_, found, err := getIntoWithRetry(s.CodeGraphAdj, nativeCGMetaDocID)
	return err == nil && found
}

// AcquireNativeGraphSnapshot returns a NativeGraphView backed by TreeDB's
// `code_graph_adj` collection for zero-sidecar B+Tree prefix scans.
func (s *Store) AcquireNativeGraphSnapshot() (*NativeGraphView, error) {
	if s == nil || s.CodeGraphAdj == nil {
		return nil, errors.New("store: code_graph_adj collection is nil")
	}
	s.codeGraphMu.RLock()
	return &NativeGraphView{col: s.CodeGraphAdj, mu: &s.codeGraphMu}, nil
}

// sanitizeKeyToken injectively escapes '~' and control bytes < 0x20 so
// nativeCGSep (0x1f) and nativeCGSepPrev (0x1e) remain strictly unambiguous
// key separators without introducing collisions.
func sanitizeKeyToken(s string) string {
	needsEscape := false
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == '~' {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == '~' {
			fmt.Fprintf(&b, "~%02x", s[i])
		} else {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func unescapeKeyToken(s string) string {
	if strings.IndexByte(s, '~') < 0 {
		return s
	}
	hexVal := func(c byte) (byte, bool) {
		switch {
		case c >= '0' && c <= '9':
			return c - '0', true
		case c >= 'a' && c <= 'f':
			return c - 'a' + 10, true
		case c >= 'A' && c <= 'F':
			return c - 'A' + 10, true
		default:
			return 0, false
		}
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '~' && i+2 < len(s) {
			if hi, ok1 := hexVal(s[i+1]); ok1 {
				if lo, ok2 := hexVal(s[i+2]); ok2 {
					out = append(out, (hi<<4)|lo)
					i += 2
					continue
				}
			}
		}
		out = append(out, s[i])
	}
	return string(out)
}

const maxNativeReadRetryAttempts = 8

func nativeReadRetryBackoff(attempt int) time.Duration {
	return time.Duration(1<<min(attempt, 4)) * time.Millisecond
}

func getIntoWithRetryBuf(col *collections.Collection, id, dst []byte) ([]byte, bool, error) {
	for attempt := 0; attempt < maxNativeReadRetryAttempts; attempt++ {
		doc, found, err := col.GetInto(id, dst[:0])
		if err != nil && isTransientNativeScanErr(err) && attempt+1 < maxNativeReadRetryAttempts {
			time.Sleep(nativeReadRetryBackoff(attempt))
			continue
		}
		return doc, found, err
	}
	return nil, false, nil
}

func getIntoWithRetry(col *collections.Collection, id []byte) ([]byte, bool, error) {
	return getIntoWithRetryBuf(col, id, nil)
}

// wrapBSONBinary wraps raw binary payload in a minimal 13-byte standard BSON
// document: [totalLen_le4][0x05]['d',0x00][payloadLen_le4][0x00][payload][0x00].
// Passes validateBSONDocumentFast in O(1) with zero JSON/base64 overhead.
func wrapBSONBinary(payload []byte) []byte {
	return appendWrappedBSONBinary(nil, payload)
}

func appendWrappedBSONBinary(dst, payload []byte) []byte {
	total := len(payload) + 13
	start := len(dst)
	if cap(dst)-start < total {
		next := make([]byte, start+total, max(cap(dst)*2, start+total))
		copy(next, dst)
		dst = next
	} else {
		dst = dst[:start+total]
	}
	doc := dst[start : start+total]
	binary.LittleEndian.PutUint32(doc[0:4], uint32(total))
	doc[4] = 0x05 // bson.TypeBinary
	doc[5] = 'd'
	doc[6] = 0x00
	binary.LittleEndian.PutUint32(doc[7:11], uint32(len(payload)))
	doc[11] = 0x00 // generic binary subtype
	copy(doc[12:], payload)
	doc[total-1] = 0x00
	return dst
}

func unwrapBSONBinary(doc []byte) ([]byte, error) {
	if len(doc) < 13 || doc[4] != 0x05 || doc[5] != 'd' || doc[6] != 0x00 || doc[len(doc)-1] != 0x00 {
		return nil, errors.New("malformed native code graph BSON envelope")
	}
	declaredLen := int(int32(binary.LittleEndian.Uint32(doc[0:4])))
	if declaredLen != len(doc) {
		return nil, errors.New("native code graph BSON length mismatch")
	}
	pLen := int(int32(binary.LittleEndian.Uint32(doc[7:11])))
	if pLen < 0 || 12+pLen != len(doc)-1 {
		return nil, errors.New("native code graph BSON payload length mismatch")
	}
	return doc[12 : 12+pLen], nil
}

func appendUvarintString(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func readUvarintBytes(src []byte, pos int) ([]byte, int, error) {
	n, read := binary.Uvarint(src[pos:])
	if read <= 0 {
		return nil, pos, errors.New("corrupt uvarint string length")
	}
	pos += read
	if n > uint64(len(src)-pos) {
		return nil, pos, errors.New("truncated uvarint string")
	}
	end := pos + int(n)
	return src[pos:end], end, nil
}

// internCodeGraphToken returns a static string literal for common AST language
// and caller-kind tokens without heap allocation (using Go's zero-alloc
// switch string(b) optimization), falling back to string(b) for unknown values.
func internCodeGraphToken(b []byte) string {
	switch string(b) {
	case "":
		return ""
	// Common CallerKind tokens.
	case "func":
		return "func"
	case "function":
		return "function"
	case "method":
		return "method"
	case "file":
		return "file"
	case "class":
		return "class"
	case "struct":
		return "struct"
	case "interface":
		return "interface"
	case "trait":
		return "trait"
	case "impl":
		return "impl"
	case "type":
		return "type"
	case "enum":
		return "enum"
	case "const":
		return "const"
	case "var":
		return "var"
	case "field":
		return "field"
	case "property":
		return "property"
	case "constructor":
		return "constructor"
	case "module":
		return "module"
	case "package":
		return "package"
	case "namespace":
		return "namespace"
	case "macro":
		return "macro"
	case "def":
		return "def"
	case "theorem":
		return "theorem"
	case "lemma":
		return "lemma"
	// Common Lang tokens.
	case "go":
		return "go"
	case "python":
		return "python"
	case "py":
		return "py"
	case "typescript":
		return "typescript"
	case "ts":
		return "ts"
	case "tsx":
		return "tsx"
	case "javascript":
		return "javascript"
	case "js":
		return "js"
	case "jsx":
		return "jsx"
	case "rust":
		return "rust"
	case "rs":
		return "rs"
	case "java":
		return "java"
	case "c":
		return "c"
	case "cpp":
		return "cpp"
	case "cc":
		return "cc"
	case "cxx":
		return "cxx"
	case "h":
		return "h"
	case "hpp":
		return "hpp"
	case "csharp":
		return "csharp"
	case "cs":
		return "cs"
	case "ruby":
		return "ruby"
	case "rb":
		return "rb"
	case "php":
		return "php"
	case "swift":
		return "swift"
	case "kotlin":
		return "kotlin"
	case "kt":
		return "kt"
	case "scala":
		return "scala"
	case "sql":
		return "sql"
	case "bash":
		return "bash"
	case "sh":
		return "sh"
	case "shell":
		return "shell"
	case "markdown":
		return "markdown"
	case "md":
		return "md"
	case "json":
		return "json"
	case "yaml":
		return "yaml"
	case "yml":
		return "yml"
	case "toml":
		return "toml"
	case "proto":
		return "proto"
	case "lean":
		return "lean"
	case "zig":
		return "zig"
	default:
		return string(b)
	}
}

// internPrevString reuses *prev when b has identical bytes (using Go's
// zero-alloc string(b) == s comparison), avoiding repeated heap allocations
// for identical consecutive fields inside an edge group or reach record.
func internPrevString(b []byte, prev *string) string {
	if len(b) == 0 {
		return ""
	}
	if string(b) == *prev {
		return *prev
	}
	s := string(b)
	*prev = s
	return s
}

func isASCIIBytes(b []byte) bool {
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// equalFoldBytesString matches strings.EqualFold(string(b), s) without heap
// allocation when both inputs are pure ASCII, falling back to strings.EqualFold
// for any non-ASCII UTF-8 input.
func equalFoldBytesString(b []byte, s string) bool {
	if len(b) == len(s) {
		for i := 0; i < len(b); i++ {
			bc, sc := b[i], s[i]
			if bc >= utf8.RuneSelf || sc >= utf8.RuneSelf {
				return strings.EqualFold(string(b), s)
			}
			if bc == sc {
				continue
			}
			if bc >= 'A' && bc <= 'Z' {
				bc += 'a' - 'A'
			}
			if sc >= 'A' && sc <= 'Z' {
				sc += 'a' - 'A'
			}
			if bc != sc {
				return false
			}
		}
		return true
	}
	if isASCIIBytes(b) && isASCIIString(s) {
		return false
	}
	return strings.EqualFold(string(b), s)
}

// transientBytesString creates a non-escaping string header over b for
// read-only map lookups and comparisons. Callers MUST NOT store or return it.
func transientBytesString(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// seenCallerContains checks seenCaller membership without allocating lookup
// strings. The transient string headers never escape the map lookup.
func seenCallerContains(seenCaller map[callerSymKey]struct{}, qualBytes, pathBytes []byte) bool {
	if len(seenCaller) == 0 {
		return false
	}
	_, ok := seenCaller[callerSymKey{
		qual: transientBytesString(qualBytes),
		path: transientBytesString(pathBytes),
	}]
	return ok
}

// nativeEdgeFilterAction controls per-edge decoding when filtered streaming is
// active (strictly when reachEdgeCache is nil or cacheOK == false).
type nativeEdgeFilterAction uint8

const (
	nativeEdgeAccept nativeEdgeFilterAction = iota
	nativeEdgeSkip
	nativeEdgeStop
)

// encodeNativeEdgeGroup encodes a group of call-graph edges belonging to the
// same file (sharing Lang, Path, TopDir, IsTest) into a single lossless binary
// payload. TreeDB stores payloads > 512 B natively in compressed value_vlog
// grouped frames, so identity fields are never truncated.
func encodeNativeEdgeGroup(dst []byte, edges []NativeCodeGraphEdge) []byte {
	dst = dst[:0]
	if len(edges) == 0 {
		return dst
	}
	first := edges[0]
	var flags byte
	if first.IsTest {
		flags |= nativeCGFlagIsTest
	}
	dst = append(dst, nativeCGVersion, flags)
	dst = appendUvarintString(dst, first.Lang)
	dst = appendUvarintString(dst, first.Path)
	dst = appendUvarintString(dst, first.TopDir)
	dst = binary.AppendUvarint(dst, uint64(len(edges)))
	var nums [12]byte
	for _, e := range edges {
		binary.LittleEndian.PutUint32(nums[0:4], uint32(int32(e.CallerStartLine)))
		binary.LittleEndian.PutUint32(nums[4:8], uint32(int32(e.CallerEndLine)))
		binary.LittleEndian.PutUint32(nums[8:12], uint32(int32(e.Line)))
		dst = append(dst, nums[:]...)
		dst = appendUvarintString(dst, e.CallerName)
		dst = appendUvarintString(dst, e.CallerQualifiedName)
		dst = appendUvarintString(dst, e.CallerKind)
		dst = appendUvarintString(dst, e.CalleeName)
		dst = appendUvarintString(dst, e.CalleeQualifiedName)
		dst = appendUvarintString(dst, e.Snippet)
	}
	return dst
}

func decodeNativeEdgeGroup(raw []byte, parentID string, fn func(NativeCodeGraphEdge) bool) (bool, error) {
	return decodeNativeEdgeGroupFiltered(raw, parentID, nil, nil, nil, func(e NativeCodeGraphEdge, _ bool) bool {
		return fn(e)
	})
}

// decodeNativeEdgeGroupFiltered decodes an encoded edge group. When
// allowFilter != nil && allowFilter() is true, filter is invoked on raw byte
// slices before allocating edge strings so rejected edges avoid heap
// allocations. When allowFilter == nil || !allowFilter(), every edge is
// decoded completely (required when populating reachEdgeCache).
func decodeNativeEdgeGroupFiltered(
	raw []byte,
	parentID string,
	parentIDBytes []byte,
	allowFilter func() bool,
	filter func(isTest bool, line int, pathBytes, callerNameBytes, callerQualBytes, calleeQualBytes []byte) nativeEdgeFilterAction,
	fn func(e NativeCodeGraphEdge, filtered bool) bool,
) (bool, error) {
	if len(raw) < 2 {
		return true, errors.New("short native code graph edge group")
	}
	if raw[0] != nativeCGVersion {
		return true, fmt.Errorf("unsupported native code graph version %d", raw[0])
	}
	isTest := raw[1]&nativeCGFlagIsTest != 0
	pos := 2
	var langBytes, pathBytes, topDirBytes []byte
	var err error
	if langBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
		return true, err
	}
	if pathBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
		return true, err
	}
	if topDirBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
		return true, err
	}
	count, read := binary.Uvarint(raw[pos:])
	if read <= 0 {
		return true, errors.New("corrupt native code graph edge count")
	}
	pos += read

	lang := internCodeGraphToken(langBytes)
	var (
		path           string
		topDir         string
		headerReady    bool
		prevCallerName string
		prevCallerQual string
		prevCalleeName string
		prevCalleeQual string
		prevSnippet    string
	)
	for i := uint64(0); i < count; i++ {
		if len(raw)-pos < 12 {
			return true, errors.New("truncated native code graph edge entry")
		}
		callerStartLine := int(int32(binary.LittleEndian.Uint32(raw[pos : pos+4])))
		callerEndLine := int(int32(binary.LittleEndian.Uint32(raw[pos+4 : pos+8])))
		line := int(int32(binary.LittleEndian.Uint32(raw[pos+8 : pos+12])))
		pos += 12

		var (
			callerNameBytes []byte
			callerQualBytes []byte
			callerKindBytes []byte
			calleeNameBytes []byte
			calleeQualBytes []byte
			snippetBytes    []byte
		)
		if callerNameBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
			return true, err
		}
		if callerQualBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
			return true, err
		}
		if callerKindBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
			return true, err
		}
		if calleeNameBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
			return true, err
		}
		if calleeQualBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
			return true, err
		}
		if snippetBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
			return true, err
		}

		filtered := false
		if allowFilter != nil && filter != nil && allowFilter() {
			filtered = true
			effectiveCallerQual := callerQualBytes
			if len(effectiveCallerQual) == 0 {
				effectiveCallerQual = callerNameBytes
			}
			effectiveCalleeQual := calleeQualBytes
			if len(effectiveCalleeQual) == 0 {
				effectiveCalleeQual = calleeNameBytes
			}
			switch filter(isTest, line, pathBytes, callerNameBytes, effectiveCallerQual, effectiveCalleeQual) {
			case nativeEdgeSkip:
				continue
			case nativeEdgeStop:
				return false, nil
			}
		}

		if !headerReady {
			if len(pathBytes) > 0 {
				path = string(pathBytes)
			}
			if len(topDirBytes) > 0 {
				topDir = string(topDirBytes)
			}
			if parentID == "" && len(parentIDBytes) > 0 {
				parentID = unescapeKeyToken(string(parentIDBytes))
			}
			headerReady = true
		}

		callerName := internPrevString(callerNameBytes, &prevCallerName)
		var callerQual string
		if len(callerQualBytes) == 0 || bytes.Equal(callerQualBytes, callerNameBytes) {
			callerQual = callerName
		} else {
			callerQual = internPrevString(callerQualBytes, &prevCallerQual)
		}
		calleeName := internPrevString(calleeNameBytes, &prevCalleeName)
		var calleeQual string
		if len(calleeQualBytes) == 0 || bytes.Equal(calleeQualBytes, calleeNameBytes) {
			calleeQual = calleeName
		} else {
			calleeQual = internPrevString(calleeQualBytes, &prevCalleeQual)
		}

		e := NativeCodeGraphEdge{
			Lang:                lang,
			Path:                path,
			TopDir:              topDir,
			ParentID:            parentID,
			IsTest:              isTest,
			CallerStartLine:     callerStartLine,
			CallerEndLine:       callerEndLine,
			Line:                line,
			CallerName:          callerName,
			CallerQualifiedName: callerQual,
			CallerKind:          internCodeGraphToken(callerKindBytes),
			CalleeName:          calleeName,
			CalleeQualifiedName: calleeQual,
			Snippet:             internPrevString(snippetBytes, &prevSnippet),
		}
		if !fn(e, filtered) {
			return false, nil
		}
	}
	return true, nil
}

func encodeNativeParentManifest(dst []byte, ownedIDs [][]byte) []byte {
	dst = dst[:0]
	dst = append(dst, nativeCGVersion)
	dst = binary.AppendUvarint(dst, uint64(len(ownedIDs)))
	for _, id := range ownedIDs {
		dst = binary.AppendUvarint(dst, uint64(len(id)))
		dst = append(dst, id...)
	}
	return dst
}

func decodeNativeParentManifest(raw []byte) ([][]byte, error) {
	if len(raw) < 2 || raw[0] != nativeCGVersion {
		return nil, errors.New("invalid native code graph parent manifest")
	}
	count, read := binary.Uvarint(raw[1:])
	if read <= 0 {
		return nil, errors.New("corrupt parent manifest count")
	}
	pos := 1 + read
	out := make([][]byte, 0, min(count, 4096))
	for i := uint64(0); i < count; i++ {
		n, r := binary.Uvarint(raw[pos:])
		if r <= 0 {
			return nil, errors.New("corrupt parent manifest entry length")
		}
		pos += r
		if n > uint64(len(raw)-pos) {
			return nil, errors.New("truncated parent manifest entry")
		}
		end := pos + int(n)
		out = append(out, append([]byte(nil), raw[pos:end]...))
		pos = end
	}
	return out, nil
}

func appendNativeRevGroupID(dst []byte, calleeLower string, isTest bool, parentID string) []byte {
	testByte := byte('0')
	if isTest {
		testByte = '1'
	}
	c := sanitizeKeyToken(calleeLower)
	p := sanitizeKeyToken(parentID)
	dst = append(dst, 'r', nativeCGSep)
	dst = append(dst, c...)
	dst = append(dst, nativeCGSep, testByte, nativeCGSep)
	dst = append(dst, p...)
	return dst
}

func encodeNativeRevGroupID(calleeLower string, isTest bool, parentID string) []byte {
	return appendNativeRevGroupID(nil, calleeLower, isTest, parentID)
}

func appendNativeFwdGroupID(dst []byte, callerLower, parentID string) []byte {
	c := sanitizeKeyToken(callerLower)
	p := sanitizeKeyToken(parentID)
	dst = append(dst, 'f', nativeCGSep)
	dst = append(dst, c...)
	dst = append(dst, nativeCGSep)
	dst = append(dst, p...)
	return dst
}

func encodeNativeFwdGroupID(callerLower, parentID string) []byte {
	return appendNativeFwdGroupID(nil, callerLower, parentID)
}

func appendNativeParentManifestID(dst []byte, parentID string) []byte {
	p := sanitizeKeyToken(parentID)
	dst = append(dst, 'p', nativeCGSep)
	dst = append(dst, p...)
	return dst
}

func encodeNativeParentManifestID(parentID string) []byte {
	return appendNativeParentManifestID(nil, parentID)
}

func (s *Store) collectNativeParentOwnedIDs(parents map[string]struct{}) ([][]byte, error) {
	if len(parents) == 0 {
		return nil, nil
	}
	var out [][]byte
	for p := range parents {
		if p == "" {
			continue
		}
		mID := encodeNativeParentManifestID(p)
		doc, found, err := getIntoWithRetry(s.CodeGraphAdj, mID)
		if err != nil {
			return nil, fmt.Errorf("read native code graph parent manifest %q: %w", p, err)
		}
		if !found {
			continue
		}
		payload, err := unwrapBSONBinary(doc)
		if err == nil {
			if owned, decErr := decodeNativeParentManifest(payload); decErr == nil {
				out = append(out, owned...)
			}
		}
		out = append(out, mID)
	}
	return out, nil
}

func (s *Store) deleteNativeIDsSorted(ids [][]byte) error {
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool {
		return bytes.Compare(ids[i], ids[j]) < 0
	})
	unique := ids[:0]
	for _, id := range ids {
		if len(unique) == 0 || !bytes.Equal(unique[len(unique)-1], id) {
			unique = append(unique, id)
		}
	}
	if _, err := s.CodeGraphAdj.DeleteBatch(unique); err != nil {
		return fmt.Errorf("delete stale native code graph records: %w", err)
	}
	return nil
}

// ReplaceFileCodeGraphEdgesBatch replaces grouped binary call-graph adjacency
// documents in TreeDB's `code_graph_adj` collection for all updated, replaced,
// and deleted parent files. On cold syncs (replaceParents and deletedParents
// empty), zero pre-read manifest lookups occur. On incremental updates, writes
// and in-place updates commit before stale IDs are deleted while holding
// codeGraphMu so concurrent readers and crashes never observe missing edges.
func (s *Store) ReplaceFileCodeGraphEdgesBatch(updates map[string][]NativeCodeGraphEdge, replaceParents []string, deletedParents []string) error {
	if s == nil {
		return nil
	}
	if s.readOnly {
		return errors.New("store: cannot write native code graph in read-only mode")
	}
	if s.CodeGraphAdj == nil {
		return nil
	}
	if len(updates) == 0 && len(replaceParents) == 0 && len(deletedParents) == 0 {
		return nil
	}

	type kvSpan struct {
		idOff, idLen   int
		docOff, docLen int
	}
	type kvDoc struct {
		id  []byte
		doc []byte
	}
	type normEdge struct {
		edge        NativeCodeGraphEdge
		callerLower string
		calleeLower string
	}

	totalEdges := 0
	for _, edges := range updates {
		totalEdges += len(edges)
	}
	spans := make([]kvSpan, 0, max(len(updates)*8, totalEdges))
	idSlab := make([]byte, 0, max(len(updates)*256, totalEdges*48))
	docSlab := make([]byte, 0, max(len(updates)*1024, totalEdges*128))
	var payloadScratch []byte
	var normEdges []normEdge
	var idxScratch []int
	var groupBuf []NativeCodeGraphEdge
	var ownedSpans [][2]int
	var ownedIDs [][]byte

	hasBareNameMismatch := false
	for parentID, edges := range updates {
		if parentID == "" || len(edges) == 0 {
			continue
		}
		normEdges = normEdges[:0]
		for _, e := range edges {
			callerLower := e.CallerLower
			if callerLower == "" {
				callerLower = strings.ToLower(e.CallerName)
			}
			calleeLower := e.CalleeLower
			if calleeLower == "" {
				calleeLower = strings.ToLower(e.CalleeName)
			}
			if callerLower == "" || calleeLower == "" {
				continue
			}
			// Both reach builders treat file-scope and test callers as terminal
			// (never expanded past hop 1), so only traversable non-file/non-test
			// callers need their forward key to match the normalized effective
			// caller bare name.
			isTerminalCaller := e.CallerKind == "file" || e.IsTest
			effectiveCaller := e.CallerQualifiedName
			if effectiveCaller == "" {
				effectiveCaller = e.CallerName
			}
			if (!isTerminalCaller && callerLower != strings.ToLower(nativeBareSymbolName(effectiveCaller))) ||
				calleeLower != strings.ToLower(nativeBareSymbolName(e.CalleeName)) {
				hasBareNameMismatch = true
			}
			normEdges = append(normEdges, normEdge{
				edge:        e,
				callerLower: callerLower,
				calleeLower: calleeLower,
			})
		}
		if len(normEdges) == 0 {
			continue
		}

		ownedSpans = ownedSpans[:0]
		// Group reverse edges by (calleeLower, isTest) via reusable sorted index slice.
		idxScratch = idxScratch[:0]
		for i := range normEdges {
			idxScratch = append(idxScratch, i)
		}
		sort.Slice(idxScratch, func(i, j int) bool {
			ai, bi := idxScratch[i], idxScratch[j]
			a, b := &normEdges[ai], &normEdges[bi]
			if a.calleeLower != b.calleeLower {
				return a.calleeLower < b.calleeLower
			}
			if a.edge.IsTest != b.edge.IsTest {
				return !a.edge.IsTest && b.edge.IsTest
			}
			return ai < bi
		})
		for start := 0; start < len(idxScratch); {
			first := &normEdges[idxScratch[start]]
			end := start + 1
			for end < len(idxScratch) {
				cur := &normEdges[idxScratch[end]]
				if cur.calleeLower != first.calleeLower || cur.edge.IsTest != first.edge.IsTest {
					break
				}
				end++
			}
			groupBuf = groupBuf[:0]
			for k := start; k < end; k++ {
				groupBuf = append(groupBuf, normEdges[idxScratch[k]].edge)
			}
			idOff := len(idSlab)
			idSlab = appendNativeRevGroupID(idSlab, first.calleeLower, first.edge.IsTest, parentID)
			idLen := len(idSlab) - idOff
			payloadScratch = encodeNativeEdgeGroup(payloadScratch, groupBuf)
			docOff := len(docSlab)
			docSlab = appendWrappedBSONBinary(docSlab, payloadScratch)
			docLen := len(docSlab) - docOff
			spans = append(spans, kvSpan{idOff: idOff, idLen: idLen, docOff: docOff, docLen: docLen})
			ownedSpans = append(ownedSpans, [2]int{idOff, idLen})
			start = end
		}

		// Group forward edges by callerLower via reusable sorted index slice.
		sort.Slice(idxScratch, func(i, j int) bool {
			ai, bi := idxScratch[i], idxScratch[j]
			if normEdges[ai].callerLower != normEdges[bi].callerLower {
				return normEdges[ai].callerLower < normEdges[bi].callerLower
			}
			return ai < bi
		})
		for start := 0; start < len(idxScratch); {
			first := &normEdges[idxScratch[start]]
			end := start + 1
			for end < len(idxScratch) && normEdges[idxScratch[end]].callerLower == first.callerLower {
				end++
			}
			groupBuf = groupBuf[:0]
			for k := start; k < end; k++ {
				groupBuf = append(groupBuf, normEdges[idxScratch[k]].edge)
			}
			idOff := len(idSlab)
			idSlab = appendNativeFwdGroupID(idSlab, first.callerLower, parentID)
			idLen := len(idSlab) - idOff
			payloadScratch = encodeNativeEdgeGroup(payloadScratch, groupBuf)
			docOff := len(docSlab)
			docSlab = appendWrappedBSONBinary(docSlab, payloadScratch)
			docLen := len(docSlab) - docOff
			spans = append(spans, kvSpan{idOff: idOff, idLen: idLen, docOff: docOff, docLen: docLen})
			ownedSpans = append(ownedSpans, [2]int{idOff, idLen})
			start = end
		}

		// Encode parent manifest using current idSlab slices before appending manifest ID.
		ownedIDs = ownedIDs[:0]
		for _, os := range ownedSpans {
			ownedIDs = append(ownedIDs, idSlab[os[0]:os[0]+os[1]])
		}
		mIDOff := len(idSlab)
		idSlab = appendNativeParentManifestID(idSlab, parentID)
		mIDLen := len(idSlab) - mIDOff
		payloadScratch = encodeNativeParentManifest(payloadScratch, ownedIDs)
		docOff := len(docSlab)
		docSlab = appendWrappedBSONBinary(docSlab, payloadScratch)
		docLen := len(docSlab) - docOff
		spans = append(spans, kvSpan{idOff: mIDOff, idLen: mIDLen, docOff: docOff, docLen: docLen})
	}

	items := make([]kvDoc, len(spans))
	for i, sp := range spans {
		items[i] = kvDoc{
			id:  idSlab[sp.idOff : sp.idOff+sp.idLen : sp.idOff+sp.idLen],
			doc: docSlab[sp.docOff : sp.docOff+sp.docLen : sp.docOff+sp.docLen],
		}
	}
	sort.Slice(items, func(i, j int) bool {
		return bytes.Compare(items[i].id, items[j].id) < 0
	})

	var cleanupParents map[string]struct{}
	if len(replaceParents) > 0 || len(deletedParents) > 0 {
		cleanupParents = make(map[string]struct{}, len(replaceParents)+len(deletedParents))
		for _, p := range replaceParents {
			if p != "" {
				cleanupParents[p] = struct{}{}
			}
		}
		for _, p := range deletedParents {
			if p != "" {
				cleanupParents[p] = struct{}{}
			}
		}
	}

	s.codeGraphMu.Lock()
	defer s.codeGraphMu.Unlock()

	oldIDs, err := s.collectNativeParentOwnedIDs(cleanupParents)
	if err != nil {
		return err
	}
	if len(items) == 0 && len(oldIDs) == 0 {
		// Nothing existed for these parents and nothing is being written (e.g.
		// deleting markdown/doc files or re-indexing edge-free files). Leave
		// the precomputed reach index untouched.
		return nil
	}
	var oldIDSet map[string]struct{}
	if len(oldIDs) > 0 {
		oldIDSet = make(map[string]struct{}, len(oldIDs))
		for _, id := range oldIDs {
			oldIDSet[string(id)] = struct{}{}
		}
	}
	if len(items) > 0 && len(oldIDSet) == len(items) && len(items) <= reachNoOpCheckMaxItems {
		allSame := true
		var readBuf []byte
		for _, it := range items {
			if _, existed := oldIDSet[string(it.id)]; !existed {
				allSame = false
				break
			}
			existing, found, gErr := getIntoWithRetryBuf(s.CodeGraphAdj, it.id, readBuf)
			if gErr != nil || !found || !bytes.Equal(existing, it.doc) {
				allSame = false
				break
			}
			readBuf = existing
		}
		if allSame {
			// Comment/whitespace/doc-only edit with byte-identical call-graph
			// records: preserve the precomputed reach index without rewriting.
			return nil
		}
	}

	s.nativeReachGen.Add(1)

	// Invalidate precomputed reach index readiness BEFORE mutating adjacency
	// records so an interrupted or failed sync leaves readers on live-BFS
	// fallback and ensures the next sync rebuilds the reach index.
	// If the existing index was clean (readiness marker present), capture its
	// configured cap and accumulate only the dirty callee seeds so small
	// incremental commits can update the affected 2-hop forward cone in-place
	// instead of deleting and rebuilding the entire repo's reach index.
	if metaDoc, found, err := getIntoWithRetry(s.CodeGraphAdj, nativeCGReachMetaDocID); err != nil {
		return fmt.Errorf("check native reach readiness marker: %w", err)
	} else if found {
		if _, err := s.CodeGraphAdj.DeleteBatch([][]byte{nativeCGReachMetaDocID}); err != nil {
			return fmt.Errorf("invalidate native reach readiness marker: %w", err)
		}
		if capVal, incSafe, ok := decodeNativeReachMeta(metaDoc); ok && incSafe && !hasBareNameMismatch {
			s.reachDirtyBaseValid = true
			s.reachDirtyOverflow = false
			s.reachDirtyCap = capVal
			s.reachDirtyCallees = make(map[string]struct{}, 32)
		} else {
			s.resetReachDirtyTrackingLocked()
		}
	} else if hasBareNameMismatch {
		s.resetReachDirtyTrackingLocked()
	}

	mutateOK := false
	defer func() {
		if !mutateOK {
			// A partial write failure leaves adjacency state uncertain relative to
			// the tracked dirty set; force a clean full rebuild on the next sync.
			s.resetReachDirtyTrackingLocked()
		}
	}()

	if len(items) > 0 {
		var updateItems []collections.UpdateBatchItem
		var updateSource []kvDoc
		insertIDs := make([][]byte, 0, len(items))
		insertDocs := make([][]byte, 0, len(items))
		for _, it := range items {
			if len(oldIDSet) > 0 {
				if _, existed := oldIDSet[string(it.id)]; existed {
					docCopy := it.doc
					updateItems = append(updateItems, collections.UpdateBatchItem{
						DocumentID: it.id,
						Update: func(existing []byte) ([]byte, bool, error) {
							if bytes.Equal(existing, docCopy) {
								return nil, false, nil
							}
							return docCopy, true, nil
						},
					})
					updateSource = append(updateSource, it)
					continue
				}
			}
			insertIDs = append(insertIDs, it.id)
			insertDocs = append(insertDocs, it.doc)
		}

		if len(updateItems) > 0 {
			results, err := s.CodeGraphAdj.UpdateBatch(updateItems)
			if err != nil {
				return fmt.Errorf("update native code graph batch: %w", err)
			}
			for i, res := range results {
				if !res.Matched {
					insertIDs = append(insertIDs, updateSource[i].id)
					insertDocs = append(insertDocs, updateSource[i].doc)
				} else if res.Modified && s.reachDirtyBaseValid {
					s.recordReachDirtyIDLocked(updateSource[i].id)
				}
			}
		}

		if len(insertIDs) > 0 {
			if err := s.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(insertIDs, insertDocs); err != nil {
				if errors.Is(err, collections.ErrDocumentExists) {
					s.resetReachDirtyTrackingLocked()
					// Self-heal after an interrupted prior sync: overwrite/insert all
					// updated parents' records first, then remove stale orphans.
					allParents := make(map[string]struct{}, len(updates))
					for p := range updates {
						if p != "" {
							allParents[p] = struct{}{}
						}
					}
					extraOld, extraErr := s.collectNativeParentOwnedIDs(allParents)
					if extraErr != nil {
						return fmt.Errorf("self-heal read native code graph manifests: %w", extraErr)
					}
					oldIDs = append(oldIDs, extraOld...)
					retryUpdate := make([]collections.UpdateBatchItem, len(insertIDs))
					for i := range insertIDs {
						docCopy := insertDocs[i]
						retryUpdate[i] = collections.UpdateBatchItem{
							DocumentID: insertIDs[i],
							Update: func([]byte) ([]byte, bool, error) {
								return docCopy, true, nil
							},
						}
					}
					results, upErr := s.CodeGraphAdj.UpdateBatch(retryUpdate)
					if upErr != nil {
						return fmt.Errorf("self-heal update native code graph batch: %w", upErr)
					}
					var missingIDs, missingDocs [][]byte
					for i, res := range results {
						if !res.Matched {
							missingIDs = append(missingIDs, insertIDs[i])
							missingDocs = append(missingDocs, insertDocs[i])
						}
					}
					if len(missingIDs) > 0 {
						if retryErr := s.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(missingIDs, missingDocs); retryErr != nil {
							return fmt.Errorf("insert native code graph batch (retry after orphan cleanup): %w", retryErr)
						}
					}
				} else {
					return fmt.Errorf("insert native code graph batch: %w", err)
				}
			} else if s.reachDirtyBaseValid {
				for _, id := range insertIDs {
					if !s.recordReachDirtyIDLocked(id) {
						break
					}
				}
			}
		}
	}

	if len(oldIDs) > 0 {
		newIDSet := make(map[string]struct{}, len(items))
		for _, it := range items {
			newIDSet[string(it.id)] = struct{}{}
		}
		stale := make([][]byte, 0, len(oldIDs))
		for _, id := range oldIDs {
			if _, kept := newIDSet[string(id)]; !kept {
				stale = append(stale, id)
				if s.reachDirtyBaseValid {
					s.recordReachDirtyIDLocked(id)
				}
			}
		}
		if err := s.deleteNativeIDsSorted(stale); err != nil {
			return err
		}
	}
	mutateOK = true
	return nil
}

// MarkNativeCodeGraphReadyOnly writes the readiness marker even for
// repositories with zero extracted edges and reclaims any legacy v3 `\x00cg/`
// UserRoot keys, without rebuilding the precomputed depth-3 incoming
// reachability index. Callers that want to commit sync_state before building
// the reach index should call MarkNativeCodeGraphReadyOnly followed later by
// RebuildCodeGraphReachIndexContext.
func (s *Store) MarkNativeCodeGraphReadyOnly() error {
	if s == nil || s.CodeGraphAdj == nil || s.readOnly {
		return nil
	}
	doc := wrapBSONBinary([]byte{nativeCGVersion})
	err := s.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs([][]byte{nativeCGMetaDocID}, [][]byte{doc})
	if err != nil && !errors.Is(err, collections.ErrDocumentExists) {
		return err
	}
	s.cleanupLegacyUserRootCodeGraph()
	return nil
}

// MarkNativeCodeGraphReady writes the readiness marker even for repositories
// with zero extracted edges so queries know the native `code_graph_adj`
// collection is active and do not fall back to legacy RepoEdges. It also
// reclaims any legacy v3 `\x00cg/` UserRoot keys on in-place upgrades and
// builds the precomputed depth-3 incoming reachability index.
func (s *Store) MarkNativeCodeGraphReady() error {
	if err := s.MarkNativeCodeGraphReadyOnly(); err != nil {
		return err
	}
	if s == nil || s.CodeGraphAdj == nil || s.readOnly {
		return nil
	}
	if _, err := s.RebuildCodeGraphReachIndex(); err != nil {
		return err
	}
	return nil
}

func (s *Store) cleanupLegacyUserRootCodeGraph() {
	if s == nil || s.backend == nil || s.readOnly {
		return
	}
	hasLegacy, err := s.backend.Has([]byte("\x00cg/m"))
	if err != nil || !hasLegacy {
		return
	}
	prefix := []byte("\x00cg/")
	end := []byte("\x00cg0")
	snap := s.backend.AcquireSnapshot()
	if snap == nil {
		return
	}
	it, err := snap.Iterator(prefix, end)
	if err != nil {
		_ = snap.Close()
		return
	}
	var keys [][]byte
	for it.Valid() {
		k := it.Key()
		if !bytes.HasPrefix(k, prefix) {
			break
		}
		keys = append(keys, append([]byte(nil), k...))
		it.Next()
	}
	_ = it.Close()
	_ = snap.Close()
	if len(keys) == 0 {
		return
	}
	batch := s.backend.NewBatch()
	if batch == nil {
		return
	}
	defer func() { _ = batch.Close() }()
	for _, k := range keys {
		_ = batch.Delete(k)
	}
	_ = batch.Write()
}

// ClearNativeCodeGraph deletes all records in `code_graph_adj`.
func (s *Store) ClearNativeCodeGraph() error {
	if s == nil || s.CodeGraphAdj == nil || s.readOnly {
		return nil
	}
	s.nativeReachGen.Add(1)
	const batchSize = 4096
	for {
		ids := make([][]byte, 0, batchSize)
		_, err := s.CodeGraphAdj.ScanDocumentIDsFunc(batchSize, func(id []byte) (bool, error) {
			ids = append(ids, append([]byte(nil), id...))
			return true, nil
		})
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		deleted, err := s.CodeGraphAdj.DeleteBatch(ids)
		if err != nil {
			return err
		}
		if deleted == 0 {
			return nil
		}
	}
}

// ScanCallers performs a contiguous native TreeDB B+Tree prefix scan for
// callers of calleeLower. Non-test callers are stored under partition '0' and
// test callers under partition '1', so non-test queries never scan test edges.
// Returning false from fn stops the iterator immediately.
func (v *NativeGraphView) ScanCallers(
	calleeLower string,
	includeTests bool,
	maskedParents map[string]struct{},
	fn func(NativeCodeGraphEdge) bool,
) error {
	if v == nil || v.col == nil || calleeLower == "" || fn == nil {
		return nil
	}
	cont, err := v.scanCallerPartition(calleeLower, '0', maskedParents, fn)
	if err != nil || !cont || !includeTests {
		return err
	}
	_, err = v.scanCallerPartition(calleeLower, '1', maskedParents, fn)
	return err
}

// ScanTestCallers scans only the test-caller partition ('1') for calleeLower.
func (v *NativeGraphView) ScanTestCallers(
	calleeLower string,
	maskedParents map[string]struct{},
	fn func(NativeCodeGraphEdge) bool,
) error {
	if v == nil || v.col == nil || calleeLower == "" || fn == nil {
		return nil
	}
	_, err := v.scanCallerPartition(calleeLower, '1', maskedParents, fn)
	return err
}

func isTransientNativeScanErr(err error) bool {
	// A read may flush buffered writes before opening its snapshot. A newer
	// root can win that publication. Retry only this pre-publication conflict;
	// never turn an ambiguous/accepted flush into a successful read.
	if backenddb.CommitPublicationAccepted(err) || errors.Is(err, collections.ErrCommitAmbiguous) ||
		errors.Is(err, collections.ErrRecoveryRequired) || errors.Is(err, backenddb.ErrRecoveryRequired) {
		return false
	}
	for err != nil {
		if _, joined := err.(interface{ Unwrap() []error }); joined {
			return false // do not discard a second failure
		}
		if cause := errors.Unwrap(err); cause != nil {
			err = cause
			continue
		}
		if errors.Is(err, backenddb.ErrConcurrentModification) || errors.Is(err, collections.ErrConcurrentMutation) {
			return true
		}
		// These three leaf errors are private in the pinned TreeDB API;
		// durable-root candidate base conflicts may also be formatted directly
		// with ": base=X current=Y" without wrapping a bare sentinel.
		msg := err.Error()
		if msg == "durable-root candidate base changed" ||
			strings.HasPrefix(msg, "durable-root candidate base changed:") ||
			msg == "concurrent modification detected during ordered root publish" ||
			msg == "concurrent modification detected during ordered root group publish" {
			return true
		}
		break
	}
	return false
}

func (v *NativeGraphView) scanCallerPartition(
	calleeLower string,
	testByte byte,
	maskedParents map[string]struct{},
	fn func(NativeCodeGraphEdge) bool,
) (bool, error) {
	return v.scanCallerPartitionFiltered(calleeLower, testByte, maskedParents, nil, nil, nil, func(e NativeCodeGraphEdge, _ bool) bool {
		return fn(e)
	}, nil)
}

func (v *NativeGraphView) scanCallerPartitionFiltered(
	calleeLower string,
	testByte byte,
	maskedParents map[string]struct{},
	budget *reachScanBudget,
	allowFilter func() bool,
	filter func(isTest bool, line int, pathBytes, callerNameBytes, callerQualBytes, calleeQualBytes []byte) nativeEdgeFilterAction,
	fn func(e NativeCodeGraphEdge, filtered bool) bool,
	sawRecord *bool,
) (bool, error) {
	c := sanitizeKeyToken(calleeLower)
	prefix := make([]byte, 0, 5+len(c))
	prefix = append(prefix, 'r', nativeCGSep)
	prefix = append(prefix, c...)
	prefix = append(prefix, nativeCGSep, testByte, nativeCGSep)

	afterID := make([]byte, len(prefix))
	copy(afterID, prefix)
	afterID[len(afterID)-1] = nativeCGSepPrev

	var lastID []byte
	for {
		pausedForYield := false
		cont := true
		for attempt := 0; attempt < maxNativeReadRetryAttempts; attempt++ {
			cont = true
			pausedForYield = false
			yielded := false
			var wrappedFilter func(isTest bool, line int, pathBytes, callerNameBytes, callerQualBytes, calleeQualBytes []byte) nativeEdgeFilterAction
			if filter != nil {
				wrappedFilter = func(isTest bool, line int, pathBytes, callerNameBytes, callerQualBytes, calleeQualBytes []byte) nativeEdgeFilterAction {
					yielded = true
					return filter(isTest, line, pathBytes, callerNameBytes, callerQualBytes, calleeQualBytes)
				}
			}
			_, err := v.col.ScanBorrowedDocumentsAfterFunc(afterID, math.MaxInt, func(rec collections.BorrowedDocumentRecord) (bool, error) {
				if !bytes.HasPrefix(rec.ID, prefix) {
					return false, nil
				}
				if sawRecord != nil {
					*sawRecord = true
				}
				lastID = append(lastID[:0], rec.ID...)
				var parentID string
				var parentIDBytes []byte
				if len(maskedParents) > 0 {
					parentID = unescapeKeyToken(string(rec.ID[len(prefix):]))
					if _, skip := maskedParents[parentID]; skip {
						return true, nil
					}
				} else {
					parentIDBytes = rec.ID[len(prefix):]
				}
				payload, uErr := unwrapBSONBinary(rec.Document)
				if uErr != nil {
					return true, nil
				}
				keepGoing, decErr := decodeNativeEdgeGroupFiltered(
					payload,
					parentID,
					parentIDBytes,
					allowFilter,
					wrappedFilter,
					func(e NativeCodeGraphEdge, filtered bool) bool {
						yielded = true
						return fn(e, filtered)
					},
				)
				if decErr == nil && !keepGoing {
					cont = false
					return false, nil
				}
				if budget != nil && budget.shouldYield() {
					pausedForYield = true
					return false, nil
				}
				return true, nil
			})
			if err != nil && !yielded && isTransientNativeScanErr(err) && attempt+1 < maxNativeReadRetryAttempts {
				time.Sleep(nativeReadRetryBackoff(attempt))
				continue
			}
			if err != nil {
				return cont, err
			}
			break
		}
		if !pausedForYield {
			return cont, nil
		}
		if !budget.maybeYield() {
			return false, nil
		}
		afterID = append(afterID[:0], lastID...)
	}
}

// ScanCallees performs a contiguous native TreeDB B+Tree prefix scan for
// outgoing calls from callerLower. Returning false from fn stops immediately.
func (v *NativeGraphView) ScanCallees(
	callerLower string,
	maskedParents map[string]struct{},
	fn func(NativeCodeGraphEdge) bool,
) error {
	return v.scanCalleesWithBudget(callerLower, maskedParents, nil, fn)
}

func (v *NativeGraphView) scanCalleesWithBudget(
	callerLower string,
	maskedParents map[string]struct{},
	budget *reachScanBudget,
	fn func(NativeCodeGraphEdge) bool,
) error {
	if v == nil || v.col == nil || callerLower == "" || fn == nil {
		return nil
	}
	c := sanitizeKeyToken(callerLower)
	prefix := make([]byte, 0, 3+len(c))
	prefix = append(prefix, 'f', nativeCGSep)
	prefix = append(prefix, c...)
	prefix = append(prefix, nativeCGSep)

	afterID := make([]byte, len(prefix))
	copy(afterID, prefix)
	afterID[len(afterID)-1] = nativeCGSepPrev

	var lastID []byte
	for {
		pausedForYield := false
		for attempt := 0; attempt < maxNativeReadRetryAttempts; attempt++ {
			pausedForYield = false
			yielded := false
			_, err := v.col.ScanBorrowedDocumentsAfterFunc(afterID, math.MaxInt, func(rec collections.BorrowedDocumentRecord) (bool, error) {
				if !bytes.HasPrefix(rec.ID, prefix) {
					return false, nil
				}
				lastID = append(lastID[:0], rec.ID...)
				parentID := unescapeKeyToken(string(rec.ID[len(prefix):]))
				if len(maskedParents) > 0 {
					if _, skip := maskedParents[parentID]; skip {
						return true, nil
					}
				}
				payload, uErr := unwrapBSONBinary(rec.Document)
				if uErr != nil {
					return true, nil
				}
				keepGoing, decErr := decodeNativeEdgeGroup(payload, parentID, func(e NativeCodeGraphEdge) bool {
					yielded = true
					return fn(e)
				})
				if decErr == nil && !keepGoing {
					return false, nil
				}
				if budget != nil && budget.shouldYield() {
					pausedForYield = true
					return false, nil
				}
				return true, nil
			})
			if err != nil && !yielded && isTransientNativeScanErr(err) && attempt+1 < maxNativeReadRetryAttempts {
				time.Sleep(nativeReadRetryBackoff(attempt))
				continue
			}
			if err != nil {
				return err
			}
			break
		}
		if !pausedForYield {
			return nil
		}
		if !budget.maybeYield() {
			return nil
		}
		afterID = append(afterID[:0], lastID...)
	}
}

// NativeReachEntry is one compact precomputed incoming-reachability entry
// stored in a depth tier (D1, D2, or D3) of a NativeReachRecord.
// Per-depth tiering and bounded hub truncation are inspired by
// zzet/gortex/internal/reach (Apache-2.0).
type NativeReachEntry struct {
	CallerName          string
	CallerQualifiedName string
	CallerKind          string
	CallerStartLine     int
	CallerEndLine       int
	CalleeName          string
	CalleeQualifiedName string
	Lang                string
	Path                string
	Line                int
	Snippet             string
	IsTest              bool
}

// NativeReachRecord holds precomputed depth-1, depth-2, and depth-3 incoming
// reachability tiers for a single bare lowercase callee symbol.
// Tiers are disjoint: each caller symbol (CallerQualifiedName@Path) appears
// in at most one tier (its shortest hop distance from the seed).
type NativeReachRecord struct {
	D1             []NativeReachEntry
	D2             []NativeReachEntry
	D3             []NativeReachEntry
	Truncated      bool
	TruncatedDepth uint8 // 0 = untruncated, 1..3 = earliest hop depth that lost results
}

func (r *NativeReachRecord) markTruncatedAt(depth uint8) {
	r.Truncated = true
	if depth > 0 && (r.TruncatedDepth == 0 || depth < r.TruncatedDepth) {
		r.TruncatedDepth = depth
	}
}

// NativeReachStats summarizes a RebuildCodeGraphReachIndex pass.
type NativeReachStats struct {
	SymbolsIndexed   int
	EntriesD1        int
	EntriesD2        int
	EntriesD3        int
	TruncatedSymbols int
	Incremental      bool
	FallbackReason   string
}

func encodeNativeReachMetaPayload(maxEntriesPerSymbol int, incrementalSafe bool) []byte {
	payload := binary.AppendUvarint([]byte{nativeCGReachVersion}, uint64(maxEntriesPerSymbol))
	var flags byte
	if incrementalSafe {
		flags |= nativeCGReachMetaFlagIncrementalSafe
	}
	return append(payload, flags)
}

func decodeNativeReachMeta(metaDoc []byte) (int, bool, bool) {
	payload, err := unwrapBSONBinary(metaDoc)
	if err != nil || len(payload) < 2 || payload[0] != nativeCGReachVersion {
		return 0, false, false
	}
	capVal, n := binary.Uvarint(payload[1:])
	if n <= 0 || capVal == 0 || capVal > uint64(math.MaxInt) {
		return 0, false, false
	}
	rest := payload[1+n:]
	// Legacy markers without the trailing flags byte lack whole-graph
	// incremental-traversal safety proof and are treated as unsafe.
	incrementalSafe := len(rest) >= 1 && (rest[0]&nativeCGReachMetaFlagIncrementalSafe) != 0
	return int(capVal), incrementalSafe, true
}

func parseNativeRevCalleeLower(id []byte) (string, bool) {
	if len(id) < 4 || id[0] != 'r' || id[1] != nativeCGSep {
		return "", false
	}
	rest := id[2:]
	sepIdx := bytes.IndexByte(rest, nativeCGSep)
	if sepIdx <= 0 {
		return "", false
	}
	return unescapeKeyToken(string(rest[:sepIdx])), true
}

func (s *Store) resetReachDirtyTrackingLocked() {
	s.reachDirtyBaseValid = false
	s.reachDirtyOverflow = false
	s.reachDirtyCap = 0
	s.reachDirtyCallees = nil
}

func (s *Store) recordReachDirtyIDLocked(id []byte) bool {
	if !s.reachDirtyBaseValid {
		return false
	}
	callee, ok := parseNativeRevCalleeLower(id)
	if !ok || callee == "" {
		return true
	}
	if s.reachDirtyCallees == nil {
		s.reachDirtyCallees = make(map[string]struct{}, 32)
	}
	s.reachDirtyCallees[callee] = struct{}{}
	if len(s.reachDirtyCallees) > reachIncrementalMaxSeeds {
		s.resetReachDirtyTrackingLocked()
		s.reachDirtyOverflow = true
		return false
	}
	return true
}

func appendNativeReachID(dst []byte, calleeLower string) []byte {
	c := sanitizeKeyToken(calleeLower)
	dst = append(dst, 'x', nativeCGSep)
	dst = append(dst, c...)
	return dst
}

func encodeNativeReachID(calleeLower string) []byte {
	return appendNativeReachID(nil, calleeLower)
}

func encodeNativeReachRecord(dst []byte, rec NativeReachRecord) []byte {
	dst = dst[:0]
	var flags byte
	if rec.Truncated {
		flags |= nativeCGReachFlagTrunc
		flags |= (rec.TruncatedDepth & 0x03) << 1
	}
	dst = append(dst, nativeCGReachVersion, flags)
	tiers := [3][]NativeReachEntry{rec.D1, rec.D2, rec.D3}
	for _, tier := range tiers {
		dst = binary.AppendUvarint(dst, uint64(len(tier)))
		for _, e := range tier {
			var eFlags byte
			if e.IsTest {
				eFlags |= nativeCGReachEntryIsTest
			}
			dst = append(dst, eFlags)
			dst = binary.AppendUvarint(dst, uint64(max(e.CallerStartLine, 0)))
			dst = binary.AppendUvarint(dst, uint64(max(e.CallerEndLine, 0)))
			dst = binary.AppendUvarint(dst, uint64(max(e.Line, 0)))
			dst = appendUvarintString(dst, e.CallerName)
			callerQual := e.CallerQualifiedName
			if callerQual == e.CallerName {
				callerQual = ""
			}
			dst = appendUvarintString(dst, callerQual)
			dst = appendUvarintString(dst, e.CallerKind)
			dst = appendUvarintString(dst, e.CalleeName)
			calleeQual := e.CalleeQualifiedName
			if calleeQual == e.CalleeName {
				calleeQual = ""
			}
			dst = appendUvarintString(dst, calleeQual)
			dst = appendUvarintString(dst, e.Lang)
			dst = appendUvarintString(dst, e.Path)
			dst = appendUvarintString(dst, e.Snippet)
		}
	}
	return dst
}

func decodeNativeReachRecord(raw []byte) (NativeReachRecord, error) {
	var rec NativeReachRecord
	if len(raw) < 2 {
		return rec, errors.New("short native code graph reach record")
	}
	if raw[0] != nativeCGReachVersion {
		return rec, fmt.Errorf("unsupported native code graph reach version %d", raw[0])
	}
	rec.Truncated = raw[1]&nativeCGReachFlagTrunc != 0
	rec.TruncatedDepth = (raw[1] >> 1) & 0x03
	pos := 2
	var tiers [3][]NativeReachEntry
	for t := 0; t < 3; t++ {
		count, read := binary.Uvarint(raw[pos:])
		if read <= 0 {
			return rec, errors.New("corrupt native reach tier count")
		}
		pos += read
		if count == 0 {
			continue
		}
		entries := make([]NativeReachEntry, 0, min(count, 4096))
		var (
			prevCallerName string
			prevCallerQual string
			prevCalleeName string
			prevCalleeQual string
			prevPath       string
			prevSnippet    string
		)
		for i := uint64(0); i < count; i++ {
			if pos >= len(raw) {
				return rec, errors.New("truncated native reach entry flags")
			}
			e := NativeReachEntry{
				IsTest: raw[pos]&nativeCGReachEntryIsTest != 0,
			}
			pos++
			var n uint64
			var r int
			var err error
			if n, r = binary.Uvarint(raw[pos:]); r <= 0 {
				return rec, errors.New("corrupt native reach caller_start_line")
			}
			e.CallerStartLine = int(n)
			pos += r
			if n, r = binary.Uvarint(raw[pos:]); r <= 0 {
				return rec, errors.New("corrupt native reach caller_end_line")
			}
			e.CallerEndLine = int(n)
			pos += r
			if n, r = binary.Uvarint(raw[pos:]); r <= 0 {
				return rec, errors.New("corrupt native reach line")
			}
			e.Line = int(n)
			pos += r
			var (
				callerNameBytes []byte
				callerQualBytes []byte
				callerKindBytes []byte
				calleeNameBytes []byte
				calleeQualBytes []byte
				langBytes       []byte
				pathBytes       []byte
				snippetBytes    []byte
			)
			if callerNameBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
				return rec, err
			}
			if callerQualBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
				return rec, err
			}
			e.CallerName = internPrevString(callerNameBytes, &prevCallerName)
			if len(callerQualBytes) == 0 || bytes.Equal(callerQualBytes, callerNameBytes) {
				e.CallerQualifiedName = e.CallerName
			} else {
				e.CallerQualifiedName = internPrevString(callerQualBytes, &prevCallerQual)
			}
			if callerKindBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
				return rec, err
			}
			e.CallerKind = internCodeGraphToken(callerKindBytes)
			if calleeNameBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
				return rec, err
			}
			if calleeQualBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
				return rec, err
			}
			e.CalleeName = internPrevString(calleeNameBytes, &prevCalleeName)
			if len(calleeQualBytes) == 0 || bytes.Equal(calleeQualBytes, calleeNameBytes) {
				e.CalleeQualifiedName = e.CalleeName
			} else {
				e.CalleeQualifiedName = internPrevString(calleeQualBytes, &prevCalleeQual)
			}
			if langBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
				return rec, err
			}
			e.Lang = internCodeGraphToken(langBytes)
			if pathBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
				return rec, err
			}
			e.Path = internPrevString(pathBytes, &prevPath)
			if snippetBytes, pos, err = readUvarintBytes(raw, pos); err != nil {
				return rec, err
			}
			e.Snippet = internPrevString(snippetBytes, &prevSnippet)
			entries = append(entries, e)
		}
		tiers[t] = entries
	}
	rec.D1 = tiers[0]
	rec.D2 = tiers[1]
	rec.D3 = tiers[2]
	return rec, nil
}

// SplitQualifiedSymbolName splits a symbol name on its rightmost qualification
// separator (`::`, `.`, or PHP `\`).
func SplitQualifiedSymbolName(sym string) (qual, bare string, hasQual bool) {
	sym = strings.TrimSpace(sym)
	bestIdx := -1
	bestLen := 0
	for _, sep := range []string{"::", ".", "\\"} {
		if idx := strings.LastIndex(sym, sep); idx >= 0 && idx+len(sep) < len(sym) && idx > bestIdx {
			bestIdx = idx
			bestLen = len(sep)
		}
	}
	if bestIdx >= 0 {
		return sym[:bestIdx], sym[bestIdx+bestLen:], true
	}
	return "", sym, false
}

// BareSymbolName returns the trailing bare identifier after any `::`, `.`, or
// PHP `\` qualification separator.
func BareSymbolName(sym string) string {
	_, bare, _ := SplitQualifiedSymbolName(sym)
	return bare
}

func nativeBareSymbolName(sym string) string {
	return BareSymbolName(sym)
}

// HasCodeGraphReachIndex reports whether the precomputed depth-3 incoming
// reachability index marker exists in `code_graph_adj`.
func (s *Store) HasCodeGraphReachIndex() bool {
	if s == nil || s.CodeGraphAdj == nil {
		return false
	}
	_, found, err := getIntoWithRetry(s.CodeGraphAdj, nativeCGReachMetaDocID)
	return err == nil && found
}

// HasReachIndex reports whether the precomputed depth-3 incoming reachability
// index marker exists in `code_graph_adj`.
func (v *NativeGraphView) HasReachIndex() bool {
	if v == nil || v.col == nil {
		return false
	}
	_, found, err := getIntoWithRetry(v.col, nativeCGReachMetaDocID)
	return err == nil && found
}

// GetCodeGraphReach performs an O(1) point lookup of the precomputed
// depth-1/2/3 incoming reachability record for bare lowercase calleeLower.
func (v *NativeGraphView) GetCodeGraphReach(calleeLower string) (NativeReachRecord, bool, error) {
	if v == nil || v.col == nil || calleeLower == "" {
		return NativeReachRecord{}, false, nil
	}
	id := encodeNativeReachID(calleeLower)
	doc, found, err := getIntoWithRetry(v.col, id)
	if err != nil || !found {
		return NativeReachRecord{}, false, err
	}
	payload, err := unwrapBSONBinary(doc)
	if err != nil {
		return NativeReachRecord{}, false, err
	}
	rec, err := decodeNativeReachRecord(payload)
	if err != nil {
		return NativeReachRecord{}, false, err
	}
	return rec, true, nil
}

// ClearCodeGraphReachIndex deletes the precomputed reachability records and
// readiness marker from `code_graph_adj` while preserving adjacency edges.
func (s *Store) ClearCodeGraphReachIndex() error {
	if s == nil || s.CodeGraphAdj == nil || s.readOnly {
		return nil
	}
	s.codeGraphMu.Lock()
	defer s.codeGraphMu.Unlock()
	s.nativeReachGen.Add(1)

	return s.deleteAllReachRecordsLocked()
}

func (s *Store) deleteAllReachRecordsLocked() error {
	s.resetReachDirtyTrackingLocked()
	// Both clear and rebuild must hide the index before deleting any records.
	// An unreadable readiness marker is not evidence of absence.
	if _, found, err := getIntoWithRetry(s.CodeGraphAdj, nativeCGReachMetaDocID); err != nil {
		return fmt.Errorf("check native reach readiness marker: %w", err)
	} else if found {
		if _, err := s.CodeGraphAdj.DeleteBatch([][]byte{nativeCGReachMetaDocID}); err != nil {
			return fmt.Errorf("invalidate native reach readiness marker: %w", err)
		}
	}
	allIDs, err := scanReachIDsKeyOnly(s.CodeGraphAdj.ScanDocumentIDsFunc)
	if err != nil {
		return fmt.Errorf("scan existing native reach records: %w", err)
	}
	const batchSize = 4096
	for start := 0; start < len(allIDs); start += batchSize {
		end := min(start+batchSize, len(allIDs))
		if _, err := s.CodeGraphAdj.DeleteBatch(allIDs[start:end]); err != nil {
			return fmt.Errorf("delete existing native reach records: %w", err)
		}
	}
	return nil
}

// scanReachIDsKeyOnly scans primary document IDs without reading or
// decompressing value-log payloads, returning all `x\x1f...` reach record IDs.
func scanReachIDsKeyOnly(scan func(int, func([]byte) (bool, error)) (bool, error)) ([][]byte, error) {
	prefix := []byte{'x', nativeCGSep}
	for attempt := 0; ; attempt++ {
		visited := false
		var ids [][]byte
		_, err := scan(math.MaxInt, func(id []byte) (bool, error) {
			visited = true
			if bytes.HasPrefix(id, prefix) {
				ids = append(ids, bytes.Clone(id))
				return true, nil
			}
			if bytes.Compare(id, prefix) > 0 {
				return false, nil
			}
			return true, nil
		})
		if err == nil {
			return ids, nil
		}
		if visited || attempt+1 >= maxNativeReadRetryAttempts || !isTransientNativeScanErr(err) {
			return nil, err
		}
		time.Sleep(nativeReadRetryBackoff(attempt))
	}
}

func scanReachIDs(scan func([]byte, int, func(collections.DocumentRecord) (bool, error)) (bool, error)) ([][]byte, error) {
	const batchSize = 4096
	prefix := []byte{'x', nativeCGSep}
	afterID := []byte{'x', nativeCGSepPrev}
	ids := make([][]byte, 0, batchSize)
	// The scan can flush buffered adjacency writes before opening a snapshot.
	// Only retry a known conflict before the first callback. Never pass a
	// partial batch to DeleteBatch or retry a deletion.
	for attempt := 0; ; attempt++ {
		visited := false
		_, err := scan(afterID, batchSize, func(rec collections.DocumentRecord) (bool, error) {
			visited = true
			if !bytes.HasPrefix(rec.ID, prefix) {
				return false, nil
			}
			ids = append(ids, bytes.Clone(rec.ID))
			return true, nil
		})
		if err == nil {
			return ids, nil
		}
		if visited || attempt+1 >= maxNativeReadRetryAttempts || !isTransientNativeScanErr(err) {
			return nil, err
		}
		time.Sleep(nativeReadRetryBackoff(attempt))
	}
}

type reachCacheKey struct {
	calleeLower string
	testByte    byte
}

type reachCacheEntry struct {
	key   reachCacheKey
	edges []NativeCodeGraphEdge
	bytes int
}

// reachEdgeCache is a strictly bounded transient LRU cache scoped to a single
// RebuildCodeGraphReachIndexWithCap invocation (discarded immediately on return).
// It eliminates repeated full-frame zstd/lz4 decompression of hot helper and
// hub reverse-edge partitions across depth-1/2/3 BFS traversals.
const reachEdgeCacheMaxOversized = 4096

type reachEdgeCache struct {
	maxBytes     int
	maxEntries   int
	curBytes     int
	items        map[reachCacheKey]*list.Element
	order        *list.List
	oversized    map[reachCacheKey]struct{}
	maxOversized int
}

func newReachEdgeCache(maxBytes, maxEntries int) *reachEdgeCache {
	if maxBytes <= 0 || maxEntries <= 0 {
		return nil
	}
	return &reachEdgeCache{
		maxBytes:     maxBytes,
		maxEntries:   maxEntries,
		items:        make(map[reachCacheKey]*list.Element, min(maxEntries, 1024)),
		order:        list.New(),
		maxOversized: min(maxEntries, reachEdgeCacheMaxOversized),
	}
}

func (c *reachEdgeCache) markOversized(key reachCacheKey) {
	if c == nil || c.maxOversized <= 0 {
		return
	}
	if _, ok := c.oversized[key]; ok {
		return
	}
	if len(c.oversized) >= c.maxOversized {
		return
	}
	if c.oversized == nil {
		c.oversized = make(map[reachCacheKey]struct{}, 16)
	}
	c.oversized[key] = struct{}{}
}

func (c *reachEdgeCache) isOversized(key reachCacheKey) bool {
	if c == nil || len(c.oversized) == 0 {
		return false
	}
	_, ok := c.oversized[key]
	return ok
}

func estimateEdgeSliceBytes(edges []NativeCodeGraphEdge) int {
	edgeSize := int64(unsafe.Sizeof(NativeCodeGraphEdge{}))
	total := int64(64)
	for i := range edges {
		e := &edges[i]
		total += int64(len(e.CallerName)+len(e.CallerLower)+len(e.CallerQualifiedName)+len(e.CallerKind)+
			len(e.CalleeName)+len(e.CalleeLower)+len(e.CalleeQualifiedName)+len(e.Lang)+
			len(e.Path)+len(e.TopDir)+len(e.ParentID)+len(e.Snippet)) + edgeSize
	}
	return int(total)
}

func (c *reachEdgeCache) get(key reachCacheKey) ([]NativeCodeGraphEdge, bool) {
	if c == nil {
		return nil, false
	}
	elem, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(elem)
	return elem.Value.(*reachCacheEntry).edges, true
}

func (c *reachEdgeCache) put(key reachCacheKey, edges []NativeCodeGraphEdge) {
	if c == nil {
		return
	}
	if len(edges) > reachEdgeCacheMaxEdgesPerPart {
		c.markOversized(key)
		return
	}
	sz := estimateEdgeSliceBytes(edges)
	if sz > c.maxBytes/4 {
		c.markOversized(key)
		return
	}
	if elem, ok := c.items[key]; ok {
		old := elem.Value.(*reachCacheEntry)
		c.curBytes -= old.bytes
		old.edges = edges
		old.bytes = sz
		c.curBytes += sz
		c.order.MoveToFront(elem)
	} else {
		elem := c.order.PushFront(&reachCacheEntry{
			key:   key,
			edges: edges,
			bytes: sz,
		})
		c.items[key] = elem
		c.curBytes += sz
	}
	for (c.curBytes > c.maxBytes || len(c.items) > c.maxEntries) && c.order.Len() > 0 {
		back := c.order.Back()
		ent := back.Value.(*reachCacheEntry)
		c.order.Remove(back)
		delete(c.items, ent.key)
		c.curBytes -= ent.bytes
	}
}

func lowerHexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	default:
		return 0, false
	}
}

// isCanonicalKeyTokenBytes reports whether escaped is the exact canonical output
// of sanitizeKeyToken(unescapeKeyToken(string(escaped))) without allocating.
func isCanonicalKeyTokenBytes(escaped []byte) bool {
	for i := 0; i < len(escaped); i++ {
		c := escaped[i]
		if c < 0x20 {
			return false
		}
		if c == '~' {
			if i+2 >= len(escaped) {
				return false
			}
			hi, ok1 := lowerHexNibble(escaped[i+1])
			lo, ok2 := lowerHexNibble(escaped[i+2])
			if !ok1 || !ok2 {
				return false
			}
			v := (hi << 4) | lo
			if v >= 0x20 && v != '~' {
				return false
			}
			i += 2
		}
	}
	return true
}

// equalToLowerString reports whether strings.ToLower(s) == lower without
// allocating for pure ASCII inputs, falling back to strings.ToLower for
// non-ASCII UTF-8.
func equalToLowerString(s, lower string) bool {
	if len(s) == len(lower) {
		for i := 0; i < len(s); i++ {
			sc, lc := s[i], lower[i]
			if sc >= utf8.RuneSelf || lc >= utf8.RuneSelf {
				return strings.ToLower(s) == lower
			}
			if sc >= 'A' && sc <= 'Z' {
				sc += 'a' - 'A'
			}
			if sc != lc {
				return false
			}
		}
		return true
	}
	if isASCIIString(s) && isASCIIString(lower) {
		return false
	}
	return strings.ToLower(s) == lower
}

// equalLowerStrings reports whether strings.ToLower(a) == strings.ToLower(b)
// without allocating for pure ASCII inputs, falling back to strings.ToLower
// for non-ASCII UTF-8.
func equalLowerStrings(a, b string) bool {
	if len(a) == len(b) {
		for i := 0; i < len(a); i++ {
			ac, bc := a[i], b[i]
			if ac >= utf8.RuneSelf || bc >= utf8.RuneSelf {
				return strings.ToLower(a) == strings.ToLower(b)
			}
			if ac >= 'A' && ac <= 'Z' {
				ac += 'a' - 'A'
			}
			if bc >= 'A' && bc <= 'Z' {
				bc += 'a' - 'A'
			}
			if ac != bc {
				return false
			}
		}
		return true
	}
	if isASCIIString(a) && isASCIIString(b) {
		return false
	}
	return strings.ToLower(a) == strings.ToLower(b)
}

// reachEdgeMultisetDigest tracks an O(1)-memory, order-independent multiset
// commitment over traversable (non-test, non-file) edges keyed by
// (callerLower, parentEsc, calleeLower) so rebuilds can verify forward-row
// `f\x1f` coverage for every traversable reverse edge without holding an
// unbounded edge set in memory.
type reachEdgeMultisetDigest struct {
	count uint64
	sum1  uint64
	sum2  uint64
}

func (d *reachEdgeMultisetDigest) merge(other reachEdgeMultisetDigest) {
	d.count += other.count
	d.sum1 += other.sum1
	d.sum2 += other.sum2
}

func digestMixBytePair(h1, h2 uint64, b byte) (uint64, uint64) {
	h1 ^= uint64(b)
	h1 *= 1099511628211
	h2 ^= uint64(b)
	h2 *= 0x9e3779b97f4a7c15
	return h1, h2
}

func digestWriteLowerString(h1, h2 uint64, s string) (uint64, uint64) {
	if isASCIIString(s) {
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			h1, h2 = digestMixBytePair(h1, h2, c)
		}
		return h1, h2
	}
	ls := strings.ToLower(s)
	for i := 0; i < len(ls); i++ {
		h1, h2 = digestMixBytePair(h1, h2, ls[i])
	}
	return h1, h2
}

func (d *reachEdgeMultisetDigest) add(callerRaw string, parentEsc []byte, calleeRaw string) {
	h1 := uint64(14695981039346656037)
	h2 := uint64(0xcbf29ce484222325 ^ 0x517cc1b727220a95)
	h1, h2 = digestWriteLowerString(h1, h2, callerRaw)
	h1, h2 = digestMixBytePair(h1, h2, nativeCGSep)
	for i := 0; i < len(parentEsc); i++ {
		h1, h2 = digestMixBytePair(h1, h2, parentEsc[i])
	}
	h1, h2 = digestMixBytePair(h1, h2, nativeCGSep)
	h1, h2 = digestWriteLowerString(h1, h2, calleeRaw)
	z1 := (h1 ^ (h1 >> 30)) * 0xbf58476d1ce4e5b9
	z1 = (z1 ^ (z1 >> 27)) * 0x94d049bb133111eb
	z1 ^= z1 >> 31
	z2 := (h2 ^ (h2 >> 30)) * 0x94d049bb133111eb
	z2 = (z2 ^ (z2 >> 27)) * 0xbf58476d1ce4e5b9
	z2 ^= z2 >> 31
	d.count++
	d.sum1 += z1
	d.sum2 += z2
}

// nativeRevEdgeHasBareNameMismatch reports whether a stored reverse-adjacency
// edge under key calleeLower violates the bare-name invariants required for
// incremental reachability updates. Shared by compactReachArena and the
// streaming rebuild path so both enforce identical incremental-safety rules.
func nativeRevEdgeHasBareNameMismatch(calleeLower string, isTest bool, callerKind, callerName, callerQual, calleeName string) bool {
	isTerminal := isTest || callerKind == "file"
	if !isTerminal {
		effCaller := callerQual
		if effCaller == "" {
			effCaller = callerName
		}
		if !equalLowerStrings(nativeBareSymbolName(effCaller), callerName) ||
			!equalLowerStrings(nativeBareSymbolName(callerName), callerName) {
			return true
		}
	}
	return !equalToLowerString(nativeBareSymbolName(calleeName), calleeLower)
}

// nativeEdgeGroupHasBareNameMismatch scans an encoded edge group without
// allocating per-edge strings and reports whether any edge violates
// nativeRevEdgeHasBareNameMismatch or whether the payload test flag disagrees
// with isTest. Returns a non-nil error if raw is malformed/truncated or ctx is
// canceled.
func nativeEdgeGroupHasBareNameMismatch(ctx context.Context, raw []byte, calleeLower string, isTest bool) (bool, error) {
	return nativeEdgeGroupHasBareNameMismatchWithDigest(ctx, raw, calleeLower, isTest, nil, nil)
}

func nativeEdgeGroupHasBareNameMismatchWithDigest(ctx context.Context, raw []byte, calleeLower string, isTest bool, digest *reachEdgeMultisetDigest, parentEsc []byte) (bool, error) {
	if len(raw) < 2 {
		return false, errors.New("short native code graph edge group")
	}
	if raw[0] != nativeCGVersion {
		return false, fmt.Errorf("unsupported native code graph version %d", raw[0])
	}
	if (raw[1]&nativeCGFlagIsTest != 0) != isTest {
		return true, nil
	}
	pos := 2
	var err error
	if _, pos, err = readUvarintBytes(raw, pos); err != nil {
		return false, err
	}
	if _, pos, err = readUvarintBytes(raw, pos); err != nil {
		return false, err
	}
	if _, pos, err = readUvarintBytes(raw, pos); err != nil {
		return false, err
	}
	count, read := binary.Uvarint(raw[pos:])
	if read <= 0 {
		return false, errors.New("corrupt native code graph edge count")
	}
	pos += read
	for i := uint64(0); i < count; i++ {
		if ctx != nil && i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		if len(raw)-pos < 12 {
			return false, errors.New("truncated native code graph edge entry")
		}
		pos += 12
		var cnB, cqB, ckB, enB []byte
		if cnB, pos, err = readUvarintBytes(raw, pos); err != nil {
			return false, err
		}
		if cqB, pos, err = readUvarintBytes(raw, pos); err != nil {
			return false, err
		}
		if ckB, pos, err = readUvarintBytes(raw, pos); err != nil {
			return false, err
		}
		if enB, pos, err = readUvarintBytes(raw, pos); err != nil {
			return false, err
		}
		if _, pos, err = readUvarintBytes(raw, pos); err != nil {
			return false, err
		}
		if _, pos, err = readUvarintBytes(raw, pos); err != nil {
			return false, err
		}
		if nativeRevEdgeHasBareNameMismatch(
			calleeLower,
			isTest,
			transientBytesString(ckB),
			transientBytesString(cnB),
			transientBytesString(cqB),
			transientBytesString(enB),
		) {
			return true, nil
		}
		if digest != nil && !isTest && transientBytesString(ckB) != "file" {
			digest.add(transientBytesString(cnB), parentEsc, calleeLower)
		}
	}
	return false, nil
}

// discoverNextCalleeBatchLocked performs a single sequential zero-copy scan
// over reverse adjacency records (`r\x1f<calleeEsc>\x1f<testByte>\x1f<parentEsc>`)
// strictly after cursor, returning up to limit distinct calleeLower names, the
// next cursor, and whether any scanned reverse record had a bare-name mismatch,
// non-canonical key encoding, test-flag disagreement, or malformed payload
// (fail-closed for incremental reachability safety).
// While scanning, it also preloads complete canonical reverse-edge partitions
// into cache so hop-1 lookups avoid re-reading and re-decompressing those frames.
// Caller must hold s.codeGraphMu (RLock or Lock).
func (s *Store) discoverNextCalleeBatchLocked(ctx context.Context, cursor []byte, limit int, cache *reachEdgeCache, scratch *reachScratch) ([]string, []byte, bool, error) {
	return s.discoverNextCalleeBatchWithDigestLocked(ctx, cursor, limit, cache, scratch, nil)
}

func (s *Store) discoverNextCalleeBatchWithDigestLocked(ctx context.Context, cursor []byte, limit int, cache *reachEdgeCache, scratch *reachScratch, revDigest *reachEdgeMultisetDigest) ([]string, []byte, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, cursor, false, err
		}
	}
	revPrefix := []byte{'r', nativeCGSep}
	for attempt := 0; attempt < maxNativeReadRetryAttempts; attempt++ {
		seeds := make([]string, 0, limit)
		var (
			lastCalleeEsc       []byte
			lastCalleeLower     string
			lastCalleeCanonical bool
			hasLastCallee       bool
			curPartByte         byte
			hasCurPart          bool
			curPartEdges        []NativeCodeGraphEdge
			curPartOK           bool
			batchMismatch       bool
			attemptDigest       reachEdgeMultisetDigest
			scannedDocs         int
			ctxErr              error
			nextCur             []byte
			yielded             bool
			hitLimit            bool
		)
		if scratch != nil {
			curPartEdges = scratch.resetPartBuf()
		}
		flushPart := func() {
			if hasCurPart && cache != nil {
				if curPartOK {
					if scratch != nil {
						var cached []NativeCodeGraphEdge
						if len(curPartEdges) > 0 {
							cached = make([]NativeCodeGraphEdge, len(curPartEdges))
							copy(cached, curPartEdges)
						}
						cache.put(reachCacheKey{calleeLower: lastCalleeLower, testByte: curPartByte}, cached)
					} else {
						cache.put(reachCacheKey{calleeLower: lastCalleeLower, testByte: curPartByte}, curPartEdges)
					}
				}
			}
			hasCurPart = false
			if scratch != nil {
				clear(curPartEdges)
				curPartEdges = curPartEdges[:0]
			} else {
				curPartEdges = nil
			}
			curPartOK = false
		}
		_, scanErr := s.CodeGraphAdj.ScanBorrowedDocumentsAfterFunc(cursor, math.MaxInt, func(rec collections.BorrowedDocumentRecord) (bool, error) {
			if !bytes.HasPrefix(rec.ID, revPrefix) {
				return false, nil
			}
			yielded = true
			scannedDocs++
			if ctx != nil && scannedDocs&63 == 0 {
				if cErr := ctx.Err(); cErr != nil {
					ctxErr = cErr
					return false, nil
				}
			}
			rest := rec.ID[len(revPrefix):]
			sepIdx := bytes.IndexByte(rest, nativeCGSep)
			if sepIdx <= 0 {
				batchMismatch = true
				return true, nil
			}
			calleeEsc := rest[:sepIdx]
			afterCallee := rest[sepIdx+1:]
			if len(afterCallee) < 2 || (afterCallee[0] != '0' && afterCallee[0] != '1') || afterCallee[1] != nativeCGSep {
				batchMismatch = true
				return true, nil
			}
			testByte := afterCallee[0]
			parentEsc := afterCallee[2:]

			if !hasLastCallee || !bytes.Equal(lastCalleeEsc, calleeEsc) {
				flushPart()
				if len(seeds) >= limit {
					hitLimit = true
					return false, nil
				}
				lastCalleeEsc = append(lastCalleeEsc[:0], calleeEsc...)
				lastCalleeLower = unescapeKeyToken(string(calleeEsc))
				lastCalleeCanonical = isCanonicalKeyTokenBytes(calleeEsc)
				hasLastCallee = true
				seeds = append(seeds, lastCalleeLower)
				curPartByte = testByte
				hasCurPart = true
				curPartOK = cache != nil && lastCalleeCanonical
				if !lastCalleeCanonical {
					batchMismatch = true
				}
			} else if !hasCurPart || curPartByte != testByte {
				flushPart()
				curPartByte = testByte
				hasCurPart = true
				curPartOK = cache != nil && lastCalleeCanonical
			}

			if !isCanonicalKeyTokenBytes(parentEsc) {
				batchMismatch = true
				curPartOK = false
				clear(curPartEdges)
				curPartEdges = curPartEdges[:0]
			}

			isTest := testByte == '1'
			var groupDigest reachEdgeMultisetDigest
			wantDigest := revDigest != nil && !batchMismatch && !isTest && lastCalleeCanonical && isCanonicalKeyTokenBytes(parentEsc)
			if curPartOK {
				parentID := unescapeKeyToken(string(parentEsc))
				payload, uErr := unwrapBSONBinary(rec.Document)
				if uErr != nil || len(payload) < 2 || (payload[1]&nativeCGFlagIsTest != 0) != isTest {
					batchMismatch = true
					curPartOK = false
					clear(curPartEdges)
					curPartEdges = curPartEdges[:0]
				} else {
					hitCacheCutoff := false
					_, decErr := decodeNativeEdgeGroup(payload, parentID, func(e NativeCodeGraphEdge) bool {
						if !batchMismatch && nativeRevEdgeHasBareNameMismatch(lastCalleeLower, isTest, e.CallerKind, e.CallerName, e.CallerQualifiedName, e.CalleeName) {
							batchMismatch = true
						}
						if wantDigest && !batchMismatch && e.CallerKind != "file" {
							groupDigest.add(e.CallerName, parentEsc, lastCalleeLower)
						}
						if len(curPartEdges) >= reachEdgeCacheMaxEdgesPerPart {
							cache.markOversized(reachCacheKey{calleeLower: lastCalleeLower, testByte: curPartByte})
							curPartOK = false
							hitCacheCutoff = true
							clear(curPartEdges)
							curPartEdges = curPartEdges[:0]
							return false
						}
						curPartEdges = appendBoundedPartBuf(curPartEdges, e)
						return true
					})
					if decErr != nil {
						batchMismatch = true
						curPartOK = false
						clear(curPartEdges)
						curPartEdges = curPartEdges[:0]
					} else if hitCacheCutoff && !batchMismatch {
						groupDigest = reachEdgeMultisetDigest{}
						var dPtr *reachEdgeMultisetDigest
						if wantDigest {
							dPtr = &groupDigest
						}
						mismatch, chkErr := nativeEdgeGroupHasBareNameMismatchWithDigest(ctx, payload, lastCalleeLower, isTest, dPtr, parentEsc)
						if chkErr != nil {
							if errors.Is(chkErr, context.Canceled) || errors.Is(chkErr, context.DeadlineExceeded) {
								ctxErr = chkErr
								return false, nil
							}
							batchMismatch = true
						} else if mismatch {
							batchMismatch = true
						}
					}
				}
			} else if !batchMismatch {
				payload, uErr := unwrapBSONBinary(rec.Document)
				if uErr != nil || len(payload) < 2 || (payload[1]&nativeCGFlagIsTest != 0) != isTest {
					batchMismatch = true
				} else {
					var dPtr *reachEdgeMultisetDigest
					if wantDigest {
						dPtr = &groupDigest
					}
					if mismatch, decErr := nativeEdgeGroupHasBareNameMismatchWithDigest(ctx, payload, lastCalleeLower, isTest, dPtr, parentEsc); decErr != nil {
						if errors.Is(decErr, context.Canceled) || errors.Is(decErr, context.DeadlineExceeded) {
							ctxErr = decErr
							return false, nil
						}
						batchMismatch = true
					} else if mismatch {
						batchMismatch = true
					}
				}
			}
			if wantDigest && !batchMismatch {
				attemptDigest.merge(groupDigest)
			}
			return true, nil
		})
		if ctxErr != nil {
			if scratch != nil {
				scratch.savePartBuf(curPartEdges)
			}
			return nil, cursor, false, ctxErr
		}
		if scanErr != nil {
			if scratch != nil {
				scratch.savePartBuf(curPartEdges)
			}
			if !yielded && isTransientNativeScanErr(scanErr) && attempt+1 < maxNativeReadRetryAttempts {
				time.Sleep(nativeReadRetryBackoff(attempt))
				continue
			}
			return nil, cursor, false, scanErr
		}
		flushPart()
		if scratch != nil {
			scratch.savePartBuf(curPartEdges)
		}
		if len(seeds) == 0 {
			return nil, cursor, batchMismatch, nil
		}
		if hitLimit || len(seeds) == limit {
			// Keys are `r\x1f<calleeEsc>\x1f<testByte>\x1f<parentEsc>`. Because
			// sanitizeKeyToken escapes all bytes < 0x20, 0x1f is strictly less than
			// any valid token byte, so `r\x1f<calleeEsc>\x1f\xff` lands strictly
			// past all reverse records for lastCalleeEsc and strictly before any
			// lexicographically greater calleeEsc.
			nextCur = make([]byte, 0, len(revPrefix)+len(lastCalleeEsc)+2)
			nextCur = append(nextCur, revPrefix...)
			nextCur = append(nextCur, lastCalleeEsc...)
			nextCur = append(nextCur, nativeCGSep, 0xff)
		} else {
			// Exhausted reverse adjacency prefix; return a sentinel past all `r\x1f` keys.
			nextCur = []byte{'r', nativeCGSep, 0xff}
		}
		if revDigest != nil && !batchMismatch {
			revDigest.merge(attemptDigest)
		}
		return seeds, nextCur, batchMismatch, nil
	}
	return nil, cursor, false, nil
}

type callerSymKey struct {
	qual string
	path string
}

type rankedCallerEdge struct {
	edge   NativeCodeGraphEdge
	symKey callerSymKey
	exact  bool
	seq    uint64
}

// compareRankedCallerEdge defines the exact deterministic ordering expected by
// search.Engine.lookupCallers: non-test before test, exact qualified callee
// match before bare match, Path ascending, Line ascending, scan order tiebreak.
func compareRankedCallerEdge(a, b rankedCallerEdge) int {
	if a.edge.IsTest != b.edge.IsTest {
		if !a.edge.IsTest {
			return -1
		}
		return 1
	}
	if a.exact != b.exact {
		if a.exact {
			return -1
		}
		return 1
	}
	if c := strings.Compare(a.edge.Path, b.edge.Path); c != 0 {
		return c
	}
	if a.edge.Line != b.edge.Line {
		if a.edge.Line < b.edge.Line {
			return -1
		}
		return 1
	}
	if a.seq < b.seq {
		return -1
	}
	if a.seq > b.seq {
		return 1
	}
	return 0
}

// callerEdgeLess defines the exact deterministic ordering expected by
// search.Engine.lookupCallers: non-test before test, exact qualified callee
// match before bare match, Path ascending, Line ascending, scan order tiebreak.
func callerEdgeLess(a, b rankedCallerEdge) bool {
	return compareRankedCallerEdge(a, b) < 0
}

const (
	reachScratchMaxTopKCap     = 4096
	reachScratchMaxMapEntries  = 4096
	reachScratchMaxFrontierCap = 256
)

// boundedCallerTopK retains at most limit distinct caller symbols (keyed by
// callerSymKey{CallerQualifiedName, Path}) with the smallest (best) edge under
// callerEdgeLess. Internally it maintains a max-heap rooted at the worst
// retained edge so high-fan-in scans never materialize more than O(limit)
// edges in RAM.
type boundedCallerTopK struct {
	limit int
	items []rankedCallerEdge
	bySym map[callerSymKey]int
}

func newBoundedCallerTopK(limit int) boundedCallerTopK {
	var h boundedCallerTopK
	h.reset(limit)
	return h
}

func (h *boundedCallerTopK) reset(limit int) {
	if limit < 1 {
		limit = 1
	}
	h.limit = limit
	clear(h.items)
	if h.items == nil || (cap(h.items) > reachScratchMaxTopKCap && limit <= reachScratchMaxTopKCap) {
		h.items = make([]rankedCallerEdge, 0, min(limit, 32))
	} else {
		h.items = h.items[:0]
	}
	if h.bySym == nil || (len(h.bySym) > reachScratchMaxMapEntries && limit <= reachScratchMaxMapEntries) {
		h.bySym = make(map[callerSymKey]int, min(limit, 32))
	} else {
		clear(h.bySym)
	}
}

func (h *boundedCallerTopK) clearAndDropReferences() {
	if cap(h.items) > reachScratchMaxTopKCap {
		h.items = nil
	} else {
		clear(h.items)
		h.items = h.items[:0]
	}
	if len(h.bySym) > reachScratchMaxTopKCap {
		h.bySym = nil
	} else {
		clear(h.bySym)
	}
}

func (h *boundedCallerTopK) swap(i, j int) {
	h.items[i], h.items[j] = h.items[j], h.items[i]
	h.bySym[h.items[i].symKey] = i
	h.bySym[h.items[j].symKey] = j
}

// worse returns true if items[i] is strictly worse (larger under callerEdgeLess)
// than items[j]. The max-heap keeps the worst retained edge at index 0.
func (h *boundedCallerTopK) worse(i, j int) bool {
	return callerEdgeLess(h.items[j], h.items[i])
}

func (h *boundedCallerTopK) siftUp(i int) {
	for i > 0 {
		parent := (i - 1) / 2
		if !h.worse(i, parent) {
			break
		}
		h.swap(i, parent)
		i = parent
	}
}

func (h *boundedCallerTopK) siftDown(i int) {
	n := len(h.items)
	for {
		left := 2*i + 1
		if left >= n {
			break
		}
		worst := left
		if right := left + 1; right < n && h.worse(right, left) {
			worst = right
		}
		if !h.worse(worst, i) {
			break
		}
		h.swap(i, worst)
		i = worst
	}
}

func compareRawToRanked(isTest bool, exact bool, path string, line int, seq uint64, b rankedCallerEdge) int {
	if isTest != b.edge.IsTest {
		if !isTest {
			return -1
		}
		return 1
	}
	if exact != b.exact {
		if exact {
			return -1
		}
		return 1
	}
	if c := strings.Compare(path, b.edge.Path); c != 0 {
		return c
	}
	if line != b.edge.Line {
		if line < b.edge.Line {
			return -1
		}
		return 1
	}
	if seq < b.seq {
		return -1
	}
	if seq > b.seq {
		return 1
	}
	return 0
}

// wouldAcceptRaw mirrors offer's acceptance predicate using transient byte
// views so uncached scans can skip allocating edge strings for candidates that
// cannot improve the bounded top-K heap. The transient strings never escape.
func (h *boundedCallerTopK) wouldAcceptRaw(isTest bool, exact bool, pathBytes []byte, line int, callerQualBytes []byte, seq uint64) bool {
	pathView := transientBytesString(pathBytes)
	key := callerSymKey{
		qual: transientBytesString(callerQualBytes),
		path: pathView,
	}
	if idx, ok := h.bySym[key]; ok {
		return compareRawToRanked(isTest, exact, pathView, line, seq, h.items[idx]) < 0
	}
	if len(h.items) < h.limit {
		return true
	}
	return compareRawToRanked(isTest, exact, pathView, line, seq, h.items[0]) < 0
}

func (h *boundedCallerTopK) offer(cand rankedCallerEdge) {
	if idx, ok := h.bySym[cand.symKey]; ok {
		if callerEdgeLess(cand, h.items[idx]) {
			h.items[idx] = cand
			// cand is strictly better (smaller) than the previous entry, so
			// in a max-heap it can only move down toward the leaves.
			h.siftDown(idx)
		}
		return
	}
	if len(h.items) < h.limit {
		idx := len(h.items)
		h.items = append(h.items, cand)
		h.bySym[cand.symKey] = idx
		h.siftUp(idx)
		return
	}
	if !callerEdgeLess(cand, h.items[0]) {
		return
	}
	delete(h.bySym, h.items[0].symKey)
	h.items[0] = cand
	h.bySym[cand.symKey] = 0
	h.siftDown(0)
}

func (h *boundedCallerTopK) sortedEdgesInto(dst []NativeCodeGraphEdge) []NativeCodeGraphEdge {
	clear(dst)
	n := len(h.items)
	if n == 0 {
		return dst[:0]
	}
	slices.SortFunc(h.items, compareRankedCallerEdge)
	if cap(dst) < n {
		dst = make([]NativeCodeGraphEdge, n)
	} else {
		dst = dst[:n]
	}
	for i, it := range h.items {
		dst[i] = it.edge
	}
	return dst
}

func (h *boundedCallerTopK) sortedEdges() []NativeCodeGraphEdge {
	if len(h.items) == 0 {
		return nil
	}
	return h.sortedEdgesInto(nil)
}

// reachScratch holds reusable, capacity-bounded working buffers shared across
// seeds within a single streaming rebuild or incremental reachability pass.
// All retained slice tails are zeroed and maps are cleared/shrunk between
// seeds so stale strings and oversized buckets are never pinned.
//
// Returned NativeReachRecord D1/D2/D3 slices alias d1Buf/d2Buf/d3Buf until the
// next resetForSeed or clear call on the same scratch (standalone scratch == nil
// callers allocate a local scratch and receive completely independent slices).
//
// Thin-consumer note (AGENTS.md): internal/store/code_graph_native.go is
// treedb-repo-mcp's domain-specific AST/symbol call-graph (not generic TreeDB
// storage/query machinery), and reachScratch is strictly transient per-rebuild
// buffer reuse (not a persistent sidecar cache).
type reachScratch struct {
	visitedSym   map[string]struct{}
	seenCaller   map[callerSymKey]struct{}
	frontier     []string
	nextFrontier []string
	top          boundedCallerTopK
	partBuf      []NativeCodeGraphEdge
	edgesOut     []NativeCodeGraphEdge
	d1Buf        []NativeReachEntry
	d2Buf        []NativeReachEntry
	d3Buf        []NativeReachEntry
}

func resetReachTierBuf(buf []NativeReachEntry) []NativeReachEntry {
	clear(buf)
	if cap(buf) > reachScratchMaxTopKCap {
		return nil
	}
	return buf[:0]
}

func (rs *reachScratch) resetForSeed(seedLower string) {
	if rs.visitedSym == nil || len(rs.visitedSym) > reachScratchMaxMapEntries {
		rs.visitedSym = make(map[string]struct{}, 16)
	} else {
		clear(rs.visitedSym)
	}
	rs.visitedSym[seedLower] = struct{}{}

	if rs.seenCaller == nil || len(rs.seenCaller) > reachScratchMaxMapEntries {
		rs.seenCaller = make(map[callerSymKey]struct{}, 32)
	} else {
		clear(rs.seenCaller)
	}

	clear(rs.frontier)
	if rs.frontier == nil || cap(rs.frontier) > reachScratchMaxFrontierCap {
		rs.frontier = make([]string, 0, defaultReachFrontierCap)
	} else {
		rs.frontier = rs.frontier[:0]
	}
	rs.frontier = append(rs.frontier, seedLower)

	clear(rs.nextFrontier)
	if rs.nextFrontier == nil || cap(rs.nextFrontier) > reachScratchMaxFrontierCap {
		rs.nextFrontier = make([]string, 0, defaultReachFrontierCap)
	} else {
		rs.nextFrontier = rs.nextFrontier[:0]
	}

	rs.d1Buf = resetReachTierBuf(rs.d1Buf)
	rs.d2Buf = resetReachTierBuf(rs.d2Buf)
	rs.d3Buf = resetReachTierBuf(rs.d3Buf)
}

// clear zeroes and releases all retained working buffers when a rebuild pass
// completes so transient scratch never retains references after exit.
func (rs *reachScratch) clear() {
	if rs == nil {
		return
	}
	clear(rs.visitedSym)
	rs.visitedSym = nil
	clear(rs.seenCaller)
	rs.seenCaller = nil
	clear(rs.frontier)
	rs.frontier = nil
	clear(rs.nextFrontier)
	rs.nextFrontier = nil
	rs.top.clearAndDropReferences()
	rs.top.items = nil
	rs.top.bySym = nil
	clear(rs.partBuf)
	rs.partBuf = nil
	clear(rs.edgesOut)
	rs.edgesOut = nil
	clear(rs.d1Buf)
	rs.d1Buf = nil
	clear(rs.d2Buf)
	rs.d2Buf = nil
	clear(rs.d3Buf)
	rs.d3Buf = nil
}

func (rs *reachScratch) resetPartBuf() []NativeCodeGraphEdge {
	clear(rs.partBuf)
	if cap(rs.partBuf) > reachEdgeCacheMaxEdgesPerPart {
		rs.partBuf = nil
	}
	return rs.partBuf[:0]
}

func (rs *reachScratch) savePartBuf(buf []NativeCodeGraphEdge) {
	clear(buf)
	if cap(buf) > reachEdgeCacheMaxEdgesPerPart {
		rs.partBuf = nil
		return
	}
	rs.partBuf = buf[:0]
}

// appendBoundedPartBuf appends e to buf while capping slice growth at
// reachEdgeCacheMaxEdgesPerPart so Go's growslice size-class rounding never
// pushes cap(buf) past the retention bound and defeats scratch reuse.
func appendBoundedPartBuf(buf []NativeCodeGraphEdge, e NativeCodeGraphEdge) []NativeCodeGraphEdge {
	if len(buf) == cap(buf) {
		nextCap := max(cap(buf)*2, 64)
		if nextCap > reachEdgeCacheMaxEdgesPerPart {
			nextCap = reachEdgeCacheMaxEdgesPerPart
		}
		next := make([]NativeCodeGraphEdge, len(buf), nextCap)
		copy(next, buf)
		clear(buf)
		buf = next
	}
	return append(buf, e)
}

func (rs *reachScratch) resetEdgesOut(keepLimit int) []NativeCodeGraphEdge {
	clear(rs.edgesOut)
	if cap(rs.edgesOut) > reachScratchMaxTopKCap && keepLimit <= reachScratchMaxTopKCap {
		rs.edgesOut = nil
	}
	return rs.edgesOut[:0]
}

type reachScanBudget struct {
	ctx        context.Context
	scanned    int
	cachedHits int
	max        int
	overflow   bool
	ctxErr     error
	yieldEvery int
	sinceYield int
	yieldFn    func() (aborted bool, err error)
	aborted    bool
}

func (b *reachScanBudget) charge() bool {
	if b == nil {
		return true
	}
	if b.stopped() {
		return false
	}
	b.scanned++
	b.sinceYield++
	if b.max > 0 && b.scanned > b.max {
		b.overflow = true
		return false
	}
	if b.ctx != nil && (b.scanned == 1 || b.scanned&63 == 0) {
		if err := b.ctx.Err(); err != nil {
			b.ctxErr = err
			return false
		}
	}
	return true
}

// chargeCached accounts for an in-RAM reachEdgeCache hit at a 1/8 discount
// (reachScanBudgetCachedWeight) relative to a TreeDB disk scan, while still
// advancing sinceYield on every edge so RLock yielding and context
// cancellation remain bounded and strict finite termination holds at 8x max.
func (b *reachScanBudget) chargeCached() bool {
	if b == nil {
		return true
	}
	if b.stopped() {
		return false
	}
	b.sinceYield++
	b.cachedHits++
	if b.cachedHits%reachScanBudgetCachedWeight == 0 {
		b.scanned++
		if b.max > 0 && b.scanned > b.max {
			b.overflow = true
			return false
		}
	}
	if b.ctx != nil && (b.cachedHits == 1 || b.cachedHits&63 == 0) {
		if err := b.ctx.Err(); err != nil {
			b.ctxErr = err
			return false
		}
	}
	return true
}

func (b *reachScanBudget) stopped() bool {
	return b != nil && (b.overflow || b.ctxErr != nil || b.aborted)
}

func (b *reachScanBudget) shouldYield() bool {
	return b != nil && b.yieldFn != nil && b.yieldEvery > 0 && b.sinceYield >= b.yieldEvery && !b.stopped()
}

// maybeYield releases and reacquires the caller's RLock via yieldFn when
// sinceYield has reached yieldEvery. Returns false if the scan must stop due
// to context cancellation or concurrent mutation abort.
func (b *reachScanBudget) maybeYield() bool {
	if !b.shouldYield() {
		return !b.stopped()
	}
	b.sinceYield = 0
	aborted, err := b.yieldFn()
	if err != nil {
		b.ctxErr = err
		return false
	}
	if aborted {
		b.aborted = true
		return false
	}
	return true
}

// scanSortedCallersLocked streams incoming reverse adjacency edges for
// calleeLower directly from TreeDB and selects at most remainingCap+1 distinct
// fresh callers in the exact deterministic order expected by
// search.Engine.lookupCallers, using O(remainingCap) working memory regardless
// of symbol fan-in.
// The returned slice is backed by scratch.edgesOut when scratch != nil and is
// valid until the next call sharing that scratch.
// Caller must hold s.codeGraphMu (RLock or Lock).
func (s *Store) scanSortedCallersLocked(
	calleeLower string,
	targetSym string,
	seedLower string,
	seenCaller map[callerSymKey]struct{},
	remainingCap int,
	cache *reachEdgeCache,
	budget *reachScanBudget,
	scratch *reachScratch,
) ([]NativeCodeGraphEdge, error) {
	if targetSym == "" {
		targetSym = calleeLower
	}
	if calleeLower == "" {
		return nil, nil
	}
	if scratch == nil {
		var local reachScratch
		scratch = &local
	}
	keepLimit := max(remainingCap, 0) + 1
	checkOnly := remainingCap <= 0
	var (
		foundAny    bool
		firstEdge   NativeCodeGraphEdge
		filterExact bool
		filterSeq   uint64
	)
	if !checkOnly {
		scratch.top.reset(keepLimit)
		defer scratch.top.clearAndDropReferences()
	}
	view := &NativeGraphView{col: s.CodeGraphAdj}
	var seq uint64
	collect := func(e NativeCodeGraphEdge, fromCache bool) bool {
		if fromCache {
			if !budget.chargeCached() {
				return false
			}
		} else if !budget.charge() {
			return false
		}
		cq := e.CallerQualifiedName
		if cq == "" {
			cq = e.CallerName
		}
		if strings.EqualFold(cq, seedLower) || strings.EqualFold(e.CallerName, seedLower) {
			return true
		}
		symKey := callerSymKey{qual: cq, path: e.Path}
		if _, already := seenCaller[symKey]; already {
			return true
		}
		e.CallerQualifiedName = cq
		// When remainingCap <= 0, computeSeedReachLocked only needs to know
		// whether at least one fresh caller exists to mark truncation at this
		// hop, so skip heap/map work and stop immediately on the first match.
		if checkOnly {
			foundAny = true
			firstEdge = e
			return false
		}
		seq++
		scratch.top.offer(rankedCallerEdge{
			edge:   e,
			symKey: symKey,
			exact:  strings.EqualFold(e.CalleeQualifiedName, targetSym),
			seq:    seq,
		})
		return true
	}
	filterRaw := func(isTest bool, line int, pathBytes, callerNameBytes, callerQualBytes, calleeQualBytes []byte) nativeEdgeFilterAction {
		if !budget.charge() {
			return nativeEdgeStop
		}
		if equalFoldBytesString(callerQualBytes, seedLower) || equalFoldBytesString(callerNameBytes, seedLower) {
			return nativeEdgeSkip
		}
		if seenCallerContains(seenCaller, callerQualBytes, pathBytes) {
			return nativeEdgeSkip
		}
		if checkOnly {
			return nativeEdgeAccept
		}
		seq++
		exact := equalFoldBytesString(calleeQualBytes, targetSym)
		if !scratch.top.wouldAcceptRaw(isTest, exact, pathBytes, line, callerQualBytes, seq) {
			return nativeEdgeSkip
		}
		filterExact = exact
		filterSeq = seq
		return nativeEdgeAccept
	}
	acceptFiltered := func(e NativeCodeGraphEdge) bool {
		if checkOnly {
			foundAny = true
			firstEdge = e
			return false
		}
		scratch.top.offer(rankedCallerEdge{
			edge:   e,
			symKey: callerSymKey{qual: e.CallerQualifiedName, path: e.Path},
			exact:  filterExact,
			seq:    filterSeq,
		})
		return true
	}
	alwaysFilter := func() bool { return true }
	scanPartition := func(testByte byte) error {
		key := reachCacheKey{calleeLower: calleeLower, testByte: testByte}
		if cached, ok := cache.get(key); ok {
			for i := range cached {
				if !collect(cached[i], true) {
					break
				}
				if budget.shouldYield() && !budget.maybeYield() {
					break
				}
			}
			return nil
		}
		// Cache-integrity invariant: only enable zero-alloc filtered decode
		// when cache == nil, cacheOK == false (including checkOnly probes,
		// where cacheOK is forced false so partial edges can never enter cache),
		// or the partition was previously marked oversized.
		if cache == nil || checkOnly || cache.isOversized(key) {
			var sawRecord bool
			cont, err := view.scanCallerPartitionFiltered(calleeLower, testByte, nil, budget, alwaysFilter, filterRaw, func(e NativeCodeGraphEdge, _ bool) bool {
				return acceptFiltered(e)
			}, &sawRecord)
			if err != nil {
				return err
			}
			// Cache confirmed-empty leaf/absent partitions after a complete,
			// error-free capped probe with zero matching records so subsequent
			// visits skip TreeDB prefix scans without mis-caching partitions
			// whose records were skipped or malformed.
			if cache != nil && checkOnly && !sawRecord && cont && !budget.stopped() {
				cache.put(key, nil)
			}
			return nil
		}
		partBuf := scratch.resetPartBuf()
		cacheOK := true
		aborted := false
		allowFilter := func() bool {
			if !cacheOK {
				return true
			}
			if len(partBuf) >= reachEdgeCacheMaxEdgesPerPart {
				cache.markOversized(key)
				cacheOK = false
				clear(partBuf)
				partBuf = partBuf[:0]
				return true
			}
			return false
		}
		_, err := view.scanCallerPartitionFiltered(calleeLower, testByte, nil, budget, allowFilter, filterRaw, func(e NativeCodeGraphEdge, filtered bool) bool {
			if filtered {
				if !acceptFiltered(e) {
					aborted = true
					return false
				}
				return true
			}
			if cacheOK {
				if len(partBuf) >= reachEdgeCacheMaxEdgesPerPart {
					cache.markOversized(key)
					cacheOK = false
					clear(partBuf)
					partBuf = partBuf[:0]
				} else {
					partBuf = appendBoundedPartBuf(partBuf, e)
				}
			}
			if !collect(e, false) {
				aborted = true
				return false
			}
			return true
		}, nil)
		if err != nil {
			scratch.savePartBuf(partBuf)
			return err
		}
		if cacheOK && !aborted && !budget.stopped() {
			var cached []NativeCodeGraphEdge
			if len(partBuf) > 0 {
				cached = make([]NativeCodeGraphEdge, len(partBuf))
				copy(cached, partBuf)
			}
			cache.put(key, cached)
		}
		scratch.savePartBuf(partBuf)
		return nil
	}
	if err := scanPartition('0'); err != nil {
		return nil, err
	}
	if budget.stopped() {
		return nil, nil
	}
	// Non-test callers always sort strictly before test callers. If fresh
	// non-test callers alone already fill keepLimit (remainingCap+1),
	// partition '1' can never contribute an entry before truncation triggers.
	needTestPart := !foundAny
	if !checkOnly {
		needTestPart = len(scratch.top.items) < keepLimit
	}
	if needTestPart {
		if err := scanPartition('1'); err != nil {
			return nil, err
		}
	}
	if budget.stopped() {
		return nil, nil
	}
	if checkOnly {
		if !foundAny {
			return nil, nil
		}
		out := scratch.resetEdgesOut(1)
		out = append(out, firstEdge)
		scratch.edgesOut = out
		return out, nil
	}
	out := scratch.top.sortedEdgesInto(scratch.resetEdgesOut(keepLimit))
	scratch.edgesOut = out
	return out, nil
}

// computeSeedReachLocked computes the bounded depth-1/2/3 incoming reachability
// record for seedLower directly from TreeDB reverse adjacency prefix scans.
// Callers processing multiple seeds should pass a reusable *reachScratch to
// avoid per-seed and per-hop map/slice churn; when scratch != nil, the returned
// rec.D1/D2/D3 slices alias scratch's tier buffers until the next
// computeSeedReachLocked/resetForSeed/clear call on that scratch (empty tiers
// are always returned as nil). A nil scratch allocates a local one so the
// returned slices are completely independent.
// Caller must hold s.codeGraphMu (RLock or Lock).
func (s *Store) computeSeedReachLocked(seedLower string, maxEntriesPerSymbol int, cache *reachEdgeCache, budget *reachScanBudget, scratch *reachScratch) (rec NativeReachRecord, err error) {
	if scratch == nil {
		var local reachScratch
		scratch = &local
	}
	scratch.resetForSeed(seedLower)
	d1 := scratch.d1Buf
	d2 := scratch.d2Buf
	d3 := scratch.d3Buf
	defer func() {
		if len(d1) > 0 {
			rec.D1 = d1
		}
		if len(d2) > 0 {
			rec.D2 = d2
		}
		if len(d3) > 0 {
			rec.D3 = d3
		}
		if cap(d1) > reachScratchMaxTopKCap {
			scratch.d1Buf = nil
		} else {
			scratch.d1Buf = d1
		}
		if cap(d2) > reachScratchMaxTopKCap {
			scratch.d2Buf = nil
		} else {
			scratch.d2Buf = d2
		}
		if cap(d3) > reachScratchMaxTopKCap {
			scratch.d3Buf = nil
		} else {
			scratch.d3Buf = d3
		}
		if cap(scratch.edgesOut) > reachScratchMaxTopKCap {
			scratch.edgesOut = nil
		} else {
			clear(scratch.edgesOut)
			scratch.edgesOut = scratch.edgesOut[:0]
		}
		if len(scratch.seenCaller) > reachScratchMaxMapEntries {
			scratch.seenCaller = nil
		} else {
			clear(scratch.seenCaller)
		}
		if len(scratch.visitedSym) > reachScratchMaxMapEntries {
			scratch.visitedSym = nil
		} else {
			clear(scratch.visitedSym)
		}
	}()
	visitedSym := scratch.visitedSym
	seenCaller := scratch.seenCaller
	totalEntries := 0
	capReached := false

	for hop := 1; hop <= 3 && len(scratch.frontier) > 0; hop++ {
		clear(scratch.nextFrontier)
		scratch.nextFrontier = scratch.nextFrontier[:0]
		for _, cur := range scratch.frontier {
			if budget.stopped() {
				return rec, nil
			}
			curBareLower := strings.ToLower(nativeBareSymbolName(cur))
			edges, scanErr := s.scanSortedCallersLocked(curBareLower, cur, seedLower, seenCaller, maxEntriesPerSymbol-totalEntries, cache, budget, scratch)
			if scanErr != nil {
				return rec, scanErr
			}
			if budget.stopped() {
				return rec, nil
			}
			if grow := min(len(edges), max(maxEntriesPerSymbol-totalEntries, 0)); grow > 0 {
				switch hop {
				case 1:
					d1 = slices.Grow(d1, grow)
				case 2:
					d2 = slices.Grow(d2, grow)
				case 3:
					d3 = slices.Grow(d3, grow)
				}
			}
			for _, ed := range edges {
				callerQual := ed.CallerQualifiedName
				if callerQual == "" {
					callerQual = ed.CallerName
				}
				if strings.EqualFold(callerQual, seedLower) || strings.EqualFold(ed.CallerName, seedLower) {
					continue
				}
				symKey := callerSymKey{qual: callerQual, path: ed.Path}
				if _, dup := seenCaller[symKey]; dup {
					continue
				}
				if totalEntries >= maxEntriesPerSymbol {
					rec.markTruncatedAt(uint8(hop))
					capReached = true
					break
				}
				seenCaller[symKey] = struct{}{}
				totalEntries++
				entry := NativeReachEntry{
					CallerName:          ed.CallerName,
					CallerQualifiedName: callerQual,
					CallerKind:          ed.CallerKind,
					CallerStartLine:     ed.CallerStartLine,
					CallerEndLine:       ed.CallerEndLine,
					CalleeName:          ed.CalleeName,
					CalleeQualifiedName: ed.CalleeQualifiedName,
					Lang:                ed.Lang,
					Path:                ed.Path,
					Line:                ed.Line,
					Snippet:             ed.Snippet,
					IsTest:              ed.IsTest,
				}
				switch hop {
				case 1:
					d1 = append(d1, entry)
				case 2:
					d2 = append(d2, entry)
				case 3:
					d3 = append(d3, entry)
				}
				if hop < 3 {
					nextKey := strings.ToLower(callerQual)
					if _, seen := visitedSym[nextKey]; !seen && ed.CallerKind != "file" && !ed.IsTest {
						visitedSym[nextKey] = struct{}{}
						if len(scratch.nextFrontier) < defaultReachFrontierCap {
							scratch.nextFrontier = append(scratch.nextFrontier, callerQual)
						} else {
							rec.markTruncatedAt(uint8(hop + 1))
						}
					}
				}
			}
			if capReached {
				break
			}
		}
		if capReached {
			break
		}
		scratch.frontier, scratch.nextFrontier = scratch.nextFrontier, scratch.frontier
	}
	return rec, nil
}

// RebuildCodeGraphReachIndex builds and atomically publishes the precomputed
// depth-1/2/3 incoming reachability index in `code_graph_adj` using
// DefaultCodeGraphReachCap.
func (s *Store) RebuildCodeGraphReachIndex() (NativeReachStats, error) {
	return s.RebuildCodeGraphReachIndexWithCapContext(context.Background(), DefaultCodeGraphReachCap)
}

// RebuildCodeGraphReachIndexContext builds and atomically publishes the
// precomputed depth-1/2/3 incoming reachability index using
// DefaultCodeGraphReachCap while honoring ctx cancellation between batches.
func (s *Store) RebuildCodeGraphReachIndexContext(ctx context.Context) (NativeReachStats, error) {
	return s.RebuildCodeGraphReachIndexWithCapContext(ctx, DefaultCodeGraphReachCap)
}

// RebuildCodeGraphReachIndexWithCap builds and atomically publishes the
// precomputed depth-1/2/3 incoming reachability index in `code_graph_adj`
// with a per-symbol total entry cap to bound high-fan-in hubs.
//
// It streams callees in bounded batches directly from TreeDB reverse adjacency
// prefix scans (`r\x1f...`), uses a strictly bounded transient LRU cache for
// decoded reverse-edge partitions, and flushes bounded output batches (`x\x1f...`)
// so peak RAM stays bounded regardless of repo size.
func (s *Store) RebuildCodeGraphReachIndexWithCap(maxEntriesPerSymbol int) (NativeReachStats, error) {
	return s.RebuildCodeGraphReachIndexWithCapContext(context.Background(), maxEntriesPerSymbol)
}

// RebuildCodeGraphReachIndexWithCapContext behaves like
// RebuildCodeGraphReachIndexWithCap and checks ctx cancellation between batches.
func (s *Store) RebuildCodeGraphReachIndexWithCapContext(ctx context.Context, maxEntriesPerSymbol int) (NativeReachStats, error) {
	var stats NativeReachStats
	if s == nil || s.CodeGraphAdj == nil {
		return stats, nil
	}
	if s.readOnly {
		return stats, errors.New("store: cannot rebuild native code graph reach index in read-only mode")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if maxEntriesPerSymbol <= 0 {
		maxEntriesPerSymbol = DefaultCodeGraphReachCap
	}

	s.reachBuildMu.Lock()
	defer s.reachBuildMu.Unlock()

	// Fast incremental path: when the prior on-disk reach index was clean at
	// maxEntriesPerSymbol and only a bounded set of callee seeds changed, update
	// only the affected 2-hop forward cone in place instead of deleting and
	// rebuilding the entire repository's reach index.
	s.codeGraphMu.Lock()
	if err := ctx.Err(); err != nil {
		s.codeGraphMu.Unlock()
		return stats, err
	}
	startGen := s.nativeReachGen.Load()
	var incSeeds []string
	var incNoOp bool
	fallbackReason := ""
	if s.reachDirtyOverflow {
		fallbackReason = "seeds_overflow"
	} else if !s.reachDirtyBaseValid {
		fallbackReason = "base_invalid"
	} else if s.reachDirtyCap != maxEntriesPerSymbol {
		fallbackReason = "cap_mismatch"
	} else if len(s.reachDirtyCallees) > reachIncrementalMaxSeeds {
		fallbackReason = "seeds_overflow"
	} else if len(s.reachDirtyCallees) == 0 {
		incNoOp = true
	} else {
		incSeeds = make([]string, 0, len(s.reachDirtyCallees))
		for sym := range s.reachDirtyCallees {
			incSeeds = append(incSeeds, sym)
		}
		sort.Strings(incSeeds)
	}
	if incNoOp {
		metaPayload := encodeNativeReachMetaPayload(maxEntriesPerSymbol, true)
		metaDoc := wrapBSONBinary(metaPayload)
		if err := s.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs([][]byte{nativeCGReachMetaDocID}, [][]byte{metaDoc}); err != nil && !errors.Is(err, collections.ErrDocumentExists) {
			s.codeGraphMu.Unlock()
			return stats, fmt.Errorf("republish native reach readiness marker: %w", err)
		}
		s.resetReachDirtyTrackingLocked()
		s.codeGraphMu.Unlock()
		return NativeReachStats{Incremental: true}, nil
	}
	s.codeGraphMu.Unlock()

	// Bound concurrent reachability rebuilds (both incremental and full
	// fallback) across repositories so multi-repo syncs never saturate host CPU
	// cores. When incremental falls back to a full rebuild, reuse the held slot.
	releaseReachSlot, slotErr := acquireReachRebuildSlot(ctx)
	if slotErr != nil {
		return stats, slotErr
	}
	defer releaseReachSlot()

	if len(incSeeds) > 0 {
		incStats, done, incReason, incErr := s.tryIncrementalCodeGraphReachUpdate(ctx, startGen, incSeeds, maxEntriesPerSymbol)
		if incErr != nil {
			return incStats, incErr
		}
		if done {
			return incStats, nil
		}
		if incReason != "" {
			fallbackReason = incReason
		}
	}
	stats.FallbackReason = fallbackReason

	// Step 1: Hide the readiness marker before mutating reach records so
	// readers fall back to live BFS while the rebuild is in progress, without
	// purging existing `x\x1f...` rows up front so unchanged rows can be
	// skipped during diff-before-write.
	// Recheck ctx.Err() after acquiring both locks so a rebuild canceled while
	// queued behind another rebuild never hides a freshly published index.
	s.codeGraphMu.Lock()
	if err := ctx.Err(); err != nil {
		s.codeGraphMu.Unlock()
		return stats, err
	}
	startGen = s.nativeReachGen.Load()
	s.resetReachDirtyTrackingLocked()
	if _, found, err := getIntoWithRetry(s.CodeGraphAdj, nativeCGReachMetaDocID); err != nil {
		s.codeGraphMu.Unlock()
		return stats, fmt.Errorf("check native reach readiness marker: %w", err)
	} else if found {
		if _, err := s.CodeGraphAdj.DeleteBatch([][]byte{nativeCGReachMetaDocID}); err != nil {
			s.codeGraphMu.Unlock()
			return stats, fmt.Errorf("invalidate native reach readiness marker: %w", err)
		}
	}
	s.codeGraphMu.Unlock()

	// Step 1.5: Snapshot existing `x\x1f...` reach record IDs (key-only, zero
	// value-log reads) so warm rebuilds only rewrite changed/new symbols and
	// delete truly removed symbols instead of churning all reach records.
	s.codeGraphMu.RLock()
	if s.nativeReachGen.Load() != startGen {
		s.codeGraphMu.RUnlock()
		return NativeReachStats{}, nil
	}
	existingIDs, scanExistingErr := scanReachIDsKeyOnly(s.CodeGraphAdj.ScanDocumentIDsFunc)
	s.codeGraphMu.RUnlock()
	if scanExistingErr != nil {
		return stats, fmt.Errorf("scan existing native reach records: %w", scanExistingErr)
	}
	if len(existingIDs) > 1 && !slices.IsSortedFunc(existingIDs, bytes.Compare) {
		slices.SortFunc(existingIDs, bytes.Compare)
	}
	var seenExisting []bool
	if len(existingIDs) > 0 {
		seenExisting = make([]bool, len(existingIDs))
	}

	type kvSpan struct {
		idOff, idLen   int
		docOff, docLen int
	}
	type kvDoc struct {
		id  []byte
		doc []byte
	}
	spans := make([]kvSpan, 0, reachBuildBatchSize)
	idSlab := make([]byte, 0, reachBuildBatchSize*24)
	docSlab := make([]byte, 0, reachBuildFlushBytes)
	var payloadScratch []byte
	var diffReadBuf []byte

	resetBatchBuffers := func() {
		spans = spans[:0]
		idSlab = idSlab[:0]
		docSlab = docSlab[:0]
		if cap(docSlab) > reachBuildFlushBytes*2 {
			docSlab = make([]byte, 0, reachBuildFlushBytes)
		}
		if cap(payloadScratch) > 1*1024*1024 {
			payloadScratch = nil
		}
		if cap(diffReadBuf) > 1*1024*1024 {
			diffReadBuf = nil
		}
	}

	flushBatch := func() error {
		if len(spans) == 0 {
			return nil
		}
		items := make([]kvDoc, len(spans))
		for i, sp := range spans {
			items[i] = kvDoc{
				id:  idSlab[sp.idOff : sp.idOff+sp.idLen : sp.idOff+sp.idLen],
				doc: docSlab[sp.docOff : sp.docOff+sp.docLen : sp.docOff+sp.docLen],
			}
		}
		sort.Slice(items, func(i, j int) bool {
			return bytes.Compare(items[i].id, items[j].id) < 0
		})

		// Cold build (no pre-existing reach rows): fast pure-insert path.
		if len(existingIDs) == 0 {
			ids := make([][]byte, len(items))
			docs := make([][]byte, len(items))
			for i, it := range items {
				ids[i] = it.id
				docs[i] = it.doc
			}

			s.codeGraphMu.Lock()
			if err := ctx.Err(); err != nil {
				s.codeGraphMu.Unlock()
				return err
			}
			if s.nativeReachGen.Load() != startGen {
				s.codeGraphMu.Unlock()
				return errReachBuildAborted
			}
			insErr := s.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(ids, docs)
			s.codeGraphMu.Unlock()
			if insErr != nil {
				return fmt.Errorf("insert native reach records: %w", insErr)
			}
			s.reachFullRebuildRowsWritten.Add(int64(len(items)))
			resetBatchBuffers()
			return nil
		}

		// Warm rebuild: diff against existing TreeDB rows under RLock and only
		// acquire the write lock for changed or newly created symbols.
		var existingCandidates []kvDoc
		var insertItems []kvDoc
		for _, it := range items {
			if idx, ok := slices.BinarySearchFunc(existingIDs, it.id, bytes.Compare); ok {
				seenExisting[idx] = true
				existingCandidates = append(existingCandidates, it)
			} else {
				insertItems = append(insertItems, it)
			}
		}

		var changedItems []kvDoc
		var skippedCount int64
		if len(existingCandidates) > 0 {
			s.codeGraphMu.RLock()
			if err := ctx.Err(); err != nil {
				s.codeGraphMu.RUnlock()
				return err
			}
			if s.nativeReachGen.Load() != startGen {
				s.codeGraphMu.RUnlock()
				return errReachBuildAborted
			}
			for _, it := range existingCandidates {
				existing, found, gErr := getIntoWithRetryBuf(s.CodeGraphAdj, it.id, diffReadBuf)
				if gErr != nil {
					s.codeGraphMu.RUnlock()
					return fmt.Errorf("read existing native reach record: %w", gErr)
				}
				if !found {
					insertItems = append(insertItems, it)
					continue
				}
				diffReadBuf = existing
				if bytes.Equal(existing, it.doc) {
					skippedCount++
					continue
				}
				changedItems = append(changedItems, it)
			}
			s.codeGraphMu.RUnlock()
		}

		if len(changedItems) == 0 && len(insertItems) == 0 {
			if skippedCount > 0 {
				s.reachFullRebuildRowsSkipped.Add(skippedCount)
			}
			resetBatchBuffers()
			return nil
		}

		var updateItems []collections.UpdateBatchItem
		if len(changedItems) > 0 {
			updateItems = make([]collections.UpdateBatchItem, len(changedItems))
			for i := range changedItems {
				docCopy := changedItems[i].doc
				updateItems[i] = collections.UpdateBatchItem{
					DocumentID: changedItems[i].id,
					Update: func(existing []byte) ([]byte, bool, error) {
						if bytes.Equal(existing, docCopy) {
							return nil, false, nil
						}
						return docCopy, true, nil
					},
				}
			}
		}

		var writtenCount int64
		s.codeGraphMu.Lock()
		if err := ctx.Err(); err != nil {
			s.codeGraphMu.Unlock()
			return err
		}
		if s.nativeReachGen.Load() != startGen {
			s.codeGraphMu.Unlock()
			return errReachBuildAborted
		}
		if len(updateItems) > 0 {
			results, upErr := s.CodeGraphAdj.UpdateBatch(updateItems)
			if upErr != nil {
				s.codeGraphMu.Unlock()
				return fmt.Errorf("update native reach records: %w", upErr)
			}
			for i, res := range results {
				if !res.Matched {
					insertItems = append(insertItems, changedItems[i])
				} else if res.Modified {
					writtenCount++
				} else {
					skippedCount++
				}
			}
		}
		if len(insertItems) > 0 {
			if len(insertItems) > 1 {
				sort.Slice(insertItems, func(i, j int) bool {
					return bytes.Compare(insertItems[i].id, insertItems[j].id) < 0
				})
			}
			ids := make([][]byte, len(insertItems))
			docs := make([][]byte, len(insertItems))
			for i, it := range insertItems {
				ids[i] = it.id
				docs[i] = it.doc
			}
			if insErr := s.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(ids, docs); insErr != nil {
				s.codeGraphMu.Unlock()
				return fmt.Errorf("insert native reach records: %w", insErr)
			}
			writtenCount += int64(len(insertItems))
		}
		s.codeGraphMu.Unlock()

		if skippedCount > 0 {
			s.reachFullRebuildRowsSkipped.Add(skippedCount)
		}
		if writtenCount > 0 {
			s.reachFullRebuildRowsWritten.Add(writtenCount)
		}
		resetBatchBuffers()
		return nil
	}

	// Fast path: load the entire reverse adjacency graph in bounded pages into
	// a strictly bounded pointer-free transient arena (discarded immediately on
	// return). Releasing codeGraphMu between pages and before finalization/BFS
	// keeps writer stalls bounded.
	arena, withinBudget, arenaErr := s.scanCompactReachArena(ctx, reachTransientGraphBudget, startGen)
	if errors.Is(arenaErr, errReachBuildAborted) {
		return NativeReachStats{}, nil
	}
	if arenaErr != nil {
		if errors.Is(arenaErr, context.Canceled) || errors.Is(arenaErr, context.DeadlineExceeded) {
			return stats, arenaErr
		}
		return stats, fmt.Errorf("scan native code graph reverse edges: %w", arenaErr)
	}
	if withinBudget && arena != nil {
		if !arena.finalize(reachTransientGraphBudget) {
			withinBudget = false
			arena = nil
		}
	}
	revIncrementalSafe := false
	var revDigest reachEdgeMultisetDigest
	if withinBudget && arena != nil {
		revIncrementalSafe = !arena.hasBareNameMismatch
		revDigest = arena.revDigest
		buildErr := arena.buildAll(ctx, maxEntriesPerSymbol, func(seedLower string, rec NativeReachRecord, tiers [3][]compactPickedEdge) error {
			stats.SymbolsIndexed++
			stats.EntriesD1 += len(tiers[0])
			stats.EntriesD2 += len(tiers[1])
			stats.EntriesD3 += len(tiers[2])
			if rec.Truncated {
				stats.TruncatedSymbols++
			}
			idOff := len(idSlab)
			idSlab = appendNativeReachID(idSlab, seedLower)
			idLen := len(idSlab) - idOff
			payloadScratch = arena.encodeCompactReachRecord(payloadScratch, rec.Truncated, rec.TruncatedDepth, tiers)
			docOff := len(docSlab)
			docSlab = appendWrappedBSONBinary(docSlab, payloadScratch)
			docLen := len(docSlab) - docOff
			spans = append(spans, kvSpan{idOff: idOff, idLen: idLen, docOff: docOff, docLen: docLen})
			if len(spans) >= reachBuildBatchSize || len(docSlab) >= reachBuildFlushBytes {
				return flushBatch()
			}
			return nil
		})
		arena = nil // release immediately before final flush/marker
		if errors.Is(buildErr, errReachBuildAborted) {
			return NativeReachStats{}, nil
		}
		if buildErr != nil {
			if errors.Is(buildErr, context.Canceled) || errors.Is(buildErr, context.DeadlineExceeded) {
				return stats, buildErr
			}
			return stats, buildErr
		}
		if err := flushBatch(); err != nil {
			if errors.Is(err, errReachBuildAborted) {
				return NativeReachStats{}, nil
			}
			return stats, err
		}
	} else {
		arena = nil
		edgeCache := newReachEdgeCache(reachEdgeCacheMaxBytes, reachEdgeCacheMaxEntries)
		var scratch reachScratch
		defer scratch.clear()
		cursor := []byte{'r', nativeCGSepPrev}
		var pendingSeeds []string
		streamingHasBareNameMismatch := false
		for {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			// Step 2: Discover the next bounded batch of distinct callees in a
			// single sequential zero-copy scan (preloading their hop-1 partitions
			// into the bounded transient LRU cache) and build depth-1/2/3 reach
			// records under RLock. When a batch hits reachBuildFlushBytes mid-way,
			// keep the remaining discovered seeds so the next iteration resumes
			// without re-scanning or re-decoding the same reverse-adjacency records.
			s.codeGraphMu.RLock()
			if s.nativeReachGen.Load() != startGen {
				s.codeGraphMu.RUnlock()
				return NativeReachStats{}, nil
			}
			if len(pendingSeeds) == 0 {
				var dPtr *reachEdgeMultisetDigest
				if !streamingHasBareNameMismatch {
					dPtr = &revDigest
				}
				batchSeeds, nextCursor, batchMismatch, discErr := s.discoverNextCalleeBatchWithDigestLocked(ctx, cursor, reachBuildBatchSize, edgeCache, &scratch, dPtr)
				if discErr != nil {
					s.codeGraphMu.RUnlock()
					if errors.Is(discErr, context.Canceled) || errors.Is(discErr, context.DeadlineExceeded) {
						return stats, discErr
					}
					return stats, fmt.Errorf("scan native code graph reverse edges: %w", discErr)
				}
				if batchMismatch {
					streamingHasBareNameMismatch = true
				}
				if len(batchSeeds) == 0 {
					s.codeGraphMu.RUnlock()
					break
				}
				pendingSeeds = batchSeeds
				cursor = nextCursor
			}

			spans = spans[:0]
			idSlab = idSlab[:0]
			docSlab = docSlab[:0]

			var buildErr error
			consumed := 0
			for i, seedLower := range pendingSeeds {
				if err := ctx.Err(); err != nil {
					buildErr = err
					break
				}
				rec, err := s.computeSeedReachLocked(seedLower, maxEntriesPerSymbol, edgeCache, nil, &scratch)
				if err != nil {
					buildErr = err
					break
				}
				consumed = i + 1
				if len(rec.D1) == 0 && len(rec.D2) == 0 && len(rec.D3) == 0 && !rec.Truncated {
					continue
				}
				stats.SymbolsIndexed++
				stats.EntriesD1 += len(rec.D1)
				stats.EntriesD2 += len(rec.D2)
				stats.EntriesD3 += len(rec.D3)
				if rec.Truncated {
					stats.TruncatedSymbols++
				}

				idOff := len(idSlab)
				idSlab = appendNativeReachID(idSlab, seedLower)
				idLen := len(idSlab) - idOff
				payloadScratch = encodeNativeReachRecord(payloadScratch, rec)
				docOff := len(docSlab)
				docSlab = appendWrappedBSONBinary(docSlab, payloadScratch)
				docLen := len(docSlab) - docOff
				spans = append(spans, kvSpan{idOff: idOff, idLen: idLen, docOff: docOff, docLen: docLen})
				if i+1 < len(pendingSeeds) && len(docSlab) >= reachBuildFlushBytes {
					break
				}
			}
			pendingSeeds = pendingSeeds[consumed:]
			s.codeGraphMu.RUnlock()
			if buildErr != nil {
				return stats, fmt.Errorf("build native reach records: %w", buildErr)
			}

			// Step 3: Flush this bounded batch of reach records to TreeDB.
			if err := flushBatch(); err != nil {
				if errors.Is(err, errReachBuildAborted) {
					return NativeReachStats{}, nil
				}
				return stats, err
			}
		}
		revIncrementalSafe = !streamingHasBareNameMismatch
	}

	// Step 3.5: Delete only truly removed reach records (existing symbols that
	// were not emitted during this rebuild).
	if len(existingIDs) > 0 {
		var staleIDs [][]byte
		for i, id := range existingIDs {
			if !seenExisting[i] {
				staleIDs = append(staleIDs, id)
			}
		}
		const deleteBatchSize = 4096
		for start := 0; start < len(staleIDs); start += deleteBatchSize {
			end := min(start+deleteBatchSize, len(staleIDs))
			s.codeGraphMu.Lock()
			if err := ctx.Err(); err != nil {
				s.codeGraphMu.Unlock()
				return stats, err
			}
			if s.nativeReachGen.Load() != startGen {
				s.codeGraphMu.Unlock()
				return NativeReachStats{}, nil
			}
			_, delErr := s.CodeGraphAdj.DeleteBatch(staleIDs[start:end])
			s.codeGraphMu.Unlock()
			if delErr != nil {
				return stats, fmt.Errorf("delete stale native reach records: %w", delErr)
			}
			s.reachFullRebuildRowsDeleted.Add(int64(end - start))
		}
	}

	incrementalSafe := revIncrementalSafe
	if incrementalSafe {
		fwdSafe, fwdErr := s.verifyStoredForwardKeysIncrementalSafeWithDigest(ctx, startGen, &revDigest)
		if errors.Is(fwdErr, errReachBuildAborted) {
			return NativeReachStats{}, nil
		}
		if fwdErr != nil {
			if errors.Is(fwdErr, context.Canceled) || errors.Is(fwdErr, context.DeadlineExceeded) {
				return stats, fwdErr
			}
			// Fail safe without failing the full rebuild on transient verify error.
			incrementalSafe = false
		} else {
			incrementalSafe = fwdSafe
		}
	}

	// Step 4: Publish readiness marker atomically; abort if edges mutated concurrently
	// or if ctx was canceled while waiting for the write lock.
	s.codeGraphMu.Lock()
	defer s.codeGraphMu.Unlock()
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if s.nativeReachGen.Load() != startGen {
		return NativeReachStats{}, nil
	}
	metaPayload := encodeNativeReachMetaPayload(maxEntriesPerSymbol, incrementalSafe)
	metaDoc := wrapBSONBinary(metaPayload)
	if err := s.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs([][]byte{nativeCGReachMetaDocID}, [][]byte{metaDoc}); err != nil {
		return stats, fmt.Errorf("write native reach readiness marker: %w", err)
	}
	s.resetReachDirtyTrackingLocked()
	return stats, nil
}

// verifyStoredForwardKeysIncrementalSafe scans stored `f\x1f<callerEsc>\x1f...`
// records in bounded pages (releasing codeGraphMu.RLock between pages) and
// verifies that every traversable (non-file, non-test) forward edge is stored
// under the exact bare lowercase key that incremental forward traversal will
// query. Stops immediately on the first mismatch.
func (s *Store) verifyStoredForwardKeysIncrementalSafe(ctx context.Context, startGen uint64) (bool, error) {
	return s.verifyStoredForwardKeysIncrementalSafeWithDigest(ctx, startGen, nil)
}

func (s *Store) verifyStoredForwardKeysIncrementalSafeWithDigest(ctx context.Context, startGen uint64, expectedRevDigest *reachEdgeMultisetDigest) (bool, error) {
	const pageLimit = 4096
	fwdPrefix := []byte{'f', nativeCGSep}
	cursor := []byte{'f', nativeCGSepPrev}
	var fwdDigest reachEdgeMultisetDigest
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		s.codeGraphMu.RLock()
		if s.nativeReachGen.Load() != startGen {
			s.codeGraphMu.RUnlock()
			return false, errReachBuildAborted
		}
		var (
			mismatch   bool
			ctxErr     error
			count      int
			lastID     []byte
			doneRange  bool
			pageDigest reachEdgeMultisetDigest
		)
		for attempt := 0; attempt < maxNativeReadRetryAttempts; attempt++ {
			mismatch = false
			ctxErr = nil
			count = 0
			lastID = nil
			doneRange = false
			pageDigest = reachEdgeMultisetDigest{}
			yielded := false
			_, scanErr := s.CodeGraphAdj.ScanBorrowedDocumentsAfterFunc(cursor, pageLimit, func(rec collections.BorrowedDocumentRecord) (bool, error) {
				if !bytes.HasPrefix(rec.ID, fwdPrefix) {
					doneRange = true
					return false, nil
				}
				yielded = true
				count++
				if count&63 == 0 {
					if cErr := ctx.Err(); cErr != nil {
						ctxErr = cErr
						return false, nil
					}
				}
				lastID = append(lastID[:0], rec.ID...)
				rest := rec.ID[len(fwdPrefix):]
				sepIdx := bytes.IndexByte(rest, nativeCGSep)
				if sepIdx <= 0 {
					mismatch = true
					return false, nil
				}
				fwdKeyEsc := rest[:sepIdx]
				parentEsc := rest[sepIdx+1:]
				if !isCanonicalKeyTokenBytes(fwdKeyEsc) || !isCanonicalKeyTokenBytes(parentEsc) {
					mismatch = true
					return false, nil
				}
				fwdKey := unescapeKeyToken(string(fwdKeyEsc))
				payload, uErr := unwrapBSONBinary(rec.Document)
				if uErr != nil {
					mismatch = true
					return false, nil
				}
				_, decErr := decodeNativeEdgeGroup(payload, "", func(e NativeCodeGraphEdge) bool {
					if e.CallerKind == "file" || e.IsTest {
						return true
					}
					eff := e.CallerQualifiedName
					if eff == "" {
						eff = e.CallerName
					}
					if !equalToLowerString(nativeBareSymbolName(eff), fwdKey) {
						mismatch = true
						return false
					}
					if expectedRevDigest != nil {
						pageDigest.add(fwdKey, parentEsc, nativeBareSymbolName(e.CalleeName))
					}
					return true
				})
				if decErr != nil {
					mismatch = true
					return false, nil
				}
				return !mismatch, nil
			})
			if scanErr != nil && !yielded && isTransientNativeScanErr(scanErr) && attempt+1 < maxNativeReadRetryAttempts {
				time.Sleep(nativeReadRetryBackoff(attempt))
				continue
			}
			if scanErr != nil {
				s.codeGraphMu.RUnlock()
				return false, scanErr
			}
			break
		}
		s.codeGraphMu.RUnlock()
		if ctxErr != nil {
			return false, ctxErr
		}
		if mismatch {
			return false, nil
		}
		if expectedRevDigest != nil {
			fwdDigest.merge(pageDigest)
		}
		if doneRange || count < pageLimit || len(lastID) == 0 {
			if expectedRevDigest != nil && fwdDigest != *expectedRevDigest {
				return false, nil
			}
			return true, nil
		}
		cursor = lastID
	}
}

// tryIncrementalCodeGraphReachUpdate updates only the 2-hop forward cone of
// dirtySeeds in place when the cone stays within reachIncrementalMaxAffected.
//
// Soundness: any depth-1/2/3 incoming path ending at symbol S that contains a
// modified, added, or removed edge has a rightmost touched edge (u -> v) whose
// callee v is in dirtySeeds; all remaining 0..2 edges from v to S are unchanged
// and therefore present in the current forward adjacency table `f\x1f`.
//
// Returns done=false (with err=nil) when the affected cone exceeds the budget
// so the caller seamlessly falls back to a full rebuild.
func (s *Store) tryIncrementalCodeGraphReachUpdate(ctx context.Context, startGen uint64, dirtySeeds []string, maxEntriesPerSymbol int) (NativeReachStats, bool, string, error) {
	var stats NativeReachStats
	stats.Incremental = true
	if ctx == nil {
		ctx = context.Background()
	}

	type kvDoc struct {
		id  []byte
		doc []byte
	}

	rlocked := false
	lockR := func() {
		if !rlocked {
			s.codeGraphMu.RLock()
			rlocked = true
		}
	}
	unlockR := func() {
		if rlocked {
			rlocked = false
			s.codeGraphMu.RUnlock()
		}
	}
	mutated := false
	published := false
	defer func() {
		unlockR()
		if mutated && !published {
			// If an error, cancel, or fallback aborted after flushing a partial
			// batch, reset dirty tracking only while startGen is still current
			// so a concurrent writer's dirty set is never clobbered.
			s.codeGraphMu.Lock()
			if s.nativeReachGen.Load() == startGen {
				s.resetReachDirtyTrackingLocked()
			}
			s.codeGraphMu.Unlock()
		}
	}()

	lockR()
	if err := ctx.Err(); err != nil {
		return stats, false, "", err
	}
	if s.nativeReachGen.Load() != startGen {
		return NativeReachStats{}, true, "", nil
	}

	yieldItems := reachIncrementalRLockYieldItems
	if yieldItems <= 0 {
		yieldItems = 64
	}
	yieldEdges := reachIncrementalRLockYieldEdges
	if yieldEdges <= 0 {
		yieldEdges = 16384
	}
	var budget *reachScanBudget
	yieldRLock := func() (aborted bool, err error) {
		if budget != nil {
			budget.sinceYield = 0
		}
		unlockR()
		if hookPtr := reachIncrementalRLockYieldHook.Load(); hookPtr != nil && *hookPtr != nil {
			(*hookPtr)()
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		lockR()
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if s.nativeReachGen.Load() != startGen {
			unlockR()
			return true, nil
		}
		return false, nil
	}

	affected := make(map[string]struct{}, len(dirtySeeds)*4)
	frontier := make([]string, 0, len(dirtySeeds))
	for _, sym := range dirtySeeds {
		if sym == "" {
			continue
		}
		if _, dup := affected[sym]; !dup {
			affected[sym] = struct{}{}
			frontier = append(frontier, sym)
		}
	}
	if len(affected) > reachIncrementalMaxAffected {
		return NativeReachStats{}, false, "cone_overflow", nil
	}

	view := &NativeGraphView{col: s.CodeGraphAdj}
	budget = &reachScanBudget{
		ctx:        ctx,
		max:        reachIncrementalMaxScannedEdges,
		yieldEvery: yieldEdges,
		yieldFn:    yieldRLock,
	}
	overflowed := false
	fwdItems := 0
	for hop := 0; hop < 2 && len(frontier) > 0 && !overflowed && !budget.stopped(); hop++ {
		nextFrontier := make([]string, 0, len(frontier)*2)
		for _, caller := range frontier {
			if fwdItems > 0 && (fwdItems%yieldItems == 0 || budget.shouldYield()) {
				aborted, yErr := yieldRLock()
				if yErr != nil {
					return stats, false, "", yErr
				}
				if aborted {
					return NativeReachStats{}, true, "", nil
				}
			}
			fwdItems++
			if err := ctx.Err(); err != nil {
				return stats, false, "", err
			}
			err := view.scanCalleesWithBudget(caller, nil, budget, func(e NativeCodeGraphEdge) bool {
				if !budget.charge() {
					return false
				}
				// Both reach builders treat test and file-scope callers as
				// terminal (never expanded past hop 1), so incoming paths never
				// traverse forward through a test or file-scope edge.
				if e.IsTest || e.CallerKind == "file" {
					return true
				}
				addTarget := func(target string) bool {
					if target == "" {
						return true
					}
					if _, dup := affected[target]; dup {
						return true
					}
					affected[target] = struct{}{}
					if len(affected) > reachIncrementalMaxAffected {
						overflowed = true
						return false
					}
					nextFrontier = append(nextFrontier, target)
					return true
				}
				cLower := strings.ToLower(e.CalleeName)
				if !addTarget(cLower) {
					return false
				}
				cBare := strings.ToLower(nativeBareSymbolName(e.CalleeName))
				if cBare != cLower && !addTarget(cBare) {
					return false
				}
				if e.CalleeQualifiedName != "" {
					qBare := strings.ToLower(nativeBareSymbolName(e.CalleeQualifiedName))
					if qBare != cLower && qBare != cBare && !addTarget(qBare) {
						return false
					}
				}
				return true
			})
			if budget.ctxErr != nil {
				return stats, false, "", budget.ctxErr
			}
			if budget.aborted {
				return NativeReachStats{}, true, "", nil
			}
			if err != nil {
				return stats, false, "", fmt.Errorf("incremental reach forward scan: %w", err)
			}
			if overflowed || budget.overflow {
				break
			}
		}
		frontier = nextFrontier
	}
	if overflowed {
		return NativeReachStats{}, false, "cone_overflow", nil
	}
	if budget.overflow {
		return NativeReachStats{}, false, "scan_budget_fwd", nil
	}
	if budget.shouldYield() {
		aborted, yErr := yieldRLock()
		if yErr != nil {
			return stats, false, "", yErr
		}
		if aborted {
			return NativeReachStats{}, true, "", nil
		}
	}

	affectedList := make([]string, 0, len(affected))
	for sym := range affected {
		affectedList = append(affectedList, sym)
	}
	sort.Strings(affectedList)

	edgeCache := newReachEdgeCache(reachEdgeCacheMaxBytes, reachEdgeCacheMaxEntries)
	var scratch reachScratch
	defer scratch.clear()
	var (
		upserts           []kvDoc
		deleteIDs         [][]byte
		payloadScratch    []byte
		docScratch        []byte
		diffReadBuf       []byte
		totalChangedBytes int
		batchStagedBytes  int
		batchIndex        int
	)
	maxStagedBytes := reachIncrementalMaxStagedBytes
	flushThreshold := reachIncrementalFlushBytes

	flushBatch := func(publishMeta bool) (bool, error) {
		if !publishMeta && len(deleteIDs) == 0 && len(upserts) == 0 {
			return false, nil
		}
		unlockR()
		if hookPtr := reachIncrementalFlushHook.Load(); hookPtr != nil && *hookPtr != nil {
			(*hookPtr)(batchIndex, batchStagedBytes, publishMeta)
		}
		batchIndex++

		if len(deleteIDs) > 1 {
			sort.Slice(deleteIDs, func(i, j int) bool {
				return bytes.Compare(deleteIDs[i], deleteIDs[j]) < 0
			})
		}
		if len(upserts) > 1 {
			sort.Slice(upserts, func(i, j int) bool {
				return bytes.Compare(upserts[i].id, upserts[j].id) < 0
			})
		}

		s.codeGraphMu.Lock()
		defer s.codeGraphMu.Unlock()
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if s.nativeReachGen.Load() != startGen {
			return true, nil
		}

		if len(deleteIDs) > 0 {
			mutated = true
			if _, err := s.CodeGraphAdj.DeleteBatch(deleteIDs); err != nil {
				return false, fmt.Errorf("incremental delete native reach records: %w", err)
			}
			clear(deleteIDs)
			deleteIDs = deleteIDs[:0]
		}
		if len(upserts) > 0 {
			mutated = true
			updateItems := make([]collections.UpdateBatchItem, len(upserts))
			for i := range upserts {
				docCopy := upserts[i].doc
				updateItems[i] = collections.UpdateBatchItem{
					DocumentID: upserts[i].id,
					Update: func(existing []byte) ([]byte, bool, error) {
						if bytes.Equal(existing, docCopy) {
							return nil, false, nil
						}
						return docCopy, true, nil
					},
				}
			}
			results, err := s.CodeGraphAdj.UpdateBatch(updateItems)
			if err != nil {
				return false, fmt.Errorf("incremental update native reach records: %w", err)
			}
			var insertIDs, insertDocs [][]byte
			for i, res := range results {
				if !res.Matched {
					insertIDs = append(insertIDs, upserts[i].id)
					insertDocs = append(insertDocs, upserts[i].doc)
				}
			}
			if len(insertIDs) > 0 {
				if err := s.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(insertIDs, insertDocs); err != nil {
					return false, fmt.Errorf("incremental insert native reach records: %w", err)
				}
			}
			clear(upserts)
			upserts = upserts[:0]
		}
		batchStagedBytes = 0

		if publishMeta {
			metaPayload := encodeNativeReachMetaPayload(maxEntriesPerSymbol, true)
			metaDoc := wrapBSONBinary(metaPayload)
			if err := s.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs([][]byte{nativeCGReachMetaDocID}, [][]byte{metaDoc}); err != nil {
				return false, fmt.Errorf("write native reach readiness marker: %w", err)
			}
			published = true
			s.resetReachDirtyTrackingLocked()
		}
		return false, nil
	}

	flushIntermediate := func() (bool, error) {
		aborted, fErr := flushBatch(false)
		if fErr != nil || aborted {
			return aborted, fErr
		}
		if budget != nil {
			budget.sinceYield = 0
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		lockR()
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if s.nativeReachGen.Load() != startGen {
			return true, nil
		}
		return false, nil
	}

	for i, seedLower := range affectedList {
		if i > 0 && (i%yieldItems == 0 || budget.shouldYield()) {
			aborted, yErr := yieldRLock()
			if yErr != nil {
				return stats, false, "", yErr
			}
			if aborted {
				return NativeReachStats{}, true, "", nil
			}
		}
		if err := ctx.Err(); err != nil {
			return stats, false, "", err
		}
		rec, err := s.computeSeedReachLocked(seedLower, maxEntriesPerSymbol, edgeCache, budget, &scratch)
		if budget.ctxErr != nil {
			return stats, false, "", budget.ctxErr
		}
		if budget.aborted {
			return NativeReachStats{}, true, "", nil
		}
		if budget.overflow {
			return NativeReachStats{}, false, "scan_budget_rev", nil
		}
		if err != nil {
			return stats, false, "", fmt.Errorf("incremental build native reach record %q: %w", seedLower, err)
		}
		id := encodeNativeReachID(seedLower)
		if len(rec.D1) == 0 && len(rec.D2) == 0 && len(rec.D3) == 0 && !rec.Truncated {
			existing, found, gErr := getIntoWithRetryBuf(s.CodeGraphAdj, id, diffReadBuf)
			if gErr != nil {
				return stats, false, "", fmt.Errorf("incremental read existing reach record %q: %w", seedLower, gErr)
			}
			if !found {
				continue
			}
			diffReadBuf = existing
			changedBytes := len(id)
			totalChangedBytes += changedBytes
			if maxStagedBytes > 0 && totalChangedBytes > maxStagedBytes {
				return NativeReachStats{}, false, "staged_bytes", nil
			}
			if flushThreshold > 0 && batchStagedBytes > 0 && batchStagedBytes+changedBytes > flushThreshold {
				aborted, fErr := flushIntermediate()
				if fErr != nil {
					return stats, false, "", fErr
				}
				if aborted {
					return NativeReachStats{}, true, "", nil
				}
			}
			batchStagedBytes += changedBytes
			deleteIDs = append(deleteIDs, id)
		} else {
			stats.SymbolsIndexed++
			stats.EntriesD1 += len(rec.D1)
			stats.EntriesD2 += len(rec.D2)
			stats.EntriesD3 += len(rec.D3)
			if rec.Truncated {
				stats.TruncatedSymbols++
			}
			payloadScratch = encodeNativeReachRecord(payloadScratch, rec)
			docScratch = appendWrappedBSONBinary(docScratch[:0], payloadScratch)
			existing, found, gErr := getIntoWithRetryBuf(s.CodeGraphAdj, id, diffReadBuf)
			if gErr != nil {
				return stats, false, "", fmt.Errorf("incremental read existing reach record %q: %w", seedLower, gErr)
			}
			if found {
				diffReadBuf = existing
				if bytes.Equal(existing, docScratch) {
					continue
				}
			}
			changedBytes := len(id) + len(docScratch)
			totalChangedBytes += changedBytes
			if maxStagedBytes > 0 && totalChangedBytes > maxStagedBytes {
				return NativeReachStats{}, false, "staged_bytes", nil
			}
			if flushThreshold > 0 && batchStagedBytes > 0 && batchStagedBytes+changedBytes > flushThreshold {
				aborted, fErr := flushIntermediate()
				if fErr != nil {
					return stats, false, "", fErr
				}
				if aborted {
					return NativeReachStats{}, true, "", nil
				}
			}
			batchStagedBytes += changedBytes
			doc := make([]byte, len(docScratch))
			copy(doc, docScratch)
			upserts = append(upserts, kvDoc{id: id, doc: doc})
		}

		if flushThreshold > 0 && batchStagedBytes >= flushThreshold && i+1 < len(affectedList) {
			aborted, fErr := flushIntermediate()
			if fErr != nil {
				return stats, false, "", fErr
			}
			if aborted {
				return NativeReachStats{}, true, "", nil
			}
		}
	}

	aborted, fErr := flushBatch(true)
	if fErr != nil {
		return stats, false, "", fErr
	}
	if aborted {
		return NativeReachStats{}, true, "", nil
	}
	return stats, true, "", nil
}

var errReachBuildAborted = errors.New("native reach build aborted by concurrent edge mutation")

type reachStrSpan struct {
	off uint32
	len uint32
}

type compactReachStrPool struct {
	buf          []byte
	spans        []reachStrSpan
	lowerID      []uint32
	isASCII      []bool
	byStr        map[string]uint32
	keyBytes     int64
	lowerScratch []byte
}

func newCompactReachStrPool(initStrings int) *compactReachStrPool {
	p := &compactReachStrPool{
		buf:     make([]byte, 0, initStrings*12),
		spans:   make([]reachStrSpan, 1, initStrings+1),
		lowerID: make([]uint32, 1, initStrings+1),
		isASCII: make([]bool, 1, initStrings+1),
		byStr:   make(map[string]uint32, initStrings),
	}
	p.isASCII[0] = true
	return p
}

func isAllASCIIBytes(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

func (p *compactReachStrPool) internBytes(b []byte, withLower bool) uint32 {
	if len(b) == 0 {
		return 0
	}
	if id, ok := p.byStr[string(b)]; ok {
		if withLower && p.lowerID[id] == 0 {
			p.lowerID[id] = p.computeLowerID(id, b)
		}
		return id
	}
	off := uint32(len(p.buf))
	p.buf = append(p.buf, b...)
	id := uint32(len(p.spans))
	p.spans = append(p.spans, reachStrSpan{off: off, len: uint32(len(b))})
	p.lowerID = append(p.lowerID, 0)
	ascii := isAllASCIIBytes(b)
	p.isASCII = append(p.isASCII, ascii)
	s := string(p.buf[off : off+uint32(len(b))])
	p.byStr[s] = id
	p.keyBytes += int64(len(s))
	if withLower {
		p.lowerID[id] = p.computeLowerID(id, b)
	}
	return id
}

func (p *compactReachStrPool) computeLowerID(id uint32, b []byte) uint32 {
	if p.isASCII[id] {
		hasUpper := false
		for _, c := range b {
			if c >= 'A' && c <= 'Z' {
				hasUpper = true
				break
			}
		}
		if !hasUpper {
			return id
		}
		p.lowerScratch = append(p.lowerScratch[:0], b...)
		for i, c := range p.lowerScratch {
			if c >= 'A' && c <= 'Z' {
				p.lowerScratch[i] = c + ('a' - 'A')
			}
		}
		low := p.internBytes(p.lowerScratch, false)
		p.lowerID[low] = low
		return low
	}
	lowBytes := []byte(strings.ToLower(string(b)))
	low := p.internBytes(lowBytes, false)
	p.lowerID[low] = low
	return low
}

func (p *compactReachStrPool) bytes(id uint32) []byte {
	if id == 0 {
		return nil
	}
	sp := p.spans[id]
	return p.buf[sp.off : sp.off+sp.len]
}

func (p *compactReachStrPool) str(id uint32) string {
	if id == 0 {
		return ""
	}
	sp := p.spans[id]
	return string(p.buf[sp.off : sp.off+sp.len])
}

func (p *compactReachStrPool) dropMaps() {
	p.byStr = nil
	p.keyBytes = 0
	p.lowerScratch = nil
}

func projectedSliceGrowth(curLen, curCap, elemSize, add int) int64 {
	need := curLen + add
	if need <= curCap {
		return 0
	}
	nextCap := curCap * 2
	if nextCap < need {
		nextCap = need
	}
	// Charge the full replacement allocation because the old and new backing
	// arrays coexist while append copies elements.
	return int64(nextCap) * int64(elemSize)
}

type strPoolPending struct {
	b         []byte
	withLower bool
}

// projectedCombinedGrowth computes the worst-case allocation growth of
// inserting all pending fields into this shared pool before mutating it,
// including copied map key bytes and distinct lowercase variants.
func (p *compactReachStrPool) projectedCombinedGrowth(fields ...strPoolPending) int64 {
	var addBytes int
	var addEntries int
	var addKeyBytes int64
	for i, f := range fields {
		if len(f.b) == 0 {
			continue
		}
		dup := false
		for j := 0; j < i; j++ {
			if bytes.Equal(fields[j].b, f.b) {
				dup = true
				break
			}
		}
		if id, ok := p.byStr[string(f.b)]; ok {
			if f.withLower && p.lowerID[id] == 0 {
				lowMax := len(f.b) * 2
				addBytes += lowMax
				addKeyBytes += int64(lowMax)
				addEntries++
			}
			continue
		}
		if !dup {
			addBytes += len(f.b)
			addKeyBytes += int64(len(f.b))
			addEntries++
		}
		if f.withLower {
			lowMax := len(f.b) * 2
			addBytes += lowMax
			addKeyBytes += int64(lowMax)
			addEntries++
		}
	}
	if addBytes == 0 && addEntries == 0 {
		return 0
	}
	return projectedSliceGrowth(len(p.buf), cap(p.buf), 1, addBytes) +
		projectedSliceGrowth(len(p.spans), cap(p.spans), 8, addEntries) +
		projectedSliceGrowth(len(p.lowerID), cap(p.lowerID), 4, addEntries) +
		projectedSliceGrowth(len(p.isASCII), cap(p.isASCII), 1, addEntries) +
		addKeyBytes + int64(addEntries)*48
}

func (p *compactReachStrPool) projectedGrowth(b []byte, withLower bool) int64 {
	return p.projectedCombinedGrowth(strPoolPending{b: b, withLower: withLower})
}

func (p *compactReachStrPool) approxBytes() int64 {
	return int64(cap(p.buf)) +
		int64(cap(p.spans))*8 +
		int64(cap(p.lowerID))*4 +
		int64(cap(p.isASCII)) +
		p.keyBytes +
		int64(len(p.byStr))*48
}

type compactReachSnipPool struct {
	buf      []byte
	spans    []reachStrSpan
	byStr    map[string]uint32
	keyBytes int64
}

func newCompactReachSnipPool(initSnips int) *compactReachSnipPool {
	return &compactReachSnipPool{
		buf:   make([]byte, 0, initSnips*32),
		spans: make([]reachStrSpan, 1, initSnips+1),
		byStr: make(map[string]uint32, initSnips),
	}
}

func (p *compactReachSnipPool) internBytes(b []byte) uint32 {
	if len(b) == 0 {
		return 0
	}
	if id, ok := p.byStr[string(b)]; ok {
		return id
	}
	off := uint32(len(p.buf))
	p.buf = append(p.buf, b...)
	id := uint32(len(p.spans))
	p.spans = append(p.spans, reachStrSpan{off: off, len: uint32(len(b))})
	s := string(p.buf[off : off+uint32(len(b))])
	p.byStr[s] = id
	p.keyBytes += int64(len(s))
	return id
}

func (p *compactReachSnipPool) bytes(id uint32) []byte {
	if id == 0 {
		return nil
	}
	sp := p.spans[id]
	return p.buf[sp.off : sp.off+sp.len]
}

func (p *compactReachSnipPool) dropMaps() {
	p.byStr = nil
	p.keyBytes = 0
}

func (p *compactReachSnipPool) projectedGrowth(b []byte) int64 {
	if len(b) == 0 {
		return 0
	}
	if _, ok := p.byStr[string(b)]; ok {
		return 0
	}
	return projectedSliceGrowth(len(p.buf), cap(p.buf), 1, len(b)) +
		projectedSliceGrowth(len(p.spans), cap(p.spans), 8, 1) +
		int64(len(b)) + 48
}

func (p *compactReachSnipPool) approxBytes() int64 {
	return int64(cap(p.buf)) +
		int64(cap(p.spans))*8 +
		p.keyBytes +
		int64(len(p.byStr))*48
}

// compactReachEdge is a 40-byte pointer-free edge record stored in a single
// contiguous transient slice during RebuildCodeGraphReachIndex.
type compactReachEdge struct {
	callerNameID    uint32
	callerQualID    uint32
	calleeNameID    uint32
	calleeQualID    uint32
	pathID          uint32 // remapped to lexicographic path rank after scan
	callerStartLine int32
	callerEndLine   int32
	line            int32
	snipID          uint32
	langID          uint16
	kindID          uint16
}

type compactReachCallee struct {
	calleeStrID uint32
	p0Start     uint32
	p0End       uint32
	p1Start     uint32
	p1End       uint32
	p0FirstQual uint32
	p1FirstQual uint32
	p0MultiQual bool
	p1MultiQual bool
}

type compactPickedEdge struct {
	edgeIdx uint32
	isTest  bool
}

type compactReachArena struct {
	strPool             *compactReachStrPool
	pathPool            *compactReachStrPool
	smallPool           *compactReachStrPool // langs and caller kinds
	snipPool            *compactReachSnipPool
	edges               []compactReachEdge
	callees             []compactReachCallee
	pathByRank          []string
	calleeByLowerID     map[uint32]uint32
	hasBareNameMismatch bool
	revDigest           reachEdgeMultisetDigest
}

func (a *compactReachArena) approxBytes() int64 {
	return a.strPool.approxBytes() +
		a.pathPool.approxBytes() +
		a.smallPool.approxBytes() +
		a.snipPool.approxBytes() +
		int64(cap(a.edges))*40 +
		int64(cap(a.callees))*32
}

func (a *compactReachArena) eqLowerIDs(idA, idB uint32) bool {
	if idA == idB {
		return true
	}
	if a.strPool.isASCII[idA] && a.strPool.isASCII[idB] {
		return a.strPool.lowerID[idA] == a.strPool.lowerID[idB]
	}
	return strings.EqualFold(a.strPool.str(idA), a.strPool.str(idB))
}

func (a *compactReachArena) appendEncodedGroup(raw []byte, isTest byte, parentEsc []byte, curCallee *compactReachCallee, budget int64) bool {
	if len(raw) < 2 || raw[0] != nativeCGVersion {
		a.hasBareNameMismatch = true
		return true
	}
	if (raw[1]&nativeCGFlagIsTest != 0) != (isTest == '1') {
		a.hasBareNameMismatch = true
	}
	pos := 2
	langB, pos, err := readUvarintBytes(raw, pos)
	if err != nil {
		a.hasBareNameMismatch = true
		return true
	}
	pathB, pos, err := readUvarintBytes(raw, pos)
	if err != nil {
		a.hasBareNameMismatch = true
		return true
	}
	_, pos, err = readUvarintBytes(raw, pos) // topDir unused in reach records
	if err != nil {
		a.hasBareNameMismatch = true
		return true
	}
	count, read := binary.Uvarint(raw[pos:])
	if read <= 0 {
		a.hasBareNameMismatch = true
		return true
	}
	pos += read

	if a.approxBytes()+a.smallPool.projectedGrowth(langB, false)+a.pathPool.projectedGrowth(pathB, false) > budget {
		return false
	}
	langID32 := a.smallPool.internBytes(langB, false)
	if langID32 > math.MaxUint16 {
		return false
	}
	langID := uint16(langID32)
	pathID := a.pathPool.internBytes(pathB, false)

	for i := uint64(0); i < count; i++ {
		if len(raw)-pos < 12 {
			a.hasBareNameMismatch = true
			return true
		}
		cStart := int32(binary.LittleEndian.Uint32(raw[pos : pos+4]))
		cEnd := int32(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))
		line := int32(binary.LittleEndian.Uint32(raw[pos+8 : pos+12]))
		pos += 12
		cnB, p, err := readUvarintBytes(raw, pos)
		if err != nil {
			a.hasBareNameMismatch = true
			return true
		}
		cqB, p, err := readUvarintBytes(raw, p)
		if err != nil {
			a.hasBareNameMismatch = true
			return true
		}
		ckB, p, err := readUvarintBytes(raw, p)
		if err != nil {
			a.hasBareNameMismatch = true
			return true
		}
		enB, p, err := readUvarintBytes(raw, p)
		if err != nil {
			a.hasBareNameMismatch = true
			return true
		}
		eqB, p, err := readUvarintBytes(raw, p)
		if err != nil {
			a.hasBareNameMismatch = true
			return true
		}
		snB, p, err := readUvarintBytes(raw, p)
		if err != nil {
			a.hasBareNameMismatch = true
			return true
		}
		pos = p

		if !a.hasBareNameMismatch {
			if nativeRevEdgeHasBareNameMismatch(
				a.strPool.str(curCallee.calleeStrID),
				isTest == '1',
				transientBytesString(ckB),
				transientBytesString(cnB),
				transientBytesString(cqB),
				transientBytesString(enB),
			) {
				a.hasBareNameMismatch = true
			} else if isTest == '0' && transientBytesString(ckB) != "file" {
				a.revDigest.add(transientBytesString(cnB), parentEsc, a.strPool.str(curCallee.calleeStrID))
			}
		}

		// Enforce the transient budget BEFORE growing any pool or edge slice,
		// projecting combined growth across all fields that share strPool.
		projected := a.smallPool.projectedGrowth(ckB, false) +
			a.strPool.projectedCombinedGrowth(
				strPoolPending{b: cnB, withLower: true},
				strPoolPending{b: cqB, withLower: true},
				strPoolPending{b: enB, withLower: len(eqB) == 0},
				strPoolPending{b: eqB, withLower: true},
			) +
			a.snipPool.projectedGrowth(snB) +
			projectedSliceGrowth(len(a.edges), cap(a.edges), 40, 1)
		if a.approxBytes()+projected > budget {
			return false
		}

		kindID32 := a.smallPool.internBytes(ckB, false)
		if kindID32 > math.MaxUint16 {
			return false
		}
		cnID := a.strPool.internBytes(cnB, true)
		cqID := cnID
		if len(cqB) > 0 {
			cqID = a.strPool.internBytes(cqB, true)
		}
		enID := a.strPool.internBytes(enB, len(eqB) == 0)
		eqID := enID
		if len(eqB) > 0 {
			eqID = a.strPool.internBytes(eqB, true)
		}
		snipID := a.snipPool.internBytes(snB)

		// Match exact-match ranking's fold-equivalence rule (not raw lowerID)
		// so non-ASCII pairs like "pkg.İ" vs "pkg.i" that share a ToLower ID
		// still run exact-before-bare ordering.
		if isTest == '0' {
			if curCallee.p0Start == curCallee.p0End {
				curCallee.p0FirstQual = eqID
			} else if !curCallee.p0MultiQual && !a.eqLowerIDs(eqID, curCallee.p0FirstQual) {
				curCallee.p0MultiQual = true
			}
		} else {
			if curCallee.p1Start == curCallee.p1End {
				curCallee.p1FirstQual = eqID
			} else if !curCallee.p1MultiQual && !a.eqLowerIDs(eqID, curCallee.p1FirstQual) {
				curCallee.p1MultiQual = true
			}
		}
		if len(a.edges) >= math.MaxUint32 {
			return false
		}
		a.edges = append(a.edges, compactReachEdge{
			callerNameID:    cnID,
			callerQualID:    cqID,
			calleeNameID:    enID,
			calleeQualID:    eqID,
			pathID:          pathID,
			callerStartLine: cStart,
			callerEndLine:   cEnd,
			line:            line,
			snipID:          snipID,
			langID:          langID,
			kindID:          uint16(kindID32),
		})
		if isTest == '0' {
			curCallee.p0End = uint32(len(a.edges))
		} else {
			curCallee.p1End = uint32(len(a.edges))
		}
	}
	return true
}

func (s *Store) scanCompactReachArena(ctx context.Context, budget int64, startGen uint64) (*compactReachArena, bool, error) {
	if budget <= 0 {
		return nil, false, nil
	}
	const arenaScanPageSize = 4096
	revPrefix := []byte{'r', nativeCGSep}
	cursor := []byte{'r', nativeCGSepPrev}

	initStr := min(16384, max(16, int(budget/(1<<10))))
	initPath := min(2048, max(8, int(budget/(8<<10))))
	initSmall := min(64, max(8, int(budget/(64<<10))))
	initSnip := min(16384, max(16, int(budget/(2<<10))))
	initEdges := min(16384, max(16, int(budget/(2<<10))))
	initCallees := min(4096, max(16, int(budget/(8<<10))))

	a := &compactReachArena{
		strPool:   newCompactReachStrPool(initStr),
		pathPool:  newCompactReachStrPool(initPath),
		smallPool: newCompactReachStrPool(initSmall),
		snipPool:  newCompactReachSnipPool(initSnip),
		edges:     make([]compactReachEdge, 0, initEdges),
		callees:   make([]compactReachCallee, 0, initCallees),
	}
	if a.approxBytes() > budget {
		return nil, false, nil
	}

	var (
		lastCalleeEsc []byte
		hasLastCallee bool
		curCalleeIdx  = -1
		lastID        []byte
	)

	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		var (
			pageDocs     int
			hitPrefixEnd bool
			overBudget   bool
			ctxErr       error
			scanErr      error
		)
		for attempt := 0; attempt < maxNativeReadRetryAttempts; attempt++ {
			pageDocs = 0
			hitPrefixEnd = false
			overBudget = false
			ctxErr = nil
			yielded := false
			s.codeGraphMu.RLock()
			if s.nativeReachGen.Load() != startGen {
				s.codeGraphMu.RUnlock()
				return nil, false, errReachBuildAborted
			}
			_, scanErr = s.CodeGraphAdj.ScanBorrowedDocumentsAfterFunc(cursor, arenaScanPageSize, func(rec collections.BorrowedDocumentRecord) (bool, error) {
				if !bytes.HasPrefix(rec.ID, revPrefix) {
					hitPrefixEnd = true
					return false, nil
				}
				yielded = true
				pageDocs++
				lastID = append(lastID[:0], rec.ID...)
				if pageDocs&511 == 0 {
					if err := ctx.Err(); err != nil {
						ctxErr = err
						return false, err
					}
				}
				rest := rec.ID[len(revPrefix):]
				sepIdx := bytes.IndexByte(rest, nativeCGSep)
				if sepIdx <= 0 {
					a.hasBareNameMismatch = true
					return true, nil
				}
				calleeEsc := rest[:sepIdx]
				afterCallee := rest[sepIdx+1:]
				if len(afterCallee) < 2 || (afterCallee[0] != '0' && afterCallee[0] != '1') || afterCallee[1] != nativeCGSep {
					a.hasBareNameMismatch = true
					return true, nil
				}
				testByte := afterCallee[0]
				parentEsc := afterCallee[2:]
				if !isCanonicalKeyTokenBytes(calleeEsc) {
					a.hasBareNameMismatch = true
					return true, nil
				}
				if !isCanonicalKeyTokenBytes(parentEsc) {
					a.hasBareNameMismatch = true
				}

				if !hasLastCallee || !bytes.Equal(lastCalleeEsc, calleeEsc) {
					lastCalleeEsc = append(lastCalleeEsc[:0], calleeEsc...)
					hasLastCallee = true
					calleeLower := unescapeKeyToken(string(calleeEsc))
					calleeBytes := []byte(calleeLower)
					if a.approxBytes()+a.strPool.projectedGrowth(calleeBytes, true)+projectedSliceGrowth(len(a.callees), cap(a.callees), 32, 1) > budget {
						overBudget = true
						return false, nil
					}
					cID := a.strPool.internBytes(calleeBytes, true)
					pos := uint32(len(a.edges))
					a.callees = append(a.callees, compactReachCallee{
						calleeStrID: cID,
						p0Start:     pos,
						p0End:       pos,
						p1Start:     pos,
						p1End:       pos,
					})
					curCalleeIdx = len(a.callees) - 1
				}
				cur := &a.callees[curCalleeIdx]
				if testByte == '0' {
					if cur.p0Start == cur.p0End {
						pos := uint32(len(a.edges))
						cur.p0Start = pos
						cur.p0End = pos
					}
				} else {
					if cur.p1Start == cur.p1End {
						pos := uint32(len(a.edges))
						cur.p1Start = pos
						cur.p1End = pos
					}
				}

				payload, uErr := unwrapBSONBinary(rec.Document)
				if uErr != nil {
					a.hasBareNameMismatch = true
					return true, nil
				}
				if !a.appendEncodedGroup(payload, testByte, parentEsc, cur, budget) {
					overBudget = true
					return false, nil
				}
				return true, nil
			})
			s.codeGraphMu.RUnlock()
			if ctxErr != nil {
				return nil, false, ctxErr
			}
			if scanErr != nil {
				if !yielded && isTransientNativeScanErr(scanErr) && attempt+1 < maxNativeReadRetryAttempts {
					time.Sleep(nativeReadRetryBackoff(attempt))
					continue
				}
				return nil, false, scanErr
			}
			break
		}
		if overBudget || a.approxBytes() > budget {
			return nil, false, nil
		}
		if hitPrefixEnd || pageDocs < arenaScanPageSize {
			break
		}
		cursor = append(cursor[:0], lastID...)
	}

	return a, true, nil
}

// finalize drops interning hash maps, ranks paths lexicographically, stably
// sorts each reverse-edge partition by (pathRank, line), and builds the callee
// lookup map. It runs outside codeGraphMu so writers are never blocked.
func (a *compactReachArena) finalize(budget int64) bool {
	nPaths := len(a.pathPool.spans)
	var calleeNameBytes int64
	for i := range a.callees {
		calleeNameBytes += int64(a.strPool.spans[a.callees[i].calleeStrID].len)
	}
	// Check BEFORE dropping interning maps (GC may not have reclaimed them yet)
	// and include buildAll's calleeByStr map + bareIdxCache lookup scratch.
	rankScratch := int64(nPaths)*24 + int64(cap(a.pathPool.buf)) +
		int64(len(a.callees))*96 + calleeNameBytes +
		int64(len(a.strPool.spans))*4
	if a.approxBytes()+rankScratch > budget {
		return false
	}

	// Drop interning hash maps immediately to release references before
	// allocating ranking scratch and building reach records.
	a.strPool.dropMaps()
	a.pathPool.dropMaps()
	a.smallPool.dropMaps()
	a.snipPool.dropMaps()

	// Compute lexicographic path ranks so callerEdgeLess compares paths
	// with a single uint32 comparison.
	order := make([]uint32, nPaths)
	for i := range order {
		order[i] = uint32(i)
	}
	slices.SortFunc(order, func(i, j uint32) int {
		return bytes.Compare(a.pathPool.bytes(i), a.pathPool.bytes(j))
	})
	idToRank := make([]uint32, nPaths)
	a.pathByRank = make([]string, nPaths)
	for rank, origID := range order {
		idToRank[origID] = uint32(rank)
		if origID != 0 {
			a.pathByRank[rank] = a.pathPool.str(origID)
		}
	}
	for i := range a.edges {
		a.edges[i].pathID = idToRank[a.edges[i].pathID]
	}
	// Path byte buffer is no longer needed once pathByRank holds strings.
	a.pathPool = nil

	// Pre-sort each reverse-edge partition stably by (pathRank, line).
	// Stable sort preserves exact B+Tree scan order `seq` as the final
	// tie-break in callerEdgeLess.
	sortPart := func(start, end uint32) {
		if end-start <= 1 {
			return
		}
		s := a.edges[start:end]
		slices.SortStableFunc(s, func(x, y compactReachEdge) int {
			if x.pathID != y.pathID {
				if x.pathID < y.pathID {
					return -1
				}
				return 1
			}
			if x.line != y.line {
				if x.line < y.line {
					return -1
				}
				return 1
			}
			return 0
		})
	}
	a.calleeByLowerID = make(map[uint32]uint32, len(a.callees))
	for idx := range a.callees {
		c := &a.callees[idx]
		sortPart(c.p0Start, c.p0End)
		sortPart(c.p1Start, c.p1End)
		lowID := a.strPool.lowerID[c.calleeStrID]
		a.calleeByLowerID[lowID] = uint32(idx)
	}
	return true
}

func (a *compactReachArena) buildAll(
	ctx context.Context,
	maxEntriesPerSymbol int,
	emit func(seedLower string, rec NativeReachRecord, tiers [3][]compactPickedEdge) error,
) error {
	// Build a lookup map from bare lowercase callee name string -> callee index
	// for qualified symbols containing '.' or '::'.
	calleeByStr := make(map[string]uint32, len(a.callees))
	fileKindID := uint16(math.MaxUint16)
	for i := 1; i < len(a.smallPool.spans); i++ {
		if string(a.smallPool.bytes(uint32(i))) == "file" {
			fileKindID = uint16(i)
			break
		}
	}
	for i := range a.callees {
		calleeByStr[a.strPool.str(a.callees[i].calleeStrID)] = uint32(i)
	}
	bareIdxCache := make([]int32, len(a.strPool.spans))
	for i := range bareIdxCache {
		bareIdxCache[i] = -2 // uncomputed
	}
	resolveCalleeIdx := func(symID uint32) (uint32, bool) {
		if symID == 0 {
			return 0, false
		}
		cached := bareIdxCache[symID]
		if cached != -2 {
			if cached < 0 {
				return 0, false
			}
			return uint32(cached), true
		}
		b := a.strPool.bytes(symID)
		needsNorm := len(bytes.TrimSpace(b)) != len(b)
		if !needsNorm {
			for i := 0; i < len(b); i++ {
				if b[i] == '.' || (b[i] == ':' && i+1 < len(b) && b[i+1] == ':') {
					needsNorm = true
					break
				}
			}
		}
		if !needsNorm {
			lowID := a.strPool.lowerID[symID]
			if idx, ok := a.calleeByLowerID[lowID]; ok {
				bareIdxCache[symID] = int32(idx)
				return idx, true
			}
			bareIdxCache[symID] = -1
			return 0, false
		}
		bareLow := strings.ToLower(nativeBareSymbolName(string(b)))
		if idx, ok := calleeByStr[bareLow]; ok {
			bareIdxCache[symID] = int32(idx)
			return idx, true
		}
		bareIdxCache[symID] = -1
		return 0, false
	}

	// Reusable per-seed working structures (zero allocations across 40k+ seeds!).
	visitedSym := make(map[uint32]struct{}, 64)
	seenCaller := make(map[uint64]struct{}, 64)
	seenExact := make(map[uint64]struct{}, 64)
	seenPart := make(map[uint64]struct{}, 64)
	var frontier, nextFrontier []uint32
	var tiers [3][]compactPickedEdge

	eqLower := func(idA, lowA, idB, lowB uint32) bool {
		if a.strPool.isASCII[idA] && a.strPool.isASCII[idB] {
			return lowA == lowB
		}
		return strings.EqualFold(a.strPool.str(idA), a.strPool.str(idB))
	}

	selectPartition := func(
		start, end uint32,
		isTest bool,
		multiQual bool,
		targetID, seedStrID uint32,
		keepLimit int,
		out []compactPickedEdge,
	) []compactPickedEdge {
		if start == end || len(out) >= keepLimit {
			return out
		}
		targetLow := a.strPool.lowerID[targetID]
		seedLow := a.strPool.lowerID[seedStrID]
		isSelf := func(e *compactReachEdge) bool {
			cqLow := a.strPool.lowerID[e.callerQualID]
			if eqLower(e.callerQualID, cqLow, seedStrID, seedLow) {
				return true
			}
			cnLow := a.strPool.lowerID[e.callerNameID]
			return eqLower(e.callerNameID, cnLow, seedStrID, seedLow)
		}
		if !multiQual {
			if keepLimit-len(out) == 1 {
				for idx := start; idx < end; idx++ {
					e := &a.edges[idx]
					if isSelf(e) {
						continue
					}
					symKey := (uint64(e.callerQualID) << 32) | uint64(e.pathID)
					if _, dup := seenCaller[symKey]; dup {
						continue
					}
					if _, dup := seenPart[symKey]; dup {
						continue
					}
					return append(out, compactPickedEdge{edgeIdx: idx, isTest: isTest})
				}
				return out
			}
			for idx := start; idx < end; idx++ {
				e := &a.edges[idx]
				if isSelf(e) {
					continue
				}
				symKey := (uint64(e.callerQualID) << 32) | uint64(e.pathID)
				if _, dup := seenCaller[symKey]; dup {
					continue
				}
				if _, dup := seenPart[symKey]; dup {
					continue
				}
				seenPart[symKey] = struct{}{}
				out = append(out, compactPickedEdge{edgeIdx: idx, isTest: isTest})
				if len(out) >= keepLimit {
					return out
				}
			}
			return out
		}

		// Multi-qualified partition: exact qualified callee matches strictly
		// precede bare matches, each preserving (pathRank, line, seq) order.
		clear(seenExact)
		for idx := start; idx < end; idx++ {
			e := &a.edges[idx]
			eqLow := a.strPool.lowerID[e.calleeQualID]
			if !eqLower(e.calleeQualID, eqLow, targetID, targetLow) {
				continue
			}
			if isSelf(e) {
				continue
			}
			symKey := (uint64(e.callerQualID) << 32) | uint64(e.pathID)
			if _, dup := seenCaller[symKey]; dup {
				continue
			}
			if _, dup := seenPart[symKey]; dup {
				continue
			}
			if _, dup := seenExact[symKey]; dup {
				continue
			}
			seenExact[symKey] = struct{}{}
			out = append(out, compactPickedEdge{edgeIdx: idx, isTest: isTest})
			if len(out) >= keepLimit {
				return out
			}
		}
		for idx := start; idx < end; idx++ {
			e := &a.edges[idx]
			eqLow := a.strPool.lowerID[e.calleeQualID]
			if eqLower(e.calleeQualID, eqLow, targetID, targetLow) {
				continue
			}
			if isSelf(e) {
				continue
			}
			symKey := (uint64(e.callerQualID) << 32) | uint64(e.pathID)
			if _, dup := seenCaller[symKey]; dup {
				continue
			}
			if _, dup := seenPart[symKey]; dup {
				continue
			}
			if _, dup := seenExact[symKey]; dup {
				continue
			}
			seenPart[symKey] = struct{}{}
			out = append(out, compactPickedEdge{edgeIdx: idx, isTest: isTest})
			if len(out) >= keepLimit {
				return out
			}
		}
		for k := range seenExact {
			seenPart[k] = struct{}{}
		}
		return out
	}

	var picked []compactPickedEdge
	for seedIdx := range a.callees {
		if seedIdx&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		seedStrID := a.callees[seedIdx].calleeStrID
		seedLowID := a.strPool.lowerID[seedStrID]
		clear(visitedSym)
		clear(seenCaller)
		visitedSym[seedLowID] = struct{}{}
		frontier = append(frontier[:0], seedStrID)
		tiers[0] = tiers[0][:0]
		tiers[1] = tiers[1][:0]
		tiers[2] = tiers[2][:0]

		var rec NativeReachRecord
		totalEntries := 0
		capReached := false

		for hop := 1; hop <= 3 && len(frontier) > 0; hop++ {
			nextFrontier = nextFrontier[:0]
			for _, curID := range frontier {
				calleeIdx, ok := resolveCalleeIdx(curID)
				if !ok {
					continue
				}
				c := &a.callees[calleeIdx]
				probeOnly := totalEntries >= maxEntriesPerSymbol
				keepLimit := max(maxEntriesPerSymbol-totalEntries, 0) + 1
				clear(seenPart)
				picked = selectPartition(c.p0Start, c.p0End, false, c.p0MultiQual && !probeOnly, curID, seedStrID, keepLimit, picked[:0])
				if len(picked) < keepLimit {
					picked = selectPartition(c.p1Start, c.p1End, true, c.p1MultiQual && !probeOnly, curID, seedStrID, keepLimit, picked)
				}
				for _, pe := range picked {
					e := &a.edges[pe.edgeIdx]
					symKey := (uint64(e.callerQualID) << 32) | uint64(e.pathID)
					if _, dup := seenCaller[symKey]; dup {
						continue
					}
					if totalEntries >= maxEntriesPerSymbol {
						rec.markTruncatedAt(uint8(hop))
						capReached = true
						break
					}
					seenCaller[symKey] = struct{}{}
					totalEntries++
					tiers[hop-1] = append(tiers[hop-1], pe)
					if hop < 3 && !pe.isTest && e.kindID != fileKindID {
						nextKey := a.strPool.lowerID[e.callerQualID]
						if _, seen := visitedSym[nextKey]; !seen {
							visitedSym[nextKey] = struct{}{}
							if len(nextFrontier) < defaultReachFrontierCap {
								nextFrontier = append(nextFrontier, e.callerQualID)
							} else {
								rec.markTruncatedAt(uint8(hop + 1))
							}
						}
					}
				}
				if capReached {
					break
				}
			}
			if capReached {
				break
			}
			frontier, nextFrontier = nextFrontier, frontier
		}
		if len(tiers[0]) == 0 && len(tiers[1]) == 0 && len(tiers[2]) == 0 && !rec.Truncated {
			continue
		}
		if err := emit(a.strPool.str(seedStrID), rec, tiers); err != nil {
			return err
		}
	}
	return nil
}

func appendUvarintBytes(dst, b []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(b)))
	return append(dst, b...)
}

func (a *compactReachArena) encodeCompactReachRecord(dst []byte, truncated bool, truncDepth uint8, tiers [3][]compactPickedEdge) []byte {
	dst = dst[:0]
	var flags byte
	if truncated {
		flags |= nativeCGReachFlagTrunc
		flags |= (truncDepth & 0x03) << 1
	}
	dst = append(dst, nativeCGReachVersion, flags)
	for _, tier := range tiers {
		dst = binary.AppendUvarint(dst, uint64(len(tier)))
		for _, pe := range tier {
			e := &a.edges[pe.edgeIdx]
			var eFlags byte
			if pe.isTest {
				eFlags |= nativeCGReachEntryIsTest
			}
			dst = append(dst, eFlags)
			dst = binary.AppendUvarint(dst, uint64(max(int(e.callerStartLine), 0)))
			dst = binary.AppendUvarint(dst, uint64(max(int(e.callerEndLine), 0)))
			dst = binary.AppendUvarint(dst, uint64(max(int(e.line), 0)))
			dst = appendUvarintBytes(dst, a.strPool.bytes(e.callerNameID))
			if e.callerQualID == e.callerNameID {
				dst = binary.AppendUvarint(dst, 0)
			} else {
				dst = appendUvarintBytes(dst, a.strPool.bytes(e.callerQualID))
			}
			dst = appendUvarintBytes(dst, a.smallPool.bytes(uint32(e.kindID)))
			dst = appendUvarintBytes(dst, a.strPool.bytes(e.calleeNameID))
			if e.calleeQualID == e.calleeNameID {
				dst = binary.AppendUvarint(dst, 0)
			} else {
				dst = appendUvarintBytes(dst, a.strPool.bytes(e.calleeQualID))
			}
			dst = appendUvarintBytes(dst, a.smallPool.bytes(uint32(e.langID)))
			dst = appendUvarintString(dst, a.pathByRank[e.pathID])
			dst = appendUvarintBytes(dst, a.snipPool.bytes(e.snipID))
		}
	}
	return dst
}
