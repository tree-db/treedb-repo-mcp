package skills

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBundledMemorySkillContainsPeerOverlapHandshakeProtocol(t *testing.T) {
	bundled := BundledSkills()
	md, ok := bundled["treedb-agent-memory"]
	if !ok || strings.TrimSpace(md) == "" {
		t.Fatalf("expected non-empty treedb-agent-memory skill in BundledSkills()")
	}
	for _, want := range []string{
		ManagedSkillMarker,
		"Peer Overlap Handshake Protocol",
		"Goal:",
		"Repos:",
		"Owned Paths:",
		"Non-Overlap:",
		"agent_activity(limit=20)",
		"agent_message",
		"agy-wave5-coordinator",
		"codex-es-compat",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("expected treedb-agent-memory SKILL.md to contain %q", want)
		}
	}
}

func TestBundledCodeReviewSkill(t *testing.T) {
	bundled := BundledSkills()
	md, ok := bundled["treedb-code-review"]
	if !ok || strings.TrimSpace(md) == "" {
		t.Fatalf("expected non-empty treedb-code-review skill in BundledSkills()")
	}
	for _, want := range []string{
		ManagedSkillMarker,
		"<!-- treedb-managed-skill: treedb-code-review v1 -->",
		"ToolSearch",
		"omitted_by_parent_cap",
		"exact_literal=true",
		"end_line + 1",
		"path_glob",
		"review_context",
		`view="evidence"`,
		`code_graph(mode="callers"`,
		`{"path":"pkg/x.go","start_line":10,"end_line":40}`,
		"get_file_context",
		"[STALE CODE]",
		"zero findings",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("expected treedb-code-review SKILL.md to contain %q", want)
		}
	}
}

func TestPiReviewSkillParity(t *testing.T) {
	data, err := os.ReadFile("../packages/pi-treedb/skills/treedb-code-review/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != CodeReviewSkillMD {
		t.Fatal("sync the Pi review skill with skills/treedb-code-review/SKILL.md")
	}
}

func TestClaudePluginParity(t *testing.T) {
	const plugin = "../packages/claude-treedb/"
	pairs := map[string]string{"../scripts/treedb-agent-hook.sh": plugin + "scripts/treedb-agent-hook.sh"}
	for _, name := range []string{
		"treedb-agent-memory", "treedb-code-review", "treedb-dependency-search",
		"treedb-doc-corpus", "treedb-repo-mcp-search",
	} {
		sources, copies := listFiles(t, name), listFiles(t, plugin+"skills/"+name)
		if strings.Join(sources, "\n") != strings.Join(copies, "\n") {
			t.Errorf("%s: plugin has files %v, want %v", name, copies, sources)
		}
		for _, file := range sources {
			pairs[filepath.Join(name, file)] = filepath.Join(plugin, "skills", name, file)
		}
	}
	for source, dest := range pairs {
		want, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(dest)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s differs from %s: copy the source over it (%v)", dest, source, err)
		}
	}
}

func listFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		files = append(files, rel)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
