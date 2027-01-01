package autoreview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

const (
	piDossierMaxChars         = 40_000
	piDossierTimeout          = 6 * time.Second
	piDossierSyncWaitMax      = 45 * time.Second
	piDossierSyncPollBase     = time.Second
	piDossierMaxResponseBytes = 256 * 1024
)

// piExecutionEfficiencyPrompt is appended for every Turn-0 dossier autoreview
// run (pi, codex, codex-alpha — even when CLIRunner.SkillPrompt is overridden
// with skills.CodeReviewSkillMD) to minimize serial 1-tool-per-turn execution
// without overfitting to any PR.
const piExecutionEfficiencyPrompt = `## Execution Efficiency (Parallel & Batched Tool Calls)
- **Use the turn-0 dossier when its base matches the review scope:** A <treedb-review-dossier> verifies its echoed (base_ref, head_ref) commit pair, which is distinct from PR merge-base ancestry (## Pull Request Metadata (Trusted) base_sha alone does not establish fail-closed ancestry unless trusted metadata explicitly includes base_verified: true). For explicit two-commit comparisons—or PR reviews where trusted metadata explicitly attests base_verified: true or a fail-closed merge-base check already verified base_ref as the PR merge base—do NOT re-call review_context for delivered views at offset 0 and do NOT re-read already-delivered spans (restart an affected view at offset 0 with the same pinned SHAs only when a continuation token for that view is rejected). For PR reviews without verified merge-base ancestry, establish <merge_base_sha> first: if probing via unpaged review_context omitting base_ref, accept snapshot.base_commit only when snapshot.drift=false, snapshot.verified_commit matches <head_sha>, snapshot.merge_base_resolved=true, and the effective indexed SHA—snapshot.indexed_commit, or snapshot.base_commit when omitted—matches the trusted PR target SHA (target_sha in ## Pull Request Metadata (Trusted), or resolved via git/PR tools when available); if snapshot.merge_base_resolved is absent/false, the effective indexed SHA differs from the trusted PR target SHA, or no trusted target SHA matches, compute <merge_base_sha> independently from the trusted PR target and head SHAs with fail-closed unique/no-graft/no-shallow-boundary ancestry checks and pass it explicitly. In MCP-only runs without base_verified: true where the unpaged probe cannot match a trusted PR target SHA and no git/PR tools are available, do NOT reuse an unverified PR dossier or guess <merge_base_sha>—stop without unverified findings and state in summary that PR merge-base ancestry could not be verified fail-closed from available MCP metadata. If verified <merge_base_sha> differs from the dossier's base_ref, discard the diverged dossier views and restart outline/hunks/evidence at offset 0 with base_ref="<merge_base_sha>" and ref="<head_sha>".
- **Pin both SHAs on follow-up review_context calls:** Whenever calling review_context (for continuation pages, additional views, or legacy fallback), always pass the verified base SHA (base_ref="<merge_base_sha>" for PR reviews, or base_ref="<base_sha>" for explicit two-commit comparisons) alongside ref="<head_sha>" so follow-up pages match the verified commit pair identically.
- **Batch independent lookups in one turn:** Avoid issuing 1 tool call per turn. Issue independent get_file_context, code_graph, find_symbol, search_code, and phrase_search calls together in parallel in the same turn, or combine heterogeneous read-only lookups in a single batch_query call.
- **Pack multi-span reads:** Merge overlapping or nearby line ranges (within ~20 lines) and pack multiple spans into one get_file_context(paths=[...]) call (up to 16 spans) rather than stepping through files serially.
- **Stop cleanly once verified:** Keep at least one direct verified get_file_context read at head_sha for audit, verify material callers of changed code, and emit the final JSON as soon as every changed hunk is checked.

## PR-Caused Attribution & Minimal-Boundary Guidance
- **Verify PR causation against base_sha:** Before reporting a finding outside the changed hunks, inspect base_sha to verify whether the behavior or debt already existed unchanged before the PR and is not newly activated, widened, or worsened by the PR. Do NOT report untouched pre-existing subsystem debt or target-branch-only commits as actionable PR findings.
- **Prefer minimal fail-closed boundaries on untouched subsystems:** When a changed planner, validator, or caller interacts with an unsupported option combination on an untouched subsystem, prefer minimal fail-closed boundary suggestions at the changed seam over broad subsystem rewrites.
- **State dual invariants on loop/cursor/validation suggestions:** When suggesting a loop bound, cursor/reopen rule, retry cap, or fail-closed guard, state both sides of the invariant (bounding zero-progress churn or contention without cutting off validated forward progress across arbitrary dataset sizes, or rejecting unverified inputs while preserving valid continuations) so repairs do not trade termination for completeness in the next round.`

