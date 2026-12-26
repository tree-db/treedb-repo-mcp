package coord

import (
	"context"
	"fmt"
	"strings"
	"sync"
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

func TestComputeCPUOverloadGateUncappedRatioAndUnleasedWarnings(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host185", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.185",
		Cores: 16, MemTotalGB: 128, MaxSlots: 6, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 64, MaxSlots: 4, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Load1/Cores >= 1.25 (20/16 = 1.25x) marks host185 overloaded, ineligible, and skipped by auto_pick.
	memOK := 80.0
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host185", MemAvailGB: &memOK, SwapPressure: "normal", Load1: 20.0, ReportedBy: "daemon-prober", TTLSec: 60,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host111", MemAvailGB: &memOK, SwapPressure: "normal", Load1: 4.0, ReportedBy: "daemon-prober", TTLSec: 60,
	}); err != nil {
		t.Fatal(err)
	}

	rec, err := svc.RecommendComputeHost(ctx, ComputeAcquireInput{AutoPick: true, Workload: "go-test-race"})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Recommended == nil || rec.Recommended.Host.HostID != "host111" {
		t.Fatalf("expected host111 to be recommended when host185 is CPU overloaded, got %+v", rec)
	}
	var st185 *ComputeHostStatus
	for i := range rec.Candidates {
		if rec.Candidates[i].Host.HostID == "host185" {
			st185 = &rec.Candidates[i]
		}
	}
	if st185 == nil {
		t.Fatal("host185 missing from candidates")
	}
	if st185.EffectiveState != "overloaded" {
		t.Fatalf("expected host185 effective_state=overloaded, got %q", st185.EffectiveState)
	}
	if st185.Eligible {
		t.Fatalf("expected host185 eligible=false when loadRatio>=1.25")
	}
	if !strings.Contains(st185.SkipReason, "cpu_load=20.00/16 (1.25x)") {
		t.Fatalf("unexpected skip_reason: %q", st185.SkipReason)
	}
	// 0 active leases with high CPU load triggers UnleasedLoadWarning.
	if !strings.Contains(st185.UnleasedLoadWarning, "high CPU load (20.00/16 = 1.25x) with 0 active leases (0 stale)") {
		t.Fatalf("unexpected unleased_load_warning: %q", st185.UnleasedLoadWarning)
	}

	// Force: true still allows acquiring on CPU-overloaded host.
	forced, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host185", AgentID: "agy-force", Workload: "go-build", Force: true,
	})
	if err != nil || !forced.Acquired || forced.Host.HostID != "host185" {
		t.Fatalf("expected Force:true acquire on overloaded host185 to succeed, got err=%v res=%+v", err, forced)
	}

	// 2. Uncapped loadRatio ordering: 56/16 = 3.5x must score higher (worse) than 32/16 = 2.0x.
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host185", MemAvailGB: &memOK, SwapPressure: "normal", Load1: 56.0, ReportedBy: "daemon-prober", TTLSec: 60,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host111", MemAvailGB: &memOK, SwapPressure: "normal", Load1: 32.0, ReportedBy: "daemon-prober", TTLSec: 60,
	}); err != nil {
		t.Fatal(err)
	}
	forcedRec, err := svc.RecommendComputeHost(ctx, ComputeAcquireInput{
		AutoPick: true, Workload: "go-build", Force: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if forcedRec.Recommended == nil || forcedRec.Recommended.Host.HostID != "host111" {
		t.Fatalf("expected host111 (2.0x) to beat host185 (3.5x) with uncapped loadRatio, got %+v", forcedRec)
	}
	var score185, score111 float64
	for _, c := range forcedRec.Candidates {
		if c.Host.HostID == "host185" {
			score185 = c.Score
		}
		if c.Host.HostID == "host111" {
			score111 = c.Score
		}
	}
	if score185 <= score111 || score185 < 3.0 {
		t.Fatalf("expected uncapped loadRatio score185 (%.3f) > score111 (%.3f) and >= 3.0", score185, score111)
	}

	// 3. Stale lease + active lease + CPU overload (>= 1.25x) triggers stale-lease orphaned-process warning.
	// Let forced lease on host185 become stale, then acquire a fresh active lease on host185 with Force:true.
	now = now.Add(DefaultComputeLeaseTTLSec*time.Second + 10*time.Second)
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host185", MemAvailGB: &memOK, SwapPressure: "normal", Load1: 24.0, ReportedBy: "daemon-prober", TTLSec: 60,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host185", AgentID: "agy-active", Workload: "go-build", Force: true,
	}); err != nil {
		t.Fatal(err)
	}
	snap, err := svc.ComputePoolSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var snap185 *ComputeHostStatus
	for i := range snap.Hosts {
		if snap.Hosts[i].Host.HostID == "host185" {
			snap185 = &snap.Hosts[i]
		}
	}
	if snap185 == nil {
		t.Fatal("host185 missing from pool snapshot")
	}
	if snap185.UsedSlots == 0 || len(snap185.StaleLeases) != 1 {
		t.Fatalf("expected used_slots>0 and 1 stale lease, got used=%d stale=%d", snap185.UsedSlots, len(snap185.StaleLeases))
	}
	if !strings.Contains(snap185.UnleasedLoadWarning, "CPU overloaded (24.00/16 = 1.50x) with 1 stale lease(s) — possible orphaned process") {
		t.Fatalf("expected stale-lease overload warning, got %q", snap185.UnleasedLoadWarning)
	}
}

