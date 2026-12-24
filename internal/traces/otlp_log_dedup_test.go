package traces

import (
	"bytes"
	"context"
	"encoding/hex"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func buildLogExportProto(t *testing.T, resAttrs [][]byte, logRecords [][]byte) []byte {
	t.Helper()
	var res []byte
	for _, kv := range resAttrs {
		res = pbAppendBytes(res, 1, kv)
	}
	var sl []byte
	for _, lr := range logRecords {
		sl = pbAppendBytes(sl, 2, lr)
	}
	var rl []byte
	if len(res) > 0 {
		rl = pbAppendBytes(rl, 1, res)
	}
	rl = pbAppendBytes(rl, 2, sl)
	var req []byte
	req = pbAppendBytes(req, 1, rl)
	return req
}

func buildPBLogRecord(t *testing.T, traceIDHex, spanIDHex, eventName, body string, timeNs uint64, attrs [][]byte) []byte {
	t.Helper()
	var lr []byte
	if timeNs != 0 {
		lr = pbAppendFixed64(lr, 1, timeNs)
	}
	if body != "" {
		var bodyAV []byte
		bodyAV = pbAppendString(bodyAV, 1, body)
		lr = pbAppendBytes(lr, 5, bodyAV)
	}
	for _, kv := range attrs {
		lr = pbAppendBytes(lr, 6, kv)
	}
	if traceIDHex != "" {
		tid, err := hex.DecodeString(traceIDHex)
		if err != nil {
			t.Fatalf("decode traceIDHex: %v", err)
		}
		lr = pbAppendBytes(lr, 9, tid)
	}
	if spanIDHex != "" {
		sid, err := hex.DecodeString(spanIDHex)
		if err != nil {
			t.Fatalf("decode spanIDHex: %v", err)
		}
		lr = pbAppendBytes(lr, 10, sid)
	}
	if eventName != "" {
		lr = pbAppendString(lr, 12, eventName)
	}
	return lr
}

func TestOTLPLogExport_RepeatedDeliveryDoesNotDoubleCount(t *testing.T) {
	const (
		traceID      = "0102030405060708090a0b0c0d0e0f10"
		parentSpanID = "a1a2a3a4a5a6a7a8"
		tsNs         = uint64(1700000100000000000)
	)

	jsonPayload := []byte(`{
		"resourceLogs": [{
			"resource": {
				"attributes": [
					{"key": "service.name", "value": {"stringValue": "claude-code"}}
				]
			},
			"scopeLogs": [{
				"logRecords": [
					{
						"timeUnixNano": "1700000100000000000",
						"traceId": "` + traceID + `",
						"spanId": "` + parentSpanID + `",
						"eventName": "claude_code.api_request",
						"body": {"stringValue": "api_request_1"},
						"attributes": [
							{"key": "model", "value": {"stringValue": "claude-sonnet-4-6"}},
							{"key": "input_tokens", "value": {"intValue": "1000"}},
							{"key": "output_tokens", "value": {"intValue": "250"}},
							{"key": "cost_usd", "value": {"doubleValue": 0.125}}
						]
					},
					{
						"timeUnixNano": "1700000101000000000",
						"traceId": "` + traceID + `",
						"spanId": "` + parentSpanID + `",
						"eventName": "claude_code.api_request",
						"body": {"stringValue": "api_request_2"},
						"attributes": [
							{"key": "model", "value": {"stringValue": "claude-sonnet-4-6"}},
							{"key": "input_tokens", "value": {"intValue": "400"}},
							{"key": "output_tokens", "value": {"intValue": "100"}},
							{"key": "cost_usd", "value": {"doubleValue": 0.05}}
						]
					}
				]
			}]
		}]
	}`)

	protoPayload := buildLogExportProto(t,
		[][]byte{pbKVString("service.name", "claude-code")},
		[][]byte{
			buildPBLogRecord(t, traceID, parentSpanID, "claude_code.api_request", "api_request_1", tsNs, [][]byte{
				pbKVString("model", "claude-sonnet-4-6"),
				pbKVInt("input_tokens", 1000),
				pbKVInt("output_tokens", 250),
				pbKVDouble("cost_usd", 0.125),
			}),
			buildPBLogRecord(t, traceID, parentSpanID, "claude_code.api_request", "api_request_2", tsNs+1_000_000_000, [][]byte{
				pbKVString("model", "claude-sonnet-4-6"),
				pbKVInt("input_tokens", 400),
				pbKVInt("output_tokens", 100),
				pbKVDouble("cost_usd", 0.05),
			}),
		},
	)

	cases := []struct {
		name        string
		contentType string
		payload     []byte
		decode      func([]byte) ([]SpanRecord, int, error)
	}{
		{"json", "application/json", jsonPayload, DecodeOTLPLogsJSON},
		{"protobuf", "application/x-protobuf", protoPayload, DecodeOTLPLogsProto},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()

			// 1. Direct decode + WriteSpans twice.
			first, rej1, err := tc.decode(tc.payload)
			if err != nil || rej1 != 0 || len(first) != 2 {
				t.Fatalf("first decode: spans=%d rej=%d err=%v", len(first), rej1, err)
			}
			second, rej2, err := tc.decode(tc.payload)
			if err != nil || rej2 != 0 || len(second) != 2 {
				t.Fatalf("second decode: spans=%d rej=%d err=%v", len(second), rej2, err)
			}
			for i := range first {
				if first[i].SpanID != second[i].SpanID {
					t.Fatalf("span[%d] ID changed across deliveries: %q vs %q", i, first[i].SpanID, second[i].SpanID)
				}
				if !strings.HasPrefix(first[i].SpanID, "log-") {
					t.Fatalf("span[%d] ID = %q, want log- prefix", i, first[i].SpanID)
				}
			}

			res1, err := ts.WriteSpans(ctx, first)
			if err != nil {
				t.Fatalf("first WriteSpans: %v", err)
			}
			if res1.Accepted != 2 || res1.Duplicates != 0 || res1.Rejected != 0 {
				t.Fatalf("first WriteResult = %+v, want Accepted=2 Duplicates=0 Rejected=0", res1)
			}

			res2, err := ts.WriteSpans(ctx, second)
			if err != nil {
				t.Fatalf("second WriteSpans err = %v, want nil", err)
			}
			if res2.Accepted != 0 || res2.Duplicates != 2 || res2.Rejected != 0 {
				t.Fatalf("second WriteResult = %+v, want Accepted=0 Duplicates=2 Rejected=0", res2)
			}

			// 2. Also resend via HTTP POST /v1/logs to exercise full OTLPHandler path.
			h := NewOTLPHandler(ts, OTLPOptions{QueueSize: 32, BatchSize: 16, FlushInterval: 10 * time.Millisecond})
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/logs", bytes.NewReader(tc.payload))
			req.Header.Set("Content-Type", tc.contentType)
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("HTTP retry status = %d, body=%q", rec.Code, rec.Body.String())
			}
			shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := h.Shutdown(shutCtx); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}

			tree, ok, err := ts.GetTraceTree(ctx, traceID, nil)
			if err != nil || !ok {
				t.Fatalf("GetTraceTree: ok=%v err=%v", ok, err)
			}
			if tree.SpanCount != 2 {
				t.Fatalf("SpanCount = %d, want 2", tree.SpanCount)
			}
			if tree.InputTokens != 1400 || tree.OutputTokens != 350 {
				t.Fatalf("tokens = (%d, %d), want (1400, 350)", tree.InputTokens, tree.OutputTokens)
			}
			if math.Abs(tree.CostUSD-0.175) > 1e-9 {
				t.Fatalf("CostUSD = %v, want 0.175", tree.CostUSD)
			}
		})
	}
}

