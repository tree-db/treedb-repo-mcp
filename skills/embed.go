package skills

import _ "embed"

//go:embed treedb-repo-mcp-search/SKILL.md
var SearchSkillMD string

//go:embed treedb-agent-memory/SKILL.md
var MemorySkillMD string

//go:embed treedb-doc-corpus/SKILL.md
var DocCorpusSkillMD string

//go:embed treedb-dependency-search/SKILL.md
var DependencySearchSkillMD string

//go:embed treedb-code-review/SKILL.md
var CodeReviewSkillMD string

//go:embed treedb-repo-mcp-ops/SKILL.md
var OpsSkillMD string

//go:embed treedb-repo-mcp-ops/references/deployment-and-maintenance.md
var OpsDeploymentRefMD string

// ManagedSkillMarker identifies TreeDB-managed skills that `treedb-repo-mcp setup`
// can safely upgrade in place without clobbering user-customized skills.
const ManagedSkillMarker = "<!-- treedb-managed-skill:"

// BundledSkills returns the canonical portable skills embedded in the binary.
func BundledSkills() map[string]string {
	return map[string]string{
		"treedb-repo-mcp-search":   SearchSkillMD,
		"treedb-agent-memory":      MemorySkillMD,
		"treedb-doc-corpus":        DocCorpusSkillMD,
		"treedb-dependency-search": DependencySearchSkillMD,
		"treedb-code-review":       CodeReviewSkillMD,
		"treedb-repo-mcp-ops":      OpsSkillMD,
	}
}

// BundledSkillReferences returns companion reference files keyed by skill name
// and relative path under that skill directory.
func BundledSkillReferences() map[string]map[string]string {
	return map[string]map[string]string{
		"treedb-repo-mcp-ops": {
			"references/deployment-and-maintenance.md": OpsDeploymentRefMD,
		},
	}
}
