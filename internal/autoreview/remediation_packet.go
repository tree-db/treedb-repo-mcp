package autoreview

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// RemediationPacketSchemaVersion versions the machine-actionable JSON
	// remediation packet dispatched via agent_message.
	RemediationPacketSchemaVersion = 1

	maxConstraintBodyRunes = 320
)

// RemediationFinding carries one qualifying finding inside a RemediationPacket.
type RemediationFinding struct {
	Path                 string           `json:"path"`
	Line                 int              `json:"line,omitempty"`
	EndLine              int              `json:"end_line,omitempty"`
	Severity             string           `json:"severity"`
	Category             string           `json:"category,omitempty"`
	FindingKind          string           `json:"finding_kind"`
	Epistemic            string           `json:"epistemic,omitempty"`
	BlastRadius          string           `json:"blast_radius,omitempty"`
	Title                string           `json:"title,omitempty"`
	Body                 string           `json:"body"`
	Suggestion           string           `json:"suggestion,omitempty"`
	Evidence             []EvidenceRef    `json:"evidence,omitempty"`
	TestSpec             *MissingTestSpec `json:"test_spec,omitempty"`
	ViolatedInvariantIDs []string         `json:"violated_invariant_ids,omitempty"`
}

// RemediationPacket is a machine-actionable JSON handoff emitted over
// agent_message when autoreview finds high/critical defects or
// missing_test_predicted_fail findings.
type RemediationPacket struct {
	SchemaVersion        int                  `json:"schema_version"`
	Repo                 string               `json:"repo"`
	PRNumber             int                  `json:"pr_number"`
	HeadSHA              string               `json:"head_sha"`
	BaseSHA              string               `json:"base_sha,omitempty"`
	ViolatedInvariantIDs []string             `json:"violated_invariant_ids,omitempty"`
	Findings             []RemediationFinding `json:"findings"`
	EvidenceChains       [][]EvidenceRef      `json:"evidence_chains,omitempty"`
	MissingTestSpecs     []MissingTestSpec    `json:"missing_test_specs,omitempty"`
	FixConstraints       []string             `json:"fix_constraints,omitempty"`
	Summary              string               `json:"summary,omitempty"`
}

// RemediationBuildInput supplies review findings and matched invariants for
// building a RemediationPacket.
type RemediationBuildInput struct {
	Repo              string
	PRNumber          int
	HeadSHA           string
	BaseSHA           string
	Summary           string
	Findings          []ReviewFinding
	TouchedInvariants []TouchedInvariant
}

// RemediationDispatchRequest delivers an encoded RemediationPacket to a target
// agent (for example via treedb MCP agent_message / agent_activity).
type RemediationDispatchRequest struct {
	Repo      string
	PRNumber  int
	HeadSHA   string
	Recipient string
	Subject   string
	Body      string
	Packet    RemediationPacket
}

// RemediationDispatcher delivers remediation packets to target agents.
// Implementations must be safe for concurrent use by review workers.
type RemediationDispatcher interface {
	DispatchRemediation(ctx context.Context, req RemediationDispatchRequest) error
}

// RemediationDispatcherFunc adapts a function to RemediationDispatcher.
type RemediationDispatcherFunc func(ctx context.Context, req RemediationDispatchRequest) error

// DispatchRemediation calls f(ctx, req).
func (f RemediationDispatcherFunc) DispatchRemediation(ctx context.Context, req RemediationDispatchRequest) error {
	return f(ctx, req)
}

