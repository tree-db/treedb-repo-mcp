package coord

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseLinuxProcPressure(t *testing.T) {
	t.Run("normal_low_swap", func(t *testing.T) {
		raw := `1.42 0.85 0.60 2/412 19384
MemAvailable:   50331648 kB
SwapTotal:       8388608 kB
SwapFree:        8000000 kB
`
		got, err := parseLinuxProcPressure(raw)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got.Load1 != 1.42 {
			t.Fatalf("load1: got %.2f want 1.42", got.Load1)
		}
		if got.MemAvailGB == nil || *got.MemAvailGB != 48.0 {
			t.Fatalf("mem_avail_gb: got %v want 48.0", got.MemAvailGB)
		}
		if got.SwapPressure != "normal" {
			t.Fatalf("swap_pressure: got %q want normal", got.SwapPressure)
		}
	})

	t.Run("normal_no_swap", func(t *testing.T) {
		raw := `0.25 0.20 0.15 1/100 42
MemTotal:       67108864 kB
MemFree:        10485760 kB
MemAvailable:   33554432 kB
SwapTotal:             0 kB
SwapFree:              0 kB
`
		got, err := parseLinuxProcPressure(raw)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got.Load1 != 0.25 || got.MemAvailGB == nil || *got.MemAvailGB != 32.0 || got.SwapPressure != "normal" {
			t.Fatalf("unexpected parsed result: %+v", got)
		}
	})

	t.Run("warn_swap_by_percent", func(t *testing.T) {
		// 30% of 4GB swap used = 1.2GB (< 2GB), still warn because >= 25%.
		raw := `3.50 2.00 1.00 4/200 99
MemAvailable:   16777216 kB
SwapTotal:       4194304 kB
SwapFree:        2936012 kB
`
		got, err := parseLinuxProcPressure(raw)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got.SwapPressure != "warn" {
			t.Fatalf("swap_pressure: got %q want warn", got.SwapPressure)
		}
	})

	t.Run("warn_swap_by_gb_with_low_mem", func(t *testing.T) {
		// 2.5GB of 32GB swap used (~7.8% < 25%) + MemAvailable=6GB (< 10GB) -> warn.
		raw := `2.10 1.90 1.50 2/200 99
MemAvailable:    6291456 kB
SwapTotal:      33554432 kB
SwapFree:       30932992 kB
`
		got, err := parseLinuxProcPressure(raw)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got.SwapPressure != "warn" {
			t.Fatalf("swap_pressure: got %q want warn", got.SwapPressure)
		}
	})

	t.Run("critical_swap_by_percent", func(t *testing.T) {
		// 70% of 4GB swap used = 2.8GB -> critical because >= 60%.
		raw := `12.50 10.00 8.00 8/300 99
MemAvailable:    4194304 kB
SwapTotal:       4194304 kB
SwapFree:        1258291 kB
`
		got, err := parseLinuxProcPressure(raw)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got.SwapPressure != "critical" {
			t.Fatalf("swap_pressure: got %q want critical", got.SwapPressure)
		}
	})

	t.Run("critical_swap_by_gb_with_low_mem", func(t *testing.T) {
		// 7GB of 32GB swap used (~21.9%) + MemAvailable=5GB (< 8GB) -> critical.
		raw := `6.00 5.00 4.00 4/300 99
MemAvailable:    5242880 kB
SwapTotal:      33554432 kB
SwapFree:       26214400 kB
`
		got, err := parseLinuxProcPressure(raw)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got.SwapPressure != "critical" {
			t.Fatalf("swap_pressure: got %q want critical", got.SwapPressure)
		}
	})

	t.Run("normal_host185_large_swap_plenty_mem_avail", func(t *testing.T) {
		// Regression test for host185: 14 GiB / 161 GiB swap (~8.7%) with 20.9 GiB MemAvailable -> normal.
		raw := `1.85 1.50 1.20 2/512 4242
MemAvailable:   21915238 kB
SwapTotal:     168820736 kB
SwapFree:      154140672 kB
`
		got, err := parseLinuxProcPressure(raw)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got.SwapPressure != "normal" {
			t.Fatalf("swap_pressure: got %q want normal (host185 large swap with 20.9GB MemAvailable)", got.SwapPressure)
		}
		if got.MemAvailGB == nil || *got.MemAvailGB < 20.0 || *got.MemAvailGB > 21.5 {
			t.Fatalf("mem_avail_gb: got %v want ~20.9", got.MemAvailGB)
		}
	})

	t.Run("malformed", func(t *testing.T) {
		for _, bad := range []string{
			"",
			"   \n\t\n",
			"ssh: connect to host 192.168.0.171 port 22: Connection refused",
			"MemAvailable: notanumber kB",
		} {
			if _, err := parseLinuxProcPressure(bad); err == nil {
				t.Fatalf("expected error for malformed input %q", bad)
			}
		}
	})
}