func TestComputeLocalLeastPreferredAndMultiHostSelectors(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 15, 19, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	// Register local laptop with low explicit InteractiveBias (0.25) plus three LAN hosts.
	lowBias := 0.25
	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "laptop", Kind: "local", OS: "darwin", SSHTarget: "local",
		Cores: 8, MemTotalGB: 16, MaxSlots: 1, InteractiveBias: &lowBias,
		Tags: []string{"apple-silicon", "interactive", "macos"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 29, MaxSlots: 4, Tags: []string{"bench", "fast-nvme", "gpu", "linux"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host171", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.171",
		Cores: 10, MemTotalGB: 30, MaxSlots: 3, Tags: []string{"bench", "fast-nvme", "gpu", "linux"},
	}); err != nil {
		t.Fatal(err)
	}
	bias185 := 0.15
	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host185", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.185",
		Cores: 12, MemTotalGB: 31, MaxSlots: 2, InteractiveBias: &bias185,
		Tags: []string{"bench", "fast-nvme", "gpu", "linux"},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Even when host185 has high (but non-overloaded) load1/cores = 1.15 and 1/2 slots used,
	//    and host111/host171 are excluded, local laptop STILL ranks strictly below host185.
	memOK := 20.0
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host185", MemAvailGB: &memOK, SwapPressure: "normal", Load1: 13.8, ReportedBy: "daemon-prober", TTLSec: 60,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host185", AgentID: "agy-185-1", Workload: "go-build", Slots: 1,
	}); err != nil {
		t.Fatal(err)
	}
	rec, err := svc.RecommendComputeHost(ctx, ComputeAcquireInput{
		AutoPick: true, Workload: "go-build", ExcludeHosts: []string{"host111", "host171"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Recommended == nil || rec.Recommended.Host.HostID != "host185" {
		t.Fatalf("expected loaded host185 to still beat local laptop, got %+v", rec)
	}
	var laptopScore, h185Score float64
	for _, c := range rec.Candidates {
		switch c.Host.HostID {
		case "laptop":
			laptopScore = c.Score
		case "host185":
			h185Score = c.Score
		}
	}
	if laptopScore < defaultLocalBias || laptopScore <= h185Score {
		t.Fatalf("expected laptop score (%.3f) >= %.1f and > host185 (%.3f)", laptopScore, defaultLocalBias, h185Score)
	}

	// 2. host_ids allowlist ("any of [host171, host185]") picks host171 without requiring auto_pick=true,
	//    and marks host111/laptop ineligible with skip_reason.
	resAllow, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostIDs: []string{"host171", "host185"}, AgentID: "agy-allow", Workload: "go-build",
	})
	if err != nil || !resAllow.Acquired || resAllow.Host == nil || resAllow.Host.HostID != "host171" {
		t.Fatalf("expected host_ids acquire to pick host171, got err=%v res=%+v", err, resAllow)
	}

	// 3. exclude_hosts=["laptop"] prevents falling back to laptop when all LAN hosts are excluded/full.
	resNoLaptop, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, ExcludeHosts: []string{"host111", "host171", "host185", "laptop"},
		AgentID: "agy-nolaptop", Workload: "go-build",
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resNoLaptop.Acquired {
		t.Fatalf("expected no host acquired when all hosts excluded, got %+v", resNoLaptop)
	}

	// 4. require_any_tags matches hosts having ANY listed tag (e.g. ["macos", "nonexistent"] -> laptop).
	recAny, err := svc.RecommendComputeHost(ctx, ComputeAcquireInput{
		AutoPick: true, Workload: "go-build", RequireAnyTags: []string{"macos", "nonexistent"},
	})
	if err != nil || recAny.Recommended == nil || recAny.Recommended.Host.HostID != "laptop" {
		t.Fatalf("expected require_any_tags=[macos,nonexistent] to select laptop, got err=%v rec=%+v", err, recAny)
	}

	// 5. Validation rejects conflicting host_id vs host_ids or fully-excluded host_ids.
	if _, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", HostIDs: []string{"host171", "host185"}, AgentID: "agy-bad",
	}); err == nil || !strings.Contains(err.Error(), "not in host_ids") {
		t.Fatalf("expected conflict error for host_id vs host_ids, got %v", err)
	}
	if _, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostIDs: []string{"host111"}, ExcludeHosts: []string{"host111"}, AgentID: "agy-bad2",
	}); err == nil || !strings.Contains(err.Error(), "excluded by exclude_hosts") {
		t.Fatalf("expected excluded error for host_ids vs exclude_hosts, got %v", err)
	}
	// Blank-only host_ids must be rejected instead of degrading to unrestricted auto_pick.
	if _, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, HostIDs: []string{" ", ""}, AgentID: "agy-blank-ids",
	}); err == nil || !strings.Contains(err.Error(), "host_ids must contain at least one non-empty host ID") {
		t.Fatalf("expected blank host_ids error, got %v", err)
	}
	// Blank-only require_any_tags must NOT unlock cloud hosts when allow_cloud=false.
	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "ec2-1", Kind: "cloud", OS: "linux", Cores: 16, MemTotalGB: 32, MaxSlots: 4,
		Tags: []string{"ec2", "linux"},
	}); err != nil {
		t.Fatal(err)
	}
	recBlankAny, err := svc.RecommendComputeHost(ctx, ComputeAcquireInput{
		AutoPick:       true,
		Workload:       "bench",
		ExcludeHosts:   []string{"host111", "host171", "host185", "laptop"},
		RequireAnyTags: []string{" ", "\t"},
	})
	if err != nil {
		t.Fatalf("recommend blank require_any_tags err: %v", err)
	}
	if recBlankAny.Recommended != nil {
		t.Fatalf("expected blank require_any_tags not to unlock cloud host when allow_cloud=false, got %+v", recBlankAny.Recommended)
	}
	var ec2Skip string
	for _, c := range recBlankAny.Candidates {
		if c.Host.HostID == "ec2-1" {
			ec2Skip = c.SkipReason
		}
	}
	if !strings.Contains(ec2Skip, "cloud host requires") {
		t.Fatalf("expected ec2-1 skip_reason to cite cloud guard, got %q", ec2Skip)
	}
	// Control: allow_cloud=true with the exact same exclusive workload recommends ec2-1.
	recCloudCtrl, err := svc.RecommendComputeHost(ctx, ComputeAcquireInput{
		AutoPick:       true,
		Workload:       "bench",
		AllowCloud:     true,
		ExcludeHosts:   []string{"host111", "host171", "host185", "laptop"},
		RequireAnyTags: []string{" ", "\t"},
	})
	if err != nil || recCloudCtrl.Recommended == nil || recCloudCtrl.Recommended.Host.HostID != "ec2-1" {
		t.Fatalf("expected allow_cloud=true control to recommend ec2-1, got err=%v rec=%+v", err, recCloudCtrl)
	}

	// Strict local-last tiering: even if a LAN host has high InteractiveBias (> 5.0)
	// and caller repeats prefer_tags matching laptop, LAN still strictly beats local laptop.
	highLanBias := 8.0
	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host185", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.185",
		Cores: 12, MemTotalGB: 31, MaxSlots: 2, InteractiveBias: &highLanBias,
		Tags: []string{"bench", "fast-nvme", "gpu", "linux"},
	}); err != nil {
		t.Fatal(err)
	}
	recTier, err := svc.RecommendComputeHost(ctx, ComputeAcquireInput{
		AutoPick:     true,
		Workload:     "go-build",
		ExcludeHosts: []string{"host111", "host171"},
		PreferTags:   []string{"macos", "macos", "macos", "apple-silicon", "interactive"},
	})
	if err != nil || recTier.Recommended == nil || recTier.Recommended.Host.HostID != "host185" {
		t.Fatalf("expected LAN host185 to strictly beat local laptop regardless of bias/prefer_tags, got err=%v rec=%+v", err, recTier)
	}
}