func sanitizeRemediationText(s string) string {
	s = sanitizeUntrustedContent(s)
	repl := strings.NewReplacer(
		"</touched_invariants>", "&lt;/touched_invariants&gt;",
		"<touched_invariants>", "&lt;touched_invariants&gt;",
		"</candidate_findings>", "&lt;/candidate_findings&gt;",
		"<candidate_findings>", "&lt;candidate_findings&gt;",
		"</remediation_packet>", "&lt;/remediation_packet&gt;",
		"<remediation_packet>", "&lt;remediation_packet&gt;",
	)
	s = repl.Replace(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\x7f' || (r < 0x20 && r != '\n' && r != '\t') {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func isQualifyingRemediationFinding(f ReviewFinding) bool {
	kind := normalizeFindingKind(f.FindingKind)
	if kind == FindingKindMissingTestPredictedFail {
		return true
	}
	if kind == FindingKindDefect && SeverityRank(f.Severity) >= SeverityRank(config.AutoReviewSeverityHigh) {
		return true
	}
	return false
}

func sanitizeEvidenceChain(chain []EvidenceRef) []EvidenceRef {
	if len(chain) == 0 {
		return nil
	}
	out := make([]EvidenceRef, 0, len(chain))
	for _, ev := range chain {
		cleanPath := sanitizeRemediationText(normalizeRepoRelPath(ev.Path))
		if cleanPath == "" {
			continue
		}
		out = append(out, EvidenceRef{
			Path:      cleanPath,
			StartLine: ev.StartLine,
			EndLine:   ev.EndLine,
			Layer:     sanitizeRemediationText(ev.Layer),
			Role:      sanitizeRemediationText(ev.Role),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeMissingTestSpec(spec *MissingTestSpec) *MissingTestSpec {
	if spec == nil {
		return nil
	}
	norm := normalizeMissingTestSpec(spec)
	if norm == nil {
		return nil
	}
	return &MissingTestSpec{
		TargetFile:           sanitizeRemediationText(norm.TargetFile),
		TestName:             sanitizeRemediationText(norm.TestName),
		SetupFault:           sanitizeRemediationText(norm.SetupFault),
		PredictedFailureMode: sanitizeRemediationText(norm.PredictedFailureMode),
		Assertion:            sanitizeRemediationText(norm.Assertion),
	}
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isTokenByte(b byte, allowHyphen bool) bool {
	return isIdentByte(b) || (allowHyphen && b == '-')
}

func containsBoundedToken(haystackLower, token string, allowHyphen bool) bool {
	needle := strings.ToLower(strings.TrimSpace(token))
	if needle == "" || haystackLower == "" {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(haystackLower[offset:], needle)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(needle)
		leftOK := start == 0 || !isTokenByte(haystackLower[start-1], allowHyphen)
		rightOK := end == len(haystackLower) || !isTokenByte(haystackLower[end], allowHyphen)
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func invariantSharesPathWithFinding(inv TouchedInvariant, f ReviewFinding) bool {
	findingPaths := make(map[string]struct{}, 1+len(f.Evidence))
	if rel := normalizeRepoRelPath(f.Path); rel != "" {
		findingPaths[rel] = struct{}{}
	}
	for _, ev := range f.Evidence {
		if rel := normalizeRepoRelPath(ev.Path); rel != "" {
			findingPaths[rel] = struct{}{}
		}
	}
	if len(findingPaths) == 0 {
		return false
	}
	checkList := func(paths []string) bool {
		for _, p := range paths {
			rel := normalizeRepoRelPath(p)
			if rel == "" {
				continue
			}
			if _, ok := findingPaths[rel]; ok {
				return true
			}
		}
		return false
	}
	return checkList(inv.MatchedPaths) || checkList(inv.LinkedPaths) || checkList(inv.MatchedCallers)
}

func invariantHasPathAnchors(inv TouchedInvariant) bool {
	return len(inv.MatchedPaths) > 0 || len(inv.LinkedPaths) > 0 || len(inv.MatchedCallers) > 0
}

// invariantMatchesFinding returns true only when f carries an explicit
// association with inv: either citing inv.ID directly, or citing one of inv's
// anchored symbols while sharing an exact path with inv (or when inv has no
// path anchors). Path-only overlaps remain coupled constraints instead of
// confirmed violations.
func invariantMatchesFinding(inv TouchedInvariant, f ReviewFinding) bool {
	haystack := strings.ToLower(f.Title + "\n" + f.Body + "\n" + f.Suggestion)
	if id := strings.TrimSpace(inv.ID); id != "" && containsBoundedToken(haystack, id, true) {
		return true
	}

	if invariantHasPathAnchors(inv) && !invariantSharesPathWithFinding(inv, f) {
		return false
	}
	for _, sym := range inv.MatchedSymbols {
		if containsBoundedToken(haystack, sym, false) {
			return true
		}
	}
	for _, sym := range inv.LinkedSymbols {
		if containsBoundedToken(haystack, sym, false) {
			return true
		}
	}
	return false
}

func formatInvariantConstraint(prefix string, inv TouchedInvariant) string {
	id := sanitizeRemediationText(inv.ID)
	title := sanitizeRemediationText(inv.Title)
	body := sanitizeRemediationText(strings.ReplaceAll(inv.Body, "\n", " "))
	if runes := []rune(body); len(runes) > maxConstraintBodyRunes {
		body = strings.TrimSpace(string(runes[:maxConstraintBodyRunes-3])) + "..."
	}
	var head string
	switch {
	case id != "" && title != "":
		head = fmt.Sprintf("%s %s (%s)", prefix, id, title)
	case id != "":
		head = fmt.Sprintf("%s %s", prefix, id)
	case title != "":
		head = fmt.Sprintf("%s (%s)", prefix, title)
	default:
		head = prefix
	}
	if body != "" {
		return head + ": " + body
	}
	return head
}

// BuildRemediationPacket constructs a sanitized, machine-actionable
// RemediationPacket when findings include at least one high/critical defect or
// missing_test_predicted_fail finding. Returns (zero, false) otherwise.
func BuildRemediationPacket(in RemediationBuildInput) (RemediationPacket, bool) {
	qualifying := make([]ReviewFinding, 0, len(in.Findings))
	for _, f := range in.Findings {
		if isQualifyingRemediationFinding(f) {
			qualifying = append(qualifying, f)
		}
	}
	if len(qualifying) == 0 {
		return RemediationPacket{}, false
	}

	violatedSet := make(map[string]struct{})
	invByID := make(map[string]TouchedInvariant, len(in.TouchedInvariants))
	for _, inv := range in.TouchedInvariants {
		if id := strings.TrimSpace(inv.ID); id != "" {
			invByID[id] = inv
		}
	}

	remFindings := make([]RemediationFinding, 0, len(qualifying))
	var evidenceChains [][]EvidenceRef
	var testSpecs []MissingTestSpec

	for _, f := range qualifying {
		kind := normalizeFindingKind(f.FindingKind)
		sev := normalizeFindingSeverity(f.Severity)
		evChain := sanitizeEvidenceChain(f.Evidence)
		if len(evChain) > 0 {
			evidenceChains = append(evidenceChains, evChain)
		}
		spec := sanitizeMissingTestSpec(f.TestSpec)
		if kind == FindingKindMissingTestPredictedFail && spec != nil {
			testSpecs = append(testSpecs, *spec)
		}

		matchedIDSet := make(map[string]struct{})
		for _, inv := range in.TouchedInvariants {
			id := sanitizeRemediationText(inv.ID)
			if id == "" {
				continue
			}
			if invariantMatchesFinding(inv, f) {
				matchedIDSet[id] = struct{}{}
				violatedSet[id] = struct{}{}
			}
		}
		var matchedIDs []string
		if len(matchedIDSet) > 0 {
			matchedIDs = make([]string, 0, len(matchedIDSet))
			for id := range matchedIDSet {
				matchedIDs = append(matchedIDs, id)
			}
			sort.Strings(matchedIDs)
		}

		remFindings = append(remFindings, RemediationFinding{
			Path:                 sanitizeRemediationText(normalizeRepoRelPath(f.Path)),
			Line:                 f.Line,
			EndLine:              f.EndLine,
			Severity:             sev,
			Category:             sanitizeRemediationText(f.Category),
			FindingKind:          kind,
			Epistemic:            strings.TrimSpace(f.Epistemic),
			BlastRadius:          strings.TrimSpace(f.BlastRadius),
			Title:                sanitizeRemediationText(f.Title),
			Body:                 sanitizeRemediationText(f.Body),
			Suggestion:           sanitizeRemediationText(f.Suggestion),
			Evidence:             evChain,
			TestSpec:             spec,
			ViolatedInvariantIDs: matchedIDs,
		})
	}

	var violatedIDs []string
	if len(violatedSet) > 0 {
		violatedIDs = make([]string, 0, len(violatedSet))
		for id := range violatedSet {
			violatedIDs = append(violatedIDs, id)
		}
		sort.Strings(violatedIDs)
	}

	// Build fix_constraints: violated invariants first, then coupled touched invariants.
	var fixConstraints []string
	seenConstraint := make(map[string]struct{}, len(in.TouchedInvariants))
	addConstraint := func(c string) {
		c = strings.TrimSpace(c)
		if c == "" {
			return
		}
		if _, dup := seenConstraint[c]; dup {
			return
		}
		seenConstraint[c] = struct{}{}
		fixConstraints = append(fixConstraints, c)
	}
	for _, id := range violatedIDs {
		if inv, ok := invByID[id]; ok {
			addConstraint(formatInvariantConstraint("Restore violated invariant", inv))
		}
	}
	coupled := make([]TouchedInvariant, 0, len(in.TouchedInvariants))
	for _, inv := range in.TouchedInvariants {
		id := sanitizeRemediationText(inv.ID)
		if id != "" {
			if _, isViolated := violatedSet[id]; isViolated {
				continue
			}
		}
		coupled = append(coupled, inv)
	}
	sort.Slice(coupled, func(i, j int) bool {
		return strings.TrimSpace(coupled[i].ID) < strings.TrimSpace(coupled[j].ID)
	})
	for _, inv := range coupled {
		addConstraint(formatInvariantConstraint("Preserve coupled invariant", inv))
	}

	return RemediationPacket{
		SchemaVersion:        RemediationPacketSchemaVersion,
		Repo:                 sanitizeRemediationText(NormalizeRepoPattern(in.Repo)),
		PRNumber:             in.PRNumber,
		HeadSHA:              strings.ToLower(strings.TrimSpace(in.HeadSHA)),
		BaseSHA:              strings.ToLower(strings.TrimSpace(in.BaseSHA)),
		ViolatedInvariantIDs: violatedIDs,
		Findings:             remFindings,
		EvidenceChains:       evidenceChains,
		MissingTestSpecs:     testSpecs,
		FixConstraints:       fixConstraints,
		Summary:              sanitizeRemediationText(in.Summary),
	}, true
}

// EncodeRemediationPacket marshals pkt exclusively using internal/jsoncodec.
func EncodeRemediationPacket(pkt RemediationPacket) (string, error) {
	raw, err := jsoncodec.Marshal(pkt)
	if err != nil {
		return "", fmt.Errorf("autoreview: marshal remediation packet: %w", err)
	}
	return string(raw), nil
}

// DispatchRemediationPacket encodes and sends pkt via dispatcher unless running
// in dry_run mode, recipient is empty, dispatcher is nil, or pkt has no
// qualifying findings. Dispatch errors are fail-open (logged and swallowed).
func DispatchRemediationPacket(
	ctx context.Context,
	dispatcher RemediationDispatcher,
	recipient string,
	mode string,
	pkt RemediationPacket,
	logf func(string, ...any),
) (bool, error) {
	if dispatcher == nil {
		return false, nil
	}
	if strings.EqualFold(strings.TrimSpace(mode), config.AutoReviewModeDryRun) {
		return false, nil
	}
	target := strings.TrimSpace(recipient)
	if target == "" || len(pkt.Findings) == 0 {
		return false, nil
	}
	body, err := EncodeRemediationPacket(pkt)
	if err != nil {
		if logf != nil {
			logf("autoreview: remediation packet encode warning for %s#%d@%s: %v", pkt.Repo, pkt.PRNumber, shortSHA(pkt.HeadSHA), err)
		}
		return false, nil
	}
	req := RemediationDispatchRequest{
		Repo:      pkt.Repo,
		PRNumber:  pkt.PRNumber,
		HeadSHA:   pkt.HeadSHA,
		Recipient: target,
		Subject:   fmt.Sprintf("Remediation required: %s#%d@%s (%d finding(s))", pkt.Repo, pkt.PRNumber, shortSHA(pkt.HeadSHA), len(pkt.Findings)),
		Body:      body,
		Packet:    pkt,
	}
	if err := dispatcher.DispatchRemediation(ctx, req); err != nil {
		if logf != nil {
			logf("autoreview: remediation dispatch warning for %s#%d@%s to %s: %v", pkt.Repo, pkt.PRNumber, shortSHA(pkt.HeadSHA), target, err)
		}
		return false, nil
	}
	return true, nil
}
