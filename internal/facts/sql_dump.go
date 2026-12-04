package facts

import (
	"context"
	"fmt"
	"strings"
)

type sqlTokenKind int

const (
	sqlTokIdent sqlTokenKind = iota
	sqlTokString
	sqlTokNumber
	sqlTokPunct
)

type sqlToken struct {
	kind sqlTokenKind
	text string
}

// readSQLDump parses safe SQLite/MySQL/PostgreSQL .sql dumps in pure Go.
// It supports INSERT INTO ... VALUES (...) and PostgreSQL COPY ... FROM stdin
// blocks while explicitly rejecting ATTACH, DETACH, PRAGMA, VACUUM, and
// COPY ... TO/FROM PROGRAM statements.
func readSQLDump(ctx context.Context, data []byte, tableFilter, keyColumn string, emit func(Row) error) error {
	src := stripUTF8BOM(string(data))
	n := len(src)
	pos := 0
	rowNum := 0
	tableCols := make(map[string][]string)

	for pos < n {
		if rowNum&63 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		stmt, nextPos, ok := nextSQLStatement(src, pos)
		pos = nextPos
		if !ok {
			break
		}
		toks := tokenizeSQL(stmt)
		if len(toks) == 0 {
			continue
		}
		first := strings.ToUpper(toks[0].text)
		switch first {
		case "ATTACH", "DETACH", "PRAGMA", "VACUUM":
			return fmt.Errorf("%w: %s is not permitted in facts SQL dumps", ErrUnsafeSQL, first)

		case "COPY":
			if containsCopyProgram(toks) {
				return fmt.Errorf("%w: COPY ... PROGRAM is not permitted in facts SQL dumps", ErrUnsafeSQL)
			}
			tbl, cols, isFromStdin := parseCopyFromStdinHeader(toks)
			if !isFromStdin {
				continue
			}
			// Advance pos past optional trailing spaces and the line break after ';'
			for pos < n && (src[pos] == ' ' || src[pos] == '\t') {
				pos++
			}
			if pos < n && src[pos] == '\r' {
				pos++
			}
			if pos < n && src[pos] == '\n' {
				pos++
			}
			if len(cols) == 0 {
				cols = tableCols[strings.ToLower(baseTableName(tbl))]
			}
			wantTable := matchesTableFilter(tbl, tableFilter)
			for pos < n {
				if rowNum&63 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				lineEnd := strings.IndexByte(src[pos:], '\n')
				var line string
				if lineEnd < 0 {
					line = src[pos:]
					pos = n
				} else {
					line = src[pos : pos+lineEnd]
					pos += lineEnd + 1
				}
				line = strings.TrimSuffix(line, "\r")
				if line == `\.` {
					break
				}
				if !wantTable || line == "" {
					continue
				}
				parts := strings.Split(line, "\t")
				fields := make([]Field, 0, len(parts))
				for i, raw := range parts {
					if raw == `\N` {
						continue
					}
					val := strings.TrimSpace(unescapePGCopyField(raw))
					if val == "" {
						continue
					}
					var attr string
					if i < len(cols) {
						attr = cols[i]
					} else {
						attr = normalizeHeaderName("", i)
					}
					fields = append(fields, Field{Attr: attr, Value: val})
				}
				if len(fields) == 0 {
					continue
				}
				rowNum++
				subj := resolveSubjectID(fields, keyColumn, rowNum)
				if strings.TrimSpace(tableFilter) == "" && tbl != "" {
					subj = baseTableName(tbl) + ":" + subj
				}
				row := Row{
					RowNum:    rowNum,
					SubjectID: subj,
					Fields:    fields,
				}
				if err := emit(row); err != nil {
					return err
				}
			}

		case "CREATE":
			if tbl, cols, ok := parseCreateTableColumns(toks); ok && len(cols) > 0 {
				tableCols[strings.ToLower(baseTableName(tbl))] = cols
			}

		case "INSERT":
			tbl, cols, tuples, ok, pErr := parseInsertStatement(toks)
			if pErr != nil {
				return pErr
			}
			if !ok || !matchesTableFilter(tbl, tableFilter) {
				continue
			}
			if len(cols) == 0 {
				cols = tableCols[strings.ToLower(baseTableName(tbl))]
			}
			for _, tup := range tuples {
				if rowNum&63 == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				fields := make([]Field, 0, len(tup))
				for i, cell := range tup {
					if !cell.valid {
						continue
					}
					val := strings.TrimSpace(cell.val)
					if val == "" {
						continue
					}
					var attr string
					if i < len(cols) {
						attr = cols[i]
					} else {
						attr = normalizeHeaderName("", i)
					}
					fields = append(fields, Field{Attr: attr, Value: val})
				}
				if len(fields) == 0 {
					continue
				}
				rowNum++
				subj := resolveSubjectID(fields, keyColumn, rowNum)
				if strings.TrimSpace(tableFilter) == "" && tbl != "" {
					subj = baseTableName(tbl) + ":" + subj
				}
				row := Row{
					RowNum:    rowNum,
					SubjectID: subj,
					Fields:    fields,
				}
				if err := emit(row); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// nextSQLStatement extracts the next ';'-terminated SQL statement starting at
// pos, properly skipping quotes and SQL comments (-- and /* ... */).
func nextSQLStatement(src string, pos int) (stmt string, nextPos int, ok bool) {
	n := len(src)
	// Skip leading whitespace and comments.
	for pos < n {
		c := src[pos]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			pos++
			continue
		}
		if c == '-' && pos+1 < n && src[pos+1] == '-' {
			pos += 2
			for pos < n && src[pos] != '\n' {
				pos++
			}
			continue
		}
		if c == '/' && pos+1 < n && src[pos+1] == '*' {
			pos += 2
			for pos+1 < n && !(src[pos] == '*' && src[pos+1] == '/') {
				pos++
			}
			if pos+1 < n {
				pos += 2
			} else {
				pos = n
			}
			continue
		}
		break
	}
	if pos >= n {
		return "", n, false
	}

	start := pos
	inSingle := false
	inEscapeSingle := false
	inDouble := false
	inBacktick := false
	for pos < n {
		c := src[pos]
		if inSingle {
			if c == '\'' {
				if pos+1 < n && src[pos+1] == '\'' {
					pos += 2
					continue
				}
				inSingle = false
				inEscapeSingle = false
			} else if inEscapeSingle && c == '\\' && pos+1 < n {
				pos += 2
				continue
			}
			pos++
			continue
		}
		if inDouble {
			if c == '"' {
				if pos+1 < n && src[pos+1] == '"' {
					pos += 2
					continue
				}
				inDouble = false
			}
			pos++
			continue
		}
		if inBacktick {
			if c == '`' {
				inBacktick = false
			}
			pos++
			continue
		}
		if c == '-' && pos+1 < n && src[pos+1] == '-' {
			pos += 2
			for pos < n && src[pos] != '\n' {
				pos++
			}
			continue
		}
		if c == '/' && pos+1 < n && src[pos+1] == '*' {
			pos += 2
			for pos+1 < n && !(src[pos] == '*' && src[pos+1] == '/') {
				pos++
			}
			if pos+1 < n {
				pos += 2
			} else {
				pos = n
			}
			continue
		}
		switch c {
		case 'E', 'e':
			if pos+1 < n && src[pos+1] == '\'' {
				inSingle = true
				inEscapeSingle = true
				pos += 2
				continue
			}
			pos++
		case '\'':
			inSingle = true
			inEscapeSingle = false
			pos++
		case '"':
			inDouble = true
			pos++
		case '`':
			inBacktick = true
			pos++
		case ';':
			return src[start:pos], pos + 1, true
		default:
			pos++
		}
	}
	return src[start:n], n, true
}

func tokenizeSQL(stmt string) []sqlToken {
	var toks []sqlToken
	n := len(stmt)
	i := 0
	for i < n {
		c := stmt[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '-' && i+1 < n && stmt[i+1] == '-' {
			i += 2
			for i < n && stmt[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && stmt[i+1] == '*' {
			i += 2
			for i+1 < n && !(stmt[i] == '*' && stmt[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			continue
		}
		// PostgreSQL escape string literal E'...' decodes backslash escapes.
		if (c == 'E' || c == 'e') && i+1 < n && stmt[i+1] == '\'' {
			i += 2
			var sb strings.Builder
			closed := false
			for i < n {
				if stmt[i] == '\'' {
					if i+1 < n && stmt[i+1] == '\'' {
						sb.WriteByte('\'')
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				if stmt[i] == '\\' && i+1 < n {
					next := stmt[i+1]
					switch next {
					case 'n':
						sb.WriteByte('\n')
					case 'r':
						sb.WriteByte('\r')
					case 't':
						sb.WriteByte('\t')
					case '\\', '\'', '"':
						sb.WriteByte(next)
					default:
						sb.WriteByte('\\')
						sb.WriteByte(next)
					}
					i += 2
					continue
				}
				sb.WriteByte(stmt[i])
				i++
			}
			if !closed {
				toks = append(toks, sqlToken{kind: sqlTokPunct, text: "UNCLOSED_STRING"})
			} else {
				toks = append(toks, sqlToken{kind: sqlTokString, text: sb.String()})
			}
			continue
		}
		// Standard SQL / SQLite / PostgreSQL standard_conforming_strings literal:
		// backslashes are literal and '' escapes a single quote.
		if c == '\'' {
			i++
			var sb strings.Builder
			closed := false
			for i < n {
				if stmt[i] == '\'' {
					if i+1 < n && stmt[i+1] == '\'' {
						sb.WriteByte('\'')
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				sb.WriteByte(stmt[i])
				i++
			}
			if !closed {
				toks = append(toks, sqlToken{kind: sqlTokPunct, text: "UNCLOSED_STRING"})
			} else {
				toks = append(toks, sqlToken{kind: sqlTokString, text: sb.String()})
			}
			continue
		}
		if c == '"' || c == '`' {
			quote := c
			i++
			var sb strings.Builder
			for i < n {
				if stmt[i] == quote {
					if i+1 < n && stmt[i+1] == quote {
						sb.WriteByte(quote)
						i += 2
						continue
					}
					i++
					break
				}
				sb.WriteByte(stmt[i])
				i++
			}
			toks = append(toks, sqlToken{kind: sqlTokIdent, text: sb.String()})
			continue
		}
		if c == '(' || c == ')' || c == ',' || c == '.' || c == ';' {
			toks = append(toks, sqlToken{kind: sqlTokPunct, text: string(c)})
			i++
			continue
		}
		if (c >= '0' && c <= '9') || ((c == '-' || c == '+') && i+1 < n && stmt[i+1] >= '0' && stmt[i+1] <= '9') {
			start := i
			i++
			for i < n && (isSQLNumChar(stmt[i]) || ((stmt[i] == '+' || stmt[i] == '-') && i > start && (stmt[i-1] == 'e' || stmt[i-1] == 'E'))) {
				i++
			}
			toks = append(toks, sqlToken{kind: sqlTokNumber, text: stmt[start:i]})
			continue
		}
		if isSQLIdentStart(c) {
			start := i
			i++
			for i < n && isSQLIdentPart(stmt[i]) {
				i++
			}
			toks = append(toks, sqlToken{kind: sqlTokIdent, text: stmt[start:i]})
			continue
		}
		i++
	}
	return toks
}

func isSQLNumChar(c byte) bool {
	return (c >= '0' && c <= '9') || c == '.' || c == 'e' || c == 'E'
}

func isSQLIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
}

func isSQLIdentPart(c byte) bool {
	return isSQLIdentStart(c) || (c >= '0' && c <= '9')
}

func containsCopyProgram(toks []sqlToken) bool {
	for i := 1; i+1 < len(toks); i++ {
		if toks[i].kind != sqlTokIdent || toks[i+1].kind != sqlTokIdent {
			continue
		}
		a := strings.ToUpper(toks[i].text)
		b := strings.ToUpper(toks[i+1].text)
		if (a == "TO" || a == "FROM") && b == "PROGRAM" {
			return true
		}
	}
	return false
}

func parseTableRef(toks []sqlToken, i int) (string, int, bool) {
	if i >= len(toks) || toks[i].kind != sqlTokIdent {
		return "", i, false
	}
	name := toks[i].text
	i++
	if i+1 < len(toks) && toks[i].kind == sqlTokPunct && toks[i].text == "." && toks[i+1].kind == sqlTokIdent {
		name = name + "." + toks[i+1].text
		i += 2
	}
	return name, i, true
}

func baseTableName(tbl string) string {
	if idx := strings.LastIndexByte(tbl, '.'); idx >= 0 {
		return tbl[idx+1:]
	}
	return tbl
}

func matchesTableFilter(tbl, filter string) bool {
	f := strings.TrimSpace(filter)
	if f == "" {
		return true
	}
	return strings.EqualFold(tbl, f) || strings.EqualFold(baseTableName(tbl), f)
}

func parseCopyFromStdinHeader(toks []sqlToken) (table string, cols []string, ok bool) {
	i := 1
	tbl, next, hasTbl := parseTableRef(toks, i)
	if !hasTbl {
		return "", nil, false
	}
	i = next
	if i < len(toks) && toks[i].kind == sqlTokPunct && toks[i].text == "(" {
		i++
		for i < len(toks) && !(toks[i].kind == sqlTokPunct && toks[i].text == ")") {
			if toks[i].kind == sqlTokIdent {
				cols = append(cols, toks[i].text)
			}
			i++
		}
		if i < len(toks) && toks[i].text == ")" {
			i++
		}
	}
	if i+1 < len(toks) &&
		toks[i].kind == sqlTokIdent && strings.EqualFold(toks[i].text, "FROM") &&
		toks[i+1].kind == sqlTokIdent && strings.EqualFold(toks[i+1].text, "STDIN") {
		return tbl, cols, true
	}
	return "", nil, false
}

func parseCreateTableColumns(toks []sqlToken) (table string, cols []string, ok bool) {
	i := 1
	// Skip optional TEMP / TEMPORARY
	if i < len(toks) && toks[i].kind == sqlTokIdent &&
		(strings.EqualFold(toks[i].text, "TEMP") || strings.EqualFold(toks[i].text, "TEMPORARY")) {
		i++
	}
	if i >= len(toks) || toks[i].kind != sqlTokIdent || !strings.EqualFold(toks[i].text, "TABLE") {
		return "", nil, false
	}
	i++
	// Skip optional IF NOT EXISTS
	if i+2 < len(toks) &&
		strings.EqualFold(toks[i].text, "IF") &&
		strings.EqualFold(toks[i+1].text, "NOT") &&
		strings.EqualFold(toks[i+2].text, "EXISTS") {
		i += 3
	}
	tbl, next, hasTbl := parseTableRef(toks, i)
	if !hasTbl {
		return "", nil, false
	}
	i = next
	if i >= len(toks) || toks[i].kind != sqlTokPunct || toks[i].text != "(" {
		return "", nil, false
	}
	i++
	depth := 1
	expectCol := true
	for i < len(toks) && depth > 0 {
		t := toks[i]
		if t.kind == sqlTokPunct {
			switch t.text {
			case "(":
				depth++
			case ")":
				depth--
			case ",":
				if depth == 1 {
					expectCol = true
				}
			}
			i++
			continue
		}
		if depth == 1 && expectCol {
			expectCol = false
			if t.kind == sqlTokIdent {
				up := strings.ToUpper(t.text)
				switch up {
				case "PRIMARY", "FOREIGN", "UNIQUE", "CHECK", "CONSTRAINT", "KEY", "INDEX":
				default:
					cols = append(cols, t.text)
				}
			}
		}
		i++
	}
	return tbl, cols, len(cols) > 0
}

type sqlValueCell struct {
	val   string
	valid bool // false for NULL
}

func parseInsertStatement(toks []sqlToken) (table string, cols []string, tuples [][]sqlValueCell, ok bool, err error) {
	for _, t := range toks {
		if t.kind == sqlTokPunct && t.text == "UNCLOSED_STRING" {
			return "", nil, nil, false, fmt.Errorf("facts: malformed SQL INSERT (unclosed string literal)")
		}
	}
	i := 1
	// Skip optional OR REPLACE / OR IGNORE / IGNORE
	if i < len(toks) && toks[i].kind == sqlTokIdent {
		if strings.EqualFold(toks[i].text, "OR") && i+1 < len(toks) {
			i += 2
		} else if strings.EqualFold(toks[i].text, "IGNORE") {
			i++
		}
	}
	if i < len(toks) && toks[i].kind == sqlTokIdent && strings.EqualFold(toks[i].text, "INTO") {
		i++
	}
	tbl, next, hasTbl := parseTableRef(toks, i)
	if !hasTbl {
		return "", nil, nil, false, nil
	}
	i = next
	if i < len(toks) && toks[i].kind == sqlTokPunct && toks[i].text == "(" {
		i++
		for i < len(toks) && !(toks[i].kind == sqlTokPunct && toks[i].text == ")") {
			if toks[i].kind == sqlTokIdent {
				cols = append(cols, toks[i].text)
			}
			i++
		}
		if i < len(toks) && toks[i].text == ")" {
			i++
		}
	}
	if i >= len(toks) || toks[i].kind != sqlTokIdent || !strings.EqualFold(toks[i].text, "VALUES") {
		return "", nil, nil, false, nil
	}
	i++
	for i < len(toks) {
		if toks[i].kind == sqlTokPunct && toks[i].text == "," {
			i++
			continue
		}
		if toks[i].kind != sqlTokPunct || toks[i].text != "(" {
			break
		}
		i++
		var tup []sqlValueCell
		for i < len(toks) && !(toks[i].kind == sqlTokPunct && toks[i].text == ")") {
			if toks[i].kind == sqlTokPunct && toks[i].text == "," {
				i++
				continue
			}
			t := toks[i]
			switch t.kind {
			case sqlTokString:
				tup = append(tup, sqlValueCell{val: t.text, valid: true})
			case sqlTokNumber:
				tup = append(tup, sqlValueCell{val: t.text, valid: true})
			case sqlTokIdent:
				if strings.EqualFold(t.text, "NULL") {
					tup = append(tup, sqlValueCell{valid: false})
				} else {
					tup = append(tup, sqlValueCell{val: t.text, valid: true})
				}
			}
			i++
		}
		if i >= len(toks) || toks[i].kind != sqlTokPunct || toks[i].text != ")" {
			return tbl, cols, nil, false, fmt.Errorf("facts: malformed SQL INSERT tuple (missing closing ')')")
		}
		i++
		if len(tup) > 0 {
			tuples = append(tuples, tup)
		}
	}
	return tbl, cols, tuples, len(tuples) > 0, nil
}

func unescapePGCopyField(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			switch s[i] {
			case 't':
				sb.WriteByte('\t')
			case 'n':
				sb.WriteByte('\n')
			case 'r':
				sb.WriteByte('\r')
			case 'b':
				sb.WriteByte('\b')
			case 'f':
				sb.WriteByte('\f')
			case 'v':
				sb.WriteByte('\v')
			case '\\':
				sb.WriteByte('\\')
			default:
				sb.WriteByte(s[i])
			}
			continue
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}