func TestComputeGoTestUnitFastLaneDefaultsAndSafetyGuards(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 20, 7, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }

	reserve := 6.0
	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 16, MemReserveGB: &reserve, MaxSlots: 2, Tags: []string{"linux"},
	}); err != nil {
		t.Fatalf("register host111: %v", err)
	}

	// 1. Verify workload defaults (slots=1, est_mem_gb=2, default ttl=300s, non-exclusive, 20m affirm armed).
	u1, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "unit-1", Workload: "go-test-unit",
	})
	if err != nil || !u1.Acquired || u1.Lease == nil {
		t.Fatalf("acquire go-test-unit u1 failed: err=%v res=%+v", err, u1)
	}
	if u1.Lease.Slots != 1 || u1.Lease.EstMemGB != 2.0 || u1.Lease.TTLSec != DefaultComputeUnitLeaseTTLSec || u1.Lease.Exclusive {
		t.Fatalf("unexpected go-test-unit defaults: %+v", u1.Lease)
	}
	if u1.Lease.NextAffirmAt != now.Unix()+DefaultComputeAffirmIntervalSec {
		t.Fatalf("expected 20m affirm timer armed for go-test-unit, got next_affirm_at=%d want=%d",
			u1.Lease.NextAffirmAt, now.Unix()+DefaultComputeAffirmIntervalSec)
	}

	// 2. A 2-slot go-test-race cannot fit (1/2 used), so it queues at pos 1.
	qRace, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "race-1", Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || !qRace.Queued || qRace.QueuePosition != 1 {
		t.Fatalf("expected go-test-race queued at pos 1, got err=%v res=%+v", err, qRace)
	}

	// 3. Another 1-slot go-test-unit IS admitted into the free 1-slot gap while go-test-race waits.
	u2, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "unit-2", Workload: "go-test-unit",
	})
	if err != nil || !u2.Acquired || u2.Lease == nil {
		t.Fatalf("expected go-test-unit admitted into free 1-slot gap, got err=%v res=%+v", err, u2)
	}
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: u2.Lease.LeaseID, AgentID: "unit-2"}); err != nil {
		t.Fatal(err)
	}

	// 4. Dynamic mem_reserve_gb still blocks go-test-unit (reserve=6 + need=2 = 8 > avail=7.5).
	lowAvail := 7.5
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host111", MemAvailGB: &lowAvail, SwapPressure: "normal", Load1: 1.0, TTLSec: 60,
	}); err != nil {
		t.Fatal(err)
	}
	blockedMem, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "unit-mem", Workload: "go-test-unit",
	})
	if err != nil || blockedMem.Acquired {
		t.Fatalf("expected go-test-unit blocked by mem_reserve_gb pressure, got err=%v res=%+v", err, blockedMem)
	}
	if !strings.Contains(blockedMem.Reason, "mem_avail=") {
		t.Fatalf("expected mem_avail reason, got %q", blockedMem.Reason)
	}

	// Clear pressure; advance past DefaultComputeUnitLeaseTTLSec so race-1 hits anti-starvation cap.
	now = now.Add(DefaultComputeUnitLeaseTTLSec * time.Second)
	okAvail := 16.0
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host111", MemAvailGB: &okAvail, SwapPressure: "normal", Load1: 1.0, TTLSec: 60,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.HeartbeatComputeLease(ctx, ComputeHeartbeatInput{LeaseID: u1.Lease.LeaseID, AgentID: "unit-1"}); err != nil {
		t.Fatal(err)
	}
	blockedStarve, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "unit-starve", Workload: "go-test-unit",
	})
	if err != nil || blockedStarve.Acquired || !strings.Contains(blockedStarve.Reason, "draining for queued multi-slot waiter race-1") {
		t.Fatalf("expected anti-starvation guard after 5m wait, got err=%v res=%+v", err, blockedStarve)
	}

	// Cancel race-1 and release u1 so host111 is free.
	if _, err := svc.CancelComputeWait(ctx, ComputeCancelWaitInput{WaiterID: qRace.Waiter.WaiterID, AgentID: "race-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: u1.Lease.LeaseID, AgentID: "unit-1"}); err != nil {
		t.Fatal(err)
	}

	// 5. Exclusive active lease blocks go-test-unit.
	excl, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "bench-holder", Workload: "bench",
	})
	if err != nil || !excl.Acquired {
		t.Fatalf("acquire exclusive bench failed: err=%v res=%+v", err, excl)
	}
	blockedExcl, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "unit-excl", Workload: "go-test-unit",
	})
	if err != nil || blockedExcl.Acquired || !strings.Contains(blockedExcl.Reason, "exclusive lease held") {
		t.Fatalf("expected go-test-unit blocked by exclusive lease, got err=%v res=%+v", err, blockedExcl)
	}
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: excl.Lease.LeaseID, AgentID: "bench-holder"}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(25 * time.Second) // let 20s shadow reservation from bench-holder decay

	// 6. Queued exclusive waiter also blocks go-test-unit while host drains.
	h1, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "build-holder", Workload: "go-build",
	})
	if err != nil || !h1.Acquired {
		t.Fatalf("acquire build-holder failed: err=%v res=%+v", err, h1)
	}
	exclTrue := true
	qExcl, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "bench-waiter", Workload: "bench", Exclusive: &exclTrue, WaitIfBusy: true,
	})
	if err != nil || !qExcl.Queued {
		t.Fatalf("expected bench-waiter queued, got err=%v res=%+v", err, qExcl)
	}
	blockedExclWait, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "unit-drain", Workload: "go-test-unit",
	})
	if err != nil || blockedExclWait.Acquired || !strings.Contains(blockedExclWait.Reason, "draining for queued exclusive waiter bench-waiter") {
		t.Fatalf("expected go-test-unit blocked by queued exclusive waiter, got err=%v res=%+v", err, blockedExclWait)
	}

	// 7. Static mem_reserve_gb check blocks go-test-unit when reserve + 2 > mem_total.
	tightReserve := 15.0
	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host-tight", Kind: "lan", OS: "linux", Cores: 8, MemTotalGB: 16, MemReserveGB: &tightReserve, MaxSlots: 2,
	}); err != nil {
		t.Fatal(err)
	}
	blockedStaticMem, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host-tight", AgentID: "unit-static", Workload: "go-test-unit",
	})
	if err != nil || blockedStaticMem.Acquired || !strings.Contains(blockedStaticMem.Reason, "exceeds host mem_total") {
		t.Fatalf("expected go-test-unit blocked by static mem_reserve_gb, got err=%v res=%+v", err, blockedStaticMem)
	}
}

