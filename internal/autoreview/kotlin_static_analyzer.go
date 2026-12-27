package autoreview

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

const kotlinStaticAnalyzerName = "kotlin-static"

var kotlinToolAllowedEnvKeys = []string{
	"JAVA_HOME",
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"LANG",
	"LC_ALL",
}

// KotlinStaticAnalyzer implements a strictly read-only StaticAnalyzer for Kotlin
// repositories using `detekt --config <trusted> --build-upon-default-config
// --report xml:<tmp>`.
//
// Hard guard: KotlinStaticAnalyzer NEVER loads repo detekt.yml, custom plugin
// JARs (--plugins), baselines, or auto-correct flags, and NEVER invokes Gradle.
type KotlinStaticAnalyzer struct {
	Timeout   time.Duration
	DetektBin string
	Env       []string
	Logf      func(string, ...any)
}

func (a *KotlinStaticAnalyzer) Name() string {
	return kotlinStaticAnalyzerName
}

func (a *KotlinStaticAnalyzer) Languages() []string {
	return []string{"kotlin"}
}

func (a *KotlinStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	var timeout time.Duration
	var binOverride string
	var env []string
	if a != nil {
		timeout = a.Timeout
		binOverride = a.DetektBin
		env = a.Env
	}
	return runWave4StaticAnalyzer(ctx, req, wave4AnalyzerSpec{
		Name:           kotlinStaticAnalyzerName,
		DefaultLang:    "kotlin",
		DefaultBin:     "detekt",
		BinOverride:    binOverride,
		Timeout:        timeout,
		Extensions:     []string{".kt", ".kts"},
		AllowedEnvKeys: kotlinToolAllowedEnvKeys,
		BaseEnv:        env,
		BuildRunner: func(procEnv []string) (wave4RunFunc, func(), error) {
			cfgPath, cleanupCfg, err := writeTempFileWithContent("treedb-detekt-cfg-*.yml", "{}\n")
			if err != nil {
				return nil, nil, err
			}
			run := func(rctx context.Context, binPath, worktreeDir string, relFiles []string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
				for _, f := range relFiles {
					if strings.ContainsAny(f, ",;:") {
						return nil, fmt.Errorf("detekt --input refuses path containing delimiter: %q", f)
					}
				}
				return runDetektXML(rctx, binPath, cfgPath, procEnv, worktreeDir, relFiles, allowed)
			}
			return run, cleanupCfg, nil
		},
	})
}

func validateDetektArgs(args []string, trustedCfgPath string) error {
	if err := validateNoDisallowedFlags(
		"detekt", args,
		"--plugins", "-p", "--auto-correct", "-ac",
		"--create-baseline", "--baseline", "-b", "--config-resource",
		"--generate-config", "-gc",
	); err != nil {
		return err
	}
	return validateTrustedConfigFlag("detekt", args, trustedCfgPath, "--config", "-c")
}

func validateTrustedConfigFlag(tool string, args []string, trustedCfgPath string, flags ...string) error {
	if trustedCfgPath == "" {
		return fmt.Errorf("autoreview: missing trusted %s config path", tool)
	}
	seenTrusted := false
	for i := 0; i < len(args); i++ {
		arg := strings.TrimSpace(args[i])
		if arg == "--" {
			break
		}
		low := strings.ToLower(arg)
		for _, fl := range flags {
			lowFl := strings.ToLower(fl)
			if low == lowFl {
				if i+1 >= len(args) || args[i+1] != trustedCfgPath {
					return fmt.Errorf("autoreview: disallowed untrusted %s config flag %q", tool, arg)
				}
				seenTrusted = true
				i++
				break
			}
			if strings.HasPrefix(low, lowFl+"=") {
				val := strings.TrimSpace(arg[len(fl)+1:])
				if val != trustedCfgPath {
					return fmt.Errorf("autoreview: disallowed untrusted %s config flag %q", tool, arg)
				}
				seenTrusted = true
				break
			}
			// Reject attached single-dash short flags such as `-cevil.yml`.
			if len(fl) == 2 && fl[0] == '-' && strings.HasPrefix(arg, fl) && len(arg) > 2 {
				val := strings.TrimSpace(arg[2:])
				if val != trustedCfgPath {
					return fmt.Errorf("autoreview: disallowed untrusted %s config flag %q", tool, arg)
				}
				seenTrusted = true
				break
			}
		}
	}
	if !seenTrusted {
		return fmt.Errorf("autoreview: missing required trusted %s config flag", tool)
	}
	return nil
}

