package traces

import (
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/buger/jsonparser"
)

func decodeClaudeLog(t *testing.T, resourceAttrs, attrs string) SpanRecord {
	t.Helper()
	payload := fmt.Sprintf(`{"resourceLogs":[{
		"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"claude-code"}}%s]},
		"scopeLogs":[{"logRecords":[{
			"timeUnixNano":"1700000100000000000",
			"body":{"stringValue":"claude_code.api_request"},
			"attributes":[{"key":"session.id","value":{"stringValue":"session-1"}},
				{"key":"event.name","value":{"stringValue":"api_request"}},
				{"key":"model","value":{"stringValue":"example-model"}}%s]
		}]}]
	}]}`, resourceAttrs, attrs)
	spans, rejected, err := DecodeOTLPLogsJSON([]byte(payload))
	if err != nil || rejected != 0 || len(spans) != 1 {
		t.Fatalf("DecodeOTLPLogsJSON: spans=%d rejected=%d err=%v", len(spans), rejected, err)
	}
	return spans[0]
}

func TestNormalizeClaudeLogMapsCostAndCacheTokens(t *testing.T) {
	rec := decodeClaudeLog(t, "", `,
		{"key":"cost_usd","value":{"doubleValue":0.25}},
		{"key":"cost_usd_micros","value":{"intValue":"250000"}},
		{"key":"cache_creation_tokens","value":{"intValue":"77"}}`)
	if rec.CostUSD != 0.25 {
		t.Errorf("CostUSD = %v, want 0.25", rec.CostUSD)
	}
	if rec.CacheCreateTokens != 77 {
		t.Errorf("CacheCreateTokens = %d, want 77", rec.CacheCreateTokens)
	}
	if v, err := jsonparser.GetInt([]byte(rec.AttributesJSON), "cost_usd_micros"); err != nil || v != 250000 {
		t.Errorf("cost_usd_micros = %d (err=%v), want it kept in attributes: %s", v, err, rec.AttributesJSON)
	}
}

func TestNormalizeIgnoresUnusableCost(t *testing.T) {
	for _, key := range []string{"cost_usd", "gen_ai.cost.usd", "gen_ai.usage.cost"} {
		for _, val := range []string{
			`{"doubleValue":-0.25}`, `{"stringValue":"NaN"}`, `{"stringValue":"+Inf"}`, `{"stringValue":"-Inf"}`, `{"stringValue":"n/a"}`,
		} {
			rec := decodeClaudeLog(t, "", fmt.Sprintf(`,{"key":%q,"value":%s}`, key, val))
			if rec.CostUSD != 0 {
				t.Errorf("%s=%s: CostUSD = %v, want 0", key, val, rec.CostUSD)
			}
		}
	}
}

func TestNormalizeKeepsReportedZeroCost(t *testing.T) {
	rec := decodeClaudeLog(t, "", `,{"key":"cost_usd","value":{"doubleValue":0}}`)
	if rec.CostUSD != 0 || rec.CostSource != costReported {
		t.Errorf("a cost of zero was reported: got $%v %q", rec.CostUSD, rec.CostSource)
	}
	if rec = decodeClaudeLog(t, "", ""); rec.CostSource != "" {
		t.Errorf("no cost was reported: got %q", rec.CostSource)
	}
}

func TestNormalizeRequestAttributeWins(t *testing.T) {
	const resource, request = `,{"key":"service_tier","value":{"stringValue":"default"}},{"key":"speed","value":{"stringValue":"fast"}}`,
		`{"key":"service_tier","value":{"stringValue":"priority"}}`
	spans, _, err := DecodeOTLPTracesJSON([]byte(`{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"app"}}` + resource + `]},
		"scopeSpans":[{"spans":[{"traceId":"abcdef0123456789abcdef0123456789","spanId":"1111222233334444","name":"x",
			"startTimeUnixNano":"1700000100000000000","attributes":[` + request + `]}]}]}]}`))
	if err != nil || len(spans) != 1 {
		t.Fatalf("DecodeOTLPTracesJSON: spans=%d err=%v", len(spans), err)
	}
	for _, rec := range []SpanRecord{spans[0], decodeClaudeLog(t, resource, ","+request)} {
		attrs, ok := readPriceAttrs(rec.AttributesJSON)
		if !ok || !reflect.DeepEqual(attrs.askedTiers, []string{"priority"}) || attrs.speed != "fast" {
			t.Errorf("%s: got %+v, want the request's tier and the resource's speed", rec.SpanID, attrs)
		}
	}
}