func m6Float64(v float64) *float64 { return &v }

func m6FindCandidate(t *testing.T, candidates []ComputeHostStatus, hostID string) ComputeHostStatus {
	t.Helper()
	for _, c := range candidates {
		if c.Host.HostID == hostID {
			return c
		}
	}
	t.Fatalf("candidate %q not found in %+v", hostID, candidates)
	return ComputeHostStatus{}
}

func TestAcquireComputeLease_DaemonSelfHostProtectedFromAutoPickRaceAndPrefersDedicatedLAN(t *testing.T) {
	ctx := context.Background()

	// Part A: Verify RegisterComputeHost defaults on a newly registered daemon self-host
	// (by both SSHTarget IP and HostID hostname) without explicit overrides.
	t.Run("registration_defaults_and_host_matching", func(t *testing.T) {
		var zeroID localHostIdentity
		if zeroID.matchesHost(ComputeHostRecord{HostID: "host185", SSHTarget: "localhost"}) {
			t.Fatal("expected zero localHostIdentity not to match any host")
		}
		testID := newLocalHostIdentity("linux", []string{"host185.lan"}, []string{"192.168.0.185"})
		if !testID.matchesHost(ComputeHostRecord{HostID: "box-a", SSHTarget: "mikers@192.168.0.185:22"}) {
			t.Fatal("expected matchesHost true for matching SSHTarget IP:port")
		}
		if !testID.matchesHost(ComputeHostRecord{HostID: "HOST185"}) {
			t.Fatal("expected matchesHost true for short hostname HostID")
		}
		if testID.matchesHost(ComputeHostRecord{HostID: "host111", SSHTarget: "mikers@192.168.0.111"}) {
			t.Fatal("expected matchesHost false for remote LAN host111")
		}

		svcDef, closeDef := openTestCoord(t)
		defer closeDef()
		svcDef.SetLocalHostIdentityForTest([]string{"host185.lan"}, []string{"192.168.0.185"})

		h185ByIP, err := svcDef.RegisterComputeHost(ctx, RegisterComputeHostInput{
			HostID: "daemon-box", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.185",
			Cores: 32, MemTotalGB: 128,
		})
		if err != nil {
			t.Fatalf("register daemon-box by IP: %v", err)
		}
		if h185ByIP.InteractiveBias != 2.50 || h185ByIP.MemReserveGB != 12.0 || h185ByIP.MaxSlots != 1 {
			t.Fatalf("expected self-host registration defaults (bias=2.50, reserve=12.0, max_slots=1), got %+v", h185ByIP)
		}

		h185ByHostname, err := svcDef.RegisterComputeHost(ctx, RegisterComputeHostInput{
			HostID: "host185", Kind: "lan", OS: "linux",
			Cores: 16, MemTotalGB: 64,
		})
		if err != nil {
			t.Fatalf("register host185 by hostname: %v", err)
		}
		if h185ByHostname.InteractiveBias != 2.50 || h185ByHostname.MemReserveGB != 12.0 || h185ByHostname.MaxSlots != 1 {
			t.Fatalf("expected hostname-matched self-host registration defaults, got %+v", h185ByHostname)
		}

		h111, err := svcDef.RegisterComputeHost(ctx, RegisterComputeHostInput{
			HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
			Cores: 16, MemTotalGB: 64,
		})
		if err != nil {
			t.Fatalf("register host111: %v", err)
		}
		if h111.InteractiveBias != 0 || h111.MemReserveGB != 0 || h111.MaxSlots != 6 {
			t.Fatalf("expected dedicated LAN defaults on host111 (bias=0, reserve=0, max_slots=6), got %+v", h111)
		}
	})

	// Part B: Existing persisted host185 record with legacy interactive_bias=0.15, max_slots=4
	// + dedicated host111 (interactive_bias=0.0, max_slots=4) with injected self-host 192.168.0.185.
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	svc.nowFn = func() time.Time { return now }
	svc.SetLocalHostIdentityForTest(nil, []string{"192.168.0.185"})

	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host185", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.185",
		Cores: 32, MemTotalGB: 128, MaxSlots: 4, InteractiveBias: m6Float64(0.15),
		Tags: []string{"linux", "bench"},
	}); err != nil {
		t.Fatalf("register host185: %v", err)
	}
	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 64, MaxSlots: 4, InteractiveBias: m6Float64(0.0),
		Tags: []string{"linux", "bench"},
	}); err != nil {
		t.Fatalf("register host111: %v", err)
	}

	// 1. auto_pick always picks host111 when free (both single-slot go-build and 2-slot go-test-race).
	recBuild, err := svc.RecommendComputeHost(ctx, ComputeAcquireInput{
		AutoPick: true, Workload: "go-build",
	})
	if err != nil || recBuild.Recommended == nil || recBuild.Recommended.Host.HostID != "host111" {
		t.Fatalf("expected auto_pick go-build to recommend host111 over self-host host185, got err=%v rec=%+v", err, recBuild)
	}
	c185Build := m6FindCandidate(t, recBuild.Candidates, "host185")
	c111Build := m6FindCandidate(t, recBuild.Candidates, "host111")
	if c185Build.Score < 2.50 || c185Build.Score <= c111Build.Score {
		t.Fatalf("expected host185 effective auto_pick score (%.3f) >= 2.50 and > host111 (%.3f)", c185Build.Score, c111Build.Score)
	}

	race1, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "m6-race-1", Workload: "go-test-race",
	})
	if err != nil || !race1.Acquired || race1.Host == nil || race1.Host.HostID != "host111" {
		t.Fatalf("expected first auto_pick go-test-race on host111, got err=%v res=%+v", err, race1)
	}
	now = now.Add(25 * time.Second)
	race2, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "m6-race-2", Workload: "go-test-race",
	})
	if err != nil || !race2.Acquired || race2.Host == nil || race2.Host.HostID != "host111" {
		t.Fatalf("expected second auto_pick go-test-race on host111 (4/4 slots), got err=%v res=%+v", err, race2)
	}

	// 2. When host111 is busy (4/4 used), auto_pick go-test-race with wait_if_busy=true queues
	//    for host111 rather than spilling onto host185; exclusive bench also refuses to spill.
	queuedRace, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "m6-race-waiter", Workload: "go-test-race", WaitIfBusy: true,
	})
	if err != nil || queuedRace.Acquired || !queuedRace.Queued || queuedRace.QueuePosition != 1 {
		t.Fatalf("expected auto_pick go-test-race to queue when host111 is busy rather than spilling to host185, got err=%v res=%+v", err, queuedRace)
	}
	benchQueued, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "m6-bench-waiter", Workload: "bench", WaitIfBusy: true,
	})
	if err != nil || benchQueued.Acquired || !benchQueued.Queued || benchQueued.QueuePosition != 2 {
		t.Fatalf("expected auto_pick exclusive bench to queue for host111 rather than spilling onto host185, got err=%v res=%+v", err, benchQueued)
	}

	// 3. Single-slot go-build overflow onto host185 is allowed ONLY when all dedicated LAN hosts are busy,
	//    respects effectiveMemReserveGB >= 12.0, and clamps effectiveMaxSlots <= 1.
	tightMem := 13.5 // < 12.0 self-host reserve + 2.5 go-build
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host185", MemAvailGB: &tightMem, SwapPressure: "normal", Load1: 1.0, TTLSec: 60,
	}); err != nil {
		t.Fatalf("report tight pressure on host185: %v", err)
	}
	blockedByReserve, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "m6-build-memcheck", Workload: "go-build",
	})
	if err != nil || blockedByReserve.Acquired {
		t.Fatalf("expected auto_pick go-build blocked by clamped 12GB self-host reserve, got err=%v res=%+v", err, blockedByReserve)
	}

	okMem := 32.0
	if _, err := svc.ReportComputePressure(ctx, ComputePressureInput{
		HostID: "host185", MemAvailGB: &okMem, SwapPressure: "normal", Load1: 1.0, TTLSec: 60,
	}); err != nil {
		t.Fatalf("report healthy pressure on host185: %v", err)
	}
	overflowBuild1, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "m6-build-overflow-1", Workload: "go-build",
	})
	if err != nil || !overflowBuild1.Acquired || overflowBuild1.Host == nil || overflowBuild1.Host.HostID != "host185" {
		t.Fatalf("expected single-slot go-build overflow onto host185 when host111 is full, got err=%v res=%+v", err, overflowBuild1)
	}
	now = now.Add(25 * time.Second)
	overflowBuild2, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick: true, AgentID: "m6-build-overflow-2", Workload: "go-build",
	})
	if err != nil || overflowBuild2.Acquired {
		t.Fatalf("expected second concurrent auto_pick go-build blocked by effectiveMaxSlots<=1 on host185, got err=%v res=%+v", err, overflowBuild2)
	}

	// 4. Releasing overflowBuild1 on host185 does NOT wake queued go-test-race waiter onto host185;
	//    releasing race1 on host111 DOES offer host111 to m6-race-waiter.
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: overflowBuild1.Lease.LeaseID, AgentID: "m6-build-overflow-1",
	}); err != nil {
		t.Fatalf("release overflowBuild1: %v", err)
	}
	offersOn185, err := svc.ListComputeLeases(ctx, "host185", "m6-race-waiter", "pending_ack")
	if err != nil || len(offersOn185) != 0 {
		t.Fatalf("expected 0 pending_ack offers on host185 for queued go-test-race waiter, got err=%v offers=%+v", err, offersOn185)
	}
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: race1.Lease.LeaseID, AgentID: "m6-race-1",
	}); err != nil {
		t.Fatalf("release race1: %v", err)
	}
	offersOn111, err := svc.ListComputeLeases(ctx, "host111", "m6-race-waiter", "pending_ack")
	if err != nil || len(offersOn111) != 1 {
		t.Fatalf("expected queued go-test-race waiter offered host111 on release, got err=%v offers=%+v", err, offersOn111)
	}

	// 5. Explicit host_id="host185" continues to work normally (including multi-slot go-test-race).
	explicit185, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host185", AgentID: "m6-explicit-185", Workload: "go-test-race",
	})
	if err != nil || !explicit185.Acquired || explicit185.Host == nil || explicit185.Host.HostID != "host185" || explicit185.Lease.Slots != 2 {
		t.Fatalf("expected explicit host_id=host185 go-test-race to succeed, got err=%v res=%+v", err, explicit185)
	}
}

