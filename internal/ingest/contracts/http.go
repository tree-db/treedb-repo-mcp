// Copyright 2026 TreeDB Contributors.
//
// Portions of this file are adapted from zzet/gortex (internal/contracts/http.go
// and internal/contracts/contract.go), licensed under the Apache License,
// Version 2.0 (see THIRD_PARTY_LICENSES/APACHE-2.0.txt).

package contracts

import (
	"bytes"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/tree-db/treedb-repo-mcp/internal/ingest/symbols"
)

// ContractsVersion is bumped whenever the HTTP contract extraction format or
// coverage changes materially so incremental sync can backfill cleanly.
const ContractsVersion = "v1"

// MaxSourceBytes caps per-file scanning to match internal/ingest/symbols.
const MaxSourceBytes = symbols.MaxSourceBytes

// Role identifies whether a contract site exposes (provider) or calls (consumer)
// an HTTP endpoint.
type Role string

const (
	RoleProvider Role = "provider"
	RoleConsumer Role = "consumer"
)

// HTTPContract represents a single detected HTTP route provider or consumer
// extracted from source code.
type HTTPContract struct {
	ContractID          string   `json:"contract_id"` // canonical "http::METHOD::/normalized/path"
	Method              string   `json:"method"`      // GET, POST, PUT, DELETE, PATCH, HEAD, OPTIONS, ANY
	Path                string   `json:"path"`        // normalized path, e.g. "/users/{param}"
	WirePath            string   `json:"wire_path,omitempty"`
	RawPath             string   `json:"raw_path,omitempty"`
	ParamNames          []string `json:"param_names,omitempty"`
	Role                Role     `json:"role"`
	Framework           string   `json:"framework"`
	Lang                string   `json:"lang"`
	FilePath            string   `json:"file_path"`
	Line                int      `json:"line"` // 1-based inclusive
	SymbolName          string   `json:"symbol_name,omitempty"`
	HandlerName         string   `json:"handler_name,omitempty"`
	Confidence          float64  `json:"confidence"` // 0.0 - 1.0
	Subtree             bool     `json:"subtree,omitempty"`
	NoImplicitHead      bool     `json:"no_implicit_head,omitempty"`
	CaseSensitive       bool     `json:"case_sensitive,omitempty"`
	StrictTrailingSlash bool     `json:"strict_trailing_slash,omitempty"`
}

// CanonicalContractID builds the canonical HTTP contract identifier
// "http::METHOD::/normalized/path".
func CanonicalContractID(method, normPath string) string {
	m := NormalizeHTTPMethod(method)
	p := normPath
	if p == "" {
		p = "/"
	}
	return "http::" + m + "::" + p
}

// NormalizeHTTPMethod normalizes HTTP method names and framework aliases
// (e.g. "ALL" -> "ANY", "DEL" -> "DELETE", "http.MethodGet" -> "GET").
func NormalizeHTTPMethod(raw string) string {
	m := strings.TrimSpace(raw)
	if m == "" {
		return "ANY"
	}
	if strings.HasPrefix(m, "http.Method") {
		m = strings.TrimPrefix(m, "http.Method")
	}
	m = strings.ToUpper(m)
	switch m {
	case "GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS", "ANY":
		return m
	case "DEL":
		return "DELETE"
	case "ALL", "*":
		return "ANY"
	default:
		return m
	}
}

var (
	// Leading template-literal base URL prefix: ${API_URL}/v1/users, /${BASE_URL}/v1/users,
	// or Python f-string {base_url}/v1/users (boundary checked in Go).
	tplBasePrefixRE       = regexp.MustCompile(`^/?(?:\$\{[^}]+\}|\{[A-Za-z_]\w*(?:\.[A-Za-z_]\w*)*\})`)
	jsTplBasePrefixRE     = regexp.MustCompile(`^/?\$\{[^}]+\}`)
	pyFStringBasePrefixRE = regexp.MustCompile(`^/?\{[A-Za-z_]\w*(?:\.[A-Za-z_]\w*)*\}`)

	// Inline JS/TS template expression ${expr} (may contain member access or calls).
	tplExprRE = regexp.MustCompile(`\$\{([^}]+)\}`)

	// Path parameter placeholders across Express/Gin/Echo/Chi/FastAPI/Flask/Go 1.22:
	//   :id
	//   <int:id> or <id>
	//   {id}, {id:regex}, {id...}
	pathParamRE = regexp.MustCompile(`:([A-Za-z_]\w*)|<([A-Za-z_]\w*(?::[A-Za-z_]\w*)?)>|\{([^}]+)\}`)

	// Go 1.22+ net/http ServeMux and FastAPI recognize brace-delimited wildcards ({id});
	// Flask/Django recognize angle-bracket converters (<int:id>, <id>);
	// Express/Fastify/Koa/NestJS recognize colon parameters (:id).
	braceParamRE         = regexp.MustCompile(`\{([^}]+)\}`)
	angleParamRE         = regexp.MustCompile(`<([A-Za-z_]\w*(?::[A-Za-z_]\w*)?)>`)
	colonParamRE         = regexp.MustCompile(`:([A-Za-z_]\w*)`)
	braceAndAngleParamRE = regexp.MustCompile(`<([A-Za-z_]\w*(?::[A-Za-z_]\w*)?)>|\{([^}]+)\}`)

	// Multi-slash collapse.
	multiSlashRE = regexp.MustCompile(`/+`)

	// Go 1.22+ net/http ServeMux trailing catch-all wildcard: /files/{path...} or /{path...}.
	netHTTPCatchAllRE = regexp.MustCompile(`^(.*)/\{[A-Za-z_]\w*\.\.\.\}$`)

	// Go 1.22+ net/http ServeMux exact-end anchor: /{$} or /items/{$}.
	netHTTPExactEndRE = regexp.MustCompile(`/\{\$\}$`)
)

// HasLeadingHTTPURLScheme reports whether raw begins with an RFC 3986 URL
// scheme (e.g. "https://..."), ignoring any "://" inside query/fragment text.
func HasLeadingHTTPURLScheme(raw string) bool {
	_, _, ok := extractLeadingScheme(strings.TrimSpace(raw))
	return ok
}

// extractLeadingScheme parses an RFC 3986 URL scheme only when it appears at
// the start of s (e.g. "https://example.com/v1"), ignoring any "://" inside a
// path or query string (e.g. "/v1/search?next=https://example.com").
func extractLeadingScheme(s string) (scheme, rest string, ok bool) {
	idx := strings.Index(s, "://")
	if idx <= 0 {
		return "", "", false
	}
	for i := 0; i < idx; i++ {
		c := s[i]
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
				return "", "", false
			}
		} else {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.') {
				return "", "", false
			}
		}
	}
	return s[:idx], s[idx+3:], true
}

// NormalizeHTTPPath normalizes an HTTP route or URL path into a canonical
// framework-agnostic form and returns the normalized path along with the
// original parameter names in declaration order.
//
// Transformations:
//   - Strips surrounding whitespace and quotes.
//   - Strips leading URL scheme + host (e.g. https://api.example.com/v1/users -> /v1/users).
//   - Strips query string (?...) and fragment (#...).
//   - Strips leading template base URL prefixes (e.g. ${API_URL}/users -> /users).
//   - Normalizes :param, {param}, <type:param>, <param>, and ${expr} segments to {param}.
//   - Collapses duplicate slashes, ensures a leading '/', and trims trailing '/' (except root).
type pathParamMode int

const (
	paramModeAll pathParamMode = iota
	paramModeBraceOnly
	paramModeAngleOnly
	paramModeColonOnly
	paramModeBraceAndAngle
	paramModeJSTemplate
	paramModePythonFString
	paramModeLiteral
)

func NormalizeHTTPPath(raw string) (string, []string) {
	return normalizeHTTPPath(raw, true, paramModeAll, false)
}

// NormalizeHTTPLookupPath normalizes a relative route-pattern lookup query
// (e.g. "/users/" or "/users/:id"), keeping route parameter normalization while
// preserving non-root trailing slashes for slash-sensitive frameworks.
func NormalizeHTTPLookupPath(raw string) (string, []string) {
	return normalizeHTTPPath(raw, true, paramModeAll, true)
}

// NormalizeHTTPURL normalizes a concrete consumer URL (e.g.
// "https://svc/urn:uuid" or "https://svc/files/{param}"), preserving literal
// colons, angle brackets, braces (%7B/%7D), and non-root trailing slashes
// while stripping scheme/authority/query.
func NormalizeHTTPURL(raw string) (string, []string) {
	return normalizeHTTPPath(raw, true, paramModeLiteral, true)
}

// NormalizeHTTPWireLookupPath normalizes a lookup query without percent-decoding
// and percent-encodes non-wire path characters (spaces, non-ASCII, etc.) so
// raw-pathname frameworks (Express/NestJS) can be probed with wire escapes intact.
func NormalizeHTTPWireLookupPath(raw string, concreteURL bool) (string, []string) {
	pMode := paramModeAll
	if concreteURL {
		pMode = paramModeLiteral
	}
	wp, params := normalizeHTTPPathWithOpts(raw, true, pMode, true, true, false, false, false)
	return percentEncodeWirePath(wp), params
}

// percentEncodeWirePath percent-encodes characters in the WHATWG URL path
// percent-encode set (spaces, controls, non-ASCII bytes, `"`, `#`, `<`, `>`,
// `?`, “ ` “, `{`, `}`) while preserving `{param}` placeholders and existing
// `%XX` sequences.
func percentEncodeWirePath(p string) string {
	const hexDigits = "0123456789ABCDEF"
	needsEncode := func(b byte) bool {
		if b <= 0x20 || b >= 0x7f {
			return true
		}
		switch b {
		case '"', '#', '<', '>', '?', '`', '{', '}':
			return true
		}
		return false
	}
	hasAny := false
	for i := 0; i < len(p); i++ {
		if strings.HasPrefix(p[i:], "{param}") {
			i += len("{param}") - 1
			continue
		}
		if needsEncode(p[i]) {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return p
	}
	var b strings.Builder
	b.Grow(len(p) + 12)
	for i := 0; i < len(p); {
		if strings.HasPrefix(p[i:], "{param}") {
			b.WriteString("{param}")
			i += len("{param}")
			continue
		}
		c := p[i]
		if needsEncode(c) {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
		} else {
			b.WriteByte(c)
		}
		i++
	}
	return b.String()
}

func normalizeHTTPPath(raw string, stripQuery bool, paramMode pathParamMode, preserveTrailingSlash bool) (string, []string) {
	return normalizeHTTPPathWithOpts(raw, stripQuery, paramMode, preserveTrailingSlash, preserveTrailingSlash, true, false, false)
}

func normalizeHTTPPathWithOpts(raw string, stripQuery bool, paramMode pathParamMode, preserveTrailingSlash bool, preserveInternalSlashes bool, decodePercentEscapes bool, isFetch bool, preserveWhitespace bool) (string, []string) {
	p := raw
	if !preserveWhitespace {
		p = strings.TrimSpace(raw)
		if len(p) >= 2 && ((p[0] == '"' && p[len(p)-1] == '"') || (p[0] == '\'' && p[len(p)-1] == '\'') || (p[0] == '`' && p[len(p)-1] == '`')) {
			p = strings.TrimSpace(p[1 : len(p)-1])
		}
	}
	if p == "" {
		return "/", nil
	}

	// For JS/TS template literals and Python f-strings, identify source-level
	// substitution boundaries and decode literal chunks BEFORE scheme, authority,
	// query, and fragment parsing. Replacing real substitutions with NUL-delimited
	// tokens (`\x01<idx>\x01`) ensures that:
	//  - escaped URL delimiters (`\u002f`, `\u003f`, `\u0023`, `\\`) affect
	//    scheme/authority/query boundaries identically to runtime evaluation;
	//  - characters inside expressions (`?`, `/`, `"}"`, `/}/`, `//`) never
	//    confuse URL boundary scanning;
	//  - literal `{` / `}` in decoded chunks become `%7B` / `%7D` without
	//    colliding with real `{param}` placeholders.
	var exprNames []string
	if paramMode == paramModeJSTemplate || paramMode == paramModePythonFString {
		p, exprNames = decodeTemplateToTokens(p, paramMode == paramModeJSTemplate)
	}
	if isFetch {
		if strings.ContainsAny(p, "\t\n\r") {
			p = strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(p)
		}
		if strings.ContainsRune(p, '\\') {
			p = normalizeFetchURLBackslashes(p)
		}
	}

	jsExprSyntax := false
	findQueryOrFrag := func(s string) int {
		if paramMode == paramModeLiteral || paramMode == paramModeJSTemplate || paramMode == paramModePythonFString {
			return strings.IndexAny(s, "?#")
		}
		return indexTopLevelQueryOrFragment(s, jsExprSyntax)
	}
	if stripQuery {
		// Strip leading scheme + authority (http://host/path, https://host/path)
		// or protocol-relative authority (//host/path). Query/fragment are stripped
		// before searching for the path slash so a query parameter containing "://"
		// or "/" is never mistaken for the path.
		if _, rest, ok := extractLeadingScheme(p); ok {
			if q := findQueryOrFrag(rest); q >= 0 {
				rest = rest[:q]
			}
			if slash := strings.IndexByte(rest, '/'); slash >= 0 {
				p = rest[slash:]
			} else {
				p = "/"
			}
		} else if strings.HasPrefix(p, "//") && len(p) > 2 && p[2] != '/' {
			rest := p[2:]
			if q := findQueryOrFrag(rest); q >= 0 {
				rest = rest[:q]
			}
			host := rest
			slash := strings.IndexByte(rest, '/')
			if slash >= 0 {
				host = rest[:slash]
			}
			// For concrete/template consumer URLs, any non-empty protocol-relative
			// `//host/path` (including single-label hostnames like `//api/users`)
			// is a URL authority per RFC 3986 / WHATWG URL. For route patterns
			// (`paramModeAll`/`paramModeBraceOnly`), only treat `//host/path` as an
			// authority when host looks like a domain/host:port/localhost so
			// duplicate leading slashes like `//v1///health///` collapse cleanly.
			isConsumerMode := paramMode == paramModeLiteral || paramMode == paramModeJSTemplate || paramMode == paramModePythonFString
			if (isConsumerMode && host != "") || strings.ContainsAny(host, ".:") || strings.EqualFold(host, "localhost") {
				if slash >= 0 {
					p = rest[slash:]
				} else {
					p = "/"
				}
			}
		}

		// Strip query string and fragment before param normalization so query
		// interpolations like ?id=${id} do not become path parameters, while
		// ignoring `?`/`#` inside balanced `{...}` parameter regex constraints
		// such as `/users/{id:(?:[0-9]+)}`.
		if idx := findQueryOrFrag(p); idx >= 0 {
			p = p[:idx]
		}
	}

	// Strip Go 1.22+ ServeMux exact-end anchor /{$} before param normalization,
	// preserving the trailing slash for non-root exact-end paths (e.g. `/a/{$}` -> `/a/`).
	hasExactEnd := false
	if (paramMode == paramModeAll || paramMode == paramModeBraceOnly) && netHTTPExactEndRE.MatchString(p) {
		hasExactEnd = true
		p = netHTTPExactEndRE.ReplaceAllString(p, "/")
	}

	// Strip leading base-URL template placeholder (e.g. ${API_URL}/users or {base_url}/users).
	// Only strip when it is followed by '/' or end-of-string, and never strip a
	// rooted path like "/${tenant}/orders" or "/{id}".
	switch paramMode {
	case paramModeAll, paramModeBraceOnly:
		if !strings.HasPrefix(p, "/") {
			if loc := tplBasePrefixRE.FindStringIndex(p); loc != nil && (loc[1] == len(p) || p[loc[1]] == '/') {
				p = p[loc[1]:]
			}
		}
	case paramModeJSTemplate, paramModePythonFString:
		if strings.HasPrefix(p, "\x01") {
			if endTok := strings.IndexByte(p[1:], '\x01'); endTok >= 0 {
				after := endTok + 2
				if after == len(p) || p[after] == '/' {
					p = p[after:]
				}
			}
		}
	}

	var paramNames []string
	switch paramMode {
	case paramModeLiteral:
		// Non-interpolated consumer URL: literal `{` and `}` are path characters
		// (encoded as %7B / %7D on the wire), not parameter placeholders.
		p = strings.ReplaceAll(p, "{", "%7B")
		p = strings.ReplaceAll(p, "}", "%7D")
	case paramModeJSTemplate, paramModePythonFString:
		p, paramNames = restoreTemplateTokens(p, exprNames)
	default:
		// Convert inline JS/TS template expressions ${expr} -> {expr} so the unified
		// pathParamRE pass below normalizes them to {param} while preserving param names.
		p = tplExprRE.ReplaceAllStringFunc(p, func(m string) string {
			sub := tplExprRE.FindStringSubmatch(m)
			if len(sub) < 2 {
				return "{param}"
			}
			expr := strings.TrimSpace(sub[1])
			return "{" + cleanParamExpr(expr) + "}"
		})

		// Normalize balanced brace-delimited route parameters with regex quantifiers
		// (e.g. Chi `/users/{id:[0-9]{1,6}}` -> `/users/{id}`) and Express 4 inline
		// parenthesized parameter constraints (e.g. `/users/:id([0-9]+)` -> `/users/:id`)
		// before paramRE so constraints do not remain as literal path suffixes.
		if paramMode == paramModeAll || paramMode == paramModeBraceOnly || paramMode == paramModeBraceAndAngle {
			p = stripBalancedBraceParamConstraints(p)
		}
		if paramMode == paramModeAll || paramMode == paramModeColonOnly {
			p = stripExpressColonParamConstraints(p)
		}
		// Frameworks whose route syntax does not treat `{...}` as a parameter
		// (Flask/Django, Express/Fastify/Koa/NestJS) match literal braces, which
		// are percent-encoded as %7B/%7D in consumer URLs.
		if paramMode == paramModeAngleOnly || paramMode == paramModeColonOnly {
			p = strings.ReplaceAll(p, "{", "%7B")
			p = strings.ReplaceAll(p, "}", "%7D")
		}

		paramRE := pathParamRE
		switch paramMode {
		case paramModeBraceOnly:
			paramRE = braceParamRE
		case paramModeAngleOnly:
			paramRE = angleParamRE
		case paramModeColonOnly:
			paramRE = colonParamRE
		case paramModeBraceAndAngle:
			paramRE = braceAndAngleParamRE
		}
		p = paramRE.ReplaceAllStringFunc(p, func(m string) string {
			sub := paramRE.FindStringSubmatch(m)
			var name string
			for i := 1; i < len(sub); i++ {
				if sub[i] != "" {
					name = sub[i]
					break
				}
			}
			// Strip Flask/Django converter prefix (<int:id> -> id).
			if idx := strings.IndexByte(name, ':'); idx >= 0 {
				// Distinguish <int:id> (converter before colon) from {id:[0-9]+} (regex after colon).
				if strings.HasPrefix(m, "<") {
					name = name[idx+1:]
				} else {
					name = name[:idx]
				}
			}
			name = strings.TrimSuffix(name, "...")
			name = strings.TrimSpace(name)
			if name != "" {
				paramNames = append(paramNames, name)
			}
			return "{param}"
		})
	}

	if decodePercentEscapes {
		// Canonicalize URL percent-escapes (e.g. `/caf%C3%A9` -> `/café`) while
		// preserving encoded slash segment boundaries (`%2F`).
		p = canonicalizePercentEscapes(p)
	}

	// Ensure leading slash.
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	// Collapse duplicate slashes only when internal empty segments are not
	// preserved (e.g. generic NormalizeHTTPPath, net/http ServeMux).
	// Consumer URLs and non-ServeMux providers (Express/Koa/NestJS, Fastify,
	// Flask/FastAPI, Gin/Echo/Chi) preserve internal empty segments (`/a//b` != `/a/b`).
	if !preserveInternalSlashes {
		p = multiSlashRE.ReplaceAllString(p, "/")
	}
	// Strip trailing slash except root (and exact-end ServeMux `/a/{$}` or
	// concrete consumer URLs / slash-sensitive providers).
	keepTrailingSlash := hasExactEnd || (preserveTrailingSlash && len(p) > 1 && strings.HasSuffix(p, "/"))
	if len(p) > 1 && !keepTrailingSlash {
		if preserveInternalSlashes {
			p = strings.TrimSuffix(p, "/")
		} else {
			p = strings.TrimRight(p, "/")
		}
		if p == "" {
			p = "/"
		}
	}
	return p, paramNames
}

// decodeTemplateToTokens decodes backslash escapes in the literal chunks of a
// raw JS/TS template literal (jsTemplate=true) or Python f-string (jsTemplate=false),
// escapes literal `{`/`}` to `%7B`/`%7D`, and replaces real substitution expressions
// with `\x01<idx>\x01` tokens while recording their cleaned parameter names.
func decodeTemplateToTokens(raw string, jsTemplate bool) (string, []string) {
	flushLit := func(b *strings.Builder, seg string) {
		if seg == "" {
			return
		}
		if strings.ContainsRune(seg, '\\') {
			if jsTemplate {
				seg = decodeJSRouteLiteralEscapes(seg)
			} else {
				seg = decodeRouteLiteralEscapes(seg)
			}
		}
		seg = strings.ReplaceAll(seg, "{", "%7B")
		seg = strings.ReplaceAll(seg, "}", "%7D")
		b.WriteString(seg)
	}
	var b strings.Builder
	b.Grow(len(raw))
	var names []string
	litStart := 0
	for i := 0; i < len(raw); {
		if raw[i] == '\\' && i+1 < len(raw) {
			i += 2
			continue
		}
		if jsTemplate {
			if raw[i] == '$' && i+1 < len(raw) && raw[i+1] == '{' {
				if closeIdx := findMatchingExprBrace(raw, i+1, true); closeIdx > i+1 {
					flushLit(&b, raw[litStart:i])
					expr := strings.TrimSpace(raw[i+2 : closeIdx])
					idx := len(names)
					names = append(names, cleanParamExpr(expr))
					b.WriteByte('\x01')
					b.WriteString(strconv.Itoa(idx))
					b.WriteByte('\x01')
					i = closeIdx + 1
					litStart = i
					continue
				}
			}
			i++
			continue
		}
		// Python f-string
		if raw[i] == '{' {
			flushLit(&b, raw[litStart:i])
			if i+1 < len(raw) && raw[i+1] == '{' {
				b.WriteString("%7B")
				i += 2
				litStart = i
				continue
			}
			if closeIdx := findMatchingExprBrace(raw, i, false); closeIdx > i {
				expr := strings.TrimSpace(raw[i+1 : closeIdx])
				if cut := strings.IndexAny(expr, "!:"); cut >= 0 {
					expr = strings.TrimSpace(expr[:cut])
				}
				idx := len(names)
				names = append(names, cleanParamExpr(expr))
				b.WriteByte('\x01')
				b.WriteString(strconv.Itoa(idx))
				b.WriteByte('\x01')
				i = closeIdx + 1
				litStart = i
				continue
			}
			b.WriteString("%7B")
			i++
			litStart = i
			continue
		}
		if raw[i] == '}' {
			flushLit(&b, raw[litStart:i])
			if i+1 < len(raw) && raw[i+1] == '}' {
				b.WriteString("%7D")
				i += 2
				litStart = i
				continue
			}
			b.WriteString("%7D")
			i++
			litStart = i
			continue
		}
		i++
	}
	flushLit(&b, raw[litStart:])
	return b.String(), names
}

// restoreTemplateTokens replaces surviving `\x01<idx>\x01` tokens in p with
// `{param}` and collects their corresponding parameter names.
func restoreTemplateTokens(p string, exprNames []string) (string, []string) {
	if !strings.ContainsRune(p, '\x01') {
		return p, nil
	}
	var b strings.Builder
	b.Grow(len(p))
	var paramNames []string
	for i := 0; i < len(p); {
		if p[i] == '\x01' {
			if end := strings.IndexByte(p[i+1:], '\x01'); end >= 0 {
				idxStr := p[i+1 : i+1+end]
				if idx, err := strconv.Atoi(idxStr); err == nil && idx >= 0 && idx < len(exprNames) {
					if exprNames[idx] != "" {
						paramNames = append(paramNames, exprNames[idx])
					}
					b.WriteString("{param}")
					i = i + 1 + end + 1
					continue
				}
			}
		}
		b.WriteByte(p[i])
		i++
	}
	return b.String(), paramNames
}

// normalizeFetchURLBackslashes converts literal `\` to `/` before any `?` or `#`
// delimiter per WHATWG URL special-scheme parsing (used by Fetch before authority
// and path extraction).
func normalizeFetchURLBackslashes(raw string) string {
	end := strings.IndexAny(raw, "?#")
	if end < 0 {
		return strings.ReplaceAll(raw, "\\", "/")
	}
	return strings.ReplaceAll(raw[:end], "\\", "/") + raw[end:]
}

// normalizeFetchJSTemplateBackslashes converts escaped literal backslashes
// (`\\`, `\x5c`, `\u005c`) in the non-expression chunks of a raw JS/TS template
// literal into `/` before any `?` or `#` delimiter so authority/path extraction
// sees Fetch-normalized separators while preserving `${...}` boundaries.
func normalizeFetchJSTemplateBackslashes(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); {
		if raw[i] == '?' || raw[i] == '#' {
			b.WriteString(raw[i:])
			break
		}
		if raw[i] == '$' && i+1 < len(raw) && raw[i+1] == '{' {
			if closeIdx := findMatchingExprBrace(raw, i+1, true); closeIdx > i+1 {
				b.WriteString(raw[i : closeIdx+1])
				i = closeIdx + 1
				continue
			}
		}
		if raw[i] == '\\' && i+1 < len(raw) {
			if raw[i+1] == '\\' {
				b.WriteByte('/')
				i += 2
				continue
			}
			if raw[i+1] == 'x' && i+4 <= len(raw) && strings.EqualFold(raw[i+2:i+4], "5c") {
				b.WriteByte('/')
				i += 4
				continue
			}
			if raw[i+1] == 'u' && i+6 <= len(raw) && strings.EqualFold(raw[i+2:i+6], "005c") {
				b.WriteByte('/')
				i += 6
				continue
			}
			b.WriteString(raw[i : i+2])
			i += 2
			continue
		}
		b.WriteByte(raw[i])
		i++
	}
	return b.String()
}

// resolveFetchDotSegments applies WHATWG URL dot-segment resolution (`.` / `..`
// and percent-encoded `%2e` variants) to a normalized Fetch consumer path.
func resolveFetchDotSegments(p string) string {
	if !strings.Contains(p, ".") && !strings.Contains(p, "%2e") && !strings.Contains(p, "%2E") {
		return p
	}
	hadTrailingSlash := len(p) > 1 && strings.HasSuffix(p, "/")
	body := strings.TrimPrefix(p, "/")
	if hadTrailingSlash {
		body = strings.TrimSuffix(body, "/")
	}
	rawSegs := strings.Split(body, "/")
	stack := make([]string, 0, len(rawSegs))
	endedWithDot := false
	for idx, seg := range rawSegs {
		isLast := idx == len(rawSegs)-1
		if strings.EqualFold(seg, ".") || strings.EqualFold(seg, "%2e") {
			if isLast {
				endedWithDot = true
			}
			continue
		}
		if strings.EqualFold(seg, "..") || strings.EqualFold(seg, ".%2e") || strings.EqualFold(seg, "%2e.") || strings.EqualFold(seg, "%2e%2e") {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			if isLast {
				endedWithDot = true
			}
			continue
		}
		stack = append(stack, seg)
	}
	if len(stack) == 0 {
		return "/"
	}
	out := "/" + strings.Join(stack, "/")
	if hadTrailingSlash || endedWithDot {
		out += "/"
	}
	return out
}

