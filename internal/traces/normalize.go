package traces

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// untimestampedLogRecordSeq and untimestampedLogRecordBootNonce salt log
// records that omit both timeUnixNano and observedTimeUnixNano so distinct
// timestamp-free events are never silently deduplicated across exports or
// across process restarts.
var (
	untimestampedLogRecordSeq       atomic.Uint64
	untimestampedLogRecordBootNonce = newUntimestampedLogRecordBootNonce()
)

func newUntimestampedLogRecordBootNonce() [16]byte {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		binary.LittleEndian.PutUint64(b[:8], uint64(time.Now().UnixNano()))
		binary.LittleEndian.PutUint64(b[8:], uint64(os.Getpid()))
	}
	return b
}

type otlpValKind uint8

const (
	otlpValNone otlpValKind = iota
	otlpValString
	otlpValBytes
	otlpValInt
	otlpValDouble
	otlpValBool
	otlpValArray
	otlpValKVList
)

type otlpAttr struct {
	Key       string
	Kind      otlpValKind
	StrVal    string
	IntVal    int64
	FltVal    float64
	BoolVal   bool
	StrSlice  []string
	ArrayVals []otlpAttr
	KVVals    []otlpAttr
}

func (a otlpAttr) asString() string {
	switch a.Kind {
	case otlpValString, otlpValBytes, otlpValArray, otlpValKVList:
		return a.StrVal
	case otlpValInt:
		return strconv.FormatInt(a.IntVal, 10)
	case otlpValDouble:
		return strconv.FormatFloat(a.FltVal, 'g', -1, 64)
	case otlpValBool:
		if a.BoolVal {
			return "true"
		}
		return "false"
	default:
		return ""
	}
}

func (a otlpAttr) asInt64() (int64, bool) {
	switch a.Kind {
	case otlpValInt:
		return a.IntVal, true
	case otlpValDouble:
		return int64(a.FltVal), true
	case otlpValString:
		v, err := strconv.ParseInt(strings.TrimSpace(a.StrVal), 10, 64)
		return v, err == nil
	default:
		return 0, false
	}
}

func (a otlpAttr) asFloat64() (float64, bool) {
	switch a.Kind {
	case otlpValDouble:
		return a.FltVal, true
	case otlpValInt:
		return float64(a.IntVal), true
	case otlpValString:
		v, err := strconv.ParseFloat(strings.TrimSpace(a.StrVal), 64)
		return v, err == nil
	default:
		return 0, false
	}
}

func (a otlpAttr) asAny() any {
	switch a.Kind {
	case otlpValString, otlpValBytes:
		return a.StrVal
	case otlpValInt:
		return a.IntVal
	case otlpValDouble:
		if math.IsNaN(a.FltVal) || math.IsInf(a.FltVal, 0) {
			// JSON has no such number, and one would lose all the other attributes.
			return strconv.FormatFloat(a.FltVal, 'g', -1, 64)
		}
		return a.FltVal
	case otlpValBool:
		return a.BoolVal
	case otlpValArray, otlpValKVList:
		return jsoncodec.RawMessage(a.StrVal)
	default:
		return nil
	}
}

type otlpEvent struct {
	Name  string
	Attrs []otlpAttr
}

type otlpSpan struct {
	TraceID       string
	SpanID        string
	ParentSpanID  string
	Name          string
	StartNs       int64
	EndNs         int64
	StatusCode    int
	StatusMessage string
	Attrs         []otlpAttr
	Events        []otlpEvent
}

type otlpScope struct {
	Name    string
	Version string
	Attrs   []otlpAttr
}

type otlpLogRecord struct {
	TimeNs         int64
	ObservedTimeNs int64
	SeverityNumber int
	SeverityText   string
	Body           string
	BodyVal        otlpAttr
	TraceID        string
	SpanID         string
	EventName      string
	Attrs          []otlpAttr
}

type otlpResourceMeta struct {
	ServiceName string
	Client      string
	Host        string
	AgentID     string
	Repo        string
	SessionID   string
	TenantID    string
	ProjectID   string
	OwnerID     string
	ACLGroups   []string
	Sensitivity string
}

func extractResourceMeta(attrs []otlpAttr) otlpResourceMeta {
	var m otlpResourceMeta
	for _, a := range attrs {
		switch a.Key {
		case "service.name":
			m.ServiceName = strings.TrimSpace(a.asString())
		case "host.name":
			m.Host = strings.TrimSpace(a.asString())
		case "treedb.agent_id":
			m.AgentID = strings.TrimSpace(a.asString())
		case "treedb.repo":
			m.Repo = strings.TrimSpace(a.asString())
		case "treedb.client":
			m.Client = strings.TrimSpace(a.asString())
		case "treedb.session_id", "session.id":
			m.SessionID = strings.TrimSpace(a.asString())
		case "treedb.tenant_id":
			m.TenantID = strings.TrimSpace(a.asString())
		case "treedb.project_id":
			m.ProjectID = strings.TrimSpace(a.asString())
		case "treedb.owner_id":
			m.OwnerID = strings.TrimSpace(a.asString())
		case "treedb.acl_groups":
			if len(a.StrSlice) > 0 {
				m.ACLGroups = append([]string(nil), a.StrSlice...)
			} else if s := strings.TrimSpace(a.asString()); s != "" {
				for _, part := range strings.Split(s, ",") {
					if p := strings.TrimSpace(part); p != "" {
						m.ACLGroups = append(m.ACLGroups, p)
					}
				}
			}
		case "treedb.sensitivity":
			m.Sensitivity = strings.TrimSpace(a.asString())
		}
	}
	return m
}