func TestOTLPLogExport_DifferentEventsWithSameTraceParentNameTimeStaySeparate(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	const (
		traceID      = "11112222333344445555666677778888"
		parentSpanID = "9999aaaabbbbcccc"
	)

	// Two different log events with identical traceId, spanId, eventName, and timeUnixNano,
	// differing only in body / attributes.
	payload := []byte(`{
		"resourceLogs": [{
			"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "codex"}}]},
			"scopeLogs": [{
				"logRecords": [
					{
						"timeUnixNano": "1700000200000000000",
						"traceId": "` + traceID + `",
						"spanId": "` + parentSpanID + `",
						"eventName": "codex.tool_decision",
						"body": {"stringValue": "tool_call_alpha"},
						"attributes": [
							{"key": "tool_name", "value": {"stringValue": "read_file"}},
							{"key": "input_tokens", "value": {"intValue": "100"}}
						]
					},
					{
						"timeUnixNano": "1700000200000000000",
						"traceId": "` + traceID + `",
						"spanId": "` + parentSpanID + `",
						"eventName": "codex.tool_decision",
						"body": {"stringValue": "tool_call_beta"},
						"attributes": [
							{"key": "tool_name", "value": {"stringValue": "edit_file"}},
							{"key": "input_tokens", "value": {"intValue": "200"}}
						]
					}
				]
			}]
		}]
	}`)

	spans, rej, err := DecodeOTLPLogsJSON(payload)
	if err != nil || rej != 0 || len(spans) != 2 {
		t.Fatalf("DecodeOTLPLogsJSON: spans=%d rej=%d err=%v", len(spans), rej, err)
	}
	if spans[0].SpanID == spans[1].SpanID {
		t.Fatalf("different log events collided on SpanID %q", spans[0].SpanID)
	}

	res, err := ts.WriteSpans(ctx, spans)
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	if res.Accepted != 2 || res.Duplicates != 0 {
		t.Fatalf("WriteResult = %+v, want Accepted=2 Duplicates=0", res)
	}

	records, err := ts.ListByTraceID(ctx, traceID)
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("persisted records = %d, want 2", len(records))
	}
}

