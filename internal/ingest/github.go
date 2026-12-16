package ingest

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	defaultGitHubGraphQLEndpoint = "https://api.github.com/graphql"

	// Default two-tier GitHub GraphQL rate-limit reserves (out of 5,000/hr):
	// cold full-repo backfills pause at 1,500 remaining so incremental polls and
	// interactive agents (gh CLI, watch_ci.py, codex_review_gate.py) never starve;
	// incremental polls pause at 500 remaining so interactive agents always have
	// headroom on a shared token.
	defaultGitHubBackfillRateReserve    = 1500
	defaultGitHubIncrementalRateReserve = 500
)

// ErrGitHubRateLimitReserve is returned when GitHubClient pauses GraphQL calls
// because remaining quota hit the configured reserve floor (or was exhausted).
var ErrGitHubRateLimitReserve = errors.New("github graphql rate limit reserve reached")

// GitHubRateLimitError describes a rate-limit pause or exhaustion with its reset window.
type GitHubRateLimitError struct {
	Remaining int
	Reserve   int
	ResetAt   time.Time
	Backfill  bool
	Reason    string
}

func (e *GitHubRateLimitError) Error() string {
	tier := "incremental"
	if e.Backfill {
		tier = "backfill"
	}
	if !e.ResetAt.IsZero() {
		return fmt.Sprintf("%s (%s tier: remaining=%d reserve=%d reset=%s)",
			ErrGitHubRateLimitReserve, tier, e.Remaining, e.Reserve, e.ResetAt.UTC().Format(time.RFC3339))
	}
	if e.Reason != "" {
		return fmt.Sprintf("%s (%s tier: %s)", ErrGitHubRateLimitReserve, tier, e.Reason)
	}
	return fmt.Sprintf("%s (%s tier: remaining=%d reserve=%d)", ErrGitHubRateLimitReserve, tier, e.Remaining, e.Reserve)
}

func (e *GitHubRateLimitError) Unwrap() error { return ErrGitHubRateLimitReserve }

type githubSyncTierCtxKey struct{}

func withGitHubSyncTier(ctx context.Context, backfill bool) context.Context {
	return context.WithValue(ctx, githubSyncTierCtxKey{}, backfill)
}

func isGitHubBackfillCtx(ctx context.Context) bool {
	v, _ := ctx.Value(githubSyncTierCtxKey{}).(bool)
	return v
}

