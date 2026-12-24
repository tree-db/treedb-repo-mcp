package traces

import (
	"context"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/buger/jsonparser"
	treedb "treedb.dev"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// ColSpans is the TreeDB collection name for denormalized LLM/agent spans.
	ColSpans = "spans"

	// SpanTextIndexName is the native TreeDB text_v2 BM25 index name for opt-in
	// full-text search across input_text, output_text, and error_message.
	SpanTextIndexName = "spans_text"

	// DefaultMaxPayloadBytes is the default per-field payload cap (256 KiB).
	DefaultMaxPayloadBytes = 256 << 10

	// DefaultRawPayloadTTL is the default Tier-1 retention for heavy payload fields (14 days).
	DefaultRawPayloadTTL = 14 * 24 * time.Hour

	// DefaultMetadataTTL is the default Tier-2 retention for span metadata records (90 days).
	DefaultMetadataTTL = 90 * 24 * time.Hour

	// DefaultBM25AutoFlushBytes is the default unflushed span-JSON byte threshold
	// at which TraceStore flushes & checkpoints when EnableBM25 is active, keeping
	// peak RSS bounded during large bulk ingests.
	DefaultBM25AutoFlushBytes = 8 << 20

	// DefaultAutoFlushBytes is the default unflushed span-JSON byte threshold
	// when EnableBM25 is disabled.
	DefaultAutoFlushBytes = 32 << 20
)

// ErrInvalidSpan is returned when a span fails validation (e.g., missing trace_id or span_id).
var ErrInvalidSpan = errors.New("traces: invalid span")

// PayloadCipher optionally encrypts heavy payload fields before persistence and
// decrypts them on read. When nil on TraceStoreOptions, TraceStore uses the
// zero-overhead plaintext fast path.
type PayloadCipher interface {
	Encrypt(ctx context.Context, aad, plaintext []byte) ([]byte, error)
	Decrypt(ctx context.Context, aad, ciphertext []byte) ([]byte, error)
}

const (
	// DefaultLeafPageReadCacheEntries, DefaultGroupedFrameCacheEntries, and
	// DefaultGroupedFrameCacheMaxBytes bound traces-db native TreeDB caches
	// (~32 MiB leaf + 16 MiB grouped-frame = ~48 MiB ceiling) instead of
	// inheriting OptionsForSemantic's 65536 / 8192 / 128 MiB (~393 MiB) defaults.
	DefaultLeafPageReadCacheEntries  = 8192
	DefaultGroupedFrameCacheEntries  = 1024
	DefaultGroupedFrameCacheMaxBytes = int64(16 << 20)
)

// SessionRepoCandidate is one registered agent's project for a session,
// ordered newest-first per session by SessionRepoBatchLookup.
type SessionRepoCandidate struct {
	AgentID string
	Repo    string
}

// SessionRepoBatchLookup resolves registered project candidates for a batch of
// session IDs in a single call. The returned map is keyed by lowercase trimmed
// session ID, with each slice ordered newest-first.
type SessionRepoBatchLookup func(sessionIDs []string) map[string][]SessionRepoCandidate