func TestComputeLeaseReadOnlyObservesExternalWrites(t *testing.T) {
	ctx := context.Background()
	rwSvc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)
	rwSvc.SetNowFunc(func() time.Time { return now })

	if _, err := rwSvc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID:     "host111",
		Kind:       "lan",
		OS:         "linux",
		Cores:      16,
		MemTotalGB: 64,
		MaxSlots:   4,
		Tags:       []string{"linux"},
	}); err != nil {
		t.Fatalf("register host111: %v", err)
	}

	roSvc, err := OpenOnManager(rwSvc.manager, nil, true)
	if err != nil {
		t.Fatalf("OpenOnManager(readOnly): %v", err)
	}
	roSvc.SetNowFunc(func() time.Time { return now })

	// Initially 0 leases visible from readOnly.
	if leases, err := roSvc.ListComputeLeases(ctx, "host111", "", "all"); err != nil || len(leases) != 0 {
		t.Fatalf("expected 0 initial leases from readOnly, err=%v len=%d", err, len(leases))
	}

	// Acquire on RW service -> readOnly MUST immediately observe it without stale cache.
	acq, err := rwSvc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID:   "host111",
		AgentID:  "agy-rw",
		Workload: "go-build",
		TTLSec:   600,
	})
	if err != nil || !acq.Acquired {
		t.Fatalf("acquire on RW: err=%v res=%+v", err, acq)
	}

	openLeases, err := roSvc.ListComputeLeases(ctx, "host111", "", "open")
	if err != nil || len(openLeases) != 1 || openLeases[0].LeaseID != acq.Lease.LeaseID {
		t.Fatalf("readOnly failed to observe external RW acquire: err=%v leases=%+v", err, openLeases)
	}
	snap, err := roSvc.ComputePoolSnapshot(ctx)
	if err != nil || snap.ActiveLeases != 1 || snap.UsedSlots != 1 {
		t.Fatalf("readOnly ComputePoolSnapshot mismatch: err=%v snap=%+v", err, snap)
	}

	// Release on RW service -> readOnly MUST observe state="released" and 0 open leases.
	if _, err := rwSvc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: acq.Lease.LeaseID,
		AgentID: "agy-rw",
	}); err != nil {
		t.Fatalf("release on RW: %v", err)
	}
	if openAfter, err := roSvc.ListComputeLeases(ctx, "host111", "", "open"); err != nil || len(openAfter) != 0 {
		t.Fatalf("expected 0 open leases in readOnly after release, err=%v leases=%+v", err, openAfter)
	}
	allAfter, err := roSvc.ListComputeLeases(ctx, "host111", "", "all")
	if err != nil || len(allAfter) != 1 || allAfter[0].State != "released" {
		t.Fatalf("expected released lease in readOnly after release, err=%v leases=%+v", err, allAfter)
	}
}

