package skills

import (
	"os"
	"os/exec"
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
		`base_ref="<base_sha>"`,
		`base_ref="<merge_base_sha>"`,
		"distinct from verifying PR merge-base ancestry",
		"base_verified: true",
		"continuation token for that view is rejected",
		"snapshot.merge_base_resolved",
		"snapshot.indexed_commit",
		"trusted PR target SHA",
		"PR-caused attribution, severity calibration, & anti-scope-drift guidance",
		"Reserve `critical` and `high` severities strictly for concrete defects directly introduced, activated, widened, or broken by this PR's diff",
		"untouched pre-existing subsystem debt",
		"out-of-scope follow-up candidates",
		"minimal fail-closed boundary",
		"PR merge-base ancestry could not be verified fail-closed",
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
	script := filepath.Join("..", "scripts", "sync-claude-plugin.sh")
	cmd := exec.Command("sh", script, "--check")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s --check failed (%v):\n%s", script, err, string(out))
	}
}
