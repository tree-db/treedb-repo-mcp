package traces

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/zeebo/xxh3"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// PiStreamMeta supplies correlation and resource metadata when converting an
// in-process Pi --mode json NDJSON event stream into traces-db SpanRecords.
type PiStreamMeta struct {
	TraceID         string    // optional explicit 32-hex trace_id; derived from SessionID if empty
	ParentSpanID    string    // optional parent span_id for top-level chat spans (e.g. review root span)
	SessionID       string    // logical session identifier (e.g. review record ID)
	AgentID         string    // agent identifier recorded on resource attributes (default "autoreview-pi")
	Repo            string    // canonical "owner/repo"
	Host            string    // host.name resource attribute (defaults to os.Hostname())
	Provider        string    // fallback gen_ai.provider.name when absent from events
	Model           string    // fallback gen_ai.request.model when absent from events
	Prompt          string    // initial user prompt recorded on turn 1 when present
	StartTime       time.Time // anchor timestamp when events omit explicit timestamps
	Round           int       // 0 = initial pass, 1/2 = follow-up rounds (prevents span_id collisions)
	MaxPayloadBytes int       // defaults to DefaultMaxPayloadBytes (256 KiB)
}

// DeriveTraceID normalizes a 32-hex trace ID or hashes an arbitrary key with
// xxh3-128 into a deterministic lowercase 32-hex W3C trace ID.
func DeriveTraceID(key string) string {
	return deriveTraceID(key)
}

// DeriveRootSpanID hashes a seed string deterministically into a non-zero
// lowercase 16-hex W3C span ID (suitable for traceparent headers).
func DeriveRootSpanID(seed string) string {
	h := xxh3.HashString(seed)
	if h == 0 {
		h = 1
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], h)
	return hex.EncodeToString(buf[:])
}

type piToolExecOutcome struct {
	hasResult bool
	isError   bool
	result    string
}