func assertComputeLeaseNativeStateIndexMatchesStore(t *testing.T, svc *Service) {
	t.Helper()
	svc.mu.RLock()
	defer svc.mu.RUnlock()
	diskByState := make(map[string]map[string]struct{})
	if err := forEachDoc(svc.computeLeaseCol, func(_, doc []byte) error {
		var l ComputeLeaseRecord
		if err := DecodeComputeLeaseRecord(doc, &l); err != nil {
			return err
		}
		if diskByState[l.State] == nil {
			diskByState[l.State] = make(map[string]struct{})
		}
		diskByState[l.State][l.LeaseID] = struct{}{}
		return nil
	}); err != nil {
		t.Fatalf("scan computeLeaseCol: %v", err)
	}
	for _, st := range []string{"active", "pending_ack", "stale", "released", "expired"} {
		ids, ok := svc.findComputeLeaseIDsByStatesLocked(st)
		if !ok {
			t.Fatalf("expected native state index hit for state=%q", st)
		}
		want := diskByState[st]
		if len(ids) != len(want) {
			t.Fatalf("state index %q len=%d != disk len=%d", st, len(ids), len(want))
		}
		for _, id := range ids {
			if _, exists := want[string(id)]; !exists {
				t.Fatalf("state index %q returned unexpected lease %q", st, string(id))
			}
		}
	}
}

