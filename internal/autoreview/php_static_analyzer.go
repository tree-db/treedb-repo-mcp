package autoreview

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const phpStaticAnalyzerName = "php-static"

var phpToolAllowedEnvKeys = []string{
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"LANG",
	"LC_ALL",
}

// PHPStaticAnalyzer implements an opt-in, explicitly sandboxed StaticAnalyzer
// for PHP repositories using `phpstan analyse --no-progress --no-interaction
// --error-format=json --configuration=<trusted>`.
//
// Security note: PHPStan executes PHP code via autoloaders, bootstrap files,
// and composer scripts/plugins. PHPStaticAnalyzer is NOT auto-registered by
// NewManager on untrusted PRs. Register it explicitly via
// ManagerConfig.StaticAnalyzers only inside an OS/container sandbox. By default
// (AllowUntrustedPHP=false) it also refuses worktrees containing phpstan.neon*,
// *.phar, symlinks, vendor/ (including symlinks named vendor), or composer.json
// scripts/file autoloaders/allow-plugins (parsed via encoding/json).
type PHPStaticAnalyzer struct {
	Timeout           time.Duration
	PHPStanBin        string
	AllowUntrustedPHP bool
	Sandbox           StaticSandboxConfig
	Env               []string
	Logf              func(string, ...any)
}

func (a *PHPStaticAnalyzer) Name() string {
	return phpStaticAnalyzerName
}

func (a *PHPStaticAnalyzer) Languages() []string {
	return []string{"php"}
}

func (a *PHPStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	var timeout time.Duration
	var binOverride string
	var env []string
	var allowUntrusted bool
	var sandbox StaticSandboxConfig
	if a != nil {
		timeout = a.Timeout
		binOverride = a.PHPStanBin
		env = a.Env
		allowUntrusted = a.AllowUntrustedPHP
		sandbox = a.Sandbox
	}
	var guard func(string) error
	if !allowUntrusted {
		guard = checkPHPWorktreeSafe
	}
	return runWave4StaticAnalyzer(ctx, req, wave4AnalyzerSpec{
		Name:               phpStaticAnalyzerName,
		DefaultLang:        "php",
		DefaultBin:         "phpstan",
		BinOverride:        binOverride,
		Timeout:            timeout,
		Extensions:         []string{".php"},
		AllowedEnvKeys:     phpToolAllowedEnvKeys,
		BaseEnv:            env,
		ExtraWorktreeGuard: guard,
		BuildRunner: func(procEnv []string) (wave4RunFunc, func(), error) {
			cfgPath, cleanupCfg, err := writeTempFileWithContent("treedb-phpstan-*.neon", "parameters:\n\tlevel: 5\n\tparallel:\n\t\tmaximumNumberOfProcesses: 1\n")
			if err != nil {
				return nil, nil, err
			}
			run := func(rctx context.Context, binPath, worktreeDir string, relFiles []string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
				return runPHPStanJSON(rctx, sandbox, binPath, cfgPath, procEnv, worktreeDir, relFiles, allowed)
			}
			return run, cleanupCfg, nil
		},
	})
}

