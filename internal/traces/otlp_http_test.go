package traces

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tree-db/compress/gzip"
)

// --- Minimal protobuf wire builder helpers for test fixtures ---

func pbAppendTag(b []byte, fieldNum int, wireType int) []byte {
	return binary.AppendUvarint(b, uint64(fieldNum<<3|wireType))
}

func pbAppendBytes(b []byte, fieldNum int, v []byte) []byte {
	b = pbAppendTag(b, fieldNum, 2)
	b = binary.AppendUvarint(b, uint64(len(v)))
	return append(b, v...)
}

func pbAppendString(b []byte, fieldNum int, s string) []byte {
	return pbAppendBytes(b, fieldNum, []byte(s))
}

func pbAppendVarint(b []byte, fieldNum int, v uint64) []byte {
	b = pbAppendTag(b, fieldNum, 0)
	return binary.AppendUvarint(b, v)
}

func pbAppendFixed64(b []byte, fieldNum int, v uint64) []byte {
	b = pbAppendTag(b, fieldNum, 1)
	return binary.LittleEndian.AppendUint64(b, v)
}

func pbKVString(k, v string) []byte {
	var av []byte
	av = pbAppendString(av, 1, v)
	var kv []byte
	kv = pbAppendString(kv, 1, k)
	kv = pbAppendBytes(kv, 2, av)
	return kv
}

func pbKVInt(k string, v int64) []byte {
	var av []byte
	av = pbAppendVarint(av, 3, uint64(v))
	var kv []byte
	kv = pbAppendString(kv, 1, k)
	kv = pbAppendBytes(kv, 2, av)
	return kv
}

func pbKVDouble(k string, v float64) []byte {
	var av []byte
	av = pbAppendFixed64(av, 4, math.Float64bits(v))
	var kv []byte
	kv = pbAppendString(kv, 1, k)
	kv = pbAppendBytes(kv, 2, av)
	return kv
}

func pbKVBool(k string, v bool) []byte {
	var av []byte
	var u uint64
	if v {
		u = 1
	}
	av = pbAppendVarint(av, 2, u)
	var kv []byte
	kv = pbAppendString(kv, 1, k)
	kv = pbAppendBytes(kv, 2, av)
	return kv
}

func pbKVStringArray(k string, vals []string) []byte {
	var arr []byte
	for _, s := range vals {
		var av []byte
		av = pbAppendString(av, 1, s)
		arr = pbAppendBytes(arr, 1, av)
	}
	var av []byte
	av = pbAppendBytes(av, 5, arr)
	var kv []byte
	kv = pbAppendString(kv, 1, k)
	kv = pbAppendBytes(kv, 2, av)
	return kv
}

func pbKVList(k string, kvs [][]byte) []byte {
	var kvl []byte
	for _, item := range kvs {
		kvl = pbAppendBytes(kvl, 1, item)
	}
	var av []byte
	av = pbAppendBytes(av, 6, kvl)
	var kv []byte
	kv = pbAppendString(kv, 1, k)
	kv = pbAppendBytes(kv, 2, av)
	return kv
}

func buildSampleTraceProto(t testing.TB, traceIDHex, spanIDHex string) []byte {
	t.Helper()
	tid, err := hex.DecodeString(traceIDHex)
	if err != nil {
		t.Fatalf("decode trace id: %v", err)
	}
	sid, err := hex.DecodeString(spanIDHex)
	if err != nil {
		t.Fatalf("decode span id: %v", err)
	}
	pid, _ := hex.DecodeString("1122334455667788")

	var res []byte
	res = pbAppendBytes(res, 1, pbKVString("service.name", "claude-code"))
	res = pbAppendBytes(res, 1, pbKVString("host.name", "mac-studio"))
	res = pbAppendBytes(res, 1, pbKVString("treedb.agent_id", "agent-alpha"))
	res = pbAppendBytes(res, 1, pbKVString("treedb.repo", "snissn/treedb-repo-mcp"))
	res = pbAppendBytes(res, 1, pbKVString("treedb.client", "claude"))
	res = pbAppendBytes(res, 1, pbKVString("treedb.tenant_id", "tenant-acme"))
	res = pbAppendBytes(res, 1, pbKVString("treedb.project_id", "proj-obs"))
	res = pbAppendBytes(res, 1, pbKVString("treedb.owner_id", "owner-mike"))
	res = pbAppendBytes(res, 1, pbKVStringArray("treedb.acl_groups", []string{"eng", "sec"}))

	var ev []byte
	ev = pbAppendFixed64(ev, 1, uint64(1700000000100000000))
	ev = pbAppendString(ev, 2, "gen_ai.content.prompt")
	ev = pbAppendBytes(ev, 3, pbKVString("gen_ai.prompt", "Explain TreeDB leaf compression"))

	var ev2 []byte
	ev2 = pbAppendFixed64(ev2, 1, uint64(1700000000500000000))
	ev2 = pbAppendString(ev2, 2, "gen_ai.content.completion")
	ev2 = pbAppendBytes(ev2, 3, pbKVString("gen_ai.completion", "TreeDB uses prefix compression on leaf pages."))

	var status []byte
	status = pbAppendVarint(status, 3, 1) // STATUS_CODE_OK

	var span []byte
	span = pbAppendBytes(span, 1, tid)
	span = pbAppendBytes(span, 2, sid)
	span = pbAppendBytes(span, 4, pid)
	span = pbAppendString(span, 5, "chat claude-sonnet-4-6")
	span = pbAppendVarint(span, 6, 3) // SPAN_KIND_CLIENT
	span = pbAppendFixed64(span, 7, uint64(1700000000000000000))
	span = pbAppendFixed64(span, 8, uint64(1700000000850000000))
	span = pbAppendBytes(span, 9, pbKVString("gen_ai.operation.name", "chat"))
	span = pbAppendBytes(span, 9, pbKVString("gen_ai.provider.name", "anthropic"))
	span = pbAppendBytes(span, 9, pbKVString("gen_ai.request.model", "claude-sonnet-4-6"))
	span = pbAppendBytes(span, 9, pbKVInt("gen_ai.usage.input_tokens", 1200))
	span = pbAppendBytes(span, 9, pbKVInt("gen_ai.usage.output_tokens", 350))
	span = pbAppendBytes(span, 9, pbKVInt("gen_ai.usage.cache_read.input_tokens", 900))
	span = pbAppendBytes(span, 9, pbKVInt("gen_ai.usage.cache_creation.input_tokens", 150))
	span = pbAppendBytes(span, 9, pbKVDouble("gen_ai.cost.usd", 0.0125))
	span = pbAppendBytes(span, 9, pbKVBool("custom.flag", true))
	span = pbAppendBytes(span, 9, pbKVList("custom.meta", [][]byte{pbKVString("env", "dev")}))
	span = pbAppendBytes(span, 11, ev)
	span = pbAppendBytes(span, 11, ev2)
	span = pbAppendBytes(span, 15, status)

	var ss []byte
	ss = pbAppendBytes(ss, 2, span)

	var rs []byte
	rs = pbAppendBytes(rs, 1, res)
	rs = pbAppendBytes(rs, 2, ss)

	var req []byte
	req = pbAppendBytes(req, 1, rs)
	return req
}

