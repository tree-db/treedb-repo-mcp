package coord

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/doccodec"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	DefaultComputeLeaseTTLSec                     = 900     // 15 minutes
	DefaultComputeUnitLeaseTTLSec                 = 300     // 5 minutes (fast-lane go-test-unit)
	DefaultComputeAffirmIntervalSec         int64 = 20 * 60 // 1200s = 20 minutes
	DefaultComputeAffirmGraceSec            int64 = 5 * 60  // 300s = 5 minutes grace window after reminder
	DefaultComputePressureTTLSec                  = 120     // 2 minutes (in-memory only)
	MaxComputePressureTTLSec                      = 600     // 10 minutes
	computeShadowDecaySec                         = 20.0    // anti-thundering-herd shadow decay
	defaultCloudBias                              = 0.35    // prefer free LAN/local unless cloud requested
	defaultLocalBias                              = 5.0     // strictly prefer LAN/remote servers over interactive local laptop unless targeted
	defaultDaemonSelfHostBias                     = 2.50    // protect live daemon LAN self-host as overflow-only behind dedicated LAN workers
	defaultDaemonSelfHostMemReserveGB             = 12.0    // reserve >=12 GiB RAM for live MCP daemon on self-host
	defaultDaemonSelfHostMaxSlots                 = 1       // cap auto_pick on daemon self-host to at most 1 non-exclusive overflow slot
	defaultCPUOverloadRatio                       = 1.25    // load1/cores threshold marking host overloaded
	defaultUnleasedLoadWarnRatio                  = 0.75    // load1/cores threshold warning on 0-lease CPU load
	defaultComputeProbeUnreachableThreshold       = 3       // consecutive probe failures before marking host unreachable
)

// ComputeHostRecord is a durable compute host entry stored in TreeDB (compute_hosts).
type ComputeHostRecord struct {
	HostID          string   `json:"host_id"`
	OS              string   `json:"os,omitempty"`
	Arch            string   `json:"arch,omitempty"`
	SSHTarget       string   `json:"ssh_target,omitempty"` // "local" or e.g. "mikers@192.168.0.185"
	Kind            string   `json:"kind"`                 // local | lan | cloud
	Tags            []string `json:"tags,omitempty"`
	Provider        string   `json:"provider,omitempty"`      // e.g. "aws"
	InstanceType    string   `json:"instance_type,omitempty"` // e.g. "c7i.4xlarge"
	InstanceID      string   `json:"instance_id,omitempty"`   // e.g. "i-0123456789abcdef0"
	Region          string   `json:"region,omitempty"`
	HourlyCostUSD   float64  `json:"hourly_cost_usd,omitempty"`
	Ephemeral       bool     `json:"ephemeral,omitempty"`
	TTLSec          int64    `json:"ttl_sec,omitempty"`
	ExpiresAt       int64    `json:"expires_at,omitempty"`
	ExpiresAtISO    string   `json:"expires_at_iso,omitempty"`
	Cores           int      `json:"cores,omitempty"`
	MemTotalGB      float64  `json:"mem_total_gb,omitempty"`
	MaxSlots        int      `json:"max_slots"`
	MemReserveGB    float64  `json:"mem_reserve_gb,omitempty"`
	InteractiveBias float64  `json:"interactive_bias,omitempty"`
	AllowExclusive  bool     `json:"allow_exclusive"`
	ExclusiveOnly   bool     `json:"exclusive_only,omitempty"`
	Status          string   `json:"status"` // active | draining | offline
	Notes           string   `json:"notes,omitempty"`
	CreatedAt       int64    `json:"created_at"`
	UpdatedAt       int64    `json:"updated_at"`
	UpdatedAtISO    string   `json:"updated_at_iso"`
}

// RegisterComputeHostInput upserts a compute host in TreeDB.
type RegisterComputeHostInput struct {
	HostID          string   `json:"host_id"`
	OS              string   `json:"os,omitempty"`
	Arch            string   `json:"arch,omitempty"`
	SSHTarget       string   `json:"ssh_target,omitempty"`
	Kind            string   `json:"kind,omitempty"` // local | lan | cloud
	Tags            []string `json:"tags,omitempty"`
	Provider        string   `json:"provider,omitempty"`
	InstanceType    string   `json:"instance_type,omitempty"`
	InstanceID      string   `json:"instance_id,omitempty"`
	Region          string   `json:"region,omitempty"`
	HourlyCostUSD   float64  `json:"hourly_cost_usd,omitempty"`
	Ephemeral       *bool    `json:"ephemeral,omitempty"`
	TTLSec          int64    `json:"ttl_sec,omitempty"`
	Cores           int      `json:"cores,omitempty"`
	MemTotalGB      float64  `json:"mem_total_gb,omitempty"`
	MaxSlots        int      `json:"max_slots,omitempty"`
	MemReserveGB    *float64 `json:"mem_reserve_gb,omitempty"`
	InteractiveBias *float64 `json:"interactive_bias,omitempty"`
	AllowExclusive  *bool    `json:"allow_exclusive,omitempty"`
	ExclusiveOnly   *bool    `json:"exclusive_only,omitempty"`
	Status          string   `json:"status,omitempty"`
	Notes           string   `json:"notes,omitempty"`
}

// ComputePressureSnapshot is a single optional agent-pushed pressure hint
// held strictly in memory (never written to TreeDB, auto-expires after TTL).
type ComputePressureSnapshot struct {
	HostID        string  `json:"host_id"`
	MemAvailGB    float64 `json:"mem_avail_gb,omitempty"`
	HasMemAvail   bool    `json:"-"`
	SwapPressure  string  `json:"swap_pressure,omitempty"` // normal | warn | critical
	Load1         float64 `json:"load1,omitempty"`
	ReportedBy    string  `json:"reported_by,omitempty"`
	ObservedAt    int64   `json:"observed_at"`
	ObservedAtISO string  `json:"observed_at_iso"`
	TTLSec        int64   `json:"ttl_sec"`
	ExpiresAt     int64   `json:"expires_at"`
}

// ComputePressureInput is an optional pressure report pushed by an agent.
type ComputePressureInput struct {
	HostID       string   `json:"host_id"`
	MemAvailGB   *float64 `json:"mem_avail_gb,omitempty"`
	SwapPressure string   `json:"swap_pressure,omitempty"` // normal | warn | critical
	Load1        float64  `json:"load1,omitempty"`
	ReportedBy   string   `json:"reported_by,omitempty"`
	TTLSec       int64    `json:"ttl_sec,omitempty"`
}

type computeShadowEntry struct {
	EstMemGB  float64
	GrantedAt int64
}

type computeProbeHealthState struct {
	ConsecutiveFailures int
	Unreachable         bool
	UnreachableSince    int64
	LastError           string
}

// ComputeLeaseRecord is a durable capacity or exclusive compute lease in TreeDB.
type ComputeLeaseRecord struct {
	LeaseID              string               `json:"lease_id"`
	HostID               string               `json:"host_id"`
	HolderAgentID        string               `json:"holder_agent_id"`
	HolderLower          string               `json:"holder_lower,omitempty"`
	HolderSessionID      string               `json:"holder_session_id,omitempty"`
	Repo                 string               `json:"repo,omitempty"`
	TaskRef              string               `json:"task_ref,omitempty"`
	Workload             string               `json:"workload"`
	Slots                int                  `json:"slots"`
	Exclusive            bool                 `json:"exclusive,omitempty"`
	EstMemGB             float64              `json:"est_mem_gb,omitempty"`
	State                string               `json:"state"` // active | pending_ack | stale | released | expired
	IsStale              bool                 `json:"is_stale,omitempty"`
	AckDeadline          int64                `json:"ack_deadline,omitempty"`
	AckDeadlineISO       string               `json:"ack_deadline_iso,omitempty"`
	AckInSec             int64                `json:"ack_in_sec,omitempty"`
	PendingWaiterID      string               `json:"pending_waiter_id,omitempty"`
	WaiterMeta           *ComputeWaiterRecord `json:"waiter_meta,omitempty"`
	ExpiresInSec         int64                `json:"expires_in_sec,omitempty"`
	StaleForSec          int64                `json:"stale_for_sec,omitempty"`
	CreatedAt            int64                `json:"created_at"`
	CreatedAtISO         string               `json:"created_at_iso"`
	UpdatedAt            int64                `json:"updated_at"`
	UpdatedAtISO         string               `json:"updated_at_iso"`
	ExpiresAt            int64                `json:"expires_at"`
	ExpiresAtISO         string               `json:"expires_at_iso"`
	TTLSec               int64                `json:"ttl_sec"`
	LastAffirmedAt       int64                `json:"last_affirmed_at,omitempty"`
	NextAffirmAt         int64                `json:"next_affirm_at,omitempty"`
	NextAffirmISO        string               `json:"next_affirm_iso,omitempty"`
	AffirmInSec          int64                `json:"affirm_in_sec,omitempty"`
	AffirmDeadline       int64                `json:"affirm_deadline,omitempty"`
	AffirmDeadlineISO    string               `json:"affirm_deadline_iso,omitempty"`
	AffirmReminderSentAt int64                `json:"affirm_reminder_sent_at,omitempty"`
	AffirmCount          int                  `json:"affirm_count,omitempty"`
	LastAffirmReason     string               `json:"last_affirm_reason,omitempty"`
	Overrides            []LeaseOverrideEvent `json:"overrides,omitempty"`
}

// ComputeAcquireInput requests a compute lease or recommendation.
type ComputeAcquireInput struct {
	HostID         string                `json:"host_id,omitempty"`
	HostIDs        []string              `json:"host_ids,omitempty"`
	ExcludeHosts   []string              `json:"exclude_hosts,omitempty"`
	AutoPick       bool                  `json:"auto_pick,omitempty"`
	AgentID        string                `json:"agent_id"`
	SessionID      string                `json:"session_id,omitempty"`
	Repo           string                `json:"repo,omitempty"`
	TaskRef        string                `json:"task_ref,omitempty"`
	Workload       string                `json:"workload,omitempty"` // go-test-unit | go-test-light | go-build | go-test-race | bench | custom
	Slots          int                   `json:"slots,omitempty"`
	Exclusive      *bool                 `json:"exclusive,omitempty"`
	EstMemGB       float64               `json:"est_mem_gb,omitempty"`
	AllowCloud     bool                  `json:"allow_cloud,omitempty"`
	PreferTags     []string              `json:"prefer_tags,omitempty"`
	RequireTags    []string              `json:"require_tags,omitempty"`
	RequireAnyTags []string              `json:"require_any_tags,omitempty"`
	Force          bool                  `json:"force,omitempty"`
	TTLSec         int64                 `json:"ttl_sec,omitempty"`
	WaitIfBusy     bool                  `json:"wait_if_busy,omitempty"`
	WaitTTLSec     int64                 `json:"wait_ttl_sec,omitempty"`
	HostPressure   *ComputePressureInput `json:"host_pressure,omitempty"`
}

// ComputeHeartbeatInput renews a held compute lease.
type ComputeHeartbeatInput struct {
	LeaseID      string                `json:"lease_id"`
	AgentID      string                `json:"agent_id,omitempty"`
	SessionID    string                `json:"session_id,omitempty"`
	TTLSec       int64                 `json:"ttl_sec,omitempty"`
	TaskRef      string                `json:"task_ref,omitempty"`
	HostPressure *ComputePressureInput `json:"host_pressure,omitempty"`
}

// ComputeAffirmInput affirms an active compute lease at its 20-minute check-in.
type ComputeAffirmInput struct {
	LeaseID      string                `json:"lease_id"`
	AgentID      string                `json:"agent_id,omitempty"`
	SessionID    string                `json:"session_id,omitempty"`
	Reason       string                `json:"reason"`
	TTLSec       int64                 `json:"ttl_sec,omitempty"`
	HostPressure *ComputePressureInput `json:"host_pressure,omitempty"`
}

