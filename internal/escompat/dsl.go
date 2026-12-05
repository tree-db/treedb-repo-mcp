package escompat

import (
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

const (
	defaultSearchSize = 10
	maxResultWindow   = 1000
)

// QueryKind identifies a parsed ES query clause type.
type QueryKind string

const (
	QueryMatchAll          QueryKind = "match_all"
	QueryMatch             QueryKind = "match"
	QueryMultiMatch        QueryKind = "multi_match"
	QuerySimpleQueryString QueryKind = "simple_query_string"
	QueryMatchPhrase       QueryKind = "match_phrase"
	QueryTerm              QueryKind = "term"
	QueryTerms             QueryKind = "terms"
	QueryRange             QueryKind = "range"
	QueryPrefix            QueryKind = "prefix"
	QueryBool              QueryKind = "bool"
	QueryKNN               QueryKind = "knn"
	QueryHybrid            QueryKind = "hybrid"
)

// parsedRangeScalar holds pre-parsed numeric/time/string representations of a
// RangeBound endpoint so range post-filtering avoids repeated allocations.
type parsedRangeScalar struct {
	parsed  bool
	hasInt  bool
	i64     int64
	rat     *big.Rat
	hasTime bool
	tm      time.Time
	str     string
	isStr   bool
}

// RangeBound holds optional numeric/string range bounds for a range filter.
type RangeBound struct {
	Field     string
	GT        any
	GTE       any
	LT        any
	LTE       any
	HasGT     bool
	HasGTE    bool
	HasLT     bool
	HasLTE    bool
	parsedGT  parsedRangeScalar
	parsedGTE parsedRangeScalar
	parsedLT  parsedRangeScalar
	parsedLTE parsedRangeScalar
}

// KNNClause holds a parsed knn query (either explicit query_vector or text query).
type KNNClause struct {
	Field         string
	QueryVector   []float32
	Query         string
	K             int
	NumCandidates int
	Filter        *QueryClause
}

// BoolClause holds a parsed single-level bool query.
type BoolClause struct {
	Must                  []*QueryClause
	Should                []*QueryClause
	Filter                []*QueryClause
	MustNot               []*QueryClause
	MinimumShouldMatch    int
	HasMinimumShouldMatch bool
}

// HybridClause holds a parsed hybrid query with fusion="rrf".
type HybridClause struct {
	Fusion  string
	Query   string
	Queries []*QueryClause
	RRFK    int
}

// QueryClause represents one parsed ES query DSL clause.
type QueryClause struct {
	Kind QueryKind

	// Text / match / phrase / prefix / term fields
	Field       string
	Fields      []string
	Query       string
	queryTokens []string
	Operator    string // "or" or "and"
	Slop        int
	Value       any
	Values      []any

	// Structured clauses
	SQS    *SQSQuery
	Range  *RangeBound
	Bool   *BoolClause
	KNN    *KNNClause
	Hybrid *HybridClause
}

// SearchRequest represents a parsed and validated ES /_search request.
type SearchRequest struct {
	Query               *QueryClause
	KNN                 *KNNClause
	RankRRF             bool
	RRFK                int
	From                int
	Size                int
	SizeSet             bool
	TrackTotalHitsSet   bool
	TrackTotalHitsExact bool
	TrackTotalHitsCap   int
	Source              SourceFilter
	Fields              []string
	Highlight           HighlightConfig
	Explain             bool
}

// effectiveExactCountCap returns the maximum number of matching documents to
// count on exact-covered index scans. Omitted or true preserves the full
// maxExactCoveredIndexCountCap (5M); false caps at maxDecodeHits (from+size);
// a positive integer N caps at max(N, maxDecodeHits).
func (r *SearchRequest) effectiveExactCountCap(maxDecodeHits int) int {
	if r == nil || !r.TrackTotalHitsSet || r.TrackTotalHitsExact {
		return maxExactCoveredIndexCountCap
	}
	capVal := r.TrackTotalHitsCap
	if maxDecodeHits > capVal {
		capVal = maxDecodeHits
	}
	if capVal < 1 {
		capVal = 1
	}
	if capVal > maxExactCoveredIndexCountCap {
		capVal = maxExactCoveredIndexCountCap
	}
	return capVal
}

// parseSearchRequest decodes and validates an ES /_search JSON body using
// github.com/buger/jsonparser and internal/jsoncodec (zero encoding/json).
func parseSearchRequest(body []byte) (*SearchRequest, error) {
	req := &SearchRequest{
		Size: defaultSearchSize,
		RRFK: 60,
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || trimmed == "{}" {
		req.Query = &QueryClause{Kind: QueryMatchAll}
		return req, nil
	}
	if !jsoncodec.Valid(body) {
		return nil, fmt.Errorf("malformed JSON in search request")
	}

	var scratch []byte
	err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		k := string(key)
		switch k {
		case "aggs", "aggregations":
			return fmt.Errorf("unsupported feature %q: aggregations are not supported", k)
		case "script", "script_fields", "runtime_mappings":
			return fmt.Errorf("unsupported feature %q: scripting is not supported", k)
		case "scroll", "pit", "search_after":
			return fmt.Errorf("unsupported feature %q: stateful pagination is not supported", k)
		case "percolate", "nested", "has_child", "has_parent":
			return fmt.Errorf("unsupported feature %q", k)
		case "post_filter", "rescore", "collapse", "suggest":
			return fmt.Errorf("unsupported search parameter %q", k)
		case "query":
			if dt == jsonparser.Null {
				return nil
			}
			q, err := parseQueryClause(val, dt, 0)
			if err != nil {
				return err
			}
			req.Query = q
		case "knn":
			if dt == jsonparser.Null {
				return nil
			}
			knn, err := parseTopLevelKNN(val, dt)
			if err != nil {
				return err
			}
			req.KNN = knn
		case "rank":
			if dt == jsonparser.Null {
				return nil
			}
			rrfK, err := parseRankRRF(val, dt)
			if err != nil {
				return err
			}
			req.RankRRF = true
			if rrfK > 0 {
				req.RRFK = rrfK
			}
		case "size":
			v, err := jsoncodec.Int(val, dt)
			if err != nil {
				return fmt.Errorf("invalid size: %w", err)
			}
			if v < 0 {
				return fmt.Errorf("size must be >= 0, got %d", v)
			}
			req.Size = v
			req.SizeSet = true
		case "from":
			v, err := jsoncodec.Int(val, dt)
			if err != nil {
				return fmt.Errorf("invalid from: %w", err)
			}
			if v < 0 {
				return fmt.Errorf("from must be >= 0, got %d", v)
			}
			req.From = v
		case "_source":
			sf, err := parseSourceFilter(val, dt)
			if err != nil {
				return err
			}
			req.Source = sf
		case "fields":
			flds, err := parseRequestedFields(val, dt)
			if err != nil {
				return err
			}
			req.Fields = flds
		case "highlight":
			if dt == jsonparser.Null {
				return nil
			}
			hl, err := parseHighlight(val, dt)
			if err != nil {
				return err
			}
			req.Highlight = hl
		case "explain":
			b, err := jsoncodec.Bool(val, dt)
			if err != nil {
				return fmt.Errorf("invalid explain: %w", err)
			}
			req.Explain = b
		case "track_total_hits":
			switch dt {
			case jsonparser.Null:
				// Treat null as omitted.
			case jsonparser.Boolean:
				b, err := jsoncodec.Bool(val, dt)
				if err != nil {
					return fmt.Errorf("invalid track_total_hits: %w", err)
				}
				req.TrackTotalHitsSet = true
				req.TrackTotalHitsExact = b
				req.TrackTotalHitsCap = 0
			case jsonparser.Number:
				n, err := jsoncodec.Int(val, dt)
				if err != nil || n < 0 {
					return fmt.Errorf("invalid track_total_hits: must be boolean or non-negative integer")
				}
				req.TrackTotalHitsSet = true
				req.TrackTotalHitsExact = false
				req.TrackTotalHitsCap = n
			default:
				return fmt.Errorf("invalid track_total_hits: expected boolean or non-negative integer")
			}
		case "timeout":
			// Accepted harmlessly.
			_ = scratch
		default:
			return fmt.Errorf("unsupported search parameter %q", k)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if err := validateResultWindow(req.From, req.Size, maxResultWindow); err != nil {
		return nil, err
	}
	if req.Query == nil && req.KNN == nil {
		req.Query = &QueryClause{Kind: QueryMatchAll}
	}
	return req, nil
}

// validateResultWindow checks pagination bounds without integer overflow.
func validateResultWindow(from, size, limit int) error {
	if from < 0 || size < 0 {
		return fmt.Errorf("from and size must be non-negative")
	}
	if from > limit || size > limit || from > limit-size {
		return fmt.Errorf("Result window is too large, from + size must be less than or equal to: [%d]", limit)
	}
	return nil
}

func parseSourceFilter(val []byte, dt jsonparser.ValueType) (SourceFilter, error) {
	var sf SourceFilter
	var scratch []byte
	switch dt {
	case jsonparser.Boolean:
		b, err := jsoncodec.Bool(val, dt)
		if err != nil {
			return sf, fmt.Errorf("invalid _source boolean: %w", err)
		}
		sf.Disabled = !b
		return sf, nil
	case jsonparser.String:
		s, err := jsoncodec.String(val, dt, &scratch)
		if err != nil {
			return sf, fmt.Errorf("invalid _source string: %w", err)
		}
		if s != "" {
			sf.Includes = []string{s}
		}
		return sf, nil
	case jsonparser.Array:
		ss, err := jsoncodec.StringSlice(val, dt, &scratch)
		if err != nil {
			return sf, fmt.Errorf("invalid _source array: %w", err)
		}
		sf.Includes = ss
		return sf, nil
	case jsonparser.Object:
		err := jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
			switch string(k) {
			case "includes":
				ss, err := parseStringOrSlice(v, vdt)
				if err != nil {
					return fmt.Errorf("invalid _source.includes: %w", err)
				}
				sf.Includes = ss
			case "excludes":
				ss, err := parseStringOrSlice(v, vdt)
				if err != nil {
					return fmt.Errorf("invalid _source.excludes: %w", err)
				}
				sf.Excludes = ss
			default:
				return fmt.Errorf("unsupported _source option %q", string(k))
			}
			return nil
		})
		return sf, err
	default:
		return sf, fmt.Errorf("invalid _source type %v", dt)
	}
}

func parseStringOrSlice(val []byte, dt jsonparser.ValueType) ([]string, error) {
	var scratch []byte
	switch dt {
	case jsonparser.String:
		s, err := jsoncodec.String(val, dt, &scratch)
		if err != nil {
			return nil, err
		}
		if s == "" {
			return nil, nil
		}
		return []string{s}, nil
	case jsonparser.Array:
		return jsoncodec.StringSlice(val, dt, &scratch)
	default:
		return nil, fmt.Errorf("expected string or array, got %v", dt)
	}
}

func parseRequestedFields(val []byte, dt jsonparser.ValueType) ([]string, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	if dt != jsonparser.Array {
		return nil, fmt.Errorf("fields must be an array")
	}
	var out []string
	var scratch []byte
	err := jsoncodec.DecodeArray(val, func(item []byte, idt jsonparser.ValueType) error {
		switch idt {
		case jsonparser.String:
			s, err := jsoncodec.String(item, idt, &scratch)
			if err != nil {
				return err
			}
			if s != "" {
				out = append(out, s)
			}
		case jsonparser.Object:
			var fName string
			err := jsoncodec.DecodeObject(item, func(k, v []byte, vdt jsonparser.ValueType) error {
				if string(k) == "field" {
					var sErr error
					fName, sErr = jsoncodec.String(v, vdt, &scratch)
					return sErr
				}
				return nil
			})
			if err != nil {
				return err
			}
			if fName != "" {
				out = append(out, fName)
			}
		default:
			return fmt.Errorf("invalid fields entry type %v", idt)
		}
		return nil
	})
	return out, err
}

func parseHighlight(val []byte, dt jsonparser.ValueType) (HighlightConfig, error) {
	if dt != jsonparser.Object {
		return HighlightConfig{}, fmt.Errorf("highlight must be an object")
	}
	hl := HighlightConfig{Enabled: true}
	var scratch []byte
	err := jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
		switch string(k) {
		case "fields":
			if vdt == jsonparser.Object {
				return jsoncodec.DecodeObject(v, func(fk, _ []byte, _ jsonparser.ValueType) error {
					hl.Fields = append(hl.Fields, string(fk))
					return nil
				})
			}
			if vdt == jsonparser.Array {
				return jsoncodec.DecodeArray(v, func(item []byte, idt jsonparser.ValueType) error {
					if idt == jsonparser.Object {
						return jsoncodec.DecodeObject(item, func(fk, _ []byte, _ jsonparser.ValueType) error {
							hl.Fields = append(hl.Fields, string(fk))
							return nil
						})
					}
					if idt == jsonparser.String {
						s, err := jsoncodec.String(item, idt, &scratch)
						if err != nil {
							return err
						}
						hl.Fields = append(hl.Fields, s)
					}
					return nil
				})
			}
		case "pre_tags":
			tags, err := parseStringOrSlice(v, vdt)
			if err != nil {
				return err
			}
			if len(tags) > 0 {
				hl.PreTag = tags[0]
			}
		case "post_tags":
			tags, err := parseStringOrSlice(v, vdt)
			if err != nil {
				return err
			}
			if len(tags) > 0 {
				hl.PostTag = tags[0]
			}
		case "fragment_size":
			n, err := jsoncodec.Int(v, vdt)
			if err != nil {
				return err
			}
			hl.FragmentSize = n
		}
		return nil
	})
	return hl, err
}

