package symbols

import (
	"bytes"
	"strings"
)

type vueScriptBlock struct {
	lang       string // "typescript" or "javascript"
	bodyStart  int
	bodyEnd    int
	lineOffset int // 0-based count of '\n' in src[:bodyStart]
}

// extractVueWithEdges extracts AST symbols and call/import edges from top-level
// <script> and <script setup> blocks inside a Vue Single-File Component (.vue),
// shifting every reported line number back to the original .vue file coordinates.
func extractVueWithEdges(path string, src []byte) ([]Symbol, []Edge, error) {
	blocks := scanVueScriptBlocks(src)
	if len(blocks) == 0 {
		return nil, nil, nil
	}

	var allSyms []Symbol
	var allEdges []Edge
	var firstErr error
	for _, blk := range blocks {
		body := src[blk.bodyStart:blk.bodyEnd]
		if len(bytes.TrimSpace(body)) == 0 {
			continue
		}
		syms, edges, err := extractJSTSWithEdges(blk.lang, path, body)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		for i := range syms {
			syms[i].StartLine += blk.lineOffset
			syms[i].EndLine += blk.lineOffset
		}
		for i := range edges {
			edges[i].Line += blk.lineOffset
			if edges[i].CallerKind == "file" {
				edges[i].CallerStartLine = 1
				edges[i].CallerEndLine += blk.lineOffset
			} else {
				edges[i].CallerStartLine += blk.lineOffset
				edges[i].CallerEndLine += blk.lineOffset
			}
		}
		allSyms = append(allSyms, syms...)
		allEdges = append(allEdges, edges...)
	}
	if len(allSyms) == 0 && len(allEdges) == 0 && firstErr != nil {
		return nil, nil, firstErr
	}
	return allSyms, allEdges, nil
}

func resolveVueScriptLang(rawLang string) string {
	switch strings.ToLower(strings.TrimSpace(rawLang)) {
	case "", "js", "jsx", "mjs", "cjs", "javascript":
		return "javascript"
	case "tsx":
		return "tsx"
	case "ts", "mts", "cts", "typescript":
		return "typescript"
	default:
		return ""
	}
}

func isHTMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

func isTagNameBoundary(b byte) bool {
	return isHTMLSpace(b) || b == '>' || b == '/'
}

