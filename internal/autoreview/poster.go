package autoreview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/githubauth"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// DefaultGitHubAPIBase is the default GitHub REST API origin.
	DefaultGitHubAPIBase = "https://api.github.com"

	// DefaultPosterMaxPages caps Link rel="next" pagination per endpoint during dedup checks.
	DefaultPosterMaxPages = 20

	// ReviewMarkerPrefix / ReviewMarkerSuffix delimit the hidden HTML dedup marker.
	ReviewMarkerPrefix = "<!-- treedb-code-review:v1 "
	ReviewMarkerSuffix = " -->"

	defaultGitHubHTTPTimeout = 30 * time.Second
	maxGitHubResponseBytes   = 8 * 1024 * 1024
)

// ErrUntrustedPosterIdentity is returned when GitHubPoster cannot establish a
// trusted author login (e.g. GitHub App installation token without TrustedAuthors).
// Callers must fail closed rather than treating an unknown identity as proof that
// no review exists or trusting arbitrary commenters.
var ErrUntrustedPosterIdentity = errors.New("autoreview: cannot verify trusted GitHub poster identity (configure TrustedAuthors)")

// posterMarkerLookupError marks an error returned during PostReview's
// pre-write marker deduplication lookup (before any GitHub POST write) so the
// worker applies marker-lookup retry and 404-access-probe handling cleanly.
type posterMarkerLookupError struct {
	err error
}

func (e *posterMarkerLookupError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *posterMarkerLookupError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func isPosterMarkerLookupError(err error) bool {
	var me *posterMarkerLookupError
	return errors.As(err, &me)
}

// ErrDedupPaginationExhausted is returned by HasPostedReview when the bounded
// MaxPages budget is reached while GitHub still advertises a next page.
// Callers must fail closed rather than treating an incomplete scan as proof
// that no review exists.
var ErrDedupPaginationExhausted = errors.New("autoreview: github dedup pagination limit reached before exhausting pages")

// GitHubAPIError represents a non-2xx GitHub REST API response.
type GitHubAPIError struct {
	Method         string
	URL            string
	StatusCode     int
	Message        string
	RetryAfter     string
	IsRateLimited  bool
	RateLimitReset time.Time
}

// IsGitHubRateLimitError reports whether err represents a GitHub REST API
// rate-limit response (HTTP 429 or HTTP 403 rate-limit exhaustion) or an active
// local backoff window, returning the reset deadline if known.
func IsGitHubRateLimitError(err error) (time.Time, bool) {
	var apiErr *GitHubAPIError
	if !errors.As(err, &apiErr) || apiErr == nil || !apiErr.IsRateLimited {
		return time.Time{}, false
	}
	return apiErr.RateLimitReset, true
}

func (e *GitHubAPIError) Error() string {
	if e == nil {
		return ""
	}
	base := fmt.Sprintf("autoreview: github %s %s returned HTTP %d", e.Method, e.URL, e.StatusCode)
	if e.RetryAfter != "" {
		base += fmt.Sprintf(" (retry-after=%s)", e.RetryAfter)
	}
	if strings.TrimSpace(e.Message) != "" {
		base += ": " + strings.TrimSpace(e.Message)
	}
	return base
}

// InlineReviewComment is one line-anchored comment sent in POST /pulls/{pr}/reviews.
type InlineReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

// PostRequest carries the grounded review output to format and optionally post to GitHub.
type PostRequest struct {
	Repo                   string
	PRNumber               int
	HeadSHA                string
	BaseSHA                string
	Mode                   string
	MinSeverity            string
	Runner                 string
	Model                  string
	Summary                string
	Findings               []ReviewFinding
	DiffHunks              map[string][]DiffHunk
	ReportV2               *ReviewReportV2
	PackageGraphDiff       *PackageGraphDiff
	PrimaryLanguage        string
	DeveloperPreviewNotice string
}

// PostResult reports the outcome of Poster.PostReview.
type PostResult struct {
	AlreadyPosted   bool
	ShadowOrDryRun  bool
	PostedURL       string
	GitHubReviewID  int64
	GitHubCommentID int64
	FindingsCount   int
	InlineCount     int
	ReportMarkdown  string
}

// Poster checks for existing review markers and posts formatted reviews to GitHub.
type Poster interface {
	HasPostedReview(ctx context.Context, repo string, prNumber int, headSHA string) (bool, error)
	PostReview(ctx context.Context, req PostRequest) (PostResult, error)
}

// GitHubPoster implements Poster against the GitHub REST API.
type GitHubPoster struct {
	Token                  string
	TokenResolver          func() string
	TokenProvider          func(context.Context) (string, error)
	TokenInvalidator       func(rejectedToken string)
	TrustedAuthorsProvider func(context.Context) ([]string, error)
	APIBase                string
	HTTPClient             *http.Client
	MaxPages               int
	UserAgent              string
	TrustedAuthors         []string // optional configured GitHub login(s) trusted to own dedup markers; defaults to GET /user login for Token
	QuotaGovernor          *GitHubQuotaGovernor

	mu               sync.Mutex
	resolvedLogin    string
	resolvedLoginTok string
	loginResolved    bool
	rateLimitUntil   time.Time
	nowFn            func() time.Time
	etagCache        *ETagCache
}

func (p *GitHubPoster) getETagCache() *ETagCache {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.etagCache == nil {
		p.etagCache = NewETagCache(0, 0)
	}
	return p.etagCache
}

// ReviewSeverityCounts tracks per-severity finding totals embedded inside the
// <!-- treedb-code-review:v1 {...} --> marker for machine-readable CI gates.
type ReviewSeverityCounts struct {
	Critical int `json:"critical"`
	High     int `json:"high"`
	Medium   int `json:"medium"`
	Low      int `json:"low"`
}

type reviewMarkerPayload struct {
	CommitSHA        string                `json:"commit_sha"`
	Status           string                `json:"status"`
	Findings         int                   `json:"findings"`
	BlockingFindings *int                  `json:"blocking_findings,omitempty"`
	SeverityCounts   *ReviewSeverityCounts `json:"severity_counts,omitempty"`
	ErrorClass       string                `json:"error_class,omitempty"`
	Runner           string                `json:"runner,omitempty"`
	Model            string                `json:"model,omitempty"`
}

// CountFindingsBySeverity tallies critical/high/medium/low counts across
// findings and returns the blocking count (critical + high). Unrecognized
// severity values fail closed by counting as high (blocking).
func CountFindingsBySeverity(findings []ReviewFinding) (int, ReviewSeverityCounts) {
	var counts ReviewSeverityCounts
	for _, f := range findings {
		switch normalizeFindingSeverity(f.Severity) {
		case config.AutoReviewSeverityCritical:
			counts.Critical++
		case config.AutoReviewSeverityHigh:
			counts.High++
		case config.AutoReviewSeverityMedium:
			counts.Medium++
		case config.AutoReviewSeverityLow:
			counts.Low++
		default:
			counts.High++
		}
	}
	return counts.Critical + counts.High, counts
}

// FormatReviewMarker builds the hidden HTML idempotency marker embedded in every
// posted review body and clean-review issue comment.
func FormatReviewMarker(headSHA, status string, findings int, runner, model string) string {
	if strings.TrimSpace(status) == "" {
		status = StatusCompleted
	}
	p := reviewMarkerPayload{
		CommitSHA: strings.ToLower(strings.TrimSpace(headSHA)),
		Status:    strings.ToLower(strings.TrimSpace(status)),
		Findings:  findings,
		Runner:    strings.ToLower(strings.TrimSpace(runner)),
		Model:     strings.TrimSpace(model),
	}
	raw, err := jsoncodec.Marshal(p)
	if err != nil {
		return fmt.Sprintf(`%s{"commit_sha":%q,"status":%q,"findings":%d}%s`, ReviewMarkerPrefix, p.CommitSHA, p.Status, p.Findings, ReviewMarkerSuffix)
	}
	return ReviewMarkerPrefix + string(raw) + ReviewMarkerSuffix
}

// FormatReviewMarkerWithFindings builds the hidden HTML idempotency marker
// including machine-readable blocking_findings (critical+high) and
// severity_counts breakdowns.
func FormatReviewMarkerWithFindings(headSHA, status string, findings []ReviewFinding, runner, model string) string {
	if strings.TrimSpace(status) == "" {
		status = StatusCompleted
	}
	blocking, counts := CountFindingsBySeverity(findings)
	p := reviewMarkerPayload{
		CommitSHA:        strings.ToLower(strings.TrimSpace(headSHA)),
		Status:           strings.ToLower(strings.TrimSpace(status)),
		Findings:         len(findings),
		BlockingFindings: &blocking,
		SeverityCounts:   &counts,
		Runner:           strings.ToLower(strings.TrimSpace(runner)),
		Model:            strings.TrimSpace(model),
	}
	raw, err := jsoncodec.Marshal(p)
	if err != nil {
		return fmt.Sprintf(`%s{"commit_sha":%q,"status":%q,"findings":%d,"blocking_findings":%d}%s`,
			ReviewMarkerPrefix, p.CommitSHA, p.Status, p.Findings, blocking, ReviewMarkerSuffix)
	}
	return ReviewMarkerPrefix + string(raw) + ReviewMarkerSuffix
}

// FormatReviewFailureMarker builds the hidden HTML status marker for a failed
// review attempt, including an explicit machine-readable error_class when known
// (e.g. "content_filter_refusal").
func FormatReviewFailureMarker(headSHA, errorClass, runner, model string) string {
	p := reviewMarkerPayload{
		CommitSHA:  strings.ToLower(strings.TrimSpace(headSHA)),
		Status:     StatusFailed,
		Findings:   0,
		ErrorClass: strings.ToLower(strings.TrimSpace(errorClass)),
		Runner:     strings.ToLower(strings.TrimSpace(runner)),
		Model:      strings.TrimSpace(model),
	}
	raw, err := jsoncodec.Marshal(p)
	if err != nil {
		if p.ErrorClass != "" {
			return fmt.Sprintf(`%s{"commit_sha":%q,"status":%q,"findings":0,"error_class":%q}%s`,
				ReviewMarkerPrefix, p.CommitSHA, p.Status, p.ErrorClass, ReviewMarkerSuffix)
		}
		return fmt.Sprintf(`%s{"commit_sha":%q,"status":%q,"findings":0}%s`,
			ReviewMarkerPrefix, p.CommitSHA, p.Status, ReviewMarkerSuffix)
	}
	return ReviewMarkerPrefix + string(raw) + ReviewMarkerSuffix
}

// BodyHasReviewMarkerForSHA reports whether body contains a valid
// <!-- treedb-code-review:v1 {...} --> marker matching headSHA.
func BodyHasReviewMarkerForSHA(body, headSHA string) bool {
	wantSHA := strings.ToLower(strings.TrimSpace(headSHA))
	if wantSHA == "" || body == "" {
		return false
	}
	rest := body
	for {
		idx := strings.Index(rest, ReviewMarkerPrefix)
		if idx < 0 {
			return false
		}
		after := rest[idx+len(ReviewMarkerPrefix):]
		endIdx := strings.Index(after, "-->")
		if endIdx < 0 {
			return false
		}
		payload := bytes.TrimSpace([]byte(after[:endIdx]))
		if len(payload) > 0 && payload[0] == '{' {
			var commitSHA string
			var scratch []byte
			_ = jsoncodec.DecodeObject(payload, func(key, val []byte, dt jsonparser.ValueType) error {
				if string(key) == "commit_sha" && dt == jsonparser.String {
					commitSHA, _ = jsoncodec.String(val, dt, &scratch)
				}
				return nil
			})
			if strings.EqualFold(strings.TrimSpace(commitSHA), wantSHA) {
				return true
			}
		}
		rest = after[endIdx+3:]
	}
}

// SeverityRank returns a monotonic integer severity rank (critical=4 .. low=1, unknown=0).
func SeverityRank(sev string) int {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case config.AutoReviewSeverityCritical:
		return 4
	case config.AutoReviewSeverityHigh:
		return 3
	case config.AutoReviewSeverityMedium:
		return 2
	case config.AutoReviewSeverityLow:
		return 1
	default:
		return 0
	}
}

