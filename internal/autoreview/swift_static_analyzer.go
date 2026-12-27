package autoreview

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const swiftStaticAnalyzerName = "swift-static"

var swiftToolAllowedEnvKeys = []string{
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"LANG",
	"LC_ALL",
}

// SwiftStaticAnalyzer implements a strictly read-only StaticAnalyzer for Swift
// repositories using `swiftlint lint --config <trusted> --reporter json --no-cache`.
//
// Hard guard: SwiftStaticAnalyzer NEVER loads repo `.swiftlint.yml`, NEVER runs
// `swift build`/`swift test`, and forbids `--fix` / `--autocorrect` flags.
type SwiftStaticAnalyzer struct {
	Timeout      time.Duration
	SwiftLintBin string
	Env          []string
	Logf         func(string, ...any)
}

func (a *SwiftStaticAnalyzer) Name() string {
	return swiftStaticAnalyzerName
}

func (a *SwiftStaticAnalyzer) Languages() []string {
	return []string{"swift"}
}

func (a *SwiftStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	var timeout time.Duration
	var binOverride string
	var env []string
	if a != nil {
		timeout = a.Timeout
		binOverride = a.SwiftLintBin
		env = a.Env
	}
	return runWave4StaticAnalyzer(ctx, req, wave4AnalyzerSpec{
		Name:           swiftStaticAnalyzerName,
		DefaultLang:    "swift",
		DefaultBin:     "swiftlint",
		BinOverride:    binOverride,
		Timeout:        timeout,
		Extensions:     []string{".swift"},
		AllowedEnvKeys: swiftToolAllowedEnvKeys,
		BaseEnv:        env,
		BuildRunner: func(procEnv []string) (wave4RunFunc, func(), error) {
			cfgPath, cleanupCfg, err := writeTempFileWithContent("treedb-swiftlint-cfg-*.yml", "disabled_rules: []\n")
			if err != nil {
				return nil, nil, err
			}
			run := func(rctx context.Context, binPath, worktreeDir string, relFiles []string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
				return runSwiftLintJSON(rctx, binPath, cfgPath, procEnv, worktreeDir, relFiles, allowed)
			}
			return run, cleanupCfg, nil
		},
	})
}

func validateSwiftLintArgs(args []string, trustedCfgPath string) error {
	if err := validateNoDisallowedFlags(
		"swiftlint", args,
		"--fix", "--autocorrect", "--baseline", "--write-baseline", "--strict",
		"--output", "--cache-path", "--enable-all-rules",
	); err != nil {
		return err
	}
	return validateTrustedConfigFlag("swiftlint", args, trustedCfgPath, "--config", "-c")
}

func runSwiftLintJSON(
	ctx context.Context,
	swiftLintBin, cfgPath string,
	env []string,
	worktreeRoot string,
	relFiles []string,
	allowed map[string]struct{},
) ([]StaticDiagnostic, error) {
	args := make([]string, 0, len(relFiles)+7)
	args = append(args, "lint", "--config", cfgPath, "--reporter", "json", "--no-cache", "--")
	args = append(args, relFiles...)
	if err := validateSwiftLintArgs(args, cfgPath); err != nil {
		return nil, err
	}

	stdoutStr, stderrStr, stdoutTrunc, stderrTrunc, runErr := execReadOnlyTool(
		ctx, swiftLintBin, args, env, worktreeRoot, defaultWave4MaxOutBytes, maxGoStaticStderrBytes,
	)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stdoutTrunc || stderrTrunc {
		return nil, fmt.Errorf("swiftlint output exceeded limit")
	}
	// swiftlint exits 0 (clean/warnings) or 2 (violations at error severity).
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 2 {
			if msg := strings.TrimSpace(stderrStr); msg != "" {
				return nil, fmt.Errorf("%w: %s", runErr, msg)
			}
			return nil, runErr
		}
	}
	rawOut := strings.TrimSpace(stdoutStr)
	if rawOut == "" || rawOut == "null" {
		if runErr != nil {
			return nil, fmt.Errorf("swiftlint exited with findings status but wrote empty/null json: %w", runErr)
		}
		return nil, nil
	}
	return parseSwiftLintJSON([]byte(rawOut), worktreeRoot, allowed)
}

func parseSwiftLintJSON(data []byte, worktreeRoot string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
	var diags []StaticDiagnostic
	var scratch []byte
	err := jsoncodec.DecodeArray(data, func(item []byte, dt jsonparser.ValueType) error {
		if dt != jsonparser.Object {
			return nil
		}
		var file, sev, ruleID, reason string
		var line int
		if dErr := jsoncodec.DecodeObject(item, func(k, v []byte, vdt jsonparser.ValueType) error {
			var fErr error
			switch string(k) {
			case "file":
				file, fErr = jsoncodec.String(v, vdt, &scratch)
			case "severity":
				sev, fErr = jsoncodec.String(v, vdt, &scratch)
			case "rule_id":
				ruleID, fErr = jsoncodec.String(v, vdt, &scratch)
			case "reason":
				reason, fErr = jsoncodec.String(v, vdt, &scratch)
			case "line":
				if n, iErr := jsoncodec.Int64(v, vdt); iErr == nil {
					line = int(n)
				}
			}
			return fErr
		}); dErr != nil {
			return dErr
		}
		relPath := relWorktreePath(file, worktreeRoot)
		if relPath == "" {
			return nil
		}
		if len(allowed) > 0 {
			if _, ok := allowed[relPath]; !ok {
				return nil
			}
		}
		reason = strings.TrimSpace(reason)
		ruleID = strings.TrimSpace(ruleID)
		if reason == "" {
			return nil
		}
		if line <= 0 {
			line = 1
		}
		outSev, cat := classifySwiftLintRule(sev, ruleID)
		rule := "swiftlint"
		title := "swiftlint"
		if ruleID != "" {
			rule = "swiftlint/" + ruleID
			title = fmt.Sprintf("swiftlint (%s)", ruleID)
		}
		diags = append(diags, StaticDiagnostic{
			Analyzer: swiftStaticAnalyzerName,
			Path:     relPath,
			Line:     line,
			EndLine:  line,
			Severity: outSev,
			Category: cat,
			Rule:     rule,
			Title:    title,
			Message:  reason,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return diags, nil
}

func classifySwiftLintRule(rawSev, ruleID string) (severity, category string) {
	lowRule := strings.ToLower(strings.TrimSpace(ruleID))
	lowSev := strings.ToLower(strings.TrimSpace(rawSev))
	if strings.Contains(lowRule, "force_unwrap") || strings.Contains(lowRule, "force_try") || strings.Contains(lowRule, "force_cast") {
		return "high", "bug"
	}
	if lowSev == "error" {
		return "high", "bug"
	}
	return "medium", "correctness"
}
