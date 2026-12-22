package traces

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestConvertPiJSONStreamToSpans_ParityRedactionAndRounds(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ts, err := OpenTraceStore(t.TempDir(), TraceStoreOptions{})
	if err != nil {
		t.Fatalf("OpenTraceStore: %v", err)
	}
	t.Cleanup(func() { _ = ts.Close() })

	traceID := DeriveTraceID("autoreview:tree-db/demo#42@abcdef:0")
	bigText := strings.Repeat("x", DefaultMaxPayloadBytes+1024)
	rawSecret := "ghp_1234567890abcdefghijklmnopqrstuvwxyz1234"

	round0 := strings.Join([]string{
		`{"type":"tool_execution_start","toolCallId":"tc-1","toolName":"mcp__treedb__review_context"}`,
		`{"type":"tool_execution_end","toolCallId":"tc-1","toolName":"mcp__treedb__review_context","isError":false,"result":{"content":[{"type":"text","text":"outline ok"}]}}`,
		`{"type":"tool_execution_start","toolCallId":"tc-2","toolName":"mcp__treedb__get_file_context"}`,
		`{"type":"tool_execution_end","toolCallId":"tc-2","toolName":"mcp__treedb__get_file_context","isError":true,"result":{"content":[{"type":"text","text":"HTTP 503 Service Unavailable"}]}}`,
		`{"type":"message_end","timestamp":"2026-12-22T01:00:01Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"stop","durationMs":1250,"usage":{"input":1000,"output":200,"cacheRead":450,"cacheWrite":50,"reasoning":80,"cost":{"total":0.042}},"content":[{"type":"toolCall","id":"tc-1","name":"mcp__treedb__review_context","arguments":{"token":"` + rawSecret + `"}},{"type":"toolCall","id":"tc-2","name":"mcp__treedb__get_file_context","arguments":{"path":"a.go"}},{"type":"text","text":"` + bigText + `"}]}}`,
	}, "\n")

	spans0, err := ConvertPiJSONStreamToSpans([]byte(round0), PiStreamMeta{
		TraceID:   traceID,
		SessionID: "tree-db/demo#42@abcdef",
		AgentID:   "autoreview-pi",
		Repo:      "tree-db/demo",
		Prompt:    "Review PR #42",
		StartTime: time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC),
		Round:     0,
	})
	if err != nil {
		t.Fatalf("ConvertPiJSONStreamToSpans round 0: %v", err)
	}
	if len(spans0) != 3 {
		t.Fatalf("expected 3 spans (1 chat + 2 execute_tool), got %d", len(spans0))
	}

	round1 := `{"type":"message_end","timestamp":"2026-12-22T01:00:03Z","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"stop","durationMs":500,"usage":{"input":200,"output":50,"cacheRead":100,"reasoning":20},"content":[{"type":"text","text":"{\"review_confirmed\":true}"}]}}`
	spans1, err := ConvertPiJSONStreamToSpans([]byte(round1), PiStreamMeta{
		TraceID:   traceID,
		SessionID: "tree-db/demo#42@abcdef",
		AgentID:   "autoreview-pi",
		Repo:      "tree-db/demo",
		StartTime: time.Date(2026, 12, 22, 1, 0, 2, 0, time.UTC),
		Round:     1,
	})
	if err != nil {
		t.Fatalf("ConvertPiJSONStreamToSpans round 1: %v", err)
	}
	if len(spans1) != 1 {
		t.Fatalf("expected 1 span in round 1, got %d", len(spans1))
	}

	all := append(spans0, spans1...)
	wRes, err := ts.WriteSpans(ctx, all)
	if err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}
	if wRes.Accepted != 4 {
		t.Fatalf("expected 4 accepted spans, got %+v", wRes)
	}

	got, err := ts.ListByTraceID(ctx, traceID)
	if err != nil {
		t.Fatalf("ListByTraceID: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("expected 4 persisted spans, got %d", len(got))
	}

	var sawChat0, sawChat1, sawToolOK, sawToolErr bool
	for _, sp := range got {
		if strings.Contains(sp.ToolArgsJSON, rawSecret) {
			t.Fatalf("secret leaked in ToolArgsJSON for span %s", sp.SpanID)
		}
		switch sp.OpName {
		case "chat":
			if sp.DurationMs == 1250 {
				sawChat0 = true
				if sp.Provider != "openai-codex" || sp.Model != "gpt-6.2-sol" {
					t.Fatalf("unexpected provider/model: %+v", sp)
				}
				if sp.InputTokens != 1000 || sp.OutputTokens != 200 || sp.CacheReadTokens != 450 || sp.ReasoningTokens != 80 {
					t.Fatalf("unexpected token breakdown: %+v", sp)
				}
				if !sp.PayloadTruncated || !strings.HasSuffix(sp.OutputText, TruncationMarker) {
					t.Fatalf("expected oversized OutputText truncated at DefaultMaxPayloadBytes, len=%d trunc=%v", len(sp.OutputText), sp.PayloadTruncated)
				}
			} else if sp.DurationMs == 500 {
				sawChat1 = true
			}
		case "execute_tool":
			if sp.ToolName == "mcp__treedb__review_context" {
				sawToolOK = true
				if sp.Status != "ok" {
					t.Fatalf("expected ok status for review_context, got %q", sp.Status)
				}
			} else if sp.ToolName == "mcp__treedb__get_file_context" {
				sawToolErr = true
				if sp.Status != "error" || !strings.Contains(sp.ErrorMessage, "503") {
					t.Fatalf("expected error status with 503 for get_file_context, got status=%q err=%q", sp.Status, sp.ErrorMessage)
				}
			}
		}
	}
	if !sawChat0 || !sawChat1 || !sawToolOK || !sawToolErr {
		t.Fatalf("missing expected spans: chat0=%v chat1=%v toolOK=%v toolErr=%v", sawChat0, sawChat1, sawToolOK, sawToolErr)
	}

	tree, found, err := ts.GetTraceTree(ctx, traceID, nil)
	if err != nil || !found || tree == nil || len(tree.Roots) != 2 {
		t.Fatalf("expected 2 root chat spans in trace tree, found=%v err=%v roots=%d", found, err, len(tree.Roots))
	}

	// Timestamp-less assistant events MUST anchor to PiStreamMeta.StartTime rather than time.Now().
	anchor := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	tsLess := `{"type":"message_end","message":{"role":"assistant","provider":"openai-codex","model":"gpt-6.2-sol","stopReason":"stop","durationMs":250,"content":[{"type":"text","text":"ok"}]}}`
	anchored, err := ConvertPiJSONStreamToSpans([]byte(tsLess), PiStreamMeta{
		TraceID:   DeriveTraceID("anchored-test"),
		StartTime: anchor,
	})
	if err != nil || len(anchored) != 1 {
		t.Fatalf("ConvertPiJSONStreamToSpans timestamp-less: len=%d err=%v", len(anchored), err)
	}
	if anchored[0].StartNs != anchor.UnixNano() {
		t.Fatalf("expected timestamp-less span anchored to %d, got %d", anchor.UnixNano(), anchored[0].StartNs)
	}
}
