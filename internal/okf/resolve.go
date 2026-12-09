package okf

import (
	"bytes"
	"fmt"
	"html"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

var (
	reURIScheme  = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)
	reAnyEntity  = regexp.MustCompile(`&(?:[a-zA-Z][a-zA-Z0-9]{1,31}|#[0-9]{1,7}|#[xX][0-9a-fA-F]{1,6});`)
	cmLinkParser = goldmark.DefaultParser()
)

// BodyLink represents one extracted CommonMark link from a Markdown body.
type BodyLink struct {
	Target  string
	Line    int
	Excerpt string
}

// ResolveInBundleTarget resolves an OKF v0.3 §6 link target or §6.2 path field
// strictly within bundleRoot:
//   - External URIs (https:, bigquery:, etc.) or unfollowable §5.1 scope descriptors -> TargetExternal.
//   - Leading `/` resolves relative to bundleRoot.
//   - Relative targets resolve from path.Dir(sourceRelPath), with optional §12.1 v0.2
//     bundle-root fallback when allowV02RootFallback is true and existsInRepo returns false.
//   - Any attempt to escape bundleRoot (`..` above bundleRoot) fails closed with TargetEscaped.
func ResolveInBundleTarget(
	bundleRoot string,
	sourceRelPath string,
	rawTarget string,
	allowV02RootFallback bool,
	existsInRepo func(repoRelPath string) bool,
) ResolvedTarget {
	trimmed := strings.TrimSpace(rawTarget)
	if trimmed == "" {
		return ResolvedTarget{Kind: TargetEmpty, RawTarget: rawTarget}
	}
	// Strip angle brackets used in CommonMark destinations: <path/to/my file.md>.
	// Angle-bracketed destinations are explicitly parsed Markdown paths (may contain
	// spaces), whereas unbracketed frontmatter strings with spaces are §5.1 scope descriptors.
	wasAngleBracketed := false
	if strings.HasPrefix(trimmed, "<") && strings.HasSuffix(trimmed, ">") && len(trimmed) >= 2 {
		wasAngleBracketed = true
		trimmed = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return ResolvedTarget{Kind: TargetEmpty, RawTarget: rawTarget}
	}
	if reURIScheme.MatchString(trimmed) || strings.HasPrefix(trimmed, "//") {
		return ResolvedTarget{Kind: TargetExternal, RawTarget: rawTarget}
	}
	// Reject control chars/backslashes always; reject spaces only when not an angle-bracketed
	// CommonMark link destination (preserving §5.1 scope descriptors like "all queries in project X").
	if strings.ContainsAny(trimmed, "\t\r\n\x00\\") || (!wasAngleBracketed && strings.ContainsRune(trimmed, ' ')) {
		return ResolvedTarget{Kind: TargetExternal, RawTarget: rawTarget}
	}

	pathPart := trimmed
	fragment := ""
	if idx := strings.IndexByte(pathPart, '#'); idx >= 0 {
		fragment = pathPart[idx+1:]
		pathPart = pathPart[:idx]
	}
	if idx := strings.IndexByte(pathPart, '?'); idx >= 0 {
		pathPart = pathPart[:idx]
	}
	if pathPart == "" {
		return ResolvedTarget{Kind: TargetEmpty, RawTarget: rawTarget, Fragment: fragment}
	}

	isDir := strings.HasSuffix(pathPart, "/")
	unescaped, err := url.PathUnescape(pathPart)
	if err != nil || strings.ContainsAny(unescaped, "\x00\\") {
		return ResolvedTarget{Kind: TargetExternal, RawTarget: rawTarget}
	}

	normBundle := NormalizeRelPath(bundleRoot)
	normSource := NormalizeRelPath(sourceRelPath)

	resolveFromBase := func(baseDir, rel string) (bundleRel string, escaped bool) {
		joined := rel
		if baseDir != "" {
			joined = baseDir + "/" + rel
		}
		cleaned := path.Clean(joined)
		if cleaned == "." {
			return "", false
		}
		if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return "", true
		}
		return cleaned, false
	}

	var bundleRel string
	var escaped bool
	if strings.HasPrefix(unescaped, "/") {
		// Rule 2 (§6): leading `/` resolves from the bundle root.
		bundleRel, escaped = resolveFromBase("", strings.TrimPrefix(unescaped, "/"))
	} else {
		// Compute source directory relative to bundleRoot.
		srcBundleRel := normSource
		if normBundle != "" {
			prefix := normBundle + "/"
			if strings.HasPrefix(srcBundleRel, prefix) {
				srcBundleRel = strings.TrimPrefix(srcBundleRel, prefix)
			}
		}
		srcDir := parentDir(srcBundleRel)
		bundleRel, escaped = resolveFromBase(srcDir, unescaped)
		if !escaped && allowV02RootFallback && existsInRepo != nil && (bundleRel != "" || isDir) {
			candBundle := bundleRel
			if isDir {
				if candBundle == "" {
					candBundle = "index.md"
				} else {
					candBundle = path.Join(candBundle, "index.md")
				}
			}
			candRepo := joinBundleRepoPath(normBundle, candBundle)
			if !existsInRepo(candRepo) {
				if altRel, altEsc := resolveFromBase("", unescaped); !altEsc && (altRel != "" || isDir) {
					altBundle := altRel
					if isDir {
						if altBundle == "" {
							altBundle = "index.md"
						} else {
							altBundle = path.Join(altBundle, "index.md")
						}
					}
					altRepo := joinBundleRepoPath(normBundle, altBundle)
					if existsInRepo(altRepo) {
						bundleRel = altRel
					}
				}
			}
		}
	}

	if escaped {
		return ResolvedTarget{
			Kind:              TargetEscaped,
			RawTarget:         rawTarget,
			Fragment:          fragment,
			EscapedBundleRoot: true,
		}
	}
	if bundleRel == "" {
		if isDir {
			bundleRel = "index.md"
		} else {
			return ResolvedTarget{Kind: TargetEmpty, RawTarget: rawTarget, Fragment: fragment}
		}
	} else if isDir {
		bundleRel = path.Join(bundleRel, "index.md")
	}

	repoRel := joinBundleRepoPath(normBundle, bundleRel)
	return ResolvedTarget{
		Kind:          TargetInBundle,
		RawTarget:     rawTarget,
		RepoRelPath:   repoRel,
		BundleRelPath: bundleRel,
		Fragment:      fragment,
		IsDirectory:   isDir,
	}
}

