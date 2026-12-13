package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
)

const (
	cliProxyDialTimeout    = 150 * time.Millisecond
	cliProxyRequestTimeout = 60 * time.Second
	maxCLIRequestBodyBytes = 4 << 20
)

// ErrDaemonUnavailable is returned (wrapped) by QueryOverUnix and GraphOverUnix
// ONLY when the daemon Unix domain socket cannot be dialed/connected (e.g.,
// ENOENT or ECONNREFUSED). HTTP 4xx/5xx query errors from a live daemon MUST
// NOT wrap ErrDaemonUnavailable so one-shot CLI callers propagate them instead
// of silently falling back to a cold read-only store open.
var ErrDaemonUnavailable = errors.New("daemon unavailable")

// CLIQueryRequest is the JSON payload accepted by POST /cli/query on the
// single-repo daemon HTTP/Unix mux.
type CLIQueryRequest struct {
	Target          string `json:"target,omitempty"`
	Query           string `json:"query"`
	Ref             string `json:"ref,omitempty"`
	Mode            string `json:"mode,omitempty"`
	VectorMode      string `json:"vector_mode,omitempty"`
	Operator        string `json:"operator,omitempty"`
	QueryMode       string `json:"query_mode,omitempty"`
	Fuzzy           string `json:"fuzzy,omitempty"`
	TopK            int    `json:"top_k,omitempty"`
	TopDir          string `json:"top_dir,omitempty"`
	Ext             string `json:"ext,omitempty"`
	Lang            string `json:"lang,omitempty"`
	Kind            string `json:"kind,omitempty"`
	DefsOnly        bool   `json:"defs_only,omitempty"`
	Scope           string `json:"scope,omitempty"`
	State           string `json:"state,omitempty"`
	ExcludeBots     bool   `json:"exclude_bots,omitempty"`
	Slop            int    `json:"slop,omitempty"`
	Collection      string `json:"collection,omitempty"`
	ResponseMode    string `json:"response_mode,omitempty"`
	MaxPassageRunes int    `json:"max_passage_runes,omitempty"`
	Explain         bool   `json:"explain,omitempty"`
}

type cliErrorResponse struct {
	Error string `json:"error"`
}

func writeCLIError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = jsoncodec.NewEncoder(w).Encode(cliErrorResponse{Error: msg})
}

func writeCLIJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = jsoncodec.NewEncoder(w).Encode(v)
}

