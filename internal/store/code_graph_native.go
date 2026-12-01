package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	backenddb "github.com/snissn/gomap/TreeDB/db"
)

const (
	nativeCGVersion      byte = 1
	nativeCGPrefix            = "\x00cg/"
	nativeCGMetaKey           = "\x00cg/m"
	nativeCGRevPrefix         = "\x00cg/r/"
	nativeCGFwdPrefix         = "\x00cg/f/"
	nativeCGParentPrefix      = "\x00cg/p/"
	nativeCGChunkPrefix       = "\x00cg/c/"
	nativeCGFlagIsTest   byte = 1 << 0
	nativeCGFlagChunked  byte = 1 << 1
	nativeCGMaxInline         = 448
	nativeCGChunkPayload      = 440
)

// NativeCodeGraphEdge is a compact, zero-JSON AST call-graph edge stored
// natively in TreeDB's primary User B+Tree root under the \x00cg/ keyspace.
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

// NativeGraphView wraps a TreeDB backend Snapshot for zero-sidecar B+Tree
// prefix scans over the native \x00cg/ adjacency keyspace.
type NativeGraphView struct {
	snap *backenddb.Snapshot
}

// Close releases the underlying TreeDB snapshot.
func (v *NativeGraphView) Close() error {
	if v == nil || v.snap == nil {
		return nil
	}
	err := v.snap.Close()
	v.snap = nil
	return err
}

// IsTestSourcePath reports whether a repo-relative source path is a test file.
func IsTestSourcePath(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	if strings.HasSuffix(base, "_test.go") ||
		strings.HasSuffix(base, "_test.rs") ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasPrefix(base, "test_") ||
		strings.Contains(base, ".test.") ||
		strings.Contains(base, ".spec.") {
		return true
	}
	norm := "/" + strings.ToLower(filepath.ToSlash(path)) + "/"
	return strings.Contains(norm, "/test/") || strings.Contains(norm, "/tests/") || strings.Contains(norm, "/__tests__/")
}

// HasNativeCodeGraph reports whether this TreeDB store has the native \x00cg/
// binary adjacency keyspace populated.
func (s *Store) HasNativeCodeGraph() bool {
	if s == nil || s.backend == nil {
		return false
	}
	snap := s.backend.AcquireSnapshot()
	if snap == nil {
		return false
	}
	defer func() { _ = snap.Close() }()
	val, err := snap.Get([]byte(nativeCGMetaKey))
	return err == nil && len(val) >= 1 && val[0] == nativeCGVersion
}

// AcquireNativeGraphSnapshot opens a consistent TreeDB snapshot for scanning
// native \x00cg/ call-graph adjacency keys.
func (s *Store) AcquireNativeGraphSnapshot() (*NativeGraphView, error) {
	if s == nil || s.backend == nil {
		return nil, errors.New("store: backend is nil")
	}
	snap := s.backend.AcquireSnapshot()
	if snap == nil {
		return nil, errors.New("store: failed to acquire backend snapshot")
	}
	return &NativeGraphView{snap: snap}, nil
}

// HasNativeData checks whether the snapshot contains the \x00cg/m marker.
func (v *NativeGraphView) HasNativeData() bool {
	if v == nil || v.snap == nil {
		return false
	}
	val, err := v.snap.Get([]byte(nativeCGMetaKey))
	return err == nil && len(val) >= 1 && val[0] == nativeCGVersion
}

