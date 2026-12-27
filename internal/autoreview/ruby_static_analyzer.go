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

const rubyStaticAnalyzerName = "ruby-static"

var rubyToolAllowedEnvKeys = []string{
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"LANG",
	"LC_ALL",
}

// RubyStaticAnalyzer implements a strictly read-only StaticAnalyzer for Ruby
// repositories using `rubocop --config <trusted> --format json --cache false`.
//
// Hard guard: `.rubocop.yml` can execute arbitrary Ruby via `require:`.
// RubyStaticAnalyzer ALWAYS passes an explicit trusted empty YAML config
// outside the PR worktree and forbids `--require`, `-r`, `--plugin`, and all
// auto-correct/auto-gen flags.
type RubyStaticAnalyzer struct {
	Timeout    time.Duration
	RubocopBin string
	Env        []string
	Logf       func(string, ...any)
}

func (a *RubyStaticAnalyzer) Name() string {
	return rubyStaticAnalyzerName
}

func (a *RubyStaticAnalyzer) Languages() []string {
	return []string{"ruby"}
}

func (a *RubyStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	var timeout time.Duration
	var binOverride string
	var env []string
	if a != nil {
		timeout = a.Timeout
		binOverride = a.RubocopBin
		env = a.Env
	}
	return runWave4StaticAnalyzer(ctx, req, wave4AnalyzerSpec{
		Name:           rubyStaticAnalyzerName,
		DefaultLang:    "ruby",
		DefaultBin:     "rubocop",
		BinOverride:    binOverride,
		Timeout:        timeout,
		Extensions:     []string{".rb", ".rake", ".gemspec"},
		AllowedEnvKeys: rubyToolAllowedEnvKeys,
		BaseEnv:        env,
		BuildRunner: func(procEnv []string) (wave4RunFunc, func(), error) {
			cfgPath, cleanupCfg, err := writeTempFileWithContent("treedb-rubocop-cfg-*.yml", "AllCops:\n  NewCops: enable\n  SuggestExtensions: false\n")
			if err != nil {
				return nil, nil, err
			}
			run := func(rctx context.Context, binPath, worktreeDir string, relFiles []string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
				return runRubocopJSON(rctx, binPath, cfgPath, procEnv, worktreeDir, relFiles, allowed)
			}
			return run, cleanupCfg, nil
		},
	})
}

func validateRubocopArgs(args []string, trustedCfgPath string) error {
	if err := validateNoDisallowedFlags(
		"rubocop", args,
		"--require", "-r", "--plugin",
		"--auto-correct", "--autocorrect", "--autocorrect-all", "-a", "-A",
		"--auto-correct-all", "--fix-layout", "-x", "--auto-gen-config",
		"--server", "--start-server", "--restart-server", "--stop-server",
		"--regenerate-todo", "--out", "-o", "--cache-root",
	); err != nil {
		return err
	}
	return validateTrustedConfigFlag("rubocop", args, trustedCfgPath, "--config", "-c")
}

func runRubocopJSON(
	ctx context.Context,
	rubocopBin, cfgPath string,
	env []string,
	worktreeRoot string,
	relFiles []string,
	allowed map[string]struct{},
) ([]StaticDiagnostic, error) {
	args := make([]string, 0, len(relFiles)+10)
	args = append(args,
		"--config", cfgPath,
		"--format", "json",
		"--force-exclusion",
		"--no-color",
		"--cache", "false",
		"--",
	)
	args = append(args, relFiles...)
	if err := validateRubocopArgs(args, cfgPath); err != nil {
		return nil, err
	}

	stdoutStr, stderrStr, stdoutTrunc, stderrTrunc, runErr := execReadOnlyTool(
		ctx, rubocopBin, args, env, worktreeRoot, defaultWave4MaxOutBytes, maxGoStaticStderrBytes,
	)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stdoutTrunc || stderrTrunc {
		return nil, fmt.Errorf("rubocop output exceeded limit")
	}
	// rubocop exits 0 (clean) or 1 (offenses found); exit 2+ is error.
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 1 {
			if msg := strings.TrimSpace(stderrStr); msg != "" {
				return nil, fmt.Errorf("%w: %s", runErr, msg)
			}
			return nil, runErr
		}
	}
	rawOut := strings.TrimSpace(stdoutStr)
	if rawOut == "" {
		if runErr != nil {
			return nil, fmt.Errorf("rubocop exited with offenses status but wrote empty json: %w", runErr)
		}
		return nil, nil
	}
	return parseRubocopJSON([]byte(rawOut), worktreeRoot, allowed)
}