// FilterFindingsBySeverity returns findings at or above minSeverity (default "medium").
// Unrecognized or empty severities fail closed by normalizing to "high" (blocking)
// before comparing against minSeverity so the worker, rendered review, and marker agree.
func FilterFindingsBySeverity(findings []ReviewFinding, minSeverity string) []ReviewFinding {
	if len(findings) == 0 {
		return nil
	}
	minSev := strings.ToLower(strings.TrimSpace(minSeverity))
	if minSev == "" {
		minSev = config.DefaultAutoReviewMinSeverity
	}
	minRank := SeverityRank(minSev)
	if minRank == 0 {
		minRank = SeverityRank(config.DefaultAutoReviewMinSeverity)
	}
	out := make([]ReviewFinding, 0, len(findings))
	for _, f := range findings {
		sev := normalizeFindingSeverity(f.Severity)
		if SeverityRank(sev) == 0 {
			sev = config.AutoReviewSeverityHigh
		}
		if SeverityRank(sev) >= minRank {
			f.Severity = sev
			out = append(out, f)
		}
	}
	return out
}

func githubBlobURL(repo, headSHA, filePath string, line, endLine int) string {
	slug := strings.TrimSpace(repo)
	if valid, err := config.ValidateGitHubRepoSlug(slug); err == nil {
		slug = valid
	} else {
		slug = NormalizeRepoPattern(slug)
	}
	sha := strings.ToLower(strings.TrimSpace(headSHA))
	rel := normalizeRepoRelPath(filePath)
	segs := strings.Split(rel, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	escapedPath := strings.Join(segs, "/")
	u := fmt.Sprintf("https://github.com/%s/blob/%s/%s", slug, sha, escapedPath)
	if line > 0 {
		if endLine > line {
			u += fmt.Sprintf("#L%d-L%d", line, endLine)
		} else {
			u += fmt.Sprintf("#L%d", line)
		}
	}
	return u
}

func resolveDeveloperPreviewNotice(req PostRequest) string {
	if notice := strings.TrimSpace(req.DeveloperPreviewNotice); notice != "" {
		return notice
	}
	if lang := strings.TrimSpace(req.PrimaryLanguage); lang != "" {
		return strings.TrimSpace(FormatDeveloperPreviewNotice(lang))
	}
	return ""
}

func formatEvidenceLoc(ev EvidenceRef) string {
	if ev.StartLine > 0 {
		if ev.EndLine > ev.StartLine {
			return fmt.Sprintf("%s:%d-%d", ev.Path, ev.StartLine, ev.EndLine)
		}
		return fmt.Sprintf("%s:%d", ev.Path, ev.StartLine)
	}
	return ev.Path
}

func formatEvidenceAnnotation(ev EvidenceRef) string {
	var parts []string
	if layer := strings.TrimSpace(ev.Layer); layer != "" {
		parts = append(parts, layer)
	}
	if role := strings.TrimSpace(ev.Role); role != "" {
		parts = append(parts, role)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, " · ") + ")"
}

func writeEvidenceChainMarkdown(b *strings.Builder, repo, headSHA, indent string, evidence []EvidenceRef, withLinks bool) {
	if len(evidence) == 0 {
		return
	}
	fmt.Fprintf(b, "%s**Evidence Chain:**\n", indent)
	for _, ev := range evidence {
		loc := formatEvidenceLoc(ev)
		ann := formatEvidenceAnnotation(ev)
		if withLinks && strings.TrimSpace(repo) != "" && strings.TrimSpace(headSHA) != "" {
			link := githubBlobURL(repo, headSHA, ev.Path, ev.StartLine, ev.EndLine)
			fmt.Fprintf(b, "%s- [`%s`](%s)%s\n", indent, loc, link, ann)
		} else {
			fmt.Fprintf(b, "%s- `%s`%s\n", indent, loc, ann)
		}
	}
}

func writeTestSpecMarkdown(b *strings.Builder, indent string, spec *MissingTestSpec) {
	if spec == nil {
		return
	}
	spec = normalizeMissingTestSpec(spec)
	if spec == nil {
		return
	}
	fmt.Fprintf(b, "%s**Proposed Test:**\n", indent)
	if spec.TargetFile != "" {
		fmt.Fprintf(b, "%s- **Target file:** `%s`\n", indent, spec.TargetFile)
	}
	if spec.TestName != "" {
		fmt.Fprintf(b, "%s- **Test name:** `%s`\n", indent, spec.TestName)
	}
	if spec.SetupFault != "" {
		fmt.Fprintf(b, "%s- **Setup / injected fault:** %s\n", indent, spec.SetupFault)
	}
	if spec.PredictedFailureMode != "" {
		fmt.Fprintf(b, "%s- **Predicted failure mode:** %s\n", indent, spec.PredictedFailureMode)
	}
	if spec.Assertion != "" {
		fmt.Fprintf(b, "%s- **Assertion:** %s\n", indent, spec.Assertion)
	}
}

func formatFindingMetaTags(f ReviewFinding) string {
	var parts []string
	if ep := strings.TrimSpace(f.Epistemic); ep != "" {
		parts = append(parts, fmt.Sprintf("epistemic: `%s`", ep))
	}
	if br := strings.TrimSpace(f.BlastRadius); br != "" {
		parts = append(parts, fmt.Sprintf("blast_radius: `%s`", br))
	}
	if len(parts) == 0 {
		return ""
	}
	return "_" + strings.Join(parts, " · ") + "_"
}

func writeReviewSummaryMarkdown(b *strings.Builder, req PostRequest, summary string) {
	if notice := resolveDeveloperPreviewNotice(req); notice != "" {
		b.WriteByte('\n')
		b.WriteString(notice)
		b.WriteByte('\n')
	}
	if sum := strings.TrimSpace(summary); sum != "" {
		b.WriteByte('\n')
		b.WriteString(sum)
		b.WriteByte('\n')
	}
	v2 := req.ReportV2
	if v2 == nil {
		return
	}
	if why := strings.TrimSpace(v2.WhyItMatters); why != "" {
		b.WriteString("\n### Why It Matters\n\n")
		b.WriteString(why)
		b.WriteByte('\n')
	}
	if impact := strings.TrimSpace(v2.OperationalRecoveryImpact); impact != "" {
		b.WriteString("\n### Operational / Recovery Impact\n\n")
		b.WriteString(impact)
		b.WriteByte('\n')
	}
	if len(v2.ClaimAudit) > 0 {
		b.WriteString("\n### Broken/Conditional PR Claims\n\n")
		for _, item := range v2.ClaimAudit {
			claim := strings.TrimSpace(item.Claim)
			if claim == "" {
				continue
			}
			status := strings.ToUpper(strings.TrimSpace(item.Status))
			if status != "" {
				fmt.Fprintf(b, "- **[%s]** %s\n", status, claim)
			} else {
				fmt.Fprintf(b, "- %s\n", claim)
			}
			if detail := strings.TrimSpace(item.Detail); detail != "" {
				fmt.Fprintf(b, "  %s\n", strings.ReplaceAll(detail, "\n", "\n  "))
			}
			if len(item.Evidence) > 0 {
				writeEvidenceChainMarkdown(b, req.Repo, req.HeadSHA, "  ", item.Evidence, true)
			}
		}
	}
	if spots := trimNonEmptyStrings(v2.PRCIBlindSpots); len(spots) > 0 {
		b.WriteString("\n### PR-CI Blind Spots\n\n")
		for _, s := range spots {
			fmt.Fprintf(b, "- %s\n", s)
		}
	}
	if bounds := trimNonEmptyStrings(v2.CheckedBoundaries); len(bounds) > 0 {
		b.WriteString("\n### Checked Boundaries\n\n")
		for _, s := range bounds {
			fmt.Fprintf(b, "- %s\n", s)
		}
	}
}

func formatFindingMarkdownItem(repo, headSHA string, f ReviewFinding) string {
	var b strings.Builder
	sev := strings.ToUpper(normalizeFindingSeverity(f.Severity))
	if sev == "" {
		sev = "MEDIUM"
	}
	badge := sev
	if kind := strings.TrimSpace(f.FindingKind); kind != "" && !strings.EqualFold(kind, FindingKindDefect) {
		badge = fmt.Sprintf("%s · %s", sev, strings.ToLower(kind))
	}
	link := githubBlobURL(repo, headSHA, f.Path, f.Line, f.EndLine)
	loc := f.Path
	if f.Line > 0 {
		if f.EndLine > f.Line {
			loc = fmt.Sprintf("%s:%d-%d", f.Path, f.Line, f.EndLine)
		} else {
			loc = fmt.Sprintf("%s:%d", f.Path, f.Line)
		}
	}
	title := strings.TrimSpace(f.Title)
	if title == "" {
		title = "Finding"
	}
	fmt.Fprintf(&b, "- **[%s]** %s — [`%s`](%s)\n", badge, title, loc, link)
	if meta := formatFindingMetaTags(f); meta != "" {
		fmt.Fprintf(&b, "  %s\n", meta)
	}
	if body := strings.TrimSpace(f.Body); body != "" {
		fmt.Fprintf(&b, "  %s\n", strings.ReplaceAll(body, "\n", "\n  "))
	}
	if len(f.Evidence) > 0 {
		writeEvidenceChainMarkdown(&b, repo, headSHA, "  ", f.Evidence, true)
	}
	if f.TestSpec != nil {
		writeTestSpecMarkdown(&b, "  ", f.TestSpec)
	}
	if sug := strings.TrimSpace(f.Suggestion); sug != "" {
		fmt.Fprintf(&b, "  **Suggestion:** %s\n", strings.ReplaceAll(sug, "\n", "\n  "))
	}
	return b.String()
}

func formatInlineFindingBody(f ReviewFinding) string {
	var b strings.Builder
	sev := strings.ToUpper(normalizeFindingSeverity(f.Severity))
	if sev == "" {
		sev = "MEDIUM"
	}
	badgeParts := []string{sev}
	if cat := strings.TrimSpace(f.Category); cat != "" {
		badgeParts = append(badgeParts, cat)
	}
	if kind := strings.TrimSpace(f.FindingKind); kind != "" && !strings.EqualFold(kind, FindingKindDefect) {
		badgeParts = append(badgeParts, strings.ToLower(kind))
	}
	fmt.Fprintf(&b, "**[%s]**", strings.Join(badgeParts, " · "))
	if title := strings.TrimSpace(f.Title); title != "" {
		fmt.Fprintf(&b, " %s", title)
	}
	if f.EndLine > f.Line && f.Line > 0 {
		fmt.Fprintf(&b, " _(lines %d-%d)_", f.Line, f.EndLine)
	}
	if meta := formatFindingMetaTags(f); meta != "" {
		b.WriteString("\n\n")
		b.WriteString(meta)
	}
	if body := strings.TrimSpace(f.Body); body != "" {
		b.WriteString("\n\n")
		b.WriteString(body)
	}
	if len(f.Evidence) > 0 {
		b.WriteString("\n\n")
		writeEvidenceChainMarkdown(&b, "", "", "", f.Evidence, false)
	}
	if f.TestSpec != nil {
		b.WriteString("\n\n")
		writeTestSpecMarkdown(&b, "", f.TestSpec)
	}
	if sug := strings.TrimSpace(f.Suggestion); sug != "" {
		b.WriteString("\n\n**Suggestion:**\n")
		b.WriteString(sug)
	}
	return b.String()
}

// FormatReviewComment filters findings by min_severity, caps
// missing_boundary_test findings to MaxMissingBoundaryTestFindings, splits
// in-hunk inline comments (NewCount > 0) from pure-deletion/untouched-caller
// cross-file findings, and renders the markdown body with the embedded dedup
// marker.
func FormatReviewComment(req PostRequest) (string, []InlineReviewComment, []ReviewFinding) {
	summary := req.Summary
	if strings.TrimSpace(summary) == "" && req.ReportV2 != nil {
		summary = req.ReportV2.Summary
	}
	rawFindings := req.Findings
	if len(rawFindings) == 0 && req.ReportV2 != nil && len(req.ReportV2.Findings) > 0 {
		rawFindings = req.ReportV2.Findings
	}
	filtered := FilterFindingsBySeverity(rawFindings, req.MinSeverity)
	filtered, _ = capMissingBoundaryTests(filtered, MaxMissingBoundaryTestFindings)
	blockingCount, _ := CountFindingsBySeverity(filtered)
	nonBlockingCount := len(filtered) - blockingCount
	marker := FormatReviewMarkerWithFindings(req.HeadSHA, StatusCompleted, filtered, req.Runner, req.Model)

	if len(filtered) == 0 {
		var b strings.Builder
		b.WriteString("## TreeDB Automated Code Review\n\n")
		fmt.Fprintf(&b, "No actionable issues found at `%s`.\n", shortSHA(req.HeadSHA))
		writeReviewSummaryMarkdown(&b, req, summary)
		if mermaid := RenderMermaidArchitectureDiff(req.PackageGraphDiff, nil); mermaid != "" {
			b.WriteByte('\n')
			b.WriteString(mermaid)
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
		b.WriteString(marker)
		return b.String(), nil, nil
	}

	inline := make([]InlineReviewComment, 0, len(filtered))
	bodyOnly := make([]ReviewFinding, 0)
	for i := range filtered {
		f := &filtered[i]
		inHunk := false
		if req.DiffHunks != nil {
			inHunk = IsLineInDiffHunk(req.DiffHunks, f.Path, f.Line)
		} else {
			inHunk = f.Line > 0 && f.InDiffHunk
		}
		f.InDiffHunk = inHunk
		if inHunk && f.Line > 0 {
			inline = append(inline, InlineReviewComment{
				Path: f.Path,
				Line: f.Line,
				Side: "RIGHT",
				Body: formatInlineFindingBody(*f),
			})
		} else {
			bodyOnly = append(bodyOnly, *f)
		}
	}

	var b strings.Builder
	b.WriteString("## TreeDB Automated Code Review\n\n")
	fmt.Fprintf(&b, "Reviewed commit `%s` — found **%d** actionable finding(s) (**%d** blocking [CRITICAL/HIGH], **%d** non-blocking [MEDIUM/LOW]; %d inline, %d cross-file/body).\n",
		shortSHA(req.HeadSHA), len(filtered), blockingCount, nonBlockingCount, len(inline), len(bodyOnly))
	writeReviewSummaryMarkdown(&b, req, summary)
	if mermaid := RenderMermaidArchitectureDiff(req.PackageGraphDiff, filtered); mermaid != "" {
		b.WriteByte('\n')
		b.WriteString(mermaid)
		b.WriteByte('\n')
	}
	if len(bodyOnly) > 0 {
		b.WriteString("\n### Cross-File Blast-Radius Findings\n\n")
		for _, f := range bodyOnly {
			b.WriteString(formatFindingMarkdownItem(req.Repo, req.HeadSHA, f))
		}
	}
	b.WriteByte('\n')
	b.WriteString(marker)
	return b.String(), inline, filtered
}

// formatAllFindingsInBody renders all filtered findings into a single review body
// (used as the single HTTP 422 retry fallback when GitHub rejects inline anchors).
func formatAllFindingsInBody(req PostRequest, filtered []ReviewFinding) string {
	summary := req.Summary
	if strings.TrimSpace(summary) == "" && req.ReportV2 != nil {
		summary = req.ReportV2.Summary
	}
	blockingCount, _ := CountFindingsBySeverity(filtered)
	nonBlockingCount := len(filtered) - blockingCount
	marker := FormatReviewMarkerWithFindings(req.HeadSHA, StatusCompleted, filtered, req.Runner, req.Model)
	var b strings.Builder
	b.WriteString("## TreeDB Automated Code Review\n\n")
	fmt.Fprintf(&b, "Reviewed commit `%s` — found **%d** actionable finding(s) (**%d** blocking [CRITICAL/HIGH], **%d** non-blocking [MEDIUM/LOW]).\n",
		shortSHA(req.HeadSHA), len(filtered), blockingCount, nonBlockingCount)
	writeReviewSummaryMarkdown(&b, req, summary)
	if mermaid := RenderMermaidArchitectureDiff(req.PackageGraphDiff, filtered); mermaid != "" {
		b.WriteByte('\n')
		b.WriteString(mermaid)
		b.WriteByte('\n')
	}
	if len(filtered) > 0 {
		b.WriteString("\n### Findings\n\n")
		for _, f := range filtered {
			b.WriteString(formatFindingMarkdownItem(req.Repo, req.HeadSHA, f))
		}
	}
	b.WriteByte('\n')
	b.WriteString(marker)
	return b.String()
}

func (p *GitHubPoster) apiBase() string {
	base := strings.TrimRight(strings.TrimSpace(p.APIBase), "/")
	if base == "" {
		return DefaultGitHubAPIBase
	}
	return base
}

func (p *GitHubPoster) httpClient() *http.Client {
	if p != nil && p.HTTPClient != nil {
		return p.HTTPClient
	}
	return &http.Client{Timeout: defaultGitHubHTTPTimeout}
}

func (p *GitHubPoster) maxPages() int {
	if p != nil && p.MaxPages > 0 {
		return p.MaxPages
	}
	return DefaultPosterMaxPages
}

func (p *GitHubPoster) userAgent() string {
	if p != nil && strings.TrimSpace(p.UserAgent) != "" {
		return strings.TrimSpace(p.UserAgent)
	}
	return "treedb-repo-mcp-autoreview"
}

func (p *GitHubPoster) resolveToken(ctx context.Context) (string, error) {
	if p == nil {
		return "", nil
	}
	if p.TokenProvider != nil {
		tok, err := p.TokenProvider(ctx)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(tok), nil
	}
	if p.TokenResolver != nil {
		return strings.TrimSpace(p.TokenResolver()), nil
	}
	return strings.TrimSpace(p.Token), nil
}

func (p *GitHubPoster) newRequest(ctx context.Context, method, rawURL string, body []byte, token string) (*http.Request, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", p.userAgent())
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tok := strings.TrimSpace(token); tok != "" {
		if req.URL == nil || !strings.EqualFold(req.URL.Scheme, "https") {
			return nil, fmt.Errorf("autoreview: refusing to transmit GitHub token over non-HTTPS URL %q", sanitizeURLForErr(rawURL))
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return req, nil
}

func (p *GitHubPoster) clientForRequest(hasToken bool) *http.Client {
	base := p.httpClient()
	originU, originErr := url.Parse(p.apiBase())
	copied := *base
	origCheck := base.CheckRedirect
	copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		target := ""
		if req.URL != nil {
			target = sanitizeURLForErr(req.URL.String())
		}
		if hasToken && (req.URL == nil || !strings.EqualFold(req.URL.Scheme, "https")) {
			return fmt.Errorf("autoreview: refusing to follow non-HTTPS redirect to %q with GitHub token", target)
		}
		// Never follow redirects off the configured API origin (prevents 307/308
		// POST redirects from resending review bodies or tokens to unchecked origins).
		if originErr != nil || req.URL == nil ||
			!strings.EqualFold(req.URL.Scheme, originU.Scheme) ||
			!strings.EqualFold(req.URL.Host, originU.Host) {
			return fmt.Errorf("autoreview: refusing to follow cross-origin redirect to %q", target)
		}
		// Never follow redirects for POST requests (prevents 307/308 replays at
		// different paths and 301/302/303 method downgrades to GET).
		if len(via) > 0 && strings.EqualFold(via[0].Method, http.MethodPost) {
			return fmt.Errorf("autoreview: refusing to follow redirect for POST request to %q", target)
		}
		if origCheck != nil {
			return origCheck(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &copied
}

const (
	minRateLimitBackoff = 15 * time.Second
	maxRateLimitBackoff = 65 * time.Minute
	defaultRateLimitGap = 60 * time.Second
)

func (p *GitHubPoster) now() time.Time {
	if p != nil && p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

func (p *GitHubPoster) activeRateLimitUntil() (time.Time, bool) {
	if p == nil {
		return time.Time{}, false
	}
	now := p.now()
	p.mu.Lock()
	until := p.rateLimitUntil
	gov := p.QuotaGovernor
	p.mu.Unlock()
	if gov != nil {
		if govUntil, limited := gov.BackoffUntil(); limited && govUntil.After(until) {
			until = govUntil
		}
	}
	if !until.IsZero() && now.Before(until) {
		return until, true
	}
	return time.Time{}, false
}

func parseGitHubRateLimitReset(now time.Time, hdr http.Header) time.Time {
	if hdr != nil {
		if ra := strings.TrimSpace(hdr.Get("Retry-After")); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
				return clampRateLimitUntil(now, now.Add(time.Duration(secs)*time.Second))
			}
			if t, err := http.ParseTime(ra); err == nil && t.After(now) {
				return clampRateLimitUntil(now, t)
			}
		}
		if rs := strings.TrimSpace(hdr.Get("X-RateLimit-Reset")); rs != "" {
			if epoch, err := strconv.ParseInt(rs, 10, 64); err == nil && epoch > 0 {
				return clampRateLimitUntil(now, time.Unix(epoch, 0).Add(2*time.Second))
			}
		}
	}
	return now.Add(defaultRateLimitGap)
}

func clampRateLimitUntil(now, candidate time.Time) time.Time {
	if candidate.Before(now.Add(minRateLimitBackoff)) {
		return now.Add(minRateLimitBackoff)
	}
	if candidate.After(now.Add(maxRateLimitBackoff)) {
		return now.Add(maxRateLimitBackoff)
	}
	return candidate
}

func isRateLimitResponse(status int, hdr http.Header, msg string) bool {
	if status == http.StatusTooManyRequests {
		return true
	}
	if status != http.StatusForbidden {
		return false
	}
	if hdr != nil {
		if strings.TrimSpace(hdr.Get("X-RateLimit-Remaining")) == "0" {
			return true
		}
		if strings.TrimSpace(hdr.Get("Retry-After")) != "" {
			return true
		}
	}
	low := strings.ToLower(msg)
	return strings.Contains(low, "rate limit") || strings.Contains(low, "secondary rate") || strings.Contains(low, "abuse detection")
}

func (p *GitHubPoster) recordRateLimit(until time.Time) {
	if p == nil || until.IsZero() {
		return
	}
	p.mu.Lock()
	if until.After(p.rateLimitUntil) {
		p.rateLimitUntil = until
	}
	p.mu.Unlock()
}

func (p *GitHubPoster) observeTokenExchangeBackoff(err error) {
	if p == nil || err == nil {
		return
	}
	var texErr *githubauth.TokenExchangeError
	if !errors.As(err, &texErr) || texErr == nil {
		return
	}
	if !texErr.RateLimited && texErr.StatusCode != http.StatusTooManyRequests {
		return
	}
	until := parseGitHubRateLimitReset(p.now(), tokenExchangeRateLimitHeader(texErr))
	if p.QuotaGovernor != nil {
		if govUntil, limited := ObserveTokenExchangeRateLimit(p.QuotaGovernor, texErr); limited && govUntil.After(until) {
			until = govUntil
		}
	}
	p.recordRateLimit(until)
}

func (p *GitHubPoster) doJSON(ctx context.Context, method, rawURL string, payload []byte) ([]byte, http.Header, int, error) {
	body, hdr, status, _, err := p.doJSONWithToken(ctx, method, rawURL, payload, "")
	return body, hdr, status, err
}

func (p *GitHubPoster) doJSONWithToken(ctx context.Context, method, rawURL string, payload []byte, initialToken string) ([]byte, http.Header, int, string, error) {
	var (
		retriedAuthRefresh bool
		prevRejectedToken  string
	)
	for {
		if until, limited := p.activeRateLimitUntil(); limited {
			return nil, nil, http.StatusTooManyRequests, "", &GitHubAPIError{
				Method:         method,
				URL:            sanitizeURLForErr(rawURL),
				StatusCode:     http.StatusTooManyRequests,
				IsRateLimited:  true,
				RateLimitReset: until,
				Message:        fmt.Sprintf("github REST rate limit backoff active until %s", until.UTC().Format(time.RFC3339)),
			}
		}
		var (
			tok string
			err error
		)
		if !retriedAuthRefresh && strings.TrimSpace(initialToken) != "" {
			tok = strings.TrimSpace(initialToken)
		} else {
			tok, err = p.resolveToken(ctx)
			if err != nil {
				p.observeTokenExchangeBackoff(err)
				return nil, nil, 0, "", fmt.Errorf("autoreview: resolve github token: %w", err)
			}
		}
		if retriedAuthRefresh && (tok == "" || tok == prevRejectedToken) {
			return nil, nil, http.StatusUnauthorized, tok, &GitHubAPIError{
				Method:     method,
				URL:        sanitizeURLForErr(rawURL),
				StatusCode: http.StatusUnauthorized,
				Message:    "refreshed GitHub token unavailable or unchanged",
			}
		}
		req, err := p.newRequest(ctx, method, rawURL, payload, tok)
		if err != nil {
			return nil, nil, 0, tok, err
		}
		var cachedBody []byte
		var cachedLink string
		var hasCachedETag bool
		if method == http.MethodGet {
			if etag, link, body, ok := p.getETagCache().GetWithLink(tok, rawURL); ok {
				req.Header.Set("If-None-Match", etag)
				cachedLink = link
				cachedBody = body
				hasCachedETag = true
			}
		}
		hasToken := tok != ""
		resp, err := p.clientForRequest(hasToken).Do(req)
		if err != nil {
			return nil, nil, 0, tok, fmt.Errorf("autoreview: github %s %s: %w", method, sanitizeURLForErr(rawURL), err)
		}
		if resp.Request != nil && resp.Request.Method != method {
			_ = resp.Body.Close()
			return nil, resp.Header, resp.StatusCode, tok, fmt.Errorf("autoreview: github %s %s was redirected to %s", method, sanitizeURLForErr(rawURL), resp.Request.Method)
		}

		if resp.StatusCode == http.StatusUnauthorized && method == http.MethodGet &&
			tok != "" && p.TokenProvider != nil && p.TokenInvalidator != nil && !retriedAuthRefresh {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			p.TokenInvalidator(tok)
			prevRejectedToken = tok
			retriedAuthRefresh = true
			continue
		}

		if p.QuotaGovernor != nil {
			p.QuotaGovernor.Observe(resp.StatusCode, resp.Header, "")
		}
		if resp.StatusCode == http.StatusNotModified && hasCachedETag {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			hdr := resp.Header.Clone()
			if hdr == nil {
				hdr = make(http.Header)
			}
			if hdr.Get("Link") == "" && cachedLink != "" {
				hdr.Set("Link", cachedLink)
			}
			return cachedBody, hdr, http.StatusOK, tok, nil
		}

		respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxGitHubResponseBytes))
		_ = resp.Body.Close()
		if err != nil {
			return nil, resp.Header, resp.StatusCode, tok, fmt.Errorf("autoreview: read github response: %w", err)
		}
		if method == http.MethodGet && resp.StatusCode == http.StatusOK {
			if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" {
				p.getETagCache().PutWithLink(tok, rawURL, etag, resp.Header.Get("Link"), respBody)
			}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			msg := extractGitHubErrorMessage(respBody)
			apiErr := &GitHubAPIError{
				Method:     method,
				URL:        sanitizeURLForErr(rawURL),
				StatusCode: resp.StatusCode,
				Message:    msg,
				RetryAfter: strings.TrimSpace(resp.Header.Get("Retry-After")),
			}
			if p.QuotaGovernor != nil {
				p.QuotaGovernor.Observe(resp.StatusCode, resp.Header, msg)
			}
			if isRateLimitResponse(resp.StatusCode, resp.Header, msg) {
				until := parseGitHubRateLimitReset(p.now(), resp.Header)
				p.recordRateLimit(until)
				apiErr.IsRateLimited = true
				apiErr.RateLimitReset = until
			}
			return respBody, resp.Header, resp.StatusCode, tok, apiErr
		}
		return respBody, resp.Header, resp.StatusCode, tok, nil
	}
}

func sanitizeURLForErr(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	u.User = nil
	return u.String()
}

func extractGitHubErrorMessage(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '{' {
		var msg string
		var scratch []byte
		_ = jsoncodec.DecodeObject(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
			if string(key) == "message" && dt == jsonparser.String {
				msg, _ = jsoncodec.String(val, dt, &scratch)
			}
			return nil
		})
		if msg != "" {
			return msg
		}
	}
	return truncateErrSnippet(string(trimmed), 256)
}

func parseLinkNext(linkHeader, baseOrigin string) string {
	if strings.TrimSpace(linkHeader) == "" {
		return ""
	}
	baseU, baseErr := url.Parse(baseOrigin)
	for _, part := range strings.Split(linkHeader, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		sections := strings.Split(part, ";")
		if len(sections) < 2 {
			continue
		}
		rawTarget := strings.TrimSpace(sections[0])
		if len(rawTarget) < 2 || rawTarget[0] != '<' || rawTarget[len(rawTarget)-1] != '>' {
			continue
		}
		isNext := false
		for _, param := range sections[1:] {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if !ok {
				continue
			}
			if strings.EqualFold(strings.TrimSpace(k), "rel") {
				v = strings.Trim(strings.TrimSpace(v), `"`)
				if v == "next" {
					isNext = true
					break
				}
			}
		}
		if !isNext {
			continue
		}
		nextURL := strings.TrimSpace(rawTarget[1 : len(rawTarget)-1])
		nextU, err := url.Parse(nextURL)
		if err != nil || baseErr != nil {
			continue
		}
		if !nextU.IsAbs() {
			nextU = baseU.ResolveReference(nextU)
		}
		// Never forward Authorization header to a different origin.
		if !strings.EqualFold(nextU.Scheme, baseU.Scheme) || !strings.EqualFold(nextU.Host, baseU.Host) {
			continue
		}
		return nextU.String()
	}
	return ""
}

func (p *GitHubPoster) resolveTrustedAuthors(ctx context.Context, baseOrigin string) (map[string]struct{}, error) {
	authors, _, _, err := p.resolveTrustedAuthorsWithToken(ctx, baseOrigin, "")
	return authors, err
}

func (p *GitHubPoster) resolveTrustedAuthorsWithToken(ctx context.Context, baseOrigin, pinnedTok string) (map[string]struct{}, string, bool, error) {
	resolvePinned := func(backoffPath string) (string, error) {
		if tok := strings.TrimSpace(pinnedTok); tok != "" {
			return tok, nil
		}
		if p.TokenProvider != nil {
			if until, limited := p.activeRateLimitUntil(); limited {
				return "", &GitHubAPIError{
					Method:         http.MethodGet,
					URL:            sanitizeURLForErr(baseOrigin + backoffPath),
					StatusCode:     http.StatusTooManyRequests,
					IsRateLimited:  true,
					RateLimitReset: until,
					Message:        fmt.Sprintf("github REST rate limit backoff active until %s", until.UTC().Format(time.RFC3339)),
				}
			}
		}
		tok, tokErr := p.resolveToken(ctx)
		if tokErr != nil {
			p.observeTokenExchangeBackoff(tokErr)
			return "", fmt.Errorf("autoreview: resolve github token: %w", tokErr)
		}
		return tok, nil
	}

	if len(p.TrustedAuthors) > 0 {
		set := make(map[string]struct{}, len(p.TrustedAuthors))
		for _, a := range p.TrustedAuthors {
			if norm := strings.ToLower(strings.TrimSpace(a)); norm != "" {
				set[norm] = struct{}{}
			}
		}
		if len(set) > 0 {
			tok, tokErr := resolvePinned("/app")
			if tokErr != nil {
				return nil, "", false, tokErr
			}
			if tok == "" && (p.TokenProvider != nil || p.TokenResolver != nil) {
				return nil, "", false, &githubauth.TokenExchangeError{
					Endpoint:   "github token lookup",
					StatusCode: http.StatusUnauthorized,
					Body:       "github token unavailable for poster request",
				}
			}
			return set, tok, false, nil
		}
	}
	if p.TrustedAuthorsProvider != nil {
		if until, limited := p.activeRateLimitUntil(); limited {
			return nil, "", false, &GitHubAPIError{
				Method:         http.MethodGet,
				URL:            sanitizeURLForErr(baseOrigin + "/app"),
				StatusCode:     http.StatusTooManyRequests,
				IsRateLimited:  true,
				RateLimitReset: until,
				Message:        fmt.Sprintf("github REST rate limit backoff active until %s", until.UTC().Format(time.RFC3339)),
			}
		}
		authors, err := p.TrustedAuthorsProvider(ctx)
		if err != nil {
			p.observeTokenExchangeBackoff(err)
			return nil, "", false, fmt.Errorf("%w: %w", ErrUntrustedPosterIdentity, err)
		}
		set := make(map[string]struct{}, len(authors))
		for _, author := range authors {
			if norm := strings.ToLower(strings.TrimSpace(author)); norm != "" {
				set[norm] = struct{}{}
			}
		}
		if len(set) == 0 {
			return nil, "", false, fmt.Errorf("%w: trusted authors provider returned empty list", ErrUntrustedPosterIdentity)
		}
		tok, tokErr := resolvePinned("/app")
		if tokErr != nil {
			return nil, "", false, tokErr
		}
		if tok == "" && (p.TokenProvider != nil || p.TokenResolver != nil) {
			return nil, "", false, &githubauth.TokenExchangeError{
				Endpoint:   "github token lookup",
				StatusCode: http.StatusUnauthorized,
				Body:       "github token unavailable for poster request",
			}
		}
		return set, tok, false, nil
	}

	authTok, tokErr := resolvePinned("/user")
	if tokErr != nil {
		return nil, "", true, tokErr
	}
	if authTok == "" {
		// When a dynamic token provider or resolver is configured, an empty
		// token indicates missing/logged-out credentials rather than a static
		// misconfiguration — surface a typed 401 token error so the worker
		// parks the review until credentials recover instead of discarding it.
		if p.TokenProvider != nil || p.TokenResolver != nil {
			return nil, "", true, &githubauth.TokenExchangeError{
				Endpoint:   "github token lookup",
				StatusCode: http.StatusUnauthorized,
				Body:       "github token unavailable for poster identity lookup",
			}
		}
		return nil, "", true, ErrUntrustedPosterIdentity
	}

	p.mu.Lock()
	if p.loginResolved && p.resolvedLoginTok == authTok {
		login := p.resolvedLogin
		p.mu.Unlock()
		if login == "" {
			return nil, "", true, ErrUntrustedPosterIdentity
		}
		return map[string]struct{}{login: {}}, authTok, true, nil
	}
	p.mu.Unlock()

	raw, _, statusCode, usedTok, err := p.doJSONWithToken(ctx, http.MethodGet, baseOrigin+"/user", nil, authTok)
	if err != nil {
		// GitHub App installation tokens cannot call GET /user (non-rate-limited HTTP 403).
		// Preserve rate-limited 403 responses so the worker defers until reset instead of
		// discarding the queued review; fail closed in all cases.
		var apiErr *GitHubAPIError
		if statusCode == http.StatusForbidden && errors.As(err, &apiErr) && !apiErr.IsRateLimited {
			return nil, "", true, fmt.Errorf("%w: %w", ErrUntrustedPosterIdentity, err)
		}
		return nil, "", true, err
	}

	var login string
	var scratch []byte
	_ = jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "login" && dt == jsonparser.String {
			login, _ = jsoncodec.String(val, dt, &scratch)
		}
		return nil
	})
	norm := strings.ToLower(strings.TrimSpace(login))
	if norm == "" {
		return nil, "", true, fmt.Errorf("%w: GET /user returned empty login", ErrUntrustedPosterIdentity)
	}

	if usedTok == "" {
		usedTok = authTok
	}
	p.mu.Lock()
	p.resolvedLogin = norm
	p.resolvedLoginTok = usedTok
	p.loginResolved = true
	p.mu.Unlock()

	return map[string]struct{}{norm: {}}, usedTok, true, nil
}