func appendUvarintString(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func readUvarintString(buf []byte, pos int) (string, int, error) {
	n, m := binary.Uvarint(buf[pos:])
	if m <= 0 {
		return "", pos, errors.New("corrupt uvarint length in native code graph edge")
	}
	pos += m
	if n > uint64(len(buf)-pos) {
		return "", pos, errors.New("truncated string in native code graph edge")
	}
	s := string(buf[pos : pos+int(n)])
	return s, pos + int(n), nil
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		if maxBytes <= 0 {
			return ""
		}
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func encodeNativeCodeGraphEdgeValue(dst []byte, e NativeCodeGraphEdge) []byte {
	const maxSnippetBytes = 120
	snippet := truncateUTF8Bytes(e.Snippet, maxSnippetBytes)
	out := append(dst[:0], nativeCGVersion)
	var flags byte
	if e.IsTest {
		flags |= nativeCGFlagIsTest
	}
	out = append(out, flags)
	var nums [12]byte
	binary.LittleEndian.PutUint32(nums[0:4], uint32(int32(e.CallerStartLine)))
	binary.LittleEndian.PutUint32(nums[4:8], uint32(int32(e.CallerEndLine)))
	binary.LittleEndian.PutUint32(nums[8:12], uint32(int32(e.Line)))
	out = append(out, nums[:]...)
	out = appendUvarintString(out, e.CallerName)
	out = appendUvarintString(out, e.CallerQualifiedName)
	out = appendUvarintString(out, e.CallerKind)
	out = appendUvarintString(out, e.CalleeName)
	out = appendUvarintString(out, e.CalleeQualifiedName)
	out = appendUvarintString(out, e.Lang)
	out = appendUvarintString(out, e.Path)
	out = appendUvarintString(out, e.TopDir)
	out = appendUvarintString(out, snippet)
	return out
}

func encodeNativeChunkKey(ownerKey []byte, chunkIdx uint16) []byte {
	k := make([]byte, 0, len(nativeCGChunkPrefix)+len(ownerKey)+3)
	k = append(k, nativeCGChunkPrefix...)
	k = append(k, ownerKey...)
	k = append(k, 0)
	var idxBuf [2]byte
	binary.BigEndian.PutUint16(idxBuf[:], chunkIdx)
	k = append(k, idxBuf[:]...)
	return k
}

// writeNativeEdgeRecord writes an edge under ownerKey. Edges <= nativeCGMaxInline
// are stored directly inline; oversized edges (e.g. deeply nested paths/symbols)
// are split losslessly into inline continuation chunks under \x00cg/c/ so
// identity fields are never truncated and backenddb.Batch.Set never exceeds
// PointerThreshold.
func writeNativeEdgeRecord(batch interface {
	Set(key, value []byte) error
}, pPrefix, ownerKey, fullVal []byte) error {
	if len(fullVal) <= nativeCGMaxInline {
		valCopy := append([]byte(nil), fullVal...)
		if err := batch.Set(ownerKey, valCopy); err != nil {
			return err
		}
		return batch.Set(encodeNativeParentEntryKey(pPrefix, ownerKey), nil)
	}
	// Chunked lossless envelope: [version(1)][flags|chunked(1)][numExtraChunks(2)][first chunk...]
	firstLen := min(len(fullVal), nativeCGChunkPayload)
	rem := fullVal[firstLen:]
	numExtra := (len(rem) + nativeCGChunkPayload - 1) / nativeCGChunkPayload
	head := make([]byte, 4+firstLen)
	head[0] = nativeCGVersion
	head[1] = nativeCGFlagChunked
	binary.BigEndian.PutUint16(head[2:4], uint16(numExtra))
	copy(head[4:], fullVal[:firstLen])
	if err := batch.Set(ownerKey, head); err != nil {
		return err
	}
	if err := batch.Set(encodeNativeParentEntryKey(pPrefix, ownerKey), nil); err != nil {
		return err
	}
	for ci := 0; ci < numExtra; ci++ {
		start := ci * nativeCGChunkPayload
		end := min(start+nativeCGChunkPayload, len(rem))
		cKey := encodeNativeChunkKey(ownerKey, uint16(ci))
		cVal := append([]byte(nil), rem[start:end]...)
		if err := batch.Set(cKey, cVal); err != nil {
			return err
		}
		if err := batch.Set(encodeNativeParentEntryKey(pPrefix, cKey), nil); err != nil {
			return err
		}
	}
	return nil
}

func (v *NativeGraphView) decodeEdgeRecord(ownerKey, raw []byte) (NativeCodeGraphEdge, error) {
	if len(raw) >= 4 && raw[0] == nativeCGVersion && raw[1]&nativeCGFlagChunked != 0 {
		numExtra := int(binary.BigEndian.Uint16(raw[2:4]))
		buf := make([]byte, 0, len(raw)-4+numExtra*nativeCGChunkPayload)
		buf = append(buf, raw[4:]...)
		for ci := 0; ci < numExtra; ci++ {
			cVal, err := v.snap.Get(encodeNativeChunkKey(ownerKey, uint16(ci)))
			if err != nil {
				return NativeCodeGraphEdge{}, err
			}
			buf = append(buf, cVal...)
		}
		return decodeNativeCodeGraphEdgeValue(buf)
	}
	return decodeNativeCodeGraphEdgeValue(raw)
}

func decodeNativeCodeGraphEdgeValue(raw []byte) (NativeCodeGraphEdge, error) {
	if len(raw) < 14 {
		return NativeCodeGraphEdge{}, errors.New("short native code graph edge value")
	}
	if raw[0] != nativeCGVersion {
		return NativeCodeGraphEdge{}, fmt.Errorf("unsupported native code graph edge version %d", raw[0])
	}
	e := NativeCodeGraphEdge{
		IsTest:          raw[1]&nativeCGFlagIsTest != 0,
		CallerStartLine: int(int32(binary.LittleEndian.Uint32(raw[2:6]))),
		CallerEndLine:   int(int32(binary.LittleEndian.Uint32(raw[6:10]))),
		Line:            int(int32(binary.LittleEndian.Uint32(raw[10:14]))),
	}
	pos := 14
	var err error
	if e.CallerName, pos, err = readUvarintString(raw, pos); err != nil {
		return NativeCodeGraphEdge{}, err
	}
	if e.CallerQualifiedName, pos, err = readUvarintString(raw, pos); err != nil {
		return NativeCodeGraphEdge{}, err
	}
	if e.CallerKind, pos, err = readUvarintString(raw, pos); err != nil {
		return NativeCodeGraphEdge{}, err
	}
	if e.CalleeName, pos, err = readUvarintString(raw, pos); err != nil {
		return NativeCodeGraphEdge{}, err
	}
	if e.CalleeQualifiedName, pos, err = readUvarintString(raw, pos); err != nil {
		return NativeCodeGraphEdge{}, err
	}
	if e.Lang, pos, err = readUvarintString(raw, pos); err != nil {
		return NativeCodeGraphEdge{}, err
	}
	if e.Path, pos, err = readUvarintString(raw, pos); err != nil {
		return NativeCodeGraphEdge{}, err
	}
	if e.TopDir, pos, err = readUvarintString(raw, pos); err != nil {
		return NativeCodeGraphEdge{}, err
	}
	if e.Snippet, pos, err = readUvarintString(raw, pos); err != nil {
		return NativeCodeGraphEdge{}, err
	}
	if e.CallerQualifiedName == "" {
		e.CallerQualifiedName = e.CallerName
	}
	if e.CalleeQualifiedName == "" {
		e.CalleeQualifiedName = e.CalleeName
	}
	return e, nil
}

func encodeNativeRevKey(calleeLower string, isTest bool, parentID, callerLower string, line int, seq uint32) []byte {
	testByte := byte('0')
	if isTest {
		testByte = '1'
	}
	k := make([]byte, 0, len(nativeCGRevPrefix)+len(calleeLower)+3+len(parentID)+1+len(callerLower)+9)
	k = append(k, nativeCGRevPrefix...)
	k = append(k, calleeLower...)
	k = append(k, 0, testByte, 0)
	k = append(k, parentID...)
	k = append(k, 0)
	k = append(k, callerLower...)
	k = append(k, 0)
	var tail [8]byte
	binary.BigEndian.PutUint32(tail[0:4], uint32(max(line, 0)))
	binary.BigEndian.PutUint32(tail[4:8], seq)
	k = append(k, tail[:]...)
	return k
}

func encodeNativeFwdKey(callerLower, parentID, calleeLower string, line int, seq uint32) []byte {
	k := make([]byte, 0, len(nativeCGFwdPrefix)+len(callerLower)+1+len(parentID)+1+len(calleeLower)+9)
	k = append(k, nativeCGFwdPrefix...)
	k = append(k, callerLower...)
	k = append(k, 0)
	k = append(k, parentID...)
	k = append(k, 0)
	k = append(k, calleeLower...)
	k = append(k, 0)
	var tail [8]byte
	binary.BigEndian.PutUint32(tail[0:4], uint32(max(line, 0)))
	binary.BigEndian.PutUint32(tail[4:8], seq)
	k = append(k, tail[:]...)
	return k
}

func encodeNativeParentEntryPrefix(parentID string) []byte {
	k := make([]byte, 0, len(nativeCGParentPrefix)+len(parentID)+1)
	k = append(k, nativeCGParentPrefix...)
	k = append(k, parentID...)
	k = append(k, 0)
	return k
}

func encodeNativeParentEntryKey(parentPrefix, ownedKey []byte) []byte {
	k := make([]byte, 0, len(parentPrefix)+len(ownedKey))
	k = append(k, parentPrefix...)
	k = append(k, ownedKey...)
	return k
}

func prefixUpperBound(prefix []byte) []byte {
	end := append([]byte(nil), prefix...)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] < 0xff {
			end[i]++
			return end[:i+1]
		}
	}
	return nil
}

