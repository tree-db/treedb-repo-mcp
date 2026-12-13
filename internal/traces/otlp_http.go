package traces

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tree-db/compress/gzip"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// DefaultOTLPMaxBodyBytes is the maximum decompressed OTLP HTTP request body size (16 MiB).
	DefaultOTLPMaxBodyBytes int64 = 16 << 20

	maxPooledBodyBufCap = 512 << 10
)

var (
	otlpGzipReaderPool sync.Pool
	otlpBodyBufPool    = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, 4096))
		},
	}

	emptyJSONObject = []byte("{}")
)

// OTLPOptions configures the opt-in OTLP/HTTP receiver and its bounded ingest queue.
type OTLPOptions struct {
	QueueSize     int
	BatchSize     int
	FlushInterval time.Duration
	MaxBodyBytes  int64
	DropOnFull    bool
	Logf          func(format string, args ...any)
}

func (o OTLPOptions) withDefaults() OTLPOptions {
	if o.QueueSize <= 0 {
		o.QueueSize = DefaultIngestQueueCapacity
	}
	if o.BatchSize <= 0 {
		o.BatchSize = DefaultIngestBatchSize
	}
	if o.FlushInterval <= 0 {
		o.FlushInterval = DefaultIngestFlushInterval
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = DefaultOTLPMaxBodyBytes
	}
	return o
}

// OTLPHandler serves OTLP/HTTP ingest endpoints:
//   - POST /v1/traces
//   - POST /v1/logs
//   - POST /v1/metrics (Phase-1 deterministic no-op returning 200 OK)
type OTLPHandler struct {
	store *TraceStore
	queue *IngestQueue
	opts  OTLPOptions
}

// NewOTLPHandler creates an OTLPHandler backed by store and a bounded async
// IngestQueue. If store is nil, ingest endpoints return 503 Service Unavailable.
func NewOTLPHandler(store *TraceStore, opts OTLPOptions) *OTLPHandler {
	opts = opts.withDefaults()
	h := &OTLPHandler{
		store: store,
		opts:  opts,
	}
	if store != nil {
		h.queue = NewIngestQueue(store, IngestQueueOptions{
			Capacity:      opts.QueueSize,
			BatchSize:     opts.BatchSize,
			FlushInterval: opts.FlushInterval,
			DropOnFull:    opts.DropOnFull,
			Logf:          opts.Logf,
		})
	}
	return h
}

// QueueStats returns a point-in-time snapshot of the underlying IngestQueue counters.
func (h *OTLPHandler) QueueStats() IngestQueueStats {
	if h == nil || h.queue == nil {
		return IngestQueueStats{}
	}
	return h.queue.Stats()
}

// Shutdown stops accepting new OTLP writes and flushes buffered spans to TraceStore.
func (h *OTLPHandler) Shutdown(ctx context.Context) error {
	if h == nil || h.queue == nil {
		return nil
	}
	return h.queue.Shutdown(ctx)
}

