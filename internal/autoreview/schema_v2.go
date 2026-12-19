package autoreview

import (
	"bytes"
	"errors"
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

// ReviewReportV2 is the Schema v2 structured review output produced by single-
// or multi-pass review runs and consumed by FormatReviewComment / GitHubPoster.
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

// normalizeEpistemic returns the canonical Schema v2 epistemic tag, defaulting
// empty or unrecognized values to EpistemicInferred.
func normalizeEpistemic(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case EpistemicVerifiedStatic:
		return EpistemicVerifiedStatic
	case EpistemicInferred:
		return EpistemicInferred
	default:
		return EpistemicInferred
	}
}

// normalizeBlastRadius returns the canonical Schema v2 blast_radius tag, or ""
// if empty or unrecognized.
func normalizeBlastRadius(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case BlastRadiusLocal:
		return BlastRadiusLocal
	case BlastRadiusSubsystem:
		return BlastRadiusSubsystem
	case BlastRadiusDatabaseWide:
		return BlastRadiusDatabaseWide
	case BlastRadiusPublicAPI:
		return BlastRadiusPublicAPI
	default:
		return ""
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

func decodeClaimAuditItemJSON(data []byte, out *ClaimAuditItem) error {
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "claim":
			out.Claim, err = jsoncodec.String(val, dt, &scratch)
		case "status":
			out.Status, err = jsoncodec.String(val, dt, &scratch)
		case "detail":
			out.Detail, err = jsoncodec.String(val, dt, &scratch)
		case "evidence":
			if dt == jsonparser.Null {
				out.Evidence = nil
			} else if dt == jsonparser.Array {
				var refs []EvidenceRef
				err = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
					if edt != jsonparser.Object {
						return fmt.Errorf("expected evidence object, got %s", edt)
					}
					var ref EvidenceRef
					if rErr := decodeEvidenceRefJSON(elem, &ref); rErr != nil {
						return rErr
					}
					refs = append(refs, ref)
					return nil
				})
				if err == nil {
					out.Evidence = refs
				}
			} else {
				err = fmt.Errorf("expected claim evidence array, got %s", dt)
			}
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

// ParseReviewOutputV2 decodes either a Schema v1 or Schema v2 JSON review
// payload using github.com/buger/jsonparser (via internal/jsoncodec).
// V1 payloads (summary + flat findings) parse cleanly with finding_kind
// defaulting to "defect" and epistemic defaulting to "inferred".
func ParseReviewOutputV2(data []byte) (ReviewReportV2, error) {
	trimmed := bytes.TrimSpace(data)
	if !jsoncodec.Valid(trimmed) || len(trimmed) == 0 || trimmed[0] != '{' {
		return ReviewReportV2{}, errors.New("review payload is not a valid JSON object")
	}

	var (
		out              ReviewReportV2
		scratch          []byte
		hasSummary       bool
		hasFindingsArray bool
		hasV2Fields      bool
	)

	err := jsoncodec.DecodeObject(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "schema_version":
			if dt == jsonparser.Null {
				return nil
			}
			out.SchemaVersion, fErr = jsoncodec.Int(val, dt)
			if out.SchemaVersion >= 2 {
				hasV2Fields = true
			}
		case "summary":
			if dt != jsonparser.String {
				return fmt.Errorf("expected summary string, got %s", dt)
			}
			hasSummary = true
			out.Summary, fErr = jsoncodec.String(val, dt, &scratch)
		case "why_it_matters":
			hasV2Fields = true
			out.WhyItMatters, fErr = jsoncodec.String(val, dt, &scratch)
		case "operational_recovery_impact":
			hasV2Fields = true
			out.OperationalRecoveryImpact, fErr = jsoncodec.String(val, dt, &scratch)
		case "claim_audit":
			hasV2Fields = true
			if dt == jsonparser.Null {
				out.ClaimAudit = nil
			} else if dt == jsonparser.Array {
				var claims []ClaimAuditItem
				fErr = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
					if edt != jsonparser.Object {
						return fmt.Errorf("expected claim_audit object, got %s", edt)
					}
					var item ClaimAuditItem
					if cErr := decodeClaimAuditItemJSON(elem, &item); cErr != nil {
						return cErr
					}
					item.Claim = strings.TrimSpace(item.Claim)
					item.Status = strings.ToLower(strings.TrimSpace(item.Status))
					item.Detail = strings.TrimSpace(item.Detail)
					for i := range item.Evidence {
						item.Evidence[i] = normalizeEvidenceRef(item.Evidence[i])
					}
					claims = append(claims, item)
					return nil
				})
				if fErr == nil {
					out.ClaimAudit = claims
				}
			} else {
				fErr = fmt.Errorf("expected claim_audit array, got %s", dt)
			}
		case "pr_ci_blind_spots":
			hasV2Fields = true
			var items []string
			items, fErr = jsoncodec.StringSlice(val, dt, &scratch)
			if fErr == nil {
				out.PRCIBlindSpots = trimNonEmptyStrings(items)
			}
		case "checked_boundaries":
			hasV2Fields = true
			var items []string
			items, fErr = jsoncodec.StringSlice(val, dt, &scratch)
			if fErr == nil {
				out.CheckedBoundaries = trimNonEmptyStrings(items)
			}
		case "diagnostic_notes":
			hasV2Fields = true
			var items []string
			items, fErr = jsoncodec.StringSlice(val, dt, &scratch)
			if fErr == nil {
				out.DiagnosticNotes = trimNonEmptyStrings(items)
			}
		case "findings":
			if dt != jsonparser.Array {
				return fmt.Errorf("expected findings array, got %s", dt)
			}
			hasFindingsArray = true
			var findings []ReviewFinding
			fErr = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
				if edt != jsonparser.Object {
					return fmt.Errorf("expected finding object, got %s", edt)
				}
				var f ReviewFinding
				if err := decodeReviewFindingJSON(elem, &f); err != nil {
					return err
				}
				if f.FindingKind != "" || f.Epistemic != "" || f.BlastRadius != "" || len(f.Evidence) > 0 || f.TestSpec != nil {
					hasV2Fields = true
				}
				f.Path = strings.TrimSpace(f.Path)
				f.Title = strings.TrimSpace(f.Title)
				f.Body = strings.TrimSpace(f.Body)
				f.Category = strings.TrimSpace(f.Category)
				f.Suggestion = strings.TrimSpace(f.Suggestion)
				f.Severity = normalizeFindingSeverity(f.Severity)
				f.FindingKind = normalizeFindingKind(f.FindingKind)
				f.Epistemic = normalizeEpistemic(f.Epistemic)
				f.BlastRadius = normalizeBlastRadius(f.BlastRadius)
				for i := range f.Evidence {
					f.Evidence[i] = normalizeEvidenceRef(f.Evidence[i])
				}
				f.TestSpec = normalizeMissingTestSpec(f.TestSpec)
				findings = append(findings, f)
				return nil
			})
			if fErr == nil {
				out.Findings = findings
			}
		}
		return fErr
	})
	if err != nil {
		return ReviewReportV2{}, err
	}
	if !hasSummary || !hasFindingsArray {
		return ReviewReportV2{}, errors.New(`review JSON object must include both "summary" (string) and "findings" (array)`)
	}

	out.Summary = strings.TrimSpace(out.Summary)
	out.WhyItMatters = strings.TrimSpace(out.WhyItMatters)
	out.OperationalRecoveryImpact = strings.TrimSpace(out.OperationalRecoveryImpact)
	if out.SchemaVersion == 0 {
		if hasV2Fields {
			out.SchemaVersion = 2
		} else {
			out.SchemaVersion = 1
		}
	}
	return out, nil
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

