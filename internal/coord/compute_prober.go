package coord

import (
	"context"
	"errors"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"weak"
)

const (
	DefaultComputeProberInterval    = 20 * time.Second
	DefaultComputeProberPressureTTL = 60 * time.Second
	DefaultComputeProberSSHTimeout  = 3 * time.Second
	DefaultComputeProberConcurrency = 4
	computeProberReportedBy         = "daemon-prober"
)

// ComputeHostProbeFunc probes a single compute host and returns its pressure reading.
type ComputeHostProbeFunc func(ctx context.Context, host ComputeHostRecord) (ComputePressureInput, error)

// ComputeProberConfig configures the background compute pressure prober.
type ComputeProberConfig struct {
	Interval             time.Duration
	PressureTTL          time.Duration
	SSHTimeout           time.Duration
	MaxConcurrency       int
	UnreachableThreshold int
	Logf                 func(format string, args ...any)
	// ProbeFn optionally overrides the default Linux local/SSH probe (primarily for tests).
	ProbeFn ComputeHostProbeFunc
}

type localHostIdentity struct {
	goos      string
	hostnames map[string]struct{}
	ips       map[string]struct{}
}

func detectLocalHostIdentity() localHostIdentity {
	id := localHostIdentity{
		goos:      runtime.GOOS,
		hostnames: make(map[string]struct{}),
		ips:       make(map[string]struct{}),
	}
	if hn, err := os.Hostname(); err == nil {
		hn = strings.ToLower(strings.TrimSpace(hn))
		if hn != "" {
			id.hostnames[hn] = struct{}{}
			if short, _, ok := strings.Cut(hn, "."); ok && short != "" {
				id.hostnames[short] = struct{}{}
			}
		}
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil {
				continue
			}
			id.ips[strings.ToLower(ip.String())] = struct{}{}
		}
	}
	return id
}

func extractSSHTargetHost(sshTarget string) string {
	t := strings.TrimSpace(sshTarget)
	if t == "" {
		return ""
	}
	if _, after, ok := strings.Cut(t, "@"); ok {
		t = after
	}
	if host, _, err := net.SplitHostPort(t); err == nil {
		t = host
	}
	t = strings.TrimPrefix(t, "[")
	t = strings.TrimSuffix(t, "]")
	return strings.ToLower(strings.TrimSpace(t))
}

func (id localHostIdentity) matchesTarget(sshTarget string) bool {
	host := extractSSHTargetHost(sshTarget)
	if host == "" {
		return false
	}
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return true
	}
	if _, ok := id.ips[host]; ok {
		return true
	}
	if _, ok := id.hostnames[host]; ok {
		return true
	}
	return false
}

func (id localHostIdentity) matchesHost(h ComputeHostRecord) bool {
	if len(id.hostnames) == 0 && len(id.ips) == 0 {
		return false
	}
	if id.matchesTarget(h.SSHTarget) {
		return true
	}
	hid := normalizeHostID(h.HostID)
	if hid == "" {
		return false
	}
	if _, ok := id.hostnames[hid]; ok {
		return true
	}
	if _, ok := id.ips[hid]; ok {
		return true
	}
	return false
}

type serviceSelfHostOverride struct {
	enabled bool
	id      localHostIdentity
}

var (
	processLocalHostIdentityOnce sync.Once
	processLocalHostIdentityVal  localHostIdentity

	processIsGoTestBinaryOnce sync.Once
	processIsGoTestBinaryVal  bool

	serviceSelfHostMu sync.RWMutex
	serviceSelfHostID = make(map[weak.Pointer[Service]]serviceSelfHostOverride)
)

func cachedLocalHostIdentity() localHostIdentity {
	processLocalHostIdentityOnce.Do(func() {
		processLocalHostIdentityVal = detectLocalHostIdentity()
	})
	return processLocalHostIdentityVal
}

func isGoTestBinary() bool {
	processIsGoTestBinaryOnce.Do(func() {
		if len(os.Args) == 0 {
			return
		}
		base := strings.ToLower(filepath.Base(os.Args[0]))
		if strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe") {
			processIsGoTestBinaryVal = true
			return
		}
		for _, arg := range os.Args[1:] {
			if strings.HasPrefix(arg, "-test.") {
				processIsGoTestBinaryVal = true
				return
			}
		}
	})
	return processIsGoTestBinaryVal
}

func newLocalHostIdentity(goos string, hostnames, ips []string) localHostIdentity {
	id := localHostIdentity{
		goos:      strings.ToLower(strings.TrimSpace(goos)),
		hostnames: make(map[string]struct{}),
		ips:       make(map[string]struct{}),
	}
	addToken := func(raw string, preferIP bool) {
		tok := strings.ToLower(strings.TrimSpace(raw))
		if tok == "" {
			return
		}
		if ip := net.ParseIP(tok); ip != nil {
			id.ips[strings.ToLower(ip.String())] = struct{}{}
			return
		}
		if preferIP {
			id.ips[tok] = struct{}{}
			return
		}
		id.hostnames[tok] = struct{}{}
		if short, _, ok := strings.Cut(tok, "."); ok && short != "" {
			id.hostnames[short] = struct{}{}
		}
	}
	for _, hn := range hostnames {
		addToken(hn, false)
	}
	for _, ip := range ips {
		addToken(ip, true)
	}
	return id
}

