package ingest

import (
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/snissn/gomap/TreeDB/collections/chunking"

	"github.com/snissn/treedb-repo-mcp/internal/config"
	"github.com/snissn/treedb-repo-mcp/internal/ingest/extract"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// DocCitationsVersion tracks the extraction schema/logic version on RepoFileMeta
	// so existing stores cleanly backfill doc_edges + doc_outlines.doc_ids.
	DocCitationsVersion = "v2"

	// MaxDocEdgesPerDocument caps outgoing citation edges stored per document.
	MaxDocEdgesPerDocument = 512

	// MaxDocEdgeExcerptRunes bounds the persisted context excerpt per edge.
	MaxDocEdgeExcerptRunes = 160

	DocEdgeKindArXiv = "cites_arxiv"
	DocEdgeKindDOI   = "cites_doi"
	DocEdgeKindRFC   = "cites_rfc"
	DocEdgeKindPath  = "cites_path"
)

// DocEdgeRecord is persisted in TreeDB's doc_edges collection (TemplateV1)
// with deterministic child ID chunking.ChildDocumentID(parentID, i).
type DocEdgeRecord struct {
	ChunkParent   string `json:"chunk_parent"`
	SourcePath    string `json:"source_path"`
	TargetKey     string `json:"target_key"`
	Kind          string `json:"kind"`
	Page          int    `json:"page,omitempty"`
	Excerpt       string `json:"excerpt,omitempty"`
	TargetMissing bool   `json:"target_missing,omitempty"`
}

// DocCitationPage provides one 1-based page of text for citation extraction.
type DocCitationPage struct {
	PageNum int
	Text    string
}

type pendingDocEdge struct {
	id     []byte
	docRaw []byte
}