func buildSampleLogsProto(t testing.TB) []byte {
	t.Helper()
	var res []byte
	res = pbAppendBytes(res, 1, pbKVString("service.name", "codex-cli"))
	res = pbAppendBytes(res, 1, pbKVString("host.name", "workstation-1"))

	var body []byte
	body = pbAppendString(body, 1, "codex tool execution completed")

	var lr []byte
	lr = pbAppendFixed64(lr, 1, uint64(1700000010000000000))
	lr = pbAppendVarint(lr, 2, 9) // INFO
	lr = pbAppendString(lr, 3, "INFO")
	lr = pbAppendBytes(lr, 5, body)
	lr = pbAppendBytes(lr, 6, pbKVString("conversation.id", "conv-codex-99"))
	lr = pbAppendBytes(lr, 6, pbKVString("model", "gpt-5.3-codex"))
	lr = pbAppendBytes(lr, 6, pbKVString("tool_name", "shell"))
	lr = pbAppendBytes(lr, 6, pbKVInt("duration_ms", 420))
	lr = pbAppendBytes(lr, 6, pbKVInt("input_token_count", 500))
	lr = pbAppendBytes(lr, 6, pbKVInt("output_token_count", 80))
	lr = pbAppendBytes(lr, 6, pbKVInt("cached_token_count", 300))
	lr = pbAppendString(lr, 12, "codex.tool_result")

	var sl []byte
	sl = pbAppendBytes(sl, 2, lr)

	var rl []byte
	rl = pbAppendBytes(rl, 1, res)
	rl = pbAppendBytes(rl, 2, sl)

	var req []byte
	req = pbAppendBytes(req, 1, rl)
	return req
}

