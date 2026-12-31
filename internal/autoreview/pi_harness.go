package autoreview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"
	"treedb.dev/collections"
	backenddb "treedb.dev/engine/db"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/githubauth"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/search"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

// ErrRetryableRunner marks transient CLI or MCP failures that should remain
// eligible for bounded retries rather than permanently wedging a PR head.
var ErrRetryableRunner = errors.New("autoreview: retryable runner error")

// piMCPServerEntry matches Pi's builtin:mcp mcp.json server configuration.
type piMCPServerEntry struct {
	URL      string            `json:"url"`
	Exposure string            `json:"exposure,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
}

type piMCPConfigFile struct {
	MCPServers map[string]piMCPServerEntry `json:"mcpServers"`
}

// PiTelemetry captures structured metrics extracted from Pi's --mode json
// NDJSON event stream.
type PiTelemetry struct {
	InputTokens                     int64
	OutputTokens                    int64
	CacheReadTokens                 int64
	CacheWriteTokens                int64
	ReasoningTokens                 int64
	DurationMs                      int64
	Provider                        string
	Model                           string
	Turns                           int
	ToolCallCount                   int
	TreeDBToolCallCount             int
	TreeDBToolSuccessCount          int
	TreeDBToolErrorCount            int
	PendingToolCalls                int
	LastAssistantText               string
	LastAssistantTextStopReason     string
	StopReason                      string
	ErrorMessage                    string
	Refusal                         string
	MCPFailureReason                string
	MCPFailure                      bool
	ConfirmedFailure                bool
	AllTreeDBErrorsClientValidation bool
}

// piHarness adapts the Pi Coding Agent CLI (1.10.0+) to CLIRunner with a fully
// isolated temp --agent-dir, symlinked auth.json (preserving proper-lockfile
// OAuth refresh serialization), explicit builtin:mcp configuration, and strict
// stdin prompt delivery.
type piHarness struct{}

func (piHarness) Name() string { return config.AutoReviewRunnerPi }

func (piHarness) AllowedEnvKeys() []string {
	return []string{
		"PI_CODING_AGENT_DIR",
		"OPENAI_API_KEY",
		"OPENROUTER_API_KEY",
		"ANTHROPIC_API_KEY",
		"MISTRAL_API_KEY",
		"GEMINI_API_KEY",
		"XAI_API_KEY",
	}
}

func (piHarness) BuildCommand(r *CLIRunner, req ReviewRequest, prompt, mcpURL string) (harnessCommand, error) {
	bin := strings.TrimSpace(r.Bin)
	if bin == "" {
		bin = "pi"
	}
	baseEnv := r.Env
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	tempDir, err := r.preparePiTempAgentDir(mcpURL, req.TraceID, baseEnv)
	if err != nil {
		return harnessCommand{}, err
	}

	args := append([]string(nil), r.PrefixArgs...)
	if provider := strings.TrimSpace(r.Provider); provider != "" {
		args = append(args, "--provider", provider)
	}
	if model := strings.TrimSpace(r.Model); model != "" {
		args = append(args, "--model", model)
	}
	if effort := strings.ToLower(strings.TrimSpace(r.Effort)); effort != "" {
		args = append(args, "--thinking", effort)
	}
	args = append(args,
		"--agent-dir", tempDir,
		"--print",
		"--no-builtin-tools",
		"--no-skills",
		"--no-context-files",
		"--no-prompt-templates",
		"--no-themes",
		"--no-extensions",
		"-e", "builtin:mcp",
	)
	if ext := strings.TrimSpace(r.Extension); ext != "" {
		args = append(args, "-e", ext)
	}
	args = append(args, "--mode", "json")
	if r.MaxFollowupRounds > 0 {
		args = append(args, "--session", filepath.Join(tempDir, "review.jsonl"))
	} else {
		args = append(args, "--no-session")
	}
	args = append(args, r.Args...)

	return harnessCommand{
		Bin:       bin,
		Args:      args,
		StdinData: []byte(prompt),
		ExtraEnv: map[string]string{
			"PI_CODING_AGENT_DIR":     tempDir,
			"TREEDB_PI_AUTO_MEMORY":   "0",
			"TREEDB_PI_AUTO_PRESENCE": "0",
			"TREEDB_PI_PUSH":          "0",
		},
		CleanupDir: tempDir,
	}, nil
}

func (piHarness) buildFollowUpCommand(r *CLIRunner, tempDir, prompt string) harnessCommand {
	bin := strings.TrimSpace(r.Bin)
	if bin == "" {
		bin = "pi"
	}
	args := append([]string(nil), r.PrefixArgs...)
	if provider := strings.TrimSpace(r.Provider); provider != "" {
		args = append(args, "--provider", provider)
	}
	if model := strings.TrimSpace(r.Model); model != "" {
		args = append(args, "--model", model)
	}
	if effort := strings.ToLower(strings.TrimSpace(r.Effort)); effort != "" {
		args = append(args, "--thinking", effort)
	}
	args = append(args,
		"--agent-dir", tempDir,
		"--print",
		"--no-builtin-tools",
		"--no-skills",
		"--no-context-files",
		"--no-prompt-templates",
		"--no-themes",
		"--no-extensions",
		"-e", "builtin:mcp",
	)
	if ext := strings.TrimSpace(r.Extension); ext != "" {
		args = append(args, "-e", ext)
	}
	args = append(args,
		"--mode", "json",
		"--session", filepath.Join(tempDir, "review.jsonl"),
	)
	args = append(args, r.Args...)
	return harnessCommand{
		Bin:       bin,
		Args:      args,
		StdinData: []byte(prompt),
		ExtraEnv: map[string]string{
			"PI_CODING_AGENT_DIR":     tempDir,
			"TREEDB_PI_AUTO_MEMORY":   "0",
			"TREEDB_PI_AUTO_PRESENCE": "0",
			"TREEDB_PI_PUSH":          "0",
		},
	}
}

type piPendingTrace struct {
	round  int
	start  time.Time
	prompt string
	raw    []byte
}

type piDeferredPassTrace struct {
	traceStore *traces.TraceStore
	provider   string
	model      string
	logf       func(string, ...any)
	req        ReviewRequest
	traceID    string
	round      int
	start      time.Time
	prompt     string
	raw        []byte
}

type piTraceCollector struct {
	mu      sync.Mutex
	entries []piDeferredPassTrace
	writeFn func(context.Context, *traces.TraceStore, []traces.SpanRecord) (traces.WriteResult, error)
}

func (c *piTraceCollector) add(entry piDeferredPassTrace) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.entries = append(c.entries, entry)
	c.mu.Unlock()
}

func (c *piTraceCollector) drain() []piDeferredPassTrace {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	out := c.entries
	c.entries = nil
	c.mu.Unlock()
	return out
}

type piTraceCollectorKey struct{}

func withPiTraceCollector(ctx context.Context, c *piTraceCollector) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, piTraceCollectorKey{}, c)
}

func piTraceCollectorFromContext(ctx context.Context) (*piTraceCollector, bool) {
	if ctx == nil {
		return nil, false
	}
	c, ok := ctx.Value(piTraceCollectorKey{}).(*piTraceCollector)
	return c, ok && c != nil
}

func applyPiTelemetry(out *ReviewOutput, tel PiTelemetry, isPi bool, elapsedMs int64) {
	if out == nil || !isPi {
		return
	}
	out.Turns += tel.Turns
	out.ToolCalls += tel.ToolCallCount
	out.CacheReadTokens += tel.CacheReadTokens
	out.ReasoningTokens += tel.ReasoningTokens
	out.InputTokens += tel.InputTokens + tel.CacheReadTokens + tel.CacheWriteTokens
	out.OutputTokens += tel.OutputTokens + tel.ReasoningTokens
	if tel.DurationMs > 0 {
		out.DurationMs += tel.DurationMs
	} else if elapsedMs > 0 {
		out.DurationMs += elapsedMs
	}
	if tel.Model != "" {
		out.Model = tel.Model
	}
	if tel.Provider != "" {
		out.Provider = tel.Provider
	}
}

const (
	maxPiFollowUpInfraRetries     = 1
	defaultPiFollowUpRetryBackoff = 1 * time.Second
	piFollowUpRetryTraceStride    = 100
)

func (r *CLIRunner) effectiveFollowUpRetryDelay() time.Duration {
	if r == nil || r.followUpRetryDelay == 0 {
		return defaultPiFollowUpRetryBackoff
	}
	if r.followUpRetryDelay < 0 {
		return 0
	}
	return r.followUpRetryDelay
}

func sleepFollowUpRetry(ctx, runCtx context.Context, d time.Duration) error {
	if d <= 0 {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		return runCtx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-runCtx.Done():
		return runCtx.Err()
	case <-timer.C:
		return nil
	}
}

func copyRegularFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	tmpDst := dst + ".tmp"
	out, err := os.OpenFile(tmpDst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_ = in.Close()
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeInErr := in.Close()
	closeOutErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmpDst)
		return copyErr
	}
	if closeInErr != nil {
		_ = os.Remove(tmpDst)
		return closeInErr
	}
	if closeOutErr != nil {
		_ = os.Remove(tmpDst)
		return closeOutErr
	}
	if err := os.Rename(tmpDst, dst); err != nil {
		_ = os.Remove(tmpDst)
		return err
	}
	return nil
}

func snapshotPiSessionFile(tempDir string, round int) (hasSession bool, bakPath string, err error) {
	sessionPath := filepath.Join(tempDir, "review.jsonl")
	fi, err := os.Lstat(sessionPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	if !fi.Mode().IsRegular() {
		return false, "", fmt.Errorf("session path %q is not a regular file", sessionPath)
	}
	bak := filepath.Join(tempDir, fmt.Sprintf("review.jsonl.round%d.bak", round))
	if err := copyRegularFileAtomic(sessionPath, bak); err != nil {
		return false, "", err
	}
	return true, bak, nil
}

func restorePiSessionFile(tempDir string, hasSession bool, bakPath string) error {
	sessionPath := filepath.Join(tempDir, "review.jsonl")
	if !hasSession {
		if err := os.Remove(sessionPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return copyRegularFileAtomic(bakPath, sessionPath)
}

// ContentFilterRefusalCode is the stable machine-readable error
// classification emitted when an LLM provider rejects a review request due to
// a content-filter, safety-system, or cybersecurity policy refusal.
const ContentFilterRefusalCode = "content_filter_refusal"

// ErrContentFilterRefusal marks an LLM provider content-filter, safety,
// usage-policy, or cybersecurity refusal. It is intentionally NOT retryable
// via IsRetryableInfraError so automated runners fail fast and surface the
// refusal instead of blindly retrying or failing silently.
var ErrContentFilterRefusal = errors.New("autoreview: " + ContentFilterRefusalCode)

// ClassifyReviewError returns the stable machine-readable error classification
// for a review failure (currently "content_filter_refusal"), or "" if none applies.
func ClassifyReviewError(err error) string {
	if IsContentFilterRefusalError(err) {
		return ContentFilterRefusalCode
	}
	return ""
}

// IsContentFilterRefusalError reports whether err reflects an LLM provider
// content-filter, safety-system, usage-policy, or cybersecurity policy refusal.
func IsContentFilterRefusalError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrContentFilterRefusal) {
		return true
	}
	var ghErr *GitHubAPIError
	if errors.As(err, &ghErr) {
		return false
	}
	return isContentFilterRefusalMsg(err.Error())
}

// isContentFilterRefusalMsg reports whether an error/stream message reflects an
// LLM provider content-filter, safety-system, usage-policy, or cybersecurity
// policy refusal. Local tool/MCP errors and untrusted prompt blocks are excluded.
func isContentFilterRefusalMsg(msg string) bool {
	if strings.TrimSpace(msg) == "" {
		return false
	}
	low := strings.ToLower(msg)
	for _, localPrefix := range []string{
		"pi mcp tool failed:",
		"treedb mcp tool call(s) failed",
		"treedb mcp tool failure",
		"reported mcp tools unavailable",
		"summary reported mcp tools unavailable",
		"verify citations:",
		"verify claim_audit evidence:",
		"resolve repo dir:",
	} {
		if strings.Contains(low, localPrefix) {
			return false
		}
	}
	low = stripUntrustedPromptBlocks(low)
	if strings.TrimSpace(low) == "" {
		return false
	}
	for _, needle := range []string{
		"content_filter_refusal",
		"flagged for possible cybersecurity risk",
		"flagged for possible cybersecurity",
		"cybersecurity risk",
		"cybersecurity policy",
		"cybersecurity_policy_violation",
		"content_filter",
		"content_policy_violation",
		"usage_policy_violation",
		"flagged as potentially",
		"content policy",
		"usage policy",
		"usage policies",
		"safety system",
		"safety_system",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

// isContentPolicyRefusalError reports whether err reflects an LLM provider
// content, safety, usage, or cybersecurity policy refusal.
func isContentPolicyRefusalError(err error) bool {
	return IsContentFilterRefusalError(err)
}

func isFollowUpContentPolicyRefusal(tel PiTelemetry, piErr error, stderr string) bool {
	if piErr == nil || tel.MCPFailure || tel.MCPFailureReason != "" || tel.PendingToolCalls > 0 {
		return false
	}
	errStr := piErr.Error()
	if tel.TreeDBToolErrorCount > 0 && (tel.TreeDBToolSuccessCount == 0 || strings.Contains(errStr, "treedb MCP tool failure")) {
		return false
	}
	if claimsMCPUnavailable(errStr) || strings.Contains(errStr, "reported MCP tools unavailable") {
		return false
	}
	if isContentPolicyRefusalError(piErr) {
		return true
	}
	if strings.TrimSpace(tel.ErrorMessage) != "" {
		return isContentPolicyRefusalError(errors.New(tel.ErrorMessage))
	}
	if (tel.StopReason == "error" || tel.StopReason == "aborted") &&
		strings.TrimSpace(stderr) != "" {
		return isContentPolicyRefusalError(errors.New(stderr))
	}
	return false
}

func countInitialPiTreeDBSuccesses(rawOutput string) int {
	trimmed := bytes.TrimSpace([]byte(rawOutput))
	if len(trimmed) == 0 {
		return 0
	}
	tel, isPi, err := parsePiJSONStream(trimmed)
	if !isPi || err != nil {
		return 0
	}
	return tel.TreeDBToolSuccessCount
}

func isFollowUpPureClientParamValidationErr(initialTreeDBSuccesses int, runErr error, ctxErr error, tel PiTelemetry, piErr error) bool {
	return initialTreeDBSuccesses > 0 &&
		runErr == nil &&
		ctxErr == nil &&
		piErr != nil &&
		tel.MCPFailureReason == "" &&
		tel.TreeDBToolSuccessCount == 0 &&
		tel.TreeDBToolErrorCount > 0 &&
		tel.AllTreeDBErrorsClientValidation
}

// runPiFollowUpRounds executes up to 2 bounded delta follow-up rounds
// (FollowUpConfirm then FollowUpCrossFile — never Stage 3) against the same
// isolated tempDir and session file, updating out via FindingAccumulator.
func runPiFollowUpRounds(
	ctx context.Context,
	runCtx context.Context,
	r *CLIRunner,
	req ReviewRequest,
	env []string,
	tempDir string,
	out ReviewOutput,
	initialToolCalls int,
	pendingTraces *[]piPendingTrace,
) (ReviewOutput, error) {
	stages := []FollowUpStage{FollowUpConfirm, FollowUpCrossFile}
	maxRounds := r.MaxFollowupRounds
	if maxRounds > len(stages) {
		maxRounds = len(stages)
	}
	if maxRounds <= 0 || tempDir == "" {
		return out, nil
	}

	acc := NewFindingAccumulator(out.Findings)
	totalToolCalls := initialToolCalls
	initialTreeDBSuccesses := countInitialPiTreeDBSuccesses(out.RawOutput)
	policy := DefaultFollowUpPolicy()
	policy.MaxRounds = maxRounds
	// Preserve caller's existing ReviewOutput fields on empty follow-up or deadline.
	for round := 1; round <= maxRounds; round++ {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ReviewOutput{}, ctx.Err()
		}
		if runCtx.Err() != nil {
			if r.Logf != nil {
				r.Logf("autoreview: skipping pi follow-up round %d (%s): %v", round, stages[round-1], runCtx.Err())
			}
			break
		}

		stage := stages[round-1]
		prompt := BuildDeltaFollowUpPrompt(stage, req.Repo, req.HeadSHA, acc.CompactIndex())
		fuCmd := (piHarness{}).buildFollowUpCommand(r, tempDir, prompt)

		hasSession, sessionBak, sessionSnapErr := snapshotPiSessionFile(tempDir, round)
		cleanupBak := func() {
			if sessionBak != "" {
				_ = os.Remove(sessionBak)
			}
		}

		var (
			finalTel               PiTelemetry
			attemptSucceeded       bool
			clientParamErrRecovery bool
			stopFollowUps          bool
			confirmedFailureErr    error
		)
		for attempt := 0; attempt <= maxPiFollowUpInfraRetries; attempt++ {
			start := time.Now()
			cmd := exec.CommandContext(runCtx, fuCmd.Bin, fuCmd.Args...)
			cmd.Env = env
			if strings.TrimSpace(req.RepoDir) != "" {
				cmd.Dir = req.RepoDir
			}
			cmd.Stdin = bytes.NewReader(fuCmd.StdinData)
			configureProcessGroup(cmd)

			stdout := &limitedBuffer{limit: maxRunnerStdoutBytes}
			stderr := &limitedBuffer{limit: maxRunnerStderrBytes}
			cmd.Stdout = stdout
			cmd.Stderr = stderr

			runErr := cmd.Run()
			elapsedMs := time.Since(start).Milliseconds()

			// Capture trace payload now and flush after deadline-bound review work
			// so a slow TraceStore never steals budget from subsequent follow-up rounds.
			// Offset trace round on retries so deterministic SpanIDs do not collide.
			if pendingTraces != nil && r.TraceStore != nil && stdout.buf.Len() > 0 {
				rawCopy := append([]byte(nil), stdout.buf.Bytes()...)
				*pendingTraces = append(*pendingTraces, piPendingTrace{
					round:  round + attempt*piFollowUpRetryTraceStride,
					start:  start,
					prompt: prompt,
					raw:    rawCopy,
				})
			}

			// Parse captured Pi events once and accumulate available billable usage
			// before branching on exit error, structured error, or deadline timeout.
			tel, isPi, piErr := parsePiJSONStream(stdout.buf.Bytes())
			applyPiTelemetry(&out, tel, isPi, elapsedMs)
			if isPi {
				totalToolCalls += tel.ToolCallCount
			}

			if ovErr := extractPiStdoutOverflowError(stdout.truncated); ovErr != nil {
				cleanupBak()
				return out, ovErr
			}

			var roundPiErr error
			if runErr != nil {
				if errors.Is(ctx.Err(), context.Canceled) {
					cleanupBak()
					return ReviewOutput{}, ctx.Err()
				}
				if isPi && piErr != nil && (!errors.Is(runCtx.Err(), context.DeadlineExceeded) || tel.ConfirmedFailure) {
					roundPiErr = piErr
				} else {
					if confirmedFailureErr != nil {
						cleanupBak()
						return out, fmt.Errorf("autoreview: pi follow-up round %d (%s) failed: %w", round, stage, confirmedFailureErr)
					}
					if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
						if r.Logf != nil {
							r.Logf("autoreview: pi follow-up round %d (%s) timed out; keeping accumulated findings", round, stage)
						}
					} else if r.Logf != nil {
						r.Logf("autoreview: pi follow-up round %d (%s) exited %v; keeping accumulated findings", round, stage, runErr)
					}
					stopFollowUps = true
					break
				}
			} else if !isPi {
				if confirmedFailureErr != nil {
					cleanupBak()
					return out, fmt.Errorf("autoreview: pi follow-up round %d (%s) failed: %w", round, stage, confirmedFailureErr)
				}
				if r.Logf != nil {
					r.Logf("autoreview: pi follow-up round %d (%s) emitted no Pi events; keeping accumulated findings", round, stage)
				}
				stopFollowUps = true
				break
			} else if piErr != nil {
				roundPiErr = piErr
			}

			if roundPiErr == nil {
				finalTel = tel
				attemptSucceeded = true
				break
			}

			if errors.Is(ctx.Err(), context.Canceled) {
				cleanupBak()
				return ReviewOutput{}, ctx.Err()
			}
			if confirmedFailureErr == nil && isFollowUpPureClientParamValidationErr(initialTreeDBSuccesses, runErr, ctx.Err(), tel, roundPiErr) {
				if r.Logf != nil {
					r.Logf("autoreview: pi follow-up round %d (%s) hit %d client-parameter MCP validation error(s) with 0 round successes after %d round-0 treedb success(es); preserving review without outage retry",
						round, stage, tel.TreeDBToolErrorCount, initialTreeDBSuccesses)
				}
				finalTel = tel
				attemptSucceeded = true
				clientParamErrRecovery = true
				break
			}

			isRefusal := isFollowUpContentPolicyRefusal(tel, roundPiErr, stderr.String())
			if !isRefusal && confirmedFailureErr == nil {
				confirmedFailureErr = roundPiErr
			}
			canRetry := attempt < maxPiFollowUpInfraRetries &&
				sessionSnapErr == nil &&
				!IsProviderQuotaExhaustedError(roundPiErr) &&
				(IsRetryableInfraError(roundPiErr) || isRefusal) &&
				ctx.Err() == nil &&
				runCtx.Err() == nil
			if canRetry {
				if r.Logf != nil {
					r.Logf("autoreview: pi follow-up round %d (%s) transient failure (retrying %d/%d): %v",
						round, stage, attempt+1, maxPiFollowUpInfraRetries, roundPiErr)
				}
				if sErr := sleepFollowUpRetry(ctx, runCtx, r.effectiveFollowUpRetryDelay()); sErr == nil {
					if rErr := restorePiSessionFile(tempDir, hasSession, sessionBak); rErr == nil {
						continue
					} else if r.Logf != nil {
						r.Logf("autoreview: pi follow-up round %d (%s) session restore failed before retry: %v", round, stage, rErr)
					}
				} else if errors.Is(ctx.Err(), context.Canceled) {
					cleanupBak()
					return ReviewOutput{}, ctx.Err()
				}
			}

			if errors.Is(ctx.Err(), context.Canceled) {
				cleanupBak()
				return ReviewOutput{}, ctx.Err()
			}
			if isRefusal && confirmedFailureErr == nil {
				if r.Logf != nil {
					r.Logf("autoreview: pi follow-up round %d (%s) hit content/safety policy refusal after %d attempt(s); keeping %d accumulated finding(s): %v",
						round, stage, attempt+1, len(out.Findings), roundPiErr)
				}
				stopFollowUps = true
				break
			}
			if confirmedFailureErr != nil {
				cleanupBak()
				return out, fmt.Errorf("autoreview: pi follow-up round %d (%s) failed: %w", round, stage, confirmedFailureErr)
			}
			cleanupBak()
			return out, fmt.Errorf("autoreview: pi follow-up round %d (%s) failed: %w", round, stage, roundPiErr)
		}
		cleanupBak()
		if stopFollowUps || !attemptSucceeded {
			break
		}

		delta, dErr := ParseStrictFindingDelta([]byte(finalTel.LastAssistantText))
		if dErr != nil {
			if confirmedFailureErr != nil {
				return out, fmt.Errorf("autoreview: pi follow-up round %d (%s) failed: %w", round, stage, confirmedFailureErr)
			}
			if clientParamErrRecovery {
				if r.Logf != nil {
					r.Logf("autoreview: pi follow-up round %d (%s) hit client-parameter MCP validation error(s) with no valid delta (%v); keeping %d accumulated finding(s)",
						round, stage, dErr, len(out.Findings))
				}
				break
			}
			out.FollowupRounds++
			if r.Logf != nil {
				r.Logf("autoreview: pi follow-up round %d (%s) delta parse warning: %v; keeping accumulated findings", round, stage, dErr)
			}
			break
		}
		out.FollowupRounds++
		stats := acc.Apply(delta)
		out.RemovedCount += stats.Removed
		out.Findings = acc.Findings()
		if ds := strings.TrimSpace(delta.Summary); ds != "" {
			out.Summary = ds
		} else if stats.Added > 0 || stats.Updated > 0 || stats.Removed > 0 {
			if len(out.Findings) == 0 {
				out.Summary = "No actionable defects found."
			} else {
				out.Summary = fmt.Sprintf("Review found %d actionable finding(s).", len(out.Findings))
			}
		}
		var nextStage FollowUpStage
		if round < maxRounds {
			nextStage = stages[round]
		}
		if policy.ShouldStopAfterStage(round, stage, nextStage, delta, totalToolCalls) {
			break
		}
	}
	return out, nil
}

const (
	piTraceWriteTimeout     = 5 * time.Second
	piTraceWriteMaxRetries  = traces.DefaultIngestMaxRetries
	piTraceWriteBaseBackoff = traces.DefaultIngestRetryBackoff
	piTraceWriteMaxBackoff  = 1 * time.Second
)

func isRetriablePiTraceWriteErr(err error) bool {
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if backenddb.CommitPublicationAccepted(err) ||
		errors.Is(err, collections.ErrCommitAmbiguous) ||
		errors.Is(err, collections.ErrRecoveryRequired) ||
		errors.Is(err, backenddb.ErrRecoveryRequired) {
		return false
	}
	return true
}

func writePiTraceSpansWithRetry(
	ctx context.Context,
	writeFn func(context.Context, []traces.SpanRecord) (traces.WriteResult, error),
	spans []traces.SpanRecord,
	attemptTimeout time.Duration,
	maxRetries int,
	baseBackoff time.Duration,
) (res traces.WriteResult, attempts int, err error) {
	if len(spans) == 0 || writeFn == nil {
		return traces.WriteResult{}, 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	baseCtx := context.WithoutCancel(ctx)
	if attemptTimeout <= 0 {
		attemptTimeout = piTraceWriteTimeout
	}
	if maxRetries < 0 {
		maxRetries = 0
	}
	if baseBackoff <= 0 {
		baseBackoff = piTraceWriteBaseBackoff
	}
	for attempt := 0; ; attempt++ {
		attempts = attempt + 1
		wCtx, cancel := context.WithTimeout(baseCtx, attemptTimeout)
		res, err = writeFn(wCtx, spans)
		cancel()
		if err == nil || attempt >= maxRetries || !isRetriablePiTraceWriteErr(err) || res.Accepted > 0 {
			return res, attempts, err
		}
		delay := baseBackoff
		for i := 0; i < attempt && delay < piTraceWriteMaxBackoff; i++ {
			if delay > piTraceWriteMaxBackoff/2 {
				delay = piTraceWriteMaxBackoff
				break
			}
			delay *= 2
		}
		if delay > piTraceWriteMaxBackoff {
			delay = piTraceWriteMaxBackoff
		}
		if delay > attemptTimeout {
			delay = attemptTimeout
		}
		timer := time.NewTimer(delay)
		<-timer.C
	}
}

func (r *CLIRunner) persistPiTraceSpans(ctx context.Context, req ReviewRequest, traceID string, round int, start time.Time, prompt string, raw []byte) bool {
	if r == nil {
		return false
	}
	return persistPiTraceSpansWithWriteFn(ctx, r.TraceStore, r.Provider, r.Model, r.Logf, req, traceID, round, start, prompt, raw, nil)
}

func persistPiTraceSpansWithWriteFn(
	ctx context.Context,
	ts *traces.TraceStore,
	provider, model string,
	logf func(string, ...any),
	req ReviewRequest,
	traceID string,
	round int,
	start time.Time,
	prompt string,
	raw []byte,
	writeOverride func(context.Context, *traces.TraceStore, []traces.SpanRecord) (traces.WriteResult, error),
) bool {
	if ts == nil || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	normTID := traces.DeriveTraceID(traceID)
	rootSpanID := traces.DeriveRootSpanID("autoreview:" + normTID)
	sessionID := ""
	if strings.TrimSpace(req.Repo) != "" && req.PRNumber > 0 && strings.TrimSpace(req.HeadSHA) != "" {
		sessionID = ReviewRecordID(req.Repo, req.PRNumber, req.HeadSHA)
	} else if normTID != "" {
		sessionID = normTID
	}
	spans, err := traces.ConvertPiJSONStreamToSpans(raw, traces.PiStreamMeta{
		TraceID:      normTID,
		ParentSpanID: rootSpanID,
		SessionID:    sessionID,
		AgentID:      "autoreview-pi",
		Repo:         NormalizeRepoPattern(req.Repo),
		Provider:     strings.TrimSpace(provider),
		Model:        strings.TrimSpace(model),
		Prompt:       prompt,
		StartTime:    start,
		Round:        round,
	})
	if err != nil {
		if logf != nil {
			logf("autoreview: convert pi trace spans failed (round=%d): %v", round, err)
		}
		return false
	}
	if len(spans) == 0 {
		return false
	}
	writeFn := ts.WriteSpans
	if writeOverride != nil {
		writeFn = func(wCtx context.Context, batch []traces.SpanRecord) (traces.WriteResult, error) {
			return writeOverride(wCtx, ts, batch)
		}
	}
	wRes, attempts, err := writePiTraceSpansWithRetry(
		ctx,
		writeFn,
		spans,
		piTraceWriteTimeout,
		piTraceWriteMaxRetries,
		piTraceWriteBaseBackoff,
	)
	if err != nil {
		if logf != nil {
			if wRes.Accepted > 0 {
				logf("autoreview: persist pi trace spans post-insert error (round=%d, accepted=%d): %v", round, wRes.Accepted, err)
			} else if attempts > 1 {
				logf("autoreview: persist pi trace spans failed (round=%d) after %d attempts: %v", round, attempts, err)
			} else {
				logf("autoreview: persist pi trace spans failed (round=%d): %v", round, err)
			}
		}
		return wRes.Accepted > 0
	}
	return wRes.Accepted > 0
}

func (r *CLIRunner) persistPiReviewRootSpan(ctx context.Context, req ReviewRequest, traceID string, start, end time.Time, out ReviewOutput, retErr error) bool {
	if r == nil || r.TraceStore == nil {
		return false
	}
	model := strings.TrimSpace(out.Model)
	if model == "" {
		model = strings.TrimSpace(r.Model)
	}
	provider := strings.TrimSpace(out.Provider)
	if provider == "" {
		provider = strings.TrimSpace(r.Provider)
	}
	return persistPiReviewRootSpan(ctx, r.TraceStore, req, traceID, start, end, provider, model, retErr, r.Logf)
}

func persistPiReviewRootSpan(
	ctx context.Context,
	ts *traces.TraceStore,
	req ReviewRequest,
	traceID string,
	start, end time.Time,
	provider, model string,
	retErr error,
	logf func(string, ...any),
) bool {
	return persistPiReviewRootSpanWithWriteFn(ctx, ts, req, traceID, start, end, provider, model, retErr, logf, nil)
}

func persistPiReviewRootSpanWithWriteFn(
	ctx context.Context,
	ts *traces.TraceStore,
	req ReviewRequest,
	traceID string,
	start, end time.Time,
	provider, model string,
	retErr error,
	logf func(string, ...any),
	writeOverride func(context.Context, *traces.TraceStore, []traces.SpanRecord) (traces.WriteResult, error),
) bool {
	if ts == nil || strings.TrimSpace(traceID) == "" {
		return false
	}
	normTID := traces.DeriveTraceID(traceID)
	rootSpanID := traces.DeriveRootSpanID("autoreview:" + normTID)
	sessionID := ""
	if strings.TrimSpace(req.Repo) != "" && req.PRNumber > 0 && strings.TrimSpace(req.HeadSHA) != "" {
		sessionID = ReviewRecordID(req.Repo, req.PRNumber, req.HeadSHA)
	} else {
		sessionID = normTID
	}
	// Use wall-clock review duration captured before trace flushing so the
	// synthetic root always encompasses shell startup, tool waits, gaps, and
	// citation verification rather than ending before child spans.
	durMs := end.Sub(start).Milliseconds()
	if durMs < 0 {
		durMs = 0
	}
	status := "ok"
	errMsg := ""
	if retErr != nil {
		status = "error"
		errMsg = retErr.Error()
	}
	// Leave token counters unset on the synthetic root span so GetTraceTree and
	// trace rollups do not double-count usage recorded on child Pi chat spans.
	writeFn := ts.WriteSpans
	if writeOverride != nil {
		writeFn = func(wCtx context.Context, batch []traces.SpanRecord) (traces.WriteResult, error) {
			return writeOverride(wCtx, ts, batch)
		}
	}
	wRes, attempts, err := writePiTraceSpansWithRetry(
		ctx,
		writeFn,
		[]traces.SpanRecord{{
			TraceID:      normTID,
			SpanID:       rootSpanID,
			SessionID:    sessionID,
			AgentID:      "autoreview-pi",
			Client:       "pi",
			Repo:         NormalizeRepoPattern(req.Repo),
			OpName:       "autoreview",
			Provider:     strings.TrimSpace(provider),
			Model:        strings.TrimSpace(model),
			Status:       status,
			StartNs:      start.UTC().UnixNano(),
			DurationMs:   durMs,
			ErrorMessage: errMsg,
		}},
		piTraceWriteTimeout,
		piTraceWriteMaxRetries,
		piTraceWriteBaseBackoff,
	)
	if err != nil {
		if logf != nil {
			if wRes.Accepted > 0 {
				logf("autoreview: persist pi review root span post-insert error (accepted=%d): %v", wRes.Accepted, err)
			} else if attempts > 1 {
				logf("autoreview: persist pi review root span failed after %d attempts: %v", attempts, err)
			} else {
				logf("autoreview: persist pi review root span failed: %v", err)
			}
		}
		return wRes.Accepted > 0
	}
	return wRes.Accepted > 0
}

func (r *CLIRunner) preparePiTempAgentDir(mcpURL, traceID string, baseEnv []string) (string, error) {
	authSrc := r.resolvePiAuthPath(baseEnv)
	authExists := false
	if authSrc != "" {
		if info, err := os.Stat(authSrc); err == nil && !info.IsDir() {
			authExists = true
		}
	}

	provider := strings.ToLower(strings.TrimSpace(r.Provider))
	if !authExists && !hasPiAPIKeyForProvider(provider, baseEnv) {
		if provider == "" {
			return "", fmt.Errorf("autoreview: pi auth.json not found at %q and no supported API key env var is set", authSrc)
		}
		return "", fmt.Errorf("autoreview: pi auth.json not found at %q (required for provider %q when no matching API key env var is set)", authSrc, provider)
	}

	tempDir, err := os.MkdirTemp("", "treedb-pi-agent-*")
	if err != nil {
		return "", fmt.Errorf("autoreview: create pi temp agent dir: %w", err)
	}
	cleanup := func(cause error) (string, error) {
		_ = os.RemoveAll(tempDir)
		return "", cause
	}

	// Symlink auth.json rather than copying so Pi's auth-storage.js uses
	// proper-lockfile on the resolved target path across concurrent workers.
	if authExists {
		target := authSrc
		if abs, err := filepath.Abs(authSrc); err == nil && abs != "" {
			target = abs
		}
		if resolved, err := filepath.EvalSymlinks(target); err == nil && resolved != "" {
			target = resolved
		}
		if err := os.Symlink(target, filepath.Join(tempDir, "auth.json")); err != nil {
			return cleanup(fmt.Errorf("autoreview: symlink pi auth.json: %w", err))
		}
	}

	if err := os.WriteFile(filepath.Join(tempDir, "settings.json"), []byte("{}"), 0o600); err != nil {
		return cleanup(fmt.Errorf("autoreview: write pi settings.json: %w", err))
	}

	cfg := piMCPConfigFile{
		MCPServers: map[string]piMCPServerEntry{},
	}
	if mcpURL != "" {
		entry := piMCPServerEntry{
			URL:      mcpURL,
			Exposure: "direct",
		}
		headers := make(map[string]string)
		if auth := strings.TrimSpace(r.MCPAuthHeader); auth != "" {
			headers["Authorization"] = auth
		}
		if tid := strings.ToLower(strings.TrimSpace(traceID)); tid != "" {
			normTID := traces.DeriveTraceID(tid)
			parentID := traces.DeriveRootSpanID("autoreview:" + normTID)
			headers["X-TreeDB-Trace-ID"] = normTID
			headers["traceparent"] = fmt.Sprintf("00-%s-%s-01", normTID, parentID)
		}
		if len(headers) > 0 {
			entry.Headers = headers
		}
		cfg.MCPServers["treedb"] = entry
	}
	data, err := marshalNoEscapeHTML(cfg)
	if err != nil {
		return cleanup(fmt.Errorf("autoreview: marshal pi mcp.json: %w", err))
	}
	if err := os.WriteFile(filepath.Join(tempDir, "mcp.json"), data, 0o600); err != nil {
		return cleanup(fmt.Errorf("autoreview: write pi mcp.json: %w", err))
	}
	return tempDir, nil
}

func (r *CLIRunner) resolvePiAuthPath(baseEnv []string) string {
	if h := strings.TrimSpace(r.RealHome); h != "" {
		return filepath.Join(h, ".pi", "agent", "auth.json")
	}
	if piDir := lookupEnvValue(baseEnv, "PI_CODING_AGENT_DIR"); piDir != "" {
		return filepath.Join(piDir, "auth.json")
	}
	if home := r.effectiveRealHome(); home != "" {
		return filepath.Join(home, ".pi", "agent", "auth.json")
	}
	return ""
}

func lookupEnvValue(env []string, key string) string {
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, key) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func hasPiAPIKeyForProvider(provider string, env []string) bool {
	has := func(k string) bool { return lookupEnvValue(env, k) != "" }
	switch provider {
	case "openai-codex":
		// OAuth-only provider: always requires auth.json.
		return false
	case "openai":
		return has("OPENAI_API_KEY")
	case "openrouter":
		return has("OPENROUTER_API_KEY")
	case "anthropic":
		return has("ANTHROPIC_API_KEY")
	case "mistral":
		return has("MISTRAL_API_KEY")
	case "google", "gemini":
		return has("GEMINI_API_KEY")
	case "xai":
		return has("XAI_API_KEY")
	case "":
		return has("OPENAI_API_KEY") ||
			has("OPENROUTER_API_KEY") ||
			has("ANTHROPIC_API_KEY") ||
			has("MISTRAL_API_KEY") ||
			has("GEMINI_API_KEY") ||
			has("XAI_API_KEY")
	default:
		return false
	}
}

func isPiEventType(typ string) bool {
	switch typ {
	case "message_end", "tool_execution_start", "tool_execution_end":
		return true
	default:
		return false
	}
}

func isTreeDBMCPToolName(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	if low == "" {
		return false
	}
	return strings.HasPrefix(low, "mcp__treedb__") || strings.HasPrefix(low, "treedb__") || strings.HasPrefix(low, "treedb_")
}

func treeDBMCPToolBaseName(name string) string {
	low := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{"mcp__treedb__", "treedb__", "treedb_"} {
		if strings.HasPrefix(low, prefix) {
			return strings.TrimPrefix(low, prefix)
		}
	}
	return ""
}

// isCommitPinCheckedTreeDBTool reports whether name is a TreeDB MCP read tool
// that enforces clean, non-invalidated commit-pinned base state when given ref.
func isCommitPinCheckedTreeDBTool(name string) bool {
	switch treeDBMCPToolBaseName(name) {
	case "review_context", "get_file_context", "search_code", "phrase_search", "find_symbol", "code_graph", "doc_graph", "batch_query":
		return true
	default:
		return false
	}
}

// isMidSyncBaseInvalidation reports whether text matches the transient
// fail-closed error emitted while a repository's base index is mid-sync.
func isMidSyncBaseInvalidation(text string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(text)), "invalidated by an in-progress")
}

// isPureMidSyncBaseInvalidation reports whether text reflects only a transient
// mid-sync base-index invalidation (with no dirty-tree, server-outage, or
// unrelated permanent/HTTP failure markers combined in the same message).
func isPureMidSyncBaseInvalidation(text string) bool {
	low := strings.ToLower(strings.TrimSpace(text))
	if !strings.Contains(low, "invalidated by an in-progress") {
		return false
	}
	if strings.Count(low, "failed closed") > 1 {
		return false
	}
	if claimsMCPUnavailable(low) {
		return false
	}
	for _, other := range []string{
		"clean git working tree",
		"mcp tools unavailable",
		"retryable runner error",
		"http 500", "500 internal server error", "status 500",
		"http 502", "502 bad gateway", "status 502",
		"http 503", "503 service unavailable", "status 503",
		"http 504", "504 gateway timeout", "status 504",
		"http 429", "rate limit",
		"connection refused", "econnrefused",
		"connection reset", "econnreset",
		"fetch failed",
		"timeout", "timed out", "deadline exceeded",
	} {
		if strings.Contains(low, other) {
			return false
		}
	}
	return true
}

type verifiedCommitSnapshot struct {
	repo           string
	verifiedCommit string
}

func parseVerifiedCommitSnapshot(raw []byte) (verifiedCommitSnapshot, bool) {
	var (
		hasSnap  bool
		hasDrift bool
		drift    bool
		snap     verifiedCommitSnapshot
		scratch  []byte
	)
	if err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) != "snapshot" || dt != jsonparser.Object {
			return nil
		}
		hasSnap = true
		return jsoncodec.DecodeObject(val, func(sk, sv []byte, sdt jsonparser.ValueType) error {
			switch string(sk) {
			case "drift":
				if sdt == jsonparser.Boolean {
					drift, _ = jsoncodec.Bool(sv, sdt)
					hasDrift = true
				}
			case "verified_commit":
				if sdt == jsonparser.String {
					snap.verifiedCommit, _ = jsoncodec.String(sv, sdt, &scratch)
				}
			case "repo":
				if sdt == jsonparser.String {
					snap.repo, _ = jsoncodec.String(sv, sdt, &scratch)
				}
			}
			return nil
		})
	}); err != nil {
		return verifiedCommitSnapshot{}, false
	}
	if !hasSnap || !hasDrift || drift || strings.TrimSpace(snap.verifiedCommit) == "" {
		return verifiedCommitSnapshot{}, false
	}
	snap.repo = normalizeRepoKey(snap.repo)
	return snap, true
}

func normalizeRepoKey(repo string) string {
	return strings.ToLower(strings.TrimSpace(repo))
}

func extractRepoFromToolArgs(val []byte, dt jsonparser.ValueType) string {
	var (
		repo    string
		scratch []byte
	)
	if dt == jsonparser.String {
		s, err := jsoncodec.String(val, dt, &scratch)
		if err != nil {
			return ""
		}
		raw := bytes.TrimSpace([]byte(s))
		if len(raw) == 0 || raw[0] != '{' || !jsoncodec.Valid(raw) {
			return ""
		}
		val = raw
		dt = jsonparser.Object
	}
	if dt != jsonparser.Object {
		return ""
	}
	_ = jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
		if string(k) == "repo" && vdt == jsonparser.String {
			repo, _ = jsoncodec.String(v, vdt, &scratch)
		}
		return nil
	})
	return normalizeRepoKey(repo)
}

type batchSyncOutcome struct {
	verifiedRepos map[string]struct{}
	syncFailures  map[string]string
	permFailure   string
}

// inspectToolResultSyncOutcome inspects a successful outer tool result for
// verified non-drifting commit-pinned snapshots (directly or inside batch_query
// results[]) and records any nested mid-sync invalidations inside batch_query
// sub-results (which return ok:false even when the outer MCP call succeeded).
func inspectToolResultSyncOutcome(text, callRepo string) batchSyncOutcome {
	out := batchSyncOutcome{}
	raw := bytes.TrimSpace([]byte(text))
	if len(raw) == 0 || raw[0] != '{' || !jsoncodec.Valid(raw) {
		return out
	}
	normCallRepo := normalizeRepoKey(callRepo)
	if snap, ok := parseVerifiedCommitSnapshot(raw); ok {
		r := snap.repo
		if r == "" {
			r = normCallRepo
		}
		if r != "" {
			out.verifiedRepos = map[string]struct{}{r: {}}
		}
		return out
	}
	var scratch []byte
	_ = jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) != "results" || dt != jsonparser.Array {
			return nil
		}
		return jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
			if edt != jsonparser.Object {
				return nil
			}
			var (
				ok       bool
				errStr   string
				elemRepo string
				subRes   []byte
			)
			_ = jsoncodec.DecodeObject(elem, func(ek, ev []byte, svdt jsonparser.ValueType) error {
				switch string(ek) {
				case "ok":
					if svdt == jsonparser.Boolean {
						ok, _ = jsoncodec.Bool(ev, svdt)
					}
				case "error":
					if svdt == jsonparser.String {
						errStr, _ = jsoncodec.String(ev, svdt, &scratch)
					}
				case "repo":
					if svdt == jsonparser.String {
						elemRepo, _ = jsoncodec.String(ev, svdt, &scratch)
					}
				case "result":
					if svdt == jsonparser.Object {
						subRes = ev
					}
				}
				return nil
			})
			subRepo := normalizeRepoKey(elemRepo)
			if subRepo == "" {
				subRepo = normCallRepo
			}
			if !ok {
				if isMidSyncBaseInvalidation(errStr) {
					if isPureMidSyncBaseInvalidation(errStr) {
						if out.syncFailures == nil {
							out.syncFailures = make(map[string]string)
						}
						out.syncFailures[subRepo] = strings.TrimSpace(errStr)
					} else if out.permFailure == "" {
						out.permFailure = strings.TrimSpace(errStr)
					}
				}
				return nil
			}
			if len(subRes) > 0 {
				if snap, sOK := parseVerifiedCommitSnapshot(subRes); sOK {
					r := snap.repo
					if r == "" {
						r = subRepo
					}
					if r != "" {
						if out.verifiedRepos == nil {
							out.verifiedRepos = make(map[string]struct{})
						}
						out.verifiedRepos[r] = struct{}{}
					}
				}
			}
			return nil
		})
	})
	return out
}

// isBadRequestedGitRefError reports whether low reflects a caller/model-supplied
// invalid or nonexistent git ref (e.g. `resolve git ref "v0.1.24": ... Needed a
// single revision`) rather than a transient sync, invalidation, missing PR ref,
// or server outage.
func isBadRequestedGitRefError(low string) bool {
	if !strings.Contains(low, "resolve git ref") {
		return false
	}
	for _, transient := range []string{
		"invalidated by an in-progress",
		"clean git working tree",
		"couldn't find remote ref refs/pull/",
		"store unavailable",
		"base index changed concurrently",
		"timed out",
		"timeout",
		"deadline exceeded",
		"connection refused",
		"connection reset",
		"http 500",
		"http 502",
		"http 503",
		"http 504",
		"http 429",
	} {
		if strings.Contains(low, transient) {
			return false
		}
	}
	for _, badRef := range []string{
		"needed a single revision",
		"unknown revision",
		"bad revision",
		"not a valid object name",
		"ambiguous argument",
	} {
		if strings.Contains(low, badRef) {
			return true
		}
	}
	return false
}

// isReviewContextParamFailedClosed reports whether low reflects a pure
// client-parameter validation rejection emitted by review_context's option
// validator ("review_context failed closed: ...") with no server, store,
// sync, or transport failure markers combined in the same message.
func isReviewContextParamFailedClosed(low string) bool {
	if !strings.Contains(low, "review_context failed closed:") {
		return false
	}
	if strings.Count(low, "failed closed") > 1 {
		return false
	}
	if claimsMCPUnavailable(low) {
		return false
	}
	for _, nonParam := range []string{
		"store is unavailable",
		"store unavailable",
		"store closed",
		"repository directory is unavailable",
		"repo not registered",
		"not registered",
		"invalidated by an in-progress",
		"clean git working tree",
		"base index changed concurrently",
		"couldn't find remote ref refs/pull/",
		"timed out",
		"timeout",
		"deadline exceeded",
		"connection refused",
		"econnrefused",
		"connection reset",
		"econnreset",
		"fetch failed",
		"http 500", "500 internal server error", "status 500",
		"http 502", "502 bad gateway", "status 502",
		"http 503", "503 service unavailable", "status 503",
		"http 504", "504 gateway timeout", "status 504",
		"http 429", "rate limit",
		"unexpected eof", "stream eof", "socket hang up", "transport closed", "stream closed",
	} {
		if strings.Contains(low, nonParam) {
			return false
		}
	}
	for _, paramErr := range []string{
		"ref is required",
		"invalid base_ref",
		"invalid git ref",
		"flag-like ref",
		"depth must be ",
	} {
		if strings.Contains(low, paramErr) {
			return true
		}
	}
	return false
}

var (
	treeDBParamRequiredRe = regexp.MustCompile(`(?:\b(?:parameter|param|argument|arg|field)\s+["'` + "`" + `]?[a-z0-9_.\[\]-]+["'` + "`" + `]?|\b(?:path(?:\s+or\s+paths)?|paths(?:\[\d+\]\.path)?|query(?:\s+or\s+queries)?|queries|phrase(?:\s+or\s+phrases)?|phrases|name(?:\s+or\s+names)?|names|symbol(?:\s+or\s+symbols)?|symbols|ref|base_ref|view|number|trace_id|action|id)\b)\s+is\s+required\b`)
	treeDBEOFWordRe       = regexp.MustCompile(`\beof\b`)
)

// isPureTreeDBClientParamValidationError reports whether a failed treedb MCP
// tool result is strictly a client-supplied parameter/argument validation
// rejection (e.g. review_context called without required base_ref/ref or
// unknown view, or JSON-RPC -32602 Invalid params) rather than a daemon outage,
// transport failure, unregistered repo, mid-sync invalidation, or store error.
func isPureTreeDBClientParamValidationError(toolName, resText string) bool {
	if !isTreeDBMCPToolName(toolName) {
		return false
	}
	trimmed := strings.TrimSpace(resText)
	if trimmed == "" {
		return false
	}
	if detectPiMCPFailure(trimmed) != "" || isRetryableMCPToolInfraError(trimmed) || claimsMCPUnavailable(trimmed) {
		return false
	}
	low := strings.ToLower(trimmed)
	for _, nonParam := range []string{
		"not registered",
		"unknown repo",
		"unknown repository",
		"store is unavailable",
		"store unavailable",
		"store closed",
		"database is closed",
		"db is closed",
		"unavailable",
		"not available",
		"offline",
		"unreachable",
		"disconnected",
		"shutting down",
		"restarting",
		"snapshot does not match requested commits",
		"permission denied",
		"unauthorized",
		"forbidden",
		"authentication",
		"auth required",
		"http 401",
		"http 403",
		"internal error",
		"-32603",
		"panic",
		"nil pointer",
		"context canceled",
		"context cancelled",
	} {
		if strings.Contains(low, nonParam) {
			return false
		}
	}
	if treeDBEOFWordRe.MatchString(low) {
		return false
	}

	if treeDBMCPToolBaseName(toolName) == "review_context" {
		for _, needle := range []string{
			"views require full base_ref and ref commit shas",
			"missing base_ref",
			"missing ref",
			"invalid base_ref",
			"invalid ref (",
			"ref is required",
			"offset and page_token require a view",
			"use next_offset and page_token together",
			"offset outside view",
			"unknown view (valid views:",
			"flag-like ref",
			"depth must be ",
		} {
			if strings.Contains(low, needle) {
				return true
			}
		}
		if strings.Contains(low, "invalid git ref") &&
			(strings.Contains(low, "must not start with '-'") || strings.Contains(low, "must not contain whitespace")) {
			return true
		}
	}

	for _, needle := range []string{
		"-32602",
		"invalid params",
		"invalid tools/call params",
		"invalid arguments for ",
		"missing required parameter",
		"missing required argument",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return treeDBParamRequiredRe.MatchString(low)
}

var (
	quotedSegmentRe            = regexp.MustCompile(`"(?:\\.|[^"\\])*"`)
	combinedDeltaSafetyLimit   = regexp.MustCompile(`combined delta \(\d+ bytes\) exceeds \d+ mib safety limit`)
	eligibleOverlayDeltaBudget = regexp.MustCompile(`eligible overlay delta exceeds \d+ mib budget`)
)

func isDeterministicCommitPinnedLimitOrOutlineError(low string) bool {
	if claimsMCPUnavailable(low) || gitRetryableHTTPRe.MatchString(low) {
		return false
	}
	// Strip double-quoted identifiers/paths so filenames like
	// "docs/exceeds safety limit.pdf" or "pkg/timeout_test.go" cannot trigger
	// false positives or mask genuine deterministic rejections.
	unquoted := quotedSegmentRe.ReplaceAllString(low, `""`)
	for _, transient := range []string{
		"retryable runner error",
		"mcp tools unavailable",
		"store is unavailable",
		"store unavailable",
		"store closed",
		"database is closed",
		"db is closed",
		"repository directory is unavailable",
		"repo not registered",
		"not registered",
		"invalidated by an in-progress",
		"clean git working tree",
		"base index changed concurrently",
		"couldn't find remote ref refs/pull/",
		"timed out",
		"timeout",
		"deadline exceeded",
		"connection refused",
		"econnrefused",
		"connection reset",
		"econnreset",
		"epipe",
		"broken pipe",
		"ehostunreach",
		"enetunreach",
		"network is unreachable",
		"etimedout",
		"eai_again",
		"fetch failed",
		"http 500", "500 internal server error", "status 500",
		"http 502", "502 bad gateway", "status 502",
		"http 503", "503 service unavailable", "status 503",
		"http 504", "504 gateway timeout", "status 504",
		"http 429", "rate limit",
		"unexpected eof", "stream eof", "socket hang up", "transport closed", "stream closed",
	} {
		if strings.Contains(unquoted, transient) {
			return false
		}
	}
	if combinedDeltaSafetyLimit.MatchString(unquoted) || eligibleOverlayDeltaBudget.MatchString(unquoted) {
		return true
	}
	for _, needle := range []string{
		"exceeds overlay limit",
		"exceeds safety limit",
		"document outline/page context is unavailable",
	} {
		if strings.Contains(unquoted, needle) {
			return true
		}
	}
	return false
}

func detectPiMCPFailure(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	low := strings.ToLower(trimmed)
	for _, needle := range []string{
		"retryable runner error",
		"mcp tools unavailable",
		"failed closed",
		"clean git working tree",
		"invalidated by an in-progress",
	} {
		if needle == "failed closed" && (isBadRequestedGitRefError(low) || isReviewContextParamFailedClosed(low) || isDeterministicCommitPinnedLimitOrOutlineError(low)) {
			continue
		}
		if strings.Contains(low, needle) {
			return trimmed
		}
	}
	return ""
}

var mcpOutageRegexes = []*regexp.Regexp{
	regexp.MustCompile(`\bno\s+access\s+to\s+(?:the\s+)?(?:treedb\s+)?mcp(?:\s+(?:tools?|server))?\b`),
	regexp.MustCompile(`\bwithout\s+access\s+to\s+(?:the\s+)?(?:treedb\s+)?mcp(?:\s+(?:tools?|server))?\b`),
	regexp.MustCompile(`\bno\s+(?:treedb\s+)?mcp\s+(?:tools?|server)\s+(?:(?:are|were|was|is)\s+)?(?:available|configured|present|found|loaded|connected|enabled)\b`),
	regexp.MustCompile(`\b(?:with\s+no|without)\s+(?:treedb\s+)?mcp\s+(?:tools?|server)\s+(?:available|configured|present|found|loaded|connected|enabled)\b`),
	regexp.MustCompile(`\b(?:treedb\s+)?mcp(?:\s+(?:tools?|server))?(?:\s+\w+){0,2}\s+(?:unavailable|not\s+available|unreachable|disconnected|inaccessible|offline)\b`),
	regexp.MustCompile(`\btreedb\s+mcp\b(?:\s+\w+){0,2}\s+failed\s+to\s+connect\b`),
	regexp.MustCompile(`\b(?:(?:unable|failed)\s+to|cannot|could\s+not|(?:was|were|is|are)\s+not\s+able\s+to)\s+(?:access|connect\s+to|reach|use)\s+(?:the\s+)?(?:treedb\s+)?mcp\b`),
	regexp.MustCompile(`\b(?:do|did)\s+not\s+have\s+(?:access\s+to|any)\s+(?:the\s+)?(?:treedb\s+)?mcp\b`),
	regexp.MustCompile(`\b(?:have|had)\s+no\s+access\s+to\s+(?:the\s+)?(?:treedb\s+)?mcp\b`),
	regexp.MustCompile(`\b(?:lack|lacking|missing)\s+access\s+to\s+(?:the\s+)?(?:treedb\s+)?mcp\b`),
}

var mcpApostropheReplacer = strings.NewReplacer("\u2019", "'", "\u2018", "'")

var mcpContractionReplacer = strings.NewReplacer(
	"couldn't", "could not",
	"can't", "cannot",
	"aren't", "are not",
	"isn't", "is not",
	"wasn't", "was not",
	"weren't", "were not",
	"don't", "do not",
	"didn't", "did not",
)

func claimsMCPUnavailable(text string) bool {
	low := mcpContractionReplacer.Replace(mcpApostropheReplacer.Replace(strings.ToLower(strings.TrimSpace(text))))
	if low == "" {
		return false
	}
	for _, re := range mcpOutageRegexes {
		if re.MatchString(low) {
			return true
		}
	}
	return false
}

// hasGenericResultEnvelope reports whether raw NDJSON contains an explicit
// generic result envelope (event=="result" or type=="result"), which takes
// precedence over Pi auto-detection in shared parsers.
func hasGenericResultEnvelope(raw []byte) bool {
	var scratch []byte
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' || !jsoncodec.Valid(line) {
			continue
		}
		var ev, typ string
		_ = jsoncodec.DecodeObject(line, func(key, val []byte, dt jsonparser.ValueType) error {
			if dt != jsonparser.String {
				return nil
			}
			switch string(key) {
			case "event":
				ev, _ = jsoncodec.String(val, dt, &scratch)
			case "type":
				typ, _ = jsoncodec.String(val, dt, &scratch)
			}
			return nil
		})
		if ev == "result" || typ == "result" {
			return true
		}
	}
	return false
}

