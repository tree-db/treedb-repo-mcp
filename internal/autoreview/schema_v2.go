package autoreview

import (
	"fmt"
	"sort"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// Finding taxonomy constants for Schema v2 review findings.
const (
	FindingKindDefect                   = "defect"
	FindingKindMissingTestPredictedFail = "missing_test_predicted_fail"
	FindingKindMissingBoundaryTest      = "missing_boundary_test"
)

// Epistemic confidence constants for Schema v2 review findings.
const (
	EpistemicVerifiedStatic = "verified_static"
	EpistemicInferred       = "inferred"
)

// Blast-radius scope constants for Schema v2 review findings.
const (
	BlastRadiusLocal        = "local"
	BlastRadiusSubsystem    = "subsystem"
	BlastRadiusDatabaseWide = "database_wide"
	BlastRadiusPublicAPI    = "public_api"
)

// MaxMissingBoundaryTestFindings caps missing_boundary_test findings rendered
// per PR so clean or ordinary PRs never get test-nagged.
const MaxMissingBoundaryTestFindings = 2

// EvidenceRef cites one grounded hop in a cross-file evidence chain.
type EvidenceRef struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line,omitempty"`
	Layer     string `json:"layer,omitempty"`
	Role      string `json:"role,omitempty"`
}

// MissingTestSpec describes a targeted regression or boundary test for a
// missing_test_predicted_fail or missing_boundary_test finding.
type MissingTestSpec struct {
	TargetFile           string `json:"target_file"`
	TestName             string `json:"test_name"`
	SetupFault           string `json:"setup_fault,omitempty"`
	PredictedFailureMode string `json:"predicted_failure_mode,omitempty"`
	Assertion            string `json:"assertion,omitempty"`
}

// ClaimAuditItem records verification of one explicit or implicit PR claim.
type ClaimAuditItem struct {
	Claim    string        `json:"claim"`
	Status   string        `json:"status,omitempty"`
	Detail   string        `json:"detail,omitempty"`
	Evidence []EvidenceRef `json:"evidence,omitempty"`
}

// ReviewReportV2 is the structured review report format consumed by
// FormatReviewComment / GitHubPoster when rich summary sections are provided.
type ReviewReportV2 struct {
	SchemaVersion             int                `json:"schema_version,omitempty"`
	Summary                   string             `json:"summary"`
	WhyItMatters              string             `json:"why_it_matters,omitempty"`
	OperationalRecoveryImpact string             `json:"operational_recovery_impact,omitempty"`
	ClaimAudit                []ClaimAuditItem   `json:"claim_audit,omitempty"`
	PRCIBlindSpots            []string           `json:"pr_ci_blind_spots,omitempty"`
	CheckedBoundaries         []string           `json:"checked_boundaries,omitempty"`
	Findings                  []ReviewFinding    `json:"findings,omitempty"`
	DiagnosticNotes           []string           `json:"diagnostic_notes,omitempty"`
	MatchedInvariants         []TouchedInvariant `json:"-"`
}

// FileLineCountLookup returns the 1-based line count for a validated
// repo-relative path at head_sha. Returns (0, false) if missing or non-blob.
type FileLineCountLookup func(relPath string) (lineCount int, exists bool)

// normalizeFindingKind returns the canonical Schema v2 finding_kind, defaulting
// empty or unrecognized values to FindingKindDefect.
func normalizeFindingKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case FindingKindDefect:
		return FindingKindDefect
	case FindingKindMissingTestPredictedFail:
		return FindingKindMissingTestPredictedFail
	case FindingKindMissingBoundaryTest:
		return FindingKindMissingBoundaryTest
	default:
		return FindingKindDefect
	}
}