func gzipCompress(t testing.TB, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestOTLPProtoDecode_TracesAndLogs(t *testing.T) {
	traceIDHex := "0102030405060708090a0b0c0d0e0f10"
	spanIDHex := "a1a2a3a4a5a6a7a8"
	raw := buildSampleTraceProto(t, traceIDHex, spanIDHex)

	spans, rejected, err := DecodeOTLPTracesProto(raw)
	if err != nil {
		t.Fatalf("DecodeOTLPTracesProto: %v", err)
	}
	if rejected != 0 {
		t.Fatalf("rejected = %d, want 0", rejected)
	}
	if len(spans) != 1 {
		t.Fatalf("len(spans) = %d, want 1", len(spans))
	}
	sp := spans[0]
	if sp.TraceID != traceIDHex || sp.SpanID != spanIDHex || sp.ParentSpanID != "1122334455667788" {
		t.Fatalf("unexpected IDs: trace=%q span=%q parent=%q", sp.TraceID, sp.SpanID, sp.ParentSpanID)
	}
	if sp.OpName != "chat" || sp.Provider != "anthropic" || sp.Model != "claude-sonnet-4-6" {
		t.Fatalf("unexpected genai fields: op=%q provider=%q model=%q", sp.OpName, sp.Provider, sp.Model)
	}
	if sp.InputTokens != 1200 || sp.OutputTokens != 350 || sp.CacheReadTokens != 900 || sp.CacheCreateTokens != 150 {
		t.Fatalf("unexpected tokens: %+v", sp)
	}
	if sp.DurationMs != 850 {
		t.Fatalf("DurationMs = %d, want 850", sp.DurationMs)
	}
	if sp.TenantID != "tenant-acme" || sp.ProjectID != "proj-obs" || sp.OwnerID != "owner-mike" {
		t.Fatalf("unexpected RLS tags: tenant=%q project=%q owner=%q", sp.TenantID, sp.ProjectID, sp.OwnerID)
	}
	if len(sp.ACLGroups) != 2 || sp.ACLGroups[0] != "eng" || sp.ACLGroups[1] != "sec" {
		t.Fatalf("unexpected ACLGroups: %+v", sp.ACLGroups)
	}
	if !strings.Contains(sp.InputText, "TreeDB leaf compression") || !strings.Contains(sp.OutputText, "prefix compression") {
		t.Fatalf("expected prompt/completion from events, got input=%q output=%q", sp.InputText, sp.OutputText)
	}
	if !strings.Contains(sp.AttributesJSON, "custom.flag") || !strings.Contains(sp.AttributesJSON, "custom.meta") {
		t.Fatalf("expected unknown attributes preserved in AttributesJSON, got %q", sp.AttributesJSON)
	}

	// Logs protobuf decode (Codex CLI)
	logRaw := buildSampleLogsProto(t)
	logSpans, logRej, err := DecodeOTLPLogsProto(logRaw)
	if err != nil {
		t.Fatalf("DecodeOTLPLogsProto: %v", err)
	}
	if logRej != 0 || len(logSpans) != 1 {
		t.Fatalf("got %d spans, rejected=%d; want 1, 0", len(logSpans), logRej)
	}
	lsp := logSpans[0]
	if lsp.Client != "codex" || lsp.SessionID != "conv-codex-99" || lsp.Model != "gpt-5.3-codex" {
		t.Fatalf("unexpected codex log span: %+v", lsp)
	}
	if lsp.ToolName != "shell" || lsp.OpName != "execute_tool" || lsp.DurationMs != 420 {
		t.Fatalf("unexpected codex tool fields: op=%q tool=%q dur=%d", lsp.OpName, lsp.ToolName, lsp.DurationMs)
	}
	if lsp.InputTokens != 500 || lsp.OutputTokens != 80 || lsp.CacheReadTokens != 300 {
		t.Fatalf("unexpected codex tokens: %+v", lsp)
	}
}

func TestNormalize_GenAI_OpenInference_Codex(t *testing.T) {
	// OpenInference + GenAI JSON fixture
	payload := `{
		"resourceSpans": [{
			"resource": {
				"attributes": [
					{"key": "service.name", "value": {"stringValue": "rag-agent"}},
					{"key": "host.name", "value": {"stringValue": "gpu-box"}},
					{"key": "treedb.agent_id", "value": {"stringValue": "rag-1"}},
					{"key": "treedb.repo", "value": {"stringValue": "snissn/gomap"}},
					{"key": "treedb.tenant_id", "value": {"stringValue": "t-1"}}
				]
			},
			"scopeSpans": [{
				"spans": [
					{
						"traceId": "abcdef0123456789abcdef0123456789",
						"spanId": "1111222233334444",
						"name": "llm.call",
						"startTimeUnixNano": "1700000100000000000",
						"endTimeUnixNano": "1700000100500000000",
						"attributes": [
							{"key": "openinference.span.kind", "value": {"stringValue": "LLM"}},
							{"key": "llm.model_name", "value": {"stringValue": "gpt-4o"}},
							{"key": "llm.provider", "value": {"stringValue": "openai"}},
							{"key": "llm.token_count.prompt", "value": {"intValue": "800"}},
							{"key": "llm.token_count.completion", "value": {"intValue": "200"}},
							{"key": "input.value", "value": {"stringValue": "What is TreeDB?"}},
							{"key": "output.value", "value": {"stringValue": "TreeDB is an embedded Go KV store."}},
							{"key": "custom.openinference.tag", "value": {"stringValue": "v1"}}
						],
						"status": {"code": "STATUS_CODE_OK"}
					},
					{
						"traceId": "abcdef0123456789abcdef0123456789",
						"spanId": "5555666677778888",
						"parentSpanId": "1111222233334444",
						"name": "tool.search",
						"startTimeUnixNano": "1700000100100000000",
						"endTimeUnixNano": "1700000100250000000",
						"attributes": [
							{"key": "openinference.span.kind", "value": {"stringValue": "TOOL"}},
							{"key": "tool.name", "value": {"stringValue": "search_code"}},
							{"key": "tool.parameters", "value": {"stringValue": "{\"query\":\"OpenTraceStore\"}"}},
							{"key": "output.value", "value": {"stringValue": "found 3 matches"}}
						],
						"status": {"code": 2, "message": "timeout"}
					}
				]
			}]
		}]
	}`

	spans, rejected, err := DecodeOTLPTracesJSON([]byte(payload))
	if err != nil {
		t.Fatalf("DecodeOTLPTracesJSON: %v", err)
	}
	if rejected != 0 || len(spans) != 2 {
		t.Fatalf("got %d spans, rejected=%d; want 2, 0", len(spans), rejected)
	}

	s0 := spans[0]
	if s0.OpName != "chat" || s0.Model != "gpt-4o" || s0.Provider != "openai" {
		t.Fatalf("unexpected s0: %+v", s0)
	}
	if s0.InputTokens != 800 || s0.OutputTokens != 200 || s0.DurationMs != 500 {
		t.Fatalf("unexpected s0 metrics: %+v", s0)
	}
	if s0.InputText != "What is TreeDB?" || s0.OutputText != "TreeDB is an embedded Go KV store." {
		t.Fatalf("unexpected s0 IO: in=%q out=%q", s0.InputText, s0.OutputText)
	}
	if !strings.Contains(s0.AttributesJSON, "custom.openinference.tag") {
		t.Fatalf("expected unknown attr preserved, got %q", s0.AttributesJSON)
	}

	s1 := spans[1]
	if s1.OpName != "execute_tool" || s1.ToolName != "search_code" || s1.Status != "error" || s1.ErrorMessage != "timeout" {
		t.Fatalf("unexpected s1: %+v", s1)
	}
	if !strings.Contains(s1.ToolArgsJSON, "OpenTraceStore") {
		t.Fatalf("unexpected ToolArgsJSON: %q", s1.ToolArgsJSON)
	}
}

func TestIngestQueue_BatchFlushBackpressureAndShutdown(t *testing.T) {
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	baseGoroutines := runtime.NumGoroutine()
	q := NewIngestQueue(ts, IngestQueueOptions{
		Capacity:      8,
		BatchSize:     4,
		FlushInterval: 20 * time.Millisecond,
	})

	batch := make([]SpanRecord, 6)
	for i := range batch {
		batch[i] = SpanRecord{
			TraceID: "q-trace",
			SpanID:  "s-" + string(rune('a'+i)),
			StartNs: int64(1700000000000000000 + i),
		}
	}
	enq, drop, err := q.Enqueue(batch)
	if err != nil || enq != 6 || drop != 0 {
		t.Fatalf("Enqueue = (%d, %d, %v), want (6, 0, nil)", enq, drop, err)
	}

	// Graceful shutdown drains all pending spans
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := q.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	// Idempotent shutdown
	if err := q.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}

	// Post-shutdown enqueue fails with ErrQueueClosed
	if _, _, err := q.Enqueue(batch[:1]); err != ErrQueueClosed {
		t.Fatalf("post-shutdown Enqueue err = %v, want ErrQueueClosed", err)
	}

	got, err := ts.ListByTraceID(context.Background(), "q-trace")
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("persisted spans = %d, want 6", len(got))
	}
	st := q.Stats()
	if st.EnqueuedSpans != 6 || st.FlushedSpans != 6 || st.DroppedSpans != 0 || st.QueueDepth != 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}

	// Ensure no goroutine leak
	time.Sleep(20 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > baseGoroutines+4 {
		t.Fatalf("goroutine count grew from %d to %d", baseGoroutines, after)
	}
}

