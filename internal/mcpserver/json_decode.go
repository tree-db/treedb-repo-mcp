package mcpserver

import (
	"errors"
	"fmt"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

func decodeFileContextPathArg(val []byte, dt jsonparser.ValueType) (fileContextPathArg, error) {
	switch dt {
	case jsonparser.Null:
		return fileContextPathArg{}, errors.New("paths item must be a string or object, got null")
	case jsonparser.String:
		s, err := jsoncodec.String(val, dt, nil)
		if err != nil {
			return fileContextPathArg{}, err
		}
		return fileContextPathArg{Path: s}, nil
	case jsonparser.Object:
		var out fileContextPathArg
		var scratch []byte
		if err := jsoncodec.DecodeObject(val, func(key, v []byte, vdt jsonparser.ValueType) error {
			var err error
			switch string(key) {
			case "path":
				out.Path, err = jsoncodec.String(v, vdt, &scratch)
			case "chunk_ordinal":
				out.ChunkOrdinal, err = jsoncodec.IntPtr(v, vdt)
			case "start_line":
				out.StartLine, err = jsoncodec.Int(v, vdt)
			case "end_line":
				out.EndLine, err = jsoncodec.Int(v, vdt)
			case "full":
				out.Full, err = jsoncodec.Bool(v, vdt)
			}
			return err
		}); err != nil {
			return fileContextPathArg{}, err
		}
		return out, nil
	default:
		return fileContextPathArg{}, errors.New("paths item must be a string or object")
	}
}

func decodeRPCRequest(data []byte, req *rpcRequest) error {
	*req = rpcRequest{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "jsonrpc":
			req.JSONRPC, err = jsoncodec.String(val, dt, &scratch)
		case "id":
			req.ID = jsoncodec.RawValue(val, dt)
		case "method":
			req.Method, err = jsoncodec.String(val, dt, &scratch)
		case "params":
			req.Params = jsoncodec.RawValue(val, dt)
		}
		return err
	})
}

type initializeClientInfo struct {
	Name    string
	Version string
	Model   string
}

type initializeParams struct {
	ProtocolVersion string
	ClientInfo      *initializeClientInfo
	Meta            map[string]any
}

func decodeInitializeParams(data []byte, out *initializeParams) error {
	*out = initializeParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "protocolVersion":
			out.ProtocolVersion, err = jsoncodec.String(val, dt, &scratch)
		case "clientInfo":
			if dt == jsonparser.Object {
				var ci initializeClientInfo
				if err = jsoncodec.DecodeObject(val, func(k, v []byte, vdt jsonparser.ValueType) error {
					var fErr error
					switch string(k) {
					case "name":
						ci.Name, fErr = jsoncodec.String(v, vdt, &scratch)
					case "version":
						ci.Version, fErr = jsoncodec.String(v, vdt, &scratch)
					case "model":
						ci.Model, fErr = jsoncodec.String(v, vdt, &scratch)
					}
					return fErr
				}); err == nil {
					out.ClientInfo = &ci
				}
			}
		case "_meta":
			if dt == jsonparser.Object {
				out.Meta, err = jsoncodec.DecodeMapValue(val, dt)
			}
		}
		return err
	})
}

func decodeToolCallParams(data []byte, out *toolCallParams) error {
	*out = toolCallParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "name":
			out.Name, err = jsoncodec.String(val, dt, &scratch)
		case "arguments":
			out.Arguments = jsoncodec.RawValue(val, dt)
		}
		return err
	})
}

func decodeRepoSelector(data []byte, sel *repoSelector) error {
	*sel = repoSelector{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "repo":
			sel.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "repos":
			sel.Repos, err = jsoncodec.StringSlice(val, dt, &scratch)
		}
		return err
	})
}

func decodeRepoOnly(data []byte) (string, error) {
	var repo string
	var scratch []byte
	err := jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "repo" {
			var fErr error
			repo, fErr = jsoncodec.String(val, dt, &scratch)
			return fErr
		}
		return nil
	})
	return repo, err
}