var dossierTagEscapeRe = regexp.MustCompile(`(?i)<(/?)treedb-review-dossier`)

type piDossierSpan struct {
	path  string
	start int
	end   int
}

type piReviewContextResult struct {
	text            string
	hasDrift        bool
	drift           bool
	baseCommit      string
	headCommit      string
	nextOffset      int
	pageToken       string
	ok              bool
	syncInvalidated bool
	timedOut        bool
	errText         string
}

func (r piReviewContextResult) matches(baseSHA, headSHA string) bool {
	return r.ok && r.hasDrift && !r.drift &&
		strings.EqualFold(r.baseCommit, baseSHA) &&
		strings.EqualFold(r.headCommit, headSHA)
}

func escapeDossierTags(s string) string {
	return dossierTagEscapeRe.ReplaceAllString(s, "&lt;${1}treedb-review-dossier")
}

// augmentPiPrompt appends generic parallel/batch tool guidance and, when
// available, the pre-gathered <treedb-review-dossier> payload. Turn-0 dossier
// runners (pi, codex, codex-alpha) deliver prompts via stdin so bounded dossier
// injection never hits CLI argv E2BIG.
func augmentPiPrompt(prompt, dossier string) string {
	var b strings.Builder
	b.WriteString(prompt)
	if !strings.HasSuffix(prompt, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString("\n")
	b.WriteString(piExecutionEfficiencyPrompt)
	b.WriteByte('\n')
	if trimmed := strings.TrimSpace(dossier); trimmed != "" {
		b.WriteByte('\n')
		b.WriteString(trimmed)
		b.WriteByte('\n')
	}
	return b.String()
}

// pregatherPiReviewDossier deterministically fetches commit-pinned outline,
// hunks (up to 2 pages), and caller/wrapper evidence in parallel from mcpURL
// before Turn 1 for Turn-0 dossier runners (pi, codex, codex-alpha). Returns ""
// on any unavailable, mismatched, or timed-out call so the review degrades
// gracefully.
func pregatherPiReviewDossier(ctx context.Context, mcpURL, authHeader, traceID string, req ReviewRequest) string {
	dossier, _ := pregatherPiReviewDossierWithWait(ctx, mcpURL, authHeader, traceID, req, 0, nil)
	return dossier
}

func piDossierSyncPollDelay(attempt int, base time.Duration) time.Duration {
	if base <= 0 {
		base = piDossierSyncPollBase
	}
	switch attempt {
	case 1:
		return base
	case 2:
		return 2 * base
	case 3:
		return 3 * base
	default:
		return 5 * base
	}
}

func fetchPiDossierHunksAndEvidence(
	ctx context.Context,
	client *http.Client,
	urlStr string,
	headers map[string]string,
	repo, baseSHA, headSHA string,
	outlineRes piReviewContextResult,
	callTimeout time.Duration,
) (string, string) {
	validOutline := outlineRes.matches(baseSHA, headSHA)
	if callTimeout <= 0 {
		callTimeout = piDossierTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	var (
		wg          sync.WaitGroup
		hunks1Res   piReviewContextResult
		evidenceRes piReviewContextResult
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		hunks1Res = callReviewContextMCP(callCtx, client, urlStr, headers, repo, baseSHA, headSHA, "hunks", 0, "")
	}()
	go func() {
		defer wg.Done()
		evidenceRes = callReviewContextMCP(callCtx, client, urlStr, headers, repo, baseSHA, headSHA, "evidence", 0, "")
	}()
	wg.Wait()

	for _, r := range []piReviewContextResult{hunks1Res, evidenceRes} {
		if r.syncInvalidated {
			return "", r.errText
		}
	}

	validHunks1 := hunks1Res.matches(baseSHA, headSHA)
	validEvidence := evidenceRes.matches(baseSHA, headSHA)
	if !validOutline && !validHunks1 && !validEvidence {
		return "", ""
	}

	var (
		hunks2Res   piReviewContextResult
		validHunks2 bool
	)
	if validHunks1 && hunks1Res.nextOffset > 0 && strings.TrimSpace(hunks1Res.pageToken) != "" {
		hunks2Res = callReviewContextMCP(callCtx, client, urlStr, headers, repo, baseSHA, headSHA, "hunks", hunks1Res.nextOffset, hunks1Res.pageToken)
		if hunks2Res.syncInvalidated {
			return "", hunks2Res.errText
		}
		validHunks2 = hunks2Res.matches(baseSHA, headSHA)
	}

	return formatPiReviewDossier(
		repo, baseSHA, headSHA,
		outlineRes.text, validOutline,
		hunks1Res.text, validHunks1,
		hunks2Res.text, validHunks2,
		evidenceRes.text, validEvidence,
		piDossierMaxChars,
	), ""
}

// pregatherPiReviewDossierWithWait behaves like pregatherPiReviewDossier on the
// happy path and on non-sync errors (degrading gracefully to ""). Used by
// Turn-0 dossier runners (pi, codex, codex-alpha). When the MCP server
// explicitly reports that the base index is invalidated by an in-progress or
// interrupted sync and syncWaitMax > 0, it polls a lightweight outline probe
// up to syncWaitMax (bounded by ctx) before fetching the dossier. If the base
// index remains invalidated when syncWaitMax expires, it returns a retryable
// fail-closed error so the caller does not waste LLM tokens against an
// invalidated base index.
func pregatherPiReviewDossierWithWait(
	ctx context.Context,
	mcpURL, authHeader, traceID string,
	req ReviewRequest,
	syncWaitMax time.Duration,
	logf func(string, ...any),
) (string, error) {
	return pregatherPiReviewDossierWithOpts(ctx, mcpURL, authHeader, traceID, req, syncWaitMax, piDossierSyncPollBase, piDossierTimeout, logf)
}

func pregatherPiReviewDossierWithOpts(
	ctx context.Context,
	mcpURL, authHeader, traceID string,
	req ReviewRequest,
	syncWaitMax, pollBase, callTimeout time.Duration,
	logf func(string, ...any),
) (string, error) {
	urlStr := strings.TrimSpace(mcpURL)
	repo := strings.TrimSpace(req.Repo)
	baseSHA := strings.ToLower(strings.TrimSpace(req.BaseSHA))
	headSHA := strings.ToLower(strings.TrimSpace(req.HeadSHA))
	if urlStr == "" || repo == "" || !IsValidCommitSHA(baseSHA) || !IsValidCommitSHA(headSHA) {
		return "", nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return "", nil
	}
	if callTimeout <= 0 {
		callTimeout = piDossierTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	client := &http.Client{Timeout: callTimeout}
	headers := buildPiMCPHeaders(authHeader, traceID)

	var (
		wg          sync.WaitGroup
		outlineRes  piReviewContextResult
		hunks1Res   piReviewContextResult
		evidenceRes piReviewContextResult
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		outlineRes = callReviewContextMCP(callCtx, client, urlStr, headers, repo, baseSHA, headSHA, "outline", 0, "")
	}()
	go func() {
		defer wg.Done()
		hunks1Res = callReviewContextMCP(callCtx, client, urlStr, headers, repo, baseSHA, headSHA, "hunks", 0, "")
	}()
	go func() {
		defer wg.Done()
		evidenceRes = callReviewContextMCP(callCtx, client, urlStr, headers, repo, baseSHA, headSHA, "evidence", 0, "")
	}()
	wg.Wait()
	cancel()

	syncErrText := ""
	for _, r := range []piReviewContextResult{outlineRes, hunks1Res, evidenceRes} {
		if r.syncInvalidated && syncErrText == "" {
			syncErrText = r.errText
		}
	}

	waitForSyncClear := func(initialErr string) (string, error) {
		errText := initialErr
		ctxErrOrRetryable := func(cErr error) error {
			// A deadline expiring while waiting on a known base-index invalidation
			// (including a bounded child prefetchCtx) MUST fail closed as retryable
			// so callers never launch a reviewer against an invalidated index.
			if errors.Is(cErr, context.DeadlineExceeded) {
				return fmt.Errorf("%w: %s", ErrRetryableRunner, truncateErrSnippet(errText, 300))
			}
			return cErr
		}
		if syncWaitMax <= 0 {
			return "", fmt.Errorf("%w: %s", ErrRetryableRunner, truncateErrSnippet(errText, 300))
		}
		if cErr := ctx.Err(); cErr != nil {
			return "", ctxErrOrRetryable(cErr)
		}
		if logf != nil {
			logf("autoreview: base index mid-sync for %s#%d@%s; waiting up to %s for sync to clear", repo, req.PRNumber, shortSHA(headSHA), syncWaitMax)
		}
		deadline := time.Now().Add(syncWaitMax)
		for attempt := 1; ; attempt++ {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return "", fmt.Errorf("%w: %s", ErrRetryableRunner, truncateErrSnippet(errText, 300))
			}
			delay := piDossierSyncPollDelay(attempt, pollBase)
			if delay > remaining {
				delay = remaining
			}
			if sErr := sleepWithContext(ctx, delay); sErr != nil {
				return "", ctxErrOrRetryable(sErr)
			}
			probeTimeout := time.Until(deadline)
			if probeTimeout <= 0 {
				return "", fmt.Errorf("%w: %s", ErrRetryableRunner, truncateErrSnippet(errText, 300))
			}
			if probeTimeout > callTimeout {
				probeTimeout = callTimeout
			}
			probeCtx, probeCancel := context.WithTimeout(ctx, probeTimeout)
			probe := callReviewContextMCP(probeCtx, client, urlStr, headers, repo, baseSHA, headSHA, "outline", 0, "")
			probeTimedOut := probe.timedOut || errors.Is(probeCtx.Err(), context.DeadlineExceeded)
			probeCancel()
			if probe.syncInvalidated {
				if probe.errText != "" {
					errText = probe.errText
				}
				continue
			}
			if probeTimedOut {
				if cErr := ctx.Err(); cErr != nil {
					return "", ctxErrOrRetryable(cErr)
				}
				continue
			}
			if probe.matches(baseSHA, headSHA) {
				followTimeout := time.Until(deadline)
				if followTimeout <= 0 {
					return "", fmt.Errorf("%w: %s", ErrRetryableRunner, truncateErrSnippet(errText, 300))
				}
				if followTimeout > callTimeout {
					followTimeout = callTimeout
				}
				dossier, followSyncErr := fetchPiDossierHunksAndEvidence(ctx, client, urlStr, headers, repo, baseSHA, headSHA, probe, followTimeout)
				if followSyncErr != "" {
					errText = followSyncErr
					continue
				}
				return dossier, nil
			}
			if cErr := ctx.Err(); cErr != nil {
				return "", ctxErrOrRetryable(cErr)
			}
			// After base-index invalidation was observed, treat inconclusive
			// responses (e.g. HTTP 503) as not-yet-recovered and keep polling
			// within the wait budget instead of falling through with no error.
			if probe.errText != "" {
				errText = probe.errText
			}
			continue
		}
	}

	if syncErrText != "" && syncWaitMax > 0 {
		return waitForSyncClear(syncErrText)
	}

	validOutline := outlineRes.matches(baseSHA, headSHA)
	validHunks1 := hunks1Res.matches(baseSHA, headSHA)
	validEvidence := evidenceRes.matches(baseSHA, headSHA)
	if !validOutline && !validHunks1 && !validEvidence {
		return "", nil
	}

	var (
		hunks2Res   piReviewContextResult
		validHunks2 bool
	)
	if validHunks1 && hunks1Res.nextOffset > 0 && strings.TrimSpace(hunks1Res.pageToken) != "" {
		hunks2Ctx, hunks2Cancel := context.WithTimeout(ctx, callTimeout)
		hunks2Res = callReviewContextMCP(hunks2Ctx, client, urlStr, headers, repo, baseSHA, headSHA, "hunks", hunks1Res.nextOffset, hunks1Res.pageToken)
		hunks2Cancel()
		if hunks2Res.syncInvalidated && syncWaitMax > 0 {
			return waitForSyncClear(hunks2Res.errText)
		}
		validHunks2 = hunks2Res.matches(baseSHA, headSHA)
	}

	return formatPiReviewDossier(
		repo, baseSHA, headSHA,
		outlineRes.text, validOutline,
		hunks1Res.text, validHunks1,
		hunks2Res.text, validHunks2,
		evidenceRes.text, validEvidence,
		piDossierMaxChars,
	), nil
}

func buildPiMCPHeaders(authHeader, traceID string) map[string]string {
	headers := make(map[string]string)
	if auth := strings.TrimSpace(authHeader); auth != "" {
		headers["Authorization"] = auth
	}
	if tid := strings.ToLower(strings.TrimSpace(traceID)); tid != "" {
		normTID := traces.DeriveTraceID(tid)
		parentID := traces.DeriveRootSpanID("autoreview:" + normTID)
		headers["X-TreeDB-Trace-ID"] = normTID
		headers["traceparent"] = "00-" + normTID + "-" + parentID + "-01"
	}
	return headers
}

func callReviewContextMCP(
	ctx context.Context,
	client *http.Client,
	mcpURL string,
	headers map[string]string,
	repo, baseSHA, headSHA, view string,
	offset int,
	pageToken string,
) piReviewContextResult {
	if ctx.Err() != nil {
		return piReviewContextResult{}
	}
	args := map[string]any{
		"repo":     repo,
		"base_ref": baseSHA,
		"ref":      headSHA,
		"view":     view,
	}
	if offset > 0 && strings.TrimSpace(pageToken) != "" {
		args["offset"] = offset
		args["page_token"] = pageToken
	}
	payload, err := marshalNoEscapeHTML(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "review_context",
			"arguments": args,
		},
	})
	if err != nil {
		return piReviewContextResult{}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, mcpURL, bytes.NewReader(payload))
	if err != nil {
		return piReviewContextResult{}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return piReviewContextResult{timedOut: errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return piReviewContextResult{}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, piDossierMaxResponseBytes+1))
	if err != nil {
		return piReviewContextResult{timedOut: errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)}
	}
	if len(raw) > piDossierMaxResponseBytes {
		return piReviewContextResult{}
	}
	jsonBody := extractMCPJSONBody(resp.Header.Get("Content-Type"), raw)
	if len(jsonBody) == 0 {
		return piReviewContextResult{}
	}
	return parseReviewContextRPCResponse(jsonBody)
}