func decodeEvidenceRefJSON(data []byte, out *EvidenceRef) error {
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "path":
			out.Path, err = jsoncodec.String(val, dt, &scratch)
		case "start_line":
			out.StartLine, err = jsoncodec.Int(val, dt)
		case "end_line":
			out.EndLine, err = jsoncodec.Int(val, dt)
		case "layer":
			out.Layer, err = jsoncodec.String(val, dt, &scratch)
		case "role":
			out.Role, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

func decodeMissingTestSpecJSON(data []byte, out *MissingTestSpec) error {
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "target_file":
			out.TargetFile, err = jsoncodec.String(val, dt, &scratch)
		case "test_name":
			out.TestName, err = jsoncodec.String(val, dt, &scratch)
		case "setup_fault":
			out.SetupFault, err = jsoncodec.String(val, dt, &scratch)
		case "predicted_failure_mode":
			out.PredictedFailureMode, err = jsoncodec.String(val, dt, &scratch)
		case "assertion":
			out.Assertion, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

func trimNonEmptyStrings(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, s := range items {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeEvidenceRef(ref EvidenceRef) EvidenceRef {
	ref.Path = strings.TrimSpace(ref.Path)
	ref.Layer = strings.TrimSpace(ref.Layer)
	ref.Role = strings.TrimSpace(ref.Role)
	return ref
}

func normalizeMissingTestSpec(spec *MissingTestSpec) *MissingTestSpec {
	if spec == nil {
		return nil
	}
	s := MissingTestSpec{
		TargetFile:           strings.TrimSpace(spec.TargetFile),
		TestName:             strings.TrimSpace(spec.TestName),
		SetupFault:           strings.TrimSpace(spec.SetupFault),
		PredictedFailureMode: strings.TrimSpace(spec.PredictedFailureMode),
		Assertion:            strings.TrimSpace(spec.Assertion),
	}
	if s.TargetFile == "" && s.TestName == "" && s.SetupFault == "" && s.PredictedFailureMode == "" && s.Assertion == "" {
		return nil
	}
	return &s
}

// GroundEvidenceRefs validates each EvidenceRef against repo-relative path
// safety rules and optional head_sha file line bounds supplied by lookup.
// Invalid hops are stripped and returned as diagnostic notes rather than
// hallucinated. When EndLine > 0, it is clamped into [StartLine, lineCount].
func GroundEvidenceRefs(evidence []EvidenceRef, lookup FileLineCountLookup) ([]EvidenceRef, []string) {
	if len(evidence) == 0 {
		return nil, nil
	}
	valid := make([]EvidenceRef, 0, len(evidence))
	var notes []string
	for _, raw := range evidence {
		ev := normalizeEvidenceRef(raw)
		cleanPath, ok := validateCitedPath(ev.Path)
		if !ok {
			notes = append(notes, fmt.Sprintf("stripped invalid evidence path %q (line %d): path failed validation", ev.Path, ev.StartLine))
			continue
		}
		if ev.StartLine <= 0 {
			notes = append(notes, fmt.Sprintf("stripped invalid evidence %s:%d: start_line must be >= 1", cleanPath, ev.StartLine))
			continue
		}
		if lookup != nil {
			lineCount, exists := lookup(cleanPath)
			if !exists || lineCount <= 0 {
				notes = append(notes, fmt.Sprintf("stripped invalid evidence %s:%d: file not found at head_sha", cleanPath, ev.StartLine))
				continue
			}
			if ev.StartLine > lineCount {
				notes = append(notes, fmt.Sprintf("stripped invalid evidence %s:%d: start_line exceeds file length %d", cleanPath, ev.StartLine, lineCount))
				continue
			}
			if ev.EndLine > 0 && ev.EndLine > lineCount {
				ev.EndLine = lineCount
			}
		}
		if ev.EndLine > 0 && ev.EndLine < ev.StartLine {
			ev.EndLine = ev.StartLine
		}
		ev.Path = cleanPath
		valid = append(valid, ev)
	}
	if len(valid) == 0 {
		return nil, notes
	}
	return valid, notes
}

// capMissingBoundaryTests limits missing_boundary_test findings to maxCount
// while keeping all other findings untouched. When capping occurs, the highest
// severity boundary tests are retained (preserving original relative order).
func capMissingBoundaryTests(findings []ReviewFinding, maxCount int) ([]ReviewFinding, int) {
	if len(findings) == 0 {
		return nil, 0
	}
	if maxCount < 0 {
		maxCount = 0
	}

	var boundaryIdx []int
	for i, f := range findings {
		if normalizeFindingKind(f.FindingKind) == FindingKindMissingBoundaryTest {
			boundaryIdx = append(boundaryIdx, i)
		}
	}
	if len(boundaryIdx) <= maxCount {
		return findings, 0
	}

	// Sort candidate boundary test indices by severity descending, then original order.
	sort.SliceStable(boundaryIdx, func(i, j int) bool {
		ri := SeverityRank(findings[boundaryIdx[i]].Severity)
		rj := SeverityRank(findings[boundaryIdx[j]].Severity)
		if ri != rj {
			return ri > rj
		}
		return boundaryIdx[i] < boundaryIdx[j]
	})

	keep := make(map[int]struct{}, maxCount)
	for i := 0; i < maxCount; i++ {
		keep[boundaryIdx[i]] = struct{}{}
	}
	dropped := len(boundaryIdx) - maxCount

	out := make([]ReviewFinding, 0, len(findings)-dropped)
	for i, f := range findings {
		if normalizeFindingKind(f.FindingKind) == FindingKindMissingBoundaryTest {
			if _, ok := keep[i]; !ok {
				continue
			}
		}
		out = append(out, f)
	}
	return out, dropped
}
