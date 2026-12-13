package hub

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/tree-db/treedb-repo-mcp/internal/depresolve"
)

var (
	// ErrAttestationFailed is returned when `gh attestation verify` fails for a
	// required-attestation artifact.
	ErrAttestationFailed = errors.New("hub: attestation verification failed")

	// ErrAttestationToolMissing is returned when `gh` is not available in PATH
	// while attestation verification is required.
	ErrAttestationToolMissing = errors.New("hub: gh attestation tool not found in PATH")
)

// AttestationRequest specifies the artifact and provenance context to verify.
type AttestationRequest struct {
	ArtifactPath    string
	Repo            string
	Provenance      Provenance
	AllowUnattested bool
}

// AttestationVerifier verifies supply-chain attestations for release pack artifacts.
type AttestationVerifier interface {
	Verify(ctx context.Context, req AttestationRequest) error
}

// GHAttestationVerifier shells out to `gh attestation verify` when
// req.Provenance.AttestationRequired is true. It fails closed with
// ErrAttestationToolMissing or ErrAttestationFailed unless req.AllowUnattested
// is explicitly set to true.
type GHAttestationVerifier struct {
	// GHBinary overrides the gh executable name/path (defaults to "gh").
	GHBinary string
	// LookPath overrides exec.LookPath for testing.
	LookPath func(file string) (string, error)
	// RunCmd overrides command execution for testing.
	RunCmd func(ctx context.Context, bin string, args ...string) ([]byte, error)
}

// Verify runs `gh attestation verify <artifactPath> --repo <repo>` when
// attestation is required and AllowUnattested is false.
func (v *GHAttestationVerifier) Verify(ctx context.Context, req AttestationRequest) error {
	if !req.Provenance.AttestationRequired {
		return nil
	}
	if req.AllowUnattested {
		return nil
	}

	artifactPath := strings.TrimSpace(req.ArtifactPath)
	if artifactPath == "" {
		return fmt.Errorf("%w: empty artifact path", ErrAttestationFailed)
	}

	repo := strings.TrimSpace(req.Repo)
	if repo == "" {
		repo = strings.TrimSpace(req.Provenance.SourceRepo)
	}
	validRepo, err := depresolve.ValidateGitHubRepo(repo)
	if err != nil {
		return fmt.Errorf("%w: invalid repo %q: %v", ErrAttestationFailed, repo, err)
	}

	bin := "gh"
	if v != nil && strings.TrimSpace(v.GHBinary) != "" {
		bin = strings.TrimSpace(v.GHBinary)
	}

	lookPath := exec.LookPath
	if v != nil && v.LookPath != nil {
		lookPath = v.LookPath
	}
	resolvedBin, err := lookPath(bin)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrAttestationToolMissing, err)
	}

	runCmd := defaultRunAttestationCmd
	if v != nil && v.RunCmd != nil {
		runCmd = v.RunCmd
	}
	out, err := runCmd(ctx, resolvedBin, "attestation", "verify", artifactPath, "--repo", validRepo)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%w: %v: %s", ErrAttestationFailed, err, msg)
		}
		return fmt.Errorf("%w: %v", ErrAttestationFailed, err)
	}
	return nil
}

func defaultRunAttestationCmd(ctx context.Context, bin string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, bin, args...).CombinedOutput()
}
