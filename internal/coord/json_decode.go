package coord

import (
	"fmt"
	"strings"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func decodeNextSteps(val []byte, dt jsonparser.ValueType, scratch *[]byte) ([]string, error) {
	switch dt {
	case jsonparser.Null:
		return nil, nil
	case jsonparser.Array:
		raw, err := jsoncodec.StringSlice(val, dt, scratch)
		if err != nil {
			return nil, err
		}
		var out []string
		for _, item := range raw {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out, nil
	case jsonparser.String:
		s, err := jsoncodec.String(val, dt, scratch)
		if err != nil {
			return nil, err
		}
		var out []string
		for _, line := range strings.Split(s, "\n") {
			line = strings.TrimSpace(line)
			line = strings.TrimLeft(line, "-*• \t")
			line = strings.TrimSpace(line)
			if line != "" {
				out = append(out, line)
			}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected next_steps string or array, got %s", dt)
	}
}

// DecodeMessageRecord decodes a MessageRecord JSON document using buger/jsonparser.
func DecodeMessageRecord(data []byte, rec *MessageRecord) error {
	*rec = MessageRecord{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			rec.ID, err = jsoncodec.String(val, dt, &scratch)
		case "from_agent_id":
			rec.FromAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "from_lower":
			rec.FromLower, err = jsoncodec.String(val, dt, &scratch)
		case "from_session_id":
			rec.FromSessionID, err = jsoncodec.String(val, dt, &scratch)
		case "from_session_lower":
			rec.FromSessionLower, err = jsoncodec.String(val, dt, &scratch)
		case "to_agent_id":
			rec.ToAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "to_lower":
			rec.ToLower, err = jsoncodec.String(val, dt, &scratch)
		case "to_session_id":
			rec.ToSessionID, err = jsoncodec.String(val, dt, &scratch)
		case "to_session_lower":
			rec.ToSessionLower, err = jsoncodec.String(val, dt, &scratch)
		case "broadcast":
			rec.Broadcast, err = jsoncodec.Bool(val, dt)
		case "recipient_id_keys":
			rec.RecipientIDKeys, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "subject":
			rec.Subject, err = jsoncodec.String(val, dt, &scratch)
		case "body":
			rec.Body, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			rec.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "repo_lower":
			rec.RepoLower, err = jsoncodec.String(val, dt, &scratch)
		case "repo_empty":
			rec.RepoEmpty, err = jsoncodec.Bool(val, dt)
		case "task_ref":
			rec.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "thread_id":
			rec.ThreadID, err = jsoncodec.String(val, dt, &scratch)
		case "thread_lower":
			rec.ThreadLower, err = jsoncodec.String(val, dt, &scratch)
		case "priority":
			rec.Priority, err = jsoncodec.String(val, dt, &scratch)
		case "created_at":
			rec.CreatedAt, err = jsoncodec.Int64(val, dt)
		case "created_at_iso":
			rec.CreatedAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "expires_at":
			rec.ExpiresAt, err = jsoncodec.Int64(val, dt)
		case "expires_at_iso":
			rec.ExpiresAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "ack_by":
			rec.AckBy, err = jsoncodec.Int64Map(val, dt)
		case "ack_by_session":
			rec.AckBySession, err = jsoncodec.Int64Map(val, dt)
		case "ack_count":
			rec.AckCount, err = jsoncodec.Int(val, dt)
		case "unread":
			rec.Unread, err = jsoncodec.Bool(val, dt)
		case "delivered_by":
			rec.DeliveredBy, err = jsoncodec.Int64Map(val, dt)
		case "delivered_by_session":
			rec.DeliveredBySession, err = jsoncodec.Int64Map(val, dt)
		case "delivered_count":
			rec.DeliveredCount, err = jsoncodec.Int(val, dt)
		case "pushed_live_to":
			rec.PushedLiveTo, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "pushed_live_count":
			rec.PushedLiveCount, err = jsoncodec.Int(val, dt)
		case "delivery_mode":
			rec.DeliveryMode, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

func decodeLeaseOverrideEvent(data []byte, ev *LeaseOverrideEvent, scratch *[]byte) error {
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "kind":
			ev.Kind, err = jsoncodec.String(val, dt, scratch)
		case "previous_holder":
			ev.PreviousHolder, err = jsoncodec.String(val, dt, scratch)
		case "previous_lease_id":
			ev.PreviousLeaseID, err = jsoncodec.String(val, dt, scratch)
		case "previous_state":
			ev.PreviousState, err = jsoncodec.String(val, dt, scratch)
		case "overridden_by":
			ev.OverriddenBy, err = jsoncodec.String(val, dt, scratch)
		case "reason":
			ev.Reason, err = jsoncodec.String(val, dt, scratch)
		case "at":
			ev.At, err = jsoncodec.Int64(val, dt)
		case "at_iso":
			ev.AtISO, err = jsoncodec.String(val, dt, scratch)
		}
		return err
	})
}

// DecodeLeaseRecord decodes a LeaseRecord JSON document using buger/jsonparser.
func DecodeLeaseRecord(data []byte, rec *LeaseRecord) error {
	*rec = LeaseRecord{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "resource":
			rec.Resource, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			rec.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "repo_lower":
			rec.RepoLower, err = jsoncodec.String(val, dt, &scratch)
		case "lease_id":
			rec.LeaseID, err = jsoncodec.String(val, dt, &scratch)
		case "fence_token":
			rec.FenceToken, err = jsoncodec.Int64(val, dt)
		case "holder_agent_id":
			rec.HolderAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "holder_lower":
			rec.HolderLower, err = jsoncodec.String(val, dt, &scratch)
		case "holder_session_id":
			rec.HolderSessionID, err = jsoncodec.String(val, dt, &scratch)
		case "holder_host":
			rec.HolderHost, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			rec.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			rec.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "summary":
			rec.Summary, err = jsoncodec.String(val, dt, &scratch)
		case "owned_paths":
			rec.OwnedPaths, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "state":
			rec.State, err = jsoncodec.String(val, dt, &scratch)
		case "is_stale":
			rec.IsStale, err = jsoncodec.Bool(val, dt)
		case "ttl_sec":
			rec.TTLSec, err = jsoncodec.Int64(val, dt)
		case "acquired_at":
			rec.AcquiredAt, err = jsoncodec.Int64(val, dt)
		case "acquired_at_iso":
			rec.AcquiredAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "last_heartbeat_at":
			rec.LastHeartbeatAt, err = jsoncodec.Int64(val, dt)
		case "last_heartbeat_iso":
			rec.LastHeartbeatISO, err = jsoncodec.String(val, dt, &scratch)
		case "expires_at":
			rec.ExpiresAt, err = jsoncodec.Int64(val, dt)
		case "expires_at_iso":
			rec.ExpiresAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "expires_in_sec":
			rec.ExpiresInSec, err = jsoncodec.Int64(val, dt)
		case "stale_for_sec":
			rec.StaleForSec, err = jsoncodec.Int64(val, dt)
		case "heartbeat_count":
			rec.HeartbeatCount, err = jsoncodec.Int64(val, dt)
		case "expiry_notified_at":
			rec.ExpiryNotifiedAt, err = jsoncodec.Int64(val, dt)
		case "released_at":
			rec.ReleasedAt, err = jsoncodec.Int64(val, dt)
		case "released_at_iso":
			rec.ReleasedAtISO, err = jsoncodec.String(val, dt, &scratch)
		case "release_reason":
			rec.ReleaseReason, err = jsoncodec.String(val, dt, &scratch)
		case "release_head_sha":
			rec.ReleaseHeadSHA, err = jsoncodec.String(val, dt, &scratch)
		case "override_history":
			if dt == jsonparser.Null {
				rec.OverrideHistory = nil
			} else if dt != jsonparser.Array {
				err = fmt.Errorf("expected override_history array, got %s", dt)
			} else {
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					if elemType != jsonparser.Object {
						return fmt.Errorf("expected override event object, got %s", elemType)
					}
					var ev LeaseOverrideEvent
					if eErr := decodeLeaseOverrideEvent(elem, &ev, &scratch); eErr != nil {
						return eErr
					}
					rec.OverrideHistory = append(rec.OverrideHistory, ev)
					return nil
				})
			}
		}
		return err
	})
}