// TraceStoreOptions configures TraceStore payload limits, TTL retention tiers,
// optional payload encryption, columnar sidecars, and opt-in BM25 text indexing.
type TraceStoreOptions struct {
	MaxPayloadBytes           int                      // default 256 KiB
	RawPayloadTTL             time.Duration            // default 14d
	MetadataTTL               time.Duration            // default 90d
	PayloadCipher             PayloadCipher            // default nil (plaintext fast path)
	PayloadEncAlg             string                   // algorithm label recorded when PayloadCipher != nil (default "aead")
	PayloadKeyID              string                   // key identifier recorded when PayloadCipher != nil
	EncryptionKeyRing         treedb.EncryptionKeyRing // optional Tier-3 compress-then-encrypt AEAD frame cipher keyring
	EnableEngineRLS           bool                     // enable native TreeDB engine-level Row-Level Security on spans (tenant_id)
	DisableColumnar           bool                     // opt-out of typed_column_part columnar sidecars (default false = enabled)
	EnableBM25                bool                     // opt-in TreeDB text_v2 BM25 index on input_text, output_text, error_message (ignored when PayloadCipher != nil)
	AutoFlushBytes            int64                    // unflushed span JSON bytes before auto-flush+checkpoint (0 = default 8 MiB w/ BM25 or 32 MiB; < 0 disables)
	LeafPageReadCacheEntries  int                      // 0 = DefaultLeafPageReadCacheEntries (8192); <0 disables; >0 sets exact entry count
	GroupedFrameCacheEntries  int                      // 0 = DefaultGroupedFrameCacheEntries (1024); <0 disables; >0 sets exact entry count
	GroupedFrameCacheMaxBytes int64                    // 0 = DefaultGroupedFrameCacheMaxBytes (16 MiB); <0 disables; >0 sets exact byte budget
	LookupSessionRepos        SessionRepoBatchLookup   // optional read-only batch lookup for deriving empty SpanRecord.Repo from registered sessions
	NotifyError               func(error)              // optional callback invoked on asynchronous TreeDB background errors
}

func (o TraceStoreOptions) withDefaults() TraceStoreOptions {
	if o.MaxPayloadBytes <= 0 {
		o.MaxPayloadBytes = DefaultMaxPayloadBytes
	}
	if o.RawPayloadTTL <= 0 {
		o.RawPayloadTTL = DefaultRawPayloadTTL
	}
	if o.MetadataTTL <= 0 {
		o.MetadataTTL = DefaultMetadataTTL
	}
	if o.AutoFlushBytes == 0 {
		if o.EnableBM25 && o.PayloadCipher == nil {
			o.AutoFlushBytes = DefaultBM25AutoFlushBytes
		} else {
			o.AutoFlushBytes = DefaultAutoFlushBytes
		}
	}
	if o.PayloadCipher != nil && o.PayloadEncAlg == "" {
		if meta, ok := o.PayloadCipher.(envelopeCipherMetadata); ok && meta.Algorithm() != "" {
			o.PayloadEncAlg = meta.Algorithm()
		} else {
			o.PayloadEncAlg = "aead"
		}
	}
	return o
}