func joinBundleRepoPath(normBundle, bundleRel string) string {
	if normBundle == "" {
		return NormalizeRelPath(bundleRel)
	}
	return NormalizeRelPath(normBundle + "/" + bundleRel)
}

// ExtractBodyLinks parses a CommonMark Markdown body via goldmark's spec-compliant
// AST parser and extracts standard `[text](target)` and reference-style `[text][ref]`
// links (`*ast.Link`). Fenced code blocks, indented code blocks, multi-line inline
// code spans, HTML comments, image embeds (`*ast.Image`), and `[[wikilinks]]` (§6.1)
// are naturally excluded by CommonMark parsing, and backslash escapes + HTML
// character references in destinations are decoded by goldmark.
func ExtractBodyLinks(body string, startLineOffset int) []BodyLink {
	if strings.TrimSpace(body) == "" {
		return nil
	}
	src := []byte(body)
	root := cmLinkParser.Parse(text.NewReader(src))

	var out []BodyLink
	var lineStarts []int
	_ = ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		link, ok := n.(*ast.Link)
		if !ok {
			return ast.WalkContinue, nil
		}
		dest := unescapeCommonMarkDest(strings.TrimSpace(string(link.Destination)))
		if dest == "" {
			return ast.WalkContinue, nil
		}
		// Wrap space-containing CommonMark destinations in <...> so ResolveInBundleTarget
		// distinguishes parsed Markdown paths from unbracketed §5.1 scope descriptors.
		if strings.ContainsRune(dest, ' ') && !strings.HasPrefix(dest, "<") {
			dest = "<" + dest + ">"
		}
		byteOffset := linkByteOffset(link)
		lineNum := startLineOffset + 1
		excerpt := ""
		if byteOffset >= 0 && byteOffset <= len(src) {
			if lineStarts == nil {
				lineStarts = computeLineStarts(src)
			}
			lineIdx := sort.Search(len(lineStarts), func(i int) bool {
				return lineStarts[i] > byteOffset
			}) - 1
			if lineIdx < 0 {
				lineIdx = 0
			}
			lineNum = startLineOffset + lineIdx + 1
			lineStart := lineStarts[lineIdx]
			lineEnd := len(src)
			if lineIdx+1 < len(lineStarts) {
				lineEnd = lineStarts[lineIdx+1] - 1
			}
			excerpt = trimLineExcerpt(src[lineStart:lineEnd], 160)
		}
		out = append(out, BodyLink{
			Target:  dest,
			Line:    lineNum,
			Excerpt: excerpt,
		})
		return ast.WalkContinue, nil
	})
	return out
}