func TestNormalizeKeepsAttributesBesideNaN(t *testing.T) {
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		rec, ok := normalizeSpan(otlpResourceMeta{}, nil, otlpSpan{TraceID: "abcdef0123456789abcdef0123456789", SpanID: "1111222233334444", StartNs: 1, Attrs: []otlpAttr{
			{Key: "score", Kind: otlpValDouble, FltVal: v}, {Key: "service_tier", Kind: otlpValString, StrVal: "priority"},
		}})
		if attrs, read := readPriceAttrs(rec.AttributesJSON); !ok || !read || !reflect.DeepEqual(attrs.askedTiers, []string{"priority"}) {
			t.Errorf("%v: attributes were lost: %q", v, rec.AttributesJSON)
		}
	}
}

func TestNormalizePromptEventIsWork(t *testing.T) {
	for _, event := range []string{"claude_code.user_prompt", "user_prompt", "codex.user_prompt"} {
		rec, ok := normalizeLogRecord(otlpResourceMeta{}, nil, otlpScope{}, otlpLogRecord{TimeNs: 1, TraceID: "abcdef0123456789abcdef0123456789", EventName: event}, nil)
		if !ok || rec.OpName != "user_input" || !spanShowsWork(&rec) {
			t.Errorf("%s: op=%q ok=%v", event, rec.OpName, ok)
		}
	}
}

func TestNormalizeDropsAccountIdentifiers(t *testing.T) {
	const ids = `,
		{"key":"user.email","value":{"stringValue":"person@example.com"}},
		{"key":"user.id","value":{"stringValue":"synthetic-user"}},
		{"key":"user.account_id","value":{"stringValue":"synthetic-account"}},
		{"key":"user.account_uuid","value":{"stringValue":"synthetic-uuid"}},
		{"key":"organization.id","value":{"stringValue":"synthetic-org"}},
		{"key":"custom.tag","value":{"stringValue":"kept"}}`
	span := func(resourceAttrs, attrs string) SpanRecord {
		spans, _, err := DecodeOTLPTracesJSON([]byte(fmt.Sprintf(`{"resourceSpans":[{
			"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"app"}}%s]},
			"scopeSpans":[{"spans":[{"traceId":"abcdef0123456789abcdef0123456789","spanId":"1111222233334444",
				"name":"x","startTimeUnixNano":"1700000100000000000","endTimeUnixNano":"1700000100500000000",
				"attributes":[{"key":"treedb.owner_id","value":{"stringValue":"owner-1"}}%s]}]}]}]}`, resourceAttrs, attrs)))
		if err != nil || len(spans) != 1 {
			t.Fatalf("DecodeOTLPTracesJSON: spans=%d err=%v", len(spans), err)
		}
		if spans[0].OwnerID != "owner-1" {
			t.Errorf("OwnerID = %q, want owner-1", spans[0].OwnerID)
		}
		return spans[0]
	}
	for name, rec := range map[string]SpanRecord{
		"log attributes":           decodeClaudeLog(t, "", ids),
		"log resource attributes":  decodeClaudeLog(t, ids, ""),
		"span attributes":          span("", ids),
		"span resource attributes": span(ids, ""),
	} {
		for _, leaked := range []string{"person@example.com", "synthetic-", "user.", "organization.id"} {
			if strings.Contains(rec.AttributesJSON, leaked) {
				t.Errorf("%s: attributes contain %q: %s", name, leaked, rec.AttributesJSON)
			}
		}
		if v, err := jsonparser.GetString([]byte(rec.AttributesJSON), "custom.tag"); err != nil || v != "kept" {
			t.Errorf("%s: custom.tag = %q (err=%v), want it preserved", name, v, err)
		}
	}
}