// canonicalizePercentEscapes decodes valid %XX URL percent-escapes in a path
// while preserving encoded slash segment boundaries (%2F/%2f -> %2F) and
// leaving malformed escapes untouched.
func canonicalizePercentEscapes(p string) string {
	if !strings.ContainsRune(p, '%') {
		return p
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
	var b strings.Builder
	b.Grow(len(p))
	for i := 0; i < len(p); {
		if p[i] == '%' && i+2 < len(p) {
			hi, ok1 := hexVal(p[i+1])
			lo, ok2 := hexVal(p[i+2])
			if ok1 && ok2 {
				val := (hi << 4) | lo
				switch val {
				case '%':
					b.WriteString("%25")
				case '/':
					b.WriteString("%2F")
				case '{':
					b.WriteString("%7B")
				case '}':
					b.WriteString("%7D")
				default:
					b.WriteByte(val)
				}
				i += 3
				continue
			}
		}
		b.WriteByte(p[i])
		i++
	}
	return b.String()
}

// findMatchingExprBrace locates the closing `}` matching the `{` at openBrace,
// skipping quoted string literals and nested `{...}` blocks. When jsSyntax is
// true, it also skips JS nested template literals, comments (`//`, `/* */`),
// and regex literals; when false (e.g. Python f-strings), `//` is treated as
// floor division rather than a comment.
func findMatchingExprBrace(s string, openBrace int, jsSyntax bool) int {
	if openBrace < 0 || openBrace >= len(s) || s[openBrace] != '{' {
		return -1
	}
	depth := 1
	for i := openBrace + 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '\'', '"':
			q := s[i]
			for i++; i < len(s); i++ {
				if s[i] == '\\' {
					i++
					continue
				}
				if s[i] == q {
					break
				}
			}
		case '`':
			if !jsSyntax {
				continue
			}
			for i++; i < len(s); i++ {
				if s[i] == '\\' {
					i++
					continue
				}
				if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
					if closeIdx := findMatchingExprBrace(s, i+1, true); closeIdx > i+1 {
						i = closeIdx
						continue
					}
				}
				if s[i] == '`' {
					break
				}
			}
		case '/':
			if !jsSyntax {
				continue
			}
			// Skip line comments, block comments, and JS regex literals (with character classes).
			if i+1 < len(s) && s[i+1] == '/' {
				for i += 2; i < len(s) && s[i] != '\n'; i++ {
				}
				continue
			}
			if i+1 < len(s) && s[i+1] == '*' {
				for i += 2; i+1 < len(s); i++ {
					if s[i] == '*' && s[i+1] == '/' {
						i++
						break
					}
				}
				continue
			}
			if canStartJSRegexLiteral(s, openBrace+1, i) {
				inClass := false
				closed := false
				j := i + 1
				for ; j < len(s); j++ {
					if s[j] == '\\' {
						j++
						continue
					}
					if s[j] == '\n' || s[j] == '\r' {
						break
					}
					if s[j] == '[' {
						inClass = true
						continue
					}
					if s[j] == ']' {
						inClass = false
						continue
					}
					if s[j] == '/' && !inClass {
						closed = true
						break
					}
				}
				if closed {
					i = j
				}
			}
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// canStartJSRegexLiteral reports whether a '/' at pos inside s[exprStart:] can
// begin a JavaScript regex literal (as opposed to a division operator).
func canStartJSRegexLiteral(s string, exprStart, pos int) bool {
	j := pos - 1
	for j >= exprStart && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
		j--
	}
	if j < exprStart {
		return true
	}
	c := s[j]
	switch c {
	case ')', ']', '}', '\'', '"', '`':
		return false
	}
	isIdent := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
	}
	if !isIdent(c) {
		return true
	}
	k := j
	for k >= exprStart && isIdent(s[k]) {
		k--
	}
	word := s[k+1 : j+1]
	switch word {
	case "return", "case", "throw", "in", "of", "typeof", "void", "delete", "await", "yield", "new", "else", "do":
		return true
	}
	return false
}

// indexTopLevelSlash locates the first '/' outside template/f-string
// replacement expressions so slashes inside an interpolated authority
// (e.g. `https://${getHost('/api')}/users`) do not terminate the authority early.
func indexTopLevelSlash(s string, paramMode pathParamMode) int {
	unclosedBrace := false
	switch paramMode {
	case paramModeJSTemplate:
		for i := 0; i < len(s); i++ {
			if s[i] == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if !unclosedBrace && s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
				if closeIdx := findMatchingExprBrace(s, i+1, true); closeIdx > i+1 {
					i = closeIdx
					continue
				}
				unclosedBrace = true
			}
			if s[i] == '/' {
				return i
			}
		}
		return -1
	case paramModePythonFString:
		for i := 0; i < len(s); i++ {
			if s[i] == '{' {
				if i+1 < len(s) && s[i+1] == '{' {
					i++
					continue
				}
				if !unclosedBrace {
					if closeIdx := findMatchingExprBrace(s, i, false); closeIdx > i {
						i = closeIdx
						continue
					}
					unclosedBrace = true
				}
			}
			if s[i] == '/' {
				return i
			}
		}
		return -1
	default:
		return strings.IndexByte(s, '/')
	}
}

func indexTopLevelQueryOrFragment(p string, jsSyntax bool) int {
	braceDepth := 0
	parenDepth := 0
	for i := 0; i < len(p); i++ {
		if p[i] == '\\' && i+1 < len(p) {
			i++
			continue
		}
		switch p[i] {
		case '{':
			if closeIdx := findMatchingExprBrace(p, i, jsSyntax); closeIdx > i {
				i = closeIdx
				continue
			}
			// An unclosed '{' means braceDepth never returns to 0 for the rest of p,
			// so no top-level '?' or '#' can appear afterward. Returning immediately
			// keeps the scan strictly O(N) on adversarial runs of unmatched '{'.
			return -1
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '?', '#':
			if braceDepth == 0 && parenDepth == 0 {
				return i
			}
		}
	}
	return -1
}

func stripBalancedBraceParamConstraints(p string) string {
	if !strings.Contains(p, "{") {
		return p
	}
	n := len(p)
	// Match balanced brace pairs in a single O(N) pass so long runs of
	// unmatched '{' cannot trigger quadratic rescanning.
	stack := make([]int, 0, 8)
	matchClose := make(map[int]int)
	for i := 0; i < n; {
		if p[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		switch p[i] {
		case '{':
			stack = append(stack, i)
		case '}':
			if len(stack) > 0 {
				openIdx := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				matchClose[openIdx] = i
			}
		}
		i++
	}
	if len(matchClose) == 0 {
		return p
	}
	var b strings.Builder
	b.Grow(n)
	for i := 0; i < n; {
		if p[i] == '{' {
			if closeIdx, ok := matchClose[i]; ok {
				inner := p[i+1 : closeIdx]
				if colon := strings.IndexByte(inner, ':'); colon >= 0 {
					inner = inner[:colon]
				}
				b.WriteByte('{')
				b.WriteString(inner)
				b.WriteByte('}')
				i = closeIdx + 1
				continue
			}
		}
		b.WriteByte(p[i])
		i++
	}
	return b.String()
}

// stripExpressColonParamConstraints strips Express 4 parenthesized regex
// constraints immediately following `:paramName` (e.g. `/users/:id([0-9]+)` ->
// `/users/:id`) in a single O(N) pass.
func stripExpressColonParamConstraints(p string) string {
	if !strings.Contains(p, ":") || !strings.Contains(p, "(") {
		return p
	}
	n := len(p)
	stack := make([]int, 0, 8)
	matchClose := make(map[int]int)
	for i := 0; i < n; {
		if p[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		switch p[i] {
		case '(':
			stack = append(stack, i)
		case ')':
			if len(stack) > 0 {
				openIdx := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				matchClose[openIdx] = i
			}
		}
		i++
	}
	if len(matchClose) == 0 {
		return p
	}
	var b strings.Builder
	b.Grow(n)
	for i := 0; i < n; {
		if p[i] == ':' && i+1 < n && isGoIdentStart(p[i+1]) {
			j := i + 2
			for j < n && isGoIdentPart(p[j]) {
				j++
			}
			if j < n && p[j] == '(' {
				if closeIdx, ok := matchClose[j]; ok {
					b.WriteString(p[i:j])
					i = closeIdx + 1
					continue
				}
			}
		}
		b.WriteByte(p[i])
		i++
	}
	return b.String()
}

func cleanParamExpr(expr string) string {
	// Handle common expressions like encodeURIComponent(userId) or user.id.
	if lp := strings.LastIndexByte(expr, '('); lp >= 0 {
		if rp := strings.IndexByte(expr[lp+1:], ')'); rp >= 0 {
			inner := strings.TrimSpace(expr[lp+1 : lp+1+rp])
			if inner != "" {
				expr = inner
			}
		}
	}
	if dot := strings.LastIndexByte(expr, '.'); dot >= 0 && dot+1 < len(expr) {
		expr = expr[dot+1:]
	}
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return "param"
	}
	return expr
}

// SupportedLang reports whether lang (or filePath's extension) is supported by
// the HTTP contract extractor.
func SupportedLang(lang, filePath string) bool {
	return normalizeLang(lang, filePath) != ""
}

func normalizeLang(lang, filePath string) string {
	trimmed := strings.TrimSpace(lang)
	switch trimmed {
	case "go", "golang":
		return "go"
	case "typescript", "ts", "tsx":
		return "typescript"
	case "javascript", "js", "jsx", "mjs", "cjs":
		return "javascript"
	case "python", "py":
		return "python"
	}
	if trimmed != "" {
		switch {
		case strings.EqualFold(trimmed, "go"), strings.EqualFold(trimmed, "golang"):
			return "go"
		case strings.EqualFold(trimmed, "typescript"), strings.EqualFold(trimmed, "ts"), strings.EqualFold(trimmed, "tsx"):
			return "typescript"
		case strings.EqualFold(trimmed, "javascript"), strings.EqualFold(trimmed, "js"), strings.EqualFold(trimmed, "jsx"), strings.EqualFold(trimmed, "mjs"), strings.EqualFold(trimmed, "cjs"):
			return "javascript"
		case strings.EqualFold(trimmed, "python"), strings.EqualFold(trimmed, "py"):
			return "python"
		}
	}
	ext := filepath.Ext(filePath)
	switch ext {
	case ".go":
		return "go"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript"
	case ".py":
		return "python"
	}
	if ext != "" {
		switch {
		case strings.EqualFold(ext, ".go"):
			return "go"
		case strings.EqualFold(ext, ".ts"), strings.EqualFold(ext, ".tsx"):
			return "typescript"
		case strings.EqualFold(ext, ".js"), strings.EqualFold(ext, ".jsx"), strings.EqualFold(ext, ".mjs"), strings.EqualFold(ext, ".cjs"):
			return "javascript"
		case strings.EqualFold(ext, ".py"):
			return "python"
		}
	}
	return ""
}

type httpPattern struct {
	re          *regexp.Regexp
	role        Role
	method      string // fixed method when methodGrp == 0
	receiverGrp int
	methodGrp   int
	pathGrp     int
	handlerGrp  int
	framework   string
	confidence  float64
	languages   []string
	// mustContain is an optional fast literal substring required in text.
	mustContain string
	// anyMarkers lists literal substrings at least one of which must appear in
	// text (post-maskComments) for re to match.
	anyMarkers []string
	// requireQuotedCallArg requires at least one matching marker occurrence in
	// text to be immediately followed by optional ASCII regex whitespace and a
	// language-valid opening quote delimiter.
	requireQuotedCallArg bool
	// isFlaskRoute flags Flask @app.route(...) so balanced arg scanning extracts methods=.
	isFlaskRoute bool
	// isNetHTTP flags net/http providers so trailing slashes / catch-alls mark Subtree=true.
	isNetHTTP bool
	// isFetchCall flags JS/TS fetch(...) so balanced top-level options scanning extracts method.
	isFetchCall bool
	// requireTrackedGoReceiver restricts TitleCase Go verbs on arbitrary receiver
	// names to receivers established by findGoRouterGroupBindings (e.g. Chi callbacks).
	requireTrackedGoReceiver bool
}

var (
	goUpperRouterVerbMarkers = []string{
		".GET(", ".POST(", ".PUT(", ".DELETE(", ".PATCH(", ".HEAD(", ".OPTIONS(",
	}
	goTitleRouterVerbMarkers = []string{
		".Get(", ".Post(", ".Put(", ".Delete(", ".Patch(", ".Head(", ".Options(",
	}
	goAllRouterVerbMarkers = []string{
		".Get(", ".Post(", ".Put(", ".Delete(", ".Patch(", ".Head(", ".Options(",
		".GET(", ".POST(", ".PUT(", ".DELETE(", ".PATCH(", ".HEAD(", ".OPTIONS(",
	}
	tsJsFastifyVerbMarkers = []string{
		"fastify.get(", "fastify.post(", "fastify.put(", "fastify.delete(",
		"fastify.patch(", "fastify.head(", "fastify.options(", "fastify.all(",
	}
	tsJsLowerVerbMarkers = []string{
		".get(", ".post(", ".put(", ".delete(",
		".patch(", ".head(", ".options(", ".all(",
	}
	tsJsNestDecoratorMarkers = []string{
		"@Get(", "@Post(", "@Put(", "@Delete(",
		"@Patch(", "@Head(", "@Options(", "@All(",
	}
	pyLowerVerbMarkers = []string{
		".get(", ".post(", ".put(", ".delete(", ".patch(", ".head(", ".options(",
	}
	pyRequestsVerbMarkers = []string{
		"requests.get(", "requests.post(", "requests.put(", "requests.delete(",
		"requests.patch(", "requests.head(", "requests.options(",
	}
	pyHTTPXVerbMarkers = []string{
		"httpx.get(", "httpx.post(", "httpx.put(", "httpx.delete(",
		"httpx.patch(", "httpx.head(", "httpx.options(",
	}
)

var httpPatterns = []httpPattern{
	// ---- Go providers ----
	// Go 1.22+ net/http stdlib mux: HandleFunc("METHOD /path", h) / Handle("METHOD /path", h)
	{
		re:                   regexp.MustCompile(`(?:Handle|HandleFunc)\(\s*["` + "`" + `](GET|POST|PUT|DELETE|PATCH|HEAD|OPTIONS)\s+(/[^"` + "`" + `]*)["` + "`" + `]\s*(?:,\s*([A-Za-z_]\w*(?:\.[A-Za-z_]\w*)?))?`),
		role:                 RoleProvider,
		methodGrp:            1,
		pathGrp:              2,
		handlerGrp:           3,
		framework:            "net/http",
		confidence:           0.95,
		languages:            []string{"go"},
		mustContain:          "Handle",
		anyMarkers:           []string{"Handle(", "HandleFunc("},
		requireQuotedCallArg: true,
		isNetHTTP:            true,
	},
	// Legacy net/http HandleFunc("/path", h) / Handle("/path", h) -> ANY
	{
		re:                   regexp.MustCompile(`(?:Handle|HandleFunc)\(\s*["` + "`" + `](/[^"` + "`" + `]*)["` + "`" + `]\s*(?:,\s*([A-Za-z_]\w*(?:\.[A-Za-z_]\w*)?))?`),
		role:                 RoleProvider,
		method:               "ANY",
		pathGrp:              1,
		handlerGrp:           2,
		framework:            "net/http",
		confidence:           0.90,
		languages:            []string{"go"},
		mustContain:          "Handle",
		anyMarkers:           []string{"Handle(", "HandleFunc("},
		requireQuotedCallArg: true,
		isNetHTTP:            true,
	},
	// Gin / Echo / Chi router verb methods (both TitleCase and UPPERCASE on common router names)
	{
		re:                   regexp.MustCompile(`(?:^|[^/])\b(?:r|g|e|router|group|api|v\d+|mux|app|srv|server)\.(Get|Post|Put|Delete|Patch|Head|Options|GET|POST|PUT|DELETE|PATCH|HEAD|OPTIONS)\(\s*["` + "`" + `]([^"` + "`" + `]*)["` + "`" + `]\s*(?:,\s*([A-Za-z_]\w*(?:\.[A-Za-z_]\w*)?))?`),
		role:                 RoleProvider,
		methodGrp:            1,
		pathGrp:              2,
		handlerGrp:           3,
		framework:            "gin/echo/chi",
		confidence:           0.90,
		languages:            []string{"go"},
		anyMarkers:           goAllRouterVerbMarkers,
		requireQuotedCallArg: true,
	},
	// Arbitrary receiver uppercase verb (Gin/Echo/Fiber: usersGroup.GET("/...", h))
	{
		re:                   regexp.MustCompile(`\.(GET|POST|PUT|DELETE|PATCH|HEAD|OPTIONS)\(\s*["` + "`" + `]([^"` + "`" + `]*)["` + "`" + `]\s*(?:,\s*([A-Za-z_]\w*(?:\.[A-Za-z_]\w*)?))?`),
		role:                 RoleProvider,
		methodGrp:            1,
		pathGrp:              2,
		handlerGrp:           3,
		framework:            "gin/echo/chi",
		confidence:           0.88,
		languages:            []string{"go"},
		anyMarkers:           goUpperRouterVerbMarkers,
		requireQuotedCallArg: true,
	},
	// Tracked Go router/group/Chi callback receiver TitleCase verb (e.g. users.Get("/...", h))
	{
		re:                       regexp.MustCompile(`\.(Get|Post|Put|Delete|Patch|Head|Options)\(\s*["` + "`" + `]([^"` + "`" + `]*)["` + "`" + `]\s*(?:,\s*([A-Za-z_]\w*(?:\.[A-Za-z_]\w*)?))?`),
		role:                     RoleProvider,
		methodGrp:                1,
		pathGrp:                  2,
		handlerGrp:               3,
		framework:                "gin/echo/chi",
		confidence:               0.88,
		languages:                []string{"go"},
		anyMarkers:               goTitleRouterVerbMarkers,
		requireQuotedCallArg:     true,
		requireTrackedGoReceiver: true,
	},

	// ---- Go consumers ----
	{
		re:                   regexp.MustCompile(`\bhttp\.(Get|Post|Head)\(\s*["` + "`" + `]([^"` + "`" + `]+)["` + "`" + `]`),
		role:                 RoleConsumer,
		methodGrp:            1,
		pathGrp:              2,
		framework:            "net/http",
		confidence:           0.90,
		languages:            []string{"go"},
		mustContain:          "http.",
		anyMarkers:           []string{"http.Get(", "http.Post(", "http.Head("},
		requireQuotedCallArg: true,
	},
	{
		re:                   regexp.MustCompile(`\bhttp\.PostForm\(\s*["` + "`" + `]([^"` + "`" + `]+)["` + "`" + `]`),
		role:                 RoleConsumer,
		method:               "POST",
		pathGrp:              1,
		framework:            "net/http",
		confidence:           0.90,
		languages:            []string{"go"},
		anyMarkers:           []string{"http.PostForm("},
		requireQuotedCallArg: true,
	},
	{
		re:         regexp.MustCompile(`\bhttp\.NewRequest\(\s*(?:["` + "`" + `](GET|POST|PUT|DELETE|PATCH|HEAD|OPTIONS)["` + "`" + `]|(http\.Method(?:Get|Post|Put|Delete|Patch|Head|Options)))\s*,\s*["` + "`" + `]([^"` + "`" + `]+)["` + "`" + `]`),
		role:       RoleConsumer,
		methodGrp:  1, // falls back to group 2 in extractor
		pathGrp:    3,
		framework:  "net/http",
		confidence: 0.90,
		languages:  []string{"go"},
		anyMarkers: []string{"http.NewRequest("},
	},

	// ---- TS/JS providers ----
	{
		re:                   regexp.MustCompile(`\bfastify\.(get|post|put|delete|patch|head|options|all)\(\s*["'` + "`" + `]([^"'` + "`" + `]+)["'` + "`" + `]\s*(?:,\s*([A-Za-z_$][\w$]*(?:\.[A-Za-z_$][\w$]*)?))?`),
		role:                 RoleProvider,
		methodGrp:            1,
		pathGrp:              2,
		handlerGrp:           3,
		framework:            "fastify",
		confidence:           0.90,
		languages:            []string{"typescript", "javascript"},
		mustContain:          "fastify.",
		anyMarkers:           tsJsFastifyVerbMarkers,
		requireQuotedCallArg: true,
	},
	{
		re:                   regexp.MustCompile(`\b([A-Za-z_$][\w$]*)\.(get|post|put|delete|patch|head|options|all)\(\s*["'` + "`" + `]([^"'` + "`" + `]+)["'` + "`" + `]\s*(?:,\s*([A-Za-z_$][\w$]*(?:\.[A-Za-z_$][\w$]*)?))?`),
		role:                 RoleProvider,
		receiverGrp:          1,
		methodGrp:            2,
		pathGrp:              3,
		handlerGrp:           4,
		framework:            "express",
		confidence:           0.90,
		languages:            []string{"typescript", "javascript"},
		anyMarkers:           tsJsLowerVerbMarkers,
		requireQuotedCallArg: true,
	},
	{
		re:                   regexp.MustCompile(`\b([A-Za-z_$][\w$]*)\.del\(\s*["'` + "`" + `]([^"'` + "`" + `]+)["'` + "`" + `]\s*(?:,\s*([A-Za-z_$][\w$]*(?:\.[A-Za-z_$][\w$]*)?))?`),
		role:                 RoleProvider,
		method:               "DELETE",
		receiverGrp:          1,
		pathGrp:              2,
		handlerGrp:           3,
		framework:            "koa",
		confidence:           0.85,
		languages:            []string{"typescript", "javascript"},
		anyMarkers:           []string{".del("},
		requireQuotedCallArg: true,
	},
	{
		re:          regexp.MustCompile(`@(Get|Post|Put|Delete|Patch|Head|Options|All)\(\s*(?:["'` + "`" + `]([^"'` + "`" + `]*)["'` + "`" + `])?\s*\)`),
		role:        RoleProvider,
		methodGrp:   1,
		pathGrp:     2,
		framework:   "nestjs",
		confidence:  0.90,
		languages:   []string{"typescript", "javascript"},
		mustContain: "@",
		anyMarkers:  tsJsNestDecoratorMarkers,
	},

	// ---- TS/JS consumers ----
	// fetch(url, opts?) uses balanced top-level options scanning for method.
	{
		re:                   regexp.MustCompile(`\bfetch\(\s*["'` + "`" + `]([^"'` + "`" + `]+)["'` + "`" + `]`),
		role:                 RoleConsumer,
		method:               "GET",
		pathGrp:              1,
		framework:            "fetch",
		confidence:           0.70,
		languages:            []string{"typescript", "javascript"},
		anyMarkers:           []string{"fetch("},
		requireQuotedCallArg: true,
		isFetchCall:          true,
	},
	{
		re:         regexp.MustCompile(`\baxios\.(get|post|put|delete|patch|head|options)(?:<[^<>()]*>)?\(\s*["'` + "`" + `]([^"'` + "`" + `]+)["'` + "`" + `]`),
		role:       RoleConsumer,
		methodGrp:  1,
		pathGrp:    2,
		framework:  "axios",
		confidence: 0.90,
		languages:  []string{"typescript", "javascript"},
		anyMarkers: []string{"axios."},
	},

	// ---- Python providers ----
	// FastAPI / Flask 2.x verb decorators: @app.get("/users/{id}") or @router.get("")
	{
		re:                   regexp.MustCompile(`@[A-Za-z_]\w*\.(get|post|put|delete|patch|head|options)\(\s*["']([^"']*)["']`),
		role:                 RoleProvider,
		methodGrp:            1,
		pathGrp:              2,
		framework:            "fastapi/flask",
		confidence:           0.90,
		languages:            []string{"python"},
		mustContain:          "@",
		anyMarkers:           pyLowerVerbMarkers,
		requireQuotedCallArg: true,
	},
	// Flask / Blueprint @app.route("/users/<int:id>", ..., methods=["GET", "POST"])
	{
		re:                   regexp.MustCompile(`@[A-Za-z_]\w*\.route\(\s*["']([^"']*)["']`),
		role:                 RoleProvider,
		method:               "GET",
		pathGrp:              1,
		isFlaskRoute:         true,
		framework:            "flask",
		confidence:           0.90,
		languages:            []string{"python"},
		mustContain:          "@",
		anyMarkers:           []string{".route("},
		requireQuotedCallArg: true,
	},

	// ---- Python consumers ----
	{
		re:          regexp.MustCompile(`\brequests\.(get|post|put|delete|patch|head|options)\(\s*f?["']([^"']+)["']`),
		role:        RoleConsumer,
		methodGrp:   1,
		pathGrp:     2,
		framework:   "requests",
		confidence:  0.85,
		languages:   []string{"python"},
		mustContain: "requests.",
		anyMarkers:  pyRequestsVerbMarkers,
	},
	{
		re:         regexp.MustCompile(`\brequests\.request\(\s*["'](\w+)["']\s*,\s*f?["']([^"']+)["']`),
		role:       RoleConsumer,
		methodGrp:  1,
		pathGrp:    2,
		framework:  "requests",
		confidence: 0.85,
		languages:  []string{"python"},
		anyMarkers: []string{"requests.request("},
	},
	{
		re:          regexp.MustCompile(`\bhttpx\.(get|post|put|delete|patch|head|options)\(\s*f?["']([^"']+)["']`),
		role:        RoleConsumer,
		methodGrp:   1,
		pathGrp:     2,
		framework:   "httpx",
		confidence:  0.85,
		languages:   []string{"python"},
		mustContain: "httpx.",
		anyMarkers:  pyHTTPXVerbMarkers,
	},
	{
		re:         regexp.MustCompile(`\bhttpx\.request\(\s*["'](\w+)["']\s*,\s*f?["']([^"']+)["']`),
		role:       RoleConsumer,
		methodGrp:  1,
		pathGrp:    2,
		framework:  "httpx",
		confidence: 0.85,
		languages:  []string{"python"},
		anyMarkers: []string{"httpx.request("},
	},
}

var (
	quotedVerbRE          = regexp.MustCompile(`["']([A-Za-z]+)["']`)
	pyDefRE               = regexp.MustCompile(`^\s*(?:async\s+)?def\s+([A-Za-z_]\w*)\s*\(`)
	pyIdentRE             = regexp.MustCompile(`^[A-Za-z_]\w*$`)
	jsIdentRE             = regexp.MustCompile(`^[A-Za-z_$][\w$]*$`)
	nestControllerRE      = regexp.MustCompile(`@Controller\s*\(`)
	nestClassKwRE         = regexp.MustCompile(`\bclass\b`)
	nestObjPathPropRE     = regexp.MustCompile(`\bpath\s*:\s*["'` + "`" + `]([^"'` + "`" + `]*)["'` + "`" + `]`)
	nestDirectPathRE      = regexp.MustCompile(`^\s*["'` + "`" + `]([^"'` + "`" + `]*)["'` + "`" + `]`)
	goGroupOrRouteRE      = regexp.MustCompile(`\.(Group|Route)\s*\(`)
	pyRouterAssignRE      = regexp.MustCompile(`(?m)^[ \t]*([A-Za-z_]\w*)(?:\s*:\s*[^=\n]+)?\s*=\s*(?:[A-Za-z_]\w*\.)*(APIRouter|Blueprint)\s*\(`)
	pyRouterMountRE       = regexp.MustCompile(`\b([A-Za-z_]\w*)\.(include_router|register_blueprint)\s*\(`)
	expressRouterAssignRE = regexp.MustCompile(`(?m)^[ \t]*(?:(?:export\s+)?(?:const|let|var)\s+)?([A-Za-z_$][\w$]*)(?:\s*:\s*[^=\n]+)?\s*=\s*(?:[A-Za-z_$][\w$]*\.)*Router\s*\(`)
	expressUseRE          = regexp.MustCompile(`\b([A-Za-z_$][\w$]*)\.use\s*\(`)
	expressRouteRecvRE    = regexp.MustCompile(`\b([A-Za-z_$][\w$]*)\.(?:get|post|put|delete|patch|head|options|all|del)\(\s*["'` + "`" + `]`)
)

var (
	goBytesHandlePrefix = []byte("Handle")
	goBytesHandleCall   = []byte("Handle(")
	goBytesHandleFunc   = []byte("HandleFunc(")
	goBytesHTTPDot      = []byte("http.")
	goHTTPPkgMarkers    = [][]byte{
		[]byte("http.Get("),
		[]byte("http.Post("),
		[]byte("http.PostForm("),
		[]byte("http.Head("),
		[]byte("http.NewRequest"),
	}
	goUpperVerbByteMarkers = [][]byte{
		[]byte(".GET("),
		[]byte(".POST("),
		[]byte(".PUT("),
		[]byte(".DELETE("),
		[]byte(".PATCH("),
		[]byte(".HEAD("),
		[]byte(".OPTIONS("),
	}
	goTitleVerbByteMarkers = [][]byte{
		[]byte(".Get("),
		[]byte(".Post("),
		[]byte(".Put("),
		[]byte(".Delete("),
		[]byte(".Patch("),
		[]byte(".Head("),
		[]byte(".Options("),
	}
)

var prefilterMarkers = map[string][][]byte{
	"go": {
		[]byte("Handle("),
		[]byte("HandleFunc("),
		[]byte("http.Get("),
		[]byte("http.Post("),
		[]byte("http.PostForm("),
		[]byte("http.Head("),
		[]byte("http.NewRequest"),
		[]byte(".Get("),
		[]byte(".Post("),
		[]byte(".Put("),
		[]byte(".Delete("),
		[]byte(".Patch("),
		[]byte(".Head("),
		[]byte(".Options("),
		[]byte(".GET("),
		[]byte(".POST("),
		[]byte(".PUT("),
		[]byte(".DELETE("),
		[]byte(".PATCH("),
		[]byte(".HEAD("),
		[]byte(".OPTIONS("),
	},
	"typescript": tsJsMarkers,
	"javascript": tsJsMarkers,
	"python": {
		[]byte("@"),
		[]byte("requests."),
		[]byte("httpx."),
	},
}

var tsJsMarkers = [][]byte{
	[]byte("fetch("),
	[]byte("axios."),
	[]byte(".get("),
	[]byte(".post("),
	[]byte(".put("),
	[]byte(".delete("),
	[]byte(".patch("),
	[]byte(".head("),
	[]byte(".options("),
	[]byte(".all("),
	[]byte(".del("),
	[]byte("@Get("),
	[]byte("@Post("),
	[]byte("@Put("),
	[]byte("@Delete("),
	[]byte("@Patch("),
	[]byte("@Head("),
	[]byte("@Options("),
	[]byte("@All("),
}

func isASCIIRegexSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\f':
		return true
	default:
		return false
	}
}