func TestOTLPHTTP_JSONProtoGzipAndErrors(t *testing.T) {
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	h := NewOTLPHandler(ts, OTLPOptions{
		QueueSize:     128,
		FlushInterval: 15 * time.Millisecond,
	})

	// 1. 405 Method Not Allowed
	for _, ep := range []string{"/v1/traces", "/v1/logs", "/v1/metrics"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, ep, nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s status = %d, want 405", ep, rec.Code)
		}
	}

	// 2. 415 Unsupported Media Type
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "text/plain")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("text/plain status = %d, want 415", rec.Code)
		}
	}

	// 3. 400 Bad Request (malformed JSON, malformed protobuf, corrupt gzip)
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader("{bad json"))
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("malformed JSON status = %d, want 400", rec.Code)
		}
	}
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader([]byte{0xff, 0xff, 0xff}))
		req.Header.Set("Content-Type", "application/x-protobuf")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("malformed proto status = %d, want 400", rec.Code)
		}
	}
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader([]byte("not-a-gzip-stream")))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", "gzip")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("corrupt gzip status = %d, want 400", rec.Code)
		}
	}

	// 4. 413 Request Entity Too Large (decompressed gzip bomb > 16 MiB)
	{
		// 17 MiB of zeros compresses to ~17 KiB via gzip, bypassing Content-Length checks
		bombRaw := make([]byte, (16<<20)+1024)
		bombGZ := gzipCompress(t, bombRaw)
		if len(bombGZ) >= 1<<20 {
			t.Fatalf("expected compressed gzip bomb < 1 MiB, got %d bytes", len(bombGZ))
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(bombGZ))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", "gzip")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("gzip bomb status = %d, want 413", rec.Code)
		}
	}

	// 5. POST /v1/metrics deterministic 200 OK {}
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/metrics", strings.NewReader(`{"resourceMetrics":[]}`))
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "{}" {
			t.Fatalf("POST /v1/metrics = (%d, %q), want (200, {})", rec.Code, rec.Body.String())
		}
	}

	// 6. POST /v1/traces JSON with secret redaction + partialSuccess (1 valid + 1 missing traceId)
	{
		secretVal := "sk-proj-1234567890abcdefghijklmnopqrstuvwxyz1234"
		body := `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"claude-code"}}]},"scopeSpans":[{"spans":[` +
			`{"traceId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","spanId":"1111111111111111","name":"chat","startTimeUnixNano":"1700000200000000000","endTimeUnixNano":"1700000200300000000","attributes":[{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},{"key":"gen_ai.request.model","value":{"stringValue":"claude-sonnet-4-6"}},{"key":"gen_ai.prompt","value":{"stringValue":"token is ` + secretVal + `"}}]},` +
			`{"traceId":"","spanId":"2222222222222222","name":"invalid-missing-trace"}` +
			`]}]}]}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /v1/traces JSON status = %d, body=%s", rec.Code, rec.Body.String())
		}
		var resp map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response JSON: %v", err)
		}
		ps, ok := resp["partialSuccess"].(map[string]any)
		if !ok || ps["rejectedSpans"] != float64(1) {
			t.Fatalf("expected partialSuccess.rejectedSpans=1, got %v", resp)
		}
	}

	// 7. POST /v1/traces protobuf + gzip
	{
		protoRaw := buildSampleTraceProto(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "2222222222222222")
		protoGZ := gzipCompress(t, protoRaw)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(protoGZ))
		req.Header.Set("Content-Type", "application/x-protobuf")
		req.Header.Set("Content-Encoding", "gzip")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /v1/traces proto+gzip status = %d, body=%q", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/x-protobuf") {
			t.Fatalf("expected application/x-protobuf response Content-Type, got %q", ct)
		}
	}

	// 8. POST /v1/logs protobuf + gzip (Codex CLI)
	{
		logGZ := gzipCompress(t, buildSampleLogsProto(t))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/logs", bytes.NewReader(logGZ))
		req.Header.Set("Content-Type", "application/x-protobuf")
		req.Header.Set("Content-Encoding", "gzip")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /v1/logs proto+gzip status = %d", rec.Code)
		}
	}

	// Flush via graceful Shutdown
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.Shutdown(shutCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	// Verify secret redaction persisted end-to-end
	gotRedacted, ok, err := ts.GetSpan(context.Background(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "1111111111111111")
	if err != nil || !ok {
		t.Fatalf("GetSpan redacted: ok=%v err=%v", ok, err)
	}
	if strings.Contains(gotRedacted.InputText, "sk-proj-") {
		t.Fatalf("expected secret redacted, got %q", gotRedacted.InputText)
	}
	if !strings.Contains(gotRedacted.InputText, "[REDACTED") {
		t.Fatalf("expected redaction marker, got %q", gotRedacted.InputText)
	}

	// Verify proto+gzip span persisted
	gotProto, ok, err := ts.GetSpan(context.Background(), "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "2222222222222222")
	if err != nil || !ok {
		t.Fatalf("GetSpan proto: ok=%v err=%v", ok, err)
	}
	if gotProto.Model != "claude-sonnet-4-6" || gotProto.TenantID != "tenant-acme" {
		t.Fatalf("unexpected persisted proto span: %+v", gotProto)
	}

	// Verify Codex log span persisted
	codexSpans, err := ts.ListByTraceID(context.Background(), "conv-codex-99")
	if err != nil || len(codexSpans) != 1 {
		t.Fatalf("ListByTraceID(conv-codex-99) = (%d, %v), want 1", len(codexSpans), err)
	}
	if codexSpans[0].Client != "codex" || codexSpans[0].ToolName != "shell" {
		t.Fatalf("unexpected persisted codex span: %+v", codexSpans[0])
	}

	// 9. 503 Service Unavailable after Shutdown
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(`{"resourceSpans":[]}`))
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("post-shutdown status = %d, want 503", rec.Code)
		}
	}

	// 10. 503 Service Unavailable when TraceStore is nil
	{
		nilHandler := NewOTLPHandler(nil, OTLPOptions{})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(`{"resourceSpans":[]}`))
		req.Header.Set("Content-Type", "application/json")
		nilHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("nil-store status = %d, want 503", rec.Code)
		}
	}
}

func buildCorrelatedLogsProto(t testing.TB, traceIDHex, spanIDHex string, bodies []string) []byte {
	t.Helper()
	tid, err := hex.DecodeString(traceIDHex)
	if err != nil {
		t.Fatalf("decode trace id: %v", err)
	}
	sid, err := hex.DecodeString(spanIDHex)
	if err != nil {
		t.Fatalf("decode span id: %v", err)
	}

	var res []byte
	res = pbAppendBytes(res, 1, pbKVString("service.name", "codex-cli"))

	var sl []byte
	for _, msg := range bodies {
		var body []byte
		body = pbAppendString(body, 1, msg)

		var lr []byte
		lr = pbAppendFixed64(lr, 1, uint64(1700000020000000000))
		lr = pbAppendVarint(lr, 2, 9) // INFO
		lr = pbAppendString(lr, 3, "INFO")
		lr = pbAppendBytes(lr, 5, body)
		lr = pbAppendBytes(lr, 9, tid)
		lr = pbAppendBytes(lr, 10, sid)
		lr = pbAppendString(lr, 12, "codex.log")
		sl = pbAppendBytes(sl, 2, lr)
	}

	var rl []byte
	rl = pbAppendBytes(rl, 1, res)
	rl = pbAppendBytes(rl, 2, sl)

	var req []byte
	req = pbAppendBytes(req, 1, rl)
	return req
}

func TestOTLPHTTP_SpanCorrelatedLogsDoNotCollide(t *testing.T) {
	const (
		traceID = "0102030405060708090a0b0c0d0e0f10"
		spanID  = "a1a2a3a4a5a6a7a8"
	)
	wantBodies := []string{"step-1-started", "step-2-progress", "step-3-finished"}

	cases := []struct {
		name        string
		contentType string
		traceBody   []byte
		logsBody    []byte
	}{
		{
			name:        "json",
			contentType: "application/json",
			traceBody: []byte(`{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"claude-code"}}]},"scopeSpans":[{"spans":[` +
				`{"traceId":"` + traceID + `","spanId":"` + spanID + `","name":"chat","startTimeUnixNano":"1700000020000000000","endTimeUnixNano":"1700000020500000000","attributes":[{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},{"key":"gen_ai.request.model","value":{"stringValue":"claude-sonnet-4-6"}}]}` +
				`]}]}]}`),
			logsBody: []byte(`{"resourceLogs":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"codex-cli"}}]},"scopeLogs":[{"logRecords":[` +
				`{"timeUnixNano":"1700000020000000000","severityNumber":9,"severityText":"INFO","traceId":"` + traceID + `","spanId":"` + spanID + `","eventName":"codex.log","body":{"stringValue":"step-1-started"}},` +
				`{"timeUnixNano":"1700000020000000000","severityNumber":9,"severityText":"INFO","traceId":"` + traceID + `","spanId":"` + spanID + `","eventName":"codex.log","body":{"stringValue":"step-2-progress"}},` +
				`{"timeUnixNano":"1700000020000000000","severityNumber":9,"severityText":"INFO","traceId":"` + traceID + `","spanId":"` + spanID + `","eventName":"codex.log","body":{"stringValue":"step-3-finished"}}` +
				`]}]}]}`),
		},
		{
			name:        "protobuf",
			contentType: "application/x-protobuf",
			traceBody:   buildSampleTraceProto(t, traceID, spanID),
			logsBody:    buildCorrelatedLogsProto(t, traceID, spanID, wantBodies),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{})
			if err != nil {
				t.Fatalf("OpenTraceStore: %v", err)
			}
			defer ts.Close()

			// Large batch size & long flush interval so the trace span and all 3 logs
			// share a single flush batch and exercise dedupeBatchInPlace together.
			h := NewOTLPHandler(ts, OTLPOptions{
				QueueSize:     128,
				BatchSize:     64,
				FlushInterval: 10 * time.Second,
			})

			recSpan := httptest.NewRecorder()
			reqSpan := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(tc.traceBody))
			reqSpan.Header.Set("Content-Type", tc.contentType)
			h.ServeHTTP(recSpan, reqSpan)
			if recSpan.Code != http.StatusOK {
				t.Fatalf("POST /v1/traces status = %d, body=%q", recSpan.Code, recSpan.Body.String())
			}

			recLogs := httptest.NewRecorder()
			reqLogs := httptest.NewRequest(http.MethodPost, "/v1/logs", bytes.NewReader(tc.logsBody))
			reqLogs.Header.Set("Content-Type", tc.contentType)
			h.ServeHTTP(recLogs, reqLogs)
			if recLogs.Code != http.StatusOK {
				t.Fatalf("POST /v1/logs status = %d, body=%q", recLogs.Code, recLogs.Body.String())
			}

			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := h.Shutdown(shutCtx); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}

			records, err := ts.ListByTraceID(context.Background(), traceID)
			if err != nil {
				t.Fatalf("ListByTraceID: %v", err)
			}
			if len(records) != 4 {
				t.Fatalf("persisted records = %d, want 4 (1 span + 3 logs): %+v", len(records), records)
			}

			var gotSpan *SpanRecord
			seenSpanIDs := make(map[string]bool, len(records))
			seenBodies := make(map[string]bool, len(wantBodies))
			logCount := 0
			for i := range records {
				r := records[i]
				if seenSpanIDs[r.SpanID] {
					t.Fatalf("duplicate SpanID %q persisted", r.SpanID)
				}
				seenSpanIDs[r.SpanID] = true

				if r.SpanID == spanID {
					cp := r
					gotSpan = &cp
					continue
				}
				logCount++
				if r.ParentSpanID != spanID {
					t.Fatalf("log record %q ParentSpanID = %q, want %q", r.SpanID, r.ParentSpanID, spanID)
				}
				if !strings.HasPrefix(r.SpanID, "log-") {
					t.Fatalf("log record SpanID = %q, want log- prefix", r.SpanID)
				}
				seenBodies[r.OutputText] = true
			}

			if gotSpan == nil {
				t.Fatalf("original trace span %q was overwritten or missing", spanID)
			}
			if gotSpan.OpName != "chat" || gotSpan.Model != "claude-sonnet-4-6" {
				t.Fatalf("original trace span corrupted: op=%q model=%q", gotSpan.OpName, gotSpan.Model)
			}
			if logCount != 3 {
				t.Fatalf("logCount = %d, want 3", logCount)
			}
			for _, b := range wantBodies {
				if !seenBodies[b] {
					t.Fatalf("missing log body %q in persisted records (got %v)", b, seenBodies)
				}
			}
		})
	}
}

func TestOTLPHTTP_QueueSaturation429AndDropOnFull(t *testing.T) {
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	// Create a tiny queue of capacity 2, batch size 100, long flush interval so it saturates deterministically
	h429 := NewOTLPHandler(ts, OTLPOptions{
		QueueSize:     2,
		BatchSize:     100,
		FlushInterval: 10 * time.Second,
		DropOnFull:    false,
	})
	defer h429.Shutdown(context.Background())

	// Single request with 5 spans exceeds capacity 2 -> 429 Too Many Requests
	body := `{"resourceSpans":[{"scopeSpans":[{"spans":[` +
		`{"traceId":"t1","spanId":"s1","startTimeUnixNano":"1700000000000000001"},` +
		`{"traceId":"t1","spanId":"s2","startTimeUnixNano":"1700000000000000002"},` +
		`{"traceId":"t1","spanId":"s3","startTimeUnixNano":"1700000000000000003"},` +
		`{"traceId":"t1","spanId":"s4","startTimeUnixNano":"1700000000000000004"},` +
		`{"traceId":"t1","spanId":"s5","startTimeUnixNano":"1700000000000000005"}` +
		`]}]}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h429.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("saturated queue status = %d, want 429", rec.Code)
	}
	if st := h429.QueueStats(); st.DroppedSpans == 0 {
		t.Fatalf("expected dropped_spans > 0, got %+v", st)
	}

	// DropOnFull mode returns 200 OK while incrementing dropped_spans
	hDrop := NewOTLPHandler(ts, OTLPOptions{
		QueueSize:     2,
		BatchSize:     100,
		FlushInterval: 10 * time.Second,
		DropOnFull:    true,
	})
	defer hDrop.Shutdown(context.Background())

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/traces", strings.NewReader(body))
	req2.Header.Set("Content-Type", "application/json")
	hDrop.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("drop-on-full status = %d, want 200", rec2.Code)
	}
	if st := hDrop.QueueStats(); st.DroppedSpans == 0 {
		t.Fatalf("expected dropped_spans > 0 in drop-on-full mode, got %+v", st)
	}
}