func applyResourceMeta(rec *SpanRecord, m otlpResourceMeta) {
	rec.Host = m.Host
	rec.AgentID = m.AgentID
	rec.Repo = m.Repo
	rec.SessionID = m.SessionID
	rec.TenantID = m.TenantID
	rec.ProjectID = m.ProjectID
	rec.OwnerID = m.OwnerID
	if len(m.ACLGroups) > 0 {
		rec.ACLGroups = append([]string(nil), m.ACLGroups...)
	}
	rec.Sensitivity = m.Sensitivity
	if m.Client != "" {
		rec.Client = m.Client
	} else if m.ServiceName != "" {
		if strings.Contains(strings.ToLower(m.ServiceName), "codex") {
			rec.Client = "codex"
		} else {
			rec.Client = m.ServiceName
		}
	}
}

func normalizeSpan(resMeta otlpResourceMeta, resAttrs []otlpAttr, sp otlpSpan) (SpanRecord, bool) {
	tid := normalizeID(sp.TraceID)
	sid := normalizeID(sp.SpanID)
	if tid == "" || sid == "" {
		return SpanRecord{}, false
	}

	rec := SpanRecord{
		TraceID:      tid,
		SpanID:       sid,
		ParentSpanID: normalizeID(sp.ParentSpanID),
		StartNs:      sp.StartNs,
	}
	if sp.EndNs > sp.StartNs && sp.StartNs > 0 {
		rec.DurationMs = (sp.EndNs - sp.StartNs) / int64(time.Millisecond)
	}
	applyResourceMeta(&rec, resMeta)

	var extra map[string]any
	addExtra := func(a otlpAttr) {
		if a.Key == "" || isAccountIdentifierKey(a.Key) {
			return
		}
		if extra == nil {
			extra = make(map[string]any, 4)
		}
		extra[a.Key] = a.asAny()
	}

	var isCodex bool
	var hasRetriever bool
	for _, a := range sp.Attrs {
		if strings.HasPrefix(a.Key, "codex.") {
			isCodex = true
		}
		if strings.HasPrefix(a.Key, "retriever.") {
			hasRetriever = true
		}
		if !applySemanticAttr(&rec, a) {
			addExtra(a)
		}
	}

	for _, ev := range sp.Events {
		applySpanEvent(&rec, ev)
	}

	if isCodex && (rec.Client == "" || rec.Client == resMeta.ServiceName) {
		rec.Client = "codex"
	}
	if rec.OpName == "" {
		if hasRetriever {
			rec.OpName = "retriever"
		} else if rec.ToolName != "" {
			rec.OpName = "execute_tool"
		} else if sp.Name != "" {
			rec.OpName = sp.Name
		}
	}

	switch sp.StatusCode {
	case 2:
		rec.Status = "error"
		if rec.ErrorMessage == "" && sp.StatusMessage != "" {
			rec.ErrorMessage = sp.StatusMessage
		}
	case 1:
		rec.Status = "ok"
	default:
		if rec.ErrorType != "" || rec.ErrorMessage != "" {
			rec.Status = "error"
		} else {
			rec.Status = "ok"
		}
	}

	// Preserve non-mapped resource attributes if any
	for _, ra := range resAttrs {
		// What the request itself says wins over a default for the whole process.
		if _, set := extra[ra.Key]; !set && !isKnownResourceKey(ra.Key) {
			addExtra(ra)
		}
	}
	if len(extra) > 0 {
		if b, err := jsoncodec.Marshal(extra); err == nil {
			rec.AttributesJSON = string(b)
		}
	}
	setSpanErrorGroup(&rec, false)
	return rec, true
}

// setSpanErrorGroup computes and stores SpanRecord.ErrorGroup for unencrypted
// error spans using the canonical errorGroupOf fingerprint so columnar rollups
// can group errors without bulk primary-document fetches. Encrypted spans
// always leave ErrorGroup empty so plaintext message fingerprints are never
// persisted alongside ciphertext.
func setSpanErrorGroup(rec *SpanRecord, encrypted bool) {
	if rec == nil {
		return
	}
	if encrypted || !isErrorSpan(rec) {
		rec.ErrorGroup = ""
		return
	}
	_, group, _ := errorGroupOf(rec.ErrorType, rec.ErrorMessage, "", "", false)
	rec.ErrorGroup = fingerprint(group)
}

