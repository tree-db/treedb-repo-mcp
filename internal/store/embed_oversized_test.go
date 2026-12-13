package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

type stubContextReporter struct {
	dims   int
	maxCtx int
}

func (s stubContextReporter) EmbedBatch(_ context.Context, texts [][]byte) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, s.dims)
		v[0] = 1.0
		out[i] = v
	}
	return out, nil
}
func (s stubContextReporter) Dimensions() int       { return s.dims }
func (s stubContextReporter) MaxContextTokens() int { return s.maxCtx }

func TestEffectiveEmbedderMaxTokens_UsesLowerReporterLimit(t *testing.T) {
	rep := stubContextReporter{dims: 4, maxCtx: 4096}
	if got := effectiveEmbedderMaxTokens(8192, rep); got != 4096 {
		t.Fatalf("effectiveEmbedderMaxTokens(8192, 4096) = %d, want 4096", got)
	}
	if got := effectiveEmbedderMaxTokens(2048, rep); got != 2048 {
		t.Fatalf("effectiveEmbedderMaxTokens(2048, 4096) = %d, want 2048", got)
	}
	if got := effectiveEmbedderMaxTokens(0, rep); got != 4096 {
		t.Fatalf("effectiveEmbedderMaxTokens(0, 4096) = %d, want 4096", got)
	}
}

func TestStoreEmbedTexts_BisectAndTruncateOversizedInput(t *testing.T) {
	const maxAllowedBytes = 900
	var (
		mu       sync.Mutex
		accepted []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		for _, in := range req.Input {
			if len(in) > maxAllowedBytes {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = fmt.Fprintf(w, `{"error":{"code":500,"message":"input (%d tokens) is too large to process. increase the physical batch size (current batch size: %d)","type":"server_error"}}`,
					len(in), maxAllowedBytes)
				return
			}
		}
		mu.Lock()
		accepted = append(accepted, req.Input...)
		mu.Unlock()
		type row struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		rows := make([]row, len(req.Input))
		for i, in := range req.Input {
			rows[i] = row{
				Index:     i,
				Embedding: []float32{float32(len(in)), 1, 0, 0},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": rows})
	}))
	defer srv.Close()

	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:         "openai_compat",
		Dimensions:       4,
		BaseURL:          srv.URL + "/v1",
		Model:            "test-embed",
		MaxContextTokens: 4096,
	}

	st, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	short1 := []byte("alpha short chunk")
	// Multi-byte UTF-8 oversized text (3 bytes per rune, 600 runes = 1800 bytes > 900).
	oversized := []byte(strings.Repeat("界", 600))
	short2 := []byte("omega short chunk")

	vecs, err := st.EmbedTexts(context.Background(), [][]byte{short1, oversized, short2})
	if err != nil {
		t.Fatalf("EmbedTexts: %v", err)
	}
	if len(vecs) != 3 {
		t.Fatalf("len(vecs) = %d, want 3", len(vecs))
	}
	for i, v := range vecs {
		if len(v) != 4 {
			t.Fatalf("vec[%d] len = %d, want 4", i, len(v))
		}
	}

	mu.Lock()
	defer mu.Unlock()
	sawShort1, sawShort2, sawTruncated := false, false, false
	for _, s := range accepted {
		if !utf8.ValidString(s) {
			t.Fatalf("server received invalid UTF-8 after truncation")
		}
		switch {
		case s == string(short1):
			sawShort1 = true
		case s == string(short2):
			sawShort2 = true
		case strings.HasPrefix(s, "界") && len(s) <= maxAllowedBytes && len(s) > 0:
			sawTruncated = true
		}
	}
	if !sawShort1 || !sawShort2 || !sawTruncated {
		t.Fatalf("expected short1 (%v), short2 (%v), and valid truncated UTF-8 (%v); accepted=%d",
			sawShort1, sawShort2, sawTruncated, len(accepted))
	}
}

func TestStoreEmbedTexts_PlaceholderFallbackWhenAlwaysOversized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"code":500,"message":"input (9999 tokens) is too large to process. increase the physical batch size (current batch size: 16)","type":"server_error"}}`))
	}))
	defer srv.Close()

	cfg, err := config.DefaultConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = filepath.Join(t.TempDir(), "data")
	cfg.DisableGitHub = true
	cfg.Embedding = config.EmbeddingConfig{
		Provider:         "openai_compat",
		Dimensions:       4,
		BaseURL:          srv.URL + "/v1",
		Model:            "test-embed",
		MaxContextTokens: 4096,
	}

	st, err := Open(cfg, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	vecs, err := st.EmbedTexts(context.Background(), [][]byte{[]byte(strings.Repeat("x", 500))})
	if err != nil {
		t.Fatalf("expected placeholder fallback without error, got: %v", err)
	}
	if len(vecs) != 1 || len(vecs[0]) != 4 || vecs[0][0] != 1.0 {
		t.Fatalf("unexpected placeholder vector: %+v", vecs)
	}
	// Mutating returned placeholder must not corrupt Store.placeholderVec.
	vecs[0][0] = 42.0
	if st.placeholderVec[0] != 1.0 {
		t.Fatalf("Store.placeholderVec was mutated via returned slice")
	}
}

func TestStoreEmbedTexts_FailsClosedOnNonOversizedErrors(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprintf("http_%d", code), func(t *testing.T) {
			var (
				mu         sync.Mutex
				batchSizes []int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req struct {
					Input []string `json:"input"`
				}
				_ = json.Unmarshal(raw, &req)
				mu.Lock()
				batchSizes = append(batchSizes, len(req.Input))
				mu.Unlock()
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"error":{"message":"backend unavailable"}}`))
			}))
			defer srv.Close()

			cfg, err := config.DefaultConfig(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cfg.DataDir = filepath.Join(t.TempDir(), "data")
			cfg.DisableGitHub = true
			cfg.Embedding = config.EmbeddingConfig{
				Provider:         "openai_compat",
				Dimensions:       4,
				BaseURL:          srv.URL + "/v1",
				Model:            "test-embed",
				MaxContextTokens: 4096,
			}

			st, err := Open(cfg, false)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = st.Close() }()

			_, err = st.EmbedTexts(context.Background(), [][]byte{[]byte("hello"), []byte("world")})
			if err == nil {
				t.Fatalf("expected HTTP %d to fail closed, got nil", code)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(batchSizes) == 0 {
				t.Fatalf("expected at least one HTTP request for HTTP %d", code)
			}
			for i, sz := range batchSizes {
				if sz != 2 {
					t.Fatalf("HTTP %d request %d had batch size %d, want 2 (must not bisect non-oversized errors)", code, i, sz)
				}
			}
		})
	}

	if isOversizedEmbedError(context.Canceled) || isOversizedEmbedError(context.DeadlineExceeded) {
		t.Fatalf("context errors must never be classified as oversized")
	}
	if isOversizedEmbedError(errors.New("localembed: HTTP 503 from /v1/embeddings: physical batch size")) {
		t.Fatalf("HTTP 503 must never be classified as oversized")
	}
}