// DecodeTurnRecord decodes a TurnRecord JSON document using buger/jsonparser.
func DecodeTurnRecord(data []byte, rec *TurnRecord) error {
	*rec = TurnRecord{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			rec.ID, err = jsoncodec.String(val, dt, &scratch)
		case "agent_id":
			rec.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			rec.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "host":
			rec.Host, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			rec.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "repo_lower":
			rec.RepoLower, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			rec.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			rec.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "head_sha":
			rec.HeadSHA, err = jsoncodec.String(val, dt, &scratch)
		case "status":
			rec.Status, err = jsoncodec.String(val, dt, &scratch)
		case "summary":
			rec.Summary, err = jsoncodec.String(val, dt, &scratch)
		case "lane":
			rec.Lane, err = jsoncodec.String(val, dt, &scratch)
		case "current_work":
			rec.CurrentWork, err = jsoncodec.String(val, dt, &scratch)
		case "work_summary":
			rec.WorkSummary, err = jsoncodec.String(val, dt, &scratch)
		case "next_steps":
			rec.NextSteps, err = decodeNextSteps(val, dt, &scratch)
		case "tools_used":
			rec.ToolsUsed, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "files_touched":
			rec.FilesTouched, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "next_action":
			rec.NextAction, err = jsoncodec.String(val, dt, &scratch)
		case "created_at":
			rec.CreatedAt, err = jsoncodec.Int64(val, dt)
		case "created_at_iso":
			rec.CreatedAtISO, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

func decodeSubagentLinks(val []byte, dt jsonparser.ValueType, scratch *[]byte) ([]SubagentLink, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	if dt != jsonparser.Array {
		return nil, fmt.Errorf("expected subagent_children array, got %s", dt)
	}
	var out []SubagentLink
	err := jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
		if elemType != jsonparser.Object {
			return fmt.Errorf("expected subagent link object, got %s", elemType)
		}
		var link SubagentLink
		if lErr := jsoncodec.DecodeObject(elem, func(k, v []byte, vdt jsonparser.ValueType) error {
			var fErr error
			switch string(k) {
			case "session_id":
				link.SessionID, fErr = jsoncodec.String(v, vdt, scratch)
			case "agent_id":
				link.AgentID, fErr = jsoncodec.String(v, vdt, scratch)
			case "role":
				link.Role, fErr = jsoncodec.String(v, vdt, scratch)
			}
			return fErr
		}); lErr != nil {
			return lErr
		}
		out = append(out, link)
		return nil
	})
	return out, err
}