func normalizeLogRecord(resMeta otlpResourceMeta, resAttrs []otlpAttr, scope otlpScope, lr otlpLogRecord, seen map[[32]byte]uint64) (SpanRecord, bool) {
	hasSourceTimestamp := lr.TimeNs > 0 || lr.ObservedTimeNs > 0
	rec := SpanRecord{
		TraceID:      normalizeID(lr.TraceID),
		ParentSpanID: normalizeID(lr.SpanID),
		StartNs:      lr.TimeNs,
	}
	if rec.StartNs <= 0 {
		rec.StartNs = lr.ObservedTimeNs
	}
	if rec.StartNs <= 0 {
		rec.StartNs = time.Now().UnixNano()
	}
	applyResourceMeta(&rec, resMeta)

	var extra map[string]any
	addExtra := func(a otlpAttr) {
		if a.Key == "" || isAccountIdentifierKey(a.Key) {
			return
		}
		if extra == nil {
			extra = make(map[string]any, 4)
		}
		extra[a.Key] = a.asAny()
	}

	isCodex := strings.HasPrefix(strings.ToLower(lr.EventName), "codex.") ||
		strings.Contains(strings.ToLower(resMeta.ServiceName), "codex")
	hasSemanticEvent := lr.EventName != ""
	for _, a := range lr.Attrs {
		if strings.HasPrefix(a.Key, "codex.") {
			isCodex = true
		}
		if applySemanticAttr(&rec, a) {
			hasSemanticEvent = true
		} else {
			addExtra(a)
		}
	}
	if isCodex && (rec.Client == "" || rec.Client == resMeta.ServiceName) {
		rec.Client = "codex"
	}

	// Derive TraceID from SessionID if log record carries session/conversation identity without OTel trace_id.
	if rec.TraceID == "" && rec.SessionID != "" {
		rec.TraceID = rec.SessionID
	}
	if rec.TraceID == "" {
		// Reject log records that have neither trace_id nor session_id.
		return SpanRecord{}, false
	}
	if !hasSemanticEvent && lr.Body == "" && len(lr.Attrs) == 0 {
		return SpanRecord{}, false
	}
	// Always assign an independent record ID for log-originated spans so
	// multiple logs correlated to the same active span never collide with each
	// other or with the parent span. When a source timestamp is present, use a
	// deterministic content hash + per-export occurrence counter so repeated
	// deliveries of the same export produce identical IDs and are deduplicated.
	// When both TimeNs and ObservedTimeNs are omitted, salt with a monotonic
	// counter so distinct timestamp-free events are never silently dropped
	// across separate exports.
	// The correlated active span ID, if any, is preserved in rec.ParentSpanID.
	fp := logRecordContentHash(rec.TraceID, rec.ParentSpanID, scope, lr, resAttrs)
	var idSum [32]byte
	if hasSourceTimestamp {
		var occ uint64
		if seen != nil {
			occ = seen[fp]
			seen[fp] = occ + 1
		}
		var idInput [41]byte
		copy(idInput[:32], fp[:])
		idInput[32] = 0
		binary.LittleEndian.PutUint64(idInput[33:], occ)
		idSum = sha256.Sum256(idInput[:])
	} else {
		var idInput [57]byte
		copy(idInput[:32], fp[:])
		idInput[32] = 1
		copy(idInput[33:49], untimestampedLogRecordBootNonce[:])
		binary.LittleEndian.PutUint64(idInput[49:], untimestampedLogRecordSeq.Add(1))
		idSum = sha256.Sum256(idInput[:])
	}
	rec.SpanID = "log-" + hex.EncodeToString(idSum[:16])

	if rec.OpName == "" {
		evLower := strings.ToLower(lr.EventName)
		switch {
		case rec.ToolName != "" || strings.Contains(evLower, "tool"):
			rec.OpName = "execute_tool"
		case rec.Model != "" || rec.InputTokens > 0 || rec.OutputTokens > 0 ||
			strings.Contains(evLower, "api_request") || strings.Contains(evLower, "chat") || strings.Contains(evLower, "sse_event"):
			rec.OpName = "chat"
		case strings.HasSuffix(evLower, "user_prompt"):
			rec.OpName = "user_input" // also when the client leaves out the text
		default:
			rec.OpName = "log_event"
		}
	}

	if lr.SeverityNumber >= 17 || strings.EqualFold(lr.SeverityText, "ERROR") || strings.EqualFold(lr.SeverityText, "FATAL") {
		rec.Status = "error"
		if rec.ErrorMessage == "" && lr.Body != "" {
			rec.ErrorMessage = lr.Body
		}
	} else if rec.ErrorType != "" || rec.ErrorMessage != "" {
		rec.Status = "error"
	} else {
		rec.Status = "ok"
	}

	if lr.Body != "" && rec.OutputText == "" && rec.ErrorMessage != lr.Body {
		rec.OutputText = lr.Body
	}
	if lr.EventName != "" {
		if extra == nil {
			extra = make(map[string]any, 2)
		}
		extra["event.name"] = lr.EventName
	}
	for _, ra := range resAttrs {
		// What the request itself says wins over a default for the whole process.
		if _, set := extra[ra.Key]; !set && !isKnownResourceKey(ra.Key) {
			addExtra(ra)
		}
	}
	if len(extra) > 0 {
		if b, err := jsoncodec.Marshal(extra); err == nil {
			rec.AttributesJSON = string(b)
		}
	}
	setSpanErrorGroup(&rec, false)
	return rec, true
}

func canonicalFloat64Bits(v float64) uint64 {
	switch {
	case math.IsNaN(v):
		return 0x7ff8000000000001
	case v == 0:
		return 0 // normalize -0.0 and +0.0
	default:
		return math.Float64bits(v)
	}
}

func compareOTLPAttr(a, b otlpAttr) int {
	if c := strings.Compare(a.Key, b.Key); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
		return c
	}
	switch a.Kind {
	case otlpValString, otlpValBytes:
		return strings.Compare(a.StrVal, b.StrVal)
	case otlpValArray:
		if len(a.ArrayVals) == 0 && len(b.ArrayVals) == 0 {
			return strings.Compare(a.StrVal, b.StrVal)
		}
		if c := cmp.Compare(len(a.ArrayVals), len(b.ArrayVals)); c != 0 {
			return c
		}
		for i := range a.ArrayVals {
			if c := compareOTLPAttr(a.ArrayVals[i], b.ArrayVals[i]); c != 0 {
				return c
			}
		}
		return 0
	case otlpValKVList:
		if len(a.KVVals) == 0 && len(b.KVVals) == 0 {
			return strings.Compare(a.StrVal, b.StrVal)
		}
		if c := cmp.Compare(len(a.KVVals), len(b.KVVals)); c != 0 {
			return c
		}
		sa := make([]otlpAttr, len(a.KVVals))
		copy(sa, a.KVVals)
		sort.Slice(sa, func(i, j int) bool { return compareOTLPAttr(sa[i], sa[j]) < 0 })
		sb := make([]otlpAttr, len(b.KVVals))
		copy(sb, b.KVVals)
		sort.Slice(sb, func(i, j int) bool { return compareOTLPAttr(sb[i], sb[j]) < 0 })
		for i := range sa {
			if c := compareOTLPAttr(sa[i], sb[i]); c != 0 {
				return c
			}
		}
		return 0
	case otlpValInt:
		return cmp.Compare(a.IntVal, b.IntVal)
	case otlpValDouble:
		return cmp.Compare(canonicalFloat64Bits(a.FltVal), canonicalFloat64Bits(b.FltVal))
	case otlpValBool:
		if a.BoolVal == b.BoolVal {
			return 0
		}
		if !a.BoolVal {
			return -1
		}
		return 1
	default:
		return 0
	}
}