// parsePiJSONStream inspects raw NDJSON bytes for Pi --mode json events.
// Returns isPi=false when the stream contains no Pi event records.
func parsePiJSONStream(raw []byte) (tel PiTelemetry, isPi bool, err error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return PiTelemetry{}, false, nil
	}

	seenToolIDs := make(map[string]struct{})
	seenTreeDBIDs := make(map[string]struct{})
	succeededTreeDBIDs := make(map[string]struct{})
	pendingToolIDs := make(map[string]struct{})
	toolNameByID := make(map[string]string)
	toolRepoByID := make(map[string]string)
	anonToolExecCount := 0
	anonTreeDBExecCount := 0
	anonTreeDBSuccessCount := 0
	treeDBToolErrorCount := 0
	treeDBClientParamValidationErrorCount := 0
	treeDBDeterministicLimitErrorCount := 0
	firstTreeDBError := ""
	firstDeterministicLimitError := ""
	pendingSyncInvalidations := make(map[string]string)
	anonPendingDelta := 0
	msgToolCallCount := 0
	msgTreeDBToolCallCount := 0
	hasToolExecEvents := false
	sawMCPOutageReport := false
	sawStructuredOutageSummary := false
	var scratch []byte

	for _, line := range bytes.Split(trimmed, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' || !jsoncodec.Valid(line) {
			continue
		}
		var typ string
		_ = jsoncodec.DecodeObject(line, func(key, val []byte, dt jsonparser.ValueType) error {
			if string(key) == "type" && dt == jsonparser.String {
				typ, _ = jsoncodec.String(val, dt, &scratch)
			}
			return nil
		})
		if !isPiEventType(typ) || !hasPiEventShape(line, typ) {
			continue
		}
		isPi = true

		switch typ {
		case "message_end":
			msgBytes := line
			_ = jsoncodec.DecodeObject(line, func(key, val []byte, dt jsonparser.ValueType) error {
				if string(key) == "message" && dt == jsonparser.Object {
					msgBytes = val
				}
				return nil
			})
			var (
				role       string
				provider   string
				model      string
				stopReason string
				errMsg     string
				refusal    string
				durMs      int64
				text       string
				tcCount    int
				tdbCount   int
			)
			_ = jsoncodec.DecodeObject(msgBytes, func(key, val []byte, dt jsonparser.ValueType) error {
				switch string(key) {
				case "role":
					if dt == jsonparser.String {
						role, _ = jsoncodec.String(val, dt, &scratch)
					}
				case "provider":
					if dt == jsonparser.String {
						provider, _ = jsoncodec.String(val, dt, &scratch)
					}
				case "model":
					if dt == jsonparser.String {
						model, _ = jsoncodec.String(val, dt, &scratch)
					}
				case "stopReason", "stop_reason":
					if dt == jsonparser.String {
						stopReason, _ = jsoncodec.String(val, dt, &scratch)
					}
				case "errorMessage", "error_message":
					if dt == jsonparser.String {
						errMsg, _ = jsoncodec.String(val, dt, &scratch)
					}
				case "refusal":
					if dt == jsonparser.String {
						refusal, _ = jsoncodec.String(val, dt, &scratch)
					}
				case "durationMs", "duration_ms":
					if dt == jsonparser.Number {
						durMs, _ = jsoncodec.Int64(val, dt)
					}
				case "content":
					text, tcCount, tdbCount = extractPiAssistantContentWithMeta(val, dt, toolNameByID, toolRepoByID)
				case "usage":
					if dt == jsonparser.Object {
						inTok, outTok, crTok, cwTok, rTok := decodePiUsageObject(val)
						tel.InputTokens += inTok
						tel.OutputTokens += outTok
						tel.CacheReadTokens += crTok
						tel.CacheWriteTokens += cwTok
						tel.ReasoningTokens += rTok
					}
				}
				return nil
			})
			if strings.EqualFold(role, "assistant") {
				tel.Turns++
				normStop := strings.ToLower(strings.TrimSpace(stopReason))
				if model != "" {
					tel.Model = model
				}
				if provider != "" {
					tel.Provider = provider
				}
				if durMs > 0 {
					tel.DurationMs += durMs
				}
				if strings.TrimSpace(text) != "" {
					tel.LastAssistantText = text
					tel.LastAssistantTextStopReason = normStop
					if textHasUnstructuredMCPOutage(text) {
						sawMCPOutageReport = true
					}
					if textHasStructuredOutageSummary(text) {
						sawStructuredOutageSummary = true
					}
				}
				tel.StopReason = normStop
				tel.ErrorMessage = strings.TrimSpace(errMsg)
				tel.Refusal = strings.TrimSpace(refusal)
				if tel.ErrorMessage == "" && tel.Refusal != "" {
					tel.ErrorMessage = tel.Refusal
				}
				msgToolCallCount += tcCount
				msgTreeDBToolCallCount += tdbCount
			}
		case "tool_execution_start", "tool_execution_end":
			hasToolExecEvents = true
			var (
				toolCallID string
				toolName   string
				callRepo   string
				isErr      bool
				resText    string
			)
			_ = jsoncodec.DecodeObject(line, func(key, val []byte, dt jsonparser.ValueType) error {
				switch string(key) {
				case "toolCallId", "tool_call_id":
					if dt == jsonparser.String {
						toolCallID, _ = jsoncodec.String(val, dt, &scratch)
					}
				case "toolName", "tool_name", "name", "tool":
					if dt == jsonparser.String && toolName == "" {
						toolName, _ = jsoncodec.String(val, dt, &scratch)
					}
				case "args", "arguments", "input":
					if callRepo == "" {
						callRepo = extractRepoFromToolArgs(val, dt)
					}
				case "isError", "is_error":
					if dt == jsonparser.Boolean {
						isErr, _ = jsoncodec.Bool(val, dt)
					}
				case "result", "error":
					if txt := extractPiToolResultText(val, dt); txt != "" {
						if resText != "" {
							resText += "\n" + txt
						} else {
							resText = txt
						}
					}
				}
				return nil
			})
			if toolCallID != "" {
				if toolName != "" {
					toolNameByID[toolCallID] = toolName
				} else if known, ok := toolNameByID[toolCallID]; ok {
					toolName = known
				}
				if callRepo != "" {
					toolRepoByID[toolCallID] = callRepo
				} else if known, ok := toolRepoByID[toolCallID]; ok {
					callRepo = known
				}
				seenToolIDs[toolCallID] = struct{}{}
				if typ == "tool_execution_start" {
					pendingToolIDs[toolCallID] = struct{}{}
				} else if typ == "tool_execution_end" {
					delete(pendingToolIDs, toolCallID)
				}
				if isTreeDBMCPToolName(toolName) {
					seenTreeDBIDs[toolCallID] = struct{}{}
					if typ == "tool_execution_end" && !isErr {
						succeededTreeDBIDs[toolCallID] = struct{}{}
						sawMCPOutageReport = false
						sawStructuredOutageSummary = false
						if isCommitPinCheckedTreeDBTool(toolName) {
							outcome := inspectToolResultSyncOutcome(resText, callRepo)
							if outcome.permFailure != "" && tel.MCPFailureReason == "" {
								tel.MCPFailureReason = outcome.permFailure
							}
							for r := range outcome.verifiedRepos {
								if r != "" {
									if _, failedInBatch := outcome.syncFailures[r]; !failedInBatch {
										delete(pendingSyncInvalidations, r)
									}
								}
							}
							for r, msg := range outcome.syncFailures {
								pendingSyncInvalidations[r] = msg
							}
						}
					}
				}
			} else if typ == "tool_execution_start" {
				anonToolExecCount++
				anonPendingDelta++
				if isTreeDBMCPToolName(toolName) {
					anonTreeDBExecCount++
				}
			} else if typ == "tool_execution_end" {
				if anonPendingDelta > 0 {
					anonPendingDelta--
				}
				if !isErr && isTreeDBMCPToolName(toolName) {
					anonTreeDBSuccessCount++
					sawMCPOutageReport = false
					sawStructuredOutageSummary = false
					if isCommitPinCheckedTreeDBTool(toolName) {
						outcome := inspectToolResultSyncOutcome(resText, callRepo)
						if outcome.permFailure != "" && tel.MCPFailureReason == "" {
							tel.MCPFailureReason = outcome.permFailure
						}
						for r := range outcome.verifiedRepos {
							if r != "" {
								if _, failedInBatch := outcome.syncFailures[r]; !failedInBatch {
									delete(pendingSyncInvalidations, r)
								}
							}
						}
						for r, msg := range outcome.syncFailures {
							pendingSyncInvalidations[r] = msg
						}
					}
				}
			}
			if typ == "tool_execution_end" && isErr {
				if isTreeDBMCPToolName(toolName) {
					treeDBToolErrorCount++
					if isPureTreeDBClientParamValidationError(toolName, resText) {
						treeDBClientParamValidationErrorCount++
					} else if isDeterministicCommitPinnedLimitOrOutlineError(strings.ToLower(resText)) {
						treeDBDeterministicLimitErrorCount++
						if firstDeterministicLimitError == "" {
							firstDeterministicLimitError = strings.TrimSpace(resText)
						}
					}
					if firstTreeDBError == "" {
						errMsg := strings.TrimSpace(resText)
						if errMsg == "" {
							errMsg = "treedb tool execution failed"
						}
						firstTreeDBError = errMsg
					}
				}
				reason := detectPiMCPFailure(resText)
				if reason == "" && isTreeDBMCPToolName(toolName) && (isRetryableMCPToolInfraError(resText) || claimsMCPUnavailable(resText)) {
					reason = strings.TrimSpace(resText)
				}
				if reason != "" {
					if isPureMidSyncBaseInvalidation(reason) {
						pendingSyncInvalidations[callRepo] = reason
					} else if tel.MCPFailureReason == "" {
						tel.MCPFailureReason = reason
					}
				}
			}
		}
	}

	if !isPi {
		return PiTelemetry{}, false, nil
	}
	if tel.MCPFailureReason == "" && len(pendingSyncInvalidations) > 0 {
		keys := make([]string, 0, len(pendingSyncInvalidations))
		for k := range pendingSyncInvalidations {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		tel.MCPFailureReason = pendingSyncInvalidations[keys[0]]
	}

	if hasToolExecEvents {
		tel.ToolCallCount = len(seenToolIDs) + anonToolExecCount
		tel.TreeDBToolCallCount = len(seenTreeDBIDs) + anonTreeDBExecCount
		tel.TreeDBToolSuccessCount = len(succeededTreeDBIDs) + anonTreeDBSuccessCount
		tel.TreeDBToolErrorCount = treeDBToolErrorCount
		tel.PendingToolCalls = len(pendingToolIDs) + anonPendingDelta
		if tel.ToolCallCount < msgToolCallCount {
			tel.ToolCallCount = msgToolCallCount
		}
		if tel.TreeDBToolCallCount < msgTreeDBToolCallCount {
			tel.TreeDBToolCallCount = msgTreeDBToolCallCount
		}
	} else {
		tel.ToolCallCount = msgToolCallCount
		tel.TreeDBToolCallCount = msgTreeDBToolCallCount
		// Attempted toolCall blocks without tool_execution_end(isError=false) are NOT proven successes.
		tel.TreeDBToolSuccessCount = 0
	}

	if tel.MCPFailureReason != "" {
		tel.MCPFailure = true
		tel.ConfirmedFailure = true
		return tel, true, fmt.Errorf("%w: pi MCP tool failed: %s", ErrRetryableRunner, truncateErrSnippet(tel.MCPFailureReason, 300))
	}
	if treeDBToolErrorCount > 0 && sawStructuredOutageSummary {
		tel.MCPFailure = true
		tel.ConfirmedFailure = true
		return tel, true, fmt.Errorf("%w: treedb MCP tool failure with outage summary: %s", ErrRetryableRunner, truncateErrSnippet(firstTreeDBError, 300))
	}
	if sawMCPOutageReport {
		tel.MCPFailure = true
		tel.ConfirmedFailure = true
		return tel, true, fmt.Errorf("%w: pi reported MCP tools unavailable with no subsequent successful treedb tool call", ErrRetryableRunner)
	}
	if sawStructuredOutageSummary {
		tel.MCPFailure = true
		tel.ConfirmedFailure = true
		return tel, true, fmt.Errorf("%w: pi summary reported MCP tools unavailable with no subsequent successful treedb tool call", ErrRetryableRunner)
	}
	if tel.TreeDBToolSuccessCount == 0 && textLooksUnstructuredMCPOutage(tel.LastAssistantText) {
		tel.MCPFailure = true
		tel.ConfirmedFailure = true
		return tel, true, fmt.Errorf("%w: pi reported MCP tools unavailable with 0 successful treedb tool calls", ErrRetryableRunner)
	}
	if tel.StopReason == "error" || tel.StopReason == "aborted" {
		tel.ConfirmedFailure = true
		msg := tel.ErrorMessage
		if msg == "" {
			msg = fmt.Sprintf("pi stream stopped with reason %q", tel.StopReason)
		}
		if tel.Refusal != "" || isContentFilterRefusalMsg(msg) {
			return tel, true, fmt.Errorf("%w: %s", ErrContentFilterRefusal, truncateErrSnippet(msg, 300))
		}
		return tel, true, fmt.Errorf("%w: %s", ErrRetryableRunner, truncateErrSnippet(msg, 300))
	}
	if tel.Refusal != "" {
		tel.ConfirmedFailure = true
		return tel, true, fmt.Errorf("%w: %s", ErrContentFilterRefusal, truncateErrSnippet(tel.Refusal, 300))
	}
	if tel.TreeDBToolSuccessCount == 0 && treeDBToolErrorCount > 0 && (treeDBClientParamValidationErrorCount+treeDBDeterministicLimitErrorCount) < treeDBToolErrorCount {
		tel.MCPFailure = true
		tel.ConfirmedFailure = true
		return tel, true, fmt.Errorf("%w: %d treedb MCP tool call(s) failed with 0 successful calls", ErrRetryableRunner, treeDBToolErrorCount)
	}
	if tel.PendingToolCalls > 0 {
		return tel, true, fmt.Errorf("%w: pi stream ended with %d pending tool call(s)", ErrRetryableRunner, tel.PendingToolCalls)
	}
	if tel.StopReason != "" && tel.StopReason != "stop" && tel.StopReason != "end_turn" {
		if tel.StopReason == "content_filter" {
			tel.ConfirmedFailure = true
			msg := tel.ErrorMessage
			if msg == "" {
				msg = fmt.Sprintf("pi stream ended with stop reason %q", tel.StopReason)
			}
			return tel, true, fmt.Errorf("%w: %s", ErrContentFilterRefusal, truncateErrSnippet(msg, 300))
		}
		return tel, true, fmt.Errorf("%w: pi stream ended with non-terminal stop reason %q", ErrRetryableRunner, tel.StopReason)
	}
	if strings.TrimSpace(tel.LastAssistantText) != "" &&
		tel.LastAssistantTextStopReason != "" &&
		tel.LastAssistantTextStopReason != "stop" &&
		tel.LastAssistantTextStopReason != "end_turn" {
		if tel.LastAssistantTextStopReason == "content_filter" {
			tel.ConfirmedFailure = true
			msg := tel.ErrorMessage
			if msg == "" {
				msg = fmt.Sprintf("retained assistant output came from stop reason %q", tel.LastAssistantTextStopReason)
			}
			return tel, true, fmt.Errorf("%w: %s", ErrContentFilterRefusal, truncateErrSnippet(msg, 300))
		}
		return tel, true, fmt.Errorf("%w: retained assistant output came from non-terminal turn %q", ErrRetryableRunner, tel.LastAssistantTextStopReason)
	}
	if tel.TreeDBToolSuccessCount == 0 && treeDBDeterministicLimitErrorCount > 0 && (treeDBClientParamValidationErrorCount+treeDBDeterministicLimitErrorCount) == treeDBToolErrorCount {
		tel.ConfirmedFailure = true
		errMsg := firstDeterministicLimitError
		if errMsg == "" {
			errMsg = firstTreeDBError
		}
		return tel, true, fmt.Errorf("treedb MCP tool call(s) hit deterministic limit/outline error (%d/%d): %s", treeDBDeterministicLimitErrorCount, treeDBToolErrorCount, truncateErrSnippet(errMsg, 300))
	}
	if treeDBToolErrorCount > 0 && treeDBClientParamValidationErrorCount == treeDBToolErrorCount {
		tel.AllTreeDBErrorsClientValidation = true
	}
	if tel.TreeDBToolSuccessCount == 0 && treeDBToolErrorCount > 0 {
		tel.MCPFailure = true
		tel.ConfirmedFailure = true
		return tel, true, fmt.Errorf("%w: %d treedb MCP tool call(s) failed with 0 successful calls", ErrRetryableRunner, treeDBToolErrorCount)
	}
	return tel, true, nil
}