func TestOTLPLogExport_IdenticalEventsWithinSingleExportAndResend(t *testing.T) {
	const (
		traceID      = "22223333444455556666777788889999"
		parentSpanID = "aaaa1111bbbb2222"
		tsNs         = uint64(1700000300000000000)
	)

	jsonPayload := []byte(`{
		"resourceLogs": [{
			"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "claude-code"}}]},
			"scopeLogs": [{
				"logRecords": [
					{
						"timeUnixNano": "1700000300000000000",
						"traceId": "` + traceID + `",
						"spanId": "` + parentSpanID + `",
						"eventName": "claude_code.api_request",
						"body": {"stringValue": "identical_event"},
						"attributes": [
							{"key": "model", "value": {"stringValue": "claude-sonnet-4-6"}},
							{"key": "input_tokens", "value": {"intValue": "50"}},
							{"key": "cost_usd", "value": {"doubleValue": 0.01}}
						]
					},
					{
						"timeUnixNano": "1700000300000000000",
						"traceId": "` + traceID + `",
						"spanId": "` + parentSpanID + `",
						"eventName": "claude_code.api_request",
						"body": {"stringValue": "identical_event"},
						"attributes": [
							{"key": "model", "value": {"stringValue": "claude-sonnet-4-6"}},
							{"key": "input_tokens", "value": {"intValue": "50"}},
							{"key": "cost_usd", "value": {"doubleValue": 0.01}}
						]
					}
				]
			}]
		}]
	}`)

	lr := buildPBLogRecord(t, traceID, parentSpanID, "claude_code.api_request", "identical_event", tsNs, [][]byte{
		pbKVString("model", "claude-sonnet-4-6"),
		pbKVInt("input_tokens", 50),
		pbKVDouble("cost_usd", 0.01),
	})
	protoPayload := buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{lr, lr})

	for _, tc := range []struct {
		name    string
		payload []byte
		decode  func([]byte) ([]SpanRecord, int, error)
	}{
		{"json", jsonPayload, DecodeOTLPLogsJSON},
		{"protobuf", protoPayload, DecodeOTLPLogsProto},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()

			// First delivery: two identical log events in one export -> both stored with distinct IDs.
			first, rej, err := tc.decode(tc.payload)
			if err != nil || rej != 0 || len(first) != 2 {
				t.Fatalf("first decode: spans=%d rej=%d err=%v", len(first), rej, err)
			}
			if first[0].SpanID == first[1].SpanID {
				t.Fatalf("two identical events in one export got same SpanID %q", first[0].SpanID)
			}
			res1, err := ts.WriteSpans(ctx, first)
			if err != nil {
				t.Fatalf("first WriteSpans: %v", err)
			}
			if res1.Accepted != 2 || res1.Duplicates != 0 {
				t.Fatalf("first WriteResult = %+v, want Accepted=2 Duplicates=0", res1)
			}

			// Second delivery of the exact same export: neither stored again.
			second, rej, err := tc.decode(tc.payload)
			if err != nil || rej != 0 || len(second) != 2 {
				t.Fatalf("second decode: spans=%d rej=%d err=%v", len(second), rej, err)
			}
			if second[0].SpanID != first[0].SpanID || second[1].SpanID != first[1].SpanID {
				t.Fatalf("resend IDs mismatch: got [%q, %q], want [%q, %q]",
					second[0].SpanID, second[1].SpanID, first[0].SpanID, first[1].SpanID)
			}
			res2, err := ts.WriteSpans(ctx, second)
			if err != nil {
				t.Fatalf("second WriteSpans: %v", err)
			}
			if res2.Accepted != 0 || res2.Duplicates != 2 {
				t.Fatalf("second WriteResult = %+v, want Accepted=0 Duplicates=2", res2)
			}

			tree, ok, err := ts.GetTraceTree(ctx, traceID, nil)
			if err != nil || !ok {
				t.Fatalf("GetTraceTree: ok=%v err=%v", ok, err)
			}
			if tree.SpanCount != 2 {
				t.Fatalf("SpanCount = %d, want 2", tree.SpanCount)
			}
			if tree.InputTokens != 100 {
				t.Fatalf("InputTokens = %d, want 100", tree.InputTokens)
			}
			if math.Abs(tree.CostUSD-0.02) > 1e-9 {
				t.Fatalf("CostUSD = %v, want 0.02", tree.CostUSD)
			}
		})
	}
}

