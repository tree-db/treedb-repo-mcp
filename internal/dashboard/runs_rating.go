package dashboard

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// handleRateRun serves POST /api/runs/rating. The body replaces the rating of the run,
// and an empty one removes it. The run must be in the caller's list of the period.
func (h *Handler) handleRateRun(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, msg string) { writeJSON(w, status, map[string]string{"error": msg}) }
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	body, err := jsoncodec.ReadAllAndTrim(r.Body, 0)
	if err != nil {
		fail(http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	var in coord.RunRating
	var sinceRaw, untilRaw string
	var scratch []byte
	if err := jsoncodec.DecodeObjectStrict(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "key":
			in.Key, err = jsoncodec.String(val, dt, &scratch)
		case "since":
			sinceRaw, err = jsoncodec.String(val, dt, &scratch)
		case "until":
			untilRaw, err = jsoncodec.String(val, dt, &scratch)
		case "rating":
			in.Rating, err = jsoncodec.String(val, dt, &scratch)
		case "labels":
			in.Labels, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "note":
			in.Note, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	}); err != nil {
		fail(http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	now := time.Now().UTC()
	sinceNs, sinceErr := parseTraceTimestampParam(sinceRaw)
	untilNs, untilErr := parseTraceTimestampParam(untilRaw)
	if sinceErr != nil || untilErr != nil {
		fail(http.StatusBadRequest, "invalid since or until (expected unix seconds or RFC3339)")
		return
	}
	until := now
	if untilNs > 0 {
		until = time.Unix(0, untilNs).UTC()
	}
	since := until.Add(-30 * 24 * time.Hour)
	if sinceNs > 0 {
		since = time.Unix(0, sinceNs).UTC()
	}
	svc := h.coordService()
	if svc == nil {
		fail(http.StatusServiceUnavailable, "ratings are not available on this server")
		return
	}
	scope := h.traceScopeForRequest(r)
	textHidden := !scopeShowsRatingText(scope)
	if textHidden && (in.Note != "" || len(in.Labels) > 0) {
		fail(http.StatusForbidden, "your access does not include labels and notes")
		return
	}

	src := h.readRunSources(r, scope, since, until)
	if r.Context().Err() != nil {
		return
	}
	in.Key = strings.TrimSpace(in.Key)
	rows := joinRuns(src.agents, src.spans, src.calls, joinOptions{Now: now, Since: since, Until: until, Canonical: h.runRepoNamer(scope)})
	if !slices.ContainsFunc(rows, func(row *runRow) bool { return row.Key == in.Key }) {
		fail(http.StatusNotFound, "no such run in this period")
		return
	}
	saved, err := svc.SaveRunRating(in, textHidden)
	switch {
	case errors.Is(err, coord.ErrInvalidRunRating):
		fail(http.StatusBadRequest, err.Error())
	case err != nil:
		fail(http.StatusInternalServerError, err.Error())
	case saved.UpdatedAt == 0:
		writeJSON(w, http.StatusOK, map[string]any{"rating": nil})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"rating": newRunRating(saved, scope)})
	}
}
