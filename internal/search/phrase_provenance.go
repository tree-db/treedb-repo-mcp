package search

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/buger/jsonparser"
	"github.com/zeebo/xxh3"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const phrasePositionMatchBudget = 4096

var errPhraseSpanFound = errors.New("phrase span found")

// findTokenizedPhraseSpan matches queryTokens in order against text using
// the collection's persisted analyzer tokenization and cumulative slop semantics
// (enforcing documentGap >= expectedGap and cumulative excess gap <= slop).
func findTokenizedPhraseSpan(text string, queryTokens []collections.TextToken, slop int, analyzer collections.TextAnalyzer, analyzerOpts *collections.TextAnalyzerOptions) (startByte, endByte int, ok bool) {
	if len(queryTokens) == 0 || text == "" {
		return 0, 0, false
	}
	if slop < 0 {
		slop = 0
	}
	if len(queryTokens) == 1 {
		want := queryTokens[0].Term
		var found bool
		err := collections.AnalyzeTextToSinkWithOptions(analyzer, analyzerOpts, text, collections.TextTokenSinkFunc(func(dt collections.TextToken) error {
			if dt.Term == want {
				startByte = dt.StartOffset
				endByte = dt.EndOffset
				found = true
				return errPhraseSpanFound
			}
			return nil
		}))
		if err != nil && !errors.Is(err, errPhraseSpanFound) {
			return 0, 0, false
		}
		if found {
			return startByte, endByte, true
		}
		return 0, 0, false
	}
	var want map[string]struct{}
	if len(queryTokens) > 8 {
		want = make(map[string]struct{}, len(queryTokens))
		for _, qt := range queryTokens {
			want[qt.Term] = struct{}{}
		}
	}
	var docTokens []collections.TextToken
	// Track each original token index (including filtered-out non-query tokens)
	// so matchPhraseFrom preserves exact pre-W25 phrasePositionMatchBudget
	// accounting: skipped non-query tokens inside a candidate slop window still
	// consume steps against the 4,096-step budget.
	var docTokenIdx []int
	rawIdx := 0
	err := collections.AnalyzeTextToSinkWithOptions(analyzer, analyzerOpts, text, collections.TextTokenSinkFunc(func(dt collections.TextToken) error {
		idx := rawIdx
		rawIdx++
		if want != nil {
			if _, ok := want[dt.Term]; !ok {
				return nil
			}
		} else {
			matched := false
			for _, qt := range queryTokens {
				if dt.Term == qt.Term {
					matched = true
					break
				}
			}
			if !matched {
				return nil
			}
		}
		docTokens = append(docTokens, dt)
		docTokenIdx = append(docTokenIdx, idx)
		return nil
	}))
	if err != nil || rawIdx < len(queryTokens) || len(docTokens) < len(queryTokens) {
		return 0, 0, false
	}
	first := queryTokens[0].Term
	steps := 0
	for i := 0; i < len(docTokens); i++ {
		if steps >= phrasePositionMatchBudget {
			break
		}
		if docTokens[i].Term != first {
			continue
		}
		if endOffset, matched := matchPhraseFromFiltered(docTokens, docTokenIdx, rawIdx, i, queryTokens, 1, 0, slop, &steps); matched {
			return docTokens[i].StartOffset, endOffset, true
		}
	}
	return 0, 0, false
}