// GitHubItem represents one GitHub Issue or Pull Request together with its
// comments, reviews, review thread comments, labels, and (for PRs) changed files.
type GitHubItem struct {
	Kind         string          `json:"kind"` // "issue" or "pr"
	NodeID       string          `json:"node_id"`
	Number       int             `json:"number"`
	Title        string          `json:"title"`
	Body         string          `json:"body"`
	State        string          `json:"state"` // "open", "closed", "merged"
	IsDraft      bool            `json:"is_draft,omitempty"`
	HeadSHA      string          `json:"head_sha,omitempty"`
	BaseSHA      string          `json:"base_sha,omitempty"`
	HeadRefName  string          `json:"head_ref_name,omitempty"`
	BaseRefName  string          `json:"base_ref_name,omitempty"`
	Author       string          `json:"author"`
	AuthorIsBot  bool            `json:"author_is_bot,omitempty"`
	URL          string          `json:"url"`
	Labels       []string        `json:"labels,omitempty"`
	FilesChanged []string        `json:"files_changed,omitempty"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
	MergedAt     *time.Time      `json:"merged_at,omitempty"`
	Comments     []GitHubComment `json:"comments,omitempty"`
}

// GitHubComment represents an issue comment, PR review summary, or inline PR
// review thread comment.
type GitHubComment struct {
	ID          string    `json:"id"`
	CommentKind string    `json:"comment_kind"` // "issue_comment", "review", "review_comment"
	Author      string    `json:"author"`
	AuthorIsBot bool      `json:"author_is_bot,omitempty"`
	Body        string    `json:"body"`
	State       string    `json:"state,omitempty"`
	ReviewPath  string    `json:"review_path,omitempty"`
	ReviewLine  int       `json:"review_line,omitempty"`
	URL         string    `json:"url"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// GitHubSyncStats summarizes one GitHub fetch pass.
type GitHubSyncStats struct {
	IssuesFetched            int
	PRsFetched               int
	CommentsFetched          int
	GraphQLRequests          int
	GraphQLCostTotal         int
	RateRemaining            int
	LatestIssueAt            time.Time
	LatestPRAt               time.Time
	LatestPRProbeFingerprint string `json:"-"`
	IssuesPageFetched        bool   `json:"-"`
	PRsPageFetched           bool   `json:"-"`
	FromCacheOnly            bool
	OversizedEmbedTexts      int
}

// GitHubClient fetches issues, PRs, reviews, and comments from the GitHub GraphQL API.
type GitHubClient struct {
	Endpoint   string
	Token      string
	HTTPClient *http.Client
	Logf       func(format string, args ...any)

	// BackfillRateReserve pauses cold full-history syncs when GraphQL remaining
	// points drop to or below this floor (0 uses default 1500; <0 disables).
	BackfillRateReserve int
	// IncrementalRateReserve pauses incremental polls when GraphQL remaining
	// points drop to or below this floor (0 uses default 500; <0 disables).
	IncrementalRateReserve int

	rateMu        sync.Mutex
	rateObserved  bool
	rateRemaining int
	rateResetAt   time.Time
	nowFn         func() time.Time
}

func parseEnvRateReserve(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

func (c *GitHubClient) now() time.Time {
	if c != nil && c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *GitHubClient) reserveForTier(backfill bool) int {
	if backfill {
		if c.BackfillRateReserve < 0 {
			return 0
		}
		if c.BackfillRateReserve > 0 {
			return c.BackfillRateReserve
		}
		return defaultGitHubBackfillRateReserve
	}
	if c.IncrementalRateReserve < 0 {
		return 0
	}
	if c.IncrementalRateReserve > 0 {
		return c.IncrementalRateReserve
	}
	return defaultGitHubIncrementalRateReserve
}

func (c *GitHubClient) checkRateLimitReserve(backfill bool) error {
	reserve := c.reserveForTier(backfill)
	now := c.now()
	c.rateMu.Lock()
	defer c.rateMu.Unlock()
	if !c.rateObserved {
		return nil
	}
	if !c.rateResetAt.IsZero() && !now.Before(c.rateResetAt) {
		// Reset window elapsed; allow a fresh probe to refresh quota.
		c.rateObserved = false
		return nil
	}
	if c.rateRemaining <= 0 || (reserve > 0 && c.rateRemaining <= reserve) {
		return &GitHubRateLimitError{
			Remaining: c.rateRemaining,
			Reserve:   reserve,
			ResetAt:   c.rateResetAt,
			Backfill:  backfill,
		}
	}
	return nil
}

func (c *GitHubClient) observeRateHeaders(hdr http.Header) {
	if hdr == nil {
		return
	}
	var hasRem, hasReset bool
	var rem int
	var resetAt time.Time
	if raw := strings.TrimSpace(hdr.Get("X-RateLimit-Remaining")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			rem = n
			hasRem = true
		}
	}
	if raw := strings.TrimSpace(hdr.Get("X-RateLimit-Reset")); raw != "" {
		if sec, err := strconv.ParseInt(raw, 10, 64); err == nil && sec > 0 {
			resetAt = time.Unix(sec, 0).UTC()
			hasReset = true
		}
	}
	if !hasRem && !hasReset {
		return
	}
	c.rateMu.Lock()
	if hasRem {
		c.rateRemaining = rem
		c.rateObserved = true
	}
	if hasReset {
		c.rateResetAt = resetAt
	} else if hasRem && c.rateResetAt.IsZero() {
		c.rateResetAt = c.now().Add(time.Minute)
	}
	c.rateMu.Unlock()
}

func (c *GitHubClient) observeRateRemaining(remaining int) {
	if remaining < 0 {
		return
	}
	c.rateMu.Lock()
	c.rateRemaining = remaining
	c.rateObserved = true
	if c.rateResetAt.IsZero() || !c.now().Before(c.rateResetAt) {
		c.rateResetAt = c.now().Add(5 * time.Minute)
	}
	c.rateMu.Unlock()
}

func (c *GitHubClient) markRateExhausted(hdr http.Header, backfill bool, reason string) error {
	c.observeRateHeaders(hdr)
	c.rateMu.Lock()
	c.rateRemaining = 0
	c.rateObserved = true
	if c.rateResetAt.IsZero() || !c.now().Before(c.rateResetAt) {
		c.rateResetAt = c.now().Add(5 * time.Minute)
	}
	resetAt := c.rateResetAt
	c.rateMu.Unlock()
	return &GitHubRateLimitError{
		Remaining: 0,
		Reserve:   c.reserveForTier(backfill),
		ResetAt:   resetAt,
		Backfill:  backfill,
		Reason:    reason,
	}
}

// NewGitHubClient creates a client using GITHUB_TOKEN, GH_TOKEN, or `gh auth token`.
func NewGitHubClient(endpoint string) (*GitHubClient, error) {
	if strings.TrimSpace(endpoint) == "" {
		endpoint = defaultGitHubGraphQLEndpoint
	}
	token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GH_TOKEN"))
	}
	if token == "" {
		out, err := exec.Command("gh", "auth", "token").Output()
		if err != nil {
			return nil, fmt.Errorf("github token unavailable (set GITHUB_TOKEN or login with gh): %w", err)
		}
		token = strings.TrimSpace(string(out))
	}
	if token == "" {
		return nil, errors.New("github auth token is empty")
	}
	return &GitHubClient{
		Endpoint: endpoint,
		Token:    token,
		HTTPClient: &http.Client{
			Timeout: 45 * time.Second,
		},
		BackfillRateReserve:    parseEnvRateReserve("TREEDB_GITHUB_BACKFILL_RATE_RESERVE", defaultGitHubBackfillRateReserve),
		IncrementalRateReserve: parseEnvRateReserve("TREEDB_GITHUB_INCREMENTAL_RATE_RESERVE", defaultGitHubIncrementalRateReserve),
	}, nil
}

func (c *GitHubClient) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

type graphQLRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables,omitempty"`
}

type graphQLError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