// ComputeReleaseInput releases a held compute lease.
type ComputeReleaseInput struct {
	LeaseID   string `json:"lease_id"`
	AgentID   string `json:"agent_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Force     bool   `json:"force,omitempty"`
}

// ComputeOverrideInput forcefully releases or takes over a compute lease with an audit trail.
type ComputeOverrideInput struct {
	LeaseID   string `json:"lease_id"`
	AgentID   string `json:"agent_id"`
	SessionID string `json:"session_id,omitempty"`
	Reason    string `json:"reason"`
}

// ComputeHostStatus combines durable host info, active leases, and optional fresh pressure.
type ComputeHostStatus struct {
	Host                ComputeHostRecord        `json:"host"`
	EffectiveState      string                   `json:"effective_state"` // ready | busy | bench_lock | overloaded | unreachable | draining | offline | expired
	UsedSlots           int                      `json:"used_slots"`
	AvailableSlots      int                      `json:"available_slots"`
	ExclusiveHeld       bool                     `json:"exclusive_held,omitempty"`
	ActiveLeases        []ComputeLeaseRecord     `json:"active_leases,omitempty"`
	StaleLeases         []ComputeLeaseRecord     `json:"stale_leases,omitempty"`
	Pressure            *ComputePressureSnapshot `json:"pressure,omitempty"`
	ShadowMemGB         float64                  `json:"shadow_mem_gb,omitempty"`
	EffectiveMemAvailGB *float64                 `json:"effective_mem_avail_gb,omitempty"`
	Score               float64                  `json:"score"`
	RecommendedGoP      int                      `json:"recommended_go_p"`
	Eligible            bool                     `json:"eligible"`
	SkipReason          string                   `json:"skip_reason,omitempty"`
	UnleasedLoadWarning string                   `json:"unleased_load_warning,omitempty"`
	ProbeFailures       int                      `json:"probe_failures,omitempty"`
	ProbeError          string                   `json:"probe_error,omitempty"`
}

// ComputeRecommendation is returned by RecommendComputeHost.
type ComputeRecommendation struct {
	Recommended    *ComputeHostStatus  `json:"recommended,omitempty"`
	RecommendedGoP int                 `json:"recommended_go_p,omitempty"`
	Reason         string              `json:"reason"`
	Candidates     []ComputeHostStatus `json:"candidates"`
}

// ComputeLeaseResult is returned by compute lease mutations.
type ComputeLeaseResult struct {
	Acquired       bool                 `json:"acquired,omitempty"`
	Queued         bool                 `json:"queued,omitempty"`
	Accepted       bool                 `json:"accepted,omitempty"`
	Declined       bool                 `json:"declined,omitempty"`
	Cancelled      bool                 `json:"cancelled,omitempty"`
	CancelledIDs   []string             `json:"cancelled_ids,omitempty"`
	Renewed        bool                 `json:"renewed,omitempty"`
	Affirmed       bool                 `json:"affirmed,omitempty"`
	Released       bool                 `json:"released,omitempty"`
	Overridden     bool                 `json:"overridden,omitempty"`
	Lease          *ComputeLeaseRecord  `json:"lease,omitempty"`
	Waiter         *ComputeWaiterRecord `json:"waiter,omitempty"`
	QueuePosition  int                  `json:"queue_position,omitempty"`
	WatchAfterID   string               `json:"watch_after_id,omitempty"`
	Host           *ComputeHostRecord   `json:"host,omitempty"`
	RecommendedGoP int                  `json:"recommended_go_p,omitempty"`
	Reason         string               `json:"reason,omitempty"`
	Candidates     []ComputeHostStatus  `json:"candidates,omitempty"`
}

// ComputePoolSnapshot is the complete pool view for /api/compute and /dashboard.
type ComputePoolSnapshot struct {
	GeneratedAtISO string                `json:"generated_at_iso"`
	Hosts          []ComputeHostStatus   `json:"hosts"`
	ActiveLeases   int                   `json:"active_leases"`
	StaleLeases    int                   `json:"stale_leases"`
	TotalSlots     int                   `json:"total_slots"`
	UsedSlots      int                   `json:"used_slots"`
	Waitlist       []ComputeWaiterRecord `json:"waitlist,omitempty"`
	WaitlistCount  int                   `json:"waitlist_count,omitempty"`
}

type workloadDefaults struct {
	Name       string
	Slots      int
	Exclusive  bool
	EstMemGB   float64
	TTLSec     int64
	FastLane   bool
	PreferTags []string
}

func resolveWorkloadDefaults(workload string) workloadDefaults {
	switch strings.ToLower(strings.TrimSpace(workload)) {
	case "go-test-unit":
		return workloadDefaults{Name: "go-test-unit", Slots: 1, EstMemGB: 2.0, TTLSec: DefaultComputeUnitLeaseTTLSec, FastLane: true}
	case "go-test-light":
		return workloadDefaults{Name: "go-test-light", Slots: 1, EstMemGB: 1.5}
	case "go-build":
		return workloadDefaults{Name: "go-build", Slots: 1, EstMemGB: 2.5}
	case "go-test-race":
		return workloadDefaults{Name: "go-test-race", Slots: 2, EstMemGB: 6.0, PreferTags: []string{"linux"}}
	case "bench", "benchmark":
		return workloadDefaults{Name: "bench", Slots: 1, Exclusive: true, EstMemGB: 8.0, PreferTags: []string{"bench", "linux"}}
	case "":
		return workloadDefaults{Name: "general", Slots: 1, EstMemGB: 2.0}
	default:
		return workloadDefaults{Name: strings.TrimSpace(workload), Slots: 1, EstMemGB: 2.0}
	}
}

func normalizeHostID(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func normalizeHostIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := normalizeHostID(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func containsString(slice []string, target string) bool {
	target = strings.ToLower(strings.TrimSpace(target))
	if target == "" {
		return false
	}
	for _, s := range slice {
		if strings.ToLower(strings.TrimSpace(s)) == target {
			return true
		}
	}
	return false
}

func resolveHostSelector(hostID string, hostIDs, excludeHosts []string) (explicitHost string, allowHosts []string, denyHosts []string, err error) {
	explicitHost = normalizeHostID(hostID)
	allowHosts = normalizeHostIDs(hostIDs)
	denyHosts = normalizeHostIDs(excludeHosts)
	if len(hostIDs) > 0 && len(allowHosts) == 0 {
		return "", nil, nil, errors.New("host_ids must contain at least one non-empty host ID")
	}
	if explicitHost != "" && len(allowHosts) > 0 {
		if !containsString(allowHosts, explicitHost) {
			return "", nil, nil, fmt.Errorf("host_id %q is not in host_ids %v", explicitHost, allowHosts)
		}
		allowHosts = nil
	}
	if explicitHost != "" && containsString(denyHosts, explicitHost) {
		return "", nil, nil, fmt.Errorf("host_id %q is also listed in exclude_hosts", explicitHost)
	}
	if len(allowHosts) > 0 && len(denyHosts) > 0 {
		remaining := make([]string, 0, len(allowHosts))
		for _, id := range allowHosts {
			if !containsString(denyHosts, id) {
				remaining = append(remaining, id)
			}
		}
		if len(remaining) == 0 {
			return "", nil, nil, errors.New("all hosts in host_ids are excluded by exclude_hosts")
		}
		allowHosts = remaining
	}
	return explicitHost, allowHosts, denyHosts, nil
}

func normalizeHostKind(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "local":
		return "local"
	case "cloud", "ec2", "aws", "gcp":
		return "cloud"
	default:
		return "lan"
	}
}

func normalizeHostStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "draining", "drain":
		return "draining"
	case "offline", "disabled":
		return "offline"
	default:
		return "active"
	}
}

func normalizeSwapPressure(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "critical", "crit", "high":
		return "critical"
	case "warn", "warning", "medium":
		return "warn"
	case "normal", "ok", "low", "none":
		return "normal"
	default:
		return ""
	}
}

func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" {
			continue
		}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

func hasAllTags(hostTags, required []string) bool {
	if len(required) == 0 {
		return true
	}
	set := make(map[string]struct{}, len(hostTags))
	for _, t := range hostTags {
		set[strings.ToLower(t)] = struct{}{}
	}
	for _, req := range required {
		req = strings.ToLower(strings.TrimSpace(req))
		if req == "" {
			continue
		}
		if _, ok := set[req]; !ok {
			return false
		}
	}
	return true
}

func hasAnyTag(hostTags, anyRequired []string) bool {
	if len(anyRequired) == 0 {
		return true
	}
	set := make(map[string]struct{}, len(hostTags))
	for _, t := range hostTags {
		set[strings.ToLower(t)] = struct{}{}
	}
	hasNonEmpty := false
	for _, req := range anyRequired {
		req = strings.ToLower(strings.TrimSpace(req))
		if req == "" {
			continue
		}
		hasNonEmpty = true
		if _, ok := set[req]; ok {
			return true
		}
	}
	return !hasNonEmpty
}

func countMatchingTags(hostTags, prefer []string) int {
	if len(prefer) == 0 {
		return 0
	}
	set := make(map[string]struct{}, len(hostTags))
	for _, t := range hostTags {
		set[strings.ToLower(t)] = struct{}{}
	}
	seen := make(map[string]struct{}, len(prefer))
	n := 0
	for _, p := range prefer {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		if _, ok := set[p]; ok {
			n++
		}
	}
	return n
}

func newComputeLeaseID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "clease_" + hex.EncodeToString(b[:])
}

func hydrateComputeLease(rec ComputeLeaseRecord, now time.Time) ComputeLeaseRecord {
	nowUnix := now.Unix()
	switch rec.State {
	case "active":
		if rec.LastAffirmedAt == 0 && rec.CreatedAt > 0 {
			rec.LastAffirmedAt = rec.CreatedAt
		}
		if rec.NextAffirmAt == 0 && rec.LastAffirmedAt > 0 {
			rec.NextAffirmAt = rec.LastAffirmedAt + DefaultComputeAffirmIntervalSec
			rec.NextAffirmISO = time.Unix(rec.NextAffirmAt, 0).UTC().Format(time.RFC3339)
		}
		if rec.NextAffirmAt > nowUnix {
			rec.AffirmInSec = rec.NextAffirmAt - nowUnix
		} else {
			rec.AffirmInSec = 0
		}
		if nowUnix > rec.ExpiresAt {
			rec.State = "stale"
			rec.IsStale = true
			rec.ExpiresInSec = 0
			rec.StaleForSec = nowUnix - rec.ExpiresAt
		} else if rec.AffirmDeadline > 0 && nowUnix > rec.AffirmDeadline {
			rec.State = "stale"
			rec.IsStale = true
			rec.ExpiresInSec = 0
			rec.StaleForSec = nowUnix - rec.AffirmDeadline
		} else {
			rec.IsStale = false
			rec.ExpiresInSec = rec.ExpiresAt - nowUnix
			rec.StaleForSec = 0
		}
	case "pending_ack":
		rec.IsStale = false
		rec.StaleForSec = 0
		if rec.AckDeadline > nowUnix {
			rec.AckInSec = rec.AckDeadline - nowUnix
			rec.ExpiresInSec = rec.AckInSec
		} else {
			rec.AckInSec = 0
			rec.ExpiresInSec = 0
		}
	default:
		rec.IsStale = rec.State == "stale"
		rec.ExpiresInSec = 0
		if rec.State == "stale" {
			if rec.AffirmDeadline > 0 && nowUnix > rec.AffirmDeadline {
				rec.StaleForSec = nowUnix - rec.AffirmDeadline
			} else if rec.ExpiresAt > 0 && nowUnix > rec.ExpiresAt {
				rec.StaleForSec = nowUnix - rec.ExpiresAt
			}
		}
	}
	return rec
}

func (s *Service) isHostExpired(h ComputeHostRecord, nowUnix int64) bool {
	return h.Ephemeral && h.ExpiresAt > 0 && nowUnix > h.ExpiresAt
}

func (s *Service) isDaemonSelfHost(h ComputeHostRecord) bool {
	id, ok := s.localSelfHostIdentity()
	if !ok {
		return false
	}
	return id.matchesHost(h)
}

func (s *Service) hasNonSelfActiveLANHost(hosts []ComputeHostRecord, nowUnix int64) bool {
	for _, h := range hosts {
		if h.Kind != "lan" || h.Status != "active" || s.isHostExpired(h, nowUnix) {
			continue
		}
		if !s.isDaemonSelfHost(h) {
			return true
		}
	}
	return false
}

// RegisterComputeHost creates or updates a compute host in TreeDB (compute_hosts).
func (s *Service) RegisterComputeHost(_ context.Context, in RegisterComputeHostInput) (ComputeHostRecord, error) {
	if s == nil {
		return ComputeHostRecord{}, errors.New("coord: compute host collection not initialized")
	}
	if s.readOnly {
		return ComputeHostRecord{}, errors.New("coord: store is read-only")
	}
	hostID := normalizeHostID(in.HostID)
	if hostID == "" {
		return ComputeHostRecord{}, errors.New("host_id is required")
	}

	now := s.nowFn()
	nowUnix := now.Unix()
	nowISO := now.Format(time.RFC3339)

	s.mu.Lock()
	if s.computeHostCol == nil {
		s.mu.Unlock()
		return ComputeHostRecord{}, errors.New("coord: compute host collection not initialized")
	}
	var rec ComputeHostRecord
	existed := false
	if raw, err := doccodec.GetJSON(s.computeHostCol, []byte(hostID)); err == nil && len(raw) > 0 {
		if DecodeComputeHostRecord(raw, &rec) == nil {
			existed = true
		}
	}
	if !existed {
		rec = ComputeHostRecord{
			HostID:         hostID,
			Kind:           normalizeHostKind(in.Kind),
			AllowExclusive: true,
			Status:         "active",
			CreatedAt:      nowUnix,
		}
		if rec.Kind == "cloud" {
			rec.Ephemeral = true
			rec.ExclusiveOnly = true
		}
	}

	if strings.TrimSpace(in.Kind) != "" {
		rec.Kind = normalizeHostKind(in.Kind)
	}
	if strings.TrimSpace(in.OS) != "" {
		rec.OS = strings.ToLower(strings.TrimSpace(in.OS))
	}
	if strings.TrimSpace(in.Arch) != "" {
		rec.Arch = strings.ToLower(strings.TrimSpace(in.Arch))
	}
	if strings.TrimSpace(in.SSHTarget) != "" {
		rec.SSHTarget = strings.TrimSpace(in.SSHTarget)
	}
	if len(in.Tags) > 0 {
		rec.Tags = normalizeTags(in.Tags)
	}
	if strings.TrimSpace(in.Provider) != "" {
		rec.Provider = strings.ToLower(strings.TrimSpace(in.Provider))
	}
	if strings.TrimSpace(in.InstanceType) != "" {
		rec.InstanceType = strings.TrimSpace(in.InstanceType)
	}
	if strings.TrimSpace(in.InstanceID) != "" {
		rec.InstanceID = strings.TrimSpace(in.InstanceID)
	}
	if strings.TrimSpace(in.Region) != "" {
		rec.Region = strings.TrimSpace(in.Region)
	}
	if in.HourlyCostUSD > 0 {
		rec.HourlyCostUSD = in.HourlyCostUSD
	}
	if in.Ephemeral != nil {
		rec.Ephemeral = *in.Ephemeral
	}
	if in.TTLSec > 0 {
		rec.TTLSec = in.TTLSec
		rec.ExpiresAt = nowUnix + in.TTLSec
		rec.ExpiresAtISO = time.Unix(rec.ExpiresAt, 0).UTC().Format(time.RFC3339)
	} else if rec.Ephemeral && rec.ExpiresAt == 0 {
		rec.TTLSec = 4 * 3600
		rec.ExpiresAt = nowUnix + rec.TTLSec
		rec.ExpiresAtISO = time.Unix(rec.ExpiresAt, 0).UTC().Format(time.RFC3339)
	}
	if in.Cores > 0 {
		rec.Cores = in.Cores
	}
	if in.MemTotalGB > 0 {
		rec.MemTotalGB = in.MemTotalGB
	}
	isNewSelfHost := !existed && rec.Kind == "lan" && s.isDaemonSelfHost(rec)
	if in.MaxSlots > 0 {
		rec.MaxSlots = in.MaxSlots
	} else if rec.MaxSlots <= 0 {
		if rec.Kind == "local" {
			rec.MaxSlots = 2
		} else if rec.Cores >= 16 {
			rec.MaxSlots = 6
		} else if rec.Cores >= 8 {
			rec.MaxSlots = 4
		} else {
			rec.MaxSlots = 2
		}
		if isNewSelfHost {
			rec.MaxSlots = min(rec.MaxSlots, defaultDaemonSelfHostMaxSlots)
		}
	}
	if in.MemReserveGB != nil {
		rec.MemReserveGB = math.Max(0, *in.MemReserveGB)
	} else if !existed && rec.Kind == "local" {
		rec.MemReserveGB = 8.0
	} else if isNewSelfHost {
		rec.MemReserveGB = math.Max(rec.MemReserveGB, defaultDaemonSelfHostMemReserveGB)
	}
	if in.InteractiveBias != nil {
		rec.InteractiveBias = *in.InteractiveBias
	} else if !existed && rec.Kind == "local" {
		rec.InteractiveBias = 0.25
	} else if isNewSelfHost {
		rec.InteractiveBias = math.Max(rec.InteractiveBias, defaultDaemonSelfHostBias)
	}
	if in.AllowExclusive != nil {
		rec.AllowExclusive = *in.AllowExclusive
	}
	if in.ExclusiveOnly != nil {
		rec.ExclusiveOnly = *in.ExclusiveOnly
	}
	if strings.TrimSpace(in.Status) != "" {
		rec.Status = normalizeHostStatus(in.Status)
	}
	if strings.TrimSpace(in.Notes) != "" {
		rec.Notes = strings.TrimSpace(in.Notes)
	}
	rec.UpdatedAt = nowUnix
	rec.UpdatedAtISO = nowISO

	raw, err := jsoncodec.Marshal(rec)
	if err != nil {
		s.mu.Unlock()
		return ComputeHostRecord{}, err
	}
	if err := s.putDoc(s.computeHostCol, []byte(hostID), raw); err != nil {
		s.mu.Unlock()
		return ComputeHostRecord{}, err
	}
	var msgs []computeWaitlistNotification
	if rec.Status == "active" && s.hasWaitersOrPendingAcksLocked() {
		msgs, _ = s.advanceWaitlistLocked(now)
	}
	s.mu.Unlock()
	_ = s.flushUnlocked()
	s.sendWaitlistMessages(context.Background(), msgs)
	return rec, nil
}

// SetComputeHostStatus transitions a host between active, draining, and offline.
func (s *Service) SetComputeHostStatus(_ context.Context, hostID, status string) (ComputeHostRecord, error) {
	if s == nil {
		return ComputeHostRecord{}, errors.New("coord: compute host collection not initialized")
	}
	if s.readOnly {
		return ComputeHostRecord{}, errors.New("coord: store is read-only")
	}
	hid := normalizeHostID(hostID)
	if hid == "" {
		return ComputeHostRecord{}, errors.New("host_id is required")
	}
	normStatus := normalizeHostStatus(status)
	now := s.nowFn()

	s.mu.Lock()
	if s.computeHostCol == nil {
		s.mu.Unlock()
		return ComputeHostRecord{}, errors.New("coord: compute host collection not initialized")
	}
	raw, err := doccodec.GetJSON(s.computeHostCol, []byte(hid))
	if err != nil || len(raw) == 0 {
		s.mu.Unlock()
		return ComputeHostRecord{}, fmt.Errorf("compute host %q not found", hid)
	}
	var rec ComputeHostRecord
	if err := DecodeComputeHostRecord(raw, &rec); err != nil {
		s.mu.Unlock()
		return ComputeHostRecord{}, err
	}
	rec.Status = normStatus
	rec.UpdatedAt = now.Unix()
	rec.UpdatedAtISO = now.Format(time.RFC3339)
	updated, err := jsoncodec.Marshal(rec)
	if err != nil {
		s.mu.Unlock()
		return ComputeHostRecord{}, err
	}
	if err := s.putDoc(s.computeHostCol, []byte(hid), updated); err != nil {
		s.mu.Unlock()
		return ComputeHostRecord{}, err
	}
	if normStatus == "offline" {
		delete(s.computeProbeHealth, hid)
	}
	var msgs []computeWaitlistNotification
	if normStatus == "active" && s.hasWaitersOrPendingAcksLocked() {
		msgs, _ = s.advanceWaitlistLocked(now)
	}
	s.mu.Unlock()
	_ = s.flushUnlocked()
	s.sendWaitlistMessages(context.Background(), msgs)
	return rec, nil
}

// RemoveComputeHost removes a compute host from TreeDB and clears its in-memory pressure hint.
func (s *Service) RemoveComputeHost(_ context.Context, hostID string) error {
	if s == nil {
		return errors.New("coord: compute host collection not initialized")
	}
	if s.readOnly {
		return errors.New("coord: store is read-only")
	}
	hid := normalizeHostID(hostID)
	if hid == "" {
		return errors.New("host_id is required")
	}
	s.mu.Lock()
	if s.computeHostCol == nil {
		s.mu.Unlock()
		return errors.New("coord: compute host collection not initialized")
	}
	deleted, err := s.deleteDoc(s.computeHostCol, []byte(hid))
	delete(s.computePressure, hid)
	delete(s.computeShadows, hid)
	delete(s.computeProbeHealth, hid)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if !deleted {
		return fmt.Errorf("compute host %q not found", hid)
	}
	_ = s.flushUnlocked()
	return nil
}

// ReportComputePressure stores a single latest optional pressure hint in memory (zero disk writes).
func (s *Service) ReportComputePressure(_ context.Context, in ComputePressureInput) (ComputePressureSnapshot, error) {
	if s == nil {
		return ComputePressureSnapshot{}, errors.New("coord: service not initialized")
	}
	hid := normalizeHostID(in.HostID)
	if hid == "" {
		return ComputePressureSnapshot{}, errors.New("host_id is required")
	}
	now := s.nowFn()
	nowUnix := now.Unix()
	ttl := in.TTLSec
	if ttl <= 0 {
		ttl = DefaultComputePressureTTLSec
	}
	if ttl > MaxComputePressureTTLSec {
		ttl = MaxComputePressureTTLSec
	}
	snap := ComputePressureSnapshot{
		HostID:        hid,
		SwapPressure:  normalizeSwapPressure(in.SwapPressure),
		Load1:         math.Max(0, in.Load1),
		ReportedBy:    strings.TrimSpace(in.ReportedBy),
		ObservedAt:    nowUnix,
		ObservedAtISO: now.Format(time.RFC3339),
		TTLSec:        ttl,
		ExpiresAt:     nowUnix + ttl,
	}
	if in.MemAvailGB != nil {
		snap.MemAvailGB = math.Max(0, *in.MemAvailGB)
		snap.HasMemAvail = true
	}

	s.mu.Lock()
	if s.computePressure == nil {
		s.computePressure = make(map[string]ComputePressureSnapshot)
	}
	s.computePressure[hid] = snap
	delete(s.computeProbeHealth, hid)
	var msgs []computeWaitlistNotification
	mutated := false
	if !s.readOnly && s.hasWaitersOrPendingAcksLocked() {
		msgs, mutated = s.advanceWaitlistLocked(now)
	}
	s.mu.Unlock()
	if mutated {
		_ = s.flushUnlocked()
	}
	s.sendWaitlistMessages(context.Background(), msgs)
	return snap, nil
}

// RecordComputeProbeFailure records a failed health/pressure probe for a compute host.
// Once consecutive failures reach the default threshold (3), the host is marked
// unreachable in memory until a subsequent probe or pressure report succeeds.
func (s *Service) RecordComputeProbeFailure(hostID string, errMsg string) {
	s.recordComputeProbeFailure(hostID, errMsg, defaultComputeProbeUnreachableThreshold)
}

func (s *Service) recordComputeProbeFailure(hostID string, errMsg string, threshold int) (becameUnreachable bool, consecutiveFailures int) {
	if s == nil {
		return false, 0
	}
	hid := normalizeHostID(hostID)
	if hid == "" {
		return false, 0
	}
	if threshold <= 0 {
		threshold = defaultComputeProbeUnreachableThreshold
	}
	cleanErr := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(errMsg, "\r", " "), "\n", " "))
	nowUnix := s.nowFn().Unix()

	s.mu.Lock()
	if s.computeProbeHealth == nil {
		s.computeProbeHealth = make(map[string]computeProbeHealthState)
	}
	st := s.computeProbeHealth[hid]
	wasUnreachable := st.Unreachable
	st.ConsecutiveFailures++
	st.LastError = cleanErr
	if st.ConsecutiveFailures >= threshold {
		st.Unreachable = true
		if st.UnreachableSince == 0 {
			st.UnreachableSince = nowUnix
		}
	}
	s.computeProbeHealth[hid] = st
	s.mu.Unlock()
	return !wasUnreachable && st.Unreachable, st.ConsecutiveFailures
}

// RecordComputeProbeSuccess clears any tracked probe failure/unreachable state
// for hostID and advances the compute waitlist if the host just recovered.
func (s *Service) RecordComputeProbeSuccess(_ context.Context, hostID string) {
	if s == nil {
		return
	}
	hid := normalizeHostID(hostID)
	if hid == "" {
		return
	}
	now := s.nowFn()

	s.mu.Lock()
	prev, existed := s.computeProbeHealth[hid]
	delete(s.computeProbeHealth, hid)
	var msgs []computeWaitlistNotification
	mutated := false
	if existed && prev.Unreachable && !s.readOnly && s.hasWaitersOrPendingAcksLocked() {
		msgs, mutated = s.advanceWaitlistLocked(now)
	}
	s.mu.Unlock()
	if mutated {
		_ = s.flushUnlocked()
	}
	s.sendWaitlistMessages(context.Background(), msgs)
}

func truncateProbeError(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return string(runes[:maxLen])
	}
	return string(runes[:maxLen-3]) + "..."
}

func (s *Service) recordPressureLocked(in *ComputePressureInput, fallbackHostID, agentID string, now time.Time) {
	if in == nil {
		return
	}
	hid := normalizeHostID(in.HostID)
	if hid == "" {
		hid = normalizeHostID(fallbackHostID)
	}
	if hid == "" {
		return
	}
	ttl := in.TTLSec
	if ttl <= 0 {
		ttl = DefaultComputePressureTTLSec
	}
	if ttl > MaxComputePressureTTLSec {
		ttl = MaxComputePressureTTLSec
	}
	repBy := strings.TrimSpace(in.ReportedBy)
	if repBy == "" {
		repBy = strings.TrimSpace(agentID)
	}
	snap := ComputePressureSnapshot{
		HostID:        hid,
		SwapPressure:  normalizeSwapPressure(in.SwapPressure),
		Load1:         math.Max(0, in.Load1),
		ReportedBy:    repBy,
		ObservedAt:    now.Unix(),
		ObservedAtISO: now.Format(time.RFC3339),
		TTLSec:        ttl,
		ExpiresAt:     now.Unix() + ttl,
	}
	if in.MemAvailGB != nil {
		snap.MemAvailGB = math.Max(0, *in.MemAvailGB)
		snap.HasMemAvail = true
	}
	if s.computePressure == nil {
		s.computePressure = make(map[string]ComputePressureSnapshot)
	}
	s.computePressure[hid] = snap
	delete(s.computeProbeHealth, hid)
}

func (s *Service) shadowMemGBLocked(hostID string, nowUnix int64) float64 {
	entries := s.computeShadows[hostID]
	if len(entries) == 0 {
		return 0
	}
	var total float64
	for _, e := range entries {
		age := float64(nowUnix - e.GrantedAt)
		if age < 0 {
			age = 0
		}
		if age >= computeShadowDecaySec {
			continue
		}
		weight := 1.0 - (age / computeShadowDecaySec)
		total += e.EstMemGB * weight
	}
	return math.Round(total*100) / 100
}

func (s *Service) recordComputeShadowLocked(hostID string, estMemGB float64, nowUnix int64) {
	if s.computeShadows == nil {
		s.computeShadows = make(map[string][]computeShadowEntry)
	}
	entries := s.computeShadows[hostID]
	kept := make([]computeShadowEntry, 0, len(entries)+1)
	for _, e := range entries {
		age := float64(nowUnix - e.GrantedAt)
		if age < computeShadowDecaySec {
			kept = append(kept, e)
		}
	}
	kept = append(kept, computeShadowEntry{
		EstMemGB:  estMemGB,
		GrantedAt: nowUnix,
	})
	s.computeShadows[hostID] = kept
}

func (s *Service) loadComputeHostsStrictLocked() ([]ComputeHostRecord, error) {
	if s.computeHostCol == nil {
		return nil, errors.New("coord: compute host collection not initialized")
	}
	var hosts []ComputeHostRecord
	err := forEachDoc(s.computeHostCol, func(_, doc []byte) error {
		var h ComputeHostRecord
		if decErr := DecodeComputeHostRecord(doc, &h); decErr != nil {
			return fmt.Errorf("coord: decode compute host record: %w", decErr)
		}
		if h.HostID == "" {
			return errors.New("coord: compute host record missing host_id")
		}
		hosts = append(hosts, h)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(hosts, func(i, j int) bool {
		if hosts[i].Kind != hosts[j].Kind {
			return kindOrder(hosts[i].Kind) < kindOrder(hosts[j].Kind)
		}
		return hosts[i].HostID < hosts[j].HostID
	})
	return hosts, nil
}

func (s *Service) loadComputeHostsLocked() []ComputeHostRecord {
	if s.computeHostCol == nil {
		return nil
	}
	var hosts []ComputeHostRecord
	_ = forEachDoc(s.computeHostCol, func(_, doc []byte) error {
		var h ComputeHostRecord
		if DecodeComputeHostRecord(doc, &h) == nil && h.HostID != "" {
			hosts = append(hosts, h)
		}
		return nil
	})
	sort.Slice(hosts, func(i, j int) bool {
		if hosts[i].Kind != hosts[j].Kind {
			return kindOrder(hosts[i].Kind) < kindOrder(hosts[j].Kind)
		}
		return hosts[i].HostID < hosts[j].HostID
	})
	return hosts
}

func kindOrder(kind string) int {
	switch kind {
	case "lan":
		return 0
	case "local":
		return 1
	case "cloud":
		return 2
	default:
		return 3
	}
}

func isTerminalComputeLeaseState(state string) bool {
	return state == "released" || state == "expired"
}

func cloneStringSlice(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneComputeWaiterRecord(w *ComputeWaiterRecord) *ComputeWaiterRecord {
	if w == nil {
		return nil
	}
	cp := *w
	cp.HostIDs = cloneStringSlice(w.HostIDs)
	cp.ExcludeHosts = cloneStringSlice(w.ExcludeHosts)
	cp.RequireTags = cloneStringSlice(w.RequireTags)
	cp.RequireAnyTags = cloneStringSlice(w.RequireAnyTags)
	cp.PreferTags = cloneStringSlice(w.PreferTags)
	return &cp
}

func cloneComputeLeaseRecord(rec ComputeLeaseRecord) ComputeLeaseRecord {
	rec.WaiterMeta = cloneComputeWaiterRecord(rec.WaiterMeta)
	if rec.Overrides != nil {
		ov := make([]LeaseOverrideEvent, len(rec.Overrides))
		copy(ov, rec.Overrides)
		rec.Overrides = ov
	}
	return rec
}

// loadComputeLeaseCacheLocked eagerly populates the write-through compute lease
// cache from s.computeLeaseCol. Caller must hold s.mu.Lock() (or be in single-
// threaded initialization inside ensureCollections). Never called when s.readOnly.
func (s *Service) loadComputeLeaseCacheLocked() error {
	if s == nil || s.readOnly {
		return nil
	}
	cache := make(map[string]ComputeLeaseRecord)
	openIDs := make(map[string]struct{})
	if s.computeLeaseCol != nil {
		if err := forEachDoc(s.computeLeaseCol, func(_, doc []byte) error {
			var l ComputeLeaseRecord
			if DecodeComputeLeaseRecord(doc, &l) == nil && l.LeaseID != "" {
				cache[l.LeaseID] = cloneComputeLeaseRecord(l)
				if !isTerminalComputeLeaseState(l.State) {
					openIDs[l.LeaseID] = struct{}{}
				}
			}
			return nil
		}); err != nil {
			s.computeLeaseCache = nil
			s.computeOpenLeaseIDs = nil
			s.computeLeaseCacheLoaded = false
			return err
		}
	}
	s.computeLeaseCache = cache
	s.computeOpenLeaseIDs = openIDs
	s.computeLeaseCacheLoaded = true
	return nil
}

// getComputeLeaseLocked reads a single unhydrated ComputeLeaseRecord by ID from
// the write-through cache (when !s.readOnly && loaded) or directly from TreeDB.
// Caller must hold s.mu.RLock() or s.mu.Lock().
func (s *Service) getComputeLeaseLocked(leaseID string) (ComputeLeaseRecord, bool, error) {
	if s == nil || s.computeLeaseCol == nil {
		return ComputeLeaseRecord{}, false, errors.New("coord: compute lease collection not initialized")
	}
	if !s.readOnly && s.computeLeaseCacheLoaded {
		rec, ok := s.computeLeaseCache[leaseID]
		if !ok {
			return ComputeLeaseRecord{}, false, nil
		}
		return cloneComputeLeaseRecord(rec), true, nil
	}
	raw, err := doccodec.GetJSON(s.computeLeaseCol, []byte(leaseID))
	if err != nil || len(raw) == 0 {
		return ComputeLeaseRecord{}, false, nil
	}
	var rec ComputeLeaseRecord
	if err := DecodeComputeLeaseRecord(raw, &rec); err != nil {
		return ComputeLeaseRecord{}, false, err
	}
	return rec, true, nil
}

// putComputeLeaseLocked marshals and persists rec to s.computeLeaseCol, updating
// the write-through cache only after persistence succeeds.
// Caller must hold s.mu.Lock().
func (s *Service) putComputeLeaseLocked(rec ComputeLeaseRecord) error {
	if s == nil || s.computeLeaseCol == nil {
		return errors.New("coord: compute lease collection not initialized")
	}
	if rec.LeaseID == "" {
		return errors.New("coord: compute lease_id is required")
	}
	raw, err := jsoncodec.Marshal(rec)
	if err != nil {
		return err
	}
	if err := s.putDoc(s.computeLeaseCol, []byte(rec.LeaseID), raw); err != nil {
		return err
	}
	if !s.readOnly {
		if s.computeLeaseCacheLoaded {
			if s.computeLeaseCache == nil {
				s.computeLeaseCache = make(map[string]ComputeLeaseRecord)
			}
			if s.computeOpenLeaseIDs == nil {
				s.computeOpenLeaseIDs = make(map[string]struct{})
			}
			s.computeLeaseCache[rec.LeaseID] = cloneComputeLeaseRecord(rec)
			if isTerminalComputeLeaseState(rec.State) {
				delete(s.computeOpenLeaseIDs, rec.LeaseID)
			} else {
				s.computeOpenLeaseIDs[rec.LeaseID] = struct{}{}
			}
		} else {
			_ = s.loadComputeLeaseCacheLocked()
		}
	}
	return nil
}

// deleteComputeLeaseLocked deletes leaseID from s.computeLeaseCol, removing it
// from the write-through cache only after persistence succeeds.
// Caller must hold s.mu.Lock().
func (s *Service) deleteComputeLeaseLocked(leaseID string) (bool, error) {
	if s == nil || s.computeLeaseCol == nil {
		return false, errors.New("coord: compute lease collection not initialized")
	}
	deleted, err := s.deleteDoc(s.computeLeaseCol, []byte(leaseID))
	if err != nil {
		return false, err
	}
	if !s.readOnly && s.computeLeaseCacheLoaded {
		delete(s.computeLeaseCache, leaseID)
		delete(s.computeOpenLeaseIDs, leaseID)
	}
	return deleted, nil
}

func sortComputeLeasesDesc(leases []ComputeLeaseRecord) {
	sort.Slice(leases, func(i, j int) bool {
		if leases[i].CreatedAt != leases[j].CreatedAt {
			return leases[i].CreatedAt > leases[j].CreatedAt
		}
		return leases[i].LeaseID < leases[j].LeaseID
	})
}

// loadOpenComputeLeasesLocked returns all hydrated non-terminal compute leases
// (active, pending_ack, stale), bypassing terminal released/expired history.
// Safe under s.mu.RLock() (never mutates cache state).
func (s *Service) loadOpenComputeLeasesLocked(now time.Time) []ComputeLeaseRecord {
	if s.computeLeaseCol == nil {
		return nil
	}
	if !s.readOnly && s.computeLeaseCacheLoaded {
		if len(s.computeOpenLeaseIDs) == 0 {
			return nil
		}
		leases := make([]ComputeLeaseRecord, 0, len(s.computeOpenLeaseIDs))
		for id := range s.computeOpenLeaseIDs {
			if raw, ok := s.computeLeaseCache[id]; ok {
				leases = append(leases, hydrateComputeLease(cloneComputeLeaseRecord(raw), now))
			}
		}
		sortComputeLeasesDesc(leases)
		return leases
	}
	var leases []ComputeLeaseRecord
	_ = forEachDoc(s.computeLeaseCol, func(_, doc []byte) error {
		var l ComputeLeaseRecord
		if DecodeComputeLeaseRecord(doc, &l) == nil && l.LeaseID != "" && !isTerminalComputeLeaseState(l.State) {
			leases = append(leases, hydrateComputeLease(l, now))
		}
		return nil
	})
	sortComputeLeasesDesc(leases)
	return leases
}

// loadComputeLeasesLocked returns all hydrated compute leases (open + terminal).
// Safe under s.mu.RLock() (never mutates cache state).
func (s *Service) loadComputeLeasesLocked(now time.Time) []ComputeLeaseRecord {
	if s.computeLeaseCol == nil {
		return nil
	}
	if !s.readOnly && s.computeLeaseCacheLoaded {
		if len(s.computeLeaseCache) == 0 {
			return nil
		}
		leases := make([]ComputeLeaseRecord, 0, len(s.computeLeaseCache))
		for _, raw := range s.computeLeaseCache {
			leases = append(leases, hydrateComputeLease(cloneComputeLeaseRecord(raw), now))
		}
		sortComputeLeasesDesc(leases)
		return leases
	}
	var leases []ComputeLeaseRecord
	_ = forEachDoc(s.computeLeaseCol, func(_, doc []byte) error {
		var l ComputeLeaseRecord
		if DecodeComputeLeaseRecord(doc, &l) == nil && l.LeaseID != "" {
			leases = append(leases, hydrateComputeLease(l, now))
		}
		return nil
	})
	sortComputeLeasesDesc(leases)
	return leases
}

func waiterSelectorMatchesHost(w ComputeWaiterRecord, h ComputeHostRecord) bool {
	reqTags := normalizeTags(w.RequireTags)
	reqAnyTags := normalizeTags(w.RequireAnyTags)
	if !hasAllTags(h.Tags, reqTags) {
		return false
	}
	if !hasAnyTag(h.Tags, reqAnyTags) {
		return false
	}
	if deny := normalizeHostIDs(w.ExcludeHosts); len(deny) > 0 && containsString(deny, h.HostID) {
		return false
	}
	if wh := normalizeHostID(w.HostID); wh != "" {
		return wh == h.HostID
	}
	if allow := normalizeHostIDs(w.HostIDs); len(allow) > 0 {
		return containsString(allow, h.HostID)
	}
	if h.Kind == "cloud" && !w.AllowCloud && len(reqTags) == 0 && len(reqAnyTags) == 0 {
		return false
	}
	return true
}

func (s *Service) staticHostInfeasibilityReason(
	h ComputeHostRecord,
	explicitHost string,
	allowHosts, denyHosts, reqTags, reqAnyTags []string,
	allowCloud bool,
	reqSlots int,
	reqExclusive bool,
	reqEstMem float64,
	hasDedicatedActiveLAN bool,
) string {
	if explicitHost != "" && h.HostID != explicitHost {
		return "host does not match requested host_id"
	}
	if len(allowHosts) > 0 && !containsString(allowHosts, h.HostID) {
		return "host not in requested host_ids"
	}
	if len(denyHosts) > 0 && containsString(denyHosts, h.HostID) {
		return "excluded by exclude_hosts"
	}
	explicitlyTargetsHost := explicitHost == h.HostID || containsString(allowHosts, h.HostID)
	if h.Kind == "cloud" && !allowCloud && len(reqTags) == 0 && len(reqAnyTags) == 0 && !explicitlyTargetsHost {
		return "cloud host requires allow_cloud=true or require_tags"
	}
	if !hasAllTags(h.Tags, reqTags) {
		return "missing required tags"
	}
	if !hasAnyTag(h.Tags, reqAnyTags) {
		return "missing any of require_any_tags"
	}
	if reqExclusive && !h.AllowExclusive {
		return "host disallows exclusive leases"
	}
	if h.ExclusiveOnly && !reqExclusive {
		return "host is exclusive_only (e.g. isolated benchmark box)"
	}
	effectiveMaxSlots := h.MaxSlots
	effectiveMemReserveGB := h.MemReserveGB
	if explicitHost == "" && h.Kind == "lan" && s.isDaemonSelfHost(h) {
		if hasDedicatedActiveLAN && (reqExclusive || reqSlots >= 2) {
			return "daemon self-host reserves auto_pick for single-slot non-exclusive overflow while dedicated LAN hosts are active"
		}
		if effectiveMaxSlots <= 0 || effectiveMaxSlots > defaultDaemonSelfHostMaxSlots {
			effectiveMaxSlots = defaultDaemonSelfHostMaxSlots
		}
		if effectiveMemReserveGB < defaultDaemonSelfHostMemReserveGB {
			effectiveMemReserveGB = defaultDaemonSelfHostMemReserveGB
		}
	}
	if !reqExclusive && effectiveMaxSlots > 0 && reqSlots > effectiveMaxSlots {
		return fmt.Sprintf("requested slots=%d exceeds host max_slots=%d", reqSlots, effectiveMaxSlots)
	}
	if h.MemTotalGB > 0 && reqEstMem > 0 && effectiveMemReserveGB+reqEstMem > h.MemTotalGB {
		maxEstMem := math.Max(0, h.MemTotalGB-effectiveMemReserveGB)
		return fmt.Sprintf("requested est_mem_gb=%.1fGB + reserve=%.1fGB (%.1fGB) exceeds host mem_total=%.1fGB (max est_mem_gb=%.1fGB)",
			reqEstMem, effectiveMemReserveGB, effectiveMemReserveGB+reqEstMem, h.MemTotalGB, maxEstMem)
	}
	return ""
}

func (s *Service) hasStaticallyFeasibleHost(
	hosts []ComputeHostRecord,
	explicitHost string,
	allowHosts, denyHosts, reqTags, reqAnyTags []string,
	allowCloud bool,
	reqSlots int,
	reqExclusive bool,
	reqEstMem float64,
	nowUnix int64,
) (bool, string) {
	hasDedicatedActiveLAN := s.hasNonSelfActiveLANHost(hosts, nowUnix)
	if explicitHost != "" {
		for _, h := range hosts {
			if h.HostID != explicitHost {
				continue
			}
			if s.isHostExpired(h, nowUnix) {
				return false, fmt.Sprintf("ephemeral host %q has expired", explicitHost)
			}
			if reason := s.staticHostInfeasibilityReason(h, explicitHost, allowHosts, denyHosts, reqTags, reqAnyTags, allowCloud, reqSlots, reqExclusive, reqEstMem, hasDedicatedActiveLAN); reason != "" {
				return false, fmt.Sprintf("host %q cannot satisfy request: %s", explicitHost, reason)
			}
			return true, ""
		}
		return false, fmt.Sprintf("host %q is not registered", explicitHost)
	}

	nonExpired := 0
	matchedAllow := 0
	var reasons []string
	for _, h := range hosts {
		if s.isHostExpired(h, nowUnix) {
			continue
		}
		nonExpired++
		if len(allowHosts) > 0 && !containsString(allowHosts, h.HostID) {
			continue
		}
		matchedAllow++
		reason := s.staticHostInfeasibilityReason(h, "", allowHosts, denyHosts, reqTags, reqAnyTags, allowCloud, reqSlots, reqExclusive, reqEstMem, hasDedicatedActiveLAN)
		if reason == "" {
			return true, ""
		}
		reasons = append(reasons, fmt.Sprintf("%s: %s", h.HostID, reason))
	}
	if nonExpired == 0 {
		return false, "no registered compute hosts available"
	}
	if len(allowHosts) > 0 && matchedAllow == 0 {
		return false, fmt.Sprintf("none of requested host_ids %v are registered", allowHosts)
	}
	return false, fmt.Sprintf("no registered compute host can satisfy request (%s)", strings.Join(reasons, "; "))
}

func (s *Service) waiterMatchesHostForDrain(w ComputeWaiterRecord, h ComputeHostRecord, hasDedicatedActiveLAN bool) bool {
	return s.staticHostInfeasibilityReason(
		h,
		normalizeHostID(w.HostID),
		normalizeHostIDs(w.HostIDs),
		normalizeHostIDs(w.ExcludeHosts),
		normalizeTags(w.RequireTags),
		normalizeTags(w.RequireAnyTags),
		w.AllowCloud,
		w.Slots,
		w.Exclusive,
		w.EstMemGB,
		hasDedicatedActiveLAN,
	) == ""
}

func (s *Service) exclusiveWaiterBlockingHost(waiters []ComputeWaiterRecord, h ComputeHostRecord, hasDedicatedActiveLAN bool) *ComputeWaiterRecord {
	if !h.AllowExclusive || h.Status != "active" {
		return nil
	}
	for i := range waiters {
		w := waiters[i]
		if !w.Exclusive {
			continue
		}
		if s.waiterMatchesHostForDrain(w, h, hasDedicatedActiveLAN) {
			return &w
		}
	}
	return nil
}

// starvedMultiSlotWaiterBlockingHost returns a queued non-exclusive multi-slot
// waiter (e.g. 2-slot go-test-race) that matches h and has already waited at
// least DefaultComputeUnitLeaseTTLSec, so 1-slot fast-lane backfill yields and
// lets h drain/offer without starving or sniping the aged waiter (including when
// a blocking lease expires between waitlist sweeps).
func (s *Service) starvedMultiSlotWaiterBlockingHost(waiters []ComputeWaiterRecord, h ComputeHostRecord, nowUnix int64, hasDedicatedActiveLAN bool) *ComputeWaiterRecord {
	if h.Status != "active" {
		return nil
	}
	for i := range waiters {
		w := waiters[i]
		if w.Exclusive || w.Slots < 2 {
			continue
		}
		if w.CreatedAt <= 0 || nowUnix-w.CreatedAt < DefaultComputeUnitLeaseTTLSec {
			continue
		}
		if !s.waiterMatchesHostForDrain(w, h, hasDedicatedActiveLAN) {
			continue
		}
		return &w
	}
	return nil
}

func (s *Service) evaluateHostsLocked(req ComputeAcquireInput, now time.Time) []ComputeHostStatus {
	return s.evaluateHostsWithWaitersLocked(req, now, s.loadComputeWaitersLocked(now))
}

func (s *Service) evaluateHostsWithWaitersLocked(req ComputeAcquireInput, now time.Time, waitersAhead []ComputeWaiterRecord) []ComputeHostStatus {
	nowUnix := now.Unix()
	hosts := s.loadComputeHostsLocked()
	leases := s.loadOpenComputeLeasesLocked(now)

	wd := resolveWorkloadDefaults(req.Workload)
	reqSlots := req.Slots
	if reqSlots <= 0 {
		reqSlots = wd.Slots
	}
	reqExclusive := wd.Exclusive
	if req.Exclusive != nil {
		reqExclusive = *req.Exclusive
	}
	reqEstMem := req.EstMemGB
	if reqEstMem <= 0 {
		reqEstMem = wd.EstMemGB
	}
	preferTags := req.PreferTags
	if len(preferTags) == 0 {
		preferTags = wd.PreferTags
	}
	allowHosts := normalizeHostIDs(req.HostIDs)
	denyHosts := normalizeHostIDs(req.ExcludeHosts)
	reqHostID := normalizeHostID(req.HostID)
	reqTags := normalizeTags(req.RequireTags)
	reqAnyTags := normalizeTags(req.RequireAnyTags)

	activeByHost := make(map[string][]ComputeLeaseRecord)
	staleByHost := make(map[string][]ComputeLeaseRecord)
	for _, l := range leases {
		switch l.State {
		case "active":
			activeByHost[l.HostID] = append(activeByHost[l.HostID], l)
		case "pending_ack":
			if l.AckDeadline == 0 || nowUnix <= l.AckDeadline {
				activeByHost[l.HostID] = append(activeByHost[l.HostID], l)
			}
		case "stale":
			staleByHost[l.HostID] = append(staleByHost[l.HostID], l)
		}
	}

	hasDedicatedActiveLAN := s.hasNonSelfActiveLANHost(hosts, nowUnix)
	out := make([]ComputeHostStatus, 0, len(hosts))
	for _, h := range hosts {
		protectSelfHost := reqHostID == "" && h.Kind == "lan" && s.isDaemonSelfHost(h)
		effectiveMaxSlots := h.MaxSlots
		effectiveMemReserveGB := h.MemReserveGB
		effectiveInteractiveBias := h.InteractiveBias
		if protectSelfHost {
			if effectiveMaxSlots <= 0 || effectiveMaxSlots > defaultDaemonSelfHostMaxSlots {
				effectiveMaxSlots = defaultDaemonSelfHostMaxSlots
			}
			if effectiveMemReserveGB < defaultDaemonSelfHostMemReserveGB {
				effectiveMemReserveGB = defaultDaemonSelfHostMemReserveGB
			}
			if effectiveInteractiveBias < defaultDaemonSelfHostBias {
				effectiveInteractiveBias = defaultDaemonSelfHostBias
			}
		}

		st := ComputeHostStatus{
			Host:         h,
			ActiveLeases: activeByHost[h.HostID],
			StaleLeases:  staleByHost[h.HostID],
		}
		var pendingAckMemGB float64
		for _, l := range st.ActiveLeases {
			if l.Exclusive {
				st.ExclusiveHeld = true
				st.UsedSlots = h.MaxSlots
			} else {
				st.UsedSlots += max(1, l.Slots)
			}
			if l.State == "pending_ack" && l.EstMemGB > 0 {
				pendingAckMemGB += l.EstMemGB
			}
		}
		if st.UsedSlots > h.MaxSlots {
			st.UsedSlots = h.MaxSlots
		}
		st.AvailableSlots = max(0, h.MaxSlots-st.UsedSlots)

		// Fresh optional in-memory pressure snapshot.
		var freshPressure *ComputePressureSnapshot
		if p, ok := s.computePressure[h.HostID]; ok && nowUnix <= p.ExpiresAt {
			cp := p
			freshPressure = &cp
			st.Pressure = freshPressure
		}
		shadow := math.Round((s.shadowMemGBLocked(h.HostID, nowUnix)+pendingAckMemGB)*100) / 100
		st.ShadowMemGB = shadow
		if freshPressure != nil && freshPressure.HasMemAvail {
			eff := math.Max(0, freshPressure.MemAvailGB-shadow)
			eff = math.Round(eff*100) / 100
			st.EffectiveMemAvailGB = &eff
		}

		// Determine effective state and eligibility.
		expired := s.isHostExpired(h, nowUnix)
		health := s.computeProbeHealth[h.HostID]
		if !expired && h.Status == "active" && health.ConsecutiveFailures > 0 {
			st.ProbeFailures = health.ConsecutiveFailures
			st.ProbeError = health.LastError
		}
		unreachable := !expired && h.Status == "active" && health.Unreachable
		overloaded := false
		overloadReason := ""
		var loadRatio float64
		if freshPressure != nil {
			if h.Cores > 0 && freshPressure.Load1 > 0 {
				loadRatio = freshPressure.Load1 / float64(h.Cores)
			}
			if freshPressure.SwapPressure == "critical" {
				overloaded = true
				overloadReason = "swap_pressure=critical"
			} else if st.EffectiveMemAvailGB != nil && *st.EffectiveMemAvailGB < effectiveMemReserveGB+reqEstMem {
				overloaded = true
				overloadReason = fmt.Sprintf("mem_avail=%.1fGB < reserve+need=%.1fGB", *st.EffectiveMemAvailGB, effectiveMemReserveGB+reqEstMem)
			}
			if !overloaded && loadRatio >= defaultCPUOverloadRatio {
				overloaded = true
				overloadReason = fmt.Sprintf("cpu_load=%.2f/%d (%.2fx)", freshPressure.Load1, h.Cores, loadRatio)
			}
			if h.Cores > 0 {
				if loadRatio >= defaultUnleasedLoadWarnRatio && st.UsedSlots == 0 {
					st.UnleasedLoadWarning = fmt.Sprintf("high CPU load (%.2f/%d = %.2fx) with 0 active leases (%d stale)", freshPressure.Load1, h.Cores, loadRatio, len(st.StaleLeases))
				} else if loadRatio >= defaultCPUOverloadRatio && len(st.StaleLeases) > 0 {
					st.UnleasedLoadWarning = fmt.Sprintf("CPU overloaded (%.2f/%d = %.2fx) with %d stale lease(s) — possible orphaned process", freshPressure.Load1, h.Cores, loadRatio, len(st.StaleLeases))
				}
			}
		}

		switch {
		case expired:
			st.EffectiveState = "expired"
		case h.Status == "offline":
			st.EffectiveState = "offline"
		case h.Status == "draining":
			st.EffectiveState = "draining"
		case unreachable:
			st.EffectiveState = "unreachable"
		case st.ExclusiveHeld:
			st.EffectiveState = "bench_lock"
		case overloaded:
			st.EffectiveState = "overloaded"
		case st.UsedSlots > 0:
			st.EffectiveState = "busy"
		default:
			st.EffectiveState = "ready"
		}

		var blockingExcl *ComputeWaiterRecord
		var blockingMultiSlot *ComputeWaiterRecord
		if !reqExclusive && !req.Force {
			blockingExcl = s.exclusiveWaiterBlockingHost(waitersAhead, h, hasDedicatedActiveLAN)
			if blockingExcl == nil && wd.FastLane && reqSlots == 1 {
				blockingMultiSlot = s.starvedMultiSlotWaiterBlockingHost(waitersAhead, h, nowUnix, hasDedicatedActiveLAN)
			}
		}

		explicitlyTargetsHost := reqHostID == h.HostID || containsString(allowHosts, h.HostID)
		// Check eligibility for this request.
		st.Eligible = true
		switch {
		case expired:
			st.Eligible = false
			st.SkipReason = "ephemeral host expired"
		case h.Status != "active":
			st.Eligible = false
			st.SkipReason = "host status=" + h.Status
		case len(allowHosts) > 0 && !containsString(allowHosts, h.HostID):
			st.Eligible = false
			st.SkipReason = "host not in requested host_ids"
		case len(denyHosts) > 0 && containsString(denyHosts, h.HostID):
			st.Eligible = false
			st.SkipReason = "excluded by exclude_hosts"
		case unreachable && !req.Force:
			st.Eligible = false
			if msg := truncateProbeError(health.LastError, 80); msg != "" {
				st.SkipReason = fmt.Sprintf("unreachable (%d consecutive probe failures: %s)", health.ConsecutiveFailures, msg)
			} else {
				st.SkipReason = fmt.Sprintf("unreachable (%d consecutive probe failures)", health.ConsecutiveFailures)
			}
		case h.Kind == "cloud" && !req.AllowCloud && len(reqTags) == 0 && len(reqAnyTags) == 0 && !explicitlyTargetsHost:
			st.Eligible = false
			st.SkipReason = "cloud host requires allow_cloud=true or require_tags"
		case !hasAllTags(h.Tags, reqTags):
			st.Eligible = false
			st.SkipReason = "missing required tags"
		case !hasAnyTag(h.Tags, reqAnyTags):
			st.Eligible = false
			st.SkipReason = "missing any of require_any_tags"
		case reqExclusive && !h.AllowExclusive:
			st.Eligible = false
			st.SkipReason = "host disallows exclusive leases"
		case h.ExclusiveOnly && !reqExclusive && !req.Force:
			st.Eligible = false
			st.SkipReason = "host is exclusive_only (e.g. isolated benchmark box)"
		case protectSelfHost && hasDedicatedActiveLAN && (reqExclusive || reqSlots >= 2):
			st.Eligible = false
			st.SkipReason = "daemon self-host reserves auto_pick for single-slot non-exclusive overflow while dedicated LAN hosts are active"
		case !reqExclusive && effectiveMaxSlots > 0 && reqSlots > effectiveMaxSlots && !req.Force:
			st.Eligible = false
			st.SkipReason = fmt.Sprintf("requested slots=%d exceeds host max_slots=%d", reqSlots, effectiveMaxSlots)
		case h.MemTotalGB > 0 && reqEstMem > 0 && effectiveMemReserveGB+reqEstMem > h.MemTotalGB && !req.Force:
			st.Eligible = false
			maxEstMem := math.Max(0, h.MemTotalGB-effectiveMemReserveGB)
			st.SkipReason = fmt.Sprintf("requested est_mem_gb=%.1fGB + reserve=%.1fGB (%.1fGB) exceeds host mem_total=%.1fGB (max est_mem_gb=%.1fGB)",
				reqEstMem, effectiveMemReserveGB, effectiveMemReserveGB+reqEstMem, h.MemTotalGB, maxEstMem)
		case st.ExclusiveHeld && !req.Force:
			st.Eligible = false
			st.SkipReason = "exclusive lease held"
		case reqExclusive && st.UsedSlots > 0 && !req.Force:
			st.Eligible = false
			st.SkipReason = fmt.Sprintf("exclusive requested but %d slot(s) busy", st.UsedSlots)
		case blockingExcl != nil:
			st.Eligible = false
			st.SkipReason = fmt.Sprintf("draining for queued exclusive waiter %s", blockingExcl.AgentID)
		case blockingMultiSlot != nil:
			st.Eligible = false
			st.SkipReason = fmt.Sprintf("draining for queued multi-slot waiter %s", blockingMultiSlot.AgentID)
		case !reqExclusive && st.UsedSlots+reqSlots > effectiveMaxSlots && !req.Force:
			st.Eligible = false
			st.SkipReason = fmt.Sprintf("insufficient slots (%d/%d used, need %d)", st.UsedSlots, effectiveMaxSlots, reqSlots)
		case overloaded && !req.Force:
			st.Eligible = false
			st.SkipReason = "overloaded (" + overloadReason + ")"
		}

		// Compute score (lower is better).
		postSlots := float64(st.UsedSlots+reqSlots) / float64(max(1, effectiveMaxSlots))
		if reqExclusive {
			postSlots = float64(st.UsedSlots) / float64(max(1, effectiveMaxSlots))
		}
		var swapPenalty float64
		if freshPressure != nil {
			switch freshPressure.SwapPressure {
			case "warn":
				swapPenalty = 0.65
			case "critical":
				swapPenalty = 1.5
			}
		}
		baseScore := math.Max(postSlots, math.Max(loadRatio, swapPenalty))
		interactiveBias := effectiveInteractiveBias
		if h.Kind == "local" && interactiveBias < defaultLocalBias {
			interactiveBias = defaultLocalBias
		}
		cloudBias := 0.0
		if h.Kind == "cloud" {
			cloudBias = defaultCloudBias
		}
		tagBonus := float64(countMatchingTags(h.Tags, preferTags)) * 0.08
		st.Score = math.Round((baseScore+interactiveBias+cloudBias-tagBonus)*1000) / 1000

		// Recommended go test -p parallelism scaled by cores and pressure.
		effectiveHost := h
		effectiveHost.MaxSlots = effectiveMaxSlots
		st.RecommendedGoP = computeRecommendedGoP(effectiveHost, st.UsedSlots+reqSlots, freshPressure)

		out = append(out, st)
	}
	return out
}

func computeRecommendedGoP(h ComputeHostRecord, postUsedSlots int, p *ComputePressureSnapshot) int {
	base := 2
	if h.Cores >= 16 {
		base = 4
	} else if h.Cores >= 8 {
		base = 3
	} else if h.Cores > 0 && h.Cores <= 4 {
		base = 1
	}
	if h.Kind == "local" && base > 2 {
		base = 2
	}
	if h.MaxSlots > 0 && postUsedSlots >= h.MaxSlots {
		base = max(1, base/2)
	}
	if p != nil {
		if p.SwapPressure == "warn" || p.SwapPressure == "critical" {
			return 1
		}
		if h.Cores > 0 && p.Load1/float64(h.Cores) >= 0.75 {
			base = max(1, base/2)
		}
	}
	return max(1, base)
}

// ListComputeHosts returns all registered hosts with their live lease and pressure status.
func (s *Service) ListComputeHosts(_ context.Context) ([]ComputeHostStatus, error) {
	if s == nil {
		return nil, errors.New("coord: service not initialized")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.evaluateHostsWithWaitersLocked(ComputeAcquireInput{AllowCloud: true}, s.nowFn(), nil), nil
}

// ComputePoolSnapshot returns the full compute pool summary for /api/compute and /dashboard.
func (s *Service) ComputePoolSnapshot(_ context.Context) (ComputePoolSnapshot, error) {
	if s == nil {
		return ComputePoolSnapshot{}, errors.New("coord: service not initialized")
	}
	now := s.nowFn()
	s.mu.RLock()
	hosts := s.evaluateHostsWithWaitersLocked(ComputeAcquireInput{AllowCloud: true}, now, nil)
	waitlist := s.loadComputeWaitersLocked(now)
	s.mu.RUnlock()

	snap := ComputePoolSnapshot{
		GeneratedAtISO: now.Format(time.RFC3339),
		Hosts:          hosts,
		Waitlist:       waitlist,
		WaitlistCount:  len(waitlist),
	}
	for _, h := range hosts {
		if h.EffectiveState != "expired" && h.EffectiveState != "offline" && h.EffectiveState != "unreachable" {
			snap.TotalSlots += h.Host.MaxSlots
			snap.UsedSlots += h.UsedSlots
		}
		snap.ActiveLeases += len(h.ActiveLeases)
		snap.StaleLeases += len(h.StaleLeases)
	}
	return snap, nil
}

// RecommendComputeHost ranks hosts for a workload without acquiring a lease.
func (s *Service) RecommendComputeHost(_ context.Context, in ComputeAcquireInput) (ComputeRecommendation, error) {
	if s == nil {
		return ComputeRecommendation{}, errors.New("coord: service not initialized")
	}
	explicitHost, allowHosts, denyHosts, selErr := resolveHostSelector(in.HostID, in.HostIDs, in.ExcludeHosts)
	if selErr != nil {
		return ComputeRecommendation{}, selErr
	}
	in.HostID = explicitHost
	in.HostIDs = allowHosts
	in.ExcludeHosts = denyHosts
	in.RequireTags = normalizeTags(in.RequireTags)
	in.RequireAnyTags = normalizeTags(in.RequireAnyTags)

	now := s.nowFn()
	s.mu.Lock()
	if in.HostPressure != nil {
		s.recordPressureLocked(in.HostPressure, explicitHost, in.AgentID, now)
	}
	candidates := s.evaluateHostsLocked(in, now)
	s.mu.Unlock()

	best := pickBestCandidate(candidates, explicitHost)
	rec := ComputeRecommendation{Candidates: candidates}
	if best == nil {
		rec.Reason = "no eligible compute hosts available"
		return rec, nil
	}
	cp := *best
	rec.Recommended = &cp
	rec.RecommendedGoP = cp.RecommendedGoP
	rec.Reason = formatSelectionReason(cp, candidates)
	return rec, nil
}

func pickBestCandidate(candidates []ComputeHostStatus, explicitHostID string) *ComputeHostStatus {
	var best *ComputeHostStatus
	for i := range candidates {
		c := &candidates[i]
		if explicitHostID != "" && c.Host.HostID != explicitHostID {
			continue
		}
		if !c.Eligible {
			continue
		}
		if best == nil {
			best = c
			continue
		}
		// Strictly prefer non-local hosts (LAN/cloud) over local interactive
		// machines regardless of numeric InteractiveBias or PreferTags.
		cLocal := c.Host.Kind == "local"
		bLocal := best.Host.Kind == "local"
		if cLocal != bLocal {
			if !cLocal {
				best = c
			}
			continue
		}
		if c.Score < best.Score || (c.Score == best.Score && c.Host.HostID < best.Host.HostID) {
			best = c
		}
	}
	return best
}

func formatSelectionReason(chosen ComputeHostStatus, all []ComputeHostStatus) string {
	parts := []string{
		fmt.Sprintf("%s selected (score=%.2f, slots=%d/%d, go_p=%d)",
			chosen.Host.HostID, chosen.Score, chosen.UsedSlots, chosen.Host.MaxSlots, chosen.RecommendedGoP),
	}
	if chosen.EffectiveMemAvailGB != nil {
		parts = append(parts, fmt.Sprintf("mem_avail=%.1fGB", *chosen.EffectiveMemAvailGB))
	}
	if chosen.UnleasedLoadWarning != "" {
		parts = append(parts, "warning: "+chosen.UnleasedLoadWarning)
	}
	var skipped []string
	for _, c := range all {
		if c.Host.HostID == chosen.Host.HostID || c.Eligible || c.SkipReason == "" {
			continue
		}
		skipped = append(skipped, fmt.Sprintf("%s skipped (%s)", c.Host.HostID, c.SkipReason))
	}
	if len(skipped) > 0 {
		parts = append(parts, strings.Join(skipped, "; "))
	}
	return strings.Join(parts, "; ")
}

// AcquireComputeLease atomically selects (when auto_pick=true) and acquires a compute lease.
func (s *Service) AcquireComputeLease(_ context.Context, in ComputeAcquireInput) (ComputeLeaseResult, error) {
	if s == nil {
		return ComputeLeaseResult{}, errors.New("coord: compute collections not initialized")
	}
	if s.readOnly {
		return ComputeLeaseResult{}, errors.New("coord: store is read-only")
	}
	agentID := strings.TrimSpace(in.AgentID)
	if agentID == "" {
		return ComputeLeaseResult{}, errors.New("agent_id is required")
	}
	explicitHost, allowHosts, denyHosts, selErr := resolveHostSelector(in.HostID, in.HostIDs, in.ExcludeHosts)
	if selErr != nil {
		return ComputeLeaseResult{}, selErr
	}
	in.HostID = explicitHost
	in.HostIDs = allowHosts
	in.ExcludeHosts = denyHosts
	in.RequireTags = normalizeTags(in.RequireTags)
	in.RequireAnyTags = normalizeTags(in.RequireAnyTags)
	if !in.AutoPick && explicitHost == "" && len(allowHosts) == 0 {
		return ComputeLeaseResult{}, errors.New("host_id, host_ids, or auto_pick=true is required")
	}

	wd := resolveWorkloadDefaults(in.Workload)
	reqSlots := in.Slots
	if reqSlots <= 0 {
		reqSlots = wd.Slots
	}
	reqExclusive := wd.Exclusive
	if in.Exclusive != nil {
		reqExclusive = *in.Exclusive
	}
	reqEstMem := in.EstMemGB
	if reqEstMem <= 0 {
		reqEstMem = wd.EstMemGB
	}
	ttl := in.TTLSec
	if ttl <= 0 {
		if wd.TTLSec > 0 {
			ttl = wd.TTLSec
		} else {
			ttl = DefaultComputeLeaseTTLSec
		}
	}
	if ttl < MinLeaseTTLSec {
		ttl = MinLeaseTTLSec
	}
	if ttl > MaxLeaseTTLSec {
		ttl = MaxLeaseTTLSec
	}

	now := s.nowFn()
	nowUnix := now.Unix()
	nowISO := now.Format(time.RFC3339)

	s.mu.Lock()
	if s.computeLeaseCol == nil || s.computeHostCol == nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, errors.New("coord: compute collections not initialized")
	}
	if in.HostPressure != nil {
		s.recordPressureLocked(in.HostPressure, explicitHost, agentID, now)
	}
	if in.WaitIfBusy {
		if existingOffer := s.findMatchingPendingOfferLocked(agentID, in.SessionID, wd.Name, explicitHost, allowHosts, denyHosts, in.RequireTags, in.RequireAnyTags, in.AllowCloud, reqSlots, reqExclusive, now); existingOffer != nil {
			s.mu.Unlock()
			return ComputeLeaseResult{
				Acquired: false,
				Lease:    existingOffer,
				Reason: fmt.Sprintf("pending_ack compute lease offer %s on %s is already awaiting your accept (deadline %s); call compute_lease(action=\"accept\", lease_id=%q, agent_id=%q)",
					existingOffer.LeaseID, existingOffer.HostID, existingOffer.AckDeadlineISO, existingOffer.LeaseID, agentID),
			}, nil
		}
	}
	candidates := s.evaluateHostsLocked(in, now)
	chosen := pickBestCandidate(candidates, explicitHost)
	if chosen == nil {
		reason := "no eligible compute hosts available"
		if explicitHost != "" {
			for _, c := range candidates {
				if c.Host.HostID == explicitHost && c.SkipReason != "" {
					reason = fmt.Sprintf("host %q unavailable: %s", explicitHost, c.SkipReason)
					break
				}
			}
		}
		if in.WaitIfBusy {
			hosts, hostsErr := s.loadComputeHostsStrictLocked()
			if hostsErr != nil {
				s.mu.Unlock()
				return ComputeLeaseResult{}, hostsErr
			}
			feasible, infeasibleReason := s.hasStaticallyFeasibleHost(
				hosts,
				explicitHost,
				allowHosts,
				denyHosts,
				in.RequireTags,
				in.RequireAnyTags,
				in.AllowCloud,
				reqSlots,
				reqExclusive,
				reqEstMem,
				nowUnix,
			)
			if !feasible {
				s.mu.Unlock()
				return ComputeLeaseResult{
					Acquired:   false,
					Queued:     false,
					Reason:     fmt.Sprintf("unfillable compute request — not queued: %s (adjust est_mem_gb/slots/selectors or register a matching host)", infeasibleReason),
					Candidates: candidates,
				}, nil
			}
			waiter, pos, wErr := s.enqueueComputeWaiterLocked(in, wd, reqSlots, reqExclusive, reqEstMem, ttl, now)
			s.mu.Unlock()
			if wErr != nil {
				return ComputeLeaseResult{}, wErr
			}
			_ = s.flushUnlocked()
			watchAfterID := MessageCursorAt(now)
			return ComputeLeaseResult{
				Acquired:      false,
				Queued:        true,
				Waiter:        &waiter,
				QueuePosition: pos,
				WatchAfterID:  watchAfterID,
				Reason: fmt.Sprintf("%s; queued in FIFO waitlist at position %d (waiter_id=%s). Arm `watch_messages.py --agent-id %s --once --no-replay --after-id %s` and call `compute_lease(action=\"accept\", lease_id=...)` within %ds when offered.",
					reason, pos, waiter.WaiterID, agentID, watchAfterID, DefaultComputeAckTimeoutSec),
				Candidates: candidates,
			}, nil
		}
		s.mu.Unlock()
		return ComputeLeaseResult{
			Acquired:   false,
			Reason:     reason,
			Candidates: candidates,
		}, nil
	}

	expUnix := nowUnix + ttl
	nextAffirmAt := nowUnix + DefaultComputeAffirmIntervalSec
	rec := ComputeLeaseRecord{
		LeaseID:         newComputeLeaseID(),
		HostID:          chosen.Host.HostID,
		HolderAgentID:   agentID,
		HolderLower:     strings.ToLower(agentID),
		HolderSessionID: strings.TrimSpace(in.SessionID),
		Repo:            strings.TrimSpace(in.Repo),
		TaskRef:         strings.TrimSpace(in.TaskRef),
		Workload:        wd.Name,
		Slots:           reqSlots,
		Exclusive:       reqExclusive,
		EstMemGB:        reqEstMem,
		State:           "active",
		ExpiresInSec:    ttl,
		CreatedAt:       nowUnix,
		CreatedAtISO:    nowISO,
		UpdatedAt:       nowUnix,
		UpdatedAtISO:    nowISO,
		ExpiresAt:       expUnix,
		ExpiresAtISO:    time.Unix(expUnix, 0).UTC().Format(time.RFC3339),
		TTLSec:          ttl,
		LastAffirmedAt:  nowUnix,
		NextAffirmAt:    nextAffirmAt,
		NextAffirmISO:   time.Unix(nextAffirmAt, 0).UTC().Format(time.RFC3339),
		AffirmInSec:     DefaultComputeAffirmIntervalSec,
	}
	if err := s.putComputeLeaseLocked(rec); err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	// Atomically remove any matching queued waiter or expired pending_ack offer
	// now fulfilled by this direct grant.
	s.removeMatchingWaitersForGrantLocked(agentID, in.SessionID, wd.Name, chosen.Host, reqSlots, reqExclusive, now)
	// Record 20s pending-reservation shadow in memory to prevent thundering herds.
	s.recordComputeShadowLocked(chosen.Host.HostID, reqEstMem, nowUnix)
	hostCopy := chosen.Host
	reason := formatSelectionReason(*chosen, candidates)
	recGoP := chosen.RecommendedGoP
	s.mu.Unlock()

	_ = s.flushUnlocked()
	return ComputeLeaseResult{
		Acquired:       true,
		Lease:          &rec,
		Host:           &hostCopy,
		RecommendedGoP: recGoP,
		Reason:         reason,
	}, nil
}

