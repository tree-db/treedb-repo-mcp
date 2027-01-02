package autoreview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

type codexCommandOptions struct {
	bin                 string
	preExec             []string
	preScanStart        int
	execExtra           []string
	hasSandboxOverride  bool
	hasBypassSandbox    bool
	explicitSandboxMode string
	hasIgnoreUserConfig bool
	hasProfile          bool
	hasEphemeral        bool
	profiles            []string
}

type codexFollowUpQuotaError struct {
	kind    string
	round   int
	stage   FollowUpStage
	cause   error
	snippet string
}

func (e *codexFollowUpQuotaError) Error() string {
	prefix := fmt.Sprintf("autoreview: %s follow-up round %d (%s) provider quota exceeded", e.kind, e.round, e.stage)
	if e.cause != nil {
		return fmt.Sprintf("%s: %v: %s", prefix, e.cause, e.snippet)
	}
	return fmt.Sprintf("%s: %s", prefix, e.snippet)
}

func (e *codexFollowUpQuotaError) Unwrap() error {
	return e.cause
}

func isCodexRunner(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case config.AutoReviewRunnerCodex, config.AutoReviewRunnerCodexAlpha:
		return true
	default:
		return false
	}
}

func lookupCodexHarness(kind string) codexHarness {
	if h, ok := LookupHarness(kind); ok {
		if ch, ok := h.(codexHarness); ok {
			return ch
		}
	}
	return codexHarness{name: config.AutoReviewRunnerCodex, defaultBin: "codex"}
}

func parseCodexCommandOptions(c codexHarness, r *CLIRunner) codexCommandOptions {
	bin := strings.TrimSpace(r.Bin)
	if bin == "" {
		bin = c.defaultBin
	}
	var preExec []string
	if len(r.PrefixArgs) > 0 {
		preExec = append(preExec, r.PrefixArgs...)
	} else if len(c.defaultPrefix) > 0 {
		preExec = append(preExec, c.defaultPrefix...)
	}

	// Hoist top-level codex flags (such as --no-daemon) ahead of `exec` because
	// codex-cli rejects `--no-daemon` when placed after the `exec` subcommand.
	hasNoDaemon := sliceContainsExact(preExec, "--no-daemon")
	execExtra := make([]string, 0, len(r.Args))
	opts := codexCommandOptions{
		bin: bin,
	}

	recordProfile := func(name string) {
		opts.hasProfile = true
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			opts.profiles = append(opts.profiles, trimmed)
		}
	}

	scanCodexFlags := func(args []string, i int) int {
		arg := args[i]
		switch {
		case arg == "--dangerously-bypass-approvals-and-sandbox":
			opts.hasSandboxOverride = true
			opts.hasBypassSandbox = true
		case arg == "-s" || arg == "--sandbox":
			opts.hasSandboxOverride = true
			if i+1 < len(args) {
				opts.explicitSandboxMode = args[i+1]
				return i + 1
			}
		case strings.HasPrefix(arg, "--sandbox="):
			opts.hasSandboxOverride = true
			opts.explicitSandboxMode = strings.TrimPrefix(arg, "--sandbox=")
		case strings.HasPrefix(arg, "-s="):
			opts.hasSandboxOverride = true
			opts.explicitSandboxMode = strings.TrimPrefix(arg, "-s=")
		case arg == "--ignore-user-config":
			opts.hasIgnoreUserConfig = true
		case arg == "--ephemeral":
			opts.hasEphemeral = true
		case arg == "-p" || arg == "--profile":
			if i+1 < len(args) {
				recordProfile(args[i+1])
				return i + 1
			}
			opts.hasProfile = true
		case strings.HasPrefix(arg, "--profile="):
			recordProfile(strings.TrimPrefix(arg, "--profile="))
		case strings.HasPrefix(arg, "-p="):
			recordProfile(strings.TrimPrefix(arg, "-p="))
		}
		return i
	}

	// Scan preExec only after any package-runner launcher options (e.g. `npx --yes -p @openai/codex@alpha codex`)
	// so package-runner `-p <pkg>` is never mistaken for Codex's `-p <profile>` flag.
	preScanStart := 0
	baseBin := strings.ToLower(filepath.Base(bin))
	if baseBin == "npx" || baseBin == "pnpx" || baseBin == "bunx" {
		for i := 0; i < len(preExec); i++ {
			a := preExec[i]
			if a == "-p" || a == "--package" {
				i++
				continue
			}
			if strings.HasPrefix(a, "-") {
				continue
			}
			preScanStart = i + 1
			break
		}
	}
	for i := preScanStart; i < len(preExec); i++ {
		if preExec[i] == "--" {
			break
		}
		i = scanCodexFlags(preExec, i)
	}

	afterDoubleDash := false
	for i := 0; i < len(r.Args); i++ {
		arg := r.Args[i]
		if afterDoubleDash {
			execExtra = append(execExtra, arg)
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			execExtra = append(execExtra, arg)
			continue
		}
		if arg == "--no-daemon" {
			if !hasNoDaemon {
				preExec = append(preExec, "--no-daemon")
				hasNoDaemon = true
			}
			continue
		}
		next := scanCodexFlags(r.Args, i)
		execExtra = append(execExtra, arg)
		if next > i {
			execExtra = append(execExtra, r.Args[next])
			i = next
		}
	}

	opts.preExec = preExec
	opts.preScanStart = preScanStart
	opts.execExtra = execExtra
	return opts
}