// DecodeAgentPresenceRecord decodes an AgentPresenceRecord JSON document using buger/jsonparser.
func DecodeAgentPresenceRecord(data []byte, rec *AgentPresenceRecord) error {
	*rec = AgentPresenceRecord{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "agent_id":
			rec.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "agent_lower":
			rec.AgentLower, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			rec.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "session_lower":
			rec.SessionLower, err = jsoncodec.String(val, dt, &scratch)
		case "host":
			rec.Host, err = jsoncodec.String(val, dt, &scratch)
		case "client":
			rec.Client, err = jsoncodec.String(val, dt, &scratch)
		case "model":
			rec.Model, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			rec.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "repo_lower":
			rec.RepoLower, err = jsoncodec.String(val, dt, &scratch)
		case "registered_repo":
			rec.RegisteredRepo, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			rec.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			rec.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "status":
			rec.Status, err = jsoncodec.String(val, dt, &scratch)
		case "summary":
			rec.Summary, err = jsoncodec.String(val, dt, &scratch)
		case "lane":
			rec.Lane, err = jsoncodec.String(val, dt, &scratch)
		case "current_work":
			rec.CurrentWork, err = jsoncodec.String(val, dt, &scratch)
		case "work_summary":
			rec.WorkSummary, err = jsoncodec.String(val, dt, &scratch)
		case "next_steps":
			rec.NextSteps, err = decodeNextSteps(val, dt, &scratch)
		case "last_tool":
			rec.LastTool, err = jsoncodec.String(val, dt, &scratch)
		case "capabilities":
			rec.Capabilities, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "first_seen_at":
			rec.FirstSeenAt, err = jsoncodec.Int64(val, dt)
		case "work_updated_at":
			rec.WorkUpdatedAt, err = jsoncodec.Int64(val, dt)
		case "session_since_at":
			rec.SessionSinceAt, err = jsoncodec.Int64(val, dt)
		case "first_seen_iso":
			rec.FirstSeenISO, err = jsoncodec.String(val, dt, &scratch)
		case "last_seen_at":
			rec.LastSeenAt, err = jsoncodec.Int64(val, dt)
		case "last_seen_iso":
			rec.LastSeenISO, err = jsoncodec.String(val, dt, &scratch)
		case "call_count":
			rec.CallCount, err = jsoncodec.Int64(val, dt)
		case "turn_count":
			rec.TurnCount, err = jsoncodec.Int64(val, dt)
		case "token_input_total":
			rec.TokenInputTotal, err = jsoncodec.Int64(val, dt)
		case "token_cache_read":
			rec.TokenCacheRead, err = jsoncodec.Int64(val, dt)
		case "token_cache_write":
			rec.TokenCacheWrite, err = jsoncodec.Int64(val, dt)
		case "token_output_total":
			rec.TokenOutputTotal, err = jsoncodec.Int64(val, dt)
		case "token_total":
			rec.TokenTotal, err = jsoncodec.Int64(val, dt)
		case "token_cache_hit_pct":
			rec.TokenCacheHitPct, err = jsoncodec.Float64(val, dt)
		case "llm_calls":
			rec.LLMCalls, err = jsoncodec.Int64(val, dt)
		case "llm_cache_hits":
			rec.LLMCacheHits, err = jsoncodec.Int64(val, dt)
		case "llm_cache_hit_pct":
			rec.LLMCacheHitPct, err = jsoncodec.Float64(val, dt)
		case "parent_session_id":
			rec.ParentSessionID, err = jsoncodec.String(val, dt, &scratch)
		case "parent_agent_id":
			rec.ParentAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "subagent_role":
			rec.SubagentRole, err = jsoncodec.String(val, dt, &scratch)
		case "subagent_children":
			rec.SubagentChildren, err = decodeSubagentLinks(val, dt, &scratch)
		case "display_name":
			rec.DisplayName, err = jsoncodec.String(val, dt, &scratch)
		case "latest_prompt_preview":
			rec.LatestPromptPreview, err = jsoncodec.String(val, dt, &scratch)
		case "active_repo":
			rec.ActiveRepo, err = jsoncodec.String(val, dt, &scratch)
		case "resume_command":
			rec.ResumeCommand, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

// DecodeTouchPresenceInput decodes a TouchPresenceInput JSON payload strictly.
func DecodeTouchPresenceInput(data []byte, out *TouchPresenceInput) error {
	*out = TouchPresenceInput{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "agent_id":
			out.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			out.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "host":
			out.Host, err = jsoncodec.String(val, dt, &scratch)
		case "client":
			out.Client, err = jsoncodec.String(val, dt, &scratch)
		case "model":
			out.Model, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			out.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			out.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "status":
			out.Status, err = jsoncodec.String(val, dt, &scratch)
		case "summary":
			out.Summary, err = jsoncodec.String(val, dt, &scratch)
		case "lane":
			out.Lane, err = jsoncodec.String(val, dt, &scratch)
		case "current_work":
			out.CurrentWork, err = jsoncodec.String(val, dt, &scratch)
		case "work_summary":
			out.WorkSummary, err = jsoncodec.String(val, dt, &scratch)
		case "next_steps":
			out.NextStepsSet = true
			out.NextSteps, err = decodeNextSteps(val, dt, &scratch)
		case "last_tool":
			out.LastTool, err = jsoncodec.String(val, dt, &scratch)
		case "capabilities":
			out.Capabilities, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "token_input_total":
			out.TokenInputTotal, err = jsoncodec.Int64(val, dt)
		case "token_cache_read":
			out.TokenCacheRead, err = jsoncodec.Int64(val, dt)
		case "token_cache_write":
			out.TokenCacheWrite, err = jsoncodec.Int64(val, dt)
		case "token_output_total":
			out.TokenOutputTotal, err = jsoncodec.Int64(val, dt)
		case "token_total":
			out.TokenTotal, err = jsoncodec.Int64(val, dt)
		case "llm_calls":
			out.LLMCalls, err = jsoncodec.Int64(val, dt)
		case "llm_cache_hits":
			out.LLMCacheHits, err = jsoncodec.Int64(val, dt)
		case "parent_session_id":
			out.ParentSessionID, err = jsoncodec.String(val, dt, &scratch)
		case "parent_agent_id":
			out.ParentAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "subagent_role":
			out.SubagentRole, err = jsoncodec.String(val, dt, &scratch)
		case "subagent_children":
			out.SubagentChildren, err = decodeSubagentLinks(val, dt, &scratch)
		case "display_name":
			out.DisplayName, err = jsoncodec.String(val, dt, &scratch)
		case "latest_prompt_preview":
			out.LatestPromptPreview, err = jsoncodec.String(val, dt, &scratch)
		case "active_repo":
			out.ActiveRepo, err = jsoncodec.String(val, dt, &scratch)
		case "resume_command":
			out.ResumeCommand, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

// DecodeSendMessageInput decodes a SendMessageInput JSON payload strictly.
func DecodeSendMessageInput(data []byte, out *SendMessageInput) error {
	*out = SendMessageInput{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "from_agent_id":
			out.FromAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "from_session_id":
			out.FromSessionID, err = jsoncodec.String(val, dt, &scratch)
		case "to_agent_id":
			out.ToAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "subject":
			out.Subject, err = jsoncodec.String(val, dt, &scratch)
		case "body":
			out.Body, err = jsoncodec.String(val, dt, &scratch)
		case "truncated":
			out.Truncated, err = jsoncodec.Bool(val, dt)
		case "original_runes":
			out.OriginalRunes, err = jsoncodec.Int(val, dt)
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			out.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "thread_id":
			out.ThreadID, err = jsoncodec.String(val, dt, &scratch)
		case "priority":
			out.Priority, err = jsoncodec.String(val, dt, &scratch)
		case "ttl_sec":
			out.TTLSec, err = jsoncodec.Int64(val, dt)
		case "expected_canonical_repo":
			out.ExpectedCanonicalRepo, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

// DecodeAckInput decodes an AckInput JSON payload strictly.
func DecodeAckInput(data []byte, out *AckInput) error {
	*out = AckInput{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "agent_id":
			out.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			out.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "message_id":
			out.MessageID, err = jsoncodec.String(val, dt, &scratch)
		case "message_ids":
			out.MessageIDs, err = jsoncodec.StringSlice(val, dt, &scratch)
		}
		return err
	})
}

// DecodeAcquireLeaseInput decodes an AcquireLeaseInput JSON payload strictly.
func DecodeAcquireLeaseInput(data []byte, out *AcquireLeaseInput) error {
	*out = AcquireLeaseInput{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "resource":
			out.Resource, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "agent_id":
			out.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			out.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "host":
			out.Host, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			out.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			out.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "summary":
			out.Summary, err = jsoncodec.String(val, dt, &scratch)
		case "owned_paths":
			out.OwnedPaths, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "ttl_sec":
			out.TTLSec, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}

// DecodeHeartbeatLeaseInput decodes a HeartbeatLeaseInput JSON payload strictly.
func DecodeHeartbeatLeaseInput(data []byte, out *HeartbeatLeaseInput) error {
	*out = HeartbeatLeaseInput{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "resource":
			out.Resource, err = jsoncodec.String(val, dt, &scratch)
		case "agent_id":
			out.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "lease_id":
			out.LeaseID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			out.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			out.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			out.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "summary":
			out.Summary, err = jsoncodec.String(val, dt, &scratch)
		case "owned_paths":
			out.OwnedPaths, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "ttl_sec":
			out.TTLSec, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}

// DecodeReleaseLeaseInput decodes a ReleaseLeaseInput JSON payload strictly.
func DecodeReleaseLeaseInput(data []byte, out *ReleaseLeaseInput) error {
	*out = ReleaseLeaseInput{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "resource":
			out.Resource, err = jsoncodec.String(val, dt, &scratch)
		case "agent_id":
			out.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "lease_id":
			out.LeaseID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			out.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "reason":
			out.Reason, err = jsoncodec.String(val, dt, &scratch)
		case "head_sha":
			out.HeadSHA, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

// DecodeOverrideLeaseInput decodes an OverrideLeaseInput JSON payload strictly.
func DecodeOverrideLeaseInput(data []byte, out *OverrideLeaseInput) error {
	*out = OverrideLeaseInput{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "resource":
			out.Resource, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "agent_id":
			out.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			out.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "host":
			out.Host, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			out.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			out.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "summary":
			out.Summary, err = jsoncodec.String(val, dt, &scratch)
		case "owned_paths":
			out.OwnedPaths, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "ttl_sec":
			out.TTLSec, err = jsoncodec.Int64(val, dt)
		case "reason":
			out.Reason, err = jsoncodec.String(val, dt, &scratch)
		case "force":
			out.Force, err = jsoncodec.Bool(val, dt)
		case "release_only":
			out.ReleaseOnly, err = jsoncodec.Bool(val, dt)
		case "expected_lease_id":
			out.ExpectedLeaseID = new(string)
			*out.ExpectedLeaseID, err = jsoncodec.String(val, dt, &scratch)
		case "expected_fence_token":
			out.ExpectedFenceToken = new(int64)
			*out.ExpectedFenceToken, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}