func linkByteOffset(link *ast.Link) int {
	for c := link.FirstChild(); c != nil; c = c.NextSibling() {
		if t, ok := c.(*ast.Text); ok {
			return t.Segment.Start
		}
		if cs, ok := c.(*ast.CodeSpan); ok {
			for gc := cs.FirstChild(); gc != nil; gc = gc.NextSibling() {
				if t, ok := gc.(*ast.Text); ok {
					return t.Segment.Start
				}
			}
		}
	}
	for p := link.Parent(); p != nil; p = p.Parent() {
		if p.Type() == ast.TypeBlock && p.Lines() != nil && p.Lines().Len() > 0 {
			return p.Lines().At(0).Start
		}
	}
	return -1
}

func isCommonMarkASCIIPunct(c byte) bool {
	return (c >= '!' && c <= '/') || (c >= ':' && c <= '@') || (c >= '[' && c <= '`') || (c >= '{' && c <= '~')
}

func decodeCommonMarkEntities(s string) string {
	if strings.IndexByte(s, '&') < 0 {
		return s
	}
	// Single-pass decoding so decoded output (e.g., `&amp;#46;` -> `&#46;`) is
	// never re-interpreted as a second character reference.
	return reAnyEntity.ReplaceAllStringFunc(s, func(tok string) string {
		if len(tok) > 2 && tok[1] == '#' {
			return html.UnescapeString(tok)
		}
		return string(util.ResolveEntityNames([]byte(tok)))
	})
}

// unescapeCommonMarkDest decodes CommonMark §2.4 backslash escapes of ASCII
// punctuation and §6.2 semicolon-terminated HTML character references on
// goldmark's raw link.Destination.
func unescapeCommonMarkDest(s string) string {
	hasBackslash := strings.IndexByte(s, '\\') >= 0
	hasAmp := strings.IndexByte(s, '&') >= 0
	if !hasBackslash && !hasAmp {
		return s
	}
	if !hasBackslash {
		return decodeCommonMarkEntities(s)
	}
	var b strings.Builder
	b.Grow(len(s))
	segStart := 0
	flush := func(end int) {
		if end <= segStart {
			return
		}
		seg := s[segStart:end]
		if hasAmp && strings.IndexByte(seg, '&') >= 0 {
			b.WriteString(decodeCommonMarkEntities(seg))
		} else {
			b.WriteString(seg)
		}
	}
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && isCommonMarkASCIIPunct(s[i+1]) {
			flush(i)
			b.WriteByte(s[i+1])
			i++
			segStart = i + 1
		}
	}
	flush(len(s))
	return b.String()
}

func computeLineStarts(src []byte) []int {
	starts := make([]int, 1, 16)
	starts[0] = 0
	for off := 0; off < len(src); {
		rel := bytes.IndexByte(src[off:], '\n')
		if rel < 0 {
			break
		}
		next := off + rel + 1
		starts = append(starts, next)
		off = next
	}
	return starts
}