func parseRankRRF(val []byte, dt jsonparser.ValueType) (int, error) {
	if dt != jsonparser.Object {
		return 0, fmt.Errorf("rank must be an object")
	}
	rrfK := 60
	hasRRF := false
	err := jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
		if string(k) != "rrf" {
			return fmt.Errorf("unsupported rank method %q (only \"rrf\" is supported)", string(k))
		}
		hasRRF = true
		if vdt != jsonparser.Object {
			return fmt.Errorf("rank.rrf must be an object")
		}
		return jsoncodec.DecodeObject(v, func(rk, rv []byte, rdt jsonparser.ValueType) error {
			switch string(rk) {
			case "rank_constant":
				n, err := jsoncodec.Int(rv, rdt)
				if err != nil || n <= 0 {
					return fmt.Errorf("invalid rank.rrf.rank_constant")
				}
				rrfK = n
			case "window_size":
				_, err := jsoncodec.Int(rv, rdt)
				return err
			default:
				return fmt.Errorf("unsupported rank.rrf parameter %q", string(rk))
			}
			return nil
		})
	})
	if err != nil {
		return 0, err
	}
	if !hasRRF {
		return 0, fmt.Errorf("rank object must specify \"rrf\"")
	}
	return rrfK, nil
}

func parseTopLevelKNN(val []byte, dt jsonparser.ValueType) (*KNNClause, error) {
	if dt == jsonparser.Array {
		var first *KNNClause
		count := 0
		err := jsoncodec.DecodeArray(val, func(item []byte, idt jsonparser.ValueType) error {
			count++
			if count > 1 {
				return fmt.Errorf("multiple top-level knn clauses are not supported")
			}
			c, err := parseKNNObject(item, idt)
			if err != nil {
				return err
			}
			first = c
			return nil
		})
		if err != nil {
			return nil, err
		}
		if first == nil {
			return nil, fmt.Errorf("empty knn array")
		}
		return first, nil
	}
	return parseKNNObject(val, dt)
}