func (c *GitHubClient) doGraphQL(ctx context.Context, query string, vars map[string]any, decodeData func(data []byte) error, stats *GitHubSyncStats) error {
	backfill := isGitHubBackfillCtx(ctx)
	if err := c.checkRateLimitReserve(backfill); err != nil {
		return err
	}
	payload, err := jsoncodec.Marshal(graphQLRequest{Query: query, Variables: vars})
	if err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			if err := c.checkRateLimitReserve(backfill); err != nil {
				return err
			}
			backoff := time.Duration(attempt*attempt) * time.Second
			if backoff > 20*time.Second {
				backoff = 20 * time.Second
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+c.Token)
		req.Header.Set("User-Agent", "treedb-repo-mcp")

		resp, err := c.HTTPClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = err
			continue
		}
		c.observeRateHeaders(resp.Header)
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode == http.StatusForbidden && strings.Contains(strings.ToLower(string(body)), "rate limit")) {
			return c.markRateExhausted(resp.Header, backfill, strings.TrimSpace(string(body)))
		}
		if resp.StatusCode == http.StatusForbidden {
			return fmt.Errorf("github graphql HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		if resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("github graphql HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("github graphql HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var env gqlEnvelope
		if err := decodeGraphQLEnvelope(body, &env); err != nil {
			lastErr = fmt.Errorf("decode github graphql envelope: %w", err)
			continue
		}
		if len(env.Errors) > 0 {
			msg := env.Errors[0].Message
			if strings.Contains(strings.ToLower(msg), "rate limit") {
				return c.markRateExhausted(resp.Header, backfill, msg)
			}
			if strings.Contains(strings.ToLower(msg), "timeout") {
				lastErr = fmt.Errorf("github graphql error: %s", msg)
				continue
			}
			return fmt.Errorf("github graphql error: %s", msg)
		}
		if err := decodeData(env.Data); err != nil {
			return fmt.Errorf("decode github graphql data: %w", err)
		}
		if stats != nil {
			stats.GraphQLRequests++
		}
		return nil
	}
	return lastErr
}

const watermarkProbePRLimit = 5

const watermarkProbeQuery = `
query($owner: String!, $name: String!) {
  rateLimit { cost remaining }
  repository(owner: $owner, name: $name) {
    issues(first: 1, orderBy: {field: UPDATED_AT, direction: DESC}) {
      nodes { updatedAt }
    }
    pullRequests(first: 5, orderBy: {field: UPDATED_AT, direction: DESC}) {
      nodes {
        updatedAt
        id
        state
        isDraft
        headRefOid
        baseRefOid
        headRefName
        baseRefName
      }
    }
  }
}`

const issuesPageQuery = `
query($owner: String!, $name: String!, $cursor: String) {
  rateLimit { cost remaining }
  repository(owner: $owner, name: $name) {
    issues(first: 50, after: $cursor, orderBy: {field: UPDATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes {
        id
        number
        title
        body
        state
        url
        createdAt
        updatedAt
        author { __typename login }
        labels(first: 50) { pageInfo { hasNextPage endCursor } nodes { name } }
        comments(first: 50) {
          pageInfo { hasNextPage endCursor }
          nodes {
            id
            body
            url
            createdAt
            updatedAt
            author { __typename login }
          }
        }
      }
    }
  }
}`

const moreIssueCommentsQuery = `
query($id: ID!, $cursor: String!) {
  rateLimit { cost remaining }
  node(id: $id) {
    ... on Issue {
      comments(first: 100, after: $cursor) {
        pageInfo { hasNextPage endCursor }
        nodes {
          id
          body
          url
          createdAt
          updatedAt
          author { __typename login }
        }
      }
    }
    ... on PullRequest {
      comments(first: 100, after: $cursor) {
        pageInfo { hasNextPage endCursor }
        nodes {
          id
          body
          url
          createdAt
          updatedAt
          author { __typename login }
        }
      }
    }
  }
}`

const prsPageQuery = `
query($owner: String!, $name: String!, $cursor: String) {
  rateLimit { cost remaining }
  repository(owner: $owner, name: $name) {
    pullRequests(first: 30, after: $cursor, orderBy: {field: UPDATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes {
        id
        number
        title
        body
        state
        isDraft
        headRefOid
        baseRefOid
        headRefName
        baseRefName
        url
        createdAt
        updatedAt
        mergedAt
        author { __typename login }
        labels(first: 50) { pageInfo { hasNextPage endCursor } nodes { name } }
        files(first: 50) { pageInfo { hasNextPage endCursor } nodes { path } }
        comments(first: 50) {
          pageInfo { hasNextPage endCursor }
          nodes {
            id
            body
            url
            createdAt
            updatedAt
            author { __typename login }
          }
        }
        reviews(first: 30) {
          pageInfo { hasNextPage endCursor }
          nodes {
            id
            body
            state
            url
            submittedAt
            createdAt
            updatedAt
            author { __typename login }
          }
        }
        reviewThreads(first: 30) {
          pageInfo { hasNextPage endCursor }
          nodes {
            id
            path
            line
            comments(first: 20) {
              pageInfo { hasNextPage endCursor }
              nodes {
                id
                body
                url
                createdAt
                updatedAt
                author { __typename login }
              }
            }
          }
        }
      }
    }
  }
}`

const morePRFilesQuery = `
query($id: ID!, $cursor: String!) {
  rateLimit { cost remaining }
  node(id: $id) {
    ... on PullRequest {
      files(first: 100, after: $cursor) {
        pageInfo { hasNextPage endCursor }
        nodes { path }
      }
    }
  }
}`

const moreLabelsQuery = `
query($id: ID!, $cursor: String!) {
  rateLimit { cost remaining }
  node(id: $id) {
    ... on Issue {
      labels(first: 100, after: $cursor) {
        pageInfo { hasNextPage endCursor }
        nodes { name }
      }
    }
    ... on PullRequest {
      labels(first: 100, after: $cursor) {
        pageInfo { hasNextPage endCursor }
        nodes { name }
      }
    }
  }
}`

const morePRReviewsQuery = `
query($id: ID!, $cursor: String!) {
  rateLimit { cost remaining }
  node(id: $id) {
    ... on PullRequest {
      reviews(first: 50, after: $cursor) {
        pageInfo { hasNextPage endCursor }
        nodes {
          id
          body
          state
          url
          submittedAt
          createdAt
          updatedAt
          author { __typename login }
        }
      }
    }
  }
}`

const morePRReviewThreadsQuery = `
query($id: ID!, $cursor: String!) {
  rateLimit { cost remaining }
  node(id: $id) {
    ... on PullRequest {
      reviewThreads(first: 50, after: $cursor) {
        pageInfo { hasNextPage endCursor }
        nodes {
          id
          path
          line
          comments(first: 20) {
            pageInfo { hasNextPage endCursor }
            nodes {
              id
              body
              url
              createdAt
              updatedAt
              author { __typename login }
            }
          }
        }
      }
    }
  }
}`

const moreReviewThreadCommentsQuery = `
query($id: ID!, $cursor: String!) {
  rateLimit { cost remaining }
  node(id: $id) {
    ... on PullRequestReviewThread {
      comments(first: 50, after: $cursor) {
        pageInfo { hasNextPage endCursor }
        nodes {
          id
          body
          url
          createdAt
          updatedAt
          author { __typename login }
        }
      }
    }
  }
}`

type gqlAuthor struct {
	TypeName string `json:"__typename"`
	Login    string `json:"login"`
}

func authorLogin(a *gqlAuthor) string {
	if a == nil || a.Login == "" {
		return "ghost"
	}
	return a.Login
}

func authorIsBot(a *gqlAuthor) bool {
	return a != nil && a.TypeName == "Bot"
}

type gqlReviewNode struct {
	ID          string     `json:"id"`
	Body        string     `json:"body"`
	State       string     `json:"state"`
	URL         string     `json:"url"`
	SubmittedAt *time.Time `json:"submittedAt"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	Author      *gqlAuthor `json:"author"`
}

type gqlReviewThreadNode struct {
	ID       string `json:"id"`
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Comments struct {
		PageInfo gqlPageInfo      `json:"pageInfo"`
		Nodes    []gqlCommentNode `json:"nodes"`
	} `json:"comments"`
}

type gqlRateLimit struct {
	Cost      int `json:"cost"`
	Remaining int `json:"remaining"`
}

type gqlPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type gqlCommentNode struct {
	ID        string     `json:"id"`
	Body      string     `json:"body"`
	URL       string     `json:"url"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
	Author    *gqlAuthor `json:"author"`
}

func formatPRProbeFingerprint(id, state string, isDraft bool, headSHA, baseSHA, headRef, baseRef string) string {
	id = strings.TrimSpace(id)
	state = strings.ToLower(strings.TrimSpace(state))
	headSHA = strings.TrimSpace(headSHA)
	baseSHA = strings.TrimSpace(baseSHA)
	headRef = strings.TrimSpace(headRef)
	baseRef = strings.TrimSpace(baseRef)
	if id == "" && state == "" && !isDraft && headSHA == "" && baseSHA == "" && headRef == "" && baseRef == "" {
		return ""
	}
	return fmt.Sprintf("%s|%s|%t|%s|%s|%s|%s", id, state, isDraft, headSHA, baseSHA, headRef, baseRef)
}

func prItemProbeFingerprint(it GitHubItem) string {
	return formatPRProbeFingerprint(it.NodeID, it.State, it.IsDraft, it.HeadSHA, it.BaseSHA, it.HeadRefName, it.BaseRefName)
}

type fetchWatermarkHints struct {
	rawSinceIssue time.Time
	rawSincePR    time.Time
	expectedPRFP  string
}

func (c *GitHubClient) probeWatermarks(ctx context.Context, owner, name string, stats *GitHubSyncStats) (gqlWatermarkProbeResp, error) {
	var resp gqlWatermarkProbeResp
	if err := c.doGraphQL(withGitHubSyncTier(ctx, false), watermarkProbeQuery, map[string]any{
		"owner": owner,
		"name":  name,
	}, func(data []byte) error {
		return decodeGQLWatermarkProbe(data, &resp)
	}, stats); err != nil {
		return resp, fmt.Errorf("probe watermarks: %w", err)
	}
	stats.GraphQLCostTotal += resp.RateLimit.Cost
	stats.RateRemaining = resp.RateLimit.Remaining
	if resp.RateLimit.Cost > 0 || resp.RateLimit.Remaining > 0 {
		c.observeRateRemaining(resp.RateLimit.Remaining)
	}
	return resp, nil
}

func shouldSkipFetchAfterProbe(since time.Time, hasNodes bool, nodesCount int, hasLatest bool, latestAt time.Time) bool {
	if !hasNodes {
		return false
	}
	if nodesCount == 0 {
		return true
	}
	if since.IsZero() || !hasLatest {
		return false
	}
	return latestAt.Before(since.Add(-time.Second))
}

// FetchUpdatedSince fetches all issues and PRs updated after sinceIssue / sincePR
// (zero times fetch complete history). Results are delivered to onBatch as pages arrive.
func (c *GitHubClient) FetchUpdatedSince(
	ctx context.Context,
	repoSlug string,
	sinceIssue time.Time,
	sincePR time.Time,
	onBatch func(items []GitHubItem) error,
) (GitHubSyncStats, error) {
	return c.fetchUpdatedSinceWithHints(ctx, repoSlug, sinceIssue, sincePR, fetchWatermarkHints{
		rawSinceIssue: sinceIssue,
		rawSincePR:    sincePR,
	}, onBatch)
}

func (c *GitHubClient) fetchUpdatedSinceWithHints(
	ctx context.Context,
	repoSlug string,
	sinceIssue time.Time,
	sincePR time.Time,
	hints fetchWatermarkHints,
	onBatch func(items []GitHubItem) error,
) (GitHubSyncStats, error) {
	var stats GitHubSyncStats
	owner, name, ok := strings.Cut(strings.TrimSpace(repoSlug), "/")
	if !ok || owner == "" || name == "" {
		return stats, fmt.Errorf("invalid github repo %q (want owner/name)", repoSlug)
	}

	skipIssues := false
	skipPRs := false
	if !sinceIssue.IsZero() || !sincePR.IsZero() {
		probe, err := c.probeWatermarks(ctx, owner, name, &stats)
		if err != nil {
			return stats, err
		}
		skipIssues = shouldSkipFetchAfterProbe(sinceIssue, probe.HasIssues, probe.IssuesNodes, probe.HasLatestIssue, probe.LatestIssueAt)
		skipPRs = shouldSkipFetchAfterProbe(sincePR, probe.HasPRs, probe.PRsNodes, probe.HasLatestPR, probe.LatestPRAt)
		advancedPRWatermark := !hints.rawSincePR.IsZero() && !sincePR.Equal(hints.rawSincePR)
		if skipPRs && probe.PRsNodes > 0 && (hints.expectedPRFP != "" || advancedPRWatermark) {
			if probe.PRWindowSaturated {
				// Too many PRs share the top 1s overlap window to verify all
				// of them from the 5-node probe: fall back to overlapping fetchPRs.
				skipPRs = false
			} else if probe.LatestPRFingerprint != "" && probe.LatestPRFingerprint != hints.expectedPRFP {
				// PR metadata (e.g. headRefOid or isDraft) changed without
				// bumping updatedAt (or fingerprint was not seeded yet): fall
				// back to overlapping fetchPRs so metadata drift is re-indexed.
				skipPRs = false
			}
		}
		if skipPRs && probe.LatestPRFingerprint != "" {
			stats.LatestPRProbeFingerprint = probe.LatestPRFingerprint
		}
	}

	if !skipIssues {
		fetchIssueSince := hints.rawSinceIssue
		if fetchIssueSince.IsZero() {
			fetchIssueSince = sinceIssue
		}
		if err := c.fetchIssues(withGitHubSyncTier(ctx, fetchIssueSince.IsZero()), owner, name, fetchIssueSince, onBatch, &stats); err != nil {
			return stats, err
		}
		stats.IssuesPageFetched = true
	}
	if !skipPRs {
		fetchPRSince := hints.rawSincePR
		if fetchPRSince.IsZero() {
			fetchPRSince = sincePR
		}
		if err := c.fetchPRs(withGitHubSyncTier(ctx, fetchPRSince.IsZero()), owner, name, fetchPRSince, onBatch, &stats); err != nil {
			return stats, err
		}
		stats.PRsPageFetched = true
	}
	return stats, nil
}

func (c *GitHubClient) fetchIssues(ctx context.Context, owner, name string, since time.Time, onBatch func([]GitHubItem) error, stats *GitHubSyncStats) error {
	var cursor any = nil
	for {
		var resp gqlIssuesPageResp
		if err := c.doGraphQL(ctx, issuesPageQuery, map[string]any{
			"owner":  owner,
			"name":   name,
			"cursor": cursor,
		}, func(data []byte) error {
			return decodeGQLIssuesPage(data, &resp)
		}, stats); err != nil {
			return fmt.Errorf("fetch issues page: %w", err)
		}
		stats.GraphQLCostTotal += resp.RateLimit.Cost
		stats.RateRemaining = resp.RateLimit.Remaining
		if resp.RateLimit.Cost > 0 || resp.RateLimit.Remaining > 0 {
			c.observeRateRemaining(resp.RateLimit.Remaining)
		}

		batch := make([]GitHubItem, 0, len(resp.Nodes))
		reachedWatermark := false
		for _, n := range resp.Nodes {
			if !since.IsZero() && n.UpdatedAt.Before(since.Add(-time.Second)) {
				reachedWatermark = true
				break
			}
			if n.UpdatedAt.After(stats.LatestIssueAt) {
				stats.LatestIssueAt = n.UpdatedAt
			}
			labels := make([]string, 0, len(n.Labels.Values))
			labels = append(labels, n.Labels.Values...)
			if n.Labels.PageInfo.HasNextPage && n.Labels.PageInfo.EndCursor != "" {
				extraLabels, err := c.fetchMoreLabels(ctx, n.ID, n.Labels.PageInfo.EndCursor, stats)
				if err != nil {
					return err
				}
				labels = append(labels, extraLabels...)
			}
			comments := make([]GitHubComment, 0, len(n.Comments.Nodes))
			for _, cm := range n.Comments.Nodes {
				comments = append(comments, GitHubComment{
					ID:          cm.ID,
					CommentKind: "issue_comment",
					Author:      authorLogin(cm.Author),
					AuthorIsBot: authorIsBot(cm.Author),
					Body:        cm.Body,
					URL:         cm.URL,
					CreatedAt:   cm.CreatedAt,
					UpdatedAt:   cm.UpdatedAt,
				})
			}
			if n.Comments.PageInfo.HasNextPage && n.Comments.PageInfo.EndCursor != "" {
				extra, err := c.fetchMoreComments(ctx, n.ID, n.Comments.PageInfo.EndCursor, stats)
				if err != nil {
					return err
				}
				comments = append(comments, extra...)
			}
			batch = append(batch, GitHubItem{
				Kind:        "issue",
				NodeID:      n.ID,
				Number:      n.Number,
				Title:       n.Title,
				Body:        n.Body,
				State:       strings.ToLower(n.State),
				Author:      authorLogin(n.Author),
				AuthorIsBot: authorIsBot(n.Author),
				URL:         n.URL,
				Labels:      labels,
				CreatedAt:   n.CreatedAt,
				UpdatedAt:   n.UpdatedAt,
				Comments:    comments,
			})
			stats.IssuesFetched++
			stats.CommentsFetched += len(comments)
		}
		if len(batch) > 0 && onBatch != nil {
			if err := onBatch(batch); err != nil {
				return err
			}
		}
		if stats.IssuesFetched > 0 && stats.IssuesFetched%250 == 0 {
			c.logf("github sync: issues=%d comments=%d gql_req=%d rate_rem=%d", stats.IssuesFetched, stats.CommentsFetched, stats.GraphQLRequests, stats.RateRemaining)
		}
		if reachedWatermark || !resp.PageInfo.HasNextPage || resp.PageInfo.EndCursor == "" {
			break
		}
		cursor = resp.PageInfo.EndCursor
	}
	return nil
}

func (c *GitHubClient) fetchPRs(ctx context.Context, owner, name string, since time.Time, onBatch func([]GitHubItem) error, stats *GitHubSyncStats) error {
	var cursor any = nil
	for {
		var resp gqlPRsPageResp
		if err := c.doGraphQL(ctx, prsPageQuery, map[string]any{
			"owner":  owner,
			"name":   name,
			"cursor": cursor,
		}, func(data []byte) error {
			return decodeGQLPRsPage(data, &resp)
		}, stats); err != nil {
			return fmt.Errorf("fetch prs page: %w", err)
		}
		stats.GraphQLCostTotal += resp.RateLimit.Cost
		stats.RateRemaining = resp.RateLimit.Remaining
		if resp.RateLimit.Cost > 0 || resp.RateLimit.Remaining > 0 {
			c.observeRateRemaining(resp.RateLimit.Remaining)
		}

		batch := make([]GitHubItem, 0, len(resp.Nodes))
		if cursor == nil && len(resp.Nodes) > 0 {
			var topAt time.Time
			for _, n := range resp.Nodes {
				if n.UpdatedAt.After(topAt) {
					topAt = n.UpdatedAt
				}
			}
			if !topAt.IsZero() {
				cutoff := topAt.Add(-time.Second)
				var fps []string
				for _, n := range resp.Nodes {
					if n.UpdatedAt.IsZero() || n.UpdatedAt.Before(cutoff) {
						continue
					}
					if fp := formatPRProbeFingerprint(
						n.ID, n.State, n.IsDraft, n.HeadRefOid, n.BaseRefOid, n.HeadRefName, n.BaseRefName,
					); fp != "" {
						fps = append(fps, fp)
					}
				}
				if len(fps) > 0 {
					sort.Strings(fps)
					stats.LatestPRProbeFingerprint = strings.Join(fps, "\n")
				}
			}
		}
		reachedWatermark := false
		for _, n := range resp.Nodes {
			if !since.IsZero() && n.UpdatedAt.Before(since.Add(-time.Second)) {
				reachedWatermark = true
				break
			}
			if n.UpdatedAt.After(stats.LatestPRAt) {
				stats.LatestPRAt = n.UpdatedAt
			}
			labels := make([]string, 0, len(n.Labels.Values))
			labels = append(labels, n.Labels.Values...)
			if n.Labels.PageInfo.HasNextPage && n.Labels.PageInfo.EndCursor != "" {
				extraLabels, err := c.fetchMoreLabels(ctx, n.ID, n.Labels.PageInfo.EndCursor, stats)
				if err != nil {
					return err
				}
				labels = append(labels, extraLabels...)
			}
			files := make([]string, 0, len(n.Files.Values))
			files = append(files, n.Files.Values...)
			if n.Files.PageInfo.HasNextPage && n.Files.PageInfo.EndCursor != "" {
				extraFiles, err := c.fetchMorePRFiles(ctx, n.ID, n.Files.PageInfo.EndCursor, stats)
				if err != nil {
					return err
				}
				files = append(files, extraFiles...)
			}
			comments := make([]GitHubComment, 0, len(n.Comments.Nodes)+len(n.Reviews.Nodes)+len(n.ReviewThreads.Nodes))
			for _, cm := range n.Comments.Nodes {
				comments = append(comments, GitHubComment{
					ID:          cm.ID,
					CommentKind: "issue_comment",
					Author:      authorLogin(cm.Author),
					AuthorIsBot: authorIsBot(cm.Author),
					Body:        cm.Body,
					URL:         cm.URL,
					CreatedAt:   cm.CreatedAt,
					UpdatedAt:   cm.UpdatedAt,
				})
			}
			if n.Comments.PageInfo.HasNextPage && n.Comments.PageInfo.EndCursor != "" {
				extra, err := c.fetchMoreComments(ctx, n.ID, n.Comments.PageInfo.EndCursor, stats)
				if err != nil {
					return err
				}
				comments = append(comments, extra...)
			}
			appendReviews := func(nodes []gqlReviewNode) {
				for _, rv := range nodes {
					if strings.TrimSpace(rv.Body) == "" {
						continue
					}
					ts := rv.CreatedAt
					if rv.SubmittedAt != nil && !rv.SubmittedAt.IsZero() {
						ts = *rv.SubmittedAt
					}
					upd := rv.UpdatedAt
					if upd.IsZero() {
						upd = ts
					}
					comments = append(comments, GitHubComment{
						ID:          rv.ID,
						CommentKind: "review",
						Author:      authorLogin(rv.Author),
						AuthorIsBot: authorIsBot(rv.Author),
						Body:        rv.Body,
						State:       strings.ToLower(rv.State),
						URL:         rv.URL,
						CreatedAt:   ts,
						UpdatedAt:   upd,
					})
				}
			}
			appendReviews(n.Reviews.Nodes)
			if n.Reviews.PageInfo.HasNextPage && n.Reviews.PageInfo.EndCursor != "" {
				extraRevs, err := c.fetchMorePRReviews(ctx, n.ID, n.Reviews.PageInfo.EndCursor, stats)
				if err != nil {
					return err
				}
				appendReviews(extraRevs)
			}
			appendThreads := func(threads []gqlReviewThreadNode) error {
				for _, th := range threads {
					for _, cm := range th.Comments.Nodes {
						comments = append(comments, GitHubComment{
							ID:          cm.ID,
							CommentKind: "review_comment",
							Author:      authorLogin(cm.Author),
							AuthorIsBot: authorIsBot(cm.Author),
							Body:        cm.Body,
							ReviewPath:  th.Path,
							ReviewLine:  th.Line,
							URL:         cm.URL,
							CreatedAt:   cm.CreatedAt,
							UpdatedAt:   cm.UpdatedAt,
						})
					}
					if th.Comments.PageInfo.HasNextPage && th.Comments.PageInfo.EndCursor != "" && th.ID != "" {
						extraTC, err := c.fetchMoreReviewThreadComments(ctx, th.ID, th.Path, th.Line, th.Comments.PageInfo.EndCursor, stats)
						if err != nil {
							return err
						}
						comments = append(comments, extraTC...)
					}
				}
				return nil
			}
			if err := appendThreads(n.ReviewThreads.Nodes); err != nil {
				return err
			}
			if n.ReviewThreads.PageInfo.HasNextPage && n.ReviewThreads.PageInfo.EndCursor != "" {
				extraThreads, err := c.fetchMorePRReviewThreads(ctx, n.ID, n.ReviewThreads.PageInfo.EndCursor, stats)
				if err != nil {
					return err
				}
				if err := appendThreads(extraThreads); err != nil {
					return err
				}
			}
			sort.Slice(comments, func(i, j int) bool {
				if !comments[i].CreatedAt.Equal(comments[j].CreatedAt) {
					return comments[i].CreatedAt.Before(comments[j].CreatedAt)
				}
				return comments[i].ID < comments[j].ID
			})
			batch = append(batch, GitHubItem{
				Kind:         "pr",
				NodeID:       n.ID,
				Number:       n.Number,
				Title:        n.Title,
				Body:         n.Body,
				State:        strings.ToLower(n.State),
				IsDraft:      n.IsDraft,
				HeadSHA:      strings.TrimSpace(n.HeadRefOid),
				BaseSHA:      strings.TrimSpace(n.BaseRefOid),
				HeadRefName:  strings.TrimSpace(n.HeadRefName),
				BaseRefName:  strings.TrimSpace(n.BaseRefName),
				Author:       authorLogin(n.Author),
				AuthorIsBot:  authorIsBot(n.Author),
				URL:          n.URL,
				Labels:       labels,
				FilesChanged: files,
				CreatedAt:    n.CreatedAt,
				UpdatedAt:    n.UpdatedAt,
				MergedAt:     n.MergedAt,
				Comments:     comments,
			})
			stats.PRsFetched++
			stats.CommentsFetched += len(comments)
		}
		if len(batch) > 0 && onBatch != nil {
			if err := onBatch(batch); err != nil {
				return err
			}
		}
		if stats.PRsFetched > 0 && stats.PRsFetched%240 == 0 {
			c.logf("github sync: prs=%d comments=%d gql_req=%d rate_rem=%d", stats.PRsFetched, stats.CommentsFetched, stats.GraphQLRequests, stats.RateRemaining)
		}
		if reachedWatermark || !resp.PageInfo.HasNextPage || resp.PageInfo.EndCursor == "" {
			break
		}
		cursor = resp.PageInfo.EndCursor
	}
	return nil
}

func (c *GitHubClient) fetchMoreComments(ctx context.Context, nodeID, cursor string, stats *GitHubSyncStats) ([]GitHubComment, error) {
	var out []GitHubComment
	for cursor != "" {
		var rl gqlRateLimit
		var conn gqlCommentsConn
		if err := c.doGraphQL(ctx, moreIssueCommentsQuery, map[string]any{
			"id":     nodeID,
			"cursor": cursor,
		}, func(data []byte) error {
			return decodeGQLNodeComments(data, &rl, &conn)
		}, stats); err != nil {
			return nil, fmt.Errorf("fetch extra comments for %s: %w", nodeID, err)
		}
		stats.GraphQLCostTotal += rl.Cost
		stats.RateRemaining = rl.Remaining
		for _, cm := range conn.Nodes {
			out = append(out, GitHubComment{
				ID:          cm.ID,
				CommentKind: "issue_comment",
				Author:      authorLogin(cm.Author),
				AuthorIsBot: authorIsBot(cm.Author),
				Body:        cm.Body,
				URL:         cm.URL,
				CreatedAt:   cm.CreatedAt,
				UpdatedAt:   cm.UpdatedAt,
			})
		}
		if !conn.PageInfo.HasNextPage {
			break
		}
		cursor = conn.PageInfo.EndCursor
	}
	return out, nil
}

func (c *GitHubClient) fetchMorePRFiles(ctx context.Context, prNodeID, cursor string, stats *GitHubSyncStats) ([]string, error) {
	var out []string
	for cursor != "" {
		var rl gqlRateLimit
		var conn gqlStringFieldConn
		if err := c.doGraphQL(ctx, morePRFilesQuery, map[string]any{
			"id":     prNodeID,
			"cursor": cursor,
		}, func(data []byte) error {
			return decodeGQLNodeStringFieldConn(data, "files", "path", &rl, &conn)
		}, stats); err != nil {
			return nil, fmt.Errorf("fetch extra PR files for %s: %w", prNodeID, err)
		}
		stats.GraphQLCostTotal += rl.Cost
		stats.RateRemaining = rl.Remaining
		for _, p := range conn.Values {
			if p != "" {
				out = append(out, p)
			}
		}
		if !conn.PageInfo.HasNextPage {
			break
		}
		cursor = conn.PageInfo.EndCursor
	}
	return out, nil
}

func (c *GitHubClient) fetchMoreLabels(ctx context.Context, nodeID, cursor string, stats *GitHubSyncStats) ([]string, error) {
	var out []string
	for cursor != "" {
		var rl gqlRateLimit
		var conn gqlStringFieldConn
		if err := c.doGraphQL(ctx, moreLabelsQuery, map[string]any{
			"id":     nodeID,
			"cursor": cursor,
		}, func(data []byte) error {
			return decodeGQLNodeStringFieldConn(data, "labels", "name", &rl, &conn)
		}, stats); err != nil {
			return nil, fmt.Errorf("fetch extra labels for %s: %w", nodeID, err)
		}
		stats.GraphQLCostTotal += rl.Cost
		stats.RateRemaining = rl.Remaining
		for _, name := range conn.Values {
			if name != "" {
				out = append(out, name)
			}
		}
		if !conn.PageInfo.HasNextPage {
			break
		}
		cursor = conn.PageInfo.EndCursor
	}
	return out, nil
}

func (c *GitHubClient) fetchMorePRReviews(ctx context.Context, prNodeID, cursor string, stats *GitHubSyncStats) ([]gqlReviewNode, error) {
	var out []gqlReviewNode
	for cursor != "" {
		var rl gqlRateLimit
		var conn gqlReviewsConn
		if err := c.doGraphQL(ctx, morePRReviewsQuery, map[string]any{
			"id":     prNodeID,
			"cursor": cursor,
		}, func(data []byte) error {
			return decodeGQLNodeReviews(data, &rl, &conn)
		}, stats); err != nil {
			return nil, fmt.Errorf("fetch extra PR reviews for %s: %w", prNodeID, err)
		}
		stats.GraphQLCostTotal += rl.Cost
		stats.RateRemaining = rl.Remaining
		out = append(out, conn.Nodes...)
		if !conn.PageInfo.HasNextPage {
			break
		}
		cursor = conn.PageInfo.EndCursor
	}
	return out, nil
}

func (c *GitHubClient) fetchMorePRReviewThreads(ctx context.Context, prNodeID, cursor string, stats *GitHubSyncStats) ([]gqlReviewThreadNode, error) {
	var out []gqlReviewThreadNode
	for cursor != "" {
		var rl gqlRateLimit
		var conn gqlReviewThreadsConn
		if err := c.doGraphQL(ctx, morePRReviewThreadsQuery, map[string]any{
			"id":     prNodeID,
			"cursor": cursor,
		}, func(data []byte) error {
			return decodeGQLNodeReviewThreads(data, &rl, &conn)
		}, stats); err != nil {
			return nil, fmt.Errorf("fetch extra PR reviewThreads for %s: %w", prNodeID, err)
		}
		stats.GraphQLCostTotal += rl.Cost
		stats.RateRemaining = rl.Remaining
		out = append(out, conn.Nodes...)
		if !conn.PageInfo.HasNextPage {
			break
		}
		cursor = conn.PageInfo.EndCursor
	}
	return out, nil
}

func (c *GitHubClient) fetchMoreReviewThreadComments(ctx context.Context, threadNodeID, path string, line int, cursor string, stats *GitHubSyncStats) ([]GitHubComment, error) {
	var out []GitHubComment
	for cursor != "" {
		var rl gqlRateLimit
		var conn gqlCommentsConn
		if err := c.doGraphQL(ctx, moreReviewThreadCommentsQuery, map[string]any{
			"id":     threadNodeID,
			"cursor": cursor,
		}, func(data []byte) error {
			return decodeGQLNodeComments(data, &rl, &conn)
		}, stats); err != nil {
			return nil, fmt.Errorf("fetch extra review thread comments for %s: %w", threadNodeID, err)
		}
		stats.GraphQLCostTotal += rl.Cost
		stats.RateRemaining = rl.Remaining
		for _, cm := range conn.Nodes {
			out = append(out, GitHubComment{
				ID:          cm.ID,
				CommentKind: "review_comment",
				Author:      authorLogin(cm.Author),
				AuthorIsBot: authorIsBot(cm.Author),
				Body:        cm.Body,
				ReviewPath:  path,
				ReviewLine:  line,
				URL:         cm.URL,
				CreatedAt:   cm.CreatedAt,
				UpdatedAt:   cm.UpdatedAt,
			})
		}
		if !conn.PageInfo.HasNextPage {
			break
		}
		cursor = conn.PageInfo.EndCursor
	}
	return out, nil
}

// AppendGitHubCache appends fetched items to a local JSONL cache file so full
// TreeDB rebuilds can replay without hitting the GitHub API again.
func AppendGitHubCache(cacheDir string, items []GitHubItem) error {
	if len(items) == 0 || strings.TrimSpace(cacheDir) == "" {
		return nil
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(cacheDir, "items.jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := jsoncodec.NewEncoder(&buf)
	for _, it := range items {
		if err := enc.Encode(it); err != nil {
			_ = f.Close()
			return err
		}
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// LoadGitHubCache reads the JSONL cache, deduplicating by (kind, number) with
// the latest record winning.
func LoadGitHubCache(cacheDir string) ([]GitHubItem, error) {
	path := filepath.Join(cacheDir, "items.jsonl")
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	byKey := make(map[string]GitHubItem)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var it GitHubItem
		if err := decodeGitHubItem(line, &it); err != nil {
			continue
		}
		key := fmt.Sprintf("%s:%d", it.Kind, it.Number)
		if prev, ok := byKey[key]; !ok || !it.UpdatedAt.Before(prev.UpdatedAt) {
			byKey[key] = it
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	out := make([]GitHubItem, 0, len(byKey))
	for _, it := range byKey {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Number != out[j].Number {
			return out[i].Number < out[j].Number
		}
		return out[i].Kind < out[j].Kind
	})
	return out, nil
}
