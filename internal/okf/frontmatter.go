package okf

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	utf8BOM = []byte{0xEF, 0xBB, 0xBF}

	// ErrFrontmatterTooLarge is returned when frontmatter exceeds MaxFrontmatterBytes.
	ErrFrontmatterTooLarge = errors.New("okf: frontmatter exceeds max byte limit")
	// ErrFrontmatterTooManyNodes is returned when YAML AST exceeds MaxYAMLNodes.
	ErrFrontmatterTooManyNodes = errors.New("okf: frontmatter exceeds max YAML node limit")
	// ErrFrontmatterAliasForbidden is returned when frontmatter contains a YAML alias node.
	ErrFrontmatterAliasForbidden = errors.New("okf: YAML aliases are forbidden in frontmatter")
	// ErrFrontmatterNotMapping is returned when frontmatter root is not a YAML mapping.
	ErrFrontmatterNotMapping = errors.New("okf: frontmatter must be a YAML mapping")
)

// HasLeadingFrontmatterDelimiter reports whether raw begins (after optional UTF-8 BOM)
// with a YAML frontmatter opening delimiter line (`---\n` or `---\r\n`).
// Zero allocations.
func HasLeadingFrontmatterDelimiter(raw []byte) bool {
	if bytes.HasPrefix(raw, utf8BOM) {
		raw = raw[len(utf8BOM):]
	}
	return bytes.HasPrefix(raw, []byte("---\n")) || bytes.HasPrefix(raw, []byte("---\r\n"))
}

// SplitFrontmatter splits optional leading YAML frontmatter from raw Markdown bytes.
// When hasFM is true, fmBytes is the YAML text between the opening and closing `---`
// lines, and bodyByteOffset is the exact byte offset into the original `raw` slice
// immediately following the closing `---` line (and its single line ending if present).
// When the opening `---` exists but no closing `---` appears within MaxFrontmatterBytes,
// hasFM is true and err is non-nil.
func SplitFrontmatter(raw []byte) (fmBytes []byte, bodyByteOffset int, hasFM bool, err error) {
	offset := 0
	if bytes.HasPrefix(raw, utf8BOM) {
		offset = len(utf8BOM)
	}
	rest := raw[offset:]
	var openLen int
	switch {
	case bytes.HasPrefix(rest, []byte("---\n")):
		openLen = 4
	case bytes.HasPrefix(rest, []byte("---\r\n")):
		openLen = 5
	default:
		return nil, 0, false, nil
	}

	fmStart := offset + openLen
	limit := fmStart + MaxFrontmatterBytes
	if limit > len(raw) {
		limit = len(raw)
	}

	// Scan line by line for a line that is exactly "---" (with \n, \r\n, or EOF).
	pos := fmStart
	for pos <= limit {
		if pos == len(raw) {
			break
		}
		nl := bytes.IndexByte(raw[pos:limit], '\n')
		var lineEnd, nextPos int
		if nl < 0 {
			lineEnd = limit
			nextPos = limit
		} else {
			lineEnd = pos + nl
			nextPos = lineEnd + 1
			if lineEnd > pos && raw[lineEnd-1] == '\r' {
				lineEnd--
			}
		}
		if bytes.Equal(raw[pos:lineEnd], []byte("---")) {
			return raw[fmStart:pos], nextPos, true, nil
		}
		if nl < 0 {
			break
		}
		pos = nextPos
	}

	if len(raw)-fmStart > MaxFrontmatterBytes {
		return nil, 0, true, ErrFrontmatterTooLarge
	}
	return nil, 0, true, errors.New("okf: unterminated YAML frontmatter block")
}

