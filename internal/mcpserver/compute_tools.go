package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/coord"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// StartComputeWaitlistSweeper runs a periodic background sweeper (default 5s)
// against the server's active coord.Service so both single-repo and multi-repo
// daemons expire stale waiters and advance pending_ack offers.
func (s *Server) StartComputeWaitlistSweeper(ctx context.Context, cfg coord.ComputeWaitlistSweeperConfig) func() {
	if s == nil {
		return func() {}
	}
	if cfg.Interval <= 0 {
		cfg.Interval = coord.DefaultComputeWaitlistSweepInterval
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(cfg.Interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c, err := s.activeCoord()
				if err != nil || c == nil {
					continue
				}
				if err := c.AdvanceComputeWaitlist(ctx); err != nil && cfg.Logf != nil && ctx.Err() == nil {
					cfg.Logf("compute waitlist sweep error: %v", err)
				}
			}
		}
	}()
	return wg.Wait
}

type computeHostParams struct {
	Action          string   `json:"action"`
	HostID          string   `json:"host_id"`
	OS              string   `json:"os"`
	Arch            string   `json:"arch"`
	SSHTarget       string   `json:"ssh_target"`
	Kind            string   `json:"kind"`
	Tags            []string `json:"tags"`
	Provider        string   `json:"provider"`
	InstanceType    string   `json:"instance_type"`
	InstanceID      string   `json:"instance_id"`
	Region          string   `json:"region"`
	HourlyCostUSD   float64  `json:"hourly_cost_usd"`
	Ephemeral       *bool    `json:"ephemeral"`
	TTLSec          int64    `json:"ttl_sec"`
	Cores           int      `json:"cores"`
	MemTotalGB      float64  `json:"mem_total_gb"`
	MaxSlots        int      `json:"max_slots"`
	MemReserveGB    *float64 `json:"mem_reserve_gb"`
	InteractiveBias *float64 `json:"interactive_bias"`
	AllowExclusive  *bool    `json:"allow_exclusive"`
	ExclusiveOnly   *bool    `json:"exclusive_only"`
	Status          string   `json:"status"`
	Notes           string   `json:"notes"`
	// Optional report_pressure fields
	MemAvailGB   *float64 `json:"mem_avail_gb"`
	SwapPressure string   `json:"swap_pressure"`
	Load1        float64  `json:"load1"`
	ReportedBy   string   `json:"reported_by"`
}

type computeLeaseParams struct {
	Action         string                      `json:"action"`
	LeaseID        string                      `json:"lease_id"`
	HostID         string                      `json:"host_id"`
	HostIDs        []string                    `json:"host_ids"`
	ExcludeHosts   []string                    `json:"exclude_hosts"`
	AutoPick       bool                        `json:"auto_pick"`
	AgentID        string                      `json:"agent_id"`
	SessionID      string                      `json:"session_id"`
	Repo           string                      `json:"repo"`
	TaskRef        string                      `json:"task_ref"`
	Workload       string                      `json:"workload"` // go-test-unit (slots=1, est_mem_gb=2, default ttl=300s fast-lane) | go-test-light | go-build | go-test-race | bench | custom
	Slots          int                         `json:"slots"`
	Exclusive      *bool                       `json:"exclusive"`
	EstMemGB       float64                     `json:"est_mem_gb"`
	AllowCloud     bool                        `json:"allow_cloud"`
	PreferTags     []string                    `json:"prefer_tags"`
	RequireTags    []string                    `json:"require_tags"`
	RequireAnyTags []string                    `json:"require_any_tags"`
	Force          bool                        `json:"force"`
	TTLSec         int64                       `json:"ttl_sec"`
	WaitIfBusy     bool                        `json:"wait_if_busy"`
	WaitTTLSec     int64                       `json:"wait_ttl_sec"`
	WaiterID       string                      `json:"waiter_id"`
	Reason         string                      `json:"reason"`
	IncludeStale   bool                        `json:"include_stale"`
	Status         string                      `json:"status"`
	HostPressure   *coord.ComputePressureInput `json:"host_pressure"`
}