// extractMCPJSONBody extracts a JSON-RPC response payload from either plain
// application/json or text/event-stream (SSE) bodies.
func extractMCPJSONBody(contentType string, raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	isSSE := strings.Contains(strings.ToLower(contentType), "text/event-stream") ||
		bytes.HasPrefix(trimmed, []byte("event:")) ||
		bytes.HasPrefix(trimmed, []byte("data:"))
	if !isSSE {
		if trimmed[0] == '{' && jsoncodec.Valid(trimmed) {
			return trimmed
		}
		return nil
	}
	var (
		dataLines []string
		lastMsg   []byte
	)
	flush := func() {
		if len(dataLines) == 0 {
			return
		}
		cand := bytes.TrimSpace([]byte(strings.Join(dataLines, "\n")))
		dataLines = dataLines[:0]
		if len(cand) > 0 && cand[0] == '{' && jsoncodec.Valid(cand) {
			lastMsg = cand
		}
	}
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		s := strings.TrimRight(string(line), "\r")
		if s == "" {
			flush()
			continue
		}
		if strings.HasPrefix(s, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(s, "data:")))
		}
	}
	flush()
	return lastMsg
}

func parseReviewContextRPCResponse(body []byte) piReviewContextResult {
	var (
		hasRPCError bool
		isToolError bool
		toolText    string
		scratch     []byte
	)
	err := jsoncodec.DecodeObject(body, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "error":
			if dt != jsonparser.Null && dt != jsonparser.NotExist {
				hasRPCError = true
			}
		case "result":
			if dt != jsonparser.Object {
				return nil
			}
			return jsoncodec.DecodeObject(val, func(rk, rv []byte, rdt jsonparser.ValueType) error {
				switch string(rk) {
				case "isError":
					if rdt == jsonparser.Boolean {
						isToolError, _ = jsoncodec.Bool(rv, rdt)
					}
				case "content":
					if rdt == jsonparser.Array {
						_ = jsoncodec.DecodeArray(rv, func(elem []byte, edt jsonparser.ValueType) error {
							if edt != jsonparser.Object || toolText != "" {
								return nil
							}
							var bType, bText string
							_ = jsoncodec.DecodeObject(elem, func(ck, cv []byte, cdt jsonparser.ValueType) error {
								if cdt != jsonparser.String {
									return nil
								}
								switch string(ck) {
								case "type":
									bType, _ = jsoncodec.String(cv, cdt, &scratch)
								case "text":
									bText, _ = jsoncodec.String(cv, cdt, &scratch)
								}
								return nil
							})
							if (bType == "" || bType == "text") && bText != "" {
								toolText = bText
							}
							return nil
						})
					}
				}
				return nil
			})
		}
		return nil
	})
	if err != nil || hasRPCError {
		return piReviewContextResult{}
	}
	if isToolError {
		if isMidSyncBaseInvalidation(toolText) {
			return piReviewContextResult{
				syncInvalidated: true,
				errText:         strings.TrimSpace(toolText),
			}
		}
		return piReviewContextResult{}
	}
	trimmedText := strings.TrimSpace(toolText)
	rawText := []byte(trimmedText)
	if len(rawText) == 0 || rawText[0] != '{' || !jsoncodec.Valid(rawText) {
		return piReviewContextResult{}
	}
	res := piReviewContextResult{text: trimmedText, ok: true}
	_ = jsoncodec.DecodeObject(rawText, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "snapshot":
			if dt != jsonparser.Object {
				return nil
			}
			_ = jsoncodec.DecodeObject(val, func(sk, sv []byte, sdt jsonparser.ValueType) error {
				switch string(sk) {
				case "drift":
					if sdt == jsonparser.Boolean {
						res.drift, _ = jsoncodec.Bool(sv, sdt)
						res.hasDrift = true
					}
				case "base_commit":
					if sdt == jsonparser.String {
						res.baseCommit, _ = jsoncodec.String(sv, sdt, &scratch)
					}
				case "verified_commit":
					if sdt == jsonparser.String {
						res.headCommit, _ = jsoncodec.String(sv, sdt, &scratch)
					}
				}
				return nil
			})
		case "next_offset":
			if dt == jsonparser.Number {
				if n, nErr := jsoncodec.Int(val, dt); nErr == nil {
					res.nextOffset = n
				}
			}
		case "page_token":
			if dt == jsonparser.String {
				res.pageToken, _ = jsoncodec.String(val, dt, &scratch)
			}
		}
		return nil
	})
	return res
}

