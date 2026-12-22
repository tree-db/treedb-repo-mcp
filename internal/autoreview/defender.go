package autoreview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

const (
	// GuardMemoryKindInvariant is the evergreen TreeDB memory kind used for
	// upstream code guards/preconditions discovered by Pass 3 Defender.
	GuardMemoryKindInvariant = "invariant"

	maxPromptCandidateFindingsBytes = 20 * 1024
)

// DefenderVerdict classifies the Pass 3 Adversarial Static Defender verdict
// for one candidate finding produced by Pass 2.
type DefenderVerdict string

const (
	DefenderVerdictUpholdVerifiedStatic DefenderVerdict = "UPHOLD_VERIFIED_STATIC"
	DefenderVerdictUpholdInferred       DefenderVerdict = "UPHOLD_INFERRED"
	DefenderVerdictDisproved            DefenderVerdict = "DISPROVED"
)

// GuardMemoryCandidate is a structured invariant candidate emitted when Pass 3
// disproves a draft finding using a real upstream guard or precondition.
type GuardMemoryCandidate struct {
	Kind            string   `json:"kind"`
	Repo            string   `json:"repo"`
	Title           string   `json:"title"`
	Body            string   `json:"body"`
	LinkedPaths     []string `json:"linked_paths,omitempty"`
	LinkedSymbols   []string `json:"linked_symbols,omitempty"`
	LinkedCommitSHA string   `json:"linked_commit_sha,omitempty"`
}

// GuardMemoryWriter persists guard memory candidates produced by Pass 3.
// Implementations must be safe for concurrent use by review workers.
type GuardMemoryWriter interface {
	WriteGuardMemory(ctx context.Context, cand GuardMemoryCandidate) error
}

// GuardMemoryWriterFunc adapts a function to GuardMemoryWriter.
type GuardMemoryWriterFunc func(ctx context.Context, cand GuardMemoryCandidate) error

// WriteGuardMemory calls f(ctx, cand).
func (f GuardMemoryWriterFunc) WriteGuardMemory(ctx context.Context, cand GuardMemoryCandidate) error {
	return f(ctx, cand)
}

// DefenderFindingVerdict records the Pass 3 defense verdict for one candidate
// finding referenced by 0-based index into Pass2.Findings.
type DefenderFindingVerdict struct {
	FindingIndex    int                   `json:"finding_index"`
	Verdict         DefenderVerdict       `json:"verdict"`
	Reason          string                `json:"reason,omitempty"`
	CIRedundant     bool                  `json:"ci_redundant,omitempty"`
	CounterEvidence []EvidenceRef         `json:"counter_evidence,omitempty"`
	GuardCandidate  *GuardMemoryCandidate `json:"guard_candidate,omitempty"`
}

// DefenderOutput is the structured verdict payload produced by Pass 3.
type DefenderOutput struct {
	Summary  string                   `json:"summary,omitempty"`
	Verdicts []DefenderFindingVerdict `json:"verdicts"`
}

type reviewModeContextKey struct{}

// WithReviewMode attaches an effective per-run review mode override
// ("dry_run", "shadow", or "comment") to ctx so Pass 3 Defender honors
// PRCandidate.Mode overrides when retain_defender_guards is unset.
func WithReviewMode(ctx context.Context, mode string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, reviewModeContextKey{}, strings.ToLower(strings.TrimSpace(mode)))
}

// ReviewModeFromContext extracts a per-run review mode override from ctx.
func ReviewModeFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	mode, ok := ctx.Value(reviewModeContextKey{}).(string)
	return mode, ok && mode != ""
}

// DefaultDefender implements Pass3Defender using EffectivePassConfig(3),
// enforcing read-only adversarial static verification and optional fail-open
// guard memory persistence for disproved findings.
type DefaultDefender struct {
	Config        config.AutoReviewConfig
	SkillPrompt   string
	MCPBaseURL    string
	Timeout       time.Duration
	RunnerFactory PassRunnerFactory
	GuardWriter   GuardMemoryWriter
	TraceStore    *traces.TraceStore
	Logf          func(string, ...any)
}

