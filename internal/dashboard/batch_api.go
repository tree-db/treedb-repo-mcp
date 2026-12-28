package dashboard

import (
	"bytes"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	maxBatchRequestBodyBytes = 64 << 10 // 64 KiB
	maxBatchRequests         = 20
)

// batchAllowedPaths enumerates the exact read-only GET dashboard /api/* routes
// permitted inside POST /api/batch. Streaming/long-poll endpoints, mutating
// routes, and /api/batch itself (recursion) are intentionally excluded.
var batchAllowedPaths = map[string]struct{}{
	"/api/dashboard":         {},
	"/api/overview":          {},
	"/api/agents":            {},
	"/api/compute":           {},
	"/api/leases":            {},
	"/api/messages":          {},
	"/api/turns":             {},
	"/api/activity-log":      {},
	"/api/activity":          {},
	"/api/events":            {},
	"/api/sessions":          {},
	"/api/sessions/calls":    {},
	"/api/memories":          {},
	"/api/runs":              {},
	"/api/s3":                {},
	"/api/schema-health":     {},
	"/api/traces":            {},
	"/api/traces/find":       {},
	"/api/traces/rollups":    {},
	"/api/traces/timeseries": {},
}

type batchSubRequest struct {
	ID   string
	Path string
}

type batchSubResult struct {
	Status    int                  `json:"status"`
	ElapsedMS float64              `json:"elapsed_ms"`
	Body      jsoncodec.RawMessage `json:"body"`
}

type batchResponse struct {
	ElapsedMS float64                   `json:"elapsed_ms"`
	Count     int                       `json:"count"`
	Results   map[string]batchSubResult `json:"results"`
}

type batchResponseRecorder struct {
	header      http.Header
	buf         bytes.Buffer
	statusCode  int
	wroteHeader bool
}

func newBatchResponseRecorder() *batchResponseRecorder {
	return &batchResponseRecorder{
		header:     make(http.Header),
		statusCode: http.StatusOK,
	}
}

func (r *batchResponseRecorder) Header() http.Header {
	return r.header
}

func (r *batchResponseRecorder) WriteHeader(code int) {
	if r.wroteHeader {
		return
	}
	r.wroteHeader = true
	r.statusCode = code
}

func (r *batchResponseRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	return r.buf.Write(p)
}

func decodeBatchRequests(raw []byte) ([]batchSubRequest, error) {
	var reqs []batchSubRequest
	var sawRequests bool
	var scratch []byte

	err := jsoncodec.DecodeObjectStrict(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "requests":
			if dt != jsonparser.Array {
				return fmt.Errorf("requests must be a JSON array")
			}
			sawRequests = true
			return jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType != jsonparser.Object {
					return fmt.Errorf("each batch request must be a JSON object")
				}
				var item batchSubRequest
				if err := jsoncodec.DecodeObjectStrict(elem, func(k, v []byte, vt jsonparser.ValueType) error {
					var fErr error
					switch string(k) {
					case "id":
						if vt != jsonparser.String {
							return fmt.Errorf("request id must be a string")
						}
						item.ID, fErr = jsoncodec.String(v, vt, &scratch)
					case "path":
						if vt != jsonparser.String {
							return fmt.Errorf("request path must be a string")
						}
						item.Path, fErr = jsoncodec.String(v, vt, &scratch)
					default:
						return fmt.Errorf("unknown request field %q", string(k))
					}
					return fErr
				}); err != nil {
					return err
				}
				reqs = append(reqs, item)
				return nil
			})
		default:
			return fmt.Errorf("unknown field %q", string(key))
		}
	})
	if err != nil {
		return nil, err
	}
	if !sawRequests {
		return nil, fmt.Errorf("missing required field \"requests\"")
	}
	return reqs, nil
}

func validateBatchRequests(reqs []batchSubRequest) error {
	if len(reqs) == 0 {
		return fmt.Errorf("requests must contain at least 1 entry")
	}
	if len(reqs) > maxBatchRequests {
		return fmt.Errorf("requests exceeds maximum of %d entries", maxBatchRequests)
	}
	seenIDs := make(map[string]struct{}, len(reqs))
	for i, req := range reqs {
		if strings.TrimSpace(req.ID) == "" {
			return fmt.Errorf("request[%d]: id is required", i)
		}
		if _, dup := seenIDs[req.ID]; dup {
			return fmt.Errorf("request[%d]: duplicate id %q", i, req.ID)
		}
		seenIDs[req.ID] = struct{}{}

		if err := validateBatchSubPath(req.Path); err != nil {
			return fmt.Errorf("request[%d] (%q): %w", i, req.ID, err)
		}
	}
	return nil
}