var (
	reFilenameArXiv = regexp.MustCompile(`(?i)(?:^|[^0-9a-zA-Z])(?:arxiv[-_:]?)?(\d{4}\.\d{4,5})(?:v\d+)?(?:\.[^./]+)?$`)
	reFilenameRFC   = regexp.MustCompile(`(?i)(?:^|[^0-9a-zA-Z])rfc[-_]?0*([1-9]\d{0,4})(?:\.[^./]+)?$`)

	reArXivCite   = regexp.MustCompile(`(?i)(?:\barxiv\s*:\s*|\barxiv\.org/(?:abs|pdf)/)(\d{4}\.\d{4,5})(?:v\d+)?(?:\.pdf)?\b`)
	reArXivStamp  = regexp.MustCompile(`(?i)\barxiv\s*:\s*(\d{4}\.\d{4,5})(?:v\d+)?\s*\[[a-z\-]+(?:\.[a-z\-]+)?\]`)
	reDOICite     = regexp.MustCompile(`(?i)(?:\bdoi\s*:\s*|\bhttps?://(?:dx\.)?doi\.org/|\b)(10\.\d{4,9}/[^\s<>"{}|\\^` + "`" + `]+)`)
	reRFCCite     = regexp.MustCompile(`(?i)(?:\brfc[\s\-:]?0*([1-9]\d{0,4})\b|\b(?:datatracker\.ietf\.org/doc/html|rfc-editor\.org/rfc)/rfc0*([1-9]\d{0,4})\b)`)
	reRFCHeader   = regexp.MustCompile(`(?i)(?:^\s*(?:#+\s*)?(?:request\s+for\s+comments\s*:\s*|rfc[\s\-:]+)|^\s*rfc\s*:\s*)0*([1-9]\d{0,4})\b`)
	reRFCTitle    = regexp.MustCompile(`(?i)\b(?:request\s+for\s+comments\s*:\s*|rfc[\s\-]?)0*([1-9]\d{0,4})\b`)
	reMarkdownLnk = regexp.MustCompile(`\[[^\]]*\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)
	reLaTeXRef    = regexp.MustCompile(`\\(input|include|bibliography|href)\{([^}]+)\}`)
	rePlainDocRef = regexp.MustCompile(`(?i)(?:^|[\s(\["'])(\.{0,2}/?(?:[a-zA-Z0-9_.\-]+/)*[a-zA-Z0-9_.\-]+\.(?:pdf|md|markdown|tex|docx|xlsx|pptx|html|htm|epub))`)
)

// shouldExtractDocCitationsForTextFile reports whether a non-PDF/non-rich-doc
// file should run document citation extraction. Ordinary code files and git
// repositories return false so code repos incur zero citation overhead.
func shouldExtractDocCitationsForTextFile(cfg config.Config, ext, lang string) bool {
	if !cfg.IsCorpus() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case "md", "markdown", "tex", "latex":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "markdown", "tex", "latex":
		return true
	}
	return false
}

// DocCitationPagesFromExtracted builds DocCitationPage slices from an ExtractedDoc.
func DocCitationPagesFromExtracted(doc *extract.ExtractedDoc) []DocCitationPage {
	if doc == nil || len(doc.Pages) == 0 {
		return nil
	}
	pages := make([]DocCitationPage, 0, len(doc.Pages))
	for i, p := range doc.Pages {
		pn := p.PageNum
		if pn <= 0 {
			pn = i + 1
		}
		if strings.TrimSpace(p.Text) == "" {
			continue
		}
		pages = append(pages, DocCitationPage{
			PageNum: pn,
			Text:    p.Text,
		})
	}
	return pages
}

// ExtractDocCitations extracts canonical self-identifiers (DocIDs) from the
// filename, title, and page-1 header, plus deduplicated, bounded outgoing
// citation edges across all pages (excluding self-citations and rejecting
// path traversals).
func ExtractDocCitations(sourcePath, docTitle string, pages []DocCitationPage) ([]string, []DocEdgeRecord) {
	normSource := normalizeCorpusRelPath(sourcePath)
	if normSource == "" {
		return nil, nil
	}

	page1 := ""
	if len(pages) > 0 {
		minPage := pages[0].PageNum
		page1 = pages[0].Text
		for _, p := range pages[1:] {
			if p.PageNum > 0 && (minPage <= 0 || p.PageNum < minPage) {
				minPage = p.PageNum
				page1 = p.Text
			}
		}
	}

	selfIDs := extractSelfDocIDs(normSource, docTitle, page1)
	selfSet := make(map[string]struct{}, len(selfIDs))
	for _, id := range selfIDs {
		selfSet[id] = struct{}{}
	}

	type edgeKey struct {
		target string
		kind   string
	}
	seen := make(map[edgeKey]DocEdgeRecord)

	addEdge := func(targetKey, kind string, pageNum int, text string, matchStart, matchEnd int) {
		if targetKey == "" || kind == "" {
			return
		}
		if _, isSelf := selfSet[targetKey]; isSelf {
			return
		}
		if kind == DocEdgeKindPath && targetKey == normSource {
			return
		}
		if pageNum <= 0 {
			pageNum = 1
		}
		k := edgeKey{target: targetKey, kind: kind}
		if prev, exists := seen[k]; exists {
			if pageNum >= prev.Page {
				return
			}
		}
		seen[k] = DocEdgeRecord{
			SourcePath: normSource,
			TargetKey:  targetKey,
			Kind:       kind,
			Page:       pageNum,
			Excerpt:    extractCitationExcerpt(text, matchStart, matchEnd),
		}
	}

	// Sort pages in ascending pageNum order so earliest-page wins naturally.
	ordered := make([]DocCitationPage, len(pages))
	copy(ordered, pages)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].PageNum < ordered[j].PageNum
	})

	for idx, p := range ordered {
		text := sanitizeUTF8(p.Text)
		if strings.TrimSpace(text) == "" {
			continue
		}
		pageNum := p.PageNum
		if pageNum <= 0 {
			pageNum = idx + 1
		}

		// 1. arXiv citations
		for _, m := range reArXivCite.FindAllStringSubmatchIndex(text, -1) {
			rawID := text[m[2]:m[3]]
			if canon, ok := canonicalizeArXivID(rawID); ok {
				addEdge(canon, DocEdgeKindArXiv, pageNum, text, m[0], m[1])
			}
		}

		// 2. DOI citations
		for _, m := range reDOICite.FindAllStringSubmatchIndex(text, -1) {
			rawDOI := text[m[2]:m[3]]
			if canon, ok := canonicalizeDOI(rawDOI); ok {
				addEdge(canon, DocEdgeKindDOI, pageNum, text, m[0], m[1])
			}
		}

		// 3. RFC citations
		for _, m := range reRFCCite.FindAllStringSubmatchIndex(text, -1) {
			var rawNum string
			if m[2] >= 0 && m[3] > m[2] {
				rawNum = text[m[2]:m[3]]
			} else if m[4] >= 0 && m[5] > m[4] {
				rawNum = text[m[4]:m[5]]
			}
			if canon, ok := canonicalizeRFC(rawNum); ok {
				addEdge(canon, DocEdgeKindRFC, pageNum, text, m[0], m[1])
			}
		}

		// 4. Relative path citations: Markdown links, LaTeX includes, and plain relative doc refs.
		for _, m := range reMarkdownLnk.FindAllStringSubmatchIndex(text, -1) {
			rawTarget := text[m[2]:m[3]]
			if rel, ok := resolveCitedPath(normSource, rawTarget); ok {
				addEdge(rel, DocEdgeKindPath, pageNum, text, m[0], m[1])
			}
		}
		for _, m := range reLaTeXRef.FindAllStringSubmatchIndex(text, -1) {
			cmd := strings.ToLower(text[m[2]:m[3]])
			rawArg := text[m[4]:m[5]]
			for _, part := range strings.Split(rawArg, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				if path.Ext(part) == "" {
					switch cmd {
					case "input", "include":
						part += ".tex"
					case "bibliography":
						part += ".bib"
					}
				}
				if rel, ok := resolveCitedPath(normSource, part); ok {
					addEdge(rel, DocEdgeKindPath, pageNum, text, m[0], m[1])
				}
			}
		}
		for _, m := range rePlainDocRef.FindAllStringSubmatchIndex(text, -1) {
			if tokenLooksLikeURLOrEmail(text, m[2], m[3]) {
				continue
			}
			rawTarget := text[m[2]:m[3]]
			if rel, ok := resolveCitedPath(normSource, rawTarget); ok {
				addEdge(rel, DocEdgeKindPath, pageNum, text, m[2], m[3])
			}
		}
	}

	if len(seen) == 0 {
		return selfIDs, nil
	}

	edges := make([]DocEdgeRecord, 0, len(seen))
	for _, e := range seen {
		edges = append(edges, e)
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].Page != edges[j].Page {
			return edges[i].Page < edges[j].Page
		}
		if edges[i].Kind != edges[j].Kind {
			return edges[i].Kind < edges[j].Kind
		}
		return edges[i].TargetKey < edges[j].TargetKey
	})
	if len(edges) > MaxDocEdgesPerDocument {
		edges = edges[:MaxDocEdgesPerDocument]
	}
	return selfIDs, edges
}

