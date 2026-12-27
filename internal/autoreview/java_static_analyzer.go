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

const javaStaticAnalyzerName = "java-static"

const trustedPMDRulesetXML = `<?xml version="1.0"?>
<ruleset name="TreeDB ReadOnly Java Rules"
    xmlns="http://pmd.sourceforge.net/ruleset/2.0.0"
    xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance"
    xsi:schemaLocation="http://pmd.sourceforge.net/ruleset/2.0.0 https://pmd.sourceforge.io/ruleset_2_0_0.xsd">
    <description>Built-in read-only PMD ruleset (no repo-controlled rules or aux classpath).</description>
    <rule ref="category/java/bestpractices.xml"/>
    <rule ref="category/java/errorprone.xml"/>
    <rule ref="category/java/security.xml"/>
</ruleset>
`

var javaToolAllowedEnvKeys = []string{
	"JAVA_HOME",
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"LANG",
	"LC_ALL",
}

// JavaStaticAnalyzer implements a strictly read-only StaticAnalyzer for Java
// repositories using `pmd check --format json --no-cache --no-progress` with a
// trusted built-in ruleset written outside the PR worktree.
//
// Hard guard: JavaStaticAnalyzer NEVER runs `javac`, `mvn`, `gradle`, or any
// PR-controlled PMD ruleset XML or aux-classpath JARs.
type JavaStaticAnalyzer struct {
	Timeout time.Duration
	PMDBin  string
	Env     []string
	Logf    func(string, ...any)
}

func (a *JavaStaticAnalyzer) Name() string {
	return javaStaticAnalyzerName
}

func (a *JavaStaticAnalyzer) Languages() []string {
	return []string{"java"}
}

func (a *JavaStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	var timeout time.Duration
	var binOverride string
	var env []string
	if a != nil {
		timeout = a.Timeout
		binOverride = a.PMDBin
		env = a.Env
	}
	return runWave4StaticAnalyzer(ctx, req, wave4AnalyzerSpec{
		Name:           javaStaticAnalyzerName,
		DefaultLang:    "java",
		DefaultBin:     "pmd",
		BinOverride:    binOverride,
		Timeout:        timeout,
		Extensions:     []string{".java"},
		AllowedEnvKeys: javaToolAllowedEnvKeys,
		BaseEnv:        env,
		BuildRunner: func(procEnv []string) (wave4RunFunc, func(), error) {
			rulesetPath, cleanupRuleset, err := writeTempFileWithContent("treedb-pmd-ruleset-*.xml", trustedPMDRulesetXML)
			if err != nil {
				return nil, nil, err
			}
			run := func(rctx context.Context, binPath, worktreeDir string, relFiles []string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
				return runPMDJSON(rctx, binPath, rulesetPath, procEnv, worktreeDir, relFiles, allowed)
			}
			return run, cleanupRuleset, nil
		},
	})
}

func validatePMDArgs(args []string, trustedRulesetPath string) error {
	if err := validateNoDisallowedFlags("pmd", args, "--aux-classpath", "--cache", "--fix", "--short-names", "--report-file", "-r"); err != nil {
		return err
	}
	for i := 0; i < len(args); i++ {
		arg := strings.TrimSpace(args[i])
		low := strings.ToLower(arg)
		if arg == "-R" || low == "--rulesets" {
			if trustedRulesetPath == "" || i+1 >= len(args) || args[i+1] != trustedRulesetPath {
				return fmt.Errorf("autoreview: disallowed untrusted pmd ruleset flag %q", arg)
			}
			i++
			continue
		}
		if strings.HasPrefix(low, "--rulesets=") {
			val := strings.TrimSpace(arg[len("--rulesets="):])
			if trustedRulesetPath == "" || val != trustedRulesetPath {
				return fmt.Errorf("autoreview: disallowed untrusted pmd ruleset flag %q", arg)
			}
			continue
		}
		if strings.HasPrefix(arg, "-R=") {
			val := strings.TrimSpace(arg[len("-R="):])
			if trustedRulesetPath == "" || val != trustedRulesetPath {
				return fmt.Errorf("autoreview: disallowed untrusted pmd ruleset flag %q", arg)
			}
			continue
		}
		if strings.HasPrefix(arg, "-R") && len(arg) > 2 {
			val := strings.TrimSpace(arg[2:])
			if trustedRulesetPath == "" || val != trustedRulesetPath {
				return fmt.Errorf("autoreview: disallowed untrusted pmd ruleset flag %q", arg)
			}
		}
	}
	return nil
}

