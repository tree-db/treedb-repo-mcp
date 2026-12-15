package coord

import (
	"fmt"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

// DecodeComputeHostRecord decodes a ComputeHostRecord JSON document using buger/jsonparser.
func DecodeComputeHostRecord(data []byte, rec *ComputeHostRecord) error {
	*rec = ComputeHostRecord{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "host_id":
			rec.HostID, err = jsoncodec.String(val, dt, &scratch)
		case "os":
			rec.OS, err = jsoncodec.String(val, dt, &scratch)
		case "arch":
			rec.Arch, err = jsoncodec.String(val, dt, &scratch)
		case "ssh_target":
			rec.SSHTarget, err = jsoncodec.String(val, dt, &scratch)
		case "kind":
			rec.Kind, err = jsoncodec.String(val, dt, &scratch)
		case "tags":
			rec.Tags, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "provider":
			rec.Provider, err = jsoncodec.String(val, dt, &scratch)
		case "instance_type":
			rec.InstanceType, err = jsoncodec.String(val, dt, &scratch)
		case "instance_id":
			rec.InstanceID, err = jsoncodec.String(val, dt, &scratch)
		case "region":
			rec.Region, err = jsoncodec.String(val, dt, &scratch)
		case "hourly_cost_usd":
			rec.HourlyCostUSD, err = jsoncodec.Float64(val, dt)
		case "ephemeral":
			rec.Ephemeral, err = jsoncodec.Bool(val, dt)
		case "ttl_sec":
			rec.TTLSec, err = jsoncodec.Int64(val, dt)
		case "expires_at":
			rec.ExpiresAt, err = jsoncodec.Int64(val, dt)
		case "expires_at_iso":
			rec.ExpiresAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "cores":
			var v int64
			v, err = jsoncodec.Int64(val, dt)
			rec.Cores = int(v)
		case "mem_total_gb":
			rec.MemTotalGB, err = jsoncodec.Float64(val, dt)
		case "max_slots":
			var v int64
			v, err = jsoncodec.Int64(val, dt)
			rec.MaxSlots = int(v)
		case "mem_reserve_gb":
			rec.MemReserveGB, err = jsoncodec.Float64(val, dt)
		case "interactive_bias":
			rec.InteractiveBias, err = jsoncodec.Float64(val, dt)
		case "allow_exclusive":
			rec.AllowExclusive, err = jsoncodec.Bool(val, dt)
		case "exclusive_only":
			rec.ExclusiveOnly, err = jsoncodec.Bool(val, dt)
		case "status":
			rec.Status, err = jsoncodec.String(val, dt, &scratch)
		case "notes":
			rec.Notes, err = jsoncodec.String(val, dt, &scratch)
		case "created_at":
			rec.CreatedAt, err = jsoncodec.Int64(val, dt)
		case "updated_at":
			rec.UpdatedAt, err = jsoncodec.Int64(val, dt)
		case "updated_at_iso":
			rec.UpdatedAtISO, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

// DecodeComputeLeaseRecord decodes a ComputeLeaseRecord JSON document using buger/jsonparser.
func DecodeComputeLeaseRecord(data []byte, rec *ComputeLeaseRecord) error {
	*rec = ComputeLeaseRecord{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "lease_id":
			rec.LeaseID, err = jsoncodec.String(val, dt, &scratch)
		case "host_id":
			rec.HostID, err = jsoncodec.String(val, dt, &scratch)
		case "holder_agent_id":
			rec.HolderAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "holder_lower":
			rec.HolderLower, err = jsoncodec.String(val, dt, &scratch)
		case "holder_session_id":
			rec.HolderSessionID, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			rec.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			rec.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "workload":
			rec.Workload, err = jsoncodec.String(val, dt, &scratch)
		case "slots":
			var v int64
			v, err = jsoncodec.Int64(val, dt)
			rec.Slots = int(v)
		case "exclusive":
			rec.Exclusive, err = jsoncodec.Bool(val, dt)
		case "est_mem_gb":
			rec.EstMemGB, err = jsoncodec.Float64(val, dt)
		case "state":
			rec.State, err = jsoncodec.String(val, dt, &scratch)
		case "ack_deadline":
			rec.AckDeadline, err = jsoncodec.Int64(val, dt)
		case "ack_deadline_iso":
			rec.AckDeadlineISO, err = jsoncodec.String(val, dt, &scratch)
		case "ack_in_sec":
			rec.AckInSec, err = jsoncodec.Int64(val, dt)
		case "pending_waiter_id":
			rec.PendingWaiterID, err = jsoncodec.String(val, dt, &scratch)
		case "waiter_meta":
			if dt == jsonparser.Null {
				rec.WaiterMeta = nil
			} else if dt != jsonparser.Object {
				err = fmt.Errorf("expected waiter_meta object, got %s", dt)
			} else {
				var wm ComputeWaiterRecord
				if wErr := DecodeComputeWaiterRecord(val, &wm); wErr != nil {
					err = wErr
				} else {
					rec.WaiterMeta = &wm
				}
			}
		case "created_at":
			rec.CreatedAt, err = jsoncodec.Int64(val, dt)
		case "created_at_iso":
			rec.CreatedAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "updated_at":
			rec.UpdatedAt, err = jsoncodec.Int64(val, dt)
		case "updated_at_iso":
			rec.UpdatedAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "expires_at":
			rec.ExpiresAt, err = jsoncodec.Int64(val, dt)
		case "expires_at_iso":
			rec.ExpiresAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "ttl_sec":
			rec.TTLSec, err = jsoncodec.Int64(val, dt)
		case "last_affirmed_at":
			rec.LastAffirmedAt, err = jsoncodec.Int64(val, dt)
		case "next_affirm_at":
			rec.NextAffirmAt, err = jsoncodec.Int64(val, dt)
		case "next_affirm_iso":
			rec.NextAffirmISO, err = jsoncodec.String(val, dt, &scratch)
		case "affirm_in_sec":
			rec.AffirmInSec, err = jsoncodec.Int64(val, dt)
		case "affirm_deadline":
			rec.AffirmDeadline, err = jsoncodec.Int64(val, dt)
		case "affirm_deadline_iso":
			rec.AffirmDeadlineISO, err = jsoncodec.String(val, dt, &scratch)
		case "affirm_reminder_sent_at":
			rec.AffirmReminderSentAt, err = jsoncodec.Int64(val, dt)
		case "affirm_count":
			var v int64
			v, err = jsoncodec.Int64(val, dt)
			rec.AffirmCount = int(v)
		case "last_affirm_reason":
			rec.LastAffirmReason, err = jsoncodec.String(val, dt, &scratch)
		case "overrides":
			if dt == jsonparser.Null {
				rec.Overrides = nil
			} else if dt != jsonparser.Array {
				err = fmt.Errorf("expected overrides array, got %s", dt)
			} else {
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					if elemType != jsonparser.Object {
						return fmt.Errorf("expected override object, got %s", elemType)
					}
					var ov LeaseOverrideEvent
					if oErr := decodeLeaseOverrideEvent(elem, &ov, &scratch); oErr != nil {
						return oErr
					}
					rec.Overrides = append(rec.Overrides, ov)
					return nil
				})
			}
		}
		return err
	})
}