func (d *Daemon) handleCLIQuery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeCLIError(w, http.StatusMethodNotAllowed, "method not allowed; use POST")
		return
	}
	eng := d.Engine()
	if d == nil || eng == nil {
		writeCLIError(w, http.StatusInternalServerError, "daemon search engine is unavailable")
		return
	}
	rawBody, err := jsoncodec.ReadAllAndTrim(r.Body, maxCLIRequestBodyBytes)
	if err != nil {
		writeCLIError(w, http.StatusBadRequest, fmt.Sprintf("read query request JSON: %v", err))
		return
	}
	var req CLIQueryRequest
	if err := decodeCLIQueryRequest(rawBody, &req); err != nil {
		writeCLIError(w, http.StatusBadRequest, fmt.Sprintf("invalid query request JSON: %v", err))
		return
	}

	q := strings.TrimSpace(req.Query)
	if q == "" {
		writeCLIError(w, http.StatusBadRequest, "query text is required")
		return
	}
	target := strings.ToLower(strings.TrimSpace(req.Target))
	if target == "" {
		target = "all"
	}

	ctx := r.Context()
	switch target {
	case "all", "unified":
		res, err := eng.SearchUnified(ctx, search.UnifiedOptions{
			Query:           q,
			Ref:             req.Ref,
			Mode:            req.Mode,
			VectorMode:      req.VectorMode,
			Operator:        req.Operator,
			QueryMode:       req.QueryMode,
			Fuzzy:           req.Fuzzy,
			ExcludeBots:     req.ExcludeBots,
			TopK:            req.TopK,
			ResponseMode:    req.ResponseMode,
			MaxPassageRunes: req.MaxPassageRunes,
			Explain:         req.Explain,
		})
		if err != nil {
			writeCLIError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeCLIJSON(w, res)

	case "code":
		res, err := eng.SearchCode(ctx, search.CodeOptions{
			Query:           q,
			Ref:             req.Ref,
			Mode:            req.Mode,
			VectorMode:      req.VectorMode,
			Operator:        req.Operator,
			QueryMode:       req.QueryMode,
			Fuzzy:           req.Fuzzy,
			TopDir:          req.TopDir,
			Ext:             req.Ext,
			Lang:            req.Lang,
			TopK:            req.TopK,
			ResponseMode:    req.ResponseMode,
			MaxPassageRunes: req.MaxPassageRunes,
			Explain:         req.Explain,
		})
		if err != nil {
			writeCLIError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeCLIJSON(w, res)

	case "github", "gh":
		if strings.TrimSpace(req.Ref) != "" {
			writeCLIError(w, http.StatusBadRequest, "--ref is not supported for --target github")
			return
		}
		res, err := eng.SearchGitHub(ctx, search.GitHubOptions{
			Query:           q,
			Scope:           req.Scope,
			Mode:            req.Mode,
			VectorMode:      req.VectorMode,
			Operator:        req.Operator,
			QueryMode:       req.QueryMode,
			Fuzzy:           req.Fuzzy,
			State:           req.State,
			ExcludeBots:     req.ExcludeBots,
			TopK:            req.TopK,
			ResponseMode:    req.ResponseMode,
			MaxPassageRunes: req.MaxPassageRunes,
			Explain:         req.Explain,
		})
		if err != nil {
			writeCLIError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeCLIJSON(w, res)

	case "phrase":
		if strings.TrimSpace(req.ResponseMode) != "" {
			writeCLIError(w, http.StatusBadRequest, "--response-mode is only supported for --target all, code, or github (not phrase)")
			return
		}
		res, err := eng.PhraseSearch(ctx, search.PhraseOptions{
			Phrase:      q,
			Ref:         req.Ref,
			Slop:        req.Slop,
			Collection:  req.Collection,
			TopDir:      req.TopDir,
			Ext:         req.Ext,
			ExcludeBots: req.ExcludeBots,
			State:       req.State,
			TopK:        req.TopK,
			Explain:     req.Explain,
		})
		if err != nil {
			writeCLIError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeCLIJSON(w, res)

	case "symbol", "symbols":
		if strings.TrimSpace(req.ResponseMode) != "" {
			writeCLIError(w, http.StatusBadRequest, "--response-mode is only supported for --target all, code, or github (not symbol)")
			return
		}
		res, err := eng.SearchSymbols(ctx, search.SymbolOptions{
			Name:     q,
			Ref:      req.Ref,
			Kind:     req.Kind,
			Lang:     req.Lang,
			TopDir:   req.TopDir,
			DefsOnly: req.DefsOnly,
			TopK:     req.TopK,
		})
		if err != nil {
			writeCLIError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeCLIJSON(w, res)

	default:
		writeCLIError(w, http.StatusBadRequest, fmt.Sprintf("unsupported --target %q (want all, code, github, phrase, symbol)", req.Target))
	}
}

func (d *Daemon) handleCLIGraph(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeCLIError(w, http.StatusMethodNotAllowed, "method not allowed; use POST")
		return
	}
	eng := d.Engine()
	if d == nil || eng == nil {
		writeCLIError(w, http.StatusInternalServerError, "daemon search engine is unavailable")
		return
	}
	rawBody, err := jsoncodec.ReadAllAndTrim(r.Body, maxCLIRequestBodyBytes)
	if err != nil {
		writeCLIError(w, http.StatusBadRequest, fmt.Sprintf("read graph request JSON: %v", err))
		return
	}
	var opts search.CodeGraphOptions
	if err := search.DecodeCodeGraphOptions(rawBody, &opts); err != nil {
		writeCLIError(w, http.StatusBadRequest, fmt.Sprintf("invalid graph request JSON: %v", err))
		return
	}
	if strings.TrimSpace(opts.Symbol) == "" {
		writeCLIError(w, http.StatusBadRequest, "symbol is required")
		return
	}

	res, err := eng.CodeGraph(r.Context(), opts)
	if err != nil {
		writeCLIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeCLIJSON(w, res)
}

// QueryOverUnix sends a CLIQueryRequest to POST /cli/query over a running
// daemon's Unix domain socket. Returns wrapped ErrDaemonUnavailable ONLY on
// Unix-socket dial/connect failures.
func QueryOverUnix(ctx context.Context, sockPath string, req CLIQueryRequest) ([]byte, error) {
	return postCLIJSONOverUnix(ctx, sockPath, "/cli/query", req)
}

// GraphOverUnix sends search.CodeGraphOptions to POST /cli/graph over a running
// daemon's Unix domain socket. Returns wrapped ErrDaemonUnavailable ONLY on
// Unix-socket dial/connect failures.
func GraphOverUnix(ctx context.Context, sockPath string, opts search.CodeGraphOptions) ([]byte, error) {
	return postCLIJSONOverUnix(ctx, sockPath, "/cli/graph", opts)
}

func postCLIJSONOverUnix(ctx context.Context, sockPath, endpoint string, payload any) ([]byte, error) {
	sockPath = strings.TrimSpace(sockPath)
	if sockPath == "" {
		return nil, fmt.Errorf("%w: empty socket path", ErrDaemonUnavailable)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	body, err := jsoncodec.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}

	var dialFailed atomic.Bool
	tr := &http.Transport{
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: cliProxyDialTimeout}
			conn, dialErr := d.DialContext(dialCtx, "unix", sockPath)
			if dialErr != nil {
				dialFailed.Store(true)
				return nil, dialErr
			}
			return conn, nil
		},
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		Timeout:   cliProxyRequestTimeout,
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix"+endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(httpReq)
	if err != nil {
		if dialFailed.Load() && ctx.Err() == nil {
			return nil, fmt.Errorf("%w: %v", ErrDaemonUnavailable, err)
		}
		return nil, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read daemon response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp cliErrorResponse
		if decodeCLIErrorResponse(respBytes, &errResp) == nil && strings.TrimSpace(errResp.Error) != "" {
			return nil, errors.New(strings.TrimSpace(errResp.Error))
		}
		msg := strings.TrimSpace(string(respBytes))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return nil, fmt.Errorf("daemon %s HTTP %d: %s", endpoint, resp.StatusCode, msg)
	}
	return respBytes, nil
}