// HasPostedReview paginates both GET /issues/{pr}/comments?per_page=100 AND
// GET /pulls/{pr}/reviews?per_page=100 (following Link: rel="next" up to
// MaxPages, default 20) and returns true ONLY if an item authored by a trusted
// reviewing identity carries the exact headSHA treedb-code-review:v1 marker.
func (p *GitHubPoster) HasPostedReview(ctx context.Context, repo string, prNumber int, headSHA string) (bool, error) {
	found, _, err := p.hasPostedReviewWithToken(ctx, repo, prNumber, headSHA, "")
	return found, err
}

func (p *GitHubPoster) hasPostedReviewWithToken(ctx context.Context, repo string, prNumber int, headSHA, initialTok string) (bool, string, error) {
	if p == nil {
		return false, "", errors.New("autoreview: nil GitHubPoster")
	}
	slug, err := config.ValidateGitHubRepoSlug(repo)
	if err != nil {
		return false, "", fmt.Errorf("autoreview: %w", err)
	}
	if prNumber <= 0 {
		return false, "", fmt.Errorf("autoreview: pr_number must be > 0, got %d", prNumber)
	}
	headNorm, err := normalizeCommitSHA("head_sha", headSHA)
	if err != nil {
		return false, "", err
	}

	base := p.apiBase()
	endpoints := []string{
		fmt.Sprintf("%s/repos/%s/issues/%d/comments?per_page=100", base, slug, prNumber),
		fmt.Sprintf("%s/repos/%s/pulls/%d/reviews?per_page=100", base, slug, prNumber),
	}
	pinnedTok := strings.TrimSpace(initialTok)

	for attempt := 0; attempt < 2; attempt++ {
		trustedAuthors, authTok, usesTokenIdentity, err := p.resolveTrustedAuthorsWithToken(ctx, base, pinnedTok)
		if err != nil {
			return false, "", err
		}
		if len(trustedAuthors) == 0 {
			return false, "", ErrUntrustedPosterIdentity
		}
		pinnedTok = authTok
		restarted := false
		for _, startURL := range endpoints {
			found, scanTok, tokenChanged, err := p.scanPaginatedEndpointForMarkerWithToken(ctx, startURL, base, headNorm, trustedAuthors, pinnedTok, usesTokenIdentity)
			if err != nil {
				return false, "", err
			}
			if tokenChanged {
				pinnedTok = scanTok
				restarted = true
				break
			}
			if scanTok != "" {
				pinnedTok = scanTok
			}
			if found {
				return true, pinnedTok, nil
			}
		}
		if !restarted {
			return false, pinnedTok, nil
		}
	}
	return false, "", &githubauth.TokenExchangeError{
		Endpoint:   "/user",
		StatusCode: http.StatusServiceUnavailable,
		Body:       "token identity changed repeatedly during duplicate check",
	}
}