func TestOTLPLogExport_MixedOldAndNewStoresOnlyNew(t *testing.T) {
	ctx := context.Background()
	ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	const traceID = "3333444455556666777788889999aaaa"
	recA := `{
		"timeUnixNano": "1700000400000000000",
		"traceId": "` + traceID + `",
		"eventName": "claude_code.api_request",
		"body": {"stringValue": "event-A"},
		"attributes": [
			{"key": "input_tokens", "value": {"intValue": "100"}},
			{"key": "cost_usd", "value": {"doubleValue": 0.10}}
		]
	}`
	recB := `{
		"timeUnixNano": "1700000401000000000",
		"traceId": "` + traceID + `",
		"eventName": "claude_code.api_request",
		"body": {"stringValue": "event-B"},
		"attributes": [
			{"key": "input_tokens", "value": {"intValue": "200"}},
			{"key": "cost_usd", "value": {"doubleValue": 0.20}}
		]
	}`
	recC := `{
		"timeUnixNano": "1700000402000000000",
		"traceId": "` + traceID + `",
		"eventName": "claude_code.api_request",
		"body": {"stringValue": "event-C"},
		"attributes": [
			{"key": "input_tokens", "value": {"intValue": "300"}},
			{"key": "cost_usd", "value": {"doubleValue": 0.30}}
		]
	}`
	wrap := func(records ...string) []byte {
		return []byte(`{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"claude-code"}}]},"scopeLogs":[{"logRecords":[` + strings.Join(records, ",") + `]}]}]}`)
	}

	// Export 1: [A, B]
	spans1, rej, err := DecodeOTLPLogsJSON(wrap(recA, recB))
	if err != nil || rej != 0 || len(spans1) != 2 {
		t.Fatalf("export 1 decode: spans=%d rej=%d err=%v", len(spans1), rej, err)
	}
	res1, err := ts.WriteSpans(ctx, spans1)
	if err != nil || res1.Accepted != 2 || res1.Duplicates != 0 {
		t.Fatalf("export 1 WriteSpans: res=%+v err=%v", res1, err)
	}

	// Export 2: [B, C] (note B is now at index 0 instead of index 1).
	spans2, rej, err := DecodeOTLPLogsJSON(wrap(recB, recC))
	if err != nil || rej != 0 || len(spans2) != 2 {
		t.Fatalf("export 2 decode: spans=%d rej=%d err=%v", len(spans2), rej, err)
	}
	res2, err := ts.WriteSpans(ctx, spans2)
	if err != nil {
		t.Fatalf("export 2 WriteSpans err = %v, want nil", err)
	}
	if res2.Accepted != 1 || res2.Duplicates != 1 || res2.Rejected != 0 {
		t.Fatalf("export 2 WriteResult = %+v, want Accepted=1 Duplicates=1 Rejected=0", res2)
	}

	tree, ok, err := ts.GetTraceTree(ctx, traceID, nil)
	if err != nil || !ok {
		t.Fatalf("GetTraceTree: ok=%v err=%v", ok, err)
	}
	if tree.SpanCount != 3 {
		t.Fatalf("SpanCount = %d, want 3", tree.SpanCount)
	}
	if tree.InputTokens != 600 {
		t.Fatalf("InputTokens = %d, want 600", tree.InputTokens)
	}
	if math.Abs(tree.CostUSD-0.60) > 1e-9 {
		t.Fatalf("CostUSD = %v, want 0.60", tree.CostUSD)
	}
}

func TestOTLPLogExport_AttributeOrderCanonical(t *testing.T) {
	const traceID = "444455556666777788889999aaaabbbb"

	payloadOrder1 := []byte(`{
		"resourceLogs": [{
			"resource": {
				"attributes": [
					{"key": "service.name", "value": {"stringValue": "claude-code"}},
					{"key": "host.name", "value": {"stringValue": "dev-box"}}
				]
			},
			"scopeLogs": [{
				"logRecords": [{
					"timeUnixNano": "1700000500000000000",
					"traceId": "` + traceID + `",
					"eventName": "claude_code.api_request",
					"body": {"stringValue": "canonical-check"},
					"attributes": [
						{"key": "a.key", "value": {"stringValue": "val-a"}},
						{"key": "b.key", "value": {"intValue": "42"}},
						{"key": "c.key", "value": {"doubleValue": 1.5}},
						{"key": "d.key", "value": {"boolValue": true}}
					]
				}]
			}]
		}]
	}`)

	payloadOrder2 := []byte(`{
		"resourceLogs": [{
			"resource": {
				"attributes": [
					{"key": "host.name", "value": {"stringValue": "dev-box"}},
					{"key": "service.name", "value": {"stringValue": "claude-code"}}
				]
			},
			"scopeLogs": [{
				"logRecords": [{
					"timeUnixNano": "1700000500000000000",
					"traceId": "` + traceID + `",
					"eventName": "claude_code.api_request",
					"body": {"stringValue": "canonical-check"},
					"attributes": [
						{"key": "d.key", "value": {"boolValue": true}},
						{"key": "c.key", "value": {"doubleValue": 1.5}},
						{"key": "b.key", "value": {"intValue": "42"}},
						{"key": "a.key", "value": {"stringValue": "val-a"}}
					]
				}]
			}]
		}]
	}`)

	spans1, rej1, err := DecodeOTLPLogsJSON(payloadOrder1)
	if err != nil || rej1 != 0 || len(spans1) != 1 {
		t.Fatalf("order1 decode: spans=%d rej=%d err=%v", len(spans1), rej1, err)
	}
	spans2, rej2, err := DecodeOTLPLogsJSON(payloadOrder2)
	if err != nil || rej2 != 0 || len(spans2) != 1 {
		t.Fatalf("order2 decode: spans=%d rej=%d err=%v", len(spans2), rej2, err)
	}
	if spans1[0].SpanID != spans2[0].SpanID {
		t.Fatalf("SpanID depended on attribute order: %q vs %q", spans1[0].SpanID, spans2[0].SpanID)
	}
}

func buildPBScope(name, version string, attrs [][]byte) []byte {
	var sc []byte
	if name != "" {
		sc = pbAppendString(sc, 1, name)
	}
	if version != "" {
		sc = pbAppendString(sc, 2, version)
	}
	for _, kv := range attrs {
		sc = pbAppendBytes(sc, 3, kv)
	}
	return sc
}

func buildLogExportProtoWithScope(t *testing.T, resAttrs [][]byte, scope []byte, logRecords [][]byte) []byte {
	t.Helper()
	var res []byte
	for _, kv := range resAttrs {
		res = pbAppendBytes(res, 1, kv)
	}
	var sl []byte
	if len(scope) > 0 {
		sl = pbAppendBytes(sl, 1, scope)
	}
	for _, lr := range logRecords {
		sl = pbAppendBytes(sl, 2, lr)
	}
	var rl []byte
	if len(res) > 0 {
		rl = pbAppendBytes(rl, 1, res)
	}
	rl = pbAppendBytes(rl, 2, sl)
	var req []byte
	req = pbAppendBytes(req, 1, rl)
	return req
}