func formatPiReviewDossier(
	repo, baseSHA, headSHA string,
	outlineText string, hasOutline bool,
	hunks1Text string, hasHunks1 bool,
	hunks2Text string, hasHunks2 bool,
	evidenceText string, hasEvidence bool,
	maxChars int,
) string {
	if maxChars <= 0 {
		return ""
	}
	buildIntro := func(views []string) string {
		skipClause := ""
		if len(views) > 0 {
			skipClause = "For this verified (base_ref, head_ref) pair, do NOT re-call review_context(view=" + strings.Join(views, "/") + ") at offset 0 (restart a view at 0 only if merge-base verification changes base_ref or its continuation is rejected for the same SHAs; else fetch omitted/next pages)."
		}
		return "TreeDB pre-gathered commit-verified review data below. " + skipClause +
			" Batch missing reads via get_file_context(paths=[...]) or batch_query and stop once changed hunks are verified."
	}
	header := `<treedb-review-dossier repo="` + html.EscapeString(repo) + `" base_ref="` + baseSHA + `" head_ref="` + headSHA + `">`
	footer := "</treedb-review-dossier>"
	worstIntro := buildIntro([]string{`"outline"`, `"hunks"`, `"evidence"`})
	used := len(header) + 1 + len(worstIntro) + 1 + len(footer)

	var bodySections []string
	appendSection := func(tag, body string) bool {
		if strings.TrimSpace(body) == "" {
			return false
		}
		block := "<" + tag + ">\n" + escapeDossierTags(body) + "\n</" + tag + ">"
		if used+len(block)+1 > maxChars {
			return false
		}
		bodySections = append(bodySections, block)
		used += len(block) + 1
		return true
	}

	includedOutline := hasOutline && appendSection("outline", outlineText)
	includedHunks1 := hasHunks1 && appendSection("hunks-page-1", hunks1Text)
	includedHunks2 := includedHunks1 && hasHunks2 && appendSection("hunks-page-2", hunks2Text)

	var deliveredSpans []piDossierSpan
	if includedHunks1 {
		deliveredSpans = append(deliveredSpans, collectDossierIndexedSpans(hunks1Text)...)
	}
	if includedHunks2 {
		deliveredSpans = append(deliveredSpans, collectDossierIndexedSpans(hunks2Text)...)
	}
	includedEvidence := false
	if hasEvidence {
		compacted := compactDossierEvidence(evidenceText, deliveredSpans)
		if compacted != "" {
			includedEvidence = appendSection("evidence-page-1", compacted)
		}
	}
	if len(bodySections) == 0 {
		return ""
	}

	var deliveredViews []string
	if includedOutline {
		deliveredViews = append(deliveredViews, `"outline"`)
	}
	if includedHunks1 {
		deliveredViews = append(deliveredViews, `"hunks"`)
	}
	if includedEvidence {
		deliveredViews = append(deliveredViews, `"evidence"`)
	}
	var b strings.Builder
	b.WriteString(header)
	b.WriteByte('\n')
	b.WriteString(buildIntro(deliveredViews))
	for _, sec := range bodySections {
		b.WriteByte('\n')
		b.WriteString(sec)
	}
	b.WriteByte('\n')
	b.WriteString(footer)
	return b.String()
}