// SpanRecord is the denormalized LLM/agent observability span stored in the
// dedicated traces-db `spans` collection.
type SpanRecord struct {
	// Indexed scalar/metadata fields
	TraceID           string  `json:"trace_id"`
	SpanID            string  `json:"span_id"`
	ParentSpanID      string  `json:"parent_span_id,omitempty"`
	SessionID         string  `json:"session_id,omitempty"`
	AgentID           string  `json:"agent_id,omitempty"`
	Client            string  `json:"client,omitempty"`
	Host              string  `json:"host,omitempty"`
	Repo              string  `json:"repo,omitempty"`
	RepoDerived       bool    `json:"repo_derived,omitempty"`
	OpName            string  `json:"op_name,omitempty"`
	Provider          string  `json:"provider,omitempty"`
	Model             string  `json:"model,omitempty"`
	ToolName          string  `json:"tool_name,omitempty"`
	Status            string  `json:"status,omitempty"`
	ErrorType         string  `json:"error_type,omitempty"`
	StartNs           int64   `json:"start_ns"`
	StartNsDesc       int64   `json:"start_ns_desc,omitempty"`
	DurationMs        int64   `json:"duration_ms,omitempty"`
	InputTokens       int64   `json:"input_tokens,omitempty"`
	OutputTokens      int64   `json:"output_tokens,omitempty"`
	ReasoningTokens   int64   `json:"reasoning_tokens,omitempty"`
	CacheReadTokens   int64   `json:"cache_read_tokens,omitempty"`
	CacheCreateTokens int64   `json:"cache_create_tokens,omitempty"`
	CostUSD           float64 `json:"cost_usd,omitempty"`
	CostSource        string  `json:"cost_source,omitempty"` // reported or estimated; empty on older spans
	PayloadTruncated  bool    `json:"payload_truncated,omitempty"`
	PayloadStripped   bool    `json:"payload_stripped,omitempty"`
	// ErrorGroup is the fingerprint of the error group. Prune sets it when it
	// clears a plain error message, so that the span stays in its group.
	ErrorGroup string `json:"error_group,omitempty"`

	// Stage 0 RLS-ready metadata fields (optional, omitempty, zero overhead when empty)
	TenantID    string   `json:"tenant_id,omitempty"`
	ProjectID   string   `json:"project_id,omitempty"`
	OwnerID     string   `json:"owner_id,omitempty"`
	ACLGroups   []string `json:"acl_groups,omitempty"`
	Sensitivity string   `json:"sensitivity,omitempty"`

	// Forward-compatible encryption seam metadata (optional, omitempty)
	PayloadEncAlg string `json:"payload_enc_alg,omitempty"`
	PayloadKeyID  string `json:"payload_key_id,omitempty"`

	// Value-log-backed heavy payload fields
	InputText      string `json:"input_text,omitempty"`
	OutputText     string `json:"output_text,omitempty"`
	ToolArgsJSON   string `json:"tool_args_json,omitempty"`
	ToolResultText string `json:"tool_result_text,omitempty"`
	ErrorMessage   string `json:"error_message,omitempty"`
	AttributesJSON string `json:"attributes_json,omitempty"`
}

// WriteResult summarizes a TraceStore.WriteSpans batch execution.
type WriteResult struct {
	Accepted   int
	Duplicates int
	Rejected   int
	Redacted   int
	FirstErr   error
}

// PruneResult summarizes a TraceStore.Prune two-tier TTL maintenance pass.
type PruneResult struct {
	StrippedPayloads int
	DeletedSpans     int
	ReclaimedBytes   int64
	Incomplete       bool
}

// CompactStats summarizes a TraceStore.CompactIfNeeded execution.
type CompactStats struct {
	Compacted           bool                         `json:"compacted"`
	Deferred            bool                         `json:"deferred,omitempty"`
	LeafPackUnsupported bool                         `json:"leaf_pack_unsupported,omitempty"`
	BeforeBytes         int64                        `json:"before_bytes"`
	AfterBytes          int64                        `json:"after_bytes"`
	ReclaimedBytes      int64                        `json:"reclaimed_bytes"`
	BeforeDebt          backenddb.CompactStorageDebt `json:"before_debt"`
	RemainingDebt       backenddb.CompactStorageDebt `json:"remaining_debt"`
	DurationMs          int64                        `json:"duration_ms"`
}

func startNsDesc(startNs int64) int64 {
	if startNs <= 0 {
		return math.MaxInt64
	}
	return math.MaxInt64 - startNs
}

// SpanKey builds the unambiguous length-prefixed primary key for a span in the
// `spans` collection (`<len(traceID)>:<traceID>:<spanID>`).
func SpanKey(traceID, spanID string) []byte {
	return appendSpanKey(make([]byte, 0, len(traceID)+len(spanID)+12), traceID, spanID)
}

func appendSpanKey(dst []byte, traceID, spanID string) []byte {
	dst = strconv.AppendInt(dst, int64(len(traceID)), 10)
	dst = append(dst, ':')
	dst = append(dst, traceID...)
	dst = append(dst, ':')
	dst = append(dst, spanID...)
	return dst
}