// HeartbeatComputeLease extends an active compute lease.
func (s *Service) HeartbeatComputeLease(_ context.Context, in ComputeHeartbeatInput) (ComputeLeaseResult, error) {
	if s == nil {
		return ComputeLeaseResult{}, errors.New("coord: compute lease collection not initialized")
	}
	if s.readOnly {
		return ComputeLeaseResult{}, errors.New("coord: store is read-only")
	}
	lid := strings.TrimSpace(in.LeaseID)
	if lid == "" {
		return ComputeLeaseResult{}, errors.New("lease_id is required")
	}
	now := s.nowFn()
	nowUnix := now.Unix()

	s.mu.Lock()
	if s.computeLeaseCol == nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, errors.New("coord: compute lease collection not initialized")
	}
	rec, found, err := s.getComputeLeaseLocked(lid)
	if err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	if !found {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q not found", lid)
	}
	if in.HostPressure != nil {
		s.recordPressureLocked(in.HostPressure, rec.HostID, firstNonEmpty(in.AgentID, rec.HolderAgentID), now)
	}
	hydrated := hydrateComputeLease(rec, now)
	if rec.State == "released" || rec.State == "expired" {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q is already %s", lid, rec.State)
	}
	if rec.State == "pending_ack" {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q is pending_ack; call action=accept within ack_deadline", lid)
	}
	aid := strings.TrimSpace(in.AgentID)
	if aid != "" && !strings.EqualFold(aid, rec.HolderAgentID) {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("NOT_LEASE_HOLDER: compute lease %q is held by %q, not %q", lid, rec.HolderAgentID, aid)
	}
	if (rec.AffirmDeadline > 0 && nowUnix > rec.AffirmDeadline) || (hydrated.State == "stale" && rec.AffirmDeadline > 0) {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("AFFIRM_REQUIRED: compute lease %q missed its 20m affirmation deadline (%s); inspect your job on %s and re-acquire or release", lid, rec.AffirmDeadlineISO, rec.HostID)
	}
	ttl := in.TTLSec
	if ttl <= 0 {
		ttl = rec.TTLSec
	}
	if ttl <= 0 {
		ttl = DefaultComputeLeaseTTLSec
	}
	if ttl < MinLeaseTTLSec {
		ttl = MinLeaseTTLSec
	}
	if ttl > MaxLeaseTTLSec {
		ttl = MaxLeaseTTLSec
	}
	rec.State = "active"
	rec.TTLSec = ttl
	rec.UpdatedAt = nowUnix
	rec.UpdatedAtISO = now.Format(time.RFC3339)
	rec.ExpiresAt = nowUnix + ttl
	rec.ExpiresAtISO = time.Unix(rec.ExpiresAt, 0).UTC().Format(time.RFC3339)
	if strings.TrimSpace(in.TaskRef) != "" {
		rec.TaskRef = strings.TrimSpace(in.TaskRef)
	}
	if err := s.putComputeLeaseLocked(rec); err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	s.mu.Unlock()
	_ = s.flushUnlocked()
	rec = hydrateComputeLease(rec, now)
	res := ComputeLeaseResult{Renewed: true, Lease: &rec}
	if rec.NextAffirmAt > 0 && nowUnix >= rec.NextAffirmAt {
		res.Reason = fmt.Sprintf("WARNING: 20m affirmation due (deadline %s); inspect your running job on %s and call compute_lease(action=\"affirm\", lease_id=%q, agent_id=%q, reason=\"<progress/ETA>\") or release it", rec.AffirmDeadlineISO, rec.HostID, lid, rec.HolderAgentID)
	}
	return res, nil
}