// matchPhraseFromFiltered matches queryTokens[qi:] over filtered docTokens
// while accounting for every original token index (including filtered-out
// non-query tokens) against phrasePositionMatchBudget.
func matchPhraseFromFiltered(docTokens []collections.TextToken, docTokenIdx []int, totalRawTokens int, prevIdx int, queryTokens []collections.TextToken, qi int, usedSlop int, maxSlop int, steps *int) (int, bool) {
	if qi >= len(queryTokens) {
		return docTokens[prevIdx].EndOffset, true
	}
	wantGap := queryTokens[qi].Position - queryTokens[qi-1].Position
	if wantGap < 1 {
		wantGap = 1
	}
	prevPos := docTokens[prevIdx].Position
	prevRaw := docTokenIdx[prevIdx]
	wantTerm := queryTokens[qi].Term
	maxAllowed := wantGap + (maxSlop - usedSlop)
	for j := prevIdx + 1; j < len(docTokens); j++ {
		gap := docTokens[j].Position - prevPos
		// Account for filtered-out tokens strictly between prevRaw and docTokenIdx[j].
		// When gap <= maxAllowed+1, every skipped token has position <= prevPos+maxAllowed
		// and was visited by the reference loop before reaching docTokens[j]. When
		// gap > maxAllowed+1, the reference loop breaks as soon as a token exceeds
		// maxAllowed, so cap the skipped charge at maxAllowed+1.
		skipped := docTokenIdx[j] - prevRaw - 1
		if skipped > 0 {
			charge := skipped
			if gap > maxAllowed+1 && charge > maxAllowed+1 {
				charge = maxAllowed + 1
			}
			if *steps+charge >= phrasePositionMatchBudget {
				*steps = phrasePositionMatchBudget
				return 0, false
			}
			*steps += charge
		}
		prevRaw = docTokenIdx[j]
		if gap > maxAllowed {
			// When we already charged a capped skipped break above, only charge
			// this token itself if skipped wasn't already capped past the break.
			if skipped <= maxAllowed+1 {
				if *steps >= phrasePositionMatchBudget {
					return 0, false
				}
				*steps++
			}
			break
		}
		if *steps >= phrasePositionMatchBudget {
			return 0, false
		}
		*steps++
		if gap < wantGap {
			continue
		}
		if docTokens[j].Term != wantTerm {
			continue
		}
		stepSlop := gap - wantGap
		if endOffset, ok := matchPhraseFromFiltered(docTokens, docTokenIdx, totalRawTokens, j, queryTokens, qi+1, usedSlop+stepSlop, maxSlop, steps); ok {
			return endOffset, true
		}
	}
	// If the loop reached the end of docTokens without breaking on maxSlop,
	// charge trailing filtered-out tokens bounded by maxAllowed+1 so a long
	// non-matching suffix cannot over-charge past the slop break point.
	if prevIdx+1 == len(docTokens) || (len(docTokens) > 0 && docTokens[len(docTokens)-1].Position-prevPos <= maxAllowed) {
		if trailing := totalRawTokens - 1 - prevRaw; trailing > 0 {
			if trailing > maxAllowed+1 {
				trailing = maxAllowed + 1
			}
			if *steps+trailing >= phrasePositionMatchBudget {
				*steps = phrasePositionMatchBudget
			} else {
				*steps += trailing
			}
		}
	}
	return 0, false
}

// matchPhraseFrom recursively searches docTokens starting after prevIdx for
// queryTokens[qi:], enforcing exact minimum position gaps, cumulative slop, and
// a bounded recursion step budget matching TreeDB's textV2OrderedPositionsMatchFrom.
func matchPhraseFrom(docTokens []collections.TextToken, prevIdx int, queryTokens []collections.TextToken, qi int, usedSlop int, maxSlop int, steps *int) (int, bool) {
	if qi >= len(queryTokens) {
		return docTokens[prevIdx].EndOffset, true
	}
	wantGap := queryTokens[qi].Position - queryTokens[qi-1].Position
	if wantGap < 1 {
		wantGap = 1
	}
	prevPos := docTokens[prevIdx].Position
	wantTerm := queryTokens[qi].Term
	for j := prevIdx + 1; j < len(docTokens); j++ {
		if *steps >= phrasePositionMatchBudget {
			return 0, false
		}
		*steps++
		gap := docTokens[j].Position - prevPos
		if gap < wantGap {
			continue
		}
		stepSlop := gap - wantGap
		if usedSlop+stepSlop > maxSlop {
			break
		}
		if docTokens[j].Term != wantTerm {
			continue
		}
		if endOffset, ok := matchPhraseFrom(docTokens, j, queryTokens, qi+1, usedSlop+stepSlop, maxSlop, steps); ok {
			return endOffset, true
		}
	}
	return 0, false
}

// findExactSingleLineLiteral performs a case-insensitive exact substring search
// restricted to a single source line (never matching across '\n').
func findExactSingleLineLiteral(text, phrase string) (startByte, endByte int, ok bool) {
	needle := strings.ToLower(strings.TrimSpace(phrase))
	if needle == "" || strings.ContainsAny(needle, "\r\n") || text == "" {
		return 0, 0, false
	}
	offset := 0
	for offset <= len(text) {
		nl := strings.IndexByte(text[offset:], '\n')
		var line string
		var nextOffset int
		if nl < 0 {
			line = text[offset:]
			nextOffset = len(text) + 1
		} else {
			line = text[offset : offset+nl]
			nextOffset = offset + nl + 1
		}
		lowerLine := strings.ToLower(line)
		if idx := strings.Index(lowerLine, needle); idx >= 0 {
			prefixRunes := utf8.RuneCountInString(lowerLine[:idx])
			needleRunes := utf8.RuneCountInString(needle)
			origStart := runeIndexToByteOffset(line, prefixRunes)
			origEnd := runeIndexToByteOffset(line, prefixRunes+needleRunes)
			if origStart >= 0 && origEnd >= origStart && offset+origEnd <= len(text) {
				return offset + origStart, offset + origEnd, true
			}
		}
		offset = nextOffset
	}
	return 0, 0, false
}