func buildPBLogRecordWithBodyAV(t *testing.T, traceIDHex, eventName string, timeNs uint64, bodyAV []byte) []byte {
	t.Helper()
	var lr []byte
	if timeNs != 0 {
		lr = pbAppendFixed64(lr, 1, timeNs)
	}
	if len(bodyAV) > 0 {
		lr = pbAppendBytes(lr, 5, bodyAV)
	}
	if traceIDHex != "" {
		tid, err := hex.DecodeString(traceIDHex)
		if err != nil {
			t.Fatalf("decode traceIDHex: %v", err)
		}
		lr = pbAppendBytes(lr, 9, tid)
	}
	if eventName != "" {
		lr = pbAppendString(lr, 12, eventName)
	}
	return lr
}

func TestOTLPLogExport_UntimestampedRecordsNotDeduplicatedAcrossExports(t *testing.T) {
	const traceID = "55556666777788889999aaaabbbbcccc"

	jsonPayload := []byte(`{
		"resourceLogs": [{
			"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "claude-code"}}]},
			"scopeLogs": [{
				"logRecords": [{
					"traceId": "` + traceID + `",
					"eventName": "claude_code.user_prompt",
					"body": {"stringValue": "yes"}
				}]
			}]
		}]
	}`)

	protoPayload := buildLogExportProto(t,
		[][]byte{pbKVString("service.name", "claude-code")},
		[][]byte{buildPBLogRecord(t, traceID, "", "claude_code.user_prompt", "yes", 0, nil)},
	)

	for _, tc := range []struct {
		name    string
		payload []byte
		decode  func([]byte) ([]SpanRecord, int, error)
	}{
		{"json", jsonPayload, DecodeOTLPLogsJSON},
		{"protobuf", protoPayload, DecodeOTLPLogsProto},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()

			spans1, rej1, err := tc.decode(tc.payload)
			if err != nil || rej1 != 0 || len(spans1) != 1 {
				t.Fatalf("first decode: spans=%d rej=%d err=%v", len(spans1), rej1, err)
			}
			spans2, rej2, err := tc.decode(tc.payload)
			if err != nil || rej2 != 0 || len(spans2) != 1 {
				t.Fatalf("second decode: spans=%d rej=%d err=%v", len(spans2), rej2, err)
			}
			if spans1[0].SpanID == spans2[0].SpanID {
				t.Fatalf("untimestamped log records collided across separate exports on SpanID %q", spans1[0].SpanID)
			}

			res1, err := ts.WriteSpans(ctx, spans1)
			if err != nil || res1.Accepted != 1 || res1.Duplicates != 0 {
				t.Fatalf("first WriteSpans: res=%+v err=%v", res1, err)
			}
			res2, err := ts.WriteSpans(ctx, spans2)
			if err != nil || res2.Accepted != 1 || res2.Duplicates != 0 {
				t.Fatalf("second WriteSpans: res=%+v err=%v", res2, err)
			}

			records, err := ts.ListByTraceID(ctx, traceID)
			if err != nil {
				t.Fatalf("ListByTraceID: %v", err)
			}
			if len(records) != 2 {
				t.Fatalf("persisted records = %d, want 2", len(records))
			}
		})
	}
}

func TestOTLPLogExport_TypedBodyValuesStayDistinct(t *testing.T) {
	const (
		traceID = "6666777788889999aaaabbbbccccdddd"
		tsNs    = uint64(1700000600000000000)
	)

	wrapJSON := func(bodyField string) []byte {
		return []byte(`{
			"resourceLogs": [{
				"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "claude-code"}}]},
				"scopeLogs": [{
					"logRecords": [{
						"timeUnixNano": "1700000600000000000",
						"traceId": "` + traceID + `",
						"eventName": "test.typed_body",
						` + bodyField + `
					}]
				}]
			}]
		}`)
	}

	var pbInt1, pbStr1, pbBytesYWJj, pbStrYWJj []byte
	pbInt1 = pbAppendVarint(pbInt1, 3, 1)
	pbStr1 = pbAppendString(pbStr1, 1, "1")
	pbBytesYWJj = pbAppendBytes(pbBytesYWJj, 7, []byte("abc")) // base64 "YWJj"
	pbStrYWJj = pbAppendString(pbStrYWJj, 1, "YWJj")

	for _, tc := range []struct {
		name     string
		payloads [][]byte
		decode   func([]byte) ([]SpanRecord, int, error)
	}{
		{
			name: "json",
			payloads: [][]byte{
				wrapJSON(`"body": {"intValue": "1"}`),
				wrapJSON(`"body": {"stringValue": "1"}`),
				wrapJSON(`"body": {"bytesValue": "YWJj"}`),
				wrapJSON(`"body": {"stringValue": "YWJj"}`),
			},
			decode: DecodeOTLPLogsJSON,
		},
		{
			name: "protobuf",
			payloads: [][]byte{
				buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.typed_body", tsNs, pbInt1)}),
				buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.typed_body", tsNs, pbStr1)}),
				buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.typed_body", tsNs, pbBytesYWJj)}),
				buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.typed_body", tsNs, pbStrYWJj)}),
			},
			decode: DecodeOTLPLogsProto,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()

			seenIDs := make(map[string]int, len(tc.payloads))
			for i, p := range tc.payloads {
				spans, rej, err := tc.decode(p)
				if err != nil || rej != 0 || len(spans) != 1 {
					t.Fatalf("payload[%d] decode: spans=%d rej=%d err=%v", i, len(spans), rej, err)
				}
				if prev, dup := seenIDs[spans[0].SpanID]; dup {
					t.Fatalf("payload[%d] collided with payload[%d] on SpanID %q", i, prev, spans[0].SpanID)
				}
				seenIDs[spans[0].SpanID] = i

				res, err := ts.WriteSpans(ctx, spans)
				if err != nil || res.Accepted != 1 || res.Duplicates != 0 {
					t.Fatalf("payload[%d] WriteSpans: res=%+v err=%v", i, res, err)
				}
			}

			records, err := ts.ListByTraceID(ctx, traceID)
			if err != nil {
				t.Fatalf("ListByTraceID: %v", err)
			}
			if len(records) != len(tc.payloads) {
				t.Fatalf("persisted records = %d, want %d", len(records), len(tc.payloads))
			}
		})
	}
}