func decodeComputePressureInput(data []byte, out *coord.ComputePressureInput) error {
	*out = coord.ComputePressureInput{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "host_id":
			out.HostID, err = jsoncodec.String(val, dt, &scratch)
		case "mem_avail_gb":
			out.MemAvailGB, err = jsoncodec.Float64Ptr(val, dt)
		case "swap_pressure":
			out.SwapPressure, err = jsoncodec.String(val, dt, &scratch)
		case "load1":
			out.Load1, err = jsoncodec.Float64(val, dt)
		case "reported_by":
			out.ReportedBy, err = jsoncodec.String(val, dt, &scratch)
		case "ttl_sec":
			out.TTLSec, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}

func decodeComputeHostParams(data []byte, out *computeHostParams) error {
	*out = computeHostParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "action":
			out.Action, err = jsoncodec.String(val, dt, &scratch)
		case "host_id", "host", "id":
			out.HostID, err = jsoncodec.String(val, dt, &scratch)
		case "os":
			out.OS, err = jsoncodec.String(val, dt, &scratch)
		case "arch":
			out.Arch, err = jsoncodec.String(val, dt, &scratch)
		case "ssh_target":
			out.SSHTarget, err = jsoncodec.String(val, dt, &scratch)
		case "kind":
			out.Kind, err = jsoncodec.String(val, dt, &scratch)
		case "tags":
			out.Tags, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "provider":
			out.Provider, err = jsoncodec.String(val, dt, &scratch)
		case "instance_type":
			out.InstanceType, err = jsoncodec.String(val, dt, &scratch)
		case "instance_id":
			out.InstanceID, err = jsoncodec.String(val, dt, &scratch)
		case "region":
			out.Region, err = jsoncodec.String(val, dt, &scratch)
		case "hourly_cost_usd":
			out.HourlyCostUSD, err = jsoncodec.Float64(val, dt)
		case "ephemeral":
			out.Ephemeral, err = jsoncodec.BoolPtr(val, dt)
		case "ttl_sec":
			out.TTLSec, err = jsoncodec.Int64(val, dt)
		case "cores":
			var v int64
			v, err = jsoncodec.Int64(val, dt)
			out.Cores = int(v)
		case "mem_total_gb":
			out.MemTotalGB, err = jsoncodec.Float64(val, dt)
		case "max_slots":
			var v int64
			v, err = jsoncodec.Int64(val, dt)
			out.MaxSlots = int(v)
		case "mem_reserve_gb":
			out.MemReserveGB, err = jsoncodec.Float64Ptr(val, dt)
		case "interactive_bias":
			out.InteractiveBias, err = jsoncodec.Float64Ptr(val, dt)
		case "allow_exclusive":
			out.AllowExclusive, err = jsoncodec.BoolPtr(val, dt)
		case "exclusive_only":
			out.ExclusiveOnly, err = jsoncodec.BoolPtr(val, dt)
		case "status":
			out.Status, err = jsoncodec.String(val, dt, &scratch)
		case "notes":
			out.Notes, err = jsoncodec.String(val, dt, &scratch)
		case "mem_avail_gb":
			out.MemAvailGB, err = jsoncodec.Float64Ptr(val, dt)
		case "swap_pressure":
			out.SwapPressure, err = jsoncodec.String(val, dt, &scratch)
		case "load1":
			out.Load1, err = jsoncodec.Float64(val, dt)
		case "reported_by", "agent_id":
			out.ReportedBy, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

func decodeComputeLeaseParams(data []byte, out *computeLeaseParams) error {
	*out = computeLeaseParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "action":
			out.Action, err = jsoncodec.String(val, dt, &scratch)
		case "lease_id":
			out.LeaseID, err = jsoncodec.String(val, dt, &scratch)
		case "host_id", "host":
			out.HostID, err = jsoncodec.String(val, dt, &scratch)
		case "host_ids":
			out.HostIDs, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "exclude_hosts":
			out.ExcludeHosts, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "auto_pick":
			out.AutoPick, err = jsoncodec.Bool(val, dt)
		case "agent_id":
			out.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			out.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			out.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "workload":
			out.Workload, err = jsoncodec.String(val, dt, &scratch)
		case "slots":
			var v int64
			v, err = jsoncodec.Int64(val, dt)
			out.Slots = int(v)
		case "exclusive":
			out.Exclusive, err = jsoncodec.BoolPtr(val, dt)
		case "est_mem_gb":
			out.EstMemGB, err = jsoncodec.Float64(val, dt)
		case "allow_cloud":
			out.AllowCloud, err = jsoncodec.Bool(val, dt)
		case "prefer_tags":
			out.PreferTags, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "require_tags":
			out.RequireTags, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "require_any_tags":
			out.RequireAnyTags, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "force":
			out.Force, err = jsoncodec.Bool(val, dt)
		case "ttl_sec":
			out.TTLSec, err = jsoncodec.Int64(val, dt)
		case "wait_if_busy":
			out.WaitIfBusy, err = jsoncodec.Bool(val, dt)
		case "wait_ttl_sec":
			out.WaitTTLSec, err = jsoncodec.Int64(val, dt)
		case "waiter_id":
			out.WaiterID, err = jsoncodec.String(val, dt, &scratch)
		case "reason", "summary":
			out.Reason, err = jsoncodec.String(val, dt, &scratch)
		case "include_stale":
			out.IncludeStale, err = jsoncodec.Bool(val, dt)
		case "status":
			out.Status, err = jsoncodec.String(val, dt, &scratch)
		case "host_pressure":
			if dt == jsonparser.Null {
				out.HostPressure = nil
			} else if dt != jsonparser.Object {
				err = fmt.Errorf("expected host_pressure object, got %s", dt)
			} else {
				var p coord.ComputePressureInput
				if pErr := decodeComputePressureInput(val, &p); pErr != nil {
					err = pErr
				} else {
					out.HostPressure = &p
				}
			}
		}
		return err
	})
}