func runeIndexToByteOffset(s string, targetRune int) int {
	if targetRune <= 0 {
		return 0
	}
	count := 0
	for idx := range s {
		if count == targetRune {
			return idx
		}
		count++
	}
	return len(s)
}

func buildCenteredSnippet(text string, startByte, endByte int, windowRunes int) string {
	if windowRunes <= 0 {
		windowRunes = 240
	}
	if startByte < 0 {
		startByte = 0
	}
	if startByte > len(text) {
		startByte = len(text)
	}
	if endByte > len(text) {
		endByte = len(text)
	}
	if endByte < startByte {
		endByte = startByte
	}
	prefixRunes := []rune(text[:startByte])
	matchText := text[startByte:endByte]
	suffixRunes := []rune(text[endByte:])
	matchLen := utf8.RuneCountInString(matchText)
	half := (windowRunes - matchLen) / 2
	if half < 40 {
		half = 40
	}
	var sb strings.Builder
	if len(prefixRunes) > half {
		sb.WriteString("...")
		sb.WriteString(string(prefixRunes[len(prefixRunes)-half:]))
	} else {
		sb.WriteString(string(prefixRunes))
	}
	sb.WriteString("**")
	sb.WriteString(matchText)
	sb.WriteString("**")
	if len(suffixRunes) > half {
		sb.WriteString(string(suffixRunes[:half]))
		sb.WriteString("...")
	} else {
		sb.WriteString(string(suffixRunes))
	}
	return strings.TrimSpace(sb.String())
}

const maxPhraseMatchLines = 8

// countExactSingleLineLiterals counts all non-overlapping case-insensitive
// single-line occurrences of phrase in text and collects up to maxLines
// distinct 1-based line numbers (when chunkStartLine > 0).
func countExactSingleLineLiterals(text, phrase string, chunkStartLine, maxLines int) (int, []int) {
	needle := strings.ToLower(strings.TrimSpace(phrase))
	if needle == "" || strings.ContainsAny(needle, "\r\n") || text == "" {
		return 0, nil
	}
	count := 0
	var lines []int
	lastLine := 0
	lineNum := chunkStartLine
	offset := 0
	for offset <= len(text) {
		nl := strings.IndexByte(text[offset:], '\n')
		var line string
		var nextOffset int
		if nl < 0 {
			line = text[offset:]
			nextOffset = len(text) + 1
		} else {
			line = text[offset : offset+nl]
			nextOffset = offset + nl + 1
		}
		lowerLine := strings.ToLower(line)
		pos := 0
		for pos <= len(lowerLine)-len(needle) {
			idx := strings.Index(lowerLine[pos:], needle)
			if idx < 0 {
				break
			}
			count++
			if chunkStartLine > 0 && maxLines > 0 && lineNum != lastLine && len(lines) < maxLines {
				lines = append(lines, lineNum)
				lastLine = lineNum
			}
			pos += idx + len(needle)
		}
		offset = nextOffset
		lineNum++
	}
	return count, lines
}