// storedSpanRecord is the internal persistence projection of SpanRecord used by
// WriteSpans/Prune/backfill. It always emits the 18 typed_column_part rollup
// fields (without omitempty) so every persisted template-v1 document shares a
// uniform template and all 18 typed_column_part columns use gomap's zero-copy
// non-nullable fast path with full dictionary/int64 zone-map pruning, while
// public SpanRecord retains omitempty tags for compact HTTP/MCP responses.
type storedSpanRecord struct {
	TraceID           string   `json:"trace_id"`
	SpanID            string   `json:"span_id"`
	ParentSpanID      string   `json:"parent_span_id,omitempty"`
	SessionID         string   `json:"session_id"`
	AgentID           string   `json:"agent_id"`
	Client            string   `json:"client"`
	Host              string   `json:"host,omitempty"`
	Repo              string   `json:"repo"`
	RepoDerived       bool     `json:"repo_derived,omitempty"`
	OpName            string   `json:"op_name,omitempty"`
	Provider          string   `json:"provider,omitempty"`
	Model             string   `json:"model"`
	ToolName          string   `json:"tool_name,omitempty"`
	Status            string   `json:"status"`
	ErrorType         string   `json:"error_type"`
	StartNs           int64    `json:"start_ns"`
	StartNsDesc       int64    `json:"start_ns_desc,omitempty"`
	DurationMs        int64    `json:"duration_ms"`
	InputTokens       int64    `json:"input_tokens"`
	OutputTokens      int64    `json:"output_tokens"`
	ReasoningTokens   int64    `json:"reasoning_tokens"`
	CacheReadTokens   int64    `json:"cache_read_tokens"`
	CacheCreateTokens int64    `json:"cache_create_tokens"`
	CostUSD           float64  `json:"cost_usd"`
	CostSource        string   `json:"cost_source,omitempty"`
	PayloadTruncated  bool     `json:"payload_truncated,omitempty"`
	PayloadStripped   bool     `json:"payload_stripped,omitempty"`
	ErrorGroup        string   `json:"error_group,omitempty"`
	TenantID          string   `json:"tenant_id"`
	ProjectID         string   `json:"project_id,omitempty"`
	OwnerID           string   `json:"owner_id,omitempty"`
	ACLGroups         []string `json:"acl_groups,omitempty"`
	Sensitivity       string   `json:"sensitivity,omitempty"`
	PayloadEncAlg     string   `json:"payload_enc_alg,omitempty"`
	PayloadKeyID      string   `json:"payload_key_id,omitempty"`
	InputText         string   `json:"input_text,omitempty"`
	OutputText        string   `json:"output_text,omitempty"`
	ToolArgsJSON      string   `json:"tool_args_json,omitempty"`
	ToolResultText    string   `json:"tool_result_text,omitempty"`
	ErrorMessage      string   `json:"error_message,omitempty"`
	AttributesJSON    string   `json:"attributes_json,omitempty"`
}

func marshalSpanForStorage(sp *SpanRecord) ([]byte, error) {
	stored := storedSpanRecord(*sp)
	return jsoncodec.Marshal(&stored)
}

// DecodeSpanRecord decodes a JSON-encoded SpanRecord using buger/jsonparser.
func DecodeSpanRecord(raw []byte) (SpanRecord, error) {
	var rec SpanRecord
	var scratch []byte
	err := decodeSpanRecordWithScratch(raw, &rec, &scratch)
	return rec, err
}