func runPMDJSON(
	ctx context.Context,
	pmdBin, rulesetPath string,
	env []string,
	worktreeRoot string,
	relFiles []string,
	allowed map[string]struct{},
) ([]StaticDiagnostic, error) {
	// PMD 7 splits --file-list entries on commas, so exclude comma-containing
	// filenames instead of corrupting the entire run.
	safeFiles := make([]string, 0, len(relFiles))
	for _, f := range relFiles {
		if !strings.ContainsRune(f, ',') {
			safeFiles = append(safeFiles, f)
		}
	}
	if len(safeFiles) == 0 {
		return nil, fmt.Errorf("pmd file-list cannot represent filenames containing commas")
	}
	listPath, cleanupList, err := writeTempFileList("treedb-pmd-files-*.txt", safeFiles)
	if err != nil {
		return nil, err
	}
	defer cleanupList()

	args := []string{
		"check",
		"--format", "json",
		"--no-cache",
		"--no-progress",
		"--rulesets", rulesetPath,
		"--file-list", listPath,
	}
	if err := validatePMDArgs(args, rulesetPath); err != nil {
		return nil, err
	}

	stdoutStr, stderrStr, stdoutTrunc, _, runErr := execReadOnlyTool(
		ctx, pmdBin, args, env, worktreeRoot, defaultWave4MaxOutBytes, maxGoStaticStderrBytes,
	)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stdoutTrunc {
		return nil, fmt.Errorf("pmd json output exceeded %d byte limit", defaultWave4MaxOutBytes)
	}
	rawOut := strings.TrimSpace(stdoutStr)
	if rawOut == "" {
		if runErr != nil {
			if msg := strings.TrimSpace(stderrStr); msg != "" {
				return nil, fmt.Errorf("%w: %s", runErr, msg)
			}
			return nil, runErr
		}
		return nil, nil
	}
	// PMD exits 0 (clean) or 4 (violations found). Reject 1, 2, 5, signals, and non-ExitError.
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 4 {
			if msg := strings.TrimSpace(stderrStr); msg != "" {
				return nil, fmt.Errorf("%w: %s", runErr, msg)
			}
			return nil, runErr
		}
	}
	diags, parseErr := parsePMDJSONOutput([]byte(rawOut), worktreeRoot, allowed)
	if parseErr != nil {
		return nil, parseErr
	}
	return diags, nil
}

func parsePMDJSONOutput(data []byte, worktreeRoot string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
	for _, errKey := range []string{"processingErrors", "configurationErrors"} {
		if raw, dt, _, gErr := jsonparser.Get(data, errKey); gErr == nil && dt == jsonparser.Array {
			count := 0
			_ = jsoncodec.DecodeArray(raw, func(_ []byte, _ jsonparser.ValueType) error {
				count++
				return nil
			})
			if count > 0 {
				return nil, fmt.Errorf("pmd reported %d %s", count, errKey)
			}
		}
	}
	filesArr, dt, _, err := jsonparser.Get(data, "files")
	if err != nil {
		return nil, fmt.Errorf("missing files array in pmd json: %w", err)
	}
	if dt != jsonparser.Array {
		return nil, fmt.Errorf("expected pmd files array, got %s", dt)
	}
	var diags []StaticDiagnostic
	var scratch []byte
	err = jsoncodec.DecodeArray(filesArr, func(fileItem []byte, fdt jsonparser.ValueType) error {
		if fdt != jsonparser.Object {
			return nil
		}
		var filename string
		var violationsRaw []byte
		if dErr := jsoncodec.DecodeObject(fileItem, func(k, v []byte, vdt jsonparser.ValueType) error {
			switch string(k) {
			case "filename":
				var sErr error
				filename, sErr = jsoncodec.String(v, vdt, &scratch)
				return sErr
			case "violations":
				if vdt == jsonparser.Array {
					violationsRaw = v
				}
			}
			return nil
		}); dErr != nil {
			return dErr
		}
		relPath := relWorktreePath(filename, worktreeRoot)
		if relPath == "" {
			return nil
		}
		if len(allowed) > 0 {
			if _, ok := allowed[relPath]; !ok {
				return nil
			}
		}
		if len(violationsRaw) == 0 {
			return nil
		}
		return jsoncodec.DecodeArray(violationsRaw, func(vItem []byte, vdt jsonparser.ValueType) error {
			if vdt != jsonparser.Object {
				return nil
			}
			var beginLine, endLine, priority int
			var rule, ruleset, desc string
			if dErr := jsoncodec.DecodeObject(vItem, func(k, v []byte, kdt jsonparser.ValueType) error {
				var fErr error
				switch string(k) {
				case "beginline":
					n, iErr := jsoncodec.Int64(v, kdt)
					if iErr == nil {
						beginLine = int(n)
					}
				case "endline":
					n, iErr := jsoncodec.Int64(v, kdt)
					if iErr == nil {
						endLine = int(n)
					}
				case "priority":
					n, iErr := jsoncodec.Int64(v, kdt)
					if iErr == nil {
						priority = int(n)
					}
				case "rule":
					rule, fErr = jsoncodec.String(v, kdt, &scratch)
				case "ruleset":
					ruleset, fErr = jsoncodec.String(v, kdt, &scratch)
				case "description":
					desc, fErr = jsoncodec.String(v, kdt, &scratch)
				}
				return fErr
			}); dErr != nil {
				return dErr
			}
			desc = strings.TrimSpace(desc)
			rule = strings.TrimSpace(rule)
			if desc == "" {
				return nil
			}
			if beginLine <= 0 {
				beginLine = 1
			}
			if endLine < beginLine {
				endLine = beginLine
			}
			sev, cat := classifyPMDViolation(priority, ruleset)
			ruleID := "pmd"
			title := "pmd"
			if rule != "" {
				ruleID = "pmd/" + rule
				title = fmt.Sprintf("pmd (%s)", rule)
			}
			diags = append(diags, StaticDiagnostic{
				Analyzer: javaStaticAnalyzerName,
				Path:     relPath,
				Line:     beginLine,
				EndLine:  endLine,
				Severity: sev,
				Category: cat,
				Rule:     ruleID,
				Title:    title,
				Message:  desc,
			})
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return diags, nil
}

func classifyPMDViolation(priority int, ruleset string) (severity, category string) {
	lowSet := strings.ToLower(strings.TrimSpace(ruleset))
	switch {
	case strings.Contains(lowSet, "security"):
		category = "security"
	case strings.Contains(lowSet, "error") || strings.Contains(lowSet, "thread"):
		category = "bug"
	default:
		category = "correctness"
	}
	switch {
	case priority > 0 && priority <= 2:
		severity = "high"
	case priority == 3:
		severity = "medium"
	default:
		severity = "low"
	}
	if category == "security" {
		severity = "high"
	}
	return severity, category
}