func logRecordContentHash(traceID, parentSpanID string, scope otlpScope, lr otlpLogRecord, resAttrs []otlpAttr) [32]byte {
	h := sha256.New()
	writeString := func(s string) {
		var lenBuf [8]byte
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(s)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(s))
	}
	writeInt64 := func(v int64) {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		_, _ = h.Write(buf[:])
	}
	var writeVal func(a otlpAttr)
	var writeAttrs func(attrs []otlpAttr)
	writeVal = func(a otlpAttr) {
		_, _ = h.Write([]byte{byte(a.Kind)})
		switch a.Kind {
		case otlpValString, otlpValBytes:
			writeString(a.StrVal)
		case otlpValArray:
			writeInt64(int64(len(a.ArrayVals)))
			for _, elem := range a.ArrayVals {
				writeVal(elem)
			}
		case otlpValKVList:
			writeAttrs(a.KVVals)
		case otlpValInt:
			writeInt64(a.IntVal)
		case otlpValDouble:
			writeInt64(int64(canonicalFloat64Bits(a.FltVal)))
		case otlpValBool:
			if a.BoolVal {
				_, _ = h.Write([]byte{1})
			} else {
				_, _ = h.Write([]byte{0})
			}
		}
	}
	writeAttrs = func(attrs []otlpAttr) {
		var lenBuf [8]byte
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(attrs)))
		_, _ = h.Write(lenBuf[:])
		if len(attrs) == 0 {
			return
		}
		sorted := make([]otlpAttr, len(attrs))
		copy(sorted, attrs)
		sort.Slice(sorted, func(i, j int) bool {
			return compareOTLPAttr(sorted[i], sorted[j]) < 0
		})
		for _, a := range sorted {
			writeString(a.Key)
			writeVal(a)
		}
	}

	writeString(traceID)
	writeString(parentSpanID)
	writeString(lr.EventName)
	writeInt64(lr.TimeNs)
	writeInt64(lr.ObservedTimeNs)
	writeInt64(int64(lr.SeverityNumber))
	writeString(lr.SeverityText)
	bodyVal := lr.BodyVal
	if bodyVal.Kind == otlpValNone && lr.Body != "" {
		bodyVal = otlpAttr{Kind: otlpValString, StrVal: lr.Body}
	}
	writeVal(bodyVal)
	writeAttrs(lr.Attrs)
	writeString(scope.Name)
	writeString(scope.Version)
	writeAttrs(scope.Attrs)
	writeAttrs(resAttrs)

	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func isKnownResourceKey(k string) bool {
	switch k {
	case "service.name", "host.name", "treedb.agent_id", "treedb.repo", "treedb.client",
		"treedb.session_id", "session.id", "treedb.tenant_id", "treedb.project_id",
		"treedb.owner_id", "treedb.acl_groups", "treedb.sensitivity":
		return true
	default:
		return false
	}
}

// isAccountIdentifierKey reports attributes that identify a person or their
// account. Clients send them by default and traces do not need them, so they
// are dropped before storage.
func isAccountIdentifierKey(k string) bool {
	switch k {
	case "user.email", "user.id", "user.account_id", "user.account_uuid", "organization.id":
		return true
	default:
		return false
	}
}