func decodeToolAgentPeek(data []byte, peek *toolAgentPeek) error {
	*peek = toolAgentPeek{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "agent_id":
			peek.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "from_agent_id":
			peek.FromAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "source_agent_id":
			peek.SourceAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "added_by":
			peek.AddedBy, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			peek.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "host":
			peek.Host, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			peek.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "target_repo":
			peek.TargetRepo, err = jsoncodec.String(val, dt, &scratch)
		case "action":
			peek.Action, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

type telemetryArgPeek struct {
	Repo          string
	Repos         []string
	TargetRepo    string
	GitHubRepo    string
	Mode          string
	Query         string
	Phrase        string
	Name          string
	AgentID       string
	FromAgentID   string
	SourceAgentID string
	SessionID     string
	Host          string
	AddedBy       string
	Model         string
}

func decodeTelemetryArgPeek(data []byte, peek *telemetryArgPeek) error {
	*peek = telemetryArgPeek{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "repo":
			peek.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "repos":
			peek.Repos, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "target_repo":
			peek.TargetRepo, err = jsoncodec.String(val, dt, &scratch)
		case "github_repo":
			peek.GitHubRepo, err = jsoncodec.String(val, dt, &scratch)
		case "mode":
			peek.Mode, err = jsoncodec.String(val, dt, &scratch)
		case "query":
			peek.Query, err = jsoncodec.String(val, dt, &scratch)
		case "phrase":
			peek.Phrase, err = jsoncodec.String(val, dt, &scratch)
		case "name":
			peek.Name, err = jsoncodec.String(val, dt, &scratch)
		case "agent_id":
			peek.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "from_agent_id":
			peek.FromAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "source_agent_id":
			peek.SourceAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			peek.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "host":
			peek.Host, err = jsoncodec.String(val, dt, &scratch)
		case "added_by":
			peek.AddedBy, err = jsoncodec.String(val, dt, &scratch)
		case "model":
			peek.Model, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

type telemetryOutPeek struct {
	Mode      string
	HitCount  int
	Notes     []string
	Truncated bool
}

func countJSONArrayElements(val []byte, dt jsonparser.ValueType) int {
	if dt != jsonparser.Array {
		return 0
	}
	n := 0
	_ = jsoncodec.DecodeArray(val, func(_ []byte, _ jsonparser.ValueType) error {
		n++
		return nil
	})
	return n
}

func decodeTelemetryOutPeek(data []byte, out *telemetryOutPeek) error {
	*out = telemetryOutPeek{}
	var scratch []byte
	return jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "mode":
			out.Mode, err = jsoncodec.String(val, dt, &scratch)
		case "hits", "symbols", "memories", "items":
			out.HitCount += countJSONArrayElements(val, dt)
		case "notes":
			out.Notes, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "truncated":
			if dt == jsonparser.Boolean {
				if b, bErr := jsoncodec.Bool(val, dt); bErr == nil && b {
					out.Truncated = true
				}
			}
		case "stats":
			if dt == jsonparser.Object {
				_ = jsoncodec.DecodeObject(val, func(sk, sv []byte, sdt jsonparser.ValueType) error {
					if string(sk) == "truncated" {
						if b, bErr := jsoncodec.Bool(sv, sdt); bErr == nil && b {
							out.Truncated = true
						}
					}
					return nil
				})
			}
		}
		return err
	})
}

type removeRepoParams struct {
	Repo       string
	Force      bool
	DeleteData bool
}

func decodeRemoveRepoParams(data []byte, out *removeRepoParams) error {
	*out = removeRepoParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "force":
			out.Force, err = jsoncodec.Bool(val, dt)
		case "delete_data":
			out.DeleteData, err = jsoncodec.Bool(val, dt)
		}
		return err
	})
}

type agentActivityParams struct {
	AgentID                 string
	SessionID               string
	Host                    string
	Client                  string
	Repo                    string
	Branch                  string
	TaskRef                 string
	Status                  string
	State                   string
	Summary                 string
	ParentSessionID         string
	ParentAgentID           string
	SubagentRole            string
	Heartbeat               bool
	SinceMinutes            int
	IncludeStale            *bool
	IncludeSubagentChildren string
	Limit                   int
}

