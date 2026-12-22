package dashboard

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

// handleListIssues serves GET /api/issues.
func (h *Handler) handleListIssues(w http.ResponseWriter, r *http.Request) {
	query, window, ok := h.parseIssueQuery(w, r)
	if !ok {
		return
	}
	ts := h.traceStoreRef()
	if ts == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "window": window, "issues": []traces.Issue{}})
		return
	}
	list, err := ts.ListIssues(r.Context(), query)
	if err != nil {
		writeIssueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Enabled bool   `json:"enabled"`
		Window  string `json:"window"`
		traces.IssueList
	}{true, window, list})
}

// handleIssue serves /api/issues/{fingerprint}. GET returns the issue. POST with
// {"action":"resolve"} or {"action":"reopen"} changes it first.
func (h *Handler) handleIssue(w http.ResponseWriter, r *http.Request, fingerprint string) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	group, ok := traces.ParseFingerprint(fingerprint)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid fingerprint"})
		return
	}
	query, window, ok := h.parseIssueQuery(w, r)
	if !ok {
		return
	}
	resolve := false
	if r.Method == http.MethodPost {
		if resolve, ok = parseIssueAction(w, r); !ok {
			return
		}
	}
	ts := h.traceStoreRef()
	if ts == nil {
		if r.Method == http.MethodPost {
			writeIssueError(w, traces.ErrIssuesOff)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "window": window, "issue": nil, "samples": []traces.IssueSample{}})
		return
	}
	if r.Method == http.MethodPost {
		if err := ts.SetIssueResolved(r.Context(), query.RollupQuery, group, resolve); err != nil {
			writeIssueError(w, err)
			return
		}
	}
	issue, err := ts.GetIssue(r.Context(), query, group)
	if err != nil {
		writeIssueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Enabled bool   `json:"enabled"`
		Window  string `json:"window"`
		traces.IssueDetail
	}{true, window, issue})
}

// parseIssueQuery reads the filters of the rollups and those of issues. It answers
// a bad request itself.
func (h *Handler) parseIssueQuery(w http.ResponseWriter, r *http.Request) (query traces.IssueQuery, window string, ok bool) {
	q := r.URL.Query()
	query = traces.IssueQuery{Step: q.Get("step"), State: q.Get("state")}
	for name, out := range map[string]*int{"limit": &query.Limit, "offset": &query.Offset} {
		raw := q.Get(name)
		if raw == "" {
			continue
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || (name == "limit" && n == 0) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid " + name + " parameter"})
			return query, "", false
		}
		*out = n
	}
	query.RollupQuery, window, ok = h.parseRollupQuery(w, r)
	return query, window, ok
}

func parseIssueAction(w http.ResponseWriter, r *http.Request) (resolve, ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var action string
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err == nil {
		var scratch []byte
		err = jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) (err error) {
			if string(key) == "action" {
				action, err = jsoncodec.String(val, dt, &scratch)
			}
			return err
		})
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json: " + err.Error()})
		return false, false
	}
	if action != "resolve" && action != "reopen" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action must be resolve or reopen"})
		return false, false
	}
	return action == "resolve", true
}

func writeIssueError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, traces.ErrInvalidQuery):
		status = http.StatusBadRequest
	case errors.Is(err, traces.ErrIssueForbidden):
		status = http.StatusForbidden
	case errors.Is(err, traces.ErrIssueNotFound):
		status = http.StatusNotFound
	case errors.Is(err, traces.ErrIssuesOff):
		status = http.StatusConflict
	}
	writeJSON(w, status, map[string]string{"error": strings.TrimPrefix(err.Error(), "traces: ")})
}