// applySemanticAttr maps OTel GenAI, OpenInference, Codex CLI, and TreeDB
// attributes onto canonical SpanRecord fields. Returns true if the attribute
// was consumed by a dedicated field.
func applySemanticAttr(rec *SpanRecord, a otlpAttr) bool {
	switch a.Key {
	// --- OpenTelemetry GenAI (gen_ai.*) ---
	case "gen_ai.operation.name":
		rec.OpName = strings.TrimSpace(a.asString())
		return true
	case "gen_ai.provider.name", "gen_ai.system":
		if rec.Provider == "" || a.Key == "gen_ai.provider.name" {
			rec.Provider = strings.TrimSpace(a.asString())
		}
		return true
	case "gen_ai.request.model":
		if rec.Model == "" {
			rec.Model = strings.TrimSpace(a.asString())
		}
		return true
	case "gen_ai.response.model":
		if v := strings.TrimSpace(a.asString()); v != "" {
			rec.Model = v
		}
		return true
	case "gen_ai.usage.input_tokens":
		if v, ok := a.asInt64(); ok {
			rec.InputTokens = v
		}
		return true
	case "gen_ai.usage.output_tokens":
		if v, ok := a.asInt64(); ok {
			rec.OutputTokens = v
		}
		return true
	case "gen_ai.usage.reasoning_tokens", "gen_ai.usage.output_tokens.reasoning":
		if v, ok := a.asInt64(); ok {
			rec.ReasoningTokens = v
		}
		return true
	case "gen_ai.usage.cache_read.input_tokens":
		if v, ok := a.asInt64(); ok {
			rec.CacheReadTokens = v
		}
		return true
	case "gen_ai.usage.cache_creation.input_tokens", "cache_creation_tokens":
		if v, ok := a.asInt64(); ok {
			rec.CacheCreateTokens = v
		}
		return true
	case "gen_ai.cost.usd", "gen_ai.usage.cost", "cost_usd":
		// Ignore negative, NaN and infinite costs: one bad value would spoil every total.
		if v, ok := a.asFloat64(); ok && v >= 0 && !math.IsInf(v, 0) {
			rec.CostUSD, rec.CostSource = v, costReported // zero is a price too
		}
		return true
	case "gen_ai.tool.name":
		rec.ToolName = strings.TrimSpace(a.asString())
		return true
	case "gen_ai.tool.call.arguments", "gen_ai.tool.arguments":
		rec.ToolArgsJSON = a.asString()
		return true
	case "gen_ai.tool.call.result", "gen_ai.tool.result":
		rec.ToolResultText = a.asString()
		return true
	case "gen_ai.prompt", "gen_ai.input.messages":
		rec.InputText = a.asString()
		return true
	case "gen_ai.completion", "gen_ai.output.messages":
		rec.OutputText = a.asString()
		return true
	case "gen_ai.conversation.id":
		if rec.SessionID == "" {
			rec.SessionID = strings.TrimSpace(a.asString())
		}
		return true

	// --- OpenInference (llm.*, tool.*, input.value, output.value) ---
	case "openinference.span.kind":
		if rec.OpName == "" {
			switch strings.ToUpper(strings.TrimSpace(a.asString())) {
			case "LLM":
				rec.OpName = "chat"
			case "TOOL":
				rec.OpName = "execute_tool"
			case "RETRIEVER":
				rec.OpName = "retriever"
			default:
				rec.OpName = strings.ToLower(strings.TrimSpace(a.asString()))
			}
		}
		return true
	case "llm.model_name":
		if rec.Model == "" {
			rec.Model = strings.TrimSpace(a.asString())
		}
		return true
	case "llm.provider", "llm.system":
		if rec.Provider == "" {
			rec.Provider = strings.TrimSpace(a.asString())
		}
		return true
	case "llm.token_count.prompt":
		if v, ok := a.asInt64(); ok {
			rec.InputTokens = v
		}
		return true
	case "llm.token_count.completion":
		if v, ok := a.asInt64(); ok {
			rec.OutputTokens = v
		}
		return true
	case "llm.token_count.prompt_details.cache_read":
		if v, ok := a.asInt64(); ok {
			rec.CacheReadTokens = v
		}
		return true
	case "llm.token_count.prompt_details.cache_write":
		if v, ok := a.asInt64(); ok {
			rec.CacheCreateTokens = v
		}
		return true
	case "llm.token_count.completion_details.reasoning":
		if v, ok := a.asInt64(); ok {
			rec.ReasoningTokens = v
		}
		return true
	case "tool.name":
		if rec.ToolName == "" {
			rec.ToolName = strings.TrimSpace(a.asString())
		}
		return true
	case "tool.parameters":
		if rec.ToolArgsJSON == "" {
			rec.ToolArgsJSON = a.asString()
		}
		return true
	case "input.value":
		if rec.InputText == "" {
			rec.InputText = a.asString()
		}
		return true
	case "output.value":
		if rec.OutputText == "" {
			rec.OutputText = a.asString()
		}
		return true

	// --- Codex CLI (codex.* and standard Codex log attributes) ---
	case "conversation.id", "codex.conversation.id", "codex.session_id", "session.id":
		if rec.SessionID == "" {
			rec.SessionID = strings.TrimSpace(a.asString())
		}
		return true
	case "model", "codex.model":
		if rec.Model == "" {
			rec.Model = strings.TrimSpace(a.asString())
		}
		return true
	case "tool_name", "codex.tool_name":
		if rec.ToolName == "" {
			rec.ToolName = strings.TrimSpace(a.asString())
		}
		return true
	case "tool_args", "codex.tool_args", "arguments":
		if rec.ToolArgsJSON == "" {
			rec.ToolArgsJSON = a.asString()
		}
		return true
	case "tool_result", "codex.tool_result":
		if rec.ToolResultText == "" {
			rec.ToolResultText = a.asString()
		}
		return true
	case "duration_ms", "codex.duration_ms":
		if rec.DurationMs == 0 {
			if v, ok := a.asInt64(); ok {
				rec.DurationMs = v
			}
		}
		return true
	case "input_token_count", "input_tokens", "codex.input_tokens":
		if rec.InputTokens == 0 {
			if v, ok := a.asInt64(); ok {
				rec.InputTokens = v
			}
		}
		return true
	case "output_token_count", "output_tokens", "codex.output_tokens":
		if rec.OutputTokens == 0 {
			if v, ok := a.asInt64(); ok {
				rec.OutputTokens = v
			}
		}
		return true
	case "cached_token_count", "cache_read_tokens", "codex.cache_read_tokens":
		if rec.CacheReadTokens == 0 {
			if v, ok := a.asInt64(); ok {
				rec.CacheReadTokens = v
			}
		}
		return true
	case "reasoning_token_count", "reasoning_tokens", "codex.reasoning_tokens":
		if rec.ReasoningTokens == 0 {
			if v, ok := a.asInt64(); ok {
				rec.ReasoningTokens = v
			}
		}
		return true
	case "codex.prompt", "prompt":
		if rec.InputText == "" {
			rec.InputText = a.asString()
		}
		return true
	case "codex.completion":
		if rec.OutputText == "" {
			rec.OutputText = a.asString()
		}
		return true

	// --- Errors & TreeDB overrides ---
	case "error.type":
		rec.ErrorType = strings.TrimSpace(a.asString())
		return true
	case "error.message", "codex.error":
		if rec.ErrorMessage == "" {
			rec.ErrorMessage = a.asString()
		}
		return true
	case "treedb.agent_id":
		rec.AgentID = strings.TrimSpace(a.asString())
		return true
	case "treedb.repo":
		rec.Repo = strings.TrimSpace(a.asString())
		return true
	case "treedb.client":
		rec.Client = strings.TrimSpace(a.asString())
		return true
	case "treedb.tenant_id":
		rec.TenantID = strings.TrimSpace(a.asString())
		return true
	case "treedb.project_id":
		rec.ProjectID = strings.TrimSpace(a.asString())
		return true
	case "treedb.owner_id":
		rec.OwnerID = strings.TrimSpace(a.asString())
		return true
	case "treedb.sensitivity":
		rec.Sensitivity = strings.TrimSpace(a.asString())
		return true
	default:
		return false
	}
}