func collectDossierIndexedSpans(rawText string) []piDossierSpan {
	raw := []byte(rawText)
	if len(raw) == 0 || !jsoncodec.Valid(raw) {
		return nil
	}
	var spans []piDossierSpan
	var scratch []byte
	_ = jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) != "files" || dt != jsonparser.Array {
			return nil
		}
		return jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
			if edt != jsonparser.Object {
				return nil
			}
			var (
				status   string
				path     string
				start    int
				end      int
				hasStart bool
				hasEnd   bool
			)
			_ = jsoncodec.DecodeObject(elem, func(fk, fv []byte, fdt jsonparser.ValueType) error {
				switch string(fk) {
				case "status":
					if fdt == jsonparser.String {
						status, _ = jsoncodec.String(fv, fdt, &scratch)
					}
				case "path":
					if fdt == jsonparser.String {
						path, _ = jsoncodec.String(fv, fdt, &scratch)
					}
				case "start_line":
					if fdt == jsonparser.Number {
						if n, nErr := jsoncodec.Int(fv, fdt); nErr == nil {
							start = n
							hasStart = true
						}
					}
				case "end_line":
					if fdt == jsonparser.Number {
						if n, nErr := jsoncodec.Int(fv, fdt); nErr == nil {
							end = n
							hasEnd = true
						}
					}
				}
				return nil
			})
			if status == "indexed" && path != "" && hasStart && hasEnd {
				spans = append(spans, piDossierSpan{path: path, start: start, end: end})
			}
			return nil
		})
	})
	return spans
}

