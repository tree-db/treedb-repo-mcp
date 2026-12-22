package traces

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestSetCostSource(t *testing.T) {
	at := func(day string) int64 {
		d, err := time.Parse(time.DateOnly, day)
		if err != nil {
			t.Fatal(err)
		}
		return d.UnixNano()
	}
	now := at("2026-12-21")
	const m = 1_000_000
	codex := func(input, read, out int64, attrs string) SpanRecord {
		return SpanRecord{Client: "codex", SpanID: "log-1", Model: "gpt-6.2-sol", StartNs: now,
			InputTokens: input, CacheReadTokens: read, OutputTokens: out, AttributesJSON: attrs}
	}
	tests := map[string]struct {
		sp     SpanRecord
		want   float64
		source string
	}{
		"reported cost wins":                   {SpanRecord{Client: "agy", Model: "gemini-helium", InputTokens: m, CostUSD: 9}, 9, costReported},
		"reported free is not estimated":       {SpanRecord{Client: "agy", Model: "gemini-helium", StartNs: now, InputTokens: m, CostSource: costReported}, 0, costReported},
		"agy input excludes cached":            {SpanRecord{Client: "agy", Model: "gemini-helium-high", StartNs: now, InputTokens: m, CacheReadTokens: 2 * m, OutputTokens: m}, 1.50 + 0.15 + 7.50, costEstimated},
		"codex input includes cached":          {codex(200_000, 150_000, 10_000, ""), 0.05*2 + 0.15*0.10 + 0.01*10, costEstimated},
		"codex cache writes":                   {codex(200_000, 100_000, 0, `{"cache_write_token_count":50000}`), 0.05*2 + 0.1*0.10 + 0.05*2.50, costEstimated},
		"codex at the long limit":              {codex(272_000, 0, 0, ""), 0.272 * 2, costEstimated},
		"codex over the long limit":            {codex(272_001, 0, 1000, `{"service_tier":"default"}`), 0.272001*4 + 0.001*15, costEstimated},
		"codex paid tier is unknown":           {codex(1000, 0, 0, `{"service_tier":"priority"}`), 0, ""},
		"codex auto tier is unknown":           {codex(1000, 0, 0, `{"service_tier":"auto"}`), 0, ""},
		"served tier beats the asked one":      {codex(1_000, 0, 0, `{"service_tier":"auto","openai.response.service_tier":"default"}`), 0.002, costEstimated},
		"served at a paid tier":                {codex(1000, 0, 0, `{"service_tier":"default","gen_ai.openai.response.service_tier":"priority"}`), 0, ""},
		"served tiers disagree":                {codex(1000, 0, 0, `{"gen_ai.openai.response.service_tier":"priority","openai.response.service_tier":"default"}`), 0, ""},
		"served tiers disagree, other order":   {codex(1000, 0, 0, `{"openai.response.service_tier":"default","gen_ai.openai.response.service_tier":"priority"}`), 0, ""},
		"asked tiers disagree":                 {codex(1000, 0, 0, `{"gen_ai.openai.request.service_tier":"priority","openai.request.service_tier":"default"}`), 0, ""},
		"an empty served tier says nothing":    {codex(1000, 0, 0, `{"openai.response.service_tier":"","service_tier":"priority"}`), 0, ""},
		"asked for a paid tier over a default": {codex(1000, 0, 0, `{"service_tier":"default","openai.request.service_tier":"priority"}`), 0, ""},
		"asked for a paid tier":                {codex(1000, 0, 0, `{"openai.request.service_tier":"priority"}`), 0, ""},
		"agy thinking may be extra":            {SpanRecord{Client: "agy", Model: "gemini-helium", StartNs: now, InputTokens: m, ReasoningTokens: 1}, 0, ""},
		"codex impossible counts":              {codex(1000, 2000, 0, ""), 0, ""},
		"codex span repeats the log":           {SpanRecord{Client: "codex", SpanID: "abc", Model: "gpt-6.2-sol", StartNs: now, InputTokens: m}, 0, ""},
		"snapshot date":                        {SpanRecord{Client: "x", Model: "claude-haiku-4-5-20251001", StartNs: now, InputTokens: m}, 1, costEstimated},
		"other date form":                      {SpanRecord{Client: "x", Model: "GPT-6-luna-2026-10-01", StartNs: now, OutputTokens: m}, 0.50, costEstimated},
		"claude cache lifetimes":               {SpanRecord{Client: "claude-code", Model: "claude-opus-5-6", StartNs: now, CacheCreateTokens: 3 * m, AttributesJSON: `{"cache_creation_1h_tokens":"1000000"}`}, 2*5 + 8, costEstimated},
		"claude cache lifetime null":           {SpanRecord{Client: "claude-code", Model: "claude-opus-5-6", StartNs: now, CacheCreateTokens: 3 * m, AttributesJSON: `{"cache_creation_1h_tokens":null}`}, 0, ""},
		"claude cache lifetime zero":           {SpanRecord{Client: "claude-code", Model: "claude-opus-5-6", StartNs: now, CacheCreateTokens: 3 * m, AttributesJSON: `{"cache_creation_1h_tokens":0}`}, 3 * 5, costEstimated},
		"claude lifetime unknown":              {SpanRecord{Client: "claude-code", Model: "claude-opus-5-6", StartNs: now, CacheCreateTokens: m}, 0, ""},
		"claude fast mode":                     {SpanRecord{Client: "claude-code", Model: "claude-opus-5-6", StartNs: now, InputTokens: m, AttributesJSON: `{"speed":"fast"}`}, 0, ""},
		"escaped text is still read":           {SpanRecord{Client: "claude-code", Model: "claude-opus-5-6", StartNs: now, InputTokens: m, AttributesJSON: `{"speed":"f\u0061st"}`}, 0, ""},
		"unreadable attributes":                {codex(1000, 0, 0, `{"service_tier":`), 0, ""},
		"unknown client with cache":            {SpanRecord{Client: "x", Model: "gpt-6.2-sol", StartNs: now, InputTokens: m, CacheReadTokens: 1}, 0, ""},
		"pi claude write, no lifetime":         {SpanRecord{Client: "pi", Model: "claude-opus-5-6", StartNs: now, CacheCreateTokens: m}, 0, ""},
		"agy claude write, no lifetime":        {SpanRecord{Client: "agy", Model: "claude-sonnet-5-6-high", StartNs: now, CacheCreateTokens: m}, 0, ""},
		"pi claude read only":                  {SpanRecord{Client: "pi", Model: "claude-opus-5-6", StartNs: now, CacheReadTokens: m}, 0.20, costEstimated},
		"unknown model":                        {SpanRecord{Client: "agy", Model: "gemini-helium-pro", StartNs: now, InputTokens: m}, 0, ""},
		"similar name is not a match":          {SpanRecord{Client: "x", Model: "gpt-6.2-sol-mini", StartNs: now, InputTokens: m}, 0, ""},
		"level suffix is only for agy":         {SpanRecord{Client: "x", Model: "gemini-helium-high", StartNs: now, InputTokens: m}, 0, ""},
		"no tokens":                            {SpanRecord{Client: "agy", Model: "gemini-helium", StartNs: now}, 0, ""},
		"cache write before it is priced":      {SpanRecord{Client: "agy", Model: "gemini-4-neon", StartNs: at("2027-01-11"), CacheCreateTokens: m}, 0, ""},
		"cache write once it is priced":        {SpanRecord{Client: "agy", Model: "gemini-4-neon", StartNs: at("2027-01-12"), CacheCreateTokens: m}, 3.75, costEstimated},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			sp := tc.sp
			setCostSource(&sp)
			if math.Abs(sp.CostUSD-tc.want) > 1e-9 || sp.CostSource != tc.source {
				t.Fatalf("got $%v %q, want $%v %q", sp.CostUSD, sp.CostSource, tc.want, tc.source)
			}
			again := sp
			if setCostSource(&again); again.CostUSD != sp.CostUSD || again.CostSource != sp.CostSource {
				t.Fatalf("a second write changed it: $%v %q", again.CostUSD, again.CostSource)
			}
		})
	}
}