// ParseDocument classifies and parses one file under OKF v0.3 §3-§11.
// `relPath` is the normalized repo-relative `/`-separated path; `bundleRoot` is the
// normalized repo-relative bundle root directory (`""` for repo/corpus root).
func ParseDocument(relPath, bundleRoot string, raw []byte) *ParsedDocument {
	normPath := NormalizeRelPath(relPath)
	normBundle := NormalizeRelPath(bundleRoot)

	doc := &ParsedDocument{
		RelPath:    normPath,
		BundleRoot: normBundle,
		TrustTier:  TrustUnverified,
	}

	if normPath == "" || hasDotPathSegment(normPath) {
		doc.Role = RoleExcluded
		return doc
	}
	if !strings.HasSuffix(normPath, ".md") {
		doc.Role = RoleAsset
		return doc
	}

	base := path.Base(normPath)
	isRootIndex := base == "index.md" && path.Dir(normPath) == bundleDirForCompare(normBundle)
	isSubIndex := base == "index.md" && !isRootIndex
	isLog := base == "log.md"

	fmBytes, bodyOffset, hasFM, splitErr := SplitFrontmatter(raw)
	doc.HasFrontmatter = hasFM
	if hasFM && splitErr == nil {
		doc.BodyByteOffset = bodyOffset
	}

	// Reserved file handling (§3.1, §8, §9).
	if isLog {
		doc.Role = RoleLog
		if hasFM {
			doc.Findings = append(doc.Findings, Finding{
				Path:    normPath,
				Line:    1,
				Level:   LevelError,
				Code:    "E006",
				Message: "log.md must not contain YAML frontmatter (OKF §9)",
			})
			if splitErr != nil {
				doc.FrontmatterErr = splitErr
			}
		}
		body := raw
		if hasFM && splitErr == nil {
			body = raw[bodyOffset:]
		}
		doc.Findings = append(doc.Findings, validateLogBody(normPath, string(body))...)
		return doc
	}

	if isSubIndex {
		doc.Role = RoleSubIndex
		if hasFM {
			doc.Findings = append(doc.Findings, Finding{
				Path:    normPath,
				Line:    1,
				Level:   LevelError,
				Code:    "E004",
				Message: "subdirectory index.md must not contain YAML frontmatter (OKF §8)",
			})
			if splitErr != nil {
				doc.FrontmatterErr = splitErr
			}
		}
		return doc
	}

	if isRootIndex {
		doc.Role = RoleBundleIndex
		if !hasFM {
			return doc
		}
		if splitErr != nil {
			doc.FrontmatterErr = splitErr
			doc.Findings = append(doc.Findings, Finding{
				Path:    normPath,
				Line:    1,
				Level:   LevelError,
				Code:    "E001",
				Message: splitErr.Error(),
			})
			return doc
		}
		rootMap, fmFindings, parseErr := parseYAMLMapping(normPath, fmBytes)
		doc.Findings = append(doc.Findings, fmFindings...)
		if parseErr != nil {
			doc.FrontmatterErr = parseErr
			doc.Findings = append(doc.Findings, Finding{
				Path:    normPath,
				Line:    1,
				Level:   LevelError,
				Code:    "E001",
				Message: parseErr.Error(),
			})
			return doc
		}
		populateRootIndexMetadata(doc, rootMap)
		return doc
	}

	// Non-reserved .md file (§3.2, §4).
	if !hasFM {
		doc.Role = RoleNonConceptMarkdown
		doc.Findings = append(doc.Findings, Finding{
			Path:    normPath,
			Line:    1,
			Level:   LevelWarning,
			Code:    "W120",
			Message: "Markdown file has no YAML frontmatter and is not an OKF concept (OKF §3.2)",
		})
		return doc
	}
	if splitErr != nil {
		doc.Role = RoleMalformedFM
		doc.FrontmatterErr = splitErr
		doc.Findings = append(doc.Findings, Finding{
			Path:    normPath,
			Line:    1,
			Level:   LevelError,
			Code:    "E001",
			Message: splitErr.Error(),
		})
		return doc
	}

	rootMap, fmFindings, parseErr := parseYAMLMapping(normPath, fmBytes)
	doc.Findings = append(doc.Findings, fmFindings...)
	if parseErr != nil {
		doc.Role = RoleMalformedFM
		doc.FrontmatterErr = parseErr
		doc.Findings = append(doc.Findings, Finding{
			Path:    normPath,
			Line:    1,
			Level:   LevelError,
			Code:    "E001",
			Message: parseErr.Error(),
		})
		return doc
	}

	conceptType := scalarString(lookupMapValue(rootMap, "type"))
	if conceptType == "" {
		doc.Role = RoleNonConceptMarkdown
		doc.Findings = append(doc.Findings, Finding{
			Path:    normPath,
			Line:    1,
			Level:   LevelWarning,
			Code:    "W120",
			Message: "Markdown file frontmatter has no non-empty 'type' and is not an OKF concept (OKF §3.2)",
		})
		return doc
	}

	doc.Role = RoleConcept
	doc.Type = conceptType
	doc.ConceptID = computeConceptID(normPath, normBundle)
	populateConceptMetadata(doc, rootMap, string(raw[bodyOffset:]))
	return doc
}