// effectiveResumeSandboxMode resolves the sandbox mode that must be enforced on
// `codex exec resume` so it preserves the exact precedence of the initial
// `codex exec` invocation:
//   - `--dangerously-bypass-approvals-and-sandbox`: bypass (returns "", false)
//   - explicit `-s`/`--sandbox`: overrides any `-c sandbox_mode=...` config value
//   - otherwise: default `read-only` overrides any `-c sandbox_mode=...` config value
func (o codexCommandOptions) effectiveResumeSandboxMode() (string, bool) {
	if o.hasBypassSandbox {
		return "", false
	}
	if o.explicitSandboxMode != "" {
		return o.explicitSandboxMode, true
	}
	if o.hasSandboxOverride {
		return "", false
	}
	return "read-only", true
}

func resolveRealCodexHome(r *CLIRunner, baseEnv []string, workDir string) string {
	// Prefer explicit CODEX_HOME in r.Env (or process env when r.RealHome is unset).
	if r.Env != nil || strings.TrimSpace(r.RealHome) == "" {
		if codexHome := strings.TrimSpace(lookupEnvValue(baseEnv, "CODEX_HOME")); codexHome != "" {
			if !filepath.IsAbs(codexHome) {
				if dir := strings.TrimSpace(workDir); dir != "" {
					return filepath.Join(dir, codexHome)
				}
			}
			return codexHome
		}
	}
	if h := strings.TrimSpace(r.RealHome); h != "" {
		return filepath.Join(h, ".codex")
	}
	if r.Env != nil {
		if h := strings.TrimSpace(lookupEnvValue(baseEnv, "HOME")); h != "" {
			return filepath.Join(h, ".codex")
		}
	}
	if home := r.effectiveRealHome(); home != "" {
		return filepath.Join(home, ".codex")
	}
	return ""
}

func symlinkCodexFileIfPresent(srcDir, dstDir, fileName string) error {
	src := filepath.Join(srcDir, fileName)
	info, err := os.Stat(src)
	if err != nil || info.IsDir() {
		return nil
	}
	target := src
	if abs, err := filepath.Abs(src); err == nil && abs != "" {
		target = abs
	}
	if resolved, err := filepath.EvalSymlinks(target); err == nil && resolved != "" {
		target = resolved
	}
	if err := os.Symlink(target, filepath.Join(dstDir, fileName)); err != nil {
		return fmt.Errorf("autoreview: symlink codex %s: %w", fileName, err)
	}
	return nil
}

