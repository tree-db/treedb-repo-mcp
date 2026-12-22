package autoreview

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// ReviewResult is the outcome of the newest completed review of a pull request.
type ReviewResult struct {
	HeadSHA     string
	Findings    int
	CompletedAt int64
}

// NewestResults returns the newest completed review of each of the pull requests. Ones
// without any are left out.
func (s *Store) NewestResults(repo string, numbers []int) (map[int]ReviewResult, error) {
	if s == nil {
		return nil, ErrStoreClosed
	}
	s.closeMu.RLock()
	defer s.closeMu.RUnlock()
	if s.mgrMu != nil {
		s.mgrMu.RLock()
		defer s.mgrMu.RUnlock()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrStoreClosed
	}
	ids, err := s.reviewsCol.FindByIndexValue("repo", NormalizeRepoPattern(repo))
	if err != nil {
		return nil, fmt.Errorf("autoreview: find reviews: %w", err)
	}
	reader, err := doccodec.NewReader(s.reviewsCol)
	if err != nil {
		return nil, fmt.Errorf("autoreview: open reader: %w", err)
	}
	defer func() { _ = reader.Close() }()
	out := make(map[int]ReviewResult, len(numbers))
	var buf []byte
	for _, id := range ids {
		// See ReviewRecordID. The records are large, so only the wanted ones are read.
		_, rest, _ := strings.Cut(string(id), "#")
		rest, _, _ = strings.Cut(rest, "@")
		number, err := strconv.Atoi(rest)
		if err != nil || !slices.Contains(numbers, number) {
			continue
		}
		raw, next, found, err := reader.GetIntoJSON(id, buf)
		buf = next
		if err != nil {
			return nil, fmt.Errorf("autoreview: read record %q: %w", id, err)
		}
		if !found {
			continue
		}
		res, completed, err := decodeReviewResult(raw)
		if err != nil {
			return nil, fmt.Errorf("autoreview: decode record %q: %w", id, err)
		}
		if have, ok := out[number]; completed && (!ok || res.CompletedAt > have.CompletedAt) {
			out[number] = res
		}
	}
	return out, nil
}

func decodeReviewResult(data []byte) (res ReviewResult, completed bool, err error) {
	var scratch []byte
	err = jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "status":
			var status string
			status, err = jsoncodec.String(val, dt, &scratch)
			completed = status == StatusCompleted
		case "head_sha":
			res.HeadSHA, err = jsoncodec.String(val, dt, &scratch)
		case "findings_count":
			res.Findings, err = jsoncodec.Int(val, dt)
		case "completed_at":
			res.CompletedAt, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
	return res, completed, err
}
