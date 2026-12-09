package okf

import "strings"

const (
	// ExtractVersion tracks the OKF extraction schema/logic version persisted
	// on RepoFileMeta so pre-OKF stores upgrade OKF files cleanly while leaving
	// unchanged non-OKF code/docs untouched (zero re-embeds).
	ExtractVersion = "v1"

	// MaxFrontmatterBytes caps the byte length of a leading YAML frontmatter block.
	MaxFrontmatterBytes = 64 * 1024

	// MaxYAMLNodes caps the total yaml.Node count visited in one frontmatter block.
	MaxYAMLNodes = 1024
)

// FileRole classifies a repository/corpus path under OKF v0.3 §3.1-§3.2.
type FileRole string

const (
	RoleExcluded           FileRole = "excluded"
	RoleAsset              FileRole = "asset"
	RoleBundleIndex        FileRole = "bundle_index"
	RoleSubIndex           FileRole = "sub_index"
	RoleLog                FileRole = "log"
	RoleConcept            FileRole = "concept"
	RoleNonConceptMarkdown FileRole = "non_concept_md"
	RoleMalformedFM        FileRole = "malformed_frontmatter"
)

// TrustTier is the consumer-computed OKF v0.3 §5.3 trust tier.
type TrustTier string

const (
	TrustUnverified       TrustTier = "unverified"
	TrustMachineConfirmed TrustTier = "machine_confirmed"
	TrustHumanReviewed    TrustTier = "human_reviewed"
)

// TrustRank returns an ordering rank (higher is more trusted) for sorting/filtering.
func TrustRank(t TrustTier) int {
	switch t {
	case TrustHumanReviewed:
		return 3
	case TrustMachineConfirmed:
		return 2
	default:
		return 1
	}
}

// FindingLevel matches upstream OKF validate.py severity levels.
const (
	LevelError   = "error"
	LevelWarning = "warning"
	LevelInfo    = "info"
)

// Finding is a structured OKF v0.3 conformance, lint, or lifecycle finding.
type Finding struct {
	Path    string `json:"path"`
	Line    int    `json:"line,omitempty"`
	Level   string `json:"level"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// EdgeKind constants for OKF v0.3 §6.4 bundle graph edges persisted in ColDocEdges.
const (
	EdgeKindLink         = "okf_link"
	EdgeKindIndexLink    = "okf_index_link"
	EdgeKindResource     = "okf_resource"
	EdgeKindSource       = "okf_source"
	EdgeKindComputation  = "okf_computation"
	EdgeKindExecutor     = "okf_executor"
	EdgeKindAttester     = "okf_attester"
	EdgeKindSupersededBy = "okf_superseded_by"
)

// IsOKFEdgeKind reports whether kind is an OKF in-bundle path edge kind.
func IsOKFEdgeKind(kind string) bool {
	return strings.HasPrefix(strings.TrimSpace(kind), "okf_")
}

// ActorTimestamp records an OKF §5.2 actor + RFC 3339 timestamp event.
type ActorTimestamp struct {
	By         string `json:"by"`
	AtRaw      string `json:"at_raw,omitempty"`
	AtUnix     int64  `json:"at_unix,omitempty"`
	AtNsec     int    `json:"at_nsec,omitempty"`
	HasValidAt bool   `json:"has_valid_at,omitempty"`
}

// SourceRef represents one entry in OKF §5.1 sources[].
type SourceRef struct {
	ID           string `json:"id,omitempty"`
	Resource     string `json:"resource"`
	Title        string `json:"title,omitempty"`
	Author       string `json:"author,omitempty"`
	UsageCount   int64  `json:"usage_count,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
}

// ParameterSpec represents one entry in OKF §10.2 parameters[].
type ParameterSpec struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Required bool   `json:"required,omitempty"`
}

// BundleInfo describes a discovered OKF bundle root.
type BundleInfo struct {
	// Root is the normalized repo-relative bundle root directory ("" for repo/corpus root).
	Root        string `json:"root"`
	OKFVersion  string `json:"okf_version,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	License     string `json:"license,omitempty"`
	Explicit    bool   `json:"explicit,omitempty"`
}

// CanonicalBundleKey returns "." when Root == "" so persisted omitempty fields
// can distinguish a root-level OKF bundle from a non-OKF file.
func (b BundleInfo) CanonicalBundleKey() string {
	if b.Root == "" {
		return "."
	}
	return b.Root
}

// AllowV02RootFallback reports whether §12.1 v0.2 bare root-relative path field
// fallback is permitted for this bundle (okf_version <= "0.2" or absent).
func (b BundleInfo) AllowV02RootFallback() bool {
	v := strings.TrimSpace(b.OKFVersion)
	if v == "" {
		return true
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return false
	}
	if parts[0] != "0" {
		return false
	}
	return parts[1] == "0" || parts[1] == "1" || parts[1] == "2"
}

// TargetKind classifies the result of ResolveInBundleTarget.
type TargetKind string

const (
	TargetEmpty    TargetKind = "empty"
	TargetExternal TargetKind = "external"
	TargetInBundle TargetKind = "in_bundle"
	TargetEscaped  TargetKind = "escaped"
)

// ResolvedTarget is the output of ResolveInBundleTarget (§6).
type ResolvedTarget struct {
	Kind              TargetKind
	RawTarget         string
	RepoRelPath       string // normalized repo-relative path when Kind == TargetInBundle
	BundleRelPath     string // normalized bundle-relative path when Kind == TargetInBundle
	Fragment          string
	IsDirectory       bool
	EscapedBundleRoot bool
}

// BundleEdge is one directed OKF §6.4 (or index.md) edge normalized to repo-relative paths.
type BundleEdge struct {
	SourcePath string `json:"source_path"`
	TargetPath string `json:"target_path"`
	Kind       string `json:"kind"`
	Line       int    `json:"line,omitempty"`
	Excerpt    string `json:"excerpt,omitempty"`
	RawTarget  string `json:"raw_target,omitempty"`
}

// ParsedDocument holds the structured OKF v0.3 parse result for one file.
type ParsedDocument struct {
	RelPath        string
	BundleRoot     string // "" for repo/corpus root
	ConceptID      string // bundle-relative path without ".md" when Role == RoleConcept
	Role           FileRole
	HasFrontmatter bool
	FrontmatterErr error
	BodyByteOffset int // exact byte offset in original raw input where Markdown body begins

	// Bundle-root index.md metadata (§8.1)
	OKFSpecVersion string
	License        string

	// Core concept metadata (§4.1)
	Type           string
	Title          string // raw frontmatter title ("" if absent)
	EffectiveTitle string // Title if non-empty, else derived from filename stem
	Description    string
	Resource       string
	Tags           []string

	// Provenance, trust, lifecycle & freshness (§5, §7)
	Sources                []SourceRef
	Generated              *ActorTimestamp
	Verified               []ActorTimestamp
	TrustTier              TrustTier
	SupersededVerification bool
	Status                 string // defaults to "stable" when absent on RoleConcept
	SupersededBy           string
	StaleAfterRaw          string
	StaleAfterUnix         int64
	HasStaleAfter          bool
	MalformedStaleAfter    bool

	// Attested Computation fields (§10)
	Runtime                   string
	Parameters                []ParameterSpec
	ComputationPath           string
	ExecutorResource          string
	ExecutorReceipt           []string
	AttesterResource          string
	HasInlineComputationFence bool
	AttestedDefined           bool

	// Per-file conformance & lint findings (excluding dynamic wall-clock stale_after info).
	Findings []Finding
}