func applySpanEvent(rec *SpanRecord, ev otlpEvent) {
	switch ev.Name {
	case "gen_ai.content.prompt", "gen_ai.user.message", "gen_ai.system.message":
		for _, a := range ev.Attrs {
			if a.Key == "gen_ai.prompt" || a.Key == "content" || a.Key == "message" {
				if v := a.asString(); v != "" {
					if rec.InputText == "" {
						rec.InputText = v
					} else {
						rec.InputText += "\n" + v
					}
				}
			}
		}
	case "gen_ai.content.completion", "gen_ai.assistant.message", "gen_ai.choice":
		for _, a := range ev.Attrs {
			if a.Key == "gen_ai.completion" || a.Key == "content" || a.Key == "message" {
				if v := a.asString(); v != "" {
					if rec.OutputText == "" {
						rec.OutputText = v
					} else {
						rec.OutputText += "\n" + v
					}
				}
			}
		}
	case "exception":
		for _, a := range ev.Attrs {
			switch a.Key {
			case "exception.type":
				if rec.ErrorType == "" {
					rec.ErrorType = a.asString()
				}
			case "exception.message":
				if rec.ErrorMessage == "" {
					rec.ErrorMessage = a.asString()
				}
			}
		}
	}
}

func normalizeID(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return ""
	}
	allZero := true
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			allZero = false
			break
		}
	}
	if allZero {
		return ""
	}
	return s
}

// --- OTLP JSON Decoders (buger/jsonparser + internal/jsoncodec) ---

// DecodeOTLPTracesJSON decodes an OTLP JSON ExportTraceServiceRequest into
// canonical SpanRecord entries, returning (validSpans, rejectedCount, err).
func DecodeOTLPTracesJSON(raw []byte) ([]SpanRecord, int, error) {
	var out []SpanRecord
	var rejected int
	var scratch []byte

	err := jsoncodec.DecodeObjectStrict(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "resourceSpans", "resource_spans":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("%w: resourceSpans must be an array", jsoncodec.ErrInvalidJSON)
			}
			return jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
				if edt != jsonparser.Object {
					return fmt.Errorf("%w: resourceSpans element must be an object", jsoncodec.ErrInvalidJSON)
				}
				return decodeJSONResourceSpans(elem, &scratch, &out, &rejected)
			})
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, rejected, nil
}

// DecodeOTLPLogsJSON decodes an OTLP JSON ExportLogsServiceRequest into
// canonical SpanRecord entries, returning (validSpans, rejectedCount, err).
func DecodeOTLPLogsJSON(raw []byte) ([]SpanRecord, int, error) {
	var out []SpanRecord
	var rejected int
	var scratch []byte
	seen := make(map[[32]byte]uint64)

	err := jsoncodec.DecodeObjectStrict(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "resourceLogs", "resource_logs":
			if dt == jsonparser.Null {
				return nil
			}
			if dt != jsonparser.Array {
				return fmt.Errorf("%w: resourceLogs must be an array", jsoncodec.ErrInvalidJSON)
			}
			return jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
				if edt != jsonparser.Object {
					return fmt.Errorf("%w: resourceLogs element must be an object", jsoncodec.ErrInvalidJSON)
				}
				return decodeJSONResourceLogs(elem, &scratch, seen, &out, &rejected)
			})
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return out, rejected, nil
}

func decodeJSONResourceSpans(raw []byte, scratch *[]byte, out *[]SpanRecord, rejected *int) error {
	var resAttrs []otlpAttr
	var scopeSpansRaw []byte

	if err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "resource":
			if dt == jsonparser.Object {
				var err error
				resAttrs, err = decodeJSONResource(val, resAttrs, scratch)
				return err
			}
		case "scopeSpans", "scope_spans":
			if dt == jsonparser.Array {
				scopeSpansRaw = val
			} else if dt != jsonparser.Null {
				return fmt.Errorf("%w: scopeSpans must be an array", jsoncodec.ErrInvalidJSON)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if len(scopeSpansRaw) == 0 {
		return nil
	}
	resMeta := extractResourceMeta(resAttrs)
	return jsoncodec.DecodeArray(scopeSpansRaw, func(elem []byte, edt jsonparser.ValueType) error {
		if edt != jsonparser.Object {
			return fmt.Errorf("%w: scopeSpans element must be an object", jsoncodec.ErrInvalidJSON)
		}
		return jsoncodec.DecodeObject(elem, func(k, v []byte, dt jsonparser.ValueType) error {
			if string(k) == "spans" {
				if dt == jsonparser.Null {
					return nil
				}
				if dt != jsonparser.Array {
					return fmt.Errorf("%w: spans must be an array", jsoncodec.ErrInvalidJSON)
				}
				return jsoncodec.DecodeArray(v, func(spRaw []byte, sdt jsonparser.ValueType) error {
					if sdt != jsonparser.Object {
						return fmt.Errorf("%w: span must be an object", jsoncodec.ErrInvalidJSON)
					}
					sp, err := decodeJSONSpan(spRaw, scratch)
					if err != nil {
						return err
					}
					rec, ok := normalizeSpan(resMeta, resAttrs, sp)
					if !ok {
						*rejected++
					} else {
						*out = append(*out, rec)
					}
					return nil
				})
			}
			return nil
		})
	})
}

func decodeJSONResourceLogs(raw []byte, scratch *[]byte, seen map[[32]byte]uint64, out *[]SpanRecord, rejected *int) error {
	var resAttrs []otlpAttr
	var scopeLogsRaw []byte

	if err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "resource":
			if dt == jsonparser.Object {
				var err error
				resAttrs, err = decodeJSONResource(val, resAttrs, scratch)
				return err
			}
		case "scopeLogs", "scope_logs":
			if dt == jsonparser.Array {
				scopeLogsRaw = val
			} else if dt != jsonparser.Null {
				return fmt.Errorf("%w: scopeLogs must be an array", jsoncodec.ErrInvalidJSON)
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if len(scopeLogsRaw) == 0 {
		return nil
	}
	resMeta := extractResourceMeta(resAttrs)
	return jsoncodec.DecodeArray(scopeLogsRaw, func(elem []byte, edt jsonparser.ValueType) error {
		if edt != jsonparser.Object {
			return fmt.Errorf("%w: scopeLogs element must be an object", jsoncodec.ErrInvalidJSON)
		}
		var scope otlpScope
		var logRecordsRaw []byte
		if err := jsoncodec.DecodeObject(elem, func(k, v []byte, dt jsonparser.ValueType) error {
			switch string(k) {
			case "scope":
				if dt == jsonparser.Object {
					var err error
					scope, err = decodeJSONScope(v, scratch)
					return err
				}
			case "logRecords", "log_records":
				if dt == jsonparser.Null {
					return nil
				}
				if dt != jsonparser.Array {
					return fmt.Errorf("%w: logRecords must be an array", jsoncodec.ErrInvalidJSON)
				}
				logRecordsRaw = v
			}
			return nil
		}); err != nil {
			return err
		}
		if len(logRecordsRaw) == 0 {
			return nil
		}
		return jsoncodec.DecodeArray(logRecordsRaw, func(lrRaw []byte, ldt jsonparser.ValueType) error {
			if ldt != jsonparser.Object {
				return fmt.Errorf("%w: logRecord must be an object", jsoncodec.ErrInvalidJSON)
			}
			lr, err := decodeJSONLogRecord(lrRaw, scratch)
			if err != nil {
				return err
			}
			rec, ok := normalizeLogRecord(resMeta, resAttrs, scope, lr, seen)
			if !ok {
				*rejected++
			} else {
				*out = append(*out, rec)
			}
			return nil
		})
	})
}

func decodeJSONScope(raw []byte, scratch *[]byte) (otlpScope, error) {
	var sc otlpScope
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "name":
			sc.Name, err = jsoncodec.String(val, dt, scratch)
		case "version":
			sc.Version, err = jsoncodec.String(val, dt, scratch)
		case "attributes":
			if dt == jsonparser.Array {
				sc.Attrs, err = decodeJSONAttributes(val, sc.Attrs, scratch)
			}
		}
		return err
	})
	return sc, err
}