// ConvertPiJSONStreamToSpans converts a Pi --mode json NDJSON event stream
// into normalized traces-db SpanRecords using the exact same OTLP attribute
// schema, secret redaction (redactToolArgsJSON / memory.RedactSecrets), and ID
// derivation as PiTailer. Enriches matching execute_tool spans with
// tool_execution_end status/error/result metadata when present in the stream.
func ConvertPiJSONStreamToSpans(raw []byte, meta PiStreamMeta) ([]SpanRecord, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	maxPayload := meta.MaxPayloadBytes
	if maxPayload <= 0 {
		maxPayload = DefaultMaxPayloadBytes
	}
	sessionID := strings.TrimSpace(meta.SessionID)
	traceID := strings.TrimSpace(meta.TraceID)
	if traceID == "" {
		if sessionID != "" {
			traceID = deriveTraceID(sessionID)
		} else {
			traceID = deriveTraceID("pi-stream")
		}
	} else {
		traceID = deriveTraceID(traceID)
	}
	if sessionID == "" {
		sessionID = traceID
	}
	agentID := strings.TrimSpace(meta.AgentID)
	if agentID == "" {
		agentID = "autoreview-pi"
	}
	host := strings.TrimSpace(meta.Host)
	if host == "" {
		host, _ = os.Hostname()
	}

	helper := &PiTailer{
		maxPayloadBytes: maxPayload,
	}

	var (
		model      = strings.TrimSpace(meta.Model)
		provider   = strings.TrimSpace(meta.Provider)
		userPrompt = meta.Prompt
		prevStepNs int64
		generation uint64
		spans      []piOTLPJSONSpan
		outcomes   = make(map[string]piToolExecOutcome)
		scratch    []byte
	)
	if meta.Round > 0 {
		generation = uint64(meta.Round)
	}
	if !meta.StartTime.IsZero() {
		prevStepNs = meta.StartTime.UTC().UnixNano()
	}

	offset := int64(0)
	for _, rawLine := range bytes.Split(trimmed, []byte{'\n'}) {
		lineLen := int64(len(rawLine)) + 1
		lineOffset := offset
		offset += lineLen

		line := bytes.TrimSpace(rawLine)
		if len(line) == 0 || line[0] != '{' || !jsoncodec.Valid(line) {
			continue
		}

		var typ string
		var tsStr string
		var lineTsNum int64
		var msgBytes []byte
		var toolCallID string
		var isErr bool
		var resText string

		_ = jsoncodec.DecodeObject(line, func(key, val []byte, dt jsonparser.ValueType) error {
			switch string(key) {
			case "type":
				if dt == jsonparser.String {
					typ, _ = jsoncodec.String(val, dt, &scratch)
				}
			case "timestamp":
				if dt == jsonparser.String {
					tsStr, _ = jsoncodec.String(val, dt, &scratch)
				} else if dt == jsonparser.Number {
					lineTsNum, _ = parsePiInt64Flex(val, dt)
				}
			case "message":
				if dt == jsonparser.Object {
					msgBytes = val
				}
			case "toolCallId", "tool_call_id":
				if dt == jsonparser.String {
					toolCallID, _ = jsoncodec.String(val, dt, &scratch)
				}
			case "isError", "is_error":
				if dt == jsonparser.Boolean {
					isErr, _ = jsoncodec.Bool(val, dt)
				}
			case "result", "error":
				if txt := extractStreamToolResultText(val, dt, &scratch); txt != "" {
					if resText != "" {
						resText += "\n" + txt
					} else {
						resText = txt
					}
				}
			}
			return nil
		})

		switch typ {
		case "tool_execution_end":
			if toolCallID != "" {
				oc := outcomes[toolCallID]
				oc.hasResult = true
				oc.isError = oc.isError || isErr
				if resText != "" {
					oc.result = resText
				}
				outcomes[toolCallID] = oc
			}
		case "message_end":
			var parsed piSessionLine
			if len(msgBytes) > 0 {
				if err := parsePiMessageObject(msgBytes, &parsed, &scratch); err != nil {
					continue
				}
			} else {
				if err := parsePiMessageObject(line, &parsed, &scratch); err != nil {
					continue
				}
			}
			if parsed.Timestamp == "" && tsStr != "" {
				parsed.Timestamp = tsStr
			}
			if parsed.MessageTimestamp == 0 && lineTsNum > 0 {
				parsed.MessageTimestamp = lineTsNum
			}
			if !strings.EqualFold(strings.TrimSpace(parsed.Role), "assistant") {
				continue
			}
			if parsed.Model != "" {
				model = parsed.Model
			}
			if parsed.Provider != "" {
				provider = parsed.Provider
			}
			lineTsNs := parseAGYTimestampNs(parsed.Timestamp)
			var startNs, durMs int64
			if parsed.MessageTimestamp <= 0 && lineTsNs <= 0 && prevStepNs > 0 {
				// Anchor timestamp-less events to the captured round start or
				// previous turn end instead of time.Now() (important when
				// conversion runs during deferred flushing after review end).
				startNs = prevStepNs
				durMs = parsed.DurationMs
				if durMs < 0 {
					durMs = 0
				}
			} else {
				startNs, durMs = computePiSpanTiming(parsed.MessageTimestamp, lineTsNs, parsed.DurationMs, prevStepNs)
			}
			turnSpans := helper.buildSpansFromAssistant(
				sessionID, traceID,
				generation, lineOffset, startNs, durMs,
				model, provider, userPrompt,
				parsed,
			)
			// Only attach the full prompt on the first assistant turn.
			userPrompt = ""
			endNs := startNs + durMs*int64(time.Millisecond)
			if endNs > prevStepNs {
				prevStepNs = endNs
			}
			spans = append(spans, turnSpans...)
		}
	}

	if len(spans) == 0 {
		return nil, nil
	}

	// Enrich matching execute_tool spans with tool_execution_end outcomes.
	for i := range spans {
		sp := &spans[i]
		if sp.ParentSpanID == "" {
			continue
		}
		var tcID string
		for _, kv := range sp.Attributes {
			if kv.Key == "pi.tool_call_id" && kv.Value.StringValue != nil {
				tcID = *kv.Value.StringValue
				break
			}
		}
		if tcID == "" {
			continue
		}
		oc, ok := outcomes[tcID]
		if !ok || !oc.hasResult {
			continue
		}
		if oc.isError {
			sp.Status.Code = 2
			if oc.result != "" {
				sp.Status.Message = helper.redactPayload(oc.result)
			}
		} else {
			sp.Status.Code = 1
		}
		if oc.result != "" {
			sp.Attributes = append(sp.Attributes, piOTLPStrAttr("gen_ai.tool.call.result", helper.redactPayload(oc.result)))
		}
	}

	resAttrs := []piOTLPJSONKV{
		piOTLPStrAttr("service.name", "pi"),
		piOTLPStrAttr("treedb.client", "pi"),
		piOTLPStrAttr("treedb.session_id", sessionID),
		piOTLPStrAttr("treedb.agent_id", agentID),
	}
	if host != "" {
		resAttrs = append(resAttrs, piOTLPStrAttr("host.name", host))
	}
	if repo := strings.TrimSpace(meta.Repo); repo != "" {
		resAttrs = append(resAttrs, piOTLPStrAttr("treedb.repo", repo))
	}
	if meta.Round > 0 {
		resAttrs = append(resAttrs, piOTLPIntAttr("treedb.review.round", int64(meta.Round)))
	}

	payload, err := jsoncodec.Marshal(piOTLPJSONExportRequest{
		ResourceSpans: []piOTLPJSONResourceSpans{{
			Resource:   piOTLPJSONResource{Attributes: resAttrs},
			ScopeSpans: []piOTLPJSONScopeSpans{{Spans: spans}},
		}},
	})
	if err != nil {
		return nil, fmt.Errorf("traces: marshal pi stream OTLP payload: %w", err)
	}
	records, _, err := DecodeOTLPTracesJSON(payload)
	if err != nil {
		return nil, fmt.Errorf("traces: decode pi stream OTLP payload: %w", err)
	}
	parentSpanID := strings.ToLower(strings.TrimSpace(meta.ParentSpanID))
	for i := range records {
		if parentSpanID != "" && records[i].ParentSpanID == "" {
			records[i].ParentSpanID = parentSpanID
		}
		if strings.HasSuffix(records[i].InputText, TruncationMarker) ||
			strings.HasSuffix(records[i].OutputText, TruncationMarker) ||
			strings.HasSuffix(records[i].ToolArgsJSON, TruncationMarker) ||
			strings.HasSuffix(records[i].ToolResultText, TruncationMarker) ||
			strings.HasSuffix(records[i].ErrorMessage, TruncationMarker) {
			records[i].PayloadTruncated = true
		}
	}
	return records, nil
}

func extractStreamToolResultText(val []byte, dt jsonparser.ValueType, scratch *[]byte) string {
	switch dt {
	case jsonparser.String:
		s, err := jsoncodec.String(val, dt, scratch)
		if err == nil {
			return s
		}
	case jsonparser.Object:
		var parts []string
		_ = jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
			switch string(k) {
			case "error", "message", "text":
				if vdt == jsonparser.String {
					if s, err := jsoncodec.String(v, vdt, scratch); err == nil && s != "" {
						parts = append(parts, s)
					}
				}
			case "content":
				var sub piSessionLine
				if vdt == jsonparser.Array && parsePiContentArray(v, &sub, scratch) == nil && sub.TextContent != "" {
					parts = append(parts, sub.TextContent)
				} else if vdt == jsonparser.String {
					if s, err := jsoncodec.String(v, vdt, scratch); err == nil && s != "" {
						parts = append(parts, s)
					}
				}
			}
			return nil
		})
		return strings.Join(parts, "\n")
	}
	return ""
}