// parsePiJSONOutput parses a complete Pi --mode json stream into a ReviewOutput.
// Returns isPi=false when raw contains no Pi events.
func parsePiJSONOutput(raw []byte) (ReviewOutput, PiTelemetry, bool, error) {
	tel, isPi, err := parsePiJSONStream(raw)
	if !isPi {
		return ReviewOutput{}, PiTelemetry{}, false, nil
	}
	if err != nil {
		return ReviewOutput{}, tel, true, err
	}
	if strings.TrimSpace(tel.LastAssistantText) == "" {
		return ReviewOutput{}, tel, true, errors.New("pi stream contained no assistant text output")
	}
	extracted, ok := extractJSONObjectFromText([]byte(tel.LastAssistantText))
	if !ok {
		return ReviewOutput{}, tel, true, errors.New("pi assistant output contained no review JSON object")
	}
	out, err := decodeReviewPayload(extracted)
	if err != nil {
		return ReviewOutput{}, tel, true, err
	}
	if tel.TreeDBToolSuccessCount == 0 && claimsMCPUnavailable(out.Summary) {
		return ReviewOutput{}, tel, true, fmt.Errorf("%w: pi summary reported MCP tools unavailable with 0 successful treedb tool calls", ErrRetryableRunner)
	}
	out.InputTokens = tel.InputTokens + tel.CacheReadTokens + tel.CacheWriteTokens
	out.OutputTokens = tel.OutputTokens + tel.ReasoningTokens
	out.CacheReadTokens = tel.CacheReadTokens
	out.ReasoningTokens = tel.ReasoningTokens
	out.Turns = tel.Turns
	out.ToolCalls = tel.ToolCallCount
	out.DurationMs = tel.DurationMs
	out.Provider = tel.Provider
	out.Model = tel.Model
	out.RawOutput = string(bytes.TrimSpace(raw))
	return out, tel, true, nil
}

