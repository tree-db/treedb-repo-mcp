package autoreview

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
)

func TestWorkerRemediationDispatch_PreservesOriginalVerifiedSeverity(t *testing.T) {
	cases := []struct {
		name           string
		minSeverity    string
		severity       string
		wantPosted     int
		wantPostedSev  string
		wantBlocking   bool
		wantDispatched bool
	}{
		{
			name:           "empty severity blocks marker without auto-dispatch",
			minSeverity:    "medium",
			severity:       "",
			wantPosted:     1,
			wantPostedSev:  "high",
			wantBlocking:   true,
			wantDispatched: false,
		},
		{
			name:           "unrecognized severity blocks marker without auto-dispatch",
			minSeverity:    "medium",
			severity:       "urgent",
			wantPosted:     1,
			wantPostedSev:  "high",
			wantBlocking:   true,
			wantDispatched: false,
		},
		{
			name:           "explicit high severity blocks marker and dispatches",
			minSeverity:    "medium",
			severity:       "high",
			wantPosted:     1,
			wantPostedSev:  "high",
			wantBlocking:   true,
			wantDispatched: true,
		},
		{
			name:           "explicit critical severity blocks marker and dispatches",
			minSeverity:    "medium",
			severity:       "critical",
			wantPosted:     1,
			wantPostedSev:  "critical",
			wantBlocking:   true,
			wantDispatched: true,
		},
		{
			name:           "explicit high filtered out by minSeverity critical does not dispatch",
			minSeverity:    "critical",
			severity:       "high",
			wantPosted:     0,
			wantBlocking:   false,
			wantDispatched: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			store, err := Open(tmp)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = store.Close() }()

			repoDir := initRemediationTestRepo(t, tmp, "", "")
			realBase, realHead := remediationRepoSHAs(t, repoDir)

			var dispatchedReqs []RemediationDispatchRequest
			disp := RemediationDispatcherFunc(func(_ context.Context, req RemediationDispatchRequest) error {
				dispatchedReqs = append(dispatchedReqs, req)
				return nil
			})
			poster := &remediationCapturePoster{}
			runner := fakeRunnerFunc(func(_ context.Context, _ ReviewRequest) (ReviewOutput, error) {
				return ReviewOutput{
					Summary: "review summary",
					Findings: []ReviewFinding{
						{
							Path:        "internal/store/claim.go",
							Line:        2,
							Severity:    tc.severity,
							FindingKind: FindingKindDefect,
							Title:       "Lock missing",
							Body:        "Missing mutex",
						},
					},
				}, nil
			})
			mgr, err := NewManager(ManagerConfig{
				Store: store,
				Config: config.AutoReviewConfig{
					Enabled:     true,
					Allowlist:   []string{"snissn/*"},
					Mode:        config.AutoReviewModeComment,
					MinSeverity: tc.minSeverity,
				},
				RepoDirResolver:       func(_ context.Context, _ string) (string, error) { return repoDir, nil },
				Runner:                runner,
				Poster:                poster,
				RemediationDispatcher: disp,
				RemediationRecipient:  "worker-1104",
			})
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}

			rec, err := mgr.RunOnce(context.Background(), PRCandidate{
				Repo:     "snissn/treedb-repo-mcp",
				PRNumber: 101,
				BaseSHA:  realBase,
				HeadSHA:  realHead,
				Mode:     config.AutoReviewModeComment,
			})
			if err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			if len(poster.reqs) != 1 {
				t.Fatalf("poster reqs = %d, want 1", len(poster.reqs))
			}
			if got := len(poster.reqs[0].Findings); got != tc.wantPosted {
				t.Fatalf("posted findings = %d, want %d", got, tc.wantPosted)
			}
			if tc.wantPosted > 0 && poster.reqs[0].Findings[0].Severity != tc.wantPostedSev {
				t.Fatalf("posted severity = %q, want %q", poster.reqs[0].Findings[0].Severity, tc.wantPostedSev)
			}
			if tc.wantBlocking && !strings.Contains(rec.ReportMarkdown, `"blocking_findings":1`) {
				t.Fatalf("expected review marker to report blocking_findings=1, got:\n%s", rec.ReportMarkdown)
			}
			if !tc.wantBlocking && strings.Contains(rec.ReportMarkdown, `"blocking":true`) {
				t.Fatalf("expected review marker not to report blocking=true, got:\n%s", rec.ReportMarkdown)
			}
			if tc.wantDispatched && len(dispatchedReqs) != 1 {
				t.Fatalf("expected 1 remediation dispatch, got %d", len(dispatchedReqs))
			}
			if !tc.wantDispatched && len(dispatchedReqs) != 0 {
				t.Fatalf("expected 0 remediation dispatches, got %d", len(dispatchedReqs))
			}
			if tc.wantDispatched {
				var pkt RemediationPacket
				if err := json.Unmarshal([]byte(dispatchedReqs[0].Body), &pkt); err != nil {
					t.Fatalf("unmarshal remediation packet: %v", err)
				}
				if len(pkt.Findings) != 1 || pkt.Findings[0].Severity != tc.severity {
					t.Fatalf("unexpected dispatched findings: %+v", pkt.Findings)
				}
			}
		})
	}
}
