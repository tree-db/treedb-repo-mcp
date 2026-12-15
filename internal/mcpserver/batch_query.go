package mcpserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const maxBatchQueries = 16

type batchQueryToolMeta struct {
	acceptsRepo  bool
	acceptsRepos bool
	acceptsRef   bool
}

// batchQueryAllowlist is the strict read-only set of tools permitted inside
// batch_query. Recursive batch_query and all mutating/admin tools are rejected.
var batchQueryAllowlist = map[string]batchQueryToolMeta{
	"search":            {acceptsRepo: true, acceptsRepos: true, acceptsRef: true},
	"search_code":       {acceptsRepo: true, acceptsRepos: true, acceptsRef: true},
	"phrase_search":     {acceptsRepo: true, acceptsRepos: true, acceptsRef: true},
	"find_symbol":       {acceptsRepo: true, acceptsRepos: true, acceptsRef: true},
	"code_graph":        {acceptsRepo: true, acceptsRepos: true, acceptsRef: true},
	"review_context":    {acceptsRepo: true, acceptsRepos: false, acceptsRef: true},
	"doc_graph":         {acceptsRepo: true, acceptsRepos: false, acceptsRef: false},
	"query_facts":       {acceptsRepo: true, acceptsRepos: true, acceptsRef: false},
	"get_file_context":  {acceptsRepo: true, acceptsRepos: false, acceptsRef: true},
	"search_github":     {acceptsRepo: true, acceptsRepos: true, acceptsRef: false},
	"list_github_open":  {acceptsRepo: true, acceptsRepos: true, acceptsRef: false},
	"get_github_thread": {acceptsRepo: true, acceptsRepos: false, acceptsRef: false},
	"memory_recall":     {acceptsRepo: true, acceptsRepos: true, acceptsRef: true},
	"memory_graph":      {acceptsRepo: true, acceptsRepos: true, acceptsRef: false},
	"search_traces":     {acceptsRepo: false, acceptsRepos: false, acceptsRef: false},
	"get_trace":         {acceptsRepo: false, acceptsRepos: false, acceptsRef: false},
}

type batchSubQuery struct {
	ID        string
	Tool      string
	Arguments map[string]jsoncodec.RawMessage
}

type batchQueryRequest struct {
	Repo    string
	Repos   []string
	Ref     string
	Queries []batchSubQuery
}

type batchQuerySubResult struct {
	ID        string               `json:"id"`
	Tool      string               `json:"tool"`
	ElapsedMs float64              `json:"elapsed_ms"`
	OK        bool                 `json:"ok"`
	Result    jsoncodec.RawMessage `json:"result,omitempty"`
	Error     string               `json:"error,omitempty"`
}

type batchQueryResponse struct {
	ElapsedMs float64               `json:"elapsed_ms"`
	Count     int                   `json:"count"`
	OKCount   int                   `json:"ok_count"`
	Results   []batchQuerySubResult `json:"results"`
}

func decodeBatchQueryRequest(data []byte, out *batchQueryRequest) error {
	*out = batchQueryRequest{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "repos":
			out.Repos, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "ref":
			out.Ref, err = jsoncodec.String(val, dt, &scratch)
		case "queries":
			if dt == jsonparser.Null {
				out.Queries = nil
				return nil
			}
			if dt != jsonparser.Array {
				return errors.New("queries must be an array")
			}
			out.Queries = make([]batchSubQuery, 0, 4)
			return jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
				if elemType != jsonparser.Object {
					return errors.New("each query in queries must be an object")
				}
				var sub batchSubQuery
				var subScratch []byte
				if decErr := jsoncodec.DecodeObjectStrict(elem, func(sk, sv []byte, sdt jsonparser.ValueType) error {
					var serr error
					switch string(sk) {
					case "id":
						sub.ID, serr = jsoncodec.String(sv, sdt, &subScratch)
					case "tool":
						sub.Tool, serr = jsoncodec.String(sv, sdt, &subScratch)
					case "arguments":
						if sdt == jsonparser.Null {
							sub.Arguments = nil
							return nil
						}
						if sdt != jsonparser.Object {
							return errors.New("arguments must be an object")
						}
						sub.Arguments, serr = jsoncodec.RawMap(sv, sdt)
					}
					return serr
				}); decErr != nil {
					return decErr
				}
				out.Queries = append(out.Queries, sub)
				return nil
			})
		}
		return err
	})
}

func roundElapsedMs(d time.Duration) float64 {
	return math.Round(float64(d.Microseconds())/100.0) / 10.0
}