func hasPiEventShape(line []byte, typ string) bool {
	var hasMsgObj, hasRoleStr, hasToolKey, hasIsErrBool bool
	_ = jsoncodec.DecodeObject(line, func(key, _ []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "message":
			if dt == jsonparser.Object {
				hasMsgObj = true
			}
		case "role":
			if dt == jsonparser.String {
				hasRoleStr = true
			}
		case "toolName", "tool_name", "toolCallId", "tool_call_id":
			if dt == jsonparser.String {
				hasToolKey = true
			}
		case "isError", "is_error":
			if dt == jsonparser.Boolean {
				hasIsErrBool = true
			}
		}
		return nil
	})
	switch typ {
	case "message_end":
		return hasMsgObj || hasRoleStr
	case "tool_execution_start":
		return hasToolKey
	case "tool_execution_end":
		return hasToolKey || hasIsErrBool
	default:
		return false
	}
}

// textHasUnstructuredMCPOutage checks claimsMCPUnavailable strictly on prose
// outside any extracted review JSON object (ignoring structured JSON summaries
// and finding bodies so a valid review mentioning "no MCP tools" after a
// successful tool call never triggers a false outage).
func textHasUnstructuredMCPOutage(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if extracted, ok := extractJSONObjectFromText([]byte(trimmed)); ok {
		prose := strings.TrimSpace(strings.Replace(trimmed, string(extracted), " ", 1))
		return claimsMCPUnavailable(prose)
	}
	return claimsMCPUnavailable(trimmed)
}