func isSpanCoveredByDossier(sp piDossierSpan, covered []piDossierSpan) bool {
	for _, h := range covered {
		if h.path == sp.path && h.start <= sp.start && h.end >= sp.end {
			return true
		}
	}
	return false
}

func arrayHasElements(raw jsoncodec.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) < 2 || trimmed[0] != '[' {
		return false
	}
	hasAny := false
	_ = jsoncodec.DecodeArray(trimmed, func(_ []byte, _ jsonparser.ValueType) error {
		hasAny = true
		return nil
	})
	return hasAny
}

func remapDossierRelationsArray(raw jsoncodec.RawMessage, indexMap map[int]int) jsoncodec.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return raw
	}
	items := make([]jsoncodec.RawMessage, 0)
	_ = jsoncodec.DecodeArray(trimmed, func(elem []byte, edt jsonparser.ValueType) error {
		if edt != jsonparser.Object {
			items = append(items, jsoncodec.RawValue(elem, edt))
			return nil
		}
		fields := make(map[string]jsoncodec.RawMessage)
		hasFileIdx := false
		origIdx := 0
		_ = jsoncodec.DecodeObject(elem, func(k, v []byte, dt jsonparser.ValueType) error {
			ks := string(k)
			if ks == "file_index" && dt == jsonparser.Number {
				if n, nErr := jsoncodec.Int(v, dt); nErr == nil {
					hasFileIdx = true
					origIdx = n
					return nil
				}
			}
			fields[ks] = jsoncodec.RawValue(v, dt)
			return nil
		})
		if !hasFileIdx {
			items = append(items, jsoncodec.RawValue(elem, edt))
			return nil
		}
		if mapped, ok := indexMap[origIdx]; ok {
			if mapped == origIdx {
				items = append(items, jsoncodec.RawValue(elem, edt))
				return nil
			}
			fields["file_index"] = jsoncodec.RawMessage(strconv.Itoa(mapped))
		} else {
			fields["covered_in"] = jsoncodec.RawMessage(`"hunks"`)
		}
		enc, mErr := marshalNoEscapeHTML(fields)
		if mErr != nil {
			items = append(items, jsoncodec.RawValue(elem, edt))
			return nil
		}
		items = append(items, jsoncodec.RawMessage(enc))
		return nil
	})
	enc, err := marshalNoEscapeHTML(items)
	if err != nil {
		return raw
	}
	return jsoncodec.RawMessage(enc)
}