func TestOTLPLogExport_DifferentScopesStaySeparateAndReplayDeduplicates(t *testing.T) {
	const (
		traceID = "777788889999aaaabbbbccccddddeeee"
		tsNs    = uint64(1700000700000000000)
	)

	jsonScopeA := []byte(`{
		"resourceLogs": [{
			"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "claude-code"}}]},
			"scopeLogs": [{
				"scope": {
					"name": "scope.alpha",
					"version": "1.0.0",
					"attributes": [
						{"key": "s.a", "value": {"stringValue": "1"}},
						{"key": "s.b", "value": {"stringValue": "2"}}
					]
				},
				"logRecords": [{
					"timeUnixNano": "1700000700000000000",
					"traceId": "` + traceID + `",
					"eventName": "claude_code.api_request",
					"body": {"stringValue": "same-record"},
					"attributes": [{"key": "input_tokens", "value": {"intValue": "100"}}]
				}]
			}]
		}]
	}`)

	// Same scope as jsonScopeA but with scope attributes in reversed order and "scope" after "logRecords".
	jsonScopeAReplay := []byte(`{
		"resourceLogs": [{
			"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "claude-code"}}]},
			"scopeLogs": [{
				"logRecords": [{
					"timeUnixNano": "1700000700000000000",
					"traceId": "` + traceID + `",
					"eventName": "claude_code.api_request",
					"body": {"stringValue": "same-record"},
					"attributes": [{"key": "input_tokens", "value": {"intValue": "100"}}]
				}],
				"scope": {
					"name": "scope.alpha",
					"version": "1.0.0",
					"attributes": [
						{"key": "s.b", "value": {"stringValue": "2"}},
						{"key": "s.a", "value": {"stringValue": "1"}}
					]
				}
			}]
		}]
	}`)

	jsonScopeB := []byte(`{
		"resourceLogs": [{
			"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "claude-code"}}]},
			"scopeLogs": [{
				"scope": {
					"name": "scope.beta",
					"version": "1.0.0",
					"attributes": [
						{"key": "s.a", "value": {"stringValue": "1"}},
						{"key": "s.b", "value": {"stringValue": "2"}}
					]
				},
				"logRecords": [{
					"timeUnixNano": "1700000700000000000",
					"traceId": "` + traceID + `",
					"eventName": "claude_code.api_request",
					"body": {"stringValue": "same-record"},
					"attributes": [{"key": "input_tokens", "value": {"intValue": "100"}}]
				}]
			}]
		}]
	}`)

	lrPB := buildPBLogRecord(t, traceID, "", "claude_code.api_request", "same-record", tsNs, [][]byte{
		pbKVInt("input_tokens", 100),
	})
	protoScopeA := buildLogExportProtoWithScope(t,
		[][]byte{pbKVString("service.name", "claude-code")},
		buildPBScope("scope.alpha", "1.0.0", [][]byte{pbKVString("s.a", "1"), pbKVString("s.b", "2")}),
		[][]byte{lrPB},
	)
	protoScopeAReplay := buildLogExportProtoWithScope(t,
		[][]byte{pbKVString("service.name", "claude-code")},
		buildPBScope("scope.alpha", "1.0.0", [][]byte{pbKVString("s.b", "2"), pbKVString("s.a", "1")}),
		[][]byte{lrPB},
	)
	protoScopeB := buildLogExportProtoWithScope(t,
		[][]byte{pbKVString("service.name", "claude-code")},
		buildPBScope("scope.beta", "1.0.0", [][]byte{pbKVString("s.a", "1"), pbKVString("s.b", "2")}),
		[][]byte{lrPB},
	)

	for _, tc := range []struct {
		name         string
		scopeA       []byte
		scopeAReplay []byte
		scopeB       []byte
		decode       func([]byte) ([]SpanRecord, int, error)
	}{
		{"json", jsonScopeA, jsonScopeAReplay, jsonScopeB, DecodeOTLPLogsJSON},
		{"protobuf", protoScopeA, protoScopeAReplay, protoScopeB, DecodeOTLPLogsProto},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ts, err := OpenTraceStore(filepath.Join(t.TempDir(), "traces-db"), TraceStoreOptions{})
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()

			spansA, rej, err := tc.decode(tc.scopeA)
			if err != nil || rej != 0 || len(spansA) != 1 {
				t.Fatalf("scopeA decode: spans=%d rej=%d err=%v", len(spansA), rej, err)
			}
			spansB, rej, err := tc.decode(tc.scopeB)
			if err != nil || rej != 0 || len(spansB) != 1 {
				t.Fatalf("scopeB decode: spans=%d rej=%d err=%v", len(spansB), rej, err)
			}
			if spansA[0].SpanID == spansB[0].SpanID {
				t.Fatalf("different scopes collided on SpanID %q", spansA[0].SpanID)
			}

			if res, err := ts.WriteSpans(ctx, spansA); err != nil || res.Accepted != 1 || res.Duplicates != 0 {
				t.Fatalf("WriteSpans(scopeA): res=%+v err=%v", res, err)
			}
			if res, err := ts.WriteSpans(ctx, spansB); err != nil || res.Accepted != 1 || res.Duplicates != 0 {
				t.Fatalf("WriteSpans(scopeB): res=%+v err=%v", res, err)
			}

			// Replaying scopeA (even with reordered scope attributes) must deduplicate.
			spansAReplay, rej, err := tc.decode(tc.scopeAReplay)
			if err != nil || rej != 0 || len(spansAReplay) != 1 {
				t.Fatalf("scopeAReplay decode: spans=%d rej=%d err=%v", len(spansAReplay), rej, err)
			}
			if spansAReplay[0].SpanID != spansA[0].SpanID {
				t.Fatalf("scopeAReplay SpanID = %q, want %q", spansAReplay[0].SpanID, spansA[0].SpanID)
			}
			if res, err := ts.WriteSpans(ctx, spansAReplay); err != nil || res.Accepted != 0 || res.Duplicates != 1 {
				t.Fatalf("WriteSpans(scopeAReplay): res=%+v err=%v", res, err)
			}

			records, err := ts.ListByTraceID(ctx, traceID)
			if err != nil {
				t.Fatalf("ListByTraceID: %v", err)
			}
			if len(records) != 2 {
				t.Fatalf("persisted records = %d, want 2", len(records))
			}
		})
	}
}