// hasPotentialGoHTTPContract performs a zero-allocation prefilter on Go source
// bytes before maskComments, rejecting files whose only matches are non-HTTP
// TitleCase calls such as db.Get(key), m.Put(k, v), tree.Delete(k), or pool.Get().
func hasPotentialGoHTTPContract(src []byte) bool {
	if bytes.Contains(src, goBytesHandlePrefix) {
		if bytes.Contains(src, goBytesHandleCall) || bytes.Contains(src, goBytesHandleFunc) {
			return true
		}
	}
	if bytes.Contains(src, goBytesHTTPDot) {
		for _, m := range goHTTPPkgMarkers {
			if bytes.Contains(src, m) {
				return true
			}
		}
	}
	for _, m := range goUpperVerbByteMarkers {
		if bytes.Contains(src, m) {
			return true
		}
	}
	for _, m := range goTitleVerbByteMarkers {
		rem := src
		for {
			idx := bytes.Index(rem, m)
			if idx < 0 {
				break
			}
			after := idx + len(m)
			k := after
			for k < len(rem) && isASCIIRegexSpace(rem[k]) {
				k++
			}
			if k < len(rem) {
				c := rem[k]
				if c == '"' || c == '`' {
					return true
				}
				if c == '/' && k+1 < len(rem) && (rem[k+1] == '/' || rem[k+1] == '*') {
					return true
				}
			}
			rem = rem[after:]
		}
	}
	return false
}

func quoteCharsForLang(normLang string) string {
	switch normLang {
	case "go":
		return "\"`"
	case "python":
		return "\"'"
	default:
		return "\"'`"
	}
}

func isQuoteChar(b byte, quoteChars string) bool {
	for i := 0; i < len(quoteChars); i++ {
		if b == quoteChars[i] {
			return true
		}
	}
	return false
}

func textHasAnyPatternMarker(text string, markers []string, requireQuotedCallArg bool, quoteChars string) bool {
	if !requireQuotedCallArg {
		for _, m := range markers {
			if strings.Contains(text, m) {
				return true
			}
		}
		return false
	}
	for _, m := range markers {
		rem := text
		for {
			idx := strings.Index(rem, m)
			if idx < 0 {
				break
			}
			after := idx + len(m)
			k := after
			for k < len(rem) && isASCIIRegexSpace(rem[k]) {
				k++
			}
			if k < len(rem) && isQuoteChar(rem[k], quoteChars) {
				return true
			}
			rem = rem[after:]
		}
	}
	return false
}

// ExtractHTTPFromSource extracts HTTP contracts from src without pre-extracted
// symbols. It is a convenience wrapper around ExtractHTTP.
func ExtractHTTPFromSource(lang, filePath string, src []byte) []HTTPContract {
	return ExtractHTTP(lang, filePath, src, nil)
}

// ExtractHTTP scans src for HTTP route providers and consumers in Go,
// TypeScript, JavaScript, and Python, normalizing paths to canonical
// "http::METHOD::/normalized/path" contract IDs and attaching enclosing or
// handler symbol names when available.
func ExtractHTTP(lang, filePath string, src []byte, fileSymbols []symbols.Symbol) []HTTPContract {
	if len(src) == 0 || len(src) > MaxSourceBytes {
		return nil
	}
	normLang := normalizeLang(lang, filePath)
	if normLang == "" {
		return nil
	}
	if normLang == "go" {
		if !hasPotentialGoHTTPContract(src) {
			return nil
		}
	} else if markers, ok := prefilterMarkers[normLang]; ok && !hasAnyMarker(src, markers) {
		return nil
	}

	text, inLiteral := maskComments(src, normLang)
	lines := strings.Split(text, "\n")
	lineOffsets := buildLineOffsets(lines)

	var nestScopes []nestControllerScope
	if (normLang == "typescript" || normLang == "javascript") && strings.Contains(text, "@Controller") {
		nestScopes = findNestControllerScopes(text, inLiteral)
	}
	var expressRouterPrefixes map[string]expressRouterPrefix
	if (normLang == "typescript" || normLang == "javascript") && (strings.Contains(text, ".use") || strings.Contains(text, "Router")) {
		expressRouterPrefixes = findExpressRouterPrefixes(text, inLiteral)
	}
	var fastifyScopes []fastifyRegisterScope
	var fastifyInstances map[string]bool
	var jsClientBindings []jsClientBinding
	if normLang == "typescript" || normLang == "javascript" {
		if strings.Contains(text, ".register") {
			fastifyScopes = findFastifyRegisterScopes(text, inLiteral)
		}
		if strings.Contains(text, "Fastify") || strings.Contains(text, "fastify") {
			fastifyInstances = findFastifyInstanceNames(text, inLiteral)
		}
		if strings.Contains(text, "axios") || strings.Contains(text, "ky.") || strings.Contains(text, "got.") || strings.Contains(text, "ofetch") || strings.Contains(text, "superagent") {
			jsClientBindings = findJSHTTPClientBindings(text, inLiteral)
		}
	}
	var goGroupBindings []goRouterGroupBinding
	if normLang == "go" && (strings.Contains(text, ".Group") || strings.Contains(text, ".Route")) {
		goGroupBindings = findGoRouterGroupBindings(text, inLiteral)
	}
	var pyRouterPrefixes map[string]pythonRouterPrefix
	if normLang == "python" && (strings.Contains(text, "APIRouter") || strings.Contains(text, "Blueprint") || strings.Contains(text, "include_router") || strings.Contains(text, "register_blueprint")) {
		pyRouterPrefixes = findPythonRouterPrefixes(text, inLiteral)
	}

	sortedSyms := make([]symbols.Symbol, len(fileSymbols))
	copy(sortedSyms, fileSymbols)
	sort.Slice(sortedSyms, func(i, j int) bool {
		if sortedSyms[i].StartLine != sortedSyms[j].StartLine {
			return sortedSyms[i].StartLine < sortedSyms[j].StartLine
		}
		return sortedSyms[i].EndLine > sortedSyms[j].EndLine
	})

	type dedupKey struct {
		role       Role
		contractID string
		line       int
		sitePos    int
	}
	bestByKey := make(map[dedupKey]HTTPContract)
	quoteChars := quoteCharsForLang(normLang)

	for _, pat := range httpPatterns {
		if !patternMatchesLang(pat.languages, normLang) {
			continue
		}
		if pat.requireTrackedGoReceiver && len(goGroupBindings) == 0 {
			continue
		}
		if pat.mustContain != "" && !strings.Contains(text, pat.mustContain) {
			continue
		}
		if len(pat.anyMarkers) > 0 && !textHasAnyPatternMarker(text, pat.anyMarkers, pat.requireQuotedCallArg, quoteChars) {
			continue
		}
		matches := pat.re.FindAllStringSubmatchIndex(text, -1)
		for _, m := range matches {
			matchStart := m[0]
			for matchStart < m[1] && (text[matchStart] == ' ' || text[matchStart] == '\t' || text[matchStart] == '\n' || text[matchStart] == '\r') {
				matchStart++
			}
			if matchStart < len(inLiteral) && inLiteral[matchStart] {
				continue
			}
			lineNum := lineAtOffset(lineOffsets, matchStart)
			rawPath := extractSubmatch(text, m, pat.pathGrp)
			afterQuotePos := -1
			if pat.pathGrp > 0 && pat.pathGrp*2+1 < len(m) && m[pat.pathGrp*2] >= 0 {
				pathStart := m[pat.pathGrp*2]
				pathEnd := m[pat.pathGrp*2+1]
				afterQuotePos = pathEnd + 1
				// RE2 has no backreferences, so patterns using ["'`] can stop
				// early at a different interior quote (e.g. `fetch("/users?name='Alice'")`
				// or `app.get("/it's-alive", h)`) or an escaped quote. Re-scan to the
				// matching closing delimiter when the opening delimiter is a quote.
				if pathStart > 0 && pathEnd < len(text) {
					openQuotePos := pathStart - 1
					if pat.isNetHTTP && pat.methodGrp > 0 && pat.methodGrp*2 < len(m) && m[pat.methodGrp*2] > 0 {
						openQuotePos = m[pat.methodGrp*2] - 1
					}
					if openQuotePos >= 0 && openQuotePos < len(text) {
						openQ := text[openQuotePos]
						if openQ == '"' || openQ == '\'' || openQ == '`' {
							realEnd := scanQuotedLiteralEnd(text, openQuotePos, normLang)
							if realEnd > pathStart && realEnd-1 != pathEnd {
								rawPath = text[pathStart : realEnd-1]
								pathEnd = realEnd - 1
								afterQuotePos = realEnd
								if realEnd > m[1] {
									m[1] = realEnd
								}
							}
						}
					}
				}
				if strings.ContainsRune(rawPath, '\\') && pathStart > 0 {
					q := text[pathStart-1]
					if pathEnd >= 0 && pathEnd < len(text) && (text[pathEnd] == '`' || text[pathEnd] == '"' || text[pathEnd] == '\'') {
						q = text[pathEnd]
					}
					// Go raw string literals (`...`) do not process backslash escapes.
					// JS/TS template literal and Python f-string consumer URLs defer
					// escape decoding until real substitution boundaries are identified.
					deferJSTplDecode := pat.role == RoleConsumer && (normLang == "javascript" || normLang == "typescript") && q == '`'
					deferPyFStrDecode := pat.role == RoleConsumer && normLang == "python" && pathStart > 0 && isPythonFStringPrefix(text, pathStart-1)
					if !(normLang == "go" && q == '`') && !deferJSTplDecode && !deferPyFStrDecode {
						if normLang == "go" {
							rawPath = decodeGoRouteLiteralEscapes(rawPath)
						} else if normLang == "javascript" || normLang == "typescript" {
							rawPath = decodeJSRouteLiteralEscapes(rawPath)
						} else {
							rawPath = decodeRouteLiteralEscapes(rawPath)
						}
					}
				}
			}

			// Require that the captured quoted URL/path literal comprises the
			// complete call argument (followed by ',' or ')'), so partial
			// expressions like axios.get('/users/' + id) or http.Get("/users/" + id)
			// do not emit false contracts for the prefix alone.
			if afterQuotePos >= 0 {
				if !isCompleteCallArg(text, afterQuotePos) {
					continue
				}
				// Express route registration requires at least one handler argument
				// after the path; 1-arg calls such as `app.get('env')` or
				// `app.get('port')` are setting reads, not route providers.
				if pat.framework == "express" && pat.role == RoleProvider {
					next := skipSpace(text, afterQuotePos)
					if next >= len(text) || text[next] != ',' {
						continue
					}
					afterComma := skipSpace(text, next+1)
					if afterComma >= len(text) || text[afterComma] == ')' {
						continue
					}
				}
			}

			if pat.framework == "gin/echo/chi" && normLang == "go" && pat.methodGrp > 0 && pat.methodGrp*2 < len(m) && m[pat.methodGrp*2] > 0 {
				dotPos := m[pat.methodGrp*2] - 1
				if dotPos >= 0 && dotPos < len(text) && text[dotPos] == '.' {
					if pat.requireTrackedGoReceiver && !hasActiveGoGroupBinding(text, inLiteral, dotPos, goGroupBindings) {
						continue
					}
					prefix, dynamic := resolveGoReceiverPrefix(text, inLiteral, dotPos, goGroupBindings, 0)
					if dynamic {
						continue
					}
					if rawPath != "" && !strings.HasPrefix(rawPath, "/") && prefix == "" {
						continue
					}
					if prefix != "" {
						rawPath = joinRoutePrefix(prefix, rawPath)
					}
				} else if pat.requireTrackedGoReceiver || (rawPath != "" && !strings.HasPrefix(rawPath, "/")) {
					continue
				}
			}

			framework := pat.framework
			fastifyRootRecv := ""
			if pat.framework == "express" || pat.framework == "koa" {
				recv := extractSubmatch(text, m, pat.receiverGrp)
				// Check whether this receiver is the parameter of an enclosing
				// Fastify `.register(async (app) => { app.get(...) }, { prefix })`
				// plugin callback before applying Express receiver filtering.
				if pat.framework == "express" && len(fastifyScopes) > 0 {
					if prefix, rootRecv, matched, dynamic := enclosingFastifyPrefixForReceiver(fastifyScopes, m[0], recv); matched {
						if dynamic {
							continue
						}
						framework = "fastify"
						fastifyRootRecv = rootRecv
						if prefix != "" {
							rawPath = joinRoutePrefix(prefix, rawPath)
						}
						goto afterExpressCheck
					}
				}
				if pat.framework == "express" && fastifyInstances[recv] && isFastifyReceiverAt(text, inLiteral, recv, matchStart) {
					framework = "fastify"
					fastifyRootRecv = recv
					goto afterExpressCheck
				}
				if len(jsClientBindings) > 0 && isActiveJSHTTPClientBinding(jsClientBindings, recv, matchStart) {
					continue
				}
				info, knownRouter := expressRouterPrefixes[recv]
				if pat.framework == "express" {
					if !knownRouter && !isDefaultExpressReceiver(recv) {
						continue
					}
				} else if !knownRouter && recv != "router" && recv != "app" {
					continue
				}
				if knownRouter {
					if info.dynamic {
						continue
					}
					if info.prefix != "" {
						rawPath = joinRoutePrefix(info.prefix, rawPath)
					}
				}
			}
		afterExpressCheck:

			if pat.framework == "nestjs" && len(nestScopes) > 0 {
				if sc, ok := enclosingNestPrefix(nestScopes, m[0]); ok {
					if sc.dynamic {
						continue
					}
					if sc.prefix != "" {
						rawPath = joinRoutePrefix(sc.prefix, rawPath)
					}
				}
			}
			if pat.framework == "fastify" && len(fastifyScopes) > 0 {
				if prefix, rootRecv, matched, dynamic := enclosingFastifyPrefixForReceiver(fastifyScopes, m[0], "fastify"); matched {
					if dynamic {
						continue
					}
					fastifyRootRecv = rootRecv
					if prefix != "" {
						rawPath = joinRoutePrefix(prefix, rawPath)
					}
				}
			}
			if normLang == "python" && pat.role == RoleProvider && len(pyRouterPrefixes) > 0 {
				if recv := extractPythonDecoratorReceiver(text, matchStart); recv != "" {
					if info, ok := pyRouterPrefixes[recv]; ok {
						if info.dynamic {
							continue
						}
						if info.prefix != "" {
							rawPath = joinRoutePrefix(info.prefix, rawPath)
						}
					}
				}
			}
			if rawPath == "" {
				if pat.framework == "nestjs" {
					rawPath = "/"
				} else {
					continue
				}
			}

			if pat.framework == "axios" && pat.role == RoleConsumer && afterQuotePos >= 0 && !HasLeadingHTTPURLScheme(rawPath) && !strings.HasPrefix(strings.TrimSpace(rawPath), "//") {
				verb := strings.ToLower(strings.TrimSpace(extractSubmatch(text, m, pat.methodGrp)))
				baseURL, hasBase, dynBase := resolveAxiosRequestBaseURL(text, afterQuotePos, verb)
				if !hasBase && !dynBase {
					baseURL, hasBase, dynBase = resolveAxiosDefaultBaseURL(text, inLiteral, matchStart)
				}
				if dynBase {
					continue
				} else if hasBase && baseURL != "" {
					rawPath = strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(strings.TrimSpace(rawPath), "/")
				}
			}

			if pat.role == RoleConsumer && !isLikelyHTTPConsumerTarget(rawPath) {
				continue
			}
			// Provider routes containing JS/TS template interpolations (e.g.
			// ``app.get(`${API_PREFIX}/users`, handler)``) have a dynamic runtime path
			// segment/prefix; omit them rather than stripping `${API_PREFIX}` and
			// fabricating an unprefixed `/users` provider.
			if pat.role == RoleProvider && strings.Contains(rawPath, "${") {
				continue
			}
			// Express/Fastify provider routes with top-level optional-parameter
			// modifiers (e.g. `/users/:id?/edit`) represent multiple distinct
			// paths and must not be truncated at `?` as if it were a query string.
			if pat.role == RoleProvider && (framework == "express" || framework == "fastify") && indexTopLevelQueryOrFragment(rawPath, false) >= 0 {
				continue
			}

			if normLang == "python" && pat.role == RoleProvider && framework == "fastapi/flask" {
				recv := extractPythonDecoratorReceiver(text, matchStart)
				if fw := inferPythonWebFramework(text, inLiteral, recv); fw != "" {
					framework = fw
				}
			}

			isServeMuxProvider := pat.isNetHTTP && pat.role == RoleProvider
			pMode := paramModeAll
			if isServeMuxProvider {
				pMode = paramModeBraceOnly
			} else if pat.role == RoleProvider {
				switch framework {
				case "fastapi":
					pMode = paramModeBraceOnly
				case "flask", "django":
					pMode = paramModeAngleOnly
				case "fastapi/flask":
					pMode = paramModeBraceAndAngle
				case "express", "fastify", "koa", "nestjs":
					pMode = paramModeColonOnly
				}
			} else if pat.role == RoleConsumer {
				pMode = paramModeLiteral
				if pat.pathGrp > 0 && pat.pathGrp*2 < len(m) && m[pat.pathGrp*2] > 0 {
					openPos := m[pat.pathGrp*2] - 1
					if (normLang == "javascript" || normLang == "typescript") && text[openPos] == '`' {
						pMode = paramModeJSTemplate
					} else if normLang == "python" && isPythonFStringPrefix(text, openPos) {
						pMode = paramModePythonFString
					}
				}
			}
			caseSensitive := false
			strictTrailingSlash := false
			if framework == "express" && pat.role == RoleProvider {
				recv := extractSubmatch(text, m, pat.receiverGrp)
				caseSensitive, strictTrailingSlash = expressReceiverRoutingFlags(text, inLiteral, recv, matchStart)
			}
			preserveTrailing := pat.role == RoleConsumer || (pat.role == RoleProvider && !isServeMuxProvider && (normLang == "python" || framework == "gin/echo/chi" || framework == "fastify" || strictTrailingSlash))
			preserveInternalSlashes := preserveTrailing || (pat.role == RoleProvider && !isServeMuxProvider)
			decodePercent := !(pat.role == RoleProvider && (framework == "express" || framework == "nestjs"))
			normInput := rawPath
			isWHATWGURL := pat.isFetchCall || (pat.framework == "axios" && pat.role == RoleConsumer)
			if isWHATWGURL && pMode == paramModeLiteral && strings.ContainsRune(normInput, '\\') {
				normInput = normalizeFetchURLBackslashes(normInput)
			}
			normPath, paramNames := normalizeHTTPPathWithOpts(normInput, !isServeMuxProvider, pMode, preserveTrailing, preserveInternalSlashes, decodePercent, isWHATWGURL, pat.role == RoleProvider)
			if isWHATWGURL {
				normPath = resolveFetchDotSegments(normPath)
			}
			wirePath := ""
			if pat.role == RoleConsumer {
				wp := normPath
				if strings.ContainsAny(normInput, "%\\") || pMode == paramModeJSTemplate || pMode == paramModePythonFString {
					wp, _ = normalizeHTTPPathWithOpts(normInput, true, pMode, preserveTrailing, preserveInternalSlashes, false, isWHATWGURL, false)
					if isWHATWGURL {
						wp = resolveFetchDotSegments(wp)
					}
				}
				wp = percentEncodeWirePath(wp)
				if wp != normPath {
					wirePath = wp
				}
			}
			subtree := false
			if isServeMuxProvider {
				if cm := netHTTPCatchAllRE.FindStringSubmatch(rawPath); len(cm) == 2 {
					prefixRaw := cm[1]
					if prefixRaw == "" {
						normPath = "/"
					} else {
						normPath, _ = normalizeHTTPPathWithOpts(prefixRaw, false, paramModeBraceOnly, false, false, true, false, true)
					}
					subtree = true
				} else if strings.HasSuffix(rawPath, "/") {
					subtree = true
				}
			} else if (pat.framework == "gin/echo/chi" || framework == "fastify" || framework == "express") && pat.role == RoleProvider {
				if cm := ginCatchAllRE.FindStringSubmatch(rawPath); len(cm) == 3 {
					prefixRaw := cm[1]
					catchAllName := cm[2]
					if prefixRaw == "" {
						normPath = "/"
						paramNames = nil
					} else {
						normPath, paramNames = normalizeHTTPPathWithOpts(prefixRaw, !isServeMuxProvider, pMode, preserveTrailing, preserveInternalSlashes, decodePercent, false, true)
					}
					if catchAllName != "" {
						paramNames = append(paramNames, catchAllName)
					}
					subtree = true
				}
			} else if normLang == "python" && pat.role == RoleProvider {
				var cm []string
				switch framework {
				case "fastapi":
					cm = pyBraceCatchAllRE.FindStringSubmatch(rawPath)
				case "flask", "django":
					cm = pyAngleCatchAllRE.FindStringSubmatch(rawPath)
				default:
					cm = pyPathCatchAllRE.FindStringSubmatch(rawPath)
				}
				if len(cm) >= 3 {
					prefixRaw := cm[1]
					catchAllName := cm[2]
					if catchAllName == "" && len(cm) >= 4 {
						catchAllName = cm[3]
					}
					if prefixRaw == "" {
						normPath = "/"
						paramNames = nil
					} else {
						normPath, paramNames = normalizeHTTPPathWithOpts(prefixRaw, !isServeMuxProvider, pMode, preserveTrailing, preserveInternalSlashes, decodePercent, false, true)
					}
					if catchAllName != "" {
						paramNames = append(paramNames, catchAllName)
					}
					subtree = true
				}
			}

			methods, confidence := extractMethods(text, inLiteral, m, pat)
			if len(methods) == 0 {
				continue
			}

			handlerName := ""
			if pat.handlerGrp > 0 && pat.role == RoleProvider {
				handlerName = strings.TrimSpace(extractSubmatch(text, m, pat.handlerGrp))
				switch handlerName {
				case "func", "function", "async", "lambda":
					handlerName = ""
				}
			}

			symName := resolveSymbolName(normLang, pat.role, lineNum, handlerName, lines, sortedSyms)

			noImplicitHead := false
			if framework == "fastify" && pat.role == RoleProvider && afterQuotePos >= 0 {
				routeRecv := fastifyRootRecv
				if routeRecv == "" {
					if pat.receiverGrp > 0 {
						routeRecv = extractSubmatch(text, m, pat.receiverGrp)
					} else {
						routeRecv = "fastify"
					}
				}
				noImplicitHead = fastifyRouteDisablesHead(text, inLiteral, afterQuotePos, routeRecv, matchStart)
			}

			for _, method := range methods {
				method = NormalizeHTTPMethod(method)
				cid := CanonicalContractID(method, normPath)
				c := HTTPContract{
					ContractID:          cid,
					Method:              method,
					Path:                normPath,
					WirePath:            wirePath,
					RawPath:             rawPath,
					ParamNames:          paramNames,
					Role:                pat.role,
					Framework:           framework,
					Lang:                normLang,
					FilePath:            filePath,
					Line:                lineNum,
					SymbolName:          symName,
					HandlerName:         handlerName,
					Confidence:          confidence,
					Subtree:             subtree,
					NoImplicitHead:      noImplicitHead,
					CaseSensitive:       caseSensitive,
					StrictTrailingSlash: strictTrailingSlash,
				}
				sitePos := matchStart
				if pat.pathGrp > 0 && pat.pathGrp*2 < len(m) && m[pat.pathGrp*2] >= 0 {
					sitePos = m[pat.pathGrp*2]
				}
				dk := dedupKey{role: c.Role, contractID: c.ContractID, line: c.Line, sitePos: sitePos}
				if prev, exists := bestByKey[dk]; !exists || c.Confidence > prev.Confidence {
					bestByKey[dk] = c
				}
			}
		}
	}

	// Balanced-argument extraction for Go `http.NewRequestWithContext(ctxExpr, method, url, body)`
	// so nested commas inside the context expression (e.g. `context.WithValue(ctx, k, v)`)
	// do not break method/URL extraction.
	if normLang == "go" && strings.Contains(text, "NewRequestWithContext") {
		for _, loc := range goNewReqWithCtxRE.FindAllStringIndex(text, -1) {
			if loc[0] < len(inLiteral) && inLiteral[loc[0]] {
				continue
			}
			openParen := loc[1] - 1
			closeParen := findMatchingCloseParen(text, inLiteral, openParen)
			if closeParen < 0 {
				continue
			}
			segs := splitTopLevelComma(text[openParen+1 : closeParen])
			if len(segs) < 3 {
				continue
			}
			methodArg := strings.TrimSpace(segs[1])
			urlArg := strings.TrimSpace(segs[2])
			verb := parseGoHTTPMethodArg(methodArg)
			if verb == "" {
				continue
			}
			rawURL, ok := parseStaticGoStringLiteral(urlArg)
			if !ok || !isLikelyHTTPConsumerTarget(rawURL) {
				continue
			}
			normPath, paramNames := normalizeHTTPPath(rawURL, true, paramModeLiteral, true)
			wirePath := ""
			wp := normPath
			if strings.ContainsRune(rawURL, '%') {
				wp, _ = normalizeHTTPPathWithOpts(rawURL, true, paramModeLiteral, true, true, false, false, false)
			}
			wp = percentEncodeWirePath(wp)
			if wp != normPath {
				wirePath = wp
			}
			normMethod := NormalizeHTTPMethod(verb)
			if normMethod == "" {
				continue
			}
			lineNum := lineAtOffset(lineOffsets, loc[0])
			enclosingSym := findEnclosingSymbol(sortedSyms, lineNum)
			c := HTTPContract{
				ContractID: CanonicalContractID(normMethod, normPath),
				Method:     normMethod,
				Path:       normPath,
				WirePath:   wirePath,
				RawPath:    rawURL,
				ParamNames: paramNames,
				Role:       RoleConsumer,
				Framework:  "net/http",
				Lang:       normLang,
				FilePath:   filePath,
				Line:       lineNum,
				SymbolName: enclosingSym,
				Confidence: 0.90,
			}
			dk := dedupKey{role: c.Role, contractID: c.ContractID, line: c.Line, sitePos: loc[0]}
			if prev, exists := bestByKey[dk]; !exists || c.Confidence > prev.Confidence {
				bestByKey[dk] = c
			}
		}
	}

	if len(bestByKey) == 0 {
		return nil
	}
	out := make([]HTTPContract, 0, len(bestByKey))
	for _, c := range bestByKey {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		if out[i].Role != out[j].Role {
			return out[i].Role < out[j].Role
		}
		if out[i].ContractID != out[j].ContractID {
			return out[i].ContractID < out[j].ContractID
		}
		return out[i].Framework < out[j].Framework
	})
	return out
}

func extractMethods(text string, inLiteral []bool, m []int, pat httpPattern) ([]string, float64) {
	if pat.isFetchCall {
		verb, conf, ok := extractFetchMethod(text, inLiteral, m[1])
		if !ok {
			return nil, 0
		}
		return []string{verb}, conf
	}
	if pat.isFlaskRoute {
		return extractFlaskRouteMethods(text, inLiteral, m[1]), pat.confidence
	}
	if pat.methodGrp > 0 {
		if v := extractSubmatch(text, m, pat.methodGrp); v != "" {
			return []string{v}, pat.confidence
		}
		// Fallback for Go http.NewRequest where group 2 holds http.MethodXxx.
		if pat.methodGrp == 1 && pat.pathGrp == 3 {
			if v := extractSubmatch(text, m, 2); v != "" {
				return []string{v}, pat.confidence
			}
		}
	}
	if pat.method != "" {
		return []string{pat.method}, pat.confidence
	}
	return nil, 0
}

func extractSubmatch(text string, m []int, grp int) string {
	if grp <= 0 || grp*2+1 >= len(m) {
		return ""
	}
	start, end := m[grp*2], m[grp*2+1]
	if start < 0 || end <= start || end > len(text) {
		return ""
	}
	return text[start:end]
}

func resolveSymbolName(lang string, role Role, line int, handlerName string, lines []string, sortedSyms []symbols.Symbol) string {
	if role == RoleProvider {
		if handlerName != "" {
			if resolved := findSymbolByName(sortedSyms, handlerName); resolved != "" {
				return resolved
			}
			return handlerName
		}
		// Python decorators (@app.get / @bp.route) precede the def line.
		if lang == "python" {
			if name := findFollowingPythonDef(line, lines, sortedSyms); name != "" {
				return name
			}
		}
	}
	return findEnclosingSymbol(sortedSyms, line)
}

func findFollowingPythonDef(decoratorLine int, lines []string, sortedSyms []symbols.Symbol) string {
	// Look ahead up to 5 lines past stacked decorators to find the handler def.
	maxLine := decoratorLine + 5
	if maxLine > len(lines) {
		maxLine = len(lines)
	}
	for ln := decoratorLine + 1; ln <= maxLine; ln++ {
		trimmed := strings.TrimSpace(lines[ln-1])
		if trimmed == "" || strings.HasPrefix(trimmed, "@") || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if m := pyDefRE.FindStringSubmatch(lines[ln-1]); len(m) >= 2 {
			if resolved := findSymbolByName(sortedSyms, m[1]); resolved != "" {
				return resolved
			}
			return m[1]
		}
		break
	}
	return ""
}

func findSymbolByName(sortedSyms []symbols.Symbol, ident string) string {
	short := ident
	if dot := strings.LastIndexByte(short, '.'); dot >= 0 {
		short = short[dot+1:]
	}
	for _, s := range sortedSyms {
		if s.Kind != "func" && s.Kind != "method" {
			continue
		}
		if s.QualifiedName == ident || (s.QualifiedName == "" && s.Name == ident) {
			if s.QualifiedName != "" {
				return s.QualifiedName
			}
			return s.Name
		}
	}
	for _, s := range sortedSyms {
		if s.Kind != "func" && s.Kind != "method" {
			continue
		}
		if s.Name == short {
			if s.QualifiedName != "" {
				return s.QualifiedName
			}
			return s.Name
		}
	}
	return ""
}

func findEnclosingSymbol(sortedSyms []symbols.Symbol, line int) string {
	best := ""
	bestStart := 0
	for _, s := range sortedSyms {
		if s.Kind != "func" && s.Kind != "method" {
			continue
		}
		if s.StartLine <= line && s.EndLine >= line && s.StartLine >= bestStart {
			bestStart = s.StartLine
			if s.QualifiedName != "" {
				best = s.QualifiedName
			} else {
				best = s.Name
			}
		}
	}
	return best
}