// countTokenizedPhraseMatches counts non-overlapping tokenized phrase matches
// in text (bounded by phrasePositionMatchBudget) and collects up to maxLines
// distinct 1-based line numbers (when chunkStartLine > 0).
func countTokenizedPhraseMatches(text string, queryTokens []collections.TextToken, slop int, analyzer collections.TextAnalyzer, analyzerOpts *collections.TextAnalyzerOptions, chunkStartLine, maxLines int) (int, []int) {
	if len(queryTokens) == 0 || text == "" {
		return 0, nil
	}
	if slop < 0 {
		slop = 0
	}
	docTokens, err := collections.AnalyzeTextWithOptions(analyzer, analyzerOpts, text)
	if err != nil || len(docTokens) < len(queryTokens) {
		return 0, nil
	}
	count := 0
	var lines []int
	lastLine := 0
	recordOffset := func(startByte int) {
		count++
		if chunkStartLine > 0 && maxLines > 0 && len(lines) < maxLines && startByte >= 0 && startByte <= len(text) {
			ln := chunkStartLine + strings.Count(text[:startByte], "\n")
			if ln != lastLine {
				lines = append(lines, ln)
				lastLine = ln
			}
		}
	}
	if len(queryTokens) == 1 {
		want := queryTokens[0].Term
		for _, dt := range docTokens {
			if dt.Term == want {
				recordOffset(dt.StartOffset)
			}
		}
		return count, lines
	}
	first := queryTokens[0].Term
	steps := 0
	for i := 0; i < len(docTokens); i++ {
		if steps >= phrasePositionMatchBudget {
			break
		}
		if docTokens[i].Term != first {
			continue
		}
		if endOffset, matched := matchPhraseFrom(docTokens, i, queryTokens, 1, 0, slop, &steps); matched {
			recordOffset(docTokens[i].StartOffset)
			// Advance past the matched span to avoid overlapping recounts.
			for i+1 < len(docTokens) && docTokens[i+1].StartOffset < endOffset {
				i++
			}
		}
	}
	return count, lines
}

type phraseMatchInfo struct {
	matched      bool
	exactMatched bool
	bodyMatched  bool
	matchFields  []string
	matchLine    int
	matchEndLine int
	matchCount   int
	matchLines   []int
	matchExcerpt string
	snippet      string
}

func analyzePhraseMatch(fields []struct{ name, text string }, chunkStartLine int, phrase string, slop int, exactLiteral bool, analyzer collections.TextAnalyzer, analyzerOpts *collections.TextAnalyzerOptions) phraseMatchInfo {
	var info phraseMatchInfo
	var qTokens []collections.TextToken
	if !exactLiteral {
		qTokens, _ = collections.AnalyzeTextWithOptions(analyzer, analyzerOpts, phrase)
	}
	for _, f := range fields {
		if strings.TrimSpace(f.text) == "" {
			continue
		}
		sb, eb, exactOK := findExactSingleLineLiteral(f.text, phrase)
		ok := exactOK
		if !ok && !exactLiteral {
			sb, eb, ok = findTokenizedPhraseSpan(f.text, qTokens, slop, analyzer, analyzerOpts)
		}
		if !ok {
			continue
		}
		info.matched = true
		if exactOK {
			info.exactMatched = true
		}
		info.matchFields = append(info.matchFields, f.name)
		if f.name == "body" {
			info.bodyMatched = true
			info.matchExcerpt = f.text[sb:eb]
			info.snippet = buildCenteredSnippet(f.text, sb, eb, 240)
			if chunkStartLine > 0 {
				info.matchLine = chunkStartLine + strings.Count(f.text[:sb], "\n")
				info.matchEndLine = chunkStartLine + strings.Count(f.text[:eb], "\n")
			}
			var cnt int
			var lines []int
			if exactOK {
				cnt, lines = countExactSingleLineLiterals(f.text, phrase, chunkStartLine, maxPhraseMatchLines)
			} else {
				cnt, lines = countTokenizedPhraseMatches(f.text, qTokens, slop, analyzer, analyzerOpts, chunkStartLine, maxPhraseMatchLines)
			}
			if cnt > 1 {
				info.matchCount = cnt
				info.matchLines = lines
			}
		} else if info.matchExcerpt == "" {
			info.matchExcerpt = f.text[sb:eb]
		}
	}
	return info
}

func formatXXH3Hex128(sum xxh3.Uint128) string {
	raw := sum.Bytes()
	var hexBuf [32]byte
	hex.Encode(hexBuf[:], raw[:])
	return string(hexBuf[:])
}

func contentBodyHash(body string) string {
	norm := strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	return formatXXH3Hex128(xxh3.HashString128(norm))
}

