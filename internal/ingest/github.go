package ingest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const defaultGitHubGraphQLEndpoint = "https://api.github.com/graphql"

// GitHubItem represents one GitHub Issue or Pull Request together with its
// comments, reviews, review thread comments, labels, and (for PRs) changed files.
type GitHubItem struct {
	Kind         string          `json:"kind"` // "issue" or "pr"
	NodeID       string          `json:"node_id"`
	Number       int             `json:"number"`
	Title        string          `json:"title"`
	Body         string          `json:"body"`
	State        string          `json:"state"` // "open", "closed", "merged"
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
	IssuesFetched       int
	PRsFetched          int
	CommentsFetched     int
	GraphQLRequests     int
	GraphQLCostTotal    int
	RateRemaining       int
	LatestIssueAt       time.Time
	LatestPRAt          time.Time
	FromCacheOnly       bool
	OversizedEmbedTexts int
}

// GitHubClient fetches issues, PRs, reviews, and comments from the GitHub GraphQL API.
type GitHubClient struct {
	Endpoint   string
	Token      string
	HTTPClient *http.Client
	Logf       func(format string, args ...any)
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

func (c *GitHubClient) doGraphQL(ctx context.Context, query string, vars map[string]any, out any, stats *GitHubSyncStats) error {
	payload, err := json.Marshal(graphQLRequest{Query: query, Variables: vars})
	if err != nil {
		return err
	}
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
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
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden || resp.StatusCode >= 500 {
			if resp.StatusCode == http.StatusForbidden && !strings.Contains(strings.ToLower(string(body)), "rate limit") {
				return fmt.Errorf("github graphql HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
			}
			lastErr = fmt.Errorf("github graphql HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("github graphql HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}

		var env struct {
			Data   json.RawMessage `json:"data"`
			Errors []graphQLError  `json:"errors"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			lastErr = fmt.Errorf("decode github graphql envelope: %w", err)
			continue
		}
		if len(env.Errors) > 0 {
			msg := env.Errors[0].Message
			if strings.Contains(strings.ToLower(msg), "rate limit") || strings.Contains(strings.ToLower(msg), "timeout") {
				lastErr = fmt.Errorf("github graphql error: %s", msg)
				continue
			}
			return fmt.Errorf("github graphql error: %s", msg)
		}
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("decode github graphql data: %w", err)
		}
		if stats != nil {
			stats.GraphQLRequests++
		}
		return nil
	}
	return lastErr
}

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

// FetchUpdatedSince fetches all issues and PRs updated after sinceIssue / sincePR
// (zero times fetch complete history). Results are delivered to onBatch as pages arrive.
func (c *GitHubClient) FetchUpdatedSince(
	ctx context.Context,
	repoSlug string,
	sinceIssue time.Time,
	sincePR time.Time,
	onBatch func(items []GitHubItem) error,
) (GitHubSyncStats, error) {
	var stats GitHubSyncStats
	owner, name, ok := strings.Cut(strings.TrimSpace(repoSlug), "/")
	if !ok || owner == "" || name == "" {
		return stats, fmt.Errorf("invalid github repo %q (want owner/name)", repoSlug)
	}

	if err := c.fetchIssues(ctx, owner, name, sinceIssue, onBatch, &stats); err != nil {
		return stats, err
	}
	if err := c.fetchPRs(ctx, owner, name, sincePR, onBatch, &stats); err != nil {
		return stats, err
	}
	return stats, nil
}

func (c *GitHubClient) fetchIssues(ctx context.Context, owner, name string, since time.Time, onBatch func([]GitHubItem) error, stats *GitHubSyncStats) error {
	var cursor any = nil
	for {
		var resp struct {
			RateLimit  gqlRateLimit `json:"rateLimit"`
			Repository struct {
				Issues struct {
					PageInfo gqlPageInfo `json:"pageInfo"`
					Nodes    []struct {
						ID        string     `json:"id"`
						Number    int        `json:"number"`
						Title     string     `json:"title"`
						Body      string     `json:"body"`
						State     string     `json:"state"`
						URL       string     `json:"url"`
						CreatedAt time.Time  `json:"createdAt"`
						UpdatedAt time.Time  `json:"updatedAt"`
						Author    *gqlAuthor `json:"author"`
						Labels    struct {
							PageInfo gqlPageInfo `json:"pageInfo"`
							Nodes    []struct {
								Name string `json:"name"`
							} `json:"nodes"`
						} `json:"labels"`
						Comments struct {
							PageInfo gqlPageInfo      `json:"pageInfo"`
							Nodes    []gqlCommentNode `json:"nodes"`
						} `json:"comments"`
					} `json:"nodes"`
				} `json:"issues"`
			} `json:"repository"`
		}
		if err := c.doGraphQL(ctx, issuesPageQuery, map[string]any{
			"owner":  owner,
			"name":   name,
			"cursor": cursor,
		}, &resp, stats); err != nil {
			return fmt.Errorf("fetch issues page: %w", err)
		}
		stats.GraphQLCostTotal += resp.RateLimit.Cost
		stats.RateRemaining = resp.RateLimit.Remaining

		batch := make([]GitHubItem, 0, len(resp.Repository.Issues.Nodes))
		reachedWatermark := false
		for _, n := range resp.Repository.Issues.Nodes {
			if !since.IsZero() && n.UpdatedAt.Before(since.Add(-time.Second)) {
				reachedWatermark = true
				break
			}
			if n.UpdatedAt.After(stats.LatestIssueAt) {
				stats.LatestIssueAt = n.UpdatedAt
			}
			labels := make([]string, 0, len(n.Labels.Nodes))
			for _, l := range n.Labels.Nodes {
				labels = append(labels, l.Name)
			}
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
		if reachedWatermark || !resp.Repository.Issues.PageInfo.HasNextPage || resp.Repository.Issues.PageInfo.EndCursor == "" {
			break
		}
		cursor = resp.Repository.Issues.PageInfo.EndCursor
	}
	return nil
}

func (c *GitHubClient) fetchPRs(ctx context.Context, owner, name string, since time.Time, onBatch func([]GitHubItem) error, stats *GitHubSyncStats) error {
	var cursor any = nil
	for {
		var resp struct {
			RateLimit  gqlRateLimit `json:"rateLimit"`
			Repository struct {
				PullRequests struct {
					PageInfo gqlPageInfo `json:"pageInfo"`
					Nodes    []struct {
						ID        string     `json:"id"`
						Number    int        `json:"number"`
						Title     string     `json:"title"`
						Body      string     `json:"body"`
						State     string     `json:"state"`
						URL       string     `json:"url"`
						CreatedAt time.Time  `json:"createdAt"`
						UpdatedAt time.Time  `json:"updatedAt"`
						MergedAt  *time.Time `json:"mergedAt"`
						Author    *gqlAuthor `json:"author"`
						Labels    struct {
							PageInfo gqlPageInfo `json:"pageInfo"`
							Nodes    []struct {
								Name string `json:"name"`
							} `json:"nodes"`
						} `json:"labels"`
						Files struct {
							PageInfo gqlPageInfo `json:"pageInfo"`
							Nodes    []struct {
								Path string `json:"path"`
							} `json:"nodes"`
						} `json:"files"`
						Comments struct {
							PageInfo gqlPageInfo      `json:"pageInfo"`
							Nodes    []gqlCommentNode `json:"nodes"`
						} `json:"comments"`
						Reviews struct {
							PageInfo gqlPageInfo     `json:"pageInfo"`
							Nodes    []gqlReviewNode `json:"nodes"`
						} `json:"reviews"`
						ReviewThreads struct {
							PageInfo gqlPageInfo           `json:"pageInfo"`
							Nodes    []gqlReviewThreadNode `json:"nodes"`
						} `json:"reviewThreads"`
					} `json:"nodes"`
				} `json:"pullRequests"`
			} `json:"repository"`
		}
		if err := c.doGraphQL(ctx, prsPageQuery, map[string]any{
			"owner":  owner,
			"name":   name,
			"cursor": cursor,
		}, &resp, stats); err != nil {
			return fmt.Errorf("fetch prs page: %w", err)
		}
		stats.GraphQLCostTotal += resp.RateLimit.Cost
		stats.RateRemaining = resp.RateLimit.Remaining

		batch := make([]GitHubItem, 0, len(resp.Repository.PullRequests.Nodes))
		reachedWatermark := false
		for _, n := range resp.Repository.PullRequests.Nodes {
			if !since.IsZero() && n.UpdatedAt.Before(since.Add(-time.Second)) {
				reachedWatermark = true
				break
			}
			if n.UpdatedAt.After(stats.LatestPRAt) {
				stats.LatestPRAt = n.UpdatedAt
			}
			labels := make([]string, 0, len(n.Labels.Nodes))
			for _, l := range n.Labels.Nodes {
				labels = append(labels, l.Name)
			}
			if n.Labels.PageInfo.HasNextPage && n.Labels.PageInfo.EndCursor != "" {
				extraLabels, err := c.fetchMoreLabels(ctx, n.ID, n.Labels.PageInfo.EndCursor, stats)
				if err != nil {
					return err
				}
				labels = append(labels, extraLabels...)
			}
			files := make([]string, 0, len(n.Files.Nodes))
			for _, f := range n.Files.Nodes {
				files = append(files, f.Path)
			}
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
		if reachedWatermark || !resp.Repository.PullRequests.PageInfo.HasNextPage || resp.Repository.PullRequests.PageInfo.EndCursor == "" {
			break
		}
		cursor = resp.Repository.PullRequests.PageInfo.EndCursor
	}
	return nil
}

func (c *GitHubClient) fetchMoreComments(ctx context.Context, nodeID, cursor string, stats *GitHubSyncStats) ([]GitHubComment, error) {
	var out []GitHubComment
	for cursor != "" {
		var resp struct {
			RateLimit gqlRateLimit `json:"rateLimit"`
			Node      struct {
				Comments struct {
					PageInfo gqlPageInfo      `json:"pageInfo"`
					Nodes    []gqlCommentNode `json:"nodes"`
				} `json:"comments"`
			} `json:"node"`
		}
		if err := c.doGraphQL(ctx, moreIssueCommentsQuery, map[string]any{
			"id":     nodeID,
			"cursor": cursor,
		}, &resp, stats); err != nil {
			return nil, fmt.Errorf("fetch extra comments for %s: %w", nodeID, err)
		}
		stats.GraphQLCostTotal += resp.RateLimit.Cost
		stats.RateRemaining = resp.RateLimit.Remaining
		for _, cm := range resp.Node.Comments.Nodes {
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
		if !resp.Node.Comments.PageInfo.HasNextPage {
			break
		}
		cursor = resp.Node.Comments.PageInfo.EndCursor
	}
	return out, nil
}

func (c *GitHubClient) fetchMorePRFiles(ctx context.Context, prNodeID, cursor string, stats *GitHubSyncStats) ([]string, error) {
	var out []string
	for cursor != "" {
		var resp struct {
			RateLimit gqlRateLimit `json:"rateLimit"`
			Node      struct {
				Files struct {
					PageInfo gqlPageInfo `json:"pageInfo"`
					Nodes    []struct {
						Path string `json:"path"`
					} `json:"nodes"`
				} `json:"files"`
			} `json:"node"`
		}
		if err := c.doGraphQL(ctx, morePRFilesQuery, map[string]any{
			"id":     prNodeID,
			"cursor": cursor,
		}, &resp, stats); err != nil {
			return nil, fmt.Errorf("fetch extra PR files for %s: %w", prNodeID, err)
		}
		stats.GraphQLCostTotal += resp.RateLimit.Cost
		stats.RateRemaining = resp.RateLimit.Remaining
		for _, f := range resp.Node.Files.Nodes {
			if f.Path != "" {
				out = append(out, f.Path)
			}
		}
		if !resp.Node.Files.PageInfo.HasNextPage {
			break
		}
		cursor = resp.Node.Files.PageInfo.EndCursor
	}
	return out, nil
}

func (c *GitHubClient) fetchMoreLabels(ctx context.Context, nodeID, cursor string, stats *GitHubSyncStats) ([]string, error) {
	var out []string
	for cursor != "" {
		var resp struct {
			RateLimit gqlRateLimit `json:"rateLimit"`
			Node      struct {
				Labels struct {
					PageInfo gqlPageInfo `json:"pageInfo"`
					Nodes    []struct {
						Name string `json:"name"`
					} `json:"nodes"`
				} `json:"labels"`
			} `json:"node"`
		}
		if err := c.doGraphQL(ctx, moreLabelsQuery, map[string]any{
			"id":     nodeID,
			"cursor": cursor,
		}, &resp, stats); err != nil {
			return nil, fmt.Errorf("fetch extra labels for %s: %w", nodeID, err)
		}
		stats.GraphQLCostTotal += resp.RateLimit.Cost
		stats.RateRemaining = resp.RateLimit.Remaining
		for _, l := range resp.Node.Labels.Nodes {
			if l.Name != "" {
				out = append(out, l.Name)
			}
		}
		if !resp.Node.Labels.PageInfo.HasNextPage {
			break
		}
		cursor = resp.Node.Labels.PageInfo.EndCursor
	}
	return out, nil
}

func (c *GitHubClient) fetchMorePRReviews(ctx context.Context, prNodeID, cursor string, stats *GitHubSyncStats) ([]gqlReviewNode, error) {
	var out []gqlReviewNode
	for cursor != "" {
		var resp struct {
			RateLimit gqlRateLimit `json:"rateLimit"`
			Node      struct {
				Reviews struct {
					PageInfo gqlPageInfo     `json:"pageInfo"`
					Nodes    []gqlReviewNode `json:"nodes"`
				} `json:"reviews"`
			} `json:"node"`
		}
		if err := c.doGraphQL(ctx, morePRReviewsQuery, map[string]any{
			"id":     prNodeID,
			"cursor": cursor,
		}, &resp, stats); err != nil {
			return nil, fmt.Errorf("fetch extra PR reviews for %s: %w", prNodeID, err)
		}
		stats.GraphQLCostTotal += resp.RateLimit.Cost
		stats.RateRemaining = resp.RateLimit.Remaining
		out = append(out, resp.Node.Reviews.Nodes...)
		if !resp.Node.Reviews.PageInfo.HasNextPage {
			break
		}
		cursor = resp.Node.Reviews.PageInfo.EndCursor
	}
	return out, nil
}

func (c *GitHubClient) fetchMorePRReviewThreads(ctx context.Context, prNodeID, cursor string, stats *GitHubSyncStats) ([]gqlReviewThreadNode, error) {
	var out []gqlReviewThreadNode
	for cursor != "" {
		var resp struct {
			RateLimit gqlRateLimit `json:"rateLimit"`
			Node      struct {
				ReviewThreads struct {
					PageInfo gqlPageInfo           `json:"pageInfo"`
					Nodes    []gqlReviewThreadNode `json:"nodes"`
				} `json:"reviewThreads"`
			} `json:"node"`
		}
		if err := c.doGraphQL(ctx, morePRReviewThreadsQuery, map[string]any{
			"id":     prNodeID,
			"cursor": cursor,
		}, &resp, stats); err != nil {
			return nil, fmt.Errorf("fetch extra PR reviewThreads for %s: %w", prNodeID, err)
		}
		stats.GraphQLCostTotal += resp.RateLimit.Cost
		stats.RateRemaining = resp.RateLimit.Remaining
		out = append(out, resp.Node.ReviewThreads.Nodes...)
		if !resp.Node.ReviewThreads.PageInfo.HasNextPage {
			break
		}
		cursor = resp.Node.ReviewThreads.PageInfo.EndCursor
	}
	return out, nil
}

func (c *GitHubClient) fetchMoreReviewThreadComments(ctx context.Context, threadNodeID, path string, line int, cursor string, stats *GitHubSyncStats) ([]GitHubComment, error) {
	var out []GitHubComment
	for cursor != "" {
		var resp struct {
			RateLimit gqlRateLimit `json:"rateLimit"`
			Node      struct {
				Comments struct {
					PageInfo gqlPageInfo      `json:"pageInfo"`
					Nodes    []gqlCommentNode `json:"nodes"`
				} `json:"comments"`
			} `json:"node"`
		}
		if err := c.doGraphQL(ctx, moreReviewThreadCommentsQuery, map[string]any{
			"id":     threadNodeID,
			"cursor": cursor,
		}, &resp, stats); err != nil {
			return nil, fmt.Errorf("fetch extra review thread comments for %s: %w", threadNodeID, err)
		}
		stats.GraphQLCostTotal += resp.RateLimit.Cost
		stats.RateRemaining = resp.RateLimit.Remaining
		for _, cm := range resp.Node.Comments.Nodes {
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
		if !resp.Node.Comments.PageInfo.HasNextPage {
			break
		}
		cursor = resp.Node.Comments.PageInfo.EndCursor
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
	enc := json.NewEncoder(&buf)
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
		if err := json.Unmarshal(line, &it); err != nil {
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