func matchTagPrefixFold(src []byte, pos int, prefix string) bool {
	end := pos + len(prefix)
	if end > len(src) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := src[pos+i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	if end == len(src) {
		return true
	}
	return isTagNameBoundary(src[end])
}

func isHTMLAttrNameChar(b byte) bool {
	return !isHTMLSpace(b) && b != '=' && b != '/' && b != '>'
}

// parseHTMLOpenTag parses a tag starting at openPos (pointing right after the tag name).
// It returns endPos (index right after '>'), selfClosing, langAttr, hasSrc, and ok.
func parseHTMLOpenTag(src []byte, openPos int) (endPos int, selfClosing bool, langAttr string, hasSrc bool, ok bool) {
	i := openPos
	for i < len(src) {
		for i < len(src) && isHTMLSpace(src[i]) {
			i++
		}
		if i >= len(src) {
			return 0, false, "", false, false
		}
		if src[i] == '>' {
			return i + 1, selfClosing, langAttr, hasSrc, true
		}
		if src[i] == '/' {
			j := i + 1
			for j < len(src) && isHTMLSpace(src[j]) {
				j++
			}
			if j < len(src) && src[j] == '>' {
				return j + 1, true, langAttr, hasSrc, true
			}
			selfClosing = false
			i++
			continue
		}

		nameStart := i
		for i < len(src) && isHTMLAttrNameChar(src[i]) {
			i++
		}
		if i == nameStart {
			// Skip unexpected character to guarantee forward progress.
			i++
			continue
		}
		attrName := strings.ToLower(string(src[nameStart:i]))
		for i < len(src) && isHTMLSpace(src[i]) {
			i++
		}
		var attrVal string
		if i < len(src) && src[i] == '=' {
			i++
			for i < len(src) && isHTMLSpace(src[i]) {
				i++
			}
			if i >= len(src) {
				return 0, false, "", false, false
			}
			if src[i] == '"' || src[i] == '\'' {
				quote := src[i]
				i++
				valStart := i
				for i < len(src) && src[i] != quote {
					i++
				}
				if i >= len(src) {
					return 0, false, "", false, false
				}
				attrVal = string(src[valStart:i])
				i++
			} else {
				valStart := i
				for i < len(src) && !isHTMLSpace(src[i]) && src[i] != '>' {
					i++
				}
				valEnd := i
				if i < len(src) && src[i] == '>' && valEnd > valStart && src[valEnd-1] == '/' {
					valEnd--
					selfClosing = true
				}
				attrVal = string(src[valStart:valEnd])
			}
		}
		switch attrName {
		case "lang":
			langAttr = attrVal
		case "src":
			hasSrc = true
		}
	}
	return 0, false, "", false, false
}

// findRawTextCloseTag finds the closing tag (e.g. "</script") starting from start.
// It returns bodyEnd (offset of '<') and afterEnd (offset right after '>').
func findRawTextCloseTag(src []byte, start int, tag string) (bodyEnd, afterEnd int, ok bool) {
	prefix := "</" + tag
	i := start
	for i < len(src) {
		rel := bytes.IndexByte(src[i:], '<')
		if rel < 0 {
			return 0, 0, false
		}
		pos := i + rel
		if pos+1 < len(src) && src[pos+1] == '/' && matchTagPrefixFold(src, pos, prefix) {
			j := pos + len(prefix)
			for j < len(src) && isHTMLSpace(src[j]) {
				j++
			}
			if j < len(src) && src[j] == '>' {
				return pos, j + 1, true
			}
		}
		i = pos + 1
	}
	return 0, 0, false
}

func scanVueScriptBlocks(src []byte) []vueScriptBlock {
	var blocks []vueScriptBlock
	templateDepth := 0
	i := 0
	for i < len(src) {
		rel := bytes.IndexByte(src[i:], '<')
		if rel < 0 {
			break
		}
		pos := i + rel

		// Inside <template>, Vue mustache interpolations ({{ ... }}) can contain
		// unspaced comparisons like {{ count<limit }} that must not be parsed as tags.
		// If no closing }} is found (e.g. literal text under v-pre), advance past {{
		// rather than aborting so subsequent <script> blocks are still indexed.
		if templateDepth > 0 {
			if interpRel := bytes.Index(src[i:pos], []byte("{{")); interpRel >= 0 {
				interpStart := i + interpRel + 2
				if endInterp, ok := skipVueInterpolation(src, interpStart); ok {
					i = endInterp
				} else {
					i = interpStart
				}
				continue
			}
		}

		// HTML comment: <!-- ... -->
		if bytes.HasPrefix(src[pos:], []byte("<!--")) {
			endRel := bytes.Index(src[pos+4:], []byte("-->"))
			if endRel < 0 {
				break
			}
			i = pos + 4 + endRel + 3
			continue
		}

		// Closing tags for nested <template> elements.
		if pos+1 < len(src) && src[pos+1] == '/' {
			if templateDepth > 0 && matchTagPrefixFold(src, pos, "</template") {
				j := pos + len("</template")
				for j < len(src) && isHTMLSpace(src[j]) {
					j++
				}
				if j < len(src) && src[j] == '>' {
					templateDepth--
					i = j + 1
					continue
				}
			}
			i = pos + 1
			continue
		}

		// Inside <template>: track nested <template> tags and skip quoted attributes
		// cleanly without treating <script> tags inside templates as SFC scripts.
		if templateDepth > 0 {
			if matchTagPrefixFold(src, pos, "<template") {
				endPos, selfClosing, _, _, ok := parseHTMLOpenTag(src, pos+len("<template"))
				if !ok {
					break
				}
				if !selfClosing {
					templateDepth++
				}
				i = endPos
				continue
			}
			if matchTagPrefixFold(src, pos, "<textarea") {
				endPos, selfClosing, _, _, ok := parseHTMLOpenTag(src, pos+len("<textarea"))
				if !ok {
					break
				}
				if selfClosing {
					i = endPos
					continue
				}
				_, afterEnd, closed := findRawTextCloseTag(src, endPos, "textarea")
				if !closed {
					break
				}
				i = afterEnd
				continue
			}
			// Advance past opening tag attributes safely when a tag name starts at pos+1.
			if pos+1 < len(src) && ((src[pos+1] >= 'a' && src[pos+1] <= 'z') || (src[pos+1] >= 'A' && src[pos+1] <= 'Z')) {
				j := pos + 1
				for j < len(src) && !isTagNameBoundary(src[j]) {
					j++
				}
				if endPos, _, _, _, ok := parseHTMLOpenTag(src, j); ok {
					i = endPos
					continue
				}
			}
			i = pos + 1
			continue
		}

		// Top-level <template>. Non-HTML preprocessor templates (e.g. lang="pug")
		// must be skipped as raw text so expressions like count<limit cannot consume </template>.
		if matchTagPrefixFold(src, pos, "<template") {
			endPos, selfClosing, langAttr, _, ok := parseHTMLOpenTag(src, pos+len("<template"))
			if !ok {
				break
			}
			if selfClosing {
				i = endPos
				continue
			}
			if lang := strings.ToLower(strings.TrimSpace(langAttr)); lang != "" && lang != "html" {
				_, afterEnd, closed := findRawTextCloseTag(src, endPos, "template")
				if !closed {
					break
				}
				i = afterEnd
				continue
			}
			templateDepth++
			i = endPos
			continue
		}

		// Top-level <style>: skip raw text so comments/strings cannot spoof <script>.
		if matchTagPrefixFold(src, pos, "<style") {
			endPos, selfClosing, _, _, ok := parseHTMLOpenTag(src, pos+len("<style"))
			if !ok {
				break
			}
			if selfClosing {
				i = endPos
				continue
			}
			_, afterEnd, closed := findRawTextCloseTag(src, endPos, "style")
			if !closed {
				break
			}
			i = afterEnd
			continue
		}

		// Top-level <script> or <script setup>.
		if matchTagPrefixFold(src, pos, "<script") {
			endPos, selfClosing, langAttr, hasSrc, ok := parseHTMLOpenTag(src, pos+len("<script"))
			if !ok {
				break
			}
			if selfClosing {
				i = endPos
				continue
			}
			bodyEnd, afterEnd, closed := findRawTextCloseTag(src, endPos, "script")
			if !closed {
				break
			}
			if !hasSrc && bodyEnd > endPos {
				if scriptLang := resolveVueScriptLang(langAttr); scriptLang != "" {
					blocks = append(blocks, vueScriptBlock{
						lang:       scriptLang,
						bodyStart:  endPos,
						bodyEnd:    bodyEnd,
						lineOffset: bytes.Count(src[:endPos], []byte{'\n'}),
					})
				}
			}
			i = afterEnd
			continue
		}

		// Any other top-level SFC custom block (e.g. <i18n>, <docs>): skip its
		// entire body through its matching closing tag so text inside custom blocks
		// cannot spoof <script> or alter <template> nesting depth.
		if pos+1 < len(src) && ((src[pos+1] >= 'a' && src[pos+1] <= 'z') || (src[pos+1] >= 'A' && src[pos+1] <= 'Z')) {
			j := pos + 1
			for j < len(src) && !isTagNameBoundary(src[j]) {
				j++
			}
			tagName := string(src[pos+1 : j])
			if endPos, selfClosing, _, _, ok := parseHTMLOpenTag(src, j); ok {
				if selfClosing {
					i = endPos
					continue
				}
				_, afterEnd, closed := findRawTextCloseTag(src, endPos, tagName)
				if !closed {
					break
				}
				i = afterEnd
				continue
			}
		}
		i = pos + 1
	}
	return blocks
}

func skipVueInterpolation(src []byte, start int) (int, bool) {
	var quote byte
	inRegex := false
	inRegexClass := false
	canStartRegex := true
	for i := start; i < len(src); i++ {
		c := src[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == quote {
				quote = 0
				canStartRegex = false
			}
			continue
		}
		if inRegex {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == '[' {
				inRegexClass = true
				continue
			}
			if c == ']' {
				inRegexClass = false
				continue
			}
			if c == '/' && !inRegexClass {
				inRegex = false
				canStartRegex = false
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			quote = c
			continue
		}
		if c == '/' && canStartRegex {
			// Skip line/block comments or start a JS regex literal.
			if i+1 < len(src) && src[i+1] == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				continue
			}
			if i+1 < len(src) && src[i+1] == '*' {
				i += 2
				for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
					i++
				}
				i++
				continue
			}
			inRegex = true
			inRegexClass = false
			continue
		}
		if c == '}' && i+1 < len(src) && src[i+1] == '}' {
			return i + 2, true
		}
		switch {
		case isHTMLSpace(c):
			// Preserve canStartRegex across whitespace.
		case c == ')' || c == ']' || c == '}' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$':
			canStartRegex = false
		default:
			canStartRegex = true
		}
	}
	return 0, false
}
