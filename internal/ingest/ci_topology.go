package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/tree-db/treedb-repo-mcp/internal/store"
)

const (
	workflowDirPrefix      = ".github/workflows/"
	maxWorkflowFileBytes   = 512 << 10 // 512 KiB per workflow file
	maxWorkflows           = 64
	maxCommandsPerWorkflow = 25
	maxCommandRunes        = 160
	maxWarnings            = 20
	maxParseNoteRunes      = 200
	maxWorkflowYAMLNodes   = 10000
	maxWorkflowYAMLDepth   = 32
)

// WorkflowFile represents a single .github/workflows/*.y*ml file supplied to ParseCITopology.
type WorkflowFile struct {
	Path     string
	Content  []byte
	TooLarge bool
	ReadNote string
}

// IsWorkflowFile reports whether relPath is a direct child YAML workflow file
// under .github/workflows/.
// isWorkflowAncestorDir reports whether relPath identifies ".github" or
// ".github/workflows" itself (e.g., when a watcher reports a directory rename
// or deletion without individual child workflow file events).
func isWorkflowAncestorDir(relPath string) bool {
	cleaned := filepath.ToSlash(filepath.Clean(strings.TrimSpace(relPath)))
	return cleaned == ".github" || cleaned == ".github/workflows"
}

func IsWorkflowFile(relPath string) bool {
	norm := strings.TrimPrefix(filepath.ToSlash(relPath), "./")
	if !strings.HasPrefix(norm, workflowDirPrefix) {
		return false
	}
	base := strings.TrimPrefix(norm, workflowDirPrefix)
	if base == "" || strings.Contains(base, "/") {
		return false
	}
	lower := strings.ToLower(base)
	return strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".yaml")
}

// ParseCITopology parses GitHub Actions workflow YAML files into a compact,
// bounded store.CITopologySummary. Malformed or oversized workflow files fail
// open with a ParseNote on the workflow entry and a top-level warning.
func ParseCITopology(files []WorkflowFile, now time.Time) store.CITopologySummary {
	summary := store.CITopologySummary{
		SchemaVersion: store.CITopologySchemaVersion,
	}
	if !now.IsZero() {
		summary.UpdatedAtUnix = now.UTC().Unix()
	}

	filtered := make([]WorkflowFile, 0, len(files))
	seen := make(map[string]struct{}, len(files))
	for _, f := range files {
		norm := strings.TrimPrefix(filepath.ToSlash(f.Path), "./")
		if !IsWorkflowFile(norm) {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		f.Path = norm
		filtered = append(filtered, f)
	}
	sort.Slice(filtered, func(i, j int) bool {
		return filtered[i].Path < filtered[j].Path
	})
	if len(filtered) > maxWorkflows {
		appendBoundedWarning(&summary.Warnings, formatWorkflowTruncationWarning(len(filtered)))
		filtered = filtered[:maxWorkflows]
	}

	for _, f := range filtered {
		wf, warn := parseSingleWorkflow(f)
		summary.Workflows = append(summary.Workflows, wf)
		if warn != "" {
			appendBoundedWarning(&summary.Warnings, warn)
		}
	}
	return summary
}

func appendBoundedWarning(warnings *[]string, msg string) {
	if msg == "" || len(*warnings) >= maxWarnings {
		return
	}
	*warnings = append(*warnings, truncateRunes(msg, maxParseNoteRunes))
}

func parseSingleWorkflow(f WorkflowFile) (store.CIWorkflowSummary, string) {
	wf := store.CIWorkflowSummary{
		WorkflowPath: f.Path,
	}
	if f.ReadNote != "" {
		wf.ParseNote = truncateRunes(f.ReadNote, maxParseNoteRunes)
		return wf, fmt.Sprintf("%s: %s", f.Path, wf.ParseNote)
	}
	if f.TooLarge || len(f.Content) > maxWorkflowFileBytes {
		wf.ParseNote = fmt.Sprintf("workflow exceeds %d KiB parse limit", maxWorkflowFileBytes>>10)
		return wf, fmt.Sprintf("%s: %s", f.Path, wf.ParseNote)
	}
	if len(strings.TrimSpace(string(f.Content))) == 0 {
		wf.ParseNote = "empty workflow file"
		return wf, fmt.Sprintf("%s: %s", f.Path, wf.ParseNote)
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(f.Content, &doc); err != nil {
		note := truncateRunes(err.Error(), maxParseNoteRunes)
		wf.ParseNote = note
		return wf, fmt.Sprintf("%s: malformed workflow YAML (%s)", f.Path, note)
	}

	nodeCount := 0
	if err := validateWorkflowYAMLNode(&doc, 0, &nodeCount); err != nil {
		note := truncateRunes(err.Error(), maxParseNoteRunes)
		wf.ParseNote = note
		return wf, fmt.Sprintf("%s: %s", f.Path, note)
	}

	root := &doc
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			wf.ParseNote = "empty workflow YAML document"
			return wf, fmt.Sprintf("%s: %s", f.Path, wf.ParseNote)
		}
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		wf.ParseNote = "workflow YAML root is not a mapping"
		return wf, fmt.Sprintf("%s: %s", f.Path, wf.ParseNote)
	}

	if nameNode := workflowMapValue(root, "name"); nameNode != nil && nameNode.Kind == yaml.ScalarNode {
		wf.Name = truncateRunes(strings.TrimSpace(nameNode.Value), maxCommandRunes)
	}

	if onNode := workflowOnValue(root); onNode != nil {
		wf.Triggers = extractWorkflowTriggers(onNode)
	}
	wf.PRGated, wf.NightlyOrManualOnly = classifyWorkflowTriggers(wf.Triggers)

	if jobsNode := workflowMapValue(root, "jobs"); jobsNode != nil && jobsNode.Kind == yaml.MappingNode {
		wf.Commands = extractWorkflowCommands(jobsNode)
	}
	return wf, ""
}