// prepareCodexTempHome creates an isolated 0700 temporary CODEX_HOME directory
// so warm-session follow-up runs persist session rollouts strictly inside the
// temporary directory without polluting ~/.codex. Relative CODEX_HOME values
// are resolved against workDir (the child process working directory, req.RepoDir)
// when non-empty.
func (r *CLIRunner) prepareCodexTempHome(baseEnv []string, workDir string, linkConfig bool, profileNames ...string) (string, error) {
	tempHome, err := os.MkdirTemp("", "treedb-codex-home-*")
	if err != nil {
		return "", fmt.Errorf("autoreview: create codex temp home: %w", err)
	}
	cleanup := func(cause error) (string, error) {
		_ = os.RemoveAll(tempHome)
		return "", cause
	}
	if absTemp, absErr := filepath.Abs(tempHome); absErr != nil {
		return cleanup(fmt.Errorf("autoreview: resolve codex temp home path: %w", absErr))
	} else {
		tempHome = absTemp
	}
	if err := os.Chmod(tempHome, 0o700); err != nil {
		return cleanup(fmt.Errorf("autoreview: chmod codex temp home: %w", err))
	}

	realCodexHome := resolveRealCodexHome(r, baseEnv, workDir)
	if realCodexHome != "" {
		if err := symlinkCodexFileIfPresent(realCodexHome, tempHome, "auth.json"); err != nil {
			return cleanup(err)
		}
		if linkConfig {
			if err := symlinkCodexFileIfPresent(realCodexHome, tempHome, "config.toml"); err != nil {
				return cleanup(err)
			}
			seen := make(map[string]struct{}, len(profileNames))
			for _, prof := range profileNames {
				p := strings.TrimSpace(prof)
				if p == "" || strings.ContainsAny(p, `/\`) || p == "." || p == ".." {
					continue
				}
				if _, dup := seen[p]; dup {
					continue
				}
				seen[p] = struct{}{}
				if err := symlinkCodexFileIfPresent(realCodexHome, tempHome, p+".config.toml"); err != nil {
					return cleanup(err)
				}
			}
		}
	}
	return tempHome, nil
}

// buildCodexFollowUpCommand builds a `codex exec resume` command preserving
// launcher prefixes, MCP wiring, model/effort config, and the initial sandbox
// precedence.
func buildCodexFollowUpCommand(r *CLIRunner, kind, mcpURL, threadID, followUpPrompt string) harnessCommand {
	resolvedKind := strings.ToLower(strings.TrimSpace(kind))
	if resolvedKind == "" && r != nil {
		resolvedKind = strings.ToLower(strings.TrimSpace(r.Runner))
	}
	ch := lookupCodexHarness(resolvedKind)
	opts := parseCodexCommandOptions(ch, r)

	resumePreExec := append([]string(nil), opts.preExec...)
	resumeFlags := make([]string, 0, len(opts.execExtra))
	var resumeTail []string
	for i := 0; i < len(opts.execExtra); i++ {
		arg := opts.execExtra[i]
		if arg == "--" {
			resumeTail = append(resumeTail, opts.execExtra[i:]...)
			break
		}
		switch {
		case arg == "-s" || arg == "--sandbox":
			// codex exec resume does not accept -s/--sandbox; the resolved
			// sandbox mode is enforced via -c sandbox_mode=... after resumeFlags.
			if i+1 < len(opts.execExtra) {
				i++
			}
		case strings.HasPrefix(arg, "--sandbox=") || strings.HasPrefix(arg, "-s="):
			// Enforced via -c sandbox_mode=... after resumeFlags.
		case arg == "-p" || arg == "--profile":
			// codex exec resume rejects -p/--profile after `exec resume`,
			// whereas top-level `codex -p <profile> exec resume` is accepted.
			if i+1 < len(opts.execExtra) {
				resumePreExec = append(resumePreExec, arg, opts.execExtra[i+1])
				i++
			}
		case strings.HasPrefix(arg, "--profile=") || strings.HasPrefix(arg, "-p="):
			resumePreExec = append(resumePreExec, arg)
		case arg == "--color":
			// codex exec resume rejects exec-only --color <COLOR>.
			if i+1 < len(opts.execExtra) {
				i++
			}
		case strings.HasPrefix(arg, "--color="):
			// codex exec resume rejects exec-only --color=<COLOR>.
		default:
			resumeFlags = append(resumeFlags, arg)
		}
	}

	args := make([]string, 0, len(resumePreExec)+len(resumeFlags)+len(resumeTail)+20)
	args = append(args, resumePreExec...)
	args = append(args, "exec", "resume", "--json", "--skip-git-repo-check")
	if !opts.hasIgnoreUserConfig && !opts.hasProfile {
		args = append(args, "--ignore-user-config")
	}
	var extraEnv map[string]string
	if mcpURL != "" {
		args = append(args, "-c", fmt.Sprintf("mcp_servers.treedb.url=%s", strconv.Quote(mcpURL)))
		authArgs, authEnv := codexMCPAuthArgsAndEnv(r.mcpAuthHeaderForURL(mcpURL))
		args = append(args, authArgs...)
		if len(authEnv) > 0 {
			extraEnv = authEnv
		}
	}
	if m := strings.TrimSpace(r.Model); m != "" {
		args = append(args, "--model", m)
	}
	if eff := normalizeCodexEffort(r.Effort); eff != "" &&
		!hasCodexConfigKey(resumePreExec[opts.preScanStart:], "model_reasoning_effort") &&
		!hasCodexConfigKey(resumeFlags, "model_reasoning_effort") {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%s", strconv.Quote(eff)))
	}
	args = append(args, resumeFlags...)
	// Enforce the resolved sandbox policy AFTER configured runner flags so
	// last-write-wins matches the initial command's `-s` flag precedence over
	// any `-c sandbox_mode=...` config override.
	if sandboxMode, ok := opts.effectiveResumeSandboxMode(); ok {
		args = append(args, "-c", fmt.Sprintf("sandbox_mode=%s", strconv.Quote(sandboxMode)))
	}
	if len(resumeTail) > 0 {
		args = append(args, resumeTail...)
	} else {
		args = append(args, "--")
	}
	args = append(args, strings.TrimSpace(threadID), "-")

	return harnessCommand{
		Bin:       opts.bin,
		Args:      args,
		StdinData: []byte(followUpPrompt),
		ExtraEnv:  extraEnv,
	}
}

type codexTurnStream struct {
	LastAssistant   string
	InputTokens     int64
	CacheReadTokens int64
	OutputTokens    int64
	Turns           int
	ToolCalls       int
	Model           string
	ThreadID        string
	TurnFailedErr   string
	StreamErr       string
	AnyJSONLine     bool
}

func (s codexTurnStream) errMessage() string {
	if s.TurnFailedErr != "" {
		return s.TurnFailedErr
	}
	return s.StreamErr
}

// quotaErrorMessage checks both retained failure diagnostics independently so a
// generic turn.failed event cannot mask a quota-exhaustion error event.
func (s codexTurnStream) quotaErrorMessage() string {
	if s.TurnFailedErr != "" && isProviderQuotaExhaustedMsg(s.TurnFailedErr) {
		return s.TurnFailedErr
	}
	if s.StreamErr != "" && isProviderQuotaExhaustedMsg(s.StreamErr) {
		return s.StreamErr
	}
	return ""
}

// parseCodexTurnStream parses Codex `--json` NDJSON output from a single turn
// or follow-up resume invocation using jsoncodec/jsonparser exclusively.
func parseCodexTurnStream(raw []byte) codexTurnStream {
	var res codexTurnStream
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return res
	}
	for _, line := range bytes.Split(trimmed, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' || !jsoncodec.Valid(line) {
			continue
		}
		res.AnyJSONLine = true
		env, err := decodeEnvelopeMeta(line)
		if err != nil {
			continue
		}
		if env.typ == "thread.started" && res.ThreadID == "" {
			if id := strings.TrimSpace(env.threadID); id != "" {
				res.ThreadID = id
			}
		}
		if env.assistantText != "" {
			res.LastAssistant = env.assistantText
		}
		switch env.typ {
		case "turn.completed":
			// A completed turn clears any earlier transient reconnect/retry error notice.
			res.StreamErr = ""
			res.InputTokens += env.inputTokens
			res.CacheReadTokens += env.cacheReadTokens
			res.OutputTokens += env.outputTokens
			res.Turns++
			if env.model != "" && res.Model == "" {
				res.Model = env.model
			}
		case "item.completed":
			if env.itemType == "mcp_tool_call" {
				res.ToolCalls++
			}
		case "turn.failed":
			if msg := strings.TrimSpace(env.errMsg); msg != "" {
				res.TurnFailedErr = msg
			} else {
				res.TurnFailedErr = "runner reported turn.failed"
			}
		case "error":
			if msg := strings.TrimSpace(env.errMsg); msg != "" {
				res.StreamErr = msg
			} else {
				res.StreamErr = "runner reported error"
			}
		}
	}
	return res
}

func patchModifiesCitation(p FindingPatch) bool {
	if p.Path != nil && strings.TrimSpace(*p.Path) != "" {
		return true
	}
	if p.Line != nil && *p.Line > 0 {
		return true
	}
	if p.EndLine != nil && *p.EndLine > 0 {
		return true
	}
	return false
}

// filterValidCitationUpdates verifies citation-changing update patches against
// req.RepoDir@req.HeadSHA before committing them to acc so an invalid follow-up
// citation update (e.g. line past EOF or missing file) is skipped instead of
// corrupting an existing valid finding that would later be dropped.
func filterValidCitationUpdates(
	ctx context.Context,
	runCtx context.Context,
	req ReviewRequest,
	acc *FindingAccumulator,
	delta FindingDelta,
	kind string,
	round int,
	stage FollowUpStage,
	logf func(string, ...any),
) (FindingDelta, error) {
	if len(delta.Update) == 0 || strings.TrimSpace(req.RepoDir) == "" || !IsValidCommitSHA(req.HeadSHA) {
		return delta, nil
	}

	removedIDs := make(map[string]struct{}, len(delta.Remove))
	for _, rem := range delta.Remove {
		if id := strings.TrimSpace(rem.ID); id != "" {
			removedIDs[id] = struct{}{}
		}
	}

	activeByID := make(map[string]ReviewFinding)
	for _, entry := range acc.Entries() {
		if _, removed := removedIDs[entry.ID]; removed {
			continue
		}
		activeByID[entry.ID] = entry.ReviewFinding
	}

	filtered := make([]FindingPatch, 0, len(delta.Update))
	var verifyDeadline time.Time
	for _, patch := range delta.Update {
		id := strings.TrimSpace(patch.ID)
		cur, ok := activeByID[id]
		if !ok || !patchModifiesCitation(patch) {
			filtered = append(filtered, patch)
			continue
		}

		candidate := cloneReviewFinding(cur)
		changed, warn := applyFindingPatch(&candidate, patch)
		if warn != "" || !changed {
			filtered = append(filtered, patch)
			continue
		}

		if errors.Is(ctx.Err(), context.Canceled) {
			return delta, ctx.Err()
		}
		verifyBase := ctx
		if runCtx.Err() != nil {
			verifyBase = context.WithoutCancel(ctx)
		}
		if verifyDeadline.IsZero() {
			verifyDeadline = time.Now().Add(15 * time.Second)
			if runCtx.Err() == nil {
				if d, hasDeadline := runCtx.Deadline(); hasDeadline && d.Before(verifyDeadline) {
					verifyDeadline = d
				}
			}
		}
		if time.Until(verifyDeadline) <= 0 {
			if logf != nil {
				logf("autoreview: %s follow-up round %d (%s) skipping citation update for %s: verification deadline exhausted; preserving original finding",
					kind, round, stage, id)
			}
			continue
		}
		verifyCtx, verifyCancel := context.WithDeadline(verifyBase, verifyDeadline)
		verified, dropped, vErr := VerifyFindingCitations(verifyCtx, req.RepoDir, req.HeadSHA, []ReviewFinding{candidate}, req.DiffHunks)
		verifyCancel()
		if vErr != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return delta, ctx.Err()
			}
			if logf != nil {
				logf("autoreview: %s follow-up round %d (%s) skipping citation update for %s due to verification error (%v); preserving original finding",
					kind, round, stage, id, vErr)
			}
			continue
		}
		if dropped > 0 || len(verified) == 0 {
			if logf != nil {
				logf("autoreview: %s follow-up round %d (%s) skipping invalid citation update for %s (%s:%d at %s); preserving original finding",
					kind, round, stage, id, candidate.Path, candidate.Line, shortSHA(req.HeadSHA))
			}
			continue
		}

		activeByID[id] = candidate
		filtered = append(filtered, patch)
	}

	delta.Update = filtered
	return delta, nil
}

// runCodexFollowUpRounds executes up to 2 bounded warm-session delta follow-up
// rounds (FollowUpConfirm then FollowUpCrossFile) via `codex exec resume` using
// the isolated temp CODEX_HOME already prepared in env.
func runCodexFollowUpRounds(
	ctx context.Context,
	runCtx context.Context,
	r *CLIRunner,
	kind string,
	req ReviewRequest,
	mcpURL string,
	env []string,
	out ReviewOutput,
) (ReviewOutput, error) {
	stages := []FollowUpStage{FollowUpConfirm, FollowUpCrossFile}
	maxRounds := r.MaxFollowupRounds
	if maxRounds > len(stages) {
		maxRounds = len(stages)
	}
	if maxRounds <= 0 {
		return out, nil
	}

	threadID := extractCodexThreadID([]byte(out.RawOutput))
	if threadID == "" {
		if r.Logf != nil {
			r.Logf("autoreview: skipping %s follow-up rounds for %s#%d@%s: missing thread_id in initial output",
				kind, req.Repo, req.PRNumber, shortSHA(req.HeadSHA))
		}
		return out, nil
	}

	acc := NewFindingAccumulator(out.Findings)
	totalToolCalls := out.ToolCalls
	policy := DefaultFollowUpPolicy()
	policy.MaxRounds = maxRounds

	for round := 1; round <= maxRounds; round++ {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ReviewOutput{}, ctx.Err()
		}
		if runCtx.Err() != nil {
			if r.Logf != nil {
				r.Logf("autoreview: skipping %s follow-up round %d (%s): %v", kind, round, stages[round-1], runCtx.Err())
			}
			break
		}

		stage := stages[round-1]
		prompt := BuildDeltaFollowUpPrompt(stage, req.Repo, req.HeadSHA, acc.CompactIndex())
		fuCmd := buildCodexFollowUpCommand(r, kind, mcpURL, threadID, prompt)

		start := time.Now()
		cmd := exec.CommandContext(runCtx, fuCmd.Bin, fuCmd.Args...)
		cmdEnv := env
		for k, v := range fuCmd.ExtraEnv {
			cmdEnv = setEnvKey(cmdEnv, k, v)
		}
		cmd.Env = ensureBinDirInPATH(cmdEnv, fuCmd.Bin)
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

		stream := parseCodexTurnStream(stdout.buf.Bytes())
		out.InputTokens += stream.InputTokens
		out.CacheReadTokens += stream.CacheReadTokens
		out.OutputTokens += stream.OutputTokens
		out.Turns += stream.Turns
		out.ToolCalls += stream.ToolCalls
		out.DurationMs += elapsedMs
		totalToolCalls += stream.ToolCalls
		if strings.TrimSpace(out.Model) == "" && stream.Model != "" {
			out.Model = stream.Model
		}

		if errors.Is(ctx.Err(), context.Canceled) {
			return ReviewOutput{}, ctx.Err()
		}

		streamErrMsg := stream.errMessage()
		quotaErrMsg := stream.quotaErrorMessage()
		stderrMsg := strings.TrimSpace(stderr.String())
		if runErr != nil {
			// Classify full untruncated diagnostics before truncating for display
			// so quota markers past byte 512 still trip the circuit breaker.
			if quotaErrMsg != "" {
				return out, &codexFollowUpQuotaError{
					kind:    kind,
					round:   round,
					stage:   stage,
					cause:   runErr,
					snippet: truncateErrSnippet(quotaErrMsg, 512),
				}
			}
			if stderrMsg != "" && isProviderQuotaExhaustedMsg(stderrMsg) {
				return out, &codexFollowUpQuotaError{
					kind:    kind,
					round:   round,
					stage:   stage,
					cause:   runErr,
					snippet: truncateErrSnippet(stderrMsg, 512),
				}
			}
			if IsProviderQuotaExhaustedError(runErr) {
				return out, &codexFollowUpQuotaError{
					kind:    kind,
					round:   round,
					stage:   stage,
					cause:   runErr,
					snippet: truncateErrSnippet(runErr.Error(), 512),
				}
			}
			var refusalDetail string
			switch {
			case isContentFilterRefusalMsg(streamErrMsg):
				refusalDetail = streamErrMsg
			case isContentFilterRefusalMsg(stderrMsg):
				refusalDetail = stderrMsg
			case isContentFilterRefusalMsg(runErr.Error()):
				refusalDetail = runErr.Error()
			}
			if refusalDetail != "" {
				if r.Logf != nil {
					r.Logf("autoreview: %s follow-up round %d (%s) hit %s; keeping %d accumulated finding(s): %s",
						kind, round, stage, ContentFilterRefusalCode, len(out.Findings), truncateErrSnippet(refusalDetail, 256))
				}
				break
			}
			if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				if r.Logf != nil {
					r.Logf("autoreview: %s follow-up round %d (%s) timed out; keeping accumulated findings", kind, round, stage)
				}
			} else if r.Logf != nil {
				r.Logf("autoreview: %s follow-up round %d (%s) exited %v; keeping accumulated findings", kind, round, stage, runErr)
			}
			break
		}

		if streamErrMsg != "" {
			if quotaErrMsg != "" {
				return out, &codexFollowUpQuotaError{
					kind:    kind,
					round:   round,
					stage:   stage,
					snippet: truncateErrSnippet(quotaErrMsg, 512),
				}
			}
			if isContentFilterRefusalMsg(streamErrMsg) {
				if r.Logf != nil {
					r.Logf("autoreview: %s follow-up round %d (%s) hit %s; keeping %d accumulated finding(s): %s",
						kind, round, stage, ContentFilterRefusalCode, len(out.Findings), truncateErrSnippet(streamErrMsg, 256))
				}
				break
			}
			if r.Logf != nil {
				r.Logf("autoreview: %s follow-up round %d (%s) reported stream error (%s); keeping accumulated findings", kind, round, stage, truncateErrSnippet(streamErrMsg, 256))
			}
			break
		}

		if stdout.truncated {
			if r.Logf != nil {
				r.Logf("autoreview: %s follow-up round %d (%s) stdout truncated at %d bytes; keeping accumulated findings", kind, round, stage, maxRunnerStdoutBytes)
			}
			break
		}

		if stream.Turns == 0 {
			if r.Logf != nil {
				r.Logf("autoreview: %s follow-up round %d (%s) exited without turn.completed; keeping accumulated findings", kind, round, stage)
			}
			break
		}

		delta, dErr := ParseStrictFindingDelta([]byte(stream.LastAssistant))
		if dErr != nil {
			if r.Logf != nil {
				r.Logf("autoreview: %s follow-up round %d (%s) delta parse warning: %v; keeping accumulated findings", kind, round, stage, dErr)
			}
			break
		}

		delta, vErr := filterValidCitationUpdates(ctx, runCtx, req, acc, delta, kind, round, stage, r.Logf)
		if vErr != nil {
			return ReviewOutput{}, vErr
		}

		stats := acc.Apply(delta)
		out.RemovedCount += stats.Removed
		out.Findings = acc.Findings()
		if stats.SummaryUpdated {
			out.Summary = acc.Summary()
		} else if stats.Added > 0 || stats.Updated > 0 || stats.Removed > 0 {
			if len(out.Findings) == 0 {
				out.Summary = "No actionable defects found."
			} else {
				out.Summary = fmt.Sprintf("Review found %d actionable finding(s).", len(out.Findings))
			}
		}
		out.FollowupRounds++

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
