package coord

import (
	"context"
	"testing"
	"time"
)

func TestComputeHostRegistryAndAutoPickSpread(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	// Register laptop (interactive bias), host185 (LAN), host171 (LAN), and an ephemeral EC2 bench host.
	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "laptop", Kind: "local", OS: "darwin", SSHTarget: "local",
		Cores: 12, MemTotalGB: 36, MaxSlots: 2, Tags: []string{"macos"},
	})
	if err != nil {
		t.Fatalf("register laptop: %v", err)
	}
	_, err = svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host185", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.185",
		Cores: 32, MemTotalGB: 128, MaxSlots: 6, Tags: []string{"linux", "bench"},
	})
	if err != nil {
		t.Fatalf("register host185: %v", err)
	}
	_, err = svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host171", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.171",
		Cores: 16, MemTotalGB: 64, MaxSlots: 4, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatalf("register host171: %v", err)
	}
	_, err = svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "ec2-bench-1", Kind: "cloud", OS: "linux", SSHTarget: "ubuntu@54.1.2.3",
		Provider: "aws", InstanceType: "c7i.4xlarge", Region: "us-west-2", HourlyCostUSD: 0.71,
		Cores: 16, MemTotalGB: 32, MaxSlots: 4, TTLSec: 3600, Tags: []string{"ec2", "bench", "linux"},
	})
	if err != nil {
		t.Fatalf("register ec2: %v", err)
	}

	// 1. Default auto_pick for go-test-race (2 slots, prefers linux) picks host185 (lowest post-slot ratio: 2/6 < 2/4),
	//    and skips cloud host because allow_cloud=false.
	r1, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-1", Workload: "go-test-race", Repo: "snissn/gomap",
	})
	if err != nil || !r1.Acquired {
		t.Fatalf("acquire r1 failed: err=%v res=%+v", err, r1)
	}
	if r1.Host.HostID != "host185" {
		t.Fatalf("expected host185, got %s (%s)", r1.Host.HostID, r1.Reason)
	}

	// 2. Second go-test-race spreads to host171 (2/4 = 0.5 vs host185 4/6 = 0.67).
	r2, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-2", Workload: "go-test-race",
	})
	if err != nil || !r2.Acquired {
		t.Fatalf("acquire r2 failed: err=%v res=%+v", err, r2)
	}
	if r2.Host.HostID != "host171" {
		t.Fatalf("expected host171, got %s (%s)", r2.Host.HostID, r2.Reason)
	}

	// 3. Exclusive bench with require_tags=["ec2"] picks ec2-bench-1.
	rBench, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-bench", Workload: "bench", RequireTags: []string{"ec2"},
	})
	if err != nil || !rBench.Acquired {
		t.Fatalf("acquire ec2 bench failed: err=%v res=%+v", err, rBench)
	}
	if rBench.Host.HostID != "ec2-bench-1" || !rBench.Lease.Exclusive {
		t.Fatalf("expected exclusive lease on ec2-bench-1, got %+v", rBench)
	}

	// 4. Second bench on ec2-bench-1 is blocked while exclusive lease is active.
	rBlocked, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "ec2-bench-1", AgentID: "agy-other", Workload: "bench",
	})
	if err != nil {
		t.Fatalf("acquire blocked unexpected err: %v", err)
	}
	if rBlocked.Acquired {
		t.Fatalf("expected second exclusive acquire on ec2-bench-1 to be rejected")
	}

	// 5. Heartbeat, Release, and Override lifecycle.
	hb, err := svc.HeartbeatComputeLease(ctx, ComputeHeartbeatInput{
		LeaseID: r1.Lease.LeaseID, AgentID: "agy-1", TTLSec: 1200,
	})
	if err != nil || !hb.Renewed || hb.Lease.TTLSec != 1200 {
		t.Fatalf("heartbeat failed: err=%v hb=%+v", err, hb)
	}
	ov, err := svc.OverrideComputeLease(ctx, ComputeOverrideInput{
		LeaseID: rBench.Lease.LeaseID, AgentID: "owner", Reason: "bench crashed",
	})
	if err != nil || !ov.Overridden || len(ov.Lease.Overrides) != 1 {
		t.Fatalf("override failed: err=%v ov=%+v", err, ov)
	}
	rel, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: r1.Lease.LeaseID, AgentID: "agy-1",
	})
	if err != nil || !rel.Released {
		t.Fatalf("release failed: err=%v rel=%+v", err, rel)
	}

	// 6. Ephemeral EC2 host expires after TTLSec.
	now = now.Add(3700 * time.Second)
	rec, err := svc.RecommendComputeHost(ctx, ComputeAcquireInput{
		Workload: "bench", RequireTags: []string{"ec2"}, AllowCloud: true,
	})
	if err != nil {
		t.Fatalf("recommend after ec2 expiry: %v", err)
	}
	if rec.Recommended != nil {
		t.Fatalf("expected expired ec2 host to be ineligible, got %+v", rec.Recommended)
	}
}

func TestComputeAgentPushedPressureAndShadowCircuitBreaker(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 4, 21, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "laptop", Kind: "local", OS: "darwin", Cores: 12, MemTotalGB: 36, MaxSlots: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", Cores: 16, MemTotalGB: 64, MaxSlots: 4, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Push critical swap pressure on host111 -> circuit breaker routes to laptop instead.
	availLow := 10.0
	_, err = svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host111", MemAvailGB: &availLow, SwapPressure: "critical", Load1: 18, ReportedBy: "agy-1", TTLSec: 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	r1, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "agy-1", Workload: "go-build",
	})
	if err != nil || !r1.Acquired || r1.Host.HostID != "laptop" {
		t.Fatalf("expected laptop when host111 is critical, got err=%v res=%+v", err, r1)
	}

	// After 61s pressure hint expires -> host111 becomes eligible again automatically.
	now = now.Add(61 * time.Second)
	// Report tight RAM (10 GB) on host111; first go-test-race (6 GB) fits, second within 20s shadow (10-6=4 < 6) is rejected!
	availTight := 10.0
	r2, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-2", Workload: "go-test-race",
		HostPressure: &ComputePressureInput{HostID: "host111", MemAvailGB: &availTight, SwapPressure: "normal"},
	})
	if err != nil || !r2.Acquired {
		t.Fatalf("expected first go-test-race on host111 to succeed, got err=%v res=%+v", err, r2)
	}
	r3, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-3", Workload: "go-test-race",
	})
	if err != nil {
		t.Fatalf("r3 err: %v", err)
	}
	if r3.Acquired {
		t.Fatalf("expected 20s shadow reservation to block second immediate go-test-race on host111")
	}

	// Drain laptop -> ineligible.
	if _, err := svc.SetComputeHostStatus(ctx, "laptop", "draining"); err != nil {
		t.Fatal(err)
	}
	rec, err := svc.RecommendComputeHost(ctx, ComputeAcquireInput{HostID: "laptop", Workload: "go-build"})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Recommended != nil {
		t.Fatalf("expected draining laptop to be ineligible")
	}
}