func validateWorkflowYAMLNode(n *yaml.Node, depth int, count *int) error {
	if n == nil {
		return nil
	}
	if depth > maxWorkflowYAMLDepth {
		return fmt.Errorf("workflow YAML nesting exceeds depth %d", maxWorkflowYAMLDepth)
	}
	*count++
	if *count > maxWorkflowYAMLNodes {
		return fmt.Errorf("workflow YAML node count exceeds %d", maxWorkflowYAMLNodes)
	}
	if n.Kind == yaml.AliasNode {
		return fmt.Errorf("workflow YAML aliases are not supported")
	}
	for _, child := range n.Content {
		if err := validateWorkflowYAMLNode(child, depth+1, count); err != nil {
			return err
		}
	}
	return nil
}

func workflowMapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		k := m.Content[i]
		if k.Kind == yaml.ScalarNode && k.Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// workflowOnValue handles both YAML 1.2 string key "on" and YAML 1.1 boolean
// key `true` produced by older emitters for bare `on:`.
func workflowOnValue(root *yaml.Node) *yaml.Node {
	if root == nil || root.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		k := root.Content[i]
		if k.Kind != yaml.ScalarNode {
			continue
		}
		if k.Value == "on" || (k.Tag == "!!bool" && strings.EqualFold(k.Value, "true")) {
			return root.Content[i+1]
		}
	}
	return nil
}