// AffirmComputeLease records an explicit 20-minute check-in affirmation for an active compute lease.
func (s *Service) AffirmComputeLease(_ context.Context, in ComputeAffirmInput) (ComputeLeaseResult, error) {
	if s == nil {
		return ComputeLeaseResult{}, errors.New("coord: compute lease collection not initialized")
	}
	if s.readOnly {
		return ComputeLeaseResult{}, errors.New("coord: store is read-only")
	}
	lid := strings.TrimSpace(in.LeaseID)
	if lid == "" {
		return ComputeLeaseResult{}, errors.New("lease_id is required")
	}
	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		return ComputeLeaseResult{}, errors.New("reason is required to affirm a compute lease (describe observed job progress/ETA)")
	}
	now := s.nowFn()
	nowUnix := now.Unix()

	s.mu.Lock()
	if s.computeLeaseCol == nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, errors.New("coord: compute lease collection not initialized")
	}
	rec, found, err := s.getComputeLeaseLocked(lid)
	if err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	if !found {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q not found", lid)
	}
	if in.HostPressure != nil {
		s.recordPressureLocked(in.HostPressure, rec.HostID, firstNonEmpty(in.AgentID, rec.HolderAgentID), now)
	}
	aid := strings.TrimSpace(in.AgentID)
	if aid != "" && !strings.EqualFold(aid, rec.HolderAgentID) {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("NOT_LEASE_HOLDER: compute lease %q is held by %q, not %q", lid, rec.HolderAgentID, aid)
	}
	hydrated := hydrateComputeLease(rec, now)
	if hydrated.State == "released" || hydrated.State == "expired" {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q is already %s", lid, hydrated.State)
	}
	if hydrated.State == "pending_ack" {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q is pending_ack; call action=accept within ack_deadline", lid)
	}
	if hydrated.State == "stale" {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q is already stale; re-acquire if still needed", lid)
	}
	ttl := in.TTLSec
	if ttl <= 0 {
		ttl = rec.TTLSec
	}
	if ttl <= 0 {
		ttl = DefaultComputeLeaseTTLSec
	}
	if ttl < MinLeaseTTLSec {
		ttl = MinLeaseTTLSec
	}
	if ttl > MaxLeaseTTLSec {
		ttl = MaxLeaseTTLSec
	}
	rec.State = "active"
	rec.LastAffirmedAt = nowUnix
	rec.NextAffirmAt = nowUnix + DefaultComputeAffirmIntervalSec
	rec.NextAffirmISO = time.Unix(rec.NextAffirmAt, 0).UTC().Format(time.RFC3339)
	rec.AffirmDeadline = 0
	rec.AffirmDeadlineISO = ""
	rec.AffirmReminderSentAt = 0
	rec.AffirmCount++
	rec.LastAffirmReason = trimRunes(reason, 240)
	rec.TTLSec = ttl
	rec.UpdatedAt = nowUnix
	rec.UpdatedAtISO = now.Format(time.RFC3339)
	rec.ExpiresAt = nowUnix + ttl
	rec.ExpiresAtISO = time.Unix(rec.ExpiresAt, 0).UTC().Format(time.RFC3339)
	if strings.TrimSpace(in.SessionID) != "" {
		rec.HolderSessionID = strings.TrimSpace(in.SessionID)
	}
	if err := s.putComputeLeaseLocked(rec); err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	s.mu.Unlock()
	_ = s.flushUnlocked()
	rec = hydrateComputeLease(rec, now)
	return ComputeLeaseResult{
		Affirmed: true,
		Renewed:  true,
		Lease:    &rec,
		Reason:   fmt.Sprintf("affirmed compute lease %s on %s (affirm #%d; next check-in at %s)", lid, rec.HostID, rec.AffirmCount, rec.NextAffirmISO),
	}, nil
}