func isLikelyHTTPConsumerTarget(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	// Reject obvious non-HTTP schemes only when the scheme appears at the start
	// of the target, not inside a query parameter (e.g. ?next=https://...).
	if scheme, _, ok := extractLeadingScheme(lower); ok {
		return scheme == "http" || scheme == "https"
	}
	// Strip query/fragment for static asset and filesystem path checks.
	pathPart := lower
	if q := strings.IndexAny(pathPart, "?#"); q >= 0 {
		pathPart = pathPart[:q]
	}
	for _, prefix := range []string{"/static/", "/assets/", "/public/", "/etc/", "/tmp/", "/usr/", "/var/"} {
		if strings.HasPrefix(pathPart, prefix) {
			return false
		}
	}
	for _, ext := range []string{".css", ".png", ".jpg", ".jpeg", ".gif", ".svg", ".ico", ".woff", ".woff2", ".ttf", ".map"} {
		if strings.HasSuffix(pathPart, ext) {
			return false
		}
	}
	if strings.HasPrefix(s, "/") {
		return true
	}
	// Accept template base-URL prefixes (e.g. `${API_URL}/users`, `{base_url}/users`)
	// while conservatively omitting unanchored document-relative paths (`api/users`).
	if loc := tplBasePrefixRE.FindStringIndex(s); loc != nil && loc[1] < len(s) && s[loc[1]] == '/' {
		return true
	}
	return false
}

func hasAnyMarker(src []byte, markers [][]byte) bool {
	for _, m := range markers {
		if bytes.Contains(src, m) {
			return true
		}
	}
	return false
}

func patternMatchesLang(langs []string, lang string) bool {
	if len(langs) == 0 {
		return true
	}
	for _, l := range langs {
		if l == lang {
			return true
		}
	}
	return false
}

func buildLineOffsets(lines []string) []int {
	offs := make([]int, len(lines))
	pos := 0
	for i, l := range lines {
		offs[i] = pos
		pos += len(l) + 1
	}
	return offs
}

func lineAtOffset(lineOffsets []int, offset int) int {
	idx := sort.Search(len(lineOffsets), func(i int) bool {
		return lineOffsets[i] > offset
	})
	if idx <= 0 {
		return 1
	}
	return idx
}