func TestOTLPLogExport_UntimestampedRecordsUniqueAcrossRestarts(t *testing.T) {
	const traceID = "88889999aaaabbbbccccddddeeeeffff"
	payload := []byte(`{
		"resourceLogs": [{
			"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "claude-code"}}]},
			"scopeLogs": [{
				"logRecords": [{
					"traceId": "` + traceID + `",
					"eventName": "claude_code.user_prompt",
					"body": {"stringValue": "hello"}
				}]
			}]
		}]
	}`)

	origNonce := untimestampedLogRecordBootNonce
	origSeq := untimestampedLogRecordSeq.Load()
	defer func() {
		untimestampedLogRecordBootNonce = origNonce
		untimestampedLogRecordSeq.Store(origSeq)
	}()

	untimestampedLogRecordBootNonce = newUntimestampedLogRecordBootNonce()
	untimestampedLogRecordSeq.Store(0)
	spansBeforeRestart, rej1, err := DecodeOTLPLogsJSON(payload)
	if err != nil || rej1 != 0 || len(spansBeforeRestart) != 1 {
		t.Fatalf("before restart decode: spans=%d rej=%d err=%v", len(spansBeforeRestart), rej1, err)
	}

	// Simulate process restart: counter resets to 0, fresh boot nonce generated.
	untimestampedLogRecordBootNonce = newUntimestampedLogRecordBootNonce()
	untimestampedLogRecordSeq.Store(0)
	spansAfterRestart, rej2, err := DecodeOTLPLogsJSON(payload)
	if err != nil || rej2 != 0 || len(spansAfterRestart) != 1 {
		t.Fatalf("after restart decode: spans=%d rej=%d err=%v", len(spansAfterRestart), rej2, err)
	}

	if spansBeforeRestart[0].SpanID == spansAfterRestart[0].SpanID {
		t.Fatalf("untimestamped log record collided across simulated restart on SpanID %q", spansBeforeRestart[0].SpanID)
	}
}