// ExtractExternalDocCitations extracts external identifier citations (arXiv,
// DOI, RFC — excluding relative path citations) from a text block such as
// stripped YAML frontmatter without treating entries in the block as self-IDs.
func ExtractExternalDocCitations(sourcePath, rawText string, selfIDs []string) []DocEdgeRecord {
	normSource := normalizeCorpusRelPath(sourcePath)
	if normSource == "" {
		return nil
	}
	text := sanitizeUTF8(rawText)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	selfSet := make(map[string]struct{}, len(selfIDs))
	for _, id := range selfIDs {
		selfSet[id] = struct{}{}
	}
	type edgeKey struct {
		target string
		kind   string
	}
	seen := make(map[edgeKey]DocEdgeRecord)
	addEdge := func(targetKey, kind string, matchStart, matchEnd int) {
		if targetKey == "" || kind == "" {
			return
		}
		if _, isSelf := selfSet[targetKey]; isSelf {
			return
		}
		k := edgeKey{target: targetKey, kind: kind}
		if _, exists := seen[k]; exists {
			return
		}
		seen[k] = DocEdgeRecord{
			SourcePath: normSource,
			TargetKey:  targetKey,
			Kind:       kind,
			Page:       1,
			Excerpt:    extractCitationExcerpt(text, matchStart, matchEnd),
		}
	}
	for _, m := range reArXivCite.FindAllStringSubmatchIndex(text, -1) {
		rawID := text[m[2]:m[3]]
		if canon, ok := canonicalizeArXivID(rawID); ok {
			addEdge(canon, DocEdgeKindArXiv, m[0], m[1])
		}
	}
	for _, m := range reDOICite.FindAllStringSubmatchIndex(text, -1) {
		rawDOI := text[m[2]:m[3]]
		if canon, ok := canonicalizeDOI(rawDOI); ok {
			addEdge(canon, DocEdgeKindDOI, m[0], m[1])
		}
	}
	for _, m := range reRFCCite.FindAllStringSubmatchIndex(text, -1) {
		var rawNum string
		if m[2] >= 0 && m[3] > m[2] {
			rawNum = text[m[2]:m[3]]
		} else if m[4] >= 0 && m[5] > m[4] {
			rawNum = text[m[4]:m[5]]
		}
		if canon, ok := canonicalizeRFC(rawNum); ok {
			addEdge(canon, DocEdgeKindRFC, m[0], m[1])
		}
	}
	if len(seen) == 0 {
		return nil
	}
	edges := make([]DocEdgeRecord, 0, len(seen))
	for _, e := range seen {
		edges = append(edges, e)
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].Kind != edges[j].Kind {
			return edges[i].Kind < edges[j].Kind
		}
		return edges[i].TargetKey < edges[j].TargetKey
	})
	if len(edges) > MaxDocEdgesPerDocument {
		edges = edges[:MaxDocEdgesPerDocument]
	}
	return edges
}

