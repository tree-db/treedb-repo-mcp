package autoreview

import (
	"context"
	"encoding/xml"
	"fmt"
	"strings"
	"time"
)

const ccppStaticAnalyzerName = "ccpp-static"

var ccppToolAllowedEnvKeys = []string{
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"LANG",
	"LC_ALL",
}

// CCppStaticAnalyzer implements an opt-in, explicitly sandboxed StaticAnalyzer
// for C and C++ repositories using `cppcheck --xml --xml-version=2`.
//
// Security note: because a PR can commit `#include "/etc/passwd"` or symlinked
// headers that cppcheck will open and quote in diagnostics, CCppStaticAnalyzer
// is NOT auto-registered by NewManager on untrusted PRs. Register it
// explicitly via ManagerConfig.StaticAnalyzers only inside an OS/mount sandbox.
// It NEVER invokes `make`, `cmake`, `gcc`, `clang`, `--project`, or `--addon`.
type CCppStaticAnalyzer struct {
	Timeout     time.Duration
	CppcheckBin string
	Sandbox     StaticSandboxConfig
	Env         []string
	Logf        func(string, ...any)
}

func (a *CCppStaticAnalyzer) Name() string {
	return ccppStaticAnalyzerName
}

func (a *CCppStaticAnalyzer) Languages() []string {
	return []string{"c", "cpp"}
}

func (a *CCppStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	var timeout time.Duration
	var binOverride string
	var env []string
	var sandbox StaticSandboxConfig
	if a != nil {
		timeout = a.Timeout
		binOverride = a.CppcheckBin
		env = a.Env
		sandbox = a.Sandbox
	}
	norm := normalizeLanguage(req.Language)
	if norm != "c" && norm != "cpp" {
		norm = "cpp"
	}
	// Give each changed path one owner across C and C++ dispatches so mixed
	// C/C++ reviews never run cppcheck twice on `.c`/`.h` files.
	exts := []string{".cc", ".cpp", ".cxx", ".hpp", ".hh", ".hxx"}
	if norm == "c" {
		exts = []string{".c", ".h"}
	}
	return runWave4StaticAnalyzer(ctx, req, wave4AnalyzerSpec{
		Name:           ccppStaticAnalyzerName,
		DefaultLang:    norm,
		DefaultBin:     "cppcheck",
		BinOverride:    binOverride,
		Timeout:        timeout,
		Extensions:     exts,
		AllowedEnvKeys: ccppToolAllowedEnvKeys,
		BaseEnv:        env,
		BuildRunner: func(procEnv []string) (wave4RunFunc, func(), error) {
			run := func(rctx context.Context, binPath, worktreeDir string, relFiles []string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
				return runCppcheckXML(rctx, sandbox, binPath, procEnv, worktreeDir, relFiles, allowed)
			}
			return run, nil, nil
		},
	})
}

func validateCppcheckArgs(args []string) error {
	return validateNoDisallowedFlags(
		"cppcheck", args,
		"--addon", "--project", "--library", "--rule-file", "--rule",
		"--cppcheck-build-dir", "--executor", "--output-file", "--inline-suppr",
	)
}

func runCppcheckXML(
	ctx context.Context,
	sandbox StaticSandboxConfig,
	cppcheckBin string,
	env []string,
	worktreeRoot string,
	relFiles []string,
	allowed map[string]struct{},
) ([]StaticDiagnostic, error) {
	listPath, cleanupList, err := writeTempFileList("treedb-cppcheck-files-*.txt", relFiles)
	if err != nil {
		return nil, err
	}
	defer cleanupList()

	args := []string{
		"--xml",
		"--xml-version=2",
		"--enable=warning,performance,portability,style",
		"--suppress=missingIncludeSystem",
		"--suppress=missingInclude",
		"-j", "1",
		"--relative-paths=" + worktreeRoot,
		"--file-list=" + listPath,
	}
	if err := validateCppcheckArgs(args); err != nil {
		return nil, err
	}

	// cppcheck writes XML diagnostics to stderr by default and exits 0 even with
	// findings (without --error-exitcode). Fail closed on any non-zero exit.
	stdoutStr, stderrStr, _, stderrTrunc, runErr := execReadOnlyToolWithSandbox(
		ctx, sandbox, cppcheckBin, args, env, worktreeRoot, []string{listPath}, nil, maxGoStaticStderrBytes, defaultWave4MaxOutBytes,
	)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stderrTrunc {
		return nil, fmt.Errorf("cppcheck xml output exceeded %d byte limit", defaultWave4MaxOutBytes)
	}
	rawXML := strings.TrimSpace(stderrStr)
	if runErr != nil {
		detail := rawXML
		if detail == "" {
			detail = strings.TrimSpace(stdoutStr)
		}
		if detail != "" {
			return nil, fmt.Errorf("%w: %s", runErr, detail)
		}
		return nil, runErr
	}
	xmlStart := strings.Index(rawXML, "<?xml")
	if xmlStart < 0 {
		xmlStart = strings.Index(rawXML, "<results")
	}
	if xmlStart < 0 {
		return nil, nil
	}
	return parseCppcheckXML([]byte(rawXML[xmlStart:]), worktreeRoot, allowed)
}

