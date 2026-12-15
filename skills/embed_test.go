package skills

import (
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
		"review_context",
		"get_file_context",
		"[STALE CODE]",
		"zero findings",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("expected treedb-code-review SKILL.md to contain %q", want)
		}
	}
}