func compactDossierEvidence(rawText string, hunkSpans []piDossierSpan) string {
	raw := []byte(strings.TrimSpace(rawText))
	if len(raw) == 0 || !jsoncodec.Valid(raw) {
		return ""
	}
	top := make(map[string]jsoncodec.RawMessage)
	var filesRaw jsoncodec.RawMessage
	var hasFiles bool
	var nestedEv map[string]jsoncodec.RawMessage
	_ = jsoncodec.DecodeObject(raw, func(k, v []byte, dt jsonparser.ValueType) error {
		ks := string(k)
		if ks == "files" && dt == jsonparser.Array {
			hasFiles = true
			filesRaw = jsoncodec.RawValue(v, dt)
		}
		if ks == "evidence" && dt == jsonparser.Object {
			nestedEv = make(map[string]jsoncodec.RawMessage)
			_ = jsoncodec.DecodeObject(v, func(nk, nv []byte, ndt jsonparser.ValueType) error {
				nestedEv[string(nk)] = jsoncodec.RawValue(nv, ndt)
				return nil
			})
		}
		top[ks] = jsoncodec.RawValue(v, dt)
		return nil
	})

	totalFiles := 0
	keptFiles := make([]jsoncodec.RawMessage, 0)
	indexMap := make(map[int]int)
	var scratch []byte
	if hasFiles {
		_ = jsoncodec.DecodeArray(filesRaw, func(elem []byte, edt jsonparser.ValueType) error {
			i := totalFiles
			totalFiles++
			covered := false
			if edt == jsonparser.Object && len(hunkSpans) > 0 {
				var (
					status   string
					sp       piDossierSpan
					hasStart bool
					hasEnd   bool
				)
				_ = jsoncodec.DecodeObject(elem, func(fk, fv []byte, fdt jsonparser.ValueType) error {
					switch string(fk) {
					case "status":
						if fdt == jsonparser.String {
							status, _ = jsoncodec.String(fv, fdt, &scratch)
						}
					case "path":
						if fdt == jsonparser.String {
							sp.path, _ = jsoncodec.String(fv, fdt, &scratch)
						}
					case "start_line":
						if fdt == jsonparser.Number {
							if n, nErr := jsoncodec.Int(fv, fdt); nErr == nil {
								sp.start = n
								hasStart = true
							}
						}
					case "end_line":
						if fdt == jsonparser.Number {
							if n, nErr := jsoncodec.Int(fv, fdt); nErr == nil {
								sp.end = n
								hasEnd = true
							}
						}
					}
					return nil
				})
				if status == "indexed" && sp.path != "" && hasStart && hasEnd && isSpanCoveredByDossier(sp, hunkSpans) {
					covered = true
				}
			}
			if !covered {
				indexMap[i] = len(keptFiles)
				keptFiles = append(keptFiles, jsoncodec.RawValue(elem, edt))
			}
			return nil
		})
	}

	hasRelations := arrayHasElements(top["relations"]) ||
		arrayHasElements(top["callers"]) ||
		arrayHasElements(top["wrappers"]) ||
		(nestedEv != nil && (arrayHasElements(nestedEv["relations"]) || arrayHasElements(nestedEv["callers"]) || arrayHasElements(nestedEv["wrappers"])))

	if len(keptFiles) == 0 && !hasRelations {
		return ""
	}
	if len(keptFiles) == totalFiles {
		return string(raw)
	}

	filesEnc, err := marshalNoEscapeHTML(keptFiles)
	if err != nil {
		return string(raw)
	}
	top["files"] = jsoncodec.RawMessage(filesEnc)
	for _, rk := range []string{"relations", "callers", "wrappers"} {
		if rv, ok := top[rk]; ok {
			top[rk] = remapDossierRelationsArray(rv, indexMap)
		}
		if nestedEv != nil {
			if nrv, ok := nestedEv[rk]; ok {
				nestedEv[rk] = remapDossierRelationsArray(nrv, indexMap)
			}
		}
	}
	if nestedEv != nil {
		nestedEnc, nErr := marshalNoEscapeHTML(nestedEv)
		if nErr == nil {
			top["evidence"] = jsoncodec.RawMessage(nestedEnc)
		}
	}
	compacted, err := marshalNoEscapeHTML(top)
	if err != nil {
		return string(raw)
	}
	return string(compacted)
}
