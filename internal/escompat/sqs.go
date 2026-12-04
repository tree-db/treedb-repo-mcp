package escompat

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/store"
)

// SQSNodeKind identifies an AST node in a parsed simple_query_string expression.
type SQSNodeKind int

const (
	SQSNodeTerm SQSNodeKind = iota
	SQSNodePhrase
	SQSNodeNot
	SQSNodeAnd
	SQSNodeOr
)

// SQSPhrase represents an extracted phrase clause with optional slop.
type SQSPhrase struct {
	Text string
	Slop int
}

// SQSNode is a node in the recursive-descent simple_query_string AST.
type SQSNode struct {
	Kind     SQSNodeKind
	Text     string
	Slop     int
	Child    *SQSNode
	Children []*SQSNode
}

// SQSQuery holds a parsed simple_query_string query alongside its options.
type SQSQuery struct {
	Raw             string
	DefaultOperator string // "or" or "and"
	Fields          []string
	Root            *SQSNode
}

type sqsTokKind int

const (
	sqsTokEOF sqsTokKind = iota
	sqsTokLParen
	sqsTokRParen
	sqsTokPlus
	sqsTokPipe
	sqsTokMinus
	sqsTokTerm
	sqsTokPhrase
)

type sqsToken struct {
	kind sqsTokKind
	text string
	slop int
}

