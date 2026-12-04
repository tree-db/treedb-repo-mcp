package search

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/snissn/gomap/TreeDB/collections"

	"github.com/snissn/treedb-repo-mcp/internal/doccodec"
	"github.com/snissn/treedb-repo-mcp/internal/jsoncodec"
	"github.com/snissn/treedb-repo-mcp/internal/store"
)

const (
	defaultFactsTopK = 20
	maxFactsTopK     = 100
)

// FactQueryOptions configures Engine.QueryFacts over TreeDB's native ColFacts
// collection.
type FactQueryOptions struct {
	Query     string   `json:"query,omitempty"`
	Namespace string   `json:"namespace,omitempty"`
	Source    string   `json:"source,omitempty"`
	SubjectID string   `json:"subject_id,omitempty"`
	Attr      string   `json:"attr,omitempty"`
	Value     string   `json:"value,omitempty"`
	MinNum    *float64 `json:"min_num,omitempty"`
	MaxNum    *float64 `json:"max_num,omitempty"`
	TopK      int      `json:"top_k,omitempty"`
}

// FactHit represents one matching structured fact returned by QueryFacts.
type FactHit struct {
	Repo      string   `json:"repo,omitempty"`
	Namespace string   `json:"namespace,omitempty"`
	Source    string   `json:"source,omitempty"`
	SubjectID string   `json:"subject_id"`
	Attr      string   `json:"attr"`
	Value     string   `json:"value"`
	ValueNum  *float64 `json:"value_num,omitempty"`
	RowNum    int      `json:"row_num,omitempty"`
	Score     float64  `json:"score,omitempty"`
}

// FactQueryResponse is returned by Engine.QueryFacts and the query_facts MCP tool.
type FactQueryResponse struct {
	Repo      string    `json:"repo,omitempty"`
	Mode      string    `json:"mode"`
	Total     int       `json:"total"`
	Truncated bool      `json:"truncated,omitempty"`
	ElapsedMs float64   `json:"elapsed_ms"`
	Hits      []FactHit `json:"hits"`
	Notes     []string  `json:"notes,omitempty"`
}

type storedFactDoc struct {
	ID        string
	RowKey    string
	Namespace string
	Source    string
	SubjectID string
	Attr      string
	Value     string
	ValueNum  *float64
	RowNum    int
}