func trimLineExcerpt(rawLine []byte, maxRunes int) string {
	line := strings.TrimSpace(strings.TrimRight(string(rawLine), "\r"))
	if len(line) <= maxRunes {
		return line
	}
	runes := []rune(line)
	if len(runes) <= maxRunes {
		return line
	}
	return strings.TrimSpace(string(runes[:maxRunes]))
}

// BuildBundleEdges extracts deduplicated OKF §6.4 bundle edges (and `okf_index_link`
// edges for RoleBundleIndex/RoleSubIndex) from a parsed document and its Markdown body.
// Any link or path field attempting to escape the bundle root is returned as a
// LevelWarning Finding and is NEVER emitted as a BundleEdge.
func BuildBundleEdges(
	doc *ParsedDocument,
	body string,
	bodyStartLine int,
	bundleInfo BundleInfo,
	existsInRepo func(repoRelPath string) bool,
) ([]BundleEdge, []Finding) {
	if doc == nil {
		return nil, nil
	}
	if doc.Role != RoleConcept && doc.Role != RoleBundleIndex && doc.Role != RoleSubIndex {
		return nil, nil
	}

	var edges []BundleEdge
	var findings []Finding
	seen := make(map[string]struct{})
	addTarget := func(kind, rawTarget string, line int, excerpt string, allowV02 bool) {
		res := ResolveInBundleTarget(doc.BundleRoot, doc.RelPath, rawTarget, allowV02, existsInRepo)
		if res.EscapedBundleRoot {
			findings = append(findings, Finding{
				Path:    doc.RelPath,
				Line:    line,
				Level:   LevelWarning,
				Code:    "W117",
				Message: fmt.Sprintf("target %q escapes OKF bundle root %q (OKF §6)", rawTarget, doc.BundleRoot),
			})
			return
		}
		if res.Kind != TargetInBundle || res.RepoRelPath == "" || res.RepoRelPath == doc.RelPath {
			return
		}
		dedupKey := kind + "\x00" + res.RepoRelPath
		if _, dup := seen[dedupKey]; dup {
			return
		}
		seen[dedupKey] = struct{}{}
		edges = append(edges, BundleEdge{
			SourcePath: doc.RelPath,
			TargetPath: res.RepoRelPath,
			Kind:       kind,
			Line:       line,
			Excerpt:    excerpt,
			RawTarget:  rawTarget,
		})
	}

	// Body links (§6.1 for concepts; okf_index_link for index.md).
	linkKind := EdgeKindLink
	if doc.Role == RoleBundleIndex || doc.Role == RoleSubIndex {
		linkKind = EdgeKindIndexLink
	}
	for _, bl := range ExtractBodyLinks(body, bodyStartLine) {
		addTarget(linkKind, bl.Target, bl.Line, bl.Excerpt, false)
	}

	if doc.Role != RoleConcept {
		return edges, findings
	}

	// Frontmatter §6.2 path fields -> §6.4 bundle graph edges.
	v02 := bundleInfo.AllowV02RootFallback()
	if doc.Resource != "" {
		addTarget(EdgeKindResource, doc.Resource, 1, "resource: "+doc.Resource, v02)
	}
	for _, src := range doc.Sources {
		if src.Resource != "" {
			addTarget(EdgeKindSource, src.Resource, 1, "source: "+src.Resource, v02)
		}
	}
	if doc.ComputationPath != "" {
		addTarget(EdgeKindComputation, doc.ComputationPath, 1, "computation: "+doc.ComputationPath, v02)
	}
	if doc.ExecutorResource != "" {
		addTarget(EdgeKindExecutor, doc.ExecutorResource, 1, "executor: "+doc.ExecutorResource, v02)
	}
	if doc.AttesterResource != "" {
		addTarget(EdgeKindAttester, doc.AttesterResource, 1, "attester: "+doc.AttesterResource, v02)
	}
	if doc.Status == "deprecated" && doc.SupersededBy != "" {
		addTarget(EdgeKindSupersededBy, doc.SupersededBy, 1, "superseded_by: "+doc.SupersededBy, v02)
	}

	return edges, findings
}