func parseKNNObject(val []byte, dt jsonparser.ValueType) (*KNNClause, error) {
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("knn must be an object")
	}
	knn := &KNNClause{Field: "embedding"}
	var scratch []byte
	err := jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
		switch string(k) {
		case "field":
			s, err := jsoncodec.String(v, vdt, &scratch)
			if err != nil {
				return err
			}
			knn.Field = s
		case "query_vector":
			vec, err := jsoncodec.Float32Slice(v, vdt)
			if err != nil {
				return fmt.Errorf("invalid knn.query_vector: %w", err)
			}
			knn.QueryVector = vec
		case "query", "query_text":
			s, err := jsoncodec.String(v, vdt, &scratch)
			if err != nil {
				return err
			}
			knn.Query = s
		case "k":
			n, err := jsoncodec.Int(v, vdt)
			if err != nil || n <= 0 {
				return fmt.Errorf("invalid knn.k")
			}
			knn.K = n
		case "num_candidates":
			n, err := jsoncodec.Int(v, vdt)
			if err != nil || n <= 0 {
				return fmt.Errorf("invalid knn.num_candidates")
			}
			knn.NumCandidates = n
		case "filter":
			f, err := parseQueryClause(v, vdt, 1)
			if err != nil {
				return err
			}
			knn.Filter = f
		case "boost", "similarity":
			// Accepted harmlessly.
		default:
			return fmt.Errorf("unsupported knn parameter %q", string(k))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(knn.QueryVector) == 0 && strings.TrimSpace(knn.Query) == "" {
		return nil, fmt.Errorf("knn requires either \"query_vector\" or \"query\"")
	}
	return knn, nil
}