// Defend executes Pass 3 Adversarial Static Defense against req.Pass2.Findings.
// When len(req.Pass2.Findings) == 0, it returns immediately with 0 LLM calls
// and 0 tokens consumed.
func (d *DefaultDefender) Defend(ctx context.Context, req Pass3DefendRequest) (Pass3DefendResult, error) {
	if d == nil {
		return Pass3DefendResult{}, errors.New("autoreview: nil DefaultDefender")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(req.Pass2.Findings) == 0 {
		rep := req.Pass2
		if rep.SchemaVersion == 0 {
			rep.SchemaVersion = 2
		}
		return Pass3DefendResult{Report: rep}, nil
	}

	passCfg := req.PassConfig
	if strings.TrimSpace(passCfg.Runner) == "" {
		passCfg = d.Config.EffectivePassConfig(3)
	}
	prompt := BuildPass3Prompt(d.SkillPrompt, req)

	rawRes, err := invokePassRunner(
		ctx,
		d.Config,
		d.SkillPrompt,
		d.MCPBaseURL,
		d.Timeout,
		d.RunnerFactory,
		d.TraceStore,
		d.Logf,
		3,
		passCfg,
		req.ReviewRequest,
		prompt,
	)
	if err != nil {
		return Pass3DefendResult{
			provider:       rawRes.provider,
			usedPi:         rawRes.usedPi,
			tracePersisted: rawRes.tracePersisted,
		}, err
	}

	parsed, err := ParseDefenderOutput([]byte(rawRes.rawText))
	if err != nil {
		return Pass3DefendResult{
			provider:       rawRes.provider,
			usedPi:         rawRes.usedPi,
			tracePersisted: rawRes.tracePersisted,
		}, fmt.Errorf("parse pass3 defender output: %w", err)
	}

	retainGuards := d.effectiveRetainGuards(ctx)
	defendedReport := ApplyDefenderVerdicts(ctx, req, parsed, d.GuardWriter, retainGuards, d.Logf)

	return Pass3DefendResult{
		Report:         defendedReport,
		InputTokens:    rawRes.inputTokens,
		OutputTokens:   rawRes.outputTokens,
		DurationMs:     rawRes.durationMs,
		Runner:         rawRes.runner,
		Model:          rawRes.model,
		RawOutput:      rawRes.rawText,
		provider:       rawRes.provider,
		usedPi:         rawRes.usedPi,
		tracePersisted: rawRes.tracePersisted,
	}, nil
}

func (d *DefaultDefender) effectiveRetainGuards(ctx context.Context) bool {
	if d.Config.RetainDefenderGuards != nil {
		return *d.Config.RetainDefenderGuards
	}
	if mode, ok := ReviewModeFromContext(ctx); ok {
		return mode != config.AutoReviewModeDryRun
	}
	return d.Config.EffectiveRetainDefenderGuards()
}

// RunDefenderPass runs Pass 3 defense directly with an explicit Runner,
// GuardMemoryWriter, and retainGuards setting. When len(req.Pass2.Findings) == 0,
// it skips the runner completely (0 LLM calls, 0 tokens).
func RunDefenderPass(
	ctx context.Context,
	req Pass3DefendRequest,
	cfg config.AutoReviewConfig,
	skillPrompt string,
	runner Runner,
	guardWriter GuardMemoryWriter,
	retainGuards bool,
	logf func(string, ...any),
) (Pass3DefendResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(req.Pass2.Findings) == 0 {
		rep := req.Pass2
		if rep.SchemaVersion == 0 {
			rep.SchemaVersion = 2
		}
		return Pass3DefendResult{Report: rep}, nil
	}
	r := retainGuards
	cfg.RetainDefenderGuards = &r
	def := &DefaultDefender{
		Config:      cfg,
		SkillPrompt: skillPrompt,
		GuardWriter: guardWriter,
		Logf:        logf,
	}
	if runner != nil {
		def.RunnerFactory = func(int, config.PassConfig) Runner {
			return runner
		}
	}
	return def.Defend(ctx, req)
}

// ApplyDefenderVerdicts applies parsed Pass 3 verdicts to req.Pass2, enforcing
// epistemic labels, dropping DISPROVED findings with suppression telemetry
// notes, and optionally persisting GuardMemoryCandidate records in fail-open mode.
func ApplyDefenderVerdicts(
	ctx context.Context,
	req Pass3DefendRequest,
	out DefenderOutput,
	guardWriter GuardMemoryWriter,
	retainGuards bool,
	logf func(string, ...any),
) ReviewReportV2 {
	report := req.Pass2
	if report.SchemaVersion == 0 {
		report.SchemaVersion = 2
	}
	if s := strings.TrimSpace(out.Summary); s != "" {
		report.Summary = s
	}
	report.DiagnosticNotes = append([]string(nil), req.Pass2.DiagnosticNotes...)

	n := len(req.Pass2.Findings)
	byIdx := make(map[int]DefenderFindingVerdict, len(out.Verdicts))
	for _, v := range out.Verdicts {
		if v.FindingIndex < 0 || v.FindingIndex >= n {
			appendUniqueNotes(&report.DiagnosticNotes, []string{
				fmt.Sprintf("pass3 defender ignored out-of-range finding_index %d (max %d)", v.FindingIndex, n-1),
			})
			continue
		}
		if _, dup := byIdx[v.FindingIndex]; dup {
			appendUniqueNotes(&report.DiagnosticNotes, []string{
				fmt.Sprintf("pass3 defender ignored duplicate verdict for finding_index %d", v.FindingIndex),
			})
			continue
		}
		byIdx[v.FindingIndex] = v
	}

	var (
		kept           = make([]ReviewFinding, 0, n)
		upheldVerified int
		upheldInferred int
		disprovedCount int
		ciRedundant    int
		guardsRetained int
		missingCount   int
	)

	for i, f := range req.Pass2.Findings {
		v, ok := byIdx[i]
		if !ok {
			f.Epistemic = EpistemicInferred
			kept = append(kept, f)
			missingCount++
			appendUniqueNotes(&report.DiagnosticNotes, []string{
				fmt.Sprintf("pass3 defender omitted verdict for finding #%d (%s); kept as inferred", i, f.Title),
			})
			continue
		}

		switch v.Verdict {
		case DefenderVerdictUpholdVerifiedStatic:
			f.Epistemic = EpistemicVerifiedStatic
			kept = append(kept, f)
			upheldVerified++
		case DefenderVerdictUpholdInferred:
			f.Epistemic = EpistemicInferred
			kept = append(kept, f)
			upheldInferred++
		case DefenderVerdictDisproved:
			disprovedCount++
			reason := strings.TrimSpace(v.Reason)
			if reason == "" {
				reason = "counter-evidence found at head_sha"
			}
			var note string
			if v.CIRedundant {
				ciRedundant++
				note = fmt.Sprintf("pass3 defender suppressed finding #%d (%s) as DISPROVED (ci_redundant): %s", i, f.Title, reason)
			} else {
				note = fmt.Sprintf("pass3 defender suppressed finding #%d (%s) as DISPROVED: %s", i, f.Title, reason)
			}
			appendUniqueNotes(&report.DiagnosticNotes, []string{note})

			if retainGuards && guardWriter != nil && v.GuardCandidate != nil {
				if cand, ok := normalizeGuardMemoryCandidate(*v.GuardCandidate, req.ReviewRequest.Repo, req.ReviewRequest.HeadSHA); ok {
					if err := guardWriter.WriteGuardMemory(ctx, cand); err != nil {
						errNote := fmt.Sprintf("pass3 defender guard memory write failed (fail-open) for %q: %v", cand.Title, err)
						appendUniqueNotes(&report.DiagnosticNotes, []string{errNote})
						if logf != nil {
							logf("autoreview: %s", errNote)
						}
					} else {
						guardsRetained++
					}
				}
			}
		default:
			f.Epistemic = EpistemicInferred
			kept = append(kept, f)
			missingCount++
		}
	}

	report.Findings = kept
	telemetry := fmt.Sprintf(
		"pass3 defender telemetry: upheld_verified=%d upheld_inferred=%d disproved=%d ci_redundant=%d guards_retained=%d missing_verdict=%d",
		upheldVerified, upheldInferred, disprovedCount, ciRedundant, guardsRetained, missingCount,
	)
	appendUniqueNotes(&report.DiagnosticNotes, []string{telemetry})
	return report
}

func normalizeGuardMemoryCandidate(raw GuardMemoryCandidate, defaultRepo, defaultHeadSHA string) (GuardMemoryCandidate, bool) {
	cand := GuardMemoryCandidate{
		Kind:            GuardMemoryKindInvariant,
		Repo:            strings.TrimSpace(raw.Repo),
		Title:           strings.TrimSpace(raw.Title),
		Body:            strings.TrimSpace(raw.Body),
		LinkedSymbols:   trimNonEmptyStrings(raw.LinkedSymbols),
		LinkedCommitSHA: strings.ToLower(strings.TrimSpace(raw.LinkedCommitSHA)),
	}
	if cand.Repo == "" {
		cand.Repo = strings.TrimSpace(defaultRepo)
	}
	if cand.LinkedCommitSHA == "" {
		cand.LinkedCommitSHA = strings.ToLower(strings.TrimSpace(defaultHeadSHA))
	}
	if cand.Title == "" && cand.Body == "" {
		return GuardMemoryCandidate{}, false
	}
	if cand.Title == "" {
		cand.Title = cand.Body
	}
	for _, p := range raw.LinkedPaths {
		if clean, ok := validateCitedPath(p); ok {
			cand.LinkedPaths = append(cand.LinkedPaths, clean)
		}
	}
	return cand, true
}

func sanitizeCandidateFindingsContent(s string) string {
	s = sanitizePass1Content(s)
	repl := strings.NewReplacer(
		"</candidate_findings>", "&lt;/candidate_findings&gt;",
		"<candidate_findings>", "&lt;candidate_findings&gt;",
	)
	return repl.Replace(s)
}

type indexedDefenderFinding struct {
	FindingIndex int              `json:"finding_index"`
	Path         string           `json:"path"`
	Line         int              `json:"line"`
	EndLine      int              `json:"end_line,omitempty"`
	Severity     string           `json:"severity"`
	Category     string           `json:"category"`
	FindingKind  string           `json:"finding_kind,omitempty"`
	Epistemic    string           `json:"epistemic,omitempty"`
	BlastRadius  string           `json:"blast_radius,omitempty"`
	Title        string           `json:"title"`
	Body         string           `json:"body"`
	Evidence     []EvidenceRef    `json:"evidence,omitempty"`
	TestSpec     *MissingTestSpec `json:"test_spec,omitempty"`
}

func formatCandidateFindingsSection(findings []ReviewFinding) string {
	items := make([]indexedDefenderFinding, len(findings))
	for i, f := range findings {
		items[i] = indexedDefenderFinding{
			FindingIndex: i,
			Path:         f.Path,
			Line:         f.Line,
			EndLine:      f.EndLine,
			Severity:     f.Severity,
			Category:     f.Category,
			FindingKind:  f.FindingKind,
			Epistemic:    f.Epistemic,
			BlastRadius:  f.BlastRadius,
			Title:        f.Title,
			Body:         f.Body,
			Evidence:     f.Evidence,
			TestSpec:     f.TestSpec,
		}
	}
	raw, err := jsoncodec.MarshalIndent(items, "", "  ")
	if err != nil {
		return "[]"
	}
	text := sanitizeCandidateFindingsContent(string(raw))
	out, _ := truncateUTF8StringWithNote(text, maxPromptCandidateFindingsBytes, "\n[candidate findings truncated]")
	return out
}

// BuildPass3Prompt constructs the Pass 3 Adversarial Static Defender prompt
// bounded strictly to DefaultMaxPromptBytes, keeping all untrusted PR text and
// candidate finding text inside explicit sanitized delimiters.
func BuildPass3Prompt(skillPrompt string, req Pass3DefendRequest) string {
	const instructions = `Act as an Adversarial Static Defender verifying Pass 2's candidate findings read-only (ZERO test execution — do NOT run go test, pytest, cargo test, npm test, or any test runner).

For each candidate finding in <candidate_findings> below, actively try to disprove it using TreeDB MCP tools pinned to ref=head_sha (code_graph, get_file_context, find_symbol, and review_context):
1. Code reachability: check whether an upstream lock, precondition, or state check makes the alleged failure impossible.
2. Test coverage: for missing_test_predicted_fail and missing_boundary_test findings, verify whether an untouched test file already covers the exact scenario.
3. CI redundancy: suppress findings that merely duplicate PR-gated checks reported by review_context ci_gates (set ci_redundant: true).

Return exactly one verdict per finding_index:
- UPHOLD_VERIFIED_STATIC: evidence chain verified statically at head_sha (keep with epistemic="verified_static").
- UPHOLD_INFERRED: plausible, not disproved statically (keep with epistemic="inferred").
- DISPROVED: concrete counter-evidence or CI redundancy found (drop from final output). When disproved by a real upstream code guard or invariant, include guard_candidate (kind="invariant", linked_paths, linked_symbols, concise title/body).`

	const outputSchema = `## Required Output Schema (Pass 3 Defender)
Return ONLY a single valid JSON object (no markdown commentary outside JSON) with this exact schema:
{
  "summary": "Optional concise post-defense summary.",
  "verdicts": [
    {
      "finding_index": 0,
      "verdict": "UPHOLD_VERIFIED_STATIC|UPHOLD_INFERRED|DISPROVED",
      "reason": "Concrete static evidence or counter-evidence at head_sha.",
      "ci_redundant": false,
      "counter_evidence": [
        {"path": "relative/path/to/guard.go", "start_line": 10, "end_line": 20, "layer": "guard", "role": "precondition"}
      ],
      "guard_candidate": {
        "kind": "invariant",
        "title": "Concise guard invariant title",
        "body": "Concise statement of the upstream guard or invariant.",
        "linked_paths": ["relative/path/to/guard.go"],
        "linked_symbols": ["GuardFunc"]
      }
    }
  ]
}
`
	pass1Section := ""
	if len(req.Pass1.ChangeLayers) > 0 || len(req.Pass1.ClaimLedger) > 0 || len(req.Pass1.PRCIBlindSpots) > 0 {
		pass1Section = formatPass1Section(req.Pass1)
	}
	candidateSection := formatCandidateFindingsSection(req.Pass2.Findings)
	return buildBoundedPromptWithSections(
		skillPrompt,
		"Pass 3: Adversarial Static Defender",
		instructions,
		"",
		pass1Section,
		candidateSection,
		outputSchema,
		req.ReviewRequest,
	)
}

// ParseDefenderOutput decodes a Pass 3 Defender JSON payload (direct JSON,
// fenced markdown JSON, or JSON embedded in prose) using buger/jsonparser via
// internal/jsoncodec exclusively.
func ParseDefenderOutput(raw []byte) (DefenderOutput, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return DefenderOutput{}, errors.New("empty pass3 defender output")
	}

	payload := trimmed
	if !jsoncodec.Valid(payload) || payload[0] != '{' {
		cand, ok := extractPass1JSONObject(trimmed)
		if !ok {
			return DefenderOutput{}, errors.New("pass3 defender output contained no valid JSON object")
		}
		payload = cand
	}

	var (
		out         DefenderOutput
		scratch     []byte
		hasVerdicts bool
	)
	err := jsoncodec.DecodeObject(payload, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "summary":
			out.Summary, fErr = jsoncodec.String(val, dt, &scratch)
		case "verdicts":
			if dt != jsonparser.Array {
				return fmt.Errorf("expected verdicts array, got %s", dt)
			}
			hasVerdicts = true
			var verdicts []DefenderFindingVerdict
			fErr = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
				if edt != jsonparser.Object {
					return fmt.Errorf("expected verdict object, got %s", edt)
				}
				var v DefenderFindingVerdict
				if vErr := decodeDefenderVerdictJSON(elem, &v); vErr != nil {
					return vErr
				}
				verdicts = append(verdicts, v)
				return nil
			})
			if fErr == nil {
				out.Verdicts = verdicts
			}
		}
		return fErr
	})
	if err != nil {
		return DefenderOutput{}, err
	}
	if !hasVerdicts {
		return DefenderOutput{}, errors.New(`pass3 defender JSON object must include "verdicts" (array)`)
	}
	out.Summary = strings.TrimSpace(out.Summary)
	return out, nil
}