func TestOTLPHTTP_BoundedHeapUnderSaturation(t *testing.T) {
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	h := NewOTLPHandler(ts, OTLPOptions{
		QueueSize:     4096,
		BatchSize:     4096,
		FlushInterval: 10 * time.Second,
		DropOnFull:    false,
		Logf:          t.Logf,
	})
	defer h.Shutdown(context.Background())

	// Send 500-span requests (20 * 500 = 10,000 spans) plus 1 oversized 4500-span
	// burst that exceeds the 4096-span queue cap deterministically -> 429 + dropped_spans.
	payload := buildBenchJSONPayload(500)
	burstPayload := buildBenchJSONPayload(4500)
	bombGZ := gzipCompress(t, make([]byte, (16<<20)+1024))

	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)

	var got429, got413 int
	for i := 0; i < 20; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			got429++
		}
		if i%7 == 0 {
			brec := httptest.NewRecorder()
			breq := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(bombGZ))
			breq.Header.Set("Content-Type", "application/json")
			breq.Header.Set("Content-Encoding", "gzip")
			h.ServeHTTP(brec, breq)
			if brec.Code == http.StatusRequestEntityTooLarge {
				got413++
			}
		}
	}
	// Deterministic saturation burst (> 4096 cap)
	{
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(burstPayload))
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			got429++
		}
	}

	runtime.GC()
	runtime.ReadMemStats(&mAfter)
	st := h.QueueStats()
	t.Logf("saturation: got429=%d got413=%d enqueued=%d dropped=%d depth=%d heapBefore=%dMiB heapAfter=%dMiB",
		got429, got413, st.EnqueuedSpans, st.DroppedSpans, st.QueueDepth,
		mBefore.HeapAlloc>>20, mAfter.HeapAlloc>>20)
	if got429 == 0 || st.DroppedSpans == 0 {
		t.Fatalf("expected saturation 429s and dropped_spans > 0, got429=%d stats=%+v", got429, st)
	}
	if got413 != 3 {
		t.Fatalf("expected 3 gzip bomb 413 rejections, got %d", got413)
	}
	if st.QueueDepth > 4096 {
		t.Fatalf("queue depth exceeded cap 4096: %d", st.QueueDepth)
	}
}