func decodeJSONResource(raw []byte, dst []otlpAttr, scratch *[]byte) ([]otlpAttr, error) {
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "attributes" && dt == jsonparser.Array {
			var err error
			dst, err = decodeJSONAttributes(val, dst, scratch)
			return err
		}
		return nil
	})
	return dst, err
}

func decodeJSONSpan(raw []byte, scratch *[]byte) (otlpSpan, error) {
	var sp otlpSpan
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "traceId", "trace_id":
			sp.TraceID, err = jsoncodec.String(val, dt, scratch)
		case "spanId", "span_id":
			sp.SpanID, err = jsoncodec.String(val, dt, scratch)
		case "parentSpanId", "parent_span_id":
			sp.ParentSpanID, err = jsoncodec.String(val, dt, scratch)
		case "name":
			sp.Name, err = jsoncodec.String(val, dt, scratch)
		case "startTimeUnixNano", "start_time_unix_nano":
			sp.StartNs, err = decodeJSONInt64Flexible(val, dt)
		case "endTimeUnixNano", "end_time_unix_nano":
			sp.EndNs, err = decodeJSONInt64Flexible(val, dt)
		case "attributes":
			if dt == jsonparser.Array {
				sp.Attrs, err = decodeJSONAttributes(val, sp.Attrs, scratch)
			}
		case "events":
			if dt == jsonparser.Array {
				err = jsoncodec.DecodeArray(val, func(evRaw []byte, edt jsonparser.ValueType) error {
					if edt != jsonparser.Object {
						return nil
					}
					ev, err := decodeJSONEvent(evRaw, scratch)
					if err != nil {
						return err
					}
					sp.Events = append(sp.Events, ev)
					return nil
				})
			}
		case "status":
			if dt == jsonparser.Object {
				sp.StatusCode, sp.StatusMessage, err = decodeJSONStatus(val, scratch)
			}
		}
		return err
	})
	return sp, err
}

func decodeJSONEvent(raw []byte, scratch *[]byte) (otlpEvent, error) {
	var ev otlpEvent
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "name":
			ev.Name, err = jsoncodec.String(val, dt, scratch)
		case "attributes":
			if dt == jsonparser.Array {
				ev.Attrs, err = decodeJSONAttributes(val, ev.Attrs, scratch)
			}
		}
		return err
	})
	return ev, err
}

func decodeJSONStatus(raw []byte, scratch *[]byte) (int, string, error) {
	var code int
	var msg string
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "message":
			msg, err = jsoncodec.String(val, dt, scratch)
		case "code":
			switch dt {
			case jsonparser.Number:
				var n int64
				n, err = jsoncodec.Int64(val, dt)
				code = int(n)
			case jsonparser.String:
				var s string
				s, err = jsoncodec.String(val, dt, scratch)
				switch strings.ToUpper(strings.TrimSpace(s)) {
				case "STATUS_CODE_ERROR", "ERROR", "2":
					code = 2
				case "STATUS_CODE_OK", "OK", "1":
					code = 1
				default:
					code = 0
				}
			}
		}
		return err
	})
	return code, msg, err
}

func decodeJSONLogRecord(raw []byte, scratch *[]byte) (otlpLogRecord, error) {
	var lr otlpLogRecord
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "timeUnixNano", "time_unix_nano":
			lr.TimeNs, err = decodeJSONInt64Flexible(val, dt)
		case "observedTimeUnixNano", "observed_time_unix_nano":
			lr.ObservedTimeNs, err = decodeJSONInt64Flexible(val, dt)
		case "severityNumber", "severity_number":
			if dt == jsonparser.Number {
				var n int64
				n, err = jsoncodec.Int64(val, dt)
				lr.SeverityNumber = int(n)
			}
		case "severityText", "severity_text":
			lr.SeverityText, err = jsoncodec.String(val, dt, scratch)
		case "body":
			if dt == jsonparser.Object {
				av, aerr := decodeJSONAnyValue(val, scratch, 0)
				if aerr != nil {
					return aerr
				}
				lr.BodyVal = av
				lr.Body = av.asString()
			} else if dt == jsonparser.String {
				lr.Body, err = jsoncodec.String(val, dt, scratch)
				if err == nil {
					lr.BodyVal = otlpAttr{Kind: otlpValString, StrVal: lr.Body}
				}
			}
		case "attributes":
			if dt == jsonparser.Array {
				lr.Attrs, err = decodeJSONAttributes(val, lr.Attrs, scratch)
			}
		case "traceId", "trace_id":
			lr.TraceID, err = jsoncodec.String(val, dt, scratch)
		case "spanId", "span_id":
			lr.SpanID, err = jsoncodec.String(val, dt, scratch)
		case "eventName", "event_name":
			lr.EventName, err = jsoncodec.String(val, dt, scratch)
		}
		return err
	})
	return lr, err
}