// GroundEvidenceRefsFromLineCounts validates evidence hops against a map of
// repo-relative file paths to 1-based line counts at head_sha.
func GroundEvidenceRefsFromLineCounts(evidence []EvidenceRef, fileLineCounts map[string]int) ([]EvidenceRef, []string) {
	normalized := make(map[string]int, len(fileLineCounts))
	for k, v := range fileLineCounts {
		if clean, ok := validateCitedPath(k); ok {
			normalized[clean] = v
		}
	}
	return GroundEvidenceRefs(evidence, func(relPath string) (int, bool) {
		lc, ok := normalized[relPath]
		return lc, ok
	})
}

// GroundFindingEvidence validates and strips invalid evidence hops from a copy
// of findings, returning updated findings and diagnostic notes.
func GroundFindingEvidence(findings []ReviewFinding, lookup FileLineCountLookup) ([]ReviewFinding, []string) {
	if len(findings) == 0 {
		return nil, nil
	}
	out := make([]ReviewFinding, len(findings))
	var notes []string
	for i, f := range findings {
		if len(f.Evidence) > 0 {
			valid, fNotes := GroundEvidenceRefs(f.Evidence, lookup)
			f.Evidence = valid
			notes = append(notes, fNotes...)
		}
		out[i] = f
	}
	return out, notes
}

// GroundReportEvidence validates and strips invalid evidence hops across both
// report.Findings and report.ClaimAudit, appending diagnostic notes to
// report.DiagnosticNotes and returning the newly added notes.
func GroundReportEvidence(report *ReviewReportV2, lookup FileLineCountLookup) []string {
	if report == nil {
		return nil
	}
	var notes []string
	if len(report.Findings) > 0 {
		grounded, fNotes := GroundFindingEvidence(report.Findings, lookup)
		report.Findings = grounded
		notes = append(notes, fNotes...)
	}
	for i := range report.ClaimAudit {
		if len(report.ClaimAudit[i].Evidence) > 0 {
			valid, cNotes := GroundEvidenceRefs(report.ClaimAudit[i].Evidence, lookup)
			report.ClaimAudit[i].Evidence = valid
			notes = append(notes, cNotes...)
		}
	}
	if len(notes) > 0 {
		report.DiagnosticNotes = append(report.DiagnosticNotes, notes...)
	}
	return notes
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