// ReplaceFileCodeGraphEdgesBatch atomically replaces native TreeDB B+Tree
// call-graph adjacency keys for all updated and deleted parent files in one
// backend batch.
func (s *Store) ReplaceFileCodeGraphEdgesBatch(updates map[string][]NativeCodeGraphEdge, deletedParents []string) error {
	if s == nil || s.backend == nil {
		return nil
	}
	if s.readOnly {
		return errors.New("store: cannot write native code graph in read-only mode")
	}
	if len(updates) == 0 && len(deletedParents) == 0 {
		return nil
	}

	// Collect unique parents whose old keys need cleanup.
	cleanupParents := make(map[string]struct{}, len(updates)+len(deletedParents))
	for p := range updates {
		if p != "" {
			cleanupParents[p] = struct{}{}
		}
	}
	for _, p := range deletedParents {
		if p != "" {
			cleanupParents[p] = struct{}{}
		}
	}

	batch := s.backend.NewBatch()
	if batch == nil {
		return errors.New("store: backend NewBatch returned nil")
	}
	defer func() { _ = batch.Close() }()

	// Delete previously owned r/f keys and parent index entries for every
	// modified or deleted parent.
	if len(cleanupParents) > 0 {
		snap := s.backend.AcquireSnapshot()
		if snap == nil {
			return errors.New("store: failed to acquire backend snapshot for native code graph cleanup")
		}
		for p := range cleanupParents {
			pPrefix := encodeNativeParentEntryPrefix(p)
			it, itErr := snap.Iterator(pPrefix, prefixUpperBound(pPrefix))
			if itErr != nil {
				_ = snap.Close()
				return fmt.Errorf("iterate native code graph parent %q: %w", p, itErr)
			}
			for it.Valid() {
				k := it.Key()
				if !bytes.HasPrefix(k, pPrefix) {
					break
				}
				ownedKey := append([]byte(nil), k[len(pPrefix):]...)
				pEntryKey := append([]byte(nil), k...)
				if len(ownedKey) > 0 {
					if err := batch.Delete(ownedKey); err != nil {
						_ = it.Close()
						_ = snap.Close()
						return err
					}
				}
				if err := batch.Delete(pEntryKey); err != nil {
					_ = it.Close()
					_ = snap.Close()
					return err
				}
				it.Next()
			}
			err := it.Error()
			_ = it.Close()
			if err != nil {
				_ = snap.Close()
				return err
			}
		}
		_ = snap.Close()
	}

	var valScratch []byte
	for parentID, edges := range updates {
		if parentID == "" || len(edges) == 0 {
			continue
		}
		pPrefix := encodeNativeParentEntryPrefix(parentID)
		for idx, e := range edges {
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
			valScratch = encodeNativeCodeGraphEdgeValue(valScratch, e)
			seq := uint32(idx)
			rKey := encodeNativeRevKey(calleeLower, e.IsTest, parentID, callerLower, e.Line, seq)
			fKey := encodeNativeFwdKey(callerLower, parentID, calleeLower, e.Line, seq)
			if err := writeNativeEdgeRecord(batch, pPrefix, rKey, valScratch); err != nil {
				return err
			}
			if err := writeNativeEdgeRecord(batch, pPrefix, fKey, valScratch); err != nil {
				return err
			}
		}
	}

	return batch.Write()
}