func decodeAgentActivityParams(data []byte, out *agentActivityParams) error {
	*out = agentActivityParams{}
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
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			out.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			out.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "status":
			out.Status, err = jsoncodec.String(val, dt, &scratch)
		case "state":
			out.State, err = jsoncodec.String(val, dt, &scratch)
		case "summary":
			out.Summary, err = jsoncodec.String(val, dt, &scratch)
		case "parent_session_id":
			out.ParentSessionID, err = jsoncodec.String(val, dt, &scratch)
		case "parent_agent_id":
			out.ParentAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "subagent_role":
			out.SubagentRole, err = jsoncodec.String(val, dt, &scratch)
		case "heartbeat":
			out.Heartbeat, err = jsoncodec.Bool(val, dt)
		case "since_minutes":
			out.SinceMinutes, err = jsoncodec.Int(val, dt)
		case "include_stale":
			out.IncludeStale, err = jsoncodec.BoolPtr(val, dt)
		case "include_subagent_children":
			switch dt {
			case jsonparser.Null:
				out.IncludeSubagentChildren = ""
			case jsonparser.Boolean:
				var b bool
				b, err = jsoncodec.Bool(val, dt)
				if err == nil {
					if b {
						out.IncludeSubagentChildren = "all"
					} else {
						out.IncludeSubagentChildren = "none"
					}
				}
			case jsonparser.String:
				out.IncludeSubagentChildren, err = jsoncodec.String(val, dt, &scratch)
			default:
				err = fmt.Errorf("expected include_subagent_children string or boolean, got %s", dt)
			}
		case "limit":
			out.Limit, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

type agentMessageParams struct {
	Action         string
	FromAgentID    string
	ToAgentID      string
	AgentID        string
	SessionID      string
	Subject        string
	Body           string
	Repo           string
	TaskRef        string
	ThreadID       string
	Priority       string
	TTLSec         int64
	UnreadOnly     *bool
	IncludeExpired bool
	Limit          int
	MessageID      string
	MessageIDs     []string
	TimeoutSec     int
	AfterID        string
}

func decodeAgentMessageParams(data []byte, out *agentMessageParams) error {
	*out = agentMessageParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "action":
			out.Action, err = jsoncodec.String(val, dt, &scratch)
		case "from_agent_id":
			out.FromAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "from":
			if out.FromAgentID == "" {
				out.FromAgentID, err = jsoncodec.String(val, dt, &scratch)
			}
		case "to_agent_id":
			out.ToAgentID, err = jsoncodec.String(val, dt, &scratch)
		case "to":
			if out.ToAgentID == "" {
				out.ToAgentID, err = jsoncodec.String(val, dt, &scratch)
			}
		case "agent_id":
			out.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			out.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "subject":
			out.Subject, err = jsoncodec.String(val, dt, &scratch)
		case "body":
			out.Body, err = jsoncodec.String(val, dt, &scratch)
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
		case "unread_only":
			out.UnreadOnly, err = jsoncodec.BoolPtr(val, dt)
		case "include_expired":
			out.IncludeExpired, err = jsoncodec.Bool(val, dt)
		case "limit":
			out.Limit, err = jsoncodec.Int(val, dt)
		case "message_id":
			out.MessageID, err = jsoncodec.String(val, dt, &scratch)
		case "message_ids":
			out.MessageIDs, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "timeout_sec":
			out.TimeoutSec, err = jsoncodec.Int(val, dt)
		case "after_id":
			out.AfterID, err = jsoncodec.String(val, dt, &scratch)
		}
		return err
	})
}

type agentLeaseParams struct {
	Action       string
	Resource     string
	Repo         string
	AgentID      string
	SessionID    string
	Host         string
	LeaseID      string
	Branch       string
	TaskRef      string
	Summary      string
	OwnedPaths   []string
	TTLSec       int64
	Reason       string
	HeadSHA      string
	Force        bool
	ReleaseOnly  bool
	IncludeStale bool
	Status       string
	Limit        int

	ExpectedLeaseID    *string
	ExpectedFenceToken *int64
}