func TestIngestQueue_DepthStrictlyBoundedWhileWorkerHoldsBatch(t *testing.T) {
	// Regression test: when BatchSize == Capacity and FlushInterval is long,
	// the worker goroutine drains spans out of q.ch into its local batch slice
	// without flushing yet. Enqueue must still enforce Capacity against total
	// pending depth (channel + worker batch), not just cap(q.ch)-len(q.ch).
	const capSpans = 16
	makeSpans := func(n int) []SpanRecord {
		out := make([]SpanRecord, n)
		for i := range out {
			out[i] = SpanRecord{TraceID: "t1", SpanID: fmt.Sprintf("s-%d", i)}
		}
		return out
	}

	// 1. Default mode (DropOnFull=false): all-or-nothing rejection once pending depth hits Capacity.
	q := NewIngestQueue(nil, IngestQueueOptions{
		Capacity:      capSpans,
		BatchSize:     capSpans,
		FlushInterval: 10 * time.Second,
		DropOnFull:    false,
	})
	defer q.Shutdown(context.Background())

	if enq, drop, err := q.Enqueue(makeSpans(capSpans - 2)); err != nil || enq != capSpans-2 || drop != 0 {
		t.Fatalf("initial Enqueue = (%d, %d, %v), want (%d, 0, nil)", enq, drop, err, capSpans-2)
	}
	// Let the worker goroutine drain q.ch into its local batch.
	deadline := time.Now().Add(2 * time.Second)
	for len(q.ch) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if enq, drop, err := q.Enqueue(makeSpans(4)); !errors.Is(err, ErrQueueFull) || enq != 0 || drop != 4 {
		t.Fatalf("overflow Enqueue while worker holds batch = (%d, %d, %v), want (0, 4, ErrQueueFull)", enq, drop, err)
	}
	if st := q.Stats(); st.QueueDepth > capSpans {
		t.Fatalf("QueueDepth=%d exceeded Capacity=%d (stats=%+v)", st.QueueDepth, capSpans, st)
	}

	// 2. DropOnFull=true: only accepts up to remaining Capacity (2), dropping the rest.
	qDrop := NewIngestQueue(nil, IngestQueueOptions{
		Capacity:      capSpans,
		BatchSize:     capSpans,
		FlushInterval: 10 * time.Second,
		DropOnFull:    true,
	})
	defer qDrop.Shutdown(context.Background())

	if enq, drop, err := qDrop.Enqueue(makeSpans(capSpans - 2)); err != nil || enq != capSpans-2 || drop != 0 {
		t.Fatalf("initial DropOnFull Enqueue = (%d, %d, %v), want (%d, 0, nil)", enq, drop, err, capSpans-2)
	}
	deadline = time.Now().Add(2 * time.Second)
	for len(qDrop.ch) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if enq, drop, err := qDrop.Enqueue(makeSpans(5)); err != nil || enq != 2 || drop != 3 {
		t.Fatalf("partial DropOnFull Enqueue while worker holds batch = (%d, %d, %v), want (2, 3, nil)", enq, drop, err)
	}
	if st := qDrop.Stats(); st.QueueDepth > capSpans {
		t.Fatalf("DropOnFull QueueDepth=%d exceeded Capacity=%d (stats=%+v)", st.QueueDepth, capSpans, st)
	}
}