func setServiceSelfHostOverride(s *Service, ov serviceSelfHostOverride) {
	if s == nil {
		return
	}
	wp := weak.Make(s)
	serviceSelfHostMu.Lock()
	for k := range serviceSelfHostID {
		if k.Value() == nil {
			delete(serviceSelfHostID, k)
		}
	}
	serviceSelfHostID[wp] = ov
	serviceSelfHostMu.Unlock()
}

// EnableLocalSelfHostProtection explicitly enables daemon self-host compute
// protection on s using the cached local machine hostname/IP identity.
func (s *Service) EnableLocalSelfHostProtection() {
	setServiceSelfHostOverride(s, serviceSelfHostOverride{
		enabled: true,
		id:      cachedLocalHostIdentity(),
	})
}

// SetLocalHostIdentityForTest overrides the daemon self-host identity on s for
// unit tests (passing empty slices disables self-host matching on s).
func (s *Service) SetLocalHostIdentityForTest(hostnames, ips []string) {
	id := newLocalHostIdentity("linux", hostnames, ips)
	setServiceSelfHostOverride(s, serviceSelfHostOverride{
		enabled: len(id.hostnames) > 0 || len(id.ips) > 0,
		id:      id,
	})
}

func (s *Service) localSelfHostIdentity() (localHostIdentity, bool) {
	if s == nil {
		return localHostIdentity{}, false
	}
	wp := weak.Make(s)
	serviceSelfHostMu.RLock()
	ov, ok := serviceSelfHostID[wp]
	serviceSelfHostMu.RUnlock()
	if ok {
		return ov.id, ov.enabled
	}
	if isGoTestBinary() {
		return localHostIdentity{}, false
	}
	return cachedLocalHostIdentity(), true
}

func shouldProbeComputeHost(st ComputeHostStatus, id localHostIdentity) (probe bool, useLocalProc bool) {
	h := st.Host
	if h.Status != "active" || st.EffectiveState == "expired" {
		return false, false
	}
	if h.Kind == "cloud" {
		return false, false
	}
	if h.OS != "" && !strings.EqualFold(h.OS, "linux") {
		return false, false
	}
	target := strings.TrimSpace(h.SSHTarget)
	if target == "" {
		return false, false
	}
	if strings.EqualFold(target, "local") {
		if id.goos == "linux" && h.Kind == "local" {
			return true, true
		}
		return false, false
	}
	if id.goos == "linux" && id.matchesTarget(target) {
		return true, true
	}
	return true, false
}

// parseLinuxProcPressure parses combined /proc/loadavg and /proc/meminfo text
// into a ComputePressureInput.
func parseLinuxProcPressure(raw string) (ComputePressureInput, error) {
	var (
		hasLoad1     bool
		load1        float64
		hasMemAvail  bool
		memAvailKB   float64
		hasSwapTotal bool
		swapTotalKB  float64
		hasSwapFree  bool
		swapFreeKB   float64
	)

	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.Contains(line, ":") {
			key, rest, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			fields := strings.Fields(rest)
			if len(fields) == 0 {
				continue
			}
			val, err := strconv.ParseFloat(fields[0], 64)
			if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val < 0 {
				continue
			}
			switch strings.TrimSpace(key) {
			case "MemAvailable":
				memAvailKB = val
				hasMemAvail = true
			case "SwapTotal":
				swapTotalKB = val
				hasSwapTotal = true
			case "SwapFree":
				swapFreeKB = val
				hasSwapFree = true
			}
			continue
		}

		if !hasLoad1 {
			fields := strings.Fields(line)
			if len(fields) >= 1 {
				if v, err := strconv.ParseFloat(fields[0], 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 {
					load1 = math.Round(v*100) / 100
					hasLoad1 = true
				}
			}
		}
	}

	if !hasLoad1 && !hasMemAvail {
		return ComputePressureInput{}, errors.New("coord: failed to parse linux /proc pressure output")
	}

	var memAvailGB float64
	if hasMemAvail {
		memAvailGB = math.Round((memAvailKB/(1024.0*1024.0))*100) / 100
	}

	swapPressure := "normal"
	if hasSwapTotal && swapTotalKB > 0 && hasSwapFree {
		swapUsedKB := math.Max(0, swapTotalKB-swapFreeKB)
		swapUsedPct := (swapUsedKB / swapTotalKB) * 100.0
		swapUsedGB := swapUsedKB / (1024.0 * 1024.0)
		switch {
		case swapUsedPct >= 60.0 || (swapUsedGB >= 6.0 && (!hasMemAvail || memAvailGB < 8.0)):
			swapPressure = "critical"
		case swapUsedPct >= 25.0 || (swapUsedGB >= 2.0 && (!hasMemAvail || memAvailGB < 10.0)):
			swapPressure = "warn"
		}
	}

	out := ComputePressureInput{
		SwapPressure: swapPressure,
		Load1:        load1,
	}
	if hasMemAvail {
		out.MemAvailGB = &memAvailGB
	}
	return out, nil
}