// ReleaseComputeLease releases a compute lease.
func (s *Service) ReleaseComputeLease(_ context.Context, in ComputeReleaseInput) (ComputeLeaseResult, error) {
	if s == nil {
		return ComputeLeaseResult{}, errors.New("coord: compute lease collection not initialized")
	}
	if s.readOnly {
		return ComputeLeaseResult{}, errors.New("coord: store is read-only")
	}
	lid := strings.TrimSpace(in.LeaseID)
	if lid == "" {
		return ComputeLeaseResult{}, errors.New("lease_id is required")
	}
	now := s.nowFn()

	s.mu.Lock()
	if s.computeLeaseCol == nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, errors.New("coord: compute lease collection not initialized")
	}
	rec, found, err := s.getComputeLeaseLocked(lid)
	if err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	if !found {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q not found", lid)
	}
	rec = hydrateComputeLease(rec, now)
	aid := strings.TrimSpace(in.AgentID)
	if !in.Force && (rec.State == "active" || rec.State == "pending_ack") {
		if aid != "" && !strings.EqualFold(aid, rec.HolderAgentID) {
			s.mu.Unlock()
			return ComputeLeaseResult{}, fmt.Errorf("NOT_LEASE_HOLDER: compute lease %q is held by %q, not %q", lid, rec.HolderAgentID, aid)
		}
		if rec.State == "pending_ack" && waiterSessionsConflict(rec.HolderSessionID, in.SessionID) {
			s.mu.Unlock()
			return ComputeLeaseResult{}, fmt.Errorf("NOT_LEASE_HOLDER: compute lease offer %q belongs to %q, not %q", lid, rec.HolderAgentID, aid)
		}
	}
	rec.State = "released"
	rec.AckDeadline = 0
	rec.AckDeadlineISO = ""
	rec.AckInSec = 0
	rec.WaiterMeta = nil
	rec.UpdatedAt = now.Unix()
	rec.UpdatedAtISO = now.Format(time.RFC3339)
	if err := s.putComputeLeaseLocked(rec); err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	msgs, _ := s.advanceWaitlistLocked(now)
	s.mu.Unlock()
	_ = s.flushUnlocked()
	s.sendWaitlistMessages(context.Background(), msgs)
	rec = hydrateComputeLease(rec, now)
	return ComputeLeaseResult{Released: true, Lease: &rec}, nil
}