// normalizeSafeRelPath cleans a caller-supplied repo-relative path and reports
// whether it stays lexically within the repository root.
func normalizeSafeRelPath(rawPath string) (string, bool) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return "", false
	}
	norm := filepath.ToSlash(filepath.Clean(strings.ReplaceAll(trimmed, `\`, "/")))
	if norm == "." || norm == ".." || strings.HasPrefix(norm, "../") || strings.HasPrefix(norm, "/") {
		return "", false
	}
	return norm, true
}

// classifyUnindexedFile explains why a path returned zero chunks from repo_chunks.
func classifyUnindexedFile(cfg config.Config, rawPath string) (status, skipReason, detail string) {
	return classifyUnindexedFileWithStore(nil, cfg, rawPath)
}

// classifyUnindexedFileWithStore explains why a path returned zero chunks from
// repo_chunks, consulting st.RepoFilesMeta when available for PDF extraction
// diagnostics (such as scanned_no_text or extractor_unavailable).
// It confines filesystem inspection to cfg.RepoDir via os.OpenRoot and checks
// every path component with Lstat so symlinked parent directories cannot escape
// the repository root.
func classifyUnindexedFileWithStore(st *store.Store, cfg config.Config, rawPath string) (status, skipReason, detail string) {
	norm, ok := normalizeSafeRelPath(rawPath)
	if !ok {
		return "excluded", "invalid_path", "path must be relative within repository root"
	}
	parts := strings.Split(norm, "/")
	for _, p := range parts {
		if p == ".git" {
			return "excluded", "excluded_dir", ".git metadata directory is excluded from indexing"
		}
	}
	if strings.TrimSpace(cfg.RepoDir) == "" {
		return "not_found", "not_found", "repository directory is not configured"
	}
	realRoot, err := filepath.EvalSymlinks(cfg.RepoDir)
	if err != nil {
		return "not_found", "not_found", "cannot resolve repository root"
	}
	root, err := os.OpenRoot(realRoot)
	if err != nil {
		return "not_found", "not_found", "cannot open repository root"
	}
	defer func() { _ = root.Close() }()

	// Walk every component with Lstat inside root so symlinked intermediate
	// directories are rejected rather than traversed.
	cur := ""
	var info os.FileInfo
	for idx, seg := range parts {
		if idx == 0 {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		st, statErr := root.Lstat(filepath.FromSlash(cur))
		if statErr != nil {
			if os.IsNotExist(statErr) {
				return "not_found", "not_found", "path does not exist in repository checkout"
			}
			return "excluded", "stat_error", statErr.Error()
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return "excluded", "symlink_or_non_regular", "path or parent directory is a symlink"
		}
		if idx < len(parts)-1 && !st.IsDir() {
			return "not_found", "not_found", "parent path component is not a directory"
		}
		info = st
	}
	if info == nil || !info.Mode().IsRegular() {
		return "excluded", "symlink_or_non_regular", "path is not a regular file"
	}

	// Mirror ingest.listRepoFiles path-selection exclusions before checking
	// eligibility: ask git directly so both subdir git worktrees and non-git
	// directories containing a stray ".git" entry behave identically to ingest.
	if inGitRepo, ignored := gitIgnoreStatus(realRoot, norm); inGitRepo {
		if ignored {
			return "excluded", "gitignored", "path is ignored by .gitignore and excluded from indexing"
		}
	} else {
		for _, p := range parts[:len(parts)-1] {
			if p == "node_modules" || p == ".venv" || p == "__pycache__" {
				return "excluded", "excluded_dir", fmt.Sprintf("directory %q is excluded from indexing", p)
			}
		}
	}

	ext, lang, include, classReason := cfg.ClassifyRepoFile(norm)
	if !include {
		reason := classReason
		switch classReason {
		case "excluded_default", "excluded_ext", "unsupported_ext":
			reason = "excluded_extension"
		}
		if ext != "" {
			return "excluded", reason, fmt.Sprintf("extension .%s is excluded (%s); read the file directly or via git show", ext, classReason)
		}
		return "excluded", reason, fmt.Sprintf("file is excluded by ingest policy (%s)", classReason)
	}

	if lang == "pdf" {
		maxDoc := cfg.EffectiveMaxDocBytes()
		if maxDoc > 0 && info.Size() > maxDoc {
			return "excluded", "too_large", fmt.Sprintf("pdf size %d exceeds max_doc_bytes %d", info.Size(), maxDoc)
		}
		if info.Size() == 0 {
			return "excluded", "empty_or_binary", "file is empty"
		}
		f, openErr := root.Open(filepath.FromSlash(norm))
		if openErr != nil {
			return "excluded", "read_error", openErr.Error()
		}
		defer func() { _ = f.Close() }()
		fInfo, fStatErr := f.Stat()
		if fStatErr != nil || !os.SameFile(info, fInfo) {
			return "excluded", "symlink_or_non_regular", "file changed or resolved to different object during open"
		}
		if st != nil && st.RepoFilesMeta != nil {
			if metaRaw, metaErr := doccodec.GetJSON(st.RepoFilesMeta, []byte(store.EncodeParentID(norm))); metaErr == nil && len(metaRaw) > 0 {
				var quality, skipped, metaSHA string
				var metaSize int64
				var hasMetaSize bool
				var scratch []byte
				_ = jsoncodec.DecodeObject(metaRaw, func(key, val []byte, dt jsonparser.ValueType) error {
					switch string(key) {
					case "extraction_quality":
						quality, _ = jsoncodec.String(val, dt, &scratch)
					case "skipped_reason":
						skipped, _ = jsoncodec.String(val, dt, &scratch)
					case "sha256":
						metaSHA, _ = jsoncodec.String(val, dt, &scratch)
					case "size_bytes":
						if n, err := jsoncodec.Int64(val, dt); err == nil {
							metaSize = n
							hasMetaSize = true
						}
					}
					return nil
				})
				metaFresh := true
				if hasMetaSize && metaSize != fInfo.Size() {
					metaFresh = false
				}
				if metaFresh && metaSHA != "" {
					h := sha256.New()
					n, copyErr := io.Copy(h, io.LimitReader(f, fInfo.Size()+1))
					if copyErr != nil {
						return "excluded", "read_error", copyErr.Error()
					}
					if n != fInfo.Size() || hex.EncodeToString(h.Sum(nil)) != metaSHA {
						metaFresh = false
					}
				}
				if !metaFresh {
					return "unindexed", "not_indexed_yet", "eligible PDF changed on disk since last sync; run sync_now"
				}
				switch {
				case quality == "scanned_no_text" || skipped == "scanned_no_text":
					return "excluded", "scanned_no_text", "PDF contains no extractable text (scanned document; OCR required)"
				case quality == "truncated_no_text" || skipped == "truncated_no_text":
					return "excluded", "truncated_no_text", "PDF exceeded extraction limits before any text was found (increase pdf_max_pages or pdf_max_extracted_bytes)"
				case quality == "extractor_unavailable" || skipped == "extractor_unavailable":
					return "excluded", "extractor_unavailable", "PDF extractor unavailable (lit_required)"
				case quality == "corrupt_pdf" || skipped == "corrupt_pdf":
					return "excluded", "corrupt_pdf", "PDF is corrupt or unreadable"
				case quality == "extract_error" || skipped == "extract_error":
					return "excluded", "extract_error", "PDF extraction failed"
				}
			}
		}
		return "unindexed", "not_indexed_yet", "eligible PDF exists on disk but is not in the current index snapshot; run sync_now"
	}

	if cfg.MaxFileBytes > 0 && info.Size() > cfg.MaxFileBytes {
		return "excluded", "too_large", fmt.Sprintf("file size %d exceeds max_file_bytes %d", info.Size(), cfg.MaxFileBytes)
	}
	if info.Size() == 0 {
		return "excluded", "empty_or_binary", "file is empty"
	}

	f, openErr := root.Open(filepath.FromSlash(norm))
	if openErr != nil {
		return "excluded", "read_error", openErr.Error()
	}
	defer func() { _ = f.Close() }()
	fInfo, fStatErr := f.Stat()
	if fStatErr != nil || !os.SameFile(info, fInfo) {
		return "excluded", "symlink_or_non_regular", "file changed or resolved to different object during open"
	}
	buf := make([]byte, 4096)
	n, readErr := io.ReadFull(f, buf)
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		return "excluded", "read_error", readErr.Error()
	}
	sample := buf[:n]
	if config.LooksBinary(sample) {
		return "excluded", "empty_or_binary", "file appears binary"
	}
	// Only treat whitespace-only as empty when the entire file fit in the sample.
	if info.Size() <= int64(len(buf)) && len(strings.TrimSpace(string(sample))) == 0 {
		return "excluded", "empty_or_binary", "file is whitespace-only"
	}

	return "unindexed", "not_indexed_yet", "eligible file exists on disk but is not in the current index snapshot; run sync_now or read via git show"
}

// gitIgnoreStatus reports whether repoRoot is inside a valid git worktree and,
// if so, whether relPath is ignored by git ignore rules.
// `git check-ignore -q` exits 0 when ignored, 1 when not ignored inside a git
// repo, and 128 when not inside a git worktree.
func gitIgnoreStatus(repoRoot, relPath string) (inGitRepo bool, ignored bool) {
	cmd := exec.Command("git", "-C", repoRoot, "check-ignore", "-q", "--", relPath)
	err := cmd.Run()
	if err == nil {
		return true, true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return true, false
	}
	return false, false
}
