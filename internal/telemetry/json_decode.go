package telemetry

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

// DecodeTurnInput decodes a TurnInput JSON payload strictly using buger/jsonparser.
func DecodeTurnInput(data []byte, out *TurnInput) error {
	*out = TurnInput{}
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
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			out.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			out.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "head_sha":
			out.HeadSHA, err = jsoncodec.String(val, dt, &scratch)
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
		case "tools_used":
			out.ToolsUsed, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "files_touched":
			out.FilesTouched, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "next_action":
			out.NextAction, err = jsoncodec.String(val, dt, &scratch)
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

// DecodeEventRecord decodes an EventRecord JSON document using buger/jsonparser.
func DecodeEventRecord(data []byte, rec *EventRecord) error {
	*rec = EventRecord{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "id":
			rec.ID, err = jsoncodec.String(val, dt, &scratch)
		case "tool":
			rec.Tool, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			rec.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "repos":
			rec.Repos, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "agent_id":
			rec.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			rec.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "transport_session_id":
			rec.TransportSessionID, err = jsoncodec.String(val, dt, &scratch)
		case "host":
			rec.Host, err = jsoncodec.String(val, dt, &scratch)
		case "client_name":
			rec.ClientName, err = jsoncodec.String(val, dt, &scratch)
		case "client_version":
			rec.ClientVersion, err = jsoncodec.String(val, dt, &scratch)
		case "harness":
			rec.Harness, err = jsoncodec.String(val, dt, &scratch)
		case "user_agent":
			rec.UserAgent, err = jsoncodec.String(val, dt, &scratch)
		case "model":
			rec.Model, err = jsoncodec.String(val, dt, &scratch)
		case "mode":
			rec.Mode, err = jsoncodec.String(val, dt, &scratch)
		case "query_preview":
			rec.QueryPreview, err = jsoncodec.String(val, dt, &scratch)
		case "args_sanitized":
			rec.ArgsSanitized, err = jsoncodec.String(val, dt, &scratch)
		case "response_preview":
			rec.ResponsePreview, err = jsoncodec.String(val, dt, &scratch)
		case "request_bytes":
			rec.RequestBytes, err = jsoncodec.Int(val, dt)
		case "response_bytes":
			rec.ResponseBytes, err = jsoncodec.Int(val, dt)
		case "est_req_tokens":
			rec.EstReqTokens, err = jsoncodec.Int(val, dt)
		case "est_resp_tokens":
			rec.EstRespTokens, err = jsoncodec.Int(val, dt)
		case "latency_ms":
			rec.LatencyMs, err = jsoncodec.Int64(val, dt)
		case "hits":
			rec.Hits, err = jsoncodec.Int(val, dt)
		case "zero_hits":
			rec.ZeroHits, err = jsoncodec.Bool(val, dt)
		case "truncated":
			rec.Truncated, err = jsoncodec.Bool(val, dt)
		case "fallback_note":
			rec.FallbackNote, err = jsoncodec.String(val, dt, &scratch)
		case "is_error":
			rec.IsError, err = jsoncodec.Bool(val, dt)
		case "error_type":
			rec.ErrorType, err = jsoncodec.String(val, dt, &scratch)
		case "error_msg":
			rec.ErrorMsg, err = jsoncodec.String(val, dt, &scratch)
		case "created_at":
			rec.CreatedAt, err = jsoncodec.Int64(val, dt)
		case "created_at_iso":
			rec.CreatedAtISO, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

// DecodeRepoUsage decodes a RepoUsage JSON document using buger/jsonparser.
func DecodeRepoUsage(data []byte, u *RepoUsage) error {
	*u = RepoUsage{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "repo":
			u.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "last_used_at":
			u.LastUsedAt, err = jsoncodec.Int64(val, dt)
		case "total_queries":
			u.TotalQueries, err = jsoncodec.Int64(val, dt)
		case "last_agent_id":
			u.LastAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "last_tool":
			u.LastTool, err = jsoncodec.String(val, dt, &scratch)
		case "updated_at":
			u.UpdatedAt, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
}