// OverrideComputeLease forcefully releases a compute lease with an audited override reason.
func (s *Service) OverrideComputeLease(_ context.Context, in ComputeOverrideInput) (ComputeLeaseResult, error) {
	if s == nil {
		return ComputeLeaseResult{}, errors.New("coord: compute lease collection not initialized")
	}
	if s.readOnly {
		return ComputeLeaseResult{}, errors.New("coord: store is read-only")
	}
	lid := strings.TrimSpace(in.LeaseID)
	if lid == "" {
		return ComputeLeaseResult{}, errors.New("lease_id is required")
	}
	if strings.TrimSpace(in.Reason) == "" {
		return ComputeLeaseResult{}, errors.New("reason is required for override")
	}
	now := s.nowFn()
	nowUnix := now.Unix()
	nowISO := now.Format(time.RFC3339)

	s.mu.Lock()
	if s.computeLeaseCol == nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, errors.New("coord: compute lease collection not initialized")
	}
	rec, found, err := s.getComputeLeaseLocked(lid)
	if err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	if !found {
		s.mu.Unlock()
		return ComputeLeaseResult{}, fmt.Errorf("compute lease %q not found", lid)
	}
	rec = hydrateComputeLease(rec, now)
	rec.Overrides = append(rec.Overrides, LeaseOverrideEvent{
		Kind:            "explicit_override",
		PreviousHolder:  rec.HolderAgentID,
		PreviousLeaseID: rec.LeaseID,
		PreviousState:   rec.State,
		OverriddenBy:    strings.TrimSpace(in.AgentID),
		Reason:          strings.TrimSpace(in.Reason),
		At:              nowUnix,
		AtISO:           nowISO,
	})
	if len(rec.Overrides) > maxOverrideHistory {
		rec.Overrides = rec.Overrides[len(rec.Overrides)-maxOverrideHistory:]
	}
	rec.State = "released"
	rec.AckDeadline = 0
	rec.AckDeadlineISO = ""
	rec.AckInSec = 0
	rec.WaiterMeta = nil
	rec.UpdatedAt = nowUnix
	rec.UpdatedAtISO = nowISO
	if err := s.putComputeLeaseLocked(rec); err != nil {
		s.mu.Unlock()
		return ComputeLeaseResult{}, err
	}
	msgs, _ := s.advanceWaitlistLocked(now)
	s.mu.Unlock()
	_ = s.flushUnlocked()
	s.sendWaitlistMessages(context.Background(), msgs)
	rec = hydrateComputeLease(rec, now)
	return ComputeLeaseResult{Overridden: true, Lease: &rec}, nil
}