func buildPendingDocEdgeDocs(parentID string, edges []DocEdgeRecord) ([]pendingDocEdge, error) {
	if len(edges) == 0 {
		return nil, nil
	}
	out := make([]pendingDocEdge, 0, len(edges))
	for i, e := range edges {
		docID := chunking.ChildDocumentID(parentID, i)
		e.ChunkParent = parentID
		raw, err := jsoncodec.Marshal(&e)
		if err != nil {
			return nil, err
		}
		out = append(out, pendingDocEdge{
			id:     []byte(docID),
			docRaw: raw,
		})
	}
	return out, nil
}

func extractSelfDocIDs(normSource, docTitle, page1 string) []string {
	seen := make(map[string]struct{}, 4)
	add := func(id string) {
		if id != "" {
			seen[id] = struct{}{}
		}
	}

	// 1. Filename patterns.
	base := filepath.Base(normSource)
	if m := reFilenameArXiv.FindStringSubmatch(base); len(m) == 2 {
		if canon, ok := canonicalizeArXivID(m[1]); ok {
			add(canon)
		}
	}
	if m := reFilenameRFC.FindStringSubmatch(base); len(m) == 2 {
		if canon, ok := canonicalizeRFC(m[1]); ok {
			add(canon)
		}
	}

	// 2. Title RFC declaration (e.g., "RFC 9110: HTTP Semantics").
	title := strings.TrimSpace(docTitle)
	if title != "" && !looksLikeProseCitationLine(title) {
		if m := reRFCTitle.FindStringSubmatch(title); len(m) == 2 {
			if canon, ok := canonicalizeRFC(m[1]); ok {
				add(canon)
			}
		}
	}

	// 3. Page 1 / document header scan.
	if strings.TrimSpace(page1) != "" {
		lines := strings.Split(sanitizeUTF8(page1), "\n")
		maxLines := len(lines)
		if maxLines > 40 {
			maxLines = 40
		}
		inBody := false
		for i := 0; i < maxLines; i++ {
			line := strings.TrimSpace(lines[i])
			if line == "" {
				continue
			}
			lower := strings.ToLower(line)
			if isHeaderStopSection(lower) {
				inBody = true
			}
			// Explicitly skip RFC relation headers that cite OTHER RFCs.
			if strings.HasPrefix(lower, "obsoletes:") ||
				strings.HasPrefix(lower, "updates:") ||
				strings.HasPrefix(lower, "updated by:") ||
				strings.HasPrefix(lower, "obsoleted by:") {
				continue
			}

			isMetaLine := isSelfIDMetadataLine(lower)
			if inBody && !isMetaLine {
				// Once inside Abstract/Introduction/Body, only accept explicit
				// standalone metadata lines (e.g. bottom-of-page-1 "DOI: 10.xxx").
				continue
			}
			if looksLikeProseCitationLine(line) {
				continue
			}

			// Classic arXiv stamp with category bracket (guarded by body & prose checks).
			if m := reArXivStamp.FindStringSubmatch(line); len(m) == 2 {
				if canon, ok := canonicalizeArXivID(m[1]); ok {
					add(canon)
				}
			}

			// arXiv ID in header or metadata line.
			if !inBody || strings.HasPrefix(lower, "arxiv:") || strings.HasPrefix(lower, "preprint:") || strings.HasPrefix(lower, "https://arxiv.org/") {
				for _, m := range reArXivCite.FindAllStringSubmatch(line, -1) {
					if canon, ok := canonicalizeArXivID(m[1]); ok {
						add(canon)
					}
				}
			}

			// DOI in header or standalone metadata line.
			if !inBody || strings.HasPrefix(lower, "doi:") || strings.HasPrefix(lower, "doi ") ||
				strings.HasPrefix(lower, "https://doi.org/") || strings.HasPrefix(lower, "http://dx.doi.org/") ||
				strings.HasPrefix(lower, "digital object identifier") {
				for _, m := range reDOICite.FindAllStringSubmatch(line, -1) {
					if canon, ok := canonicalizeDOI(m[1]); ok {
						add(canon)
					}
				}
			}

			// RFC header declaration (top ~20 lines before body).
			if !inBody && i < 20 {
				if m := reRFCHeader.FindStringSubmatch(line); len(m) == 2 {
					if canon, ok := canonicalizeRFC(m[1]); ok {
						add(canon)
					}
				}
			}
		}
	}

	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func isHeaderStopSection(lower string) bool {
	s := strings.TrimLeft(lower, "# \t")
	s = strings.TrimSpace(s)
	switch {
	case s == "abstract", strings.HasPrefix(s, "abstract:"), strings.HasPrefix(s, "abstract."):
		return true
	case s == "introduction", s == "1. introduction", s == "1 introduction", s == "i. introduction":
		return true
	case s == "references", s == "bibliography", s == "table of contents":
		return true
	case strings.HasPrefix(s, `\begin{abstract}`), strings.HasPrefix(s, `\section{`):
		return true
	}
	return false
}

func isSelfIDMetadataLine(lower string) bool {
	for _, pref := range []string{
		"arxiv:", "preprint:", "doi:", "doi ", "https://doi.org/", "http://dx.doi.org/",
		"https://arxiv.org/abs/", "digital object identifier", "request for comments:",
		"identifier:", "rfc:",
	} {
		if strings.HasPrefix(lower, pref) {
			return true
		}
	}
	return false
}

func looksLikeProseCitationLine(line string) bool {
	lower := strings.ToLower(strings.TrimSpace(line))
	if lower == "" {
		return false
	}
	// Bracketed, numbered, or bulleted bibliography / reading-list entries like
	// "[1] ...", "1. Author ...", "1) Author ...", "- Author ...", "* Author ...".
	if strings.HasPrefix(lower, "[") ||
		strings.HasPrefix(lower, "- ") ||
		strings.HasPrefix(lower, "* ") ||
		strings.HasPrefix(lower, "• ") ||
		hasNumberedListPrefix(lower) {
		return true
	}
	for _, cue := range []string{
		"see ", "see also", "cite", "cites ", "cited ", "extends ", "extend ",
		"following ", "builds on", "based on", "compare ", "compared to",
		"introduced in", "proposed in", "reviews ", "review of", "obsoletes ",
		"updates ", "as in ", "cf. ", "reference ", "references ",
	} {
		if strings.Contains(lower, cue) {
			return true
		}
	}
	return false
}

// hasNumberedListPrefix reports whether s starts with one or more ASCII digits
// followed by '.' or ')' and horizontal whitespace (e.g. "1. Vaswani et al.").
// Bare DOIs such as "10.1000/xyz" have no whitespace after '.' so they return false.
func hasNumberedListPrefix(s string) bool {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 || i+1 >= len(s) {
		return false
	}
	if s[i] != '.' && s[i] != ')' {
		return false
	}
	return s[i+1] == ' ' || s[i+1] == '\t'
}

func canonicalizeArXivID(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(strings.ToLower(s), "arxiv:")
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, 'v'); idx > 0 {
		if allDigits(s[idx+1:]) {
			s = s[:idx]
		}
	}
	dot := strings.IndexByte(s, '.')
	if dot != 4 {
		return "", false
	}
	yymm := s[:4]
	seq := s[5:]
	if len(seq) < 4 || len(seq) > 5 || !allDigits(yymm) || !allDigits(seq) {
		return "", false
	}
	yy := (int(yymm[0]-'0') * 10) + int(yymm[1]-'0')
	mm := (int(yymm[2]-'0') * 10) + int(yymm[3]-'0')
	if yy < 7 || mm < 1 || mm > 12 {
		return "", false
	}
	return "arxiv:" + s, true
}