func textHasStructuredOutageSummary(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	extracted, ok := extractJSONObjectFromText([]byte(trimmed))
	if !ok {
		return false
	}
	if out, err := decodeReviewPayload(extracted); err == nil {
		return claimsMCPUnavailable(out.Summary)
	}
	var summary string
	var scratch []byte
	if jsoncodec.DecodeObject(extracted, func(k, v []byte, dt jsonparser.ValueType) error {
		if string(k) == "summary" && dt == jsonparser.String {
			summary, _ = jsoncodec.String(v, dt, &scratch)
		}
		return nil
	}) == nil && strings.TrimSpace(summary) != "" {
		return claimsMCPUnavailable(summary)
	}
	return false
}

// textLooksUnstructuredMCPOutage checks claimsMCPUnavailable on prose outside
// extracted review JSON and on the decoded summary (never finding bodies).
// Callers gate this on TreeDBToolSuccessCount == 0.
func textLooksUnstructuredMCPOutage(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	if extracted, ok := extractJSONObjectFromText([]byte(trimmed)); ok {
		prose := strings.TrimSpace(strings.Replace(trimmed, string(extracted), " ", 1))
		if claimsMCPUnavailable(prose) {
			return true
		}
		if out, err := decodeReviewPayload(extracted); err == nil {
			return claimsMCPUnavailable(out.Summary)
		}
		var summary string
		var scratch []byte
		if jsoncodec.DecodeObject(extracted, func(k, v []byte, dt jsonparser.ValueType) error {
			if string(k) == "summary" && dt == jsonparser.String {
				summary, _ = jsoncodec.String(v, dt, &scratch)
			}
			return nil
		}) == nil && strings.TrimSpace(summary) != "" {
			return claimsMCPUnavailable(summary)
		}
		return false
	}
	return claimsMCPUnavailable(trimmed)
}