func TestComputeLeaseNativeStateIndexCoherenceAndReopen(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 26, 4, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID:     "host111",
		Kind:       "lan",
		OS:         "linux",
		Cores:      16,
		MemTotalGB: 64,
		MaxSlots:   2,
		Tags:       []string{"linux"},
	}); err != nil {
		t.Fatalf("register host111: %v", err)
	}
	assertComputeLeaseNativeStateIndexMatchesStore(t, svc)

	// 1. Acquire -> Heartbeat -> Affirm -> Release.
	acq1, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-1", Workload: "go-test-race", Slots: 2, TTLSec: 600,
	})
	if err != nil || !acq1.Acquired {
		t.Fatalf("acquire 1: err=%v res=%+v", err, acq1)
	}
	assertComputeLeaseNativeStateIndexMatchesStore(t, svc)

	now = now.Add(2 * time.Minute)
	if _, err := svc.HeartbeatComputeLease(ctx, ComputeHeartbeatInput{
		LeaseID: acq1.Lease.LeaseID, AgentID: "agy-1", TTLSec: 900,
	}); err != nil {
		t.Fatalf("heartbeat 1: %v", err)
	}
	assertComputeLeaseNativeStateIndexMatchesStore(t, svc)

	if _, err := svc.AffirmComputeLease(ctx, ComputeAffirmInput{
		LeaseID: acq1.Lease.LeaseID, AgentID: "agy-1", Reason: "steady progress",
	}); err != nil {
		t.Fatalf("affirm 1: %v", err)
	}
	assertComputeLeaseNativeStateIndexMatchesStore(t, svc)

	// Queue two waiters so releasing/declining tests pending_ack + decline + accept.
	wA, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-a", Workload: "go-test-race", Slots: 2, WaitIfBusy: true, TTLSec: 600,
	})
	if err != nil || !wA.Queued {
		t.Fatalf("queue wA: err=%v res=%+v", err, wA)
	}
	wB, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-b", Workload: "go-test-race", Slots: 2, WaitIfBusy: true, TTLSec: 600,
	})
	if err != nil || !wB.Queued {
		t.Fatalf("queue wB: err=%v res=%+v", err, wB)
	}

	// Release acq1 -> creates pending_ack offer for agy-a.
	if _, err := svc.ReleaseComputeLease(ctx, ComputeReleaseInput{
		LeaseID: acq1.Lease.LeaseID, AgentID: "agy-1",
	}); err != nil {
		t.Fatalf("release 1: %v", err)
	}
	assertComputeLeaseNativeStateIndexMatchesStore(t, svc)

	offersA, err := svc.ListComputeLeases(ctx, "host111", "agy-a", "pending_ack")
	if err != nil || len(offersA) != 1 {
		t.Fatalf("expected offer for agy-a, err=%v offers=%+v", err, offersA)
	}

	// Decline agy-a -> deletes agy-a offer and creates pending_ack offer for agy-b.
	if _, err := svc.DeclineComputeLease(ctx, ComputeDeclineInput{
		LeaseID: offersA[0].LeaseID, AgentID: "agy-a",
	}); err != nil {
		t.Fatalf("decline A: %v", err)
	}
	assertComputeLeaseNativeStateIndexMatchesStore(t, svc)

	offersB, err := svc.ListComputeLeases(ctx, "host111", "agy-b", "pending_ack")
	if err != nil || len(offersB) != 1 {
		t.Fatalf("expected offer for agy-b, err=%v offers=%+v", err, offersB)
	}

	// Accept agy-b -> transitions pending_ack -> active.
	if _, err := svc.AcceptComputeLease(ctx, ComputeAcceptInput{
		LeaseID: offersB[0].LeaseID, AgentID: "agy-b",
	}); err != nil {
		t.Fatalf("accept B: %v", err)
	}
	assertComputeLeaseNativeStateIndexMatchesStore(t, svc)

	// Override agy-b -> transitions active -> released with Overrides audit entry.
	if _, err := svc.OverrideComputeLease(ctx, ComputeOverrideInput{
		LeaseID: offersB[0].LeaseID, AgentID: "owner", Reason: "manual override",
	}); err != nil {
		t.Fatalf("override B: %v", err)
	}
	assertComputeLeaseNativeStateIndexMatchesStore(t, svc)

	// Acquire a short lease -> let it expire -> PruneStaleLeases after 25h.
	shortLease, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-short", Workload: "go-build", Slots: 1, TTLSec: 60,
	})
	if err != nil || !shortLease.Acquired {
		t.Fatalf("acquire shortLease: err=%v res=%+v", err, shortLease)
	}
	assertComputeLeaseNativeStateIndexMatchesStore(t, svc)

	// Verify hot-path reads use native TreeDB compute_leases.state index with zero full scans.
	beforeSnap := svc.stats.snapshot()
	if err := svc.AdvanceComputeWaitlist(ctx); err != nil {
		t.Fatalf("AdvanceComputeWaitlist: %v", err)
	}
	if _, err := svc.ListComputeLeases(ctx, "host111", "", "open"); err != nil {
		t.Fatalf("ListComputeLeases(open): %v", err)
	}
	if _, err := svc.ListComputeHosts(ctx); err != nil {
		t.Fatalf("ListComputeHosts: %v", err)
	}
	if _, err := svc.ComputePoolSnapshot(ctx); err != nil {
		t.Fatalf("ComputePoolSnapshot: %v", err)
	}
	afterSnap := svc.stats.snapshot()
	if afterSnap.FullScanQueries != beforeSnap.FullScanQueries {
		t.Fatalf("expected 0 full scans on hot-path compute reads, delta=%d", afterSnap.FullScanQueries-beforeSnap.FullScanQueries)
	}
	if afterSnap.PerIndexHits[ColComputeLeases+".state"] <= beforeSnap.PerIndexHits[ColComputeLeases+".state"] {
		t.Fatalf("expected compute_leases.state native index hits to increase, before=%d after=%d",
			beforeSnap.PerIndexHits[ColComputeLeases+".state"], afterSnap.PerIndexHits[ColComputeLeases+".state"])
	}

	// Advance 25h and prune stale lease -> verify index + disk agree.
	now = now.Add(25 * time.Hour)
	pruneRes, err := svc.PruneStaleLeases(ctx, 0)
	if err != nil || pruneRes.ComputeLeasesPruned != 1 {
		t.Fatalf("PruneStaleLeases: err=%v res=%+v", err, pruneRes)
	}
	assertComputeLeaseNativeStateIndexMatchesStore(t, svc)

	// Reopen a brand new Service on the same manager (simulating daemon restart).
	reopened, err := OpenOnManager(svc.manager, svc.flushFn, false)
	if err != nil {
		t.Fatalf("OpenOnManager(reopened): %v", err)
	}
	reopened.SetNowFunc(func() time.Time { return now })
	assertComputeLeaseNativeStateIndexMatchesStore(t, reopened)
}