func buildSubQueryArgs(toolName string, orig map[string]jsoncodec.RawMessage, meta batchQueryToolMeta, defaultRepo string, defaultRepos []string, defaultRef string) (jsoncodec.RawMessage, error) {
	cloned := make(map[string]jsoncodec.RawMessage, len(orig)+3)
	for k, v := range orig {
		cloned[k] = v
	}
	_, hasRepo := cloned["repo"]
	_, hasRepos := cloned["repos"]
	if !hasRepo && !hasRepos {
		if defaultRepo != "" && meta.acceptsRepo {
			raw, err := jsoncodec.Marshal(defaultRepo)
			if err != nil {
				return nil, err
			}
			cloned["repo"] = jsoncodec.RawMessage(raw)
		} else if len(defaultRepos) > 0 {
			if meta.acceptsRepos {
				raw, err := jsoncodec.Marshal(defaultRepos)
				if err != nil {
					return nil, err
				}
				cloned["repos"] = jsoncodec.RawMessage(raw)
			} else if meta.acceptsRepo && len(defaultRepos) == 1 {
				raw, err := jsoncodec.Marshal(defaultRepos[0])
				if err != nil {
					return nil, err
				}
				cloned["repo"] = jsoncodec.RawMessage(raw)
			} else if meta.acceptsRepo && len(defaultRepos) > 1 {
				return nil, fmt.Errorf("tool %q accepts only a single repo; specify an explicit subquery arguments.repo when batch_query sets multiple repos", toolName)
			}
		}
	}
	if _, hasRef := cloned["ref"]; !hasRef && defaultRef != "" && meta.acceptsRef {
		raw, err := jsoncodec.Marshal(defaultRef)
		if err != nil {
			return nil, err
		}
		cloned["ref"] = jsoncodec.RawMessage(raw)
	}
	if len(cloned) == 0 {
		return jsoncodec.RawMessage("{}"), nil
	}
	raw, err := jsoncodec.Marshal(cloned)
	if err != nil {
		return nil, err
	}
	return jsoncodec.RawMessage(raw), nil
}

func (s *Server) handleBatchQuery(ctx context.Context, args jsoncodec.RawMessage) toolCallResult {
	var req batchQueryRequest
	if err := decodeBatchQueryRequest(args, &req); err != nil {
		return errToolResult("invalid arguments for batch_query: " + err.Error())
	}
	if len(req.Queries) == 0 {
		return errToolResult("invalid arguments for batch_query: queries must contain 1..16 entries")
	}
	if len(req.Queries) > maxBatchQueries {
		return errToolResult(fmt.Sprintf("invalid arguments for batch_query: too many queries (%d > %d)", len(req.Queries), maxBatchQueries))
	}

	defaultRepo := strings.TrimSpace(req.Repo)
	defaultRef := strings.TrimSpace(req.Ref)
	defaultRepos := make([]string, 0, len(req.Repos))
	for _, r := range req.Repos {
		if tr := strings.TrimSpace(r); tr != "" {
			defaultRepos = append(defaultRepos, tr)
		}
	}

	seenIDs := make(map[string]struct{}, len(req.Queries))
	preparedArgs := make([]jsoncodec.RawMessage, len(req.Queries))
	resolvedIDs := make([]string, len(req.Queries))
	resolvedTools := make([]string, len(req.Queries))

	for i, q := range req.Queries {
		toolName := strings.TrimSpace(q.Tool)
		if toolName == "" {
			return errToolResult(fmt.Sprintf("invalid arguments for batch_query: queries[%d].tool is required", i))
		}
		meta, allowed := batchQueryAllowlist[toolName]
		if !allowed {
			return errToolResult(fmt.Sprintf("invalid arguments for batch_query: tool %q is not permitted in batch_query", toolName))
		}
		id := strings.TrimSpace(q.ID)
		if id == "" {
			id = fmt.Sprintf("q%d", i)
		}
		if _, dup := seenIDs[id]; dup {
			return errToolResult(fmt.Sprintf("invalid arguments for batch_query: duplicate query id %q", id))
		}
		seenIDs[id] = struct{}{}
		subArgs, err := buildSubQueryArgs(toolName, q.Arguments, meta, defaultRepo, defaultRepos, defaultRef)
		if err != nil {
			return errToolResult(fmt.Sprintf("invalid arguments for batch_query: queries[%d]: %v", i, err))
		}
		resolvedIDs[i] = id
		resolvedTools[i] = toolName
		preparedArgs[i] = subArgs
	}

	start := time.Now()
	results := make([]batchQuerySubResult, len(req.Queries))
	var wg sync.WaitGroup
	for i := range req.Queries {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			toolName := resolvedTools[idx]
			subArgs := preparedArgs[idx]
			var res toolCallResult
			if toolName == "list_github_open" {
				res = s.dispatchToolInner(ctx, toolName, subArgs)
			} else {
				s.runtimeMu.RLock()
				res = s.dispatchToolInner(ctx, toolName, subArgs)
				s.runtimeMu.RUnlock()
			}
			elapsed := roundElapsedMs(time.Since(start))
			sub := batchQuerySubResult{
				ID:        resolvedIDs[idx],
				Tool:      toolName,
				ElapsedMs: elapsed,
				OK:        !res.IsError,
			}
			var text string
			for _, c := range res.Content {
				if c.Type == "text" && c.Text != "" {
					text = c.Text
					break
				}
			}
			if res.IsError {
				if text == "" {
					text = "tool call failed"
				}
				sub.Error = text
			} else if text != "" {
				trimmed := bytes.TrimSpace([]byte(text))
				if jsoncodec.Valid(trimmed) {
					sub.Result = jsoncodec.RawMessage(trimmed)
				} else if rawStr, err := jsoncodec.Marshal(text); err == nil {
					sub.Result = jsoncodec.RawMessage(rawStr)
				}
			}
			results[idx] = sub
		}(i)
	}
	wg.Wait()

	okCount := 0
	for _, r := range results {
		if r.OK {
			okCount++
		}
	}
	return jsonToolResult(batchQueryResponse{
		ElapsedMs: roundElapsedMs(time.Since(start)),
		Count:     len(results),
		OKCount:   okCount,
		Results:   results,
	})
}