func extractWorkflowTriggers(onNode *yaml.Node) []string {
	if onNode == nil {
		return nil
	}
	seen := make(map[string]struct{})
	add := func(raw string) {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t != "" {
			seen[t] = struct{}{}
		}
	}
	switch onNode.Kind {
	case yaml.ScalarNode:
		if onNode.Tag != "!!null" {
			add(onNode.Value)
		}
	case yaml.SequenceNode:
		for _, item := range onNode.Content {
			if item.Kind == yaml.ScalarNode && item.Tag != "!!null" {
				add(item.Value)
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(onNode.Content); i += 2 {
			k := onNode.Content[i]
			if k.Kind == yaml.ScalarNode && k.Tag != "!!null" {
				add(k.Value)
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

func classifyWorkflowTriggers(triggers []string) (prGated, nightlyOrManualOnly bool) {
	if len(triggers) == 0 {
		return false, false
	}
	allScheduleOrManual := true
	for _, t := range triggers {
		switch t {
		case "pull_request", "pull_request_target":
			prGated = true
			allScheduleOrManual = false
		case "schedule", "workflow_dispatch":
		default:
			allScheduleOrManual = false
		}
	}
	return prGated, allScheduleOrManual
}

func extractWorkflowCommands(jobsNode *yaml.Node) []string {
	if jobsNode == nil || jobsNode.Kind != yaml.MappingNode {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	addCmd := func(cmd string) {
		if len(out) >= maxCommandsPerWorkflow {
			return
		}
		cmd = truncateRunes(cmd, maxCommandRunes)
		if cmd == "" {
			return
		}
		if _, dup := seen[cmd]; dup {
			return
		}
		seen[cmd] = struct{}{}
		out = append(out, cmd)
	}

	for i := 0; i+1 < len(jobsNode.Content); i += 2 {
		job := jobsNode.Content[i+1]
		if job == nil || job.Kind != yaml.MappingNode {
			continue
		}
		steps := workflowMapValue(job, "steps")
		if steps == nil || steps.Kind != yaml.SequenceNode {
			continue
		}
		for _, step := range steps.Content {
			if len(out) >= maxCommandsPerWorkflow {
				return out
			}
			if step == nil || step.Kind != yaml.MappingNode {
				continue
			}
			runNode := workflowMapValue(step, "run")
			if runNode == nil || runNode.Kind != yaml.ScalarNode {
				continue
			}
			for _, cmd := range extractCheckCommandsFromScript(runNode.Value) {
				addCmd(cmd)
				if len(out) >= maxCommandsPerWorkflow {
					return out
				}
			}
		}
	}
	return out
}

func extractCheckCommandsFromScript(script string) []string {
	lines := joinShellContinuations(script)
	var out []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		for _, seg := range splitShellSegments(line) {
			norm := normalizeShellCommand(seg)
			if norm == "" {
				continue
			}
			if isDetectedCheckCommand(norm) {
				out = append(out, norm)
			}
		}
	}
	return out
}

func joinShellContinuations(script string) []string {
	rawLines := strings.Split(strings.ReplaceAll(script, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(rawLines))
	var buf strings.Builder
	for _, raw := range rawLines {
		trimmedRight := strings.TrimRight(raw, " \t")
		if strings.HasSuffix(trimmedRight, `\`) && !strings.HasSuffix(trimmedRight, `\\`) {
			piece := strings.TrimSpace(strings.TrimSuffix(trimmedRight, `\`))
			if piece != "" {
				if buf.Len() > 0 {
					buf.WriteByte(' ')
				}
				buf.WriteString(piece)
			}
			continue
		}
		piece := strings.TrimSpace(trimmedRight)
		if buf.Len() > 0 {
			if piece != "" {
				buf.WriteByte(' ')
				buf.WriteString(piece)
			}
			out = append(out, buf.String())
			buf.Reset()
		} else if piece != "" {
			out = append(out, piece)
		}
	}
	if buf.Len() > 0 {
		out = append(out, buf.String())
	}
	return out
}

// splitShellSegments splits a shell line on &&, ||, and ; outside single/double quotes.
func splitShellSegments(line string) []string {
	var out []string
	var quote byte
	escaped := false
	start := 0
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && quote != '\'' {
			escaped = true
			continue
		}
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			out = append(out, line[start:i])
			return out
		}
		if c == ';' {
			out = append(out, line[start:i])
			start = i + 1
			continue
		}
		if (c == '&' || c == '|') && i+1 < len(line) && line[i+1] == c {
			out = append(out, line[start:i])
			i++
			start = i + 1
		}
	}
	out = append(out, line[start:])
	return out
}

func normalizeShellCommand(seg string) string {
	fields := strings.Fields(seg)
	if len(fields) == 0 {
		return ""
	}
	// Trim leading control-flow prefixes such as "then", "do", "else".
	for len(fields) > 0 && (fields[0] == "then" || fields[0] == "do" || fields[0] == "else" || fields[0] == "!") {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, " ")
}

func isShellNoiseCommand(exe string) bool {
	switch exe {
	case "echo", "printf", "true", "false", "export", "cd", "mkdir", "rm", "cp", "mv",
		"cat", "ls", "git", "curl", "wget", "chmod", "chown", "sleep", "if", "fi", "elif",
		"for", "while", "done", "case", "esac", "set", "unset", "source", ".", "test", "[":
		return true
	default:
		return false
	}
}

func isDetectedCheckCommand(cmd string) bool {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return false
	}
	// Skip leading env assignments (KEY=VAL) and "env"/"time"/"exec" wrappers to inspect the executable.
	idx := 0
	for idx < len(fields) {
		tok := fields[idx]
		if tok == "env" || tok == "time" || tok == "exec" || tok == "sudo" {
			idx++
			continue
		}
		if eq := strings.IndexByte(tok, '='); eq > 0 && isShellEnvKey(tok[:eq]) {
			idx++
			continue
		}
		break
	}
	if idx >= len(fields) {
		return false
	}
	exe := fields[idx]
	if isShellNoiseCommand(exe) {
		return false
	}
	args := fields[idx+1:]
	lowerCmd := strings.ToLower(cmd)
	baseExe := strings.ToLower(filepath.Base(exe))

	// Explicit high-signal tokens anywhere in a non-noise command line.
	for _, needle := range []string{"repoguards", "power_loss_certify", "power-loss-certify", "authorityinventory"} {
		if strings.Contains(lowerCmd, needle) {
			return true
		}
	}

	switch baseExe {
	case "go":
		if len(args) > 0 {
			switch args[0] {
			case "test", "vet":
				return true
			case "build":
				return strings.Contains(lowerCmd, "wasm") || strings.Contains(lowerCmd, "goos=js") || strings.Contains(lowerCmd, "-race")
			case "run":
				return strings.Contains(lowerCmd, "repoguards") || strings.Contains(lowerCmd, "certify") || strings.Contains(lowerCmd, "check")
			}
		}
	case "golangci-lint", "staticcheck", "govulncheck":
		return true
	case "npm", "pnpm", "yarn", "bun":
		if len(args) > 0 {
			switch args[0] {
			case "test", "lint", "check", "typecheck":
				return true
			case "run":
				if len(args) > 1 {
					sub := strings.ToLower(args[1])
					return strings.HasPrefix(sub, "test") || strings.HasPrefix(sub, "lint") ||
						strings.HasPrefix(sub, "check") || strings.HasPrefix(sub, "typecheck") || sub == "build"
				}
			}
		}
	case "npx":
		if len(args) > 0 {
			switch strings.ToLower(args[0]) {
			case "tsc", "eslint", "vitest", "jest", "mocha", "playwright":
				return true
			}
		}
	case "node":
		return slices.Contains(args, "--test") || slices.Contains(args, "--check")
	case "deno":
		return len(args) > 0 && (args[0] == "test" || args[0] == "check" || args[0] == "lint")
	case "cargo":
		if len(args) > 0 {
			switch args[0] {
			case "test", "clippy", "check", "nextest":
				return true
			case "fmt":
				return slices.Contains(args, "--check")
			}
		}
	case "pytest", "ruff", "mypy", "flake8", "tox", "vitest", "jest", "mocha", "rspec", "ctest":
		return true
	case "python", "python3":
		return strings.Contains(lowerCmd, "-m pytest") || strings.Contains(lowerCmd, "-m unittest") || strings.Contains(lowerCmd, "-m mypy")
	case "make":
		if len(args) > 0 {
			for _, a := range args {
				if strings.HasPrefix(a, "-") || strings.Contains(a, "=") {
					continue
				}
				switch strings.ToLower(a) {
				case "test", "tests", "check", "lint", "ci", "vet", "race", "repoguards", "wasm", "verify", "certify":
					return true
				}
			}
		}
	case "mvn", "gradle", "gradlew":
		return slices.Contains(args, "test") || slices.Contains(args, "check") || slices.Contains(args, "verify")
	case "dotnet", "mix", "swift":
		return len(args) > 0 && args[0] == "test"
	case "zig":
		return len(args) >= 2 && args[0] == "build" && args[1] == "test"
	case "bundle":
		return len(args) >= 2 && args[0] == "exec" && args[1] == "rspec"
	}
	return false
}

func isShellEnvKey(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 {
			if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_') {
				return false
			}
			continue
		}
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return len(s) > 0
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func collectWorkflowSHAs(meta map[string]RepoFileMeta) map[string]string {
	var out map[string]string
	for p, m := range meta {
		if !IsWorkflowFile(p) {
			continue
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[p] = m.SHA256
	}
	return out
}

func computeWorkflowFingerprint(retainedPaths []string, totalCount int, workflowSHAs map[string]string) string {
	h := sha256.New()
	fmt.Fprintf(h, "total=%d\n", totalCount)
	for _, p := range retainedPaths {
		fmt.Fprintf(h, "%s\x00%s\n", p, workflowSHAs[p])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func ciTopologyEqualIgnoringTime(a, b store.CITopologySummary) bool {
	if !slices.Equal(a.Warnings, b.Warnings) || len(a.Workflows) != len(b.Workflows) {
		return false
	}
	for i := range a.Workflows {
		wa, wb := a.Workflows[i], b.Workflows[i]
		if wa.WorkflowPath != wb.WorkflowPath ||
			wa.Name != wb.Name ||
			wa.PRGated != wb.PRGated ||
			wa.NightlyOrManualOnly != wb.NightlyOrManualOnly ||
			wa.ParseNote != wb.ParseNote ||
			!slices.Equal(wa.Triggers, wb.Triggers) ||
			!slices.Equal(wa.Commands, wb.Commands) {
			return false
		}
	}
	return true
}

func collectWorkflowPaths(allRepoFiles []string) []string {
	var paths []string
	var seen map[string]struct{}
	for _, rel := range allRepoFiles {
		norm := strings.TrimPrefix(filepath.ToSlash(rel), "./")
		if !IsWorkflowFile(norm) {
			continue
		}
		if seen == nil {
			seen = make(map[string]struct{})
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		paths = append(paths, norm)
	}
	sort.Strings(paths)
	return paths
}

func formatWorkflowTruncationWarning(total int) string {
	return fmt.Sprintf("workflow count %d exceeds cap %d; truncated", total, maxWorkflows)
}

func existingWorkflowTruncationWarning(warnings []string) string {
	if len(warnings) == 0 {
		return ""
	}
	suffix := fmt.Sprintf(" exceeds cap %d; truncated", maxWorkflows)
	if strings.HasPrefix(warnings[0], "workflow count ") && strings.HasSuffix(warnings[0], suffix) {
		return warnings[0]
	}
	return ""
}

func loadCappedWorkflowFiles(paths []string, readFn func(path string) WorkflowFile) ([]WorkflowFile, string) {
	total := len(paths)
	var truncationWarning string
	if total > maxWorkflows {
		paths = paths[:maxWorkflows]
		truncationWarning = formatWorkflowTruncationWarning(total)
	}
	files := make([]WorkflowFile, 0, len(paths))
	for _, p := range paths {
		files = append(files, readFn(p))
	}
	return files, truncationWarning
}

func syncCITopology(
	st *store.Store,
	repoRoot *os.Root,
	allRepoFiles []string,
	prevWorkflowSHAs map[string]string,
	existingMeta map[string]RepoFileMeta,
	workflowsDeleted bool,
) error {
	if st == nil || repoRoot == nil {
		return nil
	}
	workflowPaths := collectWorkflowPaths(allRepoFiles)

	existingTopo, hasTopo, topoErr := st.GetCITopology()
	if topoErr != nil {
		hasTopo = false
		existingTopo = nil
	}

	if len(workflowPaths) == 0 {
		if hasTopo {
			return st.DeleteCITopology()
		}
		return nil
	}

	currWorkflowSHAs := collectWorkflowSHAs(existingMeta)
	hasUntracked := false
	for _, p := range workflowPaths {
		if sha, ok := currWorkflowSHAs[p]; !ok || sha == "" {
			hasUntracked = true
			break
		}
	}
	retainedPaths := workflowPaths
	var wantTruncationWarning string
	if len(workflowPaths) > maxWorkflows {
		retainedPaths = workflowPaths[:maxWorkflows]
		wantTruncationWarning = formatWorkflowTruncationWarning(len(workflowPaths))
	}

	currFingerprint := computeWorkflowFingerprint(retainedPaths, len(workflowPaths), currWorkflowSHAs)
	fingerprintMatches := hasTopo && existingTopo != nil &&
		existingTopo.WorkflowFingerprint != "" &&
		existingTopo.WorkflowFingerprint == currFingerprint

	changed := !hasTopo || workflowsDeleted || hasUntracked || !fingerprintMatches || len(prevWorkflowSHAs) != len(currWorkflowSHAs)
	if !changed && existingTopo != nil {
		// Detect additions/deletions of workflow files excluded from RepoFilesMeta (e.g., .yaml).
		cachedPaths := make([]string, 0, len(existingTopo.Workflows))
		for _, wf := range existingTopo.Workflows {
			cachedPaths = append(cachedPaths, wf.WorkflowPath)
		}
		sort.Strings(cachedPaths)
		if !slices.Equal(cachedPaths, retainedPaths) ||
			existingWorkflowTruncationWarning(existingTopo.Warnings) != wantTruncationWarning {
			changed = true
		}
	}
	if !changed {
		for p, sha := range currWorkflowSHAs {
			if prevWorkflowSHAs[p] != sha {
				changed = true
				break
			}
		}
	}
	if !changed {
		return nil
	}

	wfFiles, truncationWarning := loadCappedWorkflowFiles(workflowPaths, func(p string) WorkflowFile {
		_, raw, safeOK, tooLarge, err := readSafeRepoFile(repoRoot, p, maxWorkflowFileBytes)
		switch {
		case tooLarge:
			return WorkflowFile{Path: p, TooLarge: true}
		case !safeOK:
			return WorkflowFile{Path: p, ReadNote: "skipped unsafe or non-regular workflow path"}
		case err != nil:
			return WorkflowFile{Path: p, ReadNote: fmt.Sprintf("read workflow failed: %v", err)}
		default:
			return WorkflowFile{Path: p, Content: raw}
		}
	})

	summary := ParseCITopology(wfFiles, time.Now().UTC())
	if truncationWarning != "" {
		warnings := make([]string, 0, min(len(summary.Warnings)+1, maxWarnings))
		appendBoundedWarning(&warnings, truncationWarning)
		for _, w := range summary.Warnings {
			appendBoundedWarning(&warnings, w)
		}
		summary.Warnings = warnings
	}
	summary.WorkflowFingerprint = currFingerprint
	if hasUntracked && fingerprintMatches && ciTopologyEqualIgnoringTime(*existingTopo, summary) {
		return nil
	}
	return st.PutCITopology(summary)
}