func checkPHPWorktreeSafe(worktreeDir string) error {
	var unsafeReason string
	err := filepath.WalkDir(worktreeDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk php worktree: %w", walkErr)
		}
		low := strings.ToLower(d.Name())
		// Check vendor (dir OR symlink!) and reject all symlinks before IsDir().
		if low == "vendor" {
			unsafeReason = "skipped untrusted php worktree containing vendor/"
			return fs.SkipAll
		}
		if d.Type()&os.ModeSymlink != 0 {
			unsafeReason = fmt.Sprintf("skipped untrusted php symlink %s", d.Name())
			return fs.SkipAll
		}
		if d.IsDir() {
			if low == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(low, ".phar") {
			unsafeReason = fmt.Sprintf("skipped untrusted php archive %s", d.Name())
			return fs.SkipAll
		}
		switch low {
		case "phpstan.neon", "phpstan.neon.dist", "phpstan.dist.neon":
			unsafeReason = fmt.Sprintf("skipped untrusted php worktree containing %s", d.Name())
			return fs.SkipAll
		case "composer.json":
			data, rErr := readFileCapped(path, maxCSharpProjFileBytes)
			if rErr != nil {
				return fmt.Errorf("read composer.json: %w", rErr)
			}
			if reason := checkComposerJSONSafe(data); reason != "" {
				unsafeReason = reason
				return fs.SkipAll
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if unsafeReason != "" {
		return fmt.Errorf("%s", unsafeReason)
	}
	return nil
}

func checkComposerJSONSafe(data []byte) string {
	var unsafeReason string
	err := jsoncodec.DecodeObject(data, func(k, v []byte, dt jsonparser.ValueType) error {
		if unsafeReason != "" {
			return nil
		}
		key := strings.ToLower(strings.TrimSpace(string(k)))
		switch key {
		case "scripts":
			unsafeReason = "skipped untrusted php composer.json containing scripts"
		case "autoload", "autoload-dev":
			if dt == jsonparser.Object {
				return jsoncodec.DecodeObject(v, func(ak, _ []byte, _ jsonparser.ValueType) error {
					if unsafeReason == "" && strings.EqualFold(strings.TrimSpace(string(ak)), "files") {
						unsafeReason = "skipped untrusted php composer.json containing file autoloaders"
					}
					return nil
				})
			}
		case "config":
			if dt == jsonparser.Object {
				return jsoncodec.DecodeObject(v, func(ck, _ []byte, _ jsonparser.ValueType) error {
					if unsafeReason == "" && strings.EqualFold(strings.TrimSpace(string(ck)), "allow-plugins") {
						unsafeReason = "skipped untrusted php composer.json containing allow-plugins"
					}
					return nil
				})
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Sprintf("skipped unparseable composer.json: %v", err)
	}
	return unsafeReason
}

func validatePHPStanArgs(args []string, trustedCfgPath string) error {
	if err := validateNoDisallowedFlags("phpstan", args, "--autoload-file", "-a", "--debug", "--xdebug", "--generate-baseline", "-b"); err != nil {
		return err
	}
	return validateTrustedConfigFlag("phpstan", args, trustedCfgPath, "--configuration", "-c")
}

func runPHPStanJSON(
	ctx context.Context,
	sandbox StaticSandboxConfig,
	phpstanBin, cfgPath string,
	env []string,
	worktreeRoot string,
	relFiles []string,
	allowed map[string]struct{},
) ([]StaticDiagnostic, error) {
	args := make([]string, 0, len(relFiles)+8)
	args = append(args,
		"analyse",
		"--no-progress",
		"--no-interaction",
		"--error-format=json",
		"--configuration="+cfgPath,
		"--",
	)
	args = append(args, relFiles...)
	if err := validatePHPStanArgs(args, cfgPath); err != nil {
		return nil, err
	}

	stdoutStr, stderrStr, stdoutTrunc, stderrTrunc, runErr := execReadOnlyToolWithSandbox(
		ctx, sandbox, phpstanBin, args, env, worktreeRoot, []string{cfgPath}, nil, defaultWave4MaxOutBytes, maxGoStaticStderrBytes,
	)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stdoutTrunc || stderrTrunc {
		return nil, fmt.Errorf("phpstan output exceeded limit")
	}
	// phpstan exits 0 (clean) or 1 (analysis errors found); 2+ indicates crash/config error.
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
			return nil, fmt.Errorf("phpstan exited with errors status but wrote empty json: %w", runErr)
		}
		return nil, nil
	}
	return parsePHPStanJSON([]byte(rawOut), worktreeRoot, allowed)
}

func parsePHPStanJSON(data []byte, worktreeRoot string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
	// Fail closed on top-level internal/runtime errors reported via totals.errors or errors[].
	if rawErrs, edt, _, gErr := jsonparser.Get(data, "errors"); gErr == nil {
		if edt != jsonparser.Array {
			return nil, fmt.Errorf("expected phpstan errors array, got %s", edt)
		}
		count := 0
		_ = jsoncodec.DecodeArray(rawErrs, func(_ []byte, _ jsonparser.ValueType) error {
			count++
			return nil
		})
		if count > 0 {
			return nil, fmt.Errorf("phpstan reported %d top-level error(s)", count)
		}
	}
	if rawTotal, tdt, _, gErr := jsonparser.Get(data, "totals", "errors"); gErr == nil {
		if tdt != jsonparser.Number {
			return nil, fmt.Errorf("expected numeric phpstan totals.errors, got %s", tdt)
		}
		if errCount, err := jsonparser.ParseInt(rawTotal); err != nil || errCount > 0 {
			return nil, fmt.Errorf("phpstan reported internal error(s): %s", string(rawTotal))
		}
	}
	filesObj, dt, _, err := jsonparser.Get(data, "files")
	if err != nil {
		return nil, fmt.Errorf("missing files object in phpstan json: %w", err)
	}
	if dt == jsonparser.Array {
		count := 0
		_ = jsoncodec.DecodeArray(filesObj, func(_ []byte, _ jsonparser.ValueType) error {
			count++
			return nil
		})
		if count == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("expected phpstan files object or empty array, got non-empty array")
	}
	if dt != jsonparser.Object {
		return nil, fmt.Errorf("expected phpstan files object, got %s", dt)
	}
	var diags []StaticDiagnostic
	var scratch []byte
	err = jsoncodec.DecodeObject(filesObj, func(fk, fv []byte, fdt jsonparser.ValueType) error {
		if fdt != jsonparser.Object {
			return fmt.Errorf("expected phpstan file object for %q, got %s", string(fk), fdt)
		}
		relPath := relWorktreePath(string(fk), worktreeRoot)
		if relPath == "" {
			return nil
		}
		if len(allowed) > 0 {
			if _, ok := allowed[relPath]; !ok {
				return nil
			}
		}
		msgsRaw, mdt, _, mErr := jsonparser.Get(fv, "messages")
		if mErr != nil || mdt != jsonparser.Array {
			return fmt.Errorf("missing phpstan messages array for %q", relPath)
		}
		return jsoncodec.DecodeArray(msgsRaw, func(mItem []byte, itemDT jsonparser.ValueType) error {
			if itemDT != jsonparser.Object {
				return nil
			}
			var msg, identifier string
			var line int
			if dErr := jsoncodec.DecodeObject(mItem, func(k, v []byte, vdt jsonparser.ValueType) error {
				var fErr error
				switch string(k) {
				case "message":
					msg, fErr = jsoncodec.String(v, vdt, &scratch)
				case "identifier":
					if vdt != jsonparser.Null {
						identifier, fErr = jsoncodec.String(v, vdt, &scratch)
					}
				case "line":
					if n, iErr := jsoncodec.Int64(v, vdt); iErr == nil {
						line = int(n)
					}
				}
				return fErr
			}); dErr != nil {
				return dErr
			}
			msg = strings.TrimSpace(msg)
			identifier = strings.TrimSpace(identifier)
			if msg == "" {
				return nil
			}
			if line <= 0 {
				line = 1
			}
			rule := "phpstan"
			title := "phpstan"
			if identifier != "" {
				rule = "phpstan/" + identifier
				title = fmt.Sprintf("phpstan (%s)", identifier)
			}
			diags = append(diags, StaticDiagnostic{
				Analyzer: phpStaticAnalyzerName,
				Path:     relPath,
				Line:     line,
				EndLine:  line,
				Severity: "high",
				Category: "bug",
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