type cppcheckResultsXML struct {
	Errors []cppcheckErrorXML `xml:"errors>error"`
}

type cppcheckErrorXML struct {
	ID        string                `xml:"id,attr"`
	Severity  string                `xml:"severity,attr"`
	Msg       string                `xml:"msg,attr"`
	Verbose   string                `xml:"verbose,attr"`
	CWE       string                `xml:"cwe,attr"`
	Locations []cppcheckLocationXML `xml:"location"`
}

type cppcheckLocationXML struct {
	File string `xml:"file,attr"`
	Line int    `xml:"line,attr"`
}

func parseCppcheckXML(data []byte, worktreeRoot string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
	var parsed cppcheckResultsXML
	if err := xml.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("parse cppcheck xml: %w", err)
	}
	var diags []StaticDiagnostic
	for _, e := range parsed.Errors {
		rawSev := strings.ToLower(strings.TrimSpace(e.Severity))
		if rawSev == "information" {
			continue
		}
		msg := strings.TrimSpace(e.Msg)
		if msg == "" {
			msg = strings.TrimSpace(e.Verbose)
		}
		if msg == "" || len(e.Locations) == 0 {
			continue
		}
		// Only inspect the primary location so out-of-scope header errors do not
		// leak into an allowed `#include` line.
		primary := e.Locations[0]
		locFile := relWorktreePath(primary.File, worktreeRoot)
		if locFile == "" {
			continue
		}
		if len(allowed) > 0 {
			if _, ok := allowed[locFile]; !ok {
				continue
			}
		}
		locLine := primary.Line
		if locLine <= 0 {
			locLine = 1
		}
		id := strings.TrimSpace(e.ID)
		sev, cat := classifyCppcheckError(id, rawSev, e.CWE)
		rule := "cppcheck"
		title := "cppcheck"
		if id != "" {
			rule = "cppcheck/" + id
			title = fmt.Sprintf("cppcheck (%s)", id)
		}
		diags = append(diags, StaticDiagnostic{
			Analyzer: ccppStaticAnalyzerName,
			Path:     locFile,
			Line:     locLine,
			EndLine:  locLine,
			Severity: sev,
			Category: cat,
			Rule:     rule,
			Title:    title,
			Message:  msg,
		})
	}
	return diags, nil
}

func classifyCppcheckError(id, rawSev, cwe string) (severity, category string) {
	lowID := strings.ToLower(strings.TrimSpace(id))
	if strings.TrimSpace(cwe) != "" && (strings.Contains(lowID, "buffer") ||
		strings.Contains(lowID, "overflow") ||
		strings.Contains(lowID, "outofbounds") ||
		strings.Contains(lowID, "index") ||
		strings.Contains(lowID, "useafter") ||
		strings.Contains(lowID, "deallocuse") ||
		strings.Contains(lowID, "dangling") ||
		strings.Contains(lowID, "doublefree") ||
		strings.Contains(lowID, "memleak") ||
		strings.Contains(lowID, "null") ||
		strings.Contains(lowID, "format") ||
		strings.Contains(lowID, "stringliteralwrite") ||
		strings.Contains(lowID, "uninit")) {
		return "high", "security"
	}
	switch rawSev {
	case "error":
		return "high", "bug"
	case "warning", "portability":
		return "medium", "bug"
	case "performance":
		return "medium", "correctness"
	default:
		return "low", "correctness"
	}
}