func bundleDirForCompare(normBundle string) string {
	if normBundle == "" {
		return "."
	}
	return normBundle
}

func computeConceptID(normPath, normBundle string) string {
	rel := normPath
	if normBundle != "" {
		prefix := normBundle + "/"
		if strings.HasPrefix(rel, prefix) {
			rel = strings.TrimPrefix(rel, prefix)
		}
	}
	return strings.TrimSuffix(rel, ".md")
}

func parseYAMLMapping(relPath string, fmBytes []byte) (*yaml.Node, []Finding, error) {
	var docNode yaml.Node
	if err := yaml.Unmarshal(fmBytes, &docNode); err != nil {
		return nil, nil, fmt.Errorf("okf: invalid YAML frontmatter: %w", err)
	}
	if docNode.Kind == 0 || len(docNode.Content) == 0 {
		return nil, nil, ErrFrontmatterNotMapping
	}
	root := docNode.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, nil, ErrFrontmatterNotMapping
	}

	var findings []Finding
	nodeCount := 0
	if err := validateYAMLNodeTree(relPath, root, &nodeCount, &findings); err != nil {
		return nil, findings, err
	}
	return root, findings, nil
}

func validateYAMLNodeTree(relPath string, n *yaml.Node, count *int, findings *[]Finding) error {
	if n == nil {
		return nil
	}
	*count++
	if *count > MaxYAMLNodes {
		return ErrFrontmatterTooManyNodes
	}
	if n.Kind == yaml.AliasNode {
		return ErrFrontmatterAliasForbidden
	}
	// Warn on custom YAML tags (!foo), excluding standard !! tags (including !!timestamp per §5).
	if n.Tag != "" && !strings.HasPrefix(n.Tag, "!!") {
		*findings = append(*findings, Finding{
			Path:    relPath,
			Line:    n.Line + 1,
			Level:   LevelWarning,
			Code:    "W101",
			Message: fmt.Sprintf("custom YAML tag %q should not be used in OKF frontmatter (OKF §4)", n.Tag),
		})
	}
	if n.Kind == yaml.MappingNode {
		seen := make(map[string]struct{}, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			kNode := n.Content[i]
			vNode := n.Content[i+1]
			if err := validateYAMLNodeTree(relPath, kNode, count, findings); err != nil {
				return err
			}
			key := kNode.Value
			if _, dup := seen[key]; dup {
				return fmt.Errorf("okf: duplicate YAML key %q at frontmatter line %d", key, kNode.Line)
			}
			seen[key] = struct{}{}
			if err := validateYAMLNodeTree(relPath, vNode, count, findings); err != nil {
				return err
			}
		}
		return nil
	}
	for _, child := range n.Content {
		if err := validateYAMLNodeTree(relPath, child, count, findings); err != nil {
			return err
		}
	}
	return nil
}

func lookupMapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// isBlankNode implements OKF §11.2 rule 1: null, "", and [] mean an absent key.
func isBlankNode(n *yaml.Node) bool {
	if n == nil {
		return true
	}
	switch n.Kind {
	case yaml.ScalarNode:
		if n.Tag == "!!null" && n.Style == 0 {
			return true
		}
		return strings.TrimSpace(n.Value) == ""
	case yaml.SequenceNode:
		return len(n.Content) == 0
	default:
		return false
	}
}