func TestModelPricesAreComplete(t *testing.T) {
	for i, p := range modelPrices {
		if p.input <= 0 || p.output <= p.input || p.cacheRead <= 0 || p.cacheRead >= p.input {
			t.Errorf("%s: rates look wrong: %+v", p.model, p.rates)
		}
		if (p.longOver > 0) != (p.long != rates{}) {
			t.Errorf("%s: long prices need a limit, and a limit needs long prices", p.model)
		}
		for _, q := range modelPrices[:i] {
			if q.model == p.model && q.from >= p.from {
				t.Errorf("%s: dates must increase", p.model)
			}
		}
	}
}

func TestCostSourceSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "traces-db")
	ts, err := OpenTraceStore(dir, TraceStoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixNano()
	if _, err := ts.WriteSpans(ctx, []SpanRecord{
		{TraceID: "est", SpanID: "a", Client: "agy", OpName: "chat", Model: "gemini-helium", InputTokens: 1_000_000, Status: "ok", StartNs: now},
		{TraceID: "est", SpanID: "b", Client: "agy", OpName: "chat", CostUSD: 1, Status: "ok", StartNs: now + 1},
		{TraceID: "rep", SpanID: "c", Client: "pi", OpName: "chat", CostUSD: 2, Status: "ok", StartNs: now},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ts.Close(); err != nil {
		t.Fatal(err)
	}
	if ts, err = OpenTraceStore(dir, TraceStoreOptions{}); err != nil {
		t.Fatal(err)
	}
	defer ts.Close()

	for _, want := range []struct {
		trace, span, source string
		cost                float64
		estimated           bool
	}{{"est", "a", costEstimated, 2.5, true}, {"rep", "c", costReported, 2, false}} {
		sp, found, err := ts.GetSpanScoped(ctx, want.trace, want.span, nil)
		if err != nil || !found || sp.CostSource != want.source {
			t.Fatalf("%s: found=%v err=%v source=%q", want.span, found, err, sp.CostSource)
		}
		tree, _, err := ts.GetTraceTree(ctx, want.trace, nil)
		if err != nil || tree.CostUSD != want.cost || tree.CostEstimated != want.estimated {
			t.Fatalf("%s tree: %+v err=%v", want.trace, tree, err)
		}
	}
	res, err := ts.ListTraces(ctx, ListTracesQuery{})
	if err != nil || len(res.Traces) != 2 {
		t.Fatalf("list: %+v err=%v", res, err)
	}
	for _, tr := range res.Traces {
		if tr.CostEstimated != (tr.TraceID == "est") {
			t.Fatalf("list: %+v", tr)
		}
	}
	if roll, err := ts.ComputeRollups(ctx, RollupQuery{}); err != nil || roll.CostUSD != 4.5 {
		t.Fatalf("rollup cost: %v err=%v", roll.CostUSD, err)
	}
}

func BenchmarkWriteSpansPriced(b *testing.B) {
	ctx := context.Background()
	ts, err := OpenTraceStore(b.TempDir(), TraceStoreOptions{})
	if err != nil {
		b.Fatal(err)
	}
	defer ts.Close()
	batch := make([]SpanRecord, 256)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		for j := range batch {
			batch[j] = SpanRecord{TraceID: "t", SpanID: "log-" + time.Duration(i*256+j).String(), Client: "codex", OpName: "chat",
				Model: "gpt-6.2-sol", InputTokens: 5000, CacheReadTokens: 4000, OutputTokens: 100, Status: "ok", StartNs: int64(i*256 + j),
				AttributesJSON: `{"event.name":"codex.sse_event","event.kind":"response.completed","cache_write_token_count":500,"terminal":"example"}`}
		}
		if _, err := ts.WriteSpans(ctx, batch); err != nil {
			b.Fatal(err)
		}
	}
}