func parseRubocopJSON(data []byte, worktreeRoot string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
	filesArr, dt, _, err := jsonparser.Get(data, "files")
	if err != nil {
		return nil, fmt.Errorf("missing files array in rubocop json: %w", err)
	}
	if dt != jsonparser.Array {
		return nil, fmt.Errorf("expected rubocop files array, got %s", dt)
	}
	var diags []StaticDiagnostic
	var scratch []byte
	err = jsoncodec.DecodeArray(filesArr, func(fileItem []byte, fdt jsonparser.ValueType) error {
		if fdt != jsonparser.Object {
			return nil
		}
		var pathStr string
		var offensesRaw []byte
		if dErr := jsoncodec.DecodeObject(fileItem, func(k, v []byte, vdt jsonparser.ValueType) error {
			switch string(k) {
			case "path":
				var sErr error
				pathStr, sErr = jsoncodec.String(v, vdt, &scratch)
				return sErr
			case "offenses":
				if vdt == jsonparser.Array {
					offensesRaw = v
				}
			}
			return nil
		}); dErr != nil {
			return dErr
		}
		relPath := relWorktreePath(pathStr, worktreeRoot)
		if relPath == "" {
			return nil
		}
		if len(allowed) > 0 {
			if _, ok := allowed[relPath]; !ok {
				return nil
			}
		}
		if len(offensesRaw) == 0 {
			return nil
		}
		return jsoncodec.DecodeArray(offensesRaw, func(off []byte, odt jsonparser.ValueType) error {
			if odt != jsonparser.Object {
				return nil
			}
			var sev, msg, cop string
			var startLine, lastLine int
			if dErr := jsoncodec.DecodeObject(off, func(k, v []byte, kdt jsonparser.ValueType) error {
				var fErr error
				switch string(k) {
				case "severity":
					sev, fErr = jsoncodec.String(v, kdt, &scratch)
				case "message":
					msg, fErr = jsoncodec.String(v, kdt, &scratch)
				case "cop_name":
					cop, fErr = jsoncodec.String(v, kdt, &scratch)
				case "location":
					if kdt == jsonparser.Object {
						if sl, slErr := jsonparser.GetInt(v, "start_line"); slErr == nil && sl > 0 {
							startLine = int(sl)
						}
						if ll, llErr := jsonparser.GetInt(v, "last_line"); llErr == nil && ll > 0 {
							lastLine = int(ll)
						}
					}
				}
				return fErr
			}); dErr != nil {
				return dErr
			}
			msg = strings.TrimSpace(msg)
			cop = strings.TrimSpace(cop)
			if msg == "" {
				return nil
			}
			if startLine <= 0 {
				startLine = 1
			}
			if lastLine < startLine {
				lastLine = startLine
			}
			outSev, cat := classifyRubocopOffense(sev, cop)
			rule := "rubocop"
			title := "rubocop"
			if cop != "" {
				rule = "rubocop/" + cop
				title = fmt.Sprintf("rubocop (%s)", cop)
			}
			diags = append(diags, StaticDiagnostic{
				Analyzer: rubyStaticAnalyzerName,
				Path:     relPath,
				Line:     startLine,
				EndLine:  lastLine,
				Severity: outSev,
				Category: cat,
				Rule:     rule,
				Title:    title,
				Message:  msg,
			})
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return diags, nil
}

func classifyRubocopOffense(rawSev, cop string) (severity, category string) {
	lowSev := strings.ToLower(strings.TrimSpace(rawSev))
	lowCop := strings.ToLower(strings.TrimSpace(cop))
	if strings.HasPrefix(lowCop, "security/") {
		return "high", "security"
	}
	if lowSev == "fatal" || lowSev == "error" || strings.HasPrefix(lowCop, "lint/") {
		return "high", "bug"
	}
	if lowSev == "warning" {
		return "medium", "correctness"
	}
	return "low", "correctness"
}
