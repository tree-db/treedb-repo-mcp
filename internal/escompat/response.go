package escompat

import (
	"fmt"
	"net/http"
	"strings"
	"unicode"

	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
)

// esErrorBody models the standard Elasticsearch JSON error envelope.
type esErrorBody struct {
	Error  esErrorDetail `json:"error"`
	Status int           `json:"status"`
}

type esErrorDetail struct {
	RootCause []esErrorCause `json:"root_cause"`
	Type      string         `json:"type"`
	Reason    string         `json:"reason"`
}

type esErrorCause struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
}

// writeESError writes an Elasticsearch-compatible JSON error response.
func writeESError(w http.ResponseWriter, status int, errType, reason string) {
	if errType == "" {
		errType = "parsing_exception"
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	payload := esErrorBody{
		Error: esErrorDetail{
			RootCause: []esErrorCause{{
				Type:   errType,
				Reason: reason,
			}},
			Type:   errType,
			Reason: reason,
		},
		Status: status,
	}
	_ = jsoncodec.NewEncoder(w).Encode(payload)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = jsoncodec.NewEncoder(w).Encode(v)
}

// esClusterStub is returned by GET / on the single-repo daemon when ES compat is enabled.
type esClusterStub struct {
	Name        string        `json:"name"`
	ClusterName string        `json:"cluster_name"`
	ClusterUUID string        `json:"cluster_uuid"`
	Version     esVersionStub `json:"version"`
	Tagline     string        `json:"tagline"`
}

type esVersionStub struct {
	Number                       string `json:"number"`
	BuildFlavor                  string `json:"build_flavor"`
	BuildType                    string `json:"build_type"`
	LuceneVersion                string `json:"lucene_version"`
	MinimumWireCompatibilityVer  string `json:"minimum_wire_compatibility_version"`
	MinimumIndexCompatibilityVer string `json:"minimum_index_compatibility_version"`
}

func defaultClusterStub() esClusterStub {
	return esClusterStub{
		Name:        "treedb-repo-mcp",
		ClusterName: "treedb-repo-mcp",
		ClusterUUID: "treedb-local",
		Version: esVersionStub{
			Number:                       "8.15.0",
			BuildFlavor:                  "default",
			BuildType:                    "treedb",
			LuceneVersion:                "9.11.1",
			MinimumWireCompatibilityVer:  "7.17.0",
			MinimumIndexCompatibilityVer: "7.0.0",
		},
		Tagline: "You Know, for Search",
	}
}

// esSearchResponse models the Elasticsearch /_search response envelope.
type esSearchResponse struct {
	Took     int64         `json:"took"`
	TimedOut bool          `json:"timed_out"`
	Shards   esShardsInfo  `json:"_shards"`
	Hits     esHitsSection `json:"hits"`
}

type esShardsInfo struct {
	Total      int `json:"total"`
	Successful int `json:"successful"`
	Skipped    int `json:"skipped"`
	Failed     int `json:"failed"`
}

type esHitsSection struct {
	Total    esHitsTotal `json:"total"`
	MaxScore *float64    `json:"max_score"`
	Hits     []esHit     `json:"hits"`
}

type esHitsTotal struct {
	Value    int    `json:"value"`
	Relation string `json:"relation"`
}

type esHit struct {
	Index     string              `json:"_index"`
	ID        string              `json:"_id"`
	Score     float64             `json:"_score"`
	Source    map[string]any      `json:"_source,omitempty"`
	Fields    map[string][]any    `json:"fields,omitempty"`
	Highlight map[string][]string `json:"highlight,omitempty"`
}

// internalHit is an intermediate search hit before _source / fields / highlight
// projection and from/size pagination.
type internalHit struct {
	Index   string
	ID      string
	Score   float64
	Source  map[string]any
	Passage string
	Snippet string
}

// SourceFilter controls _source filtering in ES search responses.
type SourceFilter struct {
	Disabled bool
	Includes []string
	Excludes []string
}

// HighlightConfig configures ES highlight output.
type HighlightConfig struct {
	Enabled      bool
	Fields       []string
	PreTag       string
	PostTag      string
	FragmentSize int
}

// applySourceFilter returns a filtered copy of src according to sf.
func applySourceFilter(src map[string]any, sf SourceFilter) map[string]any {
	if sf.Disabled || src == nil {
		return nil
	}
	if len(sf.Includes) == 0 && len(sf.Excludes) == 0 {
		out := make(map[string]any, len(src))
		for k, v := range src {
			out[k] = v
		}
		return out
	}
	out := make(map[string]any)
	for k, v := range src {
		if len(sf.Excludes) > 0 && matchesAnyFieldPattern(k, sf.Excludes) {
			continue
		}
		if len(sf.Includes) > 0 && !matchesAnyFieldPattern(k, sf.Includes) {
			// Check if any include pattern targets a nested key under k (e.g. "meta.lang" or "contacts.phone")
			if filteredVal, ok := filterNestedValue(k, v, sf.Includes, sf.Excludes, false); ok {
				out[k] = filteredVal
			}
			continue
		}
		if len(sf.Excludes) > 0 {
			if filteredVal, ok := filterNestedValue(k, v, nil, sf.Excludes, true); ok {
				out[k] = filteredVal
			}
		} else {
			out[k] = v
		}
	}
	return out
}

func filterNestedValue(prefix string, v any, includes, excludes []string, directInclude bool) (any, bool) {
	switch tv := v.(type) {
	case map[string]any:
		hasChildInclude := len(includes) > 0 && hasNestedFieldPattern(prefix, includes)
		if !directInclude && !hasChildInclude {
			return nil, false
		}
		var subIncludes []string
		if !directInclude {
			subIncludes = includes
		}
		subOut := filterNestedMap(prefix, tv, subIncludes, excludes)
		if len(subOut) > 0 || (directInclude && len(tv) == 0) {
			return subOut, true
		}
		return nil, false
	case []any:
		hasChildInclude := len(includes) > 0 && hasNestedFieldPattern(prefix, includes)
		if !directInclude && !hasChildInclude {
			return nil, false
		}
		var subIncludes []string
		if !directInclude {
			subIncludes = includes
		}
		filtered := make([]any, 0, len(tv))
		for _, elem := range tv {
			if fv, ok := filterNestedValue(prefix, elem, subIncludes, excludes, directInclude); ok {
				filtered = append(filtered, fv)
			}
		}
		if len(filtered) > 0 || (directInclude && len(tv) == 0) {
			return filtered, true
		}
		return nil, false
	default:
		if !directInclude {
			return nil, false
		}
		return v, true
	}
}

func filterNestedMap(prefix string, m map[string]any, includes, excludes []string) map[string]any {
	out := make(map[string]any)
	for k, v := range m {
		full := prefix + "." + k
		if len(excludes) > 0 && matchesAnyFieldPattern(full, excludes) {
			continue
		}
		directInclude := len(includes) == 0 || matchesAnyFieldPattern(full, includes)
		if fv, ok := filterNestedValue(full, v, includes, excludes, directInclude); ok {
			out[k] = fv
		}
	}
	return out
}

func hasNestedFieldPattern(prefix string, patterns []string) bool {
	dotPrefix := prefix + "."
	for _, p := range patterns {
		if strings.HasPrefix(p, dotPrefix) {
			return true
		}
	}
	return false
}

func matchesAnyFieldPattern(field string, patterns []string) bool {
	for _, p := range patterns {
		if p == "*" || p == field {
			return true
		}
		if strings.HasSuffix(p, ".*") {
			base := strings.TrimSuffix(p, ".*")
			if field == base || strings.HasPrefix(field, base+".") {
				return true
			}
		}
		if strings.HasSuffix(p, "*") {
			base := strings.TrimSuffix(p, "*")
			if strings.HasPrefix(field, base) {
				return true
			}
		}
	}
	return false
}

// buildHitFields computes the ES "fields" response object for a hit.
func buildHitFields(h internalHit, requested []string) map[string][]any {
	if len(requested) == 0 {
		return nil
	}
	out := make(map[string][]any, len(requested))
	for _, f := range requested {
		if f == "_passage" {
			p := h.Passage
			if p == "" {
				p = h.Snippet
			}
			if p == "" && h.Source != nil {
				if body, ok := h.Source["body"].(string); ok {
					p = truncateRunes(body, 600)
				}
			}
			if p != "" {
				out["_passage"] = []any{p}
			}
			continue
		}
		if val, ok := lookupFieldValue(h.Source, f); ok && val != nil {
			if slice, isSlice := val.([]any); isSlice {
				out[f] = slice
			} else if strSlice, isStrSlice := val.([]string); isStrSlice {
				vals := make([]any, len(strSlice))
				for i, s := range strSlice {
					vals[i] = s
				}
				out[f] = vals
			} else {
				out[f] = []any{val}
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// buildHitHighlight builds simple ES highlight fragments wrapping matched query terms.
func buildHitHighlight(h internalHit, cfg HighlightConfig, terms []string) map[string][]string {
	if !cfg.Enabled {
		return nil
	}
	pre := cfg.PreTag
	if pre == "" {
		pre = "<em>"
	}
	post := cfg.PostTag
	if post == "" {
		post = "</em>"
	}
	fragSize := cfg.FragmentSize
	if fragSize <= 0 {
		fragSize = 200
	}
	fields := cfg.Fields
	if len(fields) == 0 {
		fields = []string{"body", "title"}
	}
	hlTerms := make([]string, 0, len(terms))
	seen := make(map[string]struct{}, len(terms))
	for _, raw := range terms {
		for _, tok := range tokenizeForMatch(raw) {
			if len(tok) < 2 {
				continue
			}
			if _, ok := seen[tok]; !ok {
				seen[tok] = struct{}{}
				hlTerms = append(hlTerms, tok)
			}
		}
	}
	out := make(map[string][]string)
	for _, f := range fields {
		if f == "*" {
			f = "body"
		}
		var text string
		if val, ok := lookupFieldValue(h.Source, f); ok {
			if s, ok := val.(string); ok {
				text = s
			}
		}
		if text == "" && f == "body" {
			if h.Passage != "" {
				text = h.Passage
			} else if h.Snippet != "" {
				text = h.Snippet
			}
		}
		if text == "" {
			continue
		}
		frag := highlightFragment(text, hlTerms, pre, post, fragSize)
		if frag != "" {
			out[f] = []string{frag}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func highlightFragment(text string, lowerTerms []string, pre, post string, maxChars int) string {
	lower := strings.ToLower(text)
	firstIdx := -1
	for _, t := range lowerTerms {
		if idx := strings.Index(lower, t); idx >= 0 {
			if firstIdx < 0 || idx < firstIdx {
				firstIdx = idx
			}
		}
	}
	if firstIdx < 0 {
		return ""
	}
	start := firstIdx - maxChars/3
	if start < 0 {
		start = 0
	}
	end := start + maxChars
	if end > len(text) {
		end = len(text)
	}
	// Align to UTF-8 rune boundaries safely.
	for start > 0 && (text[start]&0xC0) == 0x80 {
		start--
	}
	for end < len(text) && (text[end]&0xC0) == 0x80 {
		end++
	}
	window := text[start:end]
	if len(lowerTerms) == 0 {
		return window
	}
	// Wrap case-insensitive occurrences of lowerTerms in window using rune
	// positions so Unicode characters whose lowercase form changes UTF-8 byte
	// length (e.g. 'İ') never cause out-of-bounds slicing.
	origRunes := []rune(window)
	lowerRunes := make([]rune, len(origRunes))
	for idx, r := range origRunes {
		lowerRunes[idx] = unicode.ToLower(r)
	}
	termRunes := make([][]rune, 0, len(lowerTerms))
	for _, t := range lowerTerms {
		if tr := []rune(t); len(tr) > 0 {
			termRunes = append(termRunes, tr)
		}
	}
	var b strings.Builder
	i := 0
	for i < len(origRunes) {
		matchedLen := 0
		for _, tr := range termRunes {
			if len(tr) > matchedLen && i+len(tr) <= len(lowerRunes) {
				ok := true
				for k := range tr {
					if lowerRunes[i+k] != tr[k] {
						ok = false
						break
					}
				}
				if ok {
					matchedLen = len(tr)
				}
			}
		}
		if matchedLen > 0 {
			b.WriteString(pre)
			b.WriteString(string(origRunes[i : i+matchedLen]))
			b.WriteString(post)
			i += matchedLen
		} else {
			b.WriteRune(origRunes[i])
			i++
		}
	}
	return b.String()
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	count := 0
	for idx := range s {
		if count >= maxRunes {
			return s[:idx]
		}
		count++
	}
	return s
}

// lookupFieldValue resolves a possibly dotted field path (e.g. "meta.lang" or "lang")
// against a document source map.
func lookupFieldValue(src map[string]any, field string) (any, bool) {
	if src == nil || field == "" {
		return nil, false
	}
	if v, ok := src[field]; ok {
		return v, true
	}
	if strings.Contains(field, ".") {
		parts := strings.Split(field, ".")
		var cur any = src
		for _, p := range parts {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			v, exists := m[p]
			if !exists {
				return nil, false
			}
			cur = v
		}
		return cur, true
	}
	// Also check inside "meta" sub-object for convenience (e.g. "lang" -> meta.lang).
	if meta, ok := src["meta"].(map[string]any); ok {
		if v, exists := meta[field]; exists {
			return v, true
		}
	}
	return nil, false
}

// stringifyValue converts a JSON scalar value to a comparable string.
func stringifyValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int:
		return fmt.Sprintf("%d", x)
	case int64:
		return fmt.Sprintf("%d", x)
	case float64:
		return fmt.Sprintf("%g", x)
	default:
		return fmt.Sprintf("%v", x)
	}
}