// MarkNativeCodeGraphReady writes the \x00cg/m marker even for repositories
// with zero extracted edges so queries know the native B+Tree keyspace is
// active and do not need to fall back to legacy RepoEdges.
func (s *Store) MarkNativeCodeGraphReady() error {
	if s == nil || s.backend == nil || s.readOnly {
		return nil
	}
	batch := s.backend.NewBatch()
	if batch == nil {
		return errors.New("store: backend NewBatch returned nil")
	}
	defer func() { _ = batch.Close() }()
	if err := batch.Set([]byte(nativeCGMetaKey), []byte{nativeCGVersion}); err != nil {
		return err
	}
	return batch.Write()
}

// ClearNativeCodeGraph deletes all keys under the \x00cg/ prefix.
func (s *Store) ClearNativeCodeGraph() error {
	if s == nil || s.backend == nil || s.readOnly {
		return nil
	}
	snap := s.backend.AcquireSnapshot()
	if snap == nil {
		return nil
	}
	start := []byte(nativeCGPrefix)
	end := prefixUpperBound(start)
	it, err := snap.Iterator(start, end)
	if err != nil {
		_ = snap.Close()
		return err
	}
	var keys [][]byte
	for it.Valid() {
		k := append([]byte(nil), it.Key()...)
		keys = append(keys, k)
		it.Next()
	}
	itErr := it.Error()
	_ = it.Close()
	_ = snap.Close()
	if itErr != nil {
		return itErr
	}
	if len(keys) == 0 {
		return nil
	}
	batch := s.backend.NewBatch()
	if batch == nil {
		return errors.New("store: backend NewBatch returned nil")
	}
	defer func() { _ = batch.Close() }()
	for _, k := range keys {
		if err := batch.Delete(k); err != nil {
			return err
		}
	}
	return batch.Write()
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
	if v == nil || v.snap == nil || calleeLower == "" || fn == nil {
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
	if v == nil || v.snap == nil || calleeLower == "" || fn == nil {
		return nil
	}
	_, err := v.scanCallerPartition(calleeLower, '1', maskedParents, fn)
	return err
}

func (v *NativeGraphView) scanCallerPartition(
	calleeLower string,
	testByte byte,
	maskedParents map[string]struct{},
	fn func(NativeCodeGraphEdge) bool,
) (bool, error) {
	prefix := make([]byte, 0, len(nativeCGRevPrefix)+len(calleeLower)+3)
	prefix = append(prefix, nativeCGRevPrefix...)
	prefix = append(prefix, calleeLower...)
	prefix = append(prefix, 0, testByte, 0)
	it, err := v.snap.Iterator(prefix, prefixUpperBound(prefix))
	if err != nil {
		return false, err
	}
	defer func() { _ = it.Close() }()
	for it.Valid() {
		k := it.Key()
		if !bytes.HasPrefix(k, prefix) {
			break
		}
		if len(maskedParents) > 0 {
			rest := k[len(prefix):]
			if sep := bytes.IndexByte(rest, 0); sep > 0 {
				if _, skip := maskedParents[string(rest[:sep])]; skip {
					it.Next()
					continue
				}
			}
		}
		edge, decErr := v.decodeEdgeRecord(k, it.Value())
		if decErr == nil {
			if !fn(edge) {
				return false, nil
			}
		}
		it.Next()
	}
	return true, it.Error()
}

// ScanCallees performs a contiguous native TreeDB B+Tree prefix scan for
// outgoing calls from callerLower. Returning false from fn stops immediately.
func (v *NativeGraphView) ScanCallees(
	callerLower string,
	maskedParents map[string]struct{},
	fn func(NativeCodeGraphEdge) bool,
) error {
	if v == nil || v.snap == nil || callerLower == "" || fn == nil {
		return nil
	}
	prefix := make([]byte, 0, len(nativeCGFwdPrefix)+len(callerLower)+1)
	prefix = append(prefix, nativeCGFwdPrefix...)
	prefix = append(prefix, callerLower...)
	prefix = append(prefix, 0)
	it, err := v.snap.Iterator(prefix, prefixUpperBound(prefix))
	if err != nil {
		return err
	}
	defer func() { _ = it.Close() }()
	for it.Valid() {
		k := it.Key()
		if !bytes.HasPrefix(k, prefix) {
			break
		}
		if len(maskedParents) > 0 {
			rest := k[len(prefix):]
			if sep := bytes.IndexByte(rest, 0); sep > 0 {
				if _, skip := maskedParents[string(rest[:sep])]; skip {
					it.Next()
					continue
				}
			}
		}
		edge, decErr := v.decodeEdgeRecord(k, it.Value())
		if decErr == nil {
			if !fn(edge) {
				return nil
			}
		}
		it.Next()
	}
	return it.Error()
}