func (p *GitHubPoster) scanPaginatedEndpointForMarkerWithToken(ctx context.Context, startURL, baseOrigin, headNorm string, trustedAuthors map[string]struct{}, initialTok string, stopOnTokenChange bool) (bool, string, bool, error) {
	nextURL := startURL
	maxPages := p.maxPages()
	curTok := strings.TrimSpace(initialTok)
	for page := 0; page < maxPages && nextURL != ""; page++ {
		raw, hdr, _, usedTok, err := p.doJSONWithToken(ctx, http.MethodGet, nextURL, nil, curTok)
		if err != nil {
			return false, usedTok, false, err
		}
		if usedTok != "" && curTok != "" && usedTok != curTok {
			curTok = usedTok
			if stopOnTokenChange {
				// Stop BEFORE interpreting body or Link header so caller resolves
				// the refreshed token's /user login and restarts from page 1.
				return false, curTok, true, nil
			}
		} else if usedTok != "" {
			curTok = usedTok
		}
		matched := false
		var scratch []byte
		if dErr := jsoncodec.DecodeArray(raw, func(elem []byte, dt jsonparser.ValueType) error {
			if matched || dt != jsonparser.Object {
				return nil
			}
			var body, authorLogin string
			_ = jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
				switch string(k) {
				case "body":
					if vdt == jsonparser.String {
						body, _ = jsoncodec.String(v, vdt, &scratch)
					}
				case "user":
					if vdt == jsonparser.Object {
						_ = jsoncodec.DecodeObject(v, func(uk, uv []byte, udt jsonparser.ValueType) error {
							if string(uk) == "login" && udt == jsonparser.String {
								authorLogin, _ = jsoncodec.String(uv, udt, &scratch)
							}
							return nil
						})
					}
				}
				return nil
			})
			normAuthor := strings.ToLower(strings.TrimSpace(authorLogin))
			if _, trusted := trustedAuthors[normAuthor]; trusted && BodyHasReviewMarkerForSHA(body, headNorm) {
				matched = true
			}
			return nil
		}); dErr != nil {
			return false, curTok, false, fmt.Errorf("autoreview: decode github list response: %w", dErr)
		}
		if matched {
			return true, curTok, false, nil
		}
		nextURL = parseLinkNext(hdr.Get("Link"), baseOrigin)
	}
	if nextURL != "" {
		return false, curTok, false, fmt.Errorf("%w: %s (max_pages=%d)", ErrDedupPaginationExhausted, sanitizeURLForErr(startURL), maxPages)
	}
	return false, curTok, false, nil
}