func validateBatchSubPath(rawPath string) error {
	if rawPath == "" {
		return fmt.Errorf("path is required")
	}
	if !strings.HasPrefix(rawPath, "/api/") || strings.HasPrefix(rawPath, "//") {
		return fmt.Errorf("path %q must start with /api/", rawPath)
	}
	if strings.Contains(rawPath, "#") {
		return fmt.Errorf("path %q must not contain a fragment", rawPath)
	}
	if strings.Contains(rawPath, "..") {
		return fmt.Errorf("path %q must not contain path traversal", rawPath)
	}
	u, err := url.Parse(rawPath)
	if err != nil {
		return fmt.Errorf("invalid path %q: %w", rawPath, err)
	}
	if u.Scheme != "" || u.Host != "" || u.Opaque != "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("path %q must be a relative path without scheme, host, or fragment", rawPath)
	}
	if strings.Contains(u.Path, "..") {
		return fmt.Errorf("path %q must not contain path traversal", rawPath)
	}
	if u.Path == "/api/batch" {
		return fmt.Errorf("recursive /api/batch calls are not allowed")
	}
	if _, ok := batchAllowedPaths[u.Path]; !ok {
		return fmt.Errorf("path %q is not in the read-only batch allowlist", u.Path)
	}
	if u.Path == "/api/schema-health" {
		for _, v := range u.Query()["refresh"] {
			trimmed := strings.TrimSpace(v)
			if strings.EqualFold(trimmed, "1") || strings.EqualFold(trimmed, "true") {
				return fmt.Errorf("/api/schema-health refresh=1/true is not allowed in batch requests")
			}
		}
	}
	return nil
}

func copySubRequestHeaders(dst, src http.Header) {
	for k, vals := range src {
		switch http.CanonicalHeaderKey(k) {
		case "Accept-Encoding", "Content-Length", "Content-Type", "Transfer-Encoding", "Connection", "Upgrade":
			continue
		}
		cp := make([]string, len(vals))
		copy(cp, vals)
		dst[k] = cp
	}
}

func roundElapsedMS(d time.Duration) float64 {
	return math.Round(float64(d.Microseconds())/100.0) / 10.0
}

func encodeSubResponseBody(raw []byte) jsoncodec.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && jsoncodec.Valid(trimmed) {
		out := make([]byte, len(trimmed))
		copy(out, trimmed)
		return jsoncodec.RawMessage(out)
	}
	encoded, err := jsoncodec.Marshal(string(trimmed))
	if err != nil {
		return jsoncodec.RawMessage(`""`)
	}
	return jsoncodec.RawMessage(encoded)
}

func (h *Handler) handleBatch(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBatchRequestBodyBytes)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body: " + err.Error()})
		return
	}

	reqs, err := decodeBatchRequests(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return
	}
	if err := validateBatchRequests(reqs); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	start := time.Now()
	subResults := make([]batchSubResult, len(reqs))

	var wg sync.WaitGroup
	wg.Add(len(reqs))
	for i, req := range reqs {
		i, req := i, req
		go func() {
			defer wg.Done()
			subReq, reqErr := http.NewRequestWithContext(withBatchSubRequest(r.Context()), http.MethodGet, req.Path, nil)
			if reqErr != nil {
				subResults[i] = batchSubResult{
					Status:    http.StatusBadRequest,
					ElapsedMS: roundElapsedMS(time.Since(start)),
					Body:      encodeSubResponseBody([]byte(reqErr.Error())),
				}
				return
			}
			copySubRequestHeaders(subReq.Header, r.Header)
			subReq.Host = r.Host
			subReq.RemoteAddr = r.RemoteAddr
			subReq.TLS = r.TLS

			rec := newBatchResponseRecorder()
			subStart := time.Now()
			h.serveHTTPRoute(rec, subReq)
			subElapsed := time.Since(subStart)
			h.logSlowHTTP(http.MethodGet, subReq.URL.Path, rec.statusCode, subElapsed, true)

			subResults[i] = batchSubResult{
				Status:    rec.statusCode,
				ElapsedMS: roundElapsedMS(subElapsed),
				Body:      encodeSubResponseBody(rec.buf.Bytes()),
			}
		}()
	}
	wg.Wait()

	resultsMap := make(map[string]batchSubResult, len(reqs))
	for i, req := range reqs {
		resultsMap[req.ID] = subResults[i]
	}

	writeJSON(w, http.StatusOK, batchResponse{
		ElapsedMS: roundElapsedMS(time.Since(start)),
		Count:     len(reqs),
		Results:   resultsMap,
	})
}