func TestShouldProbeComputeHostAndLocalMatch(t *testing.T) {
	id := localHostIdentity{
		goos:      "linux",
		hostnames: map[string]struct{}{"host185": {}, "host185.lan": {}},
		ips:       map[string]struct{}{"192.168.0.185": {}, "127.0.0.1": {}},
	}

	cases := []struct {
		name      string
		st        ComputeHostStatus
		wantProbe bool
		wantLocal bool
	}{
		{
			name:      "lan_local_ip_uses_proc",
			st:        ComputeHostStatus{Host: ComputeHostRecord{HostID: "host185", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.185", Status: "active"}},
			wantProbe: true, wantLocal: true,
		},
		{
			name:      "lan_remote_uses_ssh",
			st:        ComputeHostStatus{Host: ComputeHostRecord{HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111", Status: "active"}},
			wantProbe: true, wantLocal: false,
		},
		{
			name:      "cloud_skipped",
			st:        ComputeHostStatus{Host: ComputeHostRecord{HostID: "ec2-1", Kind: "cloud", OS: "linux", SSHTarget: "ubuntu@54.1.2.3", Status: "active"}},
			wantProbe: false, wantLocal: false,
		},
		{
			name:      "darwin_local_skipped",
			st:        ComputeHostStatus{Host: ComputeHostRecord{HostID: "laptop", Kind: "local", OS: "darwin", SSHTarget: "local", Status: "active"}},
			wantProbe: false, wantLocal: false,
		},
		{
			name:      "offline_skipped",
			st:        ComputeHostStatus{Host: ComputeHostRecord{HostID: "host171", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.171", Status: "offline"}},
			wantProbe: false, wantLocal: false,
		},
		{
			name:      "empty_ssh_target_skipped",
			st:        ComputeHostStatus{Host: ComputeHostRecord{HostID: "host999", Kind: "lan", OS: "linux", SSHTarget: "", Status: "active"}},
			wantProbe: false, wantLocal: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotProbe, gotLocal := shouldProbeComputeHost(tc.st, id)
			if gotProbe != tc.wantProbe || gotLocal != tc.wantLocal {
				t.Fatalf("got (probe=%v, local=%v), want (probe=%v, local=%v)", gotProbe, gotLocal, tc.wantProbe, tc.wantLocal)
			}
		})
	}
}

func TestStartComputePressureProberPeriodicUpdates(t *testing.T) {
	ctx := context.Background()
	svc, closeFn := openTestCoord(t)
	defer closeFn()

	_, err := svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host111", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.111",
		Cores: 16, MemTotalGB: 64, MaxSlots: 4, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "host171", Kind: "lan", OS: "linux", SSHTarget: "mikers@192.168.0.171",
		Cores: 16, MemTotalGB: 64, MaxSlots: 4, Tags: []string{"linux"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.RegisterComputeHost(ctx, RegisterComputeHostInput{
		HostID: "ec2-1", Kind: "cloud", OS: "linux", SSHTarget: "ubuntu@54.1.2.3",
		Cores: 16, MemTotalGB: 32, MaxSlots: 4, TTLSec: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}

	var probes111 atomic.Int32
	var probesCloud atomic.Int32
	var logMu sync.Mutex
	var logLines int

	probeCtx, cancel := context.WithCancel(ctx)
	wait := StartComputePressureProber(probeCtx, svc, ComputeProberConfig{
		Interval:    25 * time.Millisecond,
		PressureTTL: 60 * time.Second,
		SSHTimeout:  time.Second,
		Logf: func(format string, args ...any) {
			logMu.Lock()
			logLines++
			logMu.Unlock()
		},
		ProbeFn: func(_ context.Context, host ComputeHostRecord) (ComputePressureInput, error) {
			switch host.HostID {
			case "host111":
				n := probes111.Add(1)
				mem := 42.5
				return ComputePressureInput{
					MemAvailGB:   &mem,
					SwapPressure: "none",
					Load1:        float64(n) * 0.5,
				}, nil
			case "host171":
				return ComputePressureInput{}, errors.New("simulated transient ssh timeout")
			case "ec2-1":
				probesCloud.Add(1)
				return ComputePressureInput{}, nil
			default:
				return ComputePressureInput{}, errors.New("unexpected host")
			}
		},
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if probes111.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	cancel()
	wait()

	if probes111.Load() < 2 {
		t.Fatalf("expected at least 2 periodic probes for host111, got %d", probes111.Load())
	}
	if probesCloud.Load() != 0 {
		t.Fatalf("expected cloud host to be skipped, got %d probes", probesCloud.Load())
	}

	snap, err := svc.ComputePoolSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var st111 *ComputeHostStatus
	for i := range snap.Hosts {
		if snap.Hosts[i].Host.HostID == "host111" {
			st111 = &snap.Hosts[i]
		}
	}
	if st111 == nil || st111.Pressure == nil {
		t.Fatalf("expected host111 pressure to be populated in ComputePoolSnapshot, got %+v", st111)
	}
	if st111.Pressure.ReportedBy != "daemon-prober" {
		t.Fatalf("expected reported_by=daemon-prober, got %q", st111.Pressure.ReportedBy)
	}
	if st111.Pressure.SwapPressure != "normal" {
		t.Fatalf("expected normalized swap_pressure=normal, got %q", st111.Pressure.SwapPressure)
	}
	if st111.Pressure.MemAvailGB != 42.5 || st111.Pressure.Load1 <= 0 {
		t.Fatalf("unexpected host111 pressure snapshot: %+v", st111.Pressure)
	}

	// Transient failures on host171 should only log once on state transition (no log spam).
	logMu.Lock()
	gotLogs := logLines
	logMu.Unlock()
	if gotLogs != 1 {
		t.Fatalf("expected exactly 1 state-transition error log for host171, got %d", gotLogs)
	}
}