func decodeDefenderVerdictJSON(data []byte, out *DefenderFindingVerdict) error {
	var (
		scratch    []byte
		rawVerdict string
		hasIndex   bool
	)
	err := jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "finding_index":
			hasIndex = true
			out.FindingIndex, fErr = jsoncodec.Int(val, dt)
		case "verdict":
			rawVerdict, fErr = jsoncodec.String(val, dt, &scratch)
		case "reason":
			out.Reason, fErr = jsoncodec.String(val, dt, &scratch)
		case "ci_redundant":
			out.CIRedundant, fErr = jsoncodec.Bool(val, dt)
		case "counter_evidence":
			if dt == jsonparser.Null {
				out.CounterEvidence = nil
			} else if dt == jsonparser.Array {
				var refs []EvidenceRef
				fErr = jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
					if edt != jsonparser.Object {
						return fmt.Errorf("expected counter_evidence object, got %s", edt)
					}
					var ref EvidenceRef
					if rErr := decodeEvidenceRefJSON(elem, &ref); rErr != nil {
						return rErr
					}
					refs = append(refs, normalizeEvidenceRef(ref))
					return nil
				})
				if fErr == nil {
					out.CounterEvidence = refs
				}
			} else {
				fErr = fmt.Errorf("expected counter_evidence array, got %s", dt)
			}
		case "guard_candidate":
			if dt == jsonparser.Null {
				out.GuardCandidate = nil
			} else if dt == jsonparser.Object {
				var gc GuardMemoryCandidate
				fErr = decodeGuardMemoryCandidateJSON(val, &gc)
				if fErr == nil {
					out.GuardCandidate = &gc
				}
			} else {
				fErr = fmt.Errorf("expected guard_candidate object, got %s", dt)
			}
		}
		return fErr
	})
	if err != nil {
		return err
	}
	if !hasIndex {
		return errors.New("defender verdict missing required finding_index")
	}
	normVerdict := DefenderVerdict(strings.ToUpper(strings.TrimSpace(rawVerdict)))
	switch normVerdict {
	case DefenderVerdictUpholdVerifiedStatic, DefenderVerdictUpholdInferred, DefenderVerdictDisproved:
		out.Verdict = normVerdict
	default:
		return fmt.Errorf("invalid defender verdict %q (supported: %q, %q, %q)", rawVerdict, DefenderVerdictUpholdVerifiedStatic, DefenderVerdictUpholdInferred, DefenderVerdictDisproved)
	}
	out.Reason = strings.TrimSpace(out.Reason)
	return nil
}

func decodeGuardMemoryCandidateJSON(data []byte, out *GuardMemoryCandidate) error {
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "kind":
			out.Kind, fErr = jsoncodec.String(val, dt, &scratch)
		case "repo":
			out.Repo, fErr = jsoncodec.String(val, dt, &scratch)
		case "title":
			out.Title, fErr = jsoncodec.String(val, dt, &scratch)
		case "body":
			out.Body, fErr = jsoncodec.String(val, dt, &scratch)
		case "linked_paths":
			out.LinkedPaths, fErr = jsoncodec.StringSlice(val, dt, &scratch)
		case "linked_symbols":
			out.LinkedSymbols, fErr = jsoncodec.StringSlice(val, dt, &scratch)
		case "linked_commit_sha":
			out.LinkedCommitSHA, fErr = jsoncodec.String(val, dt, &scratch)
		}
		return fErr
	})
}