func tokenizeSQS(input string) ([]sqsToken, error) {
	var toks []sqsToken
	n := len(input)
	i := 0
	for i < n {
		c := input[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		switch c {
		case '(':
			toks = append(toks, sqsToken{kind: sqsTokLParen, text: "("})
			i++
		case ')':
			toks = append(toks, sqsToken{kind: sqsTokRParen, text: ")"})
			i++
		case '|':
			toks = append(toks, sqsToken{kind: sqsTokPipe, text: "|"})
			i++
		case '+':
			toks = append(toks, sqsToken{kind: sqsTokPlus, text: "+"})
			i++
		case '-':
			// Leading '-' before term, phrase, or '(' acts as NOT operator.
			// Standalone '-' followed by whitespace/EOF is ignored or treated as literal.
			if i+1 < n && !unicode.IsSpace(rune(input[i+1])) && input[i+1] != ')' && input[i+1] != '|' {
				toks = append(toks, sqsToken{kind: sqsTokMinus, text: "-"})
				i++
			} else {
				i++
			}
		case '"':
			i++ // skip opening quote
			var b strings.Builder
			closed := false
			for i < n {
				ch := input[i]
				if ch == '\\' && i+1 < n {
					next := input[i+1]
					if next == '"' || next == '\\' {
						b.WriteByte(next)
						i += 2
						continue
					}
				}
				if ch == '"' {
					closed = true
					i++
					break
				}
				b.WriteByte(ch)
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated phrase quote in simple_query_string")
			}
			slop := 0
			if i < n && input[i] == '~' {
				i++
				start := i
				for i < n && input[i] >= '0' && input[i] <= '9' {
					i++
				}
				if i == start {
					return nil, fmt.Errorf("invalid phrase slop after '~' in simple_query_string")
				}
				v, err := strconv.Atoi(input[start:i])
				if err != nil || v < 0 {
					return nil, fmt.Errorf("invalid phrase slop %q in simple_query_string", input[start:i])
				}
				slop = v
			}
			phrase := strings.TrimSpace(b.String())
			if phrase != "" {
				toks = append(toks, sqsToken{kind: sqsTokPhrase, text: phrase, slop: slop})
			}
		default:
			start := i
			for i < n {
				ch := input[i]
				if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' ||
					ch == '(' || ch == ')' || ch == '|' || ch == '"' {
					break
				}
				i++
			}
			term := strings.TrimSpace(input[start:i])
			if term != "" {
				toks = append(toks, sqsToken{kind: sqsTokTerm, text: term})
			}
		}
	}
	toks = append(toks, sqsToken{kind: sqsTokEOF})
	return toks, nil
}

type sqsParser struct {
	toks      []sqsToken
	pos       int
	defaultOp string // "or" or "and"
}

func (p *sqsParser) peek() sqsToken {
	if p.pos >= len(p.toks) {
		return sqsToken{kind: sqsTokEOF}
	}
	return p.toks[p.pos]
}

func (p *sqsParser) next() sqsToken {
	tok := p.peek()
	if p.pos < len(p.toks) {
		p.pos++
	}
	return tok
}

// ParseSimpleQueryString parses an Elasticsearch simple_query_string expression
// supporting +, |, -, "phrase", "phrase"~N, (...), and default_operator ("or"|"and").
func ParseSimpleQueryString(raw, defaultOp string, fields []string) (*SQSQuery, error) {
	op := strings.ToLower(strings.TrimSpace(defaultOp))
	if op == "" {
		op = "or"
	}
	if op != "or" && op != "and" {
		return nil, fmt.Errorf("unsupported simple_query_string default_operator %q (want \"or\" or \"and\")", defaultOp)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return &SQSQuery{
			Raw:             raw,
			DefaultOperator: op,
			Fields:          fields,
			Root:            nil,
		}, nil
	}
	toks, err := tokenizeSQS(trimmed)
	if err != nil {
		return nil, err
	}
	p := &sqsParser{
		toks:      toks,
		defaultOp: op,
	}
	root, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != sqsTokEOF {
		return nil, fmt.Errorf("unexpected token %q in simple_query_string", p.peek().text)
	}
	return &SQSQuery{
		Raw:             raw,
		DefaultOperator: op,
		Fields:          fields,
		Root:            root,
	}, nil
}

func (p *sqsParser) startsPrimary(k sqsTokKind) bool {
	switch k {
	case sqsTokTerm, sqsTokPhrase, sqsTokLParen, sqsTokMinus, sqsTokPlus:
		return true
	default:
		return false
	}
}

func (p *sqsParser) parseOr() (*SQSNode, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	children := []*SQSNode{left}
	for {
		k := p.peek().kind
		if k == sqsTokPipe {
			p.next()
			right, err := p.parseAnd()
			if err != nil {
				return nil, err
			}
			children = append(children, right)
			continue
		}
		if p.defaultOp == "or" && p.startsPrimary(k) && k != sqsTokMinus && k != sqsTokPlus {
			right, err := p.parseAnd()
			if err != nil {
				return nil, err
			}
			children = append(children, right)
			continue
		}
		break
	}
	if len(children) == 1 {
		return children[0], nil
	}
	return &SQSNode{Kind: SQSNodeOr, Children: children}, nil
}

func (p *sqsParser) parseAnd() (*SQSNode, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	children := []*SQSNode{left}
	for {
		k := p.peek().kind
		if k == sqsTokPlus {
			p.next()
			right, err := p.parseUnary()
			if err != nil {
				return nil, err
			}
			children = append(children, right)
			continue
		}
		// Negated terms (-foo) bind with AND even when default_operator is "or"
		// (so "alpha -beta" means alpha AND NOT beta).
		if k == sqsTokMinus {
			right, err := p.parseUnary()
			if err != nil {
				return nil, err
			}
			children = append(children, right)
			continue
		}
		if p.defaultOp == "and" && p.startsPrimary(k) {
			right, err := p.parseUnary()
			if err != nil {
				return nil, err
			}
			children = append(children, right)
			continue
		}
		break
	}
	if len(children) == 1 {
		return children[0], nil
	}
	return &SQSNode{Kind: SQSNodeAnd, Children: children}, nil
}

func (p *sqsParser) parseUnary() (*SQSNode, error) {
	tok := p.peek()
	switch tok.kind {
	case sqsTokMinus:
		p.next()
		child, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return &SQSNode{Kind: SQSNodeNot, Child: child}, nil
	case sqsTokPlus:
		p.next()
		return p.parseUnary()
	case sqsTokLParen:
		p.next()
		inner, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		if p.peek().kind != sqsTokRParen {
			return nil, fmt.Errorf("missing closing ')' in simple_query_string")
		}
		p.next()
		return inner, nil
	case sqsTokPhrase:
		p.next()
		return &SQSNode{Kind: SQSNodePhrase, Text: tok.text, Slop: tok.slop}, nil
	case sqsTokTerm:
		p.next()
		return &SQSNode{Kind: SQSNodeTerm, Text: tok.text}, nil
	default:
		return nil, fmt.Errorf("unexpected token %q in simple_query_string", tok.text)
	}
}

// PositiveTerms returns all positive (non-negated) terms and phrase texts
// suitable for candidate retrieval.
func (q *SQSQuery) PositiveTerms() []string {
	if q == nil || q.Root == nil {
		return nil
	}
	var out []string
	collectPositiveTerms(q.Root, false, &out)
	return out
}

func collectPositiveTerms(n *SQSNode, negated bool, out *[]string) {
	if n == nil {
		return
	}
	switch n.Kind {
	case SQSNodeNot:
		collectPositiveTerms(n.Child, !negated, out)
	case SQSNodeTerm:
		if !negated && n.Text != "" {
			*out = append(*out, n.Text)
		}
	case SQSNodePhrase:
		if !negated && n.Text != "" {
			*out = append(*out, n.Text)
		}
	case SQSNodeAnd, SQSNodeOr:
		for _, c := range n.Children {
			collectPositiveTerms(c, negated, out)
		}
	}
}

// PositiveQuery joins positive terms into a lexical search query string for
// TreeDB BM25F candidate retrieval.
func (q *SQSQuery) PositiveQuery() string {
	return strings.Join(q.PositiveTerms(), " ")
}

// HasOr reports whether the AST contains any OR disjunction.
func (q *SQSQuery) HasOr() bool {
	if q == nil || q.Root == nil {
		return false
	}
	return nodeHasOr(q.Root)
}

func nodeHasOr(n *SQSNode) bool {
	if n == nil {
		return false
	}
	if n.Kind == SQSNodeOr {
		return true
	}
	if n.Child != nil && nodeHasOr(n.Child) {
		return true
	}
	for _, c := range n.Children {
		if nodeHasOr(c) {
			return true
		}
	}
	return false
}

// SinglePhrase returns the phrase and slop if the entire query is a single
// positive phrase node.
func (q *SQSQuery) SinglePhrase() (SQSPhrase, bool) {
	if q == nil || q.Root == nil {
		return SQSPhrase{}, false
	}
	if q.Root.Kind == SQSNodePhrase {
		return SQSPhrase{Text: q.Root.Text, Slop: q.Root.Slop}, true
	}
	return SQSPhrase{}, false
}

// Matches evaluates the parsed simple_query_string AST against document text.
func (q *SQSQuery) Matches(text string) bool {
	if q == nil || q.Root == nil {
		return true
	}
	docToks := tokenizeForMatch(text)
	tokSet := make(map[string]struct{}, len(docToks))
	for _, t := range docToks {
		tokSet[t] = struct{}{}
	}
	return evalSQSNode(q.Root, docToks, tokSet)
}

func evalSQSNode(n *SQSNode, docToks []string, tokSet map[string]struct{}) bool {
	if n == nil {
		return true
	}
	switch n.Kind {
	case SQSNodeTerm:
		qToks := tokenizeForMatch(n.Text)
		if len(qToks) == 0 {
			return true
		}
		for _, qt := range qToks {
			if _, ok := tokSet[qt]; !ok {
				return false
			}
		}
		return true
	case SQSNodePhrase:
		return matchPhraseWithSlop(docToks, n.Text, n.Slop)
	case SQSNodeNot:
		return !evalSQSNode(n.Child, docToks, tokSet)
	case SQSNodeAnd:
		for _, c := range n.Children {
			if !evalSQSNode(c, docToks, tokSet) {
				return false
			}
		}
		return true
	case SQSNodeOr:
		for _, c := range n.Children {
			if evalSQSNode(c, docToks, tokSet) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// tokenizeForMatch splits text into lowercase alphanumeric tokens, splitting on
// punctuation, whitespace, and underscores (aligned with code/text token matching).
func tokenizeForMatch(s string) []string {
	if toks, err := collections.AnalyzeTextWithOptions(store.TextAnalyzer, store.TextAnalyzerOptions(), s); err == nil {
		out := make([]string, 0, len(toks))
		for _, tok := range toks {
			if tok.Term != "" {
				out = append(out, tok.Term)
			}
		}
		return out
	}
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(unicode.ToLower(r))
		} else {
			flush()
		}
	}
	flush()
	return out
}

// matchPhraseWithSlop reports whether phrase tokens appear in docToks in order
// with total intervening token gap <= slop.
func matchPhraseWithSlop(docToks []string, phrase string, slop int) bool {
	pToks := tokenizeForMatch(phrase)
	if len(pToks) == 0 {
		return true
	}
	if slop < 0 {
		slop = 0
	}
	if len(pToks) == 1 {
		for _, dt := range docToks {
			if dt == pToks[0] {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(docToks); i++ {
		if docToks[i] != pToks[0] {
			continue
		}
		if matchPhraseFrom(docToks, pToks, i, 1, slop) {
			return true
		}
	}
	return false
}

func matchPhraseFrom(docToks, pToks []string, prevDocIdx, pIdx, remSlop int) bool {
	if pIdx >= len(pToks) {
		return true
	}
	maxNext := prevDocIdx + 1 + remSlop
	if maxNext >= len(docToks) {
		maxNext = len(docToks) - 1
	}
	for j := prevDocIdx + 1; j <= maxNext; j++ {
		if docToks[j] == pToks[pIdx] {
			gap := j - prevDocIdx - 1
			if matchPhraseFrom(docToks, pToks, j, pIdx+1, remSlop-gap) {
				return true
			}
		}
	}
	return false
}

// CanMatchWithoutPositive reports whether q can match a document containing no
// positive terms (for example, "alpha | -beta" or "-beta").
func (q *SQSQuery) CanMatchWithoutPositive() bool {
	if q == nil || q.Root == nil {
		return true
	}
	return q.Matches("")
}