func readLocalLinuxProcPressure() (ComputePressureInput, error) {
	loadRaw, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return ComputePressureInput{}, err
	}
	memRaw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return ComputePressureInput{}, err
	}
	return parseLinuxProcPressure(string(loadRaw) + "\n" + string(memRaw))
}

func probeRemoteLinuxSSH(ctx context.Context, sshTarget string) (ComputePressureInput, error) {
	cmd := exec.CommandContext(ctx,
		"ssh",
		"-n",
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=2",
		"-o", "StrictHostKeyChecking=accept-new",
		sshTarget,
		"cat /proc/loadavg; grep -E '^(MemAvailable|SwapTotal|SwapFree):' /proc/meminfo",
	)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
				return ComputePressureInput{}, errors.New(stderr)
			}
		}
		return ComputePressureInput{}, err
	}
	return parseLinuxProcPressure(string(out))
}

// StartComputePressureProber runs a lightweight background loop that probes active
// local/LAN Linux compute hosts and reports fresh in-memory pressure snapshots.
// It stops cleanly when ctx is cancelled; call the returned wait function to wait
// for shutdown completion.
func StartComputePressureProber(ctx context.Context, svc *Service, cfg ComputeProberConfig) func() {
	if svc == nil {
		return func() {}
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultComputeProberInterval
	}
	if cfg.PressureTTL <= 0 {
		cfg.PressureTTL = DefaultComputeProberPressureTTL
	}
	if cfg.SSHTimeout <= 0 {
		cfg.SSHTimeout = DefaultComputeProberSSHTimeout
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = DefaultComputeProberConcurrency
	}
	if cfg.UnreachableThreshold <= 0 {
		cfg.UnreachableThreshold = defaultComputeProbeUnreachableThreshold
	}
	ttlSec := int64(cfg.PressureTTL.Seconds())
	if ttlSec <= 0 {
		ttlSec = int64(DefaultComputeProberPressureTTL.Seconds())
	}

	localID := cachedLocalHostIdentity()
	if cfg.ProbeFn == nil && !isGoTestBinary() {
		setServiceSelfHostOverride(svc, serviceSelfHostOverride{
			enabled: true,
			id:      localID,
		})
	}

	var failMu sync.Mutex
	failedHosts := make(map[string]bool)

	probeOnce := func() {
		if ctx.Err() != nil {
			return
		}
		hosts, err := svc.ListComputeHosts(ctx)
		if err != nil || len(hosts) == 0 {
			return
		}

		type targetHost struct {
			rec          ComputeHostRecord
			useLocalProc bool
		}
		var targets []targetHost
		for _, st := range hosts {
			ok, useLocal := shouldProbeComputeHost(st, localID)
			if !ok {
				continue
			}
			targets = append(targets, targetHost{rec: st.Host, useLocalProc: useLocal})
		}
		if len(targets) == 0 {
			return
		}

		sem := make(chan struct{}, cfg.MaxConcurrency)
		var passWG sync.WaitGroup
		for _, tgt := range targets {
			if ctx.Err() != nil {
				break
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				break
			}
			if ctx.Err() != nil {
				<-sem
				break
			}
			passWG.Add(1)
			go func(t targetHost) {
				defer passWG.Done()
				defer func() { <-sem }()

				probeCtx, cancel := context.WithTimeout(ctx, cfg.SSHTimeout)
				defer cancel()

				var (
					reading ComputePressureInput
					pErr    error
				)
				if cfg.ProbeFn != nil {
					reading, pErr = cfg.ProbeFn(probeCtx, t.rec)
				} else if t.useLocalProc {
					reading, pErr = readLocalLinuxProcPressure()
				} else {
					reading, pErr = probeRemoteLinuxSSH(probeCtx, t.rec.SSHTarget)
				}
				if pErr != nil {
					if ctx.Err() == nil {
						svc.recordComputeProbeFailure(t.rec.HostID, pErr.Error(), cfg.UnreachableThreshold)
						if cfg.Logf != nil {
							failMu.Lock()
							wasFailed := failedHosts[t.rec.HostID]
							failedHosts[t.rec.HostID] = true
							failMu.Unlock()
							if !wasFailed {
								cfg.Logf("compute pressure probe failed for %s (%s): %v", t.rec.HostID, t.rec.SSHTarget, pErr)
							}
						}
					}
					return
				}

				failMu.Lock()
				if failedHosts[t.rec.HostID] {
					delete(failedHosts, t.rec.HostID)
					if cfg.Logf != nil {
						cfg.Logf("compute pressure probe recovered for %s", t.rec.HostID)
					}
				}
				failMu.Unlock()

				reading.HostID = t.rec.HostID
				reading.ReportedBy = computeProberReportedBy
				if reading.TTLSec <= 0 {
					reading.TTLSec = ttlSec
				}
				_, _ = svc.ReportComputePressure(ctx, reading)
			}(tgt)
		}
		passWG.Wait()
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		probeOnce()
		ticker := time.NewTicker(cfg.Interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				probeOnce()
			}
		}
	}()
	return wg.Wait
}