func (s *Server) handleComputeHostTool(ctx context.Context, args []byte) toolCallResult {
	var params computeHostParams
	if err := decodeComputeHostParams(args, &params); err != nil {
		return errToolResult("invalid arguments for compute_host: " + err.Error())
	}
	coordSvc, err := s.activeCoord()
	if err != nil {
		return errToolResult(err.Error())
	}
	meta := agentMetaFromContext(ctx)
	action := strings.ToLower(strings.TrimSpace(params.Action))
	if action == "" {
		action = "list"
	}
	switch action {
	case "list":
		snap, err := coordSvc.ComputePoolSnapshot(ctx)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(snap)
	case "register", "update", "upsert":
		rec, err := coordSvc.RegisterComputeHost(ctx, coord.RegisterComputeHostInput{
			HostID:          params.HostID,
			OS:              params.OS,
			Arch:            params.Arch,
			SSHTarget:       params.SSHTarget,
			Kind:            params.Kind,
			Tags:            params.Tags,
			Provider:        params.Provider,
			InstanceType:    params.InstanceType,
			InstanceID:      params.InstanceID,
			Region:          params.Region,
			HourlyCostUSD:   params.HourlyCostUSD,
			Ephemeral:       params.Ephemeral,
			TTLSec:          params.TTLSec,
			Cores:           params.Cores,
			MemTotalGB:      params.MemTotalGB,
			MaxSlots:        params.MaxSlots,
			MemReserveGB:    params.MemReserveGB,
			InteractiveBias: params.InteractiveBias,
			AllowExclusive:  params.AllowExclusive,
			ExclusiveOnly:   params.ExclusiveOnly,
			Status:          params.Status,
			Notes:           params.Notes,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(rec)
	case "drain":
		rec, err := coordSvc.SetComputeHostStatus(ctx, params.HostID, "draining")
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(rec)
	case "undrain", "resume", "activate":
		rec, err := coordSvc.SetComputeHostStatus(ctx, params.HostID, "active")
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(rec)
	case "offline":
		rec, err := coordSvc.SetComputeHostStatus(ctx, params.HostID, "offline")
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(rec)
	case "remove", "delete":
		if err := coordSvc.RemoveComputeHost(ctx, params.HostID); err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(map[string]any{"removed": true, "host_id": params.HostID})
	case "report_pressure":
		repBy := strings.TrimSpace(params.ReportedBy)
		if repBy == "" {
			repBy = meta.AgentID
		}
		snap, err := coordSvc.ReportComputePressure(ctx, coord.ComputePressureInput{
			HostID:       params.HostID,
			MemAvailGB:   params.MemAvailGB,
			SwapPressure: params.SwapPressure,
			Load1:        params.Load1,
			ReportedBy:   repBy,
			TTLSec:       params.TTLSec,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(snap)
	default:
		return errToolResult(fmt.Sprintf("unknown compute_host action %q (want list, register, update, drain, undrain, offline, remove, or report_pressure)", params.Action))
	}
}

func (s *Server) handleComputeLeaseTool(ctx context.Context, args []byte) toolCallResult {
	var params computeLeaseParams
	if err := decodeComputeLeaseParams(args, &params); err != nil {
		return errToolResult("invalid arguments for compute_lease: " + err.Error())
	}
	coordSvc, err := s.activeCoord()
	if err != nil {
		return errToolResult(err.Error())
	}
	meta := agentMetaFromContext(ctx)
	params.Repo = s.canonicalRepoNameLocked(params.Repo)
	aid := strings.TrimSpace(params.AgentID)
	if aid == "" {
		aid = meta.AgentID
	}
	sid := s.resolveEffectiveSessionID(ctx, params.SessionID)
	action := strings.ToLower(strings.TrimSpace(params.Action))
	if action == "" {
		action = "list"
	}

	switch action {
	case "list":
		leases, err := coordSvc.ListComputeLeases(ctx, params.HostID, params.AgentID, params.Status)
		if err != nil {
			return errToolResult(err.Error())
		}
		statusLower := strings.ToLower(strings.TrimSpace(params.Status))
		hideStale := (statusLower == "" || statusLower == "open") && !params.IncludeStale
		staleCount := 0
		filtered := make([]coord.ComputeLeaseRecord, 0, len(leases))
		for _, l := range leases {
			if l.State == "stale" {
				staleCount++
				if hideStale {
					continue
				}
			}
			filtered = append(filtered, l)
		}
		return jsonToolResult(map[string]any{
			"leases":      filtered,
			"count":       len(filtered),
			"stale_count": staleCount,
		})
	case "status":
		snap, err := coordSvc.ComputePoolSnapshot(ctx)
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(snap)
	case "recommend":
		rec, err := coordSvc.RecommendComputeHost(ctx, coord.ComputeAcquireInput{
			HostID:         params.HostID,
			HostIDs:        params.HostIDs,
			ExcludeHosts:   params.ExcludeHosts,
			AutoPick:       true,
			AgentID:        aid,
			SessionID:      sid,
			Repo:           params.Repo,
			TaskRef:        params.TaskRef,
			Workload:       params.Workload,
			Slots:          params.Slots,
			Exclusive:      params.Exclusive,
			EstMemGB:       params.EstMemGB,
			AllowCloud:     params.AllowCloud,
			PreferTags:     params.PreferTags,
			RequireTags:    params.RequireTags,
			RequireAnyTags: params.RequireAnyTags,
			Force:          params.Force,
			HostPressure:   params.HostPressure,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(rec)
	case "acquire":
		taskRef := strings.TrimSpace(params.TaskRef)
		if taskRef == "" {
			taskRef = strings.TrimSpace(params.Reason)
		}
		res, err := coordSvc.AcquireComputeLease(ctx, coord.ComputeAcquireInput{
			HostID:         params.HostID,
			HostIDs:        params.HostIDs,
			ExcludeHosts:   params.ExcludeHosts,
			AutoPick:       params.AutoPick || strings.TrimSpace(params.HostID) == "",
			AgentID:        aid,
			SessionID:      sid,
			Repo:           params.Repo,
			TaskRef:        taskRef,
			Workload:       params.Workload,
			Slots:          params.Slots,
			Exclusive:      params.Exclusive,
			EstMemGB:       params.EstMemGB,
			AllowCloud:     params.AllowCloud,
			PreferTags:     params.PreferTags,
			RequireTags:    params.RequireTags,
			RequireAnyTags: params.RequireAnyTags,
			Force:          params.Force,
			TTLSec:         params.TTLSec,
			WaitIfBusy:     params.WaitIfBusy,
			WaitTTLSec:     params.WaitTTLSec,
			HostPressure:   params.HostPressure,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		out := jsonToolResult(res)
		if res.Queued {
			appendWatcherOfflineNudgeForClientIfNeeded(&out, coordSvc, s.resolveRequestHarness(ctx, aid), aid, sid, res.WatchAfterID)
		}
		return out
	case "accept":
		res, err := coordSvc.AcceptComputeLease(ctx, coord.ComputeAcceptInput{
			LeaseID:   params.LeaseID,
			AgentID:   aid,
			SessionID: sid,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)
	case "decline":
		res, err := coordSvc.DeclineComputeLease(ctx, coord.ComputeDeclineInput{
			LeaseID:   params.LeaseID,
			AgentID:   aid,
			SessionID: sid,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)
	case "cancel_wait":
		res, err := coordSvc.CancelComputeWait(ctx, coord.ComputeCancelWaitInput{
			WaiterID:  params.WaiterID,
			AgentID:   aid,
			SessionID: sid,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)
	case "heartbeat", "renew":
		taskRef := strings.TrimSpace(params.TaskRef)
		if taskRef == "" {
			taskRef = strings.TrimSpace(params.Reason)
		}
		res, err := coordSvc.HeartbeatComputeLease(ctx, coord.ComputeHeartbeatInput{
			LeaseID:      params.LeaseID,
			AgentID:      aid,
			SessionID:    sid,
			TTLSec:       params.TTLSec,
			TaskRef:      taskRef,
			HostPressure: params.HostPressure,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)
	case "affirm":
		res, err := coordSvc.AffirmComputeLease(ctx, coord.ComputeAffirmInput{
			LeaseID:      params.LeaseID,
			AgentID:      aid,
			SessionID:    sid,
			Reason:       params.Reason,
			TTLSec:       params.TTLSec,
			HostPressure: params.HostPressure,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)
	case "release":
		res, err := coordSvc.ReleaseComputeLease(ctx, coord.ComputeReleaseInput{
			LeaseID:   params.LeaseID,
			AgentID:   aid,
			SessionID: sid,
			Force:     params.Force,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)
	case "override":
		res, err := coordSvc.OverrideComputeLease(ctx, coord.ComputeOverrideInput{
			LeaseID:   params.LeaseID,
			AgentID:   aid,
			SessionID: sid,
			Reason:    params.Reason,
		})
		if err != nil {
			return errToolResult(err.Error())
		}
		return jsonToolResult(res)
	default:
		return errToolResult(fmt.Sprintf("unknown compute_lease action %q (want list, status, recommend, acquire, accept, decline, cancel_wait, heartbeat, renew, affirm, release, or override)", params.Action))
	}
}
