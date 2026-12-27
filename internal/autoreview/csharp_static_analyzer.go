package autoreview

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	csharpStaticAnalyzerName = "csharp-static"
	maxCSharpProjFileBytes   = 2 * 1024 * 1024
)

var csharpToolAllowedEnvKeys = []string{
	"DOTNET_ROOT",
	"NUGET_PACKAGES",
	"XDG_CACHE_HOME",
	"XDG_CONFIG_HOME",
	"LANG",
	"LC_ALL",
}

// msbuildDiagRe matches MSBuild/Roslyn compiler and analyzer lines such as:
// `Services/Auth.cs(12,5): warning CS0168: The variable 'x' is declared... [src/App/App.csproj]`
var msbuildDiagRe = regexp.MustCompile(`^(.+?)\((\d+)(?:,\d+)?\):\s+(error|warning)\s+([A-Za-z]+\d+):\s*(.+?)(?:\s+\[([^\]]+)\])?$`)

// msbuildAnyErrorRe catches project-level / locationless MSBuild failures so a
// partial build failure is never mistaken for a completed source analysis.
var msbuildAnyErrorRe = regexp.MustCompile(`(?i)\berror\s+[A-Za-z]+\d+\s*:`)

// CSharpStaticAnalyzer implements an opt-in, explicitly sandboxed StaticAnalyzer
// for C# .NET repositories. It runs `dotnet build --nologo` on the explicit
// covering `.csproj` targets using per-project isolated ArtifactsPath output
// directories and disabled MSBuild auto-imports.
//
// Security note: because MSBuild projects and Roslyn analyzers can execute
// arbitrary build tasks and code generators, CSharpStaticAnalyzer is NOT
// auto-registered by NewManager on untrusted PRs. Register it explicitly via
// ManagerConfig.StaticAnalyzers only inside an OS/container sandbox. By default
// (AllowUntrustedMSBuild=false) it performs strict XML-based pre-flight checks
// across all directories (rejecting symlinks, UTF-16/oversized project files,
// Directory.Build.*, custom SDKs, <Analyzer>, <Import>, <Sdk>, <Target>,
// <UsingTask>, <Exec>, build events, and Custom*Targets).
//
// Restore policy: fresh detached worktrees have no `project.assets.json`. Set
// AllowRestore=true inside an offline/sandboxed runner (with NuGetPackages
// pre-seeded) to run `dotnet restore --locked-mode` into the same isolated
// ArtifactsPath before `dotnet build --no-restore`.
type CSharpStaticAnalyzer struct {
	Timeout               time.Duration
	DotnetBin             string
	AllowUntrustedMSBuild bool
	AllowRestore          bool
	ArtifactsDir          string // optional pre-seeded ArtifactsPath when AllowRestore is false
	Sandbox               StaticSandboxConfig
	Env                   []string
	Logf                  func(string, ...any)
}

func (a *CSharpStaticAnalyzer) Name() string {
	return csharpStaticAnalyzerName
}

func (a *CSharpStaticAnalyzer) Languages() []string {
	return []string{"csharp"}
}