func TestComputeLeaseConcurrentReadsMutationsAndCloneIsolation(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	now := time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	if _, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID:     "host111",
		Kind:       "lan",
		OS:         "linux",
		Cores:      16,
		MemTotalGB: 64,
		MaxSlots:   2,
		Tags:       []string{"linux", "bench"},
	}); err != nil {
		t.Fatalf("register host111: %v", err)
	}

	// 1. Verify clone isolation for WaiterMeta (including nested slices) and Overrides.
	held, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		HostID: "host111", AgentID: "agy-holder", Workload: "go-test-race", Slots: 2, TTLSec: 600,
	})
	if err != nil || !held.Acquired {
		t.Fatalf("acquire holder: err=%v res=%+v", err, held)
	}
	queued, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
		AutoPick:       true,
		HostIDs:        []string{"host111"},
		ExcludeHosts:   []string{"laptop"},
		RequireTags:    []string{"linux"},
		RequireAnyTags: []string{"bench"},
		PreferTags:     []string{"linux"},
		AgentID:        "agy-waiter",
		Workload:       "go-test-race",
		WaitIfBusy:     true,
		TTLSec:         600,
	})
	if err != nil || !queued.Queued {
		t.Fatalf("enqueue waiter: err=%v res=%+v", err, queued)
	}
	// Override holder -> produces Overrides slice AND triggers pending_ack offer with WaiterMeta for agy-waiter.
	ov, err := svc.OverrideComputeLease(ctx, ComputeOverrideInput{
		LeaseID: held.Lease.LeaseID, AgentID: "owner", Reason: "test override",
	})
	if err != nil || !ov.Overridden || len(ov.Lease.Overrides) != 1 {
		t.Fatalf("override holder: err=%v res=%+v", err, ov)
	}
	// Mutate returned Overrides slice and verify cached record is unaffected.
	ov.Lease.Overrides[0].Reason = "CORRUPTED"
	allLeases, err := svc.ListComputeLeases(ctx, "host111", "", "all")
	if err != nil {
		t.Fatalf("ListComputeLeases(all): %v", err)
	}
	for i := range allLeases {
		if allLeases[i].LeaseID == held.Lease.LeaseID {
			if len(allLeases[i].Overrides) != 1 || allLeases[i].Overrides[0].Reason != "test override" {
				t.Fatalf("override slice mutated cached entry: %+v", allLeases[i].Overrides)
			}
			allLeases[i].Overrides[0].Reason = "CORRUPTED_READ"
		}
		if allLeases[i].State == "pending_ack" {
			if allLeases[i].WaiterMeta == nil || len(allLeases[i].WaiterMeta.HostIDs) != 1 || allLeases[i].WaiterMeta.HostIDs[0] != "host111" {
				t.Fatalf("unexpected pending_ack WaiterMeta: %+v", allLeases[i].WaiterMeta)
			}
			allLeases[i].WaiterMeta.AgentID = "CORRUPTED_AGENT"
			allLeases[i].WaiterMeta.HostIDs[0] = "CORRUPTED_HOST"
			allLeases[i].WaiterMeta.ExcludeHosts[0] = "CORRUPTED_EXCL"
			allLeases[i].WaiterMeta.RequireTags[0] = "CORRUPTED_REQ"
			allLeases[i].WaiterMeta.RequireAnyTags[0] = "CORRUPTED_ANY"
			allLeases[i].WaiterMeta.PreferTags[0] = "CORRUPTED_PREF"
		}
	}
	// Re-read and verify none of the mutations leaked into cache.
	allLeases2, err := svc.ListComputeLeases(ctx, "host111", "", "all")
	if err != nil {
		t.Fatalf("ListComputeLeases(all 2): %v", err)
	}
	for _, l := range allLeases2 {
		if l.LeaseID == held.Lease.LeaseID && l.Overrides[0].Reason != "test override" {
			t.Fatalf("read mutation leaked into cached Overrides: %+v", l.Overrides)
		}
		if l.State == "pending_ack" {
			wm := l.WaiterMeta
			if wm == nil || wm.AgentID != "agy-waiter" || wm.HostIDs[0] != "host111" ||
				wm.ExcludeHosts[0] != "laptop" || wm.RequireTags[0] != "linux" ||
				wm.RequireAnyTags[0] != "bench" || wm.PreferTags[0] != "linux" {
				t.Fatalf("read mutation leaked into cached WaiterMeta: %+v", wm)
			}
		}
	}

	// Clean up pending_ack before concurrent stress.
	pending, _ := svc.ListComputeLeases(ctx, "host111", "agy-waiter", "pending_ack")
	for _, p := range pending {
		_, _ = svc.DeclineComputeLease(ctx, ComputeDeclineInput{LeaseID: p.LeaseID, AgentID: "agy-waiter"})
	}

	// 2. Concurrent RLock readers + RW mutations under -race.
	var wg sync.WaitGroup
	stopCh := make(chan struct{})
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopCh:
					return
				default:
				}
				hosts, err := svc.ListComputeHosts(ctx)
				if err == nil {
					for i := range hosts {
						for j := range hosts[i].ActiveLeases {
							if hosts[i].ActiveLeases[j].WaiterMeta != nil {
								hosts[i].ActiveLeases[j].WaiterMeta.AgentID = "mutated"
							}
						}
					}
				}
				_, _ = svc.ComputePoolSnapshot(ctx)
				_, _ = svc.ListComputeLeases(ctx, "host111", "", "open")
				_, _ = svc.ListComputeLeases(ctx, "host111", "", "all")
			}
		}()
	}

	for i := 0; i < 20; i++ {
		agent := fmt.Sprintf("agy-race-%02d", i)
		acq, err := svc.AcquireComputeLease(ctx, ComputeAcquireInput{
			HostID: "host111", AgentID: agent, Workload: "go-build", Slots: 1, TTLSec: 600,
		})
		if err != nil || !acq.Acquired {
			close(stopCh)
			wg.Wait()
			t.Fatalf("concurrent acquire %d: err=%v res=%+v", i, err, acq)
		}
		_, _ = svc.HeartbeatComputeLease(ctx, ComputeHeartbeatInput{LeaseID: acq.Lease.LeaseID, AgentID: agent})
		_, _ = svc.AffirmComputeLease(ctx, ComputeAffirmInput{LeaseID: acq.Lease.LeaseID, AgentID: agent, Reason: "progress ok"})
		_ = svc.AdvanceComputeWaitlist(ctx)
		if i%2 == 0 {
			_, _ = svc.ReleaseComputeLease(ctx, ComputeReleaseInput{LeaseID: acq.Lease.LeaseID, AgentID: agent})
		} else {
			_, _ = svc.OverrideComputeLease(ctx, ComputeOverrideInput{LeaseID: acq.Lease.LeaseID, AgentID: "owner", Reason: "override test"})
		}
		_, _ = svc.PruneStaleLeases(ctx, 0)
	}
	close(stopCh)
	wg.Wait()
}