func decodeAgentLeaseParams(data []byte, out *agentLeaseParams) error {
	*out = agentLeaseParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "action":
			out.Action, err = jsoncodec.String(val, dt, &scratch)
		case "resource":
			out.Resource, err = jsoncodec.String(val, dt, &scratch)
		case "scope":
			if out.Resource == "" {
				out.Resource, err = jsoncodec.String(val, dt, &scratch)
			}
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "agent_id":
			out.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			out.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "host":
			out.Host, err = jsoncodec.String(val, dt, &scratch)
		case "lease_id":
			out.LeaseID, err = jsoncodec.String(val, dt, &scratch)
		case "branch":
			out.Branch, err = jsoncodec.String(val, dt, &scratch)
		case "task_ref":
			out.TaskRef, err = jsoncodec.String(val, dt, &scratch)
		case "summary":
			out.Summary, err = jsoncodec.String(val, dt, &scratch)
		case "owned_paths":
			out.OwnedPaths, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "paths":
			if len(out.OwnedPaths) == 0 {
				out.OwnedPaths, err = jsoncodec.StringSlice(val, dt, &scratch)
			}
		case "ttl_sec":
			out.TTLSec, err = jsoncodec.Int64(val, dt)
		case "reason":
			out.Reason, err = jsoncodec.String(val, dt, &scratch)
		case "head_sha":
			out.HeadSHA, err = jsoncodec.String(val, dt, &scratch)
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
		case "include_stale":
			out.IncludeStale, err = jsoncodec.Bool(val, dt)
		case "status":
			out.Status, err = jsoncodec.String(val, dt, &scratch)
		case "limit":
			out.Limit, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

type getFileContextParams struct {
	Repo         string
	Ref          string
	Path         string
	Paths        []fileContextPathArg
	ChunkOrdinal *int
	StartLine    int
	EndLine      int
	StartPage    int
	EndPage      int
	Outline      bool
	IncludeImage bool
	Full         bool
	MaxBytes     *int
}

func decodeGetFileContextParams(data []byte, out *getFileContextParams) error {
	*out = getFileContextParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "ref":
			out.Ref, err = jsoncodec.String(val, dt, &scratch)
		case "path":
			out.Path, err = jsoncodec.String(val, dt, &scratch)
		case "paths":
			if dt == jsonparser.Null {
				out.Paths = nil
			} else if dt != jsonparser.Array {
				err = fmt.Errorf("expected paths array, got %s", dt)
			} else {
				err = jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
					item, pErr := decodeFileContextPathArg(elem, elemType)
					if pErr != nil {
						return pErr
					}
					out.Paths = append(out.Paths, item)
					return nil
				})
			}
		case "chunk_ordinal":
			out.ChunkOrdinal, err = jsoncodec.IntPtr(val, dt)
		case "start_line":
			out.StartLine, err = jsoncodec.Int(val, dt)
		case "end_line":
			out.EndLine, err = jsoncodec.Int(val, dt)
		case "start_page":
			out.StartPage, err = jsoncodec.Int(val, dt)
		case "end_page":
			out.EndPage, err = jsoncodec.Int(val, dt)
		case "outline":
			out.Outline, err = jsoncodec.Bool(val, dt)
		case "include_image":
			out.IncludeImage, err = jsoncodec.Bool(val, dt)
		case "full":
			out.Full, err = jsoncodec.Bool(val, dt)
		case "max_bytes":
			var maxBytes int
			maxBytes, err = jsoncodec.Int(val, dt)
			out.MaxBytes = &maxBytes
		}
		return err
	})
}

type getGitHubThreadParams struct {
	Repo        string
	Number      int
	ExcludeBots bool
	Offset      int
	Limit       int
}

func decodeGetGitHubThreadParams(data []byte, out *getGitHubThreadParams) error {
	*out = getGitHubThreadParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "number":
			out.Number, err = jsoncodec.Int(val, dt)
		case "exclude_bots":
			out.ExcludeBots, err = jsoncodec.Bool(val, dt)
		case "offset":
			out.Offset, err = jsoncodec.Int(val, dt)
		case "limit":
			out.Limit, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

type memoryConsolidateSel struct {
	Repo                  string
	IncludeTurnPromotions *bool
}

func decodeMemoryConsolidateSel(data []byte, out *memoryConsolidateSel) error {
	*out = memoryConsolidateSel{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "include_turn_promotions":
			out.IncludeTurnPromotions, err = jsoncodec.BoolPtr(val, dt)
		}
		return err
	})
}

func decodeRPCMethodPeek(data []byte) string {
	var method string
	var scratch []byte
	_ = jsoncodec.DecodeObject(data, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "method" {
			method, _ = jsoncodec.String(val, dt, &scratch)
		}
		return nil
	})
	return method
}

func decodeRPCIDPeek(data []byte) (jsoncodec.RawMessage, error) {
	var id jsoncodec.RawMessage
	err := jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "id" {
			id = jsoncodec.RawValue(val, dt)
		}
		return nil
	})
	return id, err
}

type queryFactsParams struct {
	Repo      string
	Repos     []string
	Query     string
	Namespace string
	Source    string
	SubjectID string
	Attr      string
	Value     string
	MinNum    *float64
	MaxNum    *float64
	TopK      int
}