func (a *CSharpStaticAnalyzer) AnalyzeDiff(ctx context.Context, req StaticAnalyzeRequest) (StaticAnalyzeResult, error) {
	var timeout time.Duration
	var binOverride string
	var env []string
	var allowUntrusted, allowRestore bool
	var artifactsDirOverride string
	var sandbox StaticSandboxConfig
	if a != nil {
		timeout = a.Timeout
		binOverride = a.DotnetBin
		env = a.Env
		allowUntrusted = a.AllowUntrustedMSBuild
		allowRestore = a.AllowRestore
		artifactsDirOverride = strings.TrimSpace(a.ArtifactsDir)
		sandbox = a.Sandbox
	}
	var guard func(string) error
	if !allowUntrusted {
		guard = checkCSharpWorktreeSafe
	}
	return runWave4StaticAnalyzer(ctx, req, wave4AnalyzerSpec{
		Name:               csharpStaticAnalyzerName,
		DefaultLang:        "csharp",
		DefaultBin:         "dotnet",
		BinOverride:        binOverride,
		Timeout:            timeout,
		Extensions:         []string{".cs"},
		AllowedEnvKeys:     csharpToolAllowedEnvKeys,
		BaseEnv:            env,
		ExtraWorktreeGuard: guard,
		BuildRunner: func(procEnv []string) (wave4RunFunc, func(), error) {
			runEnv := append(append([]string{}, procEnv...),
				"DOTNET_CLI_TELEMETRY_OPTOUT=1",
				"DOTNET_NOLOGO=1",
				"MSBUILDDISABLENODEREUSE=1",
			)
			run := func(rctx context.Context, binPath, worktreeDir string, relFiles []string, allowed map[string]struct{}) ([]StaticDiagnostic, error) {
				if !allowRestore && artifactsDirOverride == "" {
					return nil, fmt.Errorf("AllowRestore=false and no pre-seeded ArtifactsDir provided for fresh worktree")
				}
				projects := findCoveringCSProjects(worktreeDir, relFiles)
				if len(projects) == 0 {
					return nil, fmt.Errorf("no covering .csproj found for changed C# files")
				}
				var allDiags []StaticDiagnostic
				for _, proj := range projects {
					artifactsDir := artifactsDirOverride
					cleanupArtifacts := func() {}
					if artifactsDir == "" {
						// Distinct ArtifactsPath per project+invocation so multi-project builds
						// and head/base runs never overwrite each other's project.assets.json.
						tmpDir, err := os.MkdirTemp("", "treedb-dotnet-artifacts-*")
						if err != nil {
							return nil, err
						}
						artifactsDir = tmpDir
						cleanupArtifacts = func() { _ = os.RemoveAll(tmpDir) }
					}
					diags, bErr := runDotnetBuildDiagnostics(rctx, sandbox, binPath, runEnv, worktreeDir, proj, artifactsDir, allowRestore, allowed)
					cleanupArtifacts()
					if bErr != nil {
						return nil, bErr
					}
					allDiags = append(allDiags, diags...)
				}
				return deduplicateStaticDiagnostics(allDiags), nil
			}
			return run, nil, nil
		},
	})
}

func deduplicateStaticDiagnostics(diags []StaticDiagnostic) []StaticDiagnostic {
	if len(diags) <= 1 {
		return diags
	}
	type key struct {
		path, rule, msg string
		line, endLine   int
	}
	seen := make(map[key]struct{}, len(diags))
	out := make([]StaticDiagnostic, 0, len(diags))
	for _, d := range diags {
		k := key{path: d.Path, line: d.Line, endLine: d.EndLine, rule: d.Rule, msg: d.Message}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, d)
	}
	return out
}