// scalarString extracts a YAML 1.2 Core Schema string value from n.
// Crucially, !!timestamp scalars (unquoted ISO dates/timestamps per §5) return their
// raw node.Value verbatim, and YAML 1.1 barewords like yes/no/on/off stay strings.
func scalarString(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode || isBlankNode(n) {
		return ""
	}
	return strings.TrimSpace(n.Value)
}

func scalarBool(n *yaml.Node) (bool, bool) {
	if n == nil || n.Kind != yaml.ScalarNode || isBlankNode(n) {
		return false, false
	}
	// YAML 1.2 Core Schema: only true/True/TRUE/false/False/FALSE (never yes/no/on/off).
	if n.Style != 0 {
		return false, false
	}
	switch n.Value {
	case "true", "True", "TRUE":
		return true, true
	case "false", "False", "FALSE":
		return false, true
	default:
		return false, false
	}
}

func scalarInt64(n *yaml.Node) (int64, bool) {
	if n == nil || n.Kind != yaml.ScalarNode || isBlankNode(n) {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(n.Value), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// asNodeList implements OKF §11.2 rule 2: a single item stands for a 1-element list.
func asNodeList(n *yaml.Node) []*yaml.Node {
	if isBlankNode(n) {
		return nil
	}
	if n.Kind == yaml.SequenceNode {
		return n.Content
	}
	return []*yaml.Node{n}
}

func parseStringList(n *yaml.Node) []string {
	items := asNodeList(n)
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		// §11.2 rule 2: scalar value is one item; MUST NOT split at commas.
		if s := scalarString(it); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func populateRootIndexMetadata(doc *ParsedDocument, m *yaml.Node) {
	doc.OKFSpecVersion = scalarString(lookupMapValue(m, "okf_version"))
	doc.Title = scalarString(lookupMapValue(m, "title"))
	doc.EffectiveTitle = doc.Title
	doc.Description = scalarString(lookupMapValue(m, "description"))
	if licNode := lookupMapValue(m, "license"); !isBlankNode(licNode) {
		doc.License = scalarString(licNode)
		if !IsValidLicense(doc.License) {
			doc.Findings = append(doc.Findings, Finding{
				Path:    doc.RelPath,
				Line:    licNode.Line + 1,
				Level:   LevelWarning,
				Code:    "W112",
				Message: fmt.Sprintf("invalid license value %q (expected SPDX expression or in-bundle path, OKF §8.1)", doc.License),
			})
		}
	}
}

func populateConceptMetadata(doc *ParsedDocument, m *yaml.Node, body string) {
	doc.Title = scalarString(lookupMapValue(m, "title"))
	if doc.Title != "" {
		doc.EffectiveTitle = doc.Title
	} else {
		doc.EffectiveTitle = deriveTitleFromPath(doc.RelPath)
	}
	doc.Description = scalarString(lookupMapValue(m, "description"))
	doc.Resource = scalarString(lookupMapValue(m, "resource"))
	doc.Tags = parseStringList(lookupMapValue(m, "tags"))

	// Status & superseded_by (§5.4)
	statusNode := lookupMapValue(m, "status")
	if isBlankNode(statusNode) {
		doc.Status = "stable"
	} else {
		doc.Status = scalarString(statusNode)
		if doc.Status == "" {
			// Non-scalar YAML value (e.g. status: [deprecated]) must NOT collapse to
			// the absent-status sentinel "" which IsCurrentKnowledge treats as stable.
			doc.Status = "<invalid>"
		}
		if !IsKnownStatus(doc.Status) {
			doc.Findings = append(doc.Findings, Finding{
				Path:    doc.RelPath,
				Line:    statusNode.Line + 1,
				Level:   LevelWarning,
				Code:    "W108",
				Message: fmt.Sprintf("unknown status %q (expected draft, stable, or deprecated; excluded from current knowledge per OKF §5.4)", doc.Status),
			})
		}
	}
	if supNode := lookupMapValue(m, "superseded_by"); !isBlankNode(supNode) {
		doc.SupersededBy = scalarString(supNode)
		if doc.Status != "deprecated" {
			doc.Findings = append(doc.Findings, Finding{
				Path:    doc.RelPath,
				Line:    supNode.Line + 1,
				Level:   LevelWarning,
				Code:    "W109",
				Message: "superseded_by only has meaning with status: deprecated (OKF §5.4)",
			})
		}
	}

	// stale_after (§5.5)
	if staleNode := lookupMapValue(m, "stale_after"); !isBlankNode(staleNode) {
		rawStale := scalarString(staleNode)
		if rawStale == "" {
			rawStale = "<invalid>"
		}
		doc.StaleAfterRaw = rawStale
		if ts, ok := ParseTimestamp(rawStale); ok {
			doc.StaleAfterUnix = ts.Unix()
			doc.HasStaleAfter = true
		} else {
			doc.MalformedStaleAfter = true
			doc.Findings = append(doc.Findings, Finding{
				Path:    doc.RelPath,
				Line:    staleNode.Line + 1,
				Level:   LevelWarning,
				Code:    "W105",
				Message: fmt.Sprintf("malformed stale_after timestamp %q (treated as stale per OKF §5.5)", rawStale),
			})
		}
	}

	// generated (§5.2)
	if genNode := lookupMapValue(m, "generated"); !isBlankNode(genNode) {
		if genNode.Kind != yaml.MappingNode {
			doc.Findings = append(doc.Findings, Finding{
				Path:    doc.RelPath,
				Line:    genNode.Line + 1,
				Level:   LevelWarning,
				Code:    "W103",
				Message: "generated must be a mapping with required 'by' key (OKF §5.2)",
			})
		} else {
			by := scalarString(lookupMapValue(genNode, "by"))
			atNode := lookupMapValue(genNode, "at")
			atRaw := scalarString(atNode)
			if !isBlankNode(atNode) && atRaw == "" {
				// Non-scalar generated.at (e.g. at: [2026-12-09]) must stay distinct from absent
				// so ComputeTrustTier fails closed to TrustUnverified.
				atRaw = "<invalid>"
			}
			if by == "" {
				doc.Findings = append(doc.Findings, Finding{
					Path:    doc.RelPath,
					Line:    genNode.Line + 1,
					Level:   LevelWarning,
					Code:    "W103",
					Message: "generated entry missing required 'by' key (OKF §5.2, §11.2)",
				})
			} else if !IsValidActor(by) {
				doc.Findings = append(doc.Findings, Finding{
					Path:    doc.RelPath,
					Line:    genNode.Line + 1,
					Level:   LevelWarning,
					Code:    "W107",
					Message: fmt.Sprintf("malformed actor %q in generated.by (OKF §7)", by),
				})
			}
			// Always retain generated.at on doc.Generated even if generated.by is missing
			// so ComputeTrustTier still enforces verified.at >= generated.at (and fail-closed malformed at).
			if by != "" || atRaw != "" {
				at := ActorTimestamp{By: by, AtRaw: atRaw}
				if atRaw != "" {
					if ts, ok := ParseTimestamp(atRaw); ok {
						at.AtUnix = ts.Unix()
						at.AtNsec = ts.Nanosecond()
						at.HasValidAt = true
					} else {
						doc.Findings = append(doc.Findings, Finding{
							Path:    doc.RelPath,
							Line:    genNode.Line + 1,
							Level:   LevelWarning,
							Code:    "W105",
							Message: fmt.Sprintf("malformed generated.at timestamp %q (OKF §5)", atRaw),
						})
					}
				}
				doc.Generated = &at
			}
		}
	}

	// verified (§5.2, §11.2)
	if verNode := lookupMapValue(m, "verified"); !isBlankNode(verNode) {
		for _, item := range asNodeList(verNode) {
			if item.Kind != yaml.MappingNode {
				doc.Findings = append(doc.Findings, Finding{
					Path:    doc.RelPath,
					Line:    item.Line + 1,
					Level:   LevelWarning,
					Code:    "W104",
					Message: "verified entry must be a mapping with required 'by' and 'at' keys (OKF §5.2)",
				})
				continue
			}
			by := scalarString(lookupMapValue(item, "by"))
			atRaw := scalarString(lookupMapValue(item, "at"))
			if by == "" || atRaw == "" {
				doc.Findings = append(doc.Findings, Finding{
					Path:    doc.RelPath,
					Line:    item.Line + 1,
					Level:   LevelWarning,
					Code:    "W104",
					Message: "verified entry missing required 'by' or 'at' key (OKF §5.2, §11.2)",
				})
				continue
			}
			if !IsValidActor(by) {
				doc.Findings = append(doc.Findings, Finding{
					Path:    doc.RelPath,
					Line:    item.Line + 1,
					Level:   LevelWarning,
					Code:    "W107",
					Message: fmt.Sprintf("malformed actor %q in verified[].by (OKF §7)", by),
				})
			}
			ts, ok := ParseTimestamp(atRaw)
			if !ok {
				doc.Findings = append(doc.Findings, Finding{
					Path:    doc.RelPath,
					Line:    item.Line + 1,
					Level:   LevelWarning,
					Code:    "W105",
					Message: fmt.Sprintf("malformed verified[].at timestamp %q (OKF §5)", atRaw),
				})
				continue
			}
			doc.Verified = append(doc.Verified, ActorTimestamp{
				By:         by,
				AtRaw:      atRaw,
				AtUnix:     ts.Unix(),
				AtNsec:     ts.Nanosecond(),
				HasValidAt: true,
			})
		}
	}

	doc.TrustTier, doc.SupersededVerification = ComputeTrustTier(doc.Generated, doc.Verified)
	if doc.SupersededVerification {
		doc.Findings = append(doc.Findings, Finding{
			Path:    doc.RelPath,
			Line:    1,
			Level:   LevelInfo,
			Code:    "I202",
			Message: "verified before last generated.at change; trust tier downgraded to unverified (OKF §5.3)",
		})
	}

	// sources (§5.1)
	if srcNode := lookupMapValue(m, "sources"); !isBlankNode(srcNode) {
		for _, item := range asNodeList(srcNode) {
			if item.Kind != yaml.MappingNode {
				doc.Findings = append(doc.Findings, Finding{
					Path:    doc.RelPath,
					Line:    item.Line + 1,
					Level:   LevelWarning,
					Code:    "W102",
					Message: "sources entry must be a mapping with required 'resource' key (OKF §5.1)",
				})
				continue
			}
			res := scalarString(lookupMapValue(item, "resource"))
			if res == "" {
				doc.Findings = append(doc.Findings, Finding{
					Path:    doc.RelPath,
					Line:    item.Line + 1,
					Level:   LevelWarning,
					Code:    "W102",
					Message: "sources entry missing required 'resource' key (OKF §5.1, §11.2)",
				})
				continue
			}
			sr := SourceRef{
				ID:           scalarString(lookupMapValue(item, "id")),
				Resource:     res,
				Title:        scalarString(lookupMapValue(item, "title")),
				Author:       scalarString(lookupMapValue(item, "author")),
				LastModified: scalarString(lookupMapValue(item, "last_modified")),
			}
			if uc, ok := scalarInt64(lookupMapValue(item, "usage_count")); ok {
				sr.UsageCount = uc
			}
			if sr.Author != "" && !IsValidActor(sr.Author) {
				doc.Findings = append(doc.Findings, Finding{
					Path:    doc.RelPath,
					Line:    item.Line + 1,
					Level:   LevelWarning,
					Code:    "W107",
					Message: fmt.Sprintf("malformed actor %q in sources[].author (OKF §7)", sr.Author),
				})
			}
			if sr.LastModified != "" {
				if _, ok := ParseTimestamp(sr.LastModified); !ok {
					doc.Findings = append(doc.Findings, Finding{
						Path:    doc.RelPath,
						Line:    item.Line + 1,
						Level:   LevelWarning,
						Code:    "W105",
						Message: fmt.Sprintf("malformed sources[].last_modified timestamp %q (OKF §5)", sr.LastModified),
					})
				}
			}
			doc.Sources = append(doc.Sources, sr)
		}
	}

	// usage_window (§5.1)
	if uwNode := lookupMapValue(m, "usage_window"); !isBlankNode(uwNode) && uwNode.Kind == yaml.MappingNode {
		for _, k := range []string{"from", "to"} {
			if rawTS := scalarString(lookupMapValue(uwNode, k)); rawTS != "" {
				if _, ok := ParseTimestamp(rawTS); !ok {
					doc.Findings = append(doc.Findings, Finding{
						Path:    doc.RelPath,
						Line:    uwNode.Line + 1,
						Level:   LevelWarning,
						Code:    "W105",
						Message: fmt.Sprintf("malformed usage_window.%s timestamp %q (OKF §5)", k, rawTS),
					})
				}
			}
		}
	}

	// Attested Computation fields (§10)
	doc.Runtime = scalarString(lookupMapValue(m, "runtime"))
	doc.ComputationPath = scalarString(lookupMapValue(m, "computation"))
	if pNode := lookupMapValue(m, "parameters"); !isBlankNode(pNode) {
		for _, item := range asNodeList(pNode) {
			if item.Kind != yaml.MappingNode {
				doc.Findings = append(doc.Findings, Finding{
					Path:    doc.RelPath,
					Line:    item.Line + 1,
					Level:   LevelWarning,
					Code:    "W110",
					Message: "parameters entry must be a mapping with required 'name' and 'type' (OKF §10.2)",
				})
				continue
			}
			pName := scalarString(lookupMapValue(item, "name"))
			pType := scalarString(lookupMapValue(item, "type"))
			if pName == "" || pType == "" {
				doc.Findings = append(doc.Findings, Finding{
					Path:    doc.RelPath,
					Line:    item.Line + 1,
					Level:   LevelWarning,
					Code:    "W110",
					Message: "parameters entry missing required 'name' or 'type' (OKF §10.2, §11.2)",
				})
				continue
			}
			req, _ := scalarBool(lookupMapValue(item, "required"))
			doc.Parameters = append(doc.Parameters, ParameterSpec{
				Name:     pName,
				Type:     pType,
				Required: req,
			})
		}
	}
	if execNode := lookupMapValue(m, "executor"); !isBlankNode(execNode) && execNode.Kind == yaml.MappingNode {
		doc.ExecutorResource = scalarString(lookupMapValue(execNode, "resource"))
		doc.ExecutorReceipt = parseStringList(lookupMapValue(execNode, "receipt"))
	}
	if attNode := lookupMapValue(m, "attester"); !isBlankNode(attNode) && attNode.Kind == yaml.MappingNode {
		doc.AttesterResource = scalarString(lookupMapValue(attNode, "resource"))
	}

	if doc.Type == "Attested Computation" {
		doc.HasInlineComputationFence = hasInlineComputationFence(body)
		doc.AttestedDefined = doc.Runtime != "" && doc.AttesterResource != ""
		if doc.Runtime == "" {
			doc.Findings = append(doc.Findings, Finding{
				Path:    doc.RelPath,
				Line:    1,
				Level:   LevelWarning,
				Code:    "W111",
				Message: "Attested Computation missing required 'runtime' key (OKF §10.2)",
			})
		}
		if doc.ComputationPath == "" && !doc.HasInlineComputationFence {
			doc.Findings = append(doc.Findings, Finding{
				Path:    doc.RelPath,
				Line:    1,
				Level:   LevelWarning,
				Code:    "W113",
				Message: "Attested Computation has neither frontmatter 'computation' path nor fenced code block under '# Computation' (OKF §10.3)",
			})
		}
	}
}

func deriveTitleFromPath(relPath string) string {
	stem := strings.TrimSuffix(path.Base(relPath), ".md")
	stem = strings.ReplaceAll(stem, "-", " ")
	stem = strings.ReplaceAll(stem, "_", " ")
	return strings.TrimSpace(stem)
}

// validateLogBody checks OKF §9 log.md heading rules matching upstream validate.py:check_log:
//   - Any `## ` heading outside fenced code not matching ISO YYYY-MM-DD -> E005 (error)
//   - Out-of-order dates (older before newer) -> W118 (warning, NOT error)
func validateLogBody(relPath, body string) []Finding {
	var findings []Finding
	lines := strings.Split(body, "\n")
	inFence := false
	var fenceChar byte
	fenceLen := 0
	prevDate := ""
	for i, rawLine := range lines {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if inFence {
			if isClosingFence(trimmed, fenceChar, fenceLen) {
				inFence = false
			}
			continue
		}
		if ch, n, ok := parseOpeningFence(trimmed); ok {
			inFence = true
			fenceChar = ch
			fenceLen = n
			continue
		}
		if strings.HasPrefix(trimmed, "## ") {
			heading := strings.TrimSpace(strings.TrimRight(strings.TrimPrefix(trimmed, "## "), "#"))
			if !reISOFullDate.MatchString(heading) {
				findings = append(findings, Finding{
					Path:    relPath,
					Line:    i + 1,
					Level:   LevelError,
					Code:    "E005",
					Message: fmt.Sprintf("log.md level-2 heading %q must use ISO YYYY-MM-DD format (OKF §9)", heading),
				})
				continue
			}
			if prevDate != "" && heading > prevDate {
				findings = append(findings, Finding{
					Path:    relPath,
					Line:    i + 1,
					Level:   LevelWarning,
					Code:    "W118",
					Message: fmt.Sprintf("log.md date %s appears after older date %s; newest date should come first (OKF §9)", heading, prevDate),
				})
			}
			prevDate = heading
		}
	}
	return findings
}

// hasInlineComputationFence reports whether body contains a fenced code block
// inside a heading section whose title is "Computation" (OKF §10.3).
func hasInlineComputationFence(body string) bool {
	lines := strings.Split(body, "\n")
	inFence := false
	var fenceChar byte
	fenceLen := 0
	inCompSection := false
	compLevel := 0
	for _, rawLine := range lines {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if inFence {
			if isClosingFence(trimmed, fenceChar, fenceLen) {
				inFence = false
			}
			continue
		}
		if ch, n, ok := parseOpeningFence(trimmed); ok {
			if inCompSection {
				return true
			}
			inFence = true
			fenceChar = ch
			fenceLen = n
			continue
		}
		if lvl, text, ok := parseATXHeading(trimmed); ok {
			if inCompSection && lvl <= compLevel {
				inCompSection = false
			}
			if strings.EqualFold(strings.TrimSpace(text), "computation") {
				inCompSection = true
				compLevel = lvl
			}
		}
	}
	return false
}

func parseOpeningFence(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.IndexByte(trimmed[n:], '`') >= 0 {
		return 0, 0, false
	}
	return ch, n, true
}

func isClosingFence(trimmed string, ch byte, minLen int) bool {
	if len(trimmed) < minLen || trimmed[0] != ch {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func parseATXHeading(trimmed string) (int, string, bool) {
	if len(trimmed) == 0 || trimmed[0] != '#' {
		return 0, "", false
	}
	lvl := 0
	for lvl < len(trimmed) && lvl < 6 && trimmed[lvl] == '#' {
		lvl++
	}
	if lvl == 0 || lvl >= len(trimmed) || (trimmed[lvl] != ' ' && trimmed[lvl] != '\t') {
		return 0, "", false
	}
	text := strings.TrimSpace(strings.TrimRight(trimmed[lvl:], "#"))
	return lvl, text, true
}