func decodeStoredFactDoc(data []byte, out *storedFactDoc) error {
	*out = storedFactDoc{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			out.ID, err = jsoncodec.String(val, dt, &scratch)
		case "row_key":
			out.RowKey, err = jsoncodec.String(val, dt, &scratch)
		case "namespace":
			out.Namespace, err = jsoncodec.String(val, dt, &scratch)
		case "source":
			out.Source, err = jsoncodec.String(val, dt, &scratch)
		case "subject_id":
			out.SubjectID, err = jsoncodec.String(val, dt, &scratch)
		case "attr":
			out.Attr, err = jsoncodec.String(val, dt, &scratch)
		case "value":
			out.Value, err = jsoncodec.String(val, dt, &scratch)
		case "value_num":
			out.ValueNum, err = jsoncodec.Float64Ptr(val, dt)
		case "row_num":
			out.RowNum, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

func matchesFactFilters(doc *storedFactDoc, ns, source, subjectID, attr, val string, minNum, maxNum *float64) bool {
	if ns != "" && doc.Namespace != ns {
		return false
	}
	if source != "" && doc.Source != source {
		return false
	}
	if subjectID != "" && doc.SubjectID != subjectID {
		return false
	}
	if attr != "" && doc.Attr != attr {
		return false
	}
	if val != "" && doc.Value != val {
		return false
	}
	if minNum != nil {
		if doc.ValueNum == nil || *doc.ValueNum < *minNum {
			return false
		}
	}
	if maxNum != nil {
		if doc.ValueNum == nil || *doc.ValueNum > *maxNum {
			return false
		}
	}
	return true
}

// QueryFacts queries structured facts directly from TreeDB's ColFacts secondary
// and BM25F text indexes with strictly bounded top_k <= 100 and zero corpus-wide
// in-RAM sidecar indexes.
func (e *Engine) QueryFacts(ctx context.Context, opts FactQueryOptions) (FactQueryResponse, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return FactQueryResponse{}, err
	}

	topK := opts.TopK
	if topK <= 0 {
		topK = defaultFactsTopK
	} else if topK > maxFactsTopK {
		topK = maxFactsTopK
	}

	if e == nil || e.store == nil || e.store.Facts == nil {
		return FactQueryResponse{
			Mode:      "unavailable",
			Hits:      []FactHit{},
			Notes:     []string{"facts collection unavailable (legacy read-only store)"},
			ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
		}, nil
	}

	query := strings.TrimSpace(opts.Query)
	ns := strings.TrimSpace(opts.Namespace)
	source := strings.TrimSpace(opts.Source)
	subjectID := strings.TrimSpace(opts.SubjectID)
	attr := strings.TrimSpace(opts.Attr)
	val := strings.TrimSpace(opts.Value)

	// Short-circuit impossible numeric range.
	if opts.MinNum != nil && opts.MaxNum != nil && *opts.MinNum > *opts.MaxNum {
		return FactQueryResponse{
			Mode:      "range",
			Hits:      []FactHit{},
			ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
		}, nil
	}

	col := e.store.Facts
	hasScalarOrNumFilter := ns != "" || source != "" || subjectID != "" || attr != "" || val != "" || opts.MinNum != nil || opts.MaxNum != nil

	// 1. Free-text BM25F search over ColFacts.
	if query != "" {
		fetchK := topK + 1
		if hasScalarOrNumFilter {
			fetchK = topK * 10
			if fetchK < 200 {
				fetchK = 200
			}
			if fetchK > 1000 {
				fetchK = 1000
			}
		}
		tResp, err := col.SearchText(collections.TextSearchOptions{
			IndexName:        store.TextIndexName,
			Query:            query,
			TopK:             fetchK,
			IncludeDocuments: true,
		})
		if err != nil {
			return FactQueryResponse{}, err
		}
		if err := doccodec.MaterializeTextResults(col, tResp.Results); err != nil {
			return FactQueryResponse{}, err
		}
		hits := make([]FactHit, 0, min(topK, len(tResp.Results)))
		truncated := false
		for _, r := range tResp.Results {
			if len(r.Document) == 0 {
				continue
			}
			var doc storedFactDoc
			if decodeStoredFactDoc(r.Document, &doc) != nil {
				continue
			}
			if !matchesFactFilters(&doc, ns, source, subjectID, attr, val, opts.MinNum, opts.MaxNum) {
				continue
			}
			if len(hits) >= topK {
				truncated = true
				break
			}
			hits = append(hits, FactHit{
				Namespace: doc.Namespace,
				Source:    doc.Source,
				SubjectID: doc.SubjectID,
				Attr:      doc.Attr,
				Value:     doc.Value,
				ValueNum:  doc.ValueNum,
				RowNum:    doc.RowNum,
				Score:     r.Score,
			})
		}
		// If selective scalar/numeric filters pruned the global lexical top-K
		// before filling topK and the lexical index still had more candidates,
		// fall through to the streaming secondary-index scan with query-term
		// filtering so selective filtered queries never miss matching facts.
		if !hasScalarOrNumFilter || len(tResp.Results) < fetchK || len(hits) >= topK {
			return FactQueryResponse{
				Mode:      "lexical",
				Total:     len(hits),
				Truncated: truncated,
				ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
				Hits:      hits,
			}, nil
		}
	}

	var queryTerms []string
	if query != "" {
		for _, tok := range strings.Fields(strings.ToLower(query)) {
			if tok != "" {
				queryTerms = append(queryTerms, tok)
			}
		}
	}

	// 2. Streaming secondary-index range or point scan (zero unbounded RAM).
	reader, err := doccodec.NewReader(col)
	if err != nil {
		return FactQueryResponse{}, err
	}
	defer func() { _ = reader.Close() }()

	var (
		mode      string
		indexName string
		rng       collections.IndexRangeOptions
	)
	if opts.MinNum != nil || opts.MaxNum != nil {
		mode = "range"
		indexName = "value_num"
		rng.Limit = math.MaxInt
		if opts.MinNum != nil {
			rng.Lower = collections.IndexRangeBound{Value: *opts.MinNum, Inclusive: true}
		} else {
			rng.Lower.Unbounded = true
		}
		if opts.MaxNum != nil {
			rng.Upper = collections.IndexRangeBound{Value: *opts.MaxNum, Inclusive: true}
		} else {
			rng.Upper.Unbounded = true
		}
	} else {
		mode = "index"
		rng.Limit = math.MaxInt
		switch {
		case subjectID != "":
			indexName = "subject_id"
			rng.Lower = collections.IndexRangeBound{Value: subjectID, Inclusive: true}
			rng.Upper = collections.IndexRangeBound{Value: subjectID, Inclusive: true}
		case val != "":
			indexName = "value"
			rng.Lower = collections.IndexRangeBound{Value: val, Inclusive: true}
			rng.Upper = collections.IndexRangeBound{Value: val, Inclusive: true}
		case attr != "":
			indexName = "attr"
			rng.Lower = collections.IndexRangeBound{Value: attr, Inclusive: true}
			rng.Upper = collections.IndexRangeBound{Value: attr, Inclusive: true}
		case source != "":
			indexName = "source"
			rng.Lower = collections.IndexRangeBound{Value: source, Inclusive: true}
			rng.Upper = collections.IndexRangeBound{Value: source, Inclusive: true}
		case ns != "":
			indexName = "namespace"
			rng.Lower = collections.IndexRangeBound{Value: ns, Inclusive: true}
			rng.Upper = collections.IndexRangeBound{Value: ns, Inclusive: true}
		default:
			indexName = "row_key"
			rng.Lower.Unbounded = true
			rng.Upper.Unbounded = true
		}
	}

	hits := make([]FactHit, 0, topK)
	truncated := false
	scanned := 0

	_, err = col.ScanBorrowedDocumentsByIndexRange(indexName, rng, func(rec collections.BorrowedDocumentRecord) (bool, error) {
		if scanned&63 == 0 {
			if cErr := ctx.Err(); cErr != nil {
				return false, cErr
			}
		}
		scanned++
		jsonDoc, mErr := reader.JSON(rec.Document)
		if mErr != nil || len(jsonDoc) == 0 {
			return true, nil
		}
		var doc storedFactDoc
		if decodeStoredFactDoc(jsonDoc, &doc) != nil {
			return true, nil
		}
		if !matchesFactFilters(&doc, ns, source, subjectID, attr, val, opts.MinNum, opts.MaxNum) {
			return true, nil
		}
		if len(queryTerms) > 0 && !matchesFactQueryTerms(&doc, queryTerms) {
			return true, nil
		}
		if len(hits) >= topK {
			truncated = true
			return false, nil
		}
		hits = append(hits, FactHit{
			Namespace: doc.Namespace,
			Source:    doc.Source,
			SubjectID: doc.SubjectID,
			Attr:      doc.Attr,
			Value:     doc.Value,
			ValueNum:  doc.ValueNum,
			RowNum:    doc.RowNum,
		})
		return true, nil
	})
	if err != nil {
		return FactQueryResponse{}, err
	}

	return FactQueryResponse{
		Mode:      mode,
		Total:     len(hits),
		Truncated: truncated,
		ElapsedMs: float64(time.Since(start).Microseconds()) / 1000.0,
		Hits:      hits,
	}, nil
}

func matchesFactQueryTerms(doc *storedFactDoc, terms []string) bool {
	haystack := strings.ToLower(doc.Namespace + " " + doc.Source + " " + doc.SubjectID + " " + doc.Attr + " " + doc.Value)
	for _, t := range terms {
		if !strings.Contains(haystack, t) {
			return false
		}
	}
	return true
}