// maskComments replaces language-specific comment bytes (preserving newlines
// and exact byte offsets) with spaces while respecting string literals. It also
// returns inLiteral, marking byte offsets inside string/template literals
// (excluding JS template `${...}` expression bodies).
func maskComments(src []byte, lang string) (string, []bool) {
	buf := make([]byte, len(src))
	copy(buf, src)
	n := len(buf)
	inLiteral := make([]bool, n)

	blank := func(start, end int) {
		for k := start; k < end; k++ {
			if buf[k] != '\n' {
				buf[k] = ' '
			}
		}
	}
	markLiteral := func(start, end int) {
		for k := start; k < end && k < n; k++ {
			inLiteral[k] = true
		}
	}

	if lang == "python" {
		for i := 0; i < n; {
			c := buf[i]
			if c == '"' || c == '\'' {
				litStart := i
				if i+2 < n && buf[i+1] == c && buf[i+2] == c {
					i += 3
					for i < n {
						if buf[i] == '\\' && i+1 < n {
							i += 2
							continue
						}
						if i+2 < n && buf[i] == c && buf[i+1] == c && buf[i+2] == c {
							i += 3
							break
						}
						i++
					}
					markLiteral(litStart, i)
					continue
				}
				i++
				for i < n && buf[i] != '\n' {
					if buf[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					if buf[i] == c {
						i++
						break
					}
					i++
				}
				markLiteral(litStart, i)
				continue
			}
			if c == '#' {
				start := i
				for i < n && buf[i] != '\n' {
					i++
				}
				blank(start, i)
				continue
			}
			i++
		}
		return string(buf), inLiteral
	}

	// Go, TypeScript, JavaScript: // line comments and /* ... */ block comments.
	isJS := lang == "typescript" || lang == "javascript"
	var tplBraceDepth []int
	inTemplate := false

	for i := 0; i < n; {
		if inTemplate {
			if buf[i] == '\\' && i+1 < n {
				inLiteral[i] = true
				inLiteral[i+1] = true
				i += 2
				continue
			}
			if buf[i] == '`' {
				inLiteral[i] = true
				inTemplate = false
				i++
				continue
			}
			if buf[i] == '$' && i+1 < n && buf[i+1] == '{' {
				inLiteral[i] = true
				inLiteral[i+1] = true
				tplBraceDepth = append(tplBraceDepth, 0)
				inTemplate = false
				i += 2
				continue
			}
			inLiteral[i] = true
			i++
			continue
		}

		c := buf[i]
		if c == '"' || c == '\'' {
			litStart := i
			i++
			for i < n && buf[i] != '\n' {
				if buf[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if buf[i] == c {
					i++
					break
				}
				i++
			}
			markLiteral(litStart, i)
			continue
		}
		if c == '`' {
			litStart := i
			i++
			if isJS {
				inLiteral[litStart] = true
				inTemplate = true
				continue
			}
			// Go raw string literal (no escapes).
			for i < n && buf[i] != '`' {
				i++
			}
			if i < n {
				i++
			}
			markLiteral(litStart, i)
			continue
		}
		if isJS && len(tplBraceDepth) > 0 {
			if c == '{' {
				tplBraceDepth[len(tplBraceDepth)-1]++
				i++
				continue
			}
			if c == '}' {
				if tplBraceDepth[len(tplBraceDepth)-1] == 0 {
					inLiteral[i] = true
					tplBraceDepth = tplBraceDepth[:len(tplBraceDepth)-1]
					inTemplate = true
					i++
					continue
				}
				tplBraceDepth[len(tplBraceDepth)-1]--
				i++
				continue
			}
		}
		if c == '/' && i+1 < n && buf[i+1] == '/' {
			start := i
			for i < n && buf[i] != '\n' {
				i++
			}
			blank(start, i)
			continue
		}
		if c == '/' && i+1 < n && buf[i+1] == '*' {
			start := i
			i += 2
			for i+1 < n && !(buf[i] == '*' && buf[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			blank(start, i)
			continue
		}
		if isJS && c == '/' && isJSRegexStart(buf, i) {
			if end, ok := scanJSRegexLiteral(buf, i); ok {
				markLiteral(i, end)
				i = end
				continue
			}
		}
		i++
	}
	return string(buf), inLiteral
}

func isJSRegexStart(buf []byte, pos int) bool {
	j := pos - 1
	for j >= 0 && (buf[j] == ' ' || buf[j] == '\t' || buf[j] == '\r') {
		j--
	}
	if j < 0 {
		return true
	}
	prev := buf[j]
	switch prev {
	case '(', '[', '{', '}', ',', ';', ':', '=', '!', '&', '|', '?', '~', '^', '+', '-', '*', '%', '<', '>', '\n':
		return true
	}
	if isIdentPart(prev) {
		end := j + 1
		for j >= 0 && isIdentPart(buf[j]) {
			j--
		}
		kw := string(buf[j+1 : end])
		switch kw {
		case "return", "case", "throw", "in", "of", "typeof", "void", "delete", "new", "await", "yield", "else", "do":
			return true
		}
	}
	return false
}

func scanJSRegexLiteral(buf []byte, start int) (int, bool) {
	n := len(buf)
	if start >= n || buf[start] != '/' {
		return start, false
	}
	i := start + 1
	if i >= n || buf[i] == '/' || buf[i] == '*' || buf[i] == '\n' {
		return start, false
	}
	inClass := false
	for i < n && buf[i] != '\n' {
		c := buf[i]
		if c == '\\' && i+1 < n && buf[i+1] != '\n' {
			i += 2
			continue
		}
		if c == '[' {
			inClass = true
			i++
			continue
		}
		if c == ']' && inClass {
			inClass = false
			i++
			continue
		}
		if c == '/' && !inClass {
			i++
			for i < n && ((buf[i] >= 'a' && buf[i] <= 'z') || (buf[i] >= 'A' && buf[i] <= 'Z')) {
				i++
			}
			return i, true
		}
		i++
	}
	return start, false
}

func skipJSString(text string, i int) int {
	if i >= len(text) {
		return i
	}
	q := text[i]
	i++
	for i < len(text) {
		if text[i] == '\\' && i+1 < len(text) {
			i += 2
			continue
		}
		if q == '`' && text[i] == '$' && i+1 < len(text) && text[i+1] == '{' {
			if closeB := findMatchingExprBrace(text, i+1, true); closeB > i+1 {
				i = closeB + 1
				continue
			}
		}
		if text[i] == q {
			return i + 1
		}
		i++
	}
	return i
}

func skipSpace(text string, i int) int {
	for i < len(text) && (text[i] == ' ' || text[i] == '\t' || text[i] == '\r' || text[i] == '\n') {
		i++
	}
	return i
}

// extractFetchMethod inspects the second argument of a JS/TS fetch(url, opts?)
// call using balanced delimiter scanning so nested calls/objects (such as
// JSON.stringify(data) or headers: makeHeaders()) do not truncate scanning and
// nested { method: ... } properties are ignored.
func extractFetchMethod(text string, inLiteral []bool, afterURLPos int) (string, float64, bool) {
	n := len(text)
	i := afterURLPos
	parenDepth := 1
	braceDepth := 0
	bracketDepth := 0

	// Advance to top-level ',' separating URL from options, or ')' closing fetch(.
	foundComma := false
	for i < n && parenDepth > 0 {
		if i < len(inLiteral) && inLiteral[i] {
			i++
			continue
		}
		c := text[i]
		if c == '"' || c == '\'' || c == '`' {
			i = skipJSString(text, i)
			continue
		}
		switch c {
		case '(':
			parenDepth++
		case ')':
			parenDepth--
		case '{':
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case ',':
			if parenDepth == 1 && braceDepth == 0 && bracketDepth == 0 {
				foundComma = true
				i++
			}
		}
		if foundComma {
			break
		}
		i++
	}
	if !foundComma {
		return "GET", 0.70, true
	}

	i = skipSpace(text, i)
	if i >= n || text[i] == ')' {
		return "GET", 0.70, true
	}
	if text[i] != '{' {
		// Only default to GET when the options argument is explicitly absent
		// (undefined/null). Any dynamic variable or call expression such as
		// `fetch('/orders', options)` could specify POST/PUT/DELETE, so leave
		// the method unresolved instead of fabricating a GET contract.
		if isIdentStart(text[i]) {
			start := i
			for i < n && isIdentPart(text[i]) {
				i++
			}
			ident := text[start:i]
			after := skipSpace(text, i)
			if (ident == "undefined" || ident == "null") && (after >= n || text[after] == ')' || text[after] == ',') {
				return "GET", 0.70, true
			}
		}
		return "", 0, false
	}

	// Scan all top-level properties of the options object literal (last-write-wins)
	// so a later spread (`...options`) or overriding `method` property is not
	// missed by an early return.
	i++ // consume '{'
	braceDepth = 1
	parenDepth = 0
	bracketDepth = 0
	resolvedMethod := ""
	hasExplicitMethod := false
	sawDynamicMethod := false
	sawProto := false

	for i < n && braceDepth > 0 {
		i = skipSpace(text, i)
		if i >= n {
			break
		}
		if text[i] == '}' {
			break
		}
		if text[i] == ',' {
			i++
			continue
		}
		// Spread properties (`{ ...opts }`) may override any earlier method.
		if text[i] == '.' && i+2 < n && text[i+1] == '.' && text[i+2] == '.' {
			sawDynamicMethod = true
			hasExplicitMethod = false
			resolvedMethod = ""
		}

		// Parse property key at top level of options object.
		isMethodKey := false
		if text[i] == '\'' || text[i] == '"' {
			q := text[i]
			end := skipJSString(text, i)
			if end-i >= 2 && text[end-1] == q {
				key := decodeRouteLiteralEscapes(text[i+1 : end-1])
				if key == "method" {
					isMethodKey = true
				} else if key == "__proto__" {
					sawProto = true
				}
			}
			i = end
		} else if text[i] == '[' {
			closeBracket := findMatchingCloseBracket(text, inLiteral, i)
			if closeBracket < 0 {
				sawDynamicMethod = true
				hasExplicitMethod = false
				resolvedMethod = ""
				break
			}
			inner := strings.TrimSpace(text[i+1 : closeBracket])
			if key, ok := parseStaticJSStringLiteral(inner); ok {
				if key == "method" {
					isMethodKey = true
				} else if key == "__proto__" {
					sawProto = true
				}
			} else {
				// Dynamic computed property key (e.g. [key], [getKey()], [`meth${x}`])
				// may resolve to "method" and override any earlier method.
				sawDynamicMethod = true
				hasExplicitMethod = false
				resolvedMethod = ""
			}
			i = closeBracket + 1
		} else if isIdentStart(text[i]) {
			start := i
			for i < n && isIdentPart(text[i]) {
				i++
			}
			ident := text[start:i]
			if ident == "method" {
				isMethodKey = true
			} else if ident == "__proto__" {
				sawProto = true
			} else if ident == "get" || ident == "set" || ident == "async" {
				// Accessor/method property syntax such as `get method() { return 'POST'; }`
				// or `get ['method']() { ... }` or `get [k]() { ... }`.
				afterMod := skipSpace(text, i)
				if afterMod < n && text[afterMod] != ':' && text[afterMod] != ',' && text[afterMod] != '}' && text[afterMod] != '=' && text[afterMod] != '(' {
					i = afterMod
					if text[i] == '\'' || text[i] == '"' {
						q := text[i]
						end := skipJSString(text, i)
						if end-i >= 2 && text[end-1] == q && decodeRouteLiteralEscapes(text[i+1:end-1]) == "method" {
							sawDynamicMethod = true
							hasExplicitMethod = false
							resolvedMethod = ""
						}
						i = end
					} else if text[i] == '[' {
						closeBracket := findMatchingCloseBracket(text, inLiteral, i)
						if closeBracket < 0 {
							sawDynamicMethod = true
							hasExplicitMethod = false
							resolvedMethod = ""
							break
						}
						inner := strings.TrimSpace(text[i+1 : closeBracket])
						if key, ok := parseStaticJSStringLiteral(inner); !ok || key == "method" {
							sawDynamicMethod = true
							hasExplicitMethod = false
							resolvedMethod = ""
						}
						i = closeBracket + 1
					} else if isIdentStart(text[i]) {
						mStart := i
						for i < n && isIdentPart(text[i]) {
							i++
						}
						if text[mStart:i] == "method" {
							sawDynamicMethod = true
							hasExplicitMethod = false
							resolvedMethod = ""
						}
					}
				}
			}
		}

		i = skipSpace(text, i)
		if isMethodKey {
			if i < n && text[i] == ':' {
				i = skipSpace(text, i+1)
				matchedLiteral := false
				if i < n && (text[i] == '\'' || text[i] == '"' || text[i] == '`') {
					q := text[i]
					end := skipJSString(text, i)
					afterVal := skipSpace(text, end)
					if end-i >= 2 && text[end-1] == q && (afterVal >= n || text[afterVal] == ',' || text[afterVal] == '}') {
						val := strings.TrimSpace(text[i+1 : end-1])
						if q != '`' || !strings.Contains(val, "${") {
							val = strings.TrimSpace(decodeRouteLiteralEscapes(val))
							if val != "" && pyIdentRE.MatchString(val) {
								// WHATWG Fetch only byte-uppercases DELETE, GET, HEAD, OPTIONS, POST,
								// and PUT case-insensitively; other methods (notably 'patch' vs 'PATCH')
								// are preserved case-sensitively on the wire. Conservatively reject
								// non-uppercase tokens outside that set rather than fabricating uppercase.
								upper := strings.ToUpper(val)
								switch upper {
								case "DELETE", "GET", "HEAD", "OPTIONS", "POST", "PUT":
									resolvedMethod = upper
									hasExplicitMethod = true
									sawDynamicMethod = false
									matchedLiteral = true
								default:
									if val == "PATCH" {
										resolvedMethod = val
										hasExplicitMethod = true
										sawDynamicMethod = false
										matchedLiteral = true
									}
								}
							}
						}
					}
					i = end
				}
				if !matchedLiteral {
					sawDynamicMethod = true
					hasExplicitMethod = false
					resolvedMethod = ""
				}
			} else if i < n && (text[i] == ',' || text[i] == '}' || text[i] == '=') {
				// Shorthand `{ method }` has a dynamic value.
				sawDynamicMethod = true
				hasExplicitMethod = false
				resolvedMethod = ""
			}
		}

		// Advance to the next top-level ',' or '}' of the options object.
		for i < n && braceDepth > 0 {
			if i < len(inLiteral) && inLiteral[i] {
				i++
				continue
			}
			c := text[i]
			if c == '"' || c == '\'' || c == '`' {
				i = skipJSString(text, i)
				continue
			}
			switch c {
			case '(':
				parenDepth++
			case ')':
				if parenDepth > 0 {
					parenDepth--
				}
			case '[':
				bracketDepth++
			case ']':
				if bracketDepth > 0 {
					bracketDepth--
				}
			case '{':
				braceDepth++
			case '}':
				braceDepth--
				if braceDepth == 0 {
					break
				}
			case ',':
				if braceDepth == 1 && parenDepth == 0 && bracketDepth == 0 {
					i++
					goto nextProp
				}
			}
			i++
		}
	nextProp:
	}

	// Verify the closing `}` terminates the options argument (followed by `)` or `,`);
	// compound expressions like `{ method: 'GET' } && { method: 'POST' }` must remain unresolved.
	afterObjPos := i
	if afterObjPos < n && text[afterObjPos] == '}' {
		afterObjPos++
	}
	afterObjPos = skipSpace(text, afterObjPos)
	if afterObjPos < n && text[afterObjPos] != ')' && text[afterObjPos] != ',' {
		return "", 0, false
	}

	if sawDynamicMethod || (!hasExplicitMethod && sawProto) {
		return "", 0, false
	}
	if hasExplicitMethod {
		return resolvedMethod, 0.90, true
	}
	return "GET", 0.70, true
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

// extractFlaskRouteMethods scans the balanced argument list of a Flask
// @app.route("/path", ...) decorator. It defaults to GET only when no `methods=`
// keyword argument is present; when `methods=` is present with a variable name,
// it attempts same-file constant resolution and leaves the method unresolved
// (returning nil) if it cannot be statically determined.
func extractFlaskRouteMethods(text string, inLiteral []bool, afterURLPos int) []string {
	args, ok := scanBalancedCallArgs(text, afterURLPos)
	if !ok {
		return nil
	}
	segments := splitTopLevelComma(args)
	sawKwargsUnpack := false
	for _, seg := range segments {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if strings.HasPrefix(seg, "**") {
			sawKwargsUnpack = true
			continue
		}
		eq := strings.IndexByte(seg, '=')
		if eq <= 0 {
			continue
		}
		if strings.TrimSpace(seg[:eq]) != "methods" {
			continue
		}
		val := strings.TrimSpace(seg[eq+1:])
		if verbs := extractQuotedVerbs(val); len(verbs) > 0 {
			return verbs
		}
		if pyIdentRE.MatchString(val) {
			if verbs := resolvePythonConstVerbs(text, inLiteral, val); len(verbs) > 0 {
				return verbs
			}
		}
		// methods= was explicitly specified but could not be statically resolved.
		return nil
	}
	if sawKwargsUnpack {
		return nil
	}
	return []string{"GET"}
}

func scanBalancedCallArgs(text string, startPos int) (string, bool) {
	n := len(text)
	i := startPos
	parenDepth := 1
	for i < n && parenDepth > 0 {
		c := text[i]
		if c == '`' {
			i = skipJSString(text, i)
			continue
		}
		if c == '"' || c == '\'' {
			if i+2 < n && text[i+1] == c && text[i+2] == c {
				i += 3
				for i < n {
					if text[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					if i+2 < n && text[i] == c && text[i+1] == c && text[i+2] == c {
						i += 3
						break
					}
					i++
				}
				continue
			}
			i = skipJSString(text, i)
			continue
		}
		switch c {
		case '(':
			parenDepth++
		case ')':
			parenDepth--
			if parenDepth == 0 {
				return text[startPos:i], true
			}
		}
		i++
	}
	return "", false
}

func splitTopLevelComma(s string) []string {
	var parts []string
	start := 0
	parenDepth, bracketDepth, braceDepth := 0, 0, 0
	for i := 0; i < len(s); {
		c := s[i]
		if c == '"' || c == '\'' || c == '`' {
			if (c == '"' || c == '\'') && i+2 < len(s) && s[i+1] == c && s[i+2] == c {
				i += 3
				for i < len(s) {
					if s[i] == '\\' && i+1 < len(s) {
						i += 2
						continue
					}
					if i+2 < len(s) && s[i] == c && s[i+1] == c && s[i+2] == c {
						i += 3
						break
					}
					i++
				}
				continue
			}
			i = skipJSString(s, i)
			continue
		}
		switch c {
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case '{':
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
		case ',':
			if parenDepth == 0 && bracketDepth == 0 && braceDepth == 0 {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
		i++
	}
	if start <= len(s) {
		parts = append(parts, s[start:])
	}
	return parts
}

func extractQuotedVerbs(val string) []string {
	val = strings.TrimSpace(val)
	if len(val) < 2 {
		return nil
	}
	open, closeCh := val[0], val[len(val)-1]
	if !((open == '[' && closeCh == ']') || (open == '(' && closeCh == ')') || (open == '{' && closeCh == '}')) {
		return nil
	}
	// Verify the opening delimiter matches the very last character (rejects
	// compound expressions such as `['GET'] if False else ['POST']`).
	depth := 0
	for i := 0; i < len(val); i++ {
		c := val[i]
		if c == '\'' || c == '"' {
			q := c
			i++
			for i < len(val) {
				if val[i] == '\\' && i+1 < len(val) {
					i += 2
					continue
				}
				if val[i] == q {
					break
				}
				i++
			}
			continue
		}
		if c == open {
			depth++
		} else if c == closeCh {
			depth--
			if depth == 0 && i != len(val)-1 {
				return nil
			}
		}
	}
	if depth != 0 {
		return nil
	}
	// Every non-empty element must be a single static quoted HTTP verb literal.
	segs := splitTopLevelComma(val[1 : len(val)-1])
	var out []string
	for _, seg := range segs {
		s := strings.TrimSpace(seg)
		if s == "" {
			continue
		}
		verb, ok := parseStaticPythonStringLiteral(s)
		if !ok {
			return nil
		}
		verb = strings.TrimSpace(verb)
		if verb == "" || !pyIdentRE.MatchString(verb) {
			return nil
		}
		out = append(out, verb)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func resolvePythonConstVerbs(text string, inLiteral []bool, ident string) []string {
	// Match all non-literal assignments to `ident` across all indentation levels.
	// Only resolve when there is a single unambiguous module-level (column-0)
	// assignment and no local/indented shadowing assignments in the file.
	assignRE := regexp.MustCompile(`(?m)^([ \t]*)` + regexp.QuoteMeta(ident) + `\s*=\s*([^\n]+)$`)
	locs := assignRE.FindAllStringSubmatchIndex(text, -1)
	var rhs string
	found := 0
	for _, m := range locs {
		if len(m) < 6 {
			continue
		}
		// Skip assignments inside string literals / docstrings.
		if m[0] < len(inLiteral) && inLiteral[m[0]] {
			continue
		}
		// Reject any indented (function/class-local) binding: it either shadows
		// a module-level constant or belongs only to a local scope.
		if m[3] > m[2] {
			return nil
		}
		found++
		if found > 1 {
			return nil
		}
		rhs = strings.TrimSpace(text[m[4]:m[5]])
	}
	if found != 1 {
		return nil
	}
	// Reject if any Python function parameter shadows `ident` (e.g. `def install(METHODS):`).
	pyDefParamRE := regexp.MustCompile(`(?m)^[ \t]*(?:async\s+)?def\s+[A-Za-z_][A-Za-z0-9_]*\s*\(([^)]*)\)`)
	for _, dm := range pyDefParamRE.FindAllStringSubmatchIndex(text, -1) {
		if len(dm) < 4 || (dm[0] < len(inLiteral) && inLiteral[dm[0]]) {
			continue
		}
		for _, seg := range splitTopLevelComma(text[dm[2]:dm[3]]) {
			p := strings.TrimSpace(seg)
			if eq := strings.IndexByte(p, '='); eq >= 0 {
				p = strings.TrimSpace(p[:eq])
			}
			if colon := strings.IndexByte(p, ':'); colon >= 0 {
				p = strings.TrimSpace(p[:colon])
			}
			p = strings.TrimSpace(strings.TrimLeft(p, "*"))
			if p == ident {
				return nil
			}
		}
	}
	// Reject if `ident` undergoes any in-place mutation (slice/index assignment,
	// augmented assignment, list mutator method, or `del`).
	quotedIdent := regexp.QuoteMeta(ident)
	mutRE := regexp.MustCompile(`(?m)(?:\b` + quotedIdent + `\s*(?:\[[^\]]*\]\s*=|[+\-*/%&|^]=|\.(?:append|extend|insert|pop|remove|clear|reverse|sort)\s*\()|\bdel\s+` + quotedIdent + `\b)`)
	for _, mm := range mutRE.FindAllStringIndex(text, -1) {
		if mm[0] < len(inLiteral) && inLiteral[mm[0]] {
			continue
		}
		return nil
	}
	rhs = strings.TrimRight(rhs, "; \t\r")
	return extractQuotedVerbs(rhs)
}

type nestControllerScope struct {
	start   int
	end     int
	prefix  string
	dynamic bool
}

func findNestControllerScopes(text string, inLiteral []bool) []nestControllerScope {
	locs := nestControllerRE.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return nil
	}
	var scopes []nestControllerScope
	for _, loc := range locs {
		if loc[0] < len(inLiteral) && inLiteral[loc[0]] {
			continue
		}
		args, ok := scanBalancedCallArgs(text, loc[1])
		if !ok {
			continue
		}
		prefix, dynamic := extractNestControllerPrefix(args)
		if prefix == "" && !dynamic {
			continue
		}
		afterDecorator := loc[1] + len(args) + 1
		// Locate the class keyword following the @Controller decorator.
		classPos := -1
		for _, cl := range nestClassKwRE.FindAllStringIndex(text[afterDecorator:], -1) {
			pos := afterDecorator + cl[0]
			if pos < len(inLiteral) && inLiteral[pos] {
				continue
			}
			classPos = afterDecorator + cl[1]
			break
		}
		if classPos < 0 {
			continue
		}
		// Find opening '{' of class body, skipping string/template/regex literals.
		bodyStart := -1
		for i := classPos; i < len(text); {
			if i < len(inLiteral) && inLiteral[i] {
				i++
				continue
			}
			c := text[i]
			if c == '"' || c == '\'' || c == '`' {
				i = skipJSString(text, i)
				continue
			}
			if c == '{' {
				bodyStart = i
				break
			}
			i++
		}
		if bodyStart < 0 {
			continue
		}
		// Find matching closing '}' of class body, ignoring braces in literals
		// (including JS regex literals such as `/}/`).
		bodyEnd := findMatchingCloseBrace(text, inLiteral, bodyStart)
		if bodyEnd < 0 {
			bodyEnd = len(text)
		}
		scopes = append(scopes, nestControllerScope{
			start:   bodyStart,
			end:     bodyEnd,
			prefix:  prefix,
			dynamic: dynamic,
		})
	}
	return scopes
}

func extractNestControllerPrefix(args string) (string, bool) {
	args = strings.TrimSpace(args)
	if args == "" {
		return "", false
	}
	// Direct string/template literal form: `@Controller('users')` or `@Controller('')`.
	// Require the entire argument to be a single static literal so compound
	// expressions like `@Controller('v1' + '/users')` are marked dynamic.
	if val, ok := parseStaticJSStringLiteral(args); ok {
		return strings.TrimSpace(val), false
	}
	// Object options form: `@Controller({ path: 'users', ... })` — scan all
	// top-level properties with last-write-wins so a later spread (`...opts`)
	// or computed key (`[k]: ...`) overrides an earlier static `path`.
	if isSingleBalancedJSObjectLiteral(args) {
		inner := strings.TrimSpace(args[1 : len(args)-1])
		if inner == "" {
			return "", false
		}
		prefix := ""
		hasPrefix := false
		dynamic := false
		for _, seg := range splitTopLevelComma(inner) {
			seg = strings.TrimSpace(seg)
			if seg == "" {
				continue
			}
			if strings.HasPrefix(seg, "...") {
				dynamic = true
				hasPrefix = false
				prefix = ""
				continue
			}
			if isJSAccessorForKey(seg, "path") {
				dynamic = true
				hasPrefix = false
				prefix = ""
				continue
			}
			colon := strings.IndexByte(seg, ':')
			if colon < 0 {
				if seg == "path" {
					dynamic = true
					hasPrefix = false
					prefix = ""
				}
				continue
			}
			key := strings.TrimSpace(seg[:colon])
			if strings.HasPrefix(key, "[") && strings.HasSuffix(key, "]") {
				innerKey := strings.TrimSpace(key[1 : len(key)-1])
				if staticKey, ok := parseStaticJSStringLiteral(innerKey); ok {
					if staticKey == "path" {
						valExpr := strings.TrimSpace(seg[colon+1:])
						if val, ok := parseStaticJSStringLiteral(valExpr); ok {
							prefix = strings.TrimSpace(val)
							hasPrefix = true
							dynamic = false
						} else {
							dynamic = true
							hasPrefix = false
							prefix = ""
						}
					}
				} else {
					dynamic = true
					hasPrefix = false
					prefix = ""
				}
				continue
			}
			if jsObjectKeyMatches(key, "path") {
				valExpr := strings.TrimSpace(seg[colon+1:])
				if val, ok := parseStaticJSStringLiteral(valExpr); ok {
					prefix = strings.TrimSpace(val)
					hasPrefix = true
					dynamic = false
				} else {
					dynamic = true
					hasPrefix = false
					prefix = ""
				}
			} else if jsObjectKeyMatches(key, "__proto__") && !hasPrefix {
				dynamic = true
			}
		}
		if dynamic {
			return "", true
		}
		if hasPrefix {
			return prefix, false
		}
		return "", false
	}
	return "", true
}

func enclosingNestPrefix(scopes []nestControllerScope, offset int) (nestControllerScope, bool) {
	for _, sc := range scopes {
		if offset >= sc.start && offset <= sc.end {
			return sc, true
		}
	}
	return nestControllerScope{}, false
}

func joinRoutePrefix(prefix, sub string) string {
	p := strings.TrimSpace(prefix)
	s := strings.TrimSpace(sub)
	if p == "" {
		return s
	}
	if s == "" {
		if strings.HasPrefix(p, "/") {
			return p
		}
		return "/" + p
	}
	if s == "/" {
		p = strings.TrimRight(p, "/")
		if p == "" {
			return "/"
		}
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		return p + "/"
	}
	p = strings.TrimRight(p, "/")
	s = strings.TrimLeft(s, "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return p + "/" + s
}

// isCompleteCallArg reports whether the quoted literal ending just before
// afterQuotePos constitutes the entire call argument (i.e. the next non-space
// byte is ',' or ')'), rejecting partial expressions such as `'/users/' + id`
// or `'/users/{}'.format(id)`.
func isCompleteCallArg(text string, afterQuotePos int) bool {
	pos := skipSpace(text, afterQuotePos)
	return pos < len(text) && (text[pos] == ',' || text[pos] == ')')
}

type goRouterGroupBinding struct {
	name      string
	assignPos int
	scopeEnd  int
	prefix    string
	dynamic   bool
}

func isGoIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isGoIdentPart(c byte) bool {
	return isGoIdentStart(c) || (c >= '0' && c <= '9')
}

var goAssignResetRE = regexp.MustCompile(`(?:^|[\n;{])\s*(?:var\s+)?([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)?)\s*(:?=)`)
var goMultiAssignResetRE = regexp.MustCompile(`(?:^|[\n;{])\s*(?:var\s+)?([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)?(?:\s*,\s*[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)?)+)\s*(:?=)`)

// findGoRouterGroupBindings scans Go source (with comments masked and string
// literals marked in inLiteral) for Gin/Echo/Fiber `.Group(...)` variable
// bindings and Chi `.Route(prefix, func(r chi.Router) { ... })` scoped
// bindings. Static prefixes are resolved and chained in source order; dynamic
// prefixes mark the receiver as dynamic so routes registered on it are omitted
// rather than emitted without their prefix. Intervening declarations or
// assignments to a tracked variable (e.g. `api := gin.Default()`) shadow/reset
// the outer prefix within their enclosing block scope.
func findGoRouterGroupBindings(text string, inLiteral []bool) []goRouterGroupBinding {
	matches := goGroupOrRouteRE.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}

	type groupEvent struct {
		pos           int
		isReset       bool
		isFuncParam   bool
		isMultiAssign bool
		resetName     string
		resetStart    int
		resetRHSStart int
		resetIsDecl   bool
		resetScopeEnd int
		match         []int
	}
	groupAssignStarts := make(map[int]bool)
	routeBodyStarts := make(map[int]bool)
	trackedNames := make(map[string]bool)
	events := make([]groupEvent, 0, len(matches))

	for _, m := range matches {
		dotPos := m[0]
		if dotPos < len(inLiteral) && inLiteral[dotPos] {
			continue
		}
		methodName := text[m[2]:m[3]]
		openParen := m[1] - 1
		closeParen := findMatchingCloseParen(text, inLiteral, openParen)
		if closeParen < 0 {
			continue
		}
		if methodName == "Group" {
			if paramName, bodyStart, _, ok := parseChiGroupCallback(text, inLiteral, openParen, closeParen); ok {
				trackedNames[paramName] = true
				routeBodyStarts[bodyStart] = true
			} else {
				afterClose := skipSpace(text, closeParen+1)
				if afterClose < len(text) && text[afterClose] == '.' {
					continue
				}
				chainStart := findGoReceiverStart(text, inLiteral, dotPos)
				if lhs, _, ok := parseGoGroupAssignLHS(text, inLiteral, chainStart); ok {
					trackedNames[lhs] = true
					// Record the assignment operator area so we don't emit a reset
					// for this same `.Group(...)` assignment.
					groupAssignStarts[chainStart] = true
				}
			}
		} else if methodName == "Route" {
			if paramName, bodyStart, _, ok := parseChiRouteCallback(text, inLiteral, openParen, closeParen); ok {
				trackedNames[paramName] = true
				routeBodyStarts[bodyStart] = true
			}
		}
		events = append(events, groupEvent{pos: dotPos, match: m})
	}

	if len(trackedNames) > 0 {
		allAssigns := goAssignResetRE.FindAllStringSubmatchIndex(text, -1)
		// Transitive alias discovery: if `alias := api` assigns a tracked router
		// to a new identifier, add `alias` to trackedNames so its binding and
		// subsequent reassignments/shadows are tracked too.
		for pass := 0; pass < 4; pass++ {
			added := false
			for _, am := range allAssigns {
				nameStart, nameEnd := am[2], am[3]
				opEnd := am[5]
				if nameStart < len(inLiteral) && inLiteral[nameStart] {
					continue
				}
				if opEnd < len(text) && text[opEnd] == '=' {
					continue
				}
				name := text[nameStart:nameEnd]
				if trackedNames[name] {
					continue
				}
				rhsStart := skipSpace(text, opEnd)
				if groupAssignStarts[rhsStart] {
					continue
				}
				rhsEnd := rhsStart
				for rhsEnd < len(text) && (isGoIdentPart(text[rhsEnd]) || text[rhsEnd] == '.') {
					rhsEnd++
				}
				afterRHS := rhsEnd
				for afterRHS < len(text) && (text[afterRHS] == ' ' || text[afterRHS] == '\t') {
					afterRHS++
				}
				if rhsEnd > rhsStart && (afterRHS >= len(text) || text[afterRHS] == '\n' || text[afterRHS] == '\r' || text[afterRHS] == ';' || text[afterRHS] == '}') {
					rhsName := text[rhsStart:rhsEnd]
					if trackedNames[rhsName] {
						trackedNames[name] = true
						added = true
					}
				}
			}
			if !added {
				break
			}
		}

		for _, am := range allAssigns {
			nameStart, nameEnd := am[2], am[3]
			opStart, opEnd := am[4], am[5]
			if nameStart < len(inLiteral) && inLiteral[nameStart] {
				continue
			}
			// Reject `==` comparisons.
			if opEnd < len(text) && text[opEnd] == '=' {
				continue
			}
			name := text[nameStart:nameEnd]
			if !trackedNames[name] {
				continue
			}
			rhsStart := skipSpace(text, opEnd)
			if groupAssignStarts[rhsStart] {
				continue
			}
			events = append(events, groupEvent{
				pos:           opStart,
				isReset:       true,
				resetName:     name,
				resetStart:    nameStart,
				resetRHSStart: rhsStart,
				resetIsDecl:   text[opStart:opEnd] == ":=" || isGoVarDeclBefore(text, nameStart),
			})
		}

		for _, mm := range goMultiAssignResetRE.FindAllStringSubmatchIndex(text, -1) {
			lhsStart, lhsEnd := mm[2], mm[3]
			opStart, opEnd := mm[4], mm[5]
			if lhsStart < len(inLiteral) && inLiteral[lhsStart] {
				continue
			}
			if opEnd < len(text) && text[opEnd] == '=' {
				continue
			}
			isDecl := text[opStart:opEnd] == ":=" || isGoVarDeclBefore(text, lhsStart)
			for _, part := range strings.Split(text[lhsStart:lhsEnd], ",") {
				name := strings.TrimSpace(part)
				if !trackedNames[name] {
					continue
				}
				events = append(events, groupEvent{
					pos:           opStart,
					isReset:       true,
					isMultiAssign: true,
					resetName:     name,
					resetStart:    lhsStart,
					resetIsDecl:   isDecl,
				})
			}
		}

		// Track Go function/callback parameters that shadow a tracked router
		// variable name (e.g. `func(api *gin.Engine) { api.GET("/health", h) }`),
		// excluding `.Route(...)` callbacks whose parameter binding is handled above.
		goFuncParamRE := regexp.MustCompile(`\bfunc\s*(?:\([^)]*\)\s*)?(?:[A-Za-z_][A-Za-z0-9_]*\s*)?\(([^)]*)\)[^{;\n]*\{`)
		for _, fm := range goFuncParamRE.FindAllStringSubmatchIndex(text, -1) {
			if len(fm) < 4 || (fm[0] < len(inLiteral) && inLiteral[fm[0]]) {
				continue
			}
			bodyStart := fm[1] - 1
			if routeBodyStarts[bodyStart] {
				continue
			}
			bodyEnd := findMatchingCloseBrace(text, inLiteral, bodyStart)
			if bodyEnd < 0 {
				continue
			}
			params := text[fm[2]:fm[3]]
			for _, seg := range splitTopLevelComma(params) {
				fields := strings.Fields(strings.TrimSpace(seg))
				if len(fields) == 0 {
					continue
				}
				pname := fields[0]
				if trackedNames[pname] {
					events = append(events, groupEvent{
						pos:           bodyStart,
						isReset:       true,
						isFuncParam:   true,
						resetName:     pname,
						resetStart:    bodyStart + 1,
						resetIsDecl:   true,
						resetScopeEnd: bodyEnd,
					})
				}
			}
		}
	}

	sort.SliceStable(events, func(i, j int) bool {
		return events[i].pos < events[j].pos
	})

	var bindings []goRouterGroupBinding
	for _, ev := range events {
		if ev.isReset {
			localScopeEnd := ev.resetScopeEnd
			if localScopeEnd <= 0 {
				localScopeEnd = findEnclosingGoBlockEnd(text, inLiteral, ev.resetStart)
			}
			isDyn := false
			resetPrefix := ""
			if ev.isFuncParam {
				hasActiveOuter := false
				for i := len(bindings) - 1; i >= 0; i-- {
					prev := bindings[i]
					if prev.name == ev.resetName && prev.assignPos <= ev.pos && ev.pos <= prev.scopeEnd {
						hasActiveOuter = true
						break
					}
				}
				if !hasActiveOuter {
					continue
				}
				isDyn = true
			} else if ev.isMultiAssign {
				isDyn = true
			} else if ev.resetRHSStart > 0 && ev.resetRHSStart < len(text) {
				// If RHS is a plain identifier referencing a tracked router
				// variable (e.g. `api = other`), propagate its active prefix/dynamic
				// state rather than falsely resetting to an empty prefix.
				rhsEnd := ev.resetRHSStart
				for rhsEnd < len(text) && (isGoIdentPart(text[rhsEnd]) || text[rhsEnd] == '.') {
					rhsEnd++
				}
				afterRHS := rhsEnd
				for afterRHS < len(text) && (text[afterRHS] == ' ' || text[afterRHS] == '\t') {
					afterRHS++
				}
				if rhsEnd > ev.resetRHSStart && (afterRHS >= len(text) || text[afterRHS] == '\n' || text[afterRHS] == '\r' || text[afterRHS] == ';' || text[afterRHS] == '}') {
					rhsName := text[ev.resetRHSStart:rhsEnd]
					for i := len(bindings) - 1; i >= 0; i-- {
						prev := bindings[i]
						if prev.name == rhsName && prev.assignPos <= ev.pos && ev.pos <= prev.scopeEnd {
							resetPrefix = prev.prefix
							isDyn = prev.dynamic
							break
						}
					}
				}
			}
			b := goRouterGroupBinding{
				name:      ev.resetName,
				prefix:    resetPrefix,
				assignPos: ev.pos,
				scopeEnd:  localScopeEnd,
				dynamic:   isDyn,
			}
			appendGoRouterGroupBinding(text, inLiteral, &bindings, b, ev.resetStart, ev.resetIsDecl)
			continue
		}
		m := ev.match
		dotPos := m[0]
		methodName := text[m[2]:m[3]]
		openParen := m[1] - 1
		closeParen := findMatchingCloseParen(text, inLiteral, openParen)
		if closeParen < 0 {
			continue
		}

		parentPrefix, parentDyn := resolveGoReceiverPrefix(text, inLiteral, dotPos, bindings, 0)
		argPrefix, argStatic := extractStaticGoStringArg(text, openParen+1)

		if methodName == "Group" {
			if paramName, bodyStart, bodyEnd, ok := parseChiGroupCallback(text, inLiteral, openParen, closeParen); ok {
				b := goRouterGroupBinding{
					name:      paramName,
					assignPos: bodyStart,
					scopeEnd:  bodyEnd,
					prefix:    parentPrefix,
					dynamic:   parentDyn,
				}
				bindings = append(bindings, b)
				continue
			}
			chainStart := findGoReceiverStart(text, inLiteral, dotPos)
			lhs, isDecl, ok := parseGoGroupAssignLHS(text, inLiteral, chainStart)
			if !ok {
				continue
			}
			localScopeEnd := findEnclosingGoBlockEnd(text, inLiteral, chainStart)
			b := goRouterGroupBinding{
				name:      lhs,
				assignPos: closeParen + 1,
				scopeEnd:  localScopeEnd,
			}
			if parentDyn || !argStatic {
				b.dynamic = true
			} else {
				b.prefix = joinRoutePrefix(parentPrefix, argPrefix)
			}
			appendGoRouterGroupBinding(text, inLiteral, &bindings, b, chainStart, isDecl)
			continue
		}

		if methodName == "Route" {
			paramName, bodyStart, bodyEnd, ok := parseChiRouteCallback(text, inLiteral, openParen, closeParen)
			if !ok {
				continue
			}
			b := goRouterGroupBinding{
				name:      paramName,
				assignPos: bodyStart,
				scopeEnd:  bodyEnd,
			}
			if parentDyn || !argStatic {
				b.dynamic = true
			} else {
				b.prefix = joinRoutePrefix(parentPrefix, argPrefix)
			}
			bindings = append(bindings, b)
		}
	}
	return bindings
}

func hasActiveGoGroupBinding(text string, inLiteral []bool, dotPos int, bindings []goRouterGroupBinding) bool {
	if len(bindings) == 0 || dotPos <= 0 {
		return false
	}
	i := dotPos - 1
	for i >= 0 && (text[i] == ' ' || text[i] == '\t' || text[i] == '\r' || text[i] == '\n') {
		i--
	}
	if i < 0 || !isGoIdentPart(text[i]) {
		return false
	}
	end := i + 1
	for i >= 0 && (isGoIdentPart(text[i]) || text[i] == '.') {
		i--
	}
	recv := strings.TrimLeft(text[i+1:end], ".")
	if recv == "" {
		return false
	}
	for idx := len(bindings) - 1; idx >= 0; idx-- {
		b := bindings[idx]
		if b.name == recv && b.assignPos <= dotPos && dotPos <= b.scopeEnd {
			return true
		}
	}
	return false
}

func resolveGoReceiverPrefix(text string, inLiteral []bool, dotPos int, bindings []goRouterGroupBinding, depth int) (string, bool) {
	if depth > 16 || dotPos <= 0 {
		return "", false
	}
	i := dotPos - 1
	for i >= 0 && (text[i] == ' ' || text[i] == '\t' || text[i] == '\r' || text[i] == '\n') {
		i--
	}
	if i < 0 {
		return "", false
	}

	// Chained call: `<recv>.Group("/v1").GET(...)` or `<recv>.Group("/v1").Group("/v2")`.
	if text[i] == ')' {
		openParen := findMatchingOpenParen(text, inLiteral, i)
		if openParen <= 0 {
			return "", false
		}
		j := openParen - 1
		for j >= 0 && (text[j] == ' ' || text[j] == '\t' || text[j] == '\r' || text[j] == '\n') {
			j--
		}
		nameEnd := j + 1
		for j >= 0 && isGoIdentPart(text[j]) {
			j--
		}
		if text[j+1:nameEnd] != "Group" {
			return "", false
		}
		for j >= 0 && (text[j] == ' ' || text[j] == '\t' || text[j] == '\r' || text[j] == '\n') {
			j--
		}
		if j < 0 || text[j] != '.' {
			return "", false
		}
		parentPrefix, parentDyn := resolveGoReceiverPrefix(text, inLiteral, j, bindings, depth+1)
		if parentDyn {
			return "", true
		}
		argPrefix, argStatic := extractStaticGoStringArg(text, openParen+1)
		if !argStatic {
			return "", true
		}
		return joinRoutePrefix(parentPrefix, argPrefix), false
	}

	// Identifier or selector chain: `api.GET(...)` or `s.api.GET(...)`.
	if !isGoIdentPart(text[i]) {
		return "", false
	}
	end := i + 1
	for i >= 0 && (isGoIdentPart(text[i]) || text[i] == '.') {
		i--
	}
	recv := strings.TrimLeft(text[i+1:end], ".")
	if recv == "" || !isGoIdentStart(recv[0]) {
		return "", false
	}

	// Pick the most recent in-scope binding for recv preceding dotPos.
	for k := len(bindings) - 1; k >= 0; k-- {
		b := bindings[k]
		if b.name == recv && b.assignPos <= dotPos && dotPos <= b.scopeEnd {
			return b.prefix, b.dynamic
		}
	}
	return "", false
}

func extractStaticGoStringArg(text string, startPos int) (string, bool) {
	i := skipSpace(text, startPos)
	if i >= len(text) {
		return "", false
	}
	switch text[i] {
	case '"':
		j := i + 1
		for j < len(text) && text[j] != '\n' {
			if text[j] == '\\' && j+1 < len(text) {
				j += 2
				continue
			}
			if text[j] == '"' {
				if !isCompleteCallArg(text, j+1) {
					return "", false
				}
				return decodeGoRouteLiteralEscapes(text[i+1 : j]), true
			}
			j++
		}
	case '`':
		j := i + 1
		for j < len(text) {
			if text[j] == '`' {
				if !isCompleteCallArg(text, j+1) {
					return "", false
				}
				return text[i+1 : j], true
			}
			j++
		}
	}
	return "", false
}

func findGoReceiverStart(text string, inLiteral []bool, dotPos int) int {
	pos := dotPos
	for depth := 0; depth < 16 && pos > 0; depth++ {
		i := pos - 1
		for i >= 0 && (text[i] == ' ' || text[i] == '\t' || text[i] == '\r' || text[i] == '\n') {
			i--
		}
		if i < 0 {
			return 0
		}
		if text[i] == ')' {
			openParen := findMatchingOpenParen(text, inLiteral, i)
			if openParen < 0 {
				return pos
			}
			j := openParen - 1
			for j >= 0 && (text[j] == ' ' || text[j] == '\t' || text[j] == '\r' || text[j] == '\n') {
				j--
			}
			for j >= 0 && isGoIdentPart(text[j]) {
				j--
			}
			pos = j + 1
			for j >= 0 && (text[j] == ' ' || text[j] == '\t' || text[j] == '\r' || text[j] == '\n') {
				j--
			}
			if j >= 0 && text[j] == '.' {
				pos = j
				continue
			}
			return pos
		}
		if isGoIdentPart(text[i]) {
			for i >= 0 && (isGoIdentPart(text[i]) || text[i] == '.') {
				i--
			}
			return i + 1
		}
		return pos
	}
	return pos
}

func parseGoGroupAssignLHS(text string, inLiteral []bool, chainStart int) (string, bool, bool) {
	i := chainStart - 1
	for i >= 0 && (text[i] == ' ' || text[i] == '\t' || text[i] == '\r' || text[i] == '\n') {
		i--
	}
	if i < 0 || text[i] != '=' {
		return "", false, false
	}
	isDecl := false
	if i > 0 {
		prev := text[i-1]
		if prev == '=' || prev == '!' || prev == '<' || prev == '>' {
			return "", false, false
		}
		if prev == ':' {
			isDecl = true
			i--
		}
	}
	i--
	for i >= 0 && (text[i] == ' ' || text[i] == '\t') {
		i--
	}
	if i < 0 || !isGoIdentPart(text[i]) {
		return "", false, false
	}
	end := i + 1
	for i >= 0 && (isGoIdentPart(text[i]) || text[i] == '.') {
		i--
	}
	lhsStart := i + 1
	lhs := strings.TrimLeft(text[lhsStart:end], ".")
	if lhs == "" || !isGoIdentStart(lhs[0]) {
		return "", false, false
	}
	if lhsStart < len(inLiteral) && inLiteral[lhsStart] {
		return "", false, false
	}
	if !isDecl && isGoVarDeclBefore(text, lhsStart) {
		isDecl = true
	}
	return lhs, isDecl, true
}

func isGoVarDeclBefore(text string, identStart int) bool {
	i := identStart - 1
	for i >= 0 && (text[i] == ' ' || text[i] == '\t') {
		i--
	}
	if i < 2 || text[i-2:i+1] != "var" {
		return false
	}
	if i >= 3 && isGoIdentPart(text[i-3]) {
		return false
	}
	return true
}

func appendGoRouterGroupBinding(text string, inLiteral []bool, bindings *[]goRouterGroupBinding, b goRouterGroupBinding, stmtPos int, isDecl bool) {
	if !isDecl {
		outerScopeEnd := -1
		for i := len(*bindings) - 1; i >= 0; i-- {
			prev := (*bindings)[i]
			if prev.name == b.name && prev.assignPos <= b.assignPos && b.assignPos <= prev.scopeEnd {
				outerScopeEnd = prev.scopeEnd
				break
			}
		}
		if outerScopeEnd > b.scopeEnd {
			if isUnconditionalGoReassignment(text, inLiteral, stmtPos, outerScopeEnd) {
				b.scopeEnd = outerScopeEnd
			} else {
				localEnd := b.scopeEnd
				*bindings = append(*bindings, b)
				*bindings = append(*bindings, goRouterGroupBinding{
					name:      b.name,
					assignPos: localEnd,
					scopeEnd:  outerScopeEnd,
					dynamic:   true,
				})
				return
			}
		}
	}
	*bindings = append(*bindings, b)
}

func isUnconditionalGoReassignment(text string, inLiteral []bool, pos, outerScopeEnd int) bool {
	cur := pos
	for cur > 0 {
		openBrace, closeBrace := findEnclosingGoBlockBounds(text, inLiteral, cur)
		if openBrace < 0 || closeBrace >= outerScopeEnd {
			return true
		}
		i := openBrace - 1
		for i >= 0 && (text[i] == ' ' || text[i] == '\t') {
			i--
		}
		if i >= 0 && text[i] != '\n' && text[i] != '\r' && text[i] != '{' && text[i] != '}' && text[i] != ';' {
			return false
		}
		cur = openBrace
	}
	return true
}

func parseChiGroupCallback(text string, inLiteral []bool, openParen, closeParen int) (paramName string, bodyStart, bodyEnd int, ok bool) {
	return parseChiCallbackFromPos(text, inLiteral, openParen+1, closeParen)
}

func parseChiRouteCallback(text string, inLiteral []bool, openParen, closeParen int) (paramName string, bodyStart, bodyEnd int, ok bool) {
	// Find the top-level comma separating prefix from func(r chi.Router) { ... }.
	parenDepth, braceDepth, bracketDepth := 0, 0, 0
	commaPos := -1
	for i := openParen + 1; i < closeParen; i++ {
		if i < len(inLiteral) && inLiteral[i] {
			continue
		}
		switch text[i] {
		case '(':
			parenDepth++
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
		case '{':
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
		case '[':
			bracketDepth++
		case ']':
			if bracketDepth > 0 {
				bracketDepth--
			}
		case ',':
			if parenDepth == 0 && braceDepth == 0 && bracketDepth == 0 {
				commaPos = i
			}
		}
		if commaPos >= 0 {
			break
		}
	}
	if commaPos < 0 {
		return "", 0, 0, false
	}
	return parseChiCallbackFromPos(text, inLiteral, commaPos+1, closeParen)
}

func parseChiCallbackFromPos(text string, inLiteral []bool, startPos, closeParen int) (paramName string, bodyStart, bodyEnd int, ok bool) {
	i := skipSpace(text, startPos)
	if !strings.HasPrefix(text[i:], "func") {
		return "", 0, 0, false
	}
	i = skipSpace(text, i+4)
	if i >= closeParen || text[i] != '(' {
		return "", 0, 0, false
	}
	paramClose := findMatchingCloseParen(text, inLiteral, i)
	if paramClose < 0 || paramClose >= closeParen {
		return "", 0, 0, false
	}
	pStart := skipSpace(text, i+1)
	pEnd := pStart
	for pEnd < paramClose && isGoIdentPart(text[pEnd]) {
		pEnd++
	}
	if pEnd == pStart || !isGoIdentStart(text[pStart]) {
		return "", 0, 0, false
	}
	paramName = text[pStart:pEnd]
	bStart := skipSpace(text, paramClose+1)
	if bStart >= closeParen || text[bStart] != '{' {
		return "", 0, 0, false
	}
	bEnd := findMatchingCloseBrace(text, inLiteral, bStart)
	if bEnd < 0 || bEnd > closeParen {
		return "", 0, 0, false
	}
	return paramName, bStart, bEnd, true
}

func findMatchingCloseParen(text string, inLiteral []bool, openParen int) int {
	if openParen < 0 || openParen >= len(text) || text[openParen] != '(' {
		return -1
	}
	depth := 1
	for i := openParen + 1; i < len(text); i++ {
		if i < len(inLiteral) && inLiteral[i] {
			continue
		}
		if text[i] == '(' {
			depth++
		} else if text[i] == ')' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func findMatchingOpenParen(text string, inLiteral []bool, closeParen int) int {
	if closeParen < 0 || closeParen >= len(text) || text[closeParen] != ')' {
		return -1
	}
	depth := 1
	for i := closeParen - 1; i >= 0; i-- {
		if i < len(inLiteral) && inLiteral[i] {
			continue
		}
		if text[i] == ')' {
			depth++
		} else if text[i] == '(' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func findMatchingCloseBrace(text string, inLiteral []bool, openBrace int) int {
	if openBrace < 0 || openBrace >= len(text) || text[openBrace] != '{' {
		return -1
	}
	depth := 1
	for i := openBrace + 1; i < len(text); i++ {
		if i < len(inLiteral) && inLiteral[i] {
			continue
		}
		if text[i] == '{' {
			depth++
		} else if text[i] == '}' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func findEnclosingGoBlockBounds(text string, inLiteral []bool, pos int) (int, int) {
	depth := 0
	for i := pos - 1; i >= 0; i-- {
		if i < len(inLiteral) && inLiteral[i] {
			continue
		}
		if text[i] == '}' {
			depth++
		} else if text[i] == '{' {
			if depth == 0 {
				if end := findMatchingCloseBrace(text, inLiteral, i); end >= 0 {
					return i, end
				}
				return i, len(text)
			}
			depth--
		}
	}
	return -1, len(text)
}

func findEnclosingGoBlockEnd(text string, inLiteral []bool, pos int) int {
	_, end := findEnclosingGoBlockBounds(text, inLiteral, pos)
	return end
}

func findMatchingCloseBracket(text string, inLiteral []bool, openBracket int) int {
	if openBracket < 0 || openBracket >= len(text) || text[openBracket] != '[' {
		return -1
	}
	depth := 1
	for i := openBracket + 1; i < len(text); i++ {
		if i < len(inLiteral) && inLiteral[i] {
			continue
		}
		if text[i] == '[' {
			depth++
		} else if text[i] == ']' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// parseStaticJSStringLiteral returns the unquoted contents when s is a single
// static JS/TS string or non-interpolated template literal spanning all of s.
func parseStaticJSStringLiteral(s string) (string, bool) {
	if len(s) < 2 {
		return "", false
	}
	q := s[0]
	if q != '\'' && q != '"' && q != '`' {
		return "", false
	}
	end := skipJSString(s, 0)
	if end != len(s) || s[end-1] != q {
		return "", false
	}
	val := s[1 : end-1]
	if q == '`' && strings.Contains(val, "${") {
		return "", false
	}
	return decodeRouteLiteralEscapes(val), true
}

type expressRouterPrefix struct {
	prefix  string
	dynamic bool
}

func isDefaultExpressReceiver(name string) bool {
	switch name {
	case "app", "router", "server", "api":
		return true
	}
	if len(name) >= 2 && name[0] == 'v' {
		for i := 1; i < len(name); i++ {
			if name[i] < '0' || name[i] > '9' {
				return false
			}
		}
		return true
	}
	return false
}

// findExpressRouterPrefixes resolves same-file Express/JS/TS router mount
// prefixes from `parent.use('/prefix', ..., child)` calls, including transitive
// mounts (`parent.use('/api', child)` + `app.use('/v1', parent)`). Dynamic or
// ambiguous mounts (e.g. `app.use(dynPrefix, router)` or mounting the same
// router at two different prefixes) and mount cycles mark the router and its
// descendants dynamic so routes on them are omitted rather than emitted without
// their full prefix.
func findExpressRouterPrefixes(text string, inLiteral []bool) map[string]expressRouterPrefix {
	definedRouters := make(map[string]bool)
	for _, m := range expressRouterAssignRE.FindAllStringSubmatchIndex(text, -1) {
		varStart := m[2]
		if varStart < len(inLiteral) && inLiteral[varStart] {
			continue
		}
		definedRouters[text[m[2]:m[3]]] = true
	}

	rawUseMatches := expressUseRE.FindAllStringSubmatchIndex(text, -1)
	useMatches := make([][]int, 0, len(rawUseMatches))
	useReceivers := make(map[string]bool)
	for _, m := range rawUseMatches {
		if m[0] < len(inLiteral) && inLiteral[m[0]] {
			continue
		}
		useMatches = append(useMatches, m)
		useReceivers[text[m[2]:m[3]]] = true
	}

	routeReceivers := make(map[string]bool)
	for _, m := range expressRouteRecvRE.FindAllStringSubmatchIndex(text, -1) {
		if m[0] < len(inLiteral) && inLiteral[m[0]] {
			continue
		}
		routeReceivers[text[m[2]:m[3]]] = true
	}

	isRouterCandidate := func(ident string) bool {
		return definedRouters[ident] || useReceivers[ident] || routeReceivers[ident] || isDefaultExpressReceiver(ident)
	}

	type mountEdge struct {
		parent      string
		mountPrefix string
		dynamic     bool
	}
	mountsByTarget := make(map[string][]mountEdge)

	// Recognize Koa router constructors (`const r = new Router({ prefix: '/api' })`)
	// and `.prefix('/api')` calls so Koa route registrations inherit their prefix
	// (or are conservatively omitted if the prefix is dynamic).
	koaRouterCtorRE := regexp.MustCompile(`\b(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*(?:new\s+)?(?:[A-Za-z_$][A-Za-z0-9_$]*\.)?Router\s*\(`)
	for _, m := range koaRouterCtorRE.FindAllStringSubmatchIndex(text, -1) {
		varStart := m[2]
		if varStart < len(inLiteral) && inLiteral[varStart] {
			continue
		}
		name := text[m[2]:m[3]]
		definedRouters[name] = true
		if args, ok := scanBalancedCallArgs(text, m[1]); ok {
			segs := splitTopLevelComma(args)
			if len(segs) >= 1 {
				optArg := strings.TrimSpace(segs[0])
				if optArg != "" && optArg != "undefined" && optArg != "null" {
					if !isSingleBalancedJSObjectLiteral(optArg) {
						mountsByTarget[name] = append(mountsByTarget[name], mountEdge{dynamic: true})
					} else if pfx, hasPfx, dynPfx := parseJSObjectStringProp(optArg, "prefix"); dynPfx {
						mountsByTarget[name] = append(mountsByTarget[name], mountEdge{dynamic: true})
					} else if hasPfx && pfx != "" {
						mountsByTarget[name] = append(mountsByTarget[name], mountEdge{mountPrefix: pfx})
					}
				}
			}
		}
	}
	if strings.Contains(text, ".prefix(") {
		koaPrefixRE := regexp.MustCompile(`\b([A-Za-z_$][A-Za-z0-9_$]*)\.prefix\s*\(`)
		for _, m := range koaPrefixRE.FindAllStringSubmatchIndex(text, -1) {
			if m[0] < len(inLiteral) && inLiteral[m[0]] {
				continue
			}
			name := text[m[2]:m[3]]
			if !isRouterCandidate(name) {
				continue
			}
			if args, ok := scanBalancedCallArgs(text, m[1]); ok {
				segs := splitTopLevelComma(args)
				if len(segs) >= 1 {
					if lit, ok := parseStaticJSStringLiteral(strings.TrimSpace(segs[0])); ok {
						mountsByTarget[name] = append(mountsByTarget[name], mountEdge{mountPrefix: lit})
					} else {
						mountsByTarget[name] = append(mountsByTarget[name], mountEdge{dynamic: true})
					}
				}
			}
		}
	}

	for _, m := range useMatches {
		parentName := text[m[2]:m[3]]
		openParen := m[1] - 1
		closeParen := findMatchingCloseParen(text, inLiteral, openParen)
		if closeParen < 0 {
			continue
		}
		args := text[openParen+1 : closeParen]
		segs := splitTopLevelComma(args)
		if len(segs) == 0 {
			continue
		}
		first := strings.TrimSpace(segs[0])
		if len(segs) == 1 {
			var targets []string
			collectExpressMountTargets(first, isRouterCandidate, &targets, 0)
			for _, cand := range targets {
				mountsByTarget[cand] = append(mountsByTarget[cand], mountEdge{
					parent: parentName,
				})
			}
			continue
		}
		mountPrefix, staticPrefix := parseStaticJSStringLiteral(first)
		if !staticPrefix && jsIdentRE.MatchString(first) && !isRouterCandidate(first) {
			if resolvedPrefix, okStatic, okDyn := resolveExpressFirstArgBinding(text, inLiteral, first); okStatic {
				mountPrefix = resolvedPrefix
				staticPrefix = true
			} else if okDyn {
				for _, seg := range segs[1:] {
					var targets []string
					collectExpressMountTargets(seg, isRouterCandidate, &targets, 0)
					for _, cand := range targets {
						mountsByTarget[cand] = append(mountsByTarget[cand], mountEdge{
							parent:  parentName,
							dynamic: true,
						})
					}
				}
				continue
			}
		}
		if staticPrefix {
			for _, seg := range segs[1:] {
				var targets []string
				collectExpressMountTargets(seg, isRouterCandidate, &targets, 0)
				for _, cand := range targets {
					mountsByTarget[cand] = append(mountsByTarget[cand], mountEdge{
						parent:      parentName,
						mountPrefix: mountPrefix,
					})
				}
			}
			continue
		}
		var firstTargets []string
		collectExpressMountTargets(first, isRouterCandidate, &firstTargets, 0)
		if len(firstTargets) == 0 && isLikelyExpressDynamicPathArg(first) {
			for _, seg := range segs[1:] {
				var targets []string
				collectExpressMountTargets(seg, isRouterCandidate, &targets, 0)
				for _, cand := range targets {
					mountsByTarget[cand] = append(mountsByTarget[cand], mountEdge{
						parent:  parentName,
						dynamic: true,
					})
				}
			}
			continue
		}
		// Pathless middleware + router mount (e.g. `app.use(auth, router)` or
		// `app.use(cors(), [routerA, routerB])`): mounts each router candidate at `/`.
		for _, seg := range segs {
			var targets []string
			collectExpressMountTargets(seg, isRouterCandidate, &targets, 0)
			for _, cand := range targets {
				mountsByTarget[cand] = append(mountsByTarget[cand], mountEdge{
					parent: parentName,
				})
			}
		}
	}

	if len(definedRouters) == 0 && len(mountsByTarget) == 0 {
		return nil
	}

	// Propagate Express router identifier aliases (e.g. `const api = router;`
	// or `api = router;`) so mounted prefixes carry through to alias receivers.
	// Any multi-binding or parameter shadowing on the alias is caught by the
	// ambiguity checks immediately below.
	jsRouterAliasRE := regexp.MustCompile(`(?m)(?:\b(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*(?:[;\r\n,}]|//|/\*|$)|(?:^|[^.\w$])([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*(?:[;\r\n,}]|//|/\*|$))`)
	type routerAliasPair struct{ lhs, rhs string }
	var aliasPairs []routerAliasPair
	for _, am := range jsRouterAliasRE.FindAllStringSubmatchIndex(text, -1) {
		lhsStart, lhsEnd, rhsStart, rhsEnd := -1, -1, -1, -1
		if len(am) >= 6 && am[2] >= 0 {
			lhsStart, lhsEnd, rhsStart, rhsEnd = am[2], am[3], am[4], am[5]
		} else if len(am) >= 10 && am[6] >= 0 {
			lhsStart, lhsEnd, rhsStart, rhsEnd = am[6], am[7], am[8], am[9]
		}
		if lhsStart < 0 || (lhsStart < len(inLiteral) && inLiteral[lhsStart]) {
			continue
		}
		lhs, rhs := text[lhsStart:lhsEnd], text[rhsStart:rhsEnd]
		if lhs != rhs {
			aliasPairs = append(aliasPairs, routerAliasPair{lhs: lhs, rhs: rhs})
		}
	}
	for changed := true; changed; {
		changed = false
		for _, ap := range aliasPairs {
			// If an alias (e.g. `const api = router`) is itself mounted via `app.use('/v1', api)`,
			// propagate those mount edges back to the underlying router when unambiguous.
			if definedRouters[ap.rhs] && len(mountsByTarget[ap.lhs]) > 0 {
				for _, e := range mountsByTarget[ap.lhs] {
					if e.parent == ap.rhs {
						continue
					}
					alreadyBack := false
					for _, re := range mountsByTarget[ap.rhs] {
						if re == e {
							alreadyBack = true
							break
						}
					}
					if !alreadyBack {
						mountsByTarget[ap.rhs] = append(mountsByTarget[ap.rhs], e)
						changed = true
					}
				}
			}
			if !definedRouters[ap.rhs] && len(mountsByTarget[ap.rhs]) == 0 {
				continue
			}
			already := false
			for _, e := range mountsByTarget[ap.lhs] {
				if e.parent == ap.rhs && e.mountPrefix == "" && !e.dynamic {
					already = true
					break
				}
			}
			if !already {
				mountsByTarget[ap.lhs] = append(mountsByTarget[ap.lhs], mountEdge{parent: ap.rhs})
				definedRouters[ap.lhs] = true
				changed = true
			}
		}
	}

	// Guard against shadowed router variable names across lexical scopes (e.g.
	// module-level `const app = express()` alongside helper-local
	// `const app = Router(); server.use('/admin', app)`). If a mounted receiver
	// identifier has multiple declarations/assignments in the file, mark its
	// mount prefix ambiguous/dynamic so it cannot leak onto unrelated bindings.
	if len(mountsByTarget) > 0 {
		jsBindingRE := regexp.MustCompile(`(?m)(?:\b(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\b|(?:^|[^.\w$])([A-Za-z_$][A-Za-z0-9_$]*)\s*=[^=>])`)
		bindingPos := make(map[string]map[int]struct{})
		for _, bm := range jsBindingRE.FindAllStringSubmatchIndex(text, -1) {
			nameStart, nameEnd := -1, -1
			if len(bm) >= 4 && bm[2] >= 0 {
				nameStart, nameEnd = bm[2], bm[3]
			} else if len(bm) >= 6 && bm[4] >= 0 {
				nameStart, nameEnd = bm[4], bm[5]
			}
			if nameStart < 0 || (nameStart < len(inLiteral) && inLiteral[nameStart]) {
				continue
			}
			name := text[nameStart:nameEnd]
			if _, mounted := mountsByTarget[name]; !mounted {
				continue
			}
			if bindingPos[name] == nil {
				bindingPos[name] = make(map[int]struct{})
			}
			bindingPos[name][nameStart] = struct{}{}
		}
		// Also capture object/array destructuring declarations (e.g. `let { router } = other`,
		// `const [router] = arr`, `let { r: router } = other`).
		jsDestructRE := regexp.MustCompile(`(?m)\b(?:const|let|var)\s*(\{[^}]*\}|\[[^\]]*\])\s*=`)
		jsIdentTokRE := regexp.MustCompile(`[A-Za-z_$][A-Za-z0-9_$]*`)
		for _, dm := range jsDestructRE.FindAllStringSubmatchIndex(text, -1) {
			if len(dm) < 4 || (dm[0] < len(inLiteral) && inLiteral[dm[0]]) {
				continue
			}
			patStart := dm[2]
			patBody := text[dm[2]:dm[3]]
			for _, im := range jsIdentTokRE.FindAllStringIndex(patBody, -1) {
				tokStart := patStart + im[0]
				if tokStart < len(inLiteral) && inLiteral[tokStart] {
					continue
				}
				name := patBody[im[0]:im[1]]
				if _, mounted := mountsByTarget[name]; !mounted {
					continue
				}
				if bindingPos[name] == nil {
					bindingPos[name] = make(map[int]struct{})
				}
				bindingPos[name][tokStart] = struct{}{}
			}
		}
		for name, positions := range bindingPos {
			if len(positions) > 1 {
				mountsByTarget[name] = []mountEdge{{dynamic: true}}
			}
		}
		// Also mark any mounted router name shadowed by a JS/TS function or arrow
		// parameter (e.g. `function install(router) { router.get('/users', h); }`)
		// as ambiguous/dynamic so outer mount prefixes cannot leak into helpers.
		jsParamRE := regexp.MustCompile(`(?m)(?:\bfunction(?:\s+[A-Za-z_$][A-Za-z0-9_$]*)?\s*\(([^)]*)\)|\(([^)]*)\)\s*=>|\b([A-Za-z_$][A-Za-z0-9_$]*)\s*=>)`)
		for _, pm := range jsParamRE.FindAllStringSubmatchIndex(text, -1) {
			if pm[0] < len(inLiteral) && inLiteral[pm[0]] {
				continue
			}
			params := ""
			if len(pm) >= 4 && pm[2] >= 0 {
				params = text[pm[2]:pm[3]]
			} else if len(pm) >= 6 && pm[4] >= 0 {
				params = text[pm[4]:pm[5]]
			} else if len(pm) >= 8 && pm[6] >= 0 {
				params = text[pm[6]:pm[7]]
			}
			for _, seg := range splitTopLevelComma(params) {
				p := strings.TrimSpace(seg)
				if eq := strings.IndexByte(p, '='); eq >= 0 {
					p = strings.TrimSpace(p[:eq])
				}
				if colon := strings.IndexByte(p, ':'); colon >= 0 {
					p = strings.TrimSpace(p[:colon])
				}
				p = strings.TrimPrefix(p, "...")
				p = strings.TrimSpace(p)
				if _, mounted := mountsByTarget[p]; mounted {
					mountsByTarget[p] = []mountEdge{{dynamic: true}}
				}
			}
		}
	}

	resolved := make(map[string]expressRouterPrefix)
	visiting := make(map[string]bool)

	var resolve func(name string) expressRouterPrefix
	resolve = func(name string) expressRouterPrefix {
		if res, ok := resolved[name]; ok {
			return res
		}
		if visiting[name] {
			return expressRouterPrefix{dynamic: true}
		}
		visiting[name] = true
		defer delete(visiting, name)

		edges := mountsByTarget[name]
		if len(edges) == 0 {
			res := expressRouterPrefix{}
			resolved[name] = res
			return res
		}

		var combined expressRouterPrefix
		for i, e := range edges {
			parentRes := resolve(e.parent)
			isDyn := parentRes.dynamic || e.dynamic
			effective := ""
			if !isDyn {
				effective = joinRoutePrefix(parentRes.prefix, e.mountPrefix)
			}
			if i == 0 {
				combined = expressRouterPrefix{prefix: effective, dynamic: isDyn}
			} else if combined.dynamic || isDyn || combined.prefix != effective {
				combined = expressRouterPrefix{dynamic: true}
			}
		}
		resolved[name] = combined
		return combined
	}

	for name := range definedRouters {
		resolve(name)
	}
	for name := range mountsByTarget {
		resolve(name)
	}
	if len(resolved) == 0 {
		return nil
	}
	return resolved
}

var (
	ginCatchAllRE     = regexp.MustCompile(`^(.*)/\*([A-Za-z_][A-Za-z0-9_]*)?$`)
	pyPathCatchAllRE  = regexp.MustCompile(`^(.*)/(?:<path:([A-Za-z_][A-Za-z0-9_]*)>|\{([A-Za-z_][A-Za-z0-9_]*):path\})$`)
	pyAngleCatchAllRE = regexp.MustCompile(`^(.*)/<path:([A-Za-z_][A-Za-z0-9_]*)>$`)
	pyBraceCatchAllRE = regexp.MustCompile(`^(.*)/\{([A-Za-z_][A-Za-z0-9_]*):path\}$`)
	fastifyRegisterRE = regexp.MustCompile(`\.register\s*\(`)
	goNewReqWithCtxRE = regexp.MustCompile(`\bhttp\.NewRequestWithContext\s*\(`)
)

func parseGoHTTPMethodArg(arg string) string {
	s := strings.TrimSpace(arg)
	if s == "" {
		return ""
	}
	if val, ok := parseStaticGoStringLiteral(s); ok {
		switch val {
		case "GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS":
			return val
		}
		return ""
	}
	if strings.HasPrefix(s, "http.Method") {
		rest := strings.TrimPrefix(s, "http.Method")
		switch rest {
		case "Get", "Post", "Put", "Delete", "Patch", "Head", "Options":
			return strings.ToUpper(rest)
		}
	}
	return ""
}

func parseStaticGoStringLiteral(expr string) (string, bool) {
	s := strings.TrimSpace(expr)
	if len(s) < 2 {
		return "", false
	}
	switch s[0] {
	case '"':
		i := 1
		for i < len(s) {
			if s[i] == '\\' && i+1 < len(s) {
				i += 2
				continue
			}
			if s[i] == '"' {
				if i != len(s)-1 {
					return "", false
				}
				return decodeGoRouteLiteralEscapes(s[1:i]), true
			}
			i++
		}
	case '`':
		if idx := strings.IndexByte(s[1:], '`'); idx >= 0 && idx+1 == len(s)-1 {
			return s[1 : len(s)-1], true
		}
	}
	return "", false
}

type fastifyRegisterScope struct {
	start      int
	end        int
	parentRecv string
	paramName  string
	prefix     string
	dynamic    bool
}

// findFastifyRegisterScopes locates inline `fastify.register(async (f) => { ... }, { prefix: '/v1' })`
// and `fastify.register(async function (f) { ... }, { prefix: '/v1' })` plugin
// callback bodies and extracts their static or dynamic `prefix` option.
func findFastifyRegisterScopes(text string, inLiteral []bool) []fastifyRegisterScope {
	locs := fastifyRegisterRE.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return nil
	}
	type namedPluginReg struct {
		callPos    int
		parentRecv string
		prefix     string
		dynamic    bool
	}
	namedPluginRegs := make(map[string][]namedPluginReg)
	var scopes []fastifyRegisterScope
	for _, loc := range locs {
		if loc[0] < len(inLiteral) && inLiteral[loc[0]] {
			continue
		}
		openParen := loc[1] - 1
		closeParen := findMatchingCloseParen(text, inLiteral, openParen)
		if closeParen < 0 {
			continue
		}
		args := text[openParen+1 : closeParen]
		segs := splitTopLevelComma(args)
		if len(segs) < 1 {
			continue
		}
		prefix := ""
		dynamic := false
		if len(segs) >= 2 {
			optsExpr := strings.TrimSpace(segs[1])
			prefix, dynamic = extractFastifyRegisterPrefix(optsExpr)
		}
		// Locate the first top-level `{` of the inline plugin callback body inside segs[0].
		arg0Start := openParen + 1
		arg0End := arg0Start + len(segs[0])
		bodyStart := -1
		parenDepth := 0
		bracketDepth := 0
		for i := arg0Start; i < arg0End; i++ {
			if i < len(inLiteral) && inLiteral[i] {
				continue
			}
			switch text[i] {
			case '(':
				parenDepth++
			case ')':
				if parenDepth > 0 {
					parenDepth--
				}
			case '[':
				bracketDepth++
			case ']':
				if bracketDepth > 0 {
					bracketDepth--
				}
			case '{':
				if parenDepth == 0 && bracketDepth == 0 {
					bodyStart = i
				}
			}
			if bodyStart >= 0 {
				break
			}
		}
		if bodyStart < 0 {
			if arg0 := strings.TrimSpace(text[arg0Start:arg0End]); jsIdentRE.MatchString(arg0) {
				namedPluginRegs[arg0] = append(namedPluginRegs[arg0], namedPluginReg{
					callPos:    loc[0],
					parentRecv: extractIdentBeforeDot(text, loc[0]),
					prefix:     prefix,
					dynamic:    dynamic,
				})
			}
			continue
		}
		bodyEnd := findMatchingCloseBrace(text, inLiteral, bodyStart)
		if bodyEnd < 0 || bodyEnd > arg0End {
			continue
		}
		parentRecv := extractIdentBeforeDot(text, loc[0])
		paramName := extractFirstCallbackParam(text[arg0Start:bodyStart])
		scopes = append(scopes, fastifyRegisterScope{
			start:      bodyStart,
			end:        bodyEnd,
			parentRecv: parentRecv,
			paramName:  paramName,
			prefix:     prefix,
			dynamic:    dynamic,
		})
	}
	type namedPluginBody struct {
		pluginName string
		start      int
		end        int
		paramName  string
	}
	var namedBodies []namedPluginBody
	namedPluginNames := make([]string, 0, len(namedPluginRegs))
	for pluginName := range namedPluginRegs {
		namedPluginNames = append(namedPluginNames, pluginName)
	}
	sort.Strings(namedPluginNames)
	for _, pluginName := range namedPluginNames {
		quoted := regexp.QuoteMeta(pluginName)
		fnRE := regexp.MustCompile(`(?m)(?:\b(?:async\s+)?function\s+` + quoted + `\s*\(([^)]*)\)[^{;\n]*\{|\b(?:const|let|var)\s+` + quoted + `\s*=\s*(?:async\s*)?(?:function\s*)?\(([^)]*)\)\s*(?:=>)?\s*\{|\b(?:const|let|var)\s+` + quoted + `\s*=\s*(?:async\s+)?([A-Za-z_$][A-Za-z0-9_$]*)\s*=>\s*\{)`)
		for _, fm := range fnRE.FindAllStringSubmatchIndex(text, -1) {
			if fm[0] < len(inLiteral) && inLiteral[fm[0]] {
				continue
			}
			bodyStart := fm[1] - 1
			bodyEnd := findMatchingCloseBrace(text, inLiteral, bodyStart)
			if bodyEnd < 0 {
				continue
			}
			params := ""
			if len(fm) >= 4 && fm[2] >= 0 {
				params = text[fm[2]:fm[3]]
			} else if len(fm) >= 6 && fm[4] >= 0 {
				params = text[fm[4]:fm[5]]
			} else if len(fm) >= 8 && fm[6] >= 0 {
				params = text[fm[6]:fm[7]]
			}
			paramName := extractFirstCallbackParam("(" + params + ")")
			if paramName == "" {
				continue
			}
			namedBodies = append(namedBodies, namedPluginBody{
				pluginName: pluginName,
				start:      bodyStart,
				end:        bodyEnd,
				paramName:  paramName,
			})
		}
	}

	type resolvedNamed struct {
		prefix   string
		rootRecv string
		dynamic  bool
	}
	resolvedNamedMap := make(map[string]resolvedNamed, len(namedPluginNames))
	visitingNamed := make(map[string]bool)

	var resolveNamed func(pluginName string) resolvedNamed
	resolveNamed = func(pluginName string) resolvedNamed {
		if res, ok := resolvedNamedMap[pluginName]; ok {
			return res
		}
		if visitingNamed[pluginName] {
			return resolvedNamed{dynamic: true}
		}
		visitingNamed[pluginName] = true
		defer delete(visitingNamed, pluginName)

		regs := namedPluginRegs[pluginName]
		if len(regs) == 0 {
			res := resolvedNamed{}
			resolvedNamedMap[pluginName] = res
			return res
		}
		effectiveReg := func(r namedPluginReg) (string, string, bool) {
			effPrefix := r.prefix
			effDyn := r.dynamic
			// Walk outward from (r.callPos, r.parentRecv) across arbitrary mixed
			// inline scopes and named plugin bodies so chains like
			// `named parent -> inline middle -> named child` compose all prefixes.
			var ancestorPrefixes []string
			curPos := r.callPos
			curRecv := r.parentRecv
			depthExceeded := false
			for depth := 0; curRecv != ""; depth++ {
				if depth >= 16 {
					depthExceeded = true
					break
				}
				bestStart := -1
				bestInline := -1
				bestNamed := -1
				for idx, sc := range scopes {
					if curPos >= sc.start && curPos <= sc.end && sc.paramName == curRecv && sc.start > bestStart {
						bestStart = sc.start
						bestInline = idx
						bestNamed = -1
					}
				}
				for idx, nb := range namedBodies {
					if curPos >= nb.start && curPos <= nb.end && nb.paramName == curRecv && nb.start > bestStart {
						bestStart = nb.start
						bestNamed = idx
						bestInline = -1
					}
				}
				if bestInline >= 0 {
					sc := scopes[bestInline]
					if sc.dynamic {
						effDyn = true
						effPrefix = ""
						break
					}
					if sc.prefix != "" {
						ancestorPrefixes = append(ancestorPrefixes, sc.prefix)
					}
					curRecv = sc.parentRecv
					curPos = sc.start - 1
					continue
				}
				if bestNamed >= 0 {
					pr := resolveNamed(namedBodies[bestNamed].pluginName)
					if pr.dynamic {
						effDyn = true
						effPrefix = ""
					} else if pr.prefix != "" {
						ancestorPrefixes = append(ancestorPrefixes, pr.prefix)
					}
					if pr.rootRecv != "" {
						curRecv = pr.rootRecv
					}
					break
				}
				break
			}
			if depthExceeded {
				effDyn = true
				effPrefix = ""
			}
			if !effDyn && len(ancestorPrefixes) > 0 {
				composed := ""
				for i := len(ancestorPrefixes) - 1; i >= 0; i-- {
					composed = joinRoutePrefix(composed, ancestorPrefixes[i])
				}
				effPrefix = joinRoutePrefix(composed, effPrefix)
			}
			return effPrefix, curRecv, effDyn
		}
		mergedPrefix, mergedRoot, mergedDynamic := effectiveReg(regs[0])
		for _, r := range regs[1:] {
			ep, er, ed := effectiveReg(r)
			if er != mergedRoot {
				mergedRoot = ""
			}
			if mergedDynamic || ed || ep != mergedPrefix {
				mergedDynamic = true
				mergedPrefix = ""
				break
			}
		}
		res := resolvedNamed{prefix: mergedPrefix, rootRecv: mergedRoot, dynamic: mergedDynamic}
		resolvedNamedMap[pluginName] = res
		return res
	}

	for _, nb := range namedBodies {
		res := resolveNamed(nb.pluginName)
		scopes = append(scopes, fastifyRegisterScope{
			start:      nb.start,
			end:        nb.end,
			parentRecv: res.rootRecv,
			paramName:  nb.paramName,
			prefix:     res.prefix,
			dynamic:    res.dynamic,
		})
	}
	return scopes
}

func extractIdentBeforeDot(text string, dotPos int) string {
	i := dotPos - 1
	for i >= 0 && (text[i] == ' ' || text[i] == '\t' || text[i] == '\r' || text[i] == '\n') {
		i--
	}
	end := i + 1
	for i >= 0 && isIdentPart(text[i]) {
		i--
	}
	start := i + 1
	if start >= end || !isIdentStart(text[start]) {
		return ""
	}
	return text[start:end]
}

func extractFirstCallbackParam(header string) string {
	s := strings.TrimSpace(header)
	if idx := strings.IndexByte(s, '('); idx >= 0 {
		rest := strings.TrimSpace(s[idx+1:])
		end := 0
		for end < len(rest) && isIdentPart(rest[end]) {
			end++
		}
		if end > 0 && isIdentStart(rest[0]) {
			return rest[:end]
		}
		return ""
	}
	// Single unparenthesized arrow parameter: `async app =>` or `app =>`.
	s = strings.TrimPrefix(s, "async")
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) && isIdentPart(s[end]) {
		end++
	}
	if end > 0 && isIdentStart(s[0]) {
		return s[:end]
	}
	return ""
}

func extractFastifyRegisterPrefix(optsExpr string) (string, bool) {
	optsExpr = strings.TrimSpace(optsExpr)
	if optsExpr == "" {
		return "", false
	}
	if !isSingleBalancedJSObjectLiteral(optsExpr) {
		// Dynamic or compound options expression (e.g. `opts`, `{} && { prefix: '/v1' }`).
		return "", true
	}
	inner := strings.TrimSpace(optsExpr[1 : len(optsExpr)-1])
	if inner == "" {
		return "", false
	}
	prefix := ""
	hasPrefix := false
	dynamic := false
	for _, seg := range splitTopLevelComma(inner) {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if strings.HasPrefix(seg, "...") {
			dynamic = true
			hasPrefix = false
			prefix = ""
			continue
		}
		if isJSAccessorForKey(seg, "prefix") {
			dynamic = true
			hasPrefix = false
			prefix = ""
			continue
		}
		colon := strings.IndexByte(seg, ':')
		if colon < 0 {
			if seg == "prefix" {
				dynamic = true
				hasPrefix = false
				prefix = ""
			}
			continue
		}
		key := strings.TrimSpace(seg[:colon])
		if strings.HasPrefix(key, "[") && strings.HasSuffix(key, "]") {
			innerKey := strings.TrimSpace(key[1 : len(key)-1])
			if staticKey, ok := parseStaticJSStringLiteral(innerKey); ok {
				if staticKey == "prefix" {
					valExpr := strings.TrimSpace(seg[colon+1:])
					if val, ok := parseStaticJSStringLiteral(valExpr); ok {
						prefix = strings.TrimSpace(val)
						hasPrefix = true
						dynamic = false
					} else {
						dynamic = true
						hasPrefix = false
						prefix = ""
					}
				}
			} else {
				dynamic = true
				hasPrefix = false
				prefix = ""
			}
			continue
		}
		if jsObjectKeyMatches(key, "prefix") {
			valExpr := strings.TrimSpace(seg[colon+1:])
			if val, ok := parseStaticJSStringLiteral(valExpr); ok {
				prefix = strings.TrimSpace(val)
				hasPrefix = true
				dynamic = false
			} else {
				dynamic = true
				hasPrefix = false
				prefix = ""
			}
		} else if jsObjectKeyMatches(key, "__proto__") && !hasPrefix {
			dynamic = true
		}
	}
	if dynamic {
		return "", true
	}
	if hasPrefix {
		return prefix, false
	}
	return "", false
}

func isSingleBalancedJSObjectLiteral(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return false
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' || c == '"' || c == '`' {
			end := skipJSString(s, i)
			if end <= i {
				return false
			}
			i = end - 1
			continue
		}
		switch c {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 && i != len(s)-1 {
				return false
			}
		}
	}
	return depth == 0
}

// decodeRouteLiteralEscapes decodes common JS/TS/Python string-literal escape
// sequences (\/, \\, \', \", \`, \xHH as Unicode codepoint, \uHHHH with UTF-16
// surrogate pairs, \u{H...}, \UHHHHHHHH) so escaped route spellings match
// unescaped runtime routes.
func decodeRouteLiteralEscapes(raw string) string {
	return decodeRouteLiteralEscapesMode(raw, false, false)
}

func decodeJSRouteLiteralEscapes(raw string) string {
	return decodeRouteLiteralEscapesMode(raw, false, true)
}

// decodeGoRouteLiteralEscapes decodes Go interpreted string-literal escapes,
// preserving \xHH as raw bytes rather than UTF-8-encoded codepoints.
func decodeGoRouteLiteralEscapes(raw string) string {
	return decodeRouteLiteralEscapesMode(raw, true, false)
}

func decodeRouteLiteralEscapesMode(raw string, hexAsRawByte bool, jsIdentityEscapes bool) string {
	if !strings.ContainsRune(raw, '\\') {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	n := len(raw)
	parseHex := func(s string) (rune, bool) {
		if len(s) == 0 {
			return 0, false
		}
		var v rune
		for i := 0; i < len(s); i++ {
			c := s[i]
			var d rune
			switch {
			case c >= '0' && c <= '9':
				d = rune(c - '0')
			case c >= 'a' && c <= 'f':
				d = rune(c-'a') + 10
			case c >= 'A' && c <= 'F':
				d = rune(c-'A') + 10
			default:
				return 0, false
			}
			v = v*16 + d
		}
		if v > 0x10FFFF {
			return 0, false
		}
		return v, true
	}
	for i := 0; i < n; {
		if raw[i] != '\\' || i+1 >= n {
			b.WriteByte(raw[i])
			i++
			continue
		}
		next := raw[i+1]
		switch next {
		case '/', '\\', '\'', '"', '`':
			b.WriteByte(next)
			i += 2
		case 't':
			b.WriteByte('\t')
			i += 2
		case 'n':
			b.WriteByte('\n')
			i += 2
		case 'r':
			b.WriteByte('\r')
			i += 2
		case 'b':
			b.WriteByte('\b')
			i += 2
		case 'f':
			b.WriteByte('\f')
			i += 2
		case 'v':
			b.WriteByte('\v')
			i += 2
		case '\n':
			// Source-level line continuation (`\<LF>`).
			i += 2
		case '\r':
			// Source-level line continuation (`\<CRLF>` or `\<CR>`).
			if i+2 < n && raw[i+2] == '\n' {
				i += 3
			} else {
				i += 2
			}
		case '$':
			if !hexAsRawByte {
				b.WriteByte('$')
				i += 2
			} else {
				b.WriteByte('\\')
				b.WriteByte(next)
				i += 2
			}
		case 'x':
			if i+4 <= n {
				if r, ok := parseHex(raw[i+2 : i+4]); ok {
					if hexAsRawByte {
						b.WriteByte(byte(r))
					} else {
						b.WriteRune(r)
					}
					i += 4
					continue
				}
			}
			b.WriteByte(raw[i])
			i++
		case 'u':
			if i+3 < n && raw[i+2] == '{' {
				if end := strings.IndexByte(raw[i+3:], '}'); end > 0 && end <= 8 {
					if r, ok := parseHex(raw[i+3 : i+3+end]); ok {
						b.WriteRune(r)
						i += 4 + end
						continue
					}
				}
			} else if i+6 <= n {
				if r, ok := parseHex(raw[i+2 : i+6]); ok {
					if utf16.IsSurrogate(r) && i+12 <= n && raw[i+6] == '\\' && raw[i+7] == 'u' {
						if r2, ok2 := parseHex(raw[i+8 : i+12]); ok2 {
							if combined := utf16.DecodeRune(r, r2); combined != '\uFFFD' {
								b.WriteRune(combined)
								i += 12
								continue
							}
						}
					}
					b.WriteRune(r)
					i += 6
					continue
				}
			}
			b.WriteByte(raw[i])
			i++
		case 'U':
			if i+10 <= n {
				if r, ok := parseHex(raw[i+2 : i+10]); ok {
					b.WriteRune(r)
					i += 10
					continue
				}
			}
			b.WriteByte(raw[i])
			i++
		default:
			if hexAsRawByte && next >= '0' && next <= '7' && i+4 <= n &&
				raw[i+2] >= '0' && raw[i+2] <= '7' && raw[i+3] >= '0' && raw[i+3] <= '7' {
				v := int(raw[i+1]-'0')*64 + int(raw[i+2]-'0')*8 + int(raw[i+3]-'0')
				if v <= 255 {
					b.WriteByte(byte(v))
					i += 4
					continue
				}
			}
			if jsIdentityEscapes {
				// ECMAScript NonEscapeCharacter identity escape (`\-` -> `-`, `\a` -> `a`).
				b.WriteByte(next)
				i += 2
				continue
			}
			b.WriteByte(raw[i])
			i++
		}
	}
	return b.String()
}

func jsObjectKeyMatches(key, target string) bool {
	if key == target {
		return true
	}
	if len(key) >= 2 && key[0] == '[' && key[len(key)-1] == ']' {
		if lit, ok := parseStaticJSStringLiteral(strings.TrimSpace(key[1 : len(key)-1])); ok {
			return lit == target
		}
		return false
	}
	if len(key) >= 2 && ((key[0] == '\'' && key[len(key)-1] == '\'') || (key[0] == '"' && key[len(key)-1] == '"')) {
		return decodeRouteLiteralEscapes(key[1:len(key)-1]) == target
	}
	return false
}

func isJSAccessorForKey(seg, targetKey string) bool {
	s := strings.TrimSpace(seg)
	var rest string
	switch {
	case strings.HasPrefix(s, "get") && len(s) > 3 && (s[3] == ' ' || s[3] == '\t' || s[3] == '\n'):
		rest = strings.TrimSpace(s[3:])
	case strings.HasPrefix(s, "set") && len(s) > 3 && (s[3] == ' ' || s[3] == '\t' || s[3] == '\n'):
		rest = strings.TrimSpace(s[3:])
	case strings.HasPrefix(s, "async") && len(s) > 5 && (s[5] == ' ' || s[5] == '\t' || s[5] == '\n'):
		rest = strings.TrimSpace(s[5:])
	default:
		return false
	}
	if rest == "" {
		return false
	}
	if rest[0] == '[' {
		closeIdx := strings.IndexByte(rest, ']')
		if closeIdx < 0 {
			return true
		}
		inner := strings.TrimSpace(rest[1:closeIdx])
		key, ok := parseStaticJSStringLiteral(inner)
		return !ok || key == targetKey
	}
	if rest[0] == '\'' || rest[0] == '"' {
		q := rest[0]
		end := skipJSString(rest, 0)
		return end >= 2 && rest[end-1] == q && decodeRouteLiteralEscapes(rest[1:end-1]) == targetKey
	}
	end := 0
	for end < len(rest) && isIdentPart(rest[end]) {
		end++
	}
	return end > 0 && rest[:end] == targetKey
}

// enclosingFastifyPrefixForReceiver resolves the Fastify plugin prefix chain
// bound to route receiver `recv` at `offset`. It starts at the innermost
// enclosing `.register(...)` scope whose callback parameter is `recv` and walks
// outward along each scope's `parentRecv` binding, so a route registered on a
// captured parent instance (e.g. `fastify.register(async child => { fastify.get('/root', h) }, { prefix: '/v1' })`)
// does not erroneously inherit the child plugin's prefix.
func enclosingFastifyPrefixForReceiver(scopes []fastifyRegisterScope, offset int, recv string) (prefix string, rootRecv string, matched bool, dynamic bool) {
	if recv == "" {
		return "", "", false, false
	}
	// Collect enclosing scopes in outer-to-inner order (by start offset, tie-break wider end first).
	var enclosing []fastifyRegisterScope
	for _, sc := range scopes {
		if offset >= sc.start && offset <= sc.end {
			enclosing = append(enclosing, sc)
		}
	}
	if len(enclosing) == 0 {
		return "", "", false, false
	}
	sort.Slice(enclosing, func(i, j int) bool {
		if enclosing[i].start != enclosing[j].start {
			return enclosing[i].start < enclosing[j].start
		}
		return enclosing[i].end > enclosing[j].end
	})

	// Walk inward-to-outward following the receiver's binding chain.
	curRecv := recv
	var chain []fastifyRegisterScope
	for i := len(enclosing) - 1; i >= 0; i-- {
		sc := enclosing[i]
		if sc.paramName == curRecv {
			chain = append(chain, sc)
			if sc.parentRecv == "" {
				break
			}
			curRecv = sc.parentRecv
		}
	}
	if len(chain) == 0 {
		return "", "", false, false
	}
	// Compose prefixes outer-to-inner.
	for i := len(chain) - 1; i >= 0; i-- {
		if chain[i].dynamic {
			return "", curRecv, true, true
		}
		if chain[i].prefix != "" {
			prefix = joinRoutePrefix(prefix, chain[i].prefix)
		}
	}
	return prefix, curRecv, true, false
}

func isPythonFStringPrefix(text string, openQuotePos int) bool {
	if openQuotePos <= 0 {
		return false
	}
	isWord := func(c byte) bool {
		return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
	}
	c1 := text[openQuotePos-1]
	if c1 == 'f' || c1 == 'F' {
		if openQuotePos == 1 {
			return true
		}
		c2 := text[openQuotePos-2]
		if c2 == 'r' || c2 == 'R' {
			return openQuotePos == 2 || !isWord(text[openQuotePos-3])
		}
		return !isWord(c2)
	}
	if (c1 == 'r' || c1 == 'R') && openQuotePos >= 2 {
		c2 := text[openQuotePos-2]
		if c2 == 'f' || c2 == 'F' {
			return openQuotePos == 2 || !isWord(text[openQuotePos-3])
		}
	}
	return false
}

// resolveExpressFirstArgBinding resolves a same-file `const/let/var <ident> = <rhs>`
// binding for the first argument of `app.use(ident, router)`. A unique static
// string literal without subsequent writes resolves as a static mount prefix;
// a function/arrow/middleware binding without writes resolves as pathless
// middleware; any mutable/reassigned or non-middleware expression is treated
// as a dynamic mount path.
func resolveExpressFirstArgBinding(text string, inLiteral []bool, ident string) (prefix string, isStaticPrefix bool, isDynamicPath bool) {
	quotedIdent := regexp.QuoteMeta(ident)
	declRE := regexp.MustCompile(`(?m)\b(?:const|let|var)\s+(` + quotedIdent + `)\b(?:\s*=\s*([^\n;]+))?`)
	locs := declRE.FindAllStringSubmatchIndex(text, -1)
	var rhs string
	declIdentPos := -1
	found := 0
	hasInit := false
	for _, m := range locs {
		if len(m) < 6 {
			continue
		}
		if m[0] < len(inLiteral) && inLiteral[m[0]] {
			continue
		}
		found++
		if found > 1 {
			return "", false, true
		}
		declIdentPos = m[2]
		if m[4] >= 0 && m[5] >= 0 {
			hasInit = true
			rhs = strings.TrimSpace(text[m[4]:m[5]])
		}
	}
	// Check for any subsequent assignment/reassignment to `ident` (e.g. `p = '/v2'`,
	// `p += '/v2'`, `p ??= '/v2'`), excluding property assignments like `obj.p = ...`
	// and comparisons (`==`, `===`, `=>`).
	writeRE := regexp.MustCompile(`(?m)(?:^|[^.\w$])(` + quotedIdent + `)\s*(?:[+\-*/%&|^]?=|&&=|\|\|=|\?\?=)(?:[^=>]|$)`)
	for _, wm := range writeRE.FindAllStringSubmatchIndex(text, -1) {
		if len(wm) < 4 {
			continue
		}
		identPos := wm[2]
		if identPos < len(inLiteral) && inLiteral[identPos] {
			continue
		}
		if identPos == declIdentPos {
			continue
		}
		return "", false, true
	}
	if found != 1 {
		return "", false, false
	}
	if !hasInit {
		return "", false, true
	}
	if val, ok := parseStaticJSStringLiteral(rhs); ok {
		return val, true, false
	}
	// Function / arrow / middleware factory bindings are pathless middleware.
	if strings.HasPrefix(rhs, "function") || strings.Contains(rhs, "=>") || strings.HasPrefix(rhs, "async ") {
		return "", false, false
	}
	return "", false, true
}

// collectExpressMountTargets recursively extracts router identifiers from an
// Express `.use(...)` argument, including nested middleware arrays such as
// `app.use('/v1', [auth, [router]])`.
func collectExpressMountTargets(expr string, isRouter func(string) bool, out *[]string, depth int) {
	if depth > 8 {
		return
	}
	s := strings.TrimSpace(expr)
	if s == "" {
		return
	}
	if jsIdentRE.MatchString(s) {
		if isRouter(s) {
			*out = append(*out, s)
		}
		return
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		for _, elem := range splitTopLevelComma(s[1 : len(s)-1]) {
			collectExpressMountTargets(elem, isRouter, out, depth+1)
		}
	}
}

// isLikelyExpressDynamicPathArg distinguishes a dynamic Express mount path
// argument (template literal, concatenation, regex, path array, or path/prefix
// variable) from a pathless middleware argument such as `auth` or `cors()`.
func isLikelyExpressDynamicPathArg(arg string) bool {
	s := strings.TrimSpace(arg)
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "/") {
		return true
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		for _, elem := range splitTopLevelComma(s[1 : len(s)-1]) {
			e := strings.TrimSpace(elem)
			if e == "" {
				continue
			}
			if _, ok := parseStaticJSStringLiteral(e); ok {
				return true
			}
			if isLikelyExpressDynamicPathArg(e) {
				return true
			}
		}
		return false
	}
	if strings.HasPrefix(s, "[") {
		return true
	}
	if strings.Contains(s, "`") || strings.Contains(s, "+") {
		return true
	}
	// Bare identifier or member access (e.g. `API_PREFIX`, `cfg.basePath`):
	// treat as a dynamic mount path if its name indicates a path/prefix/route
	// rather than a middleware/router identifier.
	if !strings.Contains(s, "(") && !strings.Contains(s, "=>") && !strings.HasPrefix(s, "function") {
		lower := strings.ToLower(s)
		if !strings.Contains(lower, "router") {
			for _, kw := range []string{"prefix", "path", "base", "mount", "route", "url", "endpoint", "version"} {
				if strings.Contains(lower, kw) {
					return true
				}
			}
		}
	}
	return false
}

type pythonRouterPrefix struct {
	prefix  string
	dynamic bool
}

// findPythonRouterPrefixes resolves FastAPI `APIRouter(prefix=...)`, Flask
// `Blueprint(..., url_prefix=...)`, and same-file `include_router` /
// `register_blueprint` mount prefixes transitively across nested routers.
// Dynamic or ambiguous prefixes, dynamic ancestor mounts, and mount cycles mark
// the receiver (and its mounted descendants) as dynamic so routes on that
// receiver are omitted rather than emitted without their full prefix.
func findPythonRouterPrefixes(text string, inLiteral []bool) map[string]pythonRouterPrefix {
	ctorPrefixes := make(map[string]pythonRouterPrefix)

	ctorAssignPos := make(map[int]bool)
	for _, m := range pyRouterAssignRE.FindAllStringSubmatchIndex(text, -1) {
		varStart := m[2]
		if varStart < len(inLiteral) && inLiteral[varStart] {
			continue
		}
		ctorAssignPos[varStart] = true
		varName := text[m[2]:m[3]]
		ctor := text[m[4]:m[5]]
		args, ok := scanBalancedCallArgs(text, m[1])
		if !ok {
			ctorPrefixes[varName] = pythonRouterPrefix{dynamic: true}
			continue
		}
		kwName := "prefix"
		if ctor == "Blueprint" {
			kwName = "url_prefix"
		}
		p, _, dyn := extractPythonPrefixKeyword(args, kwName)
		if prev, exists := ctorPrefixes[varName]; exists && (prev.dynamic || dyn || prev.prefix != p) {
			ctorPrefixes[varName] = pythonRouterPrefix{dynamic: true}
			continue
		}
		ctorPrefixes[varName] = pythonRouterPrefix{prefix: p, dynamic: dyn}
	}

	// If any tracked router variable also has another assignment in the file
	// (e.g. module-level `router = FastAPI()` alongside function-local
	// `router = APIRouter(prefix='/private')`), treat its prefix as ambiguous/dynamic
	// so unrelated lexical scopes cannot leak prefixes onto each other.
	if len(ctorPrefixes) > 0 {
		pyAnyAssignRE := regexp.MustCompile(`(?m)^[ \t]*([A-Za-z_][A-Za-z0-9_]*)\s*=[^=]`)
		for _, am := range pyAnyAssignRE.FindAllStringSubmatchIndex(text, -1) {
			if len(am) < 4 {
				continue
			}
			varStart := am[2]
			if varStart < len(inLiteral) && inLiteral[varStart] {
				continue
			}
			if ctorAssignPos[varStart] {
				continue
			}
			varName := text[am[2]:am[3]]
			if _, tracked := ctorPrefixes[varName]; tracked {
				ctorPrefixes[varName] = pythonRouterPrefix{dynamic: true}
			}
		}
		// Also mark any tracked router name shadowed by a Python function parameter
		// (e.g. `def install(router): @router.get('/users')`) as ambiguous/dynamic
		// so outer router prefixes never leak into parameterized helper functions.
		pyDefParamRE := regexp.MustCompile(`(?m)^[ \t]*(?:async\s+)?def\s+[A-Za-z_][A-Za-z0-9_]*\s*\(([^)]*)\)`)
		for _, dm := range pyDefParamRE.FindAllStringSubmatchIndex(text, -1) {
			if len(dm) < 4 || (dm[0] < len(inLiteral) && inLiteral[dm[0]]) {
				continue
			}
			for _, seg := range splitTopLevelComma(text[dm[2]:dm[3]]) {
				p := strings.TrimSpace(seg)
				if eq := strings.IndexByte(p, '='); eq >= 0 {
					p = strings.TrimSpace(p[:eq])
				}
				if colon := strings.IndexByte(p, ':'); colon >= 0 {
					p = strings.TrimSpace(p[:colon])
				}
				p = strings.TrimLeft(p, "*")
				p = strings.TrimSpace(p)
				if _, tracked := ctorPrefixes[p]; tracked {
					ctorPrefixes[p] = pythonRouterPrefix{dynamic: true}
				}
			}
		}
	}

	// Collect raw same-file mount edges via include_router / register_blueprint.
	type mountEdge struct {
		parent      string
		mountMethod string
		mountPrefix string
		hasKw       bool
		kwDyn       bool
	}
	mountsByTarget := make(map[string][]mountEdge)
	for _, m := range pyRouterMountRE.FindAllStringSubmatchIndex(text, -1) {
		if m[0] < len(inLiteral) && inLiteral[m[0]] {
			continue
		}
		parentName := text[m[2]:m[3]]
		mountMethod := text[m[4]:m[5]]
		args, ok := scanBalancedCallArgs(text, m[1])
		if !ok {
			continue
		}
		segs := splitTopLevelComma(args)
		if len(segs) == 0 {
			continue
		}
		targetKw := "router"
		kwName := "prefix"
		if mountMethod == "register_blueprint" {
			targetKw = "blueprint"
			kwName = "url_prefix"
		}
		target := ""
		var restSegs []string
		for idx, seg := range segs {
			s := strings.TrimSpace(seg)
			if s == "" {
				continue
			}
			if idx == 0 && !strings.Contains(s, "=") {
				target = s
				continue
			}
			if eq := strings.IndexByte(s, '='); eq > 0 && strings.TrimSpace(s[:eq]) == targetKw {
				target = strings.TrimSpace(s[eq+1:])
				continue
			}
			restSegs = append(restSegs, seg)
		}
		if !pyIdentRE.MatchString(target) {
			continue
		}
		rest := strings.Join(restSegs, ",")
		mountPrefix, hasKw, kwDyn := extractPythonPrefixKeyword(rest, kwName)
		mountsByTarget[target] = append(mountsByTarget[target], mountEdge{
			parent:      parentName,
			mountMethod: mountMethod,
			mountPrefix: mountPrefix,
			hasKw:       hasKw,
			kwDyn:       kwDyn,
		})
	}

	if len(ctorPrefixes) == 0 && len(mountsByTarget) == 0 {
		return nil
	}

	resolved := make(map[string]pythonRouterPrefix)
	visiting := make(map[string]bool)

	var resolve func(name string) pythonRouterPrefix
	resolve = func(name string) pythonRouterPrefix {
		if res, ok := resolved[name]; ok {
			return res
		}
		if visiting[name] {
			return pythonRouterPrefix{dynamic: true}
		}
		visiting[name] = true
		defer delete(visiting, name)

		own := ctorPrefixes[name]
		edges := mountsByTarget[name]
		if len(edges) == 0 {
			resolved[name] = own
			return own
		}

		var combined pythonRouterPrefix
		for i, e := range edges {
			parentInfo := resolve(e.parent)
			var effective string
			var isDyn bool
			if parentInfo.dynamic || e.kwDyn || own.dynamic {
				isDyn = true
			} else if e.mountMethod == "register_blueprint" {
				if e.hasKw {
					effective = joinRoutePrefix(parentInfo.prefix, e.mountPrefix)
				} else {
					effective = joinRoutePrefix(parentInfo.prefix, own.prefix)
				}
			} else {
				// FastAPI include_router prepends parent + mount prefix before router's own prefix.
				effective = joinRoutePrefix(joinRoutePrefix(parentInfo.prefix, e.mountPrefix), own.prefix)
			}

			if i == 0 {
				combined = pythonRouterPrefix{prefix: effective, dynamic: isDyn}
			} else if combined.dynamic || isDyn || combined.prefix != effective {
				combined = pythonRouterPrefix{dynamic: true}
			}
		}
		resolved[name] = combined
		return combined
	}

	for name := range ctorPrefixes {
		resolve(name)
	}
	for name := range mountsByTarget {
		resolve(name)
	}

	if len(resolved) == 0 {
		return nil
	}
	return resolved
}

func extractPythonPrefixKeyword(args, kwName string) (prefix string, found bool, dynamic bool) {
	sawKwargsUnpack := false
	for _, seg := range splitTopLevelComma(args) {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		if strings.HasPrefix(seg, "**") {
			sawKwargsUnpack = true
			continue
		}
		eq := strings.IndexByte(seg, '=')
		if eq <= 0 || (eq+1 < len(seg) && seg[eq+1] == '=') {
			continue
		}
		if strings.TrimSpace(seg[:eq]) != kwName {
			continue
		}
		val := strings.TrimSpace(seg[eq+1:])
		if val == "None" {
			return "", false, false
		}
		if p, ok := parseStaticPythonStringLiteral(val); ok {
			return p, true, false
		}
		return "", true, true
	}
	if sawKwargsUnpack {
		return "", false, true
	}
	return "", false, false
}

func parseStaticPythonStringLiteral(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return "", false
	}
	isRaw := false
	if s[0] == 'r' || s[0] == 'R' {
		isRaw = true
		s = s[1:]
		if len(s) < 2 {
			return "", false
		}
	}
	q := s[0]
	if q != '\'' && q != '"' {
		return "", false
	}
	if len(s) >= 6 && s[1] == q && s[2] == q {
		i := 3
		for i < len(s) {
			if s[i] == '\\' && i+1 < len(s) {
				i += 2
				continue
			}
			if i+2 < len(s) && s[i] == q && s[i+1] == q && s[i+2] == q {
				if i+3 != len(s) {
					return "", false
				}
				val := s[3:i]
				if !isRaw {
					val = decodeRouteLiteralEscapes(val)
				}
				return val, true
			}
			i++
		}
		return "", false
	}
	i := 1
	for i < len(s) {
		if s[i] == '\n' {
			return "", false
		}
		if s[i] == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if s[i] == q {
			if i+1 != len(s) {
				return "", false
			}
			val := s[1:i]
			if !isRaw {
				val = decodeRouteLiteralEscapes(val)
			}
			return val, true
		}
		i++
	}
	return "", false
}

func extractPythonDecoratorReceiver(text string, matchStart int) string {
	if matchStart < 0 || matchStart >= len(text) || text[matchStart] != '@' {
		return ""
	}
	start := matchStart + 1
	end := start
	for end < len(text) && isGoIdentPart(text[end]) {
		end++
	}
	if end == start || end >= len(text) || text[end] != '.' {
		return ""
	}
	return text[start:end]
}

// inferPythonWebFramework distinguishes Flask vs FastAPI for ambiguous verb
// decorators (`@app.get(...)`, `@bp.get(...)`) so Flask's implicit GET->HEAD
// semantics are preserved without granting FastAPI routes the same behavior.
func inferPythonWebFramework(text string, inLiteral []bool, recv string) string {
	if recv != "" {
		quoted := regexp.QuoteMeta(recv)
		ctorRE := regexp.MustCompile(`(?m)^[ \t]*` + quoted + `\s*=\s*(?:[A-Za-z_][A-Za-z0-9_]*\.)?(Flask|Blueprint|FastAPI|APIRouter)\s*\(`)
		sawFlask, sawFastAPI := false, false
		for _, m := range ctorRE.FindAllStringSubmatchIndex(text, -1) {
			if len(m) < 4 || (m[0] < len(inLiteral) && inLiteral[m[0]]) {
				continue
			}
			switch text[m[2]:m[3]] {
			case "Flask", "Blueprint":
				sawFlask = true
			case "FastAPI", "APIRouter":
				sawFastAPI = true
			}
		}
		if sawFlask && !sawFastAPI {
			return "flask"
		}
		if sawFastAPI && !sawFlask {
			return "fastapi"
		}
	}
	hasFlaskImport := regexp.MustCompile(`(?m)^[ \t]*(?:from\s+flask\b|import\s+flask\b)`).MatchString(text)
	hasFastAPIImport := regexp.MustCompile(`(?m)^[ \t]*(?:from\s+fastapi\b|import\s+fastapi\b)`).MatchString(text)
	if hasFlaskImport && !hasFastAPIImport {
		return "flask"
	}
	if hasFastAPIImport && !hasFlaskImport {
		return "fastapi"
	}
	return ""
}

type jsClientBinding struct {
	name      string
	assignPos int
	scopeEnd  int
	isClient  bool
}

type jsFnBodySpan struct {
	start int
	end   int
}

var jsMethodHeadRE = regexp.MustCompile(`(?m)(?:^|[;{,]\s*)(?:(?:async|static|get|set)\s+)*(?:\*\s*)?(?:([A-Za-z_$][\w$]*)|\[[^\]]+\])\s*\([^)]*\)\s*\{`)

func appendJSMethodBodySpans(text string, inLiteral []bool, out []jsFnBodySpan) []jsFnBodySpan {
	for _, mm := range jsMethodHeadRE.FindAllStringSubmatchIndex(text, -1) {
		bracePos := mm[1] - 1
		if bracePos < 0 || (bracePos < len(inLiteral) && inLiteral[bracePos]) {
			continue
		}
		if len(mm) >= 4 && mm[2] >= 0 {
			switch text[mm[2]:mm[3]] {
			case "if", "for", "while", "switch", "catch", "with", "function":
				continue
			}
		}
		if closeB := findMatchingCloseBrace(text, inLiteral, bracePos); closeB > bracePos {
			out = append(out, jsFnBodySpan{start: bracePos, end: closeB})
		}
	}
	return out
}

var axiosDefaultsBaseURLRE = regexp.MustCompile(`(?m)\baxios\.defaults\.baseURL\s*=\s*([^\n;]+)`)

func resolveAxiosDefaultBaseURL(text string, inLiteral []bool, siteOffset int) (baseURL string, hasBase bool, dynamic bool) {
	if !strings.Contains(text, "defaults") || !strings.Contains(text, "baseURL") {
		return "", false, false
	}
	matches := axiosDefaultsBaseURLRE.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return "", false, false
	}
	var fnBodies []jsFnBodySpan
	fnParamRE := regexp.MustCompile(`(?m)(?:\bfunction(?:\s+[A-Za-z_$][A-Za-z0-9_$]*)?\s*\([^)]*\)|\([^)]*\)\s*=>|\b[A-Za-z_$][A-Za-z0-9_$]*\s*=>)`)
	for _, pm := range fnParamRE.FindAllStringIndex(text, -1) {
		if pm[0] < len(inLiteral) && inLiteral[pm[0]] {
			continue
		}
		bodyOpen := skipSpace(text, pm[1])
		if bodyOpen < len(text) && text[bodyOpen] == '{' {
			if closeB := findMatchingCloseBrace(text, inLiteral, bodyOpen); closeB > bodyOpen {
				fnBodies = append(fnBodies, jsFnBodySpan{start: bodyOpen, end: closeB})
			}
		} else if bodyOpen < len(text) {
			// Concise expression-bodied arrow: scan to end of expression.
			pDepth, bDepth, cDepth := 0, 0, 0
			fnEnd := len(text)
			for i := bodyOpen; i < len(text); i++ {
				if i < len(inLiteral) && inLiteral[i] {
					continue
				}
				switch text[i] {
				case '(':
					pDepth++
				case ')':
					if pDepth == 0 && bDepth == 0 && cDepth == 0 {
						fnEnd = i
						i = len(text)
					} else if pDepth > 0 {
						pDepth--
					}
				case '[':
					bDepth++
				case ']':
					if pDepth == 0 && bDepth == 0 && cDepth == 0 {
						fnEnd = i
						i = len(text)
					} else if bDepth > 0 {
						bDepth--
					}
				case '{':
					cDepth++
				case '}':
					if pDepth == 0 && bDepth == 0 && cDepth == 0 {
						fnEnd = i
						i = len(text)
					} else if cDepth > 0 {
						cDepth--
					}
				case ';', ',', '\n':
					if pDepth == 0 && bDepth == 0 && cDepth == 0 {
						fnEnd = i
						i = len(text)
					}
				}
			}
			if fnEnd > bodyOpen {
				fnBodies = append(fnBodies, jsFnBodySpan{start: bodyOpen, end: fnEnd})
			}
		}
	}
	fnBodies = appendJSMethodBodySpans(text, inLiteral, fnBodies)
	for _, m := range matches {
		if m[0] >= siteOffset {
			break
		}
		if m[0] < len(inLiteral) && inLiteral[m[0]] {
			continue
		}
		// Skip assignments inside a deferred function body that does not enclose siteOffset.
		inDeferredFn := false
		for _, fb := range fnBodies {
			if fb.start <= m[0] && m[0] < fb.end && !(fb.start <= siteOffset && siteOffset < fb.end) {
				inDeferredFn = true
				break
			}
		}
		if inDeferredFn {
			continue
		}
		rhs := strings.TrimSpace(text[m[2]:m[3]])
		inQ := byte(0)
		for i := 0; i < len(rhs); i++ {
			c := rhs[i]
			if inQ != 0 {
				if c == '\\' && i+1 < len(rhs) {
					i++
					continue
				}
				if c == inQ {
					inQ = 0
				}
				continue
			}
			if c == '\'' || c == '"' || c == '`' {
				inQ = c
			} else if c == '/' && i+1 < len(rhs) && rhs[i+1] == '/' {
				rhs = strings.TrimSpace(rhs[:i])
				break
			}
		}
		if rhs == "undefined" || rhs == "null" {
			baseURL = ""
			hasBase = false
			dynamic = false
			continue
		}
		if lit, ok := parseStaticJSStringLiteral(rhs); ok {
			baseURL = lit
			hasBase = lit != ""
			dynamic = false
		} else {
			baseURL = ""
			hasBase = true
			dynamic = true
		}
	}
	return baseURL, hasBase, dynamic
}

// resolveAxiosRequestBaseURL inspects the optional config object argument of an
// `axios.<verb>(url, [data,] config)` call for a `baseURL` property (last-write-wins).
// For get/delete/head/options, config is arg 1; for post/put/patch, config is arg 2.
func resolveAxiosRequestBaseURL(text string, afterQuotePos int, verb string) (baseURL string, hasBase bool, dynamic bool) {
	args, ok := scanBalancedCallArgs(text, afterQuotePos)
	if !ok {
		return "", false, false
	}
	segs := splitTopLevelComma(args)
	cfgIdx := 1
	switch verb {
	case "post", "put", "patch":
		cfgIdx = 2
	}
	if len(segs) <= cfgIdx {
		return "", false, false
	}
	cfgArg := strings.TrimSpace(segs[cfgIdx])
	if cfgArg == "" || cfgArg == "undefined" || cfgArg == "null" {
		return "", false, false
	}
	if !isSingleBalancedJSObjectLiteral(cfgArg) {
		return "", true, true
	}
	return resolveAxiosBaseURLFromObject(cfgArg, 0)
}

func parseJSObjectStringProp(cfgArg, targetKey string) (val string, hasVal bool, dynamic bool) {
	return parseJSObjectStringPropDepth(cfgArg, targetKey, 0)
}

func resolveAxiosBaseURLFromObject(cfgArg string, depth int) (baseURL string, hasBase bool, dynamic bool) {
	return parseJSObjectStringPropDepth(cfgArg, "baseURL", depth)
}

func parseJSObjectStringPropDepth(cfgArg, targetKey string, depth int) (baseURL string, hasBase bool, dynamic bool) {
	if depth > 4 || !isSingleBalancedJSObjectLiteral(cfgArg) {
		return "", false, false
	}
	inner := strings.TrimSpace(cfgArg[1 : len(cfgArg)-1])
	for _, prop := range splitTopLevelComma(inner) {
		prop = strings.TrimSpace(prop)
		if prop == "" {
			continue
		}
		if strings.HasPrefix(prop, "...") {
			spreadExpr := strings.TrimSpace(prop[3:])
			if isSingleBalancedJSObjectLiteral(spreadExpr) {
				sb, sHas, sDyn := parseJSObjectStringPropDepth(spreadExpr, targetKey, depth+1)
				if sDyn {
					hasBase = true
					dynamic = true
					baseURL = ""
				} else if sHas {
					hasBase = true
					dynamic = false
					baseURL = sb
				}
			} else {
				// An unresolved spread (`...opts`) may supply `targetKey` unless
				// overridden by a later explicit property.
				hasBase = true
				dynamic = true
				baseURL = ""
			}
			continue
		}
		if isJSAccessorForKey(prop, targetKey) {
			hasBase = true
			dynamic = true
			baseURL = ""
			continue
		}
		colon := strings.IndexByte(prop, ':')
		if colon < 0 {
			if jsObjectKeyMatches(prop, targetKey) {
				hasBase = true
				dynamic = true
				baseURL = ""
			}
			continue
		}
		key := strings.TrimSpace(prop[:colon])
		if len(key) >= 2 && key[0] == '[' && key[len(key)-1] == ']' {
			innerExpr := strings.TrimSpace(key[1 : len(key)-1])
			if litKey, ok := parseStaticJSStringLiteral(innerExpr); ok {
				if litKey == targetKey {
					rawVal := strings.TrimSpace(prop[colon+1:])
					hasBase = true
					if lit, ok := parseStaticJSStringLiteral(rawVal); ok {
						baseURL = lit
						dynamic = false
					} else {
						baseURL = ""
						dynamic = true
					}
				}
			} else {
				// Dynamic computed property (`[key]: ...`) may supply/override `targetKey`.
				hasBase = true
				dynamic = true
				baseURL = ""
			}
			continue
		}
		if jsObjectKeyMatches(key, targetKey) {
			rawVal := strings.TrimSpace(prop[colon+1:])
			hasBase = true
			if lit, ok := parseStaticJSStringLiteral(rawVal); ok {
				baseURL = lit
				dynamic = false
			} else {
				baseURL = ""
				dynamic = true
			}
		}
	}
	return baseURL, hasBase, dynamic
}

// findJSHTTPClientBindings collects lexically-scoped variable declarations for
// names that are constructed via known JS/TS HTTP client factories (e.g.
// `const api = axios.create(...)`), together with any non-client declarations
// or function parameters of the same names so shadowing/nested scopes are
// respected when checking a receiver at a specific offset.
func findJSHTTPClientBindings(text string, inLiteral []bool) []jsClientBinding {
	clientRE := regexp.MustCompile(`(?m)(?:\b(const|let|var)\s+([A-Za-z_$][\w$]*)|(?:^|[^.\w$])([A-Za-z_$][\w$]*))\s*=\s*(?:[A-Za-z_$][\w$]*\.)?(?:axios\.create|ky\.(?:create|extend)|got\.extend|ofetch\.create|superagent\.agent)\s*\(`)
	clientNames := make(map[string]bool)
	var out []jsClientBinding
	scopeEndFor := func(pos int) int {
		depth := 0
		for i := pos - 1; i >= 0; i-- {
			if i < len(inLiteral) && inLiteral[i] {
				continue
			}
			if text[i] == '}' {
				depth++
			} else if text[i] == '{' {
				if depth == 0 {
					if closeB := findMatchingCloseBrace(text, inLiteral, i); closeB >= 0 {
						return closeB
					}
					return len(text)
				}
				depth--
			}
		}
		return len(text)
	}
	clientPos := make(map[int]bool)
	type rawAssign struct {
		name     string
		pos      int
		isDecl   bool
		isVar    bool
		isClient bool
	}
	var rawAssigns []rawAssign
	for _, m := range clientRE.FindAllStringSubmatchIndex(text, -1) {
		nameStart, nameEnd := -1, -1
		isDecl := false
		isVar := false
		if len(m) >= 6 && m[4] >= 0 {
			nameStart, nameEnd = m[4], m[5]
			isDecl = true
			if m[2] >= 0 && text[m[2]:m[3]] == "var" {
				isVar = true
			}
		} else if len(m) >= 8 && m[6] >= 0 {
			nameStart, nameEnd = m[6], m[7]
		}
		if nameStart < 0 || (nameStart < len(inLiteral) && inLiteral[nameStart]) {
			continue
		}
		name := text[nameStart:nameEnd]
		clientNames[name] = true
		clientPos[nameStart] = true
		rawAssigns = append(rawAssigns, rawAssign{
			name:     name,
			pos:      nameStart,
			isDecl:   isDecl,
			isVar:    isVar,
			isClient: true,
		})
	}
	if len(clientNames) == 0 {
		return nil
	}
	var fnBodies []jsFnBodySpan
	type lexicalDecl struct {
		name     string
		declPos  int
		scopeEnd int
	}
	var decls []lexicalDecl
	// Record function/arrow bodies and parameters first so `var` hoisting and
	// deferred-function scoping both know the exact enclosing function spans.
	paramRE := regexp.MustCompile(`(?m)(?:\bfunction(?:\s+[A-Za-z_$][A-Za-z0-9_$]*)?\s*\(([^)]*)\)|\(([^)]*)\)\s*=>|\b([A-Za-z_$][A-Za-z0-9_$]*)\s*=>)`)
	for _, pm := range paramRE.FindAllStringSubmatchIndex(text, -1) {
		if pm[0] < len(inLiteral) && inLiteral[pm[0]] {
			continue
		}
		params := ""
		if len(pm) >= 4 && pm[2] >= 0 {
			params = text[pm[2]:pm[3]]
		} else if len(pm) >= 6 && pm[4] >= 0 {
			params = text[pm[4]:pm[5]]
		} else if len(pm) >= 8 && pm[6] >= 0 {
			params = text[pm[6]:pm[7]]
		}
		bodyOpen := skipSpace(text, pm[1])
		fnScopeEnd := scopeEndFor(pm[0])
		if bodyOpen < len(text) && text[bodyOpen] == '{' {
			if closeB := findMatchingCloseBrace(text, inLiteral, bodyOpen); closeB >= 0 {
				fnScopeEnd = closeB
			}
		} else if bodyOpen < len(text) {
			// Concise expression-bodied arrow: bound the parameter scope to the
			// end of the expression (first top-level ';', '\n', ',', ')', ']', or '}').
			pDepth, bDepth, cDepth := 0, 0, 0
			limit := fnScopeEnd
			for i := bodyOpen; i < limit; i++ {
				if i < len(inLiteral) && inLiteral[i] {
					continue
				}
				switch text[i] {
				case '(':
					pDepth++
				case ')':
					if pDepth == 0 && bDepth == 0 && cDepth == 0 {
						fnScopeEnd = i
						i = limit
					} else if pDepth > 0 {
						pDepth--
					}
				case '[':
					bDepth++
				case ']':
					if pDepth == 0 && bDepth == 0 && cDepth == 0 {
						fnScopeEnd = i
						i = limit
					} else if bDepth > 0 {
						bDepth--
					}
				case '{':
					cDepth++
				case '}':
					if pDepth == 0 && bDepth == 0 && cDepth == 0 {
						fnScopeEnd = i
						i = limit
					} else if cDepth > 0 {
						cDepth--
					}
				case ';', ',', '\n':
					if pDepth == 0 && bDepth == 0 && cDepth == 0 {
						fnScopeEnd = i
						i = limit
					}
				}
			}
		}
		if bodyOpen < len(text) && fnScopeEnd > bodyOpen {
			fnBodies = append(fnBodies, jsFnBodySpan{start: bodyOpen, end: fnScopeEnd})
		}
		for _, seg := range splitTopLevelComma(params) {
			p := strings.TrimSpace(seg)
			if eq := strings.IndexByte(p, '='); eq >= 0 {
				p = strings.TrimSpace(p[:eq])
			}
			if colon := strings.IndexByte(p, ':'); colon >= 0 {
				p = strings.TrimSpace(p[:colon])
			}
			p = strings.TrimPrefix(p, "...")
			p = strings.TrimSpace(p)
			if !clientNames[p] {
				continue
			}
			decls = append(decls, lexicalDecl{
				name:     p,
				declPos:  pm[0],
				scopeEnd: fnScopeEnd,
			})
			out = append(out, jsClientBinding{
				name:      p,
				assignPos: pm[0],
				scopeEnd:  fnScopeEnd,
				isClient:  false,
			})
		}
	}
	fnBodies = appendJSMethodBodySpans(text, inLiteral, fnBodies)
	fnOrModuleScopeEndFor := func(pos int) int {
		bestEnd := len(text)
		for _, fb := range fnBodies {
			if fb.start <= pos && pos < fb.end && fb.end < bestEnd {
				bestEnd = fb.end
			}
		}
		return bestEnd
	}
	// Collect all lexical variable declarations (including uninitialized `let api;`)
	// for clientNames; `var` is function/module-scoped while `const`/`let` are block-scoped.
	varDeclRE := regexp.MustCompile(`(?m)\b(const|let|var)\s+([A-Za-z_$][\w$]*)`)
	for _, m := range varDeclRE.FindAllStringSubmatchIndex(text, -1) {
		if len(m) < 6 || m[4] < 0 || (m[4] < len(inLiteral) && inLiteral[m[4]]) {
			continue
		}
		name := text[m[4]:m[5]]
		if !clientNames[name] {
			continue
		}
		se := scopeEndFor(m[4])
		if text[m[2]:m[3]] == "var" {
			se = fnOrModuleScopeEndFor(m[4])
		}
		decls = append(decls, lexicalDecl{
			name:     name,
			declPos:  m[4],
			scopeEnd: se,
		})
	}
	// Record non-client declarations and plain reassignments of the same identifier
	// names so an outer or inner Express router binding (or reassignment back to a
	// router) is not masked by an unrelated client.
	declRE := regexp.MustCompile(`(?m)(?:\b(const|let|var)\s+([A-Za-z_$][\w$]*)\s*=|(?:^|[^.\w$])([A-Za-z_$][\w$]*)\s*=[^=>])`)
	for _, m := range declRE.FindAllStringSubmatchIndex(text, -1) {
		nameStart, nameEnd := -1, -1
		isDecl := false
		isVar := false
		if len(m) >= 6 && m[4] >= 0 {
			nameStart, nameEnd = m[4], m[5]
			isDecl = true
			if m[2] >= 0 && text[m[2]:m[3]] == "var" {
				isVar = true
			}
		} else if len(m) >= 8 && m[6] >= 0 {
			nameStart, nameEnd = m[6], m[7]
		}
		if nameStart < 0 || (nameStart < len(inLiteral) && inLiteral[nameStart]) {
			continue
		}
		if clientPos[nameStart] {
			continue
		}
		name := text[nameStart:nameEnd]
		if !clientNames[name] {
			continue
		}
		rawAssigns = append(rawAssigns, rawAssign{
			name:     name,
			pos:      nameStart,
			isDecl:   isDecl,
			isVar:    isVar,
			isClient: false,
		})
	}
	owningScopeEnd := func(name string, pos int) int {
		bestDeclPos := -1
		bestScopeEnd := len(text)
		for _, d := range decls {
			if d.name != name || d.declPos > pos || pos >= d.scopeEnd {
				continue
			}
			if d.declPos > bestDeclPos {
				bestDeclPos = d.declPos
				bestScopeEnd = d.scopeEnd
			}
		}
		// Do not let assignments inside a deferred function/arrow body escape
		// past that function body to outer call sites.
		for _, fb := range fnBodies {
			if fb.start > bestDeclPos && fb.start <= pos && pos < fb.end && fb.end < bestScopeEnd {
				bestScopeEnd = fb.end
			}
		}
		return bestScopeEnd
	}
	for _, a := range rawAssigns {
		var se int
		switch {
		case a.isDecl && a.isVar:
			se = fnOrModuleScopeEndFor(a.pos)
		case a.isDecl:
			se = scopeEndFor(a.pos)
		default:
			se = owningScopeEnd(a.name, a.pos)
		}
		out = append(out, jsClientBinding{
			name:      a.name,
			assignPos: a.pos,
			scopeEnd:  se,
			isClient:  a.isClient,
		})
	}
	return out
}

func isActiveJSHTTPClientBinding(bindings []jsClientBinding, name string, siteOffset int) bool {
	bestPos := -1
	bestIsClient := false
	for _, b := range bindings {
		if b.name != name {
			continue
		}
		if b.assignPos < siteOffset && siteOffset <= b.scopeEnd {
			if b.assignPos > bestPos {
				bestPos = b.assignPos
				bestIsClient = b.isClient
			}
		}
	}
	return bestPos >= 0 && bestIsClient
}

// expressReceiverRoutingFlags inspects same-file Express router/app options
// (`Router({ caseSensitive: true, strict: true })`, `app.enable('case sensitive routing')`,
// `app.set('case sensitive routing', true)`, and `strict routing`) for receiver `recv`
// within the lexical scope enclosing `siteOffset`.
func expressReceiverRoutingFlags(text string, inLiteral []bool, recv string, siteOffset int) (caseSensitive bool, strictSlash bool) {
	if recv == "" {
		return false, false
	}
	if !strings.Contains(text, "caseSensitive") && !strings.Contains(text, "case sensitive routing") &&
		!strings.Contains(text, "strict") {
		return false, false
	}
	scopeBoundsFor := func(pos int) (int, int) {
		depth := 0
		for i := pos - 1; i >= 0; i-- {
			if i < len(inLiteral) && inLiteral[i] {
				continue
			}
			if text[i] == '}' {
				depth++
			} else if text[i] == '{' {
				if depth == 0 {
					if closeB := findMatchingCloseBrace(text, inLiteral, i); closeB >= 0 {
						return i, closeB
					}
					return i, len(text)
				}
				depth--
			}
		}
		return 0, len(text)
	}
	quoted := regexp.QuoteMeta(recv)
	declRE := regexp.MustCompile(`\b(?:const|let|var)\s+` + quoted + `\s*=\s*(?:(?:[A-Za-z_$][\w$]*\.)?(Router)\s*\()?`)
	type declSpan struct {
		declPos int
		sStart  int
		sEnd    int
	}
	var allDecls []declSpan
	bestDeclPos := -1
	bestScopeStart := 0
	bestScopeEnd := len(text)
	for _, m := range declRE.FindAllStringSubmatchIndex(text, -1) {
		if m[0] < len(inLiteral) && inLiteral[m[0]] {
			continue
		}
		sStart, sEnd := scopeBoundsFor(m[0])
		allDecls = append(allDecls, declSpan{declPos: m[0], sStart: sStart, sEnd: sEnd})
		if m[0] < siteOffset && siteOffset >= sStart && siteOffset <= sEnd && m[0] > bestDeclPos {
			bestDeclPos = m[0]
			bestScopeStart = sStart
			bestScopeEnd = sEnd
			caseSensitive = false
			strictSlash = false
			if len(m) >= 4 && m[2] >= 0 {
				if args, ok := scanBalancedCallArgs(text, m[1]); ok {
					segs := splitTopLevelComma(args)
					if len(segs) >= 1 {
						optArg := strings.TrimSpace(segs[0])
						if val, known := parseJSObjectBoolProp(optArg, "caseSensitive"); known {
							caseSensitive = val
						}
						if val, known := parseJSObjectBoolProp(optArg, "strict"); known {
							strictSlash = val
						}
					}
				}
			}
		}
	}
	applySetting := func(settingName string, cur bool) bool {
		if !strings.Contains(text, settingName) {
			return cur
		}
		settingRE := regexp.MustCompile(`\b` + quoted + `\.(enable|disable|set)\(\s*['"]` + regexp.QuoteMeta(settingName) + `['"]\s*(?:,\s*(true|false)\s*)?\)`)
		for _, m := range settingRE.FindAllStringSubmatchIndex(text, -1) {
			if m[0] < len(inLiteral) && inLiteral[m[0]] {
				continue
			}
			// Verify this setting call belongs to the same active declaration as siteOffset.
			ownerPos := -1
			for _, d := range allDecls {
				if d.declPos < m[0] && m[0] >= d.sStart && m[0] <= d.sEnd && d.declPos > ownerPos {
					ownerPos = d.declPos
				}
			}
			if ownerPos != bestDeclPos {
				continue
			}
			if m[0] >= bestScopeStart && m[0] < siteOffset && m[0] <= bestScopeEnd {
				_, callScopeEnd := scopeBoundsFor(m[0])
				if siteOffset <= callScopeEnd {
					verb := text[m[2]:m[3]]
					switch verb {
					case "enable":
						cur = true
					case "disable":
						cur = false
					case "set":
						if len(m) >= 6 && m[4] >= 0 {
							cur = text[m[4]:m[5]] == "true"
						}
					}
				}
			}
		}
		return cur
	}
	caseSensitive = applySetting("case sensitive routing", caseSensitive)
	strictSlash = applySetting("strict routing", strictSlash)
	return caseSensitive, strictSlash
}

// isFastifyReceiverAt reports whether the active lexical declaration of recv at
// siteOffset is a Fastify constructor (`Fastify(...)` / `fastify(...)`) rather
// than an Express or other non-Fastify binding.
func isFastifyReceiverAt(text string, inLiteral []bool, recv string, siteOffset int) bool {
	if recv == "" {
		return false
	}
	scopeBoundsFor := func(pos int) (int, int) {
		depth := 0
		for i := pos - 1; i >= 0; i-- {
			if i < len(inLiteral) && inLiteral[i] {
				continue
			}
			if text[i] == '}' {
				depth++
			} else if text[i] == '{' {
				if depth == 0 {
					if closeB := findMatchingCloseBrace(text, inLiteral, i); closeB >= 0 {
						return i, closeB
					}
					return i, len(text)
				}
				depth--
			}
		}
		return 0, len(text)
	}
	quoted := regexp.QuoteMeta(recv)
	declRE := regexp.MustCompile(`\b(?:const|let|var)\s+` + quoted + `\s*=\s*([^\n;]+)`)
	fastifyRHSRE := regexp.MustCompile(`^(?:[A-Za-z_$][\w$]*\.)?(?:Fastify|fastify)\s*\(`)
	bestPos := -1
	bestIsFastify := false
	for _, m := range declRE.FindAllStringSubmatchIndex(text, -1) {
		if m[0] < len(inLiteral) && inLiteral[m[0]] {
			continue
		}
		sStart, sEnd := scopeBoundsFor(m[0])
		if m[0] < siteOffset && siteOffset >= sStart && siteOffset <= sEnd && m[0] > bestPos {
			bestPos = m[0]
			rhs := strings.TrimSpace(text[m[2]:m[3]])
			bestIsFastify = fastifyRHSRE.MatchString(rhs)
		}
	}
	return bestIsFastify
}

// findFastifyInstanceNames collects variable names constructed via
// `const/let/var <name> = [pkg.]Fastify(...)` or `fastify(...)`.
func findFastifyInstanceNames(text string, inLiteral []bool) map[string]bool {
	re := regexp.MustCompile(`\b(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=\s*(?:[A-Za-z_$][\w$]*\.)?(?:Fastify|fastify)\s*\(`)
	var out map[string]bool
	for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
		if len(m) < 4 || m[2] < 0 || (m[0] < len(inLiteral) && inLiteral[m[0]]) {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[text[m[2]:m[3]]] = true
	}
	return out
}

// parseJSObjectBoolProp scans a top-level JS object literal with last-write-wins
// semantics for boolean property `targetKey`. Any later spread (`...opts`) or
// dynamic assignment resets the property to unknown.
func parseJSObjectBoolProp(optArg, targetKey string) (val bool, known bool) {
	if !isSingleBalancedJSObjectLiteral(optArg) {
		return false, false
	}
	inner := strings.TrimSpace(optArg[1 : len(optArg)-1])
	for _, prop := range splitTopLevelComma(inner) {
		prop = strings.TrimSpace(prop)
		if prop == "" {
			continue
		}
		if strings.HasPrefix(prop, "...") {
			val = false
			known = false
			continue
		}
		if isJSAccessorForKey(prop, targetKey) {
			val = false
			known = false
			continue
		}
		colon := strings.IndexByte(prop, ':')
		if colon < 0 {
			if jsObjectKeyMatches(prop, targetKey) {
				val = false
				known = false
			}
			continue
		}
		key := strings.TrimSpace(prop[:colon])
		if jsObjectKeyMatches(key, targetKey) {
			rawVal := strings.TrimSpace(prop[colon+1:])
			switch rawVal {
			case "false":
				val = false
				known = true
			case "true":
				val = true
				known = true
			default:
				val = false
				known = false
			}
		}
	}
	return val, known
}

// fastifyRouteDisablesHead reports whether a Fastify route registration opts
// out of automatic sibling HEAD route generation via `{ exposeHeadRoute: false }`
// or an instance-scoped `const <recv> = Fastify({ exposeHeadRoutes: false })`.
func fastifyRouteDisablesHead(text string, inLiteral []bool, afterQuotePos int, receiverName string, siteOffset int) bool {
	if args, ok := scanBalancedCallArgs(text, afterQuotePos); ok {
		segs := splitTopLevelComma(args)
		if len(segs) >= 2 {
			if val, known := parseJSObjectBoolProp(strings.TrimSpace(segs[1]), "exposeHeadRoute"); known {
				return !val
			}
		}
	}
	if receiverName != "" {
		scopeBoundsFor := func(pos int) (int, int) {
			depth := 0
			for i := pos - 1; i >= 0; i-- {
				if i < len(inLiteral) && inLiteral[i] {
					continue
				}
				if text[i] == '}' {
					depth++
				} else if text[i] == '{' {
					if depth == 0 {
						if closeB := findMatchingCloseBrace(text, inLiteral, i); closeB >= 0 {
							return i, closeB
						}
						return i, len(text)
					}
					depth--
				}
			}
			return 0, len(text)
		}
		quoted := regexp.QuoteMeta(receiverName)
		instRE := regexp.MustCompile(`\b(?:const|let|var)\s+` + quoted + `\s*=\s*(?:[A-Za-z_$][\w$]*\.)?(?:Fastify|fastify)\s*\(`)
		bestDeclPos := -1
		bestDisables := false
		foundPreceding := false
		for _, loc := range instRE.FindAllStringIndex(text, -1) {
			if loc[0] < len(inLiteral) && inLiteral[loc[0]] {
				continue
			}
			sStart, sEnd := scopeBoundsFor(loc[0])
			if siteOffset < sStart || siteOffset > sEnd {
				continue
			}
			disables := false
			if ctorArgs, ok := scanBalancedCallArgs(text, loc[1]); ok {
				segs := splitTopLevelComma(ctorArgs)
				if len(segs) >= 1 {
					if val, known := parseJSObjectBoolProp(strings.TrimSpace(segs[0]), "exposeHeadRoutes"); known {
						disables = !val
					}
				}
			}
			if loc[0] < siteOffset {
				if !foundPreceding || loc[0] > bestDeclPos {
					foundPreceding = true
					bestDeclPos = loc[0]
					bestDisables = disables
				}
			} else if !foundPreceding && sStart == 0 && sEnd == len(text) && bestDeclPos < 0 {
				bestDeclPos = loc[0]
				bestDisables = disables
			}
		}
		if bestDeclPos >= 0 {
			return bestDisables
		}
	}
	return false
}

// scanQuotedLiteralEnd scans from the opening quote at openPos to one byte past
// the matching closing delimiter, respecting backslash escapes (except in Go
// raw backtick literals) and skipping nested `${...}` / `{...}` replacement
// expressions in JS/TS template literals and Python f-strings. Returns -1 if unterminated.
func scanQuotedLiteralEnd(text string, openPos int, normLang string) int {
	if openPos < 0 || openPos >= len(text) {
		return -1
	}
	q := text[openPos]
	rawBacktick := normLang == "go" && q == '`'
	jsTpl := (normLang == "javascript" || normLang == "typescript") && q == '`'
	pyFStr := normLang == "python" && isPythonFStringPrefix(text, openPos)
	for i := openPos + 1; i < len(text); i++ {
		if !rawBacktick && text[i] == '\\' && i+1 < len(text) {
			i++
			continue
		}
		if jsTpl && text[i] == '$' && i+1 < len(text) && text[i+1] == '{' {
			if closeIdx := findMatchingExprBrace(text, i+1, true); closeIdx > i+1 {
				i = closeIdx
				continue
			}
		}
		if pyFStr && text[i] == '{' {
			if i+1 < len(text) && text[i+1] == '{' {
				i++
				continue
			}
			if closeIdx := findMatchingExprBrace(text, i, false); closeIdx > i {
				i = closeIdx
				continue
			}
		}
		if text[i] == q {
			return i + 1
		}
	}
	return -1
}