func decodeQueryFactsParams(data []byte, out *queryFactsParams) error {
	*out = queryFactsParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "repos":
			out.Repos, err = jsoncodec.StringSlice(val, dt, &scratch)
		case "query":
			out.Query, err = jsoncodec.String(val, dt, &scratch)
		case "namespace":
			out.Namespace, err = jsoncodec.String(val, dt, &scratch)
		case "source":
			out.Source, err = jsoncodec.String(val, dt, &scratch)
		case "subject_id":
			out.SubjectID, err = jsoncodec.String(val, dt, &scratch)
		case "attr":
			out.Attr, err = jsoncodec.String(val, dt, &scratch)
		case "value":
			out.Value, err = jsoncodec.String(val, dt, &scratch)
		case "min_num":
			out.MinNum, err = jsoncodec.Float64Ptr(val, dt)
		case "max_num":
			out.MaxNum, err = jsoncodec.Float64Ptr(val, dt)
		case "top_k":
			out.TopK, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

type searchTracesParams struct {
	AgentID   string
	SessionID string
	Repo      string
	Client    string
	Model     string
	ToolName  string
	Status    string
	Q         string
	Since     string
	Until     string
	After     string
	Limit     int
}

func decodeSearchTracesParams(data []byte, out *searchTracesParams) error {
	*out = searchTracesParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "agent_id":
			out.AgentID, err = jsoncodec.String(val, dt, &scratch)
		case "session_id":
			out.SessionID, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "client":
			out.Client, err = jsoncodec.String(val, dt, &scratch)
		case "model":
			out.Model, err = jsoncodec.String(val, dt, &scratch)
		case "tool_name":
			out.ToolName, err = jsoncodec.String(val, dt, &scratch)
		case "status":
			out.Status, err = jsoncodec.String(val, dt, &scratch)
		case "q":
			out.Q, err = jsoncodec.String(val, dt, &scratch)
		case "query":
			qVal, qErr := jsoncodec.String(val, dt, &scratch)
			err = qErr
			if err == nil && out.Q == "" {
				out.Q = qVal
			}
		case "since":
			out.Since, err = jsoncodec.String(val, dt, &scratch)
		case "until":
			out.Until, err = jsoncodec.String(val, dt, &scratch)
		case "after":
			out.After, err = jsoncodec.String(val, dt, &scratch)
		case "limit":
			out.Limit, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

type getTraceParams struct {
	TraceID         string
	IncludePayloads bool
	MaxPayloadRunes int
	OpName          string
	Q               string
	Tail            int
}

func decodeGetTraceParams(data []byte, out *getTraceParams) error {
	*out = getTraceParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "trace_id":
			out.TraceID, err = jsoncodec.String(val, dt, &scratch)
		case "include_payloads":
			out.IncludePayloads, err = jsoncodec.Bool(val, dt)
		case "max_payload_runes":
			out.MaxPayloadRunes, err = jsoncodec.Int(val, dt)
		case "op_name":
			out.OpName, err = jsoncodec.String(val, dt, &scratch)
		case "q":
			out.Q, err = jsoncodec.String(val, dt, &scratch)
		case "query":
			qVal, qErr := jsoncodec.String(val, dt, &scratch)
			err = qErr
			if err == nil && out.Q == "" {
				out.Q = qVal
			}
		case "tail":
			out.Tail, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}

type reviewContextParams struct {
	View            string
	Offset          int
	PageToken       string
	Repo            string
	BaseRef         string
	Ref             string
	Depth           int
	MaxSymbols      int
	MaxCallers      int
	IncludeTests    *bool
	IncludeMemory   *bool
	MaxMemoryTokens int
}

func decodeReviewContextParams(data []byte, out *reviewContextParams) error {
	*out = reviewContextParams{}
	var scratch []byte
	return jsoncodec.DecodeObjectStrict(data, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "view":
			out.View, err = jsoncodec.String(val, dt, &scratch)
		case "offset":
			out.Offset, err = jsoncodec.Int(val, dt)
		case "page_token":
			out.PageToken, err = jsoncodec.String(val, dt, &scratch)
		case "repo":
			out.Repo, err = jsoncodec.String(val, dt, &scratch)
		case "repos":
			return errors.New("review_context does not accept 'repos'; use singular 'repo'")
		case "base_ref":
			out.BaseRef, err = jsoncodec.String(val, dt, &scratch)
		case "ref":
			out.Ref, err = jsoncodec.String(val, dt, &scratch)
		case "depth":
			out.Depth, err = jsoncodec.Int(val, dt)
		case "max_symbols":
			out.MaxSymbols, err = jsoncodec.Int(val, dt)
		case "max_callers":
			out.MaxCallers, err = jsoncodec.Int(val, dt)
		case "include_tests":
			out.IncludeTests, err = jsoncodec.BoolPtr(val, dt)
		case "include_memory":
			out.IncludeMemory, err = jsoncodec.BoolPtr(val, dt)
		case "max_memory_tokens":
			out.MaxMemoryTokens, err = jsoncodec.Int(val, dt)
		}
		return err
	})
}