// extractPiStdoutOverflowError returns a retryable error when Pi stdout
// exceeded the capture buffer limit (checked before both failure parsing and
// deadline partial-output recovery).
func extractPiStdoutOverflowError(truncated bool) error {
	if !truncated {
		return nil
	}
	return fmt.Errorf("%w: pi stdout exceeded %d byte capture limit", ErrRetryableRunner, maxRunnerStdoutBytes)
}

// extractPiStructuredFailure inspects stdout from a nonzero-exit Pi run and
// returns its structured failure error (preserving ErrRetryableRunner) if any.
func extractPiStructuredFailure(raw []byte) error {
	_, isPi, err := parsePiJSONStream(raw)
	if isPi && err != nil {
		return err
	}
	return nil
}

// extractGracefulPiPartialOutput attempts to recover a valid review JSON object
// emitted by a completed Pi assistant turn before a deadline timeout when no
// MCP failures occurred and no tool calls remain unfinished.
func extractGracefulPiPartialOutput(raw []byte, runCtxErr error) (ReviewOutput, bool) {
	if !errors.Is(runCtxErr, context.DeadlineExceeded) {
		return ReviewOutput{}, false
	}
	out, tel, isPi, err := parsePiJSONOutput(raw)
	if !isPi || err != nil || tel.MCPFailureReason != "" || tel.TreeDBToolErrorCount > 0 || tel.PendingToolCalls > 0 {
		return ReviewOutput{}, false
	}
	switch tel.StopReason {
	case "stop", "end_turn":
		if tel.LastAssistantTextStopReason != "stop" && tel.LastAssistantTextStopReason != "end_turn" {
			return ReviewOutput{}, false
		}
		return out, true
	default:
		return ReviewOutput{}, false
	}
}