func TestOTLPHTTP_DiskBytesPerSpanParity(t *testing.T) {
	const totalSpans = 512
	// 1. Direct WriteSpans baseline (256-span batches)
	directStore, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore direct: %v", err)
	}
	defer directStore.Close()

	protoSample := buildSampleTraceProto(t, "0102030405060708090a0b0c0d0e0f10", "a1a2a3a4a5a6a7a8")
	baseSpans, _, err := DecodeOTLPTracesProto(protoSample)
	if err != nil || len(baseSpans) != 1 {
		t.Fatalf("decode sample: %v", err)
	}
	allSpans := make([]SpanRecord, totalSpans)
	for i := 0; i < totalSpans; i++ {
		sp := baseSpans[0]
		sp.SpanID = hex.EncodeToString(binary.BigEndian.AppendUint64(nil, uint64(i+1)))
		sp.StartNs += int64(i * 1000)
		allSpans[i] = sp
	}
	for i := 0; i < totalSpans; i += 256 {
		if _, err := directStore.WriteSpans(context.Background(), allSpans[i:i+256]); err != nil {
			t.Fatalf("direct WriteSpans: %v", err)
		}
	}
	if err := directStore.SyncDurable(); err != nil {
		t.Fatalf("direct SyncDurable: %v", err)
	}
	directBytes := directStore.InspectStorageHygiene(context.Background()).TotalBytes

	// 2. OTLP HTTP batched ingest
	otlpStore, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore otlp: %v", err)
	}
	defer otlpStore.Close()

	h := NewOTLPHandler(otlpStore, OTLPOptions{
		QueueSize:     4096,
		BatchSize:     256,
		FlushInterval: 250 * time.Millisecond,
	})
	for i := 0; i < totalSpans; i++ {
		sidHex := hex.EncodeToString(binary.BigEndian.AppendUint64(nil, uint64(i+1)))
		body := buildSampleTraceProto(t, "0102030405060708090a0b0c0d0e0f10", sidHex)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/x-protobuf")
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("span %d status = %d", i, rec.Code)
		}
	}
	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := otlpStore.SyncDurable(); err != nil {
		t.Fatalf("otlp SyncDurable: %v", err)
	}
	otlpBytes := otlpStore.InspectStorageHygiene(context.Background()).TotalBytes

	directPerSpan := float64(directBytes) / totalSpans
	otlpPerSpan := float64(otlpBytes) / totalSpans
	t.Logf("disk bytes/span: direct=%.1f (total=%d), otlp_batched=%.1f (total=%d)", directPerSpan, directBytes, otlpPerSpan, otlpBytes)
	if otlpBytes > directBytes*2+65536 {
		t.Fatalf("otlp batched disk usage amplified unexpectedly: otlp=%d direct=%d", otlpBytes, directBytes)
	}
}