func TestOTLPLogExport_NestedTypedValuesStayDistinct(t *testing.T) {
	const (
		traceID = "9999aaaabbbbccccddddeeeeffff0000"
		tsNs    = uint64(1700000800000000000)
	)

	wrapJSON := func(bodyField string) []byte {
		return []byte(`{
			"resourceLogs": [{
				"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "claude-code"}}]},
				"scopeLogs": [{
					"logRecords": [{
						"timeUnixNano": "1700000800000000000",
						"traceId": "` + traceID + `",
						"eventName": "test.nested_typed",
						` + bodyField + `
					}]
				}]
			}]
		}`)
	}

	pbArrOf := func(elemAV []byte) []byte {
		var arr []byte
		arr = pbAppendBytes(arr, 1, elemAV)
		var av []byte
		av = pbAppendBytes(av, 5, arr)
		return av
	}
	pbKVOf := func(kvs ...[]byte) []byte {
		var kvl []byte
		for _, kv := range kvs {
			kvl = pbAppendBytes(kvl, 1, kv)
		}
		var av []byte
		av = pbAppendBytes(av, 6, kvl)
		return av
	}

	var pbInt1, pbStr1, pbBytesYWJj, pbStrYWJj []byte
	pbInt1 = pbAppendVarint(pbInt1, 3, 1)
	pbStr1 = pbAppendString(pbStr1, 1, "1")
	pbBytesYWJj = pbAppendBytes(pbBytesYWJj, 7, []byte("abc"))
	pbStrYWJj = pbAppendString(pbStrYWJj, 1, "YWJj")

	pbKVBytes := func(k string, raw []byte) []byte {
		var av []byte
		av = pbAppendBytes(av, 7, raw)
		var kv []byte
		kv = pbAppendString(kv, 1, k)
		kv = pbAppendBytes(kv, 2, av)
		return kv
	}

	for _, tc := range []struct {
		name     string
		payloads [][]byte
		canonA   []byte
		canonB   []byte
		decode   func([]byte) ([]SpanRecord, int, error)
	}{
		{
			name: "json",
			payloads: [][]byte{
				wrapJSON(`"body": {"arrayValue": {"values": [{"intValue": "1"}]}}`),
				wrapJSON(`"body": {"arrayValue": {"values": [{"stringValue": "1"}]}}`),
				wrapJSON(`"body": {"arrayValue": {"values": [{"bytesValue": "YWJj"}]}}`),
				wrapJSON(`"body": {"arrayValue": {"values": [{"stringValue": "YWJj"}]}}`),
				wrapJSON(`"body": {"kvlistValue": {"values": [{"key": "k", "value": {"intValue": "1"}}]}}`),
				wrapJSON(`"body": {"kvlistValue": {"values": [{"key": "k", "value": {"stringValue": "1"}}]}}`),
				wrapJSON(`"body": {"kvlistValue": {"values": [{"key": "k", "value": {"bytesValue": "YWJj"}}]}}`),
				wrapJSON(`"body": {"kvlistValue": {"values": [{"key": "k", "value": {"stringValue": "YWJj"}}]}}`),
			},
			canonA: wrapJSON(`"body": {"kvlistValue": {"values": [{"key": "a", "value": {"intValue": "1"}}, {"key": "b", "value": {"stringValue": "2"}}]}}`),
			canonB: wrapJSON(`"body": {"kvlistValue": {"values": [{"key": "b", "value": {"stringValue": "2"}}, {"key": "a", "value": {"intValue": "1"}}]}}`),
			decode: DecodeOTLPLogsJSON,
		},
		{
			name: "protobuf",
			payloads: [][]byte{
				buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.nested_typed", tsNs, pbArrOf(pbInt1))}),
				buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.nested_typed", tsNs, pbArrOf(pbStr1))}),
				buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.nested_typed", tsNs, pbArrOf(pbBytesYWJj))}),
				buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.nested_typed", tsNs, pbArrOf(pbStrYWJj))}),
				buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.nested_typed", tsNs, pbKVOf(pbKVInt("k", 1)))}),
				buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.nested_typed", tsNs, pbKVOf(pbKVString("k", "1")))}),
				buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.nested_typed", tsNs, pbKVOf(pbKVBytes("k", []byte("abc"))))}),
				buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.nested_typed", tsNs, pbKVOf(pbKVString("k", "YWJj")))}),
			},
			canonA: buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.nested_typed", tsNs, pbKVOf(pbKVInt("a", 1), pbKVString("b", "2")))}),
			canonB: buildLogExportProto(t, [][]byte{pbKVString("service.name", "claude-code")}, [][]byte{buildPBLogRecordWithBodyAV(t, traceID, "test.nested_typed", tsNs, pbKVOf(pbKVString("b", "2"), pbKVInt("a", 1)))}),
			decode: DecodeOTLPLogsProto,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seenIDs := make(map[string]int, len(tc.payloads))
			for i, p := range tc.payloads {
				spans, rej, err := tc.decode(p)
				if err != nil || rej != 0 || len(spans) != 1 {
					t.Fatalf("payload[%d] decode: spans=%d rej=%d err=%v", i, len(spans), rej, err)
				}
				if prev, dup := seenIDs[spans[0].SpanID]; dup {
					t.Fatalf("nested payload[%d] collided with payload[%d] on SpanID %q", i, prev, spans[0].SpanID)
				}
				seenIDs[spans[0].SpanID] = i
			}

			spansA, rejA, err := tc.decode(tc.canonA)
			if err != nil || rejA != 0 || len(spansA) != 1 {
				t.Fatalf("canonA decode: spans=%d rej=%d err=%v", len(spansA), rejA, err)
			}
			spansB, rejB, err := tc.decode(tc.canonB)
			if err != nil || rejB != 0 || len(spansB) != 1 {
				t.Fatalf("canonB decode: spans=%d rej=%d err=%v", len(spansB), rejB, err)
			}
			if spansA[0].SpanID != spansB[0].SpanID {
				t.Fatalf("nested kvlist key order affected SpanID: %q vs %q", spansA[0].SpanID, spansB[0].SpanID)
			}
		})
	}
}