func extractPiAssistantContent(val []byte, dt jsonparser.ValueType) (text string, toolCalls, treeDBCalls int) {
	return extractPiAssistantContentWithMeta(val, dt, nil, nil)
}

func extractPiAssistantContentWithMeta(val []byte, dt jsonparser.ValueType, toolNameByID, toolRepoByID map[string]string) (text string, toolCalls, treeDBCalls int) {
	var scratch []byte
	switch dt {
	case jsonparser.String:
		s, err := jsoncodec.String(val, dt, &scratch)
		if err == nil {
			return s, 0, 0
		}
	case jsonparser.Array:
		var parts []string
		_ = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
			if edt != jsonparser.Object {
				return nil
			}
			var bType, bText, bName, bID, bRepo string
			_ = jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
				switch string(k) {
				case "type":
					if vdt == jsonparser.String {
						bType, _ = jsoncodec.String(v, vdt, &scratch)
					}
				case "text":
					if vdt == jsonparser.String {
						bText, _ = jsoncodec.String(v, vdt, &scratch)
					}
				case "name":
					if vdt == jsonparser.String {
						bName, _ = jsoncodec.String(v, vdt, &scratch)
					}
				case "id":
					if vdt == jsonparser.String {
						bID, _ = jsoncodec.String(v, vdt, &scratch)
					}
				case "arguments", "args", "input":
					if bRepo == "" {
						bRepo = extractRepoFromToolArgs(v, vdt)
					}
				}
				return nil
			})
			switch bType {
			case "", "text":
				if bText != "" {
					parts = append(parts, bText)
				}
			case "toolCall", "tool_call":
				toolCalls++
				if isTreeDBMCPToolName(bName) {
					treeDBCalls++
				}
				if bID != "" {
					if toolNameByID != nil && bName != "" {
						toolNameByID[bID] = bName
					}
					if toolRepoByID != nil && bRepo != "" {
						toolRepoByID[bID] = bRepo
					}
				}
			}
			return nil
		})
		return strings.Join(parts, "\n"), toolCalls, treeDBCalls
	}
	return "", 0, 0
}