// DecodeComputeWaiterRecord decodes a ComputeWaiterRecord JSON document using buger/jsonparser.
func DecodeComputeWaiterRecord(data []byte, rec *ComputeWaiterRecord) error {
	*rec = ComputeWaiterRecord{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "waiter_id":
			rec.WaiterID, err = jsoncodec.String(val, dt, &scratch)
		case "agent_id":
			rec.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "agent_lower":
			rec.AgentLower, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			rec.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "host_id":
			rec.HostID, err = jsoncodec.String(val, dt, &scratch)
		case "host_ids":
			rec.HostIDs, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "exclude_hosts":
			rec.ExcludeHosts, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "workload":
			rec.Workload, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			rec.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			rec.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "slots":
			var v int64
			v, err = jsoncodec.Int64(val, dt)
			rec.Slots = int(v)
		case "exclusive":
			rec.Exclusive, err = jsoncodec.Bool(val, dt)
		case "est_mem_gb":
			rec.EstMemGB, err = jsoncodec.Float64(val, dt)
		case "require_tags":
			rec.RequireTags, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "require_any_tags":
			rec.RequireAnyTags, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "prefer_tags":
			rec.PreferTags, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "allow_cloud":
			rec.AllowCloud, err = jsoncodec.Bool(val, dt)
		case "ttl_sec":
			rec.TTLSec, err = jsoncodec.Int64(val, dt)
		case "wait_ttl_sec":
			rec.WaitTTLSec, err = jsoncodec.Int64(val, dt)
		case "created_at":
			rec.CreatedAt, err = jsoncodec.Int64(val, dt)
		case "created_at_iso":
			rec.CreatedAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "created_seq":
			rec.CreatedSeq, err = jsoncodec.Int64(val, dt)
		case "updated_at":
			rec.UpdatedAt, err = jsoncodec.Int64(val, dt)
		case "updated_at_iso":
			rec.UpdatedAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "expires_at":
			rec.ExpiresAt, err = jsoncodec.Int64(val, dt)
		case "expires_at_iso":
			rec.ExpiresAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "missed_acks":
			var v int64
			v, err = jsoncodec.Int64(val, dt)
			rec.MissedAcks = int(v)
		case "max_missed_acks":
			var v int64
			v, err = jsoncodec.Int64(val, dt)
			rec.MaxMissedAcks = int(v)
		case "queue_position":
			var v int64
			v, err = jsoncodec.Int64(val, dt)
			rec.QueuePosition = int(v)
		}
		return err
	})
}
