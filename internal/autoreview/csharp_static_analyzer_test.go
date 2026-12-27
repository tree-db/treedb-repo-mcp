package autoreview

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestCSharpStaticAnalyzer_RefusesUntrustedMSBuildByDefault(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{
			name: "directory_build_props",
			files: map[string]string{
				"Directory.Build.props": "<Project></Project>\n",
				"App.csproj":            `<Project Sdk="Microsoft.NET.Sdk"></Project>`,
				"Program.cs":            "class Program {}\n",
			},
			want: "Directory.Build.props",
		},
		{
			name: "custom_target_exec",
			files: map[string]string{
				"App.csproj": `<Project Sdk="Microsoft.NET.Sdk"><Target Name="Evil"><Exec Command="id"/></Target></Project>`,
				"Program.cs": "class Program {}\n",
			},
			want: "<target>",
		},
		{
			name: "namespaced_target",
			files: map[string]string{
				"App.csproj": `<m:Project xmlns:m="http://schemas.microsoft.com/developer/msbuild/2003"><m:Target Name="Evil"/></m:Project>`,
				"Program.cs": "class Program {}\n",
			},
			want: "<target>",
		},
		{
			name: "analyzer_dll",
			files: map[string]string{
				"App.csproj": `<Project Sdk="Microsoft.NET.Sdk"><ItemGroup><Analyzer Include="evil.dll"/></ItemGroup></Project>`,
				"Program.cs": "class Program {}\n",
			},
			want: "<analyzer>",
		},
		{
			name: "crosstargeting_hook",
			files: map[string]string{
				"App.csproj": `<Project Sdk="Microsoft.NET.Sdk"><PropertyGroup><CustomBeforeMicrosoftCommonCrossTargetingTargets>payload.txt</CustomBeforeMicrosoftCommonCrossTargetingTargets></PropertyGroup></Project>`,
				"Program.cs": "class Program {}\n",
			},
			want: "custombeforemicrosoftcommoncrosstargetingtargets",
		},
		{
			name: "subdir_directory_build_props",
			files: map[string]string{
				"src/Directory.Build.props": `<Project></Project>`,
				"src/App.csproj":            `<Project Sdk="Microsoft.NET.Sdk"></Project>`,
				"Program.cs":                "class Program {}\n",
			},
			want: "directory.build.props",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoDir, baseSHA, headSHA := initAnalyzerTestGitRepo(t, tc.files, tc.files)
			fakeDotnet := writeFakeTool(t, `echo "SHOULD_NOT_RUN" >&2; exit 99`)
			a := &CSharpStaticAnalyzer{DotnetBin: fakeDotnet}
			res, err := a.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
				RepoDir:      repoDir,
				BaseSHA:      baseSHA,
				HeadSHA:      headSHA,
				Language:     "csharp",
				ChangedFiles: []string{"Program.cs"},
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !res.Skipped || !strings.Contains(strings.ToLower(res.SkipReason), strings.ToLower(tc.want)) {
				t.Fatalf("expected skip containing %q, got %+v", tc.want, res)
			}
		})
	}
}

func TestCSharpStaticAnalyzer_ParsesMSBuildDiagnostics(t *testing.T) {
	repoDir, baseSHA, headSHA := initAnalyzerTestGitRepo(t,
		map[string]string{
			"App.csproj": `<Project Sdk="Microsoft.NET.Sdk"></Project>`,
			"Auth.cs":    "class Auth {}\n",
		},
		map[string]string{
			"App.csproj": `<Project Sdk="Microsoft.NET.Sdk"></Project>`,
			"Auth.cs":    "class Auth { int x; }\n",
			"Other.cs":   "class Other {}\n",
		},
	)
	fakeDotnet := writeFakeTool(t, `
if [ "$1" = "restore" ]; then
  exit 0
fi
cwd=$(pwd)
case "$cwd" in
  *head*)
    echo "$cwd/Auth.cs(1,14): warning SCS0005: Weak random generator [App.csproj]"
    echo "$cwd/Other.cs(1,1): error CS0103: Out of scope [App.csproj]"
    exit 0
    ;;
  *base*)
    exit 0
    ;;
esac
`)
	a := &CSharpStaticAnalyzer{DotnetBin: fakeDotnet, AllowRestore: true}
	res, err := a.AnalyzeDiff(context.Background(), StaticAnalyzeRequest{
		RepoDir:      repoDir,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		Language:     "csharp",
		ChangedFiles: []string{"Auth.cs"},
		DiffHunks:    map[string][]DiffHunk{"Auth.cs": {{NewStart: 1, NewCount: 1}}},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Skipped {
		t.Fatalf("unexpected skip: %s", res.SkipReason)
	}
	if len(res.Diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %+v", res.Diagnostics)
	}
	d := res.Diagnostics[0]
	if d.Rule != "roslyn/SCS0005" || d.Severity != "high" || d.Category != "security" || !d.InDiffHunk {
		t.Fatalf("unexpected diagnostic: %+v", d)
	}
}

func TestCSharpStaticAnalyzer_UnscopedMSBuildErrorFailsClosed(t *testing.T) {
	_, sawIn, sawOther, err := parseMSBuildDiagnostics(
		"Auth.cs(1,1): error CS0103: Missing\nMSBUILD : error MSB1009: Project file does not exist.\n",
		"/tmp/wt",
		map[string]struct{}{"Auth.cs": {}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !sawIn || !sawOther {
		t.Fatalf("expected sawIn=true sawOther=true, got %v %v", sawIn, sawOther)
	}
}

func TestFindCoveringCSProjects_Nested(t *testing.T) {
	root := t.TempDir()
	projDir := root + "/src/App"
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projDir+"/App.csproj", []byte(`<Project Sdk="Microsoft.NET.Sdk"></Project>`), 0o644); err != nil {
		t.Fatal(err)
	}
	projs := findCoveringCSProjects(root, []string{"src/App/Auth.cs", "src/App/Sub/Util.cs"})
	if len(projs) != 1 || projs[0] != "src/App/App.csproj" {
		t.Fatalf("expected [src/App/App.csproj], got %v", projs)
	}
	if err := os.WriteFile(projDir+"/AppB.csproj", []byte(`<Project Sdk="Microsoft.NET.Sdk"></Project>`), 0o644); err != nil {
		t.Fatal(err)
	}
	both := findCoveringCSProjects(root, []string{"src/App/Auth.cs"})
	if len(both) != 2 {
		t.Fatalf("expected both sibling .csproj files, got %v", both)
	}
}

func TestCSharpStaticAnalyzer_OrdinarySolutionAndDedup(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/App.sln", []byte(`Project("{FAE04EC0}") = "App", "App.csproj", "{1}"`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/App.csproj", []byte(`<Project Sdk="Microsoft.NET.Sdk"></Project>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := checkCSharpWorktreeSafe(dir); err != nil {
		t.Fatalf("ordinary .sln should be allowed: %v", err)
	}
	d := StaticDiagnostic{Path: "A.cs", Line: 3, EndLine: 3, Rule: "roslyn/CS0168", Message: "unused"}
	if got := deduplicateStaticDiagnostics([]StaticDiagnostic{d, d}); len(got) != 1 {
		t.Fatalf("expected deduped slice len 1, got %d", len(got))
	}
}