func extractPiToolResultText(val []byte, dt jsonparser.ValueType) string {
	var scratch []byte
	switch dt {
	case jsonparser.String:
		s, err := jsoncodec.String(val, dt, &scratch)
		if err == nil {
			return s
		}
	case jsonparser.Object:
		var parts []string
		_ = jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
			switch string(k) {
			case "error", "message", "text":
				if vdt == jsonparser.String {
					if s, err := jsoncodec.String(v, vdt, &scratch); err == nil && s != "" {
						parts = append(parts, s)
					}
				}
			case "content":
				txt, _, _ := extractPiAssistantContent(v, vdt)
				if txt != "" {
					parts = append(parts, txt)
				}
			}
			return nil
		})
		return strings.Join(parts, "\n")
	}
	return ""
}

func decodePiUsageObject(data []byte) (input, output, cacheRead, cacheWrite, reasoning int64) {
	_ = jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Number {
			return nil
		}
		v, err := jsoncodec.Int64(val, dt)
		if err != nil {
			return nil
		}
		switch string(key) {
		case "input", "input_tokens":
			input = v
		case "output", "output_tokens":
			output = v
		case "cacheRead", "cache_read", "cache_read_input_tokens":
			cacheRead = v
		case "cacheWrite", "cache_write", "cache_creation_input_tokens":
			cacheWrite = v
		case "reasoning", "reasoning_tokens":
			reasoning = v
		}
		return nil
	})
	return input, output, cacheRead, cacheWrite, reasoning
}

var gitRetryableHTTPRe = regexp.MustCompile(`\bthe requested url returned error:\s*(?:429|500|502|503|504)\b`)

// IsProviderQuotaExhaustedError reports whether err indicates an LLM provider-wide
// usage limit, billing hard cap, or quota exhaustion window (distinct from GitHub
// REST rate limiting, MCP tool failures, and echoed untrusted PR/static-analysis
// content) that should trip the manager-wide quota circuit breaker.
func IsProviderQuotaExhaustedError(err error) bool {
	if err == nil {
		return false
	}
	var ghErr *GitHubAPIError
	if errors.As(err, &ghErr) {
		return false
	}
	return isProviderQuotaExhaustedMsg(err.Error())
}

func isProviderQuotaExhaustedErr(err error) bool {
	return IsProviderQuotaExhaustedError(err)
}

func stripUntrustedPromptBlocks(low string) string {
	for _, tag := range []string{
		"untrusted_pr_content",
		"untrusted_static_analysis",
		"candidate_findings",
		"touched_invariants",
		"pass1_decomposition",
	} {
		openTag := "<" + tag + ">"
		closeTag := "</" + tag + ">"
		for {
			start := strings.Index(low, openTag)
			if start < 0 {
				break
			}
			rest := low[start+len(openTag):]
			if end := strings.Index(rest, closeTag); end >= 0 {
				low = low[:start] + " " + rest[end+len(closeTag):]
			} else {
				// Truncated unclosed untrusted block: strip through EOF.
				low = low[:start]
				break
			}
		}
	}
	return low
}

func isProviderQuotaExhaustedMsg(msg string) bool {
	if strings.TrimSpace(msg) == "" {
		return false
	}
	low := strings.ToLower(msg)
	for _, localPrefix := range []string{
		"pi mcp tool failed:",
		"treedb mcp tool call(s) failed",
		"treedb mcp tool failure",
		"reported mcp tools unavailable",
		"summary reported mcp tools unavailable",
		"verify citations:",
		"verify claim_audit evidence:",
		"resolve repo dir:",
	} {
		if strings.Contains(low, localPrefix) {
			return false
		}
	}
	low = stripUntrustedPromptBlocks(low)
	if strings.TrimSpace(low) == "" {
		return false
	}
	for _, needle := range []string{
		"usage limit has been reached",
		"usage limit reached",
		"hit your usage limit",
		"reached your usage limit",
		"quota exceeded",
		"exceeded your current quota",
		"insufficient_quota",
		"billing hard limit",
		"billing_hard_limit",
		"codex_review_unavailable_quota",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

// isRetryableMCPToolInfraError checks whether a treedb__* MCP tool result string
// reflects a transient transport, network, HTTP 5xx/429, or git-sync infra fault
// WITHOUT matching provider-quota phrases that may legitimately appear inside
// echoed search queries or source snippets.
func isRetryableMCPToolInfraError(resText string) bool {
	if strings.TrimSpace(resText) == "" {
		return false
	}
	return isRetryableInfraErrorText(resText)
}

// IsRetryableInfraError reports whether err represents a transient runner,
// MCP, network, timeout, or missing-binary failure eligible for bounded retry.
func IsRetryableInfraError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, search.ErrConclusiveMergeBase) || errors.Is(err, search.ErrShallowHistoryUncertain) || errors.Is(err, ErrContentFilterRefusal) {
		return false
	}
	if errors.Is(err, ErrRetryableRunner) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, exec.ErrNotFound) {
		return true
	}
	var ghErr *GitHubAPIError
	if errors.As(err, &ghErr) && ghErr.IsRateLimited {
		return true
	}
	var texErr *githubauth.TokenExchangeError
	if errors.As(err, &texErr) {
		return texErr.IsTransient()
	}
	if IsProviderQuotaExhaustedError(err) {
		return true
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) && pathErr.Op == "fork/exec" && errors.Is(pathErr.Err, os.ErrNotExist) {
		return true
	}
	return isRetryableInfraErrorText(err.Error())
}

func isRetryableInfraErrorText(msg string) bool {
	low := strings.ToLower(msg)
	if gitRetryableHTTPRe.MatchString(low) {
		return true
	}
	if strings.Contains(low, "fork/exec ") && strings.Contains(low, "no such file or directory") {
		return true
	}
	if isDeterministicCommitPinnedLimitOrOutlineError(low) {
		return false
	}
	for _, needle := range []string{
		"couldn't find remote ref refs/pull/",
		"retryable runner error",
		"mcp tools unavailable",
		"failed closed",
		"clean git working tree",
		"invalidated by an in-progress",
		"http 503",
		"503 service unavailable",
		"status 503",
		"http 500",
		"500 internal server error",
		"status 500",
		"fetch failed",
		"http 502",
		"502 bad gateway",
		"status 502",
		"http 504",
		"504 gateway timeout",
		"status 504",
		"http 429",
		"rate limit",
		"timed out",
		"timeout",
		"deadline exceeded",
		"executable file not found",
		"econnrefused",
		"connection refused",
		"econnreset",
		"connection reset",
		"epipe",
		"broken pipe",
		"ehostunreach",
		"enetunreach",
		"network is unreachable",
		"etimedout",
		"eai_again",
		"unexpected eof",
		"stream eof",
		"socket hang up",
		"transport closed",
		"stream closed",
		"shallow.lock",
	} {
		if needle == "failed closed" && (isBadRequestedGitRefError(low) || isReviewContextParamFailedClosed(low) || isDeterministicCommitPinnedLimitOrOutlineError(low)) {
			continue
		}
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}
