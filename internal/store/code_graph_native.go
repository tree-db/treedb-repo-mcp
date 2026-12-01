package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/snissn/gomap/TreeDB/collections"
)

const (
	nativeCGVersion    byte = 2
	nativeCGFlagIsTest byte = 1 << 0
	nativeCGSep        byte = 0x1f // ASCII unit separator (strictly < 0x20 printable UTF-8)
	nativeCGSepPrev    byte = 0x1e // Immediate lexicographic predecessor of nativeCGSep
)

var nativeCGMetaDocID = []byte{'m', nativeCGSep, 'r', 'e', 'a', 'd', 'y'}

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

func getIntoWithRetry(col *collections.Collection, id []byte) ([]byte, bool, error) {
	for attempt := 0; attempt < 4; attempt++ {
		doc, found, err := col.GetInto(id, nil)
		if err != nil && isTransientNativeScanErr(err) && attempt < 3 {
			continue
		}
		return doc, found, err
	}
	return nil, false, nil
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

func readUvarintString(src []byte, pos int) (string, int, error) {
	n, read := binary.Uvarint(src[pos:])
	if read <= 0 {
		return "", pos, errors.New("corrupt uvarint string length")
	}
	pos += read
	if n > uint64(len(src)-pos) {
		return "", pos, errors.New("truncated uvarint string")
	}
	end := pos + int(n)
	return string(src[pos:end]), end, nil
}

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
	if len(raw) < 2 {
		return true, errors.New("short native code graph edge group")
	}
	if raw[0] != nativeCGVersion {
		return true, fmt.Errorf("unsupported native code graph version %d", raw[0])
	}
	isTest := raw[1]&nativeCGFlagIsTest != 0
	pos := 2
	var lang, path, topDir string
	var err error
	if lang, pos, err = readUvarintString(raw, pos); err != nil {
		return true, err
	}
	if path, pos, err = readUvarintString(raw, pos); err != nil {
		return true, err
	}
	if topDir, pos, err = readUvarintString(raw, pos); err != nil {
		return true, err
	}
	count, read := binary.Uvarint(raw[pos:])
	if read <= 0 {
		return true, errors.New("corrupt native code graph edge count")
	}
	pos += read
	for i := uint64(0); i < count; i++ {
		if len(raw)-pos < 12 {
			return true, errors.New("truncated native code graph edge entry")
		}
		e := NativeCodeGraphEdge{
			Lang:            lang,
			Path:            path,
			TopDir:          topDir,
			ParentID:        parentID,
			IsTest:          isTest,
			CallerStartLine: int(int32(binary.LittleEndian.Uint32(raw[pos : pos+4]))),
			CallerEndLine:   int(int32(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))),
			Line:            int(int32(binary.LittleEndian.Uint32(raw[pos+8 : pos+12]))),
		}
		pos += 12
		if e.CallerName, pos, err = readUvarintString(raw, pos); err != nil {
			return true, err
		}
		if e.CallerQualifiedName, pos, err = readUvarintString(raw, pos); err != nil {
			return true, err
		}
		if e.CallerKind, pos, err = readUvarintString(raw, pos); err != nil {
			return true, err
		}
		if e.CalleeName, pos, err = readUvarintString(raw, pos); err != nil {
			return true, err
		}
		if e.CalleeQualifiedName, pos, err = readUvarintString(raw, pos); err != nil {
			return true, err
		}
		if e.Snippet, pos, err = readUvarintString(raw, pos); err != nil {
			return true, err
		}
		if e.CallerQualifiedName == "" {
			e.CallerQualifiedName = e.CallerName
		}
		if e.CalleeQualifiedName == "" {
			e.CalleeQualifiedName = e.CalleeName
		}
		if !fn(e) {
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
			a, b := &normEdges[idxScratch[i]], &normEdges[idxScratch[j]]
			if a.calleeLower != b.calleeLower {
				return a.calleeLower < b.calleeLower
			}
			return !a.edge.IsTest && b.edge.IsTest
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
			return normEdges[idxScratch[i]].callerLower < normEdges[idxScratch[j]].callerLower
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
	var oldIDSet map[string]struct{}
	if len(oldIDs) > 0 {
		oldIDSet = make(map[string]struct{}, len(oldIDs))
		for _, id := range oldIDs {
			oldIDSet[string(id)] = struct{}{}
		}
	}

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
						Update: func([]byte) ([]byte, bool, error) {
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
				}
			}
		}

		if len(insertIDs) > 0 {
			if err := s.CodeGraphAdj.InsertBatchValidatedBSONNoResultIDs(insertIDs, insertDocs); err != nil {
				if errors.Is(err, collections.ErrDocumentExists) {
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
			}
		}
		if err := s.deleteNativeIDsSorted(stale); err != nil {
			return err
		}
	}
	return nil
}

// MarkNativeCodeGraphReady writes the readiness marker even for repositories
// with zero extracted edges so queries know the native `code_graph_adj`
// collection is active and do not fall back to legacy RepoEdges. It also
// reclaims any legacy v3 `\x00cg/` UserRoot keys on in-place upgrades.
func (s *Store) MarkNativeCodeGraphReady() error {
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
	return err != nil && strings.Contains(err.Error(), "concurrent modification")
}

func (v *NativeGraphView) scanCallerPartition(
	calleeLower string,
	testByte byte,
	maskedParents map[string]struct{},
	fn func(NativeCodeGraphEdge) bool,
) (bool, error) {
	c := sanitizeKeyToken(calleeLower)
	prefix := make([]byte, 0, 5+len(c))
	prefix = append(prefix, 'r', nativeCGSep)
	prefix = append(prefix, c...)
	prefix = append(prefix, nativeCGSep, testByte, nativeCGSep)

	afterID := make([]byte, len(prefix))
	copy(afterID, prefix)
	afterID[len(afterID)-1] = nativeCGSepPrev

	for attempt := 0; attempt < 4; attempt++ {
		cont := true
		yielded := false
		_, err := v.col.ScanDocumentsAfterFunc(afterID, math.MaxInt, func(rec collections.DocumentRecord) (bool, error) {
			if !bytes.HasPrefix(rec.ID, prefix) {
				return false, nil
			}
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
				cont = false
				return false, nil
			}
			return true, nil
		})
		if err != nil && !yielded && isTransientNativeScanErr(err) && attempt < 3 {
			continue
		}
		return cont, err
	}
	return true, nil
}

// ScanCallees performs a contiguous native TreeDB B+Tree prefix scan for
// outgoing calls from callerLower. Returning false from fn stops immediately.
func (v *NativeGraphView) ScanCallees(
	callerLower string,
	maskedParents map[string]struct{},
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

	for attempt := 0; attempt < 4; attempt++ {
		yielded := false
		_, err := v.col.ScanDocumentsAfterFunc(afterID, math.MaxInt, func(rec collections.DocumentRecord) (bool, error) {
			if !bytes.HasPrefix(rec.ID, prefix) {
				return false, nil
			}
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
			return true, nil
		})
		if err != nil && !yielded && isTransientNativeScanErr(err) && attempt < 3 {
			continue
		}
		return err
	}
	return nil
}
