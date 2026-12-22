package search

import (
	"bytes"
	"context"
	"errors"
	"math"
	"regexp"
	"strconv"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// PullRequest is what the GitHub index knows about the life of a pull request. Times
// are Unix seconds. GitHub's closing time of one that was not merged is not stored; it
// is not after UpdatedAt.
type PullRequest struct {
	Number      int
	State       string // open | closed | merged
	URL         string
	HeadRefName string
	HeadSHA     string
	CreatedAt   int64
	UpdatedAt   int64
	MergedAt    int64 // 0 when not merged
	Reverts     []PullRequestRef
}

// PullRequestRef names a pull request in a text. Repo is empty for the same repo.
type PullRequestRef struct {
	Repo   string
	Number int
}

// PullRequestList holds the pull requests that were open at some time since the given
// one, and maybe others.
type PullRequestList struct {
	Items []*PullRequest
	// CompleteSince is later than the asked time when the limit was hit: pull requests
	// that were last updated before it are missing.
	CompleteSince int64
	Synced        bool // false when the repo was never synced with GitHub
}

// PullRequestsSince reads every pull request that is open or was updated since the
// given time, but at most maxItems.
func (e *Engine) PullRequestsSince(ctx context.Context, since int64, maxItems int) (PullRequestList, error) {
	res := PullRequestList{CompleteSince: since}
	if e == nil || e.store == nil || e.store.GHItems == nil {
		return res, errors.New("github items store is unavailable")
	}
	if _, synced, err := e.store.GetSyncState("github"); err != nil || !synced {
		return res, err
	}
	res.Synced = true
	if maxItems <= 0 {
		res.CompleteSince = math.MaxInt64
		return res, nil
	}
	col := e.store.GHItems

	// A long body is stored in several chunks, "pr:12#0", "pr:12#1" and so on, which
	// follow each other in both indexes. The scans stop at the limit, so that a repo
	// with a long history costs no more.
	chunks := make(map[int][][]byte)
	seen := make(map[string]bool)
	var order []int // the open ones, then the others, newest first
	truncated := false
	add := func(id []byte) (bool, error) {
		number := pullRequestOfChunk(id)
		if number == 0 || seen[string(id)] {
			return true, ctx.Err()
		}
		if chunks[number] == nil {
			if len(order) == maxItems {
				truncated = true
				return false, nil
			}
			order = append(order, number)
		}
		seen[string(id)] = true
		chunks[number] = append(chunks[number], bytes.Clone(id))
		return true, nil
	}
	open := collections.IndexRangeBound{Value: "open", Inclusive: true}
	_, err := col.ScanIndexRange("state", collections.IndexRangeOptions{Lower: open, Upper: open, BorrowIDs: true}, add)
	if err == nil && !truncated {
		_, err = col.ScanIndexRange("updated_at", collections.IndexRangeOptions{
			Lower: collections.IndexRangeBound{Value: since, Inclusive: true},
			Upper: collections.IndexRangeBound{Unbounded: true},
			Desc:  true, BorrowIDs: true,
		}, add)
	}
	if err != nil {
		return res, err
	}
	var ids [][]byte
	for _, number := range order {
		ids = append(ids, chunks[number]...)
	}
	fetched, _, err := fetchProjectedDocs(ctx, col, ids)
	if err != nil {
		return res, err
	}
	byNumber := make(map[int]*PullRequest, len(order))
	for _, doc := range fetched {
		if !doc.Found {
			continue
		}
		pr, err := decodePullRequest(doc.Document)
		if err != nil {
			return res, err
		}
		if have := byNumber[pr.Number]; have != nil {
			have.Reverts = append(have.Reverts, pr.Reverts...)
			continue
		}
		byNumber[pr.Number] = pr
		res.Items = append(res.Items, pr)
	}
	if truncated {
		res.CompleteSince = math.MaxInt64 // not even all open ones
		if last := byNumber[order[len(order)-1]]; last != nil && last.State != "open" {
			res.CompleteSince = last.UpdatedAt + 1
		}
	}
	return res, nil
}

func pullRequestOfChunk(id []byte) int {
	rest, ok := bytes.CutPrefix(id, []byte("pr:"))
	if !ok {
		return 0
	}
	rest, _, _ = bytes.Cut(rest, []byte("#"))
	number, _ := strconv.Atoi(string(rest))
	return number
}

// The text that GitHub puts into a revert: "Reverts owner/repo#12" or "Reverts #12".
var revertsRe = regexp.MustCompile(`\bReverts (?:([\w.-]+/[\w.-]+))?#(\d+)\b`)

func findReverts(body string) []PullRequestRef {
	var refs []PullRequestRef
	for _, m := range revertsRe.FindAllStringSubmatch(body, -1) {
		if number, err := strconv.Atoi(m[2]); err == nil {
			refs = append(refs, PullRequestRef{Repo: m[1], Number: number})
		}
	}
	return refs
}

func decodePullRequest(data []byte) (*PullRequest, error) {
	pr := &PullRequest{}
	var scratch []byte
	err := jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "body":
			if !bytes.Contains(val, []byte("Reverts ")) {
				return nil
			}
			body, err := jsoncodec.String(val, dt, &scratch)
			pr.Reverts = findReverts(body)
			return err
		case "meta":
			return jsoncodec.DecodeObject(val, func(key, val []byte, dt jsonparser.ValueType) error {
				var err error
				switch string(key) {
				case "number":
					pr.Number, err = jsoncodec.Int(val, dt)
				case "state":
					pr.State, err = jsoncodec.String(val, dt, &scratch)
				case "url":
					pr.URL, err = jsoncodec.String(val, dt, &scratch)
				case "head_ref_name":
					pr.HeadRefName, err = jsoncodec.String(val, dt, &scratch)
				case "head_sha":
					pr.HeadSHA, err = jsoncodec.String(val, dt, &scratch)
				case "created_at":
					pr.CreatedAt, err = jsoncodec.Int64(val, dt)
				case "updated_at":
					pr.UpdatedAt, err = jsoncodec.Int64(val, dt)
				case "merged_at":
					pr.MergedAt, err = jsoncodec.Int64(val, dt)
				}
				return err
			})
		}
		return nil
	})
	return pr, err
}