func runDetektXML(
	ctx context.Context,
	detektBin, cfgPath string,
	env []string,
	worktreeRoot string,
	relFiles []string,
	allowed map[string]struct{},
) ([]StaticDiagnostic, error) {
	reportFile, err := os.CreateTemp("", "treedb-detekt-report-*.xml")
	if err != nil {
		return nil, err
	}
	reportPath := reportFile.Name()
	_ = reportFile.Close()
	defer os.Remove(reportPath)

	args := []string{
		"--config", cfgPath,
		"--build-upon-default-config",
		"--input", strings.Join(relFiles, ","),
		"--report", "xml:" + reportPath,
	}
	if err := validateDetektArgs(args, cfgPath); err != nil {
		return nil, err
	}

	_, stderrStr, stdoutTrunc, stderrTrunc, runErr := execReadOnlyTool(
		ctx, detektBin, args, env, worktreeRoot, defaultWave4MaxOutBytes, maxGoStaticStderrBytes,
	)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stdoutTrunc || stderrTrunc {
		return nil, fmt.Errorf("detekt output exceeded limit")
	}
	// detekt exits 0 (clean) or 2 (max issues reached). Any other exit code fails closed.
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 2 {
			if msg := strings.TrimSpace(stderrStr); msg != "" {
				return nil, fmt.Errorf("%w: %s", runErr, msg)
			}
			return nil, runErr
		}
	}
	data, rErr := readFileCapped(reportPath, defaultWave4MaxOutBytes)
	if rErr != nil {
		return nil, fmt.Errorf("read detekt xml report: %w", rErr)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		if runErr != nil {
			return nil, fmt.Errorf("detekt exited with status indicating findings but wrote empty xml report: %w", runErr)
		}
		return nil, nil
	}
	return parseCheckstyleXML(kotlinStaticAnalyzerName, "detekt", data, worktreeRoot, allowed)
}

type checkstyleReportXML struct {
	XMLName xml.Name            `xml:"checkstyle"`
	Files   []checkstyleFileXML `xml:"file"`
}

type checkstyleFileXML struct {
	Name   string               `xml:"name,attr"`
	Errors []checkstyleErrorXML `xml:"error"`
}

type checkstyleErrorXML struct {
	Line     int    `xml:"line,attr"`
	Severity string `xml:"severity,attr"`
	Message  string `xml:"message,attr"`
	Source   string `xml:"source,attr"`
}

func parseCheckstyleXML(
	analyzerName, rulePrefix string,
	data []byte,
	worktreeRoot string,
	allowed map[string]struct{},
) ([]StaticDiagnostic, error) {
	var parsed checkstyleReportXML
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("parse %s checkstyle xml: %w", rulePrefix, err)
	}
	var diags []StaticDiagnostic
	for _, f := range parsed.Files {
		relPath := relWorktreePath(f.Name, worktreeRoot)
		if relPath == "" {
			continue
		}
		if len(allowed) > 0 {
			if _, ok := allowed[relPath]; !ok {
				continue
			}
		}
		for _, e := range f.Errors {
			if strings.EqualFold(strings.TrimSpace(e.Severity), "ignore") {
				continue
			}
			msg := strings.TrimSpace(e.Message)
			if msg == "" {
				continue
			}
			ln := e.Line
			if ln <= 0 {
				ln = 1
			}
			src := strings.TrimSpace(e.Source)
			rule := rulePrefix
			title := rulePrefix
			if src != "" {
				short := src
				if idx := strings.LastIndexByte(src, '.'); idx >= 0 && idx+1 < len(src) {
					short = src[idx+1:]
				}
				rule = rulePrefix + "/" + short
				title = fmt.Sprintf("%s (%s)", rulePrefix, short)
			}
			sev, cat := classifyCheckstyleError(e.Severity, src)
			diags = append(diags, StaticDiagnostic{
				Analyzer: analyzerName,
				Path:     relPath,
				Line:     ln,
				EndLine:  ln,
				Severity: sev,
				Category: cat,
				Rule:     rule,
				Title:    title,
				Message:  msg,
			})
		}
	}
	return diags, nil
}

func classifyCheckstyleError(rawSev, source string) (severity, category string) {
	lowSev := strings.ToLower(strings.TrimSpace(rawSev))
	lowSrc := strings.ToLower(strings.TrimSpace(source))
	if strings.Contains(lowSrc, "security") || strings.Contains(lowSrc, "crypto") ||
		strings.Contains(lowSrc, "secret") || strings.Contains(lowSrc, "injection") ||
		strings.Contains(lowSrc, "ssrf") || strings.Contains(lowSrc, "xss") {
		return "high", "security"
	}
	switch lowSev {
	case "error":
		return "high", "bug"
	case "warning":
		return "medium", "correctness"
	default:
		return "low", "correctness"
	}
}
