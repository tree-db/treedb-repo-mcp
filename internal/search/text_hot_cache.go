package search

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"math"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/store"
)

const (
	textHotSingleTermMaxPostings = 50000
	textBodyLRUMaxItems          = 2048
	textBodyLRUMaxBytes          = 16 << 20

	fieldBitBody    uint8 = 1 << 0
	fieldBitTitle   uint8 = 1 << 1
	fieldBitHeading uint8 = 1 << 2
	fieldBitPath    uint8 = 1 << 3

	bm25K1 = 1.2
	bm25B  = 0.75
)

type postingSpan struct {
	off uint32
	len uint32
}

// termEntry is a 16-byte pointer-free dictionary entry pointing into
// textHotIndex.termArena and textHotIndex.postings.
type termEntry struct {
	termOff uint32
	termLen uint16
	_       uint16
	postOff uint32
	postLen uint32
}

// hotPosting is an 8-byte pointer-free posting entry storing docID, clamped
// weighted integer term frequency in half-units (title=6, heading=5, path=4,
// body=2), and matching field bitmask.
type hotPosting struct {
	docID     uint32
	tf        uint16
	fieldMask uint8
	_         uint8
}

type textHotDoc struct {
	idOff        uint32
	idLen        uint16
	path         string
	topDir       string
	ext          string
	lang         string
	title        string
	heading      string
	startLine    int
	endLine      int
	chunkOrdinal int
	chunkCount   int
	updatedAt    int64
	docLen       uint32
}

type textHotIndex struct {
	gen          uint64
	baseHeadSHA  string
	baseSyncedAt time.Time
	docs         []textHotDoc
	idArena      []byte
	termArena    []byte
	terms        []termEntry
	postings     []hotPosting
	avgDocLen    float64
	docCount     uint32
	bodyCache    *textBodyLRU
}

type textBodyLRUEntry struct {
	docID uint32
	body  string
}

type textBodyLRU struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int
	curBytes   int
	ll         *list.List
	entries    map[uint32]*list.Element
}

func newTextBodyLRU(maxEntries, maxBytes int) *textBodyLRU {
	return &textBodyLRU{
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		ll:         list.New(),
		entries:    make(map[uint32]*list.Element, min(maxEntries, 256)),
	}
}

func (c *textBodyLRU) get(docID uint32) (string, bool) {
	if c == nil {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[docID]; ok {
		c.ll.MoveToFront(elem)
		return elem.Value.(*textBodyLRUEntry).body, true
	}
	return "", false
}

func (c *textBodyLRU) put(docID uint32, body string) {
	if c == nil || len(body) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[docID]; ok {
		ent := elem.Value.(*textBodyLRUEntry)
		c.curBytes -= len(ent.body)
		ent.body = body
		c.curBytes += len(body)
		c.ll.MoveToFront(elem)
	} else {
		ent := &textBodyLRUEntry{docID: docID, body: body}
		elem := c.ll.PushFront(ent)
		c.entries[docID] = elem
		c.curBytes += len(body)
	}
	for len(c.entries) > c.maxEntries || c.curBytes > c.maxBytes {
		back := c.ll.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*textBodyLRUEntry)
		c.ll.Remove(back)
		delete(c.entries, ent.docID)
		c.curBytes -= len(ent.body)
	}
}

// EnableTextCache enables the lazy in-memory hot inverted index for RepoChunks
// PhraseSearch on this Engine. Intended for long-lived daemon engines; one-shot
// read-only CLI opens should leave it disabled to avoid full-collection scan
// cost on cold runs.
func (e *Engine) EnableTextCache() {
	if e == nil {
		return
	}
	e.textCacheEnabled.Store(true)
}

// InvalidateTextCache increments the text cache generation counter and drops
// any published hot index snapshot so subsequent PhraseSearch queries rebuild
// lazily and in-flight builds from earlier generations are discarded.
func (e *Engine) InvalidateTextCache() {
	if e == nil {
		return
	}
	e.textCacheGen.Add(1)
	e.textCacheMu.Lock()
	e.textCache = nil
	e.textCacheMu.Unlock()
}