type githubIssueCommentRequest struct {
	Body string `json:"body"`
}

type githubCreateReviewRequest struct {
	CommitID string                `json:"commit_id"`
	Body     string                `json:"body"`
	Event    string                `json:"event"`
	Comments []InlineReviewComment `json:"comments,omitempty"`
}

func decodeGitHubPostedResponse(raw []byte) (id int64, htmlURL string) {
	var scratch []byte
	_ = jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "id":
			if dt == jsonparser.Number {
				id, _ = jsoncodec.Int64(val, dt)
			}
		case "html_url":
			if dt == jsonparser.String {
				htmlURL, _ = jsoncodec.String(val, dt, &scratch)
			}
		}
		return nil
	})
	return id, htmlURL
}

// PostReview formats and posts a review to GitHub (or formats without any GitHub
// writes in shadow/dry_run mode). Never posts REQUEST_CHANGES.
func (p *GitHubPoster) PostReview(ctx context.Context, req PostRequest) (PostResult, error) {
	if p == nil {
		return PostResult{}, errors.New("autoreview: nil GitHubPoster")
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = config.DefaultAutoReviewMode
	}

	reportBody, inlineComments, filtered := FormatReviewComment(req)
	baseRes := PostResult{
		FindingsCount:  len(filtered),
		InlineCount:    len(inlineComments),
		ReportMarkdown: reportBody,
	}

	// Shadow and dry_run modes MUST make 0 GitHub POST calls.
	if mode == config.AutoReviewModeShadow || mode == config.AutoReviewModeDryRun {
		baseRes.ShadowOrDryRun = true
		return baseRes, nil
	}
	if mode != config.AutoReviewModeComment {
		return PostResult{}, fmt.Errorf("autoreview: unsupported post mode %q", req.Mode)
	}

	slug, err := config.ValidateGitHubRepoSlug(req.Repo)
	if err != nil {
		return baseRes, fmt.Errorf("autoreview: %w", err)
	}
	if req.PRNumber <= 0 {
		return baseRes, fmt.Errorf("autoreview: pr_number must be > 0, got %d", req.PRNumber)
	}
	headNorm, err := normalizeCommitSHA("head_sha", req.HeadSHA)
	if err != nil {
		return baseRes, err
	}

	base := p.apiBase()
	var (
		retriedPostAuth     bool
		prevRejectedPostTok string
		initialDedupTok     string
	)
	for {
		alreadyPosted, postTok, err := p.hasPostedReviewWithToken(ctx, slug, req.PRNumber, headNorm, initialDedupTok)
		if err != nil {
			return baseRes, &posterMarkerLookupError{err: err}
		}
		if alreadyPosted {
			baseRes.AlreadyPosted = true
			return baseRes, nil
		}
		if retriedPostAuth && (postTok == "" || postTok == prevRejectedPostTok) {
			return baseRes, &GitHubAPIError{
				Method:     http.MethodPost,
				URL:        sanitizeURLForErr(base),
				StatusCode: http.StatusUnauthorized,
				Message:    "refreshed GitHub token unavailable or unchanged",
			}
		}

		tryRefreshOnPost401 := func(statusCode int, postErr error) (string, bool, error) {
			var apiErr *GitHubAPIError
			if retriedPostAuth || statusCode != http.StatusUnauthorized || !errors.As(postErr, &apiErr) ||
				postTok == "" || p.TokenProvider == nil || p.TokenInvalidator == nil {
				return "", false, nil
			}
			p.TokenInvalidator(postTok)
			if until, limited := p.activeRateLimitUntil(); limited {
				return "", false, &GitHubAPIError{
					Method:         http.MethodPost,
					URL:            sanitizeURLForErr(base),
					StatusCode:     http.StatusTooManyRequests,
					IsRateLimited:  true,
					RateLimitReset: until,
					Message:        fmt.Sprintf("github REST rate limit backoff active until %s", until.UTC().Format(time.RFC3339)),
				}
			}
			freshTok, tokErr := p.resolveToken(ctx)
			if tokErr != nil {
				p.observeTokenExchangeBackoff(tokErr)
				return "", false, &posterMarkerLookupError{err: fmt.Errorf("autoreview: resolve github token: %w", tokErr)}
			}
			if freshTok == "" || freshTok == postTok {
				return "", false, postErr
			}
			return freshTok, true, nil
		}

		// 0 findings -> single concise clean-review issue comment with 0 inline threads.
		if len(filtered) == 0 {
			payload, mErr := jsoncodec.Marshal(githubIssueCommentRequest{Body: reportBody})
			if mErr != nil {
				return baseRes, fmt.Errorf("autoreview: marshal issue comment: %w", mErr)
			}
			endpoint := fmt.Sprintf("%s/repos/%s/issues/%d/comments", base, slug, req.PRNumber)
			raw, _, statusCode, _, postErr := p.doJSONWithToken(ctx, http.MethodPost, endpoint, payload, postTok)
			if postErr != nil {
				if freshTok, ok, refreshErr := tryRefreshOnPost401(statusCode, postErr); refreshErr != nil {
					return baseRes, refreshErr
				} else if ok {
					prevRejectedPostTok = postTok
					initialDedupTok = freshTok
					retriedPostAuth = true
					continue
				}
				return baseRes, postErr
			}
			id, htmlURL := decodeGitHubPostedResponse(raw)
			if id <= 0 {
				return baseRes, fmt.Errorf("autoreview: github issue comment POST %s returned zero id", sanitizeURLForErr(endpoint))
			}
			baseRes.GitHubCommentID = id
			baseRes.PostedURL = htmlURL
			baseRes.InlineCount = 0
			return baseRes, nil
		}

		// >= 1 findings -> POST /pulls/{pr}/reviews with event: "COMMENT".
		reviewURL := fmt.Sprintf("%s/repos/%s/pulls/%d/reviews", base, slug, req.PRNumber)
		reviewReq := githubCreateReviewRequest{
			CommitID: headNorm,
			Body:     reportBody,
			Event:    "COMMENT",
			Comments: inlineComments,
		}
		payload, mErr := jsoncodec.Marshal(reviewReq)
		if mErr != nil {
			return baseRes, fmt.Errorf("autoreview: marshal pull review: %w", mErr)
		}

		raw, _, statusCode, _, postErr := p.doJSONWithToken(ctx, http.MethodPost, reviewURL, payload, postTok)
		if postErr != nil {
			if freshTok, ok, refreshErr := tryRefreshOnPost401(statusCode, postErr); refreshErr != nil {
				return baseRes, refreshErr
			} else if ok {
				prevRejectedPostTok = postTok
				initialDedupTok = freshTok
				retriedPostAuth = true
				continue
			}
			// On HTTP 422 when inline comments were supplied, do a single retry
			// posting all findings cleanly in the review body.
			if statusCode == http.StatusUnprocessableEntity && len(inlineComments) > 0 {
				fallbackBody := formatAllFindingsInBody(req, filtered)
				fallbackPayload, fmErr := jsoncodec.Marshal(githubCreateReviewRequest{
					CommitID: headNorm,
					Body:     fallbackBody,
					Event:    "COMMENT",
				})
				if fmErr != nil {
					return baseRes, fmt.Errorf("autoreview: marshal 422 fallback review: %w", fmErr)
				}
				fbRaw, _, fbStatus, _, fbErr := p.doJSONWithToken(ctx, http.MethodPost, reviewURL, fallbackPayload, postTok)
				if fbErr != nil {
					if freshTok, ok, refreshErr := tryRefreshOnPost401(fbStatus, fbErr); refreshErr != nil {
						return baseRes, refreshErr
					} else if ok {
						prevRejectedPostTok = postTok
						initialDedupTok = freshTok
						retriedPostAuth = true
						continue
					}
					return baseRes, fbErr
				}
				id, htmlURL := decodeGitHubPostedResponse(fbRaw)
				if id <= 0 {
					return baseRes, fmt.Errorf("autoreview: github fallback review POST %s returned zero id", sanitizeURLForErr(reviewURL))
				}
				baseRes.GitHubReviewID = id
				baseRes.PostedURL = htmlURL
				baseRes.InlineCount = 0
				baseRes.ReportMarkdown = fallbackBody
				return baseRes, nil
			}
			return baseRes, postErr
		}

		id, htmlURL := decodeGitHubPostedResponse(raw)
		if id <= 0 {
			return baseRes, fmt.Errorf("autoreview: github review POST %s returned zero id", sanitizeURLForErr(reviewURL))
		}
		baseRes.GitHubReviewID = id
		baseRes.PostedURL = htmlURL
		return baseRes, nil
	}
}

// IsAuthOrRateLimitError reports whether err is a GitHub 401, 403, or 429 API error.
func IsAuthOrRateLimitError(err error) bool {
	var apiErr *GitHubAPIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == http.StatusUnauthorized ||
		apiErr.StatusCode == http.StatusForbidden ||
		apiErr.StatusCode == http.StatusTooManyRequests
}