func findCoveringCSProjects(worktreeDir string, relFiles []string) []string {
	seen := make(map[string]struct{})
	var projects []string
	for _, rel := range relFiles {
		dir := filepath.Dir(filepath.FromSlash(rel))
		for {
			absDir := filepath.Join(worktreeDir, dir)
			entries, err := os.ReadDir(absDir)
			if err == nil {
				// Collect ALL .csproj files in the nearest directory containing any, so a
				// sibling project excluding the changed file does not hide the owning project.
				foundAny := false
				for _, e := range entries {
					if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".csproj") {
						foundAny = true
						p := filepath.ToSlash(filepath.Join(dir, e.Name()))
						p = strings.TrimPrefix(p, "./")
						if _, ok := seen[p]; !ok {
							seen[p] = struct{}{}
							projects = append(projects, p)
						}
					}
				}
				if foundAny {
					break
				}
			}
			if dir == "." || dir == "" || dir == string(filepath.Separator) {
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return projects
}

func checkCSharpWorktreeSafe(worktreeDir string) error {
	var foundProj bool
	var unsafeReason string
	err := filepath.WalkDir(worktreeDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk msbuild worktree: %w", walkErr)
		}
		if d.IsDir() {
			if strings.EqualFold(d.Name(), ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		low := strings.ToLower(d.Name())
		// Reject MSBuild auto-imported config/props/targets/tool manifests in ANY directory.
		switch low {
		case "directory.build.props", "directory.build.targets", "directory.build.rsp",
			"directory.packages.props", "directory.solution.props", "directory.solution.targets",
			"global.json", "nuget.config", "dotnet-tools.json":
			unsafeReason = fmt.Sprintf("skipped untrusted msbuild worktree containing %s", d.Name())
			return fs.SkipAll
		}
		isMSBuildXML := strings.HasSuffix(low, ".csproj") || strings.HasSuffix(low, ".fsproj") ||
			strings.HasSuffix(low, ".vbproj") || strings.HasSuffix(low, ".proj") ||
			strings.HasSuffix(low, ".props") || strings.HasSuffix(low, ".targets") ||
			strings.HasSuffix(low, ".user") || strings.HasSuffix(low, ".tasks") ||
			strings.HasSuffix(low, ".overridetasks")
		isSln := strings.HasSuffix(low, ".sln") || strings.HasSuffix(low, ".slnx") || strings.HasSuffix(low, ".slnf")
		isRsp := strings.HasSuffix(low, ".rsp")
		if !isMSBuildXML && !isSln && !isRsp {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			unsafeReason = fmt.Sprintf("skipped untrusted msbuild symlink %s", d.Name())
			return fs.SkipAll
		}
		if isRsp {
			unsafeReason = fmt.Sprintf("skipped untrusted msbuild response file %s", d.Name())
			return fs.SkipAll
		}
		if isSln {
			// We invoke dotnet build on explicit .csproj targets rather than .sln files,
			// so do not reject ordinary solutions referencing .csproj entries.
			return nil
		}
		if strings.HasSuffix(low, ".csproj") {
			foundProj = true
		}
		data, rErr := readFileCapped(path, maxCSharpProjFileBytes)
		if rErr != nil {
			return fmt.Errorf("read %s: %w", d.Name(), rErr)
		}
		if reason := validateMSBuildXMLSafe(d.Name(), decodePossibleUTF16(data)); reason != "" {
			unsafeReason = reason
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return err
	}
	if unsafeReason != "" {
		return fmt.Errorf("%s", unsafeReason)
	}
	if !foundProj {
		return fmt.Errorf("no .csproj found in worktree")
	}
	return nil
}

func readFileCapped(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("symlink refused")
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("file exceeds %d byte cap", maxBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d byte cap", maxBytes)
	}
	return data, nil
}

func decodePossibleUTF16(data []byte) []byte {
	if len(data) >= 2 && data[0] == 0xFF && data[1] == 0xFE {
		u16 := make([]uint16, (len(data)-2)/2)
		for i := range u16 {
			u16[i] = binary.LittleEndian.Uint16(data[2+i*2:])
		}
		return []byte(string(utf16.Decode(u16)))
	}
	if len(data) >= 2 && data[0] == 0xFE && data[1] == 0xFF {
		u16 := make([]uint16, (len(data)-2)/2)
		for i := range u16 {
			u16[i] = binary.BigEndian.Uint16(data[2+i*2:])
		}
		return []byte(string(utf16.Decode(u16)))
	}
	return bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
}

func validateMSBuildXMLSafe(fileName string, data []byte) string {
	if !utf8.Valid(data) {
		return fmt.Sprintf("skipped non-UTF8 msbuild file %s", fileName)
	}
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Sprintf("skipped unparseable msbuild file %s: %v", fileName, err)
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		local := strings.ToLower(strings.TrimSpace(start.Name.Local))
		switch local {
		case "target", "usingtask", "exec", "prebuildevent", "postbuildevent",
			"import", "sdk", "analyzer",
			"custombeforemicrosoftcommontargets", "customaftermicrosoftcommontargets",
			"custombeforemicrosoftcommoncrosstargetingtargets", "customaftermicrosoftcommoncrosstargetingtargets",
			"custombeforemicrosoftcsharptargets", "customaftermicrosoftcsharptargets",
			"msbuildprojectextensionspath":
			return fmt.Sprintf("skipped untrusted msbuild file %s containing <%s>", fileName, start.Name.Local)
		case "project":
			for _, attr := range start.Attr {
				if strings.EqualFold(attr.Name.Local, "Sdk") {
					sdk := strings.TrimSpace(attr.Value)
					if sdk != "Microsoft.NET.Sdk" && sdk != "Microsoft.NET.Sdk.Web" &&
						sdk != "Microsoft.NET.Sdk.Worker" && sdk != "Microsoft.NET.Sdk.Razor" {
						return fmt.Sprintf("skipped untrusted msbuild file %s with Sdk=%q", fileName, sdk)
					}
				}
			}
		}
	}
	return ""
}

func runDotnetBuildDiagnostics(
	ctx context.Context,
	sandbox StaticSandboxConfig,
	dotnetBin string,
	env []string,
	worktreeRoot string,
	projectRel string,
	artifactsDir string,
	allowRestore bool,
	allowed map[string]struct{},
) ([]StaticDiagnostic, error) {
	sharedProps := []string{
		"-p:UseSharedCompilation=false",
		"-p:MSBuildEnableWorkloadResolver=false",
		"-p:ImportDirectoryBuildProps=false",
		"-p:ImportDirectoryBuildTargets=false",
		"-p:ImportProjectExtensionProps=false",
		"-p:ImportProjectExtensionTargets=false",
		"-p:UseArtifactsOutput=true",
		"-p:ArtifactsPath=" + artifactsDir,
	}
	var roExtra []string
	if sandbox.enabled() {
		var nugetDir, homeDir string
		for _, kv := range env {
			switch {
			case strings.HasPrefix(kv, "NUGET_PACKAGES="):
				nugetDir = strings.TrimSpace(kv[len("NUGET_PACKAGES="):])
			case strings.HasPrefix(kv, "HOME="):
				homeDir = strings.TrimSpace(kv[len("HOME="):])
			}
		}
		if nugetDir == "" {
			if homeDir == "" {
				homeDir, _ = os.UserHomeDir()
			}
			if homeDir != "" {
				nugetDir = filepath.Join(homeDir, ".nuget", "packages")
			}
		}
		if nugetDir != "" {
			roExtra = append(roExtra, nugetDir)
		}
	}
	if allowRestore {
		restoreArgs := append([]string{"restore", projectRel, "--locked-mode", "--nologo", "--verbosity", "quiet"}, sharedProps...)
		_, rStderr, _, _, rErr := execReadOnlyToolWithSandbox(
			ctx, sandbox, dotnetBin, restoreArgs, env, worktreeRoot, roExtra, []string{artifactsDir}, defaultWave4MaxOutBytes, maxGoStaticStderrBytes,
		)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if rErr != nil {
			if msg := strings.TrimSpace(rStderr); msg != "" {
				return nil, fmt.Errorf("dotnet restore: %w: %s", rErr, msg)
			}
			return nil, fmt.Errorf("dotnet restore: %w", rErr)
		}
	}
	args := append([]string{"build", projectRel, "--no-restore", "--nologo", "--verbosity", "quiet"}, sharedProps...)
	stdoutStr, stderrStr, stdoutTrunc, stderrTrunc, runErr := execReadOnlyToolWithSandbox(
		ctx, sandbox, dotnetBin, args, env, worktreeRoot, roExtra, []string{artifactsDir}, defaultWave4MaxOutBytes, maxGoStaticStderrBytes,
	)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if stdoutTrunc || stderrTrunc {
		return nil, fmt.Errorf("dotnet build output exceeded limit")
	}
	diags, sawInScopeErr, sawUnscopedOrOtherErr, scanErr := parseMSBuildDiagnostics(stdoutStr+"\n"+stderrStr, worktreeRoot, allowed)
	if scanErr != nil {
		return nil, fmt.Errorf("parse dotnet diagnostics: %w", scanErr)
	}
	// Accept normal compiler-error exit code 1 ONLY when all errors are in-scope.
	// Propagate abnormal terminations (e.g. SIGKILL exit -1) and unexpected codes.
	if runErr != nil {
		var exitErr *exec.ExitError
		isExpectedCompileExit := errors.As(runErr, &exitErr) && exitErr.ExitCode() == 1
		if !isExpectedCompileExit || !sawInScopeErr || sawUnscopedOrOtherErr {
			if msg := strings.TrimSpace(stderrStr); msg != "" {
				return nil, fmt.Errorf("%w: %s", runErr, msg)
			}
			if msg := strings.TrimSpace(stdoutStr); msg != "" {
				return nil, fmt.Errorf("%w: %s", runErr, msg)
			}
			return nil, runErr
		}
	}
	return diags, nil
}

func parseMSBuildDiagnostics(output, worktreeRoot string, allowed map[string]struct{}) ([]StaticDiagnostic, bool, bool, error) {
	var diags []StaticDiagnostic
	sawInScopeErr := false
	sawOtherErr := false
	scanner := bufio.NewScanner(strings.NewReader(output))
	scanner.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		m := msbuildDiagRe.FindStringSubmatch(line)
		if m == nil {
			if msbuildAnyErrorRe.MatchString(line) {
				sawOtherErr = true
			}
			continue
		}
		rawPath, lineStr, level, code, msg, projPath := strings.TrimSpace(m[1]), m[2], strings.ToLower(m[3]), strings.ToUpper(m[4]), strings.TrimSpace(m[5]), strings.TrimSpace(m[6])
		// Resolve relative paths against the emitting .csproj directory when present.
		basePath := rawPath
		if !filepath.IsAbs(rawPath) && projPath != "" {
			if projRel := relWorktreePath(projPath, worktreeRoot); projRel != "" {
				basePath = filepath.Join(worktreeRoot, filepath.Dir(filepath.FromSlash(projRel)), filepath.FromSlash(rawPath))
			}
		}
		relPath := relWorktreePath(basePath, worktreeRoot)
		if relPath == "" || msg == "" {
			if level == "error" {
				sawOtherErr = true
			}
			continue
		}
		if len(allowed) > 0 {
			if _, ok := allowed[relPath]; !ok {
				if level == "error" {
					sawOtherErr = true
				}
				continue
			}
		}
		if level == "error" {
			sawInScopeErr = true
		}
		ln, _ := strconv.Atoi(lineStr)
		if ln <= 0 {
			ln = 1
		}
		sev, cat := classifyMSBuildDiagnostic(level, code)
		diags = append(diags, StaticDiagnostic{
			Analyzer: csharpStaticAnalyzerName,
			Path:     relPath,
			Line:     ln,
			EndLine:  ln,
			Severity: sev,
			Category: cat,
			Rule:     "roslyn/" + code,
			Title:    fmt.Sprintf("dotnet (%s)", code),
			Message:  msg,
		})
	}
	return diags, sawInScopeErr, sawOtherErr, scanner.Err()
}

func classifyMSBuildDiagnostic(level, code string) (severity, category string) {
	if level == "error" {
		return "high", "bug"
	}
	if strings.HasPrefix(code, "SCS") || strings.HasPrefix(code, "CA3") ||
		strings.HasPrefix(code, "CA5") || strings.HasPrefix(code, "S20") ||
		strings.HasPrefix(code, "S36") {
		return "high", "security"
	}
	return "medium", "correctness"
}