func decodeJSONAttributes(raw []byte, dst []otlpAttr, scratch *[]byte) ([]otlpAttr, error) {
	return decodeJSONAttributesDepth(raw, dst, scratch, 0)
}

func decodeJSONAttributesDepth(raw []byte, dst []otlpAttr, scratch *[]byte, depth int) ([]otlpAttr, error) {
	if depth > maxProtoDepth {
		return dst, fmt.Errorf("%w: max AnyValue depth exceeded", jsoncodec.ErrInvalidJSON)
	}
	err := jsoncodec.DecodeArray(raw, func(elem []byte, edt jsonparser.ValueType) error {
		if edt != jsonparser.Object {
			return nil
		}
		var kv otlpAttr
		if err := jsoncodec.DecodeObject(elem, func(k, v []byte, dt jsonparser.ValueType) error {
			switch string(k) {
			case "key":
				var err error
				kv.Key, err = jsoncodec.String(v, dt, scratch)
				return err
			case "value":
				if dt == jsonparser.Object {
					av, err := decodeJSONAnyValue(v, scratch, depth)
					if err != nil {
						return err
					}
					kv.Kind = av.Kind
					kv.StrVal = av.StrVal
					kv.IntVal = av.IntVal
					kv.FltVal = av.FltVal
					kv.BoolVal = av.BoolVal
					kv.StrSlice = av.StrSlice
					kv.ArrayVals = av.ArrayVals
					kv.KVVals = av.KVVals
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if kv.Key != "" {
			dst = append(dst, kv)
		}
		return nil
	})
	return dst, err
}

func decodeJSONAnyValue(raw []byte, scratch *[]byte, depth int) (otlpAttr, error) {
	if depth > maxProtoDepth {
		return otlpAttr{}, fmt.Errorf("%w: max AnyValue depth exceeded", jsoncodec.ErrInvalidJSON)
	}
	var val otlpAttr
	err := jsoncodec.DecodeObject(raw, func(k, v []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(k) {
		case "stringValue", "string_value":
			val.Kind = otlpValString
			val.StrVal, err = jsoncodec.String(v, dt, scratch)
		case "boolValue", "bool_value":
			val.Kind = otlpValBool
			val.BoolVal, err = jsoncodec.Bool(v, dt)
		case "intValue", "int_value":
			val.Kind = otlpValInt
			val.IntVal, err = decodeJSONInt64Flexible(v, dt)
		case "doubleValue", "double_value":
			val.Kind = otlpValDouble
			val.FltVal, err = jsoncodec.Float64(v, dt)
		case "bytesValue", "bytes_value":
			val.Kind = otlpValBytes
			val.StrVal, err = jsoncodec.String(v, dt, scratch)
		case "arrayValue", "array_value":
			if dt == jsonparser.Object {
				var elems []any
				var strs []string
				var arrayVals []otlpAttr
				allStrings := true
				err = jsoncodec.DecodeObject(v, func(ak, av []byte, adt jsonparser.ValueType) error {
					if string(ak) == "values" && adt == jsonparser.Array {
						return jsoncodec.DecodeArray(av, func(itemRaw []byte, idt jsonparser.ValueType) error {
							if idt != jsonparser.Object {
								return nil
							}
							item, ierr := decodeJSONAnyValue(itemRaw, scratch, depth+1)
							if ierr != nil {
								return ierr
							}
							if item.Kind == otlpValString {
								strs = append(strs, item.StrVal)
							} else {
								allStrings = false
							}
							elems = append(elems, item.asAny())
							arrayVals = append(arrayVals, item)
							return nil
						})
					}
					return nil
				})
				if err == nil {
					b, _ := jsoncodec.Marshal(elems)
					val.Kind = otlpValArray
					val.StrVal = string(b)
					val.ArrayVals = arrayVals
					if allStrings && len(strs) > 0 {
						val.StrSlice = strs
					}
				}
			}
		case "kvlistValue", "kvlist_value":
			if dt == jsonparser.Object {
				m := make(map[string]any)
				var kvVals []otlpAttr
				err = jsoncodec.DecodeObject(v, func(ak, av []byte, adt jsonparser.ValueType) error {
					if string(ak) == "values" && adt == jsonparser.Array {
						var kvs []otlpAttr
						var aerr error
						kvs, aerr = decodeJSONAttributesDepth(av, kvs, scratch, depth+1)
						if aerr != nil {
							return aerr
						}
						for _, item := range kvs {
							m[item.Key] = item.asAny()
						}
						kvVals = append(kvVals, kvs...)
					}
					return nil
				})
				if err == nil {
					b, _ := jsoncodec.Marshal(m)
					val.Kind = otlpValKVList
					val.StrVal = string(b)
					val.KVVals = kvVals
				}
			}
		}
		return err
	})
	return val, err
}

func decodeJSONInt64Flexible(val []byte, dt jsonparser.ValueType) (int64, error) {
	switch dt {
	case jsonparser.Null:
		return 0, nil
	case jsonparser.Number:
		return jsoncodec.Int64(val, dt)
	case jsonparser.String:
		s := strings.TrimSpace(string(val))
		if s == "" {
			return 0, nil
		}
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			return v, nil
		}
		u, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return 0, err
		}
		return int64(u), nil
	default:
		return 0, fmt.Errorf("traces: expected int64 or string, got %s", dt)
	}
}