func canonicalizeDOI(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "doi:"):
		s = strings.TrimSpace(s[4:])
	case strings.HasPrefix(lower, "https://doi.org/"):
		s = strings.TrimSpace(s[len("https://doi.org/"):])
	case strings.HasPrefix(lower, "http://doi.org/"):
		s = strings.TrimSpace(s[len("http://doi.org/"):])
	case strings.HasPrefix(lower, "https://dx.doi.org/"):
		s = strings.TrimSpace(s[len("https://dx.doi.org/"):])
	case strings.HasPrefix(lower, "http://dx.doi.org/"):
		s = strings.TrimSpace(s[len("http://dx.doi.org/"):])
	}
	s = trimTrailingDOIPunct(s)
	s = strings.ToLower(s)
	slash := strings.IndexByte(s, '/')
	if !strings.HasPrefix(s, "10.") || slash < 7 || slash+1 >= len(s) {
		return "", false
	}
	if !allDigits(s[3:slash]) {
		return "", false
	}
	return "doi:" + s, true
}

func trimTrailingDOIPunct(s string) string {
	for len(s) > 0 {
		last := s[len(s)-1]
		switch last {
		case '.', ',', ';', ':', '\'', '"', '>', '!', '?':
			s = s[:len(s)-1]
		case ')':
			if strings.Count(s, ")") > strings.Count(s, "(") {
				s = s[:len(s)-1]
			} else {
				return s
			}
		case ']':
			if strings.Count(s, "]") > strings.Count(s, "[") {
				s = s[:len(s)-1]
			} else {
				return s
			}
		case '}':
			if strings.Count(s, "}") > strings.Count(s, "{") {
				s = s[:len(s)-1]
			} else {
				return s
			}
		default:
			return s
		}
	}
	return s
}