func decodeSpanRecordWithScratch(raw []byte, rec *SpanRecord, scratch *[]byte) error {
	*rec = SpanRecord{}
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "trace_id":
			rec.TraceID, err = jsoncodec.String(val, dt, scratch)
		case "span_id":
			rec.SpanID, err = jsoncodec.String(val, dt, scratch)
		case "parent_span_id":
			rec.ParentSpanID, err = jsoncodec.String(val, dt, scratch)
		case "session_id":
			rec.SessionID, err = jsoncodec.String(val, dt, scratch)
		case "agent_id":
			rec.AgentID, err = jsoncodec.String(val, dt, scratch)
		case "client":
			rec.Client, err = jsoncodec.String(val, dt, scratch)
		case "host":
			rec.Host, err = jsoncodec.String(val, dt, scratch)
		case "repo":
			rec.Repo, err = jsoncodec.String(val, dt, scratch)
		case "repo_derived":
			rec.RepoDerived, err = jsoncodec.Bool(val, dt)
		case "op_name":
			rec.OpName, err = jsoncodec.String(val, dt, scratch)
		case "provider":
			rec.Provider, err = jsoncodec.String(val, dt, scratch)
		case "model":
			rec.Model, err = jsoncodec.String(val, dt, scratch)
		case "tool_name":
			rec.ToolName, err = jsoncodec.String(val, dt, scratch)
		case "status":
			rec.Status, err = jsoncodec.String(val, dt, scratch)
		case "error_type":
			rec.ErrorType, err = jsoncodec.String(val, dt, scratch)
		case "start_ns":
			rec.StartNs, err = jsoncodec.Int64(val, dt)
		case "start_ns_desc":
			rec.StartNsDesc, err = jsoncodec.Int64(val, dt)
		case "duration_ms":
			rec.DurationMs, err = jsoncodec.Int64(val, dt)
		case "input_tokens":
			rec.InputTokens, err = jsoncodec.Int64(val, dt)
		case "output_tokens":
			rec.OutputTokens, err = jsoncodec.Int64(val, dt)
		case "reasoning_tokens":
			rec.ReasoningTokens, err = jsoncodec.Int64(val, dt)
		case "cache_read_tokens":
			rec.CacheReadTokens, err = jsoncodec.Int64(val, dt)
		case "cache_create_tokens":
			rec.CacheCreateTokens, err = jsoncodec.Int64(val, dt)
		case "cost_usd":
			rec.CostUSD, err = jsoncodec.Float64(val, dt)
		case "cost_source":
			rec.CostSource, err = jsoncodec.String(val, dt, scratch)
		case "payload_truncated":
			rec.PayloadTruncated, err = jsoncodec.Bool(val, dt)
		case "payload_stripped":
			rec.PayloadStripped, err = jsoncodec.Bool(val, dt)
		case "error_group":
			rec.ErrorGroup, err = jsoncodec.String(val, dt, scratch)
		case "tenant_id":
			rec.TenantID, err = jsoncodec.String(val, dt, scratch)
		case "project_id":
			rec.ProjectID, err = jsoncodec.String(val, dt, scratch)
		case "owner_id":
			rec.OwnerID, err = jsoncodec.String(val, dt, scratch)
		case "acl_groups":
			rec.ACLGroups, err = jsoncodec.StringSlice(val, dt, scratch)
		case "sensitivity":
			rec.Sensitivity, err = jsoncodec.String(val, dt, scratch)
		case "payload_enc_alg":
			rec.PayloadEncAlg, err = jsoncodec.String(val, dt, scratch)
		case "payload_key_id":
			rec.PayloadKeyID, err = jsoncodec.String(val, dt, scratch)
		case "input_text":
			rec.InputText, err = jsoncodec.String(val, dt, scratch)
		case "output_text":
			rec.OutputText, err = jsoncodec.String(val, dt, scratch)
		case "tool_args_json":
			rec.ToolArgsJSON, err = jsoncodec.String(val, dt, scratch)
		case "tool_result_text":
			rec.ToolResultText, err = jsoncodec.String(val, dt, scratch)
		case "error_message":
			rec.ErrorMessage, err = jsoncodec.String(val, dt, scratch)
		case "attributes_json":
			rec.AttributesJSON, err = jsoncodec.String(val, dt, scratch)
		}
		return err
	})
	renameOldPrompt(rec)
	return err
}

// renameOldPrompt gives a prompt event that an older version stored as log_event
// the name it gets now. It needs readable attributes.
func renameOldPrompt(rec *SpanRecord) {
	if rec.OpName == "log_event" && isPromptEvent(rec.AttributesJSON) {
		rec.OpName = "user_input"
	}
}