// ListComputeLeases returns compute leases filtered by host, agent, and state.
func (s *Service) ListComputeLeases(_ context.Context, hostID, agentID, status string) ([]ComputeLeaseRecord, error) {
	if s == nil {
		return nil, errors.New("coord: service not initialized")
	}
	hid := normalizeHostID(hostID)
	aid := strings.ToLower(strings.TrimSpace(agentID))
	st := strings.ToLower(strings.TrimSpace(status))
	if st == "" {
		st = "open"
	}

	s.mu.RLock()
	var all []ComputeLeaseRecord
	switch st {
	case "open", "active", "pending_ack", "stale":
		all = s.loadOpenComputeLeasesLocked(s.nowFn())
	default:
		all = s.loadComputeLeasesLocked(s.nowFn())
	}
	s.mu.RUnlock()

	var out []ComputeLeaseRecord
	for _, l := range all {
		if hid != "" && l.HostID != hid {
			continue
		}
		if aid != "" && strings.ToLower(l.HolderAgentID) != aid {
			continue
		}
		switch st {
		case "all":
		case "open":
			if l.State != "active" && l.State != "pending_ack" && l.State != "stale" {
				continue
			}
		default:
			if l.State != st {
				continue
			}
		}
		out = append(out, l)
	}
	return out, nil
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}