// RefreshTextCacheWatermark updates the cached hot text index's sync watermark
// after a no-op repository sync that only advanced SyncedAt while HeadSHA
// stayed unchanged. Clones the small header struct so concurrent readers remain
// race-free and the cache stays warm for subsequent --ref queries.
func (e *Engine) RefreshTextCacheWatermark(headSHA string, syncedAt time.Time) {
	if e == nil {
		return
	}
	headSHA = strings.TrimSpace(headSHA)
	e.textCacheMu.Lock()
	idx := e.textCache
	if idx != nil && headSHA != "" && idx.baseHeadSHA == headSHA {
		cp := *idx
		cp.baseSyncedAt = syncedAt
		e.textCache = &cp
		e.textCacheMu.Unlock()
		return
	}
	e.textCacheMu.Unlock()
	if idx != nil {
		e.InvalidateTextCache()
	}
}

func (e *Engine) getOrBuildTextCache(ctx context.Context) (*textHotIndex, error) {
	if e == nil || !e.textCacheEnabled.Load() || e.store == nil || e.store.RepoChunks == nil {
		return nil, nil
	}
	gen := e.textCacheGen.Load()
	e.textCacheMu.RLock()
	idx := e.textCache
	e.textCacheMu.RUnlock()
	if idx != nil && idx.gen == gen {
		return idx, nil
	}

	e.textBuildMu.Lock()
	defer e.textBuildMu.Unlock()

	genBefore := e.textCacheGen.Load()
	e.textCacheMu.RLock()
	idx = e.textCache
	e.textCacheMu.RUnlock()
	if idx != nil && idx.gen == genBefore {
		return idx, nil
	}

	built, err := buildTextHotIndex(ctx, e.store, genBefore)
	if err != nil {
		return nil, err
	}
	if built == nil {
		return nil, nil
	}

	e.textCacheMu.Lock()
	if e.textCacheGen.Load() == genBefore {
		e.textCache = built
		e.textCacheMu.Unlock()
		return built, nil
	}
	e.textCacheMu.Unlock()

	// Generation changed while scanning RepoChunks; discard stale snapshot
	// and let the caller fall back to the uncached DB path.
	return nil, nil
}

func isASCIIUpper(b byte) bool { return b >= 'A' && b <= 'Z' }
func isASCIILower(b byte) bool { return b >= 'a' && b <= 'z' }
func isASCIIDigit(b byte) bool { return b >= '0' && b <= '9' }
func isASCIIAlpha(b byte) bool { return isASCIIUpper(b) || isASCIILower(b) }
func isASCIIAlnum(b byte) bool { return isASCIIAlpha(b) || isASCIIDigit(b) }

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func isPureASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func addClampedUint16(a, b uint16) uint16 {
	sum := uint32(a) + uint32(b)
	if sum > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(sum)
}

func addPosting(termPostings map[string][]hotPosting, term string, docID uint32, weight uint16, fieldBit uint8) {
	list := termPostings[term]
	if n := len(list); n > 0 && list[n-1].docID == docID {
		list[n-1].tf = addClampedUint16(list[n-1].tf, weight)
		list[n-1].fieldMask |= fieldBit
		return
	}
	termPostings[term] = append(list, hotPosting{
		docID:     docID,
		tf:        weight,
		fieldMask: fieldBit,
	})
}