func parseQueryClause(val []byte, dt jsonparser.ValueType, boolDepth int) (*QueryClause, error) {
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("query clause must be a JSON object")
	}
	var clause *QueryClause
	fieldCount := 0
	err := jsoncodec.DecodeObject(val, func(key, v []byte, vdt jsonparser.ValueType) error {
		fieldCount++
		if fieldCount > 1 {
			return fmt.Errorf("query object must contain exactly one clause, found %q", string(key))
		}
		k := string(key)
		switch k {
		case "script", "script_score":
			return fmt.Errorf("unsupported query type %q: scripting is not supported", k)
		case "nested":
			return fmt.Errorf("unsupported query type \"nested\"")
		case "has_child", "has_parent", "parent_id":
			return fmt.Errorf("unsupported query type %q: join queries are not supported", k)
		case "percolate":
			return fmt.Errorf("unsupported query type \"percolate\"")
		case "match_all":
			if vdt != jsonparser.Object {
				return fmt.Errorf("match_all must be an object")
			}
			clause = &QueryClause{Kind: QueryMatchAll}
		case "match":
			c, err := parseMatchClause(v, vdt)
			if err != nil {
				return err
			}
			clause = c
		case "multi_match":
			c, err := parseMultiMatchClause(v, vdt)
			if err != nil {
				return err
			}
			clause = c
		case "simple_query_string":
			c, err := parseSQSClause(v, vdt)
			if err != nil {
				return err
			}
			clause = c
		case "match_phrase":
			c, err := parseMatchPhraseClause(v, vdt)
			if err != nil {
				return err
			}
			clause = c
		case "term":
			c, err := parseTermClause(v, vdt)
			if err != nil {
				return err
			}
			clause = c
		case "terms":
			c, err := parseTermsClause(v, vdt)
			if err != nil {
				return err
			}
			clause = c
		case "range":
			c, err := parseRangeClause(v, vdt)
			if err != nil {
				return err
			}
			clause = c
		case "prefix":
			c, err := parsePrefixClause(v, vdt)
			if err != nil {
				return err
			}
			clause = c
		case "bool":
			if boolDepth > 0 {
				return fmt.Errorf("nested bool queries are not supported")
			}
			c, err := parseBoolClause(v, vdt, boolDepth+1)
			if err != nil {
				return err
			}
			clause = c
		case "knn":
			if boolDepth > 0 {
				return fmt.Errorf("knn queries are not supported inside bool; use top-level knn or query.hybrid")
			}
			knn, err := parseKNNObject(v, vdt)
			if err != nil {
				return err
			}
			clause = &QueryClause{Kind: QueryKNN, KNN: knn}
		case "hybrid":
			if boolDepth > 0 {
				return fmt.Errorf("hybrid queries are not supported inside bool")
			}
			c, err := parseHybridClause(v, vdt, boolDepth)
			if err != nil {
				return err
			}
			clause = c
		default:
			return fmt.Errorf("unsupported query type %q", k)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if clause == nil {
		return nil, fmt.Errorf("empty query object")
	}
	return clause, nil
}

func parseMatchClause(val []byte, dt jsonparser.ValueType) (*QueryClause, error) {
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("match must be an object")
	}
	c := &QueryClause{Kind: QueryMatch, Operator: "or"}
	var scratch []byte
	count := 0
	err := jsoncodec.DecodeObject(val, func(fk, fv []byte, fdt jsonparser.ValueType) error {
		count++
		if count > 1 {
			return fmt.Errorf("match query must specify exactly one field")
		}
		c.Field = string(fk)
		switch fdt {
		case jsonparser.String:
			s, err := jsoncodec.String(fv, fdt, &scratch)
			if err != nil {
				return err
			}
			c.Query = s
		case jsonparser.Number, jsonparser.Boolean:
			v, err := jsoncodec.DecodeAnyValue(fv, fdt)
			if err != nil {
				return err
			}
			c.Query = stringifyValue(v)
		case jsonparser.Object:
			return jsoncodec.DecodeObject(fv, func(pk, pv []byte, pdt jsonparser.ValueType) error {
				switch string(pk) {
				case "query":
					s, err := jsoncodec.String(pv, pdt, &scratch)
					if err != nil {
						return err
					}
					c.Query = s
				case "operator":
					s, err := jsoncodec.String(pv, pdt, &scratch)
					if err != nil {
						return err
					}
					op := strings.ToLower(strings.TrimSpace(s))
					if op != "or" && op != "and" {
						return fmt.Errorf("invalid match operator %q", s)
					}
					c.Operator = op
				case "boost", "fuzziness", "minimum_should_match":
					// Accepted harmlessly.
				default:
					return fmt.Errorf("unsupported match parameter %q", string(pk))
				}
				return nil
			})
		default:
			return fmt.Errorf("invalid match value type %v", fdt)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, fmt.Errorf("empty match query")
	}
	c.queryTokens = tokenizeForMatch(c.Query)
	return c, nil
}

func parseMultiMatchClause(val []byte, dt jsonparser.ValueType) (*QueryClause, error) {
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("multi_match must be an object")
	}
	c := &QueryClause{Kind: QueryMultiMatch, Operator: "or"}
	var scratch []byte
	mmType := ""
	err := jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
		switch string(k) {
		case "query":
			s, err := jsoncodec.String(v, vdt, &scratch)
			if err != nil {
				return err
			}
			c.Query = s
		case "fields":
			flds, err := jsoncodec.StringSlice(v, vdt, &scratch)
			if err != nil {
				return err
			}
			c.Fields = stripFieldBoosts(flds)
		case "operator":
			s, err := jsoncodec.String(v, vdt, &scratch)
			if err != nil {
				return err
			}
			op := strings.ToLower(strings.TrimSpace(s))
			if op != "or" && op != "and" {
				return fmt.Errorf("invalid multi_match operator %q", s)
			}
			c.Operator = op
		case "type":
			s, err := jsoncodec.String(v, vdt, &scratch)
			if err != nil {
				return err
			}
			mmType = strings.ToLower(strings.TrimSpace(s))
		case "slop":
			n, err := jsoncodec.Int(v, vdt)
			if err != nil || n < 0 {
				return fmt.Errorf("invalid multi_match slop")
			}
			c.Slop = n
		case "tie_breaker", "fuzziness", "boost":
		default:
			return fmt.Errorf("unsupported multi_match parameter %q", string(k))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if mmType == "phrase" {
		c.Kind = QueryMatchPhrase
	}
	return c, nil
}

func parseSQSClause(val []byte, dt jsonparser.ValueType) (*QueryClause, error) {
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("simple_query_string must be an object")
	}
	var rawQuery, defaultOp string
	var fields []string
	var scratch []byte
	err := jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
		switch string(k) {
		case "query":
			s, err := jsoncodec.String(v, vdt, &scratch)
			if err != nil {
				return err
			}
			rawQuery = s
		case "default_operator":
			s, err := jsoncodec.String(v, vdt, &scratch)
			if err != nil {
				return err
			}
			defaultOp = s
		case "fields":
			flds, err := jsoncodec.StringSlice(v, vdt, &scratch)
			if err != nil {
				return err
			}
			fields = stripFieldBoosts(flds)
		case "flags", "boost", "lenient", "analyze_wildcard":
		default:
			return fmt.Errorf("unsupported simple_query_string parameter %q", string(k))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sqs, err := ParseSimpleQueryString(rawQuery, defaultOp, fields)
	if err != nil {
		return nil, err
	}
	return &QueryClause{
		Kind:     QuerySimpleQueryString,
		Query:    rawQuery,
		Fields:   fields,
		Operator: sqs.DefaultOperator,
		SQS:      sqs,
	}, nil
}

func parseMatchPhraseClause(val []byte, dt jsonparser.ValueType) (*QueryClause, error) {
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("match_phrase must be an object")
	}
	c := &QueryClause{Kind: QueryMatchPhrase}
	var scratch []byte
	count := 0
	err := jsoncodec.DecodeObject(val, func(fk, fv []byte, fdt jsonparser.ValueType) error {
		count++
		if count > 1 {
			return fmt.Errorf("match_phrase must specify exactly one field")
		}
		c.Field = string(fk)
		switch fdt {
		case jsonparser.String:
			s, err := jsoncodec.String(fv, fdt, &scratch)
			if err != nil {
				return err
			}
			c.Query = s
		case jsonparser.Object:
			return jsoncodec.DecodeObject(fv, func(pk, pv []byte, pdt jsonparser.ValueType) error {
				switch string(pk) {
				case "query":
					s, err := jsoncodec.String(pv, pdt, &scratch)
					if err != nil {
						return err
					}
					c.Query = s
				case "slop":
					n, err := jsoncodec.Int(pv, pdt)
					if err != nil || n < 0 {
						return fmt.Errorf("invalid match_phrase slop")
					}
					c.Slop = n
				case "boost":
				default:
					return fmt.Errorf("unsupported match_phrase parameter %q", string(pk))
				}
				return nil
			})
		default:
			return fmt.Errorf("invalid match_phrase value type %v", fdt)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, fmt.Errorf("empty match_phrase query")
	}
	return c, nil
}

func parseTermClause(val []byte, dt jsonparser.ValueType) (*QueryClause, error) {
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("term must be an object")
	}
	c := &QueryClause{Kind: QueryTerm}
	count := 0
	err := jsoncodec.DecodeObject(val, func(fk, fv []byte, fdt jsonparser.ValueType) error {
		count++
		if count > 1 {
			return fmt.Errorf("term query must specify exactly one field")
		}
		c.Field = string(fk)
		if fdt == jsonparser.Object {
			foundVal := false
			err := jsoncodec.DecodeObject(fv, func(pk, pv []byte, pdt jsonparser.ValueType) error {
				if string(pk) == "value" {
					v, err := decodeLosslessValue(pv, pdt)
					if err != nil {
						return err
					}
					c.Value = v
					foundVal = true
				}
				return nil
			})
			if err != nil {
				return err
			}
			if !foundVal {
				return fmt.Errorf("term object for field %q missing \"value\"", c.Field)
			}
			return nil
		}
		v, err := decodeLosslessValue(fv, fdt)
		if err != nil {
			return err
		}
		c.Value = v
		return nil
	})
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, fmt.Errorf("empty term query")
	}
	return c, nil
}

func parseTermsClause(val []byte, dt jsonparser.ValueType) (*QueryClause, error) {
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("terms must be an object")
	}
	c := &QueryClause{Kind: QueryTerms}
	count := 0
	err := jsoncodec.DecodeObject(val, func(fk, fv []byte, fdt jsonparser.ValueType) error {
		if string(fk) == "boost" {
			return nil
		}
		count++
		if count > 1 {
			return fmt.Errorf("terms query must specify exactly one field")
		}
		c.Field = string(fk)
		if fdt != jsonparser.Array {
			return fmt.Errorf("terms value for field %q must be an array", c.Field)
		}
		return jsoncodec.DecodeArray(fv, func(item []byte, idt jsonparser.ValueType) error {
			v, err := decodeLosslessValue(item, idt)
			if err != nil {
				return err
			}
			c.Values = append(c.Values, v)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, fmt.Errorf("empty terms query")
	}
	return c, nil
}

func parseRangeClause(val []byte, dt jsonparser.ValueType) (*QueryClause, error) {
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("range must be an object")
	}
	rb := &RangeBound{}
	count := 0
	err := jsoncodec.DecodeObject(val, func(fk, fv []byte, fdt jsonparser.ValueType) error {
		count++
		if count > 1 {
			return fmt.Errorf("range query must specify exactly one field")
		}
		rb.Field = string(fk)
		if fdt != jsonparser.Object {
			return fmt.Errorf("range bounds for field %q must be an object", rb.Field)
		}
		return jsoncodec.DecodeObject(fv, func(bk, bv []byte, bdt jsonparser.ValueType) error {
			v, err := decodeLosslessValue(bv, bdt)
			if err != nil {
				return err
			}
			switch string(bk) {
			case "gt":
				rb.GT = v
				rb.HasGT = true
			case "gte":
				rb.GTE = v
				rb.HasGTE = true
			case "lt":
				rb.LT = v
				rb.HasLT = true
			case "lte":
				rb.LTE = v
				rb.HasLTE = true
			case "boost", "format", "time_zone":
			default:
				return fmt.Errorf("unsupported range parameter %q", string(bk))
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, fmt.Errorf("empty range query")
	}
	if rb.HasGT {
		rb.parsedGT = parseRangeScalar(rb.GT)
	}
	if rb.HasGTE {
		rb.parsedGTE = parseRangeScalar(rb.GTE)
	}
	if rb.HasLT {
		rb.parsedLT = parseRangeScalar(rb.LT)
	}
	if rb.HasLTE {
		rb.parsedLTE = parseRangeScalar(rb.LTE)
	}
	return &QueryClause{Kind: QueryRange, Field: rb.Field, Range: rb}, nil
}

func parsePrefixClause(val []byte, dt jsonparser.ValueType) (*QueryClause, error) {
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("prefix must be an object")
	}
	c := &QueryClause{Kind: QueryPrefix}
	var scratch []byte
	count := 0
	err := jsoncodec.DecodeObject(val, func(fk, fv []byte, fdt jsonparser.ValueType) error {
		count++
		if count > 1 {
			return fmt.Errorf("prefix query must specify exactly one field")
		}
		c.Field = string(fk)
		switch fdt {
		case jsonparser.String:
			s, err := jsoncodec.String(fv, fdt, &scratch)
			if err != nil {
				return err
			}
			c.Query = s
		case jsonparser.Object:
			return jsoncodec.DecodeObject(fv, func(pk, pv []byte, pdt jsonparser.ValueType) error {
				if string(pk) == "value" {
					s, err := jsoncodec.String(pv, pdt, &scratch)
					if err != nil {
						return err
					}
					c.Query = s
				}
				return nil
			})
		default:
			return fmt.Errorf("invalid prefix value type %v", fdt)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, fmt.Errorf("empty prefix query")
	}
	return c, nil
}

func parseBoolClause(val []byte, dt jsonparser.ValueType, boolDepth int) (*QueryClause, error) {
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("bool must be an object")
	}
	bc := &BoolClause{}
	err := jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
		switch string(k) {
		case "must":
			list, err := parseClauseOrArray(v, vdt, boolDepth)
			if err != nil {
				return err
			}
			bc.Must = append(bc.Must, list...)
		case "should":
			list, err := parseClauseOrArray(v, vdt, boolDepth)
			if err != nil {
				return err
			}
			bc.Should = append(bc.Should, list...)
		case "filter":
			list, err := parseClauseOrArray(v, vdt, boolDepth)
			if err != nil {
				return err
			}
			bc.Filter = append(bc.Filter, list...)
		case "must_not":
			list, err := parseClauseOrArray(v, vdt, boolDepth)
			if err != nil {
				return err
			}
			bc.MustNot = append(bc.MustNot, list...)
		case "minimum_should_match":
			n, err := parseMinimumShouldMatch(v, vdt)
			if err != nil {
				return err
			}
			bc.MinimumShouldMatch = n
			bc.HasMinimumShouldMatch = true
		case "boost":
		default:
			return fmt.Errorf("unsupported bool parameter %q", string(k))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &QueryClause{Kind: QueryBool, Bool: bc}, nil
}

func parseMinimumShouldMatch(val []byte, dt jsonparser.ValueType) (int, error) {
	if dt != jsonparser.Number {
		return 0, fmt.Errorf("unsupported minimum_should_match value %q: only non-negative integers are supported", string(val))
	}
	n, err := jsoncodec.Int(val, dt)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid minimum_should_match value %q: must be a non-negative integer", string(val))
	}
	return n, nil
}

func parseClauseOrArray(val []byte, dt jsonparser.ValueType, boolDepth int) ([]*QueryClause, error) {
	switch dt {
	case jsonparser.Object:
		c, err := parseQueryClause(val, dt, boolDepth)
		if err != nil {
			return nil, err
		}
		return []*QueryClause{c}, nil
	case jsonparser.Array:
		var out []*QueryClause
		err := jsoncodec.DecodeArray(val, func(item []byte, idt jsonparser.ValueType) error {
			c, err := parseQueryClause(item, idt, boolDepth)
			if err != nil {
				return err
			}
			out = append(out, c)
			return nil
		})
		return out, err
	default:
		return nil, fmt.Errorf("expected query object or array, got %v", dt)
	}
}

func parseHybridClause(val []byte, dt jsonparser.ValueType, boolDepth int) (*QueryClause, error) {
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("hybrid must be an object")
	}
	hc := &HybridClause{Fusion: "rrf", RRFK: 60}
	var scratch []byte
	err := jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
		switch string(k) {
		case "fusion":
			s, err := jsoncodec.String(v, vdt, &scratch)
			if err != nil {
				return err
			}
			f := strings.ToLower(strings.TrimSpace(s))
			if f != "rrf" {
				return fmt.Errorf("unsupported hybrid fusion %q (only \"rrf\" is supported)", s)
			}
			hc.Fusion = f
		case "query":
			s, err := jsoncodec.String(v, vdt, &scratch)
			if err != nil {
				return err
			}
			hc.Query = s
		case "queries":
			list, err := parseClauseOrArray(v, vdt, boolDepth)
			if err != nil {
				return err
			}
			hc.Queries = list
		case "rank_constant", "rrf_k":
			n, err := jsoncodec.Int(v, vdt)
			if err != nil || n <= 0 {
				return fmt.Errorf("invalid hybrid rank_constant")
			}
			hc.RRFK = n
		default:
			return fmt.Errorf("unsupported hybrid parameter %q", string(k))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if hc.Query == "" && len(hc.Queries) == 0 {
		return nil, fmt.Errorf("hybrid query requires \"query\" or \"queries\"")
	}
	return &QueryClause{Kind: QueryHybrid, Hybrid: hc}, nil
}

func stripFieldBoosts(fields []string) []string {
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if idx := strings.IndexByte(f, '^'); idx >= 0 {
			f = f[:idx]
		}
		f = strings.TrimSpace(f)
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

// matchesFilterClause evaluates a filter/predicate clause (term, terms, range,
// prefix, match, match_phrase, simple_query_string, match_all, bool) against a
// document source map.
func matchesFilterClause(src map[string]any, c *QueryClause) bool {
	if c == nil {
		return true
	}
	switch c.Kind {
	case QueryMatchAll:
		return true
	case QueryTerm:
		val, ok := lookupFieldValue(src, c.Field)
		if !ok {
			return false
		}
		return valueEquals(val, c.Value)
	case QueryTerms:
		val, ok := lookupFieldValue(src, c.Field)
		if !ok {
			return false
		}
		for _, want := range c.Values {
			if valueEquals(val, want) {
				return true
			}
		}
		return false
	case QueryPrefix:
		val, ok := lookupFieldValue(src, c.Field)
		if !ok {
			return false
		}
		return valueHasPrefix(val, c.Query)
	case QueryRange:
		val, ok := lookupFieldValue(src, c.Range.Field)
		if !ok {
			return false
		}
		return matchesRange(val, c.Range)
	case QuerySimpleQueryString:
		text := extractTextForFields(src, c.Fields)
		return c.SQS.Matches(text)
	case QueryMatchPhrase:
		var fields []string
		if c.Field != "" && c.Field != "*" {
			fields = []string{c.Field}
		} else if len(c.Fields) > 0 {
			fields = c.Fields
		}
		text := extractTextForFields(src, fields)
		return matchPhraseWithSlop(tokenizeForMatch(text), c.Query, c.Slop)
	case QueryMatch, QueryMultiMatch:
		var fields []string
		if c.Field != "" && c.Field != "*" {
			fields = []string{c.Field}
		} else if len(c.Fields) > 0 {
			fields = c.Fields
		}
		text := extractTextForFields(src, fields)
		qToks := c.queryTokens
		if len(qToks) == 0 && c.Query != "" {
			qToks = tokenizeForMatch(c.Query)
		}
		return matchesPreTokenizedTerms(text, qToks, c.Operator)
	case QueryBool:
		if c.Bool == nil {
			return true
		}
		// Evaluate cheap metadata filters and exclusions before full-text Must clauses.
		for _, f := range c.Bool.Filter {
			if !matchesFilterClause(src, f) {
				return false
			}
		}
		for _, mn := range c.Bool.MustNot {
			if matchesFilterClause(src, mn) {
				return false
			}
		}
		for _, m := range c.Bool.Must {
			if !matchesFilterClause(src, m) {
				return false
			}
		}
		minShould := 0
		if c.Bool.HasMinimumShouldMatch {
			minShould = c.Bool.MinimumShouldMatch
		} else if len(c.Bool.Should) > 0 && len(c.Bool.Must) == 0 && len(c.Bool.Filter) == 0 {
			minShould = 1
		}
		if len(c.Bool.Should) > 0 && minShould > 0 {
			matched := 0
			for _, s := range c.Bool.Should {
				if matchesFilterClause(src, s) {
					matched++
					if matched >= minShould {
						break
					}
				}
			}
			if matched < minShould {
				return false
			}
		}
		return true
	default:
		return true
	}
}

func matchesTerms(text, query, operator string) bool {
	return matchesPreTokenizedTerms(text, tokenizeForMatch(query), operator)
}

func matchesPreTokenizedTerms(text string, qToks []string, operator string) bool {
	if len(qToks) == 0 {
		return true
	}
	if toks, err := collections.AnalyzeTextWithOptions(store.TextAnalyzer, store.TextAnalyzerOptions(), text); err == nil {
		if operator == "and" {
			if len(qToks) <= 64 {
				var mask uint64
				wantMask := (uint64(1) << uint(len(qToks))) - 1
				for _, tok := range toks {
					term := tok.Term
					if term == "" {
						continue
					}
					for i, qt := range qToks {
						if term == qt {
							mask |= uint64(1) << uint(i)
						}
					}
					if mask == wantMask {
						return true
					}
				}
				return mask == wantMask
			}
			tokSet := make(map[string]struct{}, len(toks))
			for _, tok := range toks {
				if tok.Term != "" {
					tokSet[tok.Term] = struct{}{}
				}
			}
			for _, qt := range qToks {
				if _, ok := tokSet[qt]; !ok {
					return false
				}
			}
			return true
		}
		for _, tok := range toks {
			term := tok.Term
			if term == "" {
				continue
			}
			for _, qt := range qToks {
				if term == qt {
					return true
				}
			}
		}
		return false
	}

	docToks := tokenizeForMatch(text)
	tokSet := make(map[string]struct{}, len(docToks))
	for _, t := range docToks {
		tokSet[t] = struct{}{}
	}
	if operator == "and" {
		for _, qt := range qToks {
			if _, ok := tokSet[qt]; !ok {
				return false
			}
		}
		return true
	}
	for _, qt := range qToks {
		if _, ok := tokSet[qt]; ok {
			return true
		}
	}
	return false
}

func extractTextForFields(src map[string]any, fields []string) string {
	if src == nil {
		return ""
	}
	if len(fields) == 1 && fields[0] != "*" {
		if v, ok := lookupFieldValue(src, fields[0]); ok {
			if s, isStr := v.(string); isStr {
				return s
			}
			var b strings.Builder
			appendAnyText(&b, v)
			return b.String()
		}
		return ""
	}
	var b strings.Builder
	if len(fields) > 0 {
		for _, f := range fields {
			if f == "*" {
				return collectAllStrings(src)
			}
			if v, ok := lookupFieldValue(src, f); ok {
				appendAnyText(&b, v)
			}
		}
		return b.String()
	}
	return collectAllStrings(src)
}

func collectAllStrings(src map[string]any) string {
	var b strings.Builder
	appendAnyText(&b, src)
	return b.String()
}

func appendAnyText(b *strings.Builder, v any) {
	switch x := v.(type) {
	case string:
		if x != "" {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(x)
		}
	case []any:
		for _, elem := range x {
			appendAnyText(b, elem)
		}
	case []string:
		for _, elem := range x {
			appendAnyText(b, elem)
		}
	case map[string]any:
		for k, elem := range x {
			if k == "_all_text" || k == "embedding" {
				continue
			}
			appendAnyText(b, elem)
		}
	}
}

func valueEquals(actual, want any) bool {
	if slice, ok := actual.([]any); ok {
		for _, elem := range slice {
			if scalarEquals(elem, want) {
				return true
			}
		}
		return false
	}
	if strSlice, ok := actual.([]string); ok {
		for _, elem := range strSlice {
			if scalarEquals(elem, want) {
				return true
			}
		}
		return false
	}
	return scalarEquals(actual, want)
}

func scalarEquals(a, b any) bool {
	if as, aok := a.(string); aok {
		if bs, bok := b.(string); bok {
			return as == bs
		}
		return false
	}
	if _, bok := b.(string); bok {
		return false
	}
	if ab, aok := a.(bool); aok {
		if bb, bok := b.(bool); bok {
			return ab == bb
		}
		return false
	}
	if _, bok := b.(bool); bok {
		return false
	}
	if ar, aok := toBigRat(a); aok {
		if br, bok := toBigRat(b); bok {
			return ar.Cmp(br) == 0
		}
		return false
	}
	return stringifyValue(a) == stringifyValue(b)
}

func toBigRat(v any) (*big.Rat, bool) {
	switch x := v.(type) {
	case jsoncodec.RawMessage:
		if r, ok := new(big.Rat).SetString(strings.TrimSpace(string(x))); ok {
			return r, true
		}
	case int:
		return new(big.Rat).SetInt64(int64(x)), true
	case int64:
		return new(big.Rat).SetInt64(x), true
	case int32:
		return new(big.Rat).SetInt64(int64(x)), true
	case uint64:
		return new(big.Rat).SetInt(new(big.Int).SetUint64(x)), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, false
		}
		if r, ok := new(big.Rat).SetString(strconv.FormatFloat(x, 'g', -1, 64)); ok {
			return r, true
		}
		return new(big.Rat).SetFloat64(x), true
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		if r, ok := new(big.Rat).SetString(strconv.FormatFloat(f, 'g', -1, 32)); ok {
			return r, true
		}
		return new(big.Rat).SetFloat64(f), true
	}
	return nil, false
}

func valueHasPrefix(actual any, prefix string) bool {
	if prefix == "" {
		return true
	}
	if slice, ok := actual.([]any); ok {
		for _, elem := range slice {
			if strings.HasPrefix(stringifyValue(elem), prefix) {
				return true
			}
		}
		return false
	}
	if strSlice, ok := actual.([]string); ok {
		for _, elem := range strSlice {
			if strings.HasPrefix(elem, prefix) {
				return true
			}
		}
		return false
	}
	return strings.HasPrefix(stringifyValue(actual), prefix)
}

func parseRangeScalar(v any) parsedRangeScalar {
	ps := parsedRangeScalar{parsed: true}
	if i64, ok := parseInt64Scalar(v); ok {
		ps.hasInt = true
		ps.i64 = i64
	}
	if r, ok := toBigRatForRange(v); ok {
		ps.rat = r
	}
	if t, ok := toTime(v); ok {
		ps.hasTime = true
		ps.tm = t
	}
	if s, ok := v.(string); ok {
		ps.str = s
		ps.isStr = true
	}
	return ps
}

// parseInt64Bytes parses a base-10 signed 64-bit integer from raw JSON number
// bytes without heap allocations. Returns false for floats, exponents, or values
// outside int64 range.
func parseInt64Bytes(b []byte) (int64, bool) {
	// Trim ASCII whitespace
	start := 0
	for start < len(b) && (b[start] == ' ' || b[start] == '\t' || b[start] == '\r' || b[start] == '\n') {
		start++
	}
	end := len(b)
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t' || b[end-1] == '\r' || b[end-1] == '\n') {
		end--
	}
	if start >= end {
		return 0, false
	}
	neg := false
	i := start
	if b[i] == '-' {
		neg = true
		i++
	} else if b[i] == '+' {
		i++
	}
	if i >= end {
		return 0, false
	}
	var u uint64
	const maxPos = uint64(math.MaxInt64)
	const maxNeg = uint64(1) << 63
	limit := maxPos
	if neg {
		limit = maxNeg
	}
	for ; i < end; i++ {
		c := b[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if u > (limit-d)/10 {
			return 0, false
		}
		u = u*10 + d
	}
	if neg {
		if u == maxNeg {
			return math.MinInt64, true
		}
		return -int64(u), true
	}
	return int64(u), true
}

func parseInt64Scalar(v any) (int64, bool) {
	switch x := v.(type) {
	case jsoncodec.RawMessage:
		return parseInt64Bytes(x)
	case int:
		return int64(x), true
	case int64:
		return x, true
	case int32:
		return int64(x), true
	case uint64:
		if x <= math.MaxInt64 {
			return int64(x), true
		}
		return 0, false
	case string:
		return parseInt64Bytes([]byte(x))
	}
	return 0, false
}

func compareScalarToBound(a any, rawBound any, b parsedRangeScalar) (int, bool) {
	if !b.parsed {
		return compareScalars(a, rawBound)
	}
	if b.hasInt {
		if ai, ok := parseInt64Scalar(a); ok {
			switch {
			case ai < b.i64:
				return -1, true
			case ai > b.i64:
				return 1, true
			default:
				return 0, true
			}
		}
	}
	if b.rat != nil {
		if ar, ok := toBigRatForRange(a); ok {
			return ar.Cmp(b.rat), true
		}
	}
	if b.hasTime {
		if at, ok := toTime(a); ok {
			switch {
			case at.Before(b.tm):
				return -1, true
			case at.After(b.tm):
				return 1, true
			default:
				return 0, true
			}
		}
	}
	if b.isStr {
		if as, ok := a.(string); ok {
			return strings.Compare(as, b.str), true
		}
	}
	return 0, false
}

func matchesRange(actual any, rb *RangeBound) bool {
	if rb == nil {
		return true
	}
	if slice, ok := actual.([]any); ok {
		for _, elem := range slice {
			if matchesRange(elem, rb) {
				return true
			}
		}
		return false
	}
	if strSlice, ok := actual.([]string); ok {
		for _, elem := range strSlice {
			if matchesRange(elem, rb) {
				return true
			}
		}
		return false
	}
	if rb.HasGT {
		cmp, ok := compareScalarToBound(actual, rb.GT, rb.parsedGT)
		if !ok || cmp <= 0 {
			return false
		}
	}
	if rb.HasGTE {
		cmp, ok := compareScalarToBound(actual, rb.GTE, rb.parsedGTE)
		if !ok || cmp < 0 {
			return false
		}
	}
	if rb.HasLT {
		cmp, ok := compareScalarToBound(actual, rb.LT, rb.parsedLT)
		if !ok || cmp >= 0 {
			return false
		}
	}
	if rb.HasLTE {
		cmp, ok := compareScalarToBound(actual, rb.LTE, rb.parsedLTE)
		if !ok || cmp > 0 {
			return false
		}
	}
	return true
}

// rawJSONMatchesBoolPreFilters evaluates fast raw-JSON filter predicates before
// full map decoding. It returns false only when it can definitively prove the
// document cannot match c; otherwise it returns true so the caller proceeds to
// full decoding and matchesFilterClause.
func rawJSONMatchesBoolPreFilters(raw []byte, c *QueryClause) bool {
	if c == nil || len(raw) == 0 {
		return true
	}
	switch c.Kind {
	case QueryTerm, QueryTerms, QueryRange, QueryPrefix:
		matched, handled := rawJSONMatchesFilterClause(raw, c)
		return !handled || matched
	case QueryBool:
		if c.Bool == nil {
			return true
		}
		for _, f := range c.Bool.Filter {
			matched, handled := rawJSONMatchesFilterClause(raw, f)
			if handled && !matched {
				return false
			}
		}
		for _, mn := range c.Bool.MustNot {
			matched, handled := rawJSONMatchesFilterClause(raw, mn)
			if handled && matched {
				return false
			}
		}
		return true
	default:
		return true
	}
}

func lookupRawJSONField(raw []byte, field string) ([]byte, jsonparser.ValueType, bool) {
	if len(raw) == 0 || field == "" {
		return nil, jsonparser.NotExist, false
	}
	val, dt, _, err := jsonparser.Get(raw, field)
	if err == nil && dt != jsonparser.NotExist {
		return val, dt, true
	}
	if strings.Contains(field, ".") {
		parts := strings.Split(field, ".")
		val, dt, _, err = jsonparser.Get(raw, parts...)
		if err == nil && dt != jsonparser.NotExist {
			return val, dt, true
		}
		return nil, jsonparser.NotExist, false
	}
	if err == jsonparser.KeyPathNotFoundError {
		val, dt, _, err = jsonparser.Get(raw, "meta", field)
		if err == nil && dt != jsonparser.NotExist {
			return val, dt, true
		}
	}
	return nil, jsonparser.NotExist, false
}

// rawJSONMatchesFilterClause evaluates simple scalar filter clauses directly on
// raw JSON bytes without allocating a full map[string]any.
func rawJSONMatchesFilterClause(raw []byte, c *QueryClause) (matched bool, handled bool) {
	if c == nil {
		return true, true
	}
	switch c.Kind {
	case QueryRange:
		if c.Range == nil {
			return true, true
		}
		val, dt, ok := lookupRawJSONField(raw, c.Range.Field)
		if !ok {
			return false, true
		}
		return rawMatchesRange(val, dt, c.Range), true

	case QueryTerm:
		val, dt, ok := lookupRawJSONField(raw, c.Field)
		if !ok {
			return false, true
		}
		return rawValueEquals(val, dt, c.Value), true

	case QueryTerms:
		val, dt, ok := lookupRawJSONField(raw, c.Field)
		if !ok {
			return false, true
		}
		for _, want := range c.Values {
			if rawValueEquals(val, dt, want) {
				return true, true
			}
		}
		return false, true

	case QueryPrefix:
		val, dt, ok := lookupRawJSONField(raw, c.Field)
		if !ok {
			return false, true
		}
		return rawValueHasPrefix(val, dt, c.Query), true

	default:
		return false, false
	}
}

func rawMatchesRange(val []byte, dt jsonparser.ValueType, rb *RangeBound) bool {
	if dt == jsonparser.Array {
		found := false
		_, _ = jsonparser.ArrayEach(val, func(elem []byte, edt jsonparser.ValueType, _ int, err error) {
			if found || err != nil {
				return
			}
			if rawMatchesRange(elem, edt, rb) {
				found = true
			}
		})
		return found
	}
	if dt == jsonparser.Number {
		if i64, ok := parseInt64Bytes(val); ok {
			return matchesRangeInt64(i64, rb)
		}
		return matchesRange(jsoncodec.RawMessage(val), rb)
	}
	if dt == jsonparser.String {
		s, err := jsoncodec.String(val, dt, nil)
		if err != nil {
			return false
		}
		return matchesRange(s, rb)
	}
	return false
}

func matchesRangeInt64(v int64, rb *RangeBound) bool {
	if rb.HasGT {
		if rb.parsedGT.hasInt {
			if v <= rb.parsedGT.i64 {
				return false
			}
		} else {
			cmp, ok := compareScalarToBound(v, rb.GT, rb.parsedGT)
			if !ok || cmp <= 0 {
				return false
			}
		}
	}
	if rb.HasGTE {
		if rb.parsedGTE.hasInt {
			if v < rb.parsedGTE.i64 {
				return false
			}
		} else {
			cmp, ok := compareScalarToBound(v, rb.GTE, rb.parsedGTE)
			if !ok || cmp < 0 {
				return false
			}
		}
	}
	if rb.HasLT {
		if rb.parsedLT.hasInt {
			if v >= rb.parsedLT.i64 {
				return false
			}
		} else {
			cmp, ok := compareScalarToBound(v, rb.LT, rb.parsedLT)
			if !ok || cmp >= 0 {
				return false
			}
		}
	}
	if rb.HasLTE {
		if rb.parsedLTE.hasInt {
			if v > rb.parsedLTE.i64 {
				return false
			}
		} else {
			cmp, ok := compareScalarToBound(v, rb.LTE, rb.parsedLTE)
			if !ok || cmp > 0 {
				return false
			}
		}
	}
	return true
}

func rawValueEquals(val []byte, dt jsonparser.ValueType, want any) bool {
	if dt == jsonparser.Array {
		found := false
		_, _ = jsonparser.ArrayEach(val, func(elem []byte, edt jsonparser.ValueType, _ int, err error) {
			if found || err != nil {
				return
			}
			if rawScalarEquals(elem, edt, want) {
				found = true
			}
		})
		return found
	}
	return rawScalarEquals(val, dt, want)
}

func rawScalarEquals(val []byte, dt jsonparser.ValueType, want any) bool {
	switch dt {
	case jsonparser.String:
		ws, ok := want.(string)
		if !ok {
			return false
		}
		// Fast path: unescaped ASCII string matches raw bytes directly with zero allocs.
		if !strings.ContainsRune(string(val), '\\') {
			return string(val) == ws
		}
		s, err := jsoncodec.String(val, dt, nil)
		return err == nil && s == ws
	case jsonparser.Boolean:
		wb, ok := want.(bool)
		if !ok {
			return false
		}
		b, err := jsoncodec.Bool(val, dt)
		return err == nil && b == wb
	case jsonparser.Number:
		if _, isStr := want.(string); !isStr {
			if wi, wok := parseInt64Scalar(want); wok {
				if ai, aok := parseInt64Bytes(val); aok {
					return ai == wi
				}
			}
		}
		return scalarEquals(jsoncodec.RawMessage(val), want)
	case jsonparser.Null:
		return want == nil
	default:
		return false
	}
}

func rawValueHasPrefix(val []byte, dt jsonparser.ValueType, prefix string) bool {
	if prefix == "" {
		return true
	}
	if dt == jsonparser.Array {
		found := false
		_, _ = jsonparser.ArrayEach(val, func(elem []byte, edt jsonparser.ValueType, _ int, err error) {
			if found || err != nil {
				return
			}
			if rawValueHasPrefix(elem, edt, prefix) {
				found = true
			}
		})
		return found
	}
	switch dt {
	case jsonparser.String:
		if !strings.ContainsRune(string(val), '\\') {
			return len(val) >= len(prefix) && string(val[:len(prefix)]) == prefix
		}
		s, err := jsoncodec.String(val, dt, nil)
		return err == nil && strings.HasPrefix(s, prefix)
	case jsonparser.Number, jsonparser.Boolean:
		return len(val) >= len(prefix) && string(val[:len(prefix)]) == prefix
	default:
		return false
	}
}

func compareScalars(a, b any) (int, bool) {
	if ar, aok := toBigRatForRange(a); aok {
		if br, bok := toBigRatForRange(b); bok {
			return ar.Cmp(br), true
		}
	}
	if at, aok := toTime(a); aok {
		if bt, bok := toTime(b); bok {
			switch {
			case at.Before(bt):
				return -1, true
			case at.After(bt):
				return 1, true
			default:
				return 0, true
			}
		}
	}
	as, aok := a.(string)
	bs, bok := b.(string)
	if aok && bok {
		return strings.Compare(as, bs), true
	}
	return 0, false
}

func toBigRatForRange(v any) (*big.Rat, bool) {
	if r, ok := toBigRat(v); ok {
		return r, true
	}
	if s, ok := v.(string); ok {
		s = strings.TrimSpace(s)
		if s == "" || strings.ContainsRune(s, '/') {
			return nil, false
		}
		if r, ok := new(big.Rat).SetString(s); ok {
			return r, true
		}
	}
	return nil, false
}

func toTime(v any) (time.Time, bool) {
	s, ok := v.(string)
	if !ok {
		return time.Time{}, false
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
