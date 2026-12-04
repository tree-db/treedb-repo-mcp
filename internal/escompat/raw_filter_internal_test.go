package escompat

import "testing"

func TestRawFilterTypeAndDottedKeySemantics(t *testing.T) {
	raw := []byte(`{"priority":8,"build.version":7,"status":null,"nested":{"code":"ok"}}`)

	// JSON null must match nil term, NOT non-nil term.
	if matched, handled := rawJSONMatchesFilterClause(raw, &QueryClause{Kind: QueryTerm, Field: "status", Value: nil}); !handled || !matched {
		t.Fatalf("null term nil: got matched=%v handled=%v, want true/true", matched, handled)
	}
	if matched, handled := rawJSONMatchesFilterClause(raw, &QueryClause{Kind: QueryTerm, Field: "status", Value: "null"}); !handled || matched {
		t.Fatalf("null term \"null\": got matched=%v handled=%v, want false/true", matched, handled)
	}

	// Numeric field must match numeric term, NOT string term.
	if matched, handled := rawJSONMatchesFilterClause(raw, &QueryClause{Kind: QueryTerm, Field: "priority", Value: float64(8)}); !handled || !matched {
		t.Fatalf("numeric term 8: got matched=%v handled=%v, want true/true", matched, handled)
	}
	if matched, handled := rawJSONMatchesFilterClause(raw, &QueryClause{Kind: QueryTerm, Field: "priority", Value: "8"}); !handled || matched {
		t.Fatalf("string term \"8\" against numeric field: got matched=%v handled=%v, want false/true", matched, handled)
	}

	// Literal dotted key must be checked before nested traversal.
	if matched, handled := rawJSONMatchesFilterClause(raw, &QueryClause{Kind: QueryTerm, Field: "build.version", Value: float64(7)}); !handled || !matched {
		t.Fatalf("literal dotted key term: got matched=%v handled=%v, want true/true", matched, handled)
	}
	if matched, handled := rawJSONMatchesFilterClause(raw, &QueryClause{Kind: QueryRange, Range: &RangeBound{Field: "build.version", GTE: float64(7), HasGTE: true}}); !handled || !matched {
		t.Fatalf("literal dotted key range: got matched=%v handled=%v, want true/true", matched, handled)
	}
	// Nested dotted path must still resolve when no literal dotted key exists.
	if matched, handled := rawJSONMatchesFilterClause(raw, &QueryClause{Kind: QueryTerm, Field: "nested.code", Value: "ok"}); !handled || !matched {
		t.Fatalf("nested dotted path: got matched=%v handled=%v, want true/true", matched, handled)
	}

	// fuseRRF must retain Source when merging a hit whose Source was nil in the first list.
	fused := fuseRRF([][]internalHit{
		{{Index: "idx", ID: "b", Score: 1.0, Source: nil}},
		{{Index: "idx", ID: "b", Score: 0.9, Source: map[string]any{"title": "retained"}}},
	}, 60)
	if len(fused) != 1 || fused[0].Source == nil || fused[0].Source["title"] != "retained" {
		t.Fatalf("fuseRRF lost Source: %+v", fused)
	}
}