func buildTextHotIndex(ctx context.Context, st *store.Store, gen uint64) (*textHotIndex, error) {
	if st == nil || st.RepoChunks == nil {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	col := st.RepoChunks
	spec := st.TextAnalyzerFor(col)
	headBefore, syncedBefore, okBefore := readRepoSyncWatermark(st)

	internMap := make(map[string]string, 1024)
	intern := func(s string) string {
		if s == "" {
			return ""
		}
		if v, ok := internMap[s]; ok {
			return v
		}
		internMap[s] = s
		return s
	}

	var docs []textHotDoc
	var idArena []byte
	termPostings := make(map[string][]hotPosting, 4096)
	var totalDocLen uint64
	docsScanned := 0
	overflow := false

	addFieldTokens := func(docID uint32, text string, weight uint16, fieldBit uint8) uint32 {
		if text == "" {
			return 0
		}
		toks, err := collections.AnalyzeTextWithOptions(spec.Analyzer, spec.Options, text)
		if err != nil || len(toks) == 0 {
			return 0
		}
		for _, tk := range toks {
			addPosting(termPostings, tk.Term, docID, weight, fieldBit)
		}
		return uint32(len(toks))
	}

	truncated, err := col.ScanDocumentsFunc(math.MaxInt, func(rec collections.DocumentRecord) (bool, error) {
		docsScanned++
		if docsScanned&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		if len(rec.Document) == 0 {
			return true, nil
		}
		if len(rec.ID) > math.MaxUint16 || len(docs) >= math.MaxUint32 || len(idArena)+len(rec.ID) > math.MaxUint32 {
			overflow = true
			return false, nil
		}
		var d repoChunkDoc
		if json.Unmarshal(rec.Document, &d) != nil {
			return true, nil
		}

		docID := uint32(len(docs))
		var docLen uint32
		// Match store.go ColRepoChunks TextIndexName fields in half-units:
		// title (3.0 -> 6), heading (2.5 -> 5), path (2.0 -> 4), body (1.0 -> 2).
		docLen += addFieldTokens(docID, d.Title, 6, fieldBitTitle)
		docLen += addFieldTokens(docID, d.Heading, 5, fieldBitHeading)
		docLen += addFieldTokens(docID, d.Path, 4, fieldBitPath)
		docLen += addFieldTokens(docID, d.Body, 2, fieldBitBody)
		totalDocLen += uint64(docLen)

		path := intern(d.Path)
		idOff := uint32(len(idArena))
		idArena = append(idArena, rec.ID...)

		docs = append(docs, textHotDoc{
			idOff:        idOff,
			idLen:        uint16(len(rec.ID)),
			path:         path,
			topDir:       intern(d.Meta.TopDir),
			ext:          intern(strings.ToLower(strings.TrimPrefix(strings.TrimSpace(d.Meta.Ext), "."))),
			lang:         intern(d.Meta.Lang),
			title:        intern(d.Title),
			heading:      d.Heading,
			startLine:    d.Meta.StartLine,
			endLine:      d.Meta.EndLine,
			chunkOrdinal: d.ChunkOrdinal,
			chunkCount:   d.Meta.ChunkCount,
			updatedAt:    d.Meta.UpdatedAt,
			docLen:       docLen,
		})
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if truncated || overflow {
		return nil, nil
	}

	headAfter, syncedAfter, okAfter := readRepoSyncWatermark(st)
	if okBefore != okAfter || headBefore != headAfter || !syncedBefore.Equal(syncedAfter) {
		return nil, nil
	}

	// Compact temporary map into pointer-free sorted terms[] + termArena + postings[].
	keys := make([]string, 0, len(termPostings))
	var totalTermBytes uint64
	var totalPostings uint64
	for k, list := range termPostings {
		if len(list) == 0 {
			continue
		}
		if len(k) > math.MaxUint16 {
			return nil, nil
		}
		keys = append(keys, k)
		totalTermBytes += uint64(len(k))
		totalPostings += uint64(len(list))
		if totalTermBytes > math.MaxUint32 || totalPostings > math.MaxUint32 {
			return nil, nil
		}
	}
	sort.Strings(keys)

	termArena := make([]byte, 0, int(totalTermBytes))
	terms := make([]termEntry, 0, len(keys))
	postings := make([]hotPosting, int(totalPostings))
	postOff := uint32(0)
	for _, k := range keys {
		list := termPostings[k]
		termOff := uint32(len(termArena))
		termArena = append(termArena, k...)
		n := uint32(len(list))
		copy(postings[postOff:postOff+n], list)
		terms = append(terms, termEntry{
			termOff: termOff,
			termLen: uint16(len(k)),
			postOff: postOff,
			postLen: n,
		})
		postOff += n
	}

	// Release temporary build maps eagerly and reclaim build-time heap so
	// steady daemon RSS reflects only the compact pointer-free hot index.
	termPostings = nil
	keys = nil
	internMap = nil
	runtime.GC()

	avgDocLen := 1.0
	if len(docs) > 0 && totalDocLen > 0 {
		avgDocLen = float64(totalDocLen) / float64(len(docs))
	}

	return &textHotIndex{
		gen:          gen,
		baseHeadSHA:  headBefore,
		baseSyncedAt: syncedBefore,
		docs:         docs,
		idArena:      idArena,
		termArena:    termArena,
		terms:        terms,
		postings:     postings,
		avgDocLen:    avgDocLen,
		docCount:     uint32(len(docs)),
		bodyCache:    newTextBodyLRU(textBodyLRUMaxItems, textBodyLRUMaxBytes),
	}, nil
}

func (idx *textHotIndex) docIDBytes(doc *textHotDoc) []byte {
	end := doc.idOff + uint32(doc.idLen)
	return idx.idArena[doc.idOff:end:end]
}

func (idx *textHotIndex) postingSlice(span postingSpan) []hotPosting {
	end := span.off + span.len
	return idx.postings[span.off:end:end]
}

func compareBytesString(a []byte, b string) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}

// lookupTerm performs a zero-allocation binary search over the sorted
// pointer-free terms slice.
func (idx *textHotIndex) lookupTerm(term string) (postingSpan, bool) {
	lo, hi := 0, len(idx.terms)
	for lo < hi {
		mid := lo + (hi-lo)/2
		ent := idx.terms[mid]
		s := idx.termArena[ent.termOff : ent.termOff+uint32(ent.termLen)]
		cmp := compareBytesString(s, term)
		if cmp == 0 {
			return postingSpan{off: ent.postOff, len: ent.postLen}, true
		}
		if cmp < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return postingSpan{}, false
}

type scoredDoc struct {
	docID     uint32
	score     float64
	fieldMask uint8
}

func bm25TermScore(tf uint16, docLen uint32, avgDL, idf float64) float64 {
	if tf == 0 {
		return 0
	}
	tfF := float64(tf) * 0.5
	norm := 1.0 - bm25B + bm25B*(float64(docLen)/avgDL)
	return idf * ((tfF * (bm25K1 + 1.0)) / (tfF + bm25K1*norm))
}

// intersectScoredPostings intersects cur (sorted by docID) in-place with next
// (sorted by docID), accumulating BM25 score and ANDing fieldMask. Uses
// galloping search when len(next) > 8*len(cur), and linear two-pointer merge
// otherwise.
func intersectScoredPostings(
	cur []scoredDoc,
	next []hotPosting,
	docs []textHotDoc,
	avgDL float64,
	idf float64,
	bodyOnly bool,
) []scoredDoc {
	if len(cur) == 0 || len(next) == 0 {
		return cur[:0]
	}
	out := 0
	if len(next) > len(cur)*8 {
		pos := 0
		for i := range cur {
			target := cur[i].docID
			if pos >= len(next) {
				break
			}
			if next[pos].docID < target {
				step := 1
				lo := pos
				hi := pos + step
				for hi < len(next) && next[hi].docID < target {
					lo = hi
					step <<= 1
					hi = pos + step
				}
				if hi >= len(next) {
					hi = len(next) - 1
				}
				l, r := lo, hi
				for l <= r {
					mid := l + (r-l)/2
					if next[mid].docID < target {
						l = mid + 1
					} else {
						r = mid - 1
					}
				}
				pos = l
			}
			if pos < len(next) && next[pos].docID == target {
				mask := cur[i].fieldMask & next[pos].fieldMask
				if !bodyOnly || mask&fieldBitBody != 0 {
					cur[out] = scoredDoc{
						docID:     target,
						score:     cur[i].score + bm25TermScore(next[pos].tf, docs[target].docLen, avgDL, idf),
						fieldMask: mask,
					}
					out++
				}
				pos++
			}
		}
		return cur[:out]
	}

	i, j := 0, 0
	for i < len(cur) && j < len(next) {
		va, vb := cur[i].docID, next[j].docID
		if va == vb {
			mask := cur[i].fieldMask & next[j].fieldMask
			if !bodyOnly || mask&fieldBitBody != 0 {
				cur[out] = scoredDoc{
					docID:     va,
					score:     cur[i].score + bm25TermScore(next[j].tf, docs[va].docLen, avgDL, idf),
					fieldMask: mask,
				}
				out++
			}
			i++
			j++
		} else if va < vb {
			i++
		} else {
			j++
		}
	}
	return cur[:out]
}

// indexASCIIFold returns the first byte index of ASCII needle in haystack
// using zero-alloc ASCII case folding, or -1 if not found. Caller must ensure
// needle is non-empty and pure ASCII.
func indexASCIIFold(haystack, needle string) int {
	nLen := len(needle)
	hLen := len(haystack)
	if nLen == 0 || nLen > hLen {
		return -1
	}
	firstLo := toLowerASCII(needle[0])
	firstHi := firstLo
	if firstLo >= 'a' && firstLo <= 'z' {
		firstHi = firstLo - ('a' - 'A')
	}
	limit := hLen - nLen
	for i := 0; i <= limit; i++ {
		c := haystack[i]
		if c != firstLo && c != firstHi {
			continue
		}
		match := true
		for j := 1; j < nLen; j++ {
			if toLowerASCII(haystack[i+j]) != toLowerASCII(needle[j]) {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// indexASCIIFoldBoundary finds the first case-insensitive ASCII occurrence of
// needle in haystack that starts and ends on a token/camelCase boundary so
// partial-word matches (e.g. "value log" inside "revalue logging") are skipped.
func indexASCIIFoldBoundary(haystack, needle string) int {
	nLen := len(needle)
	if nLen == 0 || nLen > len(haystack) || !isPureASCII(needle) {
		return -1
	}
	offset := 0
	for offset+nLen <= len(haystack) {
		rel := indexASCIIFold(haystack[offset:], needle)
		if rel < 0 {
			return -1
		}
		pos := offset + rel
		end := pos + nLen
		startOK := pos == 0 || !isASCIIAlnum(haystack[pos-1]) || !isASCIIAlnum(haystack[pos]) ||
			(isASCIILower(haystack[pos-1]) && isASCIIUpper(haystack[pos]))
		endOK := end == len(haystack) || !isASCIIAlnum(haystack[end]) || !isASCIIAlnum(haystack[end-1]) ||
			(isASCIILower(haystack[end-1]) && isASCIIUpper(haystack[end]))
		if startOK && endOK {
			return pos
		}
		offset = pos + 1
	}
	return -1
}

type hotPhraseField struct {
	name string
	text string
}

func matchHotPhrase(
	fields []hotPhraseField,
	chunkStartLine int,
	trimmedPhrase string,
	qTokens []collections.TextToken,
	slop int,
	exactLiteral bool,
	spec store.TextAnalyzerSpec,
) phraseMatchInfo {
	var info phraseMatchInfo
	tryFastASCII := !exactLiteral && slop == 0 && len(trimmedPhrase) > 0 && isPureASCII(trimmedPhrase)

	for _, f := range fields {
		if strings.TrimSpace(f.text) == "" {
			continue
		}
		var sb, eb int
		var ok bool
		if exactLiteral {
			sb, eb, ok = findExactSingleLineLiteral(f.text, trimmedPhrase)
			if ok {
				if _, _, tokOK := findTokenizedPhraseSpan(f.text, qTokens, 0, spec.Analyzer, spec.Options); !tokOK {
					ok = false
				}
			}
		} else {
			if tryFastASCII {
				if pos := indexASCIIFoldBoundary(f.text, trimmedPhrase); pos >= 0 {
					end := pos + len(trimmedPhrase)
					if f.text[pos:end] == trimmedPhrase {
						sb, eb, ok = pos, end, true
					} else if _, _, tokOK := findTokenizedPhraseSpan(f.text[pos:end], qTokens, 0, spec.Analyzer, spec.Options); tokOK {
						sb, eb, ok = pos, end, true
					}
				}
			}
			if !ok {
				sb, eb, ok = findTokenizedPhraseSpan(f.text, qTokens, slop, spec.Analyzer, spec.Options)
			}
		}
		if !ok {
			continue
		}
		info.matched = true
		info.matchFields = append(info.matchFields, f.name)
		if f.name == "body" {
			info.bodyMatched = true
			info.matchExcerpt = f.text[sb:eb]
			info.snippet = buildCenteredSnippet(f.text, sb, eb, 240)
			if chunkStartLine > 0 {
				info.matchLine = chunkStartLine + strings.Count(f.text[:sb], "\n")
				info.matchEndLine = chunkStartLine + strings.Count(f.text[:eb], "\n")
			}
		} else if info.matchExcerpt == "" {
			info.matchExcerpt = f.text[sb:eb]
		}
	}
	return info
}

func (e *Engine) fetchHotBodiesBatch(
	ctx context.Context,
	idx *textHotIndex,
	batch []scoredDoc,
	bodies []string,
) error {
	var missPositions []int
	for i, cand := range batch {
		if body, ok := idx.bodyCache.get(cand.docID); ok {
			bodies[i] = body
		} else {
			bodies[i] = ""
			missPositions = append(missPositions, i)
		}
	}
	if len(missPositions) == 0 {
		return nil
	}

	view, viewErr := e.store.RepoChunks.OpenCollectionReadView()
	if viewErr != nil {
		return viewErr
	}
	ids := make([][]byte, len(missPositions))
	posByID := make(map[string]int, len(missPositions))
	for k, pos := range missPositions {
		id := idx.docIDBytes(&idx.docs[batch[pos].docID])
		ids[k] = id
		posByID[string(id)] = pos
	}
	fResp, fErr := view.FetchDocumentsByID(ids, excludeEmbeddingFetchOpts(ctx))
	_ = view.Close()
	if fErr != nil {
		return fErr
	}
	var bodyOnly struct {
		Body string `json:"body"`
	}
	for _, r := range fResp.Results {
		if !r.Found || len(r.Document) == 0 {
			continue
		}
		bodyOnly.Body = ""
		if json.Unmarshal(r.Document, &bodyOnly) != nil {
			continue
		}
		if pos, ok := posByID[string(r.ID)]; ok {
			bodies[pos] = bodyOnly.Body
			idx.bodyCache.put(batch[pos].docID, bodyOnly.Body)
		}
	}
	return nil
}

func (e *Engine) phraseSearchHotIndex(
	ctx context.Context,
	idx *textHotIndex,
	opts PhraseOptions,
	effSlop int,
	topK int,
	maxPerParent int,
	start time.Time,
) (Response, bool, error) {
	spec := e.store.TextAnalyzerFor(e.store.RepoChunks)
	trimmedPhrase := strings.TrimSpace(opts.Phrase)
	qTokens, err := collections.AnalyzeTextWithOptions(spec.Analyzer, spec.Options, opts.Phrase)
	if err != nil || len(qTokens) == 0 {
		return Response{}, false, nil
	}

	uniqueTerms := make([]string, 0, len(qTokens))
	seenTerm := make(map[string]struct{}, len(qTokens))
	for _, tk := range qTokens {
		if _, exists := seenTerm[tk.Term]; !exists {
			seenTerm[tk.Term] = struct{}{}
			uniqueTerms = append(uniqueTerms, tk.Term)
		}
	}

	emptyResp := func() Response {
		return Response{
			Query:     opts.Phrase,
			Mode:      "phrase",
			ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
			Snapshot:  e.currentSnapshot(),
			Stats:     buildResultStats([]Hit{}, 0, 0, 0, false, false),
			Hits:      []Hit{},
		}
	}

	nDocs := float64(idx.docCount)
	avgDL := idx.avgDocLen
	if avgDL <= 0 {
		avgDL = 1.0
	}

	topDirFilter := normalizeTopDirFilter(opts.TopDir)
	extFilter := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(opts.Ext), "."))
	hasFilter := topDirFilter != "" || extFilter != ""

	spans := make([]postingSpan, len(uniqueTerms))
	idfs := make([]float64, len(uniqueTerms))
	for i, term := range uniqueTerms {
		sp, ok := idx.lookupTerm(term)
		if !ok || sp.len == 0 {
			return emptyResp(), true, nil
		}
		spans[i] = sp
		df := float64(sp.len)
		idfs[i] = math.Log(1.0 + (nDocs-df+0.5)/(df+0.5))
	}

	// Sort posting lists rarest-term-first for fast intersection.
	order := make([]int, len(spans))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		return spans[order[i]].len < spans[order[j]].len
	})

	// Only fall back to TreeDB for ultra-broad single-term queries (> 50k postings).
	if len(order) == 1 && !hasFilter && spans[order[0]].len > textHotSingleTermMaxPostings {
		return Response{}, false, nil
	}

	firstIdx := order[0]
	firstSlice := idx.postingSlice(spans[firstIdx])
	firstIDF := idfs[firstIdx]
	cands := make([]scoredDoc, 0, min(len(firstSlice), 4096))
	for _, p := range firstSlice {
		if opts.BodyOnly && p.fieldMask&fieldBitBody == 0 {
			continue
		}
		doc := &idx.docs[p.docID]
		if hasFilter {
			if topDirFilter != "" && doc.topDir != topDirFilter {
				continue
			}
			if extFilter != "" && doc.ext != extFilter {
				continue
			}
		}
		cands = append(cands, scoredDoc{
			docID:     p.docID,
			score:     bm25TermScore(p.tf, doc.docLen, avgDL, firstIDF),
			fieldMask: p.fieldMask,
		})
		if len(order) == 1 && len(cands) > textHotSingleTermMaxPostings {
			return Response{}, false, nil
		}
	}

	for step := 1; step < len(order) && len(cands) > 0; step++ {
		ti := order[step]
		next := idx.postingSlice(spans[ti])
		cands = intersectScoredPostings(cands, next, idx.docs, avgDL, idfs[ti], opts.BodyOnly)
	}

	if len(cands) == 0 {
		return emptyResp(), true, nil
	}

	// Sort all RAM-scored candidates deterministically before any disk/LRU read.
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		di, dj := &idx.docs[cands[i].docID], &idx.docs[cands[j].docID]
		if di.path != dj.path {
			return di.path < dj.path
		}
		if di.startLine != dj.startLine {
			return di.startLine < dj.startLine
		}
		return bytes.Compare(idx.docIDBytes(di), idx.docIDBytes(dj)) < 0
	})

	// Lazily fetch and verify bodies in small batches until we collect topK
	// verified hits plus 1 extra verified hit (for accurate Truncated flag) or
	// exhaust all candidates.
	batchSize := max(topK*4, 32)
	bodies := make([]string, batchSize)
	out := make([]Hit, 0, min(topK, len(cands)))
	seenBodies := make(map[string]int, min(topK, len(cands)))
	parentCounts := make(map[string]int, min(topK, len(cands)))
	omittedCap := 0
	omittedPost := 0
	candidatesEvaluated := 0
	moreAfterTopK := false

	for batchStart := 0; batchStart < len(cands); batchStart += batchSize {
		if len(out) >= topK && moreAfterTopK {
			break
		}
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return Response{}, false, err
			}
		}
		batchEnd := min(batchStart+batchSize, len(cands))
		batch := cands[batchStart:batchEnd]
		batchBodies := bodies[:len(batch)]
		if err := e.fetchHotBodiesBatch(ctx, idx, batch, batchBodies); err != nil {
			return Response{}, false, err
		}

		for i, cand := range batch {
			candidatesEvaluated++
			doc := &idx.docs[cand.docID]
			body := batchBodies[i]
			fields := []hotPhraseField{
				{name: "body", text: body},
				{name: "heading", text: doc.heading},
				{name: "title", text: doc.title},
				{name: "path", text: doc.path},
			}
			info := matchHotPhrase(fields, doc.startLine, trimmedPhrase, qTokens, effSlop, opts.ExactLiteral, spec)
			if !info.matched {
				if opts.ExactLiteral {
					tokInfo := matchHotPhrase(fields, doc.startLine, trimmedPhrase, qTokens, effSlop, false, spec)
					if tokInfo.matched {
						omittedPost++
					}
				}
				continue
			}
			if opts.BodyOnly && !info.bodyMatched {
				omittedPost++
				continue
			}

			var bodyHash string
			if strings.TrimSpace(body) != "" {
				bodyHash = contentBodyHash(body)
				if opts.DedupeContent {
					if prevIdx, exists := seenBodies[bodyHash]; exists {
						if doc.path != "" && out[prevIdx].Path != doc.path {
							out[prevIdx].DuplicatePaths = appendUniqueString(out[prevIdx].DuplicatePaths, doc.path)
						}
						omittedPost++
						continue
					}
				}
			}

			if maxPerParent > 0 {
				pkey := "repo:" + doc.path
				if parentCounts[pkey] >= maxPerParent {
					omittedCap++
					continue
				}
				if len(out) >= topK {
					moreAfterTopK = true
					if opts.DedupeContent {
						continue
					}
					break
				}
				parentCounts[pkey]++
			} else if len(out) >= topK {
				moreAfterTopK = true
				if opts.DedupeContent {
					continue
				}
				break
			}

			score := cand.score
			if score <= 0 {
				score = 0.001
			}
			idStr := string(idx.docIDBytes(doc))
			h := Hit{
				ID:           idStr,
				Source:       "repo",
				Rank:         len(out) + 1,
				Score:        score,
				ScoreKind:    "text_bm25",
				Title:        doc.title,
				Path:         doc.path,
				Ext:          doc.ext,
				Lang:         doc.lang,
				Heading:      doc.heading,
				StartLine:    doc.startLine,
				EndLine:      doc.endLine,
				ChunkOrdinal: chunkOrdinalPtr(doc.chunkOrdinal, doc.chunkCount, idStr),
				ChunkCount:   doc.chunkCount,
				UpdatedAt:    formatUnix(doc.updatedAt),
				contentHash:  bodyHash,
			}
			if len(info.matchFields) > 0 {
				h.MatchFields = info.matchFields
			}
			if info.matchLine > 0 {
				h.MatchLine = info.matchLine
				h.MatchEndLine = info.matchEndLine
			}
			if info.matchExcerpt != "" {
				h.MatchExcerpt = info.matchExcerpt
			}
			if info.snippet != "" {
				h.Snippet = info.snippet
			} else {
				snip, terms := extractSnippet(body, opts.Phrase, spec.Analyzer, spec.Options)
				h.Snippet = snip
				if len(h.MatchedTerms) == 0 {
					h.MatchedTerms = terms
				}
			}
			if len(h.MatchedTerms) == 0 {
				h.MatchedTerms = uniqueTerms
			}
			if bodyHash != "" {
				seenBodies[bodyHash] = len(out)
			}
			out = append(out, h)
		}
	}

	resp := Response{
		Query:     opts.Phrase,
		Mode:      "phrase",
		ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
		Snapshot:  e.currentSnapshot(),
		Stats:     buildResultStats(out, candidatesEvaluated, omittedCap, omittedPost, moreAfterTopK, false),
		Hits:      out,
	}
	return resp, true, nil
}
