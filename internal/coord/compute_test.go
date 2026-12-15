package coord

import (
	"context"
	"strings"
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