// ServeHTTP dispatches /v1/traces, /v1/logs, and /v1/metrics requests.
func (h *OTLPHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/traces":
		h.handleIngest(w, r, true)
	case "/v1/logs":
		h.handleIngest(w, r, false)
	case "/v1/metrics":
		h.handleMetrics(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (h *OTLPHandler) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOTLPError(w, http.StatusMethodNotAllowed, "method not allowed; use POST")
		return
	}
	isProto, ok := parseOTLPContentType(r.Header.Get("Content-Type"))
	if !ok {
		writeOTLPError(w, http.StatusUnsupportedMediaType, "unsupported Content-Type; want application/json or application/x-protobuf")
		return
	}
	buf, status, errMsg := h.readDecompressedBody(r)
	if buf != nil {
		defer putPooledBodyBuf(buf)
	}
	if status != 0 {
		writeOTLPError(w, status, errMsg)
		return
	}
	if isProto {
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(emptyJSONObject)
}

func (h *OTLPHandler) handleIngest(w http.ResponseWriter, r *http.Request, isTraces bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOTLPError(w, http.StatusMethodNotAllowed, "method not allowed; use POST")
		return
	}
	isProto, ok := parseOTLPContentType(r.Header.Get("Content-Type"))
	if !ok {
		writeOTLPError(w, http.StatusUnsupportedMediaType, "unsupported Content-Type; want application/json or application/x-protobuf")
		return
	}
	if h == nil || h.store == nil || h.queue == nil || h.queue.IsClosed() {
		writeOTLPError(w, http.StatusServiceUnavailable, "trace ingest unavailable")
		return
	}

	buf, status, errMsg := h.readDecompressedBody(r)
	if buf != nil {
		defer putPooledBodyBuf(buf)
	}
	if status != 0 {
		writeOTLPError(w, status, errMsg)
		return
	}

	raw := buf.Bytes()
	var spans []SpanRecord
	var rejected int
	var err error
	if isTraces {
		if isProto {
			spans, rejected, err = DecodeOTLPTracesProto(raw)
		} else {
			spans, rejected, err = DecodeOTLPTracesJSON(raw)
		}
	} else {
		if isProto {
			spans, rejected, err = DecodeOTLPLogsProto(raw)
		} else {
			spans, rejected, err = DecodeOTLPLogsJSON(raw)
		}
	}
	if err != nil {
		writeOTLPError(w, http.StatusBadRequest, fmt.Sprintf("malformed OTLP payload: %v", err))
		return
	}

	if len(spans) > 0 {
		if _, _, err := h.queue.Enqueue(spans); err != nil {
			if errors.Is(err, ErrQueueClosed) {
				writeOTLPError(w, http.StatusServiceUnavailable, "trace ingest shutting down")
				return
			}
			if errors.Is(err, ErrQueueFull) {
				w.Header().Set("Retry-After", "1")
				writeOTLPError(w, http.StatusTooManyRequests, "trace ingest queue saturated")
				return
			}
			writeOTLPError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	writeOTLPSuccess(w, isProto, isTraces, rejected)
}

func (h *OTLPHandler) readDecompressedBody(r *http.Request) (*bytes.Buffer, int, string) {
	if r.Body == nil {
		return nil, http.StatusBadRequest, "empty request body"
	}
	defer r.Body.Close()

	var reader io.Reader = r.Body
	enc := strings.TrimSpace(strings.ToLower(r.Header.Get("Content-Encoding")))
	switch enc {
	case "", "identity":
	case "gzip":
		gr, err := getPooledGzipReader(r.Body)
		if err != nil {
			return nil, http.StatusBadRequest, fmt.Sprintf("corrupt gzip stream: %v", err)
		}
		defer putPooledGzipReader(gr)
		reader = gr
	default:
		return nil, http.StatusUnsupportedMediaType, fmt.Sprintf("unsupported Content-Encoding %q", enc)
	}

	maxBytes := h.opts.MaxBodyBytes
	if maxBytes <= 0 {
		maxBytes = DefaultOTLPMaxBodyBytes
	}

	buf := getPooledBodyBuf()
	// Enforce maxBytes on the decompressed stream via io.LimitReader(reader, maxBytes+1).
	limited := io.LimitReader(reader, maxBytes+1)
	if _, err := buf.ReadFrom(limited); err != nil {
		putPooledBodyBuf(buf)
		return nil, http.StatusBadRequest, fmt.Sprintf("read/decompress body: %v", err)
	}
	if int64(buf.Len()) > maxBytes {
		putPooledBodyBuf(buf)
		return nil, http.StatusRequestEntityTooLarge, fmt.Sprintf("decompressed body exceeds %d bytes", maxBytes)
	}
	return buf, 0, ""
}

func parseOTLPContentType(raw string) (isProto bool, ok bool) {
	ct := strings.TrimSpace(raw)
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	switch strings.ToLower(ct) {
	case "application/json":
		return false, true
	case "application/x-protobuf":
		return true, true
	default:
		return false, false
	}
}

func writeOTLPSuccess(w http.ResponseWriter, isProto, isTraces bool, rejected int) {
	if isProto {
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
		if rejected > 0 {
			msg := "skipped invalid records"
			if isTraces {
				msg = "skipped spans missing trace_id or span_id"
			} else {
				msg = "skipped log records missing trace/session identity"
			}
			_, _ = w.Write(encodePBPartialSuccessResponse(int64(rejected), msg))
		}
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if rejected <= 0 {
		_, _ = w.Write(emptyJSONObject)
		return
	}
	if isTraces {
		b, _ := jsoncodec.Marshal(struct {
			PartialSuccess struct {
				RejectedSpans int    `json:"rejectedSpans"`
				ErrorMessage  string `json:"errorMessage"`
			} `json:"partialSuccess"`
		}{
			PartialSuccess: struct {
				RejectedSpans int    `json:"rejectedSpans"`
				ErrorMessage  string `json:"errorMessage"`
			}{
				RejectedSpans: rejected,
				ErrorMessage:  "skipped spans missing trace_id or span_id",
			},
		})
		_, _ = w.Write(b)
		return
	}
	b, _ := jsoncodec.Marshal(struct {
		PartialSuccess struct {
			RejectedLogRecords int    `json:"rejectedLogRecords"`
			ErrorMessage       string `json:"errorMessage"`
		} `json:"partialSuccess"`
	}{
		PartialSuccess: struct {
			RejectedLogRecords int    `json:"rejectedLogRecords"`
			ErrorMessage       string `json:"errorMessage"`
		}{
			RejectedLogRecords: rejected,
			ErrorMessage:       "skipped log records missing trace/session identity",
		},
	})
	_, _ = w.Write(b)
}

func writeOTLPError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b, _ := jsoncodec.Marshal(struct {
		Error string `json:"error"`
	}{Error: msg})
	_, _ = w.Write(b)
}

func getPooledGzipReader(r io.Reader) (*gzip.Reader, error) {
	if v := otlpGzipReaderPool.Get(); v != nil {
		gr := v.(*gzip.Reader)
		if err := gr.Reset(r); err != nil {
			otlpGzipReaderPool.Put(gr)
			return nil, err
		}
		return gr, nil
	}
	return gzip.NewReader(r)
}

func putPooledGzipReader(gr *gzip.Reader) {
	if gr == nil {
		return
	}
	_ = gr.Close()
	otlpGzipReaderPool.Put(gr)
}

func getPooledBodyBuf() *bytes.Buffer {
	buf := otlpBodyBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

func putPooledBodyBuf(buf *bytes.Buffer) {
	if buf == nil {
		return
	}
	if buf.Cap() > maxPooledBodyBufCap {
		return
	}
	buf.Reset()
	otlpBodyBufPool.Put(buf)
}
