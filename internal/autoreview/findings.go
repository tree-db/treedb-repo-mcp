package autoreview

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"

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
	// Only the wanted IDs are kept, because a repo can have a long history of reviews.
	var ids [][]byte
	name := collections.IndexRangeBound{Value: NormalizeRepoPattern(repo), Inclusive: true}
	_, err := s.reviewsCol.ScanIndexRange("repo", collections.IndexRangeOptions{Lower: name, Upper: name, BorrowIDs: true}, func(id []byte) (bool, error) {
		if slices.Contains(numbers, pullRequestOfReview(id)) {
			ids = append(ids, bytes.Clone(id))
		}
		return true, nil
	})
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
		number := pullRequestOfReview(id)
		if have, ok := out[number]; completed && (!ok || res.CompletedAt > have.CompletedAt) {
			out[number] = res
		}
	}
	return out, nil
}

// pullRequestOfReview reads the number from an ID that ReviewRecordID made. It is 0
// for any other ID.
func pullRequestOfReview(id []byte) int {
	_, rest, _ := bytes.Cut(id, []byte("#"))
	rest, _, _ = bytes.Cut(rest, []byte("@"))
	number, _ := strconv.Atoi(string(rest))
	return number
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