func canonicalizeRFC(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimLeft(s, "0")
	if s == "" || len(s) > 5 || !allDigits(s) {
		return "", false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return "", false
	}
	return "rfc:" + strconv.Itoa(n), true
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func normalizeCorpusRelPath(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	s = strings.TrimPrefix(s, "./")
	if s == "" || s == "." || strings.HasPrefix(s, "/") {
		return ""
	}
	clean := path.Clean(s)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return ""
	}
	return clean
}

// resolveCitedPath resolves a raw target path relative to sourcePath's directory
// and rejects absolute paths, external schemes, fragments-only, and path
// traversal escaping the corpus root.
func resolveCitedPath(sourcePath, rawTarget string) (string, bool) {
	t := strings.TrimSpace(rawTarget)
	t = strings.TrimPrefix(t, "<")
	t = strings.TrimSuffix(t, ">")
	if idx := strings.IndexAny(t, "#?"); idx >= 0 {
		t = t[:idx]
	}
	t = strings.TrimSpace(strings.ReplaceAll(t, `\`, "/"))
	if t == "" || t == "." || strings.HasPrefix(t, "/") {
		return "", false
	}
	lower := strings.ToLower(t)
	if strings.Contains(lower, "://") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "tel:") ||
		strings.HasPrefix(lower, "data:") ||
		strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "arxiv:") ||
		strings.HasPrefix(lower, "doi:") {
		return "", false
	}
	// Reject Windows drive letters or colon schemes like "foo:bar".
	if colon := strings.IndexByte(t, ':'); colon >= 0 {
		slash := strings.IndexByte(t, '/')
		if slash < 0 || colon < slash {
			return "", false
		}
	}

	srcDir := path.Dir(sourcePath)
	var joined string
	if srcDir == "." || srcDir == "" {
		joined = path.Clean(t)
	} else {
		joined = path.Clean(path.Join(srcDir, t))
	}
	if joined == "" || joined == "." || joined == ".." || strings.HasPrefix(joined, "../") || strings.HasPrefix(joined, "/") {
		return "", false
	}
	return joined, true
}

func tokenLooksLikeURLOrEmail(text string, start, end int) bool {
	ls := start
	for ls > 0 && !unicode.IsSpace(rune(text[ls-1])) && text[ls-1] != '(' && text[ls-1] != '[' && text[ls-1] != '"' && text[ls-1] != '\'' {
		ls--
	}
	le := end
	for le < len(text) && !unicode.IsSpace(rune(text[le])) && text[le] != ')' && text[le] != ']' && text[le] != '"' && text[le] != '\'' {
		le++
	}
	tok := strings.ToLower(text[ls:le])
	return strings.Contains(tok, "://") || strings.Contains(tok, "mailto:") || strings.Contains(tok, "@")
}

func extractCitationExcerpt(text string, matchStart, matchEnd int) string {
	if text == "" || matchStart < 0 || matchEnd > len(text) || matchStart >= matchEnd {
		return ""
	}
	// Prefer the enclosing line when short; otherwise take a bounded window around the match.
	lineStart := strings.LastIndexByte(text[:matchStart], '\n')
	if lineStart < 0 {
		lineStart = 0
	} else {
		lineStart++
	}
	lineEnd := strings.IndexByte(text[matchEnd:], '\n')
	if lineEnd < 0 {
		lineEnd = len(text)
	} else {
		lineEnd += matchEnd
	}
	snippet := text[lineStart:lineEnd]
	if utf8.RuneCountInString(snippet) > MaxDocEdgeExcerptRunes {
		// Center a byte-safe window around [matchStart, matchEnd] within the line.
		half := MaxDocEdgeExcerptRunes / 2
		winStart := matchStart
		for r := 0; r < half && winStart > lineStart; r++ {
			_, sz := utf8.DecodeLastRuneInString(text[lineStart:winStart])
			if sz <= 0 {
				break
			}
			winStart -= sz
		}
		winEnd := matchEnd
		for r := 0; r < half && winEnd < lineEnd; r++ {
			_, sz := utf8.DecodeRuneInString(text[winEnd:lineEnd])
			if sz <= 0 {
				break
			}
			winEnd += sz
		}
		snippet = text[winStart:winEnd]
	}
	snippet = collapseWhitespace(sanitizeUTF8(snippet))
	if utf8.RuneCountInString(snippet) > MaxDocEdgeExcerptRunes {
		runes := []rune(snippet)
		snippet = strings.TrimSpace(string(runes[:MaxDocEdgeExcerptRunes]))
	}
	return snippet
}

func collapseWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inSpace := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !inSpace && b.Len() > 0 {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		b.WriteRune(r)
		inSpace = false
	}
	return strings.TrimSpace(b.String())
}