func buildBenchJSONPayload(spansPerReq int) []byte {
	var sb strings.Builder
	sb.WriteString(`{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"claude-code"}},{"key":"host.name","value":{"stringValue":"m4-max"}},{"key":"treedb.agent_id","value":{"stringValue":"bench-agent"}},{"key":"treedb.repo","value":{"stringValue":"snissn/treedb-repo-mcp"}}]},"scopeSpans":[{"spans":[`)
	for i := 0; i < spansPerReq; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		sid := hex.EncodeToString(binary.BigEndian.AppendUint64(nil, uint64(i+1)))
		sb.WriteString(`{"traceId":"0102030405060708090a0b0c0d0e0f10","spanId":"` + sid + `","name":"chat","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000000500000000","attributes":[{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},{"key":"gen_ai.provider.name","value":{"stringValue":"anthropic"}},{"key":"gen_ai.request.model","value":{"stringValue":"claude-sonnet-4-6"}},{"key":"gen_ai.usage.input_tokens","value":{"intValue":"1200"}},{"key":"gen_ai.usage.output_tokens","value":{"intValue":"350"}}],"status":{"code":1}}`)
	}
	sb.WriteString(`]}]}]}`)
	return []byte(sb.String())
}

func buildBenchProtoPayload(b *testing.B, spansPerReq int) []byte {
	b.Helper()
	tid, _ := hex.DecodeString("0102030405060708090a0b0c0d0e0f10")
	var res []byte
	res = pbAppendBytes(res, 1, pbKVString("service.name", "claude-code"))
	res = pbAppendBytes(res, 1, pbKVString("host.name", "m4-max"))
	res = pbAppendBytes(res, 1, pbKVString("treedb.agent_id", "bench-agent"))
	res = pbAppendBytes(res, 1, pbKVString("treedb.repo", "snissn/treedb-repo-mcp"))

	var ss []byte
	for i := 0; i < spansPerReq; i++ {
		sid := binary.BigEndian.AppendUint64(nil, uint64(i+1))
		var span []byte
		span = pbAppendBytes(span, 1, tid)
		span = pbAppendBytes(span, 2, sid)
		span = pbAppendString(span, 5, "chat")
		span = pbAppendFixed64(span, 7, 1700000000000000000)
		span = pbAppendFixed64(span, 8, 1700000000500000000)
		span = pbAppendBytes(span, 9, pbKVString("gen_ai.operation.name", "chat"))
		span = pbAppendBytes(span, 9, pbKVString("gen_ai.provider.name", "anthropic"))
		span = pbAppendBytes(span, 9, pbKVString("gen_ai.request.model", "claude-sonnet-4-6"))
		span = pbAppendBytes(span, 9, pbKVInt("gen_ai.usage.input_tokens", 1200))
		span = pbAppendBytes(span, 9, pbKVInt("gen_ai.usage.output_tokens", 350))
		ss = pbAppendBytes(ss, 2, span)
	}
	var rs []byte
	rs = pbAppendBytes(rs, 1, res)
	rs = pbAppendBytes(rs, 2, ss)
	var req []byte
	req = pbAppendBytes(req, 1, rs)
	return req
}

func reportLatencyMetrics(b *testing.B, durations []time.Duration, spansPerReq int) {
	b.Helper()
	if len(durations) == 0 {
		return
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p50 := durations[len(durations)/2]
	p99Idx := int(float64(len(durations)-1) * 0.99)
	p99 := durations[p99Idx]
	elapsed := b.Elapsed().Seconds()
	if elapsed > 0 {
		b.ReportMetric(float64(b.N)/elapsed, "req/s")
		b.ReportMetric(float64(b.N*spansPerReq)/elapsed, "spans/s")
	}
	b.ReportMetric(float64(p50.Nanoseconds())/1000.0, "p50_us")
	b.ReportMetric(float64(p99.Nanoseconds())/1000.0, "p99_us")
}

func BenchmarkOTLPHTTP_IngestJSON(b *testing.B) {
	const spansPerReq = 10
	ts, err := OpenTraceStore(b.TempDir(), TraceStoreOptions{})
	if err != nil {
		b.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	h := NewOTLPHandler(ts, OTLPOptions{
		QueueSize:     4096,
		BatchSize:     256,
		FlushInterval: 250 * time.Millisecond,
		DropOnFull:    true,
	})
	defer h.Shutdown(context.Background())

	payload := buildBenchJSONPayload(spansPerReq)
	durations := make([]time.Duration, 0, b.N)
	var reader bytes.Reader

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader.Reset(payload)
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", io.NopCloser(&reader))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		t0 := time.Now()
		h.ServeHTTP(rec, req)
		durations = append(durations, time.Since(t0))
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d", rec.Code)
		}
	}
	b.StopTimer()
	reportLatencyMetrics(b, durations, spansPerReq)
}

func BenchmarkOTLPHTTP_IngestProtoGzip(b *testing.B) {
	const spansPerReq = 10
	ts, err := OpenTraceStore(b.TempDir(), TraceStoreOptions{})
	if err != nil {
		b.Fatalf("OpenTraceStore: %v", err)
	}
	defer ts.Close()

	h := NewOTLPHandler(ts, OTLPOptions{
		QueueSize:     4096,
		BatchSize:     256,
		FlushInterval: 250 * time.Millisecond,
		DropOnFull:    true,
	})
	defer h.Shutdown(context.Background())

	payload := gzipCompress(b, buildBenchProtoPayload(b, spansPerReq))
	durations := make([]time.Duration, 0, b.N)
	var reader bytes.Reader

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader.Reset(payload)
		req := httptest.NewRequest(http.MethodPost, "/v1/traces", io.NopCloser(&reader))
		req.Header.Set("Content-Type", "application/x-protobuf")
		req.Header.Set("Content-Encoding", "gzip")
		rec := httptest.NewRecorder()
		t0 := time.Now()
		h.ServeHTTP(rec, req)
		durations = append(durations, time.Since(t0))
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d", rec.Code)
		}
	}
	b.StopTimer()
	reportLatencyMetrics(b, durations, spansPerReq)
}
